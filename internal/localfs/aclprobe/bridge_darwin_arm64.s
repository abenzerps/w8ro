//go:build darwin && arm64

#include "textflag.h"

TEXT libc_acl_get_fd_np_trampoline<>(SB),NOSPLIT,$0-0
	JMP libc_acl_get_fd_np(SB)
GLOBL ·libc_acl_get_fd_np_trampoline_addr(SB), RODATA, $8
DATA ·libc_acl_get_fd_np_trampoline_addr(SB)/8, $libc_acl_get_fd_np_trampoline<>(SB)

TEXT libc_acl_size_trampoline<>(SB),NOSPLIT,$0-0
	JMP libc_acl_size(SB)
GLOBL ·libc_acl_size_trampoline_addr(SB), RODATA, $8
DATA ·libc_acl_size_trampoline_addr(SB)/8, $libc_acl_size_trampoline<>(SB)

TEXT libc_acl_copy_ext_native_trampoline<>(SB),NOSPLIT,$0-0
	JMP libc_acl_copy_ext_native(SB)
GLOBL ·libc_acl_copy_ext_native_trampoline_addr(SB), RODATA, $8
DATA ·libc_acl_copy_ext_native_trampoline_addr(SB)/8, $libc_acl_copy_ext_native_trampoline<>(SB)

TEXT libc_acl_free_trampoline<>(SB),NOSPLIT,$0-0
	JMP libc_acl_free(SB)
GLOBL ·libc_acl_free_trampoline_addr(SB), RODATA, $8
DATA ·libc_acl_free_trampoline_addr(SB)/8, $libc_acl_free_trampoline<>(SB)

TEXT libc_mbr_uid_to_uuid_trampoline<>(SB),NOSPLIT,$0-0
	JMP libc_mbr_uid_to_uuid(SB)
GLOBL ·libc_mbr_uid_to_uuid_trampoline_addr(SB), RODATA, $8
DATA ·libc_mbr_uid_to_uuid_trampoline_addr(SB)/8, $libc_mbr_uid_to_uuid_trampoline<>(SB)
