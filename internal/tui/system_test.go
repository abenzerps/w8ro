package tui

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/colorprofile"
)

type diagnosticsReaderStub struct {
	report        DiagnosticsReport
	err           error
	calls         int
	networkCalls  int
	mutationCalls int
}

func (reader *diagnosticsReaderStub) ReadDiagnostics(
	context.Context,
) (DiagnosticsReport, error) {
	reader.calls++
	return cloneDiagnosticsReport(reader.report), reader.err
}

type gatewayStatusReaderStub struct {
	status         GatewayStatus
	err            error
	calls          int
	stateReadCalls int
	stateWrites    int
	upstreamCalls  int
}

func (reader *gatewayStatusReaderStub) ReadGatewayStatus(
	context.Context,
) (GatewayStatus, error) {
	reader.calls++
	return reader.status, reader.err
}

type blockingGatewayStatusReader struct {
	calls int
}

func (reader *blockingGatewayStatusReader) ReadGatewayStatus(
	ctx context.Context,
) (GatewayStatus, error) {
	reader.calls++
	<-ctx.Done()
	return GatewayStatus{}, ctx.Err()
}

type setupReadinessReaderStub struct {
	readiness      SetupReadiness
	err            error
	calls          int
	stateReadCalls int
	mutationCalls  int
	networkCalls   int
}

func (reader *setupReadinessReaderStub) ReadSetupReadiness(
	context.Context,
) (SetupReadiness, error) {
	reader.calls++
	reader.stateReadCalls++
	return reader.readiness, reader.err
}

type blockingSetupReadinessReader struct {
	calls int
}

func (reader *blockingSetupReadinessReader) ReadSetupReadiness(
	ctx context.Context,
) (SetupReadiness, error) {
	reader.calls++
	<-ctx.Done()
	return SetupReadiness{}, ctx.Err()
}

type countingPlatformActionExecutor struct {
	inspectCalls int
	planCalls    int
	applyCalls   int
}

func (executor *countingPlatformActionExecutor) InspectPlatformAction(
	context.Context,
	string,
) (PlatformActionInspection, PlatformActionOutcome) {
	executor.inspectCalls++
	return nil, PlatformActionUnavailable
}

func (executor *countingPlatformActionExecutor) PlanPlatformAction(
	context.Context,
	PlatformActionInspection,
	PlatformAction,
) (PlatformActionPlan, PlatformActionOutcome) {
	executor.planCalls++
	return nil, PlatformActionUnavailable
}

func (executor *countingPlatformActionExecutor) ApplyPlatformAction(
	context.Context,
	PlatformActionPlan,
) PlatformActionOutcome {
	executor.applyCalls++
	return PlatformActionUnavailable
}

func testDiagnosticsReport() DiagnosticsReport {
	return DiagnosticsReport{
		Status: "warning",
		Groups: []DiagnosticsGroup{
			{
				ID:    "system",
				Label: "System",
				Checks: []DiagnosticsCheck{{
					Status:  "ok",
					Code:    "system_supported",
					Message: "Supported operating system and architecture.",
				}},
			},
			{
				ID:    "local_state",
				Label: "Local state",
				Checks: []DiagnosticsCheck{
					{
						Status:  "warning",
						Code:    "state_mutation_in_progress",
						Message: "A local state mutation is in progress. Retry the command.",
						Action:  "retry",
					},
					{
						Status:  "info",
						Code:    "state_missing",
						Message: "Local state has not been created yet.",
					},
				},
			},
		},
	}
}

func TestSystemListAppendsContinueSetupOnlyWhenSetupIsIncomplete(t *testing.T) {
	base := []string{"Diagnostics", "Gateway Status", "About"}
	complete := systemListPresentation(setupReadinessFact{
		state: systemReady,
		readiness: SetupReadiness{
			AccountReady:  true,
			PlatformReady: true,
			ServiceReady:  true,
		},
	}, 2)
	if !equalSystemLines(complete.lines, base) {
		t.Fatalf("complete System items = %#v, want %#v", complete.lines, base)
	}

	for _, readiness := range []SetupReadiness{
		{PlatformReady: true, ServiceReady: true},
		{AccountReady: true, ServiceReady: true},
		{AccountReady: true, PlatformReady: true},
		{},
	} {
		presentation := systemListPresentation(setupReadinessFact{
			state:     systemReady,
			readiness: readiness,
		}, 2)
		want := append(append([]string(nil), base...), "Continue Setup")
		if !equalSystemLines(presentation.lines, want) {
			t.Fatalf("incomplete System items = %#v, want %#v", presentation.lines, want)
		}
		if presentation.selectedLine == nil || *presentation.selectedLine != 2 {
			t.Fatalf("About selection changed: %#v", presentation.selectedLine)
		}
	}
}

func equalSystemLines(got, want []string) bool {
	return strings.Join(got, "\x00") == strings.Join(want, "\x00")
}

