package tui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	coreaccounts "github.com/abenzerps/w8ro/internal/core/accounts"
)

func TestAPIKeysPresentationStatesAndSafeLabelRendering(t *testing.T) {
	// Loading
	loading := apiKeysPresentation(apiKeysFact{state: apiKeysLoading}, 0, 80, "http://127.0.0.1:8765/v1")
	if loading.title != "API Keys" || len(loading.lines) != 5 || loading.lines[4] != "Loading API keys…" {
		t.Fatalf("loading presentation = %#v", loading)
	}

	// Empty
	empty := apiKeysPresentation(apiKeysFact{state: apiKeysEmpty}, 0, 80, "http://127.0.0.1:8765/v1")
	if empty.title != "API Keys" || len(empty.lines) != 5 || empty.lines[4] != "No API keys have been created." {
		t.Fatalf("empty presentation = %#v", empty)
	}

	// Unavailable
	unavailable := apiKeysPresentation(apiKeysFact{state: apiKeysUnavailable}, 0, 80, "http://127.0.0.1:8765/v1")
	if unavailable.title != "API Keys" || len(unavailable.lines) != 5 || unavailable.lines[4] != "API keys could not be read. Press r to retry." {
		t.Fatalf("unavailable presentation = %#v", unavailable)
	}

	// Ready with safe label rendering (ANSI escape codes, tabs, newlines must be sanitized)
	rawRows := []APIKeyRow{
		{KeyID: "key-safe-1", Name: "Standard Key", CreatedAt: "2026-01-01T10:00:00Z"},
		{KeyID: "key-safe-2", Name: "Key\x1b[31mDangerous\x1b[0m\tName\nNewline", CreatedAt: "2026-01-02T10:00:00Z"},
	}
	ready := apiKeysPresentation(apiKeysFact{state: apiKeysReady, rows: rawRows}, 1, 80, "http://127.0.0.1:8765/v1")
	if ready.title != "API Keys" || len(ready.lines) != 7 {
		t.Fatalf("ready presentation line count = %d, want 7", len(ready.lines))
	}
	if ready.selectedLine == nil || *ready.selectedLine != 6 {
		t.Fatalf("ready selected line = %v, want 6", ready.selectedLine)
	}
	if !strings.Contains(ready.lines[4], "Name") || !strings.Contains(ready.lines[4], "ID") || !strings.Contains(ready.lines[4], "Created at") {
		t.Fatalf("ready header line missing required column titles: %q", ready.lines[4])
	}
	combined := strings.Join(ready.lines, "\n")
	if strings.Contains(combined, "\x1b[31m") || strings.Contains(combined, "\nNewline") || strings.Contains(combined, "\t") {
		t.Fatalf("unsafe characters leaked in presentation: %q", combined)
	}
	if !strings.Contains(combined, "key-safe-1") || !strings.Contains(combined, "key-safe-2") {
		t.Fatalf("key IDs missing from presentation: %q", combined)
	}
}

func TestAPIKeysDeterministicOrdering(t *testing.T) {
	rows := []APIKeyRow{
		{KeyID: "key-z", Name: "Zeta", CreatedAt: "2026-03-01T00:00:00Z"},
		{KeyID: "key-b", Name: "Beta", CreatedAt: "2026-01-01T00:00:00Z"},
		{KeyID: "key-a", Name: "Alpha", CreatedAt: "2026-01-01T00:00:00Z"},
		{KeyID: "key-m", Name: "Mu", CreatedAt: "2026-02-01T00:00:00Z"},
	}
	sortAPIKeyRows(rows)

	// Newest-first: 2026-03-01, 2026-02-01, then 2026-01-01 (tied: key-a before key-b)
	expectedOrder := []string{"key-z", "key-m", "key-a", "key-b"}
	for i, expected := range expectedOrder {
		if rows[i].KeyID != expected {
			t.Fatalf("row %d KeyID = %s, want %s", i, rows[i].KeyID, expected)
		}
	}
}

func TestAPIKeysNavigationStableSelectionAndReload(t *testing.T) {
	reader := &headerAPIKeysStub{
		rows: []APIKeyRow{
			{KeyID: "key-1", Name: "First", CreatedAt: "2026-01-01T00:00:00Z"},
			{KeyID: "key-2", Name: "Second", CreatedAt: "2026-01-02T00:00:00Z"},
			{KeyID: "key-3", Name: "Third", CreatedAt: "2026-01-03T00:00:00Z"},
		},
	}
	current := modelAtSize(96, 28)
	current.header.APIKeys = reader
	current.selection = 5 // API Keys index in main menu

	// Enter root API Keys directly.
	updated, command := current.Update(keyCode(tea.KeyEnter))
	current = updated.(model)
	if current.screen != screenAPIKeys || current.apiKeys.state != apiKeysLoading {
		t.Fatalf("API Keys did not open loading state: %#v", current)
	}
	if command == nil {
		t.Fatal("expected command from opening API Keys")
	}

	// Message arrives: sorted descending: key-3 (idx 0), key-2 (idx 1), key-1 (idx 2)
	msg := command()
	current = updateModel(t, current, msg)
	if current.apiKeys.state != apiKeysReady || len(current.apiKeys.rows) != 3 {
		t.Fatalf("apiKeys state = %#v", current.apiKeys)
	}
	if current.apiKeySelection != 0 || current.apiKeyTargetID != "key-3" {
		t.Fatalf("initial selection = %d target = %s, want 0/key-3", current.apiKeySelection, current.apiKeyTargetID)
	}

	// Move down to key-2 (idx 1)
	current = updateModel(t, current, keyText("s"))
	if current.apiKeySelection != 1 || current.apiKeyTargetID != "key-2" {
		t.Fatalf("after down selection = %d target = %s, want 1/key-2", current.apiKeySelection, current.apiKeyTargetID)
	}

	// Reload with 'r': key-2 should stay selected
	updated, reloadCmd := current.Update(keyText("r"))
	current = updated.(model)
	if current.apiKeys.state != apiKeysLoading {
		t.Fatalf("reload did not enter loading state: %#v", current)
	}
	if reloadCmd == nil {
		t.Fatal("expected reload command")
	}
	current = updateModel(t, current, reloadCmd())
	if current.apiKeys.state != apiKeysReady {
		t.Fatalf("reload failed: %#v", current.apiKeys)
	}
	if current.apiKeySelection != 1 || current.apiKeyTargetID != "key-2" {
		t.Fatalf("selection after reload = %d target = %s, want 1/key-2", current.apiKeySelection, current.apiKeyTargetID)
	}

	// Reader updates without key-2 (deleted): should clamp gracefully to key-1
	reader.rows = []APIKeyRow{
		{KeyID: "key-1", Name: "First", CreatedAt: "2026-01-01T00:00:00Z"},
	}
	updated, reloadCmd2 := current.Update(keyText("r"))
	current = updated.(model)
	current = updateModel(t, current, reloadCmd2())
	if current.apiKeySelection != 0 || current.apiKeyTargetID != "key-1" {
		t.Fatalf("selection after target deleted = %d target = %s, want 0/key-1", current.apiKeySelection, current.apiKeyTargetID)
	}

	// Esc returns to the selected root entry and invalidates/clears screen
	current = updateModel(t, current, keyCode(tea.KeyEscape))
	if current.screen != screenRoot || current.selection != 5 || current.focus != focusRail {
		t.Fatalf("Esc did not return to root: screen = %d selection = %d", current.screen, current.selection)
	}
}

func TestAPIKeysCancellationAndStaleResultDropped(t *testing.T) {
	blockReader := &blockingAPIKeysReader{started: make(chan struct{})}
	current := modelAtSize(96, 28)
	current.header.APIKeys = blockReader
	current.selection = 5 // API Keys index in main menu

	// Enter root API Keys directly.
	updated, command := current.Update(keyCode(tea.KeyEnter))
	current = updated.(model)
	firstReq := current.apiKeysRequest

	// Goroutine started
	go command()
	<-blockReader.started

	// Leave screen immediately via Esc
	current = updateModel(t, current, keyCode(tea.KeyEscape))
	if current.screen != screenRoot || current.selection != 5 || current.focus != focusRail {
		t.Fatalf("screen = %d selection = %d, want screenRoot and 5", current.screen, current.selection)
	}

	// Late message arrives from first request
	lateMsg := apiKeysMessage{
		requestID: firstReq,
		rows: []APIKeyRow{
			{KeyID: "key-late", Name: "Late", CreatedAt: "2026-01-01T00:00:00Z"},
		},
		ok: true,
	}
	current = updateModel(t, current, lateMsg)

	// Model must drop late result and not be affected
	if current.screen != screenRoot || len(current.apiKeys.rows) != 0 {
		t.Fatalf("late message corrupted model: screen = %d rows = %v", current.screen, current.apiKeys.rows)
	}
}

func TestAPIKeysReaderRejectsInvalidOrUnsafeRows(t *testing.T) {
	reader := &headerAPIKeysStub{
		rows: []APIKeyRow{
			{KeyID: "valid-key", Name: "Valid", CreatedAt: "2026-01-01T00:00:00Z"},
			{KeyID: "bad\x00key", Name: "Bad", CreatedAt: "2026-01-01T00:00:00Z"},
		},
	}
	cmd, cancel, done := startAPIKeysLoad(reader, 1, 2*time.Second)
	defer cancel()
	msg := cmd().(apiKeysMessage)
	<-done

	if msg.ok {
		t.Fatalf("invalid row was accepted: %#v", msg)
	}
}

type blockingAPIKeysReader struct {
	started chan struct{}
}

