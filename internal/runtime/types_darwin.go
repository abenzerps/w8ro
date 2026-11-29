//go:build darwin

package runtime

const (
	Label             = "com.w8ro.gateway"
	PlistName         = Label + ".plist"
	LaunchctlPath     = "/bin/launchctl"
	maxPlistBytes     = 16 << 10
	maxCommandOutput  = 64 << 10
	notLoadedExitCode = 113
)
