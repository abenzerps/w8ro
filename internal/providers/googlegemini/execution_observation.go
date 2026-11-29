package googlegemini

import (
	"math"
	"sync"

	"github.com/abenzerps/w8ro/internal/app"
)

type executionObservationKind uint8

const (
	executionObservationResponses executionObservationKind = iota
	executionObservationChunks
	executionObservationBytes
	executionObservationUsageForwarded
	executionObservationContentDropped
	executionObservationDuplicateFinishDropped
	executionObservationNoEvent
	executionObservationToolRejected
	executionObservationTranslationRejected
	executionObservationProviderErrorRejected
	executionObservationBudgetExhausted
	executionObservationKindCount
)

type executionResponseShapeKind uint8

const (
	executionResponseShapeContentProduced executionResponseShapeKind = iota
	executionResponseShapeThoughtOnlySuppressed
	executionResponseShapeEmptyNoParts
	executionResponseShapeKindCount
)

type executionContinuationKind uint8

const (
	executionContinuationFallbackSignature executionContinuationKind = iota
	executionContinuationSyntheticUpstreamID
	executionContinuationUnsigned
	executionContinuationKindCount
)

type executionInternalFailureStage uint8

const (
	executionInternalFailureProviderError executionInternalFailureStage = iota
	executionInternalFailureTranslateEvent
	executionInternalFailureContinuation
	executionInternalFailureUndeclaredTool
	executionInternalFailureToolConstruction
	executionInternalFailureMissingFinish
	executionInternalFailureConsumer
	executionInternalFailureContext
	executionInternalFailurePostFinishTool
	executionInternalFailureContinuationDuplicatePublicID
	executionInternalFailureContinuationResultUnresolved
	executionInternalFailureContinuationResultDuplicate
	executionInternalFailureContinuationUnconsumedResolved
	executionInternalFailureContinuationNameMismatch
	executionInternalFailureContinuationUnavailable
	executionInternalFailureContextLengthExceeded
	executionInternalFailureInvalidImage
	executionInternalFailureImageURLUnsupported
	executionInternalFailureTranslationInputInvalid
	executionInternalFailureTranslationToolContent
	executionInternalFailureTranslationRole
	executionInternalFailureTranslationEmptyContents
	executionInternalFailureTranslationToolSchema
	executionInternalFailureTranslationMarshal
	executionInternalFailureStreamAborted
	executionInternalFailureEventTranslationPostFinish
	executionInternalFailureEventTranslationUnexpectedKind
	executionInternalFailureProjectLoadHTTPFailure
	executionInternalFailureProjectLoadTransport
	executionInternalFailureProjectLoadReadOverflow
	executionInternalFailureProjectLoadDecode
	executionInternalFailureExecutionHTTPFailure
	executionInternalFailureExecutionPostTransport
	executionInternalFailureIdleTimeout
	executionInternalFailureStageCount
)

type executionFailureFactIndex uint8

const (
	executionFailureRateLimited executionFailureFactIndex = iota
	executionFailureDefinitiveAuthRejection
	executionFailureDefinitivePreExecutionUnavailable
	executionFailurePermissionDenied
	executionFailureInvalidRequest
	executionFailureUnsupportedModel
	executionFailureAmbiguousTransport
	executionFailureResponseStarted
	executionFailureCancellation
	executionFailureFactCount
)

type executionObservationStore struct {
	mu               sync.Mutex
	postFinish       [executionObservationKindCount]uint64
	internalFailures [executionFailureFactCount][executionInternalFailureStageCount]uint64
	responseShape    [executionResponseShapeKindCount]uint64
	continuation     [executionContinuationKindCount]uint64
	projectCache     [4]uint64
	failureClasses   [5]uint64
}

func (store *executionObservationStore) recordPostFinish(kind executionObservationKind, count uint64) {
	if store == nil || kind >= executionObservationKindCount || count == 0 {
		return
	}
	store.mu.Lock()
	store.postFinish[kind] = saturatingExecutionObservationAdd(store.postFinish[kind], count)
	store.mu.Unlock()
}

func (store *executionObservationStore) recordInternalFailure(
	fact app.ExecutionFailureFact,
	stage executionInternalFailureStage,
) {
	index, ok := executionFailureFactObservationIndex(fact)
	if store == nil || !ok || stage >= executionInternalFailureStageCount {
		return
	}
	store.mu.Lock()
	store.internalFailures[index][stage] = saturatingExecutionObservationAdd(
		store.internalFailures[index][stage],
		1,
	)
	store.mu.Unlock()
}

