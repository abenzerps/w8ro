package openclaw

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/config"
)

type syncValidator struct {
	calls  int
	during func()
}

func (v *syncValidator) Validate(context.Context, []byte) error {
	v.calls++
	if v.during != nil {
		v.during()
	}
	return nil
}

// Presentation effort order intentionally differs from bytewise ID order.
func presentationSyncModels() []ModelDescriptor {
	return []ModelDescriptor{
		{ID: "gemini-3.8-flash-low", Name: "Gemini Flash Low"},
		{ID: "gemini-3.8-flash-medium", Name: "Gemini Flash Medium"},
		{ID: "gemini-3.8-flash-high", Name: "Gemini Flash High"},
	}
}

func modelSyncFixture(t *testing.T) (*platformPort, *testCoordinator, *syncValidator, string, []byte) {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "openclaw.json")
	raw := []byte("{\n // user comment\n futureRoot: { untouched: 'yes' }, models: {mode:'merge', providers:{other:{custom:true}, 'w8ro.com':{}}}\n}\n")
	root, err := parseJSON5(raw)
	if err != nil {
		t.Fatal(err)
	}
	raw, err = spliceConnected(raw, root, []byte(testGatewayKey), []ModelDescriptor{{ID: "old", Name: "Old"}}, config.GatewayBaseURL())
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	v := &syncValidator{}
	port := mustTestPortWithResolver(t, path, v, staticTestResolver{snapshot: ModelSnapshot{Available: true, Models: presentationSyncModels()}}).(*platformPort)
	return port, newTestCoordinator(t), v, path, raw
}

