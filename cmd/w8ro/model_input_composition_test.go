package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	corecatalog "github.com/abenzerps/w8ro/internal/core/catalog"
	"github.com/abenzerps/w8ro/internal/core/models"
	"github.com/abenzerps/w8ro/internal/platforms"
	"github.com/abenzerps/w8ro/internal/platforms/hermes"
	"github.com/abenzerps/w8ro/internal/platforms/openclaw"
	"github.com/abenzerps/w8ro/internal/platforms/opencode"
	"github.com/abenzerps/w8ro/internal/providers/googlegemini"
	"github.com/abenzerps/w8ro/internal/state"
)

func TestModelInputModalitiesFollowServingAccountsAcrossSurfaces(t *testing.T) {
	const sharedModel = "model-shared"
	const textModel = "model-text"
	home := gatewayHarnessHome(t)
	t.Setenv("HOME", home)
	primary := seedGatewayHarnessStateAndCatalog(t, home, false, gatewayHarnessVariant(t, sharedModel), gatewayHarnessVariant(t, textModel))
	repository := gatewayKeylessStateRepository(t, home)
	imageAccount := seedImageInputContributor(t, home, repository, primary, gatewayImageVariant(t, sharedModel))
	setImageInputContributorState(t, repository, imageAccount, true, accounts.SetupReady)

	paths := connectModelInputTestPlatforms(t, home, repository, primary)
	listener := newGatewayHarnessListener()
	input := gatewayKeylessCompositionInput(t, home, &gatewayHarnessRoundTripper{}, strings.NewReader(strings.Repeat("E", 4096)), listener.newServer)
	input.clock = primary.CreatedAt.Time
	input.clientPresentation = true
	input.manifestRoundTripper = &refusingRoundTripper{t: t}
	input.clientPresentationWaitFn = waitGatewayClientPresentationInterval
	input.modelListRegistry = platforms.NewRegistryWithModelResolver
	runtime, err := composeGatewayServe(input)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(runtime.dispose)
	if err := runtime.start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(runtime.shutdownServer)
	if err := runtime.markReady(); err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Timeout: 3 * time.Second}
	t.Cleanup(client.CloseIdleConnections)
	address := listener.waitAddress(t)
	lifecycle := runtime.clientPresentationLifecycle
	if lifecycle == nil || lifecycle.syncModelLists == nil {
		t.Fatal("production model synchronization was not composed")
	}

	original := make(map[string][]byte, len(paths))
	for id, path := range paths {
		original[id] = readModelInputConfig(t, path)
	}
	for _, test := range []struct {
		name     string
		inactive bool
		setup    accounts.SetupState
		image    bool
		rewrite  bool
	}{
		{"inactive", true, accounts.SetupReady, false, false},
		{"reactivated", false, accounts.SetupReady, true, true},
		{"maintenance_required", false, accounts.SetupIncomplete, false, true},
		{"maintenance_resolved", false, accounts.SetupReady, true, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			setImageInputContributorState(t, repository, imageAccount, test.inactive, test.setup)
			code, body := gatewayHarnessRequestWithStatus(t, client, address, http.MethodGet, "/v1/models", "", gatewayHarnessKey)
			if code != http.StatusOK {
				t.Fatalf("models response status=%d", code)
			}
			want := map[string][]string{sharedModel: {"text"}, textModel: {"text"}}
			if test.image {
				want[sharedModel] = []string{"text", "image"}
			}
			assertModelInputListOutputs(t, body, want)

			stamp := time.Unix(1500000000, 0)
			for _, path := range paths {
				if err := os.Chtimes(path, stamp, stamp); err != nil {
					t.Fatal(err)
				}
			}
			lifecycle.syncModelLists(t.Context())
			expectedFiles := make(map[string][]byte, len(paths))
			for id, path := range paths {
				result, found := lifecycle.modelListResult(id)
				if !found || result.Result != "success" || result.Models != app.PlatformModelListCurrent {
					t.Fatalf("%s synchronization result=%+v", id, result)
				}
				info, err := os.Stat(path)
				if err != nil {
					t.Fatal(err)
				}
				if changed := !info.ModTime().Equal(stamp); changed != test.rewrite {
					t.Fatalf("%s first synchronization wrote=%t", id, changed)
				}
				wantBytes := original[id]
				if test.image {
					wantBytes = bytes.Replace(wantBytes, []byte(`"input":["text"]`), []byte(`"input":["text","image"]`), 1)
					if id == hermes.PlatformID {
						wantBytes = bytes.Replace(wantBytes, []byte(`"supports_vision": false`), []byte(`"supports_vision": true`), 1)
					}
				}
				after := readModelInputConfig(t, path)
				if !bytes.Equal(after, wantBytes) {
					t.Fatalf("%s synchronization changed bytes outside the shared model input", id)
				}
				assertPlatformInputModalities(t, id, after, want)
				expectedFiles[id] = after
				if err := os.Chtimes(path, stamp, stamp); err != nil {
					t.Fatal(err)
				}
			}
			lifecycle.syncModelLists(t.Context())
			for id, path := range paths {
				info, err := os.Stat(path)
				if err != nil || !info.ModTime().Equal(stamp) || !bytes.Equal(readModelInputConfig(t, path), expectedFiles[id]) {
					t.Fatalf("%s repeated synchronization wrote config: %v", id, err)
				}
			}
		})
	}
	for id, path := range paths {
		assertInvalidModelInputPlatformStatus(t, id, path)
	}
}

