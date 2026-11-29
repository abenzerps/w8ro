package localfs

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// RemoveLifecyclePathFile unlinks only the exact admitted fish configuration.
func RemoveLifecyclePathFile(ctx context.Context, path string, expected []byte) (bool, error) {
	return removeLifecyclePathFile(ctx, path, expected, nil)
}

func removeLifecyclePathFile(ctx context.Context, path string, expected []byte, hook lifecyclePathHook) (bool, error) {
	lease, err := openLifecyclePathDirectory(ctx, filepath.Dir(path), "")
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer func() { _ = lease.Close() }()
	name := filepath.Base(path)
	before, err := pathSnapshot(ctx, lease, name)
	if err != nil {
		return false, err
	}
	if !before.exists {
		return false, nil
	}
	if !bytes.Equal(before.data, expected) {
		return false, localError(CodeTargetUnsafe, nil)
	}
	if hook != nil {
		if err := hook("snapshot"); err != nil {
			return false, err
		}
	}
	after, err := pathSnapshot(ctx, lease, name)
	if err != nil || !equalPathSnapshot(before, after) {
		return false, localError(CodeRaced, err)
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := unix.Unlinkat(lease.binFD(), name, 0); err != nil {
		return false, err
	}
	// An unlink is never interrupted before its durability boundary.
	if hook != nil {
		if err := hook("published"); err != nil {
			return true, err
		}
	}
	if err := syncLifecycleDescriptor(lease.binFD()); err != nil {
		return true, err
	}
	return true, nil
}
