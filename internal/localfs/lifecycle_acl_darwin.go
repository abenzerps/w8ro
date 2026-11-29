//go:build darwin && arm64

package localfs

import (
	"context"
	"github.com/abenzerps/w8ro/internal/localfs/aclprobe"
)

func lifecycleACL(ctx context.Context, fd int, allowDenyDelete bool) error {
	return aclprobe.CheckLifecycleACL(ctx, fd, allowDenyDelete)
}
