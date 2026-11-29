package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/platforms"
	"github.com/abenzerps/w8ro/internal/platforms/openclaw"
	w8runtime "github.com/abenzerps/w8ro/internal/runtime"
	"github.com/abenzerps/w8ro/internal/tui"
)

func platformRuntimeService(t *testing.T) (string, *composedPlatformService) {
	t.Helper()
	home := platformServiceHarnessHome(t)
	repository := seedPlatformHarnessState(t, home)
	t.Setenv("HOME", home)
	t.Setenv("OPENCLAW_CONFIG_PATH", filepath.Join(home, ".openclaw", "openclaw.json"))
	t.Setenv("OPENCLAW_STATE_DIR", filepath.Join(home, ".openclaw"))
	bin := filepath.Join(home, "bin")
	if err := os.Mkdir(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/bin/sh", filepath.Join(bin, "w8ro-runtime-node")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "openclaw"), []byte("#!/usr/bin/env w8ro-runtime-node\nprintf '{\"valid\":true}\\n'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":/usr/bin:/bin:/usr/sbin:/sbin")
	registry, err := platforms.NewRegistryWithModelResolver(home, setupTestModelResolver{})
	if err != nil {
		t.Fatal(err)
	}
	service, err := app.NewPlatformService(registry, &statePlatformKeyCoordinator{repository: repository})
	if err != nil {
		t.Fatal(err)
	}
	return home, &composedPlatformService{service: service, platformID: "openclaw"}
}

func assertRuntimeRegistration(t *testing.T, home string) {
	t.Helper()
	path := filepath.Join(home, ".w8ro", openclaw.RuntimeFileName)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal("runtime registration missing")
	}
	var value struct {
		SchemaVersion int    `json:"schema_version"`
		Executable    string `json:"executable"`
		Interpreter   string `json:"interpreter"`
	}
	if json.Unmarshal(raw, &value) != nil || value.SchemaVersion != 1 || value.Executable != filepath.Join(home, "bin/openclaw") || value.Interpreter != filepath.Join(home, "bin/w8ro-runtime-node") {
		t.Fatal("runtime binding did not use current process PATH")
	}
	info, err := os.Lstat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatal("runtime permissions unsafe")
	}
}

