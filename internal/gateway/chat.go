package gateway

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/core/models"
	corerouter "github.com/abenzerps/w8ro/internal/core/router"
)

const (
	chatCompletionsPath        = "/v1/chat/completions"
	maxChatRequestBytes  int64 = 50 * 1024 * 1024
	maxChatResponseBytes       = 16 * 1024 * 1024
	maxSSEFrameBytes           = 1 * 1024 * 1024

	codeInvalidRequest               = "invalid_request"
	codeUnsupportedModel             = "unsupported_model"
	codeModelCatalogIdentityConflict = "model_catalog_identity_conflict"
	codeModelCatalogRefreshRequired  = "model_catalog_refresh_required"
	codeUpstreamInvalidRequest       = "upstream_invalid_request"
	codeUpstreamUnsupportedModel     = "upstream_unsupported_model"
	codeAmbiguousTransport           = "ambiguous_transport"
	codeResponseStarted              = "response_started"
	codeCancellation                 = "cancellation"
	codeGatewayResponseTooLarge      = "gateway_response_too_large"
)

var (
	errChatResponseTooLarge = errors.New(codeGatewayResponseTooLarge)
	errChatConsumerClosed   = errors.New("chat_consumer_closed")

	_ ChatExecution = (*app.ChatExecutionUseCase)(nil)
)

// ChatExecution is the synchronous application use-case consumed by the
// gateway. *app.ChatExecutionUseCase satisfies this interface.
type ChatExecution interface {
	Execute(
		context.Context,
		app.ExecutionRequest,
		[]accounts.Account,
		corerouter.VariantAccessor,
		app.ExecutionEventConsumer,
	) app.ExecutionFailure
}

// HostModelResolution is a request-scoped view of validated model, account,
// and catalog facts. The gateway applies no account or provider policy to it.
type HostModelResolution struct {
	AccountActionRequired       bool
	UnavailableImageDisposition app.ModelHostDisposition
	Identity                    app.ExecutionModelIdentity
	AvailableAccounts           []accounts.Account
	Variants                    corerouter.VariantAccessor
}

// HostModelResolver binds a host model name to application execution facts.
// Implementations are read-only and must not perform upstream mutation.
type HostModelResolver interface {
	ResolveHostModel(
		context.Context,
		models.HostModelID,
	) (HostModelResolution, app.ModelHostDisposition, error)
}

type chatUsageResponse struct {
	PromptTokens     uint64 `json:"prompt_tokens"`
	CompletionTokens uint64 `json:"completion_tokens"`
	TotalTokens      uint64 `json:"total_tokens"`
}

type chatFunctionResponse struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type chatToolCallResponse struct {
	Index    *int                 `json:"index,omitempty"`
	ID       string               `json:"id"`
	Type     string               `json:"type"`
	Function chatFunctionResponse `json:"function"`
}

type chatMessageResponse struct {
	Role      string                 `json:"role"`
	Content   string                 `json:"content"`
	ToolCalls []chatToolCallResponse `json:"tool_calls,omitempty"`
}

type chatCompletionChoice struct {
	Index        int                 `json:"index"`
	Message      chatMessageResponse `json:"message"`
	FinishReason *string             `json:"finish_reason"`
}

type chatCompletionResponse struct {
	ID      string                 `json:"id"`
	Object  string                 `json:"object"`
	Created int64                  `json:"created"`
	Model   string                 `json:"model"`
	Choices []chatCompletionChoice `json:"choices"`
	Usage   *chatUsageResponse     `json:"usage,omitempty"`
}

type chatChunkDelta struct {
	Role      string                 `json:"role,omitempty"`
	Content   *string                `json:"content,omitempty"`
	ToolCalls []chatToolCallResponse `json:"tool_calls,omitempty"`
}

type chatChunkChoice struct {
	Index        int            `json:"index"`
	Delta        chatChunkDelta `json:"delta"`
	FinishReason *string        `json:"finish_reason"`
}

type chatChunkResponse struct {
	ID      string             `json:"id"`
	Object  string             `json:"object"`
	Created int64              `json:"created"`
	Model   string             `json:"model"`
	Choices []chatChunkChoice  `json:"choices"`
	Usage   *chatUsageResponse `json:"usage,omitempty"`
}

type chatCollector struct {
	size       int
	content    []byte
	toolCalls  []chatToolCallResponse
	usage      *chatUsageResponse
	finish     *string
	localError error
	closed     bool
}