func (reader *blockingAPIKeysReader) ReadAPIKeys(ctx context.Context) ([]APIKeyRow, error) {
	close(reader.started)
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestAPIKeysReaderTimeoutProducesUnavailable(t *testing.T) {
	blockReader := &blockingAPIKeysReader{started: make(chan struct{})}
	cmd, cancel, done := startAPIKeysLoad(blockReader, 1, 20*time.Millisecond)
	defer cancel()
	msg := cmd().(apiKeysMessage)
	<-done

	if msg.ok {
		t.Fatal("timed-out read reported ok")
	}
}

func TestAPIKeysNilReaderProducesFailure(t *testing.T) {
	cmd, _, done := startAPIKeysLoad(nil, 1, time.Second)
	msg := cmd().(apiKeysMessage)
	<-done
	if msg.ok {
		t.Fatal("nil reader reported ok")
	}
}

func TestAPIKeysReaderErrorProducesUnavailable(t *testing.T) {
	errReader := &headerAPIKeysStub{err: errors.New("read error")}
	cmd, cancel, done := startAPIKeysLoad(errReader, 1, time.Second)
	defer cancel()
	msg := cmd().(apiKeysMessage)
	<-done
	if msg.ok {
		t.Fatal("error reader reported ok")
	}
}

func TestChronologicalOrderWithFractionalTimestamp(t *testing.T) {
	rows := []APIKeyRow{
		{KeyID: "earlier", Name: "Earlier", CreatedAt: "2026-01-01T00:00:00Z"},
		{KeyID: "later", Name: "Later", CreatedAt: "2026-01-01T00:00:00.1Z"},
	}
	sortAPIKeyRows(rows)
	if rows[0].KeyID != "later" {
		t.Fatalf("newest-first chronological order failed: first=%s, want later", rows[0].KeyID)
	}
}

func TestAccountDetailRetryRefreshesAvailability(t *testing.T) {
	current := modelAtSize(96, 28)
	current.screen = screenAccountDetail
	current.accounts = accountsFact{
		state: accountsReady,
		rows: []AccountRow{{
			AccountID:       "sentinel",
			DisplayLabel:    "Sentinel",
			ProviderID:      "google-gemini",
			Kind:            "personal",
			Enabled:         true,
			Authentication:  "ready",
			Setup:           "ready",
			ActivationReady: true,
		}},
	}
	current.activationAvailability = activationAvailabilityFact{
		state:           activationAvailabilityReady,
		gatewayServing:  true,
		managementReady: true,
	}
	current.activationAvailabilityRequest = 5
	updated, command := current.Update(keyText("r"))
	got := updated.(model)
	if command == nil || got.activationAvailabilityRequest <= 5 || got.activationAvailability.state != activationAvailabilityLoading {
		t.Fatalf("retry leaves prior availability enabled: command_nil=%t request=%d state=%d", command == nil, got.activationAvailabilityRequest, got.activationAvailability.state)
	}
}

func TestMetadataQueryUsesTwoSecondBudget(t *testing.T) {
	if apiKeysReadTimeout != 2*time.Second {
		t.Fatalf("API Keys budget=%s, expected 2s", apiKeysReadTimeout)
	}
}

type testCountingAPIKeysReader struct {
	started atomic.Int32
	entered chan struct{}
	unblock chan struct{}
}

func (r *testCountingAPIKeysReader) ReadAPIKeys(ctx context.Context) ([]APIKeyRow, error) {
	if r.started.Add(1) == 1 && r.entered != nil {
		close(r.entered)
	}
	select {
	case <-r.unblock:
		return []APIKeyRow{{KeyID: "k1", Name: "Key 1", CreatedAt: "2026-01-01T00:00:00Z"}}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestReloadDoesNotAccumulateUnfinishedQueries(t *testing.T) {
	reader := &testCountingAPIKeysReader{
		entered: make(chan struct{}),
		unblock: make(chan struct{}),
	}
	current := modelAtSize(96, 28)
	current.header.APIKeys = reader
	current.screen = screenAPIKeys
	current.apiKeys = apiKeysFact{state: apiKeysReady}

	// First reload triggers a read
	updated, cmd1 := current.Update(keyText("r"))
	current = updated.(model)
	if cmd1 == nil {
		t.Fatal("expected command from first reload")
	}
	if current.apiKeys.state != apiKeysLoading {
		t.Fatalf("expected state apiKeysLoading, got %d", current.apiKeys.state)
	}

	// Run first command asynchronously
	cmdDone := make(chan struct{})
	go func() {
		defer close(cmdDone)
		_ = cmd1()
	}()

	// Wait deterministically until reader has started
	select {
	case <-reader.entered:
	case <-time.After(5 * time.Second):
		close(reader.unblock)
		<-cmdDone
		t.Fatal("reader did not start within timeout")
	}
	if reader.started.Load() != 1 {
		t.Fatalf("reader expected started count 1, got %d", reader.started.Load())
	}

	// 15 rapid subsequent reloads while still in loading state: should be coalesced
	for i := 0; i < 15; i++ {
		updated, cmd := current.Update(keyText("r"))
		current = updated.(model)
		if cmd != nil {
			t.Fatalf("iteration %d: reload while loading should be coalesced (nil cmd)", i)
		}
	}

	// Verify only 1 reader was ever launched
	if count := reader.started.Load(); count != 1 {
		t.Fatalf("expected exactly 1 reader started, got %d", count)
	}

	// Unblock reader and wait for goroutine exit
	close(reader.unblock)
	select {
	case <-cmdDone:
	case <-time.After(5 * time.Second):
		t.Fatal("first reload command did not exit after unblock")
	}

	// Leave screen: leave must preserve ownership and cancel active query cleanly
	current = current.backToRoot()
	if !current.apiKeysRuntime.cancelAndJoin(500 * time.Millisecond) {
		t.Fatal("cleanup after leave failed or marked unverified")
	}
}

func TestJoinFailureIsNotResetByNewOwnership(t *testing.T) {
	runtime := newQueryRuntime()
	_, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	done1 := make(chan struct{})
	defer close(done1)
	runtime.own(1, cancel1, done1)
	if runtime.cancelAndJoin(time.Nanosecond) {
		t.Fatal("unexpected completed join")
	}
	_, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	done2 := make(chan struct{})
	defer close(done2)
	runtime.own(2, cancel2, done2)
	runtime.mutex.Lock()
	lost := !runtime.joinUnverified
	runtime.mutex.Unlock()
	if lost {
		t.Fatal("new ownership erased unverified cleanup of old query")
	}
}

func TestQuitDoesNotClaimSuccessAfterQueryJoinTimeout(t *testing.T) {
	header := testHeaderDependencies()
	initial := newModel(header)
	initial.apiKeysRuntime.defaultJoinTimeout = 10 * time.Millisecond
	_, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	defer close(done)
	initial.apiKeysRuntime.own(1, cancel, done)
	input, writer := io.Pipe()
	defer input.Close()
	defer writer.Close()
	var output synchronizedBuffer
	program, err := newProgramWithModel(input, &output, header, initial, tea.WithWindowSize(96, 28))
	if err != nil {
		t.Fatal(err)
	}
	result := make(chan programResult, 1)
	go func() {
		final, runErr := program.Run()
		result <- programResult{model: final, err: runErr}
	}()
	waitForProgramOutput(t, &output, "API http://127.0.0.1:8765/v1")
	program.Send(tea.Quit())
	completed := awaitProgramResult(t, result)
	if !initial.apiKeysRuntime.isJoinUnverified() {
		t.Fatal("unfinished query join timeout was not recorded as unverified")
	}
	if !errors.Is(completed.err, errQueryCleanupUnverified) {
		t.Fatalf("program run error = %v, want errQueryCleanupUnverified", completed.err)
	}
}

func TestSelectedKeyStaysVisibleInLongList(t *testing.T) {
	current := modelAtSize(54, 14)
	current.screen = screenAPIKeys
	current.apiKeys = apiKeysFact{state: apiKeysReady}
	for i := 0; i < 64; i++ {
		current.apiKeys.rows = append(current.apiKeys.rows, APIKeyRow{
			KeyID:     fmt.Sprintf("sentinel-%02d", i),
			Name:      "Sentinel",
			CreatedAt: "2026-01-01T00:00:00Z",
		})
	}
	current.focus = focusContext
	current = updateModel(t, current, keyCode(tea.KeyEnd))
	selected := current.contextPresentation().selectedLine
	if selected == nil || *selected < current.contextOffset || *selected >= current.contextOffset+current.contextHeight() {
		t.Fatalf("selection outside visible viewport: selected=%d offset=%d height=%d", current.apiKeySelection, current.contextOffset, current.contextHeight())
	}
}

type delayedLeaveAPIKeyReader struct {
	entered chan struct{}
	release <-chan struct{}
}

func (r delayedLeaveAPIKeyReader) ReadAPIKeys(ctx context.Context) ([]APIKeyRow, error) {
	r.entered <- struct{}{}
	<-ctx.Done()
	<-r.release
	return nil, ctx.Err()
}

func TestRapidLeaveReentryBoundsExecutingReaders(t *testing.T) {
	entered := make(chan struct{}, 16)
	release := make(chan struct{})
	completed := make(chan struct{}, 16)
	current := modelAtSize(96, 28)
	current.selection = 5
	current.header.APIKeys = delayedLeaveAPIKeyReader{entered: entered, release: release}
	launched := 0
	defer func() {
		current.apiKeysRuntime.cancelActive()
		close(release)
		for i := 0; i < launched; i++ {
			select {
			case <-completed:
			case <-time.After(time.Second):
				t.Error("test command did not finish")
				return
			}
		}
		if !current.apiKeysRuntime.cancelAndJoin(time.Second) {
			t.Error("test cleanup join failed")
		}
	}()
	for i := 0; i < 16; i++ {
		next, command := current.Update(keyCode(tea.KeyEnter))
		current = next.(model)
		if command == nil {
			break
		}
		launched++
		go func() {
			command()
			completed <- struct{}{}
		}()
		select {
		case <-entered:
		case <-time.After(time.Second):
			t.Fatal("reader did not enter")
		}
		next, _ = current.Update(keyCode(tea.KeyEsc))
		current = next.(model)
	}
	if launched > 1 {
		t.Fatalf("rapid leave/reentry launched %d readers before prior cancellation cleanup completed", launched)
	}
}

func TestPendingReaderExecutesAfterDraining(t *testing.T) {
	entered := make(chan struct{}, 2)
	release1 := make(chan struct{})
	current := modelAtSize(96, 28)
	current.selection = 5
	current.header.APIKeys = delayedLeaveAPIKeyReader{entered: entered, release: release1}
	defer func() {
		current.apiKeysRuntime.cancelActive()
		select {
		case <-release1:
		default:
			close(release1)
		}
		current.apiKeysRuntime.cancelAndJoin(time.Second)
	}()

	// 1. Enter screen -> starts reader 1
	next, cmd1 := current.Update(keyCode(tea.KeyEnter))
	current = next.(model)
	if cmd1 == nil {
		t.Fatal("expected first command to be non-nil")
	}
	firstReq := current.apiKeysRequest
	msgCh := make(chan tea.Msg, 1)
	go func() { msgCh <- cmd1() }()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("reader 1 did not enter")
	}

	// 2. Leave screen -> cancels reader 1
	next, _ = current.Update(keyCode(tea.KeyEsc))
	current = next.(model)

	// 3. Re-enter screen while reader 1 is draining -> command is nil, pending is true
	next, cmd2 := current.Update(keyCode(tea.KeyEnter))
	current = next.(model)
	if cmd2 != nil {
		t.Fatalf("expected nil command while draining, got %T", cmd2)
	}
	if !current.apiKeysPending {
		t.Fatal("expected apiKeysPending to be true")
	}

	// 4. Release reader 1 -> reader 1 completes and delivers stale cancellation message
	close(release1)
	staleMsg := <-msgCh
	next, pendingCmd := current.Update(staleMsg)
	current = next.(model)

	// 5. Completion of draining must automatically launch the pending reader
	if pendingCmd == nil {
		t.Fatal("pending reader was not launched after draining completed")
	}
	if current.apiKeysPending {
		t.Fatal("apiKeysPending should be cleared after launching pending command")
	}
	if current.apiKeysRequest <= firstReq {
		t.Fatalf("apiKeysRequest did not increment for pending load: got %d, first %d", current.apiKeysRequest, firstReq)
	}
	// Drain the launched command
	go pendingCmd()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("pending reader did not enter")
	}
}

func TestEveryAccountReloadInvalidatesReadyAvailability(t *testing.T) {
	for _, action := range []AccountAction{AccountActionEnable, AccountActionDisable, AccountActionDelete, AccountActionPrefer} {
		t.Run(fmt.Sprint(action), func(t *testing.T) {
			current := modelAtSize(96, 28)
			current.screen = screenAccountDetail
			current.accountFlow = accountFlowApplying
			current.accountPendingAction = action
			current.activationAvailability = activationAvailabilityFact{
				state:           activationAvailabilityReady,
				gatewayServing:  true,
				managementReady: true,
			}
			current.activationAvailabilityRequest = 5
			next, command := current.Update(accountActionMessage{
				action:  action,
				outcome: AccountActionSucceeded,
			})
			got := next.(model)
			if command == nil || got.activationAvailabilityRequest <= 5 || got.activationAvailability.state != activationAvailabilityLoading {
				t.Fatalf("accounts reload kept stale ready fact: request=%d state=%d", got.activationAvailabilityRequest, got.activationAvailability.state)
			}
		})
	}
}

func TestSetupSuccessInvalidatesReadyAvailability(t *testing.T) {
	current := modelAtSize(96, 28)
	current.setupFlow = setupFlowJoining
	current.setupOutcomeFacts = []string{"catalog_ready provider-test"}
	current.activationAvailability = activationAvailabilityFact{
		state:           activationAvailabilityReady,
		gatewayServing:  true,
		managementReady: true,
	}
	current.activationAvailabilityRequest = 10
	next, command := current.Update(setupJoinedMessage{
		outcome:   AccountSetupSucceeded,
		completed: true,
	})
	got := next.(model)
	if command == nil || got.activationAvailabilityRequest <= 10 || got.activationAvailability.state != activationAvailabilityLoading {
		t.Fatalf("setup reload kept stale ready fact: request=%d state=%d", got.activationAvailabilityRequest, got.activationAvailability.state)
	}
}

func TestAPIKeysLocalTimeFormattingAndBoundaries(t *testing.T) {
	utcPlus3 := time.FixedZone("UTC+3", 3*3600)
	utcMinus5 := time.FixedZone("UTC-5", -5*3600)

	tests := []struct {
		name     string
		raw      string
		loc      *time.Location
		expected string
	}{
		{
			name:     "UTC+3 standard afternoon time",
			raw:      "2026-10-12T11:35:00Z",
			loc:      utcPlus3,
			expected: "12 Oct 2026 14:35",
		},
		{
			name:     "UTC conversion without offset",
			raw:      "2026-10-12T11:35:00Z",
			loc:      time.UTC,
			expected: "12 Oct 2026 11:35",
		},
		{
			name:     "Year and day rollover to new year (Dec 31 22:30 UTC -> Jan 01 01:30 UTC+3)",
			raw:      "2026-12-31T22:30:00Z",
			loc:      utcPlus3,
			expected: "01 Jan 2027 01:30",
		},
		{
			name:     "Month rollover (Feb 28 23:45 UTC -> Mar 01 02:45 UTC+3 in non-leap year 2026)",
			raw:      "2026-02-28T23:45:00Z",
			loc:      utcPlus3,
			expected: "01 Mar 2026 02:45",
		},
		{
			name:     "Negative offset year rollback (Jan 01 01:15 UTC -> Dec 31 20:15 UTC-5)",
			raw:      "2026-01-01T01:15:00Z",
			loc:      utcMinus5,
			expected: "31 Dec 2025 20:15",
		},
		{
			name:     "Single digit day zero padding (May 7)",
			raw:      "2026-05-07T08:09:00Z",
			loc:      time.UTC,
			expected: "07 May 2026 08:09",
		},
		{
			name:     "Nanosecond precision input formatted cleanly without subseconds",
			raw:      "2026-10-12T14:35:22.987654321Z",
			loc:      time.UTC,
			expected: "12 Oct 2026 14:35",
		},
		{
			name:     "Malformed raw string falls back safely to sanitized text",
			raw:      "invalid-not-a-timestamp",
			loc:      utcPlus3,
			expected: "invalid-not-a-timestamp",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := formatCreatedAt(tc.raw, tc.loc)
			if got != tc.expected {
				t.Fatalf("formatCreatedAt(%q, %v) = %q, want %q", tc.raw, tc.loc, got, tc.expected)
			}
		})
	}
}

func TestAPIKeysNewestFirstSortingWithSubsecondPrecision(t *testing.T) {
	rows := []APIKeyRow{
		{KeyID: "key-old", Name: "Old", CreatedAt: "2026-10-12T10:00:00Z"},
		{KeyID: "key-same-min-early", Name: "Early in minute", CreatedAt: "2026-10-12T14:35:10Z"},
		{KeyID: "key-same-min-late", Name: "Late in minute", CreatedAt: "2026-10-12T14:35:50Z"},
		{KeyID: "key-subsecond-low", Name: "Subsecond low", CreatedAt: "2026-10-12T14:35:30.100000000Z"},
		{KeyID: "key-subsecond-high", Name: "Subsecond high", CreatedAt: "2026-10-12T14:35:30.900000000Z"},
		{KeyID: "key-tied-z", Name: "Tied Z", CreatedAt: "2026-10-12T12:00:00Z"},
		{KeyID: "key-tied-a", Name: "Tied A", CreatedAt: "2026-10-12T12:00:00Z"},
		{KeyID: "key-newest", Name: "Newest", CreatedAt: "2026-10-12T18:00:00Z"},
	}

	sortAPIKeyRows(rows)

	wantIDs := []string{
		"key-newest",         // 18:00:00
		"key-same-min-late",  // 14:35:50
		"key-subsecond-high", // 14:35:30.900
		"key-subsecond-low",  // 14:35:30.100
		"key-same-min-early", // 14:35:10
		"key-tied-a",         // 12:00:00 (tie-break ascending by KeyID)
		"key-tied-z",         // 12:00:00 (tie-break ascending by KeyID)
		"key-old",            // 10:00:00
	}

	for i, want := range wantIDs {
		if rows[i].KeyID != want {
			t.Fatalf("sorted row %d KeyID = %q, want %q", i, rows[i].KeyID, want)
		}
	}
}

func TestAPIKeysPresentationHeadersSelectionAndViewport(t *testing.T) {
	rows := []APIKeyRow{
		{KeyID: "k-1", Name: "Key One", CreatedAt: "2026-10-12T14:35:00Z"},
		{KeyID: "k-2", Name: "Key Two", CreatedAt: "2026-10-12T13:35:00Z"},
		{KeyID: "k-3", Name: "Key Three", CreatedAt: "2026-10-12T12:35:00Z"},
	}

	// Four guidance lines precede the table header; selection 0 is line 5.
	p0 := apiKeysPresentationWithLocation(apiKeysFact{state: apiKeysReady, rows: rows}, 0, 100, time.UTC, "http://127.0.0.1:8765/v1")
	if len(p0.lines) != 8 {
		t.Fatalf("presentation lines = %d, want 8", len(p0.lines))
	}
	if p0.selectedLine == nil || *p0.selectedLine != 5 {
		t.Fatalf("selection 0 selectedLine = %v, want 5", p0.selectedLine)
	}
	if !strings.Contains(p0.lines[4], "Created at") || !strings.Contains(p0.lines[4], "ID") {
		t.Fatalf("line 4 missing header: %q", p0.lines[4])
	}

	// Selection 2 follows the same prefix and header at line 7.
	p2 := apiKeysPresentationWithLocation(apiKeysFact{state: apiKeysReady, rows: rows}, 2, 100, time.UTC, "http://127.0.0.1:8765/v1")
	if p2.selectedLine == nil || *p2.selectedLine != 7 {
		t.Fatalf("selection 2 selectedLine = %v, want 7", p2.selectedLine)
	}

	// Empty rows -> no header, no selection
	pEmpty := apiKeysPresentationWithLocation(apiKeysFact{state: apiKeysReady, rows: nil}, 0, 100, time.UTC, "http://127.0.0.1:8765/v1")
	if len(pEmpty.lines) != 5 || pEmpty.lines[4] != "No API keys have been created." {
		t.Fatalf("empty lines = %#v", pEmpty.lines)
	}
	if pEmpty.selectedLine != nil {
		t.Fatalf("empty selectedLine = %v, want nil", pEmpty.selectedLine)
	}

	// Viewport behavior with ensureAPIKeySelectionVisible:
	// 1. Constrained height 1: selection 0 must have contextOffset 5 (so data row 0 is visible, not hidden behind header)
	m := modelAtSize(96, 28)
	m.screen = screenAPIKeys
	m.apiKeys = apiKeysFact{state: apiKeysReady, rows: rows}
	m.apiKeySelection = 0
	m.layout.BodyHeight = 2 // One title row and one content row.
	m.ensureAPIKeySelectionVisible()
	if m.contextHeight() != 1 || m.contextOffset != 5 {
		t.Fatalf("height 1 selection 0 contextOffset = %d, want 5", m.contextOffset)
	}

	// 2. Normal height: selection 0 must have contextOffset 0 (header and row 0 visible)
	mNormal := modelAtSize(96, 28)
	mNormal.screen = screenAPIKeys
	mNormal.apiKeys = apiKeysFact{state: apiKeysReady, rows: rows}
	mNormal.apiKeySelection = 0
	mNormal.ensureAPIKeySelectionVisible()
	if mNormal.contextOffset != 0 {
		t.Fatalf("normal height selection 0 contextOffset = %d, want 0", mNormal.contextOffset)
	}
}

