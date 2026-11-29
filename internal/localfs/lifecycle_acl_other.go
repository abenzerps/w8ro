//go:build !linux && !(darwin && arm64)

package localfs

import (
	"context"
	"errors"
)

func lifecycleACL(context.Context, int, bool) error {
	return errors.New("unsupported lifecycle platform")
}
