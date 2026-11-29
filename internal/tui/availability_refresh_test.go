package tui

import (
	"errors"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
)

func assertRoutingText(t *testing.T, current model, want string) {
	t.Helper()
	if text := stripRenderStyles(current.View().Content); !strings.Contains(text, "Automatic · "+want) {
		t.Fatalf("Routing did not show %q: %q", want, text)
	}
}

func availabilityModel(reader *headerAvailabilityStub) model {
	current := modelAtSize(96, 28)
	current.header.Availability = reader
	current.service = serviceFact{state: factReady, status: ServiceStatusRunning}
	return current
}

func applyAvailabilityRead(t *testing.T, current model, command tea.Cmd) model {
	t.Helper()
	reads := 0
	for _, message := range commandMessages[tea.Msg](command) {
		if availability, ok := message.(availabilityFactMessage); ok {
			reads++
			if availability.request != current.availabilityRequest {
				t.Fatalf("read request = %d, want %d", availability.request, current.availabilityRequest)
			}
		}
		current = updateModel(t, current, message)
	}
	if reads != 1 {
		t.Fatalf("scheduled %d availability reads, want one", reads)
	}
	return current
}

func finishSetup(t *testing.T, current tea.Model, command tea.Cmd) (model, tea.Cmd) {
	t.Helper()
	current, event := current.Update(singleCommandMessage[setupStartedMessage](t, command))
	current, join := current.Update(singleCommandMessage[setupEventMessage](t, event))
	current, read := current.Update(singleCommandMessage[setupJoinedMessage](t, join))
	return current.(model), read
}

func TestAvailabilityRefreshesAfterAccountSetupAndRootReturn(t *testing.T) {
	reader := &headerAvailabilityStub{count: 2}
	current := availabilityModel(reader)
	current.header.AccountSetup = &setupCoordinatorStub{
		providers: setupProviders(),
		available: true,
		session: &setupSessionStub{
			events:  []AccountSetupEvent{{Kind: AccountSetupFinished, Outcome: AccountSetupSucceeded}},
			outcome: AccountSetupSucceeded,
		},
	}
	assertRoutingText(t, current, "Loading availability")
	current = applyAvailabilityRead(t, current, current.Init())
	assertRoutingText(t, current, "2 accounts available")

	current = updateModel(t, current, keyCode(tea.KeyEnter))
	current = updateModel(t, current, keyCode(tea.KeyEnter))
	next, start := current.Update(keyCode(tea.KeyEnter))
	reader.count = 3
	current, read := finishSetup(t, next, start)
	if current.screen != screenAccountsList || reader.calls != 1 {
		t.Fatalf("setup finished on screen %v after %d reads", current.screen, reader.calls)
	}
	assertRoutingText(t, current, "2 accounts available")
	current = applyAvailabilityRead(t, current, read)
	assertRoutingText(t, current, "3 accounts available")

	next, read = current.Update(keyCode(tea.KeyEsc))
	current = applyAvailabilityRead(t, next.(model), read)
	if !current.rootMenuVisible() || reader.calls != 3 {
		t.Fatalf("setup return root visible = %t, reads = %d", current.rootMenuVisible(), reader.calls)
	}
	assertRoutingText(t, current, "3 accounts available")
}

func TestAvailabilityRefreshesAfterAccountDelete(t *testing.T) {
	reader := &headerAvailabilityStub{count: 3}
	executor := &headerAccountActionsStub{
		onExecute: func(AccountAction, string) { reader.count = 2 },
	}
	current := accountDetailModel(testAccountRow("account", "provider", "kind", true), executor)
	current.header.Availability = reader
	current = updateModel(t, current, availabilityFactMessage{request: current.availabilityRequest, count: 3, ok: true})
	current.accountActionSelection = 4
	current = updateModel(t, current, keyCode(tea.KeyEnter))
	current = updateModel(t, current, keyText("s"))
	next, action := current.Update(keyCode(tea.KeyEnter))
	next, read := next.Update(singleCommandMessage[accountActionMessage](t, action))
	assertRoutingText(t, next.(model), "3 accounts available")
	current = applyAvailabilityRead(t, next.(model), read)
	if executor.deleteCalls != 1 || reader.calls != 1 {
		t.Fatalf("delete calls = %d, reads = %d", executor.deleteCalls, reader.calls)
	}
	assertRoutingText(t, current, "2 accounts available")
}

