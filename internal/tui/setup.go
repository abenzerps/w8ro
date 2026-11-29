package tui

import (
	"context"
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/abenzerps/w8ro/internal/app"
	"github.com/charmbracelet/x/ansi"
)

const (
	accountSetupJoinTimeout    = 2 * time.Second
	setupBrowserFailedGuidance = "Browser could not be opened automatically. Use c to copy, or open this link:"
)

type AccountSetupProvider struct {
	ProviderID  string
	DisplayName string
	Kinds       []AccountSetupKind
}

type AccountSetupKind struct {
	Kind           string
	DisplayName    string
	ConnectionInfo app.ConnectionInfo
}

type AccountSetupRequest struct {
	ProviderID string
	Kind       string
	AccountID  string
}

type AccountSetupCoordinator interface {
	AccountSetupProviders() []AccountSetupProvider
	AccountSetupAvailable() bool
	StartAccountSetup(AccountSetupRequest) AccountSetupSession
}

type AccountSetupSession interface {
	NextAccountSetupEvent(context.Context) AccountSetupEvent
	SubmitAccountSetupInput([]byte)
	CancelAccountSetup()
	JoinAccountSetup(context.Context) AccountSetupOutcome
}

type AccountSetupEventKind uint8

const (
	AccountSetupPresentation AccountSetupEventKind = iota + 1
	AccountSetupInput
	AccountSetupFinished
)

type AccountSetupEvent struct {
	Kind                  AccountSetupEventKind
	Text                  string
	MaximumBytes          int
	NoEcho                bool
	Outcome               AccountSetupOutcome
	Facts                 []string
	BrowserAutoOpenFailed bool
}

type AccountSetupOutcome uint8

const (
	AccountSetupSucceeded AccountSetupOutcome = iota + 1
	AccountSetupCancelled
	AccountSetupInvalidInput
	AccountSetupReauthenticationRequired
	AccountSetupClientUpdateRequired
	AccountSetupTransient
	AccountSetupCompatibilityUpdateRequired
	AccountSetupUnavailable
	AccountSetupBuildUnavailable
)

type setupFlowState uint8

const (
	setupFlowNone setupFlowState = iota
	setupFlowProvider
	setupFlowKind
	setupFlowStarting
	setupFlowPresentation
	setupFlowInput
	setupFlowJoining
	setupFlowResult
	setupFlowInfo
)

type setupStartedMessage struct {
	requestID uint64
	session   AccountSetupSession
}

type setupEventMessage struct {
	session AccountSetupSession
	event   AccountSetupEvent
}

type setupJoinedMessage struct {
	outcome   AccountSetupOutcome
	completed bool
}

func startAccountSetupWithRuntime(
	coordinator AccountSetupCoordinator,
	request AccountSetupRequest,
	runtime *setupRuntime,
) tea.Cmd {
	var handle *setupStartHandle
	var requestID uint64
	if runtime != nil {
		handle = runtime.reserveStart()
		if handle == nil {
			return nil
		}
		requestID = handle.gen
	}
	return func() tea.Msg {
		if runtime != nil {
			if !runtime.tryEnterStart(handle) {
				return setupStartedMessage{requestID: requestID}
			}
			defer runtime.finishStart(handle)
		}
		if nilInterface(coordinator) || !validAccountSetupRequest(request) {
			return setupStartedMessage{requestID: requestID}
		}
		session := coordinator.StartAccountSetup(request)
		if runtime != nil && !nilInterface(session) {
			runtime.attachStartedSession(handle, session)
		}
		return setupStartedMessage{
			requestID: requestID,
			session:   session,
		}
	}
}

func waitAccountSetupEvent(session AccountSetupSession) tea.Cmd {
	return func() tea.Msg {
		if nilInterface(session) {
			return setupEventMessage{event: AccountSetupEvent{
				Kind:    AccountSetupFinished,
				Outcome: AccountSetupUnavailable,
			}}
		}
		ctx, cancel := context.WithTimeout(
			context.Background(),
			5*time.Minute,
		)
		defer cancel()
		event := session.NextAccountSetupEvent(ctx)
		if !validAccountSetupEvent(event) {
			event = AccountSetupEvent{
				Kind:    AccountSetupFinished,
				Outcome: AccountSetupUnavailable,
			}
		}
		return setupEventMessage{
			session: session,
			event:   event,
		}
	}
}

