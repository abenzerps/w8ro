package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/fsperm"
	"github.com/abenzerps/w8ro/internal/platforms/hermes"
	"github.com/abenzerps/w8ro/internal/platforms/openclaw"
)

type platformCLIFakeComposer struct {
	id      string
	service platformCommandService
	err     error
	calls   int
}

func TestPlatformModelBlockGuidanceRequiresTypedCauseAndConnectedAction(t *testing.T) {
	const guidance = "No usable model list is available.\n" +
		"Run 'w8ro' in an interactive terminal to check accounts and refresh models, then retry.\n" +
		"For CLI usage, see 'w8ro account --help' and 'w8ro models --help'.\n"
	for _, test := range []struct {
		name, code string
		cause      error
		models     bool
	}{
		{"models", "opencode_plan_invalid", app.PlatformActionModelsUnavailable, true},
		{"openclaw_models", "openclaw_plan_invalid", app.PlatformActionModelsUnavailable, true},
		{"wrapped", "opencode_plan_invalid", fmt.Errorf("SENTINEL_PRIVATE: %w", app.PlatformActionModelsUnavailable), true},
		{"conflict", "opencode_plan_invalid", app.PlatformActionConfigConflict, false},
		{"unsupported", "opencode_plan_invalid", app.PlatformActionUnsupportedConfigFormat, false},
		{"missing", "opencode_plan_invalid", nil, false},
		{"untyped", "opencode_plan_invalid", errors.New("models_unavailable"), false},
		{"unknown", "opencode_plan_invalid", app.PlatformActionBlockReason("SENTINEL_PRIVATE /private/config"), false},
		{"io", "opencode_inspect_unavailable", errors.New("SENTINEL_IO"), false},
		{"cancel", "opencode_inspect_unavailable", context.Canceled, false},
		{"wrong_class", "opencode_apply_invalid", app.PlatformActionModelsUnavailable, false},
	} {
		for _, action := range []string{"setup", "repair", "remove", "status", "inspect"} {
			t.Run(test.name+"/"+action, func(t *testing.T) {
				err, errCreate := app.NewPlatformError(app.PlatformErrorCode(test.code), test.cause)
				if errCreate != nil {
					t.Fatal(errCreate)
				}
				service := &platformCLIFakeService{inspectErr: err, reconcileErr: err}
				composer := &platformCLIFakeComposer{id: "opencode", service: service}
				var out, stderr bytes.Buffer // Plain writers have no TTY or terminal escape capability.
				code := runPlatformCommand([]string{action, "opencode"}, &out, &stderr, composer)
				want := "w8ro: " + test.code + "\n"
				if test.models && (action == "setup" || action == "repair") {
					want += guidance
				}
				if code != 1 || out.Len() != 0 || stderr.String() != want || composer.calls != 1 {
					t.Fatalf("exit=%d out=%q error=%q", code, out.String(), stderr.String())
				}
				if action == "setup" || action == "repair" || action == "remove" {
					if service.reconcileCalls != 1 || service.inspectCalls != 0 {
						t.Fatal("error presentation performed a second inspection")
					}
				}
			})
		}
	}
	unknown := app.PlatformActionBlockReason("SENTINEL_PRIVATE /private/config")
	if unknown.Error() != "platform_action_block_unknown" || fmt.Sprintf("%v", unknown) != "platform_action_block_unknown" {
		t.Fatal("unknown blocker formatted private text")
	}
}

func (composer *platformCLIFakeComposer) PlatformID() string {
	return composer.id
}

func (composer *platformCLIFakeComposer) Compose(
	context.Context,
) (platformCommandService, error) {
	composer.calls++
	return composer.service, composer.err
}

type platformCLIFakeService struct {
	lastSync        app.PlatformModelSyncStatus
	inspected       app.PlatformInspection
	inspectErr      error
	applyResult     app.PlatformApplyResult
	reconcileErr    error
	inspectCalls    int
	reconcileCalls  int
	reconcileStates []app.PlatformDesiredState
}

func (service *platformCLIFakeService) Status(ctx context.Context) (app.PlatformInspection, app.PlatformModelSyncStatus, error) {
	inspected, err := service.Inspect(ctx)
	return inspected, service.lastSync, err
}

type platformCLIInspectionFixture struct {
	view app.PlatformInspectionView
}

func (fixture platformCLIInspectionFixture) View() app.PlatformInspectionView {
	return fixture.view
}

func (service *platformCLIFakeService) Inspect(
	context.Context,
) (app.PlatformInspection, error) {
	service.inspectCalls++
	return service.inspected, service.inspectErr
}

func (service *platformCLIFakeService) Reconcile(
	_ context.Context,
	desired app.PlatformDesiredState,
) (app.PlatformApplyResult, error) {
	service.reconcileCalls++
	service.reconcileStates = append(service.reconcileStates, desired)
	return service.applyResult, service.reconcileErr
}

func TestPlatformCommandExactHarnessMatrix(t *testing.T) {
	absent := absentHermesResult(t)
	for _, test := range []struct {
		action  string
		desired app.PlatformDesiredState
	}{
		{action: "inspect"},
		{action: "status"},
		{action: "setup", desired: app.PlatformDesiredConnected},
		{action: "repair", desired: app.PlatformDesiredConnected},
		{action: "remove", desired: app.PlatformDesiredDisconnected},
	} {
		t.Run(test.action, func(t *testing.T) {
			service := &platformCLIFakeService{
				inspected: absent,
				applyResult: app.PlatformApplyResult{
					PlatformID:         hermes.PlatformID,
					Status:             app.PlatformApplyChanged,
					EndpointVisibility: app.PlatformEndpointVisible,
					CredentialAction:   app.PlatformCredentialReused,
				},
			}
			if test.desired == app.PlatformDesiredDisconnected {
				service.applyResult.EndpointVisibility = app.PlatformEndpointAbsent
				service.applyResult.CredentialAction = app.PlatformCredentialRemoved
			}
			composer := &platformCLIFakeComposer{
				id: hermes.PlatformID, service: service,
			}
			var stdout, stderr bytes.Buffer
			code := runPlatformCommand(
				[]string{test.action, hermes.PlatformID},
				&stdout,
				&stderr,
				composer,
			)
			if code != 0 || stderr.Len() != 0 || composer.calls != 1 {
				t.Fatalf(
					"result = %d/%q/%q compose=%d",
					code,
					stdout.String(),
					stderr.String(),
					composer.calls,
				)
			}
			if test.desired == "" {
				if service.inspectCalls != 1 || service.reconcileCalls != 0 {
					t.Fatalf("calls = inspect:%d reconcile:%d", service.inspectCalls, service.reconcileCalls)
				}
			} else if service.inspectCalls != 0 ||
				service.reconcileCalls != 1 ||
				len(service.reconcileStates) != 1 ||
				service.reconcileStates[0] != test.desired {
				t.Fatalf(
					"calls = inspect:%d reconcile:%d states:%v",
					service.inspectCalls,
					service.reconcileCalls,
					service.reconcileStates,
				)
			}
		})
	}

	for name, args := range map[string][]string{

		"missing platform": {"inspect"},
		"wrong platform":   {"inspect", "other"},
		"extra":            {"inspect", "hermes", "extra"},
		"unknown op":       {"enable", "hermes"},
		"wrong order":      {"hermes", "inspect"},
	} {
		t.Run(name, func(t *testing.T) {
			composer := &platformCLIFakeComposer{
				id: hermes.PlatformID,
				service: &platformCLIFakeService{
					inspected: absent,
				},
			}
			var stdout, stderr bytes.Buffer
			code := runPlatformCommand(args, &stdout, &stderr, composer)
			if code != 2 || stdout.Len() != 0 ||
				stderr.String() != expectedCommandUsage("platform", args) ||
				composer.calls != 0 {
				t.Fatalf(
					"result = %d/%q/%q compose=%d",
					code,
					stdout.String(),
					stderr.String(),
					composer.calls,
				)
			}
		})
	}
}

func TestPlatformCommandErrorsAreTypedAndSecretFree(t *testing.T) {
	secret := "SENTINEL_PRIVATE_PLATFORM_DETAIL"
	service := &platformCLIFakeService{
		reconcileErr: errors.New(secret),
	}
	composer := &platformCLIFakeComposer{
		id: hermes.PlatformID, service: service,
	}
	var stdout, stderr bytes.Buffer
	code := runPlatformCommand(
		[]string{"setup", hermes.PlatformID},
		&stdout,
		&stderr,
		composer,
	)
	if code != 1 || stdout.Len() != 0 ||
		stderr.String() != "w8ro: hermes_apply_unavailable\n" ||
		bytes.Contains(stderr.Bytes(), []byte(secret)) {
		t.Fatalf("result = %d/%q/%q", code, stdout.String(), stderr.String())
	}
}

