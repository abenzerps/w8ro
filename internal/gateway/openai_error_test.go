package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/core/models"
	corerouter "github.com/abenzerps/w8ro/internal/core/router"
)

const testInterruptedErrorFrame = "event: error\ndata: {\"error\":{\"message\":\"This response was interrupted by an upstream error. Send your message again or type \\\"continue\\\" to pick up where it stopped.\",\"type\":\"server_error\",\"code\":\"server_error\"}}\n\n"

func TestOpenAIErrorEnvelopeGolden(t *testing.T) {
	tests := []struct {
		code   string
		status int
		body   string
	}{
		{codeUpstreamRefused, http.StatusBadRequest, "{\"error\":{\"message\":\"The upstream service refused this request without giving a reason. If this keeps happening, update w8ro.\",\"type\":\"invalid_request_error\",\"code\":\"upstream_refused\"}}\n"},
		{codeCompatibilityUpdateRequired, http.StatusBadRequest, "{\"error\":{\"message\":\"w8ro needs a compatibility update. Try again later or update w8ro.\",\"type\":\"invalid_request_error\",\"code\":\"compatibility_update_required\"}}\n"},
		{codeClientUpdateRequired, http.StatusBadRequest, "{\"error\":{\"message\":\"This build can no longer authorize accounts. Update w8ro.\",\"type\":\"invalid_request_error\",\"code\":\"client_update_required\"}}\n"},
		{codeAccountActionRequired, http.StatusBadRequest, "{\"error\":{\"message\":\"Your accounts need attention before they can use this model. Run \\\"w8ro account list\\\" to see which one and what to do.\",\"type\":\"invalid_request_error\",\"code\":\"account_action_required\"}}\n"},
		{codeNoAccount, http.StatusBadRequest, "{\"error\":{\"message\":\"None of your accounts can use this model right now. Run \\\"w8ro account list\\\" to check your accounts, or \\\"w8ro setup\\\" to add one.\",\"type\":\"invalid_request_error\",\"code\":\"no_account\"}}\n"},
		{codeServerError, http.StatusServiceUnavailable, "{\"error\":{\"message\":\"This model is not accepting requests from your accounts right now. Please try again in a few minutes.\",\"type\":\"server_error\",\"code\":\"server_error\"}}\n"},
		{
			codeGatewayUnauthorized, http.StatusUnauthorized,
			"{\"error\":{\"message\":\"Gateway authorization failed for this request.\",\"type\":\"authentication_error\",\"code\":\"gateway_unauthorized\"}}\n",
		},
		{
			codeInvalidRequest, http.StatusBadRequest,
			"{\"error\":{\"message\":\"The request body does not match the supported chat format.\",\"type\":\"invalid_request_error\",\"code\":\"invalid_request\"}}\n",
		},
		{
			codeUpstreamInvalidRequest, http.StatusBadRequest,
			"{\"error\":{\"message\":\"The upstream request was rejected as invalid.\",\"type\":\"invalid_request_error\",\"code\":\"upstream_invalid_request\"}}\n",
		},
		{
			codeUnsupportedToolSchema, http.StatusBadRequest,
			"{\"error\":{\"message\":\"The tool schema is not supported.\",\"type\":\"invalid_request_error\",\"code\":\"unsupported_tool_schema\"}}\n",
		},
		{
			codeUnsupportedResponseFormat, http.StatusBadRequest,
			"{\"error\":{\"message\":\"The response format is not supported.\",\"type\":\"invalid_request_error\",\"code\":\"unsupported_response_format\"}}\n",
		},
		{
			codeUnsupportedContent, http.StatusBadRequest,
			"{\"error\":{\"message\":\"This request contains an unsupported content type (unknown). Only text and image content are supported.\",\"type\":\"invalid_request_error\",\"code\":\"unsupported_content\"}}\n",
		},
		{codeInvalidImage, http.StatusBadRequest, testInvalidImageBody},
		{codeImageURLUnsupported, http.StatusBadRequest, testImageURLUnsupportedBody},
		{codeRequestTooLarge, http.StatusRequestEntityTooLarge, testRequestTooLargeBody},
		{
			codeUnsupportedParameter, http.StatusBadRequest,
			"{\"error\":{\"message\":\"The request contains an unsupported parameter.\",\"type\":\"invalid_request_error\",\"code\":\"unsupported_parameter\"}}\n",
		},
		{
			codeUnsupportedEndpoint, http.StatusNotFound,
			"{\"error\":{\"message\":\"This endpoint is not supported by this gateway.\",\"type\":\"invalid_request_error\",\"code\":\"unsupported_endpoint\"}}\n",
		},
		{
			codeContinuationUnavailable, http.StatusBadRequest,
			"{\"error\":{\"message\":\"The previous assistant turn could not be continued.\",\"type\":\"invalid_request_error\",\"code\":\"continuation_unavailable\"}}\n",
		},
		{
			codeContextLengthExceeded, http.StatusBadRequest,
			"{\"error\":{\"message\":\"The input exceeds the model context window limit.\",\"type\":\"invalid_request_error\",\"code\":\"context_length_exceeded\"}}\n",
		},
		{
			codeUnsupportedModel, http.StatusNotFound,
			"{\"error\":{\"message\":\"The requested model is not available.\",\"type\":\"invalid_request_error\",\"code\":\"unsupported_model\"}}\n",
		},
		{
			codeModelCatalogRefreshRequired, http.StatusServiceUnavailable,
			"{\"error\":{\"message\":\"The local model catalog must be refreshed.\",\"type\":\"server_error\",\"code\":\"model_catalog_refresh_required\"}}\n",
		},
		{
			codeModelCatalogIdentityConflict, http.StatusServiceUnavailable,
			"{\"error\":{\"message\":\"The local model catalog contains a model identity conflict.\",\"type\":\"server_error\",\"code\":\"model_catalog_identity_conflict\"}}\n",
		},
		{
			codeUpstreamUnsupportedModel, http.StatusNotFound,
			"{\"error\":{\"message\":\"The requested model is not available upstream.\",\"type\":\"invalid_request_error\",\"code\":\"upstream_unsupported_model\"}}\n",
		},
		{
			codeRateLimited, http.StatusTooManyRequests,
			"{\"error\":{\"message\":\"Requests are briefly rate limited by the upstream service. Please try again shortly.\",\"type\":\"rate_limit_error\",\"code\":\"rate_limited\"}}\n",
		},
		{
			codeDefinitiveAuthRejection, http.StatusBadGateway,
			"{\"error\":{\"message\":\"Upstream authentication was rejected.\",\"type\":\"authentication_error\",\"code\":\"definitive_auth_rejection\"}}\n",
		},
		{
			codeDefinitivePreExecutionUnavailable, http.StatusServiceUnavailable,
			"{\"error\":{\"message\":\"The upstream service is unavailable.\",\"type\":\"server_error\",\"code\":\"definitive_pre_execution_unavailable\"}}\n",
		},
		{
			codePermissionDenied, http.StatusForbidden,
			"{\"error\":{\"message\":\"The request is not permitted by this gateway.\",\"type\":\"permission_error\",\"code\":\"permission_denied\"}}\n",
		},
		{
			codeAccountRestricted, http.StatusForbidden,
			"{\"error\":{\"message\":\"Your upstream account is restricted or requires verification with the provider. Check your provider account, or add another account with \\\"w8ro setup\\\".\",\"type\":\"permission_error\",\"code\":\"account_restricted\"}}\n",
		},
		{
			codeAmbiguousTransport, http.StatusBadGateway,
			"{\"error\":{\"message\":\"The upstream result is unavailable.\",\"type\":\"server_error\",\"code\":\"ambiguous_transport\"}}\n",
		},
		{
			codeResponseStarted, http.StatusBadGateway,
			"{\"error\":{\"message\":\"The response could not be completed.\",\"type\":\"server_error\",\"code\":\"response_started\"}}\n",
		},
		{
			codeCancellation, http.StatusRequestTimeout,
			"{\"error\":{\"message\":\"The request was cancelled before it completed.\",\"type\":\"server_error\",\"code\":\"cancellation\"}}\n",
		},
		{
			codeGatewayResponseTooLarge, http.StatusBadGateway,
			"{\"error\":{\"message\":\"The response exceeded the local size limit.\",\"type\":\"server_error\",\"code\":\"gateway_response_too_large\"}}\n",
		},
		{
			codeRuntimeUnavailable, http.StatusServiceUnavailable,
			"{\"error\":{\"message\":\"The local runtime is unavailable.\",\"type\":\"server_error\",\"code\":\"runtime_unavailable\"}}\n",
		},
	}
	if len(tests) != len(openAIErrorSpecs) {
		t.Fatalf("golden table covers %d specs, production table has %d", len(tests), len(openAIErrorSpecs))
	}
	covered := make(map[string]struct{}, len(tests))
	for _, test := range tests {
		if _, duplicate := covered[test.code]; duplicate {
			t.Fatalf("duplicate golden spec %q", test.code)
		}
		covered[test.code] = struct{}{}
	}
	for _, spec := range openAIErrorSpecs {
		if _, found := covered[spec.code]; !found {
			t.Fatalf("golden table is missing spec %q", spec.code)
		}
	}

	for _, test := range tests {
		t.Run(test.code, func(t *testing.T) {
			for iteration := 0; iteration < 2; iteration++ {
				response := httptest.NewRecorder()
				writeOpenAIError(response, test.code)
				assertGatewayResponse(t, response, test.status, test.body)
				if bytes.Count(response.Body.Bytes(), []byte{'\n'}) != 1 ||
					!bytes.HasSuffix(response.Body.Bytes(), []byte{'\n'}) {
					t.Fatalf("body does not have one terminal LF: %q", response.Body.String())
				}
			}
		})
	}

	signal := regexp.MustCompile(`(?i)\b(?:context|window|prompt|token|tokens|input|request|model)\b`)
	action := regexp.MustCompile(`(?i)\b(?:too\s+(?:large|long|many)|exceed(?:s|ed|ing)?|overflow|limit|maximum|max)\b`)
	for _, spec := range openAIErrorSpecs {
		t.Run("classifier/"+spec.code, func(t *testing.T) {
			if len(spec.message) < 30 {
				t.Fatalf("message %q is shorter than 30 characters", spec.message)
			}
			signalMatch := signal.MatchString(spec.message)
			actionMatch := action.MatchString(spec.message)
			if spec.code == codeContextLengthExceeded {
				if !signalMatch || !actionMatch {
					t.Fatalf("context overflow message %q must match both classifier rules", spec.message)
				}
				return
			}
			if spec.code == codeRequestTooLarge {
				// The 413 contract has its own HTTP status and intentionally
				// describes the request size limit.
				return
			}
			if signalMatch && actionMatch {
				t.Fatalf("non-overflow message %q matches the OpenClaw context-overflow candidate rule", spec.message)
			}
		})
	}
	toolSchemaRules := []string{
		"schema_invalid_json",
		"schema_invalid_structure",
		"schema_root_not_object",
		"schema_too_large",
		"schema_too_deep",
		"schema_too_many_nodes",
		"schema_ref_unresolved",
		"schema_ref_cycle",
		"schema_ref_limit",
		"schema_expansion_limit",
		"schema_request_budget",
	}
	for _, code := range []string{codeInvalidRequest, codeUnsupportedToolSchema} {
		for _, rule := range toolSchemaRules {
			for _, index := range []int{0, 1, 42} {
				message := toolSchemaErrorMessage(code, toolSchemaFailure{
					index: index, name: "token-limit", rule: rule,
				})
				if len(message) < 30 {
					t.Fatalf("tool schema message %q is shorter than 30 characters", message)
				}
				if strings.Contains(message, "token-limit") {
					t.Fatalf("tool schema message %q leaked the client tool name", message)
				}
				if signal.MatchString(message) && action.MatchString(message) {
					t.Fatalf("tool schema message %q matches the OpenClaw context-overflow candidate rule", message)
				}
			}
		}
	}

	t.Run("invalid request method status", func(t *testing.T) {
		response := httptest.NewRecorder()
		writeOpenAIInvalidMethod(response)
		assertGatewayResponse(
			t,
			response,
			http.StatusMethodNotAllowed,
			"{\"error\":{\"message\":\"The request body does not match the supported chat format.\",\"type\":\"invalid_request_error\",\"code\":\"invalid_request\"}}\n",
		)
	})

	t.Run("unknown closes to ambiguous transport", func(t *testing.T) {
		const sentinel = "SENTINEL_RAW_INTERNAL_CODE_MESSAGE_CAUSE"
		response := httptest.NewRecorder()
		writeOpenAIError(response, sentinel)
		assertGatewayResponse(
			t,
			response,
			http.StatusBadGateway,
			"{\"error\":{\"message\":\"The upstream result is unavailable.\",\"type\":\"server_error\",\"code\":\"ambiguous_transport\"}}\n",
		)
		if strings.Contains(response.Body.String(), sentinel) {
			t.Fatal("unknown internal code leaked")
		}
	})
}

