package googlegemini

import (
	"context"
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
)

func assertEventKinds(t *testing.T, events []app.ExecutionEvent, want []app.ExecutionEventKind) {
	t.Helper()
	if len(events) != len(want) {
		t.Fatalf("event count = %d, want %d", len(events), len(want))
	}
	for index := range want {
		if events[index].Kind() != want[index] {
			t.Fatalf("event[%d] = %q, want %q", index, events[index].Kind(), want[index])
		}
	}
}

// Test 1: TestPersonalNonStreamPostFinishUsageTolerated
// Personal, stream=false (collector path).
// SSE: content -> finish -> trailing usage frame.
// Expected: err == nil, usage forwarded to client, personal_post_finish/usage_forwarded +1,
// event_translation_post_finish 0.
func TestPersonalNonStreamPostFinishUsageTolerated(t *testing.T) {
	contentChunk := `{"response":{"candidates":[{"content":{"parts":[{"text":"Hello non-stream"}]}}]}}`
	finishChunk := `{"response":{"candidates":[{"finishReason":"STOP"}]}}`
	trailingUsage := `{"response":{"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":6}}}`

	executor, failure, events := executePostFinishSSE(
		t,
		personalKind,
		false,
		nil,
		[]string{contentChunk, finishChunk, trailingUsage},
		context.Background(),
		nil,
	)

	if fact, present := failure.Fact(); present {
		t.Fatalf("expected no failure, got fact: %q", fact)
	}

	assertEventKinds(t, events, []app.ExecutionEventKind{
		app.ExecutionEventContent,
		app.ExecutionEventFinish,
		app.ExecutionEventUsage,
	})

	if content, ok := events[0].Content(); !ok || string(content) != "Hello non-stream" {
		t.Fatalf("expected content 'Hello non-stream', got: (%q, %v)", string(content), ok)
	}
	if finish, ok := events[1].Finish(); !ok || finish != app.ExecutionFinishStop {
		t.Fatalf("expected finish STOP, got: (%q, %v)", finish, ok)
	}
	if usage, ok := events[2].Usage(); !ok || usage.InputTokens() != 12 || usage.OutputTokens() != 6 {
		t.Fatalf("expected usage (12, 6), got: (%+v, %v)", usage, ok)
	}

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
			t.Fatal("event_translation_post_finish should not be recorded for tolerated non-stream post-finish usage")
		}
	}
}

// Test 2: TestPersonalNonStreamPostFinishContentDropped
// Personal, stream=false. Trailing frame carries content.
// Expected: failure absent, content_dropped +1, trailing text not delivered, error counts == 0.
func TestPersonalNonStreamPostFinishContentDropped(t *testing.T) {
	contentChunk := `{"response":{"candidates":[{"content":{"parts":[{"text":"Hello non-stream"}]},"finishReason":"STOP"}]}}`
	lateContent := `{"response":{"candidates":[{"content":{"parts":[{"text":"SENTINEL_NON_STREAM_LATE_CONTENT"}]}}]}}`

	executor, failure, events := executePostFinishSSE(
		t,
		personalKind,
		false,
		nil,
		[]string{contentChunk, lateContent},
		context.Background(),
		nil,
	)

	if fact, present := failure.Fact(); present {
		t.Fatalf("expected no failure, got fact: %q", fact)
	}

	assertEventKinds(t, events, []app.ExecutionEventKind{
		app.ExecutionEventContent,
		app.ExecutionEventFinish,
	})

	for _, event := range events {
		if content, present := event.Content(); present {
			if strings.Contains(string(content), "SENTINEL_NON_STREAM_LATE_CONTENT") {
				t.Fatalf("trailing late content was delivered downstream in non-stream mode: %s", string(content))
			}
		}
	}

	snapshot := executor.ExecutionObservations()
	if err := snapshot.Validate(); err != nil {
		t.Fatalf("invalid snapshot: %v", err)
	}

	assertExecutionObservationCount(t, snapshot, app.ExecutionObservationPersonalPostFinish,
		app.ExecutionObservationContentDropped, app.ExecutionObservationTolerated, 1)

	for _, count := range snapshot.Counts {
		if count.Kind == app.ExecutionObservationInternalFailure {
			t.Fatalf("unexpected internal failure recorded: %v", count)
		}
	}
}

