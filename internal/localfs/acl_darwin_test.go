//go:build darwin && arm64

package localfs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/localfs/aclprobe"
)

func TestScopedEntry_IdentityResolverReused(t *testing.T) {
	parent := safeScratch(t)
	scoped, root := newTestScope(t, parent)
	mustMkdir(t, root, 0o700)

	if scoped.acl.resolver == nil {
		t.Fatal("expected caller-owned IdentityResolver on ScopedEntry, got nil")
	}
	resolverPtr := scoped.acl.resolver

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	// 1. Read
	_, _, _ = scoped.Read(ctx, 128)
	if scoped.acl.resolver != resolverPtr {
		t.Fatal("IdentityResolver mutated after Read")
	}

	// 2. Inspect
	_, _ = scoped.Inspect(ctx, 128)
	if scoped.acl.resolver != resolverPtr {
		t.Fatal("IdentityResolver mutated after Inspect")
	}

	// 3. TryLock & Close
	lease, err := scoped.TryLock(ctx)
	if err == nil && lease != nil {
		_ = lease.Close()
	}
	if scoped.acl.resolver != resolverPtr {
		t.Fatal("IdentityResolver mutated after TryLock")
	}
}

func TestScopedEntry_NilDarwinACLSeam_FailClosed(t *testing.T) {
	parent := safeScratch(t)
	scoped, root := newTestScope(t, parent)
	mustMkdir(t, root, 0o700)
	mustWrite(t, filepath.Join(root, "state.json"), 0o600, []byte("data"))

	// Set nil checkFD seam on Darwin
	scoped.acl.checkFD = nil

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	// 1. Root checks fail-closed
	if err := scoped.checkRootACL(ctx, 0); err == nil || errorCode(err) != CodeRootUnsafe || !errors.Is(err, errInvalidACLState) {
		t.Fatalf("checkRootACL: expected CodeRootUnsafe wrapping errInvalidACLState, got: %v", err)
	}
	_, _, err := scoped.Read(ctx, 128)
	if err == nil || errorCode(err) != CodeRootUnsafe || !errors.Is(err, errInvalidACLState) {
		t.Fatalf("Read: expected CodeRootUnsafe wrapping errInvalidACLState, got: %v", err)
	}

	// 2. Target check fails-closed
	if err := scoped.checkTargetACL(ctx, 0); err == nil || errorCode(err) != CodeTargetUnsafe || !errors.Is(err, errInvalidACLState) {
		t.Fatalf("checkTargetACL: expected CodeTargetUnsafe wrapping errInvalidACLState, got: %v", err)
	}

	// 3. Lock check fails-closed
	if err := scoped.checkLockACL(ctx, 0); err == nil || errorCode(err) != CodeLockUnsafe || !errors.Is(err, errInvalidACLState) {
		t.Fatalf("checkLockACL: expected CodeLockUnsafe wrapping errInvalidACLState, got: %v", err)
	}

	// 4. Temporary check fails-closed
	if err := scoped.checkTemporaryACL(ctx, 0); err == nil || errorCode(err) != CodeTemporaryUnsafe || !errors.Is(err, errInvalidACLState) {
		t.Fatalf("checkTemporaryACL: expected CodeTemporaryUnsafe wrapping errInvalidACLState, got: %v", err)
	}
}

