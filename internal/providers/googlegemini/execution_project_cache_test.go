package googlegemini

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
)

func TestProjectCacheTTLGenerationAndStaleInvalidation(t *testing.T) {
	account := executionTestAccount(t, personalKind, personalScope)
	cache := &executionProjectCache{}
	observations := &executionObservationStore{}
	now := executionTestNow
	clock := func() time.Time { return now }
	calls := 0
	load := func() ([]byte, app.ExecutionFailure) {
		calls++
		return []byte(fmt.Sprintf("project-%d", calls)), app.NoExecutionFailure()
	}
	get := func() *executionProjectEntry {
		t.Helper()
		project, entry, failure := cache.get(context.Background(), account, clock, observations, load)
		if _, failed := failure.Fact(); failed || len(project) == 0 {
			t.Fatal("cache lookup failed")
		}
		clear(project)
		return entry
	}
	first := get()
	get()
	if calls != 1 {
		t.Fatal("cache hit loaded upstream")
	}
	now = now.Add(personalProjectTTL - time.Nanosecond)
	get()
	if calls != 1 {
		t.Fatal("cache expired early")
	}
	now = now.Add(time.Nanosecond)
	second := get()
	if calls != 2 || first == second {
		t.Fatal("TTL refresh did not replace identity")
	}
	cache.invalidate(account.ID, first, observations)
	get()
	if calls != 2 {
		t.Fatal("old request invalidated refreshed value")
	}
	account.CredentialGeneration, _ = accounts.NewGeneration(2)
	third := get()
	if calls != 3 || third == second {
		t.Fatal("generation change reused project")
	}
	cache.invalidate(account.ID, second, observations)
	get()
	if calls != 3 {
		t.Fatal("old generation invalidated new value")
	}
	snapshot := observations.snapshot()
	for fact, want := range map[app.ExecutionObservationFact]uint64{app.ExecutionObservationCacheMiss: 3, app.ExecutionObservationCacheRefresh: 1, app.ExecutionObservationCacheInvalidated: 1, app.ExecutionObservationCacheHit: 4} {
		assertExecutionObservationCount(t, snapshot, app.ExecutionObservationProjectCache, fact, app.ExecutionObservationObserved, want)
	}
}

func TestProjectCacheSingleFlightAndCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		account := executionTestAccount(t, personalKind, personalScope)
		cache := &executionProjectCache{}
		observations := &executionObservationStore{}
		entered := make(chan struct{})
		release := make(chan struct{})
		calls := 0
		load := func() ([]byte, app.ExecutionFailure) {
			calls++
			close(entered)
			<-release
			return []byte("sentinel-project"), app.NoExecutionFailure()
		}
		clock := func() time.Time { return executionTestNow }
		var wg sync.WaitGroup
		wg.Go(func() {
			project, _, failure := cache.get(context.Background(), account, clock, observations, load)
			clear(project)
			if _, failed := failure.Fact(); failed {
				t.Error("leader failed")
			}
		})
		<-entered
		ctx, cancel := context.WithCancel(context.Background())
		wg.Go(func() {
			_, _, failure := cache.get(ctx, account, clock, observations, load)
			if fact, _ := failure.Fact(); fact != app.ExecutionFailureCancellation {
				t.Error("waiter lost cancellation")
			}
		})
		for range 8 {
			wg.Go(func() {
				project, _, failure := cache.get(context.Background(), account, clock, observations, load)
				clear(project)
				if _, failed := failure.Fact(); failed {
					t.Error("waiter failed")
				}
			})
		}
		synctest.Wait()
		cancel()
		synctest.Wait()
		if calls != 1 {
			t.Fatal("concurrent first requests did not share flight")
		}
		close(release)
		wg.Wait()
		if calls != 1 {
			t.Fatal("waiter reloaded successful flight")
		}
	})
}

