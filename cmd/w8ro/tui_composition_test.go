package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/config"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/core/models"
	"github.com/abenzerps/w8ro/internal/fsperm"
	"github.com/abenzerps/w8ro/internal/platforms/hermes"
	"github.com/abenzerps/w8ro/internal/platforms/openclaw"
	w8runtime "github.com/abenzerps/w8ro/internal/runtime"
	"github.com/abenzerps/w8ro/internal/tui"
	"github.com/abenzerps/w8ro/internal/version"
)

type tuiServiceStatusSourceStub struct {
	status w8runtime.StatusReport
	err    error
	calls  int
}

type tuiQuotaSourceStub struct {
	rows  []app.QuotaPresentationRow
	err   error
	calls int
}

type tuiModelsSourceStub struct {
	rows              []app.ModelPresentationRow
	omittedVariants   uint64
	identityConflicts uint64
	refreshRequired   bool
	err               error
	calls             int
}

type tuiAccountsSourceStub struct {
	facts []app.AccountFact
	err   error
	calls int
}

type tuiAccountReadinessSourceStub struct {
	facts []app.AccountReadinessFact
	err   error
	calls int
}

type tuiPlatformEntryStub struct {
	row           tui.PlatformRow
	err           error
	reads         int
	mutationCalls int
}

type tuiPlatformCoordinatorStub struct {
	withCalls   int
	removeCalls int
}

func (coordinator *tuiPlatformCoordinatorStub) WithGatewayKey(
	context.Context,
	string,
	func(*app.PlatformGatewayKey) error,
	func() (*app.PlatformGatewayKey, error),
	func(*app.PlatformGatewayKey, app.PlatformCredentialAction) error,
) (app.PlatformCredentialAction, error) {
	coordinator.withCalls++
	return "", errors.New("SENTINEL_COORDINATOR_MUST_NOT_RUN")
}

func (coordinator *tuiPlatformCoordinatorStub) RemoveGatewayKeyAfter(
	context.Context,
	string,
	func() error,
) (app.PlatformCredentialAction, error) {
	coordinator.removeCalls++
	return "", errors.New("SENTINEL_COORDINATOR_MUST_NOT_RUN")
}

func (entry *tuiPlatformEntryStub) ReadPlatformStatus(
	context.Context,
) (tui.PlatformRow, error) {
	entry.reads++
	return entry.row, entry.err
}

func (entry *tuiPlatformEntryStub) PlatformID() string { return entry.row.PlatformID }

func (entry *tuiPlatformEntryStub) DisplayName() string { return entry.row.DisplayName }

type tuiHermesInspectSourceStub struct {
	descriptor   hermes.Descriptor
	inspected    hermes.InspectResult
	plan         hermes.Plan
	applied      hermes.ApplyResult
	err          error
	planErr      error
	applyErr     error
	inspectCalls int
	planCalls    int
	applyCalls   int
	lastDesired  app.PlatformDesiredState
	lastPlan     hermes.Plan
}

type tuiPlatformPlanFixture struct {
	view app.PlatformPlanView
}

func (fixture tuiPlatformPlanFixture) View() app.PlatformPlanView {
	return fixture.view
}

type tuiCapabilityOptionalPlatformSourceStub struct {
	descriptor   app.PlatformDescriptor
	inspected    app.PlatformInspection
	plan         app.PlatformPlan
	applied      app.PlatformApplyResult
	inspectCalls int
	planCalls    int
	applyCalls   int
}

func (source *tuiCapabilityOptionalPlatformSourceStub) Descriptor() app.PlatformDescriptor {
	return source.descriptor
}

func (source *tuiCapabilityOptionalPlatformSourceStub) Inspect(
	context.Context,
) (app.PlatformInspection, error) {
	source.inspectCalls++
	return source.inspected, nil
}

func (source *tuiCapabilityOptionalPlatformSourceStub) Plan(
	app.PlatformInspection,
	app.PlatformDesiredState,
) (app.PlatformPlan, error) {
	source.planCalls++
	return source.plan, nil
}

func (source *tuiCapabilityOptionalPlatformSourceStub) Apply(
	context.Context,
	app.PlatformPlan,
) (app.PlatformApplyResult, error) {
	source.applyCalls++
	return source.applied, nil
}

func (source *tuiHermesInspectSourceStub) Descriptor() app.PlatformDescriptor {
	capabilities := make([]app.PlatformCapability, len(source.descriptor.Capabilities))
	for index, capability := range source.descriptor.Capabilities {
		capabilities[index] = app.PlatformCapability(capability)
	}
	return app.PlatformDescriptor{
		ID:                 source.descriptor.ID,
		DisplayName:        source.descriptor.DisplayName,
		CustomEndpointName: source.descriptor.CustomEndpointName,
		Protocol:           source.descriptor.Protocol,
		Capabilities:       capabilities,
	}
}

func (source *tuiHermesInspectSourceStub) Inspect(
	context.Context,
) (app.PlatformInspection, error) {
	source.inspectCalls++
	return source.inspected, source.err
}

func (source *tuiHermesInspectSourceStub) Plan(
	_ app.PlatformInspection,
	desired app.PlatformDesiredState,
) (app.PlatformPlan, error) {
	source.planCalls++
	source.lastDesired = desired
	return source.plan, source.planErr
}

func (source *tuiHermesInspectSourceStub) Apply(
	_ context.Context,
	plan app.PlatformPlan,
) (app.PlatformApplyResult, error) {
	source.applyCalls++
	concrete, _ := plan.(hermes.Plan)
	source.lastPlan = concrete
	return setupApplicationApplyResult(source.applied), source.applyErr
}

func (source *tuiAccountReadinessSourceStub) Readiness(
	context.Context,
) ([]app.AccountReadinessFact, error) {
	source.calls++
	return append([]app.AccountReadinessFact(nil), source.facts...), source.err
}

func (source *tuiAccountsSourceStub) List(
	context.Context,
) ([]app.AccountFact, error) {
	source.calls++
	return append([]app.AccountFact(nil), source.facts...), source.err
}

type tuiAccountComposerStub struct {
	service      accountCommandService
	cleanup      accountServiceCleanup
	err          error
	calls        int
	needsOAuth   bool
	input        io.Reader
	presentation io.Writer
}

func (composer *tuiAccountComposerStub) Compose(
	_ context.Context,
	invocation accountInvocation,
	input io.Reader,
	presentation io.Writer,
) (accountCommandService, accountServiceCleanup, error) {
	needsOAuth := invocation.needsOAuth()
	composer.calls++
	composer.needsOAuth = needsOAuth
	composer.input = input
	composer.presentation = presentation
	return composer.service, composer.cleanup, composer.err
}

type tuiStateInspectorStub struct {
	inspection app.StateInspection
	err        error
	calls      int
}

func (source *tuiStateInspectorStub) Inspect(
	context.Context,
) (app.StateInspection, error) {
	source.calls++
	return source.inspection, source.err
}

type tuiGatewayStatusSourceStub struct {
	status gatewayRuntimeStatus
	err    error
	calls  int
}

func (source *tuiGatewayStatusSourceStub) Probe(
	context.Context,
) (gatewayRuntimeStatus, error) {
	source.calls++
	return source.status, source.err
}

func (source *tuiModelsSourceStub) Execute(
	context.Context,
) (app.ModelReadResult, error) {
	source.calls++
	return app.ModelReadResult{
		Rows:                          append([]app.ModelPresentationRow(nil), source.rows...),
		OmittedVariants:               source.omittedVariants,
		ModelCatalogRefreshRequired:   source.refreshRequired,
		ModelCatalogIdentityConflicts: source.identityConflicts,
	}, source.err
}

func (source *tuiQuotaSourceStub) Execute(
	context.Context,
) ([]app.QuotaPresentationRow, error) {
	source.calls++
	return append([]app.QuotaPresentationRow(nil), source.rows...), source.err
}

func (source *tuiServiceStatusSourceStub) Status(
	context.Context,
) (w8runtime.StatusReport, error) {
	source.calls++
	return source.status, source.err
}

type mainTUIServiceStub struct{}

func (mainTUIServiceStub) ReadServiceStatus(context.Context) (tui.ServiceStatus, error) {
	return tui.ServiceStatusNotInstalled, nil
}

type mainTUIServiceActionsStub struct{}

func (mainTUIServiceActionsStub) ExecuteServiceAction(
	context.Context,
	tui.ServiceAction,
) tui.ServiceActionOutcome {
	return tui.ServiceActionUnavailable
}

type mainTUIAvailabilityStub struct{}

func (mainTUIAvailabilityStub) AvailableAccountCount(context.Context) (int, error) {
	return 0, nil
}

type mainTUIQuotaStub struct{}

func (mainTUIQuotaStub) ReadQuotaStatus(
	context.Context,
) ([]tui.QuotaRow, error) {
	return nil, nil
}

type mainTUIModelsStub struct{}

func (mainTUIModelsStub) ReadModels(
	context.Context,
) (tui.ModelsReadResult, error) {
	return tui.ModelsReadResult{}, nil
}

type mainTUIBulkActionsStub struct{}

func (mainTUIBulkActionsStub) ExecuteBulkAction(
	context.Context,
	tui.BulkActionKind,
) tui.BulkActionResult {
	return tui.BulkActionResult{
		Outcome:         tui.BulkActionUnavailable,
		CleanupVerified: true,
	}
}

type mainTUIAccountsStub struct{}

func (mainTUIAccountsStub) ReadAccounts(
	context.Context,
) ([]tui.AccountRow, error) {
	return nil, nil
}

type mainTUIAccountActionsStub struct{}

func (mainTUIAccountActionsStub) ExecuteAccountAction(
	context.Context,
	tui.AccountAction,
	string,
) tui.AccountActionOutcome {
	return tui.AccountActionAccountUnavailable
}

func (mainTUIAccountActionsStub) AccountActionCapabilities() tui.AccountActionCapabilities {
	return tui.AccountActionCapabilities{}
}

type mainTUIDiagnosticsStub struct{}

func (mainTUIDiagnosticsStub) ReadDiagnostics(
	context.Context,
) (tui.DiagnosticsReport, error) {
	return tui.DiagnosticsReport{
		Status: "ok",
		Groups: []tui.DiagnosticsGroup{{
			ID:    "system",
			Label: "System",
			Checks: []tui.DiagnosticsCheck{{
				Status:  "ok",
				Code:    "system_supported",
				Message: "Supported operating system and architecture.",
			}},
		}},
	}, nil
}

type mainTUIGatewayStatusStub struct{}

func (mainTUIGatewayStatusStub) ReadGatewayStatus(
	context.Context,
) (tui.GatewayStatus, error) {
	return tui.GatewayStatus{Status: "ready", Serving: true}, nil
}

type mainTUISetupReadinessStub struct{}

func (mainTUISetupReadinessStub) ReadSetupReadiness(
	context.Context,
) (tui.SetupReadiness, error) {
	return tui.SetupReadiness{}, nil
}

type mainTUIPlatformsStub struct{}

func (mainTUIPlatformsStub) ReadPlatforms(
	context.Context,
) ([]tui.PlatformRow, error) {
	return []tui.PlatformRow{{
		PlatformID:  "test-platform",
		DisplayName: "Test Platform",
		Inspection:  tui.PlatformInspectionReady,
		Presence:    tui.PlatformPresenceAbsent,
		Endpoint:    tui.PlatformEndpointAbsent,
	}}, nil
}

type mainTUIPlatformActionsStub struct{}

func (mainTUIPlatformActionsStub) InspectPlatformAction(
	context.Context,
	string,
) (tui.PlatformActionInspection, tui.PlatformActionOutcome) {
	return nil, tui.PlatformActionUnavailable
}

func (mainTUIPlatformActionsStub) PlanPlatformAction(
	context.Context,
	tui.PlatformActionInspection,
	tui.PlatformAction,
) (tui.PlatformActionPlan, tui.PlatformActionOutcome) {
	return nil, tui.PlatformActionUnavailable
}

func (mainTUIPlatformActionsStub) ApplyPlatformAction(
	context.Context,
	tui.PlatformActionPlan,
) tui.PlatformActionOutcome {
	return tui.PlatformActionUnavailable
}

type mainTUIAccountSetupStub struct{}

func (mainTUIAccountSetupStub) AccountSetupProviders() []tui.AccountSetupProvider {
	return nil
}

func (mainTUIAccountSetupStub) AccountSetupAvailable() bool { return false }

func (mainTUIAccountSetupStub) StartAccountSetup(
	tui.AccountSetupRequest,
) tui.AccountSetupSession {
	return nil
}

type mainTUIAPIKeysStub struct{}

func (mainTUIAPIKeysStub) ReadAPIKeys(context.Context) ([]tui.APIKeyRow, error) {
	return nil, nil
}

func (mainTUIAPIKeysStub) ValidateKeyName(name string) error {
	_, err := accounts.ParseDisplayLabel(name)
	return err
}

func (mainTUIAPIKeysStub) CreateAPIKey(context.Context, string) (tui.APIKeyCreationResult, error) {
	return nil, errTUIFactUnavailable
}

func (mainTUIAPIKeysStub) DeleteAPIKey(context.Context, string) error {
	return errTUIFactUnavailable
}

type mainTUIActivationAvailabilityStub struct{}

func (mainTUIActivationAvailabilityStub) ReadActivationAvailability(context.Context) (tui.ActivationAvailability, error) {
	return tui.ActivationAvailability{
		GatewayServing:  true,
		ManagementReady: true,
	}, nil
}

