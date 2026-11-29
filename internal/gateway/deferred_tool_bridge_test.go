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

const toleranceBridgeTools = `[` +
	`{"type":"function","function":{"name":"tool_search","description":"Search.","parameters":{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}}},` +
	`{"type":"function","function":{"name":"tool_describe","description":"Describe.","parameters":{"type":"object","properties":{"name":{"type":"string"}},"required":["name"]}}},` +
	`{"type":"function","function":{"name":"tool_call","description":"Call.","parameters":{"type":"object","properties":{"name":{"type":"string"},"arguments":{"type":"object"}},"required":["name","arguments"]}}}` +
	`]`

func toleranceDecode(t *testing.T, body string) chatDecodeResult {
	t.Helper()
	request := httptest.NewRequest(
		http.MethodPost,
		"http://"+Address+chatCompletionsPath,
		strings.NewReader(body),
	)
	request.ContentLength = int64(len(body))
	return decodeChatRequestClassified(request)
}

func TestGeneralToleranceAcceptsDeferredToolBridgeShape(t *testing.T) {
	body := `{"model":"chat-host-model","messages":[` +
		`{"role":"user","content":"continue"},` +
		`{"role":"assistant","content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"tool_call","arguments":"{\"name\":\"mcp_list_tools\",\"arguments\":{}}"}}]},` +
		`{"role":"tool","tool_call_id":"c1","content":"result","name":"mcp_list_tools"}` +
		`],"tools":` + toleranceBridgeTools + `}`
	result := toleranceDecode(t, body)
	if result.localCode != "" {
		t.Fatalf("bridge shape rejected: %s/%s", result.localCode, result.reason)
	}
	if result.classification.mappedCount(app.ExecutionObservationMappedEmptyText) == 0 {
		t.Fatal("empty assistant content was not counted as mapped")
	}
	for _, message := range result.request.messages {
		for _, content := range message.Content() {
			if call, ok := content.ToolCall(); ok && call.Name().String() != "tool_call" {
				t.Fatalf("normalized call name = %q", call.Name())
			}
			if toolResult, ok := content.ToolResult(); ok && toolResult.Name().String() != "tool_call" {
				t.Fatalf("normalized result name = %q", toolResult.Name())
			}
		}
	}
}

func TestGeneralToleranceIgnoresToolResultName(t *testing.T) {
	body := `{"model":"chat-host-model","messages":[` +
		`{"role":"user","content":"q"},` +
		`{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"lookup","arguments":"{}"}}]},` +
		`{"role":"tool","tool_call_id":"c1","content":"res","name":"different"}` +
		`],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object","properties":{}}}}]}`
	result := toleranceDecode(t, body)
	if result.localCode != "" {
		t.Fatalf("tool-result name rejection survived: %s/%s", result.localCode, result.reason)
	}
	if result.classification.ignoredCount(app.ExecutionObservationIgnoredToolResultName) != 1 {
		t.Fatalf("tool-result name ignore count = %d", result.classification.ignoredCount(app.ExecutionObservationIgnoredToolResultName))
	}
}

func TestGeneralToleranceAcceptsUndeclaredHistoryTool(t *testing.T) {
	body := `{"model":"chat-host-model","messages":[` +
		`{"role":"user","content":"q"},` +
		`{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"retired_tool","arguments":"{}"}}]},` +
		`{"role":"tool","tool_call_id":"c1","content":"res"},` +
		`{"role":"user","content":"next"}` +
		`]}`
	result := toleranceDecode(t, body)
	if result.localCode != "" {
		t.Fatalf("undeclared history tool rejected: %s/%s", result.localCode, result.reason)
	}
	if result.classification.mappedCount(app.ExecutionObservationMappedUndeclaredHistory) != 1 {
		t.Fatalf("undeclared history count = %d", result.classification.mappedCount(app.ExecutionObservationMappedUndeclaredHistory))
	}
}

func TestGeneralToleranceDropsContentlessMessages(t *testing.T) {
	body := `{"model":"chat-host-model","messages":[` +
		`{"role":"user","content":"first"},` +
		`{"role":"assistant","content":""},` +
		`{"role":"user","content":"second"}` +
		`]}`
	result := toleranceDecode(t, body)
	if result.localCode != "" {
		t.Fatalf("contentless assistant rejected: %s/%s", result.localCode, result.reason)
	}
	if len(result.request.messages) != 2 {
		t.Fatalf("normalized messages = %d, want 2", len(result.request.messages))
	}
	if result.classification.mappedCount(app.ExecutionObservationMappedEmptyMessage) != 1 {
		t.Fatalf("empty message count = %d", result.classification.mappedCount(app.ExecutionObservationMappedEmptyMessage))
	}

	onlyEmpty := toleranceDecode(t, `{"model":"chat-host-model","messages":[{"role":"assistant","content":""}]}`)
	if onlyEmpty.localCode != LocalCodeInvalidRequest || onlyEmpty.reason != app.ExecutionObservationReasonMessagesNotNonemptyArray {
		t.Fatalf("all-empty messages = %s/%s", onlyEmpty.localCode, onlyEmpty.reason)
	}

	emptyUser := toleranceDecode(t, `{"model":"chat-host-model","messages":[{"role":"user","content":""}]}`)
	if emptyUser.localCode != LocalCodeInvalidRequest || emptyUser.reason != app.ExecutionObservationReasonMessagesNotNonemptyArray {
		t.Fatalf("empty user messages = %s/%s", emptyUser.localCode, emptyUser.reason)
	}
}

