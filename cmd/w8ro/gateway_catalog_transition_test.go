package main

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	corecatalog "github.com/abenzerps/w8ro/internal/core/catalog"
	"github.com/abenzerps/w8ro/internal/core/models"
	"github.com/abenzerps/w8ro/internal/providers"
)

func TestGatewayStartupRefreshUpgradesOldSemanticRevisionCatalog(t *testing.T) {
	home := gatewayHarnessHome(t)
	account := seedGatewayHarnessStateAndCatalog(t, home, false)
	now := time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)
	seedOldSemanticRevisionCatalog(t, home, account, now.Add(-5*time.Minute))

	var catalogCalls atomic.Int32
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseCatalog := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseCatalog)
	transport := activationRoundTripperFunc(func(request *http.Request) (*http.Response, error) {
		switch {
		case strings.Contains(request.URL.Host, "oauth2.googleapis.com"):
			return gatewayHarnessResponse(
				http.StatusOK,
				`{"access_token":"SENTINEL_SEMANTIC_REVISION_ACCESS_TOKEN",`+
					`"token_type":"Bearer","expires_in":3600}`,
				"application/json",
			), nil
		case strings.Contains(request.URL.Path, "loadCodeAssist"):
			return gatewayHarnessResponse(
				http.StatusOK,
				`{"cloudaicompanionProject":"sentinel-revision-project"}`,
				"application/json",
			), nil
		case strings.Contains(request.URL.Path, "fetchAvailableModels"):
			catalogCalls.Add(1)
			select {
			case entered <- struct{}{}:
			default:
			}
			select {
			case <-release:
			case <-request.Context().Done():
				return nil, request.Context().Err()
			}
			return gatewayHarnessResponse(
				http.StatusOK,
				`{"models":{`+
					`"gemini-2.5-pro":{"displayName":"Gemini 2.5 Pro","modelProvider":"MODEL_PROVIDER_GOOGLE"},`+
					`"claude-sonnet-4":{"displayName":"Claude Sonnet 4","apiProvider":"API_PROVIDER_ANTHROPIC_VERTEX"}`+
					`},"agentModelSorts":[{"groups":[{"modelIds":["gemini-2.5-pro","claude-sonnet-4"]}]}]}`,
				"application/json",
			), nil
		case strings.Contains(request.URL.Path, "retrieveUserQuotaSummary"):
			return gatewayHarnessResponse(http.StatusOK, `{"groups":[]}`, "application/json"), nil
		default:
			return nil, errors.New("unexpected endpoint")
		}
	})
	listener := newGatewayHarnessListener()
	input := gatewayKeylessCompositionInput(
		t,
		home,
		transport,
		strings.NewReader(strings.Repeat("R", 4096)),
		listener.newServer,
	)
	input.clock = func() time.Time { return now }
	operationScopes := make(chan context.Context, 1)
	input.clientPresentationFactory = func(ctx context.Context, inputs providers.AssemblyInputs) ([]providers.Assembly, error) {
		assemblies, assembleErr := providers.Assemble(ctx, inputs)
		if assembleErr != nil {
			return nil, assembleErr
		}
		for index := range assemblies {
			registration := &assemblies[index].Registration
			registration.ModelSource = startupCatalogScopeObserver{registration.ModelSource, operationScopes}
		}
		return assemblies, nil
	}
	runtime, err := composeGatewayServe(input)
	if err != nil {
		t.Fatalf("composition failed: %v", err)
	}
	defer func() {
		releaseCatalog()
		runtime.dispose()
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("startup did not plan a catalog refresh for the old semantic revision")
	}
	completionContext, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var operationScope context.Context
	select {
	case operationScope = <-operationScopes:
	case <-completionContext.Done():
		t.Fatal("startup discovery operation scope was not captured")
	}
	oldState := gatewayKeylessStateRepository(t, home)
	oldCatalog, _, oldErr := composeGatewayRepositories(home, oldState)
	if oldErr != nil {
		t.Fatal(oldErr)
	}
	oldProjection, oldErr := app.NewModelServingProjectionUseCase(oldCatalog, oldState, composeProviderRegistry())
	if oldErr != nil {
		t.Fatal(oldErr)
	}
	beforeRefresh, oldErr := oldProjection.Execute(t.Context())
	if oldErr != nil || !beforeRefresh.ModelCatalogRefreshRequired() || len(beforeRefresh.Variants()) != 0 {
		t.Fatal("old semantic catalog served before startup refresh completed")
	}
	releaseCatalog()
	// runJob cancels this scope after the credential consumer, including its
	// durable Commit, returns. Discovery returning alone is not completion.
	// Scope cancellation is not success: verify the durable result below.
	select {
	case <-operationScope.Done():
		if !errors.Is(operationScope.Err(), context.Canceled) {
			t.Fatalf("startup operation ended without normal scope cleanup: %v", operationScope.Err())
		}
	case <-completionContext.Done():
		t.Fatal("startup refresh operation did not complete")
	}
	if calls := catalogCalls.Load(); calls != 1 {
		t.Fatalf("startup refresh upstream calls = %d, want 1", calls)
	}

	stateRepository := gatewayKeylessStateRepository(t, home)
	catalogRepository, _, err := composeGatewayRepositories(home, stateRepository)
	if err != nil {
		t.Fatal(err)
	}
	ctx, ctxCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer ctxCancel()
	snapshot, err := catalogRepository.Load(ctx)
	if err != nil || snapshot.Validate() != nil || snapshot.Catalog == nil {
		t.Fatalf("refreshed catalog invalid: %v", err)
	}
	snapshots := snapshot.Catalog.Snapshots()
	if len(snapshots) != 1 || snapshots[0].Owner().AccountID() != account.ID {
		t.Fatalf("refreshed catalog snapshots = %d", len(snapshots))
	}
	revision, err := app.ParseModelCatalogSemanticRevision("model-catalog-v3")
	if err != nil {
		t.Fatal(err)
	}
	binding, found := snapshot.Provenance.Binding(snapshots[0].Owner())
	if !found || binding.SemanticRevision() != revision {
		t.Fatalf("refreshed provenance revision = %q, want model-catalog-v3", binding.SemanticRevision())
	}
	wantFamilies := map[string]string{
		"gemini-2.5-pro":  "gemini",
		"claude-sonnet-4": "claude",
	}
	variants := snapshots[0].Variants().Values()
	if len(variants) != len(wantFamilies) {
		t.Fatalf("refreshed variant count = %d, want %d", len(variants), len(wantFamilies))
	}
	for _, variant := range variants {
		providerModelID := variant.ProviderModelID().String()
		wantFamily, known := wantFamilies[providerModelID]
		if !known || variant.FamilyID().String() != wantFamily ||
			variant.HostModelID().String() != providerModelID {
			t.Fatalf(
				"refreshed model %q = host:%q family:%q, want host:%q family:%q",
				providerModelID,
				variant.HostModelID().String(),
				variant.FamilyID().String(),
				providerModelID,
				wantFamily,
			)
		}
	}

	projection, err := app.NewModelServingProjectionUseCase(
		catalogRepository,
		stateRepository,
		composeProviderRegistry(),
	)
	if err != nil {
		t.Fatal(err)
	}
	serving, err := projection.Execute(ctx)
	if err != nil {
		t.Fatalf("refreshed projection failed: %v", err)
	}
	if serving.ModelCatalogRefreshRequired() || len(serving.Variants()) != len(wantFamilies) {
		t.Fatalf(
			"refreshed serving = refresh-required:%v variants:%d",
			serving.ModelCatalogRefreshRequired(),
			len(serving.Variants()),
		)
	}
}

