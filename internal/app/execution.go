package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"math"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/core/models"
	corerouter "github.com/abenzerps/w8ro/internal/core/router"
)

// Executor is the application-owned normalized execution boundary. Concrete
// providers own credential access and transport details; neither crosses this
// port. Execute calls consume synchronously and in upstream event order.
type Executor interface {
	Execute(
		context.Context,
		accounts.Account,
		ExecutionRequest,
		ExecutionEventConsumer,
	) ExecutionFailure
}

// PreferredAccountAccessor optionally supplies a continuation hint to the app.
// providerID scopes composition delegation; a miss never restricts execution.
// Implementations return only account identity and do not refresh hint lifetime.
type PreferredAccountAccessor interface {
	PreferredAccount(providerID accounts.ProviderID, callIDs []string) (accounts.AccountID, bool)
}

type ExecutionEventConsumer func(ExecutionEvent) error

type ExecutionModelIdentity struct {
	providerID accounts.ProviderID
	variant    models.ServingVariant
}

func NewExecutionModelIdentity(
	providerID accounts.ProviderID,
	variant models.ServingVariant,
) (ExecutionModelIdentity, error) {
	identity := ExecutionModelIdentity{providerID: providerID, variant: variant}
	if identity.Validate() != nil {
		return ExecutionModelIdentity{}, executionError("invalid_request")
	}
	return identity, nil
}

func (identity ExecutionModelIdentity) ProviderID() accounts.ProviderID { return identity.providerID }
func (identity ExecutionModelIdentity) Variant() models.ServingVariant  { return identity.variant }

func (identity ExecutionModelIdentity) Validate() error {
	if identity.providerID.Validate() != nil || identity.variant.Validate() != nil {
		return executionError("invalid_request")
	}
	return nil
}

type ToolName struct{ value string }

func ParseToolName(value string) (ToolName, error) {
	name := ToolName{value: value}
	if name.Validate() != nil {
		return ToolName{}, executionError("invalid_request")
	}
	return name, nil
}

func (name ToolName) String() string { return name.value }

func (name ToolName) Validate() error {
	if len(name.value) == 0 || len(name.value) > 64 || !asciiLetterOrUnderscore(name.value[0]) {
		return executionError("invalid_request")
	}
	for index := 1; index < len(name.value); index++ {
		character := name.value[index]
		if !asciiLetterOrUnderscore(character) && (character < '0' || character > '9') && character != '-' {
			return executionError("invalid_request")
		}
	}
	return nil
}

func asciiLetterOrUnderscore(value byte) bool {
	return value == '_' || value >= 'A' && value <= 'Z' || value >= 'a' && value <= 'z'
}

type ToolArguments struct {
	value []byte
	valid bool
}

func NewToolArguments(value []byte) (ToolArguments, error) {
	decoded, compact, err := decodeStrictJSON(value)
	if err != nil {
		return ToolArguments{}, executionError("invalid_request")
	}
	if _, object := decoded.(map[string]any); !object {
		return ToolArguments{}, executionError("invalid_request")
	}
	return ToolArguments{value: compact, valid: true}, nil
}

func (arguments ToolArguments) JSON() []byte { return bytes.Clone(arguments.value) }

func (arguments ToolArguments) Validate() error {
	if !arguments.valid || len(arguments.value) == 0 {
		return executionError("invalid_request")
	}
	return nil
}

// CanonicalDigest produces a canonical semantic digest for continuation argument equality. Unlike byte-exact comparison, semantically equivalent serializations (different object key order or \uXXXX escapes vs raw UTF-8) hash to the same digest: encoding/json sorts map keys at every level, decoding normalizes escaped and raw strings into the same Go string, and marshaling re-escapes both consistently. Because decodeStrictJSON enables UseNumber, number literals retain their text form so 1 and 1.0 intentionally produce distinct digests. Outbound wire bytes are unaffected because arguments forwarded upstream remain clones of the client's original bytes.
func (arguments ToolArguments) CanonicalDigest() ([sha256.Size]byte, bool) {
	if !arguments.valid || len(arguments.value) == 0 {
		return [sha256.Size]byte{}, false
	}
	decoded, _, err := decodeStrictJSON(arguments.value)
	if err != nil {
		return [sha256.Size]byte{}, false
	}
	encoded, err := json.Marshal(decoded)
	if err != nil {
		return [sha256.Size]byte{}, false
	}
	return sha256.Sum256(encoded), true
}

type ToolDeclaration struct {
	name        ToolName
	description string
	schema      ToolSchema
}

func NewToolDeclaration(
	name ToolName,
	description string,
	schema ToolSchema,
) (ToolDeclaration, error) {
	declaration := ToolDeclaration{name: name, description: description, schema: cloneToolSchema(schema)}
	if declaration.Validate() != nil {
		return ToolDeclaration{}, executionError("invalid_request")
	}
	return declaration, nil
}

func (declaration ToolDeclaration) Name() ToolName      { return declaration.name }
func (declaration ToolDeclaration) Description() string { return declaration.description }
func (declaration ToolDeclaration) Schema() ToolSchema  { return cloneToolSchema(declaration.schema) }
func (declaration ToolDeclaration) Validate() error {
	if declaration.name.Validate() != nil || !utf8.ValidString(declaration.description) ||
		declaration.schema.Validate() != nil {
		return executionError("invalid_request")
	}
	return nil
}

