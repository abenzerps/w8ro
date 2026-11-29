package hermes

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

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
	home := t.TempDir()
	path := writeHermesConfig(t, home, "config.yaml", "providers: {}\n")
	adapter := mustAdapter(t, home)
	port, err := newPlatformPort(adapter)
	if err != nil {
		t.Fatal(err)
	}
	adapter.lstatFn = foreignStat(path)
	value, err := port.(app.PlatformConnectionInspector).InspectConnection(context.Background(), probe)
	if err != nil || value.View().EndpointVisibility != app.PlatformEndpointMisconfigured || value.View().ConnectionIssue != app.PlatformIssueConfigUnsafe || probe.calls != 0 {
		t.Fatalf("foreign-owner admission: %v %v calls=%d", value, err, probe.calls)
	}
}

func TestConnectionHealthDirectoryIOFailureRemainsUnavailable(t *testing.T) {
	home := t.TempDir()
	writeHermesConfig(t, home, "config.yaml", "providers: {}\n")
	adapter := mustAdapter(t, home)
	port, err := newPlatformPort(adapter)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	adapter.lstatFn = func(path string) (os.FileInfo, error) {
		if path == filepath.Join(home, ".hermes") {
			calls++
			if calls == 2 {
				return nil, errors.New("SENTINEL_IO_FAILURE")
			}
		}
		return os.Lstat(path)
	}
	probe := &healthAccessProbe{}
	value, err := port.(app.PlatformConnectionInspector).InspectConnection(context.Background(), probe)
	if err == nil || value != nil || probe.calls != 0 || err.Error() != "hermes_inspect_unavailable" {
		t.Fatalf("I/O error misclassified: %v %v", value, err)
	}
}

