//go:build !darwin

package openclaw

import (
	"errors"

	"golang.org/x/sys/unix"
)

const maximumSyncEINTRRetries = 128

func syncDescriptor(fd int) error {
	for range maximumSyncEINTRRetries {
		err := unix.Fsync(fd)
		if !errors.Is(err, unix.EINTR) {
			return err
		}
	}
	return unix.EINTR
}
