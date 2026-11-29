package gateway

import (
	"math"
	"sort"
	"sync"

	"github.com/abenzerps/w8ro/internal/app"
)

type GatewayDecodeLocalCode string

const (
	LocalCodeInvalidRequest            GatewayDecodeLocalCode = "invalid_request"
	LocalCodeUnsupportedResponseFormat GatewayDecodeLocalCode = "unsupported_response_format"
	LocalCodeUnsupportedToolSchema     GatewayDecodeLocalCode = "unsupported_tool_schema"
	LocalCodeUnsupportedContent        GatewayDecodeLocalCode = "unsupported_content"
	LocalCodeUnsupportedParameter      GatewayDecodeLocalCode = "unsupported_parameter"
	LocalCodeInvalidImage              GatewayDecodeLocalCode = "invalid_image"
	LocalCodeRequestTooLarge           GatewayDecodeLocalCode = "request_too_large"
)

type gatewayPreExecutionObservationStage uint8

const (
	gatewayPreExecutionAuthorization gatewayPreExecutionObservationStage = iota
	gatewayPreExecutionModelResolution
	gatewayPreExecutionExecutionRequest
	gatewayPreExecutionControl
	gatewayPreExecutionNonDecodeCount = 4
	gatewayRejectedReasonCount        = 41
	gatewayIgnoredLabelCount          = 26
	gatewayMappedLabelCount           = 8
	gatewayIgnoredSlotStart           = gatewayPreExecutionNonDecodeCount + gatewayRejectedReasonCount
	gatewayMappedSlotStart            = gatewayIgnoredSlotStart + gatewayIgnoredLabelCount
	gatewayObservationSlotCount       = gatewayMappedSlotStart + gatewayMappedLabelCount
)

var gatewayDecodeReasons = [gatewayRejectedReasonCount]app.ExecutionObservationReason{
	app.ExecutionObservationReasonMethodNotAllowed,
	app.ExecutionObservationReasonQueryForbidden,
	app.ExecutionObservationReasonBodyMissing,
	app.ExecutionObservationReasonContentLengthZero,
	app.ExecutionObservationReasonContentLengthExceeded,
	app.ExecutionObservationReasonBodyReadInvalid,
	app.ExecutionObservationReasonJSONUnicodeInvalid,
	app.ExecutionObservationReasonJSONSyntaxOrDuplicate,
	app.ExecutionObservationReasonJSONRootNotObject,
	app.ExecutionObservationReasonTopLevelMissingRequired,
	app.ExecutionObservationReasonModelFieldNotString,
	app.ExecutionObservationReasonModelIDSyntaxInvalid,
	app.ExecutionObservationReasonToolsNotArray,
	app.ExecutionObservationReasonToolDeclarationShapeInvalid,
	app.ExecutionObservationReasonToolFunctionShapeInvalid,
	app.ExecutionObservationReasonToolNameMissingOrNotString,
	app.ExecutionObservationReasonToolDescriptionInvalid,
	app.ExecutionObservationReasonToolParametersInvalid,
	app.ExecutionObservationReasonToolNameSyntaxInvalid,
	app.ExecutionObservationReasonToolNameDuplicate,
	app.ExecutionObservationReasonToolSchemaInvalid,
	app.ExecutionObservationReasonToolDeclarationInvalid,
	app.ExecutionObservationReasonMessagesNotNonemptyArray,
	app.ExecutionObservationReasonMessageEnvelopeInvalid,
	app.ExecutionObservationReasonSystemMessageNotPrefix,
	app.ExecutionObservationReasonMessageRoleUnknown,
	app.ExecutionObservationReasonTextMessageInvalid,
	app.ExecutionObservationReasonAssistantMessageShapeInvalid,
	app.ExecutionObservationReasonAssistantToolCallInvalid,
	app.ExecutionObservationReasonToolResultInvalid,
	app.ExecutionObservationReasonGenerationParametersInvalid,
	app.ExecutionObservationReasonStreamNotBoolean,
	app.ExecutionObservationReasonStreamOptionsInvalid,
	app.ExecutionObservationReasonResponseFormatUnsupported,
	app.ExecutionObservationReasonToolSchemaUnsupported,
	app.ExecutionObservationReasonUnsupportedContent,
	app.ExecutionObservationReasonUnsupportedParameter,
	app.ExecutionObservationReasonUnclassified,
	app.ExecutionObservationReasonInvalidImage,
	app.ExecutionObservationReasonImageRoleUnsupported,
	app.ExecutionObservationReasonBodySizeExceeded,
}