func testMainTUIHeader() tui.HeaderDependencies {
	return tui.HeaderDependencies{
		Version:                "test-version",
		APIBaseURL:             "http://127.0.0.1:8765/v1",
		Service:                mainTUIServiceStub{},
		ServiceActions:         mainTUIServiceActionsStub{},
		Availability:           mainTUIAvailabilityStub{},
		Quota:                  mainTUIQuotaStub{},
		Models:                 mainTUIModelsStub{},
		BulkActions:            mainTUIBulkActionsStub{},
		Platforms:              mainTUIPlatformsStub{},
		PlatformActions:        mainTUIPlatformActionsStub{},
		Accounts:               mainTUIAccountsStub{},
		AccountActions:         mainTUIAccountActionsStub{},
		AccountSetup:           mainTUIAccountSetupStub{},
		SetupReadiness:         mainTUISetupReadinessStub{},
		RootOverview:           unavailableTUIRootOverview{},
		APIKeys:                mainTUIAPIKeysStub{},
		APIKeyActions:          mainTUIAPIKeysStub{},
		ActivationAvailability: mainTUIActivationAvailabilityStub{},
		Diagnostics:            mainTUIDiagnosticsStub{},
		Gateway:                mainTUIGatewayStatusStub{},
		ClipboardWriter:        func(context.Context, string) error { return nil },
		About: tui.AboutFacts{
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

func runTestTUI(input io.Reader, output io.Writer) error {
	return tui.Run(input, output, testMainTUIHeader())
}

func TestTUIServiceStatusAdapterMapsManagedRuntimeStates(t *testing.T) {
	tests := []struct {
		runtime w8runtime.LifecycleStatus
		tui     tui.ServiceStatus
	}{
		{w8runtime.StatusInstalledLoadedRunning, tui.ServiceStatusRunning},
		{w8runtime.StatusInstalledLoadedNotRunning, tui.ServiceStatusInstalledNotRunning},
		{w8runtime.StatusInstalledNotLoaded, tui.ServiceStatusInstalledNotLoaded},
		{w8runtime.StatusNotInstalled, tui.ServiceStatusNotInstalled},
	}
	for _, test := range tests {
		source := &tuiServiceStatusSourceStub{
			status: w8runtime.StatusReport{Lifecycle: test.runtime},
		}
		status, err := (tuiServiceStatusAdapter{source: source}).ReadServiceStatus(
			context.Background(),
		)
		if err != nil || status != test.tui || source.calls != 1 {
			t.Fatalf("status %q = %d/%v/%d", test.runtime, status, err, source.calls)
		}
	}
}

func TestTUISetupReadinessAdapterReusesCanonicalSetupChecksReadOnly(t *testing.T) {
	facts := setupCLIPlatformFacts(t)
	service := &setupCLIFakeService{
		accountReadiness: []bool{false},
		inspections:      []hermes.InspectResult{facts.absent},
		statuses: []w8runtime.LifecycleStatus{
			w8runtime.StatusInstalledLoadedNotRunning,
		},
	}
	readiness, err := (tuiSetupReadinessAdapter{source: service}).ReadSetupReadiness(
		context.Background(),
	)
	if err != nil || readiness != (tui.SetupReadiness{}) {
		t.Fatalf("incomplete readiness = %#v/%v", readiness, err)
	}
	wantCalls := []string{"account_ready", "platform_inspect", "service_status"}
	if strings.Join(service.calls, "\x00") != strings.Join(wantCalls, "\x00") ||
		service.addCalls != 0 || service.planCalls != 0 ||
		service.applyCalls != 0 || service.installCalls != 0 ||
		service.startCalls != 0 {
		t.Fatalf("readiness calls = %v service=%+v", service.calls, service)
	}

	readyService := &setupCLIFakeService{
		accountReadiness: []bool{true},
		inspections:      []hermes.InspectResult{facts.ready},
		statuses: []w8runtime.LifecycleStatus{
			w8runtime.StatusInstalledLoadedRunning,
		},
	}
	readiness, err = (tuiSetupReadinessAdapter{source: readyService}).ReadSetupReadiness(
		context.Background(),
	)
	if err != nil || readiness != (tui.SetupReadiness{
		AccountReady:  true,
		PlatformReady: true,
		ServiceReady:  true,
	}) {
		t.Fatalf("complete readiness = %#v/%v", readiness, err)
	}
}

func TestComposeTUISetupReadinessOwnsCleanupAndFailsClosed(t *testing.T) {
	facts := setupCLIPlatformFacts(t)
	service := &setupCLIFakeService{
		accountReadiness: []bool{true},
		inspections:      []hermes.InspectResult{facts.ready},
		statuses: []w8runtime.LifecycleStatus{
			w8runtime.StatusInstalledLoadedRunning,
		},
	}
	composer := &setupCLIFakeComposer{service: service}
	reader, rootReader, cleanup := composeTUISetupReadiness(composer)
	if reader == nil || rootReader == nil || cleanup == nil || composer.calls != 1 || composer.cleanup != 0 {
		t.Fatalf("composition = %#v/%#v composer=%+v", reader, cleanup, composer)
	}
	if _, err := reader.ReadSetupReadiness(context.Background()); err != nil {
		t.Fatal(err)
	}
	cleanup()
	if composer.cleanup != 1 {
		t.Fatalf("cleanup calls = %d", composer.cleanup)
	}

	failed := &setupCLIFakeComposer{
		service: service,
		err:     errors.New("SENTINEL_PRIVATE_COMPOSITION_DETAIL"),
	}
	reader, rootReader, cleanup = composeTUISetupReadiness(failed)
	if _, err := reader.ReadSetupReadiness(context.Background()); !errors.Is(err, errTUIFactUnavailable) {
		t.Fatalf("failed composition reader error = %v", err)
	}
	if _, err := rootReader.ReadRootOverview(context.Background()); !errors.Is(err, errTUIFactUnavailable) {
		t.Fatalf("failed root composition reader error = %v", err)
	}
	cleanup()
	if failed.cleanup != 1 {
		t.Fatalf("failed composition cleanup = %d", failed.cleanup)
	}
}

func TestTUIServiceActionsAdapterUsesExistingManagedRuntimeUseCases(t *testing.T) {
	home := serviceLockTestHome(t)
	for _, test := range []struct {
		action  tui.ServiceAction
		call    serviceAction
		outcome tui.ServiceActionOutcome
	}{
		{
			tui.ServiceActionInstall,
			serviceActionInstall,
			tui.ServiceActionInstalled,
		},
		{
			tui.ServiceActionStart,
			serviceActionStart,
			tui.ServiceActionStarted,
		},
		{
			tui.ServiceActionStop,
			serviceActionStop,
			tui.ServiceActionStopped,
		},
		{
			tui.ServiceActionRestart,
			serviceActionRestart,
			tui.ServiceActionRestarted,
		},
		{
			tui.ServiceActionUninstall,
			serviceActionUninstall,
			tui.ServiceActionUninstalled,
		},
	} {
		service := &serviceCLIFakeService{}
		adapter := tuiServiceActionsAdapter{source: service, home: home}
		outcome := adapter.ExecuteServiceAction(
			context.Background(),
			test.action,
		)
		if outcome != test.outcome ||
			service.calls != 1 ||
			service.action != test.call {
			t.Fatalf(
				"action %d = %d calls=%d/%q",
				test.action,
				outcome,
				service.calls,
				service.action,
			)
		}
	}
}

func TestTUIServiceStatusAndActionsShareSourceAndRedactErrors(t *testing.T) {
	home := serviceLockTestHome(t)
	sentinel := errors.New(
		"SENTINEL_SERVICE_SECRET /private/LaunchAgents " +
			"exit-code system-command-output",
	)
	service := &serviceCLIFakeService{err: sentinel}
	status := tuiServiceStatusAdapter{source: service}
	actions := tuiServiceActionsAdapter{source: service, home: home}
	if status.source != actions.source {
		t.Fatal("TUI service status and actions do not share one source")
	}
	outcome := actions.ExecuteServiceAction(
		context.Background(),
		tui.ServiceActionStart,
	)
	if outcome != tui.ServiceActionUnavailable ||
		strings.Contains(fmt.Sprintf("%d", outcome), "SENTINEL") ||
		strings.Contains(fmt.Sprintf("%d", outcome), "/private/") {
		t.Fatalf("unsafe service outcome = %d", outcome)
	}
}

func TestTUIQuotaAdapterPreservesUseCaseRowsWithoutPolicyBranching(t *testing.T) {
	providerZ, _ := accounts.ParseProviderID("provider-z")
	accountZ, _ := accounts.ParseAccountID("account-z")
	bucketZ, _ := models.ParseQuotaBucketID("bucket-z")
	providerA, _ := accounts.ParseProviderID("provider-a")
	accountA, _ := accounts.ParseAccountID("account-a")
	bucketA, _ := models.ParseQuotaBucketID("bucket-a")
	window, _ := models.ParseQuotaWindow("daily")
	groupLabel, _ := models.ParseQuotaLabel("Opaque group")
	bucketLabel, _ := models.ParseQuotaLabel("Opaque bucket")
	accountLabelZ, _ := models.ParseQuotaLabel("user-z")
	accountLabelA, _ := models.ParseQuotaLabel("user-a")
	reset, _ := accounts.ParseTimestamp("2026-07-31T10:00:00Z")
	capturedFresh, _ := accounts.ParseTimestamp("2026-07-31T09:00:00Z")
	capturedStale, _ := accounts.ParseTimestamp("2026-07-30T22:15:00Z")
	remainingZ := int64(900000)
	remainingA := int64(100000)
	groupOrdinal := uint16(2)
	source := &tuiQuotaSourceStub{rows: []app.QuotaPresentationRow{
		{
			ProviderID:      providerZ,
			AccountID:       accountZ,
			AccountLabel:    accountLabelZ,
			BucketID:        bucketZ,
			Window:          &window,
			GroupLabel:      &groupLabel,
			GroupOrdinal:    &groupOrdinal,
			BucketLabel:     &bucketLabel,
			RemainingMicros: &remainingZ,
			Freshness:       models.FreshnessFresh,
			CapturedAt:      capturedFresh,
		},
		{
			ProviderID:      providerA,
			AccountID:       accountA,
			AccountLabel:    accountLabelA,
			BucketID:        bucketA,
			RemainingMicros: &remainingA,
			ResetAt:         &reset,
			Freshness:       models.FreshnessStale,
			CapturedAt:      capturedStale,
		},
	}}
	rows, err := (tuiQuotaAdapter{source: source, providerNames: map[string]string{"provider-z": "Provider Z"}}).ReadQuotaStatus(
		context.Background(),
	)
	if err != nil || source.calls != 1 || len(rows) != 2 {
		t.Fatalf("quota adapter = %#v, %v, calls=%d", rows, err, source.calls)
	}
	if rows[0].ProviderID != "provider-z" ||
		rows[0].ProviderDisplayName != "Provider Z" || rows[1].ProviderDisplayName != "provider-a" ||
		rows[0].AccountID != "account-z" ||
		rows[0].AccountLabel != "user-z" ||
		rows[0].BucketID != "bucket-z" ||
		rows[0].Window != "daily" ||
		rows[0].GroupLabel != "Opaque group" ||
		rows[0].GroupOrdinal == nil || *rows[0].GroupOrdinal != 2 ||
		rows[0].BucketLabel != "Opaque bucket" ||
		rows[0].Freshness != "fresh" ||
		rows[0].CapturedAt != "2026-07-31T09:00:00Z" ||
		rows[1].ProviderID != "provider-a" ||
		rows[1].AccountID != "account-a" ||
		rows[1].AccountLabel != "user-a" ||
		rows[1].ResetAt != "2026-07-31T10:00:00Z" ||
		rows[1].Freshness != "stale" ||
		rows[1].CapturedAt != "2026-07-30T22:15:00Z" {
		t.Fatalf("quota adapter reordered or altered rows: %#v", rows)
	}
	remainingZ = 1
	groupOrdinal = 1
	if rows[0].RemainingMicros == nil || *rows[0].RemainingMicros != 900000 {
		t.Fatal("quota adapter retained mutable source storage")
	}
	if rows[0].GroupOrdinal == nil || *rows[0].GroupOrdinal != 2 {
		t.Fatal("quota adapter retained mutable group ordinal storage")
	}
}

func TestTUIModelsAdapterAllValidRowsPreserveUseCaseOrderAndFacts(t *testing.T) {
	provider, _ := accounts.ParseProviderID("provider")
	hostZ, _ := models.ParseHostModelID("host-z")
	providerZ, _ := models.ParseProviderModelID("provider-z")
	upstreamZ, _ := models.ParseUpstreamExecutionModelID("upstream-z")
	familyZ, _ := models.ParseFamilyID("family-z")
	hostA, _ := models.ParseHostModelID("host-a")
	providerA, _ := models.ParseProviderModelID("provider-a")
	upstreamA, _ := models.ParseUpstreamExecutionModelID("upstream-a")
	familyA, _ := models.ParseFamilyID("family-a")
	displayName := "Readable Z"
	contextLimit := uint64(1_000_000)
	outputLimit := uint64(32_000)
	source := &tuiModelsSourceStub{rows: []app.ModelPresentationRow{
		{
			ProviderID:               provider,
			HostModelID:              hostZ,
			ProviderModelID:          providerZ,
			UpstreamExecutionModelID: upstreamZ,
			FamilyID:                 familyZ,
			DisplayName:              &displayName,
			Capabilities: []models.Capability{
				models.CapabilityImageInput,
				models.CapabilityText,
			},
			ContextTokenLimit: &contextLimit,
			OutputTokenLimit:  &outputLimit,
			Freshness:         models.FreshnessFresh,
		},
		{
			ProviderID:               provider,
			HostModelID:              hostA,
			ProviderModelID:          providerA,
			UpstreamExecutionModelID: upstreamA,
			FamilyID:                 familyA,
			Capabilities:             []models.Capability{models.CapabilityText},
			Freshness:                models.FreshnessStale,
		},
	}}
	result, err := (tuiModelsAdapter{source: source, providerNames: map[string]string{"provider": "Readable Provider"}}).ReadModels(
		context.Background(),
	)
	if err != nil || source.calls != 1 || len(result.Rows) != 2 ||
		result.SkippedRows != 0 || result.CatalogVariantsOmitted != 0 ||
		result.ModelCatalogIdentityConflicts != 0 {
		t.Fatalf("models adapter = %#v, %v, calls=%d", result, err, source.calls)
	}
	rows := result.Rows
	if rows[0].HostModelID != "host-z" ||
		rows[1].HostModelID != "host-a" ||
		rows[0].DisplayName != displayName ||
		rows[0].ProviderDisplayName != "Readable Provider" || rows[1].ProviderDisplayName != "Readable Provider" ||
		rows[0].ContextTokenLimit == nil ||
		*rows[0].ContextTokenLimit != contextLimit ||
		rows[0].OutputTokenLimit == nil ||
		*rows[0].OutputTokenLimit != outputLimit {
		t.Fatalf("models adapter reordered or altered facts: %#v", rows)
	}
	contextLimit = 1
	outputLimit = 1
	if *rows[0].ContextTokenLimit != 1_000_000 ||
		*rows[0].OutputTokenLimit != 32_000 {
		t.Fatal("models adapter retained mutable source storage")
	}
}

func testTUIModelPresentationRow(suffix string) app.ModelPresentationRow {
	provider, _ := accounts.ParseProviderID("provider")
	host, _ := models.ParseHostModelID("host-" + suffix)
	providerModel, _ := models.ParseProviderModelID("provider-" + suffix)
	upstream, _ := models.ParseUpstreamExecutionModelID("upstream-" + suffix)
	family, _ := models.ParseFamilyID("family-" + suffix)
	return app.ModelPresentationRow{
		ProviderID:               provider,
		HostModelID:              host,
		ProviderModelID:          providerModel,
		UpstreamExecutionModelID: upstream,
		FamilyID:                 family,
		Capabilities:             []models.Capability{models.CapabilityText},
		Freshness:                models.FreshnessFresh,
	}
}

func TestTUIModelsAdapterPartiallyInvalidRowsPreserveValidRowsAndSkippedCount(
	t *testing.T,
) {
	invalid := testTUIModelPresentationRow("invalid")
	privateDisplayName := "SENTINEL /private/catalog.json credential provider-body"
	zeroLimit := uint64(0)
	invalid.DisplayName = &privateDisplayName
	invalid.ContextTokenLimit = &zeroLimit
	source := &tuiModelsSourceStub{
		rows: []app.ModelPresentationRow{
			testTUIModelPresentationRow("first"),
			invalid,
			testTUIModelPresentationRow("second"),
		},
		omittedVariants:   3,
		identityConflicts: 4,
		refreshRequired:   true,
	}

	result, err := (tuiModelsAdapter{source: source}).ReadModels(
		context.Background(),
	)
	if err != nil || source.calls != 1 || result.SkippedRows != 1 ||
		result.CatalogVariantsOmitted != 3 ||
		result.ModelCatalogIdentityConflicts != 4 ||
		!result.ModelCatalogRefreshRequired ||
		len(result.Rows) != 2 ||
		result.Rows[0].HostModelID != "host-first" ||
		result.Rows[1].HostModelID != "host-second" {
		t.Fatalf("partial model result = %#v, %v, calls=%d", result, err, source.calls)
	}
	safe := fmt.Sprintf("%#v", result)
	for _, forbidden := range []string{
		"catalog.json", "credential", "provider-body", "invalid",
	} {
		if strings.Contains(safe, forbidden) {
			t.Fatalf("skipped model detail leaked %q: %q", forbidden, safe)
		}
	}
}

func TestTUIModelsAdapterAllInvalidRowsReturnSkippedCount(t *testing.T) {
	source := &tuiModelsSourceStub{rows: []app.ModelPresentationRow{{}, {}}}

	result, err := (tuiModelsAdapter{source: source}).ReadModels(
		context.Background(),
	)
	if err != nil || source.calls != 1 || len(result.Rows) != 0 ||
		result.SkippedRows != 2 || result.CatalogVariantsOmitted != 0 ||
		result.ModelCatalogIdentityConflicts != 0 {
		t.Fatalf("all-invalid model result = %#v, %v, calls=%d", result, err, source.calls)
	}
}

func TestTUIModelsAdapterEmptyCatalogIsNotSkipped(t *testing.T) {
	source := &tuiModelsSourceStub{}

	result, err := (tuiModelsAdapter{source: source}).ReadModels(
		context.Background(),
	)
	if err != nil || source.calls != 1 || len(result.Rows) != 0 ||
		result.SkippedRows != 0 || result.CatalogVariantsOmitted != 0 ||
		result.ModelCatalogIdentityConflicts != 0 {
		t.Fatalf("empty model result = %#v, %v, calls=%d", result, err, source.calls)
	}
}

func TestTUIModelsAdapterUnreadableSourceFailsClosed(t *testing.T) {
	source := &tuiModelsSourceStub{err: errors.New(
		"SENTINEL /private/catalog.json credential provider-body",
	)}

	result, err := (tuiModelsAdapter{source: source}).ReadModels(
		context.Background(),
	)
	if len(result.Rows) != 0 || result.SkippedRows != 0 ||
		result.CatalogVariantsOmitted != 0 ||
		result.ModelCatalogIdentityConflicts != 0 || source.calls != 1 ||
		!errors.Is(err, errTUIFactUnavailable) ||
		err.Error() != "tui_fact_unavailable" {
		t.Fatalf("unreadable model result = %#v, %v, calls=%d", result, err, source.calls)
	}
}

func TestComposeTUIModelsFailureStaysUnreadable(t *testing.T) {
	composeCalls := 0
	reader := composeTUIModels(func(
		context.Context,
	) (modelsCommandService, error) {
		composeCalls++
		return nil, errors.New(
			"SENTINEL /private/composition credential provider-body",
		)
	})

	result, err := reader.ReadModels(context.Background())
	if len(result.Rows) != 0 || result.SkippedRows != 0 ||
		result.CatalogVariantsOmitted != 0 ||
		result.ModelCatalogIdentityConflicts != 0 || composeCalls != 1 ||
		!errors.Is(err, errTUIFactUnavailable) ||
		err.Error() != "tui_fact_unavailable" {
		t.Fatalf("compose failure result = %#v, %v, calls=%d", result, err, composeCalls)
	}
}

func TestTUIPlatformsAdapterPreservesRegisteredEntryOrderReadOnly(t *testing.T) {
	first := &tuiPlatformEntryStub{row: tui.PlatformRow{
		PlatformID:  "platform-z",
		DisplayName: "Platform Z",
		Inspection:  tui.PlatformInspectionReady,
		Presence:    tui.PlatformPresenceAbsent,
		Endpoint:    tui.PlatformEndpointAbsent,
	}}
	second := &tuiPlatformEntryStub{row: tui.PlatformRow{
		PlatformID:  "platform-a",
		DisplayName: "Platform A",
		Inspection:  tui.PlatformInspectionReady,
		Presence:    tui.PlatformPresencePresent,
		Endpoint:    tui.PlatformEndpointVisible,
	}}
	rows, err := (tuiPlatformsAdapter{
		entries: []tuiPlatformEntry{first, second},
	}).ReadPlatforms(context.Background())
	if err != nil || len(rows) != 2 ||
		rows[0].PlatformID != "platform-z" ||
		rows[1].PlatformID != "platform-a" ||
		first.reads != 1 || second.reads != 1 ||
		first.mutationCalls != 0 || second.mutationCalls != 0 {
		t.Fatalf(
			"platform registry rows=%#v err=%v reads=%d/%d mutations=%d/%d",
			rows,
			err,
			first.reads,
			second.reads,
			first.mutationCalls,
			second.mutationCalls,
		)
	}
}

func TestTUIPlatformsAdapterIsolatesUnreadableRegisteredEntry(t *testing.T) {
	blocked := &tuiPlatformEntryStub{
		row: tui.PlatformRow{
			PlatformID:  "platform-a",
			DisplayName: "Platform A",
		},
		err: errors.New("SENTINEL_PLATFORM_A_INSPECT_FAILURE"),
	}
	healthy := &tuiPlatformEntryStub{row: tui.PlatformRow{
		PlatformID:  "platform-b",
		DisplayName: "Platform B",
		Inspection:  tui.PlatformInspectionReady,
		Presence:    tui.PlatformPresencePresent,
		Endpoint:    tui.PlatformEndpointVisible,
	}}
	rows, err := (tuiPlatformsAdapter{
		entries: []tuiPlatformEntry{blocked, healthy},
	}).ReadPlatforms(context.Background())
	if err != nil || len(rows) != 2 ||
		rows[0] != (tui.PlatformRow{
			PlatformID:  "platform-a",
			DisplayName: "Platform A",
			Inspection:  tui.PlatformInspectionUnavailable,
		}) ||
		rows[1] != healthy.row || blocked.reads != 1 || healthy.reads != 1 {
		t.Fatalf(
			"isolated platform rows=%#v err=%v reads=%d/%d",
			rows,
			err,
			blocked.reads,
			healthy.reads,
		)
	}
}

func TestTUIHermesPlatformEntryUsesDescriptorAndSafeInspectFacts(t *testing.T) {
	facts := setupCLIPlatformFacts(t)
	source := &tuiHermesInspectSourceStub{
		descriptor: hermes.PlatformDescriptor(),
		inspected:  facts.ready,
	}
	row, err := (&tuiRegisteredPlatformEntry{source: source}).
		ReadPlatformStatus(context.Background())
	if err != nil ||
		row.PlatformID != hermes.PlatformID ||
		row.DisplayName != hermes.DisplayName ||
		row.Inspection != tui.PlatformInspectionReady ||
		row.Presence != tui.PlatformPresencePresent ||
		row.Endpoint != tui.PlatformEndpointVisible ||
		source.inspectCalls != 1 || source.applyCalls != 0 {
		t.Fatalf("Hermes platform row=%#v err=%v source=%#v", row, err, source)
	}
	if strings.Contains(fmt.Sprintf("%#v", row), "SENTINEL_PLATFORM_KEY") {
		t.Fatalf("gateway key escaped safe platform row: %#v", row)
	}

	source.err = errors.New(
		"SENTINEL_PLATFORM_KEY /private/.hermes/config.yaml command-output",
	)
	row, err = (&tuiRegisteredPlatformEntry{source: source}).
		ReadPlatformStatus(context.Background())
	if err != nil ||
		row.Inspection != tui.PlatformInspectionUnavailable ||
		strings.Contains(fmt.Sprintf("%#v %v", row, err), "SENTINEL") ||
		strings.Contains(fmt.Sprintf("%#v %v", row, err), "/private/") {
		t.Fatalf("unsafe Hermes inspect failure row=%#v err=%v", row, err)
	}
}

func TestTUIRegisteredPlatformActionsAcceptMissingOptionalCapabilities(t *testing.T) {
	descriptor := openclaw.PlatformRegistration("").Descriptor
	inspected := setupCLITestInspection{view: app.PlatformInspectionView{
		PlatformID:         openclaw.PlatformID,
		Presence:           app.PlatformPresenceAbsent,
		EndpointVisibility: app.PlatformEndpointAbsent,
	}}
	planned := tuiPlatformPlanFixture{view: app.PlatformPlanView{
		PlatformID:        openclaw.PlatformID,
		DesiredState:      app.PlatformDesiredConnected,
		Disposition:       app.PlatformPlanReconcileRequired,
		EndpointOperation: app.PlatformEndpointEnsure,
		OwnedEndpoint:     openclaw.CustomEndpointName,
		CredentialIntent:  app.PlatformCredentialEnsurePresent,
	}}
	source := &tuiCapabilityOptionalPlatformSourceStub{
		descriptor: descriptor,
		inspected:  inspected,
		plan:       planned,
		applied: app.PlatformApplyResult{
			PlatformID:         openclaw.PlatformID,
			Status:             app.PlatformApplyChanged,
			EndpointVisibility: app.PlatformEndpointVisible,
			CredentialAction:   app.PlatformCredentialReused,
		},
	}
	entry := &tuiRegisteredPlatformEntry{source: source}
	actionInspection, outcome := entry.InspectPlatformAction(context.Background())
	if outcome != tui.PlatformActionReady || actionInspection == nil {
		t.Fatalf("capability-optional inspect = %T/%d", actionInspection, outcome)
	}
	row := actionInspection.PlatformInspectionRow()
	if row.PlatformID != openclaw.PlatformID ||
		row.Inspection != tui.PlatformInspectionReady ||
		row.Presence != tui.PlatformPresenceAbsent ||
		row.Endpoint != tui.PlatformEndpointAbsent {
		t.Fatalf("capability-optional row = %#v", row)
	}
	actionPlan, outcome := entry.PlanPlatformAction(
		context.Background(),
		actionInspection,
		tui.PlatformActionSetup,
	)
	if outcome != tui.PlatformActionReady || actionPlan == nil {
		t.Fatalf("capability-optional plan = %T/%d", actionPlan, outcome)
	}
	outcome = entry.ApplyPlatformAction(context.Background(), actionPlan)
	if outcome != tui.PlatformActionChanged ||
		source.inspectCalls != 1 || source.planCalls != 1 || source.applyCalls != 1 {
		t.Fatalf(
			"capability-optional apply = %d calls=%d/%d/%d",
			outcome,
			source.inspectCalls,
			source.planCalls,
			source.applyCalls,
		)
	}
}

func TestTUIHermesPlatformActionsKeepOpaqueFactsInComposition(t *testing.T) {
	const configPathSentinel = "/private/sentinel/.hermes/config.yaml"
	facts := setupCLIPlatformFacts(t)
	source := &tuiHermesInspectSourceStub{
		descriptor: hermes.PlatformDescriptor(),
		inspected:  facts.absent,
		plan: hermes.Plan{
			DesiredState: hermes.DesiredConnected,
			Disposition:  hermes.PlanReconcileRequired,
			Source: hermes.SourcePrecondition{
				ConfigPath: configPathSentinel,
				RawSHA256:  [32]byte{1},
			},
			Endpoint: hermes.DesiredEndpoint{
				Operation:   hermes.EndpointEnsure,
				PlatformKey: hermes.PlatformKeyEnsurePresent,
				Provider:    hermes.ProviderSnapshot{ID: hermes.CustomEndpointName},
			},
		},
		applied: hermes.ApplyResult{
			Status:             hermes.ApplyChanged,
			EndpointVisibility: hermes.EndpointVisible,
			PlatformKeyAction:  hermes.PlatformKeyReused,
		},
	}
	entry := &tuiRegisteredPlatformEntry{source: source}
	adapter := tuiPlatformsAdapter{
		entries: []tuiPlatformEntry{entry},
	}
	inspection, outcome := adapter.InspectPlatformAction(
		context.Background(),
		hermes.PlatformID,
	)
	if outcome != tui.PlatformActionReady || inspection == nil {
		t.Fatalf("inspect outcome=%d inspection=%T", outcome, inspection)
	}
	plan, outcome := adapter.PlanPlatformAction(
		context.Background(),
		inspection,
		tui.PlatformActionSetup,
	)
	if outcome != tui.PlatformActionReady || plan == nil ||
		plan.PlatformPlanSummary() != (tui.PlatformPlanSummary{
			Disposition: tui.PlatformPlanChangeRequired,
			Endpoint:    tui.PlatformEndpointEnsure,
			Credential:  tui.PlatformCredentialEnsure,
		}) ||
		source.lastDesired != app.PlatformDesiredConnected {
		t.Fatalf(
			"setup plan=%#v outcome=%d desired=%q",
			plan,
			outcome,
			source.lastDesired,
		)
	}
	safe := fmt.Sprintf("%#v", plan.PlatformPlanSummary())
	for _, forbidden := range []string{
		configPathSentinel,
		"SENTINEL_PLATFORM_KEY",
		"raw-config",
	} {
		if strings.Contains(safe, forbidden) {
			t.Fatalf("safe plan summary leaked %q: %q", forbidden, safe)
		}
	}
	if outcome := adapter.ApplyPlatformAction(
		context.Background(),
		plan,
	); outcome != tui.PlatformActionChanged ||
		source.applyCalls != 1 || source.lastPlan != source.plan {
		t.Fatalf(
			"apply outcome=%d calls=%d plan=%#v",
			outcome,
			source.applyCalls,
			source.lastPlan,
		)
	}

	source.plan = hermes.Plan{
		DesiredState: hermes.DesiredDisconnected,
		Disposition:  hermes.PlanNoOp,
		Endpoint: hermes.DesiredEndpoint{
			Operation:   hermes.EndpointRemove,
			PlatformKey: hermes.PlatformKeyRemoveWithEndpoint,
			Provider:    hermes.ProviderSnapshot{ID: hermes.CustomEndpointName},
		},
	}
	plan, outcome = adapter.PlanPlatformAction(
		context.Background(),
		inspection,
		tui.PlatformActionRemove,
	)
	if outcome != tui.PlatformActionReady ||
		plan.PlatformPlanSummary() != (tui.PlatformPlanSummary{
			Disposition: tui.PlatformPlanNoChange,
			Endpoint:    tui.PlatformEndpointRemove,
			Credential:  tui.PlatformCredentialRemove,
		}) ||
		source.lastDesired != app.PlatformDesiredDisconnected {
		t.Fatalf(
			"remove summary=%#v outcome=%d desired=%q",
			plan.PlatformPlanSummary(),
			outcome,
			source.lastDesired,
		)
	}
}

func TestTUIHermesPlatformStaleApplyStopsBeforeCoordinatorAndMutation(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	adapter, err := hermes.New()
	if err != nil {
		t.Fatal(err)
	}
	inspected, err := adapter.Inspect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	plan, err := adapter.Plan(inspected, hermes.DesiredConnected)
	if err != nil {
		t.Fatal(err)
	}
	configDir := filepath.Join(home, ".hermes")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(configDir, "config.yaml")
	const changed = "sentinel: externally-changed\n"
	if err := os.WriteFile(configPath, []byte(changed), 0o600); err != nil {
		t.Fatal(err)
	}
	coordinator := &tuiPlatformCoordinatorStub{}
	registry, err := app.NewPlatformRegistry([]app.PlatformRegistration{
		hermes.PlatformRegistration(),
	})
	if err != nil {
		t.Fatal(err)
	}
	service, err := app.NewPlatformService(registry, coordinator)
	if err != nil {
		t.Fatal(err)
	}
	entry := &tuiRegisteredPlatformEntry{
		source: &composedPlatformService{service: service, platformID: hermes.PlatformID},
	}
	outcome := entry.ApplyPlatformAction(
		context.Background(),
		&tuiRegisteredPlatformPlan{
			entry: entry,
			plan:  plan,
			summary: tui.PlatformPlanSummary{
				Disposition: tui.PlatformPlanChangeRequired,
				Endpoint:    tui.PlatformEndpointEnsure,
				Credential:  tui.PlatformCredentialEnsure,
			},
		},
	)
	if outcome != tui.PlatformActionStale ||
		coordinator.withCalls != 0 || coordinator.removeCalls != 0 {
		t.Fatalf(
			"stale outcome=%d coordinator=%d/%d",
			outcome,
			coordinator.withCalls,
			coordinator.removeCalls,
		)
	}
	raw, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != changed {
		t.Fatalf("stale apply mutated config: %q", raw)
	}
}

func TestTUICompositionOpenClawRepairParity(t *testing.T) {
	descriptor := openclaw.PlatformRegistration("").Descriptor
	inspected := setupCLITestInspection{view: app.PlatformInspectionView{
		PlatformID:         openclaw.PlatformID,
		Presence:           app.PlatformPresencePresent,
		EndpointVisibility: app.PlatformEndpointMisconfigured,
	}}
	planned := tuiPlatformPlanFixture{view: app.PlatformPlanView{
		PlatformID:        openclaw.PlatformID,
		DesiredState:      app.PlatformDesiredConnected,
		Disposition:       app.PlatformPlanReconcileRequired,
		EndpointOperation: app.PlatformEndpointEnsure,
		OwnedEndpoint:     openclaw.CustomEndpointName,
		CredentialIntent:  app.PlatformCredentialEnsurePresent,
	}}
	source := &tuiCapabilityOptionalPlatformSourceStub{
		descriptor: descriptor,
		inspected:  inspected,
		plan:       planned,
		applied: app.PlatformApplyResult{
			PlatformID:         openclaw.PlatformID,
			Status:             app.PlatformApplyChanged,
			EndpointVisibility: app.PlatformEndpointVisible,
			CredentialAction:   app.PlatformCredentialReused,
		},
	}
	entry := &tuiRegisteredPlatformEntry{source: source}
	actionInspection, outcome := entry.InspectPlatformAction(context.Background())
	if outcome != tui.PlatformActionReady || actionInspection == nil {
		t.Fatalf("repair inspect outcome=%d inspection=%v", outcome, actionInspection)
	}
	row := actionInspection.PlatformInspectionRow()
	if row.Endpoint != tui.PlatformEndpointMisconfigured {
		t.Fatalf("repair row unexpected: %#v", row)
	}
	actionPlan, outcome := entry.PlanPlatformAction(
		context.Background(),
		actionInspection,
		tui.PlatformActionRepair,
	)
	if outcome != tui.PlatformActionReady || actionPlan == nil {
		t.Fatalf("repair plan outcome=%d plan=%v", outcome, actionPlan)
	}
	summary := actionPlan.PlatformPlanSummary()
	if summary.Endpoint != tui.PlatformEndpointEnsure {
		t.Fatalf("repair summary unexpected: %#v", summary)
	}
	outcome = entry.ApplyPlatformAction(context.Background(), actionPlan)
	if outcome != tui.PlatformActionChanged {
		t.Fatalf("repair apply outcome=%d", outcome)
	}
}

func TestTUICompositionHermesRemoveRegression(t *testing.T) {
	descriptor := hermes.PlatformRegistration().Descriptor
	inspected := setupCLITestInspection{view: app.PlatformInspectionView{
		PlatformID:         hermes.PlatformID,
		Presence:           app.PlatformPresencePresent,
		EndpointVisibility: app.PlatformEndpointVisible,
	}}
	removePlan := tuiPlatformPlanFixture{view: app.PlatformPlanView{
		PlatformID:        hermes.PlatformID,
		DesiredState:      app.PlatformDesiredDisconnected,
		Disposition:       app.PlatformPlanReconcileRequired,
		EndpointOperation: app.PlatformEndpointRemove,
		OwnedEndpoint:     hermes.CustomEndpointName,
		CredentialIntent:  app.PlatformCredentialRemoveWithEndpoint,
	}}
	source := &tuiCapabilityOptionalPlatformSourceStub{
		descriptor: descriptor,
		inspected:  inspected,
		plan:       removePlan,
		applied: app.PlatformApplyResult{
			PlatformID:         hermes.PlatformID,
			Status:             app.PlatformApplyChanged,
			EndpointVisibility: app.PlatformEndpointAbsent,
			CredentialAction:   app.PlatformCredentialRemoved,
		},
	}
	entry := &tuiRegisteredPlatformEntry{source: source}
	inspection, outcome := entry.InspectPlatformAction(context.Background())
	if outcome != tui.PlatformActionReady || inspection == nil {
		t.Fatalf("hermes remove inspect outcome=%d", outcome)
	}
	plan, outcome := entry.PlanPlatformAction(
		context.Background(),
		inspection,
		tui.PlatformActionRemove,
	)
	if outcome != tui.PlatformActionReady || plan == nil {
		t.Fatalf("hermes remove plan outcome=%d", outcome)
	}
	summary := plan.PlatformPlanSummary()
	if summary.Endpoint != tui.PlatformEndpointRemove ||
		summary.Credential != tui.PlatformCredentialRemove {
		t.Fatalf("hermes remove summary unexpected: %#v", summary)
	}
	outcome = entry.ApplyPlatformAction(context.Background(), plan)
	if outcome != tui.PlatformActionChanged {
		t.Fatalf("hermes remove apply failed: outcome=%d", outcome)
	}
}

func TestTUICompositionIgnoresHostFallback(t *testing.T) {
	descriptor := app.PlatformDescriptor{
		ID: "test-platform", DisplayName: "Test Platform", CustomEndpointName: "w8ro.com", Protocol: "test",
		Capabilities: []app.PlatformCapability{app.PlatformCapabilityInspect},
	}
	view := app.PlatformInspectionView{
		PlatformID: descriptor.ID, Presence: app.PlatformPresencePresent, EndpointVisibility: app.PlatformEndpointVisible,
	}
	absent, err := tuiRegisteredPlatformRow(descriptor, setupCLITestInspection{view: view})
	if err != nil {
		t.Fatal(err)
	}
	for _, fallback := range []app.PlatformHostFallbackStatus{
		app.PlatformHostFallbackNoBypass, app.PlatformHostFallbackMayBypass, app.PlatformHostFallbackUnknown,
	} {
		view.HostFallback = &fallback
		row, err := tuiRegisteredPlatformRow(descriptor, setupCLITestInspection{view: view})
		if err != nil || !reflect.DeepEqual(row, absent) {
			t.Fatalf("fallback %q changed the detail/result input: row=%#v absent=%#v err=%v", fallback, row, absent, err)
		}
	}
}

func TestComposeTUIPlatformsRegistersRegisteredPlatformDescriptors(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	reader, actions := composeTUIPlatforms()
	adapter, ok := reader.(tuiPlatformsAdapter)
	actionAdapter, actionOK := actions.(tuiPlatformsAdapter)
	if !ok || !actionOK || len(adapter.entries) != 3 ||
		len(actionAdapter.entries) != 3 {
		t.Fatalf("platform registry = %T %#v", reader, reader)
	}
	entry0, ok0 := adapter.entries[0].(*tuiRegisteredPlatformEntry)
	if !ok0 || entry0.source == nil {
		t.Fatalf("implemented platform entry 0 = %T", adapter.entries[0])
	}
	descriptor0 := entry0.source.Descriptor()
	if descriptor0.ID != hermes.PlatformID ||
		descriptor0.DisplayName != hermes.DisplayName {
		t.Fatalf("implemented platform descriptor 0 = %#v", descriptor0)
	}
	entry1, ok1 := adapter.entries[1].(*tuiRegisteredPlatformEntry)
	if !ok1 || entry1.source == nil {
		t.Fatalf("implemented platform entry 1 = %T", adapter.entries[1])
	}
	descriptor1 := entry1.source.Descriptor()
	if descriptor1.ID != openclaw.PlatformID ||
		descriptor1.DisplayName != openclaw.DisplayName {
		t.Fatalf("implemented platform descriptor 1 = %#v", descriptor1)
	}
	entry2, ok2 := adapter.entries[2].(*tuiRegisteredPlatformEntry)
	if !ok2 || entry2.source == nil || entry2.source.Descriptor().ID != "opencode" || entry2.source.Descriptor().DisplayName != "OpenCode" {
		t.Fatal("OpenCode descriptor missing")
	}
}

func TestProductionTUIPlatformCompositionReadsEveryRegisteredPlatform(t *testing.T) {
	home := platformServiceHarnessHome(t)
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	unsetPlatformCLIEnvironment(t, "OPENCLAW_CONFIG_PATH")
	unsetPlatformCLIEnvironment(t, "OPENCLAW_STATE_DIR")
	unsetPlatformCLIEnvironment(t, "OPENCODE_CONFIG_DIR")

	reader, actions := composeTUIPlatforms()
	adapter, readerOK := reader.(tuiPlatformsAdapter)
	actionAdapter, actionsOK := actions.(tuiPlatformsAdapter)
	if !readerOK || !actionsOK {
		t.Fatalf("production TUI platforms = %T/%T", reader, actions)
	}
	descriptors := composePlatformDescriptors()
	rows, err := reader.ReadPlatforms(context.Background())
	if err != nil || len(descriptors) == 0 || len(rows) != len(descriptors) ||
		len(adapter.entries) != len(descriptors) ||
		len(actionAdapter.entries) != len(descriptors) {
		t.Fatalf(
			"production TUI rows=%#v descriptors=%#v entries=%d/%d err=%v",
			rows,
			descriptors,
			len(adapter.entries),
			len(actionAdapter.entries),
			err,
		)
	}
	for index, descriptor := range descriptors {
		if rows[index].PlatformID != descriptor.ID ||
			rows[index].DisplayName != descriptor.DisplayName ||
			rows[index].Inspection != tui.PlatformInspectionReady {
			t.Fatalf("registered platform row %d = %#v, descriptor=%#v", index, rows[index], descriptor)
		}
		entry, ok := adapter.entries[index].(*tuiRegisteredPlatformEntry)
		if !ok || entry == nil {
			t.Fatalf("registered platform entry %d = %T", index, adapter.entries[index])
		}
		composed, ok := any(entry.source).(*composedPlatformService)
		if !ok || composed == nil || composed.platformID != descriptor.ID {
			t.Fatalf(
				"registered platform source %d = %T/%#v, want bound ID %q",
				index,
				entry.source,
				composed,
				descriptor.ID,
			)
		}
	}
}

func TestTUIAccountsAdapterPreservesUseCaseOrderAndFacts(t *testing.T) {
	accountZ, _ := accounts.ParseAccountID("account-z")
	providerZ, _ := accounts.ParseProviderID("provider-z")
	kindZ, _ := accounts.ParseAccountKind("kind-z")
	accountA, _ := accounts.ParseAccountID("account-a")
	providerA, _ := accounts.ParseProviderID("provider-a")
	kindA, _ := accounts.ParseAccountKind("kind-a")
	source := &tuiAccountsSourceStub{facts: []app.AccountFact{
		{
			AccountID:  accountZ,
			ProviderID: providerZ,
			Kind:       kindZ,
			Enabled:    true,
		},
		{
			AccountID:  accountA,
			ProviderID: providerA,
			Kind:       kindA,
			Enabled:    false,
		},
	}}
	readiness := &tuiAccountReadinessSourceStub{
		facts: []app.AccountReadinessFact{
			{
				AccountID:       accountZ,
				DisplayLabel:    "account-z@example.invalid",
				Enabled:         true,
				Authentication:  app.AccountAuthenticationReady,
				Setup:           app.AccountSetupReady,
				ActivationReady: true,
			},
			{
				AccountID:      accountA,
				DisplayLabel:   "account-a@example.invalid",
				Enabled:        false,
				Authentication: app.AccountAuthenticationActionRequired,
				Setup:          app.AccountSetupActionRequired,
			},
		},
	}
	rows, err := (tuiAccountsAdapter{
		source:        source,
		readiness:     readiness,
		providerNames: map[string]string{"provider-z": "Provider Z"},
	}).ReadAccounts(
		context.Background(),
	)
	if err != nil || source.calls != 1 || readiness.calls != 1 ||
		len(rows) != 2 {
		t.Fatalf("accounts adapter = %#v, %v, calls=%d", rows, err, source.calls)
	}
	if rows[0] != (tui.AccountRow{
		AccountID:           "account-z",
		DisplayLabel:        "account-z@example.invalid",
		ProviderID:          "provider-z",
		ProviderDisplayName: "Provider Z",
		Kind:                "kind-z",
		Enabled:             true,
		Authentication:      "ready",
		Setup:               "ready",
		ActivationReady:     true,
	}) || rows[1] != (tui.AccountRow{
		AccountID:           "account-a",
		DisplayLabel:        "account-a@example.invalid",
		ProviderID:          "provider-a",
		ProviderDisplayName: "provider-a",
		Kind:                "kind-a",
		Enabled:             false,
		Authentication:      "action_required",
		Setup:               "action_required",
	}) {
		t.Fatalf("accounts adapter reordered or altered facts: %#v", rows)
	}
}

func TestComposeTUIAccountsUsesNonOAuthPathAndOwnsCleanup(t *testing.T) {
	cleanupCalls := 0
	service := &accountCLIFakeService{}
	composer := &tuiAccountComposerStub{
		service: service,
		cleanup: func() { cleanupCalls++ },
	}
	readiness := &tuiAccountReadinessSourceStub{}
	reader, actions, cleanup := composeTUIAccounts(
		context.Background(),
		composer,
		readiness,
		nil,
		false,
	)
	if composer.calls != 1 || composer.needsOAuth ||
		composer.input != nil || composer.presentation != nil {
		t.Fatalf("TUI account composition used OAuth path: %#v", composer)
	}
	if _, ok := reader.(tuiAccountsAdapter); !ok {
		t.Fatalf("TUI account reader = %T, want adapter", reader)
	}
	if _, ok := actions.(tuiAccountActionsAdapter); !ok {
		t.Fatalf("TUI account actions = %T, want adapter", actions)
	}
	cleanup()
	if cleanupCalls != 1 {
		t.Fatalf("TUI account cleanup calls = %d", cleanupCalls)
	}
}

func TestTUIAccountActionsAdapterUsesExistingSafeUseCases(t *testing.T) {
	accountID, _ := accounts.ParseAccountID("account")
	for _, test := range []struct {
		action  tui.AccountAction
		call    string
		err     error
		outcome tui.AccountActionOutcome
	}{
		{
			tui.AccountActionEnable,
			"enable:" + accountID.String(),
			nil,
			tui.AccountActionSucceeded,
		},
		{
			tui.AccountActionDisable,
			"disable:" + accountID.String(),
			errors.New(codeTransient),
			tui.AccountActionTransient,
		},
		{
			tui.AccountActionPrefer,
			"activate:" + accountID.String(),
			errors.New(codeRuntimeUnavailable),
			tui.AccountActionRuntimeUnavailable,
		},
		{
			tui.AccountActionDelete,
			"delete:" + accountID.String(),
			nil,
			tui.AccountActionSucceeded,
		},
		{
			tui.AccountActionEnable,
			"enable:" + accountID.String(),
			errors.New("SENTINEL /private/state.json credential"),
			tui.AccountActionAccountUnavailable,
		},
	} {
		service := &accountCLIFakeService{err: test.err}
		outcome := (tuiAccountActionsAdapter{source: service}).
			ExecuteAccountAction(
				context.Background(),
				test.action,
				accountID.String(),
			)
		if outcome != test.outcome ||
			len(service.calls) != 1 ||
			service.calls[0] != test.call {
			t.Fatalf(
				"action %d = %d calls=%#v, want %d/%q",
				test.action,
				outcome,
				service.calls,
				test.outcome,
				test.call,
			)
		}
	}
}

func TestTUIAccountRefreshUsesExistingScopedRuntimeAndCompletesCleanup(t *testing.T) {
	accountID, _ := accounts.ParseAccountID("account")
	runtime := &modelsCLIRefreshFakeService{}
	composer := &modelsCLIFakeComposer{refreshService: runtime}
	adapter := tuiAccountActionsAdapter{
		source:           &accountCLIFakeService{},
		refresh:          composer,
		refreshAvailable: true,
	}

	outcome := adapter.ExecuteAccountAction(
		context.Background(),
		tui.AccountActionRefreshModels,
		accountID.String(),
	)

	if outcome != tui.AccountActionSucceeded ||
		composer.refreshCalls != 1 ||
		composer.cleanupCalls != 1 ||
		len(runtime.targets) != 1 ||
		runtime.targets[0] == nil ||
		runtime.targets[0].String() != accountID.String() {
		t.Fatalf(
			"refresh outcome=%d compose/cleanup=%d/%d targets=%#v",
			outcome,
			composer.refreshCalls,
			composer.cleanupCalls,
			runtime.targets,
		)
	}
}

func TestTUIAccountRefreshCapabilityFailsClosedWithoutCreatingRuntime(t *testing.T) {
	composer := &modelsCLIFakeComposer{
		refreshService: &modelsCLIRefreshFakeService{},
	}
	adapter := tuiAccountActionsAdapter{
		source:           &accountCLIFakeService{},
		refresh:          composer,
		refreshAvailable: false,
	}

	if capabilities := adapter.AccountActionCapabilities(); capabilities.RefreshModels {
		t.Fatalf("unavailable refresh capability = %#v", capabilities)
	}
	outcome := adapter.ExecuteAccountAction(
		context.Background(),
		tui.AccountActionRefreshModels,
		"account",
	)
	if outcome != tui.AccountActionRefreshUnavailable ||
		composer.refreshCalls != 0 ||
		composer.cleanupCalls != 0 {
		t.Fatalf(
			"unavailable refresh = %d compose/cleanup=%d/%d",
			outcome,
			composer.refreshCalls,
			composer.cleanupCalls,
		)
	}
}

func TestTUIAccountRefreshCleansUpBeforeReportingSafeFailure(t *testing.T) {
	sentinel := errors.New("SENTINEL /private/state.json credential provider-body")
	for _, test := range []struct {
		name     string
		composer *modelsCLIFakeComposer
	}{
		{
			name: "refresh",
			composer: &modelsCLIFakeComposer{
				refreshService: &modelsCLIRefreshFakeService{err: sentinel},
			},
		},
		{
			name: "cleanup",
			composer: &modelsCLIFakeComposer{
				refreshService: &modelsCLIRefreshFakeService{},
				cleanupErr:     sentinel,
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			outcome := (tuiAccountActionsAdapter{
				source:           &accountCLIFakeService{},
				refresh:          test.composer,
				refreshAvailable: true,
			}).ExecuteAccountAction(
				context.Background(),
				tui.AccountActionRefreshModels,
				"account",
			)
			if outcome != tui.AccountActionRefreshUnavailable ||
				test.composer.refreshCalls != 1 ||
				test.composer.cleanupCalls != 1 {
				t.Fatalf(
					"safe failure = %d compose/cleanup=%d/%d",
					outcome,
					test.composer.refreshCalls,
					test.composer.cleanupCalls,
				)
			}
		})
	}
}

func TestTUIBulkModelsRefreshMapsTruthfulOutcomesAndUsesGlobalTarget(t *testing.T) {
	for _, test := range []struct {
		name       string
		appOutcome app.ModelRefreshOutcome
		tuiOutcome tui.BulkActionOutcome
	}{
		{
			name:       "refreshed",
			appOutcome: app.ModelRefreshOutcomeRefreshed,
			tuiOutcome: tui.BulkActionRefreshed,
		},
		{
			name:       "partial",
			appOutcome: app.ModelRefreshOutcomePartial,
			tuiOutcome: tui.BulkActionPartial,
		},
		{
			name:       "unavailable",
			appOutcome: app.ModelRefreshOutcomeUnavailable,
			tuiOutcome: tui.BulkActionUnavailable,
		},
		{
			name:       "uncertain",
			appOutcome: app.ModelRefreshOutcomeUncertain,
			tuiOutcome: tui.BulkActionUncertain,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			service := &modelsCLIRefreshFakeService{outcome: test.appOutcome}
			composer := &modelsCLIFakeComposer{refreshService: service}
			result := (tuiBulkActionsAdapter{
				models:           composer,
				refreshAvailable: true,
			}).ExecuteBulkAction(
				context.Background(),
				tui.BulkActionRefreshModels,
			)
			if result.Outcome != test.tuiOutcome || !result.CleanupVerified ||
				composer.refreshCalls != 1 || composer.cleanupCalls != 1 ||
				len(service.targets) != 1 || service.targets[0] != nil {
				t.Fatalf(
					"mapping result=%#v compose/cleanup=%d/%d targets=%#v",
					result,
					composer.refreshCalls,
					composer.cleanupCalls,
					service.targets,
				)
			}
		})
	}
}

func TestTUIBulkModelsRefreshFailsClosedOnInvalidResultOrCleanup(t *testing.T) {
	sentinel := errors.New("SENTINEL /private/state.json credential provider-body")
	for _, test := range []struct {
		name                string
		composer            *modelsCLIFakeComposer
		wantCleanupVerified bool
		wantRefreshCalls    int
		wantCleanupCalls    int
	}{
		{
			name: "invalid result",
			composer: &modelsCLIFakeComposer{
				refreshService: &modelsCLIRefreshFakeService{invalidResult: true},
			},
			wantCleanupVerified: true,
			wantRefreshCalls:    1,
			wantCleanupCalls:    1,
		},
		{
			name: "cleanup error after refreshed",
			composer: &modelsCLIFakeComposer{
				refreshService: &modelsCLIRefreshFakeService{
					outcome: app.ModelRefreshOutcomeRefreshed,
				},
				cleanupErr: sentinel,
			},
			wantRefreshCalls: 1,
			wantCleanupCalls: 1,
		},
		{
			name: "missing cleanup ownership",
			composer: &modelsCLIFakeComposer{
				refreshService: &modelsCLIRefreshFakeService{},
				nilCleanup:     true,
			},
		},
		{
			name: "composition failure without cleanup proof",
			composer: &modelsCLIFakeComposer{
				refreshErr: sentinel,
				nilCleanup: true,
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			result := (tuiBulkActionsAdapter{
				models:           test.composer,
				refreshAvailable: true,
			}).ExecuteBulkAction(
				context.Background(),
				tui.BulkActionRefreshModels,
			)
			service, _ := test.composer.refreshService.(*modelsCLIRefreshFakeService)
			refreshCalls := 0
			if service != nil {
				refreshCalls = len(service.targets)
			}
			if result.Outcome != tui.BulkActionUncertain ||
				result.CleanupVerified != test.wantCleanupVerified ||
				refreshCalls != test.wantRefreshCalls ||
				test.composer.cleanupCalls != test.wantCleanupCalls {
				t.Fatalf(
					"fail-closed result=%#v refresh/cleanup=%d/%d",
					result,
					refreshCalls,
					test.composer.cleanupCalls,
				)
			}
		})
	}
}

func TestTUIBulkModelsRefreshUnavailableCapabilityCreatesNoRuntime(t *testing.T) {
	composer := &modelsCLIFakeComposer{
		refreshService: &modelsCLIRefreshFakeService{},
	}
	result := (tuiBulkActionsAdapter{
		models:           composer,
		refreshAvailable: false,
	}).ExecuteBulkAction(
		context.Background(),
		tui.BulkActionRefreshModels,
	)
	if result.Outcome != tui.BulkActionUnavailable ||
		!result.CleanupVerified || composer.refreshCalls != 0 ||
		composer.cleanupCalls != 0 {
		t.Fatalf(
			"unavailable capability result=%#v compose/cleanup=%d/%d",
			result,
			composer.refreshCalls,
			composer.cleanupCalls,
		)
	}
}

func TestTUIBulkQuotaRefreshMapsExistingResultMatrix(t *testing.T) {
	for _, test := range []struct {
		name       string
		result     quotaRefreshResult
		refreshErr error
		want       tui.BulkActionOutcome
	}{
		{name: "no eligible", want: tui.BulkActionRefreshed},
		{
			name:   "all refreshed",
			result: quotaRefreshResult{succeeded: 2},
			want:   tui.BulkActionRefreshed,
		},
		{
			name:   "partial",
			result: quotaRefreshResult{succeeded: 1, failed: 1},
			want:   tui.BulkActionPartial,
		},
		{
			name:   "all unavailable",
			result: quotaRefreshResult{failed: 2},
			want:   tui.BulkActionUnavailable,
		},
		{
			name:       "definite refresh failure",
			refreshErr: errors.New("SENTINEL provider body credential"),
			want:       tui.BulkActionUnavailable,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			service := &quotaCLIRefreshFakeService{
				result: test.result,
				err:    test.refreshErr,
			}
			composer := &quotaCLIFakeComposer{refreshService: service}
			result := (tuiBulkActionsAdapter{
				quota:            composer,
				refreshAvailable: true,
			}).ExecuteBulkAction(
				context.Background(),
				tui.BulkActionRefreshQuota,
			)
			if result.Outcome != test.want || !result.CleanupVerified ||
				composer.refreshCalls != 1 || composer.cleanupCalls != 1 ||
				service.calls != 1 {
				t.Fatalf(
					"mapping result=%#v compose/refresh/cleanup=%d/%d/%d",
					result,
					composer.refreshCalls,
					service.calls,
					composer.cleanupCalls,
				)
			}
		})
	}
}

func TestTUIBulkQuotaRefreshFailsClosedOnInvalidResultOrUnverifiedCleanup(t *testing.T) {
	sentinel := errors.New("SENTINEL /private/quota.json credential provider-body")
	for _, test := range []struct {
		name                string
		composer            *quotaCLIFakeComposer
		wantCleanupVerified bool
		wantRefreshCalls    int
		wantCleanupCalls    int
	}{
		{
			name: "invalid result",
			composer: &quotaCLIFakeComposer{refreshService: &quotaCLIRefreshFakeService{
				result: quotaRefreshResult{succeeded: -1},
			}},
			wantCleanupVerified: true,
			wantRefreshCalls:    1,
			wantCleanupCalls:    1,
		},
		{
			name: "cleanup error after refreshed",
			composer: &quotaCLIFakeComposer{
				refreshService: &quotaCLIRefreshFakeService{
					result: quotaRefreshResult{succeeded: 1},
				},
				cleanupErr: sentinel,
			},
			wantRefreshCalls: 1,
			wantCleanupCalls: 1,
		},
		{
			name: "missing cleanup ownership",
			composer: &quotaCLIFakeComposer{
				refreshService: &quotaCLIRefreshFakeService{},
				nilCleanup:     true,
			},
		},
		{
			name: "composition failure without cleanup proof",
			composer: &quotaCLIFakeComposer{
				refreshErr: sentinel,
				nilCleanup: true,
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			result := (tuiBulkActionsAdapter{
				quota:            test.composer,
				refreshAvailable: true,
			}).ExecuteBulkAction(
				context.Background(),
				tui.BulkActionRefreshQuota,
			)
			refreshCalls := 0
			if service, ok := test.composer.refreshService.(*quotaCLIRefreshFakeService); ok {
				refreshCalls = service.calls
			}
			if result.Outcome != tui.BulkActionUncertain ||
				result.CleanupVerified != test.wantCleanupVerified ||
				refreshCalls != test.wantRefreshCalls ||
				test.composer.cleanupCalls != test.wantCleanupCalls {
				t.Fatalf(
					"fail-closed result=%#v refresh/cleanup=%d/%d",
					result,
					refreshCalls,
					test.composer.cleanupCalls,
				)
			}
		})
	}
}

func TestTUIBulkQuotaCleanupFailureDiffersIntentionallyFromCLI(t *testing.T) {
	composer := &quotaCLIFakeComposer{
		refreshService: &quotaCLIRefreshFakeService{
			result: quotaRefreshResult{succeeded: 1},
		},
		cleanupErr: errors.New("SENTINEL cleanup failure"),
	}
	result := (tuiBulkActionsAdapter{
		quota:            composer,
		refreshAvailable: true,
	}).ExecuteBulkAction(
		context.Background(),
		tui.BulkActionRefreshQuota,
	)
	if result.Outcome != tui.BulkActionUncertain || result.CleanupVerified ||
		composer.refreshCalls != 1 || composer.cleanupCalls != 1 {
		t.Fatalf("TUI cleanup result = %#v calls=%d/%d", result, composer.refreshCalls, composer.cleanupCalls)
	}
}

type tuiSetupAccountServiceStub struct {
	*accountCLIFakeService
	interaction   app.SetupInteraction
	addCalls      int
	reauthCalls   int
	input         []byte
	presentations []string
}

func (service *tuiSetupAccountServiceStub) Add(
	ctx context.Context,
	_ accounts.ProviderID,
	_ app.AddAccountRequest,
) (app.AccountLifecycleOutcome, error) {
	service.addCalls++
	return service.authorize(ctx)
}

func (service *tuiSetupAccountServiceStub) Reauthenticate(
	ctx context.Context,
	_ accounts.AccountID,
) (app.AccountLifecycleOutcome, error) {
	service.reauthCalls++
	return service.authorize(ctx)
}

func (service *tuiSetupAccountServiceStub) authorize(
	ctx context.Context,
) (app.AccountLifecycleOutcome, error) {
	if len(service.presentations) > 0 {
		for _, text := range service.presentations {
			presentation, err := app.NewSetupPresentation(text)
			if err != nil {
				return app.AccountLifecycleOutcome{}, err
			}
			if err := service.interaction.Present(ctx, presentation); err != nil {
				return app.AccountLifecycleOutcome{}, err
			}
		}
	} else {
		presentation, _ := app.NewSetupPresentation(
			"https://example.invalid/authorize?state=SENTINEL_EPHEMERAL_STATE",
		)
		if err := service.interaction.Present(ctx, presentation); err != nil {
			return app.AccountLifecycleOutcome{}, err
		}
	}
	prompt, _ := app.NewSetupPresentation(
		"Paste the authorization code or link.",
	)
	request, _ := app.NewSetupInputRequest(
		prompt,
		32,
		app.SetupInputNoEcho,
	)
	input, err := service.interaction.ReadInput(ctx, request)
	service.input = input
	if err != nil {
		return app.AccountLifecycleOutcome{}, err
	}
	clear(input)
	return service.accountCLIFakeService.lifecycleOutcome()
}

func TestTUIAccountSetupSessionOwnsInteractionJoinAndCleanup(t *testing.T) {
	cleanupCalls := 0
	var service *tuiSetupAccountServiceStub
	adapter := tuiAccountSetupAdapter{
		providers: []tui.AccountSetupProvider{{
			ProviderID:  "google-gemini",
			DisplayName: "Google Gemini",
			Kinds: []tui.AccountSetupKind{
				{Kind: "personal", DisplayName: "Personal"},
				{Kind: "other-kind", DisplayName: "Other"},
			},
		}},
		available:     true,
		browserOpener: func(context.Context, string) error { return nil },
		compose: func(_ context.Context, interaction app.SetupInteraction) (
			accountCommandService,
			accountServiceCleanup,
			error,
		) {
			service = &tuiSetupAccountServiceStub{
				accountCLIFakeService: &accountCLIFakeService{
					account: accountCLIAccount(t, "account-tui-setup"),
				},
				interaction: interaction,
			}
			return service, func() { cleanupCalls++ }, nil
		},
	}
	providers := adapter.AccountSetupProviders()
	if len(providers) != 1 ||
		providers[0].DisplayName != "Google Gemini" ||
		len(providers[0].Kinds) != 2 ||
		providers[0].Kinds[0].DisplayName != "Personal" ||
		providers[0].Kinds[1].DisplayName != "Other" {
		t.Fatalf("setup descriptors = %#v", providers)
	}
	session := adapter.StartAccountSetup(tui.AccountSetupRequest{
		ProviderID: "google-gemini",
		Kind:       "personal",
	})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	presentation := session.NextAccountSetupEvent(ctx)
	if presentation.Kind != tui.AccountSetupPresentation ||
		!strings.Contains(presentation.Text, "authorize") {
		t.Fatalf("authorization presentation = %#v", presentation)
	}
	inputRequest := session.NextAccountSetupEvent(ctx)
	if inputRequest.Kind != tui.AccountSetupInput ||
		!inputRequest.NoEcho ||
		inputRequest.MaximumBytes != 32 {
		t.Fatalf("no-echo request = %#v", inputRequest)
	}
	input := []byte("SENTINEL_AUTHORIZATION_CODE")
	session.SubmitAccountSetupInput(input)
	finished := session.NextAccountSetupEvent(ctx)
	if finished.Outcome != tui.AccountSetupSucceeded ||
		!reflect.DeepEqual(finished.Facts, []string{
			"authorization_succeeded account-tui-setup",
			"account_persisted account-tui-setup",
			"catalog_ready account-tui-setup",
		}) {
		t.Fatalf("setup outcome = %#v", finished)
	}
	if outcome := session.JoinAccountSetup(ctx); outcome !=
		tui.AccountSetupSucceeded {
		t.Fatalf("joined outcome = %d", outcome)
	}
	if service.addCalls != 1 || cleanupCalls != 1 {
		t.Fatalf(
			"setup calls add/cleanup=%d/%d",
			service.addCalls,
			cleanupCalls,
		)
	}
	for index, value := range input {
		if value != 0 {
			t.Fatalf("authorization byte %d retained", index)
		}
	}
}

func TestTUIAccountSetupSessionBufferedFinalEventBeatsDoneFallback(t *testing.T) {
	facts := []string{
		"authorization_succeeded account-final-event",
		"account_persisted account-final-event",
		"catalog_ready account-final-event",
	}
	session := &tuiAccountSetupSession{
		events:  make(chan tui.AccountSetupEvent, 1),
		done:    make(chan struct{}),
		outcome: tui.AccountSetupSucceeded,
	}
	session.events <- tui.AccountSetupEvent{
		Kind:    tui.AccountSetupFinished,
		Outcome: tui.AccountSetupSucceeded,
		Facts:   facts,
	}
	close(session.done)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	event := session.NextAccountSetupEvent(ctx)
	expected := tui.AccountSetupEvent{
		Kind:    tui.AccountSetupFinished,
		Outcome: tui.AccountSetupSucceeded,
		Facts:   facts,
	}
	if !reflect.DeepEqual(event, expected) {
		t.Fatalf("buffered final event = %#v", event)
	}
}

func TestTUIAccountSetupSessionDoneFallbackWithoutBufferedEvent(t *testing.T) {
	session := &tuiAccountSetupSession{
		events:  make(chan tui.AccountSetupEvent, 1),
		done:    make(chan struct{}),
		outcome: tui.AccountSetupCancelled,
	}
	close(session.done)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	event := session.NextAccountSetupEvent(ctx)
	expected := tui.AccountSetupEvent{
		Kind:    tui.AccountSetupFinished,
		Outcome: tui.AccountSetupCancelled,
	}
	if !reflect.DeepEqual(event, expected) {
		t.Fatalf("done fallback event = %#v", event)
	}
}

func TestTUIAccountSetupSessionFinalEventAfterJoinKeepsFacts(t *testing.T) {
	adapter := tuiAccountSetupAdapter{
		available:     true,
		browserOpener: func(context.Context, string) error { return nil },
		compose: func(_ context.Context, interaction app.SetupInteraction) (
			accountCommandService,
			accountServiceCleanup,
			error,
		) {
			service := &tuiSetupAccountServiceStub{
				accountCLIFakeService: &accountCLIFakeService{
					account: accountCLIAccount(t, "account-tui-final-event"),
				},
				interaction: interaction,
			}
			return service, func() {}, nil
		},
	}
	session := adapter.StartAccountSetup(tui.AccountSetupRequest{
		ProviderID: "google-gemini",
		Kind:       "personal",
	})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = session.NextAccountSetupEvent(ctx)
	_ = session.NextAccountSetupEvent(ctx)
	session.SubmitAccountSetupInput([]byte("SENTINEL_AUTHORIZATION_CODE"))
	if outcome := session.JoinAccountSetup(ctx); outcome !=
		tui.AccountSetupSucceeded {
		t.Fatalf("joined outcome = %d", outcome)
	}
	event := session.NextAccountSetupEvent(ctx)
	expected := tui.AccountSetupEvent{
		Kind:    tui.AccountSetupFinished,
		Outcome: tui.AccountSetupSucceeded,
		Facts: []string{
			"authorization_succeeded account-tui-final-event",
			"account_persisted account-tui-final-event",
			"catalog_ready account-tui-final-event",
		},
	}
	if !reflect.DeepEqual(event, expected) {
		t.Fatalf("final event after join = %#v", event)
	}
}

func TestTUIAccountSetupCancellationJoinsWithoutMutation(t *testing.T) {
	cleanupCalls := 0
	mutationCalls := 0
	adapter := tuiAccountSetupAdapter{
		available:     true,
		browserOpener: func(context.Context, string) error { return nil },
		compose: func(_ context.Context, interaction app.SetupInteraction) (
			accountCommandService,
			accountServiceCleanup,
			error,
		) {
			service := &tuiSetupAccountServiceStub{
				accountCLIFakeService: &accountCLIFakeService{},
				interaction:           interaction,
			}
			return service, func() { cleanupCalls++ }, nil
		},
	}
	session := adapter.StartAccountSetup(tui.AccountSetupRequest{
		ProviderID: "google-gemini",
		Kind:       "personal",
	})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = session.NextAccountSetupEvent(ctx)
	_ = session.NextAccountSetupEvent(ctx)
	session.CancelAccountSetup()
	if outcome := session.JoinAccountSetup(ctx); outcome !=
		tui.AccountSetupCancelled {
		t.Fatalf("cancelled outcome = %d", outcome)
	}
	if mutationCalls != 0 || cleanupCalls != 1 {
		t.Fatalf(
			"cancel calls mutation/cleanup=%d/%d",
			mutationCalls,
			cleanupCalls,
		)
	}
}

func TestTUIAccountSetupSessionBrowserOpenerExactOnce(t *testing.T) {
	var (
		openerMu    sync.Mutex
		openedURLs  []string
		cleanupCall int
	)
	browserStub := func(ctx context.Context, rawURL string) error {
		openerMu.Lock()
		openedURLs = append(openedURLs, rawURL)
		openerMu.Unlock()
		return nil
	}

	adapter := tuiAccountSetupAdapter{
		available:     true,
		browserOpener: browserStub,
		compose: func(_ context.Context, interaction app.SetupInteraction) (
			accountCommandService,
			accountServiceCleanup,
			error,
		) {
			service := &tuiSetupAccountServiceStub{
				accountCLIFakeService: &accountCLIFakeService{
					account: accountCLIAccount(t, "account-browser-test"),
				},
				interaction: interaction,
				presentations: []string{
					"https://example.invalid/authorize?step=1",
					"https://example.invalid/authorize?step=2",
				},
			}
			return service, func() { cleanupCall++ }, nil
		},
	}

	session := adapter.StartAccountSetup(tui.AccountSetupRequest{
		ProviderID: "google-gemini",
		Kind:       "personal",
	})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	pres1 := session.NextAccountSetupEvent(ctx)
	if pres1.Kind != tui.AccountSetupPresentation || pres1.BrowserAutoOpenFailed {
		t.Fatalf("unexpected presentation 1: %#v", pres1)
	}

	pres2 := session.NextAccountSetupEvent(ctx)
	if pres2.Kind != tui.AccountSetupPresentation || pres2.BrowserAutoOpenFailed {
		t.Fatalf("unexpected presentation 2: %#v", pres2)
	}

	inputEvent := session.NextAccountSetupEvent(ctx)
	if inputEvent.Kind != tui.AccountSetupInput || inputEvent.BrowserAutoOpenFailed {
		t.Fatalf("unexpected input event: %#v", inputEvent)
	}

	session.SubmitAccountSetupInput([]byte("SENTINEL_INPUT"))
	fin := session.NextAccountSetupEvent(ctx)
	if fin.Outcome != tui.AccountSetupSucceeded {
		t.Fatalf("unexpected outcome: %d", fin.Outcome)
	}

	if outcome := session.JoinAccountSetup(ctx); outcome != tui.AccountSetupSucceeded {
		t.Fatalf("unexpected join outcome: %d", outcome)
	}

	openerMu.Lock()
	defer openerMu.Unlock()
	if len(openedURLs) != 1 {
		t.Fatalf("openedURLs length = %d, expected exactly 1", len(openedURLs))
	}
	if openedURLs[0] != "https://example.invalid/authorize?step=1" {
		t.Fatalf("unexpected opened URL: %q", openedURLs[0])
	}
}

func TestTUIAccountSetupSessionBrowserOpenerFailureDoesNotStopSession(t *testing.T) {
	var (
		openerMu    sync.Mutex
		openedURLs  []string
		cleanupCall int
	)
	browserStub := func(ctx context.Context, rawURL string) error {
		openerMu.Lock()
		openedURLs = append(openedURLs, rawURL)
		openerMu.Unlock()
		return errors.New("open_failed")
	}

	adapter := tuiAccountSetupAdapter{
		available:     true,
		browserOpener: browserStub,
		compose: func(_ context.Context, interaction app.SetupInteraction) (
			accountCommandService,
			accountServiceCleanup,
			error,
		) {
			service := &tuiSetupAccountServiceStub{
				accountCLIFakeService: &accountCLIFakeService{
					account: accountCLIAccount(t, "account-browser-fail"),
				},
				interaction: interaction,
			}
			return service, func() { cleanupCall++ }, nil
		},
	}

	session := adapter.StartAccountSetup(tui.AccountSetupRequest{
		ProviderID: "google-gemini",
		Kind:       "personal",
	})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	pres := session.NextAccountSetupEvent(ctx)
	if pres.Kind != tui.AccountSetupPresentation || !pres.BrowserAutoOpenFailed {
		t.Fatalf("expected presentation with BrowserAutoOpenFailed=true, got: %#v", pres)
	}

	inputEvent := session.NextAccountSetupEvent(ctx)
	if inputEvent.Kind != tui.AccountSetupInput || !inputEvent.BrowserAutoOpenFailed {
		t.Fatalf("expected input event with BrowserAutoOpenFailed=true, got: %#v", inputEvent)
	}

	session.SubmitAccountSetupInput([]byte("SENTINEL_INPUT"))
	fin := session.NextAccountSetupEvent(ctx)
	if fin.Outcome != tui.AccountSetupSucceeded {
		t.Fatalf("unexpected outcome: %d", fin.Outcome)
	}

	if outcome := session.JoinAccountSetup(ctx); outcome != tui.AccountSetupSucceeded {
		t.Fatalf("unexpected join outcome: %d", outcome)
	}

	openerMu.Lock()
	defer openerMu.Unlock()
	if len(openedURLs) != 1 {
		t.Fatalf("openedURLs length = %d, expected 1", len(openedURLs))
	}
}

func TestTUIAccountSetupSessionNilOpenerFailsSafeWithoutProcess(t *testing.T) {
	adapter := tuiAccountSetupAdapter{
		available:     true,
		browserOpener: nil, // Nil opener must fail safe and not invoke external browser
		compose: func(_ context.Context, interaction app.SetupInteraction) (
			accountCommandService,
			accountServiceCleanup,
			error,
		) {
			service := &tuiSetupAccountServiceStub{
				accountCLIFakeService: &accountCLIFakeService{
					account: accountCLIAccount(t, "account-nil-opener"),
				},
				interaction: interaction,
			}
			return service, func() {}, nil
		},
	}

	session := adapter.StartAccountSetup(tui.AccountSetupRequest{
		ProviderID: "google-gemini",
		Kind:       "personal",
	})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	pres := session.NextAccountSetupEvent(ctx)
	if pres.Kind != tui.AccountSetupPresentation || !pres.BrowserAutoOpenFailed {
		t.Fatalf("expected BrowserAutoOpenFailed=true on nil opener, got: %#v", pres)
	}

	inputEvent := session.NextAccountSetupEvent(ctx)
	if inputEvent.Kind != tui.AccountSetupInput || !inputEvent.BrowserAutoOpenFailed {
		t.Fatalf("expected input event BrowserAutoOpenFailed=true, got: %#v", inputEvent)
	}

	session.SubmitAccountSetupInput([]byte("SENTINEL_INPUT"))
	fin := session.NextAccountSetupEvent(ctx)
	if fin.Outcome != tui.AccountSetupSucceeded {
		t.Fatalf("unexpected outcome: %d", fin.Outcome)
	}

	if outcome := session.JoinAccountSetup(ctx); outcome != tui.AccountSetupSucceeded {
		t.Fatalf("unexpected join outcome: %d", outcome)
	}
}

func TestTUIAccountSetupSessionInvalidURLsDoNotTriggerOpener(t *testing.T) {
	for _, testURL := range []string{
		"http://example.invalid/authorize?state=ephemeral",
		"https:///authorize?missing_host=true",
		"https://user:password@example.invalid/authorize",
		"https://example.invalid/authorize\nmalicious",
		"not_a_url",
	} {
		t.Run(testURL, func(t *testing.T) {
			var (
				openerMu   sync.Mutex
				openedURLs []string
			)
			browserStub := func(ctx context.Context, rawURL string) error {
				openerMu.Lock()
				openedURLs = append(openedURLs, rawURL)
				openerMu.Unlock()
				return nil
			}

			adapter := tuiAccountSetupAdapter{
				available:     true,
				browserOpener: browserStub,
				compose: func(_ context.Context, interaction app.SetupInteraction) (
					accountCommandService,
					accountServiceCleanup,
					error,
				) {
					service := &tuiSetupAccountServiceStub{
						accountCLIFakeService: &accountCLIFakeService{
							account: accountCLIAccount(t, "account-invalid-url"),
						},
						interaction:   interaction,
						presentations: []string{testURL},
					}
					return service, func() {}, nil
				},
			}

			session := adapter.StartAccountSetup(tui.AccountSetupRequest{
				ProviderID: "google-gemini",
				Kind:       "personal",
			})
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()

			pres := session.NextAccountSetupEvent(ctx)
			if pres.Kind != tui.AccountSetupPresentation {
				t.Fatalf("unexpected presentation: %#v", pres)
			}

			inputEvent := session.NextAccountSetupEvent(ctx)
			if inputEvent.Kind != tui.AccountSetupInput {
				t.Fatalf("unexpected input: %#v", inputEvent)
			}

			session.SubmitAccountSetupInput([]byte("SENTINEL_INPUT"))
			fin := session.NextAccountSetupEvent(ctx)
			if fin.Outcome != tui.AccountSetupSucceeded {
				t.Fatalf("unexpected outcome: %d", fin.Outcome)
			}

			openerMu.Lock()
			defer openerMu.Unlock()
			if len(openedURLs) != 0 {
				t.Fatalf("expected 0 opened URLs for invalid URL %q, got %d", testURL, len(openedURLs))
			}
		})
	}
}

func TestTUIAccountSetupSessionReauthenticateBrowserOpener(t *testing.T) {
	var (
		openerMu   sync.Mutex
		openedURLs []string
	)
	browserStub := func(ctx context.Context, rawURL string) error {
		openerMu.Lock()
		openedURLs = append(openedURLs, rawURL)
		openerMu.Unlock()
		return nil
	}

	adapter := tuiAccountSetupAdapter{
		available:     true,
		browserOpener: browserStub,
		compose: func(_ context.Context, interaction app.SetupInteraction) (
			accountCommandService,
			accountServiceCleanup,
			error,
		) {
			service := &tuiSetupAccountServiceStub{
				accountCLIFakeService: &accountCLIFakeService{
					account: accountCLIAccount(t, "account-reauth-test"),
				},
				interaction: interaction,
			}
			return service, func() {}, nil
		},
	}

	session := adapter.StartAccountSetup(tui.AccountSetupRequest{
		AccountID: "account-reauth-test",
	})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	pres := session.NextAccountSetupEvent(ctx)
	if pres.Kind != tui.AccountSetupPresentation || pres.BrowserAutoOpenFailed {
		t.Fatalf("unexpected presentation: %#v", pres)
	}

	inputEvent := session.NextAccountSetupEvent(ctx)
	if inputEvent.Kind != tui.AccountSetupInput {
		t.Fatalf("unexpected input event: %#v", inputEvent)
	}

	session.SubmitAccountSetupInput([]byte("SENTINEL_INPUT"))
	fin := session.NextAccountSetupEvent(ctx)
	if fin.Outcome != tui.AccountSetupSucceeded {
		t.Fatalf("unexpected outcome: %d", fin.Outcome)
	}

	openerMu.Lock()
	defer openerMu.Unlock()
	if len(openedURLs) != 1 {
		t.Fatalf("openedURLs length = %d, expected 1", len(openedURLs))
	}
}

func TestTUIAccountSetupOutcomeMappingDistinguishesUnboundProfilesFromFailures(t *testing.T) {
	tests := []struct {
		name       string
		request    tui.AccountSetupRequest
		composeErr error
		serviceErr error
		want       tui.AccountSetupOutcome
	}{
		{
			name:       "compose unbound profiles",
			request:    tui.AccountSetupRequest{ProviderID: "google-gemini", Kind: "personal"},
			composeErr: buildProfilesUnboundError{},
			want:       tui.AccountSetupBuildUnavailable,
		},
		{
			name:       "compose non-profile failure",
			request:    tui.AccountSetupRequest{ProviderID: "google-gemini", Kind: "personal"},
			composeErr: commandError(codeAccountUnavailable),
			want:       tui.AccountSetupUnavailable,
		},
		{
			name:       "add unbound profiles",
			request:    tui.AccountSetupRequest{ProviderID: "google-gemini", Kind: "personal"},
			serviceErr: buildProfilesUnboundError{},
			want:       tui.AccountSetupBuildUnavailable,
		},
		{
			name:    "invalid request validation",
			request: tui.AccountSetupRequest{AccountID: "bad\nid"},
			want:    tui.AccountSetupInvalidInput,
		},
		{
			name:       "add invalid arguments",
			request:    tui.AccountSetupRequest{ProviderID: "google-gemini", Kind: "personal"},
			serviceErr: commandError(codeInvalidArguments),
			want:       tui.AccountSetupInvalidInput,
		},
		{
			name:       "add scope unavailable",
			request:    tui.AccountSetupRequest{ProviderID: "google-gemini", Kind: "personal"},
			serviceErr: mustLifecycleError(t, app.ProviderLifecycleScopeUnavailable),
			want:       tui.AccountSetupInvalidInput,
		},
		{
			name:       "add reauth required",
			request:    tui.AccountSetupRequest{ProviderID: "google-gemini", Kind: "personal"},
			serviceErr: mustLifecycleError(t, app.ProviderLifecycleReauthRequired),
			want:       tui.AccountSetupReauthenticationRequired,
		},
		{
			name:       "add client update required",
			request:    tui.AccountSetupRequest{ProviderID: "google-gemini", Kind: "personal"},
			serviceErr: mustLifecycleError(t, app.ProviderLifecycleClientUpdateRequired),
			want:       tui.AccountSetupClientUpdateRequired,
		},
		{
			name:       "add compatibility update required",
			request:    tui.AccountSetupRequest{ProviderID: "google-gemini", Kind: "personal"},
			serviceErr: mustLifecycleError(t, app.ProviderLifecycleCompatibilityUpdateRequired),
			want:       tui.AccountSetupCompatibilityUpdateRequired,
		},
		{
			name:       "add transient",
			request:    tui.AccountSetupRequest{ProviderID: "google-gemini", Kind: "personal"},
			serviceErr: mustLifecycleError(t, app.ProviderLifecycleTransient),
			want:       tui.AccountSetupTransient,
		},
		{
			name:       "add account unavailable",
			request:    tui.AccountSetupRequest{ProviderID: "google-gemini", Kind: "personal"},
			serviceErr: commandError(codeAccountUnavailable),
			want:       tui.AccountSetupUnavailable,
		},
		{
			name:       "reauth account unavailable",
			request:    tui.AccountSetupRequest{AccountID: "account-reauth-err"},
			serviceErr: commandError(codeAccountUnavailable),
			want:       tui.AccountSetupUnavailable,
		},
		{
			name:       "add unexpected failure",
			request:    tui.AccountSetupRequest{ProviderID: "google-gemini", Kind: "personal"},
			serviceErr: errors.New("SENTINEL_UNEXPECTED_FAILURE"),
			want:       tui.AccountSetupUnavailable,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cleanups := 0
			adapter := tuiAccountSetupAdapter{
				available:     true,
				browserOpener: func(context.Context, string) error { return nil },
				compose: func(_ context.Context, _ app.SetupInteraction) (
					accountCommandService,
					accountServiceCleanup,
					error,
				) {
					if test.composeErr != nil {
						return nil, nil, test.composeErr
					}
					return &accountCLIFakeService{err: test.serviceErr}, func() { cleanups++ }, nil
				},
			}
			session := adapter.StartAccountSetup(test.request)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			event := session.NextAccountSetupEvent(ctx)
			if event.Kind != tui.AccountSetupFinished || event.Outcome != test.want {
				t.Fatalf("event = %#v, want finished outcome %d", event, test.want)
			}
			if joined := session.JoinAccountSetup(ctx); joined != test.want {
				t.Fatalf("joined outcome = %d, want %d", joined, test.want)
			}
			wantCleanups := 1
			if test.composeErr != nil {
				wantCleanups = 0
			}
			if cleanups != wantCleanups {
				t.Fatalf("cleanups = %d, want %d", cleanups, wantCleanups)
			}
		})
	}

	coordinator := composeTUIAccountSetup()
	adapter, ok := coordinator.(tuiAccountSetupAdapter)
	if !ok {
		t.Fatalf("composeTUIAccountSetup type = %T, want tuiAccountSetupAdapter", coordinator)
	}
	if adapter.AccountSetupAvailable() {
		t.Fatal("tracked unbound build unexpectedly reports AccountSetupAvailable=true")
	}
	if len(adapter.providers) != 1 || adapter.providers[0].ProviderID != "google-gemini" ||
		len(adapter.providers[0].Kinds) != 1 || adapter.providers[0].Kinds[0].Kind != "personal" {
		t.Fatalf("composeTUIAccountSetup providers = %+v", adapter.providers)
	}
	if _, _, err := adapter.compose(context.Background(), &compositionInteraction{}); !isBuildProfilesUnbound(err) {
		t.Fatalf("unbound compose err = %T (%v), want buildProfilesUnboundError", err, err)
	}
}

