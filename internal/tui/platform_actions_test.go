package tui

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
)

const (
	platformGatewayKeySentinel = "SENTINEL_PLATFORM_GATEWAY_KEY"
	platformConfigPathSentinel = "/private/sentinel/.hermes/config.yaml"
	platformRawConfigSentinel  = "raw-config: sentinel"
	platformErrorSentinel      = "internal-platform-error-sentinel"
)

type platformActionInspectionStub struct {
	row    PlatformRow
	secret string
}

func (inspection *platformActionInspectionStub) PlatformInspectionRow() PlatformRow {
	if inspection == nil {
		return PlatformRow{}
	}
	return inspection.row
}

type platformActionPlanStub struct {
	summary    PlatformPlanSummary
	generation int
	secret     string
}

func (plan *platformActionPlanStub) PlatformPlanSummary() PlatformPlanSummary {
	if plan == nil {
		return PlatformPlanSummary{}
	}
	return plan.summary
}

type platformActionExecutorStub struct {
	inspectRows     []PlatformRow
	inspectOutcomes []PlatformActionOutcome
	planOutcomes    []PlatformActionOutcome
	applyOutcomes   []PlatformActionOutcome
	planOverride    PlatformActionPlan
	planNil         bool
	events          []string
	actions         []PlatformAction
	appliedPlans    []int
	inspectCalls    int
	planCalls       int
	applyCalls      int
	mutationCalls   int
	blockInspect    func(context.Context)
	blockPlan       func(context.Context)
	blockApply      func(context.Context)
}

func (executor *platformActionExecutorStub) InspectPlatformAction(
	ctx context.Context,
	_ string,
) (PlatformActionInspection, PlatformActionOutcome) {
	executor.inspectCalls++
	executor.events = append(executor.events, "inspect")
	if executor.blockInspect != nil {
		executor.blockInspect(ctx)
	}
	outcome := indexedPlatformOutcome(
		executor.inspectOutcomes,
		executor.inspectCalls-1,
		PlatformActionReady,
	)
	if outcome != PlatformActionReady {
		return nil, outcome
	}
	row := testPlatformRow(
		PlatformInspectionReady,
		PlatformPresenceAbsent,
		PlatformEndpointAbsent,
	)
	if len(executor.inspectRows) > 0 {
		index := min(executor.inspectCalls-1, len(executor.inspectRows)-1)
		row = executor.inspectRows[index]
	}
	return &platformActionInspectionStub{
		row: row,
		secret: strings.Join([]string{
			platformGatewayKeySentinel,
			platformConfigPathSentinel,
			platformRawConfigSentinel,
		}, " "),
	}, PlatformActionReady
}

func (executor *platformActionExecutorStub) PlanPlatformAction(
	ctx context.Context,
	inspection PlatformActionInspection,
	action PlatformAction,
) (PlatformActionPlan, PlatformActionOutcome) {
	executor.planCalls++
	executor.events = append(
		executor.events,
		"plan:"+platformActionItemFor(action).label,
	)
	executor.actions = append(executor.actions, action)
	if executor.blockPlan != nil {
		executor.blockPlan(ctx)
	}
	outcome := indexedPlatformOutcome(
		executor.planOutcomes,
		executor.planCalls-1,
		PlatformActionReady,
	)
	if outcome != PlatformActionReady {
		return nil, outcome
	}
	if executor.planNil {
		return nil, PlatformActionReady
	}
	if executor.planOverride != nil {
		return executor.planOverride, PlatformActionReady
	}
	summary := PlatformPlanSummary{
		Disposition: PlatformPlanChangeRequired,
		Endpoint:    PlatformEndpointEnsure,
		Credential:  PlatformCredentialEnsure,
	}
	if action == PlatformActionRemove {
		summary.Endpoint = PlatformEndpointRemove
		summary.Credential = PlatformCredentialRemove
	}
	return &platformActionPlanStub{
		summary:    summary,
		generation: executor.planCalls,
		secret: strings.Join([]string{
			platformGatewayKeySentinel,
			platformConfigPathSentinel,
			platformRawConfigSentinel,
		}, " "),
	}, PlatformActionReady
}

func (executor *platformActionExecutorStub) ApplyPlatformAction(
	ctx context.Context,
	plan PlatformActionPlan,
) PlatformActionOutcome {
	executor.applyCalls++
	owned, ok := plan.(*platformActionPlanStub)
	if !ok || owned == nil {
		return PlatformActionUnavailable
	}
	executor.events = append(executor.events, "apply")
	executor.appliedPlans = append(executor.appliedPlans, owned.generation)
	if executor.blockApply != nil {
		executor.blockApply(ctx)
	}
	outcome := indexedPlatformOutcome(
		executor.applyOutcomes,
		executor.applyCalls-1,
		PlatformActionChanged,
	)
	if outcome == PlatformActionChanged || outcome == PlatformActionNoOp {
		executor.mutationCalls++
	}
	return outcome
}

func indexedPlatformOutcome(
	outcomes []PlatformActionOutcome,
	index int,
	fallback PlatformActionOutcome,
) PlatformActionOutcome {
	if index >= 0 && index < len(outcomes) {
		return outcomes[index]
	}
	return fallback
}

func platformActionTestModel(
	row PlatformRow,
	selection int,
	executor *platformActionExecutorStub,
) model {
	current := modelAtSize(96, 28)
	current.screen = screenPlatformDetail
	current.platforms = platformsFact{
		state: platformsReady,
		rows:  []PlatformRow{row},
	}
	current.platformFlow = platformFlowDetail
	current.platformActionSelection = selection
	current.header.PlatformActions = executor
	return current.normalized()
}

func advancePlatformActionToPlan(
	t *testing.T,
	current model,
) model {
	t.Helper()
	updated, inspectCommand := current.Update(keyCode(tea.KeyEnter))
	current = updated.(model)
	if inspectCommand == nil || current.platformFlow != platformFlowInspecting {
		t.Fatalf("inspect did not start: flow=%d", current.platformFlow)
	}
	updated, planCommand := current.Update(inspectCommand())
	current = updated.(model)
	if planCommand == nil || current.platformFlow != platformFlowPlanning {
		t.Fatalf("plan did not start: flow=%d", current.platformFlow)
	}
	current = updateModel(t, current, planCommand())
	if current.platformFlow != platformFlowPlan ||
		nilInterface(current.platformPlan) {
		t.Fatalf("plan did not become reviewable: flow=%d", current.platformFlow)
	}
	return current
}

func confirmAndApplyPlatformAction(
	t *testing.T,
	current model,
) model {
	t.Helper()
	current = updateModel(t, current, keyCode(tea.KeyEnter))
	current = updateModel(t, current, keyCode(tea.KeyDown))
	updated, applyCommand := current.Update(keyCode(tea.KeyEnter))
	current = updated.(model)
	if applyCommand == nil || current.platformFlow != platformFlowApplying {
		t.Fatalf("apply did not start: flow=%d", current.platformFlow)
	}
	updated, inspectCommand := current.Update(applyCommand())
	current = updated.(model)
	if inspectCommand == nil ||
		current.platformFlow != platformFlowReinspecting ||
		!nilInterface(current.platformPlan) {
		t.Fatalf(
			"apply did not clear plan and start final inspect: flow=%d plan=%T",
			current.platformFlow,
			current.platformPlan,
		)
	}
	current = updateModel(t, current, inspectCommand())
	if current.platformFlow != platformFlowResult {
		t.Fatalf("final inspect did not reach result: flow=%d", current.platformFlow)
	}
	return current
}

