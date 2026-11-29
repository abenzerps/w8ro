package main

import (
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"

	"github.com/charmbracelet/x/term"
)

type hiddenInput struct {
	read    func() ([]byte, error)
	restore func() error
	newline func() error
	signals <-chan os.Signal
	stop    func()
	exit    func(int)
}

func readPassword(file *os.File) ([]byte, error) {
	state, err := term.GetState(file.Fd())
	if err != nil {
		return nil, failure("terminal state unavailable", err)
	}
	signals := make(chan os.Signal, 1)
	// Register synchronously before ReadPassword can disable echo.
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
	return readHidden(hiddenInput{
		read:    func() ([]byte, error) { return term.ReadPassword(file.Fd()) },
		restore: func() error { return term.Restore(file.Fd(), state) },
		newline: func() error { _, err := file.Write([]byte("\n")); return err },
		signals: signals,
		stop:    func() { signal.Stop(signals) },
		exit:    os.Exit,
	})
}

// readHidden owns the signal watcher. On interruption it restores the terminal
// and exits even if the terminal read remains blocked. On every returning path
// it stops notification and joins the watcher before releasing the input buffer.
func readHidden(input hiddenInput) ([]byte, error) {
	done, joined := make(chan struct{}), make(chan struct{})
	var interrupted atomic.Bool
	go func() {
		defer close(joined)
		select {
		case sig := <-input.signals:
			code := 143
			if sig == syscall.SIGINT {
				code = 130
			}
			interrupted.Store(true)
			_ = input.restore()
			_ = input.newline()
			// A blocked ReadPassword owns its partial buffer. Process termination
			// releases it; any buffer returned by an injected reader is cleared below.
			input.exit(code)
		case <-done:
		}
	}()
	text, err := input.read()
	close(done)
	input.stop()
	<-joined
	// Restore explicitly as well as ReadPassword's own defer, including errors.
	restoreErr := input.restore()
	if interrupted.Load() {
		clear(text)
		return nil, failure("hidden input interrupted", nil)
	}
	if err != nil || restoreErr != nil {
		clear(text)
		if err == nil {
			err = restoreErr
		}
		return nil, failure("hidden input failed", err)
	}
	return text, nil
}
