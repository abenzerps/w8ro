package tui

import (
	"context"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/abenzerps/w8ro/internal/config"
)

const (
	platformInspectTimeout    = 3 * time.Second
	platformPlanTimeout       = 2 * time.Second
	platformApplyTimeout      = 15 * time.Second
	platformReinspectTimeout  = 3 * time.Second
	platformActionJoinTimeout = time.Second
)

type PlatformActionExecutor interface {
	InspectPlatformAction(
		context.Context,
		string,
	) (PlatformActionInspection, PlatformActionOutcome)
	PlanPlatformAction(
		context.Context,
		PlatformActionInspection,
		PlatformAction,
	) (PlatformActionPlan, PlatformActionOutcome)
	ApplyPlatformAction(
		context.Context,
		PlatformActionPlan,
	) PlatformActionOutcome
}

type PlatformActionInspection interface {
	PlatformInspectionRow() PlatformRow
}

type PlatformActionPlan interface {
	PlatformPlanSummary() PlatformPlanSummary
}

type PlatformAction uint8

const (
	PlatformActionSetup PlatformAction = iota + 1
	PlatformActionRepair
	PlatformActionRemove
	PlatformActionRetry
	PlatformActionDiagnostics
)

type PlatformActionOutcome uint8

const (
	PlatformActionReady PlatformActionOutcome = iota + 1
	PlatformActionChanged
	PlatformActionNoOp
	PlatformActionCancelled
	PlatformActionStale
	PlatformActionInvalid
	PlatformActionTooLarge
	PlatformActionUnavailable
	PlatformActionUnsupported
	PlatformActionVerificationFailed
	PlatformActionUncertain
	PlatformActionPartialMutation
	PlatformActionHomeMissing
	PlatformActionHomeUnsafe
	PlatformActionValidationUnavailable
)

type PlatformPlanDisposition uint8

const (
	PlatformPlanChangeRequired PlatformPlanDisposition = iota + 1
	PlatformPlanNoChange
)

type PlatformEndpointOperation uint8

const (
	PlatformEndpointEnsure PlatformEndpointOperation = iota + 1
	PlatformEndpointRemove
)

type PlatformCredentialIntent uint8

const (
	PlatformCredentialEnsure PlatformCredentialIntent = iota + 1
	PlatformCredentialRemove
)

type PlatformPlanSummary struct {
	MakeConfigPrivate bool
	Disposition       PlatformPlanDisposition
	Endpoint          PlatformEndpointOperation
	Credential        PlatformCredentialIntent
}

func (summary PlatformPlanSummary) valid() bool {
	switch summary.Endpoint {
	case PlatformEndpointEnsure:
		return summary.Disposition == PlatformPlanChangeRequired &&
			summary.Credential == PlatformCredentialEnsure
	case PlatformEndpointRemove:
		if summary.Credential != PlatformCredentialRemove {
			return false
		}
		return summary.Disposition == PlatformPlanChangeRequired ||
			summary.Disposition == PlatformPlanNoChange
	default:
		return false
	}
}

type platformFlowState uint8

const (
	platformFlowDetail platformFlowState = iota
	platformFlowInspecting
	platformFlowPlanning
	platformFlowPlan
	platformFlowConfirmation
	platformFlowApplying
	platformFlowReinspecting
	platformFlowResult
)

type platformActionItem struct {
	action PlatformAction
	label  string
}

type platformInspectionMessage struct {
	inspection PlatformActionInspection
	outcome    PlatformActionOutcome
	final      bool
}

type platformPlanMessage struct {
	plan    PlatformActionPlan
	outcome PlatformActionOutcome
}

type platformApplyMessage struct {
	outcome PlatformActionOutcome
}

func startPlatformInspection(
	executor PlatformActionExecutor,
	platformID string,
	timeout time.Duration,
	final bool,
) (tea.Cmd, context.CancelFunc, <-chan struct{}) {
	return startPlatformInspectionWithRuntime(executor, platformID, timeout, final, nil)
}

