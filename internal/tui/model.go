package tui

import (
	"context"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"
	uv "github.com/charmbracelet/ultraviolet"
)

const (
	serviceLoadingAnimationInterval = 600 * time.Millisecond
	quotaMinuteInterval             = time.Minute
	accountSetupClipboardTimeout    = 2 * time.Second
	accountSetupToastDuration       = 3 * time.Second
	apiKeysReadTimeout              = 2 * time.Second
	activationAvailabilityTimeout   = 2 * time.Second
	queryJoinTimeout                = 2 * time.Second
)

type serviceLoadingTickMessage struct{}

type quotaMinuteTickMessage struct {
	generation uint64
	now        time.Time
}

type setupClipboardResultMessage struct {
	source       clipboardSource
	requestID    uint64
	success      bool
	skipFallback bool
}

type setupClipboardToastDismissMessage struct {
	source    clipboardSource
	requestID uint64
}

func scheduleClipboardToastDismiss(reqID uint64) tea.Cmd {
	return tea.Tick(accountSetupToastDuration, func(time.Time) tea.Msg {
		return setupClipboardToastDismissMessage{requestID: reqID}
	})
}

type screenID uint8

const (
	screenRoot screenID = iota
	screenQuota
	screenModelsList
	screenModelDetail
	screenAPIKeys
	screenPlatforms
	screenPlatformDetail
	screenService
	screenSystemList
	screenSystemDetail
	screenAccountsList
	screenAccountDetail
)

type model struct {
	clipboard                         *clipboardOwner
	clipboardNoFallbackNotice         string
	keyClipboardRequest               uint64
	keyClipboardPending               bool
	keyClipboardNotice                string
	layout                            layoutGeometry
	styles                            styleSheet
	isDark                            bool
	colorEnabled                      bool
	colorProfile                      colorprofile.Profile
	backgroundKnown                   bool
	plainTextFallback                 bool
	header                            HeaderDependencies
	service                           serviceFact
	serviceFactRequest                uint64
	serviceFrame                      uint8
	serviceFlow                       serviceFlowState
	serviceActionSelection            int
	serviceConfirmationSelection      int
	servicePendingAction              ServiceAction
	servicePendingOutcome             ServiceActionOutcome
	serviceRefreshPending             bool
	serviceActionCancel               context.CancelFunc
	serviceActionDone                 <-chan struct{}
	availability                      availabilityFact
	availabilityRequest               uint64
	notice                            updateNoticeFact
	screen                            screenID
	bulkAction                        bulkActionSlot
	quota                             quotaFact
	quotaFlow                         quotaFlowState
	quotaConfirmationSelection        int
	quotaPendingResult                BulkActionResult
	quotaReloadOK                     bool
	quotaNow                          time.Time
	quotaTickGeneration               uint64
	models                            modelsFact
	modelsFlow                        modelsFlowState
	modelSelection                    int
	modelsRefreshSelected             bool
	modelsConfirmationSelection       int
	modelsPendingResult               BulkActionResult
	modelsReloadOK                    bool
	modelsSearch                      bool
	modelsQuery                       string
	platforms                         platformsFact
	platformSelection                 int
	platformActionSelection           int
	platformFlow                      platformFlowState
	platformConfirmationSelection     int
	platformPendingAction             PlatformAction
	platformPendingOutcome            PlatformActionOutcome
	platformInspection                PlatformActionInspection
	platformPlan                      PlatformActionPlan
	platformActionCancel              context.CancelFunc
	platformActionDone                <-chan struct{}
	accounts                          accountsFact
	accountSelection                  int
	accountFlow                       accountFlowState
	accountActionSelection            int
	accountConfirmationSelection      int
	accountPendingAction              AccountAction
	accountTargetID                   string
	accountResult                     accountResultState
	accountListNotice                 string
	setupFlow                         setupFlowState
	setupProviderSelection            int
	setupKindSelection                int
	setupInfoSelection                int
	setupAuthorizationContext         string
	setupOAuthURL                     string
	setupBrowserFailed                bool
	setupClipboardNotice              string
	setupClipboardPending             bool
	setupClipboardRequest             uint64
	setupInputNotice                  string
	setupSession                      AccountSetupSession
	setupPresentationText             string
	setupInputPrompt                  string
	setupInputMaximum                 int
	setupInput                        []byte
	setupPendingOutcome               AccountSetupOutcome
	setupOutcomeFacts                 []string
	setupInterruptAfterJoin           bool
	setupExitAfterJoin                bool
	systemSelection                   int
	continueSetupSelection            int
	rootOverview                      rootOverviewFact
	rootOverviewRequest               uint64
	setupReadiness                    setupReadinessFact
	setupReadinessRequest             uint64
	diagnostics                       diagnosticsFact
	gatewayStatus                     gatewayStatusFact
	apiKeys                           apiKeysFact
	apiKeySelection                   int
	apiKeyTargetID                    string
	apiKeysRequest                    uint64
	apiKeysPending                    bool
	apiKeysRuntime                    *queryRuntime
	apiKeysMutationRuntime            *apiKeyMutationRuntime
	apiKeyFlow                        apiKeyFlowState
	apiKeyNotice                      string
	apiKeyInputName                   string
	apiKeyInputNotice                 string
	apiKeyDeleteTarget                apiKeyDeleteTarget
	apiKeyDeleteConfirmationSelection int
	apiKeyCreatedResult               APIKeyCreationResult
	apiKeyCreateError                 string
	apiKeyCreateAttemptID             string
	activationAvailability            activationAvailabilityFact
	activationAvailabilityRequest     uint64
	activationAvailabilityPending     bool
	activationAvailabilityRuntime     *queryRuntime
	actionRuntime                     *actionRuntime
	setupRuntime                      *setupRuntime
	selection                         int
	focus                             paneFocus
	helpVisible                       bool
	helpReturnFocus                   paneFocus
	contextOffset                     int
	accountsRequest                   uint64
	modelsRequest                     uint64
	quotaRequest                      uint64
	platformsRequest                  uint64
	diagnosticsRequest                uint64
	gatewayStatusRequest              uint64
}

func newModel(header HeaderDependencies) model {
	noFallbackNotice := ""
	if validSystemText(header.ClipboardNoFallbackNotice) {
		noFallbackNotice = header.ClipboardNoFallbackNotice
	}
	header.ClipboardNoFallbackNotice = noFallbackNotice
	current := model{
		clipboard:                     &clipboardOwner{},
		clipboardNoFallbackNotice:     noFallbackNotice,
		isDark:                        true,
		colorEnabled:                  true,
		header:                        header,
		rootOverviewRequest:           1,
		bulkAction:                    newBulkActionSlot(),
		service:                       serviceFact{state: factLoading},
		serviceFactRequest:            1,
		availability:                  availabilityFact{state: factLoading},
		availabilityRequest:           1,
		notice:                        updateNoticeFact{state: factLoading},
		apiKeysRuntime:                newQueryRuntime(),
		apiKeysMutationRuntime:        newAPIKeyMutationRuntime(),
		activationAvailabilityRuntime: newQueryRuntime(),
		actionRuntime:                 newActionRuntime(),
		setupRuntime:                  newSetupRuntime(),
		focus:                         focusRail,
		helpReturnFocus:               focusRail,
	}
	current.refreshStyles()
	current.recalculateLayout(0, 0)
	return current
}

