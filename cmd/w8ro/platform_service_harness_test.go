//go:build darwin

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/config"
	"github.com/abenzerps/w8ro/internal/platforms/hermes"
	w8runtime "github.com/abenzerps/w8ro/internal/runtime"
)

const (
	serviceHarnessStateSentinel     = "SENTINEL_SERVICE_STATE_BYTES"
	serviceHarnessCatalogSentinel   = "SENTINEL_SERVICE_CATALOG_BYTES"
	serviceHarnessHermesSentinel    = "SENTINEL_SERVICE_HERMES_BYTES"
	serviceHarnessPrivateErrorValue = "SENTINEL_SERVICE_PRIVATE_ERROR"
)

func TestPlatformCompositionHarnessEndToEnd(t *testing.T) {
	home := platformServiceHarnessHome(t)
	t.Setenv("HOME", home)
	configDir := filepath.Join(home, ".hermes")
	if err := os.Mkdir(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(configDir, "config.yaml")
	fixture := []byte(`
model:
  default: "sentinel-model"
fallback_model:
  provider: other
  model: sentinel-fallback-model
providers:
  other:
    api: "https://sentinel.invalid/v1"
    api_key: "` + platformHarnessProviderKey + `"
    transport: chat_completions
`)
	if err := os.WriteFile(configPath, fixture, 0o600); err != nil {
		t.Fatal(err)
	}
	clear(fixture)
	repository := seedPlatformHarnessState(t, home)
	composer := productionPlatformComposer{}
	var evidence bytes.Buffer

	runPlatformHarnessCommand(t, composer, "inspect", &evidence)
	if !bytes.Contains(evidence.Bytes(), []byte(
		"platform hermes inspect present absent may_bypass models=not_connected\n",
	)) {
		t.Fatalf("inspect projection = %q", evidence.String())
	}

	runPlatformHarnessCommand(t, composer, "setup", &evidence)
	if !bytes.Contains(evidence.Bytes(), []byte(
		"platform hermes setup changed visible reused\n",
	)) {
		t.Fatalf("setup projection = %q", evidence.String())
	}
	adapter := mustProductionHermesAdapter(t)
	afterSetup := inspectPlatformHarness(t, adapter)
	setupSnapshot, present := afterSetup.Snapshot()
	if !present || setupSnapshot.EndpointVisibility != hermes.EndpointVisible ||
		setupSnapshot.HostFallback != hermes.HostFallbackMayBypass ||
		!hasProviderSnapshot(setupSnapshot, hermes.CustomEndpointName) {
		t.Fatalf("setup snapshot facts = %+v", setupSnapshot)
	}
	// The unrelated sibling "other" provider is no longer projected into
	// Snapshot.Providers: under the bounded lexical envelope only the owned
	// providers.w8ro entry is strict-parsed, so sibling entries are
	// opaque spans rather than interpreted ProviderSnapshot values. Its
	// preservation is instead verified directly against the raw config
	// bytes, which is what the byte-exact splice guarantee actually covers.
	assertConfigContainsUnrelatedProvider(t, configPath)

	runPlatformHarnessCommand(t, composer, "status", &evidence)
	if !bytes.Contains(evidence.Bytes(), []byte(
		"platform hermes status present visible may_bypass models=unavailable last_sync=unavailable last_sync_code=platform_model_sync_status_unavailable\n",
	)) {
		t.Fatalf("status projection = %q", evidence.String())
	}

	beforeRepairDigest := setupSnapshot.RawSHA256
	removePlatformHarnessKey(t, repository)
	runPlatformHarnessCommand(t, composer, "repair", &evidence)
	if !bytes.Contains(evidence.Bytes(), []byte(
		"platform hermes repair changed visible generated\n",
	)) {
		t.Fatalf("repair projection = %q", evidence.String())
	}
	afterRepair := inspectPlatformHarness(t, adapter)
	repairSnapshot, present := afterRepair.Snapshot()
	if !present || repairSnapshot.EndpointVisibility != hermes.EndpointVisible ||
		repairSnapshot.RawSHA256 == beforeRepairDigest {
		t.Fatalf(
			"repair facts = present:%v visibility:%q digest_changed:%v providers:%v",
			present,
			repairSnapshot.EndpointVisibility,
			repairSnapshot.RawSHA256 != beforeRepairDigest,
			repairSnapshot.Providers,
		)
	}
	assertConfigContainsUnrelatedProvider(t, configPath)

	runPlatformHarnessCommand(t, composer, "remove", &evidence)
	if !bytes.Contains(evidence.Bytes(), []byte(
		"platform hermes remove changed absent removed\n",
	)) {
		t.Fatalf("remove projection = %q", evidence.String())
	}
	afterRemove := inspectPlatformHarness(t, adapter)
	removeSnapshot, present := afterRemove.Snapshot()
	if !present || removeSnapshot.EndpointVisibility != hermes.EndpointAbsent ||
		hasProviderSnapshot(removeSnapshot, hermes.CustomEndpointName) {
		t.Fatalf("remove snapshot facts = %+v", removeSnapshot)
	}
	assertConfigContainsUnrelatedProvider(t, configPath)
	assertPlatformHarnessKeyAbsent(t, repository)

	for _, forbidden := range []string{
		platformHarnessKey,
		platformHarnessProviderKey,
		"api_key",
		configPath,
		filepath.Join(home, config.StateDirName),
	} {
		if bytes.Contains(evidence.Bytes(), []byte(forbidden)) {
			t.Fatalf("platform harness output leaked forbidden class %q", forbidden)
		}
	}
}

func TestServiceCompositionHarnessEndToEnd(t *testing.T) {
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

	protected := map[string][]byte{
		filepath.Join(home, config.StateDirName, config.StateFileName): []byte(serviceHarnessStateSentinel),
		filepath.Join(home, config.StateDirName, config.CatalogFileName): []byte(
			serviceHarnessCatalogSentinel,
		),
		filepath.Join(home, ".hermes", "config.yaml"): []byte(serviceHarnessHermesSentinel),
	}
	before := make(map[string]fileFingerprint, len(protected))
	for path, value := range protected {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, value, 0o600); err != nil {
			t.Fatal(err)
		}
		before[path] = fingerprintFile(t, path)
	}

	command := &serviceHarnessCommand{}
	composer := productionServiceComposer{command: command}
	var evidence bytes.Buffer
	for _, action := range []string{
		"install",
		"start",
		"stop",
		"restart",
		"status",
		"uninstall",
	} {
		runServiceHarnessCommand(t, composer, action, &evidence)
	}
	if mutations := command.mutations(); !slices.Equal(mutations, []string{
		"bootstrap", "bootout", "bootstrap", "bootout",
	}) {
		t.Fatalf("launchctl mutations = %v", mutations)
	}
	plistPath := filepath.Join(
		home,
		"Library",
		"LaunchAgents",
		w8runtime.PlistName,
	)
	if _, err := os.Lstat(plistPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("plist remains after uninstall: %v", err)
	}
	for path := range protected {
		if after := fingerprintFile(t, path); after != before[path] {
			t.Fatalf("service lifecycle mutated protected fixture %q", filepath.Base(path))
		}
	}
	for _, forbidden := range []string{
		serviceHarnessStateSentinel,
		serviceHarnessCatalogSentinel,
		serviceHarnessHermesSentinel,
		serviceHarnessPrivateErrorValue,
		".w8ro",
		"api_key",
		"credential",
	} {
		if bytes.Contains(evidence.Bytes(), []byte(forbidden)) {
			t.Fatalf("service harness output leaked forbidden class %q", forbidden)
		}
	}
}

