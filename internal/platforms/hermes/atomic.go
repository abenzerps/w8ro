package hermes

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/abenzerps/w8ro/internal/localfs"
)

type pinnedDirectory struct {
	fd     int
	device uint64
	inode  uint64
}

func (dir *pinnedDirectory) close() {
	if dir != nil && dir.fd >= 0 {
		_ = unix.Close(dir.fd)
		dir.fd = -1
	}
}

type stagedTemp struct {
	dirFD  int
	name   string
	path   string
	file   *os.File
	device uint64
	inode  uint64
	hasID  bool
	done   bool
}

func (temp *stagedTemp) closeFile() error {
	if temp == nil || temp.file == nil {
		return nil
	}
	file := temp.file
	temp.file = nil
	return file.Close()
}

func (temp *stagedTemp) cleanup() {
	if temp == nil {
		return
	}
	if !temp.done && temp.hasID && temp.dirFD >= 0 {
		var st unix.Stat_t
		if err := unix.Fstatat(temp.dirFD, temp.name, &st, unix.AT_SYMLINK_NOFOLLOW); err == nil {
			if statDevice(&st) == temp.device && st.Ino == temp.inode &&
				st.Mode&unix.S_IFMT == unix.S_IFREG && st.Uid == currentEUID() && st.Nlink == 1 {
				_ = unix.Unlinkat(temp.dirFD, temp.name, 0)
			}
		}
	}
	_ = temp.closeFile()
}

func (temp *stagedTemp) verify() error {
	if temp == nil || !temp.hasID || temp.dirFD < 0 || temp.file == nil {
		return validationSafetyError(CodeApplyUnavailable)
	}
	var openSt unix.Stat_t
	if err := unix.Fstat(int(temp.file.Fd()), &openSt); err != nil {
		return validationIOError(CodeApplyUnavailable)
	}
	if statDevice(&openSt) != temp.device || openSt.Ino != temp.inode ||
		openSt.Mode&unix.S_IFMT != unix.S_IFREG || openSt.Mode&0o777 != 0o600 ||
		openSt.Uid != currentEUID() || openSt.Nlink != 1 {
		return validationSafetyError(CodeApplyUnavailable)
	}
	var dirSt unix.Stat_t
	if err := unix.Fstatat(temp.dirFD, temp.name, &dirSt, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return validationMissingError(CodeApplyUnavailable)
		}
		return validationIOError(CodeApplyUnavailable)
	}
	if statDevice(&dirSt) != temp.device || dirSt.Ino != temp.inode ||
		dirSt.Mode&unix.S_IFMT != unix.S_IFREG || dirSt.Mode&0o777 != 0o600 ||
		dirSt.Uid != currentEUID() || dirSt.Nlink != 1 {
		return validationSafetyError(CodeApplyUnavailable)
	}
	return nil
}

func currentEUID() uint32 {
	return uint32(os.Geteuid())
}

func statDevice(st *unix.Stat_t) uint64 {
	return uint64(st.Dev) //nolint:gosec,nolintlint // Darwin signed device IDs preserve their bits; Linux uint64 IDs need no G115 suppression.
}

func openPinnedApplyDirectory(directory string, expectedDevice uint64) (*pinnedDirectory, error) {
	fd, err := unix.Open(directory, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil, validationMissingError(CodeApplyUnavailable)
		}
		if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
			return nil, validationSafetyError(CodeApplyUnavailable)
		}
		return nil, validationIOError(CodeApplyUnavailable)
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		_ = unix.Close(fd)
		return nil, validationIOError(CodeApplyUnavailable)
	}
	dev := statDevice(&st)
	if st.Mode&unix.S_IFMT != unix.S_IFDIR || st.Mode&0o777 != 0o700 ||
		st.Uid != currentEUID() || dev != expectedDevice {
		_ = unix.Close(fd)
		return nil, validationSafetyError(CodeApplyUnavailable)
	}
	return &pinnedDirectory{fd: fd, device: dev, inode: st.Ino}, nil
}

