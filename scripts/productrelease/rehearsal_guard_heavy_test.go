//go:build heavy && (darwin || linux)

package main

import (
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestReleaseRefusesRehearsalBinary(t *testing.T) {
	binary := installerBuildCommand(t, "channeltest")
	cfg, _, home := testConfiguration(t)
	o := testOptions(t, home)
	o.darwin = binary
	cfg.home = func() (string, error) { t.Fatal("signer touched key before rejecting test binary"); return "", nil }
	if err := verifyBuildBinary(binary, releaseTargets[0], o.version, "SENTINEL"); err == nil || err.Error() != "test_artifact_refused" {
		t.Fatal("build accepted tagged binary")
	}
	raw, err := os.ReadFile(binary)
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range releaseTargets {
		if err := os.WriteFile(filepath.Join(home, target.name), raw, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := writeBuildInventory(home, o.version, "SENTINEL", cfg.files); err == nil {
		t.Fatal("inventory accepted tagged binary")
	}
	if err := signChannels(cfg, o, io.Discard); err == nil {
		t.Fatal("signer accepted tagged binary")
	}
}