func TestSystemNavigationOpensEveryScreenAndEscapesToMainMenu(t *testing.T) {
	for _, item := range []systemItem{
		systemDiagnostics,
		systemGatewayStatus,
		systemAbout,
	} {
		current := modelAtSize(96, 28)
		current.selection = 7
		current.screen = screenSystemList
		current.setupReadiness = setupReadinessFact{
			state: systemReady,
			readiness: SetupReadiness{
				AccountReady:  true,
				PlatformReady: true,
				ServiceReady:  true,
			},
		}
		current.systemSelection = int(item)
		updated, command := current.Update(keyCode(tea.KeyEnter))
		detail := updated.(model)
		if detail.screen != screenSystemDetail {
			t.Fatalf("System item %d did not open", int(item))
		}
		switch item {
		case systemDiagnostics:
			if command == nil || detail.diagnostics.state != systemLoading {
				t.Fatal("Diagnostics did not enter loading state")
			}
		case systemGatewayStatus:
			if command == nil || detail.gatewayStatus.state != systemLoading {
				t.Fatal("Gateway Status did not enter loading state")
			}
		case systemAbout:
			if command != nil {
				t.Fatal("About started background work")
			}
		}
		if strings.Contains(
			stripRenderStyles(detail.View().Content),
			"Enter Open",
		) {
			t.Fatalf("System detail %d advertised Enter", int(item))
		}
		detail = updateModel(t, detail, keyCode(tea.KeyEscape))
		if detail.screen != screenRoot || detail.selection != 7 {
			t.Fatalf(
				"detail Esc did not return to System root entry: screen=%d selection=%d",
				detail.screen,
				detail.selection,
			)
		}
	}

	current := modelAtSize(96, 28)
	current.selection = 7
	current.screen = screenSystemList
	current = updateModel(t, current, keyText("q"))
	if current.screen != screenRoot || current.selection != 7 {
		t.Fatalf("System list q did not return to root: %#v", current)
	}
}

func TestSystemHelpHasBackPrecedence(t *testing.T) {
	current := modelAtSize(72, 20)
	current.selection = 7
	current.screen = screenSystemDetail
	current.systemSelection = int(systemAbout)
	current.focus = focusContext
	current = current.normalized()
	current = updateModel(t, current, keyText("?"))
	current = updateModel(t, current, keyText("q"))
	if current.helpVisible || current.screen != screenSystemDetail {
		t.Fatal("q did not close help before leaving System detail")
	}
	current = updateModel(t, current, keyCode(tea.KeyEscape))
	if current.screen != screenRoot || current.selection != 7 {
		t.Fatal("Esc did not return from System detail to main menu")
	}
}

func TestDiagnosticsPreservesTypedReportAndIsReadOnly(t *testing.T) {
	report := testDiagnosticsReport()
	reader := &diagnosticsReaderStub{report: report}
	message := loadDiagnostics(reader, time.Second)().(diagnosticsMessage)
	if !message.ok || reader.calls != 1 {
		t.Fatalf("Diagnostics read failed: %#v calls=%d", message, reader.calls)
	}
	got := diagnosticsPresentation(diagnosticsFact{
		state:  systemReady,
		report: message.report,
	})
	want := []string{
		"Overall: Warning",
		"System",
		"[OK] Supported operating system and architecture. (system_supported)",
		"Local state",
		"[WARN] A local state mutation is in progress. Retry the command. (state_mutation_in_progress)",
		"[INFO] Local state has not been created yet. (state_missing)",
	}
	if strings.Join(got.lines, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("Diagnostics changed report order or semantics: %#v", got.lines)
	}
	if reader.networkCalls != 0 || reader.mutationCalls != 0 {
		t.Fatalf(
			"Diagnostics network=%d mutation=%d",
			reader.networkCalls,
			reader.mutationCalls,
		)
	}
}

func TestDiagnosticsPresentsUnsupportedSystemWarning(t *testing.T) {
	report := DiagnosticsReport{
		Status: "warning",
		Groups: []DiagnosticsGroup{
			{
				ID:    "system",
				Label: "System",
				Checks: []DiagnosticsCheck{{
					Status:  "warning",
					Code:    "system_unsupported",
					Message: "Unsupported operating system or architecture. w8ro supports macOS on Apple silicon and Linux on x86_64.",
				}},
			},
			{
				ID:    "local_state",
				Label: "Local state",
				Checks: []DiagnosticsCheck{{
					Status:  "ok",
					Code:    "state_ready",
					Message: "Local state is ready.",
				}},
			},
		},
	}
	got := diagnosticsPresentation(diagnosticsFact{
		state:  systemReady,
		report: report,
	})
	want := []string{
		"Overall: Warning",
		"System",
		"[WARN] Unsupported operating system or architecture. w8ro supports macOS on Apple silicon and Linux on x86_64. (system_unsupported)",
		"Local state",
		"[OK] Local state is ready. (state_ready)",
	}
	if strings.Join(got.lines, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("Diagnostics unsupported system output = %#v, want %#v", got.lines, want)
	}
}

