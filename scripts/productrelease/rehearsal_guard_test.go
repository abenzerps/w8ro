package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReleaseRefusesRehearsalArtifacts(t *testing.T) {
	t.Parallel()
	for _, marker := range []string{"channeltest", "bootstraptest", "github.com/abenzerps/w8ro/internal/update.TestOrigin", "github.com/abenzerps/w8ro/internal/update.TestCA", "main.rehearsalOrigin", "main.rehearsalCA"} {
		t.Run(marker, func(t *testing.T) {
			t.Parallel()
			cfg, _, home := testConfiguration(t)
			o := testOptions(t, home)
			os.WriteFile(o.darwin, append(bytes.Repeat([]byte{'a'}, 65530), []byte(marker)...), 0600)
			if err := verifyBuildBinary(o.darwin, releaseTargets[0], o.version, strings.Repeat("a", 40)); err == nil || err.Error() != "test_artifact_refused" {
				t.Fatal("build accepted test artifact")
			}
			markerBytes, _ := os.ReadFile(o.darwin)
			os.WriteFile(filepath.Join(home, "w8ro-darwin-arm64"), markerBytes, 0700)
			os.WriteFile(filepath.Join(home, "w8ro-linux-amd64"), []byte("SENTINEL"), 0700)
			if err := writeBuildInventory(filepath.Dir(o.darwin), o.version, strings.Repeat("a", 40), cfg.files); err == nil {
				t.Fatal("inventory accepted test artifact")
			}
			if _, err := measureBuildArtifact(o.darwin); err == nil {
				t.Fatal("measure accepted test artifact")
			}
			cfg.home = func() (string, error) { t.Fatal("signing key accessed before rejection"); return "", nil }
			if err := signChannels(cfg, o, io.Discard); err == nil {
				t.Fatal("sign accepted test artifact")
			}
			entries, _ := os.ReadDir(o.output)
			if len(entries) != 0 {
				t.Fatal("wrote signing output")
			}
		})
	}
}
func TestReleaseBuildRefusesTestInputs(t *testing.T) {
	t.Parallel()
	base := []string{"--version", "v1.0.0-alpha.2", "--profiles-dir", "/SENTINEL/profiles", "--output-dir", "/SENTINEL/output"}
	for _, extra := range [][]string{{"--tags", "channeltest"}, {"--tags", "bootstraptest"}, {"--test-channel-origin", "https://127.0.0.1:18443"}, {"--test-channel-ca", "SENTINEL"}, {"--ldflags", "-X SENTINEL"}} {
		if _, err := parseBuild(append(append([]string(nil), base...), extra...)); err == nil {
			t.Fatal("test build option admitted")
		}
	}
}
