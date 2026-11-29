package googlegemini

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
)

func TestPersonalStreamingToolPostFinishEventsAreBoundedObservedAndTolerated(t *testing.T) {
	toolFinish := personalPostFinishToolChunk("lookup_weather")
	lateContent := `{"response":{"candidates":[{"content":{"parts":[{"text":"SENTINEL_LATE_CONTENT"}]}}]}}`
	lateUsage := `{"response":{"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":2}}}`
	duplicateFinish := `{"response":{"candidates":[{"finishReason":"STOP"}]}}`
	noEvent := `{"response":{"candidates":[{"content":{"parts":[{"thought":true,"text":"SENTINEL_THOUGHT"}]}}]}}`
	payloads := []string{lateContent, lateUsage, duplicateFinish, noEvent}

	executor, failure, events := executePostFinishSSE(
		t,
		personalKind,
		true,
		continuationTestTools(t),
		append([]string{toolFinish}, payloads...),
		context.Background(),
		nil,
	)
	if fact, present := failure.Fact(); present {
		t.Fatalf("post-finish tolerance failure = %q", fact)
	}
	assertPostFinishEvents(t, events, []app.ExecutionEventKind{
		app.ExecutionEventToolCall,
		app.ExecutionEventFinish,
		app.ExecutionEventUsage,
	})

	snapshot := executor.ExecutionObservations()
	if snapshot.Validate() != nil {
		t.Fatal("execution observation snapshot is invalid")
	}
	wantBytes := uint64(0)
	for _, payload := range payloads {
		wantBytes += uint64(len(payload))
	}
	assertExecutionObservationCount(t, snapshot, app.ExecutionObservationPersonalPostFinish,
		app.ExecutionObservationResponses, app.ExecutionObservationObserved, 1)
	assertExecutionObservationCount(t, snapshot, app.ExecutionObservationPersonalPostFinish,
		app.ExecutionObservationChunks, app.ExecutionObservationObserved, 4)
	assertExecutionObservationCount(t, snapshot, app.ExecutionObservationPersonalPostFinish,
		app.ExecutionObservationBytes, app.ExecutionObservationObserved, wantBytes)
	assertExecutionObservationCount(t, snapshot, app.ExecutionObservationPersonalPostFinish,
		app.ExecutionObservationContentDropped, app.ExecutionObservationTolerated, 1)
	assertExecutionObservationCount(t, snapshot, app.ExecutionObservationPersonalPostFinish,
		app.ExecutionObservationUsageForwarded, app.ExecutionObservationTolerated, 1)
	assertExecutionObservationCount(t, snapshot, app.ExecutionObservationPersonalPostFinish,
		app.ExecutionObservationDuplicateFinishDropped, app.ExecutionObservationTolerated, 1)
	assertExecutionObservationCount(t, snapshot, app.ExecutionObservationPersonalPostFinish,
		app.ExecutionObservationNoEvent, app.ExecutionObservationTolerated, 1)
	encoded, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "SENTINEL") {
		t.Fatal("execution observations retained provider payload content")
	}
}

