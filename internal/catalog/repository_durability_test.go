package catalog

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	corecatalog "github.com/abenzerps/w8ro/internal/core/catalog"
	"github.com/abenzerps/w8ro/internal/core/models"
	"github.com/abenzerps/w8ro/internal/localfs"
)

type sequenceStateChecker struct {
	mu       sync.Mutex
	calls    int
	failFrom int
	state    app.StateAccountPrecondition
}

func (c *sequenceStateChecker) CheckStatePrecondition(
	_ context.Context,
	_ accounts.ProviderID,
	_ accounts.AccountID,
) (app.StateAccountPrecondition, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	if c.failFrom > 0 && c.calls >= c.failFrom {
		return app.StateAccountPrecondition{}, false, nil
	}
	return c.state, true, nil
}

func (c *sequenceStateChecker) reset(failFrom int) {
	c.mu.Lock()
	c.calls = 0
	c.failFrom = failFrom
	c.mu.Unlock()
}

type noopQuotaRepository struct{}

func (noopQuotaRepository) Load(context.Context) (app.QuotaSnapshot, error) {
	return app.QuotaSnapshot{Owners: []app.QuotaOwnerEnvelope{}}, nil
}

func (noopQuotaRepository) Commit(context.Context, app.QuotaCommitRequest) (app.QuotaCommitResult, error) {
	return app.QuotaCommitResult{}, app.ErrQuotaUnavailable
}

type staticProviderCredential struct{}

func (staticProviderCredential) Usable() bool                 { return true }
func (staticProviderCredential) String() string               { return "[REDACTED]" }
func (staticProviderCredential) GoString() string             { return "[REDACTED]" }
func (staticProviderCredential) Format(s fmt.State, _ rune)   { _, _ = s.Write([]byte("[REDACTED]")) }
func (staticProviderCredential) MarshalJSON() ([]byte, error) { return nil, errors.New("redacted") }
func (staticProviderCredential) Dispose()                     {}

type staticCredentialCodec struct{}

func (staticCredentialCodec) Encode(accounts.Account, app.ProviderCredential) (*app.EncodedCredential, error) {
	return app.NewEncodedCredential(1, nil)
}

func (staticCredentialCodec) Decode(accounts.Account, *app.EncodedCredential) (app.ProviderCredential, error) {
	return staticProviderCredential{}, nil
}

func (staticCredentialCodec) Validate(accounts.Account, app.ProviderCredential) error {
	return nil
}

type staticCredentialUsePort struct {
	account accounts.Account
	gen     accounts.Generation
}

func (p staticCredentialUsePort) UseCredential(
	ctx context.Context,
	_ accounts.AccountID,
	consumer app.CredentialUseConsumer,
) error {
	return consumer(ctx, p.account, p.gen, []byte("SENTINEL_ACCESS_TOKEN"))
}

type staticModelSource struct {
	variants models.ServingVariants
	err      error
}

func (s staticModelSource) Discover(
	_ context.Context,
	_ accounts.Account,
	_ []byte,
) (models.ServingVariants, error) {
	if s.err != nil {
		return models.ServingVariants{}, s.err
	}
	return s.variants, nil
}

type countingCatalogRepository struct {
	Repository
	commitCalls atomic.Int32
}

func (r *countingCatalogRepository) Commit(ctx context.Context, req CommitRequest) (CommitResult, error) {
	r.commitCalls.Add(1)
	return r.Repository.Commit(ctx, req)
}

type phaseTwoStaleReadPair struct {
	localfsCatalogPair
	inTransaction atomic.Bool
	tamperOnce    atomic.Bool
	tamperedBytes []byte
}

func (p *phaseTwoStaleReadPair) ReadCatalog(ctx context.Context, limit int64) ([]byte, bool, error) {
	if p.inTransaction.Load() && p.tamperOnce.CompareAndSwap(true, false) {
		return append([]byte(nil), p.tamperedBytes...), true, nil
	}
	return p.localfsCatalogPair.ReadCatalog(ctx, limit)
}

func (p *phaseTwoStaleReadPair) WithExclusiveRecoveryPair(
	ctx context.Context,
	catalogLimit int64,
	provenanceLimit int64,
	catalogCallback func(current []byte, exists bool, oversize bool, replace func([]byte) error) error,
	provenanceCallback func(current []byte, exists bool, oversize bool, replace func([]byte) error) error,
) error {
	p.inTransaction.Store(true)
	defer p.inTransaction.Store(false)
	return p.localfsCatalogPair.WithExclusiveRecoveryPair(
		ctx,
		catalogLimit,
		provenanceLimit,
		catalogCallback,
		provenanceCallback,
	)
}

