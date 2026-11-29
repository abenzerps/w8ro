//go:build linux

package localfs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestLingerRecordSurvivesCleanupAndIsRemovedWithInstallation(t *testing.T) {
	home := t.TempDir()
	lease, err := LockLifecycle(context.Background(), home)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	raw := []byte("SENTINEL_RECORD\n")
	if err := lease.WriteLinger(context.Background(), raw); err != nil {
		t.Fatal(err)
	}
	if err := lease.Cleanup(context.Background(), time.Time{}, ""); err != nil {
		t.Fatal(err)
	}
	got, err := lease.ReadLinger(context.Background())
	if err != nil || string(got) != string(raw) {
		t.Fatal(string(got), err)
	}
	info, err := os.Stat(filepath.Join(home, ".local/bin/.w8ro.linger"))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal(info, err)
	}
	plan, err := lease.PlanRemoval(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if plan.Remaining() != 1 {
		t.Fatal(plan.Remaining())
	}
	removed, err := plan.RemoveNext(context.Background())
	if !removed || err != nil {
		t.Fatal(removed, err)
	}
	if _, err := os.Stat(filepath.Join(home, ".w8ro")); !os.IsNotExist(err) {
		t.Fatal("state root created")
	}
}

func TestLingerRecordSyncFailureDoesNotAuthorizeDisable(t *testing.T) {
	for _, directory := range []bool{false, true} {
		t.Run(map[bool]string{false: "file", true: "directory"}[directory], func(t *testing.T) {
			lease, err := LockLifecycle(context.Background(), t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer lease.Close()
			err = lease.writeLinger(context.Background(), []byte("SENTINEL\n"), func(fd int) error {
				var st unix.Stat_t
				if err := unix.Fstat(fd, &st); err != nil {
					return err
				}
				if (st.Mode&unix.S_IFMT == unix.S_IFDIR) == directory {
					return unix.EIO
				}
				return unix.Fsync(fd)
			})
			if !errors.Is(err, unix.EIO) {
				t.Fatal(err)
			}
			got, err := lease.ReadLinger(context.Background())
			if err != nil || got != nil {
				t.Fatal("failed publication retained ownership", string(got), err)
			}
			if err := lease.Cleanup(context.Background(), time.Time{}, ""); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestLingerRecordRejectsUnsafeTargets(t *testing.T) {
	for _, kind := range []string{"symlink", "hardlink", "mode", "oversize"} {
		t.Run(kind, func(t *testing.T) {
			home := t.TempDir()
			lease, err := LockLifecycle(context.Background(), home)
			if err != nil {
				t.Fatal(err)
			}
			defer lease.Close()
			target := filepath.Join(home, ".local/bin/.w8ro.linger")
			other := filepath.Join(home, "sentinel")
			if err := os.WriteFile(other, []byte("SENTINEL"), 0600); err != nil {
				t.Fatal(err)
			}
			switch kind {
			case "symlink":
				err = os.Symlink(other, target)
			case "hardlink":
				err = os.Link(other, target)
			case "mode":
				mustWrite(t, target, 0644, nil)
			case "oversize":
				err = os.WriteFile(target, make([]byte, 513), 0600)
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err := lease.ReadLinger(context.Background()); err == nil {
				t.Fatal("unsafe record read")
			}
		})
	}
}
