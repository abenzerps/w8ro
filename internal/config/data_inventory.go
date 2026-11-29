package config

const (
	ClientPresentationV3FileName = "google-gemini-client-presentation-v3.json"
	OpenClawRuntimeFileName      = "openclaw-runtime.json"
	StableChannelFileName        = "product-channel-stable.json"
	RCChannelFileName            = "product-channel-rc.json"
	ChannelCheckFileName         = "product-channel-check.json"
	UpdateSettingsFileName       = "update-settings.json"
)

// DataFileNames returns the exact canonical data targets, excluding the lock.
func DataFileNames() []string {
	return []string{StateFileName, CatalogFileName, CatalogProvenanceFileName, QuotaFileName,
		ClientPresentationV3FileName,
		OpenClawRuntimeFileName, StableChannelFileName, RCChannelFileName, ChannelCheckFileName, UpdateSettingsFileName}
}