func TestDiagnosticsWrapPreservesContentAlignmentAndRoles(t *testing.T) {
	for _, fallback := range []bool{false, true} {
		for _, message := range []string{
			"A future diagnostic check needs attention. Retry the command and check the local service before continuing.",
			strings.Repeat("界", 70),
		} {
			current := screenGoldenModel(t, "diagnostics", 54, 14)
			current.styles = newStyleSheet(true, !fallback, fallback, colorprofile.TrueColor, false)
			current.diagnostics.report = DiagnosticsReport{Status: "warning", Groups: []DiagnosticsGroup{
				{Label: "System", Checks: []DiagnosticsCheck{{Status: "warning", Code: "future_check", Message: message}}},
				{Label: "Local state", Checks: []DiagnosticsCheck{{Status: "info", Code: "state_ready", Message: "Local state is ready."}}},
			}}
			current = current.normalized()
			presentation := current.contextPresentation()
			if !presentation.lineHeadings[1] || presentation.lineStatuses[2] != diagnosticsSemanticStatus("warning") {
				t.Fatal("wrapping changed the first heading or check status")
			}
			nextHeading := -1
			for index := 2; index < len(presentation.lines); index++ {
				if presentation.lineHeadings[index] {
					nextHeading = index
					break
				}
			}
			if nextHeading <= 3 || presentation.lineStatuses[nextHeading+1] != diagnosticsSemanticStatus("info") {
				t.Fatal("wrapping lost a later heading or check status")
			}
			indent := lipgloss.Width(current.styles.statusIndicator(diagnosticsSemanticStatus("warning"), 0) + " ")
			var content strings.Builder
			for index, line := range presentation.lines[2:nextHeading] {
				width := lipgloss.Width(line)
				if index == 0 {
					width += indent
				} else {
					if !strings.HasPrefix(line, strings.Repeat(" ", indent)) {
						t.Fatalf("continuation is not aligned: %q", line)
					}
					if _, marked := presentation.lineStatuses[index+2]; marked {
						t.Fatal("continuation gained a repeated status marker")
					}
				}
				if width > current.contextContentWidth() || strings.Contains(line, "…") {
					t.Fatalf("check clipped or exceeded the pane: %q", line)
				}
				content.WriteString(strings.Join(strings.Fields(line), ""))
			}
			want := strings.Join(strings.Fields("[WARN] "+message+" (future_check)"), "")
			if content.String() != want {
				t.Fatalf("wrapping lost content: got %q want %q", content.String(), want)
			}
			assertRenderBounds(t, current.View().Content, 54, 14)
		}
	}
}

func TestDiagnosticsWrappedContentScrollAndResize(t *testing.T) {
	current := screenGoldenModel(t, "diagnostics", 54, 14)
	if !current.contextViewport().Scrollable {
		t.Fatal("wrapped findings did not enter the viewport")
	}
	current = updateModel(t, current, keyCode(tea.KeyEnd))
	view := stripRenderStyles(current.View().Content)
	if !strings.Contains(view, "(update_unknown)") || strings.Contains(view, "…") {
		t.Fatalf("last finding cannot be read: %q", view)
	}
	for _, size := range [][2]int{{80, 24}, {120, 36}, {54, 14}} {
		current = updateModel(t, current, tea.WindowSizeMsg{Width: size[0], Height: size[1]})
		viewport := current.contextViewport()
		if current.contextOffset < 0 || current.contextOffset > viewport.MaxOffset {
			t.Fatal("resize retained an invalid offset")
		}
		assertRenderBounds(t, current.View().Content, size[0], size[1])
	}
	current = updateModel(t, current, keyCode(tea.KeyHome))
	if current.contextOffset != 0 || !strings.Contains(stripRenderStyles(current.View().Content), "Overall: OK") {
		t.Fatal("Home did not return to the first finding")
	}
}

func TestSystemAsyncStatesAndErrorRedaction(t *testing.T) {
	for _, test := range []struct {
		presentation contextPresentation
		want         string
	}{
		{
			diagnosticsPresentation(diagnosticsFact{state: systemLoading}),
			"Loading diagnostics…",
		},
		{
			diagnosticsPresentation(diagnosticsFact{state: systemUnavailable}),
			"Diagnostics could not be read.",
		},
		{
			gatewayStatusPresentation(gatewayStatusFact{state: systemLoading}, serviceFact{}),
			"Checking gateway status…",
		},
		{
			gatewayStatusPresentation(gatewayStatusFact{state: systemUnavailable}, serviceFact{}),
			"Gateway status could not be read.",
		},
	} {
		if got := strings.Join(test.presentation.lines, "\n"); got != test.want {
			t.Fatalf("state = %q, want %q", got, test.want)
		}
	}

	secret := errors.New("/private/state.json credential=secret provider-body")
	diagnosticsMessage := loadDiagnostics(
		&diagnosticsReaderStub{err: secret},
		time.Second,
	)().(diagnosticsMessage)
	gatewayMessage := loadGatewayStatus(
		&gatewayStatusReaderStub{err: secret},
		time.Second,
	)().(gatewayStatusMessage)
	current := modelAtSize(96, 28)
	current.screen = screenSystemDetail
	current.systemSelection = int(systemDiagnostics)
	current.diagnostics = diagnosticsFact{state: systemLoading}
	current = updateModel(t, current, diagnosticsMessage)
	rendered := current.View().Content
	current.systemSelection = int(systemGatewayStatus)
	current.gatewayStatus = gatewayStatusFact{state: systemLoading}
	current = updateModel(t, current, gatewayMessage)
	rendered += current.View().Content
	for _, forbidden := range []string{"state.json", "credential", "secret", "provider-body"} {
		if strings.Contains(rendered, forbidden) {
			t.Fatalf("System error leaked %q: %q", forbidden, rendered)
		}
	}
}