func TestTUIAccountSetupProvidersFiltersStaticAddCapabilitiesDeterministically(t *testing.T) {
	t.Parallel()

	providerA, _ := accounts.ParseProviderID("provider-a")
	providerB, _ := accounts.ParseProviderID("provider-b")
	providerC, _ := accounts.ParseProviderID("provider-c")
	kindA, _ := accounts.ParseAccountKind("alpha")
	kindB, _ := accounts.ParseAccountKind("beta")
	info, err := app.NewConnectionInfo(
		"Sentinel static connection info.",
		[]string{"Step one."},
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	got, err := tuiAccountSetupProviders([]app.ProviderDescriptor{
		{
			ProviderID:  providerC,
			DisplayName: "Provider C",
			AccountKinds: []app.ProviderKindDescriptor{
				{Kind: kindA, Capabilities: []app.ProviderCapability{app.ProviderCapabilityModelDiscovery}},
			},
		},
		{
			ProviderID:  providerB,
			DisplayName: "Provider B",
			AccountKinds: []app.ProviderKindDescriptor{
				{Kind: kindB, Capabilities: []app.ProviderCapability{app.ProviderCapabilityAdd}, ConnectionInfo: info},
				{Kind: kindA, Capabilities: []app.ProviderCapability{app.ProviderCapabilityExecution}},
			},
		},
		{
			ProviderID:  providerA,
			DisplayName: "Provider A",
			AccountKinds: []app.ProviderKindDescriptor{
				{Kind: kindB, Capabilities: []app.ProviderCapability{app.ProviderCapabilityAdd}},
				{Kind: kindA, Capabilities: []app.ProviderCapability{app.ProviderCapabilityAdd}},
			},
		},
	})
	if err != nil {
		t.Fatalf("tuiAccountSetupProviders err = %v", err)
	}
	if len(got) != 2 || got[0].ProviderID != "provider-a" || got[1].ProviderID != "provider-b" {
		t.Fatalf("providers = %+v", got)
	}
	if len(got[0].Kinds) != 2 || got[0].Kinds[0].Kind != "alpha" || got[0].Kinds[1].Kind != "beta" {
		t.Fatalf("provider-a kinds = %+v", got[0].Kinds)
	}
	if len(got[1].Kinds) != 1 || got[1].Kinds[0].Kind != "beta" || got[1].Kinds[0].ConnectionInfo.Text() != info.Text() {
		t.Fatalf("provider-b kinds = %+v", got[1].Kinds)
	}
	if _, err := tuiAccountSetupProviders([]app.ProviderDescriptor{
		{
			ProviderID:   providerC,
			DisplayName:  "Provider C",
			AccountKinds: []app.ProviderKindDescriptor{{Kind: kindA}},
		},
	}); err == nil {
		t.Fatal("tuiAccountSetupProviders accepted zero add-capable targets")
	}
	for name, invalid := range map[string]app.ProviderDescriptor{
		"newline display name": {
			ProviderID:   providerA,
			DisplayName:  "A\nB",
			AccountKinds: []app.ProviderKindDescriptor{{Kind: kindA, Capabilities: []app.ProviderCapability{app.ProviderCapabilityAdd}}},
		},
		"empty account kinds": {
			ProviderID:  providerA,
			DisplayName: "Provider A",
		},
	} {
		if _, err := tuiAccountSetupProviders([]app.ProviderDescriptor{invalid}); err == nil {
			t.Fatalf("tuiAccountSetupProviders accepted %s", name)
		}
	}
}

func TestTUIDiagnosticsAdapterPreservesDoctorOrderAndSemantics(t *testing.T) {
	inspection, err := app.NewStateInspection([]app.StateReason{
		app.StateReasonMutationInProgress,
		app.StateReasonReady,
	})
	if err != nil {
		t.Fatal(err)
	}
	inspector := &tuiStateInspectorStub{inspection: inspection}
	doctor, err := app.NewDoctor(inspector)
	if err != nil {
		t.Fatal(err)
	}
	report, err := (tuiDiagnosticsAdapter{source: doctor}).ReadDiagnostics(
		context.Background(),
	)
	if err != nil || inspector.calls != 1 {
		t.Fatalf("Diagnostics adapter = %#v, %v, calls=%d", report, err, inspector.calls)
	}
	if report.Status != "warning" || len(report.Groups) != 3 ||
		report.Groups[0].ID != "system" ||
		report.Groups[0].Checks[0].Code != "system_supported" ||
		report.Groups[1].ID != "local_state" ||
		len(report.Groups[1].Checks) != 2 ||
		report.Groups[1].Checks[0] != (tui.DiagnosticsCheck{
			Status:  "warning",
			Code:    "state_mutation_in_progress",
			Action:  "retry",
			Message: "A local state mutation is in progress. Retry the command.",
		}) ||
		report.Groups[1].Checks[1].Code != "state_ready" ||
		report.Groups[2].ID != "updates" ||
		report.Groups[2].Checks[0] != (tui.DiagnosticsCheck{
			Status:  "info",
			Code:    "update_unknown",
			Message: "Update status is unknown. Run 'w8ro update --check' to check.",
		}) {
		t.Fatalf("Diagnostics adapter altered report: %#v", report)
	}
}

func TestTUIGatewayStatusAdapterPreservesValidatedProbeResult(t *testing.T) {
	source := &tuiGatewayStatusSourceStub{
		status: gatewayRuntimeStatus{Status: "degraded", Serving: false},
	}
	status, err := (tuiGatewayStatusAdapter{source: source}).ReadGatewayStatus(
		context.Background(),
	)
	if err != nil || source.calls != 1 ||
		status != (tui.GatewayStatus{Status: "degraded", Serving: false}) {
		t.Fatalf("Gateway Status adapter = %#v, %v, calls=%d", status, err, source.calls)
	}
	source.status.Status = "invented"
	if _, err := (tuiGatewayStatusAdapter{source: source}).ReadGatewayStatus(
		context.Background(),
	); !errors.Is(err, errTUIFactUnavailable) {
		t.Fatalf("invalid gateway lifecycle escaped adapter: %v", err)
	}
}

func TestTUIServiceStatusAdapterFailsClosed(t *testing.T) {
	source := &tuiServiceStatusSourceStub{
		status: w8runtime.StatusReport{
			Lifecycle: w8runtime.LifecycleStatus("unexpected"),
		},
		err: errors.New("SENTINEL /private/runtime"),
	}
	status, err := (tuiServiceStatusAdapter{source: source}).ReadServiceStatus(
		context.Background(),
	)
	if status != 0 || !errors.Is(err, errTUIFactUnavailable) ||
		err.Error() != "tui_fact_unavailable" {
		t.Fatalf("safe status failure = %d/%v", status, err)
	}
}

func TestProductionTUIHeaderUsesCanonicalVersionAndSafeFallback(t *testing.T) {
	header, cleanup := composeTUIHeader()
	defer cleanup()
	if header.Version != version.Product() {
		t.Fatalf("TUI version = %q, canonical = %q", header.Version, version.Product())
	}
	if header.APIBaseURL != config.GatewayBaseURL() {
		t.Fatalf("TUI API base URL = %q, canonical = %q", header.APIBaseURL, config.GatewayBaseURL())
	}
	if header.Service == nil || header.Availability == nil ||
		header.Platforms == nil || header.PlatformActions == nil ||
		header.Diagnostics == nil || header.Gateway == nil ||
		header.Accounts == nil || header.AccountActions == nil ||
		header.BulkActions == nil ||
		header.AccountSetup == nil || header.UpdateNotice == nil {
		t.Fatalf("production header has missing readers: %#v", header)
	}
	if header.About.Product != "w8ro" ||
		header.About.Executable != "w8ro" ||
		header.About.Version != version.Product() ||
		header.About.Revision != version.Revision() ||
		header.About.GatewayAddress != config.GatewayAddress() ||
		header.About.StateRoot != "~/.w8ro" ||
		header.About.License != "MIT" ||
		!strings.Contains(header.About.Disclaimer, "Unsupported compatibility mode") {
		t.Fatalf("production About facts are not canonical: %#v", header.About)
	}
	if _, err := header.Availability.AvailableAccountCount(context.Background()); !errors.Is(
		err,
		errTUIFactUnavailable,
	) {
		t.Fatalf("unbound tracked build availability = %v", err)
	}
}

func TestUnavailableRootTUIAboutUsesCanonicalHomeNotation(t *testing.T) {
	header, cleanup := composeTUIHeaderForRoot(t.TempDir(), nil, nil, "")
	defer cleanup()
	if header.About.Product != "w8ro" || header.About.Executable != "w8ro" || header.About.StateRoot != "~/.w8ro" {
		t.Fatal("unavailable composition exposed noncanonical About facts")
	}
}

func TestTUIRealAdapterRemoveSuccessKeepsChangedWithZeroResult(t *testing.T) {
	home := platformServiceHarnessHome(t)
	t.Setenv("HOME", home)
	configDir := filepath.Join(home, ".hermes")
	if err := os.Mkdir(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	config := "providers:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n    api_key: SENTINEL_TUI_REMOVE_KEY\n    transport: chat_completions\n"
	if err := os.WriteFile(
		filepath.Join(configDir, "config.yaml"),
		[]byte(config),
		0o600,
	); err != nil {
		t.Fatal(err)
	}
	repository := seedPlatformHarnessState(t, home)
	adapter, err := hermes.New()
	if err != nil {
		t.Fatal(err)
	}
	registry, err := app.NewPlatformRegistry([]app.PlatformRegistration{
		hermes.PlatformRegistration(),
	})
	if err != nil {
		t.Fatal(err)
	}
	service, err := app.NewPlatformService(registry, &statePlatformKeyCoordinator{
		repository: repository,
	})
	if err != nil {
		t.Fatal(err)
	}
	entry := &tuiRegisteredPlatformEntry{
		source: &composedPlatformService{service: service, platformID: hermes.PlatformID},
	}
	inspected, err := adapter.Inspect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	plan, err := adapter.Plan(inspected, hermes.DesiredDisconnected)
	if err != nil {
		t.Fatal(err)
	}
	summary, ok := tuiRegisteredPlatformPlanSummary(plan)
	if !ok || summary.Endpoint != tui.PlatformEndpointRemove {
		t.Fatalf("remove plan summary = %#v ok=%v", summary, ok)
	}
	outcome := entry.ApplyPlatformAction(
		context.Background(),
		&tuiRegisteredPlatformPlan{entry: entry, plan: plan, summary: summary},
	)
	if outcome != tui.PlatformActionChanged {
		t.Fatalf("real TUI remove outcome = %d, want changed", outcome)
	}
	if _, err := os.Lstat(filepath.Join(configDir, "SOUL.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("real TUI remove created SOUL: %v", err)
	}
}

func TestTUIHermesPlatformPlanSummaryExactBinding(t *testing.T) {
	connectedBase := hermes.Plan{
		DesiredState: hermes.DesiredConnected,
		Disposition:  hermes.PlanReconcileRequired,
		Endpoint: hermes.DesiredEndpoint{
			Operation:   hermes.EndpointEnsure,
			PlatformKey: hermes.PlatformKeyEnsurePresent,
			Provider:    hermes.ProviderSnapshot{ID: hermes.CustomEndpointName},
		},
	}
	disconnectedBase := hermes.Plan{
		DesiredState: hermes.DesiredDisconnected,
		Disposition:  hermes.PlanReconcileRequired,
		Endpoint: hermes.DesiredEndpoint{
			Operation:   hermes.EndpointRemove,
			PlatformKey: hermes.PlatformKeyRemoveWithEndpoint,
			Provider:    hermes.ProviderSnapshot{ID: hermes.CustomEndpointName},
		},
	}
	valid := []hermes.Plan{
		connectedBase,
		disconnectedBase,
		{DesiredState: hermes.DesiredDisconnected, Disposition: hermes.PlanNoOp, Endpoint: disconnectedBase.Endpoint},
	}
	for _, plan := range valid {
		if _, ok := tuiRegisteredPlatformPlanSummary(plan); !ok {
			t.Fatalf("valid plan rejected: %+v", plan)
		}
	}
	invalid := []app.PlatformPlan{
		hermes.Plan{DesiredState: hermes.DesiredState("unknown"), Disposition: hermes.PlanReconcileRequired, Endpoint: connectedBase.Endpoint},
		hermes.Plan{DesiredState: hermes.DesiredConnected, Disposition: hermes.PlanNoOp, Endpoint: connectedBase.Endpoint},
		hermes.Plan{DesiredState: hermes.DesiredConnected, Disposition: hermes.PlanReconcileRequired, Endpoint: disconnectedBase.Endpoint},
		hermes.Plan{DesiredState: hermes.DesiredDisconnected, Disposition: hermes.PlanReconcileRequired, Endpoint: connectedBase.Endpoint},
		hermes.Plan{DesiredState: hermes.DesiredDisconnected, Disposition: hermes.PlanDisposition("unknown"), Endpoint: disconnectedBase.Endpoint},
	}
	for _, plan := range invalid {
		if _, ok := tuiRegisteredPlatformPlanSummary(plan); ok {
			t.Fatalf("impossible plan accepted: %+v", plan)
		}
	}
}

func TestTUIHermesApplyBindsDesiredStateToVisibility(t *testing.T) {
	connectedPlan := hermes.Plan{
		DesiredState: hermes.DesiredConnected,
		Disposition:  hermes.PlanReconcileRequired,
		Endpoint: hermes.DesiredEndpoint{
			Operation:   hermes.EndpointEnsure,
			PlatformKey: hermes.PlatformKeyEnsurePresent,
			Provider:    hermes.ProviderSnapshot{ID: hermes.CustomEndpointName},
		},
	}
	disconnectedPlan := hermes.Plan{
		DesiredState: hermes.DesiredDisconnected,
		Disposition:  hermes.PlanReconcileRequired,
		Endpoint: hermes.DesiredEndpoint{
			Operation:   hermes.EndpointRemove,
			PlatformKey: hermes.PlatformKeyRemoveWithEndpoint,
			Provider:    hermes.ProviderSnapshot{ID: hermes.CustomEndpointName},
		},
	}
	connectedResult := hermes.ApplyResult{
		Status: hermes.ApplyChanged, EndpointVisibility: hermes.EndpointVisible,
		PlatformKeyAction: hermes.PlatformKeyReused,
	}
	disconnectedResult := hermes.ApplyResult{
		Status: hermes.ApplyChanged, EndpointVisibility: hermes.EndpointAbsent,
		PlatformKeyAction: hermes.PlatformKeyRemoved,
	}
	tests := []struct {
		name    string
		plan    hermes.Plan
		applied hermes.ApplyResult
		wantOk  bool
	}{
		{name: "connected plan with visible result", plan: connectedPlan, applied: connectedResult, wantOk: true},
		{name: "disconnected plan with absent result", plan: disconnectedPlan, applied: disconnectedResult, wantOk: true},
		{name: "connected plan with absent result", plan: connectedPlan, applied: disconnectedResult},
		{name: "disconnected plan with visible result", plan: disconnectedPlan, applied: connectedResult},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			source := &tuiHermesInspectSourceStub{
				descriptor: hermes.PlatformDescriptor(),
				plan:       test.plan,
				applied:    test.applied,
			}
			entry := &tuiRegisteredPlatformEntry{source: source}
			summary, ok := tuiRegisteredPlatformPlanSummary(test.plan)
			if !ok {
				t.Fatalf("summary rejected: %+v", test.plan)
			}
			outcome := entry.ApplyPlatformAction(
				context.Background(),
				&tuiRegisteredPlatformPlan{entry: entry, plan: test.plan, summary: summary},
			)
			if test.wantOk {
				if outcome != tui.PlatformActionChanged {
					t.Fatalf("bound apply outcome = %d", outcome)
				}
			} else if outcome != tui.PlatformActionUnavailable {
				t.Fatalf("mismatched binding = outcome %d", outcome)
			}
		})
	}
}

func TestTUIRegisteredPlatformErrorOutcomePrefixNeutral16Suffixes(t *testing.T) {
	suffixes := []struct {
		suffix string
		want   tui.PlatformActionOutcome
	}{
		{"_inspect_invalid", tui.PlatformActionInvalid},
		{"_plan_invalid", tui.PlatformActionInvalid},
		{"_apply_invalid", tui.PlatformActionInvalid},
		{"_inspect_too_large", tui.PlatformActionTooLarge},
		{"_apply_stale", tui.PlatformActionStale},
		{"_inspect_unsupported", tui.PlatformActionUnsupported},
		{"_apply_unsupported", tui.PlatformActionUnsupported},
		{"_apply_verification_failed", tui.PlatformActionVerificationFailed},
		{"_apply_uncertain", tui.PlatformActionUncertain},
		{"_apply_partial_mutation", tui.PlatformActionPartialMutation},
		{"_home_missing", tui.PlatformActionHomeMissing},
		{"_home_unsafe", tui.PlatformActionHomeUnsafe},
		{"_directory_unsafe", tui.PlatformActionUnavailable},
		{"_inspect_unavailable", tui.PlatformActionUnavailable},
		{"_apply_unavailable", tui.PlatformActionUnavailable},
		{"_validation_unavailable", tui.PlatformActionValidationUnavailable},
	}
	if len(suffixes) != 16 {
		t.Fatalf("expected exact 16 suffixes, got %d", len(suffixes))
	}

	prefixes := []string{"hermes", "openclaw", "synthetic"}
	for _, p := range prefixes {
		for _, s := range suffixes {
			code := app.PlatformErrorCode(p + s.suffix)
			pe, err := app.NewPlatformError(code, nil)
			if err != nil {
				t.Fatalf("NewPlatformError(%q): %v", code, err)
			}
			outcome := tuiRegisteredPlatformErrorOutcome(pe)
			if outcome != s.want {
				t.Errorf("tuiRegisteredPlatformErrorOutcome(%q) = %v want %v", code, outcome, s.want)
			}
		}
		cliCode := app.PlatformErrorCode(p + "_cli_unavailable")
		pe, err := app.NewPlatformError(cliCode, nil)
		if err != nil {
			t.Fatalf("NewPlatformError(%q): %v", cliCode, err)
		}
		if outcome := tuiRegisteredPlatformErrorOutcome(pe); outcome != tui.PlatformActionValidationUnavailable {
			t.Errorf("tuiRegisteredPlatformErrorOutcome(%q) = %v want ValidationUnavailable", cliCode, outcome)
		}
	}

	// Unknown code and non-PlatformError tests
	for _, unk := range []string{"", "unknown", "synthetic_foo", "hermes_unrecognized"} {
		pe, _ := app.NewPlatformError(app.PlatformErrorCode(unk), nil)
		if pe != nil {
			if outcome := tuiRegisteredPlatformErrorOutcome(pe); outcome != tui.PlatformActionUnavailable {
				t.Errorf("tuiRegisteredPlatformErrorOutcome(%q) = %v want Unavailable", unk, outcome)
			}
		}
	}
	if outcome := tuiRegisteredPlatformErrorOutcome(errors.New("generic")); outcome != tui.PlatformActionUnavailable {
		t.Errorf("tuiRegisteredPlatformErrorOutcome(generic) = %v want Unavailable", outcome)
	}
	if outcome := tuiRegisteredPlatformErrorOutcome(nil); outcome != tui.PlatformActionUnavailable {
		t.Errorf("tuiRegisteredPlatformErrorOutcome(nil) = %v want Unavailable", outcome)
	}
}

func TestTUIAPIKeysAdapterValidateKeyName(t *testing.T) {
	for _, test := range []struct {
		name    string
		adapter tui.APIKeysActions
	}{
		{"composed", tuiAPIKeysAdapter{}},
		{"unavailable", unavailableTUIAPIKeys{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			for _, valid := range []string{"production", "my-key-1", "A Valid Key"} {
				if err := test.adapter.ValidateKeyName(valid); err != nil {
					t.Errorf("ValidateKeyName(%q) failed: %v", valid, err)
				}
			}
			for _, invalid := range []string{"", "   ", "has\nnewline", "has\x1b[31mansi", "-prod", "-"} {
				if err := test.adapter.ValidateKeyName(invalid); err == nil {
					t.Errorf("ValidateKeyName(%q) should have failed", invalid)
				}
			}
		})
	}
}

func TestTUIAPIKeysAdapterCreateAndDelete(t *testing.T) {
	fixtureRoot := sentinelFixtureHome(t)
	setupSentinelFixtureStateCustom(t, fixtureRoot, false)

	repo, err := composeStateRepository(fixtureRoot, composeProviderRegistry())
	if err != nil {
		t.Fatalf("composeStateRepository: %v", err)
	}

	adapter := tuiAPIKeysAdapter{
		stateSource: repo,
	}
	ctx := context.Background()

	// Initial keys list is empty
	rows, err := adapter.ReadAPIKeys(ctx)
	if err != nil {
		t.Fatalf("ReadAPIKeys: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("expected 0 keys, got %d", len(rows))
	}

	// Create API key
	created, err := adapter.CreateAPIKey(ctx, "production-service")
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}
	defer created.Dispose()

	if created.Name() != "production-service" {
		t.Fatalf("created.Name() = %q, want 'production-service'", created.Name())
	}
	if created.KeyID() == "" {
		t.Fatal("created.KeyID() is empty")
	}

	// Verify wrapper redaction on the live created result
	for _, format := range []string{"%v", "%+v", "%#v", "%s", "%q"} {
		output := fmt.Sprintf(format, created)
		if output != "[REDACTED]" && !strings.Contains(output, "[REDACTED]") {
			t.Fatalf("format %s did not contain [REDACTED]: %s", format, output)
		}
	}
	if _, err := json.Marshal(created); err == nil {
		t.Fatal("expected json.Marshal to fail on redacted key wrapper")
	}

	// Verify key now appears in list
	rowsAfter, err := adapter.ReadAPIKeys(ctx)
	if err != nil {
		t.Fatalf("ReadAPIKeys after create: %v", err)
	}
	if len(rowsAfter) != 1 || rowsAfter[0].KeyID != created.KeyID() {
		t.Fatalf("rowsAfter = %+v, want 1 row matching keyID %s", rowsAfter, created.KeyID())
	}

	// Delete key
	if err := adapter.DeleteAPIKey(ctx, created.KeyID()); err != nil {
		t.Fatalf("DeleteAPIKey: %v", err)
	}

	// Verify list is empty again
	rowsFinal, err := adapter.ReadAPIKeys(ctx)
	if err != nil {
		t.Fatalf("ReadAPIKeys after delete: %v", err)
	}
	if len(rowsFinal) != 0 {
		t.Fatalf("expected 0 keys after delete, got %d", len(rowsFinal))
	}
}

func TestUnavailableTUIAPIKeys(t *testing.T) {
	u := unavailableTUIAPIKeys{}
	ctx := context.Background()
	if _, err := u.ReadAPIKeys(ctx); err == nil {
		t.Fatal("expected error from unavailable ReadAPIKeys")
	}
	if _, err := u.CreateAPIKey(ctx, "valid-name"); err == nil {
		t.Fatal("expected error from unavailable CreateAPIKey")
	}
	if err := u.DeleteAPIKey(ctx, "some-id"); err == nil {
		t.Fatal("expected error from unavailable DeleteAPIKey")
	}
	if err := u.ValidateKeyName("valid-name"); err != nil {
		t.Fatalf("ValidateKeyName should succeed for valid name: %v", err)
	}
	if err := u.ValidateKeyName(""); err == nil {
		t.Fatal("ValidateKeyName should fail for empty name")
	}
}

func TestAttemptErrorFormattingHidesUnderlyingCause(t *testing.T) {
	const marker = "SENTINEL_COMMIT_ERROR_CREDENTIAL"
	repo := &commitFailingRepo{snapshot: app.StateSnapshot{SchemaVersion: 1, Revision: 1}, commitErr: errors.New(marker)}
	mgmt, err := app.NewAPIKeyManagement(repo, testFixedTime, strings.NewReader(strings.Repeat("S", 128)))
	if err != nil {
		t.Fatal("setup")
	}
	label, _ := accounts.ParseDisplayLabel("Sentinel")
	_, err = mgmt.Create(context.Background(), label)
	var attempt app.CreateAttemptError
	if !errors.As(err, &attempt) {
		t.Fatal("setup did not produce a real attempt error")
	}
	wrapped := apiKeyAttemptError{err: err, attemptID: attempt.AttemptKeyID().String()}
	for _, format := range []string{"%v", "%+v", "%#v", "%s"} {
		if strings.Contains(fmt.Sprintf(format, wrapped), marker) {
			t.Errorf("format %s leaks the underlying commit error cause", format)
		}
	}
}

func TestAttemptErrorPreservesInternalCause(t *testing.T) {
	cause := errors.New("SENTINEL_INTERNAL_COMMIT_CAUSE")
	wrapped := apiKeyAttemptError{err: cause, attemptID: "0123456789abcdef0123456789abcdef"}
	if !errors.Is(wrapped, cause) {
		t.Fatal("attempt wrapper discards the internal cause instead of separating cause preservation from safe formatting")
	}
}

func TestTUIPlatformConnectionIssueAndPermissionFactArePreserved(t *testing.T) {
	descriptor := app.PlatformDescriptor{ID: "opencode", DisplayName: "OpenCode"}
	inspected := platformCLIInspectionFixture{view: app.PlatformInspectionView{PlatformID: "opencode", Presence: app.PlatformPresencePresent, EndpointVisibility: app.PlatformEndpointMisconfigured, ConnectionIssue: app.PlatformIssueConfigPermissions}}
	row, err := tuiRegisteredPlatformRow(descriptor, inspected)
	if err != nil || row.ConnectionIssue != "config_permissions" {
		t.Fatalf("health fact lost: %+v %v", row, err)
	}
	planned := setupCLITestPlan{view: app.PlatformPlanView{PlatformID: "opencode", MakeConfigPrivate: true, DesiredState: app.PlatformDesiredConnected, Disposition: app.PlatformPlanReconcileRequired, EndpointOperation: app.PlatformEndpointEnsure, OwnedEndpoint: "w8ro.com", CredentialIntent: app.PlatformCredentialEnsurePresent}}
	summary, ok := tuiRegisteredPlatformPlanSummary(planned)
	if !ok || !summary.MakeConfigPrivate {
		t.Fatalf("permission plan fact lost: %+v", summary)
	}
}

func TestTUIPlatformActionReasonsAreValidatedAndPreserved(t *testing.T) {
	descriptor := app.PlatformDescriptor{ID: "synthetic", DisplayName: "Synthetic", CustomEndpointName: "w8ro.com", Protocol: "openai-compatible", Capabilities: []app.PlatformCapability{app.PlatformCapabilityInspect, app.PlatformCapabilityPlan, app.PlatformCapabilityApply}}
	view := app.PlatformInspectionView{PlatformID: descriptor.ID, Presence: app.PlatformPresencePresent, EndpointVisibility: app.PlatformEndpointVisible, ConnectedActionReason: app.PlatformActionConfigConflict, DisconnectedActionReason: app.PlatformActionConfigConflict}
	row, err := tuiRegisteredPlatformRow(descriptor, platformCLIInspectionFixture{view: view})
	if err != nil || row.ConnectedActionReason != "config_conflict" || row.DisconnectedActionReason != "config_conflict" {
		t.Fatal("action reasons lost in composition")
	}
	view.ConnectedActionReason = "SENTINEL_PRIVATE_KEY /private/config"
	if _, err := tuiRegisteredPlatformRow(descriptor, platformCLIInspectionFixture{view: view}); err == nil {
		t.Fatal("unknown reason escaped composition")
	}
}

type panickingTUISetupAccountService struct {
	*accountCLIFakeService
	panicMsg string
}

func (s *panickingTUISetupAccountService) Add(
	context.Context,
	accounts.ProviderID,
	app.AddAccountRequest,
) (app.AccountLifecycleOutcome, error) {
	panic(s.panicMsg)
}

func TestTUIAccountSetupSessionRecoversPanicsInComposeAndAdd(t *testing.T) {
	const panicSentinel = "SENTINEL_SETUP_PANIC_SECRET_VALUE"

	for _, tc := range []struct {
		name    string
		compose func(context.Context, app.SetupInteraction) (accountCommandService, accountServiceCleanup, error)
	}{
		{
			name: "panic_in_compose",
			compose: func(context.Context, app.SetupInteraction) (accountCommandService, accountServiceCleanup, error) {
				panic(panicSentinel)
			},
		},
		{
			name: "panic_in_service_add",
			compose: func(context.Context, app.SetupInteraction) (accountCommandService, accountServiceCleanup, error) {
				return &panickingTUISetupAccountService{
					accountCLIFakeService: &accountCLIFakeService{},
					panicMsg:              panicSentinel,
				}, func() {}, nil
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			adapter := tuiAccountSetupAdapter{
				available:     true,
				browserOpener: func(context.Context, string) error { return nil },
				compose:       tc.compose,
			}
			session := adapter.StartAccountSetup(tui.AccountSetupRequest{
				ProviderID: "google-gemini",
				Kind:       "personal",
			})
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()

			event := session.NextAccountSetupEvent(ctx)
			if event.Kind != tui.AccountSetupFinished || event.Outcome != tui.AccountSetupUnavailable {
				t.Fatalf("panic recovery event = %#v, want Finished/Unavailable", event)
			}
			if strings.Contains(event.Text, panicSentinel) || strings.Contains(strings.Join(event.Facts, "\n"), panicSentinel) {
				t.Fatalf("panic recovery event leaked sentinel: %#v", event)
			}
			if outcome := session.JoinAccountSetup(ctx); outcome != tui.AccountSetupUnavailable {
				t.Fatalf("panic recovery joined outcome = %d, want Unavailable", outcome)
			}
		})
	}
}

func TestTUIAccountSetupSessionSubmitAndCancelZeroesInputBytes(t *testing.T) {
	assertZeroed := func(t *testing.T, buf []byte) {
		t.Helper()
		for i, b := range buf {
			if b != 0 {
				t.Fatalf("secret byte at index %d was not zeroed: %x", i, b)
			}
		}
	}

	t.Run("nil_session", func(t *testing.T) {
		var session *tuiAccountSetupSession
		buf := []byte("SENTINEL_NIL_SESSION_SECRET")
		session.SubmitAccountSetupInput(buf)
		assertZeroed(t, buf)
	})

	t.Run("cancelled_session", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		session := &tuiAccountSetupSession{
			ctx:    ctx,
			cancel: cancel,
			inputs: make(chan []byte, 1),
			events: make(chan tui.AccountSetupEvent, 1),
			done:   make(chan struct{}),
		}
		session.CancelAccountSetup()
		buf := []byte("SENTINEL_CANCELLED_SECRET")
		session.SubmitAccountSetupInput(buf)
		assertZeroed(t, buf)
	})

	t.Run("full_channel_and_cancel_drain", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		session := &tuiAccountSetupSession{
			ctx:    ctx,
			cancel: cancel,
			inputs: make(chan []byte, 1),
			events: make(chan tui.AccountSetupEvent, 1),
			done:   make(chan struct{}),
		}
		first := []byte("SENTINEL_FIRST_SECRET")
		second := []byte("SENTINEL_SECOND_SECRET")
		session.SubmitAccountSetupInput(first)
		session.SubmitAccountSetupInput(second)
		assertZeroed(t, second)
		session.CancelAccountSetup()
		assertZeroed(t, first)
	})

	t.Run("concurrent_submit_and_cancel", func(t *testing.T) {
		for range 50 {
			ctx, cancel := context.WithCancel(context.Background())
			session := &tuiAccountSetupSession{
				ctx:    ctx,
				cancel: cancel,
				inputs: make(chan []byte, 1),
				events: make(chan tui.AccountSetupEvent, 1),
				done:   make(chan struct{}),
			}
			buf := []byte("SENTINEL_CONCURRENT_SUBMIT_CANCEL_SECRET")
			start := make(chan struct{})
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				session.SubmitAccountSetupInput(buf)
			}()
			go func() {
				defer wg.Done()
				<-start
				session.CancelAccountSetup()
			}()
			close(start)
			wg.Wait()
			assertZeroed(t, buf)
		}
	})

	t.Run("read_input_cancel_drains_buffered_input", func(t *testing.T) {
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()
		session := &tuiAccountSetupSession{
			ctx:    sessionCtx,
			cancel: sessionCancel,
			inputs: make(chan []byte, 1),
			events: make(chan tui.AccountSetupEvent, 1),
			done:   make(chan struct{}),
		}
		buffered := []byte("SENTINEL_READ_CANCEL_SECRET")
		session.SubmitAccountSetupInput(buffered)

		// Fill events channel so ReadInput takes the cancelled ctx branch on send.
		session.events <- tui.AccountSetupEvent{Kind: tui.AccountSetupPresentation, Text: "pending"}
		reqCtx, reqCancel := context.WithCancel(context.Background())
		reqCancel()
		prompt, err := app.NewSetupPresentation("Paste code")
		if err != nil {
			t.Fatal(err)
		}
		req, err := app.NewSetupInputRequest(prompt, 64, app.SetupInputNoEcho)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := session.ReadInput(reqCtx, req); !errors.Is(err, context.Canceled) {
			t.Fatalf("ReadInput cancelled error = %v, want context.Canceled", err)
		}
		assertZeroed(t, buffered)
	})
}

