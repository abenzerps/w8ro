//go:build darwin

package localfs

import (
	"errors"
	"golang.org/x/sys/unix"
)

func syncLifecycleDescriptor(fd int) error {
	return fullLifecycleSync(fd, func(fd int) error { _, err := unix.FcntlInt(uintptr(fd), unix.F_FULLFSYNC, 0); return err }, unix.Fsync)
}

func fullLifecycleSync(fd int, full, fallback func(int) error) error {
	for range maximumEINTRRetries {
		err := full(fd)
		if errors.Is(err, unix.ENOTSUP) {
			return retryLifecycleSync(fd, fallback)
		}
		if !errors.Is(err, unix.EINTR) {
			return err
		}
	}
	return unix.EINTR
}