func (current model) triggerAPIKeysLoad() (model, tea.Cmd) {
	if current.apiKeysRuntime != nil && current.apiKeysRuntime.isBusy() {
		current.apiKeysPending = true
		current.apiKeys = apiKeysFact{state: apiKeysLoading}
		return current, nil
	}
	current.apiKeysPending = false
	current.apiKeys = apiKeysFact{state: apiKeysLoading}
	current.apiKeysRequest++
	reqID := current.apiKeysRequest
	cmd, cancel, done := startAPIKeysLoad(
		current.header.APIKeys,
		reqID,
		apiKeysReadTimeout,
	)
	if current.apiKeysRuntime != nil {
		current.apiKeysRuntime.own(reqID, cancel, done)
	}
	return current, cmd
}

func (current model) triggerActivationAvailabilityLoad() (model, tea.Cmd) {
	current.activationAvailability = activationAvailabilityFact{state: activationAvailabilityLoading}
	current.activationAvailabilityRequest++
	if current.header.ActivationAvailability == nil {
		return current, nil
	}
	if current.activationAvailabilityRuntime != nil && current.activationAvailabilityRuntime.isBusy() {
		current.activationAvailabilityPending = true
		return current, nil
	}
	current.activationAvailabilityPending = false
	reqID := current.activationAvailabilityRequest
	cmd, cancel, done := startActivationAvailabilityLoad(
		current.header.ActivationAvailability,
		reqID,
		activationAvailabilityTimeout,
	)
	if current.activationAvailabilityRuntime != nil {
		current.activationAvailabilityRuntime.own(reqID, cancel, done)
	}
	return current, cmd
}

func (current model) Init() tea.Cmd {
	return tea.Batch(
		tea.RequestBackgroundColor,
		loadServiceFactWithRequest(current.header.Service, current.serviceFactRequest, headerFactTimeout),
		loadAvailabilityFact(current.header.Availability, current.availabilityRequest, headerFactTimeout),
		loadUpdateNotice(current.header.UpdateNotice, headerFactTimeout),
		loadRootOverview(current.header.RootOverview, current.rootOverviewRequest, rootOverviewReadTimeout),
		current.serviceLoadingTick(),
	)
}

func (current model) Update(message tea.Msg) (tea.Model, tea.Cmd) {
	if current.clipboard.fallbackFinished(clipboardURL, current.setupClipboardRequest) {
		current.setupClipboardPending = false
	}
	if current.clipboard.fallbackFinished(clipboardKey, current.keyClipboardRequest) {
		current.keyClipboardPending = false
	}
	next, command := current.updateMessage(message)
	return next.(model).rootTransition(current, command)
}

func (current model) updateMessage(message tea.Msg) (tea.Model, tea.Cmd) {
	if next, command, handled := current.updateTerminalAndHeaderMessage(message); handled {
		return next, command
	}
	if next, command, handled := current.updateResourceAndActionMessage(message); handled {
		return next, command
	}
	if next, command, handled := current.updateSetupAndSystemMessage(message); handled {
		return next, command
	}
	if keyMsg, ok := message.(tea.KeyPressMsg); ok {
		return current.updateKey(keyMsg)
	}
	return current, nil
}

func (current model) updateTerminalAndHeaderMessage(message tea.Msg) (tea.Model, tea.Cmd, bool) {
	switch message := message.(type) {
	case tea.PasteMsg:
		next, command := current.updatePaste(message)
		return next, command, true
	case tea.WindowSizeMsg:
		next, command := current.updateWindowSize(message)
		return next, command, true
	case tea.BackgroundColorMsg:
		next, command := current.updateBackgroundColor(message)
		return next, command, true
	case tea.FocusMsg, uv.DarkColorSchemeEvent, uv.LightColorSchemeEvent:
		return current, tea.RequestBackgroundColor, true
	case tea.ColorProfileMsg:
		next, command := current.updateColorProfile(message)
		return next, command, true
	case serviceFactMessage:
		next, command := current.updateServiceFact(message)
		return next, command, true
	case serviceLoadingTickMessage:
		next, command := current.updateServiceLoadingTick(message)
		return next, command, true
	case quotaMinuteTickMessage:
		next, command := current.updateQuotaMinuteTick(message)
		return next, command, true
	case availabilityFactMessage:
		next, command := current.updateAvailabilityFact(message)
		return next, command, true
	case updateNoticeFactMessage:
		next, command := current.updateUpdateNoticeFact(message)
		return next, command, true
	}
	return current, nil, false
}

func (current model) updateResourceAndActionMessage(message tea.Msg) (tea.Model, tea.Cmd, bool) {
	switch message := message.(type) {
	case apiKeysMessage:
		next, command := current.updateAPIKeys(message)
		return next, command, true
	case apiKeyCreateFinishedMessage:
		next, command := current.updateAPIKeyCreateFinished(message)
		return next, command, true
	case apiKeyDeleteFinishedMessage:
		next, command := current.updateAPIKeyDeleteFinished(message)
		return next, command, true
	case activationAvailabilityMessage:
		next, command := current.updateActivationAvailability(message)
		return next, command, true
	case quotaMessage:
		next, command := current.updateQuota(message)
		return next, command, true
	case bulkActionMessage:
		next, command := current.updateBulkAction(message)
		return next, command, true
	case bulkActionJoinTimeoutMessage:
		next, command := current.updateBulkActionJoinTimeout(message)
		return next, command, true
	case modelsMessage:
		next, command := current.updateModels(message)
		return next, command, true
	case platformsMessage:
		next, command := current.updatePlatforms(message)
		return next, command, true
	case platformInspectionMessage:
		next, command := current.updatePlatformInspection(message)
		return next, command, true
	case platformPlanMessage:
		next, command := current.updatePlatformPlan(message)
		return next, command, true
	case platformApplyMessage:
		next, command := current.updatePlatformApply(message)
		return next, command, true
	case accountsMessage:
		next, command := current.updateAccounts(message)
		return next, command, true
	case accountActionMessage:
		next, command := current.updateAccountAction(message)
		return next, command, true
	case serviceActionMessage:
		next, command := current.updateServiceAction(message)
		return next, command, true
	}
	return current, nil, false
}

func (current model) updateSetupAndSystemMessage(message tea.Msg) (tea.Model, tea.Cmd, bool) {
	switch message := message.(type) {
	case setupStartedMessage:
		next, command := current.updateSetupStarted(message)
		return next, command, true
	case setupClipboardResultMessage:
		if message.source == clipboardKey {
			next, command := current.updateKeyClipboardResult(message)
			return next, command, true
		}
		next, command := current.updateSetupClipboardResult(message)
		return next, command, true
	case setupClipboardToastDismissMessage:
		if message.source == clipboardKey {
			if current.clipboardCurrent(clipboardKey, message.requestID) && current.keyClipboardNotice == "key copied" {
				current.keyClipboardNotice = ""
			}
			return current.normalized(), nil, true
		}
		next, command := current.updateSetupClipboardToastDismiss(message)
		return next, command, true
	case setupEventMessage:
		next, command := current.updateSetupEvent(message)
		return next, command, true
	case setupJoinedMessage:
		next, command := current.updateSetupJoined(message)
		return next, command, true
	case diagnosticsMessage:
		next, command := current.updateDiagnostics(message)
		return next, command, true
	case gatewayStatusMessage:
		next, command := current.updateGatewayStatus(message)
		return next, command, true
	case rootOverviewMessage:
		next, command := current.updateRootOverview(message)
		return next, command, true
	case setupReadinessMessage:
		next, command := current.updateSetupReadiness(message)
		return next, command, true
	}
	return current, nil, false
}

