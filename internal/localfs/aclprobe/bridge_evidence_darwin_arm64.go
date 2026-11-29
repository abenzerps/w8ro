//go:build evidence && darwin && arm64

package aclprobe

// Retained under the evidence build tag for Darwin ACL test fixture setters excluded from release binaries.

import (
	"unsafe"
)

// Test fixture setter operations
//go:cgo_import_dynamic libc_acl_set_fd_np acl_set_fd_np "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_acl_init acl_init "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_acl_create_entry acl_create_entry "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_acl_set_tag_type acl_set_tag_type "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_acl_set_qualifier acl_set_qualifier "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_acl_get_flagset_np acl_get_flagset_np "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_acl_add_flag_np acl_add_flag_np "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_acl_set_permset_mask_np acl_set_permset_mask_np "/usr/lib/libSystem.B.dylib"

var (
	libc_acl_set_fd_np_trampoline_addr           uintptr
	libc_acl_init_trampoline_addr                uintptr
	libc_acl_create_entry_trampoline_addr        uintptr
	libc_acl_set_tag_type_trampoline_addr        uintptr
	libc_acl_set_qualifier_trampoline_addr       uintptr
	libc_acl_get_flagset_np_trampoline_addr      uintptr
	libc_acl_add_flag_np_trampoline_addr         uintptr
	libc_acl_set_permset_mask_np_trampoline_addr uintptr
	test_abi_stub_trampoline_addr                uintptr
)

const (
	TestAbiExpectedInput = uint32(0x8000cafe)
	TestAbiExpectedErrno = 22 // EINVAL
	TestAbiMismatchErrno = 2  // ENOENT
)

// Test fixture wrappers (strictly called from _test.go fixture helpers)
func aclSetFdNp(fd int, acl uintptr, aclType int) (int, int) {
	r1, _, err := syscall_syscall(libc_acl_set_fd_np_trampoline_addr, uintptr(fd), acl, uintptr(aclType))
	return int(r1), err
}

func aclInit(count int) (uintptr, int) {
	r1, _, err := syscall_syscallPtr(libc_acl_init_trampoline_addr, uintptr(count), 0, 0)
	return r1, err
}

func aclCreateEntry(aclPtr unsafe.Pointer, entryPtr unsafe.Pointer) (int, int) {
	r1, _, err := syscall_syscall(libc_acl_create_entry_trampoline_addr, uintptr(aclPtr), uintptr(entryPtr), 0)
	return int(r1), err
}

func aclSetTagType(entry uintptr, tag int32) (int, int) {
	r1, _, err := syscall_syscall(libc_acl_set_tag_type_trampoline_addr, entry, uintptr(tag), 0)
	return int(r1), err
}

func aclSetQualifier(entry uintptr, qualPtr unsafe.Pointer) (int, int) {
	r1, _, err := syscall_syscall(libc_acl_set_qualifier_trampoline_addr, entry, uintptr(qualPtr), 0)
	return int(r1), err
}

func aclGetFlagsetNp(obj uintptr, flagsetPtr unsafe.Pointer) (int, int) {
	r1, _, err := syscall_syscall(libc_acl_get_flagset_np_trampoline_addr, obj, uintptr(flagsetPtr), 0)
	return int(r1), err
}

func aclAddFlagNp(flagset uintptr, flag uint32) (int, int) {
	r1, _, err := syscall_syscall(libc_acl_add_flag_np_trampoline_addr, flagset, uintptr(flag), 0)
	return int(r1), err
}

func aclSetPermsetMaskNp(entry uintptr, mask uint64) (int, int) {
	r1, _, err := syscall_syscall(libc_acl_set_permset_mask_np_trampoline_addr, entry, uintptr(mask), 0)
	return int(r1), err
}

// testNativeAbiCall calls the controlled assembly stub to verify C ABI register and buffer semantics.
func testNativeAbiCall(arg uint32, buf unsafe.Pointer) int {
	r1, _, _ := syscall_syscall(test_abi_stub_trampoline_addr, uintptr(arg), uintptr(buf), 0)
	return int(int32(r1))
}
