//go:build darwin && arm64

package localfs

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/abenzerps/w8ro/internal/localfs/aclprobe"
)

const (
	defaultACLTimeout   = 5 * time.Second
	defaultACLWaitDelay = 500 * time.Millisecond
)

var (
	errUnsafeACL          = errors.New("localfs: unsafe acl detected")
	errInheritedUnsafeACL = errors.New("localfs: inherited unsafe acl detected")
	errUnknownACL         = errors.New("localfs: unknown acl detected")
	errInvalidACLState    = errors.New("localfs: invalid acl state")
)

func isACLPolicyError(err error) bool {
	return errors.Is(err, errUnsafeACL) || errors.Is(err, errInheritedUnsafeACL) || errors.Is(err, errUnknownACL)
}

type platformACLState struct {
	resolver *aclprobe.IdentityResolver
	checkFD  func(ctx context.Context, fd int) error
}

func newPlatformACLState() platformACLState {
	resolver := aclprobe.NewIdentityResolver()
	state := platformACLState{
		resolver: resolver,
	}
	state.checkFD = func(ctx context.Context, fd int) error {
		res, err := aclprobe.InspectDescriptorWithResolver(ctx, fd, resolver, defaultACLTimeout, defaultACLWaitDelay)
		return classifyACLRisk(res, err)
	}
	return state
}

func classifyACLRisk(res aclprobe.ClassificationResult, err error) error {
	if err != nil {
		return err
	}
	switch res.Risk {
	case aclprobe.RiskHarmless:
		return nil
	case aclprobe.RiskUnsafe:
		if res.Details != "" {
			return fmt.Errorf("%w: %s", errUnsafeACL, res.Details)
		}
		return errUnsafeACL
	case aclprobe.RiskInheritedUnsafe:
		if res.Details != "" {
			return fmt.Errorf("%w: %s", errInheritedUnsafeACL, res.Details)
		}
		return errInheritedUnsafeACL
	case aclprobe.RiskUnknown:
		if res.Details != "" {
			return fmt.Errorf("%w: %s", errUnknownACL, res.Details)
		}
		return errUnknownACL
	default:
		return fmt.Errorf("%w: unrecognized risk %v", errUnknownACL, res.Risk)
	}
}

func (scoped *ScopedEntry) checkRootACL(ctx context.Context, fd int) error {
	if scoped == nil || scoped.acl.checkFD == nil {
		return localError(CodeRootUnsafe, errInvalidACLState)
	}
	if err := scoped.acl.checkFD(ctx, fd); err != nil {
		return localError(CodeRootUnsafe, err)
	}
	return nil
}

func (scoped *ScopedEntry) checkTargetACL(ctx context.Context, fd int) error {
	if scoped == nil || scoped.acl.checkFD == nil {
		return localError(CodeTargetUnsafe, errInvalidACLState)
	}
	if err := scoped.acl.checkFD(ctx, fd); err != nil {
		return localError(CodeTargetUnsafe, err)
	}
	return nil
}

func (scoped *ScopedEntry) checkLockACL(ctx context.Context, fd int) error {
	if scoped == nil || scoped.acl.checkFD == nil {
		return localError(CodeLockUnsafe, errInvalidACLState)
	}
	if err := scoped.acl.checkFD(ctx, fd); err != nil {
		return localError(CodeLockUnsafe, err)
	}
	return nil
}

func (scoped *ScopedEntry) checkTemporaryACL(ctx context.Context, fd int) error {
	if scoped == nil || scoped.acl.checkFD == nil {
		return localError(CodeTemporaryUnsafe, errInvalidACLState)
	}
	if err := scoped.acl.checkFD(ctx, fd); err != nil {
		return localError(CodeTemporaryUnsafe, err)
	}
	return nil
}
