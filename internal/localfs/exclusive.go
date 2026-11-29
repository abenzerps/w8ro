package localfs

import (
	"context"
	"errors"
	"math"
	"sync"
	"time"
)

const exclusiveLockRetryInterval = 5 * time.Millisecond

// AcquireExclusive waits for the same cross-process lease as WithExclusive.
// A deadline is mandatory. The caller owns Cleanup and Close on success.
func (scoped *ScopedEntry) AcquireExclusive(ctx context.Context) (*LockLease, error) {
	if scoped == nil || ctx == nil {
		return nil, localError(CodeInvalidArgument, nil)
	}
	if _, bounded := ctx.Deadline(); !bounded {
		return nil, localError(CodeInvalidArgument, nil)
	}
	return scoped.acquireExclusive(ctx)
}

// WithExclusive runs one bounded read/mutate transaction under the scoped
// root's cross-process lock.
func (scoped *ScopedEntry) WithExclusive(
	ctx context.Context,
	limit int64,
	callback func(current []byte, exists bool, replace func([]byte) error) error,
) error {
	if callback == nil {
		return localError(CodeInvalidArgument, nil)
	}
	return scoped.withExclusiveTransaction(
		ctx,
		limit,
		false,
		func(current []byte, exists bool, _ bool, replace func([]byte) error) error {
			return callback(current, exists, replace)
		},
	)
}

// WithExclusiveRecovery runs one bounded read/mutate transaction under the scoped
// root's cross-process lock. Callback is invoked only when read succeeds or encounters
// CodeTooLarge, allowing atomic replacement after validated discovery.
func (scoped *ScopedEntry) WithExclusiveRecovery(
	ctx context.Context,
	limit int64,
	callback func(current []byte, exists bool, oversize bool, replace func([]byte) error) error,
) error {
	return scoped.withExclusiveTransaction(ctx, limit, true, callback)
}

func (scoped *ScopedEntry) withExclusiveTransaction(
	ctx context.Context,
	limit int64,
	allowOversize bool,
	callback func(current []byte, exists bool, oversize bool, replace func([]byte) error) error,
) (result error) {
	if scoped == nil || ctx == nil || limit <= 0 || limit == math.MaxInt64 || callback == nil {
		return localError(CodeInvalidArgument, nil)
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		return localError(CodeInvalidArgument, nil)
	}
	if err := checkContext(ctx); err != nil {
		return err
	}

	lease, err := scoped.acquireExclusive(ctx)
	if err != nil {
		return err
	}
	replaceCommitted := false
	defer func() {
		result = scoped.finishExclusiveLease(lease, replaceCommitted, result)
	}()

	if err := lease.Cleanup(ctx); err != nil {
		return err
	}

	phaseErr, _ := scoped.runExclusivePhase(ctx, lease, limit, allowOversize, callback, &replaceCommitted)
	return phaseErr
}

func (scoped *ScopedEntry) finishExclusiveLease(lease *LockLease, anyCommitted bool, result error) error {
	closeLease := scoped.operations.closeLease
	if closeLease == nil {
		closeLease = (*LockLease).Close
	}
	closeErr := closeLease(lease)
	if closeErr == nil {
		return result
	}
	if anyCommitted {
		return localError(CodeDurability, errors.Join(result, closeErr))
	}
	if result == nil {
		return closeErr
	}
	return localError(codeOrIO(result), errors.Join(result, closeErr))
}

func (scoped *ScopedEntry) runRecoveryPhase(
	ctx context.Context,
	lease *LockLease,
	limit int64,
	callback func(current []byte, exists bool, oversize bool, replace func([]byte) error) error,
	anyCommitted *bool,
) (error, bool) {
	return scoped.runExclusivePhase(ctx, lease, limit, true, callback, anyCommitted)
}

