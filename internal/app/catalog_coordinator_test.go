package app

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/abenzerps/w8ro/internal/core/accounts"
	corecatalog "github.com/abenzerps/w8ro/internal/core/catalog"
	"github.com/abenzerps/w8ro/internal/core/models"
)

type memoryCatalogRepository struct {
	mu          sync.Mutex
	revision    uint64
	catalog     *corecatalog.Catalog
	provenance  CatalogProvenance
	failNext    error
	commitKinds []CatalogProvenanceTransitionKind
}

type coordinatorContextObservation struct {
	deadline    time.Time
	hasDeadline bool
	err         error
}

func observeCoordinatorContext(ctx context.Context) coordinatorContextObservation {
	deadline, hasDeadline := ctx.Deadline()
	return coordinatorContextObservation{
		deadline:    deadline,
		hasDeadline: hasDeadline,
		err:         ctx.Err(),
	}
}

type failureStaleCatalogRepository struct {
	*memoryCatalogRepository
	contextObserved chan<- coordinatorContextObservation
	finalizationErr error
	waitForDeadline bool
	commitCalls     int32
}

type primaryCommitFailureCatalogRepository struct {
	*memoryCatalogRepository
	commitErr     error
	panicOnCommit bool
	commitCalls   int32
}

func (r *primaryCommitFailureCatalogRepository) Commit(
	context.Context,
	CatalogCommitRequest,
) (CatalogCommitResult, error) {
	atomic.AddInt32(&r.commitCalls, 1)
	if r.panicOnCommit {
		panic("SENTINEL_COMMIT_PANIC")
	}
	return CatalogCommitResult{}, r.commitErr
}

func (r *failureStaleCatalogRepository) Commit(
	ctx context.Context,
	req CatalogCommitRequest,
) (CatalogCommitResult, error) {
	if req.Provenance.Kind() != CatalogProvenanceFailureStaleCarry {
		return r.memoryCatalogRepository.Commit(ctx, req)
	}
	atomic.AddInt32(&r.commitCalls, 1)
	if r.contextObserved != nil {
		r.contextObserved <- observeCoordinatorContext(ctx)
	}
	if r.waitForDeadline {
		<-ctx.Done()
	}
	return CatalogCommitResult{}, r.finalizationErr
}

type typedCoordinatorPrimaryError struct{}

func (*typedCoordinatorPrimaryError) Error() string {
	return "typed_coordinator_primary"
}

func newMemoryCatalogRepository() *memoryCatalogRepository {
	provenance, _ := NewCatalogProvenance(CatalogProvenanceDocumentValid, nil)
	return &memoryCatalogRepository{
		revision:   1,
		catalog:    corecatalog.NewCatalog(),
		provenance: provenance,
	}
}

func (r *memoryCatalogRepository) Load(ctx context.Context) (CatalogSnapshot, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failNext != nil {
		err := r.failNext
		r.failNext = nil
		return CatalogSnapshot{}, err
	}
	return CatalogSnapshot{
		Revision:   r.revision,
		Catalog:    r.catalog,
		Provenance: r.provenance,
	}, nil
}

func (r *memoryCatalogRepository) Commit(ctx context.Context, req CatalogCommitRequest) (CatalogCommitResult, error) {
	if err := req.Validate(); err != nil {
		return CatalogCommitResult{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.commitKinds = append(r.commitKinds, req.Provenance.Kind())
	if r.failNext != nil {
		err := r.failNext
		r.failNext = nil
		return CatalogCommitResult{}, err
	}
	if req.ExpectedRevision != r.revision {
		return CatalogCommitResult{}, ErrCatalogStaleRevision
	}
	for _, pc := range req.OwnerPreconditions {
		existingSnap, found, _ := r.catalog.Get(pc.Owner)
		if !pc.ExpectedPresence {
			if found {
				return CatalogCommitResult{}, ErrCatalogPreconditionFailed
			}
		} else {
			if !found {
				return CatalogCommitResult{}, ErrCatalogPreconditionFailed
			}
			if existingSnap.CredentialGeneration() != *pc.ExpectedGeneration {
				return CatalogCommitResult{}, ErrCatalogPreconditionFailed
			}
		}
	}

	preimage, preimageFound, _ := r.catalog.Get(req.Snapshot.Owner())
	semanticRevision := req.Provenance.SemanticRevision()
	if req.Provenance.Kind() == CatalogProvenanceFailureStaleCarry {
		binding, found := r.provenance.Binding(req.Snapshot.Owner())
		if !preimageFound || !found ||
			binding.SemanticRevision() != semanticRevision ||
			binding.CredentialGeneration() != preimage.CredentialGeneration() ||
			binding.FetchedAt() != preimage.FetchedAt() {
			return CatalogCommitResult{}, ErrCatalogPreconditionFailed
		}
		semanticRevision = binding.SemanticRevision()
	}

	nextCat := corecatalog.NewCatalog()
	for _, snap := range r.catalog.Snapshots() {
		_ = nextCat.Put(snap)
	}
	if err := nextCat.Put(req.Snapshot); err != nil {
		return CatalogCommitResult{}, err
	}

	r.revision++
	r.catalog = nextCat
	targetBinding, err := memoryCatalogBinding(req.Snapshot, semanticRevision)
	if err != nil {
		return CatalogCommitResult{}, err
	}
	bindings := make([]CatalogProvenanceBinding, 0, nextCat.Len())
	for _, snapshot := range nextCat.Snapshots() {
		if snapshot.Owner().Equal(req.Snapshot.Owner()) {
			bindings = append(bindings, targetBinding)
			continue
		}
		if binding, found := r.provenance.Binding(snapshot.Owner()); found {
			bindings = append(bindings, binding)
		}
	}
	r.provenance, err = NewCatalogProvenance(CatalogProvenanceDocumentValid, bindings)
	if err != nil {
		return CatalogCommitResult{}, err
	}

	return CatalogCommitResult{
		CatalogSnapshot: CatalogSnapshot{
			Revision:   r.revision,
			Catalog:    r.catalog,
			Provenance: r.provenance,
		},
		Changed: true,
	}, nil
}

func memoryCatalogBinding(
	snapshot corecatalog.Snapshot,
	semanticRevision ModelCatalogSemanticRevision,
) (CatalogProvenanceBinding, error) {
	digest, err := ParseCatalogSnapshotDigest("sha256:" + strings.Repeat("0", 64))
	if err != nil {
		return CatalogProvenanceBinding{}, err
	}
	return NewCatalogProvenanceBinding(
		snapshot.Owner(),
		semanticRevision,
		snapshot.CredentialGeneration(),
		snapshot.FetchedAt(),
		digest,
	)
}

func seedMemoryCatalogProvenance(
	t *testing.T,
	repository *memoryCatalogRepository,
	snapshot corecatalog.Snapshot,
) {
	t.Helper()
	revision, err := ParseModelCatalogSemanticRevision("model-catalog-v1")
	if err != nil {
		t.Fatal(err)
	}
	binding, err := memoryCatalogBinding(snapshot, revision)
	if err != nil {
		t.Fatal(err)
	}
	repository.provenance, err = NewCatalogProvenance(
		CatalogProvenanceDocumentValid,
		[]CatalogProvenanceBinding{binding},
	)
	if err != nil {
		t.Fatal(err)
	}
}

type memoryQuotaRepository struct {
	mu       sync.Mutex
	revision uint64
	owners   []QuotaOwnerEnvelope
	failNext error
}

func newMemoryQuotaRepository() *memoryQuotaRepository {
	return &memoryQuotaRepository{
		revision: 1,
		owners:   []QuotaOwnerEnvelope{},
	}
}

func (r *memoryQuotaRepository) Load(ctx context.Context) (QuotaSnapshot, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failNext != nil {
		err := r.failNext
		r.failNext = nil
		return QuotaSnapshot{}, err
	}
	return QuotaSnapshot{
		Revision: r.revision,
		Owners:   r.owners,
	}, nil
}

func (r *memoryQuotaRepository) Commit(ctx context.Context, req QuotaCommitRequest) (QuotaCommitResult, error) {
	if err := req.Validate(); err != nil {
		return QuotaCommitResult{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failNext != nil {
		err := r.failNext
		r.failNext = nil
		return QuotaCommitResult{}, err
	}
	if req.ExpectedRevision != r.revision {
		return QuotaCommitResult{}, ErrQuotaStaleRevision
	}
	for _, pc := range req.OwnerPreconditions {
		existingEnv, found := findQuotaOwnerEnvelope(r.owners, pc.ProviderID, pc.AccountID)
		if !pc.ExpectedPresence {
			if found {
				return QuotaCommitResult{}, ErrQuotaPreconditionFailed
			}
		} else {
			if !found {
				return QuotaCommitResult{}, ErrQuotaPreconditionFailed
			}
			if existingEnv.CredentialGeneration != *pc.ExpectedGeneration {
				return QuotaCommitResult{}, ErrQuotaPreconditionFailed
			}
		}
	}

	newOwners := putQuotaOwnerEnvelope(r.owners, req.Envelope)
	r.revision++
	r.owners = newOwners

	return QuotaCommitResult{
		QuotaSnapshot: QuotaSnapshot{
			Revision: r.revision,
			Owners:   r.owners,
		},
		Changed: true,
	}, nil
}

func putQuotaOwnerEnvelope(owners []QuotaOwnerEnvelope, env QuotaOwnerEnvelope) []QuotaOwnerEnvelope {
	result := make([]QuotaOwnerEnvelope, 0, len(owners)+1)
	replaced := false
	for _, existing := range owners {
		if existing.ProviderID == env.ProviderID && existing.AccountID == env.AccountID {
			result = append(result, env)
			replaced = true
		} else {
			result = append(result, existing)
		}
	}
	if !replaced {
		result = append(result, env)
	}
	return result
}

type testCredentialUsePort struct {
	account    accounts.Account
	credGen    accounts.Generation
	token      []byte
	err        error
	panicOnUse bool
	panicValue any
}

func (p *testCredentialUsePort) UseCredential(
	ctx context.Context,
	accountID accounts.AccountID,
	consumer CredentialUseConsumer,
) error {
	if p.panicValue != nil {
		panic(p.panicValue)
	}
	if p.panicOnUse {
		panic("SENTINEL_PANIC_USE_CREDENTIAL")
	}
	if p.err != nil {
		return p.err
	}
	return consumer(ctx, p.account, p.credGen, p.token)
}

type testModelSource struct {
	discoverCalls   int32
	delay           time.Duration
	discoverEntered chan struct{}
	discoverReady   chan struct{}
	discoverNext    chan struct{}
	discoverOnce    sync.Once
	contextSeen     chan<- coordinatorContextObservation
	variants        models.ServingVariants
	err             error
}

func (m *testModelSource) Discover(
	ctx context.Context,
	account accounts.Account,
	accessToken []byte,
) (models.ServingVariants, error) {
	atomic.AddInt32(&m.discoverCalls, 1)
	if m.discoverEntered != nil {
		select {
		case m.discoverEntered <- struct{}{}:
		default:
		}
	}
	if m.contextSeen != nil {
		m.contextSeen <- observeCoordinatorContext(ctx)
	}
	if m.discoverReady != nil {
		m.discoverOnce.Do(func() { close(m.discoverReady) })
	}
	if m.discoverNext != nil {
		select {
		case <-m.discoverNext:
		case <-ctx.Done():
			return models.ServingVariants{}, ctx.Err()
		}
	}
	if m.delay > 0 {
		select {
		case <-time.After(m.delay):
		case <-ctx.Done():
			return models.ServingVariants{}, ctx.Err()
		}
	}
	if m.err != nil {
		return models.ServingVariants{}, m.err
	}
	return m.variants, nil
}

func setupTestEnvironment(t *testing.T) (
	accounts.Account,
	accounts.Generation,
	*ProviderRegistry,
	*testModelSource,
) {
	t.Helper()
	acc := credentialLifecycleAccount(t, "acc-123456789012")
	gen := acc.CredentialGeneration

	modelSource := &testModelSource{}

	registration := providerRegistrationFixture(t, acc.ProviderID.String())
	registration.Descriptor.AccountKinds[0].Capabilities = []ProviderCapability{ProviderCapabilityModelDiscovery}
	registration.ModelSource = modelSource

	reg, err := NewProviderRegistry([]ProviderRegistration{registration})
	if err != nil {
		t.Fatalf("failed to create registry: %v", err)
	}

	return acc, gen, reg, modelSource
}

func coordinatorCatalogWaiterAssertion(
	t *testing.T,
	coordinator *CatalogCoordinator,
	accountID accounts.AccountID,
) func(int) {
	t.Helper()
	coordinator.mu.Lock()
	job := coordinator.catalogJobs[accountID]
	coordinator.mu.Unlock()
	if job == nil {
		t.Fatalf("catalog coordinator job %q was not registered", accountID)
	}
	return coordinatorWaiterCounterAssertion(t, coordinator, accountID.String(), &job.waiters)
}

func coordinatorQuotaWaiterAssertion(
	t *testing.T,
	coordinator *CatalogCoordinator,
	accountID accounts.AccountID,
) func(int) {
	t.Helper()
	coordinator.mu.Lock()
	job := coordinator.quotaJobs[accountID]
	coordinator.mu.Unlock()
	if job == nil {
		t.Fatalf("quota coordinator job %q was not registered", accountID)
	}
	return coordinatorWaiterCounterAssertion(t, coordinator, "quota:"+accountID.String(), &job.waiters)
}

func coordinatorWaiterCounterAssertion(
	t *testing.T,
	coordinator *CatalogCoordinator,
	label string,
	waiters *int,
) func(int) {
	t.Helper()
	return func(want int) {
		t.Helper()
		synctest.Wait()
		coordinator.mu.Lock()
		got := *waiters
		coordinator.mu.Unlock()
		if got != want {
			t.Fatalf("job %q waiter count = %d, want %d", label, got, want)
		}
	}
}

func TestCatalogCoordinatorFailureStaleBudgetNormalization(t *testing.T) {
	for _, test := range []struct {
		name        string
		options     CatalogCoordinatorOptions
		wantTotal   time.Duration
		wantReserve time.Duration
	}{
		{
			name:        "production defaults",
			options:     CatalogCoordinatorOptions{},
			wantTotal:   30 * time.Second,
			wantReserve: 2 * time.Second,
		},
		{
			name:        "small timeout clamps reserve to half",
			options:     CatalogCoordinatorOptions{JobTimeout: 9 * time.Nanosecond},
			wantTotal:   9 * time.Nanosecond,
			wantReserve: 4 * time.Nanosecond,
		},
		{
			name:        "minimum duration remains splittable",
			options:     CatalogCoordinatorOptions{JobTimeout: time.Nanosecond},
			wantTotal:   2 * time.Nanosecond,
			wantReserve: time.Nanosecond,
		},
		{
			name: "explicit reserve is bounded by half",
			options: CatalogCoordinatorOptions{
				JobTimeout:                      10 * time.Millisecond,
				failureStaleFinalizationReserve: 9 * time.Millisecond,
			},
			wantTotal:   10 * time.Millisecond,
			wantReserve: 5 * time.Millisecond,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			normalized := test.options.normalize()
			primaryBudget := normalized.JobTimeout - normalized.failureStaleFinalizationReserve
			if normalized.JobTimeout != test.wantTotal {
				t.Fatalf("normalized JobTimeout = %s, want %s", normalized.JobTimeout, test.wantTotal)
			}
			if normalized.failureStaleFinalizationReserve != test.wantReserve {
				t.Fatalf(
					"normalized finalization reserve = %s, want %s",
					normalized.failureStaleFinalizationReserve,
					test.wantReserve,
				)
			}
			if primaryBudget <= 0 || normalized.failureStaleFinalizationReserve <= 0 {
				t.Fatalf(
					"budget split must stay positive: primary=%s reserve=%s",
					primaryBudget,
					normalized.failureStaleFinalizationReserve,
				)
			}
			if primaryBudget+normalized.failureStaleFinalizationReserve > normalized.JobTimeout {
				t.Fatalf(
					"budget split exceeds total: primary=%s reserve=%s total=%s",
					primaryBudget,
					normalized.failureStaleFinalizationReserve,
					normalized.JobTimeout,
				)
			}
		})
	}
}

func TestCoordinatorTerminalErrorPreservesPrimaryClassification(t *testing.T) {
	finalizationErr := errors.New("SENTINEL_FINALIZATION_DETAIL")
	for _, primaryErr := range []error{
		ErrCatalogCoordinatorClosed,
		ErrCatalogCoordinatorCapacityExceeded,
		ErrCatalogCoordinatorInvalid,
		ErrQuotaUnavailable,
		context.Canceled,
		context.DeadlineExceeded,
	} {
		wrapped := preserveFinalizationFailure(primaryErr, finalizationErr)
		if !errors.Is(wrapped, primaryErr) {
			t.Errorf("errors.Is lost primary classification %v", primaryErr)
		}
		if errors.Is(wrapped, finalizationErr) {
			t.Errorf("finalization detail escaped error chain for primary %v", primaryErr)
		}
		if wrapped.Error() != primaryErr.Error() {
			t.Errorf("Error changed primary text: got %q want %q", wrapped.Error(), primaryErr.Error())
		}
		var terminalErr *coordinatorTerminalError
		if !errors.As(wrapped, &terminalErr) || terminalErr.finalization != finalizationErr {
			t.Errorf("terminal result did not retain finalization detail for primary %v", primaryErr)
		}
	}

	primaryErr := &typedCoordinatorPrimaryError{}
	wrapped := preserveFinalizationFailure(primaryErr, finalizationErr)
	var classified *typedCoordinatorPrimaryError
	if !errors.As(wrapped, &classified) || classified != primaryErr {
		t.Fatal("errors.As did not preserve the typed primary cause")
	}
}

func TestCatalogCommitProvablyRejectedAllowlist(t *testing.T) {
	sentinel := errors.New("SENTINEL_COMMIT_FAILURE")
	for _, test := range []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "exact catalog precondition",
			err:  ErrCatalogPreconditionFailed,
			want: true,
		},
		{
			name: "wrapped catalog precondition",
			err:  preserveFinalizationFailure(ErrCatalogPreconditionFailed, sentinel),
			want: true,
		},
		{name: "stale revision", err: ErrCatalogStaleRevision},
		{name: "catalog unavailable", err: ErrCatalogUnavailable},
		{name: "context canceled", err: context.Canceled},
		{name: "context deadline", err: context.DeadlineExceeded},
		{name: "untyped", err: sentinel},
		{name: "nil"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := catalogCommitProvablyRejected(test.err); got != test.want {
				t.Fatalf("catalogCommitProvablyRejected(%v) = %t, want %t", test.err, got, test.want)
			}
		})
	}
}