type ToolCall struct {
	id        string
	name      ToolName
	arguments ToolArguments
}

func NewToolCall(id string, name ToolName, arguments ToolArguments) (ToolCall, error) {
	call := ToolCall{id: id, name: name, arguments: cloneToolArguments(arguments)}
	if call.Validate() != nil {
		return ToolCall{}, executionError("invalid_request")
	}
	return call, nil
}

func (call ToolCall) ID() string               { return call.id }
func (call ToolCall) Name() ToolName           { return call.name }
func (call ToolCall) Arguments() ToolArguments { return cloneToolArguments(call.arguments) }
func (call ToolCall) Validate() error {
	if !validExecutionID(call.id) || call.name.Validate() != nil || call.arguments.Validate() != nil {
		return executionError("invalid_request")
	}
	return nil
}

type ToolResult struct {
	callID  string
	name    ToolName
	content string
	parts   []ToolResultPart
}

type ToolResultPart struct {
	text  string
	image ExecutionImage
}

func NewToolResultTextPart(text string) (ToolResultPart, error) {
	if !utf8.ValidString(text) {
		return ToolResultPart{}, executionError("invalid_request")
	}
	return ToolResultPart{text: text}, nil
}

func NewToolResultImagePart(image ExecutionImage) (ToolResultPart, error) {
	if err := image.Validate(); err != nil {
		return ToolResultPart{}, err
	}
	return ToolResultPart{image: image}, nil
}

func (part ToolResultPart) Text() (string, bool) {
	return part.text, part.image == (ExecutionImage{})
}

func (part ToolResultPart) Image() (ExecutionImage, bool) {
	return part.image, part.image != (ExecutionImage{})
}

// JoinToolResultText projects the nonempty text parts in input order.
func JoinToolResultText(parts []ToolResultPart) string {
	size, count := 0, 0
	for _, part := range parts {
		if text, ok := part.Text(); ok && text != "" {
			size += len(text)
			count++
		}
	}
	if count == 0 {
		return ""
	}
	var joined strings.Builder
	joined.Grow(size + count - 1)
	for _, part := range parts {
		if text, ok := part.Text(); ok && text != "" {
			if joined.Len() != 0 {
				joined.WriteByte('\n')
			}
			joined.WriteString(text)
		}
	}
	return joined.String()
}

func NewToolResult(callID string, name ToolName, content string) (ToolResult, error) {
	result := ToolResult{callID: callID, name: name, content: content}
	if result.Validate() != nil {
		return ToolResult{}, executionError("invalid_request")
	}
	return result, nil
}

func NewImageToolResult(callID string, name ToolName, parts []ToolResultPart) (ToolResult, error) {
	result := ToolResult{callID: callID, name: name, parts: slices.Clone(parts)}
	if result.parts == nil || result.Validate() != nil {
		return ToolResult{}, executionError("invalid_request")
	}
	return result, nil
}

func (result ToolResult) CallID() string { return result.callID }
func (result ToolResult) Name() ToolName { return result.name }

// Content is the legacy text result. Image results are read through Parts.
func (result ToolResult) Content() string { return result.content }
func (result ToolResult) Parts() []ToolResultPart {
	return slices.Clone(result.parts)
}

func (result ToolResult) Validate() error {
	if !validExecutionID(result.callID) || result.name.Validate() != nil || !utf8.ValidString(result.content) {
		return executionError("invalid_request")
	}
	if result.parts != nil {
		hasImage := false
		for _, part := range result.parts {
			if _, ok := part.Image(); ok {
				hasImage = true
			}
		}
		if !hasImage || result.content != "" {
			return executionError("invalid_request")
		}
	}
	return nil
}

func validExecutionID(value string) bool {
	if len(value) == 0 || len(value) > 255 {
		return false
	}
	for index := range len(value) {
		if value[index] < 0x21 || value[index] > 0x7e {
			return false
		}
	}
	return true
}

type ExecutionContentKind uint8

const (
	ExecutionContentText ExecutionContentKind = iota + 1
	ExecutionContentToolCall
	ExecutionContentToolResult
	ExecutionContentImage
)

type ExecutionContent struct {
	kind       ExecutionContentKind
	text       string
	toolCall   ToolCall
	toolResult ToolResult
	image      ExecutionImage
}

func NewTextExecutionContent(text string) (ExecutionContent, error) {
	content := ExecutionContent{kind: ExecutionContentText, text: text}
	if content.Validate() != nil {
		return ExecutionContent{}, executionError("invalid_request")
	}
	return content, nil
}

func NewToolCallExecutionContent(call ToolCall) (ExecutionContent, error) {
	content := ExecutionContent{kind: ExecutionContentToolCall, toolCall: cloneToolCall(call)}
	if content.Validate() != nil {
		return ExecutionContent{}, executionError("invalid_request")
	}
	return content, nil
}

func NewToolResultExecutionContent(result ToolResult) (ExecutionContent, error) {
	content := ExecutionContent{kind: ExecutionContentToolResult, toolResult: result}
	if content.Validate() != nil {
		return ExecutionContent{}, executionError("invalid_request")
	}
	return content, nil
}

