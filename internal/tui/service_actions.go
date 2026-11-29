package tui

import (
	"context"
	"time"

	tea "charm.land/bubbletea/v2"
)

const (
	serviceInstallTimeout    = 30 * time.Second
	serviceStartTimeout      = 15 * time.Second
	serviceStopTimeout       = 15 * time.Second
	serviceRestartTimeout    = 30 * time.Second
	serviceUninstallTimeout  = 30 * time.Second
	serviceActionJoinTimeout = time.Second
)

type ServiceActionExecutor interface {
	ExecuteServiceAction(context.Context, ServiceAction) ServiceActionOutcome
}

type ServiceAction uint8

const (
	ServiceActionInstall ServiceAction = iota + 1
	ServiceActionStart
	ServiceActionStop
	ServiceActionRestart
	ServiceActionUninstall
	ServiceActionRetry
	ServiceActionDiagnostics
)

type ServiceActionOutcome uint8

const (
	ServiceActionInstalled ServiceActionOutcome = iota + 1
	ServiceActionAlreadyInstalled
	ServiceActionStarted
	ServiceActionAlreadyRunning
	ServiceActionStopped
	ServiceActionAlreadyStopped
	ServiceActionRestarted
	ServiceActionUninstalled
	ServiceActionAlreadyUninstalled
	ServiceActionInvalid
	ServiceActionUnsupported
	ServiceActionUnavailable
	ServiceActionConflict
	ServiceActionCommandFailed
	ServiceActionUncertain
	ServiceActionCancelled
	ServiceActionBusy
)

type serviceFlowState uint8

const (
	serviceFlowDetail serviceFlowState = iota
	serviceFlowPlan
	serviceFlowConfirmation
	serviceFlowApplying
	serviceFlowResult
)

type serviceActionItem struct {
	action ServiceAction
	label  string
}

type serviceActionMessage struct {
	action  ServiceAction
	outcome ServiceActionOutcome
}

func startServiceAction(
	executor ServiceActionExecutor,
	action ServiceAction,
	timeout time.Duration,
) (tea.Cmd, context.CancelFunc, <-chan struct{}) {
	return startServiceActionWithRuntime(executor, action, timeout, nil)
}

