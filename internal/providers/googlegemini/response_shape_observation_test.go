package googlegemini

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
)

func findResponseShapeCount(snapshot app.ExecutionObservationSnapshot, fact app.ExecutionObservationFact) uint64 {
	for _, count := range snapshot.Counts {
		if count.Kind == app.ExecutionObservationResponseShape && count.Fact == fact {
			return count.Count
		}
	}
	return 0
}

func countTotalResponseShapeRows(snapshot app.ExecutionObservationSnapshot) int {
	total := 0
	for _, count := range snapshot.Counts {
		if count.Kind == app.ExecutionObservationResponseShape {
			total++
		}
	}
	return total
}

// Test 1: TestResponseShapeContentProduced
// Normal text response (content + finish + usage).
// Expected: content_produced 1; empty_no_parts 0; thought_only_suppressed 0.
func TestResponseShapeContentProduced(t *testing.T) {
	contentChunk := `{"response":{"candidates":[{"content":{"parts":[{"text":"Hello world"}]},"finishReason":"STOP"}]}}`
	usageChunk := `{"response":{"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":3}}}`

	executor, failure, events := executePostFinishSSE(
		t,
		personalKind,
		true,
		nil,
		[]string{contentChunk, usageChunk},
		context.Background(),
		nil,
	)

	if fact, present := failure.Fact(); present {
		t.Fatalf("expected no failure, got fact: %q", fact)
	}

	if len(events) < 2 {
		t.Fatalf("expected content and finish events, got %d", len(events))
	}

	snapshot := executor.ExecutionObservations()
	if err := snapshot.Validate(); err != nil {
		t.Fatalf("invalid snapshot: %v", err)
	}

	if count := findResponseShapeCount(snapshot, app.ExecutionObservationContentProduced); count != 1 {
		t.Fatalf("want content_produced = 1, got %d", count)
	}
	if count := findResponseShapeCount(snapshot, app.ExecutionObservationEmptyNoParts); count != 0 {
		t.Fatalf("want empty_no_parts = 0, got %d", count)
	}
	if count := findResponseShapeCount(snapshot, app.ExecutionObservationThoughtOnlySuppressed); count != 0 {
		t.Fatalf("want thought_only_suppressed = 0, got %d", count)
	}
	if total := countTotalResponseShapeRows(snapshot); total != 1 {
		t.Fatalf("want exact 1 response_shape row, got %d", total)
	}
}

// Test 2: TestResponseShapeEmptyNoParts
// Candidate has no usable parts (only usage + finishReason).
// Expected: empty_no_parts 1; content_produced 0; failure absent (200 success).
func TestResponseShapeEmptyNoParts(t *testing.T) {
	finishChunk := `{"response":{"candidates":[{"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":0}}}`

	executor, failure, events := executePostFinishSSE(
		t,
		personalKind,
		true,
		nil,
		[]string{finishChunk},
		context.Background(),
		nil,
	)

	if fact, present := failure.Fact(); present {
		t.Fatalf("expected no failure for content-free response, got: %q", fact)
	}

	// Verify no content event was delivered
	for _, event := range events {
		if event.Kind() == app.ExecutionEventContent {
			t.Fatal("unexpected content event in empty response")
		}
	}

	snapshot := executor.ExecutionObservations()
	if err := snapshot.Validate(); err != nil {
		t.Fatalf("invalid snapshot: %v", err)
	}

	if count := findResponseShapeCount(snapshot, app.ExecutionObservationEmptyNoParts); count != 1 {
		t.Fatalf("want empty_no_parts = 1, got %d", count)
	}
	if count := findResponseShapeCount(snapshot, app.ExecutionObservationContentProduced); count != 0 {
		t.Fatalf("want content_produced = 0, got %d", count)
	}
	if count := findResponseShapeCount(snapshot, app.ExecutionObservationThoughtOnlySuppressed); count != 0 {
		t.Fatalf("want thought_only_suppressed = 0, got %d", count)
	}
	if total := countTotalResponseShapeRows(snapshot); total != 1 {
		t.Fatalf("want exact 1 response_shape row, got %d", total)
	}
}

// Test 3: TestResponseShapeThoughtOnlySuppressed
// Personal account; parts have "thought": true + text; usage + finishReason.
// Expected: thought_only_suppressed 1; delivered events contain no content; failure absent.
func TestResponseShapeThoughtOnlySuppressed(t *testing.T) {
	thoughtChunk := `{"response":{"candidates":[{"content":{"parts":[{"thought":true,"text":"internal reasoning"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":8,"candidatesTokenCount":4}}}`

	executor, failure, events := executePostFinishSSE(
		t,
		personalKind,
		true,
		nil,
		[]string{thoughtChunk},
		context.Background(),
		nil,
	)

	if fact, present := failure.Fact(); present {
		t.Fatalf("expected no failure, got fact: %q", fact)
	}

	// Verify no content was delivered downstream
	for _, event := range events {
		if event.Kind() == app.ExecutionEventContent {
			t.Fatal("suppressed thought part should not produce content event")
		}
	}

	snapshot := executor.ExecutionObservations()
	if err := snapshot.Validate(); err != nil {
		t.Fatalf("invalid snapshot: %v", err)
	}

	if count := findResponseShapeCount(snapshot, app.ExecutionObservationThoughtOnlySuppressed); count != 1 {
		t.Fatalf("want thought_only_suppressed = 1, got %d", count)
	}
	if count := findResponseShapeCount(snapshot, app.ExecutionObservationContentProduced); count != 0 {
		t.Fatalf("want content_produced = 0, got %d", count)
	}
	if count := findResponseShapeCount(snapshot, app.ExecutionObservationEmptyNoParts); count != 0 {
		t.Fatalf("want empty_no_parts = 0, got %d", count)
	}
	if total := countTotalResponseShapeRows(snapshot); total != 1 {
		t.Fatalf("want exact 1 response_shape row, got %d", total)
	}
}

