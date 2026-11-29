package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/core/models"
	corerouter "github.com/abenzerps/w8ro/internal/core/router"
)

type chatResolverFake struct {
	mu          sync.Mutex
	resolution  HostModelResolution
	disposition app.ModelHostDisposition
	found       bool
	err         error
	calls       int
	hosts       []models.HostModelID
}

func (resolver *chatResolverFake) ResolveHostModel(
	_ context.Context,
	host models.HostModelID,
) (HostModelResolution, app.ModelHostDisposition, error) {
	resolver.mu.Lock()
	defer resolver.mu.Unlock()
	resolver.calls++
	resolver.hosts = append(resolver.hosts, host)
	result := resolver.resolution
	result.AvailableAccounts = append([]accounts.Account(nil), result.AvailableAccounts...)
	disposition := resolver.disposition
	if disposition == app.ModelHostUnknown && resolver.found {
		disposition = app.ModelHostServing
	}
	return result, disposition, resolver.err
}

func (resolver *chatResolverFake) callCount() int {
	resolver.mu.Lock()
	defer resolver.mu.Unlock()
	return resolver.calls
}

type chatExecutionFake struct {
	mu      sync.Mutex
	calls   int
	execute func(
		context.Context,
		app.ExecutionRequest,
		[]accounts.Account,
		corerouter.VariantAccessor,
		app.ExecutionEventConsumer,
	) app.ExecutionFailure
}

func (execution *chatExecutionFake) Execute(
	ctx context.Context,
	request app.ExecutionRequest,
	available []accounts.Account,
	variants corerouter.VariantAccessor,
	consumer app.ExecutionEventConsumer,
) app.ExecutionFailure {
	execution.mu.Lock()
	execution.calls++
	run := execution.execute
	execution.mu.Unlock()
	if run == nil {
		return chatFailure(app.ExecutionFailureAmbiguousTransport)
	}
	return run(ctx, request, available, variants, consumer)
}

func (execution *chatExecutionFake) callCount() int {
	execution.mu.Lock()
	defer execution.mu.Unlock()
	return execution.calls
}

type chatFixture struct {
	account    accounts.Account
	host       models.HostModelID
	identity   app.ExecutionModelIdentity
	variants   corerouter.VariantAccessor
	resolution HostModelResolution
}

func TestChatAuthShortCircuitsBeforeBodyAndDependencies(t *testing.T) {
	fixture := newChatFixture(t)
	keys := &controlKeyProvider{key: []byte(controlTestKey)}
	resolver := &chatResolverFake{resolution: fixture.resolution, found: true}
	execution := &chatExecutionFake{}
	server := chatTestServer(t, keys, resolver, execution, StatusReady)

	tests := []struct {
		name    string
		headers []string
	}{
		{name: "missing"},
		{name: "wrong", headers: []string{"Bearer SENTINEL_WRONG_CHAT_KEY"}},
		{name: "duplicate", headers: []string{"Bearer " + controlTestKey, "Bearer " + controlTestKey}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			body := &trackingBody{reader: strings.NewReader(validChatRequest(false))}
			request := gatewayHTTPRequest(http.MethodPost, "http://"+Address+chatCompletionsPath, nil)
			request.Body = body
			request.ContentLength = int64(len(validChatRequest(false)))
			for _, value := range test.headers {
				request.Header.Add("Authorization", value)
			}
			response := httptest.NewRecorder()
			server.httpServer.Handler.ServeHTTP(response, request)

			assertGatewayResponse(
				t,
				response,
				http.StatusUnauthorized,
				testOpenAIErrorBody(codeGatewayUnauthorized),
			)
			if body.reads != 0 || body.closed {
				t.Fatal("unauthorized chat request reached body handling")
			}
		})
	}
	if resolver.callCount() != 0 || execution.callCount() != 0 {
		t.Fatal("unauthorized chat request reached resolver or execution")
	}
}

func TestChatRequestNormalizesAcceptedMinimumAndNonStreamResponse(t *testing.T) {
	fixture := newChatFixture(t)
	keys := &controlKeyProvider{key: []byte(controlTestKey)}
	resolver := &chatResolverFake{resolution: fixture.resolution, found: true}
	execution := &chatExecutionFake{}
	execution.execute = func(
		ctx context.Context,
		request app.ExecutionRequest,
		available []accounts.Account,
		variants corerouter.VariantAccessor,
		consumer app.ExecutionEventConsumer,
	) app.ExecutionFailure {
		if ctx.Err() != nil || request.Stream() {
			t.Fatal("normalized non-stream request/context mismatch")
		}
		if len(available) != 1 || available[0].ID != fixture.account.ID ||
			variants.HostModelID() != fixture.host {
			t.Fatal("resolver facts were not passed through exactly")
		}
		assertNormalizedFullChatRequest(t, request, fixture)
		for _, event := range []app.ExecutionEvent{
			chatContentEvent(t, "answer"),
			chatToolCallEvent(t, "response-call", "lookup", `{"city":"Istanbul"}`),
			app.NewExecutionUsageEvent(app.NewExecutionUsage(11, 7)),
			chatFinishEvent(t, app.ExecutionFinishToolCalls),
		} {
			if err := consumer(event); err != nil {
				t.Fatalf("consumer error = %v", err)
			}
		}
		return app.NoExecutionFailure()
	}
	server := chatTestServer(t, keys, resolver, execution, StatusReady)

	response := serveGateway(
		server,
		http.MethodPost,
		chatCompletionsPath,
		fullChatRequest(),
		[]string{"Bearer " + controlTestKey},
	)
	assertChatCompletionResponse(
		t,
		response,
		http.StatusOK,
		"{\"object\":\"chat.completion\",\"model\":\"chat-host-model\","+
			"\"choices\":[{\"index\":0,\"message\":{\"role\":\"assistant\",\"content\":\"answer\","+
			"\"tool_calls\":[{\"id\":\"response-call\",\"type\":\"function\","+
			"\"function\":{\"name\":\"lookup\",\"arguments\":\"{\\\"city\\\":\\\"Istanbul\\\"}\"}}]},"+
			"\"finish_reason\":\"tool_calls\"}],"+
			"\"usage\":{\"prompt_tokens\":11,\"completion_tokens\":7,\"total_tokens\":18}}\n",
	)
	if resolver.callCount() != 1 || execution.callCount() != 1 {
		t.Fatal("valid chat did not resolve and execute exactly once")
	}
	for _, count := range server.gatewayObservations.snapshot() {
		if count.Fact == app.ExecutionObservationGatewayRejected {
			t.Fatalf("normal execution produced a gateway rejection observation: %+v", count)
		}
	}
}

func TestChatMaximumTokenAliasesPreserveExactNormalizedValue(t *testing.T) {
	fixture := newChatFixture(t)
	for _, field := range []string{"max_tokens", "max_completion_tokens"} {
		t.Run(field, func(t *testing.T) {
			resolver := &chatResolverFake{resolution: fixture.resolution, found: true}
			execution := &chatExecutionFake{execute: func(
				_ context.Context,
				request app.ExecutionRequest,
				_ []accounts.Account,
				_ corerouter.VariantAccessor,
				consumer app.ExecutionEventConsumer,
			) app.ExecutionFailure {
				maximum, present := request.Generation().MaxOutputTokens()
				if !present || maximum != 257 {
					t.Fatalf("maximum output tokens = (%d, %v), want (257, true)", maximum, present)
				}
				if err := consumer(chatContentEvent(t, "ok")); err != nil {
					t.Fatal(err)
				}
				if err := consumer(chatFinishEvent(t, app.ExecutionFinishStop)); err != nil {
					t.Fatal(err)
				}
				return app.NoExecutionFailure()
			}}
			server := chatTestServer(
				t,
				&controlKeyProvider{key: []byte(controlTestKey)},
				resolver,
				execution,
				StatusReady,
			)
			body := `{"model":"chat-host-model","messages":[{"role":"user","content":"x"}],"` +
				field + `":257}`
			response := serveGateway(
				server,
				http.MethodPost,
				chatCompletionsPath,
				body,
				[]string{"Bearer " + controlTestKey},
			)
			assertChatCompletionResponse(t, response, http.StatusOK, successfulChatBody("ok"))
			if resolver.callCount() != 1 || execution.callCount() != 1 {
				t.Fatalf(
					"resolver/execution calls = %d/%d, want 1/1",
					resolver.callCount(),
					execution.callCount(),
				)
			}
		})
	}
}

func TestChatContentFilterFinishReasonPassesThrough(t *testing.T) {
	fixture := newChatFixture(t)
	keys := &controlKeyProvider{key: []byte(controlTestKey)}
	resolver := &chatResolverFake{resolution: fixture.resolution, found: true}
	execution := &chatExecutionFake{execute: func(
		_ context.Context,
		_ app.ExecutionRequest,
		_ []accounts.Account,
		_ corerouter.VariantAccessor,
		consumer app.ExecutionEventConsumer,
	) app.ExecutionFailure {
		for _, event := range []app.ExecutionEvent{
			chatContentEvent(t, "filtered"),
			chatFinishEvent(t, app.ExecutionFinishContentFilter),
		} {
			if err := consumer(event); err != nil {
				t.Fatalf("consumer error = %v", err)
			}
		}
		return app.NoExecutionFailure()
	}}
	server := chatTestServer(t, keys, resolver, execution, StatusReady)

	response := serveGateway(
		server,
		http.MethodPost,
		chatCompletionsPath,
		fullChatRequest(),
		[]string{"Bearer " + controlTestKey},
	)
	assertChatCompletionResponse(
		t,
		response,
		http.StatusOK,
		"{\"object\":\"chat.completion\",\"model\":\"chat-host-model\","+
			"\"choices\":[{\"index\":0,\"message\":{\"role\":\"assistant\",\"content\":\"filtered\"},"+
			"\"finish_reason\":\"content_filter\"}]}\n",
	)
}

func TestChatToolHistoryReachesExecutionWithoutAccountConstraint(t *testing.T) {
	fixture := newChatFixture(t)
	for _, stream := range []bool{false, true} {
		for _, callID := range []string{"missing-call", "expired-call", "client-generated-call"} {
			t.Run(fmt.Sprintf("%s/stream=%v", callID, stream), func(t *testing.T) {
				resolver := &chatResolverFake{resolution: fixture.resolution, found: true}
				execution := &chatExecutionFake{execute: func(_ context.Context, request app.ExecutionRequest, _ []accounts.Account, _ corerouter.VariantAccessor, consume app.ExecutionEventConsumer) app.ExecutionFailure {
					if _, present := request.ExactAccountConstraint(); present {
						t.Fatal("gateway pinned source account")
					}
					if err := consume(chatContentEvent(t, "continued")); err != nil {
						t.Fatal(err)
					}
					if err := consume(chatFinishEvent(t, app.ExecutionFinishStop)); err != nil {
						t.Fatal(err)
					}
					return app.NoExecutionFailure()
				}}
				server := chatTestServer(t, &controlKeyProvider{key: []byte(controlTestKey)}, resolver, execution, StatusReady)
				body := strings.Replace(pendingToolResultRequest(callID), `"stream":false`, fmt.Sprintf(`"stream":%v`, stream), 1)
				response := serveGateway(server, http.MethodPost, chatCompletionsPath, body, []string{"Bearer " + controlTestKey})
				if response.Code != http.StatusOK || resolver.callCount() != 1 || execution.callCount() != 1 || !strings.Contains(response.Body.String(), "continued") {
					t.Fatalf("continuation = %d/%s", response.Code, response.Body.String())
				}
				if counts := server.gatewayObservations.snapshot(); len(counts) != 0 {
					t.Fatalf("unexpected rejection: %+v", counts)
				}
			})
		}
	}
}

func TestChatCompletedToolHistoryDoesNotPinNewPrompt(t *testing.T) {
	fixture := newChatFixture(t)
	resolver := &chatResolverFake{resolution: fixture.resolution, found: true}
	execution := &chatExecutionFake{execute: func(
		_ context.Context,
		request app.ExecutionRequest,
		_ []accounts.Account,
		_ corerouter.VariantAccessor,
		consumer app.ExecutionEventConsumer,
	) app.ExecutionFailure {
		if exact, present := request.ExactAccountConstraint(); present ||
			exact != (accounts.AccountID{}) {
			t.Fatal("completed tool history pinned an exact account")
		}
		if err := consumer(chatContentEvent(t, "independent")); err != nil {
			return chatFailure(app.ExecutionFailureResponseStarted)
		}
		if err := consumer(chatFinishEvent(t, app.ExecutionFinishStop)); err != nil {
			return chatFailure(app.ExecutionFailureResponseStarted)
		}
		return app.NoExecutionFailure()
	}}
	server := chatTestServer(
		t,
		&controlKeyProvider{key: []byte(controlTestKey)},
		resolver,
		execution,
		StatusReady,
	)
	response := serveGateway(
		server,
		http.MethodPost,
		chatCompletionsPath,
		fullChatRequest(),
		[]string{"Bearer " + controlTestKey},
	)
	if response.Code != http.StatusOK || resolver.callCount() != 1 ||
		execution.callCount() != 1 {
		t.Fatalf("completed history = %d/%q", response.Code, response.Body.String())
	}
}

