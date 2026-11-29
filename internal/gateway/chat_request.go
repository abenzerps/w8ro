package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"strconv"
	"unicode/utf8"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/models"
)

type normalizedChatRequest struct {
	hostModel    models.HostModelID
	messages     []app.ExecutionMessage
	tools        []app.ToolDeclaration
	generation   app.GenerationParameters
	stream       bool
	includeUsage bool
}

type chatDecodeResult struct {
	request        normalizedChatRequest
	classification gatewayClassificationTally
	localCode      GatewayDecodeLocalCode
	reason         app.ExecutionObservationReason
	param          string
	partType       string
	schemaFailure  *toolSchemaFailure
}

func (request normalizedChatRequest) executionRequest(
	identity app.ExecutionModelIdentity,
) (app.ExecutionRequest, error) {
	return app.NewExecutionRequest(app.ExecutionRequestInput{
		Model:      identity,
		Messages:   request.messages,
		Tools:      request.tools,
		Generation: request.generation,
		Stream:     request.stream,
	})
}

func chatDecodeFailure(
	code GatewayDecodeLocalCode,
	reason app.ExecutionObservationReason,
) chatDecodeResult {
	return chatDecodeResult{localCode: code, reason: reason}
}

func chatDecodeParamFailure(param string) chatDecodeResult {
	return chatDecodeResult{
		localCode: LocalCodeUnsupportedParameter,
		reason:    app.ExecutionObservationReasonUnsupportedParameter,
		param:     param,
	}
}

const (
	maxChatJSONDepth           = 128
	maxChatJSONTokens          = 1000000
	maxChatJSONKeys            = 512000
	maxDetachedToolSchemaBytes = app.MaxRequestToolSchemaBytes + app.MaxToolSchemaBytes
)

var errBodyExceededContentLength = errors.New("body_exceeded_content_length")

type (
	rawToolParameters     []byte
	aliasedToolParameters []byte
)

func decodeChatRequestClassified(r *http.Request) chatDecodeResult {
	if r.Body == nil {
		return chatDecodeFailure(LocalCodeInvalidRequest, app.ExecutionObservationReasonBodyMissing)
	}
	defer func() { _ = r.Body.Close() }()
	if r.ContentLength == 0 {
		return chatDecodeFailure(LocalCodeInvalidRequest, app.ExecutionObservationReasonContentLengthZero)
	}
	if r.ContentLength > maxChatRequestBytes {
		return chatDecodeFailure(LocalCodeRequestTooLarge, app.ExecutionObservationReasonContentLengthExceeded)
	}
	return decodeChatRequestBody(readBoundedRequestBody(r.Body, r.ContentLength, maxChatRequestBytes))
}

func readBoundedRequestBody(body io.Reader, contentLength, maxBytes int64) ([]byte, error) {
	hasContentLength := contentLength > 0 && contentLength <= maxBytes
	limit := int(maxBytes + 1)
	if hasContentLength {
		limit = int(contentLength + 1)
	}
	buf := make([]byte, 0, min(limit, 4096))
	for {
		if len(buf) == cap(buf) {
			if len(buf) >= limit {
				if hasContentLength {
					return buf, errBodyExceededContentLength
				}
				return buf, nil
			}
			nextCap := cap(buf) * 2
			if nextCap > limit || nextCap < cap(buf) {
				nextCap = limit
			}
			next := make([]byte, len(buf), nextCap)
			copy(next, buf)
			clear(buf)
			buf = next
		}
		n, err := body.Read(buf[len(buf):cap(buf)])
		buf = buf[:len(buf)+n]
		if len(buf) >= limit {
			if hasContentLength {
				return buf, errBodyExceededContentLength
			}
			return buf, nil
		}
		if err == io.EOF {
			if hasContentLength && int64(len(buf)) < contentLength {
				return buf, io.ErrUnexpectedEOF
			}
			return buf, nil
		}
		if err != nil {
			return buf, err
		}
	}
}

func decodeChatRequestBody(body []byte, readErr error) chatDecodeResult {
	defer func() { clear(body) }()
	if int64(len(body)) > maxChatRequestBytes || errors.Is(readErr, errBodyExceededContentLength) {
		return chatDecodeFailure(LocalCodeRequestTooLarge, app.ExecutionObservationReasonBodySizeExceeded)
	}
	if readErr != nil || len(body) == 0 {
		return chatDecodeFailure(LocalCodeInvalidRequest, app.ExecutionObservationReasonBodyReadInvalid)
	}
	if !validChatJSONUnicode(body) {
		return chatDecodeFailure(LocalCodeInvalidRequest, app.ExecutionObservationReasonJSONUnicodeInvalid)
	}

	decoded, rawParams, bodyAliased, err := decodeStrictChatJSONTracked(body)
	if !bodyAliased {
		clear(body)
		body = nil
	}
	if err != nil {
		clear(body)
		body = nil
		return chatDecodeFailure(LocalCodeInvalidRequest, app.ExecutionObservationReasonJSONSyntaxOrDuplicate)
	}
	return decodeChatRequestParsed(decoded, rawParams)
}

func decodeChatRequestParsed(decoded any, rawParams []rawToolParameters) chatDecodeResult {
	defer clearRawToolParameters(rawParams)
	object, ok := decoded.(map[string]any)
	if !ok {
		return chatDecodeFailure(LocalCodeInvalidRequest, app.ExecutionObservationReasonJSONRootNotObject)
	}
	return decodeChatRequestObject(object)
}

func clearRawToolParameters(params []rawToolParameters) {
	for index := range params {
		clear(params[index])
		params[index] = nil
	}
}