type boundedSSEWriter struct {
	buf []byte
	max int
}

func (w *boundedSSEWriter) limit() int {
	if w.max > 0 {
		return w.max
	}
	return maxSSEFrameBytes
}

func (w *boundedSSEWriter) reset(hint int) {
	limit := w.limit()
	if hint > limit {
		hint = limit
	}
	if cap(w.buf) < hint {
		clear(w.buf)
		w.buf = make([]byte, 0, hint)
		return
	}
	clear(w.buf)
	w.buf = w.buf[:0]
}

func (w *boundedSSEWriter) clear() {
	clear(w.buf)
	w.buf = w.buf[:0]
}

func (w *boundedSSEWriter) growTo(needed int) {
	limit := w.limit()
	if needed > limit {
		needed = limit
	}
	if needed <= cap(w.buf) {
		return
	}
	nextCap := cap(w.buf) * 2
	if nextCap < needed {
		nextCap = needed
	}
	if nextCap > limit {
		nextCap = limit
	}
	next := make([]byte, len(w.buf), nextCap)
	copy(next, w.buf)
	clear(w.buf)
	w.buf = next
}

func (w *boundedSSEWriter) Write(p []byte) (int, error) {
	limit := w.limit()
	if len(p) > limit-len(w.buf) {
		w.clear()
		return 0, errChatResponseTooLarge
	}
	w.growTo(min(len(w.buf)+len(p)+1, limit))
	w.buf = append(w.buf, p...)
	return len(p), nil
}

func (w *boundedSSEWriter) writeByte(b byte) error {
	if len(w.buf) >= w.limit() {
		w.clear()
		return errChatResponseTooLarge
	}
	w.growTo(len(w.buf) + 1)
	w.buf = append(w.buf, b)
	return nil
}

type chatStream struct {
	id              string
	created         int64
	now             func() time.Time
	writer          http.ResponseWriter
	flusher         http.Flusher
	model           string
	includeUsage    bool
	roleSent        bool
	eventSeen       bool
	usageEvent      app.ExecutionEvent
	usagePresent    bool
	started         bool
	closed          bool
	writeError      bool
	writeInProgress bool
	localError      error
	toolIndex       int
	sseWriter       boundedSSEWriter
	sseEncoder      *json.Encoder
}

func (stream *chatStream) clearScratch() {
	stream.sseWriter.clear()
	stream.sseWriter.buf = nil
	stream.sseEncoder = nil
}

func newChatCompletionID() string {
	var raw [16]byte
	_, _ = rand.Read(raw[:])
	return "chatcmpl-" + hex.EncodeToString(raw[:])
}

func chatCreated(now func() time.Time) int64 {
	if now == nil {
		now = time.Now
	}
	return now().UTC().Unix()
}

func (s *Server) chatCreated() int64 {
	if s == nil {
		return chatCreated(nil)
	}
	return chatCreated(s.now)
}

