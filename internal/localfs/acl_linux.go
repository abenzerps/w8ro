//go:build linux

package localfs

import (
	"context"
	"errors"

	"golang.org/x/sys/unix"

	"github.com/abenzerps/w8ro/internal/fsperm"
	"github.com/abenzerps/w8ro/internal/posixacl"
)

const (
	posixACLAccessXattr  = "system.posix_acl_access"
	posixACLDefaultXattr = "system.posix_acl_default"
	posixACLVersion      = uint32(0x0002)
	maxACLBuffer         = 4096
	maxACLEntries        = 32
	aclUndefinedID       = uint32(0xFFFFFFFF)

	aclTagUserObj  uint16 = 0x01
	aclTagUser     uint16 = 0x02
	aclTagGroupObj uint16 = 0x04
	aclTagGroup    uint16 = 0x08
	aclTagMask     uint16 = 0x10
	aclTagOther    uint16 = 0x20

	aclPermRead    uint16 = 0x04
	aclPermWrite   uint16 = 0x02
	aclPermExecute uint16 = 0x01
	aclPermAll     uint16 = aclPermRead | aclPermWrite | aclPermExecute
)

var (
	errUnsafeACL          = errors.New("localfs: unsafe acl detected")
	errInheritedUnsafeACL = errors.New("localfs: inherited unsafe acl detected")
	errUnknownACL         = errors.New("localfs: unknown acl detected")
	errInvalidACLState    = errors.New("localfs: invalid acl state")
)

func isACLPolicyError(err error) bool {
	return errors.Is(err, errUnsafeACL) || errors.Is(err, errInheritedUnsafeACL) || errors.Is(err, errUnknownACL)
}

type linuxACLOperations struct {
	fgetxattr func(fd int, attr string, dest []byte) (int, error)
	geteuid   func() int
	fstat     func(fd int) (fileMetadata, error)
}

func defaultLinuxACLOperations() linuxACLOperations {
	return linuxACLOperations{
		fgetxattr: unix.Fgetxattr,
		geteuid:   unix.Geteuid,
		fstat:     platformFstat,
	}
}

type platformACLState struct {
	ops linuxACLOperations
}

func newPlatformACLState() platformACLState {
	return platformACLState{
		ops: defaultLinuxACLOperations(),
	}
}

type posixACLEntry struct {
	tag  uint16
	perm uint16
	id   uint32
}

func localACLAttr(attr string) (posixacl.Attr, bool) {
	switch attr {
	case posixACLAccessXattr:
		return posixacl.Access, true
	case posixACLDefaultXattr:
		return posixacl.Default, true
	default:
		return 0, false
	}
}

func (scoped *ScopedEntry) posixaclOps() posixacl.Ops {
	return posixacl.Ops{
		Fgetxattr: scoped.acl.ops.fgetxattr,
		Geteuid:   scoped.acl.ops.geteuid,
		Fstat: func(fd int) (uint32, error) {
			meta, err := scoped.acl.ops.fstat(fd)
			if err != nil {
				return 0, err
			}
			return meta.mode, nil
		},
	}
}

func localACLEntries(entries []posixacl.Entry) []posixACLEntry {
	converted := make([]posixACLEntry, len(entries))
	for index := range entries {
		converted[index] = posixACLEntry{
			tag:  uint16(entries[index].Tag),
			perm: entries[index].Perm,
			id:   entries[index].ID,
		}
	}
	return converted
}

func (scoped *ScopedEntry) readDescriptorXattr(ctx context.Context, fd int, attr string) ([]posixACLEntry, bool, error) {
	if scoped == nil || scoped.acl.ops.fgetxattr == nil {
		return nil, false, errInvalidACLState
	}
	aclAttr, ok := localACLAttr(attr)
	if !ok {
		return nil, false, errInvalidACLState
	}
	if err := checkContext(ctx); err != nil {
		return nil, false, err
	}
	entries, present, err := posixacl.Read(ctx, scoped.posixaclOps(), fd, aclAttr)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, false, localError(CodeCanceled, err)
		}
		if errors.Is(err, posixacl.ErrMalformed) {
			return nil, false, errUnknownACL
		}
		return nil, false, errors.Join(errUnknownACL, err)
	}
	if !present {
		return nil, false, nil
	}
	return localACLEntries(entries), true, nil
}

func parsePOSIXACL(data []byte) ([]posixACLEntry, error) {
	entries, err := posixacl.Parse(data)
	if err != nil {
		return nil, errUnknownACL
	}
	return localACLEntries(entries), nil
}

