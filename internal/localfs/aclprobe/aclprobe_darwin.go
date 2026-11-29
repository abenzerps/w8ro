//go:build darwin && arm64

package aclprobe

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"runtime"
	"syscall"
	"time"
	"unsafe"
)

const (
	// ACL types and limits
	ACLTypeExtended    = 0x00000100
	MaxProbeBufferSize = 4096
	MaxEntries         = 128
	HeaderSize         = 44
	EntrySize          = 24

	// Kernel filesec constants
	KauthFilesecMagic = 0x012cc16d
	KauthFilesecNoACL = 0xffffffff
	KauthACLNoInherit = 1 << 17

	// Supported header flags mask: only KAUTH_ACL_NO_INHERIT is supported.
	SupportedHeaderMask = uint32(KauthACLNoInherit)

	// Valid ACE flags mask: bits 4..8 (ACL_ENTRY_INHERITED..ACL_ENTRY_ONLY_INHERIT)
	AceFlagInherited        = 1 << 4
	AceFlagFileInherit      = 1 << 5
	AceFlagDirectoryInherit = 1 << 6
	AceFlagLimitInherit     = 1 << 7
	AceFlagOnlyInherit      = 1 << 8
	ValidAceFlagsMask       = uint32(0x01f0)

	// Tag kinds (lower 4 bits of rawFlags)
	KauthAceKindMask = 0xf
	KauthAcePermit   = 1
	KauthAceDeny     = 2

	// Permission mask: exact named permissions in SDK <sys/acl.h>
	// Bits 1..13 (0x3FFE) and bit 20 (0x00100000) = 0x00103FFE
	ValidPermMask = uint32(0x00103ffe)

	// Owner allowlists (maximum acceptable rights for owner allow ACEs)
	OwnerFileAllowlist = uint32(0x00100fa6)
	OwnerDirAllowlist  = uint32(0x00101ffe)
)

var (
	ErrNotRegularOrDir    = errors.New("aclprobe: descriptor is not a regular file or directory")
	ErrUIDMismatch        = errors.New("aclprobe: file owner uid mismatch")
	ErrInvalidSize        = errors.New("aclprobe: acl size invalid or exceeds buffer limit")
	ErrBufferCopyFailed   = errors.New("aclprobe: acl copy ext failed or returned unexpected length")
	ErrTruncatedHeader    = errors.New("aclprobe: truncated filesec header")
	ErrInvalidMagic       = errors.New("aclprobe: invalid filesec magic")
	ErrUnsupportedHeader  = errors.New("aclprobe: unsupported filesec header flags")
	ErrMalformedFileSec   = errors.New("aclprobe: malformed filesec length or count mismatch")
	ErrMaxEntriesExceeded = errors.New("aclprobe: acl entry count exceeds maximum 128")
)

type RiskLevel string

const (
	RiskHarmless        RiskLevel = "harmless"
	RiskUnsafe          RiskLevel = "unsafe"
	RiskInheritedUnsafe RiskLevel = "inherited_unsafe"
	RiskUnknown         RiskLevel = "unknown"
)

type ClassificationResult struct {
	Risk        RiskLevel
	EntryCount  int
	HasACL      bool
	HeaderFlags uint32
	Details     string
}

func (r ClassificationResult) IsSafe() bool {
	return r.Risk == RiskHarmless
}

type nativeBridgeHooks struct {
	aclGetFdNp       func(fd int, aclType int) (uintptr, int)
	aclSize          func(acl uintptr) (int, int)
	aclCopyExtNative func(buf unsafe.Pointer, acl uintptr, size uintptr) (int, int)
	aclFree          func(acl uintptr) int
	onPinned         func(buf []byte, acl uintptr)
}

type identityResolverFn func(ctx context.Context, uid uint32) OwnerIdentity

// InspectDescriptorWithIdentity inspects the extended ACL on an open file descriptor.
// It derives the trusted expected UID directly from process syscall.Geteuid(),
// enforces the Fstat -> UID -> type precondition sequence, reads and structurally validates
// the extended ACL buffer, and only resolves the owner identity if at least one valid positive ALLOW
// ACE is present. The same read buffer is then classified against the resolved identity.
func InspectDescriptorWithIdentity(
	ctx context.Context,
	fd int,
	runner *HelperRunner,
	timeout, waitDelay time.Duration,
) (ClassificationResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	processEUID := uint32(syscall.Geteuid())
	resolver := func(c context.Context, uid uint32) OwnerIdentity {
		return ResolveOwnerIdentity(c, runner, uid, timeout, waitDelay)
	}
	return inspectDescriptorCoord(ctx, fd, processEUID, resolver, nil)
}