func TestPlatformCommandHermesGrammarIsExact(t *testing.T) {
	absent := absentHermesResult(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	adapter, err := hermes.New()
	if err != nil {
		t.Fatal(err)
	}
	configDir := filepath.Join(home, ".hermes")
	if err := os.Mkdir(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		filepath.Join(configDir, "config.yaml"),
		[]byte("providers: {}\n"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}
	inspected, err := adapter.Inspect(context.Background())
	if err != nil {
		t.Fatalf("inspect = %#v/%v", inspected, err)
	}
	fallback := app.PlatformHostFallbackNoBypass
	visibleInspected := platformCLIInspectionFixture{view: app.PlatformInspectionView{
		PlatformID:         hermes.PlatformID,
		Presence:           app.PlatformPresencePresent,
		EndpointVisibility: app.PlatformEndpointVisible,
		HostFallback:       &fallback,
	}}

	tests := []struct {
		name      string
		action    string
		inspected app.PlatformInspection
		apply     app.PlatformApplyResult
		wantLine  string
	}{
		{
			name:      "inspect_absent",
			action:    "inspect",
			inspected: absent,
			wantLine:  "platform hermes inspect absent absent unknown\n",
		},
		{
			name:      "status_present_absent",
			action:    "status",
			inspected: inspected,
			wantLine:  "platform hermes status present absent no_bypass\n",
		},
		{
			name:      "status_visible_no_next",
			action:    "status",
			inspected: visibleInspected,
			wantLine:  "platform hermes status present visible no_bypass\n",
		},
		{
			name:      "setup_reused",
			action:    "setup",
			inspected: inspected,
			apply: app.PlatformApplyResult{
				PlatformID:         hermes.PlatformID,
				Status:             app.PlatformApplyChanged,
				EndpointVisibility: app.PlatformEndpointVisible,
				CredentialAction:   app.PlatformCredentialReused,
			},
			wantLine: "platform hermes setup changed visible reused\n",
		},
		{
			name:      "setup_generated",
			action:    "setup",
			inspected: inspected,
			apply: app.PlatformApplyResult{
				PlatformID:         hermes.PlatformID,
				Status:             app.PlatformApplyChanged,
				EndpointVisibility: app.PlatformEndpointVisible,
				CredentialAction:   app.PlatformCredentialGenerated,
			},
			wantLine: "platform hermes setup changed visible generated\n",
		},
		{
			name:      "repair_noop",
			action:    "repair",
			inspected: inspected,
			apply: app.PlatformApplyResult{
				PlatformID:         hermes.PlatformID,
				Status:             app.PlatformApplyNoOp,
				EndpointVisibility: app.PlatformEndpointVisible,
				CredentialAction:   app.PlatformCredentialReused,
			},
			wantLine: "platform hermes repair no_op visible reused\n",
		},
		{
			name:      "remove_changed",
			action:    "remove",
			inspected: inspected,
			apply: app.PlatformApplyResult{
				PlatformID:         hermes.PlatformID,
				Status:             app.PlatformApplyChanged,
				EndpointVisibility: app.PlatformEndpointAbsent,
				CredentialAction:   app.PlatformCredentialRemoved,
			},
			wantLine: "platform hermes remove changed absent removed\n",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			service := &platformCLIFakeService{
				inspected:   test.inspected,
				applyResult: test.apply,
			}
			composer := &platformCLIFakeComposer{
				id: hermes.PlatformID, service: service,
			}
			var stdout, stderr bytes.Buffer
			code := runPlatformCommand(
				[]string{test.action, hermes.PlatformID},
				&stdout,
				&stderr,
				composer,
			)
			if code != 0 || stdout.String() != test.wantLine ||
				stderr.Len() != 0 {
				t.Fatalf(
					"result = %d/%q/%q want %q",
					code,
					stdout.String(),
					stderr.String(),
					test.wantLine,
				)
			}
		})
	}
}

func TestPlatformCommandOmitsUnavailableOptionalCapabilities(t *testing.T) {
	inspected := platformCLIInspectionFixture{view: app.PlatformInspectionView{
		PlatformID:         openclaw.PlatformID,
		Presence:           app.PlatformPresenceAbsent,
		EndpointVisibility: app.PlatformEndpointAbsent,
	}}
	for _, test := range []struct {
		action   string
		applied  app.PlatformApplyResult
		wantLine string
	}{
		{
			action:   "inspect",
			wantLine: "platform openclaw inspect absent absent unknown\n",
		},
		{
			action:   "status",
			wantLine: "platform openclaw status absent absent unknown\n",
		},
		{
			action: "setup",
			applied: app.PlatformApplyResult{
				PlatformID:         openclaw.PlatformID,
				Status:             app.PlatformApplyChanged,
				EndpointVisibility: app.PlatformEndpointVisible,
				CredentialAction:   app.PlatformCredentialReused,
			},
			wantLine: "platform openclaw setup changed visible reused\n",
		},
		{
			action: "repair",
			applied: app.PlatformApplyResult{
				PlatformID:         openclaw.PlatformID,
				Status:             app.PlatformApplyNoOp,
				EndpointVisibility: app.PlatformEndpointVisible,
				CredentialAction:   app.PlatformCredentialReused,
			},
			wantLine: "platform openclaw repair no_op visible reused\n",
		},
	} {
		t.Run(test.action, func(t *testing.T) {
			service := &platformCLIFakeService{
				inspected:   inspected,
				applyResult: test.applied,
			}
			composer := &platformCLIFakeComposer{
				id: openclaw.PlatformID, service: service,
			}
			var stdout, stderr bytes.Buffer
			code := runPlatformCommand(
				[]string{test.action, openclaw.PlatformID},
				&stdout,
				&stderr,
				composer,
			)
			if code != 0 || stdout.String() != test.wantLine || stderr.Len() != 0 {
				t.Fatalf(
					"optional capability result = %d/%q/%q, want %q",
					code,
					stdout.String(),
					stderr.String(),
					test.wantLine,
				)
			}
		})
	}
}

func TestProductionPlatformCLISurfaceInspectsEveryRegisteredPlatform(t *testing.T) {
	home := platformServiceHarnessHome(t)
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	unsetPlatformCLIEnvironment(t, "OPENCLAW_CONFIG_PATH")
	unsetPlatformCLIEnvironment(t, "OPENCLAW_STATE_DIR")
	unsetPlatformCLIEnvironment(t, "OPENCODE_CONFIG_DIR")
	before := captureProcessTree(t, home)

	want := map[string]map[string]string{
		hermes.PlatformID: {
			"inspect": "platform hermes inspect absent absent unknown models=not_connected\n",
			"status":  "platform hermes status absent absent unknown models=not_connected last_sync=unavailable last_sync_code=platform_model_sync_status_unavailable\n",
		},
		openclaw.PlatformID: {
			"inspect": "platform openclaw inspect absent absent unknown models=not_connected connected_action_reason=models_unavailable\n",
			"status":  "platform openclaw status absent absent unknown models=not_connected connected_action_reason=models_unavailable last_sync=unavailable last_sync_code=platform_model_sync_status_unavailable\n",
		},
	}
	want["opencode"] = map[string]string{"inspect": "platform opencode inspect absent absent unknown models=not_connected connected_action_reason=models_unavailable\n", "status": "platform opencode status absent absent unknown models=not_connected connected_action_reason=models_unavailable last_sync=unavailable last_sync_code=platform_model_sync_status_unavailable\n"}
	descriptors := composePlatformDescriptors()
	if len(descriptors) != len(want) {
		t.Fatalf("registered platform count = %d, want %d", len(descriptors), len(want))
	}
	composer := productionPlatformComposer{}
	for _, descriptor := range descriptors {
		outputs, ok := want[descriptor.ID]
		if !ok {
			t.Fatalf("registered platform %q has no CLI expectation", descriptor.ID)
		}
		for _, action := range []string{"inspect", "status"} {
			var stdout, stderr bytes.Buffer
			code := runPlatformCommand(
				[]string{action, descriptor.ID},
				&stdout,
				&stderr,
				composer,
			)
			if code != 0 || stdout.String() != outputs[action] || stderr.Len() != 0 {
				t.Fatalf(
					"%s %s = %d/%q/%q, want %q",
					action,
					descriptor.ID,
					code,
					stdout.String(),
					stderr.String(),
					outputs[action],
				)
			}
		}
	}
	if after := captureProcessTree(t, home); !reflect.DeepEqual(before, after) {
		t.Fatalf("production inspect/status mutated isolated HOME: before=%#v after=%#v", before, after)
	}

	opencodeDirectory := filepath.Join(home, ".config", "opencode")
	if err := os.MkdirAll(opencodeDirectory, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		filepath.Join(opencodeDirectory, "opencode.jsonc"),
		[]byte("{}\n"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}
	var presentStdout, presentStderr bytes.Buffer
	if code := runPlatformCommand(
		[]string{"status", "opencode"},
		&presentStdout,
		&presentStderr,
		composer,
	); code != 0 ||
		presentStdout.String() != "platform opencode status present absent unknown models=not_connected connected_action_reason=models_unavailable last_sync=unavailable last_sync_code=platform_model_sync_status_unavailable\n" ||
		presentStderr.Len() != 0 {
		t.Fatalf(
			"opencode status with per-test config = %d/%q/%q",
			code,
			presentStdout.String(),
			presentStderr.String(),
		)
	}
}

func unsetPlatformCLIEnvironment(t *testing.T, name string) {
	t.Helper()
	value, present := os.LookupEnv(name)
	if err := os.Unsetenv(name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		var err error
		if present {
			err = os.Setenv(name, value)
		} else {
			err = os.Unsetenv(name)
		}
		if err != nil {
			t.Error(err)
		}
	})
}

func absentHermesResult(t *testing.T) hermes.InspectResult {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	adapter, err := hermes.New()
	if err != nil {
		t.Fatal(err)
	}
	result, err := adapter.Inspect(context.Background())
	if err != nil || !result.IsAbsent() {
		t.Fatalf("Inspect() = %#v, %v", result, err)
	}
	return result
}

func TestPlatformCliRejectsReversedActionResult(t *testing.T) {
	absent := absentHermesResult(t)
	disconnectedResult := app.PlatformApplyResult{
		PlatformID:         hermes.PlatformID,
		Status:             app.PlatformApplyChanged,
		EndpointVisibility: app.PlatformEndpointAbsent,
		CredentialAction:   app.PlatformCredentialRemoved,
	}
	connectedResult := app.PlatformApplyResult{
		PlatformID:         hermes.PlatformID,
		Status:             app.PlatformApplyChanged,
		EndpointVisibility: app.PlatformEndpointVisible,
		CredentialAction:   app.PlatformCredentialReused,
	}
	tests := []struct {
		name     string
		action   string
		apply    app.PlatformApplyResult
		wantCode string
	}{
		{
			name:     "setup with disconnected result",
			action:   "setup",
			apply:    disconnectedResult,
			wantCode: string(hermes.CodeApplyUnavailable),
		},
		{
			name:     "repair with disconnected result",
			action:   "repair",
			apply:    disconnectedResult,
			wantCode: string(hermes.CodeApplyUnavailable),
		},
		{
			name:     "remove with connected result",
			action:   "remove",
			apply:    connectedResult,
			wantCode: string(hermes.CodeApplyUnavailable),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			service := &platformCLIFakeService{
				inspected:   absent,
				applyResult: test.apply,
			}
			composer := &platformCLIFakeComposer{
				id: hermes.PlatformID, service: service,
			}
			var stdout, stderr bytes.Buffer
			code := runPlatformCommand(
				[]string{test.action, hermes.PlatformID},
				&stdout,
				&stderr,
				composer,
			)
			if code != 1 || stdout.Len() != 0 ||
				stderr.String() != "w8ro: "+test.wantCode+"\n" {
				t.Fatalf(
					"reversed result = %d/%q/%q want %q",
					code,
					stdout.String(),
					stderr.String(),
					test.wantCode,
				)
			}
		})
	}
}

