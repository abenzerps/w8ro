package tui

import (
	"bytes"
	"context"
	"fmt"
	"image/color"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

type setupCoordinatorStub struct {
	providers []AccountSetupProvider
	available bool
	session   AccountSetupSession
	starts    int
	request   AccountSetupRequest
}

func TestAccountSetupClientUpdateGuidance(t *testing.T) {
	presentation := setupResultPresentation(AccountSetupClientUpdateRequired, nil)
	if !validAccountSetupOutcome(AccountSetupClientUpdateRequired) || len(presentation.lines) != 1 ||
		presentation.lines[0] != "client_update_required: This build can no longer authorize accounts. Update w8ro." {
		t.Fatalf("update guidance unavailable: %v", presentation)
	}
}

func TestCompatibilityRejectionGuidanceIsTheSameOnSetupModelsAndQuota(t *testing.T) {
	want := "compatibility_update_required: w8ro needs a compatibility update. Try again later or update w8ro."
	setup := setupResultPresentation(AccountSetupCompatibilityUpdateRequired, nil)
	result := BulkActionResult{Outcome: BulkActionCompatibilityUpdateRequired, CleanupVerified: true}
	for _, presentation := range []contextPresentation{setup, modelsRefreshResultPresentation(result, true, false), quotaRefreshResultPresentation(result, true, false)} {
		if len(presentation.lines) == 0 || presentation.lines[0] != want {
			t.Fatalf("guidance=%v", presentation.lines)
		}
	}
}

func (stub *setupCoordinatorStub) AccountSetupProviders() []AccountSetupProvider {
	return append([]AccountSetupProvider(nil), stub.providers...)
}

func (stub *setupCoordinatorStub) AccountSetupAvailable() bool {
	return stub.available
}

func (stub *setupCoordinatorStub) StartAccountSetup(
	request AccountSetupRequest,
) AccountSetupSession {
	stub.starts++
	stub.request = request
	return stub.session
}

type setupSessionStub struct {
	events      []AccountSetupEvent
	outcome     AccountSetupOutcome
	submitted   []byte
	cancelCalls int
	joinCalls   int
	stubborn    bool
}

func (stub *setupSessionStub) NextAccountSetupEvent(
	context.Context,
) AccountSetupEvent {
	if len(stub.events) == 0 {
		return AccountSetupEvent{
			Kind:    AccountSetupFinished,
			Outcome: AccountSetupUnavailable,
		}
	}
	event := stub.events[0]
	stub.events = stub.events[1:]
	return event
}

func (stub *setupSessionStub) SubmitAccountSetupInput(input []byte) {
	stub.submitted = input
	clear(input)
}

func (stub *setupSessionStub) CancelAccountSetup() {
	stub.cancelCalls++
}

func (stub *setupSessionStub) JoinAccountSetup(
	ctx context.Context,
) AccountSetupOutcome {
	stub.joinCalls++
	if stub.stubborn {
		<-ctx.Done()
		return 0
	}
	if stub.outcome != 0 {
		return stub.outcome
	}
	return AccountSetupCancelled
}

func setupProviders() []AccountSetupProvider {
	return []AccountSetupProvider{{
		ProviderID:  "google-gemini",
		DisplayName: "Google Gemini",
		Kinds: []AccountSetupKind{
			{Kind: "personal", DisplayName: "Personal"},
		},
	}}
}

func setupModel(
	coordinator *setupCoordinatorStub,
) model {
	current := modelAtSize(96, 28)
	current.header.AccountSetup = coordinator
	return current
}

func TestAddAccountDescriptorOrderAndPersonalStep(t *testing.T) {
	coordinator := &setupCoordinatorStub{
		providers: setupProviders(),
		available: true,
	}
	current := setupModel(coordinator)
	current = updateModel(t, current, keyCode(tea.KeyEnter))
	if current.setupFlow != setupFlowProvider ||
		strings.Join(current.contextPresentation().lines, "\n") !=
			"Google Gemini" {
		t.Fatalf("provider step = %#v", current.contextPresentation())
	}
	current = updateModel(t, current, keyCode(tea.KeyEnter))
	kinds := strings.Join(current.contextPresentation().lines, "\n")
	if kinds != "Personal" ||
		strings.Contains(kinds, "1.") ||
		strings.Contains(kinds, "Step") {
		t.Fatalf("kind presentation = %q", kinds)
	}
	updated, command := current.Update(keyCode(tea.KeyEnter))
	current = updated.(model)
	if command == nil || current.setupFlow != setupFlowStarting ||
		coordinator.starts != 0 {
		t.Fatalf("Personal selection did not start authorization: %#v", current)
	}
	if got := current.contextPresentation().lines; len(got) < 1 ||
		got[0] != "Authorizing: Google Gemini · Personal" {
		t.Fatalf("Personal authorization context = %#v", got)
	}
	message := command().(setupStartedMessage)
	if coordinator.starts != 1 ||
		coordinator.request.Kind != "personal" ||
		message.session != nil {
		t.Fatalf(
			"Personal request = %#v starts=%d",
			coordinator.request,
			coordinator.starts,
		)
	}

}

func TestUnboundSetupFailsClosedWithoutStartingSession(t *testing.T) {
	coordinator := &setupCoordinatorStub{
		providers: setupProviders(),
		available: false,
	}
	current := setupModel(coordinator)
	current = updateModel(t, current, keyCode(tea.KeyEnter))
	current = updateModel(t, current, keyCode(tea.KeyEnter))
	updated, command := current.Update(keyCode(tea.KeyEnter))
	current = updated.(model)
	if command != nil || coordinator.starts != 0 ||
		current.setupFlow != setupFlowResult ||
		current.setupPendingOutcome != AccountSetupBuildUnavailable ||
		strings.Join(current.contextPresentation().lines, "\n") !=
			"This build cannot authorize accounts." {
		t.Fatalf("unbound setup = %#v starts=%d", current, coordinator.starts)
	}
	rendered := strings.Join(current.contextPresentation().lines, "\n")
	for _, forbidden := range []string{
		"profile",
		"binding",
		"compatibility",
		"/private/",
		"internal",
		"error",
		"SENTINEL",
	} {
		if strings.Contains(strings.ToLower(rendered), strings.ToLower(forbidden)) {
			t.Fatalf("unbound setup leaked %q: %q", forbidden, rendered)
		}
	}
}

func TestReauthenticateStartsSameSetupSessionDirectly(t *testing.T) {
	for _, test := range []struct {
		name        string
		label       string
		wantContext string
	}{
		{
			name:        "display label",
			label:       "Work Account",
			wantContext: "Authorizing: Google Gemini · Personal · Work Account",
		},
		{
			name:        "account ID fallback",
			wantContext: "Authorizing: Google Gemini · Personal · account-existing",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			session := &setupSessionStub{}
			coordinator := &setupCoordinatorStub{
				providers: setupProviders(),
				available: true,
				session:   session,
			}
			coordinator.providers[0].Kinds[0].ConnectionInfo = connectionInfoFixture(t)
			row := testAccountRow(
				"account-existing",
				"google-gemini",
				"personal",
				true,
			)
			row.DisplayLabel = test.label
			current := accountDetailModel(row, &headerAccountActionsStub{})
			current.header.AccountSetup = coordinator
			current = updateModel(t, current, keyText("s"))
			current = updateModel(t, current, keyText("s"))
			if current.accountActionSelection != 2 {
				t.Fatalf(
					"Sign In Again selection = %d",
					current.accountActionSelection,
				)
			}
			updated, command := current.Update(keyCode(tea.KeyEnter))
			current = updated.(model)
			if command == nil || current.setupFlow != setupFlowStarting ||
				coordinator.starts != 0 {
				t.Fatalf("Sign In Again did not start setup: %#v", current)
			}
			if got := current.contextPresentation().lines; len(got) < 1 ||
				got[0] != test.wantContext {
				t.Fatalf("Sign In Again authorization context = %#v", got)
			}
			message := command().(setupStartedMessage)
			if coordinator.starts != 1 ||
				coordinator.request.AccountID != "account-existing" ||
				coordinator.request.ProviderID != "google-gemini" ||
				coordinator.request.Kind != "personal" ||
				message.session != session {
				t.Fatalf(
					"Sign In Again request = %#v starts=%d",
					coordinator.request,
					coordinator.starts,
				)
			}
		})
	}
}

func TestAddAccountEscapeBeforeAuthorizationStartsNoSession(t *testing.T) {
	tests := []struct {
		name  string
		reach func(*testing.T, model) model
	}{
		{
			name: "provider",
			reach: func(t *testing.T, current model) model {
				return updateModel(t, current, keyCode(tea.KeyEnter))
			},
		},
		{
			name: "kind",
			reach: func(t *testing.T, current model) model {
				current = updateModel(t, current, keyCode(tea.KeyEnter))
				return updateModel(t, current, keyCode(tea.KeyEnter))
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			coordinator := &setupCoordinatorStub{
				providers: setupProviders(),
				available: true,
			}
			current := test.reach(t, setupModel(coordinator))
			updated, command := current.Update(keyCode(tea.KeyEscape))
			current = updated.(model)
			if rootReturnCommand(t, command).request != current.rootOverviewRequest || coordinator.starts != 0 ||
				current.setupFlow != setupFlowNone ||
				current.screen != screenRoot {
				t.Fatalf(
					"Esc state=%#v starts=%d command=%v",
					current,
					coordinator.starts,
					command,
				)
			}
		})
	}
}

func TestReauthenticateEscapeBeforeAuthorizationStartsNoUseCase(t *testing.T) {
	coordinator := &setupCoordinatorStub{
		providers: setupProviders(),
		available: true,
	}
	executor := &headerAccountActionsStub{}
	current := accountDetailModel(
		testAccountRow(
			"account-existing",
			"google-gemini",
			"personal",
			true,
		),
		executor,
	)
	current.header.AccountSetup = coordinator
	current = updateModel(t, current, keyText("s"))
	current = updateModel(t, current, keyText("s"))
	updated, command := current.Update(keyCode(tea.KeyEscape))
	current = updated.(model)
	if rootReturnCommand(t, command).request != current.rootOverviewRequest || coordinator.starts != 0 ||
		executor.calls != 0 || current.screen != screenRoot {
		t.Fatalf(
			"Esc state=%#v setup=%d account=%d command=%v",
			current,
			coordinator.starts,
			executor.calls,
			command,
		)
	}
}

func TestSetupEscapeCancelsJoinsAndReturnsToMainMenu(t *testing.T) {
	session := &setupSessionStub{}
	current := setupModel(&setupCoordinatorStub{
		providers: setupProviders(),
		available: true,
		session:   session,
	})
	current.setupFlow = setupFlowInput
	current.setupSession = session
	current.setupInput = []byte("SENTINEL_ESCAPE")
	updated, command := current.Update(keyCode(tea.KeyEscape))
	current = updated.(model)
	if command == nil || session.cancelCalls != 1 ||
		current.setupInput != nil {
		t.Fatalf("Esc cancellation = %#v calls=%d", current, session.cancelCalls)
	}
	message := command().(setupJoinedMessage)
	updated, quit := current.Update(message)
	current = updated.(model)
	if rootReturnCommand(t, quit).request != current.rootOverviewRequest || session.joinCalls != 1 ||
		current.setupFlow != setupFlowNone ||
		current.screen != screenRoot || current.selection != 0 {
		t.Fatalf(
			"Esc join: screen=%d selection=%d flow=%d calls=%d quit=%v",
			current.screen,
			current.selection,
			current.setupFlow,
			session.joinCalls,
			quit,
		)
	}
}

