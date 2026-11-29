//go:build darwin && !arm64

package runtime

import "context"

func checkLaunchAgentsACL(ctx context.Context, _ int) error {
	return ctx.Err()
}
