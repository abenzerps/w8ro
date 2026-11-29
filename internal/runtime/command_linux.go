//go:build linux

package runtime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	systemctlRuntimeDirTemplate = "/run/user/%d"
	systemctlBusName            = "bus"
	userBusProbeTimeout         = 1 * time.Second
	userBusPollSlice            = 50 * time.Millisecond
)

// errCommandAdmission marks a failed admission or environment precondition of
// the systemctl command boundary; the adapter maps it to runtime_unavailable.
var errCommandAdmission = errors.New("runtime_command_admission")

// commandIdentityBinder binds the verified adapter identity to a command port
// so the child environment is derived from validated values instead of ambient
// process state.
type commandIdentityBinder interface {
	bindCommandIdentity(home string, uid int)
}

// systemctlPort is the Linux system command boundary. It admits the pinned
// systemctl executable, derives the child environment from the bound identity,
// and keeps stdout and stderr in separate bounded buffers that are cleared on
// every return path.
type systemctlPort struct {
	path       string
	home       string
	uid        int
	runtimeDir string
	admit      func(string) error
	command    func(context.Context, string, []string, []string) *exec.Cmd
	grace      time.Duration
	signal     func(int, syscall.Signal) error
	afterStart func()
}

func NewExecCommandPort() CommandPort {
	return &systemctlPort{
		path:    SystemctlPath,
		uid:     -1,
		admit:   admitSystemctlExecutable,
		command: execSystemctlCommand,
		grace:   commandTerminationGrace,
	}
}

func (port *systemctlPort) bindCommandIdentity(home string, uid int) {
	port.home = home
	port.uid = uid
	port.runtimeDir = runtimeDirForUID(uid)
}

func runtimeDirForUID(uid int) string {
	return fmt.Sprintf(systemctlRuntimeDirTemplate, uid)
}

func execSystemctlCommand(
	ctx context.Context,
	path string,
	arguments []string,
	environment []string,
) *exec.Cmd {
	command := exec.CommandContext(ctx, path, arguments...)
	command.Env = environment
	return command
}

func (port *systemctlPort) Run(
	ctx context.Context,
	arguments []string,
) (CommandResult, error) {
	if ctx == nil || len(arguments) == 0 || port == nil || port.path == "" ||
		port.admit == nil || port.command == nil {
		return CommandResult{}, errCommandInvalid
	}
	if err := ctx.Err(); err != nil {
		return CommandResult{}, err
	}
	if port.uid < 0 || !validHomePath(port.home) {
		return CommandResult{}, errCommandAdmission
	}
	if err := port.admit(port.path); err != nil {
		return CommandResult{}, errCommandAdmission
	}
	environment, err := port.environment(ctx)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return CommandResult{}, err
		}
		return CommandResult{}, errCommandAdmission
	}
	return runBoundedLinuxCommand(
		ctx,
		port.path,
		arguments,
		environment,
		port.command,
		port.grace,
		port.signal,
		port.afterStart,
	)
}

// loginctlPort is the Linux system-bus command boundary for loginctl. Unlike
// systemctl --user, loginctl talks to the system D-Bus and must not require a
// live per-user session bus socket.
type loginctlPort struct {
	path       string
	admit      func(string) error
	command    func(context.Context, string, []string, []string) *exec.Cmd
	grace      time.Duration
	signal     func(int, syscall.Signal) error
	afterStart func()
}

func newLoginctlCommandPort() *loginctlPort {
	return &loginctlPort{
		path:    loginctlPath,
		admit:   admitSystemctlExecutable,
		command: execSystemctlCommand,
		grace:   commandTerminationGrace,
	}
}

func loginctlEnvironment() []string {
	return []string{
		"PATH=/usr/bin:/bin",
		"LANG=C",
		"LC_ALL=C",
		"TZ=UTC",
		"SYSTEMD_COLORS=0",
		"SYSTEMD_PAGER=cat",
		"NO_COLOR=1",
	}
}

