package googlegemini

import (
	"context"
	"errors"
	"io"
	"sync"
	"time"
)

var errExecutionIdleTimeout = errors.New("google_execution_idle_timeout")

// executionWatchdog owns exactly one request's idle timer. Read activity records
// a monotonic timestamp without resetting the timer; expiry lazily rearms for
// any remaining idle window, and expiry, activity and stop are serialized by mu.
type executionWatchdog struct {
	mu       sync.Mutex
	timer    *time.Timer
	lastRead time.Time
	idle     time.Duration
	cancel   context.CancelCauseFunc
	stopped  bool
}

func newExecutionWatchdog(cancel context.CancelCauseFunc, idle time.Duration) *executionWatchdog {
	watchdog := &executionWatchdog{cancel: cancel, idle: idle, lastRead: time.Now()}
	watchdog.mu.Lock()
	watchdog.timer = time.AfterFunc(idle, watchdog.expire)
	watchdog.mu.Unlock()
	return watchdog
}

func (watchdog *executionWatchdog) expire() {
	watchdog.mu.Lock()
	defer watchdog.mu.Unlock()
	if watchdog.stopped {
		return
	}
	if watchdog.idle > 0 {
		if remaining := watchdog.idle - time.Since(watchdog.lastRead); remaining > 0 {
			watchdog.timer.Reset(remaining)
			return
		}
	}
	watchdog.stopped = true
	watchdog.cancel(errExecutionIdleTimeout)
}

func (watchdog *executionWatchdog) activity() {
	watchdog.mu.Lock()
	defer watchdog.mu.Unlock()
	if watchdog.stopped {
		return
	}
	watchdog.lastRead = time.Now()
}

func (watchdog *executionWatchdog) stop() {
	watchdog.mu.Lock()
	defer watchdog.mu.Unlock()
	watchdog.stopped = true
	watchdog.timer.Stop()
}

type executionActivityReader struct {
	io.ReadCloser
	watchdog *executionWatchdog
}

func (reader executionActivityReader) Read(buffer []byte) (int, error) {
	n, err := reader.ReadCloser.Read(buffer)
	if n > 0 {
		reader.watchdog.activity()
	}
	return n, err
}

func executionTimeoutStage(ctx context.Context) (executionInternalFailureStage, bool) {
	if context.Cause(ctx) == errExecutionIdleTimeout { //nolint:errorlint // The watchdog sets this exact private cancellation cause.
		return executionInternalFailureIdleTimeout, true
	}
	return 0, false
}
