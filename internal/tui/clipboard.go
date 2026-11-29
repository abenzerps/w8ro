package tui

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
)

type clipboardSource uint8

const (
	clipboardURL clipboardSource = iota
	clipboardKey
)

const clipboardFallbackNotice = "Sent copy request to terminal. If it did not copy, select and copy it manually."

// ErrClipboardNoFallback indicates native clipboard copy is unavailable
// without terminal fallback and should display HeaderDependencies.ClipboardNoFallbackNotice.
var ErrClipboardNoFallback = errors.New("clipboard_unavailable")

func wrapClipboardNotice(notice string, width int) []string {
	limit := max(width, 1)
	lines := []string{}
	for _, word := range strings.Fields(notice) {
		last := len(lines) - 1
		if last < 0 || len(lines[last])+1+len(word) > limit {
			lines = append(lines, word)
		} else {
			lines[last] += " " + word
		}
	}
	return lines
}

type clipboardFallbackReady struct {
	requestID uint64
	source    clipboardSource
}

type clipboardOperation struct {
	requestID uint64
	source    clipboardSource
	payload   []byte
	cancel    context.CancelFunc
	done      chan struct{}
	running   bool
	cancelled bool
	fallback  bool
}

// clipboardOwner shares only the two explicit copy operations with program cleanup.
type clipboardOwner struct {
	mu             sync.Mutex
	active         *clipboardOperation
	closed         bool
	joinUnverified bool
}

func (*clipboardOwner) String() string   { return "[redacted clipboard operation]" }
func (*clipboardOwner) GoString() string { return "[redacted clipboard operation]" }

func (owner *clipboardOwner) prepare(source clipboardSource, id uint64, load func() ([]byte, error)) (*clipboardOperation, context.Context) {
	if owner == nil {
		return nil, nil
	}
	owner.mu.Lock()
	defer owner.mu.Unlock()
	if owner.closed {
		return nil, nil
	}
	if owner.active != nil {
		select {
		case <-owner.active.done:
		default:
			return nil, nil
		}
	}
	payload, err := load()
	if err != nil || len(payload) == 0 {
		clear(payload)
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), accountSetupClipboardTimeout)
	op := &clipboardOperation{requestID: id, source: source, payload: payload, cancel: cancel, done: make(chan struct{})}
	owner.active = op
	return op, ctx
}

func (owner *clipboardOwner) start(source clipboardSource, id uint64, writer ClipboardWriter, allowNoFallback bool, load func() ([]byte, error)) tea.Cmd {
	op, ctx := owner.prepare(source, id, load)
	if op == nil {
		return nil
	}
	// The command captures no borrower, creation result, or raw payload.
	return func() (msg tea.Msg) {
		raw := owner.claim(op)
		if raw == nil {
			return nil
		}
		defer owner.finish(op, raw)
		// Third-party writer panics never reach Bubble Tea's panic logger.
		defer func() {
			if recover() != nil {
				msg = setupClipboardResultMessage{requestID: id, source: source, success: false}
			}
		}()
		var (
			success      bool
			skipFallback bool
		)
		if writer != nil && ctx.Err() == nil {
			err := writer(ctx, string(raw))
			if err == nil {
				success = true
			} else if allowNoFallback && errors.Is(err, ErrClipboardNoFallback) {
				skipFallback = true
			}
		}
		return setupClipboardResultMessage{
			requestID:    id,
			source:       source,
			success:      success,
			skipFallback: skipFallback,
		}
	}
}

func (owner *clipboardOwner) claim(op *clipboardOperation) []byte {
	owner.mu.Lock()
	defer owner.mu.Unlock()
	if owner.closed || owner.active != op || op.cancelled || op.running {
		return nil
	}
	select {
	case <-op.done:
		return nil
	default:
	}
	op.running = true
	raw := op.payload
	op.payload = nil
	return raw
}