func TestScopedEntry_RootACL_UnsafeRejections(t *testing.T) {
	cases := []struct {
		name        string
		aclErr      error
		expectedErr error
	}{
		{
			name:        "direct unsafe acl",
			aclErr:      errUnsafeACL,
			expectedErr: errUnsafeACL,
		},
		{
			name:        "inherited unsafe acl",
			aclErr:      errInheritedUnsafeACL,
			expectedErr: errInheritedUnsafeACL,
		},
		{
			name:        "unknown acl",
			aclErr:      errUnknownACL,
			expectedErr: errUnknownACL,
		},
		{
			name:        "resolver probe failure",
			aclErr:      aclprobe.ErrUnresolvedOwnerIdentity,
			expectedErr: aclprobe.ErrUnresolvedOwnerIdentity,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			parent := safeScratch(t)
			scoped, root := newTestScope(t, parent)
			mustMkdir(t, root, 0o700)
			mustWrite(t, filepath.Join(root, "state.json"), 0o600, []byte("data"))

			// Install seam on ScopedEntry
			scoped.acl.checkFD = func(ctx context.Context, fd int) error {
				return tc.aclErr
			}

			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()

			// 1. Read must fail with CodeRootUnsafe and preserve cause
			_, _, err := scoped.Read(ctx, 128)
			if err == nil || errorCode(err) != CodeRootUnsafe {
				t.Fatalf("Read: expected CodeRootUnsafe, got: %v", err)
			}
			if !errors.Is(err, tc.expectedErr) {
				t.Fatalf("Read: expected cause %v, got: %v", tc.expectedErr, err)
			}

			// 2. Inspect must report Root failure
			_, err = scoped.Inspect(ctx, 128)
			if err == nil || errorCode(err) != CodeRootUnsafe {
				t.Fatalf("Inspect: expected CodeRootUnsafe, got: %v", err)
			}
			if !errors.Is(err, tc.expectedErr) {
				t.Fatalf("Inspect: expected cause %v, got: %v", tc.expectedErr, err)
			}

			// 3. TryLock must fail with CodeRootUnsafe
			lease, err := scoped.TryLock(ctx)
			if err == nil || errorCode(err) != CodeRootUnsafe {
				t.Fatalf("TryLock: expected CodeRootUnsafe, got: %v", err)
			}
			if lease != nil {
				_ = lease.Close()
				t.Fatal("TryLock returned non-nil lease on root unsafe")
			}
			if !errors.Is(err, tc.expectedErr) {
				t.Fatalf("TryLock: expected cause %v, got: %v", tc.expectedErr, err)
			}

			// 4. WithExclusive must fail before callback
			callbackRan := false
			err = scoped.WithExclusive(ctx, 128, func(current []byte, exists bool, replace func([]byte) error) error {
				callbackRan = true
				return nil
			})
			if callbackRan {
				t.Fatal("WithExclusive invoked callback on unsafe root")
			}
			if err == nil || errorCode(err) != CodeRootUnsafe {
				t.Fatalf("WithExclusive: expected CodeRootUnsafe, got: %v", err)
			}
			if !errors.Is(err, tc.expectedErr) {
				t.Fatalf("WithExclusive: expected cause %v, got: %v", tc.expectedErr, err)
			}

			// 5. WithExclusiveRecovery must fail before callback
			recoveryCallbackRan := false
			err = scoped.WithExclusiveRecovery(ctx, 128, func(current []byte, exists bool, oversize bool, replace func([]byte) error) error {
				recoveryCallbackRan = true
				return nil
			})
			if recoveryCallbackRan {
				t.Fatal("WithExclusiveRecovery invoked callback on unsafe root")
			}
			if err == nil || errorCode(err) != CodeRootUnsafe {
				t.Fatalf("WithExclusiveRecovery: expected CodeRootUnsafe, got: %v", err)
			}
			if !errors.Is(err, tc.expectedErr) {
				t.Fatalf("WithExclusiveRecovery: expected cause %v, got: %v", tc.expectedErr, err)
			}
		})
	}
}

func TestScopedEntry_TargetACL_UnsafeRejections(t *testing.T) {
	cases := []struct {
		name        string
		aclErr      error
		expectedErr error
	}{
		{
			name:        "direct unsafe acl",
			aclErr:      errUnsafeACL,
			expectedErr: errUnsafeACL,
		},
		{
			name:        "inherited unsafe acl",
			aclErr:      errInheritedUnsafeACL,
			expectedErr: errInheritedUnsafeACL,
		},
		{
			name:        "unknown acl",
			aclErr:      errUnknownACL,
			expectedErr: errUnknownACL,
		},
		{
			name:        "resolver probe failure",
			aclErr:      aclprobe.ErrUnresolvedOwnerIdentity,
			expectedErr: aclprobe.ErrUnresolvedOwnerIdentity,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			parent := safeScratch(t)
			scoped, root := newTestScope(t, parent)
			mustMkdir(t, root, 0o700)
			targetPath := filepath.Join(root, "state.json")
			mustWrite(t, targetPath, 0o600, []byte("sensitive_target_content"))

			var rootStat, targetStat syscall.Stat_t
			_ = syscall.Stat(root, &rootStat)
			_ = syscall.Stat(targetPath, &targetStat)

			// Discriminate root vs target by inode/stat
			scoped.acl.checkFD = func(ctx context.Context, fd int) error {
				var st syscall.Stat_t
				if err := syscall.Fstat(fd, &st); err != nil {
					return err
				}
				if st.Ino == rootStat.Ino {
					return nil // root is harmless
				}
				if st.Ino == targetStat.Ino {
					return tc.aclErr // target is unsafe
				}
				return nil
			}

			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()

			// 1. Read must reject target with CodeTargetUnsafe and return no content
			content, exists, err := scoped.Read(ctx, 128)
			if err == nil || errorCode(err) != CodeTargetUnsafe {
				t.Fatalf("Read: expected CodeTargetUnsafe, got: %v", err)
			}
			if !errors.Is(err, tc.expectedErr) {
				t.Fatalf("Read: expected cause %v, got: %v", tc.expectedErr, err)
			}
			if len(content) != 0 || exists {
				t.Fatalf("Read returned content on unsafe target: len=%d exists=%v", len(content), exists)
			}

			// 2. Inspect: policy failure sets TargetStateUnsafe; probe failure returns CodeTargetUnsafe with cause
			insp, err := scoped.Inspect(ctx, 128)
			if isACLPolicyError(tc.aclErr) {
				if err != nil {
					t.Fatalf("Inspect unexpected error on policy unsafe: %v", err)
				}
				if insp.TargetState != TargetStateUnsafe {
					t.Fatalf("Inspect: expected TargetStateUnsafe, got: %v", insp.TargetState)
				}
				if insp.TargetContent != nil {
					t.Fatal("Inspect leaked target content for unsafe target")
				}
			} else {
				if err == nil || errorCode(err) != CodeTargetUnsafe {
					t.Fatalf("Inspect: expected CodeTargetUnsafe for probe failure, got: %v", err)
				}
				if !errors.Is(err, tc.expectedErr) {
					t.Fatalf("Inspect: expected cause %v, got: %v", tc.expectedErr, err)
				}
			}

			// 3. WithExclusiveRecovery must fail before callback
			callbackRan := false
			err = scoped.WithExclusiveRecovery(ctx, 128, func(current []byte, exists bool, oversize bool, replace func([]byte) error) error {
				callbackRan = true
				return nil
			})
			if callbackRan {
				t.Fatal("WithExclusiveRecovery invoked callback on unsafe target")
			}
			if err == nil || errorCode(err) != CodeTargetUnsafe {
				t.Fatalf("WithExclusiveRecovery: expected CodeTargetUnsafe, got: %v", err)
			}
			if !errors.Is(err, tc.expectedErr) {
				t.Fatalf("WithExclusiveRecovery: expected cause %v, got: %v", tc.expectedErr, err)
			}
		})
	}
}