func startPlatformInspectionWithRuntime(
	executor PlatformActionExecutor,
	platformID string,
	timeout time.Duration,
	final bool,
	runtime *actionRuntime,
) (tea.Cmd, context.CancelFunc, <-chan struct{}) {
	fallback := func() tea.Msg {
		return platformInspectionMessage{
			outcome: PlatformActionUnavailable,
			final:   final,
		}
	}
	return startPlatformCommandWithRuntime(timeout, runtime, fallback, func(ctx context.Context) tea.Msg {
		if nilInterface(executor) || !validSystemText(platformID) {
			return fallback()
		}
		inspection, outcome := executor.InspectPlatformAction(ctx, platformID)
		if outcome != PlatformActionReady ||
			nilInterface(inspection) ||
			!inspection.PlatformInspectionRow().valid() {
			inspection = nil
			if !validPlatformActionOutcome(outcome) {
				outcome = PlatformActionUnavailable
			}
		}
		return platformInspectionMessage{
			inspection: inspection,
			outcome:    outcome,
			final:      final,
		}
	})
}

func startPlatformPlan(
	executor PlatformActionExecutor,
	inspection PlatformActionInspection,
	action PlatformAction,
	timeout time.Duration,
) (tea.Cmd, context.CancelFunc, <-chan struct{}) {
	return startPlatformPlanWithRuntime(executor, inspection, action, timeout, nil)
}

func startPlatformPlanWithRuntime(
	executor PlatformActionExecutor,
	inspection PlatformActionInspection,
	action PlatformAction,
	timeout time.Duration,
	runtime *actionRuntime,
) (tea.Cmd, context.CancelFunc, <-chan struct{}) {
	fallback := func() tea.Msg {
		return platformPlanMessage{
			outcome: PlatformActionUnavailable,
		}
	}
	return startPlatformCommandWithRuntime(timeout, runtime, fallback, func(ctx context.Context) tea.Msg {
		if nilInterface(executor) || nilInterface(inspection) ||
			!isMutatingPlatformAction(action) {
			return fallback()
		}
		plan, outcome := executor.PlanPlatformAction(
			ctx,
			inspection,
			action,
		)
		// Ready with a nil or invalid plan is never accepted: the outcome
		// degrades to unavailable. Non-Ready outcomes stay truthful.
		if outcome != PlatformActionReady {
			return platformPlanMessage{plan: nil, outcome: outcome}
		}
		if nilInterface(plan) || !plan.PlatformPlanSummary().valid() {
			return platformPlanMessage{
				plan:    nil,
				outcome: PlatformActionUnavailable,
			}
		}
		// The requested action must bind to the plan endpoint: Setup/Repair
		// only accept Ensure plans, Remove only Remove plans. A mismatched
		// plan never stays Ready.
		summary := plan.PlatformPlanSummary()
		if (action == PlatformActionRemove) != (summary.Endpoint == PlatformEndpointRemove) {
			return platformPlanMessage{
				outcome: PlatformActionUnavailable,
			}
		}
		return platformPlanMessage{plan: plan, outcome: outcome}
	})
}

func startPlatformApply(
	executor PlatformActionExecutor,
	plan PlatformActionPlan,
	timeout time.Duration,
) (tea.Cmd, context.CancelFunc, <-chan struct{}) {
	return startPlatformApplyWithRuntime(executor, plan, timeout, nil)
}

func startPlatformApplyWithRuntime(
	executor PlatformActionExecutor,
	plan PlatformActionPlan,
	timeout time.Duration,
	runtime *actionRuntime,
) (tea.Cmd, context.CancelFunc, <-chan struct{}) {
	fallback := func() tea.Msg {
		return platformApplyMessage{
			outcome: PlatformActionUnavailable,
		}
	}
	return startPlatformCommandWithRuntime(timeout, runtime, fallback, func(ctx context.Context) tea.Msg {
		if nilInterface(executor) || nilInterface(plan) ||
			!plan.PlatformPlanSummary().valid() {
			return fallback()
		}
		outcome := executor.ApplyPlatformAction(ctx, plan)
		if !validPlatformActionOutcome(outcome) ||
			outcome == PlatformActionReady ||
			outcome == PlatformActionCancelled {
			outcome = PlatformActionUnavailable
		}
		// A NoChange plan only accepts a NoOp outcome; an invalid success
		// outcome degrades to unavailable.
		summary := plan.PlatformPlanSummary()
		if (outcome == PlatformActionChanged || outcome == PlatformActionNoOp) &&
			summary.Disposition == PlatformPlanNoChange &&
			outcome != PlatformActionNoOp {
			outcome = PlatformActionUnavailable
		}
		return platformApplyMessage{outcome: outcome}
	})
}