func TestPlatformMutationsUseExactSequenceAndSecretFreeSafeDefault(t *testing.T) {
	for _, test := range []struct {
		name      string
		row       PlatformRow
		selection int
		action    PlatformAction
	}{
		{
			name: "setup",
			row: testPlatformRow(
				PlatformInspectionReady,
				PlatformPresenceAbsent,
				PlatformEndpointAbsent,
			),
			action: PlatformActionSetup,
		},
		{
			name: "repair",
			row: testPlatformRow(
				PlatformInspectionReady,
				PlatformPresencePresent,
				PlatformEndpointMisconfigured,
			),
			action: PlatformActionRepair,
		},
		{
			name: "remove",
			row: testPlatformRow(
				PlatformInspectionReady,
				PlatformPresencePresent,
				PlatformEndpointVisible,
			),
			action:    PlatformActionRemove,
			selection: 0,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			executor := &platformActionExecutorStub{
				inspectRows: []PlatformRow{test.row, test.row},
			}
			current := platformActionTestModel(
				test.row,
				test.selection,
				executor,
			)
			current = advancePlatformActionToPlan(t, current)
			plan := strings.Join(current.contextPresentation().lines, "\n")
			for _, forbidden := range []string{
				platformGatewayKeySentinel,
				platformConfigPathSentinel,
				platformRawConfigSentinel,
				platformErrorSentinel,
			} {
				if strings.Contains(plan, forbidden) {
					t.Fatalf("plan leaked %q: %q", forbidden, plan)
				}
			}
			current = updateModel(t, current, keyCode(tea.KeyEnter))
			presentation := current.contextPresentation()
			if current.platformFlow != platformFlowConfirmation ||
				current.platformConfirmationSelection != 0 ||
				presentation.selectedLine == nil ||
				presentation.lines[*presentation.selectedLine] != "Cancel" {
				t.Fatalf("confirmation was not safe-default: %#v", presentation)
			}
			current = updateModel(t, current, keyCode(tea.KeyEnter))
			if current.platformFlow != platformFlowResult ||
				current.platformPendingOutcome != PlatformActionCancelled ||
				executor.applyCalls != 0 ||
				!nilInterface(current.platformPlan) {
				t.Fatalf(
					"default cancel flow=%d outcome=%d apply=%d plan=%T",
					current.platformFlow,
					current.platformPendingOutcome,
					executor.applyCalls,
					current.platformPlan,
				)
			}

			executor = &platformActionExecutorStub{
				inspectRows: []PlatformRow{test.row, test.row},
			}
			current = platformActionTestModel(
				test.row,
				test.selection,
				executor,
			)
			current = advancePlatformActionToPlan(t, current)
			current = confirmAndApplyPlatformAction(t, current)
			if !reflect.DeepEqual(
				executor.events,
				[]string{
					"inspect",
					"plan:" + platformActionItemFor(test.action).label,
					"apply",
					"inspect",
				},
			) || !reflect.DeepEqual(executor.actions, []PlatformAction{test.action}) ||
				executor.applyCalls != 1 {
				t.Fatalf(
					"sequence=%v actions=%v apply=%d",
					executor.events,
					executor.actions,
					executor.applyCalls,
				)
			}
		})
	}
}

func TestPlatformConfirmationEscapeCancelsWithoutApply(t *testing.T) {
	row := testPlatformRow(
		PlatformInspectionReady,
		PlatformPresenceAbsent,
		PlatformEndpointAbsent,
	)
	executor := &platformActionExecutorStub{inspectRows: []PlatformRow{row}}
	current := advancePlatformActionToPlan(
		t,
		platformActionTestModel(row, 0, executor),
	)
	current = updateModel(t, current, keyCode(tea.KeyEnter))
	current = updateModel(t, current, keyCode(tea.KeyEscape))
	if current.screen != screenPlatforms || executor.applyCalls != 0 ||
		!nilInterface(current.platformPlan) {
		t.Fatalf(
			"Esc screen=%d apply=%d plan=%T",
			current.screen,
			executor.applyCalls,
			current.platformPlan,
		)
	}
}

func TestPlatformApplyAlwaysReinspectsAndSafeResultsAreDistinct(t *testing.T) {
	seen := make(map[string]PlatformActionOutcome)
	for _, outcome := range []PlatformActionOutcome{
		PlatformActionChanged,
		PlatformActionNoOp,
		PlatformActionStale,
		PlatformActionInvalid,
		PlatformActionTooLarge,
		PlatformActionUnavailable,
		PlatformActionUnsupported,
		PlatformActionVerificationFailed,
		PlatformActionUncertain,
		PlatformActionPartialMutation,
		PlatformActionHomeMissing,
		PlatformActionHomeUnsafe,
		PlatformActionValidationUnavailable,
	} {
		row := testPlatformRow(
			PlatformInspectionReady,
			PlatformPresenceAbsent,
			PlatformEndpointAbsent,
		)
		executor := &platformActionExecutorStub{
			inspectRows:   []PlatformRow{row, row},
			applyOutcomes: []PlatformActionOutcome{outcome},
		}
		current := advancePlatformActionToPlan(
			t,
			platformActionTestModel(row, 0, executor),
		)
		current = confirmAndApplyPlatformAction(t, current)
		rendered := strings.Join(current.contextPresentation().lines, "\n")
		if executor.inspectCalls != 2 || executor.applyCalls != 1 ||
			!strings.Contains(rendered, platformActionOutcomeText(outcome)) {
			t.Fatalf(
				"outcome=%d inspections=%d apply=%d rendered=%q",
				outcome,
				executor.inspectCalls,
				executor.applyCalls,
				rendered,
			)
		}
		for _, forbidden := range []string{
			platformGatewayKeySentinel,
			platformConfigPathSentinel,
			platformRawConfigSentinel,
			platformErrorSentinel,
		} {
			if strings.Contains(rendered, forbidden) {
				t.Fatalf("result leaked %q: %q", forbidden, rendered)
			}
		}
		if previous, present := seen[rendered]; present {
			t.Fatalf(
				"outcomes %d and %d were not distinct: %q",
				previous,
				outcome,
				rendered,
			)
		}
		seen[rendered] = outcome
	}
}

func TestPlatformHomeOutcomeTextsAreExact(t *testing.T) {
	for outcome, want := range map[PlatformActionOutcome]string{
		PlatformActionHomeMissing: "Platform configuration directory is missing. " +
			"Initialize the platform with its supported setup flow, then retry.",
		PlatformActionHomeUnsafe: "Platform configuration directory is unsafe. " +
			"It must be a real directory owned by the current user with mode 0700.",
	} {
		if !validPlatformActionOutcome(outcome) {
			t.Fatalf("home outcome %d is not valid", outcome)
		}
		if got := safePlatformOutcome(outcome); got != outcome {
			t.Fatalf("safePlatformOutcome(%d) = %d want unchanged", outcome, got)
		}
		if got := platformActionOutcomeText(outcome); got != want {
			t.Fatalf("platformActionOutcomeText(%d) = %q want %q", outcome, got, want)
		}
	}
}

