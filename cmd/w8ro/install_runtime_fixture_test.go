package main

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	w8runtime "github.com/abenzerps/w8ro/internal/runtime"
)

// preparationFixture connects install tests to a platform fake manager.
type preparationFixture struct {
	t        *testing.T
	home     string
	inner    w8runtime.CommandPort
	recorder *deadlineRecordingPort
}

func (fixture *preparationFixture) resetRecorder() {
	fixture.recorder = &deadlineRecordingPort{inner: fixture.inner}
}

func (fixture *preparationFixture) binaryPath() string {
	return filepath.Join(fixture.home, ".local", "bin", "w8ro")
}

// deadlineRecordingPort records the deadline and argument vector of every
// command that reaches the command port.
type deadlineRecordingPort struct {
	inner w8runtime.CommandPort

	mu        sync.Mutex
	deadlines []time.Time
	calls     [][]string
}

func (port *deadlineRecordingPort) Run(
	ctx context.Context,
	arguments []string,
) (w8runtime.CommandResult, error) {
	port.mu.Lock()
	if deadline, ok := ctx.Deadline(); ok {
		port.deadlines = append(port.deadlines, deadline)
	}
	port.calls = append(port.calls, append([]string(nil), arguments...))
	port.mu.Unlock()
	return port.inner.Run(ctx, arguments)
}

func (port *deadlineRecordingPort) commandArguments() [][]string {
	port.mu.Lock()
	defer port.mu.Unlock()
	copied := make([][]string, len(port.calls))
	for index, call := range port.calls {
		copied[index] = append([]string(nil), call...)
	}
	return copied
}
