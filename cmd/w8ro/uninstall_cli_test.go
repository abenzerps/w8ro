package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/lifecycle"
	"github.com/abenzerps/w8ro/internal/localfs"
	"github.com/abenzerps/w8ro/internal/tui"
	"golang.org/x/sys/unix"
)

func TestUninstallPreflightBusyCLI(t *testing.T) {
	t.Parallel()
	c := uninstallCommandFixture(t)
	writeStateFixture(t, c.remover.Home, []byte("SENTINEL_STATE"), 0600)
	target, _ := localfs.NewEntryName("state.json")
	lock, _ := localfs.NewEntryName("mutation.lock")
	scoped, err := localfs.NewScopedEntry(filepath.Join(c.remover.Home, ".w8ro"), target, lock)
	if err != nil {
		t.Fatal(err)
	}
	writer, err := scoped.TryLock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	c.context = func() (context.Context, func()) { return ctx, func() {} }
	serviceCalls := 0
	c.remover.RemoveService = func(context.Context) (bool, error) { serviceCalls++; return false, nil }
	var out, stderr bytes.Buffer
	exit := runUninstallCommand([]string{"--yes", "--purge", "--keep-connections"}, strings.NewReader(""), &out, &stderr, c)
	if exit != 1 || !strings.Contains(out.String(), "Another operation is running. Wait for it to finish, then retry. (busy)") || serviceCalls != 0 {
		t.Fatalf("exit=%d service=%d output=%q", exit, serviceCalls, out.String())
	}
}

func TestUninstallDataErrorClassificationCLI(t *testing.T) {
	t.Parallel()
	for _, stage := range []string{"preflight", "data"} {
		for _, kind := range []string{"busy", "deadline", "io", "foreign", "cancel"} {
			t.Run(stage+"/"+kind, func(t *testing.T) {
				c := uninstallCommandFixture(t)
				writeStateFixture(t, c.remover.Home, []byte("SENTINEL_STATE"), 0600)
				var injected error
				switch kind {
				case "busy":
					target, _ := localfs.NewEntryName("state.json")
					lock, _ := localfs.NewEntryName("mutation.lock")
					scoped, err := localfs.NewScopedEntry(filepath.Join(c.remover.Home, ".w8ro"), target, lock)
					if err != nil {
						t.Fatal(err)
					}
					writer, err := scoped.TryLock(context.Background())
					if err != nil {
						t.Fatal(err)
					}
					_, injected = scoped.TryLock(context.Background())
					if injected == nil {
						t.Fatal("fixture lock is not busy")
					}
					if err := writer.Close(); err != nil {
						t.Fatal(err)
					}
				case "deadline":
					injected = context.DeadlineExceeded
				case "io":
					injected = syscall.EIO
				case "cancel":
					injected = context.Canceled
				case "foreign":
					foreign := filepath.Join(c.remover.Home, ".w8ro/SENTINEL_FOREIGN")
					if err := os.WriteFile(foreign, nil, 0600); err != nil {
						t.Fatal(err)
					}
					injected = localfs.CheckUninstallData(context.Background(), c.remover.Home)
					if injected == nil {
						t.Fatal("foreign fixture admitted")
					}
					if err := os.Remove(foreign); err != nil {
						t.Fatal(err)
					}
				}
				if stage == "preflight" {
					c.remover.CheckData = func(context.Context, string) error { return injected }
				} else {
					c.remover.LockData = func(ctx context.Context, _ string) (*localfs.DataRemoval, error) {
						if _, bounded := ctx.Deadline(); !bounded {
							t.Fatal("unbounded data lock")
						}
						return nil, injected
					}
				}
				serviceCalls := 0
				c.remover.RemoveService = func(context.Context) (bool, error) { serviceCalls++; return false, nil }
				var out, stderr bytes.Buffer
				exit := runUninstallCommand([]string{"--yes", "--purge", "--keep-connections"}, strings.NewReader(""), &out, &stderr, c)
				wantExit, wantText := 1, "Could not finish deleting local data. Check permissions, then retry. (uninstall_blocked)"
				switch kind {
				case "busy", "deadline":
					wantText = "Another operation is running. Wait for it to finish, then retry. (busy)"
				case "foreign":
					wantText = "Some files in ~/.w8ro have unsafe ownership or permissions. Run 'w8ro doctor' for details, or keep your data. (uninstall_blocked)"
				case "cancel":
					wantExit, wantText = 130, "Interrupted; run 'w8ro uninstall' again to finish."
				}
				wantService := 0
				if stage == "data" {
					wantService = 1
				}
				if exit != wantExit || serviceCalls != wantService || !strings.Contains(out.String(), wantText) {
					t.Fatalf("exit=%d service=%d output=%q", exit, serviceCalls, out.String())
				}
				state, err := os.ReadFile(filepath.Join(c.remover.Home, ".w8ro/state.json"))
				if err != nil || string(state) != "SENTINEL_STATE" {
					t.Fatal("failure changed data", err)
				}
			})
		}
	}
}