func NewImageExecutionContent(image ExecutionImage) (ExecutionContent, error) {
	if err := image.Validate(); err != nil {
		return ExecutionContent{}, err
	}
	return ExecutionContent{kind: ExecutionContentImage, image: image}, nil
}

func (content ExecutionContent) Kind() ExecutionContentKind { return content.kind }
func (content ExecutionContent) Text() (string, bool) {
	return content.text, content.kind == ExecutionContentText
}
func (content ExecutionContent) ToolCall() (ToolCall, bool) {
	return cloneToolCall(content.toolCall), content.kind == ExecutionContentToolCall
}
func (content ExecutionContent) ToolResult() (ToolResult, bool) {
	return content.toolResult, content.kind == ExecutionContentToolResult
}
func (content ExecutionContent) Image() (ExecutionImage, bool) {
	return content.image, content.kind == ExecutionContentImage
}
func (content ExecutionContent) Validate() error {
	if content.kind != ExecutionContentImage && content.image != (ExecutionImage{}) {
		return executionError("invalid_request")
	}
	switch content.kind {
	case ExecutionContentText:
		if content.text == "" || !utf8.ValidString(content.text) || !content.toolCall.isZero() ||
			!content.toolResult.isZero() {
			return executionError("invalid_request")
		}
	case ExecutionContentToolCall:
		if content.text != "" || content.toolCall.Validate() != nil || !content.toolResult.isZero() {
			return executionError("invalid_request")
		}
	case ExecutionContentToolResult:
		if content.text != "" || !content.toolCall.isZero() || content.toolResult.Validate() != nil {
			return executionError("invalid_request")
		}
	case ExecutionContentImage:
		if content.text != "" || !content.toolCall.isZero() || !content.toolResult.isZero() || content.image.Validate() != nil {
			return executionError("invalid_request")
		}
	default:
		return executionError("invalid_request")
	}
	return nil
}

type ExecutionMessageRole string

const (
	ExecutionRoleSystem    ExecutionMessageRole = "system"
	ExecutionRoleUser      ExecutionMessageRole = "user"
	ExecutionRoleAssistant ExecutionMessageRole = "assistant"
	ExecutionRoleTool      ExecutionMessageRole = "tool"
)

func (role ExecutionMessageRole) Validate() error {
	switch role {
	case ExecutionRoleSystem, ExecutionRoleUser, ExecutionRoleAssistant, ExecutionRoleTool:
		return nil
	default:
		return executionError("invalid_request")
	}
}

type ExecutionMessage struct {
	role    ExecutionMessageRole
	content []ExecutionContent
}

func NewExecutionMessage(
	role ExecutionMessageRole,
	content []ExecutionContent,
) (ExecutionMessage, error) {
	message := ExecutionMessage{role: role, content: cloneExecutionContent(content)}
	if message.Validate() != nil {
		return ExecutionMessage{}, executionError("invalid_request")
	}
	return message, nil
}

func (message ExecutionMessage) Role() ExecutionMessageRole { return message.role }
func (message ExecutionMessage) Content() []ExecutionContent {
	return cloneExecutionContent(message.content)
}

func (message ExecutionMessage) HasImageInput() bool {
	for _, item := range message.content {
		if item.kind == ExecutionContentImage || item.kind == ExecutionContentToolResult && item.toolResult.parts != nil {
			return true
		}
	}
	return false
}

func (message ExecutionMessage) Validate() error {
	if message.role.Validate() != nil || len(message.content) == 0 {
		return executionError("invalid_request")
	}
	for _, content := range message.content {
		if content.Validate() != nil {
			return executionError("invalid_request")
		}
		switch message.role {
		case ExecutionRoleSystem:
			if content.kind != ExecutionContentText {
				return executionError("invalid_request")
			}
		case ExecutionRoleUser:
			if content.kind != ExecutionContentText && content.kind != ExecutionContentImage {
				return executionError("invalid_request")
			}
		case ExecutionRoleAssistant:
			if content.kind != ExecutionContentText && content.kind != ExecutionContentToolCall {
				return executionError("invalid_request")
			}
		case ExecutionRoleTool:
			if content.kind != ExecutionContentToolResult {
				return executionError("invalid_request")
			}
		}
	}
	return nil
}

type GenerationParametersInput struct {
	Temperature     *float64
	TopP            *float64
	MaxOutputTokens *uint64
}

type GenerationParameters struct {
	temperature            float64
	temperaturePresent     bool
	topP                   float64
	topPPresent            bool
	maxOutputTokens        uint64
	maxOutputTokensPresent bool
}

func NewGenerationParameters(input GenerationParametersInput) (GenerationParameters, error) {
	parameters := GenerationParameters{}
	if input.Temperature != nil {
		parameters.temperature = *input.Temperature
		parameters.temperaturePresent = true
	}
	if input.TopP != nil {
		parameters.topP = *input.TopP
		parameters.topPPresent = true
	}
	if input.MaxOutputTokens != nil {
		parameters.maxOutputTokens = *input.MaxOutputTokens
		parameters.maxOutputTokensPresent = true
	}
	if parameters.Validate() != nil {
		return GenerationParameters{}, executionError("invalid_request")
	}
	return parameters, nil
}

