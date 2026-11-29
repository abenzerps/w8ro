//go:build !((darwin && arm64) || linux)

package localfs

import (
	"context"
	"errors"
)

var errUnsupportedACLPlatform = errors.New("localfs: acl inspection unsupported on this platform")

func isACLPolicyError(err error) bool {
	return false
}

type platformACLState struct {
	checkFD func(ctx context.Context, fd int) error
}

func newPlatformACLState() platformACLState {
	return platformACLState{
		checkFD: func(ctx context.Context, fd int) error {
			return errUnsupportedACLPlatform
		},
	}
}

func (scoped *ScopedEntry) checkRootACL(ctx context.Context, fd int) error {
	return scoped.checkUnsupportedACL(ctx, fd, CodeRootUnsafe)
}

func (scoped *ScopedEntry) checkTargetACL(ctx context.Context, fd int) error {
	return scoped.checkUnsupportedACL(ctx, fd, CodeTargetUnsafe)
}

func (scoped *ScopedEntry) checkLockACL(ctx context.Context, fd int) error {
	return scoped.checkUnsupportedACL(ctx, fd, CodeLockUnsafe)
}

func (scoped *ScopedEntry) checkTemporaryACL(ctx context.Context, fd int) error {
	return scoped.checkUnsupportedACL(ctx, fd, CodeTemporaryUnsafe)
}

func (scoped *ScopedEntry) checkUnsupportedACL(ctx context.Context, fd int, code Code) error {
	if scoped == nil || scoped.acl.checkFD == nil {
		return localError(code, errUnsupportedACLPlatform)
	}
	if err := scoped.acl.checkFD(ctx, fd); err != nil {
		return localError(code, err)
	}
	return localError(code, errUnsupportedACLPlatform)
}
