package hermes

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
)

func TestConnectionInspectionAbsentAndUnownedSkipCredentials(t *testing.T) {
	for _, shape := range []string{"absent", "yaml", "json", "dual"} {
		t.Run(shape, func(t *testing.T) {
			home := t.TempDir()
			if shape == "yaml" || shape == "dual" {
				writeHermesConfig(t, home, "config.yaml", "providers: {}\n")
			}
			if shape == "json" || shape == "dual" {
				writeHermesConfig(t, home, "config.json", `{"providers":{}}`)
			}
			probe := &healthAccessProbe{}
			port := &platformPort{adapter: mustAdapter(t, home)}
			value, err := port.InspectConnection(context.Background(), probe)
			if err != nil {
				t.Fatal(err)
			}
			view := value.View()
			presence := app.PlatformPresencePresent
			if shape == "absent" {
				presence = app.PlatformPresenceAbsent
			}
			if view.Validate() != nil || view.Presence != presence || view.EndpointVisibility != app.PlatformEndpointAbsent || view.ConnectionIssue != "" || view.ModelList != app.PlatformModelListNotConnected || probe.calls != 0 {
				t.Fatalf("unowned inspection: %+v calls=%d", view, probe.calls)
			}
		})
	}
}

func TestConnectionInspectionRequiresValidContextAndPort(t *testing.T) {
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	adapter := mustAdapter(t, t.TempDir())
	adapter.lstatFn = func(string) (os.FileInfo, error) {
		t.Fatal("invalid request reached file inspection")
		return nil, os.ErrNotExist
	}
	for _, test := range []struct {
		name string
		port *platformPort
		ctx  context.Context
	}{
		{"nil_port", nil, context.Background()},
		{"nil_adapter", &platformPort{}, context.Background()},
		{"nil_context", &platformPort{adapter: adapter}, nil},
		{"canceled", &platformPort{adapter: adapter}, canceled},
	} {
		t.Run(test.name, func(t *testing.T) {
			value, err := test.port.InspectConnection(test.ctx, &healthAccessProbe{})
			if value != nil || err == nil || err.Error() != string(CodeUnavailable) {
				t.Fatalf("invalid request: %v %v", value, err)
			}
		})
	}
}

