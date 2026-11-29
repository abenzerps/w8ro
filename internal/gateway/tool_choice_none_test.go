package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	corerouter "github.com/abenzerps/w8ro/internal/core/router"
)

const toolChoiceNoneHistoryBody = `{"model":"chat-host-model","messages":[` +
	`{"role":"user","content":"q"},` +
	`{"role":"assistant","tool_calls":[{"id":"history-call","type":"function","function":{"name":"glob","arguments":"{}"}}]},` +
	`{"role":"tool","tool_call_id":"history-call","content":"history result"}],` +
	`"tools":[{"type":"function","function":{"name":"glob","parameters":{"type":"object","properties":{}}}}],` +
	`"tool_choice":"none"}`

func TestChatToolChoiceNoneDropsToolsAndPreservesHistory(t *testing.T) {
	fixture := newChatFixture(t)
	keys := &controlKeyProvider{key: []byte(controlTestKey)}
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
		if err := consumer(chatContentEvent(t, "ok")); err != nil {
			t.Fatal(err)
		}
		if err := consumer(chatFinishEvent(t, app.ExecutionFinishStop)); err != nil {
			t.Fatal(err)
		}
		return app.NoExecutionFailure()
	}}
	server := chatTestServer(t, keys, resolver, execution, StatusReady)
	response := serveGateway(
		server,
		http.MethodPost,
		chatCompletionsPath,
		toolChoiceNoneHistoryBody,
		[]string{"Bearer " + controlTestKey},
	)
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", response.Code, http.StatusOK)
	}
	if len(observed.Tools()) != 0 {
		t.Fatalf("provider tools = %#v, want none", observed.Tools())
	}
	messages := observed.Messages()
	if len(messages) != 3 {
		t.Fatalf("provider messages = %d, want 3", len(messages))
	}
	if messages[0].Role() != app.ExecutionRoleUser || messages[1].Role() != app.ExecutionRoleAssistant || messages[2].Role() != app.ExecutionRoleTool {
		t.Fatalf("provider roles = %v/%v/%v", messages[0].Role(), messages[1].Role(), messages[2].Role())
	}
	call, ok := messages[1].Content()[0].ToolCall()
	if !ok || call.ID() != "history-call" || call.Name().String() != "glob" {
		t.Fatalf("history tool call = %#v", call)
	}
	result, ok := messages[2].Content()[0].ToolResult()
	if !ok || result.CallID() != "history-call" || result.Content() != "history result" {
		t.Fatalf("history tool result = %#v", result)
	}
}

func TestChatToolChoiceNoneClassification(t *testing.T) {
	request := httptest.NewRequest(
		http.MethodPost,
		"http://"+Address+chatCompletionsPath,
		strings.NewReader(toolChoiceNoneHistoryBody),
	)
	result := decodeChatRequestClassified(request)
	if result.localCode != "" {
		t.Fatalf("classification = %q/%q", result.localCode, result.param)
	}
	if len(result.request.tools) != 0 {
		t.Fatalf("normalized tools = %d, want 0", len(result.request.tools))
	}
	if got := result.classification.ignoredCount(app.ExecutionObservationIgnoredToolChoice); got != 1 {
		t.Fatalf("ignored tool_choice count = %d, want 1", got)
	}
	if got := result.classification.mappedCount(app.ExecutionObservationMappedUndeclaredHistory); got != 1 {
		t.Fatalf("undeclared history count = %d, want 1", got)
	}
	if len(result.request.messages) != 3 {
		t.Fatalf("normalized messages = %d, want 3", len(result.request.messages))
	}
}

func TestChatToolChoiceAutoKeepsDeclaredHistory(t *testing.T) {
	body := strings.Replace(toolChoiceNoneHistoryBody, `"tool_choice":"none"`, `"tool_choice":"auto"`, 1)
	request := httptest.NewRequest(
		http.MethodPost,
		"http://"+Address+chatCompletionsPath,
		strings.NewReader(body),
	)
	result := decodeChatRequestClassified(request)
	if result.localCode != "" {
		t.Fatalf("classification = %q/%q", result.localCode, result.param)
	}
	if len(result.request.tools) != 1 {
		t.Fatalf("normalized tools = %d, want 1", len(result.request.tools))
	}
	if got := result.classification.mappedCount(app.ExecutionObservationMappedUndeclaredHistory); got != 0 {
		t.Fatalf("undeclared history count = %d, want 0", got)
	}
}

func TestChatToolChoiceNoneStillValidatesTools(t *testing.T) {
	cases := map[string]struct {
		body string
		code GatewayDecodeLocalCode
	}{
		"unsupported schema": {
			body: `{"model":"chat-host-model","messages":[{"role":"user","content":"x"}],"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object","properties":{"x":{"$ref":"#/$defs/missing"}}}}}],"tool_choice":"none"}`,
			code: LocalCodeUnsupportedToolSchema,
		},
		"broken tools": {
			body: `{"model":"chat-host-model","messages":[{"role":"user","content":"x"}],"tools":{},"tool_choice":"none"}`,
			code: LocalCodeInvalidRequest,
		},
	}
	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			request := httptest.NewRequest(
				http.MethodPost,
				"http://"+Address+chatCompletionsPath,
				strings.NewReader(testCase.body),
			)
			result := decodeChatRequestClassified(request)
			if result.localCode != testCase.code {
				t.Fatalf("classification = %q/%q, want %q", result.localCode, result.param, testCase.code)
			}
		})
	}
}

func TestChatToolChoiceNoneWithoutTools(t *testing.T) {
	for name, body := range map[string]string{
		"absent": `{"model":"chat-host-model","messages":[{"role":"user","content":"x"}],"tool_choice":"none"}`,
		"empty":  `{"model":"chat-host-model","messages":[{"role":"user","content":"x"}],"tools":[],"tool_choice":"none"}`,
	} {
		t.Run(name, func(t *testing.T) {
			request := httptest.NewRequest(
				http.MethodPost,
				"http://"+Address+chatCompletionsPath,
				strings.NewReader(body),
			)
			result := decodeChatRequestClassified(request)
			if result.localCode != "" || len(result.request.tools) != 0 {
				t.Fatalf("accepted none shape = %q/%q tools=%d", result.localCode, result.param, len(result.request.tools))
			}
			if got := result.classification.ignoredCount(app.ExecutionObservationIgnoredToolChoice); got != 1 {
				t.Fatalf("ignored tool_choice count = %d, want 1", got)
			}
		})
	}
}