func TestProjectCacheCancelledLeaderDoesNotPoisonWaiter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		account := executionTestAccount(t, personalKind, personalScope)
		cache := &executionProjectCache{}
		observations := &executionObservationStore{}
		ctx, cancel := context.WithCancel(context.Background())
		entered := make(chan struct{})
		done := make(chan struct{})
		clock := func() time.Time { return executionTestNow }
		go func() {
			defer close(done)
			_, _, failure := cache.get(ctx, account, clock, observations, func() ([]byte, app.ExecutionFailure) {
				close(entered)
				<-ctx.Done()
				return nil, newExecutionFailure(app.ExecutionFailureCancellation)
			})
			if fact, _ := failure.Fact(); fact != app.ExecutionFailureCancellation {
				t.Error("leader cause lost")
			}
		}()
		<-entered
		waiterDone := make(chan struct{})
		go func() {
			defer close(waiterDone)
			project, _, failure := cache.get(context.Background(), account, clock, observations, func() ([]byte, app.ExecutionFailure) { return []byte("new-project"), app.NoExecutionFailure() })
			clear(project)
			if _, failed := failure.Fact(); failed {
				t.Error("leader cancellation poisoned waiter")
			}
		}()
		synctest.Wait()
		cancel()
		<-done
		<-waiterDone
	})
}

func TestProjectCacheOldFlightCannotOverwriteNewGeneration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		account := executionTestAccount(t, personalKind, personalScope)
		cache := &executionProjectCache{}
		observations := &executionObservationStore{}
		entered := make(chan struct{})
		release := make(chan struct{})
		done := make(chan struct{})
		clock := func() time.Time { return executionTestNow }
		oldAccount := account
		go func() {
			defer close(done)
			project, _, _ := cache.get(context.Background(), oldAccount, clock, observations, func() ([]byte, app.ExecutionFailure) {
				close(entered)
				<-release
				return []byte("old-project"), app.NoExecutionFailure()
			})
			clear(project)
		}()
		<-entered
		account.CredentialGeneration, _ = accounts.NewGeneration(2)
		project, _, _ := cache.get(context.Background(), account, clock, observations, func() ([]byte, app.ExecutionFailure) { return []byte("new-project"), app.NoExecutionFailure() })
		clear(project)
		close(release)
		<-done
		project, _, _ = cache.get(context.Background(), account, clock, observations, func() ([]byte, app.ExecutionFailure) {
			t.Fatal("new generation not cached")
			return nil, app.NoExecutionFailure()
		})
		defer clear(project)
		if string(project) != "new-project" {
			t.Fatal("old flight replaced new generation")
		}
	})
}

func TestProjectCacheBoundsEntriesByOldestLoad(t *testing.T) {
	cache := &executionProjectCache{entries: make(map[accounts.AccountID]*executionProjectEntry)}
	account := executionTestAccount(t, personalKind, personalScope)
	oldID, _ := accounts.ParseAccountID("oldest-account")
	oldBytes := []byte("oldest-project")
	cache.entries[oldID] = &executionProjectEntry{generation: account.CredentialGeneration, project: oldBytes, loadedAt: executionTestNow.Add(-time.Hour)}
	for index := 1; index < maxPersonalProjectEntries; index++ {
		id, _ := accounts.ParseAccountID(fmt.Sprintf("cache-account-%d", index))
		cache.entries[id] = &executionProjectEntry{generation: account.CredentialGeneration, project: []byte("project"), loadedAt: executionTestNow}
	}
	project, _, _ := cache.get(context.Background(), account, func() time.Time { return executionTestNow }, &executionObservationStore{}, func() ([]byte, app.ExecutionFailure) { return []byte("fresh"), app.NoExecutionFailure() })
	clear(project)
	if len(cache.entries) != maxPersonalProjectEntries || cache.entries[oldID] != nil {
		t.Fatal("oldest entry not evicted at capacity")
	}
	for _, value := range oldBytes {
		if value != 0 {
			t.Fatal("evicted project bytes not cleared")
		}
	}
}

