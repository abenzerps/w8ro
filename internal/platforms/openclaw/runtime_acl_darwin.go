//go:build darwin

package openclaw

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"runtime"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

var errRuntimeACL = errors.New("openclaw: runtime ACL unavailable or unsafe")

// getattrlist's extended-security attribute is a bounded kauth_filesec. This
// policy admits foreign read/execute and owner/root write, unlike private state
// ACL policy. No shell, identity service, or PATH program participates.
func runtimePathACL(path string, info os.FileInfo, home string) error {
	acl, owner, err := runtimeSecurity(path, info)
	if err != nil {
		return errRuntimeACL
	}
	if len(acl) == 0 {
		return nil
	}
	trusted := [][16]byte{owner} // caller already admitted this node's UID
	// ATTR_CMN_UUID returns the filesystem's UID-to-UUID mapping. Read only
	// metadata from known root/current-UID nodes to admit both trusted principals.
	identityPaths := []string{"/"}
	if home != "" {
		identityPaths = append(identityPaths, home)
	}
	for _, identityPath := range identityPaths {
		identityInfo, err := os.Lstat(identityPath)
		if err != nil || identityInfo.Mode()&os.ModeSymlink != 0 {
			continue
		}
		st, ok := identityInfo.Sys().(*syscall.Stat_t)
		if !ok || !runtimeOwnerAllowed(st.Uid, uint32(os.Geteuid())) {
			continue
		}
		_, id, err := runtimeSecurity(identityPath, identityInfo)
		if err == nil {
			trusted = append(trusted, id)
		}
	}
	return validateRuntimeACL(acl, trusted)
}

func runtimeSecurity(path string, info os.FileInfo) ([]byte, [16]byte, error) {
	var owner [16]byte
	flags := unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NOFOLLOW | unix.O_NONBLOCK
	if info.Mode()&os.ModeSymlink != 0 {
		flags = (flags &^ unix.O_NOFOLLOW) | unix.O_SYMLINK
	}
	fd, err := unix.Open(path, flags, 0)
	if err != nil {
		return nil, owner, errRuntimeACL
	}
	file := os.NewFile(uintptr(fd), "")
	defer func() { _ = file.Close() }()
	opened, err := file.Stat()
	if err != nil || !runtimeMetadataEqual(info, opened) {
		return nil, owner, errRuntimeACL
	}
	attrs := unix.Attrlist{Bitmapcount: 5, Commonattr: unix.ATTR_CMN_EXTENDED_SECURITY | unix.ATTR_CMN_UUID}
	buf := make([]byte, 4096)
	var errno syscall.Errno
	if info.Mode()&os.ModeSymlink != 0 {
		// Darwin rejects fgetattrlist on O_SYMLINK descriptors. Inspect the
		// link itself with FSOPT_NOFOLLOW and revalidate its descriptor identity.
		name, err := unix.BytePtrFromString(path)
		if err != nil {
			return nil, owner, errRuntimeACL
		}
		_, _, errno = unix.Syscall6(unix.SYS_GETATTRLIST, uintptr(unsafe.Pointer(name)), uintptr(unsafe.Pointer(&attrs)), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), unix.FSOPT_NOFOLLOW, 0) //nolint:staticcheck // The Darwin ABI probe intentionally uses the raw syscall to preserve the existing harness/ACL contract.
		runtime.KeepAlive(name)
	} else {
		_, _, errno = unix.Syscall6(unix.SYS_FGETATTRLIST, uintptr(fd), uintptr(unsafe.Pointer(&attrs)), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), 0, 0) //nolint:staticcheck // The Darwin ABI probe intentionally uses the raw syscall to preserve the existing harness/ACL contract.
	}
	runtime.KeepAlive(file)
	if errno != 0 {
		return nil, owner, errRuntimeACL
	}
	// length, attrreference_t, owner UUID, then variable extended security.
	n := int(binary.LittleEndian.Uint32(buf[:4]))
	if n < 28 || n > len(buf) {
		return nil, owner, errRuntimeACL
	}
	copy(owner[:], buf[12:28])
	start := int64(4) + int64(int32(binary.LittleEndian.Uint32(buf[4:8])))
	size := int64(binary.LittleEndian.Uint32(buf[8:12]))
	if size != 0 && (start < 28 || start+size > int64(n)) {
		return nil, owner, errRuntimeACL
	}
	after, err := os.Lstat(path)
	if err != nil || !runtimeMetadataEqual(info, after) {
		return nil, owner, errRuntimeACL
	}
	if size == 0 {
		return nil, owner, nil
	}
	return buf[start : start+size], owner, nil
}

func validateRuntimeACL(acl []byte, trusted [][16]byte) error {
	if len(acl) == 0 {
		return nil
	}
	if len(acl) < 44 || binary.LittleEndian.Uint32(acl[:4]) != 0x012cc16d {
		return errRuntimeACL
	}
	count := binary.LittleEndian.Uint32(acl[36:40])
	if binary.LittleEndian.Uint32(acl[40:44]) & ^uint32(1<<17) != 0 {
		return errRuntimeACL
	}
	if count == 0xffffffff && len(acl) == 44 {
		return nil
	}
	if count > 128 || len(acl) != 44+24*int(count) {
		return errRuntimeACL
	}
	const writeRights = uint32(1<<2 | 1<<4 | 1<<5 | 1<<6 | 1<<8 | 1<<10 | 1<<12 | 1<<13)
	for pos := 44; pos < len(acl); pos += 24 {
		flags := binary.LittleEndian.Uint32(acl[pos+16 : pos+20])
		rights := binary.LittleEndian.Uint32(acl[pos+20 : pos+24])
		kind := flags & 15
		if (kind != 1 && kind != 2) || flags & ^uint32(0x1ff) != 0 || rights & ^uint32(0x00103ffe) != 0 {
			return errRuntimeACL
		}
		if kind != 1 || rights&writeRights == 0 {
			continue
		}
		allowed := false
		for _, id := range trusted {
			if id != [16]byte{} && bytes.Equal(acl[pos:pos+16], id[:]) {
				allowed = true
			}
		}
		if !allowed {
			return errRuntimeACL
		}
	}
	return nil
}
