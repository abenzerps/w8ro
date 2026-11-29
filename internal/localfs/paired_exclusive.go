package localfs

import (
	"context"
	"math"
	"slices"
	"strings"
)

// WithExclusiveRecoveryPair runs two sequential bounded read/mutate recovery
// transactions for primary and secondary targets sharing the same root and
// canonical mutation lock, without releasing the lock between phases.
func (scoped *ScopedEntry) WithExclusiveRecoveryPair(
	ctx context.Context,
	secondary *ScopedEntry,
	primaryLimit int64,
	secondaryLimit int64,
	primaryCallback func(current []byte, exists bool, oversize bool, replace func([]byte) error) error,
	secondaryCallback func(current []byte, exists bool, oversize bool, replace func([]byte) error) error,
) (result error) {
	if !scoped.validPairArguments(ctx, secondary, primaryLimit, secondaryLimit, primaryCallback, secondaryCallback) {
		return localError(CodeInvalidArgument, nil)
	}
	if err := checkContext(ctx); err != nil {
		return err
	}

	lease, err := scoped.acquireExclusive(ctx)
	if err != nil {
		return err
	}
	anyCommitted := false
	defer func() {
		result = scoped.finishExclusiveLease(lease, anyCommitted, result)
	}()

	if err := lease.preparePairedTargets(ctx, scoped, secondary); err != nil {
		return err
	}

	phase1Err, phase1Committed := scoped.runRecoveryPhase(ctx, lease, primaryLimit, primaryCallback, &anyCommitted)
	if phase1Err != nil {
		return phase1Err
	}

	phase2Err, _ := secondary.runRecoveryPhase(ctx, lease, secondaryLimit, secondaryCallback, &anyCommitted)
	if phase2Err != nil {
		if phase1Committed && errorCode(phase2Err) != CodeDurability {
			return localError(CodeDurability, phase2Err)
		}
		return phase2Err
	}
	return nil
}

func (scoped *ScopedEntry) validPairArguments(
	ctx context.Context,
	secondary *ScopedEntry,
	primaryLimit int64,
	secondaryLimit int64,
	primaryCallback func(current []byte, exists bool, oversize bool, replace func([]byte) error) error,
	secondaryCallback func(current []byte, exists bool, oversize bool, replace func([]byte) error) error,
) bool {
	if scoped == nil || secondary == nil || ctx == nil {
		return false
	}
	if primaryLimit <= 0 || primaryLimit == math.MaxInt64 || secondaryLimit <= 0 || secondaryLimit == math.MaxInt64 {
		return false
	}
	if primaryCallback == nil || secondaryCallback == nil {
		return false
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		return false
	}
	if scoped.existingOnly || secondary.existingOnly || scoped.admit != nil || secondary.admit != nil {
		return false
	}
	if scoped.root.Validate() != nil || scoped.lock.Validate() != nil ||
		scoped.target.Validate() != nil || secondary.target.Validate() != nil {
		return false
	}
	if scoped.root != secondary.root || scoped.lock != secondary.lock {
		return false
	}
	primaryTarget := scoped.target.String()
	secondaryTarget := secondary.target.String()
	lockName := scoped.lock.String()
	if strings.EqualFold(primaryTarget, secondaryTarget) ||
		strings.EqualFold(primaryTarget, lockName) ||
		strings.EqualFold(secondaryTarget, lockName) {
		return false
	}
	if conflictsWithTempPattern(secondaryTarget, primaryTarget) ||
		conflictsWithTempPattern(primaryTarget, secondaryTarget) ||
		conflictsWithTempPattern(lockName, primaryTarget) ||
		conflictsWithTempPattern(lockName, secondaryTarget) {
		return false
	}
	return slices.Equal(scoped.parentComponents, secondary.parentComponents)
}

func conflictsWithTempPattern(name, ownerTarget string) bool {
	prefix := "." + ownerTarget + ".tmp-"
	return len(name) >= len(prefix) && strings.EqualFold(name[:len(prefix)], prefix)
}
