package localfs

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"math"
	"os"
	"sort"

	"golang.org/x/sys/unix"
)

const (
	temporaryRandomBytes    = 16
	maximumCreateAttempts   = 32
	directoryReadBatchSize  = 32
	maximumDirectoryEntries = 256
	temporaryOpenFlags      = unix.O_WRONLY | unix.O_CREAT | unix.O_EXCL | unix.O_CLOEXEC | unix.O_NOFOLLOW | unix.O_NONBLOCK
)

type targetBeforeRename struct {
	absent   bool
	identity fileMetadata
}

type mutationOperations struct {
	random     func([]byte) error
	write      func(int, []byte) (int, error)
	sync       func(int) error
	rename     func(int, string, int, string) error
	unlink     func(int, string) error
	closeLease func(*LockLease) error
}

func newMutationOperations() mutationOperations {
	return newMutationOperationsWithSync(unix.Fsync)
}

func newMutationOperationsWithSync(sync func(int) error) mutationOperations {
	return mutationOperations{
		random:     func(value []byte) error { _, err := rand.Read(value); return err },
		write:      unix.Write,
		sync:       sync,
		rename:     unix.Renameat,
		unlink:     func(fd int, name string) error { return unix.Unlinkat(fd, name, 0) },
		closeLease: (*LockLease).Close,
	}
}

// Read returns a caller-owned bounded snapshot from the lease's stable root.
func (lease *LockLease) Read(ctx context.Context, limit int64) ([]byte, bool, error) {
	if ctx == nil || limit <= 0 || limit == math.MaxInt64 {
		return nil, false, localError(CodeInvalidArgument, nil)
	}
	state, err := lease.lockActive(ctx)
	if err != nil {
		return nil, false, err
	}
	defer state.mu.Unlock()
	if err := state.validate(ctx); err != nil {
		return nil, false, err
	}
	return state.scoped.readFromRoot(ctx, state.rootFD, limit)
}

// Replace atomically installs non-empty content as the canonical target.
func (lease *LockLease) Replace(ctx context.Context, content []byte) error {
	if ctx == nil || len(content) == 0 {
		return localError(CodeInvalidArgument, nil)
	}
	state, err := lease.lockActive(ctx)
	if err != nil {
		return err
	}
	defer state.mu.Unlock()
	if err := state.validate(ctx); err != nil {
		return err
	}
	return state.replaceFor(ctx, state.scoped, content)
}

func (lease *LockLease) replaceTarget(ctx context.Context, target *ScopedEntry, content []byte) error {
	if ctx == nil || target == nil || len(content) == 0 {
		return localError(CodeInvalidArgument, nil)
	}
	state, err := lease.lockActive(ctx)
	if err != nil {
		return err
	}
	defer state.mu.Unlock()
	if err := state.validate(ctx); err != nil {
		return err
	}
	return state.replaceFor(ctx, target, content)
}

// Cleanup removes only verified canonical temporary files under the active lock.
func (lease *LockLease) Cleanup(ctx context.Context) error {
	if ctx == nil {
		return localError(CodeInvalidArgument, nil)
	}
	state, err := lease.lockActive(ctx)
	if err != nil {
		return err
	}
	defer state.mu.Unlock()
	if err := state.validate(ctx); err != nil {
		return err
	}
	return state.cleanupTemporariesFor(ctx, state.scoped)
}

func (lease *LockLease) preparePairedTargets(ctx context.Context, primary, secondary *ScopedEntry) error {
	if ctx == nil || primary == nil || secondary == nil {
		return localError(CodeInvalidArgument, nil)
	}
	state, err := lease.lockActive(ctx)
	if err != nil {
		return err
	}
	defer state.mu.Unlock()
	if err := state.validate(ctx); err != nil {
		return err
	}
	candidates, err := state.collectTemporaryCandidates(ctx, primary, secondary)
	if err != nil {
		return err
	}
	if err := state.validateTargetSafetyFor(ctx, secondary); err != nil {
		return err
	}
	for _, item := range candidates {
		if err := state.removeTemporaryFor(ctx, item.target, item.name, item.identity); err != nil {
			return err
		}
	}
	return nil
}