func TestModelListSyncUpdatesAndPreservesUserBytes(t *testing.T) {
	port, coord, v, path, before := modelSyncFixture(t)
	root, _ := parseJSON5(before)
	owned, _, _ := ownedMember(root)
	prefix, suffix := bytes.Clone(before[:owned.value.start]), bytes.Clone(before[owned.value.end:])
	status, err := port.SynchronizeModelList(context.Background(), coord)
	if err != nil || status != app.PlatformModelListCurrent || v.calls != 1 {
		t.Fatalf("sync = %s %v; validations=%d", status, err, v.calls)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(after, prefix) || !bytes.HasSuffix(after, suffix) {
		t.Fatal("user bytes changed")
	}
	root, _ = parseJSON5(after)
	expected := presentationSyncModels()
	if !ownedCanonicalWithKey(after, root, []byte(testGatewayKey), expected, config.GatewayBaseURL()) {
		t.Fatal("unexpected model list")
	}
	// Repeated synchronization retains the resolver's presentation order.
	stamp := time.Unix(1500000000, 0)
	if err = os.Chtimes(path, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(path)
	for i := 0; i < 2; i++ {
		status, err = port.SynchronizeModelList(context.Background(), coord)
		if err != nil || status != app.PlatformModelListCurrent {
			t.Fatalf("repeat = %s %v", status, err)
		}
	}
	repeated, _ := os.ReadFile(path)
	info2, _ := os.Stat(path)
	if !bytes.Equal(after, repeated) || !info.ModTime().Equal(info2.ModTime()) || v.calls != 1 {
		t.Fatal("repeat wrote config")
	}
	// Successful nonempty catalog shrink is supported.
	port.resolver = staticTestResolver{snapshot: ModelSnapshot{Available: true, Models: expected[:1]}}
	status, err = port.SynchronizeModelList(context.Background(), coord)
	if err != nil || status != app.PlatformModelListCurrent || v.calls != 2 {
		t.Fatalf("shrink = %s %v", status, err)
	}
}

func TestModelListSyncRequiresCanonicalInputAndRepairRewritesLegacy(t *testing.T) {
	const textInput = `,"input":["text"]`
	const imageInput = `,"input":["text","image"]`
	for _, test := range []struct {
		name, retained, expected string
		image                    bool
		legacy                   bool
	}{
		{"missing_text_input", "", textInput, false, true},
		{"null_image_input", `,"input":null`, imageInput, true, true},
		{"explicit_text_to_image", textInput, imageInput, true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			port, coord, v, path, original := modelSyncFixture(t)
			if bytes.Count(original, []byte(textInput)) != 1 {
				t.Fatal("expected one explicit text input")
			}
			retained := bytes.Replace(original, []byte(textInput), []byte(test.retained), 1)
			if err := os.WriteFile(path, retained, 0o600); err != nil {
				t.Fatal(err)
			}
			catalog := ModelSnapshot{
				Available: true,
				Models:    []ModelDescriptor{{ID: "old", Name: "Old", ImageInput: test.image}},
			}
			port.resolver = staticTestResolver{snapshot: catalog}
			expected := bytes.Replace(original, []byte(textInput), []byte(test.expected), 1)
			if test.legacy {
				port.resolver = staticTestResolver{snapshot: ModelSnapshot{}}
				inspected, err := port.Inspect(t.Context())
				if err != nil || inspected.View().EndpointVisibility != app.PlatformEndpointMisconfigured {
					t.Fatalf("unavailable inspect=%v err=%v", inspected, err)
				}
				port.resolver = staticTestResolver{snapshot: catalog}
				inspected, err = port.Inspect(t.Context())
				if err != nil || inspected.View().EndpointVisibility != app.PlatformEndpointMisconfigured {
					t.Fatalf("fresh inspect=%v err=%v", inspected, err)
				}
				inspected, err = port.InspectModelList(t.Context(), coord)
				if err != nil {
					t.Fatal(err)
				}
				if view := inspected.View(); view.ModelList != app.PlatformModelListBlocked || view.EndpointVisibility != app.PlatformEndpointMisconfigured || view.ConnectionIssue != app.PlatformIssueConfigInvalid {
					t.Fatalf("legacy input inspection=%+v", view)
				}
				if status, err := port.SynchronizeModelList(t.Context(), coord); err == nil || status != app.PlatformModelListBlocked || v.calls != 0 {
					t.Fatalf("legacy sync status=%s err=%v validations=%d", status, err, v.calls)
				}
				if after, err := os.ReadFile(path); err != nil || !bytes.Equal(after, retained) {
					t.Fatalf("blocked synchronization modified config: %v", err)
				}
				planned, err := port.Plan(inspected, app.PlatformDesiredConnected)
				if err != nil {
					t.Fatal(err)
				}
				result, err := port.Apply(t.Context(), planned, coord)
				if err != nil || result.Status != app.PlatformApplyChanged || result.EndpointVisibility != app.PlatformEndpointVisible || v.calls != 1 {
					t.Fatalf("repair result=%+v err=%v validations=%d", result, err, v.calls)
				}
				after, err := os.ReadFile(path)
				if err != nil || !bytes.Equal(after, expected) {
					t.Fatalf("manual repair did not write canonical model input: %v", err)
				}
				inspected, err = port.Inspect(t.Context())
				if err != nil || inspected.View().EndpointVisibility != app.PlatformEndpointVisible {
					t.Fatalf("repaired inspect=%v err=%v", inspected, err)
				}
				inspected, err = port.InspectModelList(t.Context(), coord)
				if err != nil || inspected.View().ModelList != app.PlatformModelListCurrent || inspected.View().EndpointVisibility != app.PlatformEndpointVisible || inspected.View().ConnectionIssue != "" {
					t.Fatalf("repaired model-list inspect=%v err=%v", inspected, err)
				}
			} else {
				inspected, err := port.InspectModelList(t.Context(), coord)
				if err != nil {
					t.Fatal(err)
				}
				if view := inspected.View(); view.ModelList != app.PlatformModelListPending || view.EndpointVisibility != app.PlatformEndpointVisible {
					t.Fatalf("retained input inspection=%+v", view)
				}
				if status, err := port.SynchronizeModelList(t.Context(), coord); err != nil || status != app.PlatformModelListCurrent || v.calls != 1 {
					t.Fatalf("sync status=%s err=%v validations=%d", status, err, v.calls)
				}
				after, err := os.ReadFile(path)
				if err != nil || !bytes.Equal(after, expected) {
					t.Fatalf("synchronization did not update only the model input: %v", err)
				}
			}
			stamp := time.Unix(1500000000, 0)
			if err := os.Chtimes(path, stamp, stamp); err != nil {
				t.Fatal(err)
			}
			if status, err := port.SynchronizeModelList(t.Context(), coord); err != nil || status != app.PlatformModelListCurrent || v.calls != 1 {
				t.Fatalf("repeated sync status=%s err=%v validations=%d", status, err, v.calls)
			}
			repeated, err := os.ReadFile(path)
			info, statErr := os.Stat(path)
			if err != nil || statErr != nil || !bytes.Equal(expected, repeated) || !info.ModTime().Equal(stamp) {
				t.Fatal("repeated synchronization wrote config")
			}
		})
	}
}

func TestModelListSyncBlocksOlderProviderShapeAndRepairRewritesCanonical(t *testing.T) {
	const auth = `,"auth":"api-key"`
	const timeout = `,"timeoutSeconds":3900`
	output, err := NewTokenLimit(262144)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, removed  string
		retainedOutput bool
		catalogOutput  bool
	}{
		{"four_fields", auth + timeout, false, true},
		{"five_fields", auth, true, true},
		{"auth_without_timeout", timeout, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			port, coord, validator, path, original := modelSyncFixture(t)
			want, legacySource := original, original
			var desiredOutput TokenLimit
			if tc.catalogOutput {
				desiredOutput = output
				want = bytes.Replace(original, []byte(`"name":"Old","compat"`), []byte(`"name":"Old","maxTokens":262144,"compat"`), 1)
				if bytes.Equal(want, original) {
					t.Fatal("missing model fields in current fixture")
				}
			}
			if tc.retainedOutput {
				legacySource = want
			}
			legacy := bytes.Replace(legacySource, []byte(tc.removed), nil, 1)
			if bytes.Equal(legacy, legacySource) {
				t.Fatal("missing provider fields in current fixture")
			}
			if err := os.WriteFile(path, legacy, 0o600); err != nil {
				t.Fatal(err)
			}
			port.resolver = staticTestResolver{snapshot: ModelSnapshot{Available: true, ModelSyncUnavailable: true}}
			inspected, err := port.Inspect(t.Context())
			if err != nil || inspected.View().EndpointVisibility != app.PlatformEndpointMisconfigured {
				t.Fatalf("legacy inspect without usable catalog=%v err=%v", inspected, err)
			}
			inspected, err = port.InspectConnection(t.Context(), coord)
			if err != nil || inspected.View().ModelList != app.PlatformModelListBlocked || inspected.View().EndpointVisibility != app.PlatformEndpointMisconfigured || inspected.View().ConnectionIssue != app.PlatformIssueConfigInvalid {
				t.Fatalf("legacy connection without usable catalog=%v err=%v", inspected, err)
			}
			port.resolver = staticTestResolver{snapshot: ModelSnapshot{
				Available: true,
				Models:    []ModelDescriptor{{ID: "old", Name: "Old", OutputTokenLimit: desiredOutput}},
			}}
			inspected, err = port.Inspect(t.Context())
			if err != nil || inspected.View().EndpointVisibility != app.PlatformEndpointMisconfigured {
				t.Fatalf("legacy inspect with usable catalog=%v err=%v", inspected, err)
			}
			inspected, err = port.InspectConnection(t.Context(), coord)
			if err != nil || inspected.View().ModelList != app.PlatformModelListBlocked || inspected.View().EndpointVisibility != app.PlatformEndpointMisconfigured || inspected.View().ConnectionIssue != app.PlatformIssueConfigInvalid {
				t.Fatalf("legacy connection with usable catalog=%v err=%v", inspected, err)
			}
			status, err := port.SynchronizeModelList(t.Context(), coord)
			if err == nil || status != app.PlatformModelListBlocked || validator.calls != 0 {
				t.Fatalf("sync status=%s err=%v validations=%d", status, err, validator.calls)
			}
			if after, readErr := os.ReadFile(path); readErr != nil || !bytes.Equal(after, legacy) {
				t.Fatalf("blocked synchronization modified config: %v", readErr)
			}
			planned, err := port.Plan(inspected, app.PlatformDesiredConnected)
			if err != nil {
				t.Fatal(err)
			}
			result, err := port.Apply(t.Context(), planned, coord)
			if err != nil || result.Status != app.PlatformApplyChanged || result.EndpointVisibility != app.PlatformEndpointVisible || validator.calls != 1 {
				t.Fatalf("repair result=%+v err=%v validations=%d", result, err, validator.calls)
			}
			after, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(after, want) {
				t.Fatalf("manual repair did not write the exact expected bytes: %v", err)
			}
			inspected, err = port.InspectConnection(t.Context(), coord)
			if err != nil || inspected.View().ModelList != app.PlatformModelListCurrent || inspected.View().EndpointVisibility != app.PlatformEndpointVisible || inspected.View().ConnectionIssue != "" {
				t.Fatalf("repaired inspection=%v err=%v", inspected, err)
			}
			stamp := time.Unix(1500000000, 0)
			if err := os.Chtimes(path, stamp, stamp); err != nil {
				t.Fatal(err)
			}
			if status, err = port.SynchronizeModelList(t.Context(), coord); err != nil || status != app.PlatformModelListCurrent || validator.calls != 1 {
				t.Fatalf("repeat sync status=%s err=%v validations=%d", status, err, validator.calls)
			}
			repeated, readErr := os.ReadFile(path)
			info, statErr := os.Stat(path)
			if readErr != nil || statErr != nil || !bytes.Equal(after, repeated) || !info.ModTime().Equal(stamp) {
				t.Fatal("repeat synchronization wrote config")
			}
		})
	}
}

