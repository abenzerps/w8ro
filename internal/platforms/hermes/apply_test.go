package hermes

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
)

const applyKeySentinel = "SENTINEL_APPLY_KEY_0123456789"

type fakePlatformKeyCoordinator struct {
	beforeApply       func()
	afterApply        func()
	beforeRemove      func()
	mu                sync.Mutex
	key               *app.PlatformGatewayKey
	withCalls         int
	removeCalls       int
	applyCalls        int
	generateCalls     int
	deleteAfterApply  bool
	removedVisibility EndpointVisibility
	adapter           *Adapter
}

func (coordinator *fakePlatformKeyCoordinator) WithGatewayKey(
	ctx context.Context,
	platformID string,
	validate func(*app.PlatformGatewayKey) error,
	generate func() (*app.PlatformGatewayKey, error),
	apply func(*app.PlatformGatewayKey, PlatformKeyAction) error,
) (PlatformKeyAction, error) {
	coordinator.mu.Lock()
	defer coordinator.mu.Unlock()
	coordinator.withCalls++
	if ctx == nil || platformID != PlatformID || validate == nil || generate == nil || apply == nil {
		return "", errors.New("fake_invalid")
	}
	action := PlatformKeyReused
	if coordinator.key == nil || validate(coordinator.key) != nil {
		coordinator.generateCalls++
		key, err := generate()
		if err != nil {
			return "", err
		}
		coordinator.key = key
		action = PlatformKeyGenerated
	}
	coordinator.applyCalls++
	if coordinator.beforeApply != nil {
		coordinator.beforeApply()
	}
	if err := apply(coordinator.key, action); err != nil {
		return "", err
	}
	if coordinator.afterApply != nil {
		coordinator.afterApply()
	}
	return action, nil
}

func (coordinator *fakePlatformKeyCoordinator) RemoveGatewayKeyAfter(
	ctx context.Context,
	platformID string,
	remove func() error,
) (PlatformKeyAction, error) {
	coordinator.mu.Lock()
	defer coordinator.mu.Unlock()
	coordinator.removeCalls++
	if ctx == nil || platformID != PlatformID || remove == nil {
		return "", errors.New("fake_invalid")
	}
	if coordinator.beforeRemove != nil {
		coordinator.beforeRemove()
	}
	if err := remove(); err != nil {
		return "", err
	}
	coordinator.deleteAfterApply = true
	if coordinator.adapter != nil {
		result, err := coordinator.adapter.Inspect(context.Background())
		if err != nil {
			return "", err
		}
		if snapshot, present := result.Snapshot(); present {
			coordinator.removedVisibility = snapshot.EndpointVisibility
		} else {
			coordinator.removedVisibility = EndpointAbsent
		}
	}
	if coordinator.key == nil {
		return PlatformKeyUnchanged, nil
	}
	coordinator.key.Dispose()
	coordinator.key = nil
	return PlatformKeyRemoved, nil
}