func submitAccountSetupInput(
	session AccountSetupSession,
	input []byte,
) tea.Cmd {
	return func() tea.Msg {
		if nilInterface(session) {
			clear(input)
			return setupEventMessage{event: AccountSetupEvent{
				Kind:    AccountSetupFinished,
				Outcome: AccountSetupUnavailable,
			}}
		}
		session.SubmitAccountSetupInput(input)
		return waitAccountSetupEvent(session)()
	}
}

func submitStagedAccountSetupInput(
	session AccountSetupSession,
	runtime *setupRuntime,
	token uint64,
) tea.Cmd {
	return func() tea.Msg {
		input := runtime.claimSubmitInput(token)
		if input == nil {
			return nil
		}
		return submitAccountSetupInput(session, input)()
	}
}

func joinAccountSetup(
	session AccountSetupSession,
	fallback AccountSetupOutcome,
) tea.Cmd {
	return func() tea.Msg {
		if nilInterface(session) {
			return setupJoinedMessage{outcome: fallback, completed: true}
		}
		ctx, cancel := context.WithTimeout(
			context.Background(),
			accountSetupJoinTimeout,
		)
		defer cancel()
		outcome := session.JoinAccountSetup(ctx)
		return setupJoinedMessage{
			outcome:   outcome,
			completed: ctx.Err() == nil && validAccountSetupOutcome(outcome),
		}
	}
}

func joinLateAccountSetup(
	session AccountSetupSession,
	runtime *setupRuntime,
) tea.Cmd {
	return func() tea.Msg {
		if nilInterface(session) {
			return nil
		}
		ctx, cancel := context.WithTimeout(
			context.Background(),
			accountSetupJoinTimeout,
		)
		defer cancel()
		outcome := session.JoinAccountSetup(ctx)
		if ctx.Err() == nil && validAccountSetupOutcome(outcome) {
			runtime.releaseSession(session)
		} else {
			runtime.markJoinUnverified()
		}
		return nil
	}
}

func validAccountSetupRequest(request AccountSetupRequest) bool {
	if !validSystemText(request.ProviderID) ||
		!validSystemText(request.Kind) {
		return false
	}
	return request.AccountID == "" || validSystemText(request.AccountID)
}