func TestPersonalPostFinishToleranceStopsAtExactBudgetsWithoutFailure(t *testing.T) {
	t.Run("chunk budget", func(t *testing.T) {
		payloads := []string{personalPostFinishToolChunk("lookup_weather")}
		for index := 0; index < maxPersonalPostFinishChunks; index++ {
			payloads = append(payloads,
				`{"response":{"candidates":[{"content":{"parts":[{"text":"late"}]}}]}}`,
			)
		}
		payloads = append(payloads, `{malformed-after-budget`)
		executor, failure, events := executePostFinishSSE(
			t, personalKind, true, continuationTestTools(t), payloads, context.Background(), nil,
		)
		if fact, present := failure.Fact(); present {
			t.Fatalf("chunk-budget response failed: %q", fact)
		}
		assertPostFinishEvents(t, events, []app.ExecutionEventKind{
			app.ExecutionEventToolCall, app.ExecutionEventFinish,
		})
		snapshot := executor.ExecutionObservations()
		assertExecutionObservationCount(t, snapshot, app.ExecutionObservationPersonalPostFinish,
			app.ExecutionObservationChunks, app.ExecutionObservationObserved, maxPersonalPostFinishChunks)
		assertExecutionObservationCount(t, snapshot, app.ExecutionObservationPersonalPostFinish,
			app.ExecutionObservationContentDropped, app.ExecutionObservationTolerated, maxPersonalPostFinishChunks)
		assertExecutionObservationCount(t, snapshot, app.ExecutionObservationPersonalPostFinish,
			app.ExecutionObservationBudgetExhausted, app.ExecutionObservationBoundedStop, 1)
	})

	t.Run("byte budget", func(t *testing.T) {
		prefix := `{"response":{"candidates":[{"content":{"parts":[{"text":"`
		suffix := `"}]}}]}}`
		if len(prefix)+len(suffix) >= maxPersonalPostFinishBytes {
			t.Fatal("test payload envelope exceeds byte budget")
		}
		exact := prefix + strings.Repeat("x", maxPersonalPostFinishBytes-len(prefix)-len(suffix)) + suffix
		if len(exact) != maxPersonalPostFinishBytes {
			t.Fatal("test payload did not reach exact byte budget")
		}
		executor, failure, events := executePostFinishSSE(
			t,
			personalKind,
			true,
			continuationTestTools(t),
			[]string{personalPostFinishToolChunk("lookup_weather"), exact, `{malformed-after-budget`},
			context.Background(),
			nil,
		)
		if fact, present := failure.Fact(); present {
			t.Fatalf("byte-budget response failed: %q", fact)
		}
		assertPostFinishEvents(t, events, []app.ExecutionEventKind{
			app.ExecutionEventToolCall, app.ExecutionEventFinish,
		})
		snapshot := executor.ExecutionObservations()
		assertExecutionObservationCount(t, snapshot, app.ExecutionObservationPersonalPostFinish,
			app.ExecutionObservationBytes, app.ExecutionObservationObserved, maxPersonalPostFinishBytes)
		assertExecutionObservationCount(t, snapshot, app.ExecutionObservationPersonalPostFinish,
			app.ExecutionObservationBudgetExhausted, app.ExecutionObservationBoundedStop, 1)
	})

	t.Run("over-budget tool remains fatal", func(t *testing.T) {
		oversizedTool := `{"response":{"candidates":[{"content":{"parts":[{"functionCall":{` +
			`"name":"lookup_weather","args":{"city":"` +
			strings.Repeat("x", maxPersonalPostFinishBytes) + `"}}}]}}]}}`
		executor, failure, _ := executePostFinishSSE(
			t,
			personalKind,
			true,
			continuationTestTools(t),
			[]string{personalPostFinishToolChunk("lookup_weather"), oversizedTool},
			context.Background(),
			nil,
		)
		if fact, _ := failure.Fact(); fact != app.ExecutionFailureResponseStarted {
			t.Fatalf("over-budget tool failure = %q", fact)
		}
		snapshot := executor.ExecutionObservations()
		assertExecutionObservationCount(t, snapshot, app.ExecutionObservationPersonalPostFinish,
			app.ExecutionObservationToolRejected, app.ExecutionObservationRejected, 1)
		assertExecutionObservationCount(t, snapshot, app.ExecutionObservationInternalFailure,
			app.ExecutionObservationFact(app.ExecutionFailureAmbiguousTransport),
			app.ExecutionObservationPostFinishTool, 1)
		assertExecutionObservationAbsent(t, snapshot, app.ExecutionObservationPersonalPostFinish,
			app.ExecutionObservationBudgetExhausted, app.ExecutionObservationBoundedStop)
	})
}