func TestSetupSuccessReloadsAccountList(t *testing.T) {
	reader := &headerAccountsStub{rows: []AccountRow{
		testAccountRow("account-added", "google-gemini", "personal", true),
	}}
	session := &setupSessionStub{}
	current := setupModel(&setupCoordinatorStub{
		providers: setupProviders(),
		available: true,
		session:   session,
	})
	current.header.Accounts = reader
	current.setupFlow = setupFlowJoining
	current.setupSession = session
	updated, command := current.Update(setupJoinedMessage{
		outcome:   AccountSetupSucceeded,
		completed: true,
	})
	current = updated.(model)
	if command == nil || current.screen != screenAccountsList ||
		current.accounts.state != accountsLoading {
		t.Fatalf("success reload start = %#v", current)
	}
	if batch, ok := command().(tea.BatchMsg); ok {
		for _, cmd := range batch {
			if cmd != nil {
				current = updateModel(t, current, cmd())
			}
		}
	} else {
		current = updateModel(t, current, command().(accountsMessage))
	}
	if reader.calls != 1 || current.accounts.state != accountsReady ||
		len(current.accounts.rows) != 1 ||
		current.accounts.rows[0].AccountID != "account-added" {
		t.Fatalf("success reload = %#v calls=%d", current, reader.calls)
	}
}

func TestSetupReadinessWarningRemainsVisibleWithRetry(t *testing.T) {
	session := &setupSessionStub{}
	current := setupModel(&setupCoordinatorStub{
		providers: setupProviders(),
		available: true,
		session:   session,
	})
	current.setupFlow = setupFlowJoining
	current.setupSession = session
	current.setupOutcomeFacts = []string{
		"authorization_succeeded account-warning",
		"account_persisted account-warning",
		"models_not_ready account-warning",
		`retry_models command="w8ro models refresh --account account-warning"`,
	}
	updated, command := current.Update(setupJoinedMessage{
		outcome:   AccountSetupSucceeded,
		completed: true,
	})
	current = updated.(model)
	if current.setupFlow != setupFlowResult ||
		current.screen == screenAccountsList {
		t.Fatalf("readiness warning was hidden: %#v", current)
	}
	message, ok := singleCommandMessage[tea.Msg](t, command).(availabilityFactMessage)
	if !ok || message.request != current.availabilityRequest {
		t.Fatalf("readiness warning scheduled an unexpected command: %T", message)
	}
	presentation := current.contextPresentation()
	if !reflect.DeepEqual(presentation.lines, current.setupOutcomeFacts) {
		t.Fatalf("warning presentation = %#v", presentation.lines)
	}
}

func TestAuthorizationPresentationAndNoEchoInputNeverRenderSecret(t *testing.T) {
	const sentinel = "SENTINEL_NO_ECHO_q?"
	session := &setupSessionStub{}
	current := setupModel(&setupCoordinatorStub{
		providers: setupProviders(),
		available: true,
		session:   session,
	})
	current.setupFlow = setupFlowStarting
	current.setupAuthorizationContext =
		"Authorizing: Google Gemini · Personal"
	current.setupSession = session
	updated, _ := current.Update(setupEventMessage{event: AccountSetupEvent{
		Kind: AccountSetupPresentation,
		Text: "https://example.invalid/authorize?state=ephemeral",
	}})
	current = updated.(model)
	presentation := current.contextPresentation().lines
	if len(presentation) != 2 ||
		presentation[0] != "Authorizing: Google Gemini · Personal" ||
		!strings.Contains(presentation[1], "OAuth URL: ") ||
		!strings.Contains(presentation[1], "https://example.invalid/authorize?state=ephemeral") {
		t.Fatalf("authorization presentation = %#v", presentation)
	}
	current = updateModel(t, current, setupEventMessage{event: AccountSetupEvent{
		Kind:         AccountSetupInput,
		Text:         "Paste the authorization code or link.",
		MaximumBytes: len(sentinel),
		NoEcho:       true,
	}})
	inputPresentation := current.contextPresentation().lines
	if len(inputPresentation) < 4 ||
		!strings.Contains(inputPresentation[1], "OAuth URL: ") ||
		inputPresentation[3] != "Authorization code or link..." {
		t.Fatalf("initial input presentation = %#v", inputPresentation)
	}
	for _, character := range sentinel {
		current = updateModel(t, current, keyText(string(character)))
		if strings.Contains(current.View().Content, sentinel) {
			t.Fatalf("no-echo input rendered: %q", current.View().Content)
		}
	}
	if len(current.setupInput) != len(sentinel) {
		t.Fatalf("bounded input length = %d", len(current.setupInput))
	}
	current = updateModel(t, current, keyText("X"))
	if len(current.setupInput) != len(sentinel) {
		t.Fatalf("oversize input was accepted: %d", len(current.setupInput))
	}
	backing := current.setupInput
	current = updateModel(t, current, keyCode(tea.KeyBackspace))
	if backing[len(backing)-1] != 0 {
		t.Fatal("backspace did not clear removed byte")
	}
	current = updateModel(t, current, keyText("?"))
	if len(current.setupInput) != len(sentinel) {
		t.Fatal("printable ? did not remain hidden input")
	}
	updated, command := current.Update(keyCode(tea.KeyEnter))
	current = updated.(model)
	if command == nil || current.setupInput != nil {
		t.Fatal("submit did not transfer input ownership")
	}
	_ = command().(setupEventMessage)
	for index, value := range session.submitted {
		if value != 0 {
			t.Fatalf("submitted byte %d was not cleared", index)
		}
	}
}

func TestSetupCancellationJoinsAndStubbornWorkerCannotLockTUI(t *testing.T) {
	for _, test := range []struct {
		name     string
		stubborn bool
	}{
		{name: "joined"},
		{name: "bounded", stubborn: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				session := &setupSessionStub{stubborn: test.stubborn}
				current := setupModel(&setupCoordinatorStub{
					providers: setupProviders(),
					available: true,
					session:   session,
				})
				current.setupFlow = setupFlowInput
				current.setupSession = session
				current.setupInput = []byte("SENTINEL_CANCEL")
				started := time.Now()
				updated, command := current.Update(keyText("ctrl+c"))
				current = updated.(model)
				if command == nil || session.cancelCalls != 1 ||
					current.setupInput != nil {
					t.Fatalf(
						"cancel state=%#v cancel=%d",
						current,
						session.cancelCalls,
					)
				}
				message := command().(setupJoinedMessage)
				elapsed := time.Since(started)
				if test.stubborn {
					if elapsed != accountSetupJoinTimeout || message.completed {
						t.Fatalf("stubborn join elapsed=%v completed=%t, want %v/false", elapsed, message.completed, accountSetupJoinTimeout)
					}
				} else if elapsed != 0 || !message.completed {
					t.Fatalf("clean join elapsed=%v completed=%t, want 0/true", elapsed, message.completed)
				}
				updated, quit := current.Update(message)
				_ = updated.(model)
				if session.joinCalls != 1 || quit == nil {
					t.Fatalf(
						"join/quit = %d/%v message=%#v",
						session.joinCalls,
						quit,
						message,
					)
				}
			})
		})
	}
}

func TestUndeliveredNoEchoInputIsCleared(t *testing.T) {
	input := []byte("SENTINEL_UNDELIVERED")
	message := submitAccountSetupInput(nil, input)().(setupEventMessage)
	if message.event.Outcome != AccountSetupUnavailable {
		t.Fatalf("undelivered result = %#v", message)
	}
	for index, value := range input {
		if value != 0 {
			t.Fatalf("undelivered byte %d was not cleared", index)
		}
	}
}

func TestAccountSetupSizeMatrixIsBounded(t *testing.T) {
	for _, size := range [][2]int{
		{120, 36}, {96, 28}, {72, 20}, {54, 14}, {40, 12},
	} {
		for _, profile := range []byte{0, 2, 1} {
			for _, test := range []struct {
				flow        setupFlowState
				contextLine string
			}{
				{flow: setupFlowProvider},
				{flow: setupFlowKind},
				{
					flow:        setupFlowStarting,
					contextLine: "Authorizing: Google Gemini · Personal",
				},
				{
					flow:        setupFlowPresentation,
					contextLine: "Authorizing: Google Gemini · Personal",
				},
				{
					flow:        setupFlowInput,
					contextLine: "Authorizing: Google Gemini · Personal",
				},
				{flow: setupFlowResult},
				{
					flow:        setupFlowStarting,
					contextLine: "Authorizing: Google Gemini · Personal · account-existing",
				},
				{
					flow:        setupFlowPresentation,
					contextLine: "Authorizing: Google Gemini · Personal · account-existing",
				},
				{
					flow:        setupFlowInput,
					contextLine: "Authorizing: Google Gemini · Personal · account-existing",
				},
			} {
				current := setupModel(&setupCoordinatorStub{
					providers: setupProviders(),
					available: true,
				})
				current = updateModel(t, current, colorProfileMessage(t, profile))
				current.recalculateLayout(size[0], size[1])
				current.setupFlow = test.flow
				current.setupAuthorizationContext = test.contextLine
				current.setupPresentationText =
					"https://example.invalid/authorize"
				current.setupInputPrompt =
					"Paste the authorization code or link."
				current.setupPendingOutcome = AccountSetupUnavailable
				current.contextOffset = 4
				current = current.normalized()
				assertRenderBounds(
					t,
					current.View().Content,
					size[0],
					size[1],
				)
				if current.layout.Mode != layoutTooSmall &&
					test.flow != setupFlowInput {
					help := updateModel(t, current, keyText("?"))
					assertRenderBounds(
						t,
						help.View().Content,
						size[0],
						size[1],
					)
				}
			}
		}
	}
}

func TestOAuthURLClipboardCopyExactAndNoEchoMasking(t *testing.T) {
	const exactURL = "https://accounts.google.com/o/oauth2/v2/auth?client_id=sentinel.apps.googleusercontent.com&redirect_uri=http%3A%2F%2Flocalhost%3A8085&response_type=code&scope=openid&state=sentinel_state"
	var writtenURL string
	session := &setupSessionStub{}
	current := setupModel(&setupCoordinatorStub{
		providers: setupProviders(),
		available: true,
		session:   session,
	})
	current.header.ClipboardWriter = func(ctx context.Context, text string) error {
		writtenURL = text
		return nil
	}
	current.setupFlow = setupFlowStarting
	current.setupAuthorizationContext = "Authorizing: Google Gemini · Personal"
	current.setupSession = session

	// Receive presentation event with OAuth URL
	updated, _ := current.Update(setupEventMessage{event: AccountSetupEvent{
		Kind: AccountSetupPresentation,
		Text: exactURL,
	}})
	current = updated.(model)

	// Verify c returns a clipboard command and sets pending state with zero copying notice
	updatedModel, cmd := current.Update(keyText("c"))
	current = updatedModel.(model)
	if cmd == nil {
		t.Fatal("c in setupFlowPresentation did not return a clipboard command")
	}
	if !current.setupClipboardPending {
		t.Fatal("expected pending flag on c")
	}
	if current.setupClipboardNotice != "" {
		t.Fatalf("expected empty copying notice during pending, got %q", current.setupClipboardNotice)
	}

	// Executing cmd writes exactURL to writer and returns success result message
	msg := cmd()
	if resultMsg, ok := msg.(setupClipboardResultMessage); !ok || !resultMsg.success {
		t.Fatalf("unexpected message from clipboard command: %#v", msg)
	}
	if writtenURL != exactURL {
		t.Fatalf("written URL = %q, want exact %q", writtenURL, exactURL)
	}

	// Applying result message updates notice to exact "url copied" and returns scheduled dismiss command
	updatedSuccess, dismissCmd := current.Update(msg)
	current = updatedSuccess.(model)
	if dismissCmd == nil {
		t.Fatal("expected scheduled dismiss command on success")
	}
	if current.setupClipboardNotice != "url copied" {
		t.Fatalf("expected copied notice 'url copied', got %q", current.setupClipboardNotice)
	}
	if current.setupClipboardPending {
		t.Fatal("pending flag not cleared after result")
	}

	// Move to input flow
	current = updateModel(t, current, setupEventMessage{event: AccountSetupEvent{
		Kind:         AccountSetupInput,
		Text:         "Paste the authorization code or link.",
		MaximumBytes: 1024,
		NoEcho:       true,
	}})

	// Verify OAuth URL is in context presentation lines, and clipboard notice is retained on model and rendered in rail
	lines := current.contextPresentation().lines
	var foundURL bool
	for _, line := range lines {
		if strings.Contains(line, "OAuth URL:") {
			foundURL = true
		}
		if strings.Contains(line, "url copied") {
			t.Fatalf("success notice 'url copied' must not be in context lines: %#v", lines)
		}
	}
	if !foundURL {
		t.Fatalf("OAuth URL not found in input presentation lines: %#v", lines)
	}
	if current.setupClipboardNotice != "url copied" {
		t.Fatalf("expected setupClipboardNotice to remain 'url copied', got %q", current.setupClipboardNotice)
	}

	// Bare c in setupFlowInput copies the OAuth URL without entering literal 'c'.
	writtenURL = ""
	copyModel, inputCmd := current.Update(keyText("c"))
	current = copyModel.(model)
	if inputCmd == nil {
		t.Fatal("c in setupFlowInput did not return a clipboard command")
	}
	if !current.setupClipboardPending || current.setupClipboardNotice != "" {
		t.Fatalf("c in setupFlowInput state = (pending=%t, notice=%q), want (true, empty)", current.setupClipboardPending, current.setupClipboardNotice)
	}
	if len(current.setupInput) != 0 {
		t.Fatalf("c in setupFlowInput mutated input buffer: %q", string(current.setupInput))
	}
	inputMsg := inputCmd()
	if resultMsg, ok := inputMsg.(setupClipboardResultMessage); !ok || !resultMsg.success {
		t.Fatalf("unexpected message from input clipboard command: %#v", inputMsg)
	}
	if writtenURL != exactURL {
		t.Fatalf("input written URL = %q, want exact %q", writtenURL, exactURL)
	}
	updatedInputSuccess, inputDismissCmd := current.Update(inputMsg)
	current = updatedInputSuccess.(model)
	if inputDismissCmd == nil || current.setupClipboardPending || current.setupClipboardNotice != "url copied" {
		t.Fatalf("input clipboard success = (cmd=%v, pending=%t, notice=%q), want (non-nil, false, %q)", inputDismissCmd != nil, current.setupClipboardPending, current.setupClipboardNotice, "url copied")
	}

	// Paste is data even when it contains the copy shortcut.
	const sentinelInput = "my_custom_code_123"
	current = updateModel(t, current, tea.PasteMsg{Content: sentinelInput})
	if string(current.setupInput) != sentinelInput {
		t.Fatalf("typed input = %q, expected %q", string(current.setupInput), sentinelInput)
	}

	// Verify masked line is rendered without plaintext
	view := current.View().Content
	if strings.Contains(view, sentinelInput) {
		t.Fatalf("plaintext input found in view: %q", view)
	}
	expectedIndicator := fmt.Sprintf("%d characters", len(sentinelInput))
	if !strings.Contains(view, expectedIndicator) {
		t.Fatalf("expected character count indicator %q in view: %q", expectedIndicator, view)
	}

	// Verify responsive layout bounds across all required sizes
	sizes := [][2]int{
		{120, 36},
		{96, 28},
		{72, 20},
		{54, 14},
		{40, 12},
	}
	for _, size := range sizes {
		current.recalculateLayout(size[0], size[1])
		assertRenderBounds(t, current.View().Content, size[0], size[1])
	}
}