func decodeChatRequestObject(object map[string]any) chatDecodeResult {
	rawModel, modelPresent := object["model"]
	rawMessages, messagesPresent := object["messages"]
	if !modelPresent || !messagesPresent || rawModel == nil || rawMessages == nil {
		return chatDecodeFailure(LocalCodeInvalidRequest, app.ExecutionObservationReasonTopLevelMissingRequired)
	}

	result := chatDecodeResult{}
	tally := &result.classification
	hasResponseFormat, toolChoiceNone, rejectParams, reason := classifyChatTopLevel(object, tally)
	if reason != "" {
		return chatDecodeFailure(LocalCodeInvalidRequest, reason)
	}

	modelName, ok := rawModel.(string)
	if !ok {
		return chatDecodeFailure(LocalCodeInvalidRequest, app.ExecutionObservationReasonModelFieldNotString)
	}
	hostModel, err := models.ParseHostModelID(modelName)
	if err != nil {
		return chatDecodeFailure(LocalCodeInvalidRequest, app.ExecutionObservationReasonModelIDSyntaxInvalid)
	}

	tools, declaredTools, toolLocalCode, toolReason, schemaFailure := parseChatRequestTools(object, tally)
	if toolLocalCode == LocalCodeInvalidRequest {
		return chatDecodeResult{
			localCode:     LocalCodeInvalidRequest,
			reason:        toolReason,
			schemaFailure: schemaFailure,
		}
	}

	messageDeclaredTools := declaredTools
	if toolChoiceNone {
		messageDeclaredTools = nil
	}
	messages, contentRejection, messageReason, messagesOK := parseChatMessages(
		rawMessages,
		messageDeclaredTools,
		tally,
	)
	if !messagesOK {
		return chatDecodeFailure(LocalCodeInvalidRequest, messageReason)
	}

	generation, stream, includeUsage, reason := parseChatRequestOptions(object, tally)
	if reason != "" {
		return chatDecodeFailure(LocalCodeInvalidRequest, reason)
	}
	if contentRejection.code != "" {
		outcome := chatDecodeFailure(contentRejection.code, contentRejection.reason)
		outcome.partType = contentRejection.partType
		return outcome
	}
	for slot, rejected := range rejectParams {
		if rejected {
			return chatDecodeParamFailure(chatRejectParamOrder[slot])
		}
	}
	if hasResponseFormat {
		return chatDecodeFailure(LocalCodeUnsupportedResponseFormat, app.ExecutionObservationReasonResponseFormatUnsupported)
	}
	if toolLocalCode != "" {
		return chatDecodeResult{
			localCode:     toolLocalCode,
			reason:        toolReason,
			schemaFailure: schemaFailure,
		}
	}
	if toolChoiceNone {
		tools = nil
	}

	result.request = normalizedChatRequest{
		hostModel: hostModel, messages: messages, tools: tools,
		generation: generation, stream: stream, includeUsage: includeUsage,
	}
	return result
}

func classifyChatTopLevel(
	object map[string]any,
	tally *gatewayClassificationTally,
) (hasResponseFormat, toolChoiceNone bool, rejectParams [len(chatRejectParamOrder)]bool, reason app.ExecutionObservationReason) {
	for key, raw := range object {
		rule, known := chatTopLevelRules[key]
		if !known {
			tally.recordIgnored(app.ExecutionObservationIgnoredOther)
			continue
		}
		switch rule.class {
		case fieldIgnore:
			tally.recordIgnored(rule.ignored)
		case fieldStructure:
			return hasResponseFormat, toolChoiceNone, rejectParams, app.ExecutionObservationReasonMessageEnvelopeInvalid
		case fieldReject:
			if key == "tool_choice" {
				if value, ok := raw.(string); ok && value == "none" {
					toolChoiceNone = true
				}
			}
			reject, structureReason := chatTopLevelRejectDecision(key, raw, tally)
			if structureReason != "" {
				return hasResponseFormat, toolChoiceNone, rejectParams, structureReason
			}
			if reject {
				slot, _ := chatRejectParamSlot(rule.param)
				rejectParams[slot] = true
			}
		case fieldMap:
			if key == "response_format" {
				if raw == nil {
					tally.recordIgnored(app.ExecutionObservationIgnoredNullOptional)
				} else {
					hasResponseFormat = true
				}
			}
		}
	}
	return hasResponseFormat, toolChoiceNone, rejectParams, ""
}

func parseChatRequestTools(
	object map[string]any,
	tally *gatewayClassificationTally,
) ([]app.ToolDeclaration, map[string]struct{}, GatewayDecodeLocalCode, app.ExecutionObservationReason, *toolSchemaFailure) {
	if raw, present := object["tools"]; present {
		if raw != nil {
			return parseChatToolsDetailed(raw, tally)
		}
		tally.recordIgnored(app.ExecutionObservationIgnoredNullOptional)
	}
	return nil, map[string]struct{}{}, "", "", nil
}

func parseChatRequestOptions(
	object map[string]any,
	tally *gatewayClassificationTally,
) (app.GenerationParameters, bool, bool, app.ExecutionObservationReason) {
	generation, generationOK := parseChatGeneration(object, tally)
	if !generationOK {
		return app.GenerationParameters{}, false, false, app.ExecutionObservationReasonGenerationParametersInvalid
	}
	stream := false
	if raw, present := object["stream"]; present {
		if raw == nil {
			tally.recordIgnored(app.ExecutionObservationIgnoredNullOptional)
		} else {
			var ok bool
			stream, ok = raw.(bool)
			if !ok {
				return app.GenerationParameters{}, false, false, app.ExecutionObservationReasonStreamNotBoolean
			}
		}
	}
	includeUsage, streamOptionsOK := parseChatStreamOptions(object, stream, tally)
	if !streamOptionsOK {
		return app.GenerationParameters{}, false, false, app.ExecutionObservationReasonStreamOptionsInvalid
	}
	return generation, stream, includeUsage, ""
}

