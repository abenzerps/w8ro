//go:build darwin

package runtime

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"syscall"

	"golang.org/x/sys/unix"
)

type plistPresence uint8

const (
	plistAbsent plistPresence = iota
	plistExact
)

func (adapter *Adapter) validateOpenLaunchAgentsDirectory(ctx context.Context, file *os.File) (os.FileInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil {
		return nil, runtimeError(CodeUnavailable)
	}
	if err := validateOwnedDirectory(info, adapter.uid, false); err != nil {
		return nil, err
	}
	if err := checkLaunchAgentsACL(ctx, int(file.Fd())); err != nil {
		return nil, err
	}
	return info, nil
}

func (adapter *Adapter) openValidatedLaunchAgentsDirectory(ctx context.Context) (*os.File, os.FileInfo, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, false, err
	}
	fd, err := unix.Open(adapter.launchAgentsPath, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil, nil, false, nil
		}
		if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
			return nil, nil, false, runtimeError(CodeConflict)
		}
		if errors.Is(err, unix.EACCES) {
			if info, statErr := os.Lstat(adapter.launchAgentsPath); statErr == nil {
				if valErr := validateOwnedDirectory(info, adapter.uid, false); valErr != nil {
					return nil, nil, true, valErr
				}
			}
		}
		return nil, nil, false, runtimeError(CodeUnavailable)
	}
	file := os.NewFile(uintptr(fd), adapter.launchAgentsPath)
	info, err := adapter.validateOpenLaunchAgentsDirectory(ctx, file)
	if err != nil {
		_ = file.Close()
		return nil, nil, true, err
	}
	return file, info, true, nil
}

func (adapter *Adapter) inspectPlist(ctx context.Context) (plistPresence, fileIdentity, error) {
	dirFile, _, exists, err := adapter.openValidatedLaunchAgentsDirectory(ctx)
	if err != nil {
		return plistAbsent, fileIdentity{}, err
	}
	if !exists {
		return plistAbsent, fileIdentity{}, nil
	}
	defer func() { _ = dirFile.Close() }()
	return adapter.inspectPlistInDir(ctx, int(dirFile.Fd()))
}

func (adapter *Adapter) inspectPlistInDir(ctx context.Context, dirFD int) (plistPresence, fileIdentity, error) {
	if err := ctx.Err(); err != nil {
		return plistAbsent, fileIdentity{}, err
	}
	var lstat unix.Stat_t
	if err := unix.Fstatat(dirFD, PlistName, &lstat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return plistAbsent, fileIdentity{}, nil
		}
		return plistAbsent, fileIdentity{}, runtimeError(CodeUnavailable)
	}
	if lstat.Mode&unix.S_IFMT != unix.S_IFREG || int(lstat.Uid) != adapter.uid || lstat.Nlink != 1 || lstat.Mode&0o7777 != 0o600 {
		return plistAbsent, fileIdentity{}, runtimeError(CodeConflict)
	}
	if lstat.Size < 0 || lstat.Size > maxPlistBytes {
		return plistAbsent, fileIdentity{}, runtimeError(CodeConflict)
	}
	plistFD, err := unix.Openat(dirFD, PlistName, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, unix.ELOOP) {
			return plistAbsent, fileIdentity{}, runtimeError(CodeConflict)
		}
		return plistAbsent, fileIdentity{}, runtimeError(CodeUnavailable)
	}
	plistFile := os.NewFile(uintptr(plistFD), adapter.plistPath)
	defer func() { _ = plistFile.Close() }()
	info, err := plistFile.Stat()
	if err != nil {
		return plistAbsent, fileIdentity{}, runtimeError(CodeUnavailable)
	}
	identity, err := validateOwnedRegularFile(info, adapter.uid, 0o600, true)
	if err != nil {
		return plistAbsent, fileIdentity{}, err
	}
	if identity.device != uint64(lstat.Dev) || identity.inode != lstat.Ino {
		return plistAbsent, fileIdentity{}, runtimeError(CodeConflict)
	}
	if info.Size() < 0 || info.Size() > maxPlistBytes {
		return plistAbsent, fileIdentity{}, runtimeError(CodeConflict)
	}
	value, err := readBoundedFD(plistFile, maxPlistBytes)
	if err != nil {
		return plistAbsent, fileIdentity{}, err
	}
	defer clear(value)
	expected, err := buildPlist(adapter.binaryPath)
	if err != nil {
		return plistAbsent, fileIdentity{}, err
	}
	defer clear(expected)
	if !bytes.Equal(value, expected) {
		return plistAbsent, fileIdentity{}, runtimeError(CodeConflict)
	}
	return plistExact, identity, nil
}

