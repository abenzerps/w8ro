package tui

// keyHints adds presentation metadata without changing key dispatch or aliases.
func (current model) keyHints(contextScrollable bool) []keyHint {
	hints := current.activeKeyHints(contextScrollable)
	if current.helpVisible {
		filtered := hints[:0]
		for _, hint := range hints {
			if hint.key != "?" && hint.key != "Esc" && hint.key != "q" && hint.key != "Esc/q" {
				filtered = append(filtered, hint)
			}
		}
		hints = append(filtered, keyHint{key: "Esc", action: "Close", helpKeys: []string{"?", "Esc", "q"}, helpAction: "Close help"})
	}
	if current.usesTooSmallKeys() && current.screen != screenRoot {
		hints = append(hints, keyHint{key: "Esc", action: "Back", helpAction: "Back"})
	}
	if current.canOpenContextualHelp() && !current.helpVisible {
		hasHelp := false
		for _, hint := range hints {
			hasHelp = hasHelp || hint.key == "?"
		}
		if !hasHelp {
			hints = append(hints, keyHint{key: "?", action: "Help", helpAction: "Open contextual help"})
		}
	}
	for index := range hints {
		hints[index] = current.footerKeyHint(hints[index])
	}
	// The selected model/action is primary; search is secondary.
	if (current.screen == screenModelsList && !current.modelsSearch) || current.setupFlow == setupFlowInput ||
		(current.screen == screenAPIKeys && current.apiKeyFlow == apiKeyFlowDeleteError) {
		for index, hint := range hints {
			if hint.key == "Enter" {
				copy(hints[1:index+1], hints[:index])
				hints[0] = hint
				break
			}
		}
	}
	firstAction := true
	for index := range hints {
		hint := &hints[index]
		if !hint.footerHidden && !hint.footerRight && firstAction {
			hint.footerMustShow = true
			firstAction = false
		}
	}
	return hints
}

func (current model) consumesHelpKey() bool {
	return current.setupFlow != setupFlowNone ||
		(current.screen == screenAPIKeys && current.apiKeyFlow != apiKeyFlowList) ||
		(current.screen == screenModelsList && (current.modelsSearch || current.modelsFlow != modelsFlowBrowse)) ||
		(current.screen == screenQuota && current.quotaFlow != quotaFlowBrowse) ||
		(current.screen == screenService && current.serviceFlow == serviceFlowApplying) ||
		(current.screen == screenPlatformDetail && current.platformCommandActive()) ||
		(current.screen == screenAccountDetail && current.accountFlow == accountFlowApplying && current.accountResult == accountResultNone)
}

func (current model) usesTooSmallKeys() bool {
	return current.layout.Mode == layoutTooSmall && !current.consumesHelpKey()
}

func (current model) canOpenContextualHelp() bool {
	if current.setupFlow != setupFlowNone {
		return current.setupFlow != setupFlowInput
	}
	return !current.consumesHelpKey() && current.layout.Mode != layoutTooSmall
}

func (current model) footerKeyHint(hint keyHint) keyHint {
	hint.footerMustShow = false
	switch hint.key {
	case "↑/w", "↓/s", "↑/↓", "↑", "↓", "w", "s", "Home", "End", "PgUp", "PgDn", "Tab", "Type", "Backspace":
		hint.footerHidden = true
	case "q":
		hint.footerHidden = hint.action != "Quit"
		hint.footerRight = true
	case "Esc/q":
		hint.key = "Esc"
		hint.footerRight = true
	case "Esc", "?":
		hint.footerRight = true
	case "Enter":
		hint = current.footerEnterHint(hint)
	}
	if hint.key == "c" && current.setupFlow != setupFlowNone && !isHTTPSURL(current.setupOAuthURL) {
		hint.footerHidden = true
	}
	if current.helpVisible {
		hint.footerHidden = hint.key != "Esc"
		if hint.key == "Esc" {
			hint.action = "Close"
		}
	}
	if current.screen == screenAPIKeys && current.apiKeyFlow == apiKeyFlowCreated && hint.key == "Esc" {
		hint.footerHidden = true
	}
	// Help is the normal footer anchor. A mode's exit remains its anchor when
	// help cannot open, and Cancel is always protected on confirmation screens.
	if hint.key == "?" && hint.action == "Help" ||
		hint.key == "Esc" && (!current.canOpenContextualHelp() || hint.action == "Cancel" || current.helpVisible) {
		hint.footerMustShow = true
	}
	return hint
}

func (current model) footerEnterHint(hint keyHint) keyHint {
	switch hint.action {
	case "Details":
		hint.action = "Open"
	case "Review", "Run":
		hint.action = "Select"
	case "Exit":
		hint.action = "Quit"
	case "Back":
		hint.action = "Continue"
	case "Create":
		hint.action = "Submit"
	}
	if current.setupFlow == setupFlowInput && len(current.setupInput) == 0 {
		hint.footerHidden = true
	}
	if current.screen == screenSystemDetail && current.selectedSystemItem() == systemContinueSetup {
		hint.action = "Continue"
		_, available := current.selectedContinueSetupStep()
		hint.footerHidden = !available
	}
	return hint
}