func (owner *clipboardOwner) finish(op *clipboardOperation, raw []byte) {
	clear(raw)
	owner.mu.Lock()
	defer owner.mu.Unlock()
	op.cancel()
	close(op.done)
}

func (owner *clipboardOwner) fallback(source clipboardSource, id uint64, load func() ([]byte, error)) tea.Cmd {
	op, _ := owner.prepare(source, id, load)
	if op == nil {
		return nil
	}
	owner.mu.Lock()
	op.fallback = true
	owner.mu.Unlock()
	return func() tea.Msg { return clipboardFallbackReady{requestID: id, source: source} }
}

// deliver is called only by the program filter, immediately before library execution.
func (owner *clipboardOwner) deliver(ready clipboardFallbackReady, accessible func() bool) tea.Msg {
	if owner == nil {
		return nil
	}
	owner.mu.Lock()
	defer owner.mu.Unlock()
	op := owner.active
	if owner.closed || op == nil || op.cancelled || op.running || op.source != ready.source || op.requestID != ready.requestID {
		return nil
	}
	select {
	case <-op.done:
		return nil
	default:
	}
	if !accessible() {
		owner.cancelLocked()
		return nil
	}
	defer clear(op.payload)
	defer func() { op.payload = nil; op.cancel(); close(op.done) }()
	return tea.SetClipboard(string(op.payload))()
}

func (owner *clipboardOwner) cancelSource(source clipboardSource) {
	if owner == nil {
		return
	}
	owner.mu.Lock()
	defer owner.mu.Unlock()
	if owner.active != nil && owner.active.source == source {
		owner.cancelLocked()
	}
}

func (owner *clipboardOwner) cancelLocked() {
	op := owner.active
	if op == nil || op.cancelled {
		return
	}
	op.cancelled = true
	op.cancel()
	if !op.running {
		clear(op.payload)
		op.payload = nil
		select {
		case <-op.done:
		default:
			close(op.done)
		}
	}
}

func (owner *clipboardOwner) close() {
	if owner == nil {
		return
	}
	owner.mu.Lock()
	defer owner.mu.Unlock()
	owner.closed = true
	owner.cancelLocked()
}

func (owner *clipboardOwner) closeAndJoin(timeout time.Duration) bool {
	if owner == nil {
		return true
	}
	owner.close()
	owner.mu.Lock()
	op := owner.active
	prior := owner.joinUnverified
	owner.mu.Unlock()
	if op == nil {
		return !prior
	}
	select {
	case <-op.done:
		return !prior
	default:
	}
	if prior || timeout <= 0 {
		owner.mu.Lock()
		owner.joinUnverified = true
		owner.mu.Unlock()
		return false
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-op.done:
		return !prior
	case <-timer.C:
		owner.mu.Lock()
		owner.joinUnverified = true
		owner.mu.Unlock()
		return false
	}
}

func (owner *clipboardOwner) cleanupUnverified() bool {
	if owner == nil {
		return false
	}
	owner.mu.Lock()
	defer owner.mu.Unlock()
	return owner.joinUnverified
}

func (current model) clipboardPayload(source clipboardSource) (payload []byte, err error) {
	defer func() {
		if recover() != nil {
			clear(payload)
			payload = nil
			err = errors.New("clipboard_unavailable")
		}
	}()
	if source == clipboardURL {
		if !isHTTPSURL(current.setupOAuthURL) {
			return nil, errors.New("clipboard_unavailable")
		}
		return []byte(current.setupOAuthURL), nil
	}
	if nilInterface(current.apiKeyCreatedResult) {
		return nil, errors.New("clipboard_unavailable")
	}
	err = current.apiKeyCreatedResult.UseRawKey(func(raw []byte) error { payload = append([]byte(nil), raw...); return nil })
	if err != nil {
		clear(payload)
		return nil, err
	}
	return payload, nil
}

