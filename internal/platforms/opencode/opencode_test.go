package opencode

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/abenzerps/w8ro/internal/fsperm"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
)

const sentinelKey = "SENTINEL_OPENCODE_GATEWAY_KEY"

func TestOpenCodeDescriptorDeclaresExactModelSyncErrorCodes(t *testing.T) {
	t.Parallel()

	want := []app.PlatformErrorCode{
		"opencode_inspect_unavailable",
		"opencode_inspect_invalid",
		"opencode_inspect_too_large",
		"opencode_model_sync_unavailable",
		"opencode_model_sync_blocked",
		"opencode_directory_unsafe",
		"opencode_apply_invalid",
		"opencode_apply_stale",
		"opencode_apply_unavailable",
		"opencode_apply_uncertain",
		"opencode_apply_verification_failed",
	}
	descriptor := PlatformRegistrationWithResolver("", nil).Descriptor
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
	descriptor.ModelSyncErrorCodes[0] = "opencode_mutated"
	if fresh := PlatformRegistrationWithResolver("", nil).Descriptor; fresh.ModelSyncErrorCodes[0] != want[0] {
		t.Fatal("PlatformRegistrationWithResolver retained caller mutation to ModelSyncErrorCodes")
	}
	allowlist, err := PlatformRegistrationWithResolver("", nil).Descriptor.SyncCodeAllowlist()
	if err != nil {
		t.Fatal(err)
	}
	if allowlist.Permits("openclaw_validation_unavailable") || allowlist.Permits("hermes_apply_stale") {
		t.Fatal("opencode allowlist permitted cross-platform code")
	}
}

const foreignConfig = "{\n  // SENTINEL_OWNER_COMMENT\n  \"provider\": {\"legacy\":{\"options\":{\"apiKey\":\"SENTINEL_FOREIGN_KEY\"}}},\n  \"mcp\":{\"web-tools\":{\"headers\":{\"Authorization\":\"SENTINEL_MCP_HEADER\"}}},\n  \"foreign\":{\"same\":1,\"same\":2},\n  \"providers\": {\n    \"other\":{},\n  },\n}\n"

type resolverStub struct {
	snapshot      ModelSnapshot
	err           error
	calls         int
	beforeResolve func()
}

func (r *resolverStub) ResolveOpenCodeSnapshot(context.Context) (ModelSnapshot, error) {
	r.calls++
	if r.beforeResolve != nil {
		r.beforeResolve()
	}
	return r.snapshot, r.err
}

type coordinatorStub struct {
	key          *app.PlatformGatewayKey
	calls        int
	beforeApply  func()
	beforeRemove func()
}

func (c *coordinatorStub) WithGatewayKey(_ context.Context, id string, validate func(*app.PlatformGatewayKey) error, generate func() (*app.PlatformGatewayKey, error), apply func(*app.PlatformGatewayKey, app.PlatformCredentialAction) error) (app.PlatformCredentialAction, error) {
	c.calls++
	if id != PlatformID {
		return "", errors.New("wrong platform")
	}
	key, action := c.key, app.PlatformCredentialReused
	if key == nil {
		var err error
		key, err = generate()
		if err != nil {
			return "", err
		}
		defer key.Dispose()
		action = app.PlatformCredentialGenerated
	}
	if err := validate(key); err != nil {
		return "", err
	}
	if c.beforeApply != nil {
		c.beforeApply()
	}
	if err := apply(key, action); err != nil {
		return "", err
	}
	return action, nil
}
func (c *coordinatorStub) RemoveGatewayKeyAfter(_ context.Context, id string, remove func() error) (app.PlatformCredentialAction, error) {
	c.calls++
	if id != PlatformID {
		return "", errors.New("wrong platform")
	}
	if err := remove(); err != nil {
		return "", err
	}
	if c.beforeRemove != nil {
		c.beforeRemove()
	}
	if c.key != nil {
		c.key.Dispose()
		c.key = nil
		return app.PlatformCredentialRemoved, nil
	}
	return app.PlatformCredentialUnchanged, nil
}

