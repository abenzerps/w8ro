package openclaw

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/abenzerps/w8ro/internal/app"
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
	port, _, _, path, _ := modelSyncFixture(t)
	port.configLstat = foreignStat(path)
	value, err := port.InspectConnection(context.Background(), probe)
	if err != nil || value.View().EndpointVisibility != app.PlatformEndpointMisconfigured || value.View().ConnectionIssue != app.PlatformIssueConfigUnsafe || probe.calls != 0 {
		t.Fatalf("foreign-owner admission: %v %v calls=%d", value, err, probe.calls)
	}
}

func TestActionReasonsMatchSnapshotPlanAdmission(t *testing.T) {
	for _, mode := range []string{"missing", "empty", "usable_lkg", "fresh", "absent", "unsafe"} {
		t.Run(mode, func(t *testing.T) {
			port, coord, validator, path, _ := modelSyncFixture(t)
			snapshot := ModelSnapshot{Available: true, Models: presentationSyncModels()}
			switch mode {
			case "missing":
				snapshot = ModelSnapshot{}
			case "empty":
				snapshot.Models = nil
			case "usable_lkg":
				snapshot.ModelSyncUnavailable = true
			case "absent":
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				snapshot = ModelSnapshot{}
			case "unsafe":
				if err := os.Chmod(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			port.resolver = staticTestResolver{snapshot: snapshot}
			inspected, err := port.InspectConnection(context.Background(), coord)
			if err != nil {
				t.Fatal(err)
			}
			view := inspected.View()
			want := app.PlatformActionBlockReason("")
			if mode == "missing" || mode == "empty" || mode == "absent" {
				want = app.PlatformActionModelsUnavailable
			}
			if view.Validate() != nil || view.ConnectedActionReason != want || view.DisconnectedActionReason != "" {
				t.Fatalf("view=%+v", view)
			}
			calls := coord.withCalls
			if _, err := port.Plan(inspected, "SENTINEL_INVALID_DESIRED"); err == nil || err.Error() != "openclaw_plan_invalid" {
				t.Fatal("invalid desired masked by action fact")
			}
			for _, desired := range []app.PlatformDesiredState{app.PlatformDesiredConnected, app.PlatformDesiredDisconnected} {
				_, err := port.Plan(inspected, desired)
				blocked := mode == "unsafe" || desired == app.PlatformDesiredConnected && want != ""
				if (err != nil) != blocked {
					t.Fatalf("Plan(%s)=%v", desired, err)
				}
			}
			if coord.withCalls != calls || validator.calls != 0 {
				t.Fatal("projection or Plan performed I/O")
			}
		})
	}
}
