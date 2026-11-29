package opencode

import (
	"context"
	"errors"
	"github.com/abenzerps/w8ro/internal/app"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

type foreignOwnerInfo struct {
	os.FileInfo
	stat syscall.Stat_t
}

func (i foreignOwnerInfo) Sys() any { return &i.stat }
func foreignStat(target string) func(string) (os.FileInfo, error) {
	return func(path string) (os.FileInfo, error) {
		info, err := os.Lstat(path)
		if err != nil || path != target {
			return info, err
		}
		stat := *info.Sys().(*syscall.Stat_t)
		stat.Uid++
		return foreignOwnerInfo{FileInfo: info, stat: stat}, nil
	}
}

type healthAccessProbe struct {
	app.PlatformCredentialCoordinator
	calls int
}

func (p *healthAccessProbe) WithGatewayKey(context.Context, string, func(*app.PlatformGatewayKey) error, func() (*app.PlatformGatewayKey, error), func(*app.PlatformGatewayKey, app.PlatformCredentialAction) error) (app.PlatformCredentialAction, error) {
	p.calls++
	return "", errors.New("unexpected_key_access")
}
func TestConnectionHealthRejectsForeignOwnerBeforeKeyAccess(t *testing.T) {
	probe := &healthAccessProbe{}
	port, _, c := fixture(t)
	reconcile(t, port, c, app.PlatformDesiredConnected)
	path := filepath.Join(port.directory, "opencode.jsonc")
	port.configLstat = foreignStat(path)
	value, err := port.InspectConnection(context.Background(), probe)
	if err != nil || value.View().EndpointVisibility != app.PlatformEndpointMisconfigured || value.View().ConnectionIssue != app.PlatformIssueConfigUnsafe || probe.calls != 0 {
		t.Fatalf("foreign-owner admission: %v %v calls=%d", value, err, probe.calls)
	}
}

func TestActionReasonsMatchConflictAndSnapshotPlanAdmission(t *testing.T) {
	for _, mode := range []string{"missing", "empty", "usable_lkg", "fresh", "absent", "conflict", "conflict_without_models", "unsafe"} {
		t.Run(mode, func(t *testing.T) {
			port, resolver, coord := fixture(t)
			path := writeFixture(t, port, "opencode.json", foreignConfig, 0o600)
			reconcile(t, port, coord, app.PlatformDesiredConnected)
			switch mode {
			case "missing", "absent", "conflict_without_models":
				resolver.snapshot = ModelSnapshot{}
			case "empty":
				resolver.snapshot.Models = nil
			case "usable_lkg":
				resolver.snapshot.ModelSyncUnavailable = true
			}
			if mode == "absent" {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "conflict" || mode == "conflict_without_models" {
				writeFixture(t, port, "opencode.jsonc", string(readFixture(t, path)), 0o600)
			}
			if mode == "unsafe" {
				if err := os.Chmod(port.directory, 0o777); err != nil {
					t.Fatal(err)
				}
			}
			inspected, err := port.InspectConnection(context.Background(), coord)
			if err != nil {
				t.Fatal(err)
			}
			want := app.PlatformActionBlockReason("")
			removeWant := want
			switch mode {
			case "missing", "empty", "absent":
				want = app.PlatformActionModelsUnavailable
			case "conflict", "conflict_without_models":
				want = app.PlatformActionConfigConflict
				removeWant = want
			}
			view := inspected.View()
			if view.Validate() != nil || view.ConnectedActionReason != want || view.DisconnectedActionReason != removeWant {
				t.Fatalf("view=%+v", view)
			}
			calls, keys := resolver.calls, coord.calls
			if _, err := port.Plan(inspected, "SENTINEL_INVALID_DESIRED"); err == nil || err.Error() != "opencode_plan_invalid" {
				t.Fatal("invalid desired masked by action fact")
			}
			if mode != "unsafe" {
				foreign := inspected.(inspection)
				foreign.source.directory = "/SENTINEL_FOREIGN_SOURCE"
				if _, err := port.Plan(foreign, app.PlatformDesiredConnected); err == nil || err.Error() != "opencode_plan_invalid" {
					t.Fatal("foreign source masked by action fact")
				}
			}
			for _, desired := range []app.PlatformDesiredState{app.PlatformDesiredConnected, app.PlatformDesiredDisconnected} {
				reason := want
				if desired == app.PlatformDesiredDisconnected {
					reason = removeWant
				}
				_, err := port.Plan(inspected, desired)
				if (err != nil) != (mode == "unsafe" || reason != "") {
					t.Fatalf("Plan(%s)=%v", desired, err)
				}
			}
			if resolver.calls != calls || coord.calls != keys {
				t.Fatal("projection or Plan accessed resolver/key")
			}
		})
	}
}

func TestRawUnsafeSourceSuppressesActionReasons(t *testing.T) {
	port, resolver, coord := fixture(t)
	writeFixture(t, port, "opencode.json", foreignConfig, 0o600)
	reconcile(t, port, coord, app.PlatformDesiredConnected)
	resolver.snapshot = ModelSnapshot{}
	if err := os.Chmod(port.directory, 0o777); err != nil {
		t.Fatal(err)
	}
	raw, err := port.Inspect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !raw.(inspection).source.unsafeDirectory || raw.View().ConnectedActionReason != "" || raw.View().DisconnectedActionReason != "" {
		t.Fatal("raw unsafe Inspect projected blockers")
	}
	// This real raw inspection has no usable snapshot. Hiding its reason in
	// View must not let its connected Plan bypass the model requirement.
	for _, desired := range []app.PlatformDesiredState{app.PlatformDesiredConnected, app.PlatformDesiredDisconnected} {
		_, err := port.Plan(raw, desired)
		if desired == app.PlatformDesiredConnected {
			var typed *app.PlatformError
			if !errors.As(err, &typed) || typed.Code() != "opencode_plan_invalid" {
				t.Fatalf("raw unavailable Plan(%s) = %v", desired, err)
			}
		} else if err != nil {
			t.Fatal(err)
		}
	}
	validModels := []ModelDescriptor{{ID: "SENTINEL_MODEL", Name: "Sentinel model"}}
	for _, guard := range []string{"source", "issue", "both"} {
		for _, conflict := range []bool{false, true} {
			for _, snapshotCase := range []struct {
				name     string
				snapshot ModelSnapshot
			}{
				{name: "unavailable"},
				{name: "empty", snapshot: ModelSnapshot{Available: true}},
				{name: "invalid", snapshot: ModelSnapshot{Available: true, Models: []ModelDescriptor{{Name: "Sentinel invalid model"}}}},
				{name: "valid", snapshot: ModelSnapshot{Available: true, Models: validModels}},
				{name: "usable_lkg", snapshot: ModelSnapshot{Available: true, ModelSyncUnavailable: true, Models: validModels}},
			} {
				name := guard + "/" + snapshotCase.name
				if conflict {
					name += "/conflict"
				}
				t.Run(name, func(t *testing.T) {
					value := raw.(inspection)
					value.source.unsafeDirectory = guard != "issue"
					value.source.conflict = conflict
					value.snapshot = snapshotCase.snapshot
					if guard != "source" {
						value.view.ConnectionIssue = app.PlatformIssueConfigUnsafe
						value.unsafeCode = "opencode_apply_unavailable"
					}
					view := value.View()
					if view.ConnectedActionReason != "" || view.DisconnectedActionReason != "" {
						t.Fatal("unsafe source projected action reasons")
					}
					for _, desired := range []app.PlatformDesiredState{app.PlatformDesiredConnected, app.PlatformDesiredDisconnected} {
						_, err := port.Plan(value, desired)
						want := app.PlatformErrorCode("")
						if guard != "source" {
							want = value.unsafeCode
						} else if conflict || desired == app.PlatformDesiredConnected && (snapshotCase.name == "unavailable" || snapshotCase.name == "empty" || snapshotCase.name == "invalid") {
							want = "opencode_plan_invalid"
						}
						if want == "" {
							if err != nil {
								t.Fatal(err)
							}
							continue
						}
						var typed *app.PlatformError
						if !errors.As(err, &typed) || typed.Code() != want {
							t.Fatalf("Plan(%s) = %v, want %s", desired, err, want)
						}
					}
					if _, err := port.Plan(value, "SENTINEL_INVALID_DESIRED"); err == nil || err.Error() != "opencode_plan_invalid" {
						t.Fatal("unsafe projection masked invalid desired state")
					}
				})
			}
		}
	}
	probe := &healthAccessProbe{}
	public, err := port.InspectConnection(context.Background(), probe)
	if err != nil || public.View().ConnectionIssue != app.PlatformIssueConfigUnsafe || public.View().ConnectedActionReason != "" || public.View().DisconnectedActionReason != "" || probe.calls != 0 {
		t.Fatal("unsafe public inspection changed admission")
	}
	for _, desired := range []app.PlatformDesiredState{app.PlatformDesiredConnected, app.PlatformDesiredDisconnected} {
		_, err := port.Plan(public, desired)
		var typed *app.PlatformError
		if !errors.As(err, &typed) || typed.Code() != "opencode_apply_unavailable" || probe.calls != 0 {
			t.Fatal("public unsafe Plan changed typed rejection or reached key access")
		}
	}
	// A usable raw snapshot permits the existing Plan path; Apply still refuses
	// the unsafe target before any credential callback.
	resolver.snapshot = ModelSnapshot{Available: true, Models: []ModelDescriptor{{ID: "SENTINEL_MODEL", Name: "Sentinel model"}}}
	raw, err = port.Inspect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	plan, err := port.Plan(raw, app.PlatformDesiredConnected)
	if err != nil {
		t.Fatal(err)
	}
	calls := coord.calls
	_, err = port.Apply(context.Background(), plan, coord)
	if err == nil || err.Error() != "opencode_apply_unavailable" || coord.calls != calls {
		t.Fatal("unsafe Apply reached credential access")
	}
}