// Test 3: TestPersonalNonStreamPostFinishDuplicateFinishDropped
// Personal, stream=false. Trailing frame carries duplicate finish.
// Expected: failure absent, duplicate_finish_dropped +1, error counts == 0.
func TestPersonalNonStreamPostFinishDuplicateFinishDropped(t *testing.T) {
	contentChunk := `{"response":{"candidates":[{"content":{"parts":[{"text":"Hello non-stream"}]},"finishReason":"STOP"}]}}`
	duplicateFinish := `{"response":{"candidates":[{"finishReason":"STOP"}]}}`

	executor, failure, events := executePostFinishSSE(
		t,
		personalKind,
		false,
		nil,
		[]string{contentChunk, duplicateFinish},
		context.Background(),
		nil,
	)

	if fact, present := failure.Fact(); present {
		t.Fatalf("expected no failure, got fact: %q", fact)
	}

	assertEventKinds(t, events, []app.ExecutionEventKind{
		app.ExecutionEventContent,
		app.ExecutionEventFinish,
	})

	snapshot := executor.ExecutionObservations()
	if err := snapshot.Validate(); err != nil {
		t.Fatalf("invalid snapshot: %v", err)
	}

	assertExecutionObservationCount(t, snapshot, app.ExecutionObservationPersonalPostFinish,
		app.ExecutionObservationDuplicateFinishDropped, app.ExecutionObservationTolerated, 1)

	for _, count := range snapshot.Counts {
		if count.Kind == app.ExecutionObservationInternalFailure {
			t.Fatalf("unexpected internal failure recorded: %v", count)
		}
	}
}

