package hermes

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const syntheticCredentialSentinel = "SENTINEL_CREDENTIAL_MUST_NOT_ESCAPE"

func TestPlatformDescriptorIsExactAndDefensivelyCopied(t *testing.T) {
	t.Parallel()

	first := PlatformDescriptor()
	if first.ID != PlatformID ||
		first.DisplayName != DisplayName ||
		first.CustomEndpointName != CustomEndpointName ||
		first.Protocol != Protocol ||
		len(first.Capabilities) != 4 ||
		first.Capabilities[0] != CapabilityInspect ||
		first.Capabilities[1] != CapabilityPlan ||
		first.Capabilities[2] != CapabilityApply ||
		first.Capabilities[3] != "static_model_list" {
		t.Fatalf("descriptor = %+v", first)
	}
	first.Capabilities[0] = "mutated"
	second := PlatformDescriptor()
	if second.Capabilities[0] != CapabilityInspect {
		t.Fatalf("descriptor capability retained caller mutation: %+v", second)
	}
}

func TestInspectYAMLSuccessIsSecretFreeAndReadOnly(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	path := writeHermesConfig(t, home, "config.yaml", `
providers:
  w8ro.com:
    api: http://127.0.0.1:8765/v1
    api_key: "`+syntheticCredentialSentinel+`"
    transport: chat_completions
    default_model: sentinel-model
fallback_providers: []
auxiliary:
  compression:
    provider: w8ro.com
    model: sentinel-model
`)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(before)
	beforeInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	adapter := mustAdapter(t, home)
	result, err := adapter.Inspect(context.Background())
	if err != nil {
		t.Fatalf("Inspect() error = %v", err)
	}
	snapshot, ok := result.Snapshot()
	if !ok || result.Presence() != PresencePresent {
		t.Fatalf("result = %#v", result)
	}
	if snapshot.ConfigPath != path ||
		len(snapshot.Providers) != 1 ||
		snapshot.Providers[0] != (ProviderSnapshot{
			ID:           "w8ro.com",
			Type:         "chat_completions",
			BaseURL:      canonicalBaseURL(),
			DefaultModel: "sentinel-model",
			Source:       ProviderSourceYAML,
		}) ||
		snapshot.EndpointVisibility != EndpointVisible ||
		snapshot.HostFallback != HostFallbackNoBypass {
		t.Fatalf("snapshot = %+v", snapshot)
	}
	if snapshot.RawSHA256 != sha256.Sum256(before) {
		t.Fatal("snapshot digest does not identify the exact raw config bytes")
	}
	if strings.Contains(fmt.Sprintf("%+v", snapshot), syntheticCredentialSentinel) ||
		strings.Contains(errString(err), syntheticCredentialSentinel) {
		t.Fatal("credential sentinel escaped into inspect result")
	}

	snapshot.Providers[0].ID = "mutated"
	again, ok := result.Snapshot()
	if !ok || again.Providers[0].ID != "w8ro.com" {
		t.Fatal("InspectResult did not defensively copy provider snapshots")
	}

	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(after)
	afterInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) ||
		beforeInfo.Mode() != afterInfo.Mode() ||
		beforeInfo.Size() != afterInfo.Size() {
		t.Fatal("Inspect mutated the Hermes config")
	}
}

func TestInspectInvalidInputsFailClosedWithoutSentinelLeakage(t *testing.T) {
	t.Parallel()

	if _, err := newAdapter(""); err == nil {
		t.Fatal("newAdapter accepted an empty home")
	}
	var nilAdapter *Adapter
	if _, err := nilAdapter.Inspect(context.Background()); err == nil {
		t.Fatal("nil Adapter accepted Inspect")
	}
	if _, err := mustAdapter(t, t.TempDir()).Inspect(nil); err == nil {
		t.Fatal("Inspect accepted a nil context")
	}

	home := t.TempDir()
	writeHermesConfig(t, home, "config.yaml", `
providers:
  w8ro.com:
    api: http://127.0.0.1:8765/v1
    api_key: "`+syntheticCredentialSentinel+`"
  w8ro.com:
    api: http://127.0.0.1:8765/v1
`)
	_, err := mustAdapter(t, home).Inspect(context.Background())
	assertCode(t, err, CodeInvalid)
	if strings.Contains(err.Error(), syntheticCredentialSentinel) {
		t.Fatal("credential sentinel escaped into an Inspect error")
	}
}

