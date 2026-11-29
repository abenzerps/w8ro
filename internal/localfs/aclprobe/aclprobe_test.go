//go:build evidence && darwin && arm64

package aclprobe

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

var (
	testOwnerGUID = [16]byte{
		0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08,
		0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f, 0x10,
	}
	testForeignGUID = [16]byte{
		0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff, 0x11, 0x22,
		0x33, 0x44, 0x55, 0x66, 0x77, 0x88, 0x99, 0x00,
	}
)

func requireAPFS(t *testing.T, path string) {
	t.Helper()
	var stfs syscall.Statfs_t
	if err := syscall.Statfs(path, &stfs); err != nil {
		t.Fatalf("statfs failed on %s: %v", path, err)
	}
	var nameBuf []byte
	for _, c := range stfs.Fstypename {
		if c == 0 {
			break
		}
		nameBuf = append(nameBuf, byte(c))
	}
	fsType := string(nameBuf)
	if fsType != "apfs" {
		t.Fatalf("test environment filesystem at %s is not apfs (got %s); skip is forbidden", path, fsType)
	}
}

type testEntrySpec struct {
	tag   int32
	guid  [16]byte
	flags uint32
	mask  uint64
}

// buildNativeACL creates a native acl_t from specs using test-only Libc setter wrappers.
// Immediate deferred cleanup ensures that if any step fails, acl is freed.
// Caller owns the returned acl_t handle on success and must call aclFree(acl).
func buildNativeACL(t *testing.T, entries []testEntrySpec) uintptr {
	t.Helper()
	count := len(entries)
	if count == 0 {
		count = 1 // Libc acl_init minimum count
	}
	acl, err := aclInit(count)
	if acl == 0 || err != 0 {
		t.Fatalf("acl_init failed: acl=%x, errno=%d", acl, err)
	}

	success := false
	defer func() {
		if !success {
			aclFree(acl)
		}
	}()

	for _, spec := range entries {
		func() {
			var entry uintptr
			var pinner runtime.Pinner
			pinner.Pin(&acl)
			pinner.Pin(&entry)
			pinner.Pin(&spec.guid)
			defer pinner.Unpin()

			res, cErr := aclCreateEntry(unsafe.Pointer(&acl), unsafe.Pointer(&entry))
			if res != 0 || cErr != 0 {
				t.Fatalf("acl_create_entry failed: res=%d, errno=%d", res, cErr)
			}

			if resTag, tagErr := aclSetTagType(entry, spec.tag); resTag != 0 || tagErr != 0 {
				t.Fatalf("acl_set_tag_type failed: res=%d, errno=%d", resTag, tagErr)
			}

			if resQual, qualErr := aclSetQualifier(entry, unsafe.Pointer(&spec.guid)); resQual != 0 || qualErr != 0 {
				t.Fatalf("acl_set_qualifier failed: res=%d, errno=%d", resQual, qualErr)
			}

			if spec.flags != 0 {
				var flagset uintptr
				var flagPinner runtime.Pinner
				flagPinner.Pin(&flagset)
				defer flagPinner.Unpin()

				if resFlagset, fsErr := aclGetFlagsetNp(entry, unsafe.Pointer(&flagset)); resFlagset != 0 || fsErr != 0 {
					t.Fatalf("acl_get_flagset_np failed: res=%d, errno=%d", resFlagset, fsErr)
				}
				if resAdd, addErr := aclAddFlagNp(flagset, spec.flags); resAdd != 0 || addErr != 0 {
					t.Fatalf("acl_add_flag_np failed: res=%d, errno=%d", resAdd, addErr)
				}
			}

			if spec.mask != 0 {
				if resPerm, permErr := aclSetPermsetMaskNp(entry, spec.mask); resPerm != 0 || permErr != 0 {
					t.Fatalf("acl_set_permset_mask_np failed: res=%d, errno=%d", resPerm, permErr)
				}
			}
		}()
	}

	success = true
	return acl
}

type InvariantStatSnapshot struct {
	Dev       int32
	Ino       uint64
	Mode      uint16
	Nlink     uint16
	Uid       uint32
	Gid       uint32
	Size      int64
	MtimeSec  int64
	MtimeNsec int64
	CtimeSec  int64
	CtimeNsec int64
	Flags     uint32
}

func captureStatSnapshot(t *testing.T, fd int) InvariantStatSnapshot {
	t.Helper()
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		t.Fatalf("fstat failed: %v", err)
	}
	return InvariantStatSnapshot{
		Dev:       st.Dev,
		Ino:       st.Ino,
		Mode:      st.Mode,
		Nlink:     st.Nlink,
		Uid:       st.Uid,
		Gid:       st.Gid,
		Size:      st.Size,
		MtimeSec:  st.Mtimespec.Sec,
		MtimeNsec: st.Mtimespec.Nsec,
		CtimeSec:  st.Ctimespec.Sec,
		CtimeNsec: st.Ctimespec.Nsec,
		Flags:     st.Flags,
	}
}

func captureRawNativeACL(t *testing.T, fd int) []byte {
	t.Helper()
	acl, errNo := aclGetFdNp(fd, ACLTypeExtended)
	if acl == 0 {
		if errNo == int(syscall.ENOENT) {
			return nil
		}
		t.Fatalf("acl_get_fd_np failed: errno=%d", errNo)
	}
	defer aclFree(acl)

	size, errSize := aclSize(acl)
	if errSize != 0 || size <= 0 || size > MaxProbeBufferSize {
		t.Fatalf("acl_size failed: size=%d, errno=%d", size, errSize)
	}

	buf := make([]byte, size)
	var pinner runtime.Pinner
	pinner.Pin(&buf[0])
	defer pinner.Unpin()

	n, errCopy := aclCopyExtNative(unsafe.Pointer(&buf[0]), acl, uintptr(size))
	if errCopy != 0 || n != size {
		t.Fatalf("acl_copy_ext_native failed: n=%d, errno=%d", n, errCopy)
	}
	return buf
}

// TestDirectBridgeWrappers verifies error reporting of raw bridge wrappers.
func TestDirectBridgeWrappers(t *testing.T) {
	// aclGetFdNp with invalid fd
	if ptr, err := aclGetFdNp(-1, ACLTypeExtended); ptr != 0 || err == 0 {
		t.Fatalf("expected aclGetFdNp(-1) to return 0 and non-zero errno, got ptr=%x, err=%d", ptr, err)
	}

	// aclGetFdNp with invalid type
	tmpFile, err := os.CreateTemp("", "bridge_test")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(tmpFile.Name())
	defer tmpFile.Close()

	if ptr, err := aclGetFdNp(int(tmpFile.Fd()), 0x9999); ptr != 0 || err != int(syscall.EINVAL) {
		t.Fatalf("expected aclGetFdNp with invalid type to return EINVAL, got ptr=%x, err=%d", ptr, err)
	}

	// aclInit with negative count
	if ptr, err := aclInit(-1); ptr != 0 || err == 0 {
		t.Fatalf("expected aclInit(-1) to return 0 and error, got ptr=%x, err=%d", ptr, err)
	}

	// aclSize with null pointer
	if sz, err := aclSize(0); sz != -1 || err != int(syscall.EINVAL) {
		t.Fatalf("expected aclSize(0) to return -1, EINVAL, got sz=%d, err=%d", sz, err)
	}

	// aclCopyExtNative with null pointer
	if n, err := aclCopyExtNative(nil, 0, 0); n != -1 || err != int(syscall.EINVAL) {
		t.Fatalf("expected aclCopyExtNative(nil, 0, 0) to return -1, EINVAL, got n=%d, err=%d", n, err)
	}
}