func setupFactsCatalogReady(facts []string) bool {
	if len(facts) == 0 {
		return true
	}
	for _, fact := range facts {
		if strings.HasPrefix(fact, "catalog_ready ") {
			return true
		}
	}
	return false
}

func (current model) serviceLoadingTick() tea.Cmd {
	if current.service.state != factLoading {
		return nil
	}
	return tea.Tick(serviceLoadingAnimationInterval, func(time.Time) tea.Msg {
		return serviceLoadingTickMessage{}
	})
}

func (current model) quotaMinuteTick() tea.Cmd {
	if current.screen != screenQuota || current.quotaTickGeneration == 0 {
		return nil
	}
	generation := current.quotaTickGeneration
	return tea.Tick(quotaMinuteInterval, func(now time.Time) tea.Msg {
		return quotaMinuteTickMessage{
			generation: generation,
			now:        now,
		}
	})
}

func (current *model) refreshStyles() {
	current.styles = newStyleSheet(
		current.isDark,
		current.colorEnabled,
		current.plainTextFallback,
		current.colorProfile, current.backgroundKnown,
	)
}

func (current *model) recalculateLayout(width, height int) {
	presentation := presentHeader(
		current.header,
		current.service,
		current.availability,
		current.notice,
	)
	current.layout = calculateBodyLayout(
		width,
		height,
		presentation.layoutInput(),
		!current.rootMenuVisible(),
	)
}

func (current model) rootMenuVisible() bool {
	return current.screen == screenRoot && current.setupFlow == setupFlowNone
}

func (current model) hasAuthorizationFeedbackRail() bool {
	return current.layout.Mode != layoutTooSmall &&
		((current.setupFlow == setupFlowPresentation || current.setupFlow == setupFlowInput) ||
			(current.screen == screenAPIKeys && current.apiKeyFlow == apiKeyFlowCreated && current.keyClipboardNotice == "key copied"))
}

func (current model) View() tea.View {
	view := tea.NewView(renderShell(current))
	view.AltScreen = true
	view.ReportFocus = true
	return view
}

func (current model) handleBulkActionTerminal(
	kind BulkActionKind,
	result BulkActionResult,
	quit bool,
) (tea.Model, tea.Cmd) {
	var command tea.Cmd
	switch kind {
	case BulkActionRefreshModels:
		current.modelsPendingResult = result
		current.modelsReloadOK = false
		if !quit && current.screen == screenModelsList {
			current.modelsFlow = modelsFlowReloading
			current.models = modelsFact{state: modelsLoading}
			current.modelsRequest++
			current.modelsRefreshSelected = false
			command = loadModelsWithRequest(
				current.header.Models,
				modelsReadTimeout,
				current.modelsRequest,
			)
		}
	case BulkActionRefreshQuota:
		current.quotaPendingResult = result
		current.quotaReloadOK = false
		if !quit && current.screen == screenQuota {
			current.quotaFlow = quotaFlowReloading
			current.quota = quotaFact{state: quotaLoading}
			current.quotaRequest++
			command = loadQuotaWithRequest(
				current.header.Quota,
				quotaReadTimeout,
				current.quotaRequest,
			)
		}
	default:
		return current, nil
	}
	current.contextOffset = 0
	if quit {
		return current.normalized(), tea.Quit
	}
	current, availabilityCmd := current.reloadAvailability()
	return current.normalized(), tea.Batch(command, availabilityCmd)
}

func (current model) updateKey(message tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if next, command, handled := current.updateBlockingOrModalKey(message); handled {
		return next, command
	}
	if next, command, handled := current.updateGlobalNavigationKey(message); handled {
		return next, command
	}
	if next, command, handled := current.updateScreenDispatchKey(message); handled {
		return next, command
	}
	return current.updateContextScrollKey(message)
}

func (current model) updateBlockingOrModalKey(message tea.KeyPressMsg) (tea.Model, tea.Cmd, bool) {
	key := message.Key()
	if current.setupFlow != setupFlowNone {
		next, command := current.updateAccountSetupKey(message)
		return next, command, true
	}

	isCtrlC := message.String() == "ctrl+c" || (key.Code == 'c' && key.Mod.Contains(tea.ModCtrl))
	if isCtrlC {
		next, command := current.updateInterruptKey(message)
		return next, command, true
	}

	if current.screen == screenAPIKeys && current.apiKeyFlow != apiKeyFlowList {
		next, command := current.updateAPIKeyFlowKey(message)
		return next, command, true
	}
	if current.screen == screenModelsList && current.modelsSearch {
		next, command := current.updateModelsSearchKey(message)
		return next, command, true
	}
	if current.screen == screenQuota && current.quotaFlow != quotaFlowBrowse {
		next, command := current.updateQuotaFlowKey(message)
		return next, command, true
	}
	if current.screen == screenModelsList && current.modelsFlow != modelsFlowBrowse {
		next, command := current.updateModelsFlowKey(message)
		return next, command, true
	}
	if current.screen == screenModelsList &&
		current.models.state == modelsReady &&
		!current.helpVisible &&
		key.Text == "/" {
		next, command := current.updateStartModelsSearchKey(message)
		return next, command, true
	}
	if current.screen == screenService && current.serviceFlow == serviceFlowApplying {
		return current, nil, true
	}
	if current.screen == screenPlatformDetail && current.platformCommandActive() {
		return current, nil, true
	}
	if current.screen == screenAccountDetail && current.accountFlow == accountFlowApplying && current.accountResult == accountResultNone {
		return current, nil, true
	}
	if current.layout.Mode == layoutTooSmall {
		next, command := current.updateTooSmallKey(message)
		return next, command, true
	}
	return current, nil, false
}

func (current model) updateHelpModalKey(message tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	key := message.Key()
	if key.Text == "?" || key.Text == "q" || isEscapeKey(key) {
		return current.closeHelp(), nil
	}
	return current.updateContextScrollKey(message)
}

func (current model) updateGlobalNavigationKey(message tea.KeyPressMsg) (tea.Model, tea.Cmd, bool) {
	if current.helpVisible {
		next, command := current.updateHelpModalKey(message)
		return next, command, true
	}
	key := message.Key()
	if current.screen == screenAccountDetail &&
		current.accountFlow == accountFlowApplying && isEscapeKey(key) {
		return current, nil, true
	}
	if current.screen == screenAccountDetail &&
		current.accountFlow != accountFlowDetail && key.Text == "q" {
		next, command := current.updateAccountFlowQuitKey(message)
		return next, command, true
	}
	if key.Text == "q" {
		next, command := current.updateQuitKey(message)
		return next, command, true
	}
	if isEscapeKey(key) {
		next, command := current.updateEscapeKey(message)
		return next, command, true
	}
	if key.Text == "?" {
		next, command := current.updateHelpKey(message)
		return next, command, true
	}
	if current.screen == screenAPIKeys && key.Text == "r" {
		next, command := current.updateAPIKeysRefreshKey(message)
		return next, command, true
	}
	if (current.screen == screenAccountDetail || current.screen == screenAccountsList) && key.Text == "r" {
		next, command := current.updateAccountsRefreshKey(message)
		return next, command, true
	}
	if key.Code == tea.KeyEnter {
		next, command := current.updateEnterKey(message)
		return next, command, true
	}
	if key.Code == tea.KeyTab {
		next, command := current.updateTabKey(message)
		return next, command, true
	}
	return current, nil, false
}