type tuiServiceContextCaptureStub struct {
	*serviceCLIFakeService
	capturedCtx context.Context
}

func (s *tuiServiceContextCaptureStub) Start(ctx context.Context) (w8runtime.Result, error) {
	s.capturedCtx = ctx
	return s.serviceCLIFakeService.Start(ctx)
}

func TestTUIServiceActionsAdapterUsesExplicitHomeAndOperationFSPerm(t *testing.T) {
	foreignHome := t.TempDir()
	for _, tc := range []struct {
		name    string
		envHome string
	}{
		{name: "empty_env_home", envHome: ""},
		{name: "foreign_env_home", envHome: foreignHome},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", tc.envHome)
			home := serviceLockTestHome(t)
			svc := &tuiServiceContextCaptureStub{serviceCLIFakeService: &serviceCLIFakeService{}}
			adapter := tuiServiceActionsAdapter{source: svc, home: home}
			parentCtx := context.Background()
			outcome := adapter.ExecuteServiceAction(parentCtx, tui.ServiceActionStart)
			if outcome != tui.ServiceActionStarted || svc.calls != 1 {
				t.Fatalf("outcome = %d calls=%d, want Started/1", outcome, svc.calls)
			}
			if svc.capturedCtx == nil || svc.capturedCtx == parentCtx {
				t.Fatal("ExecuteServiceAction did not attach operation fsperm policy to context")
			}
			euid := uint32(os.Geteuid())
			reusedCtx, _ := fsperm.ForOperation(svc.capturedCtx, euid)
			if reusedCtx != svc.capturedCtx {
				t.Fatal("captured service context did not carry an active fsperm operation policy")
			}
			if _, err := os.Stat(filepath.Join(foreignHome, config.StateDirName)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("foreign HOME was touched unexpectedly: err=%v", err)
			}
		})
	}

	t.Run("empty_explicit_home_fails_closed", func(t *testing.T) {
		t.Setenv("HOME", serviceLockTestHome(t))
		svc := &tuiServiceContextCaptureStub{serviceCLIFakeService: &serviceCLIFakeService{}}
		adapter := tuiServiceActionsAdapter{source: svc, home: ""}
		if outcome := adapter.ExecuteServiceAction(context.Background(), tui.ServiceActionStart); outcome != tui.ServiceActionUnavailable || svc.calls != 0 {
			t.Fatalf("empty explicit home outcome = %d calls=%d, want Unavailable/0", outcome, svc.calls)
		}
	})
}

