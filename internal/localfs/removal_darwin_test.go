//go:build darwin && arm64

package localfs

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

func TestLeaseRemoveRevalidatesACLBeforeUnlink(t *testing.T) {
	for _, kind := range []string{"root", "lock", "target", "late-target"} {
		t.Run(kind, func(t *testing.T) {
			scoped, root := newTestScope(t, safeScratch(t))
			lease, err := scoped.TryLock(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer lease.Close()
			if err := lease.Replace(context.Background(), []byte("SENTINEL")); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(root, scoped.target.String())
			want := CodeTargetUnsafe
			if kind == "root" {
				path = root
				want = CodeRootUnsafe
			}
			if kind == "lock" {
				path = filepath.Join(root, scoped.lock.String())
				want = CodeLockUnsafe
			}
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			inode := info.Sys().(*syscall.Stat_t).Ino
			original := scoped.acl.checkFD
			calls := 0
			scoped.acl.checkFD = func(ctx context.Context, fd int) error {
				var s unix.Stat_t
				if err := unix.Fstat(fd, &s); err != nil {
					return err
				}
				if s.Ino == inode {
					calls++
					if kind != "late-target" || calls == 2 {
						return errUnsafeACL
					}
				}
				return original(ctx, fd)
			}
			scoped.operations.unlink = func(int, string) error { t.Fatal("ACL failure reached unlink"); return nil }
			assertCode(t, lease.Remove(context.Background()), want)
			if _, err := os.Lstat(filepath.Join(root, scoped.target.String())); err != nil {
				t.Fatal("ACL failure changed target")
			}
		})
	}
}
