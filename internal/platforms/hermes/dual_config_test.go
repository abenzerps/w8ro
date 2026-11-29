package hermes

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
)

func TestForeignConnectionIsPreservedInYAMLJSONAndDualConfig(t *testing.T) {
	const yamlSource = "providers:\n  foreign-provider:\n    api: http://127.0.0.1:8765/v1\n    api_key: SENTINEL_FOREIGN_KEY\n    transport: chat_completions\n"
	const jsonSource = `{"providers":{"foreign-provider":{"api":"http://127.0.0.1:8765/v1","api_key":"SENTINEL_FOREIGN_KEY","transport":"chat_completions"}}}`
	for _, files := range [][]string{{"config.yaml"}, {"config.json"}, {"config.yaml", "config.json"}} {
		t.Run(strings.Join(files, "+"), func(t *testing.T) {
			home := t.TempDir()
			for _, name := range files {
				content := yamlSource
				if name == "config.json" {
					content = jsonSource
				}
				writeHermesConfig(t, home, name, content)
			}
			adapter := mustAdapter(t, home)
			coordinator := &fakePlatformKeyCoordinator{adapter: adapter}
			defer func() {
				if coordinator.key != nil {
					coordinator.key.Dispose()
				}
			}()
			for step, desired := range []DesiredState{DesiredDisconnected, DesiredConnected, DesiredConnected, DesiredDisconnected} {
				inspected, err := adapter.Inspect(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				snapshot, ok := inspected.Snapshot()
				if !ok || step == 0 && snapshot.EndpointVisibility != EndpointAbsent {
					t.Fatal("foreign entry was treated as owned")
				}
				plan, err := adapter.Plan(inspected, desired)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := adapter.Apply(context.Background(), plan, coordinator); err != nil {
					t.Fatal(err)
				}
				for _, name := range files {
					after, err := os.ReadFile(filepath.Join(home, ".hermes", name))
					if err != nil {
						t.Fatal(err)
					}
					if name == "config.yaml" {
						if !bytes.Contains(after, []byte(yamlSource)) {
							t.Fatal("foreign YAML span changed")
						}
						continue
					}
					if step == 0 && !bytes.Equal(after, []byte(jsonSource)) {
						t.Fatal("foreign-only remove rewrote JSON")
					}
					var beforeJSON, afterJSON map[string]map[string]json.RawMessage
					if err := json.Unmarshal([]byte(jsonSource), &beforeJSON); err != nil {
						t.Fatal(err)
					}
					if err := json.Unmarshal(after, &afterJSON); err != nil {
						t.Fatal(err)
					}
					for name, expected := range beforeJSON["providers"] {
						var want, got any
						if err := json.Unmarshal(expected, &want); err != nil {
							t.Fatal(err)
						}
						if err := json.Unmarshal(afterJSON["providers"][name], &got); err != nil {
							t.Fatal(err)
						}
						if !reflect.DeepEqual(want, got) {
							t.Fatal("foreign JSON provider changed")
						}
					}
				}
			}
		})
	}
}

func TestHermesDualConfigInspectAndPlanParity(t *testing.T) {
	t.Parallel()

	// Subtest 1: Exact parity with plain YAML scalar vs JSON string
	t.Run("parity_plain_yaml_and_json", func(t *testing.T) {
		home := t.TempDir()
		writeHermesConfig(t, home, "config.yaml", `
providers:
  w8ro.com:
    api: http://127.0.0.1:8765/v1
    api_key: shared-secret-key-123
    transport: chat_completions
    default_model: hermes-model
fallback_providers: []
`)
		writeHermesConfig(t, home, "config.json", `{
  "providers": {
    "w8ro.com": {
      "api": "http://127.0.0.1:8765/v1",
      "api_key": "shared-secret-key-123",
      "transport": "chat_completions",
      "default_model": "hermes-model"
    }
  },
  "fallback_providers": []
}`)

		adapter := mustAdapter(t, home)
		res, err := adapter.Inspect(context.Background())
		if err != nil {
			t.Fatalf("Inspect failed: %v", err)
		}
		snap, ok := res.Snapshot()
		if !ok || !snap.Dual {
			t.Fatalf("expected dual snapshot, got: %+v", snap)
		}
		if snap.EndpointVisibility != EndpointVisible {
			t.Fatalf("expected EndpointVisible, got %v", snap.EndpointVisibility)
		}
		if len(snap.Providers) != 1 || snap.Providers[0].Source != ProviderSourceBoth {
			t.Fatalf("expected ProviderSourceBoth, got: %+v", snap.Providers)
		}

		plan, err := adapter.Plan(res, DesiredConnected)
		if err != nil {
			t.Fatalf("Plan failed: %v", err)
		}
		if !plan.Source.Dual {
			t.Fatal("expected plan.Source.Dual == true")
		}
		if plan.ClassifySource(plan.Source) != SourceCurrent {
			t.Fatal("expected SourceCurrent")
		}

		// Verify that altering either file causes SourceStale
		tamperedSourceYAML := plan.Source
		tamperedSourceYAML.RawSHA256 = sha256.Sum256([]byte("different"))
		if plan.ClassifySource(tamperedSourceYAML) != SourceStale {
			t.Fatal("expected SourceStale when YAML raw digest changes")
		}

		tamperedSourceJSON := plan.Source
		tamperedSourceJSON.SecondaryRawSHA256 = sha256.Sum256([]byte("different"))
		if plan.ClassifySource(tamperedSourceJSON) != SourceStale {
			t.Fatal("expected SourceStale when JSON raw digest changes")
		}
	})

	// Subtest 2: Single-quoted YAML vs JSON unicode surrogate pair
	t.Run("parity_quoted_yaml_and_json_surrogate", func(t *testing.T) {
		home := t.TempDir()
		writeHermesConfig(t, home, "config.yaml", `
providers:
  w8ro.com:
    api: http://127.0.0.1:8765/v1
    api_key: 'prefix-😀-suffix'
    transport: chat_completions
    default_model: hermes-model
`)
		// 😀 is \uD83D\uDE00 in UTF-16 surrogate pairs
		writeHermesConfig(t, home, "config.json", `{
  "providers": {
    "w8ro.com": {
      "api": "http://127.0.0.1:8765/v1",
      "api_key": "prefix-\uD83D\uDE00-suffix",
      "transport": "chat_completions",
      "default_model": "hermes-model"
    }
  }
}`)

		adapter := mustAdapter(t, home)
		res, err := adapter.Inspect(context.Background())
		if err != nil {
			t.Fatalf("Inspect failed: %v", err)
		}
		snap, ok := res.Snapshot()
		if !ok || !snap.Dual {
			t.Fatalf("expected dual snapshot: %+v", snap)
		}
		if snap.EndpointVisibility != EndpointVisible {
			t.Fatalf("expected EndpointVisible for matching decoded surrogate pair, got %v", snap.EndpointVisibility)
		}
	})

	// Subtest 3: Credential mismatch yields EndpointMisconfigured
	t.Run("credential_mismatch_yields_misconfigured", func(t *testing.T) {
		home := t.TempDir()
		writeHermesConfig(t, home, "config.yaml", `
providers:
  w8ro.com:
    api: http://127.0.0.1:8765/v1
    api_key: key-yaml-alpha
    transport: openai
`)
		writeHermesConfig(t, home, "config.json", `{
  "providers": {
    "w8ro.com": {
      "api": "http://127.0.0.1:8765/v1",
      "api_key": "key-json-beta",
      "transport": "openai"
    }
  }
}`)

		adapter := mustAdapter(t, home)
		res, err := adapter.Inspect(context.Background())
		if err != nil {
			t.Fatalf("Inspect failed: %v", err)
		}
		snap, ok := res.Snapshot()
		if !ok || !snap.Dual {
			t.Fatalf("expected dual snapshot: %+v", snap)
		}
		if snap.EndpointVisibility != EndpointMisconfigured {
			t.Fatalf("expected EndpointMisconfigured on credential mismatch, got %v", snap.EndpointVisibility)
		}
	})

	// Subtest 4: Owned key present in YAML but absent in JSON
	t.Run("owned_key_in_yaml_absent_in_json_yields_misconfigured", func(t *testing.T) {
		home := t.TempDir()
		writeHermesConfig(t, home, "config.yaml", `
providers:
  w8ro.com:
    api: http://127.0.0.1:8765/v1
    api_key: key-one
    transport: openai
`)
		writeHermesConfig(t, home, "config.json", `{
  "providers": {
    "other_provider": {
      "api": "http://127.0.0.1:9000/v1"
    }
  }
}`)

		adapter := mustAdapter(t, home)
		res, err := adapter.Inspect(context.Background())
		if err != nil {
			t.Fatalf("Inspect failed: %v", err)
		}
		snap, ok := res.Snapshot()
		if !ok || !snap.Dual {
			t.Fatalf("expected dual snapshot: %+v", snap)
		}
		if snap.EndpointVisibility != EndpointMisconfigured {
			t.Fatalf("expected EndpointMisconfigured, got %v", snap.EndpointVisibility)
		}
	})

	// Subtest 5: Owned key absent in both files yields EndpointAbsent
	t.Run("owned_key_absent_in_both_yields_absent", func(t *testing.T) {
		home := t.TempDir()
		writeHermesConfig(t, home, "config.yaml", `
providers:
  foreign_yaml:
    api: http://127.0.0.1:9000/v1
`)
		writeHermesConfig(t, home, "config.json", `{
  "providers": {
    "foreign_json": {
      "api": "http://127.0.0.1:9000/v1"
    }
  }
}`)

		adapter := mustAdapter(t, home)
		res, err := adapter.Inspect(context.Background())
		if err != nil {
			t.Fatalf("Inspect failed: %v", err)
		}
		snap, ok := res.Snapshot()
		if !ok || !snap.Dual {
			t.Fatalf("expected dual snapshot: %+v", snap)
		}
		if snap.EndpointVisibility != EndpointAbsent {
			t.Fatalf("expected EndpointAbsent, got %v", snap.EndpointVisibility)
		}
	})

	// Subtest 6: Symlink discovery denial
	t.Run("symlink_config_denied", func(t *testing.T) {
		home := t.TempDir()
		realDir := t.TempDir()
		realFile := filepath.Join(realDir, "real_config.yaml")
		if err := os.WriteFile(realFile, []byte("providers: {}"), 0o600); err != nil {
			t.Fatal(err)
		}
		hermesDir := filepath.Join(home, ".hermes")
		if err := os.MkdirAll(hermesDir, 0o700); err != nil {
			t.Fatal(err)
		}
		symlinkPath := filepath.Join(hermesDir, "config.yaml")
		if err := os.Symlink(realFile, symlinkPath); err != nil {
			t.Fatal(err)
		}
		writeHermesConfig(t, home, "config.json", `{"providers":{}}`)

		adapter := mustAdapter(t, home)
		_, err := adapter.Inspect(context.Background())
		assertCode(t, err, CodeUnavailable)
	})
}

func TestHermesDualConfigProviderPreservation(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	// YAML has:
	// - block mapping opaque foreign provider "openai" (must be skipped by the YAML fallback envelope)
	// - custom_providers foreign provider "local-ai" (should be preserved with ProviderSourceYAML)
	// - matching provider "shared-ext"
	writeHermesConfig(t, home, "config.yaml", `
providers:
  openai:
    api_key: raw-secret-must-not-leak
    model: gpt-4
  w8ro.com:
    api: http://127.0.0.1:8765/v1
    api_key: matching-key
    transport: openai
custom_providers:
  - id: local-ai
    type: openai
    api: http://127.0.0.1:11434/v1
  - id: shared-ext
    type: openai
    api: http://127.0.0.1:8000/v1
`)

	// JSON has:
	// - "json-only" provider
	// - "shared-ext" matching
	// - w8ro.com matching
	writeHermesConfig(t, home, "config.json", `{
  "providers": {
    "json-only": {
      "type": "openai",
      "api": "http://127.0.0.1:9999/v1"
    },
    "shared-ext": {
      "type": "openai",
      "api": "http://127.0.0.1:8000/v1"
    },
    "w8ro.com": {
      "api": "http://127.0.0.1:8765/v1",
      "api_key": "matching-key",
      "transport": "openai"
    }
  }
}`)

	adapter := mustAdapter(t, home)
	res, err := adapter.Inspect(context.Background())
	if err != nil {
		t.Fatalf("Inspect failed: %v", err)
	}
	snap, ok := res.Snapshot()
	if !ok {
		t.Fatal("expected snapshot")
	}

	// Sibling "openai" must NOT be in providers (opaque YAML sibling skipped)
	for _, p := range snap.Providers {
		if p.ID == "openai" {
			t.Fatal("opaque YAML sibling 'openai' was wrongly projected")
		}
	}

	// Verify sources of preserved providers
	sourceMap := make(map[string]ProviderSource)
	for _, p := range snap.Providers {
		sourceMap[p.ID] = p.Source
	}

	if sourceMap["local-ai"] != ProviderSourceYAML {
		t.Fatalf("expected local-ai source %v, got %v", ProviderSourceYAML, sourceMap["local-ai"])
	}
	if sourceMap["json-only"] != ProviderSourceJSON {
		t.Fatalf("expected json-only source %v, got %v", ProviderSourceJSON, sourceMap["json-only"])
	}
	if sourceMap["shared-ext"] != ProviderSourceBoth {
		t.Fatalf("expected shared-ext source %v, got %v", ProviderSourceBoth, sourceMap["shared-ext"])
	}
	if sourceMap["w8ro.com"] != ProviderSourceBoth {
		t.Fatalf("expected w8ro.com source %v, got %v", ProviderSourceBoth, sourceMap["w8ro.com"])
	}

	// Ensure secret was not leaked
	snapStr := fmt.Sprintf("%+v", snap)
	if strings.Contains(snapStr, "raw-secret-must-not-leak") {
		t.Fatal("secret leaked into snapshot representation")
	}
}

func TestHermesDualConfigReconcileConnectedMatrix(t *testing.T) {
	t.Parallel()

	// Case A: Both files need w8ro.com added
	t.Run("both_files_updated", func(t *testing.T) {
		home := t.TempDir()
		writeHermesConfig(t, home, "config.yaml", `
# User comments to preserve
providers:
  other:
    api: http://127.0.0.1:9000/v1
`)
		writeHermesConfig(t, home, "config.json", `{
  "providers": {
    "other": {
      "api": "http://127.0.0.1:9000/v1"
    }
  }
}`)

		adapter := mustAdapter(t, home)
		res, err := adapter.Inspect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		plan, err := adapter.Plan(res, DesiredConnected)
		if err != nil {
			t.Fatal(err)
		}

		coordinator := &fakePlatformKeyCoordinator{adapter: adapter}
		applyRes, err := adapter.Apply(context.Background(), plan, coordinator)
		if err != nil {
			t.Fatalf("Apply failed: %v", err)
		}
		if applyRes.Status != ApplyChanged {
			t.Fatalf("expected ApplyChanged, got %v", applyRes.Status)
		}
		if applyRes.EndpointVisibility != EndpointVisible {
			t.Fatalf("expected EndpointVisible, got %v", applyRes.EndpointVisibility)
		}

		// Verify read-back from disk
		postRes, err := adapter.Inspect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		postSnap, _ := postRes.Snapshot()
		if postSnap.EndpointVisibility != EndpointVisible {
			t.Fatalf("disk inspect after apply got %v", postSnap.EndpointVisibility)
		}

		// Verify YAML comments preserved
		yamlBytes, err := os.ReadFile(filepath.Join(home, ".hermes", "config.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(yamlBytes), "# User comments to preserve") {
			t.Fatal("comments were lost during YAML connect splice")
		}
	})

	// Case B: Only YAML needs update, JSON already matches
	t.Run("only_yaml_updated", func(t *testing.T) {
		home := t.TempDir()
		coordinator := &fakePlatformKeyCoordinator{}
		key, err := app.NewPlatformGatewayKey([]byte("existing-static-key-1234567890abcdef"))
		if err != nil {
			t.Fatal(err)
		}
		coordinator.key = key

		writeHermesConfig(t, home, "config.yaml", `
providers: {}
`)
		writeHermesConfig(t, home, "config.json", `{
  "providers": {
    "w8ro.com": {
      "api": "http://127.0.0.1:8765/v1",
      "api_key": "existing-static-key-1234567890abcdef",
      "transport": "chat_completions"
    }
  }
}`)

		jsonBefore, _ := os.ReadFile(filepath.Join(home, ".hermes", "config.json"))

		adapter := mustAdapter(t, home)
		coordinator.adapter = adapter

		res, err := adapter.Inspect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		plan, err := adapter.Plan(res, DesiredConnected)
		if err != nil {
			t.Fatal(err)
		}

		applyRes, err := adapter.Apply(context.Background(), plan, coordinator)
		if err != nil {
			t.Fatalf("Apply failed: %v", err)
		}
		if applyRes.Status != ApplyChanged {
			t.Fatalf("expected ApplyChanged, got %v", applyRes.Status)
		}

		// JSON should not have been rewritten (byte identical)
		jsonAfter, _ := os.ReadFile(filepath.Join(home, ".hermes", "config.json"))
		if !bytes.Equal(jsonBefore, jsonAfter) {
			t.Fatal("JSON was unexpectedly rewritten when already matching")
		}

		// YAML should now have w8ro.com
		postRes, _ := adapter.Inspect(context.Background())
		postSnap, _ := postRes.Snapshot()
		if postSnap.EndpointVisibility != EndpointVisible {
			t.Fatalf("expected EndpointVisible, got %v", postSnap.EndpointVisibility)
		}
	})

	// Case C: Neither needs update -> ApplyNoOp
	t.Run("neither_needs_update_noop", func(t *testing.T) {
		home := t.TempDir()
		key, _ := app.NewPlatformGatewayKey([]byte("static-key-1234567890abcdef"))
		coordinator := &fakePlatformKeyCoordinator{key: key}

		writeHermesConfig(t, home, "config.yaml", `
providers:
  w8ro.com:
    api: http://127.0.0.1:8765/v1
    api_key: static-key-1234567890abcdef
    transport: chat_completions
`)
		writeHermesConfig(t, home, "config.json", `{
  "providers": {
    "w8ro.com": {
      "api": "http://127.0.0.1:8765/v1",
      "api_key": "static-key-1234567890abcdef",
      "transport": "chat_completions"
    }
  }
}`)

		adapter := mustAdapter(t, home)
		coordinator.adapter = adapter

		res, err := adapter.Inspect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		plan, err := adapter.Plan(res, DesiredConnected)
		if err != nil {
			t.Fatal(err)
		}

		first, err := adapter.Apply(context.Background(), plan, coordinator)
		if err != nil {
			t.Fatalf("Apply failed: %v", err)
		}
		if first.Status != ApplyNoOp {
			t.Fatalf("expected no config mutation, got %+v", first)
		}

		// Idempotent second apply -> ApplyNoOp
		res2, err := adapter.Inspect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		plan2, err := adapter.Plan(res2, DesiredConnected)
		if err != nil {
			t.Fatal(err)
		}

		applyRes, err := adapter.Apply(context.Background(), plan2, coordinator)
		if err != nil {
			t.Fatalf("Apply failed: %v", err)
		}
		if applyRes.Status != ApplyNoOp {
			t.Fatalf("expected ApplyNoOp, got %v", applyRes.Status)
		}
	})
}

func TestHermesDualConfigReconcileDisconnectedMatrix(t *testing.T) {
	t.Parallel()

	// Case A: w8ro.com in both -> removed from both
	t.Run("remove_from_both", func(t *testing.T) {
		home := t.TempDir()
		writeHermesConfig(t, home, "config.yaml", `
providers:
  w8ro.com:
    api: http://127.0.0.1:8765/v1
    api_key: shared-key
    transport: openai
`)
		writeHermesConfig(t, home, "config.json", `{
  "providers": {
    "w8ro.com": {
      "api": "http://127.0.0.1:8765/v1",
      "api_key": "shared-key",
      "transport": "openai"
    }
  }
}`)

		adapter := mustAdapter(t, home)
		coordinator := &fakePlatformKeyCoordinator{adapter: adapter}

		res, err := adapter.Inspect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		plan, err := adapter.Plan(res, DesiredDisconnected)
		if err != nil {
			t.Fatal(err)
		}

		applyRes, err := adapter.Apply(context.Background(), plan, coordinator)
		if err != nil {
			t.Fatalf("Apply failed: %v", err)
		}
		if applyRes.Status != ApplyChanged {
			t.Fatalf("expected ApplyChanged, got %v", applyRes.Status)
		}
		if applyRes.EndpointVisibility != EndpointAbsent {
			t.Fatalf("expected EndpointAbsent, got %v", applyRes.EndpointVisibility)
		}

		postRes, _ := adapter.Inspect(context.Background())
		postSnap, _ := postRes.Snapshot()
		if postSnap.EndpointVisibility != EndpointAbsent {
			t.Fatalf("expected EndpointAbsent on disk, got %v", postSnap.EndpointVisibility)
		}
	})

	// Case B: w8ro.com in neither -> ApplyNoOp
	t.Run("neither_has_w8ro.com_noop", func(t *testing.T) {
		home := t.TempDir()
		writeHermesConfig(t, home, "config.yaml", `providers: {}`)
		writeHermesConfig(t, home, "config.json", `{"providers":{}}`)

		adapter := mustAdapter(t, home)
		coordinator := &fakePlatformKeyCoordinator{adapter: adapter}

		res, err := adapter.Inspect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		plan, err := adapter.Plan(res, DesiredDisconnected)
		if err != nil {
			t.Fatal(err)
		}

		applyRes, err := adapter.Apply(context.Background(), plan, coordinator)
		if err != nil {
			t.Fatalf("Apply failed: %v", err)
		}
		if applyRes.Status != ApplyNoOp {
			t.Fatalf("expected ApplyNoOp, got %v", applyRes.Status)
		}
	})
}

func TestHermesDualConfigFailureInjectionAndPartialMutation(t *testing.T) {
	t.Parallel()

	// Failure at Rename 2 in dual connected apply -> CodeApplyPartialMutation
	t.Run("rename_2_failure_yields_partial_mutation", func(t *testing.T) {
		home := t.TempDir()
		writeHermesConfig(t, home, "config.yaml", `providers: {}`)
		writeHermesConfig(t, home, "config.json", `{"providers":{}}`)

		adapter := mustAdapter(t, home)
		renameCount := 0
		adapter.rename = func(oldpath, newpath string) error {
			renameCount++
			if renameCount == 2 {
				return errors.New("simulated_disk_io_error_on_second_rename")
			}
			return os.Rename(oldpath, newpath)
		}

		coordinator := &fakePlatformKeyCoordinator{adapter: adapter}
		res, err := adapter.Inspect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		plan, err := adapter.Plan(res, DesiredConnected)
		if err != nil {
			t.Fatal(err)
		}

		_, err = adapter.Apply(context.Background(), plan, coordinator)
		assertCode(t, err, CodeApplyPartialMutation)
	})

	// Intermediate verification tampering after Rename 1 -> CodeApplyPartialMutation
	t.Run("intermediate_tampering_yields_partial_mutation", func(t *testing.T) {
		home := t.TempDir()
		writeHermesConfig(t, home, "config.yaml", `providers: {}`)
		writeHermesConfig(t, home, "config.json", `{"providers":{}}`)

		adapter := mustAdapter(t, home)
		renameCount := 0
		adapter.rename = func(oldpath, newpath string) error {
			renameCount++
			err := os.Rename(oldpath, newpath)
			if renameCount == 1 {
				// Tamper JSON file while YAML was already renamed
				_ = os.WriteFile(filepath.Join(home, ".hermes", "config.json"), []byte(`{"tampered":true}`), 0o600)
			}
			return err
		}

		coordinator := &fakePlatformKeyCoordinator{adapter: adapter}
		res, _ := adapter.Inspect(context.Background())
		plan, _ := adapter.Plan(res, DesiredConnected)

		_, err := adapter.Apply(context.Background(), plan, coordinator)
		assertCode(t, err, CodeApplyPartialMutation)
	})

	// Directory sync failure after Rename 1 -> CodeApplyUncertain
	t.Run("dir_sync_failure_after_rename1_yields_uncertain", func(t *testing.T) {
		home := t.TempDir()
		writeHermesConfig(t, home, "config.yaml", `providers: {}`)
		writeHermesConfig(t, home, "config.json", `{"providers":{}}`)

		adapter := mustAdapter(t, home)
		adapter.syncDir = func(dir string) error {
			return errors.New("simulated_fsync_fail")
		}

		coordinator := &fakePlatformKeyCoordinator{adapter: adapter}
		res, _ := adapter.Inspect(context.Background())
		plan, _ := adapter.Plan(res, DesiredConnected)

		_, err := adapter.Apply(context.Background(), plan, coordinator)
		assertCode(t, err, CodeApplyUncertain)
	})

	// Disconnect: callback succeeds but coordinator commit fails -> CodeApplyUncertain
	t.Run("disconnect_coordinator_commit_failure_yields_uncertain", func(t *testing.T) {
		home := t.TempDir()
		writeHermesConfig(t, home, "config.yaml", `
providers:
  w8ro.com:
    api: http://127.0.0.1:8765/v1
    api_key: shared
    transport: openai
`)
		writeHermesConfig(t, home, "config.json", `{
  "providers": {
    "w8ro.com": {
      "api": "http://127.0.0.1:8765/v1",
      "api_key": "shared",
      "transport": "openai"
    }
  }
}`)

		adapter := mustAdapter(t, home)
		coordinator := &fakePlatformKeyCoordinator{
			adapter: adapter,
		}

		res, _ := adapter.Inspect(context.Background())
		plan, _ := adapter.Plan(res, DesiredDisconnected)

		// Cause coordinator to fail AFTER callback completes
		failingCoordinator := &coordinatorFailureStub{
			coordinator: coordinator,
			removeErr:   errors.New("coordinator_state_store_unreachable"),
		}

		_, err := adapter.Apply(context.Background(), plan, failingCoordinator)
		assertCode(t, err, CodeApplyUncertain)
	})
}

type coordinatorFailureStub struct {
	coordinator     PlatformKeyCoordinator
	removeErr       error
	failPreCallback bool
}

func (s *coordinatorFailureStub) WithGatewayKey(
	ctx context.Context,
	platformID string,
	validate func(*app.PlatformGatewayKey) error,
	generate func() (*app.PlatformGatewayKey, error),
	apply func(*app.PlatformGatewayKey, PlatformKeyAction) error,
) (PlatformKeyAction, error) {
	return s.coordinator.WithGatewayKey(ctx, platformID, validate, generate, apply)
}

func (s *coordinatorFailureStub) RemoveGatewayKeyAfter(
	ctx context.Context,
	platformID string,
	callback func() error,
) (PlatformKeyAction, error) {
	if s.failPreCallback {
		return "", s.removeErr
	}
	if callback != nil {
		if err := callback(); err != nil {
			return "", err
		}
	}
	return "", s.removeErr
}

func TestHermesDualConfigPreKeyValidation(t *testing.T) {
	t.Parallel()

	// Legacy shape in YAML -> CodeApplyUnsupported with ZERO coordinator calls
	t.Run("legacy_shape_in_yaml_pre_key_rejected", func(t *testing.T) {
		home := t.TempDir()
		writeHermesConfig(t, home, "config.yaml", `
custom_providers:
  - id: w8ro.com
    api: http://127.0.0.1:8765/v1
`)
		writeHermesConfig(t, home, "config.json", `{"providers":{}}`)

		adapter := mustAdapter(t, home)
		coordinator := &fakePlatformKeyCoordinator{adapter: adapter}

		res, err := adapter.Inspect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		_, err = adapter.Plan(res, DesiredConnected)
		assertCode(t, err, CodeApplyUnsupported)
		// A carrier issued without the new fact must retain Apply revalidation.
		res.unsupportedConfig = false
		plan, err := adapter.Plan(res, DesiredConnected)
		if err != nil {
			t.Fatal(err)
		}

		_, err = adapter.Apply(context.Background(), plan, coordinator)
		assertCode(t, err, CodeApplyUnsupported)
		if coordinator.withCalls != 0 || coordinator.generateCalls != 0 {
			t.Fatalf("coordinator was called (%d withCalls, %d generateCalls), want 0 pre-key calls",
				coordinator.withCalls, coordinator.generateCalls)
		}
	})

	// Legacy shape in JSON -> CodeApplyUnsupported with ZERO coordinator calls
	t.Run("legacy_shape_in_json_pre_key_rejected", func(t *testing.T) {
		home := t.TempDir()
		writeHermesConfig(t, home, "config.yaml", `providers: {}`)
		writeHermesConfig(t, home, "config.json", `{
  "custom_providers": [
    {
      "id": "w8ro.com",
      "api": "http://127.0.0.1:8765/v1"
    }
  ]
}`)

		adapter := mustAdapter(t, home)
		coordinator := &fakePlatformKeyCoordinator{adapter: adapter}

		res, err := adapter.Inspect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		_, err = adapter.Plan(res, DesiredConnected)
		assertCode(t, err, CodeApplyUnsupported)
		// A carrier issued without the new fact must retain Apply revalidation.
		res.unsupportedConfig = false
		plan, err := adapter.Plan(res, DesiredConnected)
		if err != nil {
			t.Fatal(err)
		}

		_, err = adapter.Apply(context.Background(), plan, coordinator)
		assertCode(t, err, CodeApplyUnsupported)
		if coordinator.withCalls != 0 || coordinator.generateCalls != 0 {
			t.Fatalf("coordinator was called (%d withCalls, %d generateCalls), want 0 pre-key calls",
				coordinator.withCalls, coordinator.generateCalls)
		}
	})
}

func TestHermesRepairableOwnedShapeTable(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		yamlBody string
		jsonBody string
	}{
		{
			name:     "missing_api_in_yaml",
			yamlBody: "providers:\n  w8ro.com:\n    api_key: k1\n    transport: chat_completions\n",
			jsonBody: "{\n  \"providers\": {\n    \"w8ro.com\": {\n      \"api\": \"http://127.0.0.1:8765/v1\",\n      \"api_key\": \"k1\",\n      \"transport\": \"chat_completions\"\n    }\n  }\n}",
		},
		{
			name:     "missing_api_in_json",
			yamlBody: "providers:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n    api_key: k1\n    transport: chat_completions\n",
			jsonBody: "{\n  \"providers\": {\n    \"w8ro.com\": {\n      \"api_key\": \"k1\",\n      \"transport\": \"chat_completions\"\n    }\n  }\n}",
		},
		{
			name:     "empty_base_url_in_yaml",
			yamlBody: "providers:\n  w8ro.com:\n    api: \"\"\n    api_key: k1\n    transport: chat_completions\n",
			jsonBody: "{\n  \"providers\": {\n    \"w8ro.com\": {\n      \"api\": \"http://127.0.0.1:8765/v1\",\n      \"api_key\": \"k1\",\n      \"transport\": \"chat_completions\"\n    }\n  }\n}",
		},
		{
			name:     "non_canonical_transport_in_dual",
			yamlBody: "providers:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n    api_key: k1\n    transport: openai\n",
			jsonBody: "{\n  \"providers\": {\n    \"w8ro.com\": {\n      \"api\": \"http://127.0.0.1:8765/v1\",\n      \"api_key\": \"k1\",\n      \"transport\": \"openai\"\n    }\n  }\n}",
		},
		{
			name:     "mismatched_alias_id_in_yaml",
			yamlBody: "providers:\n  w8ro.com:\n    id: foreign_name\n    api: http://127.0.0.1:8765/v1\n    api_key: k1\n    transport: chat_completions\n",
			jsonBody: "{\n  \"providers\": {\n    \"w8ro.com\": {\n      \"api\": \"http://127.0.0.1:8765/v1\",\n      \"api_key\": \"k1\",\n      \"transport\": \"chat_completions\"\n    }\n  }\n}",
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()
			writeHermesConfig(t, home, "config.yaml", tc.yamlBody)
			writeHermesConfig(t, home, "config.json", tc.jsonBody)

			adapter := mustAdapter(t, home)
			res, err := adapter.Inspect(context.Background())
			if err != nil {
				t.Fatalf("Inspect must NOT fail on repairable owned defect, got err: %v", err)
			}
			snap, ok := res.Snapshot()
			if !ok {
				t.Fatal("expected snapshot")
			}
			if snap.EndpointVisibility != EndpointMisconfigured {
				t.Fatalf("expected EndpointMisconfigured, got %v", snap.EndpointVisibility)
			}
		})
	}
}

