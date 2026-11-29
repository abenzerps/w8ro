//go:build linux

package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

type hermeticPortFixture struct {
	port        *systemctlPort
	environment *[]string
	home        string
	runtimeDir  string
}

// newHermeticPort builds a port whose environment preconditions are satisfied
// by task-owned fixtures instead of the real runtime tree, with command
// execution replaced by an in-test script.
func newHermeticPort(t *testing.T, script string) hermeticPortFixture {
	t.Helper()
	runtimeDir, err := os.MkdirTemp("", "w8b-")
	if err != nil {
		t.Fatal(err)
	}
	if len(filepath.Join(runtimeDir, "bus")) >= 100 {
		if err := os.Remove(runtimeDir); err != nil {
			t.Fatal(err)
		}
		runtimeDir, err = os.MkdirTemp("/tmp", "w8b-")
		if err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { _ = os.RemoveAll(runtimeDir) })
	if err := os.Chmod(runtimeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	busPath := filepath.Join(runtimeDir, "bus")
	listener, err := net.Listen("unix", busPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = listener.Close()
	})
	home := t.TempDir()
	captured := new([]string)
	port := &systemctlPort{
		path:       SystemctlPath,
		home:       home,
		uid:        os.Getuid(),
		runtimeDir: runtimeDir,
		admit:      func(string) error { return nil },
		command: func(
			ctx context.Context,
			_ string,
			_ []string,
			environment []string,
		) *exec.Cmd {
			*captured = append([]string(nil), environment...)
			return exec.CommandContext(ctx, "/bin/sh", "-c", script)
		},
	}
	return hermeticPortFixture{
		port:        port,
		environment: captured,
		home:        home,
		runtimeDir:  runtimeDir,
	}
}

func TestSystemctlPortEnvironmentIsPinnedHermetically(t *testing.T) {
	for _, variable := range []string{
		"SYSTEMD_UNIT_PATH",
		"LD_PRELOAD",
		"DBUS_SESSION_BUS_ADDRESS",
		"XDG_RUNTIME_DIR",
		"HOME",
		"SYSTEMD_COLORS",
	} {
		t.Setenv(variable, "/tmp/evil-"+variable)
	}
	fixture := newHermeticPort(t, "exit 0")
	result, err := fixture.port.Run(context.Background(), []string{"--user", "show"})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	defer result.dispose()
	got := append([]string(nil), (*fixture.environment)...)
	sort.Strings(got)
	want := []string{
		"DBUS_SESSION_BUS_ADDRESS=unix:path=" + filepath.Join(fixture.runtimeDir, "bus"),
		"HOME=" + fixture.home,
		"LANG=C",
		"LC_ALL=C",
		"NO_COLOR=1",
		"PATH=/usr/bin:/bin",
		"SYSTEMD_COLORS=0",
		"SYSTEMD_PAGER=cat",
		"TZ=UTC",
		"XDG_RUNTIME_DIR=" + fixture.runtimeDir,
	}
	sort.Strings(want)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("child environment = %q; want %q", got, want)
	}
	for _, entry := range got {
		if strings.Contains(entry, "evil") {
			t.Fatalf("ambient value leaked into child environment: %q", entry)
		}
	}
}

func TestSystemctlPortRejectsMissingBusHermetically(t *testing.T) {
	fixture := newHermeticPort(t, "exit 0")
	busPath := filepath.Join(fixture.runtimeDir, "bus")
	if err := os.Remove(busPath); err != nil {
		t.Fatal(err)
	}
	_, err := fixture.port.Run(context.Background(), []string{"--user", "show"})
	if !errors.Is(err, errCommandAdmission) {
		t.Fatalf("absent bus = %v; want admission failure", err)
	}
}

func TestSystemctlPortRejectsUnsafeRuntimeDirectoryHermetically(t *testing.T) {
	for name, mode := range map[string]os.FileMode{
		"group readable": 0o750,
		"world readable": 0o755,
		"group writable": 0o770,
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newHermeticPort(t, "exit 0")
			if err := os.Chmod(fixture.runtimeDir, mode); err != nil {
				t.Fatal(err)
			}
			_, err := fixture.port.Run(
				context.Background(),
				[]string{"--user", "show"},
			)
			if !errors.Is(err, errCommandAdmission) {
				t.Fatalf("runtime dir %v = %v; want admission failure", mode, err)
			}
		})
	}
}

func TestSystemctlPortRequiresBoundIdentity(t *testing.T) {
	fixture := newHermeticPort(t, "exit 0")
	fixture.port.home = ""
	fixture.port.uid = -1
	_, err := fixture.port.Run(context.Background(), []string{"--user", "show"})
	if !errors.Is(err, errCommandAdmission) {
		t.Fatalf("unbound identity = %v; want admission failure", err)
	}
}

