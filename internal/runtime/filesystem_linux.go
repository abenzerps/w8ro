//go:build linux

package runtime

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/abenzerps/w8ro/internal/fsperm"
	"github.com/abenzerps/w8ro/internal/posixacl"
)

const (
	unitTempPrefix      = "." + UnitName + ".tmp-"
	maxUnitTempAttempts = 8
)

// openHomeDirectory resolves $HOME descriptor-relative from "/": strict
// ancestors of $HOME may traverse a root-owned symlink only when both the link
// and every resolved target component are root-owned and safe; $HOME itself
// and everything beneath it are always opened with O_NOFOLLOW. The returned
// descriptor is the single inode that is both validated and used for the
// cross-process lock.
func openHomeDirectory(home string) (int, error) {
	fd, _, err := openHomeDirectoryResolved(context.Background(), home)
	return fd, err
}

func openHomeDirectoryResolved(ctx context.Context, home string) (int, string, error) {
	if !validHomePath(home) {
		return -1, "", runtimeError(CodeInvalid)
	}
	current, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, "", runtimeError(CodeUnavailable)
	}
	canonical := "/"
	trimmed := strings.TrimPrefix(home, "/")
	components := strings.Split(trimmed, "/")
	for index, component := range components {
		if component == "" || component == "." || component == ".." {
			_ = unix.Close(current)
			return -1, "", runtimeError(CodeInvalid)
		}
		if index < len(components)-1 {
			var entry unix.Stat_t
			if err := unix.Fstatat(current, component, &entry, unix.AT_SYMLINK_NOFOLLOW); err != nil {
				_ = unix.Close(current)
				return -1, "", runtimeError(CodeUnavailable)
			}
			if entry.Mode&unix.S_IFMT == unix.S_IFLNK {
				if entry.Uid != 0 {
					_ = unix.Close(current)
					return -1, "", runtimeError(CodeConflict)
				}
				next, resolvedPath, resolveErr := resolveRootAncestorSymlink(ctx, current, canonical, component, entry, 0)
				_ = unix.Close(current)
				if resolveErr != nil {
					return -1, "", resolveErr
				}
				current = next
				canonical = resolvedPath
				continue
			}
			next, err := unix.Openat(
				current,
				component,
				unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC,
				0,
			)
			_ = unix.Close(current)
			if err != nil {
				if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
					return -1, "", runtimeError(CodeConflict)
				}
				return -1, "", runtimeError(CodeUnavailable)
			}
			var opened unix.Stat_t
			if err := unix.Fstat(next, &opened); err != nil ||
				opened.Dev != entry.Dev || opened.Ino != entry.Ino {
				_ = unix.Close(next)
				return -1, "", runtimeError(CodeConflict)
			}
			current = next
			canonical = filepath.Join(canonical, component)
			continue
		}
		next, err := unix.Openat(
			current,
			component,
			unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC,
			0,
		)
		_ = unix.Close(current)
		if err != nil {
			if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
				return -1, "", runtimeError(CodeConflict)
			}
			return -1, "", runtimeError(CodeUnavailable)
		}
		current = next
		canonical = filepath.Join(canonical, component)
	}
	return current, canonical, nil
}

