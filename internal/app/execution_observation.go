package app

import "errors"

const (
	ExecutionObservationSchemaVersion       = 5
	maxExecutorExecutionObservationCounts   = 128
	maxGatewayPreExecutionObservationCounts = 79
	MaxExecutionObservationCounts           = maxExecutorExecutionObservationCounts + maxGatewayPreExecutionObservationCounts
)

type ExecutionObservationReason string

const (
	ExecutionObservationReasonMethodNotAllowed             ExecutionObservationReason = "method_not_allowed"
	ExecutionObservationReasonQueryForbidden               ExecutionObservationReason = "query_forbidden"
	ExecutionObservationReasonBodyMissing                  ExecutionObservationReason = "body_missing"
	ExecutionObservationReasonContentLengthZero            ExecutionObservationReason = "content_length_zero"
	ExecutionObservationReasonContentLengthExceeded        ExecutionObservationReason = "content_length_exceeded"
	ExecutionObservationReasonBodyReadInvalid              ExecutionObservationReason = "body_read_invalid"
	ExecutionObservationReasonBodySizeExceeded             ExecutionObservationReason = "body_size_exceeded"
	ExecutionObservationReasonJSONUnicodeInvalid           ExecutionObservationReason = "json_unicode_invalid"
	ExecutionObservationReasonJSONSyntaxOrDuplicate        ExecutionObservationReason = "json_syntax_or_duplicate"
	ExecutionObservationReasonJSONRootNotObject            ExecutionObservationReason = "json_root_not_object"
	ExecutionObservationReasonTopLevelMissingRequired      ExecutionObservationReason = "top_level_missing_required"
	ExecutionObservationReasonModelFieldNotString          ExecutionObservationReason = "model_field_not_string"
	ExecutionObservationReasonModelIDSyntaxInvalid         ExecutionObservationReason = "model_id_syntax_invalid"
	ExecutionObservationReasonToolsNotArray                ExecutionObservationReason = "tools_not_array"
	ExecutionObservationReasonToolDeclarationShapeInvalid  ExecutionObservationReason = "tool_declaration_shape_invalid"
	ExecutionObservationReasonToolFunctionShapeInvalid     ExecutionObservationReason = "tool_function_shape_invalid"
	ExecutionObservationReasonToolNameMissingOrNotString   ExecutionObservationReason = "tool_name_missing_or_not_string"
	ExecutionObservationReasonToolDescriptionInvalid       ExecutionObservationReason = "tool_description_invalid"
	ExecutionObservationReasonToolParametersInvalid        ExecutionObservationReason = "tool_parameters_invalid"
	ExecutionObservationReasonToolNameSyntaxInvalid        ExecutionObservationReason = "tool_name_syntax_invalid"
	ExecutionObservationReasonToolNameDuplicate            ExecutionObservationReason = "tool_name_duplicate"
	ExecutionObservationReasonToolSchemaInvalid            ExecutionObservationReason = "tool_schema_invalid"
	ExecutionObservationReasonToolDeclarationInvalid       ExecutionObservationReason = "tool_declaration_invalid"
	ExecutionObservationReasonMessagesNotNonemptyArray     ExecutionObservationReason = "messages_not_nonempty_array"
	ExecutionObservationReasonMessageEnvelopeInvalid       ExecutionObservationReason = "message_envelope_invalid"
	ExecutionObservationReasonSystemMessageNotPrefix       ExecutionObservationReason = "system_message_not_prefix"
	ExecutionObservationReasonMessageRoleUnknown           ExecutionObservationReason = "message_role_unknown"
	ExecutionObservationReasonTextMessageInvalid           ExecutionObservationReason = "text_message_invalid"
	ExecutionObservationReasonAssistantMessageShapeInvalid ExecutionObservationReason = "assistant_message_shape_invalid"
	ExecutionObservationReasonAssistantToolCallInvalid     ExecutionObservationReason = "assistant_tool_call_invalid"
	ExecutionObservationReasonToolResultInvalid            ExecutionObservationReason = "tool_result_invalid"
	ExecutionObservationReasonGenerationParametersInvalid  ExecutionObservationReason = "generation_parameters_invalid"
	ExecutionObservationReasonStreamNotBoolean             ExecutionObservationReason = "stream_not_boolean"
	ExecutionObservationReasonStreamOptionsInvalid         ExecutionObservationReason = "stream_options_invalid"
	ExecutionObservationReasonResponseFormatUnsupported    ExecutionObservationReason = "response_format_unsupported"
	ExecutionObservationReasonToolSchemaUnsupported        ExecutionObservationReason = "tool_schema_unsupported"
	ExecutionObservationReasonUnsupportedContent           ExecutionObservationReason = "unsupported_content"
	ExecutionObservationReasonInvalidImage                 ExecutionObservationReason = "invalid_image"
	ExecutionObservationReasonImageRoleUnsupported         ExecutionObservationReason = "image_role_unsupported"
	ExecutionObservationReasonUnsupportedParameter         ExecutionObservationReason = "unsupported_parameter"
	ExecutionObservationReasonUnclassified                 ExecutionObservationReason = "unclassified"
)

