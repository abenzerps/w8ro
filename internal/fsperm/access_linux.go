//go:build linux

package fsperm

import (
	"context"
	"errors"
	"github.com/abenzerps/w8ro/internal/posixacl"
)

var ErrPrivateACL = errors.New("private group access ACL rejected")

// CheckPrivateAccess closes the ACL-mask loophole when a private group admits
// mode group-write. Existing ACL-free policies remain stricter than this check.
func CheckPrivateAccess(ctx context.Context, ops posixacl.Ops, fd int, mode uint32) error {
	if mode&0o020 == 0 {
		return nil
	}
	entries, present, err := posixacl.Read(ctx, ops, fd, posixacl.Access)
	if err != nil {
		return err
	}
	if !present {
		return nil
	}
	var owner, group, other, mask uint16
	hasMask := false
	hasNamed := false
	for _, entry := range entries {
		switch entry.Tag {
		case posixacl.TagUser, posixacl.TagGroup:
			hasNamed = true
		case posixacl.TagUserObj:
			owner = entry.Perm
		case posixacl.TagGroupObj:
			group = entry.Perm
		case posixacl.TagOther:
			other = entry.Perm
		case posixacl.TagMask:
			mask = entry.Perm
			hasMask = true
		}
	}
	if hasMask {
		group = mask
	}
	if owner != uint16(mode>>6&7) || group != uint16(mode>>3&7) || other != uint16(mode&7) {
		return ErrPrivateACL
	}
	if hasNamed {
		return errors.Join(ErrPrivateACL, &NamedACLViolation{})
	}
	return nil
}