func (lease *LockLease) lockActive(ctx context.Context) (*lockLeaseState, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if lease == nil || lease.state == nil {
		return nil, localError(CodeLeaseClosed, nil)
	}
	state := lease.state
	state.mu.Lock()
	if !state.active {
		state.mu.Unlock()
		return nil, localError(CodeLeaseClosed, nil)
	}
	return state, nil
}

func (state *lockLeaseState) validate(ctx context.Context) error {
	if !state.active || state.scoped == nil || state.parentFD < 0 || state.rootFD < 0 || state.lockFD < 0 {
		return localError(CodeLeaseClosed, nil)
	}
	if err := state.scoped.validateMutationRoot(ctx, state.parentFD, state.rootFD); err != nil {
		return err
	}
	return state.scoped.validateMutationLock(ctx, state.rootFD, state.lockFD)
}

func (state *lockLeaseState) replaceFor(ctx context.Context, target *ScopedEntry, content []byte) (result error) {
	name, tempFD, identity, err := state.createTemporaryFor(ctx, target)
	if err != nil {
		return err
	}
	cleanupAllowed := true
	defer func() {
		closeDescriptor(tempFD)
		if cleanupAllowed {
			cleanupErr := state.removeCreatedTemporaryFor(context.Background(), target, name, identity)
			if cleanupErr != nil {
				result = localError(CodeCleanupFailed, errors.Join(result, cleanupErr))
			}
		}
	}()

	if err := writeFull(ctx, target.operations.write, tempFD, content); err != nil {
		return err
	}
	if err := syncWith(ctx, target.operations.sync, tempFD); err != nil {
		return err
	}
	opened, err := metadataForFD(ctx, tempFD)
	if err != nil {
		return err
	}
	entry, absent, err := metadataAt(ctx, state.rootFD, name)
	if err != nil {
		return err
	}
	if absent || !sameIdentity(identity, opened) || !sameIdentity(identity, entry) {
		return localError(CodeRaced, nil)
	}
	if !isSafeTemporary(opened) || !isSafeTemporary(entry) {
		return localError(CodeTemporaryUnsafe, nil)
	}
	targetBefore, err := state.validateTargetForReplaceFor(ctx, target)
	if err != nil {
		return err
	}
	if err := target.checkTemporaryACL(ctx, tempFD); err != nil {
		return err
	}
	if err := target.checkRootACL(ctx, state.rootFD); err != nil {
		return err
	}
	if err := target.checkLockACL(ctx, state.lockFD); err != nil {
		return err
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	renameErr := target.operations.rename(state.rootFD, name, state.rootFD, target.target.String())
	committed := renameErr == nil
	if errors.Is(renameErr, unix.EINTR) {
		if target == state.scoped {
			committed, cleanupAllowed, err = state.reconcileRename(name, identity, targetBefore)
		} else {
			committed, cleanupAllowed, err = state.reconcileRenameFor(target, name, identity, targetBefore)
		}
		if err != nil {
			return err
		}
	} else if renameErr != nil {
		return localError(CodeIOUnavailable, renameErr)
	}
	if !committed {
		return localError(CodeIOUnavailable, renameErr)
	}
	cleanupAllowed = false
	return state.finishCommittedReplaceFor(ctx, target, identity)
}

func (state *lockLeaseState) finishCommittedReplaceFor(ctx context.Context, target *ScopedEntry, identity fileMetadata) error {
	if err := syncWith(ctx, target.operations.sync, state.rootFD); err != nil {
		return localError(CodeDurability, err)
	}
	final, absent, err := metadataAt(ctx, state.rootFD, target.target.String())
	if err != nil {
		return localError(CodeDurability, err)
	}
	if absent || !sameIdentity(identity, final) {
		return localError(CodeDurability, localError(CodeRaced, nil))
	}
	if !isSafeTemporary(final) {
		return localError(CodeDurability, localError(CodeTargetUnsafe, nil))
	}
	targetFD, err := openAt(ctx, state.rootFD, target.target.String(), openFileFlags)
	if err != nil {
		return localError(CodeDurability, classifyVerifiedOpenError(err))
	}
	defer closeDescriptor(targetFD)
	opened, err := metadataForFD(ctx, targetFD)
	if err != nil {
		return localError(CodeDurability, err)
	}
	if !sameIdentity(identity, opened) || !isSafeTemporary(opened) {
		return localError(CodeDurability, localError(CodeTargetUnsafe, nil))
	}
	if err := target.checkTargetACL(ctx, targetFD); err != nil {
		return localError(CodeDurability, err)
	}
	return nil
}

func (state *lockLeaseState) reconcileRename(name string, identity fileMetadata, targetBefore targetBeforeRename) (committed, cleanupAllowed bool, err error) {
	return state.reconcileRenameFor(state.scoped, name, identity, targetBefore)
}

func (state *lockLeaseState) reconcileRenameFor(targetScoped *ScopedEntry, name string, identity fileMetadata, targetBefore targetBeforeRename) (committed, cleanupAllowed bool, err error) {
	temporary, temporaryAbsent, temporaryErr := metadataAt(context.Background(), state.rootFD, name)
	target, targetAbsent, targetErr := metadataAt(context.Background(), state.rootFD, targetScoped.target.String())
	if temporaryErr != nil || targetErr != nil {
		return false, false, localError(CodeDurability, firstError(temporaryErr, targetErr))
	}
	if temporaryAbsent && !targetAbsent && sameIdentity(identity, target) {
		return true, false, nil
	}
	targetUnchanged := targetBefore.absent && targetAbsent ||
		!targetBefore.absent && !targetAbsent && sameIdentity(targetBefore.identity, target)
	if !temporaryAbsent && sameIdentity(identity, temporary) && targetUnchanged {
		return false, true, nil
	}
	return false, false, localError(CodeDurability, localError(CodeRaced, nil))
}

func (state *lockLeaseState) createTemporaryFor(ctx context.Context, target *ScopedEntry) (string, int, fileMetadata, error) {
	random := make([]byte, temporaryRandomBytes)
	defer clear(random)
	for range maximumCreateAttempts {
		if err := checkContext(ctx); err != nil {
			return "", -1, fileMetadata{}, err
		}
		if err := target.operations.random(random); err != nil {
			if errorCode(err) != "" {
				return "", -1, fileMetadata{}, err
			}
			return "", -1, fileMetadata{}, localError(CodeIOUnavailable, err)
		}
		name := "." + target.target.String() + ".tmp-" + hex.EncodeToString(random)
		fd, err := openAtMode(ctx, state.rootFD, name, temporaryOpenFlags, 0o600)
		if errors.Is(err, unix.EEXIST) {
			continue
		}
		if err != nil {
			if errorCode(err) != "" {
				return "", -1, fileMetadata{}, err
			}
			return "", -1, fileMetadata{}, localError(CodeIOUnavailable, err)
		}
		initial, err := metadataForFD(context.Background(), fd)
		if err != nil {
			closeDescriptor(fd)
			return name, -1, fileMetadata{}, err
		}
		fail := func(cause error) (string, int, fileMetadata, error) {
			closeDescriptor(fd)
			cleanupErr := state.removeCreatedTemporaryFor(context.Background(), target, name, initial)
			if cleanupErr != nil {
				return name, -1, fileMetadata{}, localError(CodeCleanupFailed, errors.Join(cause, cleanupErr))
			}
			return name, -1, fileMetadata{}, cause
		}
		if !isOwnedSingleRegular(initial) {
			return fail(localError(CodeTemporaryUnsafe, nil))
		}
		if err := setDescriptorMode(fd, 0o600); err != nil {
			return fail(err)
		}
		opened, err := metadataForFD(ctx, fd)
		if err != nil {
			return fail(err)
		}
		entry, absent, err := metadataAt(ctx, state.rootFD, name)
		if err != nil {
			return fail(err)
		}
		if absent || !sameIdentity(opened, entry) {
			return fail(localError(CodeRaced, nil))
		}
		if !isSafeTemporary(opened) || !isSafeTemporary(entry) {
			return fail(localError(CodeTemporaryUnsafe, nil))
		}
		if err := target.checkTemporaryACL(ctx, fd); err != nil {
			return fail(err)
		}
		return name, fd, opened, nil
	}
	return "", -1, fileMetadata{}, localError(CodeRaced, nil)
}

func (state *lockLeaseState) validateTargetForReplace(ctx context.Context) (targetBeforeRename, error) {
	return state.validateTargetForReplaceFor(ctx, state.scoped)
}

func (state *lockLeaseState) validateTargetForReplaceFor(ctx context.Context, target *ScopedEntry) (targetBeforeRename, error) {
	entry, absent, err := metadataAt(ctx, state.rootFD, target.target.String())
	if err != nil {
		return targetBeforeRename{}, err
	}
	if absent {
		return targetBeforeRename{absent: true}, nil
	}
	if !isSafeTemporary(entry) {
		return targetBeforeRename{}, localError(CodeTargetUnsafe, nil)
	}
	fd, err := openAt(ctx, state.rootFD, target.target.String(), openFileFlags)
	if err != nil {
		return targetBeforeRename{}, classifyVerifiedOpenError(err)
	}
	defer closeDescriptor(fd)
	opened, err := metadataForFD(ctx, fd)
	if err != nil {
		return targetBeforeRename{}, err
	}
	if !sameIdentity(entry, opened) {
		return targetBeforeRename{}, localError(CodeRaced, nil)
	}
	if !isSafeTemporary(opened) {
		return targetBeforeRename{}, localError(CodeTargetUnsafe, nil)
	}
	if err := target.checkTargetACL(ctx, fd); err != nil {
		return targetBeforeRename{}, err
	}
	verified, absent, err := metadataAt(ctx, state.rootFD, target.target.String())
	if err != nil {
		return targetBeforeRename{}, err
	}
	if absent || !sameIdentity(entry, verified) {
		return targetBeforeRename{}, localError(CodeRaced, nil)
	}
	return targetBeforeRename{identity: verified}, nil
}

func (state *lockLeaseState) validateTargetSafetyFor(ctx context.Context, target *ScopedEntry) error {
	if err := target.checkRootACL(ctx, state.rootFD); err != nil {
		return err
	}
	if err := target.checkLockACL(ctx, state.lockFD); err != nil {
		return err
	}
	entry, absent, err := metadataAt(ctx, state.rootFD, target.target.String())
	if err != nil {
		return err
	}
	if absent {
		return nil
	}
	if !isSafeCanonicalFile(entry) || entry.size < 0 {
		return localError(CodeTargetUnsafe, nil)
	}
	targetFD, err := openAt(ctx, state.rootFD, target.target.String(), openFileFlags)
	if err != nil {
		return classifyVerifiedOpenError(err)
	}
	defer closeDescriptor(targetFD)
	opened, err := metadataForFD(ctx, targetFD)
	if err != nil {
		return err
	}
	if !sameIdentity(entry, opened) {
		return localError(CodeRaced, nil)
	}
	if !isSafeCanonicalFile(opened) || opened.size < 0 {
		return localError(CodeTargetUnsafe, nil)
	}
	if err := target.checkTargetACL(ctx, targetFD); err != nil {
		return err
	}
	verified, absent, err := metadataAt(ctx, state.rootFD, target.target.String())
	if err != nil {
		return err
	}
	if absent || !sameIdentity(entry, verified) {
		return localError(CodeRaced, nil)
	}
	return nil
}

type temporaryCandidate struct {
	target   *ScopedEntry
	name     string
	identity fileMetadata
}

func (state *lockLeaseState) collectTemporaryCandidates(ctx context.Context, targets ...*ScopedEntry) ([]temporaryCandidate, error) {
	names, err := directoryNames(ctx, state.rootFD)
	if err != nil {
		return nil, err
	}
	candidates := make([]temporaryCandidate, 0)
	for _, name := range names {
		var owner *ScopedEntry
		for _, candidateTarget := range targets {
			if candidateTarget != nil && candidateTarget.isTemporaryName(name) {
				owner = candidateTarget
				break
			}
		}
		if owner == nil {
			continue
		}
		entry, err := state.validateTemporaryCandidateFor(ctx, owner, name)
		if err != nil {
			return nil, err
		}
		candidates = append(candidates, temporaryCandidate{target: owner, name: name, identity: entry})
	}
	return candidates, nil
}

func (state *lockLeaseState) cleanupTemporariesFor(ctx context.Context, targets ...*ScopedEntry) error {
	candidates, err := state.collectTemporaryCandidates(ctx, targets...)
	if err != nil {
		return err
	}
	for _, item := range candidates {
		if err := state.removeTemporaryFor(ctx, item.target, item.name, item.identity); err != nil {
			return err
		}
	}
	return nil
}

func (state *lockLeaseState) validateTemporaryCandidateFor(ctx context.Context, target *ScopedEntry, name string) (fileMetadata, error) {
	entry, absent, err := metadataAt(ctx, state.rootFD, name)
	if err != nil {
		return fileMetadata{}, err
	}
	if absent {
		return fileMetadata{}, localError(CodeRaced, nil)
	}
	if !isSafeTemporary(entry) {
		return fileMetadata{}, localError(CodeTemporaryUnsafe, nil)
	}
	fd, err := openAt(ctx, state.rootFD, name, openFileFlags)
	if err != nil {
		return fileMetadata{}, classifyVerifiedOpenError(err)
	}
	defer closeDescriptor(fd)
	opened, err := metadataForFD(ctx, fd)
	if err != nil {
		return fileMetadata{}, err
	}
	if !sameIdentity(entry, opened) {
		return fileMetadata{}, localError(CodeRaced, nil)
	}
	if !isSafeTemporary(opened) {
		return fileMetadata{}, localError(CodeTemporaryUnsafe, nil)
	}
	if err := target.checkTemporaryACL(ctx, fd); err != nil {
		return fileMetadata{}, err
	}
	verified, absent, err := metadataAt(ctx, state.rootFD, name)
	if err != nil {
		return fileMetadata{}, err
	}
	if absent || !sameIdentity(entry, verified) {
		return fileMetadata{}, localError(CodeRaced, nil)
	}
	return entry, nil
}

func (state *lockLeaseState) removeTemporaryFor(ctx context.Context, target *ScopedEntry, name string, identity fileMetadata) error {
	entry, absent, err := metadataAt(ctx, state.rootFD, name)
	if err != nil {
		return err
	}
	if absent {
		return nil
	}
	if !sameIdentity(identity, entry) || !isSafeTemporary(entry) {
		return localError(CodeTemporaryUnsafe, nil)
	}
	fd, err := openAt(ctx, state.rootFD, name, openFileFlags)
	if err != nil {
		return classifyVerifiedOpenError(err)
	}
	defer closeDescriptor(fd)
	opened, err := metadataForFD(ctx, fd)
	if err != nil {
		return err
	}
	if !sameIdentity(identity, opened) || !isSafeTemporary(opened) {
		return localError(CodeTemporaryUnsafe, nil)
	}
	if err := target.checkTemporaryACL(ctx, fd); err != nil {
		return err
	}
	if err := state.unlinkTemporaryFor(ctx, target, name, identity); err != nil {
		return err
	}
	return nil
}

func (state *lockLeaseState) removeCreatedTemporaryFor(ctx context.Context, target *ScopedEntry, name string, identity fileMetadata) error {
	entry, absent, err := metadataAt(ctx, state.rootFD, name)
	if err != nil {
		return err
	}
	if absent {
		return nil
	}
	if !sameIdentity(identity, entry) || !isOwnedSingleRegular(entry) {
		return localError(CodeTemporaryUnsafe, nil)
	}
	if err := state.unlinkTemporaryFor(ctx, target, name, identity); err != nil {
		return err
	}
	return nil
}

func directoryNames(ctx context.Context, rootFD int) ([]string, error) {
	root, err := metadataForFD(ctx, rootFD)
	if err != nil {
		return nil, err
	}
	independent, err := openAt(ctx, rootFD, ".", openDirectoryFlags)
	if err != nil {
		return nil, classifyVerifiedOpenError(err)
	}
	opened, err := metadataForFD(ctx, independent)
	if err != nil {
		closeDescriptor(independent)
		return nil, err
	}
	if !sameIdentity(root, opened) {
		closeDescriptor(independent)
		return nil, localError(CodeRaced, nil)
	}
	if !isSafeRoot(root) || !isSafeRoot(opened) {
		closeDescriptor(independent)
		return nil, localError(CodeRootUnsafe, nil)
	}
	directory := os.NewFile(uintptr(independent), "")
	if directory == nil {
		closeDescriptor(independent)
		return nil, localError(CodeIOUnavailable, nil)
	}
	names := make([]string, 0, directoryReadBatchSize)
	for {
		if err := checkContext(ctx); err != nil {
			_ = directory.Close()
			return nil, err
		}
		batch, readErr := directory.Readdirnames(directoryReadBatchSize)
		if len(names)+len(batch) > maximumDirectoryEntries {
			_ = directory.Close()
			return nil, localError(CodeTooLarge, nil)
		}
		names = append(names, batch...)
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			_ = directory.Close()
			return nil, localError(CodeIOUnavailable, readErr)
		}
	}
	if err := directory.Close(); err != nil {
		return nil, localError(CodeIOUnavailable, err)
	}
	sort.Strings(names)
	return names, nil
}

