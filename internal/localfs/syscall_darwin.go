//go:build darwin

package localfs

import "golang.org/x/sys/unix"

func platformFstatat(fd int, name string) (fileMetadata, error) {
	var value unix.Stat_t
	err := unix.Fstatat(fd, name, &value, unix.AT_SYMLINK_NOFOLLOW)
	return fileMetadata{uint64(value.Dev), value.Ino, value.Uid, 0, uint32(value.Mode), uint64(value.Nlink), value.Size}, err
}

func platformFstat(fd int) (fileMetadata, error) {
	var value unix.Stat_t
	err := unix.Fstat(fd, &value)
	return fileMetadata{uint64(value.Dev), value.Ino, value.Uid, 0, uint32(value.Mode), uint64(value.Nlink), value.Size}, err
}

func platformFchmodat(fd int, name string, mode uint32) error {
	return unix.Fchmodat(fd, name, mode, unix.AT_SYMLINK_NOFOLLOW)
}
