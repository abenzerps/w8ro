package opencode

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
)

func inspectList(t *testing.T, port *platformPort, c *coordinatorStub, want app.PlatformModelListStatus, visibility app.PlatformEndpointVisibility) {
	t.Helper()
	v, err := port.InspectModelList(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	if v.View().ModelList != want || v.View().EndpointVisibility != visibility || v.View().ModelListReason != "" {
		t.Fatalf("inspection=%+v", v.View())
	}
	if err := v.View().Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestModelSynchronizationRetainsUnavailableListAndUpdatesFreshProjection(t *testing.T) {
	port, resolver, c := fixture(t)
	inspectList(t, port, c, app.PlatformModelListNotConnected, app.PlatformEndpointAbsent)
	reconcile(t, port, c, app.PlatformDesiredConnected)
	path := filepath.Join(port.directory, "opencode.jsonc")
	inspectList(t, port, c, app.PlatformModelListCurrent, app.PlatformEndpointVisible)
	original := readFixture(t, path)
	info, _ := os.Stat(path)
	if status, err := port.SynchronizeModelList(context.Background(), c); err != nil || status != app.PlatformModelListCurrent {
		t.Fatal("current sync failed")
	}
	noOpInfo, _ := os.Stat(path)
	if !info.ModTime().Equal(noOpInfo.ModTime()) || !bytes.Equal(original, readFixture(t, path)) {
		t.Fatal("current sync wrote")
	}
	for _, condition := range []string{"unavailable", "empty", "error", "guard"} {
		resolver.err = nil
		resolver.snapshot = ModelSnapshot{Available: true, Models: []ModelDescriptor{{ID: "SENTINEL_NEW_MODEL", Name: "New"}}}
		switch condition {
		case "unavailable":
			resolver.snapshot.Available = false
		case "empty":
			resolver.snapshot.Models = nil
		case "error":
			resolver.err = errors.New("SENTINEL_RESOLVER_FAILURE")
		case "guard":
			resolver.snapshot.ModelSyncUnavailable = true
		}
		inspectList(t, port, c, app.PlatformModelListUnavailable, app.PlatformEndpointVisible)
		if status, err := port.SynchronizeModelList(context.Background(), c); err != nil || status != app.PlatformModelListUnavailable {
			t.Fatal("unavailable sync failed")
		}
		if !bytes.Equal(original, readFixture(t, path)) {
			t.Fatal("unavailable list changed")
		}
	}
	resolver.err = nil
	contextLimit, _ := NewTokenLimit(200000)
	outputLimit, _ := NewTokenLimit(32000)
	resolver.snapshot = ModelSnapshot{Available: true, Models: []ModelDescriptor{{ID: "SENTINEL_SECOND", Name: "Second", ContextWindow: contextLimit, OutputTokenLimit: outputLimit}, {ID: "SENTINEL_FIRST", Name: ""}}}
	inspectList(t, port, c, app.PlatformModelListPending, app.PlatformEndpointVisible)
	if status, err := port.SynchronizeModelList(context.Background(), c); err != nil || status != app.PlatformModelListCurrent {
		t.Fatal("pending sync failed")
	}
	inspectList(t, port, c, app.PlatformModelListCurrent, app.PlatformEndpointVisible)
	after := readFixture(t, path)
	if bytes.Index(after, []byte("SENTINEL_SECOND")) > bytes.Index(after, []byte("SENTINEL_FIRST")) {
		t.Fatal("presentation order changed")
	}
	var document struct {
		Providers map[string]struct {
			Models map[string]struct {
				Name  string
				Limit map[string]uint64
			}
		}
	}
	if err := json.Unmarshal(after, &document); err != nil {
		t.Fatal(err)
	}
	models := document.Providers[CustomEndpointName].Models
	if len(models["SENTINEL_FIRST"].Limit) != 0 || models["SENTINEL_FIRST"].Name != "SENTINEL_FIRST" || models["SENTINEL_SECOND"].Limit["context"] != 200000 || models["SENTINEL_SECOND"].Limit["output"] != 32000 {
		t.Fatal("limit presence or name fallback lost")
	}
	// Fresh non-empty shrink is allowed; fresh empty projection is not.
	resolver.snapshot.Models = resolver.snapshot.Models[:1]
	if status, err := port.SynchronizeModelList(context.Background(), c); err != nil || status != app.PlatformModelListCurrent {
		t.Fatal("shrink failed")
	}
	if bytes.Contains(readFixture(t, path), []byte("SENTINEL_FIRST")) {
		t.Fatal("fresh shrink retained removed model")
	}
}

func TestAutomaticHealthIsStrictAndManualRepairRestoresOnlyOwnedEntry(t *testing.T) {
	for _, test := range []struct{ name, old, new string }{
		{"wrong_endpoint", "http://127.0.0.1:8765/v1", "http://127.0.0.1:9999/v1"},
		{"wrong_key", sentinelKey, "SENTINEL_WRONG_KEY"},
		{"env_key", sentinelKey, "{env:SENTINEL_KEY}"},
		{"file_key", sentinelKey, "{file:SENTINEL_FILE}"},
		{"extra_provider", `"name":"w8ro.com"`, `"unexpected":true,"name":"w8ro.com"`},
		{"missing_package", `"package":"@opencode/ai/providers/openai-compatible",`, ""},
		{"wrong_timeout", `"headerTimeout":3900000`, `"headerTimeout":1`},
		{"duplicate_setting", `"chunkTimeout":3900000`, `"chunkTimeout":3900000,"chunkTimeout":3900000`},
		{"missing_model_name", `"name":"Sentinel model",`, ""},
		{"wrong_capability", `"tools":true`, `"tools":false`},
		{"duplicate_input", `"input":["text"]`, `"input":["text"],"input":null`},
		{"scalar_input", `"input":["text"]`, `"input":"text"`},
		{"empty_input", `"input":["text"]`, `"input":[]`},
		{"reordered_input", `"input":["text"]`, `"input":["image","text"]`},
		{"unknown_input", `"input":["text"]`, `"input":["text","pdf"]`},
		{"extra_limit", `"limit":{}`, `"limit":{"unknown":1}`},
		{"missing_limit", `,"limit":{}`, ""},
		{"zero_limit", `"limit":{}`, `"limit":{"output":0}`},
		{"overflow_limit", `"limit":{}`, `"limit":{"context":9007199254740992}`},
		{"noninteger_limit", `"limit":{}`, `"limit":{"output":1.5}`},
		{"empty_models", `"SENTINEL_MODEL":{"name":"Sentinel model","capabilities":{"tools":true,"input":["text"],"output":["text"],"reasoning":{"supported":false}},"limit":{}}`, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			port, _, c := fixture(t)
			writeFixture(t, port, "opencode.jsonc", foreignConfig, 0o600)
			reconcile(t, port, c, app.PlatformDesiredConnected)
			path := filepath.Join(port.directory, "opencode.jsonc")
			raw := readFixture(t, path)
			if !bytes.Contains(raw, []byte(test.old)) {
				t.Fatal("mutation marker absent")
			}
			mutated := bytes.Replace(raw, []byte(test.old), []byte(test.new), 1)
			if err := os.WriteFile(path, mutated, 0o600); err != nil {
				t.Fatal(err)
			}
			v, err := port.InspectModelList(context.Background(), c)
			if err != nil || v.View().ModelList != app.PlatformModelListBlocked {
				t.Fatal("malformed owned entry not blocked")
			}
			if status, err := port.SynchronizeModelList(context.Background(), c); status != app.PlatformModelListBlocked || err == nil {
				t.Fatal("blocked sync did not fail")
			}
			if !bytes.Equal(mutated, readFixture(t, path)) {
				t.Fatal("automatic repair changed blocked file")
			}
			reconcile(t, port, c, app.PlatformDesiredConnected)
			inspectList(t, port, c, app.PlatformModelListCurrent, app.PlatformEndpointVisible)
			if !bytes.Equal(raw, readFixture(t, path)) {
				t.Fatal("manual repair changed foreign bytes")
			}
		})
	}
}

func TestModelSynchronizationRequiresCanonicalInputAndRepairRewritesLegacy(t *testing.T) {
	const textInput = `,"input":["text"]`
	const imageInput = `,"input":["text","image"]`
	for _, test := range []struct {
		name, retained, expected string
		image                    bool
		legacy                   bool
	}{
		{"missing_input", "", textInput, false, true},
		{"null_input", `,"input":null`, imageInput, true, true},
		{"explicit_text_to_image", textInput, imageInput, true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			port, resolver, c := fixture(t)
			writeFixture(t, port, "opencode.jsonc", foreignConfig, 0o600)
			reconcile(t, port, c, app.PlatformDesiredConnected)
			path := filepath.Join(port.directory, "opencode.jsonc")
			original := readFixture(t, path)
			if bytes.Count(original, []byte(textInput)) != 1 {
				t.Fatal("expected one explicit text input")
			}
			retained := bytes.Replace(original, []byte(textInput), []byte(test.retained), 1)
			if err := os.WriteFile(path, retained, 0o600); err != nil {
				t.Fatal(err)
			}
			resolver.snapshot.Models[0].ImageInput = test.image
			expected := bytes.Replace(original, []byte(textInput), []byte(test.expected), 1)
			if test.legacy {
				saved := resolver.snapshot
				resolver.snapshot = ModelSnapshot{}
				inspected, err := port.Inspect(t.Context())
				if err != nil || inspected.View().EndpointVisibility != app.PlatformEndpointMisconfigured {
					t.Fatalf("unavailable inspect=%v err=%v", inspected, err)
				}
				resolver.snapshot = saved
				inspected, err = port.Inspect(t.Context())
				if err != nil || inspected.View().EndpointVisibility != app.PlatformEndpointMisconfigured {
					t.Fatalf("fresh inspect=%v err=%v", inspected, err)
				}
				v, err := port.InspectModelList(t.Context(), c)
				if err != nil {
					t.Fatal(err)
				}
				if view := v.View(); view.ModelList != app.PlatformModelListBlocked || view.EndpointVisibility != app.PlatformEndpointMisconfigured || view.ConnectionIssue != app.PlatformIssueConfigInvalid {
					t.Fatalf("legacy input inspection=%+v", view)
				}
				if status, err := port.SynchronizeModelList(t.Context(), c); status != app.PlatformModelListBlocked || err == nil {
					t.Fatalf("legacy sync status=%s err=%v", status, err)
				}
				if !bytes.Equal(readFixture(t, path), retained) {
					t.Fatal("blocked synchronization modified config")
				}
				result := reconcile(t, port, c, app.PlatformDesiredConnected)
				if result.Status != app.PlatformApplyChanged || result.EndpointVisibility != app.PlatformEndpointVisible {
					t.Fatalf("repair result=%+v", result)
				}
				if !bytes.Equal(readFixture(t, path), expected) {
					t.Fatal("manual repair did not write canonical model input")
				}
				inspected, err = port.Inspect(t.Context())
				if err != nil || inspected.View().EndpointVisibility != app.PlatformEndpointVisible {
					t.Fatalf("repaired inspect=%v err=%v", inspected, err)
				}
			} else {
				inspectList(t, port, c, app.PlatformModelListPending, app.PlatformEndpointVisible)
				if status, err := port.SynchronizeModelList(t.Context(), c); err != nil || status != app.PlatformModelListCurrent {
					t.Fatalf("sync status=%s err=%v", status, err)
				}
				if !bytes.Equal(readFixture(t, path), expected) {
					t.Fatal("synchronization changed bytes outside the model input")
				}
			}
			stamp := time.Unix(1500000000, 0)
			if err := os.Chtimes(path, stamp, stamp); err != nil {
				t.Fatal(err)
			}
			inspectList(t, port, c, app.PlatformModelListCurrent, app.PlatformEndpointVisible)
			if status, err := port.SynchronizeModelList(t.Context(), c); err != nil || status != app.PlatformModelListCurrent {
				t.Fatalf("repeated sync status=%s err=%v", status, err)
			}
			info, err := os.Stat(path)
			if err != nil || !info.ModTime().Equal(stamp) || !bytes.Equal(readFixture(t, path), expected) {
				t.Fatal("repeated synchronization wrote config")
			}
		})
	}
}