func TestGatewayMalformedImageRejectionIsInvalidImage(t *testing.T) {
	harness := newReleasedDecoderHarness(t)
	const sentinel = "SENTINEL_IMAGE_CONTENT_URL"
	body := `{"model":"chat-host-model","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"` + sentinel + `"}}]}]}`
	response := serveGateway(
		harness.server,
		http.MethodPost,
		chatCompletionsPath,
		body,
		[]string{"Bearer " + controlTestKey},
	)
	assertGatewayResponse(t, response, http.StatusBadRequest, testOpenAIErrorBody(codeInvalidImage))
	assertOpenAIErrorNoSentinel(t, response, sentinel)
	if harness.resolver.callCount() != 0 || harness.execution.calls != 0 ||
		harness.executor.calls != 0 || harness.upstream.calls != 0 {
		t.Fatalf(
			"image rejection reached downstream: resolver:%d execution:%d executor:%d upstream:%d",
			harness.resolver.callCount(), harness.execution.calls,
			harness.executor.calls, harness.upstream.calls,
		)
	}
	found := false
	for _, count := range harness.server.gatewayObservations.snapshot() {
		if count.Kind == app.ExecutionObservationGatewayPreExecution &&
			count.Fact == app.ExecutionObservationGatewayRejected &&
			count.Stage == app.ExecutionObservationRequestDecode &&
			count.Reason == app.ExecutionObservationReasonInvalidImage &&
			count.Count == 1 {
			found = true
		}
	}
	if !found {
		t.Fatal("image rejection was not counted as an invalid_image decode reason")
	}
}