func TestPlatformCliValidatorRejectsNoOpWithMaterialKeyAction(t *testing.T) {
	invalid := []app.PlatformApplyResult{
		{
			PlatformID: hermes.PlatformID, Status: app.PlatformApplyNoOp,
			EndpointVisibility: app.PlatformEndpointVisible,
			CredentialAction:   app.PlatformCredentialGenerated,
		},
		{
			PlatformID: hermes.PlatformID, Status: app.PlatformApplyNoOp,
			EndpointVisibility: app.PlatformEndpointAbsent,
			CredentialAction:   app.PlatformCredentialRemoved,
		},
	}
	for _, result := range invalid {
		if result.Validate() == nil {
			t.Fatalf("NoOp with material key action accepted: %+v", result)
		}
	}
	valid := []app.PlatformApplyResult{
		{
			PlatformID: hermes.PlatformID, Status: app.PlatformApplyChanged,
			EndpointVisibility: app.PlatformEndpointVisible,
			CredentialAction:   app.PlatformCredentialGenerated,
		},
		{
			PlatformID: hermes.PlatformID, Status: app.PlatformApplyChanged,
			EndpointVisibility: app.PlatformEndpointAbsent,
			CredentialAction:   app.PlatformCredentialRemoved,
		},
	}
	for _, result := range valid {
		if result.Validate() != nil {
			t.Fatalf("Changed with material key action rejected: %+v", result)
		}
	}
}

func TestPlatformErrorClassification16SuffixesAndUnknownFailSafe(t *testing.T) {
	// Empty-ID fallback
	if code := defaultPlatformErrorCode("", platformActionInspect); code != "platform_inspect_unavailable" {
		t.Fatalf("defaultPlatformErrorCode inspect = %q want platform_inspect_unavailable", code)
	}
	if code := defaultPlatformErrorCode("", platformActionSetup); code != "platform_apply_unavailable" {
		t.Fatalf("defaultPlatformErrorCode apply = %q want platform_apply_unavailable", code)
	}

	suffixes := []struct {
		suffix string
		class  platformErrorClass
	}{
		{"_inspect_invalid", platformErrorClassInspectInvalid},
		{"_inspect_too_large", platformErrorClassInspectTooLarge},
		{"_inspect_unavailable", platformErrorClassInspectUnavailable},
		{"_inspect_unsupported", platformErrorClassInspectUnsupported},
		{"_plan_invalid", platformErrorClassPlanInvalid},
		{"_apply_invalid", platformErrorClassApplyInvalid},
		{"_apply_stale", platformErrorClassApplyStale},
		{"_apply_unavailable", platformErrorClassApplyUnavailable},
		{"_apply_unsupported", platformErrorClassApplyUnsupported},
		{"_apply_verification_failed", platformErrorClassApplyVerificationFailed},
		{"_apply_uncertain", platformErrorClassApplyUncertain},
		{"_apply_partial_mutation", platformErrorClassApplyPartialMutation},
		{"_validation_unavailable", platformErrorClassValidationUnavailable},
		{"_home_missing", platformErrorClassHomeMissing},
		{"_home_unsafe", platformErrorClassHomeUnsafe},
		{"_directory_unsafe", platformErrorClassDirectoryUnsafe},
	}
	if len(suffixes) != 16 {
		t.Fatalf("expected exact 16 suffixes, got %d", len(suffixes))
	}

	prefixes := []string{"hermes", "openclaw", "synthetic"}
	for _, p := range prefixes {
		for _, s := range suffixes {
			codeStr := p + s.suffix
			class := classifyPlatformErrorCode(codeStr)
			if class != s.class {
				t.Errorf("classifyPlatformErrorCode(%q) = %v want %v", codeStr, class, s.class)
			}
			if !validPlatformCode(app.PlatformErrorCode(codeStr)) {
				t.Errorf("validPlatformCode(%q) = false want true", codeStr)
			}

			// Typed error test
			pe, err := app.NewPlatformError(app.PlatformErrorCode(codeStr), nil)
			if err != nil {
				t.Fatal(err)
			}
			classifiedClass, classifiedErr, ok := classifyPlatformError(pe)
			if !ok || classifiedClass != s.class || classifiedErr != pe {
				t.Errorf("classifyPlatformError(%q) = %v, %v, %v want %v, %v, true", codeStr, classifiedClass, classifiedErr, ok, s.class, pe)
			}
		}
	}

	// Unknown and malformed cases (including invalid PlatformErrorCode syntax)
	for _, c := range []string{
		"",
		"unknown",
		"synthetic_something_else",
		"hermes_unknown",
		"openclaw_not_a_suffix",
		"invalid",
		"_unknown_suffix",
		"_apply_invalid",
		"_inspect_invalid",
		"_validation_unavailable",
		"bad-prefix_apply_invalid",
		"123_apply_invalid",
		"UPPER_apply_invalid",
	} {
		if class := classifyPlatformErrorCode(c); class != platformErrorClassUnknown {
			t.Errorf("classifyPlatformErrorCode(%q) = %v want platformErrorClassUnknown", c, class)
		}
		if validPlatformCode(app.PlatformErrorCode(c)) {
			t.Errorf("validPlatformCode(%q) = true want false", c)
		}
	}

	// Non-PlatformError
	if class, _, ok := classifyPlatformError(errors.New("generic error")); ok || class != platformErrorClassUnknown {
		t.Fatalf("classifyPlatformError(generic) = %v, %v want unknown, false", class, ok)
	}
	if class, _, ok := classifyPlatformError(nil); ok || class != platformErrorClassUnknown {
		t.Fatalf("classifyPlatformError(nil) = %v, %v want unknown, false", class, ok)
	}
}