func TestExecutionInvalidatesProjectWithoutRetryOrMappingChange(t *testing.T) {
	for _, status := range []int{401, 403, 404} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			account := executionTestAccount(t, personalKind, personalScope)
			loads, executions := 0, 0
			transport, _ := NewHTTPTransport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if strings.Contains(r.URL.Path, "loadCodeAssist") {
					loads++
					return response(200, `{"cloudaicompanionProject":"sentinel-project"}`), nil
				}
				if strings.Contains(r.URL.Path, "fetchAvailableModels") {
					return response(200, `{"models":{},"agentModelSorts":[]}`), nil
				}
				executions++
				if executions == 1 {
					return response(status, `{"error":{"status":"SENTINEL_STATUS"}}`), nil
				}
				return response(200, "data: {\"candidates\":[{\"finishReason\":\"STOP\"}]}\n\n"), nil
			}))
			executor := executionTestExecutor(t, account, transport)
			request := executionTestRequest(t, "gemini", account, "gemini-invalidate", true, nil)
			failure := executor.Execute(context.Background(), account, request, func(app.ExecutionEvent) error { return nil })
			want := app.ExecutionFailurePermissionDenied
			if status == 404 {
				want = app.ExecutionFailureInvalidRequest
			}
			if fact, _ := failure.Fact(); fact != want || loads != 1 || executions != 1 {
				t.Fatalf("mapping/retry changed: fact=%s loads=%d execution=%d", fact, loads, executions)
			}
			failure = executor.Execute(context.Background(), account, request, func(app.ExecutionEvent) error { return nil })
			if _, failed := failure.Fact(); failed || loads != 2 || executions != 2 {
				t.Fatal("next request did not reload project")
			}
			assertExecutionObservationCount(t, executor.ExecutionObservations(), app.ExecutionObservationProjectCache, app.ExecutionObservationCacheInvalidated, app.ExecutionObservationObserved, 1)
		})
	}
}

func TestProjectCachePanicReleasesFlight(t *testing.T) {
	cache := &executionProjectCache{}
	observations := &executionObservationStore{}
	account := executionTestAccount(t, personalKind, personalScope)
	clock := func() time.Time { return executionTestNow }
	func() {
		defer func() {
			if recover() == nil {
				t.Error("expected sentinel panic")
			}
		}()
		_, _, _ = cache.get(context.Background(), account, clock, observations, func() ([]byte, app.ExecutionFailure) { panic("SENTINEL") })
	}()
	project, _, failure := cache.get(context.Background(), account, clock, observations, func() ([]byte, app.ExecutionFailure) { return []byte("recovered-project"), app.NoExecutionFailure() })
	defer clear(project)
	if _, failed := failure.Fact(); failed || string(project) != "recovered-project" {
		t.Fatal("panic stranded project flight")
	}
}

func TestProjectCacheClockPanicReleasesMutex(t *testing.T) {
	cache := &executionProjectCache{}
	observations := &executionObservationStore{}
	account := executionTestAccount(t, personalKind, personalScope)
	clock := func() time.Time { return executionTestNow }
	initial, _, failure := cache.get(context.Background(), account, clock, observations, func() ([]byte, app.ExecutionFailure) {
		return []byte("cached-project"), app.NoExecutionFailure()
	})
	defer clear(initial)
	if _, failed := failure.Fact(); failed {
		t.Fatal("initial project load failed")
	}

	panicked := false
	func() {
		defer func() {
			if recover() != nil {
				panicked = true
			}
		}()
		_, _, _ = cache.get(context.Background(), account, func() time.Time {
			panic("SENTINEL_CLOCK_PANIC")
		}, observations, func() ([]byte, app.ExecutionFailure) {
			return []byte("unexpected"), app.NoExecutionFailure()
		})
	}()
	if !panicked {
		t.Fatal("expected clock panic to propagate")
	}

	project, _, failure := cache.get(context.Background(), account, clock, observations, func() ([]byte, app.ExecutionFailure) {
		return []byte("unexpected"), app.NoExecutionFailure()
	})
	defer clear(project)
	if _, failed := failure.Fact(); failed || string(project) != "cached-project" {
		t.Fatalf("cache mutex stranded after clock panic: project=%q failed=%v", string(project), failed)
	}
}

