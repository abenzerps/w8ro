//go:build heavy

package lifecycle

import (
	"context"
	"crypto/sha256"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	w8runtime "github.com/abenzerps/w8ro/internal/runtime"
)

func TestRealBinaryIdentityInRestrictedEnvironment(t *testing.T) {
	if testing.Short() {
		t.Skip("real binary build")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	workspace := t.TempDir()
	binary := filepath.Join(workspace, "w8ro")
	// This test adds real stage/identity checks to an existing product build;
	// independent cold caches belong to the release reproducibility checks.
	cache, temporary := os.Getenv("GOCACHE"), filepath.Join(workspace, "tmp")
	if cache == "" {
		t.Fatal("isolated Go cache unavailable")
	}
	if err := os.Mkdir(temporary, 0o700); err != nil {
		t.Fatal(err)
	}
	repository, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	identity := Identity{"v1.0.0", strings.Repeat("a", 40)}
	goarm64 := ""
	if runtime.GOARCH == "arm64" {
		goarm64 = "v8.0"
	}
	command := exec.CommandContext(ctx, filepath.Join(repository, "scripts", "build-artifact"),
		"--repository-root", repository, "--output", binary, "--source-commit", identity.Revision,
		"--version", identity.Version, "--source-date-epoch", "1785542400", "--goos", runtime.GOOS,
		"--goarch", runtime.GOARCH, "--goarm64", goarm64, "--gocache", cache, "--gotmpdir", temporary)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("build %v: %s", err, output)
	}
	// This is our freshly built candidate; foreign-process bounds have their
	// own protocol tests and do not own its first-execution allowance.
	id, err := inspectCandidateIdentity(ctx, binary, runCandidateIdentity)
	if err != nil || id != identity {
		t.Fatalf("real identity %v/%v", id, err)
	}
	if runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" {
		t.Run("SignedInstallReplacementAndRollback", func(t *testing.T) {
			assertSignedLifecycleTransitions(t, ctx, binary, identity)
		})
	}
}

func assertSignedLifecycleTransitions(t *testing.T, ctx context.Context, binary string, identity Identity) {
	t.Helper()
	root := t.TempDir()
	legacy := filepath.Join(root, "legacy")
	data, err := os.ReadFile(binary)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacy, data, 0o700); err != nil {
		t.Fatal(err)
	}
	command := exec.CommandContext(ctx, "/usr/bin/codesign", "--force", "--sign", "-", "--identifier", "a.out", "--timestamp=none", legacy)
	command.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + root, "TMPDIR=" + root, "CODESIGN_ALLOCATE=/usr/bin/codesign_allocate"}
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("legacy signature fixture: %v: %s", err, output)
	}
	f := newFixture(t)
	f.installer.Candidate, f.installer.Run = identity, nil
	f.installer.Probe = func(context.Context) Health {
		if f.service.status.Lifecycle == w8runtime.StatusInstalledLoadedRunning {
			return Health{Valid: true, Ready: true, Serving: true, Identity: identity}
		}
		return Health{Refused: true}
	}
	assertSignature := func(path, identifier string) {
		t.Helper()
		verify := exec.CommandContext(ctx, "/usr/bin/codesign", "--verify", "--strict", path)
		if output, err := verify.CombinedOutput(); err != nil {
			t.Fatalf("staged signature: %v: %s", err, output)
		}
		display := exec.CommandContext(ctx, "/usr/bin/codesign", "-dv", path)
		output, err := display.CombinedOutput()
		if err != nil || !strings.Contains(string(output), "\nIdentifier="+identifier+"\n") {
			t.Fatalf("staged signature identity: %v: %s", err, output)
		}
	}
	for _, artifact := range []struct{ path, identifier string }{{legacy, "a.out"}, {binary, "w8ro"}} {
		assertSignature(artifact.path, artifact.identifier)
		// The generic fake Install method also sets Linux enablement. Darwin
		// transaction records deliberately carry no enablement field.
		f.service.status.Enablement = ""
		f.installer.Source = artifact.path
		if err := f.installer.Install(ctx); err != nil {
			t.Fatalf("signed install/replacement: %v", err)
		}
		assertSignature(f.target(), artifact.identifier)
		f.noStages()
	}
	lease, err := Acquire(ctx, f.installer.Home)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lease.Close() }()
	stage, err := lease.CreateRollbackStage(ctx, sha256.Sum256(data))
	if err != nil || stage == nil {
		t.Fatalf("signed rollback stage: %v", err)
	}
	stagePath := filepath.Join(filepath.Dir(f.target()), stage.Name)
	file, err := lease.StageFile(ctx, stage)
	if err != nil {
		t.Fatal(err)
	}
	err = CheckPlatform(file, f.installer.Platform)
	_ = file.Close()
	if err != nil {
		t.Fatal("signed rollback header rejected", err)
	}
	got, isLegacy, err := InspectRollbackCandidate(ctx, stagePath, nil)
	if err != nil || isLegacy || got != identity {
		t.Fatalf("signed rollback identity: %v/%t/%v", got, isLegacy, err)
	}
	assertSignature(stagePath, "a.out")
	installed, _, err := lease.OpenInstalled(ctx)
	if err != nil || installed == nil {
		t.Fatalf("open installed artifact: %v", err)
	}
	defer func() { _ = installed.Close() }()
	from := ReplacementFrom{Identity: identity, SHA256: sha256.Sum256(data), File: installed, Prior: f.service.status}
	if err := f.installer.replacement().Replace(ctx, lease, stage, from, identity); err != nil {
		t.Fatalf("signed rollback replacement: %v", err)
	}
	assertSignature(f.target(), "a.out")
	f.noStages()
}