func TestOAuthURLClipboardContextHasBoundedDeadlineAndTimeoutPath(t *testing.T) {
	const exactURL = "https://accounts.google.com/o/oauth2/v2/auth?client_id=sentinel.apps.googleusercontent.com"
	var (
		receivedCtxDeadline    time.Time
		receivedCtxHasDeadline bool
	)
	session := &setupSessionStub{}
	current := setupModel(&setupCoordinatorStub{
		providers: setupProviders(),
		available: true,
		session:   session,
	})
	current.header.ClipboardWriter = func(ctx context.Context, text string) error {
		deadline, ok := ctx.Deadline()
		receivedCtxHasDeadline = ok
		receivedCtxDeadline = deadline
		// Return timeout error immediately without wall-clock sleep
		return context.DeadlineExceeded
	}
	current.setupFlow = setupFlowStarting
	current.setupAuthorizationContext = "Authorizing: Google Gemini · Personal"
	current.setupSession = session

	// Presentation
	updated, _ := current.Update(setupEventMessage{event: AccountSetupEvent{
		Kind: AccountSetupPresentation,
		Text: exactURL,
	}})
	current = updated.(model)

	start := time.Now()
	// c
	updatedModel, cmd := current.Update(keyText("c"))
	current = updatedModel.(model)
	if cmd == nil {
		t.Fatal("expected command from c")
	}

	msg := cmd()
	if !receivedCtxHasDeadline {
		t.Fatal("ClipboardWriter was passed a context without deadline")
	}
	remaining := time.Until(receivedCtxDeadline)
	if remaining <= 0 || remaining > accountSetupClipboardTimeout+100*time.Millisecond {
		t.Fatalf("unexpected context deadline duration: %v, expected <= %v", remaining, accountSetupClipboardTimeout)
	}
	if elapsed := time.Since(start); elapsed >= time.Second {
		t.Fatalf("test blocked for too long (%v); must not sleep wall-clock", elapsed)
	}

	// Result message from timeout failure
	resultMsg, ok := msg.(setupClipboardResultMessage)
	if !ok || resultMsg.success {
		t.Fatalf("expected failed result message on timeout, got %#v", msg)
	}

	// Process failure result -> produces fallback notice and tea.SetClipboard command
	updatedFailModel, fallbackCmd := current.Update(msg)
	current = updatedFailModel.(model)
	if fallbackCmd == nil {
		t.Fatal("expected OSC 52 fallback command on timeout failure")
	}
	fallbackPayload := reflect.ValueOf(programExitFilter(programCleanupTargets{clipboard: current.clipboard})(current, fallbackCmd())).String()
	if fallbackPayload != exactURL {
		t.Fatalf("fallback payload = %q, want %q", fallbackPayload, exactURL)
	}
	if current.setupClipboardNotice != clipboardFallbackNotice {
		t.Fatalf("expected fallback notice, got %q", current.setupClipboardNotice)
	}
}

func TestOAuthURLClipboardRealCommandStaleResultRejection(t *testing.T) {
	const exactURL1 = "https://accounts.google.com/o/oauth2/v2/auth?client_id=session1.apps.googleusercontent.com"
	const exactURL2 = "https://accounts.google.com/o/oauth2/v2/auth?client_id=session2.apps.googleusercontent.com"

	writerCalls := 0
	session := &setupSessionStub{}
	current := setupModel(&setupCoordinatorStub{
		providers: setupProviders(),
		available: true,
		session:   session,
	})
	current.header.ClipboardWriter = func(ctx context.Context, text string) error {
		writerCalls++
		return nil
	}
	current.setupFlow = setupFlowStarting
	current.setupSession = session

	// Session 1 Presentation
	updated, _ := current.Update(setupEventMessage{event: AccountSetupEvent{
		Kind: AccountSetupPresentation,
		Text: exactURL1,
	}})
	current = updated.(model)

	// User triggers c on Session 1
	updatedModel, cmd1 := current.Update(keyText("c"))
	current = updatedModel.(model)
	if cmd1 == nil {
		t.Fatal("expected command from c")
	}

	// Deduplication check: duplicate c while pending is a no-op
	updatedDup, cmdDup := current.Update(keyText("c"))
	current = updatedDup.(model)
	if cmdDup != nil {
		t.Fatal("duplicate c while pending produced non-nil command")
	}

	// Execute cmd1 to get real setupClipboardResultMessage for Session 1
	realMsg1 := cmd1()
	result1, ok := realMsg1.(setupClipboardResultMessage)
	if !ok || !result1.success {
		t.Fatalf("expected success result from real cmd1, got %#v", realMsg1)
	}

	// Scenario A: New presentation event with URL 2 arrives before realMsg1 is delivered
	updatedNewURL, _ := current.Update(setupEventMessage{event: AccountSetupEvent{
		Kind: AccountSetupPresentation,
		Text: exactURL2,
	}})
	current = updatedNewURL.(model)
	if current.setupOAuthURL != exactURL2 {
		t.Fatalf("expected new URL %q, got %q", exactURL2, current.setupOAuthURL)
	}
	if current.setupClipboardPending {
		t.Fatal("new URL did not clear clipboard pending")
	}
	if current.setupClipboardNotice != "" {
		t.Fatalf("new URL did not clear clipboard notice, got %q", current.setupClipboardNotice)
	}

	// Delivering delayed realMsg1 from previous URL must produce zero state mutation
	updatedLateMsg, lateCmd := current.Update(realMsg1)
	current = updatedLateMsg.(model)
	if lateCmd != nil {
		t.Fatalf("late message produced unexpected command: %#v", lateCmd)
	}
	if current.setupClipboardNotice != "" {
		t.Fatalf("late message altered notice: %q", current.setupClipboardNotice)
	}
	if current.setupClipboardPending {
		t.Fatal("late message altered pending flag")
	}

	// Scenario B: User triggers c on Session 2 -> get cmd2
	updatedModel2, cmd2 := current.Update(keyText("c"))
	current = updatedModel2.(model)
	if cmd2 == nil {
		t.Fatal("expected command on Session 2 c")
	}
	realMsg2 := cmd2()

	// User cancels / resets setup before realMsg2 is delivered
	current = current.resetAccountSetup()
	if current.setupClipboardPending {
		t.Fatal("reset did not clear pending")
	}

	// Delivering delayed realMsg2 after reset must produce zero state mutation
	updatedResetLate, resetLateCmd := current.Update(realMsg2)
	current = updatedResetLate.(model)
	if resetLateCmd != nil {
		t.Fatalf("late msg after reset produced command: %#v", resetLateCmd)
	}
	if current.setupClipboardNotice != "" {
		t.Fatalf("late msg after reset set notice: %q", current.setupClipboardNotice)
	}

	// Scenario C: User triggers c on Session 3 -> get cmd3, then cancels via Esc (active session -> setupFlowJoining)
	current.setupFlow = setupFlowStarting
	current.setupSession = session
	updatedSession3, _ := current.Update(setupEventMessage{event: AccountSetupEvent{
		Kind: AccountSetupPresentation,
		Text: exactURL1,
	}})
	current = updatedSession3.(model)
	updatedModel3, cmd3 := current.Update(keyText("c"))
	current = updatedModel3.(model)
	if cmd3 == nil {
		t.Fatal("expected command on Session 3 c")
	}
	realMsg3 := cmd3()

	// Cancel via Esc
	updatedEsc, _ := current.Update(keyCode(tea.KeyEsc))
	current = updatedEsc.(model)
	if current.setupFlow != setupFlowJoining {
		t.Fatalf("expected flow setupFlowJoining on Esc cancel, got %v", current.setupFlow)
	}
	if current.setupClipboardPending {
		t.Fatal("Esc cancel did not clear pending flag")
	}
	if current.setupClipboardNotice != "" {
		t.Fatalf("Esc cancel did not clear clipboard notice: %q", current.setupClipboardNotice)
	}

	// Delivering delayed realMsg3 during or after cancel must produce zero command and zero notice
	updatedEscLate, escLateCmd := current.Update(realMsg3)
	current = updatedEscLate.(model)
	if escLateCmd != nil {
		t.Fatalf("late msg after Esc cancel produced command: %#v", escLateCmd)
	}
	if current.setupClipboardNotice != "" {
		t.Fatalf("late msg after Esc cancel set notice: %q", current.setupClipboardNotice)
	}

	// Delivering delayed failure realMsg3 must also produce zero fallback command
	failMsg3 := setupClipboardResultMessage{requestID: realMsg3.(setupClipboardResultMessage).requestID, success: false}
	updatedEscFailLate, escFailLateCmd := current.Update(failMsg3)
	current = updatedEscFailLate.(model)
	if escFailLateCmd != nil {
		t.Fatalf("late failure msg after Esc cancel produced fallback command: %#v", escFailLateCmd)
	}
	if current.setupClipboardNotice != "" {
		t.Fatalf("late failure msg after Esc cancel set notice: %q", current.setupClipboardNotice)
	}

	// Scenario D: User triggers c on Session 4 -> get cmd4, then cancels via ctrl+c (active session -> setupFlowJoining)
	current.setupFlow = setupFlowStarting
	current.setupSession = session
	updatedSession4, _ := current.Update(setupEventMessage{event: AccountSetupEvent{
		Kind: AccountSetupPresentation,
		Text: exactURL2,
	}})
	current = updatedSession4.(model)
	updatedModel4, cmd4 := current.Update(keyText("c"))
	current = updatedModel4.(model)
	if cmd4 == nil {
		t.Fatal("expected command on Session 4 c")
	}
	realMsg4 := cmd4()

	// Cancel via ctrl+c
	updatedCtrlC, _ := current.Update(keyText("ctrl+c"))
	current = updatedCtrlC.(model)
	if current.setupFlow != setupFlowJoining {
		t.Fatalf("expected flow setupFlowJoining on ctrl+c cancel, got %v", current.setupFlow)
	}
	if current.setupClipboardPending {
		t.Fatal("ctrl+c cancel did not clear pending flag")
	}
	if current.setupClipboardNotice != "" {
		t.Fatalf("ctrl+c cancel did not clear clipboard notice: %q", current.setupClipboardNotice)
	}

	// Delivering delayed realMsg4 must produce zero command and zero notice
	updatedCtrlCLate, ctrlCLateCmd := current.Update(realMsg4)
	current = updatedCtrlCLate.(model)
	if ctrlCLateCmd != nil {
		t.Fatalf("late msg after ctrl+c cancel produced command: %#v", ctrlCLateCmd)
	}
	if current.setupClipboardNotice != "" {
		t.Fatalf("late msg after ctrl+c cancel set notice: %q", current.setupClipboardNotice)
	}
}