func TestSetupReadinessLoadingUnavailableAndBoundedStatesAreDistinct(t *testing.T) {
	loading := systemListPresentation(
		setupReadinessFact{state: systemLoading},
		0,
	)
	if rendered := strings.Join(loading.lines, "\n"); !strings.Contains(rendered, "Setup readiness: Loading…") ||
		strings.Contains(rendered, "Continue Setup") {
		t.Fatalf("loading readiness presentation = %q", rendered)
	}

	unavailable := systemListPresentation(
		setupReadinessFact{state: systemUnavailable},
		0,
	)
	if rendered := strings.Join(unavailable.lines, "\n"); !strings.Contains(rendered, "Setup readiness could not be determined.") ||
		strings.Contains(rendered, "Continue Setup") {
		t.Fatalf("unavailable readiness presentation = %q", rendered)
	}

	blocked := &blockingSetupReadinessReader{}
	message := loadSetupReadiness(
		blocked,
		time.Millisecond,
		1,
	)().(setupReadinessMessage)
	if message.ok || blocked.calls != 1 {
		t.Fatalf("bounded readiness = %#v calls=%d", message, blocked.calls)
	}
	secret := errors.New("/private/state.json credential=secret provider-body")
	message = loadSetupReadiness(
		&setupReadinessReaderStub{err: secret},
		time.Second,
		1,
	)().(setupReadinessMessage)
	current := modelAtSize(96, 28)
	current.screen = screenSystemList
	current.setupReadiness = setupReadinessFact{state: systemLoading}
	current.setupReadinessRequest = 1
	current = updateModel(t, current, message)
	rendered := current.View().Content
	for _, forbidden := range []string{
		"state.json", "credential", "secret", "provider-body",
	} {
		if strings.Contains(rendered, forbidden) {
			t.Fatalf("readiness error leaked %q: %q", forbidden, rendered)
		}
	}
}

func TestSetupReadinessReadsOnceOnEverySystemEntryAndRemainsReadOnly(t *testing.T) {
	reader := &setupReadinessReaderStub{
		readiness: SetupReadiness{PlatformReady: true, ServiceReady: true},
	}
	current := modelAtSize(96, 28)
	current.header.SetupReadiness = reader
	current.selection = 7
	for entry := 1; entry <= 2; entry++ {
		if entry == 2 {
			reader.readiness = SetupReadiness{
				AccountReady:  true,
				PlatformReady: true,
				ServiceReady:  true,
			}
		}
		updated, command := current.Update(keyCode(tea.KeyEnter))
		current = updated.(model)
		if command == nil || current.screen != screenSystemList ||
			current.setupReadiness.state != systemLoading {
			t.Fatalf("System entry %d did not start readiness: %#v", entry, current)
		}
		if reader.calls != entry-1 {
			t.Fatalf("readiness ran synchronously: calls=%d entry=%d", reader.calls, entry)
		}
		current = updateModel(t, current, command().(setupReadinessMessage))
		continueVisible := strings.Contains(current.View().Content, "Continue Setup")
		if reader.calls != entry || current.setupReadiness.state != systemReady ||
			continueVisible != (entry == 1) {
			t.Fatalf("System entry %d readiness = %#v calls=%d", entry, current.setupReadiness, reader.calls)
		}
		current = updateModel(t, current, keyText("q"))
	}
	if reader.stateReadCalls != 2 || reader.mutationCalls != 0 ||
		reader.networkCalls != 0 {
		t.Fatalf(
			"readiness reads=%d mutation=%d network=%d",
			reader.stateReadCalls,
			reader.mutationCalls,
			reader.networkCalls,
		)
	}
}

func TestSetupReadinessRejectsAStaleResultFromAnEarlierSystemEntry(t *testing.T) {
	current := modelAtSize(96, 28)
	current.selection = 7
	updated, firstCommand := current.Update(keyCode(tea.KeyEnter))
	current = updated.(model)
	firstRequest := current.setupReadinessRequest
	if firstCommand == nil || firstRequest == 0 {
		t.Fatal("first System entry did not start readiness")
	}
	current = updateModel(t, current, keyText("q"))
	updated, secondCommand := current.Update(keyCode(tea.KeyEnter))
	current = updated.(model)
	secondRequest := current.setupReadinessRequest
	if secondCommand == nil || secondRequest == firstRequest {
		t.Fatal("second System entry did not start a distinct readiness request")
	}

	current = updateModel(t, current, setupReadinessMessage{
		readiness: SetupReadiness{},
		ok:        true,
		request:   firstRequest,
	})
	if current.setupReadiness.state != systemLoading ||
		strings.Contains(current.View().Content, "Continue Setup") {
		t.Fatalf("stale readiness changed current entry: %#v", current.setupReadiness)
	}
	current = updateModel(t, current, setupReadinessMessage{
		readiness: SetupReadiness{
			AccountReady:  true,
			PlatformReady: true,
			ServiceReady:  true,
		},
		ok:      true,
		request: secondRequest,
	})
	if current.setupReadiness.state != systemReady ||
		strings.Contains(current.View().Content, "Continue Setup") {
		t.Fatalf("current readiness was not applied: %#v", current.setupReadiness)
	}
}

func TestContinueSetupPresentsCanonicalOrderAndSelectsFirstMissingStep(t *testing.T) {
	current := continueSetupDetailModel(SetupReadiness{
		AccountReady:  true,
		PlatformReady: false,
		ServiceReady:  false,
	})
	presentation := current.contextPresentation()
	want := []string{
		"Account · Complete",
		"Platform · Action required",
		"Background service · Action required",
	}
	if !equalSystemLines(presentation.lines, want) ||
		presentation.selectedLine == nil || *presentation.selectedLine != 1 {
		t.Fatalf("Continue Setup presentation = %#v selected=%#v", presentation.lines, presentation.selectedLine)
	}

	current = updateModel(t, current, keyCode(tea.KeyDown))
	if current.continueSetupSelection != 2 {
		t.Fatalf("next missing step = %d, want managed runtime", current.continueSetupSelection)
	}
	current = updateModel(t, current, keyCode(tea.KeyUp))
	if current.continueSetupSelection != 1 {
		t.Fatalf("previous missing step = %d, want platform", current.continueSetupSelection)
	}
}

