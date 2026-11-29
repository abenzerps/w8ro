package main

import (
	"bytes"
	"os"
	"syscall"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Shared test-only PTY allocation; callers own both descriptors.
func openPTY(t *testing.T) (*os.File, *os.File, *unix.Termios) {
	t.Helper()
	masterFD, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	master := os.NewFile(uintptr(masterFD), "pty-master")
	closeMaster := true
	defer func() {
		if closeMaster {
			_ = master.Close()
		}
	}()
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
	closeSlave := true
	defer func() {
		if closeSlave {
			_ = slave.Close()
		}
	}()
	if err := unix.IoctlSetWinsize(
		int(slave.Fd()),
		unix.TIOCSWINSZ,
		&unix.Winsize{Col: 80, Row: 24},
	); err != nil {
		t.Fatal(err)
	}
	settings, err := unix.IoctlGetTermios(int(slave.Fd()), unix.TIOCGETA)
	if err != nil {
		t.Fatal(err)
	}
	makePTYRaw(settings)
	if err := unix.IoctlSetTermios(int(slave.Fd()), unix.TIOCSETA, settings); err != nil {
		t.Fatal(err)
	}
	baseline, err := unix.IoctlGetTermios(int(master.Fd()), unix.TIOCGETA)
	if err != nil {
		t.Fatal(err)
	}
	closeMaster = false
	closeSlave = false
	return master, slave, baseline
}

func darwinPTYIoctl(fd int, request uint, argument uintptr) error {
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), uintptr(request), argument) //nolint:staticcheck // The Darwin ABI probe intentionally uses the raw syscall to preserve the existing harness/ACL contract.
	if errno != 0 {
		return errno
	}
	return nil
}

func makePTYRaw(settings *unix.Termios) {
	settings.Iflag &^= unix.IGNBRK | unix.BRKINT | unix.PARMRK | unix.ISTRIP |
		unix.INLCR | unix.IGNCR | unix.ICRNL | unix.IXON
	settings.Oflag &^= unix.OPOST
	settings.Lflag &^= unix.ECHO | unix.ECHONL | unix.ICANON | unix.ISIG | unix.IEXTEN
	settings.Cflag &^= unix.CSIZE | unix.PARENB
	settings.Cflag |= unix.CS8
	settings.Cc[unix.VMIN] = 1
	settings.Cc[unix.VTIME] = 0
}
