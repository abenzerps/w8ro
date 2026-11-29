package main

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/providers"
	"github.com/abenzerps/w8ro/internal/tui"
)

type tuiAccountsSource interface {
	List(context.Context) ([]app.AccountFact, error)
}

type tuiAccountReadinessSource interface {
	Readiness(context.Context) ([]app.AccountReadinessFact, error)
}

type tuiAccountsAdapter struct {
	source        tuiAccountsSource
	readiness     tuiAccountReadinessSource
	providerNames map[string]string
}

type accountListEntry struct {
	AccountID       accounts.AccountID
	DisplayLabel    string
	ProviderID      accounts.ProviderID
	Kind            accounts.AccountKind
	Enabled         bool
	Authentication  app.AccountAuthenticationReadiness
	Setup           app.AccountSetupReadiness
	ActivationReady bool
}

func mergeAccountReadiness(
	facts []app.AccountFact,
	readinessFacts []app.AccountReadinessFact,
) ([]accountListEntry, bool) {
	readinessByAccount := make(
		map[string]app.AccountReadinessFact,
		len(readinessFacts),
	)
	for _, readiness := range readinessFacts {
		key := readiness.AccountID.String()
		if readiness.AccountID.Validate() != nil ||
			(readiness.Authentication != app.AccountAuthenticationReady &&
				readiness.Authentication != app.AccountAuthenticationActionRequired) ||
			(readiness.Setup != app.AccountSetupReady &&
				readiness.Setup != app.AccountSetupActionRequired) {
			return nil, false
		}
		if _, duplicate := readinessByAccount[key]; duplicate {
			return nil, false
		}
		readinessByAccount[key] = readiness
	}
	entries := make([]accountListEntry, len(facts))
	for index, fact := range facts {
		if fact.AccountID.Validate() != nil ||
			fact.ProviderID.Validate() != nil ||
			fact.Kind.Validate() != nil {
			return nil, false
		}
		readiness, present := readinessByAccount[fact.AccountID.String()]
		if !present || readiness.Enabled != fact.Enabled {
			return nil, false
		}
		entries[index] = accountListEntry{
			AccountID:       fact.AccountID,
			DisplayLabel:    readiness.DisplayLabel,
			ProviderID:      fact.ProviderID,
			Kind:            fact.Kind,
			Enabled:         fact.Enabled,
			Authentication:  readiness.Authentication,
			Setup:           readiness.Setup,
			ActivationReady: readiness.ActivationReady,
		}
	}
	if len(readinessByAccount) != len(entries) {
		return nil, false
	}
	return entries, true
}

func (adapter tuiAccountsAdapter) ReadAccounts(
	ctx context.Context,
) ([]tui.AccountRow, error) {
	if adapter.source == nil || adapter.readiness == nil ||
		ctx == nil || ctx.Err() != nil {
		return nil, errTUIFactUnavailable
	}
	facts, err := adapter.source.List(ctx)
	if err != nil {
		return nil, errTUIFactUnavailable
	}
	readinessFacts, err := adapter.readiness.Readiness(ctx)
	if err != nil {
		return nil, errTUIFactUnavailable
	}
	entries, ok := mergeAccountReadiness(facts, readinessFacts)
	if !ok {
		return nil, errTUIFactUnavailable
	}
	rows := make([]tui.AccountRow, len(entries))
	for index, entry := range entries {
		rows[index] = tui.AccountRow{
			AccountID:           entry.AccountID.String(),
			DisplayLabel:        entry.DisplayLabel,
			ProviderID:          entry.ProviderID.String(),
			ProviderDisplayName: tuiProviderName(adapter.providerNames, entry.ProviderID.String()),
			Kind:                entry.Kind.String(),
			Enabled:             entry.Enabled,
			Authentication:      string(entry.Authentication),
			Setup:               string(entry.Setup),
			ActivationReady:     entry.ActivationReady,
		}
	}
	return rows, nil
}

type tuiAccountActionsAdapter struct {
	source                  accountCommandService
	refresh                 modelsComposer
	refreshAvailable        bool
	refreshBuildUnavailable bool
}