func TestInspectJSONFallbackAndStrictParsing(t *testing.T) {
	t.Parallel()

	t.Run("fallback when yaml absent", func(t *testing.T) {
		home := t.TempDir()
		path := writeHermesConfig(t, home, "config.json", `{
			"providers": [{
				"id": "w8ro.com",
				"type": "chat_completions",
				"base_url": "http://127.0.0.1:8765/v1",
				"api_key": "`+syntheticCredentialSentinel+`",
				"default_model": "sentinel-model"
			}]
		}`)
		result, err := mustAdapter(t, home).Inspect(context.Background())
		if err != nil {
			t.Fatalf("Inspect() error = %v", err)
		}
		snapshot, ok := result.Snapshot()
		if !ok || snapshot.ConfigPath != path ||
			snapshot.EndpointVisibility != EndpointVisible {
			t.Fatalf("snapshot = %+v, ok = %v", snapshot, ok)
		}
		if strings.Contains(fmt.Sprintf("%+v", snapshot), syntheticCredentialSentinel) {
			t.Fatal("credential sentinel escaped into JSON snapshot")
		}
	})

	for name, content := range map[string]string{
		"duplicate":  `{"providers":{},"providers":{}}`,
		"trailing":   `{"providers":{}} true`,
		"root array": `[]`,
		"corrupt":    `{"providers":`,
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			writeHermesConfig(t, home, "config.json", content)
			_, err := mustAdapter(t, home).Inspect(context.Background())
			assertCode(t, err, CodeInvalid)
		})
	}

	// JSON is always fully strict-parsed (no opaque spans exist in the JSON
	// path at all), so unlike YAML's owned-entry-only projection under
	// Option A, a JSON providers object must keep projecting every sibling
	// provider exactly as before this change.
	t.Run("object-form providers still projects every sibling provider", func(t *testing.T) {
		home := t.TempDir()
		writeHermesConfig(t, home, "config.json", `{
			"providers": {
				"other": {
					"api": "https://sentinel.invalid/v1",
					"type": "chat_completions"
				},
				"w8ro.com": {
					"api": "http://127.0.0.1:8765/v1",
					"type": "openai"
				}
			}
		}`)
		result, err := mustAdapter(t, home).Inspect(context.Background())
		if err != nil {
			t.Fatalf("Inspect() error = %v", err)
		}
		snapshot, ok := result.Snapshot()
		if !ok || len(snapshot.Providers) != 2 ||
			!hasSnapshotProvider(snapshot, "other") ||
			!hasSnapshotProvider(snapshot, "w8ro.com") {
			t.Fatalf("snapshot = %+v, ok = %v", snapshot, ok)
		}
	})
}

func hasSnapshotProvider(snapshot Snapshot, id string) bool {
	for _, provider := range snapshot.Providers {
		if provider.ID == id {
			return true
		}
	}
	return false
}

func TestJSONCredentialFieldsAreValidatedButNotRetained(t *testing.T) {
	t.Parallel()

	root, err := parseJSON([]byte(`{
		"providers": {
			"w8ro.com": {
				"api": "http://127.0.0.1:8765/v1",
				"api_key": "` + syntheticCredentialSentinel + `"
			}
		}
	}`))
	if err != nil {
		t.Fatalf("parseJSON() error = %v", err)
	}
	providers, ok := root.get("providers")
	if !ok {
		t.Fatal("providers mapping is missing")
	}
	provider, ok := providers.get("w8ro.com")
	if !ok {
		t.Fatal("w8ro.com provider is missing")
	}
	credential, ok := provider.get("api_key")
	if !ok || credential.kind != nodeNull || len(credential.raw) != 0 {
		t.Fatal("JSON credential field was retained after validation")
	}
}

