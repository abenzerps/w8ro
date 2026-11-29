package tui

import (
	"context"
	"sync"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
)

const (
	accountActionJoinTimeout = time.Second
	actionCleanupJoinTimeout = time.Second
)

type actionInFlight struct {
	cancel    context.CancelFunc
	done      <-chan struct{}
	started   bool
	cancelled bool
}

// actionRuntime coordinates cancellation and bounded join for active foreground
// account, platform, and service actions across model copies and program exit.
type actionRuntime struct {
	mu             sync.Mutex
	active         *actionInFlight
	draining       []*actionInFlight
	closed         bool
	joinUnverified bool
}

func newActionRuntime() *actionRuntime {
	return &actionRuntime{}
}

func (r *actionRuntime) cleanDrainedLocked() {
	filtered := r.draining[:0]
	for _, item := range r.draining {
		if item == nil || !item.started || item.done == nil {
			continue
		}
		select {
		case <-item.done:
		default:
			filtered = append(filtered, item)
		}
	}
	r.draining = filtered
}

func (r *actionRuntime) isJoinUnverified() bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.joinUnverified
}

func (r *actionRuntime) markJoinUnverified() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.joinUnverified = true
	r.mu.Unlock()
}

func (r *actionRuntime) seed(cancel context.CancelFunc, done <-chan struct{}) {
	if r == nil || (cancel == nil && done == nil) {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || r.active != nil {
		return
	}
	r.active = &actionInFlight{
		cancel:  cancel,
		done:    done,
		started: true,
	}
}

func (r *actionRuntime) own(cancel context.CancelFunc, done <-chan struct{}) {
	if r == nil {
		return
	}
	r.register(cancel, done, true)
}

func (r *actionRuntime) reserve(cancel context.CancelFunc, done <-chan struct{}) *actionInFlight {
	if r == nil {
		return nil
	}
	return r.register(cancel, done, false)
}

func (r *actionRuntime) register(cancel context.CancelFunc, done <-chan struct{}, started bool) *actionInFlight {
	r.mu.Lock()
	r.cleanDrainedLocked()
	if r.closed {
		if started && done != nil {
			select {
			case <-done:
			default:
				r.draining = append(r.draining, &actionInFlight{
					cancel:    cancel,
					done:      done,
					started:   true,
					cancelled: true,
				})
			}
		}
		r.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		return nil
	}
	var priorCancel context.CancelFunc
	if r.active != nil {
		prior := r.active
		prior.cancelled = true
		priorCancel = prior.cancel
		prior.cancel = nil
		if prior.started && prior.done != nil {
			select {
			case <-prior.done:
			default:
				r.draining = append(r.draining, prior)
			}
		}
		r.active = nil
	}
	var handle *actionInFlight
	if cancel != nil || done != nil {
		handle = &actionInFlight{
			cancel:  cancel,
			done:    done,
			started: started,
		}
		r.active = handle
	}
	r.mu.Unlock()
	if priorCancel != nil {
		priorCancel()
	}
	return handle
}

func (r *actionRuntime) tryStart(handle *actionInFlight) bool {
	if r == nil {
		return true
	}
	if handle == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || handle.cancelled || handle.started || r.active != handle {
		return false
	}
	handle.started = true
	return true
}

func (r *actionRuntime) cleanCompleted() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.active != nil && r.active.started && r.active.done != nil {
		select {
		case <-r.active.done:
			r.active = nil
		default:
		}
	}
	r.cleanDrainedLocked()
}