func (adapter tuiAccountActionsAdapter) ExecuteAccountAction(
	ctx context.Context,
	action tui.AccountAction,
	accountID string,
) tui.AccountActionOutcome {
	if adapter.source == nil || ctx == nil || ctx.Err() != nil {
		return tui.AccountActionAccountUnavailable
	}
	parsed, err := accounts.ParseAccountID(accountID)
	if err != nil {
		return tui.AccountActionAccountUnavailable
	}
	switch action {
	case tui.AccountActionEnable:
		err = adapter.source.Enable(ctx, parsed)
	case tui.AccountActionDisable:
		err = adapter.source.Disable(ctx, parsed)
	case tui.AccountActionPrefer:
		err = adapter.source.Activate(ctx, parsed)
	case tui.AccountActionDelete:
		err = adapter.source.Delete(ctx, parsed)
	case tui.AccountActionRefreshModels:
		if !adapter.refreshAvailable || adapter.refresh == nil {
			return tui.AccountActionRefreshUnavailable
		}
		service, cleanup, composeErr := adapter.refresh.ComposeRefresh(ctx)
		if composeErr != nil || service == nil || cleanup == nil {
			if cleanup != nil {
				_ = runModelsRefreshCleanup(ctx, cleanup)
			}
			return tui.AccountActionRefreshUnavailable
		}
		result := service.RefreshOutcome(ctx, &parsed)
		cleanupErr := runModelsRefreshCleanup(ctx, cleanup)
		if result.Validate() != nil || cleanupErr != nil {
			return tui.AccountActionRefreshUnavailable
		}
		switch result.Outcome() {
		case app.ModelRefreshOutcomeCompatibilityUpdateRequired:
			return tui.AccountActionCompatibilityUpdateRequired
		case app.ModelRefreshOutcomeRefreshed:
			return tui.AccountActionSucceeded
		default:
			return tui.AccountActionRefreshUnavailable
		}
	default:
		return tui.AccountActionAccountUnavailable
	}
	if err == nil {
		return tui.AccountActionSucceeded
	}
	switch normalizeAccountCommandError(err) {
	case codeTransient:
		return tui.AccountActionTransient
	case codeRuntimeUnavailable:
		return tui.AccountActionRuntimeUnavailable
	default:
		return tui.AccountActionAccountUnavailable
	}
}

func (adapter tuiAccountActionsAdapter) AccountActionCapabilities() tui.AccountActionCapabilities {
	available := adapter.refreshAvailable && adapter.refresh != nil
	return tui.AccountActionCapabilities{
		RefreshModels:                 available,
		RefreshModelsBuildUnavailable: !available && adapter.refreshBuildUnavailable,
	}
}

type unavailableTUIAccounts struct{}

func (unavailableTUIAccounts) ReadAccounts(
	context.Context,
) ([]tui.AccountRow, error) {
	return nil, errTUIFactUnavailable
}

type unavailableTUIAccountActions struct{}

func (unavailableTUIAccountActions) ExecuteAccountAction(
	context.Context,
	tui.AccountAction,
	string,
) tui.AccountActionOutcome {
	return tui.AccountActionAccountUnavailable
}

func (unavailableTUIAccountActions) AccountActionCapabilities() tui.AccountActionCapabilities {
	return tui.AccountActionCapabilities{}
}

const (
	browserOpenTimeout         = 2 * time.Second
	browserOpenerFastFailGrace = 100 * time.Millisecond
)

var errTUIBrowserFailed = errors.New("tui_browser_open_failed")

type (
	tuiBrowserOpener  func(context.Context, string) error
	tuiBrowserLaunch  func(context.Context) error
	tuiBrowserStarter func(context.Context, string) (tuiBrowserLaunch, error)
)

type tuiAccountSetupAdapter struct {
	providers      []tui.AccountSetupProvider
	available      bool
	browserOpener  tuiBrowserOpener
	browserStarter tuiBrowserStarter
	compose        func(context.Context, app.SetupInteraction) (
		accountCommandService,
		accountServiceCleanup,
		error,
	)
}

func (adapter tuiAccountSetupAdapter) AccountSetupProviders() []tui.AccountSetupProvider {
	result := make([]tui.AccountSetupProvider, len(adapter.providers))
	for index, provider := range adapter.providers {
		result[index] = provider
		result[index].Kinds = append(
			[]tui.AccountSetupKind(nil),
			provider.Kinds...,
		)
	}
	return result
}

func (adapter tuiAccountSetupAdapter) AccountSetupAvailable() bool {
	return adapter.available && adapter.compose != nil
}

