//go:build darwin

package localfs

import (
	"bytes"
	"errors"
	"golang.org/x/sys/unix"
)

func lifecyclePathTimes(fd int) (uint32, unix.Timespec, unix.Timespec, error) {
	var st unix.Stat_t
	err := unix.Fstat(fd, &st)
	return st.Gid, st.Mtim, st.Ctim, err
}

func admitLifecyclePathAttributes(names []byte, _ bool) error {
	if len(names) == 0 || bytes.Equal(names, []byte("com.apple.provenance\x00")) {
		return nil
	}
	return errors.New("shell file attributes rejected")
}