func TestContinueSetupNavigationDoesNotExecuteOrChainMutations(t *testing.T) {
	platformReader := &headerPlatformsStub{rows: []PlatformRow{testPlatformRow(
		PlatformInspectionReady,
		PlatformPresenceAbsent,
		PlatformEndpointAbsent,
	)}}
	platformActions := &countingPlatformActionExecutor{}
	serviceReader := &headerServiceStub{status: ServiceStatusNotInstalled}
	serviceActions := &headerServiceActionsStub{}
	accountActions := &headerAccountActionsStub{}
	accountSetup := &headerAccountSetupStub{available: false}
	dependencies := func(current *model) {
		current.header.Platforms = platformReader
		current.header.PlatformActions = platformActions
		current.header.Service = serviceReader
		current.header.ServiceActions = serviceActions
		current.header.AccountActions = accountActions
		current.header.AccountSetup = accountSetup
	}

	account := continueSetupDetailModel(SetupReadiness{})
	dependencies(&account)
	updated, command := account.Update(keyCode(tea.KeyEnter))
	account = updated.(model)
	if command != nil || account.setupFlow != setupFlowProvider ||
		accountSetup.starts != 0 {
		t.Fatalf("account navigation executed setup: flow=%d starts=%d", account.setupFlow, accountSetup.starts)
	}

	platform := continueSetupDetailModel(SetupReadiness{})
	dependencies(&platform)
	platform = updateModel(t, platform, keyCode(tea.KeyDown))
	updated, command = platform.Update(keyCode(tea.KeyEnter))
	platform = updated.(model)
	if command == nil || platform.screen != screenPlatforms ||
		platform.platforms.state != platformsLoading {
		t.Fatalf("platform navigation = %#v", platform)
	}
	platform = updateModel(t, platform, command().(platformsMessage))
	if platformReader.calls != 1 || platformReader.mutationCalls != 0 ||
		platformActions.inspectCalls != 0 || platformActions.planCalls != 0 ||
		platformActions.applyCalls != 0 {
		t.Fatalf(
			"platform reads=%d mutations=%d actions=%d/%d/%d",
			platformReader.calls,
			platformReader.mutationCalls,
			platformActions.inspectCalls,
			platformActions.planCalls,
			platformActions.applyCalls,
		)
	}

	service := continueSetupDetailModel(SetupReadiness{})
	dependencies(&service)
	service = updateModel(t, service, keyCode(tea.KeyDown))
	service = updateModel(t, service, keyCode(tea.KeyDown))
	updated, command = service.Update(keyCode(tea.KeyEnter))
	service = updated.(model)
	if command == nil || service.screen != screenService ||
		service.service.state != factLoading {
		t.Fatalf("service navigation = %#v", service)
	}
	service = updateModel(t, service, command().(serviceFactMessage))
	if serviceReader.calls != 1 || serviceReader.mutationCalls != 0 ||
		len(serviceActions.calls) != 0 || accountActions.calls != 0 ||
		accountSetup.starts != 0 {
		t.Fatalf(
			"service reads=%d mutations=%d actions=%d account-actions=%d setup-starts=%d",
			serviceReader.calls,
			serviceReader.mutationCalls,
			len(serviceActions.calls),
			accountActions.calls,
			accountSetup.starts,
		)
	}
}

func continueSetupDetailModel(readiness SetupReadiness) model {
	current := modelAtSize(96, 28)
	current.selection = 7
	current.screen = screenSystemList
	current.setupReadiness = setupReadinessFact{
		state:     systemReady,
		readiness: readiness,
	}
	current.systemSelection = 3
	updated, _ := current.Update(keyCode(tea.KeyEnter))
	return updated.(model)
}

func TestGatewayProbeIsBoundedAndRunsOnlyWhenOpened(t *testing.T) {
	blocked := &blockingGatewayStatusReader{}
	if message := loadGatewayStatus(
		blocked,
		time.Millisecond,
	)().(gatewayStatusMessage); message.ok {
		t.Fatal("timed-out Gateway Status probe reported success")
	}
	if blocked.calls != 1 {
		t.Fatalf("bounded probe calls = %d", blocked.calls)
	}

	reader := &gatewayStatusReaderStub{
		status: GatewayStatus{Status: "ready", Serving: true},
	}
	current := modelAtSize(96, 28)
	current.header.Gateway = reader
	current.selection = 7
	current.screen = screenSystemList
	current.setupReadiness = setupReadinessFact{
		state: systemReady,
		readiness: SetupReadiness{
			AccountReady:  true,
			PlatformReady: true,
			ServiceReady:  true,
		},
	}
	current.systemSelection = int(systemGatewayStatus)
	for range 2 {
		updated, command := current.Update(keyCode(tea.KeyEnter))
		current = updated.(model)
		if command == nil {
			t.Fatal("opening Gateway Status did not start its one probe")
		}
		current = updateModel(t, current, command().(gatewayStatusMessage))
		current = updateModel(t, current, keyText("q"))
	}
	if reader.calls != 2 || reader.stateReadCalls != 0 ||
		reader.stateWrites != 0 || reader.upstreamCalls != 0 {
		t.Fatalf(
			"probe=%d state-read=%d state-write=%d upstream=%d",
			reader.calls,
			reader.stateReadCalls,
			reader.stateWrites,
			reader.upstreamCalls,
		)
	}
}

func TestAboutUsesCanonicalFactsWithoutIOOrResolvedHome(t *testing.T) {
	current := modelAtSize(96, 28)
	presentation := aboutPresentation(current.header.About)
	rendered := strings.Join(presentation.lines, "\n")
	for _, fact := range []string{
		"Product: w8ro",
		"Executable: w8ro",
		"Version: test-version",
		"Revision: test-revision",
		"Gateway: 127.0.0.1:8765",
		"State root: ~/.w8ro",
		"License: MIT",
		"Unsupported compatibility mode",
	} {
		if !strings.Contains(rendered, fact) {
			t.Fatalf("About fact %q missing: %q", fact, rendered)
		}
	}
	if strings.Contains(rendered, "/Users/") {
		t.Fatalf("About exposed resolved home: %q", rendered)
	}
}

