package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
)

const (
	codeCompatibilityUpdateRequired       = "compatibility_update_required"
	codeClientUpdateRequired              = "client_update_required"
	codeUnsupportedToolSchema             = "unsupported_tool_schema"
	codeUnsupportedResponseFormat         = "unsupported_response_format"
	codeUnsupportedContent                = "unsupported_content"
	codeImageInputUnsupported             = "image_input_unsupported"
	codeInvalidImage                      = "invalid_image"
	codeImageURLUnsupported               = "image_url_unsupported"
	codeRequestTooLarge                   = "request_too_large"
	codeUnsupportedParameter              = "unsupported_parameter"
	codeUnsupportedEndpoint               = "unsupported_endpoint"
	codeContinuationUnavailable           = "continuation_unavailable"
	codeContextLengthExceeded             = "context_length_exceeded"
	codeRateLimited                       = "rate_limited"
	codeUpstreamRefused                   = "upstream_refused"
	codeAccountActionRequired             = "account_action_required"
	codeNoAccount                         = "no_account"
	codeAllAccountsLimited                = "all_accounts_limited"
	codeServerError                       = "server_error"
	codeDefinitiveAuthRejection           = "definitive_auth_rejection"
	codeDefinitivePreExecutionUnavailable = "definitive_pre_execution_unavailable"
	codePermissionDenied                  = "permission_denied"
	codeAccountRestricted                 = "account_restricted"

	openAIErrorTypeAuthentication = "authentication_error"
	openAIErrorTypeInvalidRequest = "invalid_request_error"
	openAIErrorTypeRateLimit      = "rate_limit_error"
	openAIErrorTypePermission     = "permission_error"
	openAIErrorTypeServer         = "server_error"

	openAIErrorMessageGatewayUnauthorized               = "Gateway authorization failed for this request."
	openAIErrorMessageInvalidRequest                    = "The request body does not match the supported chat format."
	openAIErrorMessageUpstreamInvalidRequest            = "The upstream request was rejected as invalid."
	openAIErrorMessageUnsupportedToolSchema             = "The tool schema is not supported."
	openAIErrorMessageUnsupportedResponseFormat         = "The response format is not supported."
	openAIErrorMessageUnsupportedContent                = "This request contains an unsupported content type (%s). Only text and image content are supported."
	openAIErrorMessageImageInputUnsupported             = "The model '%s' does not support image input."
	openAIErrorMessageInvalidImage                      = "The image data you provided does not represent a valid image, or its format is not supported by this model."
	openAIErrorMessageImageURLUnsupported               = "This model does not accept image URLs. Send the image as a base64 data URL instead."
	openAIErrorMessageImageRoleUnsupported              = "Image parts are allowed only in user and tool messages."
	openAIErrorMessageRequestTooLarge                   = "The request body exceeds the 50 MiB limit. Send fewer or smaller images."
	openAIErrorMessageUnsupportedParameter              = "The request contains an unsupported parameter."
	openAIErrorMessageUnsupportedEndpoint               = "This endpoint is not supported by this gateway."
	openAIErrorMessageContinuationUnavailable           = "The previous assistant turn could not be continued."
	openAIErrorMessageContextLengthExceeded             = "The input exceeds the model context window limit."
	openAIErrorMessageUnsupportedModel                  = "The requested model is not available."
	openAIErrorMessageModelCatalogIdentityConflict      = "The local model catalog contains a model identity conflict."
	openAIErrorMessageModelCatalogRefreshRequired       = "The local model catalog must be refreshed."
	openAIErrorMessageUpstreamUnsupportedModel          = "The requested model is not available upstream."
	openAIErrorMessageRateLimited                       = "Requests are briefly rate limited by the upstream service. Please try again shortly."
	openAIErrorMessageUpstreamRefused                   = "The upstream service refused this request without giving a reason. If this keeps happening, update w8ro."
	openAIErrorMessageDefinitiveAuthRejection           = "Upstream authentication was rejected."
	openAIErrorMessageDefinitivePreExecutionUnavailable = "The upstream service is unavailable."
	openAIErrorMessagePermissionDenied                  = "The request is not permitted by this gateway."
	openAIErrorMessageAccountRestricted                 = `Your upstream account is restricted or requires verification with the provider. Check your provider account, or add another account with "w8ro setup".`
	openAIErrorMessageAmbiguousTransport                = "The upstream result is unavailable."
	openAIErrorMessageResponseStarted                   = "The response could not be completed."
	openAIErrorMessageCancellation                      = "The request was cancelled before it completed."
	openAIErrorMessageGatewayResponseTooLarge           = "The response exceeded the local size limit."
	openAIErrorMessageRuntimeUnavailable                = "The local runtime is unavailable."
)

