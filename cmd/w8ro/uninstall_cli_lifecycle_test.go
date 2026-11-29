package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/lifecycle"
	"github.com/abenzerps/w8ro/internal/localfs"
	"golang.org/x/sys/unix"
)

func TestUninstallTerminalAnswersCloseAfterSignalsStop(t *testing.T) {
	t.Parallel()
	const disconnectPrompt = "Disconnect Sentinel from w8ro? [Y/n] "
	const dataPrompt = "Also delete your accounts and settings in ~/.w8ro? This cannot be undone. [y/N] "
	const plan = "w8ro uninstall: Will disconnect: Sentinel\nw8ro uninstall: Will remove the background service, PATH entries, and ~/.local/bin/w8ro.\nw8ro uninstall: You will be asked whether to delete accounts and settings in ~/.w8ro.\n"
	for _, kind := range []string{"yes", "no", "read error", "data read error"} {
		t.Run(kind, func(t *testing.T) {
			c := uninstallCommandFixture(t)
			writeStateFixture(t, c.remover.Home, []byte("SENTINEL_STATE"), 0600)
			pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
			if err != nil {
				t.Fatal(err)
			}
			tty := os.NewFile(uintptr(pair[0]), "fixture-terminal")
			peer := os.NewFile(uintptr(pair[1]), "fixture-peer")
			defer tty.Close()
			defer peer.Close()
			answers := "yes\nno\n"
			if kind == "no" {
				answers = "no\nno\n"
			} else if kind == "read error" {
				answers = ""
			} else if kind == "data read error" {
				answers = "yes\n"
			}
			if _, err := io.WriteString(peer, answers); err != nil {
				t.Fatal(err)
			}
			if err := unix.Shutdown(pair[1], unix.SHUT_WR); err != nil {
				t.Fatal(err)
			}
			terminals, stops, disconnects, services := 0, 0, 0, 0
			c.terminal = func(io.Reader, io.Writer) (*os.File, error) { terminals++; return tty, nil }
			ctx := context.WithValue(t.Context(), lifecycleCLIContextKey{}, "SENTINEL_UNINSTALL_CONTEXT")
			c.context = func() (context.Context, func()) {
				return ctx, func() {
					stops++
					if _, err := tty.Stat(); err != nil {
						t.Error("terminal closed before signal cleanup", err)
					}
				}
			}
			c.remover.PlatformAdmission = func(got context.Context) error {
				if got.Value(lifecycleCLIContextKey{}) != "SENTINEL_UNINSTALL_CONTEXT" {
					t.Fatal("uninstall lost signal context")
				}
				return nil
			}
			c.remover.Platforms = func(context.Context) ([]lifecycle.UninstallPlatform, error) {
				return []lifecycle.UninstallPlatform{{ID: "sentinel", Name: "Sentinel", Connected: true}}, nil
			}
			c.remover.Disconnect = func(context.Context, string) error { disconnects++; return nil }
			c.remover.RemoveService = func(context.Context) (bool, error) { services++; return false, nil }
			var out, stderr bytes.Buffer
			code := runUninstallCommand(nil, strings.NewReader(""), &out, &stderr, c)
			wantCode, wantDisconnects, wantServices := 0, 1, 1
			want := plan + "w8ro uninstall: Disconnected Sentinel\n"
			prompts := disconnectPrompt + dataPrompt
			if kind == "no" {
				wantDisconnects = 0
				want = plan + "w8ro uninstall: Kept platform connections\n"
			}
			if strings.Contains(kind, "read error") {
				wantCode, wantDisconnects, wantServices = 1, 0, 0
				want = plan + "w8ro uninstall: error: Could not confirm uninstall. Run it again and answer yes or no. (uninstall_blocked)\n"
				if kind == "read error" {
					prompts = disconnectPrompt
				}
			} else {
				want += "w8ro uninstall: The background service was already removed\nw8ro uninstall: ~/.local/bin/w8ro was already removed\nw8ro uninstall: Kept accounts and settings in ~/.w8ro\nw8ro uninstall: next: to delete them, run: rm -rf ~/.w8ro\n"
			}
			if code != wantCode || out.String() != want || stderr.Len() != 0 || terminals != 1 || stops != 1 || disconnects != wantDisconnects || services != wantServices {
				t.Fatalf("%d/%q/%q terminals=%d stops=%d disconnects=%d services=%d", code, out.String(), stderr.String(), terminals, stops, disconnects, services)
			}
			if _, err := tty.Stat(); !errors.Is(err, os.ErrClosed) {
				t.Fatal("command did not close terminal", err)
			}
			got, err := io.ReadAll(peer)
			if err != nil || string(got) != prompts {
				t.Fatalf("prompts=%q want=%q err=%v", got, prompts, err)
			}
		})
	}
}