func TestSystemPresentationOwnsNoProviderOrAccountKindRule(t *testing.T) {
	for _, name := range []string{
		"system.go", "model.go", "interaction.go", "render.go",
	} {
		content, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		for _, forbidden := range []string{
			"google-gemini", "\"personal\"", "AccountKind", "PlatformID",
		} {
			if strings.Contains(string(content), forbidden) {
				t.Fatalf("%s contains policy token %q", name, forbidden)
			}
		}
	}
}

func TestSystemSizeMatrixScreensScrollAndHelpRemainBounded(t *testing.T) {
	report := testDiagnosticsReport()
	for index := 0; index < 18; index++ {
		report.Groups[1].Checks = append(
			report.Groups[1].Checks,
			DiagnosticsCheck{
				Status:  "warning",
				Code:    "check_" + strings.Repeat("x", index+1),
				Message: "A local check needs attention.",
				Action:  "retry",
			},
		)
	}
	for _, size := range [][2]int{
		{120, 36}, {96, 28}, {72, 20}, {54, 14}, {40, 12},
	} {
		for _, profile := range []byte{0, 2, 1} {
			for _, fact := range []setupReadinessFact{
				{state: systemLoading},
				{state: systemUnavailable},
				{state: systemReady, readiness: SetupReadiness{}},
				{
					state: systemReady,
					readiness: SetupReadiness{
						AccountReady:  true,
						PlatformReady: true,
						ServiceReady:  true,
					},
				},
			} {
				current := modelAtSize(size[0], size[1])
				current = updateModel(t, current, colorProfileMessage(t, profile))
				current.screen = screenSystemList
				current.setupReadiness = fact
				current.contextOffset = 8
				current = current.normalized()
				assertShellFrame(t, current.View().Content, size[0], size[1])
				if current.layout.Mode != layoutTooSmall {
					help := updateModel(t, current, keyText("?"))
					help.contextOffset = 3
					help = help.normalized()
					assertShellFrame(t, help.View().Content, size[0], size[1])
				}
			}
			for _, item := range []systemItem{
				systemDiagnostics,
				systemGatewayStatus,
				systemAbout,
				systemContinueSetup,
			} {
				current := modelAtSize(size[0], size[1])
				current = updateModel(t, current, colorProfileMessage(t, profile))
				current.screen = screenSystemDetail
				current.systemSelection = int(item)
				current.setupReadiness = setupReadinessFact{
					state:     systemReady,
					readiness: SetupReadiness{},
				}
				current.continueSetupSelection = 0
				current.diagnostics = diagnosticsFact{
					state:  systemReady,
					report: report,
				}
				current.gatewayStatus = gatewayStatusFact{
					state: systemReady,
					status: GatewayStatus{
						Status:  "degraded",
						Serving: false,
					},
				}
				current.contextOffset = 8
				current = current.normalized()
				assertShellFrame(t, current.View().Content, size[0], size[1])
				if current.layout.Mode != layoutTooSmall {
					help := updateModel(t, current, keyText("?"))
					help.contextOffset = 3
					help = help.normalized()
					assertShellFrame(t, help.View().Content, size[0], size[1])
				}
			}
		}
	}
}

func TestSetupReadinessIgnoresAPIKeysAndPreservesSystemDetail(t *testing.T) {
	current := modelAtSize(96, 28)
	current.selection = 7
	current = updateModel(t, current, keyCode(tea.KeyEnter))
	oldRequest := current.setupReadinessRequest
	current = updateModel(t, current, keyCode(tea.KeyEscape))
	current.selection = 5
	current = updateModel(t, current, keyCode(tea.KeyEnter))
	current.apiKeyFlow = apiKeyFlowCreateInput
	current.apiKeyInputName = "test-key"
	current.apiKeySelection = 2
	current.contextOffset = 3
	before := current.setupReadiness
	for _, request := range []uint64{oldRequest, oldRequest + 999} {
		current = updateModel(t, current, setupReadinessMessage{
			readiness: SetupReadiness{AccountReady: true}, ok: true, request: request,
		})
		if current.screen != screenAPIKeys || current.apiKeyFlow != apiKeyFlowCreateInput ||
			current.apiKeyInputName != "test-key" || current.apiKeySelection != 2 || current.contextOffset != 3 || current.setupReadiness != before {
			t.Fatal("old System readiness changed the independent API input flow")
		}
	}
	current = updateModel(t, current, keyCode(tea.KeyEscape))
	if current.apiKeyFlow != apiKeyFlowList {
		t.Fatal("input Esc did not return to the API list")
	}
	current = updateModel(t, current, keyCode(tea.KeyEscape))
	if current.screen != screenRoot || current.selection != 5 {
		t.Fatal("list Esc did not return to the selected root entry")
	}
	current.selection = 7
	current = updateModel(t, current, keyCode(tea.KeyEnter))
	activeRequest := current.setupReadinessRequest
	current.systemSelection = int(systemDiagnostics)
	current = updateModel(t, current, keyCode(tea.KeyEnter))
	current.contextOffset = 7
	current = updateModel(t, current, setupReadinessMessage{
		readiness: SetupReadiness{AccountReady: true}, ok: true, request: activeRequest,
	})
	if current.screen != screenSystemDetail || current.contextOffset != 7 || current.setupReadiness.state != systemReady {
		t.Fatal("matching readiness reset System detail or failed to update its fact")
	}
	items := current.systemItems()
	if len(items) != 4 || items[3] != systemContinueSetup {
		t.Fatalf("missing readiness did not append Continue Setup: %#v", items)
	}
	current = updateModel(t, current, setupReadinessMessage{ok: true, request: activeRequest + 999})
	if !current.setupReadiness.readiness.AccountReady {
		t.Fatal("stale readiness changed System detail")
	}
}