func (adapter *Adapter) validateBinary() error {
	info, err := os.Lstat(adapter.binaryPath)
	if errors.Is(err, os.ErrNotExist) {
		return runtimeError(CodeUnavailable)
	}
	if err != nil {
		return runtimeError(CodeUnavailable)
	}
	if _, err := validateOwnedRegularFile(info, adapter.uid, 0, false); err != nil {
		return err
	}
	mode := info.Mode().Perm()
	if mode&0o100 == 0 || mode&0o022 != 0 {
		return runtimeError(CodeConflict)
	}
	return nil
}

func (adapter *Adapter) ensureLaunchAgentsDirectory(ctx context.Context) error {
	dirFile, _, exists, err := adapter.openValidatedLaunchAgentsDirectory(ctx)
	if err != nil {
		return err
	}
	if exists {
		_ = dirFile.Close()
		return nil
	}
	parent := filepath.Dir(adapter.launchAgentsPath)
	parentInfo, err := os.Lstat(parent)
	if err != nil {
		return runtimeError(CodeUnavailable)
	}
	if err := validateOwnedDirectory(parentInfo, adapter.uid, false); err != nil {
		return err
	}
	if err := os.Mkdir(adapter.launchAgentsPath, 0o700); err != nil {
		if !errors.Is(err, os.ErrExist) {
			return runtimeError(CodeUnavailable)
		}
	}
	createdFile, _, created, err := adapter.openValidatedLaunchAgentsDirectory(ctx)
	if err != nil {
		return err
	}
	if !created {
		return runtimeError(CodeUnavailable)
	}
	_ = createdFile.Close()
	if err := adapter.syncDir(parent); err != nil {
		return runtimeError(CodeUncertain)
	}
	return nil
}

