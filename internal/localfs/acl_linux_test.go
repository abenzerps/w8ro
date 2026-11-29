//go:build linux

package localfs

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func makePOSIXACLPayload(entries []posixACLEntry) []byte {
	buf := new(bytes.Buffer)
	_ = binary.Write(buf, binary.LittleEndian, posixACLVersion)
	for _, entry := range entries {
		_ = binary.Write(buf, binary.LittleEndian, entry.tag)
		_ = binary.Write(buf, binary.LittleEndian, entry.perm)
		_ = binary.Write(buf, binary.LittleEndian, entry.id)
	}
	return buf.Bytes()
}

func TestParsePOSIXACL(t *testing.T) {
	t.Run("malformed short header", func(t *testing.T) {
		_, err := parsePOSIXACL([]byte{0x02, 0x00})
		if !errors.Is(err, errUnknownACL) {
			t.Fatalf("expected errUnknownACL, got: %v", err)
		}
	})

	t.Run("version mismatch", func(t *testing.T) {
		data := []byte{0x01, 0x00, 0x00, 0x00, 0x01, 0x00, 0x06, 0x00, 0xff, 0xff, 0xff, 0xff}
		_, err := parsePOSIXACL(data)
		if !errors.Is(err, errUnknownACL) {
			t.Fatalf("expected errUnknownACL, got: %v", err)
		}
	})

	t.Run("invalid byte length remainder", func(t *testing.T) {
		data := []byte{0x02, 0x00, 0x00, 0x00, 0x01, 0x00, 0x06}
		_, err := parsePOSIXACL(data)
		if !errors.Is(err, errUnknownACL) {
			t.Fatalf("expected errUnknownACL, got: %v", err)
		}
	})

	t.Run("less than 3 entries", func(t *testing.T) {
		entries := []posixACLEntry{
			{tag: aclTagUserObj, perm: 6, id: aclUndefinedID},
			{tag: aclTagGroupObj, perm: 0, id: aclUndefinedID},
		}
		_, err := parsePOSIXACL(makePOSIXACLPayload(entries))
		if !errors.Is(err, errUnknownACL) {
			t.Fatalf("expected errUnknownACL, got: %v", err)
		}
	})

	t.Run("more than 32 entries", func(t *testing.T) {
		entries := make([]posixACLEntry, 0, 33)
		entries = append(entries, posixACLEntry{tag: aclTagUserObj, perm: 6, id: aclUndefinedID})
		entries = append(entries, posixACLEntry{tag: aclTagGroupObj, perm: 0, id: aclUndefinedID})
		entries = append(entries, posixACLEntry{tag: aclTagOther, perm: 0, id: aclUndefinedID})
		entries = append(entries, posixACLEntry{tag: aclTagMask, perm: 0, id: aclUndefinedID})
		for i := uint32(100); i < 129; i++ {
			entries = append(entries, posixACLEntry{tag: aclTagUser, perm: 0, id: i})
		}
		if len(entries) != 33 {
			t.Fatalf("setup error: expected 33 entries, got %d", len(entries))
		}
		_, err := parsePOSIXACL(makePOSIXACLPayload(entries))
		if !errors.Is(err, errUnknownACL) {
			t.Fatalf("expected errUnknownACL, got: %v", err)
		}
	})

	t.Run("unknown tag", func(t *testing.T) {
		entries := []posixACLEntry{
			{tag: aclTagUserObj, perm: 6, id: aclUndefinedID},
			{tag: aclTagGroupObj, perm: 0, id: aclUndefinedID},
			{tag: aclTagOther, perm: 0, id: aclUndefinedID},
			{tag: 0x99, perm: 0, id: aclUndefinedID},
		}
		_, err := parsePOSIXACL(makePOSIXACLPayload(entries))
		if !errors.Is(err, errUnknownACL) {
			t.Fatalf("expected errUnknownACL, got: %v", err)
		}
	})

	t.Run("invalid permission bits", func(t *testing.T) {
		entries := []posixACLEntry{
			{tag: aclTagUserObj, perm: 0x08, id: aclUndefinedID},
			{tag: aclTagGroupObj, perm: 0, id: aclUndefinedID},
			{tag: aclTagOther, perm: 0, id: aclUndefinedID},
		}
		_, err := parsePOSIXACL(makePOSIXACLPayload(entries))
		if !errors.Is(err, errUnknownACL) {
			t.Fatalf("expected errUnknownACL, got: %v", err)
		}
	})

	t.Run("missing userObj", func(t *testing.T) {
		entries := []posixACLEntry{
			{tag: aclTagGroupObj, perm: 0, id: aclUndefinedID},
			{tag: aclTagOther, perm: 0, id: aclUndefinedID},
			{tag: aclTagMask, perm: 0, id: aclUndefinedID},
		}
		_, err := parsePOSIXACL(makePOSIXACLPayload(entries))
		if !errors.Is(err, errUnknownACL) {
			t.Fatalf("expected errUnknownACL, got: %v", err)
		}
	})

	t.Run("duplicate userObj", func(t *testing.T) {
		entries := []posixACLEntry{
			{tag: aclTagUserObj, perm: 6, id: aclUndefinedID},
			{tag: aclTagUserObj, perm: 6, id: aclUndefinedID},
			{tag: aclTagGroupObj, perm: 0, id: aclUndefinedID},
			{tag: aclTagOther, perm: 0, id: aclUndefinedID},
		}
		_, err := parsePOSIXACL(makePOSIXACLPayload(entries))
		if !errors.Is(err, errUnknownACL) {
			t.Fatalf("expected errUnknownACL, got: %v", err)
		}
	})

	t.Run("duplicate named user id", func(t *testing.T) {
		entries := []posixACLEntry{
			{tag: aclTagUserObj, perm: 6, id: aclUndefinedID},
			{tag: aclTagGroupObj, perm: 0, id: aclUndefinedID},
			{tag: aclTagOther, perm: 0, id: aclUndefinedID},
			{tag: aclTagMask, perm: 0, id: aclUndefinedID},
			{tag: aclTagUser, perm: 0, id: 1001},
			{tag: aclTagUser, perm: 0, id: 1001},
		}
		_, err := parsePOSIXACL(makePOSIXACLPayload(entries))
		if !errors.Is(err, errUnknownACL) {
			t.Fatalf("expected errUnknownACL, got: %v", err)
		}
	})

	t.Run("named user without mask", func(t *testing.T) {
		entries := []posixACLEntry{
			{tag: aclTagUserObj, perm: 6, id: aclUndefinedID},
			{tag: aclTagGroupObj, perm: 0, id: aclUndefinedID},
			{tag: aclTagOther, perm: 0, id: aclUndefinedID},
			{tag: aclTagUser, perm: 0, id: 1001},
		}
		_, err := parsePOSIXACL(makePOSIXACLPayload(entries))
		if !errors.Is(err, errUnknownACL) {
			t.Fatalf("expected errUnknownACL, got: %v", err)
		}
	})

	t.Run("valid minimal ACL", func(t *testing.T) {
		entries := []posixACLEntry{
			{tag: aclTagUserObj, perm: 6, id: aclUndefinedID},
			{tag: aclTagGroupObj, perm: 0, id: aclUndefinedID},
			{tag: aclTagOther, perm: 0, id: aclUndefinedID},
		}
		parsed, err := parsePOSIXACL(makePOSIXACLPayload(entries))
		if err != nil {
			t.Fatalf("expected nil err, got: %v", err)
		}
		if len(parsed) != 3 {
			t.Fatalf("expected 3 entries, got: %d", len(parsed))
		}
	})
}

