package tui

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
)

func serviceActionTestModel(
	status ServiceStatus,
	selection int,
	executor *headerServiceActionsStub,
) model {
	current := modelAtSize(96, 28)
	current.screen = screenService
	current.service = serviceFact{state: factReady, status: status}
	current.serviceFlow = serviceFlowDetail
	current.serviceActionSelection = selection
	current.header.ServiceActions = executor
	return current.normalized()
}

func TestServiceMutationsShowSecretFreePlanAndSafeDefaultConfirmation(t *testing.T) {
	for _, test := range []struct {
		name      string
		status    ServiceStatus
		selection int
		action    ServiceAction
	}{
		{"install", ServiceStatusNotInstalled, 0, ServiceActionInstall},
		{"start", ServiceStatusInstalledNotRunning, 0, ServiceActionStart},
		{"stop", ServiceStatusRunning, 0, ServiceActionStop},
		{"restart", ServiceStatusRunning, 1, ServiceActionRestart},
		{"uninstall", ServiceStatusInstalledNotRunning, 1, ServiceActionUninstall},
	} {
		t.Run(test.name, func(t *testing.T) {
			executor := &headerServiceActionsStub{}
			current := serviceActionTestModel(
				test.status,
				test.selection,
				executor,
			)

			current = updateModel(t, current, keyCode(tea.KeyEnter))
			if current.serviceFlow != serviceFlowPlan ||
				current.servicePendingAction != test.action {
				t.Fatalf("plan state = %#v", current)
			}
			plan := strings.Join(current.contextPresentation().lines, "\n")
			for _, forbidden := range []string{
				"/Library/LaunchAgents",
				"launchctl",
				"exit code",
				"system-command-output",
				"SENTINEL_SERVICE_SECRET",
			} {
				if strings.Contains(plan, forbidden) {
					t.Fatalf("plan leaked %q: %q", forbidden, plan)
				}
			}
			if test.action == ServiceActionUninstall {
				for _, required := range []string{
					"Only the background service will be removed.",
					"Accounts, API keys and platform settings are kept.",
				} {
					if !strings.Contains(plan, required) {
						t.Fatalf("uninstall plan missing %q: %q", required, plan)
					}
				}
			}

			current = updateModel(t, current, keyCode(tea.KeyEnter))
			presentation := current.contextPresentation()
			if current.serviceFlow != serviceFlowConfirmation ||
				current.serviceConfirmationSelection != 0 ||
				presentation.selectedLine == nil ||
				presentation.lines[*presentation.selectedLine] != "Cancel" {
				t.Fatalf("confirmation was not safe-default: %#v", presentation)
			}

			current = updateModel(t, current, keyCode(tea.KeyEnter))
			if current.serviceFlow != serviceFlowResult ||
				current.servicePendingOutcome != ServiceActionCancelled ||
				len(executor.calls) != 0 ||
				!strings.Contains(
					strings.Join(current.contextPresentation().lines, "\n"),
					"Service change cancelled.",
				) {
				t.Fatalf(
					"default cancel flow=%d outcome=%d calls=%v",
					current.serviceFlow,
					current.servicePendingOutcome,
					executor.calls,
				)
			}
		})
	}
}

func TestServiceConfirmationEscapeCancelsWithoutMutation(t *testing.T) {
	executor := &headerServiceActionsStub{}
	current := serviceActionTestModel(
		ServiceStatusNotInstalled,
		0,
		executor,
	)
	current = updateModel(t, current, keyCode(tea.KeyEnter))
	current = updateModel(t, current, keyCode(tea.KeyEnter))
	current = updateModel(t, current, keyCode(tea.KeyEscape))
	if current.screen != screenRoot || len(executor.calls) != 0 {
		t.Fatalf("Esc cancel screen=%d calls=%v", current.screen, executor.calls)
	}
}

