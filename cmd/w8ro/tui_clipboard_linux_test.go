//go:build linux

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/tui"
)

type fakeLinuxFileInfo struct {
	name string
	dir  bool
}

func (f fakeLinuxFileInfo) Name() string       { return f.name }
func (f fakeLinuxFileInfo) Size() int64        { return 0 }
func (f fakeLinuxFileInfo) Mode() fs.FileMode  { return 0o755 }
func (f fakeLinuxFileInfo) ModTime() time.Time { return time.Time{} }
func (f fakeLinuxFileInfo) IsDir() bool        { return f.dir }
func (f fakeLinuxFileInfo) Sys() any           { return nil }

func TestLinuxClipboardConfigRoutingAndSecretIsolation(t *testing.T) {
	const (
		sentinelKey   = "SENTINEL_API_KEY_cC_0123456789abcdef"
		sentinelState = "SENTINEL_STATE_0123456789abcdef"
		sentinelURL   = "https://accounts.google.com/o/oauth2/v2/auth?state=" + sentinelState
		wantNotice    = "Could not copy. Install wl-clipboard to copy: sudo apt install wl-clipboard"
	)

	if defaultTUIClipboardNoFallbackNotice != wantNotice {
		t.Fatalf("defaultTUIClipboardNoFallbackNotice = %q, want %q", defaultTUIClipboardNoFallbackNotice, wantNotice)
	}

	t.Run("composition_wires_linux_no_fallback_notice", func(t *testing.T) {
		home := t.TempDir()
		deps, cleanup := composeTUIHeaderForRoot(home, nil, nil, "")
		defer cleanup()
		if deps.ClipboardNoFallbackNotice != wantNotice {
			t.Fatalf("ClipboardNoFallbackNotice = %q, want %q", deps.ClipboardNoFallbackNotice, wantNotice)
		}
	})

	t.Run("wayland_with_wl_copy_writes_exact_payload", func(t *testing.T) {
		for _, payload := range []string{sentinelKey, sentinelURL} {
			var gotPath, gotText string
			var statPath string
			cfg := linuxClipboardConfig{
				getenv: func(key string) string {
					if key == "WAYLAND_DISPLAY" {
						return "wayland-0"
					}
					return ""
				},
				stat: func(path string) (fs.FileInfo, error) {
					statPath = path
					return fakeLinuxFileInfo{name: "wl-copy"}, nil
				},
				run: func(ctx context.Context, path string, text string) error {
					if ctx == nil {
						t.Fatal("nil context passed to run")
					}
					gotPath = path
					gotText = text
					return nil
				},
			}
			if err := cfg.write(context.Background(), payload); err != nil {
				t.Fatalf("write(%q) error = %v, want nil", payload, err)
			}
			if statPath != "/usr/bin/wl-copy" || gotPath != "/usr/bin/wl-copy" || gotText != payload {
				t.Fatalf("stat=%q run=(%q, %q), want (/usr/bin/wl-copy, %q)", statPath, gotPath, gotText, payload)
			}
		}
	})

	t.Run("wayland_missing_wl_copy_on_stat_returns_no_fallback_sentinel", func(t *testing.T) {
		runCalled := false
		cfg := linuxClipboardConfig{
			getenv: func(key string) string {
				if key == "WAYLAND_DISPLAY" {
					return "wayland-0"
				}
				return ""
			},
			stat: func(path string) (fs.FileInfo, error) {
				if path != "/usr/bin/wl-copy" {
					t.Fatalf("stat path = %q, want /usr/bin/wl-copy", path)
				}
				return nil, fs.ErrNotExist
			},
			run: func(context.Context, string, string) error {
				runCalled = true
				return nil
			},
		}
		err := cfg.write(context.Background(), sentinelKey)
		if runCalled {
			t.Fatal("missing wl-copy on stat unexpectedly invoked run")
		}
		if !errors.Is(err, tui.ErrClipboardNoFallback) {
			t.Fatalf("err = %v, want %v", err, tui.ErrClipboardNoFallback)
		}
		if err.Error() != "clipboard_unavailable" || strings.Contains(err.Error(), sentinelKey) {
			t.Fatalf("unexpected error string: %q", err.Error())
		}
	})

	t.Run("wayland_wl_copy_runtime_failure_falls_back_without_leaking_secret", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			statFn  func(string) (fs.FileInfo, error)
			runErr  error
			payload string
		}{
			{
				name:    "run_error_with_key",
				statFn:  func(string) (fs.FileInfo, error) { return fakeLinuxFileInfo{name: "wl-copy"}, nil },
				runErr:  errors.New("wl-copy failed: " + sentinelKey),
				payload: sentinelKey,
			},
			{
				name:    "run_error_with_oauth_url",
				statFn:  func(string) (fs.FileInfo, error) { return fakeLinuxFileInfo{name: "wl-copy"}, nil },
				runErr:  errors.New("wl-copy failed: " + sentinelURL),
				payload: sentinelURL,
			},
			{
				name:    "run_enoent_falls_back",
				statFn:  func(string) (fs.FileInfo, error) { return fakeLinuxFileInfo{name: "wl-copy"}, nil },
				runErr:  fs.ErrNotExist,
				payload: sentinelKey,
			},
			{
				name:    "stat_permission_denied",
				statFn:  func(string) (fs.FileInfo, error) { return nil, fs.ErrPermission },
				payload: sentinelKey,
			},
			{
				name:    "stat_is_directory",
				statFn:  func(string) (fs.FileInfo, error) { return fakeLinuxFileInfo{name: "wl-copy", dir: true}, nil },
				payload: sentinelKey,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cfg := linuxClipboardConfig{
					getenv: func(key string) string {
						if key == "WAYLAND_DISPLAY" {
							return "wayland-0"
						}
						return ""
					},
					stat: tc.statFn,
					run:  func(context.Context, string, string) error { return tc.runErr },
				}
				err := cfg.write(context.Background(), tc.payload)
				if !errors.Is(err, errTUIClipboardFailed) {
					t.Fatalf("err = %v, want %v", err, errTUIClipboardFailed)
				}
				if errors.Is(err, tui.ErrClipboardNoFallback) {
					t.Fatal("runtime failure unexpectedly suppressed terminal fallback")
				}
				if strings.Contains(err.Error(), sentinelKey) || strings.Contains(err.Error(), sentinelState) || strings.Contains(err.Error(), sentinelURL) {
					t.Fatalf("error text leaked secret/URL: %q", err.Error())
				}
			})
		}
	})

	t.Run("non_wayland_environments_keep_terminal_fallback", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			env  map[string]string
		}{
			{"headless_server", map[string]string{}},
			{"ssh_session", map[string]string{"SSH_CONNECTION": "1.2.3.4 1 2 22", "SSH_TTY": "/dev/pts/0"}},
			{"x11_only", map[string]string{"DISPLAY": ":0"}},
			{"whitespace_wayland", map[string]string{"WAYLAND_DISPLAY": " \t "}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				statCalled := false
				runCalled := false
				cfg := linuxClipboardConfig{
					getenv: func(key string) string { return tc.env[key] },
					stat: func(string) (fs.FileInfo, error) {
						statCalled = true
						return nil, fs.ErrNotExist
					},
					run: func(context.Context, string, string) error {
						runCalled = true
						return nil
					},
				}
				err := cfg.write(context.Background(), sentinelKey)
				if !errors.Is(err, errTUIClipboardUnsupported) {
					t.Fatalf("err = %v, want %v", err, errTUIClipboardUnsupported)
				}
				if statCalled || runCalled {
					t.Fatalf("non-Wayland environment probed/ran wl-copy: stat=%t run=%t", statCalled, runCalled)
				}
			})
		}
	})

	t.Run("cancelled_or_nil_context_does_not_run", func(t *testing.T) {
		runCalled := false
		cfg := linuxClipboardConfig{
			getenv: func(string) string { return "wayland-0" },
			stat:   func(string) (fs.FileInfo, error) { return fakeLinuxFileInfo{name: "wl-copy"}, nil },
			run: func(context.Context, string, string) error {
				runCalled = true
				return nil
			},
		}
		cancelled, cancel := context.WithCancel(context.Background())
		cancel()
		for _, ctx := range []context.Context{nil, cancelled} {
			if err := cfg.write(ctx, sentinelKey); !errors.Is(err, errTUIClipboardFailed) {
				t.Fatalf("ctx=%v err = %v, want %v", ctx, err, errTUIClipboardFailed)
			}
		}
		if runCalled {
			t.Fatal("cancelled/nil context invoked clipboard command")
		}
	})
}

