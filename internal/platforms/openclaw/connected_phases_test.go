package openclaw

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
)

type connectedPhaseCoordinator struct {
	*testCoordinator
	beforeApply    func()
	afterApply     func()
	callbackAction app.PlatformCredentialAction
	returnedAction app.PlatformCredentialAction
	afterError     error
}

func (c connectedPhaseCoordinator) WithGatewayKey(ctx context.Context, id string, validate func(*app.PlatformGatewayKey) error, generate func() (*app.PlatformGatewayKey, error), apply func(*app.PlatformGatewayKey, app.PlatformCredentialAction) error) (app.PlatformCredentialAction, error) {
	action, err := c.testCoordinator.WithGatewayKey(ctx, id, validate, generate, func(key *app.PlatformGatewayKey, action app.PlatformCredentialAction) error {
		if c.beforeApply != nil {
			c.beforeApply()
		}
		if c.callbackAction != "" {
			action = c.callbackAction
		}
		return apply(key, action)
	})
	if err != nil {
		return action, err
	}
	if c.afterApply != nil {
		c.afterApply()
	}
	if c.returnedAction != "" {
		action = c.returnedAction
	}
	return action, c.afterError
}

type connectedPhaseValidator func(context.Context, []byte) error

func (v connectedPhaseValidator) Validate(ctx context.Context, raw []byte) error {
	return v(ctx, raw)
}

func connectedSource(t *testing.T, port *platformPort) ([]byte, sourcePrecondition, *json5Node) {
	t.Helper()
	raw, source, err := readSource(context.Background(), port.configPath)
	if err != nil {
		t.Fatal(err)
	}
	var root *json5Node
	if source.presence == app.PlatformPresencePresent {
		root, err = parseJSON5(raw)
		if err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { clear(raw) })
	return raw, source, root
}

func TestConnectedApplyHooksFollowValidationCommitAndCredentialCompletion(t *testing.T) {
	for _, stage := range []string{"connect", "repair", "no_op", "sync"} {
		t.Run(stage, func(t *testing.T) {
			port, coordinator, _, path, _ := modelSyncFixture(t)
			models := presentationSyncModels()
			if stage == "connect" {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			}
			if stage == "no_op" {
				models = []ModelDescriptor{{ID: "old", Name: "Old"}}
			}
			raw, source, root := connectedSource(t, port)
			before, _ := os.Stat(path)
			events := []string{}
			var borrowedCandidate []byte
			port.validator = connectedPhaseValidator(func(ctx context.Context, candidate []byte) error {
				events = append(events, "validate")
				borrowedCandidate = candidate
				current, _, err := readSource(ctx, path)
				defer clear(current)
				if err != nil || !bytes.Equal(current, raw) {
					t.Fatal("validation ran after target mutation")
				}
				return nil
			})
			wrapped := connectedPhaseCoordinator{testCoordinator: coordinator,
				beforeApply: func() { events = append(events, "credential_callback") },
				afterApply:  func() { events = append(events, "credential_complete") },
			}
			hooks := applyHooks{afterCommit: func() {
				events = append(events, "after_commit")
				installed, _, installedRoot := connectedSource(t, port)
				if !ownedCanonicalWithKey(installed, installedRoot, []byte(testGatewayKey), models, port.baseURL) {
					t.Fatal("afterCommit did not observe the verified candidate")
				}
			}, beforeRuntime: func(context.Context) { t.Fatal("runtime hook without a runtime store") }}
			result, err := port.applyConnectedWithHooks(context.Background(), source, raw, root, models, wrapped, stage == "sync", hooks)
			if err != nil {
				t.Fatal(err)
			}
			wantEvents := []string{"credential_callback", "validate", "after_commit", "credential_complete"}
			wantStatus := app.PlatformApplyChanged
			if stage == "no_op" {
				wantEvents = []string{"credential_callback", "credential_complete"}
				wantStatus = app.PlatformApplyNoOp
			}
			if !reflect.DeepEqual(events, wantEvents) || result.Status != wantStatus || result.CredentialAction != app.PlatformCredentialReused || result.EndpointVisibility != app.PlatformEndpointVisible || result.PlatformID != PlatformID {
				t.Fatalf("events=%v result=%+v", events, result)
			}
			for _, value := range borrowedCandidate {
				if value != 0 {
					t.Fatal("candidate was not cleared after use")
				}
			}
			after, err := os.Stat(path)
			if err != nil || after.Mode().Perm() != 0o600 {
				t.Fatal("target is not private")
			}
			if before != nil && os.SameFile(before, after) != (stage == "no_op") {
				t.Fatal("replacement/no-op identity changed")
			}
			entries, err := os.ReadDir(filepath.Dir(path))
			if err != nil || len(entries) != 1 || entries[0].Name() != configFileName {
				t.Fatal("unexpected backup or temporary residue")
			}
		})
	}
}