func verifyPinnedApplyDirectory(dir *pinnedDirectory, directory string, expectedDevice uint64) error {
	if dir == nil || dir.fd < 0 {
		return validationSafetyError(CodeApplyUnavailable)
	}
	var st unix.Stat_t
	if err := unix.Fstat(dir.fd, &st); err != nil {
		return validationIOError(CodeApplyUnavailable)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR || st.Mode&0o777 != 0o700 ||
		st.Uid != currentEUID() || statDevice(&st) != dir.device ||
		st.Ino != dir.inode || dir.device != expectedDevice {
		return validationSafetyError(CodeApplyUnavailable)
	}
	reopened, err := openPinnedApplyDirectory(directory, expectedDevice)
	if err != nil {
		return err
	}
	defer reopened.close()
	if reopened.device != dir.device || reopened.inode != dir.inode {
		return validationSafetyError(CodeApplyUnavailable)
	}
	return nil
}

func openStagedTemp(dir *pinnedDirectory, directory, prefix string) (*os.File, *stagedTemp, error) {
	if dir == nil || dir.fd < 0 {
		return nil, nil, inspectError(CodeApplyUnavailable)
	}
	var random [16]byte
	if _, err := io.ReadFull(rand.Reader, random[:]); err != nil {
		return nil, nil, inspectError(CodeApplyUnavailable)
	}
	name := prefix + hex.EncodeToString(random[:]) + ".tmp"
	fd, err := unix.Openat(dir.fd, name, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, nil, inspectError(CodeApplyUnavailable)
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		_ = unix.Close(fd)
		return nil, nil, inspectError(CodeApplyUnavailable)
	}
	file := os.NewFile(uintptr(fd), filepath.Join(directory, name))
	temp := &stagedTemp{
		dirFD:  dir.fd,
		name:   name,
		path:   filepath.Join(directory, name),
		file:   file,
		device: statDevice(&st),
		inode:  st.Ino,
		hasID:  true,
	}
	return file, temp, nil
}

func (adapter *Adapter) commitApplyDocument(
	ctx context.Context,
	source SourcePrecondition,
	path string,
	candidate []byte,
) error {
	if len(candidate) == 0 || len(candidate) > maxConfigBytes || ctx == nil ||
		(path != source.ConfigPath && (!source.Dual || path != source.SecondaryConfigPath)) {
		return inspectError(CodeApplyInvalid)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	directory := filepath.Dir(path)
	directoryDevice, err := validateApplyDirectory(ctx, directory, adapter.lstat)
	if err != nil {
		return mapApplyError(err, CodeApplyUnavailable)
	}
	if err := validateReplacementSource(path, source.Presence, directoryDevice, adapter.lstat); err != nil {
		return mapApplyError(err, CodeApplyUnavailable)
	}
	pinnedDir, err := openPinnedApplyDirectory(directory, directoryDevice)
	if err != nil {
		return mapApplyError(err, CodeApplyUnavailable)
	}
	defer pinnedDir.close()

	tempFile, temp, err := openStagedTemp(pinnedDir, directory, ".w8ro-config-")
	if err != nil {
		return err
	}
	defer temp.cleanup()

	if err := validateOpenTemp(tempFile, pinnedDir.device); err != nil {
		return err
	}
	if err := writeFull(tempFile, candidate); err != nil {
		return inspectError(CodeApplyUnavailable)
	}
	syncFile := adapter.syncFile
	if syncFile == nil {
		syncFile = func(file *os.File) error { return file.Sync() }
	}
	if err := syncFile(tempFile); err != nil {
		return inspectError(CodeApplyUnavailable)
	}

	if adapter.beforeRename != nil {
		adapter.beforeRename()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	current, err := adapter.currentSource(ctx)
	if err != nil {
		return mapApplyError(err, CodeApplyUnavailable)
	}
	if source != current {
		return inspectError(CodeApplyStale)
	}
	directoryDevice, err = validateApplyDirectory(ctx, directory, adapter.lstat)
	if err != nil {
		return mapApplyError(err, CodeApplyUnavailable)
	}
	if err := validateReplacementSource(path, source.Presence, directoryDevice, adapter.lstat); err != nil {
		return mapApplyError(err, CodeApplyUnavailable)
	}
	if err := verifyPinnedApplyDirectory(pinnedDir, directory, directoryDevice); err != nil {
		return mapApplyError(err, CodeApplyUnavailable)
	}
	if err := temp.verify(); err != nil {
		return mapApplyError(err, CodeApplyUnavailable)
	}

	if adapter.rename != nil {
		if err := adapter.rename(temp.path, path); err != nil {
			return inspectError(CodeApplyUnavailable)
		}
	} else if err := unix.Renameat(pinnedDir.fd, temp.name, pinnedDir.fd, filepath.Base(path)); err != nil {
		return inspectError(CodeApplyUnavailable)
	}
	temp.done = true
	if err := temp.closeFile(); err != nil {
		return inspectError(CodeApplyUncertain)
	}

	if adapter.syncDir != nil {
		if err := adapter.syncDir(directory); err != nil {
			return inspectError(CodeApplyUncertain)
		}
		return nil
	}
	if err := syncDescriptor(pinnedDir.fd); err != nil {
		return inspectError(CodeApplyUncertain)
	}
	return nil
}

func syncApplyDirectory(directory string) error {
	fd, err := unix.Open(directory, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return inspectError(CodeApplyUncertain)
	}
	syncErr := syncDescriptor(fd)
	closeErr := unix.Close(fd)
	if syncErr != nil || closeErr != nil {
		return inspectError(CodeApplyUncertain)
	}
	return nil
}

type validationErrorKind uint8

const (
	validationErrNone validationErrorKind = iota
	validationErrIO
	validationErrSafety
	validationErrMissing
)

type validationError struct {
	kind validationErrorKind
	code Code
}

func (v *validationError) Error() string {
	if v == nil {
		return string(CodeUnavailable)
	}
	return string(v.code)
}

func (v *validationError) Code() Code {
	if v == nil {
		return CodeUnavailable
	}
	return v.code
}

func validationIOError(code Code) error {
	return &validationError{kind: validationErrIO, code: code}
}

func validationSafetyError(code Code) error {
	return &validationError{kind: validationErrSafety, code: code}
}

func validationMissingError(code Code) error {
	return &validationError{kind: validationErrMissing, code: code}
}

func isValidationIO(err error) bool {
	var ve *validationError
	if errors.As(err, &ve) {
		return ve.kind == validationErrIO
	}
	return false
}

func validateApplyDirectory(ctx context.Context, path string, lstat func(string) (os.FileInfo, error)) (uint64, error) {
	if _, err := localfs.ResolveConfigParents(ctx, path); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return 0, err
		}
		var classified *localfs.Error
		if errors.As(err, &classified) && (classified.Code() == localfs.CodeParentUnsafe || classified.Code() == localfs.CodeRaced) {
			return 0, inspectError(CodeDirectoryUnsafe)
		}
		return 0, validationIOError(CodeApplyUnavailable)
	}
	if lstat == nil {
		lstat = os.Lstat
	}
	info, err := lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, validationMissingError(CodeApplyUnavailable)
		}
		return 0, validationIOError(CodeApplyUnavailable)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() || info.Mode().Perm() != 0o700 {
		return 0, validationSafetyError(CodeApplyUnavailable)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != uint32(os.Geteuid()) || info.Mode().Perm()&0o200 == 0 {
		return 0, validationSafetyError(CodeApplyUnavailable)
	}
	return uint64(stat.Dev), nil
}

func validateApplyTarget(path string, presence Presence, directoryDevice uint64, lstat func(string) (os.FileInfo, error)) error {
	return validateApplyTargetPolicy(path, presence, directoryDevice, lstat, false)
}

// Only a confirmed manual platform plan may replace a safe, nonprivate source.
func validateReplacementSource(path string, presence Presence, directoryDevice uint64, lstat func(string) (os.FileInfo, error)) error {
	return validateApplyTargetPolicy(path, presence, directoryDevice, lstat, true)
}

func validateApplyTargetPolicy(path string, presence Presence, directoryDevice uint64, lstat func(string) (os.FileInfo, error), allowNonprivate bool) error {
	if lstat == nil {
		lstat = os.Lstat
	}
	info, err := lstat(path)
	switch presence {
	case PresenceAbsent:
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return validationIOError(CodeApplyUnavailable)
		}
		return validationSafetyError(CodeApplyStale)
	case PresencePresent:
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return validationMissingError(CodeApplyStale)
			}
			return validationIOError(CodeApplyUnavailable)
		}
	default:
		return inspectError(CodeApplyInvalid)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || !allowNonprivate && info.Mode().Perm() != 0o600 {
		return validationSafetyError(CodeApplyUnavailable)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != uint32(os.Geteuid()) || stat.Nlink != 1 ||
		uint64(stat.Dev) != directoryDevice {
		return validationSafetyError(CodeApplyUnavailable)
	}
	return nil
}

func validateOpenTemp(file *os.File, directoryDevice uint64) error {
	if file == nil {
		return inspectError(CodeApplyUnavailable)
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		return inspectError(CodeApplyUnavailable)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != uint32(os.Geteuid()) || stat.Nlink != 1 ||
		uint64(stat.Dev) != directoryDevice {
		return inspectError(CodeApplyUnavailable)
	}
	return nil
}

func writeFull(writer io.Writer, value []byte) error {
	for len(value) != 0 {
		written, err := writer.Write(value)
		if err != nil {
			return err
		}
		if written <= 0 || written > len(value) {
			return io.ErrShortWrite
		}
		value = value[written:]
	}
	return nil
}