// TestChatAssistantEmptyContentWithToolCallsNormalizesToToolCallOnly pins
// the general empty-content rule: an assistant turn with content:"" and
// tool_calls normalizes to the tool calls only. The request body below is a
// source-derived, secret-free fixture kept as input evidence, not a captured
// live request.
//
// The request ends on the tool result, with no gateway cache or account lock.
func TestChatAssistantEmptyContentWithToolCallsNormalizesToToolCallOnly(t *testing.T) {
	fixture := newChatFixture(t)
	resolver := &chatResolverFake{resolution: fixture.resolution, found: true}
	var observed app.ExecutionRequest
	execution := &chatExecutionFake{execute: func(
		_ context.Context,
		request app.ExecutionRequest,
		_ []accounts.Account,
		_ corerouter.VariantAccessor,
		consumer app.ExecutionEventConsumer,
	) app.ExecutionFailure {
		observed = request
		exact, present := request.ExactAccountConstraint()
		if present || exact != (accounts.AccountID{}) {
			t.Fatal("gateway imposed an exact account")
		}
		if err := consumer(chatContentEvent(t, "done")); err != nil {
			return chatFailure(app.ExecutionFailureResponseStarted)
		}
		if err := consumer(chatFinishEvent(t, app.ExecutionFinishStop)); err != nil {
			return chatFailure(app.ExecutionFailureResponseStarted)
		}
		return app.NoExecutionFailure()
	}}
	server := chatTestServer(
		t,
		&controlKeyProvider{key: []byte(controlTestKey)},
		resolver,
		execution,
		StatusReady,
	)
	response := serveGateway(
		server,
		http.MethodPost,
		chatCompletionsPath,
		chatRequestWithEmptyAssistantContent("empty-content-call"),
		[]string{"Bearer " + controlTestKey},
	)
	if response.Code != http.StatusOK || resolver.callCount() != 1 || execution.callCount() != 1 {
		t.Fatalf("empty assistant content with tool_calls = %d/%q", response.Code, response.Body.String())
	}
	messages := observed.Messages()
	if len(messages) != 3 ||
		messages[0].Role() != app.ExecutionRoleUser ||
		messages[1].Role() != app.ExecutionRoleAssistant ||
		messages[2].Role() != app.ExecutionRoleTool {
		t.Fatalf("unexpected normalized message shape: %#v", messages)
	}
	contents := messages[1].Content()
	if len(contents) != 1 {
		t.Fatalf("assistant content count = %d, want 1 (tool call only, no text)", len(contents))
	}
	if _, isText := contents[0].Text(); isText {
		t.Fatal("empty content produced a text content entry")
	}
	call, isCall := contents[0].ToolCall()
	if !isCall || call.ID() != "empty-content-call" || call.Name().String() != "lookup" ||
		string(call.Arguments().JSON()) != `{"city":"Istanbul"}` {
		t.Fatal("tool call identity/name/arguments were not preserved exactly")
	}
	result, isResult := messages[2].Content()[0].ToolResult()
	if !isResult || result.CallID() != "empty-content-call" || result.Name().String() != "lookup" ||
		result.Content() != "sunny" {
		t.Fatal("tool result did not bind to the exact preceding tool call")
	}
}

// TestChatAssistantWhitespaceContentWithToolCallsPreservesTextAndToolCallSeparately
// is the whitespace negative control for the general empty-text rule: only the
// exact empty string is dropped. A single space is a non-empty string and
// must be accepted and normalized as its own ordered text content entry,
// separate from and before the tool call — pinning that the fix cannot
// silently generalize into a TrimSpace-based tolerance for whitespace-only
// content.
func TestChatAssistantWhitespaceContentWithToolCallsPreservesTextAndToolCallSeparately(t *testing.T) {
	fixture := newChatFixture(t)
	resolver := &chatResolverFake{resolution: fixture.resolution, found: true}
	var observed app.ExecutionRequest
	execution := &chatExecutionFake{execute: func(
		_ context.Context,
		request app.ExecutionRequest,
		_ []accounts.Account,
		_ corerouter.VariantAccessor,
		consumer app.ExecutionEventConsumer,
	) app.ExecutionFailure {
		observed = request
		if err := consumer(chatContentEvent(t, "done")); err != nil {
			return chatFailure(app.ExecutionFailureResponseStarted)
		}
		if err := consumer(chatFinishEvent(t, app.ExecutionFinishStop)); err != nil {
			return chatFailure(app.ExecutionFailureResponseStarted)
		}
		return app.NoExecutionFailure()
	}}
	server := chatTestServer(
		t,
		&controlKeyProvider{key: []byte(controlTestKey)},
		resolver,
		execution,
		StatusReady,
	)
	body := `{"model":"chat-host-model","messages":[` +
		`{"role":"user","content":"question"},` +
		`{"role":"assistant","content":" ","tool_calls":[{"id":"whitespace-call",` +
		`"type":"function","function":{"name":"lookup","arguments":"{\"city\":\"Istanbul\"}"}}]},` +
		`{"role":"tool","tool_call_id":"whitespace-call","content":"sunny"},` +
		`{"role":"user","content":"thanks"}],` +
		`"tools":[{"type":"function","function":{"name":"lookup",` +
		`"parameters":{"type":"object","properties":{"city":{"type":"string"}},` +
		`"required":["city"]}}}],"stream":false}`
	response := serveGateway(
		server,
		http.MethodPost,
		chatCompletionsPath,
		body,
		[]string{"Bearer " + controlTestKey},
	)
	if response.Code != http.StatusOK || resolver.callCount() != 1 || execution.callCount() != 1 {
		t.Fatalf("whitespace assistant content with tool_calls = %d/%q", response.Code, response.Body.String())
	}
	messages := observed.Messages()
	if len(messages) != 4 || messages[1].Role() != app.ExecutionRoleAssistant {
		t.Fatal("unexpected normalized message shape")
	}
	contents := messages[1].Content()
	if len(contents) != 2 {
		t.Fatalf("assistant content count = %d, want 2 (whitespace text, then tool call)", len(contents))
	}
	text, isText := contents[0].Text()
	if !isText || text != " " {
		t.Fatalf("assistant content[0] = (%q, %v), want (\" \", true)", text, isText)
	}
	call, isCall := contents[1].ToolCall()
	if !isCall || call.ID() != "whitespace-call" || call.Name().String() != "lookup" ||
		string(call.Arguments().JSON()) != `{"city":"Istanbul"}` {
		t.Fatal("tool call identity/name/arguments were not preserved exactly")
	}
}

func TestChatToolCallsBeyondFormerCapacityArePublished(t *testing.T) {
	fixture := newChatFixture(t)
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%v", stream), func(t *testing.T) {
			execution := &chatExecutionFake{execute: func(_ context.Context, _ app.ExecutionRequest, _ []accounts.Account, _ corerouter.VariantAccessor, consume app.ExecutionEventConsumer) app.ExecutionFailure {
				for index := range 2050 {
					if err := consume(chatToolCallEvent(t, fmt.Sprintf("capacity-call-%04d", index), "lookup", `{}`)); err != nil {
						t.Fatal(err)
					}
				}
				if err := consume(chatFinishEvent(t, app.ExecutionFinishToolCalls)); err != nil {
					t.Fatal(err)
				}
				return app.NoExecutionFailure()
			}}
			server := chatTestServer(t, &controlKeyProvider{key: []byte(controlTestKey)}, &chatResolverFake{resolution: fixture.resolution, found: true}, execution, StatusReady)
			response := serveGateway(server, http.MethodPost, chatCompletionsPath, validChatRequest(stream), []string{"Bearer " + controlTestKey})
			if response.Code != http.StatusOK || strings.Count(response.Body.String(), `"id":"capacity-call-`) != 2050 {
				t.Fatalf("publication status=%d", response.Code)
			}
		})
	}
}

func TestChatStrictRequestBoundsAndRejections(t *testing.T) {
	fixture := newChatFixture(t)
	valid := validChatRequest(false)
	exactLimit := valid + strings.Repeat(" ", int(maxChatRequestBytes)-len(valid))
	oversize := exactLimit + " "
	tests := []struct {
		name       string
		method     string
		body       string
		contentLen int64
		wantStatus int
		wantAllow  string
		wantCalls  int
	}{
		{name: "exact limit", method: http.MethodPost, body: exactLimit, wantStatus: http.StatusOK, wantCalls: 1},
		{name: "limit plus one", method: http.MethodPost, body: oversize, wantStatus: http.StatusRequestEntityTooLarge},
		{name: "declared oversize", method: http.MethodPost, body: valid, contentLen: maxChatRequestBytes + 1, wantStatus: http.StatusRequestEntityTooLarge},
		{name: "empty", method: http.MethodPost, wantStatus: http.StatusBadRequest},
		{name: "ignored root field", method: http.MethodPost, body: strings.TrimSuffix(valid, "}") + `,"seed":1}`, wantStatus: http.StatusOK, wantCalls: 1},
		{name: "duplicate root", method: http.MethodPost, body: `{"model":"chat-host-model","model":"other","messages":[{"role":"user","content":"hello"}]}`, wantStatus: http.StatusBadRequest},
		{name: "duplicate nested", method: http.MethodPost, body: `{"model":"chat-host-model","messages":[{"role":"user","role":"assistant","content":"hello"}]}`, wantStatus: http.StatusBadRequest},
		{name: "trailing", method: http.MethodPost, body: valid + `{}`, wantStatus: http.StatusBadRequest},
		{name: "null tools", method: http.MethodPost, body: strings.TrimSuffix(valid, "}") + `,"tools":null}`, wantStatus: http.StatusOK, wantCalls: 1},
		{name: "ignored message field", method: http.MethodPost, body: `{"model":"chat-host-model","messages":[{"role":"user","content":"hello","name":"x"}]}`, wantStatus: http.StatusOK, wantCalls: 1},
		{name: "orphan tool result", method: http.MethodPost, body: `{"model":"chat-host-model","messages":[{"role":"tool","tool_call_id":"missing","content":"x"}]}`, wantStatus: http.StatusBadRequest},
		{name: "invalid generation", method: http.MethodPost, body: strings.TrimSuffix(valid, "}") + `,"top_p":2}`, wantStatus: http.StatusBadRequest},
		{name: "unpaired high surrogate", method: http.MethodPost, body: `{"model":"chat-host-model","messages":[{"role":"user","content":"\ud800"}]}`, wantStatus: http.StatusBadRequest},
		{name: "unpaired low surrogate", method: http.MethodPost, body: `{"model":"chat-host-model","messages":[{"role":"user","content":"\udc00"}]}`, wantStatus: http.StatusBadRequest},
		{name: "paired surrogate", method: http.MethodPost, body: `{"model":"chat-host-model","messages":[{"role":"user","content":"\ud83d\ude00"}]}`, wantStatus: http.StatusOK, wantCalls: 1},
		{name: "non-POST", method: http.MethodPut, body: valid, wantStatus: http.StatusMethodNotAllowed, wantAllow: http.MethodPost},
		// Empty assistant content ("") is only treated as absent text when the
		// same assistant message carries valid tool_calls; every other
		// rejection case below still applies.
		{name: "assistant empty content without tool_calls", method: http.MethodPost, body: `{"model":"chat-host-model","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":""}]}`, wantStatus: http.StatusOK, wantCalls: 1},
		{name: "assistant empty content with empty tool_calls array", method: http.MethodPost, body: `{"model":"chat-host-model","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"","tool_calls":[]}]}`, wantStatus: http.StatusBadRequest},
		{name: "assistant empty content with malformed tool_calls", method: http.MethodPost, body: `{"model":"chat-host-model","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"","tool_calls":[{"id":"x","type":"function"}]}]}`, wantStatus: http.StatusBadRequest},
		{name: "system empty content dropped", method: http.MethodPost, body: `{"model":"chat-host-model","messages":[{"role":"system","content":""},{"role":"user","content":"hi"}]}`, wantStatus: http.StatusOK, wantCalls: 1},
		{name: "only user empty content", method: http.MethodPost, body: `{"model":"chat-host-model","messages":[{"role":"user","content":""}]}`, wantStatus: http.StatusBadRequest},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			keys := &controlKeyProvider{key: []byte(controlTestKey)}
			resolver := &chatResolverFake{resolution: fixture.resolution, found: true}
			execution := successfulChatExecution(t, "ok")
			server := chatTestServer(t, keys, resolver, execution, StatusReady)
			request := gatewayHTTPRequest(
				test.method,
				"http://"+Address+chatCompletionsPath,
				strings.NewReader(test.body),
			)
			if test.contentLen != 0 {
				request.ContentLength = test.contentLen
			}
			request.Header.Set("Authorization", "Bearer "+controlTestKey)
			response := httptest.NewRecorder()
			server.httpServer.Handler.ServeHTTP(response, request)

			if response.Code != test.wantStatus {
				t.Fatalf("status = %d, want %d; body = %q", response.Code, test.wantStatus, response.Body)
			}
			if got := response.Header().Get("Allow"); got != test.wantAllow {
				t.Fatalf("Allow = %q, want %q", got, test.wantAllow)
			}
			if resolver.callCount() != test.wantCalls || execution.callCount() != test.wantCalls {
				t.Fatalf(
					"resolver/execution calls = %d/%d, want %d/%d",
					resolver.callCount(),
					execution.callCount(),
					test.wantCalls,
					test.wantCalls,
				)
			}
		})
	}

	t.Run("invalid raw UTF-8", func(t *testing.T) {
		keys := &controlKeyProvider{key: []byte(controlTestKey)}
		resolver := &chatResolverFake{resolution: fixture.resolution, found: true}
		execution := successfulChatExecution(t, "ok")
		server := chatTestServer(t, keys, resolver, execution, StatusReady)
		body := append(
			[]byte(`{"model":"chat-host-model","messages":[{"role":"user","content":"`),
			0xff,
		)
		body = append(body, []byte(`"}]}`)...)
		request := gatewayHTTPRequest(
			http.MethodPost,
			"http://"+Address+chatCompletionsPath,
			bytes.NewReader(body),
		)
		request.Header.Set("Authorization", "Bearer "+controlTestKey)
		response := httptest.NewRecorder()
		server.httpServer.Handler.ServeHTTP(response, request)
		assertGatewayResponse(
			t,
			response,
			http.StatusBadRequest,
			testOpenAIErrorBody(codeInvalidRequest),
		)
		if resolver.callCount() != 0 || execution.callCount() != 0 {
			t.Fatal("invalid UTF-8 reached resolver or execution")
		}
	})
}