func TestDiagnosticsAndGatewayStatusRequestIDRejectStaleAndPreserveErrors(t *testing.T) {
	t.Run("diagnostics", func(t *testing.T) {
		report1 := testDiagnosticsReport()
		report2 := testDiagnosticsReport()
		report2.Status = "ok"

		current := modelAtSize(96, 28)
		current.screen = screenSystemList
		current.systemSelection = int(systemDiagnostics)
		current.header.Diagnostics = &diagnosticsReaderStub{report: report1}
		updated, cmd1 := current.Update(keyCode(tea.KeyEnter))
		current = updated.(model)
		req1 := current.diagnosticsRequest
		if req1 == 0 || cmd1 == nil {
			t.Fatalf("open diagnostics did not allocate requestID: req=%d cmdNil=%t", req1, cmd1 == nil)
		}
		staleMsg := cmd1().(diagnosticsMessage)
		if staleMsg.requestID != req1 {
			t.Fatalf("first diagnostics message requestID = %d, want %d", staleMsg.requestID, req1)
		}

		current = updateModel(t, current, keyText("q"))
		current.header.Diagnostics = &diagnosticsReaderStub{report: report2}
		updated, cmd2 := current.Update(keyCode(tea.KeyEnter))
		current = updated.(model)
		req2 := current.diagnosticsRequest
		if req2 <= req1 || cmd2 == nil {
			t.Fatalf("re-open diagnostics did not advance requestID: req1=%d req2=%d", req1, req2)
		}

		current = updateModel(t, current, staleMsg)
		if current.diagnostics.state != systemLoading {
			t.Fatalf("stale diagnostics message altered loading state: %d", current.diagnostics.state)
		}

		freshMsg := cmd2().(diagnosticsMessage)
		current = updateModel(t, current, freshMsg)
		if current.diagnostics.state != systemReady || current.diagnostics.report.Status != "ok" {
			t.Fatalf("matching diagnostics message did not apply: %#v", current.diagnostics)
		}

		const errReq uint64 = 111
		for _, tc := range []struct {
			name    string
			reader  DiagnosticsReader
			timeout time.Duration
		}{
			{name: "nil_reader", reader: nil, timeout: time.Second},
			{name: "zero_timeout", reader: &diagnosticsReaderStub{report: report1}, timeout: 0},
			{name: "reader_error", reader: &diagnosticsReaderStub{err: errors.New("boom")}, timeout: time.Second},
			{name: "invalid_report", reader: &diagnosticsReaderStub{report: DiagnosticsReport{}}, timeout: time.Second},
		} {
			t.Run(tc.name, func(t *testing.T) {
				msg := loadDiagnosticsWithRequest(tc.reader, tc.timeout, errReq)().(diagnosticsMessage)
				if msg.ok || msg.requestID != errReq {
					t.Fatalf("got %#v, want ok=false requestID=%d", msg, errReq)
				}
				m := modelAtSize(96, 28)
				m.screen = screenSystemDetail
				m.systemSelection = int(systemDiagnostics)
				m.diagnostics = diagnosticsFact{state: systemLoading}
				m.diagnosticsRequest = errReq
				m = updateModel(t, m, msg)
				if m.diagnostics.state != systemUnavailable {
					t.Fatalf("error diagnostics reply did not transition to unavailable: %d", m.diagnostics.state)
				}
			})
		}
	})

	t.Run("gateway_status", func(t *testing.T) {
		status1 := GatewayStatus{Status: "starting", Serving: false}
		status2 := GatewayStatus{Status: "ready", Serving: true}

		current := modelAtSize(96, 28)
		current.screen = screenSystemList
		current.systemSelection = int(systemGatewayStatus)
		current.header.Gateway = &gatewayStatusReaderStub{status: status1}
		updated, cmd1 := current.Update(keyCode(tea.KeyEnter))
		current = updated.(model)
		req1 := current.gatewayStatusRequest
		if req1 == 0 || cmd1 == nil {
			t.Fatalf("open gateway status did not allocate requestID: req=%d cmdNil=%t", req1, cmd1 == nil)
		}
		staleMsg := cmd1().(gatewayStatusMessage)
		if staleMsg.requestID != req1 {
			t.Fatalf("first gateway status message requestID = %d, want %d", staleMsg.requestID, req1)
		}

		current = updateModel(t, current, keyText("q"))
		current.header.Gateway = &gatewayStatusReaderStub{status: status2}
		updated, cmd2 := current.Update(keyCode(tea.KeyEnter))
		current = updated.(model)
		req2 := current.gatewayStatusRequest
		if req2 <= req1 || cmd2 == nil {
			t.Fatalf("re-open gateway status did not advance requestID: req1=%d req2=%d", req1, req2)
		}

		current = updateModel(t, current, staleMsg)
		if current.gatewayStatus.state != systemLoading {
			t.Fatalf("stale gateway status message altered loading state: %d", current.gatewayStatus.state)
		}

		freshMsg := cmd2().(gatewayStatusMessage)
		current = updateModel(t, current, freshMsg)
		if current.gatewayStatus.state != systemReady || !current.gatewayStatus.status.Serving {
			t.Fatalf("matching gateway status message did not apply: %#v", current.gatewayStatus)
		}

		const errReq uint64 = 122
		for _, tc := range []struct {
			name    string
			reader  GatewayStatusReader
			timeout time.Duration
		}{
			{name: "nil_reader", reader: nil, timeout: time.Second},
			{name: "zero_timeout", reader: &gatewayStatusReaderStub{status: status1}, timeout: 0},
			{name: "reader_error", reader: &gatewayStatusReaderStub{err: errors.New("boom")}, timeout: time.Second},
			{name: "invalid_status", reader: &gatewayStatusReaderStub{status: GatewayStatus{Status: "invented"}}, timeout: time.Second},
			{name: "timeout", reader: &blockingGatewayStatusReader{}, timeout: time.Millisecond},
		} {
			t.Run(tc.name, func(t *testing.T) {
				msg := loadGatewayStatusWithRequest(tc.reader, tc.timeout, errReq)().(gatewayStatusMessage)
				if msg.ok || msg.requestID != errReq {
					t.Fatalf("got %#v, want ok=false requestID=%d", msg, errReq)
				}
				m := modelAtSize(96, 28)
				m.screen = screenSystemDetail
				m.systemSelection = int(systemGatewayStatus)
				m.gatewayStatus = gatewayStatusFact{state: systemLoading}
				m.gatewayStatusRequest = errReq
				m = updateModel(t, m, msg)
				if m.gatewayStatus.state != systemUnavailable {
					t.Fatalf("error gateway status reply did not transition to unavailable: %d", m.gatewayStatus.state)
				}
			})
		}
	})
}

