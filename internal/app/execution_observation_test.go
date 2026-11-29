package app

import (
	"encoding/json"
	"math"
	"sort"
	"testing"
)

func TestExecutionObservationSnapshotValidationIsClosedAndBounded(t *testing.T) {
	valid := ExecutionObservationSnapshot{
		SchemaVersion: ExecutionObservationSchemaVersion,
		Counts: []ExecutionObservationCount{
			{
				Kind: ExecutionObservationPersonalPostFinish, Fact: ExecutionObservationContentDropped,
				Stage: ExecutionObservationTolerated, Count: 1,
			},
			{
				Kind:  ExecutionObservationInternalFailure,
				Fact:  ExecutionObservationFact(ExecutionFailureInvalidRequest),
				Stage: ExecutionObservationUndeclaredTool, Count: 2,
			},
			{
				Kind:  ExecutionObservationGatewayPreExecution,
				Fact:  ExecutionObservationGatewayRejected,
				Stage: ExecutionObservationAuthorization, Count: 1,
			},
			{
				Kind:   ExecutionObservationGatewayPreExecution,
				Fact:   ExecutionObservationGatewayRejected,
				Stage:  ExecutionObservationRequestDecode,
				Reason: ExecutionObservationReasonMethodNotAllowed, Count: 1,
			},
		},
	}
	if valid.Validate() != nil {
		t.Fatal("valid execution observation snapshot was rejected")
	}

	tests := []struct {
		name     string
		snapshot ExecutionObservationSnapshot
	}{
		{name: "zero", snapshot: ExecutionObservationSnapshot{}},
		{
			name:     "nil_counts",
			snapshot: ExecutionObservationSnapshot{SchemaVersion: ExecutionObservationSchemaVersion},
		},
		{
			name: "unknown_kind",
			snapshot: ExecutionObservationSnapshot{
				SchemaVersion: ExecutionObservationSchemaVersion,
				Counts: []ExecutionObservationCount{
					{Kind: "unknown", Fact: ExecutionObservationContentDropped, Stage: ExecutionObservationTolerated, Count: 1},
				},
			},
		},
		{
			name: "unknown_fact",
			snapshot: ExecutionObservationSnapshot{
				SchemaVersion: ExecutionObservationSchemaVersion,
				Counts: []ExecutionObservationCount{
					{Kind: ExecutionObservationPersonalPostFinish, Fact: "unknown", Stage: ExecutionObservationTolerated, Count: 1},
				},
			},
		},
		{
			name: "invalid_fact-stage_pair",
			snapshot: ExecutionObservationSnapshot{
				SchemaVersion: ExecutionObservationSchemaVersion,
				Counts: []ExecutionObservationCount{
					{Kind: ExecutionObservationPersonalPostFinish, Fact: ExecutionObservationContentDropped, Stage: ExecutionObservationObserved, Count: 1},
				},
			},
		},
		{
			name: "continuation_unknown_fact",
			snapshot: ExecutionObservationSnapshot{
				SchemaVersion: ExecutionObservationSchemaVersion,
				Counts: []ExecutionObservationCount{
					{Kind: ExecutionObservationContinuationDecision, Fact: ExecutionObservationResponses, Stage: ExecutionObservationTolerated, Count: 1},
				},
			},
		},
		{
			name: "continuation_invalid_stage",
			snapshot: ExecutionObservationSnapshot{
				SchemaVersion: ExecutionObservationSchemaVersion,
				Counts: []ExecutionObservationCount{
					{Kind: ExecutionObservationContinuationDecision, Fact: ExecutionObservationFallbackSignature, Stage: ExecutionObservationObserved, Count: 1},
				},
			},
		},
		{
			name: "failover_unknown_fact",
			snapshot: ExecutionObservationSnapshot{
				SchemaVersion: ExecutionObservationSchemaVersion,
				Counts: []ExecutionObservationCount{
					{Kind: ExecutionObservationFailover, Fact: ExecutionObservationResponses, Stage: ExecutionObservationObserved, Count: 1},
				},
			},
		},
		{
			name: "failover_invalid_stage",
			snapshot: ExecutionObservationSnapshot{
				SchemaVersion: ExecutionObservationSchemaVersion,
				Counts: []ExecutionObservationCount{
					{Kind: ExecutionObservationFailover, Fact: ExecutionObservationFact(ExecutionFailureRateLimited), Stage: ExecutionObservationTolerated, Count: 1},
				},
			},
		},
		{
			name: "failover_unreachable_fact",
			snapshot: ExecutionObservationSnapshot{
				SchemaVersion: ExecutionObservationSchemaVersion,
				Counts: []ExecutionObservationCount{
					{Kind: ExecutionObservationFailover, Fact: ExecutionObservationFact(ExecutionFailurePermissionDenied), Stage: ExecutionObservationObserved, Count: 1},
				},
			},
		},
		{
			name: "gateway_cross_pair",
			snapshot: ExecutionObservationSnapshot{
				SchemaVersion: ExecutionObservationSchemaVersion,
				Counts: []ExecutionObservationCount{
					{Kind: ExecutionObservationGatewayPreExecution, Fact: ExecutionObservationResponses, Stage: ExecutionObservationAuthorization, Count: 1},
				},
			},
		},
		{
			name: "gateway_unknown_stage",
			snapshot: ExecutionObservationSnapshot{
				SchemaVersion: ExecutionObservationSchemaVersion,
				Counts: []ExecutionObservationCount{
					{Kind: ExecutionObservationGatewayPreExecution, Fact: ExecutionObservationGatewayRejected, Stage: "unknown", Count: 1},
				},
			},
		},
		{
			name: "request_decode_missing_reason",
			snapshot: ExecutionObservationSnapshot{
				SchemaVersion: ExecutionObservationSchemaVersion,
				Counts: []ExecutionObservationCount{
					{Kind: ExecutionObservationGatewayPreExecution, Fact: ExecutionObservationGatewayRejected, Stage: ExecutionObservationRequestDecode, Count: 1},
				},
			},
		},
		{
			name: "request_decode_unknown_reason",
			snapshot: ExecutionObservationSnapshot{
				SchemaVersion: ExecutionObservationSchemaVersion,
				Counts: []ExecutionObservationCount{
					{Kind: ExecutionObservationGatewayPreExecution, Fact: ExecutionObservationGatewayRejected, Stage: ExecutionObservationRequestDecode, Reason: "unknown_reason", Count: 1},
				},
			},
		},
		{
			name: "non_decode_stage_with_reason",
			snapshot: ExecutionObservationSnapshot{
				SchemaVersion: ExecutionObservationSchemaVersion,
				Counts: []ExecutionObservationCount{
					{Kind: ExecutionObservationGatewayPreExecution, Fact: ExecutionObservationGatewayRejected, Stage: ExecutionObservationAuthorization, Reason: ExecutionObservationReasonMethodNotAllowed, Count: 1},
				},
			},
		},
		{
			name: "zero_count",
			snapshot: ExecutionObservationSnapshot{
				SchemaVersion: ExecutionObservationSchemaVersion,
				Counts: []ExecutionObservationCount{
					{Kind: ExecutionObservationPersonalPostFinish, Fact: ExecutionObservationContentDropped, Stage: ExecutionObservationTolerated, Count: 0},
				},
			},
		},
		{
			name: "duplicate_4_tuple",
			snapshot: ExecutionObservationSnapshot{
				SchemaVersion: ExecutionObservationSchemaVersion,
				Counts:        []ExecutionObservationCount{valid.Counts[0], valid.Counts[0]},
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if test.snapshot.Validate() == nil {
				t.Fatal("invalid execution observation snapshot was accepted")
			}
		})
	}
}

