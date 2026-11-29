package app

import (
	"context"
	"errors"
	"log/slog"
	"reflect"
	"sync"
	"time"

	"github.com/abenzerps/w8ro/internal/core/accounts"
	corecatalog "github.com/abenzerps/w8ro/internal/core/catalog"
	"github.com/abenzerps/w8ro/internal/core/models"
)

var (
	ErrCatalogCoordinatorClosed           = errors.New("catalog_coordinator_closed")
	ErrCatalogCoordinatorCapacityExceeded = errors.New("catalog_coordinator_capacity_exceeded")
	ErrCatalogCoordinatorInvalid          = errors.New("catalog_coordinator_invalid")
)

const (
	defaultCatalogCoordinatorJobTimeout    = 30 * time.Second
	defaultFailureStaleFinalizationReserve = 2 * time.Second
	minimumSplittableCoordinatorJobTimeout = 2 * time.Nanosecond
)

type CatalogCoordinatorOptions struct {
	MaxActiveOwners                 int
	MaxTotalJobs                    int
	MaxWaitersPerJob                int
	JobTimeout                      time.Duration
	failureStaleFinalizationReserve time.Duration
	Clock                           func() time.Time
	Logger                          *slog.Logger
}

func (opts CatalogCoordinatorOptions) normalize() CatalogCoordinatorOptions {
	if opts.MaxActiveOwners <= 0 {
		opts.MaxActiveOwners = 64
	}
	if opts.MaxTotalJobs <= 0 {
		opts.MaxTotalJobs = 128
	}
	if opts.MaxWaitersPerJob <= 0 {
		opts.MaxWaitersPerJob = 32
	}
	if opts.JobTimeout <= 0 {
		opts.JobTimeout = defaultCatalogCoordinatorJobTimeout
	}
	// time.Duration cannot represent two positive partitions below 2ns.
	if opts.JobTimeout < minimumSplittableCoordinatorJobTimeout {
		opts.JobTimeout = minimumSplittableCoordinatorJobTimeout
	}
	if opts.failureStaleFinalizationReserve <= 0 {
		opts.failureStaleFinalizationReserve = defaultFailureStaleFinalizationReserve
	}
	maximumReserve := opts.JobTimeout / 2
	if opts.failureStaleFinalizationReserve > maximumReserve {
		opts.failureStaleFinalizationReserve = maximumReserve
	}
	if opts.Clock == nil {
		opts.Clock = time.Now
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	return opts
}

type catalogRefreshJob struct {
	accountID      accounts.AccountID
	done           chan struct{}
	snapshot       CatalogSnapshot
	err            error
	terminalStatus CatalogRefreshTerminalStatus
	waiters        int
}

type quotaRefreshJob struct {
	accountID accounts.AccountID
	done      chan struct{}
	snapshot  QuotaSnapshot
	err       error
	waiters   int
}

type coordinatorTerminalError struct {
	primary      error
	finalization error
}

func (err *coordinatorTerminalError) Error() string {
	return err.primary.Error()
}

func (err *coordinatorTerminalError) Unwrap() error {
	return err.primary
}

func preserveFinalizationFailure(primary, finalization error) error {
	if primary == nil || finalization == nil {
		return primary
	}
	return &coordinatorTerminalError{
		primary:      primary,
		finalization: finalization,
	}
}

type CatalogRefreshTerminalStatus uint8

const (
	CatalogRefreshTerminalInvalid CatalogRefreshTerminalStatus = iota
	CatalogRefreshTerminalSucceeded
	CatalogRefreshTerminalDefiniteFailure
	CatalogRefreshTerminalOutcomeUnknown
)

type CatalogRefreshResult struct {
	snapshot       CatalogSnapshot
	err            error
	terminalStatus CatalogRefreshTerminalStatus
}

func NewCatalogRefreshResult(
	status CatalogRefreshTerminalStatus,
	snapshot CatalogSnapshot,
	err error,
) (CatalogRefreshResult, error) {
	result := CatalogRefreshResult{
		snapshot:       snapshot,
		err:            err,
		terminalStatus: status,
	}
	if result.Validate() != nil {
		return CatalogRefreshResult{}, ErrCatalogCoordinatorInvalid
	}
	return result, nil
}

func (result CatalogRefreshResult) Snapshot() CatalogSnapshot { return result.snapshot }
func (result CatalogRefreshResult) Err() error                { return result.err }
func (result CatalogRefreshResult) TerminalStatus() CatalogRefreshTerminalStatus {
	return result.terminalStatus
}

func (result CatalogRefreshResult) Validate() error {
	switch result.terminalStatus {
	case CatalogRefreshTerminalSucceeded:
		if result.err != nil {
			return ErrCatalogCoordinatorInvalid
		}
	case CatalogRefreshTerminalDefiniteFailure,
		CatalogRefreshTerminalOutcomeUnknown:
		if result.err == nil {
			return ErrCatalogCoordinatorInvalid
		}
	default:
		return ErrCatalogCoordinatorInvalid
	}
	return nil
}

func catalogRefreshFailedResult(
	err error,
	status CatalogRefreshTerminalStatus,
) CatalogRefreshResult {
	if err == nil {
		err = ErrCatalogCoordinatorInvalid
	}
	if status != CatalogRefreshTerminalDefiniteFailure &&
		status != CatalogRefreshTerminalOutcomeUnknown {
		status = CatalogRefreshTerminalOutcomeUnknown
	}
	return CatalogRefreshResult{err: err, terminalStatus: status}
}

func catalogCommitProvablyRejected(err error) bool {
	return errors.Is(err, ErrCatalogPreconditionFailed)
}

type CatalogCoordinator struct {
	mu                 sync.Mutex
	catalogRepo        CatalogRepository
	quotaRepo          QuotaRepository
	credentialUse      CredentialUsePort
	registry           *ProviderRegistry
	options            CatalogCoordinatorOptions
	rootCtx            context.Context
	rootCancel         context.CancelFunc
	catalogJobs        map[accounts.AccountID]*catalogRefreshJob
	quotaJobs          map[accounts.AccountID]*quotaRefreshJob
	activeOwners       map[accounts.AccountID]int
	closed             bool
	shutdownDone       chan struct{}
	wg                 sync.WaitGroup
	entitlementRefresh map[accounts.AccountID]time.Time
}

func isNil(i interface{}) bool {
	if i == nil {
		return true
	}
	v := reflect.ValueOf(i)
	switch v.Kind() {
	case reflect.Chan, reflect.Func, reflect.Map, reflect.Pointer, reflect.UnsafePointer, reflect.Interface:
		return v.IsNil()
	default:
		return false
	}
}

func NewCatalogCoordinator(
	catalogRepo CatalogRepository,
	quotaRepo QuotaRepository,
	credentialUse CredentialUsePort,
	registry *ProviderRegistry,
	options CatalogCoordinatorOptions,
) (*CatalogCoordinator, error) {
	if isNil(catalogRepo) || isNil(quotaRepo) || isNil(credentialUse) || isNil(registry) {
		return nil, ErrCatalogCoordinatorInvalid
	}
	opts := options.normalize()
	rootCtx, rootCancel := context.WithCancel(context.Background())
	return &CatalogCoordinator{
		catalogRepo:        catalogRepo,
		quotaRepo:          quotaRepo,
		credentialUse:      credentialUse,
		registry:           registry,
		options:            opts,
		rootCtx:            rootCtx,
		rootCancel:         rootCancel,
		catalogJobs:        make(map[accounts.AccountID]*catalogRefreshJob),
		quotaJobs:          make(map[accounts.AccountID]*quotaRefreshJob),
		activeOwners:       make(map[accounts.AccountID]int),
		entitlementRefresh: make(map[accounts.AccountID]time.Time),
	}, nil
}

func (c *CatalogCoordinator) canAdmitJobLocked(accountID accounts.AccountID) bool {
	if len(c.catalogJobs)+len(c.quotaJobs) >= c.options.MaxTotalJobs {
		return false
	}
	if _, active := c.activeOwners[accountID]; !active && len(c.activeOwners) >= c.options.MaxActiveOwners {
		return false
	}
	return true
}

func (c *CatalogCoordinator) releaseActiveOwnerLocked(accountID accounts.AccountID) {
	count := c.activeOwners[accountID]
	if count <= 1 {
		delete(c.activeOwners, accountID)
		return
	}
	c.activeOwners[accountID] = count - 1
}

func (c *CatalogCoordinator) startCatalogJobLocked(
	accountID accounts.AccountID,
	initial CatalogSnapshot,
	waiters int,
) *catalogRefreshJob {
	job := &catalogRefreshJob{
		accountID: accountID,
		done:      make(chan struct{}),
		waiters:   waiters,
	}
	c.catalogJobs[accountID] = job
	c.activeOwners[accountID]++
	c.wg.Add(1)
	go c.runJob(job, initial)
	return job
}

func (c *CatalogCoordinator) startQuotaJobLocked(
	accountID accounts.AccountID,
	initial QuotaSnapshot,
	waiters int,
) *quotaRefreshJob {
	job := &quotaRefreshJob{
		accountID: accountID,
		done:      make(chan struct{}),
		waiters:   waiters,
	}
	c.quotaJobs[accountID] = job
	c.activeOwners[accountID]++
	c.wg.Add(1)
	go c.runQuotaJob(job, initial)
	return job
}

func (c *CatalogCoordinator) newJobContexts() (
	context.Context,
	context.CancelFunc,
	context.Context,
	context.CancelFunc,
) {
	jobDeadline := time.Now().Add(c.options.JobTimeout)
	jobCtx, jobCancel := context.WithDeadline(c.rootCtx, jobDeadline)
	primaryDeadline := jobDeadline.Add(-c.options.failureStaleFinalizationReserve)
	primaryCtx, primaryCancel := context.WithDeadline(jobCtx, primaryDeadline)
	return jobCtx, jobCancel, primaryCtx, primaryCancel
}

func recoverCoordinatorPanic(recovered any, useErr *error) bool {
	if recovered == nil {
		return false
	}
	if *useErr == nil {
		*useErr = ErrCatalogCoordinatorInvalid
	} else {
		*useErr = preserveFinalizationFailure(*useErr, ErrCatalogCoordinatorInvalid)
	}
	return true
}

func (c *CatalogCoordinator) RefreshAccountCatalog(
	ctx context.Context,
	accountID accounts.AccountID,
) (CatalogSnapshot, error) {
	result := c.RefreshAccountCatalogResult(ctx, accountID)
	return result.Snapshot(), result.Err()
}

func (c *CatalogCoordinator) RefreshAccountCatalogResult(
	ctx context.Context,
	accountID accounts.AccountID,
) CatalogRefreshResult {
	if c == nil || ctx == nil || accountID.Validate() != nil {
		return catalogRefreshFailedResult(
			ErrCatalogCoordinatorInvalid,
			CatalogRefreshTerminalDefiniteFailure,
		)
	}
	if err := ctx.Err(); err != nil {
		return catalogRefreshFailedResult(
			err,
			CatalogRefreshTerminalOutcomeUnknown,
		)
	}

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return catalogRefreshFailedResult(
			ErrCatalogCoordinatorClosed,
			CatalogRefreshTerminalDefiniteFailure,
		)
	}
	c.mu.Unlock()

	initialSnap, err := c.catalogRepo.Load(ctx)
	if err != nil {
		status := CatalogRefreshTerminalDefiniteFailure
		if ctx.Err() != nil {
			status = CatalogRefreshTerminalOutcomeUnknown
		}
		return catalogRefreshFailedResult(
			err,
			status,
		)
	}
	if err := ctx.Err(); err != nil {
		return catalogRefreshFailedResult(
			err,
			CatalogRefreshTerminalOutcomeUnknown,
		)
	}

	c.mu.Lock()
	if err := ctx.Err(); err != nil {
		c.mu.Unlock()
		return catalogRefreshFailedResult(
			err,
			CatalogRefreshTerminalOutcomeUnknown,
		)
	}
	if c.closed {
		c.mu.Unlock()
		return catalogRefreshFailedResult(
			ErrCatalogCoordinatorClosed,
			CatalogRefreshTerminalDefiniteFailure,
		)
	}

	if job, ok := c.catalogJobs[accountID]; ok {
		if job.waiters >= c.options.MaxWaitersPerJob {
			c.mu.Unlock()
			return catalogRefreshFailedResult(
				ErrCatalogCoordinatorCapacityExceeded,
				CatalogRefreshTerminalDefiniteFailure,
			)
		}
		job.waiters++
		c.mu.Unlock()

		return c.waitForCatalogJobResult(ctx, job)
	}

	if !c.canAdmitJobLocked(accountID) {
		c.mu.Unlock()
		return catalogRefreshFailedResult(
			ErrCatalogCoordinatorCapacityExceeded,
			CatalogRefreshTerminalDefiniteFailure,
		)
	}

	job := c.startCatalogJobLocked(accountID, initialSnap, 1)
	c.mu.Unlock()

	return c.waitForCatalogJobResult(ctx, job)
}