func TestLegacyJSONHealthMatchesYAMLAndDualCredentialParity(t *testing.T) {
	for shape := 0; shape < 3; shape++ {
		for _, dual := range []bool{false, true} {
			for _, test := range []struct {
				name, scalar          string
				issue                 app.PlatformConnectionIssue
				wide, invalidEndpoint bool
			}{
				{name: "healthy", scalar: `"` + applyKeySentinel + `"`},
				{name: "escaped", scalar: `"SENTINEL_APPLY_\u004bEY_0123456789"`},
				{name: "key_before_identity", scalar: `"` + applyKeySentinel + `"`},
				{name: "wrong", scalar: `"SENTINEL_WRONG_KEY"`, issue: app.PlatformIssueKeyMismatch},
				{name: "missing", issue: app.PlatformIssueKeyMissing},
				{name: "empty", scalar: `""`, issue: app.PlatformIssueKeyMissing},
				{name: "null", scalar: `null`, issue: app.PlatformIssueKeyMissing},
				{name: "wide", scalar: `"` + applyKeySentinel + `"`, wide: true, issue: app.PlatformIssueConfigPermissions},
				{name: "wrong_before_permissions", scalar: `"SENTINEL_WRONG_KEY"`, wide: true, issue: app.PlatformIssueKeyMismatch},
				{name: "missing_before_permissions", wide: true, issue: app.PlatformIssueKeyMissing},
				{name: "invalid_before_missing", scalar: `""`, invalidEndpoint: true, issue: app.PlatformIssueConfigInvalid},
				{name: "non_string", scalar: `false`, issue: app.PlatformIssueConfigInvalid},
				{name: "overflow", scalar: `"` + strings.Repeat("S", maxCredentialBytes+1) + `"`, issue: app.PlatformIssueConfigInvalid},
			} {
				t.Run(fmt.Sprintf("shape_%d/dual_%t/%s", shape, dual, test.name), func(t *testing.T) {
					home := t.TempDir()
					raw := jsonCredentialShapes(test.scalar)[shape]
					if test.name == "key_before_identity" {
						raw = strings.Replace(raw, `,"api_key":`+test.scalar, "", 1)
						marker := `"w8ro.com":{`
						if shape == 1 {
							marker = `"providers":[{`
						}
						if shape == 2 {
							marker = `"custom_providers":[{`
						}
						raw = strings.Replace(raw, marker, marker+`"api_key":`+test.scalar+`,`, 1)
					}
					if test.invalidEndpoint {
						raw = strings.ReplaceAll(raw, "127.0.0.1:8765", "127.0.0.1:9999")
					}
					if test.name == "escaped" {
						raw = strings.ReplaceAll(raw, `"api_key"`, `"\u0061pi_key"`)
						raw = strings.ReplaceAll(raw, `"id"`, `"\u0069d"`)
						raw = strings.ReplaceAll(raw, `"name"`, `"\u006eame"`)
						raw = strings.ReplaceAll(raw, `"w8ro.com"`, `"\u00778ro.com"`)
					}
					path := writeHermesConfig(t, home, "config.json", raw)
					if dual {
						writeHermesConfig(t, home, "config.yaml", "providers:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n    api_key: "+applyKeySentinel+"\n    transport: chat_completions\n")
					}
					if test.wide {
						if err := os.Chmod(path, 0o644); err != nil {
							t.Fatal(err)
						}
					}
					before := mustReadFile(t, path)
					defer clear(before)
					info, err := os.Stat(path)
					if err != nil {
						t.Fatal(err)
					}
					adapter := mustAdapter(t, home)
					rawInspection, err := adapter.Inspect(context.Background())
					if err != nil {
						t.Fatal(err)
					}
					snapshot, _ := rawInspection.Snapshot()
					wantRaw := EndpointVisible
					if test.invalidEndpoint || dual && (test.name != "healthy" && test.name != "escaped" && test.name != "key_before_identity" && test.name != "wide") {
						wantRaw = EndpointMisconfigured
					}
					if snapshot.EndpointVisibility != wantRaw {
						t.Fatalf("raw parity visibility=%s, want %s", snapshot.EndpointVisibility, wantRaw)
					}
					portValue, err := newPlatformPort(adapter)
					if err != nil {
						t.Fatal(err)
					}
					key := mustGatewayKey(t, applyKeySentinel)
					defer key.Dispose()
					inspected, err := portValue.(app.PlatformConnectionInspector).InspectConnection(context.Background(), templateCredentialCoordinator{key: key})
					if err != nil {
						t.Fatal(err)
					}
					view := inspected.View()
					wantVisibility := app.PlatformEndpointVisible
					if test.issue != "" {
						wantVisibility = app.PlatformEndpointMisconfigured
					}
					reason := app.PlatformActionUnsupportedConfigFormat
					if shape == 0 {
						reason = ""
					}
					if view.Validate() != nil || view.EndpointVisibility != wantVisibility || view.ConnectionIssue != test.issue || view.ConnectedActionReason != reason || view.DisconnectedActionReason != reason {
						t.Fatalf("wrong health/operation facts: %+v", view)
					}
					for _, desired := range []DesiredState{DesiredConnected, DesiredDisconnected} {
						_, err := adapter.Plan(inspected.(InspectResult), desired)
						if shape != 0 {
							assertCode(t, err, CodeApplyUnsupported)
						} else if err != nil {
							t.Fatal(err)
						}
					}
					after := mustReadFile(t, path)
					defer clear(after)
					afterInfo, err := os.Stat(path)
					if err != nil {
						t.Fatal(err)
					}
					if !bytes.Equal(before, after) || !os.SameFile(info, afterInfo) || info.Mode() != afterInfo.Mode() || !info.ModTime().Equal(afterInfo.ModTime()) {
						t.Fatal("read-only inspection changed source bytes or metadata")
					}
					output := fmt.Sprintf("%v %+v %#v", view, view, view)
					for _, forbidden := range []string{applyKeySentinel, "SENTINEL_WRONG_KEY", path} {
						if strings.Contains(output, forbidden) {
							t.Fatal("public view exposed private source")
						}
					}
				})
			}
		}
	}
}
