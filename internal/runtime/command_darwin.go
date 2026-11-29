//go:build darwin

package runtime

// NewExecCommandPort returns the launchctl execution boundary.
func NewExecCommandPort() CommandPort {
	return &systemCommandPort{path: LaunchctlPath, grace: commandTerminationGrace}
}
