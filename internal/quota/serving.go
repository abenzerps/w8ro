package quota

import (
	"context"
	"errors"
	"math"
	"reflect"
	"sync"

	"github.com/abenzerps/w8ro/internal/app"
)

// ServingRepository isolates optional quota data for one gateway lifetime.
// Explicit repair continues to use the underlying Repository directly.
type ServingRepository struct {
	mu             sync.Mutex
	repository     app.QuotaRepository
	fallback       bool
	latching       bool
	unavailable    uint64
	nextCommitID   uint64
	activeCommits  map[uint64]context.CancelFunc
	commitsDrained chan struct{}
}

func NewServingRepository(repository app.QuotaRepository) *ServingRepository {
	return &ServingRepository{repository: repository}
}

func isNilQuotaRepository(repository app.QuotaRepository) bool {
	if repository == nil {
		return true
	}
	reflected := reflect.ValueOf(repository)
	switch reflected.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return reflected.IsNil()
	default:
		return false
	}
}

func emptyServingQuota() app.QuotaSnapshot {
	return app.QuotaSnapshot{Owners: []app.QuotaOwnerEnvelope{}}
}

func (repository *ServingRepository) Load(ctx context.Context) (app.QuotaSnapshot, error) {
	if repository == nil || isNilQuotaRepository(repository.repository) || ctx == nil {
		return app.QuotaSnapshot{}, ErrQuotaUnavailable
	}
	if err := ctx.Err(); err != nil {
		return app.QuotaSnapshot{}, err
	}
	repository.mu.Lock()
	fallback := repository.fallback
	repository.mu.Unlock()
	if fallback {
		return emptyServingQuota(), nil
	}

	snapshot, err := repository.repository.Load(ctx)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return app.QuotaSnapshot{}, ctxErr
	}
	if err == nil && snapshot.Validate() == nil {
		return snapshot, nil
	}

	var failure loadFailure
	permanent := err == nil || (errors.As(err, &failure) && failure.permanent)

	repository.mu.Lock()
	if ctxErr := ctx.Err(); ctxErr != nil {
		repository.mu.Unlock()
		return app.QuotaSnapshot{}, ctxErr
	}
	if !permanent {
		if repository.unavailable < math.MaxUint64 {
			repository.unavailable++
		}
		repository.mu.Unlock()
		return emptyServingQuota(), nil
	}
	if repository.fallback {
		repository.mu.Unlock()
		return emptyServingQuota(), nil
	}
	if len(repository.activeCommits) == 0 {
		repository.fallback = true
		repository.latching = false
		if repository.unavailable < math.MaxUint64 {
			repository.unavailable++
		}
		repository.mu.Unlock()
		return emptyServingQuota(), nil
	}
	repository.latching = true
	cancels := make([]context.CancelFunc, 0, len(repository.activeCommits))
	for _, cancelCommit := range repository.activeCommits {
		cancels = append(cancels, cancelCommit)
	}
	if repository.commitsDrained == nil {
		repository.commitsDrained = make(chan struct{})
	}
	drained := repository.commitsDrained
	repository.mu.Unlock()

	for _, cancelCommit := range cancels {
		cancelCommit()
	}
	select {
	case <-drained:
		return emptyServingQuota(), nil
	case <-ctx.Done():
		return app.QuotaSnapshot{}, ctx.Err()
	}
}

func (repository *ServingRepository) Commit(ctx context.Context, request app.QuotaCommitRequest) (app.QuotaCommitResult, error) {
	if repository == nil || isNilQuotaRepository(repository.repository) || ctx == nil {
		return app.QuotaCommitResult{}, ErrQuotaUnavailable
	}
	if err := ctx.Err(); err != nil {
		return app.QuotaCommitResult{}, err
	}
	commitCtx, cancel := context.WithCancel(ctx)
	repository.mu.Lock()
	if repository.fallback || repository.latching {
		repository.mu.Unlock()
		cancel()
		return app.QuotaCommitResult{}, ErrQuotaUnavailable
	}
	if repository.activeCommits == nil {
		repository.activeCommits = make(map[uint64]context.CancelFunc)
	}
	id := repository.nextCommitID
	repository.nextCommitID++
	repository.activeCommits[id] = cancel
	repository.mu.Unlock()

	defer func() {
		cancel()
		repository.mu.Lock()
		delete(repository.activeCommits, id)
		if len(repository.activeCommits) == 0 {
			if repository.latching && !repository.fallback {
				repository.fallback = true
				repository.latching = false
				if repository.unavailable < math.MaxUint64 {
					repository.unavailable++
				}
			}
			if repository.commitsDrained != nil {
				close(repository.commitsDrained)
				repository.commitsDrained = nil
			}
		}
		repository.mu.Unlock()
	}()

	if commitCtx.Err() != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return app.QuotaCommitResult{}, ctxErr
		}
		return app.QuotaCommitResult{}, ErrQuotaUnavailable
	}
	result, err := repository.repository.Commit(commitCtx, request)
	if err != nil && ctx.Err() == nil && commitCtx.Err() != nil {
		return app.QuotaCommitResult{}, ErrQuotaUnavailable
	}
	return result, err
}

func (repository *ServingRepository) ExecutionObservations() app.ExecutionObservationSnapshot {
	snapshot := app.EmptyExecutionObservationSnapshot()
	if repository == nil {
		return snapshot
	}
	repository.mu.Lock()
	unavailable := repository.unavailable
	repository.mu.Unlock()
	if unavailable > 0 {
		snapshot.Counts = append(snapshot.Counts, app.ExecutionObservationCount{Kind: app.ExecutionObservationQuotaCache, Fact: "unavailable", Stage: app.ExecutionObservationObserved, Count: unavailable})
	}
	return snapshot
}

// FallbackActive reports the permanent serving-only write latch. Transient
// empty reads leave it false, so the next Load can recover normally.
func (repository *ServingRepository) FallbackActive() bool {
	if repository == nil {
		return false
	}
	repository.mu.Lock()
	fallback := repository.fallback
	repository.mu.Unlock()
	return fallback
}
