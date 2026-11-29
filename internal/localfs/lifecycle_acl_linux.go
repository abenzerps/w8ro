//go:build linux

package localfs

import (
	"context"
	"errors"
	"github.com/abenzerps/w8ro/internal/posixacl"
	"golang.org/x/sys/unix"
)

func lifecycleACL(ctx context.Context, fd int, _ bool) error {
	return lifecycleACLWithOps(ctx, posixacl.DefaultOps(), fd)
}

func lifecycleACLWithOps(ctx context.Context, ops posixacl.Ops, fd int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, name := range []string{"system.posix_acl_access", "system.posix_acl_default"} {
		n, err := ops.Fgetxattr(fd, name, nil)
		if errors.Is(err, unix.ENOTSUP) {
			mode, statErr := ops.Fstat(fd)
			if statErr != nil {
				return statErr
			}
			// The trusted root-only sticky exception is not a private-group widening.
			if mode&0o020 != 0 && mode&0o7777 != 0o1777 {
				return err
			}
			continue
		}
		if errors.Is(err, unix.ENODATA) {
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