var gatewayIgnoredLabels = [gatewayIgnoredLabelCount]app.ExecutionObservationReason{
	app.ExecutionObservationIgnoredParallelToolCalls,
	app.ExecutionObservationIgnoredUser,
	app.ExecutionObservationIgnoredStore,
	app.ExecutionObservationIgnoredSeed,
	app.ExecutionObservationIgnoredMetadata,
	app.ExecutionObservationIgnoredPromptCacheKey,
	app.ExecutionObservationIgnoredReasoning,
	app.ExecutionObservationIgnoredReasoningEffort,
	app.ExecutionObservationIgnoredN,
	app.ExecutionObservationIgnoredFrequencyPenalty,
	app.ExecutionObservationIgnoredPresencePenalty,
	app.ExecutionObservationIgnoredToolChoice,
	app.ExecutionObservationIgnoredReasoningContent,
	app.ExecutionObservationIgnoredReasoningDetails,
	app.ExecutionObservationIgnoredMessageName,
	app.ExecutionObservationIgnoredToolCallIndex,
	app.ExecutionObservationIgnoredToolCallExtra,
	app.ExecutionObservationIgnoredToolResultName,
	app.ExecutionObservationIgnoredCacheControl,
	app.ExecutionObservationIgnoredLogprobs,
	app.ExecutionObservationIgnoredTopLogprobs,
	app.ExecutionObservationIgnoredStop,
	app.ExecutionObservationIgnoredModalities,
	app.ExecutionObservationIgnoredStreamOptions,
	app.ExecutionObservationIgnoredNullOptional,
	app.ExecutionObservationIgnoredOther,
}

var gatewayMappedLabels = [gatewayMappedLabelCount]app.ExecutionObservationReason{
	app.ExecutionObservationMappedDeveloperRole,
	app.ExecutionObservationMappedTextParts,
	app.ExecutionObservationMappedToolResultText,
	app.ExecutionObservationMappedEmptyText,
	app.ExecutionObservationMappedEmptyMessage,
	app.ExecutionObservationMappedEmptyTools,
	app.ExecutionObservationMappedUndeclaredHistory,
	app.ExecutionObservationMappedToolParametersGone,
}

type gatewayClassificationTally struct {
	ignored [gatewayIgnoredLabelCount]uint64
	mapped  [gatewayMappedLabelCount]uint64
}

func (tally *gatewayClassificationTally) recordIgnored(label app.ExecutionObservationReason) {
	if tally == nil {
		return
	}
	if slot, ok := gatewayIgnoredLabelSlot(label); ok && tally.ignored[slot] != math.MaxUint64 {
		tally.ignored[slot]++
	}
}

func (tally *gatewayClassificationTally) recordMapped(label app.ExecutionObservationReason) {
	if tally == nil {
		return
	}
	if slot, ok := gatewayMappedLabelSlot(label); ok && tally.mapped[slot] != math.MaxUint64 {
		tally.mapped[slot]++
	}
}

func gatewayIgnoredLabelSlot(label app.ExecutionObservationReason) (int, bool) {
	for index, candidate := range gatewayIgnoredLabels {
		if candidate == label {
			return index, true
		}
	}
	return -1, false
}

func gatewayMappedLabelSlot(label app.ExecutionObservationReason) (int, bool) {
	for index, candidate := range gatewayMappedLabels {
		if candidate == label {
			return index, true
		}
	}
	return -1, false
}

func gatewayDecodeReasonSlot(reason app.ExecutionObservationReason) (int, bool) {
	for i, r := range gatewayDecodeReasons {
		if r == reason {
			return int(gatewayPreExecutionNonDecodeCount) + i, true
		}
	}
	return -1, false
}

