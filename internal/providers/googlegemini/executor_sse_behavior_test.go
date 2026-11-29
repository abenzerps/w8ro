package googlegemini

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/abenzerps/w8ro/internal/app"
)

type countedExecutionBody struct {
	io.Reader
	closes int
}

func (body *countedExecutionBody) Close() error {
	body.closes++
	return nil
}

func TestExecutorSSEFragmentedFramesPreserveEventOrder(t *testing.T) {
	for _, stream := range []bool{true, false} {
		for _, newline := range []string{"\n", "\r\n"} {
			for _, fragmentation := range []string{"whole", "one_byte", "half"} {
				name := fragmentation + "/lf"
				if newline == "\r\n" {
					name = fragmentation + "/crlf"
				}
				if stream {
					name += "/stream"
				} else {
					name += "/collected"
				}
				t.Run(name, func(t *testing.T) {
					account := executionTestAccount(t, personalKind, personalScope)
					request := executionTestRequest(t, "gemini", account, "gemini-frames", stream, continuationTestTools(t))
					wire := strings.Join([]string{
						"", ": keepalive", "", "",
						`data: {"response":{`,
						`data: "candidates":[{"content":{"parts":[{"text":"first"},{"functionCall":{"name":"lookup_weather","args":{"city":"Istanbul"}}}]}}],`,
						`: comment inside the event`,
						`data: "usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":2,"totalTokenCount":5}}}`,
						"", ": keepalive", "",
						`data: {"response":{"candidates":[{"finishReason":"STOP"}]}}`,
					}, newline)
					var reader io.Reader = strings.NewReader(wire)
					switch fragmentation {
					case "one_byte":
						reader = iotest.OneByteReader(reader)
					case "half":
						reader = iotest.HalfReader(reader)
					}
					body := &countedExecutionBody{Reader: reader}
					transport, err := NewHTTPTransport(personalProjectRoundTrip(func(*http.Request) (*http.Response, error) {
						return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: body}, nil
					}))
					if err != nil {
						t.Fatal(err)
					}
					executor := executionTestExecutor(t, account, transport)
					var events []app.ExecutionEvent
					failure := executor.Execute(t.Context(), account, request, func(event app.ExecutionEvent) error {
						events = append(events, event)
						return nil
					})
					if fact, present := failure.Fact(); present {
						t.Fatalf("fragmented stream failed: %s", fact)
					}
					wantKinds := []app.ExecutionEventKind{
						app.ExecutionEventContent, app.ExecutionEventUsage, app.ExecutionEventToolCall, app.ExecutionEventFinish,
					}
					if len(events) != len(wantKinds) {
						t.Fatalf("event count = %d, want %d", len(events), len(wantKinds))
					}
					for i, want := range wantKinds {
						if events[i].Kind() != want {
							t.Fatalf("event[%d] kind = %d, want %d", i, events[i].Kind(), want)
						}
					}
					if text, ok := events[0].Content(); !ok || text != "first" {
						t.Fatal("fragmented content changed")
					}
					if finish, ok := events[3].Finish(); !ok || finish != app.ExecutionFinishToolCalls {
						t.Fatal("pending tool did not change the terminal reason")
					}
					assertSingleExecutionFailureObservation(t, executor.ExecutionObservations(), "", "")
					assertExecutionObservationCount(t, executor.ExecutionObservations(), app.ExecutionObservationResponseShape,
						app.ExecutionObservationContentProduced, app.ExecutionObservationObserved, 1)
					if body.closes != 1 || !executor.credentials.(*testExecutionCredentialPort).borrowedTokenWiped() {
						t.Fatal("execution resources were not cleaned up exactly once")
					}
				})
			}
		}
	}
}

