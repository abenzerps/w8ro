//go:build linux

package runtime

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

type lingerCommandFunc func(context.Context, []string) (CommandResult, error)

func (run lingerCommandFunc) Run(ctx context.Context, args []string) (CommandResult, error) {
	return run(ctx, args)
}

// Both host boundaries are replaced before any operation. The guards reject
// host paths/commands even if a future caller accidentally forwards them.
func guardedLinger(t *testing.T) (*Linger, string) {
	t.Helper()
	root := t.TempDir()
	linger := NewLinger(root)
	linger.identity = func() (int, string, error) { return os.Geteuid(), "SENTINEL_USER", nil }
	linger.directory = func(ctx context.Context) (int, error) {
		if strings.HasPrefix(root, "/var/lib/systemd/linger") {
			t.Fatal("host linger path reached")
		}
		if err := ctx.Err(); err != nil {
			return -1, err
		}
		return unix.Open(root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	}
	linger.openat = func(fd int, name string, flags int, mode uint32) (int, error) {
		if name != "SENTINEL_USER" || filepath.IsAbs(name) {
			t.Fatal("host linger path reached")
		}
		return unix.Openat(fd, name, flags, mode)
	}
	linger.stat = func(fd int, st *unix.Stat_t) error {
		err := unix.Fstat(fd, st)
		st.Uid = 0 // Only the fixture emulates logind's root-owned marker.
		return err
	}
	linger.statat = func(fd int, name string, st *unix.Stat_t, flags int) error {
		if name != "SENTINEL_USER" {
			t.Fatal("host linger path reached")
		}
		err := unix.Fstatat(fd, name, st, flags)
		st.Uid = 0
		return err
	}
	linger.command = lingerCommandFunc(func(context.Context, []string) (CommandResult, error) {
		t.Fatal("real loginctl exec reached")
		return CommandResult{}, os.ErrPermission
	})
	return linger, filepath.Join(root, "SENTINEL_USER")
}

func TestLingerHostBoundariesAreGuarded(t *testing.T) {
	linger, marker := guardedLinger(t)
	snapshot, err := linger.Snapshot(context.Background())
	if err != nil || snapshot.Enabled {
		t.Fatal(snapshot, err)
	}
	if err := os.WriteFile(marker, nil, 0644); err != nil {
		t.Fatal(err)
	}
	snapshot, err = linger.Snapshot(context.Background())
	if err != nil || !snapshot.Enabled || snapshot.Inode == 0 {
		t.Fatal(snapshot, err)
	}
	// Invocation is inspected at the port; no command process is constructed.
	calls := 0
	linger.command = lingerCommandFunc(func(ctx context.Context, args []string) (CommandResult, error) {
		calls++
		if !reflect.DeepEqual(args, []string{"--no-ask-password", "enable-linger", "SENTINEL_USER"}) {
			t.Fatal(args)
		}
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > 5*time.Second {
			t.Fatal("missing command budget")
		}
		return CommandResult{}, nil
	})
	if err := linger.Set(context.Background(), true); err != nil || calls != 1 {
		t.Fatal(calls, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if !errors.Is(linger.Set(ctx, false), context.Canceled) || calls != 1 {
		t.Fatal("cancelled command executed")
	}
}

func TestLingerMarkerRejectsUnsafeOrUnknownState(t *testing.T) {
	for _, kind := range []string{"symlink", "directory", "fifo", "hardlink", "writable", "owner", "swapped", "io", "absent-directory"} {
		t.Run(kind, func(t *testing.T) {
			linger, marker := guardedLinger(t)
			switch kind {
			case "symlink":
				if err := os.Symlink("/SENTINEL_ABSENT", marker); err != nil {
					t.Fatal(err)
				}
			case "directory":
				if err := os.Mkdir(marker, 0700); err != nil {
					t.Fatal(err)
				}
			case "fifo":
				if err := unix.Mkfifo(marker, 0600); err != nil {
					t.Fatal(err)
				}
			case "io":
				linger.directory = func(context.Context) (int, error) { return -1, os.ErrPermission }
			case "absent-directory":
				linger.directory = func(context.Context) (int, error) { return -1, nil }
			default:
				if err := os.WriteFile(marker, nil, 0644); err != nil {
					t.Fatal(err)
				}
				if kind == "hardlink" {
					if err := os.Link(marker, marker+"-link"); err != nil {
						t.Fatal(err)
					}
				}
				if kind == "writable" {
					if err := os.Chmod(marker, 0666); err != nil {
						t.Fatal(err)
					}
				}
				if kind == "owner" {
					old := linger.stat
					linger.stat = func(fd int, st *unix.Stat_t) error {
						err := old(fd, st)
						if st.Mode&unix.S_IFMT == unix.S_IFREG {
							st.Uid = 12345
						}
						return err
					}
				}
				if kind == "swapped" {
					old := linger.statat
					linger.statat = func(fd int, name string, st *unix.Stat_t, flags int) error {
						err := old(fd, name, st, flags)
						st.Ino++
						return err
					}
				}
			}
			snapshot, err := linger.Snapshot(context.Background())
			if kind == "absent-directory" {
				if err != nil || snapshot.Enabled {
					t.Fatal(snapshot, err)
				}
				return
			}
			if err == nil {
				t.Fatal("unsafe state accepted", snapshot)
			}
		})
	}
}

func TestLoginctlExecutableAndArgumentsArePinned(t *testing.T) {
	for _, variable := range []string{
		"XDG_RUNTIME_DIR",
		"DBUS_SESSION_BUS_ADDRESS",
		"LD_PRELOAD",
		"HOME",
	} {
		t.Setenv(variable, "/tmp/sentinel-"+variable)
	}
	linger := NewLinger(t.TempDir())
	port, ok := linger.command.(*loginctlPort)
	if !ok || port.path != "/usr/bin/loginctl" {
		t.Fatal("unpinned command")
	}
	// Verify loginctlPort executes without requiring /run/user/<uid>/bus and
	// forwards only the deterministic minimal environment to the child process.
	var capturedEnv []string
	hermetic := &loginctlPort{
		path:  port.path,
		admit: func(string) error { return nil },
		command: func(ctx context.Context, _ string, _ []string, env []string) *exec.Cmd {
			capturedEnv = append([]string(nil), env...)
			cmd := exec.CommandContext(ctx, "/bin/sh", "-c", "env")
			cmd.Env = append([]string(nil), env...)
			return cmd
		},
		grace: commandTerminationGrace,
	}
	result, err := hermetic.Run(context.Background(), []string{"--no-ask-password", "enable-linger", "SENTINEL_USER"})
	if err != nil {
		t.Fatalf("loginctl port rejected without user bus: %v", err)
	}
	childOutput := string(result.Output)
	result.dispose()
	gotEnv := append([]string(nil), capturedEnv...)
	wantEnv := append([]string(nil), loginctlEnvironment()...)
	sort.Strings(gotEnv)
	sort.Strings(wantEnv)
	if !reflect.DeepEqual(gotEnv, wantEnv) {
		t.Fatalf("loginctl child env = %q; want %q", gotEnv, wantEnv)
	}
	actualEnv := make(map[string]bool)
	for _, line := range strings.Split(strings.TrimSpace(childOutput), "\n") {
		if line == "" {
			continue
		}
		actualEnv[line] = true
		if strings.Contains(line, "sentinel") ||
			strings.HasPrefix(line, "XDG_RUNTIME_DIR=") ||
			strings.HasPrefix(line, "DBUS_SESSION_BUS_ADDRESS=") ||
			strings.HasPrefix(line, "HOME=") ||
			strings.HasPrefix(line, "LD_PRELOAD=") {
			t.Fatalf("unexpected variable in real loginctl child env: %q", line)
		}
	}
	for _, wantEntry := range wantEnv {
		if !actualEnv[wantEntry] {
			t.Fatalf("missing allowlisted variable %q in real child env: %q", wantEntry, childOutput)
		}
	}
	// Executable admission uses only a disposable candidate, never real loginctl.
	file := filepath.Join(t.TempDir(), "loginctl")
	if err := os.WriteFile(file, []byte("SENTINEL"), 0777); err != nil {
		t.Fatal(err)
	}
	if err := admitSystemctlExecutable(file); err == nil {
		t.Fatal("unsafe tool admitted")
	}
	for _, name := range []string{"", ".", "..", "../other", "-other", "a b", "a\nb", "a\\b"} {
		if validLingerUser(name) {
			t.Fatal("unsafe user accepted", name)
		}
	}
}

func TestLingerSetMapsCommandErrorsAndPreservesCancellation(t *testing.T) {
	cases := []struct {
		name     string
		runErr   error
		exitCode int
		wantCode Code
	}{
		{name: "admission", runErr: errCommandAdmission, wantCode: CodeUnavailable},
		{name: "invalid", runErr: errCommandInvalid, wantCode: CodeInvalid},
		{name: "execution", runErr: errCommandExecution, wantCode: CodeCommandFailed},
		{name: "overflow", runErr: errCommandOutputTooLarge, wantCode: CodeCommandFailed},
		{name: "cleanup", runErr: errCommandCleanup, wantCode: CodeUncertain},
		{name: "internal_timeout", runErr: context.DeadlineExceeded, wantCode: CodeUncertain},
		{name: "typed_conflict", runErr: runtimeError(CodeConflict), wantCode: CodeConflict},
		{name: "nonzero_exit", exitCode: 1, wantCode: CodeUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			linger, _ := guardedLinger(t)
			linger.command = lingerCommandFunc(func(context.Context, []string) (CommandResult, error) {
				return CommandResult{ExitCode: tc.exitCode}, tc.runErr
			})
			err := linger.Set(context.Background(), true)
			var typed *Error
			if !errors.As(err, &typed) || typed.Code() != tc.wantCode {
				t.Fatalf("Set() error = %v (%T); want runtime %s", err, err, tc.wantCode)
			}
		})
	}

	t.Run("parent_cancel_during_command_is_preserved", func(t *testing.T) {
		linger, _ := guardedLinger(t)
		ctx, cancel := context.WithCancel(context.Background())
		linger.command = lingerCommandFunc(func(context.Context, []string) (CommandResult, error) {
			cancel()
			return CommandResult{}, context.Canceled
		})
		err := linger.Set(ctx, true)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Set() error = %v; want context.Canceled", err)
		}
		var typed *Error
		if errors.As(err, &typed) {
			t.Fatalf("parent cancellation was wrapped in runtime error: %v", err)
		}
	})

	t.Run("expired_deadline_on_entry_maps_to_uncertain", func(t *testing.T) {
		linger, _ := guardedLinger(t)
		called := false
		linger.command = lingerCommandFunc(func(context.Context, []string) (CommandResult, error) {
			called = true
			return CommandResult{}, nil
		})
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		err := linger.Set(ctx, true)
		var typed *Error
		if !errors.As(err, &typed) || typed.Code() != CodeUncertain {
			t.Fatalf("Set(expired) = %v (%T); want runtime %s", err, err, CodeUncertain)
		}
		if called {
			t.Fatal("command executed despite expired parent deadline")
		}
	})

	for _, tc := range []struct {
		name     string
		exitCode int
	}{
		{name: "parent_cancel_with_nil_run_error_exit_0", exitCode: 0},
		{name: "parent_cancel_with_nil_run_error_exit_1", exitCode: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			linger, _ := guardedLinger(t)
			ctx, cancel := context.WithCancel(context.Background())
			linger.command = lingerCommandFunc(func(context.Context, []string) (CommandResult, error) {
				cancel()
				return CommandResult{ExitCode: tc.exitCode}, nil
			})
			err := linger.Set(ctx, true)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("Set(exit=%d) error = %v; want context.Canceled", tc.exitCode, err)
			}
			var typed *Error
			if errors.As(err, &typed) {
				t.Fatalf("parent cancellation was wrapped in runtime error: %v", err)
			}
		})
	}
}