func (parameters GenerationParameters) Temperature() (float64, bool) {
	return parameters.temperature, parameters.temperaturePresent
}
func (parameters GenerationParameters) TopP() (float64, bool) {
	return parameters.topP, parameters.topPPresent
}
func (parameters GenerationParameters) MaxOutputTokens() (uint64, bool) {
	return parameters.maxOutputTokens, parameters.maxOutputTokensPresent
}
func (parameters GenerationParameters) Validate() error {
	if parameters.temperaturePresent {
		if math.IsNaN(parameters.temperature) || math.IsInf(parameters.temperature, 0) ||
			parameters.temperature < 0 || parameters.temperature > 2 {
			return executionError("invalid_request")
		}
	} else if parameters.temperature != 0 {
		return executionError("invalid_request")
	}
	if parameters.topPPresent {
		if math.IsNaN(parameters.topP) || math.IsInf(parameters.topP, 0) ||
			parameters.topP < 0 || parameters.topP > 1 {
			return executionError("invalid_request")
		}
	} else if parameters.topP != 0 {
		return executionError("invalid_request")
	}
	if parameters.maxOutputTokensPresent {
		if parameters.maxOutputTokens == 0 {
			return executionError("invalid_request")
		}
	} else if parameters.maxOutputTokens != 0 {
		return executionError("invalid_request")
	}
	return nil
}

type ExecutionRequestInput struct {
	Model      ExecutionModelIdentity
	Messages   []ExecutionMessage
	Tools      []ToolDeclaration
	Generation GenerationParameters
	Stream     bool
	// ExactAccount is an inseparable exact-account/no-failover constraint.
	// Absence leaves account selection to the application routing layer.
	ExactAccount *accounts.AccountID
}

type ExecutionRequest struct {
	authRetryUsed       bool
	model               ExecutionModelIdentity
	messages            []ExecutionMessage
	tools               []ToolDeclaration
	generation          GenerationParameters
	stream              bool
	exactAccount        accounts.AccountID
	exactAccountPresent bool
}

func NewExecutionRequest(input ExecutionRequestInput) (ExecutionRequest, error) {
	request := ExecutionRequest{
		model:      input.Model,
		messages:   cloneExecutionMessages(input.Messages),
		tools:      cloneToolDeclarations(input.Tools),
		generation: input.Generation,
		stream:     input.Stream,
	}
	if input.ExactAccount != nil {
		request.exactAccount = *input.ExactAccount
		request.exactAccountPresent = true
	}
	if request.Validate() != nil {
		return ExecutionRequest{}, executionError("invalid_request")
	}
	return request, nil
}

// CredentialRetryUsed is app-owned request-local recovery state, never client input.
func (request ExecutionRequest) CredentialRetryUsed() bool { return request.authRetryUsed }

func (request ExecutionRequest) Model() ExecutionModelIdentity { return request.model }
func (request ExecutionRequest) Messages() []ExecutionMessage {
	return cloneExecutionMessages(request.messages)
}

func (request ExecutionRequest) RequiresImageInput() bool {
	return slices.ContainsFunc(request.messages, ExecutionMessage.HasImageInput)
}

func (request ExecutionRequest) HasImageURL() bool {
	for _, message := range request.messages {
		for _, content := range message.content {
			if _, ok := content.image.URL(); ok {
				return true
			}
			for _, part := range content.toolResult.parts {
				if _, ok := part.image.URL(); ok {
					return true
				}
			}
		}
	}
	return false
}

// currentTurnCallIDs reads owned request data without cloning message content
// or argument bytes. Only the returned ID slice is allocated, when needed.
func (request ExecutionRequest) currentTurnCallIDs() []string {
	start := 0
	for index := len(request.messages) - 1; index >= 0; index-- {
		if request.messages[index].role == ExecutionRoleUser {
			start = index + 1
			break
		}
	}
	var callIDs []string
	for _, message := range request.messages[start:] {
		if message.role != ExecutionRoleAssistant {
			continue
		}
		for _, content := range message.content {
			if content.kind == ExecutionContentToolCall {
				callIDs = append(callIDs, content.toolCall.id)
			}
		}
	}
	return callIDs
}

func (request ExecutionRequest) Tools() []ToolDeclaration {
	return cloneToolDeclarations(request.tools)
}
func (request ExecutionRequest) Generation() GenerationParameters { return request.generation }
func (request ExecutionRequest) Stream() bool                     { return request.stream }
func (request ExecutionRequest) ExactAccountConstraint() (accounts.AccountID, bool) {
	return request.exactAccount, request.exactAccountPresent
}
func (request ExecutionRequest) Validate() error {
	if request.model.Validate() != nil || len(request.messages) == 0 || request.generation.Validate() != nil {
		return executionError("invalid_request")
	}
	if request.exactAccountPresent {
		if request.exactAccount.Validate() != nil {
			return executionError("invalid_request")
		}
	} else if request.exactAccount != (accounts.AccountID{}) {
		return executionError("invalid_request")
	}
	for _, message := range request.messages {
		if message.Validate() != nil {
			return executionError("invalid_request")
		}
	}
	seenTools := make(map[string]struct{}, len(request.tools))
	var schemaBudget ToolSchemaBudget
	for index, tool := range request.tools {
		if err := schemaBudget.Add(index, tool.schema); err != nil {
			return err
		}
		if tool.Validate() != nil {
			return executionError("invalid_request")
		}
		name := tool.name.String()
		if _, duplicate := seenTools[name]; duplicate {
			return executionError("invalid_request")
		}
		seenTools[name] = struct{}{}
	}
	return nil
}

