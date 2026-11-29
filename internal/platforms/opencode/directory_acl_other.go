//go:build !linux

package opencode

import "context"

type directoryACLState struct{}

func (directoryACLState) check(context.Context, string, filesystemIdentity) error { return nil }