func TestCatalogRefreshTypedWaitDistinguishesCallerCancellationFromCompletedFailure(
	t *testing.T,
) {
	coordinator := &CatalogCoordinator{}
	deadlineContext, cancel := context.WithDeadline(
		context.Background(),
		time.Unix(0, 0),
	)
	defer cancel()
	if !errors.Is(deadlineContext.Err(), context.DeadlineExceeded) {
		t.Fatal("test deadline context is not deterministically expired")
	}

	callerCanceledJob := &catalogRefreshJob{
		done:    make(chan struct{}),
		waiters: 1,
	}
	callerCanceled := coordinator.waitForCatalogJobResult(
		deadlineContext,
		callerCanceledJob,
	)
	if callerCanceled.TerminalStatus() != CatalogRefreshTerminalOutcomeUnknown ||
		!errors.Is(callerCanceled.Err(), context.DeadlineExceeded) ||
		callerCanceledJob.waiters != 0 {
		t.Fatalf(
			"caller-canceled result = status:%v err:%v waiters:%d",
			callerCanceled.TerminalStatus(),
			callerCanceled.Err(),
			callerCanceledJob.waiters,
		)
	}
	close(callerCanceledJob.done)

	completedJob := &catalogRefreshJob{
		done:           make(chan struct{}),
		err:            context.DeadlineExceeded,
		terminalStatus: CatalogRefreshTerminalDefiniteFailure,
		waiters:        1,
	}
	close(completedJob.done)
	completed := coordinator.waitForCatalogJobResult(deadlineContext, completedJob)
	if completed.TerminalStatus() != CatalogRefreshTerminalDefiniteFailure ||
		!errors.Is(completed.Err(), context.DeadlineExceeded) ||
		completedJob.waiters != 0 {
		t.Fatalf(
			"completed result = status:%v err:%v waiters:%d",
			completed.TerminalStatus(),
			completed.Err(),
			completedJob.waiters,
		)
	}
}

func TestCatalogRefreshTypedPreCanceledCallerDoesNotDispatch(t *testing.T) {
	account, generation, registry, modelSource := setupTestEnvironment(t)
	coordinator, err := NewCatalogCoordinator(
		newMemoryCatalogRepository(),
		newMemoryQuotaRepository(),
		&testCredentialUsePort{
			account: account,
			credGen: generation,
			token:   []byte("token-xyz"),
		},
		registry,
		CatalogCoordinatorOptions{},
	)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	result := coordinator.RefreshAccountCatalogResult(ctx, account.ID)
	coordinator.mu.Lock()
	jobs := len(coordinator.catalogJobs) + len(coordinator.quotaJobs)
	coordinator.mu.Unlock()
	if result.TerminalStatus() != CatalogRefreshTerminalOutcomeUnknown ||
		!errors.Is(result.Err(), context.Canceled) || jobs != 0 ||
		atomic.LoadInt32(&modelSource.discoverCalls) != 0 {
		t.Fatalf(
			"pre-canceled result = status:%v err:%v jobs:%d discovery:%d",
			result.TerminalStatus(),
			result.Err(),
			jobs,
			atomic.LoadInt32(&modelSource.discoverCalls),
		)
	}
	if _, legacyErr := coordinator.RefreshAccountCatalog(ctx, account.ID); !errors.Is(legacyErr, context.Canceled) {
		t.Fatalf("legacy pre-canceled error = %v", legacyErr)
	}
}

func TestCatalogRefreshCommitOutcomeClassification(t *testing.T) {
	for _, test := range []struct {
		name       string
		commitErr  error
		wantStatus CatalogRefreshTerminalStatus
	}{
		{
			name:       "provably rejected precondition is definite",
			commitErr:  ErrCatalogPreconditionFailed,
			wantStatus: CatalogRefreshTerminalDefiniteFailure,
		},
		{
			name:       "durability unavailable defaults unknown without retry",
			commitErr:  ErrCatalogUnavailable,
			wantStatus: CatalogRefreshTerminalOutcomeUnknown,
		},
		{
			name:       "stale revision defaults unknown",
			commitErr:  ErrCatalogStaleRevision,
			wantStatus: CatalogRefreshTerminalOutcomeUnknown,
		},
		{
			name:       "untyped durability failure defaults unknown",
			commitErr:  errors.New("SENTINEL_DURABILITY_FAILURE"),
			wantStatus: CatalogRefreshTerminalOutcomeUnknown,
		},
		{
			name:       "commit deadline defaults unknown",
			commitErr:  context.DeadlineExceeded,
			wantStatus: CatalogRefreshTerminalOutcomeUnknown,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			account, generation, registry, _ := setupTestEnvironment(t)
			repository := &primaryCommitFailureCatalogRepository{
				memoryCatalogRepository: newMemoryCatalogRepository(),
				commitErr:               test.commitErr,
			}
			coordinator, err := NewCatalogCoordinator(
				repository,
				newMemoryQuotaRepository(),
				&testCredentialUsePort{
					account: account,
					credGen: generation,
					token:   []byte("token-xyz"),
				},
				registry,
				CatalogCoordinatorOptions{},
			)
			if err != nil {
				t.Fatal(err)
			}

			result := coordinator.RefreshAccountCatalogResult(
				context.Background(),
				account.ID,
			)
			if result.TerminalStatus() != test.wantStatus ||
				!errors.Is(result.Err(), test.commitErr) {
				t.Fatalf(
					"commit result = status:%v err:%v, want status:%v err:%v",
					result.TerminalStatus(),
					result.Err(),
					test.wantStatus,
					test.commitErr,
				)
			}
			if errors.Is(test.commitErr, ErrCatalogUnavailable) && atomic.LoadInt32(&repository.commitCalls) != 1 {
				t.Fatalf("durability unavailable retried commit: calls=%d", atomic.LoadInt32(&repository.commitCalls))
			}
		})
	}
}

func TestCatalogRefreshCommitPanicDefaultsToOutcomeUnknown(t *testing.T) {
	account, generation, registry, _ := setupTestEnvironment(t)
	repository := &primaryCommitFailureCatalogRepository{
		memoryCatalogRepository: newMemoryCatalogRepository(),
		panicOnCommit:           true,
	}
	coordinator, err := NewCatalogCoordinator(
		repository,
		newMemoryQuotaRepository(),
		&testCredentialUsePort{
			account: account,
			credGen: generation,
			token:   []byte("token-xyz"),
		},
		registry,
		CatalogCoordinatorOptions{},
	)
	if err != nil {
		t.Fatal(err)
	}

	result := coordinator.RefreshAccountCatalogResult(
		context.Background(),
		account.ID,
	)
	if result.TerminalStatus() != CatalogRefreshTerminalOutcomeUnknown ||
		!errors.Is(result.Err(), ErrCatalogCoordinatorInvalid) {
		t.Fatalf(
			"commit panic result = status:%v err:%v",
			result.TerminalStatus(),
			result.Err(),
		)
	}
}

func TestCatalogCoordinatorNormalRefresh(t *testing.T) {
	acc, gen, reg, modelSource := setupTestEnvironment(t)
	repo := newMemoryCatalogRepository()
	credUse := &testCredentialUsePort{account: acc, credGen: gen, token: []byte("token-xyz")}

	coord, err := NewCatalogCoordinator(repo, newMemoryQuotaRepository(), credUse, reg, CatalogCoordinatorOptions{})
	if err != nil {
		t.Fatalf("NewCatalogCoordinator failed: %v", err)
	}

	snap, err := coord.RefreshAccountCatalog(context.Background(), acc.ID)
	if err != nil {
		t.Fatalf("RefreshAccountCatalog failed: %v", err)
	}

	if snap.Revision != 2 {
		t.Errorf("expected catalog revision 2, got %d", snap.Revision)
	}
	if atomic.LoadInt32(&modelSource.discoverCalls) != 1 {
		t.Errorf("expected 1 discover call, got %d", modelSource.discoverCalls)
	}
}

func TestCatalogCoordinatorBoundedCoalescing(t *testing.T) {
	acc, gen, reg, modelSource := setupTestEnvironment(t)
	modelSource.delay = 50 * time.Millisecond
	repo := newMemoryCatalogRepository()
	credUse := &testCredentialUsePort{account: acc, credGen: gen, token: []byte("token-xyz")}

	coord, err := NewCatalogCoordinator(repo, newMemoryQuotaRepository(), credUse, reg, CatalogCoordinatorOptions{})
	if err != nil {
		t.Fatalf("NewCatalogCoordinator failed: %v", err)
	}

	const concurrentCount = 5
	var wg sync.WaitGroup
	errs := make([]error, concurrentCount)
	snaps := make([]CatalogSnapshot, concurrentCount)

	wg.Add(concurrentCount)
	for i := 0; i < concurrentCount; i++ {
		idx := i
		go func() {
			defer wg.Done()
			snaps[idx], errs[idx] = coord.RefreshAccountCatalog(context.Background(), acc.ID)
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

	if atomic.LoadInt32(&modelSource.discoverCalls) != 1 {
		t.Errorf("expected exactly 1 discover call due to coalescing, got %d", modelSource.discoverCalls)
	}
}

func TestCatalogCoordinatorCapacityExceeded(t *testing.T) {
	acc, gen, reg, modelSource := setupTestEnvironment(t)
	modelSource.discoverReady = make(chan struct{})
	modelSource.discoverNext = make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(modelSource.discoverNext) }) }
	repo := newMemoryCatalogRepository()
	credUse := &testCredentialUsePort{account: acc, credGen: gen, token: []byte("token-xyz")}

	coord, err := NewCatalogCoordinator(repo, newMemoryQuotaRepository(), credUse, reg, CatalogCoordinatorOptions{
		MaxActiveOwners:  1,
		MaxTotalJobs:     1,
		MaxWaitersPerJob: 1,
	})
	if err != nil {
		t.Fatalf("NewCatalogCoordinator failed: %v", err)
	}

	var wg sync.WaitGroup
	wg.Add(1)
	t.Cleanup(func() {
		release()
		wg.Wait()
	})

	var err1, err2 error
	go func() {
		defer wg.Done()
		_, err1 = coord.RefreshAccountCatalog(context.Background(), acc.ID)
	}()

	select {
	case <-modelSource.discoverReady:
	case <-time.After(5 * time.Second):
		t.Fatal("first job did not reach discovery")
	}
	_, err2 = coord.RefreshAccountCatalog(context.Background(), acc.ID)
	release()

	wg.Wait()

	if err1 != nil {
		t.Errorf("job 1 failed: %v", err1)
	}
	if !errors.Is(err2, ErrCatalogCoordinatorCapacityExceeded) {
		t.Errorf("expected ErrCatalogCoordinatorCapacityExceeded for job 2, got %v", err2)
	}
}

func TestCatalogCoordinatorIndividualCancellationWaitOnly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		acc, gen, reg, modelSource := setupTestEnvironment(t)
		modelSource.discoverReady = make(chan struct{})
		modelSource.discoverNext = make(chan struct{})
		repo := newMemoryCatalogRepository()
		credUse := &testCredentialUsePort{account: acc, credGen: gen, token: []byte("token-xyz")}

		coord, err := NewCatalogCoordinator(repo, newMemoryQuotaRepository(), credUse, reg, CatalogCoordinatorOptions{})
		if err != nil {
			t.Fatalf("NewCatalogCoordinator failed: %v", err)
		}
		defer coord.Shutdown(context.Background())

		ctxCancel, cancel := context.WithCancel(context.Background())
		defer cancel()

		caller1Done := make(chan error, 1)
		go func() {
			_, errCancelled := coord.RefreshAccountCatalog(ctxCancel, acc.ID)
			caller1Done <- errCancelled
		}()

		select {
		case <-modelSource.discoverReady:
		case <-time.After(time.Second):
			t.Fatal("caller 1 did not reach discovery")
		}
		assertWaiters := coordinatorCatalogWaiterAssertion(t, coord, acc.ID)
		assertWaiters(1)

		type caller2Result struct {
			snap CatalogSnapshot
			err  error
		}
		caller2Done := make(chan caller2Result, 1)
		go func() {
			snapNormal, errNormal := coord.RefreshAccountCatalog(context.Background(), acc.ID)
			caller2Done <- caller2Result{snap: snapNormal, err: errNormal}
		}()
		assertWaiters(2)

		cancel()
		errCancelled := <-caller1Done
		if !errors.Is(errCancelled, context.Canceled) {
			t.Errorf("expected context cancellation for caller 1, got %v", errCancelled)
		}
		assertWaiters(1)

		close(modelSource.discoverNext)
		res2 := <-caller2Done
		if res2.err != nil {
			t.Errorf("caller 2 failed despite caller 1 cancellation: %v", res2.err)
		}
		if res2.snap.Revision != 2 {
			t.Errorf("expected caller 2 to get revision 2, got %d", res2.snap.Revision)
		}
		if calls := atomic.LoadInt32(&modelSource.discoverCalls); calls != 1 {
			t.Errorf("discover calls = %d, want 1", calls)
		}
		assertWaiters(0)
	})
}