func TestPostFinishToolAndStartedFailureRetainIntrinsicClassification(t *testing.T) {
	t.Run("pre-finish translation", func(t *testing.T) {
		executor, failure, _ := executePostFinishSSE(
			t,
			personalKind,
			true,
			continuationTestTools(t),
			[]string{
				`{"response":{"candidates":[{"content":{"parts":[{"text":"started"}]}}]}}`,
				`{malformed-before-finish`,
			},
			context.Background(),
			nil,
		)
		if fact, _ := failure.Fact(); fact != app.ExecutionFailureResponseStarted {
			t.Fatalf("public pre-finish translation failure = %q", fact)
		}
		assertExecutionObservationCount(t, executor.ExecutionObservations(),
			app.ExecutionObservationInternalFailure,
			app.ExecutionObservationFact(app.ExecutionFailureAmbiguousTransport),
			app.ExecutionObservationTranslateEvent,
			1,
		)
	})

	t.Run("post-finish declared tool", func(t *testing.T) {
		executor, failure, _ := executePostFinishSSE(
			t,
			personalKind,
			true,
			continuationTestTools(t),
			[]string{
				personalPostFinishToolChunk("lookup_weather"),
				personalPostFinishToolChunkWithoutFinish("lookup_weather"),
			},
			context.Background(),
			nil,
		)
		if fact, _ := failure.Fact(); fact != app.ExecutionFailureResponseStarted {
			t.Fatalf("public post-finish tool failure = %q", fact)
		}
		snapshot := executor.ExecutionObservations()
		assertExecutionObservationCount(t, snapshot, app.ExecutionObservationPersonalPostFinish,
			app.ExecutionObservationToolRejected, app.ExecutionObservationRejected, 1)
		assertExecutionObservationCount(t, snapshot, app.ExecutionObservationInternalFailure,
			app.ExecutionObservationFact(app.ExecutionFailureAmbiguousTransport),
			app.ExecutionObservationPostFinishTool, 1)
	})

	t.Run("started undeclared tool", func(t *testing.T) {
		executor, failure, _ := executePostFinishSSE(
			t,
			personalKind,
			true,
			continuationTestTools(t),
			[]string{
				`{"response":{"candidates":[{"content":{"parts":[{"text":"started"}]}}]}}`,
				personalPostFinishToolChunkWithoutFinish("undeclared_tool"),
			},
			context.Background(),
			nil,
		)
		if fact, _ := failure.Fact(); fact != app.ExecutionFailureResponseStarted {
			t.Fatalf("public undeclared-tool failure = %q", fact)
		}
		assertExecutionObservationCount(t, executor.ExecutionObservations(),
			app.ExecutionObservationInternalFailure,
			app.ExecutionObservationFact(app.ExecutionFailureAmbiguousTransport),
			app.ExecutionObservationUndeclaredTool,
			1,
		)
	})

	t.Run("post-finish translation", func(t *testing.T) {
		executor, failure, _ := executePostFinishSSE(
			t,
			personalKind,
			true,
			continuationTestTools(t),
			[]string{
				personalPostFinishToolChunk("lookup_weather"),
				`{malformed-after-finish`,
			},
			context.Background(),
			nil,
		)
		if fact, _ := failure.Fact(); fact != app.ExecutionFailureResponseStarted {
			t.Fatalf("public post-finish translation failure = %q", fact)
		}
		snapshot := executor.ExecutionObservations()
		assertExecutionObservationCount(t, snapshot, app.ExecutionObservationPersonalPostFinish,
			app.ExecutionObservationTranslationRejected, app.ExecutionObservationRejected, 1)
		assertExecutionObservationCount(t, snapshot, app.ExecutionObservationInternalFailure,
			app.ExecutionObservationFact(app.ExecutionFailureAmbiguousTransport),
			app.ExecutionObservationTranslateEvent, 1)
	})

	t.Run("post-finish provider error", func(t *testing.T) {
		executor, failure, _ := executePostFinishSSE(
			t,
			personalKind,
			true,
			continuationTestTools(t),
			[]string{
				personalPostFinishToolChunk("lookup_weather"),
				`{"response":{"error":{"code":429,"status":"RESOURCE_EXHAUSTED",` +
					`"message":"SENTINEL_PRIVATE_PROVIDER_ERROR"}}}`,
			},
			context.Background(),
			nil,
		)
		if fact, _ := failure.Fact(); fact != app.ExecutionFailureResponseStarted {
			t.Fatalf("public post-finish provider failure = %q", fact)
		}
		snapshot := executor.ExecutionObservations()
		assertExecutionObservationCount(t, snapshot, app.ExecutionObservationPersonalPostFinish,
			app.ExecutionObservationProviderErrorRejected, app.ExecutionObservationRejected, 1)
		assertExecutionObservationCount(t, snapshot, app.ExecutionObservationInternalFailure,
			app.ExecutionObservationFact(app.ExecutionFailureRateLimited),
			app.ExecutionObservationProviderError, 1)
		encoded, err := json.Marshal(snapshot)
		if err != nil || strings.Contains(string(encoded), "SENTINEL") {
			t.Fatal("provider detail entered the execution observations")
		}
	})
}

func TestPersonalPostFinishMissingFinishAndCancellationRemainFatal(t *testing.T) {
	t.Run("missing finish", func(t *testing.T) {
		executor, failure, _ := executePostFinishSSE(
			t,
			personalKind,
			true,
			continuationTestTools(t),
			[]string{personalPostFinishToolChunkWithoutFinish("lookup_weather")},
			context.Background(),
			nil,
		)
		if fact, _ := failure.Fact(); fact != app.ExecutionFailureResponseStarted {
			t.Fatalf("missing-finish failure = %q", fact)
		}
		assertNoObservationKind(t, executor.ExecutionObservations(), app.ExecutionObservationPersonalPostFinish)
		assertExecutionObservationCount(t, executor.ExecutionObservations(),
			app.ExecutionObservationInternalFailure,
			app.ExecutionObservationFact(app.ExecutionFailureAmbiguousTransport),
			app.ExecutionObservationMissingFinish,
			1,
		)
	})

	t.Run("cancel after finish", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		executor, failure, _ := executePostFinishSSE(
			t,
			personalKind,
			true,
			continuationTestTools(t),
			[]string{
				personalPostFinishToolChunk("lookup_weather"),
				`{"response":{"candidates":[{"content":{"parts":[{"text":"late"}]}}]}}`,
			},
			ctx,
			func(event app.ExecutionEvent) {
				if event.Kind() == app.ExecutionEventFinish {
					cancel()
				}
			},
		)
		if fact, _ := failure.Fact(); fact != app.ExecutionFailureResponseStarted {
			t.Fatalf("post-finish cancellation failure = %q", fact)
		}
		assertExecutionObservationCount(t, executor.ExecutionObservations(),
			app.ExecutionObservationInternalFailure,
			app.ExecutionObservationFact(app.ExecutionFailureResponseStarted),
			app.ExecutionObservationContext,
			1,
		)
	})
}

