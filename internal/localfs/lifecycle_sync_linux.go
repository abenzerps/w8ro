//go:build linux

package localfs

import "golang.org/x/sys/unix"

func syncLifecycleDescriptor(fd int) error { return retryLifecycleSync(fd, unix.Fsync) }