// Gateway request-classification labels are a closed v5 vocabulary. They are
// emitted only as counts for successfully decoded requests; client-controlled
// strings never become labels.
const (
	ExecutionObservationIgnoredParallelToolCalls ExecutionObservationReason = "parallel_tool_calls"
	ExecutionObservationIgnoredUser              ExecutionObservationReason = "user"
	ExecutionObservationIgnoredStore             ExecutionObservationReason = "store"
	ExecutionObservationIgnoredSeed              ExecutionObservationReason = "seed"
	ExecutionObservationIgnoredMetadata          ExecutionObservationReason = "metadata"
	ExecutionObservationIgnoredPromptCacheKey    ExecutionObservationReason = "prompt_cache_key"
	ExecutionObservationIgnoredReasoning         ExecutionObservationReason = "reasoning"
	ExecutionObservationIgnoredReasoningEffort   ExecutionObservationReason = "reasoning_effort"
	ExecutionObservationIgnoredN                 ExecutionObservationReason = "n"
	ExecutionObservationIgnoredFrequencyPenalty  ExecutionObservationReason = "frequency_penalty"
	ExecutionObservationIgnoredPresencePenalty   ExecutionObservationReason = "presence_penalty"
	ExecutionObservationIgnoredToolChoice        ExecutionObservationReason = "tool_choice"
	ExecutionObservationIgnoredReasoningContent  ExecutionObservationReason = "reasoning_content"
	ExecutionObservationIgnoredReasoningDetails  ExecutionObservationReason = "reasoning_details"
	ExecutionObservationIgnoredMessageName       ExecutionObservationReason = "message_name"
	ExecutionObservationIgnoredToolCallIndex     ExecutionObservationReason = "tool_call_index"
	ExecutionObservationIgnoredToolCallExtra     ExecutionObservationReason = "tool_call_extra_content"
	ExecutionObservationIgnoredToolResultName    ExecutionObservationReason = "tool_result_name"
	ExecutionObservationIgnoredCacheControl      ExecutionObservationReason = "cache_control"
	ExecutionObservationIgnoredLogprobs          ExecutionObservationReason = "logprobs"
	ExecutionObservationIgnoredTopLogprobs       ExecutionObservationReason = "top_logprobs"
	ExecutionObservationIgnoredStop              ExecutionObservationReason = "stop"
	ExecutionObservationIgnoredModalities        ExecutionObservationReason = "modalities"
	ExecutionObservationIgnoredStreamOptions     ExecutionObservationReason = "stream_options"
	ExecutionObservationIgnoredNullOptional      ExecutionObservationReason = "null_optional"
	ExecutionObservationIgnoredOther             ExecutionObservationReason = "other"
)

const (
	ExecutionObservationMappedDeveloperRole      ExecutionObservationReason = "developer_role"
	ExecutionObservationMappedTextParts          ExecutionObservationReason = "text_parts"
	ExecutionObservationMappedToolResultText     ExecutionObservationReason = "tool_result_text_parts"
	ExecutionObservationMappedEmptyText          ExecutionObservationReason = "empty_text"
	ExecutionObservationMappedEmptyMessage       ExecutionObservationReason = "empty_message"
	ExecutionObservationMappedEmptyTools         ExecutionObservationReason = "empty_tools"
	ExecutionObservationMappedUndeclaredHistory  ExecutionObservationReason = "undeclared_history_tool"
	ExecutionObservationMappedToolParametersGone ExecutionObservationReason = "tool_parameters_absent"
)

