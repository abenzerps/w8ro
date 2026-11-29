package googlegemini

import (
	"bytes"
	"context"
	"sync"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
)

const personalProjectTTL = 6 * time.Minute
const maxPersonalProjectEntries = 2048

type executionProjectEntry struct {
	generation accounts.Generation
	project    []byte
	loadedAt   time.Time

	// Protected by personalModelMetaCache.mu; lifetime stays bound to this project entry.
	metaPublishedSeq         uint64
	metaCooldownUntil        time.Time
	metaCooldownPresentation personalPresentationContextKey
}

type executionProjectKey struct {
	accountID  accounts.AccountID
	generation accounts.Generation
}

type executionProjectCache struct {
	mu      sync.Mutex
	entries map[accounts.AccountID]*executionProjectEntry
	flights map[executionProjectKey]chan struct{}
}

// The flight leader performs I/O inline. Waiters own only their own cancellation;
// neither a context nor credentials are retained in the cache.
func (cache *executionProjectCache) get(
	ctx context.Context, account accounts.Account, now func() time.Time,
	observations *executionObservationStore,
	load func() ([]byte, app.ExecutionFailure),
) ([]byte, *executionProjectEntry, app.ExecutionFailure) {
	missed := false
	key := executionProjectKey{account.ID, account.CredentialGeneration}
	for {
		if ctx.Err() != nil {
			return nil, nil, newExecutionFailure(app.ExecutionFailureCancellation)
		}
		cached, entry, waitDone, flightDone, hit := cache.acquire(account, key, now, observations, &missed)
		if waitDone != nil {
			select {
			case <-ctx.Done():
				return nil, nil, newExecutionFailure(app.ExecutionFailureCancellation)
			case <-waitDone:
				continue
			}
		}
		if hit {
			return cached, entry, app.NoExecutionFailure()
		}
		var project []byte
		var failure app.ExecutionFailure
		completed := false
		published := false
		returned := false
		defer func() {
			if !returned {
				clear(project)
			}
		}()
		func() {
			// Always release the flight and any unpublished placeholder, even if
			// load() or now() during publication panics.
			defer func() {
				cache.mu.Lock()
				defer cache.mu.Unlock()
				if !published && cache.entries[account.ID] == entry {
					cache.removeLocked(account.ID)
				}
				delete(cache.flights, key)
				close(flightDone)
			}()
			defer func() {
				if _, failed := failure.Fact(); !completed || failed || ctx.Err() != nil {
					return
				}
				loadedAt := now()
				cache.mu.Lock()
				defer cache.mu.Unlock()
				if cache.entries[account.ID] == entry {
					entry.project = bytes.Clone(project)
					entry.loadedAt = loadedAt
					published = true
				}
			}()
			project, failure = load()
			completed = true
		}()
		returned = true
		return project, entry, failure
	}
}

func (cache *executionProjectCache) acquire(
	account accounts.Account,
	key executionProjectKey,
	now func() time.Time,
	observations *executionObservationStore,
	missed *bool,
) ([]byte, *executionProjectEntry, chan struct{}, chan struct{}, bool) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.entries == nil {
		cache.entries = make(map[accounts.AccountID]*executionProjectEntry)
	}
	if cache.flights == nil {
		cache.flights = make(map[executionProjectKey]chan struct{})
	}
	// Flights are request-owned and survive eviction of their cache placeholder.
	// This keeps the per-key I/O serialization intact at the cache capacity limit.
	if done := cache.flights[key]; done != nil {
		if !*missed {
			observations.recordProjectCache(app.ExecutionObservationCacheMiss)
			*missed = true
		}
		return nil, nil, done, nil, false
	}
	entry := cache.entries[account.ID]
	if entry != nil && entry.generation != account.CredentialGeneration {
		if entry.generation > account.CredentialGeneration {
			// An older request may finish, but cannot replace the newer cache entry.
			entry = &executionProjectEntry{generation: account.CredentialGeneration}
		} else {
			cache.removeLocked(account.ID)
			observations.recordProjectCache(app.ExecutionObservationCacheInvalidated)
			entry = nil
		}
	}
	if entry == nil {
		for len(cache.entries) >= maxPersonalProjectEntries {
			var oldest accounts.AccountID
			var oldestTime time.Time
			found := false
			for id, candidate := range cache.entries {
				if candidate.loadedAt.IsZero() || cache.flights[executionProjectKey{id, candidate.generation}] != nil {
					continue
				}
				if !found || candidate.loadedAt.Before(oldestTime) {
					oldest, oldestTime, found = id, candidate.loadedAt, true
				}
			}
			if !found {
				// All entries are in flight; temporary overflow is request-owned.
				break
			}
			cache.removeLocked(oldest)
		}
		entry = &executionProjectEntry{generation: account.CredentialGeneration}
		cache.entries[account.ID] = entry
	}
	if len(entry.project) > 0 && now().Sub(entry.loadedAt) < personalProjectTTL {
		project := bytes.Clone(entry.project)
		if !*missed {
			observations.recordProjectCache(app.ExecutionObservationCacheHit)
		}
		return project, entry, nil, nil, true
	}
	if !*missed {
		observations.recordProjectCache(app.ExecutionObservationCacheMiss)
	}
	if len(entry.project) > 0 {
		observations.recordProjectCache(app.ExecutionObservationCacheRefresh)
		clear(entry.project)
		entry.project = nil
		// New identity prevents an older execution's delayed error from evicting
		// this refreshed project, even when credential generation is unchanged.
		entry = &executionProjectEntry{generation: account.CredentialGeneration}
		cache.entries[account.ID] = entry
	}
	done := make(chan struct{})
	cache.flights[key] = done
	return nil, entry, nil, done, false
}

