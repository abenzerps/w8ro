//go:build linux

package runtime

import (
	"context"
	"errors"
	"github.com/abenzerps/w8ro/internal/fsperm"
	"os"
	"os/user"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const loginctlPath = "/usr/bin/loginctl"

// LingerSnapshot binds an observation to the effective user's root-owned marker.
type LingerSnapshot struct {
	UID       int    `json:"uid"`
	User      string `json:"user"`
	Device    uint64 `json:"device"`
	Inode     uint64 `json:"inode"`
	CTimeSec  int64  `json:"ctime_sec"`
	CTimeNsec int64  `json:"ctime_nsec"`
	Enabled   bool   `json:"enabled"`
}

// Linger owns only the current user's loginctl boundary. Construction is inert.
type Linger struct {
	home      string
	identity  func() (int, string, error)
	directory func(context.Context) (int, error)
	openat    func(int, string, int, uint32) (int, error)
	stat      func(int, *unix.Stat_t) error
	statat    func(int, string, *unix.Stat_t, int) error
	command   CommandPort
}

func NewLinger(home string) *Linger {
	return &Linger{home: home, identity: lingerIdentity, directory: openLingerDirectory,
		openat: unix.Openat, stat: unix.Fstat, statat: unix.Fstatat, command: newLoginctlCommandPort()}
}

func lingerIdentity() (int, string, error) {
	uid := os.Geteuid()
	who, err := user.LookupId(strconv.Itoa(uid))
	if err != nil || uid == 0 || who == nil || !validLingerUser(who.Username) || who.Uid != strconv.Itoa(uid) {
		return 0, "", runtimeError(CodeUnavailable)
	}
	return uid, who.Username, nil
}

func validLingerUser(name string) bool {
	if name == "" || name == "." || name == ".." || strings.HasPrefix(name, "-") || len(name) > 256 {
		return false
	}
	for _, c := range name {
		if c <= ' ' || c >= 127 || c == '/' || c == '\\' {
			return false
		}
	}
	return true
}

func openLingerDirectory(ctx context.Context) (int, error) {
	fd, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	for _, name := range []string{"var", "lib", "systemd", "linger"} {
		if err := ctx.Err(); err != nil {
			_ = unix.Close(fd)
			return -1, err
		}
		var st unix.Stat_t
		if err := unix.Fstat(fd, &st); err != nil || st.Uid != 0 || st.Mode&0022 != 0 {
			_ = unix.Close(fd)
			return -1, runtimeError(CodeUnavailable)
		}
		next, err := unix.Openat(fd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		_ = unix.Close(fd)
		if errors.Is(err, unix.ENOENT) && name == "linger" {
			return -1, nil
		}
		if err != nil {
			return -1, err
		}
		fd = next
	}
	return fd, nil
}

// Snapshot never opens a session or invokes the service manager.
func (linger *Linger) Snapshot(ctx context.Context) (LingerSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return LingerSnapshot{}, err
	}
	uid, name, err := linger.identity()
	if err != nil || uid != os.Geteuid() || !validLingerUser(name) {
		return LingerSnapshot{}, runtimeError(CodeUnavailable)
	}
	snapshot := LingerSnapshot{UID: uid, User: name}
	dir, err := linger.directory(ctx)
	if err != nil {
		return snapshot, err
	}
	if dir < 0 {
		return snapshot, nil
	}
	defer func() { _ = unix.Close(dir) }()
	var parent unix.Stat_t
	if err := linger.stat(dir, &parent); err != nil || parent.Uid != 0 || parent.Mode&unix.S_IFMT != unix.S_IFDIR || parent.Mode&0022 != 0 {
		return snapshot, runtimeError(CodeUnavailable)
	}
	fd, err := linger.openat(dir, name, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return snapshot, nil
	}
	if err != nil {
		return snapshot, err
	}
	defer func() { _ = unix.Close(fd) }()
	var st unix.Stat_t
	if err := linger.stat(fd, &st); err != nil || st.Uid != 0 || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Mode&0022 != 0 || st.Nlink != 1 {
		return snapshot, runtimeError(CodeUnavailable)
	}
	var current unix.Stat_t
	if err := linger.statat(dir, name, &current, unix.AT_SYMLINK_NOFOLLOW); err != nil || current.Dev != st.Dev || current.Ino != st.Ino || current.Ctim != st.Ctim || current.Mode != st.Mode || current.Uid != st.Uid || current.Nlink != st.Nlink {
		return snapshot, runtimeError(CodeUncertain)
	}
	snapshot.Enabled, snapshot.Device, snapshot.Inode = true, st.Dev, st.Ino
	snapshot.CTimeSec, snapshot.CTimeNsec = st.Ctim.Sec, st.Ctim.Nsec
	return snapshot, ctx.Err()
}

func (linger *Linger) Set(ctx context.Context, enabled bool) error {
	if err := ctx.Err(); err != nil {
		return mapLingerCommandError(ctx, err)
	}
	uid, name, err := linger.identity()
	if errors.Is(ctx.Err(), context.Canceled) {
		return context.Canceled
	}
	if err != nil || uid != os.Geteuid() || uid == 0 || !validLingerUser(name) {
		return runtimeError(CodeUnavailable)
	}
	verb := "disable-linger"
	if enabled {
		verb = "enable-linger"
	}
	bounded, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	result, err := linger.command.Run(bounded, []string{"--no-ask-password", verb, name})
	defer result.dispose()
	if err != nil {
		return mapLingerCommandError(ctx, err)
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		return context.Canceled
	}
	if result.ExitCode != 0 {
		return runtimeError(CodeUnavailable)
	}
	return nil
}

func mapLingerCommandError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(ctx.Err(), context.Canceled) || errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	var typed *Error
	if errors.As(err, &typed) {
		return err
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return runtimeError(CodeUncertain)
	case errors.Is(err, errCommandAdmission):
		return runtimeError(CodeUnavailable)
	case errors.Is(err, errCommandInvalid):
		return runtimeError(CodeInvalid)
	case errors.Is(err, errCommandCleanup):
		return runtimeError(CodeUncertain)
	default:
		return runtimeError(CodeCommandFailed)
	}
}

// ServiceInstalled proves the exact managed unit without executing systemctl.
func (linger *Linger) ServiceInstalled(ctx context.Context) bool {
	ctx, _ = fsperm.ForOperation(ctx, uint32(os.Geteuid()))
	adapter, err := newAdapter(linger.home, os.Geteuid(), linger.command)
	if err != nil {
		return false
	}
	homeFD, err := adapter.openLockedHome(ctx, false)
	if err != nil {
		return false
	}
	defer func() { _ = unix.Close(homeFD) }()
	tree, err := adapter.openTree(ctx, homeFD, false)
	if err != nil {
		return false
	}
	defer tree.close()
	unit, _, err := adapter.inspectServiceFiles(ctx, tree)
	return err == nil && unit.presence == unitExact
}
