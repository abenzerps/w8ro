package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	w8runtime "github.com/abenzerps/w8ro/internal/runtime"
	"github.com/abenzerps/w8ro/internal/tui"
)

type rootOverviewInspection struct{ view app.PlatformInspectionView }

func (inspection rootOverviewInspection) View() app.PlatformInspectionView { return inspection.view }

type rootOverviewSetupSource struct {
	*setupCLIFakeService
	descriptors    []app.PlatformDescriptor
	inspections    map[string]app.PlatformInspection
	account        bool
	accountFacts   []app.AccountReadinessFact
	hasCustomFacts bool
	genericAPIKeys int
	status         w8runtime.LifecycleStatus
	failAt         string
	calls          []string
	onRead         func(string)
	contexts       []context.Context
}

func (source *rootOverviewSetupSource) record(ctx context.Context, name string) error {
	source.calls = append(source.calls, name)
	if ctx != nil {
		source.contexts = append(source.contexts, ctx)
	}
	if source.onRead != nil {
		source.onRead(name)
	}
	if source.failAt == name {
		return errors.New("SENTINEL_PRIVATE_ROOT_DETAIL")
	}
	return nil
}

func (source *rootOverviewSetupSource) PlatformDescriptors() []app.PlatformDescriptor {
	_ = source.record(nil, "descriptors")
	return source.descriptors
}

func (source *rootOverviewSetupSource) ReadSetupState(ctx context.Context) ([]app.AccountReadinessFact, int, error) {
	if err := source.record(ctx, "account"); err != nil {
		return nil, 0, err
	}
	if source.hasCustomFacts {
		return append([]app.AccountReadinessFact(nil), source.accountFacts...), source.genericAPIKeys, nil
	}
	if !source.account {
		return nil, source.genericAPIKeys, nil
	}
	id, _ := accounts.ParseAccountID("account-root-ready")
	return []app.AccountReadinessFact{{
		AccountID:      id,
		DisplayLabel:   "Root Ready",
		Enabled:        true,
		Authentication: app.AccountAuthenticationReady,
		Setup:          app.AccountSetupReady,
	}}, source.genericAPIKeys, nil
}

func (source *rootOverviewSetupSource) InspectPlatform(ctx context.Context, id string) (app.PlatformInspection, error) {
	return source.inspections[id], source.record(ctx, "inspect:"+id)
}

func (source *rootOverviewSetupSource) ServiceStatus(ctx context.Context) (w8runtime.LifecycleStatus, error) {
	return source.status, source.record(ctx, "service")
}

func rootSetupSource(t *testing.T, readyCount int) *rootOverviewSetupSource {
	t.Helper()
	source := &rootOverviewSetupSource{
		setupCLIFakeService: &setupCLIFakeService{}, descriptors: composePlatformDescriptors(),
		inspections: make(map[string]app.PlatformInspection), account: true, status: w8runtime.StatusInstalledLoadedRunning,
	}
	if len(source.descriptors) != 3 {
		t.Fatalf("fixture needs the current three registered platforms: %v", source.descriptors)
	}
	for index, descriptor := range source.descriptors {
		view := app.PlatformInspectionView{PlatformID: descriptor.ID, Presence: app.PlatformPresencePresent, EndpointVisibility: app.PlatformEndpointAbsent}
		if index < readyCount {
			view.EndpointVisibility = app.PlatformEndpointVisible
		}
		if err := view.Validate(); err != nil {
			t.Fatal(err)
		}
		source.inspections[descriptor.ID] = rootOverviewInspection{view}
	}
	return source
}

func TestTUIRootOverviewReadsEachSetupSourceOnceAndSharesSingleCompletionRule(t *testing.T) {
	for _, readyCount := range []int{0, 1, 3} {
		source := rootSetupSource(t, readyCount)
		ctx := context.Background()
		result, err := (tuiRootOverviewAdapter{source: source}).ReadRootOverview(ctx)
		if err != nil || !result.PlatformsKnown || !result.Readiness.AccountReady || !result.Readiness.ServiceReady || result.AnyPlatformReady != (readyCount > 0) || result.Readiness.PlatformReady != (readyCount > 0) {
			t.Fatalf("ready count %d: %#v / %v", readyCount, result, err)
		}
		wantCalls := []string{"descriptors", "account"}
		for index, descriptor := range source.descriptors {
			wantCalls = append(wantCalls, "inspect:"+descriptor.ID)
			if result.Platforms[index].DisplayName != descriptor.DisplayName || result.Platforms[index].Ready != (index < readyCount) {
				t.Fatalf("descriptor/readiness projection changed: %#v", result.Platforms)
			}
		}
		wantCalls = append(wantCalls, "service")
		if !reflect.DeepEqual(source.calls, wantCalls) {
			t.Fatalf("calls = %v, want %v", source.calls, wantCalls)
		}
		for _, used := range source.contexts {
			if used != ctx {
				t.Fatal("source calls did not share the single request context")
			}
		}
		shared, err := (tuiSetupReadinessAdapter{source: source}).ReadSetupReadiness(ctx)
		if err != nil || shared != result.Readiness || source.addCalls != 0 || source.planCalls != 0 || source.applyCalls != 0 || source.installCalls != 0 || source.startCalls != 0 {
			t.Fatalf("shared readiness changed or mutation occurred: %#v/%v source=%+v", shared, err, source.setupCLIFakeService)
		}
	}
}

