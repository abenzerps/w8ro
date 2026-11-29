package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/platforms/hermes"
	w8runtime "github.com/abenzerps/w8ro/internal/runtime"
	"github.com/abenzerps/w8ro/internal/tui"
)

type manualModelSyncProbe struct {
	app.PlatformPort
	app.PlatformConnectionInspector
	synchronizer app.PlatformModelListSynchronizer
	applied      []app.PlatformApplyStatus
	syncCalls    int
	syncFailure  error
}

func (probe *manualModelSyncProbe) Apply(ctx context.Context, plan app.PlatformPlan, coordinator app.PlatformCredentialCoordinator) (app.PlatformApplyResult, error) {
	result, err := probe.PlatformPort.Apply(ctx, plan, coordinator)
	if err == nil {
		probe.applied = append(probe.applied, result.Status)
	}
	return result, err
}

func (probe *manualModelSyncProbe) InspectModelList(ctx context.Context, coordinator app.PlatformCredentialCoordinator) (app.PlatformInspection, error) {
	return probe.synchronizer.InspectModelList(ctx, coordinator)
}

func (probe *manualModelSyncProbe) SynchronizeModelList(ctx context.Context, coordinator app.PlatformCredentialCoordinator) (app.PlatformModelListStatus, error) {
	probe.syncCalls++
	if probe.syncFailure != nil {
		err := probe.syncFailure
		probe.syncFailure = nil
		return app.PlatformModelListPending, err
	}
	return probe.synchronizer.SynchronizeModelList(ctx, coordinator)
}

func observeManualModelSync(registration app.PlatformRegistration) (app.PlatformRegistration, *manualModelSyncProbe) {
	factory := registration.Factory
	probe := &manualModelSyncProbe{}
	registration.Factory = func() (app.PlatformPort, error) {
		port, err := factory()
		if err != nil {
			return nil, err
		}
		inspector, inspectOK := port.(app.PlatformConnectionInspector)
		synchronizer, syncOK := port.(app.PlatformModelListSynchronizer)
		if !inspectOK || !syncOK {
			return nil, errors.New("missing static model list operations")
		}
		probe.PlatformPort = port
		probe.PlatformConnectionInspector = inspector
		probe.synchronizer = synchronizer
		return probe, nil
	}
	return registration, probe
}

func TestTUISetupWritesHermesModelList(t *testing.T) {
	composed, probe := manualHermesModelSyncFixture(t)
	entry := &tuiRegisteredPlatformEntry{source: composed}
	if got := applyTUIModelSyncAction(t, entry, tui.PlatformActionSetup); got != tui.PlatformActionChanged {
		t.Fatalf("setup outcome=%d", got)
	}
	assertManualHermesModelStatus(t, composed, app.PlatformModelListCurrent)
	if probe.syncCalls != 1 {
		t.Fatalf("setup synchronized %d times", probe.syncCalls)
	}
}

func TestManualHermesModelSyncRetriesAfterConnection(t *testing.T) {
	for _, surface := range []string{"cli", "tui", "guided"} {
		t.Run(surface, func(t *testing.T) {
			composed, probe := manualHermesModelSyncFixture(t)
			failure, err := app.NewPlatformError("hermes_apply_stale", nil)
			if err != nil {
				t.Fatal(err)
			}
			probe.syncFailure = failure
			for _, retry := range []bool{false, true} {
				switch surface {
				case "cli":
					composer := &platformCLIFakeComposer{id: hermes.PlatformID, service: composed}
					var out, stderr bytes.Buffer
					exit := runPlatformCommand([]string{"setup", hermes.PlatformID}, &out, &stderr, composer)
					assertManualModelSyncCLIResult(t, retry, exit, out.String(), stderr.String(),
						"platform hermes setup changed visible reused\n")
				case "tui":
					entry := &tuiRegisteredPlatformEntry{source: composed}
					action, want := tui.PlatformActionSetup, tui.PlatformActionStale
					if retry {
						action, want = tui.PlatformActionRepair, tui.PlatformActionChanged
					}
					if got := applyTUIModelSyncAction(t, entry, action); got != want {
						t.Fatalf("retry=%t: outcome=%d, want %d", retry, got, want)
					}
				case "guided":
					exit, out, stderr := runGuidedModelSyncSetup(composed)
					assertManualModelSyncCLIResult(t, retry, exit, out, stderr, "setup complete\n")
				}
				if !retry {
					assertManualHermesModelStatus(t, composed, app.PlatformModelListPending)
				}
			}
			assertManualHermesModelStatus(t, composed, app.PlatformModelListCurrent)
			if probe.syncCalls != 2 || !slices.Equal(probe.applied, []app.PlatformApplyStatus{app.PlatformApplyChanged, app.PlatformApplyNoOp}) {
				t.Fatalf("retry saw %d model writes and connection results %v", probe.syncCalls, probe.applied)
			}
		})
	}
}

