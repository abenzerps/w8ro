package localfs

import (
	"context"
	"errors"
	"sync"

	"golang.org/x/sys/unix"
)

const (
	lockOpenFlags   = unix.O_RDWR | unix.O_CLOEXEC | unix.O_NOFOLLOW | unix.O_NONBLOCK
	lockCreateFlags = lockOpenFlags | unix.O_CREAT | unix.O_EXCL
)

// LockLease owns one cross-process advisory lock acquisition.
type LockLease struct {
	state *lockLeaseState
}

type lockLeaseState struct {
	mu       sync.Mutex
	once     sync.Once
	scoped   *ScopedEntry
	parentFD int
	rootFD   int
	lockFD   int
	active   bool
	closeErr error
}

// TryLock acquires the scoped root's persistent lock without waiting.
func (scoped *ScopedEntry) TryLock(ctx context.Context) (*LockLease, error) {
	if scoped == nil || ctx == nil {
		return nil, localError(CodeInvalidArgument, nil)
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	parentFD, rootFD, err := scoped.openMutationRoot(ctx)
	if err != nil {
		return nil, err
	}
	lockFD, err := scoped.openMutationLock(ctx, rootFD)
	if err != nil {
		closeDescriptor(rootFD)
		closeDescriptor(parentFD)
		return nil, err
	}
	if err := checkContext(ctx); err != nil {
		closeDescriptor(lockFD)
		closeDescriptor(rootFD)
		closeDescriptor(parentFD)
		return nil, err
	}
	if err := tryLockDescriptor(ctx, lockFD); err != nil {
		closeDescriptor(lockFD)
		closeDescriptor(rootFD)
		closeDescriptor(parentFD)
		return nil, err
	}
	if err := scoped.validateMutationRoot(ctx, parentFD, rootFD); err != nil {
		_ = releaseLockedDescriptor(lockFD)
		closeDescriptor(rootFD)
		closeDescriptor(parentFD)
		return nil, err
	}
	if err := scoped.validateMutationLock(ctx, rootFD, lockFD); err != nil {
		_ = releaseLockedDescriptor(lockFD)
		closeDescriptor(rootFD)
		closeDescriptor(parentFD)
		return nil, err
	}
	return &LockLease{state: &lockLeaseState{scoped: scoped, parentFD: parentFD, rootFD: rootFD, lockFD: lockFD, active: true}}, nil
}

// Close releases the lock exactly once. Repeated calls return the first result.
func (lease *LockLease) Close() error {
	if lease == nil || lease.state == nil {
		return nil
	}
	state := lease.state
	state.mu.Lock()
	defer state.mu.Unlock()
	state.once.Do(func() {
		if state.active {
			state.closeErr = releaseLockedDescriptor(state.lockFD)
			closeDescriptor(state.rootFD)
			closeDescriptor(state.parentFD)
		}
		state.parentFD = -1
		state.rootFD = -1
		state.lockFD = -1
		state.active = false
	})
	return state.closeErr
}

func (scoped *ScopedEntry) openMutationRoot(ctx context.Context) (int, int, error) {
	parentFD, err := scoped.openParent(ctx)
	if err != nil {
		return -1, -1, err
	}
	created := false
	_, absent, err := metadataAt(ctx, parentFD, scoped.root.String())
	if err != nil {
		closeDescriptor(parentFD)
		return -1, -1, err
	}
	if absent {
		if scoped.existingOnly {
			closeDescriptor(parentFD)
			return -1, -1, localError(CodeRootUnsafe, unix.ENOENT)
		}
		if err := checkContext(ctx); err != nil {
			closeDescriptor(parentFD)
			return -1, -1, err
		}
		err = mkdirAt(ctx, parentFD, scoped.root.String(), 0o700)
		switch {
		case err == nil:
			created = true
		case errors.Is(err, unix.EEXIST):
		case errorCode(err) != "":
			closeDescriptor(parentFD)
			return -1, -1, err
		default:
			closeDescriptor(parentFD)
			return -1, -1, localError(CodeIOUnavailable, err)
		}
	}
	if created {
		createdRoot, absent, err := metadataAt(ctx, parentFD, scoped.root.String())
		if err != nil {
			closeDescriptor(parentFD)
			return -1, -1, err
		}
		if absent {
			closeDescriptor(parentFD)
			return -1, -1, localError(CodeRaced, nil)
		}
		if !isOwnedDirectory(createdRoot) {
			closeDescriptor(parentFD)
			return -1, -1, localError(CodeRootUnsafe, nil)
		}
		if err := setModeAt(ctx, parentFD, scoped.root.String(), 0o700); err != nil {
			closeDescriptor(parentFD)
			return -1, -1, err
		}
		configuredRoot, absent, err := metadataAt(ctx, parentFD, scoped.root.String())
		if err != nil {
			closeDescriptor(parentFD)
			return -1, -1, err
		}
		if absent || !sameIdentity(createdRoot, configuredRoot) {
			closeDescriptor(parentFD)
			return -1, -1, localError(CodeRaced, nil)
		}
		if !isSafeRoot(configuredRoot) {
			closeDescriptor(parentFD)
			return -1, -1, localError(CodeRootUnsafe, nil)
		}
	}

	rootFD, root, safe, err := scoped.openRoot(ctx, parentFD)
	if err != nil {
		closeDescriptor(parentFD)
		return -1, -1, err
	}
	if !root.Exists {
		closeDescriptor(parentFD)
		return -1, -1, localError(CodeRaced, nil)
	}
	if !safe {
		closeDescriptor(parentFD)
		return -1, -1, localError(CodeRootUnsafe, nil)
	}
	if err := scoped.validateMutationRoot(ctx, parentFD, rootFD); err != nil {
		closeDescriptor(rootFD)
		closeDescriptor(parentFD)
		return -1, -1, err
	}
	if created {
		if err := syncDescriptor(parentFD); err != nil {
			closeDescriptor(rootFD)
			closeDescriptor(parentFD)
			return -1, -1, err
		}
	}
	return parentFD, rootFD, nil
}

func (scoped *ScopedEntry) validateMutationRoot(ctx context.Context, parentFD, rootFD int) error {
	return validateMutationEntry(ctx, parentFD, rootFD, scoped.root.String(), CodeRootUnsafe, isSafeRoot, scoped.checkRootACL)
}

func (scoped *ScopedEntry) openMutationLock(ctx context.Context, rootFD int) (int, error) {
	for attempt := 0; attempt < maximumEINTRRetries; attempt++ {
		entry, absent, err := metadataAt(ctx, rootFD, scoped.lock.String())
		if err != nil {
			return -1, err
		}
		if !absent {
			if !isSafeLock(entry) {
				return -1, localError(CodeLockUnsafe, nil)
			}
			fd, err := openAt(ctx, rootFD, scoped.lock.String(), lockOpenFlags)
			if err != nil {
				return -1, classifyVerifiedOpenError(err)
			}
			if err := scoped.validateMutationLock(ctx, rootFD, fd); err != nil {
				closeDescriptor(fd)
				return -1, err
			}
			return fd, nil
		}

		if err := checkContext(ctx); err != nil {
			return -1, err
		}
		fd, err := openAtMode(ctx, rootFD, scoped.lock.String(), lockCreateFlags, 0o600)
		if errors.Is(err, unix.EEXIST) {
			continue
		}
		if err != nil {
			if errorCode(err) != "" {
				return -1, err
			}
			return -1, localError(CodeIOUnavailable, err)
		}
		if err := setDescriptorMode(fd, 0o600); err != nil {
			closeDescriptor(fd)
			return -1, err
		}
		if err := scoped.validateMutationLock(ctx, rootFD, fd); err != nil {
			closeDescriptor(fd)
			return -1, err
		}
		if err := syncDescriptor(fd); err != nil {
			closeDescriptor(fd)
			return -1, err
		}
		if err := syncDescriptor(rootFD); err != nil {
			closeDescriptor(fd)
			return -1, err
		}
		return fd, nil
	}
	return -1, localError(CodeRaced, nil)
}

func (scoped *ScopedEntry) validateMutationLock(ctx context.Context, rootFD, lockFD int) error {
	return validateMutationEntry(ctx, rootFD, lockFD, scoped.lock.String(), CodeLockUnsafe, isSafeLock, scoped.checkLockACL)
}

func validateMutationEntry(ctx context.Context, parentFD, fd int, name string, unsafeCode Code, safe func(fileMetadata) bool, checkACL func(context.Context, int) error) error {
	entry, absent, err := metadataAt(ctx, parentFD, name)
	if err != nil {
		return err
	}
	if absent {
		return localError(CodeRaced, nil)
	}
	opened, err := metadataForFD(ctx, fd)
	if err != nil {
		return err
	}
	if !sameIdentity(entry, opened) {
		return localError(CodeRaced, nil)
	}
	if !safe(entry) || !safe(opened) {
		return localError(unsafeCode, nil)
	}
	if err := checkACL(ctx, fd); err != nil {
		return err
	}
	return nil
}

func mkdirAt(ctx context.Context, fd int, name string, mode uint32) error {
	for attempt := 0; attempt < maximumEINTRRetries; attempt++ {
		if err := checkContext(ctx); err != nil {
			return err
		}
		err := unix.Mkdirat(fd, name, mode)
		if err == nil || !errors.Is(err, unix.EINTR) {
			return err
		}
	}
	return localError(CodeIOUnavailable, nil)
}

func openAtMode(ctx context.Context, fd int, name string, flags int, mode uint32) (int, error) {
	for attempt := 0; attempt < maximumEINTRRetries; attempt++ {
		if err := checkContext(ctx); err != nil {
			return -1, err
		}
		opened, err := unix.Openat(fd, name, flags, mode)
		if err == nil {
			return opened, nil
		}
		if !errors.Is(err, unix.EINTR) {
			return -1, err
		}
	}
	return -1, localError(CodeIOUnavailable, nil)
}

func setDescriptorMode(fd int, mode uint32) error {
	for attempt := 0; attempt < maximumEINTRRetries; attempt++ {
		err := unix.Fchmod(fd, mode)
		if err == nil {
			return nil
		}
		if !errors.Is(err, unix.EINTR) {
			return localError(CodeIOUnavailable, err)
		}
	}
	return localError(CodeIOUnavailable, nil)
}

func setModeAt(ctx context.Context, fd int, name string, mode uint32) error {
	for attempt := 0; attempt < maximumEINTRRetries; attempt++ {
		if err := checkContext(ctx); err != nil {
			return err
		}
		err := platformFchmodat(fd, name, mode)
		if err == nil {
			return nil
		}
		if !errors.Is(err, unix.EINTR) {
			return localError(CodeIOUnavailable, err)
		}
	}
	return localError(CodeIOUnavailable, nil)
}

func syncDescriptor(fd int) error {
	for attempt := 0; attempt < maximumEINTRRetries; attempt++ {
		err := unix.Fsync(fd)
		if err == nil {
			return nil
		}
		if !errors.Is(err, unix.EINTR) {
			return localError(CodeIOUnavailable, err)
		}
	}
	return localError(CodeIOUnavailable, nil)
}

func tryLockDescriptor(ctx context.Context, fd int) error {
	for attempt := 0; attempt < maximumEINTRRetries; attempt++ {
		if err := checkContext(ctx); err != nil {
			return err
		}
		err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return nil
		}
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return localError(CodeLockBusy, err)
		}
		if !errors.Is(err, unix.EINTR) {
			return localError(CodeIOUnavailable, err)
		}
	}
	return localError(CodeIOUnavailable, nil)
}

func releaseLockedDescriptor(fd int) error {
	if fd < 0 {
		return nil
	}
	var unlockErr error
	for attempt := 0; attempt < maximumEINTRRetries; attempt++ {
		unlockErr = unix.Flock(fd, unix.LOCK_UN)
		if unlockErr == nil || !errors.Is(unlockErr, unix.EINTR) {
			break
		}
	}
	closeErr := unix.Close(fd)
	if unlockErr != nil {
		return localError(CodeIOUnavailable, unlockErr)
	}
	if closeErr != nil {
		return localError(CodeIOUnavailable, closeErr)
	}
	return nil
}

func isSafeLock(metadata fileMetadata) bool {
	return isSafeOwnedFile(metadata) && metadata.linkCount == 1 && metadata.size == 0
}

func isOwnedDirectory(metadata fileMetadata) bool {
	return typeOf(metadata.mode) == EntryTypeDirectory && metadata.uid == uint32(unix.Geteuid())
}