type ExecutionUsage struct {
	inputTokens  uint64
	outputTokens uint64
}

func NewExecutionUsage(inputTokens, outputTokens uint64) ExecutionUsage {
	return ExecutionUsage{inputTokens: inputTokens, outputTokens: outputTokens}
}

func (usage ExecutionUsage) InputTokens() uint64  { return usage.inputTokens }
func (usage ExecutionUsage) OutputTokens() uint64 { return usage.outputTokens }

type ExecutionFinishReason string

const (
	ExecutionFinishStop          ExecutionFinishReason = "stop"
	ExecutionFinishLength        ExecutionFinishReason = "length"
	ExecutionFinishToolCalls     ExecutionFinishReason = "tool_calls"
	ExecutionFinishContentFilter ExecutionFinishReason = "content_filter"
)

func (reason ExecutionFinishReason) Validate() error {
	switch reason {
	case ExecutionFinishStop, ExecutionFinishLength, ExecutionFinishToolCalls,
		ExecutionFinishContentFilter:
		return nil
	default:
		return executionError("execution_event_invalid")
	}
}

type ExecutionEventKind uint8

const (
	ExecutionEventContent ExecutionEventKind = iota + 1
	ExecutionEventToolCall
	ExecutionEventUsage
	ExecutionEventFinish
)

type ExecutionEvent struct {
	kind                 ExecutionEventKind
	text                 string
	call                 ToolCall
	usage                ExecutionUsage
	finish               ExecutionFinishReason
	sourceAccount        accounts.AccountID
	sourceAccountPresent bool
}

func NewExecutionContentEvent(text string) (ExecutionEvent, error) {
	event := ExecutionEvent{kind: ExecutionEventContent, text: text}
	if event.Validate() != nil {
		return ExecutionEvent{}, executionError("execution_event_invalid")
	}
	return event, nil
}

func NewExecutionToolCallEvent(call ToolCall) (ExecutionEvent, error) {
	event := ExecutionEvent{kind: ExecutionEventToolCall, call: cloneToolCall(call)}
	if event.Validate() != nil {
		return ExecutionEvent{}, executionError("execution_event_invalid")
	}
	return event, nil
}

func NewExecutionUsageEvent(usage ExecutionUsage) ExecutionEvent {
	return ExecutionEvent{kind: ExecutionEventUsage, usage: usage}
}

func NewExecutionFinishEvent(reason ExecutionFinishReason) (ExecutionEvent, error) {
	event := ExecutionEvent{kind: ExecutionEventFinish, finish: reason}
	if event.Validate() != nil {
		return ExecutionEvent{}, executionError("execution_event_invalid")
	}
	return event, nil
}

func (event ExecutionEvent) Kind() ExecutionEventKind { return event.kind }
func (event ExecutionEvent) Content() (string, bool) {
	return event.text, event.kind == ExecutionEventContent
}
func (event ExecutionEvent) ToolCall() (ToolCall, bool) {
	return cloneToolCall(event.call), event.kind == ExecutionEventToolCall
}
func (event ExecutionEvent) Usage() (ExecutionUsage, bool) {
	return event.usage, event.kind == ExecutionEventUsage
}
func (event ExecutionEvent) Finish() (ExecutionFinishReason, bool) {
	return event.finish, event.kind == ExecutionEventFinish
}
func (event ExecutionEvent) SourceAccount() (accounts.AccountID, bool) {
	return event.sourceAccount, event.sourceAccountPresent
}

func WithExecutionEventSourceAccount(
	event ExecutionEvent,
	accountID accounts.AccountID,
) (ExecutionEvent, error) {
	if event.kind != ExecutionEventToolCall || accountID.Validate() != nil ||
		event.Validate() != nil ||
		(event.sourceAccountPresent && event.sourceAccount != accountID) {
		return ExecutionEvent{}, executionError("execution_event_invalid")
	}
	event.sourceAccount = accountID
	event.sourceAccountPresent = true
	if event.Validate() != nil {
		return ExecutionEvent{}, executionError("execution_event_invalid")
	}
	return event, nil
}

func (event ExecutionEvent) Validate() error {
	if event.sourceAccountPresent {
		if event.kind != ExecutionEventToolCall || event.sourceAccount.Validate() != nil {
			return executionError("execution_event_invalid")
		}
	} else if event.sourceAccount != (accounts.AccountID{}) {
		return executionError("execution_event_invalid")
	}
	switch event.kind {
	case ExecutionEventContent:
		if event.text == "" || !utf8.ValidString(event.text) || !event.call.isZero() ||
			event.usage != (ExecutionUsage{}) || event.finish != "" {
			return executionError("execution_event_invalid")
		}
	case ExecutionEventToolCall:
		if event.text != "" || event.call.Validate() != nil || event.usage != (ExecutionUsage{}) ||
			event.finish != "" {
			return executionError("execution_event_invalid")
		}
	case ExecutionEventUsage:
		if event.text != "" || !event.call.isZero() || event.finish != "" {
			return executionError("execution_event_invalid")
		}
	case ExecutionEventFinish:
		if event.text != "" || !event.call.isZero() || event.usage != (ExecutionUsage{}) ||
			event.finish.Validate() != nil {
			return executionError("execution_event_invalid")
		}
	default:
		return executionError("execution_event_invalid")
	}
	return nil
}

