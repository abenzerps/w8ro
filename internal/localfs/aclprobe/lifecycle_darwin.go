//go:build darwin && arm64

package aclprobe

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"runtime"
	"syscall"
	"unsafe"
)

// CheckLifecycleACL admits no ACL, or the single deny-delete ACE when allowed.
// It deliberately does not use the broader state-file harmless-ACL policy.
func CheckLifecycleACL(ctx context.Context, fd int, allowDenyDelete bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	acl, errno := aclGetFdNp(fd, ACLTypeExtended)
	if acl == 0 {
		if errno == int(syscall.ENOENT) {
			return nil
		}
		return errors.New("lifecycle ACL unavailable")
	}
	defer aclFree(acl)
	size, errno := aclSize(acl)
	if errno != 0 || size < HeaderSize || size > MaxProbeBufferSize {
		return ErrInvalidSize
	}
	buf := make([]byte, size)
	var pin runtime.Pinner
	pin.Pin(&buf[0])
	defer pin.Unpin()
	n, errno := aclCopyExtNative(unsafe.Pointer(&buf[0]), acl, uintptr(size))
	if errno != 0 || n != size {
		return ErrBufferCopyFailed
	}
	return checkLifecycleFilesec(buf, allowDenyDelete)
}

func checkLifecycleFilesec(buf []byte, allowDenyDelete bool) error {
	count, _, unknown, _, _, err := scanFilesec(buf)
	if err != nil {
		return err
	}
	if count == 0 {
		return nil
	}
	if allowDenyDelete && count == 1 && !unknown {
		entry := buf[HeaderSize:]
		everyone := []byte{0xab, 0xcd, 0xef, 0xab, 0xcd, 0xef, 0xab, 0xcd, 0xef, 0xab, 0xcd, 0xef, 0, 0, 0, 12}
		if bytes.Equal(entry[:16], everyone) && binary.LittleEndian.Uint32(entry[16:20]) == KauthAceDeny && binary.LittleEndian.Uint32(entry[20:24]) == 1<<4 {
			return nil
		}
	}
	return errors.New("lifecycle ACL rejected")
}
