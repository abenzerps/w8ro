package main

import (
	"context"
	"log/slog"
	"runtime"
	"sync"
	"time"

	"github.com/abenzerps/w8ro/internal/update"
	"github.com/abenzerps/w8ro/internal/version"
)

const (
	// gatewayUpdateNoticePollInterval bounds one wall-clock wait. The daily
	// decision is re-evaluated on every wakeup, so a suspended machine cannot
	// stretch the interval by the length of its sleep.
	gatewayUpdateNoticePollInterval = time.Hour
)

// gatewayUpdateNoticeLifecycle owns the single goroutine that reads the signed
// product channel at most once per day. It never takes the lifecycle lock.
type gatewayUpdateNoticeLifecycle struct {
	check  func(context.Context) time.Duration
	wait   func(context.Context, time.Duration) bool
	logger *slog.Logger

	lifecycleMu sync.Mutex
	started     bool
	stopped     bool
	cancel      context.CancelFunc
	done        chan struct{}
}

func newGatewayUpdateNoticeLifecycle(
	check func(context.Context) time.Duration,
	wait func(context.Context, time.Duration) bool,
	logger *slog.Logger,
) (*gatewayUpdateNoticeLifecycle, bool) {
	if check == nil {
		return nil, false
	}
	if wait == nil {
		wait = waitGatewayUpdateNoticeInterval
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &gatewayUpdateNoticeLifecycle{check: check, wait: wait, logger: logger}, true
}

func (lifecycle *gatewayUpdateNoticeLifecycle) start(parent context.Context) bool {
	if lifecycle == nil || parent == nil || lifecycle.check == nil ||
		lifecycle.wait == nil || lifecycle.logger == nil {
		return false
	}
	lifecycle.lifecycleMu.Lock()
	defer lifecycle.lifecycleMu.Unlock()
	if lifecycle.started || lifecycle.stopped {
		return false
	}
	ctx, cancel := context.WithCancel(parent)
	lifecycle.started = true
	lifecycle.cancel = cancel
	lifecycle.done = make(chan struct{})
	go lifecycle.run(ctx, lifecycle.done)
	return true
}

func (lifecycle *gatewayUpdateNoticeLifecycle) run(ctx context.Context, done chan<- struct{}) {
	defer func() {
		panicked := recover() != nil
		close(done)
		if panicked {
			lifecycle.logger.Error(
				"gateway_update_notice_panic",
				slog.String("component", "update_notice"),
			)
		}
	}()
	for {
		next := lifecycle.check(ctx)
		if ctx.Err() != nil {
			return
		}
		if next <= 0 || next > gatewayUpdateNoticePollInterval {
			next = gatewayUpdateNoticePollInterval
		}
		if !lifecycle.wait(ctx, next) {
			return
		}
	}
}

func (lifecycle *gatewayUpdateNoticeLifecycle) beginStop() <-chan struct{} {
	if lifecycle == nil {
		return nil
	}
	lifecycle.lifecycleMu.Lock()
	firstStop := !lifecycle.stopped
	if firstStop {
		lifecycle.stopped = true
	}
	cancel := lifecycle.cancel
	done := lifecycle.done
	lifecycle.lifecycleMu.Unlock()
	if firstStop && cancel != nil {
		cancel()
	}
	return done
}

func (lifecycle *gatewayUpdateNoticeLifecycle) stopContext(ctx context.Context) error {
	done := lifecycle.beginStop()
	if done == nil {
		return nil
	}
	if ctx == nil {
		<-done
		return nil
	}
	select {
	case <-done:
		return nil
	default:
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		select {
		case <-done:
			return nil
		default:
			return ctx.Err()
		}
	}
}

func (lifecycle *gatewayUpdateNoticeLifecycle) stop() {
	_ = lifecycle.stopContext(context.Background())
}

func waitGatewayUpdateNoticeInterval(ctx context.Context, interval time.Duration) bool {
	if ctx == nil || ctx.Err() != nil || interval <= 0 || interval > gatewayUpdateNoticePollInterval {
		return false
	}
	timer := time.NewTimer(interval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// gatewayUpdateNoticeCheck binds the production channel read to the same
// transport, endpoint and verification used by `w8ro update`.
func gatewayUpdateNoticeCheck(home string, now func() time.Time) func(context.Context) time.Duration {
	client := update.NewHTTPClient()
	updater := &update.Updater{
		Home:     home,
		Version:  version.Product(),
		Platform: runtime.GOOS + "/" + runtime.GOARCH,
		Do:       client.Do,
		Now:      now,
	}
	return updater.RefreshChannel
}