const (
	openAIErrorMessageAccountActionRequired = `Your accounts need attention before they can use this model. Run "w8ro account list" to see which one and what to do.`
	openAIErrorMessageNoAccount             = `None of your accounts can use this model right now. Run "w8ro account list" to check your accounts, or "w8ro setup" to add one.`
	openAIErrorMessageUnknownReset          = "This model is not accepting requests from your accounts right now. Please try again in a few minutes."
	openAIErrorMessageAllAccountsLimited    = "All your accounts have reached their limit for this model. It will be available again on %s."
	openAIErrorMessageInterrupted           = `This response was interrupted by an upstream error. Send your message again or type "continue" to pick up where it stopped.`
)

type openAIErrorEnvelope struct {
	Error openAIError `json:"error"`
}

type openAIError struct {
	Message  string `json:"message"`
	Type     string `json:"type"`
	Code     string `json:"code"`
	Param    string `json:"param,omitempty"`
	ToolName string `json:"tool_name,omitempty"`
	Rule     string `json:"rule,omitempty"`
}

type openAIErrorSpec struct {
	status   int
	message  string
	typeName string
	code     string
}

var defaultOpenAIErrorSpec = openAIErrorSpec{
	status: http.StatusBadGateway, message: openAIErrorMessageAmbiguousTransport,
	typeName: openAIErrorTypeServer, code: codeAmbiguousTransport,
}

