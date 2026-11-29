//go:build linux

package main

import (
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

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/tui"
)

func TestLinuxBrowserConfigDisplayURLAndErrorIsolation(t *testing.T) {
	const (
		sentinelState = "SENTINEL_BROWSER_STATE_0123456789abcdef"
		fullURL       = "https://accounts.google.com/o/oauth2/v2/auth?response_type=code&state=" + sentinelState
	)

	t.Run("wayland_or_x11_opens_exact_url", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			env  map[string]string
		}{
			{"wayland_only", map[string]string{"WAYLAND_DISPLAY": "wayland-0"}},
			{"display_only", map[string]string{"DISPLAY": ":0"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var statPath, gotPath, gotURL string
				cfg := linuxBrowserConfig{
					getenv: func(key string) string { return tc.env[key] },
					stat: func(path string) (fs.FileInfo, error) {
						statPath = path
						return fakeLinuxFileInfo{name: "xdg-open"}, nil
					},
					run: func(ctx context.Context, path string, rawURL string) error {
						if ctx == nil {
							t.Fatal("nil context passed to run")
						}
						gotPath = path
						gotURL = rawURL
						return nil
					},
				}
				if err := cfg.open(context.Background(), fullURL); err != nil {
					t.Fatalf("open() error = %v, want nil", err)
				}
				if statPath != "/usr/bin/xdg-open" || gotPath != "/usr/bin/xdg-open" || gotURL != fullURL {
					t.Fatalf("stat=%q run=(%q, %q), want (/usr/bin/xdg-open, %q)", statPath, gotPath, gotURL, fullURL)
				}
			})
		}
	})

	t.Run("no_display_or_non_https_returns_unsupported", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			env    map[string]string
			rawURL string
		}{
			{"no_display", map[string]string{}, fullURL},
			{"whitespace_display", map[string]string{"WAYLAND_DISPLAY": " ", "DISPLAY": "\t"}, fullURL},
			{"http_url", map[string]string{"WAYLAND_DISPLAY": "wayland-0"}, "http://example.invalid/oauth"},
			{"file_url", map[string]string{"DISPLAY": ":0"}, "file:///etc/passwd"},
			{"flag_like_url", map[string]string{"WAYLAND_DISPLAY": "wayland-0"}, "--help"},
			{"url_with_space", map[string]string{"WAYLAND_DISPLAY": "wayland-0"}, "https://example.invalid/auth bad"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				statCalled := false
				runCalled := false
				cfg := linuxBrowserConfig{
					getenv: func(key string) string { return tc.env[key] },
					stat: func(string) (fs.FileInfo, error) {
						statCalled = true
						return fakeLinuxFileInfo{name: "xdg-open"}, nil
					},
					run: func(context.Context, string, string) error {
						runCalled = true
						return nil
					},
				}
				err := cfg.open(context.Background(), tc.rawURL)
				if !errors.Is(err, errTUIBrowserUnsupported) {
					t.Fatalf("open() err = %v, want %v", err, errTUIBrowserUnsupported)
				}
				if statCalled || runCalled {
					t.Fatalf("unsupported case probed/ran xdg-open: stat=%t run=%t", statCalled, runCalled)
				}
			})
		}
	})

	t.Run("missing_or_failing_xdg_open_returns_safe_error", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			statFn func(string) (fs.FileInfo, error)
			runErr error
		}{
			{"missing_binary", func(string) (fs.FileInfo, error) { return nil, fs.ErrNotExist }, nil},
			{"directory", func(string) (fs.FileInfo, error) { return fakeLinuxFileInfo{name: "xdg-open", dir: true}, nil }, nil},
			{"exec_failed_with_url_in_cause", func(string) (fs.FileInfo, error) { return fakeLinuxFileInfo{name: "xdg-open"}, nil }, errors.New("failed to open " + fullURL)},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cfg := linuxBrowserConfig{
					getenv: func(key string) string {
						if key == "WAYLAND_DISPLAY" {
							return "wayland-0"
						}
						return ""
					},
					stat: tc.statFn,
					run:  func(context.Context, string, string) error { return tc.runErr },
				}
				err := cfg.open(context.Background(), fullURL)
				if !errors.Is(err, errTUIBrowserFailed) {
					t.Fatalf("open() err = %v, want %v", err, errTUIBrowserFailed)
				}
				if strings.Contains(err.Error(), fullURL) || strings.Contains(err.Error(), sentinelState) {
					t.Fatalf("browser error leaked URL or state: %q", err.Error())
				}
			})
		}
	})

	t.Run("cancelled_or_nil_context_does_not_run", func(t *testing.T) {
		runCalled := false
		cfg := linuxBrowserConfig{
			getenv: func(string) string { return "wayland-0" },
			stat:   func(string) (fs.FileInfo, error) { return fakeLinuxFileInfo{name: "xdg-open"}, nil },
			run: func(context.Context, string, string) error {
				runCalled = true
				return nil
			},
		}
		cancelled, cancel := context.WithCancel(context.Background())
		cancel()
		for _, ctx := range []context.Context{nil, cancelled} {
			if err := cfg.open(ctx, fullURL); !errors.Is(err, errTUIBrowserFailed) {
				t.Fatalf("ctx=%v err = %v, want %v", ctx, err, errTUIBrowserFailed)
			}
		}
		if runCalled {
			t.Fatal("cancelled/nil context invoked browser command")
		}
	})
}

