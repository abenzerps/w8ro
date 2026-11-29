package tui

import (
	"strings"

	"charm.land/lipgloss/v2"
)

const (
	contextTitleHeight = 1
	helpTitle          = "Keyboard Help"
)

type paneFocus uint8

const (
	focusRail paneFocus = iota
	focusContext
)

type keyHint struct {
	key            string
	action         string
	helpKeys       []string
	helpAction     string
	footerMustShow bool
	footerHidden   bool
	footerRight    bool
}

type contextPresentation struct {
	title               string
	lines               []string
	selectedLine        *int
	lineStatuses        map[int]semanticStatus
	lineWarningMarkers  map[int]bool
	lineHeadings        map[int]bool
	lineWarningSuffixes map[int]string
	unpaddedLines       map[int]bool
	fixedActions        []string
	actionSelection     int
}

type actionPresentationItem struct {
	label   string
	enabled bool
	reason  string
}

func (item actionPresentationItem) plainLine() string {
	if item.enabled {
		return item.label
	}
	return item.label + " — " + item.reason
}

func confirmationPresentation(
	title string,
	contextLines []string,
	selection int,
) contextPresentation {
	choices := []string{"Cancel", "Confirm"}
	lines := make([]string, 0, len(contextLines)+len(choices))
	lines = append(lines, contextLines...)
	lines = append(lines, choices...)
	selected := clamp(selection, 0, len(choices)-1)
	selectedLine := len(lines) - len(choices) + selected
	return contextPresentation{
		title:        title,
		lines:        lines,
		selectedLine: &selectedLine,
	}
}

func (current model) selectedItem() string {
	items := mainMenuItems()
	return items[clamp(current.selection, 0, len(items)-1)]
}

func (current model) contextHeight() int {
	if current.normalRootPanel() {
		return current.layout.BodyHeight
	}
	bodyHeight := current.layout.BodyHeight
	if current.hasAuthorizationFeedbackRail() {
		bodyHeight = max(bodyHeight-1, 0)
	}
	if current.setupFlow == setupFlowInfo && !current.helpVisible {
		bodyHeight = max(bodyHeight-connectionInfoActionsHeight, 0)
	}
	return max(bodyHeight-contextTitleHeight, 0)
}

func (current model) contextContentWidth() int {
	if current.layout.ContextWidth > 0 {
		return current.layout.ContextContentWidth
	}
	if current.layout.Mode == layoutNarrow {
		return max(
			current.layout.Width-
				current.layout.PaneLeftPadding-
				current.layout.PaneRightPadding,
			0,
		)
	}
	return current.layout.ContextContentWidth
}

func (current model) selectableListContentWidth(withStatus bool) int {
	width := current.contextContentWidth()
	if withStatus {
		width -= lipgloss.Width(statusIndicatorFilled + " ")
	}
	if current.styles.plainTextFallback {
		width -= lipgloss.Width(plainSelectedSuffix)
	}
	return max(width, 0)
}

func (current model) contextPresentation() contextPresentation {
	if current.setupFlow == setupFlowInfo && current.helpVisible {
		return contextPresentation{title: helpTitle, lines: renderHelpLines(current.focus, connectionInfoKeyHints())}
	}
	if !current.helpVisible {
		if current.setupFlow != setupFlowNone {
			return current.accountSetupPresentation()
		}
		if current.screen == screenQuota {
			return current.quotaContextPresentation()
		}
		if current.screen == screenModelsList {
			return current.modelsContextPresentation()
		}
		if current.screen == screenModelDetail {
			return current.modelDetailContextPresentation()
		}
		if current.screen == screenAPIKeys {
			return current.apiKeysContextPresentation()
		}
		if current.screen == screenPlatforms {
			return current.platformsContextPresentation()
		}
		if current.screen == screenPlatformDetail {
			return current.platformDetailContextPresentation()
		}
		if current.screen == screenService {
			return current.serviceContextPresentation()
		}
		if current.screen == screenAccountsList {
			return current.accountsListContextPresentation()
		}
		if current.screen == screenAccountDetail {
			return current.accountDetailContextPresentation()
		}
		if current.screen == screenSystemList {
			return current.systemListContextPresentation()
		}
		if current.screen == screenSystemDetail {
			return current.systemDetailContextPresentation()
		}
		return current.rootOverviewPresentation()
	}

	baseHints := current.keyHints(false)
	fullHints := current.keyHints(true)
	baseLines := renderHelpLines(current.focus, baseHints)
	fullLines := renderHelpLines(current.focus, fullHints)
	if len(fullLines) > current.contextHeight() {
		baseLines = fullLines
	}
	return contextPresentation{
		title: helpTitle,
		lines: baseLines,
	}
}