// Caller coalescing is covered by TestCatalogCoordinatorBoundedCoalescing in
// internal/app. This composition test observes only the automatic startup job.
type startupCatalogScopeObserver struct {
	app.ModelSource
	scopes chan<- context.Context
}

func (observer startupCatalogScopeObserver) Discover(
	ctx context.Context,
	account accounts.Account,
	accessToken []byte,
) (models.ServingVariants, error) {
	select {
	case observer.scopes <- ctx:
	default: // An unexpected extra discovery must fail the count assertion, not hang.
	}
	return observer.ModelSource.Discover(ctx, account, accessToken)
}

func seedOldSemanticRevisionCatalog(
	t *testing.T,
	home string,
	account accounts.Account,
	fetchedAt time.Time,
) {
	t.Helper()
	stateRepository := gatewayKeylessStateRepository(t, home)
	catalogRepository, _, err := composeGatewayRepositories(home, stateRepository)
	if err != nil {
		t.Fatal(err)
	}
	owner, err := corecatalog.NewOwner(
		account.ProviderID,
		account.ID,
		account.Kind,
		account.ScopeKey,
	)
	if err != nil {
		t.Fatal(err)
	}
	variantFacts := []struct {
		modelID string
		family  string
	}{
		{modelID: "gemini-2.5-pro", family: "gemini"},
		{modelID: "claude-sonnet-4", family: "claude-gpt"},
	}
	variantsInput := make([]models.ServingVariant, 0, len(variantFacts))
	for _, fact := range variantFacts {
		host, err := models.ParseHostModelID(fact.modelID)
		if err != nil {
			t.Fatal(err)
		}
		providerModel, err := models.ParseProviderModelID(fact.modelID)
		if err != nil {
			t.Fatal(err)
		}
		upstream, err := models.ParseUpstreamExecutionModelID(fact.modelID)
		if err != nil {
			t.Fatal(err)
		}
		family, err := models.ParseFamilyID(fact.family)
		if err != nil {
			t.Fatal(err)
		}
		variant, err := models.NewServingVariant(models.ServingVariantInput{
			HostModelID:              host,
			ProviderModelID:          providerModel,
			UpstreamExecutionModelID: upstream,
			FamilyID:                 family,
			DisplayName:              models.AbsentDisplayName(),
			Capabilities:             []models.Capability{models.CapabilityText},
			ContextTokenLimit:        models.AbsentTokenLimit(),
			OutputTokenLimit:         models.AbsentTokenLimit(),
			Freshness:                models.FreshnessFresh,
		})
		if err != nil {
			t.Fatal(err)
		}
		variantsInput = append(variantsInput, variant)
	}
	variants, err := models.NewServingVariants(variantsInput)
	if err != nil {
		t.Fatal(err)
	}
	timestamp, err := accounts.ParseTimestamp(fetchedAt.UTC().Format(time.RFC3339Nano))
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := corecatalog.NewSnapshot(
		owner,
		account.CredentialGeneration,
		timestamp,
		models.FreshnessFresh,
		variants,
	)
	if err != nil {
		t.Fatal(err)
	}
	revision, err := app.ParseModelCatalogSemanticRevision("model-catalog-v2")
	if err != nil {
		t.Fatal(err)
	}
	transition, err := app.NewCatalogAuthoritativeDiscoveryTransition(revision)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	current, err := catalogRepository.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	generation := account.CredentialGeneration
	if _, err := catalogRepository.Commit(ctx, app.CatalogCommitRequest{
		ExpectedRevision: current.Revision,
		Snapshot:         snapshot,
		OwnerPreconditions: []app.CatalogOwnerPrecondition{{
			Owner:              owner,
			ExpectedPresence:   true,
			ExpectedGeneration: &generation,
		}},
		Provenance: transition,
	}); err != nil {
		t.Fatal(err)
	}
}