func TestSetupCompletionRuleIdenticalAcrossCLIRootOverviewAndContinueSetup(t *testing.T) {
	id, _ := accounts.ParseAccountID("acc-rule-table")
	readyFact := app.AccountReadinessFact{AccountID: id, DisplayLabel: "ready@example.invalid", Enabled: true, Authentication: app.AccountAuthenticationReady, Setup: app.AccountSetupReady}
	disabledFact := app.AccountReadinessFact{AccountID: id, DisplayLabel: "disabled@example.invalid", Enabled: false, Authentication: app.AccountAuthenticationReady, Setup: app.AccountSetupReady}
	authFact := app.AccountReadinessFact{AccountID: id, DisplayLabel: "auth@example.invalid", Enabled: true, Authentication: app.AccountAuthenticationActionRequired, Setup: app.AccountSetupReady}
	setupFact := app.AccountReadinessFact{AccountID: id, DisplayLabel: "setup@example.invalid", Enabled: true, Authentication: app.AccountAuthenticationReady, Setup: app.AccountSetupActionRequired}

	tests := []struct {
		name              string
		facts             []app.AccountReadinessFact
		readyPlatforms    int
		genericAPIKeys    int
		serviceStatus     w8runtime.LifecycleStatus
		wantComplete      bool
		wantReadiness     tui.SetupReadiness
		wantPlatformToken string
	}{
		{
			name:              "ready account + 1 of 3 tools + running service",
			facts:             []app.AccountReadinessFact{readyFact},
			readyPlatforms:    1,
			genericAPIKeys:    0,
			serviceStatus:     w8runtime.StatusInstalledLoadedRunning,
			wantComplete:      true,
			wantReadiness:     tui.SetupReadiness{AccountReady: true, PlatformReady: true, ServiceReady: true},
			wantPlatformToken: "setup platform ready\n",
		},
		{
			name:              "ready account + 0 tools + 1 generic api key + running service",
			facts:             []app.AccountReadinessFact{readyFact},
			readyPlatforms:    0,
			genericAPIKeys:    1,
			serviceStatus:     w8runtime.StatusInstalledLoadedRunning,
			wantComplete:      true,
			wantReadiness:     tui.SetupReadiness{AccountReady: true, PlatformReady: true, ServiceReady: true},
			wantPlatformToken: "setup platform skipped\n",
		},
		{
			name:           "disabled account only",
			facts:          []app.AccountReadinessFact{disabledFact},
			readyPlatforms: 1,
			genericAPIKeys: 1,
			serviceStatus:  w8runtime.StatusInstalledLoadedRunning,
			wantComplete:   false,
			wantReadiness:  tui.SetupReadiness{AccountReady: false, PlatformReady: true, ServiceReady: true},
		},
		{
			name:           "account needs sign-in",
			facts:          []app.AccountReadinessFact{authFact},
			readyPlatforms: 1,
			genericAPIKeys: 0,
			serviceStatus:  w8runtime.StatusInstalledLoadedRunning,
			wantComplete:   false,
			wantReadiness:  tui.SetupReadiness{AccountReady: false, PlatformReady: true, ServiceReady: true},
		},
		{
			name:           "account needs setup",
			facts:          []app.AccountReadinessFact{setupFact},
			readyPlatforms: 1,
			genericAPIKeys: 0,
			serviceStatus:  w8runtime.StatusInstalledLoadedRunning,
			wantComplete:   false,
			wantReadiness:  tui.SetupReadiness{AccountReady: false, PlatformReady: true, ServiceReady: true},
		},
		{
			name:           "no tools and no generic api keys",
			facts:          []app.AccountReadinessFact{readyFact},
			readyPlatforms: 0,
			genericAPIKeys: 0,
			serviceStatus:  w8runtime.StatusInstalledLoadedRunning,
			wantComplete:   false,
			wantReadiness:  tui.SetupReadiness{AccountReady: true, PlatformReady: false, ServiceReady: true},
		},
		{
			name:           "service stopped",
			facts:          []app.AccountReadinessFact{readyFact},
			readyPlatforms: 0,
			genericAPIKeys: 1,
			serviceStatus:  w8runtime.StatusInstalledLoadedNotRunning,
			wantComplete:   false,
			wantReadiness:  tui.SetupReadiness{AccountReady: true, PlatformReady: true, ServiceReady: false},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			source := rootSetupSource(t, test.readyPlatforms)
			source.hasCustomFacts = true
			source.accountFacts = test.facts
			source.genericAPIKeys = test.genericAPIKeys
			source.status = test.serviceStatus

			ctx := context.Background()
			rootResult, err := (tuiRootOverviewAdapter{source: source}).ReadRootOverview(ctx)
			if err != nil {
				t.Fatalf("ReadRootOverview err = %v", err)
			}
			continueResult, err := (tuiSetupReadinessAdapter{source: source}).ReadSetupReadiness(ctx)
			if err != nil {
				t.Fatalf("ReadSetupReadiness err = %v", err)
			}
			if rootResult.Readiness != test.wantReadiness || continueResult != test.wantReadiness {
				t.Fatalf("readiness mismatch: root=%+v continue=%+v want=%+v", rootResult.Readiness, continueResult, test.wantReadiness)
			}
			if rootResult.HasGenericAPIKey != (test.genericAPIKeys > 0) {
				t.Fatalf("HasGenericAPIKey = %v, want %v", rootResult.HasGenericAPIKey, test.genericAPIKeys > 0)
			}

			var stdout, stderr bytes.Buffer
			exitCode := runSetupCommand(nil, strings.NewReader(""), &stdout, &stderr, &setupCLIFakeComposer{service: source})
			if test.wantComplete {
				if exitCode != 0 || stderr.Len() != 0 || !strings.Contains(stdout.String(), test.wantPlatformToken) || !strings.HasSuffix(stdout.String(), "setup service ready\nsetup complete\n") {
					t.Fatalf("CLI setup complete mismatch: code=%d stdout=%q stderr=%q", exitCode, stdout.String(), stderr.String())
				}
			} else {
				if exitCode != 1 || stderr.String() != "w8ro: setup_action_required\n" || !strings.HasSuffix(stdout.String(), "setup incomplete\n") || strings.Contains(stdout.String(), "setup complete\n") {
					t.Fatalf("CLI setup incomplete mismatch: code=%d stdout=%q stderr=%q", exitCode, stdout.String(), stderr.String())
				}
			}
		})
	}
}