type platformCLIFakeDescriptorService struct {
	platformCLIFakeService
	descriptor app.PlatformDescriptor
}

func (service *platformCLIFakeDescriptorService) Descriptor() app.PlatformDescriptor {
	if service == nil {
		return app.PlatformDescriptor{}
	}
	return service.descriptor
}

const platformHomePrivateSentinel = "SENTINEL_PRIVATE_HOME_DETAIL"

func TestPlatformCommandHomeCodeGuidanceIsExact(t *testing.T) {
	descriptor := hermes.PlatformRegistration().Descriptor
	for _, test := range []struct {
		action   string
		code     string
		guidance string
	}{
		{
			action:   "setup",
			code:     "hermes_home_missing",
			guidance: "Initialize Hermes Agent with its supported setup flow, then retry.\n",
		},
		{
			action:   "repair",
			code:     "hermes_home_unsafe",
			guidance: "The Hermes Agent configuration directory must be a real directory owned by the current user with mode 0700; w8ro does not create, modify permissions on, or delete it.\n",
		},
		{
			action:   "remove",
			code:     "hermes_home_missing",
			guidance: "Initialize Hermes Agent with its supported setup flow, then retry.\n",
		},
		{
			action:   "remove",
			code:     "hermes_home_unsafe",
			guidance: "The Hermes Agent configuration directory must be a real directory owned by the current user with mode 0700; w8ro does not create, modify permissions on, or delete it.\n",
		},
	} {
		t.Run(test.action+"_"+test.code, func(t *testing.T) {
			typed, err := app.NewPlatformError(
				app.PlatformErrorCode(test.code),
				errors.New(platformHomePrivateSentinel),
			)
			if err != nil {
				t.Fatal(err)
			}
			service := &platformCLIFakeDescriptorService{
				platformCLIFakeService: platformCLIFakeService{reconcileErr: typed},
				descriptor:             descriptor,
			}
			composer := &platformCLIFakeComposer{
				id: hermes.PlatformID, service: service,
			}
			var stdout, stderr bytes.Buffer
			code := runPlatformCommand(
				[]string{test.action, hermes.PlatformID},
				&stdout,
				&stderr,
				composer,
			)
			want := "w8ro: " + test.code + "\n" + test.guidance
			if code != 1 || stdout.Len() != 0 || stderr.String() != want {
				t.Fatalf(
					"result = %d/%q/%q want 1/%q",
					code,
					stdout.String(),
					stderr.String(),
					want,
				)
			}
			if bytes.Contains(stderr.Bytes(), []byte(platformHomePrivateSentinel)) {
				t.Fatalf("stderr leaked private detail: %q", stderr.String())
			}
		})
	}

	// A composed service without descriptor metadata keeps the code line only.
	t.Run("descriptor_absent_keeps_code_only", func(t *testing.T) {
		typed, err := app.NewPlatformError(
			app.PlatformErrorCode("hermes_home_missing"),
			errors.New(platformHomePrivateSentinel),
		)
		if err != nil {
			t.Fatal(err)
		}
		service := &platformCLIFakeService{reconcileErr: typed}
		composer := &platformCLIFakeComposer{
			id: hermes.PlatformID, service: service,
		}
		var stdout, stderr bytes.Buffer
		code := runPlatformCommand(
			[]string{"setup", hermes.PlatformID},
			&stdout,
			&stderr,
			composer,
		)
		if code != 1 || stdout.Len() != 0 ||
			stderr.String() != "w8ro: hermes_home_missing\n" {
			t.Fatalf("result = %d/%q/%q", code, stdout.String(), stderr.String())
		}
	})
}

func TestPlatformCommandFreshMissingHomeEndToEnd(t *testing.T) {
	home := platformServiceHarnessHome(t)
	t.Setenv("HOME", home)
	composer := productionPlatformComposer{}

	var stdout, stderr bytes.Buffer
	code := runPlatformCommand(
		[]string{"setup", hermes.PlatformID},
		&stdout,
		&stderr,
		composer,
	)
	want := "w8ro: hermes_home_missing\n" +
		"Initialize Hermes Agent with its supported setup flow, then retry.\n"
	if code != 1 || stdout.Len() != 0 || stderr.String() != want {
		t.Fatalf("fresh missing home = %d/%q/%q want 1/%q", code, stdout.String(), stderr.String(), want)
	}
	for _, absent := range []string{
		filepath.Join(home, ".hermes"),
		filepath.Join(home, ".w8ro"),
	} {
		if _, err := os.Lstat(absent); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("fresh missing home run created %q: %v", absent, err)
		}
	}
}

func TestPlatformHelpMatchesRegisteredDescriptorIDs(t *testing.T) {
	descriptors := composePlatformDescriptors()
	if len(descriptors) == 0 {
		t.Fatal("no registered platform descriptors")
	}
	ids := make([]string, 0, len(descriptors))
	for _, descriptor := range descriptors {
		if descriptor.Validate() != nil || len(ids) > 0 && ids[len(ids)-1] >= descriptor.ID {
			t.Fatal("platform descriptors must be valid, unique, and in stable ID order")
		}
		ids = append(ids, descriptor.ID)
	}
	choices := strings.Join(ids, "|")
	for _, action := range []string{"", "inspect", "setup", "status", "repair", "remove"} {
		t.Run(action, func(t *testing.T) {
			args := []string{"--help"}
			path := "platform <action>"
			if action != "" {
				args = []string{action, "--help"}
				path = "platform " + action
			}
			var stdout, stderr bytes.Buffer
			if code := runPlatformCommand(args, &stdout, &stderr, nil); code != 0 || stderr.Len() != 0 {
				t.Fatalf("platform help = %d/%q", code, stderr.String())
			}
			_, tail, ok := strings.Cut(stdout.String(), "\nUsage:\n")
			if !ok {
				t.Fatal("missing usage block")
			}
			usage, _, ok := strings.Cut(tail, "\n\n")
			want := "  w8ro " + path + " " + choices
			if action == "status" {
				want += " [--json]"
			}
			if !ok || usage != want {
				t.Fatalf("usage = %q, want registered platform choices %q", usage, want)
			}
		})
	}
}

func TestPlatformCommandModelListStatus(t *testing.T) {
	for _, status := range []app.PlatformModelListStatus{app.PlatformModelListCurrent, app.PlatformModelListPending, app.PlatformModelListBlocked, app.PlatformModelListUnavailable, app.PlatformModelListNotConnected} {
		service := &platformCLIFakeService{inspected: platformCLIInspectionFixture{view: app.PlatformInspectionView{PlatformID: openclaw.PlatformID, Presence: app.PlatformPresencePresent, EndpointVisibility: app.PlatformEndpointVisible, ModelList: status}}}
		composer := &platformCLIFakeComposer{id: openclaw.PlatformID, service: service}
		var out, err bytes.Buffer
		if code := runPlatformCommand([]string{"status", openclaw.PlatformID}, &out, &err, composer); code != 0 || !strings.Contains(out.String(), " models="+string(status)+" last_sync=") {
			t.Fatalf("status output=%q error=%q", out.String(), err.String())
		}
	}
}

