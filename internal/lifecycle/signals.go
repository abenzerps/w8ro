package lifecycle

import (
	"context"
	"sync"
)

type signalContextKey struct{}

// SignalDeferral shares the existing signal receiver with the transaction owner.
// It never starts a goroutine; the receiver decides when to restore OS defaults.
type SignalDeferral struct {
	mu       sync.Mutex
	critical int
	pending  bool
	cancel   context.CancelFunc
}

func NewSignalContext(parent context.Context) (context.Context, *SignalDeferral) {
	ctx, cancel := context.WithCancel(parent)
	guard := &SignalDeferral{cancel: cancel}
	return context.WithValue(ctx, signalContextKey{}, guard), guard
}

// Receive returns true when the receiver should restore the normal second-signal behavior.
func (guard *SignalDeferral) Receive() bool {
	guard.mu.Lock()
	defer guard.mu.Unlock()
	if guard.critical > 0 {
		guard.pending = true
		return false
	}
	guard.cancel()
	return true
}
func (guard *SignalDeferral) Cancel() { guard.cancel() }

func deferSignals(ctx context.Context) func() {
	guard, _ := ctx.Value(signalContextKey{}).(*SignalDeferral)
	if guard == nil {
		return func() {}
	}
	guard.mu.Lock()
	guard.critical++
	guard.mu.Unlock()
	return func() {
		guard.mu.Lock()
		defer guard.mu.Unlock()
		guard.critical--
		if guard.critical == 0 && guard.pending {
			guard.cancel()
		}
	}
}