func TestPublicCodeFailureSelectsStableGatewayCode(t *testing.T) {
	for _, code := range []string{
		codeUnsupportedContent,
		codeContinuationUnavailable,
		codeContextLengthExceeded,
		codeInvalidImage,
		codeImageURLUnsupported,
	} {
		t.Run(code, func(t *testing.T) {
			failure, err := app.NewPublicCodeExecutionFailure(app.ExecutionFailureInvalidRequest, code)
			if err != nil {
				t.Fatal(err)
			}
			response := httptest.NewRecorder()
			(&Server{}).writePreResponseChatFailure(response, failure)
			assertGatewayResponse(t, response, http.StatusBadRequest, testOpenAIErrorBody(code))
		})
	}
}

func TestPublicCodeUnsupportedParameterWithoutParamFallsBack(t *testing.T) {
	failure, err := app.NewPublicCodeExecutionFailure(app.ExecutionFailureInvalidRequest, "unsupported_parameter")
	if err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	(&Server{}).writePreResponseChatFailure(response, failure)
	assertGatewayResponse(t, response, http.StatusBadRequest, testOpenAIErrorBody(codeUpstreamInvalidRequest))
}

func TestOpenAIErrorTerminalSSEGolden(t *testing.T) {
	tests := []struct {
		name string
		code string
		body string
	}{
		{"upstream refused", codeUpstreamRefused, testInterruptedErrorFrame},
		{
			"response started", codeResponseStarted,
			testInterruptedErrorFrame,
		},
		{
			"cancellation", codeCancellation,
			testInterruptedErrorFrame,
		},
		{
			"response too large", codeGatewayResponseTooLarge,
			testInterruptedErrorFrame,
		},
		{
			"upstream invalid request", codeUpstreamInvalidRequest,
			testInterruptedErrorFrame,
		},
		{
			"upstream unsupported model", codeUpstreamUnsupportedModel,
			testInterruptedErrorFrame,
		},
		{
			"refresh required is not a terminal code", codeModelCatalogRefreshRequired,
			testInterruptedErrorFrame,
		},
		{
			"identity conflict is not a terminal code", codeModelCatalogIdentityConflict,
			testInterruptedErrorFrame,
		},
		{
			"unsupported endpoint is not a terminal code", codeUnsupportedEndpoint,
			testInterruptedErrorFrame,
		},
		{
			"unknown post-start closes to response started", "SENTINEL_TERMINAL_INTERNAL_CODE",
			testInterruptedErrorFrame,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			writer := newRecordingFlusher()
			writer.header.Set("Content-Type", "text/event-stream")
			writer.status = http.StatusOK
			writer.body.WriteString("data: SENTINEL_SAFE_FRAME\n\n")
			stream := &chatStream{
				writer: writer, flusher: writer, model: "sentinel-model", started: true,
			}
			if err := stream.writeTerminalError(); err != nil {
				t.Fatal(err)
			}
			if writer.status != http.StatusOK ||
				writer.header.Get("Content-Type") != "text/event-stream" ||
				writer.bodyString() != "data: SENTINEL_SAFE_FRAME\n\n"+test.body {
				t.Fatalf("terminal SSE = status %d body %q", writer.status, writer.bodyString())
			}
			if !stream.closed || writer.flushCount() != 1 ||
				strings.Contains(writer.bodyString(), "[DONE]") ||
				strings.Contains(writer.bodyString(), test.code) && strings.HasPrefix(test.code, "SENTINEL_") {
				t.Fatalf("terminal SSE state = closed:%v flushes:%d body:%q", stream.closed, writer.flushCount(), writer.bodyString())
			}
		})
	}
}

func TestOpenAIUpstreamClassifiedCodesRejectDynamicDetail(t *testing.T) {
	const sentinel = "SENTINEL_UPSTREAM_BODY_HEADER_MESSAGE_STATUS_EXCEPTION_CAUSE"
	for _, code := range []string{codeUpstreamInvalidRequest, codeUpstreamUnsupportedModel, codeUpstreamRefused} {
		t.Run(code+" HTTP", func(t *testing.T) {
			response := httptest.NewRecorder()
			writeOpenAIError(response, code+":"+sentinel)
			assertGatewayResponse(
				t,
				response,
				http.StatusBadGateway,
				testOpenAIErrorBody(codeAmbiguousTransport),
			)
			assertOpenAIErrorNoSentinel(t, response, sentinel)
		})

		t.Run(code+" terminal SSE", func(t *testing.T) {
			writer := newRecordingFlusher()
			writer.header.Set("Content-Type", "text/event-stream")
			writer.status = http.StatusOK
			stream := &chatStream{
				writer: writer, flusher: writer, model: "sentinel-model", started: true,
			}
			if err := stream.writeTerminalError(); err != nil {
				t.Fatal(err)
			}
			want := testInterruptedErrorFrame
			if writer.bodyString() != want || strings.Contains(writer.bodyString(), sentinel) ||
				strings.Contains(writer.bodyString(), "[DONE]") {
				t.Fatalf("dynamic terminal detail escaped allowlist: %q", writer.bodyString())
			}
		})
	}
}

type panickingGatewayCredentialProvider struct{ value any }

func (*panickingGatewayCredentialProvider) GatewayKeySlots() int { return 1 }

func (provider *panickingGatewayCredentialProvider) CurrentGatewayCredentials(context.Context) (GatewayCredentials, error) {
	panic(provider.value)
}

type panickingHostModelResolver struct{ value any }

func (resolver *panickingHostModelResolver) ResolveHostModel(
	context.Context,
	models.HostModelID,
) (HostModelResolution, app.ModelHostDisposition, error) {
	panic(resolver.value)
}

type panicOnFlushWriter struct {
	*recordingFlusher
	panicAt int
	value   any
}

type writeThenPanicWriter struct {
	*recordingFlusher
	panicAt int
	value   any
}

func (writer *writeThenPanicWriter) Write(value []byte) (int, error) {
	written, err := writer.recordingFlusher.Write(value)
	if writer.writeCount() == writer.panicAt {
		panic(writer.value)
	}
	return written, err
}

func (writer *panicOnFlushWriter) Flush() {
	writer.recordingFlusher.Flush()
	if writer.flushCount() == writer.panicAt {
		panic(writer.value)
	}
}

