package app

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/core/accounts"
)

func TestConcurrentModelNotEntitledEventsScheduleOneRefreshPerAccountHour(t *testing.T) {
	account, generation, registry, source := setupTestEnvironment(t)
	var clock atomic.Int64
	clock.Store(time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC).UnixNano())
	release := make(chan struct{})
	var once sync.Once
	finish := func() { once.Do(func() { close(release) }) }
	defer finish()
	source.discoverNext = release
	source.discoverEntered = make(chan struct{}, 2)
	coordinator, err := NewCatalogCoordinator(newMemoryCatalogRepository(), newMemoryQuotaRepository(), &testCredentialUsePort{account: account, credGen: generation, token: []byte("SENTINEL_ACCESS")}, registry, CatalogCoordinatorOptions{Clock: func() time.Time { return time.Unix(0, clock.Load()) }})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		finish()
		if err := coordinator.Shutdown(context.Background()); err != nil {
			t.Error(err)
		}
	}()
	var wg sync.WaitGroup
	for range 64 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := coordinator.ScheduleModelEntitlementRefresh(t.Context(), account.ID); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	coordinator.mu.Lock()
	job := coordinator.catalogJobs[account.ID]
	coordinator.mu.Unlock()
	finish()
	<-job.done
	<-source.discoverEntered
	if err := coordinator.ScheduleModelEntitlementRefresh(t.Context(), account.ID); err != nil {
		t.Fatal(err)
	}
	if calls := atomic.LoadInt32(&source.discoverCalls); calls != 1 {
		t.Fatalf("within-hour calls=%d", calls)
	}
	clock.Add(int64(time.Hour))
	if err := coordinator.ScheduleModelEntitlementRefresh(t.Context(), account.ID); err != nil {
		t.Fatal(err)
	}
	select {
	case <-source.discoverEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("next-hour refresh did not execute")
	}
	if calls := atomic.LoadInt32(&source.discoverCalls); calls != 2 {
		t.Fatalf("next-hour calls=%d", calls)
	}
	if err := coordinator.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	// The reservation and observed discovery both advance exactly once.
	coordinator.mu.Lock()
	until := coordinator.entitlementRefresh[account.ID]
	coordinator.mu.Unlock()
	if !until.Equal(time.Unix(0, clock.Load()).Add(time.Hour)) {
		t.Fatal("next-hour refresh was not admitted")
	}
}

func TestChatModelNotEntitledExcludesPairAndRequestsRefreshWithoutRetry(t *testing.T) {
	f := newRuntimeChatFixture(t, nil)
	executor := &runtimeChatExecutor{steps: []runtimeChatStep{
		{accountID: f.accountA.ID, failure: runtimeFailure(t, ExecutionFailureModelNotEntitled)},
		{accountID: f.accountB.ID, events: []ExecutionEvent{runtimeContentEvent(t, "ok"), runtimeFinishEvent(t)}},
	}}
	var refreshes []accounts.AccountID
	useCase, err := NewChatExecutionUseCase(f.routing, executor, ChatExecutionOptions{OnModelNotEntitled: func(_ context.Context, id accounts.AccountID) { refreshes = append(refreshes, id) }})
	if err != nil {
		t.Fatal(err)
	}
	failure := useCase.Execute(t.Context(), f.request, f.available, f.accessor, func(ExecutionEvent) error { return nil })
	if _, present := failure.Fact(); present {
		t.Fatalf("failover failed: %v", failure)
	}
	assertRuntimeCalls(t, executor, f.accountA.ID, f.accountB.ID)
	if len(refreshes) != 1 || refreshes[0] != f.accountA.ID {
		t.Fatalf("refreshes=%v", refreshes)
	}
	if got := runtimeResolve(t, f); len(got) != 1 || got[0].Account().ID != f.accountB.ID {
		t.Fatal("rejected pair remained a candidate")
	}
}