func TestCatalogCoordinatorCanceledWaiterReleasesCapacityExactlyOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		acc, gen, reg, modelSource := setupTestEnvironment(t)
		modelSource.discoverReady = make(chan struct{})
		modelSource.discoverNext = make(chan struct{})
		repo := newMemoryCatalogRepository()
		coord, err := NewCatalogCoordinator(
			repo,
			newMemoryQuotaRepository(),
			&testCredentialUsePort{account: acc, credGen: gen, token: []byte("token-xyz")},
			reg,
			CatalogCoordinatorOptions{MaxWaitersPerJob: 2},
		)
		if err != nil {
			t.Fatal(err)
		}
		defer coord.Shutdown(context.Background())

		ownerDone := make(chan error, 1)
		go func() {
			_, refreshErr := coord.RefreshAccountCatalog(context.Background(), acc.ID)
			ownerDone <- refreshErr
		}()
		select {
		case <-modelSource.discoverReady:
		case <-time.After(time.Second):
			t.Fatal("owner did not reach discovery")
		}
		assertWaiters := coordinatorCatalogWaiterAssertion(t, coord, acc.ID)
		assertWaiters(1)

		canceledCtx, cancel := context.WithCancel(context.Background())
		canceledDone := make(chan error, 1)
		go func() {
			_, refreshErr := coord.RefreshAccountCatalog(canceledCtx, acc.ID)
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
			_, refreshErr := coord.RefreshAccountCatalog(context.Background(), acc.ID)
			replacementDone <- refreshErr
		}()
		assertWaiters(2)
		if _, capacityErr := coord.RefreshAccountCatalog(context.Background(), acc.ID); !errors.Is(
			capacityErr,
			ErrCatalogCoordinatorCapacityExceeded,
		) {
			t.Fatalf("full waiter capacity returned %v", capacityErr)
		}

		close(modelSource.discoverNext)
		if ownerErr := <-ownerDone; ownerErr != nil {
			t.Fatalf("owner refresh failed: %v", ownerErr)
		}
		if replacementErr := <-replacementDone; replacementErr != nil {
			t.Fatalf("replacement waiter failed: %v", replacementErr)
		}
		assertWaiters(0)
	})
}

