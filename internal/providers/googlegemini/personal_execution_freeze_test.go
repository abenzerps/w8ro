package googlegemini

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
)

// personalExecutionChunkProjection renders a translated Personal execution chunk
// into a deterministic, secret-free line so every Personal translation branch can
// be frozen for the same upstream wire bytes.
func personalExecutionChunkProjection(chunk translatedExecutionChunk, err error) string {
	parts := make([]string, 0, len(chunk.items)+1)
	parts = append(parts, fmt.Sprintf(
		"valid=%t items=%d tools=%d suppressed=%d err=%t",
		chunk.valid, len(chunk.items), len(chunk.tools), chunk.suppressedThoughtParts, err != nil,
	))
	for _, item := range chunk.items {
		if item.isTool {
			parts = append(parts, fmt.Sprintf("toolslot:%d", item.toolIndex))
			continue
		}
		switch {
		case item.event.Kind() == app.ExecutionEventContent:
			content, _ := item.event.Content()
			parts = append(parts, "content:"+content)
		case item.event.Kind() == app.ExecutionEventToolCall:
			call, _ := item.event.ToolCall()
			parts = append(parts, fmt.Sprintf("tool:%s:%s", call.Name(), string(call.Arguments().JSON())))
		case item.event.Kind() == app.ExecutionEventUsage:
			usage, _ := item.event.Usage()
			parts = append(parts, fmt.Sprintf("usage:%d/%d", usage.InputTokens(), usage.OutputTokens()))
		case item.event.Kind() == app.ExecutionEventFinish:
			finish, _ := item.event.Finish()
			parts = append(parts, fmt.Sprintf("finish:%v", finish))
		default:
			parts = append(parts, fmt.Sprintf("other:%v", item.event.Kind()))
		}
	}
	for index := range chunk.tools {
		call := chunk.tools[index]
		parts = append(parts, fmt.Sprintf(
			"tooldecl:%s:%s signature=%t upstreamID=%t",
			call.name, string(call.arguments.JSON()), len(call.signature) > 0, len(call.upstreamCallID) > 0,
		))
	}
	return strings.Join(parts, " | ")
}

// TestPersonalExecutionTranslationDecisionTable freezes, in one table, the exact
// Personal outcome of every conditional branch in the Personal execution
// translator. Later simplification of the translator must keep this table exact.
func TestPersonalExecutionTranslationDecisionTable(t *testing.T) {
	for _, test := range []struct {
		name         string
		wire         string
		wantPersonal string
	}{
		{
			name:         "object response envelope unwrapped",
			wire:         `{"response":{"candidates":[{"content":{"parts":[{"text":"wrapped"}]}}]}}`,
			wantPersonal: "valid=true items=1 tools=0 suppressed=0 err=false | content:wrapped",
		},
		{
			name:         "non-object response envelope falls back to raw shape",
			wire:         `{"response":"not-an-object","candidates":[{"content":{"parts":[{"text":"fallback"}]}}]}`,
			wantPersonal: "valid=true items=1 tools=0 suppressed=0 err=false | content:fallback",
		},
		{
			name:         "thought part suppressed and visible text preserved",
			wire:         `{"response":{"candidates":[{"content":{"parts":[{"text":"SENTINEL_THOUGHT","thought":true},{"text":"visible"}]}}]}}`,
			wantPersonal: "valid=true items=1 tools=0 suppressed=1 err=false | content:visible",
		},
		{
			name:         "function call without upstream id tolerated",
			wire:         `{"response":{"candidates":[{"content":{"parts":[{"functionCall":{"name":"lookup","args":{"city":"Istanbul"}}}]},"finishReason":"STOP"}]}}`,
			wantPersonal: "valid=false items=2 tools=1 suppressed=0 err=false | toolslot:0 | finish:stop | tooldecl:lookup:{\"city\":\"Istanbul\"} signature=false upstreamID=false",
		},
		{
			name:         "function call with upstream id and thought signature",
			wire:         `{"response":{"candidates":[{"content":{"parts":[{"functionCall":{"name":"lookup","args":{},"id":"SENTINEL_UPSTREAM_CALL_ID"},"thoughtSignature":"SENTINEL_SIGNATURE"}]},"finishReason":"STOP"}]}}`,
			wantPersonal: "valid=false items=2 tools=1 suppressed=0 err=false | toolslot:0 | finish:stop | tooldecl:lookup:{} signature=true upstreamID=true",
		},
		{
			name:         "usage normalization folds thought tokens into output",
			wire:         `{"response":{"candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":2,"thoughtsTokenCount":2,"totalTokenCount":7}}}`,
			wantPersonal: "valid=true items=3 tools=0 suppressed=0 err=false | content:ok | usage:3/4 | finish:stop",
		},
		{
			name:         "unknown part facts tolerated without dropping content",
			wire:         `{"response":{"candidates":[{"content":{"role":"unexpected","parts":[{"text":"visible","unknownPartFact":{"nested":[1]}},{"thoughtSignature":"SENTINEL_ORPHAN"}]},"finishReason":"SAFETY"}]}}`,
			wantPersonal: "valid=true items=2 tools=0 suppressed=0 err=false | content:visible | finish:content_filter",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			personalChunk, personalErr := translatePersonalGoogleExecutionEvent([]byte(test.wire))
			defer personalChunk.dispose()
			gotPersonal := personalExecutionChunkProjection(personalChunk, personalErr)
			if gotPersonal != test.wantPersonal {
				t.Fatalf("Personal projection =\n%s\nwant\n%s", gotPersonal, test.wantPersonal)
			}
		})
	}
}