var openAIErrorSpecs = [...]openAIErrorSpec{
	{status: http.StatusBadRequest, message: openAIErrorMessageUpstreamRefused, typeName: openAIErrorTypeInvalidRequest, code: codeUpstreamRefused},
	{status: http.StatusBadRequest, message: "w8ro needs a compatibility update. Try again later or update w8ro.", typeName: openAIErrorTypeInvalidRequest, code: codeCompatibilityUpdateRequired},
	{status: http.StatusBadRequest, message: "This build can no longer authorize accounts. Update w8ro.", typeName: openAIErrorTypeInvalidRequest, code: codeClientUpdateRequired},
	{status: http.StatusBadRequest, message: openAIErrorMessageAccountActionRequired, typeName: openAIErrorTypeInvalidRequest, code: codeAccountActionRequired},
	{status: http.StatusBadRequest, message: openAIErrorMessageNoAccount, typeName: openAIErrorTypeInvalidRequest, code: codeNoAccount},
	{status: http.StatusServiceUnavailable, message: openAIErrorMessageUnknownReset, typeName: openAIErrorTypeServer, code: codeServerError},
	{
		status: http.StatusUnauthorized, message: openAIErrorMessageGatewayUnauthorized,
		typeName: openAIErrorTypeAuthentication, code: codeGatewayUnauthorized,
	},
	{
		status: http.StatusBadRequest, message: openAIErrorMessageInvalidRequest,
		typeName: openAIErrorTypeInvalidRequest, code: codeInvalidRequest,
	},
	{
		status: http.StatusBadRequest, message: openAIErrorMessageUpstreamInvalidRequest,
		typeName: openAIErrorTypeInvalidRequest, code: codeUpstreamInvalidRequest,
	},
	{
		status: http.StatusBadRequest, message: openAIErrorMessageUnsupportedToolSchema,
		typeName: openAIErrorTypeInvalidRequest, code: codeUnsupportedToolSchema,
	},
	{
		status: http.StatusBadRequest, message: openAIErrorMessageUnsupportedResponseFormat,
		typeName: openAIErrorTypeInvalidRequest, code: codeUnsupportedResponseFormat,
	},
	{
		status: http.StatusBadRequest, message: fmt.Sprintf(openAIErrorMessageUnsupportedContent, "unknown"),
		typeName: openAIErrorTypeInvalidRequest, code: codeUnsupportedContent,
	},
	{
		status: http.StatusBadRequest, message: openAIErrorMessageInvalidImage,
		typeName: openAIErrorTypeInvalidRequest, code: codeInvalidImage,
	},
	{
		status: http.StatusBadRequest, message: openAIErrorMessageImageURLUnsupported,
		typeName: openAIErrorTypeInvalidRequest, code: codeImageURLUnsupported,
	},
	{
		status: http.StatusRequestEntityTooLarge, message: openAIErrorMessageRequestTooLarge,
		typeName: openAIErrorTypeInvalidRequest, code: codeRequestTooLarge,
	},
	{
		status: http.StatusBadRequest, message: openAIErrorMessageUnsupportedParameter,
		typeName: openAIErrorTypeInvalidRequest, code: codeUnsupportedParameter,
	},
	{
		status: http.StatusNotFound, message: openAIErrorMessageUnsupportedEndpoint,
		typeName: openAIErrorTypeInvalidRequest, code: codeUnsupportedEndpoint,
	},
	{
		status: http.StatusBadRequest, message: openAIErrorMessageContinuationUnavailable,
		typeName: openAIErrorTypeInvalidRequest, code: codeContinuationUnavailable,
	},
	{
		status: http.StatusBadRequest, message: openAIErrorMessageContextLengthExceeded,
		typeName: openAIErrorTypeInvalidRequest, code: codeContextLengthExceeded,
	},
	{
		status: http.StatusNotFound, message: openAIErrorMessageUnsupportedModel,
		typeName: openAIErrorTypeInvalidRequest, code: codeUnsupportedModel,
	},
	{
		status: http.StatusServiceUnavailable, message: openAIErrorMessageModelCatalogIdentityConflict,
		typeName: openAIErrorTypeServer, code: codeModelCatalogIdentityConflict,
	},
	{
		status: http.StatusServiceUnavailable, message: openAIErrorMessageModelCatalogRefreshRequired,
		typeName: openAIErrorTypeServer, code: codeModelCatalogRefreshRequired,
	},
	{
		status: http.StatusNotFound, message: openAIErrorMessageUpstreamUnsupportedModel,
		typeName: openAIErrorTypeInvalidRequest, code: codeUpstreamUnsupportedModel,
	},
	{
		status: http.StatusTooManyRequests, message: openAIErrorMessageRateLimited,
		typeName: openAIErrorTypeRateLimit, code: codeRateLimited,
	},
	{
		status: http.StatusBadGateway, message: openAIErrorMessageDefinitiveAuthRejection,
		typeName: openAIErrorTypeAuthentication, code: codeDefinitiveAuthRejection,
	},
	{
		status: http.StatusServiceUnavailable, message: openAIErrorMessageDefinitivePreExecutionUnavailable,
		typeName: openAIErrorTypeServer, code: codeDefinitivePreExecutionUnavailable,
	},
	{
		status: http.StatusForbidden, message: openAIErrorMessagePermissionDenied,
		typeName: openAIErrorTypePermission, code: codePermissionDenied,
	},
	{
		status: http.StatusForbidden, message: openAIErrorMessageAccountRestricted,
		typeName: openAIErrorTypePermission, code: codeAccountRestricted,
	},
	{
		status: http.StatusBadGateway, message: openAIErrorMessageResponseStarted,
		typeName: openAIErrorTypeServer, code: codeResponseStarted,
	},
	{
		status: http.StatusRequestTimeout, message: openAIErrorMessageCancellation,
		typeName: openAIErrorTypeServer, code: codeCancellation,
	},
	{
		status: http.StatusBadGateway, message: openAIErrorMessageGatewayResponseTooLarge,
		typeName: openAIErrorTypeServer, code: codeGatewayResponseTooLarge,
	},
	{
		status: http.StatusServiceUnavailable, message: openAIErrorMessageRuntimeUnavailable,
		typeName: openAIErrorTypeServer, code: codeRuntimeUnavailable,
	},
	defaultOpenAIErrorSpec,
}