func TestLinuxBrowserSetupSessionAutoOpenAndFallback(t *testing.T) {
	const fullURL = "https://accounts.google.com/o/oauth2/v2/auth?response_type=code&state=SENTINEL_SESSION_STATE_012345"

	for _, tc := range []struct {
		name           string
		env            map[string]string
		statErr        error
		runErr         error
		wantOpenCalls  int
		wantOpenFailed bool
	}{
		{
			name:           "wayland_opens_once",
			env:            map[string]string{"WAYLAND_DISPLAY": "wayland-0"},
			wantOpenCalls:  1,
			wantOpenFailed: false,
		},
		{
			name:           "headless_marks_fallback",
			env:            map[string]string{},
			wantOpenCalls:  0,
			wantOpenFailed: true,
		},
		{
			name:           "missing_xdg_open_marks_fallback",
			env:            map[string]string{"DISPLAY": ":0"},
			statErr:        fs.ErrNotExist,
			wantOpenCalls:  0,
			wantOpenFailed: true,
		},
		{
			name:           "failing_xdg_open_marks_fallback",
			env:            map[string]string{"WAYLAND_DISPLAY": "wayland-0"},
			runErr:         errors.New("exit status 3"),
			wantOpenCalls:  1,
			wantOpenFailed: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			openCalls := 0
			cfg := linuxBrowserConfig{
				getenv: func(key string) string { return tc.env[key] },
				stat: func(string) (fs.FileInfo, error) {
					if tc.statErr != nil {
						return nil, tc.statErr
					}
					return fakeLinuxFileInfo{name: "xdg-open"}, nil
				},
				run: func(ctx context.Context, path string, rawURL string) error {
					openCalls++
					if _, hasDeadline := ctx.Deadline(); !hasDeadline {
						t.Fatal("browser opener called without bounded deadline")
					}
					if path != "/usr/bin/xdg-open" || rawURL != fullURL {
						t.Fatalf("unexpected open call: (%q, %q)", path, rawURL)
					}
					return tc.runErr
				},
			}

			adapter := tuiAccountSetupAdapter{
				available:     true,
				browserOpener: cfg.open,
				compose: func(_ context.Context, interaction app.SetupInteraction) (
					accountCommandService,
					accountServiceCleanup,
					error,
				) {
					service := &tuiSetupAccountServiceStub{
						accountCLIFakeService: &accountCLIFakeService{
							account: accountCLIAccount(t, "account-linux-browser"),
						},
						interaction:   interaction,
						presentations: []string{fullURL, fullURL},
					}
					return service, func() {}, nil
				},
			}

			session := adapter.StartAccountSetup(tui.AccountSetupRequest{
				ProviderID: "google-gemini",
				Kind:       "personal",
			})
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()

			pres1 := session.NextAccountSetupEvent(ctx)
			if pres1.Kind != tui.AccountSetupPresentation || pres1.Text != fullURL || pres1.BrowserAutoOpenFailed != tc.wantOpenFailed {
				t.Fatalf("pres1 = %#v, want presentation with BrowserAutoOpenFailed=%t", pres1, tc.wantOpenFailed)
			}
			pres2 := session.NextAccountSetupEvent(ctx)
			if pres2.Kind != tui.AccountSetupPresentation || pres2.BrowserAutoOpenFailed != tc.wantOpenFailed {
				t.Fatalf("pres2 = %#v, want presentation with BrowserAutoOpenFailed=%t", pres2, tc.wantOpenFailed)
			}
			inputEvent := session.NextAccountSetupEvent(ctx)
			if inputEvent.Kind != tui.AccountSetupInput || inputEvent.BrowserAutoOpenFailed != tc.wantOpenFailed {
				t.Fatalf("inputEvent = %#v, want input with BrowserAutoOpenFailed=%t", inputEvent, tc.wantOpenFailed)
			}
			session.SubmitAccountSetupInput([]byte("SENTINEL_INPUT"))
			finished := session.NextAccountSetupEvent(ctx)
			if finished.Kind != tui.AccountSetupFinished || finished.Outcome != tui.AccountSetupSucceeded {
				t.Fatalf("finished = %#v, want succeeded", finished)
			}
			if outcome := session.JoinAccountSetup(ctx); outcome != tui.AccountSetupSucceeded {
				t.Fatalf("joined outcome = %d, want succeeded", outcome)
			}
			if openCalls != tc.wantOpenCalls {
				t.Fatalf("openCalls = %d, want %d", openCalls, tc.wantOpenCalls)
			}
		})
	}
}