func (scoped *ScopedEntry) runExclusivePhase(
	ctx context.Context,
	lease *LockLease,
	limit int64,
	allowOversize bool,
	callback func(current []byte, exists bool, oversize bool, replace func([]byte) error) error,
	anyCommitted *bool,
) (error, bool) {
	current, exists, targetPrecond, readErr := scoped.readWithPrecondition(ctx, lease, limit)
	oversize := false
	if readErr != nil {
		if !allowOversize || errorCode(readErr) != CodeTooLarge {
			return readErr, false
		}
		oversize = true
		exists = true
	}
	defer clear(current)

	if allowOversize {
		if scoped.onAfterRecoveryRead != nil {
			scoped.onAfterRecoveryRead()
		}
	} else if scoped.onAfterExclusiveRead != nil {
		scoped.onAfterExclusiveRead()
	}

	var replaceMu sync.Mutex
	replaceActive := true
	replaceAttempted := false
	phaseCommitted := false
	var replaceErr error
	deactivateReplace := func() {
		replaceMu.Lock()
		replaceActive = false
		replaceMu.Unlock()
	}
	defer deactivateReplace()
	replace := func(content []byte) error {
		replaceMu.Lock()
		defer replaceMu.Unlock()
		if !replaceActive || replaceAttempted {
			return localError(CodeInvalidArgument, nil)
		}
		replaceAttempted = true
		if err := scoped.verifyTargetPrecondition(ctx, lease, targetPrecond); err != nil {
			replaceErr = err
			return replaceErr
		}
		replaceErr = lease.replaceTarget(ctx, scoped, content)
		if replaceErr == nil {
			phaseCommitted = true
			if anyCommitted != nil {
				*anyCommitted = true
			}
		} else if errorCode(replaceErr) == CodeDurability && anyCommitted != nil {
			*anyCommitted = true
		}
		return replaceErr
	}

	if err := scoped.validateExclusivePrecondition(ctx, lease, targetPrecond); err != nil {
		clear(current)
		return err, false
	}

	callbackErr := callback(current, exists, oversize, replace)
	deactivateReplace()
	if phaseCommitted && callbackErr != nil {
		return localError(CodeDurability, callbackErr), true
	}
	if replaceErr != nil {
		if callbackErr == nil || callbackErr == replaceErr { //nolint:errorlint // Only the identical callback replacement error is deduplicated; wrapped errors remain joined.
			return replaceErr, phaseCommitted
		}
		return localError(codeOrIO(replaceErr), errors.Join(replaceErr, callbackErr)), phaseCommitted
	}
	if callbackErr != nil {
		return callbackErr, phaseCommitted
	}
	if readErr != nil && !phaseCommitted {
		return readErr, false
	}
	return nil, phaseCommitted
}

type targetPrecondition struct {
	absent   bool
	identity fileMetadata
}

func (scoped *ScopedEntry) readWithPrecondition(
	ctx context.Context,
	lease *LockLease,
	limit int64,
) (content []byte, exists bool, precond targetPrecondition, resultErr error) {
	state, err := lease.lockActive(ctx)
	if err != nil {
		return nil, false, targetPrecondition{}, err
	}
	defer state.mu.Unlock()
	if err := state.validate(ctx); err != nil {
		return nil, false, targetPrecondition{}, err
	}

	entry, absent, err := metadataAt(ctx, state.rootFD, scoped.target.String())
	if err != nil {
		return nil, false, targetPrecondition{}, err
	}
	if absent {
		return nil, false, targetPrecondition{absent: true}, nil
	}
	if !isSafeCanonicalFile(entry) {
		return nil, false, targetPrecondition{}, localError(CodeTargetUnsafe, nil)
	}
	targetFD, err := openAt(ctx, state.rootFD, scoped.target.String(), openFileFlags)
	if err != nil {
		return nil, false, targetPrecondition{}, classifyVerifiedOpenError(err)
	}
	defer closeDescriptor(targetFD)
	opened, err := metadataForFD(ctx, targetFD)
	if err != nil {
		return nil, false, targetPrecondition{}, err
	}
	if !sameIdentity(entry, opened) {
		return nil, false, targetPrecondition{}, localError(CodeRaced, nil)
	}
	if !isSafeCanonicalFile(opened) || opened.size < 0 {
		return nil, false, targetPrecondition{}, localError(CodeTargetUnsafe, nil)
	}
	if err := scoped.checkTargetACL(ctx, targetFD); err != nil {
		return nil, false, targetPrecondition{}, err
	}
	precond = targetPrecondition{absent: false, identity: opened}
	if opened.size > limit {
		return nil, true, precond, localError(CodeTooLarge, nil)
	}

	defer func() {
		if resultErr != nil {
			clear(content)
			content = nil
		}
	}()
	content, resultErr = readBounded(ctx, targetFD, limit)
	if resultErr != nil {
		return content, false, precond, resultErr
	}
	if resultErr = scoped.checkTargetACL(ctx, targetFD); resultErr != nil {
		return nil, false, precond, resultErr
	}
	if resultErr = scoped.checkRootACL(ctx, state.rootFD); resultErr != nil {
		return nil, false, precond, resultErr
	}
	return content, true, precond, nil
}

