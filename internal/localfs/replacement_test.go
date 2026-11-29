package localfs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

const replacementSentinel = "SENTINEL_ATOMIC_REPLACEMENT_DO_NOT_ECHO"

const replaceCrashEnvironment = "W8RO_LOCALFS_REPLACE_CRASH_HELPER"
const replaceUmaskEnvironment = "W8RO_LOCALFS_REPLACE_UMASK_HELPER"

func TestLockedReadAndReplaceLifecycle(t *testing.T) {
	parent := safeScratch(t)
	scoped, root := newTestScope(t, parent)
	lease, err := scoped.TryLock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	copyLease := *lease
	content, exists, err := copyLease.Read(context.Background(), 1024)
	if err != nil || exists || content != nil {
		t.Fatal("missing locked read failed")
	}

	input := []byte(replacementSentinel)
	before := bytes.Clone(input)
	if err := lease.Replace(context.Background(), input); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(input, before) {
		t.Fatal("replace mutated caller content")
	}
	assertCanonicalTarget(t, root, replacementSentinel)
	content, exists, err = copyLease.Read(context.Background(), int64(len(input)))
	if err != nil || !exists || string(content) != replacementSentinel {
		t.Fatal("locked read did not return replacement")
	}
	content[0] = 'X'
	assertCanonicalTarget(t, root, replacementSentinel)

	second := []byte("second-complete-value")
	if err := copyLease.Replace(context.Background(), second); err != nil {
		t.Fatal(err)
	}
	assertCanonicalTarget(t, root, string(second))
	beforeFD := descriptorCount(t)
	for index := range 25 {
		value := []byte{byte('a' + index%26)}
		if err := lease.Replace(context.Background(), value); err != nil {
			t.Fatal(err)
		}
		if _, exists, err := lease.Read(context.Background(), 1); err != nil || !exists {
			t.Fatal("repeated locked operation failed")
		}
	}
	afterFD := descriptorCount(t)
	if beforeFD >= 0 && afterFD > beforeFD+2 {
		t.Fatalf("locked operations leaked descriptors: %d -> %d", beforeFD, afterFD)
	}
	assertNoPersistentArtifacts(t, root)
	if err := lease.Cleanup(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := lease.Close(); err != nil {
		t.Fatal(err)
	}
	for _, operation := range []func() error{
		func() error { _, _, err := copyLease.Read(context.Background(), 10); return err },
		func() error { return copyLease.Replace(context.Background(), []byte("x")) },
		func() error { return copyLease.Cleanup(context.Background()) },
	} {
		assertCode(t, operation(), CodeLeaseClosed)
	}
	var nilLease *LockLease
	_, _, err = nilLease.Read(context.Background(), 1)
	assertCode(t, err, CodeLeaseClosed)
	assertCode(t, (&LockLease{}).Replace(context.Background(), []byte("x")), CodeLeaseClosed)
}

func TestLockedReadRejectsUnsafeTypesAndInvalidLeaseIdentity(t *testing.T) {
	for _, test := range []struct {
		name   string
		create func(*testing.T, string)
	}{
		{name: "directory", create: func(t *testing.T, path string) { mustMkdir(t, path, 0o700) }},
		{name: "fifo", create: func(t *testing.T, path string) {
			if err := syscall.Mkfifo(path, 0o600); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			parent := safeScratch(t)
			scoped, root := newTestScope(t, parent)
			lease, err := scoped.TryLock(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer lease.Close()
			test.create(t, filepath.Join(root, "state.json"))
			_, _, err = lease.Read(context.Background(), 1024)
			assertCode(t, err, CodeTargetUnsafe)
		})
	}

	parent := safeScratch(t)
	scoped, root := newTestScope(t, parent)
	lease, err := scoped.TryLock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(root, "mutation.lock"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, err = lease.Read(context.Background(), 10)
	assertCode(t, err, CodeLockUnsafe)
	if err := os.Chmod(filepath.Join(root, "mutation.lock"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(root, 0o755); err != nil {
		t.Fatal(err)
	}
	_, _, err = lease.Read(context.Background(), 10)
	assertCode(t, err, CodeRootUnsafe)
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := lease.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestLockedReadValidationAndCancellation(t *testing.T) {
	parent := safeScratch(t)
	scoped, root := newTestScope(t, parent)
	lease, err := scoped.TryLock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	target := filepath.Join(root, "state.json")
	mustWrite(t, target, 0o600, []byte(replacementSentinel))
	_, _, err = lease.Read(context.Background(), int64(len(replacementSentinel)-1))
	assertCode(t, err, CodeTooLarge)
	if err := os.Chmod(target, 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, err = lease.Read(context.Background(), 1024)
	assertCode(t, err, CodeTargetUnsafe)
	if err := os.Remove(target); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("mutation.lock", target); err != nil {
		t.Fatal(err)
	}
	_, _, err = lease.Read(context.Background(), 1024)
	assertCode(t, err, CodeTargetUnsafe)
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err = lease.Read(canceled, 1024)
	assertCode(t, err, CodeCanceled)
	assertCode(t, lease.Replace(canceled, []byte("new")), CodeCanceled)
	assertCode(t, lease.Cleanup(canceled), CodeCanceled)
	assertNoTemporaryNames(t, root)
	assertCode(t, lease.Replace(context.Background(), nil), CodeInvalidArgument)
	assertCode(t, lease.Replace(context.Background(), []byte{}), CodeInvalidArgument)
}

func TestReplaceRejectsUnsafeTargetsWithoutMutation(t *testing.T) {
	tests := []struct {
		name   string
		create func(*testing.T, string, string)
	}{
		{name: "symlink", create: func(t *testing.T, root, target string) {
			mustWrite(t, filepath.Join(root, "other"), 0o600, []byte("other"))
			mustSymlink(t, "other", target)
		}},
		{name: "directory", create: func(t *testing.T, _, target string) { mustMkdir(t, target, 0o700) }},
		{name: "fifo", create: func(t *testing.T, _, target string) {
			if err := syscall.Mkfifo(target, 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "wrong mode", create: func(t *testing.T, _, target string) { mustWrite(t, target, 0o644, []byte("old")) }},
		{name: "hard link", create: func(t *testing.T, root, target string) {
			mustWrite(t, target, 0o600, []byte("old"))
			if err := os.Link(target, filepath.Join(root, "linked")); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			parent := safeScratch(t)
			scoped, root := newTestScope(t, parent)
			lease, err := scoped.TryLock(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer lease.Close()
			target := filepath.Join(root, "state.json")
			test.create(t, root, target)
			before := secureTreeSnapshot(t, root)
			err = lease.Replace(context.Background(), []byte(replacementSentinel))
			assertCode(t, err, CodeTargetUnsafe)
			if !sameSecureTreeSnapshot(before, secureTreeSnapshot(t, root)) {
				t.Fatal("unsafe target or unrelated content changed")
			}
			assertNoTemporaryNames(t, root)
		})
	}
}

func TestCleanupVerifiedTemporariesOnly(t *testing.T) {
	parent := safeScratch(t)
	scoped, root := newTestScope(t, parent)
	lease, err := scoped.TryLock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	validA := ".state.json.tmp-00000000000000000000000000000001"
	validB := ".state.json.tmp-00000000000000000000000000000002"
	mustWrite(t, filepath.Join(root, validA), 0o600, []byte(replacementSentinel))
	mustWrite(t, filepath.Join(root, validB), 0o600, []byte(replacementSentinel))
	mustWrite(t, filepath.Join(root, ".state.json.tmp-short"), 0o600, []byte("keep"))
	mustWrite(t, filepath.Join(root, "unrelated"), 0o600, []byte("keep"))
	if err := lease.Cleanup(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(root, validA)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("verified temp remained")
	}
	if _, err := os.Lstat(filepath.Join(root, validB)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("verified temp remained")
	}
	for _, name := range []string{".state.json.tmp-short", "unrelated", "mutation.lock"} {
		if _, err := os.Lstat(filepath.Join(root, name)); err != nil {
			t.Fatal("unrelated entry removed")
		}
	}
	if err := lease.Cleanup(context.Background()); err != nil {
		t.Fatal("cleanup not idempotent")
	}
}

func TestCleanupUsesIndependentBoundedDirectoryScan(t *testing.T) {
	t.Run("same lease sees later temporary", func(t *testing.T) {
		parent := safeScratch(t)
		scoped, root := newTestScope(t, parent)
		lease, err := scoped.TryLock(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer lease.Close()

		first := ".state.json.tmp-00000000000000000000000000000001"
		second := ".state.json.tmp-00000000000000000000000000000002"
		unrelated := filepath.Join(root, "unrelated")
		mustWrite(t, filepath.Join(root, first), 0o600, []byte("temporary-one"))
		mustWrite(t, unrelated, 0o600, []byte("keep"))
		if err := lease.Cleanup(context.Background()); err != nil {
			t.Fatal(err)
		}
		mustWrite(t, filepath.Join(root, second), 0o600, []byte("temporary-two"))
		if err := lease.Cleanup(context.Background()); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(filepath.Join(root, second)); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("second cleanup did not see later temporary")
		}
		assertCanonicalFile(t, unrelated, "keep")

		firstNames, err := directoryNames(context.Background(), lease.state.rootFD)
		if err != nil {
			t.Fatal(err)
		}
		secondNames, err := directoryNames(context.Background(), lease.state.rootFD)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Join(firstNames, "\x00") != strings.Join(secondNames, "\x00") {
			t.Fatal("directory scan changed stable root descriptor offset")
		}
	})

	t.Run("entry bound is no mutation", func(t *testing.T) {
		parent := safeScratch(t)
		scoped, root := newTestScope(t, parent)
		lease, err := scoped.TryLock(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer lease.Close()
		temporary := ".state.json.tmp-00000000000000000000000000000003"
		mustWrite(t, filepath.Join(root, temporary), 0o600, []byte("temporary"))
		for index := range maximumDirectoryEntries {
			mustWrite(t, filepath.Join(root, fmt.Sprintf("unrelated-%03d", index)), 0o600, []byte("keep"))
		}
		assertCode(t, lease.Cleanup(context.Background()), CodeTooLarge)
		assertCanonicalFile(t, filepath.Join(root, temporary), "temporary")
		assertCanonicalFile(t, filepath.Join(root, "unrelated-000"), "keep")
		assertCanonicalFile(t, filepath.Join(root, fmt.Sprintf("unrelated-%03d", maximumDirectoryEntries-1)), "keep")
	})
}

func TestCleanupFailsClosedForUnsafeTemporary(t *testing.T) {
	tests := []struct {
		name   string
		create func(*testing.T, string, string)
	}{
		{name: "symlink", create: func(t *testing.T, root, path string) {
			mustWrite(t, filepath.Join(root, "other"), 0o600, []byte("keep"))
			mustSymlink(t, "other", path)
		}},
		{name: "directory", create: func(t *testing.T, _, path string) { mustMkdir(t, path, 0o700) }},
		{name: "fifo", create: func(t *testing.T, _, path string) {
			if err := syscall.Mkfifo(path, 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "wrong mode", create: func(t *testing.T, _, path string) { mustWrite(t, path, 0o644, []byte(replacementSentinel)) }},
		{name: "hard link", create: func(t *testing.T, root, path string) {
			mustWrite(t, path, 0o600, []byte(replacementSentinel))
			if err := os.Link(path, filepath.Join(root, "linked")); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			parent := safeScratch(t)
			scoped, root := newTestScope(t, parent)
			lease, err := scoped.TryLock(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer lease.Close()
			safeName := ".state.json.tmp-00000000000000000000000000000001"
			unsafeName := ".state.json.tmp-00000000000000000000000000000002"
			mustWrite(t, filepath.Join(root, safeName), 0o600, []byte(replacementSentinel))
			test.create(t, root, filepath.Join(root, unsafeName))
			before := secureTreeSnapshot(t, root)
			assertCode(t, lease.Cleanup(context.Background()), CodeTemporaryUnsafe)
			if !sameSecureTreeSnapshot(before, secureTreeSnapshot(t, root)) {
				t.Fatal("cleanup mutated tree before unsafe-temp rejection")
			}
		})
	}
}

func TestReplaceOperationFailuresAndFullWrite(t *testing.T) {
	t.Run("partial and EINTR", func(t *testing.T) {
		parent := safeScratch(t)
		scoped, root := newTestScope(t, parent)
		baseWrite := scoped.operations.write
		calls := 0
		cloexec := false
		scoped.operations.write = func(fd int, value []byte) (int, error) {
			calls++
			flags, flagErr := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0)
			if flagErr == nil && flags&unix.FD_CLOEXEC != 0 {
				cloexec = true
			}
			if calls == 1 {
				return 0, unix.EINTR
			}
			if len(value) > 3 {
				value = value[:3]
			}
			return baseWrite(fd, value)
		}
		lease, err := scoped.TryLock(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer lease.Close()
		if err := lease.Replace(context.Background(), []byte(replacementSentinel)); err != nil {
			t.Fatal(err)
		}
		assertCanonicalTarget(t, root, replacementSentinel)
		if calls < 3 {
			t.Fatal("partial-write seam was not exercised")
		}
		if !cloexec {
			t.Fatal("temporary descriptor lacked CLOEXEC")
		}
	})

	for _, test := range []struct {
		name      string
		configure func(*ScopedEntry)
		code      Code
		newTarget bool
	}{
		{name: "write", configure: func(scoped *ScopedEntry) {
			scoped.operations.write = func(int, []byte) (int, error) { return 0, unix.EIO }
		}, code: CodeIOUnavailable},
		{name: "file flush", configure: func(scoped *ScopedEntry) {
			base := scoped.operations.sync
			calls := 0
			scoped.operations.sync = func(fd int) error {
				calls++
				if calls == 1 {
					return unix.EIO
				}
				return base(fd)
			}
		}, code: CodeIOUnavailable},
		{name: "rename", configure: func(scoped *ScopedEntry) {
			scoped.operations.rename = func(int, string, int, string) error { return unix.EIO }
		}, code: CodeIOUnavailable},
		{name: "directory flush", configure: func(scoped *ScopedEntry) {
			base := scoped.operations.sync
			calls := 0
			scoped.operations.sync = func(fd int) error {
				calls++
				if calls == 2 {
					return unix.EIO
				}
				return base(fd)
			}
		}, code: CodeDurability, newTarget: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			parent := safeScratch(t)
			scoped, root := newTestScope(t, parent)
			test.configure(scoped)
			lease, err := scoped.TryLock(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer lease.Close()
			old := "old-complete-value"
			mustWrite(t, filepath.Join(root, "state.json"), 0o600, []byte(old))
			err = lease.Replace(context.Background(), []byte(replacementSentinel))
			assertCode(t, err, test.code)
			if test.newTarget {
				assertCanonicalTarget(t, root, replacementSentinel)
			} else {
				assertCanonicalTarget(t, root, old)
				assertNoTemporaryNames(t, root)
			}
		})
	}
}

func TestReplaceRenameEINTRReconciliation(t *testing.T) {
	t.Run("no operation", func(t *testing.T) {
		parent := safeScratch(t)
		scoped, root := newTestScope(t, parent)
		calls := 0
		scoped.operations.rename = func(int, string, int, string) error {
			calls++
			return unix.EINTR
		}
		lease, err := scoped.TryLock(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer lease.Close()
		mustWrite(t, filepath.Join(root, "state.json"), 0o600, []byte("old-complete-value"))
		err = lease.Replace(context.Background(), []byte(replacementSentinel))
		assertCode(t, err, CodeIOUnavailable)
		if calls != 1 {
			t.Fatal("rename EINTR was retried")
		}
		assertCanonicalTarget(t, root, "old-complete-value")
		assertNoTemporaryNames(t, root)
	})

	t.Run("committed operation", func(t *testing.T) {
		parent := safeScratch(t)
		scoped, root := newTestScope(t, parent)
		baseRename := scoped.operations.rename
		baseSync := scoped.operations.sync
		renameCalls := 0
		syncCalls := 0
		scoped.operations.rename = func(oldFD int, oldName string, newFD int, newName string) error {
			renameCalls++
			if err := baseRename(oldFD, oldName, newFD, newName); err != nil {
				return err
			}
			return unix.EINTR
		}
		scoped.operations.sync = func(fd int) error {
			syncCalls++
			return baseSync(fd)
		}
		lease, err := scoped.TryLock(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer lease.Close()
		mustWrite(t, filepath.Join(root, "state.json"), 0o600, []byte("old-complete-value"))
		if err := lease.Replace(context.Background(), []byte(replacementSentinel)); err != nil {
			t.Fatal(err)
		}
		if renameCalls != 1 || syncCalls < 2 {
			t.Fatal("committed rename EINTR was not reconciled and directory-synced")
		}
		assertCanonicalTarget(t, root, replacementSentinel)
		assertNoPersistentArtifacts(t, root)
	})

	t.Run("ambiguous facts", func(t *testing.T) {
		parent := safeScratch(t)
		scoped, root := newTestScope(t, parent)
		calls := 0
		scoped.operations.rename = func(_ int, _ string, newFD int, newName string) error {
			calls++
			if err := unix.Unlinkat(newFD, newName, 0); err != nil {
				return err
			}
			return unix.EINTR
		}
		lease, err := scoped.TryLock(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer lease.Close()
		mustWrite(t, filepath.Join(root, "state.json"), 0o600, []byte("old-complete-value"))
		err = lease.Replace(context.Background(), []byte(replacementSentinel))
		assertCode(t, err, CodeDurability)
		if calls != 1 || err.Error() != string(CodeDurability) || strings.Contains(err.Error(), replacementSentinel) {
			t.Fatal("ambiguous rename outcome was not safely classified")
		}
		entries, readErr := os.ReadDir(root)
		if readErr != nil {
			t.Fatal(readErr)
		}
		temporaryFound := false
		for _, entry := range entries {
			if scoped.isTemporaryName(entry.Name()) {
				temporaryFound = true
			}
		}
		if !temporaryFound {
			t.Fatal("ambiguous rename outcome deleted possible canonical inode")
		}
	})
}

func TestCleanupUnlinkEINTRReconciliation(t *testing.T) {
	for _, test := range []struct {
		name      string
		committed bool
		replaced  bool
	}{
		{name: "no operation"},
		{name: "completed operation", committed: true},
		{name: "different identity", replaced: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			parent := safeScratch(t)
			scoped, root := newTestScope(t, parent)
			stagingPath := filepath.Join(root, "replacement-source")
			baseUnlink := scoped.operations.unlink
			baseSync := scoped.operations.sync
			unlinkCalls := 0
			syncCalls := 0
			scoped.operations.unlink = func(fd int, name string) error {
				unlinkCalls++
				if test.committed || test.replaced {
					if err := baseUnlink(fd, name); err != nil {
						return err
					}
					if test.replaced {
						if err := os.Rename(stagingPath, filepath.Join(root, name)); err != nil {
							return err
						}
					}
				}
				return unix.EINTR
			}
			scoped.operations.sync = func(fd int) error {
				syncCalls++
				return baseSync(fd)
			}
			lease, err := scoped.TryLock(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer lease.Close()
			name := ".state.json.tmp-00000000000000000000000000000004"
			path := filepath.Join(root, name)
			mustWrite(t, path, 0o600, []byte("temporary"))
			if test.replaced {
				mustWrite(t, stagingPath, 0o600, []byte("replacement"))
				originalInfo, originalErr := os.Lstat(path)
				if originalErr != nil || !originalInfo.Mode().IsRegular() || originalInfo.Mode().Perm() != 0o600 {
					t.Fatal("original temporary metadata unsafe")
				}
				replacementInfo, replacementErr := os.Lstat(stagingPath)
				if replacementErr != nil || !replacementInfo.Mode().IsRegular() || replacementInfo.Mode().Perm() != 0o600 {
					t.Fatal("staged replacement metadata unsafe")
				}
				originalStat, originalOK := originalInfo.Sys().(*syscall.Stat_t)
				replacementStat, replacementOK := replacementInfo.Sys().(*syscall.Stat_t)
				if !originalOK || !replacementOK ||
					originalStat.Uid != uint32(os.Geteuid()) || replacementStat.Uid != uint32(os.Geteuid()) ||
					originalStat.Dev != replacementStat.Dev || originalStat.Ino == replacementStat.Ino {
					t.Fatal("staged replacement identity was not deterministically distinct")
				}
			}
			err = lease.Cleanup(context.Background())
			if test.committed {
				if err != nil || syncCalls == 0 {
					t.Fatal("completed unlink EINTR was not reconciled and synced")
				}
				if _, statErr := os.Lstat(path); !errors.Is(statErr, os.ErrNotExist) {
					t.Fatal("completed unlink left temporary")
				}
			} else if test.replaced {
				assertCode(t, err, CodeTemporaryUnsafe)
				assertCanonicalFile(t, path, "replacement")
				if _, statErr := os.Lstat(stagingPath); !errors.Is(statErr, os.ErrNotExist) {
					t.Fatal("staged replacement remained after rename")
				}
				replacementInfo, statErr := os.Lstat(path)
				if statErr != nil || !replacementInfo.Mode().IsRegular() || replacementInfo.Mode().Perm() != 0o600 {
					t.Fatal("replacement metadata unsafe after reconciliation")
				}
				replacementStat, ok := replacementInfo.Sys().(*syscall.Stat_t)
				if !ok || replacementStat.Uid != uint32(os.Geteuid()) || replacementStat.Nlink != 1 {
					t.Fatal("replacement ownership or link count unsafe after reconciliation")
				}
				if syncCalls != 0 {
					t.Fatal("different-identity unlink EINTR was unnecessarily synced")
				}
			} else {
				assertCode(t, err, CodeIOUnavailable)
				assertCanonicalFile(t, path, "temporary")
			}
			if unlinkCalls != 1 {
				t.Fatal("unlink EINTR was retried")
			}
		})
	}
}

func TestReplacePostCommitErrorsAreDurabilityUncertain(t *testing.T) {
	for _, test := range []struct {
		name      string
		configure func(*testing.T, *ScopedEntry, **LockLease, context.CancelFunc)
	}{
		{name: "cancellation after directory sync", configure: func(_ *testing.T, scoped *ScopedEntry, _ **LockLease, cancel context.CancelFunc) {
			baseSync := scoped.operations.sync
			calls := 0
			scoped.operations.sync = func(fd int) error {
				calls++
				err := baseSync(fd)
				if calls == 2 {
					cancel()
				}
				return err
			}
		}},
		{name: "final metadata failure", configure: func(_ *testing.T, scoped *ScopedEntry, lease **LockLease, _ context.CancelFunc) {
			baseSync := scoped.operations.sync
			calls := 0
			scoped.operations.sync = func(fd int) error {
				calls++
				err := baseSync(fd)
				if calls == 2 {
					closeDescriptor((*lease).state.rootFD)
					(*lease).state.rootFD = -1
				}
				return err
			}
		}},
		{name: "unsafe final metadata", configure: func(t *testing.T, scoped *ScopedEntry, _ **LockLease, _ context.CancelFunc) {
			baseSync := scoped.operations.sync
			calls := 0
			scoped.operations.sync = func(fd int) error {
				calls++
				err := baseSync(fd)
				if calls == 2 {
					components := append([]string(nil), scoped.parentComponents...)
					root := filepath.Join(string(filepath.Separator), filepath.Join(append(components, scoped.root.String())...))
					if chmodErr := os.Chmod(filepath.Join(root, scoped.target.String()), 0o644); chmodErr != nil {
						t.Fatal(chmodErr)
					}
				}
				return err
			}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			parent := safeScratch(t)
			scoped, root := newTestScope(t, parent)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var lease *LockLease
			test.configure(t, scoped, &lease, cancel)
			var err error
			lease, err = scoped.TryLock(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer lease.Close()
			mustWrite(t, filepath.Join(root, "state.json"), 0o600, []byte("old-complete-value"))
			err = lease.Replace(ctx, []byte(replacementSentinel))
			assertCode(t, err, CodeDurability)
			if err.Error() != string(CodeDurability) || strings.Contains(err.Error(), replacementSentinel) {
				t.Fatal("post-commit error leaked cause or content")
			}
			assertCanonicalFile(t, filepath.Join(root, "state.json"), replacementSentinel)
		})
	}
}

func TestCanonicalReadRejectsHardLinkedTarget(t *testing.T) {
	parent := safeScratch(t)
	scoped, root := newTestScope(t, parent)
	lease, err := scoped.TryLock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	target := filepath.Join(root, "state.json")
	alias := filepath.Join(root, "state.alias")
	mustWrite(t, target, 0o600, []byte(replacementSentinel))
	if err := os.Link(target, alias); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name string
		read func() ([]byte, bool, error)
	}{
		{name: "unlocked", read: func() ([]byte, bool, error) { return scoped.Read(context.Background(), 1024) }},
		{name: "locked", read: func() ([]byte, bool, error) { return lease.Read(context.Background(), 1024) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			content, exists, err := test.read()
			assertCode(t, err, CodeTargetUnsafe)
			if content != nil || exists || err.Error() != string(CodeTargetUnsafe) || strings.Contains(err.Error(), replacementSentinel) {
				t.Fatal("hard-linked canonical read returned content or unsafe error")
			}
		})
	}
	for _, path := range []string{target, alias} {
		assertCanonicalFile(t, path, replacementSentinel)
	}
}

func TestReplacePreservesCancellationBeforeTemporaryOpen(t *testing.T) {
	parent := safeScratch(t)
	scoped, root := newTestScope(t, parent)
	ctx, cancel := context.WithCancel(context.Background())
	scoped.operations.random = func([]byte) error {
		cancel()
		return nil
	}
	lease, err := scoped.TryLock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	mustWrite(t, filepath.Join(root, "state.json"), 0o600, []byte("old-complete-value"))
	err = lease.Replace(ctx, []byte(replacementSentinel))
	assertCode(t, err, CodeCanceled)
	if err.Error() != string(CodeCanceled) || strings.Contains(err.Error(), replacementSentinel) {
		t.Fatal("cancellation was reclassified or leaked content")
	}
	assertCanonicalTarget(t, root, "old-complete-value")
	assertNoTemporaryNames(t, root)
}

func TestReplaceCancellationAndCleanupFailure(t *testing.T) {
	t.Run("mid-write cancellation", func(t *testing.T) {
		parent := safeScratch(t)
		scoped, root := newTestScope(t, parent)
		baseWrite := scoped.operations.write
		ctx, cancel := context.WithCancel(context.Background())
		calls := 0
		scoped.operations.write = func(fd int, value []byte) (int, error) {
			calls++
			if len(value) > 3 {
				value = value[:3]
			}
			count, err := baseWrite(fd, value)
			if calls == 1 {
				cancel()
			}
			return count, err
		}
		lease, err := scoped.TryLock(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer lease.Close()
		mustWrite(t, filepath.Join(root, "state.json"), 0o600, []byte("old"))
		assertCode(t, lease.Replace(ctx, []byte(replacementSentinel)), CodeCanceled)
		assertCanonicalTarget(t, root, "old")
		assertNoTemporaryNames(t, root)
	})

	t.Run("cleanup failure is surfaced", func(t *testing.T) {
		parent := safeScratch(t)
		scoped, root := newTestScope(t, parent)
		baseUnlink := scoped.operations.unlink
		scoped.operations.write = func(int, []byte) (int, error) { return 0, unix.EIO }
		scoped.operations.unlink = func(int, string) error { return unix.EIO }
		lease, err := scoped.TryLock(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer lease.Close()
		assertCode(t, lease.Replace(context.Background(), []byte(replacementSentinel)), CodeCleanupFailed)
		scoped.operations.unlink = baseUnlink
		if err := lease.Cleanup(context.Background()); err != nil {
			t.Fatal(err)
		}
		assertNoTemporaryNames(t, root)
	})
}

func TestLeaseCloseSerializesReplace(t *testing.T) {
	parent := safeScratch(t)
	scoped, root := newTestScope(t, parent)
	baseWrite := scoped.operations.write
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	scoped.operations.write = func(fd int, value []byte) (int, error) {
		once.Do(func() { close(entered); <-release })
		return baseWrite(fd, value)
	}
	lease, err := scoped.TryLock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	copyLease := *lease
	replaceDone := make(chan error, 1)
	go func() { replaceDone <- lease.Replace(context.Background(), []byte(replacementSentinel)) }()
	<-entered
	closeStarted := make(chan struct{})
	closeDone := make(chan error, 1)
	go func() { close(closeStarted); closeDone <- copyLease.Close() }()
	<-closeStarted
	select {
	case <-closeDone:
		t.Fatal("Close returned while replace owned lease descriptors")
	default:
	}
	close(release)
	if err := <-replaceDone; err != nil {
		t.Fatal(err)
	}
	if err := <-closeDone; err != nil {
		t.Fatal(err)
	}
	assertCanonicalTarget(t, root, replacementSentinel)
	reacquired, err := scoped.TryLock(context.Background())
	if err != nil {
		t.Fatal("lock was not released after serialized close")
	}
	_ = reacquired.Close()
}

func TestReplaceRestrictiveUmaskSubprocess(t *testing.T) {
	parent := safeScratch(t)
	_, root := newTestScope(t, parent)
	command := exec.Command(os.Args[0], "-test.run=^TestReplaceUmaskSubprocessHelper$")
	command.Env = append(os.Environ(), replaceUmaskEnvironment+"=1", "W8RO_LOCALFS_REPLACE_ROOT="+root)
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatal("restrictive-umask helper failed")
	}
	if bytes.Contains(output, []byte(replacementSentinel)) {
		t.Fatal("helper leaked replacement sentinel")
	}
	assertCanonicalTarget(t, root, replacementSentinel)
	assertNoTemporaryNames(t, root)
}

func TestReplaceUmaskSubprocessHelper(t *testing.T) {
	if os.Getenv(replaceUmaskEnvironment) != "1" {
		return
	}
	// Restore before the testing runtime writes coverage files.
	previous := syscall.Umask(0o777)
	defer syscall.Umask(previous)
	scoped := newScopedForTarget(t, os.Getenv("W8RO_LOCALFS_REPLACE_ROOT"), "state.json")
	baseSync := scoped.operations.sync
	tempModeVerified := false
	scoped.operations.sync = func(fd int) error {
		if !tempModeVerified {
			metadata, metadataErr := platformFstat(fd)
			if metadataErr != nil || !isSafeTemporary(metadata) {
				return unix.EPERM
			}
			tempModeVerified = true
		}
		return baseSync(fd)
	}
	lease, err := scoped.TryLock(context.Background())
	if err != nil {
		t.Fatal("helper lock failed")
	}
	if err := lease.Replace(context.Background(), []byte(replacementSentinel)); err != nil {
		t.Fatal("helper replace failed")
	}
	if !tempModeVerified {
		t.Fatal("helper did not verify temporary mode")
	}
	if err := lease.Close(); err != nil {
		t.Fatal("helper close failed")
	}
}

func TestReplaceCrashProcessPhases(t *testing.T) {
	for _, phase := range []string{"pre-rename", "post-rename"} {
		t.Run(phase, func(t *testing.T) {
			parent := safeScratch(t)
			scoped, root := newTestScope(t, parent)
			lease, err := scoped.TryLock(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if err := lease.Replace(context.Background(), []byte("old-complete-value")); err != nil {
				t.Fatal(err)
			}
			if err := lease.Close(); err != nil {
				t.Fatal(err)
			}

			process := startReplaceCrashHelper(t, root, phase)
			process.waitPhase(t)
			if phase == "pre-rename" {
				assertCanonicalTarget(t, root, "old-complete-value")
			} else {
				assertCanonicalTarget(t, root, replacementSentinel)
			}
			process.kill(t)

			reacquired, err := scoped.TryLock(context.Background())
			if err != nil {
				t.Fatal("kernel did not release crashed process lock")
			}
			if err := reacquired.Cleanup(context.Background()); err != nil {
				t.Fatal(err)
			}
			if err := reacquired.Close(); err != nil {
				t.Fatal(err)
			}
			if phase == "pre-rename" {
				assertCanonicalTarget(t, root, "old-complete-value")
			} else {
				assertCanonicalTarget(t, root, replacementSentinel)
			}
			assertNoTemporaryNames(t, root)
		})
	}
}

func TestReplaceCrashSubprocessHelper(t *testing.T) {
	if os.Getenv(replaceCrashEnvironment) != "1" {
		return
	}
	ready := os.NewFile(3, "")
	block := os.NewFile(4, "")
	if ready == nil || block == nil {
		t.Fatal("helper pipes unavailable")
	}
	defer block.Close()
	signalAndBlock := func() {
		_, _ = ready.Write([]byte{'R'})
		_ = ready.Close()
		_, _ = io.Copy(io.Discard, block)
	}
	scoped := newScopedForTarget(t, os.Getenv("W8RO_LOCALFS_REPLACE_ROOT"), "state.json")
	phase := os.Getenv("W8RO_LOCALFS_REPLACE_PHASE")
	if phase == "pre-rename" {
		scoped.operations.rename = func(int, string, int, string) error { signalAndBlock(); return unix.EIO }
	} else if phase == "post-rename" {
		baseSync := scoped.operations.sync
		calls := 0
		scoped.operations.sync = func(fd int) error {
			calls++
			if calls == 2 {
				signalAndBlock()
			}
			return baseSync(fd)
		}
	} else {
		t.Fatal("invalid helper phase")
	}
	lease, err := scoped.TryLock(context.Background())
	if err != nil {
		t.Fatal("helper lock failed")
	}
	_ = lease.Replace(context.Background(), []byte(replacementSentinel))
}

type replaceCrashProcess struct {
	command *exec.Cmd
	ready   *os.File
	block   *os.File
	output  bytes.Buffer
	waited  bool
}

func startReplaceCrashHelper(t *testing.T, root, phase string) *replaceCrashProcess {
	t.Helper()
	readyReader, readyWriter, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	blockReader, blockWriter, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	process := &replaceCrashProcess{ready: readyReader, block: blockWriter}
	process.command = exec.Command(os.Args[0], "-test.run=^TestReplaceCrashSubprocessHelper$")
	process.command.Env = append(os.Environ(), replaceCrashEnvironment+"=1", "W8RO_LOCALFS_REPLACE_ROOT="+root, "W8RO_LOCALFS_REPLACE_PHASE="+phase)
	process.command.ExtraFiles = []*os.File{readyWriter, blockReader}
	process.command.Stdout = &process.output
	process.command.Stderr = &process.output
	if err := process.command.Start(); err != nil {
		t.Fatal(err)
	}
	readyWriter.Close()
	blockReader.Close()
	t.Cleanup(func() {
		process.ready.Close()
		process.block.Close()
		if !process.waited {
			_ = process.command.Process.Kill()
			_ = process.command.Wait()
		}
	})
	return process
}

func (process *replaceCrashProcess) waitPhase(t *testing.T) {
	t.Helper()
	value, err := io.ReadAll(process.ready)
	if err != nil || !bytes.Equal(value, []byte{'R'}) {
		t.Fatal("invalid crash-helper phase marker")
	}
}

func (process *replaceCrashProcess) kill(t *testing.T) {
	t.Helper()
	if err := process.command.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := process.command.Wait(); err == nil {
		t.Fatal("crash helper exited without kill status")
	}
	process.waited = true
	if strings.Contains(process.output.String(), replacementSentinel) {
		t.Fatal("crash helper leaked replacement sentinel")
	}
}

func TestReplaceBoundedCollisionAndCleanupUnlinkFailure(t *testing.T) {
	parent := safeScratch(t)
	scoped, root := newTestScope(t, parent)
	scoped.operations.random = func(value []byte) error { clear(value); return nil }
	lease, err := scoped.TryLock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	collision := ".state.json.tmp-00000000000000000000000000000000"
	mustWrite(t, filepath.Join(root, collision), 0o600, []byte("existing"))
	assertCode(t, lease.Replace(context.Background(), []byte(replacementSentinel)), CodeRaced)
	assertCanonicalFile(t, filepath.Join(root, collision), "existing")

	scoped.operations.unlink = func(int, string) error { return unix.EIO }
	assertCode(t, lease.Cleanup(context.Background()), CodeIOUnavailable)
	assertCanonicalFile(t, filepath.Join(root, collision), "existing")
}

func assertCanonicalTarget(t *testing.T, root, want string) {
	t.Helper()
	assertCanonicalFile(t, filepath.Join(root, "state.json"), want)
	info, err := os.Lstat(filepath.Join(root, "state.json"))
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		t.Fatal("canonical target metadata unsafe")
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != uint32(os.Geteuid()) || stat.Nlink != 1 {
		t.Fatal("canonical target ownership unsafe")
	}
}

func assertCanonicalFile(t *testing.T, path, want string) {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil || string(content) != want {
		t.Fatal("canonical content mismatch")
	}
}

func assertNoTemporaryNames(t *testing.T, root string) {
	t.Helper()
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.Contains(entry.Name(), ".tmp-") {
			t.Fatal("temporary artifact remained")
		}
	}
}

func assertNoPersistentArtifacts(t *testing.T, root string) {
	t.Helper()
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if strings.Contains(name, ".tmp-") || strings.Contains(name, "backup") || strings.Contains(name, "journal") || strings.Contains(name, "rollback") {
			t.Fatal("persistent replacement artifact found")
		}
	}
}

func mustSymlink(t *testing.T, target, path string) {
	t.Helper()
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
}