func TestConnectionInspectionRejectsUnsafeHomeBeforeConfigFiles(t *testing.T) {
	for _, shape := range []string{"wide_directory", "symlink", "regular_file"} {
		t.Run(shape, func(t *testing.T) {
			home := t.TempDir()
			dir := filepath.Join(home, ".hermes")
			switch shape {
			case "wide_directory":
				writeHermesConfig(t, home, "config.yaml", "providers: {}\n")
				if err := os.Chmod(dir, 0o755); err != nil {
					t.Fatal(err)
				}
			case "symlink":
				if err := os.Symlink(t.TempDir(), dir); err != nil {
					t.Fatal(err)
				}
			case "regular_file":
				if err := os.WriteFile(dir, []byte("SENTINEL_NOT_A_DIRECTORY"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			adapter := mustAdapter(t, home)
			adapter.lstatFn = func(path string) (os.FileInfo, error) {
				if filepath.Base(path) != ".hermes" {
					t.Fatal("unsafe home reached config file inspection")
				}
				return os.Lstat(path)
			}
			probe := &healthAccessProbe{}
			value, err := (&platformPort{adapter: adapter}).InspectConnection(context.Background(), probe)
			if err != nil {
				t.Fatal(err)
			}
			result := value.(InspectResult)
			if result.View().Validate() != nil || result.View().EndpointVisibility != app.PlatformEndpointMisconfigured || result.issue != app.PlatformIssueConfigUnsafe || result.unsafeCode != CodeHomeUnsafe || probe.calls != 0 {
				t.Fatalf("unsafe home: %v calls=%d", result.View(), probe.calls)
			}
		})
	}
}

func TestConnectionInspectionPreservesFileCheckAndRereadFailures(t *testing.T) {
	for _, stage := range []string{"directory_io", "identity_io", "inspect_io", "reread_missing", "reread_changed"} {
		t.Run(stage, func(t *testing.T) {
			home := t.TempDir()
			path := writeHermesConfig(t, home, "config.yaml", "providers:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n    transport: chat_completions\n    api_key: "+applyKeySentinel+"\n")
			adapter := mustAdapter(t, home)
			fileCalls := 0
			adapter.lstatFn = func(target string) (os.FileInfo, error) {
				if stage == "directory_io" && target == filepath.Dir(path) {
					return nil, errors.New("SENTINEL_DIRECTORY_IO")
				}
				info, err := os.Lstat(target)
				if target != path {
					return info, err
				}
				fileCalls++
				if stage == "identity_io" && fileCalls == 1 || stage == "inspect_io" && fileCalls == 2 {
					return nil, errors.New("SENTINEL_CONFIG_IO")
				}
				if fileCalls == 4 {
					switch stage {
					case "reread_missing":
						if err := os.Remove(path); err != nil {
							t.Fatal(err)
						}
					case "reread_changed":
						if err := os.WriteFile(path, []byte("providers: {}\n"), 0o600); err != nil {
							t.Fatal(err)
						}
					}
				}
				return info, err
			}
			probe := &healthAccessProbe{}
			value, err := (&platformPort{adapter: adapter}).InspectConnection(context.Background(), probe)
			code := CodeUnavailable
			if stage == "reread_changed" {
				code = CodeApplyStale
			}
			if value != nil || err == nil || err.Error() != string(code) || probe.calls != 0 {
				t.Fatalf("file failure: %v %v calls=%d", value, err, probe.calls)
			}
		})
	}
}

type connectionCoordinatorScript struct {
	app.PlatformCredentialCoordinator
	key                *app.PlatformGatewayKey
	mode               string
	cancel             context.CancelFunc
	calls              int
	generationRejected bool
}

func (c *connectionCoordinatorScript) WithGatewayKey(_ context.Context, id string, validate func(*app.PlatformGatewayKey) error, generate func() (*app.PlatformGatewayKey, error), apply func(*app.PlatformGatewayKey, app.PlatformCredentialAction) error) (app.PlatformCredentialAction, error) {
	c.calls++
	if id != PlatformID {
		return "", errors.New("unexpected_platform")
	}
	if c.mode == "generate" {
		key, err := generate()
		c.generationRejected = key == nil && isCode(err, CodeUnavailable)
		return "", err
	}
	if err := validate(c.key); err != nil {
		return "", err
	}
	action := app.PlatformCredentialReused
	if c.mode == "unexpected_action" {
		action = app.PlatformCredentialGenerated
	}
	if err := apply(c.key, action); err != nil {
		return "", err
	}
	if c.mode == "cancel" {
		c.cancel()
	}
	if c.mode == "error_after_callback" {
		return "", errors.New("SENTINEL_COORDINATOR_FAILURE")
	}
	return action, nil
}

func TestConnectionInspectionCoordinatorFailuresAndCancellation(t *testing.T) {
	for _, mode := range []string{"nil", "generate", "unexpected_action", "error_after_callback", "cancel", "catalog_unavailable"} {
		t.Run(mode, func(t *testing.T) {
			home := t.TempDir()
			raw := strings.TrimSuffix(jsonCredentialShapes(`"` + applyKeySentinel + `"`)[0], "}") + `,"models":["SENTINEL_OLD_MODEL"]}`
			writeHermesConfig(t, home, "config.json", raw)
			key := mustGatewayKey(t, applyKeySentinel)
			defer key.Dispose()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			probe := &connectionCoordinatorScript{key: key, mode: mode, cancel: cancel}
			var coordinator app.PlatformCredentialCoordinator = probe
			if mode == "nil" {
				coordinator = nil
			}
			value, err := (&platformPort{adapter: mustAdapter(t, home)}).InspectConnection(ctx, coordinator)
			if mode == "cancel" {
				if value != nil || err == nil || err.Error() != string(CodeUnavailable) {
					t.Fatalf("canceled callback: %v %v", value, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			view := value.View()
			issue, visibility := app.PlatformIssueKeyMissing, app.PlatformEndpointMisconfigured
			modelList := app.PlatformModelListBlocked
			if mode == "catalog_unavailable" {
				issue, visibility = "", app.PlatformEndpointVisible
				modelList = app.PlatformModelListUnavailable
			}
			if view.Validate() != nil || view.ConnectionIssue != issue || view.EndpointVisibility != visibility || view.ModelList != modelList {
				t.Fatalf("coordinator result: %+v", view)
			}
			wantCalls := 1
			if mode == "nil" {
				wantCalls = 0
			}
			if probe.calls != wantCalls {
				t.Fatalf("coordinator calls=%d, want %d", probe.calls, wantCalls)
			}
			if mode == "generate" && !probe.generationRejected {
				t.Fatal("inspection permitted key generation")
			}
		})
	}
}
