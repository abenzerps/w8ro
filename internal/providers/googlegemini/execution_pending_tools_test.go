package googlegemini

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
)

func toolTestFrame(part, finish string) string {
	content := ""
	if part != "" {
		content = `"content":{"parts":[` + part + `]},`
	}
	if finish == "" {
		return "data: {\"candidates\":[{" + strings.TrimSuffix(content, ",") + "}]}\n\n"
	}
	return "data: {\"candidates\":[{" + content + `"finishReason":"` + finish + `"` + "}]}\n\n"
}

func TestExecutionToolsWaitForSuccessfulFinishAndLengthWins(t *testing.T) {
	for _, stream := range []bool{true, false} {
		for _, test := range []struct {
			name, wire string
			wantTools  int
			finish     app.ExecutionFinishReason
			failure    app.ExecutionFailureFact
		}{
			{"normal", toolTestFrame(`{"functionCall":{"name":"lookup_weather","args":{"order":1}}}`, "") + toolTestFrame(`{"functionCall":{"name":"lookup_weather","args":{"order":2}}}`, "STOP"), 2, app.ExecutionFinishToolCalls, ""},
			{"length_same_event", toolTestFrame(`{"functionCall":{"name":"lookup_weather","args":"truncated"}}`, "MAX_TOKENS"), 0, app.ExecutionFinishLength, ""},
			{"length_separate_event", toolTestFrame(`{"functionCall":{"name":"lookup_weather","args":{}}}`, "") + toolTestFrame("", "MAX_TOKENS"), 0, app.ExecutionFinishLength, ""},
			{"disconnect_after_valid_tool", toolTestFrame(`{"functionCall":{"name":"lookup_weather","args":{}}}`, ""), 0, "", app.ExecutionFailureResponseStarted},
			{"missing_args", toolTestFrame(`{"functionCall":{"name":"lookup_weather"}}`, "STOP"), 1, app.ExecutionFinishToolCalls, ""},
			{"null_args", toolTestFrame(`{"functionCall":{"name":"lookup_weather","args":null}}`, "STOP"), 1, app.ExecutionFinishToolCalls, ""},
			{"safety_drops_tools", toolTestFrame(`{"functionCall":{"name":"lookup_weather","args":{}}}`, "SAFETY"), 0, app.ExecutionFinishContentFilter, ""},
		} {
			t.Run(fmt.Sprintf("%s/stream=%t", test.name, stream), func(t *testing.T) {
				account := executionTestAccount(t, personalKind, personalScope)
				transport, _ := NewHTTPTransport(personalProjectRoundTrip(func(*http.Request) (*http.Response, error) { return response(200, test.wire), nil }))
				executor := executionTestExecutor(t, account, transport)
				request := executionTestRequest(t, "gemini", account, "gemini-tools-terminal", stream, continuationTestTools(t))
				tools := []app.ToolCall{}
				var finish app.ExecutionFinishReason
				failure := executor.Execute(context.Background(), account, request, func(event app.ExecutionEvent) error {
					if call, ok := event.ToolCall(); ok {
						tools = append(tools, call)
					}
					if reason, ok := event.Finish(); ok {
						finish = reason
					}
					return nil
				})
				if fact, _ := failure.Fact(); fact != test.failure || len(tools) != test.wantTools || finish != test.finish {
					t.Fatalf("fact=%s tools=%d finish=%s", fact, len(tools), finish)
				}
				if test.name == "normal" {
					for index, call := range tools {
						if string(call.Arguments().JSON()) != fmt.Sprintf(`{"order":%d}`, index+1) {
							t.Fatal("tool order changed")
						}
					}
				}
				if test.name == "null_args" || test.name == "missing_args" {
					if string(tools[0].Arguments().JSON()) != "{}" {
						t.Fatal("absent/null arguments not normalized")
					}
				}
				if test.wantTools == 0 && len(executor.continuations.records) != 0 {
					t.Fatal("unpublished tool persisted continuation")
				}
			})
		}
	}
}