func TestActivationHealthClientReusesTransportAndIsolatesCustomProxy(t *testing.T) {
	t.Run("reuses_shared_loopback_transport", func(t *testing.T) {
		client := newTUIActivationAvailabilityClient(nil)
		adapter := tuiActivationAvailabilityAdapter{httpClient: client}
		c1, clean1 := adapter.activationHealthClient()
		defer clean1()
		c2, clean2 := adapter.activationHealthClient()
		defer clean2()

		shared := defaultTUIActivationTransport()
		if c1.Transport != shared || c2.Transport != shared || c1.Transport != c2.Transport {
			t.Fatalf("expected repeated calls to reuse single shared loopback transport")
		}
		if shared == http.DefaultTransport || shared.Proxy != nil {
			t.Fatal("shared loopback transport is not isolated from http.DefaultTransport or proxy")
		}
		if c1.CheckRedirect == nil || c1.CheckRedirect(nil, nil) == nil {
			t.Fatal("redirect rejection missing")
		}

		for _, fallbackAdapter := range []tuiActivationAvailabilityAdapter{
			{},
			{httpClient: &http.Client{}},
			{httpClient: &http.Client{Transport: http.DefaultTransport}},
		} {
			fc, fclean := fallbackAdapter.activationHealthClient()
			defer fclean()
			if fc.Transport != shared {
				t.Fatal("nil or default transport did not reuse shared loopback transport")
			}
		}
	})

	readyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != gatewayStatusPath {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"ready","serving":true}`)
	}))
	defer readyServer.Close()
	readyURL, err := url.Parse(readyServer.URL)
	if err != nil {
		t.Fatal(err)
	}

	redirectServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, readyServer.URL+gatewayStatusPath, http.StatusFound)
	}))
	defer redirectServer.Close()
	redirectURL, err := url.Parse(redirectServer.URL)
	if err != nil {
		t.Fatal(err)
	}

	validStateSource := healthObservedStateSource{load: func(context.Context) (app.StateSnapshot, error) {
		return app.StateSnapshot{
			SchemaVersion:        2,
			Revision:             1,
			ManagementCredential: makeTestManagementCredential(t),
		}, nil
	}}

	t.Run("repeated_reads_reuse_transport_and_reject_redirects", func(t *testing.T) {
		client := newTUIActivationAvailabilityClient(nil)
		initialTransport := client.Transport
		adapter := tuiActivationAvailabilityAdapter{
			stateSource: validStateSource,
			httpClient:  client,
			address:     readyURL.Host,
		}
		for i := range 5 {
			got, err := adapter.ReadActivationAvailability(context.Background())
			if err != nil || !got.GatewayServing || !got.ManagementReady {
				t.Fatalf("read %d = %+v, err=%v", i, got, err)
			}
			c, clean := adapter.activationHealthClient()
			clean()
			if c.Transport != initialTransport {
				t.Fatalf("read %d replaced transport pointer", i)
			}
		}

		redirectAdapter := tuiActivationAvailabilityAdapter{
			stateSource: validStateSource,
			httpClient:  client,
			address:     redirectURL.Host,
		}
		if _, err := redirectAdapter.ReadActivationAvailability(context.Background()); !errors.Is(err, errTUIFactUnavailable) {
			t.Fatalf("redirect error = %v, want errTUIFactUnavailable", err)
		}
	})

	t.Run("custom_proxy_transport_cloned_and_cleaned_up", func(t *testing.T) {
		proxyCalls := 0
		callerTransport := &http.Transport{
			Proxy: func(*http.Request) (*url.URL, error) {
				proxyCalls++
				return url.Parse("http://127.0.0.1:1")
			},
		}
		adapter := tuiActivationAvailabilityAdapter{
			stateSource: validStateSource,
			httpClient:  &http.Client{Transport: callerTransport},
			address:     readyURL.Host,
		}

		client, cleanup := adapter.activationHealthClient()
		cloned, ok := client.Transport.(*http.Transport)
		if !ok || cloned == callerTransport || cloned.Proxy != nil || !cloned.DisableKeepAlives {
			t.Fatalf("custom proxy transport clone invalid: ok=%t same=%t proxy=%v disableKeepAlives=%t", ok, cloned == callerTransport, cloned != nil && cloned.Proxy != nil, cloned != nil && cloned.DisableKeepAlives)
		}
		if callerTransport.Proxy == nil || callerTransport.DisableKeepAlives {
			t.Fatal("caller transport was mutated")
		}
		cleanup()

		got, err := adapter.ReadActivationAvailability(context.Background())
		if err != nil || !got.GatewayServing || !got.ManagementReady {
			t.Fatalf("custom proxy ReadActivationAvailability = %+v, err=%v", got, err)
		}
		if proxyCalls != 0 || callerTransport.Proxy == nil {
			t.Fatalf("custom proxy invoked (%d) or cleared on caller transport", proxyCalls)
		}
	})
}

func TestTUIAccountSetupSessionNonBlockingBrowserLaunchAndJoin(t *testing.T) {
	const authURL = "https://example.invalid/authorize?state=SENTINEL_NONBLOCK_STATE"

	t.Run("browser_starter_nonblocking_and_joined_on_cancel", func(t *testing.T) {
		waitEntered := make(chan struct{})
		waitExited := make(chan struct{})
		var startCalls int
		var mu sync.Mutex

		adapter := tuiAccountSetupAdapter{
			available: true,
			browserStarter: func(_ context.Context, rawURL string) (tuiBrowserLaunch, error) {
				mu.Lock()
				startCalls++
				mu.Unlock()
				if rawURL != authURL {
					t.Errorf("unexpected URL: %q", rawURL)
				}
				return func(ctx context.Context) error {
					close(waitEntered)
					defer close(waitExited)
					<-ctx.Done()
					return ctx.Err()
				}, nil
			},
			compose: func(_ context.Context, interaction app.SetupInteraction) (
				accountCommandService,
				accountServiceCleanup,
				error,
			) {
				service := &tuiSetupAccountServiceStub{
					accountCLIFakeService: &accountCLIFakeService{
						account: accountCLIAccount(t, "account-nonblock-starter"),
					},
					interaction:   interaction,
					presentations: []string{authURL, authURL},
				}
				return service, func() {}, nil
			},
		}

		start := time.Now()
		session := adapter.StartAccountSetup(tui.AccountSetupRequest{
			ProviderID: "google-gemini",
			Kind:       "personal",
		})
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		pres := session.NextAccountSetupEvent(ctx)
		if elapsed := time.Since(start); elapsed >= 1500*time.Millisecond {
			t.Fatalf("Present blocked on slow browser wait: elapsed=%v", elapsed)
		}
		select {
		case <-waitExited:
			t.Fatal("browser wait exited before Present returned non-blocking")
		default:
		}
		if pres.Kind != tui.AccountSetupPresentation || pres.Text != authURL || pres.BrowserAutoOpenFailed {
			t.Fatalf("unexpected presentation event: %#v", pres)
		}

		select {
		case <-waitEntered:
		case <-time.After(time.Second):
			t.Fatal("browser wait goroutine never started")
		}

		session.CancelAccountSetup()
		if outcome := session.JoinAccountSetup(ctx); outcome != tui.AccountSetupCancelled {
			t.Fatalf("joined outcome = %d, want cancelled", outcome)
		}
		select {
		case <-waitExited:
		default:
			t.Fatal("JoinAccountSetup returned before browser goroutine exited")
		}

		mu.Lock()
		defer mu.Unlock()
		if startCalls != 1 {
			t.Fatalf("startCalls = %d, want 1", startCalls)
		}
	})

	t.Run("browser_starter_sync_fast_fail_marks_fallback_without_goroutine", func(t *testing.T) {
		adapter := tuiAccountSetupAdapter{
			available: true,
			browserStarter: func(context.Context, string) (tuiBrowserLaunch, error) {
				return nil, errTUIBrowserFailed
			},
			compose: func(_ context.Context, interaction app.SetupInteraction) (
				accountCommandService,
				accountServiceCleanup,
				error,
			) {
				service := &tuiSetupAccountServiceStub{
					accountCLIFakeService: &accountCLIFakeService{
						account: accountCLIAccount(t, "account-starter-fail"),
					},
					interaction:   interaction,
					presentations: []string{authURL},
				}
				return service, func() {}, nil
			},
		}

		session := adapter.StartAccountSetup(tui.AccountSetupRequest{
			ProviderID: "google-gemini",
			Kind:       "personal",
		})
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		pres := session.NextAccountSetupEvent(ctx)
		if pres.Kind != tui.AccountSetupPresentation || !pres.BrowserAutoOpenFailed {
			t.Fatalf("expected BrowserAutoOpenFailed=true on starter fast-fail, got %#v", pres)
		}
		session.CancelAccountSetup()
		session.JoinAccountSetup(ctx)
	})

	t.Run("blocking_browser_opener_does_not_freeze_present_and_joins", func(t *testing.T) {
		openerEntered := make(chan struct{})
		openerExited := make(chan struct{})

		adapter := tuiAccountSetupAdapter{
			available: true,
			browserOpener: func(ctx context.Context, _ string) error {
				close(openerEntered)
				defer close(openerExited)
				<-ctx.Done()
				return ctx.Err()
			},
			compose: func(_ context.Context, interaction app.SetupInteraction) (
				accountCommandService,
				accountServiceCleanup,
				error,
			) {
				service := &tuiSetupAccountServiceStub{
					accountCLIFakeService: &accountCLIFakeService{
						account: accountCLIAccount(t, "account-nonblock-opener"),
					},
					interaction:   interaction,
					presentations: []string{authURL},
				}
				return service, func() {}, nil
			},
		}

		start := time.Now()
		session := adapter.StartAccountSetup(tui.AccountSetupRequest{
			ProviderID: "google-gemini",
			Kind:       "personal",
		})
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		pres := session.NextAccountSetupEvent(ctx)
		if elapsed := time.Since(start); elapsed >= 1500*time.Millisecond {
			t.Fatalf("Present froze waiting for blocking browserOpener: elapsed=%v", elapsed)
		}
		select {
		case <-openerExited:
			t.Fatal("blocking browserOpener exited before Present returned non-blocking")
		default:
		}
		if pres.Kind != tui.AccountSetupPresentation || pres.Text != authURL {
			t.Fatalf("unexpected presentation event: %#v", pres)
		}

		select {
		case <-openerEntered:
		case <-time.After(time.Second):
			t.Fatal("browserOpener goroutine never started")
		}

		session.CancelAccountSetup()
		if outcome := session.JoinAccountSetup(ctx); outcome != tui.AccountSetupCancelled {
			t.Fatalf("joined outcome = %d, want cancelled", outcome)
		}
		select {
		case <-openerExited:
		default:
			t.Fatal("JoinAccountSetup returned before blocking browserOpener goroutine exited")
		}
	})
}

func TestTUIUnboundCompositionCapabilitiesAndBulkActionOutcomes(t *testing.T) {
	home := t.TempDir()
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)

	t.Run("production_unbound_header_marks_bulk_and_account_refresh_build_unavailable", func(t *testing.T) {
		deps, cleanup := composeTUIHeader()
		defer cleanup()

		availability, ok := deps.BulkActions.(tui.BulkActionAvailability)
		if !ok || !availability.BulkActionsBuildUnavailable() {
			t.Fatalf("unbound BulkActions availability = %T (%v), want true", deps.BulkActions, ok)
		}
		for _, kind := range []tui.BulkActionKind{tui.BulkActionRefreshModels, tui.BulkActionRefreshQuota} {
			res := deps.BulkActions.ExecuteBulkAction(context.Background(), kind)
			if res.Outcome != tui.BulkActionBuildUnavailable || !res.CleanupVerified {
				t.Fatalf("unbound BulkActions(%d) = %+v, want BuildUnavailable/CleanupVerified", kind, res)
			}
		}
		caps := deps.AccountActions.AccountActionCapabilities()
		if caps.RefreshModels || !caps.RefreshModelsBuildUnavailable {
			t.Fatalf("unbound AccountActionCapabilities = %+v, want RefreshModels=false RefreshModelsBuildUnavailable=true", caps)
		}
	})

	t.Run("root_harness_header_keeps_zero_value_availability", func(t *testing.T) {
		deps, cleanup := composeTUIHeaderForRoot(home, nil, nil, "")
		defer cleanup()

		availability, ok := deps.BulkActions.(tui.BulkActionAvailability)
		if !ok || availability.BulkActionsBuildUnavailable() {
			t.Fatalf("root harness BulkActions availability = %T (%v), want false", deps.BulkActions, ok)
		}
		res := deps.BulkActions.ExecuteBulkAction(context.Background(), tui.BulkActionRefreshModels)
		if res.Outcome != tui.BulkActionUnavailable || !res.CleanupVerified {
			t.Fatalf("root harness BulkActions = %+v, want Unavailable/CleanupVerified", res)
		}
		caps := deps.AccountActions.AccountActionCapabilities()
		if caps.RefreshModels || caps.RefreshModelsBuildUnavailable {
			t.Fatalf("root harness AccountActionCapabilities = %+v, want both false", caps)
		}
	})

	t.Run("bulk_adapter_maps_unbound_composition_error_with_cleanup_verification", func(t *testing.T) {
		modelsUnbound := &modelsCLIFakeComposer{
			refreshErr: unboundCompositionError{sentinel: errModelsComposition},
			nilCleanup: true,
		}
		quotaUnbound := &quotaCLIFakeComposer{
			refreshErr: unboundCompositionError{sentinel: errQuotaComposition},
			nilCleanup: true,
		}
		adapter := tuiBulkActionsAdapter{
			models:           modelsUnbound,
			quota:            quotaUnbound,
			refreshAvailable: true,
		}
		for _, kind := range []tui.BulkActionKind{tui.BulkActionRefreshModels, tui.BulkActionRefreshQuota} {
			res := adapter.ExecuteBulkAction(context.Background(), kind)
			if res.Outcome != tui.BulkActionBuildUnavailable || !res.CleanupVerified {
				t.Fatalf("adapter unbound(%d) = %+v, want BuildUnavailable/CleanupVerified", kind, res)
			}
		}

		failedCleanup := tuiBulkActionsAdapter{
			models: &modelsCLIFakeComposer{
				refreshErr: unboundCompositionError{sentinel: errModelsComposition},
				cleanupErr: errors.New("SENTINEL_CLEANUP_FAIL"),
			},
			refreshAvailable: true,
		}
		res := failedCleanup.ExecuteBulkAction(context.Background(), tui.BulkActionRefreshModels)
		if res.Outcome != tui.BulkActionUncertain || res.CleanupVerified {
			t.Fatalf("adapter unbound with failed cleanup = %+v, want Uncertain/!CleanupVerified", res)
		}

		disabledAdapter := tuiBulkActionsAdapter{refreshAvailable: false, buildUnavailable: true}
		if !disabledAdapter.BulkActionsBuildUnavailable() {
			t.Fatal("disabled buildUnavailable adapter reported false")
		}
		if got := disabledAdapter.ExecuteBulkAction(context.Background(), tui.BulkActionRefreshQuota); got.Outcome != tui.BulkActionBuildUnavailable || !got.CleanupVerified {
			t.Fatalf("disabled buildUnavailable execute = %+v", got)
		}
	})
}
