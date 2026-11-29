package googlegemini

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/abenzerps/w8ro/internal/app"
)

type googleExecutionResponse struct {
	Candidates    []json.RawMessage             `json:"candidates"`
	UsageMetadata *googleExecutionUsageMetadata `json:"usageMetadata"`
	Error         *struct {
		Code    int    `json:"code"`
		Status  string `json:"status"`
		Message string `json:"message"`
	} `json:"error"`
}

type googleExecutionUsageMetadata struct {
	PromptTokenCount     uint64  `json:"promptTokenCount"`
	CandidatesTokenCount uint64  `json:"candidatesTokenCount"`
	TotalTokenCount      *uint64 `json:"totalTokenCount"`
	ThoughtsTokenCount   uint64  `json:"thoughtsTokenCount"`
}

type googleExecutionCandidate struct {
	Content *struct {
		Role  string            `json:"role"`
		Parts []json.RawMessage `json:"parts"`
	} `json:"content"`
	FinishReason string `json:"finishReason"`
}

type googleToolCall struct {
	name      app.ToolName
	arguments app.ToolArguments
	signature []byte
	// upstreamCallID is the provider-private Google Personal upstream
	// functionCall.id (raw JSON-encoded bytes) captured by the Personal
	// translation. It never reaches internal/app or any public surface.
	upstreamCallID []byte
}

func (call *googleToolCall) dispose() {
	if call == nil {
		return
	}
	clear(call.signature)
	clear(call.upstreamCallID)
	*call = googleToolCall{}
}

type executionChunkItem struct {
	event     app.ExecutionEvent
	toolIndex int
	isTool    bool
}

type translatedExecutionChunk struct {
	items                  []executionChunkItem
	tools                  []googleToolCall
	valid                  bool
	successfulFinish       bool
	suppressedThoughtParts int
	providerError          *googleExecutionError
}

func (chunk *translatedExecutionChunk) dispose() {
	if chunk == nil {
		return
	}
	for index := range chunk.tools {
		chunk.tools[index].dispose()
	}
	chunk.tools = nil
}

func translateGoogleExecutionChunk(value []byte) (translatedExecutionChunk, error) {
	if len(value) == 0 || bytes.Equal(value, []byte("[DONE]")) || !utf8.Valid(value) || !uniqueExecutionJSON(value) {
		return translatedExecutionChunk{}, errExecutionTranslation
	}
	return translateValidatedGoogleExecutionChunk(value)
}

func translateValidatedGoogleExecutionChunk(value []byte) (translatedExecutionChunk, error) {
	chunk := translatedExecutionChunk{}
	var response googleExecutionResponse
	if json.Unmarshal(value, &response) != nil {
		return chunk, errExecutionTranslation
	}
	defer func() {
		for index := range response.Candidates {
			clear(response.Candidates[index])
		}
	}()
	if response.Error != nil {
		if len(response.Candidates) != 0 || response.UsageMetadata != nil {
			chunk.valid = true
			return chunk, errExecutionTranslation
		}
		if len(value) > maxExecutionErrorBytes {
			chunk.providerError = &googleExecutionError{}
			return chunk, nil
		}
		fields, ok := decodeGoogleExecutionError(value)
		if !ok {
			return chunk, errExecutionTranslation
		}
		chunk.providerError = &fields
		return chunk, nil
	}
	var candidate *googleExecutionCandidate
	if len(response.Candidates) >= 1 {
		candidate = &googleExecutionCandidate{}
		if json.Unmarshal(response.Candidates[0], candidate) != nil ||
			!safeDecodedProviderString(candidate.FinishReason) {
			return chunk, errExecutionTranslation
		}
		if candidate.Content != nil {
			defer func() {
				for index := range candidate.Content.Parts {
					clear(candidate.Content.Parts[index])
				}
			}()
			if !safeDecodedProviderString(candidate.Content.Role) {
				return chunk, errExecutionTranslation
			}
			for _, rawPart := range candidate.Content.Parts {
				// A token-truncated function call is never an executable tool. Inspect the
				// terminal reason before validating possibly incomplete call fields.
				if truncatedFunctionCall(rawPart, candidate.FinishReason) {
					continue
				}
				partItems, tool, meaningful, suppressedThought, err := decodeGoogleExecutionPart(rawPart)
				chunk.valid = chunk.valid || meaningful
				if suppressedThought {
					chunk.suppressedThoughtParts++
				}
				if err != nil {
					return chunk, err
				}
				if tool != nil {
					chunk.tools = append(chunk.tools, *tool)
					chunk.items = append(chunk.items, executionChunkItem{
						toolIndex: len(chunk.tools) - 1, isTool: true,
					})
					continue
				}
				chunk.items = append(chunk.items, partItems...)
			}
		}
	}
	if response.UsageMetadata != nil {
		usage, ok := normalizedGoogleExecutionUsage(response.UsageMetadata)
		if !ok {
			return chunk, errExecutionTranslation
		}
		chunk.items = append(chunk.items, executionChunkItem{event: app.NewExecutionUsageEvent(usage)})
	}
	if candidate != nil && candidate.FinishReason != "" {
		chunk.successfulFinish = candidate.FinishReason == "STOP"
		reason := normalizedFinishReason(candidate.FinishReason)
		event, err := app.NewExecutionFinishEvent(reason)
		if err != nil {
			return chunk, errExecutionTranslation
		}
		chunk.items = append(chunk.items, executionChunkItem{event: event})
	}
	if len(chunk.tools) == 0 && (response.UsageMetadata != nil ||
		candidate != nil && candidate.FinishReason != "") {
		chunk.valid = true
	}
	return chunk, nil
}