func TestScopedEntry_LockACL_UnsafeRejections(t *testing.T) {
	cases := []struct {
		name        string
		aclErr      error
		expectedErr error
	}{
		{
			name:        "direct unsafe acl",
			aclErr:      errUnsafeACL,
			expectedErr: errUnsafeACL,
		},
		{
			name:        "inherited unsafe acl",
			aclErr:      errInheritedUnsafeACL,
			expectedErr: errInheritedUnsafeACL,
		},
		{
			name:        "unknown acl",
			aclErr:      errUnknownACL,
			expectedErr: errUnknownACL,
		},
		{
			name:        "resolver probe failure",
			aclErr:      aclprobe.ErrUnresolvedOwnerIdentity,
			expectedErr: aclprobe.ErrUnresolvedOwnerIdentity,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			parent := safeScratch(t)
			scoped, root := newTestScope(t, parent)
			mustMkdir(t, root, 0o700)
			lockPath := filepath.Join(root, scoped.lock.String())
			mustWrite(t, lockPath, 0o600, nil)

			var rootStat, lockStat syscall.Stat_t
			_ = syscall.Stat(root, &rootStat)
			_ = syscall.Stat(lockPath, &lockStat)

			scoped.acl.checkFD = func(ctx context.Context, fd int) error {
				var st syscall.Stat_t
				if err := syscall.Fstat(fd, &st); err != nil {
					return err
				}
				if st.Ino == rootStat.Ino {
					return nil // root is harmless
				}
				if st.Ino == lockStat.Ino {
					return tc.aclErr // lock is unsafe
				}
				return nil
			}

			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()

			// 1. TryLock must fail with CodeLockUnsafe
			lease, err := scoped.TryLock(ctx)
			if err == nil || errorCode(err) != CodeLockUnsafe {
				t.Fatalf("TryLock: expected CodeLockUnsafe, got: %v", err)
			}
			if lease != nil {
				_ = lease.Close()
				t.Fatal("TryLock returned non-nil lease on unsafe lock")
			}
			if !errors.Is(err, tc.expectedErr) {
				t.Fatalf("TryLock: expected cause %v, got: %v", tc.expectedErr, err)
			}

			// 2. WithExclusive must fail before callback
			callbackRan := false
			err = scoped.WithExclusive(ctx, 128, func(current []byte, exists bool, replace func([]byte) error) error {
				callbackRan = true
				return nil
			})
			if callbackRan {
				t.Fatal("WithExclusive invoked callback on unsafe lock")
			}
			if err == nil || errorCode(err) != CodeLockUnsafe {
				t.Fatalf("WithExclusive: expected CodeLockUnsafe, got: %v", err)
			}
			if !errors.Is(err, tc.expectedErr) {
				t.Fatalf("WithExclusive: expected cause %v, got: %v", tc.expectedErr, err)
			}

			// 3. WithExclusiveRecovery must fail before callback
			recoveryRan := false
			err = scoped.WithExclusiveRecovery(ctx, 128, func(current []byte, exists bool, oversize bool, replace func([]byte) error) error {
				recoveryRan = true
				return nil
			})
			if recoveryRan {
				t.Fatal("WithExclusiveRecovery invoked callback on unsafe lock")
			}
			if err == nil || errorCode(err) != CodeLockUnsafe {
				t.Fatalf("WithExclusiveRecovery: expected CodeLockUnsafe, got: %v", err)
			}
			if !errors.Is(err, tc.expectedErr) {
				t.Fatalf("WithExclusiveRecovery: expected cause %v, got: %v", tc.expectedErr, err)
			}

			// 4. Inspect: policy failure sets LockStateUnsafe; probe failure returns CodeLockUnsafe with cause
			insp, err := scoped.Inspect(ctx, 128)
			if isACLPolicyError(tc.aclErr) {
				if err != nil {
					t.Fatalf("Inspect unexpected error on policy unsafe: %v", err)
				}
				if insp.LockState != LockStateUnsafe {
					t.Fatalf("Inspect: expected LockStateUnsafe, got: %v", insp.LockState)
				}
			} else {
				if err == nil || errorCode(err) != CodeLockUnsafe {
					t.Fatalf("Inspect: expected CodeLockUnsafe for probe failure, got: %v", err)
				}
				if !errors.Is(err, tc.expectedErr) {
					t.Fatalf("Inspect: expected cause %v, got: %v", tc.expectedErr, err)
				}
			}
		})
	}
}