type ExecutionFailureFact string

const (
	ExecutionFailureModelNotEntitled                  ExecutionFailureFact = "model_not_entitled"
	ExecutionFailureAccountRestricted                 ExecutionFailureFact = "account_restricted"
	ExecutionFailureCompatibilityUpdateRequired       ExecutionFailureFact = "compatibility_update_required"
	ExecutionFailureClientUpdateRequired              ExecutionFailureFact = "client_update_required"
	ExecutionFailureRateLimited                       ExecutionFailureFact = "rate_limited"
	ExecutionFailureUpstreamRefused                   ExecutionFailureFact = "upstream_refused"
	ExecutionFailureDefinitiveAuthRejection           ExecutionFailureFact = "definitive_auth_rejection"
	ExecutionFailureDefinitivePreExecutionUnavailable ExecutionFailureFact = "definitive_pre_execution_unavailable"
	ExecutionFailurePermissionDenied                  ExecutionFailureFact = "permission_denied"
	ExecutionFailureInvalidRequest                    ExecutionFailureFact = "invalid_request"
	ExecutionFailureUnsupportedModel                  ExecutionFailureFact = "unsupported_model"
	ExecutionFailureAmbiguousTransport                ExecutionFailureFact = "ambiguous_transport"
	ExecutionFailureResponseStarted                   ExecutionFailureFact = "response_started"
	ExecutionFailureCancellation                      ExecutionFailureFact = "cancellation"
)

func (fact ExecutionFailureFact) Validate() error {
	switch fact {
	case ExecutionFailureModelNotEntitled, ExecutionFailureAccountRestricted, ExecutionFailureCompatibilityUpdateRequired, ExecutionFailureClientUpdateRequired,
		ExecutionFailureRateLimited, ExecutionFailureUpstreamRefused,
		ExecutionFailureDefinitiveAuthRejection,
		ExecutionFailureDefinitivePreExecutionUnavailable,
		ExecutionFailurePermissionDenied,
		ExecutionFailureInvalidRequest,
		ExecutionFailureUnsupportedModel,
		ExecutionFailureAmbiguousTransport,
		ExecutionFailureResponseStarted,
		ExecutionFailureCancellation:
		return nil
	default:
		return executionError("execution_failure_invalid")
	}
}

// executionPublicCode is a closed value, packed alongside the presence flags.
// It adds no string/pointer to every ExecutionFailure on the execution path.
type executionPublicCode uint8

const (
	executionPublicCodeNone executionPublicCode = iota
	executionPublicCodeUnsupportedParameter
	executionPublicCodeUnsupportedContent
	executionPublicCodeContinuationUnavailable
	executionPublicCodeContextLengthExceeded
	executionPublicCodeInvalidImage
	executionPublicCodeImageURLUnsupported
)

type ExecutionFailure struct {
	routingResolution        corerouter.ResolutionError
	routingPresent           bool
	recovery                 ExecutionRecoveryClass
	retryDelay               time.Duration
	retryDelayPresent        bool
	retryAt                  time.Time
	publicCode               executionPublicCode
	schemaPresent            bool
	schemaIndex              int
	schemaName               ToolName
	schemaRule               string
	fact                     ExecutionFailureFact
	present                  bool
	reset                    time.Time
	resetPresent             bool
	accountGeneration        accounts.Generation
	accountGenerationPresent bool
}

func NoExecutionFailure() ExecutionFailure { return ExecutionFailure{} }

func NewExecutionFailure(fact ExecutionFailureFact) (ExecutionFailure, error) {
	failure := ExecutionFailure{fact: fact, present: true}
	if failure.Validate() != nil {
		return ExecutionFailure{}, executionError("execution_failure_invalid")
	}
	return failure, nil
}

// NewPublicCodeExecutionFailure attaches a closed, secret-free client code.
// Mapping the code to an HTTP response remains the gateway's responsibility.
func NewPublicCodeExecutionFailure(fact ExecutionFailureFact, code string) (ExecutionFailure, error) {
	failure := ExecutionFailure{fact: fact, present: true}
	switch code {
	case "unsupported_parameter":
		failure.publicCode = executionPublicCodeUnsupportedParameter
	case "unsupported_content":
		failure.publicCode = executionPublicCodeUnsupportedContent
	case "continuation_unavailable":
		failure.publicCode = executionPublicCodeContinuationUnavailable
	case "context_length_exceeded":
		failure.publicCode = executionPublicCodeContextLengthExceeded
	case "invalid_image":
		failure.publicCode = executionPublicCodeInvalidImage
	case "image_url_unsupported":
		failure.publicCode = executionPublicCodeImageURLUnsupported
	default:
		return ExecutionFailure{}, executionError("execution_failure_invalid")
	}
	if failure.Validate() != nil {
		return ExecutionFailure{}, executionError("execution_failure_invalid")
	}
	return failure, nil
}