func durabilityCoordinatorFixture(
	t *testing.T,
	repo Repository,
	discoveryErr error,
) (*app.CatalogCoordinator, accounts.Account, corecatalog.Owner) {
	t.Helper()
	providerID, err := accounts.ParseProviderID("google-gemini")
	if err != nil {
		t.Fatal(err)
	}
	accountID, err := accounts.ParseAccountID("acct-durability-01")
	if err != nil {
		t.Fatal(err)
	}
	kind, err := accounts.ParseAccountKind("personal")
	if err != nil {
		t.Fatal(err)
	}
	scopeKey, err := accounts.ParseScopeKey("personal")
	if err != nil {
		t.Fatal(err)
	}
	gen, err := accounts.NewGeneration(1)
	if err != nil {
		t.Fatal(err)
	}
	createdAt, err := accounts.ParseTimestamp("2026-01-01T00:00:00Z")
	if err != nil {
		t.Fatal(err)
	}
	displayLabel, err := accounts.ParseDisplayLabel("Durability Test Account")
	if err != nil {
		t.Fatal(err)
	}
	account := accounts.Account{
		ID:                   accountID,
		ProviderID:           providerID,
		Kind:                 kind,
		ScopeKey:             scopeKey,
		DisplayLabel:         displayLabel,
		CredentialGeneration: gen,
		AuthenticationState:  accounts.AuthenticationReady,
		SetupState:           accounts.SetupReady,
		CreatedAt:            createdAt,
		UpdatedAt:            createdAt,
	}
	if err := account.Validate(); err != nil {
		t.Fatal(err)
	}
	owner, err := corecatalog.NewOwner(providerID, accountID, kind, scopeKey)
	if err != nil {
		t.Fatal(err)
	}
	variants := mustSnapshot(t, owner, "gemini-2.5-pro").Variants()

	semanticRev, err := app.ParseModelCatalogSemanticRevision("model-catalog-v1")
	if err != nil {
		t.Fatal(err)
	}
	registry, err := app.NewProviderRegistry([]app.ProviderRegistration{{
		ProviderID: providerID,
		Descriptor: app.ProviderDescriptor{
			ProviderID:  providerID,
			DisplayName: "Google Gemini",
			AccountKinds: []app.ProviderKindDescriptor{{
				Kind:         kind,
				Capabilities: []app.ProviderCapability{app.ProviderCapabilityModelDiscovery},
			}},
		},
		CredentialCodec:              staticCredentialCodec{},
		ModelSource:                  staticModelSource{variants: variants, err: discoveryErr},
		ModelCatalogSemanticRevision: semanticRev,
	}})
	if err != nil {
		t.Fatal(err)
	}

	coordinator, err := app.NewCatalogCoordinator(
		repo,
		noopQuotaRepository{},
		staticCredentialUsePort{account: account, gen: gen},
		registry,
		app.CatalogCoordinatorOptions{
			Clock: func() time.Time { return time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC) },
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = coordinator.Shutdown(shutdownCtx)
	})
	return coordinator, account, owner
}

func newRealLocalFSCatalogPair(t *testing.T) (localfsCatalogPair, string) {
	t.Helper()
	root := repositoryTestRoot(t)
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatalf("mkdir root: %v", err)
	}
	catalogName, err := localfs.NewEntryName("catalog.json")
	if err != nil {
		t.Fatal(err)
	}
	provenanceName, err := localfs.NewEntryName("catalog-provenance.json")
	if err != nil {
		t.Fatal(err)
	}
	lockName, err := localfs.NewEntryName("mutation.lock")
	if err != nil {
		t.Fatal(err)
	}
	catalogEntry, err := localfs.NewScopedEntry(root, catalogName, lockName)
	if err != nil {
		t.Fatal(err)
	}
	provenanceEntry, err := localfs.NewScopedEntry(root, provenanceName, lockName)
	if err != nil {
		t.Fatal(err)
	}
	return localfsCatalogPair{
		catalog:    catalogEntry,
		provenance: provenanceEntry,
	}, root
}