func (store *executionObservationStore) recordResponseShape(kind executionResponseShapeKind) {
	if store == nil || kind >= executionResponseShapeKindCount {
		return
	}
	store.mu.Lock()
	store.responseShape[kind] = saturatingExecutionObservationAdd(store.responseShape[kind], 1)
	store.mu.Unlock()
}

func (store *executionObservationStore) recordContinuation(kind executionContinuationKind) {
	if store == nil || kind >= executionContinuationKindCount {
		return
	}
	store.mu.Lock()
	store.continuation[kind] = saturatingExecutionObservationAdd(store.continuation[kind], 1)
	store.mu.Unlock()
}

func (store *executionObservationStore) recordProjectCache(fact app.ExecutionObservationFact) {
	if store == nil {
		return
	}
	var index int
	switch fact {
	case app.ExecutionObservationCacheHit:
		index = 0
	case app.ExecutionObservationCacheMiss:
		index = 1
	case app.ExecutionObservationCacheRefresh:
		index = 2
	case app.ExecutionObservationCacheInvalidated:
		index = 3
	default:
		return
	}
	store.mu.Lock()
	store.projectCache[index] = saturatingExecutionObservationAdd(store.projectCache[index], 1)
	store.mu.Unlock()
}

func (store *executionObservationStore) snapshot() app.ExecutionObservationSnapshot {
	result := app.EmptyExecutionObservationSnapshot()
	if store == nil {

		return result
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	for kind, count := range store.postFinish {
		if count == 0 {
			continue
		}
		fact, stage := postFinishObservationName(executionObservationKind(kind))
		result.Counts = append(result.Counts, app.ExecutionObservationCount{
			Kind: app.ExecutionObservationPersonalPostFinish, Fact: fact, Stage: stage, Count: count,
		})
	}
	for factIndex, stages := range store.internalFailures {
		fact := executionObservationFailureFact(executionFailureFactIndex(factIndex))
		for stageIndex, count := range stages {
			if count == 0 {
				continue
			}
			result.Counts = append(result.Counts, app.ExecutionObservationCount{
				Kind: app.ExecutionObservationInternalFailure, Fact: app.ExecutionObservationFact(fact),
				Stage: executionInternalFailureStageName(executionInternalFailureStage(stageIndex)),
				Count: count,
			})
		}
	}
	for kind, count := range store.responseShape {
		if count == 0 {
			continue
		}
		fact, stage := responseShapeObservationName(executionResponseShapeKind(kind))
		result.Counts = append(result.Counts, app.ExecutionObservationCount{
			Kind: app.ExecutionObservationResponseShape, Fact: fact, Stage: stage, Count: count,
		})
	}
	for kind, count := range store.continuation {
		if count == 0 {
			continue
		}
		fact := continuationObservationFact(executionContinuationKind(kind))
		result.Counts = append(result.Counts, app.ExecutionObservationCount{
			Kind: app.ExecutionObservationContinuationDecision, Fact: fact,
			Stage: app.ExecutionObservationTolerated, Count: count,
		})
	}
	for index, count := range store.projectCache {
		if count > 0 {
			fact := [...]app.ExecutionObservationFact{app.ExecutionObservationCacheHit, app.ExecutionObservationCacheMiss, app.ExecutionObservationCacheRefresh, app.ExecutionObservationCacheInvalidated}[index]
			result.Counts = append(result.Counts, app.ExecutionObservationCount{Kind: app.ExecutionObservationProjectCache, Fact: fact, Stage: app.ExecutionObservationObserved, Count: count})
		}
	}
	for index, count := range store.failureClasses {
		if count > 0 {
			result.Counts = append(result.Counts, app.ExecutionObservationCount{Kind: app.ExecutionObservationFailureClass, Fact: []app.ExecutionObservationFact{"transient", "capacity", "quota", "auth", "permission"}[index], Stage: app.ExecutionObservationObserved, Count: count})
		}
	}
	return result
}

func saturatingExecutionObservationAdd(current, additional uint64) uint64 {
	if additional > math.MaxUint64-current {
		return math.MaxUint64
	}
	return current + additional
}

func postFinishObservationName(
	kind executionObservationKind,
) (app.ExecutionObservationFact, app.ExecutionObservationStage) {
	switch kind {
	case executionObservationResponses:
		return app.ExecutionObservationResponses, app.ExecutionObservationObserved
	case executionObservationChunks:
		return app.ExecutionObservationChunks, app.ExecutionObservationObserved
	case executionObservationBytes:
		return app.ExecutionObservationBytes, app.ExecutionObservationObserved
	case executionObservationUsageForwarded:
		return app.ExecutionObservationUsageForwarded, app.ExecutionObservationTolerated
	case executionObservationContentDropped:
		return app.ExecutionObservationContentDropped, app.ExecutionObservationTolerated
	case executionObservationDuplicateFinishDropped:
		return app.ExecutionObservationDuplicateFinishDropped, app.ExecutionObservationTolerated
	case executionObservationNoEvent:
		return app.ExecutionObservationNoEvent, app.ExecutionObservationTolerated
	case executionObservationToolRejected:
		return app.ExecutionObservationToolRejected, app.ExecutionObservationRejected
	case executionObservationTranslationRejected:
		return app.ExecutionObservationTranslationRejected, app.ExecutionObservationRejected
	case executionObservationProviderErrorRejected:
		return app.ExecutionObservationProviderErrorRejected, app.ExecutionObservationRejected
	case executionObservationBudgetExhausted:
		return app.ExecutionObservationBudgetExhausted, app.ExecutionObservationBoundedStop
	default:
		return "", ""
	}
}

func responseShapeObservationName(
	kind executionResponseShapeKind,
) (app.ExecutionObservationFact, app.ExecutionObservationStage) {
	switch kind {
	case executionResponseShapeContentProduced:
		return app.ExecutionObservationContentProduced, app.ExecutionObservationObserved
	case executionResponseShapeThoughtOnlySuppressed:
		return app.ExecutionObservationThoughtOnlySuppressed, app.ExecutionObservationObserved
	case executionResponseShapeEmptyNoParts:
		return app.ExecutionObservationEmptyNoParts, app.ExecutionObservationObserved
	default:
		return "", ""
	}
}

func continuationObservationFact(kind executionContinuationKind) app.ExecutionObservationFact {
	switch kind {
	case executionContinuationFallbackSignature:
		return app.ExecutionObservationFallbackSignature
	case executionContinuationSyntheticUpstreamID:
		return app.ExecutionObservationSyntheticUpstreamID
	case executionContinuationUnsigned:
		return app.ExecutionObservationUnsignedContinuation
	default:
		return ""
	}
}

func executionFailureFactObservationIndex(
	fact app.ExecutionFailureFact,
) (executionFailureFactIndex, bool) {
	switch fact {
	case app.ExecutionFailureRateLimited:
		return executionFailureRateLimited, true
	case app.ExecutionFailureDefinitiveAuthRejection:
		return executionFailureDefinitiveAuthRejection, true
	case app.ExecutionFailureDefinitivePreExecutionUnavailable:
		return executionFailureDefinitivePreExecutionUnavailable, true
	case app.ExecutionFailurePermissionDenied:
		return executionFailurePermissionDenied, true
	case app.ExecutionFailureInvalidRequest:
		return executionFailureInvalidRequest, true
	case app.ExecutionFailureUnsupportedModel:
		return executionFailureUnsupportedModel, true
	case app.ExecutionFailureAmbiguousTransport:
		return executionFailureAmbiguousTransport, true
	case app.ExecutionFailureResponseStarted:
		return executionFailureResponseStarted, true
	case app.ExecutionFailureCancellation:
		return executionFailureCancellation, true
	default:
		return 0, false
	}
}

func executionObservationFailureFact(index executionFailureFactIndex) app.ExecutionFailureFact {
	switch index {
	case executionFailureRateLimited:
		return app.ExecutionFailureRateLimited
	case executionFailureDefinitiveAuthRejection:
		return app.ExecutionFailureDefinitiveAuthRejection
	case executionFailureDefinitivePreExecutionUnavailable:
		return app.ExecutionFailureDefinitivePreExecutionUnavailable
	case executionFailurePermissionDenied:
		return app.ExecutionFailurePermissionDenied
	case executionFailureInvalidRequest:
		return app.ExecutionFailureInvalidRequest
	case executionFailureUnsupportedModel:
		return app.ExecutionFailureUnsupportedModel
	case executionFailureResponseStarted:
		return app.ExecutionFailureResponseStarted
	case executionFailureCancellation:
		return app.ExecutionFailureCancellation
	default:
		return app.ExecutionFailureAmbiguousTransport
	}
}

func executionInternalFailureStageName(stage executionInternalFailureStage) app.ExecutionObservationStage {
	switch stage {
	case executionInternalFailureIdleTimeout:
		return app.ExecutionObservationIdleTimeout
	case executionInternalFailureProviderError:
		return app.ExecutionObservationProviderError
	case executionInternalFailureTranslateEvent:
		return app.ExecutionObservationTranslateEvent
	case executionInternalFailureContinuation:
		return app.ExecutionObservationContinuation
	case executionInternalFailureUndeclaredTool:
		return app.ExecutionObservationUndeclaredTool
	case executionInternalFailureToolConstruction:
		return app.ExecutionObservationToolConstruction
	case executionInternalFailureMissingFinish:
		return app.ExecutionObservationMissingFinish
	case executionInternalFailureConsumer:
		return app.ExecutionObservationConsumer
	case executionInternalFailureContext:
		return app.ExecutionObservationContext
	case executionInternalFailurePostFinishTool:
		return app.ExecutionObservationPostFinishTool
	case executionInternalFailureContinuationDuplicatePublicID:
		return app.ExecutionObservationContinuationDuplicatePublicID
	case executionInternalFailureContinuationResultUnresolved:
		return app.ExecutionObservationContinuationResultUnresolved
	case executionInternalFailureContinuationResultDuplicate:
		return app.ExecutionObservationContinuationResultDuplicate
	case executionInternalFailureContinuationUnconsumedResolved:
		return app.ExecutionObservationContinuationUnconsumedResolved
	case executionInternalFailureContinuationNameMismatch:
		return app.ExecutionObservationContinuationNameMismatch
	case executionInternalFailureContinuationUnavailable:
		return app.ExecutionObservationContinuationUnavailable
	case executionInternalFailureContextLengthExceeded:
		return app.ExecutionObservationContextLengthExceeded
	case executionInternalFailureInvalidImage:
		return app.ExecutionObservationInvalidImage
	case executionInternalFailureImageURLUnsupported:
		return app.ExecutionObservationImageURLUnsupported
	case executionInternalFailureTranslationInputInvalid:
		return app.ExecutionObservationTranslationInputInvalid
	case executionInternalFailureTranslationToolContent:
		return app.ExecutionObservationTranslationToolContent
	case executionInternalFailureTranslationRole:
		return app.ExecutionObservationTranslationRole
	case executionInternalFailureTranslationEmptyContents:
		return app.ExecutionObservationTranslationEmptyContents
	case executionInternalFailureTranslationToolSchema:
		return app.ExecutionObservationTranslationToolSchema
	case executionInternalFailureTranslationMarshal:
		return app.ExecutionObservationTranslationMarshal
	case executionInternalFailureStreamAborted:
		return app.ExecutionObservationStreamAborted
	case executionInternalFailureEventTranslationPostFinish:
		return app.ExecutionObservationEventTranslationPostFinish
	case executionInternalFailureEventTranslationUnexpectedKind:
		return app.ExecutionObservationEventTranslationUnexpectedKind
	case executionInternalFailureProjectLoadHTTPFailure:
		return app.ExecutionObservationProjectLoadHTTPFailure
	case executionInternalFailureProjectLoadTransport:
		return app.ExecutionObservationProjectLoadTransport
	case executionInternalFailureProjectLoadReadOverflow:
		return app.ExecutionObservationProjectLoadReadOverflow
	case executionInternalFailureProjectLoadDecode:
		return app.ExecutionObservationProjectLoadDecode
	case executionInternalFailureExecutionHTTPFailure:
		return app.ExecutionObservationExecutionHTTPFailure
	case executionInternalFailureExecutionPostTransport:
		return app.ExecutionObservationExecutionPostTransport
	default:
		return ""
	}
}

func (store *executionObservationStore) recordFailureClass(fact app.ExecutionObservationFact) {
	if store == nil {
		return
	}
	var index int
	switch fact {
	case "transient":
		index = 0
	case "capacity":
		index = 1
	case "quota":
		index = 2
	case "auth":
		index = 3
	case "permission":
		index = 4
	default:
		return
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	store.failureClasses[index] = saturatingExecutionObservationAdd(store.failureClasses[index], 1)
}