func startServiceActionWithRuntime(
	executor ServiceActionExecutor,
	action ServiceAction,
	timeout time.Duration,
	runtime *actionRuntime,
) (tea.Cmd, context.CancelFunc, <-chan struct{}) {
	done := make(chan struct{})
	if nilInterface(executor) || !isMutatingServiceAction(action) ||
		timeout <= 0 {
		cmd := wrapActionCommand(runtime, nil, done, func() tea.Msg {
			return serviceActionMessage{
				action:  action,
				outcome: ServiceActionUnavailable,
			}
		})
		return cmd, nil, done
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	cmd := wrapActionCommand(runtime, cancel, done, func() tea.Msg {
		outcome := executor.ExecuteServiceAction(ctx, action)
		if !validExecutedServiceActionOutcome(outcome) {
			outcome = ServiceActionUnavailable
		}
		return serviceActionMessage{action: action, outcome: outcome}
	})
	return cmd, cancel, done
}

func serviceActions(fact serviceFact) []serviceActionItem {
	if fact.state == factUnknown {
		return []serviceActionItem{
			{action: ServiceActionRetry, label: "Retry"},
			{action: ServiceActionDiagnostics, label: "Diagnostics"},
		}
	}
	if fact.state != factReady {
		return nil
	}
	switch fact.status {
	case ServiceStatusNotInstalled:
		return []serviceActionItem{
			{action: ServiceActionInstall, label: "Install"},
		}
	case ServiceStatusInstalledNotRunning,
		ServiceStatusInstalledNotLoaded:
		return []serviceActionItem{
			{action: ServiceActionStart, label: "Start"},
			{action: ServiceActionUninstall, label: "Uninstall"},
		}
	case ServiceStatusRunning:
		return []serviceActionItem{
			{action: ServiceActionStop, label: "Stop"},
			{action: ServiceActionRestart, label: "Restart"},
			{action: ServiceActionUninstall, label: "Uninstall"},
		}
	default:
		return nil
	}
}

func serviceActionItemFor(action ServiceAction) serviceActionItem {
	switch action {
	case ServiceActionInstall:
		return serviceActionItem{action: action, label: "Install"}
	case ServiceActionStart:
		return serviceActionItem{action: action, label: "Start"}
	case ServiceActionStop:
		return serviceActionItem{action: action, label: "Stop"}
	case ServiceActionRestart:
		return serviceActionItem{action: action, label: "Restart"}
	case ServiceActionUninstall:
		return serviceActionItem{action: action, label: "Uninstall"}
	case ServiceActionRetry:
		return serviceActionItem{action: action, label: "Retry"}
	case ServiceActionDiagnostics:
		return serviceActionItem{action: action, label: "Diagnostics"}
	default:
		return serviceActionItem{}
	}
}

func serviceActionTimeoutFor(action ServiceAction) time.Duration {
	switch action {
	case ServiceActionInstall:
		return serviceInstallTimeout
	case ServiceActionStart:
		return serviceStartTimeout
	case ServiceActionStop:
		return serviceStopTimeout
	case ServiceActionRestart:
		return serviceRestartTimeout
	case ServiceActionUninstall:
		return serviceUninstallTimeout
	default:
		return 0
	}
}

func isMutatingServiceAction(action ServiceAction) bool {
	switch action {
	case ServiceActionInstall,
		ServiceActionStart,
		ServiceActionStop,
		ServiceActionRestart,
		ServiceActionUninstall:
		return true
	default:
		return false
	}
}

func validServiceActionOutcome(outcome ServiceActionOutcome) bool {
	switch outcome {
	case ServiceActionInstalled,
		ServiceActionAlreadyInstalled,
		ServiceActionStarted,
		ServiceActionAlreadyRunning,
		ServiceActionStopped,
		ServiceActionAlreadyStopped,
		ServiceActionRestarted,
		ServiceActionUninstalled,
		ServiceActionAlreadyUninstalled,
		ServiceActionInvalid,
		ServiceActionUnsupported,
		ServiceActionUnavailable,
		ServiceActionBusy,
		ServiceActionConflict,
		ServiceActionCommandFailed,
		ServiceActionUncertain,
		ServiceActionCancelled:
		return true
	default:
		return false
	}
}

func validExecutedServiceActionOutcome(outcome ServiceActionOutcome) bool {
	return outcome != ServiceActionCancelled &&
		validServiceActionOutcome(outcome)
}

func servicePlanPresentation(action serviceActionItem) contextPresentation {
	lines := []string{"Change: " + serviceActionPlan(action.action)}
	if action.action == ServiceActionUninstall {
		lines = append(lines,
			"Only the background service will be removed.",
			"Accounts, API keys and platform settings are kept.",
		)
	}
	return contextPresentation{
		title: "Review Service Plan",
		lines: lines,
	}
}

func serviceConfirmationPresentation(
	action serviceActionItem,
	selection int,
) contextPresentation {
	return confirmationPresentation(
		"Confirm Service Change",
		[]string{
			"Confirm: " + serviceActionPlan(action.action),
		},
		selection,
	)
}

func serviceApplyingPresentation(action serviceActionItem) contextPresentation {
	return contextPresentation{
		title: "Applying Service Change",
		lines: []string{"Applying " + action.label + "…"},
	}
}

func serviceResultPresentation(
	outcome ServiceActionOutcome,
	fact serviceFact,
) contextPresentation {
	lines := []string{serviceActionOutcomeText(outcome)}
	kind, text := serviceFactPresentation(fact)
	switch fact.state {
	case factReady:
		lines = append(lines, "Current status: "+text)
	case factUnknown:
		lines = append(lines, "Current status could not be read.")
	case factLoading:
		lines = append(lines, "Refreshing current status…")
	}
	return contextPresentation{
		title:        "Service Change",
		lines:        lines,
		lineStatuses: map[int]semanticStatus{1: kind},
	}
}

func serviceActionPlan(action ServiceAction) string {
	switch action {
	case ServiceActionInstall:
		return "Install the background service."
	case ServiceActionStart:
		return "Start the background service."
	case ServiceActionStop:
		return "Stop the background service."
	case ServiceActionRestart:
		return "Restart the background service."
	case ServiceActionUninstall:
		return "Uninstall the background service."
	default:
		return "No service change."
	}
}

func serviceActionOutcomeText(outcome ServiceActionOutcome) string {
	switch outcome {
	case ServiceActionInstalled:
		return "Service installation completed."
	case ServiceActionAlreadyInstalled:
		return "Service was already installed."
	case ServiceActionStarted:
		return "Service start completed."
	case ServiceActionAlreadyRunning:
		return "Service was already running."
	case ServiceActionStopped:
		return "Service stop completed."
	case ServiceActionAlreadyStopped:
		return "Service was already stopped."
	case ServiceActionRestarted:
		return "Service restart completed."
	case ServiceActionUninstalled:
		return "Service uninstall completed."
	case ServiceActionAlreadyUninstalled:
		return "Service was already uninstalled."
	case ServiceActionInvalid:
		return "Service change was rejected as invalid."
	case ServiceActionUnsupported:
		return "Service change is unsupported."
	case ServiceActionBusy:
		return "Service is busy. Wait for the other operation to finish, then retry. (busy)"
	case ServiceActionConflict:
		return "Service change could not complete because local state changed."
	case ServiceActionCommandFailed:
		return "Service change could not be completed."
	case ServiceActionUncertain:
		return "Service change outcome is uncertain."
	case ServiceActionCancelled:
		return "Service change cancelled."
	default:
		return "Service change is unavailable."
	}
}

func (current model) updateServiceAction(message serviceActionMessage) (tea.Model, tea.Cmd) {
	if current.screen != screenService ||
		current.serviceFlow != serviceFlowApplying ||
		current.serviceRefreshPending ||
		message.action != current.servicePendingAction {
		current.actionRuntime.cleanCompleted()
		return current, nil
	}
	current.serviceActionCancel = nil
	current.serviceActionDone = nil
	current.actionRuntime.cleanCompleted()
	current.servicePendingOutcome = message.outcome
	if !validServiceActionOutcome(current.servicePendingOutcome) {
		current.servicePendingOutcome = ServiceActionUnavailable
	}
	current.serviceRefreshPending = true
	current.service = serviceFact{state: factLoading}
	current.serviceFactRequest++
	current.serviceFrame = 0
	current.contextOffset = 0
	return current.normalized(), loadServiceFactWithRequest(
		current.header.Service,
		current.serviceFactRequest,
		headerFactTimeout,
	)
}

func (current model) updateServiceEnterKey(message tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	actions := serviceActions(current.service)
	switch current.serviceFlow {
	case serviceFlowDetail:
		if current.serviceActionSelection < 0 ||
			current.serviceActionSelection >= len(actions) {
			return current, nil
		}
		action := actions[current.serviceActionSelection]
		switch action.action {
		case ServiceActionRetry:
			current.service = serviceFact{state: factLoading}
			current.serviceFactRequest++
			current.serviceFrame = 0
			current.contextOffset = 0
			return current.normalized(), loadServiceFactWithRequest(
				current.header.Service,
				current.serviceFactRequest,
				headerFactTimeout,
			)
		case ServiceActionDiagnostics:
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
			if !isMutatingServiceAction(action.action) {
				return current, nil
			}
			current.servicePendingAction = action.action
			current.serviceFlow = serviceFlowPlan
		}
	case serviceFlowPlan:
		current.serviceConfirmationSelection = 0
		current.serviceFlow = serviceFlowConfirmation
	case serviceFlowConfirmation:
		if current.serviceConfirmationSelection == 0 {
			current.servicePendingOutcome = ServiceActionCancelled
			current.serviceFlow = serviceFlowResult
			break
		}
		current.serviceFlow = serviceFlowApplying
		current.servicePendingOutcome = 0
		current.serviceRefreshPending = false
		current.contextOffset = 0
		command, cancel, done := startServiceActionWithRuntime(
			current.header.ServiceActions,
			current.servicePendingAction,
			serviceActionTimeoutFor(current.servicePendingAction),
			current.actionRuntime,
		)
		current.serviceActionCancel = cancel
		current.serviceActionDone = done
		return current.normalized(), command
	case serviceFlowResult:
		current.serviceFlow = serviceFlowDetail
		current.servicePendingAction = 0
		current.servicePendingOutcome = 0
		current.serviceActionSelection = 0
	default:
		return current, nil
	}
	current.contextOffset = 0
	return current.normalized(), nil
}

func (current model) updateServiceKey(message tea.KeyPressMsg) (tea.Model, tea.Cmd, bool) {
	key := message.Key()
	switch current.serviceFlow {
	case serviceFlowDetail:
		actions := serviceActions(current.service)
		if len(actions) == 0 {
			return current, nil, true
		}
		before := current.serviceActionSelection
		switch {
		case key.Code == tea.KeyUp || key.Text == "w":
			current.serviceActionSelection--
		case key.Code == tea.KeyDown || key.Text == "s":
			current.serviceActionSelection++
		default:
			return current, nil, true
		}
		current.serviceActionSelection = clamp(
			current.serviceActionSelection,
			0,
			len(actions)-1,
		)
		if current.serviceActionSelection != before {
			current.ensureServiceActionVisible()
		}
		return current.normalized(), nil, true
	case serviceFlowConfirmation:
		if !(&current).updateBinaryChoiceKey(key, &current.serviceConfirmationSelection) {
			return current, nil, true
		}
		return current.normalized(), nil, true
	}
	return current, nil, false
}

func (current model) serviceContextPresentation() contextPresentation {
	pending := serviceActionItemFor(current.servicePendingAction)
	switch current.serviceFlow {
	case serviceFlowPlan:
		return servicePlanPresentation(pending)
	case serviceFlowConfirmation:
		return serviceConfirmationPresentation(
			pending,
			current.serviceConfirmationSelection,
		)
	case serviceFlowApplying:
		return serviceApplyingPresentation(pending)
	case serviceFlowResult:
		return serviceResultPresentation(
			current.servicePendingOutcome,
			current.service,
		)
	default:
		return servicePresentation(
			current.service,
			current.serviceActionSelection,
		)
	}
}

func (current model) serviceApplyingKeyHints() []keyHint {
	return []keyHint{{
		key:            "ctrl+c",
		action:         "Interrupt",
		helpAction:     "Interrupt",
		footerMustShow: true,
	}}
}

func (current model) serviceFlowKeyHints() []keyHint {
	phase := actionFlowHintDefault
	switch current.serviceFlow {
	case serviceFlowPlan:
		phase = actionFlowHintPlan
	case serviceFlowConfirmation:
		phase = actionFlowHintConfirmation
	case serviceFlowResult:
		phase = actionFlowHintResult
	}
	return current.actionFlowKeyHints(phase, "service status", "the main menu")
}

func (current model) serviceDetailKeyHints(hints []keyHint) []keyHint {
	actions := serviceActions(current.service)
	if len(actions) > 0 {
		selected := clamp(current.serviceActionSelection, 0, len(actions)-1)
		action := "Review"
		helpAction := "Review the selected service change"
		if !isMutatingServiceAction(
			actions[selected].action,
		) {
			action = "Run"
			helpAction = "Run the selected read-only action"
		}
		hints = append(hints,
			keyHint{
				key:        "Enter",
				action:     action,
				helpAction: helpAction,
			},
		)
		if len(actions) > 1 {
			hints = append(hints, keyHint{
				key:        "↑/w",
				action:     "Up",
				helpKeys:   []string{"↑", "w"},
				helpAction: "Select the previous service action",
			},
				keyHint{
					key:        "↓/s",
					action:     "Down",
					helpKeys:   []string{"↓", "s"},
					helpAction: "Select the next service action",
				},
			)
		}
	}
	return hints
}
