//go:build darwin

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
		Lifecycle: w8runtime.StatusInstalledLoadedRunning,
	}
}

func TestRenderServiceStatusDarwinByteExact(t *testing.T) {
	lifecycles := []w8runtime.LifecycleStatus{
		w8runtime.StatusInstalledLoadedRunning,
		w8runtime.StatusInstalledLoadedNotRunning,
		w8runtime.StatusInstalledNotLoaded,
		w8runtime.StatusNotInstalled,
	}
	for _, lifecycle := range lifecycles {
		text, ok := renderServiceStatus(w8runtime.StatusReport{Lifecycle: lifecycle})
		if !ok || text != "service status "+string(lifecycle)+"\n" {
			t.Fatalf("render(%q) = %q, %v", lifecycle, text, ok)
		}
	}
}

func TestRenderServiceStatusDarwinFailsClosed(t *testing.T) {
	cases := []w8runtime.StatusReport{
		{},
		{Lifecycle: w8runtime.LifecycleStatus("unknown")},
		{Lifecycle: w8runtime.StatusInstalledLoadedRunning, Enablement: w8runtime.EnablementEnabled},
	}
	for _, report := range cases {
		if text, ok := renderServiceStatus(report); ok || text != "" {
			t.Fatalf("render(%+v) = %q, %v; want fail-closed", report, text, ok)
		}
	}
}

func TestServiceCommandStatusLineDarwin(t *testing.T) {
	service := &serviceCLIFakeService{}
	composer := &serviceCLIFakeComposer{service: service}
	var stdout, stderr bytes.Buffer
	code := runServiceCommand([]string{"status"}, &stdout, &stderr, composer)
	if code != 0 || stderr.Len() != 0 ||
		stdout.String() != "service status installed_loaded_running\n" {
		t.Fatalf("status = %d/%q/%q", code, stdout.String(), stderr.String())
	}
}
