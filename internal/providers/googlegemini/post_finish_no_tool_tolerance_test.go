package googlegemini

import (
	"context"
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
)

func assertNoToolPostFinishEvents(t *testing.T, events []app.ExecutionEvent, want []app.ExecutionEventKind) {
	t.Helper()
	if len(events) != len(want) {
		t.Fatalf("event count = %d, want %d", len(events), len(want))
	}
	for index := range want {
		if events[index].Kind() != want[index] {
			t.Fatalf("event[%d] = %q, want %q", index, events[index].Kind(), want[index])
		}
	}
	if len(events) >= 2 {
		if finish, present := events[1].Finish(); !present || finish != app.ExecutionFinishStop {
			t.Fatalf("expected finish STOP, got: (%q, %v)", finish, present)
		}
	}
}

// Test 1: TestPersonalNoToolStreamPostFinishUsageTolerated
// Personal + stream=true, no declared tools.
// SSE sequence: content chunk -> finish chunk -> trailing usage chunk.
// Expected: err == nil, usage forwarded downstream, personal_post_finish/usage_forwarded == 1,
// event_translation_post_finish == 0.
func TestPersonalNoToolStreamPostFinishUsageTolerated(t *testing.T) {
	contentChunk := `{"response":{"candidates":[{"content":{"parts":[{"text":"Hello world"}]}}]}}`
	finishChunk := `{"response":{"candidates":[{"finishReason":"STOP"}]}}`
	trailingUsage := `{"response":{"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5}}}`

	executor, failure, events := executePostFinishSSE(
		t,
		personalKind,
		true,
		nil,
		[]string{contentChunk, finishChunk, trailingUsage},
		context.Background(),
		nil,
	)

	if fact, present := failure.Fact(); present {
		t.Fatalf("expected no failure, got fact: %q", fact)
	}

	assertNoToolPostFinishEvents(t, events, []app.ExecutionEventKind{
		app.ExecutionEventContent,
		app.ExecutionEventFinish,
		app.ExecutionEventUsage,
	})

	snapshot := executor.ExecutionObservations()
	if err := snapshot.Validate(); err != nil {
		t.Fatalf("invalid snapshot: %v", err)
	}

	assertExecutionObservationCount(t, snapshot, app.ExecutionObservationPersonalPostFinish,
		app.ExecutionObservationUsageForwarded, app.ExecutionObservationTolerated, 1)
	assertExecutionObservationCount(t, snapshot, app.ExecutionObservationPersonalPostFinish,
		app.ExecutionObservationResponses, app.ExecutionObservationObserved, 1)
	assertExecutionObservationCount(t, snapshot, app.ExecutionObservationPersonalPostFinish,
		app.ExecutionObservationChunks, app.ExecutionObservationObserved, 1)

	// Ensure event_translation_post_finish was NOT incremented
	for _, count := range snapshot.Counts {
		if count.Stage == app.ExecutionObservationEventTranslationPostFinish {
			t.Fatal("event_translation_post_finish should not be recorded for tolerated no-tool post-finish usage")
		}
	}
}

// Test 2: TestPersonalNoToolStreamPostFinishDuplicateFinishDropped
// Personal + stream=true, no tools.
// Trailing chunk carries a duplicate finish event.
// Expected: err == nil, personal_post_finish/duplicate_finish_dropped == 1, duplicate finish not forwarded,
// all internal failure counts == 0.
func TestPersonalNoToolStreamPostFinishDuplicateFinishDropped(t *testing.T) {
	contentChunk := `{"response":{"candidates":[{"content":{"parts":[{"text":"Hello world"}]}}]}}`
	finishChunk := `{"response":{"candidates":[{"finishReason":"STOP"}]}}`
	duplicateFinish := `{"response":{"candidates":[{"finishReason":"STOP"}]}}`

	executor, failure, events := executePostFinishSSE(
		t,
		personalKind,
		true,
		nil,
		[]string{contentChunk, finishChunk, duplicateFinish},
		context.Background(),
		nil,
	)

	if fact, present := failure.Fact(); present {
		t.Fatalf("expected no failure, got fact: %q", fact)
	}

	// Downstream must only receive 1 content and 1 finish event
	assertNoToolPostFinishEvents(t, events, []app.ExecutionEventKind{
		app.ExecutionEventContent,
		app.ExecutionEventFinish,
	})

	snapshot := executor.ExecutionObservations()
	if err := snapshot.Validate(); err != nil {
		t.Fatalf("invalid snapshot: %v", err)
	}

	assertExecutionObservationCount(t, snapshot, app.ExecutionObservationPersonalPostFinish,
		app.ExecutionObservationDuplicateFinishDropped, app.ExecutionObservationTolerated, 1)

	// All internal failure counts must be 0
	for _, count := range snapshot.Counts {
		if count.Kind == app.ExecutionObservationInternalFailure {
			t.Fatalf("unexpected internal failure recorded: %v", count)
		}
	}
}