func TestHermesJSONEscapedPathKeys(t *testing.T) {
	t.Parallel()

	// Escaped keys decode to providers, the owned connection name, and api_key.
	escapedJSON := []byte(`{
  "\u0070roviders": {
    "\u00778ro\u002ecom": {
      "api": "http://127.0.0.1:8765/v1",
      "\u0061pi_key": "secret-escaped-key",
      "transport": "chat_completions"
    }
  }
}`)

	key, state := scanJSONKeyMutable(escapedJSON, maxCredentialBytes)
	defer clear(key)

	if state != scalarValid {
		t.Fatalf("expected scalarValid for escaped path keys, got state %v", state)
	}
	if string(key) != "secret-escaped-key" {
		t.Fatalf("expected 'secret-escaped-key', got %q", string(key))
	}
}

func TestHermesCredentialParityBufferZeroing(t *testing.T) {
	t.Parallel()

	buf := []byte("highly-sensitive-secret-token")
	clear(buf)
	for i, b := range buf {
		if b != 0 {
			t.Fatalf("byte at index %d was not zeroed: %d", i, b)
		}
	}

	// Test compareKeysParity zeroes its inputs
	k1 := []byte("key-one")
	k2 := []byte("key-two")
	_ = compareKeysParity(k1, scalarValid, k2, scalarValid)
	for i, b := range k1 {
		if b != 0 {
			t.Fatalf("k1 byte %d not zeroed: %d", i, b)
		}
	}
	for i, b := range k2 {
		if b != 0 {
			t.Fatalf("k2 byte %d not zeroed: %d", i, b)
		}
	}
}