func (s *Server) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	if r.Method != chatRequestMatrix.Method {
		w.Header().Set("Allow", chatRequestMatrix.Method)
		s.recordGatewayDecodeRejection(LocalCodeInvalidRequest, app.ExecutionObservationReasonMethodNotAllowed)
		writeOpenAIInvalidMethod(w)
		return
	}
	if !s.controlAvailable() || r.Context().Err() != nil {
		s.rejectChatPreExecution(w, codeRuntimeUnavailable, gatewayPreExecutionControl)
		return
	}
	if r.URL == nil || (!chatRequestMatrix.AllowQuery && r.URL.RawQuery != "") {
		s.rejectChatDecode(w, chatDecodeFailure(LocalCodeInvalidRequest, app.ExecutionObservationReasonQueryForbidden))
		return
	}
	var outcome chatDecodeResult
	if err := s.withBodyReadDeadline(w, s.chatBodyReadTimeout, defaultChatBodyReadTimeout, func() {
		outcome = decodeChatRequestClassified(r)
	}); err != nil {
		if r.Body != nil {
			_ = r.Body.Close()
		}
		s.rejectChatDecode(w, chatDecodeFailure(LocalCodeInvalidRequest, app.ExecutionObservationReasonBodyReadInvalid))
		return
	}
	if outcome.localCode != "" {
		s.rejectChatDecode(w, outcome)
		return
	}
	s.recordGatewayClassification(outcome.classification)
	input := outcome.request

	resolution, disposition, err := s.hostModelResolver.ResolveHostModel(r.Context(), input.hostModel)
	if err != nil {
		s.rejectChatPreExecution(w, codeRuntimeUnavailable, gatewayPreExecutionModelResolution)
		return
	}
	if r.Context().Err() != nil {
		s.rejectChatPreExecution(w, codeRuntimeUnavailable, gatewayPreExecutionControl)
		return
	}
	switch disposition {
	case app.ModelHostAccountActionRequired, app.ModelHostNoAccount:
		if slices.ContainsFunc(input.messages, app.ExecutionMessage.HasImageInput) {
			if resolution.UnavailableImageDisposition == app.ModelHostImageInputUnsupported {
				s.rejectChatImageInput(w, input.hostModel)
				return
			}
			if code := chatUnavailableAccountCode(resolution.UnavailableImageDisposition); code != "" {
				s.rejectChatPreExecution(w, code, gatewayPreExecutionModelResolution)
				return
			}
		}
		s.rejectChatPreExecution(w, chatUnavailableAccountCode(disposition), gatewayPreExecutionModelResolution)
		return
	case app.ModelHostIdentityConflict:
		s.rejectChatPreExecution(w, codeModelCatalogIdentityConflict, gatewayPreExecutionModelResolution)
		return
	case app.ModelHostRefreshRequired:
		s.rejectChatPreExecution(w, codeModelCatalogRefreshRequired, gatewayPreExecutionModelResolution)
		return
	case app.ModelHostUnknown:
		s.rejectChatPreExecution(w, codeUnsupportedModel, gatewayPreExecutionModelResolution)
		return
	case app.ModelHostServing:
	default:
		s.rejectChatPreExecution(w, codeRuntimeUnavailable, gatewayPreExecutionModelResolution)
		return
	}
	if !validHostModelResolution(input.hostModel, resolution) {
		s.rejectChatPreExecution(w, codeRuntimeUnavailable, gatewayPreExecutionModelResolution)
		return
	}
	s.dispatchChatExecution(w, r, input, resolution)
}

func (s *Server) dispatchChatExecution(
	w http.ResponseWriter,
	r *http.Request,
	input normalizedChatRequest,
	resolution HostModelResolution,
) {
	request, err := input.executionRequest(resolution.Identity)
	if err != nil {
		s.rejectChatPreExecution(w, codeInvalidRequest, gatewayPreExecutionExecutionRequest)
		return
	}
	if !s.controlAvailable() || r.Context().Err() != nil {
		s.rejectChatPreExecution(w, codeRuntimeUnavailable, gatewayPreExecutionControl)
		return
	}

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	if request.Stream() {
		s.executeStreamChat(
			r.Context(),
			ctx,
			cancel,
			w,
			request,
			resolution,
			input.includeUsage,
		)
		return
	}
	s.executeNonStreamChat(ctx, cancel, w, request, resolution)
}

func (s *Server) rejectChatPreExecution(
	w http.ResponseWriter,
	code string,
	stage gatewayPreExecutionObservationStage,
) {
	s.recordGatewayPreExecutionRejection(stage)
	writeOpenAIError(w, code)
}

func chatUnavailableAccountCode(disposition app.ModelHostDisposition) string {
	switch disposition {
	case app.ModelHostAccountActionRequired:
		return codeAccountActionRequired
	case app.ModelHostNoAccount:
		return codeNoAccount
	default:
		return ""
	}
}

func (s *Server) rejectChatImageInput(w http.ResponseWriter, host models.HostModelID) {
	s.recordGatewayPreExecutionRejection(gatewayPreExecutionModelResolution)
	spec := openAIErrorSpec{
		status: http.StatusBadRequest, typeName: openAIErrorTypeInvalidRequest, code: codeImageInputUnsupported,
		message: fmt.Sprintf(openAIErrorMessageImageInputUnsupported, host.String()),
	}
	writeOpenAIErrorSpec(w, spec.status, spec)
}

