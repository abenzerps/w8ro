package main

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

func openUninstallTerminal(input io.Reader, output io.Writer) (*os.File, error) {
	in, ok := input.(*os.File)
	if !ok || !isTerminalFile(in) {
		return nil, errInputUnavailable
	}
	out, ok := output.(*os.File)
	if !ok || !isTerminalFile(out) {
		return nil, errInputUnavailable
	}
	group, err := unix.IoctlGetInt(int(in.Fd()), unix.TIOCGPGRP)
	if err != nil || group != unix.Getpgrp() {
		return nil, errInputUnavailable
	}
	return os.OpenFile("/dev/tty", os.O_RDWR|syscallNoCTTY, 0)
}

func readUninstallConfirmation(ctx context.Context, tty *os.File, prompt string) (bool, error) {
	return readUninstallAnswer(ctx, tty, prompt, true)
}

func readUninstallAnswer(ctx context.Context, tty *os.File, prompt string, defaultYes bool) (bool, error) {
	if tty == nil {
		return false, errInputUnavailable
	}
	if _, err := io.WriteString(tty, prompt); err != nil {
		return false, err
	}
	var line []byte
	var one [1]byte
	for {
		if err := waitForInput(ctx, int(tty.Fd()), terminalInputDescriptor); err != nil {
			return false, err
		}
		n, err := tty.Read(one[:])
		if err != nil || n != 1 {
			return false, errInputUnavailable
		}
		if one[0] == '\n' {
			break
		}
		if len(line) >= 32 {
			return false, errInputUnavailable
		}
		line = append(line, one[0])
	}
	if strings.TrimSpace(string(line)) == "" {
		return defaultYes, nil
	}
	return parseConfirmationAnswer(string(line))
}

func parseConfirmationAnswer(line string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "", "y", "yes":
		return true, nil
	case "n", "no":
		return false, nil
	default:
		return false, errors.New("invalid confirmation")
	}
}
