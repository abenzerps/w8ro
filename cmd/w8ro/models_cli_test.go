package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"reflect"
	goruntime "runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	corecatalog "github.com/abenzerps/w8ro/internal/core/catalog"
	"github.com/abenzerps/w8ro/internal/core/models"
	"github.com/abenzerps/w8ro/internal/providers"
	"github.com/abenzerps/w8ro/internal/providers/googlegemini"
)

type modelsCLIFakeService struct {
	rows              []app.ModelPresentationRow
	omittedVariants   uint64
	identityConflicts uint64
	refreshRequired   bool
	err               error
	calls             int
}

func (service *modelsCLIFakeService) Execute(
	context.Context,
) (app.ModelReadResult, error) {
	service.calls++
	return app.ModelReadResult{
		Rows:                          append([]app.ModelPresentationRow(nil), service.rows...),
		OmittedVariants:               service.omittedVariants,
		ModelCatalogRefreshRequired:   service.refreshRequired,
		ModelCatalogIdentityConflicts: service.identityConflicts,
	}, service.err
}

type modelsCLIFakeComposer struct {
	service        modelsCommandService
	err            error
	calls          int
	refreshService modelsRefreshCommandService
	refreshErr     error
	refreshCalls   int
	cleanupCalls   int
	cleanupErr     error
	nilCleanup     bool
}

func (composer *modelsCLIFakeComposer) Compose(
	context.Context,
) (modelsCommandService, error) {
	composer.calls++
	return composer.service, composer.err
}

func (composer *modelsCLIFakeComposer) ComposeRefresh(
	context.Context,
) (modelsRefreshCommandService, modelsRefreshCleanup, error) {
	composer.refreshCalls++
	if composer.nilCleanup {
		return composer.refreshService, nil, composer.refreshErr
	}
	return composer.refreshService, func(context.Context) error {
		composer.cleanupCalls++
		return composer.cleanupErr
	}, composer.refreshErr
}

type modelsCLIRefreshFakeService struct {
	targets       []*accounts.AccountID
	err           error
	outcome       app.ModelRefreshOutcome
	invalidResult bool
}

func (service *modelsCLIRefreshFakeService) recordTarget(
	targetAccountID *accounts.AccountID,
) {
	if targetAccountID == nil {
		service.targets = append(service.targets, nil)
	} else {
		value := *targetAccountID
		service.targets = append(service.targets, &value)
	}
}

func (service *modelsCLIRefreshFakeService) Refresh(
	_ context.Context,
	targetAccountID *accounts.AccountID,
) error {
	service.recordTarget(targetAccountID)
	return service.err
}

func (service *modelsCLIRefreshFakeService) RefreshOutcome(
	_ context.Context,
	targetAccountID *accounts.AccountID,
) app.ModelRefreshResult {
	service.recordTarget(targetAccountID)
	if service.invalidResult {
		return app.ModelRefreshResult{}
	}
	outcome := service.outcome
	if outcome == app.ModelRefreshOutcomeInvalid {
		outcome = app.ModelRefreshOutcomeRefreshed
	}
	if service.err != nil {
		outcome = app.ModelRefreshOutcomeUnavailable
	}
	result, _ := app.NewModelRefreshResult(outcome)
	return result
}

func TestModelsRefreshExactFormsSucceedAndCleanup(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		args       []string
		wantTarget string
	}{
		{name: "all", args: []string{"refresh"}},
		{
			name:       "target",
			args:       []string{"refresh", "--account", "account-target"},
			wantTarget: "account-target",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			service := &modelsCLIRefreshFakeService{}
			composer := &modelsCLIFakeComposer{refreshService: service}
			var stdout, stderr bytes.Buffer
			code := runModelsCommand(test.args, &stdout, &stderr, composer)
			if code != 0 || stdout.String() != "models_refreshed\n" ||
				stderr.Len() != 0 {
				t.Fatalf("result = %d/%q/%q", code, stdout.String(), stderr.String())
			}
			if composer.calls != 0 || composer.refreshCalls != 1 ||
				composer.cleanupCalls != 1 || len(service.targets) != 1 {
				t.Fatalf(
					"calls = list:%d refresh-compose:%d refresh:%d cleanup:%d",
					composer.calls,
					composer.refreshCalls,
					len(service.targets),
					composer.cleanupCalls,
				)
			}
			gotTarget := ""
			if service.targets[0] != nil {
				gotTarget = service.targets[0].String()
			}
			if gotTarget != test.wantTarget {
				t.Fatalf("target = %q, want %q", gotTarget, test.wantTarget)
			}
		})
	}
}

func TestModelsRefreshGlobalOutcomeMatrixIsExact(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name       string
		outcome    app.ModelRefreshOutcome
		wantCode   int
		wantStdout string
		wantStderr string
	}{
		{
			name:       "refreshed",
			outcome:    app.ModelRefreshOutcomeRefreshed,
			wantCode:   0,
			wantStdout: "models_refreshed\n",
		},
		{
			name:       "partial",
			outcome:    app.ModelRefreshOutcomePartial,
			wantCode:   0,
			wantStdout: "models_refreshed_partial\n",
		},
		{
			name:       "unavailable",
			outcome:    app.ModelRefreshOutcomeUnavailable,
			wantCode:   1,
			wantStderr: "w8ro: model_refresh_unavailable\n",
		},
		{
			name:       "outcome uncertain",
			outcome:    app.ModelRefreshOutcomeUncertain,
			wantCode:   1,
			wantStderr: "w8ro: model_refresh_outcome_uncertain\n",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			service := &modelsCLIRefreshFakeService{outcome: test.outcome}
			composer := &modelsCLIFakeComposer{refreshService: service}
			var stdout, stderr bytes.Buffer

			code := runModelsCommand(
				[]string{"refresh"},
				&stdout,
				&stderr,
				composer,
			)
			if code != test.wantCode || stdout.String() != test.wantStdout ||
				stderr.String() != test.wantStderr {
				t.Fatalf(
					"result = %d/%q/%q",
					code,
					stdout.String(),
					stderr.String(),
				)
			}
			if len(service.targets) != 1 || service.targets[0] != nil ||
				composer.cleanupCalls != 1 {
				t.Fatalf(
					"calls = targets:%v cleanup:%d",
					service.targets,
					composer.cleanupCalls,
				)
			}
		})
	}
}

func TestModelsRefreshTargetedOutcomeMatrixNeverEmitsPartial(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name       string
		outcome    app.ModelRefreshOutcome
		wantCode   int
		wantStdout string
		wantStderr string
	}{
		{
			name:       "refreshed",
			outcome:    app.ModelRefreshOutcomeRefreshed,
			wantCode:   0,
			wantStdout: "models_refreshed\n",
		},
		{
			name:       "definite unavailable",
			outcome:    app.ModelRefreshOutcomeUnavailable,
			wantCode:   1,
			wantStderr: "w8ro: model_refresh_unavailable\n",
		},
		{
			name:       "outcome uncertain",
			outcome:    app.ModelRefreshOutcomeUncertain,
			wantCode:   1,
			wantStderr: "w8ro: model_refresh_outcome_uncertain\n",
		},
		{
			name:       "invalid targeted partial fails closed",
			outcome:    app.ModelRefreshOutcomePartial,
			wantCode:   1,
			wantStderr: "w8ro: model_refresh_outcome_uncertain\n",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			service := &modelsCLIRefreshFakeService{outcome: test.outcome}
			composer := &modelsCLIFakeComposer{refreshService: service}
			var stdout, stderr bytes.Buffer

			code := runModelsCommand(
				[]string{"refresh", "--account", "account-target"},
				&stdout,
				&stderr,
				composer,
			)
			if code != test.wantCode || stdout.String() != test.wantStdout ||
				stderr.String() != test.wantStderr {
				t.Fatalf(
					"result = %d/%q/%q",
					code,
					stdout.String(),
					stderr.String(),
				)
			}
			if len(service.targets) != 1 || service.targets[0] == nil ||
				service.targets[0].String() != "account-target" ||
				composer.cleanupCalls != 1 {
				t.Fatalf(
					"calls = targets:%v cleanup:%d",
					service.targets,
					composer.cleanupCalls,
				)
			}
		})
	}
}

func TestModelsCommandInvalidArgumentsDoNotCompose(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{

		{"list", "--JSON"},

		{"list", "extra"},
		{"list", "--json", "--json"},
		{"list", "--json", "extra"},
		{"refresh", "--account"},
		{"refresh", "--account", ""},
		{"refresh", "--account", "invalid account"},
		{"refresh", "--account=account-a"},
		{"refresh", "account-a", "--account"},
		{"refresh", "--account", "account-a", "extra"},
		{"refresh", "--account", "account-a", "--account", "account-b"},
		{"refresh", "--json"},
		{"Refresh"},
		{"show"},
	} {
		t.Run(fmt.Sprintf("%q", args), func(t *testing.T) {
			composer := &modelsCLIFakeComposer{service: &modelsCLIFakeService{}}
			var stdout, stderr bytes.Buffer
			code := runModelsCommand(args, &stdout, &stderr, composer)
			if code != 2 || stdout.Len() != 0 ||
				stderr.String() != expectedCommandUsage("models", args) ||
				composer.calls != 0 || composer.refreshCalls != 0 {
				t.Fatalf(
					"invalid result = %d/%q/%q/list-compose:%d/refresh-compose:%d",
					code,
					stdout.String(),
					stderr.String(),
					composer.calls,
					composer.refreshCalls,
				)
			}
		})
	}
}