func TestScopedEntry_TemporaryACL_ZeroSensitiveWrite(t *testing.T) {
	cases := []struct {
		name        string
		aclErr      error
		expectedErr error
	}{
		{
			name:        "direct unsafe acl on temporary file",
			aclErr:      errUnsafeACL,
			expectedErr: errUnsafeACL,
		},
		{
			name:        "inherited unsafe acl on temporary file",
			aclErr:      errInheritedUnsafeACL,
			expectedErr: errInheritedUnsafeACL,
		},
		{
			name:        "unknown acl on temporary file",
			aclErr:      errUnknownACL,
			expectedErr: errUnknownACL,
		},
		{
			name:        "resolver probe failure on temporary file",
			aclErr:      aclprobe.ErrUnresolvedOwnerIdentity,
			expectedErr: aclprobe.ErrUnresolvedOwnerIdentity,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			parent := safeScratch(t)
			scoped, root := newTestScope(t, parent)
			mustMkdir(t, root, 0o700)

			var rootStat syscall.Stat_t
			_ = syscall.Stat(root, &rootStat)

			scoped.acl.checkFD = func(ctx context.Context, fd int) error {
				var st syscall.Stat_t
				if err := syscall.Fstat(fd, &st); err != nil {
					return err
				}
				if st.Ino == rootStat.Ino {
					return nil // root is harmless
				}
				if (st.Mode & syscall.S_IFMT) == syscall.S_IFREG {
					var lockStat syscall.Stat_t
					if err := syscall.Stat(filepath.Join(root, scoped.lock.String()), &lockStat); err == nil {
						if st.Ino == lockStat.Ino {
							return nil // lock is harmless
						}
					}
					// Temporary file: trigger tc.aclErr
					return tc.aclErr
				}
				return nil
			}

			var bytesWritten atomic.Int64
			origWrite := scoped.operations.write
			scoped.operations.write = func(fd int, b []byte) (int, error) {
				bytesWritten.Add(int64(len(b)))
				return origWrite(fd, b)
			}

			var renameCalled atomic.Bool
			origRename := scoped.operations.rename
			scoped.operations.rename = func(olddirfd int, oldpath string, newdirfd int, newpath string) error {
				renameCalled.Store(true)
				return origRename(olddirfd, oldpath, newdirfd, newpath)
			}

			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()

			sensitivePayload := []byte("SUPER_SECRET_PAYLOAD_12345")
			err := scoped.WithExclusive(ctx, 128, func(current []byte, exists bool, replace func([]byte) error) error {
				return replace(sensitivePayload)
			})

			// 1. Must return CodeTemporaryUnsafe wrapping tc.expectedErr
			if err == nil || errorCode(err) != CodeTemporaryUnsafe {
				t.Fatalf("expected CodeTemporaryUnsafe, got: %v", err)
			}
			if !errors.Is(err, tc.expectedErr) {
				t.Fatalf("expected cause %v, got: %v", tc.expectedErr, err)
			}

			// 2. CRITICAL: Zero bytes written!
			if written := bytesWritten.Load(); written != 0 {
				t.Fatalf("CRITICAL SECURITY FAILURE: %d bytes written to unsafe temporary descriptor before validation", written)
			}

			// 3. Rename never called
			if renameCalled.Load() {
				t.Fatal("rename was called despite unsafe temporary file")
			}

			// 4. Target file must not exist
			targetPath := filepath.Join(root, "state.json")
			var dummyStat syscall.Stat_t
			if err := syscall.Stat(targetPath, &dummyStat); err == nil {
				t.Fatal("target file exists after failed replace on unsafe temporary")
			}

			// 5. Temporary files must be completely cleaned up
			entries, err := os.ReadDir(root)
			if err != nil {
				t.Fatalf("failed to read root dir: %v", err)
			}
			for _, entry := range entries {
				if scoped.isTemporaryName(entry.Name()) {
					t.Fatalf("temporary file %q leaked after unsafe temporary rejection", entry.Name())
				}
			}
		})
	}
}