func TestUninstallYesSkipsTerminalAndTerminalFailureStaysNoninteractive(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"yes", "nil terminal", "terminal error"} {
		t.Run(kind, func(t *testing.T) {
			c := uninstallCommandFixture(t)
			calls := 0
			c.terminal = func(io.Reader, io.Writer) (*os.File, error) {
				calls++
				if kind == "terminal error" {
					return nil, io.ErrClosedPipe
				}
				return nil, nil
			}
			var args []string
			if kind == "yes" {
				args = []string{"--yes"}
			}
			var out, stderr bytes.Buffer
			code := runUninstallCommand(args, strings.NewReader(""), &out, &stderr, c)
			if kind == "yes" {
				if code != 0 || calls != 0 || stderr.Len() != 0 {
					t.Fatalf("--yes: %d/%q/%q calls=%d", code, out.String(), stderr.String(), calls)
				}
				return
			}
			const want = "w8ro uninstall: error: Uninstall needs a terminal. Run with --yes to continue. (uninstall_blocked)\n"
			if code != 1 || calls != 1 || out.String() != want || stderr.Len() != 0 {
				t.Fatalf("%d/%q/%q calls=%d", code, out.String(), stderr.String(), calls)
			}
		})
	}
}

func TestUninstallRecoveryFailureRendersDetailsWithoutRemovingService(t *testing.T) {
	t.Parallel()
	c := uninstallCommandFixture(t)
	bin := filepath.Join(c.remover.Home, ".local", "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, ".w8ro.txn"), []byte("SENTINEL_INVALID_TRANSACTION"), 0600); err != nil {
		t.Fatal(err)
	}
	c.remover.RemoveService = func(context.Context) (bool, error) { t.Fatal("recovery reached service removal"); return false, nil }
	var out, stderr bytes.Buffer
	code := runUninstallCommand([]string{"--yes"}, strings.NewReader(""), &out, &stderr, c)
	const want = "w8ro uninstall: error: Interrupted update needs a reinstall. (recovery_required)\nw8ro uninstall: Run: rm ~/.local/bin/.w8ro.txn ~/.local/bin/w8ro\nw8ro uninstall: Then: curl -fsSL https://w8ro.com/install.sh | sh\n"
	if code != 1 || out.String() != want || stderr.Len() != 0 {
		t.Fatalf("%d/%q/%q", code, out.String(), stderr.String())
	}
}

func TestUninstallInlineEventsFollowServiceRemoval(t *testing.T) {
	t.Parallel()
	c := uninstallCommandFixture(t)
	c.remover.RemoveService = func(context.Context) (bool, error) { return true, nil }
	c.remover.RemoveBoot = func(_ context.Context, _ *localfs.LifecycleLease, emit func(lifecycle.Event)) {
		emit(lifecycle.Event{Kind: "detail", Text: "Sentinel boot detail"})
		emit(lifecycle.Event{Kind: "warning", Text: "Sentinel boot warning"})
	}
	var out, stderr bytes.Buffer
	code := runUninstallCommand([]string{"--yes", "--keep-connections"}, strings.NewReader(""), &out, &stderr, c)
	const want = "w8ro uninstall: Platform connections will be kept.\nw8ro uninstall: Will remove the background service, PATH entries, and ~/.local/bin/w8ro.\nw8ro uninstall: Kept platform connections\nw8ro uninstall: Removed the background service\nw8ro uninstall: Sentinel boot detail\nw8ro uninstall: warning: Sentinel boot warning\nw8ro uninstall: ~/.local/bin/w8ro was already removed\n"
	if code != 0 || out.String() != want || stderr.Len() != 0 {
		t.Fatalf("%d/%q/%q", code, out.String(), stderr.String())
	}
}

func TestUninstallSignalAfterDataDeletionPreservesObservedOutcome(t *testing.T) {
	t.Parallel()
	for _, afterBinary := range []bool{false, true} {
		t.Run(map[bool]string{false: "before binary removal", true: "after binary removal"}[afterBinary], func(t *testing.T) {
			c := uninstallCommandFixture(t)
			writeStateFixture(t, c.remover.Home, []byte("SENTINEL_STATE"), 0600)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			c.context = func() (context.Context, func()) { return ctx, cancel }
			out := &lifecycleCLIWriter{write: func(p []byte) error {
				if !afterBinary && bytes.Contains(p, []byte("Removed accounts and settings in ~/.w8ro")) {
					cancel()
				}
				return nil
			}}
			if afterBinary {
				probes := 0
				c.remover.DataPresence = func(probeCtx context.Context, home string) (bool, error) {
					probes++
					present, err := localfs.UninstallDataPresent(probeCtx, home)
					if probes == 2 {
						cancel()
					}
					return present, err
				}
			}
			var stderr bytes.Buffer
			code := runUninstallCommand([]string{"--yes", "--purge", "--keep-connections"}, strings.NewReader(""), out, &stderr, c)
			want := "w8ro uninstall: warning: Interrupted; local data was deleted. Run 'w8ro uninstall' again to finish.\n"
			if afterBinary {
				want = "w8ro uninstall: warning: Interrupted; w8ro and your local data were removed.\n"
			}
			if code != 130 || stderr.Len() != 0 || !strings.HasSuffix(out.String(), want) || strings.Contains(out.String(), "next:") {
				t.Fatalf("%d/%q/%q", code, out.String(), stderr.String())
			}
			if _, err := os.Stat(filepath.Join(c.remover.Home, ".w8ro")); !os.IsNotExist(err) {
				t.Fatal("deletion was not observed", err)
			}
		})
	}
}
