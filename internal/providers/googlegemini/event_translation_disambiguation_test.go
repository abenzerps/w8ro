package googlegemini

import (
	"context"
	"errors"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
)

// Test 1: stream_aborted catch-all on SSE stream interruption / error
// Verifies that when SSE stream fails mid-stream without prior specific failure,
// the recorded stage is stream_aborted (not the old collapsed event_translation).
func TestObservationStreamAbortedOnNetworkInterruption(t *testing.T) {
	account := executionTestAccount(t, personalKind, personalScope)
	request := executionTestRequest(t, "gemini", account, "gemini-3.6-flash-low", true, nil)

	// Stream starts with valid partial content chunk and then encounters a stream/network read error
	pr, pw := io.Pipe()
	defer pr.Close()
	defer pw.Close()
	transport, err := NewHTTPTransport(personalProjectRoundTrip(func(*http.Request) (*http.Response, error) {
		res := &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       pr,
		}
		res.Header.Set("Content-Type", "text/event-stream")
		return res, nil
	}))
	if err != nil {
		t.Fatal(err)
	}

	executor := continuationTestExecutor(t, account, transport, &incrementingEntropy{}, func() time.Time { return executionTestNow })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	consumed := make(chan struct{})
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		defer pw.Close()
		if _, err := pw.Write([]byte("data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"partial response\"}]}}]}\n\n")); err != nil {
			return
		}
		select {
		case <-consumed:
			_ = pw.CloseWithError(errors.New("stream interrupted by network error"))
		case <-ctx.Done():
		}
	}()
	defer func() {
		cancel()
		_ = pr.Close()
		<-writerDone
	}()
	gotContent := false
	failure := executor.Execute(ctx, account, request, func(event app.ExecutionEvent) error {
		if text, ok := event.Content(); ok && text == "partial response" && !gotContent {
			gotContent = true
			close(consumed)
		}
		return nil
	})
	if !gotContent {
		t.Fatal("expected partial content before the network error")
	}

	if _, present := failure.Fact(); !present {
		t.Fatal("expected execution failure on interrupted stream")
	}

	snapshot := executor.ExecutionObservations()
	foundStreamAborted := false
	for _, count := range snapshot.Counts {
		if count.Kind == app.ExecutionObservationInternalFailure &&
			count.Stage == app.ExecutionObservationStreamAborted {
			foundStreamAborted = true
			if count.Fact != app.ExecutionObservationFact(app.ExecutionFailureAmbiguousTransport) {
				t.Fatalf("want fact %s, got %s", app.ExecutionFailureAmbiguousTransport, count.Fact)
			}
			if count.Count != 1 {
				t.Fatalf("want count 1, got %d", count.Count)
			}
		}
	}
	if !foundStreamAborted {
		t.Fatalf("expected stream_aborted in observation snapshot, got: %v", snapshot.Counts)
	}
}

// Test 5: event_translation_unexpected_kind stage mapping and store recording
// Verifies that an unexpected event kind in the post-finish branch maps to the exact stage
// event_translation_unexpected_kind, and no other event_translation_* or stream_aborted stages are incremented.
func TestObservationEventTranslationUnexpectedKindStage(t *testing.T) {
	if name := executionInternalFailureStageName(executionInternalFailureEventTranslationUnexpectedKind); name != app.ExecutionObservationEventTranslationUnexpectedKind {
		t.Fatalf("want %s, got %s", app.ExecutionObservationEventTranslationUnexpectedKind, name)
	}

	store := &executionObservationStore{}
	store.recordInternalFailure(app.ExecutionFailureAmbiguousTransport, executionInternalFailureEventTranslationUnexpectedKind)
	snapshot := store.snapshot()

	if len(snapshot.Counts) != 1 {
		t.Fatalf("expected exact 1 count, got %d: %v", len(snapshot.Counts), snapshot.Counts)
	}
	count := snapshot.Counts[0]
	if count.Kind != app.ExecutionObservationInternalFailure {
		t.Fatalf("want kind %s, got %s", app.ExecutionObservationInternalFailure, count.Kind)
	}
	if count.Fact != app.ExecutionObservationFact(app.ExecutionFailureAmbiguousTransport) {
		t.Fatalf("want fact %s, got %s", app.ExecutionFailureAmbiguousTransport, count.Fact)
	}
	if count.Stage != app.ExecutionObservationEventTranslationUnexpectedKind {
		t.Fatalf("want stage %s, got %s", app.ExecutionObservationEventTranslationUnexpectedKind, count.Stage)
	}
	if count.Count != 1 {
		t.Fatalf("want count 1, got %d", count.Count)
	}

	// Verify other translation stages and stream_aborted were not incremented
	forbiddenStages := []app.ExecutionObservationStage{
		app.ExecutionObservationStreamAborted,
		app.ExecutionObservationEventTranslationPostFinish,
	}
	for _, c := range snapshot.Counts {
		for _, forbidden := range forbiddenStages {
			if c.Stage == forbidden {
				t.Fatalf("forbidden stage %s was incremented", forbidden)
			}
		}
	}

	if err := snapshot.Validate(); err != nil {
		t.Fatalf("snapshot validate failed: %v", err)
	}
}