func (s *Server) rejectChatDecode(w http.ResponseWriter, result chatDecodeResult) {
	s.recordGatewayDecodeRejection(result.localCode, result.reason)
	code := string(result.localCode)
	switch {
	case result.schemaFailure != nil:
		writeToolSchemaError(w, code, *result.schemaFailure)
	case result.localCode == LocalCodeUnsupportedContent:
		spec := openAIErrorSpecForCode(code)
		spec.message = fmt.Sprintf(openAIErrorMessageUnsupportedContent, safeChatContentType(result.partType))
		writeOpenAIErrorSpec(w, spec.status, spec)
	case result.reason == app.ExecutionObservationReasonImageRoleUnsupported:
		spec := openAIErrorSpecForCode(codeInvalidRequest)
		spec.message = openAIErrorMessageImageRoleUnsupported
		writeOpenAIErrorSpec(w, spec.status, spec)
	case result.param != "":
		writeOpenAIErrorParam(w, code, result.param)
	default:
		writeOpenAIError(w, code)
	}
}

func validHostModelResolution(host models.HostModelID, resolution HostModelResolution) bool {
	if resolution.Identity.Validate() != nil ||
		resolution.Identity.Variant().HostModelID() != host ||
		nilDependency(resolution.Variants) ||
		resolution.Variants.HostModelID() != host {
		return false
	}
	for _, account := range resolution.AvailableAccounts {
		if account.Validate() != nil {
			return false
		}
	}
	return true
}

