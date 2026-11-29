package app

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/core/models"
)

type coordTestQuotaReader struct {
	readCalls   int32
	delay       time.Duration
	readReady   chan struct{}
	readNext    chan struct{}
	readOnce    sync.Once
	contextSeen chan<- coordinatorContextObservation
	envelope    QuotaOwnerEnvelope
	err         error
}

func (r *coordTestQuotaReader) ReadQuota(
	ctx context.Context,
	account accounts.Account,
	accessToken []byte,
) (QuotaOwnerEnvelope, error) {
	atomic.AddInt32(&r.readCalls, 1)
	if r.contextSeen != nil {
		r.contextSeen <- observeCoordinatorContext(ctx)
	}
	if r.readReady != nil {
		r.readOnce.Do(func() { close(r.readReady) })
	}
	if r.readNext != nil {
		select {
		case <-r.readNext:
		case <-ctx.Done():
			return QuotaOwnerEnvelope{}, ctx.Err()
		}
	}
	if r.delay > 0 {
		select {
		case <-time.After(r.delay):
		case <-ctx.Done():
			return QuotaOwnerEnvelope{}, ctx.Err()
		}
	}
	if r.err != nil {
		return QuotaOwnerEnvelope{}, r.err
	}
	if r.envelope.AccountID.Validate() == nil {
		return r.envelope, nil
	}
	now, _ := accounts.ParseTimestamp("2026-07-25T12:00:00Z")
	rem := int64(500_000)
	famID, _ := models.ParseQuotaBucketID("gemini-flash")
	return QuotaOwnerEnvelope{
		ProviderID:           account.ProviderID,
		AccountID:            account.ID,
		CredentialGeneration: account.CredentialGeneration,
		CapturedAt:           now,
		Freshness:            models.FreshnessFresh,
		Buckets: []QuotaBucketRow{
			{BucketID: famID, RemainingMicros: &rem},
		},
	}, nil
}

type failureStaleQuotaRepository struct {
	*memoryQuotaRepository
	contextObserved chan<- coordinatorContextObservation
	finalizationErr error
	waitForDeadline bool
	commitCalls     int32
}

func (r *failureStaleQuotaRepository) Commit(
	ctx context.Context,
	req QuotaCommitRequest,
) (QuotaCommitResult, error) {
	if req.Envelope.Freshness != models.FreshnessStale {
		return r.memoryQuotaRepository.Commit(ctx, req)
	}
	atomic.AddInt32(&r.commitCalls, 1)
	if r.contextObserved != nil {
		r.contextObserved <- observeCoordinatorContext(ctx)
	}
	if r.waitForDeadline {
		<-ctx.Done()
	}
	return QuotaCommitResult{}, r.finalizationErr
}

type quotaCASFailureRepository struct {
	*memoryQuotaRepository
	primaryCommitCalls int32
	staleCommitCalls   int32
}

func (r *quotaCASFailureRepository) Commit(
	ctx context.Context,
	req QuotaCommitRequest,
) (QuotaCommitResult, error) {
	if req.Envelope.Freshness == models.FreshnessStale {
		atomic.AddInt32(&r.staleCommitCalls, 1)
		return r.memoryQuotaRepository.Commit(ctx, req)
	}
	atomic.AddInt32(&r.primaryCommitCalls, 1)
	return QuotaCommitResult{}, ErrQuotaStaleRevision
}

func setupQuotaTestEnv(t *testing.T, kindStr string) (
	accounts.Account,
	accounts.Generation,
	*ProviderRegistry,
	*coordTestQuotaReader,
) {
	t.Helper()
	pID, _ := accounts.ParseProviderID("googlegemini")
	aID, _ := accounts.ParseAccountID("acc-quota-123456789")
	aKind, _ := accounts.ParseAccountKind(kindStr)
	sKey, _ := accounts.ParseScopeKey("scope-test")
	disp, _ := accounts.ParseDisplayLabel("Test Account")
	gen, _ := accounts.NewGeneration(1)
	ts, _ := accounts.ParseTimestamp("2026-07-25T10:00:00Z")

	acc := accounts.Account{
		ID:                   aID,
		ProviderID:           pID,
		Kind:                 aKind,
		ScopeKey:             sKey,
		DisplayLabel:         disp,
		ManualInactive:       false,
		AuthenticationState:  accounts.AuthenticationReady,
		SetupState:           accounts.SetupReady,
		CredentialGeneration: gen,
		CreatedAt:            ts,
		UpdatedAt:            ts,
	}

	reader := &coordTestQuotaReader{}
	regFixture := providerRegistrationFixture(t, pID.String())
	regFixture.Descriptor.AccountKinds[0].Capabilities = []ProviderCapability{ProviderCapabilityQuota}
	regFixture.QuotaReader = reader

	reg, err := NewProviderRegistry([]ProviderRegistration{regFixture})
	if err != nil {
		t.Fatalf("failed to create registry: %v", err)
	}

	return acc, gen, reg, reader
}

func TestQuotaCoordinatorPersonalNormalRefresh(t *testing.T) {
	acc, gen, reg, reader := setupQuotaTestEnv(t, "personal")
	catRepo := newMemoryCatalogRepository()
	quotaRepo := newMemoryQuotaRepository()
	credUse := &testCredentialUsePort{account: acc, credGen: gen, token: []byte("SENTINEL_ACCESS_TOKEN")}

	coord, err := NewCatalogCoordinator(catRepo, quotaRepo, credUse, reg, CatalogCoordinatorOptions{})
	if err != nil {
		t.Fatalf("NewCatalogCoordinator failed: %v", err)
	}

	snap, err := coord.RefreshAccountQuota(context.Background(), acc.ID)
	if err != nil {
		t.Fatalf("RefreshAccountQuota failed: %v", err)
	}

	if snap.Revision != 2 {
		t.Errorf("expected quota revision 2, got %d", snap.Revision)
	}
	if atomic.LoadInt32(&reader.readCalls) != 1 {
		t.Errorf("expected 1 ReadQuota call, got %d", reader.readCalls)
	}
	if len(snap.Owners) != 1 {
		t.Fatalf("expected 1 owner in snapshot, got %d", len(snap.Owners))
	}
	if snap.Owners[0].AccountID != acc.ID {
		t.Errorf("expected owner account ID %s, got %s", acc.ID, snap.Owners[0].AccountID)
	}
}