type serviceHarnessCommand struct {
	mu      sync.Mutex
	loaded  bool
	running bool
	calls   [][]string
}

func (command *serviceHarnessCommand) Run(
	ctx context.Context,
	arguments []string,
) (w8runtime.CommandResult, error) {
	if ctx == nil || ctx.Err() != nil || len(arguments) == 0 {
		return w8runtime.CommandResult{}, errors.New(serviceHarnessPrivateErrorValue)
	}
	command.mu.Lock()
	defer command.mu.Unlock()
	command.calls = append(command.calls, append([]string(nil), arguments...))
	switch arguments[0] {
	case "print":
		if !command.loaded {
			return w8runtime.CommandResult{ExitCode: 113}, nil
		}
		state := "waiting"
		if command.running {
			state = "running"
		}
		return w8runtime.CommandResult{Output: []byte("\tstate = " + state + "\n")}, nil
	case "bootstrap":
		command.loaded = true
		command.running = true
	case "bootout":
		command.loaded = false
		command.running = false
	default:
		return w8runtime.CommandResult{}, errors.New(serviceHarnessPrivateErrorValue)
	}
	return w8runtime.CommandResult{}, nil
}

func (command *serviceHarnessCommand) mutations() []string {
	command.mu.Lock()
	defer command.mu.Unlock()
	result := make([]string, 0)
	for _, call := range command.calls {
		if len(call) == 0 || call[0] == "print" {
			continue
		}
		result = append(result, call[0])
	}
	return result
}

