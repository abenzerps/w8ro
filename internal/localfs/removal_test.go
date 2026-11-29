package localfs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestLeaseRemoveCanonicalTargetOnly(t *testing.T) {
	scoped, root := newTestScope(t, safeScratch(t))
	lease, err := scoped.TryLock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	neighbor := filepath.Join(root, "neighbor.json")
	if err := os.WriteFile(neighbor, []byte("SENTINEL_NEIGHBOR"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := lease.Replace(context.Background(), []byte("SENTINEL_RUNTIME")); err != nil {
		t.Fatal(err)
	}
	if err := lease.Remove(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(root, scoped.target.String())); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("target still exists")
	}
	if raw, err := os.ReadFile(neighbor); err != nil || string(raw) != "SENTINEL_NEIGHBOR" {
		t.Fatal("neighbor changed")
	}
	scoped.operations.unlink = func(int, string) error { t.Fatal("absent target triggered unlink"); return nil }
	if err := lease.Remove(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := lease.Close(); err != nil {
		t.Fatal(err)
	}
	assertCode(t, lease.Remove(context.Background()), CodeLeaseClosed)
	var missing *LockLease
	assertCode(t, missing.Remove(context.Background()), CodeLeaseClosed)
	assertCode(t, missing.Remove(nil), CodeInvalidArgument)
}

func TestLeaseRemoveRejectsUnsafeTargetWithoutUnlink(t *testing.T) {
	for _, kind := range []string{"symlink", "hardlink", "mode", "directory", "fifo"} {
		t.Run(kind, func(t *testing.T) {
			scoped, root := newTestScope(t, safeScratch(t))
			lease, err := scoped.TryLock(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer lease.Close()
			path := filepath.Join(root, scoped.target.String())
			neighbor := filepath.Join(root, "neighbor")
			if err := os.WriteFile(neighbor, []byte("SENTINEL"), 0o600); err != nil {
				t.Fatal(err)
			}
			switch kind {
			case "symlink":
				err = os.Symlink(neighbor, path)
			case "hardlink":
				err = os.Link(neighbor, path)
			case "mode":
				mustWrite(t, path, 0o644, []byte("SENTINEL"))
			case "directory":
				err = os.Mkdir(path, 0o700)
			case "fifo":
				err = unix.Mkfifo(path, 0o600)
			}
			if err != nil {
				t.Fatal(err)
			}
			scoped.operations.unlink = func(int, string) error { t.Fatal("unsafe target reached unlink"); return nil }
			assertCode(t, lease.Remove(context.Background()), CodeTargetUnsafe)
			if _, err := os.Lstat(path); err != nil {
				t.Fatal("unsafe node changed")
			}
		})
	}
}

func TestLeaseRemoveCancellationAndDurability(t *testing.T) {
	for _, mode := range []string{"cancel", "sync-failure", "eintr-before", "eintr-after", "eintr-raced"} {
		t.Run(mode, func(t *testing.T) {
			scoped, root := newTestScope(t, safeScratch(t))
			lease, err := scoped.TryLock(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer lease.Close()
			if err := lease.Replace(context.Background(), []byte("SENTINEL")); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			unlink := scoped.operations.unlink
			want := Code("")
			switch mode {
			case "cancel":
				cancel()
				want = CodeCanceled
			case "sync-failure":
				scoped.operations.sync = func(int) error { return unix.EIO }
				want = CodeDurability
			case "eintr-before":
				scoped.operations.unlink = func(int, string) error { return unix.EINTR }
				want = CodeIOUnavailable
			case "eintr-after":
				scoped.operations.unlink = func(fd int, name string) error {
					if err := unlink(fd, name); err != nil {
						t.Fatal(err)
					}
					return unix.EINTR
				}
			case "eintr-raced":
				other := filepath.Join(root, "replacement")
				if err := os.WriteFile(other, []byte("SENTINEL_OTHER"), 0o600); err != nil {
					t.Fatal(err)
				}
				scoped.operations.unlink = func(int, string) error {
					if err := os.Rename(other, filepath.Join(root, scoped.target.String())); err != nil {
						t.Fatal(err)
					}
					return unix.EINTR
				}
				want = CodeDurability
			}
			err = lease.Remove(ctx)
			if want == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else {
				assertCode(t, err, want)
			}
			_, statErr := os.Lstat(filepath.Join(root, scoped.target.String()))
			deleted := mode == "sync-failure" || mode == "eintr-after"
			if deleted != errors.Is(statErr, os.ErrNotExist) {
				t.Fatal("incorrect removal outcome")
			}
		})
	}
}