func TestInspectDiscoveryAndAbsent(t *testing.T) {
	t.Parallel()

	t.Run("absent", func(t *testing.T) {
		result, err := mustAdapter(t, t.TempDir()).Inspect(context.Background())
		if err != nil {
			t.Fatalf("Inspect() error = %v", err)
		}
		if !result.IsAbsent() || result.Presence() != PresenceAbsent {
			t.Fatalf("result = %#v", result)
		}
		if _, ok := result.Snapshot(); ok {
			t.Fatal("Absent result exposed a snapshot")
		}
	})

	t.Run("yaml takes precedence and parse failure does not fall back", func(t *testing.T) {
		home := t.TempDir()
		writeHermesConfig(t, home, "config.yaml", "providers: [not, supported]\n")
		writeHermesConfig(t, home, "config.json", `{"providers":{}}`)
		_, err := mustAdapter(t, home).Inspect(context.Background())
		assertCode(t, err, CodeUnsupported)
	})

	t.Run("missing providers is valid", func(t *testing.T) {
		home := t.TempDir()
		writeHermesConfig(t, home, "config.yaml", "model:\n  provider: sentinel\n")
		result, err := mustAdapter(t, home).Inspect(context.Background())
		if err != nil {
			t.Fatalf("Inspect() error = %v", err)
		}
		snapshot, ok := result.Snapshot()
		if !ok || len(snapshot.Providers) != 0 ||
			snapshot.EndpointVisibility != EndpointAbsent {
			t.Fatalf("snapshot = %+v, ok = %v", snapshot, ok)
		}
	})

	// Accepted providers shapes are exact absent|null|{}|non-empty; every
	// spelling of the YAML null literal (implicit "providers:" with no
	// value, and the explicit bare literal in any case, or "~") must be
	// just as valid as the key being absent entirely — none of them are a
	// parse failure.
	for name, content := range map[string]string{
		"implicit null (no value)": "providers:\nmodel:\n  provider: sentinel\n",
		"explicit null":            "providers: null\nmodel:\n  provider: sentinel\n",
		"explicit Null":            "providers: Null\nmodel:\n  provider: sentinel\n",
		"explicit NULL":            "providers: NULL\nmodel:\n  provider: sentinel\n",
		"explicit tilde":           "providers: ~\nmodel:\n  provider: sentinel\n",
	} {
		t.Run("providers "+name+" is valid and absent-equivalent", func(t *testing.T) {
			home := t.TempDir()
			writeHermesConfig(t, home, "config.yaml", content)
			result, err := mustAdapter(t, home).Inspect(context.Background())
			if err != nil {
				t.Fatalf("Inspect() error = %v", err)
			}
			snapshot, ok := result.Snapshot()
			if !ok || len(snapshot.Providers) != 0 ||
				snapshot.EndpointVisibility != EndpointAbsent {
				t.Fatalf("snapshot = %+v, ok = %v", snapshot, ok)
			}
		})
	}
}

// TestInspectRejectsInvalidAndOversizeProviders proves that the owned
// providers.w8ro entry stays strict/bounded exactly like before, while
// TestInspectToleratesUnboundedUnrelatedSiblingProviders (below) proves the
// same bounds are no longer applied to sibling entries, since Option A never
// recursively parses them.
func TestInspectRejectsInvalidAndOversizeProviders(t *testing.T) {
	t.Parallel()

	for name, testCase := range map[string]struct {
		content string
		code    Code
	}{
		"providers scalar": {"providers: invalid\n", CodeInvalid},
		"owned missing base url": {`
providers:
  w8ro.com:
    transport: openai
`, CodeInvalid},
		"owned conflicting alias": {`
providers:
  w8ro.com:
    api: http://127.0.0.1:8765/v1
    base_url: http://127.0.0.1:9999/v1
`, CodeInvalid},
		"owned id oversize": {`
providers:
  w8ro.com:
    id: ` + strings.Repeat("a", maxIDBytes+1) + `
    api: http://127.0.0.1:8765/v1
`, CodeTooLarge},
		"owned url oversize": {`
providers:
  w8ro.com:
    api: http://` + strings.Repeat("a", maxURLBytes) + `
`, CodeTooLarge},
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			writeHermesConfig(t, home, "config.yaml", testCase.content)
			_, err := mustAdapter(t, home).Inspect(context.Background())
			assertCode(t, err, testCase.code)
		})
	}

	t.Run("node budget still bounds a huge providers mapping", func(t *testing.T) {
		var content strings.Builder
		content.Grow(maxNodeCount * 8)
		content.WriteString("providers:\n")
		for index := 0; index <= maxNodeCount; index++ {
			fmt.Fprintf(&content, "  p%06d:\n", index)
		}
		home := t.TempDir()
		writeHermesConfig(t, home, "config.yaml", content.String())
		_, err := mustAdapter(t, home).Inspect(context.Background())
		assertCode(t, err, CodeTooLarge)
	})

	t.Run("projection budget", func(t *testing.T) {
		projection := configProjection{bytes: maxProjectionBytes}
		err := projection.appendProvider(
			ProviderSnapshot{ID: "sentinel"},
			map[string]struct{}{},
		)
		assertCode(t, err, CodeTooLarge)
	})
}

