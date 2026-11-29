package tui

import (
	"context"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"charm.land/lipgloss/v2"
)

type headerServiceStub struct {
	status        ServiceStatus
	err           error
	calls         int
	mutationCalls int
}

func (reader *headerServiceStub) ReadServiceStatus(context.Context) (ServiceStatus, error) {
	reader.calls++
	return reader.status, reader.err
}

type headerAvailabilityStub struct {
	count int
	err   error
	calls int
}

type headerQuotaStub struct {
	rows          []QuotaRow
	err           error
	calls         int
	networkCalls  int
	mutationCalls int
}

type headerModelsStub struct {
	rows                          []ModelRow
	skippedRows                   int
	catalogVariantsOmitted        uint64
	modelCatalogIdentityConflicts uint64
	modelCatalogRefreshRequired   bool
	err                           error
	calls                         int
	networkCalls                  int
	mutationCalls                 int
}

type headerBulkActionsStub struct {
	result    BulkActionResult
	calls     int
	lastKind  BulkActionKind
	onExecute func(context.Context, BulkActionKind)
}

func (executor *headerBulkActionsStub) ExecuteBulkAction(
	ctx context.Context,
	kind BulkActionKind,
) BulkActionResult {
	executor.calls++
	executor.lastKind = kind
	if executor.onExecute != nil {
		executor.onExecute(ctx, kind)
	}
	if executor.result.valid() {
		return executor.result
	}
	return BulkActionResult{
		Outcome:         BulkActionRefreshed,
		CleanupVerified: true,
	}
}

func (reader *headerModelsStub) ReadModels(
	context.Context,
) (ModelsReadResult, error) {
	reader.calls++
	return ModelsReadResult{
		Rows:                          cloneModelRows(reader.rows),
		SkippedRows:                   reader.skippedRows,
		CatalogVariantsOmitted:        reader.catalogVariantsOmitted,
		ModelCatalogIdentityConflicts: reader.modelCatalogIdentityConflicts,
		ModelCatalogRefreshRequired:   reader.modelCatalogRefreshRequired,
	}, reader.err
}

func (reader *headerQuotaStub) ReadQuotaStatus(
	context.Context,
) ([]QuotaRow, error) {
	reader.calls++
	return append([]QuotaRow(nil), reader.rows...), reader.err
}

func (reader *headerAvailabilityStub) AvailableAccountCount(context.Context) (int, error) {
	reader.calls++
	return reader.count, reader.err
}

type blockingHeaderService struct{}

func (*blockingHeaderService) ReadServiceStatus(ctx context.Context) (ServiceStatus, error) {
	<-ctx.Done()
	return 0, ctx.Err()
}

type blockingHeaderAvailability struct{}

func (*blockingHeaderAvailability) AvailableAccountCount(ctx context.Context) (int, error) {
	<-ctx.Done()
	return 0, ctx.Err()
}

type headerDiagnosticsStub struct {
	calls int
}

func (stub *headerDiagnosticsStub) ReadDiagnostics(
	context.Context,
) (DiagnosticsReport, error) {
	stub.calls++
	return DiagnosticsReport{
		Status: "ok",
		Groups: []DiagnosticsGroup{{
			ID:    "system",
			Label: "System",
			Checks: []DiagnosticsCheck{{
				Status:  "ok",
				Code:    "system_supported",
				Message: "Supported operating system and architecture.",
			}},
		}},
	}, nil
}

type headerGatewayStatusStub struct{}

func (*headerGatewayStatusStub) ReadGatewayStatus(
	context.Context,
) (GatewayStatus, error) {
	return GatewayStatus{Status: "ready", Serving: true}, nil
}

type headerSetupReadinessStub struct {
	readiness SetupReadiness
	err       error
	calls     int
}

func (reader *headerSetupReadinessStub) ReadSetupReadiness(
	context.Context,
) (SetupReadiness, error) {
	reader.calls++
	return reader.readiness, reader.err
}

type headerAccountsStub struct {
	rows            []AccountRow
	err             error
	calls           int
	oauthCalls      int
	networkCalls    int
	mutationCalls   int
	credentialReads int
}

func (reader *headerAccountsStub) ReadAccounts(
	context.Context,
) ([]AccountRow, error) {
	reader.calls++
	return cloneAccountRows(reader.rows), reader.err
}

