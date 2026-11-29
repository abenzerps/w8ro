package main

import (
	"context"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	corecatalog "github.com/abenzerps/w8ro/internal/core/catalog"
	"github.com/abenzerps/w8ro/internal/providers"
)

type clientPresentationSource = providers.ClientPresentationSource

const gatewayClientPresentationInterval = time.Hour

type gatewayClientPresentationWait func(context.Context, time.Duration, <-chan struct{}, func(context.Context)) bool

type gatewayCompatibilityRecheck struct {
	mu              sync.Mutex
	now             func() time.Time
	until           time.Time
	untilByProvider map[accounts.ProviderID]time.Time
	pendingAll      bool
	pending         map[accounts.ProviderID]struct{}
	wake            chan struct{}
}

func (recheck *gatewayCompatibilityRecheck) notify() {
	if recheck == nil || recheck.now == nil {
		return
	}
	now := recheck.now().Round(0).UTC()
	recheck.mu.Lock()
	defer recheck.mu.Unlock()
	if now.IsZero() || (!recheck.until.IsZero() && now.Before(recheck.until)) {
		return
	}
	recheck.until = now.Add(time.Hour)
	recheck.pendingAll = true
	select {
	case recheck.wake <- struct{}{}:
	default:
	}
}

func (recheck *gatewayCompatibilityRecheck) notifyProvider(providerID accounts.ProviderID) {
	if recheck == nil || recheck.now == nil || providerID.Validate() != nil {
		return
	}
	now := recheck.now().Round(0).UTC()
	recheck.mu.Lock()
	defer recheck.mu.Unlock()
	if now.IsZero() {
		return
	}
	if until, exists := recheck.untilByProvider[providerID]; exists && !until.IsZero() && now.Before(until) {
		return
	}
	if recheck.untilByProvider == nil {
		recheck.untilByProvider = make(map[accounts.ProviderID]time.Time)
	}
	recheck.untilByProvider[providerID] = now.Add(time.Hour)
	if recheck.pending == nil {
		recheck.pending = make(map[accounts.ProviderID]struct{})
	}
	recheck.pending[providerID] = struct{}{}
	select {
	case recheck.wake <- struct{}{}:
	default:
	}
}

// consumeTargets atomically drains the pending provider set under the mutex so
// concurrent notifications arriving during Update are preserved for the next wake.
func (recheck *gatewayCompatibilityRecheck) consumeTargets() (bool, map[accounts.ProviderID]struct{}) {
	if recheck == nil {
		return true, nil
	}
	recheck.mu.Lock()
	defer recheck.mu.Unlock()
	all := recheck.pendingAll
	recheck.pendingAll = false
	targets := recheck.pending
	recheck.pending = nil
	if !all && len(targets) == 0 {
		return false, nil
	}
	return all, targets
}

type gatewayPresentationAccountKey struct {
	providerID accounts.ProviderID
	accountID  accounts.AccountID
}

type gatewayPresentationCompletion struct {
	generation     accounts.Generation
	catalog, quota bool
}

type gatewayProviderPresentationState struct {
	descriptor         app.ProviderDescriptor
	semanticRevision   app.ModelCatalogSemanticRevision
	update             func(context.Context) (uint64, bool)
	pendingRevision    uint64
	reconciledRevision uint64
	completed          map[accounts.AccountID]gatewayPresentationCompletion
}

type gatewayClientPresentationLifecycle struct {
	providers           []gatewayProviderPresentationState
	loadState           func(context.Context) (app.StateSnapshot, error)
	refreshCatalog      func(context.Context, accounts.AccountID) error
	refreshQuota        func(context.Context, accounts.AccountID) error
	loadCatalog         func(context.Context) (app.CatalogSnapshot, error)
	loadQuota           func(context.Context) (app.QuotaSnapshot, error)
	quotaFallbackActive func() bool
	syncModelLists      func(context.Context)
	modelListMu         sync.RWMutex
	modelListResults    map[string]app.PlatformModelSyncStatus
	now                 func() time.Time
	wait                gatewayClientPresentationWait
	recheck             *gatewayCompatibilityRecheck
	rechecks            <-chan struct{}
	logger              *slog.Logger

	lifecycleMu sync.Mutex
	started     bool
	stopped     bool
	cancel      context.CancelFunc
	done        chan struct{}
}