func TestModelsCommandMissingCatalogAndAuthoritativeEmptyAreDistinct(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		args         []string
		wantEmptyOut string
	}{
		{
			name: "text", args: []string{"list"},
			wantEmptyOut: "models_empty\n",
		},
		{
			name: "json", args: []string{"list", "--json"},
			wantEmptyOut: "{\n  \"schema_version\": 1,\n  \"models\": []\n}\n",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			missingCatalog := &modelsCLICatalogRepository{
				snapshot: app.CatalogSnapshot{
					Catalog: corecatalog.NewCatalog(),
				},
			}
			missingState := &modelsCLIStateRepository{
				snapshot: modelsCLIStateSnapshot(),
			}
			missingService := modelsCLINewUseCase(
				t,
				missingCatalog,
				missingState,
			)
			var missingStdout, missingStderr bytes.Buffer
			missingCode := runModelsCommand(
				test.args,
				&missingStdout,
				&missingStderr,
				&modelsCLIFakeComposer{service: missingService},
			)
			if missingCode != 1 || missingStdout.Len() != 0 ||
				missingStderr.String() != "w8ro: model_list_unavailable\n" {
				t.Fatalf(
					"missing catalog = %d/%q/%q",
					missingCode,
					missingStdout.String(),
					missingStderr.String(),
				)
			}

			emptySnapshot := modelsCLISnapshot(
				t,
				"provider-empty",
				"account-empty",
				models.FreshnessFresh,
				nil,
			)
			emptyCatalog := &modelsCLICatalogRepository{
				snapshot: modelsCLICatalogSnapshot(t, emptySnapshot),
			}
			emptyState := &modelsCLIStateRepository{
				snapshot: modelsCLIStateSnapshot(
					modelsCLIStateAccount(
						t,
						"provider-empty",
						"account-empty",
					),
				),
			}
			emptyService := modelsCLINewUseCase(t, emptyCatalog, emptyState)
			var emptyStdout, emptyStderr bytes.Buffer
			emptyCode := runModelsCommand(
				test.args,
				&emptyStdout,
				&emptyStderr,
				&modelsCLIFakeComposer{service: emptyService},
			)
			if emptyCode != 0 || emptyStdout.String() != test.wantEmptyOut ||
				emptyStderr.Len() != 0 {
				t.Fatalf(
					"authoritative empty = %d/%q/%q",
					emptyCode,
					emptyStdout.String(),
					emptyStderr.String(),
				)
			}
		})
	}
}

func TestModelsCommandCatalogOmissionPresentation(t *testing.T) {
	t.Parallel()
	row := modelsCLIPresentationRow(t)
	const modelLine = "model provider host-visible provider-visible upstream-visible " +
		"family-visible capabilities=text freshness=fresh\n"
	const omissionLine = "catalog_variants_omitted 2 retry=\"w8ro models refresh\"\n"
	const refreshLine = "model_catalog_refresh_required retry=\"w8ro models refresh\"\n"
	const conflictLine = "model_catalog_identity_conflicts 3\n"

	tests := []struct {
		name       string
		args       []string
		service    *modelsCLIFakeService
		wantStdout string
	}{
		{
			name: "text refresh with healthy row and omission",
			args: []string{"list"},
			service: &modelsCLIFakeService{
				rows: []app.ModelPresentationRow{row}, omittedVariants: 2,
				identityConflicts: 3, refreshRequired: true,
			},
			wantStdout: modelLine + refreshLine + omissionLine + conflictLine,
		},
		{
			name:       "text refresh-only is not empty catalog",
			args:       []string{"list"},
			service:    &modelsCLIFakeService{refreshRequired: true},
			wantStdout: refreshLine,
		},
		{
			name: "text with rows",
			args: []string{"list"},
			service: &modelsCLIFakeService{
				rows: []app.ModelPresentationRow{row}, omittedVariants: 2,
			},
			wantStdout: modelLine + omissionLine,
		},
		{
			name: "text all omitted is not empty catalog",
			args: []string{"list"},
			service: &modelsCLIFakeService{
				omittedVariants: 2,
			},
			wantStdout: omissionLine,
		},
		{
			name:       "text zero omission is byte exact",
			args:       []string{"list"},
			service:    &modelsCLIFakeService{rows: []app.ModelPresentationRow{row}},
			wantStdout: modelLine,
		},
		{
			name: "json refresh optional field order",
			args: []string{"list", "--json"},
			service: &modelsCLIFakeService{
				refreshRequired: true, omittedVariants: 2, identityConflicts: 3,
			},
			wantStdout: "{\n  \"schema_version\": 1,\n  \"models\": [],\n" +
				"  \"model_catalog_refresh_required\": true,\n" +
				"  \"catalog_variants_omitted\": 2,\n" +
				"  \"model_catalog_identity_conflicts\": 3\n}\n",
		},
		{
			name: "json positive optional field",
			args: []string{"list", "--json"},
			service: &modelsCLIFakeService{
				omittedVariants: 2,
			},
			wantStdout: "{\n  \"schema_version\": 1,\n  \"models\": [],\n" +
				"  \"catalog_variants_omitted\": 2\n}\n",
		},
		{
			name:       "json zero omission is absent",
			args:       []string{"list", "--json"},
			service:    &modelsCLIFakeService{},
			wantStdout: "{\n  \"schema_version\": 1,\n  \"models\": []\n}\n",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := runModelsCommand(
				test.args,
				&stdout,
				&stderr,
				&modelsCLIFakeComposer{service: test.service},
			)
			if code != 0 || stdout.String() != test.wantStdout ||
				stderr.Len() != 0 || test.service.calls != 1 {
				t.Fatalf(
					"omission presentation = %d/%q/%q/calls:%d",
					code,
					stdout.String(),
					stderr.String(),
					test.service.calls,
				)
			}
			for _, forbidden := range []string{
				"/private/catalog.json", "credential", "provider-body", "digest",
			} {
				if strings.Contains(stdout.String()+stderr.String(), forbidden) {
					t.Fatalf("omission presentation leaked %q", forbidden)
				}
			}
		})
	}
}

func TestModelsCommandCollisionOnlyIsDistinctFromAuthoritativeEmpty(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name       string
		args       []string
		wantStdout string
	}{
		{
			name:       "text",
			args:       []string{"list"},
			wantStdout: "model_catalog_identity_conflicts 3\n",
		},
		{
			name: "json",
			args: []string{"list", "--json"},
			wantStdout: "{\n  \"schema_version\": 1,\n  \"models\": [],\n" +
				"  \"model_catalog_identity_conflicts\": 3\n}\n",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			service := &modelsCLIFakeService{identityConflicts: 3}
			var stdout, stderr bytes.Buffer
			code := runModelsCommand(
				test.args,
				&stdout,
				&stderr,
				&modelsCLIFakeComposer{service: service},
			)
			if code != 0 || stdout.String() != test.wantStdout ||
				stderr.Len() != 0 || service.calls != 1 ||
				strings.Contains(stdout.String(), "models_empty") ||
				strings.Contains(stdout.String(), "retry") {
				t.Fatalf(
					"collision-only result = %d/%q/%q/calls:%d",
					code,
					stdout.String(),
					stderr.String(),
					service.calls,
				)
			}
		})
	}
}

func modelsCLIPresentationRow(t *testing.T) app.ModelPresentationRow {
	t.Helper()
	providerID, _ := accounts.ParseProviderID("provider")
	hostModelID, _ := models.ParseHostModelID("host-visible")
	providerModelID, _ := models.ParseProviderModelID("provider-visible")
	upstreamModelID, _ := models.ParseUpstreamExecutionModelID("upstream-visible")
	familyID, _ := models.ParseFamilyID("family-visible")
	return app.ModelPresentationRow{
		ProviderID:               providerID,
		HostModelID:              hostModelID,
		ProviderModelID:          providerModelID,
		UpstreamExecutionModelID: upstreamModelID,
		FamilyID:                 familyID,
		Capabilities:             []models.Capability{models.CapabilityText},
		Freshness:                models.FreshnessFresh,
	}
}

type modelsCLICatalogRepository struct {
	snapshot app.CatalogSnapshot
	loadErr  error
	loads    int
	commits  int
}

func (repository *modelsCLICatalogRepository) Load(
	context.Context,
) (app.CatalogSnapshot, error) {
	repository.loads++
	if repository.loadErr != nil {
		return app.CatalogSnapshot{}, repository.loadErr
	}
	return repository.snapshot, nil
}

func (repository *modelsCLICatalogRepository) Commit(
	context.Context,
	app.CatalogCommitRequest,
) (app.CatalogCommitResult, error) {
	repository.commits++
	return app.CatalogCommitResult{}, errors.New("unexpected catalog mutation")
}

type modelsCLIStateRepository struct {
	snapshot app.StateSnapshot
	loadErr  error
	loads    int
	commits  int
}

func (repository *modelsCLIStateRepository) Load(
	context.Context,
) (app.StateSnapshot, error) {
	repository.loads++
	if repository.loadErr != nil {
		return app.StateSnapshot{}, repository.loadErr
	}
	snapshot := repository.snapshot
	hasContent := len(snapshot.Accounts) > 0 || len(snapshot.PlatformCredentials) > 0 || len(snapshot.GenericAPIKeys) > 0 || snapshot.ManagementCredential != nil
	if hasContent && snapshot.Revision == 0 {
		snapshot.Revision = 1
	}
	if snapshot.Revision > 0 && snapshot.SchemaVersion == 0 {
		snapshot.SchemaVersion = 1
	}
	return snapshot, nil
}

func (repository *modelsCLIStateRepository) Commit(
	context.Context,
	app.CommitRequest,
) (app.CommitResult, error) {
	repository.commits++
	return app.CommitResult{}, errors.New("unexpected state mutation")
}

type modelsCLICredential struct {
	sentinel string
	disposed bool
}

func (*modelsCLICredential) String() string   { return "[REDACTED]" }
func (*modelsCLICredential) GoString() string { return "[REDACTED]" }
func (*modelsCLICredential) Format(state fmt.State, _ rune) {
	_, _ = io.WriteString(state, "[REDACTED]")
}
func (*modelsCLICredential) MarshalJSON() ([]byte, error) {
	return nil, errors.New("sensitive_value_not_serializable")
}
func (credential *modelsCLICredential) Dispose() {
	if credential != nil {
		credential.disposed = true
	}
}

type modelsCLITransportProbe struct{ calls int }

func (transport *modelsCLITransportProbe) RoundTrip(
	*http.Request,
) (*http.Response, error) {
	transport.calls++
	return nil, errors.New("unexpected network")
}

type modelsCLIProbeComposer struct {
	service   modelsCommandService
	transport *modelsCLITransportProbe
	calls     int
	enqueues  int
	workers   int
}

func (composer *modelsCLIProbeComposer) Compose(
	context.Context,
) (modelsCommandService, error) {
	composer.calls++
	return composer.service, nil
}

func (composer *modelsCLIProbeComposer) ComposeRefresh(
	context.Context,
) (modelsRefreshCommandService, modelsRefreshCleanup, error) {
	composer.calls++
	return nil, nil, errors.New("unexpected refresh composition")
}

type modelsCLIModelSource struct{}

