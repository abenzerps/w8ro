//go:build darwin

package main

import (
	"os"

	"golang.org/x/sys/unix"
)

func isTerminalPair(input, output *os.File) bool {
	return isTerminalFile(input) && isTerminalFile(output)
}

func isTerminalFile(file *os.File) bool {
	if file == nil {
		return false
	}
	_, err := unix.IoctlGetTermios(int(file.Fd()), unix.TIOCGETA)
	return err == nil
}