func (current model) updateScreenDispatchKey(message tea.KeyPressMsg) (tea.Model, tea.Cmd, bool) {
	switch current.screen {
	case screenRoot:
		if current.focus == focusRail {
			next, command := current.updateRootKey(message)
			return next, command, true
		}
	case screenModelsList:
		if current.modelsFlow == modelsFlowBrowse &&
			current.models.state != modelsNotLoaded &&
			current.models.state != modelsLoading {
			next, command := current.updateModelsBrowseKey(message)
			return next, command, true
		}
	case screenSystemList:
		next, command := current.updateSystemKey(message)
		return next, command, true
	case screenSystemDetail:
		if current.selectedSystemItem() == systemContinueSetup {
			next, command := current.updateContinueSetupKey(message)
			return next, command, true
		}
	case screenAPIKeys:
		if current.apiKeyFlow == apiKeyFlowList && !current.helpVisible {
			if next, command, handled := current.updateAPIKeysListKey(message); handled {
				return next, command, true
			}
		}
		if current.apiKeys.state == apiKeysReady && len(current.apiKeys.rows) > 0 {
			next, command := current.updateAPIKeysSelectionKey(message)
			return next, command, true
		}
	case screenPlatforms:
		if current.platforms.state == platformsReady && len(current.platforms.rows) > 0 {
			next, command := current.updatePlatformsKey(message)
			return next, command, true
		}
	case screenPlatformDetail:
		return current.updatePlatformDetailKey(message)
	case screenAccountsList:
		if current.accounts.state == accountsReady && len(current.accounts.rows) > 0 {
			next, command := current.updateAccountsKey(message)
			return next, command, true
		}
	case screenAccountDetail:
		return current.updateAccountDetailKey(message)
	case screenService:
		return current.updateServiceKey(message)
	}
	return current, nil, false
}

func (current model) selectedSetupProvider() AccountSetupProvider {
	providers := current.header.AccountSetup.AccountSetupProviders()
	if len(providers) == 0 {
		return AccountSetupProvider{}
	}
	return providers[clamp(
		current.setupProviderSelection,
		0,
		len(providers)-1,
	)]
}

func (current model) selectedSetupKind() AccountSetupKind {
	provider := current.selectedSetupProvider()
	if len(provider.Kinds) == 0 {
		return AccountSetupKind{}
	}
	return provider.Kinds[clamp(
		current.setupKindSelection,
		0,
		len(provider.Kinds)-1,
	)]
}

func (current model) accountSetupRequest() AccountSetupRequest {
	provider := current.selectedSetupProvider()
	kind := current.selectedSetupKind()
	return AccountSetupRequest{
		ProviderID: provider.ProviderID,
		Kind:       kind.Kind,
	}
}

func (current model) startSelectedAccountSetup() (tea.Model, tea.Cmd) {
	provider := current.selectedSetupProvider()
	kind := current.selectedSetupKind()
	current.setupAuthorizationContext = setupAuthorizationContext(provider, kind, "")
	current.cancelSetupClipboard()
	if !current.header.AccountSetup.AccountSetupAvailable() {
		current.setupPendingOutcome = AccountSetupBuildUnavailable
		current.setupFlow = setupFlowResult
		return current.normalized(), nil
	}
	request := current.accountSetupRequest()
	current.setupFlow = setupFlowStarting
	return current.normalized(), startAccountSetupWithRuntime(
		current.header.AccountSetup,
		request,
		current.setupRuntime,
	)
}

func (current model) resetAccountSetup() model {
	current.setupRuntime.cancelPendingStart()
	current.clearSetupInput()
	current.setupFlow = setupFlowNone
	current.setupProviderSelection = 0
	current.setupKindSelection = 0
	current.setupInfoSelection = 0
	current.setupAuthorizationContext = ""
	current.setupOAuthURL = ""
	current.setupBrowserFailed = false
	current.cancelSetupClipboard()
	current.setupInputNotice = ""
	current.setupRuntime.releaseSession(current.setupSession)
	current.setupSession = nil
	current.setupPresentationText = ""
	current.setupInputPrompt = ""
	current.setupInputMaximum = 0
	current.setupPendingOutcome = 0
	current.setupOutcomeFacts = nil
	current.setupInterruptAfterJoin = false
	current.setupExitAfterJoin = false
	current.helpVisible = false
	current.contextOffset = 0
	if current.screen == screenRoot {
		current.focus = focusRail
	}
	return current.normalized()
}

func (current model) closeHelp() model {
	current.helpVisible = false
	current.focus = current.helpReturnFocus
	current.helpReturnFocus = focusRail
	current.contextOffset = 0
	return current.normalized()
}

func (current model) backOneLevel() (model, tea.Cmd) {
	if current.screen == screenModelDetail {
		current.screen = screenModelsList
		current.contextOffset = 0
		current.helpVisible = false
		current.helpReturnFocus = focusContext
		current.focus = focusContext
		return current.normalized(), nil
	}
	if current.screen == screenSystemDetail {
		current.screen = screenSystemList
		current.contextOffset = 0
		current.helpVisible = false
		current.helpReturnFocus = focusContext
		current.focus = focusContext
		var command tea.Cmd
		if current.setupReadiness.state == systemNotLoaded {
			current.setupReadiness = setupReadinessFact{state: systemLoading}
			current.setupReadinessRequest++
			command = loadSetupReadiness(
				current.header.SetupReadiness,
				setupReadinessReadTimeout,
				current.setupReadinessRequest,
			)
		}
		return current.normalized(), command
	}
	if current.screen == screenAccountDetail {
		reloadingSuccess := current.accountFlow == accountFlowApplying &&
			current.accountResult == accountResultSuccess
		current.screen = screenAccountsList
		current.accountFlow = accountFlowDetail
		current.accountActionSelection = 0
		current.accountConfirmationSelection = 0
		if reloadingSuccess {
			current.accounts = accountsFact{state: accountsLoading}
			current.accountListNotice = ""
		} else {
			current.accountPendingAction = 0
			current.accountTargetID = ""
			current.accountResult = accountResultNone
		}
		current.contextOffset = 0
		current.helpVisible = false
		current.helpReturnFocus = focusContext
		current.focus = focusContext
		return current.normalized(), nil
	}
	if current.screen == screenPlatformDetail {
		current.screen = screenPlatforms
		current.platformActionSelection = 0
		current.platformFlow = platformFlowDetail
		current.platformConfirmationSelection = 0
		current.clearPlatformActionValues()
		current.contextOffset = 0
		current.helpVisible = false
		current.helpReturnFocus = focusContext
		current.focus = focusContext
		return current.normalized(), nil
	}
	return current.backToRoot(), nil
}

