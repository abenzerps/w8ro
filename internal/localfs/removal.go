package localfs

import (
	"context"
	"errors"

	"golang.org/x/sys/unix"
)

// Remove unlinks only this lease's canonical target. It never follows a link
// or accepts a caller-supplied path. A missing target is an idempotent no-op.
func (lease *LockLease) Remove(ctx context.Context) error {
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
	before, err := state.validateTargetForReplace(ctx)
	if err != nil || before.absent {
		return err
	}
	if err := state.validate(ctx); err != nil {
		return err
	}
	final, err := state.validateTargetForReplace(ctx)
	if err != nil {
		return err
	}
	if final.absent || !sameIdentity(before.identity, final.identity) {
		return localError(CodeRaced, nil)
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	unlinkErr := state.scoped.operations.unlink(state.rootFD, state.scoped.target.String())
	if unlinkErr != nil {
		if !errors.Is(unlinkErr, unix.EINTR) {
			return localError(CodeIOUnavailable, unlinkErr)
		}
		current, absent, err := metadataAt(context.Background(), state.rootFD, state.scoped.target.String())
		if err != nil {
			return localError(CodeDurability, err)
		}
		if !absent {
			if sameIdentity(before.identity, current) {
				return localError(CodeIOUnavailable, unlinkErr)
			}
			return localError(CodeDurability, localError(CodeRaced, nil))
		}
	}
	if err := syncWith(ctx, state.scoped.operations.sync, state.rootFD); err != nil {
		return localError(CodeDurability, err)
	}
	if err := state.validate(ctx); err != nil {
		return localError(CodeDurability, err)
	}
	_, absent, err := metadataAt(ctx, state.rootFD, state.scoped.target.String())
	if err != nil || !absent {
		return localError(CodeDurability, firstError(err, localError(CodeRaced, nil)))
	}
	return nil
}