func TestServiceActionResultRefreshesSharedScreenAndHeaderStatus(t *testing.T) {
	for _, test := range []struct {
		name        string
		outcome     ServiceActionOutcome
		wantMessage string
	}{
		{
			name:        "success",
			outcome:     ServiceActionStopped,
			wantMessage: "Service stop completed.",
		},
		{
			name:        "safe failure",
			outcome:     ServiceActionCommandFailed,
			wantMessage: "Service change could not be completed.",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			reader := &headerServiceStub{status: ServiceStatusRunning}
			executor := &headerServiceActionsStub{outcome: test.outcome}
			executor.block = func(context.Context) {
				reader.status = ServiceStatusInstalledNotLoaded
			}
			current := serviceActionTestModel(
				ServiceStatusRunning,
				0,
				executor,
			)
			current.header.Service = reader
			current = updateModel(t, current, keyCode(tea.KeyEnter))
			current = updateModel(t, current, keyCode(tea.KeyEnter))
			current = updateModel(t, current, keyCode(tea.KeyDown))

			updated, actionCommand := current.Update(keyCode(tea.KeyEnter))
			current = updated.(model)
			if actionCommand == nil ||
				current.serviceFlow != serviceFlowApplying ||
				!strings.Contains(
					strings.Join(current.contextPresentation().lines, "\n"),
					"Applying Stop…",
				) {
				t.Fatalf("applying state = %#v", current.contextPresentation())
			}
			actionMessage := actionCommand().(serviceActionMessage)
			updated, refreshCommand := current.Update(actionMessage)
			current = updated.(model)
			if refreshCommand == nil ||
				current.service.state != factLoading ||
				!current.serviceRefreshPending ||
				!reflect.DeepEqual(executor.calls, []ServiceAction{ServiceActionStop}) {
				t.Fatalf(
					"refresh state=%#v pending=%t calls=%v",
					current.service,
					current.serviceRefreshPending,
					executor.calls,
				)
			}
			current = updateModel(
				t,
				current,
				refreshCommand().(serviceFactMessage),
			)
			rendered := stripRenderStyles(current.View().Content)
			if current.serviceFlow != serviceFlowResult ||
				current.service.state != factReady ||
				current.service.status != ServiceStatusInstalledNotLoaded ||
				reader.calls != 1 ||
				!strings.Contains(rendered, test.wantMessage) ||
				!strings.Contains(rendered, "Current status: Installed · Not loaded") ||
				!strings.Contains(rendered, "● Installed · Not loaded") {
				t.Fatalf(
					"refreshed flow=%d fact=%#v reads=%d view=%q",
					current.serviceFlow,
					current.service,
					reader.calls,
					rendered,
				)
			}
		})
	}
}

func TestServiceRetryAndDiagnosticsAreReadOnly(t *testing.T) {
	reader := &headerServiceStub{status: ServiceStatusRunning}
	executor := &headerServiceActionsStub{}
	diagnostics := &headerDiagnosticsStub{}
	current := modelAtSize(96, 28)
	current.screen = screenService
	current.service = serviceFact{state: factUnknown}
	current.header.Service = reader
	current.header.ServiceActions = executor
	current.header.Diagnostics = diagnostics
	current = current.normalized()

	updated, retryCommand := current.Update(keyCode(tea.KeyEnter))
	current = updated.(model)
	if retryCommand == nil || current.service.state != factLoading ||
		len(executor.calls) != 0 {
		t.Fatalf("Retry state=%#v calls=%v", current.service, executor.calls)
	}
	current = updateModel(t, current, retryCommand().(serviceFactMessage))
	if current.service.status != ServiceStatusRunning || reader.calls != 1 {
		t.Fatalf("Retry fact=%#v reads=%d", current.service, reader.calls)
	}

	current.service = serviceFact{state: factUnknown}
	current.serviceActionSelection = 1
	current = current.normalized()
	updated, diagnosticsCommand := current.Update(keyCode(tea.KeyEnter))
	current = updated.(model)
	if diagnosticsCommand == nil ||
		current.screen != screenSystemDetail ||
		current.selectedSystemItem() != systemDiagnostics ||
		len(executor.calls) != 0 {
		t.Fatalf(
			"Diagnostics screen=%d selected=%d calls=%v",
			current.screen,
			current.selectedSystemItem(),
			executor.calls,
		)
	}
	current = updateModel(
		t,
		current,
		diagnosticsCommand().(diagnosticsMessage),
	)
	if diagnostics.calls != 1 || len(executor.calls) != 0 {
		t.Fatalf(
			"Diagnostics reads=%d mutations=%v",
			diagnostics.calls,
			executor.calls,
		)
	}
}