func translatePersonalGoogleExecutionEvent(value []byte) (translatedExecutionChunk, error) {
	payload, owned, ok := personalGoogleExecutionResponsePayload(value)
	if !ok {
		return translatedExecutionChunk{}, errExecutionTranslation
	}
	if owned {
		defer clear(payload)
	}
	return translateValidatedGoogleExecutionChunk(payload)
}

func personalGoogleExecutionResponsePayload(value []byte) ([]byte, bool, bool) {
	if len(value) == 0 || bytes.Equal(value, []byte("[DONE]")) || !utf8.Valid(value) || !uniqueExecutionJSON(value) {
		return nil, false, false
	}
	var envelope struct {
		Response json.RawMessage `json:"response"`
	}
	if json.Unmarshal(value, &envelope) != nil {
		return nil, false, false
	}
	trimmed := bytes.TrimSpace(envelope.Response)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		clear(envelope.Response)
		return value, false, true
	}
	return envelope.Response, true, true
}

func decodeGoogleExecutionPart(
	value json.RawMessage,
) ([]executionChunkItem, *googleToolCall, bool, bool, error) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(value, &fields) != nil || fields == nil {
		return nil, nil, false, false, errExecutionTranslation
	}
	// Unknown part keys are tolerated: the Personal upstream adds fields over time
	// and every consumed field below is validated on its own.
	thought := false
	if raw, present := fields["thought"]; present {
		if json.Unmarshal(raw, &thought) != nil {
			return nil, nil, false, false, errExecutionTranslation
		}
	}
	suppressThought := thought
	var text string
	hasText := false
	if raw, present := fields["text"]; present && !suppressThought {
		if json.Unmarshal(raw, &text) != nil || !safeDecodedProviderString(text) {
			return nil, nil, false, false, errExecutionTranslation
		}
		hasText = text != ""
	}
	rawFunctionCall, hasFunctionCall := fields["functionCall"]
	hasFunctionCall = hasFunctionCall && !bytes.Equal(rawFunctionCall, []byte("null"))
	if hasText && hasFunctionCall {
		return nil, nil, true, false, errExecutionTranslation
	}
	if hasFunctionCall {
		rawSignature, present := fields["thoughtSignature"]
		if present && len(rawSignature) <= maxContinuationSignatureBytes && !validThoughtSignature(rawSignature) {
			return nil, nil, false, false, errContinuationUnavailable
		}
		call, err := decodeGoogleFunctionCall(rawFunctionCall)
		if err != nil {
			return nil, nil, false, false, err
		}
		if present && len(rawSignature) <= maxContinuationSignatureBytes {
			call.signature = bytes.Clone(rawSignature)
		}
		return nil, &call, false, false, nil
	}
	if hasText {
		event, err := app.NewExecutionContentEvent(text)
		if err != nil {
			return nil, nil, true, false, errExecutionTranslation
		}
		return []executionChunkItem{{event: event}}, nil, true, false, nil
	}
	return nil, nil, false, suppressThought, nil
}

func normalizedGoogleExecutionUsage(
	metadata *googleExecutionUsageMetadata,
) (app.ExecutionUsage, bool) {
	if metadata == nil {
		return app.ExecutionUsage{}, false
	}
	output := metadata.CandidatesTokenCount
	if metadata.TotalTokenCount != nil {
		if *metadata.TotalTokenCount < metadata.PromptTokenCount {
			return app.ExecutionUsage{}, false
		}
		output = *metadata.TotalTokenCount - metadata.PromptTokenCount
	} else {
		if output > ^uint64(0)-metadata.ThoughtsTokenCount {
			return app.ExecutionUsage{}, false
		}
		output += metadata.ThoughtsTokenCount
	}
	return app.NewExecutionUsage(metadata.PromptTokenCount, output), true
}

