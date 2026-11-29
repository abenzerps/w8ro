package localfs

import (
	"errors"
	"golang.org/x/sys/unix"
)

func retryLifecycleSync(fd int, sync func(int) error) error {
	for range maximumEINTRRetries {
		err := sync(fd)
		if !errors.Is(err, unix.EINTR) {
			return err
		}
	}
	return unix.EINTR
}