func (s *Server) executeNonStreamChat(
	ctx context.Context,
	cancel context.CancelFunc,
	w http.ResponseWriter,
	request app.ExecutionRequest,
	resolution HostModelResolution,
) {
	collector := &chatCollector{}
	if state := responseStateFromWriter(w); state != nil {
		state.collector = collector
	}
	failure := s.chatExecution.Execute(
		ctx,
		request,
		append([]accounts.Account(nil), resolution.AvailableAccounts...),
		resolution.Variants,
		func(event app.ExecutionEvent) error {
			if ctx.Err() != nil {
				collector.localError = ctx.Err()
				collector.closed = true
				return ctx.Err()
			}
			if err := collector.consume(event); err != nil {
				cancel()
				return err
			}
			return nil
		},
	)
	collector.closed = true
	if collector.localError != nil {
		writeLocalChatError(w, collector.localError)
		return
	}
	if _, present := failure.Fact(); present {
		if collector.size > 0 {
			writeChatFailure(w, app.ExecutionFailureResponseStarted)
			return
		}
		s.writeResolvedChatFailure(w, failure, request, resolution)
		return
	}
	if failure.Validate() != nil || collector.size == 0 {
		writeOpenAIError(w, codeAmbiguousTransport)
		return
	}

	response := collector.response(
		newChatCompletionID(),
		s.chatCreated(),
		request.Model().Variant().HostModelID().String(),
	)
	body, err := json.Marshal(response)
	if err != nil || len(body)+1 > maxChatResponseBytes {
		writeOpenAIError(w, codeGatewayResponseTooLarge)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(append(body, '\n'))
}

func (collector *chatCollector) consume(event app.ExecutionEvent) error {
	if collector.closed {
		return errChatConsumerClosed
	}
	if event.Validate() != nil {
		collector.localError = errors.New(codeInvalidRequest)
		collector.closed = true
		return collector.localError
	}

	var added int
	switch event.Kind() {
	case app.ExecutionEventContent:
		text, _ := event.Content()
		added = len(text)
		if !collector.reserve(added) {
			return collector.localError
		}
		collector.content = append(collector.content, text...)
	case app.ExecutionEventToolCall:
		call, _ := event.ToolCall()
		response := toolCallResponse(call, nil)
		added = len(response.ID) + len(response.Function.Name) + len(response.Function.Arguments)
		if !collector.reserve(added) {
			return collector.localError
		}
		collector.toolCalls = append(collector.toolCalls, response)
	case app.ExecutionEventUsage:
		usage, _ := event.Usage()
		normalized, ok := usageResponse(usage)
		if !ok {
			collector.localError = errors.New(codeInvalidRequest)
			collector.closed = true
			return collector.localError
		}
		added = 24
		if !collector.reserve(added) {
			return collector.localError
		}
		collector.usage = normalized
	case app.ExecutionEventFinish:
		finish, _ := event.Finish()
		value := string(finish)
		added = len(value)
		if !collector.reserve(added) {
			return collector.localError
		}
		collector.finish = &value
	default:
		collector.localError = errors.New(codeInvalidRequest)
		collector.closed = true
		return collector.localError
	}
	return nil
}

func (collector *chatCollector) reserve(added int) bool {
	if added < 0 || collector.size > maxChatResponseBytes-added {
		collector.localError = errChatResponseTooLarge
		collector.closed = true
		return false
	}
	collector.size += added
	return true
}

func (collector *chatCollector) response(id string, created int64, model string) chatCompletionResponse {
	content := string(collector.content)
	return chatCompletionResponse{
		ID:      id,
		Object:  "chat.completion",
		Created: created,
		Model:   model,
		Choices: []chatCompletionChoice{{
			Index: 0,
			Message: chatMessageResponse{
				Role:      "assistant",
				Content:   content,
				ToolCalls: collector.toolCalls,
			},
			FinishReason: collector.finish,
		}},
		Usage: collector.usage,
	}
}

func (s *Server) executeStreamChat(
	clientCtx context.Context,
	ctx context.Context,
	cancel context.CancelFunc,
	w http.ResponseWriter,
	request app.ExecutionRequest,
	resolution HostModelResolution,
	includeUsage bool,
) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeOpenAIError(w, codeRuntimeUnavailable)
		return
	}
	stream := &chatStream{
		now:          s.now,
		writer:       w,
		flusher:      flusher,
		model:        request.Model().Variant().HostModelID().String(),
		includeUsage: includeUsage,
	}
	defer stream.clearScratch()
	if state := responseStateFromWriter(w); state != nil {
		state.stream = stream
		state.clientCtx = clientCtx
	}
	failure := s.chatExecution.Execute(
		ctx,
		request,
		append([]accounts.Account(nil), resolution.AvailableAccounts...),
		resolution.Variants,
		func(event app.ExecutionEvent) error {
			if stream.closed || stream.localError != nil {
				return errChatConsumerClosed
			}
			if ctx.Err() != nil {
				stream.localError = ctx.Err()
				stream.closed = true
				return ctx.Err()
			}
			if event.Validate() == nil {
				// The response-started boundary is the first valid normalized
				// event, even when the event is buffered before an SSE write.
				stream.eventSeen = true
			}
			if err := stream.consume(event); err != nil {
				cancel()
				return err
			}
			return nil
		},
	)

	if stream.localError != nil {
		if !stream.started {
			if stream.writeError || openAIResponseWriteAttempted(w) {
				stream.closed = true
				return
			}
			writeLocalChatError(w, stream.localError)
			stream.closed = true
			return
		}
		if stream.started && !stream.writeError && clientCtx.Err() == nil {
			_ = stream.writeTerminalError()
		}
		stream.closed = true
		return
	}
	if _, present := failure.Fact(); present {
		if stream.started {
			if clientCtx.Err() == nil {
				_ = stream.writeTerminalError()
			}
			stream.closed = true
			return
		}
		if stream.eventSeen {
			writeOpenAIError(w, codeResponseStarted)
			stream.closed = true
			return
		}
		s.writeResolvedChatFailure(w, failure, request, resolution)
		stream.closed = true
		return
	}
	if failure.Validate() != nil || !stream.eventSeen {
		if stream.started {
			_ = stream.writeTerminalError()
		} else if stream.eventSeen {
			writeOpenAIError(w, codeResponseStarted)
		} else {
			writeOpenAIError(w, codeAmbiguousTransport)
		}
		stream.closed = true
		return
	}
	if stream.includeUsage && stream.usagePresent {
		if err := stream.writeEvent(stream.usageEvent); err != nil {
			stream.closed = true
			return
		}
	}
	_ = stream.writeDone()
	stream.closed = true
}

func (stream *chatStream) consume(event app.ExecutionEvent) error {
	if event.Validate() != nil {
		stream.localError = errors.New(codeInvalidRequest)
		return stream.localError
	}
	stream.eventSeen = true
	if event.Kind() == app.ExecutionEventUsage {
		usage, _ := event.Usage()
		if _, ok := usageResponse(usage); !ok {
			stream.localError = errors.New(codeInvalidRequest)
			return stream.localError
		}
		if stream.includeUsage {
			// Normalized providers may report cumulative usage more than once.
			// Only the final fact is emitted, exactly once, at successful close.
			stream.usageEvent = event
			stream.usagePresent = true
		}
		return nil
	}
	return stream.writeEvent(event)
}