func TestCatalogCoordinatorWaiterCancellationCompletionRace(t *testing.T) {
	const iterations = 16
	for iteration := 0; iteration < iterations; iteration++ {
		synctest.Test(t, func(t *testing.T) {
			acc, gen, reg, modelSource := setupTestEnvironment(t)
			modelSource.discoverReady = make(chan struct{})
			modelSource.discoverNext = make(chan struct{})
			coord, err := NewCatalogCoordinator(
				newMemoryCatalogRepository(),
				newMemoryQuotaRepository(),
				&testCredentialUsePort{account: acc, credGen: gen, token: []byte("token-xyz")},
				reg,
				CatalogCoordinatorOptions{MaxWaitersPerJob: 2},
			)
			if err != nil {
				t.Fatal(err)
			}
			defer coord.Shutdown(context.Background())

			ownerDone := make(chan error, 1)
			go func() {
				_, refreshErr := coord.RefreshAccountCatalog(context.Background(), acc.ID)
				ownerDone <- refreshErr
			}()
			select {
			case <-modelSource.discoverReady:
			case <-time.After(time.Second):
				t.Fatalf("iteration %d owner did not reach discovery", iteration)
			}
			assertWaiters := coordinatorCatalogWaiterAssertion(t, coord, acc.ID)

			waiterCtx, cancelWaiter := context.WithCancel(context.Background())
			waiterDone := make(chan error, 1)
			go func() {
				_, refreshErr := coord.RefreshAccountCatalog(waiterCtx, acc.ID)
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
				close(modelSource.discoverNext)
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

func TestCatalogCoordinatorFailureStaleCommit(t *testing.T) {
	acc, gen, reg, modelSource := setupTestEnvironment(t)
	repo := newMemoryCatalogRepository()

	owner, _ := corecatalog.NewOwner(acc.ProviderID, acc.ID, acc.Kind, acc.ScopeKey)
	ts, _ := accounts.ParseTimestamp("2026-01-01T00:00:00Z")
	sv := models.ServingVariants{}
	initialSnap, _ := corecatalog.NewSnapshot(owner, gen, ts, models.FreshnessFresh, sv)
	_ = repo.catalog.Put(initialSnap)
	seedMemoryCatalogProvenance(t, repo, initialSnap)

	modelSource.err = errors.New("provider_discovery_error")
	credUse := &testCredentialUsePort{account: acc, credGen: gen, token: []byte("token-xyz")}

	coord, err := NewCatalogCoordinator(repo, newMemoryQuotaRepository(), credUse, reg, CatalogCoordinatorOptions{})
	if err != nil {
		t.Fatalf("NewCatalogCoordinator failed: %v", err)
	}

	_, err = coord.RefreshAccountCatalog(context.Background(), acc.ID)
	if err == nil {
		t.Fatalf("expected discovery error, got nil")
	}

	repoSnap, loadErr := repo.Load(context.Background())
	if loadErr != nil {
		t.Fatalf("repo load failed: %v", loadErr)
	}
	if repoSnap.Revision != 2 {
		t.Errorf("expected revision 2 after failure-stale commit, got %d", repoSnap.Revision)
	}
	storedOwnerSnap, found, _ := repoSnap.Catalog.Get(owner)
	if !found {
		t.Fatalf("stored owner snapshot missing")
	}
	if storedOwnerSnap.Freshness() != models.FreshnessStale {
		t.Errorf("expected freshness Stale, got %v", storedOwnerSnap.Freshness())
	}
}

func TestCatalogCoordinatorFailureStaleUsesReservedContextAndPreservesFailures(t *testing.T) {
	acc, gen, reg, modelSource := setupTestEnvironment(t)
	primaryContextSeen := make(chan coordinatorContextObservation, 1)
	finalizationContextSeen := make(chan coordinatorContextObservation, 1)
	modelSource.contextSeen = primaryContextSeen
	modelSource.delay = time.Second

	baseRepo := newMemoryCatalogRepository()
	owner, _ := corecatalog.NewOwner(acc.ProviderID, acc.ID, acc.Kind, acc.ScopeKey)
	fetchedAt, _ := accounts.ParseTimestamp("2026-01-01T00:00:00Z")
	initialOwner, _ := corecatalog.NewSnapshot(
		owner,
		gen,
		fetchedAt,
		models.FreshnessFresh,
		models.ServingVariants{},
	)
	_ = baseRepo.catalog.Put(initialOwner)
	seedMemoryCatalogProvenance(t, baseRepo, initialOwner)

	repo := &failureStaleCatalogRepository{
		memoryCatalogRepository: baseRepo,
		contextObserved:         finalizationContextSeen,
		finalizationErr:         ErrCatalogPreconditionFailed,
		waitForDeadline:         true,
	}
	const (
		jobTimeout = 300 * time.Millisecond
		reserve    = 100 * time.Millisecond
	)
	coord, err := NewCatalogCoordinator(
		repo,
		newMemoryQuotaRepository(),
		&testCredentialUsePort{account: acc, credGen: gen, token: []byte("token-xyz")},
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
	refreshResult := coord.RefreshAccountCatalogResult(context.Background(), acc.ID)
	refreshErr := refreshResult.Err()
	elapsed := time.Since(startedAt)
	if refreshResult.TerminalStatus() != CatalogRefreshTerminalDefiniteFailure {
		t.Fatalf(
			"failure-stale terminal status = %v, want definite failure",
			refreshResult.TerminalStatus(),
		)
	}
	if !errors.Is(refreshErr, context.DeadlineExceeded) {
		t.Fatalf("primary deadline classification was lost: %v", refreshErr)
	}
	if errors.Is(refreshErr, ErrCatalogPreconditionFailed) {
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
		!errors.Is(terminalErr.finalization, ErrCatalogPreconditionFailed) {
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
	stored, found, _ := baseRepo.catalog.Get(owner)
	if baseRepo.revision != 1 || !found {
		t.Fatalf(
			"failed finalization changed catalog identity: revision=%d found=%v",
			baseRepo.revision,
			found,
		)
	}
	if stored.Freshness() != models.FreshnessFresh {
		t.Fatalf("failed finalization claimed stale freshness: %v", stored.Freshness())
	}
}

func TestCatalogRefreshFailureStaleDurabilityFailureIsOutcomeUnknown(t *testing.T) {
	account, generation, registry, modelSource := setupTestEnvironment(t)
	modelSource.err = errors.New("SENTINEL_DISCOVERY_FAILURE")

	baseRepository := newMemoryCatalogRepository()
	owner, err := corecatalog.NewOwner(
		account.ProviderID,
		account.ID,
		account.Kind,
		account.ScopeKey,
	)
	if err != nil {
		t.Fatal(err)
	}
	fetchedAt, err := accounts.ParseTimestamp("2026-01-01T00:00:00Z")
	if err != nil {
		t.Fatal(err)
	}
	initialOwner, err := corecatalog.NewSnapshot(
		owner,
		generation,
		fetchedAt,
		models.FreshnessFresh,
		models.ServingVariants{},
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := baseRepository.catalog.Put(initialOwner); err != nil {
		t.Fatal(err)
	}
	seedMemoryCatalogProvenance(t, baseRepository, initialOwner)

	finalizationErr := errors.New("SENTINEL_FINALIZATION_DURABILITY_FAILURE")
	repository := &failureStaleCatalogRepository{
		memoryCatalogRepository: baseRepository,
		finalizationErr:         finalizationErr,
	}
	coordinator, err := NewCatalogCoordinator(
		repository,
		newMemoryQuotaRepository(),
		&testCredentialUsePort{
			account: account,
			credGen: generation,
			token:   []byte("token-xyz"),
		},
		registry,
		CatalogCoordinatorOptions{},
	)
	if err != nil {
		t.Fatal(err)
	}

	result := coordinator.RefreshAccountCatalogResult(
		context.Background(),
		account.ID,
	)
	if result.TerminalStatus() != CatalogRefreshTerminalOutcomeUnknown ||
		result.Err() == nil ||
		errors.Is(result.Err(), finalizationErr) {
		t.Fatalf(
			"failure-stale result = status:%v err:%v",
			result.TerminalStatus(),
			result.Err(),
		)
	}
	var terminalErr *coordinatorTerminalError
	if !errors.As(result.Err(), &terminalErr) ||
		!errors.Is(terminalErr.finalization, finalizationErr) {
		t.Fatalf("finalization failure was not retained in memory: %v", result.Err())
	}

	t.Run("ErrCatalogUnavailable finalization is OutcomeUnknown without CAS retry", func(t *testing.T) {
		unavailableRepo := &failureStaleCatalogRepository{
			memoryCatalogRepository: baseRepository,
			finalizationErr:         ErrCatalogUnavailable,
		}
		coord, err := NewCatalogCoordinator(
			unavailableRepo,
			newMemoryQuotaRepository(),
			&testCredentialUsePort{
				account: account,
				credGen: generation,
				token:   []byte("token-xyz"),
			},
			registry,
			CatalogCoordinatorOptions{},
		)
		if err != nil {
			t.Fatal(err)
		}
		res := coord.RefreshAccountCatalogResult(context.Background(), account.ID)
		if res.TerminalStatus() != CatalogRefreshTerminalOutcomeUnknown {
			t.Fatalf("finalization ErrCatalogUnavailable status = %v; want OutcomeUnknown", res.TerminalStatus())
		}
		if got := atomic.LoadInt32(&unavailableRepo.commitCalls); got != 1 {
			t.Fatalf("finalization ErrCatalogUnavailable commit calls = %d; want 1", got)
		}
	})
}

func TestCatalogCoordinatorFailureDoesNotStampMissingOrMismatchedProvenance(t *testing.T) {
	for _, test := range []struct {
		name            string
		bindingRevision string
	}{
		{name: "missing binding"},
		{name: "mismatched semantic revision", bindingRevision: "model-catalog-v0"},
	} {
		t.Run(test.name, func(t *testing.T) {
			acc, gen, reg, modelSource := setupTestEnvironment(t)
			repo := newMemoryCatalogRepository()
			owner, _ := corecatalog.NewOwner(acc.ProviderID, acc.ID, acc.Kind, acc.ScopeKey)
			timestamp, _ := accounts.ParseTimestamp("2026-01-01T00:00:00Z")
			initialSnapshot, _ := corecatalog.NewSnapshot(
				owner,
				gen,
				timestamp,
				models.FreshnessFresh,
				models.ServingVariants{},
			)
			_ = repo.catalog.Put(initialSnapshot)
			if test.bindingRevision != "" {
				revision, err := ParseModelCatalogSemanticRevision(test.bindingRevision)
				if err != nil {
					t.Fatal(err)
				}
				binding, err := memoryCatalogBinding(initialSnapshot, revision)
				if err != nil {
					t.Fatal(err)
				}
				repo.provenance, err = NewCatalogProvenance(
					CatalogProvenanceDocumentValid,
					[]CatalogProvenanceBinding{binding},
				)
				if err != nil {
					t.Fatal(err)
				}
			}

			modelSource.err = errors.New("provider_discovery_error")
			coordinator, err := NewCatalogCoordinator(
				repo,
				newMemoryQuotaRepository(),
				&testCredentialUsePort{account: acc, credGen: gen, token: []byte("token-xyz")},
				reg,
				CatalogCoordinatorOptions{},
			)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := coordinator.RefreshAccountCatalog(context.Background(), acc.ID); err == nil {
				t.Fatal("expected discovery failure")
			}

			repo.mu.Lock()
			defer repo.mu.Unlock()
			if repo.revision != 1 || len(repo.commitKinds) != 0 {
				t.Fatalf("invalid preimage started a stale commit: revision=%d commits=%v", repo.revision, repo.commitKinds)
			}
			stored, found, _ := repo.catalog.Get(owner)
			if !found || stored.Freshness() != models.FreshnessFresh {
				t.Fatal("invalid preimage changed catalog freshness")
			}
		})
	}
}

func TestCatalogCoordinatorPreconditionMismatchNoMutation(t *testing.T) {
	acc, gen, reg, modelSource := setupTestEnvironment(t)
	modelSource.discoverReady = make(chan struct{})
	modelSource.discoverNext = make(chan struct{})
	defer func() {
		select {
		case <-modelSource.discoverNext:
		default:
			close(modelSource.discoverNext)
		}
	}()
	repo := newMemoryCatalogRepository()

	credUse := &testCredentialUsePort{account: acc, credGen: gen, token: []byte("token-xyz")}
	coord, err := NewCatalogCoordinator(repo, newMemoryQuotaRepository(), credUse, reg, CatalogCoordinatorOptions{})
	if err != nil {
		t.Fatalf("NewCatalogCoordinator failed: %v", err)
	}

	refreshDone := make(chan error, 1)
	go func() {
		_, refreshErr := coord.RefreshAccountCatalog(context.Background(), acc.ID)
		refreshDone <- refreshErr
	}()

	select {
	case <-modelSource.discoverReady:
	case <-time.After(time.Second):
		t.Fatal("refresh did not reach model discovery after loading revision")
	}
	owner, _ := corecatalog.NewOwner(acc.ProviderID, acc.ID, acc.Kind, acc.ScopeKey)
	otherGen, _ := accounts.NewGeneration(2)
	otherTimestamp, _ := accounts.ParseTimestamp("2026-07-25T11:00:00Z")
	otherSnapshot, _ := corecatalog.NewSnapshot(
		owner, otherGen, otherTimestamp, models.FreshnessFresh, models.ServingVariants{},
	)
	repo.mu.Lock()
	repo.revision = 99
	nextCatalog := corecatalog.NewCatalog()
	for _, snapshot := range repo.catalog.Snapshots() {
		_ = nextCatalog.Put(snapshot)
	}
	_ = nextCatalog.Put(otherSnapshot)
	repo.catalog = nextCatalog
	repo.mu.Unlock()
	close(modelSource.discoverNext)

	var refreshErr error
	select {
	case refreshErr = <-refreshDone:
	case <-time.After(time.Second):
		t.Fatal("refresh did not finish after model discovery was released")
	}

	if refreshErr == nil {
		t.Fatalf("expected precondition mismatch / stale revision error, got nil")
	}
	if !errors.Is(refreshErr, ErrCatalogStaleRevision) && !errors.Is(refreshErr, ErrCatalogPreconditionFailed) {
		t.Errorf("expected ErrCatalogStaleRevision or ErrCatalogPreconditionFailed, got %v", refreshErr)
	}
	repo.mu.Lock()
	revision := repo.revision
	storedSnapshots := len(repo.catalog.Snapshots())
	stored, found, _ := repo.catalog.Get(owner)
	repo.mu.Unlock()
	if revision != 99 || storedSnapshots != 1 || !found || stored.CredentialGeneration() != otherGen {
		t.Fatalf(
			"precondition mismatch mutated repository: revision=%d snapshots=%d found=%t",
			revision,
			storedSnapshots,
			found,
		)
	}
}

func TestCatalogCoordinatorAuthoritativeCommitFailureDoesNotRetryFailureStale(t *testing.T) {
	acc, gen, reg, modelSource := setupTestEnvironment(t)
	modelSource.discoverReady = make(chan struct{})
	modelSource.discoverNext = make(chan struct{})
	repo := newMemoryCatalogRepository()
	credUse := &testCredentialUsePort{account: acc, credGen: gen, token: []byte("token-xyz")}

	coord, err := NewCatalogCoordinator(
		repo,
		newMemoryQuotaRepository(),
		credUse,
		reg,
		CatalogCoordinatorOptions{},
	)
	if err != nil {
		t.Fatal(err)
	}

	refreshDone := make(chan error, 1)
	go func() {
		_, refreshErr := coord.RefreshAccountCatalog(context.Background(), acc.ID)
		refreshDone <- refreshErr
	}()

	select {
	case <-modelSource.discoverReady:
	case <-time.After(time.Second):
		t.Fatal("refresh did not reach discovery")
	}
	repo.mu.Lock()
	repo.failNext = ErrCatalogUnavailable
	repo.mu.Unlock()
	close(modelSource.discoverNext)

	select {
	case refreshErr := <-refreshDone:
		if !errors.Is(refreshErr, ErrCatalogUnavailable) {
			t.Fatalf("expected authoritative commit error, got %v", refreshErr)
		}
	case <-time.After(time.Second):
		t.Fatal("refresh did not return")
	}

	repo.mu.Lock()
	defer repo.mu.Unlock()
	if len(repo.commitKinds) != 1 ||
		repo.commitKinds[0] != CatalogProvenanceAuthoritativeDiscovery {
		t.Fatalf("commit failure retried through stale carry: %v", repo.commitKinds)
	}
}

func TestCatalogCoordinatorShutdown(t *testing.T) {
	acc, gen, reg, modelSource := setupTestEnvironment(t)
	modelSource.discoverReady = make(chan struct{})
	modelSource.discoverNext = make(chan struct{})
	repo := newMemoryCatalogRepository()
	credUse := &testCredentialUsePort{account: acc, credGen: gen, token: []byte("token-xyz")}

	coord, err := NewCatalogCoordinator(repo, newMemoryQuotaRepository(), credUse, reg, CatalogCoordinatorOptions{})
	if err != nil {
		t.Fatalf("NewCatalogCoordinator failed: %v", err)
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = coord.RefreshAccountCatalog(context.Background(), acc.ID)
	}()

	select {
	case <-modelSource.discoverReady:
	case <-time.After(5 * time.Second):
		t.Fatal("catalog refresh did not reach discovery before shutdown")
	}

	shutdownErr := coord.Shutdown(context.Background())
	if shutdownErr != nil {
		t.Errorf("Shutdown failed: %v", shutdownErr)
	}

	_, postErr := coord.RefreshAccountCatalog(context.Background(), acc.ID)
	if !errors.Is(postErr, ErrCatalogCoordinatorClosed) {
		t.Errorf("expected ErrCatalogCoordinatorClosed, got %v", postErr)
	}

	wg.Wait()
}

func TestCatalogCoordinatorTypedNilRejection(t *testing.T) {
	var nilCatalogRepo *memoryCatalogRepository
	var nilQuotaRepo *memoryQuotaRepository
	var nilCredUse *testCredentialUsePort
	var nilReg *ProviderRegistry

	_, err1 := NewCatalogCoordinator(nilCatalogRepo, newMemoryQuotaRepository(), &testCredentialUsePort{}, &ProviderRegistry{}, CatalogCoordinatorOptions{})
	if !errors.Is(err1, ErrCatalogCoordinatorInvalid) {
		t.Errorf("expected ErrCatalogCoordinatorInvalid for typed-nil repo, got %v", err1)
	}

	_, err2 := NewCatalogCoordinator(newMemoryCatalogRepository(), nilQuotaRepo, &testCredentialUsePort{}, &ProviderRegistry{}, CatalogCoordinatorOptions{})
	if !errors.Is(err2, ErrCatalogCoordinatorInvalid) {
		t.Errorf("expected ErrCatalogCoordinatorInvalid for typed-nil quota repo, got %v", err2)
	}

	_, err3 := NewCatalogCoordinator(newMemoryCatalogRepository(), newMemoryQuotaRepository(), nilCredUse, &ProviderRegistry{}, CatalogCoordinatorOptions{})
	if !errors.Is(err3, ErrCatalogCoordinatorInvalid) {
		t.Errorf("expected ErrCatalogCoordinatorInvalid for typed-nil credUse, got %v", err3)
	}

	_, err4 := NewCatalogCoordinator(newMemoryCatalogRepository(), newMemoryQuotaRepository(), &testCredentialUsePort{}, nilReg, CatalogCoordinatorOptions{})
	if !errors.Is(err4, ErrCatalogCoordinatorInvalid) {
		t.Errorf("expected ErrCatalogCoordinatorInvalid for typed-nil registry, got %v", err4)
	}
}

func TestCatalogCoordinatorPanicContainment(t *testing.T) {
	acc, _, reg, _ := setupTestEnvironment(t)
	repo := newMemoryCatalogRepository()
	credUse := &testCredentialUsePort{panicOnUse: true}

	coord, err := NewCatalogCoordinator(repo, newMemoryQuotaRepository(), credUse, reg, CatalogCoordinatorOptions{})
	if err != nil {
		t.Fatalf("NewCatalogCoordinator failed: %v", err)
	}

	_, refreshErr := coord.RefreshAccountCatalog(context.Background(), acc.ID)
	if !errors.Is(refreshErr, ErrCatalogCoordinatorInvalid) {
		t.Errorf("expected ErrCatalogCoordinatorInvalid on panic containment, got %v", refreshErr)
	}
}

func TestIsSnapshotStaleForRefreshMatrix(t *testing.T) {
	now := time.Date(2026, 7, 25, 12, 0, 0, 0, time.UTC)
	gen, _ := accounts.NewGeneration(1)
	pID, _ := accounts.ParseProviderID("googlegemini")
	aID, _ := accounts.ParseAccountID("acc-123456789012")
	aKind, _ := accounts.ParseAccountKind("personal")
	sKey, _ := accounts.ParseScopeKey("scope-test")
	owner, _ := corecatalog.NewOwner(pID, aID, aKind, sKey)

	// 1. 59m ago -> fresh (false)
	ts59m, _ := accounts.ParseTimestamp("2026-07-25T11:01:00Z")
	snap59m, _ := corecatalog.NewSnapshot(owner, gen, ts59m, models.FreshnessFresh, models.ServingVariants{})
	if IsSnapshotStaleForRefresh(snap59m, now) {
		t.Errorf("expected 59m snapshot to NOT be stale for refresh")
	}

	// 2. Exact 60m ago -> fresh (false, no-trigger)
	ts1h, _ := accounts.ParseTimestamp("2026-07-25T11:00:00Z")
	snap1h, _ := corecatalog.NewSnapshot(owner, gen, ts1h, models.FreshnessFresh, models.ServingVariants{})
	if IsSnapshotStaleForRefresh(snap1h, now) {
		t.Errorf("expected exact 1h snapshot to NOT be stale for refresh (no-trigger)")
	}

	// 3. 61m ago (>1h) -> stale for refresh (true)
	ts1h1s, _ := accounts.ParseTimestamp("2026-07-25T10:59:00Z")
	snap1h1s, _ := corecatalog.NewSnapshot(owner, gen, ts1h1s, models.FreshnessFresh, models.ServingVariants{})
	if !IsSnapshotStaleForRefresh(snap1h1s, now) {
		t.Errorf("expected >1h snapshot to be stale for refresh")
	}

	// 4. FreshnessStale -> stale for refresh (true)
	snapStale, _ := corecatalog.NewSnapshot(owner, gen, ts59m, models.FreshnessStale, models.ServingVariants{})
	if !IsSnapshotStaleForRefresh(snapStale, now) {
		t.Errorf("expected FreshnessStale snapshot to be stale for refresh")
	}
}

type multiCredentialUsePort struct {
	mu         sync.Mutex
	accounts   map[string]accounts.Account
	dispatched []accounts.AccountID
	delay      time.Duration
}

func (p *multiCredentialUsePort) UseCredential(
	ctx context.Context,
	accountID accounts.AccountID,
	consumer CredentialUseConsumer,
) error {
	p.mu.Lock()
	acc, ok := p.accounts[accountID.String()]
	p.dispatched = append(p.dispatched, accountID)
	p.mu.Unlock()

	if !ok {
		return errors.New("account_not_found")
	}

	if p.delay > 0 {
		select {
		case <-time.After(p.delay):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return consumer(ctx, acc, acc.CredentialGeneration, []byte("token-xyz"))
}

func TestCatalogCoordinatorScheduleStartupRefresh(t *testing.T) {
	now := time.Date(2026, 7, 25, 12, 0, 0, 0, time.UTC)
	gen, _ := accounts.NewGeneration(1)
	pID, _ := accounts.ParseProviderID("googlegemini")
	aKind, _ := accounts.ParseAccountKind("personal")
	sKey, _ := accounts.ParseScopeKey("scope-test")

	aID1, _ := accounts.ParseAccountID("acc-111111111111")
	owner1, _ := corecatalog.NewOwner(pID, aID1, aKind, sKey)
	ts60m, _ := accounts.ParseTimestamp("2026-07-25T11:00:00Z") // exact 60m -> no-trigger
	snap1, _ := corecatalog.NewSnapshot(owner1, gen, ts60m, models.FreshnessFresh, models.ServingVariants{})

	aID2, _ := accounts.ParseAccountID("acc-222222222222")
	owner2, _ := corecatalog.NewOwner(pID, aID2, aKind, sKey)
	ts61m, _ := accounts.ParseTimestamp("2026-07-25T10:59:00Z") // >1h -> trigger
	snap2, _ := corecatalog.NewSnapshot(owner2, gen, ts61m, models.FreshnessFresh, models.ServingVariants{})

	aID3, _ := accounts.ParseAccountID("acc-333333333333")
	owner3, _ := corecatalog.NewOwner(pID, aID3, aKind, sKey)
	snap3, _ := corecatalog.NewSnapshot(owner3, gen, ts60m, models.FreshnessStale, models.ServingVariants{}) // stale -> trigger

	cat := corecatalog.NewCatalog()
	_ = cat.Put(snap1)
	_ = cat.Put(snap2)
	_ = cat.Put(snap3)

	repo := newMemoryCatalogRepository()
	repo.revision = 1
	repo.catalog = cat

	acc1 := credentialLifecycleAccount(t, aID1.String())
	acc2 := credentialLifecycleAccount(t, aID2.String())
	acc3 := credentialLifecycleAccount(t, aID3.String())

	multiCredUse := &multiCredentialUsePort{
		accounts: map[string]accounts.Account{
			aID1.String(): acc1,
			aID2.String(): acc2,
			aID3.String(): acc3,
		},
	}

	registration := providerRegistrationFixture(t, pID.String())
	registration.Descriptor.AccountKinds[0].Capabilities = []ProviderCapability{ProviderCapabilityModelDiscovery}
	registration.ModelSource = &testModelSource{}
	reg, _ := NewProviderRegistry([]ProviderRegistration{registration})

	coord, err := NewCatalogCoordinator(repo, newMemoryQuotaRepository(), multiCredUse, reg, CatalogCoordinatorOptions{
		Clock: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewCatalogCoordinator failed: %v", err)
	}

	scheduled, err := coord.ScheduleStartupRefresh(context.Background(), now)
	if err != nil {
		t.Fatalf("ScheduleStartupRefresh failed: %v", err)
	}

	if len(scheduled) != 2 {
		t.Fatalf("expected 2 scheduled accounts, got %d", len(scheduled))
	}

	scheduledMap := make(map[string]bool)
	for _, id := range scheduled {
		scheduledMap[id.String()] = true
	}

	if scheduledMap[aID1.String()] {
		t.Errorf("acc-111111111111 (exact 60m) should NOT be scheduled")
	}
	if !scheduledMap[aID2.String()] {
		t.Errorf("acc-222222222222 (>1h) SHOULD be scheduled")
	}
	if !scheduledMap[aID3.String()] {
		t.Errorf("acc-333333333333 (stale) SHOULD be scheduled")
	}

	// Verify exact target-owner dispatch and tracked shutdown completion
	if err := coord.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown failed: %v", err)
	}

	multiCredUse.mu.Lock()
	dispatchedMap := make(map[string]bool)
	for _, id := range multiCredUse.dispatched {
		dispatchedMap[id.String()] = true
	}
	multiCredUse.mu.Unlock()

	if !dispatchedMap[aID2.String()] || !dispatchedMap[aID3.String()] {
		t.Errorf("expected exact target-owner dispatch for acc2 and acc3, got dispatched: %v", dispatchedMap)
	}

	// Verify Capacity Rejection
	coordBounded, err := NewCatalogCoordinator(repo, newMemoryQuotaRepository(), multiCredUse, reg, CatalogCoordinatorOptions{
		MaxTotalJobs: 1,
		Clock:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewCatalogCoordinator bounded failed: %v", err)
	}

	boundedScheduled, errBounded := coordBounded.ScheduleStartupRefresh(context.Background(), now)
	if !errors.Is(errBounded, ErrCatalogCoordinatorCapacityExceeded) {
		t.Fatalf("expected ErrCatalogCoordinatorCapacityExceeded on bounded startup refresh, got %v", errBounded)
	}

	if len(boundedScheduled) != 1 {
		t.Errorf("expected capacity rejection to limit startup scheduling to 1 job, got %d", len(boundedScheduled))
	}
	_ = coordBounded.Shutdown(context.Background())

	// Verify Cancellation / Shutdown on in-flight startup refresh
	slowCredUse := &multiCredentialUsePort{
		accounts: map[string]accounts.Account{
			aID2.String(): acc2,
			aID3.String(): acc3,
		},
		delay: 200 * time.Millisecond,
	}
	coordSlow, _ := NewCatalogCoordinator(repo, newMemoryQuotaRepository(), slowCredUse, reg, CatalogCoordinatorOptions{
		Clock: func() time.Time { return now },
	})
	_, _ = coordSlow.ScheduleStartupRefresh(context.Background(), now)
	shutdownErr := coordSlow.Shutdown(context.Background())
	if shutdownErr != nil {
		t.Errorf("Shutdown on in-flight startup jobs failed: %v", shutdownErr)
	}
}

func TestCatalogCoordinatorScheduleStartupRefreshOnSemanticRevisionMismatch(t *testing.T) {
	now := time.Date(2026, 7, 25, 12, 0, 0, 0, time.UTC)
	gen, _ := accounts.NewGeneration(1)
	pID, _ := accounts.ParseProviderID("googlegemini")
	aKind, _ := accounts.ParseAccountKind("personal")
	sKey, _ := accounts.ParseScopeKey("scope-test")
	freshTimestamp, _ := accounts.ParseTimestamp(now.Add(-5 * time.Minute).Format(time.RFC3339Nano))
	currentRevision, _ := ParseModelCatalogSemanticRevision("model-catalog-v1")
	oldRevision, _ := ParseModelCatalogSemanticRevision("model-catalog-v0")

	ownerFacts := []struct {
		id string
	}{
		{id: "acc-111111111111"},
		{id: "acc-222222222222"},
		{id: "acc-333333333333"},
	}
	snapshots := make([]corecatalog.Snapshot, 0, len(ownerFacts))
	for _, fact := range ownerFacts {
		accountID, _ := accounts.ParseAccountID(fact.id)
		owner, _ := corecatalog.NewOwner(pID, accountID, aKind, sKey)
		snapshot, _ := corecatalog.NewSnapshot(owner, gen, freshTimestamp, models.FreshnessFresh, models.ServingVariants{})
		snapshots = append(snapshots, snapshot)
	}
	catalog := corecatalog.NewCatalog()
	for _, snapshot := range snapshots {
		_ = catalog.Put(snapshot)
	}
	currentBinding, err := memoryCatalogBinding(snapshots[0], currentRevision)
	if err != nil {
		t.Fatal(err)
	}
	oldBinding, err := memoryCatalogBinding(snapshots[1], oldRevision)
	if err != nil {
		t.Fatal(err)
	}
	provenance, err := NewCatalogProvenance(
		CatalogProvenanceDocumentValid,
		[]CatalogProvenanceBinding{currentBinding, oldBinding},
	)
	if err != nil {
		t.Fatal(err)
	}
	repository := newMemoryCatalogRepository()
	repository.revision = 1
	repository.catalog = catalog
	repository.provenance = provenance

	credentialUse := &multiCredentialUsePort{accounts: map[string]accounts.Account{}}
	for _, snapshot := range snapshots {
		accountID := snapshot.Owner().AccountID()
		credentialUse.accounts[accountID.String()] = credentialLifecycleAccount(t, accountID.String())
	}
	registration := providerRegistrationFixture(t, pID.String())
	registration.Descriptor.AccountKinds[0].Capabilities = []ProviderCapability{ProviderCapabilityModelDiscovery}
	registration.ModelSource = &testModelSource{}
	registry, _ := NewProviderRegistry([]ProviderRegistration{registration})
	coordinator, err := NewCatalogCoordinator(repository, newMemoryQuotaRepository(), credentialUse, registry, CatalogCoordinatorOptions{
		Clock: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewCatalogCoordinator failed: %v", err)
	}
	scheduled, err := coordinator.ScheduleStartupRefresh(context.Background(), now)
	if err != nil {
		t.Fatalf("ScheduleStartupRefresh failed: %v", err)
	}
	oldAccountID := snapshots[1].Owner().AccountID()
	if len(scheduled) != 1 || scheduled[0] != oldAccountID {
		t.Fatalf("semantic revision startup scheduling = %v, want only %s", scheduled, oldAccountID)
	}
	if err := coordinator.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown failed: %v", err)
	}
	credentialUse.mu.Lock()
	dispatched := append([]accounts.AccountID(nil), credentialUse.dispatched...)
	credentialUse.mu.Unlock()
	if len(dispatched) != 1 || dispatched[0] != oldAccountID {
		t.Fatalf("semantic revision startup dispatch = %v, want only %s", dispatched, oldAccountID)
	}
}

func TestCatalogCoordinatorOldRevisionDiscoveryFailureKeepsFreshPreimageAndReplans(t *testing.T) {
	now := time.Date(2026, 7, 25, 12, 0, 0, 0, time.UTC)
	gen, _ := accounts.NewGeneration(1)
	pID, _ := accounts.ParseProviderID("googlegemini")
	aKind, _ := accounts.ParseAccountKind("personal")
	sKey, _ := accounts.ParseScopeKey("scope-test")
	accountID, _ := accounts.ParseAccountID("acc-111111111111")
	owner, _ := corecatalog.NewOwner(pID, accountID, aKind, sKey)
	fetchedAt, _ := accounts.ParseTimestamp(now.Add(-5 * time.Minute).Format(time.RFC3339Nano))
	snapshot, _ := corecatalog.NewSnapshot(owner, gen, fetchedAt, models.FreshnessFresh, models.ServingVariants{})
	catalog := corecatalog.NewCatalog()
	_ = catalog.Put(snapshot)
	oldRevision, _ := ParseModelCatalogSemanticRevision("model-catalog-v0")
	binding, err := memoryCatalogBinding(snapshot, oldRevision)
	if err != nil {
		t.Fatal(err)
	}
	provenance, err := NewCatalogProvenance(CatalogProvenanceDocumentValid, []CatalogProvenanceBinding{binding})
	if err != nil {
		t.Fatal(err)
	}
	repository := newMemoryCatalogRepository()
	repository.revision = 1
	repository.catalog = catalog
	repository.provenance = provenance

	registration := providerRegistrationFixture(t, pID.String())
	registration.Descriptor.AccountKinds[0].Capabilities = []ProviderCapability{ProviderCapabilityModelDiscovery}
	modelSource := &testModelSource{err: errors.New("discovery_failed_network")}
	registration.ModelSource = modelSource
	registry, _ := NewProviderRegistry([]ProviderRegistration{registration})
	coordinator, err := NewCatalogCoordinator(
		repository,
		newMemoryQuotaRepository(),
		&testCredentialUsePort{account: credentialLifecycleAccount(t, accountID.String()), credGen: gen, token: []byte("token-xyz")},
		registry,
		CatalogCoordinatorOptions{Clock: func() time.Time { return now }},
	)
	if err != nil {
		t.Fatalf("NewCatalogCoordinator failed: %v", err)
	}
	scheduled, err := coordinator.ScheduleStartupRefresh(context.Background(), now)
	if err != nil || len(scheduled) != 1 || scheduled[0] != accountID {
		t.Fatalf("startup scheduling = %v/%v", scheduled, err)
	}
	if result := coordinator.RefreshAccountCatalogResult(context.Background(), accountID); result.Err() == nil {
		t.Fatal("expected discovery failure")
	}
	repository.mu.Lock()
	if repository.revision != 1 || len(repository.commitKinds) != 0 {
		repository.mu.Unlock()
		t.Fatalf("old-revision failure-stale was stamped: revision=%d commits=%v", repository.revision, repository.commitKinds)
	}
	stored, found, _ := repository.catalog.Get(owner)
	repository.mu.Unlock()
	if !found || stored.Freshness() != models.FreshnessFresh {
		t.Fatal("old-revision failure changed the fresh preimage")
	}
	replanned, err := coordinator.ScheduleStartupRefresh(context.Background(), now.Add(61*time.Minute))
	if err != nil || len(replanned) != 1 || replanned[0] != accountID {
		t.Fatalf("hourly-staleness replanning = %v/%v", replanned, err)
	}
	if err := coordinator.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown failed: %v", err)
	}
}

func TestCatalogCoordinatorCredentialReplacementDiscoveryFailureStalePreservation(t *testing.T) {
	acc, gen1, reg, modelSource := setupTestEnvironment(t)
	modelSource.err = errors.New("discovery_failed_network")

	pID := acc.ProviderID
	aKind := acc.Kind
	sKey := acc.ScopeKey
	owner, _ := corecatalog.NewOwner(pID, acc.ID, aKind, sKey)
	ts, _ := accounts.ParseTimestamp("2026-07-25T10:00:00Z")
	sv := models.ServingVariants{}
	initialCatalogSnap, _ := corecatalog.NewSnapshot(owner, gen1, ts, models.FreshnessFresh, sv)

	cat := corecatalog.NewCatalog()
	_ = cat.Put(initialCatalogSnap)

	repo := newMemoryCatalogRepository()
	repo.revision = 1
	repo.catalog = cat
	seedMemoryCatalogProvenance(t, repo, initialCatalogSnap)

	gen2, _ := accounts.NewGeneration(2)
	credUse := &testCredentialUsePort{account: acc, credGen: gen2, token: []byte("token-replaced-gen2")}

	coord, err := NewCatalogCoordinator(repo, newMemoryQuotaRepository(), credUse, reg, CatalogCoordinatorOptions{})
	if err != nil {
		t.Fatalf("NewCatalogCoordinator failed: %v", err)
	}

	_, refreshErr := coord.RefreshAccountCatalog(context.Background(), acc.ID)
	if refreshErr == nil {
		t.Fatalf("expected refresh error from discovery failure, got nil")
	}

	repo.mu.Lock()
	finalRev := repo.revision
	finalCat := repo.catalog
	repo.mu.Unlock()

	if finalRev != 2 {
		t.Fatalf("expected catalog revision 2 (stale commit post-replacement), got %d", finalRev)
	}

	storedSnap, found, _ := finalCat.Get(owner)
	if !found {
		t.Fatalf("expected stored snapshot for owner post-failure")
	}
	if storedSnap.Freshness() != models.FreshnessStale {
		t.Errorf("expected FreshnessStale, got %v", storedSnap.Freshness())
	}
	if storedSnap.CredentialGeneration() != gen1 {
		t.Errorf("expected LKG snapshot generation 1 preserved, got %v", storedSnap.CredentialGeneration())
	}
	if storedSnap.FetchedAt().String() != ts.String() {
		t.Errorf("expected LKG fetched_at %s preserved, got %s", ts.String(), storedSnap.FetchedAt().String())
	}
}

type revisionConflictCatalogRepository struct {
	*memoryCatalogRepository
	conflicts int
	hook      func()
	commits   int32
}

func (repository *revisionConflictCatalogRepository) Commit(
	ctx context.Context,
	request CatalogCommitRequest,
) (CatalogCommitResult, error) {
	if int(atomic.AddInt32(&repository.commits, 1)) <= repository.conflicts {
		if repository.hook != nil {
			repository.hook()
		}
		return CatalogCommitResult{}, ErrCatalogStaleRevision
	}
	return repository.memoryCatalogRepository.Commit(ctx, request)
}

func conflictTestVariant(t *testing.T, hostValue string) models.ServingVariant {
	t.Helper()
	host, err := models.ParseHostModelID(hostValue)
	if err != nil {
		t.Fatal(err)
	}
	providerModel, err := models.ParseProviderModelID(hostValue)
	if err != nil {
		t.Fatal(err)
	}
	upstream, err := models.ParseUpstreamExecutionModelID(hostValue)
	if err != nil {
		t.Fatal(err)
	}
	family, err := models.ParseFamilyID("gemini")
	if err != nil {
		t.Fatal(err)
	}
	variant, err := models.NewServingVariant(models.ServingVariantInput{
		HostModelID: host, ProviderModelID: providerModel,
		UpstreamExecutionModelID: upstream, FamilyID: family,
		DisplayName: models.AbsentDisplayName(), Capabilities: []models.Capability{models.CapabilityText},
		ContextTokenLimit: models.AbsentTokenLimit(), OutputTokenLimit: models.AbsentTokenLimit(),
		Freshness: models.FreshnessFresh,
	})
	if err != nil {
		t.Fatal(err)
	}
	return variant
}

func bumpMemoryCatalogRevision(repository *memoryCatalogRepository, owner corecatalog.Owner, generation accounts.Generation, fetchedAt accounts.Timestamp) {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	repository.revision++
	next := corecatalog.NewCatalog()
	for _, snapshot := range repository.catalog.Snapshots() {
		replaced := snapshot
		if snapshot.Owner().Equal(owner) {
			if value, err := corecatalog.NewSnapshot(owner, generation, fetchedAt, models.FreshnessFresh, snapshot.Variants()); err == nil {
				replaced = value
			}
		}
		_ = next.Put(replaced)
	}
	repository.catalog = next
}

func TestCatalogCoordinatorStartupRefreshCommitsEveryOwnerAcrossRevisionConflicts(t *testing.T) {
	now := time.Date(2026, 7, 25, 12, 0, 0, 0, time.UTC)
	gen, _ := accounts.NewGeneration(1)
	pID, _ := accounts.ParseProviderID("provider-a")
	aKind, _ := accounts.ParseAccountKind("personal")
	sKey, _ := accounts.ParseScopeKey("personal")
	fetchedAt, _ := accounts.ParseTimestamp(now.Add(-5 * time.Minute).Format(time.RFC3339Nano))
	oldRevision, _ := ParseModelCatalogSemanticRevision("model-catalog-v0")
	variant := conflictTestVariant(t, "gemini-conflict-model")
	variants, _ := models.NewServingVariants([]models.ServingVariant{variant})

	catalog := corecatalog.NewCatalog()
	owners := make([]corecatalog.Owner, 0, 3)
	bindings := make([]CatalogProvenanceBinding, 0, 3)
	credentialUse := &multiCredentialUsePort{accounts: map[string]accounts.Account{}}
	for _, accountValue := range []string{"acc-111111111111", "acc-222222222222", "acc-333333333333", "acc-444444444444", "acc-555555555555"} {
		accountID, _ := accounts.ParseAccountID(accountValue)
		owner, _ := corecatalog.NewOwner(pID, accountID, aKind, sKey)
		snapshot, _ := corecatalog.NewSnapshot(owner, gen, fetchedAt, models.FreshnessFresh, models.ServingVariants{})
		if err := catalog.Put(snapshot); err != nil {
			t.Fatal(err)
		}
		binding, err := memoryCatalogBinding(snapshot, oldRevision)
		if err != nil {
			t.Fatal(err)
		}
		owners = append(owners, owner)
		bindings = append(bindings, binding)
		credentialUse.accounts[accountID.String()] = credentialLifecycleAccount(t, accountID.String())
	}
	provenance, err := NewCatalogProvenance(CatalogProvenanceDocumentValid, bindings)
	if err != nil {
		t.Fatal(err)
	}
	repository := newMemoryCatalogRepository()
	repository.revision = 1
	repository.catalog = catalog
	repository.provenance = provenance

	release := make(chan struct{})
	modelSource := &testModelSource{
		variants:        variants,
		discoverEntered: make(chan struct{}, len(owners)),
		discoverNext:    release,
	}
	registration := providerRegistrationFixture(t, pID.String())
	registration.Descriptor.AccountKinds[0].Capabilities = []ProviderCapability{ProviderCapabilityModelDiscovery}
	registration.ModelSource = modelSource
	registry, _ := NewProviderRegistry([]ProviderRegistration{registration})
	coordinator, err := NewCatalogCoordinator(repository, newMemoryQuotaRepository(), credentialUse, registry, CatalogCoordinatorOptions{
		Clock: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	scheduled, err := coordinator.ScheduleStartupRefresh(context.Background(), now)
	if err != nil || len(scheduled) != len(owners) {
		t.Fatalf("startup scheduling = %v/%v", scheduled, err)
	}
	enteredDeadline := time.After(5 * time.Second)
	for range owners {
		select {
		case <-modelSource.discoverEntered:
		case <-enteredDeadline:
			t.Fatal("startup discoveries did not all start")
		}
	}
	coordinator.mu.Lock()
	jobs := make([]*catalogRefreshJob, 0, len(owners))
	for _, job := range coordinator.catalogJobs {
		jobs = append(jobs, job)
	}
	coordinator.mu.Unlock()
	if len(jobs) != len(owners) {
		t.Fatalf("startup jobs = %d, want %d", len(jobs), len(owners))
	}
	close(release)
	for _, job := range jobs {
		select {
		case <-job.done:
		case <-time.After(5 * time.Second):
			t.Fatal("startup refresh job did not complete")
		}
		if job.err != nil || job.terminalStatus != CatalogRefreshTerminalSucceeded {
			t.Fatalf("startup refresh job = %v/%v", job.terminalStatus, job.err)
		}
	}
	if calls := atomic.LoadInt32(&modelSource.discoverCalls); calls != int32(len(owners)) {
		t.Fatalf("discovery calls = %d, want %d", calls, len(owners))
	}
	currentRevision, _ := ParseModelCatalogSemanticRevision("model-catalog-v1")
	repository.mu.Lock()
	defer repository.mu.Unlock()
	for _, owner := range owners {
		snapshot, found, _ := repository.catalog.Get(owner)
		if !found || snapshot.Freshness() != models.FreshnessFresh || snapshot.Variants().Len() != 1 {
			t.Fatalf("owner %s was not refreshed", owner.AccountID())
		}
		binding, bound := repository.provenance.Binding(owner)
		if !bound || binding.SemanticRevision() != currentRevision {
			t.Fatalf("owner %s provenance revision was not upgraded", owner.AccountID())
		}
	}
	if err := coordinator.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestCatalogCoordinatorCommitRetriesConcurrentRevisionWithoutRediscovery(t *testing.T) {
	now := time.Date(2026, 7, 25, 12, 0, 0, 0, time.UTC)
	gen, _ := accounts.NewGeneration(1)
	pID, _ := accounts.ParseProviderID("provider-a")
	aKind, _ := accounts.ParseAccountKind("personal")
	sKey, _ := accounts.ParseScopeKey("personal")
	accountID, _ := accounts.ParseAccountID("acc-111111111111")
	owner, _ := corecatalog.NewOwner(pID, accountID, aKind, sKey)
	fetchedAt, _ := accounts.ParseTimestamp(now.Add(-5 * time.Minute).Format(time.RFC3339Nano))
	snapshot, _ := corecatalog.NewSnapshot(owner, gen, fetchedAt, models.FreshnessFresh, models.ServingVariants{})
	catalog := corecatalog.NewCatalog()
	_ = catalog.Put(snapshot)
	currentRevision, _ := ParseModelCatalogSemanticRevision("model-catalog-v1")
	binding, _ := memoryCatalogBinding(snapshot, currentRevision)
	provenance, _ := NewCatalogProvenance(CatalogProvenanceDocumentValid, []CatalogProvenanceBinding{binding})
	baseRepository := newMemoryCatalogRepository()
	baseRepository.revision = 1
	baseRepository.catalog = catalog
	baseRepository.provenance = provenance
	repository := &revisionConflictCatalogRepository{
		memoryCatalogRepository: baseRepository,
		conflicts:               1,
		hook: func() {
			baseRepository.mu.Lock()
			baseRepository.revision++
			baseRepository.mu.Unlock()
		},
	}
	variants, _ := models.NewServingVariants([]models.ServingVariant{conflictTestVariant(t, "gemini-retried-model")})
	modelSource := &testModelSource{variants: variants}
	registration := providerRegistrationFixture(t, pID.String())
	registration.Descriptor.AccountKinds[0].Capabilities = []ProviderCapability{ProviderCapabilityModelDiscovery}
	registration.ModelSource = modelSource
	registry, _ := NewProviderRegistry([]ProviderRegistration{registration})
	coordinator, err := NewCatalogCoordinator(repository, newMemoryQuotaRepository(), &testCredentialUsePort{
		account: credentialLifecycleAccount(t, accountID.String()), credGen: gen, token: []byte("token-xyz"),
	}, registry, CatalogCoordinatorOptions{Clock: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	result := coordinator.RefreshAccountCatalogResult(context.Background(), accountID)
	if result.Err() != nil || result.TerminalStatus() != CatalogRefreshTerminalSucceeded {
		t.Fatalf("retried refresh result = %v/%v", result.TerminalStatus(), result.Err())
	}
	if calls := atomic.LoadInt32(&repository.commits); calls != 2 {
		t.Fatalf("commit attempts = %d, want 2", calls)
	}
	if calls := atomic.LoadInt32(&modelSource.discoverCalls); calls != 1 {
		t.Fatalf("discovery calls = %d, want 1", calls)
	}
	repository.mu.Lock()
	stored, found, _ := repository.catalog.Get(owner)
	repository.mu.Unlock()
	if !found || stored.Variants().Len() != 1 {
		t.Fatal("retried commit did not persist the discovered snapshot")
	}
}

func TestCatalogCoordinatorCommitRetryStopsWhenOwnerGenerationChanges(t *testing.T) {
	now := time.Date(2026, 7, 25, 12, 0, 0, 0, time.UTC)
	gen, _ := accounts.NewGeneration(1)
	nextGen, _ := accounts.NewGeneration(2)
	pID, _ := accounts.ParseProviderID("provider-a")
	aKind, _ := accounts.ParseAccountKind("personal")
	sKey, _ := accounts.ParseScopeKey("personal")
	accountID, _ := accounts.ParseAccountID("acc-111111111111")
	owner, _ := corecatalog.NewOwner(pID, accountID, aKind, sKey)
	fetchedAt, _ := accounts.ParseTimestamp(now.Add(-5 * time.Minute).Format(time.RFC3339Nano))
	snapshot, _ := corecatalog.NewSnapshot(owner, gen, fetchedAt, models.FreshnessFresh, models.ServingVariants{})
	catalog := corecatalog.NewCatalog()
	_ = catalog.Put(snapshot)
	currentRevision, _ := ParseModelCatalogSemanticRevision("model-catalog-v1")
	binding, _ := memoryCatalogBinding(snapshot, currentRevision)
	provenance, _ := NewCatalogProvenance(CatalogProvenanceDocumentValid, []CatalogProvenanceBinding{binding})
	baseRepository := newMemoryCatalogRepository()
	baseRepository.revision = 1
	baseRepository.catalog = catalog
	baseRepository.provenance = provenance
	repository := &revisionConflictCatalogRepository{
		memoryCatalogRepository: baseRepository,
		conflicts:               1,
		hook: func() {
			bumpMemoryCatalogRevision(baseRepository, owner, nextGen, fetchedAt)
		},
	}
	modelSource := &testModelSource{variants: models.ServingVariants{}}
	registration := providerRegistrationFixture(t, pID.String())
	registration.Descriptor.AccountKinds[0].Capabilities = []ProviderCapability{ProviderCapabilityModelDiscovery}
	registration.ModelSource = modelSource
	registry, _ := NewProviderRegistry([]ProviderRegistration{registration})
	coordinator, err := NewCatalogCoordinator(repository, newMemoryQuotaRepository(), &testCredentialUsePort{
		account: credentialLifecycleAccount(t, accountID.String()), credGen: gen, token: []byte("token-xyz"),
	}, registry, CatalogCoordinatorOptions{Clock: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	result := coordinator.RefreshAccountCatalogResult(context.Background(), accountID)
	if !errors.Is(result.Err(), ErrCatalogStaleRevision) {
		t.Fatalf("changed-generation retry error = %v, want stale revision", result.Err())
	}
	if calls := atomic.LoadInt32(&repository.commits); calls != 1 {
		t.Fatalf("commit attempts = %d, want 1", calls)
	}
	if calls := atomic.LoadInt32(&modelSource.discoverCalls); calls != 1 {
		t.Fatalf("discovery calls = %d, want 1", calls)
	}
	baseRepository.mu.Lock()
	stored, found, _ := baseRepository.catalog.Get(owner)
	baseRepository.mu.Unlock()
	if !found || stored.CredentialGeneration() != nextGen {
		t.Fatal("retry overwrote a concurrently changed owner")
	}
}

func TestCatalogCoordinatorCommitRetryStopsWhenOwnerReceivedNewerData(t *testing.T) {
	run := func(t *testing.T, discoveryErr error) {
		now := time.Date(2026, 7, 25, 12, 0, 0, 0, time.UTC)
		gen, _ := accounts.NewGeneration(1)
		pID, _ := accounts.ParseProviderID("provider-a")
		aKind, _ := accounts.ParseAccountKind("personal")
		sKey, _ := accounts.ParseScopeKey("personal")
		accountID, _ := accounts.ParseAccountID("acc-111111111111")
		owner, _ := corecatalog.NewOwner(pID, accountID, aKind, sKey)
		fetchedAt, _ := accounts.ParseTimestamp(now.Add(-5 * time.Minute).Format(time.RFC3339Nano))
		newerFetchedAt, _ := accounts.ParseTimestamp(now.Add(-4 * time.Minute).Format(time.RFC3339Nano))
		snapshot, _ := corecatalog.NewSnapshot(owner, gen, fetchedAt, models.FreshnessFresh, models.ServingVariants{})
		catalog := corecatalog.NewCatalog()
		_ = catalog.Put(snapshot)
		currentRevision, _ := ParseModelCatalogSemanticRevision("model-catalog-v1")
		binding, _ := memoryCatalogBinding(snapshot, currentRevision)
		provenance, _ := NewCatalogProvenance(CatalogProvenanceDocumentValid, []CatalogProvenanceBinding{binding})
		newerVariants, _ := models.NewServingVariants([]models.ServingVariant{conflictTestVariant(t, "gemini-newer-data")})
		newerSnapshot, _ := corecatalog.NewSnapshot(owner, gen, newerFetchedAt, models.FreshnessFresh, newerVariants)
		baseRepository := newMemoryCatalogRepository()
		baseRepository.revision = 1
		baseRepository.catalog = catalog
		baseRepository.provenance = provenance
		var hookErr error
		repository := &revisionConflictCatalogRepository{
			memoryCatalogRepository: baseRepository,
			conflicts:               1,
			hook: func() {
				generation := gen
				transition, err := NewCatalogAuthoritativeDiscoveryTransition(currentRevision)
				if err != nil {
					hookErr = err
					return
				}
				_, hookErr = baseRepository.Commit(context.Background(), CatalogCommitRequest{
					ExpectedRevision: 1,
					Snapshot:         newerSnapshot,
					OwnerPreconditions: []CatalogOwnerPrecondition{{
						Owner: owner, ExpectedPresence: true, ExpectedGeneration: &generation,
					}},
					Provenance: transition,
				})
			},
		}
		discoveredVariants, _ := models.NewServingVariants([]models.ServingVariant{conflictTestVariant(t, "gemini-discovery-data")})
		modelSource := &testModelSource{variants: discoveredVariants, err: discoveryErr}
		registration := providerRegistrationFixture(t, pID.String())
		registration.Descriptor.AccountKinds[0].Capabilities = []ProviderCapability{ProviderCapabilityModelDiscovery}
		registration.ModelSource = modelSource
		registry, _ := NewProviderRegistry([]ProviderRegistration{registration})
		coordinator, err := NewCatalogCoordinator(repository, newMemoryQuotaRepository(), &testCredentialUsePort{
			account: credentialLifecycleAccount(t, accountID.String()), credGen: gen, token: []byte("token-xyz"),
		}, registry, CatalogCoordinatorOptions{Clock: func() time.Time { return now }})
		if err != nil {
			t.Fatal(err)
		}
		result := coordinator.RefreshAccountCatalogResult(context.Background(), accountID)
		if result.Err() == nil {
			t.Fatal("newer-data conflict produced no error")
		}
		if hookErr != nil {
			t.Fatalf("newer-data hook failed: %v", hookErr)
		}
		if calls := atomic.LoadInt32(&repository.commits); calls != 1 {
			t.Fatalf("commit attempts = %d, want 1", calls)
		}
		if calls := atomic.LoadInt32(&modelSource.discoverCalls); calls != 1 {
			t.Fatalf("discovery calls = %d, want 1", calls)
		}
		baseRepository.mu.Lock()
		stored, found, _ := baseRepository.catalog.Get(owner)
		storedBinding, bound := baseRepository.provenance.Binding(owner)
		baseRepository.mu.Unlock()
		if !found || stored.FetchedAt() != newerFetchedAt ||
			stored.Freshness() != models.FreshnessFresh ||
			stored.Variants().Len() != 1 ||
			stored.Variants().Values()[0].HostModelID().String() != "gemini-newer-data" ||
			!bound || storedBinding.FetchedAt() != newerFetchedAt {
			t.Fatal("newer owner data was overwritten or made stale")
		}
	}
	t.Run("discovery success", func(t *testing.T) {
		run(t, nil)
	})
	t.Run("failure-stale finalization", func(t *testing.T) {
		run(t, errors.New("discovery_failed_network"))
	})
}

func TestCatalogOwnerUnchangedDetectsUnboundVariantDiff(t *testing.T) {
	gen, _ := accounts.NewGeneration(1)
	pID, _ := accounts.ParseProviderID("provider-a")
	aKind, _ := accounts.ParseAccountKind("personal")
	sKey, _ := accounts.ParseScopeKey("personal")
	accountID, _ := accounts.ParseAccountID("acc-111111111111")
	owner, _ := corecatalog.NewOwner(pID, accountID, aKind, sKey)
	fetchedAt, _ := accounts.ParseTimestamp("2026-07-25T12:00:00Z")

	variantsA, _ := models.NewServingVariants([]models.ServingVariant{conflictTestVariant(t, "gemini-variant-a")})
	variantsB, _ := models.NewServingVariants([]models.ServingVariant{conflictTestVariant(t, "gemini-variant-b")})
	snapA, _ := corecatalog.NewSnapshot(owner, gen, fetchedAt, models.FreshnessFresh, variantsA)
	snapASame, _ := corecatalog.NewSnapshot(owner, gen, fetchedAt, models.FreshnessFresh, variantsA)
	snapB, _ := corecatalog.NewSnapshot(owner, gen, fetchedAt, models.FreshnessFresh, variantsB)

	catA := corecatalog.NewCatalog()
	_ = catA.Put(snapA)
	catASame := corecatalog.NewCatalog()
	_ = catASame.Put(snapASame)
	catB := corecatalog.NewCatalog()
	_ = catB.Put(snapB)

	unbound, _ := NewCatalogProvenance(CatalogProvenanceDocumentMissing, nil)
	before := CatalogSnapshot{Revision: 1, Catalog: catA, Provenance: unbound}
	afterSame := CatalogSnapshot{Revision: 2, Catalog: catASame, Provenance: unbound}
	afterDiff := CatalogSnapshot{Revision: 2, Catalog: catB, Provenance: unbound}

	if !catalogOwnerUnchanged(before, afterSame, owner) {
		t.Fatal("catalogOwnerUnchanged() = false for identical unbound owner snapshots, want true")
	}
	if catalogOwnerUnchanged(before, afterDiff, owner) {
		t.Fatal("catalogOwnerUnchanged() = true when unbound owner variants differed, want false")
	}
}

func TestCatalogCoordinatorCommitRetryStopsWhenUnboundOwnerVariantsChanged(t *testing.T) {
	now := time.Date(2026, 7, 25, 12, 0, 0, 0, time.UTC)
	gen, _ := accounts.NewGeneration(1)
	pID, _ := accounts.ParseProviderID("provider-a")
	aKind, _ := accounts.ParseAccountKind("personal")
	sKey, _ := accounts.ParseScopeKey("personal")
	accountID, _ := accounts.ParseAccountID("acc-111111111111")
	owner, _ := corecatalog.NewOwner(pID, accountID, aKind, sKey)
	fetchedAt, _ := accounts.ParseTimestamp(now.Add(-5 * time.Minute).Format(time.RFC3339Nano))

	initialVariants, _ := models.NewServingVariants([]models.ServingVariant{conflictTestVariant(t, "gemini-initial-unbound")})
	concurrentVariants, _ := models.NewServingVariants([]models.ServingVariant{conflictTestVariant(t, "gemini-concurrent-unbound")})
	discoveredVariants, _ := models.NewServingVariants([]models.ServingVariant{conflictTestVariant(t, "gemini-stale-discovery")})

	initialSnapshot, _ := corecatalog.NewSnapshot(owner, gen, fetchedAt, models.FreshnessFresh, initialVariants)
	concurrentSnapshot, _ := corecatalog.NewSnapshot(owner, gen, fetchedAt, models.FreshnessFresh, concurrentVariants)

	cat := corecatalog.NewCatalog()
	_ = cat.Put(initialSnapshot)
	unbound, _ := NewCatalogProvenance(CatalogProvenanceDocumentMissing, nil)

	baseRepository := newMemoryCatalogRepository()
	baseRepository.revision = 1
	baseRepository.catalog = cat
	baseRepository.provenance = unbound

	repository := &revisionConflictCatalogRepository{
		memoryCatalogRepository: baseRepository,
		conflicts:               1,
		hook: func() {
			// Concurrent writer replaces only Variants with identical Generation/FetchedAt/Freshness
			// and leaves provenance unbound.
			baseRepository.mu.Lock()
			defer baseRepository.mu.Unlock()
			nextCat := corecatalog.NewCatalog()
			_ = nextCat.Put(concurrentSnapshot)
			baseRepository.catalog = nextCat
			baseRepository.revision++
			baseRepository.provenance = unbound
		},
	}

	modelSource := &testModelSource{variants: discoveredVariants}
	registration := providerRegistrationFixture(t, pID.String())
	registration.Descriptor.AccountKinds[0].Capabilities = []ProviderCapability{ProviderCapabilityModelDiscovery}
	registration.ModelSource = modelSource
	registry, _ := NewProviderRegistry([]ProviderRegistration{registration})
	coordinator, err := NewCatalogCoordinator(repository, newMemoryQuotaRepository(), &testCredentialUsePort{
		account: credentialLifecycleAccount(t, accountID.String()), credGen: gen, token: []byte("token-xyz"),
	}, registry, CatalogCoordinatorOptions{Clock: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}

	result := coordinator.RefreshAccountCatalogResult(context.Background(), accountID)
	if !errors.Is(result.Err(), ErrCatalogStaleRevision) {
		t.Fatalf("RefreshAccountCatalogResult() err = %v, want ErrCatalogStaleRevision", result.Err())
	}
	if calls := atomic.LoadInt32(&repository.commits); calls != 1 {
		t.Fatalf("commit attempts = %d, want 1", calls)
	}
	if calls := atomic.LoadInt32(&modelSource.discoverCalls); calls != 1 {
		t.Fatalf("discovery calls = %d, want 1", calls)
	}
	baseRepository.mu.Lock()
	stored, found, _ := baseRepository.catalog.Get(owner)
	baseRepository.mu.Unlock()
	if !found || !stored.Variants().Equal(concurrentVariants) {
		t.Fatal("retry overwrote concurrently updated unbound owner variants")
	}
}

func TestCatalogCoordinatorCommitRetryProceedsWhenTargetOwnerWasAbsent(t *testing.T) {
	now := time.Date(2026, 7, 25, 12, 0, 0, 0, time.UTC)
	gen, _ := accounts.NewGeneration(1)
	pID, _ := accounts.ParseProviderID("provider-a")
	aKind, _ := accounts.ParseAccountKind("personal")
	sKey, _ := accounts.ParseScopeKey("personal")
	accountID, _ := accounts.ParseAccountID("acc-111111111111")
	otherAccountID, _ := accounts.ParseAccountID("acc-222222222222")
	otherOwner, _ := corecatalog.NewOwner(pID, otherAccountID, aKind, sKey)
	fetchedAt, _ := accounts.ParseTimestamp(now.Add(-5 * time.Minute).Format(time.RFC3339Nano))
	currentRevision, _ := ParseModelCatalogSemanticRevision("model-catalog-v1")
	otherVariants, _ := models.NewServingVariants([]models.ServingVariant{conflictTestVariant(t, "gemini-other-owner")})
	otherSnapshot, _ := corecatalog.NewSnapshot(otherOwner, gen, fetchedAt, models.FreshnessFresh, otherVariants)
	baseRepository := newMemoryCatalogRepository()
	baseRepository.revision = 1
	var hookErr error
	repository := &revisionConflictCatalogRepository{
		memoryCatalogRepository: baseRepository,
		conflicts:               1,
		hook: func() {
			transition, err := NewCatalogAuthoritativeDiscoveryTransition(currentRevision)
			if err != nil {
				hookErr = err
				return
			}
			_, hookErr = baseRepository.Commit(context.Background(), CatalogCommitRequest{
				ExpectedRevision: 1,
				Snapshot:         otherSnapshot,
				OwnerPreconditions: []CatalogOwnerPrecondition{{
					Owner: otherOwner, ExpectedPresence: false,
				}},
				Provenance: transition,
			})
		},
	}
	discoveredVariants, _ := models.NewServingVariants([]models.ServingVariant{conflictTestVariant(t, "gemini-target-owner")})
	modelSource := &testModelSource{variants: discoveredVariants}
	registration := providerRegistrationFixture(t, pID.String())
	registration.Descriptor.AccountKinds[0].Capabilities = []ProviderCapability{ProviderCapabilityModelDiscovery}
	registration.ModelSource = modelSource
	registry, _ := NewProviderRegistry([]ProviderRegistration{registration})
	coordinator, err := NewCatalogCoordinator(repository, newMemoryQuotaRepository(), &testCredentialUsePort{
		account: credentialLifecycleAccount(t, accountID.String()), credGen: gen, token: []byte("token-xyz"),
	}, registry, CatalogCoordinatorOptions{Clock: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	result := coordinator.RefreshAccountCatalogResult(context.Background(), accountID)
	if result.Err() != nil || result.TerminalStatus() != CatalogRefreshTerminalSucceeded {
		t.Fatalf("absent-owner retry result = %v/%v", result.TerminalStatus(), result.Err())
	}
	if hookErr != nil {
		t.Fatalf("other-owner hook failed: %v", hookErr)
	}
	if calls := atomic.LoadInt32(&repository.commits); calls != 2 {
		t.Fatalf("commit attempts = %d, want 2", calls)
	}
	if calls := atomic.LoadInt32(&modelSource.discoverCalls); calls != 1 {
		t.Fatalf("discovery calls = %d, want 1", calls)
	}
	targetOwner, _ := corecatalog.NewOwner(pID, accountID, aKind, sKey)
	baseRepository.mu.Lock()
	targetStored, targetFound, _ := baseRepository.catalog.Get(targetOwner)
	otherStored, otherFound, _ := baseRepository.catalog.Get(otherOwner)
	baseRepository.mu.Unlock()
	if !targetFound || targetStored.Variants().Len() != 1 ||
		!otherFound || otherStored.Variants().Len() != 1 {
		t.Fatal("absent-owner retry did not commit the target beside the concurrent owner")
	}
}

func TestCatalogCoordinatorFailureStaleCarryRetriesConcurrentRevision(t *testing.T) {
	now := time.Date(2026, 7, 25, 12, 0, 0, 0, time.UTC)
	gen, _ := accounts.NewGeneration(1)
	pID, _ := accounts.ParseProviderID("provider-a")
	aKind, _ := accounts.ParseAccountKind("personal")
	sKey, _ := accounts.ParseScopeKey("personal")
	accountID, _ := accounts.ParseAccountID("acc-111111111111")
	owner, _ := corecatalog.NewOwner(pID, accountID, aKind, sKey)
	fetchedAt, _ := accounts.ParseTimestamp(now.Add(-5 * time.Minute).Format(time.RFC3339Nano))
	snapshot, _ := corecatalog.NewSnapshot(owner, gen, fetchedAt, models.FreshnessFresh, models.ServingVariants{})
	catalog := corecatalog.NewCatalog()
	_ = catalog.Put(snapshot)
	currentRevision, _ := ParseModelCatalogSemanticRevision("model-catalog-v1")
	binding, _ := memoryCatalogBinding(snapshot, currentRevision)
	provenance, _ := NewCatalogProvenance(CatalogProvenanceDocumentValid, []CatalogProvenanceBinding{binding})
	baseRepository := newMemoryCatalogRepository()
	baseRepository.revision = 1
	baseRepository.catalog = catalog
	baseRepository.provenance = provenance
	repository := &revisionConflictCatalogRepository{
		memoryCatalogRepository: baseRepository,
		conflicts:               1,
		hook: func() {
			baseRepository.mu.Lock()
			baseRepository.revision++
			baseRepository.mu.Unlock()
		},
	}
	modelSource := &testModelSource{err: errors.New("discovery_failed_network")}
	registration := providerRegistrationFixture(t, pID.String())
	registration.Descriptor.AccountKinds[0].Capabilities = []ProviderCapability{ProviderCapabilityModelDiscovery}
	registration.ModelSource = modelSource
	registry, _ := NewProviderRegistry([]ProviderRegistration{registration})
	coordinator, err := NewCatalogCoordinator(repository, newMemoryQuotaRepository(), &testCredentialUsePort{
		account: credentialLifecycleAccount(t, accountID.String()), credGen: gen, token: []byte("token-xyz"),
	}, registry, CatalogCoordinatorOptions{Clock: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	result := coordinator.RefreshAccountCatalogResult(context.Background(), accountID)
	if result.Err() == nil {
		t.Fatal("expected discovery failure result")
	}
	if calls := atomic.LoadInt32(&repository.commits); calls != 2 {
		t.Fatalf("failure-stale commit attempts = %d, want 2", calls)
	}
	baseRepository.mu.Lock()
	stored, found, _ := baseRepository.catalog.Get(owner)
	baseRepository.mu.Unlock()
	if !found || stored.Freshness() != models.FreshnessStale {
		t.Fatal("failure-stale carry was not retried onto the reloaded revision")
	}
}

func TestCatalogCoordinatorLogsPanicsAndFailuresWithoutLeakingSecrets(t *testing.T) {
	sentinels := []string{
		"SENTINEL_ACCESS_TOKEN",
		"SENTINEL_PLATFORM_KEY",
		"SENTINEL_API_KEY",
		"sentinel-user@example.invalid",
		"/Users/sentinel/private/state.json",
		"SENTINEL_PROVIDER_BODY",
		"SENTINEL_PANIC_ERROR_SECRET",
		"SENTINEL_PANIC_USE_CREDENTIAL",
	}
	secretErr := errors.New(strings.Join(sentinels, " "))

	assertNoSentinels := func(t *testing.T, output string) {
		t.Helper()
		for _, secret := range sentinels {
			if strings.Contains(output, secret) {
				t.Fatalf("log leaked sentinel %q: %s", secret, output)
			}
		}
	}
	newLogger := func() (*bytes.Buffer, *slog.Logger) {
		var buf bytes.Buffer
		return &buf, slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn}))
	}

	t.Run("catalog panic string and error values are omitted from log", func(t *testing.T) {
		for _, panicVal := range []any{"SENTINEL_PANIC_USE_CREDENTIAL", secretErr} {
			acc, _, reg, _ := setupTestEnvironment(t)
			buf, logger := newLogger()
			coord, err := NewCatalogCoordinator(
				newMemoryCatalogRepository(),
				newMemoryQuotaRepository(),
				&testCredentialUsePort{panicValue: panicVal},
				reg,
				CatalogCoordinatorOptions{Logger: logger},
			)
			if err != nil {
				t.Fatal(err)
			}
			_, refreshErr := coord.RefreshAccountCatalog(context.Background(), acc.ID)
			if !errors.Is(refreshErr, ErrCatalogCoordinatorInvalid) {
				t.Fatalf("expected ErrCatalogCoordinatorInvalid, got %v", refreshErr)
			}
			if err := coord.Shutdown(context.Background()); err != nil {
				t.Fatal(err)
			}
			lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
			if len(lines) != 1 {
				t.Fatalf("expected 1 log line, got %d: %q", len(lines), buf.String())
			}
			line := lines[0]
			for _, want := range []string{
				"level=ERROR",
				"msg=catalog_refresh_job_panic",
				"component=catalog_coordinator",
				"commit_in_flight=false",
				"duration_ms=",
			} {
				if !strings.Contains(line, want) {
					t.Fatalf("log line missing %q: %s", want, line)
				}
			}
			assertNoSentinels(t, line)
		}
	})

	t.Run("quota panic error value is omitted from log", func(t *testing.T) {
		acc, _, reg, _ := setupQuotaTestEnv(t, "personal")
		buf, logger := newLogger()
		coord, err := NewCatalogCoordinator(
			newMemoryCatalogRepository(),
			newMemoryQuotaRepository(),
			&testCredentialUsePort{panicValue: secretErr},
			reg,
			CatalogCoordinatorOptions{Logger: logger},
		)
		if err != nil {
			t.Fatal(err)
		}
		_, refreshErr := coord.RefreshAccountQuota(context.Background(), acc.ID)
		if !errors.Is(refreshErr, ErrCatalogCoordinatorInvalid) {
			t.Fatalf("expected ErrCatalogCoordinatorInvalid, got %v", refreshErr)
		}
		if err := coord.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
		if len(lines) != 1 {
			t.Fatalf("expected 1 log line, got %d: %q", len(lines), buf.String())
		}
		line := lines[0]
		for _, want := range []string{
			"level=ERROR",
			"msg=quota_refresh_job_panic",
			"component=catalog_coordinator",
			"duration_ms=",
		} {
			if !strings.Contains(line, want) {
				t.Fatalf("log line missing %q: %s", want, line)
			}
		}
		assertNoSentinels(t, line)
	})

	t.Run("catalog non-cancel failure logs once without secrets and cancel is silent", func(t *testing.T) {
		acc, gen, reg, modelSource := setupTestEnvironment(t)
		modelSource.err = secretErr
		buf, logger := newLogger()
		coord, err := NewCatalogCoordinator(
			newMemoryCatalogRepository(),
			newMemoryQuotaRepository(),
			&testCredentialUsePort{account: acc, credGen: gen, token: []byte("SENTINEL_ACCESS_TOKEN")},
			reg,
			CatalogCoordinatorOptions{Logger: logger},
		)
		if err != nil {
			t.Fatal(err)
		}
		if _, refreshErr := coord.RefreshAccountCatalog(context.Background(), acc.ID); refreshErr == nil {
			t.Fatal("expected discovery error")
		}
		if err := coord.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
		if len(lines) != 1 {
			t.Fatalf("expected 1 log line, got %d: %q", len(lines), buf.String())
		}
		line := lines[0]
		for _, want := range []string{
			"level=WARN",
			"msg=catalog_refresh_failed",
			"component=catalog_coordinator",
			"provider=" + acc.ProviderID.String(),
			"reason=catalog_refresh_failed",
			"duration_ms=",
		} {
			if !strings.Contains(line, want) {
				t.Fatalf("log line missing %q: %s", want, line)
			}
		}
		assertNoSentinels(t, line)

		buf.Reset()
		modelSource.err = context.Canceled
		coordCancel, err := NewCatalogCoordinator(
			newMemoryCatalogRepository(),
			newMemoryQuotaRepository(),
			&testCredentialUsePort{account: acc, credGen: gen, token: []byte("SENTINEL_ACCESS_TOKEN")},
			reg,
			CatalogCoordinatorOptions{Logger: logger},
		)
		if err != nil {
			t.Fatal(err)
		}
		if _, refreshErr := coordCancel.RefreshAccountCatalog(context.Background(), acc.ID); !errors.Is(refreshErr, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", refreshErr)
		}
		if err := coordCancel.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
		if buf.Len() != 0 {
			t.Fatalf("canceled catalog refresh should not log, got %q", buf.String())
		}
	})

	t.Run("quota non-cancel failure logs once without secrets and cancel is silent", func(t *testing.T) {
		acc, gen, reg, reader := setupQuotaTestEnv(t, "personal")
		reader.err = secretErr
		buf, logger := newLogger()
		coord, err := NewCatalogCoordinator(
			newMemoryCatalogRepository(),
			newMemoryQuotaRepository(),
			&testCredentialUsePort{account: acc, credGen: gen, token: []byte("SENTINEL_ACCESS_TOKEN")},
			reg,
			CatalogCoordinatorOptions{Logger: logger},
		)
		if err != nil {
			t.Fatal(err)
		}
		if _, refreshErr := coord.RefreshAccountQuota(context.Background(), acc.ID); refreshErr == nil {
			t.Fatal("expected quota read error")
		}
		if err := coord.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
		if len(lines) != 1 {
			t.Fatalf("expected 1 log line, got %d: %q", len(lines), buf.String())
		}
		line := lines[0]
		for _, want := range []string{
			"level=WARN",
			"msg=quota_refresh_failed",
			"component=catalog_coordinator",
			"provider=" + acc.ProviderID.String(),
			"reason=quota_refresh_failed",
			"duration_ms=",
		} {
			if !strings.Contains(line, want) {
				t.Fatalf("log line missing %q: %s", want, line)
			}
		}
		assertNoSentinels(t, line)

		buf.Reset()
		reader.err = context.Canceled
		coordCancel, err := NewCatalogCoordinator(
			newMemoryCatalogRepository(),
			newMemoryQuotaRepository(),
			&testCredentialUsePort{account: acc, credGen: gen, token: []byte("SENTINEL_ACCESS_TOKEN")},
			reg,
			CatalogCoordinatorOptions{Logger: logger},
		)
		if err != nil {
			t.Fatal(err)
		}
		if _, refreshErr := coordCancel.RefreshAccountQuota(context.Background(), acc.ID); !errors.Is(refreshErr, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", refreshErr)
		}
		if err := coordCancel.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
		if buf.Len() != 0 {
			t.Fatalf("canceled quota refresh should not log, got %q", buf.String())
		}
	})
}

type blockingLogWriter struct {
	started chan struct{}
	once    sync.Once
	release chan struct{}
}

func (w *blockingLogWriter) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.started) })
	<-w.release
	return len(p), nil
}

func TestCatalogCoordinatorBlockedLogWriterDoesNotBlockWaiters(t *testing.T) {
	t.Run("catalog panic waiter returns before log write finishes", func(t *testing.T) {
		acc, _, reg, _ := setupTestEnvironment(t)
		writer := &blockingLogWriter{started: make(chan struct{}), release: make(chan struct{})}
		logger := slog.New(slog.NewTextHandler(writer, &slog.HandlerOptions{Level: slog.LevelWarn}))
		coord, err := NewCatalogCoordinator(
			newMemoryCatalogRepository(),
			newMemoryQuotaRepository(),
			&testCredentialUsePort{panicValue: "SENTINEL_PANIC"},
			reg,
			CatalogCoordinatorOptions{Logger: logger},
		)
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			_, refreshErr := coord.RefreshAccountCatalog(context.Background(), acc.ID)
			done <- refreshErr
		}()
		select {
		case refreshErr := <-done:
			if !errors.Is(refreshErr, ErrCatalogCoordinatorInvalid) {
				t.Fatalf("refreshErr = %v, want ErrCatalogCoordinatorInvalid", refreshErr)
			}
		case <-time.After(2 * time.Second):
			close(writer.release)
			t.Fatal("catalog waiter blocked behind log write")
		}
		select {
		case <-writer.started:
		case <-time.After(2 * time.Second):
			close(writer.release)
			t.Fatal("log write did not start")
		}
		close(writer.release)
		if err := coord.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("quota failure waiter returns before log write finishes", func(t *testing.T) {
		acc, gen, reg, reader := setupQuotaTestEnv(t, "personal")
		reader.err = errors.New("SENTINEL_QUOTA_ERR")
		writer := &blockingLogWriter{started: make(chan struct{}), release: make(chan struct{})}
		logger := slog.New(slog.NewTextHandler(writer, &slog.HandlerOptions{Level: slog.LevelWarn}))
		coord, err := NewCatalogCoordinator(
			newMemoryCatalogRepository(),
			newMemoryQuotaRepository(),
			&testCredentialUsePort{account: acc, credGen: gen, token: []byte("SENTINEL_ACCESS_TOKEN")},
			reg,
			CatalogCoordinatorOptions{Logger: logger},
		)
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			_, refreshErr := coord.RefreshAccountQuota(context.Background(), acc.ID)
			done <- refreshErr
		}()
		select {
		case refreshErr := <-done:
			if refreshErr == nil {
				t.Fatal("expected quota failure")
			}
		case <-time.After(2 * time.Second):
			close(writer.release)
			t.Fatal("quota waiter blocked behind log write")
		}
		select {
		case <-writer.started:
		case <-time.After(2 * time.Second):
			close(writer.release)
			t.Fatal("log write did not start")
		}
		close(writer.release)
		if err := coord.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
	})
}

func TestCatalogCoordinatorTypedJobMapsIsolateQuotaPrefixAndCountUniqueOwners(t *testing.T) {
	pID, err := accounts.ParseProviderID("googlegemini")
	if err != nil {
		t.Fatal(err)
	}
	aKind, _ := accounts.ParseAccountKind("personal")
	sKey, _ := accounts.ParseScopeKey("scope-test")
	disp, _ := accounts.ParseDisplayLabel("Test Account")
	gen, _ := accounts.NewGeneration(1)
	ts, _ := accounts.ParseTimestamp("2026-07-25T10:00:00Z")

	makeAccount := func(rawID string) accounts.Account {
		id, parseErr := accounts.ParseAccountID(rawID)
		if parseErr != nil {
			t.Fatalf("ParseAccountID(%q): %v", rawID, parseErr)
		}
		return accounts.Account{
			ID:                   id,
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
	}

	t.Run("quota-prefixed account ID and base account ID never collide", func(t *testing.T) {
		prefixedAcc := makeAccount("quota:foo")
		baseAcc := makeAccount("foo")

		modelSource := &testModelSource{
			discoverReady: make(chan struct{}),
			discoverNext:  make(chan struct{}),
		}
		quotaReader := &coordTestQuotaReader{
			readReady: make(chan struct{}),
			readNext:  make(chan struct{}),
		}
		regFixture := providerRegistrationFixture(t, pID.String())
		regFixture.Descriptor.AccountKinds[0].Capabilities = []ProviderCapability{
			ProviderCapabilityModelDiscovery,
			ProviderCapabilityQuota,
		}
		regFixture.ModelSource = modelSource
		regFixture.QuotaReader = quotaReader
		registry, err := NewProviderRegistry([]ProviderRegistration{regFixture})
		if err != nil {
			t.Fatal(err)
		}

		credUse := &multiCredentialUsePort{
			accounts: map[string]accounts.Account{
				prefixedAcc.ID.String(): prefixedAcc,
				baseAcc.ID.String():     baseAcc,
			},
		}
		coord, err := NewCatalogCoordinator(
			newMemoryCatalogRepository(),
			newMemoryQuotaRepository(),
			credUse,
			registry,
			CatalogCoordinatorOptions{},
		)
		if err != nil {
			t.Fatal(err)
		}
		defer coord.Shutdown(context.Background())

		catalogErrCh := make(chan error, 1)
		quotaErrCh := make(chan error, 1)
		go func() {
			_, refreshErr := coord.RefreshAccountCatalog(context.Background(), prefixedAcc.ID)
			catalogErrCh <- refreshErr
		}()
		go func() {
			_, refreshErr := coord.RefreshAccountQuota(context.Background(), baseAcc.ID)
			quotaErrCh <- refreshErr
		}()

		select {
		case <-modelSource.discoverReady:
		case <-time.After(5 * time.Second):
			t.Fatal("catalog refresh for quota:foo did not reach discovery")
		}
		select {
		case <-quotaReader.readReady:
		case <-time.After(5 * time.Second):
			t.Fatal("quota refresh for foo did not reach ReadQuota")
		}

		coord.mu.Lock()
		catJobs := len(coord.catalogJobs)
		quotaJobs := len(coord.quotaJobs)
		owners := len(coord.activeOwners)
		coord.mu.Unlock()
		if catJobs != 1 || quotaJobs != 1 || owners != 2 {
			t.Fatalf("active counts = catalog:%d quota:%d owners:%d, want 1/1/2", catJobs, quotaJobs, owners)
		}

		close(modelSource.discoverNext)
		close(quotaReader.readNext)
		if refreshErr := <-catalogErrCh; refreshErr != nil {
			t.Fatalf("catalog refresh failed: %v", refreshErr)
		}
		if refreshErr := <-quotaErrCh; refreshErr != nil {
			t.Fatalf("quota refresh failed: %v", refreshErr)
		}
	})

	t.Run("same owner shares active owner slot across catalog and quota while enforcing MaxTotalJobs", func(t *testing.T) {
		accA := makeAccount("acc-owner-a")
		accB := makeAccount("acc-owner-b")

		modelSource := &testModelSource{
			discoverReady: make(chan struct{}),
			discoverNext:  make(chan struct{}),
		}
		quotaReader := &coordTestQuotaReader{
			readReady: make(chan struct{}),
			readNext:  make(chan struct{}),
		}
		regFixture := providerRegistrationFixture(t, pID.String())
		regFixture.Descriptor.AccountKinds[0].Capabilities = []ProviderCapability{
			ProviderCapabilityModelDiscovery,
			ProviderCapabilityQuota,
		}
		regFixture.ModelSource = modelSource
		regFixture.QuotaReader = quotaReader
		registry, err := NewProviderRegistry([]ProviderRegistration{regFixture})
		if err != nil {
			t.Fatal(err)
		}
		credUse := &multiCredentialUsePort{
			accounts: map[string]accounts.Account{
				accA.ID.String(): accA,
				accB.ID.String(): accB,
			},
		}
		coord, err := NewCatalogCoordinator(
			newMemoryCatalogRepository(),
			newMemoryQuotaRepository(),
			credUse,
			registry,
			CatalogCoordinatorOptions{MaxActiveOwners: 1, MaxTotalJobs: 2},
		)
		if err != nil {
			t.Fatal(err)
		}
		defer coord.Shutdown(context.Background())

		catErrCh := make(chan error, 1)
		quotaErrCh := make(chan error, 1)
		go func() {
			_, refreshErr := coord.RefreshAccountCatalog(context.Background(), accA.ID)
			catErrCh <- refreshErr
		}()
		select {
		case <-modelSource.discoverReady:
		case <-time.After(5 * time.Second):
			t.Fatal("catalog refresh for accA did not start")
		}

		// A second distinct owner must be rejected by MaxActiveOwners=1.
		if _, capErr := coord.RefreshAccountCatalog(context.Background(), accB.ID); !errors.Is(capErr, ErrCatalogCoordinatorCapacityExceeded) {
			t.Fatalf("second owner error = %v, want ErrCatalogCoordinatorCapacityExceeded", capErr)
		}

		// The same owner can start a concurrent quota job because MaxTotalJobs=2.
		go func() {
			_, refreshErr := coord.RefreshAccountQuota(context.Background(), accA.ID)
			quotaErrCh <- refreshErr
		}()
		select {
		case <-quotaReader.readReady:
		case <-time.After(5 * time.Second):
			t.Fatal("quota refresh for same owner accA was blocked")
		}

		coord.mu.Lock()
		owners := len(coord.activeOwners)
		ownerRefCount := coord.activeOwners[accA.ID]
		totalJobs := len(coord.catalogJobs) + len(coord.quotaJobs)
		coord.mu.Unlock()
		if owners != 1 || ownerRefCount != 2 || totalJobs != 2 {
			t.Fatalf("counts = owners:%d refcount:%d totalJobs:%d, want 1/2/2", owners, ownerRefCount, totalJobs)
		}

		close(modelSource.discoverNext)
		close(quotaReader.readNext)
		if refreshErr := <-catErrCh; refreshErr != nil {
			t.Fatalf("catalog refresh failed: %v", refreshErr)
		}
		if refreshErr := <-quotaErrCh; refreshErr != nil {
			t.Fatalf("quota refresh failed: %v", refreshErr)
		}
		coord.mu.Lock()
		remainingOwners := len(coord.activeOwners)
		coord.mu.Unlock()
		if remainingOwners != 0 {
			t.Fatalf("remaining activeOwners = %d, want 0", remainingOwners)
		}
	})

	t.Run("MaxTotalJobs rejects new job independently when activeOwners has room", func(t *testing.T) {
		accA := makeAccount("acc-total-cap-a")
		accB := makeAccount("acc-total-cap-b")

		modelSource := &testModelSource{
			discoverReady: make(chan struct{}),
			discoverNext:  make(chan struct{}),
		}
		quotaReader := &coordTestQuotaReader{
			readReady: make(chan struct{}),
			readNext:  make(chan struct{}),
		}
		regFixture := providerRegistrationFixture(t, pID.String())
		regFixture.Descriptor.AccountKinds[0].Capabilities = []ProviderCapability{
			ProviderCapabilityModelDiscovery,
			ProviderCapabilityQuota,
		}
		regFixture.ModelSource = modelSource
		regFixture.QuotaReader = quotaReader
		registry, err := NewProviderRegistry([]ProviderRegistration{regFixture})
		if err != nil {
			t.Fatal(err)
		}
		credUse := &multiCredentialUsePort{
			accounts: map[string]accounts.Account{
				accA.ID.String(): accA,
				accB.ID.String(): accB,
			},
		}
		coord, err := NewCatalogCoordinator(
			newMemoryCatalogRepository(),
			newMemoryQuotaRepository(),
			credUse,
			registry,
			CatalogCoordinatorOptions{MaxActiveOwners: 2, MaxTotalJobs: 2},
		)
		if err != nil {
			t.Fatal(err)
		}
		defer coord.Shutdown(context.Background())

		catErrCh := make(chan error, 1)
		quotaErrCh := make(chan error, 1)
		go func() {
			_, refreshErr := coord.RefreshAccountCatalog(context.Background(), accA.ID)
			catErrCh <- refreshErr
		}()
		select {
		case <-modelSource.discoverReady:
		case <-time.After(5 * time.Second):
			t.Fatal("catalog refresh for accA did not start")
		}
		go func() {
			_, refreshErr := coord.RefreshAccountQuota(context.Background(), accA.ID)
			quotaErrCh <- refreshErr
		}()
		select {
		case <-quotaReader.readReady:
		case <-time.After(5 * time.Second):
			t.Fatal("quota refresh for accA did not start")
		}

		coord.mu.Lock()
		owners := len(coord.activeOwners)
		totalJobs := len(coord.catalogJobs) + len(coord.quotaJobs)
		coord.mu.Unlock()
		if owners != 1 || totalJobs != 2 {
			t.Fatalf("counts = owners:%d totalJobs:%d, want 1/2", owners, totalJobs)
		}

		// activeOwners (1) < MaxActiveOwners (2), but totalJobs (2) == MaxTotalJobs (2).
		if _, capErr := coord.RefreshAccountCatalog(context.Background(), accB.ID); !errors.Is(capErr, ErrCatalogCoordinatorCapacityExceeded) {
			t.Fatalf("catalog refresh for accB = %v, want ErrCatalogCoordinatorCapacityExceeded", capErr)
		}
		if _, capErr := coord.RefreshAccountQuota(context.Background(), accB.ID); !errors.Is(capErr, ErrCatalogCoordinatorCapacityExceeded) {
			t.Fatalf("quota refresh for accB = %v, want ErrCatalogCoordinatorCapacityExceeded", capErr)
		}

		close(modelSource.discoverNext)
		close(quotaReader.readNext)
		if refreshErr := <-catErrCh; refreshErr != nil {
			t.Fatalf("catalog refresh failed: %v", refreshErr)
		}
		if refreshErr := <-quotaErrCh; refreshErr != nil {
			t.Fatalf("quota refresh failed: %v", refreshErr)
		}
	})
}

type blockingCatalogWorkerSource struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (s *blockingCatalogWorkerSource) Discover(
	_ context.Context,
	_ accounts.Account,
	_ []byte,
) (models.ServingVariants, error) {
	s.once.Do(func() { close(s.entered) })
	<-s.release
	return models.ServingVariants{}, context.Canceled
}

func TestCatalogCoordinatorConcurrentShutdownWaitsForWorkers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		acc, gen, _, _ := setupTestEnvironment(t)
		source := &blockingCatalogWorkerSource{
			entered: make(chan struct{}),
			release: make(chan struct{}),
		}
		regFixture := providerRegistrationFixture(t, acc.ProviderID.String())
		regFixture.Descriptor.AccountKinds[0].Capabilities = []ProviderCapability{ProviderCapabilityModelDiscovery}
		regFixture.ModelSource = source
		reg, err := NewProviderRegistry([]ProviderRegistration{regFixture})
		if err != nil {
			t.Fatal(err)
		}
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
		if err := coord.Shutdown(nil); !errors.Is(err, ErrCatalogCoordinatorInvalid) {
			t.Fatalf("Shutdown(nil) = %v, want ErrCatalogCoordinatorInvalid", err)
		}

		refreshDone := make(chan struct{})
		go func() {
			defer close(refreshDone)
			_, _ = coord.RefreshAccountCatalog(context.Background(), acc.ID)
		}()
		select {
		case <-source.entered:
		case <-time.After(time.Second):
			close(source.release)
			t.Fatal("worker did not start")
		}

		shortCtx, shortCancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer shortCancel()
		if err := coord.Shutdown(shortCtx); !errors.Is(err, context.DeadlineExceeded) {
			close(source.release)
			t.Fatalf("first bounded Shutdown = %v, want context.DeadlineExceeded", err)
		}

		shutdownA := make(chan error, 1)
		shutdownB := make(chan error, 1)
		go func() { shutdownA <- coord.Shutdown(context.Background()) }()
		go func() { shutdownB <- coord.Shutdown(context.Background()) }()

		synctest.Wait()
		select {
		case err := <-shutdownA:
			close(source.release)
			t.Fatalf("second Shutdown returned early while worker was still running: %v", err)
		case err := <-shutdownB:
			close(source.release)
			t.Fatalf("third Shutdown returned early while worker was still running: %v", err)
		default:
		}

		close(source.release)
		for name, ch := range map[string]chan error{"shutdownA": shutdownA, "shutdownB": shutdownB} {
			select {
			case err := <-ch:
				if err != nil {
					t.Fatalf("%s failed: %v", name, err)
				}
			case <-time.After(time.Second):
				t.Fatalf("%s did not complete after worker exited", name)
			}
		}
		<-refreshDone

		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := coord.Shutdown(canceledCtx); err != nil {
			t.Fatalf("post-completion Shutdown with canceled ctx = %v, want nil", err)
		}
	})
}