func TestProjectCachePublishClockPanicReleasesFlight(t *testing.T) {
	cache := &executionProjectCache{}
	observations := &executionObservationStore{}
	account := executionTestAccount(t, personalKind, personalScope)
	var loads atomic.Int32
	loadedBytes := []byte("SENTINEL_UNPUBLISHED_PROJECT")

	panicked := false
	func() {
		defer func() {
			if recover() != nil {
				panicked = true
			}
		}()
		_, _, _ = cache.get(context.Background(), account, func() time.Time {
			panic("SENTINEL_PUBLISH_CLOCK_PANIC")
		}, observations, func() ([]byte, app.ExecutionFailure) {
			loads.Add(1)
			return loadedBytes, app.NoExecutionFailure()
		})
	}()
	if !panicked {
		t.Fatal("expected publish clock panic to propagate")
	}
	for i, b := range loadedBytes {
		if b != 0 {
			t.Fatalf("unpublished project byte %d was not zeroed: %d", i, b)
		}
	}
	cache.mu.Lock()
	remainingFlights := len(cache.flights)
	remainingEntries := len(cache.entries)
	cache.mu.Unlock()
	if remainingFlights != 0 || remainingEntries != 0 {
		t.Fatalf("publish panic stranded cache state: flights=%d entries=%d", remainingFlights, remainingEntries)
	}

	project, _, failure := cache.get(context.Background(), account, func() time.Time {
		return executionTestNow
	}, observations, func() ([]byte, app.ExecutionFailure) {
		loads.Add(1)
		return []byte("fresh-project"), app.NoExecutionFailure()
	})
	defer clear(project)
	if _, failed := failure.Fact(); failed || string(project) != "fresh-project" || loads.Load() != 2 {
		t.Fatalf("subsequent get after publish panic failed: project=%q failed=%v loads=%d", string(project), failed, loads.Load())
	}
}

func TestProjectFlightSurvivesCapacityEviction(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		account := executionTestAccount(t, personalKind, personalScope)
		cache := &executionProjectCache{}
		observations := &executionObservationStore{}
		clock := func() time.Time { return executionTestNow }
		entered := make(chan struct{})
		release := make(chan struct{})
		var calls atomic.Int64
		load := func() ([]byte, app.ExecutionFailure) {
			if calls.Add(1) == 1 {
				close(entered)
				<-release
			}
			return []byte("project"), app.NoExecutionFailure()
		}
		var wg sync.WaitGroup
		wg.Go(func() {
			project, _, _ := cache.get(context.Background(), account, clock, observations, load)
			clear(project)
		})
		<-entered
		cache.mu.Lock()
		for index := 1; index < maxPersonalProjectEntries; index++ {
			id, _ := accounts.ParseAccountID(fmt.Sprintf("capacity-account-%d", index))
			cache.entries[id] = &executionProjectEntry{generation: account.CredentialGeneration, project: []byte("project"), loadedAt: executionTestNow}
		}
		cache.mu.Unlock()
		other := account
		other.ID, _ = accounts.ParseAccountID("capacity-new-account")
		project, _, _ := cache.get(context.Background(), other, clock, observations, func() ([]byte, app.ExecutionFailure) { return []byte("new"), app.NoExecutionFailure() })
		clear(project)
		wg.Go(func() {
			project, _, _ := cache.get(context.Background(), account, clock, observations, load)
			clear(project)
		})
		synctest.Wait()
		if calls.Load() != 1 {
			t.Fatal("cache eviction opened overlapping same-key flight")
		}
		close(release)
		wg.Wait()
		if calls.Load() != 1 {
			t.Fatal("waiter reloaded an evicted in-flight project")
		}
		cache.mu.Lock()
		defer cache.mu.Unlock()
		if len(cache.entries) > maxPersonalProjectEntries || len(cache.flights) != 0 {
			t.Fatal("cache capacity or request flight cleanup violated")
		}
	})
}