func TestHermesSequenceFormPreKeyValidation(t *testing.T) {
	t.Parallel()

	// providers as a sequence in YAML
	t.Run("sequence_form_providers_yaml_rejected_pre_key", func(t *testing.T) {
		home := t.TempDir()
		writeHermesConfig(t, home, "config.yaml", `providers:
  - id: w8ro.com
    api: http://127.0.0.1:8765/v1
    transport: chat_completions
`)
		writeHermesConfig(t, home, "config.json", `{"providers": {}}`)

		adapter := mustAdapter(t, home)
		coord := &fakePlatformKeyCoordinator{adapter: adapter}

		res, err := adapter.Inspect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		_, err = adapter.Plan(res, DesiredConnected)
		assertCode(t, err, CodeApplyUnsupported)
		// Previously issued carriers remain protected by Apply revalidation.
		res.unsupportedConfig = false
		plan, err := adapter.Plan(res, DesiredConnected)
		if err != nil {
			t.Fatal(err)
		}

		_, err = adapter.Apply(context.Background(), plan, coord)
		assertCode(t, err, CodeApplyUnsupported)
		if coord.withCalls != 0 || coord.generateCalls != 0 {
			t.Fatalf("coordinator was called (%d withCalls, %d generateCalls), want 0 pre-key calls",
				coord.withCalls, coord.generateCalls)
		}
	})

	// providers as a sequence in JSON
	t.Run("sequence_form_providers_json_rejected_pre_key", func(t *testing.T) {
		home := t.TempDir()
		writeHermesConfig(t, home, "config.yaml", `providers: {}`)
		writeHermesConfig(t, home, "config.json", `{"providers": [{"id": "w8ro.com", "api": "http://127.0.0.1:8765/v1"}]}`)

		adapter := mustAdapter(t, home)
		coord := &fakePlatformKeyCoordinator{adapter: adapter}

		res, err := adapter.Inspect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		_, err = adapter.Plan(res, DesiredConnected)
		assertCode(t, err, CodeApplyUnsupported)
		// Previously issued carriers remain protected by Apply revalidation.
		res.unsupportedConfig = false
		plan, err := adapter.Plan(res, DesiredConnected)
		if err != nil {
			t.Fatal(err)
		}

		_, err = adapter.Apply(context.Background(), plan, coord)
		assertCode(t, err, CodeApplyUnsupported)
		if coord.withCalls != 0 || coord.generateCalls != 0 {
			t.Fatalf("coordinator was called (%d withCalls, %d generateCalls), want 0 pre-key calls",
				coord.withCalls, coord.generateCalls)
		}
	})
}

