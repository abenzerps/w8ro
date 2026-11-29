//go:build heavy && darwin

package main

import "golang.org/x/sys/unix"

const (
	setupPTYGetTermios = unix.TIOCGETA
	setupPTYSetTermios = unix.TIOCSETA
)