func (modelsCLIModelSource) Discover(
	context.Context,
	accounts.Account,
	[]byte,
) (models.ServingVariants, error) {
	return models.ServingVariants{}, errors.New("unexpected model discovery")
}

type modelsCLIRefreshResolver struct {
	providerIDs []string
}

func (resolver *modelsCLIRefreshResolver) ResolveModelSource(
	providerID accounts.ProviderID,
	_ accounts.AccountKind,
) (app.ModelSource, error) {
	resolver.providerIDs = append(resolver.providerIDs, providerID.String())
	if providerID.String() == "provider-capabilityless" {
		return nil, app.ErrModelRefreshCapabilityIneligible
	}
	return modelsCLIModelSource{}, nil
}

type modelsCLIAccountRefresher struct {
	accountIDs    []string
	refreshErr    error
	shutdownCalls int
	transport     *modelsCLITransportProbe
}

func (refresher *modelsCLIAccountRefresher) RefreshAccountCatalog(
	_ context.Context,
	accountID accounts.AccountID,
) (app.CatalogSnapshot, error) {
	refresher.accountIDs = append(refresher.accountIDs, accountID.String())
	if refresher.transport != nil {
		_, _ = refresher.transport.RoundTrip(nil)
	}
	return app.CatalogSnapshot{}, refresher.refreshErr
}

func (refresher *modelsCLIAccountRefresher) RefreshAccountCatalogResult(
	ctx context.Context,
	accountID accounts.AccountID,
) app.CatalogRefreshResult {
	snapshot, err := refresher.RefreshAccountCatalog(ctx, accountID)
	status := app.CatalogRefreshTerminalSucceeded
	if err != nil {
		status = app.CatalogRefreshTerminalDefiniteFailure
	}
	result, resultErr := app.NewCatalogRefreshResult(status, snapshot, err)
	if resultErr != nil {
		panic(resultErr)
	}
	return result
}

func (refresher *modelsCLIAccountRefresher) Shutdown(context.Context) error {
	refresher.shutdownCalls++
	return nil
}

func modelsCLIRefreshRuntime(
	t *testing.T,
	state app.ModelRefreshStateLoader,
	resolver app.ModelRefreshCapabilityResolver,
	refresher *modelsCLIAccountRefresher,
) *modelsRefreshRuntime {
	t.Helper()
	refresh, err := app.NewModelRefreshUseCase(state, resolver, refresher)
	if err != nil {
		t.Fatal(err)
	}
	return &modelsRefreshRuntime{refresh: refresh, coordinator: refresher}
}

func TestModelsRefreshUsesCapabilityGateAndDeterministicAccountOrder(t *testing.T) {
	t.Parallel()
	stateRepository := &modelsCLIStateRepository{snapshot: app.StateSnapshot{
		Revision: 1,
		Accounts: []app.StateAccount{
			modelsCLIStateAccount(t, "provider-eligible", "account-z"),
			modelsCLIStateAccount(t, "provider-capabilityless", "account-b"),
			modelsCLIStateAccount(t, "provider-eligible", "account-a"),
		},
		PlatformCredentials: []app.PlatformCredential{},
	}}
	transport := &modelsCLITransportProbe{}
	resolver := &modelsCLIRefreshResolver{}
	refresher := &modelsCLIAccountRefresher{transport: transport}
	runtime := modelsCLIRefreshRuntime(t, stateRepository, resolver, refresher)
	if err := runtime.Refresh(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(
		resolver.providerIDs,
		[]string{
			"provider-eligible",
			"provider-capabilityless",
			"provider-eligible",
		},
	) {
		t.Fatalf("capability resolution order = %v", resolver.providerIDs)
	}
	if !reflect.DeepEqual(
		refresher.accountIDs,
		[]string{"account-a", "account-z"},
	) {
		t.Fatalf("refresh account order = %v", refresher.accountIDs)
	}
	if transport.calls != 2 || stateRepository.loads != 1 ||
		stateRepository.commits != 0 {
		t.Fatalf(
			"calls = transport:%d loads:%d commits:%d",
			transport.calls,
			stateRepository.loads,
			stateRepository.commits,
		)
	}
	if err := runtime.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := runtime.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if refresher.shutdownCalls != 1 {
		t.Fatalf("coordinator shutdown calls = %d", refresher.shutdownCalls)
	}
}

func TestModelsRefreshWithoutCapabilityOwnersIsSuccessfulNoOp(t *testing.T) {
	t.Parallel()
	stateRepository := &modelsCLIStateRepository{snapshot: app.StateSnapshot{
		Revision: 1,
		Accounts: []app.StateAccount{
			modelsCLIStateAccount(
				t,
				"provider-capabilityless",
				"account-no-capability",
			),
		},
		PlatformCredentials: []app.PlatformCredential{},
	}}
	transport := &modelsCLITransportProbe{}
	refresher := &modelsCLIAccountRefresher{transport: transport}
	runtime := modelsCLIRefreshRuntime(
		t,
		stateRepository,
		&modelsCLIRefreshResolver{},
		refresher,
	)
	composer := &modelsCLIFakeComposer{refreshService: runtime}
	var stdout, stderr bytes.Buffer
	code := runModelsCommand(
		[]string{"refresh"},
		&stdout,
		&stderr,
		composer,
	)
	if code != 0 || stdout.String() != "models_refreshed\n" ||
		stderr.Len() != 0 {
		t.Fatalf("result = %d/%q/%q", code, stdout.String(), stderr.String())
	}
	if transport.calls != 0 || len(refresher.accountIDs) != 0 ||
		stateRepository.loads != 1 || stateRepository.commits != 0 {
		t.Fatalf(
			"calls = transport:%d refresh:%v loads:%d commits:%d",
			transport.calls,
			refresher.accountIDs,
			stateRepository.loads,
			stateRepository.commits,
		)
	}
}

func TestModelsRefreshTargetSelectionRejectsUnknownAndCapabilitylessWithoutUpstream(
	t *testing.T,
) {
	tests := []struct {
		name     string
		targetID string
	}{
		{name: "unknown", targetID: "account-unknown"},
		{name: "capabilityless", targetID: "account-no-capability"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			stateRepository := &modelsCLIStateRepository{snapshot: app.StateSnapshot{
				Revision: 1,
				Accounts: []app.StateAccount{
					modelsCLIStateAccount(
						t,
						"provider-capabilityless",
						"account-no-capability",
					),
					modelsCLIStateAccount(
						t,
						"provider-eligible",
						"account-eligible",
					),
				},
				PlatformCredentials: []app.PlatformCredential{},
			}}
			transport := &modelsCLITransportProbe{}
			refresher := &modelsCLIAccountRefresher{transport: transport}
			runtime := modelsCLIRefreshRuntime(
				t,
				stateRepository,
				&modelsCLIRefreshResolver{},
				refresher,
			)
			composer := &modelsCLIFakeComposer{refreshService: runtime}
			var stdout, stderr bytes.Buffer
			code := runModelsCommand(
				[]string{"refresh", "--account", test.targetID},
				&stdout,
				&stderr,
				composer,
			)
			if code != 1 || stdout.Len() != 0 ||
				stderr.String() != "w8ro: model_refresh_unavailable\n" {
				t.Fatalf(
					"result = %d/%q/%q",
					code,
					stdout.String(),
					stderr.String(),
				)
			}
			if transport.calls != 0 || len(refresher.accountIDs) != 0 ||
				stateRepository.loads != 1 || stateRepository.commits != 0 ||
				composer.cleanupCalls != 1 {
				t.Fatalf(
					"calls = transport:%d refresh:%v loads:%d commits:%d cleanup:%d",
					transport.calls,
					refresher.accountIDs,
					stateRepository.loads,
					stateRepository.commits,
					composer.cleanupCalls,
				)
			}
		})
	}
}

func TestModelsRefreshTargetSelectionRunsOnlyExactAccount(t *testing.T) {
	t.Parallel()
	stateRepository := &modelsCLIStateRepository{snapshot: app.StateSnapshot{
		Revision: 1,
		Accounts: []app.StateAccount{
			modelsCLIStateAccount(t, "provider-eligible", "account-z"),
			modelsCLIStateAccount(t, "provider-eligible", "account-a"),
			modelsCLIStateAccount(t, "provider-eligible", "account-m"),
		},
		PlatformCredentials: []app.PlatformCredential{},
	}}
	transport := &modelsCLITransportProbe{}
	resolver := &modelsCLIRefreshResolver{}
	refresher := &modelsCLIAccountRefresher{transport: transport}
	runtime := modelsCLIRefreshRuntime(t, stateRepository, resolver, refresher)
	targetAccountID, err := accounts.ParseAccountID("account-m")
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.Refresh(context.Background(), &targetAccountID); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(
		resolver.providerIDs,
		[]string{"provider-eligible"},
	) || !reflect.DeepEqual(refresher.accountIDs, []string{"account-m"}) ||
		transport.calls != 1 {
		t.Fatalf(
			"target calls = resolution:%v refresh:%v transport:%d",
			resolver.providerIDs,
			refresher.accountIDs,
			transport.calls,
		)
	}
}

type modelsCLIReadFixture struct {
	service     *app.ModelReadUseCase
	catalogRepo *modelsCLICatalogRepository
	stateRepo   *modelsCLIStateRepository
	credentials []*modelsCLICredential
}