func TestCatalogDurabilityPreservationAcrossFiveScenarios(t *testing.T) {
	t.Run("phase1 commit then phase2 validateStateSnapshot precondition failure returns unavailable and OutcomeUnknown", func(t *testing.T) {
		pair, root := newRealLocalFSCatalogPair(t)
		owner := mustOwner(t, "google-gemini", "acct-durability-01", "personal", "personal")
		checker := &sequenceStateChecker{
			state:    validMockState(owner, 1),
			failFrom: 2, // Phase 1 succeeds and writes catalog.json; Phase 2 fails with ErrPreconditionFailed.
		}
		realRepo := newRepositoryWithPair(pair, checker)
		countingRepo := &countingCatalogRepository{Repository: realRepo}
		coordinator, account, _ := durabilityCoordinatorFixture(t, countingRepo, nil)

		result := coordinator.RefreshAccountCatalogResult(context.Background(), account.ID)
		if result.TerminalStatus() != app.CatalogRefreshTerminalOutcomeUnknown {
			t.Fatalf("terminal status = %v; want CatalogRefreshTerminalOutcomeUnknown (err=%v)",
				result.TerminalStatus(), result.Err())
		}
		if !errors.Is(result.Err(), ErrCatalogUnavailable) || errors.Is(result.Err(), ErrPreconditionFailed) {
			t.Fatalf("refresh err = %v; want ErrCatalogUnavailable without ErrPreconditionFailed", result.Err())
		}
		if got := countingRepo.commitCalls.Load(); got != 1 {
			t.Fatalf("commit calls = %d; want 1", got)
		}
		if _, statErr := os.Stat(filepath.Join(root, "catalog.json")); statErr != nil {
			t.Fatalf("expected phase1 catalog.json to exist on disk: %v", statErr)
		}

		// Parity check on pairedMemoryStore.
		memStore := newPairedMemoryStore()
		memChecker := &sequenceStateChecker{state: validMockState(owner, 1), failFrom: 2}
		memRepo := newRepositoryWithPair(memStore, memChecker)
		snapshot := mustSnapshot(t, owner, "gemini-2.5-pro")
		_, err := memRepo.Commit(deadlineContext(t), authoritativeRequest(t, 0, snapshot, false))
		if !errors.Is(err, ErrCatalogUnavailable) || errors.Is(err, ErrPreconditionFailed) {
			t.Fatalf("pairedMemoryStore phase2 precondition after phase1 commit = %v; want ErrCatalogUnavailable", err)
		}
	})

	t.Run("phase1 commit then phase2 loadExpectedCatalogUnderLock stale revision returns unavailable and OutcomeUnknown without CAS retry", func(t *testing.T) {
		pair, root := newRealLocalFSCatalogPair(t)
		owner := mustOwner(t, "google-gemini", "acct-durability-01", "personal", "personal")
		checker := &sequenceStateChecker{state: validMockState(owner, 1)}

		otherCatalog := corecatalog.NewCatalog()
		if err := otherCatalog.Put(mustSnapshot(t, owner, "gemini-other")); err != nil {
			t.Fatal(err)
		}
		tamperedBytes, err := CanonicalEncodeCatalog(otherCatalog, 999999)
		if err != nil {
			t.Fatal(err)
		}
		wrappedPair := &phaseTwoStaleReadPair{
			localfsCatalogPair: pair,
			tamperedBytes:      tamperedBytes,
		}
		wrappedPair.tamperOnce.Store(true)

		realRepo := newRepositoryWithPair(wrappedPair, checker)
		countingRepo := &countingCatalogRepository{Repository: realRepo}
		coordinator, account, _ := durabilityCoordinatorFixture(t, countingRepo, nil)

		result := coordinator.RefreshAccountCatalogResult(context.Background(), account.ID)
		if result.TerminalStatus() != app.CatalogRefreshTerminalOutcomeUnknown {
			t.Fatalf("terminal status = %v; want CatalogRefreshTerminalOutcomeUnknown (err=%v)",
				result.TerminalStatus(), result.Err())
		}
		if !errors.Is(result.Err(), ErrCatalogUnavailable) || errors.Is(result.Err(), ErrStaleRevision) {
			t.Fatalf("refresh err = %v; want ErrCatalogUnavailable without ErrStaleRevision", result.Err())
		}
		if got := countingRepo.commitCalls.Load(); got != 1 {
			t.Fatalf("commit calls = %d; want 1 (no CAS retry loop after phase1 durability error)", got)
		}
		if _, statErr := os.Stat(filepath.Join(root, "catalog.json")); statErr != nil {
			t.Fatalf("expected phase1 catalog.json on disk: %v", statErr)
		}

		// Parity check on pairedMemoryStore.
		memStore := newPairedMemoryStore()
		memRepo := newRepositoryWithPair(memStore, newOwnerMapStateChecker(owner))
		memStore.provenance.beforeRecovery = func(int) {
			memStore.catalog.set(tamperedBytes, true)
		}
		snapshot := mustSnapshot(t, owner, "gemini-2.5-pro")
		_, err = memRepo.Commit(deadlineContext(t), authoritativeRequest(t, 0, snapshot, false))
		if !errors.Is(err, ErrCatalogUnavailable) || errors.Is(err, ErrStaleRevision) {
			t.Fatalf("pairedMemoryStore phase2 stale revision after phase1 commit = %v; want ErrCatalogUnavailable", err)
		}
	})

	t.Run("phase1 noop then phase2 replace and lease close error returns CodeDurability and ErrCatalogUnavailable", func(t *testing.T) {
		owner := mustOwner(t, "google-gemini", "acct-durability-01", "personal", "personal")
		snapshot := mustSnapshot(t, owner, "gemini-2.5-pro")
		memRepo, memStore := pairedRepositoryWithStore(owner)

		// Seed catalog.json directly while leaving provenance absent so Phase 1 is a no-op
		// (catalogChanged == false) and Phase 2 replaces catalog-provenance.json.
		cat := corecatalog.NewCatalog()
		if err := cat.Put(snapshot); err != nil {
			t.Fatal(err)
		}
		encodedCatalog, err := CanonicalEncodeCatalog(cat, 7)
		if err != nil {
			t.Fatal(err)
		}
		memStore.catalog.set(encodedCatalog, true)
		memStore.pair.closeErr = errors.Join(errors.New("SENTINEL_CLOSE_IO"), ErrPreconditionFailed)

		result, err := memRepo.Commit(deadlineContext(t), authoritativeRequest(t, 7, snapshot, true))
		if !errors.Is(err, ErrCatalogUnavailable) || errors.Is(err, ErrPreconditionFailed) || result.Changed {
			t.Fatalf("phase2 replace + close error = (%#v, %v); want ErrCatalogUnavailable, changed=false", result, err)
		}
		if _, exists := memStore.provenance.bytes(); !exists {
			t.Fatal("expected phase2 provenance write before close failure")
		}

		// Verify recursive durability detection over joined and nested errors.
		joined := errors.Join(
			ErrStaleRevision,
			codedMemoryFilesystemError{code: localfs.CodeDurability, cause: ErrPreconditionFailed},
		)
		if got := normalizeRepositoryError(joined); !errors.Is(got, ErrCatalogUnavailable) || errors.Is(got, ErrStaleRevision) {
			t.Fatalf("normalizeRepositoryError(joined) = %v; want ErrCatalogUnavailable", got)
		}
	})

	t.Run("phase1 noop then phase2 noop and close error preserves non-durability class", func(t *testing.T) {
		owner := mustOwner(t, "google-gemini", "acct-durability-01", "personal", "personal")
		snapshot := mustSnapshot(t, owner, "gemini-2.5-pro")
		memStore := newPairedMemoryStore()

		closeSentinel := errors.New("SENTINEL_NOOP_CLOSE")
		memStore.pair.closeErr = closeSentinel
		rawErr := memStore.WithExclusiveRecoveryPair(
			deadlineContext(t),
			MaxCatalogDocumentBytes,
			MaxCatalogProvenanceDocumentBytes,
			func([]byte, bool, bool, func([]byte) error) error { return nil },
			func([]byte, bool, bool, func([]byte) error) error { return nil },
		)
		if !errors.Is(rawErr, closeSentinel) || isDurabilityFilesystemError(rawErr) {
			t.Fatalf("no-replace close error = %v; want non-durability closeSentinel", rawErr)
		}

		// When Phase 1 does not replace and Phase 2 returns an uncoded error with a lease
		// close error, the paired store wraps with CodeIOUnavailable (non-durability).
		callbackSentinel := errors.New("SENTINEL_UNCODED_CALLBACK")
		memStore.pair.closeErr = closeSentinel
		combinedRawErr := memStore.WithExclusiveRecoveryPair(
			deadlineContext(t),
			MaxCatalogDocumentBytes,
			MaxCatalogProvenanceDocumentBytes,
			func([]byte, bool, bool, func([]byte) error) error { return nil },
			func([]byte, bool, bool, func([]byte) error) error { return callbackSentinel },
		)
		var coded interface{ Code() localfs.Code }
		if !errors.As(combinedRawErr, &coded) || coded.Code() != localfs.CodeIOUnavailable ||
			!errors.Is(combinedRawErr, callbackSentinel) || !errors.Is(combinedRawErr, closeSentinel) ||
			isDurabilityFilesystemError(combinedRawErr) {
			t.Fatalf("uncoded callback + close error = %v; want CodeIOUnavailable wrapping both causes", combinedRawErr)
		}

		// When Phase 1 does not replace and Phase 2 rejects with ErrPreconditionFailed
		// alongside a lease close error, ErrPreconditionFailed remains provably rejected.
		checker := &sequenceStateChecker{state: validMockState(owner, 1), failFrom: 2}
		memRepo := newRepositoryWithPair(memStore, checker)
		cat := corecatalog.NewCatalog()
		if err := cat.Put(snapshot); err != nil {
			t.Fatal(err)
		}
		encodedCatalog, err := CanonicalEncodeCatalog(cat, 9)
		if err != nil {
			t.Fatal(err)
		}
		memStore.catalog.set(encodedCatalog, true)
		memStore.pair.closeErr = closeSentinel
		_, err = memRepo.Commit(deadlineContext(t), authoritativeRequest(t, 9, snapshot, true))
		if !errors.Is(err, ErrPreconditionFailed) || isDurabilityFilesystemError(err) {
			t.Fatalf("phase1 noop + phase2 precondition + close = %v; want non-durability ErrPreconditionFailed", err)
		}
	})

	t.Run("failureStaleFinalization partial phase1 commit then phase2 precondition failure on real localfs is OutcomeUnknown", func(t *testing.T) {
		pair, root := newRealLocalFSCatalogPair(t)
		owner := mustOwner(t, "google-gemini", "acct-durability-01", "personal", "personal")
		checker := &sequenceStateChecker{state: validMockState(owner, 1)}
		realRepo := newRepositoryWithPair(pair, checker)
		countingRepo := &countingCatalogRepository{Repository: realRepo}

		// Step 1: Seed valid fresh catalog + matching provenance with real localfs.
		seedCoordinator, account, _ := durabilityCoordinatorFixture(t, countingRepo, nil)
		seedResult := seedCoordinator.RefreshAccountCatalogResult(context.Background(), account.ID)
		if seedResult.Err() != nil || seedResult.TerminalStatus() != app.CatalogRefreshTerminalSucceeded {
			t.Fatalf("seed refresh failed: status=%v err=%v", seedResult.TerminalStatus(), seedResult.Err())
		}

		// Step 2: Trigger discovery failure so failureStaleFinalization runs.
		// Phase 1 commits FreshnessStale to catalog.json; Phase 2 fails validateStateSnapshot.
		checker.reset(2)
		countingRepo.commitCalls.Store(0)
		discoveryErr := errors.New("SENTINEL_DISCOVERY_FAILURE")
		failCoordinator, account, _ := durabilityCoordinatorFixture(t, countingRepo, discoveryErr)

		result := failCoordinator.RefreshAccountCatalogResult(context.Background(), account.ID)
		if result.TerminalStatus() != app.CatalogRefreshTerminalOutcomeUnknown {
			t.Fatalf("failure-stale partial commit status = %v; want CatalogRefreshTerminalOutcomeUnknown (err=%v)",
				result.TerminalStatus(), result.Err())
		}
		if got := countingRepo.commitCalls.Load(); got != 1 {
			t.Fatalf("failure-stale commit calls = %d; want 1", got)
		}

		// Confirm Phase 1 actually persisted FreshnessStale to catalog.json on disk.
		rawCatalog, readErr := os.ReadFile(filepath.Join(root, "catalog.json"))
		if readErr != nil {
			t.Fatalf("read catalog.json: %v", readErr)
		}
		decodedCatalog, _, decodeErr := StrictDecodeCatalog(rawCatalog)
		if decodeErr != nil {
			t.Fatalf("decode catalog.json: %v", decodeErr)
		}
		stored, found, getErr := decodedCatalog.Get(owner)
		if getErr != nil || !found || stored.Freshness() != models.FreshnessStale {
			t.Fatalf("on-disk catalog after partial failure-stale commit = found:%v freshness:%v err:%v",
				found, stored.Freshness(), getErr)
		}
	})
}