func TestAPIKeysResponsiveColumnWidths(t *testing.T) {
	rows := []APIKeyRow{
		{
			KeyID:     "ak-12345678901234567890123456789012",
			Name:      "Very Long API Key Name That Exceeds Normal Width Bounds In Small Terminals",
			CreatedAt: "2026-10-12T11:35:00Z",
		},
	}
	utcPlus3 := time.FixedZone("UTC+3", 3*3600)

	// Even in a narrow pane width (e.g., 45 cols), minimumWidths ensures "Created at" and full date "12 Oct 2026 14:35" survive
	p := apiKeysPresentationWithLocation(apiKeysFact{state: apiKeysReady, rows: rows}, 0, 45, utcPlus3, "http://127.0.0.1:8765/v1")
	if len(p.lines) != 6 {
		t.Fatalf("lines count = %d, want 6", len(p.lines))
	}
	headerLine := p.lines[4]
	dataLine := p.lines[5]

	if !strings.Contains(headerLine, "Created at") || !strings.Contains(headerLine, "ID") {
		t.Fatalf("header line dropped Created at / ID: %q", headerLine)
	}
	if !strings.Contains(dataLine, "12 Oct 2026 14:35") {
		t.Fatalf("data line truncated formatted date: %q", dataLine)
	}
}

func TestRootMenuOrderAndAPIKeysDispatch(t *testing.T) {
	wantItems := [9]string{"Add Account", "Manage Accounts", "Models", "Quota Status", "Platforms", "API Keys", "Service", "System", "Exit"}
	if got := mainMenuItems(); got != wantItems {
		t.Fatalf("mainMenuItems() = %#v, want %#v", got, wantItems)
	}
	for _, test := range []struct {
		selection int
		screen    screenID
	}{{4, screenPlatforms}, {5, screenAPIKeys}, {6, screenService}, {7, screenSystemList}} {
		current := modelAtSize(96, 28)
		current.selection = test.selection
		current = updateModel(t, current, keyCode(tea.KeyEnter))
		if current.screen != test.screen {
			t.Fatalf("entry %d screen=%d want %d", test.selection, current.screen, test.screen)
		}
		if test.screen == screenSystemList {
			for _, item := range current.systemItems() {
				if systemItemLabel(item) == "API Keys" {
					t.Fatal("System duplicates the root API Keys entry")
				}
			}
		}
		for _, key := range []tea.KeyPressMsg{keyCode(tea.KeyEscape), keyText("q")} {
			back := updateModel(t, current, key)
			if back.screen != screenRoot || back.selection != test.selection || back.focus != focusRail {
				t.Fatalf("entry %d back=%#v", test.selection, back)
			}
		}
	}
}

func TestAPIKeysShortAndDottedIDs(t *testing.T) {
	shortIDs := []string{
		"k-1",
		"k-12345678",
		"short.id",
		"12345678901", // exactly 11 runes
	}
	for _, id := range shortIDs {
		cand := apiKeyCandidateDisplayID(id)
		if cand != id {
			t.Fatalf("short ID %q was abbreviated to %q", id, cand)
		}
	}

	dottedRows := []APIKeyRow{
		{KeyID: "alpha.beta.gamma", Name: "Dotted A", CreatedAt: "2026-10-10T10:00:00Z"},
		{KeyID: "app.service.key-01", Name: "Dotted B", CreatedAt: "2026-10-10T11:00:00Z"},
	}
	for _, row := range dottedRows {
		if !row.valid() {
			t.Fatalf("valid dotted ID rejected: %#v", row)
		}
	}
	p := apiKeysPresentationWithLocation(apiKeysFact{state: apiKeysReady, rows: dottedRows}, 0, 100, time.UTC, "http://127.0.0.1:8765/v1")
	if len(p.lines) != 7 {
		t.Fatalf("dotted rows line count = %d, want 7", len(p.lines))
	}
	// "alpha.beta.gamma" has 16 runes -> 6+…+4: "alpha.…ma"
	// "app.service.key-01" has 18 runes -> 6+…+4: "app.se…y-01"
	combined := strings.Join(p.lines, "\n")
	if !strings.Contains(combined, "alpha.…amma") || !strings.Contains(combined, "app.se…y-01") {
		t.Fatalf("dotted keys candidate format missing in presentation: %q", combined)
	}
}

func TestAPIKeysForced64ByteCollisionAndDualSideTableThreshold(t *testing.T) {
	// Setup 64-byte IDs for the collision case
	idA := strings.Repeat("a", 59) + "x" + "abcd"
	idB := strings.Repeat("a", 59) + "y" + "abcd"

	candA := apiKeyCandidateDisplayID(idA)
	candB := apiKeyCandidateDisplayID(idB)
	if candA != "aaaaaa…abcd" || candB != "aaaaaa…abcd" {
		t.Fatalf("candidates mismatch: candA=%q candB=%q, want 'aaaaaa…abcd'", candA, candB)
	}

	rows := []APIKeyRow{
		{KeyID: idA, Name: "Key Alpha", CreatedAt: "2026-10-12T11:35:00Z"},
		{KeyID: idB, Name: "Key Beta", CreatedAt: "2026-10-12T11:35:00Z"},
	}

	resolved := resolveDisplayIDs(rows)
	if resolved[0] != idA || resolved[1] != idB {
		t.Fatalf("collision not resolved to full IDs: got %q, %q", resolved[0], resolved[1])
	}

	utcPlus3 := time.FixedZone("UTC+3", 3*3600)
	// minTableWidth = 4 + 3 + 64 + 3 + 17 = 91

	// Side 1: width >= minTableWidth (e.g. width 100) -> Compact Table Mode
	pTable := apiKeysPresentationWithLocation(apiKeysFact{state: apiKeysReady, rows: rows}, 0, 100, utcPlus3, "http://127.0.0.1:8765/v1")
	if len(pTable.lines) != 7 {
		t.Fatalf("table mode line count = %d, want 7", len(pTable.lines))
	}
	if !strings.Contains(pTable.lines[4], "Name") || !strings.Contains(pTable.lines[4], "ID") || !strings.Contains(pTable.lines[4], "Created at") {
		t.Fatalf("table mode header line invalid: %q", pTable.lines[4])
	}
	if !strings.Contains(pTable.lines[5], idA) || !strings.Contains(pTable.lines[6], idB) {
		t.Fatalf("table mode lines missing full distinguishing IDs: %q, %q", pTable.lines[5], pTable.lines[6])
	}
	if pTable.selectedLine == nil || *pTable.selectedLine != 5 {
		t.Fatalf("table mode selectedLine = %v, want 5", pTable.selectedLine)
	}

	// Side 2: width < minTableWidth (e.g. width 54) -> Wrapped Multi-Line Mode
	pWrapped := apiKeysPresentationWithLocation(apiKeysFact{state: apiKeysReady, rows: rows}, 1, 54, utcPlus3, "http://127.0.0.1:8765/v1")
	// Four guidance lines plus two three-line records make ten content lines.
	if len(pWrapped.lines) != 10 {
		t.Fatalf("wrapped mode line count = %d, want 10; lines=%#v", len(pWrapped.lines), pWrapped.lines)
	}

	// Verify all physical lines fit within width 54
	for i, line := range pWrapped.lines {
		if w := lipgloss.Width(line); w > 54 {
			t.Fatalf("wrapped line %d exceeds width 54 (width=%d): %q", i, w, line)
		}
	}

	// Verify Record 0 (lines 4..6)
	if !strings.Contains(pWrapped.lines[4], "Key Alpha") || !strings.Contains(pWrapped.lines[4], "12 Oct 2026 14:35") {
		t.Fatalf("record 0 summary line invalid: %q", pWrapped.lines[4])
	}
	if !strings.HasPrefix(pWrapped.lines[5], "  ID: ") || !strings.HasPrefix(pWrapped.lines[6], "      ") {
		t.Fatalf("record 0 ID indentation invalid: line1=%q line2=%q", pWrapped.lines[5], pWrapped.lines[6])
	}
	// Verify byte-exact reconstruction of idA from wrapped chunks
	chunk0_A := strings.TrimPrefix(pWrapped.lines[5], "  ID: ")
	chunk1_A := strings.TrimPrefix(pWrapped.lines[6], "      ")
	if chunk0_A+chunk1_A != idA {
		t.Fatalf("record 0 byte-exact reconstruction failed: got %q, want %q", chunk0_A+chunk1_A, idA)
	}

	// Verify Record 1 (lines 7..9)
	if !strings.Contains(pWrapped.lines[7], "Key Beta") || !strings.Contains(pWrapped.lines[7], "12 Oct 2026 14:35") {
		t.Fatalf("record 1 summary line invalid: %q", pWrapped.lines[7])
	}
	chunk0_B := strings.TrimPrefix(pWrapped.lines[8], "  ID: ")
	chunk1_B := strings.TrimPrefix(pWrapped.lines[9], "      ")
	if chunk0_B+chunk1_B != idB {
		t.Fatalf("record 1 byte-exact reconstruction failed: got %q, want %q", chunk0_B+chunk1_B, idB)
	}

	// Verify distinguishing characters 'x' and 'y' survive cleanly in the second chunk
	if !strings.Contains(pWrapped.lines[6], "xabcd") || !strings.Contains(pWrapped.lines[9], "yabcd") {
		t.Fatalf("distinguishing chars lost: line2=%q line5=%q", pWrapped.lines[6], pWrapped.lines[9])
	}

	// Verify selection 1 maps to record 1's summary line (line 7)
	if pWrapped.selectedLine == nil || *pWrapped.selectedLine != 7 {
		t.Fatalf("wrapped mode selection 1 selectedLine = %v, want 7", pWrapped.selectedLine)
	}
}

func TestAPIKeysSameNameAndTimestampCollision(t *testing.T) {
	idA := strings.Repeat("a", 59) + "x" + "abcd"
	idB := strings.Repeat("a", 59) + "y" + "abcd"
	utc := time.UTC

	rows := []APIKeyRow{
		{KeyID: idA, Name: "IdenticalName", CreatedAt: "2026-10-10T14:00:00Z"},
		{KeyID: idB, Name: "IdenticalName", CreatedAt: "2026-10-10T14:00:00Z"},
	}

	// In narrow 54-cell view
	p := apiKeysPresentationWithLocation(apiKeysFact{state: apiKeysReady, rows: rows}, 0, 54, utc, "http://127.0.0.1:8765/v1")
	if len(p.lines) != 10 {
		t.Fatalf("expected 10 lines, got %d", len(p.lines))
	}

	// Summary lines are identical
	if p.lines[4] != p.lines[7] {
		t.Fatalf("expected identical summary lines, got %q vs %q", p.lines[4], p.lines[7])
	}

	// But overall record blocks MUST NOT be identical (distinguished by ID lines)
	blockA := strings.Join(p.lines[4:7], "\n")
	blockB := strings.Join(p.lines[7:10], "\n")
	if blockA == blockB {
		t.Fatalf("records are indistinguishable: blockA == blockB == %q", blockA)
	}
	if !strings.Contains(blockA, "xabcd") || !strings.Contains(blockB, "yabcd") {
		t.Fatalf("distinguishing characters missing from blocks: blockA=%q blockB=%q", blockA, blockB)
	}
}

func TestAPIKeysNarrow44ColumnsPreservesExact17CellDate(t *testing.T) {
	rows := []APIKeyRow{
		{KeyID: "key-standard", Name: "StandardKey", CreatedAt: "2026-10-10T14:00:00Z"},
	}
	utc := time.UTC

	// At 44 cols, minTableWidth = 38 <= 44 -> single line table
	p := apiKeysPresentationWithLocation(apiKeysFact{state: apiKeysReady, rows: rows}, 0, 44, utc, "http://127.0.0.1:8765/v1")
	if len(p.lines) != 6 {
		t.Fatalf("expected 6 lines, got %d", len(p.lines))
	}
	dataLine := p.lines[5]
	expectedDate := "10 Oct 2026 14:00"
	if lipgloss.Width(expectedDate) != 17 {
		t.Fatalf("expectedDate width = %d, want 17", lipgloss.Width(expectedDate))
	}
	if !strings.Contains(dataLine, expectedDate) {
		t.Fatalf("data line truncated 17-cell date: %q", dataLine)
	}
	if strings.Contains(dataLine, "10 Oct 2026 14:…") || strings.Contains(dataLine, "10 Oct 2026 14:...") {
		t.Fatalf("date column truncated with ellipsis: %q", dataLine)
	}
}

func TestAPIKeysResizeTransitionsAndStableSelection(t *testing.T) {
	idA := strings.Repeat("a", 59) + "x" + "abcd"
	idB := strings.Repeat("a", 59) + "y" + "abcd"

	// Width 130 provides ContextContentWidth >= 91 in wide layout
	m := modelAtSize(130, 28)
	m.screen = screenAPIKeys
	m.apiKeys = apiKeysFact{
		state: apiKeysReady,
		rows: []APIKeyRow{
			{KeyID: idA, Name: "Key A", CreatedAt: "2026-10-12T11:35:00Z"},
			{KeyID: idB, Name: "Key B", CreatedAt: "2026-10-12T11:35:00Z"},
		},
	}
	// Select index 1 (idB)
	m.apiKeySelection = 1
	m.apiKeyTargetID = idB
	m.ensureAPIKeySelectionVisible()

	// In wide mode (130 cols): table mode
	pWide := m.contextPresentation()
	if len(pWide.lines) != 7 || pWide.selectedLine == nil || *pWide.selectedLine != 6 {
		t.Fatalf("wide mode presentation invalid: lines=%d selectedLine=%v", len(pWide.lines), pWide.selectedLine)
	}

	// Resize to narrow (54 cols)
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 54, Height: 28})
	mNarrow := updated.(model)

	if mNarrow.apiKeySelection != 1 || mNarrow.apiKeyTargetID != idB {
		t.Fatalf("selection or target ID changed on resize: sel=%d target=%q", mNarrow.apiKeySelection, mNarrow.apiKeyTargetID)
	}

	// In narrow mode (54 cols): wrapped record 1 follows the prefix at line 7.
	pNarrow := mNarrow.contextPresentation()
	if len(pNarrow.lines) != 10 || pNarrow.selectedLine == nil || *pNarrow.selectedLine != 7 {
		t.Fatalf("narrow mode presentation invalid: lines=%d selectedLine=%v", len(pNarrow.lines), pNarrow.selectedLine)
	}

	// Resize back to wide (130 cols)
	updatedBack, _ := mNarrow.Update(tea.WindowSizeMsg{Width: 130, Height: 28})
	mBack := updatedBack.(model)
	if mBack.apiKeySelection != 1 || mBack.apiKeyTargetID != idB {
		t.Fatalf("selection or target ID changed on resize back: sel=%d target=%q", mBack.apiKeySelection, mBack.apiKeyTargetID)
	}
	pBack := mBack.contextPresentation()
	if len(pBack.lines) != 7 || pBack.selectedLine == nil || *pBack.selectedLine != 6 {
		t.Fatalf("wide back presentation invalid: lines=%d selectedLine=%v", len(pBack.lines), pBack.selectedLine)
	}
}