func TestLingerDoctorProvesUnitWithoutExecutingManager(t *testing.T) {
	linger, _ := guardedLinger(t)
	if linger.ServiceInstalled(context.Background()) {
		t.Fatal("missing unit reported installed")
	}
	adapter, err := newAdapter(linger.home, os.Geteuid(), linger.command)
	if err != nil {
		t.Fatal(err)
	}
	directory := filepath.Dir(adapter.unitPath)
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	unit, err := buildUnitFile(adapter.home, adapter.binaryPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(adapter.unitPath, unit, 0600); err != nil {
		t.Fatal(err)
	}
	if !linger.ServiceInstalled(context.Background()) {
		t.Fatal("exact unit not detected")
	}
	dropIn := filepath.Join(directory, "w8ro.service.d")
	if err := os.Mkdir(dropIn, 0700); err != nil {
		t.Fatal(err)
	}
	if linger.ServiceInstalled(context.Background()) {
		t.Fatal("drop-in conflict reported installed")
	}
	if err := os.Remove(dropIn); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(adapter.unitPath, []byte("SENTINEL_FOREIGN_UNIT"), 0600); err != nil {
		t.Fatal(err)
	}
	if linger.ServiceInstalled(context.Background()) {
		t.Fatal("foreign unit reported installed")
	}
	if _, err := os.Stat(filepath.Join(linger.home, ".w8ro")); !os.IsNotExist(err) {
		t.Fatal("doctor created state root")
	}
}