func uninstallCommandFixture(t *testing.T) uninstallComposition {
	t.Helper()
	install := installCommandFixture(t)
	return uninstallComposition{remover: lifecycle.Uninstaller{Home: install.installer.Home, UID: os.Geteuid(), Platform: install.installer.Platform,
		PlatformAdmission: install.installer.PlatformAdmission, Run: install.installer.Run, PathEnvironment: install.installer.PathEnvironment,
		Engine:        lifecycle.Replacement{Service: install.installer.Service, Probe: install.installer.Probe},
		Platforms:     func(context.Context) ([]lifecycle.UninstallPlatform, error) { return nil, nil },
		Disconnect:    func(context.Context, string) error { t.Fatal("unexpected disconnect"); return nil },
		ConfirmData:   func(context.Context, string) (bool, error) { return false, nil },
		RemoveService: func(context.Context) (bool, error) { return false, nil },
	}, snapshot: install.snapshot, context: install.context, terminal: func(io.Reader, io.Writer) (*os.File, error) { return nil, errInputUnavailable }}
}

func TestUninstallFlagMatrix(t *testing.T) {
	t.Parallel()
	for bits := 0; bits < 16; bits++ {
		t.Run(strings.Repeat("x", bits+1), func(t *testing.T) {
			interactive, yes, purge, keep := bits&1 != 0, bits&2 != 0, bits&4 != 0, bits&8 != 0
			c := uninstallCommandFixture(t)
			c.remover.Interactive = interactive
			writeStateFixture(t, c.remover.Home, []byte("SENTINEL_DATA"), 0600)
			c.remover.Platforms = func(context.Context) ([]lifecycle.UninstallPlatform, error) {
				return []lifecycle.UninstallPlatform{{ID: "hermes", Name: "Hermes", Connected: true}}, nil
			}
			disconnects, questions, dataQuestions := 0, 0, 0
			c.remover.Disconnect = func(context.Context, string) error { disconnects++; return nil }
			c.remover.Confirm = func(context.Context, string) (bool, error) { questions++; return true, nil }
			c.remover.ConfirmData = func(context.Context, string) (bool, error) { dataQuestions++; return false, nil }
			var args []string
			if yes {
				args = append(args, "--yes")
			}
			if purge {
				args = append(args, "--purge")
			}
			if keep {
				args = append(args, "--keep-connections")
			}
			var out, stderr bytes.Buffer
			exit := runUninstallCommand(args, strings.NewReader(""), &out, &stderr, c)
			admitted := interactive || yes
			if admitted != (exit == 0) {
				t.Fatalf("bits=%d exit=%d %s", bits, exit, out.String())
			}
			wantDisconnect := 0
			if admitted && !keep {
				wantDisconnect = 1
			}
			wantQuestions := 0
			if interactive && !yes && !keep {
				wantQuestions = 1
			}
			wantData := 0
			if interactive && !yes && !purge {
				wantData = 1
			}
			if disconnects != wantDisconnect || questions != wantQuestions || dataQuestions != wantData {
				t.Fatalf("counts %d/%d/%d", disconnects, questions, dataQuestions)
			}
			_, err := os.Stat(filepath.Join(c.remover.Home, ".w8ro/state.json"))
			if os.IsNotExist(err) != (admitted && purge) {
				t.Fatal("wrong data result", err)
			}
			if admitted && purge && (!strings.Contains(out.String(), "Removed accounts and settings") || !strings.Contains(out.String(), "does not revoke Google's authorization.") || strings.Contains(out.String(), "next:")) {
				t.Fatal(out.String())
			}
		})
	}
}