func TestChatResolverLifecycleAndSafeFailures(t *testing.T) {
	fixture := newChatFixture(t)
	tests := []struct {
		name        string
		status      Status
		resolution  HostModelResolution
		found       bool
		disposition app.ModelHostDisposition
		resolveErr  error
		wantStatus  int
		wantBody    string
		wantExec    int
	}{
		{
			name: "starting", status: StatusStarting, resolution: fixture.resolution, found: true,
			wantStatus: http.StatusServiceUnavailable, wantBody: testOpenAIErrorBody(codeRuntimeUnavailable),
		},
		{
			name: "stopping", status: StatusStopping, resolution: fixture.resolution, found: true,
			wantStatus: http.StatusServiceUnavailable, wantBody: testOpenAIErrorBody(codeRuntimeUnavailable),
		},
		{
			name: "missing", status: StatusReady, resolution: fixture.resolution,
			wantStatus: http.StatusNotFound, wantBody: testOpenAIErrorBody(codeUnsupportedModel),
		},
		{
			name: "refresh required", status: StatusReady, resolution: fixture.resolution,
			disposition: app.ModelHostRefreshRequired,
			wantStatus:  http.StatusServiceUnavailable,
			wantBody:    testOpenAIErrorBody(codeModelCatalogRefreshRequired),
		},
		{
			name: "identity conflict", status: StatusReady, resolution: fixture.resolution,
			disposition: app.ModelHostIdentityConflict,
			wantStatus:  http.StatusServiceUnavailable,
			wantBody:    testOpenAIErrorBody(codeModelCatalogIdentityConflict),
		},
		{
			name: "resolver error", status: StatusReady, resolution: fixture.resolution, found: true,
			resolveErr: errors.New("SENTINEL_RESOLVER_DETAIL"),
			wantStatus: http.StatusServiceUnavailable, wantBody: testOpenAIErrorBody(codeRuntimeUnavailable),
		},
		{
			name: "invalid resolution", status: StatusReady, found: true,
			resolution: HostModelResolution{},
			wantStatus: http.StatusServiceUnavailable, wantBody: testOpenAIErrorBody(codeRuntimeUnavailable),
		},
		{
			name: "ready", status: StatusReady, resolution: fixture.resolution, found: true,
			wantStatus: http.StatusOK, wantBody: successfulChatBody("ok"), wantExec: 1,
		},
		{
			name: "degraded", status: StatusDegraded, resolution: fixture.resolution, found: true,
			wantStatus: http.StatusOK, wantBody: successfulChatBody("ok"), wantExec: 1,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			keys := &controlKeyProvider{key: []byte(controlTestKey)}
			resolver := &chatResolverFake{
				resolution:  test.resolution,
				found:       test.found,
				disposition: test.disposition,
				err:         test.resolveErr,
			}
			execution := successfulChatExecution(t, "ok")
			server := chatTestServer(t, keys, resolver, execution, test.status)
			response := serveGateway(
				server,
				http.MethodPost,
				chatCompletionsPath,
				validChatRequest(false),
				[]string{"Bearer " + controlTestKey},
			)
			if test.wantStatus == http.StatusOK {
				assertChatCompletionResponse(t, response, test.wantStatus, test.wantBody)
			} else {
				assertGatewayResponse(t, response, test.wantStatus, test.wantBody)
			}
			if strings.Contains(response.Body.String(), "SENTINEL") {
				t.Fatal("chat response leaked resolver detail")
			}
			if test.disposition == app.ModelHostIdentityConflict {
				public := response.Body.String() + fmt.Sprint(response.Header())
				for _, forbidden := range []string{
					"chat-host-model",
					"chat-provider-model",
					"chat-upstream-model",
					"chat-account",
				} {
					if strings.Contains(public, forbidden) {
						t.Fatalf("identity conflict response leaked %q: %q", forbidden, public)
					}
				}
			}
			if execution.callCount() != test.wantExec {
				t.Fatalf("execution calls = %d, want %d", execution.callCount(), test.wantExec)
			}
		})
	}
}

func TestChatTypedFailureMappingIsStableAndSecretFree(t *testing.T) {
	fixture := newChatFixture(t)
	tests := []struct {
		fact     app.ExecutionFailureFact
		status   int
		wantCode string
	}{
		{app.ExecutionFailureRateLimited, http.StatusTooManyRequests, codeRateLimited},
		{app.ExecutionFailureUpstreamRefused, http.StatusBadRequest, codeUpstreamRefused},
		{app.ExecutionFailureDefinitiveAuthRejection, http.StatusBadGateway, codeDefinitiveAuthRejection},
		{app.ExecutionFailureDefinitivePreExecutionUnavailable, http.StatusServiceUnavailable, codeDefinitivePreExecutionUnavailable},
		{app.ExecutionFailurePermissionDenied, http.StatusForbidden, codePermissionDenied},
		{app.ExecutionFailureInvalidRequest, http.StatusBadRequest, codeUpstreamInvalidRequest},
		{app.ExecutionFailureUnsupportedModel, http.StatusNotFound, codeUpstreamUnsupportedModel},
		{app.ExecutionFailureAmbiguousTransport, http.StatusBadGateway, codeAmbiguousTransport},
		{app.ExecutionFailureResponseStarted, http.StatusBadGateway, codeResponseStarted},
		{app.ExecutionFailureCancellation, http.StatusRequestTimeout, codeCancellation},
	}
	for _, test := range tests {
		t.Run(string(test.fact), func(t *testing.T) {
			execution := &chatExecutionFake{
				execute: func(
					context.Context,
					app.ExecutionRequest,
					[]accounts.Account,
					corerouter.VariantAccessor,
					app.ExecutionEventConsumer,
				) app.ExecutionFailure {
					return chatFailure(test.fact)
				},
			}
			server := chatTestServer(
				t,
				&controlKeyProvider{key: []byte(controlTestKey)},
				&chatResolverFake{resolution: fixture.resolution, found: true},
				execution,
				StatusReady,
			)
			response := serveGateway(
				server,
				http.MethodPost,
				chatCompletionsPath,
				validChatRequest(false),
				[]string{"Bearer " + controlTestKey},
			)
			assertGatewayResponse(
				t,
				response,
				test.status,
				testOpenAIErrorBody(test.wantCode),
			)
		})
	}

	t.Run("post-event fact is response_started", func(t *testing.T) {
		execution := &chatExecutionFake{
			execute: func(
				_ context.Context,
				_ app.ExecutionRequest,
				_ []accounts.Account,
				_ corerouter.VariantAccessor,
				consumer app.ExecutionEventConsumer,
			) app.ExecutionFailure {
				if err := consumer(chatContentEvent(t, "internal-only")); err != nil {
					t.Fatal(err)
				}
				return chatFailure(app.ExecutionFailureRateLimited)
			},
		}
		server := chatTestServer(
			t,
			&controlKeyProvider{key: []byte(controlTestKey)},
			&chatResolverFake{resolution: fixture.resolution, found: true},
			execution,
			StatusReady,
		)
		response := serveGateway(
			server,
			http.MethodPost,
			chatCompletionsPath,
			validChatRequest(false),
			[]string{"Bearer " + controlTestKey},
		)
		assertGatewayResponse(
			t,
			response,
			http.StatusBadGateway,
			testOpenAIErrorBody(codeResponseStarted),
		)
		if strings.Contains(response.Body.String(), "internal-only") {
			t.Fatal("non-stream failure leaked collected partial content")
		}
	})
}

func TestChatNonStreamCollectorBounds(t *testing.T) {
	collector := &chatCollector{}
	if err := collector.consume(chatContentEvent(t, strings.Repeat("x", maxChatResponseBytes))); err != nil {
		t.Fatalf("exact collector limit error = %v", err)
	}
	if collector.size != maxChatResponseBytes {
		t.Fatalf("collector size = %d, want %d", collector.size, maxChatResponseBytes)
	}

	collector = &chatCollector{}
	if err := collector.consume(chatContentEvent(t, strings.Repeat("x", maxChatResponseBytes+1))); !errors.Is(err, errChatResponseTooLarge) {
		t.Fatalf("collector oversize error = %v, want errChatResponseTooLarge", err)
	}
	if len(collector.content) != 0 {
		t.Fatal("oversize collector retained response content")
	}
}

func TestChatRejectsUsageTotalOverflow(t *testing.T) {
	fixture := newChatFixture(t)
	for _, test := range []struct {
		name string
		body string
	}{
		{"non-stream", validChatRequest(false)},
		{"stream with usage", streamChatRequestWithUsage(true)},
		{"stream without usage", validChatRequest(true)},
	} {
		t.Run(test.name, func(t *testing.T) {
			execution := &chatExecutionFake{execute: func(
				_ context.Context,
				_ app.ExecutionRequest,
				_ []accounts.Account,
				_ corerouter.VariantAccessor,
				consumer app.ExecutionEventConsumer,
			) app.ExecutionFailure {
				usage := app.NewExecutionUsage(math.MaxUint64, 1)
				if err := consumer(app.NewExecutionUsageEvent(usage)); err == nil || err.Error() != codeInvalidRequest {
					t.Errorf("overflow usage consumer error = %v, want %s", err, codeInvalidRequest)
				}
				return app.ExecutionFailure{}
			}}
			server := chatTestServer(
				t,
				&controlKeyProvider{key: []byte(controlTestKey)},
				&chatResolverFake{resolution: fixture.resolution, found: true},
				execution,
				StatusReady,
			)
			response := serveGateway(server, http.MethodPost, chatCompletionsPath, test.body, []string{"Bearer " + controlTestKey})
			assertGatewayResponse(t, response, http.StatusBadGateway, testOpenAIErrorBody(codeResponseStarted))
			if execution.callCount() != 1 {
				t.Fatal("overflow fixture did not execute exactly once")
			}
		})
	}
}

func TestChatSSEOrderedFramesFirstWriteAndCompletion(t *testing.T) {
	fixture := newChatFixture(t)
	writer := newRecordingFlusher()
	execution := &chatExecutionFake{}
	execution.execute = func(
		_ context.Context,
		_ app.ExecutionRequest,
		_ []accounts.Account,
		_ corerouter.VariantAccessor,
		consumer app.ExecutionEventConsumer,
	) app.ExecutionFailure {
		if writer.writeCount() != 0 || writer.statusCode() != 0 {
			t.Fatal("stream wrote headers/body before first normalized event")
		}
		for _, event := range []app.ExecutionEvent{
			chatContentEvent(t, "hello"),
			chatToolCallEvent(t, "call-1", "lookup", `{"q":"x"}`),
			app.NewExecutionUsageEvent(app.NewExecutionUsage(3, 2)),
			app.NewExecutionUsageEvent(app.NewExecutionUsage(5, 4)),
			chatFinishEvent(t, app.ExecutionFinishStop),
		} {
			if err := consumer(event); err != nil {
				t.Fatalf("consumer error = %v", err)
			}
		}
		return app.NoExecutionFailure()
	}
	server := chatTestServer(
		t,
		&controlKeyProvider{key: []byte(controlTestKey)},
		&chatResolverFake{resolution: fixture.resolution, found: true},
		execution,
		StatusReady,
	)
	request := authenticatedChatHTTPRequest(t, streamChatRequestWithUsage(true))
	server.httpServer.Handler.ServeHTTP(writer, request)

	if writer.statusCode() != http.StatusOK {
		t.Fatalf("stream status = %d, want 200", writer.statusCode())
	}
	if writer.Header().Get("Content-Type") != "text/event-stream" ||
		writer.Header().Get("Cache-Control") != "no-cache" {
		t.Fatal("stream headers missing")
	}
	if writer.flushCount() != 5 {
		t.Fatalf("flush count = %d, want 5", writer.flushCount())
	}
	want := "data: {\"object\":\"chat.completion.chunk\",\"model\":\"chat-host-model\"," +
		"\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hello\"},\"finish_reason\":null}]}\n\n" +
		"data: {\"object\":\"chat.completion.chunk\",\"model\":\"chat-host-model\"," +
		"\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call-1\"," +
		"\"type\":\"function\",\"function\":{\"name\":\"lookup\",\"arguments\":\"{\\\"q\\\":\\\"x\\\"}\"}}]}," +
		"\"finish_reason\":null}]}\n\n" +
		"data: {\"object\":\"chat.completion.chunk\",\"model\":\"chat-host-model\"," +
		"\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
		"data: {\"object\":\"chat.completion.chunk\",\"model\":\"chat-host-model\"," +
		"\"choices\":[],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":4,\"total_tokens\":9}}\n\n" +
		"data: [DONE]\n\n"
	if _, _, got := normalizeChatSSEBody(t, writer.bodyString()); got != want {
		t.Fatalf("SSE body = %q, want %q", got, want)
	}
	if strings.Count(writer.bodyString(), `"usage"`) != 1 {
		t.Fatalf("usage chunk count != 1: %q", writer.bodyString())
	}
}

func TestChatSSEUsageOptionSuppressesOrDoesNotInventUsage(t *testing.T) {
	fixture := newChatFixture(t)
	tests := []struct {
		name          string
		body          string
		upstreamUsage bool
	}{
		{name: "absent option", body: validChatRequest(true), upstreamUsage: true},
		{name: "false option", body: streamChatRequestWithUsage(false), upstreamUsage: true},
		{name: "true without upstream usage", body: streamChatRequestWithUsage(true)},
	}
	want := "data: {\"object\":\"chat.completion.chunk\",\"model\":\"chat-host-model\"," +
		"\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hello\"},\"finish_reason\":null}]}\n\n" +
		"data: {\"object\":\"chat.completion.chunk\",\"model\":\"chat-host-model\"," +
		"\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
		"data: [DONE]\n\n"

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			execution := &chatExecutionFake{execute: func(
				_ context.Context,
				_ app.ExecutionRequest,
				_ []accounts.Account,
				_ corerouter.VariantAccessor,
				consumer app.ExecutionEventConsumer,
			) app.ExecutionFailure {
				events := []app.ExecutionEvent{chatContentEvent(t, "hello")}
				if test.upstreamUsage {
					events = append(events, app.NewExecutionUsageEvent(app.NewExecutionUsage(3, 2)))
				}
				events = append(events, chatFinishEvent(t, app.ExecutionFinishStop))
				for _, event := range events {
					if err := consumer(event); err != nil {
						t.Fatal(err)
					}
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
			writer := newRecordingFlusher()
			server.httpServer.Handler.ServeHTTP(
				writer,
				authenticatedChatHTTPRequest(t, test.body),
			)
			_, _, gotNormalized := normalizeChatSSEBody(t, writer.bodyString())
			if writer.statusCode() != http.StatusOK || writer.flushCount() != 3 ||
				gotNormalized != want || strings.Contains(writer.bodyString(), `"usage"`) {
				t.Fatalf(
					"suppressed usage = status:%d flushes:%d body:%q",
					writer.statusCode(),
					writer.flushCount(),
					writer.bodyString(),
				)
			}
		})
	}
}