func TestOAuthURLClipboardFeedbackRailAndContextSeparation(t *testing.T) {
	const exactURL = "https://accounts.google.com/o/oauth2/v2/auth?client_id=sentinel.apps.googleusercontent.com"

	tests := []struct {
		name          string
		flow          setupFlowState
		notice        string
		expectSuccess bool
	}{
		{
			name:          "Presentation_Success",
			flow:          setupFlowPresentation,
			notice:        "url copied",
			expectSuccess: true,
		},
		{
			name:          "Presentation_Failure",
			flow:          setupFlowPresentation,
			notice:        clipboardFallbackNotice,
			expectSuccess: false,
		},
		{
			name:          "Input_Success",
			flow:          setupFlowInput,
			notice:        "url copied",
			expectSuccess: true,
		},
		{
			name:          "Input_Failure",
			flow:          setupFlowInput,
			notice:        clipboardFallbackNotice,
			expectSuccess: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			session := &setupSessionStub{}
			current := setupModel(&setupCoordinatorStub{
				providers: setupProviders(),
				available: true,
				session:   session,
			})
			current.setupFlow = tt.flow
			current.recalculateLayout(96, 28)
			current.setupOAuthURL = exactURL
			current.setupClipboardNotice = tt.notice

			presentation := current.contextPresentation()
			var foundInContext = false
			for _, line := range presentation.lines {
				if strings.Contains(line, tt.notice) {
					foundInContext = true
					break
				}
			}

			if tt.expectSuccess {
				if foundInContext {
					t.Fatalf("success notice %q must NOT be in context lines: %#v", tt.notice, presentation.lines)
				}
			} else {
				if !foundInContext {
					t.Fatalf("failure notice %q MUST be in context lines: %#v", tt.notice, presentation.lines)
				}
			}

			// 1. Color Profile (Dark & Light)
			for _, bg := range []color.Color{color.Black, color.White} {
				updated, _ := current.Update(tea.BackgroundColorMsg{Color: bg})
				m := updated.(model)
				m.colorEnabled = true
				m.plainTextFallback = false
				m.refreshStyles()
				m.recalculateLayout(96, 28)
				view := m.View().Content

				viewLines := strings.Split(view, "\n")
				// Rail is immediately above footer (second to last line)
				if len(viewLines) < 2 {
					t.Fatalf("view too short: %d lines", len(viewLines))
				}
				railLine := viewLines[len(viewLines)-2]

				if strings.Contains(railLine, "●") {
					t.Fatalf("rail line must not contain bullet indicator: %q", railLine)
				}

				if tt.expectSuccess {
					expectedSegment := m.styles.segment(m.styles.toastPill, " url copied ")
					if !strings.Contains(railLine, expectedSegment) {
						t.Fatalf("rail line missing styled toastPill success segment: want %q in %q", expectedSegment, railLine)
					}
				} else {
					if strings.TrimSpace(railLine) != "" {
						t.Fatalf("rail line must be empty for failure notice, got: %q", railLine)
					}
					expectedSegment := m.styles.segment(m.styles.contextText, tt.notice)
					if !strings.Contains(view, expectedSegment) {
						t.Fatalf("context pane missing plain failure notice: want %q in %q", expectedSegment, view)
					}
				}
			}

			// 2. NoTTY / No-Color Profile
			for _, profile := range []struct {
				name              string
				colorEnabled      bool
				plainTextFallback bool
			}{
				{name: "PlainTextFallback", colorEnabled: false, plainTextFallback: true},
				{name: "ColorDisabled", colorEnabled: false, plainTextFallback: false},
			} {
				current.colorEnabled = profile.colorEnabled
				current.plainTextFallback = profile.plainTextFallback
				current.refreshStyles()
				current.recalculateLayout(96, 28)
				noTTYView := current.View().Content
				noTTYLines := strings.Split(noTTYView, "\n")
				noTTYRail := noTTYLines[len(noTTYLines)-2]

				if strings.Contains(noTTYRail, "●") {
					t.Fatalf("%s rail line must not contain bullet indicator: %q", profile.name, noTTYRail)
				}
				if strings.Contains(noTTYRail, "\x1b") {
					t.Fatalf("%s rail line must not contain ANSI escape codes: %q", profile.name, noTTYRail)
				}

				if tt.expectSuccess {
					if !strings.Contains(noTTYRail, "url copied") {
						t.Fatalf("%s rail missing text 'url copied': %q", profile.name, noTTYRail)
					}
					// Verify plain centered text does not have extra pill padding in NoTTY
					plainStripped := strings.TrimSpace(noTTYRail)
					if plainStripped != "url copied" {
						t.Fatalf("%s trimmed rail text = %q, want 'url copied'", profile.name, plainStripped)
					}
				} else {
					if strings.TrimSpace(noTTYRail) != "" {
						t.Fatalf("%s rail must be blank for failure notice: %q", profile.name, noTTYRail)
					}
					if !strings.Contains(noTTYView, tt.notice) {
						t.Fatalf("%s view missing failure notice %q", profile.name, tt.notice)
					}
				}
			}

			// 3. Responsive Geometry & Visual Centering across all required usable sizes
			for _, size := range [][2]int{{120, 36}, {96, 28}, {72, 20}, {54, 14}} {
				current.colorEnabled = true
				current.plainTextFallback = false
				current.refreshStyles()
				current.recalculateLayout(size[0], size[1])
				rendered := current.View().Content
				assertRenderBounds(t, rendered, size[0], size[1])

				viewLines := strings.Split(rendered, "\n")
				if len(viewLines) != size[1] {
					t.Fatalf("size %dx%d: expected exact %d lines, got %d", size[0], size[1], size[1], len(viewLines))
				}

				// Rail line is immediately above footer (footer adjacency)
				railLine := viewLines[len(viewLines)-2]
				if lipgloss.Width(railLine) != size[0] {
					t.Fatalf("size %dx%d: rail line width = %d, want %d", size[0], size[1], lipgloss.Width(railLine), size[0])
				}

				if tt.expectSuccess {
					plainRail := stripRenderStyles(railLine)
					trimmedLeft := strings.TrimLeft(plainRail, " ")
					leftSpaces := len(plainRail) - len(trimmedLeft)
					trimmedRight := strings.TrimRight(plainRail, " ")
					rightSpaces := len(plainRail) - len(trimmedRight)
					paddingDiff := leftSpaces - rightSpaces
					if paddingDiff < -1 || paddingDiff > 1 {
						t.Fatalf("size %dx%d: visual centering padding diff = %d (want <= 1), left=%d, right=%d",
							size[0], size[1], paddingDiff, leftSpaces, rightSpaces)
					}
					if leftSpaces+len("url copied")+rightSpaces != size[0] {
						t.Fatalf("size %dx%d: visual padding sum %d != %d", size[0], size[1], leftSpaces+len("url copied")+rightSpaces, size[0])
					}
				} else {
					if strings.TrimSpace(railLine) != "" {
						t.Fatalf("size %dx%d: rail line must be blank for failure notice: %q", size[0], size[1], railLine)
					}
				}

				// Verify blank state retains the exact same total height and geometry
				currentBlank := current
				currentBlank.setupClipboardNotice = ""
				renderedBlank := currentBlank.View().Content
				blankLines := strings.Split(renderedBlank, "\n")
				if len(blankLines) != size[1] {
					t.Fatalf("size %dx%d: blank state height %d != %d", size[0], size[1], len(blankLines), size[1])
				}
				blankRail := blankLines[len(blankLines)-2]
				if lipgloss.Width(blankRail) != size[0] || strings.TrimSpace(blankRail) != "" {
					t.Fatalf("size %dx%d: blank rail width or content invalid: %q", size[0], size[1], blankRail)
				}
			}

			// 4. 40x12 Terminal Too Small Profile
			current.recalculateLayout(40, 12)
			tooSmallContent := current.View().Content
			assertRenderBounds(t, tooSmallContent, 40, 12)
			if !strings.Contains(tooSmallContent, "Terminal too small") {
				t.Fatalf("40x12 missing 'Terminal too small' notice: %q", tooSmallContent)
			}
			if strings.Contains(tooSmallContent, "url copied") {
				t.Fatalf("40x12 must not render feedback rail content: %q", tooSmallContent)
			}
			if current.hasAuthorizationFeedbackRail() {
				t.Fatal("40x12 must have hasAuthorizationFeedbackRail() == false")
			}
		})
	}
}

func TestOAuthURLClipboardToastPillAnd3SecondTimerLifecycle(t *testing.T) {
	if accountSetupToastDuration != 3*time.Second {
		t.Fatalf("expected accountSetupToastDuration = 3s, got %v", accountSetupToastDuration)
	}

	const exactURL = "https://accounts.google.com/o/oauth2/v2/auth?client_id=sentinel.apps.googleusercontent.com"
	const failureNotice = clipboardFallbackNotice

	// 1. Success result message sets notice and returns non-nil schedule command
	session := &setupSessionStub{}
	current := setupModel(&setupCoordinatorStub{
		providers: setupProviders(),
		available: true,
		session:   session,
	})
	current.setupFlow = setupFlowPresentation
	current.setupOAuthURL = exactURL
	current.setupClipboardPending = true
	current.setupClipboardRequest = 42

	copyCmd := current.clipboard.start(clipboardURL, 42, func(context.Context, string) error { return nil }, false, func() ([]byte, error) { return []byte(exactURL), nil })
	successMsg := copyCmd()
	updated, dismissCmd := current.Update(successMsg)
	current = updated.(model)
	if current.setupClipboardNotice != "url copied" {
		t.Fatalf("expected notice 'url copied', got %q", current.setupClipboardNotice)
	}
	if current.setupClipboardPending {
		t.Fatal("pending flag not cleared on success")
	}
	if dismissCmd == nil {
		t.Fatal("expected non-nil scheduled dismiss command on success")
	}

	// 2. Synthesized timer message with matching requestID dismisses notice
	timerMsg := setupClipboardToastDismissMessage{requestID: 42}
	updatedTimer, cmd := current.Update(timerMsg)
	current = updatedTimer.(model)
	if cmd != nil {
		t.Fatalf("dismiss message produced unexpected command: %#v", cmd)
	}
	if current.setupClipboardNotice != "" {
		t.Fatalf("expected empty notice after dismiss timer, got %q", current.setupClipboardNotice)
	}

	// 3. Stale timer message with older requestID is ignored
	current.setupClipboardNotice = "url copied"
	current.setupClipboardRequest = 43
	staleTimerMsg := setupClipboardToastDismissMessage{requestID: 42}
	updatedStale, _ := current.Update(staleTimerMsg)
	current = updatedStale.(model)
	if current.setupClipboardNotice != "url copied" {
		t.Fatalf("stale timer message altered notice: %q", current.setupClipboardNotice)
	}

	// 4. Timer message does NOT dismiss failure notice
	current.setupClipboardNotice = failureNotice
	current.setupClipboardRequest = 44
	failTimerMsg := setupClipboardToastDismissMessage{requestID: 44}
	updatedFailTimer, _ := current.Update(failTimerMsg)
	current = updatedFailTimer.(model)
	if current.setupClipboardNotice != failureNotice {
		t.Fatalf("timer message altered failure notice: %q", current.setupClipboardNotice)
	}

	// 5. Timer message ignored when flow is not presentation or input
	current.setupFlow = setupFlowResult
	current.setupClipboardNotice = "url copied"
	current.setupClipboardRequest = 45
	resultTimerMsg := setupClipboardToastDismissMessage{requestID: 45}
	updatedResultTimer, _ := current.Update(resultTimerMsg)
	current = updatedResultTimer.(model)
	if current.setupClipboardNotice != "url copied" {
		t.Fatalf("timer message altered notice in non-authorization flow: %q", current.setupClipboardNotice)
	}
}