func manualHermesModelSyncFixture(t *testing.T) (*composedPlatformService, *manualModelSyncProbe) {
	t.Helper()
	home := platformServiceHarnessHome(t)
	t.Setenv("HOME", home)
	if err := os.Mkdir(filepath.Join(home, ".hermes"), 0o700); err != nil {
		t.Fatal(err)
	}
	repository := seedPlatformHarnessState(t, home)
	registration, probe := observeManualModelSync(hermes.PlatformRegistrationWithResolver(home, func(context.Context) (hermes.ModelSnapshot, error) {
		return hermes.ModelSnapshot{Available: true, Models: []hermes.ModelDescriptor{{ID: "fixture/vision", ImageInput: true}}}, nil
	}))
	registry, err := app.NewPlatformRegistry([]app.PlatformRegistration{registration})
	if err != nil {
		t.Fatal(err)
	}
	service, err := app.NewPlatformService(registry, &statePlatformKeyCoordinator{repository: repository})
	if err != nil {
		t.Fatal(err)
	}
	return &composedPlatformService{service: service, platformID: hermes.PlatformID}, probe
}

func assertManualHermesModelStatus(t *testing.T, composed *composedPlatformService, want app.PlatformModelListStatus) {
	t.Helper()
	inspected, err := composed.Inspect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	view := inspected.View()
	if view.EndpointVisibility != app.PlatformEndpointVisible || view.ModelList != want {
		t.Fatalf("endpoint=%s, models=%s, want visible/%s", view.EndpointVisibility, view.ModelList, want)
	}
}

func applyTUIModelSyncAction(t *testing.T, entry *tuiRegisteredPlatformEntry, action tui.PlatformAction) tui.PlatformActionOutcome {
	t.Helper()
	inspection, outcome := entry.InspectPlatformAction(t.Context())
	if outcome != tui.PlatformActionReady {
		t.Fatalf("inspect outcome=%d", outcome)
	}
	plan, outcome := entry.PlanPlatformAction(t.Context(), inspection, action)
	if outcome != tui.PlatformActionReady {
		t.Fatalf("plan outcome=%d", outcome)
	}
	return entry.ApplyPlatformAction(t.Context(), plan)
}

func runGuidedModelSyncSetup(composed *composedPlatformService) (int, string, string) {
	var out, stderr bytes.Buffer
	service := &realPlatformSetupService{
		composed: composed,
		setupCLIFakeService: setupCLIFakeService{
			accountReadiness: []bool{true, true}, statuses: []w8runtime.LifecycleStatus{w8runtime.StatusInstalledLoadedRunning},
		},
	}
	interaction := &setupCLIFakeInteraction{
		output:       &out,
		responses:    [][]byte{[]byte("yes")},
		selectionSet: true,
		selection:    setupPlatformSelection{SelectedIDs: []string{hermes.PlatformID}},
	}
	composer := &setupCLIFakeComposer{service: service, interaction: interaction, interactive: true}
	exit := runSetupCommand(nil, strings.NewReader(""), &out, &stderr, composer)
	return exit, out.String(), stderr.String()
}

func assertManualModelSyncCLIResult(t *testing.T, retry bool, exit int, out, stderr, successSuffix string) {
	t.Helper()
	if retry {
		if exit != 0 || stderr != "" || !strings.HasSuffix(out, successSuffix) {
			t.Fatalf("retry exit=%d stdout=%q stderr=%q", exit, out, stderr)
		}
		return
	}
	if exit != 1 || stderr != "w8ro: hermes_apply_stale\n" || strings.HasSuffix(out, successSuffix) {
		t.Fatalf("failed sync exit=%d stdout=%q stderr=%q", exit, out, stderr)
	}
}