func TestTUIRootOverviewUsesDescriptorDisplayNamesAndOrderWithoutPresenceInference(t *testing.T) {
	source := rootSetupSource(t, 0)
	source.descriptors[0], source.descriptors[2] = source.descriptors[2], source.descriptors[0]
	for index, name := range []string{"Zulu tool", "Alpha\u200e tool", "Middle tool"} {
		source.descriptors[index].DisplayName = name
	}
	result, err := (tuiRootOverviewAdapter{source: source}).ReadRootOverview(context.Background())
	if err != nil || result.AnyPlatformReady {
		t.Fatalf("present platform was treated as connected: %#v / %v", result, err)
	}
	for index, descriptor := range source.descriptors {
		if result.Platforms[index].DisplayName != descriptor.DisplayName {
			t.Fatalf("descriptor order/name changed: %#v", result)
		}
	}
}

func TestTUIRootOverviewAccountAndServiceFactsKeepCanonicalMeaning(t *testing.T) {
	for _, account := range []bool{false, true} {
		for _, status := range []w8runtime.LifecycleStatus{w8runtime.StatusNotInstalled, w8runtime.StatusInstalledNotLoaded, w8runtime.StatusInstalledLoadedNotRunning, w8runtime.StatusInstalledLoadedRunning} {
			source := rootSetupSource(t, 1)
			source.account, source.status = account, status
			result, err := (tuiRootOverviewAdapter{source: source}).ReadRootOverview(context.Background())
			if err != nil || result.Readiness.AccountReady != account || result.Readiness.ServiceReady != (status == w8runtime.StatusInstalledLoadedRunning) {
				t.Fatalf("account/service reinterpretation: %#v / %v", result, err)
			}
		}
	}
}