func (stream *chatStream) writeEvent(event app.ExecutionEvent) error {
	frame, err := stream.frame(event)
	if err != nil {
		stream.localError = err
		return err
	}
	if len(frame) > maxSSEFrameBytes {
		stream.localError = errChatResponseTooLarge
		return stream.localError
	}
	if !stream.started {
		stream.prepareHeaders()
	}
	stream.writeInProgress = true
	written, err := stream.writer.Write(frame)
	stream.writeInProgress = false
	if err != nil || written != len(frame) {
		if err == nil {
			err = io.ErrShortWrite
		}
		stream.localError = err
		stream.writeError = true
		return err
	}
	stream.started = true
	stream.flusher.Flush()
	return nil
}

func (stream *chatStream) prepareHeaders() {
	stream.writer.Header().Set("Content-Type", "text/event-stream")
	stream.writer.Header().Set("Cache-Control", "no-cache")
}

func (stream *chatStream) frame(event app.ExecutionEvent) ([]byte, error) {
	rawSize := rawEventSize(event)
	if rawSize > maxSSEFrameBytes {
		return nil, errChatResponseTooLarge
	}
	if stream.id == "" {
		stream.id = newChatCompletionID()
		stream.created = chatCreated(stream.now)
	}
	response := chatChunkResponse{
		ID:      stream.id,
		Object:  "chat.completion.chunk",
		Created: stream.created,
		Model:   stream.model,
	}
	switch event.Kind() {
	case app.ExecutionEventContent:
		content, _ := event.Content()
		response.Choices = []chatChunkChoice{{
			Index: 0,
			Delta: chatChunkDelta{Content: &content},
		}}
	case app.ExecutionEventToolCall:
		call, _ := event.ToolCall()
		index := stream.toolIndex
		stream.toolIndex++
		response.Choices = []chatChunkChoice{{
			Index: 0,
			Delta: chatChunkDelta{
				ToolCalls: []chatToolCallResponse{toolCallResponse(call, &index)},
			},
		}}
	case app.ExecutionEventUsage:
		usage, _ := event.Usage()
		normalized, ok := usageResponse(usage)
		if !ok {
			return nil, errors.New(codeInvalidRequest)
		}
		response.Choices = []chatChunkChoice{}
		response.Usage = normalized
	case app.ExecutionEventFinish:
		finish, _ := event.Finish()
		value := string(finish)
		response.Choices = []chatChunkChoice{{
			Index:        0,
			FinishReason: &value,
		}}
	default:
		return nil, errors.New(codeInvalidRequest)
	}
	markRole := !stream.roleSent && len(response.Choices) > 0
	if markRole {
		response.Choices[0].Delta.Role = "assistant"
	}
	hint := rawSize + 256 + len(stream.id) + len(stream.model)
	stream.sseWriter.reset(hint)
	if _, err := stream.sseWriter.Write([]byte("data: ")); err != nil {
		stream.sseEncoder = nil
		return nil, err
	}
	if stream.sseEncoder == nil {
		stream.sseEncoder = json.NewEncoder(&stream.sseWriter)
		stream.sseEncoder.SetEscapeHTML(true)
	}
	if err := stream.sseEncoder.Encode(response); err != nil {
		stream.sseWriter.clear()
		stream.sseEncoder = nil
		return nil, err
	}
	if err := stream.sseWriter.writeByte('\n'); err != nil {
		stream.sseEncoder = nil
		return nil, err
	}
	if markRole {
		stream.roleSent = true
	}
	return stream.sseWriter.buf, nil
}

func rawEventSize(event app.ExecutionEvent) int {
	switch event.Kind() {
	case app.ExecutionEventContent:
		content, _ := event.Content()
		return len(content)
	case app.ExecutionEventToolCall:
		call, _ := event.ToolCall()
		return len(call.ID()) + len(call.Name().String()) + len(call.Arguments().JSON())
	default:
		return 0
	}
}

func (stream *chatStream) writeDone() error {
	return stream.writeTerminal([]byte("data: [DONE]\n\n"))
}

func (stream *chatStream) writeTerminalError() error {
	body := encodeOpenAIErrorSpec(openAIErrorSpec{message: openAIErrorMessageInterrupted, typeName: openAIErrorTypeServer, code: codeServerError})
	frame := make([]byte, 0, len(body)+22)
	frame = append(frame, "event: error\ndata: "...)
	frame = append(frame, body...)
	frame = append(frame, '\n', '\n')
	return stream.writeTerminal(frame)
}

