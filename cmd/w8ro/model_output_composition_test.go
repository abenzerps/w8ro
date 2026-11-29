package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/config"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/core/models"
	"github.com/abenzerps/w8ro/internal/platforms"
	"github.com/abenzerps/w8ro/internal/platforms/openclaw"
	"github.com/abenzerps/w8ro/internal/platforms/opencode"
)

func TestModelOutputLimitsShareServingSourceAcrossSurfaces(t *testing.T) {
	const requested = 300000
	var variants []models.ServingVariant
	want := make(map[string]uint64)
	for _, input := range []struct {
		id     string
		output uint64
	}{
		{"gemini-large", 262144},
		{"gemini-small", 32768},
		{"gemini-unknown", 0},
	} {
		variants = append(variants, modelOutputTestVariant(t, input.id, input.output))
		want[input.id] = input.output
	}
	home := gatewayHarnessHome(t)
	t.Setenv("HOME", home)
	account := seedGatewayHarnessStateAndCatalog(t, home, false, variants...)
	openCodePath, openClawPath := connectModelOutputPlatforms(t, home, account)

	type googleRequest struct {
		Model   string
		Request struct {
			GenerationConfig struct {
				MaxOutputTokens uint64
			}
		}
	}
	wire := make(chan googleRequest, len(want))
	control := &gatewayHarnessRoundTripper{}
	transport := benchmarkRewriteFunc(func(req *http.Request) (*http.Response, error) {
		if !strings.HasSuffix(req.URL.Path, ":streamGenerateContent") {
			return control.RoundTrip(req)
		}
		defer req.Body.Close()
		var request googleRequest
		if err := json.NewDecoder(req.Body).Decode(&request); err != nil {
			return nil, err
		}
		select {
		case wire <- request:
		default:
			return nil, errors.New("unexpected extra Google execution request")
		}
		return gatewayHarnessResponse(http.StatusOK,
			"data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"ok\"}]},\"finishReason\":\"STOP\"}]}\n\n",
			"text/event-stream"), nil
	})
	listener := newGatewayHarnessListener()
	composition := gatewayKeylessCompositionInput(t, home, transport, strings.NewReader(strings.Repeat("E", 4096)), listener.newServer)
	composition.clock = account.CreatedAt.Time
	runtime, err := composeGatewayServe(composition)
	if err != nil {
		t.Fatal(err)
	}
	client, address, _ := startGatewayKeylessServe(t, runtime, listener)
	t.Cleanup(client.CloseIdleConnections)
	for id, output := range want {
		body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"ping"}],"max_completion_tokens":%d}`, id, requested)
		status, _ := gatewayHarnessRequestWithStatus(t, client, address, http.MethodPost, "/v1/chat/completions", body, gatewayHarnessKey)
		if status != http.StatusOK {
			t.Fatalf("%s chat status=%d, want %d", id, status, http.StatusOK)
		}
		wireWant := output
		if output == 0 {
			wireWant = requested
		}
		select {
		case req := <-wire:
			got := req.Request.GenerationConfig.MaxOutputTokens
			if req.Model != id || got != wireWant {
				t.Fatalf("Google model=%s maxOutputTokens=%d, want %s/%d", req.Model, got, id, wireWant)
			}
		default:
			t.Fatalf("%s produced no Google execution request", id)
		}
	}
	if len(wire) != 0 {
		t.Fatal("unexpected extra Google execution request")
	}

	status, listing := gatewayHarnessRequestWithStatus(t, client, address, http.MethodGet, "/v1/models", "", gatewayHarnessKey)
	if status != http.StatusOK {
		t.Fatalf("model list status=%d, want %d", status, http.StatusOK)
	}
	assertModelOutputSurfaces(t, want, []byte(listing), openCodePath, openClawPath)
}

func modelOutputTestVariant(t *testing.T, id string, tokens uint64) models.ServingVariant {
	t.Helper()
	base := gatewayHarnessVariant(t, id)
	var output models.TokenLimit
	if tokens != 0 {
		var err error
		output, err = models.NewTokenLimit(tokens)
		if err != nil {
			t.Fatal(err)
		}
	}
	variant, err := models.NewServingVariant(models.ServingVariantInput{
		HostModelID:              base.HostModelID(),
		ProviderModelID:          base.ProviderModelID(),
		UpstreamExecutionModelID: base.UpstreamExecutionModelID(),
		FamilyID:                 base.FamilyID(),
		DisplayName:              base.DisplayName(),
		OutputTokenLimit:         output,
		Freshness:                base.Freshness(),
		Capabilities:             base.Capabilities(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return variant
}

func connectModelOutputPlatforms(t *testing.T, home string, account accounts.Account) (string, string) {
	t.Helper()
	openCodeDir := filepath.Join(home, "opencode")
	openClawDir := filepath.Join(home, "openclaw")
	bin := filepath.Join(home, "bin")
	for _, path := range []string{openCodeDir, openClawDir, bin} {
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	openClawPath := filepath.Join(openClawDir, "openclaw.json")
	t.Setenv("OPENCODE_CONFIG_DIR", openCodeDir)
	t.Setenv("OPENCLAW_CONFIG_PATH", openClawPath)
	t.Setenv("OPENCLAW_STATE_DIR", openClawDir)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+"/usr/bin:/bin:/usr/sbin:/sbin")
	if err := os.WriteFile(filepath.Join(bin, "openclaw"), []byte("#!/bin/sh\nprintf '{\"valid\":true}\\n'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	repository := gatewayKeylessStateRepository(t, home)
	state := gatewayKeylessStateLoad(t, repository)
	defer disposeGatewayStateSnapshot(&state)
	request := app.CommitRequest{ExpectedRevision: state.Revision, Accounts: state.Accounts}
	for _, fixture := range []struct{ id, sentinel string }{
		{opencode.PlatformID, gatewayHarnessKey},
		{openclaw.PlatformID, "SENTINEL_OPENCLAW_OUTPUT_KEY"},
	} {
		id, err := app.ParsePlatformID(fixture.id)
		if err != nil {
			t.Fatal(err)
		}
		key, err := app.NewPlatformGatewayKey([]byte(fixture.sentinel))
		if err != nil {
			t.Fatal(err)
		}
		defer key.Dispose()
		request.PlatformCredentials = append(request.PlatformCredentials, app.PlatformCredential{PlatformID: id, Generation: account.CredentialGeneration, GatewayKey: key})
		request.PlatformGenerationPreconditions = append(request.PlatformGenerationPreconditions, app.PlatformGenerationPrecondition{PlatformID: id, ExpectedPresence: false})
	}
	gatewayKeylessStateCommit(t, repository, request)
	resolver := composePlatformModelResolver(home, repository, composeProviderRegistry()).(*productionPlatformModelResolver)
	resolver.now = account.CreatedAt.Time
	registry, err := platforms.NewRegistryWithModelResolver(home, resolver)
	if err != nil {
		t.Fatal(err)
	}
	service, err := app.NewPlatformService(registry, &statePlatformKeyCoordinator{repository: repository})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{opencode.PlatformID, openclaw.PlatformID} {
		result, err := service.Reconcile(t.Context(), id, app.PlatformDesiredConnected)
		if err != nil || result.Status != app.PlatformApplyChanged {
			t.Fatalf("%s setup status=%s error=%v", id, result.Status, err)
		}
	}
	return filepath.Join(openCodeDir, "opencode.jsonc"), openClawPath
}

func assertModelOutputSurfaces(t *testing.T, want map[string]uint64, listing []byte, openCodePath, openClawPath string) {
	t.Helper()
	var gatewayModels struct {
		Data []struct {
			ID          string
			TopProvider struct {
				MaxTokens json.RawMessage `json:"max_completion_tokens"`
			} `json:"top_provider"`
		}
	}
	if err := json.Unmarshal(listing, &gatewayModels); err != nil {
		t.Fatal(err)
	}
	gatewayLimits := make(map[string]json.RawMessage, len(gatewayModels.Data))
	for _, model := range gatewayModels.Data {
		gatewayLimits[model.ID] = model.TopProvider.MaxTokens
	}
	assertAdvertisedOutputLimits(t, "/v1/models", gatewayLimits, len(gatewayModels.Data), want)

	var openCode struct {
		Providers map[string]struct {
			Models map[string]struct {
				Limit struct{ Output json.RawMessage }
			}
		}
	}
	if err := json.Unmarshal(readModelInputConfig(t, openCodePath), &openCode); err != nil {
		t.Fatal(err)
	}
	openCodeLimits := make(map[string]json.RawMessage)
	for id, model := range openCode.Providers[config.PlatformConnectionName].Models {
		openCodeLimits[id] = model.Limit.Output
	}
	assertAdvertisedOutputLimits(t, "OpenCode", openCodeLimits, len(openCodeLimits), want)

	var openClaw struct {
		Models struct {
			Providers map[string]struct {
				Models []struct {
					ID        string
					MaxTokens json.RawMessage
				}
			}
		}
	}
	if err := json.Unmarshal(readModelInputConfig(t, openClawPath), &openClaw); err != nil {
		t.Fatal(err)
	}
	clawModels := openClaw.Models.Providers[config.PlatformConnectionName].Models
	openClawLimits := make(map[string]json.RawMessage, len(clawModels))
	for _, model := range clawModels {
		openClawLimits[model.ID] = model.MaxTokens
	}
	assertAdvertisedOutputLimits(t, "OpenClaw", openClawLimits, len(clawModels), want)

	var stdout, stderr bytes.Buffer
	if exit := runModelsCommand([]string{"list", "--json"}, &stdout, &stderr, productionModelsComposer{}); exit != 0 || stderr.Len() != 0 {
		t.Fatalf("models list exit=%d stderr=%q", exit, stderr.String())
	}
	var cli struct {
		Models []struct {
			ID        string          `json:"host_model_id"`
			MaxTokens json.RawMessage `json:"output_token_limit"`
		}
	}
	if err := json.Unmarshal(stdout.Bytes(), &cli); err != nil {
		t.Fatal(err)
	}
	cliLimits := make(map[string]json.RawMessage, len(cli.Models))
	for _, model := range cli.Models {
		cliLimits[model.ID] = model.MaxTokens
	}
	assertAdvertisedOutputLimits(t, "w8ro models list", cliLimits, len(cli.Models), want)
}

func assertAdvertisedOutputLimits(t *testing.T, surface string, got map[string]json.RawMessage, rows int, want map[string]uint64) {
	t.Helper()
	if rows != len(want) || len(got) != len(want) {
		t.Fatalf("%s models=%d unique=%d, want %d", surface, rows, len(got), len(want))
	}
	for id, output := range want {
		raw, found := got[id]
		var expected []byte
		if output != 0 {
			expected = strconv.AppendUint(nil, output, 10)
		}
		if !found || !bytes.Equal(raw, expected) {
			t.Fatalf("%s %s output=%q, want %q from catalog input", surface, id, raw, expected)
		}
	}
}