func TestModelListSyncRejectsInvalidProviderAuth(t *testing.T) {
	const auth = `,"auth":"api-key"`
	for _, tc := range []struct{ name, replacement string }{
		{"wrong_value", `,"auth":"oauth"`},
		{"wrong_type", `,"auth":true`},
		{"null", `,"auth":null`},
		{"duplicate", auth + auth},
		{"unknown_field_without_auth", `,"future":true`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			port, coord, validator, path, original := modelSyncFixture(t)
			edited := bytes.Replace(original, []byte(auth), []byte(tc.replacement), 1)
			if bytes.Equal(edited, original) {
				t.Fatal("missing auth in current fixture")
			}
			if err := os.WriteFile(path, edited, 0o600); err != nil {
				t.Fatal(err)
			}
			inspected, err := port.InspectConnection(t.Context(), coord)
			if err != nil {
				t.Fatal(err)
			}
			if view := inspected.View(); view.ModelList != app.PlatformModelListBlocked || view.ConnectionIssue != app.PlatformIssueConfigInvalid || view.EndpointVisibility != app.PlatformEndpointMisconfigured {
				t.Fatalf("invalid provider inspection=%+v", view)
			}
			status, err := port.SynchronizeModelList(t.Context(), coord)
			if err == nil || status != app.PlatformModelListBlocked || validator.calls != 0 {
				t.Fatalf("sync status=%s err=%v validations=%d", status, err, validator.calls)
			}
			after, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(after, edited) {
				t.Fatalf("blocked synchronization modified config: %v", err)
			}
		})
	}
}