func TestGeneralToleranceRejectsMalformedContinuation(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{
			name: "orphan result",
			body: `{"model":"chat-host-model","messages":[{"role":"tool","tool_call_id":"missing","content":"x"}]}`,
		},
		{
			name: "duplicate call id",
			body: `{"model":"chat-host-model","messages":[{"role":"assistant","tool_calls":[` +
				`{"id":"c1","type":"function","function":{"name":"lookup","arguments":"{}"}},` +
				`{"id":"c1","type":"function","function":{"name":"lookup","arguments":"{}"}}]}]}`,
		},
		{
			name: "malformed arguments",
			body: `{"model":"chat-host-model","messages":[{"role":"assistant","tool_calls":[` +
				`{"id":"c1","type":"function","function":{"name":"lookup","arguments":"[]"}}]}]}`,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result := toleranceDecode(t, test.body)
			if result.localCode != LocalCodeInvalidRequest {
				t.Fatalf("local code = %q, want invalid_request", result.localCode)
			}
		})
	}
}

func TestGeneralToleranceNonTextContentUsesUnsupportedContent(t *testing.T) {
	body := `{"model":"chat-host-model","messages":[{"role":"user","content":[{"type":"input_audio"}]}]}`
	result := toleranceDecode(t, body)
	if result.localCode != LocalCodeUnsupportedContent || result.reason != app.ExecutionObservationReasonUnsupportedContent {
		t.Fatalf("non-text content = %s/%s", result.localCode, result.reason)
	}
}

type toleranceContinuationExecutor struct {
	calls int
}

func (executor *toleranceContinuationExecutor) Execute(
	_ context.Context,
	_ accounts.Account,
	request app.ExecutionRequest,
	consumer app.ExecutionEventConsumer,
) app.ExecutionFailure {
	executor.calls++
	name, _ := app.ParseToolName("tool_call")
	arguments, _ := app.NewToolArguments([]byte(`{"name":"mcp_list_tools","arguments":{}}`))
	call, _ := app.NewToolCall("c1", name, arguments)
	if executor.calls == 1 {
		event, _ := app.NewExecutionToolCallEvent(call)
		_ = consumer(event)
		finish, _ := app.NewExecutionFinishEvent(app.ExecutionFinishToolCalls)
		_ = consumer(finish)
		return app.NoExecutionFailure()
	}
	var callSeen, resultSeen bool
	for _, message := range request.Messages() {
		for _, content := range message.Content() {
			if seen, ok := content.ToolCall(); ok && seen.ID() == "c1" {
				callSeen = seen.Name().String() == "tool_call"
			}
			if seen, ok := content.ToolResult(); ok && seen.CallID() == "c1" {
				resultSeen = seen.Name().String() == "tool_call" && seen.Content() == "result"
			}
		}
	}
	if !callSeen || !resultSeen {
		return app.ExecutionFailure{}
	}
	content, _ := app.NewExecutionContentEvent("done")
	_ = consumer(content)
	finish, _ := app.NewExecutionFinishEvent(app.ExecutionFinishStop)
	_ = consumer(finish)
	return app.NoExecutionFailure()
}

func TestGeneralToleranceTwoStepHTTPContinuation(t *testing.T) {
	fixture := newChatFixture(t)
	executor := &toleranceContinuationExecutor{}
	server := chatTestServer(
		t,
		&controlKeyProvider{key: []byte(controlTestKey)},
		&chatResolverFake{resolution: fixture.resolution, found: true},
		&chatExecutionFake{execute: func(
			ctx context.Context,
			request app.ExecutionRequest,
			_ []accounts.Account,
			_ corerouter.VariantAccessor,
			consumer app.ExecutionEventConsumer,
		) app.ExecutionFailure {
			return executor.Execute(ctx, accounts.Account{}, request, consumer)
		}},
		StatusReady,
	)
	authorization := []string{"Bearer " + controlTestKey}
	first := serveGateway(
		server,
		http.MethodPost,
		chatCompletionsPath,
		`{"model":"chat-host-model","messages":[{"role":"user","content":"hello"}],"stream":false,"tools":`+toleranceBridgeTools+`}`,
		authorization,
	)
	if first.Code != http.StatusOK {
		t.Fatalf("first step = %d/%q", first.Code, first.Body.String())
	}
	second := serveGateway(
		server,
		http.MethodPost,
		chatCompletionsPath,
		`{"model":"chat-host-model","messages":[`+
			`{"role":"user","content":"continue"},`+
			`{"role":"assistant","content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"tool_call","arguments":"{\"name\":\"mcp_list_tools\",\"arguments\":{}}"}}]},`+
			`{"role":"tool","tool_call_id":"c1","content":"result","name":"mcp_list_tools"}`+
			`],"stream":false,"tools":`+toleranceBridgeTools+`}`,
		authorization,
	)
	if second.Code != http.StatusOK {
		t.Fatalf("second step = %d/%q", second.Code, second.Body.String())
	}
	if executor.calls != 2 {
		t.Fatalf("executor calls = %d, want 2", executor.calls)
	}
}