func TestModelsListUsesRealReadUseCaseOrderAndCanonicalRendering(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		args    []string
		wantOut string
	}{
		{
			name: "text",
			args: []string{"list"},
			wantOut: "model zeta-provider host-a provider-a upstream-a family-a capabilities=text output_token_limit=25 freshness=fresh\n" +
				"model zeta-provider host-b provider-b upstream-b family-b display_name=\"Model \\\"B\\\" \\\\ v2\" capabilities=image_input,text,thinking context_token_limit=100 output_token_limit=50 freshness=fresh\n" +
				"model zeta-provider host-c provider-c upstream-c family-c display_name=\"Model C\" capabilities=text context_token_limit=200 freshness=fresh\n" +
				"model alpha-provider host-z provider-alpha upstream-alpha family-alpha capabilities=text freshness=stale\n",
		},
		{
			name: "json",
			args: []string{"list", "--json"},
			wantOut: "{\n  \"schema_version\": 1,\n  \"models\": [\n" +
				"    {\n      \"provider_id\": \"zeta-provider\",\n" +
				"      \"host_model_id\": \"host-a\",\n" +
				"      \"provider_model_id\": \"provider-a\",\n" +
				"      \"upstream_execution_model_id\": \"upstream-a\",\n" +
				"      \"family_id\": \"family-a\",\n" +
				"      \"capabilities\": [\n        \"text\"\n      ],\n" +
				"      \"output_token_limit\": 25,\n" +
				"      \"freshness\": \"fresh\"\n    },\n" +
				"    {\n      \"provider_id\": \"zeta-provider\",\n" +
				"      \"host_model_id\": \"host-b\",\n" +
				"      \"provider_model_id\": \"provider-b\",\n" +
				"      \"upstream_execution_model_id\": \"upstream-b\",\n" +
				"      \"family_id\": \"family-b\",\n" +
				"      \"display_name\": \"Model \\\"B\\\" \\\\ v2\",\n" +
				"      \"capabilities\": [\n        \"image_input\",\n        \"text\",\n        \"thinking\"\n      ],\n" +
				"      \"context_token_limit\": 100,\n" +
				"      \"output_token_limit\": 50,\n" +
				"      \"freshness\": \"fresh\"\n    },\n" +
				"    {\n      \"provider_id\": \"zeta-provider\",\n" +
				"      \"host_model_id\": \"host-c\",\n" +
				"      \"provider_model_id\": \"provider-c\",\n" +
				"      \"upstream_execution_model_id\": \"upstream-c\",\n" +
				"      \"family_id\": \"family-c\",\n" +
				"      \"display_name\": \"Model C\",\n" +
				"      \"capabilities\": [\n        \"text\"\n      ],\n" +
				"      \"context_token_limit\": 200,\n" +
				"      \"freshness\": \"fresh\"\n    },\n" +
				"    {\n      \"provider_id\": \"alpha-provider\",\n" +
				"      \"host_model_id\": \"host-z\",\n" +
				"      \"provider_model_id\": \"provider-alpha\",\n" +
				"      \"upstream_execution_model_id\": \"upstream-alpha\",\n" +
				"      \"family_id\": \"family-alpha\",\n" +
				"      \"capabilities\": [\n        \"text\"\n      ],\n" +
				"      \"freshness\": \"stale\"\n    }\n  ]\n}\n",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture := newModelsCLIReadFixture(t)
			transport := &modelsCLITransportProbe{}
			composer := &modelsCLIProbeComposer{
				service: fixture.service, transport: transport,
			}
			var stdout, stderr bytes.Buffer
			code := runModelsCommand(test.args, &stdout, &stderr, composer)
			if code != 0 || stdout.String() != test.wantOut || stderr.Len() != 0 {
				t.Fatalf("result = %d/%q/%q", code, stdout.String(), stderr.String())
			}
			if fixture.catalogRepo.loads != 1 || fixture.stateRepo.loads != 1 ||
				fixture.catalogRepo.commits != 0 || fixture.stateRepo.commits != 0 ||
				transport.calls != 0 || composer.enqueues != 0 ||
				composer.workers != 0 {
				t.Fatalf(
					"read-only calls = catalog-load:%d state-load:%d catalog-commit:%d state-commit:%d network:%d enqueue:%d worker:%d",
					fixture.catalogRepo.loads,
					fixture.stateRepo.loads,
					fixture.catalogRepo.commits,
					fixture.stateRepo.commits,
					transport.calls,
					composer.enqueues,
					composer.workers,
				)
			}
			for index, credential := range fixture.credentials {
				if !credential.disposed {
					t.Fatalf("credential %d was not disposed", index)
				}
			}
			if strings.Contains(stdout.String(), "SENTINEL_PRIVATE_CREDENTIAL") {
				t.Fatal("credential reached models output")
			}
		})
	}
}

func TestModelsJSONV1StrictFieldAllowlistNullOmissionAndCapabilities(t *testing.T) {
	t.Parallel()
	fixture := newModelsCLIReadFixture(t)
	var stdout, stderr bytes.Buffer
	code := runModelsCommand(
		[]string{"list", "--json"},
		&stdout,
		&stderr,
		&modelsCLIFakeComposer{service: fixture.service},
	)
	if code != 0 || stderr.Len() != 0 {
		t.Fatalf("result = %d/%q", code, stderr.String())
	}
	if bytes.Contains(stdout.Bytes(), []byte("null")) {
		t.Fatal("models JSON emitted null")
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(stdout.Bytes(), &top); err != nil {
		t.Fatal(err)
	}
	if got := modelsCLIJSONKeys(top); !reflect.DeepEqual(
		got,
		[]string{"models", "schema_version"},
	) {
		t.Fatalf("top-level keys = %v", got)
	}
	if string(top["schema_version"]) != "1" {
		t.Fatalf("schema_version = %s", top["schema_version"])
	}
	var rows []map[string]json.RawMessage
	if err := json.Unmarshal(top["models"], &rows); err != nil {
		t.Fatal(err)
	}
	wantKeys := [][]string{
		{
			"capabilities", "family_id", "freshness", "host_model_id",
			"output_token_limit", "provider_id", "provider_model_id",
			"upstream_execution_model_id",
		},
		{
			"capabilities", "context_token_limit", "display_name", "family_id",
			"freshness", "host_model_id", "output_token_limit", "provider_id",
			"provider_model_id", "upstream_execution_model_id",
		},
		{
			"capabilities", "context_token_limit", "display_name", "family_id",
			"freshness", "host_model_id", "provider_id", "provider_model_id",
			"upstream_execution_model_id",
		},
		{
			"capabilities", "family_id", "freshness", "host_model_id",
			"provider_id", "provider_model_id", "upstream_execution_model_id",
		},
	}
	if len(rows) != len(wantKeys) {
		t.Fatalf("row count = %d", len(rows))
	}
	for index, row := range rows {
		if got := modelsCLIJSONKeys(row); !reflect.DeepEqual(got, wantKeys[index]) {
			t.Fatalf("row %d keys = %v, want %v", index, got, wantKeys[index])
		}
		var capabilities []string
		if err := json.Unmarshal(row["capabilities"], &capabilities); err != nil {
			t.Fatal(err)
		}
		if len(capabilities) == 0 {
			t.Fatalf("row %d capabilities empty", index)
		}
		for capabilityIndex := range capabilities {
			if capabilityIndex > 0 &&
				capabilities[capabilityIndex-1] >= capabilities[capabilityIndex] {
				t.Fatalf("row %d capabilities = %v", index, capabilities)
			}
		}
	}
	var displayName string
	if err := json.Unmarshal(rows[1]["display_name"], &displayName); err != nil ||
		displayName != `Model "B" \ v2` {
		t.Fatalf("display_name = %q/%v", displayName, err)
	}
}

func TestModelsFailuresAreAllowlistedAndDetailFree(t *testing.T) {
	t.Parallel()
	const sentinel = "SENTINEL /private/catalog.json serving_variant credential"
	validFixture := newModelsCLIReadFixture(t)
	tests := []struct {
		name     string
		composer modelsComposer
	}{
		{
			name: "composition",
			composer: &modelsCLIFakeComposer{
				err: errors.New(sentinel),
			},
		},
		{
			name: "catalog repository",
			composer: &modelsCLIFakeComposer{
				service: modelsCLINewUseCase(
					t,
					&modelsCLICatalogRepository{loadErr: errors.New(sentinel)},
					&modelsCLIStateRepository{},
				),
			},
		},
		{
			name: "state repository",
			composer: &modelsCLIFakeComposer{
				service: modelsCLINewUseCase(
					t,
					&modelsCLICatalogRepository{
						snapshot: validFixture.catalogRepo.snapshot,
					},
					&modelsCLIStateRepository{loadErr: errors.New(sentinel)},
				),
			},
		},
		{
			name: "read detail",
			composer: &modelsCLIFakeComposer{
				service: &modelsCLIFakeService{err: errors.New(sentinel)},
			},
		},
		{
			name: "invalid read use case",
			composer: &modelsCLIFakeComposer{
				service: &modelsCLIFakeService{
					err: app.ErrModelReadUseCaseInvalid,
				},
			},
		},
		{
			name: "invalid projection row",
			composer: &modelsCLIFakeComposer{
				service: &modelsCLIFakeService{
					rows: []app.ModelPresentationRow{{}},
				},
			},
		},
	}
	for _, test := range tests {
		for _, invocation := range []struct {
			name string
			args []string
		}{
			{name: "text", args: []string{"list"}},
			{name: "json", args: []string{"list", "--json"}},
		} {
			t.Run(test.name+"/"+invocation.name, func(t *testing.T) {
				var stdout, stderr bytes.Buffer
				code := runModelsCommand(
					invocation.args,
					&stdout,
					&stderr,
					test.composer,
				)
				if code != 1 || stdout.Len() != 0 ||
					stderr.String() != "w8ro: model_list_unavailable\n" ||
					strings.Contains(stderr.String(), "SENTINEL") ||
					strings.Contains(stderr.String(), "catalog.json") ||
					strings.Contains(stderr.String(), "credential") {
					t.Fatalf(
						"safe failure = %d/%q/%q",
						code,
						stdout.String(),
						stderr.String(),
					)
				}
			})
		}
	}
}

func TestModelsRefreshFailuresAreAllowlistedAndAlwaysCleanedUp(t *testing.T) {
	t.Parallel()
	const sentinel = "SENTINEL /private/catalog.json raw provider body credential"
	tests := []struct {
		name         string
		service      modelsRefreshCommandService
		composeErr   error
		cleanupErr   error
		nilCleanup   bool
		wantExecutes int
		wantStderr   string
	}{
		{
			name:       "composition",
			service:    &modelsCLIRefreshFakeService{},
			composeErr: errors.New(sentinel),
		},
		{
			name:       "composition cleanup unverified",
			service:    &modelsCLIRefreshFakeService{},
			composeErr: errors.New(sentinel),
			cleanupErr: errors.New(sentinel),
			wantStderr: "w8ro: model_refresh_outcome_uncertain\n",
		},
		{
			name:       "composition returns service without cleanup",
			service:    &modelsCLIRefreshFakeService{},
			composeErr: errors.New(sentinel),
			nilCleanup: true,
			wantStderr: "w8ro: model_refresh_outcome_uncertain\n",
		},
		{
			name:         "refresh",
			service:      &modelsCLIRefreshFakeService{err: errors.New(sentinel)},
			wantExecutes: 1,
		},
		{
			name:         "shutdown",
			service:      &modelsCLIRefreshFakeService{},
			cleanupErr:   errors.New(sentinel),
			wantExecutes: 1,
			wantStderr:   "w8ro: model_refresh_outcome_uncertain\n",
		},
		{
			name: "shutdown after definite failure",
			service: &modelsCLIRefreshFakeService{
				outcome: app.ModelRefreshOutcomeUnavailable,
			},
			cleanupErr:   errors.New(sentinel),
			wantExecutes: 1,
			wantStderr:   "w8ro: model_refresh_outcome_uncertain\n",
		},
		{
			name:         "invalid typed result",
			service:      &modelsCLIRefreshFakeService{invalidResult: true},
			wantExecutes: 1,
			wantStderr:   "w8ro: model_refresh_outcome_uncertain\n",
		},
		{name: "nil service"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			wantStderr := test.wantStderr
			if wantStderr == "" {
				wantStderr = "w8ro: model_refresh_unavailable\n"
			}
			composer := &modelsCLIFakeComposer{
				refreshService: test.service,
				refreshErr:     test.composeErr,
				cleanupErr:     test.cleanupErr,
				nilCleanup:     test.nilCleanup,
			}
			var stdout, stderr bytes.Buffer
			code := runModelsCommand(
				[]string{"refresh"},
				&stdout,
				&stderr,
				composer,
			)
			if code != 1 || stdout.Len() != 0 ||
				stderr.String() != wantStderr ||
				strings.Contains(stderr.String(), "SENTINEL") ||
				strings.Contains(stderr.String(), "/private/") ||
				strings.Contains(stderr.String(), "credential") {
				t.Fatalf(
					"safe failure = %d/%q/%q",
					code,
					stdout.String(),
					stderr.String(),
				)
			}
			executes := 0
			if service, ok := test.service.(*modelsCLIRefreshFakeService); ok {
				executes = len(service.targets)
			}
			wantCleanupCalls := 1
			if composer.nilCleanup {
				wantCleanupCalls = 0
			}
			if composer.refreshCalls != 1 ||
				composer.cleanupCalls != wantCleanupCalls ||
				executes != test.wantExecutes {
				t.Fatalf(
					"calls = compose:%d execute:%d cleanup:%d",
					composer.refreshCalls,
					executes,
					composer.cleanupCalls,
				)
			}
		})
	}
}