func chatTopLevelRejectDecision(
	key string,
	raw any,
	tally *gatewayClassificationTally,
) (bool, app.ExecutionObservationReason) {
	if raw == nil {
		tally.recordIgnored(app.ExecutionObservationIgnoredNullOptional)
		return false, ""
	}
	switch key {
	case "tool_choice":
		if value, ok := raw.(string); ok && (value == "auto" || value == "none") {
			tally.recordIgnored(app.ExecutionObservationIgnoredToolChoice)
			return false, ""
		}
		return true, ""
	case "n":
		number, ok := raw.(json.Number)
		if !ok {
			return false, app.ExecutionObservationReasonGenerationParametersInvalid
		}
		value, err := strconv.ParseInt(number.String(), 10, 64)
		if err != nil || value < 1 {
			return false, app.ExecutionObservationReasonGenerationParametersInvalid
		}
		if value == 1 {
			tally.recordIgnored(app.ExecutionObservationIgnoredN)
			return false, ""
		}
		return true, ""
	case "logprobs":
		if value, ok := raw.(bool); ok && !value {
			tally.recordIgnored(app.ExecutionObservationIgnoredLogprobs)
			return false, ""
		}
		return true, ""
	case "top_logprobs":
		number, ok := raw.(json.Number)
		if !ok {
			return true, ""
		}
		value, err := strconv.ParseInt(number.String(), 10, 64)
		if err != nil {
			return true, ""
		}
		if value == 0 {
			tally.recordIgnored(app.ExecutionObservationIgnoredTopLogprobs)
			return false, ""
		}
		return true, ""
	case "stop":
		if value, ok := raw.([]any); ok && len(value) == 0 {
			tally.recordIgnored(app.ExecutionObservationIgnoredStop)
			return false, ""
		}
		return true, ""
	case "frequency_penalty", "presence_penalty":
		number, ok := raw.(json.Number)
		if !ok {
			return false, app.ExecutionObservationReasonGenerationParametersInvalid
		}
		value, err := strconv.ParseFloat(number.String(), 64)
		if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
			return false, app.ExecutionObservationReasonGenerationParametersInvalid
		}
		if value == 0 {
			if key == "frequency_penalty" {
				tally.recordIgnored(app.ExecutionObservationIgnoredFrequencyPenalty)
			} else {
				tally.recordIgnored(app.ExecutionObservationIgnoredPresencePenalty)
			}
			return false, ""
		}
		return true, ""
	case "modalities":
		if value, ok := raw.([]any); ok && len(value) == 1 {
			if text, ok := value[0].(string); ok && text == "text" {
				tally.recordIgnored(app.ExecutionObservationIgnoredModalities)
				return false, ""
			}
		}
		return true, ""
	case "audio", "functions", "function_call":
		return true, ""
	default:
		return false, ""
	}
}

func parseChatMessages(
	raw any,
	declaredTools map[string]struct{},
	tally *gatewayClassificationTally,
) ([]app.ExecutionMessage, chatContentRejection, app.ExecutionObservationReason, bool) {
	values, ok := raw.([]any)
	if !ok || len(values) == 0 {
		return nil, chatContentRejection{}, app.ExecutionObservationReasonMessagesNotNonemptyArray, false
	}
	messages := make([]app.ExecutionMessage, 0, len(values))
	seenCalls := make(map[string]struct{})
	pendingCalls := make(map[string]app.ToolName)
	systemPrefix := true
	var contentRejection chatContentRejection
	nonSystemPresent := false
	nonSystemRetained := false
	var lastRetainedRole app.ExecutionMessageRole
	for _, value := range values {
		object, ok := value.(map[string]any)
		if !ok {
			return nil, chatContentRejection{}, app.ExecutionObservationReasonMessageEnvelopeInvalid, false
		}
		rawRole, present := object["role"]
		if !present {
			return nil, chatContentRejection{}, app.ExecutionObservationReasonMessageEnvelopeInvalid, false
		}
		role, ok := rawRole.(string)
		if !ok {
			return nil, chatContentRejection{}, app.ExecutionObservationReasonMessageEnvelopeInvalid, false
		}
		rules := chatMessageRules(role)
		if rules == nil {
			return nil, chatContentRejection{}, app.ExecutionObservationReasonMessageRoleUnknown, false
		}
		for key := range object {
			rule, known := rules[key]
			if !known {
				tally.recordIgnored(app.ExecutionObservationIgnoredOther)
				continue
			}
			switch rule.class {
			case fieldIgnore:
				tally.recordIgnored(rule.ignored)
			case fieldStructure:
				return nil, chatContentRejection{}, chatMessageShapeReason(role), false
			}
		}

		var message app.ExecutionMessage
		var presentMessage bool
		var reason app.ExecutionObservationReason
		var messageRejection chatContentRejection
		var err error
		switch role {
		case "system", "developer":
			if !systemPrefix {
				return nil, chatContentRejection{}, app.ExecutionObservationReasonSystemMessageNotPrefix, false
			}
			if role == "developer" {
				tally.recordMapped(app.ExecutionObservationMappedDeveloperRole)
			}
			message, presentMessage, messageRejection, reason, err = parseTextMessage(
				object,
				app.ExecutionRoleSystem,
				tally,
			)
		case "user":
			systemPrefix = false
			message, presentMessage, messageRejection, reason, err = parseTextMessage(
				object,
				app.ExecutionRoleUser,
				tally,
			)
		case "assistant":
			systemPrefix = false
			message, presentMessage, messageRejection, reason, err = parseAssistantMessage(
				object,
				declaredTools,
				seenCalls,
				pendingCalls,
				tally,
			)
		case "tool":
			systemPrefix = false
			message, presentMessage, messageRejection, reason, err = parseToolResultMessage(
				object,
				pendingCalls,
				tally,
			)
		}
		if err != nil {
			return nil, chatContentRejection{}, reason, false
		}
		contentRejection.record(messageRejection)
		if role != "system" && role != "developer" && (presentMessage || messageRejection.code != "") {
			nonSystemPresent = true
		}
		if role == "user" && !presentMessage && messageRejection.code == "" {
			if nonSystemRetained && lastRetainedRole != app.ExecutionRoleUser {
				return nil, chatContentRejection{}, app.ExecutionObservationReasonTextMessageInvalid, false
			}
		}
		if presentMessage {
			messages = append(messages, message)
			if message.Role() != app.ExecutionRoleSystem {
				nonSystemRetained = true
				lastRetainedRole = message.Role()
			}
		}
	}
	if !nonSystemPresent {
		return nil, chatContentRejection{}, app.ExecutionObservationReasonMessagesNotNonemptyArray, false
	}
	return messages, contentRejection, "", true
}

func chatMessageShapeReason(role string) app.ExecutionObservationReason {
	switch role {
	case "assistant":
		return app.ExecutionObservationReasonAssistantMessageShapeInvalid
	case "tool":
		return app.ExecutionObservationReasonToolResultInvalid
	default:
		return app.ExecutionObservationReasonTextMessageInvalid
	}
}