func TestAvailabilityRefreshesAfterSignInAgain(t *testing.T) {
	reader := &headerAvailabilityStub{count: 2}
	coordinator := &setupCoordinatorStub{
		providers: setupProviders(),
		available: true,
		session: &setupSessionStub{
			events:  []AccountSetupEvent{{Kind: AccountSetupFinished, Outcome: AccountSetupSucceeded}},
			outcome: AccountSetupSucceeded,
		},
	}
	current := accountDetailModel(testAccountRow("account", "google-gemini", "personal", true), &headerAccountActionsStub{})
	current.header.Availability = reader
	current.header.AccountSetup = coordinator
	current.accountActionSelection = 2
	next, start := current.Update(keyCode(tea.KeyEnter))
	current, read := finishSetup(t, next, start)
	current = applyAvailabilityRead(t, current, read)
	if coordinator.request.AccountID != "account" || reader.calls != 1 {
		t.Fatalf("reauthentication account = %q, reads = %d", coordinator.request.AccountID, reader.calls)
	}
	assertRoutingText(t, current, "2 accounts available")
}

func TestAvailabilityRefreshesAfterSetupErrors(t *testing.T) {
	for _, test := range []struct {
		name     string
		flow     setupFlowState
		terminal tea.Msg
	}{
		{"start failed", setupFlowStarting, setupStartedMessage{}},
		{"session failed", setupFlowJoining, setupJoinedMessage{completed: true, outcome: AccountSetupUnavailable}},
	} {
		t.Run(test.name, func(t *testing.T) {
			reader := &headerAvailabilityStub{count: 2}
			current := availabilityModel(reader)
			current.setupFlow = test.flow
			next, read := current.Update(test.terminal)
			current = applyAvailabilityRead(t, next.(model), read)
			if current.setupFlow != setupFlowResult || reader.calls != 1 {
				t.Fatalf("setup flow = %v, reads = %d", current.setupFlow, reader.calls)
			}
			assertRoutingText(t, current, "2 accounts available")
		})
	}
}

func TestAvailabilityRefreshesAfterAccountActionCompletions(t *testing.T) {
	for _, test := range []struct {
		name    string
		action  AccountAction
		outcome AccountActionOutcome
	}{
		{"enable", AccountActionEnable, AccountActionSucceeded},
		{"disable", AccountActionDisable, AccountActionSucceeded},
		{"prefer", AccountActionPrefer, AccountActionSucceeded},
		{"refresh models", AccountActionRefreshModels, AccountActionSucceeded},
		{"error", AccountActionEnable, AccountActionTransient},
	} {
		t.Run(test.name, func(t *testing.T) {
			reader := &headerAvailabilityStub{count: 2}
			current := availabilityModel(reader)
			current.screen, current.accountFlow = screenAccountDetail, accountFlowApplying
			current.accountPendingAction = test.action
			before := current.availabilityRequest
			next, read := current.Update(accountActionMessage{action: test.action, outcome: test.outcome})
			current = applyAvailabilityRead(t, next.(model), read)
			if current.availabilityRequest != before+1 || reader.calls != 1 {
				t.Fatalf("completion scheduled request %d after %d reads, previous request %d", current.availabilityRequest, reader.calls, before)
			}
			assertRoutingText(t, current, "2 accounts available")
		})
	}
}

