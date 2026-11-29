package tui

import (
	"os"
	"strconv"
	"syscall"
	"testing"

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
	if err := unix.IoctlSetPointerInt(masterFD, unix.TIOCSPTLCK, 0); err != nil {
		t.Fatal(err)
	}
	number, err := unix.IoctlGetInt(masterFD, unix.TIOCGPTN)
	if err != nil {
		t.Fatal(err)
	}
	slave, err := os.OpenFile(
		"/dev/pts/"+strconv.Itoa(number),
		os.O_RDWR|syscall.O_NOCTTY,
		0,
	)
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