func parseTextMessage(
	object map[string]any,
	role app.ExecutionMessageRole,
	tally *gatewayClassificationTally,
) (app.ExecutionMessage, bool, chatContentRejection, app.ExecutionObservationReason, error) {
	contents, rejection, reason, ok := parseChatTextContents(
		object["content"],
		false,
		role == app.ExecutionRoleUser,
		app.ExecutionObservationReasonTextMessageInvalid,
		tally,
	)
	if !ok {
		return app.ExecutionMessage{}, false, chatContentRejection{}, reason, errors.New(codeInvalidRequest)
	}
	if rejection.code != "" {
		return app.ExecutionMessage{}, false, rejection, "", nil
	}
	if len(contents) == 0 {
		tally.recordMapped(app.ExecutionObservationMappedEmptyMessage)
		return app.ExecutionMessage{}, false, chatContentRejection{}, "", nil
	}
	message, err := app.NewExecutionMessage(role, contents)
	if err != nil {
		return app.ExecutionMessage{}, false, chatContentRejection{}, app.ExecutionObservationReasonTextMessageInvalid, err
	}
	return message, true, chatContentRejection{}, "", nil
}

func parseChatTextContents(
	raw any,
	allowEmptyArray, allowImage bool,
	shapeReason app.ExecutionObservationReason,
	tally *gatewayClassificationTally,
) ([]app.ExecutionContent, chatContentRejection, app.ExecutionObservationReason, bool) {
	switch value := raw.(type) {
	case string:
		if value == "" {
			tally.recordMapped(app.ExecutionObservationMappedEmptyText)
			return nil, chatContentRejection{}, "", true
		}
		content, err := app.NewTextExecutionContent(value)
		if err != nil {
			return nil, chatContentRejection{}, shapeReason, false
		}
		return []app.ExecutionContent{content}, chatContentRejection{}, "", true
	case []any:
		if len(value) == 0 {
			if allowEmptyArray {
				tally.recordMapped(app.ExecutionObservationMappedEmptyText)
				return nil, chatContentRejection{}, "", true
			}
			return nil, chatContentRejection{}, shapeReason, false
		}
		contents := make([]app.ExecutionContent, 0, len(value))
		var rejection chatContentRejection
		hasTextPart := false
		for _, rawPart := range value {
			part, reject, ok := parseChatContentPart(rawPart, allowImage, tally)
			if !ok {
				return nil, chatContentRejection{}, shapeReason, false
			}
			if reject.code != "" {
				rejection.record(reject)
				continue
			}
			var content app.ExecutionContent
			var err error
			if part.image != (app.ExecutionImage{}) {
				content, err = app.NewImageExecutionContent(part.image)
			} else {
				hasTextPart = true
				if part.text == "" {
					continue
				}
				content, err = app.NewTextExecutionContent(part.text)
			}
			if err != nil {
				return nil, chatContentRejection{}, shapeReason, false
			}
			contents = append(contents, content)
		}
		if hasTextPart {
			tally.recordMapped(app.ExecutionObservationMappedTextParts)
		}
		return contents, rejection, "", true
	default:
		return nil, chatContentRejection{}, shapeReason, false
	}
}

func parseAssistantMessage(
	object map[string]any,
	declaredTools map[string]struct{},
	seenCalls map[string]struct{},
	pendingCalls map[string]app.ToolName,
	tally *gatewayClassificationTally,
) (app.ExecutionMessage, bool, chatContentRejection, app.ExecutionObservationReason, error) {
	var contents []app.ExecutionContent
	var contentRejection chatContentRejection
	if raw, present := object["content"]; present {
		if raw == nil {
			tally.recordIgnored(app.ExecutionObservationIgnoredNullOptional)
		} else {
			parsed, rejected, reason, ok := parseChatTextContents(
				raw,
				true,
				false,
				app.ExecutionObservationReasonAssistantMessageShapeInvalid,
				tally,
			)
			if !ok {
				return app.ExecutionMessage{}, false, chatContentRejection{}, reason, errors.New(codeInvalidRequest)
			}
			contents = append(contents, parsed...)
			contentRejection = rejected
		}
	}

	if raw, present := object["tool_calls"]; present {
		if raw == nil {
			tally.recordIgnored(app.ExecutionObservationIgnoredNullOptional)
		} else {
			values, ok := raw.([]any)
			if !ok || len(values) == 0 {
				return app.ExecutionMessage{}, false, chatContentRejection{}, app.ExecutionObservationReasonAssistantToolCallInvalid, errors.New(codeInvalidRequest)
			}
			for _, value := range values {
				call, reason, ok := parseChatToolCall(value, tally)
				if !ok {
					return app.ExecutionMessage{}, false, chatContentRejection{}, reason, errors.New(codeInvalidRequest)
				}
				if _, duplicate := seenCalls[call.ID()]; duplicate {
					return app.ExecutionMessage{}, false, chatContentRejection{}, app.ExecutionObservationReasonAssistantToolCallInvalid, errors.New(codeInvalidRequest)
				}
				seenCalls[call.ID()] = struct{}{}
				if _, declared := declaredTools[call.Name().String()]; !declared {
					tally.recordMapped(app.ExecutionObservationMappedUndeclaredHistory)
				}
				pendingCalls[call.ID()] = call.Name()
				content, err := app.NewToolCallExecutionContent(call)
				if err != nil {
					return app.ExecutionMessage{}, false, chatContentRejection{}, app.ExecutionObservationReasonAssistantToolCallInvalid, err
				}
				contents = append(contents, content)
			}
		}
	}

	if len(contents) == 0 {
		tally.recordMapped(app.ExecutionObservationMappedEmptyMessage)
		return app.ExecutionMessage{}, false, contentRejection, "", nil
	}
	message, err := app.NewExecutionMessage(app.ExecutionRoleAssistant, contents)
	if err != nil {
		return app.ExecutionMessage{}, false, chatContentRejection{}, app.ExecutionObservationReasonAssistantMessageShapeInvalid, err
	}
	return message, true, contentRejection, "", nil
}