type headerAccountActionsStub struct {
	outcome       AccountActionOutcome
	calls         int
	enableCalls   int
	disableCalls  int
	preferCalls   int
	deleteCalls   int
	refreshCalls  int
	lastAccountID string
	onExecute     func(AccountAction, string)
	capabilities  AccountActionCapabilities
}

type headerServiceActionsStub struct {
	outcome ServiceActionOutcome
	calls   []ServiceAction
	block   func(context.Context)
}

type headerPlatformActionsStub struct{}

func (*headerPlatformActionsStub) InspectPlatformAction(
	context.Context,
	string,
) (PlatformActionInspection, PlatformActionOutcome) {
	return nil, PlatformActionUnavailable
}

func (*headerPlatformActionsStub) PlanPlatformAction(
	context.Context,
	PlatformActionInspection,
	PlatformAction,
) (PlatformActionPlan, PlatformActionOutcome) {
	return nil, PlatformActionUnavailable
}

func (*headerPlatformActionsStub) ApplyPlatformAction(
	context.Context,
	PlatformActionPlan,
) PlatformActionOutcome {
	return PlatformActionUnavailable
}

func (stub *headerServiceActionsStub) ExecuteServiceAction(
	ctx context.Context,
	action ServiceAction,
) ServiceActionOutcome {
	stub.calls = append(stub.calls, action)
	if stub.block != nil {
		stub.block(ctx)
	}
	if stub.outcome == 0 {
		return ServiceActionInstalled
	}
	return stub.outcome
}

type headerAccountSetupStub struct {
	providers []AccountSetupProvider
	available bool
	session   AccountSetupSession
	starts    int
	request   AccountSetupRequest
}

func (stub *headerAccountSetupStub) AccountSetupProviders() []AccountSetupProvider {
	return append([]AccountSetupProvider(nil), stub.providers...)
}

func (stub *headerAccountSetupStub) AccountSetupAvailable() bool {
	return stub.available
}

func (stub *headerAccountSetupStub) StartAccountSetup(
	request AccountSetupRequest,
) AccountSetupSession {
	stub.starts++
	stub.request = request
	return stub.session
}

func (executor *headerAccountActionsStub) ExecuteAccountAction(
	_ context.Context,
	action AccountAction,
	accountID string,
) AccountActionOutcome {
	executor.calls++
	executor.lastAccountID = accountID
	if executor.onExecute != nil {
		executor.onExecute(action, accountID)
	}
	switch action {
	case AccountActionEnable:
		executor.enableCalls++
	case AccountActionDisable:
		executor.disableCalls++
	case AccountActionPrefer:
		executor.preferCalls++
	case AccountActionDelete:
		executor.deleteCalls++
	case AccountActionRefreshModels:
		executor.refreshCalls++
	}
	if executor.outcome == 0 {
		return AccountActionSucceeded
	}
	return executor.outcome
}

func (executor *headerAccountActionsStub) AccountActionCapabilities() AccountActionCapabilities {
	return executor.capabilities
}

type headerAPIKeysStub struct {
	rows  []APIKeyRow
	err   error
	calls int
}

func (stub *headerAPIKeysStub) ReadAPIKeys(context.Context) ([]APIKeyRow, error) {
	stub.calls++
	if stub.err != nil {
		return nil, stub.err
	}
	return cloneAPIKeyRows(stub.rows), nil
}

type headerActivationAvailabilityStub struct {
	availability ActivationAvailability
	err          error
	calls        int
}

func (stub *headerActivationAvailabilityStub) ReadActivationAvailability(context.Context) (ActivationAvailability, error) {
	stub.calls++
	if stub.err != nil {
		return ActivationAvailability{}, stub.err
	}
	return stub.availability, nil
}

type headerAPIKeyActionsStub struct {
	createResult APIKeyCreationResult
	createErr    error
	deleteErr    error
	validateErr  error
}

func (stub *headerAPIKeyActionsStub) ValidateKeyName(name string) error {
	return stub.validateErr
}

func (stub *headerAPIKeyActionsStub) CreateAPIKey(context.Context, string) (APIKeyCreationResult, error) {
	if stub.createErr != nil {
		return nil, stub.createErr
	}
	return stub.createResult, nil
}