// InspectDescriptorWithResolver inspects the extended ACL on an open file descriptor
// using a caller-owned IdentityResolver that serializes executions and caches successful resolutions.
func InspectDescriptorWithResolver(
	ctx context.Context,
	fd int,
	resolver *IdentityResolver,
	timeout, waitDelay time.Duration,
) (ClassificationResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	processEUID := uint32(syscall.Geteuid())
	resolverFn := func(c context.Context, uid uint32) OwnerIdentity {
		if resolver == nil {
			return OwnerIdentity{State: IdentityFailed, Err: fmt.Errorf("%w: nil resolver", ErrInvalidConfig)}
		}
		return resolver.ResolveOwnerIdentity(c, uid, timeout, waitDelay)
	}
	return inspectDescriptorCoord(ctx, fd, processEUID, resolverFn, nil)
}

func inspectDescriptorCoord(
	ctx context.Context,
	fd int,
	expectedUID uint32,
	resolverFn identityResolverFn,
	hooks *nativeBridgeHooks,
) (ClassificationResult, error) {
	var stat syscall.Stat_t
	if err := syscall.Fstat(fd, &stat); err != nil {
		return ClassificationResult{Risk: RiskUnsafe, Details: "fstat_failed"}, fmt.Errorf("aclprobe: fstat failed: %w", err)
	}

	if stat.Uid != expectedUID {
		return ClassificationResult{Risk: RiskUnsafe, Details: "file_owner_uid_mismatch"}, ErrUIDMismatch
	}

	fileType := stat.Mode & syscall.S_IFMT
	if fileType != syscall.S_IFREG && fileType != syscall.S_IFDIR {
		return ClassificationResult{Risk: RiskUnsafe, Details: "unsupported_file_type"}, ErrNotRegularOrDir
	}
	isDir := (fileType == syscall.S_IFDIR)

	getFdFn := aclGetFdNp
	if hooks != nil && hooks.aclGetFdNp != nil {
		getFdFn = hooks.aclGetFdNp
	}
	freeFn := aclFree
	if hooks != nil && hooks.aclFree != nil {
		freeFn = hooks.aclFree
	}
	sizeFn := aclSize
	if hooks != nil && hooks.aclSize != nil {
		sizeFn = hooks.aclSize
	}
	copyFn := aclCopyExtNative
	if hooks != nil && hooks.aclCopyExtNative != nil {
		copyFn = hooks.aclCopyExtNative
	}

	acl, errNo := getFdFn(fd, ACLTypeExtended)
	if acl == 0 {
		if errNo == int(syscall.ENOENT) {
			return ClassificationResult{
				Risk:        RiskHarmless,
				HasACL:      false,
				EntryCount:  0,
				HeaderFlags: 0,
				Details:     "no_acl_attribute",
			}, nil
		}
		if errNo == 0 {
			return ClassificationResult{Risk: RiskUnsafe, Details: "retrieval_failed"}, fmt.Errorf("aclprobe: acl_get_fd_np returned NULL with errno 0")
		}
		return ClassificationResult{Risk: RiskUnsafe, Details: "retrieval_failed"}, fmt.Errorf("aclprobe: acl_get_fd_np failed: %w", syscall.Errno(errNo))
	}
	defer freeFn(acl)

	size, sizeErr := sizeFn(acl)
	if sizeErr != 0 {
		return ClassificationResult{Risk: RiskUnsafe, Details: "invalid_acl_size"}, fmt.Errorf("%w: %w", ErrInvalidSize, syscall.Errno(sizeErr))
	}
	if size <= 0 || size > MaxProbeBufferSize {
		return ClassificationResult{Risk: RiskUnsafe, Details: "invalid_acl_size"}, ErrInvalidSize
	}

	buf := make([]byte, size)
	var pinner runtime.Pinner
	pinner.Pin(&buf[0])
	defer pinner.Unpin()

	if hooks != nil && hooks.onPinned != nil {
		hooks.onPinned(buf, acl)
	}

	n, copyErr := copyFn(unsafe.Pointer(&buf[0]), acl, uintptr(size))
	if copyErr != 0 {
		return ClassificationResult{Risk: RiskUnsafe, Details: "copy_ext_failed"}, fmt.Errorf("%w: %w", ErrBufferCopyFailed, syscall.Errno(copyErr))
	}
	if n != size {
		return ClassificationResult{Risk: RiskUnsafe, Details: "copy_ext_failed"}, ErrBufferCopyFailed
	}

	entryCount, flags, hasUnknown, hasPositiveAllow, details, scanErr := scanFilesec(buf)
	if scanErr != nil {
		return ClassificationResult{
			Risk:        RiskUnknown,
			HeaderFlags: flags,
			Details:     details,
		}, scanErr
	}

	if entryCount == 0 {
		return ClassificationResult{
			Risk:        RiskHarmless,
			HasACL:      false,
			EntryCount:  0,
			HeaderFlags: flags,
			Details:     details,
		}, nil
	}

	if hasUnknown {
		return ClassificationResult{
			Risk:        RiskUnknown,
			HasACL:      true,
			EntryCount:  int(entryCount),
			HeaderFlags: flags,
			Details:     "unknown_tag_flag_or_permission",
		}, nil
	}

	if !hasPositiveAllow {
		return ClassificationResult{
			Risk:        RiskHarmless,
			HasACL:      true,
			EntryCount:  int(entryCount),
			HeaderFlags: flags,
			Details:     "harmless_acl",
		}, nil
	}

	var identity OwnerIdentity
	if resolverFn != nil {
		identity = resolverFn(ctx, expectedUID)
	} else {
		identity = OwnerIdentity{State: IdentityFailed, Err: ErrInvalidIdentityState}
	}

	return parseFilesecWithIdentity(buf, isDir, identity)
}