func TestEmptyExecutionObservationSnapshotIsDetachedAndValid(t *testing.T) {
	first := EmptyExecutionObservationSnapshot()
	second := EmptyExecutionObservationSnapshot()
	first.Counts = append(first.Counts, ExecutionObservationCount{
		Kind: ExecutionObservationPersonalPostFinish, Fact: ExecutionObservationResponses,
		Stage: ExecutionObservationObserved, Count: 1,
	})
	if len(second.Counts) != 0 || second.Validate() != nil {
		t.Fatal("empty execution observation snapshots share mutable state")
	}
}

func TestExecutionObservationSnapshot_AllReachableTuples(t *testing.T) {
	internalFailureFacts := []ExecutionFailureFact{
		ExecutionFailureRateLimited,
		ExecutionFailureDefinitiveAuthRejection,
		ExecutionFailureDefinitivePreExecutionUnavailable,
		ExecutionFailurePermissionDenied,
		ExecutionFailureInvalidRequest,
		ExecutionFailureUnsupportedModel,
		ExecutionFailureAmbiguousTransport,
		ExecutionFailureResponseStarted,
		ExecutionFailureCancellation,
	}

	preSSEStages := []ExecutionObservationStage{
		ExecutionObservationProjectLoadHTTPFailure,
		ExecutionObservationProjectLoadTransport,
		ExecutionObservationProjectLoadReadOverflow,
		ExecutionObservationProjectLoadDecode,
		ExecutionObservationExecutionHTTPFailure,
		ExecutionObservationExecutionPostTransport,
	}

	for _, fact := range internalFailureFacts {
		for _, stage := range preSSEStages {
			count := ExecutionObservationCount{
				Kind:  ExecutionObservationInternalFailure,
				Fact:  ExecutionObservationFact(fact),
				Stage: stage,
				Count: 1,
			}
			if err := count.Validate(); err != nil {
				t.Fatalf("reachable tuple (Kind=%s, Fact=%s, Stage=%s) failed validation: %v",
					count.Kind, count.Fact, count.Stage, err)
			}
		}
	}
}