func TestApplyConnectedYAMLPreservesUnrelatedAndIsIdempotent(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	path := writeHermesConfig(t, home, "config.yaml", `
model:
  default: "sentinel-model"
fallback_providers:
  - provider: sentinel-fallback
    model: sentinel-fallback-model
auxiliary:
  compression:
    provider: sentinel-aux
providers:
  other:
    api: "https://sentinel.invalid/v1"
    api_key: "SENTINEL_UNRELATED_PROVIDER_KEY"
    transport: chat_completions
`)
	adapter := mustAdapter(t, home)
	coordinator := &fakePlatformKeyCoordinator{key: mustGatewayKey(t, applyKeySentinel)}

	plan := mustPlanFromCurrent(t, adapter, DesiredConnected)
	result, err := adapter.Apply(context.Background(), plan, coordinator)
	if err != nil {
		t.Fatalf("Apply(connected) error = %v", err)
	}
	if result != (ApplyResult{
		Status:             ApplyChanged,
		EndpointVisibility: EndpointVisible,
		PlatformKeyAction:  PlatformKeyReused,
	}) {
		t.Fatalf("Apply(connected) result = %+v", result)
	}
	if _, err := os.Lstat(filepath.Join(home, ".hermes", "SOUL.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("connection created an absent SOUL")
	}
	raw := mustReadFile(t, path)
	defer clear(raw)
	for _, sentinel := range []string{
		"sentinel-model",
		"sentinel-fallback",
		"sentinel-fallback-model",
		"sentinel-aux",
		"SENTINEL_UNRELATED_PROVIDER_KEY",
		CustomEndpointName,
		canonicalBaseURL(),
		"chat_completions",
	} {
		if !bytes.Contains(raw, []byte(sentinel)) {
			t.Fatalf("connected config lost expected sentinel %q", sentinel)
		}
	}
	assertCanonicalProviderUsesKey(t, raw, configYAML, coordinator.key)

	beforeInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	before := bytes.Clone(raw)
	defer clear(before)
	secondPlan := mustPlanFromCurrent(t, adapter, DesiredConnected)
	second, err := adapter.Apply(context.Background(), secondPlan, coordinator)
	if err != nil {
		t.Fatalf("Apply(idempotent connected) error = %v", err)
	}
	if second.Status != ApplyNoOp || second.PlatformKeyAction != PlatformKeyReused {
		t.Fatalf("Apply(idempotent connected) = %+v", second)
	}
	afterInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	after := mustReadFile(t, path)
	defer clear(after)
	if !bytes.Equal(before, after) || !beforeInfo.ModTime().Equal(afterInfo.ModTime()) {
		t.Fatalf(
			"idempotent connected apply mutated config: bytes_equal=%v mtime_before=%v mtime_after=%v",
			bytes.Equal(before, after),
			beforeInfo.ModTime(),
			afterInfo.ModTime(),
		)
	}
}

func TestApplyConnectedGeneratesBoundedKeyAndCreatesAbsentConfig(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	configDir := filepath.Join(home, ".hermes")
	if err := os.Mkdir(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	adapter := mustAdapter(t, home)
	adapter.entropy = bytes.NewReader(bytes.Repeat([]byte{0x5a}, generatedKeyEntropyBytes))
	coordinator := &fakePlatformKeyCoordinator{}

	plan := mustPlanFromCurrent(t, adapter, DesiredConnected)
	result, err := adapter.Apply(context.Background(), plan, coordinator)
	if err != nil {
		t.Fatalf("Apply(absent connected) error = %v", err)
	}
	if result.Status != ApplyChanged ||
		result.PlatformKeyAction != PlatformKeyGenerated ||
		coordinator.generateCalls != 1 ||
		coordinator.key == nil ||
		coordinator.key.Validate() != nil {
		t.Fatalf("generated result = %+v, calls=%d", result, coordinator.generateCalls)
	}
	path := filepath.Join(configDir, "config.yaml")
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 || !info.Mode().IsRegular() {
		t.Fatalf("created config mode = %v", info.Mode())
	}
	raw := mustReadFile(t, path)
	defer clear(raw)
	assertCanonicalProviderUsesKey(t, raw, configYAML, coordinator.key)
	assertNoOwnedTempFiles(t, configDir)
}

func TestApplyRepairsInvalidExistingKeyWithGeneratedKey(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	path := writeHermesConfig(t, home, "config.yaml", "sentinel: preserve\n")
	adapter := mustAdapter(t, home)
	adapter.entropy = bytes.NewReader(bytes.Repeat([]byte{0x7c}, generatedKeyEntropyBytes))
	invalid, err := app.NewPlatformGatewayKey(bytes.Repeat([]byte{'\n'}, 16))
	if err != nil {
		t.Fatal(err)
	}
	coordinator := &fakePlatformKeyCoordinator{key: invalid}

	result, err := adapter.Apply(
		context.Background(),
		mustPlanFromCurrent(t, adapter, DesiredConnected),
		coordinator,
	)
	if err != nil {
		t.Fatalf("Apply(invalid key repair) error = %v", err)
	}
	if result.PlatformKeyAction != PlatformKeyGenerated || coordinator.generateCalls != 1 {
		t.Fatalf("invalid key repair = %+v, generate calls=%d", result, coordinator.generateCalls)
	}
	raw := mustReadFile(t, path)
	defer clear(raw)
	assertCanonicalProviderUsesKey(t, raw, configYAML, coordinator.key)
}

func TestApplyDisconnectedRemovesEndpointThenKeyAndReRemoveIsNoOp(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	path := writeHermesConfig(t, home, "config.yaml", `
sentinel_root: preserve-me
providers:
  w8ro.com:
    api: "http://127.0.0.1:8765/v1"
    api_key: "`+applyKeySentinel+`"
    transport: "chat_completions"
  other:
    api: "https://sentinel.invalid/v1"
`)
	adapter := mustAdapter(t, home)
	coordinator := &fakePlatformKeyCoordinator{
		key:     mustGatewayKey(t, applyKeySentinel),
		adapter: adapter,
	}

	plan := mustPlanFromCurrent(t, adapter, DesiredDisconnected)
	result, err := adapter.Apply(context.Background(), plan, coordinator)
	if err != nil {
		t.Fatalf("Apply(disconnected) error = %v", err)
	}
	if result.Status != ApplyChanged ||
		result.EndpointVisibility != EndpointAbsent ||
		result.PlatformKeyAction != PlatformKeyRemoved ||
		!coordinator.deleteAfterApply ||
		coordinator.removedVisibility != EndpointAbsent ||
		coordinator.key != nil {
		t.Fatalf("disconnected result = %+v, coordinator=%+v", result, coordinator)
	}
	raw := mustReadFile(t, path)
	defer clear(raw)
	if bytes.Contains(raw, []byte(applyKeySentinel)) ||
		!bytes.Contains(raw, []byte("sentinel_root")) ||
		!bytes.Contains(raw, []byte("other")) {
		t.Fatal("disconnected apply removed unrelated config or retained owned key")
	}

	before := bytes.Clone(raw)
	defer clear(before)
	secondPlan := mustPlanFromCurrent(t, adapter, DesiredDisconnected)
	second, err := adapter.Apply(context.Background(), secondPlan, coordinator)
	if err != nil {
		t.Fatalf("Apply(re-remove) error = %v", err)
	}
	if second.Status != ApplyNoOp || second.PlatformKeyAction != PlatformKeyUnchanged {
		t.Fatalf("Apply(re-remove) = %+v", second)
	}
	after := mustReadFile(t, path)
	defer clear(after)
	if !bytes.Equal(before, after) {
		t.Fatal("idempotent remove mutated config")
	}
}

func TestApplyJSONPreservesUnrelatedCredentials(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	path := writeHermesConfig(t, home, "config.json", `{
  "model": {"default": "sentinel-model"},
  "providers": {
    "other": {
      "api": "https://sentinel.invalid/v1",
      "api_key": "SENTINEL_JSON_UNRELATED_KEY",
      "transport": "chat_completions"
    }
  },
  "fallback_providers": [{"provider": "sentinel-fallback"}]
}`)
	adapter := mustAdapter(t, home)
	coordinator := &fakePlatformKeyCoordinator{key: mustGatewayKey(t, applyKeySentinel)}
	result, err := adapter.Apply(
		context.Background(),
		mustPlanFromCurrent(t, adapter, DesiredConnected),
		coordinator,
	)
	if err != nil {
		t.Fatalf("Apply(JSON) error = %v", err)
	}
	if result.Status != ApplyChanged {
		t.Fatalf("Apply(JSON) = %+v", result)
	}
	raw := mustReadFile(t, path)
	defer clear(raw)
	for _, value := range []string{
		"SENTINEL_JSON_UNRELATED_KEY",
		"sentinel-model",
		"sentinel-fallback",
	} {
		if !bytes.Contains(raw, []byte(value)) {
			t.Fatalf("JSON apply lost %q", value)
		}
	}
	assertCanonicalProviderUsesKey(t, raw, configJSON, coordinator.key)
}

func TestApplyRejectsStaleBeforeCoordinatorWork(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	path := writeHermesConfig(t, home, "config.yaml", "sentinel: before\n")
	adapter := mustAdapter(t, home)
	plan := mustPlanFromCurrent(t, adapter, DesiredConnected)
	if err := os.WriteFile(path, []byte("sentinel: after\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	coordinator := &fakePlatformKeyCoordinator{key: mustGatewayKey(t, applyKeySentinel)}

	_, err := adapter.Apply(context.Background(), plan, coordinator)
	assertCode(t, err, CodeApplyStale)
	if coordinator.withCalls != 0 || coordinator.applyCalls != 0 {
		t.Fatal("stale apply reached key coordinator")
	}
	raw := mustReadFile(t, path)
	defer clear(raw)
	if string(raw) != "sentinel: after\n" {
		t.Fatal("stale apply mutated config")
	}
}

func TestApplyRejectsSourceChangeImmediatelyBeforeRename(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	path := writeHermesConfig(t, home, "config.yaml", "sentinel: before\n")
	adapter := mustAdapter(t, home)
	plan := mustPlanFromCurrent(t, adapter, DesiredConnected)
	adapter.beforeRename = func() {
		adapter.beforeRename = nil
		if err := os.WriteFile(path, []byte("sentinel: external-change\n"), 0o600); err != nil {
			panic(err)
		}
	}
	coordinator := &fakePlatformKeyCoordinator{key: mustGatewayKey(t, applyKeySentinel)}

	_, err := adapter.Apply(context.Background(), plan, coordinator)
	assertCode(t, err, CodeApplyStale)
	raw := mustReadFile(t, path)
	defer clear(raw)
	if string(raw) != "sentinel: external-change\n" ||
		bytes.Contains(raw, []byte(CustomEndpointName)) {
		t.Fatal("pre-rename stale rejection overwrote external change")
	}
	assertNoOwnedTempFiles(t, filepath.Dir(path))
}

func TestApplyTargetSafetyFailsClosed(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		mutate func(t *testing.T, home, path string)
		code   Code
	}{
		"file mode": {
			mutate: func(t *testing.T, _, path string) {
				if err := os.Chmod(path, 0o644); err != nil {
					t.Fatal(err)
				}
			},
			code: CodeApplyStale,
		},
		"directory mode": {
			mutate: func(t *testing.T, home, _ string) {
				if err := os.Chmod(filepath.Join(home, ".hermes"), 0o755); err != nil {
					t.Fatal(err)
				}
			},
			code: CodeHomeUnsafe,
		},
		"hard link": {
			mutate: func(t *testing.T, home, path string) {
				if err := os.Link(path, filepath.Join(home, ".hermes", "linked.yaml")); err != nil {
					t.Fatal(err)
				}
			},
			code: CodeApplyUnavailable,
		},
		"symlink": {
			mutate: func(t *testing.T, home, path string) {
				target := filepath.Join(home, ".hermes", "real.yaml")
				if err := os.Rename(path, target); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, path); err != nil {
					t.Fatal(err)
				}
			},
			code: CodeApplyUnavailable,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			path := writeHermesConfig(t, home, "config.yaml", "sentinel: preserve\n")
			adapter := mustAdapter(t, home)
			plan := mustPlanFromCurrent(t, adapter, DesiredConnected)
			test.mutate(t, home, path)
			coordinator := &fakePlatformKeyCoordinator{key: mustGatewayKey(t, applyKeySentinel)}
			_, err := adapter.Apply(context.Background(), plan, coordinator)
			assertCode(t, err, test.code)
			raw := mustReadFile(t, path)
			defer clear(raw)
			if !bytes.Contains(raw, []byte("sentinel: preserve")) ||
				bytes.Contains(raw, []byte(CustomEndpointName)) {
				t.Fatal("unsafe target was mutated")
			}
			assertNoOwnedTempFiles(t, filepath.Join(home, ".hermes"))
		})
	}
}

func TestApplyAtomicFailureSeamsAreFailClosed(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		configure func(*Adapter)
		code      Code
		changed   bool
	}{
		"file sync": {
			configure: func(adapter *Adapter) {
				adapter.syncFile = func(*os.File) error { return errors.New("sentinel_sync") }
			},
			code: CodeApplyUnavailable,
		},
		"rename": {
			configure: func(adapter *Adapter) {
				adapter.rename = func(string, string) error { return errors.New("sentinel_rename") }
			},
			code: CodeApplyUnavailable,
		},
		"directory sync after rename": {
			configure: func(adapter *Adapter) {
				adapter.syncDir = func(string) error { return errors.New("sentinel_dir_sync") }
			},
			code:    CodeApplyUncertain,
			changed: true,
		},
	}
	for name, testCase := range tests {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			path := writeHermesConfig(t, home, "config.yaml", "sentinel: preserve\n")
			adapter := mustAdapter(t, home)
			testCase.configure(adapter)
			coordinator := &fakePlatformKeyCoordinator{key: mustGatewayKey(t, applyKeySentinel)}
			result, err := adapter.Apply(
				context.Background(),
				mustPlanFromCurrent(t, adapter, DesiredConnected),
				coordinator,
			)
			assertCode(t, err, testCase.code)
			if result != (ApplyResult{}) {
				t.Fatalf("atomic failure result = %+v", result)
			}
			raw := mustReadFile(t, path)
			defer clear(raw)
			if got := bytes.Contains(raw, []byte(CustomEndpointName)); got != testCase.changed {
				t.Fatalf("target changed=%v, want %v", got, testCase.changed)
			}
			assertNoOwnedTempFiles(t, filepath.Dir(path))
			rendered := fmt.Sprintf("%v", err)
			if strings.Contains(rendered, "sentinel_") {
				t.Fatal("atomic error leaked underlying filesystem detail")
			}
		})
	}
}