func TestOAuthURLClipboardPendingZeroNoticeAndCleanRail(t *testing.T) {
	const exactURL = "https://accounts.google.com/o/oauth2/v2/auth?client_id=sentinel.apps.googleusercontent.com"
	session := &setupSessionStub{}
	current := setupModel(&setupCoordinatorStub{
		providers: setupProviders(),
		available: true,
		session:   session,
	})
	current.setupFlow = setupFlowPresentation
	current.setupOAuthURL = exactURL
	current.setupClipboardNotice = "url copied" // previous notice

	// Trigger c
	updated, cmd := current.Update(keyText("c"))
	current = updated.(model)
	if cmd == nil {
		t.Fatal("expected command from c")
	}
	if !current.setupClipboardPending {
		t.Fatal("expected setupClipboardPending=true")
	}
	if current.setupClipboardNotice != "" {
		t.Fatalf("expected setupClipboardNotice to be empty during pending, got %q", current.setupClipboardNotice)
	}

	// Presentation context and rail must be clean
	presentation := current.contextPresentation()
	for _, line := range presentation.lines {
		if strings.Contains(line, "Copying") || strings.Contains(line, "url copied") {
			t.Fatalf("unexpected notice in context during pending: %q", line)
		}
	}

	current.recalculateLayout(96, 28)
	view := current.View().Content
	lines := strings.Split(view, "\n")
	railLine := lines[len(lines)-2]
	if strings.TrimSpace(railLine) != "" {
		t.Fatalf("rail line must be blank during pending, got %q", railLine)
	}
}

func TestOAuthURLClipboardSuccessDismissalLifecycle(t *testing.T) {
	const exactURL = "https://accounts.google.com/o/oauth2/v2/auth?client_id=sentinel.apps.googleusercontent.com"
	const failureNotice = clipboardFallbackNotice

	// 1. Success notice is dismissed on typing, backspace, and paste in Input flow
	t.Run("DismissalOnTyping", func(t *testing.T) {
		current := setupModel(&setupCoordinatorStub{providers: setupProviders(), available: true})
		current.setupFlow = setupFlowInput
		current.setupOAuthURL = exactURL
		current.setupClipboardNotice = "url copied"
		current.setupInputMaximum = 100

		updated, _ := current.Update(keyText("a"))
		current = updated.(model)
		if current.setupClipboardNotice != "" {
			t.Fatalf("typing character did not dismiss success notice, got %q", current.setupClipboardNotice)
		}
	})

	t.Run("DismissalOnBackspace", func(t *testing.T) {
		current := setupModel(&setupCoordinatorStub{providers: setupProviders(), available: true})
		current.setupFlow = setupFlowInput
		current.setupOAuthURL = exactURL
		current.setupClipboardNotice = "url copied"
		current.setupInput = []byte("abc")

		updated, _ := current.Update(keyCode(tea.KeyBackspace))
		current = updated.(model)
		if current.setupClipboardNotice != "" {
			t.Fatalf("backspace did not dismiss success notice, got %q", current.setupClipboardNotice)
		}
	})

	t.Run("DismissalOnPaste", func(t *testing.T) {
		current := setupModel(&setupCoordinatorStub{providers: setupProviders(), available: true})
		current.setupFlow = setupFlowInput
		current.setupOAuthURL = exactURL
		current.setupClipboardNotice = "url copied"
		current.setupInputMaximum = 100

		updated, _ := current.Update(tea.PasteMsg{Content: "pasted_text"})
		current = updated.(model)
		if current.setupClipboardNotice != "" {
			t.Fatalf("paste did not dismiss success notice, got %q", current.setupClipboardNotice)
		}
	})

	// 2. Failure notice is NOT dismissed on typing, backspace, or paste
	t.Run("FailureNoticePreservedOnTypingBackspacePaste", func(t *testing.T) {
		current := setupModel(&setupCoordinatorStub{providers: setupProviders(), available: true})
		current.setupFlow = setupFlowInput
		current.setupOAuthURL = exactURL
		current.setupClipboardNotice = failureNotice
		current.setupInputMaximum = 100
		current.setupInput = []byte("a")

		// Type
		updated, _ := current.Update(keyText("b"))
		current = updated.(model)
		if current.setupClipboardNotice != failureNotice {
			t.Fatalf("typing mutated failure notice: %q", current.setupClipboardNotice)
		}

		// Backspace
		updated, _ = current.Update(keyCode(tea.KeyBackspace))
		current = updated.(model)
		if current.setupClipboardNotice != failureNotice {
			t.Fatalf("backspace mutated failure notice: %q", current.setupClipboardNotice)
		}

		// Paste
		updated, _ = current.Update(tea.PasteMsg{Content: "c"})
		current = updated.(model)
		if current.setupClipboardNotice != failureNotice {
			t.Fatalf("paste mutated failure notice: %q", current.setupClipboardNotice)
		}
	})

	// 3. ResetAccountSetup dismisses all notices
	t.Run("ResetDismissesAllNotices", func(t *testing.T) {
		current := setupModel(&setupCoordinatorStub{providers: setupProviders(), available: true})
		current.setupFlow = setupFlowInput
		current.setupOAuthURL = exactURL
		current.setupClipboardNotice = "url copied"

		current = current.resetAccountSetup()
		if current.setupClipboardNotice != "" {
			t.Fatalf("reset did not clear notice, got %q", current.setupClipboardNotice)
		}
	})
}

func TestOAuthURLEllipsisPreviewAndHyperlinkTargetSeparation(t *testing.T) {
	const exactURL = "https://accounts.google.com/o/oauth2/v2/auth?client_id=long_sentinel_client_id_1234567890.apps.googleusercontent.com&redirect_uri=http%3A%2F%2Flocalhost%3A8085&scope=openid&state=sentinel_state"
	session := &setupSessionStub{}
	current := setupModel(&setupCoordinatorStub{
		providers: setupProviders(),
		available: true,
		session:   session,
	})
	current.setupFlow = setupFlowPresentation
	current.setupOAuthURL = exactURL
	current.setupSession = session

	// Test across narrow width
	const testWidth = 54
	const testHeight = 14
	current.recalculateLayout(testWidth, testHeight)

	// --- ANSI / Color Mode ---
	current.colorEnabled = true
	current.plainTextFallback = false
	current.refreshStyles()

	ansiFormatted := current.formatOAuthURL(exactURL)
	// 1. Must contain OSC 8 escape sequence pointing to exact full URL
	if !strings.Contains(ansiFormatted, exactURL) {
		t.Fatalf("ANSI hyperlink does not contain exact target URL: %q", ansiFormatted)
	}
	if !strings.Contains(ansiFormatted, "\x1b]8;;") {
		t.Fatalf("ANSI hyperlink missing OSC 8 start sequence: %q", ansiFormatted)
	}

	// 2. Visible text must contain Unicode ellipsis '…' and NOT contain full un-truncated URL
	strippedVisible := stripOSC8AndStyles(ansiFormatted)
	if !strings.Contains(strippedVisible, "…") {
		t.Fatalf("stripped visible preview missing ellipsis '…': %q", strippedVisible)
	}
	if strippedVisible == exactURL || strings.Contains(strippedVisible, "sentinel_state") {
		t.Fatalf("stripped visible preview was not truncated: %q", strippedVisible)
	}

	// 3. Rendered View fits within width bounds
	view := current.View().Content
	assertRenderBounds(t, view, testWidth, testHeight)

	// --- NoTTY / plainTextFallback Mode ---
	current.colorEnabled = false
	current.plainTextFallback = true
	current.refreshStyles()

	noTTYFormatted := current.formatOAuthURL(exactURL)
	// Must contain NO escape characters
	if strings.Contains(noTTYFormatted, "\x1b") {
		t.Fatalf("NoTTY formatted URL contains ANSI escape sequence: %q", noTTYFormatted)
	}
	// Must match the exact visible text from ANSI mode
	if noTTYFormatted != strippedVisible {
		t.Fatalf("NoTTY text %q does not match ANSI stripped visible text %q", noTTYFormatted, strippedVisible)
	}
	if !strings.Contains(noTTYFormatted, "…") {
		t.Fatalf("NoTTY preview missing ellipsis '…': %q", noTTYFormatted)
	}
	if noTTYFormatted == exactURL || strings.Contains(noTTYFormatted, "sentinel_state") {
		t.Fatalf("NoTTY preview was not truncated: %q", noTTYFormatted)
	}

	// Underlying setupOAuthURL is never mutated
	if current.setupOAuthURL != exactURL {
		t.Fatalf("setupOAuthURL was mutated: %q", current.setupOAuthURL)
	}
}

func stripOSC8AndStyles(value string) string {
	var withoutOSC8 strings.Builder
	for i := 0; i < len(value); {
		if strings.HasPrefix(value[i:], "\x1b]8;;") {
			after := value[i+len("\x1b]8;;"):]
			terminatorIndex := strings.IndexAny(after, "\a\x1b")
			if terminatorIndex != -1 {
				advance := len("\x1b]8;;") + terminatorIndex
				if after[terminatorIndex] == '\a' {
					i += advance + 1
				} else if strings.HasPrefix(after[terminatorIndex:], "\x1b\\") {
					i += advance + 2
				} else {
					i++
				}
				continue
			}
		}
		withoutOSC8.WriteByte(value[i])
		i++
	}
	return stripRenderStyles(withoutOSC8.String())
}

func TestBracketedPasteAndOversizeRejection(t *testing.T) {
	session := &setupSessionStub{}
	current := setupModel(&setupCoordinatorStub{
		providers: setupProviders(),
		available: true,
		session:   session,
	})
	current.setupFlow = setupFlowInput
	current.setupAuthorizationContext = "Authorizing: Google Gemini · Personal"
	current.setupSession = session
	current.setupInputMaximum = 20

	// Valid paste within bounds
	pastedContent := "http://localhost/?c"
	updated, _ := current.Update(tea.PasteMsg{Content: pastedContent})
	current = updated.(model)
	if string(current.setupInput) != pastedContent {
		t.Fatalf("pasted input = %q, want %q", string(current.setupInput), pastedContent)
	}
	if current.setupInputNotice != "" {
		t.Fatalf("expected empty notice on valid paste, got %q", current.setupInputNotice)
	}

	// Invalid paste with internal newline/carriage-return/non-printable or edge tab
	invalidPastes := []string{
		"token\nwith_newline",
		"token\r\nwith_cr",
		"\ttoken_leading_tab",
		"token_with_tab\t123",
		"token_with_\x00_null",
	}
	for _, invalidPaste := range invalidPastes {
		preBuf := string(current.setupInput)
		updatedInvalid, _ := current.Update(tea.PasteMsg{Content: invalidPaste})
		current = updatedInvalid.(model)
		if string(current.setupInput) != preBuf {
			t.Fatalf("invalid paste mutated buffer: %q -> %q", preBuf, string(current.setupInput))
		}
		if current.setupInputNotice != "Input contains invalid characters." {
			t.Fatalf("expected invalid characters notice for %q, got %q", invalidPaste, current.setupInputNotice)
		}
	}

	// Oversize paste that exceeds remaining space
	oversize := "this_is_a_very_long_string_that_exceeds_maximum_bytes"
	updatedOversize, _ := current.Update(tea.PasteMsg{Content: oversize})
	current = updatedOversize.(model)

	// Existing buffer must be preserved, not partially truncated
	if string(current.setupInput) != pastedContent {
		t.Fatalf("oversize paste mutated existing buffer: %q", string(current.setupInput))
	}
	if current.setupInputNotice != "Input exceeds maximum length." {
		t.Fatalf("expected oversize notice, got %q", current.setupInputNotice)
	}

	// Test Backspace zeroes popped byte and clears notice
	preLen := len(current.setupInput)
	backing := current.setupInput
	current = updateModel(t, current, keyCode(tea.KeyBackspace))
	if len(current.setupInput) != preLen-1 {
		t.Fatalf("backspace did not decrease length: %d -> %d", preLen, len(current.setupInput))
	}
	if backing[preLen-1] != 0 {
		t.Fatal("backspace did not zero backing byte")
	}
	if current.setupInputNotice != "" {
		t.Fatalf("backspace did not clear notice, got %q", current.setupInputNotice)
	}
}