func TestOpenClawRuntimeUsesCompositionHomeWithAmbientHOMEUnavailable(t *testing.T) {
	home, service := platformRuntimeService(t)
	// The service already captured its explicit state/config root. A later
	// ambient HOME must never redirect runtime registration or discovery.
	ambient := filepath.Join(home, "unusable-home")
	if err := os.WriteFile(ambient, []byte("SENTINEL_NOT_A_HOME"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", ambient)
	if _, err := service.Reconcile(context.Background(), app.PlatformDesiredConnected); err != nil {
		t.Fatal(err)
	}
	assertRuntimeRegistration(t, home)
	if _, err := service.Reconcile(context.Background(), app.PlatformDesiredDisconnected); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(home, ".w8ro", openclaw.RuntimeFileName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("remove did not use explicit home")
	}
	profiles := gatewayHarnessProfiles(t)
	defer profiles.Dispose()
	input := productionGatewayCompositionInput(context.Background(), home, profiles)
	registry, err := input.modelListRegistry(home, setupTestModelResolver{})
	if err != nil {
		t.Fatal(err)
	}
	repository, err := composeStateRepository(home, composeProviderRegistry())
	if err != nil {
		t.Fatal(err)
	}
	platform, err := app.NewPlatformService(registry, &statePlatformKeyCoordinator{repository: repository})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := platform.Reconcile(context.Background(), "openclaw", app.PlatformDesiredConnected); err != nil {
		t.Fatal(err)
	}
	assertRuntimeRegistration(t, home)
}

func TestAllInteractiveOpenClawPathsRegisterRuntime(t *testing.T) {
	for _, path := range []string{"platform-setup", "platform-repair", "guided-setup", "tui-connect", "tui-repair"} {
		t.Run(path, func(t *testing.T) {
			home, service := platformRuntimeService(t)
			if strings.HasSuffix(path, "repair") {
				if _, err := service.Reconcile(context.Background(), app.PlatformDesiredConnected); err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(filepath.Join(home, ".w8ro", openclaw.RuntimeFileName)); err != nil {
					t.Fatal(err)
				}
			}
			switch path {
			case "platform-setup", "platform-repair":
				action := "setup"
				if path == "platform-repair" {
					action = "repair"
				}
				var out, stderr bytes.Buffer
				if code := runPlatformCommand([]string{action, "openclaw"}, &out, &stderr, &platformCLIFakeComposer{id: "openclaw", service: service}); code != 0 {
					t.Fatalf("CLI failed: %d %q", code, stderr.String())
				}
			case "guided-setup":
				var out, stderr bytes.Buffer
				setupService := &realPlatformSetupService{composed: service, setupCLIFakeService: setupCLIFakeService{accountReadiness: []bool{true, true}, statuses: []w8runtime.LifecycleStatus{w8runtime.StatusInstalledLoadedRunning}}}
				interaction := &setupCLIFakeInteraction{output: &out, responses: [][]byte{[]byte("yes")}, selectionSet: true, selection: setupPlatformSelection{SelectedIDs: []string{"openclaw"}}}
				if code := runSetupCommand(nil, strings.NewReader(""), &out, &stderr, &setupCLIFakeComposer{service: setupService, interaction: interaction, interactive: true}); code != 0 {
					t.Fatalf("guided failed: %d %q", code, stderr.String())
				}
			case "tui-connect", "tui-repair":
				entry := &tuiRegisteredPlatformEntry{source: service}
				inspected, outcome := entry.InspectPlatformAction(context.Background())
				if outcome != tui.PlatformActionReady {
					t.Fatal("TUI inspect failed")
				}
				action := tui.PlatformActionSetup
				if path == "tui-repair" {
					action = tui.PlatformActionRepair
				}
				planned, outcome := entry.PlanPlatformAction(context.Background(), inspected, action)
				if outcome != tui.PlatformActionReady {
					t.Fatal("TUI plan failed")
				}
				outcome = entry.ApplyPlatformAction(context.Background(), planned)
				if outcome != tui.PlatformActionChanged && outcome != tui.PlatformActionNoOp {
					t.Fatalf("TUI apply failed: %v", outcome)
				}
			}
			assertRuntimeRegistration(t, home)
		})
	}
}

func TestOpenClawRuntimeActionRequiredCLIAndTUIProjection(t *testing.T) {
	home, service := platformRuntimeService(t)
	if _, err := service.Reconcile(context.Background(), app.PlatformDesiredConnected); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(home, ".w8ro", openclaw.RuntimeFileName)); err != nil {
		t.Fatal(err)
	}
	var out, stderr bytes.Buffer
	code := runPlatformCommand([]string{"status", "openclaw"}, &out, &stderr, &platformCLIFakeComposer{id: "openclaw", service: service})
	want := "platform openclaw status present visible unknown models=action_required reason=openclaw_cli_unavailable next=\"w8ro platform repair openclaw\" last_sync=unavailable last_sync_code=platform_model_sync_status_unavailable\n"
	if code != 0 || out.String() != want || stderr.Len() != 0 {
		t.Fatalf("status=%d %q %q", code, out.String(), stderr.String())
	}
	row, err := (&tuiRegisteredPlatformEntry{source: service}).ReadPlatformStatus(context.Background())
	if err != nil || row.ModelList != "action_required" || row.ModelListReason != "openclaw_cli_unavailable" {
		t.Fatal("TUI lost runtime reason")
	}
	status, syncErr := service.service.SynchronizeModelList(context.Background(), "openclaw")
	var warning bytes.Buffer
	logModelListWarning(newServiceLogger(&warning), service.Descriptor(), status, syncErr)
	wantSuffix := `level=WARN msg=platform_model_sync_failed platform=openclaw models=action_required reason=openclaw_cli_unavailable next="w8ro platform status openclaw"`
	if !strings.HasSuffix(strings.TrimSpace(warning.String()), wantSuffix) {
		t.Fatalf("warning=%q", warning.String())
	}
	warning.Reset()
	logModelListWarning(newServiceLogger(&warning), service.Descriptor(), app.PlatformModelListPending, errors.New("SENTINEL_PRIVATE_CAUSE /private/path"))
	if strings.Contains(warning.String(), "SENTINEL") || strings.Contains(warning.String(), "/private/") {
		t.Fatal("raw cause escaped")
	}
}

func TestDoctorRecognizesOpenClawRuntimeCompanion(t *testing.T) {
	home, service := platformRuntimeService(t)
	if _, err := service.Reconcile(context.Background(), app.PlatformDesiredConnected); err != nil {
		t.Fatal(err)
	}
	// An adapter-owned temporary is not a state.json temporary. Doctor must
	// remain read-only and must not misclassify either neighbor as state data.
	artifact := filepath.Join(home, ".w8ro", "."+openclaw.RuntimeFileName+".tmp-"+strings.Repeat("a", 32))
	if err := os.WriteFile(artifact, []byte("SENTINEL_RUNTIME_TEMP"), 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(filepath.Join(home, ".w8ro", openclaw.RuntimeFileName))
	if err != nil {
		t.Fatal(err)
	}
	var out, stderr bytes.Buffer
	if code := app.Run([]string{"doctor", "--json"}, &out, &stderr, composeDoctorInspectorForHome(home)); code != 0 || stderr.Len() != 0 {
		t.Fatalf("doctor=%d %q", code, stderr.String())
	}
	if !strings.Contains(out.String(), "state_ready") || strings.Contains(out.String(), "state_temp_") || strings.Contains(out.String(), home) {
		t.Fatalf("doctor inventory=%q", out.String())
	}
	if !strings.Contains(out.String(), `"id": "updates"`) || !strings.Contains(out.String(), `"code": "update_unknown"`) {
		t.Fatalf("doctor update status=%q", out.String())
	}
	after, err := os.ReadFile(filepath.Join(home, ".w8ro", openclaw.RuntimeFileName))
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("doctor mutated companion")
	}
	if _, err := os.Stat(artifact); err != nil {
		t.Fatal("doctor removed runtime temp")
	}
}
