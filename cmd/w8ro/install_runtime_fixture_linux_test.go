//go:build linux

package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	w8runtime "github.com/abenzerps/w8ro/internal/runtime"
)

func newPreparationFixture(t *testing.T) *preparationFixture {
	t.Helper()
	home := linuxServiceHarnessHome(t)
	t.Setenv("HOME", home)
	binaryPath := filepath.Join(home, ".local", "bin", "w8ro")
	if err := os.MkdirAll(filepath.Dir(binaryPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binaryPath, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	unitDirectory := filepath.Join(home, ".config", "systemd", "user")
	command := &linuxServiceHarnessCommand{
		unitPath:  filepath.Join(unitDirectory, w8runtime.UnitName),
		wantsPath: filepath.Join(unitDirectory, "default.target.wants", w8runtime.UnitName),
	}
	fixture := &preparationFixture{
		t:     t,
		home:  home,
		inner: command,
	}
	fixture.resetRecorder()
	return fixture
}

func (fixture *preparationFixture) mutatingCalls() []string {
	mutations := make([]string, 0)
	for _, call := range fixture.recorder.commandArguments() {
		if len(call) < 2 || call[0] != "--user" || call[1] == "show" {
			continue
		}
		mutations = append(mutations, call[1])
	}
	return mutations
}

// stopAndDisable moves the fake manager to a loaded, stopped and disabled
// service while the exact unit stays on disk.
func (fixture *preparationFixture) stopAndDisable() {
	command, ok := fixture.inner.(*linuxServiceHarnessCommand)
	if !ok {
		fixture.t.Fatalf("unexpected command port %T", fixture.inner)
	}
	command.mu.Lock()
	defer command.mu.Unlock()
	command.active = "inactive"
	command.sub = "dead"
	if err := os.Remove(command.wantsPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		fixture.t.Fatal(err)
	}
	command.enabled = false
}