func TestInvalidOAuthURLsAreRejected(t *testing.T) {
	for _, invalidURL := range []string{
		"http://example.invalid/authorize?state=ephemeral",
		"https:///authorize?missing_host=true",
		"https://user:password@example.invalid/authorize",
		"https://example.invalid/authorize\nmalicious",
		"https://example.invalid/authorize\rmalicious",
		"https://example.invalid/authorize\tmalicious",
		"not_a_valid_url",
		"",
	} {
		t.Run(invalidURL, func(t *testing.T) {
			session := &setupSessionStub{}
			current := setupModel(&setupCoordinatorStub{
				providers: setupProviders(),
				available: true,
				session:   session,
			})
			current.setupFlow = setupFlowStarting
			current.setupAuthorizationContext = "Authorizing: Google Gemini · Personal"
			current.setupSession = session

			updated, _ := current.Update(setupEventMessage{event: AccountSetupEvent{
				Kind: AccountSetupPresentation,
				Text: invalidURL,
			}})
			current = updated.(model)

			// setupOAuthURL must remain empty
			if current.setupOAuthURL != "" {
				t.Fatalf("invalid URL %q was accepted into setupOAuthURL: %q", invalidURL, current.setupOAuthURL)
			}

			// Presentation must not contain "OAuth URL:"
			for _, line := range current.contextPresentation().lines {
				if strings.Contains(line, "OAuth URL:") {
					t.Fatalf("invalid URL %q produced OAuth URL line: %q", invalidURL, line)
				}
			}

			// c must return nil cmd
			_, cmd := current.Update(keyText("c"))
			if cmd != nil {
				t.Fatalf("c on invalid URL %q produced non-nil command", invalidURL)
			}
		})
	}
}

func TestBrowserFailureShowsFallbackNotice(t *testing.T) {
	session := &setupSessionStub{}
	current := setupModel(&setupCoordinatorStub{
		providers: setupProviders(),
		available: true,
		session:   session,
	})
	current.setupFlow = setupFlowStarting
	current.setupAuthorizationContext = "Authorizing: Google Gemini · Personal"
	current.setupSession = session

	// Presentation with BrowserAutoOpenFailed = true
	updated, _ := current.Update(setupEventMessage{event: AccountSetupEvent{
		Kind:                  AccountSetupPresentation,
		Text:                  "https://example.invalid/oauth",
		BrowserAutoOpenFailed: true,
	}})
	current = updated.(model)

	presLines := current.contextPresentation().lines
	var presNoticeFound bool
	for _, l := range presLines {
		if strings.Contains(l, "Browser could not be opened automatically. Use c to copy, or open this link:") {
			presNoticeFound = true
			break
		}
	}
	if !presNoticeFound {
		t.Fatalf("fallback notice not found in presentation: %#v", presLines)
	}

	// Transition to input: c still copies the URL, so guidance matches presentation.
	current = updateModel(t, current, setupEventMessage{event: AccountSetupEvent{
		Kind:                  AccountSetupInput,
		Text:                  "Paste the authorization code or link.",
		MaximumBytes:          100,
		NoEcho:                true,
		BrowserAutoOpenFailed: true,
	}})
	inputLines := current.contextPresentation().lines
	var inputNoticeFound bool
	for _, l := range inputLines {
		if strings.Contains(l, "Browser could not be opened automatically. Use c to copy, or open this link:") {
			inputNoticeFound = true
			break
		}
	}
	if !inputNoticeFound {
		t.Fatalf("fallback notice not found in input lines: %#v", inputLines)
	}
}

func setupModelWithNoFallbackNotice(
	coordinator *setupCoordinatorStub,
	notice string,
) model {
	header := testHeaderDependencies()
	header.AccountSetup = coordinator
	header.ClipboardNoFallbackNotice = notice
	current := newModel(header)
	current.recalculateLayout(96, 28)
	current.styles = knownStyleSheet(true, false, false)
	return current.normalized()
}

func TestOAuthURLClipboardNoFallbackNoticeSkipsOSC52AndWraps(t *testing.T) {
	const (
		exactURL       = "https://accounts.google.com/o/oauth2/v2/auth?client_id=sentinel.apps.googleusercontent.com&state=SENTINEL_STATE_NO_FALLBACK"
		missingNotice  = "Could not copy. Install wl-clipboard to copy: sudo apt install wl-clipboard"
		writerLeakText = "SENTINEL_SETUP_WRITER_ERROR_TEXT"
	)

	for _, flow := range []setupFlowState{setupFlowPresentation, setupFlowInput} {
		t.Run(fmt.Sprintf("flow=%d", flow), func(t *testing.T) {
			session := &setupSessionStub{}
			current := setupModelWithNoFallbackNotice(&setupCoordinatorStub{
				providers: setupProviders(),
				available: true,
				session:   session,
			}, missingNotice)
			current.setupFlow = flow
			current.setupOAuthURL = exactURL
			current.setupSession = session
			current.setupInputMaximum = 256
			failWithNotice := true
			current.header.ClipboardWriter = func(_ context.Context, text string) error {
				if text != exactURL {
					t.Fatalf("writer payload = %q, want %q", text, exactURL)
				}
				if failWithNotice {
					return fmt.Errorf("%w: %s %s", ErrClipboardNoFallback, writerLeakText, text)
				}
				return nil
			}

			updated, cmd := current.Update(keyText("c"))
			current = updated.(model)
			if cmd == nil || !current.setupClipboardPending {
				t.Fatal("c did not start clipboard operation")
			}
			msg := cmd()
			formattedMsg := fmt.Sprintf("%#v", msg)
			if strings.Contains(formattedMsg, exactURL) ||
				strings.Contains(formattedMsg, "SENTINEL_STATE_NO_FALLBACK") ||
				strings.Contains(formattedMsg, writerLeakText) ||
				strings.Contains(formattedMsg, missingNotice) {
				t.Fatalf("completion message leaked OAuth URL, state, error text, or notice: %s", formattedMsg)
			}

			updated, fallbackCmd := current.Update(msg)
			current = updated.(model)
			if fallbackCmd != nil {
				t.Fatal("no-fallback error unexpectedly triggered terminal fallback command")
			}
			if current.setupClipboardPending {
				t.Fatal("pending flag not cleared after no-fallback notice")
			}
			if current.setupClipboardNotice != missingNotice {
				t.Fatalf("setupClipboardNotice = %q, want %q", current.setupClipboardNotice, missingNotice)
			}

			// Verify wrapped notice fits without truncation across usable sizes and leaves toast rail blank.
			for _, size := range [][2]int{{120, 36}, {96, 28}, {72, 20}, {54, 14}} {
				current.recalculateLayout(size[0], size[1])
				view := current.View().Content
				assertRenderBounds(t, view, size[0], size[1])
				plain := stripRenderStyles(view)
				if strings.Contains(plain, writerLeakText) {
					t.Fatalf("size %dx%d: writer error text leaked to screen", size[0], size[1])
				}
				joined := strings.Join(strings.Fields(plain), " ")
				if !strings.Contains(joined, missingNotice) {
					t.Fatalf("size %dx%d: notice truncated or missing:\n%s", size[0], size[1], plain)
				}
				viewLines := strings.Split(plain, "\n")
				if strings.TrimSpace(viewLines[len(viewLines)-2]) != "" {
					t.Fatalf("size %dx%d: feedback rail must be blank for no-fallback notice: %q", size[0], size[1], viewLines[len(viewLines)-2])
				}
			}

			// Dismiss timer must not clear the actionable failure notice.
			current = updateModel(t, current, setupClipboardToastDismissMessage{requestID: current.setupClipboardRequest})
			if current.setupClipboardNotice != missingNotice {
				t.Fatalf("timer altered no-fallback notice: %q", current.setupClipboardNotice)
			}

			// Retrying after installing the helper succeeds immediately.
			failWithNotice = false
			updated, retryCmd := current.Update(keyText("c"))
			current = updated.(model)
			if retryCmd == nil {
				t.Fatal("retry c after no-fallback notice did not start copy")
			}
			updated, toastCmd := current.Update(retryCmd())
			current = updated.(model)
			if toastCmd == nil || current.setupClipboardNotice != "url copied" {
				t.Fatalf("retry copy failed: toastCmd=%v notice=%q", toastCmd != nil, current.setupClipboardNotice)
			}
		})
	}

	// Empty or invalid configured notices fail validSystemText at setup and fall back to OSC 52.
	for _, invalid := range []string{"", "   ", "line1\nline2", "\x1b[31mred\x1b[0m"} {
		current := setupModelWithNoFallbackNotice(&setupCoordinatorStub{providers: setupProviders(), available: true}, invalid)
		current.setupFlow = setupFlowInput
		current.setupOAuthURL = exactURL
		current.header.ClipboardWriter = func(context.Context, string) error {
			return fmt.Errorf("%w: %s", ErrClipboardNoFallback, writerLeakText)
		}
		updated, cmd := current.Update(keyText("c"))
		current = updated.(model)
		updated, fallbackCmd := current.Update(cmd())
		current = updated.(model)
		if fallbackCmd == nil || current.setupClipboardNotice != clipboardFallbackNotice {
			t.Fatalf("invalid configured notice %q did not fall back: cmd=%v notice=%q", invalid, fallbackCmd != nil, current.setupClipboardNotice)
		}
		if strings.Contains(current.View().Content, writerLeakText) {
			t.Fatal("writer error text reached screen on fallback")
		}
	}
}