func TestProjectCachePreservesAllFlightsAndTemporarilyOverflows(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		account := executionTestAccount(t, personalKind, personalScope)
		cache := &executionProjectCache{entries: make(map[accounts.AccountID]*executionProjectEntry), flights: make(map[executionProjectKey]chan struct{})}
		// Seed other active request placeholders, with no completed eviction candidate.
		for index := 0; index < maxPersonalProjectEntries; index++ {
			id, _ := accounts.ParseAccountID(fmt.Sprintf("active-account-%d", index))
			cache.entries[id] = &executionProjectEntry{generation: account.CredentialGeneration}
			cache.flights[executionProjectKey{id, account.CredentialGeneration}] = make(chan struct{})
		}
		observations := &executionObservationStore{}
		entered := make(chan struct{})
		release := make(chan struct{})
		var loads atomic.Int64
		var wg sync.WaitGroup
		clock := func() time.Time { return executionTestNow }
		load := func() ([]byte, app.ExecutionFailure) {
			loads.Add(1)
			close(entered)
			<-release
			return []byte("completed-project"), app.NoExecutionFailure()
		}
		get := func() {
			defer wg.Done()
			project, _, failure := cache.get(context.Background(), account, clock, observations, load)
			defer clear(project)
			if _, failed := failure.Fact(); failed || string(project) != "completed-project" {
				t.Error("project was not shared")
			}
		}
		wg.Add(1)
		go get()
		<-entered
		cache.mu.Lock()
		size := len(cache.entries)
		cache.mu.Unlock()
		if size != maxPersonalProjectEntries+1 {
			t.Fatal("active placeholder evicted instead of temporary overflow")
		}
		wg.Add(1)
		go get()
		synctest.Wait()
		close(release)
		wg.Wait()
		if loads.Load() != 1 {
			t.Fatal("waiter reloaded completed flight")
		}
		// The next insertion evicts only the now-completed record, preserving active ones.
		other := account
		other.ID, _ = accounts.ParseAccountID("new-active-account")
		project, _, _ := cache.get(context.Background(), other, clock, observations, func() ([]byte, app.ExecutionFailure) { return []byte("next-project"), app.NoExecutionFailure() })
		clear(project)
		cache.mu.Lock()
		defer cache.mu.Unlock()
		if cache.entries[account.ID] != nil || len(cache.flights) != maxPersonalProjectEntries {
			t.Fatal("completed-only eviction or flight ownership violated")
		}
		for key, done := range cache.flights {
			close(done)
			delete(cache.flights, key)
		}
	})
}

func TestExecutionStructuredNon2xxInvalidatesProjectWithoutChangingMapping(t *testing.T) {
	account := executionTestAccount(t, personalKind, personalScope)
	loads, executions := 0, 0
	transport, _ := NewHTTPTransport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Path, "loadCodeAssist") {
			loads++
			return response(200, `{"cloudaicompanionProject":"sentinel-project"}`), nil
		}
		if strings.Contains(r.URL.Path, "fetchAvailableModels") {
			return response(200, `{"models":{},"agentModelSorts":[]}`), nil
		}
		executions++
		if executions == 1 {
			return response(400, `{"error":{"code":400,"status":"PERMISSION_DENIED"}}`), nil
		}
		return response(200, toolTestFrame("", "STOP")), nil
	}))
	executor := executionTestExecutor(t, account, transport)
	request := executionTestRequest(t, "gemini", account, "gemini-structured-auth", true, nil)
	failure := executor.Execute(context.Background(), account, request, func(app.ExecutionEvent) error { return nil })
	if fact, _ := failure.Fact(); fact != app.ExecutionFailurePermissionDenied || loads != 1 || executions != 1 {
		t.Fatal("structured error mapping or retry changed")
	}
	failure = executor.Execute(context.Background(), account, request, func(app.ExecutionEvent) error { return nil })
	if _, failed := failure.Fact(); failed || loads != 2 || executions != 2 {
		t.Fatal("next request did not reload invalidated project")
	}
	assertExecutionObservationCount(t, executor.ExecutionObservations(), app.ExecutionObservationProjectCache, app.ExecutionObservationCacheInvalidated, app.ExecutionObservationObserved, 1)
}