func (r *actionRuntime) cancelActive() {
	if r == nil {
		return
	}
	var cancels []context.CancelFunc
	r.mu.Lock()
	r.cleanDrainedLocked()
	if r.active != nil {
		item := r.active
		item.cancelled = true
		if item.cancel != nil {
			cancels = append(cancels, item.cancel)
			item.cancel = nil
		}
		if item.started && item.done != nil {
			select {
			case <-item.done:
			default:
				r.draining = append(r.draining, item)
			}
		}
		r.active = nil
	}
	for _, item := range r.draining {
		if item == nil {
			continue
		}
		item.cancelled = true
		if item.cancel != nil {
			cancels = append(cancels, item.cancel)
			item.cancel = nil
		}
	}
	r.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

func (r *actionRuntime) cancelActiveAndDone() (<-chan struct{}, bool) {
	if r == nil {
		return nil, false
	}
	var cancel context.CancelFunc
	var done <-chan struct{}
	r.mu.Lock()
	r.cleanDrainedLocked()
	if r.active == nil {
		r.mu.Unlock()
		return nil, false
	}
	item := r.active
	r.active = nil
	item.cancelled = true
	cancel = item.cancel
	item.cancel = nil
	if item.started {
		done = item.done
		if done != nil {
			select {
			case <-done:
			default:
				r.draining = append(r.draining, item)
			}
		}
	}
	r.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return done, true
}

func (r *actionRuntime) cancelAndJoin(timeout time.Duration) bool {
	if r == nil {
		return true
	}
	var cancels []context.CancelFunc
	r.mu.Lock()
	r.closed = true
	if r.active != nil {
		item := r.active
		item.cancelled = true
		if item.cancel != nil {
			cancels = append(cancels, item.cancel)
			item.cancel = nil
		}
		if item.started && item.done != nil {
			select {
			case <-item.done:
			default:
				r.draining = append(r.draining, item)
			}
		}
		r.active = nil
	}
	for _, item := range r.draining {
		if item == nil {
			continue
		}
		item.cancelled = true
		if item.cancel != nil {
			cancels = append(cancels, item.cancel)
			item.cancel = nil
		}
	}
	r.cleanDrainedLocked()
	prior := r.joinUnverified
	allDone := make([]<-chan struct{}, 0, len(r.draining))
	for _, item := range r.draining {
		if item != nil && item.started && item.done != nil {
			allDone = append(allDone, item.done)
		}
	}
	r.mu.Unlock()

	for _, cancel := range cancels {
		cancel()
	}

	if len(allDone) == 0 {
		return !prior
	}
	open := allDone[:0]
	for _, done := range allDone {
		select {
		case <-done:
		default:
			open = append(open, done)
		}
	}
	if len(open) == 0 {
		r.mu.Lock()
		r.cleanDrainedLocked()
		r.mu.Unlock()
		return !prior
	}
	if prior || timeout <= 0 {
		r.mu.Lock()
		r.joinUnverified = true
		r.mu.Unlock()
		return false
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	for _, done := range open {
		select {
		case <-done:
		case <-ctx.Done():
			select {
			case <-done:
				continue
			default:
			}
			r.mu.Lock()
			r.joinUnverified = true
			r.mu.Unlock()
			return false
		}
	}

	r.mu.Lock()
	r.cleanDrainedLocked()
	r.mu.Unlock()
	return !prior
}

func wrapActionCommand(
	runtime *actionRuntime,
	cancel context.CancelFunc,
	done chan struct{},
	run func() tea.Msg,
) tea.Cmd {
	handle := runtime.reserve(cancel, done)
	return func() tea.Msg {
		if runtime != nil && !runtime.tryStart(handle) {
			if cancel != nil {
				cancel()
			}
			close(done)
			return nil
		}
		defer close(done)
		defer func() {
			if cancel != nil {
				cancel()
			}
		}()
		return run()
	}
}

func quitAfterAction(
	done <-chan struct{},
	timeout time.Duration,
	onTimeout func(),
) tea.Cmd {
	return func() tea.Msg {
		if done != nil {
			select {
			case <-done:
				return tea.QuitMsg{}
			default:
			}
			if timeout <= 0 {
				if onTimeout != nil {
					onTimeout()
				}
				return tea.QuitMsg{}
			}
			timer := time.NewTimer(timeout)
			defer timer.Stop()
			select {
			case <-done:
			case <-timer.C:
				select {
				case <-done:
				default:
					if onTimeout != nil {
						onTimeout()
					}
				}
			}
		}
		return tea.QuitMsg{}
	}
}

type setupStartHandle struct {
	gen       uint64
	done      chan struct{}
	started   bool
	cancelled bool
}

// setupRuntime coordinates active, starting, and draining account setup
// sessions and zeroing of the no-echo setup input buffer across model copies
// and exit paths.
type setupRuntime struct {
	mu             sync.Mutex
	startGen       uint64
	activeStart    *setupStartHandle
	drainingStarts []*setupStartHandle
	active         AccountSetupSession
	draining       []AccountSetupSession
	input          []byte
	pendingSubmit  []byte
	submitToken    uint64
	closed         bool
	joinUnverified bool
}

func newSetupRuntime() *setupRuntime {
	return &setupRuntime{}
}

func (r *setupRuntime) isJoinUnverified() bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.joinUnverified
}

func (r *setupRuntime) markJoinUnverified() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.joinUnverified = true
	r.mu.Unlock()
}

func (r *setupRuntime) cleanDrainedStartsLocked() {
	filtered := r.drainingStarts[:0]
	for _, item := range r.drainingStarts {
		if item == nil || !item.started || item.done == nil {
			continue
		}
		select {
		case <-item.done:
		default:
			filtered = append(filtered, item)
		}
	}
	r.drainingStarts = filtered
}

func (r *setupRuntime) reserveStart() *setupStartHandle {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cleanDrainedStartsLocked()
	if r.closed {
		return nil
	}
	if r.activeStart != nil {
		prior := r.activeStart
		prior.cancelled = true
		if prior.started {
			r.drainingStarts = append(r.drainingStarts, prior)
		}
		r.activeStart = nil
	}
	r.startGen++
	handle := &setupStartHandle{
		gen:  r.startGen,
		done: make(chan struct{}),
	}
	r.activeStart = handle
	return handle
}