func validReasonForLocalCode(code GatewayDecodeLocalCode, rawReason app.ExecutionObservationReason) bool {
	if !app.ValidGatewayRejectedReason(rawReason) {
		return false
	}
	switch code {
	case LocalCodeUnsupportedResponseFormat:
		return rawReason == app.ExecutionObservationReasonResponseFormatUnsupported
	case LocalCodeUnsupportedToolSchema:
		return rawReason == app.ExecutionObservationReasonToolSchemaUnsupported
	case LocalCodeUnsupportedContent:
		return rawReason == app.ExecutionObservationReasonUnsupportedContent
	case LocalCodeUnsupportedParameter:
		return rawReason == app.ExecutionObservationReasonUnsupportedParameter
	case LocalCodeInvalidImage:
		return rawReason == app.ExecutionObservationReasonInvalidImage
	case LocalCodeRequestTooLarge:
		return rawReason == app.ExecutionObservationReasonContentLengthExceeded ||
			rawReason == app.ExecutionObservationReasonBodySizeExceeded
	case LocalCodeInvalidRequest:
		return rawReason != app.ExecutionObservationReasonResponseFormatUnsupported &&
			rawReason != app.ExecutionObservationReasonToolSchemaUnsupported &&
			rawReason != app.ExecutionObservationReasonUnsupportedContent &&
			rawReason != app.ExecutionObservationReasonUnsupportedParameter &&
			rawReason != app.ExecutionObservationReasonInvalidImage &&
			rawReason != app.ExecutionObservationReasonContentLengthExceeded &&
			rawReason != app.ExecutionObservationReasonBodySizeExceeded
	default:
		return false
	}
}

func normalizeGatewayReason(code GatewayDecodeLocalCode, rawReason app.ExecutionObservationReason) (app.ExecutionObservationReason, bool) {
	if validReasonForLocalCode(code, rawReason) {
		return rawReason, true
	}
	switch code {
	case LocalCodeUnsupportedResponseFormat:
		return app.ExecutionObservationReasonResponseFormatUnsupported, true
	case LocalCodeUnsupportedToolSchema:
		return app.ExecutionObservationReasonToolSchemaUnsupported, true
	case LocalCodeUnsupportedContent:
		return app.ExecutionObservationReasonUnsupportedContent, true
	case LocalCodeUnsupportedParameter:
		return app.ExecutionObservationReasonUnsupportedParameter, true
	case LocalCodeInvalidImage:
		return app.ExecutionObservationReasonInvalidImage, true
	case LocalCodeRequestTooLarge:
		return app.ExecutionObservationReasonBodySizeExceeded, true
	case LocalCodeInvalidRequest:
		return app.ExecutionObservationReasonUnclassified, true
	default:
		return "", false
	}
}

// gatewayExecutionObservationStore owns the gateway-only, process-lifetime
// pre-execution rejection and classification counters. Its fixed array shape
// prevents request data from becoming an observation key.
type gatewayExecutionObservationStore struct {
	mu     sync.Mutex
	counts [gatewayObservationSlotCount]uint64
}

func newGatewayExecutionObservationStore() *gatewayExecutionObservationStore {
	return &gatewayExecutionObservationStore{}
}

func (store *gatewayExecutionObservationStore) recordNonDecode(
	stage gatewayPreExecutionObservationStage,
) {
	if store == nil || stage >= gatewayPreExecutionNonDecodeCount {
		return
	}
	store.mu.Lock()
	if store.counts[stage] != math.MaxUint64 {
		store.counts[stage]++
	}
	store.mu.Unlock()
}

func (store *gatewayExecutionObservationStore) recordDecode(
	code GatewayDecodeLocalCode,
	rawReason app.ExecutionObservationReason,
) {
	if store == nil {
		return
	}
	normalized, ok := normalizeGatewayReason(code, rawReason)
	if !ok {
		return
	}
	slot, ok := gatewayDecodeReasonSlot(normalized)
	if !ok {
		return
	}
	store.mu.Lock()
	if store.counts[slot] != math.MaxUint64 {
		store.counts[slot]++
	}
	store.mu.Unlock()
}

