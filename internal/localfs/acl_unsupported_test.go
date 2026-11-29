//go:build !((darwin && arm64) || linux)

package localfs

import (
	"context"
	"errors"
	"testing"
)

func TestUnsupportedPlatformACLFailClosed(t *testing.T) {
	ctx := context.Background()
	state := newPlatformACLState()
	if state.checkFD == nil {
		t.Fatal("missing unsupported ACL check callback")
	}
	if err := state.checkFD(ctx, -1); !errors.Is(err, errUnsupportedACLPlatform) {
		t.Fatalf("checkFD error = %v; want %v", err, errUnsupportedACLPlatform)
	}
	if isACLPolicyError(errUnsupportedACLPlatform) {
		t.Fatal("unsupported platform error classified as ACL policy error")
	}

	initialized := &ScopedEntry{acl: state}
	zero := &ScopedEntry{}
	var nilEntry *ScopedEntry

	gates := []struct {
		name  string
		check func(*ScopedEntry, context.Context, int) error
		code  Code
	}{
		{name: "root", check: (*ScopedEntry).checkRootACL, code: CodeRootUnsafe},
		{name: "target", check: (*ScopedEntry).checkTargetACL, code: CodeTargetUnsafe},
		{name: "lock", check: (*ScopedEntry).checkLockACL, code: CodeLockUnsafe},
		{name: "temporary", check: (*ScopedEntry).checkTemporaryACL, code: CodeTemporaryUnsafe},
	}

	for _, entryCase := range []struct {
		name  string
		entry *ScopedEntry
	}{
		{name: "initialized", entry: initialized},
		{name: "zero", entry: zero},
		{name: "nil", entry: nilEntry},
	} {
		for _, gate := range gates {
			t.Run(entryCase.name+"/"+gate.name, func(t *testing.T) {
				err := gate.check(entryCase.entry, ctx, -1)
				if errorCode(err) != gate.code {
					t.Fatalf("code = %q; want %q (err=%v)", errorCode(err), gate.code, err)
				}
				if !errors.Is(err, errUnsupportedACLPlatform) {
					t.Fatalf("error = %v; want %v", err, errUnsupportedACLPlatform)
				}
				if isACLPolicyError(err) {
					t.Fatalf("wrapped error classified as ACL policy error: %v", err)
				}
			})
		}
	}
}