func scanFilesec(buf []byte) (entryCount uint32, flags uint32, hasUnknown bool, hasPositiveAllow bool, details string, err error) {
	if len(buf) < HeaderSize {
		return 0, 0, false, false, "truncated_header", ErrTruncatedHeader
	}

	magic := binary.LittleEndian.Uint32(buf[0:4])
	if magic != KauthFilesecMagic {
		return 0, 0, false, false, "invalid_magic", ErrInvalidMagic
	}

	entryCount = binary.LittleEndian.Uint32(buf[36:40])
	flags = binary.LittleEndian.Uint32(buf[40:44])

	// Header flags check MUST happen before NOACL check.
	// Any unsupported header flag (such as DEFER_INHERIT) is fail-closed.
	if (flags & ^SupportedHeaderMask) != 0 {
		return 0, flags, false, false, "unsupported_header_flags", ErrUnsupportedHeader
	}

	// Check KAUTH_FILESEC_NOACL
	if entryCount == KauthFilesecNoACL {
		if len(buf) != HeaderSize {
			return 0, flags, false, false, "malformed_noacl_length", ErrMalformedFileSec
		}
		return 0, flags, false, false, "no_acl", nil
	}

	if entryCount > MaxEntries {
		return entryCount, flags, false, false, "max_entries_exceeded", ErrMaxEntriesExceeded
	}

	expectedLen := HeaderSize + int(entryCount)*EntrySize
	if len(buf) != expectedLen {
		return entryCount, flags, false, false, "length_mismatch", ErrMalformedFileSec
	}

	if entryCount == 0 {
		return 0, flags, false, false, "empty_acl", nil
	}

	for i := 0; i < int(entryCount); i++ {
		offset := HeaderSize + i*EntrySize
		rawFlags := binary.LittleEndian.Uint32(buf[offset+16 : offset+20])
		rights := binary.LittleEndian.Uint32(buf[offset+20 : offset+24])

		tag := rawFlags & KauthAceKindMask
		entryFlags := rawFlags & ^uint32(KauthAceKindMask)

		// 1. Structural checks
		if tag != KauthAcePermit && tag != KauthAceDeny {
			hasUnknown = true
			continue
		}
		if (entryFlags & ^ValidAceFlagsMask) != 0 {
			hasUnknown = true
			continue
		}
		if (rights & ^ValidPermMask) != 0 {
			hasUnknown = true
			continue
		}

		if tag == KauthAcePermit && rights != 0 {
			hasPositiveAllow = true
		}
	}

	return entryCount, flags, hasUnknown, hasPositiveAllow, "", nil
}