func TestModelsRefreshCleanupDeadlineIsBoundedByCommandBudget(t *testing.T) {
	t.Parallel()
	if modelsRefreshCommandTimeout != 40*time.Second ||
		modelsRefreshJobTimeout != 30*time.Second ||
		modelsRefreshShutdownTimeout != 6*time.Second ||
		modelsRefreshCommandTimeout <
			modelsRefreshJobTimeout+modelsRefreshShutdownTimeout {
		t.Fatal("models refresh timeout constants changed")
	}
	commandContext, cancel := context.WithTimeout(
		context.Background(),
		250*time.Millisecond,
	)
	defer cancel()
	commandDeadline, _ := commandContext.Deadline()
	var cleanupDeadline time.Time
	err := runModelsRefreshCleanup(
		commandContext,
		func(ctx context.Context) error {
			var present bool
			cleanupDeadline, present = ctx.Deadline()
			if !present {
				return errors.New("missing cleanup deadline")
			}
			return nil
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if cleanupDeadline.After(commandDeadline) {
		t.Fatalf(
			"cleanup deadline %s exceeds command deadline %s",
			cleanupDeadline,
			commandDeadline,
		)
	}
}

func TestBuiltBinaryModelsListIsReadOnly(t *testing.T) {
	t.Parallel()
	binary := buildBinary(t, "")
	home := accountCLITestHome(t)
	environment := replaceEnvironmentValue(os.Environ(), "HOME", home)
	for _, test := range []struct {
		name string
		args []string
		want string
	}{
		{name: "text", args: []string{"models", "list"}, want: "models_empty\n"},
		{name: "json", args: []string{"models", "list", "--json"}, want: "{\n  \"schema_version\": 1,\n  \"models\": []\n}\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			before := captureProcessTree(t, home)
			code, stdout, stderr := runBinary(
				t,
				binary,
				test.args,
				t.TempDir(),
				environment,
			)
			if code != 0 || stdout != test.want || stderr != "" {
				t.Fatalf("result = %d/%q/%q", code, stdout, stderr)
			}
			if after := captureProcessTree(t, home); !reflect.DeepEqual(before, after) {
				t.Fatal("models list mutated HOME")
			}
		})
	}
}

func TestBuiltBinaryModelsRefreshUnavailableIsSafeAndReadOnly(t *testing.T) {
	t.Parallel()
	binary := buildBinary(t, "")
	home := accountCLITestHome(t)
	environment := replaceEnvironmentValue(os.Environ(), "HOME", home)
	for _, test := range []struct {
		name       string
		args       []string
		wantCode   int
		wantStderr string
	}{
		{
			name: "runtime unavailable", args: []string{"models", "refresh"},
			wantCode: 1, wantStderr: "w8ro: model_refresh_unavailable: " + buildProfilesUnboundGuidance + "\n",
		},
		{
			name: "target runtime unavailable",
			args: []string{
				"models", "refresh", "--account", "account-missing",
			},
			wantCode: 1, wantStderr: "w8ro: model_refresh_unavailable: " + buildProfilesUnboundGuidance + "\n",
		},
		{
			name: "invalid target grammar",
			args: []string{
				"models", "refresh", "--account", "invalid account",
			},
			wantCode: 2, wantStderr: "w8ro: invalid_arguments\nRun 'w8ro models refresh --help' for usage.\n",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			before := captureProcessTree(t, home)
			code, stdout, stderr := runBinary(
				t,
				binary,
				test.args,
				t.TempDir(),
				environment,
			)
			if code != test.wantCode || stdout != "" ||
				stderr != test.wantStderr {
				t.Fatalf("result = %d/%q/%q", code, stdout, stderr)
			}
			if after := captureProcessTree(t, home); !reflect.DeepEqual(before, after) {
				t.Fatal("failed models refresh mutated HOME")
			}
		})
	}
}

