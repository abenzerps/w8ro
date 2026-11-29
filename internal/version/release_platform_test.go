//go:build heavy

package version

import (
	"debug/macho"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

func TestReleaseMacOSMinimumMatchesInstaller(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the darwin/arm64 release artifact")
	}
	parallelVersionTest(t)
	repository, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	commit := strings.TrimSpace(runReleaseTestCommand(t, repository, nil, "git", "rev-parse", "HEAD"))
	timestamp := strings.TrimSpace(runReleaseTestCommand(t, repository, nil, "git", "show", "-s", "--format=%ct", commit))
	workspace := t.TempDir()
	cache, temporary := filepath.Join(workspace, "cache"), filepath.Join(workspace, "tmp")
	artifact := filepath.Join(workspace, "w8ro-darwin-arm64")
	if !runDarwinReleaseBuild(t, repository, releaseTestEnvironment(t, cache, temporary), filepath.Join(repository, "scripts", "build-artifact"),
		"--repository-root", repository, "--output", artifact, "--source-commit", commit, "--version", releaseFixtureVersion, "--source-date-epoch", timestamp,
		"--goos", "darwin", "--goarch", "arm64", "--goarm64", "v8.0", "--gocache", cache, "--gotmpdir", temporary) {
		return
	}
	assertReleaseMacOSMinimumMatchesInstaller(t, repository, artifact)
}

// assertReleaseMacOSMinimumMatchesInstaller is shared by the lightweight
// release fixture and the distinct complete-product source build.
func assertReleaseMacOSMinimumMatchesInstaller(t *testing.T, repository, artifact string) {
	t.Helper()
	source := string(readReleaseTestFile(t, filepath.Join(repository, "scripts", "productrelease", "installer.sh.tmpl")))
	matches := regexp.MustCompile(`minimum_macos_major=([0-9]+)`).FindAllStringSubmatch(source, -1)
	if len(matches) != 1 {
		t.Fatal("installer must declare one macOS minimum major")
	}
	minimum, err := strconv.ParseUint(matches[0][1], 10, 32)
	if err != nil {
		t.Fatal(err)
	}
	binary, err := macho.Open(artifact)
	if err != nil {
		t.Fatal(err)
	}
	defer binary.Close()
	found := 0
	for _, load := range binary.Loads {
		raw := load.Raw()
		if len(raw) < 8 || binary.ByteOrder.Uint32(raw[:4]) != 0x32 {
			continue
		} // LC_BUILD_VERSION
		if len(raw) < 24 {
			t.Fatal("truncated LC_BUILD_VERSION")
		}
		if platform := binary.ByteOrder.Uint32(raw[8:12]); platform != 1 {
			t.Fatalf("Mach-O platform = %d, want macOS", platform)
		}
		major := binary.ByteOrder.Uint32(raw[12:16]) >> 16
		if uint64(major) != minimum {
			t.Fatalf("installer macOS major %d differs from release minos major %d", minimum, major)
		}
		t.Logf("installer_macos_major=%d release_minos_major=%d", minimum, major)
		found++
	}
	if found != 1 {
		t.Fatalf("LC_BUILD_VERSION count = %d, want 1", found)
	}
}
