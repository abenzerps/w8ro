// Package fsperm admits write permissions on existing filesystem components.
package fsperm

import (
	"context"
	"runtime"
)

type Scope uint8

const (
	ScopeOwned Scope = iota
	ScopeAncestor
)

type Policy struct {
	Owner, Primary uint32
	Private        bool
}
type Decision struct{ Allowed, GroupWrite bool }

// Violation identifies only a failed write-permission check. Its path is never
// rendered by the filesystem layer. Scope keeps ancestor failures out of owned
// permission guidance.
type Violation struct {
	Path  string
	Scope Scope
}

func (*Violation) Error() string { return "unsafe filesystem write permissions" }

// NamedACLViolation identifies a proven named-entry policy rejection, distinct
// from mode violations and failures to observe or validate an ACL.
type NamedACLViolation struct {
	Path  string
	Scope Scope
}

func (*NamedACLViolation) Error() string { return "named filesystem ACL rejected" }

type policyKey struct{}

// ForOperation loads a fresh policy unless the calling operation already owns
// one. The context keeps the snapshot scoped to that operation.
func ForOperation(ctx context.Context, euid uint32) (context.Context, Policy) {
	if ctx == nil {
		return nil, Policy{Owner: euid}
	}
	if p, ok := ctx.Value(policyKey{}).(Policy); ok && p.Owner == euid {
		return ctx, p
	}
	p := Load(euid)
	return context.WithValue(ctx, policyKey{}, p), p
}

// Rejection preserves a typed path only for Linux write-permission failures.
func Rejection(path string, d Decision) error {
	if runtime.GOOS == "linux" && !d.Allowed {
		return &Violation{Path: path}
	}
	return nil
}