func (stream *chatStream) writeTerminal(frame []byte) error {
	if stream.closed || stream.writeError || len(frame) > maxSSEFrameBytes {
		return errChatConsumerClosed
	}
	if !stream.started {
		stream.prepareHeaders()
	}
	stream.closed = true
	written, err := stream.writer.Write(frame)
	if err != nil || written != len(frame) {
		stream.writeError = true
		if err == nil {
			return io.ErrShortWrite
		}
		return err
	}
	stream.started = true
	stream.flusher.Flush()
	return nil
}

func toolCallResponse(call app.ToolCall, index *int) chatToolCallResponse {
	return chatToolCallResponse{
		Index: index,
		ID:    call.ID(),
		Type:  "function",
		Function: chatFunctionResponse{
			Name:      call.Name().String(),
			Arguments: string(call.Arguments().JSON()),
		},
	}
}

func usageResponse(usage app.ExecutionUsage) (*chatUsageResponse, bool) {
	if usage.InputTokens() > ^uint64(0)-usage.OutputTokens() {
		return nil, false
	}
	return &chatUsageResponse{
		PromptTokens:     usage.InputTokens(),
		CompletionTokens: usage.OutputTokens(),
		TotalTokens:      usage.InputTokens() + usage.OutputTokens(),
	}, true
}

func writeLocalChatError(w http.ResponseWriter, err error) {
	if errors.Is(err, errChatResponseTooLarge) {
		writeOpenAIError(w, codeGatewayResponseTooLarge)
		return
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		writeOpenAIError(w, codeCancellation)
		return
	}
	writeOpenAIError(w, codeResponseStarted)
}

const retryAfterHeader = "Retry-After"

// writeResolvedChatFailure projects only typed no-candidate facts. Ordinary
// executor failures retain their independent public mapping.
func (s *Server) writeResolvedChatFailure(w http.ResponseWriter, failure app.ExecutionFailure, request app.ExecutionRequest, host HostModelResolution) {
	resolution, present := failure.RoutingResolution()
	if !present || failure.Validate() != nil {
		s.writePreResponseChatFailure(w, failure)
		return
	}
	kind := resolution.Kind
	_, exact := request.ExactAccountConstraint()
	attention := host.AccountActionRequired
	if request.RequiresImageInput() {
		attention = host.UnavailableImageDisposition == app.ModelHostAccountActionRequired
	}
	if attention && (kind == corerouter.ResolutionAllLimited || kind == corerouter.ResolutionUnknownReset || kind == corerouter.ResolutionNoAccount || kind == corerouter.ResolutionModelNotEntitled || (!exact && kind == corerouter.ResolutionAccountRestricted)) {
		kind = corerouter.ResolutionAccountAction
	}
	w.Header().Del(retryAfterHeader)
	switch kind {
	case corerouter.ResolutionImageInputUnsupported:
		if !exact {
			if code := chatUnavailableAccountCode(host.UnavailableImageDisposition); code != "" {
				s.rejectChatPreExecution(w, code, gatewayPreExecutionModelResolution)
				return
			}
		}
		s.rejectChatImageInput(w, request.Model().Variant().HostModelID())
	case corerouter.ResolutionBriefLimit:
		if resolution.EarliestEligibleUTC.IsZero() {
			// The concurrent-open special case has no future reset to format.
			w.Header().Set(retryAfterHeader, "1")
		} else if seconds, ok := retryAfterSeconds(resolution.EarliestEligibleUTC, s.now); ok {
			w.Header().Set(retryAfterHeader, strconv.Itoa(seconds))
		} else {
			// The classified lock can expire before the response is written.
			w.Header().Set(retryAfterHeader, "1")
		}
		writeOpenAIError(w, codeRateLimited)
	case corerouter.ResolutionAccountAction:
		writeOpenAIError(w, codeAccountActionRequired)
	case corerouter.ResolutionNoAccount:
		writeOpenAIError(w, codeNoAccount)
	case corerouter.ResolutionAccountRestricted:
		writeOpenAIError(w, codeAccountRestricted)
	case corerouter.ResolutionModelNotEntitled:
		writeOpenAIError(w, codeUpstreamUnsupportedModel)
	case corerouter.ResolutionUnknownReset:
		writeOpenAIError(w, codeServerError)
	case corerouter.ResolutionAllLimited:
		reset := resolution.EarliestEligibleUTC
		if reset.IsZero() || reset.Location() != time.UTC {
			writeOpenAIError(w, codeServerError)
			return
		}
		location := s.location
		if location == nil {
			location = time.Local
		}
		local := reset.In(location)
		_, offset := local.Zone()
		sign := "+"
		if offset < 0 {
			sign = "-"
			offset = -offset
		}
		date := fmt.Sprintf("%s (UTC%s%02d:%02d)", local.Format("Mon, 2 Jan at 15:04"), sign, offset/3600, offset%3600/60)
		spec := openAIErrorSpec{status: http.StatusBadRequest, typeName: openAIErrorTypeInvalidRequest, code: codeAllAccountsLimited, message: fmt.Sprintf(openAIErrorMessageAllAccountsLimited, date)}
		writeOpenAIErrorSpec(w, spec.status, spec)
	default:
		writeOpenAIError(w, codeAmbiguousTransport)
	}
}