func TestQuotaCoordinatorOtherKindExclusionNoCallNoMutation(t *testing.T) {
	acc, gen, reg, reader := setupQuotaTestEnv(t, "other-kind")
	catRepo := newMemoryCatalogRepository()
	quotaRepo := newMemoryQuotaRepository()
	credUse := &testCredentialUsePort{account: acc, credGen: gen, token: []byte("SENTINEL_ACCESS_TOKEN")}

	coord, err := NewCatalogCoordinator(catRepo, quotaRepo, credUse, reg, CatalogCoordinatorOptions{})
	if err != nil {
		t.Fatalf("NewCatalogCoordinator failed: %v", err)
	}

	_, err = coord.RefreshAccountQuota(context.Background(), acc.ID)
	if err == nil {
		t.Fatalf("expected error for OtherKind account quota refresh, got nil")
	}

	if atomic.LoadInt32(&reader.readCalls) != 0 {
		t.Errorf("expected 0 ReadQuota calls for OtherKind account, got %d", reader.readCalls)
	}

	snap, loadErr := quotaRepo.Load(context.Background())
	if loadErr != nil {
		t.Fatalf("quotaRepo.Load failed: %v", loadErr)
	}
	if len(snap.Owners) != 0 {
		t.Errorf("expected 0 owners committed for OtherKind account, got %d", len(snap.Owners))
	}
}

func TestQuotaCoordinatorAuthorizesByProviderCapabilityQuota(t *testing.T) {
	t.Run("non-personal account kind with quota capability refreshes and commits", func(t *testing.T) {
		pID, _ := accounts.ParseProviderID("second-provider")
		aID, _ := accounts.ParseAccountID("acc-workspace-1")
		aKind, _ := accounts.ParseAccountKind("workspace")
		sKey, _ := accounts.ParseScopeKey("workspace-scope")
		disp, _ := accounts.ParseDisplayLabel("Workspace Account")
		gen, _ := accounts.NewGeneration(1)
		ts, _ := accounts.ParseTimestamp("2026-07-25T10:00:00Z")

		acc := accounts.Account{
			ID:                   aID,
			ProviderID:           pID,
			Kind:                 aKind,
			ScopeKey:             sKey,
			DisplayLabel:         disp,
			AuthenticationState:  accounts.AuthenticationReady,
			SetupState:           accounts.SetupReady,
			CredentialGeneration: gen,
			CreatedAt:            ts,
			UpdatedAt:            ts,
		}
		reader := &coordTestQuotaReader{}
		regFixture := providerRegistrationFixture(t, pID.String())
		regFixture.Descriptor.AccountKinds = []ProviderKindDescriptor{
			{
				Kind:         aKind,
				Capabilities: []ProviderCapability{ProviderCapabilityQuota},
			},
		}
		regFixture.QuotaReader = reader
		reg, err := NewProviderRegistry([]ProviderRegistration{regFixture})
		if err != nil {
			t.Fatalf("NewProviderRegistry failed: %v", err)
		}

		catRepo := newMemoryCatalogRepository()
		quotaRepo := newMemoryQuotaRepository()
		credUse := &testCredentialUsePort{account: acc, credGen: gen, token: []byte("SENTINEL_ACCESS_TOKEN")}
		coord, err := NewCatalogCoordinator(catRepo, quotaRepo, credUse, reg, CatalogCoordinatorOptions{})
		if err != nil {
			t.Fatalf("NewCatalogCoordinator failed: %v", err)
		}

		snap, err := coord.RefreshAccountQuota(context.Background(), acc.ID)
		if err != nil {
			t.Fatalf("RefreshAccountQuota for quota-capable non-personal kind failed: %v", err)
		}
		if atomic.LoadInt32(&reader.readCalls) != 1 {
			t.Fatalf("readCalls = %d, want 1", reader.readCalls)
		}
		if len(snap.Owners) != 1 || snap.Owners[0].ProviderID != pID || snap.Owners[0].AccountID != aID {
			t.Fatalf("unexpected committed quota owners: %+v", snap.Owners)
		}
	})

	t.Run("personal account kind without quota capability fails closed without mutation", func(t *testing.T) {
		pID, _ := accounts.ParseProviderID("no-quota-provider")
		aID, _ := accounts.ParseAccountID("acc-personal-no-quota")
		aKind, _ := accounts.ParseAccountKind("personal")
		sKey, _ := accounts.ParseScopeKey("personal")
		disp, _ := accounts.ParseDisplayLabel("No Quota Personal")
		gen, _ := accounts.NewGeneration(1)
		ts, _ := accounts.ParseTimestamp("2026-07-25T10:00:00Z")

		acc := accounts.Account{
			ID:                   aID,
			ProviderID:           pID,
			Kind:                 aKind,
			ScopeKey:             sKey,
			DisplayLabel:         disp,
			AuthenticationState:  accounts.AuthenticationReady,
			SetupState:           accounts.SetupReady,
			CredentialGeneration: gen,
			CreatedAt:            ts,
			UpdatedAt:            ts,
		}
		regFixture := providerRegistrationFixture(t, pID.String())
		regFixture.Descriptor.AccountKinds = []ProviderKindDescriptor{
			{
				Kind:         aKind,
				Capabilities: nil,
			},
		}
		regFixture.QuotaReader = nil
		reg, err := NewProviderRegistry([]ProviderRegistration{regFixture})
		if err != nil {
			t.Fatalf("NewProviderRegistry failed: %v", err)
		}

		catRepo := newMemoryCatalogRepository()
		quotaRepo := newMemoryQuotaRepository()
		credUse := &testCredentialUsePort{account: acc, credGen: gen, token: []byte("SENTINEL_ACCESS_TOKEN")}
		coord, err := NewCatalogCoordinator(catRepo, quotaRepo, credUse, reg, CatalogCoordinatorOptions{})
		if err != nil {
			t.Fatalf("NewCatalogCoordinator failed: %v", err)
		}

		if _, err := coord.RefreshAccountQuota(context.Background(), acc.ID); err == nil {
			t.Fatal("expected error for personal kind without quota capability")
		}
		snap, loadErr := quotaRepo.Load(context.Background())
		if loadErr != nil {
			t.Fatalf("quotaRepo.Load failed: %v", loadErr)
		}
		if len(snap.Owners) != 0 {
			t.Fatalf("expected 0 committed owners, got %d", len(snap.Owners))
		}
	})
}

func TestQuotaCoordinatorIneligiblePersonalNoCallNoMutation(t *testing.T) {
	acc, gen, reg, reader := setupQuotaTestEnv(t, "personal")
	acc.ManualInactive = true // Ineligible

	catRepo := newMemoryCatalogRepository()
	quotaRepo := newMemoryQuotaRepository()
	credUse := &testCredentialUsePort{account: acc, credGen: gen, token: []byte("SENTINEL_ACCESS_TOKEN")}

	coord, err := NewCatalogCoordinator(catRepo, quotaRepo, credUse, reg, CatalogCoordinatorOptions{})
	if err != nil {
		t.Fatalf("NewCatalogCoordinator failed: %v", err)
	}

	_, err = coord.RefreshAccountQuota(context.Background(), acc.ID)
	if err == nil {
		t.Fatalf("expected error for inactive Personal account, got nil")
	}

	if atomic.LoadInt32(&reader.readCalls) != 0 {
		t.Errorf("expected 0 ReadQuota calls for inactive account, got %d", reader.readCalls)
	}
}