func TestAPIKeysReloadCollisionSetShift(t *testing.T) {
	idA := strings.Repeat("a", 59) + "x" + "abcd"
	idB := strings.Repeat("a", 59) + "y" + "abcd"

	reader := &headerAPIKeysStub{
		rows: []APIKeyRow{
			{KeyID: idA, Name: "Key A", CreatedAt: "2026-10-12T11:35:00Z"},
			{KeyID: idB, Name: "Key B", CreatedAt: "2026-10-12T11:35:00Z"},
		},
	}

	// Start at 54 cols (narrow pane) from the root API Keys entry
	m := modelAtSize(54, 28)
	m.header.APIKeys = reader
	m.selection = 5

	// Open API Keys
	updated, cmd := m.Update(keyCode(tea.KeyEnter))
	m = updated.(model)
	if cmd == nil {
		t.Fatal("expected command from opening API Keys")
	}
	m = updateModel(t, m, cmd())

	if m.apiKeys.state != apiKeysReady || len(m.apiKeys.rows) != 2 {
		t.Fatalf("initial state not ready: %#v", m.apiKeys)
	}
	// Initial selection is 0 (idA)
	if m.apiKeySelection != 0 || m.apiKeyTargetID != idA {
		t.Fatalf("initial selection != 0 or target != idA: sel=%d target=%q", m.apiKeySelection, m.apiKeyTargetID)
	}

	// At 54 columns, the prefix and two wrapped records use ten lines.
	pWrapped := m.contextPresentation()
	if len(pWrapped.lines) != 10 {
		t.Fatalf("expected wrapped mode (10 lines), got %d", len(pWrapped.lines))
	}

	// Reader updates: idB is deleted!
	reader.rows = []APIKeyRow{
		{KeyID: idA, Name: "Key A", CreatedAt: "2026-10-12T11:35:00Z"},
	}

	// Trigger reload with 'r'
	updated, reloadCmd := m.Update(keyText("r"))
	m = updated.(model)
	m = updateModel(t, m, reloadCmd())

	if m.apiKeys.state != apiKeysReady || len(m.apiKeys.rows) != 1 {
		t.Fatalf("after reload state not ready or rows != 1: %#v", m.apiKeys)
	}
	if m.apiKeySelection != 0 || m.apiKeyTargetID != idA {
		t.Fatalf("target ID lost after reload: sel=%d target=%q", m.apiKeySelection, m.apiKeyTargetID)
	}

	// Now that idB is gone, idA has NO collision!
	// Candidate display is 6+4 ("aaaaaa…abcd", 11 cells).
	// minTableWidth is now 38 <= 54, so it shifts to compact single-line table mode!
	pTable := m.contextPresentation()
	if len(pTable.lines) != 6 {
		t.Fatalf("expected single-line table mode with prefix (6 lines), got %d; lines=%#v", len(pTable.lines), pTable.lines)
	}
	if !strings.Contains(pTable.lines[5], "aaaaaa…abcd") {
		t.Fatalf("line 5 missing 6+4 candidate: %q", pTable.lines[5])
	}
}

func TestAPIKeysKeyboardNavigationPreservesTargetID(t *testing.T) {
	rows := []APIKeyRow{
		{KeyID: "key-1", Name: "K1", CreatedAt: "2026-10-12T10:00:00Z"},
		{KeyID: "key-2", Name: "K2", CreatedAt: "2026-10-12T11:00:00Z"},
		{KeyID: "key-3", Name: "K3", CreatedAt: "2026-10-12T12:00:00Z"},
		{KeyID: "key-4", Name: "K4", CreatedAt: "2026-10-12T13:00:00Z"},
		{KeyID: "key-5", Name: "K5", CreatedAt: "2026-10-12T14:00:00Z"},
	}
	sortAPIKeyRows(rows) // newest-first: key-5, key-4, key-3, key-2, key-1

	m := modelAtSize(96, 28)
	m.screen = screenAPIKeys
	m.apiKeys = apiKeysFact{state: apiKeysReady, rows: rows}
	m.apiKeySelection = 0
	m.apiKeyTargetID = rows[0].KeyID

	navKeys := []struct {
		msg     tea.Msg
		wantIdx int
	}{
		{keyText("s"), 1},
		{keyText("s"), 2},
		{keyText("w"), 1},
		{keyCode(tea.KeyEnd), 4},
		{keyCode(tea.KeyHome), 0},
		{keyCode(tea.KeyPgDown), 4},
		{keyCode(tea.KeyPgUp), 0},
	}

	for i, step := range navKeys {
		m = updateModel(t, m, step.msg)
		if m.apiKeySelection != step.wantIdx {
			t.Fatalf("step %d (%v) selection = %d, want %d", i, step.msg, m.apiKeySelection, step.wantIdx)
		}
		wantID := rows[step.wantIdx].KeyID
		if m.apiKeyTargetID != wantID {
			t.Fatalf("step %d (%v) apiKeyTargetID = %q, want %q", i, step.msg, m.apiKeyTargetID, wantID)
		}
	}
}

func TestAPIKeyCreateInputNavigationAndDispatch(t *testing.T) {
	m := modelAtSize(96, 28)
	m.screen = screenAPIKeys
	m.apiKeys = apiKeysFact{state: apiKeysReady, rows: []APIKeyRow{
		{KeyID: "key-1", Name: "Existing Key", CreatedAt: "2026-01-01T10:00:00Z"},
	}}
	m.apiKeyFlow = apiKeyFlowList

	// Press "c" to start creation flow
	m = updateModel(t, m, keyText("c"))
	if m.apiKeyFlow != apiKeyFlowCreateInput {
		t.Fatalf("expected apiKeyFlowCreateInput, got: %v", m.apiKeyFlow)
	}

	// Type text containing "q", "r", "c", "d", "?"
	// These characters must be treated as input text, NOT global navigation!
	for _, char := range []string{"m", "y", "-", "k", "e", "y", "q", "r", "c", "d", "?"} {
		m = updateModel(t, m, keyText(char))
	}
	expectedName := "my-keyqrcd?"
	if m.apiKeyInputName != expectedName {
		t.Fatalf("apiKeyInputName = %q, want %q", m.apiKeyInputName, expectedName)
	}

	// Press Backspace
	m = updateModel(t, m, keyCode(tea.KeyBackspace))
	expectedAfterBackspace := "my-keyqrcd"
	if m.apiKeyInputName != expectedAfterBackspace {
		t.Fatalf("after backspace apiKeyInputName = %q, want %q", m.apiKeyInputName, expectedAfterBackspace)
	}

	// Press Esc to cancel before mutation
	m = updateModel(t, m, keyCode(tea.KeyEsc))
	if m.apiKeyFlow != apiKeyFlowList {
		t.Fatalf("expected apiKeyFlowList after cancel, got: %v", m.apiKeyFlow)
	}
	if m.apiKeyNotice != "API key creation cancelled." {
		t.Fatalf("notice = %q, want %q", m.apiKeyNotice, "API key creation cancelled.")
	}
	if m.apiKeyInputName != "" {
		t.Fatalf("apiKeyInputName was not cleared on cancel: %q", m.apiKeyInputName)
	}
}

func TestAPIKeyCreateValidationRejectionBeforeMutation(t *testing.T) {
	for _, name := range []string{"invalid name!", "-prod"} {
		t.Run(name, func(t *testing.T) {
			m := modelAtSize(96, 28)
			actions := &stubAPIKeyActions{validationErr: errors.New("invalid_api_key_name")}
			m.header.APIKeyActions = actions
			m.screen = screenAPIKeys
			m.apiKeyFlow = apiKeyFlowCreateInput
			m.apiKeyInputName = name

			next, cmd := m.Update(keyCode(tea.KeyEnter))
			m = next.(model)
			if m.apiKeyFlow != apiKeyFlowCreateInput || m.apiKeyInputName != name || m.apiKeyInputNotice != "Name is invalid." {
				t.Fatalf("invalid name left input flow: flow=%v name=%q notice=%q", m.apiKeyFlow, m.apiKeyInputName, m.apiKeyInputNotice)
			}
			if cmd != nil || actions.creates.Load() != 0 || m.apiKeysMutationRuntime.isBusy() {
				t.Fatal("invalid name scheduled or started a create")
			}
		})
	}
}

func TestAPIKeyCreateDoubleEnterPrevention(t *testing.T) {
	createdResult := &fakeCreatedKey{
		keyID: "created-key-1234",
		name:  "New Test Key",
	}
	actionStub := &headerAPIKeyActionsStub{
		createResult: createdResult,
	}
	m := modelAtSize(96, 28)
	m.header.APIKeyActions = actionStub
	m.screen = screenAPIKeys
	m.apiKeyFlow = apiKeyFlowCreateInput
	m.apiKeyInputName = "New Test Key"

	// First Enter triggers creation
	var cmd tea.Cmd
	modelRes, cmd := m.Update(keyCode(tea.KeyEnter))
	m = modelRes.(model)
	if m.apiKeyFlow != apiKeyFlowCreating {
		t.Fatalf("expected apiKeyFlowCreating, got: %v", m.apiKeyFlow)
	}
	if cmd == nil {
		t.Fatal("expected non-nil tea.Cmd from first Enter")
	}

	// Second Enter while busy does not trigger new mutation
	modelRes2, cmd2 := m.Update(keyCode(tea.KeyEnter))
	m2 := modelRes2.(model)
	if m2.apiKeyFlow != apiKeyFlowCreating {
		t.Fatalf("expected to stay in apiKeyFlowCreating, got: %v", m2.apiKeyFlow)
	}
	if cmd2 != nil {
		t.Fatal("expected nil tea.Cmd from double Enter while busy")
	}
}

func TestAPIKeyCreatingEscCancellation(t *testing.T) {
	m := modelAtSize(96, 28)
	m.screen = screenAPIKeys
	m.apiKeyFlow = apiKeyFlowCreating

	m = updateModel(t, m, keyCode(tea.KeyEsc))
	if m.apiKeyFlow != apiKeyFlowList {
		t.Fatalf("expected apiKeyFlowList, got: %v", m.apiKeyFlow)
	}
	if m.apiKeyNotice != "Cancellation requested. Check key list to verify status." {
		t.Fatalf("notice = %q, want 'Cancellation requested. Check key list to verify status.'", m.apiKeyNotice)
	}
}

func TestAPIKeyCreatedPresentationAndResize(t *testing.T) {
	fakeKey := &fakeCreatedKey{
		keyID: "created-canonical-key-id-12345678",
		name:  "My Production Key",
	}
	m := modelAtSize(96, 28)
	m.screen = screenAPIKeys
	m.apiKeyFlow = apiKeyFlowCreated
	m.apiKeyCreatedResult = fakeKey

	// 1. Wide presentation (width 80): exact warning and full raw key present without truncation
	presWide := m.contextPresentation()
	joinedWide := strings.Join(presWide.lines, "\n")
	const wantWarning = "Save this key now. It will not be shown again."
	if !strings.Contains(joinedWide, wantWarning) {
		t.Fatalf("wide view missing exact warning: %q", joinedWide)
	}
	const rawKeySentinel = "abcdefghijklmnopqrstuvwxyz0123456789ABCDEFQ"
	if !strings.Contains(joinedWide, rawKeySentinel) {
		t.Fatalf("wide view missing full raw key: %q", joinedWide)
	}
	if strings.Contains(joinedWide, "…") {
		t.Fatalf("raw key or text was ellipsized in created view: %q", joinedWide)
	}

	// 2. Narrow presentation (width 10, narrower than key length):
	// Must display resize guidance and must NOT display a truncated key!
	presNarrow := apiKeyCreatedPresentation(fakeKey, 10)
	joinedNarrow := strings.Join(presNarrow.lines, "\n")
	if !strings.Contains(joinedNarrow, wantWarning) {
		t.Fatalf("narrow view missing exact warning: %q", joinedNarrow)
	}
	if strings.Contains(joinedNarrow, rawKeySentinel) {
		t.Fatalf("narrow view displayed raw key when too narrow: %q", joinedNarrow)
	}
	if !strings.Contains(joinedNarrow, "Terminal too narrow to display full key without truncation.") {
		t.Fatalf("narrow view missing resize guidance: %q", joinedNarrow)
	}

	// 3. Terminal resize preserves the created key result
	mResized := updateModel(t, m, tea.WindowSizeMsg{Width: 90, Height: 30})
	if mResized.apiKeyCreatedResult != fakeKey {
		t.Fatal("resize did not preserve apiKeyCreatedResult")
	}
	if mResized.apiKeyFlow != apiKeyFlowCreated {
		t.Fatalf("resize altered apiKeyFlow: %v", mResized.apiKeyFlow)
	}

	// 4. Dismissal via Enter disposes the created key
	mDismissed := updateModel(t, mResized, keyCode(tea.KeyEnter))
	if mDismissed.apiKeyFlow != apiKeyFlowList {
		t.Fatalf("expected apiKeyFlowList after dismissal, got: %v", mDismissed.apiKeyFlow)
	}
	if mDismissed.apiKeyCreatedResult != nil {
		t.Fatal("expected apiKeyCreatedResult to be cleared after dismissal")
	}
	if !fakeKey.isDisposed() {
		t.Fatal("expected fakeKey to be disposed after dismissal")
	}
}

func TestAPIKeyMutationRuntimeClaimedAndUnclaimedDisposalOnShutdown(t *testing.T) {
	runtime := newAPIKeyMutationRuntime()

	claimedKey := &fakeCreatedKey{keyID: "k1", name: "Claimed"}
	unclaimedKey := &fakeCreatedKey{keyID: "k2", name: "Unclaimed"}

	d1 := make(chan struct{})
	id1, ok1 := runtime.startMutation(func() {}, d1)
	if !ok1 {
		t.Fatal("startMutation 1 failed")
	}
	runtime.publishResult(id1, claimedKey)
	close(d1)
	runtime.finishMutation(id1)

	d2 := make(chan struct{})
	id2, ok2 := runtime.startMutation(func() {}, d2)
	if !ok2 {
		t.Fatal("startMutation 2 failed")
	}
	runtime.publishResult(id2, unclaimedKey)
	close(d2)
	runtime.finishMutation(id2)

	claimed := runtime.claimResult(id1)
	if claimed != claimedKey {
		t.Fatalf("claimed result mismatch: %v", claimed)
	}

	// Shutdown cleanup
	runtime.cancelAndJoin(500 * time.Millisecond)

	if !claimedKey.isDisposed() {
		t.Fatal("claimed key was not disposed on cancelAndJoin")
	}
	if !unclaimedKey.isDisposed() {
		t.Fatal("unclaimed key was not disposed on cancelAndJoin")
	}

	// Late publication after shutdown
	lateKey := &fakeCreatedKey{keyID: "k3", name: "Late"}
	published := runtime.publishResult(3, lateKey)
	if published {
		t.Fatal("late publication after closed runtime should return false")
	}
	if !lateKey.isDisposed() {
		t.Fatal("late key published after shutdown was not disposed immediately")
	}
}

func TestAPIKeyDeleteConfirmFlowAndNarrowWrapping(t *testing.T) {
	target := apiKeyDeleteTarget{
		keyID: "0123456789abcdef0123456789abcdef",
		name:  "Production Key",
	}

	// 1. Wide presentation (width 80): Key ID on single line
	presWide := apiKeyDeleteConfirmPresentation(target, 0, 80)
	joinedWide := strings.Join(presWide.lines, "\n")
	if !strings.Contains(joinedWide, "Name: Production Key") {
		t.Fatalf("wide view missing name: %q", joinedWide)
	}
	if !strings.Contains(joinedWide, "Key ID: 0123456789abcdef0123456789abcdef") {
		t.Fatalf("wide view missing full single-line ID: %q", joinedWide)
	}
	// Verify default choice is Cancel (index 0)
	if presWide.selectedLine == nil {
		t.Fatal("selectedLine is nil")
	}
	cancelLineIdx := len(presWide.lines) - 2
	if *presWide.selectedLine != cancelLineIdx {
		t.Fatalf("selected line = %d, want Cancel line = %d", *presWide.selectedLine, cancelLineIdx)
	}

	// 2. Narrow presentation (width 20): wraps ID losslessly in chunks
	presNarrow := apiKeyDeleteConfirmPresentation(target, 0, 20)
	var idChunks []string
	recordingChunks := false
	for _, line := range presNarrow.lines {
		if strings.HasPrefix(line, "Key ID:") {
			recordingChunks = true
			continue
		}
		if recordingChunks {
			if strings.HasPrefix(line, "  ") {
				idChunks = append(idChunks, strings.TrimPrefix(line, "  "))
			} else {
				break
			}
		}
	}
	reconstructedID := strings.Join(idChunks, "")
	if reconstructedID != target.keyID {
		t.Fatalf("narrow wrapping corrupted key ID: reconstructed=%q, original=%q", reconstructedID, target.keyID)
	}

	// 3. Selection flow in model
	m := modelAtSize(96, 28)
	m.screen = screenAPIKeys
	m.apiKeys = apiKeysFact{state: apiKeysReady, rows: []APIKeyRow{
		{KeyID: target.keyID, Name: target.name, CreatedAt: "2026-01-01T10:00:00Z"},
	}}
	m.apiKeySelection = 0

	// Press "d" to open confirmation
	m = updateModel(t, m, keyText("d"))
	if m.apiKeyFlow != apiKeyFlowDeleteConfirm {
		t.Fatalf("expected apiKeyFlowDeleteConfirm, got: %v", m.apiKeyFlow)
	}
	if m.apiKeyDeleteConfirmationSelection != 0 {
		t.Fatalf("expected default Cancel (0), got: %d", m.apiKeyDeleteConfirmationSelection)
	}

	// Pressing Enter on default Cancel cancels deletion
	mCancelled := updateModel(t, m, keyCode(tea.KeyEnter))
	if mCancelled.apiKeyFlow != apiKeyFlowList {
		t.Fatalf("expected return to apiKeyFlowList on cancel, got: %v", mCancelled.apiKeyFlow)
	}

	// Re-open confirmation
	mReopen := updateModel(t, mCancelled, keyText("d"))
	if mReopen.apiKeyFlow != apiKeyFlowDeleteConfirm {
		t.Fatalf("expected apiKeyFlowDeleteConfirm on reopen, got: %v", mReopen.apiKeyFlow)
	}

	// Toggle to Confirm (selection 1)
	mToggle := updateModel(t, mReopen, keyText("s"))
	if mToggle.apiKeyDeleteConfirmationSelection != 1 {
		t.Fatalf("expected selection 1 (Confirm), got: %d", mToggle.apiKeyDeleteConfirmationSelection)
	}
	// Press Enter to confirm deletion
	mDeleting := updateModel(t, mToggle, keyCode(tea.KeyEnter))
	if mDeleting.apiKeyFlow != apiKeyFlowDeleting {
		t.Fatalf("expected apiKeyFlowDeleting, got: %v", mDeleting.apiKeyFlow)
	}
}