func resolveRootAncestorSymlink(
	ctx context.Context,
	parentFD int,
	prefix string,
	name string,
	entry unix.Stat_t,
	depth int,
) (int, string, error) {
	if depth >= 32 {
		return -1, "", runtimeError(CodeConflict)
	}
	buffer := make([]byte, 4097)
	n, err := unix.Readlinkat(parentFD, name, buffer)
	if err != nil || n <= 0 || n >= len(buffer) {
		return -1, "", runtimeError(CodeConflict)
	}
	target := string(buffer[:n])
	for _, part := range strings.Split(target, "/") {
		if part == ".." {
			return -1, "", runtimeError(CodeConflict)
		}
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(prefix, target)
	}
	resolvedStat, resolvedPath, err := checkTrustedRootDirectoryPath(ctx, target, depth+1)
	if err != nil || resolvedStat.Uid != 0 {
		return -1, "", runtimeError(CodeConflict)
	}
	var after unix.Stat_t
	if err := unix.Fstatat(parentFD, name, &after, unix.AT_SYMLINK_NOFOLLOW); err != nil ||
		after.Dev != entry.Dev || after.Ino != entry.Ino || after.Uid != entry.Uid || after.Mode != entry.Mode {
		return -1, "", runtimeError(CodeConflict)
	}
	next, err := unix.Openat(parentFD, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, "", runtimeError(CodeConflict)
	}
	var opened unix.Stat_t
	if err := unix.Fstat(next, &opened); err != nil ||
		opened.Dev != resolvedStat.Dev || opened.Ino != resolvedStat.Ino ||
		opened.Uid != 0 || !safeRootAncestorDirectory(opened) ||
		validateRootAncestorACL(ctx, next) != nil {
		_ = unix.Close(next)
		return -1, "", runtimeError(CodeConflict)
	}
	return next, resolvedPath, nil
}

func checkTrustedRootDirectoryPath(ctx context.Context, path string, depth int) (unix.Stat_t, string, error) {
	if depth >= 32 || !filepath.IsAbs(path) {
		return unix.Stat_t{}, "", runtimeError(CodeConflict)
	}
	fd, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return unix.Stat_t{}, "", runtimeError(CodeConflict)
	}
	defer func() { _ = unix.Close(fd) }()
	canonical := "/"
	for _, name := range strings.Split(strings.TrimPrefix(path, "/"), "/") {
		if name == "" || name == "." {
			continue
		}
		if name == ".." {
			return unix.Stat_t{}, "", runtimeError(CodeConflict)
		}
		var entry unix.Stat_t
		if err := unix.Fstatat(fd, name, &entry, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return unix.Stat_t{}, "", runtimeError(CodeConflict)
		}
		if entry.Mode&unix.S_IFMT == unix.S_IFLNK {
			if entry.Uid != 0 {
				return unix.Stat_t{}, "", runtimeError(CodeConflict)
			}
			next, resolvedPath, resolveErr := resolveRootAncestorSymlink(ctx, fd, canonical, name, entry, depth)
			if resolveErr != nil {
				return unix.Stat_t{}, "", resolveErr
			}
			_ = unix.Close(fd)
			fd = next
			canonical = resolvedPath
			continue
		}
		next, err := unix.Openat(fd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return unix.Stat_t{}, "", runtimeError(CodeConflict)
		}
		var opened unix.Stat_t
		if err := unix.Fstat(next, &opened); err != nil ||
			opened.Dev != entry.Dev || opened.Ino != entry.Ino ||
			opened.Uid != 0 || !safeRootAncestorDirectory(opened) ||
			validateRootAncestorACL(ctx, next) != nil {
			_ = unix.Close(next)
			return unix.Stat_t{}, "", runtimeError(CodeConflict)
		}
		_ = unix.Close(fd)
		fd = next
		canonical = filepath.Join(canonical, name)
	}
	var finalStat unix.Stat_t
	if err := unix.Fstat(fd, &finalStat); err != nil || finalStat.Uid != 0 || !safeRootAncestorDirectory(finalStat) {
		return unix.Stat_t{}, "", runtimeError(CodeConflict)
	}
	return finalStat, canonical, nil
}

func safeRootAncestorDirectory(stat unix.Stat_t) bool {
	if stat.Mode&unix.S_IFMT != unix.S_IFDIR || stat.Uid != 0 || stat.Mode&0o200 == 0 {
		return false
	}
	mode := stat.Mode & 0o7777
	if mode == 0o1777 {
		return true
	}
	return mode&0o7000 == 0 && mode&0o022 == 0
}