func TestConnectedApplyRuntimePublicationFollowsCredentialCompletion(t *testing.T) {
	for _, stage := range []string{"connect", "repair", "no_op", "sync"} {
		t.Run(stage, func(t *testing.T) {
			home, executable, _ := runtimeFixture(t)
			t.Setenv("PATH", filepath.Dir(executable)+":"+servicePATH)
			port, coordinator := runtimeTestPort(t, home)
			if stage != "connect" {
				runtimeConnect(t, port, coordinator)
			}
			models := presentationSyncModels()
			if stage == "repair" || stage == "sync" {
				models = append(models, ModelDescriptor{ID: "new", Name: "New"})
			}
			raw, source, root := connectedSource(t, port)
			ctx := context.Background()
			events := []string{}
			assertInvalidated := func() {
				if _, err := port.runtime.load(ctx); err == nil {
					t.Fatal("registration was published before credential completion")
				}
			}
			wrapped := connectedPhaseCoordinator{testCoordinator: coordinator, beforeApply: func() {
				events = append(events, "credential_callback")
				if stage != "sync" {
					assertInvalidated()
				}
			}, afterApply: func() { events = append(events, "credential_complete") }}
			hooks := applyHooks{afterCommit: func() {
				events = append(events, "after_commit")
				if stage != "sync" {
					assertInvalidated()
				}
			}, beforeRuntime: func(got context.Context) {
				events = append(events, "before_runtime")
				if got != ctx {
					t.Fatal("publication context changed")
				}
				assertInvalidated()
			}}
			result, err := port.applyConnectedWithHooks(ctx, source, raw, root, models, wrapped, stage == "sync", hooks)
			if err != nil {
				t.Fatal(err)
			}
			want := []string{"credential_callback", "after_commit", "credential_complete", "before_runtime"}
			wantStatus := app.PlatformApplyChanged
			if stage == "no_op" {
				want = []string{"credential_callback", "credential_complete", "before_runtime"}
				wantStatus = app.PlatformApplyNoOp
			} else if stage == "sync" {
				want = want[:3]
			}
			if !reflect.DeepEqual(events, want) || result.Status != wantStatus {
				t.Fatalf("events=%v status=%s", events, result.Status)
			}
			if _, err := port.runtime.load(ctx); err != nil {
				t.Fatal("successful apply left no registration")
			}
		})
	}
}

func TestConnectedApplyRejectsCredentialBoundaryFailuresWithoutCommit(t *testing.T) {
	for _, stage := range []string{"invalid_callback_action", "disposed_key", "non_utf8_key", "sync_missing_key", "sync_unhealthy_key", "splice_failure", "validator_failure", "validator_cancel"} {
		t.Run(stage, func(t *testing.T) {
			port, coordinator, _, path, _ := modelSyncFixture(t)
			raw, source, root := connectedSource(t, port)
			before, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			wrapped := connectedPhaseCoordinator{testCoordinator: coordinator}
			want := app.PlatformErrorCode("openclaw_apply_invalid")
			syncOnly := false
			switch stage {
			case "invalid_callback_action":
				wrapped.callbackAction = app.PlatformCredentialRemoved
			case "disposed_key":
				wrapped.beforeApply = coordinator.key.Dispose
				want = "openclaw_apply_unavailable"
			case "non_utf8_key":
				coordinator.key.Dispose()
				coordinator.key, err = app.NewPlatformGatewayKey(bytes.Repeat([]byte{0xff}, 16))
				if err != nil {
					t.Fatal(err)
				}
			case "sync_missing_key":
				coordinator.key.Dispose()
				coordinator.key = nil
				syncOnly, want = true, "openclaw_model_sync_blocked"
			case "sync_unhealthy_key":
				coordinator.key.Dispose()
				coordinator.key, err = app.NewPlatformGatewayKey([]byte("SENTINEL_DIFFERENT_GATEWAY_KEY"))
				if err != nil {
					t.Fatal(err)
				}
				syncOnly, want = true, "openclaw_model_sync_blocked"
			case "splice_failure":
				root, err = parseJSON5([]byte(`{"models":false}`))
				if err != nil {
					t.Fatal(err)
				}
			case "validator_failure", "validator_cancel":
				port.validator = connectedPhaseValidator(func(context.Context, []byte) error {
					if stage == "validator_cancel" {
						cancel()
						return nil
					}
					return failure("openclaw_validation_unavailable", errors.New("SENTINEL_VALIDATOR_FAILURE"))
				})
				want = "openclaw_validation_unavailable"
				if stage == "validator_cancel" {
					want = "openclaw_apply_invalid"
				}
			}
			result, err := port.applyConnectedWithHooks(ctx, source, raw, root, presentationSyncModels(), wrapped, syncOnly, applyHooks{
				afterCommit: func() { t.Fatal("failed phase reached commit hook") }, beforeRuntime: func(context.Context) { t.Fatal("failed phase reached publication") },
			})
			assertPostCommitCode(t, err, want)
			if result != (app.PlatformApplyResult{}) {
				t.Fatal("failed apply returned a success result")
			}
			after, statErr := os.Stat(path)
			current, readErr := os.ReadFile(path)
			if statErr != nil || readErr != nil || !os.SameFile(before, after) || !bytes.Equal(current, raw) {
				t.Fatal("failed phase changed target")
			}
		})
	}
}