// writePreResponseChatFailure writes a pre-response chat failure. For a
// validated rate-limited failure with a future UTC reset it adds a
// single-decimal Retry-After header derived from the Router-effective reset;
// the header is fail-closed against a nil/zero clock and non-future resets.
func (s *Server) writePreResponseChatFailure(w http.ResponseWriter, failure app.ExecutionFailure) {
	if index, name, rule, present := failure.ToolSchemaRejection(); present {
		writeToolSchemaError(w, codeUnsupportedToolSchema, toolSchemaFailure{index: index, name: name, rule: rule})
		return
	}
	if code, present := failure.PublicCode(); present {
		// unsupported_parameter is decoder-owned because its public contract
		// requires a closed param; the executor path carries no param and falls
		// back to the generic fact mapping below.
		if _, known := openAIErrorSpecForKnownCode(code); known && code != codeUnsupportedParameter {
			writeOpenAIError(w, code)
			return
		}
	}
	if fact, present := failure.Fact(); present && fact == app.ExecutionFailureRateLimited {
		if reset, present := failure.Reset(); present {
			if seconds, ok := retryAfterSeconds(reset, s.now); ok {
				w.Header().Set(retryAfterHeader, strconv.Itoa(seconds))
			}
		}
	}
	if horizon, present := failure.CapacityRetryAt(); present {
		if seconds, ok := retryAfterSeconds(horizon, s.now); ok {
			w.Header().Set(retryAfterHeader, strconv.Itoa(seconds))
		}
	}
	fact, _ := failure.Fact()
	writeChatFailure(w, fact)
}

func retryAfterSeconds(reset time.Time, now func() time.Time) (int, bool) {
	if now == nil {
		return 0, false
	}
	current := now()
	if current.IsZero() || reset.IsZero() || reset.Location() != time.UTC ||
		!reset.After(current) {
		return 0, false
	}
	seconds := int(math.Ceil(reset.Sub(current).Seconds()))
	if seconds <= 0 {
		return 0, false
	}
	return seconds, true
}

func writeChatFailure(w http.ResponseWriter, fact app.ExecutionFailureFact) {
	switch fact {
	case app.ExecutionFailureInvalidRequest,
		app.ExecutionFailureModelNotEntitled,
		app.ExecutionFailureUnsupportedModel:
		writeOpenAIError(w, upstreamChatFailureCode(fact))
	case app.ExecutionFailureCompatibilityUpdateRequired, app.ExecutionFailureClientUpdateRequired,
		app.ExecutionFailureAccountRestricted,
		app.ExecutionFailureUpstreamRefused,
		app.ExecutionFailureRateLimited,
		app.ExecutionFailurePermissionDenied,
		app.ExecutionFailureDefinitivePreExecutionUnavailable,
		app.ExecutionFailureCancellation,
		app.ExecutionFailureDefinitiveAuthRejection,
		app.ExecutionFailureAmbiguousTransport,
		app.ExecutionFailureResponseStarted:
		writeOpenAIError(w, string(fact))
	default:
		writeOpenAIError(w, codeAmbiguousTransport)
	}
}

func upstreamChatFailureCode(fact app.ExecutionFailureFact) string {
	switch fact {
	case app.ExecutionFailureInvalidRequest:
		return codeUpstreamInvalidRequest
	case app.ExecutionFailureModelNotEntitled, app.ExecutionFailureUnsupportedModel:
		return codeUpstreamUnsupportedModel
	default:
		return codeAmbiguousTransport
	}
}