func TestModelListSyncFailClosed(t *testing.T) {
	for _, tc := range []struct {
		name    string
		change  func(*platformPort, *testCoordinator, string, []byte)
		want    app.PlatformModelListStatus
		wantErr bool
	}{
		{"failure-stale", func(p *platformPort, _ *testCoordinator, _ string, _ []byte) {
			p.resolver = staticTestResolver{snapshot: ModelSnapshot{Available: true, ModelSyncUnavailable: true, Models: []ModelDescriptor{{ID: "fresh-looking", Name: "Untrusted LKG"}}}}
		}, app.PlatformModelListUnavailable, false},
		{"empty", func(p *platformPort, _ *testCoordinator, _ string, _ []byte) {
			p.resolver = staticTestResolver{snapshot: ModelSnapshot{Available: true}}
		}, app.PlatformModelListUnavailable, false},
		{"unavailable", func(p *platformPort, _ *testCoordinator, _ string, _ []byte) {
			p.resolver = staticTestResolver{err: errors.New("SENTINEL_PRIVATE")}
		}, app.PlatformModelListUnavailable, false},
		{"removed-file", func(_ *platformPort, _ *testCoordinator, path string, _ []byte) {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		}, app.PlatformModelListNotConnected, false},
		{"removed-entry", func(_ *platformPort, _ *testCoordinator, path string, raw []byte) {
			root, _ := parseJSON5(raw)
			out, err := spliceDisconnected(raw, root)
			if err != nil {
				t.Fatal(err)
			}
			if err = os.WriteFile(path, out, 0o600); err != nil {
				t.Fatal(err)
			}
		}, app.PlatformModelListNotConnected, false},
		{"wrong-key", func(_ *platformPort, c *testCoordinator, _ string, _ []byte) {
			c.key.Dispose()
			c.key, _ = app.NewPlatformGatewayKey([]byte("SENTINEL_OTHER"))
		}, app.PlatformModelListBlocked, true},
		{"missing-key", func(_ *platformPort, c *testCoordinator, _ string, _ []byte) { c.key.Dispose(); c.key = nil }, app.PlatformModelListBlocked, true},
		{"unexpected-owned-field", func(_ *platformPort, _ *testCoordinator, path string, raw []byte) {
			out := bytes.Replace(raw, []byte("\"baseUrl\":"), []byte("\"future\":true,\"baseUrl\":"), 1)
			if err := os.WriteFile(path, out, 0o600); err != nil {
				t.Fatal(err)
			}
		}, app.PlatformModelListBlocked, true},
		{"edited-timeout", func(_ *platformPort, _ *testCoordinator, path string, raw []byte) {
			out := bytes.Replace(raw, []byte(`"timeoutSeconds":3900`), []byte(`"timeoutSeconds":3901`), 1)
			if err := os.WriteFile(path, out, 0o600); err != nil {
				t.Fatal(err)
			}
		}, app.PlatformModelListBlocked, true},
		{"legacy-provider-with-user-output", func(_ *platformPort, _ *testCoordinator, path string, raw []byte) {
			out := bytes.Replace(raw, []byte(`,"auth":"api-key","timeoutSeconds":3900`), nil, 1)
			out = bytes.Replace(out, []byte(`"name":"Old","compat"`), []byte(`"name":"Old","maxTokens":32768,"compat"`), 1)
			if err := os.WriteFile(path, out, 0o600); err != nil {
				t.Fatal(err)
			}
		}, app.PlatformModelListBlocked, true},
		{"auth-without-timeout-with-user-output", func(_ *platformPort, _ *testCoordinator, path string, raw []byte) {
			out := bytes.Replace(raw, []byte(`,"timeoutSeconds":3900`), nil, 1)
			out = bytes.Replace(out, []byte(`"name":"Old","compat"`), []byte(`"name":"Old","maxTokens":32768,"compat"`), 1)
			if err := os.WriteFile(path, out, 0o600); err != nil {
				t.Fatal(err)
			}
		}, app.PlatformModelListBlocked, true},
		{"malformed-output", func(_ *platformPort, _ *testCoordinator, path string, raw []byte) {
			out := bytes.Replace(raw, []byte(`"name":"Old","compat"`), []byte(`"name":"Old","maxTokens":null,"compat"`), 1)
			if err := os.WriteFile(path, out, 0o600); err != nil {
				t.Fatal(err)
			}
		}, app.PlatformModelListBlocked, true},
		{"duplicate-root", func(_ *platformPort, _ *testCoordinator, path string, _ []byte) {
			if err := os.WriteFile(path, []byte("{models:{},models:{}}"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, app.PlatformModelListUnavailable, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, c, v, path, raw := modelSyncFixture(t)
			tc.change(p, c, path, raw)
			before, readErr := os.ReadFile(path)
			var stamp time.Time
			if info, e := os.Stat(path); e == nil {
				stamp = info.ModTime()
			}
			status, err := p.SynchronizeModelList(context.Background(), c)
			if status != tc.want || (err != nil) != tc.wantErr {
				t.Fatalf("status=%s error=%v", status, err)
			}
			if err != nil {
				var typed *app.PlatformError
				if !errors.As(err, &typed) {
					t.Fatal("not typed")
				}
				if bytes.Contains([]byte(err.Error()), []byte("SENTINEL")) {
					t.Fatal("unsafe error")
				}
			}
			after, afterErr := os.ReadFile(path)
			if !bytes.Equal(before, after) || os.IsNotExist(readErr) != os.IsNotExist(afterErr) || v.calls != 0 {
				t.Fatal("fail-closed wrote config")
			}
			if info, e := os.Stat(path); e == nil && !stamp.Equal(info.ModTime()) {
				t.Fatal("mtime changed")
			}
		})
	}
}

func TestModelListSyncConcurrentUserChange(t *testing.T) {
	for _, kind := range []string{"setup-repair", "remove", "manual"} {
		t.Run(kind, func(t *testing.T) {
			p, c, v, path, raw := modelSyncFixture(t)
			var expected []byte
			v.during = func() {
				switch kind {
				case "remove":
					if err := os.Remove(path); err != nil {
						t.Fatal(err)
					}
					return
				case "setup-repair":
					root, _ := parseJSON5(raw)
					var err error
					expected, err = spliceConnected(raw, root, []byte(testGatewayKey), []ModelDescriptor{{ID: "user", Name: "User"}}, config.GatewayBaseURL())
					if err != nil {
						t.Fatal(err)
					}
				default:
					expected = append(bytes.Clone(raw), ' ')
				}
				if err := os.WriteFile(path, expected, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			status, err := p.SynchronizeModelList(context.Background(), c)
			var typed *app.PlatformError
			if status != app.PlatformModelListPending || !errors.As(err, &typed) || typed.Code() != "openclaw_apply_stale" {
				t.Fatalf("race = %s %v", status, err)
			}
			after, readErr := os.ReadFile(path)
			if kind == "remove" {
				if !os.IsNotExist(readErr) {
					t.Fatal("recreated removed connection")
				}
			} else if !bytes.Equal(after, expected) {
				t.Fatal("overwrote concurrent edit")
			}
		})
	}
}

func TestManualRepairRetainsLKGWhenAutomaticSyncUnavailable(t *testing.T) {
	p, c, v, path, _ := modelSyncFixture(t)
	models := []ModelDescriptor{{ID: "z-lkg", Name: "Z LKG"}, {ID: "a-lkg", Name: "A LKG"}}
	p.resolver = staticTestResolver{snapshot: ModelSnapshot{Available: true, ModelSyncUnavailable: true, Models: models}}
	status, err := p.SynchronizeModelList(context.Background(), c)
	if err != nil || status != app.PlatformModelListUnavailable || v.calls != 0 {
		t.Fatalf("automatic=%s %v", status, err)
	}
	ctx := context.Background()
	inspected, err := p.Inspect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	planned, err := p.Plan(inspected, app.PlatformDesiredConnected)
	if err != nil {
		t.Fatal(err)
	}
	result, err := p.Apply(ctx, planned, c)
	if err != nil || result.Status != app.PlatformApplyChanged {
		t.Fatalf("repair=%+v %v", result, err)
	}
	raw, _ := os.ReadFile(path)
	root, _ := parseJSON5(raw)
	expected, err := canonicalProvider([]byte(testGatewayKey), models, config.GatewayBaseURL())
	if err != nil {
		t.Fatal(err)
	}
	owned, _, _ := ownedMember(root)
	if !bytes.Equal(raw[owned.value.start:owned.value.end], expected) {
		t.Fatal("manual LKG representation changed")
	}
}

func TestModelListCrossPathIdempotence(t *testing.T) {
	for _, first := range []string{"manual-repair", "synchronize"} {
		t.Run(first, func(t *testing.T) {
			p, c, v, path, _ := modelSyncFixture(t)
			ctx := context.Background()
			repair := func() app.PlatformApplyResult {
				inspected, err := p.InspectModelList(ctx, c)
				if err != nil {
					t.Fatal(err)
				}
				plan, err := p.Plan(inspected, app.PlatformDesiredConnected)
				if err != nil {
					t.Fatal(err)
				}
				result, err := p.Apply(ctx, plan, c)
				if err != nil {
					t.Fatal(err)
				}
				return result
			}
			if first == "manual-repair" {
				if result := repair(); result.Status != app.PlatformApplyChanged {
					t.Fatal("initial repair did not update old list")
				}
			} else if status, err := p.SynchronizeModelList(ctx, c); err != nil || status != app.PlatformModelListCurrent {
				t.Fatalf("initial sync=%s %v", status, err)
			}
			stamp := time.Unix(1500000000, 0)
			if err := os.Chtimes(path, stamp, stamp); err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			root, err := parseJSON5(before)
			if err != nil {
				t.Fatal(err)
			}
			if !ownedCanonicalWithKey(before, root, []byte(testGatewayKey), presentationSyncModels(), config.GatewayBaseURL()) {
				t.Fatal("canonical presentation order was not written")
			}
			for _, step := range []string{"sync", "repair", "sync", "sync", "repair"} {
				if step == "sync" {
					status, err := p.SynchronizeModelList(ctx, c)
					if err != nil || status != app.PlatformModelListCurrent {
						t.Fatalf("sync=%s %v", status, err)
					}
				} else if result := repair(); result.Status != app.PlatformApplyNoOp || result.CredentialAction != app.PlatformCredentialReused {
					t.Fatalf("repair not unchanged: %+v", result)
				}
				inspected, err := p.InspectModelList(ctx, c)
				if err != nil {
					t.Fatal(err)
				}
				view := inspected.View()
				if view.ModelList != app.PlatformModelListCurrent || view.EndpointVisibility != app.PlatformEndpointVisible {
					t.Fatalf("cross-path observation=%+v", view)
				}
				after, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				current, err := os.Stat(path)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(before, after) || !info.ModTime().Equal(current.ModTime()) || !os.SameFile(info, current) || v.calls != 1 {
					t.Fatalf("%s wrote unchanged list", step)
				}
			}
		})
	}
}

func TestModelListUnavailableKeepsHealthyEndpointVisible(t *testing.T) {
	for _, kind := range []string{"stale", "aged", "unavailable", "empty", "stale-different-lkg"} {
		t.Run(kind, func(t *testing.T) {
			p, c, v, path, _ := modelSyncFixture(t)
			ctx := context.Background()
			inspected, err := p.Inspect(ctx)
			if err != nil {
				t.Fatal(err)
			}
			plan, err := p.Plan(inspected, app.PlatformDesiredConnected)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = p.Apply(ctx, plan, c); err != nil {
				t.Fatal(err)
			}
			switch kind {
			case "unavailable":
				p.resolver = staticTestResolver{err: errors.New("SENTINEL_UNAVAILABLE")}
			case "empty":
				p.resolver = staticTestResolver{snapshot: ModelSnapshot{Available: true}}
			default:
				models := presentationSyncModels()
				if kind == "stale-different-lkg" {
					models = models[:1]
				}
				p.resolver = staticTestResolver{snapshot: ModelSnapshot{Available: true, ModelSyncUnavailable: true, Models: models}}
			}
			stamp := time.Unix(1500000000, 0)
			if err = os.Chtimes(path, stamp, stamp); err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			// The base port and the service's model-list inspection agree on visibility.
			inspected, err = p.Inspect(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if inspected.View().EndpointVisibility != app.PlatformEndpointVisible {
				t.Fatal("retained LKG endpoint became misconfigured")
			}
			inspected, err = p.InspectModelList(ctx, c)
			if err != nil {
				t.Fatal(err)
			}
			if view := inspected.View(); view.EndpointVisibility != app.PlatformEndpointVisible || view.ModelList != app.PlatformModelListUnavailable {
				t.Fatalf("unavailable observation=%+v", view)
			}
			status, err := p.SynchronizeModelList(ctx, c)
			if err != nil || status != app.PlatformModelListUnavailable {
				t.Fatalf("sync=%s %v", status, err)
			}
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			current, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(before, after) || !info.ModTime().Equal(current.ModTime()) || !os.SameFile(info, current) || v.calls != 1 {
				t.Fatal("unavailable catalog wrote config")
			}
		})
	}
}