func TestRunLinuxBrowserCommandForkedChildAndStdioIsolation(t *testing.T) {
	const (
		sentinelState = "SENTINEL_BROWSER_FORK_STATE_123456"
		fullURL       = "https://accounts.google.com/o/oauth2/v2/auth?response_type=code&state=" + sentinelState
	)

	dir := t.TempDir()
	argvFile := filepath.Join(dir, "argv.out")
	envFile := filepath.Join(dir, "env.out")
	fdsFile := filepath.Join(dir, "fds.out")
	pidFile := filepath.Join(dir, "bg.pid")
	bgReadyFile := filepath.Join(dir, "bg.ready")
	stopFIFO, stopHandle := newTestBackgroundStopFIFO(t, dir)
	scriptPath := filepath.Join(dir, "fake-xdg-open")

	// Simulate xdg-open launching a long-lived browser process inheriting fds
	// and printing noisy GTK/Snap logs, then exiting 0.
	script := fmt.Sprintf(`#!/bin/sh
printf '%%s\n%%s' "$#" "$1" > '%s'
env > '%s'
printf '%%s\n%%s\n%%s\n' "$(readlink /proc/$$/fd/0)" "$(readlink /proc/$$/fd/1)" "$(readlink /proc/$$/fd/2)" > '%s'
printf 'noisy browser stdout\n'
printf 'noisy browser stderr\n' >&2
sh -c ': > "$2"; read _ < "$1"' _ '%s' '%s' &
printf '%%s' "$!" > '%s'
exit 0
`, argvFile, envFile, fdsFile, stopFIFO, bgReadyFile, pidFile)
	if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		stopTestBackgroundChild(stopHandle, pidFile, stopFIFO)
	})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	start := time.Now()
	if err := runLinuxBrowserCommand(ctx, scriptPath, fullURL); err != nil {
		t.Fatalf("runLinuxBrowserCommand failed: %v", err)
	}
	if elapsed := time.Since(start); elapsed >= 1500*time.Millisecond {
		t.Fatalf("runLinuxBrowserCommand blocked on forked browser child: elapsed=%v", elapsed)
	}
	waitForTestMarkerFile(t, bgReadyFile, nil, 2*time.Second)
	assertTestBackgroundChildAlive(t, pidFile, stopFIFO)

	gotArgv, err := os.ReadFile(argvFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotArgv) != "1\n"+fullURL {
		t.Fatalf("argv = %q, want %q", string(gotArgv), "1\n"+fullURL)
	}
	gotEnv, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(gotEnv), fullURL) || strings.Contains(string(gotEnv), sentinelState) {
		t.Fatal("OAuth URL or state leaked into child environment")
	}
	gotFds, err := os.ReadFile(fdsFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotFds) != "/dev/null\n/dev/null\n/dev/null\n" {
		t.Fatalf("stdin/stdout/stderr targets = %q, want /dev/null for all three", string(gotFds))
	}
}