func (adapter tuiAccountSetupAdapter) StartAccountSetup(
	request tui.AccountSetupRequest,
) tui.AccountSetupSession {
	if !adapter.AccountSetupAvailable() {
		return nil
	}
	session := newTUIAccountSetupSession(
		adapter.compose,
		request,
		adapter.browserOpener,
		adapter.browserStarter,
	)
	return session
}

type tuiAccountSetupSession struct {
	ctx            context.Context
	cancel         context.CancelFunc
	events         chan tui.AccountSetupEvent
	inputs         chan []byte
	done           chan struct{}
	cancelMu       sync.Once
	mu             sync.Mutex
	closed         bool
	outcome        tui.AccountSetupOutcome
	browserOnce    sync.Once
	browserOpener  tuiBrowserOpener
	browserStarter tuiBrowserStarter
	browserFailed  bool
	browserDone    chan struct{}
	browserCancel  context.CancelFunc
}

func newTUIAccountSetupSession(
	compose func(context.Context, app.SetupInteraction) (
		accountCommandService,
		accountServiceCleanup,
		error,
	),
	request tui.AccountSetupRequest,
	browserOpener tuiBrowserOpener,
	browserStarter tuiBrowserStarter,
) *tuiAccountSetupSession {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	session := &tuiAccountSetupSession{
		ctx:            ctx,
		cancel:         cancel,
		events:         make(chan tui.AccountSetupEvent, 1),
		inputs:         make(chan []byte, 1),
		done:           make(chan struct{}),
		browserOpener:  browserOpener,
		browserStarter: browserStarter,
	}
	go session.run(compose, request)
	return session
}

func (session *tuiAccountSetupSession) run(
	compose func(context.Context, app.SetupInteraction) (
		accountCommandService,
		accountServiceCleanup,
		error,
	),
	request tui.AccountSetupRequest,
) {
	outcome := tui.AccountSetupUnavailable
	defer func() {
		if recover() != nil {
			outcome = tui.AccountSetupUnavailable
		}
		session.mu.Lock()
		session.outcome = outcome
		session.closed = true
		session.drainInputsLocked()
		browserDone := session.browserDone
		browserCancel := session.browserCancel
		session.mu.Unlock()
		session.cancel()
		if browserCancel != nil {
			browserCancel()
		}
		if browserDone != nil {
			<-browserDone
		}
		close(session.done)
	}()
	service, cleanup, err := compose(session.ctx, session)
	if err != nil || service == nil || cleanup == nil {
		if isBuildProfilesUnbound(err) {
			outcome = tui.AccountSetupBuildUnavailable
		}
		return
	}
	defer cleanup()
	var readiness app.AccountLifecycleOutcome
	switch {
	case request.AccountID != "":
		accountID, parseErr := accounts.ParseAccountID(request.AccountID)
		if parseErr != nil {
			outcome = tui.AccountSetupInvalidInput
			break
		}
		readiness, err = service.Reauthenticate(session.ctx, accountID)
	default:
		providerID, providerErr := accounts.ParseProviderID(request.ProviderID)
		kind, kindErr := accounts.ParseAccountKind(request.Kind)
		if providerErr != nil || kindErr != nil {
			outcome = tui.AccountSetupInvalidInput
			break
		}
		addRequest, requestErr := app.NewAddAccountRequest(kind)
		if requestErr != nil {
			outcome = tui.AccountSetupInvalidInput
			break
		}
		readiness, err = service.Add(session.ctx, providerID, addRequest)
	}
	if outcome != tui.AccountSetupInvalidInput {
		if err == nil {
			outcome = tui.AccountSetupSucceeded
		} else if session.ctx.Err() != nil {
			outcome = tui.AccountSetupCancelled
		} else if isBuildProfilesUnbound(err) {
			outcome = tui.AccountSetupBuildUnavailable
		} else if err.Error() == codeInvalidArguments {
			outcome = tui.AccountSetupInvalidInput
		} else {
			switch normalizeAccountCommandError(err) {
			case codeScopeUnavailable:
				outcome = tui.AccountSetupInvalidInput
			case codeReauthRequired:
				outcome = tui.AccountSetupReauthenticationRequired
			case codeClientUpdateRequired:
				outcome = tui.AccountSetupClientUpdateRequired
			case codeCompatibilityUpdateRequired:
				outcome = tui.AccountSetupCompatibilityUpdateRequired
			case codeTransient:
				outcome = tui.AccountSetupTransient
			default:
				outcome = tui.AccountSetupUnavailable
			}
		}
	}
	select {
	case session.events <- tui.AccountSetupEvent{
		Kind:    tui.AccountSetupFinished,
		Outcome: outcome,
		Facts:   accountReadinessLines(readiness),
	}:
	case <-session.ctx.Done():
	}
}

