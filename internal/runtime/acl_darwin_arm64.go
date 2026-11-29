//go:build darwin && arm64

package runtime

import (
	"context"
	"errors"

	"github.com/abenzerps/w8ro/internal/localfs/aclprobe"
)

func checkLaunchAgentsACL(ctx context.Context, fd int) error {
	if err := aclprobe.CheckLifecycleACL(ctx, fd, true); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		return runtimeError(CodeConflict)
	}
	return nil
}