// parseFilesecWithIdentity validates and parses a kauth_filesec binary buffer in native arm64 Little Endian layout.
// It enforces full structural validation before evaluating semantic risks.
// Only exact IdentityResolved state allows matching against identity.GUID.
func parseFilesecWithIdentity(buf []byte, isDir bool, identity OwnerIdentity) (ClassificationResult, error) {
	entryCount, flags, hasUnknown, hasPositiveAllow, details, scanErr := scanFilesec(buf)
	if scanErr != nil {
		return ClassificationResult{
			Risk:        RiskUnknown,
			HeaderFlags: flags,
			Details:     details,
		}, scanErr
	}

	if entryCount == 0 {
		return ClassificationResult{
			Risk:        RiskHarmless,
			HasACL:      false,
			EntryCount:  0,
			HeaderFlags: flags,
			Details:     details,
		}, nil
	}

	// Structural invalidity takes highest precedence over all semantic checks
	if hasUnknown {
		return ClassificationResult{
			Risk:        RiskUnknown,
			HasACL:      true,
			EntryCount:  int(entryCount),
			HeaderFlags: flags,
			Details:     "unknown_tag_flag_or_permission",
		}, nil
	}

	// If no positive ALLOW rules exist (only valid DENY and/or zero-rights ALLOW),
	// the ACL is completely harmless regardless of identity resolution state.
	if !hasPositiveAllow {
		return ClassificationResult{
			Risk:        RiskHarmless,
			HasACL:      true,
			EntryCount:  int(entryCount),
			HeaderFlags: flags,
			Details:     "harmless_acl",
		}, nil
	}

	res := ClassificationResult{
		HasACL:      true,
		EntryCount:  int(entryCount),
		HeaderFlags: flags,
	}

	// Positive ALLOW exists: Fail-closed if identity is not strictly IdentityResolved
	if identity.State != IdentityResolved {
		hasExplicit := false
		for i := 0; i < int(entryCount); i++ {
			offset := HeaderSize + i*EntrySize
			rawFlags := binary.LittleEndian.Uint32(buf[offset+16 : offset+20])
			rights := binary.LittleEndian.Uint32(buf[offset+20 : offset+24])
			tag := rawFlags & KauthAceKindMask
			entryFlags := rawFlags & ^uint32(KauthAceKindMask)

			if tag == KauthAcePermit && rights != 0 {
				if (entryFlags & AceFlagInherited) == 0 {
					hasExplicit = true
					break
				}
			}
		}

		if hasExplicit {
			res.Risk = RiskUnsafe
			res.Details = "unresolved_identity_positive_allow"
		} else {
			res.Risk = RiskInheritedUnsafe
			res.Details = "unresolved_identity_inherited_allow"
		}

		cause := identity.Err
		if cause == nil {
			cause = ErrInvalidIdentityState
		}
		return res, fmt.Errorf("%w: %w", ErrUnresolvedOwnerIdentity, cause)
	}

	// identity.State == IdentityResolved: verify against identity.GUID
	hasUnsafe := false
	hasInheritedUnsafe := false

	for i := 0; i < int(entryCount); i++ {
		offset := HeaderSize + i*EntrySize
		applicableGUID := buf[offset : offset+16]
		rawFlags := binary.LittleEndian.Uint32(buf[offset+16 : offset+20])
		rights := binary.LittleEndian.Uint32(buf[offset+20 : offset+24])

		tag := rawFlags & KauthAceKindMask
		entryFlags := rawFlags & ^uint32(KauthAceKindMask)

		if tag == KauthAceDeny || rights == 0 {
			continue
		}

		isInherited := (entryFlags & AceFlagInherited) != 0
		isOwner := bytes.Equal(applicableGUID, identity.GUID[:])

		if isOwner {
			if isDir {
				if (rights & ^OwnerDirAllowlist) != 0 {
					hasUnsafe = true
				}
			} else {
				if (rights & ^OwnerFileAllowlist) != 0 {
					hasUnsafe = true
				}
			}
		} else {
			if isInherited {
				hasInheritedUnsafe = true
			} else {
				hasUnsafe = true
			}
		}
	}

	if hasUnsafe {
		res.Risk = RiskUnsafe
		res.Details = "unsafe_allow_rule"
	} else if hasInheritedUnsafe {
		res.Risk = RiskInheritedUnsafe
		res.Details = "inherited_foreign_allow_rule"
	} else {
		res.Risk = RiskHarmless
		res.Details = "harmless_acl"
	}

	return res, nil
}