func (failure ExecutionFailure) PublicCode() (string, bool) {
	switch failure.publicCode {
	case executionPublicCodeUnsupportedParameter:
		return "unsupported_parameter", true
	case executionPublicCodeUnsupportedContent:
		return "unsupported_content", true
	case executionPublicCodeContinuationUnavailable:
		return "continuation_unavailable", true
	case executionPublicCodeContextLengthExceeded:
		return "context_length_exceeded", true
	case executionPublicCodeInvalidImage:
		return "invalid_image", true
	case executionPublicCodeImageURLUnsupported:
		return "image_url_unsupported", true
	default:
		return "", false
	}
}

func NewRateLimitedExecutionFailure(
	reset *time.Time,
) (ExecutionFailure, error) {
	failure := ExecutionFailure{fact: ExecutionFailureRateLimited, present: true}
	if reset != nil {
		failure.reset = *reset
		failure.resetPresent = true
	}
	if failure.Validate() != nil {
		return ExecutionFailure{}, executionError("execution_failure_invalid")
	}
	return failure, nil
}

func NewAccountRestrictedExecutionFailure(
	generation accounts.Generation,
) (ExecutionFailure, error) {
	failure := ExecutionFailure{
		fact:                     ExecutionFailureAccountRestricted,
		present:                  true,
		accountGeneration:        generation,
		accountGenerationPresent: true,
	}
	if failure.Validate() != nil {
		return ExecutionFailure{}, executionError("execution_failure_invalid")
	}
	return failure, nil
}

func (failure ExecutionFailure) Fact() (ExecutionFailureFact, bool) {
	return failure.fact, failure.present
}
func (failure ExecutionFailure) Reset() (time.Time, bool) { return failure.reset, failure.resetPresent }
func (failure ExecutionFailure) AccountGeneration() (accounts.Generation, bool) {
	return failure.accountGeneration, failure.accountGenerationPresent
}

// RoutingResolution returns a value copy of the closed no-candidate facts.
func (failure ExecutionFailure) RoutingResolution() (corerouter.ResolutionError, bool) {
	return failure.routingResolution, failure.routingPresent
}

func (failure ExecutionFailure) Validate() error {
	if failure.routingPresent {
		if !failure.present || failure.recovery != ExecutionRecoveryNone || failure.publicCode != executionPublicCodeNone || failure.schemaPresent || failure.accountGenerationPresent {
			return executionError("execution_failure_invalid")
		}
		switch failure.routingResolution.Kind {
		case corerouter.ResolutionImageInputUnsupported:
			if failure.fact != ExecutionFailureInvalidRequest {
				return executionError("execution_failure_invalid")
			}
		case corerouter.ResolutionModelNotEntitled:
			if failure.fact != ExecutionFailureModelNotEntitled {
				return executionError("execution_failure_invalid")
			}
		case corerouter.ResolutionAccountRestricted:
			if failure.fact != ExecutionFailureAccountRestricted {
				return executionError("execution_failure_invalid")
			}
		case corerouter.ResolutionBriefLimit, corerouter.ResolutionAllLimited, corerouter.ResolutionUnknownReset:
			if failure.fact != ExecutionFailureRateLimited {
				return executionError("execution_failure_invalid")
			}
		case corerouter.ResolutionAccountAction, corerouter.ResolutionNoAccount:
			if failure.fact != ExecutionFailureDefinitivePreExecutionUnavailable {
				return executionError("execution_failure_invalid")
			}
		default:
			return executionError("execution_failure_invalid")
		}
	} else if failure.routingResolution != (corerouter.ResolutionError{}) {
		return executionError("execution_failure_invalid")
	}
	if failure.accountGenerationPresent {
		if !failure.present || failure.fact != ExecutionFailureAccountRestricted ||
			failure.accountGeneration.Validate() != nil || failure.routingPresent ||
			failure.recovery != ExecutionRecoveryNone || failure.publicCode != executionPublicCodeNone ||
			failure.schemaPresent {
			return executionError("execution_failure_invalid")
		}
	} else if failure.accountGeneration != 0 {
		return executionError("execution_failure_invalid")
	}

	if failure.validateRecovery() != nil {
		return executionError("execution_failure_invalid")
	}
	switch failure.publicCode {
	case executionPublicCodeNone:
	case executionPublicCodeUnsupportedParameter, executionPublicCodeUnsupportedContent, executionPublicCodeContinuationUnavailable,
		executionPublicCodeContextLengthExceeded, executionPublicCodeInvalidImage, executionPublicCodeImageURLUnsupported:
		if !failure.present || failure.fact != ExecutionFailureInvalidRequest {
			return executionError("execution_failure_invalid")
		}
	default:
		return executionError("execution_failure_invalid")
	}

	if failure.schemaPresent {
		if !failure.present || failure.fact != ExecutionFailureInvalidRequest || failure.schemaIndex < 0 || failure.schemaIndex > MaxRequestTools || !validToolSchemaRule(failure.schemaRule) || (failure.schemaName != (ToolName{}) && failure.schemaName.Validate() != nil) {
			return executionError("execution_failure_invalid")
		}
	} else if failure.schemaIndex != 0 || failure.schemaName != (ToolName{}) || failure.schemaRule != "" {
		return executionError("execution_failure_invalid")
	}
	if !failure.present {
		if failure.fact != "" || failure.resetPresent || !failure.reset.IsZero() {
			return executionError("execution_failure_invalid")
		}
		return nil
	}
	if failure.fact.Validate() != nil {
		return executionError("execution_failure_invalid")
	}
	if failure.fact != ExecutionFailureRateLimited {
		if failure.resetPresent || !failure.reset.IsZero() {
			return executionError("execution_failure_invalid")
		}
		return nil
	}
	if failure.resetPresent {
		if failure.reset.IsZero() || failure.reset.Location() != time.UTC {
			return executionError("execution_failure_invalid")
		}
	} else if !failure.reset.IsZero() {
		return executionError("execution_failure_invalid")
	}
	return nil
}