func (port *loginctlPort) Run(
	ctx context.Context,
	arguments []string,
) (CommandResult, error) {
	if ctx == nil || len(arguments) == 0 || port == nil || port.path == "" ||
		port.admit == nil || port.command == nil {
		return CommandResult{}, errCommandInvalid
	}
	if err := ctx.Err(); err != nil {
		return CommandResult{}, err
	}
	if err := port.admit(port.path); err != nil {
		return CommandResult{}, errCommandAdmission
	}
	return runBoundedLinuxCommand(
		ctx,
		port.path,
		arguments,
		loginctlEnvironment(),
		port.command,
		port.grace,
		port.signal,
		port.afterStart,
	)
}

func runBoundedLinuxCommand(
	ctx context.Context,
	path string,
	arguments []string,
	environment []string,
	build func(context.Context, string, []string, []string) *exec.Cmd,
	grace time.Duration,
	signal func(int, syscall.Signal) error,
	afterStart func(),
) (CommandResult, error) {
	args := append([]string(nil), arguments...)
	command := build(ctx, path, args, environment)
	var stdout boundedCommandOutput
	var stderr boundedCommandOutput
	command.Stdout = &stdout
	command.Stderr = &stderr
	owned, startErr := startOwnedProcess(
		ctx,
		command,
		grace,
		signal,
		afterStart,
	)
	if startErr != nil {
		stdout.dispose()
		stderr.dispose()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return CommandResult{}, ctxErr
		}
		return CommandResult{}, errCommandExecution
	}
	waitErr := command.Wait()
	cleanupErr := owned.finish(ctx, waitErr)
	if stdout.overflow || stderr.overflow {
		stdout.dispose()
		stderr.dispose()
		return CommandResult{}, errCommandOutputTooLarge
	}
	stderr.dispose()
	if cleanupErr != nil {
		stdout.dispose()
		return CommandResult{}, errCommandCleanup
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		stdout.dispose()
		return CommandResult{}, ctxErr
	}
	if waitErr == nil {
		return CommandResult{Output: stdout.take()}, nil
	}
	if errors.Is(waitErr, exec.ErrWaitDelay) {
		stdout.dispose()
		return CommandResult{}, errCommandExecution
	}
	var exitError *exec.ExitError
	if errors.As(waitErr, &exitError) {
		return CommandResult{
			ExitCode: exitError.ExitCode(),
			Output:   stdout.take(),
		}, nil
	}
	stdout.dispose()
	return CommandResult{}, errCommandExecution
}

// environment builds the accepted deterministic child environment from the
// bound identity. No ambient variable is forwarded, and the canonical runtime
// directory and user bus socket must pass owner/type/mode and liveness checks
// first; an absent or stale bus socket is rejected because the user manager is
// unreachable.
func (port *systemctlPort) environment(ctx context.Context) ([]string, error) {
	runtimeDir := port.runtimeDir
	if runtimeDir == "" {
		runtimeDir = runtimeDirForUID(port.uid)
	}
	if err := ValidateUserBus(ctx, runtimeDir, port.uid); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		return nil, errCommandAdmission
	}
	busPath := filepath.Join(runtimeDir, systemctlBusName)
	return []string{
		"PATH=/usr/bin:/bin",
		"LANG=C",
		"LC_ALL=C",
		"TZ=UTC",
		"HOME=" + port.home,
		"XDG_RUNTIME_DIR=" + runtimeDir,
		"DBUS_SESSION_BUS_ADDRESS=unix:path=" + busPath,
		"SYSTEMD_COLORS=0",
		"SYSTEMD_PAGER=cat",
		"NO_COLOR=1",
	}, nil
}

func admitSystemctlExecutable(path string) error {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return errCommandAdmission
	}
	info, err := os.Lstat(resolved)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return errCommandAdmission
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != 0 {
		return errCommandAdmission
	}
	mode := info.Mode().Perm()
	if mode&0o111 == 0 || mode&0o022 != 0 {
		return errCommandAdmission
	}
	return nil
}

