package tui

func providerDisplayName(providerID, displayName string) string {
	if len(displayName) > 128 || !validSystemText(displayName) {
		return providerID
	}
	return displayName
}