func TestApplyRemoveFailureDoesNotDeletePlatformKey(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	path := writeHermesConfig(t, home, "config.yaml", `
providers:
  w8ro.com:
    api: "http://127.0.0.1:8765/v1"
    api_key: "`+applyKeySentinel+`"
    transport: "chat_completions"
`)
	adapter := mustAdapter(t, home)
	adapter.syncFile = func(*os.File) error { return errors.New("sentinel_sync") }
	coordinator := &fakePlatformKeyCoordinator{key: mustGatewayKey(t, applyKeySentinel)}

	_, err := adapter.Apply(
		context.Background(),
		mustPlanFromCurrent(t, adapter, DesiredDisconnected),
		coordinator,
	)
	assertCode(t, err, CodeApplyUnavailable)
	if coordinator.key == nil || coordinator.deleteAfterApply {
		t.Fatal("failed config removal deleted platform key")
	}
	raw := mustReadFile(t, path)
	defer clear(raw)
	if !bytes.Contains(raw, []byte(CustomEndpointName)) {
		t.Fatal("failed config removal removed endpoint")
	}
}

func TestApplyRejectsUnsupportedProviderShapesWithoutMutation(t *testing.T) {
	t.Parallel()

	tests := map[string]string{
		"providers sequence": `
providers:
  - name: other
    base_url: "https://sentinel.invalid/v1"
`,
		"legacy owned endpoint": `
custom_providers:
  - name: w8ro.com
    base_url: "http://127.0.0.1:8765/v1"
`,
	}
	for name, fixture := range tests {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			path := writeHermesConfig(t, home, "config.yaml", fixture)
			before := mustReadFile(t, path)
			defer clear(before)
			adapter := mustAdapter(t, home)
			inspected, err := adapter.Inspect(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			_, err = adapter.Plan(inspected, DesiredConnected)
			assertCode(t, err, CodeApplyUnsupported)
			// Simulate a previously issued carrier without the admission fact;
			// Apply must still reject the unsupported source before key access.
			inspected.unsupportedConfig = false
			plan, err := adapter.Plan(inspected, DesiredConnected)
			if err != nil {
				t.Fatal(err)
			}
			coordinator := &fakePlatformKeyCoordinator{key: mustGatewayKey(t, applyKeySentinel)}
			_, err = adapter.Apply(context.Background(), plan, coordinator)
			assertCode(t, err, CodeApplyUnsupported)
			after := mustReadFile(t, path)
			defer clear(after)
			if !bytes.Equal(before, after) {
				t.Fatal("unsupported config was mutated")
			}
		})
	}
}