func TestSystemctlPortAdmissionFailureShortCircuits(t *testing.T) {
	fixture := newHermeticPort(t, "exit 0")
	executed := false
	fixture.port.admit = func(string) error { return errCommandAdmission }
	fixture.port.command = func(
		context.Context,
		string,
		[]string,
		[]string,
	) *exec.Cmd {
		executed = true
		return exec.CommandContext(context.Background(), "/bin/true")
	}
	_, err := fixture.port.Run(context.Background(), []string{"--user", "show"})
	if !errors.Is(err, errCommandAdmission) {
		t.Fatalf("admission failure = %v; want admission error", err)
	}
	if executed {
		t.Fatal("command executed despite admission failure")
	}
}

func TestAdmitSystemctlExecutableRejectsForeignNodes(t *testing.T) {
	fixture := filepath.Join(t.TempDir(), "fake-systemctl")
	if err := os.WriteFile(fixture, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := admitSystemctlExecutable(fixture); err == nil {
		t.Fatal("non-root-owned executable was admitted")
	}
	if err := admitSystemctlExecutable(filepath.Join(t.TempDir(), "absent")); err == nil {
		t.Fatal("absent executable was admitted")
	}
}

type admissionFailurePort struct{}

func (admissionFailurePort) Run(context.Context, []string) (CommandResult, error) {
	return CommandResult{}, errCommandAdmission
}

func TestAdapterMapsCommandAdmissionToUnavailable(t *testing.T) {
	adapter, _, _ := newTestAdapter(t)
	adapter.command = admissionFailurePort{}
	_, err := adapter.runCommand(
		context.Background(),
		systemctlUserFlag,
		systemctlShowCommand,
	)
	if !errors.Is(err, runtimeError(CodeUnavailable)) {
		t.Fatalf("admission mapping = %v; want unavailable", err)
	}
}

func TestSystemctlPortSeparatesStreams(t *testing.T) {
	fixture := newHermeticPort(
		t,
		"printf stdout-body; printf stderr-body >&2; exit 3",
	)
	result, err := fixture.port.Run(context.Background(), []string{"--user", "show"})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	defer result.dispose()
	if result.ExitCode != 3 || string(result.Output) != "stdout-body" {
		t.Fatalf("result = %+v", result)
	}
	if strings.Contains(string(result.Output), "stderr-body") {
		t.Fatal("stderr was merged into the parsed stdout surface")
	}
}

func TestSystemctlPortBoundsStreams(t *testing.T) {
	for name, script := range map[string]string{
		"stdout overflow": `head -c 65600 /dev/zero | tr '\0' x`,
		"stderr overflow": `head -c 65600 /dev/zero | tr '\0' x >&2`,
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newHermeticPort(t, script)
			_, err := fixture.port.Run(
				context.Background(),
				[]string{"--user", "show"},
			)
			if !errors.Is(err, errCommandOutputTooLarge) {
				t.Fatalf("overflow error = %v; want bounded output failure", err)
			}
		})
	}
}

func TestSystemctlPortHonorsDeadline(t *testing.T) {
	fixture := newHermeticPort(t, "exec sleep 5")
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := fixture.port.Run(ctx, []string{"--user", "show"})
	if err == nil {
		t.Fatal("deadline run returned no error")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("deadline error = %v; want deadline exceeded", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("deadline ignored: %s", elapsed)
	}
}

func TestSystemctlPortRejectsSpecialModeBitsHermetically(t *testing.T) {
	for name, mode := range map[string]os.FileMode{
		"sticky": os.ModeSticky | 0o700,
		"setgid": os.ModeSetgid | 0o700,
		"setuid": os.ModeSetuid | 0o700,
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newHermeticPort(t, "exit 0")
			if err := os.Chmod(fixture.runtimeDir, mode); err != nil {
				t.Fatal(err)
			}
			_, err := fixture.port.Run(
				context.Background(),
				[]string{"--user", "show"},
			)
			if !errors.Is(err, errCommandAdmission) {
				t.Fatalf("runtime dir %v = %v; want admission failure", mode, err)
			}
		})
	}
}

func TestNewBindsEffectiveUserIdentity(t *testing.T) {
	port := NewExecCommandPort()
	adapter, err := New(port)
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	if adapter.uid != os.Geteuid() {
		t.Fatalf("adapter uid = %d; want euid %d", adapter.uid, os.Geteuid())
	}
	bound, ok := port.(*systemctlPort)
	if !ok {
		t.Fatalf("port type = %T", port)
	}
	if bound.uid != os.Geteuid() || bound.home != adapter.home {
		t.Fatalf("bound identity = %d, %q", bound.uid, bound.home)
	}
	if want := fmt.Sprintf(systemctlRuntimeDirTemplate, os.Geteuid()); bound.runtimeDir != want {
		t.Fatalf("runtime dir = %q; want %q", bound.runtimeDir, want)
	}
}