func TestPlatformDirectoryUnsafeCodeGuidance(t *testing.T) {
	home := serviceLockTestHome(t)
	t.Setenv("HOME", home)
	for _, identity := range []struct{ id, name string }{{"hermes", "Hermes Agent"}, {"openclaw", "OpenClaw"}, {"opencode", "OpenCode"}, {"synthetic", "Synthetic platform"}} {
		descriptor := hermes.PlatformRegistration().Descriptor
		descriptor.ID = identity.id
		descriptor.DisplayName = identity.name
		descriptor.ModelSyncErrorCodes = nil
		for _, action := range []string{"inspect", "status", "setup", "repair", "remove"} {
			t.Run(descriptor.DisplayName+"_"+action, func(t *testing.T) {
				code := descriptor.ID + "_directory_unsafe"
				typed, err := app.NewPlatformError(app.PlatformErrorCode(code), &fsperm.Violation{Path: filepath.Join(home, ".config"), Scope: fsperm.ScopeAncestor})
				if err != nil {
					t.Fatal(err)
				}
				service := &platformCLIFakeDescriptorService{platformCLIFakeService: platformCLIFakeService{reconcileErr: typed, inspectErr: typed}, descriptor: descriptor}
				composer := &platformCLIFakeComposer{id: descriptor.ID, service: service}
				var stdout, stderr bytes.Buffer
				exit := runPlatformCommand([]string{action, descriptor.ID}, &stdout, &stderr, composer)
				want := "w8ro: " + code + "\nThe " + descriptor.DisplayName + " configuration path must have parent directories owned by the current user or root; other-write requires the sticky bit. w8ro does not change directory permissions.\n"
				if exit != 1 || stdout.Len() != 0 || stderr.String() != want {
					t.Fatalf("exit=%d stdout=%q stderr=%q", exit, stdout.String(), stderr.String())
				}
			})
		}
	}
}

func TestPlatformConnectionIssueExactCLIAndSecretRejection(t *testing.T) {
	for _, id := range []string{"hermes", "openclaw", "opencode"} {
		for _, action := range []string{"status", "inspect"} {
			for _, issue := range []app.PlatformConnectionIssue{app.PlatformIssueConfigUnsafe, app.PlatformIssueConfigInvalid, app.PlatformIssueKeyMissing, app.PlatformIssueKeyMismatch, app.PlatformIssueConfigPermissions, "SENTINEL_PLATFORM_PRIVATE_KEY"} {
				t.Run(id+"/"+action+"/"+string(issue), func(t *testing.T) {
					view := app.PlatformInspectionView{PlatformID: id, Presence: app.PlatformPresencePresent, EndpointVisibility: app.PlatformEndpointMisconfigured, ConnectionIssue: issue}
					service := &platformCLIFakeService{inspected: platformCLIInspectionFixture{view: view}}
					composer := &platformCLIFakeComposer{id: id, service: service}
					var out, err bytes.Buffer
					code := runPlatformCommand([]string{action, id}, &out, &err, composer)
					if issue == "SENTINEL_PLATFORM_PRIVATE_KEY" {
						if code == 0 || out.Len() != 0 || strings.Contains(err.String(), string(issue)) {
							t.Fatal("unknown issue leaked")
						}
						return
					}
					expected := "platform " + id + " " + action + " present misconfigured unknown issue=" + string(issue)
					if issue != app.PlatformIssueConfigUnsafe {
						expected += " next=\"w8ro platform repair " + id + "\""
					}
					expected += "\n"
					if code != 0 || err.Len() != 0 || out.String() != expected {
						t.Fatalf("output=%q error=%q code=%d", out.String(), err.String(), code)
					}
				})
			}
		}
	}
}

func TestPlatformActionReasonCLIIsExactAndSecretFree(t *testing.T) {
	for _, id := range []string{"hermes", "openclaw", "opencode"} {
		for _, action := range []string{"status", "inspect"} {
			for _, test := range []struct {
				name                    string
				issue                   app.PlatformConnectionIssue
				connected, disconnected app.PlatformActionBlockReason
				models                  app.PlatformModelListStatus
				valid                   bool
			}{
				{name: "healthy_legacy", connected: app.PlatformActionUnsupportedConfigFormat, disconnected: app.PlatformActionUnsupportedConfigFormat, valid: true},
				{name: "blocked_key", issue: app.PlatformIssueKeyMissing, connected: app.PlatformActionUnsupportedConfigFormat, disconnected: app.PlatformActionUnsupportedConfigFormat, valid: true},
				{name: "models", connected: app.PlatformActionModelsUnavailable, models: app.PlatformModelListActionRequired, valid: true},
				{name: "issue_and_models", issue: app.PlatformIssueKeyMismatch, connected: app.PlatformActionModelsUnavailable, models: app.PlatformModelListActionRequired, valid: true},
				{name: "unsafe_config", issue: app.PlatformIssueConfigUnsafe, models: app.PlatformModelListActionRequired, valid: true},
				{name: "unknown_connected", connected: "SENTINEL_PRIVATE_KEY /private/config"},
				{name: "unknown_disconnected", disconnected: "SENTINEL_PRIVATE_KEY /private/config"},
				{name: "models_cannot_block_remove", disconnected: app.PlatformActionModelsUnavailable},
			} {
				t.Run(id+"/"+action+"/"+test.name, func(t *testing.T) {
					view := app.PlatformInspectionView{PlatformID: id, Presence: app.PlatformPresencePresent, EndpointVisibility: app.PlatformEndpointVisible, ConnectionIssue: test.issue, ConnectedActionReason: test.connected, DisconnectedActionReason: test.disconnected, ModelList: test.models}
					visibility := "visible"
					if test.issue != "" {
						view.EndpointVisibility = app.PlatformEndpointMisconfigured
						visibility = "misconfigured"
					}
					if test.models == app.PlatformModelListActionRequired {
						view.ModelListReason = "openclaw_cli_unavailable"
					}
					service := &platformCLIFakeService{inspected: platformCLIInspectionFixture{view: view}}
					var out, stderr bytes.Buffer
					code := runPlatformCommand([]string{action, id}, &out, &stderr, &platformCLIFakeComposer{id: id, service: service})
					if !test.valid {
						if code == 0 || out.Len() != 0 || strings.Contains(stderr.String(), "SENTINEL") || strings.Contains(stderr.String(), "/private/") {
							t.Fatal("invalid reason escaped validation")
						}
						return
					}
					want := "platform " + id + " " + action + " present " + visibility + " unknown"
					next := ""
					if test.issue != app.PlatformIssueConfigUnsafe && (test.issue != "" || test.models == app.PlatformModelListActionRequired) {
						command := "status"
						if test.connected == "" {
							command = "repair"
						}
						next = " next=\"w8ro platform " + command + " " + id + "\""
					}
					if test.models != "" {
						want += " models=" + string(test.models) + " reason=openclaw_cli_unavailable" + next
					}
					if test.issue != "" {
						want += " issue=" + string(test.issue)
						if test.models == "" {
							want += next
						}
					}
					if test.connected != "" {
						want += " connected_action_reason=" + string(test.connected)
					}
					if test.disconnected != "" {
						want += " disconnected_action_reason=" + string(test.disconnected)
					}
					if action == "status" && test.models != "" {
						want += " last_sync=unavailable last_sync_code=platform_model_sync_status_unavailable"
					}
					want += "\n"
					if code != 0 || stderr.Len() != 0 || out.String() != want {
						t.Fatalf("code=%d out=%q stderr=%q want=%q", code, out.String(), stderr.String(), want)
					}
				})
			}
		}
	}
}

func TestPlatformCLIUnavailableGuidesTerminalCheck(t *testing.T) {
	err, _ := app.NewPlatformError("openclaw_cli_unavailable", errors.New("SENTINEL_PRIVATE_CAUSE /private/config"))
	var out bytes.Buffer
	code := writePlatformError(&out, "openclaw", "OpenClaw", platformActionRepair, err)
	want := "w8ro: openclaw_cli_unavailable\nCheck that the platform command is available in this terminal, then retry the requested action.\n"
	if code != 1 || out.String() != want {
		t.Fatalf("code=%d output=%q", code, out.String())
	}
}