func TestServiceActionCommandIsBoundedAndApplyingPreservesInterrupt(t *testing.T) {
	completed := make(chan struct{})
	executor := &headerServiceActionsStub{
		block: func(ctx context.Context) {
			<-ctx.Done()
			close(completed)
		},
	}
	started := time.Now()
	message := executeServiceAction(
		executor,
		ServiceActionStart,
		time.Millisecond,
	)().(serviceActionMessage)
	if message.outcome != ServiceActionInstalled ||
		time.Since(started) > time.Second {
		t.Fatalf("bounded action message=%#v elapsed=%s", message, time.Since(started))
	}
	select {
	case <-completed:
	default:
		t.Fatal("bounded action returned before its owned work completed")
	}

	current := serviceActionTestModel(
		ServiceStatusInstalledNotRunning,
		0,
		executor,
	)
	current.serviceFlow = serviceFlowApplying
	current.servicePendingAction = ServiceActionStart
	if !strings.Contains(
		strings.Join(current.contextPresentation().lines, "\n"),
		"Applying Start…",
	) {
		t.Fatal("long-running action has no progress presentation")
	}
	_, command := current.Update(keyText("ctrl+c"))
	if command == nil {
		t.Fatal("ctrl+c returned no quit command while applying")
	}
	if _, ok := command().(tea.QuitMsg); !ok {
		t.Fatalf("ctrl+c command = %T", command())
	}

	startedAction := make(chan struct{})
	finishedAction := make(chan struct{})
	cancelledExecutor := &headerServiceActionsStub{
		block: func(ctx context.Context) {
			close(startedAction)
			<-ctx.Done()
			close(finishedAction)
		},
	}
	actionCommand, cancel, done := startServiceAction(
		cancelledExecutor,
		ServiceActionStart,
		time.Second,
	)
	commandReturned := make(chan struct{})
	go func() {
		_ = actionCommand()
		close(commandReturned)
	}()
	select {
	case <-startedAction:
	case <-time.After(time.Second):
		t.Fatal("service action did not start")
	}
	current.header.ServiceActions = cancelledExecutor
	current.serviceActionCancel = cancel
	current.serviceActionDone = done
	_, quitCommand := current.Update(keyText("ctrl+c"))
	if quitCommand == nil {
		t.Fatal("ctrl+c returned no quit command for owned action")
	}
	for name, channel := range map[string]<-chan struct{}{
		"executor": finishedAction,
		"command":  commandReturned,
	} {
		select {
		case <-channel:
		case <-time.After(time.Second):
			t.Fatalf("%s remained after ctrl+c cancellation", name)
		}
	}
	if _, ok := quitCommand().(tea.QuitMsg); !ok {
		t.Fatalf("joined ctrl+c command = %T", quitCommand())
	}

	timedOut := false
	neverFinishes := make(chan struct{})
	joinStarted := time.Now()
	if _, ok := quitAfterAction(
		neverFinishes,
		time.Millisecond,
		func() { timedOut = true },
	)().(tea.QuitMsg); !ok || !timedOut {
		t.Fatalf("bounded join did not preserve the quit path or timeout callback: timedOut=%t", timedOut)
	}
	if time.Since(joinStarted) > time.Second {
		t.Fatalf("non-compliant action blocked quit for %s", time.Since(joinStarted))
	}
}