// personalParityWire is one Personal upstream SSE body carrying content, a tool
// call, usage and finish so the collected and streamed paths can be compared.
const personalParityWire = "data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[" +
	"{\"text\":\"SENTINEL_PRIVATE\",\"thought\":true}," +
	"{\"text\":\"hello\"}," +
	"{\"functionCall\":{\"name\":\"lookup_weather\",\"args\":{\"city\":\"Istanbul\"}}," +
	"\"thoughtSignature\":\"SENTINEL_PERSONAL_WIRE_SIGNATURE\"}" +
	"]},\"finishReason\":\"STOP\"}]," +
	"\"usageMetadata\":{\"promptTokenCount\":3,\"candidatesTokenCount\":2," +
	"\"thoughtsTokenCount\":2,\"totalTokenCount\":7}}}\n\n"

func personalExecutionEventProjection(events []app.ExecutionEvent) []string {
	lines := make([]string, 0, len(events))
	for _, event := range events {
		switch event.Kind() {
		case app.ExecutionEventContent:
			content, _ := event.Content()
			lines = append(lines, "content:"+content)
		case app.ExecutionEventToolCall:
			call, _ := event.ToolCall()
			lines = append(lines, fmt.Sprintf("tool:%s:%s", call.Name(), string(call.Arguments().JSON())))
		case app.ExecutionEventUsage:
			usage, _ := event.Usage()
			lines = append(lines, fmt.Sprintf("usage:%d/%d", usage.InputTokens(), usage.OutputTokens()))
		case app.ExecutionEventFinish:
			finish, _ := event.Finish()
			lines = append(lines, fmt.Sprintf("finish:%v", finish))
		default:
			lines = append(lines, fmt.Sprintf("other:%v", event.Kind()))
		}
	}
	return lines
}

