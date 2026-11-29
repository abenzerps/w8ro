//go:build darwin

package main

import (
	"io"
	"os"
	"sync"

	"golang.org/x/sys/unix"
)

type unixTerminalEcho struct{ file *os.File }

func newTerminalEchoController(input io.Reader) (terminalEchoController, error) {
	file, ok := input.(*os.File)
	if !ok || file == nil {
		return nil, commandError(codeAccountUnavailable)
	}
	return &unixTerminalEcho{file: file}, nil
}

func (echo *unixTerminalEcho) DisableEcho() (func() error, error) {
	if echo == nil || echo.file == nil {
		return nil, commandError(codeAccountUnavailable)
	}
	fd := int(echo.file.Fd())
	original, err := unix.IoctlGetTermios(fd, unix.TIOCGETA)
	if err != nil {
		return nil, commandError(codeAccountUnavailable)
	}
	disabled := *original
	disabled.Lflag &^= unix.ECHO
	if err := unix.IoctlSetTermios(fd, unix.TIOCSETA, &disabled); err != nil {
		return nil, commandError(codeAccountUnavailable)
	}
	var once sync.Once
	var restoreErr error
	return func() error {
		once.Do(func() {
			restoreErr = unix.IoctlSetTermios(fd, unix.TIOCSETA, original)
		})
		return restoreErr
	}, nil
}