func TestChatSSEPreAndPostEventFailureBoundaries(t *testing.T) {
	fixture := newChatFixture(t)
	t.Run("pre-event JSON failure", func(t *testing.T) {
		execution := &chatExecutionFake{
			execute: func(
				context.Context,
				app.ExecutionRequest,
				[]accounts.Account,
				corerouter.VariantAccessor,
				app.ExecutionEventConsumer,
			) app.ExecutionFailure {
				return chatFailure(app.ExecutionFailureRateLimited)
			},
		}
		server := chatTestServer(
			t,
			&controlKeyProvider{key: []byte(controlTestKey)},
			&chatResolverFake{resolution: fixture.resolution, found: true},
			execution,
			StatusReady,
		)
		response := serveGateway(
			server,
			http.MethodPost,
			chatCompletionsPath,
			validChatRequest(true),
			[]string{"Bearer " + controlTestKey},
		)
		assertGatewayResponse(t, response, http.StatusTooManyRequests, testOpenAIErrorBody(codeRateLimited))
	})

	t.Run("buffered usage then failure is response-started JSON", func(t *testing.T) {
		execution := &chatExecutionFake{execute: func(
			_ context.Context,
			_ app.ExecutionRequest,
			_ []accounts.Account,
			_ corerouter.VariantAccessor,
			consumer app.ExecutionEventConsumer,
		) app.ExecutionFailure {
			if err := consumer(app.NewExecutionUsageEvent(app.NewExecutionUsage(3, 2))); err != nil {
				t.Fatal(err)
			}
			return chatFailure(app.ExecutionFailureRateLimited)
		}}
		server := chatTestServer(
			t,
			&controlKeyProvider{key: []byte(controlTestKey)},
			&chatResolverFake{resolution: fixture.resolution, found: true},
			execution,
			StatusReady,
		)
		response := serveGateway(
			server,
			http.MethodPost,
			chatCompletionsPath,
			streamChatRequestWithUsage(true),
			[]string{"Bearer " + controlTestKey},
		)
		assertGatewayResponse(
			t,
			response,
			http.StatusBadGateway,
			testOpenAIErrorBody(codeResponseStarted),
		)
		if strings.Contains(response.Body.String(), `"usage"`) ||
			response.Header().Get("Content-Type") == "text/event-stream" {
			t.Fatalf("buffered usage leaked into failed response: %q", response.Body.String())
		}
	})

	t.Run("buffered usage then panic is secret-safe response-started JSON", func(t *testing.T) {
		execution := &chatExecutionFake{execute: func(
			_ context.Context,
			_ app.ExecutionRequest,
			_ []accounts.Account,
			_ corerouter.VariantAccessor,
			consumer app.ExecutionEventConsumer,
		) app.ExecutionFailure {
			if err := consumer(app.NewExecutionUsageEvent(app.NewExecutionUsage(3, 2))); err != nil {
				t.Fatal(err)
			}
			panic("SENTINEL_BUFFERED_USAGE_PANIC")
		}}
		server := chatTestServer(
			t,
			&controlKeyProvider{key: []byte(controlTestKey)},
			&chatResolverFake{resolution: fixture.resolution, found: true},
			execution,
			StatusReady,
		)
		response := serveGateway(
			server,
			http.MethodPost,
			chatCompletionsPath,
			streamChatRequestWithUsage(true),
			[]string{"Bearer " + controlTestKey},
		)
		assertGatewayResponse(
			t,
			response,
			http.StatusBadGateway,
			testOpenAIErrorBody(codeResponseStarted),
		)
		if strings.Contains(response.Body.String(), `"usage"`) ||
			strings.Contains(response.Body.String(), "SENTINEL_BUFFERED_USAGE_PANIC") ||
			response.Header().Get("Content-Type") == "text/event-stream" {
			t.Fatalf("buffered usage panic leaked into response: %q", response.Body.String())
		}
	})

	t.Run("validated tool call closes boundary without correlation side effect", func(t *testing.T) {
		const sentinel = "SENTINEL_TOOL_CORRELATION_PANIC"
		execution := &chatExecutionFake{execute: func(
			_ context.Context,
			_ app.ExecutionRequest,
			_ []accounts.Account,
			_ corerouter.VariantAccessor,
			consumer app.ExecutionEventConsumer,
		) app.ExecutionFailure {
			if err := consumer(chatToolCallEvent(t, "response-call", "lookup", `{}`)); err != nil {
				t.Fatal(err)
			}
			return chatFailure(app.ExecutionFailureRateLimited)
		}}
		server := chatTestServer(
			t,
			&controlKeyProvider{key: []byte(controlTestKey)},
			&chatResolverFake{resolution: fixture.resolution, found: true},
			execution,
			StatusReady,
		)
		nowCalls := 0
		server.now = func() time.Time {
			nowCalls++
			if nowCalls > 1 {
				panic(sentinel)
			}
			return controlTestTime()
		}
		response := serveGateway(
			server,
			http.MethodPost,
			chatCompletionsPath,
			validChatRequest(true),
			[]string{"Bearer " + controlTestKey},
		)
		if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"id":"response-call"`) ||
			!strings.Contains(response.Body.String(), testInterruptedErrorFrame) ||
			strings.Contains(response.Body.String(), "[DONE]") || strings.Contains(response.Body.String(), sentinel) {
			t.Fatalf("tool-call boundary changed: %d/%q", response.Code, response.Body.String())
		}
	})

	t.Run("post-event terminal error", func(t *testing.T) {
		execution := &chatExecutionFake{
			execute: func(
				_ context.Context,
				_ app.ExecutionRequest,
				_ []accounts.Account,
				_ corerouter.VariantAccessor,
				consumer app.ExecutionEventConsumer,
			) app.ExecutionFailure {
				if err := consumer(chatContentEvent(t, "partial")); err != nil {
					t.Fatal(err)
				}
				return chatFailure(app.ExecutionFailureRateLimited)
			},
		}
		server := chatTestServer(
			t,
			&controlKeyProvider{key: []byte(controlTestKey)},
			&chatResolverFake{resolution: fixture.resolution, found: true},
			execution,
			StatusReady,
		)
		writer := newRecordingFlusher()
		server.httpServer.Handler.ServeHTTP(writer, authenticatedChatHTTPRequest(t, validChatRequest(true)))
		body := writer.bodyString()
		if !strings.Contains(body, `"content":"partial"`) ||
			!strings.HasSuffix(body, testInterruptedErrorFrame) ||
			strings.Contains(body, "[DONE]") {
			t.Fatalf("post-event failure stream = %q", body)
		}
		if writer.flushCount() != 2 {
			t.Fatalf("flush count = %d, want 2", writer.flushCount())
		}
	})

	for _, test := range []struct {
		name string
		fact app.ExecutionFailureFact
	}{
		{"upstream invalid request terminal error", app.ExecutionFailureInvalidRequest},
		{"upstream refused terminal error", app.ExecutionFailureUpstreamRefused},
		{"upstream unsupported model terminal error", app.ExecutionFailureUnsupportedModel},
		{"auth terminal error", app.ExecutionFailureDefinitiveAuthRejection},
		{"permission terminal error", app.ExecutionFailurePermissionDenied},
		{"unavailable terminal error", app.ExecutionFailureDefinitivePreExecutionUnavailable},
		{"transport terminal error", app.ExecutionFailureAmbiguousTransport},
		{"cancellation terminal error", app.ExecutionFailureCancellation},
	} {
		t.Run(test.name, func(t *testing.T) {
			execution := &chatExecutionFake{execute: func(
				_ context.Context,
				_ app.ExecutionRequest,
				_ []accounts.Account,
				_ corerouter.VariantAccessor,
				consumer app.ExecutionEventConsumer,
			) app.ExecutionFailure {
				if err := consumer(chatContentEvent(t, "partial")); err != nil {
					t.Fatal(err)
				}
				return chatFailure(test.fact)
			}}
			server := chatTestServer(
				t,
				&controlKeyProvider{key: []byte(controlTestKey)},
				&chatResolverFake{resolution: fixture.resolution, found: true},
				execution,
				StatusReady,
			)
			writer := newRecordingFlusher()
			server.httpServer.Handler.ServeHTTP(writer, authenticatedChatHTTPRequest(t, validChatRequest(true)))
			body := writer.bodyString()
			wantTerminal := testInterruptedErrorFrame
			if !strings.Contains(body, `"content":"partial"`) ||
				!strings.HasSuffix(body, wantTerminal) || strings.Contains(body, "[DONE]") {
				t.Fatalf("post-event upstream-classified failure stream = %q", body)
			}
			if writer.flushCount() != 2 {
				t.Fatalf("flush count = %d, want 2", writer.flushCount())
			}
		})
	}
}

func TestChatStreamRequiresFlusherBeforeExecution(t *testing.T) {
	fixture := newChatFixture(t)
	execution := successfulChatExecution(t, "must-not-run")
	server := chatTestServer(
		t,
		&controlKeyProvider{key: []byte(controlTestKey)},
		&chatResolverFake{resolution: fixture.resolution, found: true},
		execution,
		StatusReady,
	)
	writer := newPlainResponseWriter()
	server.httpServer.Handler.ServeHTTP(
		writer,
		authenticatedChatHTTPRequest(t, validChatRequest(true)),
	)
	if writer.status != http.StatusServiceUnavailable ||
		writer.body.String() != testOpenAIErrorBody(codeRuntimeUnavailable) {
		t.Fatalf("non-flusher response = %d %q", writer.status, writer.body.String())
	}
	if execution.callCount() != 0 {
		t.Fatal("stream execution started without an HTTP flusher")
	}
}

func TestChatSSEOversizeAndWriteFailureStopForwarding(t *testing.T) {
	fixture := newChatFixture(t)
	t.Run("oversize first event", func(t *testing.T) {
		execution := &chatExecutionFake{
			execute: func(
				_ context.Context,
				_ app.ExecutionRequest,
				_ []accounts.Account,
				_ corerouter.VariantAccessor,
				consumer app.ExecutionEventConsumer,
			) app.ExecutionFailure {
				if err := consumer(chatContentEvent(t, strings.Repeat("x", maxSSEFrameBytes))); !errors.Is(err, errChatResponseTooLarge) {
					t.Fatalf("oversize consumer error = %v", err)
				}
				return chatFailure(app.ExecutionFailureResponseStarted)
			},
		}
		server := chatTestServer(
			t,
			&controlKeyProvider{key: []byte(controlTestKey)},
			&chatResolverFake{resolution: fixture.resolution, found: true},
			execution,
			StatusReady,
		)
		response := serveGateway(
			server,
			http.MethodPost,
			chatCompletionsPath,
			validChatRequest(true),
			[]string{"Bearer " + controlTestKey},
		)
		assertGatewayResponse(
			t,
			response,
			http.StatusBadGateway,
			testOpenAIErrorBody(codeGatewayResponseTooLarge),
		)
	})

	t.Run("oversize after first event", func(t *testing.T) {
		execution := &chatExecutionFake{
			execute: func(
				_ context.Context,
				_ app.ExecutionRequest,
				_ []accounts.Account,
				_ corerouter.VariantAccessor,
				consumer app.ExecutionEventConsumer,
			) app.ExecutionFailure {
				if err := consumer(chatContentEvent(t, "safe")); err != nil {
					t.Fatal(err)
				}
				if err := consumer(chatContentEvent(t, strings.Repeat("x", maxSSEFrameBytes))); !errors.Is(err, errChatResponseTooLarge) {
					t.Fatalf("post-start oversize consumer error = %v", err)
				}
				return chatFailure(app.ExecutionFailureResponseStarted)
			},
		}
		server := chatTestServer(
			t,
			&controlKeyProvider{key: []byte(controlTestKey)},
			&chatResolverFake{resolution: fixture.resolution, found: true},
			execution,
			StatusReady,
		)
		writer := newRecordingFlusher()
		server.httpServer.Handler.ServeHTTP(
			writer,
			authenticatedChatHTTPRequest(t, validChatRequest(true)),
		)
		want := "data: {\"object\":\"chat.completion.chunk\",\"model\":\"chat-host-model\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"safe\"},\"finish_reason\":null}]}\n\n" +
			testInterruptedErrorFrame
		_, _, gotNormalized := normalizeChatSSEBody(t, writer.bodyString())
		if writer.statusCode() != http.StatusOK ||
			writer.Header().Get("Content-Type") != "text/event-stream" ||
			gotNormalized != want ||
			writer.flushCount() != 2 || strings.Contains(writer.bodyString(), "[DONE]") {
			t.Fatalf(
				"post-start oversize = status:%d flushes:%d body:%q",
				writer.statusCode(), writer.flushCount(), writer.bodyString(),
			)
		}
	})

	t.Run("write failure", func(t *testing.T) {
		var thirdAccepted bool
		execution := &chatExecutionFake{
			execute: func(
				ctx context.Context,
				_ app.ExecutionRequest,
				_ []accounts.Account,
				_ corerouter.VariantAccessor,
				consumer app.ExecutionEventConsumer,
			) app.ExecutionFailure {
				if err := consumer(chatContentEvent(t, "first")); err != nil {
					t.Fatal(err)
				}
				if err := consumer(chatContentEvent(t, "second")); err == nil {
					t.Fatal("second write unexpectedly succeeded")
				}
				thirdAccepted = consumer(chatContentEvent(t, "third")) == nil
				if ctx.Err() == nil {
					t.Fatal("write failure did not cancel execution context")
				}
				return chatFailure(app.ExecutionFailureResponseStarted)
			},
		}
		server := chatTestServer(
			t,
			&controlKeyProvider{key: []byte(controlTestKey)},
			&chatResolverFake{resolution: fixture.resolution, found: true},
			execution,
			StatusReady,
		)
		writer := newRecordingFlusher()
		writer.failWrite = 2
		server.httpServer.Handler.ServeHTTP(writer, authenticatedChatHTTPRequest(t, validChatRequest(true)))
		if thirdAccepted || writer.writeCount() != 2 {
			t.Fatalf("post-failure forwarding = %t, writes = %d", thirdAccepted, writer.writeCount())
		}
		if strings.Contains(writer.bodyString(), "third") || strings.Contains(writer.bodyString(), "[DONE]") {
			t.Fatal("stream wrote after writer failure")
		}
	})

	t.Run("terminal usage write failure", func(t *testing.T) {
		execution := &chatExecutionFake{execute: func(
			_ context.Context,
			_ app.ExecutionRequest,
			_ []accounts.Account,
			_ corerouter.VariantAccessor,
			consumer app.ExecutionEventConsumer,
		) app.ExecutionFailure {
			for _, event := range []app.ExecutionEvent{
				chatContentEvent(t, "safe"),
				app.NewExecutionUsageEvent(app.NewExecutionUsage(3, 2)),
				chatFinishEvent(t, app.ExecutionFinishStop),
			} {
				if err := consumer(event); err != nil {
					t.Fatal(err)
				}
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
		writer := newRecordingFlusher()
		writer.failWrite = 3
		server.httpServer.Handler.ServeHTTP(
			writer,
			authenticatedChatHTTPRequest(t, streamChatRequestWithUsage(true)),
		)
		if writer.statusCode() != http.StatusOK || writer.writeCount() != 3 ||
			writer.flushCount() != 2 || strings.Contains(writer.bodyString(), `"usage"`) ||
			strings.Contains(writer.bodyString(), "[DONE]") {
			t.Fatalf(
				"terminal usage write failure = status:%d writes:%d flushes:%d body:%q",
				writer.statusCode(),
				writer.writeCount(),
				writer.flushCount(),
				writer.bodyString(),
			)
		}
	})

	t.Run("first write failure", func(t *testing.T) {
		execution := successfulChatExecution(t, "must-not-append-error")
		server := chatTestServer(
			t,
			&controlKeyProvider{key: []byte(controlTestKey)},
			&chatResolverFake{resolution: fixture.resolution, found: true},
			execution,
			StatusReady,
		)
		writer := newRecordingFlusher()
		writer.failWrite = 1
		server.httpServer.Handler.ServeHTTP(
			writer,
			authenticatedChatHTTPRequest(t, validChatRequest(true)),
		)
		if writer.statusCode() != http.StatusOK || writer.writeCount() != 1 ||
			writer.flushCount() != 0 || writer.bodyString() != "" {
			t.Fatalf(
				"first write failure = status:%d writes:%d flushes:%d body:%q",
				writer.statusCode(), writer.writeCount(), writer.flushCount(), writer.bodyString(),
			)
		}
	})

	t.Run("first short write", func(t *testing.T) {
		execution := successfulChatExecution(t, "must-not-append-error")
		server := chatTestServer(
			t,
			&controlKeyProvider{key: []byte(controlTestKey)},
			&chatResolverFake{resolution: fixture.resolution, found: true},
			execution,
			StatusReady,
		)
		fixedNow := time.Date(2026, time.January, 2, 12, 0, 0, 0, time.UTC)
		server.now = func() time.Time { return fixedNow }
		writer := newRecordingFlusher()
		writer.shortWrite = 1
		server.httpServer.Handler.ServeHTTP(
			writer,
			authenticatedChatHTTPRequest(t, validChatRequest(true)),
		)
		fullFramePrefix := `data: {"id":"chatcmpl-`
		body := writer.bodyString()
		fullFrameLen := len(`data: {"id":"chatcmpl-0123456789abcdef0123456789abcdef","object":"chat.completion.chunk","created":1767355200,"model":"chat-host-model","choices":[{"index":0,"delta":{"role":"assistant","content":"must-not-append-error"},"finish_reason":null}]}` + "\n\n")
		if writer.statusCode() != http.StatusOK || writer.writeCount() != 1 ||
			writer.flushCount() != 0 || !strings.HasPrefix(body, fullFramePrefix) ||
			len(body) != fullFrameLen/2 || strings.Contains(body, "event: error") || strings.Contains(body, "[DONE]") {
			t.Fatalf(
				"first short write = status:%d writes:%d flushes:%d len:%d wantLen:%d body:%q",
				writer.statusCode(), writer.writeCount(), writer.flushCount(), len(body), fullFrameLen/2, body,
			)
		}
	})
}

func TestChatSSEClientCancellationStopsFurtherEvents(t *testing.T) {
	fixture := newChatFixture(t)
	request := authenticatedChatHTTPRequest(t, validChatRequest(true))
	ctx, cancelClient := context.WithCancel(request.Context())
	request = request.WithContext(ctx)
	var secondAccepted bool
	execution := &chatExecutionFake{
		execute: func(
			ctx context.Context,
			_ app.ExecutionRequest,
			_ []accounts.Account,
			_ corerouter.VariantAccessor,
			consumer app.ExecutionEventConsumer,
		) app.ExecutionFailure {
			if err := consumer(chatContentEvent(t, "first")); err != nil {
				t.Fatal(err)
			}
			cancelClient()
			secondAccepted = consumer(chatContentEvent(t, "second")) == nil
			if ctx.Err() == nil {
				t.Fatal("client cancellation did not reach execution context")
			}
			return chatFailure(app.ExecutionFailureCancellation)
		},
	}
	server := chatTestServer(
		t,
		&controlKeyProvider{key: []byte(controlTestKey)},
		&chatResolverFake{resolution: fixture.resolution, found: true},
		execution,
		StatusReady,
	)
	writer := newRecordingFlusher()
	server.httpServer.Handler.ServeHTTP(writer, request)
	if secondAccepted || strings.Contains(writer.bodyString(), "second") ||
		strings.Contains(writer.bodyString(), "event: error") ||
		strings.Contains(writer.bodyString(), "[DONE]") {
		t.Fatalf("canceled stream continued: %q", writer.bodyString())
	}
}

func TestChatSSESynchronousBackpressure(t *testing.T) {
	fixture := newChatFixture(t)
	writer := newBarrierFlusher()
	second := make(chan struct{})
	execution := &chatExecutionFake{
		execute: func(
			_ context.Context,
			_ app.ExecutionRequest,
			_ []accounts.Account,
			_ corerouter.VariantAccessor,
			consumer app.ExecutionEventConsumer,
		) app.ExecutionFailure {
			if err := consumer(chatContentEvent(t, "first")); err != nil {
				return chatFailure(app.ExecutionFailureResponseStarted)
			}
			close(second)
			if err := consumer(chatFinishEvent(t, app.ExecutionFinishStop)); err != nil {
				return chatFailure(app.ExecutionFailureResponseStarted)
			}
			return app.NoExecutionFailure()
		},
	}
	server := chatTestServer(
		t,
		&controlKeyProvider{key: []byte(controlTestKey)},
		&chatResolverFake{resolution: fixture.resolution, found: true},
		execution,
		StatusReady,
	)
	var releaseOnce sync.Once
	closeWriterRelease := func() { releaseOnce.Do(func() { close(writer.release) }) }
	t.Cleanup(closeWriterRelease)

	done := make(chan struct{})
	handlerErr := make(chan error, 1)
	go func() {
		defer close(done)
		server.httpServer.Handler.ServeHTTP(
			writer,
			authenticatedChatHTTPRequest(t, validChatRequest(true)),
		)
		select {
		case <-writer.entered:
		default:
			handlerErr <- fmt.Errorf("chat handler returned before SSE write: status %d body %q", writer.statusCode(), writer.bodyString())
		}
	}()
	waitSignal(t, writer.entered, handlerErr, "first blocked SSE write")
	select {
	case <-second:
		t.Fatal("executor advanced while first client write was backpressured")
	default:
	}
	closeWriterRelease()
	waitSignal(t, done, handlerErr, "backpressured chat handler")
	select {
	case <-second:
	default:
		t.Fatal("executor did not resume after write release")
	}
}

func TestChatInflightDrainsDuringGracefulShutdown(t *testing.T) {
	fixture := newChatFixture(t)
	const clients = 4
	entered := make(chan struct{}, clients)
	release := make(chan struct{})
	contentEvent := chatContentEvent(t, "drained")
	finishEvent := chatFinishEvent(t, app.ExecutionFinishStop)
	execution := &chatExecutionFake{
		execute: func(
			_ context.Context,
			_ app.ExecutionRequest,
			_ []accounts.Account,
			_ corerouter.VariantAccessor,
			consumer app.ExecutionEventConsumer,
		) app.ExecutionFailure {
			entered <- struct{}{}
			<-release
			if err := consumer(contentEvent); err != nil {
				return chatFailure(app.ExecutionFailureResponseStarted)
			}
			if err := consumer(finishEvent); err != nil {
				return chatFailure(app.ExecutionFailureResponseStarted)
			}
			return app.NoExecutionFailure()
		},
	}
	server := chatTestServer(
		t,
		&controlKeyProvider{key: []byte(controlTestKey)},
		&chatResolverFake{resolution: fixture.resolution, found: true},
		execution,
		StatusStarting,
	)
	if err := server.Start(); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	if err := server.MarkReady(); err != nil {
		t.Fatal(err)
	}
	var releaseOnce sync.Once
	closeRelease := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(func() {
		closeRelease()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = server.Shutdown(ctx)
		_ = server.Wait()
	})
	transport := &http.Transport{DisableKeepAlives: true}
	client := &http.Client{Transport: transport}
	t.Cleanup(transport.CloseIdleConnections)
	serverAddress := gatewayServerAddress(t, server)
	clientBodies := make(chan string, clients)
	clientDone := make(chan error, clients)
	for range clients {
		go func() {
			request, err := http.NewRequestWithContext(
				t.Context(),
				http.MethodPost,
				"http://"+serverAddress+chatCompletionsPath,
				strings.NewReader(validChatRequest(false)),
			)
			if err != nil {
				clientDone <- err
				return
			}
			request.Header.Set("Authorization", "Bearer "+controlTestKey)
			response, err := client.Do(request)
			if err != nil {
				clientDone <- err
				return
			}
			body, readErr := io.ReadAll(response.Body)
			_ = response.Body.Close()
			if readErr != nil {
				clientDone <- readErr
				return
			}
			if response.StatusCode != http.StatusOK {
				clientDone <- fmt.Errorf("chat response status = %d body = %q", response.StatusCode, string(body))
				return
			}
			clientBodies <- string(body)
			clientDone <- nil
		}()
	}
	for range clients {
		waitSignal(t, entered, clientDone, "inflight chat execution")
	}

	shutdownResult := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		shutdownResult <- server.Shutdown(ctx)
	}()
	waitSignal(t, server.stopping, shutdownResult, "gateway stopping transition")
	if server.controlAvailable() {
		t.Fatal("gateway remained available after shutdown admission closed")
	}
	select {
	case err := <-shutdownResult:
		t.Fatalf("shutdown returned before inflight release: %v", err)
	default:
	}
	closeRelease()
	for range clients {
		if err := waitResult(t, clientDone, "inflight chat response"); err != nil {
			t.Fatal(err)
		}
		if _, _, got := normalizeChatJSONBody(t, <-clientBodies); got != successfulChatBody("drained") {
			t.Fatalf("drained chat response = %q", got)
		}
	}
	if err := waitResult(t, shutdownResult, "chat shutdown"); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}
	if execution.callCount() != clients {
		t.Fatalf("execution calls = %d, want %d", execution.callCount(), clients)
	}
}