func runPersonalParityExecution(t *testing.T, stream bool) []app.ExecutionEvent {
	t.Helper()
	account := executionTestAccount(t, personalKind, personalScope)
	request := executionTestRequest(t, "gemini", account, "gemini-personal", stream, continuationTestTools(t))
	calls := 0
	transport, err := NewHTTPTransport(roundTripFunc(func(httpRequest *http.Request) (*http.Response, error) {
		if strings.Contains(httpRequest.URL.Path, "fetchAvailableModels") {
			return response(http.StatusOK, `{"models":{},"agentModelSorts":[]}`), nil
		}
		calls++
		if calls == 1 {
			return response(http.StatusOK, `{"cloudaicompanionProject":"personal-project"}`), nil
		}
		return response(http.StatusOK, personalParityWire), nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	credentials := &testExecutionCredentialPort{account: account, token: []byte("SENTINEL_EXECUTION_ACCESS_TOKEN")}
	executor, err := NewExecutor(credentials, transport, func() time.Time { return executionTestNow })
	if err != nil {
		t.Fatal(err)
	}
	events := make([]app.ExecutionEvent, 0, 4)
	failure := executor.Execute(context.Background(), account, request, func(event app.ExecutionEvent) error {
		events = append(events, event)
		return nil
	})
	if fact, present := failure.Fact(); present {
		t.Fatalf("Personal parity execution failed: %s", fact)
	}
	if calls != 2 {
		t.Fatalf("Personal parity execution call count = %d, want 2", calls)
	}
	return events
}

// TestPersonalStreamAndNonStreamEventParity proves that the same Personal upstream
// bytes produce the identical ordered event projection, usage, finish and
// terminality through the single shared SSE consumption path.
func TestPersonalStreamAndNonStreamEventParity(t *testing.T) {
	streamed := personalExecutionEventProjection(runPersonalParityExecution(t, true))
	collected := personalExecutionEventProjection(runPersonalParityExecution(t, false))
	want := []string{
		"content:hello",
		"usage:3/4",
		`tool:lookup_weather:{"city":"Istanbul"}`,
		"finish:tool_calls",
	}
	if len(streamed) != len(collected) {
		t.Fatalf("stream events = %v, collected events = %v", streamed, collected)
	}
	for index := range streamed {
		if streamed[index] != collected[index] {
			t.Fatalf("event %d stream=%q collected=%q", index, streamed[index], collected[index])
		}
	}
	if len(streamed) != len(want) {
		t.Fatalf("Personal parity events = %d, want %d\ngot:\n%s", len(streamed), len(want), strings.Join(streamed, "\n"))
	}
	for index := range want {
		if streamed[index] != want[index] {
			t.Fatalf("Personal parity event %d = %q, want %q", index, streamed[index], want[index])
		}
	}
}

// TestPersonalExecutionSourceAccountIsolation keeps the Personal source-account
// isolation boundary: an exact-account constrained request is refused before any
// upstream call when it is executed with a different Personal account.
func TestPersonalExecutionSourceAccountIsolation(t *testing.T) {
	source := executionTestAccount(t, personalKind, personalScope)
	other := testAccount(t, mustKind(t, personalKind), mustSubject(t, "SENTINEL-OTHER-PERSONAL-SUBJECT"), personalScope)
	if source.ID == other.ID {
		t.Fatal("Personal isolation fixture produced identical account identities")
	}
	base := executionTestRequest(t, "gemini", source, "gemini-personal", true, continuationTestTools(t))
	exact := other.ID
	request, err := app.NewExecutionRequest(app.ExecutionRequestInput{
		Model: base.Model(), Messages: base.Messages(), Tools: base.Tools(),
		Generation: base.Generation(), Stream: base.Stream(), ExactAccount: &exact,
	})
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	transport, err := NewHTTPTransport(roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		t.Fatal("cross-account Personal execution reached the provider transport")
		return nil, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	credentials := &testExecutionCredentialPort{account: source, token: []byte("SENTINEL_EXECUTION_ACCESS_TOKEN")}
	executor, err := NewExecutor(credentials, transport, func() time.Time { return executionTestNow })
	if err != nil {
		t.Fatal(err)
	}
	failure := executor.Execute(context.Background(), source, request, func(app.ExecutionEvent) error {
		t.Fatal("cross-account Personal execution emitted an event")
		return nil
	})
	fact, present := failure.Fact()
	if !present || fact != app.ExecutionFailureInvalidRequest || calls != 0 {
		t.Fatalf("cross-account Personal execution failure = %v present=%t calls=%d", fact, present, calls)
	}
}