func TestConnectedApplyPreservesCoordinatorCompletionResult(t *testing.T) {
	for _, stage := range []string{"invalid_action", "generated_no_op", "error_after_commit"} {
		t.Run(stage, func(t *testing.T) {
			port, coordinator, _, _, _ := modelSyncFixture(t)
			raw, source, root := connectedSource(t, port)
			wrapped := connectedPhaseCoordinator{testCoordinator: coordinator}
			models := []ModelDescriptor{{ID: "old", Name: "Old"}}
			sentinel := errors.New("SENTINEL_COORDINATOR_COMPLETION_FAILURE")
			switch stage {
			case "invalid_action":
				wrapped.returnedAction = app.PlatformCredentialRemoved
			case "generated_no_op":
				wrapped.returnedAction = app.PlatformCredentialGenerated
			case "error_after_commit":
				models = presentationSyncModels()
				wrapped.afterError = sentinel
			}
			committed := false
			result, err := port.applyConnectedWithHooks(context.Background(), source, raw, root, models, wrapped, false, applyHooks{afterCommit: func() { committed = true }})
			switch stage {
			case "invalid_action":
				assertPostCommitCode(t, err, "openclaw_apply_invalid")
			case "generated_no_op":
				if err != nil || result.Status != app.PlatformApplyChanged || result.CredentialAction != app.PlatformCredentialGenerated || committed {
					t.Fatalf("generated no-op result=%+v error=%v commit=%t", result, err, committed)
				}
			case "error_after_commit":
				if !errors.Is(err, sentinel) || !committed || result != (app.PlatformApplyResult{}) {
					t.Fatal("coordinator error after mutation was hidden")
				}
				installed, _, installedRoot := connectedSource(t, port)
				if !ownedCanonicalWithKey(installed, installedRoot, []byte(testGatewayKey), models, port.baseURL) {
					t.Fatal("committed candidate was unexpectedly rolled back")
				}
			}
		})
	}
}

func TestConnectedApplyRuntimePhaseFailuresKeepPublishedConfig(t *testing.T) {
	for _, stage := range []string{"sync_missing_record", "post_commit_drift", "publication_binding_lost", "publication_source_drift"} {
		t.Run(stage, func(t *testing.T) {
			home, executable, _ := runtimeFixture(t)
			t.Setenv("PATH", filepath.Dir(executable)+":"+servicePATH)
			port, coordinator := runtimeTestPort(t, home)
			raw, source, root := connectedSource(t, port)
			committed, publishing := false, false
			want := app.PlatformErrorCode("openclaw_apply_partial_mutation")
			drift := []byte(`{"outside":"SENTINEL_PUBLICATION_DRIFT"}`)
			hooks := applyHooks{afterCommit: func() {
				committed = true
				if stage == "post_commit_drift" {
					if err := os.WriteFile(port.configPath, drift, 0o600); err != nil {
						t.Fatal(err)
					}
				}
			}, beforeRuntime: func(context.Context) {
				publishing = true
				if stage == "publication_binding_lost" {
					if err := os.Remove(executable); err != nil {
						t.Fatal(err)
					}
				} else if stage == "publication_source_drift" {
					if err := os.WriteFile(port.configPath, drift, 0o600); err != nil {
						t.Fatal(err)
					}
				}
			}}
			if stage == "sync_missing_record" {
				want = "openclaw_cli_unavailable"
			} else if stage == "publication_source_drift" {
				want = "openclaw_apply_stale"
			}
			result, err := port.applyConnectedWithHooks(context.Background(), source, raw, root, presentationSyncModels(), coordinator, stage == "sync_missing_record", hooks)
			assertPostCommitCode(t, err, want)
			if result != (app.PlatformApplyResult{}) || committed != (stage != "sync_missing_record") || publishing != (stage == "publication_binding_lost" || stage == "publication_source_drift") {
				t.Fatalf("result=%+v committed=%t publishing=%t", result, committed, publishing)
			}
			if stage == "sync_missing_record" {
				if coordinator.withCalls != 0 {
					t.Fatal("runtime admission failure reached credentials")
				}
				return
			}
			installed, _, installedRoot := connectedSource(t, port)
			if stage == "publication_binding_lost" {
				if !ownedCanonicalWithKey(installed, installedRoot, []byte(testGatewayKey), presentationSyncModels(), port.baseURL) {
					t.Fatal("publication failure rolled back the committed candidate")
				}
			} else if !bytes.Equal(installed, drift) {
				t.Fatal("publication failure overwrote concurrent user bytes")
			}
			if _, err := port.runtime.load(context.Background()); err == nil {
				t.Fatal("failed publication left a usable runtime record")
			}
		})
	}
}
