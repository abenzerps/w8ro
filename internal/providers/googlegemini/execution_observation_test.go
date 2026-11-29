package googlegemini

import (
	"math"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
)

func TestExecutionObservationCountersSaturateAndSnapshotsDetach(t *testing.T) {
	store := &executionObservationStore{}
	store.recordPostFinish(executionObservationBytes, math.MaxUint64)
	store.recordPostFinish(executionObservationBytes, 1)
	store.recordInternalFailure(
		app.ExecutionFailureInvalidRequest,
		executionInternalFailureUndeclaredTool,
	)
	first := store.snapshot()
	assertExecutionObservationCount(t, first, app.ExecutionObservationPersonalPostFinish,
		app.ExecutionObservationBytes, app.ExecutionObservationObserved, math.MaxUint64)
	assertExecutionObservationCount(t, first, app.ExecutionObservationInternalFailure,
		app.ExecutionObservationFact(app.ExecutionFailureInvalidRequest),
		app.ExecutionObservationUndeclaredTool, 1)
	first.Counts[0].Count = 1
	second := store.snapshot()
	assertExecutionObservationCount(t, second, app.ExecutionObservationPersonalPostFinish,
		app.ExecutionObservationBytes, app.ExecutionObservationObserved, math.MaxUint64)
}

// This is a conservative producer inventory, not the broader validator's
// Cartesian universe. It includes defensive paths as well as normal failures.
func TestExecutionProducerTupleCapacity(t *testing.T) {
	store := &executionObservationStore{}
	ambiguous := app.ExecutionFailureAmbiguousTransport
	invalid := app.ExecutionFailureInvalidRequest
	started := app.ExecutionFailureResponseStarted
	cancelled := app.ExecutionFailureCancellation
	httpFacts := []app.ExecutionFailureFact{app.ExecutionFailureRateLimited, app.ExecutionFailureDefinitiveAuthRejection, app.ExecutionFailureDefinitivePreExecutionUnavailable, app.ExecutionFailurePermissionDenied, invalid, ambiguous}
	stages := map[executionInternalFailureStage][]app.ExecutionFailureFact{
		executionInternalFailureProviderError:                  httpFacts,
		executionInternalFailureTranslateEvent:                 {ambiguous},
		executionInternalFailureContinuation:                   {ambiguous, invalid},
		executionInternalFailureUndeclaredTool:                 {ambiguous},
		executionInternalFailureToolConstruction:               {ambiguous},
		executionInternalFailureMissingFinish:                  {ambiguous},
		executionInternalFailureConsumer:                       {started},
		executionInternalFailureContext:                        {cancelled, started},
		executionInternalFailurePostFinishTool:                 {ambiguous},
		executionInternalFailureContinuationDuplicatePublicID:  {invalid},
		executionInternalFailureContinuationResultUnresolved:   {invalid},
		executionInternalFailureContinuationResultDuplicate:    {invalid},
		executionInternalFailureContinuationUnconsumedResolved: {invalid},
		executionInternalFailureContinuationNameMismatch:       {invalid},
		executionInternalFailureContinuationUnavailable:        {invalid},
		executionInternalFailureContextLengthExceeded:          {invalid},
		executionInternalFailureInvalidImage:                   {invalid},
		executionInternalFailureImageURLUnsupported:            {invalid},
		executionInternalFailureTranslationInputInvalid:        {invalid},
		executionInternalFailureTranslationToolContent:         {invalid},
		executionInternalFailureTranslationRole:                {invalid},
		executionInternalFailureTranslationEmptyContents:       {invalid},
		executionInternalFailureTranslationToolSchema:          {invalid},
		executionInternalFailureTranslationMarshal:             {invalid},
		executionInternalFailureStreamAborted:                  {ambiguous},
		executionInternalFailureEventTranslationPostFinish:     {ambiguous},
		executionInternalFailureEventTranslationUnexpectedKind: {ambiguous},
		executionInternalFailureProjectLoadHTTPFailure:         append(append([]app.ExecutionFailureFact{}, httpFacts...), cancelled),
		executionInternalFailureProjectLoadTransport:           {ambiguous, cancelled, app.ExecutionFailureDefinitivePreExecutionUnavailable},
		executionInternalFailureProjectLoadReadOverflow:        {ambiguous, cancelled},
		executionInternalFailureProjectLoadDecode:              {ambiguous},
		executionInternalFailureExecutionHTTPFailure:           append(append([]app.ExecutionFailureFact{}, httpFacts...), cancelled),
		executionInternalFailureExecutionPostTransport:         {ambiguous, cancelled, app.ExecutionFailureDefinitivePreExecutionUnavailable},
		executionInternalFailureIdleTimeout:                    {ambiguous, started},
	}
	for stage, facts := range stages {
		for _, fact := range facts {
			store.recordInternalFailure(fact, stage)
		}
	}
	for kind := executionObservationKind(0); kind < executionObservationKindCount; kind++ {
		store.recordPostFinish(kind, math.MaxUint64)
	}
	for kind := executionResponseShapeKind(0); kind < executionResponseShapeKindCount; kind++ {
		store.recordResponseShape(kind)
	}
	for kind := executionContinuationKind(0); kind < executionContinuationKindCount; kind++ {
		store.recordContinuation(kind)
	}
	for _, fact := range []app.ExecutionObservationFact{app.ExecutionObservationCacheHit, app.ExecutionObservationCacheMiss, app.ExecutionObservationCacheRefresh, app.ExecutionObservationCacheInvalidated} {
		store.recordProjectCache(fact)
	}
	for _, fact := range []app.ExecutionObservationFact{"transient", "capacity", "quota", "auth", "permission"} {
		store.recordFailureClass(fact)
	}
	snapshot := store.snapshot()
	// App's failover producer contributes five additional executor tuples.
	for _, fact := range append(append([]app.ExecutionFailureFact{}, httpFacts[:3]...), app.ExecutionFailureModelNotEntitled, app.ExecutionFailureAccountRestricted) {
		snapshot.Counts = append(snapshot.Counts, app.ExecutionObservationCount{Kind: app.ExecutionObservationFailover, Fact: app.ExecutionObservationFact(fact), Stage: app.ExecutionObservationObserved, Count: math.MaxUint64})
	}
	for _, fact := range []app.ExecutionObservationFact{"transient", "capacity", "auth_refresh"} {
		snapshot.Counts = append(snapshot.Counts, app.ExecutionObservationCount{Kind: app.ExecutionObservationRetry, Fact: fact, Stage: app.ExecutionObservationObserved, Count: math.MaxUint64})
	}
	snapshot.Counts = append(snapshot.Counts, app.ExecutionObservationCount{Kind: app.ExecutionObservationQuotaCache, Fact: "unavailable", Stage: app.ExecutionObservationObserved, Count: math.MaxUint64})
	if len(snapshot.Counts) != 94 || snapshot.Validate() != nil {
		t.Fatalf("producer upper bound=%d, validation=%v", len(snapshot.Counts), snapshot.Validate())
	}
	t.Logf("conservative reachable executor tuples: %d < 128 (internal=59, post_finish=11, shape=3, continuation=3, cache=4, failover=5, class=5, retry=3, quota=1)", len(snapshot.Counts))
}

func TestExecutionObservationStoreNilReceiverRecordProjectCacheIsSafe(t *testing.T) {
	var store *executionObservationStore
	for _, fact := range []app.ExecutionObservationFact{
		app.ExecutionObservationCacheHit,
		app.ExecutionObservationCacheMiss,
		app.ExecutionObservationCacheRefresh,
		app.ExecutionObservationCacheInvalidated,
	} {
		store.recordProjectCache(fact)
	}
}