func (current model) contextViewport() viewportWindow {
	presentation := current.contextPresentation()
	return calculateViewport(presentation.lines, current.contextHeight(), current.contextOffset)
}

func (current model) hasContext() bool {
	if current.layout.Mode == layoutTooSmall {
		return false
	}
	return current.screen != screenRoot || current.selectedItem() != ""
}

func (current model) canToggleFocus(contextScrollable bool) bool {
	if !current.rootMenuVisible() || current.normalRootPanel() {
		return false
	}
	switch current.layout.Mode {
	case layoutNarrow:
		return current.hasContext()
	case layoutWide:
		return contextScrollable
	default:
		return false
	}
}

func (current model) activeKeyHints(contextScrollable bool) []keyHint {
	if hints, handled := current.priorityKeyHints(); handled {
		return hints
	}
	hints, earlyReturn := current.screenActionKeyHints()
	if earlyReturn {
		return hints
	}
	return current.appendSharedKeyHints(hints, contextScrollable)
}

func (current model) priorityKeyHints() ([]keyHint, bool) {
	if current.setupFlow != setupFlowNone && !current.helpVisible {
		return current.accountSetupKeyHints(), true
	}
	if current.screen == screenModelsList && current.modelsSearch {
		return current.modelsSearchKeyHints(), true
	}
	if current.screen == screenQuota && current.quotaFlow != quotaFlowBrowse {
		return current.quotaFlowKeyHints(), true
	}
	if current.screen == screenModelsList &&
		current.modelsFlow != modelsFlowBrowse {
		return current.modelsFlowKeyHints(), true
	}
	if current.screen == screenService &&
		current.serviceFlow == serviceFlowApplying {
		return current.serviceApplyingKeyHints(), true
	}
	if current.screen == screenPlatformDetail &&
		current.platformCommandActive() {
		return current.platformCommandKeyHints(), true
	}
	if current.screen == screenAccountDetail && current.accountFlow == accountFlowApplying && current.accountResult == accountResultNone {
		return []keyHint{{
			key:            "ctrl+c",
			action:         "Interrupt",
			helpAction:     "Interrupt",
			footerMustShow: true,
		}}, true
	}
	if current.screen == screenAPIKeys && current.apiKeyFlow != apiKeyFlowList {
		if hints, handled := current.apiKeyFlowKeyHints(); handled {
			return hints, true
		}
	}
	if current.layout.Mode == layoutTooSmall {
		if current.screen != screenRoot {
			return []keyHint{{
				key:            "q",
				action:         "Back",
				helpAction:     "Back",
				footerMustShow: true,
			}}, true
		}
		return []keyHint{quitKeyHint()}, true
	}
	return nil, false
}

func (current model) screenActionKeyHints() ([]keyHint, bool) {
	hints := make([]keyHint, 0, 9)
	switch current.screen {
	case screenPlatformDetail:
		if current.platformFlow != platformFlowDetail {
			return current.platformFlowKeyHints(), true
		}
		hints = current.platformDetailKeyHints(hints)
	case screenService:
		if current.serviceFlow != serviceFlowDetail {
			return current.serviceFlowKeyHints(), true
		}
		hints = current.serviceDetailKeyHints(hints)
	case screenAccountDetail:
		if current.accountFlow != accountFlowDetail {
			return current.accountFlowKeyHints(), true
		}
		hints = current.accountDetailKeyHints(hints)
	case screenRoot:
		hints = current.rootMenuKeyHints(hints)
	case screenModelsList:
		if current.modelsFlow == modelsFlowBrowse {
			hints = current.modelsBrowseKeyHints(hints)
		}
	case screenQuota:
		if current.quotaFlow == quotaFlowBrowse &&
			current.quota.state != quotaNotLoaded &&
			current.quota.state != quotaLoading {
			hints = current.quotaBrowseKeyHints(hints)
		}
	case screenSystemList:
		hints = current.systemListKeyHints(hints)
	case screenSystemDetail:
		if current.selectedSystemItem() == systemContinueSetup {
			hints = current.continueSetupKeyHints(hints)
		}
	case screenAccountsList:
		hints = current.accountsListKeyHints(hints)
	case screenPlatforms:
		if current.platforms.state == platformsReady && len(current.platforms.rows) > 0 {
			hints = current.platformsListKeyHints(hints)
		}
	case screenAPIKeys:
		hints = current.apiKeysListKeyHints(hints)
	}
	return hints, false
}