func TestModelsRefreshCompositionWaitsForCoordinatorAndCommitsCatalog(t *testing.T) {
	t.Parallel()
	home := gatewayHarnessHome(t)
	account := seedGatewayHarnessStateAndCatalog(t, home, false)
	clientPresentationDocument, clientPresentationPath := seedProductionClientPresentationLKG(t, home)
	profiles := gatewayHarnessProfiles(t)
	defer profiles.Dispose()
	tokenCalls := 0
	projectCalls := 0
	modelCalls := 0
	unexpectedCalls := 0
	var projectUserAgent string
	var modelUserAgent string
	transport := activationRoundTripperFunc(func(
		request *http.Request,
	) (*http.Response, error) {
		switch {
		case strings.Contains(request.URL.Host, "oauth2.googleapis.com"):
			tokenCalls++
			return gatewayHarnessResponse(
				http.StatusOK,
				`{"access_token":"SENTINEL_MODELS_REFRESH_ACCESS_TOKEN",`+
					`"token_type":"Bearer","expires_in":3600}`,
				"application/json",
			), nil
		case strings.Contains(request.URL.Path, "loadCodeAssist"):
			projectCalls++
			projectUserAgent = request.Header.Get("User-Agent")
			return gatewayHarnessResponse(
				http.StatusOK,
				`{"cloudaicompanionProject":"sentinel-models-project"}`,
				"application/json",
			), nil
		case strings.Contains(request.URL.Path, "fetchAvailableModels"):
			modelCalls++
			modelUserAgent = request.Header.Get("User-Agent")
			return gatewayHarnessResponse(
				http.StatusOK,
				`{"models":{"gemini-models-refresh":{`+
					`"displayName":"Gemini Models Refresh"}},`+
					`"agentModelSorts":[{"groups":[{`+
					`"modelIds":["gemini-models-refresh"]}]}]}`,
				"application/json",
			), nil
		default:
			unexpectedCalls++
			return nil, errors.New("unexpected endpoint")
		}
	})
	runtime, err := composeModelsRefresh(modelsRefreshCompositionInput{
		ctx:          t.Context(),
		home:         home,
		profiles:     profiles,
		roundTripper: transport,
		entropy:      bytes.NewReader(bytes.Repeat([]byte{9}, 192)),
		clock: func() time.Time {
			return time.Date(2026, 7, 30, 12, 0, 0, 0, time.UTC)
		},
		jobTimeout:            testDeadlineBudget(t),
		clientPresentationLKG: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(runtime.clientPresentationRevisions) != 1 {
		t.Fatalf("models refresh LKG revisions = %v, want 1 provider entry", runtime.clientPresentationRevisions)
	}
	for providerID, rev := range runtime.clientPresentationRevisions {
		if rev != 0 {
			t.Fatalf("models refresh LKG revision for %s = %d", providerID, rev)
		}
	}
	target := account.ID
	refreshResult := runtime.RefreshOutcome(t.Context(), &target)
	if refreshResult.Outcome() != app.ModelRefreshOutcomeRefreshed {
		t.Fatalf("models refresh outcome = %v", refreshResult.Outcome())
	}
	shutdownContext, cancel := testDeadlineContext(t)
	defer cancel()
	if err := runtime.Shutdown(shutdownContext); err != nil {
		t.Fatal(err)
	}
	if tokenCalls != 1 || projectCalls != 1 || modelCalls != 1 || unexpectedCalls != 0 {
		t.Fatalf(
			"models refresh calls = token:%d project:%d model:%d unexpected:%d",
			tokenCalls,
			projectCalls,
			modelCalls,
			unexpectedCalls,
		)
	}
	if projectUserAgent != "antigravity/cli/1.5.18 (aidev_client; os_type="+goruntime.GOOS+"; arch="+goruntime.GOARCH+"; cl=1030252320; auth_method=consumer)" ||
		modelUserAgent != "antigravity/cli/1.5.18 (aidev_client; os_type="+goruntime.GOOS+"; arch="+goruntime.GOARCH+"; cl=1030252320; auth_method=consumer)" {
		t.Fatalf("models refresh presentation UA = project:%q models:%q", projectUserAgent, modelUserAgent)
	}
	clientPresentationAfter, readErr := os.ReadFile(clientPresentationPath)
	if readErr != nil || !bytes.Equal(clientPresentationAfter, clientPresentationDocument) {
		t.Fatal("models refresh mutated signed ClientPresentation LKG")
	}
	registry := composeProviderRegistry()
	stateRepository, err := composeStateRepository(home, registry)
	if err != nil {
		t.Fatal(err)
	}
	catalogRepository, _, err := composeGatewayRepositories(home, stateRepository)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := catalogRepository.Load(context.Background())
	if err != nil || snapshot.Validate() != nil {
		t.Fatal("models refresh did not persist a valid catalog")
	}
	values := snapshot.Catalog.Snapshots()
	if len(values) != 1 || values[0].Owner().AccountID() != account.ID ||
		values[0].Variants().Len() != 1 ||
		values[0].Variants().Values()[0].ProviderModelID().String() !=
			"gemini-models-refresh" {
		t.Fatalf("models refresh persisted wrong facts")
	}
}

func TestHermeticPartialDurableRepairPrecedesNextOwnerFailure(t *testing.T) {
	t.Parallel()
	home := gatewayHarnessHome(t)
	firstAccount := seedGatewayHarnessStateAndCatalog(t, home, false)
	registry := composeProviderRegistry()
	if registry == nil {
		t.Fatal("provider registry unavailable")
	}
	stateRepository, err := composeStateRepository(home, registry)
	if err != nil {
		t.Fatal(err)
	}

	identity, err := accounts.ParseProviderIdentityKey("sentinel-second-owner")
	if err != nil {
		t.Fatal(err)
	}
	secondID, err := accounts.DeriveAccountID(
		firstAccount.ProviderID,
		firstAccount.Kind,
		identity,
		firstAccount.ScopeKey,
	)
	if err != nil {
		t.Fatal(err)
	}
	label, err := accounts.ParseDisplayLabel("Second owner")
	if err != nil {
		t.Fatal(err)
	}
	timestamp, err := accounts.ParseTimestamp("2026-08-25T10:00:00Z")
	if err != nil {
		t.Fatal(err)
	}
	secondAccount := accounts.Account{
		ID:                   secondID,
		ProviderID:           firstAccount.ProviderID,
		Kind:                 firstAccount.Kind,
		ScopeKey:             firstAccount.ScopeKey,
		DisplayLabel:         label,
		AuthenticationState:  accounts.AuthenticationReady,
		SetupState:           accounts.SetupReady,
		CredentialGeneration: firstAccount.CredentialGeneration,
		CreatedAt:            timestamp,
		UpdatedAt:            timestamp,
	}
	const secondRefreshToken = "SENTINEL_REFRESH_SECOND_REFRESH_TOKEN"
	secondCredential, err := googlegemini.NewCredential(
		secondAccount.Kind,
		identity,
		[]byte(secondRefreshToken),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer secondCredential.Dispose()
	stateBefore, err := stateRepository.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	stateRevision := stateBefore.Revision
	stateAccounts := append(
		append([]app.StateAccount(nil), stateBefore.Accounts...),
		app.StateAccount{Account: secondAccount, Credential: secondCredential},
	)
	platformCredentials := append(
		[]app.PlatformCredential(nil),
		stateBefore.PlatformCredentials...,
	)
	stateCommitContext, stateCommitCancel := testDeadlineContext(t)
	stateCommit, err := stateRepository.Commit(stateCommitContext, app.CommitRequest{
		ExpectedRevision:    stateRevision,
		Accounts:            stateAccounts,
		PlatformCredentials: platformCredentials,
		AccountGenerationPreconditions: []app.AccountGenerationPrecondition{{
			AccountID: secondAccount.ID, ExpectedPresence: false,
		}},
	})
	stateCommitCancel()
	disposeGatewayStateSnapshot(&stateBefore)
	if err != nil {
		t.Fatal(err)
	}
	disposeGatewayStateSnapshot(&stateCommit.Snapshot)

	catalogRepository, _, err := composeGatewayRepositories(home, stateRepository)
	if err != nil {
		t.Fatal(err)
	}
	catalogBefore, err := catalogRepository.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	secondOwner, err := corecatalog.NewOwner(
		secondAccount.ProviderID,
		secondAccount.ID,
		secondAccount.Kind,
		secondAccount.ScopeKey,
	)
	if err != nil {
		t.Fatal(err)
	}
	const secondOldModel = "gemini-second-old"
	secondSnapshot := gatewayConflictSnapshot(
		t,
		secondAccount,
		timestamp.String(),
		[]models.ServingVariant{
			gatewayConflictVariant(t, secondOldModel, secondOldModel),
		},
	)
	registration, err := googlegemini.NewRegistration()
	if err != nil {
		t.Fatal(err)
	}
	transition, err := app.NewCatalogAuthoritativeDiscoveryTransition(
		registration.ModelCatalogSemanticRevision,
	)
	if err != nil {
		t.Fatal(err)
	}
	catalogCommitContext, catalogCommitCancel := testDeadlineContext(t)
	catalogCommit, err := catalogRepository.Commit(
		catalogCommitContext,
		app.CatalogCommitRequest{
			ExpectedRevision: catalogBefore.Revision,
			Snapshot:         secondSnapshot,
			Provenance:       transition,
			OwnerPreconditions: []app.CatalogOwnerPrecondition{{
				Owner: secondOwner, ExpectedPresence: false,
			}},
		},
	)
	catalogCommitCancel()
	if err != nil {
		t.Fatal(err)
	}
	initialCatalogRevision := catalogCommit.CatalogSnapshot.Revision
	if initialCatalogRevision != catalogBefore.Revision+1 {
		t.Fatalf(
			"initial catalog revision = %d, want %d",
			initialCatalogRevision,
			catalogBefore.Revision+1,
		)
	}

	ordered := []accounts.Account{firstAccount, secondAccount}
	sort.Slice(ordered, func(left, right int) bool {
		return ordered[left].ID.String() < ordered[right].ID.String()
	})
	successAccount := ordered[0]
	failureAccount := ordered[1]
	tokenByAccount := map[string]string{
		firstAccount.ID.String():  gatewayHarnessRefreshToken,
		secondAccount.ID.String(): secondRefreshToken,
	}
	oldModelByAccount := map[string]string{
		firstAccount.ID.String():  gatewayHarnessHostModel,
		secondAccount.ID.String(): secondOldModel,
	}
	successRefreshToken := tokenByAccount[successAccount.ID.String()]
	failureRefreshToken := tokenByAccount[failureAccount.ID.String()]
	const repairedModel = "gemini-repaired"

	clientPresentationDocument, clientPresentationPath :=
		seedProductionClientPresentationLKG(t, home)
	profiles := gatewayHarnessProfiles(t)
	defer profiles.Dispose()
	var calls []string
	repairObservedBeforeFailure := false
	var observationErr error
	transport := activationRoundTripperFunc(func(
		request *http.Request,
	) (*http.Response, error) {
		switch {
		case strings.Contains(request.URL.Host, "oauth2.googleapis.com"):
			body, readErr := io.ReadAll(request.Body)
			if readErr != nil {
				return nil, readErr
			}
			switch {
			case strings.Contains(string(body), successRefreshToken):
				calls = append(calls, "oauth-success")
				return gatewayHarnessResponse(
					http.StatusOK,
					`{"access_token":"SENTINEL_REFRESH_SUCCESS_ACCESS",`+
						`"token_type":"Bearer","expires_in":3600}`,
					"application/json",
				), nil
			case strings.Contains(string(body), failureRefreshToken):
				calls = append(calls, "oauth-failure")
				return gatewayHarnessResponse(
					http.StatusOK,
					`{"access_token":"SENTINEL_REFRESH_FAILURE_ACCESS",`+
						`"token_type":"Bearer","expires_in":3600}`,
					"application/json",
				), nil
			default:
				return nil, errors.New("unexpected refresh owner")
			}
		case strings.Contains(request.URL.Path, "loadCodeAssist"):
			switch request.Header.Get("Authorization") {
			case "Bearer SENTINEL_REFRESH_SUCCESS_ACCESS":
				calls = append(calls, "project-success")
				return gatewayHarnessResponse(
					http.StatusOK,
					`{"cloudaicompanionProject":"repaired-project"}`,
					"application/json",
				), nil
			case "Bearer SENTINEL_REFRESH_FAILURE_ACCESS":
				calls = append(calls, "project-failure")
				observed, loadErr := catalogRepository.Load(request.Context())
				if loadErr != nil {
					observationErr = loadErr
				} else {
					freshness, providerModel, found := ownerCatalogFact(
						observed,
						successAccount.ID,
					)
					repairObservedBeforeFailure = found &&
						observed.Revision == initialCatalogRevision+1 &&
						freshness == models.FreshnessFresh &&
						providerModel == repairedModel
					if !repairObservedBeforeFailure {
						observationErr = fmt.Errorf(
							"repair observation = revision:%d found:%v freshness:%v model:%q",
							observed.Revision,
							found,
							freshness,
							providerModel,
						)
					}
				}
				return gatewayHarnessResponse(
					http.StatusServiceUnavailable,
					`{"error":{"message":"synthetic unavailable"}}`,
					"application/json",
				), nil
			default:
				return nil, errors.New("unexpected project credential")
			}
		case strings.Contains(request.URL.Path, "fetchAvailableModels"):
			if request.Header.Get("Authorization") !=
				"Bearer SENTINEL_REFRESH_SUCCESS_ACCESS" {
				return nil, errors.New("failed owner reached model discovery")
			}
			calls = append(calls, "models-success")
			return gatewayHarnessResponse(
				http.StatusOK,
				`{"models":{"`+repairedModel+`":{`+
					`"displayName":"Repaired model"}},`+
					`"agentModelSorts":[{"groups":[{`+
					`"modelIds":["`+repairedModel+`"]}]}]}`,
				"application/json",
			), nil
		default:
			return nil, errors.New("unexpected endpoint")
		}
	})

	runtime, err := composeModelsRefresh(modelsRefreshCompositionInput{
		ctx:          context.Background(),
		home:         home,
		profiles:     profiles,
		roundTripper: transport,
		entropy:      bytes.NewReader(bytes.Repeat([]byte{13}, 256)),
		clock: func() time.Time {
			return time.Date(2026, 8, 25, 12, 0, 0, 0, time.UTC)
		},
		jobTimeout:            testDeadlineBudget(t),
		clientPresentationLKG: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	result := runtime.RefreshOutcome(t.Context(), nil)
	shutdownContext, cancel := testDeadlineContext(t)
	defer cancel()
	if err := runtime.Shutdown(shutdownContext); err != nil {
		t.Fatal(err)
	}
	if result.Outcome() != app.ModelRefreshOutcomePartial {
		t.Fatalf("global refresh outcome = %v, want partial", result.Outcome())
	}
	if observationErr != nil || !repairObservedBeforeFailure {
		t.Fatalf(
			"durable repair was not observed before next-owner failure: %v",
			observationErr,
		)
	}
	wantCalls := []string{
		"oauth-success",
		"project-success",
		"models-success",
		"oauth-failure",
		"project-failure",
	}
	if !reflect.DeepEqual(calls, wantCalls) {
		t.Fatalf("refresh call order = %v, want %v", calls, wantCalls)
	}
	clientPresentationAfter, readErr := os.ReadFile(clientPresentationPath)
	if readErr != nil || !bytes.Equal(clientPresentationAfter, clientPresentationDocument) {
		t.Fatal("partial refresh mutated signed ClientPresentation LKG")
	}

	finalCatalog, err := catalogRepository.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if finalCatalog.Revision != initialCatalogRevision+2 ||
		finalCatalog.Catalog.Len() != 2 ||
		len(finalCatalog.Provenance.Bindings()) != 2 {
		t.Fatalf(
			"final catalog = revision:%d owners:%d bindings:%d",
			finalCatalog.Revision,
			finalCatalog.Catalog.Len(),
			len(finalCatalog.Provenance.Bindings()),
		)
	}
	successFreshness, successModel, successFound := ownerCatalogFact(
		finalCatalog,
		successAccount.ID,
	)
	failureFreshness, failureModel, failureFound := ownerCatalogFact(
		finalCatalog,
		failureAccount.ID,
	)
	if !successFound || successFreshness != models.FreshnessFresh ||
		successModel != repairedModel {
		t.Fatalf(
			"repaired owner = found:%v freshness:%v model:%q",
			successFound,
			successFreshness,
			successModel,
		)
	}
	if !failureFound || failureFreshness != models.FreshnessStale ||
		failureModel != oldModelByAccount[failureAccount.ID.String()] {
		t.Fatalf(
			"failed owner LKG = found:%v freshness:%v model:%q",
			failureFound,
			failureFreshness,
			failureModel,
		)
	}
	readUseCase, err := app.NewModelReadUseCase(
		catalogRepository,
		stateRepository,
		registry,
	)
	if err != nil {
		t.Fatal(err)
	}
	readResult, err := readUseCase.Execute(context.Background())
	if err != nil || len(readResult.Rows) != 2 ||
		readResult.ModelCatalogRefreshRequired ||
		readResult.ModelCatalogIdentityConflicts != 0 {
		t.Fatalf("final serving read = %#v/%v", readResult, err)
	}
}

func TestCollectClientPresentationRevisionsAcrossProviders(t *testing.T) {
	t.Parallel()
	if got := collectClientPresentationRevisions(nil); len(got) != 0 {
		t.Fatalf("empty assemblies revisions = %v, want empty", got)
	}
	providerA, _ := accounts.ParseProviderID("provider-a")
	providerB, _ := accounts.ParseProviderID("provider-b")
	got := collectClientPresentationRevisions([]providers.Assembly{
		{
			Registration:               app.ProviderRegistration{ProviderID: providerA},
			ClientPresentationRevision: 11,
		},
		{
			Registration:               app.ProviderRegistration{ProviderID: providerB},
			ClientPresentationRevision: 0,
		},
	})
	if len(got) != 2 || got[providerA] != 11 || got[providerB] != 0 {
		t.Fatalf("collected revisions = %v, want provider-a:11 provider-b:0", got)
	}
}

func ownerCatalogFact(
	snapshot app.CatalogSnapshot,
	accountID accounts.AccountID,
) (models.Freshness, string, bool) {
	for _, ownerSnapshot := range snapshot.Catalog.Snapshots() {
		if ownerSnapshot.Owner().AccountID() != accountID {
			continue
		}
		values := ownerSnapshot.Variants().Values()
		if len(values) != 1 {
			return models.Freshness(""), "", false
		}
		return ownerSnapshot.Freshness(), values[0].ProviderModelID().String(), true
	}
	return models.Freshness(""), "", false
}

func TestModelsRefreshCompositionDisabledTargetHasZeroUpstreamAndMutation(t *testing.T) {
	t.Parallel()
	const profileVersion = "53c9069f175f373fcaa32b2814508c0e569252b2:7f039227486c7294c3da93377c33030cef716dea"
	providerID, _ := accounts.ParseProviderID("google-gemini")
	kind, _ := accounts.ParseAccountKind("personal")
	identity, _ := accounts.ParseProviderIdentityKey("subject-models-disabled")
	scope, _ := accounts.ParseScopeKey("personal")
	accountID, err := accounts.DeriveAccountID(providerID, kind, identity, scope)
	if err != nil {
		t.Fatal(err)
	}
	fixture := []byte(fmt.Sprintf(
		`{"schema_version":1,"revision":1,"accounts":[{"account_id":%q,"provider_id":"google-gemini","account_kind":"personal","scope_key":"personal","display_label":"Google Disabled","manual_inactive":true,"authentication_state":"ready","setup_state":"ready","setup_reason":null,"created_at":"2026-07-30T00:00:00Z","updated_at":"2026-07-30T00:00:00Z","credential_generation":1,"credential":{"version":1,"payload":{"subject":"subject-models-disabled","profile_id":"antigravity-personal","profile_version":%q,"refresh_token":"SENTINEL_MODELS_DISABLED_TOKEN"}}}],"platform_credentials":[]}`,
		accountID.String(),
		profileVersion,
	))
	home := accountCLITestHome(t)
	writeStateFixture(t, home, fixture, 0o600)
	before := captureProcessTree(t, home)
	profiles := accountCLITestProfiles(t)
	defer profiles.Dispose()
	transport := &modelsCLITransportProbe{}
	runtime, err := composeModelsRefresh(modelsRefreshCompositionInput{
		ctx:          t.Context(),
		home:         home,
		profiles:     profiles,
		roundTripper: transport,
		entropy:      bytes.NewReader(bytes.Repeat([]byte{10}, 192)),
		clock:        time.Now,
		jobTimeout:   testDeadlineBudget(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	refreshResult := runtime.RefreshOutcome(t.Context(), &accountID)
	if refreshResult.Outcome() != app.ModelRefreshOutcomeUnavailable {
		t.Fatalf("disabled target outcome = %v", refreshResult.Outcome())
	}
	shutdownContext, cancel := testDeadlineContext(t)
	defer cancel()
	if err := runtime.Shutdown(shutdownContext); err != nil {
		t.Fatal(err)
	}
	if transport.calls != 0 {
		t.Fatalf("disabled target upstream calls = %d", transport.calls)
	}
	if after := captureProcessTree(t, home); !reflect.DeepEqual(before, after) {
		t.Fatal("disabled models refresh changed durable state")
	}
}

func TestProductionModelsComposerRejectsInvalidContext(t *testing.T) {
	t.Parallel()
	if service, err := (productionModelsComposer{}).Compose(nil); service != nil ||
		!errors.Is(err, errModelsComposition) {
		t.Fatalf("nil context = %#v/%v", service, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if service, err := (productionModelsComposer{}).Compose(ctx); service != nil ||
		!errors.Is(err, errModelsComposition) {
		t.Fatalf("canceled context = %#v/%v", service, err)
	}
	if service, cleanup, err := (productionModelsComposer{}).ComposeRefresh(nil); service != nil ||
		cleanup != nil || !errors.Is(err, errModelsComposition) {
		t.Fatalf("nil refresh context = %#v/%#v/%v", service, cleanup, err)
	}
	if service, cleanup, err := (productionModelsComposer{}).ComposeRefresh(ctx); service != nil ||
		cleanup != nil || !errors.Is(err, errModelsComposition) {
		t.Fatalf("canceled refresh context = %#v/%#v/%v", service, cleanup, err)
	}
}

func newModelsCLIReadFixture(t *testing.T) modelsCLIReadFixture {
	t.Helper()
	alpha := modelsCLISnapshot(
		t,
		"alpha-provider",
		"account-alpha",
		models.FreshnessStale,
		[]models.ServingVariant{
			modelsCLIVariant(
				t,
				"host-z",
				"provider-alpha",
				"upstream-alpha",
				"family-alpha",
				"",
				[]models.Capability{models.CapabilityText},
				0,
				0,
				models.FreshnessStale,
			),
		},
	)
	zeta := modelsCLISnapshot(
		t,
		"zeta-provider",
		"account-zeta",
		models.FreshnessFresh,
		[]models.ServingVariant{
			modelsCLIVariant(
				t,
				"host-c",
				"provider-c",
				"upstream-c",
				"family-c",
				"Model C",
				[]models.Capability{models.CapabilityText},
				200,
				0,
				models.FreshnessFresh,
			),
			modelsCLIVariant(
				t,
				"host-b",
				"provider-b",
				"upstream-b",
				"family-b",
				`Model "B" \ v2`,
				[]models.Capability{
					models.CapabilityThinking,
					models.CapabilityText,
					models.CapabilityImageInput,
				},
				100,
				50,
				models.FreshnessFresh,
			),
			modelsCLIVariant(
				t,
				"host-a",
				"provider-a",
				"upstream-a",
				"family-a",
				"",
				[]models.Capability{models.CapabilityText},
				0,
				25,
				models.FreshnessFresh,
			),
		},
	)
	catalogRepository := &modelsCLICatalogRepository{
		snapshot: modelsCLICatalogSnapshot(t, zeta, alpha),
	}
	alphaAccount := modelsCLIStateAccount(
		t,
		"alpha-provider",
		"account-alpha",
	)
	zetaAccount := modelsCLIStateAccount(
		t,
		"zeta-provider",
		"account-zeta",
	)
	credentials := []*modelsCLICredential{
		alphaAccount.Credential.(*modelsCLICredential),
		zetaAccount.Credential.(*modelsCLICredential),
	}
	stateRepository := &modelsCLIStateRepository{
		snapshot: modelsCLIStateSnapshot(zetaAccount, alphaAccount),
	}
	return modelsCLIReadFixture{
		service:     modelsCLINewUseCase(t, catalogRepository, stateRepository),
		catalogRepo: catalogRepository,
		stateRepo:   stateRepository,
		credentials: credentials,
	}
}

func modelsCLINewUseCase(
	t *testing.T,
	catalogRepository app.CatalogRepository,
	stateRepository app.StateRepository,
) *app.ModelReadUseCase {
	t.Helper()
	service, err := app.NewModelReadUseCase(
		catalogRepository,
		stateRepository,
		&testModelCatalogSemanticResolver{},
	)
	if err != nil {
		t.Fatal(err)
	}
	return service
}

func modelsCLIStateSnapshot(accounts ...app.StateAccount) app.StateSnapshot {
	return app.StateSnapshot{
		Revision:            1,
		Accounts:            accounts,
		PlatformCredentials: []app.PlatformCredential{},
	}
}

func modelsCLIStateAccount(
	t *testing.T,
	providerValue string,
	accountValue string,
) app.StateAccount {
	t.Helper()
	providerID, err := accounts.ParseProviderID(providerValue)
	if err != nil {
		t.Fatal(err)
	}
	accountID, err := accounts.ParseAccountID(accountValue)
	if err != nil {
		t.Fatal(err)
	}
	kind, err := accounts.ParseAccountKind("personal")
	if err != nil {
		t.Fatal(err)
	}
	scope, err := accounts.ParseScopeKey("personal")
	if err != nil {
		t.Fatal(err)
	}
	displayLabel, err := accounts.ParseDisplayLabel("Models CLI fixture")
	if err != nil {
		t.Fatal(err)
	}
	generation, err := accounts.NewGeneration(1)
	if err != nil {
		t.Fatal(err)
	}
	timestamp := modelsCLITimestamp(t)
	return app.StateAccount{
		Account: accounts.Account{
			ID: accountID, ProviderID: providerID, Kind: kind, ScopeKey: scope,
			DisplayLabel:         displayLabel,
			AuthenticationState:  accounts.AuthenticationReady,
			SetupState:           accounts.SetupReady,
			CredentialGeneration: generation,
			CreatedAt:            timestamp,
			UpdatedAt:            timestamp,
		},
		Credential: &modelsCLICredential{
			sentinel: "SENTINEL_PRIVATE_CREDENTIAL",
		},
	}
}

func modelsCLICatalogSnapshot(
	t *testing.T,
	snapshots ...corecatalog.Snapshot,
) app.CatalogSnapshot {
	t.Helper()
	catalog := corecatalog.NewCatalog()
	for _, snapshot := range snapshots {
		if err := catalog.Put(snapshot); err != nil {
			t.Fatal(err)
		}
	}
	return testCatalogSnapshot(t, catalog)
}

func modelsCLISnapshot(
	t *testing.T,
	providerValue string,
	accountValue string,
	freshness models.Freshness,
	variants []models.ServingVariant,
) corecatalog.Snapshot {
	t.Helper()
	providerID, err := accounts.ParseProviderID(providerValue)
	if err != nil {
		t.Fatal(err)
	}
	accountID, err := accounts.ParseAccountID(accountValue)
	if err != nil {
		t.Fatal(err)
	}
	kind, err := accounts.ParseAccountKind("personal")
	if err != nil {
		t.Fatal(err)
	}
	scope, err := accounts.ParseScopeKey("personal")
	if err != nil {
		t.Fatal(err)
	}
	owner, err := corecatalog.NewOwner(providerID, accountID, kind, scope)
	if err != nil {
		t.Fatal(err)
	}
	generation, err := accounts.NewGeneration(1)
	if err != nil {
		t.Fatal(err)
	}
	values, err := models.NewServingVariants(variants)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := corecatalog.NewSnapshot(
		owner,
		generation,
		modelsCLITimestamp(t),
		freshness,
		values,
	)
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func modelsCLIVariant(
	t *testing.T,
	hostValue string,
	providerValue string,
	upstreamValue string,
	familyValue string,
	displayValue string,
	capabilities []models.Capability,
	contextValue uint64,
	outputValue uint64,
	freshness models.Freshness,
) models.ServingVariant {
	t.Helper()
	hostID, err := models.ParseHostModelID(hostValue)
	if err != nil {
		t.Fatal(err)
	}
	providerID, err := models.ParseProviderModelID(providerValue)
	if err != nil {
		t.Fatal(err)
	}
	upstreamID, err := models.ParseUpstreamExecutionModelID(upstreamValue)
	if err != nil {
		t.Fatal(err)
	}
	familyID, err := models.ParseFamilyID(familyValue)
	if err != nil {
		t.Fatal(err)
	}
	displayName := models.AbsentDisplayName()
	if displayValue != "" {
		displayName, err = models.ParseDisplayName(displayValue)
		if err != nil {
			t.Fatal(err)
		}
	}
	contextLimit := models.AbsentTokenLimit()
	if contextValue != 0 {
		contextLimit, err = models.NewTokenLimit(contextValue)
		if err != nil {
			t.Fatal(err)
		}
	}
	outputLimit := models.AbsentTokenLimit()
	if outputValue != 0 {
		outputLimit, err = models.NewTokenLimit(outputValue)
		if err != nil {
			t.Fatal(err)
		}
	}
	variant, err := models.NewServingVariant(models.ServingVariantInput{
		HostModelID:              hostID,
		ProviderModelID:          providerID,
		UpstreamExecutionModelID: upstreamID,
		FamilyID:                 familyID,
		DisplayName:              displayName,
		Capabilities:             capabilities,
		ContextTokenLimit:        contextLimit,
		OutputTokenLimit:         outputLimit,
		Freshness:                freshness,
	})
	if err != nil {
		t.Fatal(err)
	}
	return variant
}

func modelsCLITimestamp(t *testing.T) accounts.Timestamp {
	t.Helper()
	timestamp, err := accounts.ParseTimestamp("2026-07-30T00:00:00Z")
	if err != nil {
		t.Fatal(err)
	}
	return timestamp
}

func modelsCLIJSONKeys[T any](values map[string]T) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func (*modelsCLICredential) Usable() bool { return true }

func TestModelsListReaderLoadsStateOnceAndDisposesSnapshot(t *testing.T) {
	t.Run("persisted state loads once and disposes on success", func(t *testing.T) {
		fixture := newModelsCLIReadFixture(t)
		fixture.stateRepo.snapshot.SchemaVersion = 1
		reader := modelsListReader{state: fixture.stateRepo, models: fixture.service}

		result, err := reader.Execute(context.Background())
		if err != nil {
			t.Fatalf("modelsListReader.Execute() error = %v", err)
		}
		if len(result.Rows) != 4 {
			t.Fatalf("len(result.Rows) = %d, want 4", len(result.Rows))
		}
		if fixture.stateRepo.loads != 1 || fixture.catalogRepo.loads != 1 {
			t.Fatalf("loads = state:%d catalog:%d, want 1/1", fixture.stateRepo.loads, fixture.catalogRepo.loads)
		}
		for _, cred := range fixture.credentials {
			if !cred.disposed {
				t.Fatal("modelsListReader did not dispose snapshot credential on success")
			}
		}
	})

	t.Run("persisted state loads once and disposes on catalog error", func(t *testing.T) {
		fixture := newModelsCLIReadFixture(t)
		fixture.stateRepo.snapshot.SchemaVersion = 1
		fixture.catalogRepo.loadErr = errors.New("catalog unavailable")
		reader := modelsListReader{state: fixture.stateRepo, models: fixture.service}

		if _, err := reader.Execute(context.Background()); !errors.Is(err, app.ErrCatalogUnavailable) {
			t.Fatalf("modelsListReader.Execute() err = %v, want ErrCatalogUnavailable", err)
		}
		if fixture.stateRepo.loads != 1 || fixture.catalogRepo.loads != 1 {
			t.Fatalf("loads = state:%d catalog:%d, want 1/1", fixture.stateRepo.loads, fixture.catalogRepo.loads)
		}
		for _, cred := range fixture.credentials {
			if !cred.disposed {
				t.Fatal("modelsListReader did not dispose snapshot credential on catalog error")
			}
		}
	})

	t.Run("absent state returns empty without catalog access", func(t *testing.T) {
		fixture := newModelsCLIReadFixture(t)
		fixture.stateRepo.snapshot = app.StateSnapshot{}
		reader := modelsListReader{state: fixture.stateRepo, models: fixture.service}

		result, err := reader.Execute(context.Background())
		if err != nil {
			t.Fatalf("modelsListReader.Execute() error = %v", err)
		}
		if len(result.Rows) != 0 || fixture.stateRepo.loads != 1 || fixture.catalogRepo.loads != 0 {
			t.Fatalf("absent state result/loads = rows:%d state:%d catalog:%d", len(result.Rows), fixture.stateRepo.loads, fixture.catalogRepo.loads)
		}
	})

	t.Run("nil dependencies fail closed", func(t *testing.T) {
		if _, err := (modelsListReader{}).Execute(context.Background()); !errors.Is(err, errModelsComposition) {
			t.Fatalf("nil modelsListReader.Execute() err = %v, want errModelsComposition", err)
		}
	})
}

func TestModelsRefreshDistinguishesUnboundProfilesFromGenericErrors(t *testing.T) {
	wantGuidance := "w8ro: model_refresh_unavailable: " + buildProfilesUnboundGuidance + "\n"
	for _, args := range [][]string{
		{"refresh"},
		{"refresh", "--account", "account-1"},
	} {
		var prodOut, prodErr bytes.Buffer
		code := runModelsCommand(args, &prodOut, &prodErr, productionModelsComposer{})
		if code != 1 || prodOut.Len() != 0 || prodErr.String() != wantGuidance {
			t.Fatalf("production unbound models %v = %d/%q/%q", args, code, prodOut.String(), prodErr.String())
		}

		var genericOut, genericErr bytes.Buffer
		code = runModelsCommand(
			args,
			&genericOut,
			&genericErr,
			&modelsCLIFakeComposer{refreshErr: errModelsComposition},
		)
		if code != 1 || genericOut.Len() != 0 || genericErr.String() != "w8ro: model_refresh_unavailable\n" {
			t.Fatalf("generic models %v = %d/%q/%q", args, code, genericOut.String(), genericErr.String())
		}
	}
}