func TestServiceSafeResultClassesDoNotLeakInternalDetails(t *testing.T) {
	seen := make(map[string]ServiceActionOutcome)
	for _, outcome := range []ServiceActionOutcome{
		ServiceActionInvalid,
		ServiceActionUnsupported,
		ServiceActionUnavailable,
		ServiceActionConflict,
		ServiceActionCommandFailed,
		ServiceActionUncertain,
	} {
		rendered := strings.Join(
			serviceResultPresentation(
				outcome,
				serviceFact{state: factUnknown},
			).lines,
			"\n",
		)
		if rendered == "" ||
			strings.Contains(rendered, "SENTINEL") ||
			strings.Contains(rendered, "/private/") ||
			strings.Contains(rendered, "exit code") ||
			strings.Contains(rendered, "system-command-output") {
			t.Fatalf("unsafe result %d: %q", outcome, rendered)
		}
		if previous, present := seen[rendered]; present {
			t.Fatalf(
				"safe results %d and %d were not distinct: %q",
				previous,
				outcome,
				rendered,
			)
		}
		seen[rendered] = outcome
	}
}

func TestServiceActionFlowSizeMatrixRemainsBounded(t *testing.T) {
	for _, size := range [][2]int{
		{120, 36}, {96, 28}, {72, 20}, {54, 14}, {40, 12},
	} {
		for _, profile := range []byte{0, 2, 1} {
			for _, flow := range []serviceFlowState{
				serviceFlowDetail,
				serviceFlowPlan,
				serviceFlowConfirmation,
				serviceFlowApplying,
				serviceFlowResult,
			} {
				current := modelAtSize(size[0], size[1])
				current = updateModel(
					t,
					current,
					colorProfileMessage(t, profile),
				)
				current.screen = screenService
				current.service = serviceFact{
					state:  factReady,
					status: ServiceStatusRunning,
				}
				current.serviceFlow = flow
				current.servicePendingAction = ServiceActionUninstall
				current.servicePendingOutcome = ServiceActionUninstalled
				current.contextOffset = 8
				current = current.normalized()
				if flow == serviceFlowApplying {
					assertRenderBounds(
						t,
						current.View().Content,
						size[0],
						size[1],
					)
				} else {
					assertShellFrame(
						t,
						current.View().Content,
						size[0],
						size[1],
					)
				}
				if current.layout.Mode != layoutTooSmall &&
					flow != serviceFlowApplying {
					help := updateModel(t, current, keyText("?"))
					help.contextOffset = 3
					help = help.normalized()
					assertShellFrame(
						t,
						help.View().Content,
						size[0],
						size[1],
					)
				}
			}
		}
	}
}

func TestServiceActionBusyIsTypedAndActionable(t *testing.T) {
	if !validExecutedServiceActionOutcome(ServiceActionBusy) || serviceActionOutcomeText(ServiceActionBusy) != "Service is busy. Wait for the other operation to finish, then retry. (busy)" {
		t.Fatal("busy service outcome lost")
	}
}

func TestServiceFlowKeyHintsContract(t *testing.T) {
	wantPlan := []keyHint{
		{key: "Enter", action: "Continue", helpAction: "Continue to confirmation"},
		{key: "Esc", action: "Cancel", helpAction: "Cancel and return to the main menu"},
		{key: "q", action: "Back", helpAction: "Cancel and return to the main menu", footerMustShow: true},
	}
	wantConfirm := []keyHint{
		{key: "↑/↓", action: "Choose", helpKeys: []string{"↑", "↓"}, helpAction: "Choose cancel or confirm"},
		{key: "Enter", action: "Select", helpAction: "Select the highlighted choice"},
		{key: "Esc", action: "Cancel", helpAction: "Cancel and return to the main menu"},
		{key: "q", action: "Back", helpAction: "Cancel and return to the main menu", footerMustShow: true},
	}
	wantResult := []keyHint{
		{key: "Enter", action: "Back", helpAction: "Return to service status"},
		{key: "Esc", action: "Back", helpAction: "Return to the main menu"},
		{key: "q", action: "Back", helpAction: "Return to the main menu", footerMustShow: true},
	}
	wantDefault := []keyHint{{
		key: "ctrl+c", action: "Interrupt", helpAction: "Interrupt", footerMustShow: true,
	}}

	for _, tc := range []struct {
		name string
		flow serviceFlowState
		want []keyHint
	}{
		{"plan", serviceFlowPlan, wantPlan},
		{"confirmation", serviceFlowConfirmation, wantConfirm},
		{"result", serviceFlowResult, wantResult},
		{"default_detail", serviceFlowDetail, wantDefault},
		{"default_applying", serviceFlowApplying, wantDefault},
		{"default_unknown", serviceFlowState(99), wantDefault},
	} {
		t.Run(tc.name+"/help=false", func(t *testing.T) {
			m := modelAtSize(96, 28)
			m.screen = screenService
			m.serviceFlow = tc.flow
			got := m.serviceFlowKeyHints()
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("flow=%d hints = %#v, want %#v", tc.flow, got, tc.want)
			}
		})
		t.Run(tc.name+"/help=true", func(t *testing.T) {
			m := modelAtSize(96, 28)
			m.screen = screenService
			m.serviceFlow = tc.flow
			m.helpVisible = true
			if got := m.serviceFlowKeyHints(); got != nil {
				t.Fatalf("flow=%d help=true hints = %#v, want nil", tc.flow, got)
			}
		})
	}
}