func (store *gatewayExecutionObservationStore) recordClassification(
	tally gatewayClassificationTally,
) {
	if store == nil {
		return
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	for index, count := range tally.ignored {
		store.addSaturating(gatewayIgnoredSlotStart+index, count)
	}
	for index, count := range tally.mapped {
		store.addSaturating(gatewayMappedSlotStart+index, count)
	}
}

func (store *gatewayExecutionObservationStore) addSaturating(slot int, count uint64) {
	if slot < 0 || slot >= gatewayObservationSlotCount || count == 0 {
		return
	}
	if count > math.MaxUint64-store.counts[slot] {
		store.counts[slot] = math.MaxUint64
		return
	}
	store.counts[slot] += count
}

func (store *gatewayExecutionObservationStore) snapshot() []app.ExecutionObservationCount {
	if store == nil {
		return []app.ExecutionObservationCount{}
	}
	store.mu.Lock()
	defer store.mu.Unlock()

	counts := make([]app.ExecutionObservationCount, 0, gatewayObservationSlotCount)
	for slot, count := range store.counts {
		if count == 0 {
			continue
		}
		if slot < int(gatewayPreExecutionNonDecodeCount) {
			counts = append(counts, app.ExecutionObservationCount{
				Kind:  app.ExecutionObservationGatewayPreExecution,
				Fact:  app.ExecutionObservationGatewayRejected,
				Stage: gatewayPreExecutionObservationStageName(gatewayPreExecutionObservationStage(slot)),
				Count: count,
			})
		} else if slot < gatewayIgnoredSlotStart {
			counts = append(counts, app.ExecutionObservationCount{
				Kind:   app.ExecutionObservationGatewayPreExecution,
				Fact:   app.ExecutionObservationGatewayRejected,
				Stage:  app.ExecutionObservationRequestDecode,
				Reason: gatewayDecodeReasons[slot-int(gatewayPreExecutionNonDecodeCount)],
				Count:  count,
			})
		} else if slot < gatewayMappedSlotStart {
			counts = append(counts, app.ExecutionObservationCount{
				Kind:   app.ExecutionObservationGatewayPreExecution,
				Fact:   app.ExecutionObservationGatewayIgnored,
				Stage:  app.ExecutionObservationRequestDecode,
				Reason: gatewayIgnoredLabels[slot-gatewayIgnoredSlotStart],
				Count:  count,
			})
		} else if slot < gatewayObservationSlotCount {
			counts = append(counts, app.ExecutionObservationCount{
				Kind:   app.ExecutionObservationGatewayPreExecution,
				Fact:   app.ExecutionObservationGatewayMapped,
				Stage:  app.ExecutionObservationRequestDecode,
				Reason: gatewayMappedLabels[slot-gatewayMappedSlotStart],
				Count:  count,
			})
		}
	}
	return counts
}

func gatewayPreExecutionObservationStageName(
	stage gatewayPreExecutionObservationStage,
) app.ExecutionObservationStage {
	switch stage {
	case gatewayPreExecutionAuthorization:
		return app.ExecutionObservationAuthorization
	case gatewayPreExecutionModelResolution:
		return app.ExecutionObservationModelResolution
	case gatewayPreExecutionExecutionRequest:
		return app.ExecutionObservationExecutionRequest
	case gatewayPreExecutionControl:
		return app.ExecutionObservationPreExecutionControl
	default:
		return ""
	}
}

func (s *Server) recordGatewayPreExecutionRejection(
	stage gatewayPreExecutionObservationStage,
) {
	if s == nil || s.gatewayObservations == nil {
		return
	}
	s.gatewayObservations.recordNonDecode(stage)
}

func (s *Server) recordGatewayDecodeRejection(
	code GatewayDecodeLocalCode,
	rawReason app.ExecutionObservationReason,
) {
	if s == nil || s.gatewayObservations == nil {
		return
	}
	s.gatewayObservations.recordDecode(code, rawReason)
}

func (s *Server) recordGatewayClassification(tally gatewayClassificationTally) {
	if s == nil || s.gatewayObservations == nil {
		return
	}
	s.gatewayObservations.recordClassification(tally)
}

func (s *Server) executionObservationSnapshot() (app.ExecutionObservationSnapshot, bool) {
	if s == nil || nilDependency(s.executionObservations) {
		return app.ExecutionObservationSnapshot{}, false
	}
	executor := s.executionObservations.ExecutionObservations()
	if executor.Validate() != nil {
		return app.ExecutionObservationSnapshot{}, false
	}
	gateway := s.gatewayObservations.snapshot()

	counts := make([]app.ExecutionObservationCount, 0, len(executor.Counts)+len(gateway))
	counts = append(counts, executor.Counts...)
	counts = append(counts, gateway...)
	sort.Slice(counts, func(left, right int) bool {
		if counts[left].Kind != counts[right].Kind {
			return counts[left].Kind < counts[right].Kind
		}
		if counts[left].Fact != counts[right].Fact {
			return counts[left].Fact < counts[right].Fact
		}
		if counts[left].Stage != counts[right].Stage {
			return counts[left].Stage < counts[right].Stage
		}
		return counts[left].Reason < counts[right].Reason
	})

	snapshot := app.ExecutionObservationSnapshot{
		SchemaVersion: app.ExecutionObservationSchemaVersion,
		Counts:        counts,
	}
	if snapshot.Validate() != nil {
		return app.ExecutionObservationSnapshot{}, false
	}
	return snapshot, true
}