func TestOpenAIErrorPanicValuesAreSecretSafe(t *testing.T) {
	const sentinel = "SENTINEL_PANIC_TOKEN_HEADER_EXCEPTION_PATH_ACCOUNT_PROJECT"

	t.Run("authorization returned error on both public routes", func(t *testing.T) {
		server, err := NewServer(
			&controlKeyProvider{err: errors.New(sentinel)},
			&foundationAccountAccessor{},
			&foundationAccountActivator{},
			&foundationHostModelResolver{},
			&foundationModelListResolver{},
			&foundationChatExecution{},
			net.Listen,
		)
		if err != nil {
			t.Fatal(err)
		}
		if err := server.MarkReady(); err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{modelsPath, chatCompletionsPath} {
			method := http.MethodGet
			body := ""
			if path == chatCompletionsPath {
				method = http.MethodPost
				body = validChatRequest(false)
			}
			response := serveGateway(server, method, path, body, []string{"Bearer " + controlTestKey})
			assertGatewayResponse(t, response, http.StatusUnauthorized, testOpenAIErrorBody(codeGatewayUnauthorized))
			assertOpenAIErrorNoSentinel(t, response, sentinel)
		}
	})

	t.Run("authorization dependency on both public routes", func(t *testing.T) {
		server, err := NewServer(
			&panickingGatewayCredentialProvider{value: sentinel},
			&foundationAccountAccessor{},
			&foundationAccountActivator{},
			&foundationHostModelResolver{},
			&foundationModelListResolver{},
			&foundationChatExecution{},
			net.Listen,
		)
		if err != nil {
			t.Fatal(err)
		}
		if err := server.MarkReady(); err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{modelsPath, chatCompletionsPath} {
			method := http.MethodGet
			body := ""
			if path == chatCompletionsPath {
				method = http.MethodPost
				body = validChatRequest(false)
			}
			response := serveGateway(server, method, path, body, []string{"Bearer " + controlTestKey})
			assertGatewayResponse(t, response, http.StatusBadGateway, testOpenAIErrorBody(codeAmbiguousTransport))
			assertOpenAIErrorNoSentinel(t, response, sentinel)
		}
	})

	t.Run("models resolver", func(t *testing.T) {
		resolver := &modelListResolverFake{resolve: func(context.Context) (ModelListResult, error) {
			panic(sentinel)
		}}
		server := modelsTestServer(t, resolver, StatusReady)
		response := serveModels(server, http.MethodGet, modelsPath, nil, true)
		assertGatewayResponse(t, response, http.StatusBadGateway, testOpenAIErrorBody(codeAmbiguousTransport))
		assertOpenAIErrorNoSentinel(t, response, sentinel)
	})

	t.Run("chat resolver", func(t *testing.T) {
		server := chatTestServer(
			t,
			&controlKeyProvider{key: []byte(controlTestKey)},
			&panickingHostModelResolver{value: sentinel},
			&foundationChatExecution{},
			StatusReady,
		)
		response := serveGateway(
			server, http.MethodPost, chatCompletionsPath, validChatRequest(false),
			[]string{"Bearer " + controlTestKey},
		)
		assertGatewayResponse(t, response, http.StatusBadGateway, testOpenAIErrorBody(codeAmbiguousTransport))
		assertOpenAIErrorNoSentinel(t, response, sentinel)
	})

	t.Run("chat execution before event", func(t *testing.T) {
		fixture := newChatFixture(t)
		execution := &chatExecutionFake{execute: func(
			context.Context,
			app.ExecutionRequest,
			[]accounts.Account,
			corerouter.VariantAccessor,
			app.ExecutionEventConsumer,
		) app.ExecutionFailure {
			panic(sentinel)
		}}
		server := chatTestServer(
			t,
			&controlKeyProvider{key: []byte(controlTestKey)},
			&chatResolverFake{resolution: fixture.resolution, found: true},
			execution,
			StatusReady,
		)
		response := serveGateway(
			server, http.MethodPost, chatCompletionsPath, validChatRequest(false),
			[]string{"Bearer " + controlTestKey},
		)
		assertGatewayResponse(t, response, http.StatusBadGateway, testOpenAIErrorBody(codeAmbiguousTransport))
		assertOpenAIErrorNoSentinel(t, response, sentinel)
	})

	t.Run("non-stream execution after event", func(t *testing.T) {
		fixture := newChatFixture(t)
		execution := &chatExecutionFake{execute: func(
			_ context.Context,
			_ app.ExecutionRequest,
			_ []accounts.Account,
			_ corerouter.VariantAccessor,
			consumer app.ExecutionEventConsumer,
		) app.ExecutionFailure {
			if err := consumer(chatContentEvent(t, "safe-before-panic")); err != nil {
				t.Fatal(err)
			}
			panic(sentinel)
		}}
		server := chatTestServer(
			t,
			&controlKeyProvider{key: []byte(controlTestKey)},
			&chatResolverFake{resolution: fixture.resolution, found: true},
			execution,
			StatusReady,
		)
		response := serveGateway(
			server, http.MethodPost, chatCompletionsPath, validChatRequest(false),
			[]string{"Bearer " + controlTestKey},
		)
		assertGatewayResponse(t, response, http.StatusBadGateway, testOpenAIErrorBody(codeResponseStarted))
		assertOpenAIErrorNoSentinel(t, response, sentinel)
		if strings.Contains(response.Body.String(), "safe-before-panic") {
			t.Fatal("partial response content leaked")
		}
	})

	t.Run("stream execution after event", func(t *testing.T) {
		fixture := newChatFixture(t)
		execution := &chatExecutionFake{execute: func(
			_ context.Context,
			_ app.ExecutionRequest,
			_ []accounts.Account,
			_ corerouter.VariantAccessor,
			consumer app.ExecutionEventConsumer,
		) app.ExecutionFailure {
			if err := consumer(chatContentEvent(t, "safe-before-panic")); err != nil {
				t.Fatal(err)
			}
			panic(sentinel)
		}}
		server := chatTestServer(
			t,
			&controlKeyProvider{key: []byte(controlTestKey)},
			&chatResolverFake{resolution: fixture.resolution, found: true},
			execution,
			StatusReady,
		)
		var panicLog bytes.Buffer
		server.httpServer.ErrorLog = log.New(&panicLog, "", 0)
		writer := newRecordingFlusher()
		server.httpServer.Handler.ServeHTTP(writer, authenticatedChatHTTPRequest(t, validChatRequest(true)))
		want := "data: {\"object\":\"chat.completion.chunk\",\"model\":\"chat-host-model\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"safe-before-panic\"},\"finish_reason\":null}]}\n\n" +
			testInterruptedErrorFrame
		_, _, gotNormalized := normalizeChatSSEBody(t, writer.bodyString())
		if writer.status != http.StatusOK || gotNormalized != want || writer.flushCount() != 2 ||
			strings.Contains(writer.bodyString(), "[DONE]") || panicLog.Len() != 0 {
			t.Fatalf("post-start panic response = status:%d flushes:%d body:%q log:%q", writer.status, writer.flushCount(), writer.bodyString(), panicLog.String())
		}
		if strings.Contains(writer.bodyString(), sentinel) || strings.Contains(panicLog.String(), sentinel) {
			t.Fatal("panic value leaked to stream or log")
		}
	})
}

