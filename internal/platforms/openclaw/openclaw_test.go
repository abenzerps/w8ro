package openclaw

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/config"
)

const testGatewayKey = "SENTINEL_OPENCLAW_PLATFORM_GATEWAY_KEY"

func TestOpenClawDescriptorDeclaresExactModelSyncErrorCodes(t *testing.T) {
	t.Parallel()

	want := []app.PlatformErrorCode{
		"openclaw_inspect_unavailable",
		"openclaw_inspect_invalid",
		"openclaw_inspect_too_large",
		"openclaw_model_sync_unavailable",
		"openclaw_model_sync_blocked",
		"openclaw_cli_unavailable",
		"openclaw_validation_unavailable",
		"openclaw_directory_unsafe",
		"openclaw_apply_invalid",
		"openclaw_apply_stale",
		"openclaw_apply_unavailable",
		"openclaw_apply_uncertain",
		"openclaw_apply_verification_failed",
	}
	descriptor := PlatformRegistration("").Descriptor
	if err := descriptor.Validate(); err != nil {
		t.Fatalf("descriptor.Validate() = %v", err)
	}
	if len(descriptor.ModelSyncErrorCodes) != len(want) {
		t.Fatalf("ModelSyncErrorCodes len = %d, want %d", len(descriptor.ModelSyncErrorCodes), len(want))
	}
	for index := range want {
		if descriptor.ModelSyncErrorCodes[index] != want[index] {
			t.Fatalf("ModelSyncErrorCodes[%d] = %q, want %q", index, descriptor.ModelSyncErrorCodes[index], want[index])
		}
	}
	descriptor.ModelSyncErrorCodes[0] = "openclaw_mutated"
	if fresh := PlatformRegistration("").Descriptor; fresh.ModelSyncErrorCodes[0] != want[0] {
		t.Fatal("PlatformRegistration retained caller mutation to ModelSyncErrorCodes")
	}
	allowlist, err := PlatformRegistration("").Descriptor.SyncCodeAllowlist()
	if err != nil {
		t.Fatal(err)
	}
	if allowlist.Permits("openclaw_apply_partial_mutation") || allowlist.Permits("hermes_apply_stale") {
		t.Fatal("openclaw allowlist permitted excluded or cross-platform code")
	}
}

type acceptingValidator struct{}

func (acceptingValidator) Validate(context.Context, []byte) error { return nil }

type testCoordinator struct {
	key           *app.PlatformGatewayKey
	withCalls     int
	removeCalls   int
	callbackCalls int
}

func newTestCoordinator(t *testing.T) *testCoordinator {
	t.Helper()
	key, err := app.NewPlatformGatewayKey([]byte(testGatewayKey))
	if err != nil {
		t.Fatal(err)
	}
	coordinator := &testCoordinator{key: key}
	t.Cleanup(func() {
		if coordinator.key != nil {
			coordinator.key.Dispose()
		}
	})
	return coordinator
}

func (coordinator *testCoordinator) WithGatewayKey(
	ctx context.Context,
	platformID string,
	validate func(*app.PlatformGatewayKey) error,
	generate func() (*app.PlatformGatewayKey, error),
	apply func(*app.PlatformGatewayKey, app.PlatformCredentialAction) error,
) (app.PlatformCredentialAction, error) {
	coordinator.withCalls++
	if ctx == nil || platformID != PlatformID || validate == nil || generate == nil ||
		apply == nil {
		return "", errors.New("test_coordinator_invalid")
	}
	action := app.PlatformCredentialReused
	if coordinator.key == nil {
		generated, err := generate()
		if err != nil {
			return "", err
		}
		coordinator.key = generated
		action = app.PlatformCredentialGenerated
	}
	if err := validate(coordinator.key); err != nil {
		return "", err
	}
	coordinator.callbackCalls++
	if err := apply(coordinator.key, action); err != nil {
		return "", err
	}
	return action, nil
}

func (coordinator *testCoordinator) RemoveGatewayKeyAfter(
	ctx context.Context,
	platformID string,
	remove func() error,
) (app.PlatformCredentialAction, error) {
	coordinator.removeCalls++
	if ctx == nil || platformID != PlatformID || remove == nil {
		return "", errors.New("test_coordinator_invalid")
	}
	coordinator.callbackCalls++
	if err := remove(); err != nil {
		return "", err
	}
	if coordinator.key == nil {
		return app.PlatformCredentialUnchanged, nil
	}
	coordinator.key.Dispose()
	coordinator.key = nil
	return app.PlatformCredentialRemoved, nil
}