func executeServiceAction(
	executor ServiceActionExecutor,
	action ServiceAction,
	timeout time.Duration,
) tea.Cmd {
	command, _, _ := startServiceAction(executor, action, timeout)
	return command
}

func TestServicePendingActionPresentationSurvivesBackgroundServiceChange(t *testing.T) {
	facts := []struct {
		name string
		fact serviceFact
	}{
		{"loading", serviceFact{state: factLoading}},
		{"unknown", serviceFact{state: factUnknown}},
		{"changed_status", serviceFact{state: factReady, status: ServiceStatusNotInstalled}},
	}
	for _, tc := range facts {
		t.Run(tc.name, func(t *testing.T) {
			m := modelAtSize(96, 28)
			m.screen = screenService
			m.service = tc.fact
			m.servicePendingAction = ServiceActionUninstall

			m.serviceFlow = serviceFlowPlan
			planText := strings.Join(m.serviceContextPresentation().lines, "\n")
			if !strings.Contains(planText, "Uninstall the background service.") ||
				!strings.Contains(planText, "Only the background service will be removed.") {
				t.Fatalf("plan presentation corrupted during %s: %q", tc.name, planText)
			}

			m.serviceFlow = serviceFlowConfirmation
			confirmText := strings.Join(m.serviceContextPresentation().lines, "\n")
			if !strings.Contains(confirmText, "Confirm: Uninstall the background service.") {
				t.Fatalf("confirmation presentation corrupted during %s: %q", tc.name, confirmText)
			}

			m.serviceFlow = serviceFlowApplying
			applyingText := strings.Join(m.serviceContextPresentation().lines, "\n")
			if applyingText != "Applying Uninstall…" {
				t.Fatalf("applying presentation during %s = %q, want %q", tc.name, applyingText, "Applying Uninstall…")
			}
		})
	}
}