// getError shares only successful project payloads with concurrent execution or
// control-plane callers. Errors and cancellations remain private to each caller.
func (cache *executionProjectCache) getError(
	ctx context.Context,
	account accounts.Account,
	now func() time.Time,
	load func() ([]byte, error),
) ([]byte, *executionProjectEntry, error) {
	missed := false
	key := executionProjectKey{account.ID, account.CredentialGeneration}
	for {
		if ctx.Err() != nil {
			return nil, nil, safeTransportError(ctx, ctx.Err())
		}
		cached, entry, waitDone, flightDone, hit := cache.acquire(account, key, now, nil, &missed)
		if waitDone != nil {
			select {
			case <-ctx.Done():
				return nil, nil, safeTransportError(ctx, ctx.Err())
			case <-waitDone:
				continue
			}
		}
		if hit {
			return cached, entry, nil
		}
		var project []byte
		var err error
		completed := false
		published := false
		returned := false
		defer func() {
			if !returned {
				clear(project)
			}
		}()
		func() {
			// Always release the flight and any unpublished placeholder, even if
			// load() or now() during publication panics.
			defer func() {
				cache.mu.Lock()
				defer cache.mu.Unlock()
				if !published && cache.entries[account.ID] == entry {
					cache.removeLocked(account.ID)
				}
				delete(cache.flights, key)
				close(flightDone)
			}()
			defer func() {
				if !completed || err != nil || ctx.Err() != nil {
					return
				}
				loadedAt := now()
				cache.mu.Lock()
				defer cache.mu.Unlock()
				if cache.entries[account.ID] == entry {
					entry.project = bytes.Clone(project)
					entry.loadedAt = loadedAt
					published = true
				}
			}()
			project, err = load()
			completed = true
		}()
		returned = true
		return project, entry, err
	}
}

func (cache *executionProjectCache) isCurrent(id accounts.AccountID, entry *executionProjectEntry) bool {
	if cache == nil || entry == nil {
		return false
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	return cache.entries[id] == entry
}

func (cache *executionProjectCache) removeLocked(id accounts.AccountID) {
	if entry := cache.entries[id]; entry != nil {
		clear(entry.project)
		entry.project = nil
	}
	delete(cache.entries, id)
}

func (cache *executionProjectCache) invalidate(id accounts.AccountID, entry *executionProjectEntry, observations *executionObservationStore) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if entry != nil && cache.entries[id] == entry {
		cache.removeLocked(id)
		observations.recordProjectCache(app.ExecutionObservationCacheInvalidated)
	}
}

func invalidatesExecutionProject(status int) bool {
	return status == 401 || status == 403 || status == 404
}

func invalidatesStructuredExecutionProject(fields googleExecutionError) bool {
	return invalidatesExecutionProject(fields.Code) || fields.Status == "UNAUTHENTICATED" || fields.Status == "PERMISSION_DENIED" || fields.Status == "NOT_FOUND"
}