func ValidGatewayRejectedReason(reason ExecutionObservationReason) bool {
	switch reason {
	case ExecutionObservationReasonMethodNotAllowed,
		ExecutionObservationReasonQueryForbidden,
		ExecutionObservationReasonBodyMissing,
		ExecutionObservationReasonContentLengthZero,
		ExecutionObservationReasonContentLengthExceeded,
		ExecutionObservationReasonBodyReadInvalid,
		ExecutionObservationReasonBodySizeExceeded,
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
		ExecutionObservationReasonInvalidImage,
		ExecutionObservationReasonImageRoleUnsupported,
		ExecutionObservationReasonUnsupportedParameter,
		ExecutionObservationReasonUnclassified:
		return true
	default:
		return false
	}
}

func ValidGatewayIgnoredLabel(reason ExecutionObservationReason) bool {
	switch reason {
	case ExecutionObservationIgnoredParallelToolCalls,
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
		ExecutionObservationIgnoredOther:
		return true
	default:
		return false
	}
}

func ValidGatewayMappedLabel(reason ExecutionObservationReason) bool {
	switch reason {
	case ExecutionObservationMappedDeveloperRole,
		ExecutionObservationMappedTextParts,
		ExecutionObservationMappedToolResultText,
		ExecutionObservationMappedEmptyText,
		ExecutionObservationMappedEmptyMessage,
		ExecutionObservationMappedEmptyTools,
		ExecutionObservationMappedUndeclaredHistory,
		ExecutionObservationMappedToolParametersGone:
		return true
	default:
		return false
	}
}

type ExecutionObservationKind string

const (
	ExecutionObservationProjectCache         ExecutionObservationKind = "project_cache"
	ExecutionObservationFailureClass         ExecutionObservationKind = "failure_class"
	ExecutionObservationRetry                ExecutionObservationKind = "execution_retry"
	ExecutionObservationQuotaCache           ExecutionObservationKind = "quota_cache"
	ExecutionObservationPersonalPostFinish   ExecutionObservationKind = "personal_post_finish"
	ExecutionObservationInternalFailure      ExecutionObservationKind = "internal_failure"
	ExecutionObservationResponseShape        ExecutionObservationKind = "response_shape"
	ExecutionObservationContinuationDecision ExecutionObservationKind = "continuation"
	ExecutionObservationFailover             ExecutionObservationKind = "failover"
	ExecutionObservationGatewayPreExecution  ExecutionObservationKind = "gateway_pre_execution"
)

type ExecutionObservationFact string

const (
	ExecutionObservationCacheHit               ExecutionObservationFact = "hit"
	ExecutionObservationCacheMiss              ExecutionObservationFact = "miss"
	ExecutionObservationCacheRefresh           ExecutionObservationFact = "refresh"
	ExecutionObservationCacheInvalidated       ExecutionObservationFact = "invalidated"
	ExecutionObservationResponses              ExecutionObservationFact = "responses"
	ExecutionObservationChunks                 ExecutionObservationFact = "chunks"
	ExecutionObservationBytes                  ExecutionObservationFact = "bytes"
	ExecutionObservationUsageForwarded         ExecutionObservationFact = "usage_forwarded"
	ExecutionObservationContentDropped         ExecutionObservationFact = "content_dropped"
	ExecutionObservationDuplicateFinishDropped ExecutionObservationFact = "duplicate_finish_dropped"
	ExecutionObservationNoEvent                ExecutionObservationFact = "no_event"
	ExecutionObservationToolRejected           ExecutionObservationFact = "tool_rejected"
	ExecutionObservationTranslationRejected    ExecutionObservationFact = "translation_rejected"
	ExecutionObservationProviderErrorRejected  ExecutionObservationFact = "provider_error_rejected"
	ExecutionObservationBudgetExhausted        ExecutionObservationFact = "budget_exhausted"
	ExecutionObservationContentProduced        ExecutionObservationFact = "content_produced"
	ExecutionObservationThoughtOnlySuppressed  ExecutionObservationFact = "thought_only_suppressed"
	ExecutionObservationEmptyNoParts           ExecutionObservationFact = "empty_no_parts"
	ExecutionObservationFallbackSignature      ExecutionObservationFact = "fallback_signature"
	ExecutionObservationSyntheticUpstreamID    ExecutionObservationFact = "synthetic_upstream_id"
	ExecutionObservationUnsignedContinuation   ExecutionObservationFact = "unsigned_continuation"
	ExecutionObservationGatewayRejected        ExecutionObservationFact = "rejected"
	ExecutionObservationGatewayIgnored         ExecutionObservationFact = "ignored"
	ExecutionObservationGatewayMapped          ExecutionObservationFact = "mapped"
)

