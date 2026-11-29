//go:build linux

package openclaw

import (
	"context"
	"errors"
	"os"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/abenzerps/w8ro/internal/posixacl"
)

var errRuntimeACL = errors.New("openclaw: runtime ACL unavailable or unsafe")

type linuxRuntimeACLOps struct {
	open  func(string, int, uint32) (int, error)
	close func(int) error
	fstat func(int, *unix.Stat_t) error
	lstat func(string) (os.FileInfo, error)
	acl   posixacl.Ops
}

func defaultLinuxRuntimeACLOps() linuxRuntimeACLOps {
	return linuxRuntimeACLOps{
		open:  unix.Open,
		close: unix.Close,
		fstat: unix.Fstat,
		lstat: os.Lstat,
		acl:   posixacl.DefaultOps(),
	}
}

func runtimePathACL(path string, info os.FileInfo, _ string) error {
	return runtimePathACLWithOps(path, info, defaultLinuxRuntimeACLOps())
}

func runtimePathACLWithOps(path string, info os.FileInfo, ops linuxRuntimeACLOps) error {
	if info == nil || ops.open == nil || ops.close == nil || ops.fstat == nil || ops.lstat == nil || ops.acl.Geteuid == nil {
		return errRuntimeACL
	}
	// Linux symlinks do not carry POSIX ACL xattrs; parent directory and link
	// ownership checks are already enforced by the path walker.
	if info.Mode()&os.ModeSymlink != 0 {
		return nil
	}
	if !info.IsDir() && !info.Mode().IsRegular() {
		return errRuntimeACL
	}
	flags := unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NOFOLLOW | unix.O_NONBLOCK
	if info.IsDir() {
		flags |= unix.O_DIRECTORY
	}
	fd, err := ops.open(path, flags, 0)
	if err != nil {
		return errRuntimeACL
	}
	defer func() { _ = ops.close(fd) }()

	var st unix.Stat_t
	if err := ops.fstat(fd, &st); err != nil || !linuxStatMatchesInfo(info, &st) {
		return errRuntimeACL
	}
	entries, present, err := posixacl.Read(context.Background(), ops.acl, fd, posixacl.Access)
	if err != nil {
		if !errors.Is(err, unix.ENOTSUP) {
			return errRuntimeACL
		}
		present = false
	}
	if present {
		euid := ops.acl.Geteuid()
		if euid < 0 {
			return errRuntimeACL
		}
		if err := validateLinuxRuntimeACL(entries, uint32(euid), st.Mode); err != nil { //nolint:gosec // Checked nonnegative above.
			return err
		}
	}
	after, err := ops.lstat(path)
	if err != nil || !runtimeMetadataEqual(info, after) {
		return errRuntimeACL
	}
	return nil
}

func linuxStatMatchesInfo(info os.FileInfo, st *unix.Stat_t) bool {
	if info == nil || st == nil {
		return false
	}
	expected, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	if uint64(expected.Dev) != uint64(st.Dev) || expected.Ino != st.Ino ||
		expected.Uid != st.Uid || uint32(expected.Mode) != st.Mode {
		return false
	}
	if !info.IsDir() && (expected.Size != st.Size || expected.Mtim.Sec != st.Mtim.Sec || expected.Mtim.Nsec != st.Mtim.Nsec) {
		return false
	}
	return true
}

func validateLinuxRuntimeACL(entries []posixacl.Entry, euid uint32, mode uint32) error {
	var (
		hasMask       bool
		maskPerm      uint16
		hasGroupObj   bool
		groupObjPerm  uint16
		hasNamedUser  bool
		hasNamedGroup bool
	)
	for _, entry := range entries {
		switch entry.Tag {
		case posixacl.TagMask:
			if hasMask {
				return errRuntimeACL
			}
			hasMask = true
			maskPerm = entry.Perm
		case posixacl.TagGroupObj:
			if hasGroupObj {
				return errRuntimeACL
			}
			hasGroupObj = true
			groupObjPerm = entry.Perm
		case posixacl.TagUser:
			hasNamedUser = true
		case posixacl.TagGroup:
			hasNamedGroup = true
		}
	}
	if (hasNamedUser || hasNamedGroup) && !hasMask {
		return errRuntimeACL
	}
	groupBits := uint16((mode >> 3) & 0x07)
	if hasMask {
		if maskPerm != groupBits {
			return errRuntimeACL
		}
	} else if !hasGroupObj || groupObjPerm != groupBits {
		return errRuntimeACL
	}
	effectiveMask := posixacl.PermAll
	if hasMask {
		effectiveMask = maskPerm
	}
	for _, entry := range entries {
		switch entry.Tag {
		case posixacl.TagUser:
			if entry.ID != 0 && entry.ID != euid && (entry.Perm&effectiveMask&posixacl.PermWrite) != 0 {
				return errRuntimeACL
			}
		case posixacl.TagGroup:
			if (entry.Perm & effectiveMask & posixacl.PermWrite) != 0 {
				return errRuntimeACL
			}
		case posixacl.TagOther:
			if (entry.Perm & posixacl.PermWrite) != 0 {
				return errRuntimeACL
			}
		}
	}
	return nil
}