func (stub *headerAPIKeyActionsStub) DeleteAPIKey(context.Context, string) error {
	return stub.deleteErr
}

func testHeaderDependencies() HeaderDependencies {
	return HeaderDependencies{
		Version:    "test-version",
		APIBaseURL: "http://127.0.0.1:8765/v1",
		Service: &headerServiceStub{
			status: ServiceStatusRunning,
		},
		ServiceActions:         &headerServiceActionsStub{},
		Availability:           &headerAvailabilityStub{count: 2},
		Quota:                  &headerQuotaStub{},
		Models:                 &headerModelsStub{},
		BulkActions:            &headerBulkActionsStub{},
		Platforms:              &headerPlatformsStub{},
		PlatformActions:        &headerPlatformActionsStub{},
		Accounts:               &headerAccountsStub{},
		AccountActions:         &headerAccountActionsStub{},
		AccountSetup:           &headerAccountSetupStub{},
		SetupReadiness:         &headerSetupReadinessStub{},
		RootOverview:           &headerRootOverviewStub{},
		Diagnostics:            &headerDiagnosticsStub{},
		Gateway:                &headerGatewayStatusStub{},
		APIKeys:                &headerAPIKeysStub{},
		APIKeyActions:          &headerAPIKeyActionsStub{},
		ActivationAvailability: &headerActivationAvailabilityStub{},
		ClipboardWriter:        func(context.Context, string) error { return nil },
		About: AboutFacts{
			Product:        "w8ro",
			Executable:     "w8ro",
			Version:        "test-version",
			Revision:       "test-revision",
			GatewayAddress: "127.0.0.1:8765",
			StateRoot:      "~/.w8ro",
			License:        "MIT",
			Disclaimer:     "Unsupported compatibility mode.",
		},
	}
}

func TestHeaderFactCommandsAreBoundedAndTyped(t *testing.T) {
	serviceMessage := loadServiceFact(
		&blockingHeaderService{},
		time.Millisecond,
	)().(serviceFactMessage)
	if serviceMessage.ok {
		t.Fatal("timed-out service fact reported success")
	}
	availabilityMessage := loadAvailabilityFact(
		&blockingHeaderAvailability{},
		1,
		time.Millisecond,
	)().(availabilityFactMessage)
	if availabilityMessage.ok || availabilityMessage.request != 1 {
		t.Fatal("timed-out availability fact reported success")
	}

	service := &headerServiceStub{status: ServiceStatusRunning}
	availability := &headerAvailabilityStub{count: 1}
	serviceMessage = loadServiceFact(service, time.Second)().(serviceFactMessage)
	availabilityMessage = loadAvailabilityFact(availability, 2, time.Second)().(availabilityFactMessage)
	if !serviceMessage.ok || serviceMessage.status != ServiceStatusRunning ||
		!availabilityMessage.ok || availabilityMessage.count != 1 || availabilityMessage.request != 2 ||
		service.calls != 1 || availability.calls != 1 {
		t.Fatalf(
			"fact messages/calls = %#v/%#v/%d/%d",
			serviceMessage,
			availabilityMessage,
			service.calls,
			availability.calls,
		)
	}
}

func TestHeaderPresentationMapsStatusesCountsAndUnknownStates(t *testing.T) {
	statuses := []struct {
		status ServiceStatus
		kind   semanticStatus
		text   string
	}{
		{ServiceStatusRunning, statusSuccess, "Running"},
		{ServiceStatusInstalledNotRunning, statusWarning, "Installed · Not running"},
		{ServiceStatusInstalledNotLoaded, statusWarning, "Installed · Not loaded"},
		{ServiceStatusNotInstalled, statusIdle, "Not installed"},
	}
	for _, test := range statuses {
		kind, text := serviceFactPresentation(serviceFact{
			state: factReady, status: test.status,
		})
		if kind != test.kind || text != test.text {
			t.Fatalf("status %d = %d/%q, want %d/%q", test.status, kind, text, test.kind, test.text)
		}
	}
	if kind, text := serviceFactPresentation(serviceFact{
		state: factLoading,
	}); kind != statusLoading || text != "Loading" {
		t.Fatalf("loading service = %d/%q", kind, text)
	}
	if kind, text := serviceFactPresentation(serviceFact{
		state: factUnknown,
	}); kind != statusError || text != "Unknown" {
		t.Fatalf("unknown service = %d/%q", kind, text)
	}
	for _, test := range []struct {
		fact availabilityFact
		want string
	}{
		{availabilityFact{state: factReady, count: 0}, "Automatic · 0 accounts available"},
		{availabilityFact{state: factReady, count: 1}, "Automatic · 1 account available"},
		{availabilityFact{state: factReady, count: 2}, "Automatic · 2 accounts available"},
		{availabilityFact{state: factLoading}, "Automatic · Loading availability"},
		{availabilityFact{state: factUnknown}, "Automatic · Availability unknown"},
	} {
		if got := availabilityFactPresentation(test.fact); got != test.want {
			t.Fatalf("availability %#v = %q, want %q", test.fact, got, test.want)
		}
	}
}

