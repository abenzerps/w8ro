package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

type fileOperations struct {
	write  func(*os.File, []byte) error
	sync   func(*os.File) error
	rename func(int, string, string) error
}

func (ops fileOperations) writeFile(file *os.File, data []byte) error {
	if ops.write != nil {
		return ops.write(file, data)
	}
	n, err := file.Write(data)
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	return err
}

func (ops fileOperations) syncFile(file *os.File) error {
	if ops.sync != nil {
		return ops.sync(file)
	}
	return file.Sync()
}

func safeAncestor(stat unix.Stat_t) bool {
	// Root-owned sticky temporary parents cannot replace our opened children.
	stickyRoot := stat.Uid == 0 && stat.Mode&unix.S_ISVTX != 0
	return stat.Mode&unix.S_IFMT == unix.S_IFDIR &&
		(stat.Uid == 0 || stat.Uid == uint32(os.Geteuid())) && //nolint:gosec // Effective UID has the native unsigned representation.
		(stat.Mode&0o022 == 0 || stickyRoot)
}

// openDirectory walks from / without following any symlink, retaining directory
// descriptors so a renamed ancestor cannot redirect subsequent operations.
func openDirectory(path string) (*os.File, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return nil, failure("unsafe directory", nil)
	}
	fd, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, failure("directory unavailable", err)
	}
	for _, part := range strings.Split(strings.TrimPrefix(path, "/"), "/") {
		if part == "" {
			continue
		}
		next, openErr := unix.Openat(fd, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		_ = unix.Close(fd)
		if openErr != nil {
			return nil, failure("directory unavailable", openErr)
		}
		fd = next
		var stat unix.Stat_t
		if err := unix.Fstat(fd, &stat); err != nil || !safeAncestor(stat) {
			_ = unix.Close(fd)
			return nil, failure("unsafe directory", err)
		}
	}
	return os.NewFile(uintptr(fd), path), nil
}

func ownedDirectory(file *os.File, exactMode uint32) bool {
	var stat unix.Stat_t
	return unix.Fstat(int(file.Fd()), &stat) == nil && stat.Mode&unix.S_IFMT == unix.S_IFDIR &&
		stat.Uid == uint32(os.Geteuid()) && //nolint:gosec // Effective UID has the native unsigned representation.
		uint32(stat.Mode)&0o7777 == exactMode
}

func keyRoot(cfg configuration) (*os.File, error) {
	home, err := cfg.home()
	if err != nil {
		return nil, failure("home unavailable", err)
	}
	parent, err := openDirectory(home)
	if err != nil {
		return nil, err
	}
	defer func() { _ = parent.Close() }()
	var owner unix.Stat_t
	if unix.Fstat(int(parent.Fd()), &owner) != nil || owner.Uid != uint32(os.Geteuid()) { //nolint:gosec // Native UID conversion.
		return nil, failure("unsafe home directory", nil)
	}
	fd, err := unix.Openat(int(parent.Fd()), ".w8ro-release", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil, failure("release_root_missing", nil)
	}
	if err != nil {
		return nil, failure("key directory unavailable", err)
	}
	root := os.NewFile(uintptr(fd), filepath.Join(home, ".w8ro-release"))
	if !ownedDirectory(root, 0o700) {
		_ = root.Close()
		return nil, failure("unsafe key directory", nil)
	}
	stat := cfg.statVolume
	if stat == nil {
		stat = unix.Fstat
	}
	var homeStat, rootStat unix.Stat_t
	if stat(int(parent.Fd()), &homeStat) != nil || stat(fd, &rootStat) != nil {
		_ = root.Close()
		return nil, failure("release_root_stat_failed", nil)
	}
	if homeStat.Dev == rootStat.Dev {
		_ = root.Close()
		return nil, failure("release_root_not_separate_volume", nil)
	}
	return root, nil
}

func absent(dir *os.File, name string) error {
	var stat unix.Stat_t
	err := unix.Fstatat(int(dir.Fd()), name, &stat, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	return failure("target exists or is unavailable", err)
}

type preparedFile struct {
	dir       *os.File
	temporary string
	identity  unix.Stat_t
	ops       fileOperations
}

func prepareFile(dir *os.File, data []byte, mode uint32, ops fileOperations) (_ *preparedFile, result error) {
	var file *os.File
	var name string
	for attempt := range 100 {
		name = fmt.Sprintf(".productrelease-%d-%d.tmp", os.Getpid(), attempt)
		fd, err := unix.Openat(int(dir.Fd()), name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
		if errors.Is(err, unix.EEXIST) {
			continue
		}
		if err != nil {
			return nil, failure("temporary file unavailable", err)
		}
		file = os.NewFile(uintptr(fd), name)
		break
	}
	if file == nil {
		return nil, failure("temporary file unavailable", nil)
	}
	prepared := &preparedFile{dir: dir, temporary: name, ops: ops}
	defer func() {
		_ = file.Close()
		if result != nil {
			prepared.cleanup()
		}
	}()
	if err := file.Chmod(os.FileMode(mode)); err != nil {
		return nil, failure("file mode failed", err)
	}
	if err := ops.writeFile(file, data); err != nil {
		return nil, failure("file write failed", err)
	}
	if err := ops.syncFile(file); err != nil {
		return nil, failure("file sync failed", err)
	}
	if err := unix.Fstat(int(file.Fd()), &prepared.identity); err != nil ||
		!safeRegular(prepared.identity, mode) {
		return nil, failure("unsafe temporary file", err)
	}
	if err := file.Close(); err != nil {
		return nil, failure("file close failed", err)
	}
	return prepared, nil
}

func safeRegular(stat unix.Stat_t, mode uint32) bool {
	return stat.Mode&unix.S_IFMT == unix.S_IFREG && uint32(stat.Mode)&0o7777 == mode && stat.Nlink == 1 &&
		stat.Uid == uint32(os.Geteuid()) //nolint:gosec // Effective UID has the native unsigned representation.
}

func (p *preparedFile) cleanup() {
	if p.temporary != "" {
		_ = unix.Unlinkat(int(p.dir.Fd()), p.temporary, 0)
		p.temporary = ""
	}
}

func (p *preparedFile) commit(name string) (bool, error) {
	rename := p.ops.rename
	if rename == nil {
		rename = renameNoReplace
	}
	if err := rename(int(p.dir.Fd()), p.temporary, name); err != nil {
		return false, failure("atomic write failed", err)
	}
	p.temporary = ""
	if err := p.ops.syncFile(p.dir); err != nil {
		return true, failure("directory sync failed", err)
	}
	return true, nil
}

// removeCommitted only removes our own inode following a failed key commit sync.
func (p *preparedFile) removeCommitted(name string) {
	var stat unix.Stat_t
	if unix.Fstatat(int(p.dir.Fd()), name, &stat, unix.AT_SYMLINK_NOFOLLOW) == nil &&
		stat.Dev == p.identity.Dev && stat.Ino == p.identity.Ino {
		_ = unix.Unlinkat(int(p.dir.Fd()), name, 0)
		_ = p.dir.Sync()
	}
}
