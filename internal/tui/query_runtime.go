package tui

import (
	"context"
	"sync"
	"time"
)

type queryInFlight struct {
	requestID uint64
	cancel    context.CancelFunc
	done      <-chan struct{}
}

type queryRuntime struct {
	mutex              sync.Mutex
	active             *queryInFlight
	draining           []queryInFlight
	joinUnverified     bool
	defaultJoinTimeout time.Duration
}

func newQueryRuntime() *queryRuntime {
	return &queryRuntime{}
}

func (runtime *queryRuntime) cleanupJoinTimeout(fallback time.Duration) time.Duration {
	if runtime != nil && runtime.defaultJoinTimeout > 0 {
		return runtime.defaultJoinTimeout
	}
	return fallback
}

func (runtime *queryRuntime) cleanDrainedLocked() {
	filtered := runtime.draining[:0]
	for _, item := range runtime.draining {
		select {
		case <-item.done:
		default:
			filtered = append(filtered, item)
		}
	}
	runtime.draining = filtered
}

func (runtime *queryRuntime) isJoinUnverified() bool {
	if runtime == nil {
		return false
	}
	runtime.mutex.Lock()
	defer runtime.mutex.Unlock()
	return runtime.joinUnverified
}

func (runtime *queryRuntime) isBusy() bool {
	if runtime == nil {
		return false
	}
	runtime.mutex.Lock()
	defer runtime.mutex.Unlock()
	runtime.cleanDrainedLocked()
	return runtime.active != nil || len(runtime.draining) > 0
}

func (runtime *queryRuntime) own(
	requestID uint64,
	cancel context.CancelFunc,
	done <-chan struct{},
) {
	if runtime == nil {
		return
	}
	runtime.mutex.Lock()
	defer runtime.mutex.Unlock()
	runtime.cleanDrainedLocked()
	if runtime.active != nil {
		if runtime.active.cancel != nil {
			runtime.active.cancel()
		}
		if runtime.active.done != nil {
			select {
			case <-runtime.active.done:
			default:
				runtime.draining = append(runtime.draining, *runtime.active)
			}
		}
	}
	if requestID == 0 || cancel == nil || done == nil {
		runtime.active = nil
		return
	}
	runtime.active = &queryInFlight{
		requestID: requestID,
		cancel:    cancel,
		done:      done,
	}
}

func (runtime *queryRuntime) cancelActive() {
	if runtime == nil {
		return
	}
	runtime.mutex.Lock()
	defer runtime.mutex.Unlock()
	runtime.cleanDrainedLocked()
	if runtime.active != nil {
		if runtime.active.cancel != nil {
			runtime.active.cancel()
		}
		if runtime.active.done != nil {
			select {
			case <-runtime.active.done:
			default:
				runtime.draining = append(runtime.draining, *runtime.active)
			}
		}
		runtime.active = nil
	}
}

func (runtime *queryRuntime) release(requestID uint64) {
	if runtime == nil || requestID == 0 {
		return
	}
	runtime.mutex.Lock()
	defer runtime.mutex.Unlock()
	if runtime.active != nil && runtime.active.requestID == requestID {
		runtime.active = nil
	}
	filtered := runtime.draining[:0]
	for _, item := range runtime.draining {
		if item.requestID != requestID {
			filtered = append(filtered, item)
		}
	}
	runtime.draining = filtered
}

func (runtime *queryRuntime) cancelAndJoin(timeout time.Duration) bool {
	if runtime == nil {
		return true
	}
	runtime.mutex.Lock()
	if runtime.active != nil {
		if runtime.active.cancel != nil {
			runtime.active.cancel()
		}
		if runtime.active.done != nil {
			select {
			case <-runtime.active.done:
			default:
				runtime.draining = append(runtime.draining, *runtime.active)
			}
		}
		runtime.active = nil
	}
	runtime.cleanDrainedLocked()
	priorUnverified := runtime.joinUnverified
	allDone := make([]<-chan struct{}, 0, len(runtime.draining))
	for _, item := range runtime.draining {
		if item.done != nil {
			allDone = append(allDone, item.done)
		}
	}
	runtime.mutex.Unlock()

	if len(allDone) == 0 {
		return !priorUnverified
	}
	if priorUnverified || timeout <= 0 {
		runtime.mutex.Lock()
		runtime.joinUnverified = true
		runtime.mutex.Unlock()
		return false
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	for _, done := range allDone {
		select {
		case <-done:
		case <-timer.C:
			runtime.mutex.Lock()
			runtime.joinUnverified = true
			runtime.mutex.Unlock()
			return false
		}
	}

	runtime.mutex.Lock()
	runtime.draining = nil
	runtime.mutex.Unlock()
	return !priorUnverified
}