func validateRootAncestorACL(ctx context.Context, fd int) error {
	ops := posixacl.DefaultOps()
	for _, attr := range []posixacl.Attr{posixacl.Access, posixacl.Default} {
		_, present, err := posixacl.Read(ctx, ops, fd, attr)
		if err != nil {
			if errors.Is(err, posixacl.ErrUnsupported) {
				continue
			}
			return mapRuntimeACLError(err)
		}
		if present {
			return runtimeError(CodeConflict)
		}
	}
	return nil
}

// validateHomeDirectory applies the owner/type/mode/ACL/identity checks to the
// already-open home descriptor.
func validateHomeDirectory(ctx context.Context, fd int, euid uint32, policy fsperm.Policy) error {
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return runtimeError(CodeUnavailable)
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFDIR {
		return runtimeError(CodeConflict)
	}
	if stat.Uid != euid {
		return runtimeError(CodeConflict)
	}
	mode := stat.Mode & 0o7777
	if !runtimePermission(mode, stat.Gid, policy).Allowed || mode&0o700 != 0o700 {
		return runtimeError(CodeConflict)
	}
	return validateRuntimeACLRead(ctx, fd, mode, euid, runtimePermission(mode, stat.Gid, policy).GroupWrite)
}

func openChildDirectory(parentFD int, name string) (int, bool, error) {
	fd, err := unix.Openat(
		parentFD,
		name,
		unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC,
		0,
	)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return -1, false, nil
		}
		if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
			return -1, false, runtimeError(CodeConflict)
		}
		return -1, false, runtimeError(CodeUnavailable)
	}
	return fd, true, nil
}

func validateRuntimeDirectory(ctx context.Context, fd int, euid uint32, policy fsperm.Policy) error {
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return runtimeError(CodeUnavailable)
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFDIR {
		return runtimeError(CodeConflict)
	}
	if stat.Uid != euid {
		return runtimeError(CodeConflict)
	}
	mode := stat.Mode & 0o7777
	if !runtimePermission(mode, stat.Gid, policy).Allowed || mode&0o700 != 0o700 {
		return runtimeError(CodeConflict)
	}
	return validateRuntimeACLRead(ctx, fd, mode, euid, runtimePermission(mode, stat.Gid, policy).GroupWrite)
}

// validateOwnerWritableComponent validates an intermediate path component of
// the binary location: descriptor directory, EUID-owned, group/other write
// closed.
func validateOwnerWritableComponent(ctx context.Context, fd int, euid uint32, policy fsperm.Policy, ops posixacl.Ops) error {
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return runtimeError(CodeUnavailable)
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFDIR {
		return runtimeError(CodeConflict)
	}
	if stat.Uid != euid {
		return runtimeError(CodeConflict)
	}
	if !runtimePermission(stat.Mode, stat.Gid, policy).Allowed {
		return runtimeError(CodeConflict)
	}
	if err := fsperm.CheckPrivateAccess(ctx, ops, fd, stat.Mode); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		return &Error{code: CodeConflict, cause: err}
	}
	return nil
}

func validateRuntimeACLRead(ctx context.Context, fd int, mode uint32, euid uint32, groupWrite bool) error {
	ops := posixacl.DefaultOps()
	entries, present, err := posixacl.Read(ctx, ops, fd, posixacl.Access)
	if err != nil {
		return mapRuntimeACLError(err)
	}
	if present {
		if err := evaluateRuntimeACLRead(entries, mode, euid, groupWrite); err != nil {
			return err
		}
	}
	defaultEntries, presentDefault, err := posixacl.Read(ctx, ops, fd, posixacl.Default)
	if err != nil {
		return mapRuntimeACLError(err)
	}
	if presentDefault {
		for _, entry := range defaultEntries {
			if entry.Tag == posixacl.TagUser || entry.Tag == posixacl.TagGroup {
				return &Error{code: CodeConflict, cause: &fsperm.NamedACLViolation{}}
			}
		}
		return runtimeError(CodeConflict)
	}
	return nil
}