func (c *CatalogCoordinator) waitForCatalogJobResult(
	ctx context.Context,
	job *catalogRefreshJob,
) CatalogRefreshResult {
	defer func() {
		c.mu.Lock()
		job.waiters--
		c.mu.Unlock()
	}()

	select {
	case <-job.done:
		return catalogRefreshResultFromJob(job)
	case <-ctx.Done():
		select {
		case <-job.done:
			return catalogRefreshResultFromJob(job)
		default:
			return catalogRefreshFailedResult(
				ctx.Err(),
				CatalogRefreshTerminalOutcomeUnknown,
			)
		}
	}
}

func catalogRefreshResultFromJob(job *catalogRefreshJob) CatalogRefreshResult {
	if job.terminalStatus == CatalogRefreshTerminalSucceeded && job.err == nil {
		return CatalogRefreshResult{
			snapshot:       job.snapshot,
			terminalStatus: CatalogRefreshTerminalSucceeded,
		}
	}
	return catalogRefreshFailedResult(job.err, job.terminalStatus)
}

func (c *CatalogCoordinator) RefreshAccountQuota(
	ctx context.Context,
	accountID accounts.AccountID,
) (QuotaSnapshot, error) {
	if c == nil || ctx == nil || accountID.Validate() != nil {
		return QuotaSnapshot{}, ErrCatalogCoordinatorInvalid
	}
	if err := ctx.Err(); err != nil {
		return QuotaSnapshot{}, err
	}

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return QuotaSnapshot{}, ErrCatalogCoordinatorClosed
	}
	c.mu.Unlock()

	initialSnap, err := c.quotaRepo.Load(ctx)
	if err != nil {
		return QuotaSnapshot{}, err
	}
	if err := ctx.Err(); err != nil {
		return QuotaSnapshot{}, err
	}

	c.mu.Lock()
	if err := ctx.Err(); err != nil {
		c.mu.Unlock()
		return QuotaSnapshot{}, err
	}
	if c.closed {
		c.mu.Unlock()
		return QuotaSnapshot{}, ErrCatalogCoordinatorClosed
	}

	if job, ok := c.quotaJobs[accountID]; ok {
		if job.waiters >= c.options.MaxWaitersPerJob {
			c.mu.Unlock()
			return QuotaSnapshot{}, ErrCatalogCoordinatorCapacityExceeded
		}
		job.waiters++
		c.mu.Unlock()

		return c.waitForQuotaJob(ctx, job)
	}

	if !c.canAdmitJobLocked(accountID) {
		c.mu.Unlock()
		return QuotaSnapshot{}, ErrCatalogCoordinatorCapacityExceeded
	}

	job := c.startQuotaJobLocked(accountID, initialSnap, 1)
	c.mu.Unlock()

	return c.waitForQuotaJob(ctx, job)
}