func TestPlatformOwnedPermissionOutputOnlyForSetupAndRepair(t *testing.T) {
	home := serviceLockTestHome(t)
	t.Setenv("HOME", home)
	for _, location := range []string{"home", "outside-home", "unsafe-characters"} {
		path := filepath.Join(home, ".config", "opencode")
		if location == "outside-home" {
			path = filepath.Join(filepath.Dir(home), "outside-opencode")
		}
		if location == "unsafe-characters" {
			path = filepath.Join(home, "unsafe name")
		}
		violation := &fsperm.Violation{Path: path, Scope: fsperm.ScopeOwned}
		typed, err := app.NewPlatformError("opencode_apply_unavailable", violation)
		if err != nil {
			t.Fatal(err)
		}
		for _, action := range []platformAction{platformActionSetup, platformActionRepair, platformActionRemove} {
			t.Run(location+"/"+string(action), func(t *testing.T) {
				var out bytes.Buffer
				exit := writePlatformError(&out, "opencode", "OpenCode", action, typed)
				want := "w8ro: opencode_apply_unavailable\n"
				if location == "home" && action != platformActionRemove {
					want = "~/.config/opencode is writable by group or others. Run 'chmod go-w ~/.config/opencode' and try again. (permission_denied)\n"
				}
				if exit != 1 || out.String() != want {
					t.Fatalf("%d %q want %q", exit, out.String(), want)
				}
			})
		}
	}
}

type platformCLIFakeMultiComposer struct {
	platforms map[string]bool
	service   platformCommandService
	err       error
	calls     int
	requested []string
}

func (composer *platformCLIFakeMultiComposer) HasPlatform(platformID string) bool {
	return composer.platforms[platformID]
}

func (composer *platformCLIFakeMultiComposer) ComposeForPlatform(
	_ context.Context,
	platformID string,
) (platformCommandService, error) {
	composer.calls++
	composer.requested = append(composer.requested, platformID)
	return composer.service, composer.err
}

type platformCLIFakeDualComposer struct {
	platformCLIFakeMultiComposer
	singleID    string
	singleCalls int
}

func (composer *platformCLIFakeDualComposer) PlatformID() string {
	return composer.singleID
}

func (composer *platformCLIFakeDualComposer) Compose(context.Context) (platformCommandService, error) {
	composer.singleCalls++
	return composer.service, composer.err
}

func TestPlatformCommandGuardsAndComposerPrecedence(t *testing.T) {
	composer := &platformCLIFakeComposer{
		id: hermes.PlatformID,
		service: &platformCLIFakeService{
			inspected: absentHermesResult(t),
		},
	}

	var stdout, stderr bytes.Buffer
	if code := runPlatformCommand([]string{"inspect", hermes.PlatformID}, nil, &stderr, composer); code != 1 || stderr.Len() != 0 || composer.calls != 0 {
		t.Fatalf("nil stdout = %d/%q/%d", code, stderr.String(), composer.calls)
	}
	if code := runPlatformCommand([]string{"inspect", hermes.PlatformID}, &stdout, nil, composer); code != 1 || stdout.Len() != 0 || composer.calls != 0 {
		t.Fatalf("nil stderr = %d/%q/%d", code, stdout.String(), composer.calls)
	}
	if code := runPlatformCommand([]string{"inspect", hermes.PlatformID}, &stdout, &stderr, nil); code != 1 || stdout.Len() != 0 || stderr.Len() != 0 {
		t.Fatalf("nil composer = %d/%q/%q", code, stdout.String(), stderr.String())
	}
	if code := runPlatformCommand([]string{"inspect", hermes.PlatformID}, &stdout, &stderr, struct{}{}); code != 1 || stdout.Len() != 0 || stderr.Len() != 0 {
		t.Fatalf("invalid composer = %d/%q/%q", code, stdout.String(), stderr.String())
	}
	if code := runPlatformCommand([]string{"--help"}, nil, &stderr, nil); code != 1 || stderr.Len() != 0 {
		t.Fatalf("help nil stdout = %d/%q", code, stderr.String())
	}

	// Single composer with empty PlatformID fails argument parsing without composing.
	emptySingle := &platformCLIFakeComposer{id: "", service: composer.service}
	if code := runPlatformCommand([]string{"inspect", ""}, &stdout, &stderr, emptySingle); code != 2 || stdout.Len() != 0 || stderr.String() != expectedCommandUsage("platform", []string{"inspect", ""}) || emptySingle.calls != 0 {
		t.Fatalf("empty single platform ID = %d/%q/%q calls=%d", code, stdout.String(), stderr.String(), emptySingle.calls)
	}

	// Dual composer prefers multiPlatformComposer over platformComposer.
	stderr.Reset()
	dual := &platformCLIFakeDualComposer{
		platformCLIFakeMultiComposer: platformCLIFakeMultiComposer{
			platforms: map[string]bool{openclaw.PlatformID: true},
			service: &platformCLIFakeService{
				inspected: platformCLIInspectionFixture{view: app.PlatformInspectionView{
					PlatformID:         openclaw.PlatformID,
					Presence:           app.PlatformPresenceAbsent,
					EndpointVisibility: app.PlatformEndpointAbsent,
				}},
			},
		},
		singleID: hermes.PlatformID,
	}
	if code := runPlatformCommand([]string{"inspect", openclaw.PlatformID}, &stdout, &stderr, dual); code != 0 ||
		stdout.String() != "platform openclaw inspect absent absent unknown\n" ||
		stderr.Len() != 0 || dual.calls != 1 || dual.singleCalls != 0 {
		t.Fatalf("dual composer = %d/%q/%q multi=%d single=%d", code, stdout.String(), stderr.String(), dual.calls, dual.singleCalls)
	}
}

func TestMultiPlatformComposerUsageAndActions(t *testing.T) {
	service := &platformCLIFakeService{
		inspected: platformCLIInspectionFixture{view: app.PlatformInspectionView{
			PlatformID:         openclaw.PlatformID,
			Presence:           app.PlatformPresencePresent,
			EndpointVisibility: app.PlatformEndpointVisible,
			ModelList:          app.PlatformModelListCurrent,
		}},
		lastSync: app.PlatformModelSyncStatus{
			Result:      "success",
			Models:      app.PlatformModelListCurrent,
			CompletedAt: "2026-11-14T06:00:00Z",
		},
		applyResult: app.PlatformApplyResult{
			PlatformID:         openclaw.PlatformID,
			Status:             app.PlatformApplyChanged,
			EndpointVisibility: app.PlatformEndpointVisible,
			CredentialAction:   app.PlatformCredentialGenerated,
		},
	}

	for name, args := range map[string][]string{
		"missing platform":        {"inspect"},
		"unknown platform":        {"inspect", "unknown"},
		"unknown platform status": {"status", "unknown", "--json"},
		"extra arg":               {"inspect", "openclaw", "extra"},
		"unknown action":          {"enable", "openclaw"},
		"wrong order":             {"openclaw", "inspect"},
		"json on inspect":         {"inspect", "openclaw", "--json"},
		"json twice":              {"status", "openclaw", "--json", "--json"},
		"unknown flag on status":  {"status", "openclaw", "--yaml"},
	} {
		t.Run("usage/"+name, func(t *testing.T) {
			composer := &platformCLIFakeMultiComposer{
				platforms: map[string]bool{openclaw.PlatformID: true},
				service:   service,
			}
			var stdout, stderr bytes.Buffer
			code := runPlatformCommand(args, &stdout, &stderr, composer)
			if code != 2 || stdout.Len() != 0 || stderr.String() != expectedCommandUsage("platform", args) || composer.calls != 0 {
				t.Fatalf("usage %q = %d/%q/%q calls=%d", args, code, stdout.String(), stderr.String(), composer.calls)
			}
		})
	}

	for _, tc := range []struct {
		args    []string
		apply   app.PlatformApplyResult
		wantOut string
	}{
		{
			args:    []string{"inspect", openclaw.PlatformID},
			wantOut: "platform openclaw inspect present visible unknown models=current\n",
		},
		{
			args:    []string{"status", openclaw.PlatformID},
			wantOut: "platform openclaw status present visible unknown models=current last_sync=success last_sync_models=current last_sync_at=2026-11-14T06:00:00Z\n",
		},
		{
			args:    []string{"status", openclaw.PlatformID, "--json"},
			wantOut: "{\"schema_version\":1,\"platform_id\":\"openclaw\",\"presence\":\"present\",\"endpoint_visibility\":\"visible\",\"host_fallback\":\"unknown\",\"models\":\"current\",\"last_sync\":{\"result\":\"success\",\"models\":\"current\",\"completed_at\":\"2026-11-14T06:00:00Z\"}}\n",
		},
		{
			args: []string{"setup", openclaw.PlatformID},
			apply: app.PlatformApplyResult{
				PlatformID:         openclaw.PlatformID,
				Status:             app.PlatformApplyChanged,
				EndpointVisibility: app.PlatformEndpointVisible,
				CredentialAction:   app.PlatformCredentialGenerated,
			},
			wantOut: "platform openclaw setup changed visible generated\n",
		},
		{
			args: []string{"repair", openclaw.PlatformID},
			apply: app.PlatformApplyResult{
				PlatformID:         openclaw.PlatformID,
				Status:             app.PlatformApplyNoOp,
				EndpointVisibility: app.PlatformEndpointVisible,
				CredentialAction:   app.PlatformCredentialReused,
			},
			wantOut: "platform openclaw repair no_op visible reused\n",
		},
		{
			args: []string{"remove", openclaw.PlatformID},
			apply: app.PlatformApplyResult{
				PlatformID:         openclaw.PlatformID,
				Status:             app.PlatformApplyChanged,
				EndpointVisibility: app.PlatformEndpointAbsent,
				CredentialAction:   app.PlatformCredentialRemoved,
			},
			wantOut: "platform openclaw remove changed absent removed\n",
		},
	} {
		t.Run("action/"+strings.Join(tc.args, "_"), func(t *testing.T) {
			svc := *service
			svc.applyResult = tc.apply
			composer := &platformCLIFakeMultiComposer{
				platforms: map[string]bool{openclaw.PlatformID: true},
				service:   &svc,
			}
			var stdout, stderr bytes.Buffer
			code := runPlatformCommand(tc.args, &stdout, &stderr, composer)
			if code != 0 || stdout.String() != tc.wantOut || stderr.Len() != 0 ||
				!reflect.DeepEqual(composer.requested, []string{openclaw.PlatformID}) {
				t.Fatalf("action %q = %d/%q/%q requested=%v", tc.args, code, stdout.String(), stderr.String(), composer.requested)
			}
		})
	}
}