func TestHermesDualConfigJSONOnlyMutation(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	// YAML is already connected with canonical key
	writeHermesConfig(t, home, "config.yaml", `providers:
  w8ro.com:
    api: http://127.0.0.1:8765/v1
    api_key: shared-existing-key
    transport: chat_completions
`)
	// JSON is missing w8ro.com
	writeHermesConfig(t, home, "config.json", `{"providers": {"other": {"api": "http://other/v1"}}}`)

	adapter := mustAdapter(t, home)
	yamlPath := filepath.Join(home, ".hermes", "config.yaml")
	jsonPath := filepath.Join(home, ".hermes", "config.json")
	initialYAMLBytes, _ := os.ReadFile(yamlPath)

	coord := &fakePlatformKeyCoordinator{
		adapter: adapter,
		key:     mustGatewayKey(t, "shared-existing-key"),
	}

	res, err := adapter.Inspect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	plan, err := adapter.Plan(res, DesiredConnected)
	if err != nil {
		t.Fatal(err)
	}

	applyRes, err := adapter.Apply(context.Background(), plan, coord)
	if err != nil {
		t.Fatalf("Apply failed: %v", err)
	}
	if applyRes.Status != ApplyChanged {
		t.Fatalf("expected ApplyChanged, got %v", applyRes.Status)
	}

	// Verify YAML was NOT modified (bytes are identical)
	finalYAMLBytes, _ := os.ReadFile(yamlPath)
	if !bytes.Equal(initialYAMLBytes, finalYAMLBytes) {
		t.Fatal("config.yaml was mutated, but only config.json should have been mutated")
	}

	// Verify JSON was mutated and now contains w8ro.com
	finalJSONBytes, _ := os.ReadFile(jsonPath)
	if !strings.Contains(string(finalJSONBytes), "w8ro.com") || !strings.Contains(string(finalJSONBytes), "shared-existing-key") {
		t.Fatalf("config.json was not properly updated: %s", string(finalJSONBytes))
	}
}

func TestHermesDisconnectPreCallbackCoordinatorFailure(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	writeHermesConfig(t, home, "config.yaml", `providers:
  w8ro.com:
    api: http://127.0.0.1:8765/v1
    api_key: key-sentinel-16bytes-min
    transport: chat_completions
`)
	writeHermesConfig(t, home, "config.json", `{
  "providers": {
    "w8ro.com": {
      "api": "http://127.0.0.1:8765/v1",
      "api_key": "key-sentinel-16bytes-min",
      "transport": "chat_completions"
    }
  }
}`)

	adapter := mustAdapter(t, home)
	failCoord := &coordinatorFailureStub{
		failPreCallback: true,
		removeErr:       errors.New("coordinator_connection_failed"),
	}

	res, err := adapter.Inspect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	plan, err := adapter.Plan(res, DesiredDisconnected)
	if err != nil {
		t.Fatal(err)
	}

	_, err = adapter.Apply(context.Background(), plan, failCoord)
	if err == nil {
		t.Fatal("expected error")
	}
	assertCode(t, err, CodeApplyUnavailable)
}