func TestOpenAIRecoveryNeverAppendsAfterResponseCommit(t *testing.T) {
	const sentinel = "SENTINEL_COMMITTED_RESPONSE_PANIC_VALUE"

	t.Run("committed HTTP response", func(t *testing.T) {
		server := &Server{
			credentialProvider: &controlKeyProvider{key: []byte(controlTestKey)},
			gatewayKeySlots:    1,
			logger:             slog.New(slog.DiscardHandler),
		}
		handler := server.protectOpenAI(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("{\"safe\":true}\n"))
			panic(sentinel)
		}))
		request := gatewayHTTPRequest(http.MethodGet, "http://"+Address+modelsPath, nil)
		request.Header.Set("Authorization", "Bearer "+controlTestKey)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusOK || response.Body.String() != "{\"safe\":true}\n" ||
			strings.Contains(response.Body.String(), sentinel) ||
			strings.Contains(response.Body.String(), `"error"`) {
			t.Fatalf("committed HTTP recovery = status:%d body:%q", response.Code, response.Body.String())
		}
	})

	t.Run("DONE flush panic", func(t *testing.T) {
		fixture := newChatFixture(t)
		execution := &chatExecutionFake{execute: func(
			_ context.Context,
			_ app.ExecutionRequest,
			_ []accounts.Account,
			_ corerouter.VariantAccessor,
			consumer app.ExecutionEventConsumer,
		) app.ExecutionFailure {
			if err := consumer(chatContentEvent(t, "safe")); err != nil {
				t.Fatal(err)
			}
			return app.NoExecutionFailure()
		}}
		server := chatTestServer(
			t,
			&controlKeyProvider{key: []byte(controlTestKey)},
			&chatResolverFake{resolution: fixture.resolution, found: true},
			execution,
			StatusReady,
		)
		var panicLog bytes.Buffer
		server.httpServer.ErrorLog = log.New(&panicLog, "", 0)
		writer := &panicOnFlushWriter{
			recordingFlusher: newRecordingFlusher(), panicAt: 2, value: sentinel,
		}
		server.httpServer.Handler.ServeHTTP(
			writer,
			authenticatedChatHTTPRequest(t, validChatRequest(true)),
		)
		want := "data: {\"object\":\"chat.completion.chunk\",\"model\":\"chat-host-model\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"safe\"},\"finish_reason\":null}]}\n\n" +
			"data: [DONE]\n\n"
		_, _, gotNormalized := normalizeChatSSEBody(t, writer.bodyString())
		if writer.statusCode() != http.StatusOK || gotNormalized != want ||
			writer.flushCount() != 2 || panicLog.Len() != 0 ||
			strings.Contains(writer.bodyString(), "event: error") ||
			strings.Contains(writer.bodyString(), sentinel) {
			t.Fatalf(
				"DONE flush recovery = status:%d flushes:%d body:%q log:%q",
				writer.statusCode(), writer.flushCount(), writer.bodyString(), panicLog.String(),
			)
		}
	})

	t.Run("non-stream success write panic", func(t *testing.T) {
		fixture := newChatFixture(t)
		server := chatTestServer(
			t,
			&controlKeyProvider{key: []byte(controlTestKey)},
			&chatResolverFake{resolution: fixture.resolution, found: true},
			successfulChatExecution(t, "safe"),
			StatusReady,
		)
		var panicLog bytes.Buffer
		server.httpServer.ErrorLog = log.New(&panicLog, "", 0)
		writer := &writeThenPanicWriter{
			recordingFlusher: newRecordingFlusher(), panicAt: 1, value: sentinel,
		}
		server.httpServer.Handler.ServeHTTP(
			writer,
			authenticatedChatHTTPRequest(t, validChatRequest(false)),
		)
		want := successfulChatBody("safe")
		_, _, gotNormalized := normalizeChatJSONBody(t, writer.bodyString())
		if writer.statusCode() != http.StatusOK || gotNormalized != want ||
			writer.writeCount() != 1 || panicLog.Len() != 0 ||
			strings.Contains(writer.bodyString(), `"error"`) ||
			strings.Contains(writer.bodyString(), sentinel) {
			t.Fatalf(
				"non-stream write recovery = status:%d writes:%d body:%q log:%q",
				writer.statusCode(), writer.writeCount(), writer.bodyString(), panicLog.String(),
			)
		}
	})

	t.Run("first SSE frame write panic", func(t *testing.T) {
		fixture := newChatFixture(t)
		server := chatTestServer(
			t,
			&controlKeyProvider{key: []byte(controlTestKey)},
			&chatResolverFake{resolution: fixture.resolution, found: true},
			successfulChatExecution(t, "safe"),
			StatusReady,
		)
		var panicLog bytes.Buffer
		server.httpServer.ErrorLog = log.New(&panicLog, "", 0)
		writer := &writeThenPanicWriter{
			recordingFlusher: newRecordingFlusher(), panicAt: 1, value: sentinel,
		}
		server.httpServer.Handler.ServeHTTP(
			writer,
			authenticatedChatHTTPRequest(t, validChatRequest(true)),
		)
		want := "data: {\"object\":\"chat.completion.chunk\",\"model\":\"chat-host-model\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"safe\"},\"finish_reason\":null}]}\n\n"
		_, _, gotNormalized := normalizeChatSSEBody(t, writer.bodyString())
		if writer.statusCode() != http.StatusOK || gotNormalized != want ||
			writer.writeCount() != 1 || writer.flushCount() != 0 || panicLog.Len() != 0 ||
			strings.Contains(writer.bodyString(), "event: error") ||
			strings.Contains(writer.bodyString(), "[DONE]") ||
			strings.Contains(writer.bodyString(), sentinel) {
			t.Fatalf(
				"first SSE write recovery = status:%d writes:%d flushes:%d body:%q log:%q",
				writer.statusCode(), writer.writeCount(), writer.flushCount(), writer.bodyString(), panicLog.String(),
			)
		}
	})
}

func assertOpenAIErrorNoSentinel(t *testing.T, response *httptest.ResponseRecorder, sentinel string) {
	t.Helper()
	if strings.Contains(response.Body.String(), sentinel) {
		t.Fatalf("public error leaked sentinel in body: %q", response.Body.String())
	}
	for name, values := range response.Header() {
		if strings.Contains(name, sentinel) || strings.Contains(strings.Join(values, "\x00"), sentinel) {
			t.Fatalf("public error leaked sentinel in headers: %v", response.Header())
		}
	}
}

func testOpenAIErrorBody(code string) string {
	return string(encodeOpenAIError(code)) + "\n"
}

func testOpenAIErrorParamBody(code, param string) string {
	spec := openAIErrorSpecForCode(code)
	body, _ := json.Marshal(openAIErrorEnvelope{Error: openAIError{
		Message: spec.message,
		Type:    spec.typeName,
		Code:    spec.code,
		Param:   param,
	}})
	return string(body) + "\n"
}

