//go:build evidence && darwin && arm64

// Retained under the evidence build tag for Darwin ACL test trampolines excluded from release binaries.

#include "textflag.h"

TEXT libc_acl_set_fd_np_trampoline<>(SB),NOSPLIT,$0-0
	JMP libc_acl_set_fd_np(SB)
GLOBL ·libc_acl_set_fd_np_trampoline_addr(SB), RODATA, $8
DATA ·libc_acl_set_fd_np_trampoline_addr(SB)/8, $libc_acl_set_fd_np_trampoline<>(SB)

TEXT libc_acl_init_trampoline<>(SB),NOSPLIT,$0-0
	JMP libc_acl_init(SB)
GLOBL ·libc_acl_init_trampoline_addr(SB), RODATA, $8
DATA ·libc_acl_init_trampoline_addr(SB)/8, $libc_acl_init_trampoline<>(SB)

TEXT libc_acl_create_entry_trampoline<>(SB),NOSPLIT,$0-0
	JMP libc_acl_create_entry(SB)
GLOBL ·libc_acl_create_entry_trampoline_addr(SB), RODATA, $8
DATA ·libc_acl_create_entry_trampoline_addr(SB)/8, $libc_acl_create_entry_trampoline<>(SB)

TEXT libc_acl_set_tag_type_trampoline<>(SB),NOSPLIT,$0-0
	JMP libc_acl_set_tag_type(SB)
GLOBL ·libc_acl_set_tag_type_trampoline_addr(SB), RODATA, $8
DATA ·libc_acl_set_tag_type_trampoline_addr(SB)/8, $libc_acl_set_tag_type_trampoline<>(SB)

TEXT libc_acl_set_qualifier_trampoline<>(SB),NOSPLIT,$0-0
	JMP libc_acl_set_qualifier(SB)
GLOBL ·libc_acl_set_qualifier_trampoline_addr(SB), RODATA, $8
DATA ·libc_acl_set_qualifier_trampoline_addr(SB)/8, $libc_acl_set_qualifier_trampoline<>(SB)

TEXT libc_acl_get_flagset_np_trampoline<>(SB),NOSPLIT,$0-0
	JMP libc_acl_get_flagset_np(SB)
GLOBL ·libc_acl_get_flagset_np_trampoline_addr(SB), RODATA, $8
DATA ·libc_acl_get_flagset_np_trampoline_addr(SB)/8, $libc_acl_get_flagset_np_trampoline<>(SB)

TEXT libc_acl_add_flag_np_trampoline<>(SB),NOSPLIT,$0-0
	JMP libc_acl_add_flag_np(SB)
GLOBL ·libc_acl_add_flag_np_trampoline_addr(SB), RODATA, $8
DATA ·libc_acl_add_flag_np_trampoline_addr(SB)/8, $libc_acl_add_flag_np_trampoline<>(SB)

TEXT libc_acl_set_permset_mask_np_trampoline<>(SB),NOSPLIT,$0-0
	JMP libc_acl_set_permset_mask_np(SB)
GLOBL ·libc_acl_set_permset_mask_np_trampoline_addr(SB), RODATA, $8
DATA ·libc_acl_set_permset_mask_np_trampoline_addr(SB)/8, $libc_acl_set_permset_mask_np_trampoline<>(SB)

TEXT test_c_abi_stub<>(SB),NOSPLIT,$0-0
	MOVD	$0x8000cafe, R2
	CMPW	R0, R2
	BNE	abi_mismatch
	MOVD	$0x0706050403020100, R2
	MOVD	R2, 0(R1)
	MOVD	$0x0f0e0d0c0b0a0908, R2
	MOVD	R2, 8(R1)
	MOVD	$0xdeadbeef00000016, R0
	RET

abi_mismatch:
	MOVD	$0xdeadbeef00000002, R0
	RET

TEXT test_abi_stub_trampoline<>(SB),NOSPLIT,$0-0
	JMP test_c_abi_stub<>(SB)
GLOBL ·test_abi_stub_trampoline_addr(SB), RODATA, $8
DATA ·test_abi_stub_trampoline_addr(SB)/8, $test_abi_stub_trampoline<>(SB)
