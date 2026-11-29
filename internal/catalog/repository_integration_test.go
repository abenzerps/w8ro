package catalog_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/catalog"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	corecatalog "github.com/abenzerps/w8ro/internal/core/catalog"
	"github.com/abenzerps/w8ro/internal/core/models"
	"github.com/abenzerps/w8ro/internal/localfs"
	"github.com/abenzerps/w8ro/internal/state"
	"github.com/abenzerps/w8ro/internal/testhome"
)

type dummyResolver struct{}

func integrationAuthoritativeTransition(t *testing.T) app.CatalogProvenanceTransition {
	t.Helper()
	revision, err := app.ParseModelCatalogSemanticRevision("model-catalog-v1")
	if err != nil {
		t.Fatal(err)
	}
	transition, err := app.NewCatalogAuthoritativeDiscoveryTransition(revision)
	if err != nil {
		t.Fatal(err)
	}
	return transition
}

func (dummyResolver) ResolveCredentialCodec(p accounts.ProviderID) (app.CredentialCodec, error) {
	return dummyCodec{}, nil
}

type dummyCodec struct{}

func (dummyCodec) Encode(a accounts.Account, c app.ProviderCredential) (*app.EncodedCredential, error) {
	if _, ok := c.(dummyCred2); ok {
		return app.NewEncodedCredential(1, []byte(`{"token":"test-2"}`))
	}
	return app.NewEncodedCredential(1, []byte(`{"token":"test-1"}`))
}
func (dummyCodec) Decode(a accounts.Account, e *app.EncodedCredential) (app.ProviderCredential, error) {
	return dummyCred{}, nil
}
func (dummyCodec) Validate(a accounts.Account, c app.ProviderCredential) error {
	return nil
}

type dummyCred struct{}

func (dummyCred) String() string               { return "[REDACTED]" }
func (dummyCred) GoString() string             { return "[REDACTED]" }
func (dummyCred) Format(f fmt.State, r rune)   {}
func (dummyCred) MarshalJSON() ([]byte, error) { return nil, nil }
func (dummyCred) Dispose()                     {}

type dummyCred2 struct{}

func (dummyCred2) String() string               { return "[REDACTED]" }
func (dummyCred2) GoString() string             { return "[REDACTED]" }
func (dummyCred2) Format(f fmt.State, r rune)   {}
func (dummyCred2) MarshalJSON() ([]byte, error) { return nil, nil }
func (dummyCred2) Dispose()                     {}