func TestUninstallPlatformInspectionCancellation(t *testing.T) {
	t.Parallel()
	c := uninstallCommandFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c.context = func() (context.Context, func()) { return ctx, func() {} }
	c.remover.Platforms = func(context.Context) ([]lifecycle.UninstallPlatform, error) { cancel(); return nil, ctx.Err() }
	c.remover.RemoveService = func(context.Context) (bool, error) { t.Fatal("service changed"); return false, nil }
	var out, stderr bytes.Buffer
	if exit := runUninstallCommand([]string{"--yes"}, strings.NewReader(""), &out, &stderr, c); exit != 130 {
		t.Fatal(exit, out.String())
	}
	if !strings.Contains(out.String(), "Interrupted;") || strings.Contains(out.String(), "uninstall_blocked") {
		t.Fatal(out.String())
	}
}

func TestUninstallDataAnswerDefaults(t *testing.T) {
	t.Parallel()
	for _, answer := range []string{"\n", "Y\n", " yes \n", "n\n", "NO\n", "maybe\n", strings.Repeat("x", 33) + "\n"} {
		for _, defaultYes := range []bool{false, true} {
			pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
			if err != nil {
				t.Fatal(err)
			}
			tty := os.NewFile(uintptr(pair[0]), "fixture-terminal")
			peer := os.NewFile(uintptr(pair[1]), "fixture-peer")
			if _, err := peer.Write([]byte(answer)); err != nil {
				t.Fatal(err)
			}
			got, err := readUninstallAnswer(context.Background(), tty, "fixture prompt", defaultYes)
			_ = tty.Close()
			_ = peer.Close()
			want := answer == "Y\n" || answer == " yes \n" || (answer == "\n" && defaultYes)
			invalid := strings.HasPrefix(answer, "maybe") || len(answer) > 33
			if got != want || (err != nil) != invalid {
				t.Fatalf("answer=%q default=%v got=%v error=%v", answer, defaultYes, got, err)
			}
		}
	}
}
func TestUninstallCLIInvocation(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"yes", "nonterminal", "keep-nonterminal", "purge", "unknown", "duplicate", "positional", "help", "root", "service", "interrupt"} {
		t.Run(kind, func(t *testing.T) {
			c := uninstallCommandFixture(t)
			args := []string{"--yes"}
			want := 0
			switch kind {
			case "nonterminal":
				args = nil
				want = 1
			case "keep-nonterminal":
				args = []string{"--keep-connections"}
				want = 1
			case "purge":
				args = []string{"--purge"}
				want = 1
			case "unknown":
				args = []string{"--unknown"}
				want = 2
			case "duplicate":
				args = []string{"--yes", "--yes"}
				want = 2
			case "positional":
				args = []string{"everything"}
				want = 2
			case "help":
				args = []string{"--help"}
				c = uninstallComposition{}
			case "root":
				c.remover.UID = 0
				want = 1
			case "service":
				c.remover.RemoveService = func(context.Context) (bool, error) { return false, errors.New("sentinel") }
				want = 1
			case "interrupt":
				c.context = func() (context.Context, func()) {
					ctx, cancel := context.WithCancel(context.Background())
					cancel()
					return ctx, func() {}
				}
				want = 130
			}
			if kind == "yes" {
				writeStateFixture(t, c.remover.Home, []byte("SENTINEL_DATA"), 0600)
			}
			var out, stderr bytes.Buffer
			code := runUninstallCommand(args, strings.NewReader(""), &out, &stderr, c)
			if code != want {
				t.Fatalf("exit %d want %d out=%q err=%q", code, want, out.String(), stderr.String())
			}
			if kind == "yes" && (!strings.Contains(out.String(), "Kept accounts and settings in ~/.w8ro") || !strings.Contains(out.String(), "next: to delete them, run: rm -rf ~/.w8ro") || strings.Contains(out.String(), "Removed local installation files") || strings.Contains(out.String(), "lifecycle lock")) {
				t.Fatalf("output %q", out.String())
			}
			if kind == "nonterminal" || kind == "keep-nonterminal" {
				entries, err := os.ReadDir(c.remover.Home)
				if err != nil || len(entries) != 0 {
					t.Fatal("nonterminal mutated home")
				}
			}
		})
	}
}
func TestUninstallCLIConfirmationAndPlatformStop(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"no", "keep", "yes", "invalid", "platform-failure"} {
		t.Run(kind, func(t *testing.T) {
			c := uninstallCommandFixture(t)
			var disconnected []string
			c.remover.Interactive = true
			c.remover.Platforms = func(context.Context) ([]lifecycle.UninstallPlatform, error) {
				return []lifecycle.UninstallPlatform{{ID: "a", Name: "Hermes", Connected: true}, {ID: "b", Name: "OpenCode", Misconfigured: true}}, nil
			}
			c.remover.Disconnect = func(_ context.Context, id string) error {
				if kind == "platform-failure" && id == "b" {
					return errors.New("sentinel")
				}
				disconnected = append(disconnected, id)
				return nil
			}
			c.remover.Confirm = func(context.Context, string) (bool, error) {
				if kind == "invalid" {
					return false, errInputUnavailable
				}
				return false, nil
			}
			serviceCalls := 0
			c.remover.RemoveService = func(context.Context) (bool, error) { serviceCalls++; return true, nil }
			args := []string{}
			if kind == "keep" {
				args = []string{"--keep-connections"}
			}
			if kind == "yes" || kind == "platform-failure" {
				args = []string{"--yes"}
			}
			var out, stderr bytes.Buffer
			code := runUninstallCommand(args, strings.NewReader(""), &out, &stderr, c)
			want := 0
			if kind == "invalid" || kind == "platform-failure" {
				want = 1
			}
			if code != want {
				t.Fatalf("%d %q", code, out.String())
			}
			if kind == "platform-failure" {
				if serviceCalls != 0 || len(disconnected) != 1 || !strings.Contains(out.String(), "Disconnected Hermes") || !strings.Contains(out.String(), "Stopped at OpenCode") {
					t.Fatal("failure boundary", out.String())
				}
			} else if kind == "no" || kind == "keep" {
				if len(disconnected) != 0 || serviceCalls != 1 {
					t.Fatal("connections changed")
				}
			}
		})
	}
}
func TestParseUninstallConfirmation(t *testing.T) {
	t.Parallel()
	for _, line := range []string{"", "Y", " yes ", "n", "NO", "maybe"} {
		answer, err := parseConfirmationAnswer(line)
		want := line == "" || line == "Y" || line == " yes "
		if answer != want || (err != nil) != (line == "maybe") {
			t.Fatalf("%q %v %v", line, answer, err)
		}
	}
}
func TestUninstallOutputModeRetainsFinalInstructions(t *testing.T) {
	t.Parallel()
	for _, width := range []int{60, 72} {
		for _, ascii := range []bool{false, true} {
			t.Run(strings.Repeat("w", width)+map[bool]string{true: "ascii", false: "utf8"}[ascii], func(t *testing.T) {
				c := uninstallCommandFixture(t)
				writeStateFixture(t, c.remover.Home, []byte("SENTINEL_DATA"), 0600)
				env := []string{"TERM=xterm-256color", "LANG=en_US.UTF-8", "NO_COLOR=1"}
				if ascii {
					env = append(env, "LC_ALL=C")
				}
				c.snapshot = func(io.Writer) tui.OutputSnapshot {
					return tui.OutputSnapshot{StdoutTTY: true, Width: width, Environ: env}
				}
				var out, stderr bytes.Buffer
				if code := runUninstallCommand([]string{"--yes"}, strings.NewReader(""), &out, &stderr, c); code != 0 {
					t.Fatal(code)
				}
				text := out.String()
				if !strings.Contains(text, "rm -rf ~/.w8ro") || !strings.Contains(text, "\x1b[?25h") || strings.Contains(text, "\x1b[6n") {
					t.Fatalf("terminal closure %q", text)
				}
			})
		}
	}
}

