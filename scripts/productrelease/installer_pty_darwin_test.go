//go:build heavy && darwin

package main

import (
	"bytes"
	"golang.org/x/sys/unix"
	"os"
	"testing"
	"unsafe"
)

func openInstallerPTY(t *testing.T) (*os.File, *os.File) {
	t.Helper()
	fd, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	master := os.NewFile(uintptr(fd), "master")
	t.Cleanup(func() { master.Close() })
	ioctl := func(request uint, arg uintptr) {
		_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), uintptr(request), arg) //nolint:staticcheck // Darwin PTY allocation uses the existing native harness's raw ioctl ABI.
		if errno != 0 {
			t.Fatal(errno)
		}
	}
	ioctl(unix.TIOCPTYGRANT, 0)
	ioctl(unix.TIOCPTYUNLK, 0)
	var name [128]byte
	ioctl(unix.TIOCPTYGNAME, uintptr(unsafe.Pointer(&name[0])))
	end := bytes.IndexByte(name[:], 0)
	if end < 1 {
		t.Fatal("missing slave name")
	}
	slave, err := os.OpenFile(string(name[:end]), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { slave.Close() })
	if err := unix.IoctlSetWinsize(int(slave.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Col: 80, Row: 24}); err != nil {
		t.Fatal(err)
	}
	return master, slave
}