func TestModelSyncBlocksWideModeAndMissingCredentialWithoutGenerating(t *testing.T) {
	for _, condition := range []string{"wide_file", "missing_key", "unsafe_directory"} {
		t.Run(condition, func(t *testing.T) {
			port, _, c := fixture(t)
			reconcile(t, port, c, app.PlatformDesiredConnected)
			path := filepath.Join(port.directory, "opencode.jsonc")
			switch condition {
			case "wide_file":
				if err := os.Chmod(path, 0o644); err != nil {
					t.Fatal(err)
				}
			case "missing_key":
				c.key.Dispose()
				c.key = nil
			case "unsafe_directory":
				if err := os.Chmod(port.directory, 0o777); err != nil {
					t.Fatal(err)
				}
			}
			before := readFixture(t, path)
			v, err := port.InspectModelList(context.Background(), c)
			if err != nil || v.View().ModelList != app.PlatformModelListBlocked {
				t.Fatal("unhealthy connection not blocked")
			}
			if _, err := port.SynchronizeModelList(context.Background(), c); err == nil {
				t.Fatal("unhealthy sync allowed")
			}
			if !bytes.Equal(before, readFixture(t, path)) {
				t.Fatal("blocked sync wrote")
			}
			if condition == "wide_file" {
				reconcile(t, port, c, app.PlatformDesiredConnected)
				inspectList(t, port, c, app.PlatformModelListCurrent, app.PlatformEndpointVisible)
			}
		})
	}
}