func TestAPIKeyDeleteErrorPresentation(t *testing.T) {
	pres := apiKeyDeleteErrorPresentation()
	joined := strings.Join(pres.lines, "\n")
	const want = "API key could not be deleted. Press r to reload and verify status."
	if !strings.Contains(joined, want) {
		t.Fatalf("delete error presentation = %q, want %q", joined, want)
	}
	if strings.Contains(joined, "retry") {
		t.Fatalf("delete error must not say retry: %q", joined)
	}
}

type stubAPIKeyResult struct {
	disposed    atomic.Bool
	borrowErr   error
	borrowPanic bool
}

func (*stubAPIKeyResult) KeyID() string     { return "0123456789abcdef0123456789abcdef" }
func (*stubAPIKeyResult) Name() string      { return "Sentinel" }
func (*stubAPIKeyResult) CreatedAt() string { return "2026-10-12T12:00:00Z" }
func (k *stubAPIKeyResult) UseRawKey(fn func([]byte) error) error {
	if k.borrowPanic {
		panic("SENTINEL_BORROW_PANIC")
	}
	if k.borrowErr != nil {
		return k.borrowErr
	}
	if k.disposed.Load() {
		return errors.New("disposed")
	}
	b := []byte("abcdefghijklmnopqrstuvwxyz0123456789ABCDEFQ")
	defer func() {
		for i := range b {
			b[i] = 0
		}
	}()
	return fn(b)
}
func (k *stubAPIKeyResult) Dispose() { k.disposed.Store(true) }

type stubAPIKeyActions struct {
	key                        APIKeyCreationResult
	validationErr, errorCreate error
	creates                    atomic.Int64
}

func (a *stubAPIKeyActions) ValidateKeyName(n string) error {
	if a.validationErr != nil {
		return a.validationErr
	}
	_, e := coreaccounts.ParseDisplayLabel(n)
	return e
}
func (a *stubAPIKeyActions) CreateAPIKey(context.Context, string) (APIKeyCreationResult, error) {
	a.creates.Add(1)
	return a.key, a.errorCreate
}
func (*stubAPIKeyActions) DeleteAPIKey(context.Context, string) error { return nil }

func TestCancelRejectsLaterCommittedResult(t *testing.T) {
	r := newAPIKeyMutationRuntime()
	defer r.cancelAndJoin(0)
	k := &stubAPIKeyResult{}
	cmd, ok := startAPIKeyCreate(&stubAPIKeyActions{key: k}, r, "Sentinel", time.Second)
	if !ok {
		t.Fatal("setup")
	}
	r.cancelActive()
	cmd()
	if !k.disposed.Load() {
		t.Fatal("cancelled request later committed result remains live instead of being disposed")
	}
}

func TestCompletionIsOwnedUntilDoneCloses(t *testing.T) {
	r := newAPIKeyMutationRuntime()
	done := make(chan struct{})
	defer close(done)
	id, ok := r.startMutation(func() {}, done)
	if !ok {
		t.Fatal("setup")
	}
	r.finishMutation(id)
	if !r.isBusy() {
		t.Error("mutation slot becomes reusable before done closes")
	}
	r.cancelAndJoin(0)
	if !r.isJoinUnverified() {
		t.Error("open completion channel was dropped and cleanup claimed success")
	}
}

func TestConcurrentCleanupDoesNotLoseJoin(t *testing.T) {
	waitBounded := func(ch <-chan struct{}, limit time.Duration) {
		select {
		case <-ch:
		case <-time.After(limit):
		}
	}

	r := newAPIKeyMutationRuntime()
	done := make(chan struct{})
	cancelled := make(chan struct{})
	var once sync.Once
	r.startMutation(func() { once.Do(func() { close(cancelled) }) }, done)
	first := make(chan struct{})
	firstJoined := make(chan bool, 1)
	go func() {
		defer close(first)
		firstJoined <- r.cancelAndJoin(time.Second)
	}()
	select {
	case <-cancelled:
	case <-time.After(5 * time.Second):
		close(done)
		waitBounded(first, time.Second)
		t.Fatal("first cleanup did not cancel active mutation")
	}
	second := make(chan struct{})
	secondJoined := make(chan bool, 1)
	go func() {
		defer close(second)
		secondJoined <- r.cancelAndJoin(0)
	}()
	var verified bool
	select {
	case verified = <-secondJoined:
		waitBounded(second, time.Second)
	case <-time.After(5 * time.Second):
		close(done)
		waitBounded(first, time.Second)
		waitBounded(second, time.Second)
		t.Fatal("second cleanup did not complete promptly while first cleanup held an unfinished mutation")
	}
	if verified {
		t.Error("second cancelAndJoin(0) returned verified=true while first cleanup still owns an unfinished mutation")
	}
	if !r.isJoinUnverified() {
		t.Error("second cleanup returned success while first cleanup still owns an unfinished mutation")
	}
	select {
	case firstVerified := <-firstJoined:
		t.Fatalf("first cleanup exited before done closed with verified=%t", firstVerified)
	default:
	}
	close(done)
	select {
	case firstVerified := <-firstJoined:
		if firstVerified {
			t.Error("first cancelAndJoin returned verified=true after concurrent unverified cleanup")
		}
		waitBounded(first, time.Second)
	case <-time.After(5 * time.Second):
		t.Fatal("first cleanup did not exit after completion channel closed")
	}
}

func TestStaleCompletionDoesNotReplaceCurrentFlow(t *testing.T) {
	m := modelAtSize(96, 28)
	m.screen = screenAPIKeys
	m.apiKeyFlow = apiKeyFlowCreating
	r := m.apiKeysMutationRuntime
	d1 := make(chan struct{})
	id1, _ := r.startMutation(func() {}, d1)
	close(d1)
	r.finishMutation(id1)
	d2 := make(chan struct{})
	r.startMutation(func() {}, d2)
	defer func() { close(d2); r.cancelAndJoin(0) }()
	m = updateModel(t, m, apiKeyCreateFinishedMessage{requestID: id1, success: false, errText: "old cancellation"})
	if m.apiKeyFlow != apiKeyFlowCreating {
		t.Fatal("late previous-request message replaced the new pending Create flow")
	}
}

func TestCreateErrorCauseIsNotPresented(t *testing.T) {
	r := newAPIKeyMutationRuntime()
	defer r.cancelAndJoin(0)
	marker := "SENTINEL_RAW_ERROR_CREDENTIAL"
	cmd, ok := startAPIKeyCreate(&stubAPIKeyActions{errorCreate: errors.New(marker)}, r, "Sentinel", time.Second)
	if !ok {
		t.Fatal("setup")
	}
	msg := cmd().(apiKeyCreateFinishedMessage)
	p := apiKeyCreateErrorPresentation(msg.attemptID)
	if strings.Contains(strings.Join(p.lines, "\n"), marker) {
		t.Fatal("raw error cause is copied into user presentation")
	}
}

func TestValidationCauseIsNotPresented(t *testing.T) {
	m := modelAtSize(96, 28)
	m.screen = screenAPIKeys
	m.apiKeyFlow = apiKeyFlowCreateInput
	m.apiKeyInputName = "Sentinel"
	marker := "SENTINEL_VALIDATION_CREDENTIAL"
	m.header.APIKeyActions = &stubAPIKeyActions{validationErr: errors.New(marker)}
	m = updateModel(t, m, keyCode(tea.KeyEnter))
	if strings.Contains(m.apiKeyInputNotice, marker) {
		t.Fatal("validation cause is copied into user presentation")
	}
}

func TestCanonicalNameIsNotTrimmed(t *testing.T) {
	for _, name := range []string{" leading", "trailing ", "\tleading"} {
		t.Run(name, func(t *testing.T) {
			m := modelAtSize(96, 28)
			m.screen = screenAPIKeys
			m.apiKeyFlow = apiKeyFlowCreateInput
			m.apiKeyInputName = name
			a := &stubAPIKeyActions{key: &stubAPIKeyResult{}}
			m.header.APIKeyActions = a
			updated, cmd := m.Update(keyCode(tea.KeyEnter))
			m = updated.(model)
			if cmd != nil {
				cmd()
			}
			defer m.apiKeysMutationRuntime.cancelAndJoin(0)
			if a.creates.Load() != 0 || m.apiKeyFlow != apiKeyFlowCreateInput {
				t.Fatal("canonical invalid leading/trailing whitespace was silently normalized and a mutation started")
			}
		})
	}
}

func TestCtrlCWorksInAllKeyFlows(t *testing.T) {
	for _, flow := range []apiKeyFlowState{apiKeyFlowCreateInput, apiKeyFlowCreating, apiKeyFlowCreated, apiKeyFlowCreateError, apiKeyFlowDeleteConfirm, apiKeyFlowDeleting, apiKeyFlowDeleteError} {
		m := modelAtSize(96, 28)
		m.screen = screenAPIKeys
		m.apiKeyFlow = flow
		_, cmd := m.Update(tea.KeyPressMsg(tea.Key{Code: 'c', Mod: tea.ModCtrl}))
		if cmd == nil {
			t.Errorf("flow %d swallows Ctrl+C", flow)
		}
	}
}

func TestBorrowFailureDoesNotShowSuccess(t *testing.T) {
	k := &stubAPIKeyResult{borrowErr: errors.New("SENTINEL_BORROW_FAILURE")}
	p := apiKeyCreatedPresentation(k, 80)
	if p.title == "API Key Created" {
		t.Error("borrow failure still renders a successful creation screen with an empty key")
	}
	if !k.disposed.Load() {
		t.Error("failed presentation result was not disposed")
	}
}

func TestBorrowPanicIsContained(t *testing.T) {
	k := &stubAPIKeyResult{borrowPanic: true}
	escaped := false
	var p contextPresentation
	func() {
		defer func() {
			if recover() != nil {
				escaped = true
			}
		}()
		p = apiKeyCreatedPresentation(k, 80)
	}()
	if escaped {
		t.Error("borrow panic escapes the render boundary into Bubble Tea panic logging")
	}
	if !k.disposed.Load() {
		t.Error("panicking presentation result was not disposed")
	}
	rendered := p.title + "\n" + strings.Join(p.lines, "\n")
	if strings.Contains(rendered, "SENTINEL") {
		t.Fatalf("borrow panic value leaked into presentation: %q", rendered)
	}
}

func TestDeleteConfirmChoiceIsVisibleAtSupportedSize(t *testing.T) {
	m := modelAtSize(48, 14)
	m.screen = screenAPIKeys
	m.apiKeys = apiKeysFact{state: apiKeysReady, rows: []APIKeyRow{{KeyID: strings.Repeat("a", 64), Name: "Sentinel", CreatedAt: "2026-10-12T12:00:00Z"}}}
	m = updateModel(t, m, keyText("d"))
	m = updateModel(t, m, keyCode(tea.KeyDown))
	p := m.contextPresentation()
	v := m.contextViewport()
	if p.selectedLine == nil {
		t.Fatal("setup")
	}
	if *p.selectedLine < v.Offset || *p.selectedLine >= v.Offset+len(v.Lines) {
		t.Fatalf("selected Confirm is offscreen at supported 48x14: selected=%d viewport=%d+%d", *p.selectedLine, v.Offset, len(v.Lines))
	}
}

func TestCreationWarningVisibleAfterLastRowSelected(t *testing.T) {
	m := modelAtSize(48, 14)
	m.screen = screenAPIKeys
	rows := make([]APIKeyRow, 40)
	for i := range rows {
		rows[i] = APIKeyRow{KeyID: "row" + strings.Repeat("a", i+1), Name: "Sentinel", CreatedAt: "2026-10-12T12:00:00Z"}
	}
	m.apiKeys = apiKeysFact{state: apiKeysReady, rows: rows}
	m.apiKeySelection = 39
	m.apiKeyFlow = apiKeyFlowCreated
	m.apiKeyCreatedResult = &stubAPIKeyResult{}
	m = m.normalized()
	if !strings.Contains(strings.Join(m.contextViewport().Lines, "\n"), "Save this key now. It will not be shown again.") {
		t.Fatal("metadata-list viewport normalization hides the mandatory creation warning")
	}
}

func TestDeleteErrorAdvertisedReloadExecutes(t *testing.T) {
	m := modelAtSize(96, 28)
	m.screen = screenAPIKeys
	m.apiKeyFlow = apiKeyFlowDeleteError
	_, cmd := m.Update(keyText("r"))
	if cmd == nil {
		t.Fatal("Delete error screen advertises r reload but ignores the key")
	}
}

func TestPublishedResultCancelledBeforeClaimIsDisposed(t *testing.T) {
	m := modelAtSize(96, 28)
	m.screen = screenAPIKeys
	m.apiKeyFlow = apiKeyFlowCreating
	k := &stubAPIKeyResult{}
	done := make(chan struct{})
	id, ok := m.apiKeysMutationRuntime.startMutation(func() {}, done)
	if !ok || !m.apiKeysMutationRuntime.publishResult(id, k) {
		t.Fatal("setup did not publish a live result")
	}
	close(done)
	defer m.apiKeysMutationRuntime.cancelAndJoin(0)
	m = updateModel(t, m, keyCode(tea.KeyEsc))
	if !k.disposed.Load() {
		t.Error("Esc after publication but before message delivery retains the live secret")
	}
	if m.apiKeysMutationRuntime.claimResult(id) != nil {
		t.Error("cancelled result remains claimable")
	}
	m = updateModel(t, m, apiKeyCreateFinishedMessage{requestID: id, success: true})
	if m.apiKeyFlow != apiKeyFlowList {
		t.Error("late message changed the cancelled flow")
	}
}

func TestBorrowFailurePreservesCommittedMetadata(t *testing.T) {
	for _, panics := range []bool{false, true} {
		k := &stubAPIKeyResult{borrowPanic: panics}
		if !panics {
			k.borrowErr = errors.New("SENTINEL_BORROW_CAUSE")
		}
		p := apiKeyCreatedPresentation(k, 80)
		joined := strings.Join(p.lines, "\n")
		if !strings.Contains(joined, k.KeyID()) {
			t.Errorf("post-commit borrow failure (panic=%v) loses safe key ID needed to verify/delete the committed record", panics)
		}
		if strings.Contains(joined, "SENTINEL") {
			t.Errorf("post-commit borrow failure (panic=%v) leaked sentinel into lines: %q", panics, joined)
		}
		if !k.disposed.Load() {
			t.Errorf("post-commit borrow failure (panic=%v) did not dispose result", panics)
		}
	}
}