func TestUninstallRecoveryKeepsRollbackResult(t *testing.T) {
	t.Parallel()
	for _, health := range []bool{false, true} {
		err := &lifecycle.Error{Code: "rolled_back", Version: "v1.2.3", HealthFailure: health}
		text := uninstallRecoveryText(err)
		if !strings.HasSuffix(text, "v1.2.3 restored. Retry later. (rolled_back)") || strings.HasPrefix(text, "Health check failed;") != health {
			t.Fatal(text)
		}
	}
}

func TestUninstallKeepConnectionsSkipsPlatformWarnings(t *testing.T) {
	t.Parallel()
	c := uninstallCommandFixture(t)
	calls := 0
	c.remover.Platforms = func(context.Context) ([]lifecycle.UninstallPlatform, error) {
		calls++
		return []lifecycle.UninstallPlatform{{ID: "hermes", Name: "Hermes", Misconfigured: true}, {ID: "opencode", Name: "OpenCode", Unknown: true}}, nil
	}
	var output, stderr bytes.Buffer
	exit := runUninstallCommand([]string{"--yes", "--keep-connections"}, strings.NewReader(""), &output, &stderr, c)
	if exit != 0 || calls != 0 || !strings.Contains(output.String(), "Platform connections will be kept.") || stderr.Len() != 0 {
		t.Fatalf("exit=%d platform calls=%d output=%q", exit, calls, output.String())
	}
	for _, text := range []string{"misconfigured", "Could not inspect", "disconnecting it may fail", "Will disconnect:"} {
		if strings.Contains(output.String(), text) {
			t.Fatalf("unused platform warning: %q", output.String())
		}
	}
}