func assertNormalizedFullChatRequest(
	t *testing.T,
	request app.ExecutionRequest,
	fixture chatFixture,
) {
	t.Helper()
	if request.Model().ProviderID() != fixture.account.ProviderID ||
		request.Model().Variant().HostModelID() != fixture.host {
		t.Fatal("execution model identity mismatch")
	}
	messages := request.Messages()
	if len(messages) != 4 ||
		messages[0].Role() != app.ExecutionRoleSystem ||
		messages[1].Role() != app.ExecutionRoleAssistant ||
		messages[2].Role() != app.ExecutionRoleTool ||
		messages[3].Role() != app.ExecutionRoleUser {
		t.Fatalf("normalized message roles = %#v", messages)
	}
	assertNormalizedTextContents(t, messages[0], []string{"system-1", "system-2"})
	assistantContent := messages[1].Content()
	if len(assistantContent) != 3 {
		t.Fatalf("assistant content count = %d, want 3", len(assistantContent))
	}
	for index, want := range []string{"assistant-1", "assistant-2"} {
		text, present := assistantContent[index].Text()
		if !present || text != want {
			t.Fatalf("assistant content[%d] = (%q, %v), want (%q, true)", index, text, present, want)
		}
	}
	call, ok := assistantContent[2].ToolCall()
	if !ok || call.ID() != "request-call" || call.Name().String() != "lookup" ||
		string(call.Arguments().JSON()) != `{"city":"Istanbul"}` {
		t.Fatal("assistant tool call was not normalized")
	}
	result, ok := messages[2].Content()[0].ToolResult()
	if !ok || result.CallID() != "request-call" || result.Name().String() != "lookup" ||
		result.Content() != "sunny" {
		t.Fatal("tool result did not bind to prior call")
	}
	assertNormalizedTextContents(t, messages[3], []string{"question-1", "question-2"})
	tools := request.Tools()
	if len(tools) != 1 || tools[0].Name().String() != "lookup" ||
		tools[0].Description() != "Weather lookup" {
		t.Fatal("tool declaration was not normalized")
	}
	temperature, temperaturePresent := request.Generation().Temperature()
	topP, topPPresent := request.Generation().TopP()
	maximum, maximumPresent := request.Generation().MaxOutputTokens()
	if !temperaturePresent || temperature != 0.5 || !topPPresent || topP != 0.8 ||
		!maximumPresent || maximum != 128 {
		t.Fatal("generation parameters were not normalized")
	}
}

func assertNormalizedTextContents(
	t *testing.T,
	message app.ExecutionMessage,
	want []string,
) {
	t.Helper()
	contents := message.Content()
	if len(contents) != len(want) {
		t.Fatalf("%s content part count = %d, want %d", message.Role(), len(contents), len(want))
	}
	for index, wantText := range want {
		text, present := contents[index].Text()
		if !present || text != wantText {
			t.Fatalf(
				"%s content[%d] = (%q, %v), want (%q, true)",
				message.Role(),
				index,
				text,
				present,
				wantText,
			)
		}
	}
}

func newChatFixture(t testing.TB) chatFixture {
	t.Helper()
	account, family := controlAccountFixture(t, "chat-account", false, controlTestTime())
	host, _ := models.ParseHostModelID("chat-host-model")
	providerModel, _ := models.ParseProviderModelID("chat-provider-model")
	upstream, _ := models.ParseUpstreamExecutionModelID("chat-upstream-model")
	display, _ := models.ParseDisplayName("Chat Model")
	contextLimit, _ := models.NewTokenLimit(4096)
	outputLimit, _ := models.NewTokenLimit(256)
	variant, err := models.NewServingVariant(models.ServingVariantInput{
		HostModelID: host, ProviderModelID: providerModel, UpstreamExecutionModelID: upstream,
		FamilyID: family, DisplayName: display,
		Capabilities:      []models.Capability{models.CapabilityText},
		ContextTokenLimit: contextLimit, OutputTokenLimit: outputLimit,
		Freshness: models.FreshnessFresh,
	})
	if err != nil {
		t.Fatal(err)
	}
	identity, err := app.NewExecutionModelIdentity(account.ProviderID, variant)
	if err != nil {
		t.Fatal(err)
	}
	variants, err := models.NewServingVariants([]models.ServingVariant{variant})
	if err != nil {
		t.Fatal(err)
	}
	accessor := &controlVariantAccessor{
		host:      host,
		byAccount: map[accounts.AccountID]models.ServingVariants{account.ID: variants},
	}
	resolution := HostModelResolution{
		Identity: identity, AvailableAccounts: []accounts.Account{account}, Variants: accessor,
	}
	return chatFixture{
		account: account, host: host, identity: identity, variants: accessor, resolution: resolution,
	}
}