func TestRunLinuxClipboardCommandForkedDaemonStdinAndStdioIsolation(t *testing.T) {
	const (
		sentinelKey   = "SENTINEL_KEY_STDIN_cC+/=0123456789"
		sentinelState = "SENTINEL_STATE_STDIN_9876543210"
		sentinelURL   = "https://accounts.google.com/o/oauth2/v2/auth?state=" + sentinelState
	)

	for _, tc := range []struct {
		name    string
		payload string
	}{
		{"api_key", sentinelKey},
		{"oauth_url", sentinelURL},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			stdinFile := filepath.Join(dir, "stdin.out")
			argcFile := filepath.Join(dir, "argc.out")
			envFile := filepath.Join(dir, "env.out")
			fdsFile := filepath.Join(dir, "fds.out")
			pidFile := filepath.Join(dir, "bg.pid")
			bgReadyFile := filepath.Join(dir, "bg.ready")
			stopFIFO, stopHandle := newTestBackgroundStopFIFO(t, dir)
			scriptPath := filepath.Join(dir, "fake-wl-copy")

			// Simulate wl-copy: consume exact stdin, emit noisy stdout/stderr,
			// fork a long-lived background child inheriting stdout/stderr, and exit 0.
			script := fmt.Sprintf(`#!/bin/sh
cat > '%s'
printf '%%s' "$#" > '%s'
env > '%s'
printf '%%s\n%%s\n' "$(readlink /proc/$$/fd/1)" "$(readlink /proc/$$/fd/2)" > '%s'
printf 'noisy stdout must not reach TUI\n'
printf 'noisy stderr must not reach TUI\n' >&2
sh -c ': > "$2"; read _ < "$1"' _ '%s' '%s' &
printf '%%s' "$!" > '%s'
exit 0
`, stdinFile, argcFile, envFile, fdsFile, stopFIFO, bgReadyFile, pidFile)
			if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				stopTestBackgroundChild(stopHandle, pidFile, stopFIFO)
			})

			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			start := time.Now()
			if err := runLinuxClipboardCommand(ctx, scriptPath, tc.payload); err != nil {
				t.Fatalf("runLinuxClipboardCommand failed: %v", err)
			}
			if elapsed := time.Since(start); elapsed >= 1500*time.Millisecond {
				t.Fatalf("runLinuxClipboardCommand blocked on forked child: elapsed=%v", elapsed)
			}

			waitForTestMarkerFile(t, bgReadyFile, nil, 2*time.Second)
			assertTestBackgroundChildAlive(t, pidFile, stopFIFO)

			gotStdin, err := os.ReadFile(stdinFile)
			if err != nil {
				t.Fatal(err)
			}
			if string(gotStdin) != tc.payload {
				t.Fatalf("stdin = %q, want exact %q", string(gotStdin), tc.payload)
			}
			gotArgc, err := os.ReadFile(argcFile)
			if err != nil {
				t.Fatal(err)
			}
			if string(gotArgc) != "0" {
				t.Fatalf("argc = %q, want 0 (payload must never enter argv)", string(gotArgc))
			}
			gotEnv, err := os.ReadFile(envFile)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(gotEnv), tc.payload) || strings.Contains(string(gotEnv), sentinelState) {
				t.Fatal("payload or state leaked into child environment")
			}
			gotFds, err := os.ReadFile(fdsFile)
			if err != nil {
				t.Fatal(err)
			}
			if string(gotFds) != "/dev/null\n/dev/null\n" {
				t.Fatalf("stdout/stderr targets = %q, want /dev/null for both", string(gotFds))
			}
		})
	}
}

