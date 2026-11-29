//go:build linux

package opencode

import (
	"context"
	"errors"
	"github.com/abenzerps/w8ro/internal/fsperm"
	"github.com/abenzerps/w8ro/internal/posixacl"
	"os"
	"syscall"
)

type directoryACLState struct {
	ops  *posixacl.Ops
	open func(string, int, uint32) (int, error)
}

func (state directoryACLState) check(ctx context.Context, path string, id filesystemIdentity) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !id.present || id.mode.Perm()&0o020 == 0 {
		return nil
	}
	open := state.open
	if open == nil {
		open = syscall.Open
	}
	fd, err := open(path, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	file := os.NewFile(uintptr(fd), path)
	defer func() { _ = file.Close() }()
	before, err := file.Stat()
	if err != nil {
		return err
	}
	opened, err := identity(before, true)
	if err != nil || opened != id {
		return errUnsafeDirectory
	}
	ops := posixacl.DefaultOps()
	if state.ops != nil {
		ops = *state.ops
	}
	if err := fsperm.CheckPrivateAccess(ctx, ops, fd, uint32(id.mode.Perm())); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		return errors.Join(errUnsafeDirectory, err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	after, err := file.Stat()
	if err != nil {
		return err
	}
	checked, err := identity(after, true)
	if err != nil || checked != id {
		return errUnsafeDirectory
	}
	return nil
}