func executionFailure(fact ExecutionFailureFact) ExecutionFailure {
	return ExecutionFailure{fact: fact, present: true}
}

func cloneToolSchema(value ToolSchema) ToolSchema {
	return ToolSchema{
		value:   bytes.Clone(value.value),
		valid:   value.valid,
		metrics: value.metrics,
	}
}

func cloneToolArguments(value ToolArguments) ToolArguments {
	return ToolArguments{
		value: bytes.Clone(value.value),
		valid: value.valid,
	}
}

func cloneToolCall(value ToolCall) ToolCall {
	value.arguments = cloneToolArguments(value.arguments)
	return value
}

func (call ToolCall) isZero() bool {
	return call.id == "" && call.name.value == "" && !call.arguments.valid && call.arguments.value == nil
}

func (result ToolResult) isZero() bool {
	return result.callID == "" && result.name.value == "" && result.content == "" && result.parts == nil
}

func cloneExecutionContent(values []ExecutionContent) []ExecutionContent {
	result := make([]ExecutionContent, len(values))
	for index := range values {
		result[index] = values[index]
		result[index].toolCall = cloneToolCall(values[index].toolCall)
	}
	return result
}

func cloneExecutionMessages(values []ExecutionMessage) []ExecutionMessage {
	result := make([]ExecutionMessage, len(values))
	for index := range values {
		result[index] = values[index]
		result[index].content = cloneExecutionContent(values[index].content)
	}
	return result
}

func cloneToolDeclarations(values []ToolDeclaration) []ToolDeclaration {
	result := make([]ToolDeclaration, len(values))
	for index := range values {
		result[index] = values[index]
		result[index].schema = cloneToolSchema(values[index].schema)
	}
	return result
}

const (
	maxStrictJSONDepth  = 128
	maxStrictJSONTokens = 262144
	maxStrictJSONKeys   = 131072
)

type strictJSONBudget struct {
	tokens int
	keys   int
}

func (budget *strictJSONBudget) consumeToken() error {
	budget.tokens++
	if budget.tokens > maxStrictJSONTokens {
		return errors.New("max_tokens_exceeded")
	}
	return nil
}

func (budget *strictJSONBudget) consumeKey() error {
	budget.keys++
	if budget.keys > maxStrictJSONKeys {
		return errors.New("max_keys_exceeded")
	}
	return nil
}

func decodeStrictJSON(value []byte) (any, []byte, error) {
	decoder := json.NewDecoder(bytes.NewReader(value))
	decoder.UseNumber()
	var budget strictJSONBudget
	decoded, err := decodeStrictJSONValue(decoder, 0, &budget)
	if err != nil {
		return nil, nil, err
	}
	if token, err := decoder.Token(); err != io.EOF || token != nil {
		return nil, nil, errors.New("trailing_json")
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, value); err != nil {
		return nil, nil, err
	}
	return decoded, compact.Bytes(), nil
}

func decodeStrictJSONValue(decoder *json.Decoder, depth int, budget *strictJSONBudget) (any, error) {
	if depth > maxStrictJSONDepth {
		return nil, errors.New("max_depth_exceeded")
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
				return nil, errors.New("invalid_object_key")
			}
			if _, duplicate := result[key]; duplicate {
				return nil, errors.New("duplicate_object_key")
			}
			item, err := decodeStrictJSONValue(decoder, depth+1, budget)
			if err != nil {
				return nil, err
			}
			result[key] = item
		}
		closing, err := decoder.Token()
		if err != nil || closing != json.Delim('}') {
			return nil, errors.New("unclosed_object")
		}
		return result, nil
	case '[':
		result := make([]any, 0)
		for decoder.More() {
			item, err := decodeStrictJSONValue(decoder, depth+1, budget)
			if err != nil {
				return nil, err
			}
			result = append(result, item)
		}
		closing, err := decoder.Token()
		if err != nil || closing != json.Delim(']') {
			return nil, errors.New("unclosed_array")
		}
		return result, nil
	default:
		return nil, errors.New("invalid_delimiter")
	}
}

type safeExecutionError struct{ code string }

func (err safeExecutionError) Error() string { return err.code }

func executionError(code string) error { return safeExecutionError{code: code} }