func TestAuthorizationClipboardNoticesVisibleOnSmallScreenWithBrowserFailure(t *testing.T) {
	const (
		longOAuthURL = "https://accounts.google.com/o/oauth2/v2/auth?" +
			"access_type=offline&" +
			"client_id=123456789012-sentinelclient0123456789abcdef.apps.googleusercontent.com&" +
			"code_challenge=SENTINEL_PKCE_CHALLENGE_0123456789abcdef012&" +
			"code_challenge_method=S256&" +
			"prompt=consent&" +
			"redirect_uri=https%3A%2F%2Fsentinel.invalid%2Foauth-callback&" +
			"response_type=code&" +
			"scope=openid+https%3A%2F%2Fwww.googleapis.com%2Fauth%2Fcloud-platform+" +
			"https%3A%2F%2Fwww.googleapis.com%2Fauth%2Fuserinfo.email+" +
			"https%3A%2F%2Fwww.googleapis.com%2Fauth%2Fuserinfo.profile+" +
			"https%3A%2F%2Fwww.googleapis.com%2Fauth%2Fcclog+" +
			"https%3A%2F%2Fwww.googleapis.com%2Fauth%2Fexperimentsandconfigs&" +
			"state=SENTINEL_STATE_VALUE_0123456789abcdef012345"
		missingNotice = "Could not copy. Install wl-clipboard to copy: sudo apt install wl-clipboard"
	)

	for _, flow := range []setupFlowState{setupFlowPresentation, setupFlowInput} {
		for _, tc := range []struct {
			name             string
			configuredNotice string
			writerErr        error
			wantNotice       string
			wantFallback     bool
		}{
			{
				name:             "no_fallback_install_notice",
				configuredNotice: missingNotice,
				writerErr:        ErrClipboardNoFallback,
				wantNotice:       missingNotice,
				wantFallback:     false,
			},
			{
				name:             "terminal_fallback_notice",
				configuredNotice: "",
				writerErr:        fmt.Errorf("SENTINEL_GENERIC_FAILURE"),
				wantNotice:       clipboardFallbackNotice,
				wantFallback:     true,
			},
		} {
			t.Run(fmt.Sprintf("flow=%d/%s", flow, tc.name), func(t *testing.T) {
				session := &setupSessionStub{}
				current := setupModelWithNoFallbackNotice(&setupCoordinatorStub{
					providers: setupProviders(),
					available: true,
					session:   session,
				}, tc.configuredNotice)
				current.header.ClipboardWriter = func(context.Context, string) error {
					return tc.writerErr
				}
				current.recalculateLayout(54, 14)
				current.setupFlow = setupFlowStarting
				current.setupAuthorizationContext = "Authorizing: Google Gemini · Personal"
				current.setupSession = session

				current = updateModel(t, current, setupEventMessage{event: AccountSetupEvent{
					Kind:                  AccountSetupPresentation,
					Text:                  longOAuthURL,
					BrowserAutoOpenFailed: true,
				}})
				if flow == setupFlowInput {
					current = updateModel(t, current, setupEventMessage{event: AccountSetupEvent{
						Kind:                  AccountSetupInput,
						Text:                  "Paste the authorization code or link.",
						MaximumBytes:          4096,
						NoEcho:                true,
						BrowserAutoOpenFailed: true,
					}})
				}

				updated, cmd := current.Update(keyText("c"))
				current = updated.(model)
				if cmd == nil {
					t.Fatal("c did not start clipboard copy")
				}
				updated, fallbackCmd := current.Update(cmd())
				current = updated.(model)
				if (fallbackCmd != nil) != tc.wantFallback {
					t.Fatalf("fallbackCmd != nil is %t, want %t", fallbackCmd != nil, tc.wantFallback)
				}
				if current.setupClipboardNotice != tc.wantNotice {
					t.Fatalf("setupClipboardNotice = %q, want %q", current.setupClipboardNotice, tc.wantNotice)
				}

				view := current.View().Content
				assertRenderBounds(t, view, 54, 14)
				plain := stripRenderStyles(view)
				joined := strings.Join(strings.Fields(plain), " ")
				if !strings.Contains(joined, tc.wantNotice) {
					t.Fatalf("notice %q pushed out of 54x14 viewport:\n%s", tc.wantNotice, plain)
				}
				for _, line := range current.contextViewport().Lines {
					if (strings.Contains(line, "wl-clipboard") || strings.Contains(line, "Terminal fallback")) &&
						strings.Contains(line, "…") {
						t.Fatalf("notice line ellipsized on 54x14: %q", line)
					}
				}
			})
		}
	}
}

func TestSetupFlowPasteTrimsEdgeNewlinesAndSpaces(t *testing.T) {
	for _, tc := range []struct {
		name       string
		paste      string
		wantInput  string
		wantNotice string
	}{
		{"trailing crlf", "code\r\n", "code", ""},
		{"surrounding newline and spaces", "\n code \n", "code", ""},
		{"surrounding spaces and cr", "  code\r ", "code", ""},
		{"empty after trim", "\r\n  \n", "", ""},
		{"internal newline rejected", "code\nsecond", "", "Input contains invalid characters."},
		{"leading tab rejected", "\tcode", "", "Input contains invalid characters."},
		{"trailing tab rejected", "code\t", "", "Input contains invalid characters."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session := &setupSessionStub{}
			current := setupModel(&setupCoordinatorStub{
				providers: setupProviders(),
				available: true,
				session:   session,
			})
			current.setupFlow = setupFlowInput
			current.setupSession = session
			current.setupInputMaximum = 64

			updated, _ := current.Update(tea.PasteMsg{Content: tc.paste})
			after := updated.(model)
			if string(after.setupInput) != tc.wantInput || after.setupInputNotice != tc.wantNotice {
				t.Fatalf("paste %q -> input=%q notice=%q, want input=%q notice=%q",
					tc.paste, string(after.setupInput), after.setupInputNotice, tc.wantInput, tc.wantNotice)
			}
		})
	}
}

func TestSetupBrowserFailedRendersCompleteOAuthURLUnpadded(t *testing.T) {
	const exactURL = "https://accounts.google.com/o/oauth2/v2/auth?access_type=offline&client_id=123456789012-sentinelclient0123456789abcdef.apps.googleusercontent.com&code_challenge=SENTINEL_PKCE_CHALLENGE_0123456789abcdef012&code_challenge_method=S256&prompt=consent&redirect_uri=https%3A%2F%2Fantigravity.google%2Foauth-callback&response_type=code&scope=openid+https%3A%2F%2Fwww.googleapis.com%2Fauth%2Fcloud-platform+https%3A%2F%2Fwww.googleapis.com%2Fauth%2Fuserinfo.email+https%3A%2F%2Fwww.googleapis.com%2Fauth%2Fuserinfo.profile+https%3A%2F%2Fwww.googleapis.com%2Fauth%2Fcclog+https%3A%2F%2Fwww.googleapis.com%2Fauth%2Fexperimentsandconfigs&state=SENTINEL_STATE_VALUE_0123456789abcdef012345"

	for _, size := range [][2]int{{80, 24}, {120, 36}} {
		for _, plainMode := range []bool{true, false} {
			modeName := "color"
			if plainMode {
				modeName = "plain"
			}
			t.Run(fmt.Sprintf("%dx%d_%s", size[0], size[1], modeName), func(t *testing.T) {
				session := &setupSessionStub{}
				current := setupModel(&setupCoordinatorStub{
					providers: setupProviders(),
					available: true,
					session:   session,
				})
				current.colorEnabled = !plainMode
				current.plainTextFallback = plainMode
				current.refreshStyles()
				current.recalculateLayout(size[0], size[1])
				current.setupFlow = setupFlowStarting
				current.setupAuthorizationContext = "Authorizing: Google Gemini · Personal"
				current.setupSession = session

				current = updateModel(t, current, setupEventMessage{event: AccountSetupEvent{
					Kind:                  AccountSetupPresentation,
					Text:                  exactURL,
					BrowserAutoOpenFailed: true,
				}})
				current = updateModel(t, current, setupEventMessage{event: AccountSetupEvent{
					Kind:                  AccountSetupInput,
					Text:                  "Paste the authorization code or link.",
					MaximumBytes:          4096,
					NoEcho:                true,
					BrowserAutoOpenFailed: true,
				}})

				view := current.View().Content
				assertRenderBounds(t, view, size[0], size[1])

				rows := strings.Split(view, "\n")
				startIdx := -1
				for idx, row := range rows {
					visible := stripOSC8AndStyles(row)
					if strings.HasPrefix(visible, "https://accounts.google.com/") {
						startIdx = idx
						break
					}
				}
				if startIdx < 0 {
					t.Fatalf("URL start line not found in %dx%d view:\n%s", size[0], size[1], view)
				}
				var collected strings.Builder
				for idx := startIdx; idx < len(rows); idx++ {
					rawRow := rows[idx]
					visible := stripOSC8AndStyles(rawRow)
					if strings.HasPrefix(visible, " Paste the authorization code or link.") {
						break
					}
					if plainMode && strings.Contains(rawRow, "\x1b") {
						t.Fatalf("plain URL row contains escape sequence: %q", rawRow)
					}
					if strings.HasPrefix(visible, " ") || strings.HasSuffix(visible, " ") {
						t.Fatalf("URL row %d has leading or trailing space padding: %q", idx, visible)
					}
					if strings.Contains(visible, "…") {
						t.Fatalf("URL row %d was truncated: %q", idx, visible)
					}
					collected.WriteString(visible)
				}
				if collected.String() != exactURL {
					t.Fatalf("reconstructed URL mismatch:\n got=%q\nwant=%q", collected.String(), exactURL)
				}
				plainView := stripOSC8AndStyles(view)
				for _, required := range []string{
					"Paste the authorization code or link.",
					"Authorization code or link...",
					"Press Enter to submit.",
				} {
					if !strings.Contains(plainView, required) {
						t.Fatalf("expected %q to fit on %dx%d view:\n%s", required, size[0], size[1], plainView)
					}
				}
			})
		}
	}
}

func TestAccountSetupOutcomePresentationTable(t *testing.T) {
	tests := []struct {
		name    string
		outcome AccountSetupOutcome
		want    string
	}{
		{"succeeded", AccountSetupSucceeded, "Account setup completed."},
		{"cancelled", AccountSetupCancelled, "Account setup cancelled."},
		{"invalid input", AccountSetupInvalidInput, "Authorization input is invalid. Start again with a valid code or link."},
		{"reauth rejected", AccountSetupReauthenticationRequired, "Authorization was rejected. Try signing in again."},
		{"client update", AccountSetupClientUpdateRequired, "client_update_required: This build can no longer authorize accounts. Update w8ro."},
		{"compatibility update", AccountSetupCompatibilityUpdateRequired, compatibilityUpdateGuidance},
		{"transient", AccountSetupTransient, "Temporary error during sign-in. Wait a moment and try again."},
		{"unavailable default", AccountSetupUnavailable, "Account sign-in failed. Check the code, link, or account and try again."},
		{"build unavailable", AccountSetupBuildUnavailable, "This build cannot authorize accounts."},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if !validAccountSetupOutcome(tc.outcome) {
				t.Fatalf("outcome %d rejected by validAccountSetupOutcome", tc.outcome)
			}
			presentation := setupResultPresentation(tc.outcome, nil)
			if len(presentation.lines) != 1 || presentation.lines[0] != tc.want {
				t.Fatalf("outcome %d lines = %#v, want [%q]", tc.outcome, presentation.lines, tc.want)
			}
			if tc.outcome != AccountSetupBuildUnavailable &&
				strings.Contains(presentation.lines[0], "This build cannot authorize accounts.") {
				t.Fatalf("non-unbound outcome %d showed build-unavailable text: %q", tc.outcome, presentation.lines[0])
			}
		})
	}
}

func TestSetupJoiningIgnoresRepeatedCancelAndUpdatesExitIntent(t *testing.T) {
	session := &setupSessionStub{}
	current := setupModel(&setupCoordinatorStub{
		providers: setupProviders(),
		available: true,
		session:   session,
	})
	current.setupFlow = setupFlowInput
	current.setupSession = session
	current.setupInput = []byte("SENTINEL_JOINING_INPUT")
	input := current.setupInput

	updated, firstCmd := current.Update(keyCode(tea.KeyEscape))
	current = updated.(model)
	if firstCmd == nil || session.cancelCalls != 1 || current.setupFlow != setupFlowJoining ||
		!current.setupExitAfterJoin || current.setupInterruptAfterJoin ||
		!bytes.Equal(input, make([]byte, len(input))) {
		t.Fatalf("first Esc cancel state=%#v cancels=%d", current, session.cancelCalls)
	}

	updated, secondEscCmd := current.Update(keyCode(tea.KeyEscape))
	current = updated.(model)
	if secondEscCmd != nil || session.cancelCalls != 1 {
		t.Fatalf("second Esc during setupFlowJoining started duplicate cancel/join: cmd=%v cancels=%d", secondEscCmd != nil, session.cancelCalls)
	}

	updated, ctrlCCmd := current.Update(tea.KeyPressMsg(tea.Key{Code: 'c', Mod: tea.ModCtrl}))
	current = updated.(model)
	if ctrlCCmd != nil || session.cancelCalls != 1 || !current.setupInterruptAfterJoin {
		t.Fatalf("ctrl+c during setupFlowJoining: cmd=%v cancels=%d interrupt=%t", ctrlCCmd != nil, session.cancelCalls, current.setupInterruptAfterJoin)
	}

	joinedMsg := firstCmd().(setupJoinedMessage)
	_, quitCmd := current.Update(joinedMsg)
	if quitCmd == nil {
		t.Fatal("completed join did not honor upgraded ctrl+c interrupt intent")
	}
	if _, ok := quitCmd().(tea.QuitMsg); !ok {
		t.Fatalf("completed join returned %T, want tea.QuitMsg", quitCmd())
	}
}

