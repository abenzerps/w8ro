//go:build linux

package main

import (
	"context"
	"errors"
	"golang.org/x/sys/unix"
)

func checkACL(fd int, _ bool) error {
	ctx := context.Background()
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, name := range []string{"system.posix_acl_access", "system.posix_acl_default"} {
		n, err := unix.Fgetxattr(fd, name, nil)
		if errors.Is(err, unix.ENODATA) || errors.Is(err, unix.ENOTSUP) {
			continue
		}
		if err != nil {
			return err
		}
		if n != 0 {
			return errors.New("lifecycle ACL rejected")
		}
	}
	return nil
}