// evaluateRuntimeACLRead is the runtime directory/file read policy: the
// descriptor mode group-class bits must match the ACL mask when present (else
// the group entry) exactly, owner and other entries must match the mode bits,
// foreign effective write must be closed, and an EUID named entry may not
// exceed the owner bits. Read and search remain free.
func evaluateRuntimeACLRead(entries []posixacl.Entry, mode uint32, euid uint32, groupWrite bool) error {
	ownerBits := uint16((mode >> 6) & 0o7)
	groupBits := uint16((mode >> 3) & 0o7)
	otherBits := uint16(mode & 0o7)
	var (
		userObj  *posixacl.Entry
		groupObj *posixacl.Entry
		other    *posixacl.Entry
		mask     *posixacl.Entry
	)
	namedUsers := make([]posixacl.Entry, 0, 4)
	namedGroups := make([]posixacl.Entry, 0, 4)
	for index := range entries {
		entry := &entries[index]
		switch entry.Tag {
		case posixacl.TagUserObj:
			userObj = entry
		case posixacl.TagGroupObj:
			groupObj = entry
		case posixacl.TagOther:
			other = entry
		case posixacl.TagMask:
			mask = entry
		case posixacl.TagUser:
			namedUsers = append(namedUsers, *entry)
		case posixacl.TagGroup:
			namedGroups = append(namedGroups, *entry)
		}
	}
	if userObj == nil || groupObj == nil || other == nil {
		return runtimeError(CodeConflict)
	}
	if userObj.Perm != ownerBits || other.Perm != otherBits {
		return runtimeError(CodeConflict)
	}
	if mask != nil {
		if mask.Perm != groupBits {
			return runtimeError(CodeConflict)
		}
	} else if groupObj.Perm != groupBits {
		return runtimeError(CodeConflict)
	}
	var maskValue uint16
	if mask != nil {
		maskValue = mask.Perm
	} else {
		maskValue = groupObj.Perm
	}
	for _, user := range namedUsers {
		effective := user.Perm & maskValue
		if groupWrite && mode&0o020 != 0 && effective&posixacl.PermWrite != 0 {
			return &Error{code: CodeConflict, cause: &fsperm.NamedACLViolation{}}
		}
		if user.ID == euid {
			if effective&^ownerBits != 0 {
				return &Error{code: CodeConflict, cause: &fsperm.NamedACLViolation{}}
			}
			continue
		}
		if effective&posixacl.PermWrite != 0 {
			return &Error{code: CodeConflict, cause: &fsperm.NamedACLViolation{}}
		}
	}
	if groupObj.Perm&maskValue&posixacl.PermWrite != 0 && !groupWrite {
		return runtimeError(CodeConflict)
	}
	for _, group := range namedGroups {
		if group.Perm&maskValue&posixacl.PermWrite != 0 {
			return &Error{code: CodeConflict, cause: &fsperm.NamedACLViolation{}}
		}
	}
	return nil
}

// evaluateOwnerOnlyACLRead is the owner-only policy for the unit file: nothing
// beyond owner bits may exist at all when an ACL is present.
func evaluateOwnerOnlyACLRead(entries []posixacl.Entry, mode uint32) error {
	ownerBits := uint16((mode >> 6) & 0o7)
	var (
		userObj  *posixacl.Entry
		groupObj *posixacl.Entry
		other    *posixacl.Entry
		mask     *posixacl.Entry
	)
	hasNamed := false
	for index := range entries {
		entry := &entries[index]
		switch entry.Tag {
		case posixacl.TagUserObj:
			userObj = entry
		case posixacl.TagGroupObj:
			groupObj = entry
		case posixacl.TagOther:
			other = entry
		case posixacl.TagUser, posixacl.TagGroup:
			hasNamed = true
		case posixacl.TagMask:
			mask = entry
		}
	}
	if userObj == nil || groupObj == nil || other == nil {
		return runtimeError(CodeConflict)
	}
	if userObj.Perm != ownerBits || groupObj.Perm != 0 || other.Perm != 0 {
		return runtimeError(CodeConflict)
	}
	if mask != nil && mask.Perm != uint16(mode>>3&7) {
		return runtimeError(CodeConflict)
	}
	if hasNamed {
		return &Error{code: CodeConflict, cause: &fsperm.NamedACLViolation{}}
	}
	if mask != nil {
		return runtimeError(CodeConflict)
	}
	return nil
}