func TestTokenLimitsRejectInvalidValuesAndProjectionIsOptional(t *testing.T) {
	for _, value := range []uint64{0, maxSafeTokens + 1, ^uint64(0)} {
		if _, err := NewTokenLimit(value); err == nil {
			t.Fatal("invalid limit accepted")
		}
	}
	if (TokenLimit{value: 1}).Validate() == nil {
		t.Fatal("inconsistent presence accepted")
	}
	for _, limit := range []TokenLimit{{}, {value: 1, present: true}, {value: maxSafeTokens, present: true}} {
		for _, field := range []string{"context", "output"} {
			model := ModelDescriptor{ID: "SENTINEL_MODEL", Name: "Sentinel"}
			if field == "context" {
				model.ContextWindow = limit
			} else {
				model.OutputTokenLimit = limit
			}
			raw, err := canonicalProvider([]byte(sentinelKey), []ModelDescriptor{model}, "http://127.0.0.1:8765/v1")
			if err != nil {
				t.Fatal(err)
			}
			var projected struct {
				Models map[string]struct{ Limit map[string]uint64 }
			}
			if err := json.Unmarshal(raw, &projected); err != nil {
				t.Fatal(err)
			}
			_, present := projected.Models["SENTINEL_MODEL"].Limit[field]
			if present != limit.present {
				t.Fatal("optional limit presence lost")
			}
		}
	}
	port, resolver, _ := fixture(t)
	resolver.snapshot.Models[0].OutputTokenLimit = TokenLimit{present: true}
	_, err := port.Inspect(context.Background())
	assertCode(t, err, "opencode_inspect_invalid")
}