func (c *CatalogCoordinator) waitForQuotaJob(
	ctx context.Context,
	job *quotaRefreshJob,
) (QuotaSnapshot, error) {
	defer func() {
		c.mu.Lock()
		job.waiters--
		c.mu.Unlock()
	}()

	select {
	case <-job.done:
		return job.snapshot, job.err
	case <-ctx.Done():
		select {
		case <-job.done:
			return job.snapshot, job.err
		default:
			return QuotaSnapshot{}, ctx.Err()
		}
	}
}

func (c *CatalogCoordinator) runJob(job *catalogRefreshJob, initialSnap CatalogSnapshot) {
	startedAt := time.Now()
	var useErr error
	terminalStatus := CatalogRefreshTerminalDefiniteFailure
	commitOutcomeUnknown := false
	commitInFlight := false
	var observedOwner corecatalog.Owner
	var ownerObserved bool
	defer func() {
		panicked := recoverCoordinatorPanic(recover(), &useErr)
		if panicked && commitInFlight {
			commitOutcomeUnknown = true
		}
		if terminalStatus != CatalogRefreshTerminalSucceeded {
			if useErr == nil {
				useErr = ErrCatalogCoordinatorInvalid
			}
			if commitOutcomeUnknown {
				terminalStatus = CatalogRefreshTerminalOutcomeUnknown
			} else {
				terminalStatus = CatalogRefreshTerminalDefiniteFailure
			}
		}
		durationMS := time.Since(startedAt).Milliseconds()
		rootActive := c.rootCtx.Err() == nil
		c.mu.Lock()
		delete(c.catalogJobs, job.accountID)
		c.releaseActiveOwnerLocked(job.accountID)
		job.err = useErr
		job.terminalStatus = terminalStatus
		close(job.done)
		c.mu.Unlock()
		if panicked {
			c.options.Logger.Error(
				"catalog_refresh_job_panic",
				slog.String("component", "catalog_coordinator"),
				slog.Bool("commit_in_flight", commitInFlight),
				slog.Int64("duration_ms", durationMS),
			)
		} else if terminalStatus != CatalogRefreshTerminalSucceeded &&
			!errors.Is(useErr, context.Canceled) && rootActive {
			attrs := make([]any, 0, 4)
			attrs = append(attrs, slog.String("component", "catalog_coordinator"))
			if ownerObserved && observedOwner.ProviderID().Validate() == nil {
				attrs = append(attrs, slog.String("provider", observedOwner.ProviderID().String()))
			}
			attrs = append(
				attrs,
				slog.String("reason", catalogRefreshFailureReason(useErr)),
				slog.Int64("duration_ms", durationMS),
			)
			c.options.Logger.Warn("catalog_refresh_failed", attrs...)
		}
		c.wg.Done()
	}()

	jobCtx, jobCancel, primaryCtx, primaryCancel := c.newJobContexts()
	defer jobCancel()
	defer primaryCancel()

	var committedSnap CatalogSnapshot
	var commitSuccess bool
	var observedSemanticRevision ModelCatalogSemanticRevision
	var semanticRevisionObserved bool
	var discoveryFailed bool

	useErr = c.credentialUse.UseCredential(primaryCtx, job.accountID, func(ctx context.Context, account accounts.Account, credGen accounts.Generation, accessToken []byte) error {
		owner, ownerErr := corecatalog.NewOwner(account.ProviderID, account.ID, account.Kind, account.ScopeKey)
		if ownerErr != nil {
			return ownerErr
		}
		observedOwner = owner
		ownerObserved = true

		modelSource, semanticRevision, resolveErr := c.registry.ResolveModelCatalog(account.ProviderID, account.Kind)
		if resolveErr != nil {
			return resolveErr
		}
		observedSemanticRevision = semanticRevision
		semanticRevisionObserved = true

		servingVariants, discoverErr := modelSource.Discover(ctx, account, accessToken)
		if discoverErr != nil {
			discoveryFailed = true
			return discoverErr
		}

		now := c.options.Clock().UTC()
		ts, tsErr := accounts.ParseTimestamp(now.Format(time.RFC3339Nano))
		if tsErr != nil {
			return tsErr
		}

		newSnap, snapErr := corecatalog.NewSnapshot(observedOwner, credGen, ts, models.FreshnessFresh, servingVariants)
		if snapErr != nil {
			return snapErr
		}

		transition, transitionErr := NewCatalogAuthoritativeDiscoveryTransition(semanticRevision)
		if transitionErr != nil {
			return transitionErr
		}
		commitRequest := CatalogCommitRequest{
			ExpectedRevision:   initialSnap.Revision,
			Snapshot:           newSnap,
			OwnerPreconditions: buildPreconditions(initialSnap, observedOwner),
			Provenance:         transition,
		}
		commitSnapshot, commitErr := c.commitCatalogWithRevisionRetry(
			ctx,
			initialSnap,
			commitRequest,
			&commitInFlight,
		)
		if commitErr != nil {
			if !catalogCommitProvablyRejected(commitErr) {
				commitOutcomeUnknown = true
			}
			return commitErr
		}
		committedSnap = commitSnapshot
		commitSuccess = true
		return nil
	})

	if useErr == nil && commitSuccess {
		job.snapshot = committedSnap
		job.err = nil
		terminalStatus = CatalogRefreshTerminalSucceeded
		return
	}

	if ownerObserved && semanticRevisionObserved && discoveryFailed {
		finalizationCtx, finalizationCancel := context.WithTimeout(
			jobCtx,
			c.options.failureStaleFinalizationReserve,
		)
		finalizationCommitInvoked, finalizationErr := c.attemptFailureStaleCommit(
			finalizationCtx,
			initialSnap,
			observedOwner,
			observedSemanticRevision,
			&commitInFlight,
		)
		finalizationCancel()
		if finalizationCommitInvoked && finalizationErr != nil &&
			!catalogCommitProvablyRejected(finalizationErr) {
			commitOutcomeUnknown = true
		}
		useErr = preserveFinalizationFailure(useErr, finalizationErr)
	}

	job.snapshot = CatalogSnapshot{}
}

