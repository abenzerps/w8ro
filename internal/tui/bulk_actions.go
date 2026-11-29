package tui

import (
	"context"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
)

const (
	bulkActionTimeout     = 40 * time.Second
	bulkActionJoinTimeout = 7 * time.Second
)

type BulkActionExecutor interface {
	ExecuteBulkAction(context.Context, BulkActionKind) BulkActionResult
}

type BulkActionAvailability interface {
	BulkActionsBuildUnavailable() bool
}

type BulkActionKind uint8

const (
	BulkActionRefreshModels BulkActionKind = iota + 1
	BulkActionRefreshQuota
)

type BulkActionOutcome uint8

const (
	BulkActionRefreshed BulkActionOutcome = iota + 1
	BulkActionPartial
	BulkActionUnavailable
	BulkActionUncertain
	BulkActionCompatibilityUpdateRequired
	BulkActionBuildUnavailable
)

type BulkActionResult struct {
	Outcome         BulkActionOutcome
	CleanupVerified bool
}

func (result BulkActionResult) valid() bool {
	switch result.Outcome {
	case BulkActionCompatibilityUpdateRequired, BulkActionRefreshed,
		BulkActionPartial,
		BulkActionUnavailable,
		BulkActionUncertain,
		BulkActionBuildUnavailable:
		return true
	default:
		return false
	}
}

type bulkActionSlotState uint8

const (
	bulkActionSlotIdle bulkActionSlotState = iota
	bulkActionSlotRunning
	bulkActionSlotCancelling
	bulkActionSlotCleanupUnverified
)

type bulkActionMessage struct {
	requestID uint64
	kind      BulkActionKind
	result    BulkActionResult
}

type bulkActionJoinTimeoutMessage struct {
	requestID uint64
	kind      BulkActionKind
}

type bulkActionCompletion struct {
	done      chan struct{}
	mu        sync.Mutex
	result    bulkActionMessage
	hasResult bool
}

func newBulkActionCompletion() *bulkActionCompletion {
	return &bulkActionCompletion{
		done: make(chan struct{}),
	}
}

func (c *bulkActionCompletion) finish(message bulkActionMessage) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.result = message
	c.hasResult = true
	c.mu.Unlock()
	close(c.done)
}

