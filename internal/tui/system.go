package tui

import (
	"context"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

const (
	diagnosticsReadTimeout    = 2 * time.Second
	gatewayStatusReadTimeout  = 5 * time.Second
	setupReadinessReadTimeout = 5 * time.Second
)

type SetupReadinessReader interface {
	ReadSetupReadiness(context.Context) (SetupReadiness, error)
}

type SetupReadiness struct {
	AccountReady  bool
	PlatformReady bool
	ServiceReady  bool
}

type DiagnosticsReader interface {
	ReadDiagnostics(context.Context) (DiagnosticsReport, error)
}

type DiagnosticsReport struct {
	Status string
	Groups []DiagnosticsGroup
}

type DiagnosticsGroup struct {
	ID     string
	Label  string
	Checks []DiagnosticsCheck
}

type DiagnosticsCheck struct {
	Message string
	Status  string
	Code    string
	Action  string
}

type GatewayStatusReader interface {
	ReadGatewayStatus(context.Context) (GatewayStatus, error)
}

type GatewayStatus struct {
	Status  string
	Serving bool
}

type AboutFacts struct {
	Product        string
	Executable     string
	Version        string
	Revision       string
	GatewayAddress string
	StateRoot      string
	License        string
	Disclaimer     string
}

type systemItem uint8

const (
	systemDiagnostics systemItem = iota
	systemGatewayStatus
	systemAbout
	systemContinueSetup
)

type setupStep uint8

const (
	setupStepAccount setupStep = iota
	setupStepPlatform
	setupStepService
)

type systemFactState uint8

const (
	systemNotLoaded systemFactState = iota
	systemLoading
	systemReady
	systemUnavailable
)

type diagnosticsFact struct {
	state  systemFactState
	report DiagnosticsReport
}

type gatewayStatusFact struct {
	state  systemFactState
	status GatewayStatus
}

type setupReadinessFact struct {
	state     systemFactState
	readiness SetupReadiness
}

type diagnosticsMessage struct {
	requestID uint64
	report    DiagnosticsReport
	ok        bool
}

type gatewayStatusMessage struct {
	requestID uint64
	status    GatewayStatus
	ok        bool
}

type setupReadinessMessage struct {
	readiness SetupReadiness
	ok        bool
	request   uint64
}

func (current model) systemItems() []systemItem {
	items := []systemItem{
		systemDiagnostics,
		systemGatewayStatus,
		systemAbout,
	}
	if current.setupReadiness.state == systemReady &&
		current.setupReadiness.readiness.hasMissingSteps() {
		items = append(items, systemContinueSetup)
	}
	return items
}

func (current model) selectedSystemItem() systemItem {
	items := current.systemItems()
	return items[clamp(current.systemSelection, 0, len(items)-1)]
}

func systemItemLabel(item systemItem) string {
	switch item {
	case systemDiagnostics:
		return "Diagnostics"
	case systemGatewayStatus:
		return "Gateway Status"
	case systemAbout:
		return "About"
	case systemContinueSetup:
		return "Continue Setup"
	default:
		return ""
	}
}

func loadSetupReadiness(
	reader SetupReadinessReader,
	timeout time.Duration,
	request uint64,
) tea.Cmd {
	return func() tea.Msg {
		if nilInterface(reader) || timeout <= 0 {
			return setupReadinessMessage{request: request}
		}
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		readiness, err := reader.ReadSetupReadiness(ctx)
		return setupReadinessMessage{
			readiness: readiness,
			ok:        err == nil,
			request:   request,
		}
	}
}

func loadDiagnostics(reader DiagnosticsReader, timeout time.Duration) tea.Cmd {
	return loadDiagnosticsWithRequest(reader, timeout, 0)
}

func loadDiagnosticsWithRequest(
	reader DiagnosticsReader,
	timeout time.Duration,
	requestID uint64,
) tea.Cmd {
	return func() tea.Msg {
		if nilInterface(reader) || timeout <= 0 {
			return diagnosticsMessage{requestID: requestID}
		}
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		report, err := reader.ReadDiagnostics(ctx)
		return diagnosticsMessage{
			requestID: requestID,
			report:    cloneDiagnosticsReport(report),
			ok:        err == nil && report.valid(),
		}
	}
}

func loadGatewayStatus(reader GatewayStatusReader, timeout time.Duration) tea.Cmd {
	return loadGatewayStatusWithRequest(reader, timeout, 0)
}

func loadGatewayStatusWithRequest(
	reader GatewayStatusReader,
	timeout time.Duration,
	requestID uint64,
) tea.Cmd {
	return func() tea.Msg {
		if nilInterface(reader) || timeout <= 0 {
			return gatewayStatusMessage{requestID: requestID}
		}
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		status, err := reader.ReadGatewayStatus(ctx)
		return gatewayStatusMessage{
			requestID: requestID,
			status:    status,
			ok:        err == nil && status.valid(),
		}
	}
}

func (report DiagnosticsReport) valid() bool {
	if !validSystemText(report.Status) || len(report.Groups) == 0 {
		return false
	}
	for _, group := range report.Groups {
		if !validSystemText(group.ID) || !validSystemText(group.Label) ||
			len(group.Checks) == 0 {
			return false
		}
		for _, check := range group.Checks {
			if !validSystemText(check.Message) || !validSystemText(check.Status) || !validSystemText(check.Code) ||
				(check.Action != "" && !validSystemText(check.Action)) {
				return false
			}
		}
	}
	return true
}

func (status GatewayStatus) valid() bool {
	switch status.Status {
	case "starting", "ready", "degraded", "stopping":
		return true
	default:
		return false
	}
}

func (facts AboutFacts) valid() bool {
	return validSystemText(facts.Product) &&
		validSystemText(facts.Executable) &&
		validSystemText(facts.Version) &&
		validSystemText(facts.Revision) &&
		validSystemText(facts.GatewayAddress) &&
		validSystemText(facts.StateRoot) &&
		validSystemText(facts.License) &&
		validSystemText(facts.Disclaimer)
}

func validSystemText(value string) bool {
	if value == "" || !utf8.ValidString(value) ||
		strings.TrimSpace(value) != value {
		return false
	}
	for _, character := range value {
		if unicode.IsControl(character) {
			return false
		}
	}
	return true
}

func cloneDiagnosticsReport(report DiagnosticsReport) DiagnosticsReport {
	cloned := DiagnosticsReport{
		Status: report.Status,
		Groups: make([]DiagnosticsGroup, len(report.Groups)),
	}
	for groupIndex, group := range report.Groups {
		cloned.Groups[groupIndex] = DiagnosticsGroup{
			ID:     group.ID,
			Label:  group.Label,
			Checks: append([]DiagnosticsCheck(nil), group.Checks...),
		}
	}
	return cloned
}

func systemListPresentation(
	fact setupReadinessFact,
	selection int,
) contextPresentation {
	current := model{setupReadiness: fact}
	items := current.systemItems()
	lines := make([]string, 0, len(items)+1)
	for _, item := range items {
		lines = append(lines, systemItemLabel(item))
	}
	presentation := contextPresentation{
		title:        "System",
		lines:        lines,
		lineStatuses: map[int]semanticStatus{},
	}
	selected := clamp(selection, 0, len(items)-1)
	presentation.selectedLine = &selected
	switch fact.state {
	case systemLoading:
		presentation.lines = append(
			presentation.lines,
			"Setup readiness: Loading…",
		)
		presentation.lineStatuses[len(presentation.lines)-1] = statusLoading
	case systemUnavailable:
		presentation.lines = append(
			presentation.lines,
			"Setup readiness could not be determined.",
		)
		presentation.lineStatuses[len(presentation.lines)-1] = statusError
	}
	return presentation
}

func continueSetupPresentation(
	fact setupReadinessFact,
	selection int,
) contextPresentation {
	if fact.state != systemReady || !fact.readiness.hasMissingSteps() {
		return contextPresentation{
			title: "Continue Setup",
			lines: []string{"Setup readiness could not be determined."},
		}
	}
	steps := setupSteps()
	lines := make([]string, len(steps))
	statuses := make(map[int]semanticStatus, len(steps))
	for index, step := range steps {
		label := setupStepLabel(step)
		if fact.readiness.stepReady(step) {
			lines[index] = label + " · Complete"
			statuses[index] = statusSuccess
		} else {
			lines[index] = label + " · Action required"
			statuses[index] = statusWarning
		}
	}
	selected := clamp(selection, 0, len(steps)-1)
	return contextPresentation{
		title:        "Continue Setup",
		lines:        lines,
		selectedLine: &selected,
		lineStatuses: statuses,
	}
}

func setupSteps() [3]setupStep {
	return [3]setupStep{setupStepAccount, setupStepPlatform, setupStepService}
}

func setupStepLabel(step setupStep) string {
	switch step {
	case setupStepAccount:
		return "Account"
	case setupStepPlatform:
		return "Platform"
	case setupStepService:
		return "Background service"
	default:
		return ""
	}
}

func (readiness SetupReadiness) stepReady(step setupStep) bool {
	switch step {
	case setupStepAccount:
		return readiness.AccountReady
	case setupStepPlatform:
		return readiness.PlatformReady
	case setupStepService:
		return readiness.ServiceReady
	default:
		return true
	}
}

func (readiness SetupReadiness) hasMissingSteps() bool {
	for _, step := range setupSteps() {
		if !readiness.stepReady(step) {
			return true
		}
	}
	return false
}

func (readiness SetupReadiness) firstMissingStep() int {
	for index, step := range setupSteps() {
		if !readiness.stepReady(step) {
			return index
		}
	}
	return 0
}

func (readiness SetupReadiness) nextMissingStep(current int) int {
	steps := setupSteps()
	for index := clamp(current, 0, len(steps)-1) + 1; index < len(steps); index++ {
		if !readiness.stepReady(steps[index]) {
			return index
		}
	}
	return current
}

func (readiness SetupReadiness) previousMissingStep(current int) int {
	steps := setupSteps()
	for index := clamp(current, 0, len(steps)-1) - 1; index >= 0; index-- {
		if !readiness.stepReady(steps[index]) {
			return index
		}
	}
	return current
}

func (current model) selectedContinueSetupStep() (setupStep, bool) {
	if current.setupReadiness.state != systemReady ||
		!current.setupReadiness.readiness.hasMissingSteps() {
		return 0, false
	}
	steps := setupSteps()
	selection := clamp(current.continueSetupSelection, 0, len(steps)-1)
	step := steps[selection]
	return step, !current.setupReadiness.readiness.stepReady(step)
}

func diagnosticsPresentation(fact diagnosticsFact) contextPresentation {
	switch fact.state {
	case systemLoading:
		return contextPresentation{
			title: "Diagnostics",
			lines: []string{"Loading diagnostics…"},
		}
	case systemUnavailable:
		return contextPresentation{
			title: "Diagnostics",
			lines: []string{"Diagnostics could not be read."},
		}
	case systemReady:
		lines := []string{"Overall: " + diagnosticsOverallText(fact.report.Status)}
		headings := make(map[int]bool)
		statuses := map[int]semanticStatus{
			0: diagnosticsSemanticStatus(fact.report.Status),
		}
		for _, group := range fact.report.Groups {
			headings[len(lines)] = true
			lines = append(lines, group.Label)
			for _, check := range group.Checks {
				line := "[" + diagnosticsCheckLabel(check.Status) + "] " + check.Message + " (" + check.Code + ")"
				lines = append(lines, line)
				statuses[len(lines)-1] = diagnosticsSemanticStatus(check.Status)
			}
		}
		return contextPresentation{
			title:        "Diagnostics",
			lines:        lines,
			lineStatuses: statuses,
			lineHeadings: headings,
		}
	default:
		return contextPresentation{title: "Diagnostics"}
	}
}

func (current model) diagnosticsContextPresentation() contextPresentation {
	presentation := diagnosticsPresentation(current.diagnostics)
	lines := make([]string, 0, len(presentation.lines))
	statuses := make(map[int]semanticStatus)
	headings := make(map[int]bool)
	for index, line := range presentation.lines {
		if presentation.lineHeadings[index] {
			headings[len(lines)] = true
		}
		status, hasStatus := presentation.lineStatuses[index]
		if !hasStatus {
			lines = append(lines, line)
			continue
		}
		statuses[len(lines)] = status
		indicatorWidth := lipgloss.Width(current.styles.statusIndicator(status, 0) + " ")
		wrapped := strings.Split(ansi.Wrap(line, max(current.contextContentWidth()-indicatorWidth, 1), ""), "\n")
		lines = append(lines, wrapped[0])
		for _, continuation := range wrapped[1:] {
			lines = append(lines, strings.Repeat(" ", indicatorWidth)+continuation)
		}
	}
	presentation.lines = lines
	presentation.lineStatuses = statuses
	presentation.lineHeadings = headings
	return presentation
}

func gatewayStatusPresentation(fact gatewayStatusFact, service serviceFact) contextPresentation {
	switch fact.state {
	case systemLoading:
		return contextPresentation{
			title: "Gateway Status",
			lines: []string{"Checking gateway status…"},
		}
	case systemUnavailable:
		return contextPresentation{
			title: "Gateway Status",
			lines: []string{"Gateway status could not be read."},
		}
	case systemReady:
		serving := "No"
		if fact.status.Serving {
			serving = "Yes"
		}
		status, text := serviceFactPresentation(service)
		servingStatus := statusError
		if fact.status.Serving {
			servingStatus = statusSuccess
		}
		return contextPresentation{
			title: "Gateway Status",
			lines: []string{"Service: " + text, "Serving requests: " + serving,
				"Technical details", "Lifecycle: " + fact.status.Status},
			lineStatuses: map[int]semanticStatus{0: status, 1: servingStatus, 3: gatewaySemanticStatus(fact.status.Status)},
			lineHeadings: map[int]bool{2: true},
		}
	default:
		return contextPresentation{title: "Gateway Status"}
	}
}

func aboutPresentation(facts AboutFacts) contextPresentation {
	return contextPresentation{
		title: "About",
		lines: []string{
			"Product: " + facts.Product,
			"Executable: " + facts.Executable,
			"Version: " + facts.Version,
			"Revision: " + facts.Revision,
			"Gateway: " + facts.GatewayAddress,
			"State root: " + facts.StateRoot,
			"License: " + facts.License,
			"Compatibility: " + facts.Disclaimer,
		},
	}
}

func diagnosticsOverallText(status string) string {
	switch status {
	case "ok":
		return "OK"
	case "info":
		return "Info"
	case "warning":
		return "Warning"
	case "unsafe":
		return "Unsafe"
	default:
		return status
	}
}

func diagnosticsCheckLabel(status string) string {
	switch status {
	case "warning":
		return "WARN"
	default:
		return strings.ToUpper(status)
	}
}

func diagnosticsSemanticStatus(status string) semanticStatus {
	switch status {
	case "ok":
		return statusSuccess
	case "info":
		return statusIdle
	case "warning":
		return statusWarning
	case "unsafe":
		return statusError
	default:
		return statusIdle
	}
}

func gatewaySemanticStatus(status string) semanticStatus {
	switch status {
	case "ready":
		return statusSuccess
	case "degraded", "stopping":
		return statusWarning
	default:
		return statusIdle
	}
}

func (current model) updateDiagnostics(message diagnosticsMessage) (tea.Model, tea.Cmd) {
	if current.screen != screenSystemDetail ||
		current.selectedSystemItem() != systemDiagnostics ||
		current.diagnostics.state != systemLoading ||
		message.requestID != current.diagnosticsRequest {
		return current, nil
	}
	current.diagnostics = diagnosticsFact{state: systemUnavailable}
	if message.ok {
		current.diagnostics = diagnosticsFact{
			state:  systemReady,
			report: cloneDiagnosticsReport(message.report),
		}
	}
	current.contextOffset = 0
	current = current.normalized()
	return current, nil
}

func (current model) updateGatewayStatus(message gatewayStatusMessage) (tea.Model, tea.Cmd) {
	if current.screen != screenSystemDetail ||
		current.selectedSystemItem() != systemGatewayStatus ||
		current.gatewayStatus.state != systemLoading ||
		message.requestID != current.gatewayStatusRequest {
		return current, nil
	}
	current.gatewayStatus = gatewayStatusFact{state: systemUnavailable}
	if message.ok {
		current.gatewayStatus = gatewayStatusFact{
			state:  systemReady,
			status: message.status,
		}
	}
	current.contextOffset = 0
	current = current.normalized()
	return current, nil
}

func (current model) updateSetupReadiness(message setupReadinessMessage) (tea.Model, tea.Cmd) {
	if (current.screen != screenSystemList &&
		current.screen != screenSystemDetail) ||
		current.setupReadiness.state != systemLoading ||
		message.request != current.setupReadinessRequest {
		return current, nil
	}
	current.setupReadiness = setupReadinessFact{state: systemUnavailable}
	if message.ok {
		current.setupReadiness = setupReadinessFact{
			state:     systemReady,
			readiness: message.readiness,
		}
	}
	if current.screen == screenSystemList {
		current.systemSelection = clamp(
			current.systemSelection,
			0,
			len(current.systemItems())-1,
		)
		current.contextOffset = 0
		current = current.normalized()
	}
	return current, nil
}

func (current model) updateSystemEnterKey(message tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	selected := current.selectedSystemItem()
	switch selected {
	case systemDiagnostics:
		current.screen = screenSystemDetail
		current.contextOffset = 0
		current.diagnostics = diagnosticsFact{state: systemLoading}
		current.diagnosticsRequest++
		return current.normalized(), loadDiagnosticsWithRequest(
			current.header.Diagnostics,
			diagnosticsReadTimeout,
			current.diagnosticsRequest,
		)
	case systemGatewayStatus:
		current.screen = screenSystemDetail
		current.contextOffset = 0
		current.gatewayStatus = gatewayStatusFact{state: systemLoading}
		current.gatewayStatusRequest++
		return current.normalized(), loadGatewayStatusWithRequest(
			current.header.Gateway,
			gatewayStatusReadTimeout,
			current.gatewayStatusRequest,
		)
	case systemContinueSetup:
		current.screen = screenSystemDetail
		current.contextOffset = 0
		current.continueSetupSelection =
			current.setupReadiness.readiness.firstMissingStep()
		return current.normalized(), nil
	default:
		current.screen = screenSystemDetail
		current.contextOffset = 0
		return current.normalized(), nil
	}
}

func (current model) updateContinueSetupEnterKey(message tea.KeyPressMsg) (tea.Model, tea.Cmd, bool) {
	step, ok := current.selectedContinueSetupStep()
	if !ok {
		return current, nil, true
	}
	switch step {
	case setupStepAccount:
		current.setupFlow = setupFlowProvider
		current.setupProviderSelection = 0
		current.setupKindSelection = 0
		current.setupAuthorizationContext = ""
		current.contextOffset = 0
		return current.normalized(), nil, true
	case setupStepPlatform:
		current.screen = screenPlatforms
		current.platforms = platformsFact{state: platformsLoading}
		current.platformsRequest++
		current.platformSelection = 0
		current.platformActionSelection = 0
		current.platformFlow = platformFlowDetail
		current.platformConfirmationSelection = 0
		current.clearPlatformActionValues()
		current.contextOffset = 0
		return current.normalized(), loadPlatformsWithRequest(
			current.header.Platforms,
			platformReadTimeout,
			current.platformsRequest,
		), true
	case setupStepService:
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
		current.contextOffset = 0
		return current.normalized(), loadServiceFactWithRequest(
			current.header.Service,
			current.serviceFactRequest,
			headerFactTimeout,
		), true
	}
	return current, nil, false
}

func (current model) updateSystemKey(message tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	key := message.Key()
	before := current.systemSelection
	switch {
	case key.Code == tea.KeyUp || key.Text == "w":
		current.systemSelection--
	case key.Code == tea.KeyDown || key.Text == "s":
		current.systemSelection++
	default:
		return current, nil
	}
	current.systemSelection = clamp(
		current.systemSelection,
		0,
		len(current.systemItems())-1,
	)
	if current.systemSelection != before {
		current.contextOffset = 0
	}
	return current.normalized(), nil
}

func (current model) updateContinueSetupKey(message tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	key := message.Key()
	before := current.continueSetupSelection
	switch {
	case key.Code == tea.KeyUp || key.Text == "w":
		current.continueSetupSelection =
			current.setupReadiness.readiness.previousMissingStep(before)
	case key.Code == tea.KeyDown || key.Text == "s":
		current.continueSetupSelection =
			current.setupReadiness.readiness.nextMissingStep(before)
	default:
		return current, nil
	}
	if current.continueSetupSelection != before {
		current.contextOffset = 0
	}
	return current.normalized(), nil
}

func (current model) systemListContextPresentation() contextPresentation {
	return systemListPresentation(
		current.setupReadiness,
		current.systemSelection,
	)
}

func (current model) systemDetailContextPresentation() contextPresentation {
	switch current.selectedSystemItem() {
	case systemDiagnostics:
		return current.diagnosticsContextPresentation()
	case systemGatewayStatus:
		return gatewayStatusPresentation(current.gatewayStatus, current.service)
	case systemContinueSetup:
		return continueSetupPresentation(
			current.setupReadiness,
			current.continueSetupSelection,
		)
	default:
		return aboutPresentation(current.header.About)
	}
}

func (current model) systemListKeyHints(hints []keyHint) []keyHint {
	hints = append(hints, keyHint{
		key:        "Enter",
		action:     "Open",
		helpAction: "Open the selected system screen",
	})
	return hints
}

func (current model) continueSetupKeyHints(hints []keyHint) []keyHint {
	hints = append(hints,
		keyHint{
			key:        "Enter",
			action:     "Open",
			helpAction: "Open the selected setup step",
		},
		keyHint{
			key:        "↑/w",
			action:     "Up",
			helpKeys:   []string{"↑", "w"},
			helpAction: "Select the previous incomplete setup step",
		},
		keyHint{
			key:        "↓/s",
			action:     "Down",
			helpKeys:   []string{"↓", "s"},
			helpAction: "Select the next incomplete setup step",
		},
	)
	return hints
}

func (current model) systemNavigationKeyHints(hints []keyHint) []keyHint {
	hints = append(hints,
		keyHint{
			key:        "↑/w",
			action:     "Up",
			helpKeys:   []string{"↑", "w"},
			helpAction: "Select the previous system screen",
		},
		keyHint{
			key:        "↓/s",
			action:     "Down",
			helpKeys:   []string{"↓", "s"},
			helpAction: "Select the next system screen",
		},
	)
	return hints
}