func TestRunLinuxClipboardCommandTimeoutCancelsBlockedChild(t *testing.T) {
	dir := t.TempDir()
	readyTmp := filepath.Join(dir, "ready.tmp")
	readyFile := filepath.Join(dir, "ready")
	scriptPath := filepath.Join(dir, "hang-wl-copy")
	script := fmt.Sprintf("#!/bin/sh\n: > '%s'\nmv '%s' '%s'\nexec sleep 30\n", readyTmp, readyTmp, readyFile)
	if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- runLinuxClipboardCommand(ctx, scriptPath, "SENTINEL_TIMEOUT_PAYLOAD")
	}()

	waitForTestMarkerFile(t, readyFile, done, 3*time.Second)
	cancelStart := time.Now()
	cancel()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("blocked clipboard command unexpectedly succeeded")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("blocked clipboard command did not stop after cancellation")
	}
	if elapsed := time.Since(cancelStart); elapsed >= 1500*time.Millisecond {
		t.Fatalf("blocked clipboard command did not cancel promptly: elapsed=%v", elapsed)
	}
}

func newTestBackgroundStopFIFO(t *testing.T, dir string) (string, *os.File) {
	t.Helper()
	fifoPath := filepath.Join(dir, "stop.fifo")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatal(err)
	}
	handle, err := os.OpenFile(fifoPath, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	return fifoPath, handle
}

func waitForTestMarkerFile(t *testing.T, markerPath string, earlyDone <-chan error, timeout time.Duration) {
	t.Helper()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := os.Stat(markerPath); err == nil {
			return
		}
		select {
		case err := <-earlyDone:
			t.Fatalf("child exited before marker %s appeared: err=%v", markerPath, err)
		case <-deadline.C:
			t.Fatalf("timed out waiting for marker %s", markerPath)
		case <-ticker.C:
		}
	}
}

func processMatchesToken(pid int, token string) bool {
	cmdline, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil {
		return false
	}
	return bytes.Contains(cmdline, []byte(token))
}

func assertTestBackgroundChildAlive(t *testing.T, pidFile string, token string) {
	t.Helper()
	raw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read background pid file: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 0 {
		t.Fatalf("invalid background pid %q", string(raw))
	}
	if !processMatchesToken(pid, token) {
		t.Fatalf("background child pid %d is not running expected fixture token", pid)
	}
}

func stopTestBackgroundChild(stopHandle *os.File, pidFile string, token string) {
	if stopHandle != nil {
		_, _ = stopHandle.Write([]byte("stop\n"))
		defer func() { _ = stopHandle.Close() }()
	}
	raw, err := os.ReadFile(pidFile)
	if err != nil {
		return
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 0 {
		return
	}
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if !processMatchesToken(pid, token) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Only signal if /proc/<pid>/cmdline still proves this exact test fixture process.
	if processMatchesToken(pid, token) {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
}