func TestExecutionPendingToolsDoNotDelayTextOrOpenFailover(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		account := executionTestAccount(t, personalKind, personalScope)
		var body *timedExecutionBody
		transport, _ := NewHTTPTransport(personalProjectRoundTrip(func(r *http.Request) (*http.Response, error) {
			body = &timedExecutionBody{ctx: r.Context(), steps: []executionReadStep{{data: toolTestFrame(`{"functionCall":{"name":"lookup_weather","args":{}}}`, "") + toolTestFrame(`{"text":"live text"}`, "")}, {delay: 901 * time.Second, data: toolTestFrame("", "STOP")}}}
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: body}, nil
		}))
		executor := executionTestExecutor(t, account, transport)
		start := time.Now()
		texts, tools := 0, 0
		failure := executor.Execute(context.Background(), account, executionTestRequest(t, "gemini", account, "gemini-delayed", true, continuationTestTools(t)), func(event app.ExecutionEvent) error {
			if _, ok := event.ToolCall(); ok {
				tools++
			}
			if text, ok := event.Content(); ok {
				if text != "live text" || time.Since(start) != 0 {
					t.Fatal("pending tool delayed text")
				}
				texts++
			}
			return nil
		})
		if fact, _ := failure.Fact(); fact != app.ExecutionFailureResponseStarted || texts != 1 || tools != 0 || !body.closed {
			t.Fatal("pending tool escaped or failover boundary reopened")
		}
	})
}

func TestPendingToolsShareCollectorBudgetAndClearOwnedBytes(t *testing.T) {
	call, err := decodeGoogleFunctionCall(json.RawMessage(`{"name":"lookup_weather","args":{"sentinel":true},"id":"SENTINEL_ID"}`))
	if err != nil {
		t.Fatal(err)
	}
	call.signature = []byte("SENTINEL_SIGNATURE")
	defer call.dispose()
	pending := &pendingExecutionTools{}
	if err := pending.append(&call, maxNonStreamEventBytes-1); err != errExecutionCollectorLimit {
		t.Fatal("pending data bypassed collector limit")
	}
	if len(pending.calls) != 0 {
		t.Fatal("rejected call retained")
	}
	if err := pending.append(&call, 0); err != nil {
		t.Fatal(err)
	}
	arguments := pending.calls[0].arguments
	signature := pending.calls[0].signature
	id := pending.calls[0].upstreamCallID
	pending.clear()
	for _, data := range [][]byte{arguments, signature, id} {
		for _, value := range data {
			if value != 0 {
				t.Fatal("pending bytes not cleared")
			}
		}
	}
	if pending.bytes != 0 || len(pending.calls) != 0 {
		t.Fatal("pending metadata not cleared")
	}
}

func TestFunctionCallArgumentsRejectNonObjects(t *testing.T) {
	for _, args := range []string{`[]`, `"scalar"`, `42`, `true`, `{"broken":}`} {
		call, err := decodeGoogleFunctionCall(json.RawMessage(`{"name":"lookup_weather","args":` + args + `}`))
		call.dispose()
		if err == nil {
			t.Fatal("non-object arguments accepted")
		}
	}
}

func TestLargeToolCallCompletesAfterLongSilence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		account := executionTestAccount(t, personalKind, personalScope)
		wire := toolTestFrame(`{"functionCall":{"name":"lookup_weather","args":{"payload":"`+strings.Repeat("x", 32<<10)+`"}}}`, "STOP")
		transport, _ := NewHTTPTransport(personalProjectRoundTrip(func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: &timedExecutionBody{ctx: r.Context(), steps: []executionReadStep{{342 * time.Second, wire}}}}, nil
		}))
		executor := executionTestExecutor(t, account, transport)
		tools := 0
		failure := executor.Execute(context.Background(), account, executionTestRequest(t, "gemini", account, "gemini-large-call", true, continuationTestTools(t)), func(event app.ExecutionEvent) error {
			if call, ok := event.ToolCall(); ok {
				tools++
				if len(call.Arguments().JSON()) < 32<<10 {
					t.Fatal("large arguments lost")
				}
			}
			return nil
		})
		if _, failed := failure.Fact(); failed || tools != 1 {
			t.Fatal("large silent tool response failed")
		}
	})
}

func TestLengthFinishPreservesTextBesideNullFunctionCall(t *testing.T) {
	for _, stream := range []bool{true, false} {
		account := executionTestAccount(t, personalKind, personalScope)
		wire := toolTestFrame(`{"text":"visible text","functionCall":null}`, "MAX_TOKENS")
		transport, _ := NewHTTPTransport(personalProjectRoundTrip(func(*http.Request) (*http.Response, error) { return response(200, wire), nil }))
		executor := executionTestExecutor(t, account, transport)
		var text string
		var finish app.ExecutionFinishReason
		failure := executor.Execute(context.Background(), account, executionTestRequest(t, "gemini", account, "gemini-null-length", stream, nil), func(event app.ExecutionEvent) error {
			if value, ok := event.Content(); ok {
				text += value
			}
			if value, ok := event.Finish(); ok {
				finish = value
			}
			return nil
		})
		if _, failed := failure.Fact(); failed || text != "visible text" || finish != app.ExecutionFinishLength {
			t.Fatalf("stream=%t text=%q finish=%s failure=%v", stream, text, finish, failure)
		}
	}
}

