package tui

import (
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

const connectionInfoActionsHeight = 3 // Spacer, Continue and Back.

func (current model) prepareSelectedAccountSetup() (tea.Model, tea.Cmd) {
	if current.selectedSetupKind().ConnectionInfo.IsZero() {
		return current.startSelectedAccountSetup()
	}
	current.setupFlow = setupFlowInfo
	current.setupInfoSelection = 0
	current.contextOffset = 0
	return current.normalized(), nil
}

func (current model) backFromConnectionInfo() (tea.Model, tea.Cmd) {
	current.setupFlow = setupFlowProvider
	if len(current.selectedSetupProvider().Kinds) > 1 {
		current.setupFlow = setupFlowKind
	}
	current.setupInfoSelection = 0
	current.contextOffset = 0
	return current.normalized(), nil
}

func (current model) updateConnectionInfoKey(message tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	key := message.Key()
	switch {
	case isEscapeKey(key):
		return current.backFromConnectionInfo()
	case key.Code == tea.KeyUp || key.Text == "w":
		current.setupInfoSelection = 0
	case key.Code == tea.KeyDown || key.Text == "s":
		current.setupInfoSelection = 1
	case key.Code == tea.KeyEnter:
		if current.setupInfoSelection == 1 {
			return current.backFromConnectionInfo()
		}
		current.contextOffset = 0
		return current.startSelectedAccountSetup()
	case key.Code == tea.KeyPgUp || key.Code == tea.KeyPgDown || key.Code == tea.KeyHome || key.Code == tea.KeyEnd:
		return current.updateContextScrollKey(message)
	}
	return current.normalized(), nil
}

func (current model) connectionInfoPresentation() contextPresentation {
	text := current.selectedSetupKind().ConnectionInfo.Text()
	wrapped := ansi.Wrap(text, max(current.contextContentWidth(), 1), "")
	return contextPresentation{
		title:           "Add Account · " + current.selectedSetupProvider().DisplayName,
		lines:           strings.Split(wrapped, "\n"),
		fixedActions:    []string{"Continue", "Back"},
		actionSelection: current.setupInfoSelection,
	}
}

func renderConnectionInfoPane(current model, presentation contextPresentation, width, height int) []string {
	actions := presentation.fixedActions
	presentation.fixedActions = nil
	bodyHeight := max(height-connectionInfoActionsHeight, 0)
	lines := renderContextPane(current, presentation, width, bodyHeight)
	visibleHeight := min(bodyHeight, contextTitleHeight+len(presentation.lines))
	lines = append(lines[:visibleHeight], blankLines(height-visibleHeight, width, current.styles)...)
	for index, action := range actions {
		row := visibleHeight + 1 + index
		if row >= height {
			break
		}
		style := current.styles.contextText
		if index == presentation.actionSelection {
			style = current.styles.menuSelected
			if current.styles.plainTextFallback {
				action += plainSelectedSuffix
			}
		}
		lines[row] = current.styles.paddedLine(style, action, width,
			current.layout.PaneLeftPadding, current.layout.PaneRightPadding)
	}
	return lines
}

func connectionInfoKeyHints() []keyHint {
	return []keyHint{
		{key: "Enter", action: "Select", helpAction: "Continue starts sign-in; Back returns without signing in"},
		{key: "↑/↓", action: "Select", helpKeys: []string{"↑/w", "↓/s"}, helpAction: "Select Continue or Back"},
		{key: "PgUp", action: "Scroll", helpKeys: []string{"PgUp", "PgDn"}, helpAction: "Scroll connection information"},
		{key: "Home", action: "Scroll", helpKeys: []string{"Home", "End"}, helpAction: "First or last page of connection information"},
		{key: "?", action: "Help", helpAction: "Open or close help"},
		{key: "Esc", action: "Back", helpAction: "Return without starting sign-in"},
	}
}