func (current model) backToRoot() model {
	current.cancelKeyClipboard()
	if current.apiKeyCreatedResult != nil {
		if current.apiKeysMutationRuntime != nil {
			current.apiKeysMutationRuntime.disposeResult(current.apiKeyCreatedResult)
		} else {
			current.apiKeyCreatedResult.Dispose()
		}
		current.apiKeyCreatedResult = nil
	}
	if current.apiKeysMutationRuntime != nil {
		current.apiKeysMutationRuntime.cancelActive()
	}
	current.apiKeyFlow = apiKeyFlowList
	current.apiKeyNotice = ""
	current.apiKeyInputName = ""
	current.apiKeyInputNotice = ""
	current.apiKeyDeleteTarget = apiKeyDeleteTarget{}
	if current.apiKeysRuntime != nil {
		current.apiKeysRuntime.cancelActive()
	}
	current.apiKeysPending = false
	current.apiKeysRequest++
	current.apiKeys = apiKeysFact{}
	current.apiKeySelection = 0
	current.apiKeyTargetID = ""

	if current.activationAvailabilityRuntime != nil {
		current.activationAvailabilityRuntime.cancelActive()
	}
	current.activationAvailabilityPending = false
	current.activationAvailabilityRequest++
	current.activationAvailability = activationAvailabilityFact{}

	current.screen = screenRoot
	current.modelsRequest++
	current.models = modelsFact{}
	current.modelsFlow = modelsFlowBrowse
	current.modelSelection = 0
	current.modelsRefreshSelected = false
	current.modelsConfirmationSelection = 0
	current.modelsPendingResult = BulkActionResult{}
	current.modelsReloadOK = false
	current.modelsSearch = false
	current.modelsQuery = ""
	current.quotaRequest++
	current.quota = quotaFact{}
	current.quotaFlow = quotaFlowBrowse
	current.quotaConfirmationSelection = 0
	current.quotaPendingResult = BulkActionResult{}
	current.quotaReloadOK = false
	current.platformsRequest++
	current.platforms = platformsFact{}
	current.platformSelection = 0
	current.platformActionSelection = 0
	current.platformFlow = platformFlowDetail
	current.platformConfirmationSelection = 0
	current.clearPlatformActionValues()
	current.serviceFlow = serviceFlowDetail
	current.serviceActionSelection = 0
	current.serviceConfirmationSelection = 0
	current.servicePendingAction = 0
	current.servicePendingOutcome = 0
	current.serviceRefreshPending = false
	current.serviceActionCancel = nil
	current.serviceActionDone = nil
	current.accountsRequest++
	current.accounts = accountsFact{}
	current.accountSelection = 0
	current.accountFlow = accountFlowDetail
	current.accountActionSelection = 0
	current.accountConfirmationSelection = 0
	current.accountPendingAction = 0
	current.accountTargetID = ""
	current.accountResult = accountResultNone
	current.accountListNotice = ""
	current.systemSelection = 0
	current.continueSetupSelection = 0
	current.setupReadiness = setupReadinessFact{}
	current.diagnosticsRequest++
	current.diagnostics = diagnosticsFact{}
	current.gatewayStatusRequest++
	current.gatewayStatus = gatewayStatusFact{}
	current.helpVisible = false
	current.helpReturnFocus = focusRail
	current.focus = focusRail
	current.contextOffset = 0
	return current.normalized()
}

func printableSearchText(value string) bool {
	if value == "" || !utf8.ValidString(value) {
		return false
	}
	for _, character := range value {
		if !unicode.IsPrint(character) {
			return false
		}
	}
	return true
}

func (current *model) resetModelsSearchPosition() {
	rows := current.filteredModels()
	if len(rows) == 0 {
		current.modelSelection = 0
	} else {
		current.modelSelection = clamp(
			current.modelSelection,
			0,
			len(rows)-1,
		)
	}
	current.contextOffset = 0
}

func (current model) filteredModels() []ModelRow {
	return filteredModelRows(current.models.rows, current.modelsQuery)
}

func (current *model) ensureModelSelectionVisible() {
	presentation := current.contextPresentation()
	if presentation.selectedLine == nil {
		current.contextOffset = 0
		return
	}
	line := *presentation.selectedLine
	height := current.contextHeight()
	if height <= 0 {
		current.contextOffset = 0
		return
	}
	if line < current.contextOffset {
		current.contextOffset = line
	}
	if line >= current.contextOffset+height {
		current.contextOffset = line - height + 1
	}
}

func (current *model) ensurePlatformSelectionVisible() {
	line := current.platformSelection
	height := current.contextHeight()
	if height <= 0 {
		current.contextOffset = 0
		return
	}
	if line < current.contextOffset {
		current.contextOffset = line
	}
	if line >= current.contextOffset+height {
		current.contextOffset = line - height + 1
	}
}

func (current *model) ensurePlatformActionVisible() {
	presentation := current.contextPresentation()
	if presentation.selectedLine == nil {
		current.contextOffset = 0
		return
	}
	line := *presentation.selectedLine
	height := current.contextHeight()
	if height <= 0 {
		current.contextOffset = 0
		return
	}
	if line < current.contextOffset {
		current.contextOffset = line
	}
	if line >= current.contextOffset+height {
		current.contextOffset = line - height + 1
	}
}

func (current *model) ensureAccountSelectionVisible() {
	height := current.contextHeight()
	if height <= 0 {
		current.contextOffset = 0
		return
	}
	if current.accountSelection < current.contextOffset {
		current.contextOffset = current.accountSelection
	}
	if current.accountSelection >= current.contextOffset+height {
		current.contextOffset = current.accountSelection - height + 1
	}
}

func (current *model) ensureAPIKeySelectionVisible() {
	if current.apiKeys.state != apiKeysReady || len(current.apiKeys.rows) == 0 {
		current.contextOffset = 0
		return
	}
	height := current.contextHeight()
	if height <= 0 {
		current.contextOffset = 0
		return
	}
	startLine, endLine, isTable := apiKeyRecordBounds(
		current.apiKeys.rows,
		current.apiKeySelection,
		current.contextContentWidth(),
		current.header.APIBaseURL,
	)
	if isTable && current.apiKeySelection == 0 && endLine < height {
		current.contextOffset = 0
		return
	}
	recordHeight := endLine - startLine + 1
	if recordHeight <= height {
		if startLine < current.contextOffset {
			current.contextOffset = startLine
		} else if endLine >= current.contextOffset+height {
			current.contextOffset = endLine - height + 1
		}
	} else {
		current.contextOffset = startLine
	}
}

func (current *model) ensureAccountActionVisible() {
	actionLineStart := 7
	if row, ok := current.selectedAccountRow(); ok {
		actionLineStart = accountActionLineStart(row)
	}
	line := actionLineStart + current.accountActionSelection
	height := current.contextHeight()
	if height <= 0 {
		current.contextOffset = 0
		return
	}
	if line < current.contextOffset {
		current.contextOffset = line
	}
	if line >= current.contextOffset+height {
		current.contextOffset = line - height + 1
	}
}

func (current *model) ensureConfirmationSelectionVisible() {
	presentation := current.contextPresentation()
	if presentation.selectedLine == nil {
		current.contextOffset = 0
		return
	}
	line := *presentation.selectedLine
	height := current.contextHeight()
	if height <= 0 {
		current.contextOffset = 0
		return
	}
	if line < current.contextOffset {
		current.contextOffset = line
	}
	if line >= current.contextOffset+height {
		current.contextOffset = line - height + 1
	}
}