func (current model) appendSharedKeyHints(hints []keyHint, contextScrollable bool) []keyHint {
	hints = current.navigationKeyHints(hints, contextScrollable)
	if current.canToggleFocus(contextScrollable) {
		target := "Context"
		if current.focus == focusContext {
			target = "Menu"
		}
		hints = append(hints, keyHint{
			key:        "Tab",
			action:     target,
			helpAction: "Focus " + strings.ToLower(target),
		})
	}
	if current.helpVisible {
		return hints
	}
	hints = append(hints, keyHint{key: "?", action: "Help", helpAction: "Open contextual help"})
	if !current.rootMenuVisible() {
		hints = append(hints,
			keyHint{key: "Esc", action: "Back", helpAction: "Back"},
			keyHint{
				key:            "q",
				action:         "Back",
				helpAction:     "Back",
				footerMustShow: true,
			},
		)
	} else {
		hints = append(hints, quitKeyHint())
	}
	return hints
}

func quitKeyHint() keyHint {
	return keyHint{
		key:            "q",
		action:         "Quit",
		helpAction:     "Quit",
		footerMustShow: true,
	}
}

func renderHelpLines(focus paneFocus, hints []keyHint) []string {
	focusName := "Menu"
	if focus == focusContext {
		focusName = "Context"
	}
	lines := []string{
		"Current focus: " + focusName,
		"Available keys:",
	}
	for _, hint := range hints {
		keys := hint.helpKeys
		if len(keys) == 0 {
			keys = []string{hint.key}
		}
		action := hint.helpAction
		if action == "" {
			action = hint.action
		}
		lines = append(lines, strings.Join(keys, "/")+"  "+action)
	}
	return lines
}

func (current model) rootMenuKeyHints(hints []keyHint) []keyHint {
	if current.selectedItem() == "Exit" {
		hints = append(hints, keyHint{
			key:        "Enter",
			action:     "Exit",
			helpAction: "Exit",
		})
	} else if current.selectedItem() == "Add Account" ||
		current.selectedItem() == "Quota Status" ||
		current.selectedItem() == "Models" ||
		current.selectedItem() == "API Keys" ||
		current.selectedItem() == "Platforms" ||
		current.selectedItem() == "Service" ||
		current.selectedItem() == "Manage Accounts" ||
		current.selectedItem() == "System" {
		hints = append(hints, keyHint{
			key:        "Enter",
			action:     "Open",
			helpAction: "Open " + current.selectedItem(),
		})
	}
	return hints
}

func (current model) navigationKeyHints(hints []keyHint, contextScrollable bool) []keyHint {
	switch {
	case current.screen == screenAccountDetail ||
		current.screen == screenService ||
		current.screen == screenPlatformDetail ||
		(current.screen == screenSystemDetail &&
			current.selectedSystemItem() == systemContinueSetup):
	case current.screen == screenAPIKeys &&
		current.apiKeys.state == apiKeysReady &&
		len(current.apiKeys.rows) > 0:
		hints = current.apiKeysNavigationKeyHints(hints)
	case current.screen == screenPlatforms &&
		current.platforms.state == platformsReady &&
		len(current.platforms.rows) > 0:
		hints = current.platformsNavigationKeyHints(hints)
	case current.screen == screenModelsList &&
		current.modelsFlow == modelsFlowBrowse &&
		current.models.state != modelsNotLoaded &&
		current.models.state != modelsLoading:
		hints = current.modelsNavigationKeyHints(hints)
	case current.screen == screenSystemList:
		hints = current.systemNavigationKeyHints(hints)
	case current.screen == screenAccountsList &&
		current.accounts.state == accountsReady &&
		len(current.accounts.rows) > 0:
		hints = current.accountsNavigationKeyHints(hints)
	case current.focus == focusContext:
		if contextScrollable {
			hints = append(hints,
				keyHint{
					key:        "PgUp",
					action:     "Up",
					helpAction: "Scroll one page up",
				},
				keyHint{
					key:        "PgDn",
					action:     "Down",
					helpAction: "Scroll one page down",
				},
				keyHint{
					key:        "Home",
					action:     "First",
					helpAction: "Scroll to the first line",
				},
				keyHint{
					key:        "End",
					action:     "Last",
					helpAction: "Scroll to the last line",
				},
				keyHint{
					key:        "↑/w",
					action:     "Up",
					helpKeys:   []string{"↑", "w"},
					helpAction: "Scroll one line up",
				},
				keyHint{
					key:        "↓/s",
					action:     "Down",
					helpKeys:   []string{"↓", "s"},
					helpAction: "Scroll one line down",
				},
			)
		}
	default:
		hints = append(hints,
			keyHint{
				key:        "↑/w",
				action:     "Up",
				helpKeys:   []string{"↑", "w"},
				helpAction: "Select the previous menu item",
			},
			keyHint{
				key:        "↓/s",
				action:     "Down",
				helpKeys:   []string{"↓", "s"},
				helpAction: "Select the next menu item",
			},
		)
	}
	return hints
}