func validateOwnerOnlyACL(ctx context.Context, fd int, mode uint32) error {
	entries, present, err := posixacl.Read(ctx, posixacl.DefaultOps(), fd, posixacl.Access)
	if err != nil {
		return mapRuntimeACLError(err)
	}
	if !present {
		return nil
	}
	return evaluateOwnerOnlyACLRead(entries, mode)
}

func validateBinaryACL(ctx context.Context, fd int, mode uint32, euid uint32, groupWrite bool) error {
	entries, present, err := posixacl.Read(ctx, posixacl.DefaultOps(), fd, posixacl.Access)
	if err != nil {
		return mapRuntimeACLError(err)
	}
	if present {
		if err := evaluateRuntimeACLRead(entries, mode, euid, groupWrite); err != nil {
			return err
		}
	}
	_, presentDefault, err := posixacl.Read(ctx, posixacl.DefaultOps(), fd, posixacl.Default)
	if err != nil {
		return mapRuntimeACLError(err)
	}
	if presentDefault {
		return runtimeError(CodeConflict)
	}
	return nil
}

func mapRuntimeACLError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if errors.Is(err, unix.EINTR) {
		return runtimeError(CodeConflict)
	}
	if errors.Is(err, posixacl.ErrUnsupported) || errors.Is(err, posixacl.ErrMalformed) {
		return runtimeError(CodeConflict)
	}
	return runtimeError(CodeUnavailable)
}