func TestModelListInspectSeparatesSecondReadFailureFromSourceDrift(t *testing.T) {
	port, resolver, c := fixture(t)
	reconcile(t, port, c, app.PlatformDesiredConnected)
	path := filepath.Join(port.directory, "opencode.jsonc")
	original := readFixture(t, path)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	resolver.beforeResolve = cancel
	_, err := port.InspectModelList(ctx, c)
	assertCode(t, err, "opencode_model_sync_unavailable")
	if !bytes.Equal(original, readFixture(t, path)) {
		t.Fatal("failed second read wrote")
	}

	drifted := append(append([]byte(nil), original...), ' ')
	resolver.beforeResolve = func() {
		if err := os.WriteFile(path, drifted, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	_, err = port.InspectModelList(context.Background(), c)
	assertCode(t, err, "opencode_apply_stale")
	if !bytes.Equal(drifted, readFixture(t, path)) {
		t.Fatal("stale inspection wrote")
	}
	resolver.beforeResolve = nil
}

func TestModelListInspectResolvesOnceAndPreservesReadOnlyTree(t *testing.T) {
	port, resolver, c := fixture(t)
	reconcile(t, port, c, app.PlatformDesiredConnected)
	path := filepath.Join(port.directory, "opencode.jsonc")
	before := readFixture(t, path)
	info, _ := os.Stat(path)
	resolver.calls = 0
	v, err := port.InspectModelList(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	if resolver.calls != 1 || v.View().ModelList != app.PlatformModelListCurrent {
		t.Fatal("resolver call count or view wrong")
	}
	afterInfo, _ := os.Stat(path)
	if !bytes.Equal(before, readFixture(t, path)) || !info.ModTime().Equal(afterInfo.ModTime()) {
		t.Fatal("inspect wrote")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = port.Inspect(ctx)
	if err == nil || strings.Contains(err.Error(), sentinelKey) {
		t.Fatal("cancellation result unsafe")
	}
}
