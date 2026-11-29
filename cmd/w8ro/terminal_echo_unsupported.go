//go:build !darwin && !linux

package main

import "io"

func newTerminalEchoController(io.Reader) (terminalEchoController, error) {
	return nil, commandError(codeAccountUnavailable)
}