func (session *tuiAccountSetupSession) markBrowserFailed() {
	session.mu.Lock()
	session.browserFailed = true
	session.mu.Unlock()
}

func callBrowserStarterSafely(
	starter tuiBrowserStarter,
	ctx context.Context,
	rawURL string,
) (wait tuiBrowserLaunch, err error) {
	defer func() {
		if recover() != nil {
			wait = nil
			err = errTUIBrowserFailed
		}
	}()
	return starter(ctx, rawURL)
}

func (session *tuiAccountSetupSession) launchBrowserOnce(
	ctx context.Context,
	rawURL string,
) {
	if starter := session.browserStarter; starter != nil {
		openCtx, openCancel := context.WithTimeout(session.ctx, browserOpenTimeout)
		wait, err := callBrowserStarterSafely(starter, openCtx, rawURL)
		if err != nil {
			openCancel()
			session.markBrowserFailed()
			return
		}
		if wait == nil {
			openCancel()
			return
		}
		done := make(chan struct{})
		session.mu.Lock()
		session.browserDone = done
		session.browserCancel = openCancel
		session.mu.Unlock()
		go func() {
			defer close(done)
			defer openCancel()
			defer func() {
				if recover() != nil {
					session.markBrowserFailed()
				}
			}()
			if waitErr := wait(openCtx); waitErr != nil {
				session.markBrowserFailed()
			}
		}()
		return
	}

	opener := session.browserOpener
	if opener == nil {
		session.markBrowserFailed()
		return
	}
	openCtx, openCancel := context.WithTimeout(session.ctx, browserOpenTimeout)
	done := make(chan struct{})
	started := make(chan struct{})
	finished := make(chan struct{})
	session.mu.Lock()
	session.browserDone = done
	session.browserCancel = openCancel
	session.mu.Unlock()
	go func() {
		defer close(done)
		defer openCancel()
		var err error
		defer func() {
			if recover() != nil {
				err = errTUIBrowserFailed
			}
			if err != nil {
				session.markBrowserFailed()
			}
			close(finished)
		}()
		close(started)
		err = opener(openCtx, rawURL)
	}()
	select {
	case <-started:
	case <-ctx.Done():
		return
	case <-session.ctx.Done():
		return
	}
	timer := time.NewTimer(browserOpenerFastFailGrace)
	defer timer.Stop()
	select {
	case <-finished:
	case <-timer.C:
	case <-ctx.Done():
	case <-session.ctx.Done():
	}
}

func (session *tuiAccountSetupSession) Present(
	ctx context.Context,
	presentation app.SetupPresentation,
) error {
	if session == nil || ctx == nil || presentation.Validate() != nil {
		return commandError(codeAccountUnavailable)
	}
	text := presentation.Text()
	if isHTTPSURL(text) {
		session.browserOnce.Do(func() {
			session.launchBrowserOnce(ctx, text)
		})
	}
	session.mu.Lock()
	failed := session.browserFailed
	session.mu.Unlock()

	select {
	case session.events <- tui.AccountSetupEvent{
		Kind:                  tui.AccountSetupPresentation,
		Text:                  text,
		BrowserAutoOpenFailed: failed,
	}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-session.ctx.Done():
		return session.ctx.Err()
	}
}

func (session *tuiAccountSetupSession) ReadInput(
	ctx context.Context,
	request app.SetupInputRequest,
) ([]byte, error) {
	if session == nil || ctx == nil || request.Validate() != nil {
		return nil, commandError(codeAccountUnavailable)
	}
	session.mu.Lock()
	failed := session.browserFailed
	session.mu.Unlock()

	select {
	case session.events <- tui.AccountSetupEvent{
		Kind:                  tui.AccountSetupInput,
		Text:                  request.Prompt().Text(),
		MaximumBytes:          int(request.MaximumBytes()),
		NoEcho:                request.Mode() == app.SetupInputNoEcho,
		BrowserAutoOpenFailed: failed,
	}:
	case <-ctx.Done():
		session.drainInputs()
		return nil, ctx.Err()
	case <-session.ctx.Done():
		session.drainInputs()
		return nil, session.ctx.Err()
	}
	select {
	case input := <-session.inputs:
		if len(input) == 0 || len(input) > int(request.MaximumBytes()) {
			clear(input)
			return nil, commandError(codeInvalidArguments)
		}
		return input, nil
	case <-ctx.Done():
		session.drainInputs()
		return nil, ctx.Err()
	case <-session.ctx.Done():
		session.drainInputs()
		return nil, session.ctx.Err()
	}
}