// TestReaderRegression_ErrorPaths tests InspectDescriptor error branches and native cause preservation
// using call-specific hooks without any package-global mutations.
func TestReaderRegression_ErrorPaths(t *testing.T) {
	tmpDir := t.TempDir()
	requireAPFS(t, tmpDir)
	currentUID := uint32(os.Getuid())

	f, err := os.OpenFile(filepath.Join(tmpDir, "reader_err.txt"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	fd := int(f.Fd())

	// 1. Fstat error with invalid fd: returns RiskUnsafe and wraps EBADF
	res, err := InspectDescriptor(-1, testOwnerGUID, currentUID)
	if err == nil || !errors.Is(err, syscall.EBADF) || res.Risk != RiskUnsafe || res.IsSafe() {
		t.Fatalf("expected syscall.EBADF and RiskUnsafe for invalid fd, got res=%+v, err=%v", res, err)
	}

	// 2. UID mismatch error: returns RiskUnsafe and ErrUIDMismatch
	res, err = InspectDescriptor(fd, testOwnerGUID, currentUID+9999)
	if !errors.Is(err, ErrUIDMismatch) || res.Risk != RiskUnsafe || res.IsSafe() {
		t.Fatalf("expected ErrUIDMismatch and RiskUnsafe, got res=%+v, err=%v", res, err)
	}

	// 3. Unsupported file type (FIFO pipe): returns RiskUnsafe and ErrNotRegularOrDir
	fifoPath := filepath.Join(tmpDir, "reader_err.fifo")
	if err := syscall.Mkfifo(fifoPath, 0600); err != nil {
		t.Fatalf("mkfifo failed: %v", err)
	}
	fifoFd, err := syscall.Open(fifoPath, syscall.O_RDWR|syscall.O_NONBLOCK, 0)
	if err != nil {
		t.Fatalf("open fifo failed: %v", err)
	}
	defer syscall.Close(fifoFd)
	res, err = InspectDescriptor(fifoFd, testOwnerGUID, currentUID)
	if !errors.Is(err, ErrNotRegularOrDir) || res.Risk != RiskUnsafe || res.IsSafe() {
		t.Fatalf("expected ErrNotRegularOrDir and RiskUnsafe, got res=%+v, err=%v", res, err)
	}

	// 4. NULL/0 retrieval error (acl == 0 and errno == 0): MUST NOT be treated as harmless
	res, err = inspectDescriptorWithHooks(fd, testOwnerGUID, currentUID, &nativeBridgeHooks{
		aclGetFdNp: func(fd int, aclType int) (uintptr, int) {
			return 0, 0 // NULL + errno 0
		},
	})
	if err == nil || res.Risk != RiskUnsafe || res.IsSafe() {
		t.Fatalf("expected error and RiskUnsafe when acl_get_fd_np returns NULL + errno=0, got res=%+v, err=%v", res, err)
	}

	// 5. Retrieval error with non-ENOENT errno (EIO): preserves native cause
	res, err = inspectDescriptorWithHooks(fd, testOwnerGUID, currentUID, &nativeBridgeHooks{
		aclGetFdNp: func(fd int, aclType int) (uintptr, int) {
			return 0, int(syscall.EIO)
		},
	})
	if !errors.Is(err, syscall.EIO) || res.Risk != RiskUnsafe || res.IsSafe() {
		t.Fatalf("expected errors.Is syscall.EIO and RiskUnsafe, got res=%+v, err=%v", res, err)
	}

	// 6. Retrieval error with non-ENOENT errno (EPERM): preserves native cause
	res, err = inspectDescriptorWithHooks(fd, testOwnerGUID, currentUID, &nativeBridgeHooks{
		aclGetFdNp: func(fd int, aclType int) (uintptr, int) {
			return 0, int(syscall.EPERM)
		},
	})
	if !errors.Is(err, syscall.EPERM) || res.Risk != RiskUnsafe || res.IsSafe() {
		t.Fatalf("expected errors.Is syscall.EPERM and RiskUnsafe, got res=%+v, err=%v", res, err)
	}

	// Create a real ACL on f so default size/copy calls can function if invoked
	realACL := buildNativeACL(t, []testEntrySpec{
		{
			tag:   KauthAcePermit,
			guid:  testOwnerGUID,
			flags: 0,
			mask:  uint64(OwnerFileAllowlist),
		},
	})
	defer aclFree(realACL)
	if res, setErr := aclSetFdNp(fd, realACL, ACLTypeExtended); res != 0 || setErr != 0 {
		t.Fatalf("aclSetFdNp failed: %d, %d", res, setErr)
	}

	// 7. Invalid size error with native errno: preserves ErrInvalidSize and syscall.EINVAL
	res, err = inspectDescriptorWithHooks(fd, testOwnerGUID, currentUID, &nativeBridgeHooks{
		aclSize: func(acl uintptr) (int, int) {
			return -1, int(syscall.EINVAL)
		},
	})
	if !errors.Is(err, ErrInvalidSize) || !errors.Is(err, syscall.EINVAL) || res.Risk != RiskUnsafe || res.IsSafe() {
		t.Fatalf("expected errors.Is ErrInvalidSize & EINVAL and RiskUnsafe, got res=%+v, err=%v", res, err)
	}

	// 8. Invalid size error: size <= 0 (without native errno)
	res, err = inspectDescriptorWithHooks(fd, testOwnerGUID, currentUID, &nativeBridgeHooks{
		aclSize: func(acl uintptr) (int, int) {
			return 0, 0
		},
	})
	if !errors.Is(err, ErrInvalidSize) || res.Risk != RiskUnsafe || res.IsSafe() {
		t.Fatalf("expected ErrInvalidSize and RiskUnsafe for size=0, got res=%+v, err=%v", res, err)
	}

	// 9. Invalid size error: size > MaxProbeBufferSize
	res, err = inspectDescriptorWithHooks(fd, testOwnerGUID, currentUID, &nativeBridgeHooks{
		aclSize: func(acl uintptr) (int, int) {
			return MaxProbeBufferSize + 1, 0
		},
	})
	if !errors.Is(err, ErrInvalidSize) || res.Risk != RiskUnsafe || res.IsSafe() {
		t.Fatalf("expected ErrInvalidSize and RiskUnsafe for size > MaxProbeBufferSize, got res=%+v, err=%v", res, err)
	}

	// 10. Copy failure with native errno (EIO): preserves ErrBufferCopyFailed and syscall.EIO
	res, err = inspectDescriptorWithHooks(fd, testOwnerGUID, currentUID, &nativeBridgeHooks{
		aclCopyExtNative: func(buf unsafe.Pointer, acl uintptr, size uintptr) (int, int) {
			return -1, int(syscall.EIO)
		},
	})
	if !errors.Is(err, ErrBufferCopyFailed) || !errors.Is(err, syscall.EIO) || res.Risk != RiskUnsafe || res.IsSafe() {
		t.Fatalf("expected ErrBufferCopyFailed & EIO and RiskUnsafe, got res=%+v, err=%v", res, err)
	}

	// 11. Copy failure with length mismatch (n != size, errno = 0): returns ErrBufferCopyFailed
	res, err = inspectDescriptorWithHooks(fd, testOwnerGUID, currentUID, &nativeBridgeHooks{
		aclCopyExtNative: func(buf unsafe.Pointer, acl uintptr, size uintptr) (int, int) {
			return int(size) - 1, 0
		},
	})
	if !errors.Is(err, ErrBufferCopyFailed) || res.Risk != RiskUnsafe || res.IsSafe() {
		t.Fatalf("expected ErrBufferCopyFailed and RiskUnsafe for length mismatch, got res=%+v, err=%v", res, err)
	}
}

// TestInspectDescriptor_APFS_NativeInheritance_Owner directly asserts on native child ACL fields:
// verifies entrycount, permit tag, owner GUID, ACL_ENTRY_INHERITED bit, and rights.
func TestInspectDescriptor_APFS_NativeInheritance_Owner(t *testing.T) {
	tmpDir := t.TempDir()
	requireAPFS(t, tmpDir)

	parentDir := filepath.Join(tmpDir, "parent_owner")
	if err := os.Mkdir(parentDir, 0700); err != nil {
		t.Fatalf("mkdir failed: %v", err)
	}

	parentFile, err := os.OpenFile(parentDir, syscall.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		t.Fatalf("open parentDir failed: %v", err)
	}
	defer parentFile.Close()

	acl := buildNativeACL(t, []testEntrySpec{
		{
			tag:   KauthAcePermit,
			guid:  testOwnerGUID,
			flags: AceFlagFileInherit | AceFlagDirectoryInherit,
			mask:  uint64(OwnerFileAllowlist),
		},
	})
	defer aclFree(acl)

	if res, setErr := aclSetFdNp(int(parentFile.Fd()), acl, ACLTypeExtended); res != 0 || setErr != 0 {
		t.Fatalf("acl_set_fd_np on parentDir failed: res=%d, errno=%d", res, setErr)
	}

	childPath := filepath.Join(parentDir, "child_file.txt")
	childFile, err := os.OpenFile(childPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatalf("create child file failed: %v", err)
	}
	defer childFile.Close()

	childFD := int(childFile.Fd())

	// 1. Direct native verification of child's inherited descriptor
	childRawACL := captureRawNativeACL(t, childFD)
	if len(childRawACL) != HeaderSize+EntrySize {
		t.Fatalf("expected child raw ACL length %d, got %d", HeaderSize+EntrySize, len(childRawACL))
	}
	childCount := binary.LittleEndian.Uint32(childRawACL[36:40])
	if childCount != 1 {
		t.Fatalf("expected 1 child ACE, got %d", childCount)
	}
	childGUID := childRawACL[44:60]
	if !bytes.Equal(childGUID, testOwnerGUID[:]) {
		t.Fatalf("expected child ACE qualifier to be testOwnerGUID, got %x", childGUID)
	}
	childRawFlags := binary.LittleEndian.Uint32(childRawACL[60:64])
	childTag := childRawFlags & KauthAceKindMask
	childEntryFlags := childRawFlags & ^uint32(KauthAceKindMask)
	if childTag != KauthAcePermit {
		t.Fatalf("expected child ACE tag to be KauthAcePermit (1), got %d", childTag)
	}
	if (childEntryFlags & AceFlagInherited) == 0 {
		t.Fatalf("expected child ACE to have AceFlagInherited (0x0010) set by APFS kernel, got flags 0x%08x", childEntryFlags)
	}
	childRights := binary.LittleEndian.Uint32(childRawACL[64:68])
	if childRights != OwnerFileAllowlist {
		t.Fatalf("expected child ACE rights to match OwnerFileAllowlist (0x%08x), got 0x%08x", OwnerFileAllowlist, childRights)
	}

	// 2. High-level reader inspection
	currentUID := uint32(os.Getuid())
	result, inspErr := InspectDescriptor(childFD, testOwnerGUID, currentUID)
	if inspErr != nil {
		t.Fatalf("InspectDescriptor failed: %v", inspErr)
	}
	if !result.HasACL || result.Risk != RiskHarmless || !result.IsSafe() {
		t.Fatalf("unexpected InspectDescriptor result: %+v", result)
	}
}

// TestInspectDescriptor_APFS_NativeInheritance_Foreign proves that foreign inherited ACE is rejected.
func TestInspectDescriptor_APFS_NativeInheritance_Foreign(t *testing.T) {
	tmpDir := t.TempDir()
	requireAPFS(t, tmpDir)

	parentDir := filepath.Join(tmpDir, "parent_foreign")
	if err := os.Mkdir(parentDir, 0700); err != nil {
		t.Fatalf("mkdir failed: %v", err)
	}

	parentFile, err := os.OpenFile(parentDir, syscall.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		t.Fatalf("open parentDir failed: %v", err)
	}
	defer parentFile.Close()

	acl := buildNativeACL(t, []testEntrySpec{
		{
			tag:   KauthAcePermit,
			guid:  testForeignGUID,
			flags: AceFlagFileInherit | AceFlagDirectoryInherit,
			mask:  uint64(OwnerFileAllowlist),
		},
	})
	defer aclFree(acl)

	if res, setErr := aclSetFdNp(int(parentFile.Fd()), acl, ACLTypeExtended); res != 0 || setErr != 0 {
		t.Fatalf("acl_set_fd_np on parentDir failed: res=%d, errno=%d", res, setErr)
	}

	childPath := filepath.Join(parentDir, "child_file.txt")
	childFile, err := os.OpenFile(childPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatalf("create child file failed: %v", err)
	}
	defer childFile.Close()

	currentUID := uint32(os.Getuid())
	result, inspErr := InspectDescriptor(int(childFile.Fd()), testOwnerGUID, currentUID)
	if inspErr != nil {
		t.Fatalf("InspectDescriptor returned error: %v", inspErr)
	}

	if !result.HasACL || result.Risk != RiskInheritedUnsafe || result.IsSafe() {
		t.Fatalf("expected RiskInheritedUnsafe for foreign inherited ACL, got: %+v", result)
	}
}

// TestInspectDescriptor_Directory_Classification tests directory descriptor classification.
func TestInspectDescriptor_Directory_Classification(t *testing.T) {
	tmpDir := t.TempDir()
	requireAPFS(t, tmpDir)
	currentUID := uint32(os.Getuid())

	dirPath := filepath.Join(tmpDir, "test_dir")
	if err := os.Mkdir(dirPath, 0700); err != nil {
		t.Fatal(err)
	}
	dirFile, err := os.OpenFile(dirPath, syscall.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer dirFile.Close()

	// 1. Directory with OwnerDirAllowlist -> RiskHarmless
	aclValid := buildNativeACL(t, []testEntrySpec{
		{
			tag:   KauthAcePermit,
			guid:  testOwnerGUID,
			flags: 0,
			mask:  uint64(OwnerDirAllowlist),
		},
	})
	defer aclFree(aclValid)
	if res, setErr := aclSetFdNp(int(dirFile.Fd()), aclValid, ACLTypeExtended); res != 0 || setErr != 0 {
		t.Fatalf("aclSetFdNp dir failed: %d, %d", res, setErr)
	}

	resValid, err := InspectDescriptor(int(dirFile.Fd()), testOwnerGUID, currentUID)
	if err != nil || resValid.Risk != RiskHarmless || !resValid.IsSafe() {
		t.Fatalf("expected harmless directory ACL, got res=%+v, err=%v", resValid, err)
	}

	// 2. Directory with permission outside OwnerDirAllowlist (e.g. bit 13 CHANGE_OWNER) -> RiskUnsafe
	aclExceed := buildNativeACL(t, []testEntrySpec{
		{
			tag:   KauthAcePermit,
			guid:  testOwnerGUID,
			flags: 0,
			mask:  uint64(OwnerDirAllowlist | (1 << 13)), // bit 13 is CHANGE_OWNER
		},
	})
	defer aclFree(aclExceed)
	if res, setErr := aclSetFdNp(int(dirFile.Fd()), aclExceed, ACLTypeExtended); res != 0 || setErr != 0 {
		t.Fatalf("aclSetFdNp dir failed: %d, %d", res, setErr)
	}

	resExceed, err := InspectDescriptor(int(dirFile.Fd()), testOwnerGUID, currentUID)
	if err != nil || resExceed.Risk != RiskUnsafe || resExceed.IsSafe() {
		t.Fatalf("expected unsafe directory ACL exceeding allowlist, got res=%+v, err=%v", resExceed, err)
	}
}

// TestInspectDescriptor_WrongUID_And_WrongType tests rejection of wrong UID and unsupported file types.
func TestInspectDescriptor_WrongUID_And_WrongType(t *testing.T) {
	tmpDir := t.TempDir()
	requireAPFS(t, tmpDir)
	currentUID := uint32(os.Getuid())

	f, err := os.OpenFile(filepath.Join(tmpDir, "f_uid.txt"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	// 1. Wrong UID
	resUID, errUID := InspectDescriptor(int(f.Fd()), testOwnerGUID, currentUID+9999)
	if errUID != ErrUIDMismatch || resUID.Risk != RiskUnsafe {
		t.Fatalf("expected ErrUIDMismatch and RiskUnsafe, got res=%+v, err=%v", resUID, errUID)
	}

	// 2. Unsupported file type: FIFO pipe
	fifoPath := filepath.Join(tmpDir, "test.fifo")
	if err := syscall.Mkfifo(fifoPath, 0600); err != nil {
		t.Fatalf("mkfifo failed: %v", err)
	}
	fifoFd, err := syscall.Open(fifoPath, syscall.O_RDWR|syscall.O_NONBLOCK, 0)
	if err != nil {
		t.Fatalf("open fifo failed: %v", err)
	}
	defer syscall.Close(fifoFd)

	resType, errType := InspectDescriptor(fifoFd, testOwnerGUID, currentUID)
	if errType != ErrNotRegularOrDir || resType.Risk != RiskUnsafe {
		t.Fatalf("expected ErrNotRegularOrDir and RiskUnsafe for FIFO, got res=%+v, err=%v", resType, errType)
	}
}

// TestInspectDescriptor_HarmlessDeny verifies that structurally valid DENY rules are harmless
// for both owner GUID and foreign GUID, on both regular files and directories.
func TestInspectDescriptor_HarmlessDeny(t *testing.T) {
	tmpDir := t.TempDir()
	requireAPFS(t, tmpDir)
	currentUID := uint32(os.Getuid())

	// 1. Regular file with Owner GUID DENY
	fOwner, err := os.OpenFile(filepath.Join(tmpDir, "deny_file_owner.txt"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer fOwner.Close()

	aclFileOwner := buildNativeACL(t, []testEntrySpec{
		{
			tag:   KauthAceDeny,
			guid:  testOwnerGUID,
			flags: 0,
			mask:  uint64(OwnerFileAllowlist),
		},
	})
	defer aclFree(aclFileOwner)
	if res, setErr := aclSetFdNp(int(fOwner.Fd()), aclFileOwner, ACLTypeExtended); res != 0 || setErr != 0 {
		t.Fatalf("aclSetFdNp deny_file_owner failed: %d, %d", res, setErr)
	}

	resFileOwner, err := InspectDescriptor(int(fOwner.Fd()), testOwnerGUID, currentUID)
	if err != nil || !resFileOwner.HasACL || resFileOwner.Risk != RiskHarmless || !resFileOwner.IsSafe() {
		t.Fatalf("expected harmless for file owner deny rule, got res=%+v, err=%v", resFileOwner, err)
	}

	// 2. Regular file with Foreign GUID DENY
	fForeign, err := os.OpenFile(filepath.Join(tmpDir, "deny_file_foreign.txt"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer fForeign.Close()

	aclFileForeign := buildNativeACL(t, []testEntrySpec{
		{
			tag:   KauthAceDeny,
			guid:  testForeignGUID,
			flags: 0,
			mask:  uint64(OwnerFileAllowlist),
		},
	})
	defer aclFree(aclFileForeign)
	if res, setErr := aclSetFdNp(int(fForeign.Fd()), aclFileForeign, ACLTypeExtended); res != 0 || setErr != 0 {
		t.Fatalf("aclSetFdNp deny_file_foreign failed: %d, %d", res, setErr)
	}

	resFileForeign, err := InspectDescriptor(int(fForeign.Fd()), testOwnerGUID, currentUID)
	if err != nil || !resFileForeign.HasACL || resFileForeign.Risk != RiskHarmless || !resFileForeign.IsSafe() {
		t.Fatalf("expected harmless for file foreign deny rule, got res=%+v, err=%v", resFileForeign, err)
	}

	// 3. Directory with Owner GUID DENY
	dirOwnerPath := filepath.Join(tmpDir, "deny_dir_owner")
	if err := os.Mkdir(dirOwnerPath, 0700); err != nil {
		t.Fatal(err)
	}
	dOwner, err := os.OpenFile(dirOwnerPath, syscall.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer dOwner.Close()

	aclDirOwner := buildNativeACL(t, []testEntrySpec{
		{
			tag:   KauthAceDeny,
			guid:  testOwnerGUID,
			flags: 0,
			mask:  uint64(OwnerDirAllowlist),
		},
	})
	defer aclFree(aclDirOwner)
	if res, setErr := aclSetFdNp(int(dOwner.Fd()), aclDirOwner, ACLTypeExtended); res != 0 || setErr != 0 {
		t.Fatalf("aclSetFdNp deny_dir_owner failed: %d, %d", res, setErr)
	}

	resDirOwner, err := InspectDescriptor(int(dOwner.Fd()), testOwnerGUID, currentUID)
	if err != nil || !resDirOwner.HasACL || resDirOwner.Risk != RiskHarmless || !resDirOwner.IsSafe() {
		t.Fatalf("expected harmless for directory owner deny rule, got res=%+v, err=%v", resDirOwner, err)
	}

	// 4. Directory with Foreign GUID DENY
	dirForeignPath := filepath.Join(tmpDir, "deny_dir_foreign")
	if err := os.Mkdir(dirForeignPath, 0700); err != nil {
		t.Fatal(err)
	}
	dForeign, err := os.OpenFile(dirForeignPath, syscall.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer dForeign.Close()

	aclDirForeign := buildNativeACL(t, []testEntrySpec{
		{
			tag:   KauthAceDeny,
			guid:  testForeignGUID,
			flags: 0,
			mask:  uint64(OwnerDirAllowlist),
		},
	})
	defer aclFree(aclDirForeign)
	if res, setErr := aclSetFdNp(int(dForeign.Fd()), aclDirForeign, ACLTypeExtended); res != 0 || setErr != 0 {
		t.Fatalf("aclSetFdNp deny_dir_foreign failed: %d, %d", res, setErr)
	}

	resDirForeign, err := InspectDescriptor(int(dForeign.Fd()), testOwnerGUID, currentUID)
	if err != nil || !resDirForeign.HasACL || resDirForeign.Risk != RiskHarmless || !resDirForeign.IsSafe() {
		t.Fatalf("expected harmless for directory foreign deny rule, got res=%+v, err=%v", resDirForeign, err)
	}
}

// TestInspectDescriptor_0_1_128_Entries tests boundary entries count: 0, 1, and 128 entries.
func TestInspectDescriptor_0_1_128_Entries(t *testing.T) {
	tmpDir := t.TempDir()
	requireAPFS(t, tmpDir)
	currentUID := uint32(os.Getuid())

	// 0 entries (file created without any extended ACL)
	f0, err := os.OpenFile(filepath.Join(tmpDir, "f0.txt"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatalf("open f0 failed: %v", err)
	}
	defer f0.Close()

	res0, err0 := InspectDescriptor(int(f0.Fd()), testOwnerGUID, currentUID)
	if err0 != nil {
		t.Fatalf("InspectDescriptor on f0 failed: %v", err0)
	}
	if res0.HasACL || res0.EntryCount != 0 || res0.Risk != RiskHarmless {
		t.Fatalf("unexpected res0: %+v", res0)
	}

	// 1 entry (1 owner allow entry)
	f1, err := os.OpenFile(filepath.Join(tmpDir, "f1.txt"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatalf("open f1 failed: %v", err)
	}
	defer f1.Close()

	acl1 := buildNativeACL(t, []testEntrySpec{
		{
			tag:   KauthAcePermit,
			guid:  testOwnerGUID,
			flags: 0,
			mask:  uint64(OwnerFileAllowlist),
		},
	})
	defer aclFree(acl1)

	if res, setErr := aclSetFdNp(int(f1.Fd()), acl1, ACLTypeExtended); res != 0 || setErr != 0 {
		t.Fatalf("acl_set_fd_np f1 failed: res=%d, errno=%d", res, setErr)
	}

	res1, err1 := InspectDescriptor(int(f1.Fd()), testOwnerGUID, currentUID)
	if err1 != nil {
		t.Fatalf("InspectDescriptor on f1 failed: %v", err1)
	}
	if !res1.HasACL || res1.EntryCount != 1 || res1.Risk != RiskHarmless {
		t.Fatalf("unexpected res1: %+v", res1)
	}

	// 128 entries (maximum allowed entries)
	f128, err := os.OpenFile(filepath.Join(tmpDir, "f128.txt"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatalf("open f128 failed: %v", err)
	}
	defer f128.Close()

	specs128 := make([]testEntrySpec, MaxEntries)
	for i := 0; i < MaxEntries; i++ {
		specs128[i] = testEntrySpec{
			tag:   KauthAcePermit,
			guid:  testOwnerGUID,
			flags: 0,
			mask:  uint64(OwnerFileAllowlist),
		}
	}
	acl128 := buildNativeACL(t, specs128)
	defer aclFree(acl128)

	if res, setErr := aclSetFdNp(int(f128.Fd()), acl128, ACLTypeExtended); res != 0 || setErr != 0 {
		t.Fatalf("acl_set_fd_np f128 failed: res=%d, errno=%d", res, setErr)
	}

	res128, err128 := InspectDescriptor(int(f128.Fd()), testOwnerGUID, currentUID)
	if err128 != nil {
		t.Fatalf("InspectDescriptor on f128 failed: %v", err128)
	}
	if !res128.HasACL || res128.EntryCount != 128 || res128.Risk != RiskHarmless {
		t.Fatalf("unexpected res128: %+v", res128)
	}
}

// TestInspectDescriptor_MetadataAndACLInvariance verifies invariance on regular files (with sentinel content and offset),
// directories, and unsafe rejected files.
func TestInspectDescriptor_MetadataAndACLInvariance(t *testing.T) {
	tmpDir := t.TempDir()
	requireAPFS(t, tmpDir)
	currentUID := uint32(os.Getuid())

	sentinelPayload := []byte("SENTINEL_INVARIANCE_PAYLOAD_9876543210_XYZ")

	// 1. Regular file with sentinel data and non-zero seek offset
	filePath := filepath.Join(tmpDir, "file_invariance.txt")
	if err := os.WriteFile(filePath, sentinelPayload, 0600); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(filePath, os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	aclFile := buildNativeACL(t, []testEntrySpec{
		{
			tag:   KauthAcePermit,
			guid:  testOwnerGUID,
			flags: 0,
			mask:  uint64(OwnerFileAllowlist),
		},
	})
	defer aclFree(aclFile)
	if res, setErr := aclSetFdNp(int(f.Fd()), aclFile, ACLTypeExtended); res != 0 || setErr != 0 {
		t.Fatalf("aclSetFdNp failed: %d, %d", res, setErr)
	}

	// Seek to non-zero offset
	seekOffsetBefore, err := f.Seek(12, io.SeekStart)
	if err != nil || seekOffsetBefore != 12 {
		t.Fatalf("seek failed: %v, offset=%d", err, seekOffsetBefore)
	}

	statPreFile := captureStatSnapshot(t, int(f.Fd()))
	aclPreFile := captureRawNativeACL(t, int(f.Fd()))

	resFile, err := InspectDescriptor(int(f.Fd()), testOwnerGUID, currentUID)
	if err != nil || !resFile.IsSafe() {
		t.Fatalf("InspectDescriptor on file failed: res=%+v, err=%v", resFile, err)
	}

	seekOffsetAfter, err := f.Seek(0, io.SeekCurrent)
	if err != nil || seekOffsetAfter != 12 {
		t.Fatalf("descriptor seek offset changed: before=12, after=%d", seekOffsetAfter)
	}

	// Verify content unaltered
	readBack, err := os.ReadFile(filePath)
	if err != nil || !bytes.Equal(readBack, sentinelPayload) {
		t.Fatalf("file content changed during InspectDescriptor")
	}

	statPostFile := captureStatSnapshot(t, int(f.Fd()))
	aclPostFile := captureRawNativeACL(t, int(f.Fd()))
	if statPreFile != statPostFile {
		t.Fatalf("file stat changed:\nPRE:  %+v\nPOST: %+v", statPreFile, statPostFile)
	}
	if !bytes.Equal(aclPreFile, aclPostFile) {
		t.Fatalf("file native ACL changed")
	}

	// 2. Directory descriptor invariance
	dirPath := filepath.Join(tmpDir, "dir_invariance")
	if err := os.Mkdir(dirPath, 0700); err != nil {
		t.Fatal(err)
	}
	d, err := os.OpenFile(dirPath, syscall.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	aclDir := buildNativeACL(t, []testEntrySpec{
		{
			tag:   KauthAcePermit,
			guid:  testOwnerGUID,
			flags: 0,
			mask:  uint64(OwnerDirAllowlist),
		},
	})
	defer aclFree(aclDir)
	if res, setErr := aclSetFdNp(int(d.Fd()), aclDir, ACLTypeExtended); res != 0 || setErr != 0 {
		t.Fatalf("aclSetFdNp dir failed: %d, %d", res, setErr)
	}

	statPreDir := captureStatSnapshot(t, int(d.Fd()))
	aclPreDir := captureRawNativeACL(t, int(d.Fd()))

	resDir, err := InspectDescriptor(int(d.Fd()), testOwnerGUID, currentUID)
	if err != nil || !resDir.IsSafe() {
		t.Fatalf("InspectDescriptor dir failed: res=%+v, err=%v", resDir, err)
	}

	statPostDir := captureStatSnapshot(t, int(d.Fd()))
	aclPostDir := captureRawNativeACL(t, int(d.Fd()))
	if statPreDir != statPostDir {
		t.Fatalf("dir stat changed:\nPRE:  %+v\nPOST: %+v", statPreDir, statPostDir)
	}
	if !bytes.Equal(aclPreDir, aclPostDir) {
		t.Fatalf("dir native ACL changed")
	}

	// 3. Unsafe rejection invariance: verify stat, content, seek offset, and ACL are unchanged even when descriptor is unsafe
	unsafePath := filepath.Join(tmpDir, "unsafe_invariance.txt")
	if err := os.WriteFile(unsafePath, sentinelPayload, 0600); err != nil {
		t.Fatal(err)
	}
	u, err := os.OpenFile(unsafePath, os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer u.Close()

	aclUnsafe := buildNativeACL(t, []testEntrySpec{
		{
			tag:   KauthAcePermit,
			guid:  testForeignGUID, // Foreign allow -> Unsafe
			flags: 0,
			mask:  uint64(OwnerFileAllowlist),
		},
	})
	defer aclFree(aclUnsafe)
	if res, setErr := aclSetFdNp(int(u.Fd()), aclUnsafe, ACLTypeExtended); res != 0 || setErr != 0 {
		t.Fatalf("aclSetFdNp unsafe failed: %d, %d", res, setErr)
	}

	seekOffsetBeforeUnsafe, err := u.Seek(16, io.SeekStart)
	if err != nil || seekOffsetBeforeUnsafe != 16 {
		t.Fatalf("seek unsafe failed: %v, offset=%d", err, seekOffsetBeforeUnsafe)
	}

	statPreUnsafe := captureStatSnapshot(t, int(u.Fd()))
	aclPreUnsafe := captureRawNativeACL(t, int(u.Fd()))

	resUnsafe, _ := InspectDescriptor(int(u.Fd()), testOwnerGUID, currentUID)
	if resUnsafe.Risk != RiskUnsafe || resUnsafe.IsSafe() {
		t.Fatalf("expected RiskUnsafe, got %+v", resUnsafe)
	}

	seekOffsetAfterUnsafe, err := u.Seek(0, io.SeekCurrent)
	if err != nil || seekOffsetAfterUnsafe != 16 {
		t.Fatalf("unsafe descriptor seek offset changed: before=16, after=%d", seekOffsetAfterUnsafe)
	}

	readBackUnsafe, err := os.ReadFile(unsafePath)
	if err != nil || !bytes.Equal(readBackUnsafe, sentinelPayload) {
		t.Fatalf("unsafe file content changed during InspectDescriptor")
	}

	statPostUnsafe := captureStatSnapshot(t, int(u.Fd()))
	aclPostUnsafe := captureRawNativeACL(t, int(u.Fd()))
	if statPreUnsafe != statPostUnsafe {
		t.Fatalf("unsafe file stat changed:\nPRE:  %+v\nPOST: %+v", statPreUnsafe, statPostUnsafe)
	}
	if !bytes.Equal(aclPreUnsafe, aclPostUnsafe) {
		t.Fatalf("unsafe file native ACL changed")
	}
}

// Independent test-local oracles derived directly from Apple POSIX.1e <sys/acl.h> specifications.
// These do not reference any package constants.
var (
	independentOracleValidBits = map[int]bool{
		1:  true, // ACL_READ_DATA / ACL_LIST_DIRECTORY
		2:  true, // ACL_WRITE_DATA / ACL_ADD_FILE
		3:  true, // ACL_EXECUTE / ACL_SEARCH
		4:  true, // ACL_DELETE
		5:  true, // ACL_APPEND_DATA / ACL_ADD_SUBDIRECTORY
		6:  true, // ACL_DELETE_CHILD
		7:  true, // ACL_READ_ATTRIBUTES
		8:  true, // ACL_WRITE_ATTRIBUTES
		9:  true, // ACL_READ_EXTATTRIBUTES
		10: true, // ACL_WRITE_EXTATTRIBUTES
		11: true, // ACL_READ_SECURITY
		12: true, // ACL_WRITE_SECURITY
		13: true, // ACL_CHANGE_OWNER
		20: true, // ACL_SYNCHRONIZE
	}

	independentOracleFileAllowlistBits = map[int]bool{
		1:  true, // READ_DATA
		2:  true, // WRITE_DATA
		5:  true, // APPEND_DATA
		7:  true, // READ_ATTRIBUTES
		8:  true, // WRITE_ATTRIBUTES
		9:  true, // READ_EXTATTRIBUTES
		10: true, // WRITE_EXTATTRIBUTES
		11: true, // READ_SECURITY
		20: true, // SYNCHRONIZE
	}

	independentOracleDirAllowlistBits = map[int]bool{
		1:  true, // LIST_DIRECTORY
		2:  true, // ADD_FILE
		3:  true, // SEARCH
		4:  true, // DELETE
		5:  true, // ADD_SUBDIRECTORY
		6:  true, // DELETE_CHILD
		7:  true, // READ_ATTRIBUTES
		8:  true, // WRITE_ATTRIBUTES
		9:  true, // READ_EXTATTRIBUTES
		10: true, // WRITE_EXTATTRIBUTES
		11: true, // READ_SECURITY
		12: true, // WRITE_SECURITY
		20: true, // SYNCHRONIZE
	}
)

// TestPermissionBits_PositiveNegativeMatrix tests each of the 32 bits against independent oracles,
// validating structural validity, regular file allowlist, and directory allowlist.
func TestPermissionBits_PositiveNegativeMatrix(t *testing.T) {
	for bit := 0; bit < 32; bit++ {
		perm := uint32(1 << bit)
		buf := make([]byte, HeaderSize+EntrySize)
		binary.LittleEndian.PutUint32(buf[0:4], KauthFilesecMagic)
		binary.LittleEndian.PutUint32(buf[36:40], 1)
		binary.LittleEndian.PutUint32(buf[40:44], 0)
		copy(buf[44:60], testOwnerGUID[:])
		binary.LittleEndian.PutUint32(buf[60:64], KauthAcePermit)
		binary.LittleEndian.PutUint32(buf[64:68], perm)

		isValid := independentOracleValidBits[bit]

		// 1. Structural validity check (both file and dir)
		resFile, errFile := parseFilesec(buf, false, testOwnerGUID)
		if isValid {
			if resFile.Risk == RiskUnknown || errFile != nil {
				t.Fatalf("bit %d (0x%08x) is expected valid by independent oracle but classified as unknown: %+v, err=%v", bit, perm, resFile, errFile)
			}
		} else {
			if resFile.Risk != RiskUnknown {
				t.Fatalf("bit %d (0x%08x) is expected invalid by independent oracle but was NOT classified as unknown: %+v", bit, perm, resFile)
			}
		}

		// 2. Regular file owner allowlist check
		if isValid {
			isFileAllowed := independentOracleFileAllowlistBits[bit]
			if isFileAllowed {
				if resFile.Risk != RiskHarmless {
					t.Fatalf("bit %d (0x%08x) should be harmless on regular file, got risk=%s", bit, perm, resFile.Risk)
				}
			} else {
				if resFile.Risk != RiskUnsafe {
					t.Fatalf("bit %d (0x%08x) should be unsafe on regular file, got risk=%s", bit, perm, resFile.Risk)
				}
			}
		}

		// 3. Directory owner allowlist check
		resDir, _ := parseFilesec(buf, true, testOwnerGUID)
		if isValid {
			isDirAllowed := independentOracleDirAllowlistBits[bit]
			if isDirAllowed {
				if resDir.Risk != RiskHarmless {
					t.Fatalf("bit %d (0x%08x) should be harmless on directory, got risk=%s", bit, perm, resDir.Risk)
				}
			} else {
				if resDir.Risk != RiskUnsafe {
					t.Fatalf("bit %d (0x%08x) should be unsafe on directory, got risk=%s", bit, perm, resDir.Risk)
				}
			}
		}
	}
}

// TestParseFilesec_PrecedenceAndCommutativity verifies unknown -> unsafe -> inherited unsafe -> harmless
// and verifies that entry ordering does not affect risk conclusion (commutativity).
func TestParseFilesec_PrecedenceAndCommutativity(t *testing.T) {
	makeEntry := func(tag uint32, guid [16]byte, flags uint32, rights uint32) []byte {
		b := make([]byte, EntrySize)
		copy(b[0:16], guid[:])
		binary.LittleEndian.PutUint32(b[16:20], (tag&KauthAceKindMask)|(flags&^uint32(KauthAceKindMask)))
		binary.LittleEndian.PutUint32(b[20:24], rights)
		return b
	}

	ownerAllow := makeEntry(KauthAcePermit, testOwnerGUID, 0, OwnerFileAllowlist)
	foreignAllow := makeEntry(KauthAcePermit, testForeignGUID, 0, OwnerFileAllowlist)
	inheritedForeignAllow := makeEntry(KauthAcePermit, testForeignGUID, AceFlagInherited, OwnerFileAllowlist)
	unknownBitEntry := makeEntry(KauthAcePermit, testOwnerGUID, 0, 0x00000001) // bit 0 is invalid
	validDeny := makeEntry(KauthAceDeny, testOwnerGUID, 0, OwnerFileAllowlist)
	zeroRightsAllow := makeEntry(KauthAcePermit, testForeignGUID, 0, 0) // zero-rights no-op

	assemble := func(entries ...[]byte) []byte {
		buf := make([]byte, HeaderSize+len(entries)*EntrySize)
		binary.LittleEndian.PutUint32(buf[0:4], KauthFilesecMagic)
		binary.LittleEndian.PutUint32(buf[36:40], uint32(len(entries)))
		binary.LittleEndian.PutUint32(buf[40:44], 0)
		for i, e := range entries {
			copy(buf[HeaderSize+i*EntrySize:], e)
		}
		return buf
	}

	// 1. Owner allow + Foreign allow: Unsafe regardless of order
	buf1 := assemble(ownerAllow, foreignAllow)
	res1, _ := parseFilesec(buf1, false, testOwnerGUID)
	if res1.Risk != RiskUnsafe {
		t.Fatalf("expected RiskUnsafe for owner+foreign allow, got %s", res1.Risk)
	}

	buf2 := assemble(foreignAllow, ownerAllow)
	res2, _ := parseFilesec(buf2, false, testOwnerGUID)
	if res2.Risk != RiskUnsafe {
		t.Fatalf("expected RiskUnsafe for foreign+owner allow, got %s", res2.Risk)
	}

	// 2. Foreign allow + Unknown entry: Unknown takes precedence over unsafe regardless of order
	buf3 := assemble(foreignAllow, unknownBitEntry)
	res3, _ := parseFilesec(buf3, false, testOwnerGUID)
	if res3.Risk != RiskUnknown {
		t.Fatalf("expected RiskUnknown for foreign+unknown entry, got %s", res3.Risk)
	}

	buf4 := assemble(unknownBitEntry, foreignAllow)
	res4, _ := parseFilesec(buf4, false, testOwnerGUID)
	if res4.Risk != RiskUnknown {
		t.Fatalf("expected RiskUnknown for unknown+foreign entry, got %s", res4.Risk)
	}

	// 3. Inherited foreign allow: RiskInheritedUnsafe
	buf5 := assemble(inheritedForeignAllow)
	res5, _ := parseFilesec(buf5, false, testOwnerGUID)
	if res5.Risk != RiskInheritedUnsafe {
		t.Fatalf("expected RiskInheritedUnsafe, got %s", res5.Risk)
	}

	// 4. Valid Deny: Harmless
	buf6 := assemble(validDeny)
	res6, _ := parseFilesec(buf6, false, testOwnerGUID)
	if res6.Risk != RiskHarmless {
		t.Fatalf("expected RiskHarmless for valid deny, got %s", res6.Risk)
	}

	// 5. Zero-rights allow: Harmless
	buf7 := assemble(zeroRightsAllow)
	res7, _ := parseFilesec(buf7, false, testOwnerGUID)
	if res7.Risk != RiskHarmless {
		t.Fatalf("expected RiskHarmless for zero-rights allow, got %s", res7.Risk)
	}

	// 6. Owner allow exceeding allowlist: Unsafe
	ownerExcessive := makeEntry(KauthAcePermit, testOwnerGUID, 0, OwnerFileAllowlist|0x00000010) // 0x10 is DELETE (not in file allowlist)
	buf8 := assemble(ownerExcessive)
	res8, _ := parseFilesec(buf8, false, testOwnerGUID)
	if res8.Risk != RiskUnsafe {
		t.Fatalf("expected RiskUnsafe for owner allow exceeding allowlist, got %s", res8.Risk)
	}
}

// TestParseFilesec_MalformedSeeds tests edge cases and malformed inputs fail-closed.
func TestParseFilesec_MalformedSeeds(t *testing.T) {
	// 1. Truncated header
	if _, err := parseFilesec(make([]byte, 40), false, testOwnerGUID); err != ErrTruncatedHeader {
		t.Fatalf("expected ErrTruncatedHeader, got %v", err)
	}

	// 2. Invalid magic
	bufMagic := make([]byte, HeaderSize)
	binary.LittleEndian.PutUint32(bufMagic[0:4], 0xdeadbeef)
	if _, err := parseFilesec(bufMagic, false, testOwnerGUID); err != ErrInvalidMagic {
		t.Fatalf("expected ErrInvalidMagic, got %v", err)
	}

	// 3. Unsupported header flags with NOACL (DEFER_INHERIT 1<<0)
	bufNoACLUnsupported := make([]byte, HeaderSize)
	binary.LittleEndian.PutUint32(bufNoACLUnsupported[0:4], KauthFilesecMagic)
	binary.LittleEndian.PutUint32(bufNoACLUnsupported[36:40], KauthFilesecNoACL)
	binary.LittleEndian.PutUint32(bufNoACLUnsupported[40:44], 1<<0) // unsupported DEFER_INHERIT
	if _, err := parseFilesec(bufNoACLUnsupported, false, testOwnerGUID); err != ErrUnsupportedHeader {
		t.Fatalf("expected ErrUnsupportedHeader for NOACL with unsupported flag, got %v", err)
	}

	// 4. NOACL with trailing data
	bufNoACLTrailing := make([]byte, HeaderSize+10)
	binary.LittleEndian.PutUint32(bufNoACLTrailing[0:4], KauthFilesecMagic)
	binary.LittleEndian.PutUint32(bufNoACLTrailing[36:40], KauthFilesecNoACL)
	if _, err := parseFilesec(bufNoACLTrailing, false, testOwnerGUID); err != ErrMalformedFileSec {
		t.Fatalf("expected ErrMalformedFileSec for NOACL with trailing bytes, got %v", err)
	}

	// 5. Max entries exceeded (> 128)
	bufExceeded := make([]byte, HeaderSize+129*EntrySize)
	binary.LittleEndian.PutUint32(bufExceeded[0:4], KauthFilesecMagic)
	binary.LittleEndian.PutUint32(bufExceeded[36:40], 129)
	if _, err := parseFilesec(bufExceeded, false, testOwnerGUID); err != ErrMaxEntriesExceeded {
		t.Fatalf("expected ErrMaxEntriesExceeded, got %v", err)
	}

	// 6. Length mismatch (truncated entries)
	bufTruncated := make([]byte, HeaderSize+20) // expected 44+24=68
	binary.LittleEndian.PutUint32(bufTruncated[0:4], KauthFilesecMagic)
	binary.LittleEndian.PutUint32(bufTruncated[36:40], 1)
	if _, err := parseFilesec(bufTruncated, false, testOwnerGUID); err != ErrMalformedFileSec {
		t.Fatalf("expected ErrMalformedFileSec for truncated entry buffer, got %v", err)
	}

	// 7. Invalid tag (e.g. tag=3 [KAUTH_ACE_AUDIT] or tag=0)
	bufInvalidTag := make([]byte, HeaderSize+EntrySize)
	binary.LittleEndian.PutUint32(bufInvalidTag[0:4], KauthFilesecMagic)
	binary.LittleEndian.PutUint32(bufInvalidTag[36:40], 1)
	binary.LittleEndian.PutUint32(bufInvalidTag[HeaderSize+16:HeaderSize+20], 3) // tag 3
	resTag, _ := parseFilesec(bufInvalidTag, false, testOwnerGUID)
	if resTag.Risk != RiskUnknown {
		t.Fatalf("expected RiskUnknown for invalid tag, got %s", resTag.Risk)
	}

	// 8. Invalid entry flags (bit outside 0x01F0, e.g. bit 17 NO_INHERIT erroneously put in ACE)
	bufInvalidACEFlag := make([]byte, HeaderSize+EntrySize)
	binary.LittleEndian.PutUint32(bufInvalidACEFlag[0:4], KauthFilesecMagic)
	binary.LittleEndian.PutUint32(bufInvalidACEFlag[36:40], 1)
	binary.LittleEndian.PutUint32(bufInvalidACEFlag[HeaderSize+16:HeaderSize+20], KauthAcePermit|(1<<17))
	resFlag, _ := parseFilesec(bufInvalidACEFlag, false, testOwnerGUID)
	if resFlag.Risk != RiskUnknown {
		t.Fatalf("expected RiskUnknown for invalid ACE flags, got %s", resFlag.Risk)
	}
}

func growStack(depth int) int {
	if depth <= 0 {
		return 0
	}
	var localArr [64]byte
	localArr[0] = byte(depth)
	return int(localArr[0]) + growStack(depth-1)
}

// TestGCStress_ControlledPinningAndStackMovement exercises runtime.Pinner on the real reader
// native buffer during deep stack growth and concurrent GC pressure, verifying pinned buffer
// integrity, pointer validity, and thread safety.
func TestGCStress_ControlledPinningAndStackMovement(t *testing.T) {
	tmpDir := t.TempDir()
	requireAPFS(t, tmpDir)
	currentUID := uint32(os.Getuid())

	f, err := os.OpenFile(filepath.Join(tmpDir, "stress_pin.txt"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	acl := buildNativeACL(t, []testEntrySpec{
		{
			tag:   KauthAcePermit,
			guid:  testOwnerGUID,
			flags: 0,
			mask:  uint64(OwnerFileAllowlist),
		},
	})
	defer aclFree(acl)

	if res, setErr := aclSetFdNp(int(f.Fd()), acl, ACLTypeExtended); res != 0 || setErr != 0 {
		t.Fatalf("aclSetFdNp failed: %d, %d", res, setErr)
	}

	fd := int(f.Fd())

	// Part 1: Verify the real reader buffer's active pinning window during deep stack growth and GC.
	// We use the call-specific onPinned hook inside inspectDescriptorWithHooks to inspect the exact
	// buffer allocated by the reader while pinner.Pin(&buf[0]) is actively held before aclCopyExtNative.
	for i := 0; i < 50; i++ {
		var pinnedAddrPre uintptr
		var pinnedAddrPost uintptr

		hooks := &nativeBridgeHooks{
			onPinned: func(buf []byte, nativeACL uintptr) {
				pinnedAddrPre = uintptr(unsafe.Pointer(&buf[0]))

				// Exercise deep stack recursion while buffer is actively pinned
				_ = growStack(300)

				// Trigger garbage collection while buffer is actively pinned
				runtime.GC()

				pinnedAddrPost = uintptr(unsafe.Pointer(&buf[0]))
			},
		}

		res, inspErr := inspectDescriptorWithHooks(fd, testOwnerGUID, currentUID, hooks)
		if inspErr != nil || !res.IsSafe() || res.EntryCount != 1 {
			t.Fatalf("iteration %d failed: res=%+v, err=%v", i, res, inspErr)
		}
		if pinnedAddrPre == 0 || pinnedAddrPre != pinnedAddrPost {
			t.Fatalf("pinned reader buffer address mismatch: pre=0x%x, post=0x%x at iteration %d", pinnedAddrPre, pinnedAddrPost, i)
		}
	}

	// Part 2: Concurrent GC stress on real descriptor inspections.
	// A dedicated background goroutine runs continuous GC cycles while 4 concurrent worker goroutines
	// each perform 50 descriptor inspections (total 200 inspections) with active pinning and parsing.
	var stopGC atomic.Bool
	var gcCycles atomic.Int64
	var gcChurn atomic.Int64

	var gcWG sync.WaitGroup
	gcWG.Add(1)
	go func() {
		defer gcWG.Done()
		for !stopGC.Load() {
			runtime.GC()
			gcCycles.Add(1)
			// Generate heap churn
			churn := make([]byte, 64*1024)
			gcChurn.Add(int64(len(churn)))
		}
	}()

	const numWorkers = 4
	const iterationsPerWorker = 50
	var workerWG sync.WaitGroup
	workerWG.Add(numWorkers)

	for w := 0; w < numWorkers; w++ {
		go func(workerID int) {
			defer workerWG.Done()
			for it := 0; it < iterationsPerWorker; it++ {
				res, inspErr := InspectDescriptor(fd, testOwnerGUID, currentUID)
				if inspErr != nil || !res.IsSafe() || res.EntryCount != 1 {
					t.Errorf("worker %d iteration %d failed: res=%+v, err=%v", workerID, it, res, inspErr)
					return
				}
			}
		}(w)
	}

	workerWG.Wait()
	stopGC.Store(true)
	gcWG.Wait()

	totalInspections := numWorkers * iterationsPerWorker
	completedGC := gcCycles.Load()
	if completedGC == 0 {
		t.Fatalf("expected at least 1 concurrent GC cycle during stress test, got 0")
	}

	t.Logf("PASS: executed %d concurrent descriptor inspections across %d workers during %d concurrent GC cycles",
		totalInspections, numWorkers, completedGC)
}

// FuzzParseFilesec validates that arbitrary byte inputs never panic the parser.
func FuzzParseFilesec(f *testing.F) {
	// Corpus seed 1: valid NOACL
	seedNOACL := make([]byte, HeaderSize)
	binary.LittleEndian.PutUint32(seedNOACL[0:4], KauthFilesecMagic)
	binary.LittleEndian.PutUint32(seedNOACL[36:40], KauthFilesecNoACL)
	f.Add(seedNOACL)

	// Corpus seed 2: valid 1-entry file allow
	seed1 := make([]byte, HeaderSize+EntrySize)
	binary.LittleEndian.PutUint32(seed1[0:4], KauthFilesecMagic)
	binary.LittleEndian.PutUint32(seed1[36:40], 1)
	copy(seed1[44:60], testOwnerGUID[:])
	binary.LittleEndian.PutUint32(seed1[60:64], KauthAcePermit)
	binary.LittleEndian.PutUint32(seed1[64:68], OwnerFileAllowlist)
	f.Add(seed1)

	// Corpus seed 3: valid 1-entry dir allow
	seedDir := make([]byte, HeaderSize+EntrySize)
	binary.LittleEndian.PutUint32(seedDir[0:4], KauthFilesecMagic)
	binary.LittleEndian.PutUint32(seedDir[36:40], 1)
	copy(seedDir[44:60], testOwnerGUID[:])
	binary.LittleEndian.PutUint32(seedDir[60:64], KauthAcePermit)
	binary.LittleEndian.PutUint32(seedDir[64:68], OwnerDirAllowlist)
	f.Add(seedDir)

	// Corpus seed 4: corrupted magic
	seedBadMagic := make([]byte, HeaderSize)
	f.Add(seedBadMagic)

	// Corpus seed 5: unsupported header flag
	seedBadHeader := make([]byte, HeaderSize)
	binary.LittleEndian.PutUint32(seedBadHeader[0:4], KauthFilesecMagic)
	binary.LittleEndian.PutUint32(seedBadHeader[40:44], 1<<0)
	f.Add(seedBadHeader)

	f.Fuzz(func(t *testing.T, data []byte) {
		// Neither call must ever panic
		_, _ = parseFilesec(data, false, testOwnerGUID)
		_, _ = parseFilesec(data, true, testOwnerGUID)
	})
}

func makeFilesecBuffer(entries []testEntrySpec) []byte {
	count := uint32(len(entries))
	buf := make([]byte, HeaderSize+int(count)*EntrySize)
	binary.LittleEndian.PutUint32(buf[0:4], KauthFilesecMagic)
	binary.LittleEndian.PutUint32(buf[36:40], count)
	binary.LittleEndian.PutUint32(buf[40:44], 0) // flags
	for i, e := range entries {
		offset := HeaderSize + i*EntrySize
		copy(buf[offset:offset+16], e.guid[:])
		rawFlags := (e.flags & ^uint32(KauthAceKindMask)) | (uint32(e.tag) & KauthAceKindMask)
		binary.LittleEndian.PutUint32(buf[offset+16:offset+20], rawFlags)
		binary.LittleEndian.PutUint32(buf[offset+20:offset+24], uint32(e.mask))
	}
	return buf
}

func makeFilesecHook(buf []byte) *nativeBridgeHooks {
	return &nativeBridgeHooks{
		aclGetFdNp: func(fd int, aclType int) (uintptr, int) {
			return 0x9999, 0
		},
		aclFree: func(acl uintptr) int {
			return 0
		},
		aclSize: func(acl uintptr) (int, int) {
			return len(buf), 0
		},
		aclCopyExtNative: func(p unsafe.Pointer, acl uintptr, size uintptr) (int, int) {
			if len(buf) > 0 {
				copy(unsafe.Slice((*byte)(p), len(buf)), buf)
			}
			return len(buf), 0
		},
	}
}

type spyResolver struct {
	calls        int
	receivedUID  uint32
	mockIdentity OwnerIdentity
}

func (s *spyResolver) resolve(ctx context.Context, uid uint32) OwnerIdentity {
	s.calls++
	s.receivedUID = uid
	return s.mockIdentity
}

func TestInspectDescriptorWithIdentity_Preconditions_ZeroResolverCalls(t *testing.T) {
	tempDir := t.TempDir()
	requireAPFS(t, tempDir)
	filePath := filepath.Join(tempDir, "precond_test.txt")
	if err := os.WriteFile(filePath, []byte("precond_content"), 0600); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}
	f, err := os.Open(filePath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer f.Close()

	currentUID := uint32(syscall.Geteuid())

	// 1. Fstat failure (invalid fd = -1)
	{
		spy := &spyResolver{}
		res, err := inspectDescriptorCoord(context.Background(), -1, currentUID, spy.resolve, nil)
		if res.Risk != RiskUnsafe || res.Details != "fstat_failed" || err == nil {
			t.Fatalf("expected fstat_failed, got res=%+v, err=%v", res, err)
		}
		if spy.calls != 0 {
			t.Fatalf("expected 0 resolver calls on fstat failure, got %d", spy.calls)
		}
	}

	// 2. Owner UID mismatch
	{
		spy := &spyResolver{}
		res, err := inspectDescriptorCoord(context.Background(), int(f.Fd()), currentUID+9999, spy.resolve, nil)
		if res.Risk != RiskUnsafe || res.Details != "file_owner_uid_mismatch" || !errors.Is(err, ErrUIDMismatch) {
			t.Fatalf("expected ErrUIDMismatch, got res=%+v, err=%v", res, err)
		}
		if spy.calls != 0 {
			t.Fatalf("expected 0 resolver calls on UID mismatch, got %d", spy.calls)
		}
	}

	// 3. Unsupported file type (FIFO)
	{
		fifoPath := filepath.Join(tempDir, "test.fifo")
		if err := syscall.Mknod(fifoPath, syscall.S_IFIFO|0600, 0); err != nil {
			t.Fatalf("mknod failed: %v", err)
		}
		fifoFd, err := syscall.Open(fifoPath, syscall.O_RDONLY|syscall.O_NONBLOCK, 0)
		if err != nil {
			t.Fatalf("open fifo failed: %v", err)
		}
		defer syscall.Close(fifoFd)

		spy := &spyResolver{}
		res, err := inspectDescriptorCoord(context.Background(), fifoFd, currentUID, spy.resolve, nil)
		if res.Risk != RiskUnsafe || res.Details != "unsupported_file_type" || !errors.Is(err, ErrNotRegularOrDir) {
			t.Fatalf("expected ErrNotRegularOrDir, got res=%+v, err=%v", res, err)
		}
		if spy.calls != 0 {
			t.Fatalf("expected 0 resolver calls on unsupported file type, got %d", spy.calls)
		}
	}
}

func TestInspectDescriptorCoord_ZeroResolverConditions(t *testing.T) {
	tempDir := t.TempDir()
	requireAPFS(t, tempDir)
	filePath := filepath.Join(tempDir, "zero_calls.txt")
	if err := os.WriteFile(filePath, []byte("zero_calls_content"), 0600); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}
	f, err := os.Open(filePath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer f.Close()

	currentUID := uint32(syscall.Geteuid())

	tests := []struct {
		name        string
		hooks       *nativeBridgeHooks
		wantRisk    RiskLevel
		wantDetails string
		wantErr     error
	}{
		{
			name: "no ACL attribute (ENOENT)",
			hooks: &nativeBridgeHooks{
				aclGetFdNp: func(fd int, aclType int) (uintptr, int) {
					return 0, int(syscall.ENOENT)
				},
			},
			wantRisk:    RiskHarmless,
			wantDetails: "no_acl_attribute",
			wantErr:     nil,
		},
		{
			name:        "empty ACL (0 entries)",
			hooks:       makeFilesecHook(makeFilesecBuffer(nil)),
			wantRisk:    RiskHarmless,
			wantDetails: "empty_acl",
			wantErr:     nil,
		},
		{
			name: "NOACL sentinel",
			hooks: func() *nativeBridgeHooks {
				buf := make([]byte, HeaderSize)
				binary.LittleEndian.PutUint32(buf[0:4], KauthFilesecMagic)
				binary.LittleEndian.PutUint32(buf[36:40], KauthFilesecNoACL)
				return makeFilesecHook(buf)
			}(),
			wantRisk:    RiskHarmless,
			wantDetails: "no_acl",
			wantErr:     nil,
		},
		{
			name: "malformed header magic",
			hooks: func() *nativeBridgeHooks {
				buf := make([]byte, HeaderSize)
				return makeFilesecHook(buf)
			}(),
			wantRisk:    RiskUnknown,
			wantDetails: "invalid_magic",
			wantErr:     ErrInvalidMagic,
		},
		{
			name: "unsupported header flag",
			hooks: func() *nativeBridgeHooks {
				buf := make([]byte, HeaderSize)
				binary.LittleEndian.PutUint32(buf[0:4], KauthFilesecMagic)
				binary.LittleEndian.PutUint32(buf[40:44], 1<<0)
				return makeFilesecHook(buf)
			}(),
			wantRisk:    RiskUnknown,
			wantDetails: "unsupported_header_flags",
			wantErr:     ErrUnsupportedHeader,
		},
		{
			name: "structurally invalid ACE tag",
			hooks: makeFilesecHook(makeFilesecBuffer([]testEntrySpec{
				{tag: 99, guid: testOwnerGUID, flags: 0, mask: 0x10},
			})),
			wantRisk:    RiskUnknown,
			wantDetails: "unknown_tag_flag_or_permission",
			wantErr:     nil,
		},
		{
			name: "structurally invalid ACE flag",
			hooks: makeFilesecHook(makeFilesecBuffer([]testEntrySpec{
				{tag: KauthAcePermit, guid: testOwnerGUID, flags: 0x8000, mask: 0x10},
			})),
			wantRisk:    RiskUnknown,
			wantDetails: "unknown_tag_flag_or_permission",
			wantErr:     nil,
		},
		{
			name: "structurally invalid ACE rights",
			hooks: makeFilesecHook(makeFilesecBuffer([]testEntrySpec{
				{tag: KauthAcePermit, guid: testOwnerGUID, flags: 0, mask: 0x80000000},
			})),
			wantRisk:    RiskUnknown,
			wantDetails: "unknown_tag_flag_or_permission",
			wantErr:     nil,
		},
		{
			name: "only valid DENY rules",
			hooks: makeFilesecHook(makeFilesecBuffer([]testEntrySpec{
				{tag: KauthAceDeny, guid: testForeignGUID, flags: 0, mask: 0x02},
			})),
			wantRisk:    RiskHarmless,
			wantDetails: "harmless_acl",
			wantErr:     nil,
		},
		{
			name: "only zero-rights ALLOW rules",
			hooks: makeFilesecHook(makeFilesecBuffer([]testEntrySpec{
				{tag: KauthAcePermit, guid: testForeignGUID, flags: 0, mask: 0},
			})),
			wantRisk:    RiskHarmless,
			wantDetails: "harmless_acl",
			wantErr:     nil,
		},
		{
			name: "mixed valid DENY and zero-rights ALLOW",
			hooks: makeFilesecHook(makeFilesecBuffer([]testEntrySpec{
				{tag: KauthAceDeny, guid: testForeignGUID, flags: 0, mask: 0x02},
				{tag: KauthAcePermit, guid: testOwnerGUID, flags: 0, mask: 0},
			})),
			wantRisk:    RiskHarmless,
			wantDetails: "harmless_acl",
			wantErr:     nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			spy := &spyResolver{}
			res, err := inspectDescriptorCoord(context.Background(), int(f.Fd()), currentUID, spy.resolve, tc.hooks)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("expected error %v, got %v", tc.wantErr, err)
				}
			} else if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if res.Risk != tc.wantRisk {
				t.Fatalf("expected risk %s, got %s", tc.wantRisk, res.Risk)
			}
			if res.Details != tc.wantDetails {
				t.Fatalf("expected details %q, got %q", tc.wantDetails, res.Details)
			}
			if spy.calls != 0 {
				t.Fatalf("expected 0 resolver calls, got %d", spy.calls)
			}
		})
	}
}

func TestInspectDescriptorCoord_PositiveAllow_ResolverInvocationAndUIDPassing(t *testing.T) {
	tempDir := t.TempDir()
	requireAPFS(t, tempDir)
	filePath := filepath.Join(tempDir, "positive_allow.txt")
	if err := os.WriteFile(filePath, []byte("content"), 0600); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}
	f, err := os.Open(filePath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer f.Close()

	currentUID := uint32(syscall.Geteuid())

	t.Run("owner allow within allowlist -> harmless", func(t *testing.T) {
		buf := makeFilesecBuffer([]testEntrySpec{
			{tag: KauthAcePermit, guid: testOwnerGUID, flags: 0, mask: uint64(OwnerFileAllowlist)},
		})
		spy := &spyResolver{
			mockIdentity: OwnerIdentity{
				State: IdentityResolved,
				GUID:  testOwnerGUID,
			},
		}
		res, err := inspectDescriptorCoord(context.Background(), int(f.Fd()), currentUID, spy.resolve, makeFilesecHook(buf))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if spy.calls != 1 {
			t.Fatalf("expected exactly 1 resolver call, got %d", spy.calls)
		}
		if spy.receivedUID != currentUID {
			t.Fatalf("expected UID %d passed to resolver, got %d", currentUID, spy.receivedUID)
		}
		if res.Risk != RiskHarmless || res.Details != "harmless_acl" {
			t.Fatalf("expected harmless_acl, got %+v", res)
		}
	})

	t.Run("owner allow exceeding allowlist -> unsafe", func(t *testing.T) {
		buf := makeFilesecBuffer([]testEntrySpec{
			{tag: KauthAcePermit, guid: testOwnerGUID, flags: 0, mask: uint64(OwnerFileAllowlist | 0x08)},
		})
		spy := &spyResolver{
			mockIdentity: OwnerIdentity{
				State: IdentityResolved,
				GUID:  testOwnerGUID,
			},
		}
		res, err := inspectDescriptorCoord(context.Background(), int(f.Fd()), currentUID, spy.resolve, makeFilesecHook(buf))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if spy.calls != 1 || res.Risk != RiskUnsafe || res.Details != "unsafe_allow_rule" {
			t.Fatalf("expected unsafe_allow_rule with 1 call, got %+v (calls=%d)", res, spy.calls)
		}
	})

	t.Run("foreign explicit allow -> unsafe", func(t *testing.T) {
		buf := makeFilesecBuffer([]testEntrySpec{
			{tag: KauthAcePermit, guid: testForeignGUID, flags: 0, mask: 0x02},
		})
		spy := &spyResolver{
			mockIdentity: OwnerIdentity{
				State: IdentityResolved,
				GUID:  testOwnerGUID,
			},
		}
		res, err := inspectDescriptorCoord(context.Background(), int(f.Fd()), currentUID, spy.resolve, makeFilesecHook(buf))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if spy.calls != 1 || res.Risk != RiskUnsafe || res.Details != "unsafe_allow_rule" {
			t.Fatalf("expected unsafe_allow_rule, got %+v", res)
		}
	})

	t.Run("foreign inherited allow -> inherited_unsafe", func(t *testing.T) {
		buf := makeFilesecBuffer([]testEntrySpec{
			{tag: KauthAcePermit, guid: testForeignGUID, flags: AceFlagInherited, mask: 0x02},
		})
		spy := &spyResolver{
			mockIdentity: OwnerIdentity{
				State: IdentityResolved,
				GUID:  testOwnerGUID,
			},
		}
		res, err := inspectDescriptorCoord(context.Background(), int(f.Fd()), currentUID, spy.resolve, makeFilesecHook(buf))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if spy.calls != 1 || res.Risk != RiskInheritedUnsafe || res.Details != "inherited_foreign_allow_rule" {
			t.Fatalf("expected inherited_foreign_allow_rule, got %+v", res)
		}
	})
}

func TestInspectDescriptorCoord_UnresolvedFailClosed_AndCausePreservation(t *testing.T) {
	tempDir := t.TempDir()
	requireAPFS(t, tempDir)
	filePath := filepath.Join(tempDir, "unresolved.txt")
	if err := os.WriteFile(filePath, []byte("content"), 0600); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}
	f, err := os.Open(filePath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer f.Close()

	currentUID := uint32(syscall.Geteuid())

	bufExplicit := makeFilesecBuffer([]testEntrySpec{
		{tag: KauthAcePermit, guid: testOwnerGUID, flags: 0, mask: 0x02},
	})
	bufInherited := makeFilesecBuffer([]testEntrySpec{
		{tag: KauthAcePermit, guid: testOwnerGUID, flags: AceFlagInherited, mask: 0x02},
	})

	t.Run("native lookup failure (exit 105 -> errno 5 EIO with real ExitError chain)", func(t *testing.T) {
		exitErr105 := fakeExitError(t, 105)
		helperExitErr := fmt.Errorf("%w: %w (stderr: %q)", ErrHelperExitFailed, exitErr105, "")
		nativeErr := mapResolveUIDError(context.Background(), helperExitErr)

		spy := &spyResolver{
			mockIdentity: OwnerIdentity{
				State: IdentityFailed,
				Err:   nativeErr,
			},
		}
		res, err := inspectDescriptorCoord(context.Background(), int(f.Fd()), currentUID, spy.resolve, makeFilesecHook(bufExplicit))
		if res.Risk != RiskUnsafe || res.Details != "unresolved_identity_positive_allow" {
			t.Fatalf("expected RiskUnsafe, got %+v", res)
		}
		if !errors.Is(err, ErrUnresolvedOwnerIdentity) {
			t.Fatalf("expected ErrUnresolvedOwnerIdentity, got: %v", err)
		}
		if !errors.Is(err, ErrNativeLookupFailed) {
			t.Fatalf("expected ErrNativeLookupFailed, got: %v", err)
		}
		if !errors.Is(err, ErrHelperExitFailed) {
			t.Fatalf("expected ErrHelperExitFailed, got: %v", err)
		}
		if !errors.Is(err, syscall.EIO) {
			t.Fatalf("expected syscall.EIO, got: %v", err)
		}
		var extractedExit *exec.ExitError
		if !errors.As(err, &extractedExit) || extractedExit.ExitCode() != 105 {
			t.Fatalf("expected underlying ExitError(105) in chain, got: %v", err)
		}
	})

	t.Run("execution budget timeout", func(t *testing.T) {
		spy := &spyResolver{
			mockIdentity: OwnerIdentity{
				State: IdentityFailed,
				Err:   ErrExecutionTimeout,
			},
		}
		res, err := inspectDescriptorCoord(context.Background(), int(f.Fd()), currentUID, spy.resolve, makeFilesecHook(bufExplicit))
		if res.Risk != RiskUnsafe || res.Details != "unresolved_identity_positive_allow" {
			t.Fatalf("expected RiskUnsafe, got %+v", res)
		}
		if !errors.Is(err, ErrUnresolvedOwnerIdentity) || !errors.Is(err, ErrExecutionTimeout) {
			t.Fatalf("expected ErrExecutionTimeout in chain, got: %v", err)
		}
	})

	t.Run("wait delay expired", func(t *testing.T) {
		spy := &spyResolver{
			mockIdentity: OwnerIdentity{
				State: IdentityFailed,
				Err:   ErrWaitDelay,
			},
		}
		res, err := inspectDescriptorCoord(context.Background(), int(f.Fd()), currentUID, spy.resolve, makeFilesecHook(bufExplicit))
		if res.Risk != RiskUnsafe || res.Details != "unresolved_identity_positive_allow" {
			t.Fatalf("expected RiskUnsafe, got %+v", res)
		}
		if !errors.Is(err, ErrUnresolvedOwnerIdentity) || !errors.Is(err, ErrWaitDelay) {
			t.Fatalf("expected ErrWaitDelay in chain, got: %v", err)
		}
	})

	t.Run("stdout overflow", func(t *testing.T) {
		spy := &spyResolver{
			mockIdentity: OwnerIdentity{
				State: IdentityFailed,
				Err:   ErrStdoutOverflow,
			},
		}
		res, err := inspectDescriptorCoord(context.Background(), int(f.Fd()), currentUID, spy.resolve, makeFilesecHook(bufExplicit))
		if res.Risk != RiskUnsafe || res.Details != "unresolved_identity_positive_allow" {
			t.Fatalf("expected RiskUnsafe, got %+v", res)
		}
		if !errors.Is(err, ErrUnresolvedOwnerIdentity) || !errors.Is(err, ErrStdoutOverflow) {
			t.Fatalf("expected ErrStdoutOverflow in chain, got: %v", err)
		}
	})

	t.Run("all positive allows inherited -> inherited_unsafe", func(t *testing.T) {
		spy := &spyResolver{
			mockIdentity: OwnerIdentity{
				State: IdentityFailed,
				Err:   ErrNativeLookupFailed,
			},
		}
		res, err := inspectDescriptorCoord(context.Background(), int(f.Fd()), currentUID, spy.resolve, makeFilesecHook(bufInherited))
		if res.Risk != RiskInheritedUnsafe || res.Details != "unresolved_identity_inherited_allow" {
			t.Fatalf("expected RiskInheritedUnsafe, got %+v", res)
		}
		if !errors.Is(err, ErrUnresolvedOwnerIdentity) || !errors.Is(err, ErrNativeLookupFailed) {
			t.Fatalf("expected ErrUnresolvedOwnerIdentity and ErrNativeLookupFailed, got: %v", err)
		}
	})

	t.Run("missing error (identity.Err == nil) -> ErrInvalidIdentityState", func(t *testing.T) {
		spy := &spyResolver{
			mockIdentity: OwnerIdentity{
				State: IdentityFailed,
				Err:   nil,
			},
		}
		res, err := inspectDescriptorCoord(context.Background(), int(f.Fd()), currentUID, spy.resolve, makeFilesecHook(bufExplicit))
		if res.Risk != RiskUnsafe || res.Details != "unresolved_identity_positive_allow" {
			t.Fatalf("expected RiskUnsafe, got %+v", res)
		}
		if !errors.Is(err, ErrUnresolvedOwnerIdentity) || !errors.Is(err, ErrInvalidIdentityState) {
			t.Fatalf("expected ErrInvalidIdentityState in chain, got: %v", err)
		}
	})

	t.Run("invalid state (State = 99) -> ErrInvalidIdentityState", func(t *testing.T) {
		spy := &spyResolver{
			mockIdentity: OwnerIdentity{
				State: IdentityState(99),
				Err:   nil,
			},
		}
		res, err := inspectDescriptorCoord(context.Background(), int(f.Fd()), currentUID, spy.resolve, makeFilesecHook(bufExplicit))
		if res.Risk != RiskUnsafe || res.Details != "unresolved_identity_positive_allow" {
			t.Fatalf("expected RiskUnsafe, got %+v", res)
		}
		if !errors.Is(err, ErrUnresolvedOwnerIdentity) || !errors.Is(err, ErrInvalidIdentityState) {
			t.Fatalf("expected ErrInvalidIdentityState in chain, got: %v", err)
		}
	})
}

func TestInspectDescriptorCoord_MixedOrderAndPrecedence(t *testing.T) {
	tempDir := t.TempDir()
	requireAPFS(t, tempDir)
	filePath := filepath.Join(tempDir, "mixed.txt")
	if err := os.WriteFile(filePath, []byte("content"), 0600); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}
	f, err := os.Open(filePath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer f.Close()

	currentUID := uint32(syscall.Geteuid())

	// 1. Mixed valid ACE order: [DENY, zero-rights ALLOW, positive ALLOW]
	{
		bufMixed := makeFilesecBuffer([]testEntrySpec{
			{tag: KauthAceDeny, guid: testForeignGUID, flags: 0, mask: 0x02},
			{tag: KauthAcePermit, guid: testForeignGUID, flags: 0, mask: 0},
			{tag: KauthAcePermit, guid: testOwnerGUID, flags: 0, mask: uint64(OwnerFileAllowlist)},
		})
		spy := &spyResolver{
			mockIdentity: OwnerIdentity{
				State: IdentityResolved,
				GUID:  testOwnerGUID,
			},
		}
		res, err := inspectDescriptorCoord(context.Background(), int(f.Fd()), currentUID, spy.resolve, makeFilesecHook(bufMixed))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if spy.calls != 1 {
			t.Fatalf("expected exactly 1 call for mixed ACL with positive ALLOW, got %d", spy.calls)
		}
		if res.Risk != RiskHarmless || res.Details != "harmless_acl" {
			t.Fatalf("expected harmless_acl, got %+v", res)
		}
	}

	// 2. Precedence: positive ALLOW BEFORE malformed ACE -> RiskUnknown (0 resolver calls)
	{
		bufPostMalformed := makeFilesecBuffer([]testEntrySpec{
			{tag: KauthAcePermit, guid: testOwnerGUID, flags: 0, mask: uint64(OwnerFileAllowlist)},
			{tag: 99, guid: testForeignGUID, flags: 0, mask: 0x10},
		})
		spy := &spyResolver{
			mockIdentity: OwnerIdentity{
				State: IdentityResolved,
				GUID:  testOwnerGUID,
			},
		}
		res, err := inspectDescriptorCoord(context.Background(), int(f.Fd()), currentUID, spy.resolve, makeFilesecHook(bufPostMalformed))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if spy.calls != 0 {
			t.Fatalf("expected 0 calls when malformed ACE is after positive allow, got %d", spy.calls)
		}
		if res.Risk != RiskUnknown || res.Details != "unknown_tag_flag_or_permission" {
			t.Fatalf("expected RiskUnknown, got %+v", res)
		}
	}

	// 3. Precedence: positive ALLOW AFTER malformed ACE -> RiskUnknown (0 resolver calls)
	{
		bufPreMalformed := makeFilesecBuffer([]testEntrySpec{
			{tag: 99, guid: testForeignGUID, flags: 0, mask: 0x10},
			{tag: KauthAcePermit, guid: testOwnerGUID, flags: 0, mask: uint64(OwnerFileAllowlist)},
		})
		spy := &spyResolver{
			mockIdentity: OwnerIdentity{
				State: IdentityResolved,
				GUID:  testOwnerGUID,
			},
		}
		res, err := inspectDescriptorCoord(context.Background(), int(f.Fd()), currentUID, spy.resolve, makeFilesecHook(bufPreMalformed))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if spy.calls != 0 {
			t.Fatalf("expected 0 calls when malformed ACE is before positive allow, got %d", spy.calls)
		}
		if res.Risk != RiskUnknown || res.Details != "unknown_tag_flag_or_permission" {
			t.Fatalf("expected RiskUnknown, got %+v", res)
		}
	}

	// 4. Order commutativity: [explicit positive ALLOW, inherited positive ALLOW] + unresolved -> RiskUnsafe (1 resolver call)
	{
		bufExplicitFirst := makeFilesecBuffer([]testEntrySpec{
			{tag: KauthAcePermit, guid: testOwnerGUID, flags: 0, mask: 0x02},
			{tag: KauthAcePermit, guid: testForeignGUID, flags: AceFlagInherited, mask: 0x02},
		})
		spy := &spyResolver{
			mockIdentity: OwnerIdentity{
				State: IdentityFailed,
				Err:   ErrNativeLookupFailed,
			},
		}
		res, err := inspectDescriptorCoord(context.Background(), int(f.Fd()), currentUID, spy.resolve, makeFilesecHook(bufExplicitFirst))
		if spy.calls != 1 {
			t.Fatalf("expected exactly 1 call, got %d", spy.calls)
		}
		if res.Risk != RiskUnsafe || res.Details != "unresolved_identity_positive_allow" {
			t.Fatalf("expected RiskUnsafe / unresolved_identity_positive_allow, got %+v", res)
		}
		if !errors.Is(err, ErrUnresolvedOwnerIdentity) || !errors.Is(err, ErrNativeLookupFailed) {
			t.Fatalf("expected ErrUnresolvedOwnerIdentity and ErrNativeLookupFailed, got: %v", err)
		}
	}

	// 5. Order commutativity: [inherited positive ALLOW, explicit positive ALLOW] + unresolved -> RiskUnsafe (1 resolver call)
	{
		bufInheritedFirst := makeFilesecBuffer([]testEntrySpec{
			{tag: KauthAcePermit, guid: testForeignGUID, flags: AceFlagInherited, mask: 0x02},
			{tag: KauthAcePermit, guid: testOwnerGUID, flags: 0, mask: 0x02},
		})
		spy := &spyResolver{
			mockIdentity: OwnerIdentity{
				State: IdentityFailed,
				Err:   ErrNativeLookupFailed,
			},
		}
		res, err := inspectDescriptorCoord(context.Background(), int(f.Fd()), currentUID, spy.resolve, makeFilesecHook(bufInheritedFirst))
		if spy.calls != 1 {
			t.Fatalf("expected exactly 1 call, got %d", spy.calls)
		}
		if res.Risk != RiskUnsafe || res.Details != "unresolved_identity_positive_allow" {
			t.Fatalf("expected RiskUnsafe / unresolved_identity_positive_allow, got %+v", res)
		}
		if !errors.Is(err, ErrUnresolvedOwnerIdentity) || !errors.Is(err, ErrNativeLookupFailed) {
			t.Fatalf("expected ErrUnresolvedOwnerIdentity and ErrNativeLookupFailed, got: %v", err)
		}
	}
}

func TestInspectDescriptorWithIdentity_LiveEUIDIntegration(t *testing.T) {
	tempDir := t.TempDir()
	requireAPFS(t, tempDir)
	filePath := filepath.Join(tempDir, "live_euid.txt")
	if err := os.WriteFile(filePath, []byte("live content"), 0600); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}
	f, err := os.Open(filePath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer f.Close()

	// Structural prevention of live lookup:
	// A nil runner guarantees that if an unexpected positive ALLOW ACE is inherited,
	// ResolveOwnerIdentity fails immediately with ErrInvalidConfig without ever spawning
	// a child process or calling mbr_uid_to_uuid.
	var nilRunner *HelperRunner = nil

	// Live test on regular file without extended ACL
	resFile, errFile := InspectDescriptorWithIdentity(context.Background(), int(f.Fd()), nilRunner, 100*time.Millisecond, 50*time.Millisecond)
	if errFile != nil {
		t.Fatalf("InspectDescriptorWithIdentity on file failed: %v", errFile)
	}
	if resFile.Risk != RiskHarmless || resFile.Details != "no_acl_attribute" || resFile.HasACL {
		t.Fatalf("expected harmless no_acl_attribute for fresh regular file, got %+v", resFile)
	}

	// Live test on directory without extended ACL
	subDir := filepath.Join(tempDir, "sub_dir")
	if err := os.Mkdir(subDir, 0700); err != nil {
		t.Fatalf("Mkdir failed: %v", err)
	}
	d, err := os.Open(subDir)
	if err != nil {
		t.Fatalf("Open dir failed: %v", err)
	}
	defer d.Close()

	resDir, errDir := InspectDescriptorWithIdentity(context.Background(), int(d.Fd()), nilRunner, 100*time.Millisecond, 50*time.Millisecond)
	if errDir != nil {
		t.Fatalf("InspectDescriptorWithIdentity on dir failed: %v", errDir)
	}
	if resDir.Risk != RiskHarmless || resDir.Details != "no_acl_attribute" || resDir.HasACL {
		t.Fatalf("expected harmless no_acl_attribute for fresh directory, got %+v", resDir)
	}

	t.Logf("PASS: Live EUID integration verified; nil runner structurally prevents any live host lookup.")
}