func TestPendingToolConsumerCancellationRecordsConsumerStage(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			account := executionTestAccount(t, personalKind, personalScope)
			wire := toolTestFrame(`{"functionCall":{"name":"lookup_weather","args":{}}}`, "STOP")
			transport, _ := NewHTTPTransport(personalProjectRoundTrip(func(*http.Request) (*http.Response, error) { return response(200, wire), nil }))
			executor := executionTestExecutor(t, account, transport)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			failure := executor.Execute(ctx, account, executionTestRequest(t, "gemini", account, "gemini-consumer", stream, continuationTestTools(t)), func(event app.ExecutionEvent) error {
				if _, tool := event.ToolCall(); tool {
					cancel()
					return errExecutionStopped
				}
				return nil
			})
			if fact, _ := failure.Fact(); fact != app.ExecutionFailureResponseStarted {
				t.Fatal(fact)
			}
			assertSingleExecutionFailureObservation(t, executor.ExecutionObservations(), app.ExecutionFailureResponseStarted, app.ExecutionObservationConsumer)
		})
	}
}

func TestNonStreamPendingDataBudgetRecordsConsumerStage(t *testing.T) {
	account := executionTestAccount(t, personalKind, personalScope)
	// Sixteen legal SSE events overflow the collector only when combined with
	// the retained tool batch. No oversized individual event is involved.
	part := `{"text":"` + strings.Repeat("x", (1<<20)-1024) + `"}`
	wire := toolTestFrame(`{"functionCall":{"name":"lookup_weather","args":{"payload":"`+strings.Repeat("x", 32<<10)+`"}}}`, "") + strings.Repeat(toolTestFrame(part, ""), 16) + toolTestFrame("", "STOP")
	transport, _ := NewHTTPTransport(personalProjectRoundTrip(func(*http.Request) (*http.Response, error) { return response(200, wire), nil }))
	executor := executionTestExecutor(t, account, transport)
	delivered := 0
	failure := executor.Execute(context.Background(), account, executionTestRequest(t, "gemini", account, "gemini-collector-budget", false, continuationTestTools(t)), func(app.ExecutionEvent) error { delivered++; return nil })
	if fact, _ := failure.Fact(); fact != app.ExecutionFailureResponseStarted || delivered != 0 {
		t.Fatal("collector overflow delivered partial result")
	}
	assertSingleExecutionFailureObservation(t, executor.ExecutionObservations(), app.ExecutionFailureResponseStarted, app.ExecutionObservationConsumer)
}

func TestPendingToolConstructionFailuresRemainUpstreamFailures(t *testing.T) {
	account := executionTestAccount(t, personalKind, personalScope)
	request := executionTestRequest(t, "gemini", account, "gemini-pending-errors", true, continuationTestTools(t))
	name := continuationTestTools(t)[0].Name()
	validIdentity := fixedPersonalContinuationIdentity()
	invalidIdentity := validIdentity
	invalidIdentity.sessionID = "invalid"
	for _, test := range []struct {
		name     string
		identity personalContinuationIdentity
		call     pendingExecutionTool
	}{
		{name: "binding", identity: invalidIdentity, call: pendingExecutionTool{name: name, arguments: []byte(`{}`)}},
		{name: "put batch invalid signature", identity: validIdentity, call: pendingExecutionTool{name: name, arguments: []byte(`{}`), signature: []byte(`""`)}},
		{name: "put batch invalid arguments", identity: validIdentity, call: pendingExecutionTool{name: name, arguments: []byte(`[]`)}},
		{name: "put batch oversized id", identity: validIdentity, call: pendingExecutionTool{name: name, arguments: []byte(`{}`), upstreamCallID: make([]byte, maxContinuationUpstreamIDBytes+1)}},
	} {
		t.Run(test.name, func(t *testing.T) {
			store, err := newSignatureStore(func() time.Time { return executionTestNow }, &incrementingEntropy{})
			if err != nil {
				t.Fatal(err)
			}
			executor := &Executor{continuations: store}
			events, failure := executor.pendingToolEvents([]pendingExecutionTool{test.call}, account, request, test.identity)
			if fact, _ := failure.Fact(); len(events) != 0 || fact != app.ExecutionFailureAmbiguousTransport || failure.RecoveryClass() != app.ExecutionRecoveryNone {
				t.Fatal("response construction became client failure")
			}
			projected := (&executionState{started: true}).projectFailure(failure)
			if fact, _ := projected.Fact(); fact != app.ExecutionFailureResponseStarted {
				t.Fatal("started boundary lost")
			}
		})
	}
}