type ExecutionObservationStage string

const (
	ExecutionObservationIdleTimeout      ExecutionObservationStage = "idle_timeout"
	ExecutionObservationObserved         ExecutionObservationStage = "observed"
	ExecutionObservationTolerated        ExecutionObservationStage = "tolerated"
	ExecutionObservationRejected         ExecutionObservationStage = "rejected"
	ExecutionObservationBoundedStop      ExecutionObservationStage = "bounded_stop"
	ExecutionObservationProviderError    ExecutionObservationStage = "provider_error"
	ExecutionObservationTranslateEvent   ExecutionObservationStage = "translate_event"
	ExecutionObservationContinuation     ExecutionObservationStage = "continuation"
	ExecutionObservationUndeclaredTool   ExecutionObservationStage = "undeclared_tool"
	ExecutionObservationToolConstruction ExecutionObservationStage = "tool_construction"
	ExecutionObservationMissingFinish    ExecutionObservationStage = "missing_finish"
	ExecutionObservationConsumer         ExecutionObservationStage = "consumer"
	ExecutionObservationContext          ExecutionObservationStage = "context"
	ExecutionObservationPostFinishTool   ExecutionObservationStage = "post_finish_tool"

	ExecutionObservationContinuationDuplicatePublicID  ExecutionObservationStage = "continuation_duplicate_public_id"
	ExecutionObservationContinuationResultUnresolved   ExecutionObservationStage = "continuation_result_unresolved"
	ExecutionObservationContinuationResultDuplicate    ExecutionObservationStage = "continuation_result_duplicate"
	ExecutionObservationContinuationUnconsumedResolved ExecutionObservationStage = "continuation_unconsumed_resolved"
	ExecutionObservationContinuationNameMismatch       ExecutionObservationStage = "continuation_name_mismatch"
	ExecutionObservationContinuationUnavailable        ExecutionObservationStage = "continuation_unavailable"
	ExecutionObservationContextLengthExceeded          ExecutionObservationStage = "context_length_exceeded"
	ExecutionObservationInvalidImage                   ExecutionObservationStage = "invalid_image"
	ExecutionObservationImageURLUnsupported            ExecutionObservationStage = "image_url_unsupported"
	ExecutionObservationTranslationInputInvalid        ExecutionObservationStage = "translation_input_invalid"
	ExecutionObservationTranslationToolContent         ExecutionObservationStage = "translation_tool_content"
	ExecutionObservationTranslationRole                ExecutionObservationStage = "translation_role"
	ExecutionObservationTranslationEmptyContents       ExecutionObservationStage = "translation_empty_contents"
	ExecutionObservationTranslationToolSchema          ExecutionObservationStage = "translation_tool_schema"
	ExecutionObservationTranslationMarshal             ExecutionObservationStage = "translation_marshal"
	ExecutionObservationStreamAborted                  ExecutionObservationStage = "stream_aborted"
	ExecutionObservationEventTranslationPostFinish     ExecutionObservationStage = "event_translation_post_finish"
	ExecutionObservationEventTranslationUnexpectedKind ExecutionObservationStage = "event_translation_unexpected_kind"

	ExecutionObservationProjectLoadHTTPFailure  ExecutionObservationStage = "project_load_http_failure"
	ExecutionObservationProjectLoadTransport    ExecutionObservationStage = "project_load_transport"
	ExecutionObservationProjectLoadReadOverflow ExecutionObservationStage = "project_load_read_overflow"
	ExecutionObservationProjectLoadDecode       ExecutionObservationStage = "project_load_decode"
	ExecutionObservationExecutionHTTPFailure    ExecutionObservationStage = "execution_http_failure"
	ExecutionObservationExecutionPostTransport  ExecutionObservationStage = "execution_post_transport"

	ExecutionObservationAuthorization       ExecutionObservationStage = "authorization"
	ExecutionObservationRequestDecode       ExecutionObservationStage = "request_decode"
	ExecutionObservationModelResolution     ExecutionObservationStage = "model_resolution"
	ExecutionObservationExecutionRequest    ExecutionObservationStage = "execution_request"
	ExecutionObservationPreExecutionControl ExecutionObservationStage = "pre_execution_control"
)