func startPlatformCommand(
	timeout time.Duration,
	fallback func() tea.Msg,
	run func(context.Context) tea.Msg,
) (tea.Cmd, context.CancelFunc, <-chan struct{}) {
	return startPlatformCommandWithRuntime(timeout, nil, fallback, run)
}

func startPlatformCommandWithRuntime(
	timeout time.Duration,
	runtime *actionRuntime,
	fallback func() tea.Msg,
	run func(context.Context) tea.Msg,
) (tea.Cmd, context.CancelFunc, <-chan struct{}) {
	done := make(chan struct{})
	if timeout <= 0 || run == nil {
		cmd := wrapActionCommand(runtime, nil, done, func() tea.Msg {
			if fallback != nil {
				return fallback()
			}
			return platformApplyMessage{
				outcome: PlatformActionUnavailable,
			}
		})
		return cmd, nil, done
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	cmd := wrapActionCommand(runtime, cancel, done, func() tea.Msg {
		return run(ctx)
	})
	return cmd, cancel, done
}

func platformActions(row PlatformRow) []platformActionItem {
	actions := platformBaseActions(row)
	allowed := actions[:0]
	for _, item := range actions {
		if (item.action == PlatformActionSetup || item.action == PlatformActionRepair) && row.ConnectedActionReason != "" ||
			item.action == PlatformActionRemove && row.DisconnectedActionReason != "" {
			continue
		}
		allowed = append(allowed, item)
	}
	if len(allowed) == 0 {
		return []platformActionItem{{action: PlatformActionDiagnostics, label: "Diagnostics"}}
	}
	return allowed
}

func platformBaseActions(row PlatformRow) []platformActionItem {
	if row.ConnectionIssue == "config_unsafe" {
		return []platformActionItem{{action: PlatformActionDiagnostics, label: "Diagnostics"}}
	}
	if row.Inspection == PlatformInspectionUnavailable {
		return []platformActionItem{
			{action: PlatformActionRetry, label: "Retry"},
			{action: PlatformActionDiagnostics, label: "Diagnostics"},
		}
	}
	switch row.Endpoint {
	case PlatformEndpointAbsent:
		return []platformActionItem{
			{action: PlatformActionSetup, label: "Setup"},
		}
	case PlatformEndpointVisible:
		if row.ModelList == "pending" || row.ModelList == "action_required" {
			return []platformActionItem{
				{action: PlatformActionRepair, label: "Repair"},
				{action: PlatformActionRemove, label: "Remove"},
			}
		}
		return []platformActionItem{
			{action: PlatformActionRemove, label: "Remove"},
		}
	case PlatformEndpointMisconfigured:
		return []platformActionItem{
			{action: PlatformActionRepair, label: "Repair"},
			{action: PlatformActionRemove, label: "Remove"},
		}
	default:
		return nil
	}
}

func platformActionItemFor(action PlatformAction) platformActionItem {
	switch action {
	case PlatformActionSetup:
		return platformActionItem{action: action, label: "Setup"}
	case PlatformActionRepair:
		return platformActionItem{action: action, label: "Repair"}
	case PlatformActionRemove:
		return platformActionItem{action: action, label: "Remove"}
	case PlatformActionRetry:
		return platformActionItem{action: action, label: "Retry"}
	case PlatformActionDiagnostics:
		return platformActionItem{action: action, label: "Diagnostics"}
	default:
		return platformActionItem{}
	}
}

func isMutatingPlatformAction(action PlatformAction) bool {
	switch action {
	case PlatformActionSetup,
		PlatformActionRepair,
		PlatformActionRemove:
		return true
	default:
		return false
	}
}

func validPlatformActionOutcome(outcome PlatformActionOutcome) bool {
	switch outcome {
	case PlatformActionReady,
		PlatformActionChanged,
		PlatformActionNoOp,
		PlatformActionCancelled,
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
		PlatformActionValidationUnavailable:
		return true
	default:
		return false
	}
}

func safePlatformOutcome(outcome PlatformActionOutcome) PlatformActionOutcome {
	if !validPlatformActionOutcome(outcome) ||
		outcome == PlatformActionReady ||
		outcome == PlatformActionCancelled {
		return PlatformActionUnavailable
	}
	return outcome
}

func platformPlanPresentation(
	row PlatformRow,
	action platformActionItem,
	plan PlatformActionPlan,
) contextPresentation {
	if nilInterface(plan) || !plan.PlatformPlanSummary().valid() {
		return contextPresentation{
			title: "Review Platform Plan",
			lines: []string{"Platform plan could not be read."},
		}
	}
	summary := plan.PlatformPlanSummary()
	lines := []string{
		"Platform: " + row.DisplayName,
		"Change: " + platformActionPlan(action.action),
		"Plan status: " + platformPlanDispositionText(summary.Disposition),
		"Endpoint: " + platformEndpointOperationText(summary.Endpoint),
		"Platform credential: " +
			platformCredentialIntentText(summary.Credential),
	}
	if summary.MakeConfigPrivate {
		lines = append(lines, "Make the config file private to you (0600).")
	}
	return contextPresentation{
		title: "Review Platform Plan",
		lines: lines,
	}
}

func platformConfirmationPresentation(
	row PlatformRow,
	action platformActionItem,
	selection int,
) contextPresentation {
	return confirmationPresentation(
		"Confirm Platform Change",
		[]string{
			"Platform: " + row.DisplayName,
			"Confirm: " + platformActionPlan(action.action),
		},
		selection,
	)
}

func platformProgressPresentation(
	flow platformFlowState,
	action platformActionItem,
) contextPresentation {
	text := "Preparing platform change…"
	switch flow {
	case platformFlowInspecting:
		text = "Inspecting current platform status…"
	case platformFlowPlanning:
		text = "Preparing a safe platform plan…"
	case platformFlowApplying:
		text = "Applying " + action.label + "…"
	case platformFlowReinspecting:
		text = "Inspecting the resulting platform status…"
	}
	return contextPresentation{
		title: "Platform Change",
		lines: []string{text},
	}
}

func platformResultPresentation(
	outcome PlatformActionOutcome,
	row PlatformRow,
) contextPresentation {
	lines := []string{platformActionOutcomeText(outcome)}
	statuses := map[int]semanticStatus{}
	if row.valid() {
		if row.Inspection == PlatformInspectionUnavailable {
			lines = append(lines, "Current status could not be read.")
			statuses[1] = statusError
		} else {
			endpointLine := len(lines)
			lines = append(
				lines,
				"Current endpoint: "+platformEndpointText(row.Endpoint),
			)
			statuses[endpointLine] = platformSemanticStatus(row)
		}
	}
	return contextPresentation{
		title:        "Platform Change",
		lines:        lines,
		lineStatuses: statuses,
	}
}

func platformActionPlan(action PlatformAction) string {
	switch action {
	case PlatformActionSetup:
		return "Set up the " + config.PlatformConnectionName + " endpoint."
	case PlatformActionRepair:
		return "Repair the " + config.PlatformConnectionName + " endpoint."
	case PlatformActionRemove:
		return "Remove the " + config.PlatformConnectionName + " endpoint."
	default:
		return "No platform change."
	}
}

func platformPlanDispositionText(value PlatformPlanDisposition) string {
	if value == PlatformPlanNoChange {
		return "No change required"
	}
	return "Change required"
}

func platformEndpointOperationText(value PlatformEndpointOperation) string {
	if value == PlatformEndpointRemove {
		return "Remove the " + config.PlatformConnectionName + " endpoint"
	}
	return "Ensure the " + config.PlatformConnectionName + " endpoint"
}

func platformCredentialIntentText(value PlatformCredentialIntent) string {
	if value == PlatformCredentialRemove {
		return "Remove after endpoint removal"
	}
	return "Ensure a platform-scoped credential"
}

func platformActionOutcomeText(outcome PlatformActionOutcome) string {
	switch outcome {
	case PlatformActionChanged:
		return "Platform change completed."
	case PlatformActionNoOp:
		return "No platform change was required."
	case PlatformActionCancelled:
		return "Platform change cancelled."
	case PlatformActionStale:
		return "Platform configuration changed after planning. Review a new plan before retrying."
	case PlatformActionInvalid:
		return "Platform change was rejected as invalid."
	case PlatformActionTooLarge:
		return "Platform configuration is too large to inspect safely."
	case PlatformActionUnsupported:
		return "Platform configuration is unsupported."
	case PlatformActionVerificationFailed:
		return "Platform change could not be verified."
	case PlatformActionUncertain:
		return "Platform change outcome is uncertain."
	case PlatformActionPartialMutation:
		return "Platform update partially completed; retry the requested action."
	case PlatformActionHomeMissing:
		return "Platform configuration directory is missing. Initialize the platform with its supported setup flow, then retry."
	case PlatformActionHomeUnsafe:
		return "Platform configuration directory is unsafe. It must be a real directory owned by the current user with mode 0700."
	case PlatformActionValidationUnavailable:
		return "Platform validation unavailable. Install a supported platform CLI on PATH."
	default:
		return "Platform change is unavailable."
	}
}

func (current model) updatePlatformInspection(message platformInspectionMessage) (tea.Model, tea.Cmd) {
	initial := current.screen == screenPlatformDetail &&
		current.platformFlow == platformFlowInspecting &&
		!message.final
	final := current.screen == screenPlatformDetail &&
		current.platformFlow == platformFlowReinspecting &&
		message.final
	if !initial && !final {
		return current, nil
	}
	current.clearPlatformCommandOwnership()
	row, selected := current.selectedPlatformRow()
	if !selected {
		current.clearPlatformActionValues()
		current.platformPendingOutcome = PlatformActionUnavailable
		current.platformFlow = platformFlowResult
		return current.normalized(), nil
	}
	if message.outcome == PlatformActionReady &&
		!nilInterface(message.inspection) {
		inspectedRow := message.inspection.PlatformInspectionRow()
		if inspectedRow.valid() &&
			inspectedRow.hasSameIdentity(row) {
			current.platforms.rows[current.platformSelection] = inspectedRow
			if final {
				current.platformInspection = nil
				current.platformPlan = nil
				current.platformFlow = platformFlowResult
				current.contextOffset = 0
				return current.normalized(), nil
			}
			current.platformInspection = message.inspection
			current.platformFlow = platformFlowPlanning
			command, cancel, done := startPlatformPlanWithRuntime(
				current.header.PlatformActions,
				current.platformInspection,
				current.platformPendingAction,
				platformPlanTimeout,
				current.actionRuntime,
			)
			current.setPlatformCommandOwnership(cancel, done)
			current.contextOffset = 0
			return current.normalized(), command
		}
	}
	current.platforms.rows[current.platformSelection] =
		row.unavailableInspection()
	current.platformInspection = nil
	current.platformPlan = nil
	if !final {
		current.platformPendingOutcome = safePlatformOutcome(message.outcome)
	}
	current.platformFlow = platformFlowResult
	current.contextOffset = 0
	return current.normalized(), nil
}

func (current model) updatePlatformPlan(message platformPlanMessage) (tea.Model, tea.Cmd) {
	if current.screen != screenPlatformDetail ||
		current.platformFlow != platformFlowPlanning {
		return current, nil
	}
	current.clearPlatformCommandOwnership()
	current.platformInspection = nil
	if message.outcome != PlatformActionReady ||
		nilInterface(message.plan) ||
		!message.plan.PlatformPlanSummary().valid() {
		current.platformPlan = nil
		current.platformPendingOutcome = safePlatformOutcome(message.outcome)
		current.platformFlow = platformFlowResult
		current.contextOffset = 0
		return current.normalized(), nil
	}
	current.platformPlan = message.plan
	current.platformFlow = platformFlowPlan
	current.contextOffset = 0
	return current.normalized(), nil
}

func (current model) updatePlatformApply(message platformApplyMessage) (tea.Model, tea.Cmd) {
	if current.screen != screenPlatformDetail ||
		current.platformFlow != platformFlowApplying {
		return current, nil
	}
	current.clearPlatformCommandOwnership()
	current.platformPendingOutcome = safePlatformOutcome(message.outcome)
	current.platformPlan = nil
	current.platformInspection = nil
	row, ok := current.selectedPlatformRow()
	if !ok {
		current.platformFlow = platformFlowResult
		return current.normalized(), nil
	}
	current.platformFlow = platformFlowReinspecting
	command, cancel, done := startPlatformInspectionWithRuntime(
		current.header.PlatformActions,
		row.identifier(),
		platformReinspectTimeout,
		true,
		current.actionRuntime,
	)
	current.setPlatformCommandOwnership(cancel, done)
	current.contextOffset = 0
	return current.normalized(), command
}

func (current model) updatePlatformDetailEnterKey(message tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	row, ok := current.selectedPlatformRow()
	if !ok {
		return current, nil
	}
	actions := platformActions(row)
	switch current.platformFlow {
	case platformFlowDetail:
		if current.platformActionSelection < 0 ||
			current.platformActionSelection >= len(actions) {
			return current, nil
		}
		action := actions[current.platformActionSelection]
		switch action.action {
		case PlatformActionRetry:
			current.platforms = platformsFact{state: platformsLoading}
			current.platformsRequest++
			current.platformActionSelection = 0
			current.contextOffset = 0
			return current.normalized(), loadPlatformsWithRequest(
				current.header.Platforms,
				platformReadTimeout,
				current.platformsRequest,
			)
		case PlatformActionDiagnostics:
			current.screen = screenSystemDetail
			current.systemSelection = int(systemDiagnostics)
			current.diagnostics = diagnosticsFact{state: systemLoading}
			current.diagnosticsRequest++
			current.contextOffset = 0
			return current.normalized(), loadDiagnosticsWithRequest(
				current.header.Diagnostics,
				diagnosticsReadTimeout,
				current.diagnosticsRequest,
			)
		default:
			if !isMutatingPlatformAction(action.action) {
				return current, nil
			}
			current.clearPlatformActionValues()
			current.platformPendingAction = action.action
			current.platformFlow = platformFlowInspecting
			command, cancel, done := startPlatformInspectionWithRuntime(
				current.header.PlatformActions,
				row.identifier(),
				platformInspectTimeout,
				false,
				current.actionRuntime,
			)
			current.setPlatformCommandOwnership(cancel, done)
			current.contextOffset = 0
			return current.normalized(), command
		}
	case platformFlowPlan:
		current.platformConfirmationSelection = 0
		current.platformFlow = platformFlowConfirmation
	case platformFlowConfirmation:
		if current.platformConfirmationSelection == 0 {
			current.platformPlan = nil
			current.platformInspection = nil
			current.platformPendingOutcome = PlatformActionCancelled
			current.platformFlow = platformFlowResult
			break
		}
		if nilInterface(current.platformPlan) {
			current.platformPendingOutcome = PlatformActionUnavailable
			current.platformFlow = platformFlowResult
			break
		}
		current.platformFlow = platformFlowApplying
		current.platformPendingOutcome = 0
		command, cancel, done := startPlatformApplyWithRuntime(
			current.header.PlatformActions,
			current.platformPlan,
			platformApplyTimeout,
			current.actionRuntime,
		)
		current.setPlatformCommandOwnership(cancel, done)
		current.contextOffset = 0
		return current.normalized(), command
	case platformFlowResult:
		current.platformPlan = nil
		current.platformInspection = nil
		current.platformPendingAction = 0
		current.platformPendingOutcome = 0
		current.platformActionSelection = 0
		current.platformFlow = platformFlowDetail
	default:
		return current, nil
	}
	current.contextOffset = 0
	return current.normalized(), nil
}

func (current model) updatePlatformDetailKey(message tea.KeyPressMsg) (tea.Model, tea.Cmd, bool) {
	key := message.Key()
	switch current.platformFlow {
	case platformFlowDetail:
		row, ok := current.selectedPlatformRow()
		if !ok {
			return current, nil, true
		}
		actions := platformActions(row)
		if len(actions) == 0 {
			return current, nil, true
		}
		before := current.platformActionSelection
		switch {
		case key.Code == tea.KeyUp || key.Text == "w":
			current.platformActionSelection--
		case key.Code == tea.KeyDown || key.Text == "s":
			current.platformActionSelection++
		default:
			return current, nil, true
		}
		current.platformActionSelection = clamp(
			current.platformActionSelection,
			0,
			len(actions)-1,
		)
		if current.platformActionSelection != before {
			current.ensurePlatformActionVisible()
		}
		return current.normalized(), nil, true
	case platformFlowConfirmation:
		if !(&current).updateBinaryChoiceKey(key, &current.platformConfirmationSelection) {
			return current, nil, true
		}
		return current.normalized(), nil, true
	}
	return current, nil, false
}

func (current model) platformDetailContextPresentation() contextPresentation {
	row, ok := current.selectedPlatformRow()
	if !ok || current.platformFlow == platformFlowDetail {
		return platformDetailPresentation(
			current.platforms,
			current.platformSelection,
			current.platformActionSelection,
		)
	}
	pending := platformActionItemFor(current.platformPendingAction)
	switch current.platformFlow {
	case platformFlowPlan:
		return platformPlanPresentation(
			row,
			pending,
			current.platformPlan,
		)
	case platformFlowConfirmation:
		return platformConfirmationPresentation(
			row,
			pending,
			current.platformConfirmationSelection,
		)
	case platformFlowResult:
		return platformResultPresentation(
			current.platformPendingOutcome,
			row,
		)
	default:
		return platformProgressPresentation(
			current.platformFlow,
			pending,
		)
	}
}

func (current model) platformCommandKeyHints() []keyHint {
	return []keyHint{{
		key:            "ctrl+c",
		action:         "Interrupt",
		helpAction:     "Interrupt",
		footerMustShow: true,
	}}
}

func (current model) platformFlowKeyHints() []keyHint {
	phase := actionFlowHintDefault
	switch current.platformFlow {
	case platformFlowPlan:
		phase = actionFlowHintPlan
	case platformFlowConfirmation:
		phase = actionFlowHintConfirmation
	case platformFlowResult:
		phase = actionFlowHintResult
	}
	return current.actionFlowKeyHints(phase, "platform details", "platform list")
}

func (current model) platformDetailKeyHints(hints []keyHint) []keyHint {
	row, ok := current.selectedPlatformRow()
	if ok {
		actions := platformActions(row)
		if len(actions) > 0 {
			selected := clamp(current.platformActionSelection, 0, len(actions)-1)
			action := "Review"
			helpAction := "Review the selected platform change"
			if !isMutatingPlatformAction(
				actions[selected].action,
			) {
				action = "Run"
				helpAction = "Run the selected read-only action"
			}
			hints = append(hints, keyHint{
				key:        "Enter",
				action:     action,
				helpAction: helpAction,
			})
			if len(actions) > 1 {
				hints = append(hints,
					keyHint{
						key:        "↑/w",
						action:     "Up",
						helpKeys:   []string{"↑", "w"},
						helpAction: "Select the previous platform action",
					},
					keyHint{
						key:        "↓/s",
						action:     "Down",
						helpKeys:   []string{"↓", "s"},
						helpAction: "Select the next platform action",
					},
				)
			}
		}
	}
	return hints
}
