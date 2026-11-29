//go:build darwin || linux

package main

import (
	"os"
	"testing"

	"golang.org/x/sys/unix"
)

func setSentinelTerminalSize(t *testing.T, terminal *os.File, width, height int) {
	t.Helper()
	if err := unix.IoctlSetWinsize(int(terminal.Fd()), unix.TIOCSWINSZ,
		&unix.Winsize{Col: uint16(width), Row: uint16(height)}); err != nil {
		t.Fatal(err)
	}
}