func (current model) clipboardCurrent(source clipboardSource, id uint64) bool {
	if source == clipboardURL {
		return id == current.setupClipboardRequest && (current.setupFlow == setupFlowInput || current.setupFlow == setupFlowPresentation) && isHTTPSURL(current.setupOAuthURL)
	}
	return id == current.keyClipboardRequest && current.screen == screenAPIKeys && current.apiKeyFlow == apiKeyFlowCreated && !nilInterface(current.apiKeyCreatedResult)
}

func (current model) copyCreatedKey() (tea.Model, tea.Cmd) {
	if current.keyClipboardPending || nilInterface(current.apiKeyCreatedResult) {
		return current, nil
	}
	id := current.keyClipboardRequest + 1
	cmd := current.clipboard.start(clipboardKey, id, current.header.ClipboardWriter, current.clipboardNoFallbackNotice != "", func() ([]byte, error) { return current.clipboardPayload(clipboardKey) })
	if cmd == nil {
		return current, nil
	}
	current.keyClipboardRequest = id
	current.keyClipboardPending = true
	current.keyClipboardNotice = ""
	return current.normalized(), cmd
}

func (current *model) cancelKeyClipboard() {
	current.clipboard.cancelSource(clipboardKey)
	current.keyClipboardRequest++
	current.keyClipboardPending = false
	current.keyClipboardNotice = ""
}

func (current model) updateKeyClipboardResult(message setupClipboardResultMessage) (tea.Model, tea.Cmd) {
	if !current.keyClipboardPending || !current.clipboard.nativeResultPending(clipboardKey, message.requestID) || !current.clipboardCurrent(clipboardKey, message.requestID) {
		return current, nil
	}
	current.keyClipboardPending = false
	if message.success {
		current.keyClipboardNotice = "key copied"
		return current.normalized(), tea.Tick(accountSetupToastDuration, func(time.Time) tea.Msg {
			return setupClipboardToastDismissMessage{requestID: message.requestID, source: clipboardKey}
		})
	}
	if message.skipFallback && current.clipboardNoFallbackNotice != "" {
		current.keyClipboardNotice = current.clipboardNoFallbackNotice
		return current.normalized(), nil
	}
	current.keyClipboardNotice = clipboardFallbackNotice
	cmd := current.clipboard.fallback(clipboardKey, message.requestID, func() ([]byte, error) { return current.clipboardPayload(clipboardKey) })
	current.keyClipboardPending = cmd != nil
	if cmd == nil {
		current.keyClipboardNotice = "Could not copy key."
	}
	return current.normalized(), cmd
}

func (current model) clipboardFeedbackNotice() string {
	if current.screen == screenAPIKeys && current.apiKeyFlow == apiKeyFlowCreated {
		return current.keyClipboardNotice
	}
	return current.setupClipboardNotice
}

func (owner *clipboardOwner) fallbackFinished(source clipboardSource, id uint64) bool {
	if owner == nil {
		return false
	}
	owner.mu.Lock()
	defer owner.mu.Unlock()
	op := owner.active
	if op == nil || op.source != source || op.requestID != id || !op.fallback || op.cancelled {
		return false
	}
	select {
	case <-op.done:
		return true
	default:
		return false
	}
}

func (owner *clipboardOwner) nativeResultPending(source clipboardSource, id uint64) bool {
	if owner == nil {
		return false
	}
	owner.mu.Lock()
	defer owner.mu.Unlock()
	op := owner.active
	if op == nil {
		return false
	}
	if owner.closed || op.cancelled || op.fallback || op.source != source || op.requestID != id {
		return false
	}
	select {
	case <-op.done:
		return true
	default:
		return false
	}
}

func (current model) clipboardAccessible(source clipboardSource) (available bool) {
	defer func() {
		if recover() != nil {
			available = false
		}
	}()
	if source == clipboardURL {
		return isHTTPSURL(current.setupOAuthURL)
	}
	if nilInterface(current.apiKeyCreatedResult) {
		return false
	}
	err := current.apiKeyCreatedResult.UseRawKey(func(raw []byte) error { available = len(raw) > 0; return nil })
	return err == nil && available
}