func TestPlatformCommandComposeAndValidationFailures(t *testing.T) {
	cliErr, err := app.NewPlatformError("openclaw_cli_unavailable", errors.New("SENTINEL_CLI_CAUSE"))
	if err != nil {
		t.Fatal(err)
	}
	homeMissingErr, err := app.NewPlatformError("hermes_home_missing", errors.New("SENTINEL_HOME_CAUSE"))
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name       string
		args       []string
		multi      bool
		service    platformCommandService
		composeErr error
		wantStderr string
	}{
		{
			name:       "single/compose_err_inspect",
			args:       []string{"inspect", hermes.PlatformID},
			composeErr: errors.New("SENTINEL_COMPOSE_SECRET"),
			wantStderr: "w8ro: hermes_inspect_unavailable\n",
		},
		{
			name:       "single/nil_service_nil_err_setup",
			args:       []string{"setup", hermes.PlatformID},
			wantStderr: "w8ro: hermes_apply_unavailable\n",
		},
		{
			name:       "single/service_with_compose_err_blocks_calls",
			args:       []string{"status", hermes.PlatformID},
			service:    &platformCLIFakeService{},
			composeErr: errors.New("SENTINEL_COMPOSE_SECRET"),
			wantStderr: "w8ro: hermes_inspect_unavailable\n",
		},
		{
			name:       "multi/compose_err_remove",
			args:       []string{"remove", openclaw.PlatformID},
			multi:      true,
			composeErr: errors.New("SENTINEL_COMPOSE_SECRET"),
			wantStderr: "w8ro: openclaw_apply_unavailable\n",
		},
		{
			name:       "multi/compose_cli_unavailable_keeps_terminal_guidance",
			args:       []string{"repair", openclaw.PlatformID},
			multi:      true,
			composeErr: cliErr,
			wantStderr: "w8ro: openclaw_cli_unavailable\nCheck that the platform command is available in this terminal, then retry the requested action.\n",
		},
		{
			name:       "single/compose_home_missing_has_no_display_name_guidance",
			args:       []string{"setup", hermes.PlatformID},
			composeErr: homeMissingErr,
			wantStderr: "w8ro: hermes_home_missing\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var composer any
			if tc.multi {
				composer = &platformCLIFakeMultiComposer{
					platforms: map[string]bool{openclaw.PlatformID: true, hermes.PlatformID: true},
					service:   tc.service,
					err:       tc.composeErr,
				}
			} else {
				composer = &platformCLIFakeComposer{
					id:      tc.args[1],
					service: tc.service,
					err:     tc.composeErr,
				}
			}
			var stdout, stderr bytes.Buffer
			code := runPlatformCommand(tc.args, &stdout, &stderr, composer)
			if code != 1 || stdout.Len() != 0 || stderr.String() != tc.wantStderr {
				t.Fatalf("compose failure = %d/%q/%q want 1/%q", code, stdout.String(), stderr.String(), tc.wantStderr)
			}
			if svc, ok := tc.service.(*platformCLIFakeService); ok && (svc.inspectCalls != 0 || svc.reconcileCalls != 0) {
				t.Fatalf("service called despite compose error: inspect=%d reconcile=%d", svc.inspectCalls, svc.reconcileCalls)
			}
		})
	}

	// Nil inspection, invalid visibility, and descriptor ID mismatch.
	mismatchedDescriptor := hermes.PlatformRegistration().Descriptor
	mismatchedDescriptor.ID = "other"
	for _, tc := range []struct {
		name    string
		service platformCommandService
	}{
		{
			name:    "nil_inspection",
			service: &platformCLIFakeService{inspected: nil},
		},
		{
			name: "invalid_visibility",
			service: &platformCLIFakeDescriptorService{
				platformCLIFakeService: platformCLIFakeService{
					inspected: platformCLIInspectionFixture{view: app.PlatformInspectionView{
						PlatformID:         hermes.PlatformID,
						Presence:           app.PlatformPresencePresent,
						EndpointVisibility: "bogus",
					}},
				},
				descriptor: mismatchedDescriptor,
			},
		},
	} {
		t.Run("projection/"+tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := runPlatformCommand([]string{"inspect", hermes.PlatformID}, &stdout, &stderr, &platformCLIFakeComposer{
				id: hermes.PlatformID, service: tc.service,
			})
			if code != 1 || stdout.Len() != 0 || stderr.String() != "w8ro: hermes_inspect_unavailable\n" {
				t.Fatalf("invalid projection = %d/%q/%q", code, stdout.String(), stderr.String())
			}
		})
	}

	// Invalid apply results collapse to apply unavailable.
	for name, applyResult := range map[string]app.PlatformApplyResult{
		"invalid_status": {
			PlatformID:         hermes.PlatformID,
			Status:             "bogus",
			EndpointVisibility: app.PlatformEndpointVisible,
			CredentialAction:   app.PlatformCredentialReused,
		},
		"invalid_visibility": {
			PlatformID:         hermes.PlatformID,
			Status:             app.PlatformApplyChanged,
			EndpointVisibility: "bogus",
			CredentialAction:   app.PlatformCredentialReused,
		},
		"invalid_credential_action": {
			PlatformID:         hermes.PlatformID,
			Status:             app.PlatformApplyChanged,
			EndpointVisibility: app.PlatformEndpointVisible,
			CredentialAction:   "bogus",
		},
		"visible_with_removed_credential": {
			PlatformID:         hermes.PlatformID,
			Status:             app.PlatformApplyChanged,
			EndpointVisibility: app.PlatformEndpointVisible,
			CredentialAction:   app.PlatformCredentialRemoved,
		},
		"absent_with_reused_credential": {
			PlatformID:         hermes.PlatformID,
			Status:             app.PlatformApplyChanged,
			EndpointVisibility: app.PlatformEndpointAbsent,
			CredentialAction:   app.PlatformCredentialReused,
		},
	} {
		t.Run("invalid_apply/"+name, func(t *testing.T) {
			action := "setup"
			if applyResult.EndpointVisibility == app.PlatformEndpointAbsent {
				action = "remove"
			}
			var stdout, stderr bytes.Buffer
			code := runPlatformCommand([]string{action, hermes.PlatformID}, &stdout, &stderr, &platformCLIFakeComposer{
				id: hermes.PlatformID,
				service: &platformCLIFakeService{
					applyResult: applyResult,
				},
			})
			if code != 1 || stdout.Len() != 0 || stderr.String() != "w8ro: hermes_apply_unavailable\n" {
				t.Fatalf("invalid apply = %d/%q/%q", code, stdout.String(), stderr.String())
			}
		})
	}
}