func TestQuotaCoordinatorCoalescing(t *testing.T) {
	acc, gen, reg, reader := setupQuotaTestEnv(t, "personal")
	reader.delay = 50 * time.Millisecond
	catRepo := newMemoryCatalogRepository()
	quotaRepo := newMemoryQuotaRepository()
	credUse := &testCredentialUsePort{account: acc, credGen: gen, token: []byte("SENTINEL_ACCESS_TOKEN")}

	coord, err := NewCatalogCoordinator(catRepo, quotaRepo, credUse, reg, CatalogCoordinatorOptions{})
	if err != nil {
		t.Fatalf("NewCatalogCoordinator failed: %v", err)
	}

	const concurrentCount = 5
	var wg sync.WaitGroup
	errs := make([]error, concurrentCount)
	snaps := make([]QuotaSnapshot, concurrentCount)

	wg.Add(concurrentCount)
	for i := 0; i < concurrentCount; i++ {
		idx := i
		go func() {
			defer wg.Done()
			snaps[idx], errs[idx] = coord.RefreshAccountQuota(context.Background(), acc.ID)
		}()
	}
	wg.Wait()

	for i := 0; i < concurrentCount; i++ {
		if errs[i] != nil {
			t.Errorf("caller %d failed: %v", i, errs[i])
		}
		if snaps[i].Revision != 2 {
			t.Errorf("caller %d got revision %d, expected 2", i, snaps[i].Revision)
		}
	}

	if atomic.LoadInt32(&reader.readCalls) != 1 {
		t.Errorf("expected exactly 1 ReadQuota call due to coalescing, got %d", reader.readCalls)
	}
}

func TestQuotaCoordinatorCanceledWaiterReleasesCapacityExactlyOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		acc, gen, reg, reader := setupQuotaTestEnv(t, "personal")
		reader.readReady = make(chan struct{})
		reader.readNext = make(chan struct{})
		coord, err := NewCatalogCoordinator(
			newMemoryCatalogRepository(),
			newMemoryQuotaRepository(),
			&testCredentialUsePort{account: acc, credGen: gen, token: []byte("SENTINEL_ACCESS_TOKEN")},
			reg,
			CatalogCoordinatorOptions{MaxWaitersPerJob: 2},
		)
		if err != nil {
			t.Fatal(err)
		}
		defer coord.Shutdown(context.Background())

		ownerDone := make(chan error, 1)
		go func() {
			_, refreshErr := coord.RefreshAccountQuota(context.Background(), acc.ID)
			ownerDone <- refreshErr
		}()
		select {
		case <-reader.readReady:
		case <-time.After(time.Second):
			t.Fatal("owner did not reach quota fetch")
		}
		assertWaiters := coordinatorQuotaWaiterAssertion(t, coord, acc.ID)
		assertWaiters(1)

		canceledCtx, cancel := context.WithCancel(context.Background())
		canceledDone := make(chan error, 1)
		go func() {
			_, refreshErr := coord.RefreshAccountQuota(canceledCtx, acc.ID)
			canceledDone <- refreshErr
		}()
		assertWaiters(2)
		cancel()
		if canceledErr := <-canceledDone; !errors.Is(canceledErr, context.Canceled) {
			t.Fatalf("canceled waiter returned %v", canceledErr)
		}
		assertWaiters(1)

		replacementDone := make(chan error, 1)
		go func() {
			_, refreshErr := coord.RefreshAccountQuota(context.Background(), acc.ID)
			replacementDone <- refreshErr
		}()
		assertWaiters(2)
		if _, capacityErr := coord.RefreshAccountQuota(context.Background(), acc.ID); !errors.Is(
			capacityErr,
			ErrCatalogCoordinatorCapacityExceeded,
		) {
			t.Fatalf("full waiter capacity returned %v", capacityErr)
		}

		close(reader.readNext)
		if ownerErr := <-ownerDone; ownerErr != nil {
			t.Fatalf("owner refresh failed: %v", ownerErr)
		}
		if replacementErr := <-replacementDone; replacementErr != nil {
			t.Fatalf("replacement waiter failed: %v", replacementErr)
		}
		assertWaiters(0)
	})
}

func TestQuotaCoordinatorWaiterCancellationCompletionRace(t *testing.T) {
	const iterations = 16
	for iteration := 0; iteration < iterations; iteration++ {
		synctest.Test(t, func(t *testing.T) {
			acc, gen, reg, reader := setupQuotaTestEnv(t, "personal")
			reader.readReady = make(chan struct{})
			reader.readNext = make(chan struct{})
			coord, err := NewCatalogCoordinator(
				newMemoryCatalogRepository(),
				newMemoryQuotaRepository(),
				&testCredentialUsePort{account: acc, credGen: gen, token: []byte("SENTINEL_ACCESS_TOKEN")},
				reg,
				CatalogCoordinatorOptions{MaxWaitersPerJob: 2},
			)
			if err != nil {
				t.Fatal(err)
			}
			defer coord.Shutdown(context.Background())

			ownerDone := make(chan error, 1)
			go func() {
				_, refreshErr := coord.RefreshAccountQuota(context.Background(), acc.ID)
				ownerDone <- refreshErr
			}()
			select {
			case <-reader.readReady:
			case <-time.After(time.Second):
				t.Fatalf("iteration %d owner did not reach quota fetch", iteration)
			}
			assertWaiters := coordinatorQuotaWaiterAssertion(t, coord, acc.ID)

			waiterCtx, cancelWaiter := context.WithCancel(context.Background())
			waiterDone := make(chan error, 1)
			go func() {
				_, refreshErr := coord.RefreshAccountQuota(waiterCtx, acc.ID)
				waiterDone <- refreshErr
			}()
			assertWaiters(2)

			startRace := make(chan struct{})
			var raceWG sync.WaitGroup
			raceWG.Add(2)
			go func() {
				defer raceWG.Done()
				<-startRace
				cancelWaiter()
			}()
			go func() {
				defer raceWG.Done()
				<-startRace
				close(reader.readNext)
			}()
			close(startRace)
			raceWG.Wait()

			if ownerErr := <-ownerDone; ownerErr != nil {
				t.Fatalf("iteration %d owner refresh failed: %v", iteration, ownerErr)
			}
			waiterErr := <-waiterDone
			if waiterErr != nil && !errors.Is(waiterErr, context.Canceled) {
				t.Fatalf("iteration %d waiter returned %v", iteration, waiterErr)
			}
			assertWaiters(0)
		})
	}
}