func parseToolResultMessage(
	object map[string]any,
	pendingCalls map[string]app.ToolName,
	tally *gatewayClassificationTally,
) (app.ExecutionMessage, bool, chatContentRejection, app.ExecutionObservationReason, error) {
	callID, idOK := object["tool_call_id"].(string)
	if !idOK {
		return app.ExecutionMessage{}, false, chatContentRejection{}, app.ExecutionObservationReasonToolResultInvalid, errors.New(codeInvalidRequest)
	}
	state, found := pendingCalls[callID]
	if !found {
		return app.ExecutionMessage{}, false, chatContentRejection{}, app.ExecutionObservationReasonToolResultInvalid, errors.New(codeInvalidRequest)
	}
	text, parts, rejection, ok := parseToolResultContent(object["content"], tally)
	if !ok {
		return app.ExecutionMessage{}, false, chatContentRejection{}, app.ExecutionObservationReasonToolResultInvalid, errors.New(codeInvalidRequest)
	}
	var result app.ToolResult
	var err error
	if parts == nil {
		result, err = app.NewToolResult(callID, state, text)
	} else {
		result, err = app.NewImageToolResult(callID, state, parts)
	}
	if err != nil {
		return app.ExecutionMessage{}, false, chatContentRejection{}, app.ExecutionObservationReasonToolResultInvalid, err
	}
	normalized, err := app.NewToolResultExecutionContent(result)
	if err != nil {
		return app.ExecutionMessage{}, false, chatContentRejection{}, app.ExecutionObservationReasonToolResultInvalid, err
	}
	message, err := app.NewExecutionMessage(
		app.ExecutionRoleTool,
		[]app.ExecutionContent{normalized},
	)
	if err != nil {
		return app.ExecutionMessage{}, false, chatContentRejection{}, app.ExecutionObservationReasonToolResultInvalid, err
	}
	delete(pendingCalls, callID)
	return message, true, rejection, "", nil
}

func parseToolResultContent(
	raw any,
	tally *gatewayClassificationTally,
) (string, []app.ToolResultPart, chatContentRejection, bool) {
	switch value := raw.(type) {
	case string:
		if value == "" {
			tally.recordMapped(app.ExecutionObservationMappedEmptyText)
		}
		return value, nil, chatContentRejection{}, true
	case []any:
		parts := make([]app.ToolResultPart, 0, len(value))
		var rejection chatContentRejection
		hasImage := false
		for _, rawPart := range value {
			part, reject, ok := parseChatContentPart(rawPart, true, tally)
			if !ok {
				return "", nil, chatContentRejection{}, false
			}
			if reject.code != "" {
				rejection.record(reject)
				continue
			}
			var normalized app.ToolResultPart
			var err error
			if part.image != (app.ExecutionImage{}) {
				normalized, err = app.NewToolResultImagePart(part.image)
				hasImage = true
			} else {
				normalized, err = app.NewToolResultTextPart(part.text)
			}
			if err != nil {
				return "", nil, chatContentRejection{}, false
			}
			parts = append(parts, normalized)
		}
		if hasImage {
			return "", parts, rejection, true
		}
		tally.recordMapped(app.ExecutionObservationMappedToolResultText)
		return app.JoinToolResultText(parts), nil, rejection, true
	default:
		return "", nil, chatContentRejection{}, false
	}
}

func parseChatToolCall(
	raw any,
	tally *gatewayClassificationTally,
) (app.ToolCall, app.ExecutionObservationReason, bool) {
	object, ok := raw.(map[string]any)
	if !ok {
		return app.ToolCall{}, app.ExecutionObservationReasonAssistantToolCallInvalid, false
	}
	for key := range object {
		rule, known := chatToolCallRules[key]
		if !known {
			tally.recordIgnored(app.ExecutionObservationIgnoredOther)
			continue
		}
		if rule.class == fieldIgnore {
			tally.recordIgnored(rule.ignored)
		}
	}
	id, idOK := object["id"].(string)
	callType, typeOK := object["type"].(string)
	function, functionOK := object["function"].(map[string]any)
	if !idOK || !typeOK || callType != "function" || !functionOK {
		return app.ToolCall{}, app.ExecutionObservationReasonAssistantToolCallInvalid, false
	}
	for key := range function {
		if _, known := chatToolCallFunctionRules[key]; !known {
			tally.recordIgnored(app.ExecutionObservationIgnoredOther)
		}
	}
	nameValue, nameOK := function["name"].(string)
	argumentsValue, argumentsOK := function["arguments"].(string)
	if !nameOK || !argumentsOK || !validChatJSONUnicode([]byte(argumentsValue)) {
		return app.ToolCall{}, app.ExecutionObservationReasonAssistantToolCallInvalid, false
	}
	name, err := app.ParseToolName(nameValue)
	if err != nil {
		return app.ToolCall{}, app.ExecutionObservationReasonAssistantToolCallInvalid, false
	}
	arguments, err := app.NewToolArguments([]byte(argumentsValue))
	if err != nil {
		return app.ToolCall{}, app.ExecutionObservationReasonAssistantToolCallInvalid, false
	}
	call, err := app.NewToolCall(id, name, arguments)
	if err != nil {
		return app.ToolCall{}, app.ExecutionObservationReasonAssistantToolCallInvalid, false
	}
	return call, "", true
}