func TestHeaderRenderingUsesCanonicalVersionAlignedLabelsAndTextFallback(t *testing.T) {
	current := modelAtSize(54, 14)
	current.header.Version = "v-test+canonical"
	current.service = serviceFact{
		state:  factReady,
		status: ServiceStatusInstalledNotRunning,
	}
	current.availability = availabilityFact{state: factReady, count: 1}
	current.styles = knownStyleSheet(true, false, false)
	rendered := current.View().Content
	lines := strings.Split(rendered, "\n")
	if !strings.Contains(lines[0], "w8ro.com v-test+canonical") {
		t.Fatalf("canonical version missing: %q", lines[0])
	}
	if !strings.Contains(lines[2], "Service") ||
		!strings.Contains(lines[2], "Installed · Not running") ||
		!strings.Contains(lines[3], "Routing") ||
		!strings.Contains(lines[3], "Automatic · 1 account available") {
		t.Fatalf("header facts missing without color: %q", rendered)
	}
	serviceValue := strings.Index(lines[2], "●")
	routingValue := strings.Index(lines[3], "Automatic")
	if serviceValue < 0 || routingValue < 0 || serviceValue != routingValue {
		t.Fatalf("header values are not aligned: %q / %q", lines[2], lines[3])
	}
	if lipgloss.Width("●") != 1 {
		t.Fatalf("status indicator visible width = %d, want 1", lipgloss.Width("●"))
	}
	assertRenderBounds(t, rendered, 54, 14)
}

func TestHeaderExactProductVersionInColorAndPlainModes(t *testing.T) {
	for _, color := range []bool{false, true} {
		current := modelAtSize(96, 28)
		current.header.Version = "v1.0.0"
		current.styles = knownStyleSheet(true, color, false)
		view := strings.Join(renderHeaderFacts(current.layout, current.styles, presentHeader(current.header, current.service, current.availability, updateNoticeFact{}), current.serviceFrame), "\n")
		if !strings.Contains(stripRenderStyles(view), "w8ro.com v1.0.0") {
			t.Fatal("canonical header identity missing")
		}
		identity := renderHeaderIdentity(current.styles, productName, "v1.0.0", 30)
		if !color && strings.Contains(identity, "\x1b") {
			t.Fatal("no-color product identity contains ANSI")
		}
	}
}

func TestHeaderRenderingUsesContentDrivenGridAndStackedFallback(t *testing.T) {
	grid := modelAtSize(72, 20)
	if grid.layout.HeaderMode != headerGrid ||
		grid.layout.HeaderHeight != gridHeaderContentHeight+headerSpacerHeight {
		t.Fatalf("72x20 header geometry = %#v", grid.layout)
	}
	gridLines := strings.Split(grid.View().Content, "\n")
	if !strings.Contains(gridLines[0], "w8ro.com test-version") ||
		!strings.Contains(gridLines[0], "Service") ||
		!strings.Contains(stripRenderStyles(gridLines[1]), "API http://127.0.0.1:8765/v1") ||
		!strings.Contains(gridLines[1], "Routing") {
		t.Fatalf("grid header rows are incomplete: %q", grid.View().Content)
	}

	stacked := modelAtSize(54, 14)
	if stacked.layout.HeaderMode != headerStacked ||
		stacked.layout.HeaderHeight != stackedHeaderContentHeight {
		t.Fatalf("54x14 header geometry = %#v", stacked.layout)
	}
	stackedLines := strings.Split(stacked.View().Content, "\n")
	if !strings.Contains(stackedLines[0], "w8ro.com test-version") ||
		!strings.Contains(stripRenderStyles(stackedLines[1]), "API http://127.0.0.1:8765/v1") ||
		!strings.Contains(stackedLines[2], "Service") ||
		!strings.Contains(stackedLines[3], "Routing") {
		t.Fatalf("stacked header rows are incomplete: %q", stacked.View().Content)
	}
}