type ExecutionObservationCount struct {
	Kind   ExecutionObservationKind   `json:"kind"`
	Fact   ExecutionObservationFact   `json:"fact"`
	Stage  ExecutionObservationStage  `json:"stage"`
	Reason ExecutionObservationReason `json:"reason,omitempty"`
	Count  uint64                     `json:"count"`
}

func (count ExecutionObservationCount) Validate() error {
	if count.Count == 0 {
		return errors.New("execution_observation_invalid")
	}
	if count.Stage == ExecutionObservationRequestDecode {
		if count.Reason == "" {
			return errors.New("execution_observation_invalid")
		}
		switch count.Fact {
		case ExecutionObservationGatewayRejected:
			if !ValidGatewayRejectedReason(count.Reason) {
				return errors.New("execution_observation_invalid")
			}
		case ExecutionObservationGatewayIgnored:
			if !ValidGatewayIgnoredLabel(count.Reason) {
				return errors.New("execution_observation_invalid")
			}
		case ExecutionObservationGatewayMapped:
			if !ValidGatewayMappedLabel(count.Reason) {
				return errors.New("execution_observation_invalid")
			}
		default:
			return errors.New("execution_observation_invalid")
		}
	} else {
		if count.Reason != "" {
			return errors.New("execution_observation_invalid")
		}
	}
	switch count.Kind {
	case ExecutionObservationFailureClass:
		if count.Stage != ExecutionObservationObserved || (count.Fact != "transient" && count.Fact != "capacity" && count.Fact != "quota" && count.Fact != "auth" && count.Fact != "permission") {
			return errors.New("execution_observation_invalid")
		}
	case ExecutionObservationRetry:
		if count.Stage != ExecutionObservationObserved || (count.Fact != "transient" && count.Fact != "capacity" && count.Fact != "auth_refresh") {
			return errors.New("execution_observation_invalid")
		}
	case ExecutionObservationQuotaCache:
		if count.Stage != ExecutionObservationObserved || count.Fact != "unavailable" {
			return errors.New("execution_observation_invalid")
		}

	case ExecutionObservationProjectCache:
		if count.Stage != ExecutionObservationObserved || (count.Fact != ExecutionObservationCacheHit && count.Fact != ExecutionObservationCacheMiss && count.Fact != ExecutionObservationCacheRefresh && count.Fact != ExecutionObservationCacheInvalidated) {
			return errors.New("execution_observation_invalid")
		}
	case ExecutionObservationPersonalPostFinish:
		if !validPersonalPostFinishObservation(count.Fact, count.Stage) {
			return errors.New("execution_observation_invalid")
		}
	case ExecutionObservationInternalFailure:
		if count.Fact == ExecutionObservationFact(ExecutionFailureUpstreamRefused) ||
			count.Fact == ExecutionObservationFact(ExecutionFailureAccountRestricted) ||
			ExecutionFailureFact(count.Fact).Validate() != nil || !validInternalFailureStage(count.Stage) {
			return errors.New("execution_observation_invalid")
		}
	case ExecutionObservationResponseShape:
		if !validResponseShapeObservation(count.Fact, count.Stage) {
			return errors.New("execution_observation_invalid")
		}
	case ExecutionObservationContinuationDecision:
		if !validContinuationObservation(count.Fact, count.Stage) {
			return errors.New("execution_observation_invalid")
		}
	case ExecutionObservationFailover:
		if !validFailoverObservation(count.Fact, count.Stage) {
			return errors.New("execution_observation_invalid")
		}
	case ExecutionObservationGatewayPreExecution:
		if !validGatewayPreExecutionObservation(count.Fact, count.Stage) {
			return errors.New("execution_observation_invalid")
		}
	default:
		return errors.New("execution_observation_invalid")
	}
	return nil
}

type ExecutionObservationSnapshot struct {
	SchemaVersion int                         `json:"schema_version"`
	Counts        []ExecutionObservationCount `json:"counts"`
}

func EmptyExecutionObservationSnapshot() ExecutionObservationSnapshot {
	return ExecutionObservationSnapshot{
		SchemaVersion: ExecutionObservationSchemaVersion,
		Counts:        []ExecutionObservationCount{},
	}
}