func decodeGoogleFunctionCall(value json.RawMessage) (googleToolCall, error) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(value, &fields) != nil || fields == nil {
		return googleToolCall{}, errContinuationUnavailable
	}
	// Unknown function-call keys are tolerated; "name", "args" and the Personal
	// "id" field below are each validated explicitly.
	rawName, namePresent := fields["name"]
	rawArguments, argumentsPresent := fields["args"]
	if !namePresent {
		return googleToolCall{}, errContinuationUnavailable
	}
	if !argumentsPresent || bytes.Equal(bytes.TrimSpace(rawArguments), []byte("null")) {
		rawArguments = json.RawMessage(`{}`)
	}
	var nameValue string
	if json.Unmarshal(rawName, &nameValue) != nil || !safeDecodedProviderString(nameValue) {
		return googleToolCall{}, errContinuationUnavailable
	}
	name, err := app.ParseToolName(nameValue)
	if err != nil {
		return googleToolCall{}, errContinuationUnavailable
	}
	arguments, err := app.NewToolArguments(rawArguments)
	if err != nil {
		return googleToolCall{}, errContinuationUnavailable
	}
	call := googleToolCall{name: name, arguments: arguments}
	if rawID, present := fields["id"]; present {
		if !validUpstreamFunctionCallID(rawID) {
			if len(rawID) > maxContinuationUpstreamIDBytes {
				return googleToolCall{}, errContinuationTooLarge
			}
			return googleToolCall{}, errContinuationUnavailable
		}
		call.upstreamCallID = bytes.Clone(rawID)
	}
	return call, nil
}

func validThoughtSignature(value json.RawMessage) bool {
	if len(value) == 0 || len(value) > maxContinuationSignatureBytes {
		return false
	}
	return validateThoughtSignatureBytes(value, make([]byte, len(value)))
}

// validateThoughtSignatureBytes uses caller-owned scratch so decoded signature
// bytes can be wiped on every return. Capacity is bounded by the raw JSON size;
// decoding never expands it, so append cannot leave an unwiped old allocation.
// Only the credential parser's lexical primitives are shared, not its 64 KiB
// string decoder or credential-specific allocation limit.
func validateThoughtSignatureBytes(value json.RawMessage, scratch []byte) bool {
	defer clear(scratch)
	if len(value) == 0 || len(value) > maxContinuationSignatureBytes || len(scratch) < len(value) {
		return false
	}
	parser := jsonByteParser{input: value}
	parser.skipWhitespace()
	if !parser.take('"') {
		return false
	}
	decoded := scratch[:0]
	var encoded [utf8.UTFMax]byte
	defer clear(encoded[:])
	for parser.offset < len(parser.input) {
		character := parser.input[parser.offset]
		parser.offset++
		switch character {
		case '"':
			parser.skipWhitespace()
			return parser.offset == len(parser.input) && len(decoded) > 0 && utf8.Valid(decoded) && !bytes.Contains(decoded, []byte(string(utf8.RuneError)))
		case '\\':
			if parser.offset >= len(parser.input) {
				return false
			}
			escape := parser.input[parser.offset]
			parser.offset++
			switch escape {
			case '"', '\\', '/':
				decoded = append(decoded, escape)
			case 'b':
				decoded = append(decoded, '\b')
			case 'f':
				decoded = append(decoded, '\f')
			case 'n':
				decoded = append(decoded, '\n')
			case 'r':
				decoded = append(decoded, '\r')
			case 't':
				decoded = append(decoded, '\t')
			case 'u':
				first, ok := parser.takeHexQuad()
				if !ok || first >= 0xdc00 && first <= 0xdfff {
					return false
				}
				point := rune(first)
				if first >= 0xd800 && first <= 0xdbff {
					if !parser.take('\\') || !parser.take('u') {
						return false
					}
					second, ok := parser.takeHexQuad()
					if !ok || second < 0xdc00 || second > 0xdfff {
						return false
					}
					point = 0x10000 + (rune(first)-0xd800)<<10 + rune(second) - 0xdc00
				}
				size := utf8.EncodeRune(encoded[:], point)
				decoded = append(decoded, encoded[:size]...)
				clear(encoded[:])
			default:
				return false
			}
		default:
			if character < 0x20 {
				return false
			}
			if character < utf8.RuneSelf {
				decoded = append(decoded, character)
				continue
			}
			parser.offset--
			point, size := utf8.DecodeRune(parser.input[parser.offset:])
			if point == utf8.RuneError {
				return false
			}
			decoded = append(decoded, parser.input[parser.offset:parser.offset+size]...)
			parser.offset += size
		}
	}
	return false
}