func TestHeaderGridUsesExactAPIEndpointAndRightAlignedFactBlock(t *testing.T) {
	const width, height = 96, 28
	current := modelAtSize(width, height)
	current.styles = knownStyleSheet(true, false, false)
	presentation := presentHeader(
		current.header,
		current.service,
		current.availability,
		updateNoticeFact{},
	)
	current.recalculateLayout(width, height)
	lines := strings.Split(current.View().Content, "\n")
	if !strings.HasPrefix(
		lines[1],
		strings.Repeat(" ", current.layout.HeaderLeftPad)+"API http://127.0.0.1:8765/v1",
	) || strings.Contains(lines[1], rootPageName) {
		t.Fatalf("API endpoint row is not exact: %q", lines[1])
	}

	input := presentation.layoutInput()
	contentWidth := width -
		current.layout.HeaderLeftPad -
		current.layout.HeaderRightPad
	rightEdge := width - current.layout.HeaderRightPad
	for index, line := range lines[:gridHeaderContentHeight] {
		row := current.layout.HeaderGridRows[index]
		if row.RightWidth != input.Rows[index].RightWidth {
			t.Fatalf(
				"right row %d width = %d, measured content = %d",
				index,
				row.RightWidth,
				input.Rows[index].RightWidth,
			)
		}
		if row.LeftWidth+
			current.layout.HeaderColumnGap+
			row.RightWidth != contentWidth {
			t.Fatalf(
				"header row %d columns do not fill content width: %#v",
				index,
				current.layout,
			)
		}
		if contentEnd := lipgloss.Width(strings.TrimRight(line, " ")); contentEnd != rightEdge {
			t.Fatalf(
				"right fact row %d ends at cell %d, want %d: %q",
				index,
				contentEnd,
				rightEdge,
				line,
			)
		}
	}
}

func TestHeaderModelDistinguishesLoadingFailureAndLoadedFacts(t *testing.T) {
	current := modelAtSize(96, 28)
	loading := current.View().Content
	if !strings.Contains(loading, "Loading") ||
		!strings.Contains(loading, "Loading availability") {
		t.Fatalf("loading facts missing: %q", loading)
	}

	current = updateModel(t, current, serviceFactMessage{})
	current = updateModel(t, current, availabilityFactMessage{request: current.availabilityRequest})
	failed := current.View().Content
	if !strings.Contains(failed, "● Unknown") ||
		!strings.Contains(failed, "Automatic · Availability unknown") ||
		strings.Contains(failed, "0 accounts available") {
		t.Fatalf("failed facts are not explicit: %q", failed)
	}

	current = updateModel(t, current, serviceFactMessage{
		status: ServiceStatusRunning,
		ok:     true,
	})
	current = updateModel(t, current, availabilityFactMessage{request: current.availabilityRequest, count: 3, ok: true})
	loaded := current.View().Content
	if !strings.Contains(loaded, "● Running") ||
		!strings.Contains(loaded, "Automatic · 3 accounts available") {
		t.Fatalf("loaded facts missing: %q", loaded)
	}
}