func (snapshot ExecutionObservationSnapshot) Validate() error {
	if snapshot.SchemaVersion != ExecutionObservationSchemaVersion || snapshot.Counts == nil ||
		len(snapshot.Counts) > MaxExecutionObservationCounts {
		return errors.New("execution_observation_invalid")
	}
	seen := make(map[[4]string]struct{}, len(snapshot.Counts))
	executorCount := 0
	gatewayCount := 0
	for _, count := range snapshot.Counts {
		if count.Validate() != nil {
			return errors.New("execution_observation_invalid")
		}
		key := [4]string{string(count.Kind), string(count.Fact), string(count.Stage), string(count.Reason)}
		if _, duplicate := seen[key]; duplicate {
			return errors.New("execution_observation_invalid")
		}
		seen[key] = struct{}{}
		if count.Kind == ExecutionObservationGatewayPreExecution {
			gatewayCount++
		} else {
			executorCount++
		}
	}
	if executorCount > maxExecutorExecutionObservationCounts ||
		gatewayCount > maxGatewayPreExecutionObservationCounts {
		return errors.New("execution_observation_invalid")
	}
	return nil
}

type ExecutionObservationAccessor interface {
	ExecutionObservations() ExecutionObservationSnapshot
}

func validPersonalPostFinishObservation(
	fact ExecutionObservationFact,
	stage ExecutionObservationStage,
) bool {
	switch fact {
	case ExecutionObservationResponses, ExecutionObservationChunks, ExecutionObservationBytes:
		return stage == ExecutionObservationObserved
	case ExecutionObservationUsageForwarded, ExecutionObservationContentDropped,
		ExecutionObservationDuplicateFinishDropped, ExecutionObservationNoEvent:
		return stage == ExecutionObservationTolerated
	case ExecutionObservationToolRejected, ExecutionObservationTranslationRejected,
		ExecutionObservationProviderErrorRejected:
		return stage == ExecutionObservationRejected
	case ExecutionObservationBudgetExhausted:
		return stage == ExecutionObservationBoundedStop
	default:
		return false
	}
}

func validResponseShapeObservation(
	fact ExecutionObservationFact,
	stage ExecutionObservationStage,
) bool {
	switch fact {
	case ExecutionObservationContentProduced,
		ExecutionObservationThoughtOnlySuppressed,
		ExecutionObservationEmptyNoParts:
		return stage == ExecutionObservationObserved
	default:
		return false
	}
}

func validContinuationObservation(
	fact ExecutionObservationFact,
	stage ExecutionObservationStage,
) bool {
	switch fact {
	case ExecutionObservationFallbackSignature,
		ExecutionObservationSyntheticUpstreamID,
		ExecutionObservationUnsignedContinuation:
		return stage == ExecutionObservationTolerated
	default:
		return false
	}
}

func validFailoverObservation(
	fact ExecutionObservationFact,
	stage ExecutionObservationStage,
) bool {
	if stage != ExecutionObservationObserved {
		return false
	}
	switch ExecutionFailureFact(fact) {
	case ExecutionFailureModelNotEntitled, ExecutionFailureAccountRestricted, ExecutionFailureRateLimited,
		ExecutionFailureDefinitiveAuthRejection,
		ExecutionFailureDefinitivePreExecutionUnavailable:
		return true
	default:
		return false
	}
}

func validGatewayPreExecutionObservation(
	fact ExecutionObservationFact,
	stage ExecutionObservationStage,
) bool {
	switch fact {
	case ExecutionObservationGatewayRejected:
		switch stage {
		case ExecutionObservationAuthorization,
			ExecutionObservationRequestDecode,
			ExecutionObservationModelResolution,
			ExecutionObservationExecutionRequest,
			ExecutionObservationPreExecutionControl:
			return true
		default:
			return false
		}
	case ExecutionObservationGatewayIgnored, ExecutionObservationGatewayMapped:
		return stage == ExecutionObservationRequestDecode
	default:
		return false
	}
}

func validInternalFailureStage(stage ExecutionObservationStage) bool {
	switch stage {
	case ExecutionObservationIdleTimeout, ExecutionObservationProviderError,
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
		ExecutionObservationExecutionPostTransport:
		return true
	default:
		return false
	}
}