// validUpstreamFunctionCallID validates a Google Personal upstream
// functionCall.id: a single well-formed, non-empty, bounded, safe,
// marshal-stable JSON string with no trailing bytes.
// Marshal-stable means encoding/json.Marshal of these exact bytes as a
// json.RawMessage reproduces them byte-for-byte. It is required, not merely
// preferred, because the captured bytes are later re-marshaled verbatim as
// part of the outgoing googleExecutionRequest (json.Marshal(translated)),
// and Go's default encoder HTML-escapes '<', '>', '&', U+2028 and U+2029
// inside JSON strings. A value that would be altered by that pass cannot
// satisfy the byte-exact functionCall.id/functionResponse.id replay
// contract, so it is rejected fail-closed here rather than silently
// re-encoded on replay. Mirrors validThoughtSignature's shape with an
// independent bound; kept separate rather than shared so this new, narrower
// boundary carries no risk to the already-accepted signature validator.
func validUpstreamFunctionCallID(value json.RawMessage) bool {
	if len(value) == 0 || len(value) > maxContinuationUpstreamIDBytes {
		return false
	}
	parser := jsonByteParser{input: value}
	parser.skipWhitespace()
	decoded, ok := parser.parseString()
	if !ok {
		clear(decoded)
		return false
	}
	defer clear(decoded)
	parser.skipWhitespace()
	if parser.offset != len(parser.input) || len(decoded) == 0 || !utf8.Valid(decoded) ||
		bytes.Contains(decoded, []byte(string(utf8.RuneError))) {
		return false
	}
	return marshalStableJSONString(value)
}

// marshalStableJSONString reports whether encoding/json.Marshal of value as
// a json.RawMessage reproduces value byte-for-byte. Used to reject any
// otherwise-valid JSON string whose HTML-escaping re-encoding would silently
// diverge from the captured provider-private bytes.
func marshalStableJSONString(value json.RawMessage) bool {
	encoded, err := json.Marshal(value)
	defer clear(encoded)
	return err == nil && bytes.Equal(encoded, value)
}

func uniqueExecutionJSON(value []byte) bool {
	decoder := json.NewDecoder(bytes.NewReader(value))
	decoder.UseNumber()
	if !consumeUniqueExecutionJSON(decoder, 0) {
		return false
	}
	var trailing any
	return decoder.Decode(&trailing) == io.EOF
}

func consumeUniqueExecutionJSON(decoder *json.Decoder, depth int) bool {
	if depth > 64 {
		return false
	}
	token, err := decoder.Token()
	if err != nil {
		return false
	}
	delimiter, composite := token.(json.Delim)
	if !composite {
		return true
	}
	switch delimiter {
	case '{':
		keys := make(map[string]struct{})
		for decoder.More() {
			if len(keys) >= 4096 {
				return false
			}
			keyToken, keyErr := decoder.Token()
			key, ok := keyToken.(string)
			if keyErr != nil || !ok {
				return false
			}
			if _, duplicate := keys[key]; duplicate {
				return false
			}
			keys[key] = struct{}{}
			if !consumeUniqueExecutionJSON(decoder, depth+1) {
				return false
			}
		}
		closing, closeErr := decoder.Token()
		return closeErr == nil && closing == json.Delim('}')
	case '[':
		for decoder.More() {
			if !consumeUniqueExecutionJSON(decoder, depth+1) {
				return false
			}
		}
		closing, closeErr := decoder.Token()
		return closeErr == nil && closing == json.Delim(']')
	default:
		return false
	}
}

func safeDecodedProviderString(value string) bool {
	return utf8.ValidString(value) && !strings.ContainsRune(value, utf8.RuneError)
}

func normalizedFinishReason(value string) app.ExecutionFinishReason {
	switch value {
	case "STOP":
		return app.ExecutionFinishStop
	case "MAX_TOKENS":
		return app.ExecutionFinishLength
	case "SAFETY", "RECITATION", "PROHIBITED_CONTENT", "SPII", "BLOCKLIST", "IMAGE_SAFETY":
		return app.ExecutionFinishContentFilter
	default:
		return app.ExecutionFinishStop
	}
}

func truncatedFunctionCall(raw json.RawMessage, finish string) bool {
	if finish != "MAX_TOKENS" {
		return false
	}
	var fields map[string]json.RawMessage
	err := json.Unmarshal(raw, &fields)
	call, present := fields["functionCall"]
	present = present && !bytes.Equal(bytes.TrimSpace(call), []byte("null"))
	for _, field := range fields {
		clear(field)
	}
	return err == nil && present
}