func TestPlatformStaleResultClearsPlanAndRetryStartsFresh(t *testing.T) {
	row := testPlatformRow(
		PlatformInspectionReady,
		PlatformPresenceAbsent,
		PlatformEndpointAbsent,
	)
	executor := &platformActionExecutorStub{
		inspectRows: []PlatformRow{row, row, row, row},
		applyOutcomes: []PlatformActionOutcome{
			PlatformActionStale,
			PlatformActionChanged,
		},
	}
	current := advancePlatformActionToPlan(
		t,
		platformActionTestModel(row, 0, executor),
	)
	current = confirmAndApplyPlatformAction(t, current)
	if current.platformPendingOutcome != PlatformActionStale ||
		!nilInterface(current.platformPlan) ||
		executor.mutationCalls != 0 ||
		executor.inspectCalls != 2 ||
		executor.planCalls != 1 {
		t.Fatalf(
			"stale outcome=%d plan=%T mutation=%d inspect=%d plans=%d",
			current.platformPendingOutcome,
			current.platformPlan,
			executor.mutationCalls,
			executor.inspectCalls,
			executor.planCalls,
		)
	}

	current = updateModel(t, current, keyCode(tea.KeyEnter))
	current = advancePlatformActionToPlan(t, current)
	if executor.inspectCalls != 3 || executor.planCalls != 2 {
		t.Fatalf(
			"retry did not re-inspect and re-plan: inspect=%d plans=%d",
			executor.inspectCalls,
			executor.planCalls,
		)
	}
	current = confirmAndApplyPlatformAction(t, current)
	if !reflect.DeepEqual(executor.appliedPlans, []int{1, 2}) ||
		executor.inspectCalls != 4 ||
		executor.planCalls != 2 ||
		executor.applyCalls != 2 ||
		executor.mutationCalls != 1 {
		t.Fatalf(
			"retry plans=%v inspect=%d plans=%d apply=%d mutation=%d",
			executor.appliedPlans,
			executor.inspectCalls,
			executor.planCalls,
			executor.applyCalls,
			executor.mutationCalls,
		)
	}
}

func TestPlatformRetryAndDiagnosticsAreReadOnly(t *testing.T) {
	unavailable := PlatformRow{
		PlatformID:  "test-platform",
		DisplayName: "Test Platform",
		Inspection:  PlatformInspectionUnavailable,
	}
	reader := &headerPlatformsStub{rows: []PlatformRow{testPlatformRow(
		PlatformInspectionReady,
		PlatformPresencePresent,
		PlatformEndpointVisible,
	)}}
	executor := &platformActionExecutorStub{}
	diagnostics := &headerDiagnosticsStub{}
	current := platformActionTestModel(unavailable, 0, executor)
	current.header.Platforms = reader
	current.header.Diagnostics = diagnostics

	updated, retryCommand := current.Update(keyCode(tea.KeyEnter))
	current = updated.(model)
	if retryCommand == nil || current.platforms.state != platformsLoading ||
		executor.applyCalls != 0 {
		t.Fatalf("Retry state=%#v apply=%d", current.platforms, executor.applyCalls)
	}
	current = updateModel(t, current, retryCommand())
	if reader.calls != 1 || executor.applyCalls != 0 {
		t.Fatalf("Retry reads=%d apply=%d", reader.calls, executor.applyCalls)
	}

	current = platformActionTestModel(unavailable, 1, executor)
	current.header.Diagnostics = diagnostics
	updated, diagnosticsCommand := current.Update(keyCode(tea.KeyEnter))
	current = updated.(model)
	if diagnosticsCommand == nil ||
		current.screen != screenSystemDetail ||
		current.selectedSystemItem() != systemDiagnostics ||
		executor.applyCalls != 0 {
		t.Fatalf(
			"Diagnostics screen=%d selected=%d apply=%d",
			current.screen,
			current.selectedSystemItem(),
			executor.applyCalls,
		)
	}
	current = updateModel(t, current, diagnosticsCommand())
	if diagnostics.calls != 1 || executor.applyCalls != 0 {
		t.Fatalf(
			"Diagnostics reads=%d apply=%d",
			diagnostics.calls,
			executor.applyCalls,
		)
	}
}

func TestPlatformCommandsAreBoundedAndInterruptJoinsOwnedWork(t *testing.T) {
	completed := make(chan struct{})
	executor := &platformActionExecutorStub{
		inspectOutcomes: []PlatformActionOutcome{
			PlatformActionUnavailable,
		},
		blockInspect: func(ctx context.Context) {
			<-ctx.Done()
			close(completed)
		},
	}
	started := time.Now()
	command, _, _ := startPlatformInspection(
		executor,
		"test-platform",
		time.Millisecond,
		false,
	)
	result := command().(platformInspectionMessage)
	if result.outcome != PlatformActionUnavailable ||
		time.Since(started) > time.Second {
		t.Fatalf("bounded inspect=%#v elapsed=%s", result, time.Since(started))
	}
	select {
	case <-completed:
	default:
		t.Fatal("bounded inspect returned before owned work completed")
	}

	startedApply := make(chan struct{})
	finishedApply := make(chan struct{})
	executor = &platformActionExecutorStub{
		blockApply: func(ctx context.Context) {
			close(startedApply)
			<-ctx.Done()
			close(finishedApply)
		},
	}
	plan := &platformActionPlanStub{
		summary: PlatformPlanSummary{
			Disposition: PlatformPlanChangeRequired,
			Endpoint:    PlatformEndpointEnsure,
			Credential:  PlatformCredentialEnsure,
		},
		generation: 1,
	}
	actionCommand, cancel, done := startPlatformApply(
		executor,
		plan,
		time.Second,
	)
	commandReturned := make(chan struct{})
	go func() {
		_ = actionCommand()
		close(commandReturned)
	}()
	select {
	case <-startedApply:
	case <-time.After(time.Second):
		t.Fatal("platform apply did not start")
	}
	current := platformActionTestModel(
		testPlatformRow(
			PlatformInspectionReady,
			PlatformPresenceAbsent,
			PlatformEndpointAbsent,
		),
		0,
		executor,
	)
	current.platformFlow = platformFlowApplying
	current.platformPendingAction = PlatformActionSetup
	current.platformPlan = plan
	current.setPlatformCommandOwnership(cancel, done)
	if !strings.Contains(
		strings.Join(current.contextPresentation().lines, "\n"),
		"Applying Setup…",
	) {
		t.Fatal("long-running apply has no progress presentation")
	}
	_, quitCommand := current.Update(keyText("ctrl+c"))
	if quitCommand == nil {
		t.Fatal("ctrl+c returned no quit command")
	}
	for name, channel := range map[string]<-chan struct{}{
		"executor": finishedApply,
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
		t.Fatalf("bounded join did not preserve quit or invoke timeout callback: timedOut=%t", timedOut)
	}
	if time.Since(joinStarted) > time.Second {
		t.Fatalf("non-compliant work blocked quit for %s", time.Since(joinStarted))
	}
}