func TestClassifyLinuxAccessACL(t *testing.T) {
	processEUID := uint32(1000)

	t.Run("mode mismatch with owner perm", func(t *testing.T) {
		entries := []posixACLEntry{
			{tag: aclTagUserObj, perm: 7, id: aclUndefinedID}, // mode 0600 expects perm 6
			{tag: aclTagGroupObj, perm: 0, id: aclUndefinedID},
			{tag: aclTagOther, perm: 0, id: aclUndefinedID},
		}
		err := classifyLinuxAccessACL(entries, false, 0o600, processEUID)
		if !errors.Is(err, errUnknownACL) {
			t.Fatalf("expected errUnknownACL, got: %v", err)
		}
	})

	t.Run("execute on non-dir file", func(t *testing.T) {
		entries := []posixACLEntry{
			{tag: aclTagUserObj, perm: 7, id: aclUndefinedID},
			{tag: aclTagGroupObj, perm: 0, id: aclUndefinedID},
			{tag: aclTagOther, perm: 0, id: aclUndefinedID},
		}
		err := classifyLinuxAccessACL(entries, false, 0o700, processEUID)
		if !errors.Is(err, errUnsafeACL) {
			t.Fatalf("expected errUnsafeACL, got: %v", err)
		}
	})

	t.Run("valid harmless directory 0700", func(t *testing.T) {
		entries := []posixACLEntry{
			{tag: aclTagUserObj, perm: 7, id: aclUndefinedID},
			{tag: aclTagGroupObj, perm: 0, id: aclUndefinedID},
			{tag: aclTagOther, perm: 0, id: aclUndefinedID},
		}
		err := classifyLinuxAccessACL(entries, true, 0o700, processEUID)
		if err != nil {
			t.Fatalf("expected nil err, got: %v", err)
		}
	})

	t.Run("valid harmless file 0600", func(t *testing.T) {
		entries := []posixACLEntry{
			{tag: aclTagUserObj, perm: 6, id: aclUndefinedID},
			{tag: aclTagGroupObj, perm: 0, id: aclUndefinedID},
			{tag: aclTagOther, perm: 0, id: aclUndefinedID},
		}
		err := classifyLinuxAccessACL(entries, false, 0o600, processEUID)
		if err != nil {
			t.Fatalf("expected nil err, got: %v", err)
		}
	})

	t.Run("foreign user effective read is unsafe", func(t *testing.T) {
		entries := []posixACLEntry{
			{tag: aclTagUserObj, perm: 6, id: aclUndefinedID},
			{tag: aclTagGroupObj, perm: 0, id: aclUndefinedID},
			{tag: aclTagOther, perm: 0, id: aclUndefinedID},
			{tag: aclTagMask, perm: 4, id: aclUndefinedID},
			{tag: aclTagUser, perm: 4, id: 1001},
		}
		err := classifyLinuxAccessACL(entries, false, 0o640, processEUID)
		if !errors.Is(err, errUnsafeACL) {
			t.Fatalf("expected errUnsafeACL, got: %v", err)
		}
	})

	t.Run("mask perm mismatch with mode group bits is unknown ACL", func(t *testing.T) {
		entries := []posixACLEntry{
			{tag: aclTagUserObj, perm: 6, id: aclUndefinedID},
			{tag: aclTagGroupObj, perm: 0, id: aclUndefinedID},
			{tag: aclTagOther, perm: 0, id: aclUndefinedID},
			{tag: aclTagMask, perm: 4, id: aclUndefinedID},
			{tag: aclTagUser, perm: 4, id: 1001},
		}
		err := classifyLinuxAccessACL(entries, false, 0o600, processEUID)
		if !errors.Is(err, errUnknownACL) {
			t.Fatalf("expected errUnknownACL for mask/mode mismatch, got: %v", err)
		}
	})

	t.Run("no mask group obj perm mismatch with mode group bits is unknown ACL", func(t *testing.T) {
		entries := []posixACLEntry{
			{tag: aclTagUserObj, perm: 6, id: aclUndefinedID},
			{tag: aclTagGroupObj, perm: 4, id: aclUndefinedID},
			{tag: aclTagOther, perm: 0, id: aclUndefinedID},
		}
		err := classifyLinuxAccessACL(entries, false, 0o600, processEUID)
		if !errors.Is(err, errUnknownACL) {
			t.Fatalf("expected errUnknownACL for groupObj/mode mismatch, got: %v", err)
		}
	})

	t.Run("foreign user effective-zero with mask 0 is harmless", func(t *testing.T) {
		entries := []posixACLEntry{
			{tag: aclTagUserObj, perm: 6, id: aclUndefinedID},
			{tag: aclTagGroupObj, perm: 0, id: aclUndefinedID},
			{tag: aclTagOther, perm: 0, id: aclUndefinedID},
			{tag: aclTagMask, perm: 0, id: aclUndefinedID},
			{tag: aclTagUser, perm: 4, id: 1001}, // 4 & 0 == 0
		}
		err := classifyLinuxAccessACL(entries, false, 0o600, processEUID)
		if err != nil {
			t.Fatalf("expected nil err (effective-zero harmless), got: %v", err)
		}
	})

	t.Run("foreign user with perm 0 and mask 7 is harmless", func(t *testing.T) {
		entries := []posixACLEntry{
			{tag: aclTagUserObj, perm: 6, id: aclUndefinedID},
			{tag: aclTagGroupObj, perm: 0, id: aclUndefinedID},
			{tag: aclTagOther, perm: 0, id: aclUndefinedID},
			{tag: aclTagMask, perm: 7, id: aclUndefinedID},
			{tag: aclTagUser, perm: 0, id: 1001}, // 0 & 7 == 0
		}
		err := classifyLinuxAccessACL(entries, false, 0o670, processEUID)
		if err != nil {
			t.Fatalf("expected nil err, got: %v", err)
		}
	})

	t.Run("group obj non-zero effective is unsafe", func(t *testing.T) {
		entries := []posixACLEntry{
			{tag: aclTagUserObj, perm: 6, id: aclUndefinedID},
			{tag: aclTagGroupObj, perm: 4, id: aclUndefinedID},
			{tag: aclTagOther, perm: 0, id: aclUndefinedID},
			{tag: aclTagMask, perm: 4, id: aclUndefinedID},
			{tag: aclTagUser, perm: 0, id: 1001},
		}
		err := classifyLinuxAccessACL(entries, false, 0o640, processEUID)
		if !errors.Is(err, errUnsafeACL) {
			t.Fatalf("expected errUnsafeACL, got: %v", err)
		}
	})

	t.Run("named group non-zero effective is unsafe", func(t *testing.T) {
		entries := []posixACLEntry{
			{tag: aclTagUserObj, perm: 6, id: aclUndefinedID},
			{tag: aclTagGroupObj, perm: 0, id: aclUndefinedID},
			{tag: aclTagOther, perm: 0, id: aclUndefinedID},
			{tag: aclTagMask, perm: 4, id: aclUndefinedID},
			{tag: aclTagGroup, perm: 4, id: 2001},
		}
		err := classifyLinuxAccessACL(entries, false, 0o640, processEUID)
		if !errors.Is(err, errUnsafeACL) {
			t.Fatalf("expected errUnsafeACL, got: %v", err)
		}
	})

	t.Run("other perm non-zero is unsafe", func(t *testing.T) {
		entries := []posixACLEntry{
			{tag: aclTagUserObj, perm: 6, id: aclUndefinedID},
			{tag: aclTagGroupObj, perm: 0, id: aclUndefinedID},
			{tag: aclTagOther, perm: 4, id: aclUndefinedID},
		}
		err := classifyLinuxAccessACL(entries, false, 0o604, processEUID)
		if !errors.Is(err, errUnsafeACL) {
			t.Fatalf("expected errUnsafeACL, got: %v", err)
		}
	})
}

