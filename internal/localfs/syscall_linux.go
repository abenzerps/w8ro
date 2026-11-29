//go:build linux

package localfs

import "golang.org/x/sys/unix"

func platformFstatat(fd int, name string) (fileMetadata, error) {
	var value unix.Stat_t
	err := unix.Fstatat(fd, name, &value, unix.AT_SYMLINK_NOFOLLOW)
	return fileMetadata{value.Dev, value.Ino, value.Uid, value.Gid, value.Mode, value.Nlink, value.Size}, err
}

func platformFstat(fd int) (fileMetadata, error) {
	var value unix.Stat_t
	err := unix.Fstat(fd, &value)
	return fileMetadata{value.Dev, value.Ino, value.Uid, value.Gid, value.Mode, value.Nlink, value.Size}, err
}

func platformFchmodat(fd int, name string, mode uint32) error {
	return unix.Fchmodat(fd, name, mode, unix.AT_SYMLINK_NOFOLLOW)
}