func TestProviderToolSchemaFailureHTTPBeforeResponse(t *testing.T) {
	for _, stream := range []bool{false, true} {
		harness := newReleasedDecoderHarness(t)
		name, _ := app.ParseToolName("lookup")
		// A typed preparation failure returned by the executor must survive real
		// application routing without reaching the harness's upstream boundary.
		harness.executor.failure = app.NewToolSchemaExecutionFailure(0, name, errors.New("SENTINEL_SCHEMA_CAUSE"))
		body := m2ToolSchemaChatRequest(`{}`, "")
		if stream {
			body = strings.Replace(body, `{"model":`, `{"stream":true,"model":`, 1)
		}
		response := serveGateway(harness.server, http.MethodPost, chatCompletionsPath, body, []string{"Bearer " + controlTestKey})
		assertGatewayResponse(t, response, http.StatusBadRequest, schemaRejectionBody(codeUnsupportedToolSchema, 0, "lookup", "schema_expansion_limit"))
		assertOpenAIErrorNoSentinel(t, response, "SENTINEL_SCHEMA_CAUSE")
		if harness.execution.calls != 1 || harness.executor.calls != 1 || harness.upstream.calls != 0 {
			t.Fatal("typed provider preparation failure reached upstream or bypassed execution")
		}
	}
}

type deadlineRecordingWriter struct {
	header    http.Header
	status    int
	body      bytes.Buffer
	deadlines []time.Time
	setErr    error
	clearErr  error
}

func (w *deadlineRecordingWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}

func (w *deadlineRecordingWriter) WriteHeader(status int) { w.status = status }

func (w *deadlineRecordingWriter) Write(p []byte) (int, error) { return w.body.Write(p) }

func (w *deadlineRecordingWriter) SetReadDeadline(deadline time.Time) error {
	w.deadlines = append(w.deadlines, deadline)
	if deadline.IsZero() {
		return w.clearErr
	}
	return w.setErr
}

type flushingDeadlineRecordingWriter struct {
	*deadlineRecordingWriter
	flushed int
}

func (w *flushingDeadlineRecordingWriter) Flush() { w.flushed++ }

func TestOpenAIResponseStateUnwrapSupportsResponseController(t *testing.T) {
	for _, flushing := range []bool{false, true} {
		name := "non_flushing"
		if flushing {
			name = "flushing"
		}
		t.Run(name, func(t *testing.T) {
			base := &deadlineRecordingWriter{}
			var raw http.ResponseWriter = base
			if flushing {
				raw = &flushingDeadlineRecordingWriter{deadlineRecordingWriter: base}
			}
			tracked, _ := openAITrackedResponseWriter(raw, true)
			server := &Server{}
			called := false
			if err := server.withBodyReadDeadline(tracked, 5*time.Second, defaultChatBodyReadTimeout, func() {
				called = true
			}); err != nil {
				t.Fatalf("withBodyReadDeadline: %v", err)
			}
			if !called {
				t.Fatal("readBody callback was not invoked")
			}
			if len(base.deadlines) != 2 || base.deadlines[0].IsZero() || !base.deadlines[1].IsZero() {
				t.Fatalf("deadlines = %v, want [non-zero, zero]", base.deadlines)
			}
		})
	}

	t.Run("tolerates_err_not_supported_and_rejects_real_error", func(t *testing.T) {
		server := &Server{}
		recorder := httptest.NewRecorder()
		tracked, _ := openAITrackedResponseWriter(recorder, true)
		called := false
		if err := server.withBodyReadDeadline(tracked, time.Second, defaultChatBodyReadTimeout, func() {
			called = true
		}); err != nil || !called {
			t.Fatalf("ResponseRecorder ErrNotSupported = %v, called=%v", err, called)
		}

		failing := &deadlineRecordingWriter{setErr: errors.New("broken socket")}
		trackedFailing, _ := openAITrackedResponseWriter(failing, true)
		called = false
		if err := server.withBodyReadDeadline(trackedFailing, time.Second, defaultChatBodyReadTimeout, func() {
			called = true
		}); err == nil || called {
			t.Fatalf("real SetReadDeadline error = %v, called=%v, want error and no read", err, called)
		}
	})
}

func TestSharedSchemaRootRejectionsStopBeforeUpstream(t *testing.T) {
	for _, schema := range []string{
		`{"$defs":{"s":{"type":"string","$defs":{}}},"$ref":"#/$defs/s"}`,
		`{"$defs":{"s":false},"$ref":"#/$defs/s"}`,
		`{"allOf":[{"type":"object"},{"type":"string"}]}`,
	} {
		harness := newReleasedDecoderHarness(t)
		response := serveGateway(harness.server, http.MethodPost, chatCompletionsPath, m2ToolSchemaChatRequest(schema, ""), []string{"Bearer " + controlTestKey})
		assertGatewayResponse(t, response, http.StatusBadRequest, schemaRejectionBody(codeInvalidRequest, 0, "lookup", "schema_root_not_object"))
		if harness.resolver.callCount() != 0 || harness.execution.calls != 0 || harness.executor.calls != 0 || harness.upstream.calls != 0 {
			t.Fatal("root rejection reached downstream")
		}
	}
}

func encodeOpenAIError(code string) []byte {
	return encodeOpenAIErrorSpec(openAIErrorSpecForCode(code))
}

type panickingCompatibilityServerDep struct {
	*foundationHostModelResolver
	panicValue any
}

func (dep *panickingCompatibilityServerDep) CompatibilityDiagnostics() (uint64, string) {
	panic(dep.panicValue)
}

type failingAcceptListener struct {
	mu     sync.Mutex
	addr   net.Addr
	closed bool
	err    error
}

func (l *failingAcceptListener) Accept() (net.Conn, error) { return nil, l.err }
func (l *failingAcceptListener) Close() error {
	l.mu.Lock()
	l.closed = true
	l.mu.Unlock()
	return nil
}
func (l *failingAcceptListener) isClosed() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.closed
}
func (l *failingAcceptListener) Addr() net.Addr { return l.addr }

