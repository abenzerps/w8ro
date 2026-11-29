//go:build evidence && darwin && arm64

package aclprobe

// Retained under the evidence build tag for Darwin ACL test seams excluded from release binaries.

import (
	"context"
	"io"
	"strconv"
	"syscall"
)

// InspectDescriptor inspects the extended ACL on an open file descriptor.
// Synthetic compatibility wrapper: callers supply explicit expectedOwnerGUID and expectedUID;
// no child helper process is spawned. Real native identity resolution requires InspectDescriptorWithResolver.
func InspectDescriptor(fd int, expectedOwnerGUID [16]byte, expectedUID uint32) (ClassificationResult, error) {
	return inspectDescriptorWithHooks(fd, expectedOwnerGUID, expectedUID, nil)
}

func inspectDescriptorWithHooks(fd int, expectedOwnerGUID [16]byte, expectedUID uint32, hooks *nativeBridgeHooks) (ClassificationResult, error) {
	syntheticResolver := func(ctx context.Context, uid uint32) OwnerIdentity {
		return OwnerIdentity{
			State: IdentityResolved,
			GUID:  expectedOwnerGUID,
		}
	}
	return inspectDescriptorCoord(context.Background(), fd, expectedUID, syntheticResolver, hooks)
}

// parseFilesec validates and parses a kauth_filesec binary buffer using an explicit expected owner GUID.
// Synthetic compatibility wrapper: callers supply explicit expectedOwnerGUID; no child helper process is spawned.
func parseFilesec(buf []byte, isDir bool, expectedOwnerGUID [16]byte) (ClassificationResult, error) {
	return parseFilesecWithIdentity(buf, isDir, OwnerIdentity{
		State: IdentityResolved,
		GUID:  expectedOwnerGUID,
	})
}

// NativeLookupFunc translates a 32-bit user ID into a 16-byte UUID buffer.
type NativeLookupFunc func(uid uint32, uuidBuf *[16]byte) int

// DispatchInternalHelperWithLookup is the hookable implementation of DispatchInternalHelper
// for synthetic tests that verify command parsing and framing without invoking live mbr_uid_to_uuid.
func DispatchInternalHelperWithLookup(args []string, stdout, stderr io.Writer, lookup NativeLookupFunc) (int, bool) {
	if len(args) == 0 || args[0] != InternalHelperSubcommand {
		return 0, false
	}

	// 1. Exact argc verification (must be exact 2: subcommand + uid)
	if len(args) != 2 {
		if stderr != nil {
			_, _ = io.WriteString(stderr, "w8ro: invalid helper arguments\n")
		}
		return 2, true
	}

	// 2. Strict canonical uint32 parsing
	rawUID := args[1]
	if rawUID == "" {
		if stderr != nil {
			_, _ = io.WriteString(stderr, "w8ro: invalid helper arguments\n")
		}
		return 2, true
	}
	parsedUID, err := strconv.ParseUint(rawUID, 10, 32)
	if err != nil || strconv.FormatUint(parsedUID, 10) != rawUID {
		if stderr != nil {
			_, _ = io.WriteString(stderr, "w8ro: invalid helper arguments\n")
		}
		return 2, true
	}

	// 3. Exact process EUID match
	processEUID := uint32(syscall.Geteuid())
	if uint32(parsedUID) != processEUID {
		if stderr != nil {
			_, _ = io.WriteString(stderr, "w8ro: invalid helper arguments\n")
		}
		return 2, true
	}

	// 4. Injected lookup
	var uuidBuf [16]byte
	var rc int
	if lookup != nil {
		rc = lookup(processEUID, &uuidBuf)
	}

	if rc != 0 {
		if stderr != nil {
			_, _ = io.WriteString(stderr, "w8ro: native lookup failed\n")
		}
		if rc >= 1 && rc <= 127 {
			return 100 + rc, true
		}
		return 1, true
	}

	// 5. Output framing: exact 37 bytes (36-char lowercase UUID + '\n')
	if err := writeUUIDFrame(stdout, uuidBuf); err != nil {
		if stderr != nil {
			_, _ = io.WriteString(stderr, "w8ro: helper output write failed\n")
		}
		return 1, true
	}

	return 0, true
}