func TestServiceConfirmationClampsAndScrollsSelection(t *testing.T) {
	for _, upKey := range []tea.KeyPressMsg{keyCode(tea.KeyUp), keyText("w")} {
		m := modelAtSize(96, 28)
		m.screen = screenService
		m.service = serviceFact{state: factReady, status: ServiceStatusRunning}
		m.serviceFlow = serviceFlowConfirmation
		m.servicePendingAction = ServiceActionUninstall
		m.serviceConfirmationSelection = 0
		m = updateModel(t, m, upKey)
		if m.serviceConfirmationSelection != 0 {
			t.Fatalf("service confirm %q wrapped 0->%d, want 0", upKey.String(), m.serviceConfirmationSelection)
		}
		m.serviceConfirmationSelection = 1
		m = updateModel(t, m, upKey)
		if m.serviceConfirmationSelection != 0 {
			t.Fatalf("service confirm %q 1->%d, want 0", upKey.String(), m.serviceConfirmationSelection)
		}
	}
	for _, downKey := range []tea.KeyPressMsg{keyCode(tea.KeyDown), keyText("s")} {
		m := modelAtSize(96, 28)
		m.screen = screenService
		m.service = serviceFact{state: factReady, status: ServiceStatusRunning}
		m.serviceFlow = serviceFlowConfirmation
		m.servicePendingAction = ServiceActionUninstall
		m.serviceConfirmationSelection = 0
		m = updateModel(t, m, downKey)
		if m.serviceConfirmationSelection != 1 {
			t.Fatalf("service confirm %q 0->%d, want 1", downKey.String(), m.serviceConfirmationSelection)
		}
		m = updateModel(t, m, downKey)
		if m.serviceConfirmationSelection != 1 {
			t.Fatalf("service confirm %q wrapped 1->%d, want 1", downKey.String(), m.serviceConfirmationSelection)
		}
	}

	// Short viewport keeps the selected confirmation choice visible on Down and Up.
	short := modelAtSize(54, 14)
	short.notice = updateNoticeFact{state: factReady, version: "v9.9.9"}
	short.recalculateLayout(54, 14)
	short.screen = screenService
	short.service = serviceFact{state: factReady, status: ServiceStatusRunning}
	short.serviceFlow = serviceFlowConfirmation
	short.servicePendingAction = ServiceActionUninstall
	short.serviceConfirmationSelection = 0
	short.contextOffset = 0
	short = updateModel(t, short, keyCode(tea.KeyDown))
	sel := short.contextPresentation().selectedLine
	if sel == nil || *sel < short.contextOffset || *sel >= short.contextOffset+short.contextHeight() {
		t.Fatalf("54x14 down visibility: offset=%d height=%d selectedLine=%v", short.contextOffset, short.contextHeight(), sel)
	}
	// Verify updateBinaryChoiceKey actively scrolls contextOffset when viewport is shorter than confirmation lines.
	short.layout.BodyHeight = 2
	short.serviceConfirmationSelection = 0
	short.contextOffset = 0
	if !(&short).updateBinaryChoiceKey(keyCode(tea.KeyDown).Key(), &short.serviceConfirmationSelection) {
		t.Fatal("expected Down to be handled")
	}
	sel = short.contextPresentation().selectedLine
	if sel == nil || short.contextOffset != *sel || short.contextOffset == 0 {
		t.Fatalf("constrained viewport down scroll: offset=%d selectedLine=%v", short.contextOffset, sel)
	}
	if !(&short).updateBinaryChoiceKey(keyCode(tea.KeyUp).Key(), &short.serviceConfirmationSelection) {
		t.Fatal("expected Up to be handled")
	}
	sel = short.contextPresentation().selectedLine
	if sel == nil || short.contextOffset != *sel {
		t.Fatalf("constrained viewport up scroll: offset=%d selectedLine=%v", short.contextOffset, sel)
	}
}

func TestDetailKeyHintsClampOutOfBoundsSelectionsWithoutPanic(t *testing.T) {
	for _, fact := range []serviceFact{
		{state: factReady, status: ServiceStatusRunning},
		{state: factReady, status: ServiceStatusNotInstalled},
		{state: factReady, status: ServiceStatusInstalledNotRunning},
		{state: factUnknown},
	} {
		for _, sel := range []int{-5, -1, 10, 99} {
			current := modelAtSize(96, 28)
			current.screen = screenService
			current.service = fact
			current.serviceActionSelection = sel
			hints := current.serviceDetailKeyHints(nil)
			if len(hints) == 0 || hints[0].key != "Enter" {
				t.Fatalf("serviceDetailKeyHints(status=%d sel=%d) = %#v", fact.status, sel, hints)
			}
		}
	}

	for _, row := range []PlatformRow{
		testValidPlatformRow(PlatformPresenceAbsent, PlatformEndpointAbsent),
		testValidPlatformRow(PlatformPresencePresent, PlatformEndpointVisible),
	} {
		for _, sel := range []int{-5, -1, 10, 99} {
			current := modelAtSize(96, 28)
			current.screen = screenPlatformDetail
			current.platforms = platformsFact{state: platformsReady, rows: []PlatformRow{row}}
			current.platformSelection = 0
			current.platformActionSelection = sel
			hints := current.platformDetailKeyHints(nil)
			if len(hints) == 0 || hints[0].key != "Enter" {
				t.Fatalf("platformDetailKeyHints(presence=%d sel=%d) = %#v", row.Presence, sel, hints)
			}
		}
	}
}