func parseChatToolsDetailed(
	raw any,
	tally *gatewayClassificationTally,
) (
	[]app.ToolDeclaration,
	map[string]struct{},
	GatewayDecodeLocalCode,
	app.ExecutionObservationReason,
	*toolSchemaFailure,
) {
	values, ok := raw.([]any)
	if !ok {
		return nil, nil, LocalCodeInvalidRequest, app.ExecutionObservationReasonToolsNotArray, nil
	}
	if len(values) == 0 {
		tally.recordMapped(app.ExecutionObservationMappedEmptyTools)
		return nil, map[string]struct{}{}, "", "", nil
	}
	localCode := GatewayDecodeLocalCode("")
	reason := app.ExecutionObservationReason("")
	var schemaFailure *toolSchemaFailure
	var budget app.ToolSchemaBudget
	if len(values) > app.MaxRequestTools {
		return nil, nil, LocalCodeUnsupportedToolSchema, app.ExecutionObservationReasonToolSchemaUnsupported, &toolSchemaFailure{index: app.MaxRequestTools, rule: "schema_request_budget"}
	}
	tools := make([]app.ToolDeclaration, 0, len(values))
	names := make(map[string]struct{}, len(values))
	for index, value := range values {
		object, ok := value.(map[string]any)
		if !ok {
			return nil, nil, LocalCodeInvalidRequest, app.ExecutionObservationReasonToolDeclarationShapeInvalid, nil
		}
		for key := range object {
			if _, known := chatToolDeclarationRules[key]; !known {
				tally.recordIgnored(app.ExecutionObservationIgnoredOther)
			}
		}
		toolType, typeOK := object["type"].(string)
		function, functionOK := object["function"].(map[string]any)
		if !typeOK || toolType != "function" || !functionOK {
			return nil, nil, LocalCodeInvalidRequest, app.ExecutionObservationReasonToolFunctionShapeInvalid, nil
		}
		for key := range function {
			if _, known := chatToolFunctionRules[key]; !known {
				tally.recordIgnored(app.ExecutionObservationIgnoredOther)
			}
		}
		nameValue, nameOK := function["name"].(string)
		if !nameOK {
			return nil, nil, LocalCodeInvalidRequest, app.ExecutionObservationReasonToolNameMissingOrNotString, nil
		}
		description := ""
		if rawDescription, present := function["description"]; present {
			if rawDescription == nil {
				tally.recordIgnored(app.ExecutionObservationIgnoredNullOptional)
			} else {
				description, ok = rawDescription.(string)
				if !ok {
					return nil, nil, LocalCodeInvalidRequest, app.ExecutionObservationReasonToolDescriptionInvalid, nil
				}
				if description == "" {
					tally.recordMapped(app.ExecutionObservationMappedEmptyText)
				}
			}
		}
		name, err := app.ParseToolName(nameValue)
		if err != nil {
			return nil, nil, LocalCodeInvalidRequest, app.ExecutionObservationReasonToolNameSyntaxInvalid, nil
		}
		var schemaJSON []byte
		clearSchemaJSON := false
		rawParameters, parametersPresent := function["parameters"]
		if !parametersPresent {
			schemaJSON = []byte(`{"type":"object","properties":{}}`)
			tally.recordMapped(app.ExecutionObservationMappedToolParametersGone)
		} else if rawParameters == nil {
			tally.recordIgnored(app.ExecutionObservationIgnoredNullOptional)
			schemaJSON = []byte(`{"type":"object","properties":{}}`)
			tally.recordMapped(app.ExecutionObservationMappedToolParametersGone)
		} else {
			switch parameters := rawParameters.(type) {
			case rawToolParameters:
				schemaJSON = []byte(parameters)
				clearSchemaJSON = true
			case aliasedToolParameters:
				schemaJSON = []byte(compactBoundedToolParameters([]byte(parameters)))
				clearSchemaJSON = true
			case map[string]any:
				schemaJSON, err = json.Marshal(parameters)
				if err != nil {
					return nil, nil, LocalCodeInvalidRequest, app.ExecutionObservationReasonToolParametersInvalid, nil
				}
				clearSchemaJSON = true
			default:
				return nil, nil, LocalCodeInvalidRequest, app.ExecutionObservationReasonToolParametersInvalid, nil
			}
		}
		if _, duplicate := names[name.String()]; duplicate {
			if clearSchemaJSON {
				clear(schemaJSON)
			}
			return nil, nil, LocalCodeInvalidRequest, app.ExecutionObservationReasonToolNameDuplicate, nil
		}
		names[name.String()] = struct{}{}
		schema, err := app.NewToolSchema(schemaJSON)
		if clearSchemaJSON {
			clear(schemaJSON)
		}
		if err == nil {
			err = budget.Add(index, schema)
		}
		if err != nil {
			failure := &toolSchemaFailure{index: index, name: name.String(), rule: app.ToolSchemaRule(err)}
			if app.IsUnsupportedToolSchema(err) {
				if schemaFailure == nil {
					schemaFailure = failure
				}
				localCode = LocalCodeUnsupportedToolSchema
				reason = app.ExecutionObservationReasonToolSchemaUnsupported
				continue
			}
			return nil, nil, LocalCodeInvalidRequest, app.ExecutionObservationReasonToolSchemaInvalid, failure
		}
		declaration, err := app.NewToolDeclaration(name, description, schema)
		if err != nil {
			return nil, nil, LocalCodeInvalidRequest, app.ExecutionObservationReasonToolDeclarationInvalid, nil
		}
		tools = append(tools, declaration)
	}
	return tools, names, localCode, reason, schemaFailure
}

func parseChatGeneration(
	object map[string]any,
	tally *gatewayClassificationTally,
) (app.GenerationParameters, bool) {
	input := app.GenerationParametersInput{}
	if raw, present := object["temperature"]; present {
		if raw == nil {
			tally.recordIgnored(app.ExecutionObservationIgnoredNullOptional)
		} else {
			value, ok := jsonFloat(raw)
			if !ok {
				return app.GenerationParameters{}, false
			}
			input.Temperature = &value
		}
	}
	if raw, present := object["top_p"]; present {
		if raw == nil {
			tally.recordIgnored(app.ExecutionObservationIgnoredNullOptional)
		} else {
			value, ok := jsonFloat(raw)
			if !ok {
				return app.GenerationParameters{}, false
			}
			input.TopP = &value
		}
	}
	_, maxTokensPresent := object["max_tokens"]
	_, maxCompletionTokensPresent := object["max_completion_tokens"]
	maxTokensPresent = maxTokensPresent && object["max_tokens"] != nil
	maxCompletionTokensPresent = maxCompletionTokensPresent && object["max_completion_tokens"] != nil
	if object["max_tokens"] == nil {
		if _, present := object["max_tokens"]; present {
			tally.recordIgnored(app.ExecutionObservationIgnoredNullOptional)
		}
	}
	if object["max_completion_tokens"] == nil {
		if _, present := object["max_completion_tokens"]; present {
			tally.recordIgnored(app.ExecutionObservationIgnoredNullOptional)
		}
	}
	if maxTokensPresent && maxCompletionTokensPresent {
		return app.GenerationParameters{}, false
	}
	maximumField := "max_tokens"
	if maxCompletionTokensPresent {
		maximumField = "max_completion_tokens"
	}
	if maxTokensPresent || maxCompletionTokensPresent {
		number, ok := object[maximumField].(json.Number)
		if !ok {
			return app.GenerationParameters{}, false
		}
		value, err := strconv.ParseUint(number.String(), 10, 64)
		if err != nil {
			return app.GenerationParameters{}, false
		}
		input.MaxOutputTokens = &value
	}
	parameters, err := app.NewGenerationParameters(input)
	return parameters, err == nil
}

