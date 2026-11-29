package tui

import (
	"context"
	"time"

	tea "charm.land/bubbletea/v2"
)

type bulkRefreshFlowPhase uint8

const (
	bulkRefreshFlowBrowse bulkRefreshFlowPhase = iota
	bulkRefreshFlowConfirmation
	bulkRefreshFlowApplying
	bulkRefreshFlowCancelling
	bulkRefreshFlowReloading
	bulkRefreshFlowResult
)

type bulkRefreshFlowState struct {
	phase                 bulkRefreshFlowPhase
	confirmationSelection int
	pendingResult         BulkActionResult
	reloadOK              bool
}

type actionFlowHintPhase uint8

const (
	actionFlowHintDefault actionFlowHintPhase = iota
	actionFlowHintPlan
	actionFlowHintConfirmation
	actionFlowHintResult
)

// loadValidatedRows reads rows within timeout and returns a copy only if every row is valid.
// Check nilInterface(reader) before invoking read so typed-nil interfaces behave as absent.
func loadValidatedRows[Row interface{ valid() bool }](
	reader any,
	timeout time.Duration,
	read func(context.Context) ([]Row, error),
) ([]Row, bool) {
	if nilInterface(reader) || timeout <= 0 {
		return nil, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	rows, err := read(ctx)
	if err != nil {
		return nil, false
	}
	copied := append([]Row(nil), rows...)
	for _, row := range copied {
		if !row.valid() {
			return nil, false
		}
	}
	return copied, true
}

// moveListSelection applies list navigation keys and clamps selection to [0, count-1].
func (current model) moveListSelection(
	message tea.KeyPressMsg,
	selection int,
	count int,
) (int, bool, bool) {
	key := message.Key()
	next := selection
	switch {
	case key.Code == tea.KeyUp || key.Text == "w":
		next--
	case key.Code == tea.KeyDown || key.Text == "s":
		next++
	case key.Code == tea.KeyPgUp:
		next -= max(current.contextHeight(), 1)
	case key.Code == tea.KeyPgDown:
		next += max(current.contextHeight(), 1)
	case key.Code == tea.KeyHome:
		next = 0
	case key.Code == tea.KeyEnd:
		next = count - 1
	default:
		return selection, false, false
	}
	next = clamp(next, 0, count-1)
	return next, next != selection, true
}

// updateBulkRefreshKey advances a bulk-refresh flow from a key press and reports whether
// the caller must normalize the model and whether a result view was dismissed.
func (current *model) updateBulkRefreshKey(
	message tea.KeyPressMsg,
	kind BulkActionKind,
	state *bulkRefreshFlowState,
) (tea.Cmd, bool, bool) {
	key := message.Key()
	switch state.phase {
	case bulkRefreshFlowConfirmation:
		command, normalize := current.updateBulkRefreshConfirmationKey(key, kind, state)
		return command, normalize, false
	case bulkRefreshFlowApplying:
		if isEscapeKey(key) || key.Text == "q" {
			state.phase = bulkRefreshFlowCancelling
			current.contextOffset = 0
			return current.bulkAction.cancelAndJoin(false), true, false
		}
	case bulkRefreshFlowCancelling, bulkRefreshFlowReloading:
		return nil, false, false
	case bulkRefreshFlowResult:
		if key.Code == tea.KeyEnter || isEscapeKey(key) || key.Text == "q" {
			state.phase = bulkRefreshFlowBrowse
			state.confirmationSelection = 0
			state.pendingResult = BulkActionResult{}
			state.reloadOK = false
			current.contextOffset = 0
			return nil, true, true
		}
	}
	return nil, false, false
}

// updateBinaryChoiceKey clamps a two-choice confirmation selection to Cancel (0)
// on Up/w and Confirm (1) on Down/s, then keeps the selected choice visible.
func (current *model) updateBinaryChoiceKey(key tea.Key, selection *int) bool {
	if selection == nil {
		return false
	}
	switch {
	case key.Code == tea.KeyUp || key.Text == "w":
		*selection = 0
	case key.Code == tea.KeyDown || key.Text == "s":
		*selection = 1
	default:
		return false
	}
	current.ensureConfirmationSelectionVisible()
	return true
}

// updateBulkRefreshConfirmationKey handles confirmation choices before starting or cancelling a bulk refresh.
func (current *model) updateBulkRefreshConfirmationKey(
	key tea.Key,
	kind BulkActionKind,
	state *bulkRefreshFlowState,
) (tea.Cmd, bool) {
	selection := &state.confirmationSelection
	switch kind {
	case BulkActionRefreshModels:
		selection = &current.modelsConfirmationSelection
	case BulkActionRefreshQuota:
		selection = &current.quotaConfirmationSelection
	}
	if current.updateBinaryChoiceKey(key, selection) {
		state.confirmationSelection = *selection
		return nil, true
	}
	switch {
	case key.Code == tea.KeyEnter:
		return current.confirmBulkRefreshAction(kind, state), true
	case isEscapeKey(key) || key.Text == "q":
		state.phase = bulkRefreshFlowBrowse
		state.confirmationSelection = 0
		current.contextOffset = 0
		return nil, true
	}
	return nil, false
}

// confirmBulkRefreshAction starts the bulk refresh action when confirmation selection is Confirm.
func (current *model) confirmBulkRefreshAction(
	kind BulkActionKind,
	state *bulkRefreshFlowState,
) tea.Cmd {
	if state.confirmationSelection == 0 {
		state.phase = bulkRefreshFlowBrowse
		current.contextOffset = 0
		return nil
	}
	command, started := current.bulkAction.start(
		current.header.BulkActions,
		kind,
		bulkActionTimeout,
	)
	if !started {
		state.pendingResult = BulkActionResult{
			Outcome:         BulkActionUncertain,
			CleanupVerified: false,
		}
		current.bulkAction.locked = true
		state.phase = bulkRefreshFlowResult
		state.reloadOK = true
		return nil
	}
	state.phase = bulkRefreshFlowApplying
	current.contextOffset = 0
	return command
}

// confirmationFlowKeyHints returns footer/help hints shared by two-step confirmation prompts.
func confirmationFlowKeyHints(returnTarget string) []keyHint {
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
			helpAction: "Cancel and return to " + returnTarget,
		},
		{
			key:            "q",
			action:         "Back",
			helpAction:     "Cancel and return to " + returnTarget,
			footerMustShow: true,
		},
	}
}

