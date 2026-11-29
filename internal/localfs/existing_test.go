package localfs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestExistingScopeNeverCreatesMissingRoot(t *testing.T) {
	parent := safeScratch(t)
	root := filepath.Join(parent, "existing-root")
	calls := 0
	scoped, err := NewExistingScopedEntry(root, mustName(t, "state.json"), mustName(t, "mutation.lock"), func(int, int) error { calls++; return nil })
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := exclusiveTestContext(t)
	defer cancel()
	for _, acquire := range []func() error{
		func() error {
			lease, err := scoped.TryLock(ctx)
			if lease != nil {
				_ = lease.Close()
			}
			return err
		},
		func() error {
			return scoped.WithExclusive(ctx, 128, func([]byte, bool, func([]byte) error) error { t.Fatal("missing root reached callback"); return nil })
		},
	} {
		if err := acquire(); !errors.Is(err, unix.ENOENT) {
			t.Fatalf("missing root = %v", err)
		}
	}
	if _, _, err := scoped.Read(ctx, 128); err != nil {
		t.Fatal(err)
	}
	if _, err := scoped.Inspect(ctx, 128); err != nil {
		t.Fatal(err)
	}
	if calls != 0 {
		t.Fatal("missing root reached admit")
	}
	if _, err := os.Lstat(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("root was created")
	}
	if _, err := NewExistingScopedEntry(root, mustName(t, "state.json"), mustName(t, "mutation.lock"), nil); err == nil {
		t.Fatal("nil admission accepted")
	}
}

func TestExistingScopeAdmissionPrecedesLockAndTarget(t *testing.T) {
	parent := safeScratch(t)
	root := filepath.Join(parent, "existing-root")
	mustMkdir(t, root, 0o700)
	rejected := errors.New("SENTINEL_ADMISSION_REJECTED")
	calls := 0
	scoped, err := NewExistingScopedEntry(root, mustName(t, "state.json"), mustName(t, "mutation.lock"), func(parentFD, rootFD int) error {
		calls++
		var parentStat, rootStat unix.Stat_t
		if unix.Fstat(parentFD, &parentStat) != nil || unix.Fstat(rootFD, &rootStat) != nil || parentStat.Ino == rootStat.Ino {
			t.Fatal("admission did not receive distinct open directory FDs")
		}
		return rejected
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := exclusiveTestContext(t)
	defer cancel()
	for _, operation := range []func() error{
		func() error { _, _, err := scoped.Read(ctx, 128); return err },
		func() error { _, err := scoped.Inspect(ctx, 128); return err },
		func() error {
			lease, err := scoped.TryLock(ctx)
			if lease != nil {
				_ = lease.Close()
			}
			return err
		},
		func() error {
			return scoped.WithExclusive(ctx, 128, func([]byte, bool, func([]byte) error) error { t.Fatal("rejected root reached transaction"); return nil })
		},
	} {
		before := calls
		if err := operation(); !errors.Is(err, rejected) || calls != before+1 {
			t.Fatalf("admission = %v; calls = %d", err, calls)
		}
		entries, err := os.ReadDir(root)
		if err != nil || len(entries) != 0 {
			t.Fatal("rejection touched lock or target")
		}
	}
	// Admission still precedes access to an existing unsafe target.
	if err := unix.Mkfifo(filepath.Join(root, "state.json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := scoped.Read(ctx, 128); !errors.Is(err, rejected) {
		t.Fatalf("target accessed before admit: %v", err)
	}
}

func TestExistingScopeAcceptsAndReadmitsEveryOpening(t *testing.T) {
	parent := safeScratch(t)
	root := filepath.Join(parent, "existing-root")
	mustMkdir(t, root, 0o700)
	calls := 0
	scoped, err := NewExistingScopedEntry(root, mustName(t, "state.json"), mustName(t, "mutation.lock"), func(int, int) error { calls++; return nil })
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := exclusiveTestContext(t)
	defer cancel()
	if err := scoped.WithExclusive(ctx, 128, func(_ []byte, exists bool, replace func([]byte) error) error {
		if exists {
			t.Fatal("unexpected target")
		}
		return replace([]byte("SENTINEL_EXISTING_ROOT"))
	}); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatal("mutation admission missing")
	}
	content, exists, err := scoped.Read(context.Background(), 128)
	if err != nil || !exists || string(content) != "SENTINEL_EXISTING_ROOT" || calls != 2 {
		t.Fatal("existing scope read/admission failed")
	}
	if _, err := scoped.Inspect(ctx, 128); err != nil || calls != 3 {
		t.Fatal("inspection did not readmit")
	}
	if err := os.Rename(root, root+"-removed"); err != nil {
		t.Fatal(err)
	}
	if lease, err := scoped.TryLock(ctx); !errors.Is(err, unix.ENOENT) || lease != nil {
		t.Fatal("removed root was recreated")
	}
	if _, err := os.Lstat(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("root reappeared")
	}
}

func TestExistingScopeRejectsRootReplacementBeforeLock(t *testing.T) {
	parent := safeScratch(t)
	root := filepath.Join(parent, "existing-root")
	mustMkdir(t, root, 0o700)
	scoped, err := NewExistingScopedEntry(root, mustName(t, "state.json"), mustName(t, "mutation.lock"), func(int, int) error {
		if err := os.Rename(root, root+"-original"); err != nil {
			t.Fatal(err)
		}
		mustMkdir(t, root, 0o700)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	lease, err := scoped.TryLock(context.Background())
	if lease != nil {
		_ = lease.Close()
		t.Fatal("replaced root acquired a lease")
	}
	assertCode(t, err, CodeRaced)
	for _, path := range []string{root, root + "-original"} {
		entries, err := os.ReadDir(path)
		if err != nil || len(entries) != 0 {
			t.Fatal("root replacement wrote a lock or target")
		}
	}
}
