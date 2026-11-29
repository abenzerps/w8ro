package tui

import (
	"context"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

const accountsReadTimeout = 2 * time.Second
const (
	accountActionTimeout        = 5 * time.Second
	accountRefreshModelsTimeout = 40 * time.Second
)

type AccountsReader interface {
	ReadAccounts(context.Context) ([]AccountRow, error)
}

type AccountRow struct {
	AccountID           string
	DisplayLabel        string
	ProviderID          string
	ProviderDisplayName string
	Kind                string
	Enabled             bool
	Authentication      string
	Setup               string
	ActivationReady     bool
}

func (row AccountRow) valid() bool {
	return validSystemText(row.AccountID) &&
		(row.DisplayLabel == "" || validSystemText(row.DisplayLabel)) &&
		validSystemText(row.ProviderID) &&
		validSystemText(row.Kind) &&
		(row.Authentication == "ready" ||
			row.Authentication == "action_required") &&
		(row.Setup == "ready" || row.Setup == "action_required")
}

type AccountActionExecutor interface {
	ExecuteAccountAction(
		context.Context,
		AccountAction,
		string,
	) AccountActionOutcome
	AccountActionCapabilities() AccountActionCapabilities
}

type AccountActionCapabilities struct {
	RefreshModels                 bool
	RefreshModelsBuildUnavailable bool
}

type AccountAction uint8

const (
	AccountActionEnable AccountAction = iota + 1
	AccountActionDisable
	AccountActionPrefer
	AccountActionReauthenticate
	AccountActionDelete
	AccountActionRefreshModels
)

type AccountActionOutcome uint8

const (
	AccountActionSucceeded AccountActionOutcome = iota + 1
	AccountActionAccountUnavailable
	AccountActionTransient
	AccountActionRuntimeUnavailable
	AccountActionRefreshUnavailable
	AccountActionCompatibilityUpdateRequired
)

type accountsState uint8

const (
	accountsNotLoaded accountsState = iota
	accountsLoading
	accountsReady
	accountsEmpty
	accountsUnavailable
)

type accountsFact struct {
	state accountsState
	rows  []AccountRow
}

type accountsMessage struct {
	requestID uint64
	rows      []AccountRow
	ok        bool
}

type accountActionMessage struct {
	action  AccountAction
	outcome AccountActionOutcome
}

type accountFlowState uint8

const (
	accountFlowDetail accountFlowState = iota
	accountFlowConfirmation
	accountFlowApplying
	accountFlowResult
)

type accountResultState uint8

const (
	accountResultNone accountResultState = iota
	accountResultSuccess
	accountResultCancelled
	accountResultAccountUnavailable
	accountResultTransient
	accountResultRuntimeUnavailable
	accountResultRefreshUnavailable
	accountResultModelsRefreshUnavailable
	accountResultCompatibilityUpdateRequired
)

type accountActionItem struct {
	action AccountAction
	actionPresentationItem
	working bool
}

func loadAccounts(reader AccountsReader, timeout time.Duration) tea.Cmd {
	return loadAccountsWithRequest(reader, timeout, 0)
}

func loadAccountsWithRequest(
	reader AccountsReader,
	timeout time.Duration,
	requestID uint64,
) tea.Cmd {
	return func() tea.Msg {
		rows, ok := loadValidatedRows(
			reader,
			timeout,
			func(ctx context.Context) ([]AccountRow, error) {
				return reader.ReadAccounts(ctx)
			},
		)
		return accountsMessage{requestID: requestID, rows: rows, ok: ok}
	}
}

func executeAccountAction(
	executor AccountActionExecutor,
	action AccountAction,
	accountID string,
	timeout time.Duration,
) tea.Cmd {
	command, _, _ := startAccountAction(executor, action, accountID, timeout)
	return command
}

func startAccountAction(
	executor AccountActionExecutor,
	action AccountAction,
	accountID string,
	timeout time.Duration,
) (tea.Cmd, context.CancelFunc, <-chan struct{}) {
	return startAccountActionWithRuntime(executor, action, accountID, timeout, nil)
}

func startAccountActionWithRuntime(
	executor AccountActionExecutor,
	action AccountAction,
	accountID string,
	timeout time.Duration,
	runtime *actionRuntime,
) (tea.Cmd, context.CancelFunc, <-chan struct{}) {
	done := make(chan struct{})
	if nilInterface(executor) || !validAccountAction(action) ||
		!validSystemText(accountID) || timeout <= 0 {
		cmd := wrapActionCommand(runtime, nil, done, func() tea.Msg {
			return accountActionMessage{
				action:  action,
				outcome: AccountActionAccountUnavailable,
			}
		})
		return cmd, nil, done
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	cmd := wrapActionCommand(runtime, cancel, done, func() tea.Msg {
		outcome := executor.ExecuteAccountAction(ctx, action, accountID)
		if !validAccountActionOutcome(outcome) {
			outcome = AccountActionAccountUnavailable
		}
		return accountActionMessage{action: action, outcome: outcome}
	})
	return cmd, cancel, done
}

func validAccountAction(action AccountAction) bool {
	switch action {
	case AccountActionEnable, AccountActionDisable, AccountActionPrefer,
		AccountActionDelete, AccountActionRefreshModels,
		AccountActionReauthenticate:
		return true
	default:
		return false
	}
}

func accountActionUsesProviderAuthorization(action AccountAction) bool {
	return action == AccountActionReauthenticate
}

func validAccountActionOutcome(outcome AccountActionOutcome) bool {
	switch outcome {
	case AccountActionSucceeded,
		AccountActionAccountUnavailable,
		AccountActionTransient,
		AccountActionRuntimeUnavailable,
		AccountActionRefreshUnavailable, AccountActionCompatibilityUpdateRequired:
		return true
	default:
		return false
	}
}

func accountsListPresentation(
	fact accountsFact,
	selection int,
	width int,
) contextPresentation {
	switch fact.state {
	case accountsLoading:
		return contextPresentation{
			title: "Manage Accounts",
			lines: []string{"Loading accounts…"},
		}
	case accountsEmpty:
		return contextPresentation{
			title: "Manage Accounts",
			lines: []string{"No accounts are configured."},
		}
	case accountsUnavailable:
		return contextPresentation{
			title: "Manage Accounts",
			lines: []string{"Accounts could not be read."},
		}
	case accountsReady:
		statuses := make(map[int]semanticStatus, len(fact.rows))
		warningMarkers := make(map[int]bool)
		baseLines := make([]string, len(fact.rows))
		lineCounts := make(map[string]int, len(fact.rows))
		for index, row := range fact.rows {
			baseLines[index] = accountListText(row, false)
			lineCounts[baseLines[index]]++
		}
		includeAccountIDs := make([]bool, len(fact.rows))
		for index, row := range fact.rows {
			includeAccountIDs[index] = lineCounts[baseLines[index]] > 1
			statuses[index] = statusSuccess
			if !row.Enabled {
				statuses[index] = statusIdle
			} else if row.Authentication == "action_required" || row.Setup == "action_required" {
				statuses[index] = statusWarning
				warningMarkers[index] = true
			}
		}
		lines := accountListLines(fact.rows, includeAccountIDs, width)
		selected := clamp(selection, 0, len(lines)-1)
		return contextPresentation{
			title:              "Manage Accounts",
			lines:              lines,
			selectedLine:       &selected,
			lineStatuses:       statuses,
			lineWarningMarkers: warningMarkers,
		}
	default:
		return contextPresentation{title: "Manage Accounts"}
	}
}

func accountListLines(
	rows []AccountRow,
	includeAccountIDs []bool,
	width int,
) []string {
	fields := make([][]string, len(rows))
	hasLabels := false
	hasAccountIDs := false
	statusWidth := 0
	for index, row := range rows {
		statusWidth = max(statusWidth, lipgloss.Width(layoutSafeText(accountListStatus(row))))
		hasLabels = hasLabels || row.DisplayLabel != ""
		hasAccountIDs = hasAccountIDs ||
			(index < len(includeAccountIDs) && includeAccountIDs[index])
	}
	for index, row := range rows {
		includeAccountID := index < len(includeAccountIDs) && includeAccountIDs[index]
		fields[index] = accountListLayoutFields(row, hasLabels, hasAccountIDs)
		if hasAccountIDs && !includeAccountID {
			fields[index][len(fields[index])-2] = ""
		}
	}
	minimums := accountColumnMinimums(hasLabels, hasAccountIDs, statusWidth)
	if hasAccountIDs {
		// Keep the complete status when the plain selection suffix leaves less
		// room than the usual ID minimum; the ID remains a separate column.
		minimumWidth := 3 * (len(minimums) - 1)
		for _, minimum := range minimums {
			minimumWidth += minimum
		}
		idColumn := len(minimums) - 2
		minimums[idColumn] = max(1, minimums[idColumn]-max(minimumWidth-width, 0))
	}
	return alignedTextRows(
		fields,
		width,
		minimums,
		nil,
	)
}

func accountListLayoutFields(
	row AccountRow,
	includeLabelColumn bool,
	includeAccountIDColumn bool,
) []string {
	fields := make([]string, 0, 5)
	if includeLabelColumn {
		fields = append(fields, row.DisplayLabel)
	}
	fields = append(fields, providerDisplayName(row.ProviderID, row.ProviderDisplayName))
	if includeAccountIDColumn {
		fields = append(fields, row.AccountID)
	}
	return append(fields, accountListStatus(row))
}

func accountColumnMinimums(hasLabel, hasAccountID bool, statusWidth int) []int {
	minimums := make([]int, 0, 5)
	if hasLabel {
		minimums = append(minimums, 1)
	}
	minimums = append(minimums, 1)
	if hasAccountID {
		minimums = append(minimums, 6)
	}
	return append(minimums, statusWidth)
}

func accountListText(row AccountRow, includeAccountID bool) string {
	return strings.Join(accountListFields(row, includeAccountID), " · ")
}

func accountListFields(row AccountRow, includeAccountID bool) []string {
	fields := make([]string, 0, 5)
	if row.DisplayLabel != "" {
		fields = append(fields, row.DisplayLabel)
	}
	fields = append(fields, providerDisplayName(row.ProviderID, row.ProviderDisplayName))
	if includeAccountID {
		fields = append(fields, row.AccountID)
	}
	return append(fields, accountListStatus(row))
}

func accountListStatus(row AccountRow) string {
	switch {
	case !row.Enabled:
		return "Disabled"
	case row.Authentication == "action_required":
		return "Needs sign-in"
	case row.Setup == "action_required":
		return "Needs setup"
	default:
		return "Enabled"
	}
}

func accountDetailPresentation(
	row AccountRow,
	actions []accountActionItem,
	selectedAction int,
) contextPresentation {
	status := accountEnabledText(row.Enabled)
	var lines []string
	if row.DisplayLabel != "" {
		lines = append(lines, "Label: "+row.DisplayLabel)
	}
	lines = append(lines,
		"Provider: "+providerDisplayName(row.ProviderID, row.ProviderDisplayName),
	)
	statusLine := len(lines)
	lines = append(lines, "Status: "+status)
	authenticationLine := len(lines)
	lines = append(lines, "Sign-in: "+readinessText(row.Authentication))
	setupLine := len(lines)
	lines = append(lines,
		"Setup: "+readinessText(row.Setup),
		"Actions",
	)
	statuses := map[int]semanticStatus{
		statusLine:         accountSemanticStatus(row.Enabled),
		authenticationLine: readinessSemanticStatus(row.Authentication),
		setupLine:          readinessSemanticStatus(row.Setup),
	}
	selectedLine := -1
	for index, action := range actions {
		lines = append(lines, action.plainLine())
		if index == selectedAction && action.enabled {
			selectedLine = len(lines) - 1
		}
	}
	headingLine := len(lines)
	lines = append(lines, "Technical details", "Account ID: "+row.AccountID,
		"Provider ID: "+row.ProviderID, "Account kind: "+row.Kind)
	presentation := contextPresentation{
		title:        "Account",
		lines:        lines,
		lineStatuses: statuses,
		lineHeadings: map[int]bool{headingLine: true},
	}
	if selectedLine >= 0 {
		presentation.selectedLine = &selectedLine
	}
	return presentation
}

func accountActionLineStart(row AccountRow) int {
	if row.DisplayLabel != "" {
		return 6
	}
	return 5
}

func accountActions(
	row AccountRow,
	availability activationAvailabilityFact,
	refreshModelsAvailable bool,
	reauthenticateAvailable bool,
) []accountActionItem {
	return accountActionsWithCapabilities(
		row,
		availability,
		AccountActionCapabilities{RefreshModels: refreshModelsAvailable},
		reauthenticateAvailable,
	)
}

func accountActionsWithCapabilities(
	row AccountRow,
	availability activationAvailabilityFact,
	capabilities AccountActionCapabilities,
	reauthenticateAvailable bool,
) []accountActionItem {
	toggle := accountActionItem{
		action: AccountActionEnable,
		actionPresentationItem: actionPresentationItem{
			label:   "Enable",
			enabled: true,
		},
		working: true,
	}
	if row.Enabled {
		toggle = accountActionItem{
			action: AccountActionDisable,
			actionPresentationItem: actionPresentationItem{
				label:   "Disable",
				enabled: true,
			},
			working: true,
		}
	}
	preferEnabled := row.ActivationReady &&
		availability.state == activationAvailabilityReady &&
		availability.gatewayServing &&
		availability.managementReady
	prefer := accountActionItem{
		action: AccountActionPrefer,
		actionPresentationItem: actionPresentationItem{
			label:   "Prefer",
			enabled: preferEnabled,
		},
		working: true,
	}
	switch {
	case !row.ActivationReady:
		prefer.reason = "Account needs sign-in or setup."
	case availability.state == activationAvailabilityNotLoaded || availability.state == activationAvailabilityLoading:
		prefer.reason = "Checking service status…"
	case availability.state == activationAvailabilityUnavailable:
		prefer.reason = "Service status could not be checked."
	case availability.state == activationAvailabilityReady && !availability.gatewayServing:
		prefer.reason = "Start the service first."
	case availability.state == activationAvailabilityReady && availability.gatewayServing && !availability.managementReady:
		prefer.reason = "Local service access is unavailable."
	}
	reauthenticate := accountActionItem{
		action: AccountActionReauthenticate,
		actionPresentationItem: actionPresentationItem{
			label:   "Sign In Again",
			enabled: reauthenticateAvailable,
		},
		working: true,
	}
	if !reauthenticateAvailable {
		reauthenticate.reason = "This build cannot authorize accounts."
	}
	refreshReason := "Not available for this provider."
	if !capabilities.RefreshModels && capabilities.RefreshModelsBuildUnavailable {
		refreshReason = "Unavailable in this build."
	}
	return []accountActionItem{
		toggle,
		prefer,
		reauthenticate,
		{
			action: AccountActionRefreshModels,
			actionPresentationItem: actionPresentationItem{
				label:   "Refresh Models",
				enabled: capabilities.RefreshModels,
				reason:  refreshReason,
			},
			working: true,
		},
		{
			action: AccountActionDelete,
			actionPresentationItem: actionPresentationItem{
				label:   "Delete",
				enabled: true,
			},
			working: true,
		},
	}
}

func accountConfirmationPresentation(
	row AccountRow,
	action accountActionItem,
	selection int,
) contextPresentation {
	lines := []string{
		"Account: " + row.AccountID,
		"Confirm: " + accountActionPlan(action.action),
	}
	if action.action == AccountActionDelete {
		lines = append(lines,
			"The local account record and stored credential will be removed.",
			"Upstream provider access will not be revoked.",
			"This action cannot be undone.",
		)
	}
	return confirmationPresentation(
		"Confirm Change",
		lines,
		selection,
	)
}

func accountApplyingPresentation() contextPresentation {
	return contextPresentation{
		title: "Applying Change",
		lines: []string{"Applying account change…"},
	}
}

func accountResultPresentation(result accountResultState) contextPresentation {
	var text string
	switch result {
	case accountResultSuccess:
		text = "Account change completed."
	case accountResultCancelled:
		text = "Account change cancelled."
	case accountResultTransient:
		text = "Account change could not be completed due to a temporary conflict."
	case accountResultRuntimeUnavailable:
		text = "Local service is unavailable."
	case accountResultRefreshUnavailable:
		text = "Account changed, but the updated list could not be read."
	case accountResultModelsRefreshUnavailable:
		text = "Model refresh is unavailable."
	case accountResultCompatibilityUpdateRequired:
		text = compatibilityUpdateGuidance
	default:
		text = "Account change could not be completed."
	}
	return contextPresentation{
		title: "Account Change",
		lines: []string{text},
	}
}

func accountActionPlan(action AccountAction) string {
	switch action {
	case AccountActionEnable:
		return "Enable this account."
	case AccountActionDisable:
		return "Disable this account."
	case AccountActionPrefer:
		return "Prefer this account for supported models."
	case AccountActionReauthenticate:
		return "Sign in to this account again."
	case AccountActionDelete:
		return "Delete this local account."
	case AccountActionRefreshModels:
		return "Refresh models for this account."
	default:
		return "No change."
	}
}

func readinessText(value string) string {
	if value == "ready" {
		return "Ready"
	}
	return "Action required"
}

func readinessSemanticStatus(value string) semanticStatus {
	if value == "ready" {
		return statusSuccess
	}
	return statusWarning
}

func accountEnabledText(enabled bool) string {
	if enabled {
		return "Enabled"
	}
	return "Disabled"
}

func accountSemanticStatus(enabled bool) semanticStatus {
	if enabled {
		return statusSuccess
	}
	return statusWarning
}

func cloneAccountRows(rows []AccountRow) []AccountRow {
	return append([]AccountRow(nil), rows...)
}

func (current model) updateAccounts(message accountsMessage) (tea.Model, tea.Cmd) {
	reloadingResult := current.screen == screenAccountDetail &&
		current.accountFlow == accountFlowApplying &&
		current.accountResult == accountResultSuccess
	listReloadingResult := current.screen == screenAccountsList &&
		current.accounts.state == accountsLoading &&
		current.accountResult == accountResultSuccess
	if ((current.screen != screenAccountsList ||
		current.accounts.state != accountsLoading) && !reloadingResult) ||
		message.requestID != current.accountsRequest {
		return current, nil
	}
	current.accounts = accountsFact{state: accountsUnavailable}
	if message.ok {
		current.accounts = accountsFact{
			state: accountsReady,
			rows:  cloneAccountRows(message.rows),
		}
		if len(message.rows) == 0 {
			current.accounts.state = accountsEmpty
		}
	}
	if reloadingResult {
		if current.accountPendingAction == AccountActionDelete {
			current.screen = screenAccountsList
			current.accountFlow = accountFlowDetail
			current.accountResult = accountResultNone
			current.accountPendingAction = 0
			current.accountTargetID = ""
			current.accountListNotice = "Account deleted."
			if !message.ok {
				current.accountListNotice =
					"Account deleted; updated accounts could not be read."
			}
			current.accountSelection = clamp(
				current.accountSelection,
				0,
				max(len(current.accounts.rows)-1, 0),
			)
		} else {
			current.accountFlow = accountFlowResult
			if !message.ok {
				current.accountResult = accountResultRefreshUnavailable
			} else {
				current.accountSelection = accountRowIndex(
					current.accounts.rows,
					current.accountTargetID,
				)
			}
		}
	} else if listReloadingResult {
		pendingAction := current.accountPendingAction
		targetID := current.accountTargetID
		current.accountResult = accountResultNone
		current.accountPendingAction = 0
		current.accountTargetID = ""
		if pendingAction == AccountActionDelete {
			current.accountListNotice = "Account deleted."
			if !message.ok {
				current.accountListNotice =
					"Account deleted; updated accounts could not be read."
			}
			current.accountSelection = clamp(
				current.accountSelection,
				0,
				max(len(current.accounts.rows)-1, 0),
			)
		} else if message.ok {
			current.accountSelection = accountRowIndex(
				current.accounts.rows,
				targetID,
			)
			current.accountListNotice = ""
		} else {
			current.accountListNotice =
				"Account changed, but the updated list could not be read."
		}
	} else {
		current.accountSelection = 0
	}
	current.contextOffset = 0
	current = current.normalized()
	return current, nil
}

func (current model) updateAccountAction(message accountActionMessage) (tea.Model, tea.Cmd) {
	if current.screen != screenAccountDetail ||
		current.accountFlow != accountFlowApplying ||
		message.action != current.accountPendingAction {
		current.actionRuntime.cleanCompleted()
		return current, nil
	}
	current.actionRuntime.cleanCompleted()
	current, availabilityCmd := current.reloadAvailability()
	switch message.outcome {
	case AccountActionSucceeded:
		current.accountResult = accountResultSuccess
		current, activationCmd := current.triggerActivationAvailabilityLoad()
		current.accountsRequest++
		return current.normalized(), tea.Batch(
			loadAccountsWithRequest(current.header.Accounts, accountsReadTimeout, current.accountsRequest),
			activationCmd,
			availabilityCmd,
		)
	case AccountActionTransient:
		current.accountResult = accountResultTransient
	case AccountActionRuntimeUnavailable:
		current.accountResult = accountResultRuntimeUnavailable
	case AccountActionRefreshUnavailable:
		current.accountResult = accountResultModelsRefreshUnavailable
	case AccountActionCompatibilityUpdateRequired:
		current.accountResult = accountResultCompatibilityUpdateRequired
	default:
		current.accountResult = accountResultAccountUnavailable
	}
	current.accountFlow = accountFlowResult
	current.contextOffset = 0
	current = current.normalized()
	return current, availabilityCmd
}

func (current model) updateAccountsEnterKey(message tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	current.screen = screenAccountDetail
	current.accountFlow = accountFlowDetail
	current.accountActionSelection = 0
	current.contextOffset = 0
	var cmd tea.Cmd
	current, cmd = current.triggerActivationAvailabilityLoad()
	return current.normalized(), cmd
}

func (current model) updateAccountDetailEnterKey(message tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	row, ok := current.selectedAccountRow()
	if !ok {
		return current, nil
	}
	actions := current.currentAccountActions(row)
	switch current.accountFlow {
	case accountFlowDetail:
		if current.accountActionSelection < 0 ||
			current.accountActionSelection >= len(actions) ||
			!actions[current.accountActionSelection].enabled {
			return current, nil
		}
		current.accountPendingAction =
			actions[current.accountActionSelection].action
		current.accountTargetID = row.AccountID
		if !accountActionUsesProviderAuthorization(
			current.accountPendingAction,
		) {
			current.accountConfirmationSelection = 0
			current.accountFlow = accountFlowConfirmation
			break
		}
		provider, kind := setupAuthorizationDescriptor(
			current.header.AccountSetup.AccountSetupProviders(),
			row.ProviderID,
			row.Kind,
		)
		identity := row.DisplayLabel
		if identity == "" {
			identity = row.AccountID
		}
		current.setupAuthorizationContext =
			setupAuthorizationContext(provider, kind, identity)
		current.setupFlow = setupFlowStarting
		current.accountFlow = accountFlowDetail
		current.accountPendingAction = 0
		current.accountResult = accountResultNone
		current.contextOffset = 0
		return current.normalized(), startAccountSetupWithRuntime(
			current.header.AccountSetup,
			AccountSetupRequest{
				ProviderID: row.ProviderID,
				Kind:       row.Kind,
				AccountID:  row.AccountID,
			},
			current.setupRuntime,
		)
	case accountFlowConfirmation:
		if current.accountConfirmationSelection == 0 {
			current.accountFlow = accountFlowResult
			current.accountResult = accountResultCancelled
			break
		}
		current.accountFlow = accountFlowApplying
		current.accountResult = accountResultNone
		current.contextOffset = 0
		command, _, _ := startAccountActionWithRuntime(
			current.header.AccountActions,
			current.accountPendingAction,
			current.accountTargetID,
			accountActionTimeoutFor(
				current.accountPendingAction,
			),
			current.actionRuntime,
		)
		return current.normalized(), command
	case accountFlowResult:
		current.accountFlow = accountFlowDetail
		current.accountResult = accountResultNone
	default:
		return current, nil
	}
	current.contextOffset = 0
	return current.normalized(), nil
}

func (current model) updateAccountFlowQuitKey(message tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch current.accountFlow {
	case accountFlowConfirmation:
		current.accountFlow = accountFlowResult
		current.accountResult = accountResultCancelled
	case accountFlowResult:
		current.accountFlow = accountFlowDetail
		current.accountResult = accountResultNone
	default:
		return current, nil
	}
	current.contextOffset = 0
	return current.normalized(), nil
}

func (current model) updateAccountsRefreshKey(message tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	var availCmd tea.Cmd
	current, availCmd = current.triggerActivationAvailabilityLoad()
	if current.screen == screenAccountsList {
		current.accountResult = accountResultNone
		current.accountPendingAction = 0
		current.accountTargetID = ""
		current.accounts = accountsFact{state: accountsLoading}
		current.accountsRequest++
		accountsCmd := loadAccountsWithRequest(
			current.header.Accounts,
			accountsReadTimeout,
			current.accountsRequest,
		)
		if availCmd != nil {
			return current.normalized(), tea.Batch(
				availCmd,
				accountsCmd,
			)
		}
		return current.normalized(), accountsCmd
	}
	return current.normalized(), availCmd
}

func (current model) updateAccountsKey(message tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	next, changed, handled := current.moveListSelection(
		message,
		current.accountSelection,
		len(current.accounts.rows),
	)
	if !handled {
		return current, nil
	}
	current.accountSelection = next
	if changed {
		current.ensureAccountSelectionVisible()
	}
	return current.normalized(), nil
}

func (current model) updateAccountDetailKey(message tea.KeyPressMsg) (tea.Model, tea.Cmd, bool) {
	key := message.Key()
	row, ok := current.selectedAccountRow()
	if !ok {
		return current, nil, true
	}
	switch current.accountFlow {
	case accountFlowDetail:
		actions := current.currentAccountActions(row)
		before := current.accountActionSelection
		switch {
		case key.Code == tea.KeyUp || key.Text == "w":
			current.accountActionSelection = previousEnabledAccountAction(
				actions,
				current.accountActionSelection,
			)
		case key.Code == tea.KeyDown || key.Text == "s":
			current.accountActionSelection = nextEnabledAccountAction(
				actions,
				current.accountActionSelection,
			)
		default:
			return current, nil, true
		}
		if current.accountActionSelection != before {
			current.ensureAccountActionVisible()
		}
		return current.normalized(), nil, true
	case accountFlowConfirmation:
		if !(&current).updateBinaryChoiceKey(key, &current.accountConfirmationSelection) {
			return current, nil, true
		}
		return current.normalized(), nil, true
	}
	return current, nil, false
}

func (current model) accountsListContextPresentation() contextPresentation {
	presentation := accountsListPresentation(
		current.accounts,
		current.accountSelection,
		current.selectableListContentWidth(true),
	)
	if current.accountListNotice != "" {
		presentation.title += " · " + current.accountListNotice
	}
	return presentation
}

func (current model) accountDetailContextPresentation() contextPresentation {
	row, ok := current.selectedAccountRow()
	if !ok {
		return contextPresentation{
			title: "Account",
			lines: []string{"Accounts could not be read."},
		}
	}
	actions := current.currentAccountActions(row)
	pending := accountActionItem{}
	for _, action := range actions {
		if action.action == current.accountPendingAction {
			pending = action
			break
		}
	}
	switch current.accountFlow {
	case accountFlowConfirmation:
		return accountConfirmationPresentation(
			row,
			pending,
			current.accountConfirmationSelection,
		)
	case accountFlowApplying:
		return accountApplyingPresentation()
	case accountFlowResult:
		return accountResultPresentation(current.accountResult)
	default:
		return accountDetailPresentation(
			row,
			actions,
			current.accountActionSelection,
		)
	}
}

func (current model) accountFlowKeyHints() []keyHint {
	if current.helpVisible {
		return nil
	}

	switch current.accountFlow {
	case accountFlowConfirmation:
		return []keyHint{
			{
				key:        "↑/↓",
				action:     "Choose",
				helpKeys:   []string{"↑", "↓"},
				helpAction: "Choose cancel or confirm",
			},
			{
				key:        "Enter",
				action:     "Select",
				helpAction: "Select the highlighted choice",
			},
			{
				key:        "Esc",
				action:     "Cancel",
				helpAction: "Cancel and return to the main menu",
			},
			{
				key:            "q",
				action:         "Back",
				helpAction:     "Cancel the account change",
				footerMustShow: true,
			},
		}
	case accountFlowResult:
		return []keyHint{
			{
				key:        "Enter",
				action:     "Back",
				helpAction: "Return to account details",
			},
			{
				key:        "Esc",
				action:     "Back",
				helpAction: "Return to the main menu",
			},
			{
				key:            "q",
				action:         "Back",
				helpAction:     "Return to account details",
				footerMustShow: true,
			},
		}
	default:
		return []keyHint{{
			key:            "ctrl+c",
			action:         "Interrupt",
			helpAction:     "Interrupt",
			footerMustShow: true,
		}}
	}
}

func (current model) accountsListKeyHints(hints []keyHint) []keyHint {
	if current.accounts.state == accountsReady && len(current.accounts.rows) > 0 {
		hints = append(hints, keyHint{
			key:        "Enter",
			action:     "Details",
			helpAction: "Open account details",
		})
	}
	hints = append(hints, keyHint{
		key:        "r",
		action:     "Reload",
		helpAction: "Reload accounts",
	})
	return hints
}

func (current model) accountDetailKeyHints(hints []keyHint) []keyHint {
	row, ok := current.selectedAccountRow()
	if ok {
		actions := current.currentAccountActions(row)
		if current.accountActionSelection >= 0 &&
			current.accountActionSelection < len(actions) &&
			actions[current.accountActionSelection].enabled {
			hints = append(hints, keyHint{
				key:        "Enter",
				action:     "Review",
				helpAction: "Review the selected account change",
			})
		}
		hints = append(hints,
			keyHint{
				key:        "r",
				action:     "Reload",
				helpAction: "Reload service availability",
			},
			keyHint{
				key:        "↑/w",
				action:     "Up",
				helpKeys:   []string{"↑", "w"},
				helpAction: "Select the previous available action",
			},
			keyHint{
				key:        "↓/s",
				action:     "Down",
				helpKeys:   []string{"↓", "s"},
				helpAction: "Select the next available action",
			},
		)
	}
	return hints
}

func (current model) accountsNavigationKeyHints(hints []keyHint) []keyHint {
	hints = append(hints,
		keyHint{
			key:        "↑/w",
			action:     "Up",
			helpKeys:   []string{"↑", "w"},
			helpAction: "Select the previous account",
		},
		keyHint{
			key:        "↓/s",
			action:     "Down",
			helpKeys:   []string{"↓", "s"},
			helpAction: "Select the next account",
		},
	)
	return hints
}