func chatTestServer(
	t *testing.T,
	creds GatewayCredentialProvider,
	resolver HostModelResolver,
	execution ChatExecution,
	status Status,
) *Server {
	t.Helper()
	server, err := NewServer(
		creds,
		&foundationAccountAccessor{},
		&foundationAccountActivator{},
		resolver,
		&foundationModelListResolver{},
		execution,
		ephemeralGatewayListener,
	)
	if err != nil {
		t.Fatal(err)
	}
	switch status {
	case StatusStarting:
	case StatusReady:
		err = server.MarkReady()
	case StatusDegraded:
		err = server.MarkDegraded()
	case StatusStopping:
		err = server.Shutdown(t.Context())
	default:
		t.Fatalf("unsupported status %q", status)
	}
	if err != nil {
		t.Fatal(err)
	}
	return server
}

func successfulChatExecution(t *testing.T, content string) *chatExecutionFake {
	t.Helper()
	return &chatExecutionFake{
		execute: func(
			_ context.Context,
			_ app.ExecutionRequest,
			_ []accounts.Account,
			_ corerouter.VariantAccessor,
			consumer app.ExecutionEventConsumer,
		) app.ExecutionFailure {
			if err := consumer(chatContentEvent(t, content)); err != nil {
				return chatFailure(app.ExecutionFailureResponseStarted)
			}
			if err := consumer(chatFinishEvent(t, app.ExecutionFinishStop)); err != nil {
				return chatFailure(app.ExecutionFailureResponseStarted)
			}
			return app.NoExecutionFailure()
		},
	}
}

func chatContentEvent(t *testing.T, content string) app.ExecutionEvent {
	t.Helper()
	event, err := app.NewExecutionContentEvent(content)
	if err != nil {
		t.Fatal(err)
	}
	return event
}

func chatToolCallEvent(
	t *testing.T,
	id string,
	nameValue string,
	argumentsValue string,
) app.ExecutionEvent {
	t.Helper()
	name, err := app.ParseToolName(nameValue)
	if err != nil {
		t.Fatal(err)
	}
	arguments, err := app.NewToolArguments([]byte(argumentsValue))
	if err != nil {
		t.Fatal(err)
	}
	call, err := app.NewToolCall(id, name, arguments)
	if err != nil {
		t.Fatal(err)
	}
	event, err := app.NewExecutionToolCallEvent(call)
	if err != nil {
		t.Fatal(err)
	}
	accountID, err := accounts.ParseAccountID("chat-account")
	if err != nil {
		t.Fatal(err)
	}
	event, err = app.WithExecutionEventSourceAccount(event, accountID)
	if err != nil {
		t.Fatal(err)
	}
	return event
}

func chatFinishEvent(t *testing.T, reason app.ExecutionFinishReason) app.ExecutionEvent {
	t.Helper()
	event, err := app.NewExecutionFinishEvent(reason)
	if err != nil {
		t.Fatal(err)
	}
	return event
}

func chatFailure(fact app.ExecutionFailureFact) app.ExecutionFailure {
	failure, err := app.NewExecutionFailure(fact)
	if err != nil {
		panic(err)
	}
	return failure
}

func validChatRequest(stream bool) string {
	return `{"model":"chat-host-model","messages":[{"role":"user","content":"hello"}],"stream":` +
		strconvBool(stream) + `}`
}

func streamChatRequestWithUsage(includeUsage bool) string {
	return `{"model":"chat-host-model","messages":[{"role":"user","content":"hello"}],` +
		`"stream":true,"stream_options":{"include_usage":` + strconvBool(includeUsage) + `}}`
}

func fullChatRequest() string {
	return `{"model":"chat-host-model","messages":[` +
		`{"role":"system","content":[{"type":"text","text":"system-1"},` +
		`{"type":"text","text":"system-2"}]},` +
		`{"role":"assistant","content":[{"type":"text","text":"assistant-1"},` +
		`{"type":"text","text":"assistant-2"}],` +
		`"tool_calls":[{"id":"request-call","type":"function",` +
		`"function":{"name":"lookup","arguments":"{\"city\":\"Istanbul\"}"}}]},` +
		`{"role":"tool","tool_call_id":"request-call","content":"sunny","name":"lookup"},` +
		`{"role":"user","content":[{"type":"text","text":"question-1"},` +
		`{"type":"text","text":"question-2"}]}],` +
		`"tools":[{"type":"function","function":{"name":"lookup","description":"Weather lookup",` +
		`"parameters":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}}],` +
		`"temperature":0.5,"top_p":0.8,"max_tokens":128,"stream":false}`
}

func pendingToolResultRequest(callID string) string {
	return `{"model":"chat-host-model","messages":[` +
		`{"role":"user","content":"question"},` +
		`{"role":"assistant","tool_calls":[{"id":"` + callID +
		`","type":"function","function":{"name":"lookup","arguments":"{\"city\":\"Istanbul\"}"}}]},` +
		`{"role":"tool","tool_call_id":"` + callID + `","content":"sunny"}],` +
		`"tools":[{"type":"function","function":{"name":"lookup",` +
		`"parameters":{"type":"object","properties":{"city":{"type":"string"}},` +
		`"required":["city"]}}}],"stream":false}`
}

// chatRequestWithEmptyAssistantContent is a source-derived, secret-free
// fixture (see TestChatAssistantEmptyContentWithToolCallsNormalizesToToolCallOnly)
// reproducing installed Hermes Agent v0.19.0's exact content:"" shape for a
// tool-call-only assistant turn. The request ends on the tool-result message,
// matching pendingToolResultRequest's real cross-request continuation shape;
// the tool call's public ID must be pre-published in the caller's
// request history for the tool result to resolve.
func chatRequestWithEmptyAssistantContent(callID string) string {
	return `{"model":"chat-host-model","messages":[` +
		`{"role":"user","content":"question"},` +
		`{"role":"assistant","content":"","tool_calls":[{"id":"` + callID +
		`","type":"function","function":{"name":"lookup","arguments":"{\"city\":\"Istanbul\"}"}}]},` +
		`{"role":"tool","tool_call_id":"` + callID + `","content":"sunny"}],` +
		`"tools":[{"type":"function","function":{"name":"lookup",` +
		`"parameters":{"type":"object","properties":{"city":{"type":"string"}},` +
		`"required":["city"]}}}],"stream":false}`
}

func strconvBool(value bool) string {
	if value {
		return "true"
	}
	return "false"
}

func successfulChatBody(content string) string {
	return `{"object":"chat.completion","model":"chat-host-model","choices":[{"index":0,` +
		`"message":{"role":"assistant","content":"` + content + `"},"finish_reason":"stop"}]}` + "\n"
}

var chatCompletionIDPattern = regexp.MustCompile(`^chatcmpl-[0-9a-f]{32}$`)

func assertChatCompletionResponse(
	t *testing.T,
	response *httptest.ResponseRecorder,
	wantStatus int,
	wantNormalizedBody string,
) (string, int64) {
	t.Helper()
	if response.Code != wantStatus {
		t.Fatalf("status = %d, want %d (body=%q)", response.Code, wantStatus, response.Body.String())
	}
	if response.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("Content-Type = %q, want application/json", response.Header().Get("Content-Type"))
	}
	id, created, normalized := normalizeChatJSONBody(t, response.Body.String())
	if normalized != wantNormalizedBody {
		t.Fatalf("normalized chat body = %q, want %q", normalized, wantNormalizedBody)
	}
	return id, created
}

func normalizeChatJSONBody(t *testing.T, body string) (string, int64, string) {
	t.Helper()
	if !strings.HasSuffix(body, "\n") {
		t.Fatalf("chat JSON body missing trailing LF: %q", body)
	}
	const prefix = `{"id":"`
	if !strings.HasPrefix(body, prefix) {
		t.Fatalf("chat JSON body missing leading id field: %q", body)
	}
	rest := body[len(prefix):]
	idEnd := strings.IndexByte(rest, '"')
	if idEnd < 0 {
		t.Fatalf("unterminated id in chat JSON body: %q", body)
	}
	id := rest[:idEnd]
	if !chatCompletionIDPattern.MatchString(id) {
		t.Fatalf("invalid chat completion id %q", id)
	}
	const objSegment = `","object":"chat.completion","created":`
	if !strings.HasPrefix(rest[idEnd:], objSegment) {
		t.Fatalf("chat JSON field order mismatch after id: %q", body)
	}
	afterCreated := rest[idEnd+len(objSegment):]
	comma := strings.IndexByte(afterCreated, ',')
	if comma <= 0 {
		t.Fatalf("missing created separator in chat JSON body: %q", body)
	}
	created, err := strconv.ParseInt(afterCreated[:comma], 10, 64)
	if err != nil {
		t.Fatalf("invalid created %q in chat JSON body: %v", afterCreated[:comma], err)
	}
	return id, created, `{"object":"chat.completion"` + afterCreated[comma:]
}

func normalizeChatSSEBody(t *testing.T, body string) (string, int64, string) {
	t.Helper()
	var out strings.Builder
	var id string
	var created int64
	remaining := body
	for remaining != "" {
		sep := strings.Index(remaining, "\n\n")
		if sep < 0 {
			t.Fatalf("unterminated SSE frame in %q", body)
		}
		frame := remaining[:sep]
		remaining = remaining[sep+2:]
		if !strings.HasPrefix(frame, "data: {") {
			out.WriteString(frame)
			out.WriteString("\n\n")
			continue
		}
		payload := frame[len("data: "):]
		const prefix = `{"id":"`
		if !strings.HasPrefix(payload, prefix) {
			t.Fatalf("SSE chunk missing leading id field: %q", frame)
		}
		rest := payload[len(prefix):]
		idEnd := strings.IndexByte(rest, '"')
		if idEnd < 0 {
			t.Fatalf("unterminated id in SSE chunk: %q", frame)
		}
		chunkID := rest[:idEnd]
		if !chatCompletionIDPattern.MatchString(chunkID) {
			t.Fatalf("invalid SSE chunk id %q", chunkID)
		}
		const objSegment = `","object":"chat.completion.chunk","created":`
		if !strings.HasPrefix(rest[idEnd:], objSegment) {
			t.Fatalf("SSE chunk field order mismatch after id: %q", frame)
		}
		afterCreated := rest[idEnd+len(objSegment):]
		comma := strings.IndexByte(afterCreated, ',')
		if comma <= 0 {
			t.Fatalf("missing created separator in SSE chunk: %q", frame)
		}
		chunkCreated, err := strconv.ParseInt(afterCreated[:comma], 10, 64)
		if err != nil {
			t.Fatalf("invalid created %q in SSE chunk: %v", afterCreated[:comma], err)
		}
		if id == "" {
			id = chunkID
			created = chunkCreated
		} else if chunkID != id || chunkCreated != created {
			t.Fatalf("SSE chunk id/created drifted: got (%q,%d), want (%q,%d)", chunkID, chunkCreated, id, created)
		}
		out.WriteString(`data: {"object":"chat.completion.chunk"`)
		out.WriteString(afterCreated[comma:])
		out.WriteString("\n\n")
	}
	return id, created, out.String()
}

func authenticatedChatHTTPRequest(t *testing.T, body string) *http.Request {
	t.Helper()
	request := gatewayHTTPRequest(
		http.MethodPost,
		"http://"+Address+chatCompletionsPath,
		strings.NewReader(body),
	)
	request.Header.Set("Authorization", "Bearer "+controlTestKey)
	return request
}

type recordingFlusher struct {
	mu         sync.Mutex
	header     http.Header
	status     int
	body       bytes.Buffer
	writes     int
	flushes    int
	failWrite  int
	shortWrite int
}

func newRecordingFlusher() *recordingFlusher {
	return &recordingFlusher{header: make(http.Header)}
}

func (writer *recordingFlusher) Header() http.Header { return writer.header }

func (writer *recordingFlusher) WriteHeader(status int) {
	writer.mu.Lock()
	defer writer.mu.Unlock()
	if writer.status == 0 {
		writer.status = status
	}
}

func (writer *recordingFlusher) Write(value []byte) (int, error) {
	writer.mu.Lock()
	defer writer.mu.Unlock()
	writer.writes++
	if writer.status == 0 {
		writer.status = http.StatusOK
	}
	if writer.failWrite == writer.writes {
		return 0, errors.New("client_write_failed")
	}
	if writer.shortWrite == writer.writes {
		written, _ := writer.body.Write(value[:len(value)/2])
		return written, nil
	}
	return writer.body.Write(value)
}

func (writer *recordingFlusher) Flush() {
	writer.mu.Lock()
	defer writer.mu.Unlock()
	writer.flushes++
}

func (writer *recordingFlusher) writeCount() int {
	writer.mu.Lock()
	defer writer.mu.Unlock()
	return writer.writes
}

func (writer *recordingFlusher) flushCount() int {
	writer.mu.Lock()
	defer writer.mu.Unlock()
	return writer.flushes
}

func (writer *recordingFlusher) statusCode() int {
	writer.mu.Lock()
	defer writer.mu.Unlock()
	return writer.status
}

func (writer *recordingFlusher) bodyString() string {
	writer.mu.Lock()
	defer writer.mu.Unlock()
	return writer.body.String()
}

type plainResponseWriter struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func newPlainResponseWriter() *plainResponseWriter {
	return &plainResponseWriter{header: make(http.Header)}
}

func (writer *plainResponseWriter) Header() http.Header { return writer.header }

func (writer *plainResponseWriter) WriteHeader(status int) {
	if writer.status == 0 {
		writer.status = status
	}
}

func (writer *plainResponseWriter) Write(value []byte) (int, error) {
	if writer.status == 0 {
		writer.status = http.StatusOK
	}
	return writer.body.Write(value)
}

type barrierFlusher struct {
	*recordingFlusher
	once    sync.Once
	entered chan struct{}
	release chan struct{}
}

func newBarrierFlusher() *barrierFlusher {
	return &barrierFlusher{
		recordingFlusher: newRecordingFlusher(),
		entered:          make(chan struct{}),
		release:          make(chan struct{}),
	}
}

func (writer *barrierFlusher) Write(value []byte) (int, error) {
	writer.once.Do(func() {
		close(writer.entered)
		<-writer.release
	})
	return writer.recordingFlusher.Write(value)
}