func TestAvailabilityRefreshesAfterBulkActionCompletions(t *testing.T) {
	const request = 7
	for _, test := range []struct {
		name     string
		screen   screenID
		state    bulkActionSlotState
		kind     BulkActionKind
		terminal tea.Msg
	}{
		{"models", screenModelsList, bulkActionSlotRunning, BulkActionRefreshModels, bulkActionMessage{
			requestID: request, kind: BulkActionRefreshModels, result: BulkActionResult{Outcome: BulkActionRefreshed, CleanupVerified: true},
		}},
		{"quota", screenQuota, bulkActionSlotRunning, BulkActionRefreshQuota, bulkActionMessage{
			requestID: request, kind: BulkActionRefreshQuota, result: BulkActionResult{Outcome: BulkActionUnavailable, CleanupVerified: true},
		}},
		{"quota join timeout", screenQuota, bulkActionSlotCancelling, BulkActionRefreshQuota, bulkActionJoinTimeoutMessage{
			requestID: request, kind: BulkActionRefreshQuota,
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			reader := &headerAvailabilityStub{count: 2}
			current := availabilityModel(reader)
			current.screen = test.screen
			current.bulkAction.state = test.state
			current.bulkAction.kind = test.kind
			current.bulkAction.requestID = request
			before := current.availabilityRequest
			next, read := current.Update(test.terminal)
			current = applyAvailabilityRead(t, next.(model), read)
			if current.availabilityRequest != before+1 || reader.calls != 1 {
				t.Fatalf("bulk completion scheduled request %d after %d reads, previous request %d", current.availabilityRequest, reader.calls, before)
			}
			assertRoutingText(t, current, "2 accounts available")
		})
	}
}

func TestAvailabilityDoesNotRefreshForDiscardedActionMessages(t *testing.T) {
	reader := &headerAvailabilityStub{}
	current := availabilityModel(reader)
	current.screen, current.accountFlow = screenAccountDetail, accountFlowApplying
	current.accountPendingAction = AccountActionDisable
	current.bulkAction.state = bulkActionSlotCancelling
	current.bulkAction.kind = BulkActionRefreshQuota
	current.bulkAction.requestID = 7
	before := current.availabilityRequest
	for _, event := range []tea.Msg{
		accountActionMessage{action: AccountActionDelete, outcome: AccountActionSucceeded},
		setupStartedMessage{},
		setupJoinedMessage{completed: true, outcome: AccountSetupSucceeded},
		bulkActionMessage{requestID: 6, kind: BulkActionRefreshQuota},
		bulkActionMessage{requestID: 7, kind: BulkActionRefreshModels},
		bulkActionJoinTimeoutMessage{requestID: 6, kind: BulkActionRefreshQuota},
		bulkActionJoinTimeoutMessage{requestID: 7, kind: BulkActionRefreshModels},
	} {
		next, command := current.Update(event)
		current = next.(model)
		if command != nil || current.availabilityRequest != before || reader.calls != 0 {
			t.Fatalf("%T scheduled work for a discarded completion", event)
		}
	}
}

func TestAvailabilityReadsOnceWhenSetupCompletionReturnsToRoot(t *testing.T) {
	reader := &headerAvailabilityStub{count: 2}
	current := availabilityModel(reader)
	current.setupFlow, current.setupSession = setupFlowInput, &setupSessionStub{}
	before := current.availabilityRequest
	next, join := current.Update(keyCode(tea.KeyEsc))
	next, read := next.Update(singleCommandMessage[setupJoinedMessage](t, join))
	current = applyAvailabilityRead(t, next.(model), read)
	if !current.rootMenuVisible() || current.availabilityRequest != before+1 || reader.calls != 1 {
		t.Fatalf("root visible = %t, request = %d (was %d), reads = %d", current.rootMenuVisible(), current.availabilityRequest, before, reader.calls)
	}
}