// Test 3: TestPersonalNoToolStreamPostFinishToolEventStillRejected
// Personal + stream=true. Turn produces pure text finish, but trailing chunk carries a tool event.
// Expected: executionInternalFailurePostFinishTool leg recorded, fail-closed preserved,
// event_translation_post_finish == 0.
func TestPersonalNoToolStreamPostFinishToolEventStillRejected(t *testing.T) {
	contentChunk := `{"response":{"candidates":[{"content":{"parts":[{"text":"Hello world"}]}}]}}`
	finishChunk := `{"response":{"candidates":[{"finishReason":"STOP"}]}}`
	trailingTool := personalPostFinishToolChunkWithoutFinish("lookup_weather")

	executor, failure, events := executePostFinishSSE(
		t,
		personalKind,
		true,
		continuationTestTools(t),
		[]string{contentChunk, finishChunk, trailingTool},
		context.Background(),
		nil,
	)

	if fact, present := failure.Fact(); !present || fact != app.ExecutionFailureResponseStarted {
		t.Fatalf("want fact %s, got present=%v fact=%s", app.ExecutionFailureResponseStarted, present, fact)
	}

	assertNoToolPostFinishEvents(t, events, []app.ExecutionEventKind{
		app.ExecutionEventContent,
		app.ExecutionEventFinish,
	})

	snapshot := executor.ExecutionObservations()
	if err := snapshot.Validate(); err != nil {
		t.Fatalf("invalid snapshot: %v", err)
	}

	assertExecutionObservationCount(t, snapshot, app.ExecutionObservationPersonalPostFinish,
		app.ExecutionObservationToolRejected, app.ExecutionObservationRejected, 1)

	foundPostFinishToolLeg := false
	for _, count := range snapshot.Counts {
		if count.Kind == app.ExecutionObservationInternalFailure &&
			count.Stage == app.ExecutionObservationPostFinishTool {
			foundPostFinishToolLeg = true
		}
		if count.Stage == app.ExecutionObservationEventTranslationPostFinish {
			t.Fatal("event_translation_post_finish should not be recorded when post-finish tool is rejected")
		}
	}
	if !foundPostFinishToolLeg {
		t.Fatalf("expected post_finish_tool internal failure leg, got: %v", snapshot.Counts)
	}
}

// Test 4: TestPersonalNoToolStreamPostFinishBudgetBounded
// Personal + stream=true, no tools.
// 9 trailing content chunks after finish.
// Expected: exact 8 tolerated, budget stop, no execution failure.
func TestPersonalNoToolStreamPostFinishBudgetBounded(t *testing.T) {
	payloads := []string{
		`{"response":{"candidates":[{"content":{"parts":[{"text":"Hello"}]}}]}}`,
		`{"response":{"candidates":[{"finishReason":"STOP"}]}}`,
	}
	for i := 0; i < maxPersonalPostFinishChunks+1; i++ {
		payloads = append(payloads, `{"response":{"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1}}}`)
	}

	executor, failure, events := executePostFinishSSE(
		t,
		personalKind,
		true,
		nil,
		payloads,
		context.Background(),
		nil,
	)

	if fact, present := failure.Fact(); present {
		t.Fatalf("expected clean completion within bounded budget, got failure fact: %q", fact)
	}

	if len(events) < 2 {
		t.Fatalf("expected at least content and finish events, got %d", len(events))
	}

	snapshot := executor.ExecutionObservations()
	assertExecutionObservationCount(t, snapshot, app.ExecutionObservationPersonalPostFinish,
		app.ExecutionObservationChunks, app.ExecutionObservationObserved, maxPersonalPostFinishChunks)
	assertExecutionObservationCount(t, snapshot, app.ExecutionObservationPersonalPostFinish,
		app.ExecutionObservationUsageForwarded, app.ExecutionObservationTolerated, maxPersonalPostFinishChunks)
	assertExecutionObservationCount(t, snapshot, app.ExecutionObservationPersonalPostFinish,
		app.ExecutionObservationBudgetExhausted, app.ExecutionObservationBoundedStop, 1)
}

