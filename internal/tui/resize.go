package tui

// Resizing follows the selected item, while ordinary normalization continues
// to allow manual scrolling away from it.
func (current *model) keepResizedSelectionVisible() {
	if current.helpVisible || current.layout.Mode == layoutTooSmall || current.normalRootPanel() {
		return
	}
	if current.contextPresentation().selectedLine == nil {
		return
	}
	if current.setupFlow != setupFlowNone {
		current.ensureConfirmationSelectionVisible()
	} else {
		switch current.screen {
		case screenModelsList:
			current.ensureModelSelectionVisible()
		case screenPlatforms:
			current.ensurePlatformSelectionVisible()
		case screenPlatformDetail:
			current.ensurePlatformActionVisible()
		case screenAccountsList:
			current.ensureAccountSelectionVisible()
		case screenAccountDetail:
			if current.accountFlow == accountFlowDetail {
				current.ensureAccountActionVisible()
			} else {
				current.ensureConfirmationSelectionVisible()
			}
		case screenService:
			if current.serviceFlow == serviceFlowDetail {
				current.ensureServiceActionVisible()
			} else {
				current.ensureConfirmationSelectionVisible()
			}
		case screenSystemList, screenSystemDetail, screenQuota:
			current.ensureConfirmationSelectionVisible()
		case screenAPIKeys:
			// normalized already owns record-bounds and confirmation handling.
		}
	}
	current.contextOffset = current.contextViewport().Offset
}