func TestModelRefreshClientRejectionStopsBeforeOtherAccounts(t *testing.T) {
	a, _ := modelRefreshStateAccount(t, "provider-a", "account-a")
	b, _ := modelRefreshStateAccount(t, "provider-a", "account-b")
	useCase, _, _, refresher := modelRefreshUseCaseFixture(t, a, b)
	failure, _ := NewProviderLifecycleError(ProviderLifecycleCompatibilityUpdateRequired)
	refresher.results = map[string]CatalogRefreshResult{a.Account.ID.String(): modelRefreshFailure(CatalogRefreshTerminalDefiniteFailure, failure)}
	result := useCase.Refresh(t.Context(), nil)
	if result.Outcome() != ModelRefreshOutcomeCompatibilityUpdateRequired || result.Validate() != nil || len(refresher.calls) != 1 {
		t.Fatalf("result=%v calls=%v", result, refresher.calls)
	}
}

func TestNewProviderSignalsAfterFirstEventCannotChangeRouting(t *testing.T) {
	for _, fact := range []ExecutionFailureFact{ExecutionFailureModelNotEntitled, ExecutionFailureCompatibilityUpdateRequired} {
		f := newRuntimeChatFixture(t, nil)
		executor := &runtimeChatExecutor{steps: []runtimeChatStep{{accountID: f.accountA.ID, events: []ExecutionEvent{runtimeContentEvent(t, "partial")}, failure: runtimeFailure(t, fact)}}}
		useCase := runtimeChatUseCase(t, f.routing, executor)
		failure := useCase.Execute(t.Context(), f.request, f.available, f.accessor, func(ExecutionEvent) error { return nil })
		assertRuntimeFailure(t, failure, ExecutionFailureResponseStarted)
		if len(runtimeResolve(t, f)) != 2 {
			t.Fatal("post-event error changed candidates")
		}
		assertRuntimeCalls(t, executor, f.accountA.ID)
	}
}

func TestScheduleModelEntitlementRefreshPrunesExpiredEntriesWithoutClearingOnShutdown(t *testing.T) {
	accountA, _, registry, source := setupTestEnvironment(t)
	accountBID, err := accounts.ParseAccountID("acc-entitlement-prune-b")
	if err != nil {
		t.Fatal(err)
	}
	accountB := accountA
	accountB.ID = accountBID
	var clock atomic.Int64
	base := time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC)
	clock.Store(base.UnixNano())
	source.discoverEntered = make(chan struct{}, 4)

	credUse := &multiCredentialUsePort{
		accounts: map[string]accounts.Account{
			accountA.ID.String(): accountA,
			accountB.ID.String(): accountB,
		},
	}
	coordinator, err := NewCatalogCoordinator(
		newMemoryCatalogRepository(),
		newMemoryQuotaRepository(),
		credUse,
		registry,
		CatalogCoordinatorOptions{Clock: func() time.Time { return time.Unix(0, clock.Load()) }},
	)
	if err != nil {
		t.Fatal(err)
	}

	if err := coordinator.ScheduleModelEntitlementRefresh(t.Context(), accountA.ID); err != nil {
		t.Fatal(err)
	}
	select {
	case <-source.discoverEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("account A refresh did not start")
	}

	clock.Store(base.Add(time.Hour).UnixNano())
	if err := coordinator.ScheduleModelEntitlementRefresh(t.Context(), accountB.ID); err != nil {
		t.Fatal(err)
	}
	select {
	case <-source.discoverEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("account B refresh did not start")
	}

	coordinator.mu.Lock()
	_, hasA := coordinator.entitlementRefresh[accountA.ID]
	untilB, hasB := coordinator.entitlementRefresh[accountB.ID]
	entryCount := len(coordinator.entitlementRefresh)
	coordinator.mu.Unlock()
	if hasA || !hasB || entryCount != 1 || !untilB.Equal(base.Add(2*time.Hour)) {
		t.Fatalf("entitlementRefresh after prune = count:%d hasA:%v hasB:%v untilB:%v", entryCount, hasA, hasB, untilB)
	}

	if err := coordinator.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	coordinator.mu.Lock()
	postShutdownUntil, stillHasB := coordinator.entitlementRefresh[accountB.ID]
	coordinator.mu.Unlock()
	if !stillHasB || !postShutdownUntil.Equal(base.Add(2*time.Hour)) {
		t.Fatal("Shutdown cleared entitlementRefresh entries")
	}
}