func reapLinuxTestChildPID(pidFile string) {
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
		var ws syscall.WaitStatus
		wpid, waitErr := syscall.Wait4(pid, &ws, syscall.WNOHANG, nil)
		if errors.Is(waitErr, syscall.EINTR) {
			continue
		}
		if wpid == pid || waitErr != nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestRunLinuxBrowserCommandTimeoutCancelsBlockedChild(t *testing.T) {
	const (
		sentinelState = "SENTINEL_BROWSER_TIMEOUT_STATE_999"
		fullURL       = "https://accounts.google.com/o/oauth2/v2/auth?response_type=code&state=" + sentinelState
	)
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")
	readyTmp := filepath.Join(dir, "ready.tmp")
	readyFile := filepath.Join(dir, "ready")
	stopFIFO, stopHandle := newTestBackgroundStopFIFO(t, dir)
	scriptPath := filepath.Join(dir, "hang-xdg-open")
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s' \"$$\" > '%s'\n: > '%s'\nmv '%s' '%s'\nread _ < '%s'\n", pidFile, readyTmp, readyTmp, readyFile, stopFIFO)
	if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		stopTestBackgroundChild(stopHandle, pidFile, scriptPath)
		reapLinuxTestChildPID(pidFile)
	})

	cfg := linuxBrowserConfig{
		getenv: func(key string) string {
			if key == "WAYLAND_DISPLAY" {
				return "wayland-0"
			}
			return ""
		},
		stat: func(string) (fs.FileInfo, error) { return fakeLinuxFileInfo{name: "xdg-open"}, nil },
		run: func(ctx context.Context, _ string, rawURL string) error {
			return runLinuxBrowserCommand(ctx, scriptPath, rawURL)
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- cfg.open(ctx, fullURL)
	}()

	waitForTestMarkerFile(t, readyFile, done, 3*time.Second)
	cancelStart := time.Now()
	cancel()

	var err error
	select {
	case err = <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("blocked browser open did not stop after cancellation")
	}
	if !errors.Is(err, errTUIBrowserFailed) {
		t.Fatalf("blocked browser open err = %v, want %v", err, errTUIBrowserFailed)
	}
	if strings.Contains(err.Error(), fullURL) || strings.Contains(err.Error(), sentinelState) {
		t.Fatalf("timeout error leaked URL or state: %q", err.Error())
	}
	if elapsed := time.Since(cancelStart); elapsed >= 1500*time.Millisecond {
		t.Fatalf("blocked browser open did not cancel promptly: elapsed=%v", elapsed)
	}
}

func TestRunLinuxBrowserCommandTimeoutDetachesWithoutKillingProcessGroup(t *testing.T) {
	const fullURL = "https://accounts.google.com/o/oauth2/v2/auth?response_type=code&state=SENTINEL_DETACH_STATE_123456"

	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")
	pgidFile := filepath.Join(dir, "child.pgid")
	readyTmp := filepath.Join(dir, "ready.tmp")
	readyFile := filepath.Join(dir, "ready")
	stopFIFO, stopHandle := newTestBackgroundStopFIFO(t, dir)
	scriptPath := filepath.Join(dir, "stay-open-xdg-open")

	script := fmt.Sprintf(`#!/bin/sh
printf '%%s' "$$" > '%s'
ps -o pgid= -p "$$" | tr -d ' \n' > '%s'
: > '%s'
mv '%s' '%s'
read _ < '%s'
`, pidFile, pgidFile, readyTmp, readyTmp, readyFile, stopFIFO)
	if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		stopTestBackgroundChild(stopHandle, pidFile, scriptPath)
		reapLinuxTestChildPID(pidFile)
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- runLinuxBrowserCommand(ctx, scriptPath, fullURL)
	}()

	waitForTestMarkerFile(t, readyFile, done, 3*time.Second)
	cancelStart := time.Now()
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, errTUIBrowserFailed) {
			t.Fatalf("detached browser err = %v, want %v", err, errTUIBrowserFailed)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("browser wait did not detach promptly after context cancel")
	}
	if elapsed := time.Since(cancelStart); elapsed >= 1500*time.Millisecond {
		t.Fatalf("browser detach took too long: %v", elapsed)
	}

	// Launched process must be in its own process group and stay alive (non-zombie) after detach.
	pidBytes, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pgidBytes, err := os.ReadFile(pgidFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(pidBytes) == "" || string(pidBytes) != string(pgidBytes) {
		t.Fatalf("child pid=%q pgid=%q, want isolated process group pid==pgid", string(pidBytes), string(pgidBytes))
	}
	assertTestBackgroundChildAlive(t, pidFile, scriptPath)
	pid, err := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
	if err != nil || pid <= 0 {
		t.Fatalf("invalid child pid %q: %v", string(pidBytes), err)
	}
	for {
		var ws syscall.WaitStatus
		wpid, waitErr := syscall.Wait4(pid, &ws, syscall.WNOHANG, nil)
		if errors.Is(waitErr, syscall.EINTR) {
			continue
		}
		if waitErr != nil || wpid != 0 {
			t.Fatalf("detached child pid %d did not stay running: wpid=%d err=%v", pid, wpid, waitErr)
		}
		break
	}
}