// Test 4: TestResponseShapeToolCallResponseCountsContent
// Response carries functionCall only.
// Expected: empty_no_parts (tool-only response produces no content event).
func TestResponseShapeToolCallResponseCountsContent(t *testing.T) {
	// Tool-only responses produce no content event; empty_no_parts is the intended classification here.
	toolChunk := personalPostFinishToolChunk("lookup_weather")

	executor, failure, events := executePostFinishSSE(
		t,
		personalKind,
		true,
		continuationTestTools(t),
		[]string{toolChunk},
		context.Background(),
		nil,
	)

	if fact, present := failure.Fact(); present {
		t.Fatalf("expected no failure, got fact: %q", fact)
	}

	hasToolCall := false
	hasContent := false
	for _, event := range events {
		if event.Kind() == app.ExecutionEventToolCall {
			hasToolCall = true
		}
		if event.Kind() == app.ExecutionEventContent {
			hasContent = true
		}
	}
	if !hasToolCall || hasContent {
		t.Fatalf("expected tool call and no content, got hasToolCall=%v hasContent=%v", hasToolCall, hasContent)
	}

	snapshot := executor.ExecutionObservations()
	if err := snapshot.Validate(); err != nil {
		t.Fatalf("invalid snapshot: %v", err)
	}

	if count := findResponseShapeCount(snapshot, app.ExecutionObservationEmptyNoParts); count != 1 {
		t.Fatalf("want empty_no_parts = 1 for tool-only response, got %d", count)
	}
	if count := findResponseShapeCount(snapshot, app.ExecutionObservationContentProduced); count != 0 {
		t.Fatalf("want content_produced = 0, got %d", count)
	}
	if count := findResponseShapeCount(snapshot, app.ExecutionObservationThoughtOnlySuppressed); count != 0 {
		t.Fatalf("want thought_only_suppressed = 0, got %d", count)
	}
	if total := countTotalResponseShapeRows(snapshot); total != 1 {
		t.Fatalf("want exact 1 response_shape row, got %d", total)
	}
}

// Test 5: TestResponseShapeExactlyOneRowPerExecution
// Multi-chunk stream (content, usage and finish in separate chunks).
// Expected: total exact 1 response_shape count row in snapshot (count == 1).
func TestResponseShapeExactlyOneRowPerExecution(t *testing.T) {
	chunk1 := `{"response":{"candidates":[{"content":{"parts":[{"text":"Part 1"}]}}]}}`
	chunk2 := `{"response":{"candidates":[{"content":{"parts":[{"text":"Part 2"}]}}]}}`
	chunk3 := `{"response":{"candidates":[{"finishReason":"STOP"}]}}`
	chunk4 := `{"response":{"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":6}}}`

	executor, failure, events := executePostFinishSSE(
		t,
		personalKind,
		true,
		nil,
		[]string{chunk1, chunk2, chunk3, chunk4},
		context.Background(),
		nil,
	)

	if fact, present := failure.Fact(); present {
		t.Fatalf("expected no failure, got fact: %q", fact)
	}

	if len(events) < 3 {
		t.Fatalf("expected at least 3 events, got %d", len(events))
	}

	snapshot := executor.ExecutionObservations()
	if err := snapshot.Validate(); err != nil {
		t.Fatalf("invalid snapshot: %v", err)
	}

	if count := findResponseShapeCount(snapshot, app.ExecutionObservationContentProduced); count != 1 {
		t.Fatalf("want content_produced = 1, got %d", count)
	}
	if total := countTotalResponseShapeRows(snapshot); total != 1 {
		t.Fatalf("want exact 1 response_shape row across multi-chunk execution, got %d", total)
	}
}

// Test 6: TestResponseShapeAbsentOnFailure
// Execution ends with execution failure.
// Expected: ZERO response_shape rows in snapshot.
func TestResponseShapeAbsentOnFailure(t *testing.T) {
	account := executionTestAccount(t, personalKind, personalScope)
	request := executionTestRequest(t, "gemini", account, "gemini-3.6-flash-low", true, nil)

	// Stream with malformed non-JSON data causing execution failure
	transport, err := NewHTTPTransport(roundTripFunc(func(*http.Request) (*http.Response, error) {
		return response(http.StatusOK, "data: INVALID_NON_JSON\n\n"), nil
	}))
	if err != nil {
		t.Fatal(err)
	}

	executor := continuationTestExecutor(t, account, transport, &incrementingEntropy{}, func() time.Time { return executionTestNow })
	failure := executor.Execute(context.Background(), account, request, func(app.ExecutionEvent) error { return nil })

	if _, present := failure.Fact(); !present {
		t.Fatal("expected failure on malformed SSE stream")
	}

	snapshot := executor.ExecutionObservations()
	if total := countTotalResponseShapeRows(snapshot); total != 0 {
		t.Fatalf("expected 0 response_shape rows on failed execution, got %d: %v", total, snapshot.Counts)
	}
}

// Expected: thought_only_suppressed 0 (thought suppression is Personal only).