func TestExecutorSSERecoveryClosesAtEveryValidEventClass(t *testing.T) {
	for _, stream := range []bool{true, false} {
		for _, test := range []struct {
			name    string
			prefix  string
			started bool
			kind    app.ExecutionEventKind
		}{
			{name: "before_event"},
			{name: "empty_envelope", prefix: `{"response":{}}`},
			{name: "content", prefix: `{"response":{"candidates":[{"content":{"parts":[{"text":"first"}]}}]}}`, started: true, kind: app.ExecutionEventContent},
			{name: "pending_tool", prefix: personalPostFinishToolChunkWithoutFinish("lookup_weather"), started: true},
			{name: "usage", prefix: `{"response":{"usageMetadata":{"promptTokenCount":3}}}`, started: true, kind: app.ExecutionEventUsage},
			{name: "finish", prefix: `{"response":{"candidates":[{"finishReason":"STOP"}]}}`, started: true, kind: app.ExecutionEventFinish},
		} {
			name := test.name + "/collected"
			if stream {
				name = test.name + "/stream"
			}
			t.Run(name, func(t *testing.T) {
				payloads := []string{}
				if test.prefix != "" {
					payloads = append(payloads, test.prefix)
				}
				payloads = append(payloads, googleFailureBody("RESOURCE_EXHAUSTED", "MODEL_CAPACITY_EXHAUSTED", "1.250s"))
				executor, failure, events := executePostFinishSSE(t, personalKind, stream, continuationTestTools(t), payloads, t.Context(), nil)
				wantFact, wantRecovery := app.ExecutionFailureDefinitivePreExecutionUnavailable, app.ExecutionRecoveryCapacity
				if test.started {
					wantFact, wantRecovery = app.ExecutionFailureResponseStarted, app.ExecutionRecoveryNone
				}
				fact, present := failure.Fact()
				if !present || fact != wantFact || failure.RecoveryClass() != wantRecovery || failure.Validate() != nil {
					t.Fatalf("boundary failure = %s, recovery = %d", fact, failure.RecoveryClass())
				}
				if _, ok := failure.RecoveryDelay(); ok == test.started {
					t.Fatal("retry delay crossed the first-event boundary")
				}
				if _, ok := failure.CapacityRetryAt(); ok == test.started {
					t.Fatal("capacity retry horizon crossed the first-event boundary")
				}
				wantEvents := 0
				if stream && test.kind != 0 {
					wantEvents = 1
				}
				if len(events) != wantEvents || wantEvents == 1 && events[0].Kind() != test.kind {
					t.Fatal("failure delivered or replayed unexpected events")
				}
				assertSingleExecutionFailureObservation(t, executor.ExecutionObservations(),
					app.ExecutionFailureDefinitivePreExecutionUnavailable, app.ExecutionObservationProviderError)
				assertExecutionObservationCount(t, executor.ExecutionObservations(), app.ExecutionObservationFailureClass,
					"capacity", app.ExecutionObservationObserved, 1)
			})
		}
	}
}

func TestExecutorSSEUsageOnlyAndNoEventTerminality(t *testing.T) {
	for _, stream := range []bool{true, false} {
		for _, test := range []struct {
			name     string
			payloads []string
			want     app.ExecutionFailureFact
			stage    app.ExecutionObservationStage
			kinds    []app.ExecutionEventKind
		}{
			{name: "no_event", payloads: []string{`{"response":{}}`}, want: app.ExecutionFailureAmbiguousTransport},
			{name: "usage_without_finish", payloads: []string{`{"response":{"usageMetadata":{"promptTokenCount":3}}}`}, want: app.ExecutionFailureResponseStarted, stage: app.ExecutionObservationMissingFinish, kinds: []app.ExecutionEventKind{app.ExecutionEventUsage}},
			{name: "usage_and_finish", payloads: []string{`{"response":{"usageMetadata":{"promptTokenCount":3}}}`, `{"response":{"candidates":[{"finishReason":"STOP"}]}}`}, kinds: []app.ExecutionEventKind{app.ExecutionEventUsage, app.ExecutionEventFinish}},
		} {
			name := test.name + "/collected"
			if stream {
				name = test.name + "/stream"
			}
			t.Run(name, func(t *testing.T) {
				executor, failure, events := executePostFinishSSE(t, personalKind, stream, nil, test.payloads, t.Context(), nil)
				if fact, _ := failure.Fact(); fact != test.want || failure.RecoveryClass() != app.ExecutionRecoveryNone {
					t.Fatalf("terminality failure = %s", fact)
				}
				wantKinds := test.kinds
				if !stream && test.want != "" {
					wantKinds = nil
				}
				assertNoToolPostFinishEvents(t, events, wantKinds)
				observed := app.ExecutionFailureFact("")
				if test.stage != "" {
					observed = app.ExecutionFailureAmbiguousTransport
				}
				assertSingleExecutionFailureObservation(t, executor.ExecutionObservations(), observed, test.stage)
				if test.want == "" {
					assertExecutionObservationCount(t, executor.ExecutionObservations(), app.ExecutionObservationResponseShape,
						app.ExecutionObservationEmptyNoParts, app.ExecutionObservationObserved, 1)
				}
			})
		}
	}
}

