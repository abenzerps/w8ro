//go:build heavy && !channeltest

package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestProductionBinderRehearsalIsolation(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "w8binder")
	c := exec.Command("go", "build", "-o", binary, ".")
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	raw, err := os.ReadFile(binary)
	if err != nil {
		t.Fatal(err)
	}
	for _, marker := range []string{"main.rehearsalOrigin", "main.rehearsalCA", "--test-channel-origin", "--test-channel-ca", "ValidateTestChannel"} {
		if bytes.Contains(raw, []byte(marker)) {
			t.Fatal("production binder contains test surface", marker)
		}
	}
}
func TestBinderRehearsalBoundBuild(t *testing.T) {
	c := exec.Command("go", "test", "-count=1", "-tags=heavy,channeltest", "-run=^TestRehearsalBoundBuild$", ".")
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("sentinel rehearsal binder: %v %s", err, out)
	} else {
		t.Log(string(out))
	}
}
