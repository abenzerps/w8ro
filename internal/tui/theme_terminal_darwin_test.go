package tui

import (
	"bytes"
	"os"
	"syscall"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"
)

// The PTY supplies only a terminal descriptor and dimensions; output stays in memory.
func themeTerminal(t *testing.T) *os.File {
	t.Helper()
	masterFD, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	master := os.NewFile(uintptr(masterFD), "pty-master")
	t.Cleanup(func() { _ = master.Close() })
	if err := darwinPTYIoctl(masterFD, unix.TIOCPTYGRANT, 0); err != nil {
		t.Fatal(err)
	}
	if err := darwinPTYIoctl(masterFD, unix.TIOCPTYUNLK, 0); err != nil {
		t.Fatal(err)
	}
	var name [128]byte
	if err := darwinPTYIoctl(
		masterFD,
		unix.TIOCPTYGNAME,
		uintptr(unsafe.Pointer(&name[0])),
	); err != nil {
		t.Fatal(err)
	}
	nameEnd := bytes.IndexByte(name[:], 0)
	if nameEnd <= 0 {
		t.Fatalf("invalid PTY slave name: %q", name)
	}
	path := string(name[:nameEnd])
	slave, err := os.OpenFile(path, os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = slave.Close() })
	if err := unix.IoctlSetWinsize(
		int(slave.Fd()),
		unix.TIOCSWINSZ,
		&unix.Winsize{Col: 80, Row: 24},
	); err != nil {
		t.Fatal(err)
	}
	return slave
}

func darwinPTYIoctl(fd int, request uint, argument uintptr) error {
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), uintptr(request), argument) //nolint:staticcheck // Darwin PTY allocation requires these raw ioctls.
	if errno != 0 {
		return errno
	}
	return nil
}