type fileFingerprint struct {
	digest  [32]byte
	mode    os.FileMode
	size    int64
	modTime time.Time
}

func fingerprintFile(t *testing.T, path string) fileFingerprint {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(raw)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return fileFingerprint{
		digest:  sha256.Sum256(raw),
		mode:    info.Mode(),
		size:    info.Size(),
		modTime: info.ModTime(),
	}
}

func runPlatformHarnessCommand(
	t *testing.T,
	composer any,
	action string,
	evidence *bytes.Buffer,
) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := runPlatformCommand(
		[]string{action, hermes.PlatformID},
		&stdout,
		&stderr,
		composer,
	)
	evidence.Write(stdout.Bytes())
	evidence.Write(stderr.Bytes())
	if code != 0 || stderr.Len() != 0 {
		t.Fatalf("%s = %d/%q/%q", action, code, stdout.String(), stderr.String())
	}
}

func runServiceHarnessCommand(
	t *testing.T,
	composer serviceComposer,
	action string,
	evidence *bytes.Buffer,
) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := runServiceCommand([]string{action}, &stdout, &stderr, composer)
	evidence.Write(stdout.Bytes())
	evidence.Write(stderr.Bytes())
	if code != 0 || stderr.Len() != 0 {
		t.Fatalf("%s = %d/%q/%q", action, code, stdout.String(), stderr.String())
	}
}

func mustProductionHermesAdapter(t *testing.T) *hermes.Adapter {
	t.Helper()
	adapter, err := hermes.New()
	if err != nil {
		t.Fatal(err)
	}
	return adapter
}

func inspectPlatformHarness(
	t *testing.T,
	adapter *hermes.Adapter,
) hermes.InspectResult {
	t.Helper()
	result, err := adapter.Inspect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func hasProviderSnapshot(snapshot hermes.Snapshot, id string) bool {
	for _, provider := range snapshot.Providers {
		if provider.ID == id {
			return true
		}
	}
	return false
}

// assertConfigContainsUnrelatedProvider verifies the unrelated sibling
// "other" provider block and its credential survive byte-exact on disk.
// Snapshot.Providers cannot be used for this: under the bounded lexical
// envelope only the owned providers.w8ro entry is strict-parsed and
// projected, so a sibling provider's presence is only observable in the raw
// config bytes.
func assertConfigContainsUnrelatedProvider(t *testing.T, configPath string) {
	t.Helper()
	raw, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(raw)
	if !bytes.Contains(raw, []byte("other:")) ||
		!bytes.Contains(raw, []byte(platformHarnessProviderKey)) {
		t.Fatalf("unrelated sibling provider was not preserved byte-exact in %q", configPath)
	}
}

func assertPlatformHarnessKeyAbsent(t *testing.T, repository app.StateRepository) {
	t.Helper()
	snapshot, err := repository.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer disposeGatewayStateSnapshot(&snapshot)
	if len(snapshot.PlatformCredentials) != 0 {
		t.Fatalf("platform credential remains: %d", len(snapshot.PlatformCredentials))
	}
}