func TestPlatformActionFlowSizeMatrixRemainsBounded(t *testing.T) {
	row := testPlatformRow(
		PlatformInspectionReady,
		PlatformPresencePresent,
		PlatformEndpointMisconfigured,
	)
	plan := &platformActionPlanStub{
		summary: PlatformPlanSummary{
			Disposition: PlatformPlanChangeRequired,
			Endpoint:    PlatformEndpointEnsure,
			Credential:  PlatformCredentialEnsure,
		},
	}
	for _, size := range [][2]int{
		{120, 36}, {96, 28}, {72, 20}, {54, 14}, {40, 12},
	} {
		for _, profile := range []byte{0, 2, 1} {
			for _, flow := range []platformFlowState{
				platformFlowDetail,
				platformFlowInspecting,
				platformFlowPlanning,
				platformFlowPlan,
				platformFlowConfirmation,
				platformFlowApplying,
				platformFlowReinspecting,
				platformFlowResult,
			} {
				current := modelAtSize(size[0], size[1])
				current = updateModel(
					t,
					current,
					colorProfileMessage(t, profile),
				)
				current.screen = screenPlatformDetail
				current.platforms = platformsFact{
					state: platformsReady,
					rows:  []PlatformRow{row},
				}
				current.platformFlow = flow
				current.platformPendingAction = PlatformActionRepair
				current.platformPendingOutcome = PlatformActionStale
				current.platformPlan = plan
				current.contextOffset = 8
				current = current.normalized()
				if current.platformCommandActive() {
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
					!current.platformCommandActive() {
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

func TestPlatformPlanSummaryValidatorCombinations(t *testing.T) {
	valid := []PlatformPlanSummary{
		{
			Disposition: PlatformPlanChangeRequired, Endpoint: PlatformEndpointEnsure,
			Credential: PlatformCredentialEnsure,
		},
		{
			Disposition: PlatformPlanChangeRequired, Endpoint: PlatformEndpointRemove,
			Credential: PlatformCredentialRemove,
		},
		{
			Disposition: PlatformPlanNoChange, Endpoint: PlatformEndpointRemove,
			Credential: PlatformCredentialRemove,
		},
	}
	for _, summary := range valid {
		if !summary.valid() {
			t.Fatalf("valid summary rejected: %#v", summary)
		}
	}
	invalid := []PlatformPlanSummary{
		{
			Disposition: PlatformPlanNoChange, Endpoint: PlatformEndpointEnsure,
			Credential: PlatformCredentialEnsure,
		},
		{
			Disposition: PlatformPlanChangeRequired, Endpoint: PlatformEndpointEnsure,
			Credential: PlatformCredentialRemove,
		},
		{
			Disposition: PlatformPlanChangeRequired, Endpoint: PlatformEndpointRemove,
			Credential: PlatformCredentialEnsure,
		},
	}
	for _, summary := range invalid {
		if summary.valid() {
			t.Fatalf("impossible summary accepted: %#v", summary)
		}
	}
}

func TestStartPlatformApplyRemoveSuccessKeepsChanged(t *testing.T) {
	executor := &platformActionExecutorStub{
		applyOutcomes: []PlatformActionOutcome{PlatformActionChanged},
	}
	plan := &platformActionPlanStub{
		summary: PlatformPlanSummary{
			Disposition: PlatformPlanChangeRequired,
			Endpoint:    PlatformEndpointRemove,
			Credential:  PlatformCredentialRemove,
		},
	}
	command, cancel, done := startPlatformApply(
		executor,
		plan,
		platformApplyTimeout,
	)
	message := command().(platformApplyMessage)
	cancel()
	<-done
	if message.outcome != PlatformActionChanged {
		t.Fatalf("remove success outcome = %d, want changed", message.outcome)
	}
}

func TestStartPlatformApplyRemoveSuccessStaysNoOp(t *testing.T) {
	executor := &platformActionExecutorStub{
		applyOutcomes: []PlatformActionOutcome{PlatformActionNoOp},
	}
	plan := &platformActionPlanStub{
		summary: PlatformPlanSummary{
			Disposition: PlatformPlanNoChange,
			Endpoint:    PlatformEndpointRemove,
			Credential:  PlatformCredentialRemove,
		},
	}
	command, cancel, done := startPlatformApply(
		executor,
		plan,
		platformApplyTimeout,
	)
	message := command().(platformApplyMessage)
	cancel()
	<-done
	if message.outcome != PlatformActionNoOp {
		t.Fatalf("remove no-op outcome = %d, want no_op", message.outcome)
	}
}

func TestStartPlatformPlanBindsRequestedActionToPlanEndpoint(t *testing.T) {
	ensurePlan := &platformActionPlanStub{
		summary: PlatformPlanSummary{
			Disposition: PlatformPlanChangeRequired,
			Endpoint:    PlatformEndpointEnsure,
			Credential:  PlatformCredentialEnsure,
		},
	}
	removePlan := &platformActionPlanStub{
		summary: PlatformPlanSummary{
			Disposition: PlatformPlanChangeRequired,
			Endpoint:    PlatformEndpointRemove,
			Credential:  PlatformCredentialRemove,
		},
	}
	tests := []struct {
		name   string
		action PlatformAction
		plan   PlatformActionPlan
		wantOk bool
	}{
		{name: "setup with ensure plan", action: PlatformActionSetup, plan: ensurePlan, wantOk: true},
		{name: "repair with ensure plan", action: PlatformActionRepair, plan: ensurePlan, wantOk: true},
		{name: "remove with remove plan", action: PlatformActionRemove, plan: removePlan, wantOk: true},
		{name: "setup with remove plan", action: PlatformActionSetup, plan: removePlan},
		{name: "repair with remove plan", action: PlatformActionRepair, plan: removePlan},
		{name: "remove with ensure plan", action: PlatformActionRemove, plan: ensurePlan},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			executor := &platformActionExecutorStub{planOutcomes: []PlatformActionOutcome{PlatformActionReady}}
			executor.planOverride = test.plan
			row := testPlatformRow(
				PlatformInspectionReady,
				PlatformPresencePresent,
				PlatformEndpointVisible,
			)
			command, cancel, done := startPlatformPlan(
				executor,
				&platformActionInspectionStub{row: row},
				test.action,
				platformPlanTimeout,
			)
			message := command().(platformPlanMessage)
			cancel()
			<-done
			if test.wantOk {
				if message.outcome != PlatformActionReady || nilInterface(message.plan) {
					t.Fatalf("bound plan = outcome %d plan %T", message.outcome, message.plan)
				}
			} else if message.outcome == PlatformActionReady && !nilInterface(message.plan) {
				t.Fatal("mismatched action/plan stayed ready")
			}
		})
	}
}

func TestStartPlatformApplyNoChangePlanOnlyAcceptsNoOp(t *testing.T) {
	executor := &platformActionExecutorStub{
		applyOutcomes: []PlatformActionOutcome{PlatformActionChanged},
	}
	plan := &platformActionPlanStub{
		summary: PlatformPlanSummary{
			Disposition: PlatformPlanNoChange,
			Endpoint:    PlatformEndpointRemove,
			Credential:  PlatformCredentialRemove,
		},
	}
	command, cancel, done := startPlatformApply(
		executor,
		plan,
		platformApplyTimeout,
	)
	message := command().(platformApplyMessage)
	cancel()
	<-done
	if message.outcome != PlatformActionUnavailable {
		t.Fatalf("no-change plan with changed outcome = %d, want unavailable", message.outcome)
	}
}

func TestStartPlatformPlanReadyWithNilPlanIsUnavailable(t *testing.T) {
	executor := &platformActionExecutorStub{
		planOutcomes: []PlatformActionOutcome{PlatformActionReady},
		planNil:      true,
	}
	command, cancel, done := startPlatformPlan(
		executor,
		&platformActionInspectionStub{row: testPlatformRow(
			PlatformInspectionReady,
			PlatformPresencePresent,
			PlatformEndpointVisible,
		)},
		PlatformActionRemove,
		platformPlanTimeout,
	)
	message := command().(platformPlanMessage)
	cancel()
	<-done
	if message.outcome != PlatformActionUnavailable {
		t.Fatalf("ready with nil plan outcome = %d, want unavailable", message.outcome)
	}
	if !nilInterface(message.plan) {
		t.Fatalf("ready with nil plan carried a plan: %T", message.plan)
	}
}

func TestStartPlatformPlanReadyWithInvalidPlanIsUnavailable(t *testing.T) {
	executor := &platformActionExecutorStub{
		planOutcomes: []PlatformActionOutcome{PlatformActionReady},
		planOverride: &platformActionPlanStub{
			summary: PlatformPlanSummary{
				Disposition: PlatformPlanChangeRequired,
				Endpoint:    PlatformEndpointRemove,
				Credential:  PlatformCredentialEnsure,
			},
		},
	}
	command, cancel, done := startPlatformPlan(
		executor,
		&platformActionInspectionStub{row: testPlatformRow(
			PlatformInspectionReady,
			PlatformPresencePresent,
			PlatformEndpointVisible,
		)},
		PlatformActionRemove,
		platformPlanTimeout,
	)
	message := command().(platformPlanMessage)
	cancel()
	<-done
	if message.outcome != PlatformActionUnavailable {
		t.Fatalf("ready with invalid plan outcome = %d, want unavailable", message.outcome)
	}
}

func TestPlatformPlanPresentationGating(t *testing.T) {
	plan := &platformActionPlanStub{
		summary: PlatformPlanSummary{
			Disposition: PlatformPlanChangeRequired,
			Endpoint:    PlatformEndpointEnsure,
			Credential:  PlatformCredentialEnsure,
		},
	}
	for _, row := range []PlatformRow{
		{
			PlatformID:  "openclaw",
			DisplayName: "OpenClaw",
			Inspection:  PlatformInspectionReady,
			Presence:    PlatformPresenceAbsent,
			Endpoint:    PlatformEndpointAbsent,
		},
		{
			PlatformID:  "hermes",
			DisplayName: "Hermes Agent",
			Inspection:  PlatformInspectionReady,
			Presence:    PlatformPresencePresent,
			Endpoint:    PlatformEndpointVisible,
		},
	} {
		presentation := platformPlanPresentation(
			row,
			platformActionItemFor(PlatformActionSetup),
			plan,
		)
		text := strings.Join(presentation.lines, "\n")
		for _, forbidden := range []string{
			"identity",
			"SOUL",
			"Hermes session",
		} {
			if strings.Contains(strings.ToLower(text), strings.ToLower(forbidden)) {
				t.Fatalf("%s plan leaked %q: %q", row.PlatformID, forbidden, text)
			}
		}
	}
}

func TestPlatformResultPresentationGating(t *testing.T) {
	for _, row := range []PlatformRow{
		{
			PlatformID:  "openclaw",
			DisplayName: "OpenClaw",
			Inspection:  PlatformInspectionReady,
			Presence:    PlatformPresencePresent,
			Endpoint:    PlatformEndpointVisible,
		},
		{
			PlatformID:  "hermes",
			DisplayName: "Hermes Agent",
			Inspection:  PlatformInspectionReady,
			Presence:    PlatformPresencePresent,
			Endpoint:    PlatformEndpointVisible,
		},
	} {
		pres := platformResultPresentation(PlatformActionChanged, row)
		text := strings.Join(pres.lines, "\n")
		for _, forbidden := range []string{
			"Current host fallback:",
			"Current identity:",
			"Final identity:",
			"SOUL:",
			"Start a new Hermes session",
		} {
			if strings.Contains(text, forbidden) {
				t.Fatalf("%s result leaked %q: %q", row.PlatformID, forbidden, text)
			}
		}
		if len(pres.lines) != 2 || pres.lines[1] != "Current endpoint: Visible" {
			t.Fatalf("%s result lines unexpected: %#v", row.PlatformID, pres.lines)
		}
		if pres.lineStatuses[1] != statusSuccess {
			t.Fatalf("%s endpoint status mismatch: %v", row.PlatformID, pres.lineStatuses)
		}
	}
}

func TestPlatformStateMachineOpenClawSetupAndRepair(t *testing.T) {
	// Setup flow
	openclawAbsent := PlatformRow{
		PlatformID:  "openclaw",
		DisplayName: "OpenClaw",
		Inspection:  PlatformInspectionReady,
		Presence:    PlatformPresenceAbsent,
		Endpoint:    PlatformEndpointAbsent,
	}
	openclawVisible := PlatformRow{
		PlatformID:  "openclaw",
		DisplayName: "OpenClaw",
		Inspection:  PlatformInspectionReady,
		Presence:    PlatformPresencePresent,
		Endpoint:    PlatformEndpointVisible,
	}
	setupPlan := &platformActionPlanStub{
		summary: PlatformPlanSummary{
			Disposition: PlatformPlanChangeRequired,
			Endpoint:    PlatformEndpointEnsure,
			Credential:  PlatformCredentialEnsure,
		},
	}
	setupExecutor := &platformActionExecutorStub{
		inspectRows:  []PlatformRow{openclawAbsent, openclawVisible},
		planOverride: setupPlan,
	}
	setupModel := platformActionTestModel(openclawAbsent, 0, setupExecutor)
	// Verify detail presentation has no Host fallback or Identity
	detailText := strings.Join(setupModel.contextPresentation().lines, "\n")
	if strings.Contains(detailText, "Requests:") || strings.Contains(detailText, "Identity:") {
		t.Fatalf("detail leaked removed lines: %q", detailText)
	}
	setupModel = advancePlatformActionToPlan(t, setupModel)
	planText := strings.Join(setupModel.contextPresentation().lines, "\n")
	if strings.Contains(planText, "Identity") || strings.Contains(planText, "SOUL") {
		t.Fatalf("setup plan leaked removed lines: %q", planText)
	}
	setupModel = confirmAndApplyPlatformAction(t, setupModel)
	if setupModel.platformFlow != platformFlowResult ||
		setupModel.platformPendingOutcome != PlatformActionChanged {
		t.Fatalf("setup result flow=%d outcome=%d", setupModel.platformFlow, setupModel.platformPendingOutcome)
	}
	resultText := strings.Join(setupModel.contextPresentation().lines, "\n")
	if strings.Contains(resultText, "Current host fallback:") ||
		strings.Contains(resultText, "Current identity:") ||
		strings.Contains(resultText, "Final identity:") {
		t.Fatalf("setup result leaked removed lines: %q", resultText)
	}
	if !strings.Contains(resultText, "Current endpoint: Visible") {
		t.Fatalf("setup result did not show endpoint visible: %q", resultText)
	}

	// Repair flow
	openclawMisconfigured := PlatformRow{
		PlatformID:  "openclaw",
		DisplayName: "OpenClaw",
		Inspection:  PlatformInspectionReady,
		Presence:    PlatformPresencePresent,
		Endpoint:    PlatformEndpointMisconfigured,
	}
	repairExecutor := &platformActionExecutorStub{
		inspectRows:  []PlatformRow{openclawMisconfigured, openclawVisible},
		planOverride: setupPlan,
	}
	repairModel := platformActionTestModel(openclawMisconfigured, 0, repairExecutor)
	repairModel = advancePlatformActionToPlan(t, repairModel)
	repairModel = confirmAndApplyPlatformAction(t, repairModel)
	if repairModel.platformFlow != platformFlowResult ||
		repairModel.platformPendingOutcome != PlatformActionChanged {
		t.Fatalf("repair result flow=%d outcome=%d", repairModel.platformFlow, repairModel.platformPendingOutcome)
	}

	repairResultText := strings.Join(repairModel.contextPresentation().lines, "\n")
	if strings.Contains(repairResultText, "Current host fallback:") ||
		strings.Contains(repairResultText, "Current identity:") ||
		strings.Contains(repairResultText, "Final identity:") {
		t.Fatalf("repair result leaked removed lines: %q", repairResultText)
	}
	if !strings.Contains(repairResultText, "Current endpoint: Visible") {
		t.Fatalf("repair result did not show endpoint visible: %q", repairResultText)
	}
}

func TestPlatformStateMachineHermesRemoveRegression(t *testing.T) {
	hermesVisible := PlatformRow{
		PlatformID:  "hermes",
		DisplayName: "Hermes Agent",
		Inspection:  PlatformInspectionReady,
		Presence:    PlatformPresencePresent,
		Endpoint:    PlatformEndpointVisible,
	}
	hermesAbsent := PlatformRow{
		PlatformID:  "hermes",
		DisplayName: "Hermes Agent",
		Inspection:  PlatformInspectionReady,
		Presence:    PlatformPresenceAbsent,
		Endpoint:    PlatformEndpointAbsent,
	}
	removePlan := &platformActionPlanStub{
		summary: PlatformPlanSummary{
			Disposition: PlatformPlanChangeRequired,
			Endpoint:    PlatformEndpointRemove,
			Credential:  PlatformCredentialRemove,
		},
	}
	executor := &platformActionExecutorStub{
		inspectRows:  []PlatformRow{hermesVisible, hermesAbsent},
		planOverride: removePlan,
	}
	current := platformActionTestModel(hermesVisible, 0, executor)
	current = advancePlatformActionToPlan(t, current)
	current = confirmAndApplyPlatformAction(t, current)
	if current.platformFlow != platformFlowResult ||
		current.platformPendingOutcome != PlatformActionChanged {
		t.Fatalf("remove regression flow=%d outcome=%d", current.platformFlow, current.platformPendingOutcome)
	}
	resultText := strings.Join(current.contextPresentation().lines, "\n")
	if !strings.Contains(resultText, "Current endpoint: Absent") {
		t.Fatalf("remove result did not reflect endpoint absent: %q", resultText)
	}
}

func TestPlatformConnectionIssuesExplainHealthAndConstrainActions(t *testing.T) {
	for _, test := range []struct{ issue, text string }{
		{"config_invalid", "The w8ro entry in this config is not valid. Repair rewrites it."},
		{"key_missing", "The w8ro key is missing from this config. Repair adds it."},
		{"key_mismatch", "The key in this config does not match w8ro. Repair replaces it."},
		{"config_permissions", "Other users can read this config file. Repair makes it private to you."},
		{"config_unsafe", "w8ro cannot safely change this config file. Check the file's owner and location, then try again."},
	} {
		t.Run(test.issue, func(t *testing.T) {
			row := testPlatformRow(PlatformInspectionReady, PlatformPresencePresent, PlatformEndpointMisconfigured)
			row.ConnectionIssue = test.issue
			if !row.valid() {
				t.Fatal("issue row invalid")
			}
			detail := platformDetailPresentation(platformsFact{state: platformsReady, rows: []PlatformRow{row}}, 0, 0)
			if !strings.Contains(strings.Join(detail.lines, "\n"), test.text) {
				t.Fatalf("missing exact reason: %v", detail.lines)
			}
			actions := platformActions(row)
			if test.issue == "config_unsafe" {
				if len(actions) != 1 || actions[0].action != PlatformActionDiagnostics {
					t.Fatal("unsafe config offers mutation")
				}
			} else if len(actions) != 2 || actions[0].action != PlatformActionRepair || actions[1].action != PlatformActionRemove {
				t.Fatal("repairable config has no repair/remove")
			}
		})
	}
}

func TestPlatformPermissionReplacementIsVisibleInPlan(t *testing.T) {
	row := testPlatformRow(PlatformInspectionReady, PlatformPresencePresent, PlatformEndpointMisconfigured)
	summary := PlatformPlanSummary{MakeConfigPrivate: true, Disposition: PlatformPlanChangeRequired, Endpoint: PlatformEndpointEnsure, Credential: PlatformCredentialEnsure}
	plan := &platformActionPlanStub{summary: summary, secret: platformGatewayKeySentinel}
	text := strings.Join(platformPlanPresentation(row, platformActionItemFor(PlatformActionRepair), plan).lines, "\n")
	if strings.Count(text, "Make the config file private to you (0600).") != 1 || strings.Contains(text, platformGatewayKeySentinel) {
		t.Fatalf("unsafe or incomplete plan: %q", text)
	}
	summary.MakeConfigPrivate = false
	plan.summary = summary
	if strings.Contains(strings.Join(platformPlanPresentation(row, platformActionItemFor(PlatformActionRepair), plan).lines, "\n"), "0600") {
		t.Fatal("plan advertised an unnecessary permission change")
	}
}

func TestPlatformActionReasonsConstrainOnlyBlockedActions(t *testing.T) {
	for _, test := range []struct {
		name, connected, disconnected string
		endpoint                      PlatformEndpointStatus
		issue                         string
		want                          []PlatformAction
	}{
		{"legacy", "unsupported_config_format", "unsupported_config_format", PlatformEndpointVisible, "", []PlatformAction{PlatformActionDiagnostics}},
		{"legacy_key", "unsupported_config_format", "unsupported_config_format", PlatformEndpointMisconfigured, "key_missing", []PlatformAction{PlatformActionDiagnostics}},
		{"conflict", "config_conflict", "config_conflict", PlatformEndpointMisconfigured, "config_invalid", []PlatformAction{PlatformActionDiagnostics}},
		{"models", "models_unavailable", "", PlatformEndpointMisconfigured, "key_mismatch", []PlatformAction{PlatformActionRemove}},
		{"setup_models", "models_unavailable", "", PlatformEndpointAbsent, "", []PlatformAction{PlatformActionDiagnostics}},
		{"unsafe_config", "", "", PlatformEndpointMisconfigured, "config_unsafe", []PlatformAction{PlatformActionDiagnostics}},
	} {
		t.Run(test.name, func(t *testing.T) {
			row := testPlatformRow(PlatformInspectionReady, PlatformPresencePresent, test.endpoint)
			row.ConnectedActionReason, row.DisconnectedActionReason, row.ConnectionIssue = test.connected, test.disconnected, test.issue
			if test.endpoint != PlatformEndpointAbsent {
				row.ModelList = "action_required"
				row.ModelListReason = "openclaw_cli_unavailable"
			}
			if !row.valid() {
				t.Fatal("valid reason row rejected")
			}
			items := platformActions(row)
			if len(items) != len(test.want) {
				t.Fatalf("actions=%v", items)
			}
			for i, item := range items {
				if item.action != test.want[i] {
					t.Fatalf("actions=%v", items)
				}
			}
			detail := strings.Join(platformDetailPresentation(platformsFact{state: platformsReady, rows: []PlatformRow{row}}, 0, 0).lines, "\n")
			for _, forbidden := range []string{"Repair adds", "Repair replaces", "Repair rewrites", "Repair makes", "Run: w8ro platform repair"} {
				if strings.Contains(detail, forbidden) {
					t.Fatalf("blocked Repair promised: %q", detail)
				}
			}
			if test.connected != "" && strings.Count(detail, platformActionBlockReasonText(test.connected)) != 1 {
				t.Fatalf("common reason missing or repeated: %q", detail)
			}
		})
	}
}

func TestVisiblePendingModelsOfferRepair(t *testing.T) {
	for _, tc := range []struct {
		name      string
		modelList string
		reason    string
		connected string
		disconn   string
		want      []PlatformAction
	}{
		{name: "empty", want: []PlatformAction{PlatformActionRemove}},
		{name: "current", modelList: "current", want: []PlatformAction{PlatformActionRemove}},
		{name: "unavailable", modelList: "unavailable", want: []PlatformAction{PlatformActionRemove}},
		{name: "blocked", modelList: "blocked", want: []PlatformAction{PlatformActionRemove}},
		{name: "not_connected", modelList: "not_connected", want: []PlatformAction{PlatformActionRemove}},
		{name: "pending", modelList: "pending", want: []PlatformAction{PlatformActionRepair, PlatformActionRemove}},
		{name: "pending_blocked", modelList: "pending", connected: "models_unavailable", want: []PlatformAction{PlatformActionRemove}},
		{name: "action_required", modelList: "action_required", reason: "openclaw_cli_unavailable", want: []PlatformAction{PlatformActionRepair, PlatformActionRemove}},
		{name: "action_required_connected_blocked", modelList: "action_required", reason: "openclaw_cli_unavailable", connected: "models_unavailable", want: []PlatformAction{PlatformActionRemove}},
		{name: "action_required_both_blocked", modelList: "action_required", reason: "openclaw_cli_unavailable", connected: "unsupported_config_format", disconn: "unsupported_config_format", want: []PlatformAction{PlatformActionDiagnostics}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := testPlatformRow(PlatformInspectionReady, PlatformPresencePresent, PlatformEndpointVisible)
			row.ModelList = tc.modelList
			row.ModelListReason = tc.reason
			row.ConnectedActionReason = tc.connected
			row.DisconnectedActionReason = tc.disconn
			if !row.valid() {
				t.Fatalf("row invalid: %+v", row)
			}
			items := platformActions(row)
			got := make([]PlatformAction, len(items))
			for i, item := range items {
				got[i] = item.action
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("actions = %v, want %v", got, tc.want)
			}
		})
	}

	row := testPlatformRow(PlatformInspectionReady, PlatformPresencePresent, PlatformEndpointVisible)
	row.PlatformID = "openclaw"
	row.DisplayName = "OpenClaw"
	row.ModelList = "action_required"
	row.ModelListReason = "openclaw_cli_unavailable"
	repaired := row
	repaired.ModelList = "current"
	repaired.ModelListReason = ""
	executor := &platformActionExecutorStub{
		inspectRows: []PlatformRow{row, repaired},
	}
	current := platformActionTestModel(row, 0, executor)
	current = advancePlatformActionToPlan(t, current)
	current = confirmAndApplyPlatformAction(t, current)
	if !reflect.DeepEqual(executor.actions, []PlatformAction{PlatformActionRepair}) ||
		current.platformFlow != platformFlowResult ||
		current.platformPendingOutcome != PlatformActionChanged {
		t.Fatalf("visible action_required repair flow=%d outcome=%d actions=%v", current.platformFlow, current.platformPendingOutcome, executor.actions)
	}
}

func TestPlatformFlowKeyHintsContract(t *testing.T) {
	wantPlan := []keyHint{
		{key: "Enter", action: "Continue", helpAction: "Continue to confirmation"},
		{key: "Esc", action: "Cancel", helpAction: "Cancel and return to platform list"},
		{key: "q", action: "Back", helpAction: "Cancel and return to platform list", footerMustShow: true},
	}
	wantConfirm := []keyHint{
		{key: "↑/↓", action: "Choose", helpKeys: []string{"↑", "↓"}, helpAction: "Choose cancel or confirm"},
		{key: "Enter", action: "Select", helpAction: "Select the highlighted choice"},
		{key: "Esc", action: "Cancel", helpAction: "Cancel and return to platform list"},
		{key: "q", action: "Back", helpAction: "Cancel and return to platform list", footerMustShow: true},
	}
	wantResult := []keyHint{
		{key: "Enter", action: "Back", helpAction: "Return to platform details"},
		{key: "Esc", action: "Back", helpAction: "Return to platform list"},
		{key: "q", action: "Back", helpAction: "Return to platform list", footerMustShow: true},
	}
	wantDefault := []keyHint{{
		key: "ctrl+c", action: "Interrupt", helpAction: "Interrupt", footerMustShow: true,
	}}

	for _, tc := range []struct {
		name string
		flow platformFlowState
		want []keyHint
	}{
		{"plan", platformFlowPlan, wantPlan},
		{"confirmation", platformFlowConfirmation, wantConfirm},
		{"result", platformFlowResult, wantResult},
		{"default_detail", platformFlowDetail, wantDefault},
		{"default_inspecting", platformFlowInspecting, wantDefault},
		{"default_planning", platformFlowPlanning, wantDefault},
		{"default_applying", platformFlowApplying, wantDefault},
		{"default_reinspecting", platformFlowReinspecting, wantDefault},
		{"default_unknown", platformFlowState(99), wantDefault},
	} {
		t.Run(tc.name+"/help=false", func(t *testing.T) {
			m := modelAtSize(96, 28)
			m.screen = screenPlatformDetail
			m.platformFlow = tc.flow
			got := m.platformFlowKeyHints()
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("flow=%d hints = %#v, want %#v", tc.flow, got, tc.want)
			}
		})
		t.Run(tc.name+"/help=true", func(t *testing.T) {
			m := modelAtSize(96, 28)
			m.screen = screenPlatformDetail
			m.platformFlow = tc.flow
			m.helpVisible = true
			if got := m.platformFlowKeyHints(); got != nil {
				t.Fatalf("flow=%d help=true hints = %#v, want nil", tc.flow, got)
			}
		})
	}
}

func TestPlatformCommandNonPositiveTimeoutEmitsCallerFallbackMessage(t *testing.T) {
	executor := &platformActionExecutorStub{}
	row := testPlatformRow(
		PlatformInspectionReady,
		PlatformPresencePresent,
		PlatformEndpointVisible,
	)
	inspection := &platformActionInspectionStub{row: row}
	plan := &platformActionPlanStub{
		summary: PlatformPlanSummary{
			Disposition: PlatformPlanChangeRequired,
			Endpoint:    PlatformEndpointRemove,
			Credential:  PlatformCredentialRemove,
		},
	}

	inspectCmd, _, inspectDone := startPlatformInspection(executor, "hermes", 0, false)
	inspectMsg, ok := inspectCmd().(platformInspectionMessage)
	if !ok || inspectMsg.outcome != PlatformActionUnavailable || inspectMsg.final {
		t.Fatalf("inspect timeout<=0 msg = %#v ok=%t", inspectMsg, ok)
	}
	<-inspectDone

	reinspectCmd, _, reinspectDone := startPlatformInspection(executor, "hermes", 0, true)
	reinspectMsg, ok := reinspectCmd().(platformInspectionMessage)
	if !ok || reinspectMsg.outcome != PlatformActionUnavailable || !reinspectMsg.final {
		t.Fatalf("reinspect timeout<=0 msg = %#v ok=%t", reinspectMsg, ok)
	}
	<-reinspectDone

	planCmd, _, planDone := startPlatformPlan(executor, inspection, PlatformActionRemove, 0)
	planMsg, ok := planCmd().(platformPlanMessage)
	if !ok || planMsg.outcome != PlatformActionUnavailable {
		t.Fatalf("plan timeout<=0 msg = %#v ok=%t", planMsg, ok)
	}
	<-planDone

	applyCmd, _, applyDone := startPlatformApply(executor, plan, 0)
	applyMsg, ok := applyCmd().(platformApplyMessage)
	if !ok || applyMsg.outcome != PlatformActionUnavailable {
		t.Fatalf("apply timeout<=0 msg = %#v ok=%t", applyMsg, ok)
	}
	<-applyDone
}

func TestPlatformValidationUnavailableOutcomeTextIsNeutralAndExact(t *testing.T) {
	const want = "Platform validation unavailable. Install a supported platform CLI on PATH."
	if !validPlatformActionOutcome(PlatformActionValidationUnavailable) {
		t.Fatal("PlatformActionValidationUnavailable is not valid")
	}
	if got := safePlatformOutcome(PlatformActionValidationUnavailable); got != PlatformActionValidationUnavailable {
		t.Fatalf("safePlatformOutcome = %d, want PlatformActionValidationUnavailable", got)
	}
	got := platformActionOutcomeText(PlatformActionValidationUnavailable)
	if got != want {
		t.Fatalf("platformActionOutcomeText = %q, want %q", got, want)
	}
	lower := strings.ToLower(got)
	for _, forbidden := range []string{"openclaw", "hermes", "opencode"} {
		if strings.Contains(lower, forbidden) {
			t.Fatalf("outcome text must stay platform-neutral, found %q in %q", forbidden, got)
		}
	}

	row := testPlatformRow(
		PlatformInspectionReady,
		PlatformPresenceAbsent,
		PlatformEndpointAbsent,
	)
	m := platformActionTestModel(row, 0, &platformActionExecutorStub{})
	m.recalculateLayout(80, 24)
	m.platformFlow = platformFlowResult
	m.platformPendingOutcome = PlatformActionValidationUnavailable
	rendered := stripRenderStyles(m.View().Content)
	if !strings.Contains(rendered, want) {
		t.Fatalf("80x24 result render truncated validation outcome text:\n%s", rendered)
	}
}

func TestPlatformConfirmationClampsAndScrollsSelection(t *testing.T) {
	row := testPlatformRow(
		PlatformInspectionReady,
		PlatformPresenceAbsent,
		PlatformEndpointAbsent,
	)
	for _, upKey := range []tea.KeyPressMsg{keyCode(tea.KeyUp), keyText("w")} {
		m := platformActionTestModel(row, 0, &platformActionExecutorStub{})
		m.platformFlow = platformFlowConfirmation
		m.platformPendingAction = PlatformActionSetup
		m.platformConfirmationSelection = 0
		m = updateModel(t, m, upKey)
		if m.platformConfirmationSelection != 0 {
			t.Fatalf("platform confirm %q wrapped 0->%d, want 0", upKey.String(), m.platformConfirmationSelection)
		}
		m.platformConfirmationSelection = 1
		m = updateModel(t, m, upKey)
		if m.platformConfirmationSelection != 0 {
			t.Fatalf("platform confirm %q 1->%d, want 0", upKey.String(), m.platformConfirmationSelection)
		}
	}
	for _, downKey := range []tea.KeyPressMsg{keyCode(tea.KeyDown), keyText("s")} {
		m := platformActionTestModel(row, 0, &platformActionExecutorStub{})
		m.platformFlow = platformFlowConfirmation
		m.platformPendingAction = PlatformActionSetup
		m.platformConfirmationSelection = 0
		m = updateModel(t, m, downKey)
		if m.platformConfirmationSelection != 1 {
			t.Fatalf("platform confirm %q 0->%d, want 1", downKey.String(), m.platformConfirmationSelection)
		}
		m = updateModel(t, m, downKey)
		if m.platformConfirmationSelection != 1 {
			t.Fatalf("platform confirm %q wrapped 1->%d, want 1", downKey.String(), m.platformConfirmationSelection)
		}
	}

	// Short viewport keeps the selected confirmation choice visible on Down and Up.
	short := platformActionTestModel(row, 0, &platformActionExecutorStub{})
	short.notice = updateNoticeFact{state: factReady, version: "v9.9.9"}
	short.recalculateLayout(54, 14)
	short.platformFlow = platformFlowConfirmation
	short.platformPendingAction = PlatformActionSetup
	short.platformConfirmationSelection = 0
	short.contextOffset = 0
	short = updateModel(t, short, keyCode(tea.KeyDown))
	sel := short.contextPresentation().selectedLine
	if sel == nil || *sel < short.contextOffset || *sel >= short.contextOffset+short.contextHeight() {
		t.Fatalf("54x14 down visibility: offset=%d height=%d selectedLine=%v", short.contextOffset, short.contextHeight(), sel)
	}
	// Verify updateBinaryChoiceKey actively scrolls contextOffset when viewport is shorter than confirmation lines.
	short.layout.BodyHeight = 2
	short.platformConfirmationSelection = 0
	short.contextOffset = 0
	if !(&short).updateBinaryChoiceKey(keyCode(tea.KeyDown).Key(), &short.platformConfirmationSelection) {
		t.Fatal("expected Down to be handled")
	}
	sel = short.contextPresentation().selectedLine
	if sel == nil || short.contextOffset != *sel || short.contextOffset == 0 {
		t.Fatalf("constrained viewport down scroll: offset=%d selectedLine=%v", short.contextOffset, sel)
	}
	if !(&short).updateBinaryChoiceKey(keyCode(tea.KeyUp).Key(), &short.platformConfirmationSelection) {
		t.Fatal("expected Up to be handled")
	}
	sel = short.contextPresentation().selectedLine
	if sel == nil || short.contextOffset != *sel {
		t.Fatalf("constrained viewport up scroll: offset=%d selectedLine=%v", short.contextOffset, sel)
	}
}