func (adapter *Adapter) publishPlist(ctx context.Context) (bool, error) {
	expected, err := buildPlist(adapter.binaryPath)
	if err != nil {
		return false, err
	}
	defer clear(expected)

	dirFile, directoryInfo, exists, err := adapter.openValidatedLaunchAgentsDirectory(ctx)
	if err != nil {
		return false, err
	}
	if !exists {
		return false, runtimeError(CodeUnavailable)
	}
	defer func() { _ = dirFile.Close() }()
	dirFD := int(dirFile.Fd())
	directoryIdentity, err := directoryFileIdentity(directoryInfo)
	if err != nil {
		return false, err
	}

	tempName, temp, tempIdentity, err := adapter.createPlistTemp(dirFD)
	if err != nil {
		return false, err
	}
	tempPath := temp.Name()
	tempOpen := true
	published := false
	defer func() {
		if tempOpen {
			_ = temp.Close()
		}
		if !published {
			if verifyTempIdentityAt(dirFD, tempName, tempIdentity, adapter.uid, true) == nil {
				_ = unlinkatNoEINTR(dirFD, tempName)
			}
		}
	}()
	if tempIdentity.device != directoryIdentity.device {
		return false, runtimeError(CodeConflict)
	}
	if err := writeFull(temp, expected); err != nil {
		return false, runtimeError(CodeUnavailable)
	}
	if err := adapter.syncFile(temp); err != nil {
		return false, runtimeError(CodeUnavailable)
	}
	tempOpen = false
	if err := temp.Close(); err != nil {
		return false, runtimeError(CodeUnavailable)
	}
	if err := verifyTempIdentityAt(dirFD, tempName, tempIdentity, adapter.uid, true); err != nil {
		return false, err
	}
	if adapter.beforePublish != nil {
		adapter.beforePublish()
	}
	if _, err := adapter.validateOpenLaunchAgentsDirectory(ctx, dirFile); err != nil {
		return false, err
	}
	if err := adapter.verifyCanonicalLaunchAgentsIdentity(ctx, directoryIdentity); err != nil {
		return false, err
	}
	presence, _, err := adapter.inspectPlistInDir(ctx, dirFD)
	if err != nil {
		return false, err
	}
	if presence == plistExact {
		return false, nil
	}
	if err := verifyTempIdentityAt(dirFD, tempName, tempIdentity, adapter.uid, true); err != nil {
		return false, err
	}
	if err := adapter.linkPlist(dirFD, tempName, tempPath); err != nil {
		if errors.Is(err, os.ErrExist) || errors.Is(err, unix.EEXIST) {
			presence, existingIdentity, inspectErr := adapter.inspectPlistInDir(ctx, dirFD)
			if inspectErr != nil {
				return false, inspectErr
			}
			if presence != plistExact {
				return false, runtimeError(CodeConflict)
			}
			canonicalPresence, canonicalIdentity, canonicalErr := adapter.verifyAndInspectCanonicalPlist(ctx, directoryIdentity)
			if canonicalErr != nil {
				return false, canonicalErr
			}
			if canonicalPresence != plistExact || canonicalIdentity != existingIdentity {
				return false, runtimeError(CodeConflict)
			}
			return false, nil
		}
		return false, runtimeError(CodeUnavailable)
	}
	published = true
	if err := verifyTempIdentityAt(dirFD, tempName, tempIdentity, adapter.uid, false); err != nil {
		return false, runtimeError(CodeUncertain)
	}
	if err := adapter.unlinkEntry(dirFD, tempName, tempPath); err != nil {
		return false, runtimeError(CodeUncertain)
	}
	if err := adapter.syncLaunchAgentsDir(dirFD); err != nil {
		return false, runtimeError(CodeUncertain)
	}
	presence, publishedIdentity, err := adapter.inspectPlistInDir(ctx, dirFD)
	if err != nil || presence != plistExact || publishedIdentity != tempIdentity {
		if errors.Is(err, context.Canceled) {
			return false, err
		}
		return false, runtimeError(CodeUncertain)
	}
	canonicalPresence, canonicalIdentity, err := adapter.verifyAndInspectCanonicalPlist(ctx, directoryIdentity)
	if err != nil || canonicalPresence != plistExact || canonicalIdentity != publishedIdentity {
		if errors.Is(err, context.Canceled) {
			return false, err
		}
		return false, runtimeError(CodeUncertain)
	}
	return true, nil
}

func (adapter *Adapter) verifyCanonicalLaunchAgentsIdentity(
	ctx context.Context,
	expected fileIdentity,
) error {
	currentDir, currentInfo, exists, err := adapter.openValidatedLaunchAgentsDirectory(ctx)
	if err != nil {
		return err
	}
	if !exists {
		return runtimeError(CodeConflict)
	}
	defer func() { _ = currentDir.Close() }()
	currentIdentity, err := directoryFileIdentity(currentInfo)
	if err != nil || currentIdentity != expected {
		return runtimeError(CodeConflict)
	}
	return nil
}

func (adapter *Adapter) verifyAndInspectCanonicalPlist(
	ctx context.Context,
	expected fileIdentity,
) (plistPresence, fileIdentity, error) {
	currentDir, currentInfo, exists, err := adapter.openValidatedLaunchAgentsDirectory(ctx)
	if err != nil {
		return plistAbsent, fileIdentity{}, err
	}
	if !exists {
		return plistAbsent, fileIdentity{}, runtimeError(CodeConflict)
	}
	defer func() { _ = currentDir.Close() }()
	currentIdentity, err := directoryFileIdentity(currentInfo)
	if err != nil || currentIdentity != expected {
		return plistAbsent, fileIdentity{}, runtimeError(CodeConflict)
	}
	return adapter.inspectPlistInDir(ctx, int(currentDir.Fd()))
}