func (state *lockLeaseState) unlinkTemporaryFor(ctx context.Context, target *ScopedEntry, name string, identity fileMetadata) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	unlinkErr := target.operations.unlink(state.rootFD, name)
	if unlinkErr == nil {
		return syncWith(ctx, target.operations.sync, state.rootFD)
	}
	if !errors.Is(unlinkErr, unix.EINTR) {
		return localError(CodeIOUnavailable, unlinkErr)
	}
	entry, absent, err := metadataAt(context.Background(), state.rootFD, name)
	if err != nil {
		return err
	}
	if absent {
		return syncWith(ctx, target.operations.sync, state.rootFD)
	}
	if sameIdentity(identity, entry) {
		return localError(CodeIOUnavailable, unlinkErr)
	}
	return localError(CodeTemporaryUnsafe, localError(CodeRaced, nil))
}

func writeFull(ctx context.Context, write func(int, []byte) (int, error), fd int, content []byte) error {
	written := 0
	eintr := 0
	for written < len(content) {
		if err := checkContext(ctx); err != nil {
			return err
		}
		count, err := write(fd, content[written:])
		if count < 0 || count > len(content)-written {
			return localError(CodeIOUnavailable, nil)
		}
		if count > 0 {
			written += count
			eintr = 0
		}
		if errors.Is(err, unix.EINTR) {
			eintr++
			if eintr >= maximumEINTRRetries {
				return localError(CodeIOUnavailable, err)
			}
			continue
		}
		if err != nil || count == 0 {
			return localError(CodeIOUnavailable, err)
		}
	}
	return nil
}

func syncWith(ctx context.Context, sync func(int) error, fd int) error {
	for range maximumEINTRRetries {
		if err := checkContext(ctx); err != nil {
			return err
		}
		err := sync(fd)
		if err == nil {
			return nil
		}
		if !errors.Is(err, unix.EINTR) {
			return localError(CodeIOUnavailable, err)
		}
	}
	return localError(CodeIOUnavailable, nil)
}

func isSafeTemporary(metadata fileMetadata) bool {
	return isSafeOwnedFile(metadata) && metadata.linkCount == 1
}

func isOwnedSingleRegular(metadata fileMetadata) bool {
	return typeOf(metadata.mode) == EntryTypeRegular && metadata.uid == uint32(unix.Geteuid()) && metadata.linkCount == 1
}