func parseChatStreamOptions(
	object map[string]any,
	stream bool,
	tally *gatewayClassificationTally,
) (bool, bool) {
	raw, present := object["stream_options"]
	if !present {
		return false, true
	}
	if raw == nil {
		tally.recordIgnored(app.ExecutionObservationIgnoredNullOptional)
		return false, true
	}
	if !stream {
		tally.recordIgnored(app.ExecutionObservationIgnoredStreamOptions)
		return false, true
	}
	options, ok := raw.(map[string]any)
	if !ok {
		return false, false
	}
	for key := range options {
		if key != "include_usage" {
			tally.recordIgnored(app.ExecutionObservationIgnoredOther)
		}
	}
	rawIncludeUsage, present := options["include_usage"]
	if !present {
		return false, true
	}
	if rawIncludeUsage == nil {
		tally.recordIgnored(app.ExecutionObservationIgnoredNullOptional)
		return false, true
	}
	includeUsage, ok := rawIncludeUsage.(bool)
	return includeUsage, ok
}

func jsonFloat(raw any) (float64, bool) {
	number, ok := raw.(json.Number)
	if !ok {
		return 0, false
	}
	value, err := strconv.ParseFloat(number.String(), 64)
	return value, err == nil && !math.IsNaN(value) && !math.IsInf(value, 0)
}

func validChatJSONUnicode(value []byte) bool {
	if !utf8.Valid(value) {
		return false
	}
	inString := false
	for index := 0; index < len(value); index++ {
		switch value[index] {
		case '"':
			inString = !inString
		case '\\':
			if !inString || index+1 >= len(value) {
				continue
			}
			index++
			if value[index] != 'u' {
				continue
			}
			first, ok := decodeHexQuad(value, index+1)
			if !ok {
				continue
			}
			index += 4
			if first >= 0xdc00 && first <= 0xdfff {
				return false
			}
			if first < 0xd800 || first > 0xdbff {
				continue
			}
			if index+6 >= len(value) || value[index+1] != '\\' || value[index+2] != 'u' {
				return false
			}
			second, ok := decodeHexQuad(value, index+3)
			if !ok || second < 0xdc00 || second > 0xdfff {
				return false
			}
			index += 6
		}
	}
	return true
}

func decodeHexQuad(value []byte, start int) (uint16, bool) {
	if start < 0 || start+4 > len(value) {
		return 0, false
	}
	var decoded uint16
	for _, character := range value[start : start+4] {
		decoded <<= 4
		switch {
		case character >= '0' && character <= '9':
			decoded += uint16(character - '0')
		case character >= 'a' && character <= 'f':
			decoded += uint16(character-'a') + 10
		case character >= 'A' && character <= 'F':
			decoded += uint16(character-'A') + 10
		default:
			return 0, false
		}
	}
	return decoded, true
}

type chatJSONBudget struct {
	tokens int
	keys   int
}

func (budget *chatJSONBudget) consumeToken() error {
	budget.tokens++
	if budget.tokens > maxChatJSONTokens {
		return errors.New(codeInvalidRequest)
	}
	return nil
}

func (budget *chatJSONBudget) consumeKey() error {
	budget.keys++
	if budget.keys > maxChatJSONKeys {
		return errors.New(codeInvalidRequest)
	}
	return nil
}

type chatJSONPath uint8

const (
	chatPathNone chatJSONPath = iota
	chatPathRoot
	chatPathTools
	chatPathToolDecl
	chatPathToolFunction
	chatPathToolParameters
)

func nextChatObjectChildPath(path chatJSONPath, key string) chatJSONPath {
	switch path {
	case chatPathRoot:
		if key == "tools" {
			return chatPathTools
		}
	case chatPathToolDecl:
		if key == "function" {
			return chatPathToolFunction
		}
	case chatPathToolFunction:
		if key == "parameters" {
			return chatPathToolParameters
		}
	}
	return chatPathNone
}

type chatToolSchemaTracker struct {
	params        []rawToolParameters
	detachedBytes int
	toolCount     int
	bodyAliased   bool
}

func decodeStrictChatJSON(value []byte) (any, error) {
	decoded, _, _, err := decodeStrictChatJSONTracked(value)
	return decoded, err
}

func decodeStrictChatJSONTracked(value []byte) (any, []rawToolParameters, bool, error) {
	decoder := json.NewDecoder(bytes.NewReader(value))
	decoder.UseNumber()
	var budget chatJSONBudget
	var tracker chatToolSchemaTracker
	decoded, err := decodeStrictChatValue(decoder, value, 0, chatPathRoot, &budget, &tracker)
	if err != nil {
		clearRawToolParameters(tracker.params)
		return nil, nil, false, err
	}
	if token, err := decoder.Token(); err != io.EOF || token != nil {
		clearRawToolParameters(tracker.params)
		return nil, nil, false, errors.New(codeInvalidRequest)
	}
	return decoded, tracker.params, tracker.bodyAliased, nil
}