func (current *model) ensureServiceActionVisible() {
	line := 2 + current.serviceActionSelection
	height := current.contextHeight()
	if height <= 0 {
		current.contextOffset = 0
		return
	}
	if line < current.contextOffset {
		current.contextOffset = line
	}
	if line >= current.contextOffset+height {
		current.contextOffset = line - height + 1
	}
}

func (current model) selectedAccountRow() (AccountRow, bool) {
	if current.accountSelection < 0 ||
		current.accountSelection >= len(current.accounts.rows) {
		return AccountRow{}, false
	}
	return current.accounts.rows[current.accountSelection], true
}

func (current model) selectedPlatformRow() (PlatformRow, bool) {
	if current.platformSelection < 0 ||
		current.platformSelection >= len(current.platforms.rows) {
		return PlatformRow{}, false
	}
	return current.platforms.rows[current.platformSelection], true
}

func (current model) platformCommandActive() bool {
	switch current.platformFlow {
	case platformFlowInspecting,
		platformFlowPlanning,
		platformFlowApplying,
		platformFlowReinspecting:
		return true
	default:
		return false
	}
}

func (current *model) setPlatformCommandOwnership(
	cancel context.CancelFunc,
	done <-chan struct{},
) {
	current.platformActionCancel = cancel
	current.platformActionDone = done
	current.actionRuntime.seed(cancel, done)
}

func (current *model) clearPlatformCommandOwnership() {
	current.platformActionCancel = nil
	current.platformActionDone = nil
	current.actionRuntime.cleanCompleted()
}

func (current *model) clearPlatformActionValues() {
	current.platformPendingAction = 0
	current.platformPendingOutcome = 0
	current.platformInspection = nil
	current.platformPlan = nil
	current.clearPlatformCommandOwnership()
}

func (current model) bulkActionsBuildUnavailable() bool {
	if nilInterface(current.header.BulkActions) {
		return false
	}
	availability, ok := current.header.BulkActions.(BulkActionAvailability)
	return ok && availability.BulkActionsBuildUnavailable()
}

func (current model) bulkRefreshActionItem() actionPresentationItem {
	return bulkRefreshActionItemWithAvailability(
		current.bulkAction.locked,
		current.bulkAction.state,
		current.bulkActionsBuildUnavailable(),
	)
}

func (current model) currentAccountActions(
	row AccountRow,
) []accountActionItem {
	capabilities := current.header.AccountActions.
		AccountActionCapabilities()
	reauthenticateAvailable := false
	if !nilInterface(current.header.AccountSetup) {
		reauthenticateAvailable =
			current.header.AccountSetup.AccountSetupAvailable()
	}
	return accountActionsWithCapabilities(
		row,
		current.activationAvailability,
		capabilities,
		reauthenticateAvailable,
	)
}

func accountActionTimeoutFor(action AccountAction) time.Duration {
	if action == AccountActionRefreshModels {
		return accountRefreshModelsTimeout
	}
	return accountActionTimeout
}

func accountRowIndex(rows []AccountRow, accountID string) int {
	for index, row := range rows {
		if row.AccountID == accountID {
			return index
		}
	}
	return 0
}

func nextEnabledAccountAction(
	actions []accountActionItem,
	current int,
) int {
	for index := current + 1; index < len(actions); index++ {
		if actions[index].enabled {
			return index
		}
	}
	return current
}

func previousEnabledAccountAction(
	actions []accountActionItem,
	current int,
) int {
	for index := current - 1; index >= 0; index-- {
		if actions[index].enabled {
			return index
		}
	}
	return current
}

func isEscapeKey(key tea.Key) bool {
	return key.Code == tea.KeyEscape || key.Code == tea.KeyEsc
}