func TestQuotaCoordinatorParallelCatalogAndQuotaCoexistence(t *testing.T) {
	acc, gen, _, reader := setupQuotaTestEnv(t, "personal")
	modelSource := &testModelSource{delay: 50 * time.Millisecond}

	regFixture := providerRegistrationFixture(t, acc.ProviderID.String())
	regFixture.Descriptor.AccountKinds[0].Capabilities = []ProviderCapability{ProviderCapabilityModelDiscovery, ProviderCapabilityQuota}
	regFixture.ModelSource = modelSource
	regFixture.QuotaReader = reader

	dualReg, err := NewProviderRegistry([]ProviderRegistration{regFixture})
	if err != nil {
		t.Fatalf("failed to create registry: %v", err)
	}

	catRepo := newMemoryCatalogRepository()
	quotaRepo := newMemoryQuotaRepository()
	credUse := &testCredentialUsePort{account: acc, credGen: gen, token: []byte("SENTINEL_ACCESS_TOKEN")}

	coord, err := NewCatalogCoordinator(catRepo, quotaRepo, credUse, dualReg, CatalogCoordinatorOptions{})
	if err != nil {
		t.Fatalf("NewCatalogCoordinator failed: %v", err)
	}

	var wg sync.WaitGroup
	wg.Add(2)

	var catSnap CatalogSnapshot
	var catErr error
	var quotaSnap QuotaSnapshot
	var quotaErr error

	go func() {
		defer wg.Done()
		catSnap, catErr = coord.RefreshAccountCatalog(context.Background(), acc.ID)
	}()

	go func() {
		defer wg.Done()
		quotaSnap, quotaErr = coord.RefreshAccountQuota(context.Background(), acc.ID)
	}()

	wg.Wait()

	if catErr != nil {
		t.Errorf("RefreshAccountCatalog failed: %v", catErr)
	}
	if quotaErr != nil {
		t.Errorf("RefreshAccountQuota failed: %v", quotaErr)
	}
	if catSnap.Revision != 2 {
		t.Errorf("expected catalog revision 2, got %d", catSnap.Revision)
	}
	if quotaSnap.Revision != 2 {
		t.Errorf("expected quota revision 2, got %d", quotaSnap.Revision)
	}
}

func TestQuotaCoordinatorFailureStaleLKGPreservation(t *testing.T) {
	acc, gen, reg, reader := setupQuotaTestEnv(t, "personal")
	catRepo := newMemoryCatalogRepository()
	quotaRepo := newMemoryQuotaRepository()

	// Seed existing fresh envelope
	capturedAt, _ := accounts.ParseTimestamp("2026-07-25T10:00:00Z")
	rem := int64(800_000)
	famID, _ := models.ParseQuotaBucketID("gemini-pro")
	existingEnv := QuotaOwnerEnvelope{
		ProviderID:           acc.ProviderID,
		AccountID:            acc.ID,
		CredentialGeneration: gen,
		CapturedAt:           capturedAt,
		Freshness:            models.FreshnessFresh,
		Buckets: []QuotaBucketRow{
			{BucketID: famID, RemainingMicros: &rem},
		},
	}
	quotaRepo.owners = []QuotaOwnerEnvelope{existingEnv}

	// Make reader fail
	reader.err = errors.New("upstream_quota_network_error")
	credUse := &testCredentialUsePort{account: acc, credGen: gen, token: []byte("SENTINEL_ACCESS_TOKEN")}

	coord, err := NewCatalogCoordinator(catRepo, quotaRepo, credUse, reg, CatalogCoordinatorOptions{})
	if err != nil {
		t.Fatalf("NewCatalogCoordinator failed: %v", err)
	}

	_, refreshErr := coord.RefreshAccountQuota(context.Background(), acc.ID)
	if refreshErr == nil {
		t.Fatalf("expected quota refresh error, got nil")
	}

	finalSnap, loadErr := quotaRepo.Load(context.Background())
	if loadErr != nil {
		t.Fatalf("quotaRepo.Load failed: %v", loadErr)
	}

	if finalSnap.Revision != 2 {
		t.Fatalf("expected revision 2 (stale commit), got %d", finalSnap.Revision)
	}
	if len(finalSnap.Owners) != 1 {
		t.Fatalf("expected 1 owner preserved, got %d", len(finalSnap.Owners))
	}
	ownerEnv := finalSnap.Owners[0]
	if ownerEnv.Freshness != models.FreshnessStale {
		t.Errorf("expected FreshnessStale post-failure, got %v", ownerEnv.Freshness)
	}
	if len(ownerEnv.Buckets) != 1 || ownerEnv.Buckets[0].BucketID != famID {
		t.Errorf("expected family row gemini-pro preserved, got %v", ownerEnv.Buckets)
	}
}

