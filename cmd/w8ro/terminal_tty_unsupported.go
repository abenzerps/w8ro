//go:build !darwin && !linux

package main

import "os"

func isTerminalPair(*os.File, *os.File) bool {
	return false
}