func TestValidationNoticeMatchesCanonicalPolicy(t *testing.T) {
	if _, err := coreaccounts.ParseDisplayLabel(strings.Repeat("a", 100)); err != nil {
		t.Fatal("canonical setup")
	}
	m := modelAtSize(96, 28)
	m.screen = screenAPIKeys
	m.apiKeyFlow = apiKeyFlowCreateInput
	m.apiKeyInputName = ""
	a := &stubAPIKeyActions{}
	m.header.APIKeyActions = a
	m = updateModel(t, m, keyCode(tea.KeyEnter))
	if strings.Contains(m.apiKeyInputNotice, "1-64") {
		t.Fatal("UI invents a 64-character limit although canonical DisplayLabel permits 256 UTF-8 bytes")
	}
	if a.creates.Load() != 0 {
		t.Fatal("invalid input mutated")
	}
}

func TestDeleteConfirmationIncludesIrreversibilityWarning(t *testing.T) {
	p := apiKeyDeleteConfirmPresentation(apiKeyDeleteTarget{keyID: "sentinel-id", name: "Sentinel"}, 0, 80)
	if !strings.Contains(strings.Join(p.lines, "\n"), "This action cannot be undone.") {
		t.Error("delete confirmation omits the accepted irreversible-delete warning")
	}
}

type countingDisposeAPIKeyResult struct {
	stubAPIKeyResult
	disposeCalls atomic.Int64
}

func (k *countingDisposeAPIKeyResult) Dispose() {
	k.disposeCalls.Add(1)
	k.stubAPIKeyResult.Dispose()
}

type countingDeleteAPIKeyActions struct {
	stubAPIKeyActions
	deletes atomic.Int64
}

func (a *countingDeleteAPIKeyActions) DeleteAPIKey(context.Context, string) error {
	a.deletes.Add(1)
	return nil
}

func TestAPIKeyFlowKeyEightStatesAndInvariants(t *testing.T) {
	t.Run("list flow falls through in direct flow handler", func(t *testing.T) {
		m := modelAtSize(96, 28)
		m.screen = screenAPIKeys
		m.apiKeyFlow = apiKeyFlowList
		next, cmd := m.updateAPIKeyFlowKey(keyCode(tea.KeyEsc))
		if cmd != nil || next.(model).apiKeyFlow != apiKeyFlowList {
			t.Fatalf("list flow direct call changed state: flow=%v cmd=%v", next.(model).apiKeyFlow, cmd)
		}
	})

	t.Run("create input editing validation and busy guards", func(t *testing.T) {
		m := modelAtSize(96, 28)
		m.screen = screenAPIKeys
		m.apiKeyFlow = apiKeyFlowCreateInput
		m.apiKeyInputName = "k\u00e7"
		m.apiKeyInputNotice = "Name is invalid."

		// Multi-byte rune backspace removes full UTF-8 rune and clears notice.
		m = updateModel(t, m, keyCode(tea.KeyBackspace))
		if m.apiKeyInputName != "k" || m.apiKeyInputNotice != "" {
			t.Fatalf("multibyte backspace = %q notice=%q, want %q / empty", m.apiKeyInputName, m.apiKeyInputNotice, "k")
		}
		m.apiKeyInputName = "k\U0001f680"
		m = updateModel(t, m, keyCode(tea.KeyBackspace))
		if m.apiKeyInputName != "k" {
			t.Fatalf("4-byte rune backspace = %q, want %q", m.apiKeyInputName, "k")
		}
		m.apiKeyInputName = ""
		m = updateModel(t, m, keyCode(tea.KeyBackspace))
		if m.apiKeyInputName != "" {
			t.Fatalf("empty backspace = %q, want empty", m.apiKeyInputName)
		}

		// Control characters and empty key text are rejected without clearing notice.
		m.apiKeyInputNotice = "keep-notice"
		for _, msg := range []tea.KeyPressMsg{
			{Text: "\x00"},
			{Text: "\x07"},
			{Text: "\t"},
			{Text: "\n"},
			{},
		} {
			next, cmd := m.Update(msg)
			got := next.(model)
			if cmd != nil || got.apiKeyInputName != "" || got.apiKeyInputNotice != "keep-notice" {
				t.Fatalf("control/empty input %q mutated state: name=%q notice=%q", msg.Text, got.apiKeyInputName, got.apiKeyInputNotice)
			}
		}

		// Printable UTF-8 character appends and clears notice.
		m = updateModel(t, m, keyText("\u00f6"))
		if m.apiKeyInputName != "\u00f6" || m.apiKeyInputNotice != "" {
			t.Fatalf("printable utf8 input = %q notice=%q", m.apiKeyInputName, m.apiKeyInputNotice)
		}

		// Nil APIKeyActions sets unavailable notice.
		mNilActions := modelAtSize(96, 28)
		mNilActions.screen = screenAPIKeys
		mNilActions.apiKeyFlow = apiKeyFlowCreateInput
		mNilActions.header.APIKeyActions = nil
		mNilActions.apiKeyInputName = "valid-key"
		next, cmd := mNilActions.Update(keyCode(tea.KeyEnter))
		if cmd != nil || next.(model).apiKeyFlow != apiKeyFlowCreateInput || next.(model).apiKeyInputNotice != "API key creation is unavailable." {
			t.Fatalf("nil actions enter: flow=%v notice=%q", next.(model).apiKeyFlow, next.(model).apiKeyInputNotice)
		}

		// Busy runtime prevents starting another create.
		mBusy := modelAtSize(96, 28)
		mBusy.screen = screenAPIKeys
		mBusy.apiKeyFlow = apiKeyFlowCreateInput
		mBusy.apiKeyInputName = "valid-key"
		actionsBusy := &stubAPIKeyActions{key: &stubAPIKeyResult{}}
		mBusy.header.APIKeyActions = actionsBusy
		busyDone := make(chan struct{})
		defer close(busyDone)
		mBusy.apiKeysMutationRuntime.startMutation(func() {}, busyDone)
		next, cmd = mBusy.Update(keyCode(tea.KeyEnter))
		if cmd != nil || next.(model).apiKeyFlow != apiKeyFlowCreateInput || actionsBusy.creates.Load() != 0 {
			t.Fatalf("busy runtime enter: flow=%v creates=%d", next.(model).apiKeyFlow, actionsBusy.creates.Load())
		}

		// Nil mutation runtime makes startAPIKeyCreate fail -> create error.
		mNilRuntime := modelAtSize(96, 28)
		mNilRuntime.screen = screenAPIKeys
		mNilRuntime.apiKeyFlow = apiKeyFlowCreateInput
		mNilRuntime.apiKeyInputName = "valid-key"
		mNilRuntime.apiKeysMutationRuntime = nil
		next, cmd = mNilRuntime.Update(keyCode(tea.KeyEnter))
		if cmd != nil || next.(model).apiKeyFlow != apiKeyFlowCreateError || next.(model).apiKeyCreateError != "API key mutation is busy." {
			t.Fatalf("nil runtime enter: flow=%v err=%q", next.(model).apiKeyFlow, next.(model).apiKeyCreateError)
		}
	})

	t.Run("creating esc cancels active once and ignores other keys", func(t *testing.T) {
		m := modelAtSize(96, 28)
		m.screen = screenAPIKeys
		m.apiKeyFlow = apiKeyFlowCreating
		m.apiKeyInputName = "sentinel"
		var cancelCalls atomic.Int64
		done := make(chan struct{})
		defer close(done)
		m.apiKeysMutationRuntime.startMutation(func() { cancelCalls.Add(1) }, done)

		for _, ignored := range []tea.KeyPressMsg{keyCode(tea.KeyEnter), keyText("q"), keyText("?"), keyText("r"), keyText("x")} {
			next, cmd := m.Update(ignored)
			got := next.(model)
			if cmd != nil || got.apiKeyFlow != apiKeyFlowCreating || cancelCalls.Load() != 0 {
				t.Fatalf("creating did not ignore %q: flow=%v cancels=%d", ignored.String(), got.apiKeyFlow, cancelCalls.Load())
			}
		}

		next, cmd := m.Update(keyCode(tea.KeyEsc))
		got := next.(model)
		if cmd != nil || cancelCalls.Load() != 1 || got.apiKeyFlow != apiKeyFlowList ||
			got.apiKeyNotice != "Cancellation requested. Check key list to verify status." || got.apiKeyInputName != "" {
			t.Fatalf("creating Esc: flow=%v notice=%q name=%q cancels=%d", got.apiKeyFlow, got.apiKeyNotice, got.apiKeyInputName, cancelCalls.Load())
		}

		// Nil runtime Esc still returns cleanly.
		mNil := modelAtSize(96, 28)
		mNil.screen = screenAPIKeys
		mNil.apiKeyFlow = apiKeyFlowCreating
		mNil.apiKeysMutationRuntime = nil
		next, cmd = mNil.Update(keyCode(tea.KeyEsc))
		if cmd != nil || next.(model).apiKeyFlow != apiKeyFlowList || next.(model).apiKeyNotice != "Cancellation requested. Check key list to verify status." {
			t.Fatalf("creating nil runtime Esc: flow=%v notice=%q", next.(model).apiKeyFlow, next.(model).apiKeyNotice)
		}
	})

	t.Run("created disposal and clipboard invariants", func(t *testing.T) {
		// Copy key must not dispose; modified c and unrelated keys are ignored.
		mCopy := modelAtSize(96, 28)
		mCopy.screen = screenAPIKeys
		mCopy.apiKeyFlow = apiKeyFlowCreated
		resCopy := &countingDisposeAPIKeyResult{}
		mCopy.apiKeyCreatedResult = resCopy
		for _, ignored := range []tea.KeyPressMsg{
			keyText("C"),
			tea.KeyPressMsg(tea.Key{Code: 'c', Text: "c", Mod: tea.ModAlt}),
			tea.KeyPressMsg(tea.Key{Code: 'c', Text: "c", Mod: tea.ModShift}),
			keyText("r"),
			keyText("?"),
			keyText("x"),
		} {
			next, cmd := mCopy.Update(ignored)
			if cmd != nil || next.(model).apiKeyFlow != apiKeyFlowCreated || resCopy.disposeCalls.Load() != 0 {
				t.Fatalf("created ignored key %q side-effect: flow=%v disposes=%d", ignored.String(), next.(model).apiKeyFlow, resCopy.disposeCalls.Load())
			}
		}
		next, cmd := mCopy.Update(keyText("c"))
		if cmd == nil || next.(model).apiKeyFlow != apiKeyFlowCreated || resCopy.disposeCalls.Load() != 0 {
			t.Fatalf("copy key disposed result or exited: flow=%v disposes=%d cmd=%v", next.(model).apiKeyFlow, resCopy.disposeCalls.Load(), cmd)
		}

		// Esc, Enter, q each dispose exactly once with runtime or nil runtime.
		for _, exitKey := range []tea.KeyPressMsg{keyCode(tea.KeyEsc), keyCode(tea.KeyEnter), keyText("q")} {
			for _, withRuntime := range []bool{true, false} {
				m := modelAtSize(96, 28)
				m.screen = screenAPIKeys
				m.apiKeyFlow = apiKeyFlowCreated
				m.apiKeyNotice = "stale"
				m.keyClipboardPending = true
				m.keyClipboardNotice = "key copied"
				prevClipReq := m.keyClipboardRequest
				res := &countingDisposeAPIKeyResult{}
				m.apiKeyCreatedResult = res
				if withRuntime {
					done := make(chan struct{})
					reqID, _ := m.apiKeysMutationRuntime.startMutation(func() {}, done)
					m.apiKeysMutationRuntime.publishResult(reqID, res)
					close(done)
					m.apiKeysMutationRuntime.finishMutation(reqID)
				} else {
					m.apiKeysMutationRuntime = nil
				}
				updated, cmd := m.Update(exitKey)
				got := updated.(model)
				if cmd != nil || got.apiKeyFlow != apiKeyFlowList || got.apiKeyCreatedResult != nil ||
					got.apiKeyNotice != "" || got.keyClipboardPending || got.keyClipboardNotice != "" ||
					got.keyClipboardRequest <= prevClipReq || res.disposeCalls.Load() != 1 {
					t.Fatalf("created exit key=%q runtime=%t: flow=%v res=%v disposes=%d", exitKey.String(), withRuntime, got.apiKeyFlow, got.apiKeyCreatedResult, res.disposeCalls.Load())
				}
			}
		}

		// Nil result on exit does not panic.
		mNilRes := modelAtSize(96, 28)
		mNilRes.screen = screenAPIKeys
		mNilRes.apiKeyFlow = apiKeyFlowCreated
		mNilRes.apiKeyCreatedResult = nil
		got := updateModel(t, mNilRes, keyCode(tea.KeyEsc))
		if got.apiKeyFlow != apiKeyFlowList {
			t.Fatalf("created nil result Esc: flow=%v", got.apiKeyFlow)
		}
	})

	t.Run("create error exit keys and ignored keys", func(t *testing.T) {
		for _, exitKey := range []tea.KeyPressMsg{keyCode(tea.KeyEsc), keyCode(tea.KeyEnter), keyText("q")} {
			m := modelAtSize(96, 28)
			m.screen = screenAPIKeys
			m.apiKeyFlow = apiKeyFlowCreateError
			m.apiKeyCreateError = "API key mutation is busy."
			m.apiKeyCreateAttemptID = "attempt-sentinel"
			got := updateModel(t, m, exitKey)
			if got.apiKeyFlow != apiKeyFlowList || got.apiKeyCreateError != "" || got.apiKeyCreateAttemptID != "" {
				t.Fatalf("create error %q did not reset: %#v", exitKey.String(), got.apiKeyFlow)
			}
		}
		m := modelAtSize(96, 28)
		m.screen = screenAPIKeys
		m.apiKeyFlow = apiKeyFlowCreateError
		m.apiKeyCreateError = "keep"
		for _, ignored := range []tea.KeyPressMsg{keyText("r"), keyText("?"), keyText("x")} {
			next, cmd := m.Update(ignored)
			if cmd != nil || next.(model).apiKeyFlow != apiKeyFlowCreateError || next.(model).apiKeyCreateError != "keep" {
				t.Fatalf("create error did not ignore %q", ignored.String())
			}
		}
	})

	t.Run("delete confirm toggle cancel busy and failure paths", func(t *testing.T) {
		for _, cancelKey := range []tea.KeyPressMsg{keyCode(tea.KeyEsc), keyText("q")} {
			m := modelAtSize(96, 28)
			m.screen = screenAPIKeys
			m.apiKeyFlow = apiKeyFlowDeleteConfirm
			m.apiKeyDeleteTarget = apiKeyDeleteTarget{keyID: "k-1", name: "Sentinel"}
			got := updateModel(t, m, cancelKey)
			if got.apiKeyFlow != apiKeyFlowList || got.apiKeyDeleteTarget != (apiKeyDeleteTarget{}) {
				t.Fatalf("delete confirm %q did not cancel cleanly", cancelKey.String())
			}
		}

		// Up/w clamp to Cancel (0) and never wrap to Confirm (1); Down/s clamp to Confirm (1).
		for _, upKey := range []tea.KeyPressMsg{keyCode(tea.KeyUp), keyText("w")} {
			m := modelAtSize(96, 28)
			m.screen = screenAPIKeys
			m.apiKeyFlow = apiKeyFlowDeleteConfirm
			m.apiKeyDeleteConfirmationSelection = 0
			m = updateModel(t, m, upKey)
			if m.apiKeyDeleteConfirmationSelection != 0 {
				t.Fatalf("delete confirm %q wrapped 0->%d, want 0", upKey.String(), m.apiKeyDeleteConfirmationSelection)
			}
			m.apiKeyDeleteConfirmationSelection = 1
			m = updateModel(t, m, upKey)
			if m.apiKeyDeleteConfirmationSelection != 0 {
				t.Fatalf("delete confirm %q 1->%d, want 0", upKey.String(), m.apiKeyDeleteConfirmationSelection)
			}
		}
		for _, downKey := range []tea.KeyPressMsg{keyCode(tea.KeyDown), keyText("s")} {
			m := modelAtSize(96, 28)
			m.screen = screenAPIKeys
			m.apiKeyFlow = apiKeyFlowDeleteConfirm
			m.apiKeyDeleteConfirmationSelection = 0
			m = updateModel(t, m, downKey)
			if m.apiKeyDeleteConfirmationSelection != 1 {
				t.Fatalf("delete confirm %q 0->%d, want 1", downKey.String(), m.apiKeyDeleteConfirmationSelection)
			}
			m = updateModel(t, m, downKey)
			if m.apiKeyDeleteConfirmationSelection != 1 {
				t.Fatalf("delete confirm %q wrapped 1->%d, want 1", downKey.String(), m.apiKeyDeleteConfirmationSelection)
			}
		}

		// Busy runtime prevents delete start.
		mBusy := modelAtSize(96, 28)
		mBusy.screen = screenAPIKeys
		mBusy.apiKeyFlow = apiKeyFlowDeleteConfirm
		mBusy.apiKeyDeleteConfirmationSelection = 1
		mBusy.apiKeyDeleteTarget = apiKeyDeleteTarget{keyID: "k-1", name: "Sentinel"}
		actions := &countingDeleteAPIKeyActions{}
		mBusy.header.APIKeyActions = actions
		busyDone := make(chan struct{})
		defer close(busyDone)
		mBusy.apiKeysMutationRuntime.startMutation(func() {}, busyDone)
		next, cmd := mBusy.Update(keyCode(tea.KeyEnter))
		if cmd != nil || next.(model).apiKeyFlow != apiKeyFlowDeleteConfirm || actions.deletes.Load() != 0 {
			t.Fatalf("delete confirm busy enter: flow=%v deletes=%d", next.(model).apiKeyFlow, actions.deletes.Load())
		}

		// startAPIKeyDelete failure (nil actions or nil runtime) -> delete error.
		mFail := modelAtSize(96, 28)
		mFail.screen = screenAPIKeys
		mFail.apiKeyFlow = apiKeyFlowDeleteConfirm
		mFail.apiKeyDeleteConfirmationSelection = 1
		mFail.apiKeyDeleteTarget = apiKeyDeleteTarget{keyID: "k-1", name: "Sentinel"}
		mFail.header.APIKeyActions = nil
		next, cmd = mFail.Update(keyCode(tea.KeyEnter))
		if cmd != nil || next.(model).apiKeyFlow != apiKeyFlowDeleteError {
			t.Fatalf("delete confirm nil actions: flow=%v", next.(model).apiKeyFlow)
		}

		// Confirm delete success path calls DeleteAPIKey once when command executes.
		mOK := modelAtSize(96, 28)
		mOK.screen = screenAPIKeys
		mOK.apiKeyFlow = apiKeyFlowDeleteConfirm
		mOK.apiKeyDeleteConfirmationSelection = 1
		mOK.apiKeyDeleteTarget = apiKeyDeleteTarget{keyID: "k-1", name: "Sentinel"}
		actionsOK := &countingDeleteAPIKeyActions{}
		mOK.header.APIKeyActions = actionsOK
		next, cmd = mOK.Update(keyCode(tea.KeyEnter))
		if cmd == nil || next.(model).apiKeyFlow != apiKeyFlowDeleting {
			t.Fatalf("delete confirm ok: flow=%v cmd=%v", next.(model).apiKeyFlow, cmd)
		}
		msg := cmd().(apiKeyDeleteFinishedMessage)
		if !msg.success || actionsOK.deletes.Load() != 1 {
			t.Fatalf("delete cmd execution: msg=%#v deletes=%d", msg, actionsOK.deletes.Load())
		}

		// Ignored keys in delete confirm.
		for _, ignored := range []tea.KeyPressMsg{keyText("r"), keyText("?"), keyText("x")} {
			next, cmd := mFail.Update(ignored)
			if cmd != nil {
				t.Fatalf("delete error/confirm ignored key returned cmd")
			}
			_ = next
		}
		mIgnored := modelAtSize(96, 28)
		mIgnored.screen = screenAPIKeys
		mIgnored.apiKeyFlow = apiKeyFlowDeleteConfirm
		for _, ignored := range []tea.KeyPressMsg{keyText("r"), keyText("?"), keyText("x")} {
			next, cmd := mIgnored.Update(ignored)
			if cmd != nil || next.(model).apiKeyFlow != apiKeyFlowDeleteConfirm {
				t.Fatalf("delete confirm did not ignore %q", ignored.String())
			}
		}
	})

	t.Run("deleting esc cancels active once and ignores other keys", func(t *testing.T) {
		m := modelAtSize(96, 28)
		m.screen = screenAPIKeys
		m.apiKeyFlow = apiKeyFlowDeleting
		m.apiKeyDeleteTarget = apiKeyDeleteTarget{keyID: "k-1", name: "Sentinel"}
		var cancelCalls atomic.Int64
		done := make(chan struct{})
		defer close(done)
		m.apiKeysMutationRuntime.startMutation(func() { cancelCalls.Add(1) }, done)

		for _, ignored := range []tea.KeyPressMsg{keyCode(tea.KeyEnter), keyText("q"), keyText("?"), keyText("r"), keyText("x")} {
			next, cmd := m.Update(ignored)
			got := next.(model)
			if cmd != nil || got.apiKeyFlow != apiKeyFlowDeleting || cancelCalls.Load() != 0 {
				t.Fatalf("deleting did not ignore %q", ignored.String())
			}
		}

		next, cmd := m.Update(keyCode(tea.KeyEsc))
		got := next.(model)
		if cmd != nil || cancelCalls.Load() != 1 || got.apiKeyFlow != apiKeyFlowList ||
			got.apiKeyNotice != "Cancellation requested. Check key list to verify status." ||
			got.apiKeyDeleteTarget != (apiKeyDeleteTarget{}) {
			t.Fatalf("deleting Esc: flow=%v notice=%q target=%#v cancels=%d", got.apiKeyFlow, got.apiKeyNotice, got.apiKeyDeleteTarget, cancelCalls.Load())
		}
	})

	t.Run("delete error r reloads and exit keys return to list", func(t *testing.T) {
		mReload := modelAtSize(96, 28)
		mReload.screen = screenAPIKeys
		mReload.apiKeyFlow = apiKeyFlowDeleteError
		mReload.apiKeyDeleteTarget = apiKeyDeleteTarget{keyID: "k-1", name: "Sentinel"}
		next, cmd := mReload.Update(keyText("r"))
		got := next.(model)
		if cmd == nil || got.apiKeyFlow != apiKeyFlowList || got.apiKeyDeleteTarget != (apiKeyDeleteTarget{}) || got.apiKeys.state != apiKeysLoading {
			t.Fatalf("delete error reload: flow=%v state=%v cmd=%v", got.apiKeyFlow, got.apiKeys.state, cmd)
		}

		for _, exitKey := range []tea.KeyPressMsg{keyCode(tea.KeyEsc), keyCode(tea.KeyEnter), keyText("q")} {
			m := modelAtSize(96, 28)
			m.screen = screenAPIKeys
			m.apiKeyFlow = apiKeyFlowDeleteError
			m.apiKeyDeleteTarget = apiKeyDeleteTarget{keyID: "k-1", name: "Sentinel"}
			next, cmd := m.Update(exitKey)
			got := next.(model)
			if cmd != nil || got.apiKeyFlow != apiKeyFlowList || got.apiKeyDeleteTarget != (apiKeyDeleteTarget{}) {
				t.Fatalf("delete error %q: flow=%v target=%#v", exitKey.String(), got.apiKeyFlow, got.apiKeyDeleteTarget)
			}
		}

		mKeep := modelAtSize(96, 28)
		mKeep.screen = screenAPIKeys
		mKeep.apiKeyFlow = apiKeyFlowDeleteError
		for _, ignored := range []tea.KeyPressMsg{keyText("?"), keyText("x")} {
			next, cmd := mKeep.Update(ignored)
			if cmd != nil || next.(model).apiKeyFlow != apiKeyFlowDeleteError {
				t.Fatalf("delete error did not ignore %q", ignored.String())
			}
		}
	})
}