func TestExecutionObservationSnapshot_CapacityAndSizeBound(t *testing.T) {
	// 1. Build capacity fixtures with the provider's internal failure facts.
	internalFailureFacts := []ExecutionFailureFact{
		ExecutionFailureRateLimited,
		ExecutionFailureDefinitiveAuthRejection,
		ExecutionFailureDefinitivePreExecutionUnavailable,
		ExecutionFailurePermissionDenied,
		ExecutionFailureInvalidRequest,
		ExecutionFailureUnsupportedModel,
		ExecutionFailureAmbiguousTransport,
		ExecutionFailureResponseStarted,
		ExecutionFailureCancellation,
	}
	allInternalFailureStages := []ExecutionObservationStage{
		ExecutionObservationIdleTimeout,
		ExecutionObservationProviderError,
		ExecutionObservationTranslateEvent,
		ExecutionObservationContinuation,
		ExecutionObservationUndeclaredTool,
		ExecutionObservationToolConstruction,
		ExecutionObservationMissingFinish,
		ExecutionObservationConsumer,
		ExecutionObservationContext,
		ExecutionObservationPostFinishTool,
		ExecutionObservationContinuationDuplicatePublicID,
		ExecutionObservationContinuationResultUnresolved,
		ExecutionObservationContinuationResultDuplicate,
		ExecutionObservationContinuationUnconsumedResolved,
		ExecutionObservationContinuationNameMismatch,
		ExecutionObservationContinuationUnavailable,
		ExecutionObservationContextLengthExceeded,
		ExecutionObservationInvalidImage,
		ExecutionObservationImageURLUnsupported,
		ExecutionObservationTranslationInputInvalid,
		ExecutionObservationTranslationToolContent,
		ExecutionObservationTranslationRole,
		ExecutionObservationTranslationEmptyContents,
		ExecutionObservationTranslationToolSchema,
		ExecutionObservationTranslationMarshal,
		ExecutionObservationStreamAborted,
		ExecutionObservationEventTranslationPostFinish,
		ExecutionObservationEventTranslationUnexpectedKind,
		ExecutionObservationProjectLoadHTTPFailure,
		ExecutionObservationProjectLoadTransport,
		ExecutionObservationProjectLoadReadOverflow,
		ExecutionObservationProjectLoadDecode,
		ExecutionObservationExecutionHTTPFailure,
		ExecutionObservationExecutionPostTransport,
	}
	personalPostFinishPairs := []struct {
		fact  ExecutionObservationFact
		stage ExecutionObservationStage
	}{
		{ExecutionObservationResponses, ExecutionObservationObserved},
		{ExecutionObservationChunks, ExecutionObservationObserved},
		{ExecutionObservationBytes, ExecutionObservationObserved},
		{ExecutionObservationUsageForwarded, ExecutionObservationTolerated},
		{ExecutionObservationContentDropped, ExecutionObservationTolerated},
		{ExecutionObservationDuplicateFinishDropped, ExecutionObservationTolerated},
		{ExecutionObservationNoEvent, ExecutionObservationTolerated},
		{ExecutionObservationToolRejected, ExecutionObservationRejected},
		{ExecutionObservationTranslationRejected, ExecutionObservationRejected},
		{ExecutionObservationProviderErrorRejected, ExecutionObservationRejected},
		{ExecutionObservationBudgetExhausted, ExecutionObservationBoundedStop},
	}
	responseShapePairs := []struct {
		fact  ExecutionObservationFact
		stage ExecutionObservationStage
	}{
		{ExecutionObservationContentProduced, ExecutionObservationObserved},
		{ExecutionObservationThoughtOnlySuppressed, ExecutionObservationObserved},
		{ExecutionObservationEmptyNoParts, ExecutionObservationObserved},
	}

	var allValidTuples []ExecutionObservationCount
	for _, fact := range internalFailureFacts {
		for _, stage := range allInternalFailureStages {
			allValidTuples = append(allValidTuples, ExecutionObservationCount{
				Kind:  ExecutionObservationInternalFailure,
				Fact:  ExecutionObservationFact(fact),
				Stage: stage,
				Count: math.MaxUint64,
			})
		}
	}
	for _, pair := range personalPostFinishPairs {
		allValidTuples = append(allValidTuples, ExecutionObservationCount{
			Kind:  ExecutionObservationPersonalPostFinish,
			Fact:  pair.fact,
			Stage: pair.stage,
			Count: math.MaxUint64,
		})
	}
	for _, pair := range responseShapePairs {
		allValidTuples = append(allValidTuples, ExecutionObservationCount{
			Kind:  ExecutionObservationResponseShape,
			Fact:  pair.fact,
			Stage: pair.stage,
			Count: math.MaxUint64,
		})
	}
	continuationFacts := []ExecutionObservationFact{
		ExecutionObservationFallbackSignature,
		ExecutionObservationSyntheticUpstreamID,
		ExecutionObservationUnsignedContinuation,
	}
	for _, fact := range continuationFacts {
		allValidTuples = append(allValidTuples, ExecutionObservationCount{
			Kind:  ExecutionObservationContinuationDecision,
			Fact:  fact,
			Stage: ExecutionObservationTolerated,
			Count: math.MaxUint64,
		})
	}
	failoverFacts := []ExecutionFailureFact{
		ExecutionFailureRateLimited,
		ExecutionFailureDefinitiveAuthRejection,
		ExecutionFailureDefinitivePreExecutionUnavailable,
		ExecutionFailureModelNotEntitled,
		ExecutionFailureAccountRestricted,
	}
	for _, fact := range failoverFacts {
		allValidTuples = append(allValidTuples, ExecutionObservationCount{
			Kind:  ExecutionObservationFailover,
			Fact:  ExecutionObservationFact(fact),
			Stage: ExecutionObservationObserved,
			Count: math.MaxUint64,
		})
	}

	for _, fact := range []ExecutionObservationFact{ExecutionObservationCacheHit, ExecutionObservationCacheMiss, ExecutionObservationCacheRefresh, ExecutionObservationCacheInvalidated} {
		allValidTuples = append(allValidTuples, ExecutionObservationCount{Kind: ExecutionObservationProjectCache, Fact: fact, Stage: ExecutionObservationObserved, Count: math.MaxUint64})
	}
	for kind, facts := range map[ExecutionObservationKind][]ExecutionObservationFact{ExecutionObservationFailureClass: {"transient", "capacity", "quota", "auth", "permission"}, ExecutionObservationRetry: {"transient", "capacity", "auth_refresh"}, ExecutionObservationQuotaCache: {"unavailable"}} {
		for _, fact := range facts {
			allValidTuples = append(allValidTuples, ExecutionObservationCount{Kind: kind, Fact: fact, Stage: ExecutionObservationObserved, Count: math.MaxUint64})
		}
	}
	const expectedExecutorTuples = 341
	if len(allValidTuples) != expectedExecutorTuples {
		t.Fatalf("expected exact %d executor fixture tuples, got %d", expectedExecutorTuples, len(allValidTuples))
	}
	rejectedInternal := ExecutionObservationCount{
		Kind:  ExecutionObservationInternalFailure,
		Fact:  ExecutionObservationFact(ExecutionFailureAccountRestricted),
		Stage: ExecutionObservationExecutionHTTPFailure,
		Count: 1,
	}
	if rejectedInternal.Validate() == nil {
		t.Fatal("internal_failure/account_restricted unexpectedly passed validation")
	}
	for _, tuple := range allValidTuples {
		if err := tuple.Validate(); err != nil {
			t.Fatalf("tuple %+v failed validation: %v", tuple, err)
		}
	}

	// 2. Sort all executor tuples deterministically by serialized byte length descending.
	type tupleSize struct {
		count          ExecutionObservationCount
		serializedJSON []byte
	}
	tupleSizes := make([]tupleSize, len(allValidTuples))
	for i, tuple := range allValidTuples {
		data, err := json.Marshal(tuple)
		if err != nil {
			t.Fatalf("failed to marshal tuple %+v: %v", tuple, err)
		}
		tupleSizes[i] = tupleSize{count: tuple, serializedJSON: data}
	}

	sort.Slice(tupleSizes, func(i, j int) bool {
		if len(tupleSizes[i].serializedJSON) != len(tupleSizes[j].serializedJSON) {
			return len(tupleSizes[i].serializedJSON) > len(tupleSizes[j].serializedJSON)
		}
		return string(tupleSizes[i].serializedJSON) < string(tupleSizes[j].serializedJSON)
	})

	// 3. Select the 128 largest executor fixtures and append every gateway tuple.
	counts128 := make([]ExecutionObservationCount, maxExecutorExecutionObservationCounts)
	for i := 0; i < maxExecutorExecutionObservationCounts; i++ {
		counts128[i] = tupleSizes[i].count
	}
	allRejectedReasons := []ExecutionObservationReason{
		ExecutionObservationReasonMethodNotAllowed,
		ExecutionObservationReasonQueryForbidden,
		ExecutionObservationReasonBodyMissing,
		ExecutionObservationReasonContentLengthZero,
		ExecutionObservationReasonContentLengthExceeded,
		ExecutionObservationReasonBodyReadInvalid,
		ExecutionObservationReasonJSONUnicodeInvalid,
		ExecutionObservationReasonJSONSyntaxOrDuplicate,
		ExecutionObservationReasonJSONRootNotObject,
		ExecutionObservationReasonTopLevelMissingRequired,
		ExecutionObservationReasonModelFieldNotString,
		ExecutionObservationReasonModelIDSyntaxInvalid,
		ExecutionObservationReasonToolsNotArray,
		ExecutionObservationReasonToolDeclarationShapeInvalid,
		ExecutionObservationReasonToolFunctionShapeInvalid,
		ExecutionObservationReasonToolNameMissingOrNotString,
		ExecutionObservationReasonToolDescriptionInvalid,
		ExecutionObservationReasonToolParametersInvalid,
		ExecutionObservationReasonToolNameSyntaxInvalid,
		ExecutionObservationReasonToolNameDuplicate,
		ExecutionObservationReasonToolSchemaInvalid,
		ExecutionObservationReasonToolDeclarationInvalid,
		ExecutionObservationReasonMessagesNotNonemptyArray,
		ExecutionObservationReasonMessageEnvelopeInvalid,
		ExecutionObservationReasonSystemMessageNotPrefix,
		ExecutionObservationReasonMessageRoleUnknown,
		ExecutionObservationReasonTextMessageInvalid,
		ExecutionObservationReasonAssistantMessageShapeInvalid,
		ExecutionObservationReasonAssistantToolCallInvalid,
		ExecutionObservationReasonToolResultInvalid,
		ExecutionObservationReasonGenerationParametersInvalid,
		ExecutionObservationReasonStreamNotBoolean,
		ExecutionObservationReasonStreamOptionsInvalid,
		ExecutionObservationReasonResponseFormatUnsupported,
		ExecutionObservationReasonToolSchemaUnsupported,
		ExecutionObservationReasonUnsupportedContent,
		ExecutionObservationReasonUnsupportedParameter,
		ExecutionObservationReasonUnclassified,
		ExecutionObservationReasonInvalidImage,
		ExecutionObservationReasonImageRoleUnsupported,
		ExecutionObservationReasonBodySizeExceeded,
	}
	if len(allRejectedReasons) != 41 {
		t.Fatalf("expected exact 41 rejected reasons, got %d", len(allRejectedReasons))
	}
	allIgnoredLabels := []ExecutionObservationReason{
		ExecutionObservationIgnoredParallelToolCalls,
		ExecutionObservationIgnoredUser,
		ExecutionObservationIgnoredStore,
		ExecutionObservationIgnoredSeed,
		ExecutionObservationIgnoredMetadata,
		ExecutionObservationIgnoredPromptCacheKey,
		ExecutionObservationIgnoredReasoning,
		ExecutionObservationIgnoredReasoningEffort,
		ExecutionObservationIgnoredN,
		ExecutionObservationIgnoredFrequencyPenalty,
		ExecutionObservationIgnoredPresencePenalty,
		ExecutionObservationIgnoredToolChoice,
		ExecutionObservationIgnoredReasoningContent,
		ExecutionObservationIgnoredReasoningDetails,
		ExecutionObservationIgnoredMessageName,
		ExecutionObservationIgnoredToolCallIndex,
		ExecutionObservationIgnoredToolCallExtra,
		ExecutionObservationIgnoredToolResultName,
		ExecutionObservationIgnoredCacheControl,
		ExecutionObservationIgnoredLogprobs,
		ExecutionObservationIgnoredTopLogprobs,
		ExecutionObservationIgnoredStop,
		ExecutionObservationIgnoredModalities,
		ExecutionObservationIgnoredStreamOptions,
		ExecutionObservationIgnoredNullOptional,
		ExecutionObservationIgnoredOther,
	}
	if len(allIgnoredLabels) != 26 {
		t.Fatalf("expected exact 26 ignored labels, got %d", len(allIgnoredLabels))
	}
	allMappedLabels := []ExecutionObservationReason{
		ExecutionObservationMappedDeveloperRole,
		ExecutionObservationMappedTextParts,
		ExecutionObservationMappedToolResultText,
		ExecutionObservationMappedEmptyText,
		ExecutionObservationMappedEmptyMessage,
		ExecutionObservationMappedEmptyTools,
		ExecutionObservationMappedUndeclaredHistory,
		ExecutionObservationMappedToolParametersGone,
	}
	if len(allMappedLabels) != 8 {
		t.Fatalf("expected exact 8 mapped labels, got %d", len(allMappedLabels))
	}

	gatewayCounts := []ExecutionObservationCount{
		{Kind: ExecutionObservationGatewayPreExecution, Fact: ExecutionObservationGatewayRejected, Stage: ExecutionObservationAuthorization, Count: math.MaxUint64},
		{Kind: ExecutionObservationGatewayPreExecution, Fact: ExecutionObservationGatewayRejected, Stage: ExecutionObservationModelResolution, Count: math.MaxUint64},
		{Kind: ExecutionObservationGatewayPreExecution, Fact: ExecutionObservationGatewayRejected, Stage: ExecutionObservationExecutionRequest, Count: math.MaxUint64},
		{Kind: ExecutionObservationGatewayPreExecution, Fact: ExecutionObservationGatewayRejected, Stage: ExecutionObservationPreExecutionControl, Count: math.MaxUint64},
	}
	for _, reason := range allRejectedReasons {
		gatewayCounts = append(gatewayCounts, ExecutionObservationCount{
			Kind:   ExecutionObservationGatewayPreExecution,
			Fact:   ExecutionObservationGatewayRejected,
			Stage:  ExecutionObservationRequestDecode,
			Reason: reason,
			Count:  math.MaxUint64,
		})
	}
	for _, label := range allIgnoredLabels {
		gatewayCounts = append(gatewayCounts, ExecutionObservationCount{
			Kind:   ExecutionObservationGatewayPreExecution,
			Fact:   ExecutionObservationGatewayIgnored,
			Stage:  ExecutionObservationRequestDecode,
			Reason: label,
			Count:  math.MaxUint64,
		})
	}
	for _, label := range allMappedLabels {
		gatewayCounts = append(gatewayCounts, ExecutionObservationCount{
			Kind:   ExecutionObservationGatewayPreExecution,
			Fact:   ExecutionObservationGatewayMapped,
			Stage:  ExecutionObservationRequestDecode,
			Reason: label,
			Count:  math.MaxUint64,
		})
	}
	if len(gatewayCounts) != maxGatewayPreExecutionObservationCounts {
		t.Fatalf("expected exact %d gateway counts, got %d", maxGatewayPreExecutionObservationCounts, len(gatewayCounts))
	}

	countsMax := append(append([]ExecutionObservationCount(nil), counts128...), gatewayCounts...)
	if len(countsMax) != MaxExecutionObservationCounts {
		t.Fatalf("expected exact %d total counts, got %d", MaxExecutionObservationCounts, len(countsMax))
	}

	snapshotMax := ExecutionObservationSnapshot{
		SchemaVersion: ExecutionObservationSchemaVersion,
		Counts:        countsMax,
	}
	if err := snapshotMax.Validate(); err != nil {
		t.Fatalf("worst-case snapshot validation failed: %v", err)
	}

	data, err := json.Marshal(snapshotMax)
	if err != nil {
		t.Fatalf("json.Marshal failed: %v", err)
	}

	const maxEvidenceExecutionObservationsBytes = 64 * 1024
	if len(data) >= maxEvidenceExecutionObservationsBytes {
		t.Fatalf("serialized worst-case snapshot size (%d bytes) exceeded 64 KiB limit (%d bytes)",
			len(data), maxEvidenceExecutionObservationsBytes)
	}

	// 4. One over each closed bound fails closed.
	counts129 := append([]ExecutionObservationCount(nil), counts128...)
	counts129 = append(counts129, tupleSizes[maxExecutorExecutionObservationCounts].count)
	snapshot129 := ExecutionObservationSnapshot{
		SchemaVersion: ExecutionObservationSchemaVersion,
		Counts:        counts129,
	}
	if err := snapshot129.Validate(); err == nil {
		t.Fatal("129-executor-count snapshot was unexpectedly accepted")
	}
	countsOverGateway := append(append([]ExecutionObservationCount(nil), gatewayCounts...), gatewayCounts[0])
	if err := (ExecutionObservationSnapshot{
		SchemaVersion: ExecutionObservationSchemaVersion,
		Counts:        countsOverGateway,
	}).Validate(); err == nil {
		t.Fatal("over-gateway-capacity snapshot was unexpectedly accepted")
	}
	if err := (ExecutionObservationSnapshot{
		SchemaVersion: ExecutionObservationSchemaVersion,
		Counts:        append(counts129, gatewayCounts...),
	}).Validate(); err == nil {
		t.Fatal("over-total-capacity snapshot was unexpectedly accepted")
	}
}