func fixture(t *testing.T) (*platformPort, *resolverStub, *coordinatorStub) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("OPENCODE_CONFIG_DIR", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	resolver := &resolverStub{snapshot: ModelSnapshot{Available: true, Models: []ModelDescriptor{{ID: "SENTINEL_MODEL", Name: "Sentinel model"}}}}
	value, err := NewPlatformPortWithResolver(home, resolver)
	if err != nil {
		t.Fatal(err)
	}
	key, err := app.NewPlatformGatewayKey([]byte(sentinelKey))
	if err != nil {
		t.Fatal(err)
	}
	coordinator := &coordinatorStub{key: key}
	t.Cleanup(func() {
		if coordinator.key != nil {
			coordinator.key.Dispose()
		}
	})
	return value.(*platformPort), resolver, coordinator
}
func writeFixture(t *testing.T, port *platformPort, name, raw string, mode os.FileMode) string {
	t.Helper()
	if err := os.MkdirAll(port.directory, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(port.directory, name)
	if err := os.WriteFile(path, []byte(raw), mode); err != nil {
		t.Fatal(err)
	}
	return path
}
func readFixture(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestPlanBlockCausePreservesAdmissionPriorityWithoutReadingAgain(t *testing.T) {
	for _, kind := range []string{"models", "conflict", "unsafe", "nil", "wrong_carrier", "usable_lkg"} {
		t.Run(kind, func(t *testing.T) {
			port, resolver, coordinator := fixture(t)
			resolver.snapshot = ModelSnapshot{}
			if kind == "usable_lkg" {
				resolver.snapshot = ModelSnapshot{Available: true, ModelSyncUnavailable: true, Models: []ModelDescriptor{{ID: "SENTINEL_MODEL"}}}
			}
			inspected, err := port.Inspect(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			value := inspected.(inspection)
			want := app.PlatformActionBlockReason("")
			switch kind {
			case "models":
				want = app.PlatformActionModelsUnavailable
			case "conflict":
				value.source.conflict = true
				want = app.PlatformActionConfigConflict
			case "unsafe":
				value.view.ConnectionIssue, value.unsafeCode = app.PlatformIssueConfigUnsafe, "opencode_directory_unsafe"
				value.unsafeCause = errors.New("SENTINEL_UNSAFE")
			case "wrong_carrier":
				value.source.directory += "-SENTINEL_OTHER"
			}
			inspected = value
			if kind == "nil" {
				inspected = nil
			}
			planned, err := port.Plan(inspected, app.PlatformDesiredConnected)
			var reason app.PlatformActionBlockReason
			found := errors.As(err, &reason)
			if found != (want != "") || (found && reason != want) || resolver.calls != 1 || coordinator.calls != 0 {
				t.Fatalf("cause=%v found=%t calls=%d/%d", reason, found, resolver.calls, coordinator.calls)
			}
			if kind == "usable_lkg" {
				if err != nil || planned == nil {
					t.Fatal("usable LKG was rejected")
				}
			} else {
				var failure *app.PlatformError
				wantCode := app.PlatformErrorCode("opencode_plan_invalid")
				if kind == "unsafe" {
					wantCode = "opencode_directory_unsafe"
				}
				if !errors.As(err, &failure) || failure.Code() != wantCode || planned != nil {
					t.Fatalf("admission changed: %v", err)
				}
			}
			if _, err := os.Stat(port.directory); !os.IsNotExist(err) {
				t.Fatalf("Plan mutated config directory: %v", err)
			}
		})
	}
}
func desiredPlan(t *testing.T, port *platformPort, desired app.PlatformDesiredState) app.PlatformPlan {
	t.Helper()
	return desiredPlanInContext(t, opencodePermissionContext(t, port, false), port, desired)
}
func desiredPlanInContext(t *testing.T, ctx context.Context, port *platformPort, desired app.PlatformDesiredState) app.PlatformPlan {
	t.Helper()
	inspected, err := port.Inspect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	planned, err := port.Plan(inspected, desired)
	if err != nil {
		t.Fatal(err)
	}
	return planned
}
func reconcile(t *testing.T, port *platformPort, c *coordinatorStub, desired app.PlatformDesiredState) app.PlatformApplyResult {
	t.Helper()
	ctx := opencodePermissionContext(t, port, false)
	result, err := port.Apply(ctx, desiredPlanInContext(t, ctx, port, desired), c)
	if err != nil {
		t.Fatal(err)
	}
	if err := result.Validate(); err != nil {
		t.Fatal(err)
	}
	return result
}
func assertCode(t *testing.T, err error, want string) {
	t.Helper()
	var typed *app.PlatformError
	if !errors.As(err, &typed) || string(typed.Code()) != want {
		t.Fatalf("error=%v, want %s", err, want)
	}
}

func TestApplyRemovePreservesForeignBytesAndMetadataOnNoOp(t *testing.T) {
	for _, source := range []string{foreignConfig, strings.ReplaceAll(foreignConfig, "\n", "\r\n"), strings.TrimSuffix(foreignConfig, "\n"), `{"providers":{"other":{}},"mcp":{"keep":true}}`, "{\n  \"providers\": {\n    \"other\":{} // trailing comment\n  }\n}"} {
		t.Run(fmt.Sprintf("fixture_%d", len(source)), func(t *testing.T) {
			port, _, c := fixture(t)
			path := writeFixture(t, port, "opencode.jsonc", source, 0o644)
			if result := reconcile(t, port, c, app.PlatformDesiredConnected); result.Status != app.PlatformApplyChanged {
				t.Fatal("setup did not change")
			}
			before := readFixture(t, path)
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm() != 0o600 {
				t.Fatal("result not 0600")
			}
			if result := reconcile(t, port, c, app.PlatformDesiredConnected); result.Status != app.PlatformApplyNoOp {
				t.Fatal("repeat not no-op")
			}
			afterInfo, _ := os.Stat(path)
			if !bytes.Equal(before, readFixture(t, path)) || !reflect.DeepEqual(info.Sys(), afterInfo.Sys()) {
				t.Fatal("no-op changed bytes/metadata")
			}
			c.beforeRemove = func() {
				raw := readFixture(t, path)
				root, err := parseJSONC(raw)
				if err != nil {
					t.Fatal(err)
				}
				if _, found, _ := ownedMember(root); found {
					t.Fatal("key removed before config")
				}
			}
			reconcile(t, port, c, app.PlatformDesiredDisconnected)
			if !bytes.Equal(readFixture(t, path), []byte(source)) {
				t.Fatal("setup/remove changed foreign bytes")
			}
		})
	}
}

func TestRepairReplacesOnlyOwnedValue(t *testing.T) {
	port, _, c := fixture(t)
	source := `{"before":1,"providers":{"other":{},"w8ro.com": /* keep */ {"bad":"SENTINEL_OLD_KEY"},"after":2},"tail":true}`
	path := writeFixture(t, port, "opencode.jsonc", source, 0o600)
	root, _ := parseJSONC([]byte(source))
	owned, _, _ := ownedMember(root)
	reconcile(t, port, c, app.PlatformDesiredConnected)
	after := readFixture(t, path)
	if !bytes.HasPrefix(after, []byte(source[:owned.value.start])) || !bytes.HasSuffix(after, []byte(source[owned.value.end:])) {
		t.Fatal("repair changed outside owned value")
	}
}

func TestRemovePreservesCommentsBetweenOwnedValueAndDelimiters(t *testing.T) {
	for _, test := range []struct{ source, want string }{
		{`{"providers":{"a":1,"w8ro.com":{} /*after*/ , "b":2}}`, `{"providers":{"a":1, /*after*/  "b":2}}`},
		{`{"providers":{"a":1 /*before*/, "w8ro.com":{} /*after*/}}`, `{"providers":{"a":1 /*before*/  /*after*/}}`},
		{"{\n  \"providers\": {\n    \"w8ro.com\": {} /*keep*/ ,\n  }\n}", "{\n  \"providers\": {\n     /*keep*/ \n  }\n}"},
	} {
		t.Run(fmt.Sprint(len(test.source)), func(t *testing.T) {
			port, _, c := fixture(t)
			path := writeFixture(t, port, "opencode.jsonc", test.source, 0o600)
			reconcile(t, port, c, app.PlatformDesiredDisconnected)
			if string(readFixture(t, path)) != test.want {
				t.Fatalf("foreign comments/trivia changed: %q", readFixture(t, path))
			}
		})
	}
}

func TestDiscoveryTargetAndConflictMatrix(t *testing.T) {
	for _, test := range []struct {
		name, json, jsonc, target string
		conflict                  bool
	}{
		{"json_only", `{}`, "", "opencode.json", false},
		{"jsonc_only", "", `{}`, "opencode.jsonc", false},
		{"prefer_jsonc", `{}`, `{}`, "opencode.jsonc", false},
		{"owned_json", `{"providers":{"w8ro.com":{}}}`, `{}`, "opencode.json", false},
		{"owned_jsonc", `{}`, `{"providers":{"w8ro.com":{}}}`, "opencode.jsonc", false},
		{"both_owned", `{"providers":{"w8ro.com":{}}}`, `{"providers":{"w8ro.com":{}}}`, "", true},
		{"v1_other_file", `{"providers":{"w8ro.com":{}}}`, `{"provider":{"w8ro.com":{}}}`, "", true},
		{"v1_reverse", `{"provider":{"w8ro.com":{}}}`, `{"providers":{"w8ro.com":{}}}`, "", true},
		{"v1_same_file", "", `{"provider":{"w8ro.com":{}},"providers":{"w8ro.com":{}}}`, "", true},
		{"v1_only", "", `{"provider":{"w8ro.com":{}}}`, "", true},
		{"duplicate_providers", "", `{"providers":{},"providers":{}}`, "", true},
		{"duplicate_provider", "", `{"provider":{},"provider":{}}`, "", true},
		{"escaped_duplicate_owned", "", `{"providers":{"w8ro.com":{},"w8ro\u002ecom":{}}}`, "", true},
		{"nonobject_owned_container", "", `{"providers":[]}`, "", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			port, _, c := fixture(t)
			if test.json != "" {
				writeFixture(t, port, "opencode.json", test.json, 0o600)
			}
			if test.jsonc != "" {
				writeFixture(t, port, "opencode.jsonc", test.jsonc, 0o600)
			}
			inspected, err := port.Inspect(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if err := inspected.View().Validate(); err != nil {
				t.Fatal(err)
			}
			if test.conflict {
				if inspected.View().EndpointVisibility != app.PlatformEndpointMisconfigured {
					t.Fatal("conflict not misconfigured")
				}
				v, err := port.InspectModelList(context.Background(), c)
				if err != nil || v.View().ModelList != app.PlatformModelListBlocked {
					t.Fatal("conflict not blocked")
				}
				for _, desired := range []app.PlatformDesiredState{app.PlatformDesiredConnected, app.PlatformDesiredDisconnected} {
					if _, err := port.Plan(inspected, desired); err == nil {
						t.Fatal("conflict plan allowed")
					}
				}
				// Even an internally constructed manual plan cannot bypass conflict.
				internal := inspected.(inspection)
				_, err = port.Apply(context.Background(), plan{source: internal.source, view: app.PlatformPlanView{PlatformID: PlatformID, DesiredState: app.PlatformDesiredConnected}, models: internal.snapshot.Models}, c)
				assertCode(t, err, "opencode_apply_invalid")
				if test.json != "" && string(readFixture(t, filepath.Join(port.directory, "opencode.json"))) != test.json {
					t.Fatal("foreign json changed")
				}
				if test.jsonc != "" && string(readFixture(t, filepath.Join(port.directory, "opencode.jsonc"))) != test.jsonc {
					t.Fatal("foreign jsonc changed")
				}
				if c.calls != 0 {
					t.Fatal("conflict reached credential")
				}
				return
			}
			if got := configNames[inspected.(inspection).source.selected]; got != test.target {
				t.Fatalf("target=%s", got)
			}
			reconcile(t, port, c, app.PlatformDesiredConnected)
			other := test.json
			if test.target == "opencode.json" {
				other = test.jsonc
			}
			if other != "" {
				name := "opencode.json"
				if test.target == name {
					name = "opencode.jsonc"
				}
				if string(readFixture(t, filepath.Join(port.directory, name))) != other {
					t.Fatal("non-target changed")
				}
			}
		})
	}
}

func TestRemoveFromOwnedFileAllowsDiscoveryToSelectOtherFile(t *testing.T) {
	for _, ownedName := range configNames {
		t.Run(ownedName, func(t *testing.T) {
			port, _, c := fixture(t)
			otherName := configNames[0]
			if ownedName == otherName {
				otherName = configNames[1]
			}
			ownedPath := writeFixture(t, port, ownedName, `{"providers":{"w8ro.com":{}}}`, 0o600)
			otherPath := writeFixture(t, port, otherName, foreignConfig, 0o600)
			reconcile(t, port, c, app.PlatformDesiredConnected)
			reconcile(t, port, c, app.PlatformDesiredDisconnected)
			if string(readFixture(t, ownedPath)) != `{"providers":{}}` || string(readFixture(t, otherPath)) != foreignConfig {
				t.Fatal("remove changed non-owned data")
			}
		})
	}
}

func TestMissingDirectoriesAndConfigAreCreatedPrivately(t *testing.T) {
	port, _, c := fixture(t)
	inspection, err := port.Inspect(context.Background())
	if err != nil || inspection.View().Presence != app.PlatformPresenceAbsent {
		t.Fatal("missing presence")
	}
	if _, err := os.Lstat(filepath.Dir(port.directory)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("Inspect created directory")
	}
	reconcile(t, port, c, app.PlatformDesiredConnected)
	for _, path := range []string{filepath.Dir(port.directory), port.directory} {
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != 0o700 {
			t.Fatal("missing directory not 0700")
		}
	}
	raw := readFixture(t, filepath.Join(port.directory, "opencode.jsonc"))
	var document map[string]json.RawMessage
	if json.Unmarshal(raw, &document) != nil || len(document) != 2 || string(document["$schema"]) != `"https://opencode.ai/config.json"` {
		t.Fatal("wrong new file shape")
	}
}

func TestDiscoveryUsesOnlyExplicitHomeAndDirectoryOverrides(t *testing.T) {
	port, _, _ := fixture(t)
	home := filepath.Dir(filepath.Dir(port.directory))
	for _, test := range []struct{ dir, xdg, want string }{
		{"", "", filepath.Join(home, ".config", "opencode")},
		{"", filepath.Join(home, "xdg"), filepath.Join(home, "xdg", "opencode")},
		{filepath.Join(home, "explicit"), "relative-ignored", filepath.Join(home, "explicit")},
	} {
		t.Setenv("OPENCODE_CONFIG_DIR", test.dir)
		t.Setenv("XDG_CONFIG_HOME", test.xdg)
		t.Setenv("OPENCODE_CONFIG", "SENTINEL_IGNORED")
		t.Setenv("OPENCODE_CONFIG_CONTENT", "SENTINEL_IGNORED")
		p, err := NewPlatformPort(home)
		if err != nil || p.(*platformPort).directory != test.want {
			t.Fatal("discovery differs")
		}
	}
	t.Setenv("OPENCODE_CONFIG_DIR", "relative")
	if _, err := NewPlatformPort(home); err == nil {
		t.Fatal("relative config dir accepted")
	}
	t.Setenv("OPENCODE_CONFIG_DIR", "")
	t.Setenv("XDG_CONFIG_HOME", "relative")
	if _, err := NewPlatformPort(home); err == nil {
		t.Fatal("relative XDG accepted")
	}
}

func TestMalformedAndBOMConfigNeverReachRepair(t *testing.T) {
	for _, raw := range []string{"\ufeff{}", `{"providers":`, `{'provider':{}}`} {
		t.Run(fmt.Sprintf("bytes_%d", len(raw)), func(t *testing.T) {
			port, _, c := fixture(t)
			path := writeFixture(t, port, "opencode.jsonc", raw, 0o600)
			_, err := port.Inspect(context.Background())
			assertCode(t, err, "opencode_inspect_invalid")
			_, err = port.InspectModelList(context.Background(), c)
			assertCode(t, err, "opencode_inspect_invalid")
			if string(readFixture(t, path)) != raw || c.calls != 0 {
				t.Fatal("invalid file touched")
			}
		})
	}
	port, _, _ := fixture(t)
	writeFixture(t, port, "opencode.jsonc", strings.Repeat(" ", maxConfigBytes+1), 0o600)
	_, err := port.Inspect(context.Background())
	assertCode(t, err, "opencode_inspect_too_large")
}

func TestUnsafeFilesystemIsBlockedAndManualApplyDoesNotRepairDirectory(t *testing.T) {
	for _, private := range []bool{false, true} {
		t.Run(map[bool]string{false: "strict", true: "private-group"}[private], func(t *testing.T) {
			for _, mode := range []os.FileMode{0o700, 0o755, 0o775, 0o777} {
				t.Run(mode.String(), func(t *testing.T) {
					port, _, c := fixture(t)
					path := writeFixture(t, port, "opencode.jsonc", `{}`, 0o600)
					if err := os.Chmod(port.directory, mode); err != nil {
						t.Fatal(err)
					}
					ctx := opencodePermissionContext(t, port, private)
					v, err := port.InspectModelList(ctx, c)
					if err != nil {
						t.Fatal(err)
					}
					if mode&0o022 == 0 || private && runtime.GOOS == "linux" && mode == 0o775 {
						if v.View().ModelList != app.PlatformModelListNotConnected {
							t.Fatal("safe unconnected directory blocked")
						}
						result, err := port.Apply(ctx, desiredPlanInContext(t, ctx, port, app.PlatformDesiredConnected), c)
						if err != nil {
							t.Fatal(err)
						}
						if err := result.Validate(); err != nil {
							t.Fatal(err)
						}
					} else {
						if v.View().ModelList != app.PlatformModelListBlocked {
							t.Fatal("unsafe directory not blocked")
						}
						_, err = port.Apply(ctx, desiredPlanInContext(t, ctx, port, app.PlatformDesiredConnected), c)
						assertCode(t, err, "opencode_apply_unavailable")
						if string(readFixture(t, path)) != `{}` || c.calls != 0 {
							t.Fatal("unsafe directory mutated")
						}
					}
					info, _ := os.Stat(port.directory)
					if info.Mode().Perm() != mode {
						t.Fatal("existing dir mode changed")
					}
				})
			}
			t.Run("target_symlink", func(t *testing.T) {
				port, _, c := fixture(t)
				target := filepath.Join(t.TempDir(), "sentinel")
				if err := os.WriteFile(target, []byte(`{}`), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(port.directory, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, filepath.Join(port.directory, "opencode.jsonc")); err != nil {
					t.Fatal(err)
				}
				if _, err := port.Inspect(fsperm.WithTestPolicy(context.Background(), fsperm.Policy{Owner: uint32(os.Geteuid())})); err == nil {
					t.Fatal("symlink accepted")
				}
				if string(readFixture(t, target)) != `{}` || c.calls != 0 {
					t.Fatal("symlink target touched")
				}
			})
			t.Run("directory_symlink", func(t *testing.T) {
				port, _, c := fixture(t)
				if err := os.MkdirAll(filepath.Dir(port.directory), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(t.TempDir(), port.directory); err != nil {
					t.Fatal(err)
				}
				v, err := port.InspectModelList(fsperm.WithTestPolicy(context.Background(), fsperm.Policy{Owner: uint32(os.Geteuid())}), c)
				if err != nil || v.View().ModelList != app.PlatformModelListBlocked {
					t.Fatal("directory link not blocked")
				}
				if err := v.View().Validate(); err != nil {
					t.Fatal(err)
				}
			})
		})
	}
}

func TestStaleChecksProtectBothFilesAndDirectoryBeforeCredentialAndRename(t *testing.T) {
	for _, stage := range []string{"before_apply", "in_credential", "before_commit", "before_rename"} {
		for _, drift := range []string{"selected", "other", "directory"} {
			t.Run(stage+"/"+drift, func(t *testing.T) {
				port, _, c := fixture(t)
				path := writeFixture(t, port, "opencode.jsonc", foreignConfig, 0o600)
				if err := os.Chmod(port.directory, 0o755); err != nil {
					t.Fatal(err)
				}
				planned := desiredPlan(t, port, app.PlatformDesiredConnected)
				mutate := func() {
					switch drift {
					case "selected":
						if err := os.WriteFile(path, []byte(foreignConfig+" "), 0o600); err != nil {
							t.Fatal(err)
						}
					case "other":
						writeFixture(t, port, "opencode.json", `{"outside":true}`, 0o600)
					case "directory":
						if err := os.Chmod(port.directory, 0o700); err != nil {
							t.Fatal(err)
						}
					}
				}
				switch stage {
				case "before_apply":
					mutate()
				case "in_credential":
					c.beforeApply = mutate
				case "before_commit":
					port.beforeCommit = mutate
				case "before_rename":
					port.beforeRename = mutate
				}
				_, err := port.Apply(context.Background(), planned, c)
				assertCode(t, err, "opencode_apply_stale")
				want := foreignConfig
				if drift == "selected" {
					want += " "
				}
				if string(readFixture(t, path)) != want {
					t.Fatal("stale write reached target")
				}
				if stage == "before_apply" && c.calls != 0 {
					t.Fatal("stale reached coordinator")
				}
				entries, err := os.ReadDir(port.directory)
				if err != nil {
					t.Fatal(err)
				}
				for _, entry := range entries {
					if strings.HasPrefix(entry.Name(), ".w8ro-") {
						t.Fatal("temp leaked")
					}
				}
			})
		}
	}
}

func TestPlanAndErrorsNeverExposeKeyOrRawConfig(t *testing.T) {
	port, _, c := fixture(t)
	reconcile(t, port, c, app.PlatformDesiredConnected)
	inspected, err := port.Inspect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	planned, err := port.Plan(inspected, app.PlatformDesiredConnected)
	if err != nil {
		t.Fatal(err)
	}
	viewJSON, err := json.Marshal(planned.View())
	if err != nil {
		t.Fatal(err)
	}
	_, err = port.Apply(context.Background(), nil, c)
	for _, text := range []string{string(viewJSON), fmt.Sprintf("%v %+v %#v", inspected, inspected, inspected), fmt.Sprintf("%v %+v %#v", planned, planned, planned), fmt.Sprintf("%v %+v %#v", err, err, err)} {
		if strings.Contains(text, sentinelKey) || strings.Contains(text, port.directory) || strings.Contains(text, "apiKey") {
			t.Fatal("public carrier/error leaked private data")
		}
	}
	port.resolver.(*resolverStub).snapshot.Models[0].Name = "changed after Plan"
	if planned.(plan).models[0].Name != "Sentinel model" {
		t.Fatal("Plan shares mutable snapshot")
	}
}

func TestCredentialGenerationAndFailedRemovePreserveOrdering(t *testing.T) {
	port, _, coordinator := fixture(t)
	coordinator.key.Dispose()
	coordinator.key = nil
	port.entropy = bytes.NewReader(bytes.Repeat([]byte{0x5a}, 128))
	result := reconcile(t, port, coordinator, app.PlatformDesiredConnected)
	if result.CredentialAction != app.PlatformCredentialGenerated || result.Status != app.PlatformApplyChanged {
		t.Fatal("missing key not generated")
	}
	path := filepath.Join(port.directory, "opencode.jsonc")
	// Deterministic bytes represent a fixture-only generated key, never a real key.
	if !bytes.Contains(readFixture(t, path), []byte(strings.Repeat("5a", 32))) {
		t.Fatal("generated key not installed")
	}
	key, err := app.NewPlatformGatewayKey([]byte(strings.Repeat("5a", 32)))
	if err != nil {
		t.Fatal(err)
	}
	coordinator.key = key
	planned := desiredPlan(t, port, app.PlatformDesiredDisconnected)
	port.beforeCommit = func() {
		if err := os.WriteFile(path, append(readFixture(t, path), ' '), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	_, err = port.Apply(context.Background(), planned, coordinator)
	assertCode(t, err, "opencode_apply_stale")
	if coordinator.key == nil || coordinator.key.Validate() != nil {
		t.Fatal("failed config removal deleted credential")
	}
	port.beforeCommit = nil
	reconcile(t, port, coordinator, app.PlatformDesiredDisconnected)
	if coordinator.key != nil {
		t.Fatal("successful remove retained key")
	}
}

func opencodePermissionContext(t *testing.T, port *platformPort, private bool) context.Context {
	t.Helper()
	policy := fsperm.Policy{Owner: uint32(os.Geteuid()), Private: private}
	if private {
		info, err := os.Stat(port.directory)
		if err != nil {
			t.Fatal(err)
		}
		id, err := identity(info, true)
		if err != nil {
			t.Fatal(err)
		}
		policy.Primary = id.gid
	}
	return fsperm.WithTestPolicy(context.Background(), policy)
}

func TestGenerateGatewayKeyRejectsNilPortOrEntropy(t *testing.T) {
	var nilPort *platformPort
	if _, err := nilPort.generateGatewayKey(); err == nil {
		t.Fatal("nil port generated key")
	} else {
		assertCode(t, err, "opencode_apply_unavailable")
	}
	emptyPort := &platformPort{}
	if _, err := emptyPort.generateGatewayKey(); err == nil {
		t.Fatal("nil entropy generated key")
	} else {
		assertCode(t, err, "opencode_apply_unavailable")
	}
}

func TestAppendQuotedBytesRoundTripsRFC8259(t *testing.T) {
	samples := [][]byte{
		[]byte("plain-ascii-key-123"),
		[]byte(`quote"backslash\slash/`),
		[]byte("ctrl:\x00\x01\x08\x0c\n\r\t\x1f"),
		[]byte("utf8:\U0001F600-alpha"),
	}
	for _, sample := range samples {
		encoded, err := appendQuotedBytes(nil, sample)
		if err != nil {
			t.Fatalf("appendQuotedBytes(%q) error = %v", sample, err)
		}
		var decoded string
		if err := json.Unmarshal(encoded, &decoded); err != nil {
			t.Fatalf("json.Unmarshal(%s) error = %v", encoded, err)
		}
		if !bytes.Equal([]byte(decoded), sample) {
			t.Fatalf("round-trip mismatch: got %q, want %q", decoded, sample)
		}
	}
	if _, err := appendQuotedBytes(nil, []byte{0xff, 0xfe}); err == nil {
		t.Fatal("invalid UTF-8 was accepted")
	}
}

func TestInsertMemberClearsInsertionBuffer(t *testing.T) {
	pair := []byte(`"w8ro.com":{"settings":{"apiKey":"SENTINEL_CLEAR_BUFFER_KEY"}}`)
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{"multiline", "{\n  \"other\": 1\n}\n"},
		{"inline", `{"other": 1}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, err := parseJSONC([]byte(tc.raw))
			if err != nil {
				t.Fatal(err)
			}
			backing := make([]byte, 0, len(pair)+32)
			out := insertMemberInto([]byte(tc.raw), root.object, pair, backing)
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