func TestUninstallAbsentRootCLIOutputFacts(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"absent", "purge-absent", "appears", "unknown", "interrupted-absent", "interrupted-present", "interrupted-unknown", "error"} {
		t.Run(kind, func(t *testing.T) {
			c := uninstallCommandFixture(t)
			args := []string{"--yes", "--keep-connections"}
			if kind == "purge-absent" {
				args = append(args, "--purge")
			}
			ctx, stop := context.WithCancel(context.Background())
			defer stop()
			c.context = func() (context.Context, func()) { return ctx, func() {} }
			probes := 0
			c.remover.DataPresence = func(ctx context.Context, home string) (bool, error) {
				probes++
				if kind == "unknown" || (probes == 2 && kind == "interrupted-unknown") {
					return false, syscall.EIO
				}
				if probes == 2 && (kind == "appears" || kind == "interrupted-present") {
					writeStateFixture(t, home, []byte("SENTINEL_APPEARED"), 0600)
				}
				present, err := localfs.UninstallDataPresent(ctx, home)
				if probes == 2 && strings.HasPrefix(kind, "interrupted-") {
					stop()
				}
				return present, err
			}
			// Cancellation during the final read occurs after the binary and lock steps.
			if kind == "interrupted-unknown" {
				c.remover.DataPresence = func(ctx context.Context, _ string) (bool, error) {
					probes++
					if probes == 2 {
						stop()
						return false, syscall.EIO
					}
					return false, nil
				}
			}
			if kind == "error" {
				c.remover.RemoveService = func(context.Context) (bool, error) { return false, syscall.EIO }
			}
			var out, stderr bytes.Buffer
			exit := runUninstallCommand(args, strings.NewReader(""), &out, &stderr, c)
			wantExit := 0
			if strings.HasPrefix(kind, "interrupted-") {
				wantExit = 130
			}
			if kind == "error" {
				wantExit = 1
			}
			text := out.String()
			if exit != wantExit || stderr.Len() != 0 {
				t.Fatalf("exit=%d output=%q stderr=%q", exit, text, stderr.String())
			}
			wantKept := kind == "appears" || kind == "unknown"
			if strings.Contains(text, "Kept accounts and settings") != wantKept || strings.Contains(text, "rm -rf ~/.w8ro") != wantKept {
				t.Fatal(text)
			}
			if kind != "unknown" && strings.Contains(text, "Accounts and settings in ~/.w8ro will be") {
				t.Fatal("invented plan", text)
			}
			if strings.Contains(text, "Removed accounts and settings") || strings.Contains(text, "local data was deleted") || strings.Contains(text, "does not revoke") {
				t.Fatal("invented deletion", text)
			}
			if kind == "interrupted-absent" && !strings.Contains(text, "Interrupted; w8ro was removed.\n") {
				t.Fatal(text)
			}
			if (kind == "interrupted-present" || kind == "interrupted-unknown") && !strings.Contains(text, "Interrupted; w8ro was removed and your data was kept.") {
				t.Fatal(text)
			}
			if kind == "appears" || kind == "interrupted-present" {
				b, err := os.ReadFile(filepath.Join(c.remover.Home, ".w8ro/state.json"))
				if err != nil || string(b) != "SENTINEL_APPEARED" {
					t.Fatal("unconsented data changed", err)
				}
			}
		})
	}
}