func listenOnDirFD(t *testing.T, dir string) *net.UnixListener {
	t.Helper()
	dirFD, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	sockPath := "/proc/self/fd/" + strconv.Itoa(dirFD) + "/bus"
	listener, listenErr := net.ListenUnix("unix", &net.UnixAddr{Name: sockPath, Net: "unix"})
	closeErr := unix.Close(dirFD)
	if listenErr != nil {
		t.Fatal(listenErr)
	}
	if closeErr != nil {
		_ = listener.Close()
		t.Fatal(closeErr)
	}
	return listener
}

func TestSystemctlPortRejectsStaleBusSocketHermetically(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "run-user")
	if err := os.Mkdir(runtimeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(runtimeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	listener := listenOnDirFD(t, runtimeDir)
	listener.SetUnlinkOnClose(false)
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	busPath := filepath.Join(runtimeDir, "bus")
	t.Cleanup(func() { _ = os.Remove(busPath) })

	if info, err := os.Lstat(busPath); err != nil || info.Mode()&os.ModeSocket == 0 {
		t.Fatalf("expected stale socket node at %s: err=%v info=%v", busPath, err, info)
	}

	executed := false
	port := &systemctlPort{
		path:       SystemctlPath,
		home:       t.TempDir(),
		uid:        os.Geteuid(),
		runtimeDir: runtimeDir,
		admit:      func(string) error { return nil },
		command: func(context.Context, string, []string, []string) *exec.Cmd {
			executed = true
			return exec.CommandContext(context.Background(), "/bin/true")
		},
	}

	_, err := port.Run(context.Background(), []string{"--user", "show"})
	if !errors.Is(err, errCommandAdmission) {
		t.Fatalf("stale bus = %v; want admission failure", err)
	}
	if executed {
		t.Fatal("command executed despite stale user bus socket")
	}
}

func TestValidateUserBusHandlesLongPathAndWritesZeroBytes(t *testing.T) {
	base := t.TempDir()
	longDir := filepath.Join(
		base,
		strings.Repeat("a", 45),
		strings.Repeat("b", 45),
		strings.Repeat("c", 45),
	)
	if err := os.MkdirAll(longDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(longDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if len(filepath.Join(longDir, "bus")) <= 108 {
		t.Fatalf("expected path longer than 108 bytes, got %d", len(filepath.Join(longDir, "bus")))
	}

	listener := listenOnDirFD(t, longDir)
	listener.SetUnlinkOnClose(false)
	t.Cleanup(func() {
		_ = listener.Close()
		_ = os.Remove(filepath.Join(longDir, "bus"))
	})

	readBytes := make(chan int, 1)
	go func() {
		conn, acceptErr := listener.Accept()
		if acceptErr != nil {
			readBytes <- -1
			return
		}
		defer func() { _ = conn.Close() }()
		data, _ := io.ReadAll(conn)
		readBytes <- len(data)
	}()

	if err := ValidateUserBus(context.Background(), longDir, os.Geteuid()); err != nil {
		t.Fatalf("live long-path bus rejected: %v", err)
	}
	if n := <-readBytes; n != 0 {
		t.Fatalf("probe wrote %d bytes; want 0", n)
	}

	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	if err := ValidateUserBus(context.Background(), longDir, os.Geteuid()); !errors.Is(err, errCommandAdmission) {
		t.Fatalf("closed long-path bus = %v; want admission failure", err)
	}
}

func TestValidateUserBusPreservesContextCancellation(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "run-user")
	if err := os.Mkdir(runtimeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := ValidateUserBus(canceledCtx, runtimeDir, os.Geteuid()); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled ctx = %v; want context.Canceled", err)
	}

	deadlineCtx, cancelDeadline := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelDeadline()
	if err := ValidateUserBus(deadlineCtx, runtimeDir, os.Geteuid()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expired ctx = %v; want context.DeadlineExceeded", err)
	}
}

func TestValidateUserBusRejectsSymlinkBus(t *testing.T) {
	targetDir := filepath.Join(t.TempDir(), "target")
	if err := os.Mkdir(targetDir, 0o700); err != nil {
		t.Fatal(err)
	}
	listener := listenOnDirFD(t, targetDir)
	listener.SetUnlinkOnClose(false)
	t.Cleanup(func() {
		_ = listener.Close()
		_ = os.Remove(filepath.Join(targetDir, "bus"))
	})

	runtimeDir := filepath.Join(t.TempDir(), "run-user")
	if err := os.Mkdir(runtimeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(runtimeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(targetDir, "bus"), filepath.Join(runtimeDir, "bus")); err != nil {
		t.Fatal(err)
	}

	if err := ValidateUserBus(context.Background(), runtimeDir, os.Geteuid()); !errors.Is(err, errCommandAdmission) {
		t.Fatalf("symlink bus = %v; want admission failure", err)
	}
}