func (r *setupRuntime) tryEnterStart(handle *setupStartHandle) bool {
	if r == nil {
		return true
	}
	if handle == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || handle.cancelled || handle.started || r.activeStart != handle {
		return false
	}
	handle.started = true
	return true
}

func (r *setupRuntime) finishStart(handle *setupStartHandle) {
	if r == nil || handle == nil {
		return
	}
	r.mu.Lock()
	close(handle.done)
	if r.activeStart == handle {
		r.activeStart = nil
	}
	r.cleanDrainedStartsLocked()
	r.mu.Unlock()
}

func (r *setupRuntime) attachStartedSession(handle *setupStartHandle, session AccountSetupSession) {
	if r == nil || nilInterface(session) {
		return
	}
	var cancelSession AccountSetupSession
	r.mu.Lock()
	stale := r.closed || handle == nil || handle.cancelled || handle.gen != r.startGen
	if stale {
		r.appendDrainingLocked(session)
		cancelSession = session
	} else {
		if !nilInterface(r.active) && r.active != session {
			r.appendDrainingLocked(r.active)
			cancelSession = r.active
		}
		r.active = session
	}
	r.mu.Unlock()
	if !nilInterface(cancelSession) {
		cancelSession.CancelAccountSetup()
	}
}

func (r *setupRuntime) isCurrentStart(requestID uint64) bool {
	if r == nil || requestID == 0 {
		return true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return !r.closed && requestID == r.startGen
}

func (r *setupRuntime) cancelPendingStart() {
	if r == nil {
		return
	}
	var cancelSession AccountSetupSession
	r.mu.Lock()
	r.startGen++
	if r.activeStart != nil {
		r.activeStart.cancelled = true
		if r.activeStart.started {
			r.drainingStarts = append(r.drainingStarts, r.activeStart)
		}
		r.activeStart = nil
	}
	if !nilInterface(r.active) {
		r.appendDrainingLocked(r.active)
		cancelSession = r.active
		r.active = nil
	}
	r.mu.Unlock()
	if !nilInterface(cancelSession) {
		cancelSession.CancelAccountSetup()
	}
}

func (r *setupRuntime) appendDrainingLocked(session AccountSetupSession) {
	if nilInterface(session) {
		return
	}
	for _, existing := range r.draining {
		if existing == session {
			return
		}
	}
	r.draining = append(r.draining, session)
}

func (r *setupRuntime) seedSession(session AccountSetupSession) {
	if r == nil || nilInterface(session) {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || !nilInterface(r.active) {
		return
	}
	r.active = session
}

func (r *setupRuntime) ownSession(session AccountSetupSession) bool {
	if r == nil || nilInterface(session) {
		return false
	}
	var prior AccountSetupSession
	r.mu.Lock()
	if r.closed {
		r.appendDrainingLocked(session)
		r.mu.Unlock()
		session.CancelAccountSetup()
		return false
	}
	if !nilInterface(r.active) && r.active != session {
		prior = r.active
		r.appendDrainingLocked(prior)
	}
	r.active = session
	r.mu.Unlock()
	if !nilInterface(prior) {
		prior.CancelAccountSetup()
	}
	return true
}

func (r *setupRuntime) trackDraining(session AccountSetupSession) {
	if r == nil || nilInterface(session) {
		return
	}
	r.mu.Lock()
	if r.active != session {
		r.appendDrainingLocked(session)
	}
	r.mu.Unlock()
}

func (r *setupRuntime) releaseSession(session AccountSetupSession) {
	if r == nil || nilInterface(session) {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.active == session {
		r.active = nil
	}
	filtered := r.draining[:0]
	for _, item := range r.draining {
		if item != session {
			filtered = append(filtered, item)
		}
	}
	r.draining = filtered
}

func (r *setupRuntime) collectSessionsLocked() []AccountSetupSession {
	sessions := make([]AccountSetupSession, 0, len(r.draining)+1)
	if !nilInterface(r.active) {
		sessions = append(sessions, r.active)
	}
	for _, item := range r.draining {
		if !nilInterface(item) && item != r.active {
			sessions = append(sessions, item)
		}
	}
	return sessions
}

func (r *setupRuntime) cancelActive() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.startGen++
	clear(r.input)
	r.input = nil
	clear(r.pendingSubmit)
	r.pendingSubmit = nil
	r.submitToken++
	if r.activeStart != nil {
		r.activeStart.cancelled = true
		if r.activeStart.started {
			r.drainingStarts = append(r.drainingStarts, r.activeStart)
		}
		r.activeStart = nil
	}
	sessions := r.collectSessionsLocked()
	r.mu.Unlock()
	for _, session := range sessions {
		session.CancelAccountSetup()
	}
}

func (r *setupRuntime) cancelAndJoin(timeout time.Duration) bool {
	if r == nil {
		return true
	}
	r.mu.Lock()
	r.closed = true
	r.startGen++
	clear(r.input)
	r.input = nil
	clear(r.pendingSubmit)
	r.pendingSubmit = nil
	r.submitToken++
	if r.activeStart != nil {
		r.activeStart.cancelled = true
		if r.activeStart.started {
			r.drainingStarts = append(r.drainingStarts, r.activeStart)
		}
		r.activeStart = nil
	}
	r.cleanDrainedStartsLocked()
	startDones := make([]<-chan struct{}, 0, len(r.drainingStarts))
	for _, item := range r.drainingStarts {
		if item != nil && item.started && item.done != nil {
			startDones = append(startDones, item.done)
		}
	}
	prior := r.joinUnverified
	sessions := r.collectSessionsLocked()
	r.mu.Unlock()

	for _, session := range sessions {
		session.CancelAccountSetup()
	}
	if len(startDones) == 0 && len(sessions) == 0 {
		return !prior
	}
	if prior || timeout <= 0 {
		r.mu.Lock()
		r.joinUnverified = true
		r.mu.Unlock()
		return false
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	if len(startDones) > 0 {
		cancelled := make(map[AccountSetupSession]struct{}, len(sessions))
		for _, session := range sessions {
			cancelled[session] = struct{}{}
		}
		for _, startDone := range startDones {
			select {
			case <-startDone:
			case <-ctx.Done():
				select {
				case <-startDone:
					continue
				default:
				}
				r.mu.Lock()
				r.joinUnverified = true
				r.mu.Unlock()
				return false
			}
		}

		// Re-collect sessions after all in-flight start calls have returned and
		// attached any newly created sessions.
		r.mu.Lock()
		r.cleanDrainedStartsLocked()
		sessions = r.collectSessionsLocked()
		r.mu.Unlock()

		for _, session := range sessions {
			if _, seen := cancelled[session]; !seen {
				session.CancelAccountSetup()
			}
		}
	}
	for _, session := range sessions {
		outcome := session.JoinAccountSetup(ctx)
		if ctx.Err() != nil || !validAccountSetupOutcome(outcome) {
			r.mu.Lock()
			r.joinUnverified = true
			r.mu.Unlock()
			return false
		}
		r.releaseSession(session)
	}
	return !prior
}

func (r *setupRuntime) trackInput(buf []byte) {
	if r == nil || len(buf) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		clear(buf)
		return
	}
	r.input = buf
}

func (r *setupRuntime) clearInput(extra []byte) {
	if r == nil {
		clear(extra)
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	clear(extra)
	clear(r.input)
	r.input = nil
	clear(r.pendingSubmit)
	r.pendingSubmit = nil
	r.submitToken++
}

func (r *setupRuntime) appendInput(current []byte, data []byte) []byte {
	if r != nil {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.closed {
			clear(current)
			clear(r.input)
			r.input = nil
			return nil
		}
	}
	needed := len(current) + len(data)
	var next []byte
	if cap(current) >= needed {
		next = append(current, data...)
	} else {
		newCap := max(needed, cap(current)*2)
		next = make([]byte, needed, newCap)
		copy(next, current)
		copy(next[len(current):], data)
		clear(current)
	}
	if r != nil {
		r.input = next
	}
	return next
}

func (r *setupRuntime) backspaceInput(current []byte) []byte {
	if r != nil {
		r.mu.Lock()
		defer r.mu.Unlock()
	}
	if len(current) == 0 {
		return current
	}
	_, size := utf8.DecodeLastRune(current)
	if size <= 0 || size > len(current) {
		size = 1
	}
	index := len(current) - size
	clear(current[index:])
	next := current[:index]
	if r != nil {
		r.input = next
	}
	return next
}

func (r *setupRuntime) stageSubmitInput(current []byte) (uint64, bool) {
	if r == nil {
		return 0, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || len(current) == 0 {
		clear(current)
		clear(r.input)
		r.input = nil
		return 0, false
	}
	clear(r.pendingSubmit)
	r.submitToken++
	r.pendingSubmit = current
	r.input = nil
	return r.submitToken, true
}

func (r *setupRuntime) claimSubmitInput(token uint64) []byte {
	if r == nil || token == 0 {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || token != r.submitToken || len(r.pendingSubmit) == 0 {
		return nil
	}
	claimed := r.pendingSubmit
	r.pendingSubmit = nil
	return claimed
}

func (r *setupRuntime) inputRuneCount(current []byte) (int, int) {
	if r != nil {
		r.mu.Lock()
		defer r.mu.Unlock()
	}
	return len(current), utf8.RuneCount(current)
}
