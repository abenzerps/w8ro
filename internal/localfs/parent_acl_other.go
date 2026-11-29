//go:build !linux

package localfs

import "context"

func (*ScopedEntry) checkParentACL(context.Context, int, fileMetadata) error { return nil }
