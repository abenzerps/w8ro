//go:build heavy

package main

import (
	"bytes"
	"debug/buildinfo"
	"debug/elf"
	"debug/macho"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/productchannel"
	"github.com/abenzerps/w8ro/internal/providers"
)

func copyBuildSource(t *testing.T, source, destination string) {
	t.Helper()
	info, err := os.Lstat(source)
	if err != nil {
		t.Fatal(err)
	}
	if info.IsDir() {
		if err := os.MkdirAll(destination, 0o700); err != nil {
			t.Fatal(err)
		}
		entries, err := os.ReadDir(source)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			copyBuildSource(t, filepath.Join(source, e.Name()), filepath.Join(destination, e.Name()))
		}
		return
	}
	if !info.Mode().IsRegular() {
		t.Fatal("nonregular source fixture")
	}
	data, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(destination, data, info.Mode().Perm()); err != nil {
		t.Fatal(err)
	}
}
func TestBuildSignSentinelEndToEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("builds two real sentinel-bound release artifacts")
	}
	started := time.Now()
	// Resolve the test toolchain/cache before replacing HOME with a test-owned root.
	goPath := filepath.Join(runtime.GOROOT(), "bin", "go") //nolint:staticcheck // Use the test's pinned compiler before any relocation.
	query := exec.Command(goPath, "env", "GOMODCACHE")
	cache, err := query.Output()
	if err != nil {
		t.Fatal("local module cache unavailable")
	}
	cfg, _, home := testConfiguration(t)
	t.Setenv("GOMODCACHE", strings.TrimSpace(string(cache)))
	t.Setenv("PATH", filepath.Dir(goPath)+":/usr/bin:/bin")
	root := filepath.Join(home, "source")
	source, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	for _, relative := range []string{".gitignore", "go.mod", "go.sum", "cmd/w8ro", "cmd/w8binder", "internal", "scripts/build-artifact"} {
		copyBuildSource(t, filepath.Join(source, relative), filepath.Join(root, relative))
	}
	buildGit(t, root, "init", "-q")
	buildGit(t, root, "add", ".")
	buildGit(t, root, "commit", "-qm", "isolated sentinel source")
	commit := buildGit(t, root, "rev-parse", "HEAD")
	profiles := filepath.Join(home, "profiles")
	if err := os.Mkdir(profiles, 0o700); err != nil {
		t.Fatal(err)
	}
	spec := providers.Specs()[0]
	raw, err := json.Marshal(map[string]any{"schema_version": 1, "provider": spec.Provider, "profile_id": spec.ProfileID, "profile_version": spec.ProfileVersion, "values": map[string]string{"client_id": "SENTINEL_RELEASE_CLIENT_ID", "client_secret": buildSentinel}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profiles, spec.Provider+".json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.build = buildConfiguration{directory: root, getenv: func(string) string { return "" }}
	writeTestRecord(t, cfg)
	options := buildOptions{buildTestCommitVersion, profiles, filepath.Join(home, "release")}
	var output bytes.Buffer
	buildErr := run(buildArgs(options), &output, cfg)
	if runtime.GOOS != "darwin" {
		assertOperationCode(t, buildErr, "binder_toolchain_compile_failed")
		if _, err := os.Lstat(options.output); !os.IsNotExist(err) {
			t.Fatal("rejected darwin build published release output")
		}
		assertBuildWorkspacesRemoved(t, home)
		return
	}
	if buildErr != nil {
		t.Fatalf("sentinel build: %v", buildErr)
	}
	for _, target := range releaseTargets {
		path := filepath.Join(options.output, target.name)
		if target.goos == "darwin" {
			command := exec.Command("/usr/bin/codesign", "--verify", "--strict", path)
			if out, err := command.CombinedOutput(); err != nil {
				t.Fatalf("bound signature: %v: %s", err, out)
			}
			command = exec.Command("/usr/bin/codesign", "-dv", path)
			out, err := command.CombinedOutput()
			if err != nil || !bytes.Contains(out, []byte("\nIdentifier=w8ro\n")) || !bytes.Contains(out, []byte("\nSignature=adhoc\n")) {
				t.Fatalf("bound signature identity: %v: %s", err, out)
			}
		}
		t.Run(target.name+"/NoDWARFAndValidMetadata", func(t *testing.T) {
			assertBuildBinaryHasNoDWARF(t, path, target)
			if err := verifyBuildBinary(path, target, options.version, commit); err != nil {
				t.Fatal(err)
			}
		})
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, sentinel := range []string{"SENTINEL_RELEASE_CLIENT_ID", buildSentinel} {
			if bytes.Contains(data, []byte(sentinel)) {
				t.Fatal("literal credential leaked into binary")
			}
		}
		info, err := buildinfo.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		hasFlags := false
		for _, setting := range info.Settings {
			if setting.Key == "-ldflags" {
				hasFlags = true
			}
		}
		t.Logf("metadata target=%s ldflags_recorded=%t", target.name, hasFlags)
	}
	if err := run([]string{"installer", "--release-dir", options.output, "--artifact-root", "https://w8ro.com/releases"}, io.Discard, cfg); err != nil {
		t.Fatal("bound build-to-installer:", err)
	}
	createTestKey(t, cfg)
	signing := signOptions{channel: "rc", version: options.version, minimum: "v0.1.0", darwin: filepath.Join(options.output, releaseTargets[0].name), linux: filepath.Join(options.output, releaseTargets[1].name), root: "https://w8ro.com/releases", notesURL: "https://w8ro.com/notes", output: options.output, validFor: time.Hour, firstRC: true}
	if err := run(signArgs(signing), io.Discard, cfg); err != nil {
		t.Fatal(err)
	}
	verified := verifyOutput(t, cfg, options.output, "rc", productchannel.Floor{})
	for i, platform := range []string{"darwin-arm64", "linux-amd64"} {
		got, ok := verified.Artifact(platform)
		if !ok {
			t.Fatal("signed artifact missing")
		}
		want, err := artifactFromFile(filepath.Join(options.output, releaseTargets[i].name), got.URL)
		if err != nil || got != want {
			t.Fatal("signed tuple differs from built binary")
		}
	}
	assertBuildWorkspacesRemoved(t, home)
	if buildGit(t, root, "status", "--porcelain") != "" {
		t.Fatal("sentinel source mutated")
	}
	t.Logf("sentinel build-to-sign duration=%s", time.Since(started))
}

func assertBuildWorkspacesRemoved(t *testing.T, home string) {
	t.Helper()
	entries, err := os.ReadDir(home)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".productrelease-") {
			t.Fatal("private build workspace retained")
		}
	}
}

func assertBuildBinaryHasNoDWARF(t *testing.T, path string, target buildTarget) {
	t.Helper()
	switch target.goos {
	case "linux":
		file, err := elf.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = file.Close() }()
		for _, section := range file.Sections {
			if strings.HasPrefix(section.Name, ".debug_") || strings.HasPrefix(section.Name, ".zdebug_") {
				t.Fatalf("release binary contains DWARF section %s", section.Name)
			}
		}
	case "darwin":
		file, err := macho.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = file.Close() }()
		for _, load := range file.Loads {
			if segment, ok := load.(*macho.Segment); ok && segment.Name == "__DWARF" {
				t.Fatal("release binary contains a DWARF segment")
			}
		}
		for _, section := range file.Sections {
			if section.Seg == "__DWARF" || strings.HasPrefix(section.Name, "__debug_") || strings.HasPrefix(section.Name, "__zdebug_") {
				t.Fatalf("release binary contains DWARF section %s,%s", section.Seg, section.Name)
			}
		}
	default:
		t.Fatalf("unsupported release target %s", target.goos)
	}
}