func TestApplyKeyGenerationFailureIsSecretFreeAndNoMutation(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	path := writeHermesConfig(t, home, "config.yaml", "sentinel: preserve\n")
	adapter := mustAdapter(t, home)
	adapter.entropy = errorReader{}
	coordinator := &fakePlatformKeyCoordinator{}
	before := mustReadFile(t, path)
	defer clear(before)

	result, err := adapter.Apply(
		context.Background(),
		mustPlanFromCurrent(t, adapter, DesiredConnected),
		coordinator,
	)
	assertCode(t, err, CodeApplyUnavailable)
	if result != (ApplyResult{}) || coordinator.applyCalls != 0 {
		t.Fatalf("generation failure result = %+v, calls=%d", result, coordinator.applyCalls)
	}
	after := mustReadFile(t, path)
	defer clear(after)
	if !bytes.Equal(before, after) {
		t.Fatal("entropy failure mutated config")
	}
	rendered := fmt.Sprintf("%+v %v", result, err)
	if strings.Contains(rendered, applyKeySentinel) ||
		strings.Contains(rendered, "sentinel: preserve") {
		t.Fatal("Apply result or error leaked sensitive fixture content")
	}
}

func TestApplyRejectsMalformedPlanAndCancellation(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	writeHermesConfig(t, home, "config.yaml", "sentinel: preserve\n")
	adapter := mustAdapter(t, home)
	valid := mustPlanFromCurrent(t, adapter, DesiredConnected)
	coordinator := &fakePlatformKeyCoordinator{key: mustGatewayKey(t, applyKeySentinel)}

	malformed := valid
	malformed.Endpoint.Provider.BaseURL = "http://127.0.0.1:9999/v1"
	if _, err := adapter.Apply(context.Background(), malformed, coordinator); err == nil {
		t.Fatal("Apply accepted malformed plan")
	} else {
		assertCode(t, err, CodeApplyInvalid)
	}
	var typedNil *fakePlatformKeyCoordinator
	if _, err := adapter.Apply(context.Background(), valid, typedNil); err == nil {
		t.Fatal("Apply accepted typed-nil coordinator")
	} else {
		assertCode(t, err, CodeApplyInvalid)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := adapter.Apply(ctx, valid, coordinator); !errors.Is(err, context.Canceled) {
		t.Fatalf("Apply(canceled) error = %v", err)
	}
	if coordinator.withCalls != 0 {
		t.Fatal("canceled Apply reached coordinator")
	}
}

func TestApplyConcurrentSamePlanSerializesAndSecondIsStale(t *testing.T) {
	home := t.TempDir()
	writeHermesConfig(t, home, "config.yaml", "sentinel: preserve\n")
	adapter := mustAdapter(t, home)
	plan := mustPlanFromCurrent(t, adapter, DesiredConnected)
	coordinator := &fakePlatformKeyCoordinator{key: mustGatewayKey(t, applyKeySentinel)}

	start := make(chan struct{})
	results := make(chan error, 2)
	for index := 0; index < 2; index++ {
		go func() {
			<-start
			_, err := adapter.Apply(context.Background(), plan, coordinator)
			results <- err
		}()
	}
	close(start)
	first := <-results
	second := <-results
	successes := 0
	stales := 0
	for _, err := range []error{first, second} {
		switch {
		case err == nil:
			successes++
		default:
			var classified *Error
			if errors.As(err, &classified) && classified.Code() == CodeApplyStale {
				stales++
			}
		}
	}
	if successes != 1 || stales != 1 || coordinator.applyCalls != 1 {
		t.Fatalf("concurrent results success=%d stale=%d calls=%d", successes, stales, coordinator.applyCalls)
	}
}

// TestApplySerializerBoundsAndRoundTrip covers the JSON whole-document
// encoder only. YAML Apply never serializes the whole document (see
// TestApplyYAMLSpliceReplaceInsertRemove and friends in yaml_apply_test.go),
// so encodeApplyDocument no longer accepts configYAML at all.
func TestApplySerializerBoundsAndRoundTrip(t *testing.T) {
	t.Parallel()

	root, err := parseJSONForApply([]byte(`{
		"plain": "value",
		"quoted": "line\nvalue",
		"sequence": ["first", {"nested": true}],
		"mapping": {}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := encodeApplyDocument(configJSON, root)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(encoded)
	roundTrip, err := parseJSONForApply(encoded)
	if err != nil {
		t.Fatalf("encoded JSON did not round-trip: %v", err)
	}
	disposeNode(roundTrip)
	disposeNode(root)

	oversize := mappingNode([]mappingEntry{{
		key:   "oversize",
		value: scalarNode(bytes.Repeat([]byte{'x'}, maxConfigBytes), scalarPlain),
	}})
	if candidate, err := encodeApplyDocument(configJSON, oversize); err == nil {
		clear(candidate)
		t.Fatal("serializer accepted oversize candidate")
	}
	disposeNode(oversize)

	if candidate, err := encodeApplyDocument(configYAML, mappingNode(nil)); err == nil {
		clear(candidate)
		t.Fatal("encodeApplyDocument accepted configYAML; YAML Apply must use span-based splicing instead")
	} else {
		assertCode(t, err, CodeApplyUnsupported)
	}
}

type errorReader struct{}

func (errorReader) Read([]byte) (int, error) {
	return 0, io.ErrUnexpectedEOF
}

func mustGatewayKey(t *testing.T, value string) *app.PlatformGatewayKey {
	t.Helper()
	key, err := app.NewPlatformGatewayKey([]byte(value))
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func mustPlanFromCurrent(t *testing.T, adapter *Adapter, desired DesiredState) Plan {
	t.Helper()
	inspected, err := adapter.Inspect(context.Background())
	if err != nil {
		t.Fatalf("Inspect() error = %v", err)
	}
	plan, err := adapter.Plan(inspected, desired)
	if err != nil {
		t.Fatalf("Plan() error = %v", err)
	}
	return plan
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func assertCanonicalProviderUsesKey(
	t *testing.T,
	raw []byte,
	format configFormat,
	key *app.PlatformGatewayKey,
) {
	t.Helper()
	parseInput := bytes.Clone(raw)
	defer clear(parseInput)
	var (
		root *configNode
		err  error
	)
	if format == configYAML {
		root, err = parseYAML(parseInput)
	} else {
		root, err = parseJSONForApply(parseInput)
	}
	if err != nil {
		t.Fatalf("parse applied config: %v", err)
	}
	defer disposeNode(root)
	providers, ok := root.get("providers")
	if !ok || !canonicalProviderEqual(providers, mustKeyBytes(t, key)) {
		t.Fatal("applied config does not contain canonical key-bound provider")
	}
}

func mustKeyBytes(t *testing.T, key *app.PlatformGatewayKey) []byte {
	t.Helper()
	var result []byte
	if err := key.UseBytes(func(value []byte) error {
		result = bytes.Clone(value)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { clear(result) })
	return result
}

func assertNoOwnedTempFiles(t *testing.T, directory string) {
	t.Helper()
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".w8ro-config-") {
			t.Fatalf("owned temp remained after Apply: %q", entry.Name())
		}
	}
}

func TestApplySourceDigestIsRawAndSecretFree(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	path := writeHermesConfig(t, home, "config.yaml", `
providers:
  other:
    api: "https://sentinel.invalid/v1"
    api_key: "SENTINEL_RAW_PROVIDER_CREDENTIAL"
`)
	adapter := mustAdapter(t, home)
	plan := mustPlanFromCurrent(t, adapter, DesiredConnected)
	raw := mustReadFile(t, path)
	defer clear(raw)
	if plan.Source.RawSHA256 != sha256.Sum256(raw) {
		t.Fatal("Apply plan source digest is not raw config SHA-256")
	}
	rendered := fmt.Sprintf("%+v", plan.Source)
	if strings.Contains(rendered, "SENTINEL_RAW_PROVIDER_CREDENTIAL") {
		t.Fatal("source precondition leaked provider credential")
	}
}

func (result ApplyResult) valid() bool {
	if result.Status != ApplyChanged && result.Status != ApplyNoOp {
		return false
	}
	if !validEndpointVisibility(result.EndpointVisibility) {
		return false
	}
	switch result.EndpointVisibility {
	case EndpointVisible:
		switch result.PlatformKeyAction {
		case PlatformKeyReused:
			return true
		case PlatformKeyGenerated:
			return result.Status == ApplyChanged
		default:
			return false
		}
	case EndpointAbsent:
		switch result.PlatformKeyAction {
		case PlatformKeyUnchanged:
			return true
		case PlatformKeyRemoved:
			return result.Status == ApplyChanged
		default:
			return false
		}
	default:
		return false
	}
}

func TestRemoveFailsClosedOnUnsafeSharedDirectory(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	configDir := filepath.Join(home, ".hermes")
	if err := os.Mkdir(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(configDir, "config.yaml")
	config := "providers:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n    api_key: " +
		applyKeySentinel + "\n    transport: chat_completions\n"
	if err := os.WriteFile(configPath, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(configDir, 0o755); err != nil {
		t.Fatal(err)
	}
	adapter := mustAdapter(t, home)
	coordinator := &fakePlatformKeyCoordinator{key: mustGatewayKey(t, applyKeySentinel)}

	plan := mustPlanFromCurrent(t, adapter, DesiredDisconnected)
	_, err := adapter.Apply(context.Background(), plan, coordinator)
	assertCode(t, err, CodeHomeUnsafe)
	if coordinator.removeCalls != 0 || coordinator.key == nil {
		t.Fatalf(
			"unsafe remove reached the coordinator: remove=%d key=%v",
			coordinator.removeCalls,
			coordinator.key != nil,
		)
	}
}

func TestApplyResultValidatorClosedWorldCombinations(t *testing.T) {
	t.Parallel()

	valid := []ApplyResult{
		{Status: ApplyChanged, EndpointVisibility: EndpointVisible, PlatformKeyAction: PlatformKeyGenerated},
		{Status: ApplyChanged, EndpointVisibility: EndpointVisible, PlatformKeyAction: PlatformKeyReused},
		{Status: ApplyNoOp, EndpointVisibility: EndpointVisible, PlatformKeyAction: PlatformKeyReused},
		{Status: ApplyChanged, EndpointVisibility: EndpointAbsent, PlatformKeyAction: PlatformKeyRemoved},
		{Status: ApplyNoOp, EndpointVisibility: EndpointAbsent, PlatformKeyAction: PlatformKeyUnchanged},
	}
	for _, result := range valid {
		if !result.valid() || applicationApplyResult(result).Validate() != nil {
			t.Fatalf("valid result rejected: %+v", result)
		}
	}
	invalid := []ApplyResult{
		{Status: ApplyNoOp, EndpointVisibility: EndpointVisible, PlatformKeyAction: PlatformKeyGenerated},
		{Status: ApplyNoOp, EndpointVisibility: EndpointAbsent, PlatformKeyAction: PlatformKeyRemoved},
		{Status: ApplyChanged, EndpointVisibility: EndpointVisible, PlatformKeyAction: PlatformKeyRemoved},
		{Status: ApplyChanged, EndpointVisibility: EndpointAbsent, PlatformKeyAction: PlatformKeyReused},
	}
	for _, result := range invalid {
		if result.valid() || applicationApplyResult(result).Validate() == nil {
			t.Fatalf("impossible result accepted: %+v", result)
		}
	}
}

func TestApplyConnectedGeneratedKeyNoOpConfigIsChanged(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	path := writeHermesConfig(t, home, "config.yaml", "providers: {}\n")
	adapter := mustAdapter(t, home)
	entropy := bytes.Repeat([]byte{0x3c}, generatedKeyEntropyBytes)
	adapter.entropy = bytes.NewReader(entropy)
	seedKey, err := adapter.generateGatewayKey()
	if err != nil {
		t.Fatal(err)
	}
	seedCoord := &fakePlatformKeyCoordinator{key: seedKey}
	defer seedKey.Dispose()
	if _, err := adapter.Apply(context.Background(), mustPlanFromCurrent(t, adapter, DesiredConnected), seedCoord); err != nil {
		t.Fatal(err)
	}
	before := mustReadFile(t, path)

	adapter.entropy = bytes.NewReader(entropy)
	renames := 0
	adapter.rename = func(string, string) error { renames++; return errors.New("unexpected rename") }
	freshCoord := &fakePlatformKeyCoordinator{}
	defer func() {
		if freshCoord.key != nil {
			freshCoord.key.Dispose()
		}
	}()
	result, err := adapter.Apply(context.Background(), mustPlanFromCurrent(t, adapter, DesiredConnected), freshCoord)
	if err != nil {
		t.Fatalf("Apply() error = %v", err)
	}
	want := ApplyResult{
		Status:             ApplyChanged,
		EndpointVisibility: EndpointVisible,
		PlatformKeyAction:  PlatformKeyGenerated,
	}
	if result != want || !result.valid() || applicationApplyResult(result).Validate() != nil {
		t.Fatalf("Apply() result = %+v, want %+v", result, want)
	}
	if freshCoord.generateCalls != 1 || renames != 0 || !bytes.Equal(before, mustReadFile(t, path)) {
		t.Fatalf("generated-key no-op config unexpected side effects: generates=%d renames=%d", freshCoord.generateCalls, renames)
	}
}

func TestApplyPostCommitDirectoryUnsafetyCaughtOnSingleAndDual(t *testing.T) {
	t.Parallel()

	for _, layout := range []string{"single", "dual"} {
		for _, fault := range []struct {
			name string
			want Code
		}{
			{"mode_0755", CodeApplyVerificationFailed},
			{"symlink", CodeApplyVerificationFailed},
			{"missing", CodeApplyVerificationFailed},
			{"parent_0777", CodeApplyUncertain},
		} {
			t.Run(layout+"/"+fault.name, func(t *testing.T) {
				home := t.TempDir()
				writeHermesConfig(t, home, "config.yaml", "providers: {}\n")
				if layout == "dual" {
					writeHermesConfig(t, home, "config.json", `{"providers":{}}`)
				}
				adapter := mustAdapter(t, home)
				coordinator := &fakePlatformKeyCoordinator{key: mustGatewayKey(t, applyKeySentinel)}
				plan := mustPlanFromCurrent(t, adapter, DesiredConnected)

				configDir := filepath.Join(home, ".hermes")
				backup := filepath.Join(home, "moved-hermes")
				wantSyncCount := 1
				if layout == "dual" {
					wantSyncCount = 2
				}
				syncs := 0
				faulted := false
				adapter.syncDir = func(dir string) error {
					if err := syncApplyDirectory(dir); err != nil {
						return err
					}
					syncs++
					if syncs == wantSyncCount {
						faulted = true
						switch fault.name {
						case "mode_0755":
							return os.Chmod(configDir, 0o755)
						case "symlink":
							if err := os.Rename(configDir, backup); err != nil {
								return err
							}
							return os.Symlink(backup, configDir)
						case "missing":
							return os.Rename(configDir, backup)
						case "parent_0777":
							t.Cleanup(func() { _ = os.Chmod(home, 0o700) })
							return os.Chmod(home, 0o777)
						}
					}
					return nil
				}

				_, err := adapter.Apply(context.Background(), plan, coordinator)
				assertCode(t, err, fault.want)
				if !faulted || syncs != wantSyncCount {
					t.Fatalf("post-commit fault did not run after final dir sync: faulted=%v syncs=%d", faulted, syncs)
				}
			})
		}
	}
}

func TestApplyConnectedFinalDirectoryCheckAfterCoordinator(t *testing.T) {
	t.Parallel()

	for _, scenario := range []struct {
		name string
		want Code
	}{
		{name: "single_write", want: CodeApplyUncertain},
		{name: "dual_write", want: CodeApplyUncertain},
		{name: "noop_generated", want: CodeApplyUncertain},
		{name: "noop_reused", want: CodeApplyUnavailable},
	} {
		for _, fault := range []string{"mode_0755", "symlink", "missing"} {
			t.Run(scenario.name+"/"+fault, func(t *testing.T) {
				home := t.TempDir()
				writeHermesConfig(t, home, "config.yaml", "providers: {}\n")
				if scenario.name == "dual_write" {
					writeHermesConfig(t, home, "config.json", `{"providers":{}}`)
				}
				adapter := mustAdapter(t, home)
				coordinator := &fakePlatformKeyCoordinator{}
				defer func() {
					if coordinator.key != nil {
						coordinator.key.Dispose()
					}
				}()

				switch scenario.name {
				case "single_write", "dual_write":
					coordinator.key = mustGatewayKey(t, applyKeySentinel)
				case "noop_reused":
					coordinator.key = mustGatewayKey(t, applyKeySentinel)
					if _, err := adapter.Apply(context.Background(), mustPlanFromCurrent(t, adapter, DesiredConnected), coordinator); err != nil {
						t.Fatal(err)
					}
					adapter.rename = func(string, string) error { return errors.New("unexpected rename") }
				case "noop_generated":
					entropy := bytes.Repeat([]byte{0x4d}, generatedKeyEntropyBytes)
					adapter.entropy = bytes.NewReader(entropy)
					seedKey, err := adapter.generateGatewayKey()
					if err != nil {
						t.Fatal(err)
					}
					defer seedKey.Dispose()
					seedCoord := &fakePlatformKeyCoordinator{key: seedKey}
					if _, err := adapter.Apply(context.Background(), mustPlanFromCurrent(t, adapter, DesiredConnected), seedCoord); err != nil {
						t.Fatal(err)
					}
					adapter.entropy = bytes.NewReader(entropy)
					adapter.rename = func(string, string) error { return errors.New("unexpected rename") }
				}

				plan := mustPlanFromCurrent(t, adapter, DesiredConnected)
				configDir := filepath.Join(home, ".hermes")
				backup := filepath.Join(home, "moved-hermes")
				afterApplyRan := false
				coordinator.afterApply = func() {
					afterApplyRan = true
					switch fault {
					case "mode_0755":
						t.Cleanup(func() { _ = os.Chmod(configDir, 0o700) })
						if err := os.Chmod(configDir, 0o755); err != nil {
							t.Fatal(err)
						}
					case "symlink":
						if err := os.Rename(configDir, backup); err != nil {
							t.Fatal(err)
						}
						if err := os.Symlink(backup, configDir); err != nil {
							t.Fatal(err)
						}
					case "missing":
						if err := os.RemoveAll(configDir); err != nil {
							t.Fatal(err)
						}
					}
				}

				_, err := adapter.Apply(context.Background(), plan, coordinator)
				assertCode(t, err, scenario.want)
				if !afterApplyRan {
					t.Fatal("coordinator.afterApply did not run")
				}
			})
		}
	}
}

func TestApplyAndRemoveLeaveSoulFileUntouched(t *testing.T) {
	t.Parallel()

	for _, fixture := range []string{"custom", "legacy_text", "symlink", "mode_0777"} {
		t.Run(fixture, func(t *testing.T) {
			home := t.TempDir()
			writeHermesConfig(t, home, "config.yaml", "providers: {}\n")
			configDir := filepath.Join(home, ".hermes")
			soulFile := filepath.Join(configDir, "SOUL.md")
			symlinkTarget := filepath.Join(home, "external-soul.md")

			var wantBytes []byte
			switch fixture {
			case "custom":
				wantBytes = []byte("SENTINEL_USER_SOUL_CONTENT\n")
				if err := os.WriteFile(soulFile, wantBytes, 0o600); err != nil {
					t.Fatal(err)
				}
			case "legacy_text":
				wantBytes = []byte("You are a capable AI assistant configured by the user. Use the available tools when helpful.\n")
				if err := os.WriteFile(soulFile, wantBytes, 0o600); err != nil {
					t.Fatal(err)
				}
			case "symlink":
				wantBytes = []byte("SENTINEL_SYMLINK_TARGET\n")
				if err := os.WriteFile(symlinkTarget, wantBytes, 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(symlinkTarget, soulFile); err != nil {
					t.Fatal(err)
				}
			case "mode_0777":
				wantBytes = []byte("SENTINEL_WIDE_SOUL\n")
				if err := os.WriteFile(soulFile, wantBytes, 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(soulFile, 0o777); err != nil {
					t.Fatal(err)
				}
			}

			beforeInfo, err := os.Lstat(soulFile)
			if err != nil {
				t.Fatal(err)
			}

			adapter := mustAdapter(t, home)
			coordinator := &fakePlatformKeyCoordinator{key: mustGatewayKey(t, applyKeySentinel)}

			connected, err := adapter.Apply(context.Background(), mustPlanFromCurrent(t, adapter, DesiredConnected), coordinator)
			if err != nil || connected != (ApplyResult{Status: ApplyChanged, EndpointVisibility: EndpointVisible, PlatformKeyAction: PlatformKeyReused}) {
				t.Fatalf("Apply(connected) = %+v, %v", connected, err)
			}
			noop, err := adapter.Apply(context.Background(), mustPlanFromCurrent(t, adapter, DesiredConnected), coordinator)
			if err != nil || noop != (ApplyResult{Status: ApplyNoOp, EndpointVisibility: EndpointVisible, PlatformKeyAction: PlatformKeyReused}) {
				t.Fatalf("Apply(connected no-op) = %+v, %v", noop, err)
			}
			removed, err := adapter.Apply(context.Background(), mustPlanFromCurrent(t, adapter, DesiredDisconnected), coordinator)
			if err != nil || removed != (ApplyResult{Status: ApplyChanged, EndpointVisibility: EndpointAbsent, PlatformKeyAction: PlatformKeyRemoved}) {
				t.Fatalf("Apply(disconnected) = %+v, %v", removed, err)
			}

			afterInfo, err := os.Lstat(soulFile)
			if err != nil {
				t.Fatalf("SOUL.md disappeared: %v", err)
			}
			if afterInfo.Mode() != beforeInfo.Mode() || !afterInfo.ModTime().Equal(beforeInfo.ModTime()) {
				t.Fatalf("SOUL.md metadata changed: mode %v->%v mtime %v->%v", beforeInfo.Mode(), afterInfo.Mode(), beforeInfo.ModTime(), afterInfo.ModTime())
			}
			if fixture == "symlink" {
				link, err := os.Readlink(soulFile)
				if err != nil || link != symlinkTarget {
					t.Fatalf("SOUL.md symlink changed: %q, %v", link, err)
				}
			}
			gotBytes, err := os.ReadFile(soulFile)
			if err != nil || !bytes.Equal(gotBytes, wantBytes) {
				t.Fatalf("SOUL.md contents changed: %q, %v", string(gotBytes), err)
			}
			if temps, err := filepath.Glob(filepath.Join(configDir, ".w8ro-*")); err != nil || len(temps) != 0 {
				t.Fatalf("unexpected temp files left behind: %v, %v", temps, err)
			}
		})
	}
}

func TestReadBoundedDoesNotBlockOnFIFO(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	fifoPath := filepath.Join(dir, "config.yaml")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := readBounded(context.Background(), fifoPath)
	assertCode(t, err, CodeUnavailable)
}

func TestStagedTempCleanupVerifiesInodeBeforeUnlink(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	dev, err := validateApplyDirectory(context.Background(), dir, os.Lstat)
	if err != nil {
		t.Fatal(err)
	}
	pinned, err := openPinnedApplyDirectory(dir, dev)
	if err != nil {
		t.Fatal(err)
	}
	defer pinned.close()

	t.Run("removes matching inode while FD pins it", func(t *testing.T) {
		_, staged, err := openStagedTemp(pinned, dir, ".w8ro-test-")
		if err != nil {
			t.Fatal(err)
		}
		if err := staged.verify(); err != nil {
			staged.cleanup()
			t.Fatalf("staged.verify() failed on open temp: %v", err)
		}
		staged.cleanup()
		if staged.file != nil {
			t.Fatal("staged.cleanup() did not close open file")
		}
		if _, err := os.Lstat(staged.path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("matching temp was not removed: %v", err)
		}
	})

	t.Run("skips replaced inode while FD stays open", func(t *testing.T) {
		_, staged, err := openStagedTemp(pinned, dir, ".w8ro-test-")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(staged.path); err != nil {
			staged.cleanup()
			t.Fatal(err)
		}
		sentinel := []byte("SENTINEL_REPLACEMENT")
		if err := os.WriteFile(staged.path, sentinel, 0o600); err != nil {
			staged.cleanup()
			t.Fatal(err)
		}
		if err := staged.verify(); err == nil {
			staged.cleanup()
			t.Fatal("staged.verify() admitted replaced temp file")
		}
		staged.cleanup()
		if staged.file != nil {
			t.Fatal("staged.cleanup() did not close open file")
		}
		got, err := os.ReadFile(staged.path)
		if err != nil || !bytes.Equal(got, sentinel) {
			t.Fatalf("replaced file was unlinked or modified: %q, %v", got, err)
		}
	})

	t.Run("syncApplyDirectory rejects symlink", func(t *testing.T) {
		link := filepath.Join(t.TempDir(), "link")
		if err := os.Symlink(dir, link); err != nil {
			t.Fatal(err)
		}
		if err := syncApplyDirectory(link); !isCode(err, CodeApplyUncertain) {
			t.Fatalf("syncApplyDirectory(symlink) = %v, want %s", err, CodeApplyUncertain)
		}
	})
}

func TestDualApplyRejectsHardLinkedPublishedYAMLBeforeSecondRename(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	yamlPath := writeHermesConfig(t, home, "config.yaml", "providers: {}\n")
	writeHermesConfig(t, home, "config.json", "{\"providers\": {}}\n")

	adapter := mustAdapter(t, home)
	coordinator := &fakePlatformKeyCoordinator{key: mustGatewayKey(t, applyKeySentinel)}
	plan := mustPlanFromCurrent(t, adapter, DesiredConnected)

	hardlinkPath := filepath.Join(filepath.Dir(yamlPath), "yaml-extra-link")
	renameCalls := 0
	adapter.rename = func(oldPath, newPath string) error {
		renameCalls++
		return os.Rename(oldPath, newPath)
	}
	yamlLstatAfterIntermediate := 0
	adapter.intermediateCheck = func() {
		adapter.lstatFn = func(path string) (os.FileInfo, error) {
			if path == yamlPath {
				yamlLstatAfterIntermediate++
				// On the post-readBounded lstat check (call 2), add a hard link so
				// nlink becomes 2 right before Rename 2.
				if yamlLstatAfterIntermediate == 2 {
					if err := os.Link(yamlPath, hardlinkPath); err != nil {
						return nil, err
					}
				}
			}
			return os.Lstat(path)
		}
	}

	_, err := adapter.Apply(context.Background(), plan, coordinator)
	assertCode(t, err, CodeApplyPartialMutation)
	if renameCalls != 1 {
		t.Fatalf("renameCalls = %d, want 1 (second rename must be blocked)", renameCalls)
	}
}
