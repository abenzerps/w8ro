//go:build openclaw_e2e

package openclaw

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/config"
)

func TestModelListSyncRealConfigLoader(t *testing.T) {
	bin, err := resolveOpenClawBinary()
	if err != nil {
		t.Fatalf("openclaw_runtime_unavailable: %v", err)
	}
	root, env := setupIsolatedE2EProfile(t)
	profile := buildDarwinSandboxProfile(0) // Kernel denies all outbound network.
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	version, err := detectOpenClawVersion(ctx, profile, bin, env)
	if err != nil || version != expectedOpenClawVersion {
		t.Fatalf("openclaw_revision_mismatch: version=%q error=%v", version, err)
	}
	realBin, err := filepath.EvalSymlinks(bin)
	if err != nil {
		t.Fatal(err)
	}
	buildBytes, err := os.ReadFile(filepath.Join(filepath.Dir(realBin), "dist", "build-info.json"))
	if err != nil {
		t.Fatalf("openclaw_provenance_unavailable: %v", err)
	}
	var build struct {
		Version string `json:"version"`
		Commit  string `json:"commit"`
	}
	if json.Unmarshal(buildBytes, &build) != nil || build.Version != "2026.7.1-2" || build.Commit != "0790d9f593ad30c940ed93b5872a8cf6d6f3cf8c" {
		t.Fatal("openclaw_revision_mismatch")
	}
	path := filepath.Join(root, "openclaw.json")
	initial, err := spliceConnected(nil, nil, []byte(testGatewayKey), []ModelDescriptor{{ID: "old", Name: "Old"}}, config.GatewayBaseURL())
	if err != nil {
		t.Fatal(err)
	}
	legacy := bytes.Replace(initial, []byte(`,"auth":"api-key"`), nil, 1)
	if bytes.Equal(legacy, initial) {
		t.Fatal("current provider is missing auth")
	}
	if err = os.WriteFile(path, legacy, 0o600); err != nil {
		t.Fatal(err)
	}
	validator := newCLIValidator("/usr/bin/sandbox-exec", []string{"-p", profile, bin}, root, env)
	desired := presentationSyncModels()
	p := mustTestPortWithResolver(t, path, validator, staticTestResolver{snapshot: ModelSnapshot{Available: true, Models: desired}}).(*platformPort)
	status, err := p.SynchronizeModelList(ctx, newTestCoordinator(t))
	if err != nil || status != app.PlatformModelListCurrent {
		t.Fatalf("openclaw_model_sync_rejected: %s %v", status, err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(legacy, after) {
		t.Fatal("list not updated")
	}
	// Also validate the committed bytes through the same real loader.
	if err = validator.Validate(ctx, after); err != nil {
		t.Fatalf("openclaw_committed_config_rejected: %v", err)
	}
	var auth string
	if err = json.Unmarshal(runOpenClawConfigCLI(t, ctx, profile, bin, root, env, "config", "get", `models.providers["w8ro.com"].auth`, "--json"), &auth); err != nil || auth != "api-key" {
		t.Fatalf("loader did not confirm the synchronized provider auth: %v", err)
	}
	t.Logf("version=%s outbound_network=denied disposable_HOME=true updated_config_accepted=true auth=api-key", version)
}

func TestOwnedProviderLimitsRealConfigLoader(t *testing.T) {
	bin := os.Getenv("W8RO_OPENCLAW_CONFIG_LOADER_BINARY")
	if bin == "" {
		t.Skip("set W8RO_OPENCLAW_CONFIG_LOADER_BINARY to the pinned config validator")
	}
	if !filepath.IsAbs(bin) {
		t.Fatal("config validator path must be absolute")
	}
	profileBase := os.Getenv("W8RO_OPENCLAW_CONFIG_LOADER_PROFILE")
	if !filepath.IsAbs(profileBase) {
		t.Fatal("config validator requires a disposable profile directory")
	}
	t.Setenv("TMPDIR", profileBase)
	realBin, err := filepath.EvalSymlinks(bin)
	if err != nil {
		t.Fatal(err)
	}
	buildBytes, err := os.ReadFile(filepath.Join(filepath.Dir(realBin), "dist", "build-info.json"))
	if err != nil {
		t.Fatal(err)
	}
	var build struct{ Version, Commit string }
	if json.Unmarshal(buildBytes, &build) != nil || build.Version != "2026.11.5" || build.Commit != "e13cf15ece9bbd969b7362927c315362c90c97ff" {
		t.Fatal("config validator build does not match the pinned version and revision")
	}

	root, env := setupIsolatedE2EProfile(t)
	t.Logf("version=%s revision=%s disposable_profile=%s network_outbound=denied", build.Version, build.Commit, root)
	profile := buildDarwinSandboxProfile(0)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	run := func(args ...string) []byte {
		t.Helper()
		return runOpenClawConfigCLI(t, ctx, profile, bin, root, env, args...)
	}
	version := strings.TrimSpace(string(run("--version")))
	if version != "OpenClaw 2026.11.5" && !strings.HasPrefix(version, "OpenClaw 2026.11.5 (") {
		t.Fatal("validator reported an unexpected version")
	}
	large, err := NewTokenLimit(262144)
	if err != nil {
		t.Fatal(err)
	}
	small, err := NewTokenLimit(32768)
	if err != nil {
		t.Fatal(err)
	}
	largeContext, err := NewContextLimit(1048576)
	if err != nil {
		t.Fatal(err)
	}
	smallContext, err := NewContextLimit(131072)
	if err != nil {
		t.Fatal(err)
	}
	models := []ModelDescriptor{
		{ID: "large", Name: "Large", ContextWindow: largeContext, OutputTokenLimit: large},
		{ID: "small", Name: "Small", ContextWindow: smallContext, OutputTokenLimit: small},
		{ID: "unknown", Name: "Unknown"},
	}
	candidate, err := spliceConnected(nil, nil, []byte(testGatewayKey), models, config.GatewayBaseURL())
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Count(candidate, []byte(`"maxTokens":`)) != 2 {
		t.Fatal("unknown output limit was authored")
	}
	if err := os.WriteFile(filepath.Join(root, "openclaw.json"), candidate, 0o600); err != nil {
		t.Fatal(err)
	}
	var validation struct{ Valid bool }
	if err := json.Unmarshal(run("config", "validate", "--json"), &validation); err != nil || !validation.Valid {
		t.Fatalf("validator did not confirm the generated config: %v", err)
	}
	const provider = `models.providers["w8ro.com"]`
	var auth string
	if err := json.Unmarshal(run("config", "get", provider+".auth", "--json"), &auth); err != nil || auth != "api-key" {
		t.Fatalf("loader did not confirm the configured provider auth: %v", err)
	}
	var timeout uint64
	if err := json.Unmarshal(run("config", "get", provider+".timeoutSeconds", "--json"), &timeout); err != nil || timeout != 3900 {
		t.Fatalf("read-back timeoutSeconds=%d error=%v", timeout, err)
	}
	var loaded []struct {
		ID        string          `json:"id"`
		MaxTokens json.RawMessage `json:"maxTokens"`
	}
	if err := json.Unmarshal(run("config", "get", provider+".models", "--json"), &loaded); err != nil || len(loaded) != len(models) {
		t.Fatalf("model read-back count=%d error=%v", len(loaded), err)
	}
	// The loader supplies its own runtime default for the unauthored limit.
	for i, want := range []string{"262144", "32768", "32768"} {
		if loaded[i].ID != models[i].ID || string(loaded[i].MaxTokens) != want {
			t.Fatalf("model %q maxTokens=%q, want %q/%q", loaded[i].ID, loaded[i].MaxTokens, models[i].ID, want)
		}
	}
	t.Log("auth=api-key timeoutSeconds=3900 authored_maxTokens=262144,32768,absent loaded_maxTokens=262144,32768,32768")
}

func runOpenClawConfigCLI(t *testing.T, ctx context.Context, profile, bin, root string, env []string, args ...string) []byte {
	t.Helper()
	command := exec.CommandContext(ctx, "/usr/bin/sandbox-exec", append([]string{"-p", profile, bin}, args...)...)
	command.Dir = root
	command.Env = env
	stdout := newTestBoundedBuffer(maxValidatorOutputBytes)
	defer stdout.Dispose()
	stderr := newTestBoundedBuffer(maxValidatorOutputBytes)
	defer stderr.Dispose()
	command.Stdout, command.Stderr = stdout, stderr
	if err := command.Run(); err != nil || stdout.overflow || stderr.overflow {
		t.Fatalf("%q failed: %v (stdout=%dB stderr=%dB)", args, err, stdout.Len(), stderr.Len())
	}
	t.Logf("command=%q exit=0", append([]string{bin}, args...))
	return bytes.Clone(stdout.Bytes())
}
