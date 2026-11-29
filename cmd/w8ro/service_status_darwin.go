//go:build darwin

package main

import (
	w8runtime "github.com/abenzerps/w8ro/internal/runtime"
)

// renderServiceStatus owns the macOS status surface. The accepted Darwin
// contract is byte-exact and carries no enablement suffix; any other report
// shape fails closed before a single byte is written.
func renderServiceStatus(report w8runtime.StatusReport) (string, bool) {
	if !validRuntimeStatus(report.Lifecycle) || report.Enablement != "" {
		return "", false
	}
	return "service status " + string(report.Lifecycle) + "\n", true
}