func TestUpdateAPIKeysSelectionKeyContract(t *testing.T) {
	makeRows := func(n int) []APIKeyRow {
		rows := make([]APIKeyRow, n)
		for i := range rows {
			rows[i] = APIKeyRow{
				KeyID:     fmt.Sprintf("key-%02d", i),
				Name:      fmt.Sprintf("Key %02d", i),
				CreatedAt: "2026-10-12T10:00:00Z",
			}
		}
		return rows
	}

	t.Run("all_keys_across_start_middle_end_and_target_id", func(t *testing.T) {
		rows := makeRows(30)
		base := modelAtSize(54, 14)
		base.screen = screenAPIKeys
		base.apiKeys = apiKeysFact{state: apiKeysReady, rows: rows}
		if got := base.contextHeight(); got != 8 {
			t.Fatalf("assumed contextHeight = %d, want 8", got)
		}

		for _, tc := range []struct {
			name    string
			start   int
			msg     tea.KeyPressMsg
			wantSel int
		}{
			{"start_up", 0, keyCode(tea.KeyUp), 0},
			{"start_w", 0, keyText("w"), 0},
			{"start_down", 0, keyCode(tea.KeyDown), 1},
			{"start_s", 0, keyText("s"), 1},
			{"start_pgup", 0, keyCode(tea.KeyPgUp), 0},
			{"start_pgdown", 0, keyCode(tea.KeyPgDown), 8},
			{"start_home", 0, keyCode(tea.KeyHome), 0},
			{"start_end", 0, keyCode(tea.KeyEnd), 29},
			{"mid_up", 12, keyCode(tea.KeyUp), 11},
			{"mid_w", 12, keyText("w"), 11},
			{"mid_down", 12, keyCode(tea.KeyDown), 13},
			{"mid_s", 12, keyText("s"), 13},
			{"mid_pgup", 12, keyCode(tea.KeyPgUp), 4},
			{"mid_pgdown", 12, keyCode(tea.KeyPgDown), 20},
			{"mid_home", 12, keyCode(tea.KeyHome), 0},
			{"mid_end", 12, keyCode(tea.KeyEnd), 29},
			{"end_up", 29, keyCode(tea.KeyUp), 28},
			{"end_w", 29, keyText("w"), 28},
			{"end_down", 29, keyCode(tea.KeyDown), 29},
			{"end_s", 29, keyText("s"), 29},
			{"end_pgup", 29, keyCode(tea.KeyPgUp), 21},
			{"end_pgdown", 29, keyCode(tea.KeyPgDown), 29},
			{"end_home", 29, keyCode(tea.KeyHome), 0},
			{"end_end", 29, keyCode(tea.KeyEnd), 29},
		} {
			t.Run(tc.name, func(t *testing.T) {
				m := base
				m.apiKeySelection = tc.start
				m.apiKeyTargetID = "stale-id"
				next, cmd := m.updateAPIKeysSelectionKey(tc.msg)
				got := next.(model)
				wantTarget := rows[tc.wantSel].KeyID
				if cmd != nil || got.apiKeySelection != tc.wantSel || got.apiKeyTargetID != wantTarget {
					t.Fatalf("sel=%d target=%q cmd=%v, want sel=%d target=%q cmd=nil",
						got.apiKeySelection, got.apiKeyTargetID, cmd, tc.wantSel, wantTarget)
				}
			})
		}
	})

	t.Run("single_row_and_empty_clamp", func(t *testing.T) {
		m := modelAtSize(54, 14)
		m.screen = screenAPIKeys
		m.apiKeys = apiKeysFact{state: apiKeysReady, rows: makeRows(1)}
		for _, msg := range []tea.KeyPressMsg{
			keyCode(tea.KeyUp), keyText("w"), keyCode(tea.KeyDown), keyText("s"),
			keyCode(tea.KeyPgUp), keyCode(tea.KeyPgDown), keyCode(tea.KeyHome), keyCode(tea.KeyEnd),
		} {
			m.apiKeyTargetID = "stale-id"
			next, cmd := m.updateAPIKeysSelectionKey(msg)
			got := next.(model)
			if cmd != nil || got.apiKeySelection != 0 || got.apiKeyTargetID != "key-00" {
				t.Fatalf("single row %v -> sel=%d target=%q cmd=%v", msg, got.apiKeySelection, got.apiKeyTargetID, cmd)
			}
		}

		mEmpty := modelAtSize(54, 14)
		mEmpty.screen = screenAPIKeys
		mEmpty.apiKeys = apiKeysFact{state: apiKeysReady}
		next, cmd := mEmpty.updateAPIKeysSelectionKey(keyCode(tea.KeyDown))
		if cmd != nil || next.(model).apiKeySelection != 0 || next.(model).contextOffset != 0 {
			t.Fatalf("empty list sel=%d offset=%d", next.(model).apiKeySelection, next.(model).contextOffset)
		}

		mClamp := modelAtSize(54, 14)
		mClamp.screen = screenAPIKeys
		mClamp.apiKeys = apiKeysFact{state: apiKeysReady, rows: makeRows(5)}
		mClamp.apiKeySelection = -4
		nextLow, _ := mClamp.updateAPIKeysSelectionKey(keyCode(tea.KeyUp))
		if nextLow.(model).apiKeySelection != 0 || nextLow.(model).apiKeyTargetID != "key-00" {
			t.Fatalf("low clamp = %d target=%q", nextLow.(model).apiKeySelection, nextLow.(model).apiKeyTargetID)
		}
		mClamp.apiKeySelection = 99
		nextHigh, _ := mClamp.updateAPIKeysSelectionKey(keyCode(tea.KeyDown))
		if nextHigh.(model).apiKeySelection != 4 || nextHigh.(model).apiKeyTargetID != "key-04" {
			t.Fatalf("high clamp = %d target=%q", nextHigh.(model).apiKeySelection, nextHigh.(model).apiKeyTargetID)
		}
	})

	t.Run("page_height_zero_one_and_large", func(t *testing.T) {
		rows := makeRows(10)
		mZero := modelAtSize(96, 28)
		mZero.screen = screenAPIKeys
		mZero.apiKeys = apiKeysFact{state: apiKeysReady, rows: rows}
		mZero.layout.BodyHeight = 1 // contextHeight() == 0
		mZero.apiKeySelection = 2
		if got := mZero.contextHeight(); got != 0 {
			t.Fatalf("got height %d, want 0", got)
		}
		nextDown, _ := mZero.updateAPIKeysSelectionKey(keyCode(tea.KeyPgDown))
		if nextDown.(model).apiKeySelection != 3 {
			t.Fatalf("height=0 PgDown = %d, want 3", nextDown.(model).apiKeySelection)
		}
		nextUp, _ := mZero.updateAPIKeysSelectionKey(keyCode(tea.KeyPgUp))
		if nextUp.(model).apiKeySelection != 1 {
			t.Fatalf("height=0 PgUp = %d, want 1", nextUp.(model).apiKeySelection)
		}

		mOne := mZero
		mOne.layout.BodyHeight = 2 // contextHeight() == 1
		if got := mOne.contextHeight(); got != 1 {
			t.Fatalf("got height %d, want 1", got)
		}
		nextDown, _ = mOne.updateAPIKeysSelectionKey(keyCode(tea.KeyPgDown))
		if nextDown.(model).apiKeySelection != 3 {
			t.Fatalf("height=1 PgDown = %d, want 3", nextDown.(model).apiKeySelection)
		}
		nextUp, _ = mOne.updateAPIKeysSelectionKey(keyCode(tea.KeyPgUp))
		if nextUp.(model).apiKeySelection != 1 {
			t.Fatalf("height=1 PgUp = %d, want 1", nextUp.(model).apiKeySelection)
		}

		mLarge := modelAtSize(96, 28)
		mLarge.screen = screenAPIKeys
		mLarge.apiKeys = apiKeysFact{state: apiKeysReady, rows: rows}
		mLarge.apiKeySelection = 4
		nextDown, _ = mLarge.updateAPIKeysSelectionKey(keyCode(tea.KeyPgDown))
		if nextDown.(model).apiKeySelection != 9 {
			t.Fatalf("large PgDown = %d, want 9", nextDown.(model).apiKeySelection)
		}
		nextUp, _ = mLarge.updateAPIKeysSelectionKey(keyCode(tea.KeyPgUp))
		if nextUp.(model).apiKeySelection != 0 {
			t.Fatalf("large PgUp = %d, want 0", nextUp.(model).apiKeySelection)
		}
	})

	t.Run("unchanged_selection_skips_ensure_visible_and_unknown_key_skips_normalize", func(t *testing.T) {
		rows := makeRows(30)
		// Isolate updateAPIKeysSelectionKey's own ensureAPIKeySelectionVisible call from
		// normalized()'s screenAPIKeys call by hosting a scrollable models screen.
		m := modelAtSize(54, 14)
		m.screen = screenModelsList
		modelRows := make([]ModelRow, 30)
		for i := range modelRows {
			modelRows[i] = testModelRow(fmt.Sprintf("m-%02d", i), "prov", "up", fmt.Sprintf("Model %02d", i))
		}
		m.models = modelsFact{state: modelsReady, rows: modelRows}
		m.apiKeys = apiKeysFact{state: apiKeysReady, rows: rows}
		m.apiKeySelection = 0
		m.contextOffset = 5

		stillTop, cmd := m.updateAPIKeysSelectionKey(keyCode(tea.KeyUp))
		if cmd != nil || stillTop.(model).apiKeySelection != 0 || stillTop.(model).contextOffset != 5 {
			t.Fatalf("unchanged selection called ensureVisible: sel=%d offset=%d",
				stillTop.(model).apiKeySelection, stillTop.(model).contextOffset)
		}

		mMoved := m
		mMoved.apiKeySelection = 1
		mMoved.contextOffset = 5
		movedTop, _ := mMoved.updateAPIKeysSelectionKey(keyCode(tea.KeyUp))
		if movedTop.(model).apiKeySelection != 0 || movedTop.(model).contextOffset != 0 {
			t.Fatalf("changed selection did not call ensureVisible: sel=%d offset=%d",
				movedTop.(model).apiKeySelection, movedTop.(model).contextOffset)
		}

		mUnrec := modelAtSize(96, 28)
		mUnrec.screen = screenAPIKeys
		mUnrec.apiKeys = apiKeysFact{state: apiKeysReady, rows: makeRows(2)}
		mUnrec.selection = 99
		mUnrec.focus = focusRail
		mUnrec.contextOffset = 7
		mUnrec.apiKeyTargetID = "keep-stale"
		unrec, cmd := mUnrec.updateAPIKeysSelectionKey(keyText("x"))
		gotUnrec := unrec.(model)
		if cmd != nil || gotUnrec.selection != 99 || gotUnrec.focus != focusRail ||
			gotUnrec.contextOffset != 7 || gotUnrec.apiKeyTargetID != "keep-stale" {
			t.Fatalf("unrecognized key normalized or mutated model: sel=%d focus=%d offset=%d target=%q",
				gotUnrec.selection, gotUnrec.focus, gotUnrec.contextOffset, gotUnrec.apiKeyTargetID)
		}
		normed, _ := mUnrec.updateAPIKeysSelectionKey(keyCode(tea.KeyUp))
		gotNorm := normed.(model)
		if gotNorm.selection == 99 || gotNorm.focus != focusContext ||
			gotNorm.contextOffset != 0 || gotNorm.apiKeyTargetID != "key-00" {
			t.Fatalf("recognized key did not normalize model: sel=%d focus=%d offset=%d target=%q",
				gotNorm.selection, gotNorm.focus, gotNorm.contextOffset, gotNorm.apiKeyTargetID)
		}
	})
}