// Test 4: TestPersonalNonStreamPostFinishToolEventStillRejected
// Personal, stream=false. Trailing frame carries tool event.
// Expected: post_finish_tool leg recorded, fail-closed preserved.
func TestPersonalNonStreamPostFinishToolEventStillRejected(t *testing.T) {
	contentChunk := `{"response":{"candidates":[{"content":{"parts":[{"text":"Hello non-stream"}]},"finishReason":"STOP"}]}}`
	trailingTool := personalPostFinishToolChunkWithoutFinish("lookup_weather")

	executor, failure, events := executePostFinishSSE(
		t,
		personalKind,
		false,
		continuationTestTools(t),
		[]string{contentChunk, trailingTool},
		context.Background(),
		nil,
	)

	if fact, present := failure.Fact(); !present || fact != app.ExecutionFailureResponseStarted {
		t.Fatalf("want fact %s, got present=%v fact=%s", app.ExecutionFailureResponseStarted, present, fact)
	}

	// In non-stream mode with failure, collector events are not flushed
	if len(events) != 0 {
		t.Fatalf("expected 0 events flushed on non-stream failure, got %d", len(events))
	}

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

// Test 5: TestPersonalNonStreamPostFinishBudgetBounded
// Personal, stream=false. 9 trailing frames.
// Expected: exact 8 tolerated, budget stop, execution failure absent.
func TestPersonalNonStreamPostFinishBudgetBounded(t *testing.T) {
	payloads := []string{
		`{"response":{"candidates":[{"content":{"parts":[{"text":"Hello non-stream"}]}}]}}`,
		`{"response":{"candidates":[{"finishReason":"STOP"}]}}`,
	}
	for i := 0; i < maxPersonalPostFinishChunks+1; i++ {
		payloads = append(payloads, `{"response":{"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1}}}`)
	}

	executor, failure, events := executePostFinishSSE(
		t,
		personalKind,
		false,
		nil,
		payloads,
		context.Background(),
		nil,
	)

	if fact, present := failure.Fact(); present {
		t.Fatalf("expected clean completion within bounded budget, got failure fact: %q", fact)
	}

	expectedKinds := make([]app.ExecutionEventKind, 0, 2+maxPersonalPostFinishChunks)
	expectedKinds = append(expectedKinds, app.ExecutionEventContent, app.ExecutionEventFinish)
	for i := 0; i < maxPersonalPostFinishChunks; i++ {
		expectedKinds = append(expectedKinds, app.ExecutionEventUsage)
	}
	assertEventKinds(t, events, expectedKinds)

	snapshot := executor.ExecutionObservations()
	assertExecutionObservationCount(t, snapshot, app.ExecutionObservationPersonalPostFinish,
		app.ExecutionObservationChunks, app.ExecutionObservationObserved, maxPersonalPostFinishChunks)
	assertExecutionObservationCount(t, snapshot, app.ExecutionObservationPersonalPostFinish,
		app.ExecutionObservationUsageForwarded, app.ExecutionObservationTolerated, maxPersonalPostFinishChunks)
	assertExecutionObservationCount(t, snapshot, app.ExecutionObservationPersonalPostFinish,
		app.ExecutionObservationBudgetExhausted, app.ExecutionObservationBoundedStop, 1)
}

// Test 6: TestPersonalStreamPostFinishUnchanged
// REGRESSION LOCK: Streaming Personal + trailing frame.
// Expected: behavior and counts match the bounded post-finish contract.
func TestPersonalStreamPostFinishUnchanged(t *testing.T) {
	contentChunk := `{"response":{"candidates":[{"content":{"parts":[{"text":"Hello stream"}]},"finishReason":"STOP"}]}}`
	lateUsage := `{"response":{"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":2}}}`

	executor, failure, events := executePostFinishSSE(
		t,
		personalKind,
		true,
		nil,
		[]string{contentChunk, lateUsage},
		context.Background(),
		nil,
	)

	if fact, present := failure.Fact(); present {
		t.Fatalf("expected no failure on stream post-finish usage, got: %q", fact)
	}

	assertEventKinds(t, events, []app.ExecutionEventKind{
		app.ExecutionEventContent,
		app.ExecutionEventFinish,
		app.ExecutionEventUsage,
	})

	snapshot := executor.ExecutionObservations()
	assertExecutionObservationCount(t, snapshot, app.ExecutionObservationPersonalPostFinish,
		app.ExecutionObservationUsageForwarded, app.ExecutionObservationTolerated, 1)
}

// Expected: event_translation_post_finish still produced.

// Test 8: TestPersonalNonStreamNoTrailingFrameUnchanged
// No trailing frame.
// Expected: normal single response, identical to baseline behavior.
func TestPersonalNonStreamNoTrailingFrameUnchanged(t *testing.T) {
	contentChunk := `{"response":{"candidates":[{"content":{"parts":[{"text":"Hello clean"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":2}}}`

	executor, failure, events := executePostFinishSSE(
		t,
		personalKind,
		false,
		nil,
		[]string{contentChunk},
		context.Background(),
		nil,
	)

	if fact, present := failure.Fact(); present {
		t.Fatalf("expected no failure, got fact: %q", fact)
	}

	assertEventKinds(t, events, []app.ExecutionEventKind{
		app.ExecutionEventContent,
		app.ExecutionEventUsage,
		app.ExecutionEventFinish,
	})

	snapshot := executor.ExecutionObservations()
	assertNoObservationKind(t, snapshot, app.ExecutionObservationPersonalPostFinish)

	for _, count := range snapshot.Counts {
		if count.Kind == app.ExecutionObservationInternalFailure {
			t.Fatalf("unexpected internal failure: %v", count)
		}
	}
}

// Test 9: TestPersonalNonStreamToolResponsePostFinishTolerated
//
// Tool-carrying Personal non-stream responses are also covered by bounded post-finish tolerance.
func TestPersonalNonStreamToolResponsePostFinishTolerated(t *testing.T) {
	toolChunk := personalPostFinishToolChunk("lookup_weather")
	lateContent := `{"response":{"candidates":[{"content":{"parts":[{"text":"late"}]}}]}}`

	executor, failure, events := executePostFinishSSE(
		t,
		personalKind,
		false,
		continuationTestTools(t),
		[]string{toolChunk, lateContent},
		context.Background(),
		nil,
	)

	if fact, present := failure.Fact(); present {
		t.Fatalf("expected no failure, got fact: %q", fact)
	}

	assertEventKinds(t, events, []app.ExecutionEventKind{
		app.ExecutionEventToolCall,
		app.ExecutionEventFinish,
	})

	for _, event := range events {
		if content, present := event.Content(); present {
			if strings.Contains(string(content), "late") {
				t.Fatalf("trailing late content delivered downstream: %s", string(content))
			}
		}
	}

	snapshot := executor.ExecutionObservations()
	if err := snapshot.Validate(); err != nil {
		t.Fatalf("invalid snapshot: %v", err)
	}

	assertExecutionObservationCount(t, snapshot, app.ExecutionObservationPersonalPostFinish,
		app.ExecutionObservationContentDropped, app.ExecutionObservationTolerated, 1)

	for _, count := range snapshot.Counts {
		if count.Kind == app.ExecutionObservationInternalFailure {
			t.Fatalf("unexpected internal failure: %v", count)
		}
	}
}
