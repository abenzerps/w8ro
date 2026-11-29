package tui

import (
	"context"
	"errors"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
)

type blockingAvailabilityReader struct {
	started chan struct{}
}

func (reader *blockingAvailabilityReader) ReadActivationAvailability(ctx context.Context) (ActivationAvailability, error) {
	if reader.started != nil {
		close(reader.started)
	}
	<-ctx.Done()
	return ActivationAvailability{}, ctx.Err()
}

func TestActivationAvailabilityLoadSuccessAndErrors(t *testing.T) {
	// Success
	successReader := &headerActivationAvailabilityStub{
		availability: ActivationAvailability{
			GatewayServing:  true,
			ManagementReady: true,
		},
	}
	cmd, cancel, done := startActivationAvailabilityLoad(successReader, 1, time.Second)
	defer cancel()
	msg := cmd().(activationAvailabilityMessage)
	<-done
	if !msg.ok || !msg.availability.GatewayServing || !msg.availability.ManagementReady {
		t.Fatalf("unexpected success msg: %#v", msg)
	}

	// Error
	errReader := &headerActivationAvailabilityStub{err: errors.New("read failed")}
	cmd, cancel, done = startActivationAvailabilityLoad(errReader, 2, time.Second)
	defer cancel()
	msg = cmd().(activationAvailabilityMessage)
	<-done
	if msg.ok {
		t.Fatalf("expected error msg, got ok: %#v", msg)
	}

	// Timeout
	blockReader := &blockingAvailabilityReader{started: make(chan struct{})}
	cmd, cancel, done = startActivationAvailabilityLoad(blockReader, 3, 20*time.Millisecond)
	defer cancel()
	msg = cmd().(activationAvailabilityMessage)
	<-done
	if msg.ok {
		t.Fatalf("expected timeout failure, got ok: %#v", msg)
	}

	// Nil reader
	cmd, _, done = startActivationAvailabilityLoad(nil, 4, time.Second)
	msg = cmd().(activationAvailabilityMessage)
	<-done
	if msg.ok {
		t.Fatalf("expected nil reader failure, got ok: %#v", msg)
	}
}

func TestActivationAvailabilityStaleResultDropped(t *testing.T) {
	blockReader := &blockingAvailabilityReader{started: make(chan struct{})}
	current := modelAtSize(96, 28)
	current.header.ActivationAvailability = blockReader
	current.selection = 1 // Manage Accounts

	// Open Manage Accounts
	updated, command := current.Update(keyCode(tea.KeyEnter))
	current = updated.(model)
	firstReq := current.activationAvailabilityRequest

	batch, ok := command().(tea.BatchMsg)
	if !ok {
		t.Fatalf("expected batch command, got %T", command())
	}
	for _, cmd := range batch {
		if cmd != nil {
			go cmd()
		}
	}
	<-blockReader.started

	// Leave screen via Esc -> resets to root and increments request counter
	current = updateModel(t, current, keyCode(tea.KeyEscape))
	if current.screen != screenRoot {
		t.Fatalf("screen = %d, want screenRoot", current.screen)
	}
	if current.activationAvailability.state != activationAvailabilityNotLoaded {
		t.Fatalf("availability state = %d, want notLoaded", current.activationAvailability.state)
	}

	// Late result from firstReq arrives
	lateMsg := activationAvailabilityMessage{
		requestID: firstReq,
		availability: ActivationAvailability{
			GatewayServing:  true,
			ManagementReady: true,
		},
		ok: true,
	}
	current = updateModel(t, current, lateMsg)

	// Late result must be dropped
	if current.activationAvailability.state != activationAvailabilityNotLoaded {
		t.Fatalf("late result was not dropped: %#v", current.activationAvailability)
	}
}

func TestQueryRuntimeOwnershipDrainingAndJoin(t *testing.T) {
	runtime := newQueryRuntime()

	// 1. Own first query
	ctx1, cancel1 := context.WithCancel(context.Background())
	done1 := make(chan struct{})
	runtime.own(1, cancel1, done1)

	// 2. Own second query -> first query must be cancelled and moved to draining
	_, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	done2 := make(chan struct{})
	runtime.own(2, cancel2, done2)

	select {
	case <-ctx1.Done():
		// verified: first context was cancelled on reload/new query
	default:
		t.Fatal("first query context was not cancelled on new ownership")
	}

	// 3. Stale completion of first query must not release second query
	close(done1)
	runtime.release(1)

	runtime.mutex.Lock()
	if runtime.active == nil || runtime.active.requestID != 2 {
		runtime.mutex.Unlock()
		t.Fatal("release(1) improperly altered active query 2")
	}
	runtime.mutex.Unlock()

	// 4. cancelAndJoin joins all in-flight queries
	close(done2)
	ok := runtime.cancelAndJoin(time.Second)
	if !ok {
		t.Fatal("cancelAndJoin failed")
	}

	runtime.mutex.Lock()
	if runtime.active != nil || len(runtime.draining) != 0 {
		runtime.mutex.Unlock()
		t.Fatalf("runtime not fully drained: active=%v draining=%d", runtime.active, len(runtime.draining))
	}
	runtime.mutex.Unlock()
}

func TestQueryRuntimeJoinTimeoutDoesNotCountAsSuccess(t *testing.T) {
	runtime := newQueryRuntime()
	neverDone := make(chan struct{})
	_, cancel := context.WithCancel(context.Background())
	defer cancel()

	runtime.own(10, cancel, neverDone)

	// Join with very short timeout
	ok := runtime.cancelAndJoin(20 * time.Millisecond)
	if ok {
		t.Fatal("timed-out join reported success")
	}

	runtime.mutex.Lock()
	if !runtime.joinUnverified {
		runtime.mutex.Unlock()
		t.Fatal("join timeout did not set joinUnverified")
	}
	runtime.mutex.Unlock()

	// Subsequent join must immediately fail
	if runtime.cancelAndJoin(time.Second) {
		t.Fatal("unverified runtime succeeded subsequent join")
	}
}