type openAIResponseState struct {
	writer         http.ResponseWriter
	writeAttempted bool
	openAI         bool
	collector      *chatCollector
	stream         *chatStream
	clientCtx      context.Context
}

func (state *openAIResponseState) Header() http.Header {
	return state.writer.Header()
}

func (state *openAIResponseState) WriteHeader(status int) {
	state.writeAttempted = true
	state.writer.WriteHeader(status)
}

func (state *openAIResponseState) Write(value []byte) (int, error) {
	state.writeAttempted = true
	return state.writer.Write(value)
}

func (state *openAIResponseState) Unwrap() http.ResponseWriter {
	return state.writer
}

type openAIFlushingResponseWriter struct {
	*openAIResponseState
	flusher http.Flusher
}

func (writer *openAIFlushingResponseWriter) Flush() {
	writer.writeAttempted = true
	writer.flusher.Flush()
}

func openAIErrorSpecForKnownCode(code string) (openAIErrorSpec, bool) {
	for _, spec := range openAIErrorSpecs {
		if spec.code == code {
			return spec, true
		}
	}
	return openAIErrorSpec{}, false
}

func openAIErrorSpecForCode(code string) openAIErrorSpec {
	if spec, ok := openAIErrorSpecForKnownCode(code); ok {
		return spec
	}
	return defaultOpenAIErrorSpec
}

func encodeOpenAIErrorSpec(spec openAIErrorSpec) []byte {
	body, _ := json.Marshal(openAIErrorEnvelope{Error: openAIError{
		Message: spec.message,
		Type:    spec.typeName,
		Code:    spec.code,
	}})
	return body
}

func writeOpenAIError(w http.ResponseWriter, code string) {
	spec := openAIErrorSpecForCode(code)
	writeOpenAIErrorSpec(w, spec.status, spec)
}

func writeOpenAIErrorParam(w http.ResponseWriter, code, param string) {
	spec := openAIErrorSpecForCode(code)
	body, _ := json.Marshal(openAIErrorEnvelope{Error: openAIError{
		Message: spec.message,
		Type:    spec.typeName,
		Code:    spec.code,
		Param:   param,
	}})
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(spec.status)
	_, _ = w.Write(append(body, '\n'))
}

func writeOpenAIInvalidMethod(w http.ResponseWriter) {
	spec := openAIErrorSpecForCode(codeInvalidRequest)
	writeOpenAIErrorSpec(w, http.StatusMethodNotAllowed, spec)
}

func writeOpenAIErrorSpec(w http.ResponseWriter, status int, spec openAIErrorSpec) {
	body := encodeOpenAIErrorSpec(spec)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(append(body, '\n'))
}

func openAITrackedResponseWriter(w http.ResponseWriter, openAI bool) (http.ResponseWriter, *openAIResponseState) {
	state := &openAIResponseState{writer: w, openAI: openAI}
	flusher, ok := w.(http.Flusher)
	if !ok {
		return state, state
	}
	return &openAIFlushingResponseWriter{openAIResponseState: state, flusher: flusher}, state
}

func responseStateFromWriter(w http.ResponseWriter) *openAIResponseState {
	switch writer := w.(type) {
	case *openAIResponseState:
		return writer
	case *openAIFlushingResponseWriter:
		return writer.openAIResponseState
	default:
		return nil
	}
}

func openAIResponseWriteAttempted(w http.ResponseWriter) bool {
	state := responseStateFromWriter(w)
	return state != nil && state.writeAttempted
}

func (s *Server) serveRecovered(
	w http.ResponseWriter,
	r *http.Request,
	openAI bool,
	handle func(http.ResponseWriter),
) {
	tracked, state := openAITrackedResponseWriter(w, openAI)
	defer func() {
		if recover() == nil {
			return
		}
		responseCommitted, errorCode, writeFallback := planRecoveredHTTPResponse(state)
		attrs := make([]any, 0, 5)
		attrs = append(
			attrs,
			slog.String("method", safeHTTPMethod(r)),
			slog.String("route", safeHTTPRoute(r)),
		)
		if state.stream != nil {
			attrs = append(attrs, slog.Bool("stream", true))
		} else if state.collector != nil {
			attrs = append(attrs, slog.Bool("stream", false))
		}
		attrs = append(
			attrs,
			slog.Bool("response_committed", responseCommitted),
			slog.String("error_code", errorCode),
		)
		s.logger.Error("http_handler_panic", attrs...)
		if writeFallback != nil {
			writeFallback()
		}
	}()
	handle(tracked)
}