// ValidateUserBus verifies that runtimeDir is a real directory owned by uid
// with exact 0700 permissions (including special mode bits), that its child
// "bus" entry is a socket owned by uid, and that a zero-byte non-blocking
// stream connect through /proc/self/fd/<dirFD>/bus reaches a live listener.
// Parent context cancellation and deadline errors are preserved.
func ValidateUserBus(ctx context.Context, runtimeDir string, uid int) error {
	if ctx == nil {
		return errCommandInvalid
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if uid < 0 || !validAbsolutePath(runtimeDir) {
		return errCommandAdmission
	}
	dirFD, err := openNoFollowDirectory(runtimeDir)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return errCommandAdmission
	}
	defer func() { _ = unix.Close(dirFD) }()

	var dirStat unix.Stat_t
	if err := unix.Fstat(dirFD, &dirStat); err != nil ||
		dirStat.Mode&unix.S_IFMT != unix.S_IFDIR ||
		int64(dirStat.Uid) != int64(uid) ||
		dirStat.Mode&0o7777 != 0o700 {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return errCommandAdmission
	}

	var busStat unix.Stat_t
	if err := unix.Fstatat(dirFD, systemctlBusName, &busStat, unix.AT_SYMLINK_NOFOLLOW); err != nil ||
		busStat.Mode&unix.S_IFMT != unix.S_IFSOCK ||
		int64(busStat.Uid) != int64(uid) {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return errCommandAdmission
	}

	if err := probeUserBusSocket(ctx, dirFD); err != nil {
		return err
	}

	var afterStat unix.Stat_t
	if err := unix.Fstatat(dirFD, systemctlBusName, &afterStat, unix.AT_SYMLINK_NOFOLLOW); err != nil ||
		afterStat.Mode&unix.S_IFMT != unix.S_IFSOCK ||
		int64(afterStat.Uid) != int64(uid) ||
		afterStat.Dev != busStat.Dev ||
		afterStat.Ino != busStat.Ino {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return errCommandAdmission
	}

	canonicalDirFD, err := openNoFollowDirectory(runtimeDir)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return errCommandAdmission
	}
	defer func() { _ = unix.Close(canonicalDirFD) }()

	var canonicalDirStat unix.Stat_t
	if err := unix.Fstat(canonicalDirFD, &canonicalDirStat); err != nil ||
		canonicalDirStat.Mode&unix.S_IFMT != unix.S_IFDIR ||
		int64(canonicalDirStat.Uid) != int64(uid) ||
		canonicalDirStat.Mode&0o7777 != 0o700 ||
		canonicalDirStat.Dev != dirStat.Dev ||
		canonicalDirStat.Ino != dirStat.Ino {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return errCommandAdmission
	}

	return ctx.Err()
}

func openNoFollowDirectory(path string) (int, error) {
	for {
		fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		return fd, err
	}
}

func probeUserBusSocket(ctx context.Context, dirFD int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	sockFD, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return errCommandAdmission
	}
	defer func() { _ = unix.Close(sockFD) }()

	addr := &unix.SockaddrUnix{
		Name: "/proc/self/fd/" + strconv.Itoa(dirFD) + "/" + systemctlBusName,
	}
	deadline := time.Now().Add(userBusProbeTimeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		err = unix.Connect(sockFD, addr)
		if err == nil {
			return ctx.Err()
		}
		if errors.Is(err, unix.EINPROGRESS) {
			return waitUserBusConnect(ctx, sockFD, deadline)
		}
		if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EINTR) {
			remaining := time.Until(deadline)
			if remaining <= 0 {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return ctxErr
				}
				return errCommandAdmission
			}
			wait := userBusPollSlice
			if remaining < wait {
				wait = remaining
			}
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
			continue
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return errCommandAdmission
	}
}

func waitUserBusConnect(ctx context.Context, sockFD int, deadline time.Time) error {
	pollFDs := []unix.PollFd{{Fd: int32(sockFD), Events: unix.POLLOUT}}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			return errCommandAdmission
		}
		slice := userBusPollSlice
		if remaining < slice {
			slice = remaining
		}
		timeoutMs := int(slice / time.Millisecond)
		if timeoutMs < 1 {
			timeoutMs = 1
		}
		pollFDs[0].Revents = 0
		n, err := unix.Poll(pollFDs, timeoutMs)
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			return errCommandAdmission
		}
		if n == 0 {
			continue
		}
		if pollFDs[0].Revents&(unix.POLLERR|unix.POLLNVAL) != 0 {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			return errCommandAdmission
		}
		soErr, sockOptErr := unix.GetsockoptInt(sockFD, unix.SOL_SOCKET, unix.SO_ERROR)
		if sockOptErr != nil || soErr != 0 {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			return errCommandAdmission
		}
		return ctx.Err()
	}
}