func TestDurableStateCatalogPreconditionIntegration(t *testing.T) {
	t.Parallel()
	dir := testhome.PrivateDir(t, ".w8ro-integration-test-")

	stateTarget, _ := localfs.NewEntryName("state.json")
	catalogTarget, _ := localfs.NewEntryName("catalog.json")
	provenanceTarget, _ := localfs.NewEntryName("catalog-provenance.json")
	sharedLock, _ := localfs.NewEntryName("mutation.lock")

	stateEntry, err := localfs.NewScopedEntry(dir, stateTarget, sharedLock)
	if err != nil {
		t.Fatalf("failed to create state scoped entry: %v", err)
	}

	catalogEntry, err := localfs.NewScopedEntry(dir, catalogTarget, sharedLock)
	if err != nil {
		t.Fatalf("failed to create catalog scoped entry: %v", err)
	}
	provenanceEntry, err := localfs.NewScopedEntry(dir, provenanceTarget, sharedLock)
	if err != nil {
		t.Fatalf("failed to create provenance scoped entry: %v", err)
	}

	stateRepo, err := state.NewRepository(stateEntry, dummyResolver{})
	if err != nil {
		t.Fatalf("failed to create state repo: %v", err)
	}

	stateChecker := app.NewStateRepositoryChecker(stateRepo)
	catRepo := catalog.NewRepository(catalogEntry, provenanceEntry, stateChecker)

	// 1. Initial State Setup
	pID, _ := accounts.ParseProviderID("googlegemini")
	aID, _ := accounts.ParseAccountID("acc-123456789012")
	aKind, _ := accounts.ParseAccountKind("personal")
	sKey, _ := accounts.ParseScopeKey("scope-test")
	ts, _ := accounts.ParseTimestamp("2026-01-01T00:00:00Z")
	gen1, _ := accounts.NewGeneration(1)

	label, _ := accounts.ParseDisplayLabel("Account Test")
	acc1 := accounts.Account{
		ID:                   aID,
		ProviderID:           pID,
		Kind:                 aKind,
		ScopeKey:             sKey,
		DisplayLabel:         label,
		CreatedAt:            ts,
		UpdatedAt:            ts,
		CredentialGeneration: gen1,
		AuthenticationState:  accounts.AuthenticationReady,
		SetupState:           accounts.SetupReady,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	stateCommitRes, err := stateRepo.Commit(ctx, app.CommitRequest{
		ExpectedRevision: 0,
		Accounts: []app.StateAccount{{
			Account:    acc1,
			Credential: dummyCred{},
		}},
		AccountGenerationPreconditions: []app.AccountGenerationPrecondition{{
			AccountID:        aID,
			ExpectedPresence: false,
		}},
	})
	if err != nil {
		t.Fatalf("state commit failed: %v", err)
	}

	if stateCommitRes.Snapshot.Revision != 1 {
		t.Fatalf("expected state revision 1, got %d", stateCommitRes.Snapshot.Revision)
	}

	// 2. Commit initial Catalog Snapshot (Revision 0 -> CSPRNG in [2^51, 2^52))
	owner, _ := corecatalog.NewOwner(pID, aID, aKind, sKey)
	sv := models.ServingVariants{}
	catSnap1, _ := corecatalog.NewSnapshot(owner, gen1, ts, models.FreshnessFresh, sv)

	catCommitRes1, err := catRepo.Commit(ctx, catalog.CommitRequest{
		ExpectedRevision: 0,
		Snapshot:         catSnap1,
		Provenance:       integrationAuthoritativeTransition(t),
		OwnerPreconditions: []catalog.OwnerPrecondition{{
			Owner:            owner,
			ExpectedPresence: false,
		}},
	})
	if err != nil {
		t.Fatalf("catalog initial commit failed: %v", err)
	}
	initialCatRev := catCommitRes1.CatalogSnapshot.Revision
	if initialCatRev < app.CacheRebuildRevisionMin || initialCatRev >= app.CacheRebuildRevisionMin<<1 {
		t.Fatalf("expected initial catalog revision in [2^51, 2^52), got %d", initialCatRev)
	}

	// 3. Simulate State Generation Race: State repository updates Account generation to 2
	ts2, _ := accounts.ParseTimestamp("2026-01-01T01:00:00Z")
	gen2, _ := accounts.NewGeneration(2)
	acc2 := acc1
	acc2.CredentialGeneration = gen2
	acc2.UpdatedAt = ts2

	_, err = stateRepo.Commit(ctx, app.CommitRequest{
		ExpectedRevision: 1,
		Accounts: []app.StateAccount{{
			Account:    acc2,
			Credential: dummyCred2{},
		}},
		AccountGenerationPreconditions: []app.AccountGenerationPrecondition{{
			AccountID:          aID,
			ExpectedPresence:   true,
			ExpectedGeneration: &gen1,
		}},
	})
	if err != nil {
		t.Fatalf("state update to generation 2 failed: %v", err)
	}

	// 4. Attempt Catalog Commit expecting Generation 1 (Precondition Race)
	catSnap2, _ := corecatalog.NewSnapshot(owner, gen1, ts, models.FreshnessFresh, sv)
	_, raceErr := catRepo.Commit(ctx, catalog.CommitRequest{
		ExpectedRevision: initialCatRev,
		Snapshot:         catSnap2,
		Provenance:       integrationAuthoritativeTransition(t),
		OwnerPreconditions: []catalog.OwnerPrecondition{{
			Owner:              owner,
			ExpectedPresence:   true,
			ExpectedGeneration: &gen1,
		}},
	})

	if raceErr == nil {
		t.Fatalf("expected catalog commit to fail due to state generation race, got nil")
	}

	// 5. Verify No-Mutation on Catalog (Revision remains unchanged, content unchanged)
	loadedCat, loadErr := catRepo.Load(ctx)
	if loadErr != nil {
		t.Fatalf("failed to load catalog after race: %v", loadErr)
	}
	if loadedCat.Revision != initialCatRev {
		t.Errorf("expected catalog revision %d after rejected race, got %d", initialCatRev, loadedCat.Revision)
	}
	storedSnap, found, _ := loadedCat.Catalog.Get(owner)
	if !found {
		t.Fatalf("stored owner snapshot missing")
	}
	if storedSnap.CredentialGeneration() != gen1 {
		t.Errorf("expected stored generation 1, got %v", storedSnap.CredentialGeneration())
	}
}

func (dummyCred) Usable() bool  { return true }
func (dummyCred2) Usable() bool { return true }

func TestCatalogRepositoryUnavailableMatchesAppErrorIdentity(t *testing.T) {
	if !errors.Is(catalog.ErrCatalogUnavailable, app.ErrCatalogUnavailable) {
		t.Fatal("catalog.ErrCatalogUnavailable does not match app.ErrCatalogUnavailable")
	}

	repo := catalog.NewRepository(nil, nil, nil)
	if _, err := repo.Load(context.Background()); !errors.Is(err, app.ErrCatalogUnavailable) || !errors.Is(err, catalog.ErrCatalogUnavailable) {
		t.Fatalf("nil-fs Load() err = %v, want app.ErrCatalogUnavailable", err)
	}
}

type noopQuotaRepository struct{}

func (noopQuotaRepository) Load(context.Context) (app.QuotaSnapshot, error) {
	return app.QuotaSnapshot{}, nil
}

func (noopQuotaRepository) Commit(context.Context, app.QuotaCommitRequest) (app.QuotaCommitResult, error) {
	return app.QuotaCommitResult{}, nil
}

type stateCredentialUsePort struct {
	stateRepo app.StateRepository
}

func (p stateCredentialUsePort) UseCredential(
	ctx context.Context,
	accountID accounts.AccountID,
	consumer app.CredentialUseConsumer,
) error {
	snap, err := p.stateRepo.Load(ctx)
	if err != nil {
		return err
	}
	for _, sa := range snap.Accounts {
		if sa.Account.ID == accountID {
			return consumer(ctx, sa.Account, sa.Account.CredentialGeneration, []byte("test-access-token"))
		}
	}
	return errors.New("account_not_found")
}

type barrierModelSource struct {
	mu       sync.Mutex
	expected int
	arrived  int
	release  chan struct{}
	wave     atomic.Int64
}

func newBarrierModelSource(expected int) *barrierModelSource {
	return &barrierModelSource{
		expected: expected,
		release:  make(chan struct{}),
	}
}

func (s *barrierModelSource) resetBarrier(wave int64) {
	s.mu.Lock()
	s.arrived = 0
	s.release = make(chan struct{})
	s.wave.Store(wave)
	s.mu.Unlock()
}

func (s *barrierModelSource) Discover(
	ctx context.Context,
	account accounts.Account,
	_ []byte,
) (models.ServingVariants, error) {
	s.mu.Lock()
	s.arrived++
	release := s.release
	if s.arrived == s.expected {
		close(release)
	}
	s.mu.Unlock()

	select {
	case <-release:
	case <-ctx.Done():
		return models.ServingVariants{}, ctx.Err()
	}

	wave := s.wave.Load()
	modelName := fmt.Sprintf("gemini-%s-w%d", account.ID.String(), wave)
	hostID, err := models.ParseHostModelID(modelName)
	if err != nil {
		return models.ServingVariants{}, err
	}
	providerModelID, err := models.ParseProviderModelID(modelName)
	if err != nil {
		return models.ServingVariants{}, err
	}
	upstreamID, err := models.ParseUpstreamExecutionModelID(modelName)
	if err != nil {
		return models.ServingVariants{}, err
	}
	familyID, err := models.ParseFamilyID("gemini")
	if err != nil {
		return models.ServingVariants{}, err
	}
	variant, err := models.NewServingVariant(models.ServingVariantInput{
		HostModelID:              hostID,
		ProviderModelID:          providerModelID,
		UpstreamExecutionModelID: upstreamID,
		FamilyID:                 familyID,
		DisplayName:              models.AbsentDisplayName(),
		Capabilities:             []models.Capability{models.CapabilityText},
		ContextTokenLimit:        models.AbsentTokenLimit(),
		OutputTokenLimit:         models.AbsentTokenLimit(),
		Freshness:                models.FreshnessFresh,
	})
	if err != nil {
		return models.ServingVariants{}, err
	}
	return models.NewServingVariants([]models.ServingVariant{variant})
}

func TestParallelMultiAccountCoordinatorRefreshPreservesAllProvenanceAndServing(t *testing.T) {
	t.Parallel()
	dir := testhome.PrivateDir(t, ".w8ro-multi-acct-")

	stateTarget, _ := localfs.NewEntryName("state.json")
	catalogTarget, _ := localfs.NewEntryName("catalog.json")
	provenanceTarget, _ := localfs.NewEntryName("catalog-provenance.json")
	sharedLock, _ := localfs.NewEntryName("mutation.lock")

	stateEntry, err := localfs.NewScopedEntry(dir, stateTarget, sharedLock)
	if err != nil {
		t.Fatalf("NewScopedEntry(state): %v", err)
	}
	catalogEntry, err := localfs.NewScopedEntry(dir, catalogTarget, sharedLock)
	if err != nil {
		t.Fatalf("NewScopedEntry(catalog): %v", err)
	}
	provenanceEntry, err := localfs.NewScopedEntry(dir, provenanceTarget, sharedLock)
	if err != nil {
		t.Fatalf("NewScopedEntry(provenance): %v", err)
	}

	stateRepo, err := state.NewRepository(stateEntry, dummyResolver{})
	if err != nil {
		t.Fatalf("state.NewRepository: %v", err)
	}
	stateChecker := app.NewStateRepositoryChecker(stateRepo)
	catRepo := catalog.NewRepository(catalogEntry, provenanceEntry, stateChecker)

	pID, _ := accounts.ParseProviderID("googlegemini")
	aKind, _ := accounts.ParseAccountKind("personal")
	sKey, _ := accounts.ParseScopeKey("personal")
	ts, _ := accounts.ParseTimestamp("2026-01-01T00:00:00Z")
	gen1, _ := accounts.NewGeneration(1)

	idA, _ := accounts.ParseAccountID("acct-alpha-001")
	idB, _ := accounts.ParseAccountID("acct-beta-002")
	labelA, _ := accounts.ParseDisplayLabel("Alpha")
	labelB, _ := accounts.ParseDisplayLabel("Beta")

	accA := accounts.Account{
		ID:                   idA,
		ProviderID:           pID,
		Kind:                 aKind,
		ScopeKey:             sKey,
		DisplayLabel:         labelA,
		CreatedAt:            ts,
		UpdatedAt:            ts,
		CredentialGeneration: gen1,
		AuthenticationState:  accounts.AuthenticationReady,
		SetupState:           accounts.SetupReady,
	}
	accB := accounts.Account{
		ID:                   idB,
		ProviderID:           pID,
		Kind:                 aKind,
		ScopeKey:             sKey,
		DisplayLabel:         labelB,
		CreatedAt:            ts,
		UpdatedAt:            ts,
		CredentialGeneration: gen1,
		AuthenticationState:  accounts.AuthenticationReady,
		SetupState:           accounts.SetupReady,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	if _, err := stateRepo.Commit(ctx, app.CommitRequest{
		ExpectedRevision: 0,
		Accounts: []app.StateAccount{
			{Account: accA, Credential: dummyCred{}},
			{Account: accB, Credential: dummyCred2{}},
		},
		AccountGenerationPreconditions: []app.AccountGenerationPrecondition{
			{AccountID: idA, ExpectedPresence: false},
			{AccountID: idB, ExpectedPresence: false},
		},
	}); err != nil {
		t.Fatalf("stateRepo.Commit: %v", err)
	}

	semanticRev, err := app.ParseModelCatalogSemanticRevision("model-catalog-v1")
	if err != nil {
		t.Fatalf("ParseModelCatalogSemanticRevision: %v", err)
	}
	connInfo, err := app.NewConnectionInfo("Test Provider", []string{"Connect account"}, nil)
	if err != nil {
		t.Fatalf("NewConnectionInfo: %v", err)
	}
	modelSource := newBarrierModelSource(2)
	registry, err := app.NewProviderRegistry([]app.ProviderRegistration{{
		ProviderID: pID,
		Descriptor: app.ProviderDescriptor{
			ProviderID:  pID,
			DisplayName: "Google Gemini",
			AccountKinds: []app.ProviderKindDescriptor{{
				Kind:           aKind,
				Capabilities:   []app.ProviderCapability{app.ProviderCapabilityModelDiscovery},
				ConnectionInfo: connInfo,
			}},
		},
		CredentialCodec:              dummyCodec{},
		ModelSource:                  modelSource,
		ModelCatalogSemanticRevision: semanticRev,
	}})
	if err != nil {
		t.Fatalf("NewProviderRegistry: %v", err)
	}

	baseClock := time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC)
	var tick atomic.Int64
	coordinator, err := app.NewCatalogCoordinator(
		catRepo,
		noopQuotaRepository{},
		stateCredentialUsePort{stateRepo: stateRepo},
		registry,
		app.CatalogCoordinatorOptions{
			JobTimeout: 10 * time.Second,
			Clock: func() time.Time {
				return baseClock.Add(time.Duration(tick.Add(1)) * time.Second)
			},
		},
	)
	if err != nil {
		t.Fatalf("NewCatalogCoordinator: %v", err)
	}
	defer func() {
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer shutdownCancel()
		if err := coordinator.Shutdown(shutdownCtx); err != nil {
			t.Errorf("coordinator.Shutdown: %v", err)
		}
	}()

	ownerA, _ := corecatalog.NewOwner(pID, idA, aKind, sKey)
	ownerB, _ := corecatalog.NewOwner(pID, idB, aKind, sKey)
	modelRead, err := app.NewModelReadUseCase(catRepo, stateRepo, registry)
	if err != nil {
		t.Fatalf("NewModelReadUseCase: %v", err)
	}

	for wave := int64(1); wave <= 3; wave++ {
		modelSource.resetBarrier(wave)

		start := make(chan struct{})
		type refreshOutcome struct {
			id  accounts.AccountID
			res app.CatalogRefreshResult
		}
		outcomes := make(chan refreshOutcome, 2)
		for _, accountID := range []accounts.AccountID{idA, idB} {
			go func(id accounts.AccountID) {
				<-start
				outcomes <- refreshOutcome{
					id:  id,
					res: coordinator.RefreshAccountCatalogResult(ctx, id),
				}
			}(accountID)
		}
		close(start)

		for range 2 {
			outcome := <-outcomes
			if outcome.res.Err() != nil || outcome.res.TerminalStatus() != app.CatalogRefreshTerminalSucceeded {
				t.Fatalf("wave %d account %s refresh failed: status=%v err=%v",
					wave, outcome.id, outcome.res.TerminalStatus(), outcome.res.Err())
			}
		}

		loaded, err := catRepo.Load(ctx)
		if err != nil {
			t.Fatalf("wave %d catRepo.Load: %v", wave, err)
		}
		if loaded.Catalog.Len() != 2 {
			t.Fatalf("wave %d catalog len = %d, want 2", wave, loaded.Catalog.Len())
		}
		if loaded.Provenance.Status() != app.CatalogProvenanceDocumentValid {
			t.Fatalf("wave %d provenance status = %v, want valid", wave, loaded.Provenance.Status())
		}
		for _, owner := range []corecatalog.Owner{ownerA, ownerB} {
			snap, found, getErr := loaded.Catalog.Get(owner)
			if getErr != nil || !found {
				t.Fatalf("wave %d owner %s missing from catalog: found=%v err=%v", wave, owner.AccountID(), found, getErr)
			}
			binding, ok := loaded.Provenance.Binding(owner)
			if !ok {
				t.Fatalf("wave %d owner %s provenance binding dropped", wave, owner.AccountID())
			}
			if !binding.Owner().Equal(owner) ||
				binding.CredentialGeneration() != snap.CredentialGeneration() ||
				binding.FetchedAt() != snap.FetchedAt() ||
				binding.SemanticRevision() != semanticRev {
				t.Fatalf("wave %d owner %s provenance binding mismatch", wave, owner.AccountID())
			}
		}

		readResult, err := modelRead.Execute(ctx)
		if err != nil {
			t.Fatalf("wave %d modelRead.Execute: %v", wave, err)
		}
		if readResult.ModelCatalogRefreshRequired {
			t.Fatalf("wave %d unexpectedly flagged ModelCatalogRefreshRequired after both accounts succeeded", wave)
		}
		if readResult.OmittedVariants != 0 || readResult.ModelCatalogIdentityConflicts != 0 {
			t.Fatalf("wave %d unexpected projection anomalies: omitted=%d conflicts=%d",
				wave, readResult.OmittedVariants, readResult.ModelCatalogIdentityConflicts)
		}
		seenModels := make(map[string]bool, len(readResult.Rows))
		for _, row := range readResult.Rows {
			seenModels[row.HostModelID.String()] = true
		}
		wantA := fmt.Sprintf("gemini-%s-w%d", idA.String(), wave)
		wantB := fmt.Sprintf("gemini-%s-w%d", idB.String(), wave)
		if !seenModels[wantA] || !seenModels[wantB] {
			t.Fatalf("wave %d serving projection missing models: got=%v want=%s,%s", wave, seenModels, wantA, wantB)
		}
	}
}