func (session *tuiAccountSetupSession) NextAccountSetupEvent(
	ctx context.Context,
) tui.AccountSetupEvent {
	if session == nil || ctx == nil {
		return tui.AccountSetupEvent{}
	}
	select {
	case event := <-session.events:
		return event
	case <-session.done:
		select {
		case event := <-session.events:
			return event
		default:
		}
		session.mu.Lock()
		outcome := session.outcome
		session.mu.Unlock()
		return tui.AccountSetupEvent{
			Kind:    tui.AccountSetupFinished,
			Outcome: outcome,
		}
	case <-ctx.Done():
		return tui.AccountSetupEvent{}
	}
}

func (session *tuiAccountSetupSession) drainInputsLocked() {
	if session.inputs == nil {
		return
	}
	for {
		select {
		case pending := <-session.inputs:
			clear(pending)
		default:
			return
		}
	}
}

func (session *tuiAccountSetupSession) drainInputs() {
	if session == nil {
		return
	}
	session.mu.Lock()
	session.drainInputsLocked()
	session.mu.Unlock()
}

func (session *tuiAccountSetupSession) SubmitAccountSetupInput(input []byte) {
	if session == nil {
		clear(input)
		return
	}
	session.mu.Lock()
	if session.closed || session.ctx == nil || session.ctx.Err() != nil || session.inputs == nil {
		session.mu.Unlock()
		clear(input)
		return
	}
	select {
	case session.inputs <- input:
		session.mu.Unlock()
	default:
		session.mu.Unlock()
		clear(input)
	}
}

func (session *tuiAccountSetupSession) CancelAccountSetup() {
	if session == nil {
		return
	}
	session.mu.Lock()
	session.closed = true
	session.drainInputsLocked()
	session.mu.Unlock()
	if session.cancel != nil {
		session.cancelMu.Do(session.cancel)
	}
}

func (session *tuiAccountSetupSession) JoinAccountSetup(
	ctx context.Context,
) tui.AccountSetupOutcome {
	if session == nil || ctx == nil {
		return 0
	}
	select {
	case <-session.done:
		session.mu.Lock()
		defer session.mu.Unlock()
		return session.outcome
	case <-ctx.Done():
		return 0
	}
}

func composeTUIAccountSetup() tui.AccountSetupCoordinator {
	descriptors, err := providers.LifecycleDescriptors()
	if err != nil {
		return tuiAccountSetupAdapter{}
	}
	setupProviders, err := tuiAccountSetupProviders(descriptors)
	if err != nil {
		return tuiAccountSetupAdapter{}
	}
	available := tuiModelsRefreshCapabilityAvailable()
	return tuiAccountSetupAdapter{
		providers:      setupProviders,
		available:      available,
		browserOpener:  defaultTUIBrowserOpener,
		browserStarter: startDefaultTUIBrowser,
		compose: func(ctx context.Context, interaction app.SetupInteraction) (
			accountCommandService,
			accountServiceCleanup,
			error,
		) {
			if !available {
				return nil, nil, buildProfilesUnboundError{}
			}
			if interaction == nil {
				return nil, nil, commandError(codeAccountUnavailable)
			}
			home, err := os.UserHomeDir()
			if err != nil {
				return nil, nil, commandError(codeAccountUnavailable)
			}
			profiles, present := resolveBoundProfiles()
			if !present || profiles == nil || profiles.Validate() != nil {
				if profiles != nil {
					profiles.Dispose()
				}
				return nil, nil, buildProfilesUnboundError{}
			}
			defer profiles.Dispose()
			return composeProductionOAuthAccountService(
				ctx,
				home,
				profiles,
				http.DefaultTransport,
				rand.Reader,
				interaction,
			)
		},
	}
}

