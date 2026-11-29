//go:build darwin && arm64

package main

import (
	"context"
	"github.com/abenzerps/w8ro/internal/localfs/aclprobe"
)

func checkACL(fd int, trusted bool) error {
	ctx := context.Background()
	return aclprobe.CheckLifecycleACL(ctx, fd, trusted)
}