// bulkRefreshFlowKeyHints returns key hints for bulk-refresh confirmation, progress, and result screens.
func bulkRefreshFlowKeyHints(phase bulkRefreshFlowPhase, screenLabel string) []keyHint {
	switch phase {
	case bulkRefreshFlowConfirmation:
		return confirmationFlowKeyHints(screenLabel)
	case bulkRefreshFlowApplying:
		return []keyHint{
			{
				key:        "Esc/q",
				action:     "Cancel",
				helpKeys:   []string{"Esc", "q"},
				helpAction: "Cancel and join the refresh",
			},
			{
				key:            "ctrl+c",
				action:         "Interrupt",
				helpAction:     "Cancel, join, and exit",
				footerMustShow: true,
			},
		}
	case bulkRefreshFlowResult:
		return []keyHint{
			{
				key:        "Enter",
				action:     "Back",
				helpAction: "Return to " + screenLabel,
			},
			{
				key:            "Esc/q",
				action:         "Back",
				helpKeys:       []string{"Esc", "q"},
				helpAction:     "Return to " + screenLabel,
				footerMustShow: true,
			},
		}
	default:
		return []keyHint{{
			key:            "ctrl+c",
			action:         "Interrupt",
			helpAction:     "Cancel, join, and exit",
			footerMustShow: true,
		}}
	}
}

// actionFlowKeyHints returns key hints for plan, confirmation, and result action flows when help is closed.
func (current model) actionFlowKeyHints(
	phase actionFlowHintPhase,
	detailTarget string,
	returnTarget string,
) []keyHint {
	if current.helpVisible {
		return nil
	}

	switch phase {
	case actionFlowHintPlan:
		return []keyHint{
			{
				key:        "Enter",
				action:     "Continue",
				helpAction: "Continue to confirmation",
			},
			{
				key:        "Esc",
				action:     "Cancel",
				helpAction: "Cancel and return to " + returnTarget,
			},
			{
				key:            "q",
				action:         "Back",
				helpAction:     "Cancel and return to " + returnTarget,
				footerMustShow: true,
			},
		}
	case actionFlowHintConfirmation:
		return confirmationFlowKeyHints(returnTarget)
	case actionFlowHintResult:
		return []keyHint{
			{
				key:        "Enter",
				action:     "Back",
				helpAction: "Return to " + detailTarget,
			},
			{
				key:        "Esc",
				action:     "Back",
				helpAction: "Return to " + returnTarget,
			},
			{
				key:            "q",
				action:         "Back",
				helpAction:     "Return to " + returnTarget,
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