func TestChatTwoTurnToolIDsRemainOpaqueWithoutAccountPinning(t *testing.T) {
	fixture := newChatFixture(t)
	keys := &controlKeyProvider{key: []byte(controlTestKey)}
	resolver := &chatResolverFake{resolution: fixture.resolution, found: true}

	toolCallID := "call0123456789abcdef0123456789abcdef"
	historicalToolCallID := "call_0123456789abcdef0123456789abcdef"

	var turn1Executed bool
	var turn2Executed bool
	var turn2ObservedExact accounts.AccountID

	execution := &chatExecutionFake{}
	execution.execute = func(
		ctx context.Context,
		request app.ExecutionRequest,
		available []accounts.Account,
		variants corerouter.VariantAccessor,
		consumer app.ExecutionEventConsumer,
	) app.ExecutionFailure {
		if !turn1Executed {
			turn1Executed = true
			for _, event := range []app.ExecutionEvent{
				chatToolCallEvent(t, toolCallID, "session_status", `{}`),
				chatFinishEvent(t, app.ExecutionFinishToolCalls),
			} {
				if err := consumer(event); err != nil {
					t.Fatalf("turn 1 consumer error: %v", err)
				}
			}
			return app.NoExecutionFailure()
		}

		turn2Executed = true
		if exact, ok := request.ExactAccountConstraint(); ok {
			turn2ObservedExact = exact
		}
		if err := consumer(chatContentEvent(t, "done")); err != nil {
			t.Fatalf("turn 2 consumer error: %v", err)
		}
		return app.NoExecutionFailure()
	}

	server := chatTestServer(t, keys, resolver, execution, StatusReady)
	modelName := fixture.host.String()
	toolsDecl := `,"tools":[{"type":"function","function":{"name":"session_status","parameters":{"type":"object","properties":{}}}}],"stream":false`

	// Turn 1: Client initiates tool call turn
	turn1Req := `{"model":"` + modelName + `","messages":[{"role":"user","content":"check status"}]` + toolsDecl + `}`
	turn1Resp := serveGateway(
		server,
		http.MethodPost,
		chatCompletionsPath,
		turn1Req,
		[]string{"Bearer " + controlTestKey},
	)
	if turn1Resp.Code != http.StatusOK {
		t.Fatalf("turn 1 status = %d, want 200; body=%s", turn1Resp.Code, turn1Resp.Body.String())
	}
	if !strings.Contains(turn1Resp.Body.String(), toolCallID) {
		t.Fatalf("turn 1 response does not contain toolCallID %q", toolCallID)
	}

	// Historical and current ID forms both continue without gateway cache membership.
	turn2HistReq := fmt.Sprintf(`{"model":"%s","messages":[`+
		`{"role":"user","content":"check status"},`+
		`{"role":"assistant","content":"","tool_calls":[{"id":"%s","type":"function","function":{"name":"session_status","arguments":"{}"}}]},`+
		`{"role":"tool","tool_call_id":"%s","content":"status_ok"}`+
		`]%s}`, modelName, historicalToolCallID, historicalToolCallID, toolsDecl)
	turn2HistResp := serveGateway(
		server,
		http.MethodPost,
		chatCompletionsPath,
		turn2HistReq,
		[]string{"Bearer " + controlTestKey},
	)
	if turn2HistResp.Code != http.StatusOK {
		t.Fatalf("turn 2 historical request status = %d, want 200 OK; body=%s", turn2HistResp.Code, turn2HistResp.Body.String())
	}

	// Provider-produced IDs also remain byte-exact, without an exact account constraint.
	turn2ValidReq := fmt.Sprintf(`{"model":"%s","messages":[`+
		`{"role":"user","content":"check status"},`+
		`{"role":"assistant","content":"","tool_calls":[{"id":"%s","type":"function","function":{"name":"session_status","arguments":"{}"}}]},`+
		`{"role":"tool","tool_call_id":"%s","content":"status_ok"}`+
		`]%s}`, modelName, toolCallID, toolCallID, toolsDecl)
	turn2ValidResp := serveGateway(
		server,
		http.MethodPost,
		chatCompletionsPath,
		turn2ValidReq,
		[]string{"Bearer " + controlTestKey},
	)
	if turn2ValidResp.Code != http.StatusOK {
		t.Fatalf("turn 2 valid request status = %d, want 200 OK; body=%s", turn2ValidResp.Code, turn2ValidResp.Body.String())
	}
	if !turn2Executed {
		t.Fatal("turn 2 was not executed")
	}
	if turn2ObservedExact != (accounts.AccountID{}) {
		t.Fatal("gateway pinned an exact account")
	}
}

func TestChatResponseFormatActionableRejectionAndMixedDefects(t *testing.T) {
	fixture := newChatFixture(t)
	resolver := &chatResolverFake{resolution: fixture.resolution, found: true}
	execution := &chatExecutionFake{}
	server := chatTestServer(
		t,
		&controlKeyProvider{key: []byte(controlTestKey)},
		resolver,
		execution,
		StatusReady,
	)

	// 1. Exact root response_format rejection with various sentinels
	sentinels := []struct {
		name string
		json string
	}{
		{"json_object", `{"type":"json_object"}`},
		{"text", `{"type":"text"}`},
		{"empty_object", `{}`},
		{"string", `"json"`},
		{"number", `123`},
	}
	for _, tc := range sentinels {
		t.Run("sentinel_"+tc.name, func(t *testing.T) {
			body := fmt.Sprintf(`{"model":"chat-host-model","messages":[{"role":"user","content":"hi"}],"response_format":%s}`, tc.json)
			response := serveGateway(
				server,
				http.MethodPost,
				chatCompletionsPath,
				body,
				[]string{"Bearer " + controlTestKey},
			)
			assertGatewayResponse(
				t,
				response,
				http.StatusBadRequest,
				testOpenAIErrorBody(codeUnsupportedResponseFormat),
			)
			if resolver.callCount() != 0 || execution.calls != 0 {
				t.Fatalf("pre-resolution calls resolver:%d execution:%d, want 0/0", resolver.callCount(), execution.calls)
			}
		})
	}

	// 2. Priority and mixed-defect matrix
	mixedTests := []struct {
		name         string
		body         string
		expectedCode string
	}{
		{
			name:         "missing_model_with_response_format",
			body:         `{"messages":[{"role":"user","content":"hi"}],"response_format":{"type":"json_object"}}`,
			expectedCode: codeInvalidRequest,
		},
		{
			name:         "missing_messages_with_response_format",
			body:         `{"model":"chat-host-model","response_format":{"type":"json_object"}}`,
			expectedCode: codeInvalidRequest,
		},
		{
			name:         "unknown_root_field_with_response_format",
			body:         `{"model":"chat-host-model","messages":[{"role":"user","content":"hi"}],"extra_body":true,"response_format":{"type":"json_object"}}`,
			expectedCode: codeUnsupportedResponseFormat,
		},
		{
			name:         "near_miss_response_formats_with_response_format",
			body:         `{"model":"chat-host-model","messages":[{"role":"user","content":"hi"}],"response_formats":{},"response_format":{"type":"json_object"}}`,
			expectedCode: codeUnsupportedResponseFormat,
		},
		{
			name:         "duplicate_other_root_field_with_response_format",
			body:         `{"model":"chat-host-model","model":"chat-host-model","messages":[{"role":"user","content":"hi"}],"response_format":{"type":"json_object"}}`,
			expectedCode: codeInvalidRequest,
		},
		{
			name:         "duplicate_response_format_root_field",
			body:         `{"model":"chat-host-model","messages":[{"role":"user","content":"hi"}],"response_format":{"type":"json_object"},"response_format":{"type":"text"}}`,
			expectedCode: codeInvalidRequest,
		},
		{
			name:         "syntax_error_with_response_format",
			body:         `{"model":"chat-host-model","messages":[{"role":"user","content":"hi"}],"response_format":{invalid}}`,
			expectedCode: codeInvalidRequest,
		},
		{
			name:         "wrong_temperature_type_with_response_format",
			body:         `{"model":"chat-host-model","messages":[{"role":"user","content":"hi"}],"temperature":"hot","response_format":{"type":"json_object"}}`,
			expectedCode: codeInvalidRequest,
		},
		{
			name:         "wrong_stream_type_with_response_format",
			body:         `{"model":"chat-host-model","messages":[{"role":"user","content":"hi"}],"stream":"true","response_format":{"type":"json_object"}}`,
			expectedCode: codeInvalidRequest,
		},
		{
			name:         "empty_messages_with_response_format",
			body:         `{"model":"chat-host-model","messages":[],"response_format":{"type":"json_object"}}`,
			expectedCode: codeInvalidRequest,
		},
		{
			name: "unsupported_tool_schema_with_response_format_yields_unsupported_response_format",
			body: `{"model":"chat-host-model","messages":[{"role":"user","content":"hi"}],` +
				`"tools":[{"type":"function","function":{"name":"search","parameters":{"type":"object","properties":{"score":{"type":"number","$ref":"#/$defs/missing"}}}}}],` +
				`"response_format":{"type":"json_object"}}`,
			expectedCode: codeUnsupportedResponseFormat,
		},
		{
			name: "unsupported_tool_schema_without_response_format_yields_unsupported_tool_schema",
			body: `{"model":"chat-host-model","messages":[{"role":"user","content":"hi"}],` +
				`"tools":[{"type":"function","function":{"name":"search","parameters":{"type":"object","properties":{"score":{"type":"number","$ref":"#/$defs/missing"}}}}}]}`,
			expectedCode: codeUnsupportedToolSchema,
		},
	}
	for _, tc := range mixedTests {
		t.Run(tc.name, func(t *testing.T) {
			response := serveGateway(
				server,
				http.MethodPost,
				chatCompletionsPath,
				tc.body,
				[]string{"Bearer " + controlTestKey},
			)
			assertGatewayResponse(
				t,
				response,
				http.StatusBadRequest,
				func() string {
					if tc.expectedCode == codeUnsupportedToolSchema {
						return schemaRejectionBody(codeUnsupportedToolSchema, 0, "search", "schema_ref_unresolved")
					}
					return testOpenAIErrorBody(tc.expectedCode)
				}(),
			)
			if resolver.callCount() != 0 || execution.calls != 0 {
				t.Fatalf("pre-resolution calls resolver:%d execution:%d, want 0/0", resolver.callCount(), execution.calls)
			}
		})
	}
}

type observationTrackingExecution struct {
	chatExecutionFake
	snapshot app.ExecutionObservationSnapshot
}

func (e *observationTrackingExecution) ExecutionObservations() app.ExecutionObservationSnapshot {
	return e.snapshot
}

func TestChatResponseFormatRequestDecodeDeltaOne(t *testing.T) {
	fixture := newChatFixture(t)
	resolver := &chatResolverFake{resolution: fixture.resolution, found: true}
	execution := &observationTrackingExecution{
		snapshot: app.ExecutionObservationSnapshot{
			SchemaVersion: app.ExecutionObservationSchemaVersion,
			Counts:        []app.ExecutionObservationCount{},
		},
	}
	server := chatTestServer(
		t,
		&controlKeyProvider{key: []byte(controlTestKey)},
		resolver,
		execution,
		StatusReady,
	)

	getObsCount := func(stage app.ExecutionObservationStage) uint64 {
		res := serveGateway(
			server,
			http.MethodGet,
			internalExecutionObservationsPath,
			"",
			[]string{"Bearer " + controlManagementWireKey},
		)
		var snapshot app.ExecutionObservationSnapshot
		if err := json.Unmarshal(res.Body.Bytes(), &snapshot); err != nil {
			return 0
		}
		for _, c := range snapshot.Counts {
			if c.Kind == app.ExecutionObservationGatewayPreExecution &&
				c.Fact == app.ExecutionObservationGatewayRejected &&
				c.Stage == stage {
				return c.Count
			}
		}
		return 0
	}

	initialDecode := getObsCount(app.ExecutionObservationRequestDecode)
	initialResolution := getObsCount(app.ExecutionObservationModelResolution)

	body := `{"model":"chat-host-model","messages":[{"role":"user","content":"hi"}],"response_format":{"type":"json_object"}}`
	response := serveGateway(
		server,
		http.MethodPost,
		chatCompletionsPath,
		body,
		[]string{"Bearer " + controlTestKey},
	)
	assertGatewayResponse(
		t,
		response,
		http.StatusBadRequest,
		testOpenAIErrorBody(codeUnsupportedResponseFormat),
	)
	if resolver.callCount() != 0 || execution.calls != 0 {
		t.Fatalf("pre-resolution calls resolver:%d execution:%d, want 0/0", resolver.callCount(), execution.calls)
	}

	newDecode := getObsCount(app.ExecutionObservationRequestDecode)
	newResolution := getObsCount(app.ExecutionObservationModelResolution)

	if newDecode != initialDecode+1 {
		t.Fatalf("delta for request_decode = %d, want exact 1 (before: %d, after: %d)",
			newDecode-initialDecode, initialDecode, newDecode)
	}
	if newResolution != initialResolution {
		t.Fatalf("delta for model_resolution = %d, want 0", newResolution-initialResolution)
	}
}

