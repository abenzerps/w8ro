//go:build darwin

package testhome

import (
	"os"
	"os/exec"
	"strconv"

	"golang.org/x/sys/unix"
)

func guardedCommand(binary string, args []string, realHome string, allow []string) (*exec.Cmd, error) {
	quote := strconv.Quote
	profile := "(version 1) (allow default) (deny file-read-data file-write* (require-all (subpath " + quote(realHome) + ") (require-not (literal " + quote(realHome) + "))"
	for _, path := range allow {
		profile += " (require-not (subpath " + quote(path) + "))"
	}
	profile += "))"
	// Overrides cannot turn the real state roots into exceptions.
	for _, root := range protectedHomeRoots(realHome) {
		profile += " (deny file-read* file-write* (subpath " + quote(root) + "))"
	}
	cmd := exec.Command("/usr/bin/sandbox-exec", append([]string{"-p", profile, binary}, args...)...)
	return cmd, nil
}

func relaxUnreadableDirAt(dirFD int, name string) error {
	var st unix.Stat_t
	if err := unix.Fstatat(dirFD, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR || st.Uid != uint32(os.Geteuid()) {
		return unix.EPERM
	}
	return unix.Fchmodat(dirFD, name, 0o700, unix.AT_SYMLINK_NOFOLLOW)
}
