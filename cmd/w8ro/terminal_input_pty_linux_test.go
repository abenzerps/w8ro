//go:build heavy && linux

package main

import "golang.org/x/sys/unix"

const (
	setupPTYGetTermios = unix.TCGETS
	setupPTYSetTermios = unix.TCSETS
)