func TestDiagnosticsBackOneLevelLoadsSetupReadinessAndEscReturnsRoot(t *testing.T) {
	readinessStub := &setupReadinessReaderStub{
		readiness: SetupReadiness{AccountReady: false, PlatformReady: false, ServiceReady: false},
	}

	t.Run("platforms_to_diagnostics_then_q_loads_readiness", func(t *testing.T) {
		m := modelAtSize(96, 28)
		m.header.SetupReadiness = readinessStub
		m.header.Diagnostics = &diagnosticsReaderStub{report: testDiagnosticsReport()}
		m.screen = screenPlatformDetail
		m.platforms = platformsFact{
			state: platformsReady,
			rows:  []PlatformRow{{PlatformID: "hermes", DisplayName: "Hermes", Inspection: PlatformInspectionUnavailable}},
		}
		m.platformSelection = 0
		m.platformActionSelection = 1 // Diagnostics

		next, diagCmd := m.Update(keyCode(tea.KeyEnter))
		m = next.(model)
		if m.screen != screenSystemDetail || m.selectedSystemItem() != systemDiagnostics || diagCmd == nil {
			t.Fatalf("expected Diagnostics from Platforms: screen=%d item=%d cmd=%v", m.screen, m.selectedSystemItem(), diagCmd != nil)
		}
		if m.setupReadiness.state != systemNotLoaded {
			t.Fatalf("expected setupReadiness systemNotLoaded before back, got %d", m.setupReadiness.state)
		}

		next, readinessCmd := m.Update(keyText("q"))
		m = next.(model)
		if m.screen != screenSystemList || m.setupReadiness.state != systemLoading || readinessCmd == nil {
			t.Fatalf("q from Diagnostics did not load setup readiness: screen=%d state=%d cmd=%v", m.screen, m.setupReadiness.state, readinessCmd != nil)
		}
		m = updateModel(t, m, readinessCmd())
		if m.setupReadiness.state != systemReady {
			t.Fatalf("expected setupReadiness ready after command, got %d", m.setupReadiness.state)
		}
	})

	t.Run("service_to_diagnostics_then_q_loads_readiness_and_esc_returns_root", func(t *testing.T) {
		m := modelAtSize(96, 28)
		m.header.SetupReadiness = readinessStub
		m.header.Diagnostics = &diagnosticsReaderStub{report: testDiagnosticsReport()}
		m.screen = screenService
		m.service = serviceFact{state: factUnknown}
		m.serviceActionSelection = 1 // Diagnostics

		next, diagCmd := m.Update(keyCode(tea.KeyEnter))
		m = next.(model)
		if m.screen != screenSystemDetail || m.selectedSystemItem() != systemDiagnostics || diagCmd == nil {
			t.Fatalf("expected Diagnostics from Service: screen=%d item=%d cmd=%v", m.screen, m.selectedSystemItem(), diagCmd != nil)
		}

		escNext, _ := m.Update(keyCode(tea.KeyEsc))
		if escNext.(model).screen != screenRoot {
			t.Fatalf("Esc from Diagnostics went to screen=%d, want screenRoot", escNext.(model).screen)
		}

		qNext, readinessCmd := m.Update(keyText("q"))
		qModel := qNext.(model)
		if qModel.screen != screenSystemList || qModel.setupReadiness.state != systemLoading || readinessCmd == nil {
			t.Fatalf("q from Service->Diagnostics did not trigger setup readiness load: screen=%d state=%d cmd=%v",
				qModel.screen, qModel.setupReadiness.state, readinessCmd != nil)
		}
		qModel = updateModel(t, qModel, readinessCmd())
		if qModel.setupReadiness.state != systemReady {
			t.Fatalf("expected setupReadiness ready, got %d", qModel.setupReadiness.state)
		}
	})
}