func TestAvailabilityReadsExternalChangesOnlyOnRootReturn(t *testing.T) {
	reader := &headerAvailabilityStub{count: 2}
	current := availabilityModel(reader)
	current = applyAvailabilityRead(t, current, current.Init())
	current.selection = 1
	before := current.availabilityRequest
	for _, event := range []tea.Msg{keyCode(tea.KeyEnter), keyText("s"), tea.WindowSizeMsg{Width: 80, Height: 24}} {
		next, command := current.Update(event)
		current = next.(model)
		if current.rootMenuVisible() || current.availabilityRequest != before ||
			len(commandMessages[availabilityFactMessage](command)) != 0 || reader.calls != 1 {
			t.Fatalf("%T scheduled an availability read outside the root", event)
		}
	}

	reader.count = 3
	next, read := current.Update(keyCode(tea.KeyEsc))
	assertRoutingText(t, next.(model), "2 accounts available")
	current = applyAvailabilityRead(t, next.(model), read)
	assertRoutingText(t, current, "3 accounts available")
	if !current.rootMenuVisible() || reader.calls != 2 {
		t.Fatalf("external change root visible = %t, reads = %d", current.rootMenuVisible(), reader.calls)
	}
}

func TestAvailabilityDropsSupersededResponsesInEitherOrder(t *testing.T) {
	for _, test := range []struct {
		name       string
		olderFirst bool
		olderError error
	}{
		{"old success before new success", true, nil},
		{"old success after new success", false, nil},
		{"old error before new success", true, errors.New("unavailable")},
		{"old error after new success", false, errors.New("unavailable")},
	} {
		t.Run(test.name, func(t *testing.T) {
			reader := &headerAvailabilityStub{count: 2}
			current := availabilityModel(reader)
			current = applyAvailabilityRead(t, current, current.Init())

			current.selection = 1
			current = updateModel(t, current, keyCode(tea.KeyEnter))
			next, read := current.Update(keyCode(tea.KeyEsc))
			reader.count, reader.err = 3, test.olderError
			older := singleCommandMessage[availabilityFactMessage](t, read)

			current = updateModel(t, next.(model), keyCode(tea.KeyEnter))
			next, read = current.Update(keyCode(tea.KeyEsc))
			current = next.(model)
			reader.count, reader.err = 4, nil
			latest := singleCommandMessage[availabilityFactMessage](t, read)
			if latest.request != current.availabilityRequest || latest.request != older.request+1 || reader.calls != 3 {
				t.Fatalf("requests = %d and %d, model = %d, reads = %d", older.request, latest.request, current.availabilityRequest, reader.calls)
			}

			if test.olderFirst {
				current = updateModel(t, current, older)
				assertRoutingText(t, current, "2 accounts available")
				current = updateModel(t, current, latest)
			} else {
				current = updateModel(t, current, latest)
				current = updateModel(t, current, older)
			}
			assertRoutingText(t, current, "4 accounts available")
		})
	}
}

func TestAvailabilityKeepsLoadingUntilFirstCurrentResultAndShowsLatestFailure(t *testing.T) {
	reader := &headerAvailabilityStub{count: 2}
	current := availabilityModel(reader)
	startup := singleCommandMessage[availabilityFactMessage](t, current.Init())
	current.selection = 1
	current = updateModel(t, current, keyCode(tea.KeyEnter))
	next, read := current.Update(keyCode(tea.KeyEsc))
	current = updateModel(t, next.(model), startup)
	assertRoutingText(t, current, "Loading availability")
	current = applyAvailabilityRead(t, current, read)
	assertRoutingText(t, current, "2 accounts available")

	current = updateModel(t, current, keyCode(tea.KeyEnter))
	next, read = current.Update(keyCode(tea.KeyEsc))
	assertRoutingText(t, next.(model), "2 accounts available")
	reader.err = errors.New("unavailable")
	current = applyAvailabilityRead(t, next.(model), read)
	assertRoutingText(t, current, "Availability unknown")
}