func (scoped *ScopedEntry) verifyTargetPrecondition(ctx context.Context, lease *LockLease, precond targetPrecondition) error {
	state, err := lease.lockActive(ctx)
	if err != nil {
		return err
	}
	defer state.mu.Unlock()
	if err := state.validate(ctx); err != nil {
		return err
	}
	entry, absent, err := metadataAt(ctx, state.rootFD, scoped.target.String())
	if err != nil {
		return err
	}
	if precond.absent {
		if absent {
			return nil
		}
		if !isSafeTemporary(entry) {
			return localError(CodeTargetUnsafe, nil)
		}
		return localError(CodeRaced, nil)
	}
	if absent {
		return localError(CodeRaced, nil)
	}
	if !isSafeTemporary(entry) {
		return localError(CodeTargetUnsafe, nil)
	}
	if !sameIdentity(precond.identity, entry) {
		return localError(CodeRaced, nil)
	}
	return nil
}

func (scoped *ScopedEntry) acquireExclusive(ctx context.Context) (*LockLease, error) {
	for {
		lease, err := scoped.TryLock(ctx)
		if err == nil {
			return lease, nil
		}
		if errorCode(err) != CodeLockBusy {
			return nil, err
		}

		timer := time.NewTimer(exclusiveLockRetryInterval)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return nil, checkContext(ctx)
		case <-timer.C:
		}
	}
}

func codeOrIO(err error) Code {
	if code := errorCode(err); code != "" {
		return code
	}
	return CodeIOUnavailable
}

func (scoped *ScopedEntry) validateExclusivePrecondition(
	ctx context.Context,
	lease *LockLease,
	precond targetPrecondition,
) error {
	state, err := lease.lockActive(ctx)
	if err != nil {
		return err
	}
	defer state.mu.Unlock()

	if err := scoped.checkRootACL(ctx, state.rootFD); err != nil {
		return err
	}
	if err := scoped.checkLockACL(ctx, state.lockFD); err != nil {
		return err
	}

	entry, absent, err := metadataAt(ctx, state.rootFD, scoped.target.String())
	if err != nil {
		return err
	}

	if precond.absent {
		if absent {
			return nil
		}
		if !isSafeCanonicalFile(entry) || entry.size < 0 {
			return localError(CodeTargetUnsafe, nil)
		}
		targetFD, err := openAt(ctx, state.rootFD, scoped.target.String(), openFileFlags)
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
		if err := scoped.checkTargetACL(ctx, targetFD); err != nil {
			return err
		}
		return localError(CodeRaced, nil)
	}

	if absent || !sameIdentity(precond.identity, entry) {
		return localError(CodeRaced, nil)
	}
	if !isSafeCanonicalFile(entry) || entry.size < 0 {
		return localError(CodeTargetUnsafe, nil)
	}
	targetFD, err := openAt(ctx, state.rootFD, scoped.target.String(), openFileFlags)
	if err != nil {
		return classifyVerifiedOpenError(err)
	}
	defer closeDescriptor(targetFD)
	opened, err := metadataForFD(ctx, targetFD)
	if err != nil {
		return err
	}
	if !sameIdentity(precond.identity, opened) {
		return localError(CodeRaced, nil)
	}
	if !isSafeCanonicalFile(opened) || opened.size < 0 {
		return localError(CodeTargetUnsafe, nil)
	}
	if err := scoped.checkTargetACL(ctx, targetFD); err != nil {
		return err
	}
	return nil
}