func executePostFinishSSE(
	t *testing.T,
	kind string,
	stream bool,
	tools []app.ToolDeclaration,
	payloads []string,
	ctx context.Context,
	afterEvent func(app.ExecutionEvent),
) (*Executor, app.ExecutionFailure, []app.ExecutionEvent) {
	t.Helper()
	scope := personalScope
	upstream := "gemini-post-finish"
	if kind != personalKind {
		scope = "project-post-finish"
		upstream = "publishers/google/models/gemini-post-finish"
	}
	account := executionTestAccount(t, kind, scope)
	request := executionTestRequest(t, "gemini", account, upstream, stream, tools)
	body := ""
	for _, payload := range payloads {
		body += "data: " + payload + "\n\n"
	}
	transport, err := NewHTTPTransport(roundTripFunc(func(request *http.Request) (*http.Response, error) {
		if kind == personalKind && request.URL.String() == personalLoadCodeAssistEndpoint {
			return response(http.StatusOK, `{"cloudaicompanionProject":"personal-project"}`), nil
		}
		return response(http.StatusOK, body), nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	executor := executionTestExecutor(t, account, transport)
	events := make([]app.ExecutionEvent, 0)
	failure := executor.Execute(ctx, account, request, func(event app.ExecutionEvent) error {
		events = append(events, event)
		if afterEvent != nil {
			afterEvent(event)
		}
		return nil
	})
	return executor, failure, events
}

func personalPostFinishToolChunk(name string) string {
	return `{"response":{"candidates":[{"content":{"parts":[{"functionCall":{"name":"` + name +
		`","args":{"city":"Istanbul"}}}]},"finishReason":"STOP"}]}}`
}

func personalPostFinishToolChunkWithoutFinish(name string) string {
	return `{"response":{"candidates":[{"content":{"parts":[{"functionCall":{"name":"` + name +
		`","args":{"city":"Istanbul"}}}]}}]}}`
}

func assertPostFinishEvents(t *testing.T, events []app.ExecutionEvent, want []app.ExecutionEventKind) {
	t.Helper()
	if len(events) != len(want) {
		t.Fatalf("event count = %d, want %d", len(events), len(want))
	}
	for index := range want {
		if events[index].Kind() != want[index] {
			t.Fatalf("event[%d] = %q, want %q", index, events[index].Kind(), want[index])
		}
	}
	if len(events) < 2 {
		return
	}
	if finish, present := events[1].Finish(); !present || finish != app.ExecutionFinishToolCalls {
		t.Fatalf("tool finish = (%q, %v)", finish, present)
	}
}

func assertExecutionObservationCount(
	t *testing.T,
	snapshot app.ExecutionObservationSnapshot,
	kind app.ExecutionObservationKind,
	fact app.ExecutionObservationFact,
	stage app.ExecutionObservationStage,
	want uint64,
) {
	t.Helper()
	for _, count := range snapshot.Counts {
		if count.Kind == kind && count.Fact == fact && count.Stage == stage {
			if count.Count != want {
				t.Fatalf("observation %s/%s/%s = %d, want %d", kind, fact, stage, count.Count, want)
			}
			return
		}
	}
	t.Fatalf("observation %s/%s/%s missing", kind, fact, stage)
}

func assertExecutionObservationAbsent(
	t *testing.T,
	snapshot app.ExecutionObservationSnapshot,
	kind app.ExecutionObservationKind,
	fact app.ExecutionObservationFact,
	stage app.ExecutionObservationStage,
) {
	t.Helper()
	for _, count := range snapshot.Counts {
		if count.Kind == kind && count.Fact == fact && count.Stage == stage {
			t.Fatalf("unexpected observation %s/%s/%s = %d", kind, fact, stage, count.Count)
		}
	}
}

func assertNoObservationKind(
	t *testing.T,
	snapshot app.ExecutionObservationSnapshot,
	kind app.ExecutionObservationKind,
) {
	t.Helper()
	for _, count := range snapshot.Counts {
		if count.Kind == kind {
			t.Fatalf("unexpected %s observation: %#v", kind, count)
		}
	}
}