func TestChatOpenAIResponseIDCreatedAndStreamDeltaRole(t *testing.T) {
	fixture := newChatFixture(t)
	fixedNow := time.Date(2026, time.January, 2, 12, 0, 0, 0, time.UTC)
	wantCreated := fixedNow.Unix()

	t.Run("non-stream carries unique chatcmpl id and created in exact order", func(t *testing.T) {
		server := chatTestServer(
			t,
			&controlKeyProvider{key: []byte(controlTestKey)},
			&chatResolverFake{resolution: fixture.resolution, found: true},
			successfulChatExecution(t, "hello"),
			StatusReady,
		)
		server.now = func() time.Time { return fixedNow }

		first := serveGateway(server, http.MethodPost, chatCompletionsPath, validChatRequest(false), []string{"Bearer " + controlTestKey})
		id1, created1 := assertChatCompletionResponse(t, first, http.StatusOK, successfulChatBody("hello"))
		second := serveGateway(server, http.MethodPost, chatCompletionsPath, validChatRequest(false), []string{"Bearer " + controlTestKey})
		id2, created2 := assertChatCompletionResponse(t, second, http.StatusOK, successfulChatBody("hello"))
		if created1 != wantCreated || created2 != wantCreated {
			t.Fatalf("created = (%d, %d), want %d", created1, created2, wantCreated)
		}
		if id1 == id2 {
			t.Fatalf("two requests produced duplicate completion id %q", id1)
		}
	})

	t.Run("stream content chunks share id and created and emit role only on first delta", func(t *testing.T) {
		execution := &chatExecutionFake{execute: func(
			_ context.Context,
			_ app.ExecutionRequest,
			_ []accounts.Account,
			_ corerouter.VariantAccessor,
			consumer app.ExecutionEventConsumer,
		) app.ExecutionFailure {
			for _, event := range []app.ExecutionEvent{
				chatContentEvent(t, "Hel"),
				chatContentEvent(t, "lo!"),
				app.NewExecutionUsageEvent(app.NewExecutionUsage(10, 4)),
				chatFinishEvent(t, app.ExecutionFinishStop),
			} {
				if err := consumer(event); err != nil {
					t.Fatal(err)
				}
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
		server.now = func() time.Time { return fixedNow }
		writer := newRecordingFlusher()
		server.httpServer.Handler.ServeHTTP(writer, authenticatedChatHTTPRequest(t, streamChatRequestWithUsage(true)))
		if writer.statusCode() != http.StatusOK {
			t.Fatalf("status = %d, want 200", writer.statusCode())
		}
		id, created, got := normalizeChatSSEBody(t, writer.bodyString())
		if created != wantCreated || !chatCompletionIDPattern.MatchString(id) {
			t.Fatalf("stream id/created = (%q, %d), want chatcmpl-* and %d", id, created, wantCreated)
		}
		want := `data: {"object":"chat.completion.chunk","model":"chat-host-model","choices":[{"index":0,"delta":{"role":"assistant","content":"Hel"},"finish_reason":null}]}` + "\n\n" +
			`data: {"object":"chat.completion.chunk","model":"chat-host-model","choices":[{"index":0,"delta":{"content":"lo!"},"finish_reason":null}]}` + "\n\n" +
			`data: {"object":"chat.completion.chunk","model":"chat-host-model","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n" +
			`data: {"object":"chat.completion.chunk","model":"chat-host-model","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":4,"total_tokens":14}}` + "\n\n" +
			"data: [DONE]\n\n"
		if got != want {
			t.Fatalf("normalized SSE body mismatch:\ngot:\n%s\nwant:\n%s", got, want)
		}
		if strings.Count(writer.bodyString(), `"role":"assistant"`) != 1 {
			t.Fatalf("expected exactly one role field in stream: %s", writer.bodyString())
		}
	})

	t.Run("stream tool-call-first emits role only on first tool call chunk", func(t *testing.T) {
		execution := &chatExecutionFake{execute: func(
			_ context.Context,
			_ app.ExecutionRequest,
			_ []accounts.Account,
			_ corerouter.VariantAccessor,
			consumer app.ExecutionEventConsumer,
		) app.ExecutionFailure {
			for _, event := range []app.ExecutionEvent{
				chatToolCallEvent(t, "call-1", "lookup", `{"q":"a"}`),
				chatToolCallEvent(t, "call-2", "lookup", `{"q":"b"}`),
				chatFinishEvent(t, app.ExecutionFinishToolCalls),
			} {
				if err := consumer(event); err != nil {
					t.Fatal(err)
				}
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
		server.now = func() time.Time { return fixedNow }
		writer := newRecordingFlusher()
		server.httpServer.Handler.ServeHTTP(writer, authenticatedChatHTTPRequest(t, validChatRequest(true)))
		_, created, got := normalizeChatSSEBody(t, writer.bodyString())
		if created != wantCreated {
			t.Fatalf("created = %d, want %d", created, wantCreated)
		}
		want := `data: {"object":"chat.completion.chunk","model":"chat-host-model","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call-1","type":"function","function":{"name":"lookup","arguments":"{\"q\":\"a\"}"}}]},"finish_reason":null}]}` + "\n\n" +
			`data: {"object":"chat.completion.chunk","model":"chat-host-model","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"call-2","type":"function","function":{"name":"lookup","arguments":"{\"q\":\"b\"}"}}]},"finish_reason":null}]}` + "\n\n" +
			`data: {"object":"chat.completion.chunk","model":"chat-host-model","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}` + "\n\n" +
			"data: [DONE]\n\n"
		if got != want {
			t.Fatalf("tool-call-first SSE mismatch:\ngot:\n%s\nwant:\n%s", got, want)
		}
	})

	t.Run("stream finish-only emits role on finish delta", func(t *testing.T) {
		execution := &chatExecutionFake{execute: func(
			_ context.Context,
			_ app.ExecutionRequest,
			_ []accounts.Account,
			_ corerouter.VariantAccessor,
			consumer app.ExecutionEventConsumer,
		) app.ExecutionFailure {
			if err := consumer(chatFinishEvent(t, app.ExecutionFinishStop)); err != nil {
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
		server.now = func() time.Time { return fixedNow }
		writer := newRecordingFlusher()
		server.httpServer.Handler.ServeHTTP(writer, authenticatedChatHTTPRequest(t, validChatRequest(true)))
		if writer.statusCode() != http.StatusOK {
			t.Fatalf("status = %d, want 200", writer.statusCode())
		}
		id, created, got := normalizeChatSSEBody(t, writer.bodyString())
		if created != wantCreated || !chatCompletionIDPattern.MatchString(id) {
			t.Fatalf("finish-only id/created = (%q, %d)", id, created)
		}
		want := `data: {"object":"chat.completion.chunk","model":"chat-host-model","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":"stop"}]}` + "\n\n" +
			"data: [DONE]\n\n"
		if got != want {
			t.Fatalf("finish-only SSE mismatch:\ngot:\n%s\nwant:\n%s", got, want)
		}
	})
}

func TestChatStreamBoundedSSEWriterHTMLAndPostEscapeLimits(t *testing.T) {
	fixture := newChatFixture(t)

	t.Run("escapes_html_and_reuses_buffer_with_clear_on_exit", func(t *testing.T) {
		writer := newRecordingFlusher()
		stream := &chatStream{
			id:      "chatcmpl-fixed-id",
			created: 1700000000,
			writer:  writer,
			flusher: writer,
			model:   "chat-host-model",
		}
		if err := stream.writeEvent(chatContentEvent(t, `<tag a="1">&'b'</tag>`)); err != nil {
			t.Fatalf("first writeEvent: %v", err)
		}
		firstFrame := writer.bodyString()
		if !strings.HasPrefix(firstFrame, "data: ") || !strings.HasSuffix(firstFrame, "\n\n") {
			t.Fatalf("unexpected SSE framing: %q", firstFrame)
		}
		if !strings.Contains(firstFrame, `\u003ctag a=\"1\"\u003e\u0026'b'\u003c/tag\u003e`) {
			t.Fatalf("HTML characters not escaped in SSE frame: %s", firstFrame)
		}
		if strings.Contains(firstFrame, "<tag") || strings.Contains(firstFrame, "&'b'") {
			t.Fatalf("unescaped HTML leaked into SSE frame: %s", firstFrame)
		}

		firstBacking := &stream.sseWriter.buf[:1][0]
		if err := stream.writeEvent(chatContentEvent(t, "second")); err != nil {
			t.Fatalf("second writeEvent: %v", err)
		}
		secondBacking := &stream.sseWriter.buf[:1][0]
		if firstBacking != secondBacking {
			t.Fatal("boundedSSEWriter reallocated backing array for smaller subsequent event")
		}

		retained := stream.sseWriter.buf
		stream.clearScratch()
		for i, b := range retained {
			if b != 0 {
				t.Fatalf("scratch byte %d not zeroed after clearScratch: %02x", i, b)
			}
		}
	})

	t.Run("exact_post_escape_max_frame_boundary", func(t *testing.T) {
		probeWriter := newRecordingFlusher()
		probe := &chatStream{
			id:      "chatcmpl-boundary-id",
			created: 1700000000,
			writer:  probeWriter,
			flusher: probeWriter,
			model:   "chat-host-model",
		}
		baseFrame, err := probe.frame(chatContentEvent(t, "x"))
		if err != nil {
			t.Fatalf("probe frame: %v", err)
		}
		overhead := len(baseFrame) - 1
		exactContentLen := maxSSEFrameBytes - overhead

		// Exact maxSSEFrameBytes succeeds.
		okWriter := newRecordingFlusher()
		okStream := &chatStream{
			id:      "chatcmpl-boundary-id",
			created: 1700000000,
			writer:  okWriter,
			flusher: okWriter,
			model:   "chat-host-model",
		}
		if err := okStream.writeEvent(chatContentEvent(t, strings.Repeat("x", exactContentLen))); err != nil {
			t.Fatalf("exact maxSSEFrameBytes rejected: %v", err)
		}
		if len(okWriter.bodyString()) != maxSSEFrameBytes {
			t.Fatalf("exact frame len = %d, want %d", len(okWriter.bodyString()), maxSSEFrameBytes)
		}

		// One byte over maxSSEFrameBytes (fails on trailing newline) is rejected before headers or body write.
		overWriter := newRecordingFlusher()
		overStream := &chatStream{
			id:      "chatcmpl-boundary-id",
			created: 1700000000,
			writer:  overWriter,
			flusher: overWriter,
			model:   "chat-host-model",
		}
		err = overStream.writeEvent(chatContentEvent(t, strings.Repeat("x", exactContentLen+1)))
		if !errors.Is(err, errChatResponseTooLarge) {
			t.Fatalf("maxSSEFrameBytes+1 err = %v, want errChatResponseTooLarge", err)
		}
		if overStream.started || overStream.roleSent || overWriter.writeCount() != 0 || overWriter.Header().Get("Content-Type") != "" {
			t.Fatalf("oversize frame mutated headers/body/state: started=%t roleSent=%t writes=%d ct=%q",
				overStream.started, overStream.roleSent, overWriter.writeCount(), overWriter.Header().Get("Content-Type"))
		}
	})

	t.Run("html_escape_expansion_over_limit_rejected_before_headers", func(t *testing.T) {
		// 200 KiB raw '<' passes rawEventSize (< 1 MiB) but expands 6x to ~1.2 MiB post-escape.
		expanding := strings.Repeat("<", 200*1024)
		execution := &chatExecutionFake{
			execute: func(
				_ context.Context,
				_ app.ExecutionRequest,
				_ []accounts.Account,
				_ corerouter.VariantAccessor,
				consumer app.ExecutionEventConsumer,
			) app.ExecutionFailure {
				if err := consumer(chatContentEvent(t, expanding)); !errors.Is(err, errChatResponseTooLarge) {
					t.Fatalf("HTML-expanded oversize error = %v, want errChatResponseTooLarge", err)
				}
				return chatFailure(app.ExecutionFailureResponseStarted)
			},
		}
		server := chatTestServer(
			t,
			&controlKeyProvider{key: []byte(controlTestKey)},
			&chatResolverFake{resolution: fixture.resolution, found: true},
			execution,
			StatusReady,
		)
		response := serveGateway(
			server,
			http.MethodPost,
			chatCompletionsPath,
			validChatRequest(true),
			[]string{"Bearer " + controlTestKey},
		)
		assertGatewayResponse(
			t,
			response,
			http.StatusBadGateway,
			testOpenAIErrorBody(codeGatewayResponseTooLarge),
		)
		if response.Header().Get("Content-Type") == "text/event-stream" {
			t.Fatal("SSE Content-Type leaked on pre-header post-escape oversize rejection")
		}
	})

	t.Run("html_escape_expansion_over_limit_after_first_event_writes_terminal_error", func(t *testing.T) {
		expanding := strings.Repeat("&", 200*1024)
		execution := &chatExecutionFake{
			execute: func(
				_ context.Context,
				_ app.ExecutionRequest,
				_ []accounts.Account,
				_ corerouter.VariantAccessor,
				consumer app.ExecutionEventConsumer,
			) app.ExecutionFailure {
				if err := consumer(chatContentEvent(t, "ok")); err != nil {
					t.Fatal(err)
				}
				if err := consumer(chatContentEvent(t, expanding)); !errors.Is(err, errChatResponseTooLarge) {
					t.Fatalf("second-event HTML-expanded oversize error = %v", err)
				}
				return chatFailure(app.ExecutionFailureResponseStarted)
			},
		}
		server := chatTestServer(
			t,
			&controlKeyProvider{key: []byte(controlTestKey)},
			&chatResolverFake{resolution: fixture.resolution, found: true},
			execution,
			StatusReady,
		)
		writer := newRecordingFlusher()
		server.httpServer.Handler.ServeHTTP(writer, authenticatedChatHTTPRequest(t, validChatRequest(true)))
		if writer.statusCode() != http.StatusOK || !strings.Contains(writer.bodyString(), testInterruptedErrorFrame) || strings.Contains(writer.bodyString(), "[DONE]") {
			t.Fatalf("post-start HTML-expanded oversize = status:%d body:%q", writer.statusCode(), writer.bodyString())
		}
	})

	t.Run("growth_wipes_old_backing_array_and_caps_capacity", func(t *testing.T) {
		// Growth in Write wipes previous backing array and caps capacity at max.
		w := boundedSSEWriter{max: maxSSEFrameBytes}
		w.reset(600 << 10)
		first := bytes.Repeat([]byte("A"), 512<<10)
		if _, err := w.Write(first); err != nil {
			t.Fatalf("first Write: %v", err)
		}
		if cap(w.buf) != 600<<10 {
			t.Fatalf("cap before growth = %d, want %d", cap(w.buf), 600<<10)
		}
		oldBacking := w.buf[:len(w.buf)]
		second := bytes.Repeat([]byte("B"), maxSSEFrameBytes-(512<<10))
		if _, err := w.Write(second); err != nil {
			t.Fatalf("second Write: %v", err)
		}
		if len(w.buf) != maxSSEFrameBytes || cap(w.buf) > maxSSEFrameBytes {
			t.Fatalf("after Write growth: len=%d cap=%d, want len=%d cap<=%d", len(w.buf), cap(w.buf), maxSSEFrameBytes, maxSSEFrameBytes)
		}
		for i, b := range oldBacking {
			if b != 0 {
				t.Fatalf("old Write backing[%d] not zeroed: %02x", i, b)
			}
		}

		// Growth in writeByte wipes previous backing array and caps capacity at max.
		wb := boundedSSEWriter{max: 64}
		wb.buf = make([]byte, 32, 32)
		for i := range wb.buf {
			wb.buf[i] = 'Z'
		}
		oldByteBacking := wb.buf
		if err := wb.writeByte('\n'); err != nil {
			t.Fatalf("writeByte growth: %v", err)
		}
		if len(wb.buf) != 33 || cap(wb.buf) > 64 || wb.buf[32] != '\n' {
			t.Fatalf("after writeByte growth: len=%d cap=%d last=%q", len(wb.buf), cap(wb.buf), wb.buf[32])
		}
		for i, b := range oldByteBacking {
			if b != 0 {
				t.Fatalf("old writeByte backing[%d] not zeroed: %02x", i, b)
			}
		}
	})
}