func seedImageInputContributor(t *testing.T, home string, repository *state.Repository, account accounts.Account, variant models.ServingVariant) accounts.Account {
	t.Helper()
	identity, err := accounts.ParseProviderIdentityKey("sentinel-image-contributor")
	if err != nil {
		t.Fatal(err)
	}
	account.ID, err = accounts.DeriveAccountID(account.ProviderID, account.Kind, identity, account.ScopeKey)
	if err != nil {
		t.Fatal(err)
	}
	credential, err := googlegemini.NewCredential(account.Kind, identity, []byte("SENTINEL_IMAGE_CONTRIBUTOR_REFRESH"))
	if err != nil {
		t.Fatal(err)
	}
	defer credential.Dispose()
	state := gatewayKeylessStateLoad(t, repository)
	defer disposeGatewayStateSnapshot(&state)
	gatewayKeylessStateCommit(t, repository, app.CommitRequest{
		ExpectedRevision: state.Revision,
		Accounts:         append(state.Accounts, app.StateAccount{Account: account, Credential: credential}),
		AccountGenerationPreconditions: []app.AccountGenerationPrecondition{{
			AccountID: account.ID, ExpectedPresence: false,
		}},
	})
	catalog, _, err := composeGatewayRepositories(home, repository)
	if err != nil {
		t.Fatal(err)
	}
	owner, err := corecatalog.NewOwner(account.ProviderID, account.ID, account.Kind, account.ScopeKey)
	if err != nil {
		t.Fatal(err)
	}
	variants, err := models.NewServingVariants([]models.ServingVariant{variant})
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := corecatalog.NewSnapshot(owner, account.CredentialGeneration, account.CreatedAt, models.FreshnessFresh, variants)
	if err != nil {
		t.Fatal(err)
	}
	registration, err := googlegemini.NewRegistration()
	if err != nil {
		t.Fatal(err)
	}
	provenance, err := app.NewCatalogAuthoritativeDiscoveryTransition(registration.ModelCatalogSemanticRevision)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := testDeadlineContext(t)
	defer cancel()
	current, err := catalog.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, err = catalog.Commit(ctx, app.CatalogCommitRequest{
		ExpectedRevision: current.Revision,
		Snapshot:         snapshot,
		Provenance:       provenance,
		OwnerPreconditions: []app.CatalogOwnerPrecondition{{
			Owner: owner, ExpectedPresence: false,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return account
}

func setImageInputContributorState(t *testing.T, repository app.StateRepository, contributor accounts.Account, inactive bool, setup accounts.SetupState) {
	t.Helper()
	state := gatewayKeylessStateLoad(t, repository)
	defer disposeGatewayStateSnapshot(&state)
	for i := range state.Accounts {
		account := &state.Accounts[i].Account
		if account.ID != contributor.ID {
			continue
		}
		if account.ManualInactive == inactive && account.SetupState == setup {
			return
		}
		updatedAt, err := accounts.ParseTimestamp(account.UpdatedAt.Time().Add(time.Second).Format(time.RFC3339))
		if err != nil {
			t.Fatal(err)
		}
		account.UpdatedAt = updatedAt
		account.ManualInactive = inactive
		account.SetupState = setup
		account.SetupReason = ""
		if setup == accounts.SetupIncomplete {
			account.SetupReason = accounts.SetupReasonScopeUnavailable
		}
		gatewayKeylessStateCommit(t, repository, app.CommitRequest{
			ExpectedRevision:    state.Revision,
			Accounts:            state.Accounts,
			PlatformCredentials: state.PlatformCredentials,
			AccountGenerationPreconditions: []app.AccountGenerationPrecondition{{
				AccountID: account.ID, ExpectedPresence: true, ExpectedGeneration: &contributor.CredentialGeneration,
			}},
		})
		return
	}
	t.Fatal("image contributor missing")
}

func connectModelInputTestPlatforms(t *testing.T, home string, repository *state.Repository, primary accounts.Account) map[string]string {
	t.Helper()
	opencodeDir := filepath.Join(home, "opencode")
	openclawDir := filepath.Join(home, "openclaw")
	hermesDir := filepath.Join(home, ".hermes")
	bin := filepath.Join(home, "bin")
	for _, path := range []string{opencodeDir, openclawDir, hermesDir, bin} {
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("OPENCODE_CONFIG_DIR", opencodeDir)
	openclawPath := filepath.Join(openclawDir, "openclaw.json")
	t.Setenv("OPENCLAW_CONFIG_PATH", openclawPath)
	t.Setenv("OPENCLAW_STATE_DIR", openclawDir)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+"/usr/bin:/bin:/usr/sbin:/sbin")
	if err := os.WriteFile(filepath.Join(bin, "openclaw"), []byte("#!/bin/sh\nprintf '{\"valid\":true}\\n'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	opencodePath := filepath.Join(opencodeDir, "opencode.jsonc")
	if err := os.WriteFile(opencodePath, []byte(`{"mcp":{"fixture":{"enabled":true}},"providers":{"foreign":{"name":"Foreign"},"w8ro.com":{}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(openclawPath, []byte(`{"agents":{"defaults":{"imageModel":{"primary":"foreign/image"}}},"models":{"providers":{"foreign":{"models":[]},"w8ro.com":{}}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	hermesPath := filepath.Join(hermesDir, "config.json")
	if err := os.WriteFile(hermesPath, []byte(`{"model":{"default":"foreign/model"},"providers":{"foreign":{"api":"https://sentinel.invalid/v1"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	state := gatewayKeylessStateLoad(t, repository)
	defer disposeGatewayStateSnapshot(&state)
	request := app.CommitRequest{ExpectedRevision: state.Revision, Accounts: state.Accounts}
	for _, fixture := range []struct{ id, secret string }{
		{opencode.PlatformID, gatewayHarnessKey}, {openclaw.PlatformID, "SENTINEL_OPENCLAW_INPUT_KEY"},
		{hermes.PlatformID, "SENTINEL_HERMES_INPUT_KEY"},
	} {
		id, err := app.ParsePlatformID(fixture.id)
		if err != nil {
			t.Fatal(err)
		}
		key, err := app.NewPlatformGatewayKey([]byte(fixture.secret))
		if err != nil {
			t.Fatal(err)
		}
		defer key.Dispose()
		request.PlatformCredentials = append(request.PlatformCredentials, app.PlatformCredential{PlatformID: id, Generation: primary.CredentialGeneration, GatewayKey: key})
		request.PlatformGenerationPreconditions = append(request.PlatformGenerationPreconditions, app.PlatformGenerationPrecondition{PlatformID: id, ExpectedPresence: false})
	}
	gatewayKeylessStateCommit(t, repository, request)
	resolver := composePlatformModelResolver(home, repository, composeProviderRegistry()).(*productionPlatformModelResolver)
	resolver.now = primary.CreatedAt.Time
	registrations := platforms.RegistrationsWithModelResolver(home, resolver)
	probes := make(map[string]*manualModelSyncProbe, len(registrations))
	for i, registration := range registrations {
		registrations[i], probes[registration.Descriptor.ID] = observeManualModelSync(registration)
	}
	registry, err := app.NewPlatformRegistry(registrations)
	if err != nil {
		t.Fatal(err)
	}
	service, err := app.NewPlatformService(registry, &statePlatformKeyCoordinator{repository: repository})
	if err != nil {
		t.Fatal(err)
	}
	paths := map[string]string{opencode.PlatformID: opencodePath, openclaw.PlatformID: openclawPath, hermes.PlatformID: hermesPath}
	for _, id := range []string{opencode.PlatformID, openclaw.PlatformID, hermes.PlatformID} {
		t.Run(id+"/manual_setup", func(t *testing.T) {
			composed := &composedPlatformService{service: service, platformID: id}
			composer := &platformCLIFakeComposer{id: id, service: composed}
			var out, stderr bytes.Buffer
			if exit := runPlatformCommand([]string{"setup", id}, &out, &stderr, composer); exit != 0 || stderr.Len() != 0 ||
				!strings.HasPrefix(out.String(), "platform "+id+" setup changed visible reused") {
				t.Fatalf("setup exit=%d stdout=%q stderr=%q", exit, out.String(), stderr.String())
			}
			inspected, err := composed.Inspect(t.Context())
			if err != nil || inspected.View().ModelList != app.PlatformModelListCurrent {
				t.Fatalf("setup did not write the current model list: %v", err)
			}
			if id == hermes.PlatformID {
				if probes[id].syncCalls != 1 {
					t.Fatal("Hermes setup did not synchronize the pending model list")
				}
				return
			}
			original := readModelInputConfig(t, paths[id])
			stamp := time.Unix(1500000000, 0)
			if err := os.Chtimes(paths[id], stamp, stamp); err != nil {
				t.Fatal(err)
			}
			out.Reset()
			if exit := runPlatformCommand([]string{"repair", id}, &out, &stderr, composer); exit != 0 || stderr.Len() != 0 ||
				out.String() != "platform "+id+" repair no_op visible reused\n" {
				t.Fatalf("repair exit=%d stdout=%q stderr=%q", exit, out.String(), stderr.String())
			}
			info, err := os.Stat(paths[id])
			if err != nil || !info.ModTime().Equal(stamp) || !bytes.Equal(readModelInputConfig(t, paths[id]), original) || probes[id].syncCalls != 0 {
				t.Fatalf("setup/repair called the model writer %d times or rewrote a current config: %v", probes[id].syncCalls, err)
			}
		})
	}
	assertHermesModelRepair(t, hermesPath, service, probes[hermes.PlatformID])
	return paths
}

func assertHermesModelRepair(t *testing.T, path string, service *app.PlatformService, probe *manualModelSyncProbe) {
	t.Helper()
	current := readModelInputConfig(t, path)
	pending := bytes.Replace(current, []byte(`"supports_vision": false`), []byte(`"supports_vision": true`), 1)
	if bytes.Equal(pending, current) {
		t.Fatal("missing configured Hermes models")
	}
	if err := os.WriteFile(path, pending, 0o600); err != nil {
		t.Fatal(err)
	}
	composed := &composedPlatformService{
		service: service, platformID: hermes.PlatformID,
		readModelSyncStatus: func(context.Context, string) app.PlatformModelSyncStatus {
			return app.PlatformModelSyncStatus{Result: "not_attempted"}
		},
	}
	composer := &platformCLIFakeComposer{id: hermes.PlatformID, service: composed}
	var out, stderr bytes.Buffer
	want := "platform hermes status present visible no_bypass models=pending last_sync=not_attempted next=\"w8ro platform repair hermes\"\n"
	if exit := runPlatformCommand([]string{"status", hermes.PlatformID}, &out, &stderr, composer); exit != 0 || out.String() != want || stderr.Len() != 0 {
		t.Fatalf("Hermes pending status exit=%d stdout=%q stderr=%q", exit, out.String(), stderr.String())
	}
	for _, status := range []string{"changed", "no_op"} {
		out.Reset()
		if exit := runPlatformCommand([]string{"repair", hermes.PlatformID}, &out, &stderr, composer); exit != 0 ||
			out.String() != "platform hermes repair "+status+" visible reused\n" || stderr.Len() != 0 {
			t.Fatalf("Hermes repair exit=%d stdout=%q stderr=%q", exit, out.String(), stderr.String())
		}
	}
	raw := readModelInputConfig(t, path)
	first, second := bytes.Index(raw, []byte(`"model-shared":`)), bytes.Index(raw, []byte(`"model-text":`))
	if first < 0 || second <= first {
		t.Fatal("Hermes model mapping did not preserve catalog order")
	}
	if !bytes.Equal(raw, current) || probe.syncCalls != 2 ||
		!slices.Equal(probe.applied, []app.PlatformApplyStatus{app.PlatformApplyChanged, app.PlatformApplyNoOp, app.PlatformApplyNoOp}) {
		t.Fatalf("Hermes repair did not update only its pending model list: %d syncs, connection=%v", probe.syncCalls, probe.applied)
	}
}

func assertModelInputListOutputs(t *testing.T, body string, want map[string][]string) {
	t.Helper()
	var listed struct {
		Data []struct {
			ID           string `json:"id"`
			Architecture struct {
				Input  []string `json:"input_modalities"`
				Output []string `json:"output_modalities"`
			} `json:"architecture"`
		} `json:"data"`
	}
	var stdout, stderr bytes.Buffer
	if exit := runModelsCommand([]string{"list", "--json"}, &stdout, &stderr, productionModelsComposer{}); exit != 0 || stderr.Len() != 0 {
		t.Fatalf("models list exit=%d stderr=%q", exit, stderr.String())
	}
	var cli modelsListJSON
	if err := json.Unmarshal(stdout.Bytes(), &cli); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(body), &listed); err != nil {
		t.Fatal(err)
	}
	if len(cli.Models) != len(want) || len(listed.Data) != len(want) {
		t.Fatalf("CLI=%d gateway=%d listed models, want %d", len(cli.Models), len(listed.Data), len(want))
	}
	for i, entry := range listed.Data {
		expected, found := want[entry.ID]
		row := cli.Models[i]
		image := slices.Contains(expected, "image")
		if !found || row.HostModelID != entry.ID ||
			slices.Contains(row.Capabilities, "image_input") != image || !slices.Contains(row.Capabilities, "text") ||
			!slices.Equal(entry.Architecture.Input, expected) || !slices.Equal(entry.Architecture.Output, []string{"text"}) {
			t.Fatalf("%s model advertisement differs: CLI=%v gateway=%v", entry.ID, row.Capabilities, entry.Architecture)
		}
	}
}

func assertPlatformInputModalities(t *testing.T, id string, raw []byte, want map[string][]string) {
	t.Helper()
	var document struct {
		Providers map[string]struct {
			Models map[string]struct {
				Capabilities   struct{ Input []string }
				SupportsVision *bool `json:"supports_vision"`
			}
		}
		Models struct {
			Providers map[string]struct {
				Models []struct {
					ID    string
					Input []string
				}
			}
		}
	}
	if err := json.Unmarshal(raw, &document); err != nil {
		t.Fatal(err)
	}
	got := make(map[string][]string)
	switch id {
	case hermes.PlatformID:
		for modelID, model := range document.Providers["w8ro.com"].Models {
			if model.SupportsVision == nil {
				t.Fatalf("Hermes model %s has no boolean supports_vision", modelID)
			}
			got[modelID] = []string{"text"}
			if *model.SupportsVision {
				got[modelID] = append(got[modelID], "image")
			}
		}
	case opencode.PlatformID:
		for modelID, model := range document.Providers["w8ro.com"].Models {
			got[modelID] = model.Capabilities.Input
		}
	case openclaw.PlatformID:
		for _, model := range document.Models.Providers["w8ro.com"].Models {
			got[model.ID] = model.Input
		}
	}
	if len(got) != len(want) {
		t.Fatalf("%s model count=%d, want %d", id, len(got), len(want))
	}
	for model, input := range want {
		if !slices.Equal(got[model], input) {
			t.Fatalf("%s model %s input=%v, want %v", id, model, got[model], input)
		}
	}
}

func assertInvalidModelInputPlatformStatus(t *testing.T, id, path string) {
	t.Helper()
	service, err := (productionPlatformComposer{}).ComposeForPlatform(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	composed := service.(*composedPlatformService)
	composed.readModelSyncStatus = nil
	original := readModelInputConfig(t, path)
	field := `"tools":true`
	if id == openclaw.PlatformID {
		field = `"supportsTools":true`
	}
	want := "platform " + id + " status present misconfigured unknown models=blocked issue=config_invalid next=\"w8ro platform repair " + id + "\" last_sync=unavailable last_sync_code=platform_model_sync_status_unavailable\n"
	type malformedConfig struct {
		name, old, replacement string
		inspectCode, syncCode  string
	}
	blockedCode := id + "_model_sync_blocked"
	fixtures := []malformedConfig{
		{"invalid_other_capability", field, strings.Replace(field, "true", "false", 1), "", blockedCode},
		{"invalid_input", `"input":["text","image"]`, `"input":["image","text"]`, "", blockedCode},
		{"duplicate_input", `"input":["text","image"]`, `"input":["text","image"],"input":null`, "", blockedCode},
	}
	if id == hermes.PlatformID {
		want = "platform hermes status present visible no_bypass models=blocked last_sync=unavailable last_sync_code=platform_model_sync_status_unavailable\n"
		fixtures = []malformedConfig{
			{"invalid_other_capability", `"supports_vision": true`, `"supports_vision": true, "unexpected": false`, "", ""},
			{"invalid_input", `"supports_vision": true`, `"supports_vision": "true"`, "", ""},
			{"duplicate_input", `"supports_vision": true`, `"supports_vision": true, "supports_vision": false`, "hermes_inspect_invalid", "hermes_inspect_invalid"},
		}
	}
	for _, test := range fixtures {
		t.Run(id+"/"+test.name, func(t *testing.T) {
			broken := bytes.Replace(original, []byte(test.old), []byte(test.replacement), 1)
			if bytes.Equal(broken, original) {
				t.Fatal("malformed config fixture did not change")
			}
			if err := os.WriteFile(path, broken, 0o600); err != nil {
				t.Fatal(err)
			}
			var out, stderr bytes.Buffer
			composer := &platformCLIFakeComposer{id: id, service: composed}
			wantExit, wantOut, wantErr := 0, want, ""
			if test.inspectCode != "" {
				wantExit, wantOut, wantErr = 1, "", "w8ro: "+test.inspectCode+"\n"
			}
			if exit := runPlatformCommand([]string{"status", id}, &out, &stderr, composer); exit != wantExit || stderr.String() != wantErr || out.String() != wantOut {
				t.Fatalf("platform status exit=%d, stdout=%q, stderr=%q", exit, out.String(), stderr.String())
			}
			status, err := composed.service.SynchronizeModelList(t.Context(), id)
			var failure *app.PlatformError
			validError := err == nil
			if test.syncCode != "" {
				validError = errors.As(err, &failure) && string(failure.Code()) == test.syncCode
			}
			if status != app.PlatformModelListBlocked || !validError ||
				!bytes.Equal(readModelInputConfig(t, path), broken) {
				t.Fatalf("malformed configuration synchronization status=%s err=%v", status, err)
			}
		})
	}
}

func readModelInputConfig(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