func TestExecutorSSEFrameAndReadFailuresPreserveCleanupAndObservation(t *testing.T) {
	oversize := "data: " + strings.Repeat(" ", maxSSEExecutionEventBytes/2) + "\n" +
		"data: " + strings.Repeat(" ", maxSSEExecutionEventBytes/2) + "\n\n"
	for _, started := range []bool{false, true} {
		for _, test := range []struct {
			name     string
			wire     string
			readFail bool
			stage    app.ExecutionObservationStage
		}{
			{name: "empty_data", wire: "data:\n\n", stage: app.ExecutionObservationStreamAborted},
			{name: "event_oversize", wire: oversize, stage: app.ExecutionObservationStreamAborted},
			{name: "invalid_json", wire: "data: {\n\n", stage: app.ExecutionObservationTranslateEvent},
			{name: "http_body_in_success_stream", wire: `{"error":{"code":503,"status":"UNAVAILABLE"}}`, stage: app.ExecutionObservationStreamAborted},
			{name: "read_error", readFail: true, stage: app.ExecutionObservationStreamAborted},
			{name: "undelimited_finish_before_read_error", wire: `data: {"response":{"candidates":[{"finishReason":"STOP"}]}}`, readFail: true, stage: app.ExecutionObservationStreamAborted},
		} {
			name := test.name + "/before_event"
			if started {
				name = test.name + "/after_event"
			}
			t.Run(name, func(t *testing.T) {
				account := executionTestAccount(t, personalKind, personalScope)
				request := executionTestRequest(t, "gemini", account, "gemini-read-failure", true, nil)
				wire := test.wire
				if started {
					wire = "data: " + `{"response":{"candidates":[{"content":{"parts":[{"text":"first"}]}}]}}` + "\n\n" + wire
				}
				var reader io.Reader = strings.NewReader(wire)
				if test.readFail {
					reader = io.MultiReader(reader, brokenExecutionBody{})
				}
				body := &countedExecutionBody{Reader: reader}
				transport, err := NewHTTPTransport(personalProjectRoundTrip(func(*http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: body}, nil
				}))
				if err != nil {
					t.Fatal(err)
				}
				executor := executionTestExecutor(t, account, transport)
				consumed := 0
				failure := executor.Execute(t.Context(), account, request, func(app.ExecutionEvent) error { consumed++; return nil })
				want, wantEvents := app.ExecutionFailureAmbiguousTransport, 0
				if started {
					want, wantEvents = app.ExecutionFailureResponseStarted, 1
				}
				if fact, _ := failure.Fact(); fact != want || consumed != wantEvents || body.closes != 1 {
					t.Fatalf("failure=%s events=%d closes=%d", fact, consumed, body.closes)
				}
				if failure.RecoveryClass() != app.ExecutionRecoveryNone {
					t.Fatal("ambiguous stream failure authorized recovery")
				}
				assertSingleExecutionFailureObservation(t, executor.ExecutionObservations(),
					app.ExecutionFailureAmbiguousTransport, test.stage)
			})
		}
	}
}

func TestExecutorSSEConsumerFailureStopsDeliveryAtEachEventKind(t *testing.T) {
	for _, stream := range []bool{true, false} {
		for _, kind := range []app.ExecutionEventKind{app.ExecutionEventContent, app.ExecutionEventUsage, app.ExecutionEventToolCall, app.ExecutionEventFinish} {
			name := fmt.Sprint(kind) + "/collected"
			if stream {
				name = fmt.Sprint(kind) + "/stream"
			}
			t.Run(name, func(t *testing.T) {
				account := executionTestAccount(t, personalKind, personalScope)
				request := executionTestRequest(t, "gemini", account, "gemini-consumer", stream, continuationTestTools(t))
				wire := "data: " + `{"response":{"candidates":[{"content":{"parts":[{"text":"first"},{"functionCall":{"name":"lookup_weather","args":{"city":"Istanbul"}}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3}}}` + "\n\n"
				body := &countedExecutionBody{Reader: strings.NewReader(wire)}
				transport, err := NewHTTPTransport(personalProjectRoundTrip(func(*http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: body}, nil
				}))
				if err != nil {
					t.Fatal(err)
				}
				executor := executionTestExecutor(t, account, transport)
				var kinds []app.ExecutionEventKind
				failure := executor.Execute(context.Background(), account, request, func(event app.ExecutionEvent) error {
					kinds = append(kinds, event.Kind())
					if event.Kind() == kind {
						return errors.New("SENTINEL_CONSUMER_STOP")
					}
					return nil
				})
				if fact, _ := failure.Fact(); fact != app.ExecutionFailureResponseStarted || failure.RecoveryClass() != app.ExecutionRecoveryNone {
					t.Fatalf("consumer failure = %s", fact)
				}
				order := []app.ExecutionEventKind{app.ExecutionEventContent, app.ExecutionEventUsage, app.ExecutionEventToolCall, app.ExecutionEventFinish}
				for i, got := range kinds {
					if i >= len(order) || got != order[i] {
						t.Fatal("consumer event order changed")
					}
				}
				if len(kinds) == 0 || kinds[len(kinds)-1] != kind || body.closes != 1 {
					t.Fatal("consumer stop was ignored or body was not closed exactly once")
				}
				assertSingleExecutionFailureObservation(t, executor.ExecutionObservations(),
					app.ExecutionFailureResponseStarted, app.ExecutionObservationConsumer)
			})
		}
	}
}