func apiKeysPresentation(
	fact apiKeysFact,
	selection int,
	width int,
	apiURL string,
) contextPresentation {
	return apiKeysPresentationWithNotice(fact, selection, width, apiURL, "")
}

type panickingAPIKeyActions struct {
	stubAPIKeyActions
	panicCreate bool
	panicDelete bool
}

func (a *panickingAPIKeyActions) CreateAPIKey(ctx context.Context, name string) (APIKeyCreationResult, error) {
	if a.panicCreate {
		panic("SENTINEL_CREATE_PANIC")
	}
	return a.stubAPIKeyActions.CreateAPIKey(ctx, name)
}

func (a *panickingAPIKeyActions) DeleteAPIKey(ctx context.Context, keyID string) error {
	if a.panicDelete {
		panic("SENTINEL_DELETE_PANIC")
	}
	return a.stubAPIKeyActions.DeleteAPIKey(ctx, keyID)
}

func TestAPIKeyCreateAndDeleteReleaseBusyAfterDoneClosesIncludingPanic(t *testing.T) {
	for _, tc := range []struct {
		name        string
		isDelete    bool
		shouldPanic bool
	}{
		{name: "create_normal"},
		{name: "create_panic", shouldPanic: true},
		{name: "delete_normal", isDelete: true},
		{name: "delete_panic", isDelete: true, shouldPanic: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := newAPIKeyMutationRuntime()
			actions := &panickingAPIKeyActions{
				stubAPIKeyActions: stubAPIKeyActions{key: &stubAPIKeyResult{}},
				panicCreate:       !tc.isDelete && tc.shouldPanic,
				panicDelete:       tc.isDelete && tc.shouldPanic,
			}
			var (
				cmd tea.Cmd
				ok  bool
			)
			if tc.isDelete {
				cmd, ok = startAPIKeyDelete(actions, rt, "key-1", time.Second)
			} else {
				cmd, ok = startAPIKeyCreate(actions, rt, "Sentinel", time.Second)
			}
			if !ok || cmd == nil {
				t.Fatal("mutation did not start")
			}
			if !rt.isBusy() {
				t.Fatal("runtime not busy before command ran")
			}
			msg := cmd()
			rt.mu.Lock()
			activeDoneNil := rt.activeDone == nil && !rt.busy
			rt.mu.Unlock()
			if !activeDoneNil {
				t.Fatal("finishMutation did not clear activeDone and busy after done closed")
			}
			if rt.isBusy() {
				t.Fatal("runtime remained busy after command closed done and finished")
			}
			if tc.isDelete {
				delMsg, ok := msg.(apiKeyDeleteFinishedMessage)
				if !ok || delMsg.success == tc.shouldPanic || strings.Contains(delMsg.errText, "SENTINEL_DELETE_PANIC") {
					t.Fatalf("delete msg = %#v", msg)
				}
			} else {
				createMsg, ok := msg.(apiKeyCreateFinishedMessage)
				if !ok || createMsg.success == tc.shouldPanic || strings.Contains(createMsg.errText, "SENTINEL_CREATE_PANIC") {
					t.Fatalf("create msg = %#v", msg)
				}
			}
			rt.cancelAndJoin(0)
			if rt.isJoinUnverified() {
				t.Fatal("completed mutation caused unverified cleanup")
			}
		})
	}
}

func TestUpdateAPIKeyCreateFinishedSuccessAndDeleteFinishedFailure(t *testing.T) {
	t.Run("create_finished_success_claims_result_and_triggers_reload", func(t *testing.T) {
		reader := &testCountingAPIKeysReader{
			entered: make(chan struct{}),
			unblock: make(chan struct{}),
		}
		m := modelAtSize(96, 28)
		m.header.APIKeys = reader
		m.screen = screenAPIKeys
		m.apiKeyFlow = apiKeyFlowCreating
		m.apiKeyInputName = "sentinel-name"
		m.apiKeyInputNotice = "old-input-notice"
		m.apiKeyNotice = "old-list-notice"
		m.contextOffset = 4

		done := make(chan struct{})
		reqID, ok := m.apiKeysMutationRuntime.startMutation(func() {}, done)
		if !ok {
			t.Fatal("failed to start test mutation")
		}
		created := &copyResult{raw: []byte(copySentinel)}
		if !m.apiKeysMutationRuntime.publishResult(reqID, created) {
			t.Fatal("failed to publish test creation result")
		}
		close(done)
		m.apiKeysMutationRuntime.finishMutation(reqID)
		defer func() {
			if m.apiKeyCreatedResult != nil {
				m.apiKeyCreatedResult.Dispose()
			}
			m.apiKeysMutationRuntime.cancelAndJoin(time.Second)
			close(reader.unblock)
			m.apiKeysRuntime.cancelAndJoin(time.Second)
		}()

		updated, reloadCmd := m.updateAPIKeyCreateFinished(apiKeyCreateFinishedMessage{
			requestID: reqID,
			success:   true,
		})
		m = updated.(model)

		if m.apiKeyFlow != apiKeyFlowCreated {
			t.Fatalf("apiKeyFlow = %d, want apiKeyFlowCreated", m.apiKeyFlow)
		}
		if m.apiKeyCreatedResult != created {
			t.Fatal("updateAPIKeyCreateFinished did not claim the published creation result")
		}
		if m.apiKeyInputName != "" || m.apiKeyInputNotice != "" || m.apiKeyNotice != "" || m.contextOffset != 0 {
			t.Fatalf("create success did not clear transient state: name=%q inputNotice=%q notice=%q offset=%d",
				m.apiKeyInputName, m.apiKeyInputNotice, m.apiKeyNotice, m.contextOffset)
		}
		if reloadCmd == nil || m.apiKeys.state != apiKeysLoading || m.apiKeysRequest == 0 {
			t.Fatalf("create success did not trigger API keys reload: cmdNil=%t state=%d req=%d",
				reloadCmd == nil, m.apiKeys.state, m.apiKeysRequest)
		}
	})

	t.Run("delete_finished_failure_enters_delete_error_flow", func(t *testing.T) {
		m := modelAtSize(96, 28)
		m.screen = screenAPIKeys
		m.apiKeyFlow = apiKeyFlowDeleting
		m.contextOffset = 3

		done := make(chan struct{})
		reqID, ok := m.apiKeysMutationRuntime.startMutation(func() {}, done)
		if !ok {
			t.Fatal("failed to start test delete mutation")
		}
		close(done)
		m.apiKeysMutationRuntime.finishMutation(reqID)
		defer m.apiKeysMutationRuntime.cancelAndJoin(time.Second)

		updated, cmd := m.updateAPIKeyDeleteFinished(apiKeyDeleteFinishedMessage{
			requestID: reqID,
			success:   false,
			errText:   "API key deletion failed.",
		})
		m = updated.(model)

		if cmd != nil || m.apiKeyFlow != apiKeyFlowDeleteError || m.contextOffset != 0 {
			t.Fatalf("delete failure state = flow:%d offset:%d cmdNil:%t, want apiKeyFlowDeleteError/0/true",
				m.apiKeyFlow, m.contextOffset, cmd == nil)
		}
	})
}

func TestAPIKeyCreateInputRejectsEmbeddedControlCharsAndAcceptsUTF8(t *testing.T) {
	m := modelAtSize(96, 28)
	m.screen = screenAPIKeys
	m.apiKeyFlow = apiKeyFlowCreateInput

	for _, rejected := range []string{
		"a\x1b[31m",
		"a\nb",
		"a\rb",
		"a\x00b",
		"a\u0085b",
		"\xff\xfe",
	} {
		m = updateModel(t, m, keyText(rejected))
		if m.apiKeyInputName != "" {
			t.Fatalf("embedded control/invalid input %q was accepted into %q", rejected, m.apiKeyInputName)
		}
	}

	m = updateModel(t, m, keyText("caf\u00e9"))
	if m.apiKeyInputName != "caf\u00e9" {
		t.Fatalf("valid UTF-8 input got %q, want %q", m.apiKeyInputName, "caf\u00e9")
	}
}

func TestAPIKeyPresentationsSanitizeIDsAndWrapRuneSafely(t *testing.T) {
	dirtyID := "key\x1b[31m\u200b1234567890"
	cleanID := safeAPIKeyText(dirtyID)

	createErr := strings.Join(apiKeyCreateErrorPresentation(dirtyID).lines, "\n")
	if strings.Contains(createErr, "\x1b") || strings.Contains(createErr, "\u200b") || !strings.Contains(createErr, cleanID) {
		t.Fatalf("create error presentation did not sanitize attemptID: %q", createErr)
	}

	deleting := strings.Join(apiKeyDeletingPresentation(apiKeyDeleteTarget{keyID: dirtyID, name: "n"}).lines, "\n")
	if strings.Contains(deleting, "\x1b") || strings.Contains(deleting, "\u200b") || !strings.Contains(deleting, cleanID) {
		t.Fatalf("deleting presentation did not sanitize keyID: %q", deleting)
	}

	// Narrow width forces chunking across multi-byte replacement runes (\ufffd).
	confirm := apiKeyDeleteConfirmPresentation(apiKeyDeleteTarget{keyID: dirtyID, name: "a\x1bb"}, 0, 10)
	var reassembled strings.Builder
	inChunks := false
	for _, line := range confirm.lines {
		if strings.Contains(line, "\x1b") || strings.Contains(line, "\u200b") {
			t.Fatalf("delete confirm leaked raw control/Cf byte: %q", line)
		}
		if !utf8.ValidString(line) {
			t.Fatalf("delete confirm split UTF-8 rune across lines: %q", line)
		}
		if line == "Key ID: " {
			inChunks = true
			continue
		}
		if inChunks {
			if line == "" {
				inChunks = false
				continue
			}
			if !strings.HasPrefix(line, "  ") {
				t.Fatalf("unexpected wrapped key ID line: %q", line)
			}
			reassembled.WriteString(strings.TrimPrefix(line, "  "))
		}
	}
	if reassembled.String() != cleanID {
		t.Fatalf("wrapped key ID reassembled = %q, want %q", reassembled.String(), cleanID)
	}
}

func TestAPIKeyCreateErrorPresentationFits48ColumnsWithoutRawCode(t *testing.T) {
	const fullAttemptID = "0123456789abcdef0123456789abcdef" // exact 32-character reference ID

	withID := apiKeyCreateErrorPresentation(fullAttemptID)
	wantWithID := []string{
		"API key could not be created.",
		"",
		"Reference ID:",
		fullAttemptID,
		"",
		"Press Enter or Esc to return to the key list.",
	}
	if withID.title != "API Key Creation Failed" || strings.Join(withID.lines, "\n") != strings.Join(wantWithID, "\n") {
		t.Fatalf("withID presentation = %#v, want lines %#v", withID, wantWithID)
	}

	withoutID := apiKeyCreateErrorPresentation("")
	wantWithoutID := []string{
		"API key could not be created.",
		"",
		"Press Enter or Esc to return to the key list.",
	}
	if strings.Join(withoutID.lines, "\n") != strings.Join(wantWithoutID, "\n") {
		t.Fatalf("withoutID presentation = %#v, want lines %#v", withoutID, wantWithoutID)
	}

	m := modelAtSize(48, 24)
	m.screen = screenAPIKeys
	m.apiKeyFlow = apiKeyFlowCreateError
	m.apiKeyCreateAttemptID = fullAttemptID
	m = m.normalized()
	rendered := stripRenderStyles(m.View().Content)
	for _, want := range []string{"API key could not be created.", "Reference ID:", fullAttemptID} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("48-column rendered create error missing %q:\n%s", want, rendered)
		}
	}
	for _, forbidden := range []string{"api_key_create_failed", "attempt_key_id"} {
		if strings.Contains(rendered, forbidden) {
			t.Fatalf("48-column rendered create error leaked raw code %q:\n%s", forbidden, rendered)
		}
	}
}