func TestPlatformInspectVsStatusAndFullJSONFields(t *testing.T) {
	// Pending model list emits last_sync and next only for status, not inspect.
	pendingView := app.PlatformInspectionView{
		PlatformID:         openclaw.PlatformID,
		Presence:           app.PlatformPresencePresent,
		EndpointVisibility: app.PlatformEndpointVisible,
		ModelList:          app.PlatformModelListPending,
	}
	service := &platformCLIFakeService{
		inspected: platformCLIInspectionFixture{view: pendingView},
		lastSync:  app.PlatformModelSyncStatus{Result: "invalid_state"},
	}
	composer := &platformCLIFakeComposer{id: openclaw.PlatformID, service: service}

	var inspectOut, inspectErr bytes.Buffer
	if code := runPlatformCommand([]string{"inspect", openclaw.PlatformID}, &inspectOut, &inspectErr, composer); code != 0 ||
		inspectErr.Len() != 0 ||
		inspectOut.String() != "platform openclaw inspect present visible unknown models=pending\n" {
		t.Fatalf("inspect pending = %d/%q/%q", code, inspectOut.String(), inspectErr.String())
	}

	var statusOut, statusErr bytes.Buffer
	if code := runPlatformCommand([]string{"status", openclaw.PlatformID}, &statusOut, &statusErr, composer); code != 0 ||
		statusErr.Len() != 0 ||
		statusOut.String() != "platform openclaw status present visible unknown models=pending last_sync=unavailable last_sync_code=platform_model_sync_status_unavailable next=\"w8ro platform repair openclaw\"\n" {
		t.Fatalf("status pending invalid lastSync = %d/%q/%q", code, statusOut.String(), statusErr.String())
	}

	// JSON output preserves reason, issue, action reasons, last_sync, and next_command without identity.
	fallback := app.PlatformHostFallbackNoBypass
	fullView := app.PlatformInspectionView{
		PlatformID:               hermes.PlatformID,
		Presence:                 app.PlatformPresencePresent,
		EndpointVisibility:       app.PlatformEndpointMisconfigured,
		HostFallback:             &fallback,
		ModelList:                app.PlatformModelListActionRequired,
		ModelListReason:          app.PlatformCodeUnavailable,
		ConnectionIssue:          app.PlatformIssueKeyMismatch,
		ConnectedActionReason:    app.PlatformActionModelsUnavailable,
		DisconnectedActionReason: app.PlatformActionUnsupportedConfigFormat,
	}
	jsonService := &platformCLIFakeService{
		inspected: platformCLIInspectionFixture{view: fullView},
		lastSync: app.PlatformModelSyncStatus{
			Result:      "failed",
			Models:      app.PlatformModelListActionRequired,
			Code:        "platform_model_sync_unavailable",
			CompletedAt: "2026-11-15T00:00:00Z",
		},
	}
	var jsonOut, jsonErr bytes.Buffer
	code := runPlatformCommand([]string{"status", hermes.PlatformID, "--json"}, &jsonOut, &jsonErr, &platformCLIFakeComposer{
		id: hermes.PlatformID, service: jsonService,
	})
	wantJSON := `{"schema_version":1,"platform_id":"hermes","presence":"present","endpoint_visibility":"misconfigured","host_fallback":"no_bypass","models":"action_required","reason":"platform_unavailable","issue":"key_mismatch","connected_action_reason":"models_unavailable","disconnected_action_reason":"unsupported_config_format","last_sync":{"result":"failed","models":"action_required","code":"platform_model_sync_unavailable","completed_at":"2026-11-15T00:00:00Z"},"next_command":"w8ro platform status hermes"}` + "\n"
	if code != 0 || jsonErr.Len() != 0 || jsonOut.String() != wantJSON {
		t.Fatalf("full json = %d/%q/%q want=%q", code, jsonOut.String(), jsonErr.String(), wantJSON)
	}

	// Clean visible Hermes JSON omits identity and next_command.
	cleanView := app.PlatformInspectionView{
		PlatformID:         hermes.PlatformID,
		Presence:           app.PlatformPresencePresent,
		EndpointVisibility: app.PlatformEndpointVisible,
		HostFallback:       &fallback,
		ModelList:          app.PlatformModelListCurrent,
	}
	var cleanJSONOut, cleanJSONErr bytes.Buffer
	cleanCode := runPlatformCommand([]string{"status", hermes.PlatformID, "--json"}, &cleanJSONOut, &cleanJSONErr, &platformCLIFakeComposer{
		id: hermes.PlatformID,
		service: &platformCLIFakeService{
			inspected: platformCLIInspectionFixture{view: cleanView},
			lastSync:  app.PlatformModelSyncStatus{Result: "not_attempted"},
		},
	})
	wantCleanJSON := `{"schema_version":1,"platform_id":"hermes","presence":"present","endpoint_visibility":"visible","host_fallback":"no_bypass","models":"current","last_sync":{"result":"not_attempted"}}` + "\n"
	if cleanCode != 0 || cleanJSONErr.Len() != 0 || cleanJSONOut.String() != wantCleanJSON {
		t.Fatalf("clean json = %d/%q/%q want=%q", cleanCode, cleanJSONOut.String(), cleanJSONErr.String(), wantCleanJSON)
	}

	// Stdout write failures return exit code 1 across inspect, status, status --json, and reconcile.
	for _, args := range [][]string{
		{"inspect", hermes.PlatformID},
		{"status", hermes.PlatformID},
		{"status", hermes.PlatformID, "--json"},
		{"setup", hermes.PlatformID},
	} {
		var errBuf bytes.Buffer
		w := &cliPartialWriter{limit: 4}
		reconcileService := &platformCLIFakeService{
			inspected: platformCLIInspectionFixture{view: fullView},
			applyResult: app.PlatformApplyResult{
				PlatformID:         hermes.PlatformID,
				Status:             app.PlatformApplyChanged,
				EndpointVisibility: app.PlatformEndpointVisible,
				CredentialAction:   app.PlatformCredentialGenerated,
			},
		}
		if code := runPlatformCommand(args, w, &errBuf, &platformCLIFakeComposer{
			id: hermes.PlatformID, service: reconcileService,
		}); code != 1 || errBuf.Len() != 0 {
			t.Fatalf("stdout write fail %q = %d/%q", args, code, errBuf.String())
		}
	}
}

func TestPlatformStatusCLIDegradesForeignAndUnknownSyncCodes(t *testing.T) {
	openclawDesc := openclaw.PlatformRegistration("").Descriptor
	hermesDesc := hermes.PlatformRegistration().Descriptor
	view := app.PlatformInspectionView{
		PlatformID:         openclaw.PlatformID,
		Presence:           app.PlatformPresencePresent,
		EndpointVisibility: app.PlatformEndpointVisible,
		ModelList:          app.PlatformModelListPending,
	}
	for _, tc := range []struct {
		name       string
		descriptor app.PlatformDescriptor
		code       app.PlatformErrorCode
		wantCode   string
	}{
		{"own_code_allowed", openclawDesc, "openclaw_validation_unavailable", "openclaw_validation_unavailable"},
		{"core_code_allowed", openclawDesc, app.PlatformCodeModelSyncUnavailable, string(app.PlatformCodeModelSyncUnavailable)},
		{"foreign_code_rejected", openclawDesc, "hermes_apply_stale", string(app.PlatformModelSyncStatusUnavailable)},
		{"unknown_code_rejected", openclawDesc, "sentinel_private", string(app.PlatformModelSyncStatusUnavailable)},
		{"mismatched_descriptor_rejected", hermesDesc, "hermes_apply_stale", string(app.PlatformModelSyncStatusUnavailable)},
		{"missing_descriptor_core_only", app.PlatformDescriptor{}, "openclaw_validation_unavailable", string(app.PlatformModelSyncStatusUnavailable)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := platformCLIFakeService{
				inspected: platformCLIInspectionFixture{view: view},
				lastSync: app.PlatformModelSyncStatus{
					Result:      "failed",
					Models:      app.PlatformModelListPending,
					Code:        tc.code,
					CompletedAt: "2026-11-14T05:00:00Z",
				},
			}
			var service platformCommandService = &base
			if tc.descriptor.ID != "" {
				service = &platformCLIFakeDescriptorService{
					platformCLIFakeService: base,
					descriptor:             tc.descriptor,
				}
			}
			var out, errBuf bytes.Buffer
			code := runPlatformCommand([]string{"status", openclaw.PlatformID}, &out, &errBuf, &platformCLIFakeComposer{
				id:      openclaw.PlatformID,
				service: service,
			})
			if code != 0 || errBuf.Len() != 0 {
				t.Fatalf("code=%d err=%q", code, errBuf.String())
			}
			if !strings.Contains(out.String(), "last_sync_code="+tc.wantCode) {
				t.Fatalf("stdout=%q want last_sync_code=%s", out.String(), tc.wantCode)
			}
		})
	}
}
