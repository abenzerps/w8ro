package lifecycle

import (
	"context"
	"errors"
	"github.com/abenzerps/w8ro/internal/localfs"
)

func Acquire(ctx context.Context, home string) (*localfs.LifecycleLease, error) {
	lease, err := localfs.LockLifecycle(ctx, home)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return nil, context.Canceled
		}
		var fsError *localfs.Error
		if errors.As(err, &fsError) && fsError.Code() == localfs.CodeLockBusy {
			return nil, failure("busy")
		}
		return nil, &Error{Code: "permission_denied", Cause: err}
	}
	return lease, nil
}