func (c *bulkActionCompletion) load() (bulkActionMessage, bool) {
	if c == nil {
		return bulkActionMessage{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.result, c.hasResult
}

type bulkActionSlot struct {
	state         bulkActionSlotState
	nextRequestID uint64
	requestID     uint64
	kind          BulkActionKind
	cancel        context.CancelFunc
	done          *bulkActionCompletion
	locked        bool
	quitAfterJoin bool
	runtime       *bulkActionRuntime
}

func newBulkActionSlot() bulkActionSlot {
	return bulkActionSlot{runtime: &bulkActionRuntime{}}
}

func (slot *bulkActionSlot) start(
	executor BulkActionExecutor,
	kind BulkActionKind,
	timeout time.Duration,
) (tea.Cmd, bool) {
	if slot == nil || slot.locked || slot.state != bulkActionSlotIdle ||
		slot.nextRequestID == ^uint64(0) || !validBulkActionKind(kind) {
		if slot != nil && slot.nextRequestID == ^uint64(0) {
			slot.locked = true
		}
		return nil, false
	}
	slot.nextRequestID++
	if slot.nextRequestID == 0 {
		slot.locked = true
		return nil, false
	}
	command, cancel, done := startBulkAction(
		executor,
		kind,
		slot.nextRequestID,
		timeout,
	)
	slot.state = bulkActionSlotRunning
	slot.requestID = slot.nextRequestID
	slot.kind = kind
	slot.cancel = cancel
	slot.done = done
	slot.quitAfterJoin = false
	if slot.runtime == nil {
		slot.runtime = &bulkActionRuntime{}
	}
	slot.runtime.own(slot.requestID, cancel, done)
	return command, true
}

func (slot *bulkActionSlot) cancelAndJoin(quit bool) tea.Cmd {
	if slot == nil ||
		(slot.state != bulkActionSlotRunning &&
			slot.state != bulkActionSlotCancelling) {
		return nil
	}
	slot.quitAfterJoin = slot.quitAfterJoin || quit
	if slot.state == bulkActionSlotCancelling {
		return nil
	}
	slot.state = bulkActionSlotCancelling
	if slot.cancel != nil {
		slot.cancel()
		slot.cancel = nil
	}
	return joinBulkAction(
		slot.requestID,
		slot.kind,
		slot.done,
		bulkActionJoinTimeout,
	)
}

func (slot *bulkActionSlot) finish(
	message bulkActionMessage,
) (BulkActionResult, bool, bool) {
	if slot == nil ||
		(slot.state != bulkActionSlotRunning &&
			slot.state != bulkActionSlotCancelling &&
			slot.state != bulkActionSlotCleanupUnverified) ||
		message.requestID == 0 || message.requestID != slot.requestID ||
		message.kind != slot.kind {
		return BulkActionResult{}, false, false
	}
	cleanupWasUnverified := slot.state == bulkActionSlotCleanupUnverified
	quit := slot.quitAfterJoin
	result := message.result
	verified := !cleanupWasUnverified && result.valid() && result.CleanupVerified
	if slot.runtime != nil {
		slot.runtime.complete(slot.requestID, verified)
	}
	slot.clearOwnership()
	if !verified {
		result = BulkActionResult{
			Outcome:         BulkActionUncertain,
			CleanupVerified: false,
		}
	}
	if result.Outcome == BulkActionUncertain || !result.CleanupVerified {
		slot.locked = true
	}
	return result, quit, true
}

func (slot *bulkActionSlot) joinTimedOut(
	message bulkActionJoinTimeoutMessage,
) (BulkActionResult, bool, bool) {
	if slot == nil || slot.state != bulkActionSlotCancelling ||
		message.requestID == 0 || message.requestID != slot.requestID ||
		message.kind != slot.kind {
		return BulkActionResult{}, false, false
	}
	slot.state = bulkActionSlotCleanupUnverified
	slot.locked = true
	slot.cancel = nil
	if slot.runtime != nil {
		slot.runtime.markJoinUnverified(slot.requestID)
	}
	return BulkActionResult{
		Outcome:         BulkActionUncertain,
		CleanupVerified: false,
	}, slot.quitAfterJoin, true
}

func (slot *bulkActionSlot) clearOwnership() {
	slot.state = bulkActionSlotIdle
	slot.requestID = 0
	slot.kind = 0
	slot.cancel = nil
	slot.done = nil
	slot.quitAfterJoin = false
}

func validBulkActionKind(kind BulkActionKind) bool {
	return kind == BulkActionRefreshModels || kind == BulkActionRefreshQuota
}

func startBulkAction(
	executor BulkActionExecutor,
	kind BulkActionKind,
	requestID uint64,
	timeout time.Duration,
) (tea.Cmd, context.CancelFunc, *bulkActionCompletion) {
	completion := newBulkActionCompletion()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	command := func() (returned tea.Msg) {
		result := BulkActionResult{
			Outcome:         BulkActionUncertain,
			CleanupVerified: false,
		}
		defer func() {
			if recover() != nil {
				result = BulkActionResult{
					Outcome:         BulkActionUncertain,
					CleanupVerified: false,
				}
			}
			message := bulkActionMessage{
				requestID: requestID,
				kind:      kind,
				result:    result,
			}
			completion.finish(message)
			cancel()
			returned = message
		}()
		if nilInterface(executor) || !validBulkActionKind(kind) ||
			requestID == 0 || timeout <= 0 {
			return nil
		}
		result = executor.ExecuteBulkAction(ctx, kind)
		return nil
	}
	return command, cancel, completion
}

func joinBulkAction(
	requestID uint64,
	kind BulkActionKind,
	completion *bulkActionCompletion,
	timeout time.Duration,
) tea.Cmd {
	return func() tea.Msg {
		if requestID == 0 || !validBulkActionKind(kind) ||
			completion == nil || completion.done == nil ||
			timeout <= 0 {
			return bulkActionJoinTimeoutMessage{
				requestID: requestID,
				kind:      kind,
			}
		}
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		select {
		case <-completion.done:
			message, ok := completion.load()
			if !ok {
				return bulkActionJoinTimeoutMessage{
					requestID: requestID,
					kind:      kind,
				}
			}
			return message
		case <-timer.C:
			select {
			case <-completion.done:
				message, ok := completion.load()
				if ok {
					return message
				}
			default:
			}
			return bulkActionJoinTimeoutMessage{
				requestID: requestID,
				kind:      kind,
			}
		}
	}
}

type bulkActionRuntime struct {
	mutex          sync.Mutex
	requestID      uint64
	cancel         context.CancelFunc
	done           *bulkActionCompletion
	joinUnverified bool
}

func (runtime *bulkActionRuntime) isJoinUnverified() bool {
	if runtime == nil {
		return false
	}
	runtime.mutex.Lock()
	defer runtime.mutex.Unlock()
	return runtime.joinUnverified
}

func (runtime *bulkActionRuntime) own(
	requestID uint64,
	cancel context.CancelFunc,
	done *bulkActionCompletion,
) {
	if runtime == nil {
		return
	}
	runtime.mutex.Lock()
	defer runtime.mutex.Unlock()
	runtime.requestID = requestID
	runtime.cancel = cancel
	runtime.done = done
}

func (runtime *bulkActionRuntime) complete(requestID uint64, verified bool) {
	if runtime == nil {
		return
	}
	runtime.mutex.Lock()
	defer runtime.mutex.Unlock()
	if requestID != 0 && requestID == runtime.requestID {
		runtime.requestID = 0
		runtime.cancel = nil
		runtime.done = nil
	}
	if !verified {
		runtime.joinUnverified = true
	}
}

func (runtime *bulkActionRuntime) release(requestID uint64) {
	runtime.complete(requestID, true)
}

func (runtime *bulkActionRuntime) markJoinUnverified(requestID uint64) {
	if runtime == nil {
		return
	}
	runtime.mutex.Lock()
	defer runtime.mutex.Unlock()
	if requestID != 0 && requestID == runtime.requestID {
		runtime.joinUnverified = true
	}
}

func (runtime *bulkActionRuntime) markCleanupUnverified() {
	if runtime == nil {
		return
	}
	runtime.mutex.Lock()
	runtime.joinUnverified = true
	runtime.mutex.Unlock()
}

func (runtime *bulkActionRuntime) verifyCompletion(
	requestID uint64,
	completion *bulkActionCompletion,
	prior bool,
) bool {
	message, ok := completion.load()
	verified := ok && message.result.valid() && message.result.CleanupVerified
	runtime.complete(requestID, verified)
	return verified && !prior
}

func (runtime *bulkActionRuntime) cancelAndJoin(timeout time.Duration) bool {
	if runtime == nil {
		return true
	}
	runtime.mutex.Lock()
	requestID := runtime.requestID
	cancel := runtime.cancel
	completion := runtime.done
	joinUnverified := runtime.joinUnverified
	runtime.mutex.Unlock()
	if requestID == 0 || cancel == nil || completion == nil || completion.done == nil {
		return !joinUnverified
	}
	cancel()
	select {
	case <-completion.done:
		return runtime.verifyCompletion(requestID, completion, joinUnverified)
	default:
	}
	if joinUnverified || timeout <= 0 {
		runtime.markCleanupUnverified()
		return false
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-completion.done:
		return runtime.verifyCompletion(requestID, completion, joinUnverified)
	case <-timer.C:
		select {
		case <-completion.done:
			return runtime.verifyCompletion(requestID, completion, joinUnverified)
		default:
		}
		runtime.markCleanupUnverified()
		return false
	}
}

func (current model) updateBulkAction(message bulkActionMessage) (tea.Model, tea.Cmd) {
	result, quit, accepted := current.bulkAction.finish(message)
	if !accepted {
		return current, nil
	}
	return current.handleBulkActionTerminal(message.kind, result, quit)
}

func (current model) updateBulkActionJoinTimeout(message bulkActionJoinTimeoutMessage) (tea.Model, tea.Cmd) {
	result, quit, accepted := current.bulkAction.joinTimedOut(message)
	if !accepted {
		return current, nil
	}
	return current.handleBulkActionTerminal(message.kind, result, quit)
}