func (adapter *Adapter) removePlist(ctx context.Context) error {
	dirFile, _, exists, err := adapter.openValidatedLaunchAgentsDirectory(ctx)
	if err != nil {
		return err
	}
	if !exists {
		return nil
	}
	defer func() { _ = dirFile.Close() }()
	dirFD := int(dirFile.Fd())

	presence, identity, err := adapter.inspectPlistInDir(ctx, dirFD)
	if err != nil {
		return err
	}
	if presence == plistAbsent {
		return nil
	}
	if adapter.beforeRemove != nil {
		adapter.beforeRemove()
	}
	if _, err := adapter.validateOpenLaunchAgentsDirectory(ctx, dirFile); err != nil {
		return err
	}
	currentPresence, currentIdentity, err := adapter.inspectPlistInDir(ctx, dirFD)
	if err != nil {
		return err
	}
	if currentPresence != plistExact || currentIdentity != identity {
		return runtimeError(CodeConflict)
	}
	if err := adapter.unlinkEntry(dirFD, PlistName, adapter.plistPath); err != nil {
		return runtimeError(CodeUnavailable)
	}
	if err := adapter.syncLaunchAgentsDir(dirFD); err != nil {
		return runtimeError(CodeUncertain)
	}
	return nil
}

func (adapter *Adapter) createPlistTemp(dirFD int) (string, *os.File, fileIdentity, error) {
	const maxAttempts = 16
	for range maxAttempts {
		var suffix [8]byte
		if _, err := rand.Read(suffix[:]); err != nil {
			return "", nil, fileIdentity{}, runtimeError(CodeUnavailable)
		}
		name := "." + PlistName + ".tmp-" + hex.EncodeToString(suffix[:])
		fd, err := openatCreateTemp(dirFD, name)
		if errors.Is(err, unix.EEXIST) {
			continue
		}
		if err != nil {
			return "", nil, fileIdentity{}, runtimeError(CodeUnavailable)
		}
		var createdStat unix.Stat_t
		hasStat := unix.Fstat(fd, &createdStat) == nil
		cleanup := func() {
			if !hasStat {
				return
			}
			var cur unix.Stat_t
			if unix.Fstatat(dirFD, name, &cur, unix.AT_SYMLINK_NOFOLLOW) == nil &&
				cur.Dev == createdStat.Dev && cur.Ino == createdStat.Ino {
				_ = unlinkatNoEINTR(dirFD, name)
			}
		}
		file := os.NewFile(uintptr(fd), filepath.Join(adapter.launchAgentsPath, name))
		if err := fchmodNoEINTR(fd, 0o600); err != nil {
			_ = file.Close()
			cleanup()
			return "", nil, fileIdentity{}, runtimeError(CodeUnavailable)
		}
		info, err := file.Stat()
		if err != nil {
			_ = file.Close()
			cleanup()
			return "", nil, fileIdentity{}, runtimeError(CodeUnavailable)
		}
		identity, err := validateOwnedRegularFile(info, adapter.uid, 0o600, true)
		if err != nil {
			_ = file.Close()
			cleanup()
			return "", nil, fileIdentity{}, err
		}
		return name, file, identity, nil
	}
	return "", nil, fileIdentity{}, runtimeError(CodeUnavailable)
}

func openatCreateTemp(dirFD int, name string) (int, error) {
	for {
		fd, err := unix.Openat(
			dirFD,
			name,
			unix.O_RDWR|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC,
			0o600,
		)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		return fd, err
	}
}

func fchmodNoEINTR(fd int, mode uint32) error {
	for {
		err := unix.Fchmod(fd, mode)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		return err
	}
}

func linkatNoEINTR(oldDirFD int, oldName string, newDirFD int, newName string) error {
	for {
		err := unix.Linkat(oldDirFD, oldName, newDirFD, newName, 0)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		return err
	}
}

func unlinkatNoEINTR(dirFD int, name string) error {
	for {
		err := unix.Unlinkat(dirFD, name, 0)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		return err
	}
}

func fsyncFD(fd int) error {
	for {
		_, err := unix.FcntlInt(uintptr(fd), unix.F_FULLFSYNC, 0)
		if err == nil {
			return nil
		}
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EINVAL) {
			break
		}
		return err
	}
	for {
		err := unix.Fsync(fd)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		return err
	}
}