func decodeStrictChatValue(
	decoder *json.Decoder,
	raw []byte,
	depth int,
	path chatJSONPath,
	budget *chatJSONBudget,
	tracker *chatToolSchemaTracker,
) (any, error) {
	if depth > maxChatJSONDepth {
		return nil, errors.New(codeInvalidRequest)
	}
	if err := budget.consumeToken(); err != nil {
		return nil, err
	}
	token, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	delimiter, composite := token.(json.Delim)
	if !composite {
		return token, nil
	}
	switch delimiter {
	case '{':
		if path == chatPathToolParameters {
			openPos := decoder.InputOffset() - 1
			if openPos < 0 || openPos >= int64(len(raw)) || raw[openPos] != '{' {
				return nil, errors.New(codeInvalidRequest)
			}
			if err := validateStrictChatObjectBody(decoder, depth, budget); err != nil {
				return nil, err
			}
			endPos := decoder.InputOffset()
			if endPos <= openPos || endPos > int64(len(raw)) || raw[endPos-1] != '}' {
				return nil, errors.New(codeInvalidRequest)
			}
			if tracker.bodyAliased || tracker.toolCount > app.MaxRequestTools || tracker.detachedBytes >= maxDetachedToolSchemaBytes {
				tracker.bodyAliased = true
				return aliasedToolParameters(raw[openPos:endPos]), nil
			}
			compacted := compactBoundedToolParameters(raw[openPos:endPos])
			if tracker.detachedBytes+len(compacted) > maxDetachedToolSchemaBytes {
				clear(compacted)
				tracker.bodyAliased = true
				return aliasedToolParameters(raw[openPos:endPos]), nil
			}
			tracker.detachedBytes += len(compacted)
			tracker.params = append(tracker.params, compacted)
			return compacted, nil
		}
		result := make(map[string]any)
		for decoder.More() {
			if err := budget.consumeKey(); err != nil {
				return nil, err
			}
			keyToken, err := decoder.Token()
			if err != nil {
				return nil, err
			}
			key, ok := keyToken.(string)
			if !ok {
				return nil, errors.New(codeInvalidRequest)
			}
			if _, duplicate := result[key]; duplicate {
				return nil, errors.New(codeInvalidRequest)
			}
			item, err := decodeStrictChatValue(decoder, raw, depth+1, nextChatObjectChildPath(path, key), budget, tracker)
			if err != nil {
				return nil, err
			}
			result[key] = item
		}
		closing, err := decoder.Token()
		if err != nil || closing != json.Delim('}') {
			return nil, errors.New(codeInvalidRequest)
		}
		return result, nil
	case '[':
		childPath := chatPathNone
		if path == chatPathTools {
			childPath = chatPathToolDecl
		}
		result := make([]any, 0)
		for decoder.More() {
			if path == chatPathTools {
				tracker.toolCount++
			}
			item, err := decodeStrictChatValue(decoder, raw, depth+1, childPath, budget, tracker)
			if err != nil {
				return nil, err
			}
			result = append(result, item)
		}
		closing, err := decoder.Token()
		if err != nil || closing != json.Delim(']') {
			return nil, errors.New(codeInvalidRequest)
		}
		return result, nil
	default:
		return nil, errors.New(codeInvalidRequest)
	}
}

func compactBoundedToolParameters(raw []byte) rawToolParameters {
	const limit = app.MaxToolSchemaBytes + 1
	buf := make([]byte, 0, min(len(raw), 4096))
	inString := false
	runStart := 0
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if inString {
			if c == '\\' {
				if i+1 < len(raw) {
					i++
				}
				if len(buf)+(i-runStart+1) >= limit {
					buf, _ = appendBoundedCompact(buf, raw[runStart:i+1], limit)
					return rawToolParameters(buf)
				}
				continue
			}
			if c == '"' {
				inString = false
			}
			if len(buf)+(i-runStart+1) >= limit {
				buf, _ = appendBoundedCompact(buf, raw[runStart:i+1], limit)
				return rawToolParameters(buf)
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case ' ', '\t', '\r', '\n':
			if runStart < i {
				var full bool
				buf, full = appendBoundedCompact(buf, raw[runStart:i], limit)
				if full {
					return rawToolParameters(buf)
				}
			}
			runStart = i + 1
			continue
		}
		if len(buf)+(i-runStart+1) >= limit {
			buf, _ = appendBoundedCompact(buf, raw[runStart:i+1], limit)
			return rawToolParameters(buf)
		}
	}
	if runStart < len(raw) {
		buf, _ = appendBoundedCompact(buf, raw[runStart:], limit)
	}
	return rawToolParameters(buf)
}

func appendBoundedCompact(buf, chunk []byte, limit int) ([]byte, bool) {
	if len(chunk) == 0 {
		return buf, len(buf) >= limit
	}
	remaining := limit - len(buf)
	if remaining <= 0 {
		return buf, true
	}
	if len(chunk) > remaining {
		chunk = chunk[:remaining]
	}
	needed := len(buf) + len(chunk)
	if needed > cap(buf) {
		nextCap := cap(buf) * 2
		if nextCap < needed {
			nextCap = needed
		}
		if nextCap > limit {
			nextCap = limit
		}
		next := make([]byte, len(buf), nextCap)
		copy(next, buf)
		clear(buf)
		buf = next
	}
	buf = append(buf, chunk...)
	return buf, len(buf) >= limit
}

func validateStrictChatObjectBody(decoder *json.Decoder, depth int, budget *chatJSONBudget) error {
	seen := make(map[string]struct{})
	for decoder.More() {
		if err := budget.consumeKey(); err != nil {
			return err
		}
		keyToken, err := decoder.Token()
		if err != nil {
			return err
		}
		key, ok := keyToken.(string)
		if !ok {
			return errors.New(codeInvalidRequest)
		}
		if _, duplicate := seen[key]; duplicate {
			return errors.New(codeInvalidRequest)
		}
		seen[key] = struct{}{}
		if err := validateStrictChatValue(decoder, depth+1, budget); err != nil {
			return err
		}
	}
	closing, err := decoder.Token()
	if err != nil || closing != json.Delim('}') {
		return errors.New(codeInvalidRequest)
	}
	return nil
}

func validateStrictChatValue(decoder *json.Decoder, depth int, budget *chatJSONBudget) error {
	if depth > maxChatJSONDepth {
		return errors.New(codeInvalidRequest)
	}
	if err := budget.consumeToken(); err != nil {
		return err
	}
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	delimiter, composite := token.(json.Delim)
	if !composite {
		return nil
	}
	switch delimiter {
	case '{':
		return validateStrictChatObjectBody(decoder, depth, budget)
	case '[':
		for decoder.More() {
			if err := validateStrictChatValue(decoder, depth+1, budget); err != nil {
				return err
			}
		}
		closing, err := decoder.Token()
		if err != nil || closing != json.Delim(']') {
			return errors.New(codeInvalidRequest)
		}
		return nil
	default:
		return errors.New(codeInvalidRequest)
	}
}