func classifyLinuxAccessACL(entries []posixACLEntry, isDir bool, mode uint32, processEUID uint32) error {
	expectedOwnerPerm := uint16((mode >> 6) & 0x07)
	expectedGroupPerm := uint16((mode >> 3) & 0x07)
	expectedOtherPerm := uint16(mode & 0x07)

	var (
		userObjEntry  *posixACLEntry
		groupObjEntry *posixACLEntry
		otherEntry    *posixACLEntry
		maskEntry     *posixACLEntry
		namedUsers    []posixACLEntry
		namedGroups   []posixACLEntry
	)
	for i := range entries {
		entry := &entries[i]
		switch entry.tag {
		case aclTagUserObj:
			userObjEntry = entry
		case aclTagGroupObj:
			groupObjEntry = entry
		case aclTagOther:
			otherEntry = entry
		case aclTagMask:
			maskEntry = entry
		case aclTagUser:
			namedUsers = append(namedUsers, *entry)
		case aclTagGroup:
			namedGroups = append(namedGroups, *entry)
		}
	}
	if userObjEntry == nil || groupObjEntry == nil || otherEntry == nil {
		return errUnknownACL
	}
	if userObjEntry.perm != expectedOwnerPerm || otherEntry.perm != expectedOtherPerm {
		return errUnknownACL
	}
	if maskEntry != nil {
		if maskEntry.perm != expectedGroupPerm {
			return errUnknownACL
		}
	} else {
		if groupObjEntry.perm != expectedGroupPerm {
			return errUnknownACL
		}
	}

	var mask uint16
	if maskEntry != nil {
		mask = maskEntry.perm
	} else {
		mask = groupObjEntry.perm
	}

	if !isDir && (userObjEntry.perm&aclPermExecute != 0) {
		return errUnsafeACL
	}

	for _, user := range namedUsers {
		effective := user.perm & mask
		if user.id == processEUID {
			if !isDir && (effective&aclPermExecute != 0) {
				return errUnsafeACL
			}
		} else {
			if effective != 0 {
				return errUnsafeACL
			}
		}
	}

	effectiveGroupObj := groupObjEntry.perm & mask
	if effectiveGroupObj != 0 {
		return errUnsafeACL
	}

	for _, group := range namedGroups {
		effective := group.perm & mask
		if effective != 0 {
			return errUnsafeACL
		}
	}

	if otherEntry.perm != 0 {
		return errUnsafeACL
	}

	return nil
}

func (scoped *ScopedEntry) checkLinuxDefaultACL(ctx context.Context, fd int) error {
	_, present, err := scoped.readDescriptorXattr(ctx, fd, posixACLDefaultXattr)
	if err != nil {
		return err
	}
	if present {
		return errInheritedUnsafeACL
	}
	return nil
}

func (scoped *ScopedEntry) checkRootACL(ctx context.Context, fd int) error {
	if scoped == nil || scoped.acl.ops.fstat == nil || scoped.acl.ops.fgetxattr == nil || scoped.acl.ops.geteuid == nil {
		return localError(CodeRootUnsafe, errInvalidACLState)
	}
	meta, err := scoped.acl.ops.fstat(fd)
	if err != nil {
		return localError(CodeRootUnsafe, err)
	}
	entries, present, err := scoped.readDescriptorXattr(ctx, fd, posixACLAccessXattr)
	if err != nil {
		if errorCode(err) == CodeCanceled {
			return err
		}
		if errors.Is(err, errInvalidACLState) {
			return localError(CodeRootUnsafe, errInvalidACLState)
		}
		return localError(CodeRootUnsafe, err)
	}
	processEUID := uint32(scoped.acl.ops.geteuid())
	if present {
		if err := classifyLinuxAccessACL(entries, true, meta.mode, processEUID); err != nil {
			return localError(CodeRootUnsafe, err)
		}
	}
	if err := scoped.checkLinuxDefaultACL(ctx, fd); err != nil {
		if errorCode(err) == CodeCanceled {
			return err
		}
		if errors.Is(err, errInvalidACLState) {
			return localError(CodeRootUnsafe, errInvalidACLState)
		}
		return localError(CodeRootUnsafe, err)
	}
	return nil
}

func (scoped *ScopedEntry) checkLockACL(ctx context.Context, fd int) error {
	return scoped.checkFileDescriptorACL(ctx, fd, CodeLockUnsafe)
}

func (scoped *ScopedEntry) checkTargetACL(ctx context.Context, fd int) error {
	return scoped.checkFileDescriptorACL(ctx, fd, CodeTargetUnsafe)
}

func (scoped *ScopedEntry) checkTemporaryACL(ctx context.Context, fd int) error {
	return scoped.checkFileDescriptorACL(ctx, fd, CodeTemporaryUnsafe)
}

func (scoped *ScopedEntry) checkFileDescriptorACL(ctx context.Context, fd int, code Code) error {
	if scoped == nil || scoped.acl.ops.fstat == nil || scoped.acl.ops.fgetxattr == nil || scoped.acl.ops.geteuid == nil {
		return localError(code, errInvalidACLState)
	}
	meta, err := scoped.acl.ops.fstat(fd)
	if err != nil {
		return localError(code, err)
	}
	entries, present, err := scoped.readDescriptorXattr(ctx, fd, posixACLAccessXattr)
	if err != nil {
		if errorCode(err) == CodeCanceled {
			return err
		}
		if errors.Is(err, errInvalidACLState) {
			return localError(code, errInvalidACLState)
		}
		return localError(code, err)
	}
	processEUID := uint32(scoped.acl.ops.geteuid())
	if present {
		if err := classifyLinuxAccessACL(entries, false, meta.mode, processEUID); err != nil {
			return localError(code, err)
		}
	}
	return nil
}

func (scoped *ScopedEntry) checkParentACL(ctx context.Context, fd int, meta fileMetadata) error {
	if err := fsperm.CheckPrivateAccess(ctx, scoped.posixaclOps(), fd, meta.mode); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return localError(CodeCanceled, err)
		}
		return localError(CodeParentUnsafe, err)
	}
	return nil
}