func TestScopedEntry_Read_PostReadFailure_WipesContent(t *testing.T) {
	parent := safeScratch(t)
	scoped, root := newTestScope(t, parent)
	mustMkdir(t, root, 0o700)
	targetPath := filepath.Join(root, "state.json")
	sensitiveContent := []byte("SENSITIVE_STATE_CONTENT_12345")
	mustWrite(t, targetPath, 0o600, sensitiveContent)

	var targetStat syscall.Stat_t
	_ = syscall.Stat(targetPath, &targetStat)

	var targetCheckCount atomic.Int32
	scoped.acl.checkFD = func(ctx context.Context, fd int) error {
		var st syscall.Stat_t
		if err := syscall.Fstat(fd, &st); err != nil {
			return err
		}
		if st.Ino == targetStat.Ino {
			count := targetCheckCount.Add(1)
			if count == 1 {
				// Initial check before read: harmless
				return nil
			}
			// Re-verification check after read: unsafe!
			return errUnsafeACL
		}
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	content, exists, err := scoped.Read(ctx, 128)
	if err == nil || errorCode(err) != CodeTargetUnsafe {
		t.Fatalf("expected CodeTargetUnsafe, got: %v", err)
	}
	if !errors.Is(err, errUnsafeACL) {
		t.Fatalf("expected cause errUnsafeACL, got: %v", err)
	}
	// Buffer must be wiped: zero length, not existing
	if len(content) != 0 || exists {
		t.Fatalf("CRITICAL: sensitive content not wiped on post-read failure: content=%q exists=%v", string(content), exists)
	}
}

func TestScopedEntry_RecoveryCallback_PreCallbackFailure_ZeroCallback(t *testing.T) {
	parent := safeScratch(t)
	scoped, root := newTestScope(t, parent)
	mustMkdir(t, root, 0o700)
	targetPath := filepath.Join(root, "state.json")
	mustWrite(t, targetPath, 0o600, []byte("existing_content"))

	var targetStat syscall.Stat_t
	_ = syscall.Stat(targetPath, &targetStat)

	var targetCheckCount atomic.Int32
	scoped.acl.checkFD = func(ctx context.Context, fd int) error {
		var st syscall.Stat_t
		if err := syscall.Fstat(fd, &st); err != nil {
			return err
		}
		if st.Ino == targetStat.Ino {
			count := targetCheckCount.Add(1)
			if count <= 2 {
				// readWithPrecondition pre-read and post-read: harmless
				return nil
			}
			// validateExclusiveACLs right before callback: unsafe!
			return errUnsafeACL
		}
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	callbackRan := false
	err := scoped.WithExclusiveRecovery(ctx, 128, func(current []byte, exists bool, oversize bool, replace func([]byte) error) error {
		callbackRan = true
		return nil
	})

	if callbackRan {
		t.Fatal("CRITICAL: recovery callback was invoked despite pre-callback ACL failure")
	}
	if err == nil || errorCode(err) != CodeTargetUnsafe {
		t.Fatalf("expected CodeTargetUnsafe, got: %v", err)
	}
	if !errors.Is(err, errUnsafeACL) {
		t.Fatalf("expected cause errUnsafeACL, got: %v", err)
	}
}

func TestScopedEntry_Inspect_FinalStabilityFailure(t *testing.T) {
	parent := safeScratch(t)
	scoped, root := newTestScope(t, parent)
	mustMkdir(t, root, 0o700)
	targetPath := filepath.Join(root, "state.json")
	mustWrite(t, targetPath, 0o600, []byte("target_data"))

	var targetStat syscall.Stat_t
	_ = syscall.Stat(targetPath, &targetStat)

	var targetCheckCount atomic.Int32
	scoped.acl.checkFD = func(ctx context.Context, fd int) error {
		var st syscall.Stat_t
		if err := syscall.Fstat(fd, &st); err != nil {
			return err
		}
		if st.Ino == targetStat.Ino {
			count := targetCheckCount.Add(1)
			if count == 1 {
				// Initial check: harmless
				return nil
			}
			// Final stability check: unsafe!
			return errUnsafeACL
		}
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	insp, err := scoped.Inspect(ctx, 128)
	if err != nil {
		t.Fatalf("Inspect returned unexpected error on final policy failure: %v", err)
	}
	if insp.Stability != InspectionRaced {
		t.Fatalf("expected InspectionRaced, got: %v", insp.Stability)
	}
	if insp.TargetState != TargetStateUnsafe {
		t.Fatalf("expected TargetStateUnsafe, got: %v", insp.TargetState)
	}
	if insp.TargetContent != nil {
		t.Fatal("expected nil TargetContent on raced inspection")
	}
}

func TestScopedEntry_Inspect_Temporaries_PolicyUnsafe_And_ProbeFailure(t *testing.T) {
	parent := safeScratch(t)
	scoped, root := newTestScope(t, parent)
	mustMkdir(t, root, 0o700)
	tmpName := "." + scoped.target.String() + ".tmp-00000000000000000000000000000001"
	tmpPath := filepath.Join(root, tmpName)
	mustWrite(t, tmpPath, 0o600, []byte("temp_data"))

	var rootStat, tmpStat syscall.Stat_t
	_ = syscall.Stat(root, &rootStat)
	_ = syscall.Stat(tmpPath, &tmpStat)

	// Part A: Policy-unsafe temporary must appear in UnsafeTemporaries
	scoped.acl.checkFD = func(ctx context.Context, fd int) error {
		var st syscall.Stat_t
		if err := syscall.Fstat(fd, &st); err != nil {
			return err
		}
		if st.Ino == tmpStat.Ino {
			return errUnsafeACL
		}
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	insp, err := scoped.Inspect(ctx, 128)
	if err != nil {
		t.Fatalf("Inspect failed: %v", err)
	}
	if len(insp.Temporaries) != 0 {
		t.Fatalf("expected 0 safe Temporaries, got: %d", len(insp.Temporaries))
	}
	if len(insp.UnsafeTemporaries) != 1 {
		t.Fatalf("expected 1 UnsafeTemporaries, got: %d", len(insp.UnsafeTemporaries))
	}
	if insp.UnsafeTemporaries[0].Name.String() != tmpName {
		t.Fatalf("expected temporary name %q, got: %q", tmpName, insp.UnsafeTemporaries[0].Name.String())
	}

	// Part B: Probe failure on temporary must return CodeTemporaryUnsafe wrapping cause
	scoped.acl.checkFD = func(ctx context.Context, fd int) error {
		var st syscall.Stat_t
		if err := syscall.Fstat(fd, &st); err != nil {
			return err
		}
		if st.Ino == tmpStat.Ino {
			return aclprobe.ErrUnresolvedOwnerIdentity
		}
		return nil
	}

	_, err = scoped.Inspect(ctx, 128)
	if err == nil || errorCode(err) != CodeTemporaryUnsafe {
		t.Fatalf("expected CodeTemporaryUnsafe on temporary probe failure, got: %v", err)
	}
	if !errors.Is(err, aclprobe.ErrUnresolvedOwnerIdentity) {
		t.Fatalf("expected cause ErrUnresolvedOwnerIdentity, got: %v", err)
	}
}

func TestScopedEntry_Replace_PreRenameFailure_ZeroRename(t *testing.T) {
	parent := safeScratch(t)
	scoped, root := newTestScope(t, parent)
	mustMkdir(t, root, 0o700)

	var rootStat syscall.Stat_t
	_ = syscall.Stat(root, &rootStat)

	var tempCheckCount atomic.Int32
	scoped.acl.checkFD = func(ctx context.Context, fd int) error {
		var st syscall.Stat_t
		if err := syscall.Fstat(fd, &st); err != nil {
			return err
		}
		if st.Ino == rootStat.Ino {
			return nil
		}
		if (st.Mode & syscall.S_IFMT) == syscall.S_IFREG {
			var lockStat syscall.Stat_t
			if err := syscall.Stat(filepath.Join(root, scoped.lock.String()), &lockStat); err == nil {
				if st.Ino == lockStat.Ino {
					return nil // lock is harmless
				}
			}
			// Temporary file: call 1 (creation) is harmless; call 2 (pre-rename) is unsafe!
			count := tempCheckCount.Add(1)
			if count == 1 {
				return nil
			}
			return errUnsafeACL
		}
		return nil
	}

	var renameCalled atomic.Bool
	origRename := scoped.operations.rename
	scoped.operations.rename = func(olddirfd int, oldpath string, newdirfd int, newpath string) error {
		renameCalled.Store(true)
		return origRename(olddirfd, oldpath, newdirfd, newpath)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	payload := []byte("new_sensitive_content")
	err := scoped.WithExclusive(ctx, 128, func(current []byte, exists bool, replace func([]byte) error) error {
		return replace(payload)
	})

	if err == nil || errorCode(err) != CodeTemporaryUnsafe {
		t.Fatalf("expected CodeTemporaryUnsafe, got: %v", err)
	}
	if !errors.Is(err, errUnsafeACL) {
		t.Fatalf("expected cause errUnsafeACL, got: %v", err)
	}
	if renameCalled.Load() {
		t.Fatal("CRITICAL: rename was called despite pre-rename ACL failure")
	}

	// Target file must not exist
	targetPath := filepath.Join(root, "state.json")
	if _, statErr := os.Lstat(targetPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatal("target file exists after failed replace")
	}
}

func TestScopedEntry_Replace_PostCommitTargetFailure_PreservesChain(t *testing.T) {
	parent := safeScratch(t)
	scoped, root := newTestScope(t, parent)
	mustMkdir(t, root, 0o700)

	var rootStat syscall.Stat_t
	_ = syscall.Stat(root, &rootStat)

	var postCommit atomic.Bool
	origRename := scoped.operations.rename
	scoped.operations.rename = func(olddirfd int, oldpath string, newdirfd int, newpath string) error {
		err := origRename(olddirfd, oldpath, newdirfd, newpath)
		if err == nil {
			postCommit.Store(true)
		}
		return err
	}

	scoped.acl.checkFD = func(ctx context.Context, fd int) error {
		var st syscall.Stat_t
		if err := syscall.Fstat(fd, &st); err != nil {
			return err
		}
		if st.Ino == rootStat.Ino {
			return nil
		}
		// If rename has completed, any target check fails with errUnsafeACL
		if postCommit.Load() {
			return errUnsafeACL
		}
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	payload := []byte("committed_content")
	err := scoped.WithExclusive(ctx, 128, func(current []byte, exists bool, replace func([]byte) error) error {
		return replace(payload)
	})

	// Must fail with CodeDurability -> CodeTargetUnsafe -> errUnsafeACL chain
	if err == nil || errorCode(err) != CodeDurability {
		t.Fatalf("expected CodeDurability, got: %v", err)
	}
	if !errors.Is(err, errUnsafeACL) {
		t.Fatalf("expected cause errUnsafeACL in chain, got: %v", err)
	}
	unwrapped := errors.Unwrap(err)
	if unwrapped == nil || errorCode(unwrapped) != CodeTargetUnsafe {
		t.Fatalf("expected inner error to have CodeTargetUnsafe, got: %v", unwrapped)
	}
}

func TestScopedEntry_Cleanup_RevalidationFailure_ZeroUnlink(t *testing.T) {
	parent := safeScratch(t)
	scoped, root := newTestScope(t, parent)
	mustMkdir(t, root, 0o700)
	tmpName := "." + scoped.target.String() + ".tmp-00000000000000000000000000000002"
	tmpPath := filepath.Join(root, tmpName)
	mustWrite(t, tmpPath, 0o600, []byte("abandoned_temp"))

	var tmpStat syscall.Stat_t
	_ = syscall.Stat(tmpPath, &tmpStat)

	var unlinkCount atomic.Int32
	origUnlink := scoped.operations.unlink
	scoped.operations.unlink = func(dirfd int, name string) error {
		unlinkCount.Add(1)
		return origUnlink(dirfd, name)
	}

	var candidateCheckCount atomic.Int32
	scoped.acl.checkFD = func(ctx context.Context, fd int) error {
		var st syscall.Stat_t
		if err := syscall.Fstat(fd, &st); err != nil {
			return err
		}
		if st.Ino == tmpStat.Ino {
			count := candidateCheckCount.Add(1)
			if count == 1 {
				// validateTemporaryCandidate check: harmless
				return nil
			}
			// removeTemporary re-validation check: unsafe!
			return errUnsafeACL
		}
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	lease, err := scoped.TryLock(ctx)
	if err != nil {
		t.Fatalf("TryLock failed: %v", err)
	}
	defer lease.Close()

	cleanupErr := lease.Cleanup(ctx)
	if cleanupErr == nil || errorCode(cleanupErr) != CodeTemporaryUnsafe {
		t.Fatalf("expected CodeTemporaryUnsafe, got: %v", cleanupErr)
	}
	if !errors.Is(cleanupErr, errUnsafeACL) {
		t.Fatalf("expected cause errUnsafeACL, got: %v", cleanupErr)
	}

	// CRITICAL: unlink must NOT be called on unsafe revalidation!
	if unlinks := unlinkCount.Load(); unlinks != 0 {
		t.Fatalf("CRITICAL: unlink called %d times despite unsafe cleanup revalidation", unlinks)
	}

	// File must still exist on disk
	if _, statErr := os.Lstat(tmpPath); statErr != nil {
		t.Fatalf("expected temporary file to remain on disk: %v", statErr)
	}
}

func TestScopedEntry_HarmlessNoACL_Success(t *testing.T) {
	parent := safeScratch(t)
	scoped, root := newTestScope(t, parent)
	mustMkdir(t, root, 0o700)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	payload := []byte("plain_harmless_content")
	err := scoped.WithExclusive(ctx, 128, func(current []byte, exists bool, replace func([]byte) error) error {
		return replace(payload)
	})
	if err != nil {
		t.Fatalf("WithExclusive failed on harmless filesystem: %v", err)
	}

	content, exists, err := scoped.Read(ctx, 128)
	if err != nil || !exists || string(content) != string(payload) {
		t.Fatalf("Read failed: exists=%v err=%v content=%q", exists, err, string(content))
	}

	insp, err := scoped.Inspect(ctx, 128)
	if err != nil {
		t.Fatalf("Inspect failed: %v", err)
	}
	if insp.TargetState != TargetStateRead {
		t.Fatalf("Inspect: expected TargetStateRead, got: %v", insp.TargetState)
	}
	if string(insp.TargetContent) != string(payload) {
		t.Fatalf("Inspect content mismatch: got %q, want %q", string(insp.TargetContent), string(payload))
	}
}

func TestScopedEntry_WithExclusive_AbsentToPresent_UnsafeTarget_ZeroCallback(t *testing.T) {
	parent := safeScratch(t)
	scoped, root := newTestScope(t, parent)
	mustMkdir(t, root, 0o700)
	targetPath := filepath.Join(root, "state.json")

	// Target starts absent. Hook creates it with unsafe ACL between read and callback.
	scoped.onAfterExclusiveRead = func() {
		mustWrite(t, targetPath, 0o600, []byte("injected_unsafe_target"))
	}

	scoped.acl.checkFD = func(ctx context.Context, fd int) error {
		var st syscall.Stat_t
		if err := syscall.Fstat(fd, &st); err != nil {
			return err
		}
		var targetStat syscall.Stat_t
		if err := syscall.Stat(targetPath, &targetStat); err == nil && st.Ino == targetStat.Ino {
			return errUnsafeACL
		}
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	callbackRan := false
	replaceRan := false
	err := scoped.WithExclusive(ctx, 128, func(current []byte, exists bool, replace func([]byte) error) error {
		callbackRan = true
		if replace != nil {
			if replaceErr := replace([]byte("replacement")); replaceErr == nil {
				replaceRan = true
			}
		}
		return nil
	})

	// Must fail with CodeTargetUnsafe wrapping errUnsafeACL; callback and replace must be 0!
	if callbackRan {
		t.Fatal("CRITICAL: WithExclusive invoked callback when unsafe target appeared after initial read")
	}
	if replaceRan {
		t.Fatal("CRITICAL: replace ran when unsafe target appeared")
	}
	if err == nil || errorCode(err) != CodeTargetUnsafe {
		t.Fatalf("expected CodeTargetUnsafe, got: %v", err)
	}
	if !errors.Is(err, errUnsafeACL) {
		t.Fatalf("expected cause errUnsafeACL, got: %v", err)
	}
}

func TestScopedEntry_WithExclusive_AbsentToPresent_HarmlessTarget_CodeRaced(t *testing.T) {
	parent := safeScratch(t)
	scoped, root := newTestScope(t, parent)
	mustMkdir(t, root, 0o700)
	targetPath := filepath.Join(root, "state.json")

	// Target starts absent. Hook creates it with harmless ACL between read and callback.
	scoped.onAfterExclusiveRead = func() {
		mustWrite(t, targetPath, 0o600, []byte("injected_harmless_target"))
	}

	// All ACLs harmless
	scoped.acl.checkFD = func(ctx context.Context, fd int) error {
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	callbackRan := false
	err := scoped.WithExclusive(ctx, 128, func(current []byte, exists bool, replace func([]byte) error) error {
		callbackRan = true
		return nil
	})

	// Must fail with CodeRaced; callback must be 0!
	if callbackRan {
		t.Fatal("CRITICAL: WithExclusive invoked callback when target appeared after initial read")
	}
	if err == nil || errorCode(err) != CodeRaced {
		t.Fatalf("expected CodeRaced, got: %v", err)
	}
}

func TestScopedEntry_WithExclusiveRecovery_AbsentToPresent_UnsafeTarget_ZeroCallback(t *testing.T) {
	parent := safeScratch(t)
	scoped, root := newTestScope(t, parent)
	mustMkdir(t, root, 0o700)
	targetPath := filepath.Join(root, "state.json")

	// Target starts absent. Hook creates it with unsafe ACL between read and callback.
	scoped.onAfterRecoveryRead = func() {
		mustWrite(t, targetPath, 0o600, []byte("injected_unsafe_target"))
	}

	scoped.acl.checkFD = func(ctx context.Context, fd int) error {
		var st syscall.Stat_t
		if err := syscall.Fstat(fd, &st); err != nil {
			return err
		}
		var targetStat syscall.Stat_t
		if err := syscall.Stat(targetPath, &targetStat); err == nil && st.Ino == targetStat.Ino {
			return errUnsafeACL
		}
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	callbackRan := false
	replaceRan := false
	err := scoped.WithExclusiveRecovery(ctx, 128, func(current []byte, exists bool, oversize bool, replace func([]byte) error) error {
		callbackRan = true
		if replace != nil {
			if replaceErr := replace([]byte("replacement")); replaceErr == nil {
				replaceRan = true
			}
		}
		return nil
	})

	// Must fail with CodeTargetUnsafe wrapping errUnsafeACL; callback and replace must be 0!
	if callbackRan {
		t.Fatal("CRITICAL: WithExclusiveRecovery invoked callback when unsafe target appeared after initial read")
	}
	if replaceRan {
		t.Fatal("CRITICAL: replace ran when unsafe target appeared")
	}
	if err == nil || errorCode(err) != CodeTargetUnsafe {
		t.Fatalf("expected CodeTargetUnsafe, got: %v", err)
	}
	if !errors.Is(err, errUnsafeACL) {
		t.Fatalf("expected cause errUnsafeACL, got: %v", err)
	}
}

func TestScopedEntry_WithExclusiveRecovery_AbsentToPresent_HarmlessTarget_CodeRaced(t *testing.T) {
	parent := safeScratch(t)
	scoped, root := newTestScope(t, parent)
	mustMkdir(t, root, 0o700)
	targetPath := filepath.Join(root, "state.json")

	// Target starts absent. Hook creates it with harmless ACL between read and callback.
	scoped.onAfterRecoveryRead = func() {
		mustWrite(t, targetPath, 0o600, []byte("injected_harmless_target"))
	}

	// All ACLs harmless
	scoped.acl.checkFD = func(ctx context.Context, fd int) error {
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	callbackRan := false
	err := scoped.WithExclusiveRecovery(ctx, 128, func(current []byte, exists bool, oversize bool, replace func([]byte) error) error {
		callbackRan = true
		return nil
	})

	// Must fail with CodeRaced; callback must be 0!
	if callbackRan {
		t.Fatal("CRITICAL: WithExclusiveRecovery invoked callback when target appeared after initial read")
	}
	if err == nil || errorCode(err) != CodeRaced {
		t.Fatalf("expected CodeRaced, got: %v", err)
	}
}