func (current model) normalized() model {
	current.recalculateLayout(current.layout.Width, current.layout.Height)
	current.selection = clamp(current.selection, 0, len(mainMenuItems())-1) //nolint:staticcheck // Only the fixed array length is used; evaluating the pure menu constructor is unnecessary.
	if current.layout.Mode == layoutTooSmall {
		current.focus = focusRail
		current.contextOffset = 0
		return current
	}
	if !current.rootMenuVisible() {
		current.focus = focusContext
	} else if current.normalRootPanel() {
		current.focus = focusRail
		current.contextOffset = 0
	}
	filteredModels := current.filteredModels()
	if len(filteredModels) > 0 {
		current.modelSelection = clamp(
			current.modelSelection,
			0,
			len(filteredModels)-1,
		)
	} else {
		current.modelSelection = 0
	}
	if current.modelsSearch {
		current.modelsRefreshSelected = false
	} else if current.screen == screenModelsList &&
		current.modelsFlow == modelsFlowBrowse &&
		current.models.state != modelsNotLoaded &&
		current.models.state != modelsLoading {
		action := current.bulkRefreshActionItem()
		if !action.enabled {
			current.modelsRefreshSelected = false
		} else if len(filteredModels) == 0 {
			current.modelsRefreshSelected = true
		}
	}
	current.systemSelection = clamp(
		current.systemSelection,
		0,
		len(current.systemItems())-1,
	)
	if len(current.platforms.rows) > 0 {
		current.platformSelection = clamp(
			current.platformSelection,
			0,
			len(current.platforms.rows)-1,
		)
	} else {
		current.platformSelection = 0
	}
	if row, ok := current.selectedPlatformRow(); ok {
		actions := platformActions(row)
		if len(actions) > 0 {
			current.platformActionSelection = clamp(
				current.platformActionSelection,
				0,
				len(actions)-1,
			)
		} else {
			current.platformActionSelection = 0
		}
	} else {
		current.platformActionSelection = 0
	}
	if actions := serviceActions(current.service); len(actions) > 0 {
		current.serviceActionSelection = clamp(
			current.serviceActionSelection,
			0,
			len(actions)-1,
		)
	} else {
		current.serviceActionSelection = 0
	}
	if len(current.accounts.rows) > 0 {
		current.accountSelection = clamp(
			current.accountSelection,
			0,
			len(current.accounts.rows)-1,
		)
	} else if current.accounts.state != accountsLoading || current.accountResult != accountResultSuccess {
		current.accountSelection = 0
	}
	if len(current.apiKeys.rows) > 0 {
		current.apiKeySelection = clamp(
			current.apiKeySelection,
			0,
			len(current.apiKeys.rows)-1,
		)
		if current.screen == screenAPIKeys && current.apiKeyFlow == apiKeyFlowList && !current.helpVisible {
			current.ensureAPIKeySelectionVisible()
		}
	} else {
		current.apiKeySelection = 0
	}
	if current.screen == screenAPIKeys {
		switch current.apiKeyFlow {
		case apiKeyFlowDeleteConfirm:
			current.ensureConfirmationSelectionVisible()
		case apiKeyFlowCreated,
			apiKeyFlowCreateInput,
			apiKeyFlowCreating,
			apiKeyFlowCreateError,
			apiKeyFlowDeleting,
			apiKeyFlowDeleteError:
			current.contextOffset = 0
		}
	}

	viewport := current.contextViewport()
	current.contextOffset = viewport.Offset
	if current.rootMenuVisible() &&
		current.layout.Mode == layoutWide &&
		current.focus == focusContext &&
		!viewport.Scrollable {
		current.focus = focusRail
		viewport = current.contextViewport()
		current.contextOffset = viewport.Offset
	}
	return current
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

func (current model) updatePaste(message tea.PasteMsg) (tea.Model, tea.Cmd) {
	if current.setupFlow == setupFlowInput {
		if current.setupClipboardNotice == "url copied" {
			current.setupClipboardNotice = ""
		}
		trimmed := strings.Trim(message.Content, " \r\n")
		if len(trimmed) > 0 {
			if !printableSearchText(trimmed) {
				current.setupInputNotice = "Input contains invalid characters."
			} else if len(current.setupInput)+len(trimmed) > current.setupInputMaximum {
				current.setupInputNotice = "Input exceeds maximum length."
			} else {
				current.setupInput = current.setupRuntime.appendInput(
					current.setupInput,
					[]byte(trimmed),
				)
				current.setupInputNotice = ""
			}
		}
		return current.normalized(), nil
	}
	if current.screen == screenAPIKeys && current.apiKeyFlow == apiKeyFlowCreateInput {
		if len(message.Content) > 0 {
			if !printableSearchText(message.Content) {
				current.apiKeyInputNotice = "Input contains invalid characters."
			} else {
				current.apiKeyInputName += message.Content
				current.apiKeyInputNotice = ""
			}
		}
		return current.normalized(), nil
	}
	return current, nil
}

func (current model) updateWindowSize(message tea.WindowSizeMsg) (tea.Model, tea.Cmd) {
	current.recalculateLayout(message.Width, message.Height)
	current = current.normalized()
	current.keepResizedSelectionVisible()
	return current, nil
}

func (current model) updateBackgroundColor(message tea.BackgroundColorMsg) (tea.Model, tea.Cmd) {
	current.isDark = message.IsDark()
	current.backgroundKnown = true
	current.refreshStyles()
	return current, nil
}

func (current model) updateColorProfile(message tea.ColorProfileMsg) (tea.Model, tea.Cmd) {
	current.colorProfile = message.Profile
	current.colorEnabled = false
	current.plainTextFallback = false
	switch message.Profile.String() {
	case "ANSI", "ANSI256", "TrueColor":
		current.colorEnabled = true
	case "NoTTY":
		current.plainTextFallback = true
	}
	current.refreshStyles()
	return current, nil
}

func (current model) updateEnterKey(message tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if current.screen == screenRoot {
		switch current.selectedItem() {
		case "Exit":
			return current, tea.Quit
		case "Add Account":
			return current.updateAddAccountEnterKey(message)
		}
	}
	if current.screen == screenRoot {
		return current.updateRootOpenEnterKey(message)
	}
	return current.updateSubscreenEnterKey(message)
}

func (current model) updateRootOpenEnterKey(message tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch current.selectedItem() {
	case "Quota Status":
		return current.updateOpenQuotaEnterKey(message)
	case "Models":
		return current.updateOpenModelsEnterKey(message)
	case "Platforms":
		return current.updateOpenPlatformsEnterKey(message)
	case "Service":
		return current.updateOpenServiceEnterKey(message)
	case "API Keys":
		return current.updateOpenAPIKeysEnterKey(message)
	case "System":
		return current.updateOpenSystemEnterKey(message)
	case "Manage Accounts":
		return current.updateOpenAccountsEnterKey(message)
	}
	return current, nil
}

func (current model) updateSubscreenEnterKey(message tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch current.screen {
	case screenQuota:
		if current.quotaFlow == quotaFlowBrowse &&
			current.quota.state != quotaNotLoaded &&
			current.quota.state != quotaLoading {
			return current.updateQuotaEnterKey(message)
		}
	case screenModelsList:
		if current.modelsFlow == modelsFlowBrowse && !current.modelsSearch {
			if next, command, handled := current.updateModelsEnterKey(message); handled {
				return next, command
			}
		}
	case screenPlatforms:
		if current.platforms.state == platformsReady && len(current.platforms.rows) > 0 {
			return current.updatePlatformsEnterKey(message)
		}
	case screenPlatformDetail:
		return current.updatePlatformDetailEnterKey(message)
	case screenService:
		return current.updateServiceEnterKey(message)
	case screenAccountsList:
		if current.accounts.state == accountsReady && len(current.accounts.rows) > 0 {
			return current.updateAccountsEnterKey(message)
		}
	case screenAccountDetail:
		return current.updateAccountDetailEnterKey(message)
	case screenSystemList:
		return current.updateSystemEnterKey(message)
	case screenSystemDetail:
		if current.selectedSystemItem() == systemContinueSetup {
			if next, command, handled := current.updateContinueSetupEnterKey(message); handled {
				return next, command
			}
		}
	}
	return current, nil
}

func (current model) updateInterruptKey(message tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if current.bulkAction.state == bulkActionSlotRunning ||
		current.bulkAction.state == bulkActionSlotCancelling {
		switch current.screen {
		case screenModelsList:
			current.modelsFlow = modelsFlowCancelling
			current.contextOffset = 0
		case screenQuota:
			current.quotaFlow = quotaFlowCancelling
			current.contextOffset = 0
		}
		command := current.bulkAction.cancelAndJoin(true)
		return current.normalized(), command
	}
	if current.screen == screenAccountDetail &&
		current.accountFlow == accountFlowApplying {
		done, _ := current.actionRuntime.cancelActiveAndDone()
		if done != nil {
			return current, quitAfterAction(
				done,
				accountActionJoinTimeout,
				current.actionRuntime.markJoinUnverified,
			)
		}
		return current, tea.Quit
	}
	if current.screen == screenPlatformDetail &&
		current.platformCommandActive() &&
		(current.platformActionCancel != nil || current.platformActionDone != nil) {
		runtimeDone, owned := current.actionRuntime.cancelActiveAndDone()
		var done <-chan struct{}
		if owned {
			done = runtimeDone
		} else {
			if current.platformActionCancel != nil {
				current.platformActionCancel()
			}
			done = current.platformActionDone
		}
		current.platformActionCancel = nil
		current.platformActionDone = nil
		if done != nil {
			return current, quitAfterAction(
				done,
				platformActionJoinTimeout,
				current.actionRuntime.markJoinUnverified,
			)
		}
		return current, tea.Quit
	}
	if current.screen == screenService &&
		current.serviceFlow == serviceFlowApplying &&
		(current.serviceActionCancel != nil || current.serviceActionDone != nil) {
		runtimeDone, owned := current.actionRuntime.cancelActiveAndDone()
		var done <-chan struct{}
		if owned {
			done = runtimeDone
		} else {
			if current.serviceActionCancel != nil {
				current.serviceActionCancel()
			}
			done = current.serviceActionDone
		}
		current.serviceActionCancel = nil
		current.serviceActionDone = nil
		if done != nil {
			return current, quitAfterAction(
				done,
				serviceActionJoinTimeout,
				current.actionRuntime.markJoinUnverified,
			)
		}
		return current, tea.Quit
	}
	if current.screen == screenAPIKeys {
		current.cancelKeyClipboard()
		if current.apiKeysMutationRuntime != nil {
			current.apiKeysMutationRuntime.cancelActive()
		}
		if current.apiKeyCreatedResult != nil {
			if current.apiKeysMutationRuntime != nil {
				current.apiKeysMutationRuntime.disposeResult(current.apiKeyCreatedResult)
			} else {
				current.apiKeyCreatedResult.Dispose()
			}
			current.apiKeyCreatedResult = nil
		}
		return current, tea.Quit
	}
	return current, tea.Quit
}

func (current model) updateTooSmallKey(message tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	key := message.Key()
	if key.Text == "q" {
		if current.screen != screenRoot {
			return current.backOneLevel()
		}
		return current, tea.Quit
	}
	if isEscapeKey(key) && (current.screen == screenPlatformDetail || current.screen == screenAPIKeys) {
		return current.backOneLevel()
	}
	if isEscapeKey(key) && current.screen != screenRoot {
		return current.backToRoot(), nil
	}
	return current, nil
}

func (current model) updateQuitKey(message tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if current.screen != screenRoot {
		return current.backOneLevel()
	}
	return current, tea.Quit
}

func (current model) updateEscapeKey(message tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if current.screen == screenPlatformDetail || current.screen == screenAPIKeys {
		return current.backOneLevel()
	}
	if current.screen != screenRoot {
		return current.backToRoot(), nil
	}
	return current, nil
}

func (current model) updateHelpKey(message tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if current.helpVisible {
		return current.closeHelp(), nil
	}
	current.helpReturnFocus = current.focus
	current.helpVisible = true
	current.contextOffset = 0
	current.focus = focusContext
	return current.normalized(), nil
}

func (current model) updateTabKey(message tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if current.canToggleFocus(current.contextViewport().Scrollable) {
		if current.focus == focusRail {
			current.focus = focusContext
		} else {
			current.focus = focusRail
		}
		current = current.normalized()
	}
	return current, nil
}

func (current model) updateRootKey(message tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	key := message.Key()
	before := current.selection
	switch {
	case key.Code == tea.KeyUp || key.Text == "w":
		current.selection--
	case key.Code == tea.KeyDown || key.Text == "s":
		current.selection++
	default:
		return current, nil
	}
	current.selection = clamp(current.selection, 0, len(mainMenuItems())-1) //nolint:staticcheck // Only the fixed array length is used; evaluating the pure menu constructor is unnecessary.
	if current.selection != before {
		current.contextOffset = 0
	}
	return current.normalized(), nil
}

func (current model) updateContextScrollKey(message tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	key := message.Key()
	viewport := current.contextViewport()
	if !viewport.Scrollable {
		return current, nil
	}
	switch {
	case key.Code == tea.KeyUp || key.Text == "w":
		current.contextOffset--
	case key.Code == tea.KeyDown || key.Text == "s":
		current.contextOffset++
	case key.Code == tea.KeyPgUp:
		current.contextOffset -= max(viewport.Height, 1)
	case key.Code == tea.KeyPgDown:
		current.contextOffset += max(viewport.Height, 1)
	case key.Code == tea.KeyHome:
		current.contextOffset = 0
	case key.Code == tea.KeyEnd:
		current.contextOffset = viewport.MaxOffset
	default:
		return current, nil
	}
	return current.normalized(), nil
}

func (current model) updateAddAccountEnterKey(message tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	current.setupFlow = setupFlowProvider
	current.setupProviderSelection = 0
	current.setupKindSelection = 0
	current.setupAuthorizationContext = ""
	current.focus = focusContext
	current.contextOffset = 0
	return current.normalized(), nil
}

func (current model) updateOpenQuotaEnterKey(message tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	current.screen = screenQuota
	current.quota = quotaFact{state: quotaLoading}
	current.quotaRequest++
	current.quotaFlow = quotaFlowBrowse
	current.quotaConfirmationSelection = 0
	current.quotaPendingResult = BulkActionResult{}
	current.quotaReloadOK = false
	current.quotaNow = time.Now().UTC().Truncate(time.Minute)
	current.quotaTickGeneration++
	if current.quotaTickGeneration == 0 {
		current.quotaTickGeneration++
	}
	current.focus = focusContext
	current.contextOffset = 0
	current = current.normalized()
	return current, tea.Batch(
		loadQuotaWithRequest(current.header.Quota, quotaReadTimeout, current.quotaRequest),
		current.quotaMinuteTick(),
	)
}

func (current model) updateOpenModelsEnterKey(message tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	current.screen = screenModelsList
	current.models = modelsFact{state: modelsLoading}
	current.modelsRequest++
	current.modelsFlow = modelsFlowBrowse
	current.modelSelection = 0
	current.modelsRefreshSelected = current.bulkRefreshActionItem().enabled
	current.modelsConfirmationSelection = 0
	current.modelsPendingResult = BulkActionResult{}
	current.modelsReloadOK = false
	current.modelsSearch = false
	current.modelsQuery = ""
	current.focus = focusContext
	current.contextOffset = 0
	return current.normalized(), loadModelsWithRequest(
		current.header.Models,
		modelsReadTimeout,
		current.modelsRequest,
	)
}

func (current model) updateOpenPlatformsEnterKey(message tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	current.screen = screenPlatforms
	current.platforms = platformsFact{state: platformsLoading}
	current.platformsRequest++
	current.platformSelection = 0
	current.platformActionSelection = 0
	current.platformFlow = platformFlowDetail
	current.platformConfirmationSelection = 0
	current.clearPlatformActionValues()
	current.focus = focusContext
	current.contextOffset = 0
	return current.normalized(), loadPlatformsWithRequest(
		current.header.Platforms,
		platformReadTimeout,
		current.platformsRequest,
	)
}

func (current model) updateOpenServiceEnterKey(message tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	current.screen = screenService
	current.service = serviceFact{state: factLoading}
	current.serviceFactRequest++
	current.serviceFrame = 0
	current.serviceFlow = serviceFlowDetail
	current.serviceActionSelection = 0
	current.serviceConfirmationSelection = 0
	current.servicePendingAction = 0
	current.servicePendingOutcome = 0
	current.serviceRefreshPending = false
	current.focus = focusContext
	current.contextOffset = 0
	return current.normalized(), loadServiceFactWithRequest(
		current.header.Service,
		current.serviceFactRequest,
		headerFactTimeout,
	)
}

func (current model) updateOpenAPIKeysEnterKey(_ tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	current.screen = screenAPIKeys
	current.apiKeySelection = 0
	current.apiKeyTargetID = ""
	current.focus = focusContext
	current.contextOffset = 0
	var command tea.Cmd
	current, command = current.triggerAPIKeysLoad()
	return current.normalized(), command
}

func (current model) updateOpenSystemEnterKey(message tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	current.screen = screenSystemList
	current.systemSelection = 0
	current.continueSetupSelection = 0
	current.setupReadiness = setupReadinessFact{state: systemLoading}
	current.setupReadinessRequest++
	current.focus = focusContext
	current.contextOffset = 0
	return current.normalized(), loadSetupReadiness(
		current.header.SetupReadiness,
		setupReadinessReadTimeout,
		current.setupReadinessRequest,
	)
}

func (current model) updateOpenAccountsEnterKey(message tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	current.screen = screenAccountsList
	current.accounts = accountsFact{state: accountsLoading}
	current.accountSelection = 0
	current.accountListNotice = ""
	current.focus = focusContext
	current.contextOffset = 0
	var availCmd tea.Cmd
	current, availCmd = current.triggerActivationAvailabilityLoad()
	current.accountsRequest++
	accountsCmd := loadAccountsWithRequest(
		current.header.Accounts,
		accountsReadTimeout,
		current.accountsRequest,
	)
	if availCmd != nil {
		return current.normalized(), tea.Batch(
			accountsCmd,
			availCmd,
		)
	}
	return current.normalized(), accountsCmd
}
