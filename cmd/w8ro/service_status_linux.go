//go:build linux

package main

import (
	w8runtime "github.com/abenzerps/w8ro/internal/runtime"
)

// renderServiceStatus owns the Linux status surface. The suffix is written
// exactly once and only for a fully valid report; readiness is not part of
// this surface and remains owned by `w8ro gateway status`.
func renderServiceStatus(report w8runtime.StatusReport) (string, bool) {
	if !validRuntimeStatus(report.Lifecycle) || !report.Enablement.Validate() {
		return "", false
	}
	return "service status " + string(report.Lifecycle) +
		" enablement=" + string(report.Enablement) + "\n", true
}