func TestHermesDisconnectPartialCallbackKeyRetention(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	writeHermesConfig(t, home, "config.yaml", `providers:
  w8ro.com:
    api: http://127.0.0.1:8765/v1
    api_key: key-sentinel-16bytes-min
    transport: chat_completions
`)
	writeHermesConfig(t, home, "config.json", `{
  "providers": {
    "w8ro.com": {
      "api": "http://127.0.0.1:8765/v1",
      "api_key": "key-sentinel-16bytes-min",
      "transport": "chat_completions"
    }
  }
}`)

	adapter := mustAdapter(t, home)
	// Inject failure on JSON rename during disconnect
	jsonPath := filepath.Join(home, ".hermes", "config.json")
	adapter.rename = func(oldpath, newpath string) error {
		if newpath == jsonPath {
			return errors.New("injected json rename failure")
		}
		return os.Rename(oldpath, newpath)
	}

	coord := &fakePlatformKeyCoordinator{
		adapter: adapter,
		key:     mustGatewayKey(t, "key-sentinel-16bytes-min"),
	}

	res, err := adapter.Inspect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	plan, err := adapter.Plan(res, DesiredDisconnected)
	if err != nil {
		t.Fatal(err)
	}

	_, err = adapter.Apply(context.Background(), plan, coord)
	if err == nil {
		t.Fatal("expected error on disconnect callback failure")
	}
	assertCode(t, err, CodeApplyPartialMutation)
	if coord.deleteAfterApply {
		t.Fatal("coordinator key was removed, but callback failed so key must be retained")
	}
}

func TestHermesDualConfigSelfHealingSecondCycle(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	// Simulate partially mutated state from a previous failure:
	// YAML is connected, JSON is still unconfigured / empty
	writeHermesConfig(t, home, "config.yaml", `providers:
  w8ro.com:
    api: http://127.0.0.1:8765/v1
    api_key: healing-key-456-16bytes
    transport: chat_completions
`)
	writeHermesConfig(t, home, "config.json", `{"providers": {}}`)

	adapter := mustAdapter(t, home)
	coord := &fakePlatformKeyCoordinator{
		adapter: adapter,
		key:     mustGatewayKey(t, "healing-key-456-16bytes"),
	}

	// Cycle 2: Inspect detects EndpointMisconfigured
	res, err := adapter.Inspect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	snap, ok := res.Snapshot()
	if !ok || snap.EndpointVisibility != EndpointMisconfigured {
		t.Fatalf("expected EndpointMisconfigured on partial state, got %v", snap.EndpointVisibility)
	}

	// Plan to connect
	plan, err := adapter.Plan(res, DesiredConnected)
	if err != nil {
		t.Fatal(err)
	}

	// Apply heals JSON
	applyRes, err := adapter.Apply(context.Background(), plan, coord)
	if err != nil {
		t.Fatalf("self-healing Apply failed: %v", err)
	}
	if applyRes.Status != ApplyChanged {
		t.Fatalf("expected ApplyChanged on self-healing, got %v", applyRes.Status)
	}
	if applyRes.EndpointVisibility != EndpointVisible {
		t.Fatalf("expected EndpointVisible after healing, got %v", applyRes.EndpointVisibility)
	}

	// Post-apply Inspect confirms healthy EndpointVisible
	postRes, err := adapter.Inspect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	postSnap, ok := postRes.Snapshot()
	if !ok || postSnap.EndpointVisibility != EndpointVisible {
		t.Fatalf("expected EndpointVisible on post-healing inspect, got %v", postSnap.EndpointVisibility)
	}
}