func TestLinuxBrowserStarterNonBlockingSessionAndFastFail(t *testing.T) {
	const fullURL = "https://accounts.google.com/o/oauth2/v2/auth?response_type=code&state=SENTINEL_STARTER_STATE_123456"

	t.Run("missing_display_fails_synchronously", func(t *testing.T) {
		startCalled := false
		cfg := linuxBrowserConfig{
			getenv: func(string) string { return "" },
			stat:   func(string) (fs.FileInfo, error) { return fakeLinuxFileInfo{name: "xdg-open"}, nil },
			start: func(string, string) (tuiBrowserLaunch, error) {
				startCalled = true
				return nil, nil
			},
		}
		wait, err := cfg.startBrowser(context.Background(), fullURL)
		if !errors.Is(err, errTUIBrowserUnsupported) || wait != nil || startCalled {
			t.Fatalf("startBrowser without display: wait=%v err=%v startCalled=%t", wait != nil, err, startCalled)
		}
	})

	t.Run("slow_wait_does_not_block_present_and_joins", func(t *testing.T) {
		waitExited := make(chan struct{})
		cfg := linuxBrowserConfig{
			getenv: func(key string) string {
				if key == "WAYLAND_DISPLAY" {
					return "wayland-0"
				}
				return ""
			},
			stat: func(string) (fs.FileInfo, error) { return fakeLinuxFileInfo{name: "xdg-open"}, nil },
			start: func(path string, rawURL string) (tuiBrowserLaunch, error) {
				if path != linuxBrowserCommandPath || rawURL != fullURL {
					t.Fatalf("unexpected start args: (%q, %q)", path, rawURL)
				}
				return func(ctx context.Context) error {
					defer close(waitExited)
					<-ctx.Done()
					return errTUIBrowserFailed
				}, nil
			},
		}

		adapter := tuiAccountSetupAdapter{
			available:      true,
			browserStarter: cfg.startBrowser,
			compose: func(_ context.Context, interaction app.SetupInteraction) (
				accountCommandService,
				accountServiceCleanup,
				error,
			) {
				service := &tuiSetupAccountServiceStub{
					accountCLIFakeService: &accountCLIFakeService{
						account: accountCLIAccount(t, "account-linux-starter"),
					},
					interaction:   interaction,
					presentations: []string{fullURL},
				}
				return service, func() {}, nil
			},
		}

		start := time.Now()
		session := adapter.StartAccountSetup(tui.AccountSetupRequest{
			ProviderID: "google-gemini",
			Kind:       "personal",
		})
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		pres := session.NextAccountSetupEvent(ctx)
		if elapsed := time.Since(start); elapsed >= 1500*time.Millisecond {
			t.Fatalf("Present blocked on Linux browser wait: elapsed=%v", elapsed)
		}
		select {
		case <-waitExited:
			t.Fatal("browser wait exited before Present returned non-blocking")
		default:
		}
		if pres.Kind != tui.AccountSetupPresentation || pres.Text != fullURL || pres.BrowserAutoOpenFailed {
			t.Fatalf("unexpected pres event: %#v", pres)
		}

		session.CancelAccountSetup()
		if outcome := session.JoinAccountSetup(ctx); outcome != tui.AccountSetupCancelled {
			t.Fatalf("joined outcome = %d, want cancelled", outcome)
		}
		select {
		case <-waitExited:
		default:
			t.Fatal("JoinAccountSetup returned before Linux browser wait exited")
		}
	})
}
