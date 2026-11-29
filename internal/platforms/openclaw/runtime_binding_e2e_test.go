//go:build openclaw_e2e

package openclaw

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/config"
)

func TestRegisteredRuntimeValidatorChild(t *testing.T) {
	if os.Getenv("W8RO_RUNTIME_E2E_CHILD") != "1" {
		return
	}
	if os.Getenv("PATH") != servicePATH {
		t.Fatal("service PATH not exact")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	home := os.Getenv("HOME")
	store, err := newRuntimeStore(home)
	if err != nil {
		t.Fatal("runtime_store_unavailable")
	}
	binding, err := store.load(ctx)
	if err != nil {
		t.Fatal("runtime_binding_unavailable")
	}
	candidate, err := spliceConnected(nil, nil, []byte(testGatewayKey), presentationSyncModels(), config.GatewayBaseURL())
	if err != nil {
		t.Fatal("candidate_unavailable")
	}
	if err := (registeredValidator{binding: binding, tempBase: home, home: home}).Validate(ctx, candidate); err != nil {
		t.Fatal("registered_validation_failed")
	}
}

func TestRegisteredRuntimeRealValidatorInServiceEnvironment(t *testing.T) {
	bin, err := resolveOpenClawBinary()
	if err != nil {
		t.Fatal("openclaw_runtime_unavailable")
	}
	real, err := filepath.EvalSymlinks(bin)
	if err != nil {
		t.Fatal("openclaw_provenance_unavailable")
	}
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(real), "dist", "build-info.json"))
	if err != nil {
		t.Fatal("openclaw_provenance_unavailable")
	}
	var build struct {
		Version string `json:"version"`
		Commit  string `json:"commit"`
	}
	if json.Unmarshal(raw, &build) != nil || build.Version != "2026.7.1-2" || build.Commit != "0790d9f593ad30c940ed93b5872a8cf6d6f3cf8c" {
		t.Fatal("openclaw_revision_mismatch")
	}
	home, _, _ := runtimeFixture(t)
	t.Setenv("PATH", filepath.Dir(bin)+":"+os.Getenv("PATH"))
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	binding, err := resolveRuntime(ctx, home)
	if err != nil || binding.Executable != bin {
		t.Fatal("openclaw_runtime_resolution_failed")
	}
	store, err := newRuntimeStore(home)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.mutate(ctx, func() error { return nil }, &binding); err != nil {
		t.Fatal(err)
	}
	command := exec.CommandContext(ctx, "/usr/bin/sandbox-exec", "-p", buildDarwinSandboxProfile(0), os.Args[0], "-test.run=^TestRegisteredRuntimeValidatorChild$")
	command.Env = []string{"HOME=" + home, "TMPDIR=" + home, "PATH=" + servicePATH, "LC_ALL=C", "W8RO_RUNTIME_E2E_CHILD=1"}
	output, err := command.CombinedOutput()
	if err != nil || !strings.Contains(string(output), "PASS") {
		t.Fatalf("openclaw_registered_validator_failed: exit=%v", err)
	}
	t.Logf("executable=%s interpreter=%s", binding.Executable, binding.Interpreter)
	t.Log("version=OpenClaw 2026.7.1-2 revision=0790d9f system_PATH=/usr/bin:/bin:/usr/sbin:/sbin registered_validator_accepted=true disposable_HOME=true outbound_network=denied")
}