func TestExecutionObservationSnapshot_SchemaCompatibility(t *testing.T) {
	// Schema versions 1, 2, 3, and 4 must be rejected by the Schema v5 validator.
	for _, version := range []int{1, 2, 3, 4} {
		snapshot := ExecutionObservationSnapshot{
			SchemaVersion: version,
			Counts: []ExecutionObservationCount{
				{
					Kind:  ExecutionObservationPersonalPostFinish,
					Fact:  ExecutionObservationResponses,
					Stage: ExecutionObservationObserved,
					Count: 1,
				},
			},
		}
		if err := snapshot.Validate(); err == nil {
			t.Fatalf("SchemaVersion %d payload was unexpectedly accepted by Schema v5 validator", version)
		}
	}

	snapshotV5 := ExecutionObservationSnapshot{
		SchemaVersion: ExecutionObservationSchemaVersion,
		Counts: []ExecutionObservationCount{
			{
				Kind:  ExecutionObservationGatewayPreExecution,
				Fact:  ExecutionObservationGatewayRejected,
				Stage: ExecutionObservationPreExecutionControl,
				Count: 1,
			},
		},
	}
	if err := snapshotV5.Validate(); err != nil {
		t.Fatalf("SchemaVersion 5 payload rejected: %v", err)
	}
}

func TestExecutionObservationsRejectRetiredProducerlessStages(t *testing.T) {
	for _, stage := range []ExecutionObservationStage{
		"event_translation_tool_index",
		"event_translation_finish_construct",
		"execution_deadline",
	} {
		count := ExecutionObservationCount{Kind: ExecutionObservationInternalFailure, Fact: ExecutionObservationFact(ExecutionFailureAmbiguousTransport), Stage: stage, Count: 1}
		if count.Validate() == nil {
			t.Fatalf("retired stage %s accepted", stage)
		}
	}
}