func acquireHomeLock(ctx context.Context, fd int, exclusive bool, timeoutCode Code) error {
	operation := unix.LOCK_SH
	if exclusive {
		operation = unix.LOCK_EX
	}
	deadline := time.Now().Add(lockAcquireDeadline)
	for {
		err := unix.Flock(fd, operation|unix.LOCK_NB)
		if err == nil {
			return nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EAGAIN) {
			return runtimeError(CodeUnavailable)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if time.Now().After(deadline) {
			return runtimeError(timeoutCode)
		}
		timer := time.NewTimer(lockAcquireInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func syncDirectoryFD(fd int) error {
	if err := unix.Fsync(fd); err != nil {
		return runtimeError(CodeUncertain)
	}
	return nil
}

func createUnitTemp(userFD int) (string, int, error) {
	for attempt := 0; attempt < maxUnitTempAttempts; attempt++ {
		name, err := randomUnitTempName()
		if err != nil {
			return "", -1, runtimeError(CodeUnavailable)
		}
		fd, err := unix.Openat(
			userFD,
			name,
			unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC,
			0o600,
		)
		if err == nil {
			return name, fd, nil
		}
		if errors.Is(err, unix.EEXIST) {
			continue
		}
		return "", -1, runtimeError(CodeUnavailable)
	}
	return "", -1, runtimeError(CodeUnavailable)
}

func randomUnitTempName() (string, error) {
	var entropy [8]byte
	if _, err := rand.Read(entropy[:]); err != nil {
		return "", err
	}
	return unitTempPrefix + hex.EncodeToString(entropy[:]), nil
}

// unitTempSeal captures the descriptor identity of a freshly created unit temp
// file. The seal is re-verified by name before publish and before any cleanup
// unlink, so a swapped or foreign node is never touched.
func unitTempSeal(fd int) (fileIdentity, error) {
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return fileIdentity{}, runtimeError(CodeUnavailable)
	}
	return fileIdentity{device: stat.Dev, inode: stat.Ino}, nil
}

// verifyUnitTempSeal reports whether the named node is exactly the sealed unit
// temp: same device and inode, owned by uid, regular, exactly 0600 with a
// single link and owner-only ACL state. A swapped, foreign or unverifiable node
// is never reported as verified.
func verifyUnitTempSeal(
	ctx context.Context,
	userFD int,
	name string,
	seal fileIdentity,
	uid int,
) (verified bool, absent bool, err error) {
	var stat unix.Stat_t
	statErr := unix.Fstatat(userFD, name, &stat, unix.AT_SYMLINK_NOFOLLOW)
	if statErr != nil {
		if errors.Is(statErr, unix.ENOENT) {
			return false, true, nil
		}
		return false, false, runtimeError(CodeUnavailable)
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFREG ||
		stat.Mode&0o7777 != 0o600 ||
		stat.Nlink != 1 ||
		int(stat.Uid) != uid {
		return false, false, nil
	}
	identity := fileIdentity{device: stat.Dev, inode: stat.Ino}
	if identity != seal {
		return false, false, nil
	}
	fd, openErr := unix.Openat(
		userFD,
		name,
		unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC,
		0,
	)
	if openErr != nil {
		return false, false, runtimeError(CodeUnavailable)
	}
	defer func() { _ = unix.Close(fd) }()
	var opened unix.Stat_t
	if fstatErr := unix.Fstat(fd, &opened); fstatErr != nil {
		return false, false, runtimeError(CodeUnavailable)
	}
	if opened.Dev != stat.Dev || opened.Ino != stat.Ino {
		return false, false, nil
	}
	if aclErr := validateOwnerOnlyACL(ctx, fd, stat.Mode&0o7777); aclErr != nil {
		// A typed ACL, probe or cancellation failure keeps its own class; the
		// node is still never reported as verified and is never unlinked.
		return false, false, aclErr
	}
	return true, false, nil
}

func writeAllFD(fd int, value []byte) error {
	for len(value) > 0 {
		written, err := unix.Write(fd, value)
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			return runtimeError(CodeUnavailable)
		}
		if written <= 0 {
			return runtimeError(CodeUnavailable)
		}
		value = value[written:]
	}
	return nil
}

func unlinkExact(dirFD int, name string) error {
	if err := unix.Unlinkat(dirFD, name, 0); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil
		}
		return runtimeError(CodeUnavailable)
	}
	return nil
}

// requireNoDropInNamespace fails closed when the unit drop-in namespace exists
// on disk as any node, including an empty directory.
func requireNoDropInNamespace(userFD int) error {
	if userFD < 0 {
		return nil
	}
	var stat unix.Stat_t
	err := unix.Fstatat(userFD, dropInDirName, &stat, unix.AT_SYMLINK_NOFOLLOW)
	if err == nil {
		return runtimeError(CodeConflict)
	}
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	return runtimeError(CodeUnavailable)
}

func runtimePermission(mode, gid uint32, policy fsperm.Policy) fsperm.Decision {
	return fsperm.Admit(mode, gid, fsperm.ScopeOwned, policy)
}

func withPermissionPath(err error, path string, fd int, policy fsperm.Policy) error {
	if err == nil {
		return nil
	}
	var st unix.Stat_t
	if unix.Fstat(fd, &st) == nil && st.Uid == policy.Owner && !fsperm.Admit(st.Mode, st.Gid, fsperm.ScopeOwned, policy).Allowed {
		return &Error{code: CodeConflict, cause: &fsperm.Violation{Path: path}}
	}
	var named *fsperm.NamedACLViolation
	if errors.As(err, &named) && named != nil && named.Scope == fsperm.ScopeOwned &&
		st.Uid == policy.Owner && st.Mode&unix.S_IFMT == unix.S_IFDIR &&
		fsperm.Admit(st.Mode, st.Gid, fsperm.ScopeOwned, policy).Allowed {
		return &Error{code: CodeConflict, cause: errors.Join(&fsperm.NamedACLViolation{Path: path}, err)}
	}
	return err
}