func TestHTTPBoundaryRecoveryLogsSafelyWithoutLeakingSecrets(t *testing.T) {
	sentinels := []string{
		"SENTINEL_ACCESS_TOKEN",
		"SENTINEL_PLATFORM_KEY",
		"SENTINEL_API_KEY",
		"sentinel-user@example.invalid",
		"/Users/sentinel/private/state.json",
		"SENTINEL_PROVIDER_BODY",
		"SENTINEL_PANIC_ERROR_SECRET",
	}
	secretErr := errors.New(strings.Join(sentinels, " "))

	assertSingleSafeLog := func(t *testing.T, output string, wantSubstrings ...string) {
		t.Helper()
		lines := strings.Split(strings.TrimSpace(output), "\n")
		if len(lines) != 1 || lines[0] == "" {
			t.Fatalf("expected 1 log line, got %d: %q", len(lines), output)
		}
		line := lines[0]
		for _, want := range wantSubstrings {
			if !strings.Contains(line, want) {
				t.Fatalf("log line missing %q: %s", want, line)
			}
		}
		for _, secret := range sentinels {
			if strings.Contains(line, secret) {
				t.Fatalf("log line leaked sentinel %q: %s", secret, line)
			}
		}
	}

	t.Run("healthz panic returns 500 runtime_unavailable and safe log", func(t *testing.T) {
		var buf bytes.Buffer
		server, err := NewServer(
			&controlKeyProvider{key: []byte(controlTestKey)},
			&foundationAccountAccessor{},
			&foundationAccountActivator{},
			&panickingCompatibilityServerDep{
				foundationHostModelResolver: &foundationHostModelResolver{},
				panicValue:                  secretErr,
			},
			&foundationModelListResolver{},
			&foundationChatExecution{},
			func(string, string) (net.Listener, error) { return nil, errors.New("unused") },
		)
		if err != nil {
			t.Fatal(err)
		}
		if err := server.SetLogger(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn}))); err != nil {
			t.Fatal(err)
		}
		response := httptest.NewRecorder()
		server.httpServer.Handler.ServeHTTP(response, gatewayHTTPRequest(http.MethodGet, "http://"+Address+"/healthz", nil))
		if response.Code != http.StatusInternalServerError || response.Body.String() != "{\"error\":\"runtime_unavailable\"}\n" {
			t.Fatalf("/healthz panic response = status:%d body:%q", response.Code, response.Body.String())
		}
		for _, secret := range sentinels {
			if strings.Contains(response.Body.String(), secret) {
				t.Fatalf("/healthz panic body leaked sentinel %q", secret)
			}
		}
		assertSingleSafeLog(
			t,
			buf.String(),
			"level=ERROR",
			"msg=http_handler_panic",
			"method=GET",
			"route=/healthz",
			"response_committed=false",
			"error_code=runtime_unavailable",
		)
	})

	t.Run("internal control panic with secret path segment and crafted method is closed", func(t *testing.T) {
		var buf bytes.Buffer
		server, err := NewServer(
			&panickingGatewayCredentialProvider{value: secretErr},
			&foundationAccountAccessor{},
			&foundationAccountActivator{},
			&foundationHostModelResolver{},
			&foundationModelListResolver{},
			&foundationChatExecution{},
			func(string, string) (net.Listener, error) { return nil, errors.New("unused") },
		)
		if err != nil {
			t.Fatal(err)
		}
		if err := server.SetLogger(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn}))); err != nil {
			t.Fatal(err)
		}
		req := gatewayHTTPRequest("SENTINEL_METHOD", "http://"+Address+internalPlatformModelSyncPrefix+"SENTINEL_API_KEY", nil)
		req.Header.Set("Authorization", "Bearer "+controlTestKey)
		response := httptest.NewRecorder()
		server.httpServer.Handler.ServeHTTP(response, req)
		if response.Code != http.StatusInternalServerError || response.Body.String() != "{\"error\":\"runtime_unavailable\"}\n" {
			t.Fatalf("internal panic response = status:%d body:%q", response.Code, response.Body.String())
		}
		if strings.Contains(buf.String(), "SENTINEL_METHOD") {
			t.Fatalf("log leaked crafted method: %s", buf.String())
		}
		assertSingleSafeLog(
			t,
			buf.String(),
			"level=ERROR",
			"msg=http_handler_panic",
			"method=OTHER",
			"route=/internal/v1/platform-model-sync/*",
			"response_committed=false",
			"error_code=runtime_unavailable",
		)
	})

	t.Run("openai non-stream and stream panics log safe structured fields", func(t *testing.T) {
		fixture := newChatFixture(t)
		for _, tc := range []struct {
			name        string
			stream      bool
			sendContent bool
			wantCode    string
			wantCommit  string
		}{
			{name: "non-stream pre-event", stream: false, sendContent: false, wantCode: "ambiguous_transport", wantCommit: "false"},
			{name: "non-stream post-event", stream: false, sendContent: true, wantCode: "response_started", wantCommit: "false"},
			{name: "stream post-event", stream: true, sendContent: true, wantCode: "server_error", wantCommit: "true"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var buf bytes.Buffer
				execution := &chatExecutionFake{execute: func(
					_ context.Context,
					_ app.ExecutionRequest,
					_ []accounts.Account,
					_ corerouter.VariantAccessor,
					consumer app.ExecutionEventConsumer,
				) app.ExecutionFailure {
					if tc.sendContent {
						if err := consumer(chatContentEvent(t, "safe")); err != nil {
							t.Fatal(err)
						}
					}
					panic(secretErr)
				}}
				server := chatTestServer(
					t,
					&controlKeyProvider{key: []byte(controlTestKey)},
					&chatResolverFake{resolution: fixture.resolution, found: true},
					execution,
					StatusReady,
				)
				if err := server.SetLogger(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn}))); err != nil {
					t.Fatal(err)
				}
				writer := newRecordingFlusher()
				server.httpServer.Handler.ServeHTTP(writer, authenticatedChatHTTPRequest(t, validChatRequest(tc.stream)))
				streamField := "stream=false"
				if tc.stream {
					streamField = "stream=true"
				}
				assertSingleSafeLog(
					t,
					buf.String(),
					"level=ERROR",
					"msg=http_handler_panic",
					"method=POST",
					"route=/v1/chat/completions",
					streamField,
					"response_committed="+tc.wantCommit,
					"error_code="+tc.wantCode,
				)
			})
		}
	})

	t.Run("SetLogger rejects nil and post-start and listener error logs without secret", func(t *testing.T) {
		var buf bytes.Buffer
		listener := &failingAcceptListener{
			addr: &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 8765},
			err:  secretErr,
		}
		server, err := NewServer(
			&foundationKeyProvider{},
			&foundationAccountAccessor{},
			&foundationAccountActivator{},
			&foundationHostModelResolver{},
			&foundationModelListResolver{},
			&foundationChatExecution{},
			func(network, _ string) (net.Listener, error) {
				if network == "tcp4" {
					return listener, nil
				}
				return nil, errors.New("ipv6 unavailable")
			},
		)
		if err != nil {
			t.Fatal(err)
		}
		if err := server.SetLogger(nil); !errors.Is(err, ErrInvalidServer) {
			t.Fatalf("SetLogger(nil) = %v, want ErrInvalidServer", err)
		}
		if err := server.SetLogger(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn}))); err != nil {
			t.Fatal(err)
		}
		server.started = true
		server.serveDone = make(chan struct{})
		server.serveRemaining = 1
		if err := server.SetLogger(slog.New(slog.DiscardHandler)); !errors.Is(err, ErrInvalidServer) {
			t.Fatalf("post-start SetLogger = %v, want ErrInvalidServer", err)
		}
		server.serve(listener)
		assertSingleSafeLog(
			t,
			buf.String(),
			"level=ERROR",
			"msg=gateway_listener_error",
			"component=gateway_server",
		)
	})

	t.Run("Start releases lifecycleMu and closes IPv4 listener if tcp6 listen panics", func(t *testing.T) {
		ipv4Listener := &failingAcceptListener{
			addr: &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 8765},
			err:  http.ErrServerClosed,
		}
		server, err := NewServer(
			&foundationKeyProvider{},
			&foundationAccountAccessor{},
			&foundationAccountActivator{},
			&foundationHostModelResolver{},
			&foundationModelListResolver{},
			&foundationChatExecution{},
			func(network, _ string) (net.Listener, error) {
				if network == "tcp4" {
					return ipv4Listener, nil
				}
				panic("SENTINEL_LISTEN_PANIC")
			},
		)
		if err != nil {
			t.Fatal(err)
		}
		panicked := false
		func() {
			defer func() {
				if recover() != nil {
					panicked = true
				}
			}()
			_ = server.Start()
		}()
		if !panicked {
			t.Fatal("expected Start panic to propagate")
		}
		if !ipv4Listener.isClosed() {
			t.Fatal("IPv4 listener was not closed on tcp6 listen panic")
		}
		if err := server.MarkReady(); err != nil {
			t.Fatalf("lifecycleMu remained locked after Start panic: %v", err)
		}
	})
}