func validAccountSetupEvent(event AccountSetupEvent) bool {
	switch event.Kind {
	case AccountSetupPresentation:
		return validSystemText(event.Text)
	case AccountSetupInput:
		return validSystemText(event.Text) &&
			event.MaximumBytes > 0 &&
			event.MaximumBytes <= 65_535
	case AccountSetupFinished:
		if !validAccountSetupOutcome(event.Outcome) || len(event.Facts) > 4 {
			return false
		}
		for _, fact := range event.Facts {
			if !validSystemText(fact) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func validAccountSetupOutcome(outcome AccountSetupOutcome) bool {
	return outcome >= AccountSetupSucceeded &&
		outcome <= AccountSetupBuildUnavailable
}

func setupListPresentation(
	title string,
	lines []string,
	selection int,
) contextPresentation {
	if len(lines) == 0 {
		return contextPresentation{
			title: title,
			lines: []string{"Account setup is unavailable."},
		}
	}
	selected := clamp(selection, 0, len(lines)-1)
	return contextPresentation{
		title:        title,
		lines:        append([]string(nil), lines...),
		selectedLine: &selected,
	}
}

func setupAuthorizationContext(
	provider AccountSetupProvider,
	kind AccountSetupKind,
	detail string,
) string {
	parts := []string{provider.DisplayName, kind.DisplayName}
	if detail != "" {
		parts = append(parts, detail)
	}
	return "Authorizing: " + strings.Join(parts, " · ")
}

func setupAuthorizationLines(contextLine string, lines ...string) []string {
	presentation := make([]string, 0, len(lines)+1)
	if contextLine != "" {
		presentation = append(presentation, contextLine)
	}
	return append(presentation, lines...)
}

func setupAuthorizationDescriptor(
	providers []AccountSetupProvider,
	providerID string,
	kindID string,
) (AccountSetupProvider, AccountSetupKind) {
	provider := AccountSetupProvider{
		ProviderID:  providerID,
		DisplayName: providerID,
	}
	kind := AccountSetupKind{Kind: kindID, DisplayName: kindID}
	for _, candidate := range providers {
		if candidate.ProviderID != providerID {
			continue
		}
		provider = candidate
		for _, candidateKind := range candidate.Kinds {
			if candidateKind.Kind == kindID {
				kind = candidateKind
				break
			}
		}
		break
	}
	return provider, kind
}

func setupResultPresentation(
	outcome AccountSetupOutcome,
	facts []string,
) contextPresentation {
	text := "Account sign-in failed. Check the code, link, or account and try again."
	switch outcome {
	case AccountSetupSucceeded:
		text = "Account setup completed."
	case AccountSetupCancelled:
		text = "Account setup cancelled."
	case AccountSetupInvalidInput:
		text = "Authorization input is invalid. Start again with a valid code or link."
	case AccountSetupReauthenticationRequired:
		text = "Authorization was rejected. Try signing in again."
	case AccountSetupClientUpdateRequired:
		text = "client_update_required: This build can no longer authorize accounts. Update w8ro."
	case AccountSetupCompatibilityUpdateRequired:
		text = compatibilityUpdateGuidance
	case AccountSetupTransient:
		text = "Temporary error during sign-in. Wait a moment and try again."
	case AccountSetupBuildUnavailable:
		text = "This build cannot authorize accounts."
	case AccountSetupUnavailable:
		text = "Account sign-in failed. Check the code, link, or account and try again."
	}
	lines := append([]string(nil), facts...)
	if outcome != AccountSetupSucceeded || len(lines) == 0 {
		lines = append(lines, text)
	}
	return contextPresentation{
		title: "Account Setup",
		lines: lines,
	}
}

func (current *model) cancelSetupClipboard() {
	current.setupClipboardNotice = ""
	current.setupClipboardPending = false
	current.clipboard.cancelSource(clipboardURL)
	current.setupClipboardRequest++
}

func (current *model) clearSetupInput() {
	current.setupRuntime.clearInput(current.setupInput)
	current.setupInput = nil
}

func (current model) updateSetupStarted(message setupStartedMessage) (tea.Model, tea.Cmd) {
	staleStart := message.requestID != 0 && !current.setupRuntime.isCurrentStart(message.requestID)
	if current.setupFlow != setupFlowStarting || staleStart {
		if !nilInterface(message.session) {
			message.session.CancelAccountSetup()
			current.setupRuntime.trackDraining(message.session)
			return current, joinLateAccountSetup(message.session, current.setupRuntime)
		}
		return current, nil
	}
	if nilInterface(message.session) {
		current.setupFlow = setupFlowResult
		current.setupPendingOutcome = AccountSetupUnavailable
		current, command := current.reloadAvailability()
		return current.normalized(), command
	}
	if current.setupRuntime != nil && !current.setupRuntime.ownSession(message.session) {
		return current, joinLateAccountSetup(message.session, current.setupRuntime)
	}
	current.cancelSetupClipboard()
	current.setupSession = message.session
	return current.normalized(), waitAccountSetupEvent(message.session)
}

func (current model) updateSetupClipboardResult(message setupClipboardResultMessage) (tea.Model, tea.Cmd) {
	if !current.setupClipboardPending || !current.clipboard.nativeResultPending(clipboardURL, message.requestID) || message.requestID != current.setupClipboardRequest ||
		(current.setupFlow != setupFlowPresentation && current.setupFlow != setupFlowInput) ||
		current.setupOAuthURL == "" {
		return current, nil
	}
	current.setupClipboardPending = false
	if message.success {
		current.setupClipboardNotice = "url copied"
		return current.normalized(), scheduleClipboardToastDismiss(current.setupClipboardRequest)
	}
	if message.skipFallback && current.clipboardNoFallbackNotice != "" {
		current.setupClipboardNotice = current.clipboardNoFallbackNotice
		current.contextOffset = 0
		return current.normalized(), nil
	}
	current.setupClipboardNotice = clipboardFallbackNotice
	current.contextOffset = 0
	cmd := current.clipboard.fallback(clipboardURL, message.requestID, func() ([]byte, error) { return current.clipboardPayload(clipboardURL) })
	current.setupClipboardPending = cmd != nil
	return current.normalized(), cmd
}

func (current model) updateSetupClipboardToastDismiss(message setupClipboardToastDismissMessage) (tea.Model, tea.Cmd) {
	if message.requestID == current.setupClipboardRequest &&
		(current.setupFlow == setupFlowPresentation || current.setupFlow == setupFlowInput) &&
		current.setupClipboardNotice == "url copied" {
		current.setupClipboardNotice = ""
		return current.normalized(), nil
	}
	return current, nil
}

func (current model) updateSetupEvent(message setupEventMessage) (tea.Model, tea.Cmd) {
	if nilInterface(current.setupSession) ||
		(!nilInterface(message.session) && message.session != current.setupSession) ||
		(current.setupFlow != setupFlowStarting &&
			current.setupFlow != setupFlowPresentation &&
			current.setupFlow != setupFlowInput) {
		return current, nil
	}
	switch message.event.Kind {
	case AccountSetupPresentation:
		current.setupFlow = setupFlowPresentation
		current.setupPresentationText = message.event.Text
		if isHTTPSURL(message.event.Text) {
			if message.event.Text != current.setupOAuthURL {
				current.setupOAuthURL = message.event.Text
				current.clipboard.cancelSource(clipboardURL)
				current.setupClipboardRequest++
				current.setupClipboardPending = false
				current.setupClipboardNotice = ""
			}
		}
		current.setupBrowserFailed = message.event.BrowserAutoOpenFailed
		return current.normalized(), waitAccountSetupEvent(current.setupSession)
	case AccountSetupInput:
		current.clearSetupInput()
		current.setupFlow = setupFlowInput
		current.helpVisible = false
		current.setupInputPrompt = message.event.Text
		current.setupInputMaximum = message.event.MaximumBytes
		current.setupBrowserFailed = message.event.BrowserAutoOpenFailed
		current.setupInputNotice = ""
	case AccountSetupFinished:
		current.cancelSetupClipboard()
		current.setupFlow = setupFlowJoining
		current.setupPendingOutcome = message.event.Outcome
		current.setupOutcomeFacts = append(
			[]string(nil),
			message.event.Facts...,
		)
		return current.normalized(), joinAccountSetup(
			current.setupSession,
			message.event.Outcome,
		)
	}
	return current.normalized(), nil
}

func (current model) updateSetupJoined(message setupJoinedMessage) (tea.Model, tea.Cmd) {
	if current.setupFlow != setupFlowJoining {
		return current, nil
	}
	session := current.setupSession
	current.setupSession = nil
	current.clearSetupInput()
	if !message.completed {
		current.setupRuntime.markJoinUnverified()
		return current, tea.Quit
	}
	current.setupRuntime.releaseSession(session)
	if current.setupInterruptAfterJoin {
		return current, tea.Quit
	}
	current, availabilityCmd := current.reloadAvailability()
	if current.setupExitAfterJoin {
		current = current.resetAccountSetup()
		return current.backToRoot(), availabilityCmd
	}
	current.setupPendingOutcome = message.outcome
	current.setupFlow = setupFlowResult
	if message.outcome == AccountSetupSucceeded &&
		setupFactsCatalogReady(current.setupOutcomeFacts) {
		current.accountListNotice = "Account setup completed."
		if len(current.setupOutcomeFacts) > 0 {
			current.accountListNotice = strings.Join(
				current.setupOutcomeFacts,
				" · ",
			)
		}
		current = current.resetAccountSetup()
		current.screen = screenAccountsList
		current.accounts = accountsFact{state: accountsLoading}
		current.accountsRequest++
		current, activationCmd := current.triggerActivationAvailabilityLoad()
		return current.normalized(), tea.Batch(
			loadAccountsWithRequest(
				current.header.Accounts,
				accountsReadTimeout,
				current.accountsRequest,
			),
			activationCmd,
			availabilityCmd,
		)
	}
	return current.normalized(), availabilityCmd
}

func (current model) cancelAndJoinSetupSession(interrupt bool) (tea.Model, tea.Cmd) {
	if current.setupFlow == setupFlowJoining {
		if interrupt {
			current.setupInterruptAfterJoin = true
		} else {
			current.setupExitAfterJoin = true
		}
		return current.normalized(), nil
	}
	current.setupSession.CancelAccountSetup()
	current.setupFlow = setupFlowJoining
	current.setupPendingOutcome = AccountSetupCancelled
	if interrupt {
		current.setupInterruptAfterJoin = true
	} else {
		current.setupExitAfterJoin = true
	}
	current.cancelSetupClipboard()
	current.clearSetupInput()
	return current.normalized(), joinAccountSetup(
		current.setupSession,
		AccountSetupCancelled,
	)
}

func (current model) copySetupOAuthURL() (tea.Model, tea.Cmd) {
	if current.setupClipboardPending {
		return current, nil
	}
	current.cancelSetupClipboard()
	reqID := current.setupClipboardRequest
	writer := current.header.ClipboardWriter
	cmd := current.clipboard.start(
		clipboardURL,
		reqID,
		writer,
		current.clipboardNoFallbackNotice != "",
		func() ([]byte, error) { return current.clipboardPayload(clipboardURL) },
	)
	current.setupClipboardPending = cmd != nil
	return current.normalized(), cmd
}

func (current model) updateSetupInputKey(key tea.Key) (tea.Model, tea.Cmd) {
	switch {
	case key.Code == tea.KeyEnter:
		if len(current.setupInput) == 0 {
			return current, nil
		}
		if current.setupRuntime != nil {
			token, ok := current.setupRuntime.stageSubmitInput(current.setupInput)
			current.setupInput = nil
			if !ok {
				return current.normalized(), nil
			}
			current.setupFlow = setupFlowPresentation
			current.setupInputNotice = ""
			return current.normalized(), submitStagedAccountSetupInput(
				current.setupSession,
				current.setupRuntime,
				token,
			)
		}
		input := current.setupInput
		current.setupInput = nil
		current.setupFlow = setupFlowPresentation
		current.setupInputNotice = ""
		return current.normalized(), submitAccountSetupInput(
			current.setupSession,
			input,
		)
	case key.Code == tea.KeyBackspace:
		if current.setupClipboardNotice == "url copied" {
			current.setupClipboardNotice = ""
		}
		if len(current.setupInput) > 0 {
			current.setupInput = current.setupRuntime.backspaceInput(current.setupInput)
			current.setupInputNotice = ""
		}
	case printableSearchText(key.Text):
		if current.setupClipboardNotice == "url copied" {
			current.setupClipboardNotice = ""
		}
		if len(current.setupInput)+len(key.Text) <= current.setupInputMaximum {
			current.setupInput = current.setupRuntime.appendInput(
				current.setupInput,
				[]byte(key.Text),
			)
			current.setupInputNotice = ""
		} else {
			current.setupInputNotice = "Input exceeds maximum length."
		}
	}
	current.contextOffset = 0
	return current.normalized(), nil
}

func (current model) updateAccountSetupKey(
	message tea.KeyPressMsg,
) (tea.Model, tea.Cmd) {
	key := message.Key()
	if message.String() == "ctrl+c" {
		if !nilInterface(current.setupSession) {
			return current.cancelAndJoinSetupSession(true)
		}
		current.setupRuntime.cancelPendingStart()
		current.clearSetupInput()
		return current, tea.Quit
	}
	if current.helpVisible {
		return current.updateHelpModalKey(message)
	}
	if (current.setupFlow == setupFlowPresentation || current.setupFlow == setupFlowInput) &&
		key.Code == 'c' && key.Text == "c" && key.Mod == 0 {
		if isHTTPSURL(current.setupOAuthURL) {
			return current.copySetupOAuthURL()
		}
		if current.setupFlow == setupFlowPresentation {
			return current, nil
		}
	}
	if key.Text == "?" && current.setupFlow != setupFlowInput {
		current.helpVisible = true
		current.helpReturnFocus = current.focus
		current.focus = focusContext
		current.contextOffset = 0
		return current.normalized(), nil
	}
	if current.setupFlow == setupFlowInfo {
		return current.updateConnectionInfoKey(message)
	}
	if isEscapeKey(key) {
		if !nilInterface(current.setupSession) {
			return current.cancelAndJoinSetupSession(false)
		}
		current = current.resetAccountSetup()
		return current.backToRoot(), nil
	}
	if current.setupFlow == setupFlowProvider || current.setupFlow == setupFlowKind {
		return current.updateSetupSelectionKey(message)
	}

	switch current.setupFlow {
	case setupFlowInput:
		return current.updateSetupInputKey(key)
	case setupFlowResult:
		if key.Code == tea.KeyEnter {
			return current.resetAccountSetup(), nil
		}
	}
	current.contextOffset = 0
	return current.normalized(), nil
}

// updateSetupSelectionKey keeps provider/kind navigation separate from session input.
func (current model) updateSetupSelectionKey(message tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	key := message.Key()
	switch current.setupFlow {
	case setupFlowProvider:
		providers := current.header.AccountSetup.AccountSetupProviders()
		if len(providers) == 0 {
			return current, nil
		}
		switch {
		case key.Code == tea.KeyUp || key.Text == "w":
			current.setupProviderSelection--
		case key.Code == tea.KeyDown || key.Text == "s":
			current.setupProviderSelection++
		case key.Code == tea.KeyEnter:
			current.setupKindSelection = 0
			if kinds := current.selectedSetupProvider().Kinds; len(kinds) == 1 && !kinds[0].ConnectionInfo.IsZero() {
				return current.prepareSelectedAccountSetup()
			}
			current.setupFlow = setupFlowKind
			return current.normalized(), nil
		default:
			return current, nil
		}
		current.setupProviderSelection = clamp(
			current.setupProviderSelection,
			0,
			len(providers)-1,
		)
	case setupFlowKind:
		kinds := current.selectedSetupProvider().Kinds
		if len(kinds) == 0 {
			return current, nil
		}
		switch {
		case key.Code == tea.KeyUp || key.Text == "w":
			current.setupKindSelection--
		case key.Code == tea.KeyDown || key.Text == "s":
			current.setupKindSelection++
		case key.Code == tea.KeyEnter:
			return current.prepareSelectedAccountSetup()
		default:
			return current, nil
		}
		current.setupKindSelection = clamp(
			current.setupKindSelection,
			0,
			len(kinds)-1,
		)
	}
	current.contextOffset = 0
	return current.normalized(), nil
}

func (current model) accountSetupPresentation() contextPresentation {
	provider := current.selectedSetupProvider()
	switch current.setupFlow {
	case setupFlowProvider:
		providers := current.header.AccountSetup.AccountSetupProviders()
		lines := make([]string, len(providers))
		for index := range providers {
			lines[index] = providers[index].DisplayName
		}
		return setupListPresentation(
			"Add Account",
			lines,
			current.setupProviderSelection,
		)
	case setupFlowKind:
		lines := make([]string, len(provider.Kinds))
		for index := range provider.Kinds {
			lines[index] = provider.Kinds[index].DisplayName
		}
		return setupListPresentation(
			provider.DisplayName,
			lines,
			current.setupKindSelection,
		)
	case setupFlowInfo:
		return current.connectionInfoPresentation()
	case setupFlowStarting:
		return contextPresentation{
			title: "Authorization",
			lines: setupAuthorizationLines(
				current.setupAuthorizationContext,
				"Starting account setup…",
			),
		}
	case setupFlowPresentation:
		lines := []string{}
		var unpadded map[int]bool
		if current.setupAuthorizationContext != "" {
			lines = append(lines, current.setupAuthorizationContext)
		}
		lines = current.appendSetupClipboardNotice(lines)
		lines, unpadded = current.appendSetupOAuthURL(
			lines,
			unpadded,
			setupBrowserFailedGuidance,
		)
		if current.setupPresentationText != "" && current.setupPresentationText != current.setupOAuthURL {
			lines = append(lines, current.setupPresentationText)
		}
		return contextPresentation{
			title:         "Authorization",
			lines:         lines,
			unpaddedLines: unpadded,
		}
	case setupFlowInput:
		lines := []string{}
		var unpadded map[int]bool
		if current.setupAuthorizationContext != "" {
			lines = append(lines, current.setupAuthorizationContext)
		}
		lines = current.appendSetupClipboardNotice(lines)
		lines, unpadded = current.appendSetupOAuthURL(
			lines,
			unpadded,
			setupBrowserFailedGuidance,
		)
		if current.setupInputPrompt != "" {
			lines = append(lines, current.setupInputPrompt)
		}
		inputLen, count := current.setupRuntime.inputRuneCount(current.setupInput)
		if inputLen == 0 {
			lines = append(lines, "Authorization code or link...")
		} else {
			unit := "characters"
			if count == 1 {
				unit = "character"
			}
			bullet := "••••••"
			if current.styles.plainTextFallback {
				bullet = "******"
			}
			lines = append(lines, fmt.Sprintf("%s %d %s", bullet, count, unit))
		}
		if current.setupInputNotice != "" {
			lines = append(lines, current.setupInputNotice)
		}
		lines = append(lines, "Press Enter to submit.")
		return contextPresentation{
			title:         "Authorization",
			lines:         lines,
			unpaddedLines: unpadded,
		}
	case setupFlowJoining:
		return contextPresentation{
			title: "Account Setup",
			lines: []string{"Closing account setup…"},
		}
	case setupFlowResult:
		return setupResultPresentation(
			current.setupPendingOutcome,
			current.setupOutcomeFacts,
		)
	default:
		return contextPresentation{title: "Account Setup"}
	}
}

func (current model) appendSetupClipboardNotice(lines []string) []string {
	if current.setupClipboardNotice == "" || current.setupClipboardNotice == "url copied" {
		return lines
	}
	return append(lines, wrapClipboardNotice(current.setupClipboardNotice, current.contextContentWidth())...)
}

func (current model) appendSetupOAuthURL(
	lines []string,
	unpadded map[int]bool,
	browserFailedGuidance string,
) ([]string, map[int]bool) {
	if !current.setupBrowserFailed {
		if current.setupOAuthURL != "" {
			lines = append(lines, "OAuth URL: "+current.formatOAuthURL(current.setupOAuthURL))
		}
		return lines, unpadded
	}
	if browserFailedGuidance != "" {
		wrapped := ansi.Wrap(browserFailedGuidance, max(current.contextContentWidth(), 1), "")
		lines = append(lines, strings.Split(wrapped, "\n")...)
	}
	if current.setupOAuthURL == "" {
		return lines, unpadded
	}
	chunkWidth := current.layout.Width
	if chunkWidth <= 0 {
		chunkWidth = len(current.setupOAuthURL)
	}
	if unpadded == nil {
		unpadded = make(map[int]bool)
	}
	for offset := 0; offset < len(current.setupOAuthURL); offset += chunkWidth {
		end := min(offset+chunkWidth, len(current.setupOAuthURL))
		chunk := current.setupOAuthURL[offset:end]
		unpadded[len(lines)] = true
		lines = append(lines, current.styles.hyperlink(current.setupOAuthURL, chunk))
	}
	return lines, unpadded
}

func (current model) formatOAuthURL(rawURL string) string {
	const prefix = "OAuth URL: "
	prefixWidth := lipgloss.Width(prefix)
	contentWidth := current.contextContentWidth()
	availableWidth := max(contentWidth-prefixWidth, 10)
	preview := truncateModelText(rawURL, availableWidth)
	return current.styles.hyperlink(rawURL, preview)
}

func (current model) accountSetupKeyHints() []keyHint {
	switch current.setupFlow {
	case setupFlowInfo:
		return connectionInfoKeyHints()
	case setupFlowProvider, setupFlowKind:
		return []keyHint{
			{key: "↑/↓", action: "Select"},
			{key: "Enter", action: "Continue"},
			{key: "Esc", action: "Back", footerMustShow: true},
		}
	case setupFlowPresentation:
		hints := []keyHint{}
		if current.setupOAuthURL != "" {
			hints = append(hints, keyHint{key: "c", action: "Copy URL"})
		}
		hints = append(hints,
			keyHint{key: "Esc", action: "Cancel"},
			keyHint{
				key:            "ctrl+c",
				action:         "Interrupt",
				footerMustShow: true,
			},
		)
		return hints
	case setupFlowInput:
		hints := []keyHint{}
		if current.setupOAuthURL != "" {
			hints = append(hints, keyHint{key: "c", action: "Copy URL"})
		}
		hints = append(hints,
			keyHint{key: "Type", action: "Input"},
			keyHint{key: "Backspace", action: "Delete"},
			keyHint{key: "Enter", action: "Submit"},
			keyHint{key: "Esc", action: "Cancel", footerMustShow: true},
			keyHint{
				key:            "ctrl+c",
				action:         "Interrupt",
				footerMustShow: true,
			},
		)
		return hints
	case setupFlowResult:
		return []keyHint{
			{key: "Enter", action: "Back"},
			{key: "Esc", action: "Back", footerMustShow: true},
		}
	default:
		return []keyHint{
			{key: "Esc", action: "Cancel"},
			{
				key:            "ctrl+c",
				action:         "Interrupt",
				footerMustShow: true,
			},
		}
	}
}