// TestInspectToleratesUnboundedUnrelatedSiblingProviders is the direct
// regression test for the Hermes YAML compatibility fix: a real
// Hermes config.yaml can legitimately define far more than the previous
// maxProviderCount (128) sibling providers, and none of their internal
// shape (missing fields, oversize values, conflicting aliases) is validated
// or can block Inspect, because sibling values are opaque spans.
func TestInspectToleratesUnboundedUnrelatedSiblingProviders(t *testing.T) {
	t.Parallel()

	var content strings.Builder
	content.WriteString("providers:\n")
	for index := 0; index < maxProviderCount+64; index++ {
		fmt.Fprintf(&content, "  provider-%03d:\n", index)
		fmt.Fprintf(&content, "    id: %s\n", strings.Repeat("x", maxIDBytes+16))
		content.WriteString("    api: http://127.0.0.1:9999/v1\n")
		content.WriteString("    base_url: http://conflicting.invalid/v1\n")
	}
	content.WriteString("  w8ro.com:\n")
	content.WriteString("    api: http://127.0.0.1:8765/v1\n")
	content.WriteString("    transport: chat_completions\n")

	home := t.TempDir()
	writeHermesConfig(t, home, "config.yaml", content.String())
	result, err := mustAdapter(t, home).Inspect(context.Background())
	if err != nil {
		t.Fatalf("Inspect() error = %v", err)
	}
	snapshot, ok := result.Snapshot()
	if !ok || len(snapshot.Providers) != 1 || snapshot.Providers[0].ID != "w8ro.com" ||
		snapshot.EndpointVisibility != EndpointVisible {
		t.Fatalf("snapshot = %+v, ok = %v", snapshot, ok)
	}
}

// TestInspectLegacySequenceFormProvidersAndCustomProvidersRemainFullyProjected
// proves the narrowing to opaque siblings applies only to block-mapping-form
// "providers"; it is not a blanket "Snapshot.Providers has at most one
// element" rule. Both the legacy sequence-form "providers: [...]" shape and
// the legacy "custom_providers" list stay on the fully strict, unchanged
// parseSequence path (they are not part of Option A's narrowing at all), so
// every entry in them is still strict-parsed and projected exactly as
// before this change.
func TestInspectLegacySequenceFormProvidersAndCustomProvidersRemainFullyProjected(t *testing.T) {
	t.Parallel()

	t.Run("sequence-form providers projects every entry", func(t *testing.T) {
		home := t.TempDir()
		writeHermesConfig(t, home, "config.yaml", `
providers:
  - id: first
    api: https://sentinel.invalid/v1
  - id: second
    api: https://sentinel.invalid/v2
  - id: w8ro.com
    api: http://127.0.0.1:8765/v1
`)
		result, err := mustAdapter(t, home).Inspect(context.Background())
		if err != nil {
			t.Fatalf("Inspect() error = %v", err)
		}
		snapshot, ok := result.Snapshot()
		if !ok || len(snapshot.Providers) != 3 ||
			!hasSnapshotProvider(snapshot, "first") ||
			!hasSnapshotProvider(snapshot, "second") ||
			!hasSnapshotProvider(snapshot, "w8ro.com") {
			t.Fatalf("snapshot = %+v, ok = %v", snapshot, ok)
		}
	})

	t.Run("custom_providers legacy list projects every entry alongside block-mapping providers", func(t *testing.T) {
		home := t.TempDir()
		writeHermesConfig(t, home, "config.yaml", `
providers:
  w8ro.com:
    api: http://127.0.0.1:8765/v1
custom_providers:
  - id: legacy-first
    api: https://sentinel.invalid/v1
  - id: legacy-second
    api: https://sentinel.invalid/v2
`)
		result, err := mustAdapter(t, home).Inspect(context.Background())
		if err != nil {
			t.Fatalf("Inspect() error = %v", err)
		}
		snapshot, ok := result.Snapshot()
		if !ok || len(snapshot.Providers) != 3 ||
			!hasSnapshotProvider(snapshot, "w8ro.com") ||
			!hasSnapshotProvider(snapshot, "legacy-first") ||
			!hasSnapshotProvider(snapshot, "legacy-second") {
			t.Fatalf("snapshot = %+v, ok = %v", snapshot, ok)
		}
	})
}