func TestUninstallTimeoutMessageAndUnsafeContractCLI(t *testing.T) {
	t.Parallel()
	t.Run("purge-deadline-shows-timeout-not-unsafe-files", func(t *testing.T) {
		c := uninstallCommandFixture(t)
		writeStateFixture(t, c.remover.Home, []byte("SENTINEL_STATE"), 0600)
		c.context = func() (context.Context, func()) {
			return context.WithDeadline(t.Context(), time.Unix(0, 0))
		}
		serviceCalls := 0
		c.remover.RemoveService = func(context.Context) (bool, error) { serviceCalls++; return false, nil }
		var out, stderr bytes.Buffer
		exit := runUninstallCommand([]string{"--yes", "--purge", "--keep-connections"}, strings.NewReader(""), &out, &stderr, c)
		const want = "w8ro uninstall: error: Uninstall timed out. Retry the command. (uninstall_blocked)\n"
		if exit != 1 || stderr.Len() != 0 || serviceCalls != 0 || !strings.Contains(out.String(), want) {
			t.Fatalf("exit=%d service=%d out=%q err=%q", exit, serviceCalls, out.String(), stderr.String())
		}
		if strings.Contains(out.String(), "Uninstall found unsafe installation files") {
			t.Fatalf("misleading unsafe files error on timeout: %q", out.String())
		}
		if data, err := os.ReadFile(filepath.Join(c.remover.Home, ".w8ro/state.json")); err != nil || string(data) != "SENTINEL_STATE" {
			t.Fatalf("timeout modified state: err=%v", err)
		}
	})

	t.Run("purge-canceled-keeps-interrupted-130", func(t *testing.T) {
		c := uninstallCommandFixture(t)
		writeStateFixture(t, c.remover.Home, []byte("SENTINEL_STATE"), 0600)
		c.context = func() (context.Context, func()) {
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			return ctx, func() {}
		}
		serviceCalls := 0
		c.remover.RemoveService = func(context.Context) (bool, error) { serviceCalls++; return false, nil }
		var out, stderr bytes.Buffer
		exit := runUninstallCommand([]string{"--yes", "--purge", "--keep-connections"}, strings.NewReader(""), &out, &stderr, c)
		if exit != 130 || stderr.Len() != 0 || serviceCalls != 0 || !strings.Contains(out.String(), "Interrupted; run 'w8ro uninstall' again to finish.") || strings.Contains(out.String(), "timed out") {
			t.Fatalf("exit=%d service=%d out=%q err=%q", exit, serviceCalls, out.String(), stderr.String())
		}
	})

	t.Run("real-unsafe-install-symlink-keeps-unsafe-message", func(t *testing.T) {
		c := uninstallCommandFixture(t)
		writeStateFixture(t, c.remover.Home, []byte("SENTINEL_STATE"), 0600)
		previous := filepath.Join(c.remover.Home, ".local/bin/.w8ro.previous")
		if err := os.MkdirAll(filepath.Dir(previous), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("w8ro", previous); err != nil {
			t.Fatal(err)
		}
		serviceCalls := 0
		c.remover.RemoveService = func(context.Context) (bool, error) { serviceCalls++; return false, nil }
		var out, stderr bytes.Buffer
		exit := runUninstallCommand([]string{"--yes", "--purge", "--keep-connections"}, strings.NewReader(""), &out, &stderr, c)
		const want = "w8ro uninstall: error: Uninstall found unsafe installation files. Check permissions, then retry. (uninstall_blocked)\n"
		if exit != 1 || stderr.Len() != 0 || serviceCalls != 0 || !strings.Contains(out.String(), want) {
			t.Fatalf("exit=%d service=%d out=%q err=%q", exit, serviceCalls, out.String(), stderr.String())
		}
	})

	t.Run("failure-text-preserves-precedence", func(t *testing.T) {
		cases := []struct {
			name    string
			err     error
			remover lifecycle.Uninstaller
			want    string
		}{
			{
				name: "wrapped-uninstall-blocked-deadline",
				err:  &lifecycle.Error{Code: "uninstall_blocked", Cause: context.DeadlineExceeded},
				want: "Uninstall timed out. Retry the command. (uninstall_blocked)",
			},
			{
				name:    "stopped-platform-wins",
				err:     context.DeadlineExceeded,
				remover: lifecycle.Uninstaller{StoppedPlatform: "Hermes"},
				want:    "Could not disconnect Hermes. Fix its configuration, then retry. (uninstall_blocked)",
			},
			{
				name:    "data-runtime-block-reason-wins",
				err:     &lifecycle.Error{Code: "uninstall_blocked", Cause: context.DeadlineExceeded},
				remover: lifecycle.Uninstaller{BlockReason: "data_runtime"},
				want:    "Could not prove the gateway has stopped. Stop it, then retry. (uninstall_blocked)",
			},
			{
				name: "busy-stays-busy",
				err:  &lifecycle.Error{Code: "busy", Cause: context.DeadlineExceeded},
				want: "Another operation is running. Wait for it to finish, then retry. (busy)",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got := uninstallFailureText(lifecycle.ErrorCode(tc.err), tc.err, &tc.remover)
				if got != tc.want {
					t.Fatalf("got %q, want %q", got, tc.want)
				}
			})
		}
	})
}