func TestTUIRootOverviewPartialFailureKeepsOnlyIndependentlyVerifiedDescriptorNames(t *testing.T) {
	for _, failure := range []string{"account", "service", "invalid service", "invalid descriptor", "no descriptors", "duplicate descriptor"} {
		t.Run(failure, func(t *testing.T) {
			source := rootSetupSource(t, 3)
			source.failAt = failure
			known := true
			switch failure {
			case "invalid service":
				source.status = "invalid"
			case "invalid descriptor":
				source.descriptors[1].DisplayName = "unsafe\nname"
				known = false
			case "no descriptors":
				source.descriptors = nil
				known = false
			case "duplicate descriptor":
				source.descriptors[1] = source.descriptors[0]
				known = false
			}
			result, err := (tuiRootOverviewAdapter{source: source}).ReadRootOverview(context.Background())
			if !errors.Is(err, errTUIFactUnavailable) || result.PlatformsKnown != known {
				t.Fatalf("partial error = %#v / %v", result, err)
			}
			if !known && len(result.Platforms) != 0 {
				t.Fatal("invalid descriptor set left partially trusted names")
			}
			if strings.Contains(err.Error(), "SENTINEL_PRIVATE_ROOT_DETAIL") {
				t.Fatal("private root error was not redacted")
			}
			if _, setupErr := (tuiSetupReadinessAdapter{source: source}).ReadSetupReadiness(context.Background()); !errors.Is(setupErr, errTUIFactUnavailable) {
				t.Fatalf("setup readiness error = %v, want errTUIFactUnavailable", setupErr)
			}
		})
	}
	for _, failure := range []string{"inspect:hermes", "invalid inspection"} {
		t.Run(failure, func(t *testing.T) {
			source := rootSetupSource(t, 3)
			if failure == "invalid inspection" {
				source.inspections[source.descriptors[0].ID] = rootOverviewInspection{}
			} else {
				source.failAt = failure
			}
			root, err := (tuiRootOverviewAdapter{source: source}).ReadRootOverview(context.Background())
			if err != nil || !root.PlatformsKnown || root.Platforms[0].Ready || !root.Platforms[1].Ready || !root.Platforms[2].Ready || !root.AnyPlatformReady || !root.Readiness.PlatformReady {
				t.Fatalf("inspect failure should mark only that platform not ready: %#v / %v", root, err)
			}
			shared, setupErr := (tuiSetupReadinessAdapter{source: source}).ReadSetupReadiness(context.Background())
			if setupErr != nil || shared != root.Readiness {
				t.Fatalf("setup readiness mismatch on inspect failure: %#v/%v vs %#v", shared, setupErr, root.Readiness)
			}
		})
	}
}