func TestHermesDualConfigSecurityAndReadBackFailures(t *testing.T) {
	t.Parallel()

	// Subtest 1: Intermediate security failure (syncDir failure)
	t.Run("intermediate_security_failure_yields_uncertain", func(t *testing.T) {
		home := t.TempDir()
		writeHermesConfig(t, home, "config.yaml", `providers: {}`)
		writeHermesConfig(t, home, "config.json", `{"providers": {}}`)

		adapter := mustAdapter(t, home)
		adapter.syncDir = func(dir string) error {
			return inspectError(CodeApplyUncertain)
		}

		coord := &fakePlatformKeyCoordinator{adapter: adapter}
		res, err := adapter.Inspect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		plan, err := adapter.Plan(res, DesiredConnected)
		if err != nil {
			t.Fatal(err)
		}

		_, err = adapter.Apply(context.Background(), plan, coord)
		assertCode(t, err, CodeApplyUncertain)
	})

	// Subtest 2: Intermediate stat I/O error yields CodeApplyUncertain
	t.Run("intermediate_stat_io_failure_yields_uncertain", func(t *testing.T) {
		home := t.TempDir()
		writeHermesConfig(t, home, "config.yaml", `providers: {}`)
		writeHermesConfig(t, home, "config.json", `{"providers": {}}`)

		adapter := mustAdapter(t, home)
		configDir := filepath.Join(home, ".hermes")
		jsonPath := filepath.Join(configDir, "config.json")

		adapter.intermediateCheck = func() {
			adapter.lstatFn = func(path string) (os.FileInfo, error) {
				if path == jsonPath {
					return nil, errors.New("simulated intermediate stat I/O failure")
				}
				return os.Lstat(path)
			}
		}

		coord := &fakePlatformKeyCoordinator{adapter: adapter}
		res, err := adapter.Inspect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		plan, err := adapter.Plan(res, DesiredConnected)
		if err != nil {
			t.Fatal(err)
		}

		_, err = adapter.Apply(context.Background(), plan, coord)
		assertCode(t, err, CodeApplyUncertain)
	})

	// Subtest 3: Intermediate target deterministic safety/missing yields CodeApplyPartialMutation
	t.Run("intermediate_target_safety_missing_yields_partial_mutation", func(t *testing.T) {
		// Case A: Intermediate missing target
		t.Run("missing_target", func(t *testing.T) {
			home := t.TempDir()
			writeHermesConfig(t, home, "config.yaml", `providers: {}`)
			writeHermesConfig(t, home, "config.json", `{"providers": {}}`)

			adapter := mustAdapter(t, home)
			configDir := filepath.Join(home, ".hermes")
			jsonPath := filepath.Join(configDir, "config.json")

			adapter.intermediateCheck = func() {
				if err := os.Remove(jsonPath); err != nil {
					t.Fatal(err)
				}
			}

			coord := &fakePlatformKeyCoordinator{adapter: adapter}
			res, err := adapter.Inspect(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			plan, err := adapter.Plan(res, DesiredConnected)
			if err != nil {
				t.Fatal(err)
			}

			_, err = adapter.Apply(context.Background(), plan, coord)
			assertCode(t, err, CodeApplyPartialMutation)
		})

		// Case B: Intermediate symlink target
		t.Run("symlink_target", func(t *testing.T) {
			home := t.TempDir()
			writeHermesConfig(t, home, "config.yaml", `providers: {}`)
			writeHermesConfig(t, home, "config.json", `{"providers": {}}`)

			adapter := mustAdapter(t, home)
			configDir := filepath.Join(home, ".hermes")
			yamlPath := filepath.Join(configDir, "config.yaml")
			jsonPath := filepath.Join(configDir, "config.json")

			adapter.intermediateCheck = func() {
				if err := os.Remove(jsonPath); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(yamlPath, jsonPath); err != nil {
					t.Fatal(err)
				}
			}

			coord := &fakePlatformKeyCoordinator{adapter: adapter}
			res, err := adapter.Inspect(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			plan, err := adapter.Plan(res, DesiredConnected)
			if err != nil {
				t.Fatal(err)
			}

			_, err = adapter.Apply(context.Background(), plan, coord)
			assertCode(t, err, CodeApplyPartialMutation)
		})

		// Case C: Intermediate mode violation
		t.Run("mode_violation", func(t *testing.T) {
			home := t.TempDir()
			writeHermesConfig(t, home, "config.yaml", `providers: {}`)
			writeHermesConfig(t, home, "config.json", `{"providers": {}}`)

			adapter := mustAdapter(t, home)
			configDir := filepath.Join(home, ".hermes")
			jsonPath := filepath.Join(configDir, "config.json")

			adapter.intermediateCheck = func() {
				if err := os.Chmod(jsonPath, 0o644); err != nil {
					t.Fatal(err)
				}
			}

			coord := &fakePlatformKeyCoordinator{adapter: adapter}
			res, err := adapter.Inspect(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			plan, err := adapter.Plan(res, DesiredConnected)
			if err != nil {
				t.Fatal(err)
			}

			_, err = adapter.Apply(context.Background(), plan, coord)
			assertCode(t, err, CodeApplyPartialMutation)
		})
	})

	// Subtest 4: Final target stat I/O error yields CodeApplyUncertain
	t.Run("final_target_stat_io_failure_yields_uncertain", func(t *testing.T) {
		home := t.TempDir()
		writeHermesConfig(t, home, "config.yaml", `providers: {}`)
		writeHermesConfig(t, home, "config.json", `{"providers": {}}`)

		adapter := mustAdapter(t, home)
		configDir := filepath.Join(home, ".hermes")
		yamlPath := filepath.Join(configDir, "config.yaml")

		adapter.beforeReadBack = func() {
			adapter.lstatFn = func(path string) (os.FileInfo, error) {
				if path == yamlPath {
					return nil, errors.New("simulated final target stat I/O failure")
				}
				return os.Lstat(path)
			}
		}

		coord := &fakePlatformKeyCoordinator{adapter: adapter}
		res, err := adapter.Inspect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		plan, err := adapter.Plan(res, DesiredConnected)
		if err != nil {
			t.Fatal(err)
		}

		_, err = adapter.Apply(context.Background(), plan, coord)
		assertCode(t, err, CodeApplyUncertain)
	})

	// Subtest 5: Final aggregate Inspect stat/read I/O error yields CodeApplyUncertain
	t.Run("final_aggregate_inspect_stat_read_io_error_yields_uncertain", func(t *testing.T) {
		home := t.TempDir()
		writeHermesConfig(t, home, "config.yaml", `providers: {}`)
		writeHermesConfig(t, home, "config.json", `{"providers": {}}`)

		adapter := mustAdapter(t, home)
		configDir := filepath.Join(home, ".hermes")
		yamlPath := filepath.Join(configDir, "config.yaml")

		adapter.afterMutatedVerify = func() {
			adapter.lstatFn = func(path string) (os.FileInfo, error) {
				if path == yamlPath {
					return nil, errors.New("simulated inspect stat/read I/O error")
				}
				return os.Lstat(path)
			}
		}

		coord := &fakePlatformKeyCoordinator{adapter: adapter}
		res, err := adapter.Inspect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		plan, err := adapter.Plan(res, DesiredConnected)
		if err != nil {
			t.Fatal(err)
		}

		_, err = adapter.Apply(context.Background(), plan, coord)
		assertCode(t, err, CodeApplyUncertain)
	})

	// Subtest 6: Final target safety violation yields CodeApplyVerificationFailed
	t.Run("final_target_safety_violation_yields_verification_failed", func(t *testing.T) {
		home := t.TempDir()
		writeHermesConfig(t, home, "config.yaml", `providers: {}`)
		writeHermesConfig(t, home, "config.json", `{"providers": {}}`)

		adapter := mustAdapter(t, home)
		configDir := filepath.Join(home, ".hermes")
		yamlPath := filepath.Join(configDir, "config.yaml")

		adapter.beforeReadBack = func() {
			if err := os.Chmod(yamlPath, 0o644); err != nil {
				t.Fatal(err)
			}
		}

		coord := &fakePlatformKeyCoordinator{adapter: adapter}
		res, err := adapter.Inspect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		plan, err := adapter.Plan(res, DesiredConnected)
		if err != nil {
			t.Fatal(err)
		}

		_, err = adapter.Apply(context.Background(), plan, coord)
		assertCode(t, err, CodeApplyVerificationFailed)
	})

	// Subtest 7: Candidate read-back digest mismatch produces CodeApplyVerificationFailed
	t.Run("read_back_candidate_digest_mismatch_yields_verification_failed", func(t *testing.T) {
		home := t.TempDir()
		writeHermesConfig(t, home, "config.yaml", `providers: {}`)
		writeHermesConfig(t, home, "config.json", `{"providers": {}}`)

		adapter := mustAdapter(t, home)
		configDir := filepath.Join(home, ".hermes")
		jsonPath := filepath.Join(configDir, "config.json")

		originalRename := os.Rename
		adapter.rename = func(oldpath, newpath string) error {
			err := originalRename(oldpath, newpath)
			if newpath == jsonPath {
				// Tamper with jsonPath content right after rename to cause hash mismatch
				if writeErr := os.WriteFile(jsonPath, []byte(`{"tampered": true}`), 0o600); writeErr != nil {
					t.Fatal(writeErr)
				}
			}
			return err
		}

		coord := &fakePlatformKeyCoordinator{adapter: adapter}
		res, err := adapter.Inspect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		plan, err := adapter.Plan(res, DesiredConnected)
		if err != nil {
			t.Fatal(err)
		}

		_, err = adapter.Apply(context.Background(), plan, coord)
		assertCode(t, err, CodeApplyVerificationFailed)
	})

	// Subtest 8: verifyCurrent distinguishes between Inspect I/O error and visibility mismatch
	t.Run("verify_current_distinguishes_io_error_from_visibility_mismatch", func(t *testing.T) {
		home := t.TempDir()
		configDir := filepath.Join(home, ".hermes")
		if err := os.MkdirAll(configDir, 0o700); err != nil {
			t.Fatal(err)
		}
		yamlPath := filepath.Join(configDir, "config.yaml")
		writeHermesConfig(t, home, "config.yaml", `providers: {}`)

		adapter := mustAdapter(t, home)

		// Case 1: Inspect encounters stat I/O error -> CodeApplyUncertain
		adapter.lstatFn = func(path string) (os.FileInfo, error) {
			if path == yamlPath {
				return nil, errors.New("simulated inspect stat error")
			}
			return os.Lstat(path)
		}
		for _, materialChanged := range []bool{false, true} {
			err := adapter.verifyCurrent(context.Background(), EndpointVisible, materialChanged)
			assertCode(t, err, CodeApplyUncertain)
		}

		// Case 2: Inspect succeeds, but visibility does not match desired want -> CodeApplyVerificationFailed
		adapter.lstatFn = nil
		err := adapter.verifyCurrent(context.Background(), EndpointVisible, true)
		assertCode(t, err, CodeApplyVerificationFailed)
	})
}

func TestHermesDualConfigCanonicalNearMiss(t *testing.T) {
	t.Parallel()

	// 1. Trailing slash in YAML baseURL
	t.Run("trailing_slash_in_yaml_yields_misconfigured", func(t *testing.T) {
		home := t.TempDir()
		writeHermesConfig(t, home, "config.yaml", `providers:
  w8ro.com:
    api: http://127.0.0.1:8765/v1/
    api_key: shared-key
    transport: chat_completions
`)
		writeHermesConfig(t, home, "config.json", `{
  "providers": {
    "w8ro.com": {
      "api": "http://127.0.0.1:8765/v1",
      "api_key": "shared-key",
      "transport": "chat_completions"
    }
  }
}`)
		adapter := mustAdapter(t, home)
		res, err := adapter.Inspect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		snap, ok := res.Snapshot()
		if !ok || snap.EndpointVisibility != EndpointMisconfigured {
			t.Fatalf("expected EndpointMisconfigured on trailing slash in YAML, got %+v", snap)
		}
	})

	// 2. Trailing slash in JSON baseURL
	t.Run("trailing_slash_in_json_yields_misconfigured", func(t *testing.T) {
		home := t.TempDir()
		writeHermesConfig(t, home, "config.yaml", `providers:
  w8ro.com:
    api: http://127.0.0.1:8765/v1
    api_key: shared-key
    transport: chat_completions
`)
		writeHermesConfig(t, home, "config.json", `{
  "providers": {
    "w8ro.com": {
      "api": "http://127.0.0.1:8765/v1/",
      "api_key": "shared-key",
      "transport": "chat_completions"
    }
  }
}`)
		adapter := mustAdapter(t, home)
		res, err := adapter.Inspect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		snap, ok := res.Snapshot()
		if !ok || snap.EndpointVisibility != EndpointMisconfigured {
			t.Fatalf("expected EndpointMisconfigured on trailing slash in JSON, got %+v", snap)
		}
	})

	// 3. Whitespace around baseURL
	t.Run("whitespace_in_base_url_yields_misconfigured", func(t *testing.T) {
		home := t.TempDir()
		writeHermesConfig(t, home, "config.yaml", `providers:
  w8ro.com:
    api: " http://127.0.0.1:8765/v1 "
    api_key: shared-key
    transport: chat_completions
`)
		writeHermesConfig(t, home, "config.json", `{
  "providers": {
    "w8ro.com": {
      "api": "http://127.0.0.1:8765/v1",
      "api_key": "shared-key",
      "transport": "chat_completions"
    }
  }
}`)
		adapter := mustAdapter(t, home)
		res, err := adapter.Inspect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		snap, ok := res.Snapshot()
		if !ok || snap.EndpointVisibility != EndpointMisconfigured {
			t.Fatalf("expected EndpointMisconfigured on whitespace in YAML baseURL, got %+v", snap)
		}
	})

	// 4. Whitespace around transport
	t.Run("whitespace_in_transport_yields_misconfigured", func(t *testing.T) {
		home := t.TempDir()
		writeHermesConfig(t, home, "config.yaml", `providers:
  w8ro.com:
    api: http://127.0.0.1:8765/v1
    api_key: shared-key
    transport: " chat_completions "
`)
		writeHermesConfig(t, home, "config.json", `{
  "providers": {
    "w8ro.com": {
      "api": "http://127.0.0.1:8765/v1",
      "api_key": "shared-key",
      "transport": "chat_completions"
    }
  }
}`)
		adapter := mustAdapter(t, home)
		res, err := adapter.Inspect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		snap, ok := res.Snapshot()
		if !ok || snap.EndpointVisibility != EndpointMisconfigured {
			t.Fatalf("expected EndpointMisconfigured on whitespace in transport, got %+v", snap)
		}
	})

	// 5. Single-config uses the same strict canonical visibility rule
	t.Run("single_config_uses_same_canonical_rule", func(t *testing.T) {
		home := t.TempDir()
		writeHermesConfig(t, home, "config.yaml", `providers:
  w8ro.com:
    api: "http://127.0.0.1:8765/v1/ "
    api_key: single-key
    transport: " chat_completions "
`)
		adapter := mustAdapter(t, home)
		res, err := adapter.Inspect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		snap, ok := res.Snapshot()
		if !ok || snap.EndpointVisibility != EndpointMisconfigured || snap.Dual {
			t.Fatalf("expected EndpointMisconfigured for single-config non-canonical entry, got %+v", snap)
		}
	})
}

func TestHermesPreKeyValidationIOFailuresAndNoPathLeakage(t *testing.T) {
	t.Parallel()

	t.Run("directory_lstat_io_failure_yields_unavailable_without_path_leak", func(t *testing.T) {
		home := t.TempDir()
		configDir := filepath.Join(home, ".hermes")
		writeHermesConfig(t, home, "config.yaml", `providers: {}`)
		writeHermesConfig(t, home, "config.json", `{"providers": {}}`)

		adapter := mustAdapter(t, home)
		coord := &fakePlatformKeyCoordinator{adapter: adapter}
		res, err := adapter.Inspect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		plan, err := adapter.Plan(res, DesiredConnected)
		if err != nil {
			t.Fatal(err)
		}

		// Inject directory stat I/O failure during prevalidateApplySource (after currentSource check passes)
		adapter.beforePrevalidation = func() {
			adapter.lstatFn = func(path string) (os.FileInfo, error) {
				if path == configDir {
					return nil, errors.New("simulated directory stat io error")
				}
				return os.Lstat(path)
			}
		}

		_, err = adapter.Apply(context.Background(), plan, coord)
		assertCode(t, err, CodeApplyUnavailable)

		errMsg := err.Error()
		if strings.Contains(errMsg, home) {
			t.Fatalf("error leaked home directory: %q", errMsg)
		}
		if strings.Contains(errMsg, "config.yaml") || strings.Contains(errMsg, "config.json") {
			t.Fatalf("error leaked file path: %q", errMsg)
		}
		var pathErr *os.PathError
		if errors.As(err, &pathErr) {
			t.Fatalf("raw os.PathError leaked: %v", err)
		}

		coord.mu.Lock()
		calls := coord.withCalls + coord.generateCalls + coord.removeCalls
		coord.mu.Unlock()
		if calls != 0 {
			t.Fatalf("coordinator called %d times on prevalidation failure, expected 0", calls)
		}
	})

	t.Run("target_stat_io_failure_yields_unavailable_without_path_leak", func(t *testing.T) {
		home := t.TempDir()
		configDir := filepath.Join(home, ".hermes")
		writeHermesConfig(t, home, "config.yaml", `providers: {}`)
		writeHermesConfig(t, home, "config.json", `{"providers": {}}`)

		adapter := mustAdapter(t, home)
		yamlPath := filepath.Join(configDir, "config.yaml")
		coord := &fakePlatformKeyCoordinator{adapter: adapter}
		res, err := adapter.Inspect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		plan, err := adapter.Plan(res, DesiredConnected)
		if err != nil {
			t.Fatal(err)
		}

		// Inject target stat I/O failure during prevalidateApplySource
		adapter.beforePrevalidation = func() {
			adapter.lstatFn = func(path string) (os.FileInfo, error) {
				if path == yamlPath {
					return nil, errors.New("simulated target stat io error")
				}
				return os.Lstat(path)
			}
		}

		_, err = adapter.Apply(context.Background(), plan, coord)
		assertCode(t, err, CodeApplyUnavailable)

		errMsg := err.Error()
		if strings.Contains(errMsg, home) {
			t.Fatalf("error leaked home directory: %q", errMsg)
		}
		if strings.Contains(errMsg, "config.yaml") || strings.Contains(errMsg, "config.json") {
			t.Fatalf("error leaked file path: %q", errMsg)
		}
		var pathErr *os.PathError
		if errors.As(err, &pathErr) {
			t.Fatalf("raw os.PathError leaked: %v", err)
		}

		coord.mu.Lock()
		calls := coord.withCalls + coord.generateCalls + coord.removeCalls
		coord.mu.Unlock()
		if calls != 0 {
			t.Fatalf("coordinator called %d times on prevalidation failure, expected 0", calls)
		}
	})

	t.Run("target_file_toctou_symlink_yields_unavailable_without_path_leak", func(t *testing.T) {
		home := t.TempDir()
		configDir := filepath.Join(home, ".hermes")
		writeHermesConfig(t, home, "config.yaml", `providers: {}`)
		writeHermesConfig(t, home, "config.json", `{"providers": {}}`)

		adapter := mustAdapter(t, home)
		coord := &fakePlatformKeyCoordinator{adapter: adapter}
		res, err := adapter.Inspect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		plan, err := adapter.Plan(res, DesiredConnected)
		if err != nil {
			t.Fatal(err)
		}

		// Replace config.yaml with symlink during beforePrevalidation hook
		yamlPath := filepath.Join(configDir, "config.yaml")
		adapter.beforePrevalidation = func() {
			if removeErr := os.Remove(yamlPath); removeErr != nil {
				t.Fatal(removeErr)
			}
			if symlinkErr := os.Symlink(filepath.Join(configDir, "config.json"), yamlPath); symlinkErr != nil {
				t.Fatal(symlinkErr)
			}
		}

		_, err = adapter.Apply(context.Background(), plan, coord)
		assertCode(t, err, CodeApplyUnavailable)

		errMsg := err.Error()
		if strings.Contains(errMsg, home) {
			t.Fatalf("error leaked home directory: %q", errMsg)
		}
		if strings.Contains(errMsg, "config.yaml") || strings.Contains(errMsg, "config.json") {
			t.Fatalf("error leaked file path: %q", errMsg)
		}
		var pathErr *os.PathError
		if errors.As(err, &pathErr) {
			t.Fatalf("raw os.PathError leaked: %v", err)
		}

		coord.mu.Lock()
		calls := coord.withCalls + coord.generateCalls + coord.removeCalls
		coord.mu.Unlock()
		if calls != 0 {
			t.Fatalf("coordinator called %d times on prevalidation failure, expected 0", calls)
		}
	})

	t.Run("target_file_toctou_mode_violation_yields_unavailable_without_path_leak", func(t *testing.T) {
		home := t.TempDir()
		configDir := filepath.Join(home, ".hermes")
		writeHermesConfig(t, home, "config.yaml", `providers: {}`)
		writeHermesConfig(t, home, "config.json", `{"providers": {}}`)

		adapter := mustAdapter(t, home)
		coord := &fakePlatformKeyCoordinator{adapter: adapter}
		res, err := adapter.Inspect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		plan, err := adapter.Plan(res, DesiredConnected)
		if err != nil {
			t.Fatal(err)
		}

		yamlPath := filepath.Join(configDir, "config.yaml")
		adapter.beforePrevalidation = func() {
			if chmodErr := os.Chmod(yamlPath, 0o644); chmodErr != nil {
				t.Fatal(chmodErr)
			}
		}

		_, err = adapter.Apply(context.Background(), plan, coord)
		assertCode(t, err, CodeApplyStale)

		errMsg := err.Error()
		if strings.Contains(errMsg, home) {
			t.Fatalf("error leaked home directory: %q", errMsg)
		}
		if strings.Contains(errMsg, "config.yaml") || strings.Contains(errMsg, "config.json") {
			t.Fatalf("error leaked file path: %q", errMsg)
		}
		var pathErr *os.PathError
		if errors.As(err, &pathErr) {
			t.Fatalf("raw os.PathError leaked: %v", err)
		}

		coord.mu.Lock()
		calls := coord.withCalls + coord.generateCalls + coord.removeCalls
		coord.mu.Unlock()
		if calls != 0 {
			t.Fatalf("coordinator called %d times on prevalidation failure, expected 0", calls)
		}
	})
}

func TestHermesConcurrentInspectClosedOutcomes(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	configDir := filepath.Join(home, ".hermes")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}

	adapter := mustAdapter(t, home)

	yamlPath := filepath.Join(configDir, "config.yaml")
	jsonPath := filepath.Join(configDir, "config.json")

	dualVisibleYAML := []byte("providers:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n    api_key: shared-key\n    transport: chat_completions\n")
	dualVisibleJSON := []byte("{\n  \"providers\": {\n    \"w8ro.com\": {\n      \"api\": \"http://127.0.0.1:8765/v1\",\n      \"api_key\": \"shared-key\",\n      \"transport\": \"chat_completions\"\n    }\n  }\n}")

	dualMisconfigYAML := []byte("providers:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n    api_key: key-A\n    transport: chat_completions\n")
	dualMisconfigJSON := []byte("{\n  \"providers\": {\n    \"w8ro.com\": {\n      \"api\": \"http://127.0.0.1:8765/v1\",\n      \"api_key\": \"key-B\",\n      \"transport\": \"chat_completions\"\n    }\n  }\n}")

	singleYAML := []byte("providers:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n    api_key: yaml-only-key\n    transport: chat_completions\n")
	singleJSON := []byte("{\n  \"providers\": {\n    \"w8ro.com\": {\n      \"api\": \"http://127.0.0.1:8765/v1\",\n      \"api_key\": \"json-only-key\",\n      \"transport\": \"chat_completions\"\n    }\n  }\n}")

	if err := os.WriteFile(yamlPath, dualVisibleYAML, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(jsonPath, dualVisibleJSON, 0o600); err != nil {
		t.Fatal(err)
	}

	var tempCounter atomic.Int64
	atomicWrite := func(path string, content []byte) error {
		tmp := fmt.Sprintf("%s.tmp.%d", path, tempCounter.Add(1))
		if err := os.WriteFile(tmp, content, 0o600); err != nil {
			return err
		}
		return os.Rename(tmp, path)
	}

	atomicRemove := func(path string) error {
		err := os.Remove(path)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}

	transitions := []struct {
		name  string
		apply func() error
	}{
		{
			name: "dual_misconfigured",
			apply: func() error {
				if err := atomicWrite(yamlPath, dualMisconfigYAML); err != nil {
					return err
				}
				return atomicWrite(jsonPath, dualMisconfigJSON)
			},
		},
		{
			name: "single_yaml",
			apply: func() error {
				if err := atomicWrite(yamlPath, singleYAML); err != nil {
					return err
				}
				return atomicRemove(jsonPath)
			},
		},
		{
			name: "single_json",
			apply: func() error {
				if err := atomicRemove(yamlPath); err != nil {
					return err
				}
				return atomicWrite(jsonPath, singleJSON)
			},
		},
		{
			name: "both_absent",
			apply: func() error {
				if err := atomicRemove(yamlPath); err != nil {
					return err
				}
				return atomicRemove(jsonPath)
			},
		},
		{
			name: "dual_visible",
			apply: func() error {
				if err := atomicWrite(yamlPath, dualVisibleYAML); err != nil {
					return err
				}
				return atomicWrite(jsonPath, dualVisibleJSON)
			},
		},
	}

	const goroutines = 20
	const inspectsPerRound = 5
	totalRounds := len(transitions)
	expectedTotalObservations := int64(goroutines * inspectsPerRound * totalRounds)

	type roundBarrier struct {
		readyChan  chan struct{}
		startRound chan struct{}
		ackChan    chan error
	}

	rounds := make([]roundBarrier, totalRounds)
	for i := range rounds {
		rounds[i] = roundBarrier{
			readyChan:  make(chan struct{}, goroutines),
			startRound: make(chan struct{}),
			ackChan:    make(chan error, goroutines),
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var wg sync.WaitGroup

	var mutatorMu sync.Mutex
	var mutatorErrs []error
	recordMutatorErr := func(err error) {
		mutatorMu.Lock()
		defer mutatorMu.Unlock()
		mutatorErrs = append(mutatorErrs, err)
	}

	var readerMu sync.Mutex
	var readerErrs []error
	recordReaderErr := func(err error) {
		readerMu.Lock()
		defer readerMu.Unlock()
		readerErrs = append(readerErrs, err)
	}

	var transitionCounter atomic.Int64
	var observedVisible, observedMisconfigured, observedAbsent atomic.Int64
	var observedUnavailableErrors atomic.Int64

	wg.Add(1)
	go func() {
		defer wg.Done()
		for r := 0; r < totalRounds; r++ {
			rb := rounds[r]

			// Stage 1: Reader readiness barrier - wait for all readers to arrive
			for i := 0; i < goroutines; i++ {
				select {
				case <-ctx.Done():
					return
				case <-rb.readyChan:
				}
			}

			// Stage 2: Mutator state transition
			if err := transitions[r].apply(); err != nil {
				recordMutatorErr(fmt.Errorf("transition %s failed: %w", transitions[r].name, err))
				cancel()
				return
			}
			transitionCounter.Add(1)

			// Stage 3: Release readers for concurrent observation
			close(rb.startRound)

			// Stage 4: Wait for observation acks from all readers
			for i := 0; i < goroutines; i++ {
				select {
				case <-ctx.Done():
					return
				case err := <-rb.ackChan:
					if err != nil {
						recordReaderErr(err)
						cancel()
						return
					}
				}
			}
		}
	}()

	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for r := 0; r < totalRounds; r++ {
				rb := rounds[r]

				// Stage 1: Signal reader readiness
				select {
				case <-ctx.Done():
					return
				case rb.readyChan <- struct{}{}:
				}

				// Wait for mutator state transition
				select {
				case <-ctx.Done():
					return
				case <-rb.startRound:
				}

				// Stage 3: Reader observation
				var observationErr error
				for k := 0; k < inspectsPerRound; k++ {
					res, err := adapter.Inspect(ctx)
					if err != nil {
						if ctx.Err() != nil {
							return
						}
						var hErr *Error
						if !errors.As(err, &hErr) {
							observationErr = fmt.Errorf("unexpected raw non-typed error during concurrent Inspect: %T: %v", err, err)
							break
						}
						switch hErr.Code() {
						case CodeUnavailable:
							observedUnavailableErrors.Add(1)
						default:
							observationErr = fmt.Errorf("unexpected error code in closed set: %v", hErr.Code())
							break
						}
						if strings.Contains(hErr.Error(), home) {
							observationErr = fmt.Errorf("error leaked path: %v", hErr.Error())
							break
						}
						continue
					}

					if res.IsAbsent() {
						observedAbsent.Add(1)
						continue
					}

					snap, ok := res.Snapshot()
					if !ok {
						observationErr = fmt.Errorf("non-absent InspectResult missing snapshot: %+v", res)
						break
					}

					switch snap.EndpointVisibility {
					case EndpointVisible:
						observedVisible.Add(1)
					case EndpointMisconfigured:
						observedMisconfigured.Add(1)
					case EndpointAbsent:
						observedAbsent.Add(1)
					default:
						observationErr = fmt.Errorf("unexpected EndpointVisibility in closed set: %v", snap.EndpointVisibility)
					}
					if observationErr != nil {
						break
					}
				}

				// Stage 4: Ack observation to mutator
				select {
				case <-ctx.Done():
					return
				case rb.ackChan <- observationErr:
				}
				if observationErr != nil {
					return
				}
			}
		}()
	}

	// Wait for mutator and all readers to join on all execution paths
	wg.Wait()

	// 1. Verify mutator encountered zero filesystem errors
	mutatorMu.Lock()
	mErrs := append([]error(nil), mutatorErrs...)
	mutatorMu.Unlock()
	if len(mErrs) > 0 {
		t.Fatalf("mutator encountered filesystem errors: %v", mErrs)
	}

	// 2. Verify all readers completed without error
	readerMu.Lock()
	rErrs := append([]error(nil), readerErrs...)
	readerMu.Unlock()
	if len(rErrs) > 0 {
		t.Fatalf("concurrent Inspect violation: %v", rErrs[0])
	}

	// 3. Verify total observations match expected count
	totalObserved := observedVisible.Load() + observedMisconfigured.Load() + observedAbsent.Load() + observedUnavailableErrors.Load()
	if totalObserved != expectedTotalObservations {
		t.Fatalf("expected %d total observations, got %d", expectedTotalObservations, totalObserved)
	}

	// 4. Verify at least two real state transitions occurred
	if transitionsObserved := transitionCounter.Load(); transitionsObserved < 2 {
		t.Fatalf("expected at least 2 state transitions, got %d", transitionsObserved)
	}

	// 5. Verify at least two distinct closed-set outcomes were observed across transitions
	distinctOutcomes := 0
	if observedVisible.Load() > 0 {
		distinctOutcomes++
	}
	if observedMisconfigured.Load() > 0 {
		distinctOutcomes++
	}
	if observedAbsent.Load() > 0 {
		distinctOutcomes++
	}
	if observedUnavailableErrors.Load() > 0 {
		distinctOutcomes++
	}

	if distinctOutcomes < 2 {
		t.Fatalf("expected at least 2 distinct concurrent outcomes across transitions, got %d (visible=%d, misconfigured=%d, absent=%d, unavailable=%d)",
			distinctOutcomes, observedVisible.Load(), observedMisconfigured.Load(), observedAbsent.Load(), observedUnavailableErrors.Load())
	}
}

func TestDualConfigAbsentRemovePreservesConfigMetadata(t *testing.T) {
	for _, modes := range [][2]os.FileMode{{0o644, 0o600}, {0o600, 0o644}, {0o644, 0o644}} {
		for _, hasKey := range []bool{false, true} {
			t.Run(fmt.Sprintf("yaml_%o_json_%o_key_%t", modes[0], modes[1], hasKey), func(t *testing.T) {
				home := t.TempDir()
				paths := []string{writeHermesConfig(t, home, "config.yaml", "# SENTINEL_FOREIGN_YAML\nproviders: {}\n"), writeHermesConfig(t, home, "config.json", `{ "providers": {}, "foreign": "SENTINEL_FOREIGN_JSON" }`+"\n")}
				stamp := time.Unix(1234567890, 0)
				for i, path := range paths {
					if err := os.Chmod(path, modes[i]); err != nil {
						t.Fatal(err)
					}
					if err := os.Chtimes(path, stamp, stamp); err != nil {
						t.Fatal(err)
					}
				}
				adapter, coordinator, entropy, renames := applyPrevalidationFixture(t, home)
				if !hasKey {
					coordinator.key.Dispose()
					coordinator.key = nil
				}
				plan := mustPlanFromCurrent(t, adapter, DesiredDisconnected)
				if plan.Disposition != PlanNoOp || plan.View().MakeConfigPrivate {
					t.Fatal("absent remove promises a config change")
				}
				directory := filepath.Dir(paths[0])
				if err := os.Chtimes(directory, stamp, stamp); err != nil {
					t.Fatal(err)
				}
				directoryBefore, err := os.Stat(directory)
				if err != nil {
					t.Fatal(err)
				}
				before := make([]os.FileInfo, len(paths))
				content := make([][]byte, len(paths))
				for i, path := range paths {
					before[i], err = os.Stat(path)
					if err != nil {
						t.Fatal(err)
					}
					content[i] = mustReadFile(t, path)
				}
				staged, renameAdmission := 0, 0
				adapter.syncFile = func(*os.File) error { staged++; return errors.New("unexpected_temp_sync") }
				adapter.beforeRename = func() { renameAdmission++ }
				result, err := adapter.Apply(context.Background(), plan, coordinator)
				if err != nil {
					t.Fatal(err)
				}
				wantStatus, wantKey := ApplyNoOp, PlatformKeyUnchanged
				if hasKey {
					wantStatus, wantKey = ApplyChanged, PlatformKeyRemoved
				}
				if result.Status != wantStatus || result.PlatformKeyAction != wantKey || result.EndpointVisibility != EndpointAbsent || coordinator.removeCalls != 1 || coordinator.withCalls != 0 || coordinator.generateCalls != 0 || entropy.reads != 0 {
					t.Fatalf("absent remove result/callbacks: %+v", result)
				}
				if coordinator.key != nil || hasKey && !coordinator.deleteAfterApply {
					t.Fatal("key removal lifecycle changed")
				}
				if staged != 0 || renameAdmission != 0 || *renames != 0 {
					t.Fatal("absent remove entered config staging")
				}
				for i, path := range paths {
					after, err := os.Stat(path)
					if err != nil {
						t.Fatal(err)
					}
					if !os.SameFile(before[i], after) || before[i].Mode() != after.Mode() || !before[i].ModTime().Equal(after.ModTime()) || !bytes.Equal(content[i], mustReadFile(t, path)) {
						t.Fatal("absent remove changed config bytes or metadata")
					}
				}
				directoryAfter, err := os.Stat(directory)
				if err != nil {
					t.Fatal(err)
				}
				if !directoryBefore.ModTime().Equal(directoryAfter.ModTime()) {
					t.Fatal("absent remove created or removed a directory entry")
				}
				assertNoOwnedTempFiles(t, directory)
			})
		}
	}
}
