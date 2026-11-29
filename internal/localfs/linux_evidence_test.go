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

func TestLinuxNativeFilesystemEvidence(t *testing.T) {
	parent := safeScratch(t)
	rootPath := filepath.Join(parent, ".w8ro")
	if err := os.Mkdir(rootPath, 0o700); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	targetName, _ := NewEntryName("state.json")
	lockName, _ := NewEntryName("mutation.lock")
	scoped, err := NewScopedEntry(rootPath, targetName, lockName)
	if err != nil {
		t.Fatalf("NewScopedEntry: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 1. Initial write under exclusive lock
	initialData := []byte(`{"schema_version":1,"revision":1,"accounts":[],"platform_credentials":[]}`)
	err = scoped.WithExclusive(ctx, 1024*1024, func(current []byte, exists bool, replace func([]byte) error) error {
		if exists {
			t.Fatal("expected target to not exist initially")
		}
		return replace(initialData)
	})
	if err != nil {
		t.Fatalf("WithExclusive initial write failed: %v", err)
	}

	targetPath := filepath.Join(rootPath, "state.json")
	lockPath := filepath.Join(rootPath, "mutation.lock")

	// 2. Verify target file attributes
	meta, absent, err := metadataAt(ctx, unix.AT_FDCWD, targetPath)
	if err != nil || absent {
		t.Fatalf("metadataAt target failed: absent=%v, err=%v", absent, err)
	}
	if meta.mode&0o7777 != 0o600 {
		t.Fatalf("expected target mode 0600, got: %o", meta.mode&0o7777)
	}
	if meta.linkCount != 1 {
		t.Fatalf("expected target linkCount 1, got: %d", meta.linkCount)
	}

	// 3. Target hard-link rejection test
	t.Run("hard-link target rejection", func(t *testing.T) {
		hardlinkPath := filepath.Join(rootPath, "state.json.hardlink")
		if err := os.Link(targetPath, hardlinkPath); err != nil {
			t.Fatalf("os.Link: %v", err)
		}
		defer os.Remove(hardlinkPath)

		// With linkCount == 2, read or mutation must fail with CodeTargetUnsafe
		_, _, readErr := scoped.Read(ctx, 1024*1024)
		if errorCode(readErr) != CodeTargetUnsafe {
			t.Fatalf("expected CodeTargetUnsafe for multi-link target, got: %v", readErr)
		}

		mutateErr := scoped.WithExclusive(ctx, 1024*1024, func(current []byte, exists bool, replace func([]byte) error) error {
			return nil
		})
		if errorCode(mutateErr) != CodeTargetUnsafe {
			t.Fatalf("expected CodeTargetUnsafe for multi-link target on WithExclusive, got: %v", mutateErr)
		}
	})

	// 4. Target symlink rejection test
	t.Run("symlink target rejection", func(t *testing.T) {
		symlinkRoot := filepath.Join(parent, ".w8ro-symlink")
		if err := os.Mkdir(symlinkRoot, 0o700); err != nil {
			t.Fatalf("Mkdir: %v", err)
		}
		defer os.RemoveAll(symlinkRoot)

		targetSymlink := filepath.Join(symlinkRoot, "state.json")
		if err := os.Symlink("/etc/passwd", targetSymlink); err != nil {
			t.Fatalf("os.Symlink: %v", err)
		}

		symScoped, err := NewScopedEntry(symlinkRoot, targetName, lockName)
		if err != nil {
			t.Fatalf("NewScopedEntry: %v", err)
		}

		_, _, readErr := symScoped.Read(ctx, 1024*1024)
		if errorCode(readErr) != CodeTargetUnsafe {
			t.Fatalf("expected CodeTargetUnsafe for symlink target, got: %v", readErr)
		}
	})

	// 5. Lock symlink rejection test
	t.Run("symlink lock rejection", func(t *testing.T) {
		symlinkLockRoot := filepath.Join(parent, ".w8ro-locksym")
		if err := os.Mkdir(symlinkLockRoot, 0o700); err != nil {
			t.Fatalf("Mkdir: %v", err)
		}
		defer os.RemoveAll(symlinkLockRoot)

		lockSymlink := filepath.Join(symlinkLockRoot, "mutation.lock")
		if err := os.Symlink("/dev/null", lockSymlink); err != nil {
			t.Fatalf("os.Symlink: %v", err)
		}

		symScoped, err := NewScopedEntry(symlinkLockRoot, targetName, lockName)
		if err != nil {
			t.Fatalf("NewScopedEntry: %v", err)
		}

		_, err = symScoped.TryLock(ctx)
		if errorCode(err) != CodeLockUnsafe {
			t.Fatalf("expected CodeLockUnsafe for symlink lock, got: %v", err)
		}
	})

	// 6. Open-file-description lock contention within process
	// Two independent ScopedEntry instances open distinct file descriptions (via openat)
	// on the same lock file, verifying mutual exclusion under flock(LOCK_EX).
	// Real cross-process lock contention is separately proven by existing subprocess crash/umask test suites.
	t.Run("open-file-description lock contention within process", func(t *testing.T) {
		firstLease, err := scoped.TryLock(ctx)
		if err != nil {
			t.Fatalf("first TryLock: %v", err)
		}
		defer firstLease.Close()

		// Second independent ScopedEntry opening its own file descriptors
		secondScoped, err := NewScopedEntry(rootPath, targetName, lockName)
		if err != nil {
			t.Fatalf("second NewScopedEntry: %v", err)
		}

		secondLease, err := secondScoped.TryLock(ctx)
		if errorCode(err) != CodeLockBusy {
			if secondLease != nil {
				secondLease.Close()
			}
			t.Fatalf("expected CodeLockBusy for contended lock, got: %v", err)
		}
	})

	// 7. Native kernel xattr access ACL: effective-zero acceptance while mode 0600 is preserved
	t.Run("native kernel xattr effective-zero extended access ACL accepted", func(t *testing.T) {
		targetFD, err := unix.Open(targetPath, unix.O_RDWR, 0)
		if err != nil {
			t.Fatalf("Open target: %v", err)
		}
		defer unix.Close(targetFD)

		// Extended access ACL with foreign user, mask=0 makes effective perm zero.
		// Mode 0600 has group bits 0, matching mask 0.
		effectiveZeroEntries := []posixACLEntry{
			{tag: aclTagUserObj, perm: 6, id: aclUndefinedID},
			{tag: aclTagUser, perm: 4, id: 9999}, // foreign UID with read bit
			{tag: aclTagGroupObj, perm: 0, id: aclUndefinedID},
			{tag: aclTagMask, perm: 0, id: aclUndefinedID}, // mask=0 zeroes foreign effective perm
			{tag: aclTagOther, perm: 0, id: aclUndefinedID},
		}
		payload := makePOSIXACLPayload(effectiveZeroEntries)
		if err := unix.Fsetxattr(targetFD, posixACLAccessXattr, payload, 0); err != nil {
			t.Fatalf("Fsetxattr effective-zero ACL: %v", err)
		}
		defer func() {
			_ = unix.Fremovexattr(targetFD, posixACLAccessXattr)
		}()

		// Verify mode remains 0600
		meta, absent, err := metadataAt(ctx, unix.AT_FDCWD, targetPath)
		if err != nil || absent {
			t.Fatalf("metadataAt: absent=%v, err=%v", absent, err)
		}
		if meta.mode&0o7777 != 0o600 {
			t.Fatalf("expected target mode 0600 preserved, got: %o", meta.mode&0o7777)
		}

		// Verification must accept harmless effective-zero ACL!
		_, _, readErr := scoped.Read(ctx, 1024*1024)
		if readErr != nil {
			t.Fatalf("expected harmless acceptance of effective-zero ACL, got: %v", readErr)
		}
	})

	// 8. Native kernel xattr access ACL: unsafe foreign permissions rejected
	t.Run("native kernel xattr unsafe extended access ACL rejected", func(t *testing.T) {
		targetFD, err := unix.Open(targetPath, unix.O_RDWR, 0)
		if err != nil {
			t.Fatalf("Open target: %v", err)
		}
		defer unix.Close(targetFD)

		// Unsafe named user entry with non-zero effective perm
		unsafeEntries := []posixACLEntry{
			{tag: aclTagUserObj, perm: 6, id: aclUndefinedID},
			{tag: aclTagUser, perm: 4, id: 9999}, // foreign UID
			{tag: aclTagGroupObj, perm: 0, id: aclUndefinedID},
			{tag: aclTagMask, perm: 4, id: aclUndefinedID},
			{tag: aclTagOther, perm: 0, id: aclUndefinedID},
		}
		payload := makePOSIXACLPayload(unsafeEntries)
		if err := unix.Fsetxattr(targetFD, posixACLAccessXattr, payload, 0); err != nil {
			t.Fatalf("Fsetxattr unsafe ACL: %v", err)
		}
		defer func() {
			_ = unix.Fremovexattr(targetFD, posixACLAccessXattr)
		}()

		// Verification must detect unsafe ACL and return CodeTargetUnsafe
		_, _, readErr := scoped.Read(ctx, 1024*1024)
		if errorCode(readErr) != CodeTargetUnsafe {
			t.Fatalf("expected CodeTargetUnsafe after unsafe ACL injection, got: %v", readErr)
		}
	})

	// 9. Native kernel default ACL on root directory rejected with CodeRootUnsafe
	t.Run("native kernel default ACL on root rejected with CodeRootUnsafe", func(t *testing.T) {
		// Inject real present default ACL on root directory (mode 0700 preserved)
		defaultEntries := []posixACLEntry{
			{tag: aclTagUserObj, perm: 7, id: aclUndefinedID},
			{tag: aclTagGroupObj, perm: 0, id: aclUndefinedID},
			{tag: aclTagOther, perm: 0, id: aclUndefinedID},
		}
		defaultPayload := makePOSIXACLPayload(defaultEntries)
		if err := unix.Setxattr(rootPath, posixACLDefaultXattr, defaultPayload, 0); err != nil {
			t.Fatalf("Setxattr default ACL on root: %v", err)
		}
		defer func() {
			_ = unix.Removexattr(rootPath, posixACLDefaultXattr)
		}()

		// Verification of root must reject present default ACL with CodeRootUnsafe
		_, _, readErr := scoped.Read(ctx, 1024*1024)
		if errorCode(readErr) != CodeRootUnsafe {
			t.Fatalf("expected CodeRootUnsafe for root with default ACL, got: %v", readErr)
		}
	})

	// 10. Ambiguous rename reconciliation test
	t.Run("ambiguous rename returns CodeDurability wrapping CodeRaced", func(t *testing.T) {
		lease, err := scoped.TryLock(ctx)
		if err != nil {
			t.Fatalf("TryLock: %v", err)
		}
		defer lease.Close()

		state := lease.state
		// Inconsistent: temporary absent and target absent
		targetBefore := targetBeforeRename{absent: false, identity: fileMetadata{device: 1, inode: 1, mode: unix.S_IFREG | 0o600}}
		committed, cleanupAllowed, reconcileErr := state.reconcileRename("nonexistent.tmp", fileMetadata{device: 1, inode: 2, mode: unix.S_IFREG | 0o600}, targetBefore)
		if committed || cleanupAllowed {
			t.Fatalf("expected committed=false, cleanupAllowed=false, got committed=%v, cleanup=%v", committed, cleanupAllowed)
		}
		if errorCode(reconcileErr) != CodeDurability {
			t.Fatalf("expected CodeDurability, got: %v", reconcileErr)
		}
		var typed *Error
		if !errors.As(reconcileErr, &typed) || typed.Code() != CodeDurability {
			t.Fatalf("expected *Error with CodeDurability, got: %v", reconcileErr)
		}
		if errorCode(typed.Unwrap()) != CodeRaced {
			t.Fatalf("expected unwrapped CodeRaced, got: %v", typed.Unwrap())
		}
	})

	// Avoid unused variable warning
	_ = lockPath
}