func TestCombinedThoughtFunctionCallAndUsageMetadata(t *testing.T) {
	for _, tc := range []struct {
		name            string
		family          string
		model           string
		payload         string
		wantCallName    string
		wantUpstreamID  string
		wantSig         string
		wantInput       uint64
		wantOutput      uint64
		wantVisibleText string
	}{
		{
			name:         "gemini_thought_and_function_call_with_usage",
			family:       "gemini",
			model:        "gemini-4-neon-high",
			payload:      `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"internal reasoning","thought":true},{"functionCall":{"name":"lookup_weather","args":{"city":"Istanbul"}},"thoughtSignature":"SENTINEL_GEMINI_SIG"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":5,"thoughtsTokenCount":7,"totalTokenCount":24}}}` + "\n\n",
			wantCallName: "lookup_weather",
			wantSig:      `"SENTINEL_GEMINI_SIG"`,
			wantInput:    12,
			wantOutput:   12,
		},
		{
			name:           "claude_thought_and_function_call_with_id_and_usage",
			family:         "claude",
			model:          "claude-sonnet-5-5-high",
			payload:        `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"claude private thought","thought":true,"thoughtSignature":"SENTINEL_THOUGHT_SIG"},{"functionCall":{"name":"lookup_weather","args":{"city":"Ankara"},"id":"toolu_vrtx_sentinel_01"},"thoughtSignature":"SENTINEL_CLAUDE_SIG"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":20,"candidatesTokenCount":9,"thoughtsTokenCount":4,"totalTokenCount":33}}}` + "\n\n",
			wantCallName:   "lookup_weather",
			wantUpstreamID: `"toolu_vrtx_sentinel_01"`,
			wantSig:        `"SENTINEL_CLAUDE_SIG"`,
			wantInput:      20,
			wantOutput:     13,
		},
		{
			name:            "thought_visible_text_function_call_and_usage",
			family:          "claude",
			model:           "claude-sonnet-5-5-medium",
			payload:         `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"hidden chain","thought":true},{"text":"Checking now."},{"functionCall":{"name":"lookup_weather","args":{"city":"Izmir"},"id":"toolu_vrtx_sentinel_02"}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":15,"candidatesTokenCount":6,"totalTokenCount":21}}}` + "\n\n",
			wantCallName:    "lookup_weather",
			wantUpstreamID:  `"toolu_vrtx_sentinel_02"`,
			wantInput:       15,
			wantOutput:      6,
			wantVisibleText: "Checking now.",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account := executionTestAccount(t, personalKind, personalScope)
			request := executionTestRequest(t, tc.family, account, tc.model, true, continuationTestTools(t))
			transport, err := NewHTTPTransport(personalProjectRoundTrip(func(*http.Request) (*http.Response, error) {
				return response(http.StatusOK, tc.payload), nil
			}))
			if err != nil {
				t.Fatal(err)
			}
			executor := continuationTestExecutor(t, account, transport, &incrementingEntropy{}, func() time.Time { return executionTestNow })
			var (
				gotText   string
				gotCalls  []app.ToolCall
				gotUsage  app.ExecutionUsage
				hasUsage  bool
				gotFinish app.ExecutionFinishReason
			)
			failure := executor.Execute(context.Background(), account, request, func(event app.ExecutionEvent) error {
				if text, ok := event.Content(); ok {
					gotText += text
				}
				if call, ok := event.ToolCall(); ok {
					gotCalls = append(gotCalls, call)
				}
				if usage, ok := event.Usage(); ok {
					gotUsage, hasUsage = usage, true
				}
				if finish, ok := event.Finish(); ok {
					gotFinish = finish
				}
				return nil
			})
			if fact, failed := failure.Fact(); failed {
				t.Fatalf("execution failed: %s", fact)
			}
			if gotText != tc.wantVisibleText {
				t.Fatalf("visible text = %q, want %q (thought text must not leak)", gotText, tc.wantVisibleText)
			}
			if len(gotCalls) != 1 || gotCalls[0].Name().String() != tc.wantCallName {
				t.Fatalf("calls = %+v, want %s", gotCalls, tc.wantCallName)
			}
			if gotFinish != app.ExecutionFinishToolCalls {
				t.Fatalf("finish = %q, want %q", gotFinish, app.ExecutionFinishToolCalls)
			}
			if !hasUsage {
				t.Fatal("missing usageMetadata event")
			}
			if in := gotUsage.InputTokens(); in != tc.wantInput {
				t.Fatalf("input tokens = %d, want %d", in, tc.wantInput)
			}
			if out := gotUsage.OutputTokens(); out != tc.wantOutput {
				t.Fatalf("output tokens = %d, want %d", out, tc.wantOutput)
			}
			snap, found := executor.continuations.lookup(gotCalls[0].ID())
			if !found {
				t.Fatal("tool call missing from continuation store")
			}
			defer snap.dispose()
			if string(snap.signature) != tc.wantSig {
				t.Fatalf("stored signature = %q, want %q", string(snap.signature), tc.wantSig)
			}
			if string(snap.upstreamCallID) != tc.wantUpstreamID {
				t.Fatalf("stored upstreamCallID = %q, want %q", string(snap.upstreamCallID), tc.wantUpstreamID)
			}
		})
	}
}