func TestSetupInputReallocationZeroesAbandonedBackingArray(t *testing.T) {
	current := setupModel(&setupCoordinatorStub{
		providers: setupProviders(),
		available: true,
	})
	current.setupFlow = setupFlowInput
	current.setupInputMaximum = 64
	current.setupInput = make([]byte, 0, 4)
	current.setupInput = current.setupRuntime.appendInput(current.setupInput, []byte("ABCD"))
	oldBacking := current.setupInput[:cap(current.setupInput)]

	// Typing past capacity reallocates and must immediately wipe the previous array.
	current = updateModel(t, current, keyText("E"))
	if string(current.setupInput) != "ABCDE" {
		t.Fatalf("setupInput = %q, want %q", string(current.setupInput), "ABCDE")
	}
	if !bytes.Equal(oldBacking, make([]byte, len(oldBacking))) {
		t.Fatalf("reallocated old backing array retained bytes: %q", string(oldBacking))
	}

	// Pasting past capacity also reallocates and wipes the prior backing array.
	secondBacking := current.setupInput[:cap(current.setupInput)]
	paste := strings.Repeat("Z", cap(current.setupInput)+8)
	current = updateModel(t, current, tea.PasteMsg{Content: paste})
	if string(current.setupInput) != "ABCDE"+paste {
		t.Fatalf("pasted setupInput = %q", string(current.setupInput))
	}
	if !bytes.Equal(secondBacking, make([]byte, len(secondBacking))) {
		t.Fatalf("pasted reallocation retained prior bytes: %q", string(secondBacking))
	}
}

type blockingStartCoordinator struct {
	providers []AccountSetupProvider
	started   chan struct{}
	release   chan struct{}
	session   AccountSetupSession
	calls     int
}

func (c *blockingStartCoordinator) AccountSetupProviders() []AccountSetupProvider {
	return c.providers
}

func (*blockingStartCoordinator) AccountSetupAvailable() bool {
	return true
}

func (c *blockingStartCoordinator) StartAccountSetup(AccountSetupRequest) AccountSetupSession {
	c.calls++
	if c.started != nil {
		close(c.started)
	}
	if c.release != nil {
		<-c.release
	}
	return c.session
}

func TestSetupStartBeforeDeliveryIsCancelledAndJoinedOnExit(t *testing.T) {
	t.Run("returned_session_before_message_delivery", func(t *testing.T) {
		session := &setupSessionStub{}
		coord := &blockingStartCoordinator{
			providers: setupProviders(),
			session:   session,
		}
		rt := newSetupRuntime()
		cmd := startAccountSetupWithRuntime(coord, AccountSetupRequest{
			ProviderID: "google-gemini",
			Kind:       "personal",
		}, rt)
		// Execute the start command, but do not deliver setupStartedMessage to model.Update.
		msg, ok := cmd().(setupStartedMessage)
		if !ok || msg.session != session || msg.requestID == 0 {
			t.Fatalf("start msg = %#v", msg)
		}
		if !rt.cancelAndJoin(time.Second) {
			t.Fatal("cancelAndJoin did not join pre-delivery setup session")
		}
		if session.cancelCalls == 0 || session.joinCalls != 1 {
			t.Fatalf("pre-delivery session cancel/join = %d/%d, want >=1/1", session.cancelCalls, session.joinCalls)
		}
	})

	t.Run("in_flight_start_is_waited_and_joined", func(t *testing.T) {
		session := &setupSessionStub{}
		coord := &blockingStartCoordinator{
			providers: setupProviders(),
			started:   make(chan struct{}),
			release:   make(chan struct{}),
			session:   session,
		}
		rt := newSetupRuntime()
		cmd := startAccountSetupWithRuntime(coord, AccountSetupRequest{
			ProviderID: "google-gemini",
			Kind:       "personal",
		}, rt)
		go cmd()
		<-coord.started

		joined := make(chan bool, 1)
		go func() {
			joined <- rt.cancelAndJoin(time.Second)
		}()
		time.Sleep(10 * time.Millisecond)
		close(coord.release)

		if !<-joined {
			t.Fatal("cancelAndJoin did not wait for in-flight StartAccountSetup and join its session")
		}
		if session.cancelCalls == 0 || session.joinCalls != 1 {
			t.Fatalf("in-flight started session cancel/join = %d/%d, want >=1/1", session.cancelCalls, session.joinCalls)
		}
	})
}

func TestStaleSetupStartedMessageCannotAttachToNewStartingFlow(t *testing.T) {
	firstSession := &setupSessionStub{}
	secondSession := &setupSessionStub{}
	coord := &setupCoordinatorStub{
		providers: setupProviders(),
		available: true,
		session:   firstSession,
	}
	current := setupModel(coord)
	current.setupFlow = setupFlowKind

	// Start attempt 1.
	updated, firstStartCmd := current.Update(keyCode(tea.KeyEnter))
	current = updated.(model)
	if current.setupFlow != setupFlowStarting || firstStartCmd == nil {
		t.Fatalf("first start flow=%d cmd=%v", current.setupFlow, firstStartCmd != nil)
	}
	firstStartedMsg := firstStartCmd().(setupStartedMessage)

	// Cancel attempt 1 with Esc before its message arrives, then start attempt 2.
	updated, _ = current.Update(keyCode(tea.KeyEscape))
	current = updated.(model)
	coord.session = secondSession
	current.setupFlow = setupFlowKind
	updated, secondStartCmd := current.Update(keyCode(tea.KeyEnter))
	current = updated.(model)
	if current.setupFlow != setupFlowStarting || secondStartCmd == nil {
		t.Fatalf("second start flow=%d cmd=%v", current.setupFlow, secondStartCmd != nil)
	}
	secondStartedMsg := secondStartCmd().(setupStartedMessage)

	// Deliver stale attempt 1 message while attempt 2 is in setupFlowStarting.
	updated, lateJoinCmd := current.Update(firstStartedMsg)
	current = updated.(model)
	if current.setupSession != nil || current.setupFlow != setupFlowStarting || lateJoinCmd == nil {
		t.Fatalf("stale setupStartedMessage attached to new starting flow: session=%v flow=%d cmd=%v",
			current.setupSession != nil, current.setupFlow, lateJoinCmd != nil)
	}
	if msg := lateJoinCmd(); msg != nil || firstSession.cancelCalls == 0 || firstSession.joinCalls != 1 {
		t.Fatalf("stale setup session cleanup = msg=%v cancels=%d joins=%d", msg, firstSession.cancelCalls, firstSession.joinCalls)
	}

	// Deliver current attempt 2 message -> attaches normally.
	updated, waitCmd := current.Update(secondStartedMsg)
	current = updated.(model)
	if current.setupSession != secondSession || waitCmd == nil {
		t.Fatalf("current setupStartedMessage did not attach: session=%v cmd=%v", current.setupSession == secondSession, waitCmd != nil)
	}
}

func TestStagedSetupSubmitInputZeroedWhenKilledBeforeCommandRuns(t *testing.T) {
	session := &setupSessionStub{}
	current := setupModel(&setupCoordinatorStub{
		providers: setupProviders(),
		available: true,
		session:   session,
	})
	current.setupFlow = setupFlowInput
	current.setupSession = session
	current.setupInputMaximum = 64
	current.setupRuntime.ownSession(session)

	for _, ch := range "SENTINEL_STAGED_CODE" {
		current = updateModel(t, current, keyText(string(ch)))
	}
	backing := current.setupInput

	updated, submitCmd := current.Update(keyCode(tea.KeyEnter))
	current = updated.(model)
	if submitCmd == nil || current.setupInput != nil {
		t.Fatalf("Enter did not stage submit input: cmd=%v input=%v", submitCmd != nil, current.setupInput)
	}

	// Simulate program cleanup before submitCmd is ever executed by Bubble Tea.
	if !current.setupRuntime.cancelAndJoin(time.Second) {
		t.Fatal("setupRuntime.cancelAndJoin failed")
	}
	if !bytes.Equal(backing, make([]byte, len(backing))) {
		t.Fatalf("staged submit buffer was not zeroed on cleanup: %q", string(backing))
	}

	// Executing the dropped command afterward must be a no-op.
	if msg := submitCmd(); msg != nil || len(session.submitted) != 0 {
		t.Fatalf("dropped submit command still submitted: msg=%#v submitted=%q", msg, string(session.submitted))
	}
}

func TestStaleSetupEventFromPreviousSessionIgnoredByActiveSession(t *testing.T) {
	sessionA := &setupSessionStub{}
	sessionB := &setupSessionStub{}
	current := setupModel(&setupCoordinatorStub{
		providers: setupProviders(),
		available: true,
		session:   sessionB,
	})
	current.setupFlow = setupFlowPresentation
	current.setupSession = sessionB
	current.setupPresentationText = "https://example.invalid/session-b"
	current.setupOAuthURL = "https://example.invalid/session-b"

	// Late presentation and finished events from session A must not affect session B.
	for _, stale := range []setupEventMessage{
		{
			session: sessionA,
			event: AccountSetupEvent{
				Kind: AccountSetupPresentation,
				Text: "https://example.invalid/session-a",
			},
		},
		{
			session: sessionA,
			event: AccountSetupEvent{
				Kind:    AccountSetupFinished,
				Outcome: AccountSetupUnavailable,
			},
		},
	} {
		updated, cmd := current.Update(stale)
		after := updated.(model)
		if cmd != nil || after.setupFlow != setupFlowPresentation ||
			after.setupSession != sessionB ||
			after.setupPresentationText != "https://example.invalid/session-b" ||
			after.setupOAuthURL != "https://example.invalid/session-b" {
			t.Fatalf("stale event from session A affected session B: flow=%d text=%q cmd=%v",
				after.setupFlow, after.setupPresentationText, cmd != nil)
		}
	}

	// Current session B event is accepted normally.
	updated, cmd := current.Update(setupEventMessage{
		session: sessionB,
		event: AccountSetupEvent{
			Kind:    AccountSetupFinished,
			Outcome: AccountSetupSucceeded,
		},
	})
	after := updated.(model)
	if cmd == nil || after.setupFlow != setupFlowJoining || after.setupPendingOutcome != AccountSetupSucceeded {
		t.Fatalf("active session B event was not accepted: flow=%d outcome=%d cmd=%v",
			after.setupFlow, after.setupPendingOutcome, cmd != nil)
	}
}

func TestSetupRuntimeBackspaceMultiByteUTF8ZeroesAllRemovedBytes(t *testing.T) {
	rt := newSetupRuntime()
	// ASCII (1 byte) + 2-byte + 3-byte + 4-byte UTF-8 runes.
	buf := make([]byte, 0, 16)
	buf = rt.appendInput(buf, []byte("a"))
	buf = rt.appendInput(buf, []byte("\u00e9"))     // 2 bytes
	buf = rt.appendInput(buf, []byte("\u20ac"))     // 3 bytes
	buf = rt.appendInput(buf, []byte("\U0001f600")) // 4 bytes
	backing := buf[:cap(buf)]

	// Remove 4-byte rune and check zeroing.
	buf = rt.backspaceInput(buf)
	if string(buf) != "a\u00e9\u20ac" {
		t.Fatalf("after 1st backspace got %q", string(buf))
	}
	for i := len(buf); i < 10; i++ {
		if backing[i] != 0 {
			t.Fatalf("removed 4-byte rune byte at %d was not zeroed: %d", i, backing[i])
		}
	}

	// Remove 3-byte rune.
	buf = rt.backspaceInput(buf)
	if string(buf) != "a\u00e9" {
		t.Fatalf("after 2nd backspace got %q", string(buf))
	}
	for i := len(buf); i < 10; i++ {
		if backing[i] != 0 {
			t.Fatalf("removed 3-byte rune byte at %d was not zeroed: %d", i, backing[i])
		}
	}

	// Remove 2-byte rune.
	buf = rt.backspaceInput(buf)
	if string(buf) != "a" {
		t.Fatalf("after 3rd backspace got %q", string(buf))
	}
	for i := len(buf); i < 10; i++ {
		if backing[i] != 0 {
			t.Fatalf("removed 2-byte rune byte at %d was not zeroed: %d", i, backing[i])
		}
	}

	// Remove final ASCII byte.
	buf = rt.backspaceInput(buf)
	if len(buf) != 0 {
		t.Fatalf("after 4th backspace got %q", string(buf))
	}
	for i := range 10 {
		if backing[i] != 0 {
			t.Fatalf("backing byte at %d was not zeroed: %d", i, backing[i])
		}
	}
}