// Test 5: TestPersonalToolStreamPostFinishUnchanged
// Regression lock: Personal tool stream path tolerates trailing post-finish usage.
func TestPersonalToolStreamPostFinishUnchanged(t *testing.T) {
	toolFinish := personalPostFinishToolChunk("lookup_weather")
	lateUsage := `{"response":{"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":2}}}`

	executor, failure, events := executePostFinishSSE(
		t,
		personalKind,
		true,
		continuationTestTools(t),
		[]string{toolFinish, lateUsage},
		context.Background(),
		nil,
	)

	if fact, present := failure.Fact(); present {
		t.Fatalf("expected no failure on tool post-finish usage, got: %q", fact)
	}

	assertPostFinishEvents(t, events, []app.ExecutionEventKind{
		app.ExecutionEventToolCall,
		app.ExecutionEventFinish,
		app.ExecutionEventUsage,
	})

	snapshot := executor.ExecutionObservations()
	assertExecutionObservationCount(t, snapshot, app.ExecutionObservationPersonalPostFinish,
		app.ExecutionObservationUsageForwarded, app.ExecutionObservationTolerated, 1)
}

// Test 7: TestPersonalNoToolStreamPostFinishContentDropped
//
// Intentional behavior: on the no-tool path, post-finish content is silently
// dropped (recorded under the content_dropped observation counter), while
// trailing usage-only chunks are tolerated. This test pins that contract.
func TestPersonalNoToolStreamPostFinishContentDropped(t *testing.T) {
	contentChunk := `{"response":{"candidates":[{"content":{"parts":[{"text":"answer"}]},"finishReason":"STOP"}]}}`
	lateContent := `{"response":{"candidates":[{"content":{"parts":[{"text":"late"}]}}]}}`

	executor, failure, events := executePostFinishSSE(
		t,
		personalKind,
		true,
		nil,
		[]string{contentChunk, lateContent},
		context.Background(),
		nil,
	)

	if fact, present := failure.Fact(); present {
		t.Fatalf("expected no failure, got fact: %q", fact)
	}

	// Verify events: only 1 content ("answer") and 1 finish ("STOP"), "late" must NOT be delivered
	assertNoToolPostFinishEvents(t, events, []app.ExecutionEventKind{
		app.ExecutionEventContent,
		app.ExecutionEventFinish,
	})

	for _, event := range events {
		if content, present := event.Content(); present {
			if strings.Contains(string(content), "late") {
				t.Fatalf("trailing late content was delivered downstream: %s", string(content))
			}
		}
	}

	snapshot := executor.ExecutionObservations()
	if err := snapshot.Validate(); err != nil {
		t.Fatalf("invalid snapshot: %v", err)
	}

	assertExecutionObservationCount(t, snapshot, app.ExecutionObservationPersonalPostFinish,
		app.ExecutionObservationContentDropped, app.ExecutionObservationTolerated, 1)
	assertExecutionObservationCount(t, snapshot, app.ExecutionObservationPersonalPostFinish,
		app.ExecutionObservationResponses, app.ExecutionObservationObserved, 1)
	assertExecutionObservationCount(t, snapshot, app.ExecutionObservationPersonalPostFinish,
		app.ExecutionObservationChunks, app.ExecutionObservationObserved, 1)

	// All internal failure counts must be 0
	for _, count := range snapshot.Counts {
		if count.Kind == app.ExecutionObservationInternalFailure {
			t.Fatalf("unexpected internal failure recorded: %v", count)
		}
	}
}