func TestQuotaCoordinatorFailureStaleUsesReservedContextAndPreservesFailures(t *testing.T) {
	acc, gen, reg, reader := setupQuotaTestEnv(t, "personal")
	primaryContextSeen := make(chan coordinatorContextObservation, 1)
	finalizationContextSeen := make(chan coordinatorContextObservation, 1)
	reader.contextSeen = primaryContextSeen
	reader.delay = time.Second

	capturedAt, _ := accounts.ParseTimestamp("2026-07-25T10:00:00Z")
	remaining := int64(800_000)
	bucketID, _ := models.ParseQuotaBucketID("gemini-pro")
	existingEnv := QuotaOwnerEnvelope{
		ProviderID:           acc.ProviderID,
		AccountID:            acc.ID,
		CredentialGeneration: gen,
		CapturedAt:           capturedAt,
		Freshness:            models.FreshnessFresh,
		Buckets: []QuotaBucketRow{
			{BucketID: bucketID, RemainingMicros: &remaining},
		},
	}
	baseRepo := newMemoryQuotaRepository()
	baseRepo.owners = []QuotaOwnerEnvelope{existingEnv}
	repo := &failureStaleQuotaRepository{
		memoryQuotaRepository: baseRepo,
		contextObserved:       finalizationContextSeen,
		finalizationErr:       ErrQuotaPreconditionFailed,
		waitForDeadline:       true,
	}
	const (
		jobTimeout = 300 * time.Millisecond
		reserve    = 100 * time.Millisecond
	)
	coord, err := NewCatalogCoordinator(
		newMemoryCatalogRepository(),
		repo,
		&testCredentialUsePort{account: acc, credGen: gen, token: []byte("SENTINEL_ACCESS_TOKEN")},
		reg,
		CatalogCoordinatorOptions{
			JobTimeout:                      jobTimeout,
			failureStaleFinalizationReserve: reserve,
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	startedAt := time.Now()
	_, refreshErr := coord.RefreshAccountQuota(context.Background(), acc.ID)
	elapsed := time.Since(startedAt)
	if !errors.Is(refreshErr, context.DeadlineExceeded) {
		t.Fatalf("primary deadline classification was lost: %v", refreshErr)
	}
	if errors.Is(refreshErr, ErrQuotaPreconditionFailed) {
		t.Fatalf("secondary finalization error escaped public chain: %v", refreshErr)
	}
	if refreshErr.Error() != context.DeadlineExceeded.Error() {
		t.Fatalf("secondary detail escaped Error(): %q", refreshErr.Error())
	}
	var terminalErr *coordinatorTerminalError
	if !errors.As(refreshErr, &terminalErr) {
		t.Fatalf("expected typed terminal result, got %T", refreshErr)
	}
	if !errors.Is(terminalErr.primary, context.DeadlineExceeded) ||
		!errors.Is(terminalErr.finalization, ErrQuotaPreconditionFailed) {
		t.Fatalf(
			"terminal failures were not preserved: primary=%v finalization=%v",
			terminalErr.primary,
			terminalErr.finalization,
		)
	}

	primaryObservation := <-primaryContextSeen
	finalizationObservation := <-finalizationContextSeen
	if !primaryObservation.hasDeadline || !finalizationObservation.hasDeadline {
		t.Fatal("primary and finalization contexts must both carry deadlines")
	}
	if primaryObservation.err != nil {
		t.Fatalf("primary context started exhausted: %v", primaryObservation.err)
	}
	if finalizationObservation.err != nil {
		t.Fatalf("finalization reused exhausted primary context: %v", finalizationObservation.err)
	}
	if got := finalizationObservation.deadline.Sub(primaryObservation.deadline); got != reserve {
		t.Fatalf("deadline split = %s, want exact reserve %s", got, reserve)
	}
	if elapsed > jobTimeout+150*time.Millisecond {
		t.Fatalf("job exceeded bounded total: elapsed=%s total=%s", elapsed, jobTimeout)
	}
	if atomic.LoadInt32(&repo.commitCalls) != 1 {
		t.Fatalf("finalization attempts = %d, want 1", repo.commitCalls)
	}

	baseRepo.mu.Lock()
	defer baseRepo.mu.Unlock()
	if baseRepo.revision != 1 || len(baseRepo.owners) != 1 ||
		baseRepo.owners[0].Freshness != models.FreshnessFresh {
		t.Fatalf(
			"failed finalization claimed a stale commit: revision=%d owners=%v",
			baseRepo.revision,
			baseRepo.owners,
		)
	}
}

func TestQuotaCoordinatorSuccessfulFetchCASFailureDoesNotFinalizeStale(t *testing.T) {
	acc, gen, reg, reader := setupQuotaTestEnv(t, "personal")
	capturedAt, _ := accounts.ParseTimestamp("2026-07-25T10:00:00Z")
	remaining := int64(800_000)
	bucketID, _ := models.ParseQuotaBucketID("gemini-pro")
	existingEnv := QuotaOwnerEnvelope{
		ProviderID:           acc.ProviderID,
		AccountID:            acc.ID,
		CredentialGeneration: gen,
		CapturedAt:           capturedAt,
		Freshness:            models.FreshnessFresh,
		Buckets: []QuotaBucketRow{
			{BucketID: bucketID, RemainingMicros: &remaining},
		},
	}
	baseRepo := newMemoryQuotaRepository()
	baseRepo.owners = []QuotaOwnerEnvelope{existingEnv}
	repo := &quotaCASFailureRepository{memoryQuotaRepository: baseRepo}
	coord, err := NewCatalogCoordinator(
		newMemoryCatalogRepository(),
		repo,
		&testCredentialUsePort{account: acc, credGen: gen, token: []byte("SENTINEL_ACCESS_TOKEN")},
		reg,
		CatalogCoordinatorOptions{},
	)
	if err != nil {
		t.Fatal(err)
	}

	_, refreshErr := coord.RefreshAccountQuota(context.Background(), acc.ID)
	if !errors.Is(refreshErr, ErrQuotaStaleRevision) {
		t.Fatalf("primary CAS failure was not preserved: %v", refreshErr)
	}
	if atomic.LoadInt32(&reader.readCalls) != 1 {
		t.Fatalf("ReadQuota calls = %d, want 1", reader.readCalls)
	}
	if atomic.LoadInt32(&repo.primaryCommitCalls) != 1 {
		t.Fatalf("primary commit calls = %d, want 1", repo.primaryCommitCalls)
	}
	if atomic.LoadInt32(&repo.staleCommitCalls) != 0 {
		t.Fatalf("successful fetch CAS failure triggered %d stale commits", repo.staleCommitCalls)
	}

	baseRepo.mu.Lock()
	defer baseRepo.mu.Unlock()
	if baseRepo.revision != 1 || len(baseRepo.owners) != 1 ||
		baseRepo.owners[0].Freshness != models.FreshnessFresh {
		t.Fatalf(
			"CAS failure produced mutation or fake stale success: revision=%d owners=%v",
			baseRepo.revision,
			baseRepo.owners,
		)
	}
}

func TestQuotaCoordinatorResolveFailureDoesNotFinalizeStale(t *testing.T) {
	acc, gen, reg, reader := setupQuotaTestEnv(t, "personal")
	otherProvider, err := accounts.ParseProviderID("otherprovider")
	if err != nil {
		t.Fatal(err)
	}
	acc.ProviderID = otherProvider
	capturedAt, _ := accounts.ParseTimestamp("2026-07-25T10:00:00Z")
	existingEnv := QuotaOwnerEnvelope{
		ProviderID:           acc.ProviderID,
		AccountID:            acc.ID,
		CredentialGeneration: gen,
		CapturedAt:           capturedAt,
		Freshness:            models.FreshnessFresh,
		Buckets:              []QuotaBucketRow{},
	}
	baseRepo := newMemoryQuotaRepository()
	baseRepo.owners = []QuotaOwnerEnvelope{existingEnv}
	repo := &quotaCASFailureRepository{memoryQuotaRepository: baseRepo}
	coord, err := NewCatalogCoordinator(
		newMemoryCatalogRepository(),
		repo,
		&testCredentialUsePort{account: acc, credGen: gen, token: []byte("SENTINEL_ACCESS_TOKEN")},
		reg,
		CatalogCoordinatorOptions{},
	)
	if err != nil {
		t.Fatal(err)
	}

	if _, refreshErr := coord.RefreshAccountQuota(context.Background(), acc.ID); refreshErr == nil {
		t.Fatal("expected quota reader resolution failure")
	}
	if atomic.LoadInt32(&reader.readCalls) != 0 {
		t.Fatalf("resolve failure invoked ReadQuota %d times", reader.readCalls)
	}
	if atomic.LoadInt32(&repo.primaryCommitCalls) != 0 || atomic.LoadInt32(&repo.staleCommitCalls) != 0 {
		t.Fatalf(
			"resolve failure triggered commits: primary=%d stale=%d",
			repo.primaryCommitCalls,
			repo.staleCommitCalls,
		)
	}

	baseRepo.mu.Lock()
	defer baseRepo.mu.Unlock()
	if baseRepo.revision != 1 || len(baseRepo.owners) != 1 ||
		baseRepo.owners[0].Freshness != models.FreshnessFresh {
		t.Fatalf(
			"resolve failure produced mutation or fake stale success: revision=%d owners=%v",
			baseRepo.revision,
			baseRepo.owners,
		)
	}
}

func TestQuotaCoordinatorScheduleStartupQuotaRefreshTiming(t *testing.T) {
	now := time.Date(2026, 7, 25, 12, 0, 0, 0, time.UTC)
	pID, _ := accounts.ParseProviderID("googlegemini")
	gen, _ := accounts.NewGeneration(1)

	// 1. 59m ago -> no-trigger
	aID59m, _ := accounts.ParseAccountID("acc-59m-0000000000")
	ts59m, _ := accounts.ParseTimestamp("2026-07-25T11:01:00Z")
	env59m := QuotaOwnerEnvelope{
		ProviderID:           pID,
		AccountID:            aID59m,
		CredentialGeneration: gen,
		CapturedAt:           ts59m,
		Freshness:            models.FreshnessFresh,
		Buckets:              []QuotaBucketRow{},
	}

	// 2. Exact 60m ago -> no-trigger
	aID60m, _ := accounts.ParseAccountID("acc-60m-0000000000")
	ts60m, _ := accounts.ParseTimestamp("2026-07-25T11:00:00Z")
	env60m := QuotaOwnerEnvelope{
		ProviderID:           pID,
		AccountID:            aID60m,
		CredentialGeneration: gen,
		CapturedAt:           ts60m,
		Freshness:            models.FreshnessFresh,
		Buckets:              []QuotaBucketRow{},
	}

	// 3. 61m ago (>1h) -> trigger
	aID61m, _ := accounts.ParseAccountID("acc-61m-000000000")
	ts61m, _ := accounts.ParseTimestamp("2026-07-25T10:59:00Z")
	env61m := QuotaOwnerEnvelope{
		ProviderID:           pID,
		AccountID:            aID61m,
		CredentialGeneration: gen,
		CapturedAt:           ts61m,
		Freshness:            models.FreshnessFresh,
		Buckets:              []QuotaBucketRow{},
	}

	// 4. Stale -> trigger
	aIDStale, _ := accounts.ParseAccountID("acc-stale-00000000")
	envStale := QuotaOwnerEnvelope{
		ProviderID:           pID,
		AccountID:            aIDStale,
		CredentialGeneration: gen,
		CapturedAt:           ts59m,
		Freshness:            models.FreshnessStale,
		Buckets:              []QuotaBucketRow{},
	}

	quotaRepo := newMemoryQuotaRepository()
	quotaRepo.owners = []QuotaOwnerEnvelope{env59m, env60m, env61m, envStale}
	catRepo := newMemoryCatalogRepository()

	acc61m := credentialLifecycleAccount(t, aID61m.String())
	accStale := credentialLifecycleAccount(t, aIDStale.String())
	multiCredUse := &multiCredentialUsePort{
		accounts: map[string]accounts.Account{
			aID61m.String():   acc61m,
			aIDStale.String(): accStale,
		},
	}

	reader := &coordTestQuotaReader{}
	regFixture := providerRegistrationFixture(t, pID.String())
	regFixture.Descriptor.AccountKinds[0].Capabilities = []ProviderCapability{ProviderCapabilityQuota}
	regFixture.QuotaReader = reader
	reg, regErr := NewProviderRegistry([]ProviderRegistration{regFixture})
	if regErr != nil {
		t.Fatalf("failed to create registry: %v", regErr)
	}

	coord, err := NewCatalogCoordinator(catRepo, quotaRepo, multiCredUse, reg, CatalogCoordinatorOptions{
		Clock: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewCatalogCoordinator failed: %v", err)
	}

	scheduled, err := coord.ScheduleStartupQuotaRefresh(context.Background(), now)
	if err != nil {
		t.Fatalf("ScheduleStartupQuotaRefresh failed: %v", err)
	}

	scheduledMap := make(map[string]bool)
	for _, id := range scheduled {
		scheduledMap[id.String()] = true
	}

	if scheduledMap[aID59m.String()] {
		t.Errorf("acc-59m (59m) should NOT be scheduled")
	}
	if scheduledMap[aID60m.String()] {
		t.Errorf("acc-60m (exact 60m) should NOT be scheduled")
	}
	if !scheduledMap[aID61m.String()] {
		t.Errorf("acc-61m (>1h) SHOULD be scheduled")
	}
	if !scheduledMap[aIDStale.String()] {
		t.Errorf("acc-stale (stale) SHOULD be scheduled")
	}

	_ = coord.Shutdown(context.Background())
}

func TestQuotaCoordinatorShutdownJoin(t *testing.T) {
	acc, gen, reg, reader := setupQuotaTestEnv(t, "personal")
	reader.readReady = make(chan struct{})
	reader.readNext = make(chan struct{})
	catRepo := newMemoryCatalogRepository()
	quotaRepo := newMemoryQuotaRepository()
	credUse := &testCredentialUsePort{account: acc, credGen: gen, token: []byte("SENTINEL_ACCESS_TOKEN")}

	coord, err := NewCatalogCoordinator(catRepo, quotaRepo, credUse, reg, CatalogCoordinatorOptions{})
	if err != nil {
		t.Fatalf("NewCatalogCoordinator failed: %v", err)
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = coord.RefreshAccountQuota(context.Background(), acc.ID)
	}()

	select {
	case <-reader.readReady:
	case <-time.After(5 * time.Second):
		t.Fatal("quota refresh did not reach ReadQuota before shutdown")
	}

	shutdownErr := coord.Shutdown(context.Background())
	if shutdownErr != nil {
		t.Errorf("Shutdown failed: %v", shutdownErr)
	}

	_, postErr := coord.RefreshAccountQuota(context.Background(), acc.ID)
	if !errors.Is(postErr, ErrCatalogCoordinatorClosed) {
		t.Errorf("expected ErrCatalogCoordinatorClosed post-shutdown, got %v", postErr)
	}

	wg.Wait()
}

type multiAccountQuotaReader struct {
	readCalls   atomic.Int32
	readEntered chan accounts.AccountID
	readNext    chan struct{}
	capturedAt  accounts.Timestamp
}

func (r *multiAccountQuotaReader) ReadQuota(
	ctx context.Context,
	account accounts.Account,
	_ []byte,
) (QuotaOwnerEnvelope, error) {
	r.readCalls.Add(1)
	if r.readEntered != nil {
		r.readEntered <- account.ID
	}
	if r.readNext != nil {
		select {
		case <-r.readNext:
		case <-ctx.Done():
			return QuotaOwnerEnvelope{}, ctx.Err()
		}
	}
	rem := int64(750_000)
	bucketID, _ := models.ParseQuotaBucketID("gemini-flash")
	return QuotaOwnerEnvelope{
		ProviderID:           account.ProviderID,
		AccountID:            account.ID,
		CredentialGeneration: account.CredentialGeneration,
		CapturedAt:           r.capturedAt,
		Freshness:            models.FreshnessFresh,
		Buckets: []QuotaBucketRow{
			{BucketID: bucketID, RemainingMicros: &rem},
		},
	}, nil
}

type revisionConflictQuotaRepository struct {
	*memoryQuotaRepository
	conflicts int32
	commits   atomic.Int32
	hook      func()
}

func (r *revisionConflictQuotaRepository) Commit(
	ctx context.Context,
	req QuotaCommitRequest,
) (QuotaCommitResult, error) {
	attempt := r.commits.Add(1)
	if attempt <= r.conflicts {
		if r.hook != nil {
			r.hook()
		}
		return QuotaCommitResult{}, ErrQuotaStaleRevision
	}
	return r.memoryQuotaRepository.Commit(ctx, req)
}

type cancelOnLoadQuotaRepository struct {
	*memoryQuotaRepository
	cancel context.CancelFunc
}

func (r *cancelOnLoadQuotaRepository) Load(ctx context.Context) (QuotaSnapshot, error) {
	snap, err := r.memoryQuotaRepository.Load(ctx)
	if err == nil && r.cancel != nil {
		r.cancel()
	}
	return snap, err
}

func TestQuotaCoordinatorStartupRefreshRetriesStaleRevisionWithoutRepeatingRead(t *testing.T) {
	pID, _ := accounts.ParseProviderID("googlegemini")
	aKind, _ := accounts.ParseAccountKind("personal")
	sKey, _ := accounts.ParseScopeKey("scope-test")
	disp, _ := accounts.ParseDisplayLabel("Startup Account")
	gen, _ := accounts.NewGeneration(1)
	now := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)
	staleTS, _ := accounts.ParseTimestamp(now.Add(-2 * time.Hour).Format(time.RFC3339Nano))
	freshTS, _ := accounts.ParseTimestamp(now.Format(time.RFC3339Nano))
	bucketID, _ := models.ParseQuotaBucketID("gemini-flash")
	oldRem := int64(250_000)

	ids := []string{"acc-startup-quota-1", "acc-startup-quota-2", "acc-startup-quota-3"}
	credAccounts := make(map[string]accounts.Account, len(ids))
	quotaRepo := newMemoryQuotaRepository()
	for _, rawID := range ids {
		aID, _ := accounts.ParseAccountID(rawID)
		credAccounts[aID.String()] = accounts.Account{
			ID:                   aID,
			ProviderID:           pID,
			Kind:                 aKind,
			ScopeKey:             sKey,
			DisplayLabel:         disp,
			AuthenticationState:  accounts.AuthenticationReady,
			SetupState:           accounts.SetupReady,
			CredentialGeneration: gen,
			CreatedAt:            staleTS,
			UpdatedAt:            staleTS,
		}
		quotaRepo.owners = append(quotaRepo.owners, QuotaOwnerEnvelope{
			ProviderID:           pID,
			AccountID:            aID,
			CredentialGeneration: gen,
			CapturedAt:           staleTS,
			Freshness:            models.FreshnessFresh,
			Buckets:              []QuotaBucketRow{{BucketID: bucketID, RemainingMicros: &oldRem}},
		})
	}

	release := make(chan struct{})
	reader := &multiAccountQuotaReader{
		readEntered: make(chan accounts.AccountID, len(ids)),
		readNext:    release,
		capturedAt:  freshTS,
	}
	regFixture := providerRegistrationFixture(t, pID.String())
	regFixture.Descriptor.AccountKinds[0].Capabilities = []ProviderCapability{ProviderCapabilityQuota}
	regFixture.QuotaReader = reader
	reg, err := NewProviderRegistry([]ProviderRegistration{regFixture})
	if err != nil {
		t.Fatal(err)
	}

	coord, err := NewCatalogCoordinator(
		newMemoryCatalogRepository(),
		quotaRepo,
		&multiCredentialUsePort{accounts: credAccounts},
		reg,
		CatalogCoordinatorOptions{},
	)
	if err != nil {
		t.Fatal(err)
	}

	scheduled, err := coord.ScheduleStartupQuotaRefresh(context.Background(), now)
	if err != nil || len(scheduled) != len(ids) {
		t.Fatalf("ScheduleStartupQuotaRefresh = %v/%v, want %d accounts", scheduled, err, len(ids))
	}

	for range ids {
		select {
		case <-reader.readEntered:
		case <-time.After(5 * time.Second):
			close(release)
			t.Fatal("startup quota reads did not all enter concurrently")
		}
	}

	coord.mu.Lock()
	jobs := make([]*quotaRefreshJob, 0, len(ids))
	for _, job := range coord.quotaJobs {
		jobs = append(jobs, job)
	}
	coord.mu.Unlock()
	if len(jobs) != len(ids) {
		close(release)
		t.Fatalf("quotaJobs count = %d, want %d", len(jobs), len(ids))
	}

	close(release)
	for _, job := range jobs {
		select {
		case <-job.done:
		case <-time.After(5 * time.Second):
			t.Fatal("startup quota job did not finish")
		}
		if job.err != nil {
			t.Fatalf("startup quota job for %s failed: %v", job.accountID, job.err)
		}
	}
	if err := coord.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if calls := reader.readCalls.Load(); calls != int32(len(ids)) {
		t.Fatalf("ReadQuota calls = %d, want %d (must not repeat on CAS retry)", calls, len(ids))
	}

	quotaRepo.mu.Lock()
	defer quotaRepo.mu.Unlock()
	if quotaRepo.revision != uint64(1+len(ids)) {
		t.Fatalf("quota revision = %d, want %d", quotaRepo.revision, 1+len(ids))
	}
	for _, rawID := range ids {
		aID, _ := accounts.ParseAccountID(rawID)
		env, found := findQuotaOwnerEnvelope(quotaRepo.owners, pID, aID)
		if !found || env.CapturedAt != freshTS || env.Freshness != models.FreshnessFresh || len(env.Buckets) != 1 || *env.Buckets[0].RemainingMicros != 750_000 {
			t.Fatalf("account %s was not refreshed cleanly: found=%v env=%+v", rawID, found, env)
		}
	}
}

func TestQuotaCoordinatorCASRetryStaleFinalizationAndTargetMutationStop(t *testing.T) {
	t.Run("failure stale commit retries when unrelated owner advances revision", func(t *testing.T) {
		acc, gen, reg, reader := setupQuotaTestEnv(t, "personal")
		reader.err = errors.New("SENTINEL_QUOTA_READ_FAIL")
		capturedAt, _ := accounts.ParseTimestamp("2026-07-25T10:00:00Z")
		rem := int64(500_000)
		bucketID, _ := models.ParseQuotaBucketID("gemini-flash")
		baseRepo := newMemoryQuotaRepository()
		baseRepo.owners = []QuotaOwnerEnvelope{{
			ProviderID:           acc.ProviderID,
			AccountID:            acc.ID,
			CredentialGeneration: gen,
			CapturedAt:           capturedAt,
			Freshness:            models.FreshnessFresh,
			Buckets:              []QuotaBucketRow{{BucketID: bucketID, RemainingMicros: &rem}},
		}}
		repo := &revisionConflictQuotaRepository{
			memoryQuotaRepository: baseRepo,
			conflicts:             1,
			hook: func() {
				baseRepo.mu.Lock()
				baseRepo.revision++
				baseRepo.mu.Unlock()
			},
		}
		coord, err := NewCatalogCoordinator(
			newMemoryCatalogRepository(),
			repo,
			&testCredentialUsePort{account: acc, credGen: gen, token: []byte("SENTINEL_ACCESS_TOKEN")},
			reg,
			CatalogCoordinatorOptions{},
		)
		if err != nil {
			t.Fatal(err)
		}
		defer coord.Shutdown(context.Background())

		_, refreshErr := coord.RefreshAccountQuota(context.Background(), acc.ID)
		if refreshErr == nil {
			t.Fatal("expected quota read error")
		}
		if calls := repo.commits.Load(); calls != 2 {
			t.Fatalf("stale commit attempts = %d, want 2", calls)
		}
		baseRepo.mu.Lock()
		env, found := findQuotaOwnerEnvelope(baseRepo.owners, acc.ProviderID, acc.ID)
		baseRepo.mu.Unlock()
		if !found || env.Freshness != models.FreshnessStale {
			t.Fatalf("target envelope not marked stale after retry: found=%v env=%+v", found, env)
		}
	})

	t.Run("retry stops when target owner envelope changed concurrently", func(t *testing.T) {
		acc, gen, reg, reader := setupQuotaTestEnv(t, "personal")
		capturedAt, _ := accounts.ParseTimestamp("2026-07-25T10:00:00Z")
		newerCapturedAt, _ := accounts.ParseTimestamp("2026-07-25T11:00:00Z")
		oldRem := int64(500_000)
		newerRem := int64(900_000)
		bucketID, _ := models.ParseQuotaBucketID("gemini-flash")
		baseRepo := newMemoryQuotaRepository()
		baseRepo.owners = []QuotaOwnerEnvelope{{
			ProviderID:           acc.ProviderID,
			AccountID:            acc.ID,
			CredentialGeneration: gen,
			CapturedAt:           capturedAt,
			Freshness:            models.FreshnessFresh,
			Buckets:              []QuotaBucketRow{{BucketID: bucketID, RemainingMicros: &oldRem}},
		}}
		repo := &revisionConflictQuotaRepository{
			memoryQuotaRepository: baseRepo,
			conflicts:             1,
			hook: func() {
				baseRepo.mu.Lock()
				baseRepo.revision++
				baseRepo.owners = []QuotaOwnerEnvelope{{
					ProviderID:           acc.ProviderID,
					AccountID:            acc.ID,
					CredentialGeneration: gen,
					CapturedAt:           newerCapturedAt,
					Freshness:            models.FreshnessFresh,
					Buckets:              []QuotaBucketRow{{BucketID: bucketID, RemainingMicros: &newerRem}},
				}}
				baseRepo.mu.Unlock()
			},
		}
		coord, err := NewCatalogCoordinator(
			newMemoryCatalogRepository(),
			repo,
			&testCredentialUsePort{account: acc, credGen: gen, token: []byte("SENTINEL_ACCESS_TOKEN")},
			reg,
			CatalogCoordinatorOptions{},
		)
		if err != nil {
			t.Fatal(err)
		}
		defer coord.Shutdown(context.Background())

		_, refreshErr := coord.RefreshAccountQuota(context.Background(), acc.ID)
		if !errors.Is(refreshErr, ErrQuotaStaleRevision) {
			t.Fatalf("refreshErr = %v, want ErrQuotaStaleRevision", refreshErr)
		}
		if calls := repo.commits.Load(); calls != 1 {
			t.Fatalf("commit attempts = %d, want 1", calls)
		}
		if calls := atomic.LoadInt32(&reader.readCalls); calls != 1 {
			t.Fatalf("ReadQuota calls = %d, want 1", calls)
		}
		baseRepo.mu.Lock()
		env, found := findQuotaOwnerEnvelope(baseRepo.owners, acc.ProviderID, acc.ID)
		baseRepo.mu.Unlock()
		if !found || env.CapturedAt != newerCapturedAt || *env.Buckets[0].RemainingMicros != newerRem {
			t.Fatalf("concurrent target mutation was overwritten: found=%v env=%+v", found, env)
		}
	})
}

func TestQuotaCoordinatorCanceledAfterLoadDoesNotStartJob(t *testing.T) {
	acc, gen, reg, reader := setupQuotaTestEnv(t, "personal")
	ctx, cancel := context.WithCancel(context.Background())
	repo := &cancelOnLoadQuotaRepository{
		memoryQuotaRepository: newMemoryQuotaRepository(),
		cancel:                cancel,
	}
	coord, err := NewCatalogCoordinator(
		newMemoryCatalogRepository(),
		repo,
		&testCredentialUsePort{account: acc, credGen: gen, token: []byte("SENTINEL_ACCESS_TOKEN")},
		reg,
		CatalogCoordinatorOptions{},
	)
	if err != nil {
		t.Fatal(err)
	}
	defer coord.Shutdown(context.Background())

	_, refreshErr := coord.RefreshAccountQuota(ctx, acc.ID)
	if !errors.Is(refreshErr, context.Canceled) {
		t.Fatalf("refreshErr = %v, want context.Canceled", refreshErr)
	}
	coord.mu.Lock()
	quotaJobCount := len(coord.quotaJobs)
	activeOwnerCount := len(coord.activeOwners)
	coord.mu.Unlock()
	if quotaJobCount != 0 || activeOwnerCount != 0 || atomic.LoadInt32(&reader.readCalls) != 0 {
		t.Fatalf("post-Load cancellation started work: jobs=%d owners=%d reads=%d", quotaJobCount, activeOwnerCount, reader.readCalls)
	}
}

func TestQuotaCoordinatorWaitPrefersCompletedJobOverCanceledContext(t *testing.T) {
	acc, gen, reg, _ := setupQuotaTestEnv(t, "personal")
	coord, err := NewCatalogCoordinator(
		newMemoryCatalogRepository(),
		newMemoryQuotaRepository(),
		&testCredentialUsePort{account: acc, credGen: gen, token: []byte("SENTINEL_ACCESS_TOKEN")},
		reg,
		CatalogCoordinatorOptions{},
	)
	if err != nil {
		t.Fatal(err)
	}
	defer coord.Shutdown(context.Background())

	done := make(chan struct{})
	close(done)
	job := &quotaRefreshJob{
		accountID: acc.ID,
		done:      done,
		snapshot:  QuotaSnapshot{Revision: 7, Owners: []QuotaOwnerEnvelope{}},
		waiters:   1,
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	snap, waitErr := coord.waitForQuotaJob(ctx, job)
	if waitErr != nil || snap.Revision != 7 {
		t.Fatalf("waitForQuotaJob(canceled, completed) = rev:%d err:%v, want rev:7 err:nil", snap.Revision, waitErr)
	}
	coord.mu.Lock()
	remainingWaiters := job.waiters
	coord.mu.Unlock()
	if remainingWaiters != 0 {
		t.Fatalf("job.waiters = %d, want 0", remainingWaiters)
	}
}
