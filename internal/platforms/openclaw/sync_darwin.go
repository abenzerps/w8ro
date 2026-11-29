//go:build darwin

package openclaw

import (
	"errors"

	"golang.org/x/sys/unix"
)

const maximumSyncEINTRRetries = 128

func syncDescriptor(fd int) error {
	return fullSyncDescriptor(
		fd,
		func(target int) error {
			_, err := unix.FcntlInt(uintptr(target), unix.F_FULLFSYNC, 0)
			return err
		},
		unix.Fsync,
	)
}

func fullSyncDescriptor(fd int, full, fallback func(int) error) error {
	for range maximumSyncEINTRRetries {
		err := full(fd)
		if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EINVAL) {
			return retryFsyncDescriptor(fd, fallback)
		}
		if !errors.Is(err, unix.EINTR) {
			return err
		}
	}
	return unix.EINTR
}

func retryFsyncDescriptor(fd int, syncFn func(int) error) error {
	for range maximumSyncEINTRRetries {
		err := syncFn(fd)
		if !errors.Is(err, unix.EINTR) {
			return err
		}
	}
	return unix.EINTR
}
