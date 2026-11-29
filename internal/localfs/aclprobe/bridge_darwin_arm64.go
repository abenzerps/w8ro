//go:build darwin && arm64

package aclprobe

import (
	"unsafe"
)

// Libc dynamic imports from /usr/lib/libSystem.B.dylib
// Reader operations
//go:cgo_import_dynamic libc_acl_get_fd_np acl_get_fd_np "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_acl_size acl_size "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_acl_copy_ext_native acl_copy_ext_native "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_acl_free acl_free "/usr/lib/libSystem.B.dylib"

// Identity resolution operations
//go:cgo_import_dynamic libc_mbr_uid_to_uuid mbr_uid_to_uuid "/usr/lib/libSystem.B.dylib"

var (
	libc_acl_get_fd_np_trampoline_addr       uintptr
	libc_acl_size_trampoline_addr            uintptr
	libc_acl_copy_ext_native_trampoline_addr uintptr
	libc_acl_free_trampoline_addr            uintptr
	libc_mbr_uid_to_uuid_trampoline_addr     uintptr
)

//go:linkname syscall_syscall syscall.syscall
func syscall_syscall(fn, a1, a2, a3 uintptr) (r1, r2 uintptr, err int)

//go:linkname syscall_syscallPtr syscall.syscallPtr
func syscall_syscallPtr(fn, a1, a2, a3 uintptr) (r1, r2 uintptr, err int)

// Reader wrappers
func aclGetFdNp(fd int, aclType int) (uintptr, int) {
	r1, _, err := syscall_syscallPtr(libc_acl_get_fd_np_trampoline_addr, uintptr(fd), uintptr(aclType), 0)
	return r1, err
}

func aclSize(acl uintptr) (int, int) {
	r1, _, err := syscall_syscall(libc_acl_size_trampoline_addr, acl, 0, 0)
	return int(r1), err
}

func aclCopyExtNative(buf unsafe.Pointer, acl uintptr, size uintptr) (int, int) {
	r1, _, err := syscall_syscall(libc_acl_copy_ext_native_trampoline_addr, uintptr(buf), acl, size)
	return int(r1), err
}

func aclFree(obj uintptr) int {
	r1, _, _ := syscall_syscall(libc_acl_free_trampoline_addr, obj, 0, 0)
	return int(r1)
}

// mbrUidToUuid translates a 32-bit user ID into a 16-byte UUID buffer.
// It returns 0 on success, or a positive errno code on failure.
func mbrUidToUuid(uid uint32, uuidPtr unsafe.Pointer) int {
	r1, _, _ := syscall_syscall(libc_mbr_uid_to_uuid_trampoline_addr, uintptr(uid), uintptr(uuidPtr), 0)
	return int(int32(r1))
}
