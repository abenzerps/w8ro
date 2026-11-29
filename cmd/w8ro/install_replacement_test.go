package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/lifecycle"
	w8runtime "github.com/abenzerps/w8ro/internal/runtime"
)

func TestInstallPendingRecordDoesNotAffectServiceStart(t *testing.T) {
	c := installCommandFixture(t)
	t.Setenv("HOME", c.installer.Home)
	raw, err := os.ReadFile(c.installer.Source)
	if err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(c.installer.Home, ".local", "bin")
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{"w8ro": raw, ".w8ro.previous": []byte("SENTINEL_PREVIOUS"), ".w8ro.previous.new": raw} {
		mode := os.FileMode(0600)
		if name == "w8ro" {
			mode = 0700
		}
		if err := os.WriteFile(filepath.Join(directory, name), data, mode); err != nil {
			t.Fatal(err)
		}
	}
	enablement := ""
	if strings.HasPrefix(c.installer.Platform, "linux/") {
		enablement = "disabled"
	}
	id := c.installer.Candidate
	record := fmt.Sprintf(`{"schema":1,"prior":{"lifecycle":"installed_loaded_running","enablement":%q},"from":{"sha256":"%x","version":%q,"revision":%q,"legacy":false},"to":{"sha256":"%s","version":"v1.5.0","revision":"sentinel"},"stage":".w8ro.stage.0123456789abcdef0123456789abcdef","started_at":"2026-01-01T00:00:00Z"}`+"\n", enablement, sha256.Sum256(raw), id.Version, id.Revision, strings.Repeat("0", 64))
	journal := filepath.Join(directory, ".w8ro.txn")
	if err := os.WriteFile(journal, []byte(record), 0600); err != nil {
		t.Fatal(err)
	}
	fake := &serviceCLIFakeService{report: defaultServiceFakeReport()}
	var out, stderr bytes.Buffer
	if code := runServiceCommand([]string{"start"}, &out, &stderr, &serviceCLIFakeComposer{service: fake}); code != 0 {
		t.Fatal(code, stderr.String())
	}
	for name, want := range map[string][]byte{".w8ro.txn": []byte(record), ".w8ro.previous": []byte("SENTINEL_PREVIOUS"), ".w8ro.previous.new": raw} {
		actual, err := os.ReadFile(filepath.Join(directory, name))
		if err != nil || !bytes.Equal(actual, want) {
			t.Fatal("service changed lifecycle file", name, err)
		}
	}
	service := c.installer.Service.(*installCommandFakeService)
	service.report = w8runtime.StatusReport{Lifecycle: w8runtime.StatusInstalledLoadedRunning, Enablement: w8runtime.Enablement(enablement)}
	out.Reset()
	if code := runInstallCommand([]string{"--no-launch"}, strings.NewReader(""), &out, &stderr, c); code != 0 {
		t.Fatal(code, out.String())
	}
	if !strings.Contains(out.String(), "Recovered the interrupted update;") {
		t.Fatal("recovery absent", out.String())
	}
	if _, err := os.Stat(journal); !os.IsNotExist(err) {
		t.Fatal("record not recovered", err)
	}
}
func TestInstallReplacementOutput(t *testing.T) {
	for _, kind := range []string{"replacement", "rollback", "rollback-interrupted", "rollback-failed-interrupted", "post-commit-service", "unknown-record", "installed-invalid"} {
		t.Run(kind, func(t *testing.T) {
			c := installCommandFixture(t)
			directory := filepath.Join(c.installer.Home, ".local", "bin")
			if err := os.MkdirAll(directory, 0700); err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(directory, "w8ro")
			if kind == "unknown-record" {
				if err := os.WriteFile(filepath.Join(directory, ".w8ro.txn"), []byte("{}\n"), 0600); err != nil {
					t.Fatal(err)
				}
			} else {
				old, err := os.ReadFile(c.installer.Source)
				if err != nil {
					t.Fatal(err)
				}
				old = append(old, 0)
				if err := os.WriteFile(target, old, 0700); err != nil {
					t.Fatal(err)
				}
				service := c.installer.Service.(*installCommandFakeService)
				if strings.HasSuffix(kind, "interrupted") {
					ctx, guard := lifecycle.NewSignalContext(context.Background())
					c.context = func() (context.Context, func()) { return ctx, guard.Cancel }
					service.onStop = func() { guard.Receive() }
				}
				service.report.Lifecycle = w8runtime.StatusInstalledLoadedRunning
				if kind == "post-commit-service" {
					service.report.Lifecycle = w8runtime.StatusNotInstalled
					service.failInstall = true
				}
				if strings.HasPrefix(c.installer.Platform, "linux/") {
					service.report.Enablement = w8runtime.EnablementDisabled
				}
				c.installer.Candidate = lifecycle.Identity{Version: "v1.5.0", Revision: "new"}
				c.installer.Run = func(_ context.Context, path string, _ []string) ([]byte, int, error) {
					id := c.installer.Candidate
					if path == target {
						if kind == "installed-invalid" {
							return []byte("invalid"), 0, nil
						}
						id = lifecycle.Identity{Version: "v1.4.2", Revision: "old"}
					}
					raw, _ := json.Marshal(map[string]any{"schema_version": 1, "version": id.Version, "revision": id.Revision})
					return raw, 0, nil
				}
				c.installer.Probe = func(context.Context) lifecycle.Health {
					if service.report.Lifecycle != w8runtime.StatusInstalledLoadedRunning {
						return lifecycle.Health{Refused: true}
					}
					raw, _ := os.ReadFile(target)
					id := c.installer.Candidate
					if bytes.Equal(raw, old) {
						id = lifecycle.Identity{Version: "v1.4.2", Revision: "old"}
						if kind == "rollback-failed-interrupted" {
							id = lifecycle.Identity{Version: "v9.0.0", Revision: "wrong"}
						}
					} else if strings.HasPrefix(kind, "rollback") {
						id = lifecycle.Identity{Version: "v9.0.0", Revision: "wrong"}
					}
					return lifecycle.Health{Valid: true, Ready: true, Serving: true, Identity: id}
				}
			}
			var out, stderr bytes.Buffer
			code := runInstallCommand([]string{"--no-launch"}, strings.NewReader(""), &out, &stderr, c)
			if kind == "replacement" {
				if code != 0 || !strings.Contains(out.String(), "Replaced binary at ~/.local/bin/w8ro") {
					t.Fatal(code, out.String())
				}
				return
			}
			if kind == "rollback-interrupted" {
				if code != 130 || !strings.Contains(out.String(), "Interrupted;") {
					t.Fatal(code, out.String())
				}
				return
			}
			if code != 1 {
				t.Fatal(code, out.String())
			}
			if kind == "rollback" {
				golden, err := os.ReadFile(filepath.Join("..", "..", "internal", "tui", "testdata", "lifecycle", "state10_rolled_back.golden"))
				if err != nil {
					t.Fatal(err)
				}
				text := "Health check failed; v1.4.2 restored. Retry later. (rolled_back)"
				if !bytes.Contains(golden, []byte(text)) || !strings.Contains(out.String(), text) {
					t.Fatal("rolled_back parity", out.String())
				}
			} else if kind == "rollback-failed-interrupted" {
				if !strings.Contains(out.String(), "(rollback_failed)") {
					t.Fatal(out.String())
				}
			} else if kind == "post-commit-service" {
				if !strings.Contains(out.String(), "Replaced binary at ~/.local/bin/w8ro") || !strings.Contains(out.String(), "(service_failed)") || strings.Contains(out.String(), "(rolled_back)") {
					t.Fatal(out.String())
				}
				source, _ := os.ReadFile(c.installer.Source)
				actual, _ := os.ReadFile(target)
				if !bytes.Equal(source, actual) {
					t.Fatal("post-commit service error restored old binary")
				}
			} else {
				if !strings.Contains(out.String(), "w8ro install: Run: rm ~/.local/bin/.w8ro.txn ~/.local/bin/w8ro\nw8ro install: Then: curl -fsSL https://w8ro.com/install.sh | sh\n") {
					t.Fatal("manual recovery absent", out.String())
				}
			}
		})
	}
}
