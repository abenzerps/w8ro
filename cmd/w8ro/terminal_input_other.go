//go:build !darwin

package main

// Keep the existing poll event/error classification unchanged outside Darwin.
func terminalInputDescriptor(fd int) (inputPollEvent, error) {
	return pollInputDescriptor(fd)
}