func newGatewayClientPresentationLifecycle(
	assemblies []providers.Assembly,
	state app.StateRepository,
	coordinator *app.CatalogCoordinator,
	catalog app.CatalogRepository,
	quota app.QuotaRepository,
	now func() time.Time,
	wait gatewayClientPresentationWait,
	logger *slog.Logger,
) (*gatewayClientPresentationLifecycle, bool) {
	if state == nil || coordinator == nil || catalog == nil || quota == nil || now == nil {
		return nil, false
	}
	providerStates := make([]gatewayProviderPresentationState, 0, len(assemblies))
	seen := make(map[accounts.ProviderID]struct{}, len(assemblies))
	for _, assembly := range assemblies {
		descriptor := assembly.Registration.Descriptor
		if descriptor.ProviderID.Validate() != nil {
			return nil, false
		}
		if _, duplicate := seen[descriptor.ProviderID]; duplicate {
			return nil, false
		}
		seen[descriptor.ProviderID] = struct{}{}
		semanticRevision := assembly.Registration.ModelCatalogSemanticRevision
		if (assembly.Registration.ModelSource != nil || semanticRevision.String() != "") &&
			semanticRevision.Validate() != nil {
			return nil, false
		}
		entry := gatewayProviderPresentationState{
			descriptor:       descriptor,
			semanticRevision: semanticRevision,
		}
		if assembly.ClientPresentation != nil {
			entry.update = assembly.ClientPresentation.Update
			if revision, ok := assembly.ClientPresentation.InitialRevision(); ok {
				entry.pendingRevision = revision
			}
		}
		providerStates = append(providerStates, entry)
	}
	sort.Slice(providerStates, func(i, j int) bool {
		return providerStates[i].descriptor.ProviderID.String() < providerStates[j].descriptor.ProviderID.String()
	})
	if wait == nil {
		wait = waitGatewayClientPresentationInterval
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	lifecycle := &gatewayClientPresentationLifecycle{
		providers: providerStates,
		loadState: state.Load,
		refreshCatalog: func(ctx context.Context, accountID accounts.AccountID) error {
			_, err := coordinator.RefreshAccountCatalog(ctx, accountID)
			return err
		},
		refreshQuota: func(ctx context.Context, accountID accounts.AccountID) error {
			_, err := coordinator.RefreshAccountQuota(ctx, accountID)
			return err
		},
		loadCatalog: catalog.Load,
		loadQuota:   quota.Load,
		now:         now,
		wait:        wait,
		logger:      logger,
	}
	return lifecycle, true
}

func (lifecycle *gatewayClientPresentationLifecycle) providerIndex() (map[accounts.ProviderID]*gatewayProviderPresentationState, bool) {
	index := make(map[accounts.ProviderID]*gatewayProviderPresentationState, len(lifecycle.providers))
	for i := range lifecycle.providers {
		provider := &lifecycle.providers[i]
		if provider.descriptor.ProviderID.Validate() != nil {
			return nil, false
		}
		if _, duplicate := index[provider.descriptor.ProviderID]; duplicate {
			return nil, false
		}
		index[provider.descriptor.ProviderID] = provider
	}
	return index, true
}

func (lifecycle *gatewayClientPresentationLifecycle) start(parent context.Context) bool {
	// A valid lifecycle also owns an already-canceled parent's shutdown. Start
	// its child normally so Serve uses the same stop/join path at this boundary.
	if lifecycle == nil || parent == nil ||
		lifecycle.loadState == nil ||
		lifecycle.refreshCatalog == nil || lifecycle.refreshQuota == nil ||
		lifecycle.loadCatalog == nil || lifecycle.loadQuota == nil ||
		lifecycle.now == nil || lifecycle.wait == nil || lifecycle.logger == nil {
		return false
	}
	if _, ok := lifecycle.providerIndex(); !ok {
		return false
	}
	lifecycle.lifecycleMu.Lock()
	defer lifecycle.lifecycleMu.Unlock()
	if lifecycle.started || lifecycle.stopped {
		return false
	}
	ctx, cancel := context.WithCancel(parent)
	lifecycle.started = true
	lifecycle.cancel = cancel
	lifecycle.done = make(chan struct{})
	go lifecycle.run(ctx, lifecycle.done)
	return true
}

func (lifecycle *gatewayClientPresentationLifecycle) run(
	ctx context.Context,
	done chan<- struct{},
) {
	defer func() {
		panicked := recover() != nil
		close(done)
		if panicked {
			lifecycle.logger.Error(
				"gateway_presentation_panic",
				slog.String("component", "client_presentation"),
			)
		}
	}()
	for {
		lifecycle.cycle(ctx)
		if !lifecycle.wait(ctx, gatewayClientPresentationInterval, lifecycle.rechecks, lifecycle.recheckCompatibility) {
			return
		}
	}
}

// recheckCompatibility runs on the existing lifecycle owner. Rejections do not
// repeat discovery unless a newer presentation was actually applied.
func (lifecycle *gatewayClientPresentationLifecycle) recheckCompatibility(ctx context.Context) {
	if lifecycle == nil || ctx == nil || ctx.Err() != nil {
		return
	}
	all, targets := lifecycle.recheck.consumeTargets()
	if !all && len(targets) == 0 {
		return
	}
	appliedProviders := make(map[accounts.ProviderID]struct{})
	for index := range lifecycle.providers {
		if ctx.Err() != nil {
			return
		}
		provider := &lifecycle.providers[index]
		if provider.update == nil {
			continue
		}
		if !all {
			if _, targeted := targets[provider.descriptor.ProviderID]; !targeted {
				continue
			}
		}
		if revision, applied := provider.update(ctx); applied && revision > provider.pendingRevision && revision > provider.reconciledRevision {
			provider.pendingRevision = revision
			provider.completed = nil
			appliedProviders[provider.descriptor.ProviderID] = struct{}{}
		}
	}
	if len(appliedProviders) == 0 || ctx.Err() != nil {
		return
	}
	lifecycle.reconcilePersonalContentFor(ctx, appliedProviders)
	if ctx.Err() == nil && lifecycle.syncModelLists != nil {
		lifecycle.syncModelLists(ctx)
	}
}

// cycle is owned by the single lifecycle goroutine. Revision work and freshness
// work share the coordinator's existing per-key jobs, never another scheduler.
func (lifecycle *gatewayClientPresentationLifecycle) cycle(ctx context.Context) {
	if lifecycle == nil || ctx == nil || ctx.Err() != nil {
		return
	}
	for index := range lifecycle.providers {
		if ctx.Err() != nil {
			return
		}
		provider := &lifecycle.providers[index]
		if provider.update == nil {
			continue
		}
		if revision, applied := provider.update(ctx); applied && revision > provider.pendingRevision && revision > provider.reconciledRevision {
			provider.pendingRevision = revision
			provider.completed = nil
		}
	}
	if ctx.Err() != nil {
		return
	}
	lifecycle.reconcilePersonalContent(ctx)
	if ctx.Err() == nil && lifecycle.syncModelLists != nil {
		lifecycle.syncModelLists(ctx)
	}
}

func (lifecycle *gatewayClientPresentationLifecycle) reconcilePersonalContent(ctx context.Context) {
	lifecycle.reconcilePersonalContentFor(ctx, nil)
}

func (lifecycle *gatewayClientPresentationLifecycle) reconcilePersonalContentFor(
	ctx context.Context,
	onlyProviders map[accounts.ProviderID]struct{},
) {
	var snapshot app.StateSnapshot
	defer disposeGatewayStateSnapshot(&snapshot)
	if lifecycle.loadState == nil || lifecycle.refreshCatalog == nil || lifecycle.refreshQuota == nil ||
		lifecycle.loadCatalog == nil || lifecycle.loadQuota == nil || lifecycle.now == nil || ctx.Err() != nil {
		return
	}
	loaded, err := lifecycle.loadState(ctx)
	if err != nil || loaded.Validate() != nil {
		disposeGatewayStateSnapshot(&loaded)
		return
	}
	snapshot = loaded
	if ctx.Err() != nil {
		return
	}
	// Reads fail independently: an unavailable catalog must not suppress quota work.
	catalog, catalogErr := lifecycle.loadCatalog(ctx)
	if ctx.Err() != nil {
		return
	}
	quota, quotaErr := lifecycle.loadQuota(ctx)
	if ctx.Err() != nil {
		return
	}
	now := lifecycle.now()
	providerByID, ok := lifecycle.providerIndex()
	if !ok {
		return
	}
	activeProviders := providerByID
	if onlyProviders != nil {
		activeProviders = make(map[accounts.ProviderID]*gatewayProviderPresentationState, len(onlyProviders))
		for providerID := range onlyProviders {
			if provider, exists := providerByID[providerID]; exists {
				activeProviders[providerID] = provider
			}
		}
	}
	targets := presentationTargets(snapshot, activeProviders)
	eligible := make(map[gatewayPresentationAccountKey]accounts.Account, len(targets))
	for _, account := range targets {
		eligible[gatewayPresentationAccountKey{providerID: account.ProviderID, accountID: account.ID}] = account
	}
	catalogStale := stalePresentationCatalog(catalog, catalogErr, eligible, activeProviders, now)
	quotaStale := stalePresentationQuota(quota, quotaErr, eligible, now)
	lifecycle.reconcilePresentationTargets(ctx, targets, activeProviders, catalogStale, quotaStale, now)
}

func presentationTargets(
	snapshot app.StateSnapshot,
	providerByID map[accounts.ProviderID]*gatewayProviderPresentationState,
) []accounts.Account {
	targets := make([]accounts.Account, 0, len(snapshot.Accounts))
	for _, stateAccount := range snapshot.Accounts {
		account := stateAccount.Account
		provider, exists := providerByID[account.ProviderID]
		if !exists {
			continue
		}
		catalogEnabled, quotaEnabled := presentationAccountCapabilities(provider.descriptor, account)
		if (catalogEnabled || quotaEnabled) && !account.ManualInactive &&
			app.ProviderCredentialUsable(stateAccount.Credential) {
			targets = append(targets, account)
		}
	}
	sort.Slice(targets, func(i, j int) bool {
		if targets[i].ProviderID != targets[j].ProviderID {
			return targets[i].ProviderID.String() < targets[j].ProviderID.String()
		}
		return targets[i].ID.String() < targets[j].ID.String()
	})
	return targets
}

func stalePresentationCatalog(
	catalog app.CatalogSnapshot,
	readErr error,
	eligible map[gatewayPresentationAccountKey]accounts.Account,
	providerByID map[accounts.ProviderID]*gatewayProviderPresentationState,
	now time.Time,
) map[gatewayPresentationAccountKey]bool {
	stale := make(map[gatewayPresentationAccountKey]bool, len(eligible))
	if readErr != nil || catalog.Validate() != nil {
		return stale
	}
	for _, ownerSnapshot := range catalog.Catalog.Snapshots() {
		owner := ownerSnapshot.Owner()
		key := gatewayPresentationAccountKey{providerID: owner.ProviderID(), accountID: owner.AccountID()}
		account, exists := eligible[key]
		if !exists || owner.ProviderID() != account.ProviderID || owner.AccountKind() != account.Kind ||
			owner.ScopeKey() != account.ScopeKey ||
			ownerSnapshot.CredentialGeneration() != account.CredentialGeneration {
			continue
		}
		provider := providerByID[owner.ProviderID()]
		semanticOutdated := provider != nil &&
			provider.semanticRevision.Validate() == nil &&
			app.CatalogSnapshotSemanticRevisionOutdated(catalog.Provenance, ownerSnapshot, provider.semanticRevision)
		if app.IsSnapshotStaleForRefresh(ownerSnapshot, now) || semanticOutdated {
			stale[key] = true
		}
	}
	return stale
}

func stalePresentationQuota(
	quota app.QuotaSnapshot,
	readErr error,
	eligible map[gatewayPresentationAccountKey]accounts.Account,
	now time.Time,
) map[gatewayPresentationAccountKey]bool {
	stale := make(map[gatewayPresentationAccountKey]bool, len(eligible))
	if readErr != nil || quota.Validate() != nil {
		return stale
	}
	for _, envelope := range quota.Owners {
		key := gatewayPresentationAccountKey{providerID: envelope.ProviderID, accountID: envelope.AccountID}
		account, exists := eligible[key]
		if exists && envelope.ProviderID == account.ProviderID &&
			envelope.CredentialGeneration == account.CredentialGeneration && app.IsQuotaEnvelopeStaleForRefresh(envelope, now) {
			stale[key] = true
		}
	}
	return stale
}

type reconcileAccountStatus uint8

const (
	reconcileAccountOK reconcileAccountStatus = iota
	reconcileAccountCompatibilityRejected
	reconcileAccountCanceled
)

func (lifecycle *gatewayClientPresentationLifecycle) reconcilePresentationTargets(
	ctx context.Context,
	targets []accounts.Account,
	providerByID map[accounts.ProviderID]*gatewayProviderPresentationState,
	catalogStale, quotaStale map[gatewayPresentationAccountKey]bool,
	now time.Time,
) {
	currentTargets := make(map[accounts.ProviderID]map[accounts.AccountID]bool, len(providerByID))
	providerAllCompleted := make(map[accounts.ProviderID]bool, len(providerByID))
	providerAborted := make(map[accounts.ProviderID]bool, len(providerByID))
	for providerID := range providerByID {
		currentTargets[providerID] = make(map[accounts.AccountID]bool)
		providerAllCompleted[providerID] = true
	}
	for _, account := range targets {
		if _, active := providerByID[account.ProviderID]; active {
			currentTargets[account.ProviderID][account.ID] = true
		}
	}
	for _, account := range targets {
		if ctx.Err() != nil {
			return
		}
		provider := providerByID[account.ProviderID]
		if provider == nil || providerAborted[account.ProviderID] {
			continue
		}
		if provider.completed == nil {
			provider.completed = make(map[accounts.AccountID]gatewayPresentationCompletion)
		}
		key := gatewayPresentationAccountKey{providerID: account.ProviderID, accountID: account.ID}
		complete, status := lifecycle.reconcilePresentationAccount(ctx, provider, account, catalogStale[key], quotaStale[key], now)
		switch status {
		case reconcileAccountCanceled:
			return
		case reconcileAccountCompatibilityRejected:
			providerAborted[account.ProviderID] = true
			providerAllCompleted[account.ProviderID] = false
		default:
			if !complete {
				providerAllCompleted[account.ProviderID] = false
			}
		}
	}
	for i := range lifecycle.providers {
		provider := &lifecycle.providers[i]
		providerID := provider.descriptor.ProviderID
		if _, active := providerByID[providerID]; !active {
			continue
		}
		seen := currentTargets[providerID]
		for id := range provider.completed {
			if !seen[id] {
				delete(provider.completed, id)
			}
		}
		if providerAborted[providerID] {
			continue
		}
		if provider.pendingRevision != 0 && providerAllCompleted[providerID] {
			provider.reconciledRevision = provider.pendingRevision
			provider.pendingRevision = 0
			provider.completed = nil
		}
	}
}

func (lifecycle *gatewayClientPresentationLifecycle) reconcilePresentationAccount(
	ctx context.Context,
	provider *gatewayProviderPresentationState,
	account accounts.Account,
	catalogStale, quotaStale bool,
	now time.Time,
) (bool, reconcileAccountStatus) {
	completion := provider.completed[account.ID]
	if completion.generation != account.CredentialGeneration {
		completion = gatewayPresentationCompletion{generation: account.CredentialGeneration}
	}
	catalogEnabled, quotaEnabled := presentationAccountCapabilities(provider.descriptor, account)
	pending := provider.pendingRevision != 0
	pendingCatalog := pending && !completion.catalog
	if catalogEnabled && (catalogStale || pendingCatalog) &&
		(pendingCatalog || lifecycle.catalogRefreshStillRequired(ctx, provider, account, now)) {
		err := lifecycle.refreshCatalog(ctx, account.ID)
		if isCompatibilityUpdateRequired(err) {
			return false, reconcileAccountCompatibilityRejected
		}
		if ctx.Err() != nil {
			return false, reconcileAccountCanceled
		}
		if err == nil && pending {
			completion.catalog = true
		}
	}
	pendingQuota := pending && !completion.quota
	if quotaEnabled && lifecycle.quotaFallbackActive != nil && lifecycle.quotaFallbackActive() {
		completion.quota = true
	} else if quotaEnabled && (quotaStale || pendingQuota) &&
		(pendingQuota || lifecycle.quotaRefreshStillRequired(ctx, account, now)) {
		err := lifecycle.refreshQuota(ctx, account.ID)
		if isCompatibilityUpdateRequired(err) {
			return false, reconcileAccountCompatibilityRejected
		}
		if ctx.Err() != nil {
			return false, reconcileAccountCanceled
		}
		if err == nil && pending {
			completion.quota = true
		}
	}
	if pending {
		provider.completed[account.ID] = completion
		if (catalogEnabled && !completion.catalog) || (quotaEnabled && !completion.quota) {
			return false, reconcileAccountOK
		}
	}
	return true, reconcileAccountOK
}

// catalogRefreshStillRequired re-reads the durable catalog immediately before a
// planned refresh. If another job refreshed this owner between the cycle read
// and this call, the duplicate discovery is suppressed. Read failures and
// ambiguous provenance stay conservative and keep the planned refresh.
func (lifecycle *gatewayClientPresentationLifecycle) catalogRefreshStillRequired(
	ctx context.Context,
	provider *gatewayProviderPresentationState,
	account accounts.Account,
	now time.Time,
) bool {
	catalog, err := lifecycle.loadCatalog(ctx)
	if err != nil || catalog.Validate() != nil || catalog.Catalog == nil {
		return true
	}
	owner, err := corecatalog.NewOwner(account.ProviderID, account.ID, account.Kind, account.ScopeKey)
	if err != nil {
		return true
	}
	snapshot, found, err := catalog.Catalog.Get(owner)
	if err != nil || !found || snapshot.CredentialGeneration() != account.CredentialGeneration {
		return true
	}
	if app.IsSnapshotStaleForRefresh(snapshot, now) {
		return true
	}
	if provider == nil || provider.semanticRevision.Validate() != nil || owner.ProviderID() != provider.descriptor.ProviderID {
		return false
	}
	if catalog.Provenance.Status() != app.CatalogProvenanceDocumentValid {
		return true
	}
	if _, found := catalog.Provenance.Binding(owner); !found {
		return true
	}
	return app.CatalogSnapshotSemanticRevisionOutdated(catalog.Provenance, snapshot, provider.semanticRevision)
}

// quotaRefreshStillRequired is the quota-side counterpart of
// catalogRefreshStillRequired for a refresh planned by staleness alone.
func (lifecycle *gatewayClientPresentationLifecycle) quotaRefreshStillRequired(
	ctx context.Context,
	account accounts.Account,
	now time.Time,
) bool {
	quota, err := lifecycle.loadQuota(ctx)
	if err != nil || quota.Validate() != nil {
		return true
	}
	for _, envelope := range quota.Owners {
		if envelope.AccountID != account.ID || envelope.ProviderID != account.ProviderID {
			continue
		}
		if envelope.CredentialGeneration != account.CredentialGeneration {
			return true
		}
		return app.IsQuotaEnvelopeStaleForRefresh(envelope, now)
	}
	return true
}

func presentationAccountCapabilities(descriptor app.ProviderDescriptor, account accounts.Account) (catalog, quota bool) {
	if account.ProviderID != descriptor.ProviderID {
		return false, false
	}
	for _, kind := range descriptor.AccountKinds {
		if kind.Kind != account.Kind {
			continue
		}
		for _, capability := range kind.Capabilities {
			switch capability {
			case app.ProviderCapabilityModelDiscovery:
				catalog = true
			case app.ProviderCapabilityQuota:
				quota = true
			}
		}
	}
	return catalog, quota
}

func (lifecycle *gatewayClientPresentationLifecycle) beginStop() <-chan struct{} {
	if lifecycle == nil {
		return nil
	}
	lifecycle.lifecycleMu.Lock()
	firstStop := !lifecycle.stopped
	if firstStop {
		lifecycle.stopped = true
	}
	cancel := lifecycle.cancel
	done := lifecycle.done
	lifecycle.lifecycleMu.Unlock()
	if firstStop && cancel != nil {
		cancel()
	}
	return done
}

func (lifecycle *gatewayClientPresentationLifecycle) stopContext(ctx context.Context) error {
	done := lifecycle.beginStop()
	if done == nil {
		return nil
	}
	if ctx == nil {
		<-done
		return nil
	}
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

func (lifecycle *gatewayClientPresentationLifecycle) stop() {
	_ = lifecycle.stopContext(context.Background())
}

func waitGatewayClientPresentationInterval(
	ctx context.Context,
	interval time.Duration,
	wake <-chan struct{},
	recheck func(context.Context),
) bool {
	if ctx == nil || ctx.Err() != nil || interval != gatewayClientPresentationInterval {
		return false
	}
	timer := time.NewTimer(interval)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-wake:
			if recheck != nil {
				recheck(ctx)
			}
		case <-timer.C:
			return true
		}
	}
}
