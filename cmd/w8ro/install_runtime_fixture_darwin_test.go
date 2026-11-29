//go:build darwin

package main

import (
	"os"
	"path/filepath"
	"testing"
)

func newPreparationFixture(t *testing.T) *preparationFixture {
	t.Helper()
	home := platformServiceHarnessHome(t)
	t.Setenv("HOME", home)
	if err := os.Mkdir(filepath.Join(home, "Library"), 0o700); err != nil {
		t.Fatal(err)
	}
	binaryPath := filepath.Join(home, ".local", "bin", "w8ro")
	if err := os.MkdirAll(filepath.Dir(binaryPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binaryPath, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	fixture := &preparationFixture{
		t:     t,
		home:  home,
		inner: &serviceHarnessCommand{},
	}
	fixture.resetRecorder()
	return fixture
}

func (fixture *preparationFixture) mutatingCalls() []string {
	mutations := make([]string, 0)
	for _, call := range fixture.recorder.commandArguments() {
		if len(call) == 0 || call[0] == "print" {
			continue
		}
		mutations = append(mutations, call[0])
	}
	return mutations
}