func planRecoveredHTTPResponse(state *openAIResponseState) (bool, string, func()) {
	if state.stream != nil {
		stream := state.stream
		if stream.writeInProgress || (!stream.started && state.writeAttempted) {
			stream.closed = true
			return true, "none", nil
		}
		if stream.started {
			if !stream.closed && !stream.writeError &&
				(state.clientCtx == nil || state.clientCtx.Err() == nil) {
				return true, codeServerError, func() {
					defer func() { stream.closed = true }()
					_ = stream.writeTerminalError()
				}
			}
			stream.closed = true
			return true, "none", nil
		}
		stream.closed = true
		if stream.eventSeen {
			return false, codeResponseStarted, func() {
				writeOpenAIError(state.writer, codeResponseStarted)
			}
		}
		return false, codeAmbiguousTransport, func() {
			writeOpenAIError(state.writer, codeAmbiguousTransport)
		}
	}
	if state.collector != nil {
		state.collector.closed = true
		if state.writeAttempted {
			return true, "none", nil
		}
		if state.collector.size > 0 {
			return false, codeResponseStarted, func() {
				writeOpenAIError(state.writer, codeResponseStarted)
			}
		}
		return false, codeAmbiguousTransport, func() {
			writeOpenAIError(state.writer, codeAmbiguousTransport)
		}
	}
	if state.writeAttempted {
		return true, "none", nil
	}
	if state.openAI {
		return false, codeAmbiguousTransport, func() {
			writeOpenAIError(state.writer, codeAmbiguousTransport)
		}
	}
	return false, codeRuntimeUnavailable, func() {
		writeGatewayResponse(state.writer, http.StatusInternalServerError, gatewayResponse{Error: codeRuntimeUnavailable})
	}
}

func safeHTTPMethod(r *http.Request) string {
	if r == nil {
		return "OTHER"
	}
	switch r.Method {
	case http.MethodGet,
		http.MethodPost,
		http.MethodPut,
		http.MethodDelete,
		http.MethodHead,
		http.MethodOptions,
		http.MethodPatch:
		return r.Method
	default:
		return "OTHER"
	}
}

func safeHTTPRoute(r *http.Request) string {
	if r == nil || r.URL == nil {
		return "other"
	}
	switch r.URL.Path {
	case chatCompletionsPath:
		if r.URL.RawPath == "" {
			return chatCompletionsPath
		}
		return "other"
	case modelsPath:
		if r.URL.RawPath == "" {
			return modelsPath
		}
		return "other"
	case "/healthz":
		return "/healthz"
	case internalActiveAccountPath:
		return internalActiveAccountPath
	case internalExecutionObservationsPath:
		return internalExecutionObservationsPath
	default:
		if strings.HasPrefix(r.URL.Path, internalPlatformModelSyncPrefix) {
			return "/internal/v1/platform-model-sync/*"
		}
		return "other"
	}
}

type toolSchemaFailure struct {
	index      int
	name, rule string
}

func toolSchemaErrorMessage(code string, failure toolSchemaFailure) string {
	prefix := "The tool schema is invalid: "
	if code == codeUnsupportedToolSchema {
		prefix = "The tool schema is not supported: "
	}
	return fmt.Sprintf("%stools[%d]: %s.", prefix, failure.index, failure.rule)
}

func writeToolSchemaError(w http.ResponseWriter, code string, f toolSchemaFailure) {
	spec := openAIErrorSpecForCode(code)
	location := fmt.Sprintf("tools[%d]", f.index)
	message := toolSchemaErrorMessage(code, f)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(spec.status)
	_ = json.NewEncoder(w).Encode(openAIErrorEnvelope{Error: openAIError{Message: message, Type: spec.typeName, Code: spec.code, Param: location + ".function.parameters", ToolName: f.name, Rule: f.rule}})
}