type gatewayBlockingLogWriter struct {
	started chan struct{}
	once    sync.Once
	release chan struct{}
}

func (w *gatewayBlockingLogWriter) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.started) })
	<-w.release
	return len(p), nil
}

type panicOnWriteResponseWriter struct {
	header     http.Header
	panicValue any
}

func (w *panicOnWriteResponseWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}

func (w *panicOnWriteResponseWriter) WriteHeader(int) {}

func (w *panicOnWriteResponseWriter) Write([]byte) (int, error) {
	panic(w.panicValue)
}

func TestServerErrorLogEmitsOnlyClosedEventWithoutSentinels(t *testing.T) {
	sentinels := []string{
		"SENTINEL_ERRORLOG_TOKEN",
		"SENTINEL_PLATFORM_KEY",
		"sentinel-user@example.invalid",
		"/Users/sentinel/private/state.json",
		"SENTINEL_PROVIDER_BODY",
	}
	var buf bytes.Buffer
	server, err := NewServer(
		&foundationKeyProvider{},
		&foundationAccountAccessor{},
		&foundationAccountActivator{},
		&foundationHostModelResolver{},
		&foundationModelListResolver{},
		&foundationChatExecution{},
		func(string, string) (net.Listener, error) { return nil, errors.New("unused") },
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := server.SetLogger(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn}))); err != nil {
		t.Fatal(err)
	}
	server.httpServer.ErrorLog.Printf("http: panic serving 127.0.0.1: %s", strings.Join(sentinels, " "))

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 1 || lines[0] == "" {
		t.Fatalf("expected 1 log line, got %d: %q", len(lines), buf.String())
	}
	for _, want := range []string{
		"level=ERROR",
		"msg=http_server_error",
		"component=gateway_server",
	} {
		if !strings.Contains(lines[0], want) {
			t.Fatalf("ErrorLog output missing %q: %s", want, lines[0])
		}
	}
	for _, secret := range sentinels {
		if strings.Contains(lines[0], secret) {
			t.Fatalf("ErrorLog output leaked sentinel %q: %s", secret, lines[0])
		}
	}
}

func TestServeRecoveredLogsBeforeSecondFallbackPanic(t *testing.T) {
	var buf bytes.Buffer
	server, err := NewServer(
		&panickingGatewayCredentialProvider{value: errors.New("SENTINEL_FIRST_PANIC")},
		&foundationAccountAccessor{},
		&foundationAccountActivator{},
		&foundationHostModelResolver{},
		&foundationModelListResolver{},
		&foundationChatExecution{},
		func(string, string) (net.Listener, error) { return nil, errors.New("unused") },
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := server.SetLogger(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn}))); err != nil {
		t.Fatal(err)
	}

	req := gatewayHTTPRequest(http.MethodGet, "http://"+Address+modelsPath, nil)
	req.Header.Set("Authorization", "Bearer "+controlTestKey)
	writer := &panicOnWriteResponseWriter{panicValue: "SENTINEL_SECOND_FALLBACK_PANIC"}

	secondPanicked := false
	func() {
		defer func() {
			if recover() != nil {
				secondPanicked = true
			}
		}()
		server.httpServer.Handler.ServeHTTP(writer, req)
	}()
	if !secondPanicked {
		t.Fatal("expected second fallback write panic to propagate")
	}
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 1 {
		t.Fatalf("expected http_handler_panic log before fallback panic, got %d lines: %q", len(lines), buf.String())
	}
	for _, want := range []string{
		"level=ERROR",
		"msg=http_handler_panic",
		"method=GET",
		"route=/v1/models",
		"response_committed=false",
		"error_code=ambiguous_transport",
	} {
		if !strings.Contains(lines[0], want) {
			t.Fatalf("log missing %q: %s", want, lines[0])
		}
	}
	if strings.Contains(lines[0], "SENTINEL") {
		t.Fatalf("log leaked sentinel: %s", lines[0])
	}
}

func TestServerServeBlockedLogWriterDoesNotBlockCloseOrShutdown(t *testing.T) {
	writer := &gatewayBlockingLogWriter{started: make(chan struct{}), release: make(chan struct{})}
	released := false
	releaseWriter := func() {
		if !released {
			released = true
			close(writer.release)
		}
	}
	defer releaseWriter()

	failListener := &failingAcceptListener{
		addr: &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 8765},
		err:  errors.New("SENTINEL_ACCEPT_ERROR"),
	}
	server, err := NewServer(
		&foundationKeyProvider{},
		&foundationAccountAccessor{},
		&foundationAccountActivator{},
		&foundationHostModelResolver{},
		&foundationModelListResolver{},
		&foundationChatExecution{},
		func(network, _ string) (net.Listener, error) {
			if network == "tcp4" {
				return failListener, nil
			}
			return nil, errors.New("ipv6 unavailable")
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := server.SetLogger(slog.New(slog.NewTextHandler(writer, &slog.HandlerOptions{Level: slog.LevelWarn}))); err != nil {
		t.Fatal(err)
	}
	server.started = true
	server.serveDone = make(chan struct{})
	server.serveRemaining = 1

	serveFinished := make(chan struct{})
	go func() {
		defer close(serveFinished)
		server.serve(failListener)
	}()

	// Wait and Shutdown must complete while the log writer is still blocked.
	select {
	case <-server.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("server.Done blocked behind log write")
	}
	if !failListener.isClosed() {
		t.Fatal("listener was not closed before blocked log write")
	}
	shutdownDone := make(chan error, 1)
	go func() {
		shutdownDone <- server.Shutdown(context.Background())
	}()
	select {
	case shutdownErr := <-shutdownDone:
		if shutdownErr == nil {
			t.Fatal("expected serve error from Shutdown")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("server.Shutdown blocked behind log write")
	}
	select {
	case <-writer.started:
	case <-time.After(2 * time.Second):
		t.Fatal("gateway_listener_error log write did not start")
	}
	releaseWriter()
	select {
	case <-serveFinished:
	case <-time.After(2 * time.Second):
		t.Fatal("serve goroutine did not finish after releasing log writer")
	}
}