func TestServiceFactRequestDropsStaleResponsesAndAcceptsSyntheticZero(t *testing.T) {
	t.Run("nil_reader_and_nonpositive_timeout_preserve_request_id", func(t *testing.T) {
		nilMsg := loadServiceFactWithRequest(nil, 1, headerFactTimeout)().(serviceFactMessage)
		if nilMsg.request != 1 || nilMsg.ok {
			t.Fatalf("nil reader message = %#v, want request=1 ok=false", nilMsg)
		}
		timeoutMsg := loadServiceFactWithRequest(&headerServiceStub{status: ServiceStatusRunning}, 7, 0)().(serviceFactMessage)
		if timeoutMsg.request != 7 || timeoutMsg.ok {
			t.Fatalf("zero timeout message = %#v, want request=7 ok=false", timeoutMsg)
		}
	})

	t.Run("stale_init_response_cannot_overwrite_post_mutation_refresh", func(t *testing.T) {
		reader := &headerServiceStub{status: ServiceStatusRunning}
		executor := &headerServiceActionsStub{outcome: ServiceActionStopped}
		deps := testHeaderDependencies()
		deps.Service = reader
		deps.ServiceActions = executor

		initial := newModel(deps)
		if initial.serviceFactRequest != 1 {
			t.Fatalf("initial serviceFactRequest = %d, want 1", initial.serviceFactRequest)
		}
		captureInitServiceFact := func(m model) serviceFactMessage {
			t.Helper()
			initCmd := m.Init()
			if initCmd == nil {
				t.Fatal("Init() returned nil command")
			}
			batch, ok := initCmd().(tea.BatchMsg)
			if !ok {
				t.Fatalf("Init() message type = %T, want tea.BatchMsg", initCmd())
			}
			for _, cmd := range batch {
				if cmd == nil {
					continue
				}
				if msg, ok := cmd().(serviceFactMessage); ok {
					return msg
				}
			}
			t.Fatal("Init() batch did not emit serviceFactMessage")
			return serviceFactMessage{}
		}
		// Capture Init's real request=1 response before the mutation occurs.
		staleInitMsg := captureInitServiceFact(initial)
		nilDeps := testHeaderDependencies()
		nilDeps.Service = nil
		staleNilMsg := captureInitServiceFact(newModel(nilDeps))
		if staleInitMsg.request != 1 || !staleInitMsg.ok || staleInitMsg.status != ServiceStatusRunning ||
			staleNilMsg.request != 1 || staleNilMsg.ok {
			t.Fatalf("Init() serviceFactMessages unexpected: %#v / %#v", staleInitMsg, staleNilMsg)
		}

		current := updateModel(t, initial, tea.WindowSizeMsg{Width: 96, Height: 28})
		current = selectMenuLabel(t, current, "Service")
		opened, openCmd := current.Update(keyCode(tea.KeyEnter))
		current = opened.(model)
		if openCmd == nil || current.serviceFactRequest != 2 {
			t.Fatalf("open Service did not bump serviceFactRequest: %d", current.serviceFactRequest)
		}
		openMsg := openCmd().(serviceFactMessage)
		if openMsg.request != 2 {
			t.Fatalf("open Service message request = %d, want 2", openMsg.request)
		}
		current = updateModel(t, current, openMsg)

		// Apply Stop action -> post-mutation refresh bumps request to 3.
		current = updateModel(t, current, keyCode(tea.KeyEnter))
		current = updateModel(t, current, keyCode(tea.KeyEnter))
		current = updateModel(t, current, keyCode(tea.KeyDown))
		reader.status = ServiceStatusInstalledNotRunning
		applying, actionCmd := current.Update(keyCode(tea.KeyEnter))
		current = applying.(model)
		refreshed, refreshCmd := current.Update(actionCmd().(serviceActionMessage))
		current = refreshed.(model)
		if refreshCmd == nil || current.serviceFactRequest != 3 || !current.serviceRefreshPending {
			t.Fatalf("post-mutation refresh state: req=%d pending=%v", current.serviceFactRequest, current.serviceRefreshPending)
		}

		// Delayed Init (request=1) and nil-reader (request=1) must be dropped without finishing refresh.
		for _, stale := range []serviceFactMessage{staleInitMsg, staleNilMsg, openMsg} {
			afterStale := updateModel(t, current, stale)
			if afterStale.service.state != factLoading ||
				afterStale.serviceFlow != serviceFlowApplying ||
				!afterStale.serviceRefreshPending {
				t.Fatalf("stale serviceFactMessage %#v overwrote active refresh: flow=%d state=%d pending=%v",
					stale, afterStale.serviceFlow, afterStale.service.state, afterStale.serviceRefreshPending)
			}
		}

		// Matching refresh (request=3) completes cleanly.
		refreshMsg := refreshCmd().(serviceFactMessage)
		if refreshMsg.request != 3 {
			t.Fatalf("refresh message request = %d, want 3", refreshMsg.request)
		}
		current = updateModel(t, current, refreshMsg)
		if current.serviceFlow != serviceFlowResult || current.serviceRefreshPending ||
			current.service.state != factReady || current.service.status != ServiceStatusInstalledNotRunning {
			t.Fatalf("matching refresh did not apply: flow=%d fact=%#v pending=%v",
				current.serviceFlow, current.service, current.serviceRefreshPending)
		}

		// Synthetic request==0 message remains compatible.
		current = updateModel(t, current, serviceFactMessage{status: ServiceStatusNotInstalled, ok: true})
		if current.service.state != factReady || current.service.status != ServiceStatusNotInstalled {
			t.Fatalf("synthetic zero-request message was not applied: %#v", current.service)
		}
	})

	t.Run("retry_and_continue_setup_bump_service_fact_request", func(t *testing.T) {
		current := modelAtSize(96, 28)
		current.screen = screenService
		current.service = serviceFact{state: factUnknown}
		beforeReq := current.serviceFactRequest
		next, retryCmd := current.Update(keyCode(tea.KeyEnter))
		retried := next.(model)
		if retryCmd == nil || retried.serviceFactRequest != beforeReq+1 {
			t.Fatalf("ServiceActionRetry did not increment serviceFactRequest: %d -> %d", beforeReq, retried.serviceFactRequest)
		}
		if msg := retryCmd().(serviceFactMessage); msg.request != retried.serviceFactRequest {
			t.Fatalf("retry msg request = %d, want %d", msg.request, retried.serviceFactRequest)
		}

		cont := modelAtSize(96, 28)
		cont.screen = screenSystemDetail
		cont.systemSelection = int(systemContinueSetup)
		cont.setupReadiness = setupReadinessFact{
			state:     systemReady,
			readiness: SetupReadiness{AccountReady: true, PlatformReady: true, ServiceReady: false},
		}
		cont.continueSetupSelection = int(setupStepService)
		beforeCont := cont.serviceFactRequest
		nextCont, contCmd := cont.Update(keyCode(tea.KeyEnter))
		afterCont := nextCont.(model)
		if contCmd == nil || afterCont.screen != screenService || afterCont.serviceFactRequest != beforeCont+1 {
			t.Fatalf("continue setup service did not increment serviceFactRequest: %d -> %d", beforeCont, afterCont.serviceFactRequest)
		}
		if msg := contCmd().(serviceFactMessage); msg.request != afterCont.serviceFactRequest {
			t.Fatalf("continue setup service msg request = %d, want %d", msg.request, afterCont.serviceFactRequest)
		}
	})
}
