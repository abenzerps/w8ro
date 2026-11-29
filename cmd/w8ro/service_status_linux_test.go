//go:build linux

package main

import (
	"bytes"
	"testing"

	w8runtime "github.com/abenzerps/w8ro/internal/runtime"
)

// defaultServiceFakeReport is the platform-shaped status report the untagged
// service command tests feed through the platform renderer.
func defaultServiceFakeReport() w8runtime.StatusReport {
	return w8runtime.StatusReport{
		Lifecycle:  w8runtime.StatusInstalledLoadedRunning,
		Enablement: w8runtime.EnablementEnabled,
	}
}

func TestRenderServiceStatusLinuxByteExact(t *testing.T) {
	lifecycles := []w8runtime.LifecycleStatus{
		w8runtime.StatusInstalledLoadedRunning,
		w8runtime.StatusInstalledLoadedNotRunning,
		w8runtime.StatusInstalledNotLoaded,
		w8runtime.StatusNotInstalled,
	}
	for _, lifecycle := range lifecycles {
		for _, enablement := range []w8runtime.Enablement{
			w8runtime.EnablementEnabled,
			w8runtime.EnablementDisabled,
		} {
			text, ok := renderServiceStatus(w8runtime.StatusReport{
				Lifecycle:  lifecycle,
				Enablement: enablement,
			})
			expected := "service status " + string(lifecycle) +
				" enablement=" + string(enablement) + "\n"
			if !ok || text != expected {
				t.Fatalf("render(%q, %q) = %q, %v", lifecycle, enablement, text, ok)
			}
		}
	}
}

func TestRenderServiceStatusLinuxFailsClosed(t *testing.T) {
	cases := []w8runtime.StatusReport{
		{},
		{Lifecycle: w8runtime.LifecycleStatus("unknown"), Enablement: w8runtime.EnablementEnabled},
		{Lifecycle: w8runtime.StatusInstalledLoadedRunning},
		{Lifecycle: w8runtime.StatusInstalledLoadedRunning, Enablement: w8runtime.Enablement("other")},
	}
	for _, report := range cases {
		if text, ok := renderServiceStatus(report); ok || text != "" {
			t.Fatalf("render(%+v) = %q, %v; want fail-closed", report, text, ok)
		}
	}
}

func TestServiceCommandStatusLineLinux(t *testing.T) {
	service := &serviceCLIFakeService{
		report: w8runtime.StatusReport{
			Lifecycle:  w8runtime.StatusInstalledLoadedRunning,
			Enablement: w8runtime.EnablementEnabled,
		},
	}
	composer := &serviceCLIFakeComposer{service: service}
	var stdout, stderr bytes.Buffer
	code := runServiceCommand([]string{"status"}, &stdout, &stderr, composer)
	if code != 0 || stderr.Len() != 0 ||
		stdout.String() != "service status installed_loaded_running enablement=enabled\n" {
		t.Fatalf("status = %d/%q/%q", code, stdout.String(), stderr.String())
	}

	failing := &serviceCLIFakeService{
		report: w8runtime.StatusReport{
			Lifecycle: w8runtime.StatusInstalledLoadedRunning,
		},
	}
	stdout.Reset()
	stderr.Reset()
	code = runServiceCommand(
		[]string{"status"},
		&stdout,
		&stderr,
		&serviceCLIFakeComposer{service: failing},
	)
	if code != 1 || stdout.Len() != 0 || stderr.String() != "w8ro: runtime_unavailable\n" {
		t.Fatalf("invalid report = %d/%q/%q", code, stdout.String(), stderr.String())
	}
}
