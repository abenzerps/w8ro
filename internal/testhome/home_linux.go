//go:build linux

package testhome

import (
	"os"
	"os/exec"
	"strconv"

	"golang.org/x/sys/unix"
)

func guardedCommand(string, []string, string, []string) (*exec.Cmd, error) {
	return nil, guardFailure("kernel proof requires macOS")
}

func relaxUnreadableDirAt(dirFD int, name string) error {
	pathFD, err := unix.Openat(dirFD, name, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(pathFD) }()
	var st unix.Stat_t
	if err := unix.Fstat(pathFD, &st); err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR || st.Uid != uint32(os.Geteuid()) {
		return unix.EPERM
	}
	return unix.Chmod("/proc/self/fd/"+strconv.Itoa(pathFD), 0o700)
}