func TestSetupDisabledAccountWithPlatformInspectErrorMatchesAcrossAllSurfaces(t *testing.T) {
	disabledID, err := accounts.ParseAccountID("acc-disabled-inspect-err")
	if err != nil {
		t.Fatal(err)
	}
	disabledFact := app.AccountReadinessFact{
		AccountID:      disabledID,
		DisplayLabel:   "disabled@example.invalid",
		Enabled:        false,
		Authentication: app.AccountAuthenticationReady,
		Setup:          app.AccountSetupReady,
	}
	newSource := func() *rootOverviewSetupSource {
		// Index 0 (hermes) fails inspection, index 1 (openclaw) is ready, index 2 (opencode) is absent.
		source := rootSetupSource(t, 2)
		source.hasCustomFacts = true
		source.accountFacts = []app.AccountReadinessFact{disabledFact}
		source.failAt = "inspect:hermes"
		source.status = w8runtime.StatusInstalledLoadedRunning
		return source
	}

	ctx := context.Background()
	wantReadiness := tui.SetupReadiness{AccountReady: false, PlatformReady: true, ServiceReady: true}
	rootResult, err := (tuiRootOverviewAdapter{source: newSource()}).ReadRootOverview(ctx)
	if err != nil || !rootResult.PlatformsKnown || rootResult.Platforms[0].Ready || !rootResult.Platforms[1].Ready || rootResult.Readiness != wantReadiness {
		t.Fatalf("ReadRootOverview = %#v / %v", rootResult, err)
	}
	continueResult, err := (tuiSetupReadinessAdapter{source: newSource()}).ReadSetupReadiness(ctx)
	if err != nil || continueResult != wantReadiness {
		t.Fatalf("ReadSetupReadiness = %#v / %v", continueResult, err)
	}

	// Render TUI root and System screens through the shared adapters.
	header := testMainTUIHeader()
	header.RootOverview = tuiRootOverviewAdapter{source: newSource()}
	header.SetupReadiness = tuiSetupReadinessAdapter{source: newSource()}
	input, writer := io.Pipe()
	t.Cleanup(func() { _ = input.Close(); _ = writer.Close() })
	output := newSentinelOutput(t)
	program, err := tui.NewProgram(input, output, header)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = program.Run()
	}()
	t.Cleanup(func() {
		program.Kill()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("program cleanup join timed out")
		}
	})
	startSentinelFrame(t, program, output, done)
	output.waitText(t, done, "Get started")
	output.waitText(t, done, "○ Add an account")
	output.waitText(t, done, "● Connect a platform")
	output.waitText(t, done, "○ Hermes Agent")
	output.waitText(t, done, "● OpenClaw")
	if strings.Contains(output.String(), "SENTINEL_PRIVATE_ROOT_DETAIL") {
		t.Fatal("root overview leaked private platform inspect error")
	}
	for range 7 {
		program.Send(tea.KeyPressMsg{Code: tea.KeyDown})
	}
	program.Send(tea.KeyPressMsg{Code: tea.KeyEnter})
	output.waitText(t, done, "Continue Setup")

	// CLI w8ro setup reports setup_action_required with the same incomplete decision.
	var stdout, stderr bytes.Buffer
	exitCode := runSetupCommand(nil, strings.NewReader(""), &stdout, &stderr, &setupCLIFakeComposer{service: newSource()})
	if exitCode != 1 || stderr.String() != "w8ro: setup_action_required\n" ||
		!strings.Contains(stdout.String(), "setup account action_required") ||
		!strings.Contains(stdout.String(), "setup platform detected id=hermes state=blocked") ||
		!strings.HasSuffix(stdout.String(), "setup incomplete\n") {
		t.Fatalf("CLI setup = %d/%q/%q", exitCode, stdout.String(), stderr.String())
	}
}

func TestTUIRootOverviewStopsCallingSourcesAfterContextCancellation(t *testing.T) {
	want := []string{"descriptors", "account", "inspect:hermes", "inspect:openclaw", "inspect:opencode", "service"}
	for stopIndex, stop := range want {
		t.Run(stop, func(t *testing.T) {
			source := rootSetupSource(t, 3)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			source.onRead = func(name string) {
				if name == stop {
					cancel()
				}
			}
			_, err := (tuiRootOverviewAdapter{source: source}).ReadRootOverview(ctx)
			if !errors.Is(err, errTUIFactUnavailable) || !reflect.DeepEqual(source.calls, want[:stopIndex+1]) {
				t.Fatalf("calls after cancellation: %v / %v", source.calls, err)
			}
		})
	}
	for _, ctx := range []context.Context{nil, func() context.Context { ctx, cancel := context.WithCancel(context.Background()); cancel(); return ctx }()} {
		source := rootSetupSource(t, 3)
		if _, err := (tuiRootOverviewAdapter{source: source}).ReadRootOverview(ctx); !errors.Is(err, errTUIFactUnavailable) || len(source.calls) != 0 {
			t.Fatalf("invalid context reached source: %v / %v", source.calls, err)
		}
	}
}

func TestComposeTUISetupReadersShareOneSourceAndOneCleanup(t *testing.T) {
	source := rootSetupSource(t, 1)
	composer := &setupCLIFakeComposer{service: source}
	setup, root, cleanup := composeTUISetupReadiness(composer)
	rootResult, rootErr := root.ReadRootOverview(context.Background())
	setupResult, setupErr := setup.ReadSetupReadiness(context.Background())
	if rootErr != nil || setupErr != nil || rootResult.Readiness != setupResult || !rootResult.AnyPlatformReady || !setupResult.PlatformReady || composer.calls != 1 || composer.cleanup != 0 {
		t.Fatalf("composition changed ownership/readiness: %#v / %#v / %v / %v / %+v", rootResult, setupResult, rootErr, setupErr, composer)
	}
	cleanup()
	if composer.cleanup != 1 {
		t.Fatalf("source cleanup = %d", composer.cleanup)
	}
	setup, root, cleanup = composeTUISetupReadiness(nil)
	if _, err := root.ReadRootOverview(context.Background()); !errors.Is(err, errTUIFactUnavailable) {
		t.Fatalf("nil composer root = %v", err)
	}
	if _, err := setup.ReadSetupReadiness(context.Background()); !errors.Is(err, errTUIFactUnavailable) {
		t.Fatalf("nil composer setup = %v", err)
	}
	cleanup()
}
