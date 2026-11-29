package fsperm

import "context"

// WithTestPolicy supplies a hermetic identity snapshot to heavy integration tests.
// Production callers use ForOperation with the fixed system identity files.
func WithTestPolicy(ctx context.Context, p Policy) context.Context {
	return context.WithValue(ctx, policyKey{}, p)
}