func isHTTPSURL(raw string) bool {
	if strings.ContainsAny(raw, "\r\n\t\x00 ") {
		return false
	}
	if !strings.HasPrefix(raw, "https://") || len(raw) <= len("https://") {
		return false
	}
	parsed, err := url.ParseRequestURI(raw)
	if err != nil {
		return false
	}
	if parsed.Scheme != "https" || parsed.Host == "" || parsed.Hostname() == "" {
		return false
	}
	if parsed.User != nil {
		return false
	}
	return true
}

func titleSetupIdentifier(value string) string {
	if value == "" {
		return value
	}
	return strings.ToUpper(value[:1]) + value[1:]
}

// tuiAccountSetupProviders projects static add-capable provider targets for TUI
// presentation only; runtime authorization stays in the assembled lifecycle.
func tuiAccountSetupProviders(descriptors []app.ProviderDescriptor) ([]tui.AccountSetupProvider, error) {
	targets, err := setupAccountTargets(descriptors)
	if err != nil {
		return nil, err
	}
	result := make([]tui.AccountSetupProvider, 0, len(descriptors))
	byProvider := make(map[string]int, len(descriptors))
	for _, target := range targets {
		providerID := target.ProviderID.String()
		index, exists := byProvider[providerID]
		if !exists {
			index = len(result)
			byProvider[providerID] = index
			result = append(result, tui.AccountSetupProvider{
				ProviderID:  providerID,
				DisplayName: target.DisplayName,
			})
		}
		kindID := target.Kind.String()
		result[index].Kinds = append(result[index].Kinds, tui.AccountSetupKind{
			Kind:           kindID,
			DisplayName:    titleSetupIdentifier(kindID),
			ConnectionInfo: target.ConnectionInfo,
		})
	}
	return result, nil
}

type tuiAccountComposer interface {
	Compose(
		context.Context,
		accountInvocation,
		io.Reader,
		io.Writer,
	) (accountCommandService, accountServiceCleanup, error)
}

func composeTUIAccounts(
	ctx context.Context,
	composer tuiAccountComposer,
	readiness tuiAccountReadinessSource,
	refresh modelsComposer,
	refreshAvailable bool,
) (
	tui.AccountsReader,
	tui.AccountActionExecutor,
	accountServiceCleanup,
) {
	return composeTUIAccountsWithAvailability(
		ctx,
		composer,
		readiness,
		refresh,
		refreshAvailable,
		false,
	)
}

func composeTUIAccountsWithAvailability(
	ctx context.Context,
	composer tuiAccountComposer,
	readiness tuiAccountReadinessSource,
	refresh modelsComposer,
	refreshAvailable bool,
	refreshBuildUnavailable bool,
) (
	tui.AccountsReader,
	tui.AccountActionExecutor,
	accountServiceCleanup,
) {
	unavailable := tui.AccountsReader(unavailableTUIAccounts{})
	unavailableActions := tui.AccountActionExecutor(
		unavailableTUIAccountActions{},
	)
	noCleanup := accountServiceCleanup(func() {})
	if ctx == nil || composer == nil || readiness == nil {
		return unavailable, unavailableActions, noCleanup
	}
	service, cleanup, err := composer.Compose(ctx, accountInvocation{}, nil, nil)
	if err != nil || service == nil || cleanup == nil {
		if cleanup != nil {
			cleanup()
		}
		return unavailable, unavailableActions, noCleanup
	}
	return tuiAccountsAdapter{
			source:        service,
			readiness:     readiness,
			providerNames: tuiProviderDisplayNames(composeProviderRegistry().Descriptors()),
		},
		tuiAccountActionsAdapter{
			source:                  service,
			refresh:                 refresh,
			refreshAvailable:        refreshAvailable,
			refreshBuildUnavailable: refreshBuildUnavailable,
		},
		cleanup
}

func tuiModelsRefreshCapabilityAvailable() bool {
	return buildHasBoundProfiles()
}

func composeTUIAccountReadiness() tuiAccountReadinessSource {
	return composeTUIAccountReadinessForRoot("")
}

func composeTUIAccountReadinessForRoot(home string) tuiAccountReadinessSource {
	if home == "" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil {
			return nil
		}
	}
	registry := composeProviderRegistry()
	if registry == nil {
		return nil
	}
	repository, err := composeStateRepository(home, registry)
	if err != nil {
		return nil
	}
	projection, err := app.NewAccountReadinessProjection(repository)
	if err != nil {
		return nil
	}
	return projection
}