func verifyTempIdentityAt(
	dirFD int,
	name string,
	expected fileIdentity,
	uid int,
	requireSingleLink bool,
) error {
	var st unix.Stat_t
	if err := unix.Fstatat(dirFD, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return runtimeError(CodeConflict)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG ||
		int(st.Uid) != uid ||
		st.Mode&0o7777 != 0o600 ||
		uint64(st.Dev) != expected.device ||
		st.Ino != expected.inode {
		return runtimeError(CodeConflict)
	}
	if requireSingleLink && st.Nlink != 1 {
		return runtimeError(CodeConflict)
	}
	return nil
}

func isDefaultLink(fn func(string, string) error) bool {
	return fn != nil && reflect.ValueOf(fn).Pointer() == reflect.ValueOf(os.Link).Pointer()
}

func isDefaultRemove(fn func(string) error) bool {
	return fn != nil && reflect.ValueOf(fn).Pointer() == reflect.ValueOf(os.Remove).Pointer()
}

func isDefaultSyncDir(fn func(string) error) bool {
	return fn != nil && reflect.ValueOf(fn).Pointer() == reflect.ValueOf(syncDirectory).Pointer()
}

func (adapter *Adapter) linkPlist(dirFD int, tempName, tempPath string) error {
	if isDefaultLink(adapter.link) {
		return linkatNoEINTR(dirFD, tempName, dirFD, PlistName)
	}
	return adapter.link(tempPath, adapter.plistPath)
}

func (adapter *Adapter) unlinkEntry(dirFD int, name, fullPath string) error {
	if isDefaultRemove(adapter.remove) {
		return unlinkatNoEINTR(dirFD, name)
	}
	return adapter.remove(fullPath)
}

func (adapter *Adapter) syncLaunchAgentsDir(dirFD int) error {
	if isDefaultSyncDir(adapter.syncDir) {
		return fsyncFD(dirFD)
	}
	return adapter.syncDir(adapter.launchAgentsPath)
}

func validateOwnedDirectory(info os.FileInfo, uid int, exactMode bool) error {
	if info == nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return runtimeError(CodeConflict)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(stat.Uid) != uid {
		return runtimeError(CodeConflict)
	}
	mode := info.Mode().Perm()
	if exactMode {
		if mode != 0o700 {
			return runtimeError(CodeConflict)
		}
	} else if mode&0o022 != 0 {
		return runtimeError(CodeConflict)
	}
	return nil
}

func validateOwnedRegularFile(
	info os.FileInfo,
	uid int,
	exactMode os.FileMode,
	requireExactMode bool,
) (fileIdentity, error) {
	if info == nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return fileIdentity{}, runtimeError(CodeConflict)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(stat.Uid) != uid || stat.Nlink != 1 {
		return fileIdentity{}, runtimeError(CodeConflict)
	}
	if requireExactMode && info.Mode().Perm() != exactMode {
		return fileIdentity{}, runtimeError(CodeConflict)
	}
	return fileIdentity{device: uint64(stat.Dev), inode: stat.Ino}, nil
}

func directoryFileIdentity(info os.FileInfo) (fileIdentity, error) {
	if info == nil {
		return fileIdentity{}, runtimeError(CodeConflict)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fileIdentity{}, runtimeError(CodeConflict)
	}
	return fileIdentity{device: uint64(stat.Dev), inode: stat.Ino}, nil
}

func readBoundedFD(file *os.File, limit int) ([]byte, error) {
	reader := io.LimitReader(file, int64(limit)+1)
	value, err := io.ReadAll(reader)
	if err != nil {
		clear(value)
		return nil, runtimeError(CodeUnavailable)
	}
	if len(value) > limit {
		clear(value)
		return nil, runtimeError(CodeConflict)
	}
	return value, nil
}

func writeFull(file *os.File, value []byte) error {
	for len(value) > 0 {
		written, err := file.Write(value)
		if err != nil {
			return err
		}
		if written <= 0 {
			return io.ErrShortWrite
		}
		value = value[written:]
	}
	return nil
}

func syncDirectory(path string) error {
	var fd int
	var err error
	for {
		fd, err = unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	if err != nil {
		return err
	}
	syncErr := fsyncFD(fd)
	closeErr := unix.Close(fd)
	if syncErr != nil {
		return syncErr
	}
	return closeErr
}