func TestInspectBoundedReadAndCancellation(t *testing.T) {
	t.Parallel()

	t.Run("declared oversize", func(t *testing.T) {
		_, err := readBoundedContent(
			context.Background(),
			strings.NewReader("{}"),
			maxConfigBytes+1,
		)
		assertCode(t, err, CodeTooLarge)
	})

	t.Run("growth past bound", func(t *testing.T) {
		_, err := readBoundedContent(
			context.Background(),
			ioLimitlessByteReader{},
			1,
		)
		assertCode(t, err, CodeTooLarge)
	})

	t.Run("file oversize", func(t *testing.T) {
		home := t.TempDir()
		path := filepath.Join(home, ".hermes", "config.yaml")
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, bytes.Repeat([]byte{' '}, maxConfigBytes+1), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := mustAdapter(t, home).Inspect(context.Background())
		assertCode(t, err, CodeTooLarge)
	})

	t.Run("entry cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := mustAdapter(t, t.TempDir()).Inspect(ctx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Inspect() error = %v", err)
		}
	})
}

type ioLimitlessByteReader struct{}

func (ioLimitlessByteReader) Read(buffer []byte) (int, error) {
	for index := range buffer {
		buffer[index] = 'x'
	}
	return len(buffer), nil
}

func TestSentinelHermesConfigReadOnly(t *testing.T) {
	home := t.TempDir()
	path := writeHermesConfig(t, home, "config.yaml", `
providers:
  w8ro.com:
    name: w8ro.com
    base_url: http://127.0.0.1:8765/v1
    api_key: sentinel-test-key
    model: google-gemini/gemini-2.5-flash
`)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read sentinel config: %v", err)
	}
	defer clear(before)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat sentinel config: %v", err)
	}
	if !info.Mode().IsRegular() || len(before) > maxConfigBytes {
		t.Fatal("sentinel Hermes config does not match supported bounded surface")
	}

	result, err := mustAdapter(t, home).Inspect(context.Background())
	if err != nil {
		t.Fatalf("Inspect(sentinel config) error = %v", err)
	}
	snapshot, ok := result.Snapshot()
	if !ok || snapshot.ConfigPath != path {
		t.Fatalf("snapshot path mismatch, present = %v", ok)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reread sentinel config: %v", err)
	}
	defer clear(after)
	if !bytes.Equal(before, after) {
		t.Fatal("Inspect mutated sentinel config.yaml")
	}
}

func writeHermesConfig(t *testing.T, home, name, content string) string {
	t.Helper()
	path := filepath.Join(home, ".hermes", name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.TrimLeft(content, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func mustAdapter(t *testing.T, home string) *Adapter {
	t.Helper()
	adapter, err := newAdapter(home)
	if err != nil {
		t.Fatalf("newAdapter() error = %v", err)
	}
	return adapter
}

func assertCode(t *testing.T, err error, want Code) {
	t.Helper()
	var classified *Error
	if !errors.As(err, &classified) || classified.Code() != want {
		t.Fatalf("error = %v, want code %q", err, want)
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