func TestJSON5SpanSplicePreservesEveryByteOutsideOwnedValue(t *testing.T) {
	raw := []byte("{\r\n" +
		"  // root future comment\r\n" +
		"  futureRoot: {odd: ['value',],},\r\n" +
		"  models: {\r\n" +
		"    mode: 'merge',\r\n" +
		"    'providers': {\r\n" +
		"      sibling: {futureField: {nested: true,},},\r\n" +
		"      'w8ro.com': {baseUrl: 'sentinel-wrong', apiKey: 'SENTINEL_OLD_KEY',},\r\n" +
		"    },\r\n" +
		"  },\r\n" +
		"}\r\n")
	root, err := parseJSON5(raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := validateOwnedPathUniqueness(root); err != nil {
		t.Fatal(err)
	}
	owned, found, err := ownedMember(root)
	if err != nil || !found {
		t.Fatalf("owned member: found=%v err=%v", found, err)
	}
	prefix := bytes.Clone(raw[:owned.value.start])
	suffix := bytes.Clone(raw[owned.value.end:])

	testModels := []ModelDescriptor{{ID: "w8ro.com", Name: "w8ro.com"}}
	candidate, err := spliceConnected(raw, root, []byte(testGatewayKey), testModels, config.GatewayBaseURL())
	if err != nil {
		t.Fatal(err)
	}
	defer clear(candidate)
	if !bytes.HasPrefix(candidate, prefix) || !bytes.HasSuffix(candidate, suffix) {
		t.Fatal("connect changed a byte outside the owned value span")
	}
	parsedCandidate, err := parseJSON5(candidate)
	if err != nil || !ownedCanonicalWithKey(candidate, parsedCandidate, []byte(testGatewayKey), testModels, config.GatewayBaseURL()) {
		t.Fatalf("candidate parse/canonical error = %v", err)
	}
	for _, untouched := range [][]byte{
		[]byte("// root future comment\r\n"),
		[]byte("futureRoot: {odd: ['value',],},\r\n"),
		[]byte("mode: 'merge',\r\n"),
		[]byte("sibling: {futureField: {nested: true,},},\r\n"),
	} {
		if bytes.Count(candidate, untouched) != 1 {
			t.Fatalf("unknown/future span changed: %q", untouched)
		}
	}
	if !bytes.HasSuffix(candidate, []byte("}\r\n")) {
		t.Fatal("connect changed CRLF or final-newline convention")
	}
}

func TestJSON5ScopedRemovePreservesUnknownAndFutureSpans(t *testing.T) {
	raw := []byte("{\n" +
		"  models: {\n" +
		"    mode: 'merge',\n" +
		"    providers: {\n" +
		"      sibling: {future: [1, 2,], apiKey: 'SENTINEL_UNRELATED_KEY'},\n" +
		"      'w8ro.com': {baseUrl: 'owned'}, // owned trailing comment\n" +
		"    },\n" +
		"    futureModels: {/* keep */ enabled: true},\n" +
		"  },\n" +
		"  futureRoot: 'keep',\n" +
		"}\n")
	root, err := parseJSON5(raw)
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := spliceDisconnected(raw, root)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(candidate)
	parsed, err := parseJSON5(candidate)
	if err != nil {
		t.Fatalf("removed candidate invalid: %v\n%s", err, candidate)
	}
	if _, found, err := ownedMember(parsed); err != nil || found {
		t.Fatalf("owned after remove: found=%v err=%v", found, err)
	}
	for _, untouched := range [][]byte{
		[]byte("sibling: {future: [1, 2,], apiKey: 'SENTINEL_UNRELATED_KEY'}"),
		[]byte("// owned trailing comment"),
		[]byte("futureModels: {/* keep */ enabled: true}"),
		[]byte("futureRoot: 'keep'"),
	} {
		if bytes.Count(candidate, untouched) != 1 {
			t.Fatalf("remove changed unknown/future span: %q", untouched)
		}
	}
}

func TestJSON5SetupRemoveRestoresOriginalFormatting(t *testing.T) {
	for name, raw := range openClawFormattingFixtures() {
		t.Run(name, func(t *testing.T) {
			root, err := parseJSON5(raw)
			if err != nil {
				t.Fatal(err)
			}
			testModels := []ModelDescriptor{{ID: "w8ro.com", Name: "w8ro.com"}}
			connected, err := spliceConnected(raw, root, []byte(testGatewayKey), testModels, config.GatewayBaseURL())
			if err != nil {
				t.Fatal(err)
			}
			connectedRoot, err := parseJSON5(connected)
			if err != nil {
				t.Fatalf("connected config invalid: %v\n%s", err, connected)
			}
			disconnected, err := spliceDisconnected(connected, connectedRoot)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(disconnected, raw) {
				t.Fatalf("setup/remove did not restore original bytes:\noriginal=%q\nfinal=%q", raw, disconnected)
			}
		})
	}
}

func TestJSON5InsertChangesOnlyOwnedMemberLine(t *testing.T) {
	for name, raw := range openClawFormattingFixtures() {
		t.Run(name, func(t *testing.T) {
			root, err := parseJSON5(raw)
			if err != nil {
				t.Fatal(err)
			}
			testModels := []ModelDescriptor{{ID: "w8ro.com", Name: "w8ro.com"}}
			connected, err := spliceConnected(raw, root, []byte(testGatewayKey), testModels, config.GatewayBaseURL())
			if err != nil {
				t.Fatal(err)
			}
			withoutOwned, ownedLine := removeOwnedMemberLine(t, connected)
			if !bytes.Equal(withoutOwned, raw) {
				t.Fatalf(
					"insert changed bytes outside the owned member line:\noriginal=%q\nwithout_owned=%q\nconnected=%q",
					raw,
					withoutOwned,
					connected,
				)
			}
			trimmed := bytes.TrimSuffix(ownedLine, []byte("\n"))
			if !bytes.HasPrefix(trimmed, []byte("      ")) ||
				bytes.HasSuffix(trimmed, []byte(" ")) || bytes.HasSuffix(trimmed, []byte("\t")) {
				t.Fatalf("owned member line has invalid indentation or trailing whitespace: %q", ownedLine)
			}
		})
	}
}

func openClawFormattingFixtures() map[string][]byte {
	return map[string][]byte{
		"without trailing comma": []byte("{\n" +
			"  // root comment\n" +
			"  \"models\": {\n" +
			"    // models comment\n" +
			"    \"providers\": {\n" +
			"      // user-maintained provider\n" +
			"      \"benim\":{\"baseUrl\":\"https://example.invalid/v1\"}\n" +
			"    }\n" +
			"  }\n" +
			"}\n"),
		"with trailing comma": []byte("{\n" +
			"  // root comment\n" +
			"  \"models\": {\n" +
			"    // models comment\n" +
			"    \"providers\": {\n" +
			"      // user-maintained provider\n" +
			"      \"benim\":{\"baseUrl\":\"https://example.invalid/v1\"},\n" +
			"    },\n" +
			"  },\n" +
			"}\n"),
	}
}

func removeOwnedMemberLine(t *testing.T, raw []byte) ([]byte, []byte) {
	t.Helper()
	lines := bytes.SplitAfter(raw, []byte("\n"))
	withoutOwned := make([]byte, 0, len(raw))
	var ownedLine []byte
	for _, line := range lines {
		if !bytes.Contains(line, []byte(`"w8ro.com":`)) {
			withoutOwned = append(withoutOwned, line...)
			continue
		}
		if ownedLine != nil {
			t.Fatal("connected config contains multiple owned member lines")
		}
		ownedLine = bytes.Clone(line)
	}
	if ownedLine == nil {
		t.Fatal("connected config has no owned member line")
	}
	return withoutOwned, ownedLine
}

func TestJSON5BoundariesAndOwnedPathDuplicatesFailClosed(t *testing.T) {
	for name, raw := range map[string]string{
		"root duplicate":      `{"models":{},"models":{}}`,
		"models duplicate":    `{"models":{"providers":{},"providers":{}}}`,
		"providers duplicate": `{"models":{"providers":{"w8ro.com":{},"w8ro.com":{}}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			root, err := parseJSON5([]byte(raw))
			if err != nil {
				t.Fatal(err)
			}
			if err := validateOwnedPathUniqueness(root); err == nil {
				t.Fatal("duplicate owned path was accepted")
			}
		})
	}
	overDepth := bytes.Repeat([]byte("["), maxNestingDepth+2)
	overDepth = append(overDepth, '0')
	overDepth = append(overDepth, bytes.Repeat([]byte("]"), maxNestingDepth+2)...)
	overDepth = append([]byte(`{"models":{"providers":{"w8ro.com":`), overDepth...)
	overDepth = append(overDepth, []byte("}}}")...)
	if _, err := parseJSON5(overDepth); err == nil {
		t.Fatal("depth limit was not enforced")
	}
	t.Run("file bytes", func(t *testing.T) {
		if _, err := parseJSON5(bytes.Repeat([]byte{' '}, maxConfigBytes+1)); err == nil {
			t.Fatal("file-byte limit was not enforced")
		}
	})
	t.Run("line bytes", func(t *testing.T) {
		raw := append([]byte(`{"value":"`), bytes.Repeat([]byte{'x'}, maxLineBytes+1)...)
		raw = append(raw, []byte(`"}`)...)
		if _, err := parseJSON5(raw); err == nil {
			t.Fatal("line-byte limit was not enforced")
		}
	})
	t.Run("key bytes", func(t *testing.T) {
		raw := append([]byte(`{"`), bytes.Repeat([]byte{'k'}, maxKeyBytes+1)...)
		raw = append(raw, []byte(`":true}`)...)
		if _, err := parseJSON5(raw); err == nil {
			t.Fatal("key-byte limit was not enforced")
		}
	})
	t.Run("node count", func(t *testing.T) {
		var raw bytes.Buffer
		raw.WriteString(`{"values":[`)
		for index := 0; index < maxNodeCount; index++ {
			raw.WriteString("null,\n")
		}
		raw.WriteString("]}")
		if _, err := parseJSON5(raw.Bytes()); err == nil {
			t.Fatal("node-count limit was not enforced")
		}
	})
}

func TestInspectReportsOpenClawWithoutHermesCapabilities(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	if err := os.Mkdir(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	port := mustTestPort(t, filepath.Join(stateDir, configFileName), acceptingValidator{})
	inspected, err := port.Inspect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	view := inspected.View()
	if view.HostFallback != nil ||
		view.Presence != app.PlatformPresenceAbsent ||
		view.EndpointVisibility != app.PlatformEndpointAbsent {
		t.Fatalf("OpenClaw inspection view = %+v", view)
	}
}

func TestInspectUsesDefaultDiscoveryWithoutEnvironmentOverrides(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	unsetEnvironment(t, "OPENCLAW_CONFIG_PATH")
	unsetEnvironment(t, "OPENCLAW_STATE_DIR")

	port, err := NewPlatformPort(home)
	if err != nil {
		t.Fatal(err)
	}
	inspected, err := port.Inspect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	view := inspected.View()
	if view.PlatformID != PlatformID ||
		view.Presence != app.PlatformPresenceAbsent ||
		view.EndpointVisibility != app.PlatformEndpointAbsent ||
		view.HostFallback != nil {
		t.Fatalf("default discovery inspection = %+v", view)
	}
	if _, err := os.Lstat(filepath.Join(home, ".openclaw", configFileName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("default discovery mutated config: %v", err)
	}
}

func unsetEnvironment(t *testing.T, name string) {
	t.Helper()
	value, present := os.LookupEnv(name)
	if err := os.Unsetenv(name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		var err error
		if present {
			err = os.Setenv(name, value)
		} else {
			err = os.Unsetenv(name)
		}
		if err != nil {
			t.Error(err)
		}
	})
}

func TestConfigDiscoveryPrecedence(t *testing.T) {
	root := t.TempDir()
	t.Run("config path override", func(t *testing.T) {
		configured := filepath.Join(root, "explicit.json")
		t.Setenv("OPENCLAW_CONFIG_PATH", configured)
		t.Setenv("OPENCLAW_STATE_DIR", filepath.Join(root, "ignored-state"))
		path, err := discoverConfig(os.Getenv("HOME"))
		if err != nil || path != configured {
			t.Fatalf("discovery = %q/%v", path, err)
		}
	})
	t.Run("state directory override", func(t *testing.T) {
		stateDir := filepath.Join(root, "state")
		t.Setenv("OPENCLAW_CONFIG_PATH", "")
		t.Setenv("OPENCLAW_STATE_DIR", stateDir)
		path, err := discoverConfig(os.Getenv("HOME"))
		if err != nil || path != filepath.Join(stateDir, configFileName) {
			t.Fatalf("discovery = %q/%v", path, err)
		}
	})
	t.Run("default state directory", func(t *testing.T) {
		t.Setenv("OPENCLAW_CONFIG_PATH", "")
		t.Setenv("OPENCLAW_STATE_DIR", "")
		t.Setenv("HOME", root)
		path, err := discoverConfig(os.Getenv("HOME"))
		if err != nil || path != filepath.Join(root, ".openclaw", configFileName) {
			t.Fatalf("discovery = %q/%v", path, err)
		}
	})
}

func TestConnectedApplyGeneratesMissingPlatformKey(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	if err := os.Mkdir(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	port := mustTestPort(t, filepath.Join(stateDir, configFileName), acceptingValidator{})
	coordinator := &testCoordinator{}
	t.Cleanup(func() {
		if coordinator.key != nil {
			coordinator.key.Dispose()
		}
	})
	inspected, err := port.Inspect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	planned, err := port.Plan(inspected, app.PlatformDesiredConnected)
	if err != nil {
		t.Fatal(err)
	}
	result, err := port.Apply(context.Background(), planned, coordinator)
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != app.PlatformApplyChanged ||
		result.CredentialAction != app.PlatformCredentialGenerated ||
		coordinator.key == nil || coordinator.key.Validate() != nil {
		t.Fatalf("generated-key Apply result = %+v", result)
	}
}

func TestApplyValidatorFailuresAreTypedSecretFreeAndNoMutation(t *testing.T) {
	tests := map[string]func(*testing.T) candidateValidator{
		"binary missing": func(t *testing.T) candidateValidator {
			return cliValidator{executable: filepath.Join(t.TempDir(), "missing-openclaw")}
		},
		"binary not executable": func(t *testing.T) candidateValidator {
			path := filepath.Join(t.TempDir(), "openclaw")
			if err := os.WriteFile(path, []byte("not executable"), 0o600); err != nil {
				t.Fatal(err)
			}
			return cliValidator{executable: path}
		},
		"unexpected output": func(t *testing.T) candidateValidator {
			path := writeValidatorScript(t, "printf 'SENTINEL_RAW_STDOUT'; printf 'SENTINEL_RAW_STDERR' >&2\n")
			return cliValidator{executable: path}
		},
	}
	for name, validator := range tests {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			configPath := filepath.Join(root, "state", configFileName)
			port := mustTestPort(t, configPath, validator(t))
			inspection, err := port.Inspect(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			plan, err := port.Plan(inspection, app.PlatformDesiredConnected)
			if err != nil {
				t.Fatal(err)
			}
			before := snapshotTestTree(t, root)
			_, err = port.Apply(context.Background(), plan, newTestCoordinator(t))
			if err == nil || err.Error() != "openclaw_validation_unavailable" {
				t.Fatalf("Apply error = %v", err)
			}
			rendered := fmt.Sprintf("%v", err)
			if strings.Contains(rendered, "SENTINEL_RAW_STDOUT") ||
				strings.Contains(rendered, "SENTINEL_RAW_STDERR") ||
				strings.Contains(rendered, testGatewayKey) {
				t.Fatalf("validator error leaked raw output or key: %q", rendered)
			}
			after := snapshotTestTree(t, root)
			if !bytes.Equal(before, after) {
				t.Fatalf("validator failure mutated target tree:\nbefore=%q\nafter=%q", before, after)
			}
		})
	}
}

func TestDisconnectDoesNotDependOnOfficialValidator(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	if err := os.Mkdir(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(stateDir, configFileName)
	raw := []byte(`{"models":{"mode":"merge","providers":{"sibling":{"future":true},"w8ro.com":{"baseUrl":"http://127.0.0.1:8765/v1","apiKey":"SENTINEL_OPENCLAW_PLATFORM_GATEWAY_KEY","api":"openai-completions","models":[{"id":"w8ro.com","name":"w8ro.com"}]}}}}`)
	if err := os.WriteFile(configPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	missingValidator := cliValidator{executable: filepath.Join(t.TempDir(), "missing-openclaw")}
	port := mustTestPort(t, configPath, missingValidator)
	inspection, err := port.Inspect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	planned, err := port.Plan(inspection, app.PlatformDesiredDisconnected)
	if err != nil {
		t.Fatal(err)
	}
	result, err := port.Apply(context.Background(), planned, newTestCoordinator(t))
	if err != nil {
		t.Fatalf("disconnect was blocked by absent validator: %v", err)
	}
	if result.Status != app.PlatformApplyChanged || result.EndpointVisibility != app.PlatformEndpointAbsent {
		t.Fatalf("disconnect result = %+v", result)
	}
	after, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(after, []byte(`"w8ro.com"`)) || !bytes.Contains(after, []byte(`"sibling"`)) {
		t.Fatalf("scoped remove result = %s", after)
	}
}

func TestCLIValidatorAcceptsExpectedShapeWithoutExposingCandidate(t *testing.T) {
	script := writeValidatorScript(t, "printf '{\"valid\":true,\"path\":\"sentinel\",\"warnings\":[]}\\n'\n")
	candidate := []byte(`{"models":{"providers":{}}}`)
	before := bytes.Clone(candidate)
	if err := (cliValidator{executable: script, tempBase: filepath.Join(filepath.Dir(script), ".w8ro")}).Validate(context.Background(), candidate); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, candidate) {
		t.Fatal("validator changed caller candidate bytes")
	}
}

func TestCLIValidatorCommandSpecificationDeepCopiesBackingSlices(t *testing.T) {
	prefix := []string{"-p", "profile", "binary"}
	env := []string{"A=1", "B=2"}
	validator := newCLIValidator("cmd", prefix, "temp", env)

	prefix[0] = "mutated"
	env[0] = "mutated"

	if validator.prefixArgs[0] == "mutated" {
		t.Fatal("cliValidator did not deep-copy prefixArgs")
	}
	if validator.baseEnv[0] == "mutated" {
		t.Fatal("cliValidator did not deep-copy baseEnv")
	}
}

func TestNewPlatformPortBaseURLStrictValidationMatrix(t *testing.T) {
	dummyValidator := acceptingValidator{}
	validConfig := filepath.Join(t.TempDir(), configFileName)

	accepted := []string{
		config.GatewayBaseURL(),
		"http://127.0.0.1:54321/v1",
		"http://127.0.0.2:9000/v1",
		"http://[::1]:54321/v1",
	}
	for _, rawURL := range accepted {
		port, err := newPlatformPort(validConfig, dummyValidator, nil, rawURL)
		if err != nil || port == nil {
			t.Errorf("expected accepted baseURL %q, got err: %v", rawURL, err)
		}
	}

	rejected := []string{
		"",
		"http://127.0.0.2:8765/v1",
		"http://[::1]:8765/v1",
		"https://127.0.0.1:54321/v1",
		"http://192.168.1.1:54321/v1",
		"http://8.8.8.8:54321/v1",
		"http://localhost:54321/v1",
		"http://127.0.0.1:54321/",
		"http://127.0.0.1:54321/v2",
		"http://127.0.0.1:54321",
		"http://user:pass@127.0.0.1:54321/v1",
		"http://127.0.0.1:54321/v1?foo=bar",
		"http://127.0.0.1:54321/v1#section",
		"http://127.0.0.1:0/v1",
		"http://127.0.0.1:70000/v1",
		"http://127.0.0.1:abc/v1",
		"http://127.0.0.1/v1",
	}
	for _, rawURL := range rejected {
		port, err := newPlatformPort(validConfig, dummyValidator, nil, rawURL)
		if err == nil || port != nil {
			t.Errorf("expected rejected baseURL %q, but got port without error", rawURL)
		}
	}
}

type staticTestResolver struct {
	snapshot ModelSnapshot
	err      error
}

func (r staticTestResolver) ResolveOpenClawSnapshot(_ context.Context) (ModelSnapshot, error) {
	return r.snapshot, r.err
}

func defaultTestResolver() ModelResolver {
	return staticTestResolver{
		snapshot: ModelSnapshot{
			Available: true,
			Models: []ModelDescriptor{
				{ID: "w8ro.com", Name: "w8ro.com"},
			},
		},
	}
}

func mustTestPort(
	t *testing.T,
	configPath string,
	validator candidateValidator,
) app.PlatformPort {
	t.Helper()
	return mustTestPortWithResolver(t, configPath, validator, defaultTestResolver())
}

func mustTestPortWithResolver(
	t *testing.T,
	configPath string,
	validator candidateValidator,
	resolver ModelResolver,
) app.PlatformPort {
	t.Helper()
	port, err := newPlatformPort(configPath, validator, resolver, config.GatewayBaseURL())
	if err != nil {
		t.Fatal(err)
	}
	return port
}

func writeValidatorScript(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "openclaw")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func snapshotTestTree(t *testing.T, root string) []byte {
	t.Helper()
	var snapshot []byte
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == root {
			return nil
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		snapshot = append(snapshot, []byte(relative)...)
		snapshot = append(snapshot, 0)
		snapshot = append(snapshot, []byte(info.Mode().String())...)
		snapshot = append(snapshot, 0)
		if info.Mode().IsRegular() {
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			snapshot = append(snapshot, raw...)
		}
		snapshot = append(snapshot, 0)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

var _ app.PlatformCredentialCoordinator = (*testCoordinator)(nil)

func TestInspectVisibilityMatrix(t *testing.T) {
	validModels := []ModelDescriptor{
		{ID: "openai/gpt-4o", Name: "GPT-4o"},
		{ID: "anthropic/claude-3-5-sonnet", Name: "Claude 3.5 Sonnet"},
	}

	validConfigRaw := `{"models":{"mode":"merge","providers":{"w8ro.com":{"baseUrl":"http://127.0.0.1:8765/v1","apiKey":"` + testGatewayKey + `","api":"openai-completions","auth":"api-key","timeoutSeconds":3900,"models":[{"id":"openai/gpt-4o","name":"GPT-4o","input":["text"]},{"id":"anthropic/claude-3-5-sonnet","name":"Claude 3.5 Sonnet","input":["text"]}]}}}}`
	canonicalValidConfigRaw := `{"models":{"mode":"merge","providers":{"w8ro.com":{"baseUrl":"http://127.0.0.1:8765/v1","apiKey":"` + testGatewayKey + `","api":"openai-completions","auth":"api-key","timeoutSeconds":3900,"models":[{"id":"openai/gpt-4o","name":"GPT-4o","compat":{"supportsStore":false,"supportsDeveloperRole":false,"supportsStrictMode":false,"supportsTools":true,"toolSchemaProfile":"gemini"},"input":["text"]},{"id":"anthropic/claude-3-5-sonnet","name":"Claude 3.5 Sonnet","compat":{"supportsStore":false,"supportsDeveloperRole":false,"supportsStrictMode":false,"supportsTools":true,"toolSchemaProfile":"gemini"},"input":["text"]}]}}}}`
	canonicalValidConfigWithContextRaw := `{"models":{"mode":"merge","providers":{"w8ro.com":{"baseUrl":"http://127.0.0.1:8765/v1","apiKey":"` + testGatewayKey + `","api":"openai-completions","auth":"api-key","timeoutSeconds":3900,"models":[{"id":"openai/gpt-4o","name":"GPT-4o","contextWindow":128000,"compat":{"supportsStore":false,"supportsDeveloperRole":false,"supportsStrictMode":false,"supportsTools":true,"toolSchemaProfile":"gemini"},"input":["text"]},{"id":"anthropic/claude-3-5-sonnet","name":"Claude 3.5 Sonnet","contextWindow":1000000,"compat":{"supportsStore":false,"supportsDeveloperRole":false,"supportsStrictMode":false,"supportsTools":true,"toolSchemaProfile":"gemini"},"input":["text"]}]}}}}`
	validConfigWithContextRaw := `{"models":{"mode":"merge","providers":{"w8ro.com":{"baseUrl":"http://127.0.0.1:8765/v1","apiKey":"` + testGatewayKey + `","api":"openai-completions","auth":"api-key","timeoutSeconds":3900,"models":[{"id":"openai/gpt-4o","name":"GPT-4o","contextWindow":128000,"input":["text"]},{"id":"anthropic/claude-3-5-sonnet","name":"Claude 3.5 Sonnet","contextWindow":1000000,"input":["text"]}]}}}}`
	extraOwnedProviderFieldRaw := strings.Replace(canonicalValidConfigRaw, `"baseUrl":`, `"future":true,"baseUrl":`, 1)
	extraOwnedModelFieldRaw := strings.Replace(canonicalValidConfigRaw, `"name":"GPT-4o"`, `"name":"GPT-4o","extra":true`, 1)
	reversedOrderConfigRaw := `{"models":{"mode":"merge","providers":{"w8ro.com":{"baseUrl":"http://127.0.0.1:8765/v1","apiKey":"` + testGatewayKey + `","api":"openai-completions","auth":"api-key","timeoutSeconds":3900,"models":[{"id":"anthropic/claude-3-5-sonnet","name":"Claude 3.5 Sonnet"},{"id":"openai/gpt-4o","name":"GPT-4o"}]}}}}`
	nameMismatchConfigRaw := `{"models":{"mode":"merge","providers":{"w8ro.com":{"baseUrl":"http://127.0.0.1:8765/v1","apiKey":"` + testGatewayKey + `","api":"openai-completions","auth":"api-key","timeoutSeconds":3900,"models":[{"id":"openai/gpt-4o","name":"Different Name"},{"id":"anthropic/claude-3-5-sonnet","name":"Claude 3.5 Sonnet"}]}}}}`
	placeholderConfigRaw := `{"models":{"mode":"merge","providers":{"foreign-provider":{"baseUrl":"http://127.0.0.1:8765/v1","apiKey":"` + testGatewayKey + `","api":"openai-completions","models":[{"id":"foreign-provider","name":"foreign-provider"}]}}}}`
	placeholderWithContextRaw := `{"models":{"mode":"merge","providers":{"foreign-provider":{"baseUrl":"http://127.0.0.1:8765/v1","apiKey":"` + testGatewayKey + `","api":"openai-completions","models":[{"id":"foreign-provider","name":"foreign-provider","contextWindow":128000}]}}}}`
	missingKeyConfigRaw := `{"models":{"mode":"merge","providers":{"w8ro.com":{"baseUrl":"http://127.0.0.1:8765/v1","apiKey":"","api":"openai-completions","models":[{"id":"openai/gpt-4o","name":"GPT-4o"}]}}}}`
	emptyModelsConfigRaw := `{"models":{"mode":"merge","providers":{"w8ro.com":{"baseUrl":"http://127.0.0.1:8765/v1","apiKey":"` + testGatewayKey + `","api":"openai-completions","models":[]}}}}`

	t.Run("resolver unavailable", func(t *testing.T) {
		resolvers := []struct {
			resolverName string
			resolver     ModelResolver
		}{
			{resolverName: "nil resolver", resolver: nil},
			{resolverName: "ordinary error resolver", resolver: testOrdinaryErrorResolver{err: errors.New("resolver unavailable")}},
		}

		tests := []struct {
			name           string
			configContent  string
			absentFile     bool
			wantPresence   app.PlatformPresence
			wantVisibility app.PlatformEndpointVisibility
		}{
			{
				name:           "absent config",
				absentFile:     true,
				wantPresence:   app.PlatformPresenceAbsent,
				wantVisibility: app.PlatformEndpointAbsent,
			},
			{
				name:           "foreign placeholder without contextWindow",
				configContent:  placeholderConfigRaw,
				wantPresence:   app.PlatformPresencePresent,
				wantVisibility: app.PlatformEndpointAbsent,
			},
			{
				name:           "foreign placeholder with contextWindow",
				configContent:  placeholderWithContextRaw,
				wantPresence:   app.PlatformPresencePresent,
				wantVisibility: app.PlatformEndpointAbsent,
			},
			{
				name:           "missing apiKey",
				configContent:  missingKeyConfigRaw,
				wantPresence:   app.PlatformPresencePresent,
				wantVisibility: app.PlatformEndpointMisconfigured,
			},
			{
				name:           "empty models",
				configContent:  emptyModelsConfigRaw,
				wantPresence:   app.PlatformPresencePresent,
				wantVisibility: app.PlatformEndpointMisconfigured,
			},
			{
				name:           "canonical retained snapshot without contextWindow",
				configContent:  canonicalValidConfigRaw,
				wantPresence:   app.PlatformPresencePresent,
				wantVisibility: app.PlatformEndpointVisible,
			},
			{
				name:           "canonical retained snapshot with contextWindow",
				configContent:  canonicalValidConfigWithContextRaw,
				wantPresence:   app.PlatformPresencePresent,
				wantVisibility: app.PlatformEndpointVisible,
			},
			{
				name:           "missing compat without contextWindow is misconfigured",
				configContent:  validConfigRaw,
				wantPresence:   app.PlatformPresencePresent,
				wantVisibility: app.PlatformEndpointMisconfigured,
			},
			{
				name:           "missing compat with contextWindow is misconfigured",
				configContent:  validConfigWithContextRaw,
				wantPresence:   app.PlatformPresencePresent,
				wantVisibility: app.PlatformEndpointMisconfigured,
			},
			{
				name:           "extra owned provider field is misconfigured",
				configContent:  extraOwnedProviderFieldRaw,
				wantPresence:   app.PlatformPresencePresent,
				wantVisibility: app.PlatformEndpointMisconfigured,
			},
			{
				name:           "extra owned model field is misconfigured",
				configContent:  extraOwnedModelFieldRaw,
				wantPresence:   app.PlatformPresencePresent,
				wantVisibility: app.PlatformEndpointMisconfigured,
			},
		}

		for _, res := range resolvers {
			t.Run(res.resolverName, func(t *testing.T) {
				for _, tc := range tests {
					t.Run(tc.name, func(t *testing.T) {
						root := t.TempDir()
						configPath := filepath.Join(root, "openclaw.json")
						if !tc.absentFile {
							if err := os.WriteFile(configPath, []byte(tc.configContent), 0o600); err != nil {
								t.Fatal(err)
							}
						}
						port := mustTestPortWithResolver(t, configPath, acceptingValidator{}, res.resolver)
						inspected, err := port.Inspect(context.Background())
						if err != nil {
							t.Fatal(err)
						}
						view := inspected.View()
						if view.Presence != tc.wantPresence {
							t.Fatalf("presence = %v want %v", view.Presence, tc.wantPresence)
						}
						if view.EndpointVisibility != tc.wantVisibility {
							t.Fatalf("visibility = %v want %v", view.EndpointVisibility, tc.wantVisibility)
						}
					})
				}
			})
		}
	})

	t.Run("resolver available", func(t *testing.T) {
		resolver := staticTestResolver{
			snapshot: ModelSnapshot{
				Available: true,
				Models:    validModels,
			},
		}

		tests := []struct {
			name           string
			configContent  string
			absentFile     bool
			wantPresence   app.PlatformPresence
			wantVisibility app.PlatformEndpointVisibility
		}{
			{
				name:           "absent config",
				absentFile:     true,
				wantPresence:   app.PlatformPresenceAbsent,
				wantVisibility: app.PlatformEndpointAbsent,
			},
			{
				name:           "matching models and order",
				configContent:  canonicalValidConfigRaw,
				wantPresence:   app.PlatformPresencePresent,
				wantVisibility: app.PlatformEndpointVisible,
			},
			{
				name:           "missing compat is misconfigured",
				configContent:  validConfigRaw,
				wantPresence:   app.PlatformPresencePresent,
				wantVisibility: app.PlatformEndpointMisconfigured,
			},
			{
				name:           "legacy 4-field compat without toolSchemaProfile is misconfigured",
				configContent:  `{"models":{"mode":"merge","providers":{"w8ro.com":{"baseUrl":"http://127.0.0.1:8765/v1","apiKey":"` + testGatewayKey + `","api":"openai-completions","auth":"api-key","timeoutSeconds":3900,"models":[{"id":"openai/gpt-4o","name":"GPT-4o","compat":{"supportsStore":false,"supportsDeveloperRole":false,"supportsStrictMode":false,"supportsTools":true},"input":["text"]},{"id":"anthropic/claude-3-5-sonnet","name":"Claude 3.5 Sonnet","compat":{"supportsStore":false,"supportsDeveloperRole":false,"supportsStrictMode":false,"supportsTools":true},"input":["text"]}]}}}}`,
				wantPresence:   app.PlatformPresencePresent,
				wantVisibility: app.PlatformEndpointMisconfigured,
			},
			{
				name:           "wrong toolSchemaProfile is misconfigured",
				configContent:  `{"models":{"mode":"merge","providers":{"w8ro.com":{"baseUrl":"http://127.0.0.1:8765/v1","apiKey":"` + testGatewayKey + `","api":"openai-completions","auth":"api-key","timeoutSeconds":3900,"models":[{"id":"openai/gpt-4o","name":"GPT-4o","compat":{"supportsStore":false,"supportsDeveloperRole":false,"supportsStrictMode":false,"supportsTools":true,"toolSchemaProfile":"claude"},"input":["text"]},{"id":"anthropic/claude-3-5-sonnet","name":"Claude 3.5 Sonnet","compat":{"supportsStore":false,"supportsDeveloperRole":false,"supportsStrictMode":false,"supportsTools":true,"toolSchemaProfile":"gemini"},"input":["text"]}]}}}}`,
				wantPresence:   app.PlatformPresencePresent,
				wantVisibility: app.PlatformEndpointMisconfigured,
			},
			{
				name:           "malformed toolSchemaProfile is misconfigured",
				configContent:  `{"models":{"mode":"merge","providers":{"w8ro.com":{"baseUrl":"http://127.0.0.1:8765/v1","apiKey":"` + testGatewayKey + `","api":"openai-completions","auth":"api-key","timeoutSeconds":3900,"models":[{"id":"openai/gpt-4o","name":"GPT-4o","compat":{"supportsStore":false,"supportsDeveloperRole":false,"supportsStrictMode":false,"supportsTools":true,"toolSchemaProfile":123},"input":["text"]},{"id":"anthropic/claude-3-5-sonnet","name":"Claude 3.5 Sonnet","compat":{"supportsStore":false,"supportsDeveloperRole":false,"supportsStrictMode":false,"supportsTools":true,"toolSchemaProfile":"gemini"},"input":["text"]}]}}}}`,
				wantPresence:   app.PlatformPresencePresent,
				wantVisibility: app.PlatformEndpointMisconfigured,
			},
			{
				name:           "duplicate toolSchemaProfile is misconfigured",
				configContent:  `{"models":{"mode":"merge","providers":{"w8ro.com":{"baseUrl":"http://127.0.0.1:8765/v1","apiKey":"` + testGatewayKey + `","api":"openai-completions","auth":"api-key","timeoutSeconds":3900,"models":[{"id":"openai/gpt-4o","name":"GPT-4o","compat":{"supportsStore":false,"supportsDeveloperRole":false,"supportsStrictMode":false,"supportsTools":true,"toolSchemaProfile":"gemini","toolSchemaProfile":"gemini"},"input":["text"]},{"id":"anthropic/claude-3-5-sonnet","name":"Claude 3.5 Sonnet","compat":{"supportsStore":false,"supportsDeveloperRole":false,"supportsStrictMode":false,"supportsTools":true,"toolSchemaProfile":"gemini"},"input":["text"]}]}}}}`,
				wantPresence:   app.PlatformPresencePresent,
				wantVisibility: app.PlatformEndpointMisconfigured,
			},
			{
				name:           "reversed order is misconfigured",
				configContent:  reversedOrderConfigRaw,
				wantPresence:   app.PlatformPresencePresent,
				wantVisibility: app.PlatformEndpointMisconfigured,
			},
			{
				name:           "name mismatch is misconfigured",
				configContent:  nameMismatchConfigRaw,
				wantPresence:   app.PlatformPresencePresent,
				wantVisibility: app.PlatformEndpointMisconfigured,
			},
			{
				name:           "extra owned provider field is misconfigured",
				configContent:  extraOwnedProviderFieldRaw,
				wantPresence:   app.PlatformPresencePresent,
				wantVisibility: app.PlatformEndpointMisconfigured,
			},
			{
				name:           "extra owned model field is misconfigured",
				configContent:  extraOwnedModelFieldRaw,
				wantPresence:   app.PlatformPresencePresent,
				wantVisibility: app.PlatformEndpointMisconfigured,
			},
			{
				name:           "old placeholder is foreign",
				configContent:  placeholderConfigRaw,
				wantPresence:   app.PlatformPresencePresent,
				wantVisibility: app.PlatformEndpointAbsent,
			},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				root := t.TempDir()
				configPath := filepath.Join(root, "openclaw.json")
				if !tc.absentFile {
					if err := os.WriteFile(configPath, []byte(tc.configContent), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				port := mustTestPortWithResolver(t, configPath, acceptingValidator{}, resolver)
				inspected, err := port.Inspect(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				view := inspected.View()
				if view.Presence != tc.wantPresence {
					t.Fatalf("presence = %v want %v", view.Presence, tc.wantPresence)
				}
				if view.EndpointVisibility != tc.wantVisibility {
					t.Fatalf("visibility = %v want %v", view.EndpointVisibility, tc.wantVisibility)
				}
			})
		}
	})
}

func TestPlanResolverFailClosedAndZeroModels(t *testing.T) {
	root := t.TempDir()
	configPath := filepath.Join(root, "openclaw.json")

	t.Run("nil resolver connected plan fails closed", func(t *testing.T) {
		port := mustTestPortWithResolver(t, configPath, acceptingValidator{}, nil)
		inspected, err := port.Inspect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		_, err = port.Plan(inspected, app.PlatformDesiredConnected)
		if err == nil || err.Error() != "openclaw_plan_invalid" {
			t.Fatalf("Plan(Connected) error = %v want openclaw_plan_invalid", err)
		}
		// Disconnected plan succeeds independently
		plan, err := port.Plan(inspected, app.PlatformDesiredDisconnected)
		if err != nil {
			t.Fatalf("Plan(Disconnected) error = %v", err)
		}
		if plan.View().DesiredState != app.PlatformDesiredDisconnected {
			t.Fatalf("Plan view = %+v", plan.View())
		}
	})

	t.Run("resolver error connected plan fails closed", func(t *testing.T) {
		port := mustTestPortWithResolver(t, configPath, acceptingValidator{}, staticTestResolver{
			err: errors.New("upstream failure"),
		})
		inspected, err := port.Inspect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		_, err = port.Plan(inspected, app.PlatformDesiredConnected)
		if err == nil || err.Error() != "openclaw_plan_invalid" {
			t.Fatalf("Plan(Connected) error = %v want openclaw_plan_invalid", err)
		}
	})

	t.Run("zero models connected plan fails closed", func(t *testing.T) {
		port := mustTestPortWithResolver(t, configPath, acceptingValidator{}, staticTestResolver{
			snapshot: ModelSnapshot{Available: true, Models: nil},
		})
		inspected, err := port.Inspect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		_, err = port.Plan(inspected, app.PlatformDesiredConnected)
		if err == nil || err.Error() != "openclaw_plan_invalid" {
			t.Fatalf("Plan(Connected) error = %v want openclaw_plan_invalid", err)
		}
	})
}

func TestForeignProviderPlaceholderStaysForeignAcrossLifecycle(t *testing.T) {
	placeholderRaw := []byte(`{
  "models": {
    "mode": "merge",
    "providers": {
      "foreign-provider": {
        "baseUrl": "http://127.0.0.1:8765/v1",
        "apiKey": "` + testGatewayKey + `",
        "api": "openai-completions",
        "models": [{"id": "foreign-provider", "name": "foreign-provider"}]
      }
    }
  }
}`)
	for _, available := range []bool{false, true} {
		t.Run(fmt.Sprintf("resolver_available_%t", available), func(t *testing.T) {
			directory := t.TempDir()
			if err := os.Chmod(directory, 0o700); err != nil {
				t.Fatal(err)
			}
			configPath := filepath.Join(directory, "openclaw.json")
			if err := os.WriteFile(configPath, placeholderRaw, 0o600); err != nil {
				t.Fatal(err)
			}
			resolver := staticTestResolver{snapshot: ModelSnapshot{Available: available, Models: []ModelDescriptor{{ID: "sentinel/model", Name: "Sentinel model"}}}}
			port := mustTestPortWithResolver(t, configPath, acceptingValidator{}, resolver)
			inspected, err := port.Inspect(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if inspected.View().Presence != app.PlatformPresencePresent || inspected.View().EndpointVisibility != app.PlatformEndpointAbsent {
				t.Fatalf("foreign entry is owned: %+v", inspected.View())
			}
			plan, err := port.Plan(inspected, app.PlatformDesiredDisconnected)
			if err != nil {
				t.Fatal(err)
			}
			coordinator := newTestCoordinator(t)
			if _, err := port.Apply(context.Background(), plan, coordinator); err != nil {
				t.Fatal(err)
			}
			unchanged, err := os.ReadFile(configPath)
			if err != nil || !bytes.Equal(unchanged, placeholderRaw) {
				t.Fatal("foreign-only remove rewrote config")
			}
			if !available {
				if _, err := port.Plan(inspected, app.PlatformDesiredConnected); err == nil {
					t.Fatal("connected plan accepted unavailable resolver")
				}
				return
			}
			root, err := parseJSON5(placeholderRaw)
			if err != nil {
				t.Fatal(err)
			}
			models, _, _ := findUniqueMember(root, "models")
			providers, _, _ := findUniqueMember(models.value, "providers")
			foreign := providers.value.object.members[0]
			foreignBytes := append([]byte(nil), placeholderRaw[foreign.value.start:foreign.value.end]...)
			for _, desired := range []app.PlatformDesiredState{app.PlatformDesiredConnected, app.PlatformDesiredConnected, app.PlatformDesiredDisconnected} {
				current, err := port.Inspect(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				plan, err := port.Plan(current, desired)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := port.Apply(context.Background(), plan, coordinator); err != nil {
					t.Fatal(err)
				}
				after, err := os.ReadFile(configPath)
				if err != nil {
					t.Fatal(err)
				}
				root, err := parseJSON5(after)
				if err != nil {
					t.Fatal(err)
				}
				models, _, _ := findUniqueMember(root, "models")
				providers, _, _ := findUniqueMember(models.value, "providers")
				retained, found, err := findUniqueMember(providers.value, foreign.key)
				if err != nil || !found || !bytes.Equal(after[retained.value.start:retained.value.end], foreignBytes) {
					t.Fatal("foreign provider bytes changed")
				}
			}
		})
	}
}

func TestApplyNoOpWhenAlreadyDesired(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	if err := os.Mkdir(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(stateDir, "openclaw.json")
	dynamicModels := []ModelDescriptor{
		{ID: "google-gemini/gemini-2.5-flash", Name: "Gemini 2.5 Flash"},
	}
	resolver := staticTestResolver{
		snapshot: ModelSnapshot{Available: true, Models: dynamicModels},
	}
	port := mustTestPortWithResolver(t, configPath, acceptingValidator{}, resolver)

	// First connect
	inspected, err := port.Inspect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	plan, err := port.Plan(inspected, app.PlatformDesiredConnected)
	if err != nil {
		t.Fatal(err)
	}
	coordinator := newTestCoordinator(t)
	res1, err := port.Apply(context.Background(), plan, coordinator)
	if err != nil {
		t.Fatal(err)
	}
	if res1.Status != app.PlatformApplyChanged {
		t.Fatalf("first apply status = %v", res1.Status)
	}

	// Second connect with same models and key -> NoOp
	inspected2, err := port.Inspect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	plan2, err := port.Plan(inspected2, app.PlatformDesiredConnected)
	if err != nil {
		t.Fatal(err)
	}
	res2, err := port.Apply(context.Background(), plan2, coordinator)
	if err != nil {
		t.Fatal(err)
	}
	if res2.Status != app.PlatformApplyNoOp {
		t.Fatalf("second apply status = %v want NoOp", res2.Status)
	}
}

func TestApplyStalePreconditionRejected(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	if err := os.Mkdir(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(stateDir, "openclaw.json")
	if err := os.WriteFile(configPath, []byte(`{"models":{"mode":"merge"}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	port := mustTestPort(t, configPath, acceptingValidator{})
	inspected, err := port.Inspect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	plan, err := port.Plan(inspected, app.PlatformDesiredConnected)
	if err != nil {
		t.Fatal(err)
	}

	// External mutation causing digest drift
	if err := os.WriteFile(configPath, []byte(`{"models":{"mode":"merge","mutated":true}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	coordinator := newTestCoordinator(t)
	_, err = port.Apply(context.Background(), plan, coordinator)
	if err == nil || err.Error() != "openclaw_apply_stale" {
		t.Fatalf("Apply stale error = %v want openclaw_apply_stale", err)
	}
}

func TestApplyUnrelatedBytesPreserved(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	if err := os.Mkdir(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(stateDir, "openclaw.json")
	rawWithComments := []byte(`{
  // Top-level comment
  futureConfig: {enabled: true,},
  models: {
    // Mode comment
    mode: 'merge',
    providers: {
      sibling: {
        baseUrl: 'https://sibling.invalid/v1',
        apiKey: 'SENTINEL_SIBLING_KEY',
      },
    },
  },
}
`)
	if err := os.WriteFile(configPath, rawWithComments, 0o600); err != nil {
		t.Fatal(err)
	}

	port := mustTestPort(t, configPath, acceptingValidator{})
	inspected, err := port.Inspect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	plan, err := port.Plan(inspected, app.PlatformDesiredConnected)
	if err != nil {
		t.Fatal(err)
	}
	coordinator := newTestCoordinator(t)
	res, err := port.Apply(context.Background(), plan, coordinator)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != app.PlatformApplyChanged {
		t.Fatalf("apply status = %v", res.Status)
	}

	after, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, expectedFragment := range [][]byte{
		[]byte("// Top-level comment"),
		[]byte("futureConfig: {enabled: true,}"),
		[]byte("// Mode comment"),
		[]byte("sibling: {"),
		[]byte("baseUrl: 'https://sibling.invalid/v1'"),
		[]byte("apiKey: 'SENTINEL_SIBLING_KEY'"),
	} {
		if !bytes.Contains(after, expectedFragment) {
			t.Fatalf("lost fragment %q from config: %s", expectedFragment, after)
		}
	}
}

func TestApplyCandidateSizeLimit8MiB(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	if err := os.Mkdir(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(stateDir, "openclaw.json")

	// Create sibling config that is just under 8 MiB so readSource/Inspect accepts it,
	// formatted across multiple lines to respect maxLineBytes and maxTokenBytes (1 MiB).
	// When w8ro.com provider is spliced in, candidate exceeds maxConfigBytes (8 MiB = 8 << 20).
	var largeBuf bytes.Buffer
	largeBuf.WriteString("{\n  \"models\": {\n    \"mode\": \"merge\",\n    \"providers\": {\n      \"sibling\": {\n        \"data\": [\n")
	chunkSize := 500 * 1024
	numChunks := (8*1024*1024 - 400) / chunkSize
	for i := 0; i < numChunks; i++ {
		largeBuf.WriteString("          \"")
		largeBuf.Write(bytes.Repeat([]byte("A"), chunkSize-16))
		largeBuf.WriteString("\",\n")
	}
	footer := "        ]\n      }\n    }\n  }\n}\n"
	remaining := (8*1024*1024 - 50) - largeBuf.Len() - len(footer)
	if remaining > 15 {
		largeBuf.WriteString("          \"")
		largeBuf.Write(bytes.Repeat([]byte("B"), remaining-15))
		largeBuf.WriteString("\"\n")
	}
	largeBuf.WriteString(footer)
	largeRaw := largeBuf.Bytes()

	if err := os.WriteFile(configPath, largeRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	beforeSnapshot := snapshotTestTree(t, root)

	validatorCalled := false
	trackingValidator := validatorFunc(func(_ context.Context, _ []byte) error {
		validatorCalled = true
		return nil
	})

	port := mustTestPort(t, configPath, trackingValidator)
	inspected, err := port.Inspect(context.Background())
	if err != nil {
		t.Fatalf("Inspect error = %v", err)
	}
	plan, err := port.Plan(inspected, app.PlatformDesiredConnected)
	if err != nil {
		t.Fatal(err)
	}

	coordinator := newTestCoordinator(t)
	_, err = port.Apply(context.Background(), plan, coordinator)
	if err == nil || err.Error() != "openclaw_apply_invalid" {
		t.Fatalf("Apply 8 MiB limit error = %v want openclaw_apply_invalid", err)
	}
	if validatorCalled {
		t.Fatal("validator was called despite candidate exceeding 8 MiB limit")
	}
	afterSnapshot := snapshotTestTree(t, root)
	if !bytes.Equal(beforeSnapshot, afterSnapshot) {
		t.Fatalf("oversized candidate mutated target directory")
	}
}

type validatorFunc func(context.Context, []byte) error

func (f validatorFunc) Validate(ctx context.Context, candidate []byte) error {
	return f(ctx, candidate)
}

type countingMutableResolver struct {
	calls  int
	models []ModelDescriptor
}

func (r *countingMutableResolver) ResolveOpenClawSnapshot(_ context.Context) (ModelSnapshot, error) {
	r.calls++
	return ModelSnapshot{
		Available: true,
		Models:    r.models,
	}, nil
}

func TestInspectPlanApplyLifecycleCountingResolverAndFrozenSnapshotImmutability(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	if err := os.Mkdir(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(stateDir, "openclaw.json")

	limitAlpha, err := NewContextLimit(128000)
	if err != nil {
		t.Fatal(err)
	}
	initialModels := []ModelDescriptor{
		{ID: "model-alpha", Name: "Alpha Model", ContextWindow: limitAlpha},
		{ID: "model-beta", Name: "Beta Model"},
	}

	// Resolver holds mutable output slice directly
	resolverModels := append([]ModelDescriptor(nil), initialModels...)
	resolver := &countingMutableResolver{
		models: resolverModels,
	}

	port := mustTestPortWithResolver(t, configPath, acceptingValidator{}, resolver)

	// Step 1: Inspect - resolver is called exact once
	inspected, err := port.Inspect(context.Background())
	if err != nil {
		t.Fatalf("Inspect error = %v", err)
	}
	if resolver.calls != 1 {
		t.Fatalf("Inspect resolver calls = %d want exact 1", resolver.calls)
	}

	// Step 2: Mutate resolver output slice directly AFTER Inspect
	resolverModels[0].Name = "MUTATED_RESOLVER_OUTPUT"
	resolverModels[0].ContextWindow = ContextLimit{value: 999999, present: true}
	resolverModels[1].ID = "MUTATED_ID"
	resolver.models = append(resolver.models, ModelDescriptor{ID: "model-gamma", Name: "Gamma Model"})

	// Verify Inspect copy is immune to resolver output slice mutation
	concreteInspection, ok := inspected.(inspection)
	if !ok {
		t.Fatalf("unexpected inspected type %T", inspected)
	}
	if len(concreteInspection.snapshot.Models) != 2 ||
		concreteInspection.snapshot.Models[0].Name != "Alpha Model" ||
		concreteInspection.snapshot.Models[0].ContextWindow != limitAlpha ||
		concreteInspection.snapshot.Models[1].ID != "model-beta" {
		t.Fatalf("inspection snapshot mutated by resolver output mutation: %+v", concreteInspection.snapshot.Models)
	}

	// Step 3: Plan - zero additional calls to resolver
	planCarrier, err := port.Plan(inspected, app.PlatformDesiredConnected)
	if err != nil {
		t.Fatalf("Plan error = %v", err)
	}
	if resolver.calls != 1 {
		t.Fatalf("Plan resolver calls = %d want still 1 (zero additional calls)", resolver.calls)
	}

	// Step 4: Mutate opaque inspection's snapshot slice AFTER Plan
	concreteInspection.snapshot.Models[0].Name = "MUTATED_INSPECTION_SNAPSHOT"
	concreteInspection.snapshot.Models[0].ContextWindow = ContextLimit{value: 888888, present: true}
	concreteInspection.snapshot.Models = append(concreteInspection.snapshot.Models, ModelDescriptor{ID: "mutated-snap", Name: "Mutated Snap"})

	// Verify plan carrier models are frozen and immune to inspection snapshot mutation
	concretePlan, ok := planCarrier.(plan)
	if !ok {
		t.Fatalf("unexpected plan type %T", planCarrier)
	}
	if len(concretePlan.models) != 2 ||
		concretePlan.models[0].Name != "Alpha Model" ||
		concretePlan.models[0].ContextWindow != limitAlpha ||
		concretePlan.models[1].Name != "Beta Model" {
		t.Fatalf("plan models corrupted by inspection snapshot mutation: %+v", concretePlan.models)
	}

	// Step 5: Mutate resolver state again (wipe to nil)
	resolver.models = nil

	// Step 6: Apply - zero additional calls to resolver
	coordinator := newTestCoordinator(t)
	result, err := port.Apply(context.Background(), planCarrier, coordinator)
	if err != nil {
		t.Fatalf("Apply error = %v", err)
	}
	if resolver.calls != 1 {
		t.Fatalf("Apply resolver calls = %d want still 1 (zero additional calls)", resolver.calls)
	}
	if result.Status != app.PlatformApplyChanged {
		t.Fatalf("Apply status = %v want PlatformApplyChanged", result.Status)
	}

	// Step 7: Verify written config on disk contains ONLY initial models (Alpha and Beta),
	// NOT MUTATED_RESOLVER_OUTPUT, NOT MUTATED_INSPECTION_SNAPSHOT, NOT model-gamma!
	afterBytes, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(afterBytes, []byte(`"id":"model-alpha"`)) ||
		!bytes.Contains(afterBytes, []byte(`"name":"Alpha Model"`)) ||
		!bytes.Contains(afterBytes, []byte(`"id":"model-beta"`)) ||
		!bytes.Contains(afterBytes, []byte(`"name":"Beta Model"`)) {
		t.Fatalf("written config did not contain frozen models: %s", afterBytes)
	}
	for _, forbidden := range [][]byte{
		[]byte("MUTATED_RESOLVER_OUTPUT"),
		[]byte("MUTATED_ID"),
		[]byte("MUTATED_INSPECTION_SNAPSHOT"),
		[]byte("model-gamma"),
		[]byte("mutated-snap"),
	} {
		if bytes.Contains(afterBytes, forbidden) {
			t.Fatalf("written config leaked mutated content %q: %s", forbidden, afterBytes)
		}
	}
}

func TestOwnedCanonicalWithKeyCompatValidation(t *testing.T) {
	testModels := []ModelDescriptor{
		{ID: "google-gemini/gemini-2.5-flash", Name: "Gemini 2.5 Flash"},
	}

	tests := []struct {
		name          string
		configContent string
		wantCanonical bool
	}{
		{
			name:          "exact canonical with compat",
			configContent: `{"models":{"mode":"merge","providers":{"w8ro.com":{"baseUrl":"http://127.0.0.1:8765/v1","apiKey":"` + testGatewayKey + `","api":"openai-completions","auth":"api-key","timeoutSeconds":3900,"models":[{"id":"google-gemini/gemini-2.5-flash","name":"Gemini 2.5 Flash","compat":{"supportsStore":false,"supportsDeveloperRole":false,"supportsStrictMode":false,"supportsTools":true,"toolSchemaProfile":"gemini"},"input":["text"]}]}}}}`,
			wantCanonical: true,
		},
		{
			name:          "legacy 4-field compat missing toolSchemaProfile",
			configContent: `{"models":{"mode":"merge","providers":{"w8ro.com":{"baseUrl":"http://127.0.0.1:8765/v1","apiKey":"` + testGatewayKey + `","api":"openai-completions","auth":"api-key","timeoutSeconds":3900,"models":[{"id":"google-gemini/gemini-2.5-flash","name":"Gemini 2.5 Flash","compat":{"supportsStore":false,"supportsDeveloperRole":false,"supportsStrictMode":false,"supportsTools":true},"input":["text"]}]}}}}`,
			wantCanonical: false,
		},
		{
			name:          "compat with wrong toolSchemaProfile",
			configContent: `{"models":{"mode":"merge","providers":{"w8ro.com":{"baseUrl":"http://127.0.0.1:8765/v1","apiKey":"` + testGatewayKey + `","api":"openai-completions","auth":"api-key","timeoutSeconds":3900,"models":[{"id":"google-gemini/gemini-2.5-flash","name":"Gemini 2.5 Flash","compat":{"supportsStore":false,"supportsDeveloperRole":false,"supportsStrictMode":false,"supportsTools":true,"toolSchemaProfile":"claude"},"input":["text"]}]}}}}`,
			wantCanonical: false,
		},
		{
			name:          "compat with malformed toolSchemaProfile number",
			configContent: `{"models":{"mode":"merge","providers":{"w8ro.com":{"baseUrl":"http://127.0.0.1:8765/v1","apiKey":"` + testGatewayKey + `","api":"openai-completions","auth":"api-key","timeoutSeconds":3900,"models":[{"id":"google-gemini/gemini-2.5-flash","name":"Gemini 2.5 Flash","compat":{"supportsStore":false,"supportsDeveloperRole":false,"supportsStrictMode":false,"supportsTools":true,"toolSchemaProfile":42},"input":["text"]}]}}}}`,
			wantCanonical: false,
		},
		{
			name:          "compat with malformed toolSchemaProfile boolean",
			configContent: `{"models":{"mode":"merge","providers":{"w8ro.com":{"baseUrl":"http://127.0.0.1:8765/v1","apiKey":"` + testGatewayKey + `","api":"openai-completions","auth":"api-key","timeoutSeconds":3900,"models":[{"id":"google-gemini/gemini-2.5-flash","name":"Gemini 2.5 Flash","compat":{"supportsStore":false,"supportsDeveloperRole":false,"supportsStrictMode":false,"supportsTools":true,"toolSchemaProfile":true},"input":["text"]}]}}}}`,
			wantCanonical: false,
		},
		{
			name:          "compat with duplicate toolSchemaProfile",
			configContent: `{"models":{"mode":"merge","providers":{"w8ro.com":{"baseUrl":"http://127.0.0.1:8765/v1","apiKey":"` + testGatewayKey + `","api":"openai-completions","auth":"api-key","timeoutSeconds":3900,"models":[{"id":"google-gemini/gemini-2.5-flash","name":"Gemini 2.5 Flash","compat":{"supportsStore":false,"supportsDeveloperRole":false,"supportsStrictMode":false,"supportsTools":true,"toolSchemaProfile":"gemini","toolSchemaProfile":"gemini"},"input":["text"]}]}}}}`,
			wantCanonical: false,
		},
		{
			name:          "compat with supportsTools false",
			configContent: `{"models":{"mode":"merge","providers":{"w8ro.com":{"baseUrl":"http://127.0.0.1:8765/v1","apiKey":"` + testGatewayKey + `","api":"openai-completions","auth":"api-key","timeoutSeconds":3900,"models":[{"id":"google-gemini/gemini-2.5-flash","name":"Gemini 2.5 Flash","compat":{"supportsStore":false,"supportsDeveloperRole":false,"supportsStrictMode":false,"supportsTools":false},"input":["text"]}]}}}}`,
			wantCanonical: false,
		},
		{
			name:          "missing compat object entirely",
			configContent: `{"models":{"mode":"merge","providers":{"w8ro.com":{"baseUrl":"http://127.0.0.1:8765/v1","apiKey":"` + testGatewayKey + `","api":"openai-completions","auth":"api-key","timeoutSeconds":3900,"models":[{"id":"google-gemini/gemini-2.5-flash","name":"Gemini 2.5 Flash","input":["text"]}]}}}}`,
			wantCanonical: false,
		},
		{
			name:          "compat with supportsStore true",
			configContent: `{"models":{"mode":"merge","providers":{"w8ro.com":{"baseUrl":"http://127.0.0.1:8765/v1","apiKey":"` + testGatewayKey + `","api":"openai-completions","auth":"api-key","timeoutSeconds":3900,"models":[{"id":"google-gemini/gemini-2.5-flash","name":"Gemini 2.5 Flash","compat":{"supportsStore":true,"supportsDeveloperRole":false,"supportsStrictMode":false,"supportsTools":true},"input":["text"]}]}}}}`,
			wantCanonical: false,
		},
		{
			name:          "compat with supportsDeveloperRole true",
			configContent: `{"models":{"mode":"merge","providers":{"w8ro.com":{"baseUrl":"http://127.0.0.1:8765/v1","apiKey":"` + testGatewayKey + `","api":"openai-completions","auth":"api-key","timeoutSeconds":3900,"models":[{"id":"google-gemini/gemini-2.5-flash","name":"Gemini 2.5 Flash","compat":{"supportsStore":false,"supportsDeveloperRole":true,"supportsStrictMode":false,"supportsTools":true},"input":["text"]}]}}}}`,
			wantCanonical: false,
		},
		{
			name:          "compat with supportsStrictMode true",
			configContent: `{"models":{"mode":"merge","providers":{"w8ro.com":{"baseUrl":"http://127.0.0.1:8765/v1","apiKey":"` + testGatewayKey + `","api":"openai-completions","auth":"api-key","timeoutSeconds":3900,"models":[{"id":"google-gemini/gemini-2.5-flash","name":"Gemini 2.5 Flash","compat":{"supportsStore":false,"supportsDeveloperRole":false,"supportsStrictMode":true,"supportsTools":true},"input":["text"]}]}}}}`,
			wantCanonical: false,
		},
		{
			name:          "compat missing supportsTools",
			configContent: `{"models":{"mode":"merge","providers":{"w8ro.com":{"baseUrl":"http://127.0.0.1:8765/v1","apiKey":"` + testGatewayKey + `","api":"openai-completions","auth":"api-key","timeoutSeconds":3900,"models":[{"id":"google-gemini/gemini-2.5-flash","name":"Gemini 2.5 Flash","compat":{"supportsStore":false,"supportsDeveloperRole":false,"supportsStrictMode":false},"input":["text"]}]}}}}`,
			wantCanonical: false,
		},
		{
			name:          "compat with extra member",
			configContent: `{"models":{"mode":"merge","providers":{"w8ro.com":{"baseUrl":"http://127.0.0.1:8765/v1","apiKey":"` + testGatewayKey + `","api":"openai-completions","auth":"api-key","timeoutSeconds":3900,"models":[{"id":"google-gemini/gemini-2.5-flash","name":"Gemini 2.5 Flash","compat":{"supportsStore":false,"supportsDeveloperRole":false,"supportsStrictMode":false,"supportsTools":true,"extra":false},"input":["text"]}]}}}}`,
			wantCanonical: false,
		},
		{
			name:          "model with extra member",
			configContent: `{"models":{"mode":"merge","providers":{"w8ro.com":{"baseUrl":"http://127.0.0.1:8765/v1","apiKey":"` + testGatewayKey + `","api":"openai-completions","auth":"api-key","timeoutSeconds":3900,"models":[{"id":"google-gemini/gemini-2.5-flash","name":"Gemini 2.5 Flash","extra":"value","compat":{"supportsStore":false,"supportsDeveloperRole":false,"supportsStrictMode":false,"supportsTools":true},"input":["text"]}]}}}}`,
			wantCanonical: false,
		},
		{
			name:          "compat field null",
			configContent: `{"models":{"mode":"merge","providers":{"w8ro.com":{"baseUrl":"http://127.0.0.1:8765/v1","apiKey":"` + testGatewayKey + `","api":"openai-completions","auth":"api-key","timeoutSeconds":3900,"models":[{"id":"google-gemini/gemini-2.5-flash","name":"Gemini 2.5 Flash","compat":null,"input":["text"]}]}}}}`,
			wantCanonical: false,
		},
		{
			name:          "compat supportsStore null",
			configContent: `{"models":{"mode":"merge","providers":{"w8ro.com":{"baseUrl":"http://127.0.0.1:8765/v1","apiKey":"` + testGatewayKey + `","api":"openai-completions","auth":"api-key","timeoutSeconds":3900,"models":[{"id":"google-gemini/gemini-2.5-flash","name":"Gemini 2.5 Flash","compat":{"supportsStore":null,"supportsDeveloperRole":false,"supportsStrictMode":false,"supportsTools":true},"input":["text"]}]}}}}`,
			wantCanonical: false,
		},
		{
			name:          "compat supportsTools null",
			configContent: `{"models":{"mode":"merge","providers":{"w8ro.com":{"baseUrl":"http://127.0.0.1:8765/v1","apiKey":"` + testGatewayKey + `","api":"openai-completions","auth":"api-key","timeoutSeconds":3900,"models":[{"id":"google-gemini/gemini-2.5-flash","name":"Gemini 2.5 Flash","compat":{"supportsStore":false,"supportsDeveloperRole":false,"supportsStrictMode":false,"supportsTools":null},"input":["text"]}]}}}}`,
			wantCanonical: false,
		},
		{
			name:          "compat supportsStore string false",
			configContent: `{"models":{"mode":"merge","providers":{"w8ro.com":{"baseUrl":"http://127.0.0.1:8765/v1","apiKey":"` + testGatewayKey + `","api":"openai-completions","auth":"api-key","timeoutSeconds":3900,"models":[{"id":"google-gemini/gemini-2.5-flash","name":"Gemini 2.5 Flash","compat":{"supportsStore":"false","supportsDeveloperRole":false,"supportsStrictMode":false,"supportsTools":true},"input":["text"]}]}}}}`,
			wantCanonical: false,
		},
		{
			name:          "compat supportsTools string true",
			configContent: `{"models":{"mode":"merge","providers":{"w8ro.com":{"baseUrl":"http://127.0.0.1:8765/v1","apiKey":"` + testGatewayKey + `","api":"openai-completions","auth":"api-key","timeoutSeconds":3900,"models":[{"id":"google-gemini/gemini-2.5-flash","name":"Gemini 2.5 Flash","compat":{"supportsStore":false,"supportsDeveloperRole":false,"supportsStrictMode":false,"supportsTools":"true"},"input":["text"]}]}}}}`,
			wantCanonical: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			raw := []byte(tc.configContent)
			root, err := parseJSON5(raw)
			if err != nil {
				t.Fatalf("parseJSON5 error = %v", err)
			}
			got := ownedCanonicalWithKey(raw, root, []byte(testGatewayKey), testModels, "http://127.0.0.1:8765/v1")
			if got != tc.wantCanonical {
				t.Fatalf("ownedCanonicalWithKey() = %v, want %v", got, tc.wantCanonical)
			}
		})
	}
}

func TestOpenClawApplyRepairsPlaceholderProfile(t *testing.T) {
	tempDir := t.TempDir()
	if err := os.Chmod(tempDir, 0o700); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(tempDir, "openclaw.json")

	// Config with placeholder profile
	initialContent := `// OpenClaw config with comments and placeholder profile
{
  "models": {
    "mode": "merge",
    "providers": {
      // w8ro.com provider
      "w8ro.com": {
        "baseUrl": "http://127.0.0.1:8765/v1",
        "apiKey": "` + testGatewayKey + `",
        "api": "openai-completions",
        "models": [
          {
            "id": "google-gemini/gemini-2.5-flash",
            "name": "Gemini 2.5 Flash",
            "compat": {
              "supportsStore": false,
              "supportsDeveloperRole": false,
              "supportsStrictMode": false,
              "supportsTools": false
            }
          }
        ]
      }
    }
  }
}
`
	if err := os.WriteFile(configPath, []byte(initialContent), 0o600); err != nil {
		t.Fatal(err)
	}

	testModels := []ModelDescriptor{
		{ID: "google-gemini/gemini-2.5-flash", Name: "Gemini 2.5 Flash"},
	}
	resolver := staticTestResolver{
		snapshot: ModelSnapshot{
			Available: true,
			Models:    testModels,
		},
	}
	port := mustTestPortWithResolver(t, configPath, acceptingValidator{}, resolver)

	ctx := context.Background()
	insp, err := port.Inspect(ctx)
	if err != nil {
		t.Fatalf("Inspect failed: %v", err)
	}
	planned, err := port.Plan(insp, app.PlatformDesiredConnected)
	if err != nil {
		t.Fatalf("Plan failed: %v", err)
	}

	coord := newTestCoordinator(t)
	res, err := port.Apply(ctx, planned, coord)
	if err != nil {
		t.Fatalf("Apply failed: %v", err)
	}
	if res.Status != app.PlatformApplyChanged {
		t.Fatalf("first Apply status = %v, want PlatformApplyChanged", res.Status)
	}

	// Verify repaired content has supportsTools:true and preserved comments
	afterBytes, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(afterBytes, []byte(`"supportsTools":true`)) && !bytes.Contains(afterBytes, []byte(`"supportsTools": true`)) {
		t.Fatalf("repaired config missing supportsTools:true: %s", afterBytes)
	}
	if bytes.Contains(afterBytes, []byte(`"supportsTools":false`)) || bytes.Contains(afterBytes, []byte(`"supportsTools": false`)) {
		t.Fatalf("repaired config still has supportsTools:false: %s", afterBytes)
	}
	if !bytes.Contains(afterBytes, []byte("// OpenClaw config with comments and placeholder profile")) {
		t.Fatalf("repaired config lost comments: %s", afterBytes)
	}

	// Second Apply must be no-op (PlatformApplyNoOp)
	insp2, err := port.Inspect(ctx)
	if err != nil {
		t.Fatalf("Inspect2 failed: %v", err)
	}
	planned2, err := port.Plan(insp2, app.PlatformDesiredConnected)
	if err != nil {
		t.Fatalf("Plan2 failed: %v", err)
	}
	res2, err := port.Apply(ctx, planned2, coord)
	if err != nil {
		t.Fatalf("Apply2 failed: %v", err)
	}
	if res2.Status != app.PlatformApplyNoOp {
		t.Fatalf("second Apply status = %v, want PlatformApplyNoOp (no-op)", res2.Status)
	}
}

// openclawStrictSanitizer reproduces the exact normalization logic of
// OpenClaw 2026.7.1-2 tool-call-id-CtDzcfGi.js (sanitizeToolCallId with mode="strict"):
//
//	const alphanumericOnly = id.replace(/[^a-zA-Z0-9]/g, "");
//	return alphanumericOnly.length > 0 ? alphanumericOnly : "sanitizedtoolid";
func openclawStrictSanitizer(id string) string {
	var b strings.Builder
	for _, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "sanitizedtoolid"
	}
	return b.String()
}

func TestOpenClawReplaySanitizerFixedPointHermetic(t *testing.T) {
	const (
		newFormat        = "call0123456789abcdef0123456789abcdef"
		historicalFormat = "call_0123456789abcdef0123456789abcdef"
	)

	// Invariant 1: The new sanitizer-stable public ID format is an exact fixed point.
	// OpenClaw strict sanitization leaves it completely untouched.
	newSanitized := openclawStrictSanitizer(newFormat)
	if newSanitized != newFormat {
		t.Fatalf("openclawStrictSanitizer mutated new format: got %q, want %q", newSanitized, newFormat)
	}
	if len(newSanitized) != 36 {
		t.Fatalf("newSanitized length = %d, want 36", len(newSanitized))
	}

	// Invariant 2: The historical format is mutated by OpenClaw strict sanitization
	// because the underscore '_' is stripped.
	historicalSanitized := openclawStrictSanitizer(historicalFormat)
	if historicalSanitized == historicalFormat {
		t.Fatalf("historical format was unexpectedly preserved by OpenClaw sanitizer: %q", historicalFormat)
	}
	if historicalSanitized != newFormat {
		t.Fatalf("historicalSanitized = %q, want %q", historicalSanitized, newFormat)
	}
	if len(historicalSanitized) != 36 {
		t.Fatalf("historicalSanitized length = %d, want 36", len(historicalSanitized))
	}
}

func TestContextLimitValidationSemantics(t *testing.T) {
	// Absent limit
	absent := AbsentContextLimit()
	if val, present := absent.Value(); present || val != 0 {
		t.Fatalf("absent limit Value() = (%d, %v), want (0, false)", val, present)
	}
	if err := absent.Validate(); err != nil {
		t.Fatalf("absent limit Validate() = %v, want nil", err)
	}

	// Valid present limits
	for _, validVal := range []uint64{1, 128000, 1000000, MaxSafeContextTokens} {
		limit, err := NewContextLimit(validVal)
		if err != nil {
			t.Fatalf("NewContextLimit(%d) error = %v", validVal, err)
		}
		if val, present := limit.Value(); !present || val != validVal {
			t.Fatalf("limit.Value() = (%d, %v), want (%d, true)", val, present, validVal)
		}
		if err := limit.Validate(); err != nil {
			t.Fatalf("limit.Validate() for %d = %v, want nil", validVal, err)
		}
	}

	// Present zero
	if _, err := NewContextLimit(0); !errors.Is(err, ErrContextLimitInvalid) {
		t.Fatalf("NewContextLimit(0) = %v, want ErrContextLimitInvalid", err)
	}
	presentZero := ContextLimit{value: 0, present: true}
	if err := presentZero.Validate(); !errors.Is(err, ErrContextLimitInvalid) {
		t.Fatalf("presentZero.Validate() = %v, want ErrContextLimitInvalid", err)
	}

	// Overflow (> MaxSafeContextTokens)
	overflowVal := MaxSafeContextTokens + 1
	if _, err := NewContextLimit(overflowVal); !errors.Is(err, ErrContextLimitOverflow) {
		t.Fatalf("NewContextLimit(overflow) = %v, want ErrContextLimitOverflow", err)
	}
	overflowLimit := ContextLimit{value: overflowVal, present: true}
	if err := overflowLimit.Validate(); !errors.Is(err, ErrContextLimitOverflow) {
		t.Fatalf("overflowLimit.Validate() = %v, want ErrContextLimitOverflow", err)
	}

	// Inconsistent presence/value
	inconsistent := ContextLimit{value: 128000, present: false}
	if err := inconsistent.Validate(); !errors.Is(err, ErrContextLimitInvalid) {
		t.Fatalf("inconsistent.Validate() = %v, want ErrContextLimitInvalid", err)
	}
}

func TestContextLimitLifecycleReconciliation(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	if err := os.Mkdir(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(stateDir, "openclaw.json")

	coord := newTestCoordinator(t)
	validator := acceptingValidator{}

	limitSmall, err := NewContextLimit(128000)
	if err != nil {
		t.Fatal(err)
	}
	limitLarge, err := NewContextLimit(1000000)
	if err != nil {
		t.Fatal(err)
	}
	limitMaxSafe, err := NewContextLimit(MaxSafeContextTokens)
	if err != nil {
		t.Fatal(err)
	}

	// -------------------------------------------------------------
	// 1. Positive case: 4 models with distinct limits and absent limit
	// -------------------------------------------------------------
	multiModels := []ModelDescriptor{
		{ID: "model-small", Name: "Model Small", ContextWindow: limitSmall},
		{ID: "model-large", Name: "Model Large", ContextWindow: limitLarge},
		{ID: "model-absent", Name: "Model Absent", ContextWindow: AbsentContextLimit()},
		{ID: "model-maxsafe", Name: "Model MaxSafe", ContextWindow: limitMaxSafe},
	}
	resolver := &countingMutableResolver{models: append([]ModelDescriptor(nil), multiModels...)}
	port := mustTestPortWithResolver(t, configPath, validator, resolver)

	ctx := context.Background()
	inspected1, err := port.Inspect(ctx)
	if err != nil {
		t.Fatalf("Inspect1 error = %v", err)
	}
	if inspected1.View().Presence != app.PlatformPresenceAbsent {
		t.Fatalf("initial presence = %v, want absent", inspected1.View().Presence)
	}
	plan1, err := port.Plan(inspected1, app.PlatformDesiredConnected)
	if err != nil {
		t.Fatalf("Plan1 error = %v", err)
	}
	applyRes1, err := port.Apply(ctx, plan1, coord)
	if err != nil {
		t.Fatalf("Apply1 error = %v", err)
	}
	if applyRes1.Status != app.PlatformApplyChanged {
		t.Fatalf("Apply1 status = %v, want PlatformApplyChanged", applyRes1.Status)
	}

	// Verify written config content
	writtenCfg, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("read config error = %v", err)
	}
	if !strings.Contains(string(writtenCfg), `"contextWindow":128000`) {
		t.Fatalf("missing contextWindow:128000 in config:\n%s", string(writtenCfg))
	}
	if !strings.Contains(string(writtenCfg), `"contextWindow":1000000`) {
		t.Fatalf("missing contextWindow:1000000 in config:\n%s", string(writtenCfg))
	}
	if !strings.Contains(string(writtenCfg), `"contextWindow":9007199254740991`) {
		t.Fatalf("missing contextWindow:9007199254740991 in config:\n%s", string(writtenCfg))
	}
	// Verify model-absent does NOT have contextWindow
	parsedNode, err := parseJSON5(writtenCfg)
	if err != nil {
		t.Fatalf("parse written config error = %v", err)
	}
	if !ownedCanonicalWithKey(writtenCfg, parsedNode, []byte(testGatewayKey), multiModels, config.GatewayBaseURL()) {
		t.Fatalf("written config is not owned canonical")
	}

	// Idempotency: subsequent Inspect/Plan/Apply produces PlatformApplyNoOp
	inspected1b, err := port.Inspect(ctx)
	if err != nil {
		t.Fatalf("Inspect1b error = %v", err)
	}
	if inspected1b.View().EndpointVisibility != app.PlatformEndpointVisible {
		t.Fatalf("EndpointVisibility = %v, want Visible", inspected1b.View().EndpointVisibility)
	}
	plan1b, err := port.Plan(inspected1b, app.PlatformDesiredConnected)
	if err != nil {
		t.Fatalf("Plan1b error = %v", err)
	}
	applyRes1b, err := port.Apply(ctx, plan1b, coord)
	if err != nil {
		t.Fatalf("Apply1b error = %v", err)
	}
	if applyRes1b.Status != app.PlatformApplyNoOp {
		t.Fatalf("Apply1b status = %v, want PlatformApplyNoOp (idempotency)", applyRes1b.Status)
	}

	// -------------------------------------------------------------
	// 2. Reconcile trigger: Change limit of model-large from 1M to 500k
	// -------------------------------------------------------------
	limit500k, err := NewContextLimit(500000)
	if err != nil {
		t.Fatal(err)
	}
	resolver.models[1].ContextWindow = limit500k

	inspected2, err := port.Inspect(ctx)
	if err != nil {
		t.Fatalf("Inspect2 error = %v", err)
	}
	if inspected2.View().EndpointVisibility != app.PlatformEndpointMisconfigured {
		t.Fatalf("EndpointVisibility after limit change = %v, want Misconfigured", inspected2.View().EndpointVisibility)
	}
	plan2, err := port.Plan(inspected2, app.PlatformDesiredConnected)
	if err != nil {
		t.Fatalf("Plan2 error = %v", err)
	}
	applyRes2, err := port.Apply(ctx, plan2, coord)
	if err != nil {
		t.Fatalf("Apply2 error = %v", err)
	}
	if applyRes2.Status != app.PlatformApplyChanged {
		t.Fatalf("Apply2 status = %v, want PlatformApplyChanged", applyRes2.Status)
	}

	// Verify updated value in config
	writtenCfg2, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("read config error = %v", err)
	}
	if !strings.Contains(string(writtenCfg2), `"contextWindow":500000`) {
		t.Fatalf("missing contextWindow:500000 in config:\n%s", string(writtenCfg2))
	}
	if strings.Contains(string(writtenCfg2), `"contextWindow":1000000`) {
		t.Fatalf("old contextWindow:1000000 still present in config:\n%s", string(writtenCfg2))
	}

	// Idempotency check on updated config
	inspected2b, err := port.Inspect(ctx)
	if err != nil {
		t.Fatalf("Inspect2b error = %v", err)
	}
	if inspected2b.View().EndpointVisibility != app.PlatformEndpointVisible {
		t.Fatalf("EndpointVisibility after reconcile = %v, want Visible", inspected2b.View().EndpointVisibility)
	}
	plan2b, err := port.Plan(inspected2b, app.PlatformDesiredConnected)
	if err != nil {
		t.Fatalf("Plan2b error = %v", err)
	}
	applyRes2b, err := port.Apply(ctx, plan2b, coord)
	if err != nil {
		t.Fatalf("Apply2b error = %v", err)
	}
	if applyRes2b.Status != app.PlatformApplyNoOp {
		t.Fatalf("Apply2b status = %v, want PlatformApplyNoOp", applyRes2b.Status)
	}

	// -------------------------------------------------------------
	// 3. Reconcile trigger: Remove limit (make model-large absent)
	// -------------------------------------------------------------
	resolver.models[1].ContextWindow = AbsentContextLimit()

	inspected3, err := port.Inspect(ctx)
	if err != nil {
		t.Fatalf("Inspect3 error = %v", err)
	}
	if inspected3.View().EndpointVisibility != app.PlatformEndpointMisconfigured {
		t.Fatalf("EndpointVisibility after limit removal = %v, want Misconfigured", inspected3.View().EndpointVisibility)
	}
	plan3, err := port.Plan(inspected3, app.PlatformDesiredConnected)
	if err != nil {
		t.Fatalf("Plan3 error = %v", err)
	}
	applyRes3, err := port.Apply(ctx, plan3, coord)
	if err != nil {
		t.Fatalf("Apply3 error = %v", err)
	}
	if applyRes3.Status != app.PlatformApplyChanged {
		t.Fatalf("Apply3 status = %v, want PlatformApplyChanged", applyRes3.Status)
	}

	writtenCfg3, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("read config error = %v", err)
	}
	if strings.Contains(string(writtenCfg3), `"contextWindow":500000`) {
		t.Fatalf("removed contextWindow still present in config:\n%s", string(writtenCfg3))
	}

	// -------------------------------------------------------------
	// 4. Reconcile trigger: Add limit to legacy model without contextWindow
	// -------------------------------------------------------------
	// model-absent now receives a context limit: 256000
	limit256k, err := NewContextLimit(256000)
	if err != nil {
		t.Fatal(err)
	}
	resolver.models[2].ContextWindow = limit256k

	inspected4, err := port.Inspect(ctx)
	if err != nil {
		t.Fatalf("Inspect4 error = %v", err)
	}
	if inspected4.View().EndpointVisibility != app.PlatformEndpointMisconfigured {
		t.Fatalf("EndpointVisibility after adding limit = %v, want Misconfigured", inspected4.View().EndpointVisibility)
	}
	plan4, err := port.Plan(inspected4, app.PlatformDesiredConnected)
	if err != nil {
		t.Fatalf("Plan4 error = %v", err)
	}
	applyRes4, err := port.Apply(ctx, plan4, coord)
	if err != nil {
		t.Fatalf("Apply4 error = %v", err)
	}
	if applyRes4.Status != app.PlatformApplyChanged {
		t.Fatalf("Apply4 status = %v, want PlatformApplyChanged", applyRes4.Status)
	}

	writtenCfg4, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("read config error = %v", err)
	}
	if !strings.Contains(string(writtenCfg4), `"contextWindow":256000`) {
		t.Fatalf("missing contextWindow:256000 in config:\n%s", string(writtenCfg4))
	}

	// -------------------------------------------------------------
	// 5. Fail closed on overflow / invalid limit without mutating config
	// -------------------------------------------------------------
	beforeOverflow, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	resolver.models[0].ContextWindow = ContextLimit{value: MaxSafeContextTokens + 1, present: true}

	_, err = port.Inspect(ctx)
	if err == nil || !strings.Contains(err.Error(), "openclaw_inspect_invalid") {
		t.Fatalf("Inspect with overflow context window error = %v, want openclaw_inspect_invalid", err)
	}
	afterOverflow, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(beforeOverflow, afterOverflow) {
		t.Fatal("config was mutated when Inspect encountered overflow context window")
	}

	// Present-zero fail closed
	resolver.models[0].ContextWindow = ContextLimit{value: 0, present: true}
	_, err = port.Inspect(ctx)
	if err == nil || !strings.Contains(err.Error(), "openclaw_inspect_invalid") {
		t.Fatalf("Inspect with zero context window error = %v, want openclaw_inspect_invalid", err)
	}
	afterZero, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(beforeOverflow, afterZero) {
		t.Fatal("config was mutated when Inspect encountered zero context window")
	}

	// Restore valid limit for subsequent steps
	resolver.models[0].ContextWindow = limitSmall

	// -------------------------------------------------------------
	// 6. Stale conflict handling
	// -------------------------------------------------------------
	inspectedValid, err := port.Inspect(ctx)
	if err != nil {
		t.Fatalf("Inspect valid error = %v", err)
	}
	planValid, err := port.Plan(inspectedValid, app.PlatformDesiredConnected)
	if err != nil {
		t.Fatalf("Plan valid error = %v", err)
	}

	// Mutate config on disk externally
	if err := os.WriteFile(configPath, append(beforeOverflow, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}

	// Apply with stale precondition fails
	_, err = port.Apply(ctx, planValid, coord)
	if err == nil || !strings.Contains(err.Error(), "openclaw_apply_stale") {
		t.Fatalf("Apply on stale config error = %v, want openclaw_apply_stale", err)
	}
}

type testOrdinaryErrorResolver struct {
	err error
}

func (r testOrdinaryErrorResolver) ResolveOpenClawSnapshot(ctx context.Context) (ModelSnapshot, error) {
	return ModelSnapshot{}, r.err
}

func TestInspectResolverErrorDistinction(t *testing.T) {
	root := t.TempDir()
	configPath := filepath.Join(root, "openclaw.json")
	validConfigRaw := `{"models":{"mode":"merge","providers":{"w8ro.com":{"baseUrl":"http://127.0.0.1:8765/v1","apiKey":"` + testGatewayKey + `","api":"openai-completions","auth":"api-key","timeoutSeconds":3900,"models":[{"id":"openai/gpt-4o","name":"GPT-4o","compat":{"supportsStore":false,"supportsDeveloperRole":false,"supportsStrictMode":false,"supportsTools":true,"toolSchemaProfile":"gemini"},"input":["text"]}]}}}}`
	if err := os.WriteFile(configPath, []byte(validConfigRaw), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Run("resolver ErrContextLimitInvalid fails closed with openclaw_inspect_invalid", func(t *testing.T) {
		port := mustTestPortWithResolver(t, configPath, acceptingValidator{}, testOrdinaryErrorResolver{err: ErrContextLimitInvalid})
		_, err := port.Inspect(context.Background())
		if err == nil {
			t.Fatal("expected Inspect error, got nil")
		}
		if !strings.Contains(err.Error(), "openclaw_inspect_invalid") {
			t.Fatalf("expected openclaw_inspect_invalid, got: %v", err)
		}
		if !errors.Is(err, ErrContextLimitInvalid) {
			t.Fatalf("expected wrapped ErrContextLimitInvalid, got: %v", err)
		}
	})

	t.Run("resolver ErrContextLimitOverflow fails closed with openclaw_inspect_invalid", func(t *testing.T) {
		port := mustTestPortWithResolver(t, configPath, acceptingValidator{}, testOrdinaryErrorResolver{err: ErrContextLimitOverflow})
		_, err := port.Inspect(context.Background())
		if err == nil {
			t.Fatal("expected Inspect error, got nil")
		}
		if !strings.Contains(err.Error(), "openclaw_inspect_invalid") {
			t.Fatalf("expected openclaw_inspect_invalid, got: %v", err)
		}
		if !errors.Is(err, ErrContextLimitOverflow) {
			t.Fatalf("expected wrapped ErrContextLimitOverflow, got: %v", err)
		}
	})

	t.Run("ordinary resolver error leaves snapshot unavailable without failing Inspect", func(t *testing.T) {
		ordinaryErr := errors.New("upstream service temporarily unavailable")
		port := mustTestPortWithResolver(t, configPath, acceptingValidator{}, testOrdinaryErrorResolver{err: ordinaryErr})
		inspected, err := port.Inspect(context.Background())
		if err != nil {
			t.Fatalf("ordinary resolver error should not fail Inspect, got: %v", err)
		}
		view := inspected.View()
		if view.Presence != app.PlatformPresencePresent {
			t.Fatalf("Presence = %v, want Present", view.Presence)
		}
		if view.EndpointVisibility != app.PlatformEndpointVisible {
			t.Fatalf("EndpointVisibility = %v, want Visible", view.EndpointVisibility)
		}

		// Negative control: Attempting to Plan desired connected MUST fail closed because resolver is unavailable
		_, planErr := port.Plan(inspected, app.PlatformDesiredConnected)
		if planErr == nil || !strings.Contains(planErr.Error(), "openclaw_plan_invalid") {
			t.Fatalf("expected openclaw_plan_invalid from Plan when resolver unavailable, got: %v", planErr)
		}
	})
}

func TestToolSchemaProfileLifecycleReconciliation(t *testing.T) {
	cases := []struct {
		name        string
		compatJSON  string
		description string
	}{
		{
			name:        "legacy_4_field_compat",
			compatJSON:  `"compat":{"supportsStore":false,"supportsDeveloperRole":false,"supportsStrictMode":false,"supportsTools":true}`,
			description: "legacy 4-field compat without toolSchemaProfile",
		},
		{
			name:        "wrong_toolSchemaProfile_value",
			compatJSON:  `"compat":{"supportsStore":false,"supportsDeveloperRole":false,"supportsStrictMode":false,"supportsTools":true,"toolSchemaProfile":"openai"}`,
			description: "wrong toolSchemaProfile value",
		},
		{
			name:        "malformed_toolSchemaProfile_type",
			compatJSON:  `"compat":{"supportsStore":false,"supportsDeveloperRole":false,"supportsStrictMode":false,"supportsTools":true,"toolSchemaProfile":123}`,
			description: "malformed toolSchemaProfile non-string type",
		},
		{
			name:        "duplicate_toolSchemaProfile_field",
			compatJSON:  `"compat":{"supportsStore":false,"supportsDeveloperRole":false,"supportsStrictMode":false,"supportsTools":true,"toolSchemaProfile":"gemini","toolSchemaProfile":"gemini"}`,
			description: "duplicate toolSchemaProfile field",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			stateDir := filepath.Join(root, "state")
			if err := os.Mkdir(stateDir, 0o700); err != nil {
				t.Fatal(err)
			}
			configPath := filepath.Join(stateDir, "openclaw.json")

			ctx := context.Background()
			coord := newTestCoordinator(t)
			validator := acceptingValidator{}

			limit, err := NewContextLimit(256000)
			if err != nil {
				t.Fatal(err)
			}
			models := []ModelDescriptor{
				{ID: "openai/gpt-4o", Name: "GPT-4o", ContextWindow: limit},
			}
			resolver := &countingMutableResolver{models: models}
			port := mustTestPortWithResolver(t, configPath, validator, resolver)

			initialConfig := `{"unrelatedKey":"preserveMe","models":{"mode":"merge","providers":{"other":{"baseUrl":"https://other.ai"},"w8ro.com":{"baseUrl":"http://127.0.0.1:8765/v1","apiKey":"` + testGatewayKey + `","api":"openai-completions","models":[{"id":"openai/gpt-4o","name":"GPT-4o","contextWindow":256000,` + tc.compatJSON + `}]}}}}`
			if err := os.WriteFile(configPath, []byte(initialConfig), 0o600); err != nil {
				t.Fatal(err)
			}

			// Step 1: Inspect should detect Misconfigured due to non-canonical compat
			inspected, err := port.Inspect(ctx)
			if err != nil {
				t.Fatalf("Inspect error = %v", err)
			}
			if inspected.View().EndpointVisibility != app.PlatformEndpointMisconfigured {
				t.Fatalf("EndpointVisibility = %v, want Misconfigured (%s)", inspected.View().EndpointVisibility, tc.description)
			}

			// Step 2: Plan desired connected
			plan, err := port.Plan(inspected, app.PlatformDesiredConnected)
			if err != nil {
				t.Fatalf("Plan error = %v", err)
			}

			// Step 3: Apply heals the misconfigured profile -> PlatformApplyChanged
			res1, err := port.Apply(ctx, plan, coord)
			if err != nil {
				t.Fatalf("Apply error = %v", err)
			}
			if res1.Status != app.PlatformApplyChanged {
				t.Fatalf("first Apply status = %v, want PlatformApplyChanged", res1.Status)
			}

			// Step 4: Verify written config is canonical and preserves unrelated fields & contextWindow
			written, err := os.ReadFile(configPath)
			if err != nil {
				t.Fatal(err)
			}
			parsed, err := parseJSON5(written)
			if err != nil {
				t.Fatalf("parse written config error = %v", err)
			}
			if !ownedCanonicalWithKey(written, parsed, []byte(testGatewayKey), models, config.GatewayBaseURL()) {
				t.Fatalf("written config is not owned canonical:\n%s", string(written))
			}
			if !strings.Contains(string(written), `"unrelatedKey":"preserveMe"`) {
				t.Fatalf("unrelated key was not preserved:\n%s", string(written))
			}
			if !strings.Contains(string(written), `"other"`) {
				t.Fatalf("other provider was not preserved:\n%s", string(written))
			}
			if !strings.Contains(string(written), `"contextWindow":256000`) {
				t.Fatalf("contextWindow was not preserved:\n%s", string(written))
			}
			if !strings.Contains(string(written), `"toolSchemaProfile":"gemini"`) {
				t.Fatalf("toolSchemaProfile:gemini missing from written config:\n%s", string(written))
			}

			// Step 5: Second Inspect should report PlatformEndpointVisible
			inspected2, err := port.Inspect(ctx)
			if err != nil {
				t.Fatalf("Inspect2 error = %v", err)
			}
			if inspected2.View().EndpointVisibility != app.PlatformEndpointVisible {
				t.Fatalf("EndpointVisibility after heal = %v, want Visible", inspected2.View().EndpointVisibility)
			}

			// Step 6: Second Plan & Apply should be PlatformApplyNoOp
			plan2, err := port.Plan(inspected2, app.PlatformDesiredConnected)
			if err != nil {
				t.Fatalf("Plan2 error = %v", err)
			}
			res2, err := port.Apply(ctx, plan2, coord)
			if err != nil {
				t.Fatalf("second Apply error = %v", err)
			}
			if res2.Status != app.PlatformApplyNoOp {
				t.Fatalf("second Apply status = %v, want PlatformApplyNoOp", res2.Status)
			}
		})
	}
}

func TestJSON5DoubleQuotedEscapesAndMultilineRejection(t *testing.T) {
	t.Run("accepts escaped solidus and UTF-16 surrogate pair", func(t *testing.T) {
		raw := []byte(`{"url":"http:\/\/127.0.0.1:8765\/v1","emoji":"a\uD83D\uDE00b"}`)
		root, err := parseJSON5(raw)
		if err != nil {
			t.Fatalf("parseJSON5 error = %v", err)
		}
		gotURL, ok := objectString(raw, root, "url")
		if !ok || string(gotURL) != "http://127.0.0.1:8765/v1" {
			t.Fatalf("decoded url = %q, ok = %v", gotURL, ok)
		}
		gotEmoji, ok := objectString(raw, root, "emoji")
		if !ok || string(gotEmoji) != "a\U0001F600b" {
			t.Fatalf("decoded emoji = %q, ok = %v", gotEmoji, ok)
		}
	})

	for _, tc := range []struct {
		name string
		raw  string
	}{
		{"double_quoted_escaped_lf", "{\"a\":\"line1\\\nline2\"}"},
		{"double_quoted_escaped_cr", "{\"a\":\"line1\\\rline2\"}"},
		{"single_quoted_escaped_lf", "{'a':'line1\\\nline2'}"},
		{"single_quoted_escaped_cr", "{'a':'line1\\\rline2'}"},
	} {
		t.Run("rejects_"+tc.name, func(t *testing.T) {
			if _, err := parseJSON5([]byte(tc.raw)); err == nil {
				t.Fatalf("parseJSON5(%s) succeeded, want error", tc.name)
			}
		})
	}

	for _, tc := range []struct {
		name string
		raw  string
	}{
		{"go_bell", `"\a"`},
		{"go_vtab", `"\v"`},
		{"go_hex", `"\x41"`},
		{"go_wide_unicode", `"\U0001F600"`},
		{"go_octal", `"\000"`},
		{"lone_high_surrogate", `"\uD83D"`},
		{"lone_low_surrogate", `"\uDE00"`},
		{"broken_surrogate_pair", `"\uD83D\u0041"`},
		{"invalid_unicode_hex", `"\u123Z"`},
		{"raw_control_byte", "\"a\x01b\""},
	} {
		t.Run("rejects_foreign_value_"+tc.name, func(t *testing.T) {
			if _, err := decodeJSON5String([]byte(tc.raw)); err == nil {
				t.Fatalf("decodeJSON5String(%s) succeeded, want error", tc.name)
			}
			doc := []byte(`{"other":` + tc.raw + `}`)
			if _, err := parseJSON5(doc); err == nil {
				t.Fatalf("parseJSON5(%s) succeeded, want error", tc.name)
			}
			root := t.TempDir()
			stateDir := filepath.Join(root, "state")
			if err := os.Mkdir(stateDir, 0o700); err != nil {
				t.Fatal(err)
			}
			configPath := filepath.Join(stateDir, configFileName)
			if err := os.WriteFile(configPath, doc, 0o600); err != nil {
				t.Fatal(err)
			}
			port := mustTestPort(t, configPath, acceptingValidator{})
			_, err := port.Inspect(context.Background())
			var typed *app.PlatformError
			if !errors.As(err, &typed) || typed.Code() != "openclaw_inspect_invalid" {
				t.Fatalf("Inspect(%s) error = %v, want openclaw_inspect_invalid", tc.name, err)
			}
		})
	}
}

func TestInspectReportsTooLargeForSizeDepthNodeTokenLimits(t *testing.T) {
	t.Run("parseJSON5 preserves errConfigTooLarge across bounds", func(t *testing.T) {
		overDepth := bytes.Repeat([]byte("["), maxNestingDepth+2)
		overDepth = append(overDepth, '0')
		overDepth = append(overDepth, bytes.Repeat([]byte("]"), maxNestingDepth+2)...)
		overDepth = append([]byte(`{"v":`), overDepth...)
		overDepth = append(overDepth, '}')

		var overNodes bytes.Buffer
		overNodes.WriteString(`{"v":[`)
		for range maxNodeCount {
			overNodes.WriteString("0,\n")
		}
		overNodes.WriteString("]}")

		overBare := append([]byte(`{"v":`), bytes.Repeat([]byte{'1'}, maxTokenBytes+1)...)
		overBare = append(overBare, '}')

		overQuotedKey := append([]byte(`{"`), bytes.Repeat([]byte{'k'}, maxKeyBytes+1)...)
		overQuotedKey = append(overQuotedKey, []byte(`":1}`)...)

		for _, tc := range []struct {
			name string
			raw  []byte
		}{
			{"file_bytes", bytes.Repeat([]byte{' '}, maxConfigBytes+1)},
			{"nesting_depth", overDepth},
			{"node_count", overNodes.Bytes()},
			{"bare_scalar_bytes", overBare},
			{"quoted_key_bytes", overQuotedKey},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if _, err := parseJSON5(tc.raw); !errors.Is(err, errConfigTooLarge) {
					t.Fatalf("parseJSON5(%s) error = %v, want errConfigTooLarge", tc.name, err)
				}
			})
		}
	})

	t.Run("Inspect maps oversized read and parse bounds to openclaw_inspect_too_large", func(t *testing.T) {
		overDepth := bytes.Repeat([]byte("["), maxNestingDepth+2)
		overDepth = append(overDepth, '0')
		overDepth = append(overDepth, bytes.Repeat([]byte("]"), maxNestingDepth+2)...)
		overDepth = append([]byte(`{"v":`), overDepth...)
		overDepth = append(overDepth, '}')

		for _, tc := range []struct {
			name string
			raw  []byte
		}{
			{"file_exceeds_8MiB", bytes.Repeat([]byte{' '}, maxConfigBytes+1)},
			{"nesting_depth", overDepth},
		} {
			t.Run(tc.name, func(t *testing.T) {
				root := t.TempDir()
				stateDir := filepath.Join(root, "state")
				if err := os.Mkdir(stateDir, 0o700); err != nil {
					t.Fatal(err)
				}
				configPath := filepath.Join(stateDir, configFileName)
				if err := os.WriteFile(configPath, tc.raw, 0o600); err != nil {
					t.Fatal(err)
				}
				port := mustTestPort(t, configPath, acceptingValidator{})
				_, err := port.Inspect(context.Background())
				var typed *app.PlatformError
				if !errors.As(err, &typed) || typed.Code() != "openclaw_inspect_too_large" {
					t.Fatalf("Inspect(%s) error = %v, want openclaw_inspect_too_large", tc.name, err)
				}
			})
		}
	})
}

func TestAppendQuotedJSONBytesRoundTripsRFC8259(t *testing.T) {
	samples := [][]byte{
		[]byte("plain-ascii-key-123"),
		[]byte(`quote"backslash\slash/`),
		[]byte("ctrl:\x00\x01\x08\x0c\n\r\t\x1f"),
		[]byte("utf8:\U0001F600-alpha"),
	}
	for _, sample := range samples {
		encoded, err := appendQuotedJSONBytes(nil, sample)
		if err != nil {
			t.Fatalf("appendQuotedJSONBytes(%q) error = %v", sample, err)
		}
		var decoded string
		if err := json.Unmarshal(encoded, &decoded); err != nil {
			t.Fatalf("json.Unmarshal(%s) error = %v", encoded, err)
		}
		if !bytes.Equal([]byte(decoded), sample) {
			t.Fatalf("round-trip mismatch: got %q, want %q", decoded, sample)
		}
	}
	if _, err := appendQuotedJSONBytes(nil, []byte{0xff, 0xfe}); err == nil {
		t.Fatal("invalid UTF-8 was accepted")
	}
}

func TestStagedTempCleanupVerifiesInodeAndSyncDirectoryRejectsSymlink(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	dirID, err := inspectFilesystemIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	pinned, err := openPinnedDirectory(dir, dirID)
	if err != nil {
		t.Fatal(err)
	}
	defer pinned.close()

	t.Run("removes matching inode while FD pins it", func(t *testing.T) {
		_, staged, err := openStagedTemp(pinned, dir)
		if err != nil {
			t.Fatal(err)
		}
		if err := staged.verify(); err != nil {
			staged.cleanup()
			t.Fatalf("staged.verify() failed on open temp: %v", err)
		}
		stagedPath := filepath.Join(dir, staged.name)
		staged.cleanup()
		if staged.file != nil {
			t.Fatal("staged.cleanup() did not close open file")
		}
		if _, err := os.Lstat(stagedPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("matching temp was not removed: %v", err)
		}
	})

	t.Run("skips replaced inode while FD stays open", func(t *testing.T) {
		_, staged, err := openStagedTemp(pinned, dir)
		if err != nil {
			t.Fatal(err)
		}
		stagedPath := filepath.Join(dir, staged.name)
		if err := os.Remove(stagedPath); err != nil {
			staged.cleanup()
			t.Fatal(err)
		}
		sentinel := []byte("SENTINEL_REPLACEMENT")
		if err := os.WriteFile(stagedPath, sentinel, 0o600); err != nil {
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
		got, err := os.ReadFile(stagedPath)
		if err != nil || !bytes.Equal(got, sentinel) {
			t.Fatalf("replaced file was unlinked or modified: %q, %v", got, err)
		}
	})

	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	if err := syncDirectory(link); err == nil {
		t.Fatal("syncDirectory accepted symlink")
	}
}

func TestCreatedPrivateDirectoryCleanupVerifiesIdentity(t *testing.T) {
	t.Run("removes matching newly created directory", func(t *testing.T) {
		parent := t.TempDir()
		target := filepath.Join(parent, "state")
		created, _, err := createPinnedPrivateDirectory(target)
		if err != nil {
			t.Fatal(err)
		}
		created.cleanup()
		if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("created directory was not removed: %v", err)
		}
	})

	t.Run("skips directory replaced with another inode", func(t *testing.T) {
		parent := t.TempDir()
		target := filepath.Join(parent, "state")
		moved := filepath.Join(parent, "moved-original")
		created, _, err := createPinnedPrivateDirectory(target)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(target, moved); err != nil {
			created.cleanup()
			t.Fatal(err)
		}
		if err := os.Mkdir(target, 0o700); err != nil {
			created.cleanup()
			t.Fatal(err)
		}
		marker := filepath.Join(target, "keep")
		if err := os.WriteFile(marker, []byte("SENTINEL"), 0o600); err != nil {
			created.cleanup()
			t.Fatal(err)
		}
		created.cleanup()
		if got, err := os.ReadFile(marker); err != nil || string(got) != "SENTINEL" {
			t.Fatalf("replaced directory was modified or removed: %q, %v", got, err)
		}
	})
}

func TestInsertObjectMemberClearsInsertionBuffer(t *testing.T) {
	pair := []byte(`"w8ro.com":{"apiKey":"SENTINEL_CLEAR_BUFFER_KEY"}`)
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{"multiline", "{\n  \"other\": 1\n}\n"},
		{"inline", `{"other": 1}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, err := parseJSON5([]byte(tc.raw))
			if err != nil {
				t.Fatal(err)
			}
			backing := make([]byte, 0, len(pair)+32)
			out, err := insertObjectMemberInto([]byte(tc.raw), root.object, pair, "  ", backing)
			if err != nil {
				t.Fatal(err)
			}
			clear(out)
			full := backing[:cap(backing)]
			for i, b := range full {
				if b != 0 {
					t.Fatalf("insertion buffer not zeroed at byte %d: %q", i, full)
				}
			}
		})
	}
}

func TestDirectoryFileModeFromStatMatchesFilesystemIdentity(t *testing.T) {
	for _, tc := range []struct {
		name    string
		rawMode uint32
		want    os.FileMode
	}{
		{"plain_0700", unix.S_IFDIR | 0o700, os.ModeDir | 0o700},
		{"setgid_0700", unix.S_IFDIR | unix.S_ISGID | 0o700, os.ModeDir | os.ModeSetgid | 0o700},
		{"setuid_0700", unix.S_IFDIR | unix.S_ISUID | 0o700, os.ModeDir | os.ModeSetuid | 0o700},
		{"sticky_0700", unix.S_IFDIR | unix.S_ISVTX | 0o700, os.ModeDir | os.ModeSticky | 0o700},
		{"setgid_sticky_0700", unix.S_IFDIR | unix.S_ISGID | unix.S_ISVTX | 0o700, os.ModeDir | os.ModeSetgid | os.ModeSticky | 0o700},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := directoryFileModeFromStat(tc.rawMode); got != tc.want {
				t.Fatalf("directoryFileModeFromStat(%#o) = %v, want %v", tc.rawMode, got, tc.want)
			}
		})
	}

	t.Run("created identity matches inspectFilesystemIdentity under setgid parent", func(t *testing.T) {
		parent := filepath.Join(t.TempDir(), "parent")
		if err := os.Mkdir(parent, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(parent, os.ModeSetgid|0o700); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(parent, "state")
		created, createdID, err := createPinnedPrivateDirectory(target)
		if err != nil {
			t.Fatal(err)
		}
		defer created.cleanup()

		inspectedID, err := inspectFilesystemIdentity(target)
		if err != nil {
			t.Fatal(err)
		}
		if createdID != inspectedID {
			t.Fatalf("created identity %+v != inspected identity %+v", createdID, inspectedID)
		}
	})
}