func TestHeaderDependenciesRejectUnsafeOrMissingValues(t *testing.T) {
	valid := testHeaderDependencies()
	for _, test := range []HeaderDependencies{
		{},
		func() HeaderDependencies { value := valid; value.Version = ""; return value }(),
		func() HeaderDependencies { value := valid; value.Version = "bad\nversion"; return value }(),
		func() HeaderDependencies { value := valid; value.APIBaseURL = ""; return value }(),
		func() HeaderDependencies { value := valid; value.APIBaseURL = "bad\nurl"; return value }(),
		func() HeaderDependencies {
			value := valid
			value.APIBaseURL = "http://127.0.0.1:8765/v1 with space"
			return value
		}(),
		func() HeaderDependencies { value := valid; value.Service = nil; return value }(),
		func() HeaderDependencies { value := valid; value.ServiceActions = nil; return value }(),
		func() HeaderDependencies { value := valid; value.Availability = nil; return value }(),
		func() HeaderDependencies { value := valid; value.Quota = nil; return value }(),
		func() HeaderDependencies { value := valid; value.Models = nil; return value }(),
		func() HeaderDependencies { value := valid; value.BulkActions = nil; return value }(),
		func() HeaderDependencies { value := valid; value.Platforms = nil; return value }(),
		func() HeaderDependencies { value := valid; value.PlatformActions = nil; return value }(),
		func() HeaderDependencies { value := valid; value.Accounts = nil; return value }(),
		func() HeaderDependencies { value := valid; value.AccountActions = nil; return value }(),
		func() HeaderDependencies { value := valid; value.AccountSetup = nil; return value }(),
		func() HeaderDependencies { value := valid; value.SetupReadiness = nil; return value }(),
		func() HeaderDependencies { value := valid; value.RootOverview = nil; return value }(),
		func() HeaderDependencies { value := valid; value.Diagnostics = nil; return value }(),
		func() HeaderDependencies { value := valid; value.Gateway = nil; return value }(),
		func() HeaderDependencies { value := valid; value.APIKeys = nil; return value }(),
		func() HeaderDependencies { value := valid; value.APIKeyActions = nil; return value }(),
		func() HeaderDependencies { value := valid; value.ActivationAvailability = nil; return value }(),
		func() HeaderDependencies { value := valid; value.ClipboardWriter = nil; return value }(),
		func() HeaderDependencies { value := valid; value.About.Revision = ""; return value }(),
		func() HeaderDependencies { value := valid; value.About.Revision = "bad\nrevision"; return value }(),
		func() HeaderDependencies { value := valid; value.About.StateRoot = ""; return value }(),
	} {
		if test.valid() {
			t.Fatalf("invalid header dependencies accepted: %#v", test)
		}
	}
	if !valid.valid() {
		t.Fatal("valid header dependencies rejected")
	}
}

func TestHeaderAPIEndpointTruncationSafeAndRuneBounded(t *testing.T) {
	styles := knownStyleSheet(true, true, false)
	const apiLabel = "API"
	const apiURL = "http://127.0.0.1:8765/v1"
	const fullPlain = apiLabel + " " + apiURL

	for width := 0; width <= len(fullPlain)+10; width++ {
		rendered := renderHeaderAPIEndpoint(styles, apiLabel, apiURL, width)
		if width == 0 {
			if rendered != "" {
				t.Fatalf("width 0 rendered = %q", rendered)
			}
			continue
		}
		visWidth := lipgloss.Width(rendered)
		if visWidth != width {
			t.Fatalf("width %d rendered visible width = %d: %q", width, visWidth, rendered)
		}
		if !utf8.ValidString(rendered) {
			t.Fatalf("width %d rendered invalid UTF-8: %q", width, rendered)
		}
	}
}

func TestHeaderNoColorAndPlainTextFallbackContainsNoANSI(t *testing.T) {
	for _, plainFallback := range []bool{false, true} {
		styles := knownStyleSheet(true, false, plainFallback)
		rendered := renderHeaderAPIEndpoint(styles, "API", "http://127.0.0.1:8765/v1", 40)
		if strings.Contains(rendered, "\x1b[") {
			t.Fatalf("renderHeaderAPIEndpoint leaked ANSI escape sequences (plainFallback=%v): %q", plainFallback, rendered)
		}
		if !strings.Contains(rendered, "API http://127.0.0.1:8765/v1") {
			t.Fatalf("renderHeaderAPIEndpoint missing plain API base URL: %q", rendered)
		}
	}
}

func TestHeaderDoesNotCarrySourceRevision(t *testing.T) {
	current := modelAtSize(80, 24)
	current.header.Version = "v1.0.0"
	current.header.About.Revision = "deadbeef0123456789abcdef0123456789abcdef"
	rendered := current.View().Content
	lines := strings.Split(rendered, "\n")
	if !strings.Contains(lines[0], "w8ro.com v1.0.0") {
		t.Fatalf("header line 0 missing product version: %q", lines[0])
	}
	if strings.Contains(lines[0], "deadbeef") || strings.Contains(lines[1], "deadbeef") {
		t.Fatalf("header leaked source revision into header lines: %q / %q", lines[0], lines[1])
	}
}
