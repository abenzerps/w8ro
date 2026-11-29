//go:build linux

package main

import (
	"bytes"
	"context"
	"github.com/abenzerps/w8ro/internal/lifecycle"
	w8runtime "github.com/abenzerps/w8ro/internal/runtime"
	"os"
	"strings"
	"testing"
)

func TestInstallExistingLinuxUnitPreservesDisabledEnablement(t *testing.T) {
	fixture := newPreparationFixture(t)
	if err := os.Remove(fixture.binaryPath()); err != nil {
		t.Fatal(err)
	}
	c := installCommandFixture(t)
	c.installer.Home = fixture.home
	service := &installServiceComposition{command: fixture.recorder}
	c.installer.Service = service
	c.installer.Probe = func(ctx context.Context) lifecycle.Health {
		status, err := service.Status(ctx)
		if err != nil {
			return lifecycle.Health{}
		}
		if status.Lifecycle != w8runtime.StatusInstalledLoadedRunning {
			return lifecycle.Health{Refused: true}
		}
		return lifecycle.Health{Valid: true, Ready: true, Serving: true, Identity: c.installer.Candidate}
	}
	var out, stderr bytes.Buffer
	if code := runInstallCommand([]string{"--no-launch"}, strings.NewReader(""), &out, &stderr, c); code != 0 {
		t.Fatalf("first install %d %s", code, out.String())
	}
	fixture.stopAndDisable()
	fixture.resetRecorder()
	service.command = fixture.recorder
	service.adapter = nil
	out.Reset()
	if code := runInstallCommand([]string{"--no-launch"}, strings.NewReader(""), &out, &stderr, c); code != 0 {
		t.Fatalf("repair %d %s", code, out.String())
	}
	report, err := service.Status(context.Background())
	if err != nil || report.Enablement != w8runtime.EnablementDisabled {
		t.Fatal("repair enabled existing unit")
	}
	for _, args := range fixture.recorder.commandArguments() {
		for _, arg := range args {
			if arg == "enable" || arg == "disable" {
				t.Fatal("repair changed enablement")
			}
		}
	}
}