func cloneCatalog(cat *corecatalog.Catalog) *corecatalog.Catalog {
	if cat == nil {
		return corecatalog.NewCatalog()
	}
	next := corecatalog.NewCatalog()
	for _, snap := range cat.Snapshots() {
		_ = next.Put(snap)
	}
	return next
}

func (c *CatalogCoordinator) ScheduleStartupRefresh(
	ctx context.Context,
	now time.Time,
) ([]accounts.AccountID, error) {
	if c == nil || ctx == nil {
		return nil, ErrCatalogCoordinatorInvalid
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, ErrCatalogCoordinatorClosed
	}
	c.mu.Unlock()

	catalogSnap, err := c.catalogRepo.Load(ctx)
	if err != nil {
		return nil, err
	}
	if catalogSnap.Catalog == nil {
		return nil, nil
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.closed {
		return nil, ErrCatalogCoordinatorClosed
	}

	var scheduled []accounts.AccountID
	capacityExceeded := false
	resolvedRevisions := make(map[accounts.ProviderID]ModelCatalogSemanticRevision)
	unavailableRevisions := make(map[accounts.ProviderID]struct{})
	for _, snap := range catalogSnap.Catalog.Snapshots() {
		if !IsSnapshotStaleForRefresh(snap, now) &&
			!c.startupSemanticRevisionChanged(
				catalogSnap.Provenance,
				snap,
				resolvedRevisions,
				unavailableRevisions,
			) {
			continue
		}
		accID := snap.Owner().AccountID()

		if _, exists := c.catalogJobs[accID]; exists {
			scheduled = append(scheduled, accID)
			continue
		}

		if !c.canAdmitJobLocked(accID) {
			capacityExceeded = true
			continue
		}

		c.startCatalogJobLocked(accID, catalogSnap, 0)

		scheduled = append(scheduled, accID)
	}
	if capacityExceeded {
		return scheduled, ErrCatalogCoordinatorCapacityExceeded
	}
	return scheduled, nil
}

// startupSemanticRevisionChanged reports whether one owner snapshot's matching
// provenance binding predates the provider's current catalog semantic revision.
// A missing or mismatched binding is not a refresh trigger: semantic
// eligibility already excludes that owner and this planner does not invent
// repair work. Unresolvable provider facts are skipped so a corrupt catalog
// cannot turn a previously tolerant startup into a composition failure.
func (c *CatalogCoordinator) startupSemanticRevisionChanged(
	provenance CatalogProvenance,
	snapshot corecatalog.Snapshot,
	resolved map[accounts.ProviderID]ModelCatalogSemanticRevision,
	unavailable map[accounts.ProviderID]struct{},
) bool {
	owner := snapshot.Owner()
	if _, found := provenance.Binding(owner); !found {
		return false
	}
	providerID := owner.ProviderID()
	if _, failed := unavailable[providerID]; failed {
		return false
	}
	current, known := resolved[providerID]
	if !known {
		value, err := c.registry.ResolveModelCatalogSemanticRevision(providerID)
		if err != nil {
			unavailable[providerID] = struct{}{}
			return false
		}
		current = value
		resolved[providerID] = current
	}
	return CatalogSnapshotSemanticRevisionOutdated(provenance, snapshot, current)
}

func (c *CatalogCoordinator) attemptFailureStaleCommit(
	ctx context.Context,
	initialSnap CatalogSnapshot,
	owner corecatalog.Owner,
	currentSemanticRevision ModelCatalogSemanticRevision,
	commitInFlight *bool,
) (bool, error) {
	if initialSnap.Catalog == nil ||
		initialSnap.Provenance.Status() != CatalogProvenanceDocumentValid {
		return false, nil
	}
	_, found, err := initialSnap.Catalog.Get(owner)
	if err != nil {
		return false, err
	}
	if !found {
		return false, nil
	}
	binding, found := initialSnap.Provenance.Binding(owner)
	if !found || binding.SemanticRevision() != currentSemanticRevision {
		return false, nil
	}
	transition, err := NewCatalogFailureStaleCarryTransition(currentSemanticRevision)
	if err != nil {
		return false, err
	}
	catCopy := cloneCatalog(initialSnap.Catalog)
	if err := catCopy.MarkStale(owner); err != nil {
		return false, err
	}
	staleSnap, found, err := catCopy.Get(owner)
	if err != nil {
		return false, err
	}
	if !found {
		return false, ErrCatalogCoordinatorInvalid
	}
	commitRequest := CatalogCommitRequest{
		ExpectedRevision:   initialSnap.Revision,
		Snapshot:           staleSnap,
		OwnerPreconditions: buildPreconditions(initialSnap, owner),
		Provenance:         transition,
	}
	_, err = c.commitCatalogWithRevisionRetry(
		ctx,
		initialSnap,
		commitRequest,
		commitInFlight,
	)
	return true, err
}

// commitCatalogWithRevisionRetry commits one prepared catalog change. The
// prepared request content is built once from the initial snapshot; a stale
// document revision caused by a concurrent commit is retried with only the
// expected revision updated, and only while the reloaded revision advanced and
// the target owner's state is unchanged. Discovery is never repeated.
func (c *CatalogCoordinator) commitCatalogWithRevisionRetry(
	ctx context.Context,
	initial CatalogSnapshot,
	request CatalogCommitRequest,
	commitInFlight *bool,
) (CatalogSnapshot, error) {
	baseRevision := initial.Revision
	maxAttempts := c.options.MaxActiveOwners + 1
	for attempt := 0; attempt < maxAttempts; attempt++ {
		request.ExpectedRevision = baseRevision
		*commitInFlight = true
		result, err := c.catalogRepo.Commit(ctx, request)
		*commitInFlight = false
		if err == nil {
			return result.CatalogSnapshot, nil
		}
		if !errors.Is(err, ErrCatalogStaleRevision) {
			return CatalogSnapshot{}, err
		}
		reloaded, loadErr := c.catalogRepo.Load(ctx)
		if loadErr != nil {
			return CatalogSnapshot{}, loadErr
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return CatalogSnapshot{}, ctxErr
		}
		if reloaded.Revision <= baseRevision {
			return CatalogSnapshot{}, err
		}
		if !catalogOwnerUnchanged(initial, reloaded, request.Snapshot.Owner()) {
			return CatalogSnapshot{}, err
		}
		baseRevision = reloaded.Revision
	}
	return CatalogSnapshot{}, ErrCatalogStaleRevision
}

func catalogOwnerUnchanged(before, after CatalogSnapshot, owner corecatalog.Owner) bool {
	beforeSnapshot, beforeFound := catalogOwnerSnapshot(before, owner)
	afterSnapshot, afterFound := catalogOwnerSnapshot(after, owner)
	if beforeFound != afterFound {
		return false
	}
	if beforeFound && (beforeSnapshot.CredentialGeneration() != afterSnapshot.CredentialGeneration() ||
		beforeSnapshot.FetchedAt() != afterSnapshot.FetchedAt() ||
		beforeSnapshot.Freshness() != afterSnapshot.Freshness() ||
		!beforeSnapshot.Variants().Equal(afterSnapshot.Variants())) {
		return false
	}
	beforeBinding, beforeBound := before.Provenance.Binding(owner)
	afterBinding, afterBound := after.Provenance.Binding(owner)
	if beforeBound != afterBound {
		return false
	}
	return !beforeBound || beforeBinding.Equal(afterBinding)
}

func catalogOwnerSnapshot(snapshot CatalogSnapshot, owner corecatalog.Owner) (corecatalog.Snapshot, bool) {
	if snapshot.Catalog == nil {
		return corecatalog.Snapshot{}, false
	}
	value, found, err := snapshot.Catalog.Get(owner)
	if err != nil {
		return corecatalog.Snapshot{}, false
	}
	return value, found
}

func buildPreconditions(
	initialSnap CatalogSnapshot,
	owner corecatalog.Owner,
) []CatalogOwnerPrecondition {
	preconditions := []CatalogOwnerPrecondition{}
	if initialSnap.Catalog != nil {
		if existingSnap, found, _ := initialSnap.Catalog.Get(owner); found {
			gen := existingSnap.CredentialGeneration()
			preconditions = append(preconditions, CatalogOwnerPrecondition{
				Owner:              owner,
				ExpectedPresence:   true,
				ExpectedGeneration: &gen,
			})
			return preconditions
		}
	}
	preconditions = append(preconditions, CatalogOwnerPrecondition{
		Owner:              owner,
		ExpectedPresence:   false,
		ExpectedGeneration: nil,
	})
	return preconditions
}

func (c *CatalogCoordinator) runQuotaJob(job *quotaRefreshJob, initialSnap QuotaSnapshot) {
	startedAt := time.Now()
	var useErr error
	var commitSuccess bool
	var observedProvider accounts.ProviderID
	var ownerObserved bool
	defer func() {
		panicked := recoverCoordinatorPanic(recover(), &useErr)
		durationMS := time.Since(startedAt).Milliseconds()
		rootActive := c.rootCtx.Err() == nil
		c.mu.Lock()
		delete(c.quotaJobs, job.accountID)
		c.releaseActiveOwnerLocked(job.accountID)
		job.err = useErr
		close(job.done)
		c.mu.Unlock()
		if panicked {
			c.options.Logger.Error(
				"quota_refresh_job_panic",
				slog.String("component", "catalog_coordinator"),
				slog.Int64("duration_ms", durationMS),
			)
		} else if (useErr != nil || !commitSuccess) &&
			!errors.Is(useErr, context.Canceled) && rootActive {
			attrs := make([]any, 0, 4)
			attrs = append(attrs, slog.String("component", "catalog_coordinator"))
			if ownerObserved && observedProvider.Validate() == nil {
				attrs = append(attrs, slog.String("provider", observedProvider.String()))
			}
			attrs = append(
				attrs,
				slog.String("reason", quotaRefreshFailureReason(useErr)),
				slog.Int64("duration_ms", durationMS),
			)
			c.options.Logger.Warn("quota_refresh_failed", attrs...)
		}
		c.wg.Done()
	}()

	jobCtx, jobCancel, primaryCtx, primaryCancel := c.newJobContexts()
	defer jobCancel()
	defer primaryCancel()

	var committedSnap QuotaSnapshot
	var observedAccount accounts.AccountID
	var fetchFailed bool

	useErr = c.credentialUse.UseCredential(primaryCtx, job.accountID, func(ctx context.Context, account accounts.Account, _ accounts.Generation, accessToken []byte) error {
		if account.ManualInactive || account.AuthenticationState != accounts.AuthenticationReady ||
			account.SetupState != accounts.SetupReady || account.SetupReason != "" {
			return ErrQuotaUnavailable
		}

		observedProvider = account.ProviderID
		observedAccount = account.ID
		ownerObserved = true

		quotaReader, resolveErr := c.registry.ResolveQuotaReader(account.ProviderID, account.Kind)
		if resolveErr != nil {
			return resolveErr
		}

		env, readErr := quotaReader.ReadQuota(ctx, account, accessToken)
		if readErr != nil {
			fetchFailed = true
			return readErr
		}

		preconditions := buildQuotaPreconditions(initialSnap, observedProvider, observedAccount)

		commitReq := QuotaCommitRequest{
			ExpectedRevision:   initialSnap.Revision,
			Envelope:           env,
			OwnerPreconditions: preconditions,
		}

		commitSnapshot, commitErr := c.commitQuotaWithRevisionRetry(ctx, initialSnap, commitReq)
		if commitErr != nil {
			return commitErr
		}
		committedSnap = commitSnapshot
		commitSuccess = true
		return nil
	})

	if useErr == nil && commitSuccess {
		job.snapshot = committedSnap
		job.err = nil
		return
	}

	// A successful fetch followed by a commit failure is not a stale trigger;
	// otherwise the live reserve could turn a primary CAS loss into durable stale state.
	if ownerObserved && fetchFailed {
		finalizationCtx, finalizationCancel := context.WithTimeout(
			jobCtx,
			c.options.failureStaleFinalizationReserve,
		)
		finalizationErr := c.attemptQuotaFailureStaleCommit(
			finalizationCtx,
			initialSnap,
			observedProvider,
			observedAccount,
		)
		finalizationCancel()
		useErr = preserveFinalizationFailure(useErr, finalizationErr)
	}

	job.snapshot = QuotaSnapshot{}
}

func (c *CatalogCoordinator) ScheduleStartupQuotaRefresh(
	ctx context.Context,
	now time.Time,
) ([]accounts.AccountID, error) {
	if c == nil || ctx == nil {
		return nil, ErrCatalogCoordinatorInvalid
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, ErrCatalogCoordinatorClosed
	}
	c.mu.Unlock()

	quotaSnap, err := c.quotaRepo.Load(ctx)
	if err != nil {
		return nil, err
	}
	if len(quotaSnap.Owners) == 0 {
		return nil, nil
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.closed {
		return nil, ErrCatalogCoordinatorClosed
	}

	var scheduled []accounts.AccountID
	capacityExceeded := false
	for _, env := range quotaSnap.Owners {
		if IsQuotaEnvelopeStaleForRefresh(env, now) {
			accID := env.AccountID

			if _, exists := c.quotaJobs[accID]; exists {
				scheduled = append(scheduled, accID)
				continue
			}

			if !c.canAdmitJobLocked(accID) {
				capacityExceeded = true
				continue
			}

			c.startQuotaJobLocked(accID, quotaSnap, 0)

			scheduled = append(scheduled, accID)
		}
	}
	if capacityExceeded {
		return scheduled, ErrCatalogCoordinatorCapacityExceeded
	}
	return scheduled, nil
}

func (c *CatalogCoordinator) attemptQuotaFailureStaleCommit(
	ctx context.Context,
	initialSnap QuotaSnapshot,
	providerID accounts.ProviderID,
	accountID accounts.AccountID,
) error {
	if len(initialSnap.Owners) == 0 {
		return nil
	}
	existingEnv, found := findQuotaOwnerEnvelope(initialSnap.Owners, providerID, accountID)
	if !found {
		return nil
	}
	staleEnv := existingEnv
	staleEnv.Freshness = models.FreshnessStale

	preconditions := buildQuotaPreconditions(initialSnap, providerID, accountID)

	commitReq := QuotaCommitRequest{
		ExpectedRevision:   initialSnap.Revision,
		Envelope:           staleEnv,
		OwnerPreconditions: preconditions,
	}

	_, err := c.commitQuotaWithRevisionRetry(ctx, initialSnap, commitReq)
	return err
}

// commitQuotaWithRevisionRetry commits one prepared quota change. The prepared
// request content is built once from the initial snapshot; a stale document
// revision caused by a concurrent commit is retried with only the expected
// revision updated, and only while the reloaded revision advanced and the
// target owner's envelope is unchanged. Quota reads are never repeated.
func (c *CatalogCoordinator) commitQuotaWithRevisionRetry(
	ctx context.Context,
	initial QuotaSnapshot,
	request QuotaCommitRequest,
) (QuotaSnapshot, error) {
	baseRevision := initial.Revision
	maxAttempts := c.options.MaxActiveOwners + 1
	for attempt := 0; attempt < maxAttempts; attempt++ {
		request.ExpectedRevision = baseRevision
		result, err := c.quotaRepo.Commit(ctx, request)
		if err == nil {
			return result.QuotaSnapshot, nil
		}
		if !errors.Is(err, ErrQuotaStaleRevision) {
			return QuotaSnapshot{}, err
		}
		reloaded, loadErr := c.quotaRepo.Load(ctx)
		if loadErr != nil {
			return QuotaSnapshot{}, loadErr
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return QuotaSnapshot{}, ctxErr
		}
		if reloaded.Revision <= baseRevision {
			return QuotaSnapshot{}, err
		}
		if !quotaOwnerUnchanged(initial, reloaded, request.Envelope.ProviderID, request.Envelope.AccountID) {
			return QuotaSnapshot{}, err
		}
		baseRevision = reloaded.Revision
	}
	return QuotaSnapshot{}, ErrQuotaStaleRevision
}

func quotaOwnerUnchanged(
	before, after QuotaSnapshot,
	providerID accounts.ProviderID,
	accountID accounts.AccountID,
) bool {
	beforeEnv, beforeFound := findQuotaOwnerEnvelope(before.Owners, providerID, accountID)
	afterEnv, afterFound := findQuotaOwnerEnvelope(after.Owners, providerID, accountID)
	if beforeFound != afterFound {
		return false
	}
	if !beforeFound {
		return true
	}
	return beforeEnv.CredentialGeneration == afterEnv.CredentialGeneration &&
		beforeEnv.CapturedAt == afterEnv.CapturedAt &&
		beforeEnv.Freshness == afterEnv.Freshness &&
		quotaBucketsEqual(beforeEnv.Buckets, afterEnv.Buckets)
}

func quotaBucketsEqual(before, after []QuotaBucketRow) bool {
	if len(before) != len(after) {
		return false
	}
	for i := range before {
		if !quotaBucketRowEqual(before[i], after[i]) {
			return false
		}
	}
	return true
}

func quotaBucketRowEqual(before, after QuotaBucketRow) bool {
	return before.BucketID == after.BucketID &&
		equalOptional(before.Window, after.Window) &&
		equalOptional(before.GroupLabel, after.GroupLabel) &&
		equalOptional(before.GroupOrdinal, after.GroupOrdinal) &&
		equalOptional(before.BucketLabel, after.BucketLabel) &&
		equalOptional(before.RemainingMicros, after.RemainingMicros) &&
		equalOptional(before.ResetAt, after.ResetAt)
}

func equalOptional[T comparable](left, right *T) bool {
	if (left == nil) != (right == nil) {
		return false
	}
	return left == nil || *left == *right
}

func findQuotaOwnerEnvelope(owners []QuotaOwnerEnvelope, pID accounts.ProviderID, aID accounts.AccountID) (QuotaOwnerEnvelope, bool) {
	for _, env := range owners {
		if env.ProviderID == pID && env.AccountID == aID {
			return env, true
		}
	}
	return QuotaOwnerEnvelope{}, false
}

func buildQuotaPreconditions(
	initialSnap QuotaSnapshot,
	providerID accounts.ProviderID,
	accountID accounts.AccountID,
) []QuotaOwnerPrecondition {
	preconditions := []QuotaOwnerPrecondition{}
	if existingEnv, found := findQuotaOwnerEnvelope(initialSnap.Owners, providerID, accountID); found {
		gen := existingEnv.CredentialGeneration
		preconditions = append(preconditions, QuotaOwnerPrecondition{
			ProviderID:         providerID,
			AccountID:          accountID,
			ExpectedPresence:   true,
			ExpectedGeneration: &gen,
		})
		return preconditions
	}
	preconditions = append(preconditions, QuotaOwnerPrecondition{
		ProviderID:         providerID,
		AccountID:          accountID,
		ExpectedPresence:   false,
		ExpectedGeneration: nil,
	})
	return preconditions
}

func (c *CatalogCoordinator) Shutdown(ctx context.Context) error {
	if c == nil {
		return nil
	}
	if ctx == nil {
		return ErrCatalogCoordinatorInvalid
	}
	c.mu.Lock()
	if !c.closed {
		c.closed = true
		c.rootCancel()
		done := make(chan struct{})
		c.shutdownDone = done
		go func() {
			c.wg.Wait()
			close(done)
		}()
	}
	done := c.shutdownDone
	c.mu.Unlock()

	select {
	case <-done:
		return nil
	default:
	}

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		select {
		case <-done:
			return nil
		default:
			return ctx.Err()
		}
	}
}

func catalogRefreshFailureReason(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline_exceeded"
	case errors.Is(err, ErrCatalogCoordinatorInvalid):
		return "catalog_coordinator_invalid"
	case isLifecycleClassification(err, ProviderLifecycleClientUpdateRequired):
		return "client_update_required"
	case isLifecycleClassification(err, ProviderLifecycleCompatibilityUpdateRequired):
		return "compatibility_update_required"
	default:
		return "catalog_refresh_failed"
	}
}

func quotaRefreshFailureReason(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline_exceeded"
	case errors.Is(err, ErrQuotaUnavailable):
		return "quota_unavailable"
	case isLifecycleClassification(err, ProviderLifecycleClientUpdateRequired):
		return "client_update_required"
	case isLifecycleClassification(err, ProviderLifecycleCompatibilityUpdateRequired):
		return "compatibility_update_required"
	default:
		return "quota_refresh_failed"
	}
}