func TestLinuxACLDescriptorChecksWithSeam(t *testing.T) {
	tempDir := t.TempDir()
	targetName, _ := NewEntryName("state.json")
	lockName, _ := NewEntryName("mutation.lock")
	scoped, err := NewScopedEntry(tempDir, targetName, lockName)
	if err != nil {
		t.Fatalf("NewScopedEntry: %v", err)
	}

	dummyFile := filepath.Join(tempDir, "test.file")
	if err := os.WriteFile(dummyFile, []byte("data"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	fd, err := unix.Open(dummyFile, unix.O_RDONLY, 0)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer unix.Close(fd)

	ctx := context.Background()

	t.Run("ERANGE yields errUnknownACL preserving unix.ERANGE", func(t *testing.T) {
		scoped.acl.ops = defaultLinuxACLOperations()
		scoped.acl.ops.fgetxattr = func(fd int, attr string, dest []byte) (int, error) {
			return -1, unix.ERANGE
		}
		err := scoped.checkTargetACL(ctx, fd)
		if !errors.Is(err, errUnknownACL) || !errors.Is(err, unix.ERANGE) || errorCode(err) != CodeTargetUnsafe {
			t.Fatalf("expected CodeTargetUnsafe wrapping errUnknownACL and unix.ERANGE, got: %v", err)
		}
	})

	t.Run("ENOTSUP yields errUnknownACL preserving unix.ENOTSUP", func(t *testing.T) {
		scoped.acl.ops = defaultLinuxACLOperations()
		scoped.acl.ops.fgetxattr = func(fd int, attr string, dest []byte) (int, error) {
			return -1, unix.ENOTSUP
		}
		err := scoped.checkTargetACL(ctx, fd)
		if !errors.Is(err, errUnknownACL) || !errors.Is(err, unix.ENOTSUP) || errorCode(err) != CodeTargetUnsafe {
			t.Fatalf("expected CodeTargetUnsafe wrapping errUnknownACL and unix.ENOTSUP, got: %v", err)
		}
	})

	t.Run("EIO yields errUnknownACL preserving unix.EIO", func(t *testing.T) {
		scoped.acl.ops = defaultLinuxACLOperations()
		scoped.acl.ops.fgetxattr = func(fd int, attr string, dest []byte) (int, error) {
			return -1, unix.EIO
		}
		err := scoped.checkTargetACL(ctx, fd)
		if !errors.Is(err, errUnknownACL) || !errors.Is(err, unix.EIO) || errorCode(err) != CodeTargetUnsafe {
			t.Fatalf("expected CodeTargetUnsafe wrapping errUnknownACL and unix.EIO, got: %v", err)
		}
	})

	t.Run("EINTR retry exhaustion yields errUnknownACL preserving unix.EINTR", func(t *testing.T) {
		scoped.acl.ops = defaultLinuxACLOperations()
		scoped.acl.ops.fgetxattr = func(fd int, attr string, dest []byte) (int, error) {
			return -1, unix.EINTR
		}
		err := scoped.checkTargetACL(ctx, fd)
		if !errors.Is(err, errUnknownACL) || !errors.Is(err, unix.EINTR) || errorCode(err) != CodeTargetUnsafe {
			t.Fatalf("expected CodeTargetUnsafe wrapping errUnknownACL and unix.EINTR, got: %v", err)
		}
	})

	t.Run("missing operation state yields errInvalidACLState", func(t *testing.T) {
		dummyDir := filepath.Join(tempDir, "ops.dir")
		_ = os.Mkdir(dummyDir, 0o700)
		dirFD, _ := unix.Open(dummyDir, unix.O_RDONLY|unix.O_DIRECTORY, 0)
		defer unix.Close(dirFD)

		// nil fstat
		scoped.acl.ops = defaultLinuxACLOperations()
		scoped.acl.ops.fstat = nil
		err := scoped.checkTargetACL(ctx, fd)
		if !errors.Is(err, errInvalidACLState) || errorCode(err) != CodeTargetUnsafe {
			t.Fatalf("expected CodeTargetUnsafe wrapping errInvalidACLState on nil fstat, got: %v", err)
		}
		err = scoped.checkRootACL(ctx, dirFD)
		if !errors.Is(err, errInvalidACLState) || errorCode(err) != CodeRootUnsafe {
			t.Fatalf("expected CodeRootUnsafe wrapping errInvalidACLState on nil fstat, got: %v", err)
		}

		// nil fgetxattr
		scoped.acl.ops = defaultLinuxACLOperations()
		scoped.acl.ops.fgetxattr = nil
		err = scoped.checkTargetACL(ctx, fd)
		if !errors.Is(err, errInvalidACLState) || errorCode(err) != CodeTargetUnsafe {
			t.Fatalf("expected CodeTargetUnsafe wrapping errInvalidACLState on nil fgetxattr, got: %v", err)
		}
		err = scoped.checkRootACL(ctx, dirFD)
		if !errors.Is(err, errInvalidACLState) || errorCode(err) != CodeRootUnsafe {
			t.Fatalf("expected CodeRootUnsafe wrapping errInvalidACLState on nil fgetxattr, got: %v", err)
		}

		// nil geteuid
		scoped.acl.ops = defaultLinuxACLOperations()
		scoped.acl.ops.geteuid = nil
		err = scoped.checkTargetACL(ctx, fd)
		if !errors.Is(err, errInvalidACLState) || errorCode(err) != CodeTargetUnsafe {
			t.Fatalf("expected CodeTargetUnsafe wrapping errInvalidACLState on nil geteuid, got: %v", err)
		}
		err = scoped.checkRootACL(ctx, dirFD)
		if !errors.Is(err, errInvalidACLState) || errorCode(err) != CodeRootUnsafe {
			t.Fatalf("expected CodeRootUnsafe wrapping errInvalidACLState on nil geteuid, got: %v", err)
		}
	})

	t.Run("root present default ACL yields CodeRootUnsafe", func(t *testing.T) {
		scoped.acl.ops = defaultLinuxACLOperations()
		scoped.acl.ops.fgetxattr = func(fd int, attr string, dest []byte) (int, error) {
			if attr == posixACLAccessXattr {
				return -1, unix.ENODATA // access harmless
			}
			if attr == posixACLDefaultXattr {
				// present default ACL
				copy(dest, makePOSIXACLPayload([]posixACLEntry{
					{tag: aclTagUserObj, perm: 7, id: aclUndefinedID},
					{tag: aclTagGroupObj, perm: 0, id: aclUndefinedID},
					{tag: aclTagOther, perm: 0, id: aclUndefinedID},
				}))
				return 28, nil
			}
			return -1, unix.ENODATA
		}
		dummyDir := filepath.Join(tempDir, "root.dir")
		_ = os.Mkdir(dummyDir, 0o700)
		dirFD, _ := unix.Open(dummyDir, unix.O_RDONLY|unix.O_DIRECTORY, 0)
		defer unix.Close(dirFD)

		err := scoped.checkRootACL(ctx, dirFD)
		if !errors.Is(err, errInheritedUnsafeACL) || errorCode(err) != CodeRootUnsafe {
			t.Fatalf("expected CodeRootUnsafe with cause errInheritedUnsafeACL, got: %v", err)
		}
	})
}

func TestRootACLCancellationPreservesCodeAndCause(t *testing.T) {
	for _, attr := range []string{posixACLAccessXattr, posixACLDefaultXattr} {
		t.Run(attr, func(t *testing.T) {
			scoped, _ := newTestScope(t, safeScratch(t))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			scoped.acl.ops = defaultLinuxACLOperations()
			scoped.acl.ops.fstat = func(int) (fileMetadata, error) {
				return fileMetadata{mode: unix.S_IFDIR | 0o700}, nil
			}
			calls := 0
			scoped.acl.ops.fgetxattr = func(_ int, name string, _ []byte) (int, error) {
				calls++
				if name == attr {
					cancel()
					return -1, unix.EINTR
				}
				return -1, unix.ENODATA
			}
			err := scoped.checkRootACL(ctx, -1)
			assertCode(t, err, CodeCanceled)
			if !errors.Is(err, context.Canceled) || calls == 0 {
				t.Fatalf("ACL cancellation lost cause or missed injected read: %v, calls=%d", err, calls)
			}
		})
	}
}

func TestACLReadErrorClassificationUnderCancellation(t *testing.T) {
	type path struct {
		name  string
		attr  string
		dir   bool
		check func(*ScopedEntry, context.Context, int) error
		code  Code
	}
	paths := []path{
		{name: "root-access", attr: posixACLAccessXattr, dir: true, check: (*ScopedEntry).checkRootACL, code: CodeRootUnsafe},
		{name: "root-default", attr: posixACLDefaultXattr, dir: true, check: (*ScopedEntry).checkRootACL, code: CodeRootUnsafe},
		{name: "lock", attr: posixACLAccessXattr, check: (*ScopedEntry).checkLockACL, code: CodeLockUnsafe},
		{name: "target", attr: posixACLAccessXattr, check: (*ScopedEntry).checkTargetACL, code: CodeTargetUnsafe},
		{name: "temporary", attr: posixACLAccessXattr, check: (*ScopedEntry).checkTemporaryACL, code: CodeTemporaryUnsafe},
	}
	type failure struct {
		name      string
		inject    func(cancel context.CancelFunc, dest []byte) (int, error)
		wantCode  Code
		wantCause error
		canceled  bool
	}
	failures := []failure{
		{
			name: "cancellation",
			inject: func(cancel context.CancelFunc, _ []byte) (int, error) {
				cancel()
				return -1, unix.EINTR
			},
			wantCode: CodeCanceled,
			canceled: true,
		},
		{
			name: "probe error while canceled",
			inject: func(cancel context.CancelFunc, _ []byte) (int, error) {
				cancel()
				return -1, unix.EIO
			},
			wantCause: unix.EIO,
		},
		{
			name: "unsupported while canceled",
			inject: func(cancel context.CancelFunc, _ []byte) (int, error) {
				cancel()
				return -1, unix.ERANGE
			},
			wantCause: unix.ERANGE,
		},
		{
			name: "malformed while canceled",
			inject: func(cancel context.CancelFunc, dest []byte) (int, error) {
				cancel()
				copy(dest, []byte{0x01, 0x00, 0x00, 0x00})
				return 4, nil
			},
		},
	}

	for _, target := range paths {
		t.Run(target.name, func(t *testing.T) {
			for _, failure := range failures {
				t.Run(failure.name, func(t *testing.T) {
					scoped, _ := newTestScope(t, safeScratch(t))
					ctx, cancel := context.WithCancel(context.Background())
					defer cancel()
					scoped.acl.ops = defaultLinuxACLOperations()
					mode := uint32(unix.S_IFREG | 0o600)
					if target.dir {
						mode = unix.S_IFDIR | 0o700
					}
					scoped.acl.ops.fstat = func(int) (fileMetadata, error) {
						return fileMetadata{mode: mode}, nil
					}
					calls := 0
					scoped.acl.ops.fgetxattr = func(_ int, name string, dest []byte) (int, error) {
						calls++
						if name != target.attr {
							return -1, unix.ENODATA
						}
						return failure.inject(cancel, dest)
					}

					err := target.check(scoped, ctx, -1)
					if calls == 0 {
						t.Fatal("injected ACL read was not reached")
					}
					wantCode := failure.wantCode
					if wantCode == "" {
						wantCode = target.code
					}
					if errorCode(err) != wantCode {
						t.Fatalf("error = %v, code = %q, want %q", err, errorCode(err), wantCode)
					}
					if failure.canceled {
						if !errors.Is(err, context.Canceled) {
							t.Fatalf("cancellation cause lost: %v", err)
						}
						return
					}
					if !errors.Is(err, errUnknownACL) {
						t.Fatalf("non-cancel ACL failure lost errUnknownACL: %v", err)
					}
					if failure.wantCause != nil && !errors.Is(err, failure.wantCause) {
						t.Fatalf("ACL failure lost cause %v: %v", failure.wantCause, err)
					}
					if errors.Is(err, context.Canceled) {
						t.Fatalf("non-cancel ACL failure classified as cancellation: %v", err)
					}
				})
			}
		})
	}
}

func FuzzParsePOSIXACL(f *testing.F) {
	seeds := [][]byte{
		makePOSIXACLPayload([]posixACLEntry{
			{tag: aclTagUserObj, perm: 6, id: aclUndefinedID},
			{tag: aclTagGroupObj, perm: 0, id: aclUndefinedID},
			{tag: aclTagOther, perm: 0, id: aclUndefinedID},
		}),
		makePOSIXACLPayload([]posixACLEntry{
			{tag: aclTagUserObj, perm: 6, id: aclUndefinedID},
			{tag: aclTagUser, perm: 4, id: 1000},
			{tag: aclTagGroupObj, perm: 0, id: aclUndefinedID},
			{tag: aclTagMask, perm: 4, id: aclUndefinedID},
			{tag: aclTagOther, perm: 0, id: aclUndefinedID},
		}),
		makePOSIXACLPayload([]posixACLEntry{
			{tag: aclTagUserObj, perm: 7, id: aclUndefinedID},
			{tag: aclTagGroupObj, perm: 0, id: aclUndefinedID},
			{tag: aclTagGroup, perm: 2, id: 2000},
			{tag: aclTagMask, perm: 2, id: aclUndefinedID},
			{tag: aclTagOther, perm: 0, id: aclUndefinedID},
		}),
		{},
		{0x02, 0x00},
		{0x01, 0x00, 0x00, 0x00},
		{0x02, 0x00, 0x00, 0x00, 0x01, 0x00, 0x06},
		bytes.Repeat([]byte{0xff}, 32),
		bytes.Repeat([]byte{0x00}, 28),
	}
	for _, seed := range seeds {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		entries, err := parsePOSIXACL(data)
		if err != nil {
			if !errors.Is(err, errUnknownACL) {
				t.Fatalf("expected errUnknownACL on parse error, got: %v", err)
			}
			return
		}
		if len(entries) < 3 || len(entries) > maxACLEntries {
			t.Fatalf("parsed entries count %d out of bounds", len(entries))
		}
		var userObj, groupObj, other int
		for _, e := range entries {
			if e.perm&^aclPermAll != 0 {
				t.Fatalf("invalid perm bits: %o", e.perm)
			}
			switch e.tag {
			case aclTagUserObj:
				userObj++
			case aclTagGroupObj:
				groupObj++
			case aclTagOther:
				other++
			}
		}
		if userObj != 1 || groupObj != 1 || other != 1 {
			t.Fatalf("missing required tags: userObj=%d, groupObj=%d, other=%d", userObj, groupObj, other)
		}
	})
}
