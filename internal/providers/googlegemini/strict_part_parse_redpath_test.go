package googlegemini

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
)

func TestStrictPartParseRedPathsOfflineCharacterization(t *testing.T) {
	t.Run("a_text_+_functionCall_same_part", func(t *testing.T) {
		partJSON := `{"text":"hello","functionCall":{"name":"lookup_weather","args":{"city":"Istanbul"},"id":"call_1"}}`
		sseData := `{"response":{"candidates":[{"content":{"role":"model","parts":[` + partJSON + `]}}]}}`

		chunk, err := translatePersonalGoogleExecutionEvent([]byte(sseData))
		defer chunk.dispose()
		if !errors.Is(err, errExecutionTranslation) {
			t.Fatalf("translate error = %v, want %v", err, errExecutionTranslation)
		}

		failure, _ := executeSyntheticWithEvents(t, sseData)
		fact, present := failure.Fact()
		if !present || fact != app.ExecutionFailureResponseStarted {
			t.Fatalf("failure fact = %v, want %v", fact, app.ExecutionFailureResponseStarted)
		}
	})

	t.Run("b_thought_+_functionCall_no_finish", func(t *testing.T) {
		partJSON := `{"thought":true,"functionCall":{"name":"lookup_weather","args":{"city":"Istanbul"},"id":"call_1"}}`
		sseData := `{"response":{"candidates":[{"content":{"role":"model","parts":[` + partJSON + `]}}]}}`

		chunk, err := translatePersonalGoogleExecutionEvent([]byte(sseData))
		defer chunk.dispose()
		if err != nil {
			t.Fatalf("translate error = %v, want nil", err)
		}
		if len(chunk.tools) != 1 {
			t.Fatalf("len(tools) = %d, want 1 (functionCall preserved)", len(chunk.tools))
		}

		failure, _ := executeSyntheticWithEvents(t, sseData)
		fact, present := failure.Fact()
		if !present || fact != app.ExecutionFailureResponseStarted {
			t.Fatalf("failure fact = %v, want %v", fact, app.ExecutionFailureResponseStarted)
		}
	})

	t.Run("b2_thought_+_functionCall_with_finish", func(t *testing.T) {
		partJSON := `{"thought":true,"functionCall":{"name":"lookup_weather","args":{"city":"Istanbul"},"id":"call_1"}}`
		sseData := `{"response":{"candidates":[{"content":{"role":"model","parts":[` + partJSON + `]},"finishReason":"STOP"}]}}`

		chunk, err := translatePersonalGoogleExecutionEvent([]byte(sseData))
		defer chunk.dispose()
		if err != nil {
			t.Fatalf("translate error = %v, want nil", err)
		}
		if len(chunk.tools) != 1 {
			t.Fatalf("len(tools) = %d, want 1 (functionCall preserved)", len(chunk.tools))
		}

		failure, events := executeSyntheticWithEvents(t, sseData)
		if fact, present := failure.Fact(); present {
			t.Fatalf("failure fact = %v, want no failure (present=false)", fact)
		}

		// Ensure no text content leaked
		for _, ev := range events {
			if ev.Kind() == app.ExecutionEventContent {
				t.Fatalf("unexpected content event emitted: %v", ev)
			}
		}
	})

	t.Run("c_thought_+_text_no_finish", func(t *testing.T) {
		partJSON := `{"thought":true,"text":"thinking..."}`
		sseData := `{"response":{"candidates":[{"content":{"role":"model","parts":[` + partJSON + `]}}]}}`

		chunk, err := translatePersonalGoogleExecutionEvent([]byte(sseData))
		defer chunk.dispose()
		if err != nil {
			t.Fatalf("translate error = %v, want nil", err)
		}
		if chunk.valid {
			t.Fatalf("chunk.valid = %v, want false", chunk.valid)
		}
		if len(chunk.tools) != 0 {
			t.Fatalf("len(tools) = %d, want 0", len(chunk.tools))
		}

		failure, _ := executeSyntheticWithEvents(t, sseData)
		fact, present := failure.Fact()
		if !present || fact != app.ExecutionFailureAmbiguousTransport {
			t.Fatalf("failure fact = %v, want %v", fact, app.ExecutionFailureAmbiguousTransport)
		}
	})

	t.Run("c2_thought_+_text_with_finish", func(t *testing.T) {
		partJSON := `{"thought":true,"text":"thinking..."}`
		sseData := `{"response":{"candidates":[{"content":{"role":"model","parts":[` + partJSON + `]},"finishReason":"STOP"}]}}`

		chunk, err := translatePersonalGoogleExecutionEvent([]byte(sseData))
		defer chunk.dispose()
		if err != nil {
			t.Fatalf("translate error = %v, want nil", err)
		}
		if len(chunk.tools) != 0 {
			t.Fatalf("len(tools) = %d, want 0", len(chunk.tools))
		}

		failure, events := executeSyntheticWithEvents(t, sseData)
		if fact, present := failure.Fact(); present {
			t.Fatalf("failure fact = %v, want no failure (present=false)", fact)
		}

		// Ensure thought text was suppressed and not emitted
		for _, ev := range events {
			if ev.Kind() == app.ExecutionEventContent {
				t.Fatalf("unexpected thought content event leaked: %v", ev)
			}
		}
	})

	t.Run("d_functionCall_+_missing_thoughtSignature", func(t *testing.T) {
		partJSON := `{"functionCall":{"name":"lookup_weather","args":{"city":"Istanbul"},"id":"call_1"}}`
		sseData := `{"response":{"candidates":[{"content":{"role":"model","parts":[` + partJSON + `]},"finishReason":"STOP"}]}}`

		chunk, err := translatePersonalGoogleExecutionEvent([]byte(sseData))
		defer chunk.dispose()
		if err != nil {
			t.Fatalf("translate error = %v, want nil", err)
		}
		if len(chunk.tools) != 1 {
			t.Fatalf("tools count = %d, want 1", len(chunk.tools))
		}

		failure, _ := executeSyntheticWithEvents(t, sseData)
		if _, present := failure.Fact(); present {
			t.Fatalf("unexpected failure: %v", failure)
		}
	})

	t.Run("e_functionCall_+_invalid_thoughtSignature", func(t *testing.T) {
		partJSON := `{"functionCall":{"name":"lookup_weather","args":{"city":"Istanbul"},"id":"call_1"},"thoughtSignature":""}`
		sseData := `{"response":{"candidates":[{"content":{"role":"model","parts":[` + partJSON + `]}}]}}`

		chunk, err := translatePersonalGoogleExecutionEvent([]byte(sseData))
		defer chunk.dispose()
		if !errors.Is(err, errContinuationUnavailable) {
			t.Fatalf("translate error = %v, want %v", err, errContinuationUnavailable)
		}

		failure, _ := executeSyntheticWithEvents(t, sseData)
		fact, present := failure.Fact()
		if !present || fact != app.ExecutionFailureAmbiguousTransport {
			t.Fatalf("failure fact = %v, want %v", fact, app.ExecutionFailureAmbiguousTransport)
		}
	})

	t.Run("f_unknown_sibling_key_+_functionCall", func(t *testing.T) {
		partJSON := `{"unknown_key":"val","functionCall":{"name":"lookup_weather","args":{"city":"Istanbul"},"id":"call_1"}}`
		sseData := `{"response":{"candidates":[{"content":{"role":"model","parts":[` + partJSON + `]},"finishReason":"STOP"}]}}`

		chunk, err := translatePersonalGoogleExecutionEvent([]byte(sseData))
		defer chunk.dispose()
		if err != nil {
			t.Fatalf("translate error = %v, want nil", err)
		}
		if len(chunk.tools) != 1 {
			t.Fatalf("tools count = %d, want 1", len(chunk.tools))
		}

		failure, _ := executeSyntheticWithEvents(t, sseData)
		if _, present := failure.Fact(); present {
			t.Fatalf("unexpected failure: %v", failure)
		}
	})

	t.Run("g_thought_text_+_functionCall_same_part_with_finish", func(t *testing.T) {
		partJSON := `{"thought":true,"text":"internal reasoning text","functionCall":{"name":"lookup_weather","args":{"city":"Istanbul"},"id":"call_1"}}`
		sseData := `{"response":{"candidates":[{"content":{"role":"model","parts":[` + partJSON + `]},"finishReason":"STOP"}]}}`

		chunk, err := translatePersonalGoogleExecutionEvent([]byte(sseData))
		defer chunk.dispose()
		if err != nil {
			t.Fatalf("translate error = %v, want nil", err)
		}
		if len(chunk.tools) != 1 {
			t.Fatalf("len(tools) = %d, want 1 (functionCall preserved)", len(chunk.tools))
		}

		failure, events := executeSyntheticWithEvents(t, sseData)
		if fact, present := failure.Fact(); present {
			t.Fatalf("failure fact = %v, want no failure (present=false)", fact)
		}

		// Verify text content was suppressed and tool call event was emitted
		hasToolCall := false
		for _, ev := range events {
			if ev.Kind() == app.ExecutionEventContent {
				t.Fatalf("unexpected thought text leaked as ExecutionEventContent: %v", ev)
			}
			if ev.Kind() == app.ExecutionEventToolCall {
				hasToolCall = true
			}
		}
		if !hasToolCall {
			t.Fatalf("expected ExecutionEventToolCall, got none")
		}
	})

	t.Run("h_personal_thought_with_invalid_utf8_text_with_finish", func(t *testing.T) {
		// Text contains invalid UTF-8 / RuneError sequence (\uFFFD or raw bad sequence)
		partJSON := `{"thought":true,"text":"bad \uFFFD text","functionCall":{"name":"lookup_weather","args":{"city":"Istanbul"},"id":"call_1"}}`
		sseData := `{"response":{"candidates":[{"content":{"role":"model","parts":[` + partJSON + `]},"finishReason":"STOP"}]}}`

		chunk, err := translatePersonalGoogleExecutionEvent([]byte(sseData))
		defer chunk.dispose()
		if err != nil {
			t.Fatalf("translate error = %v, want nil (text decoding completely suppressed)", err)
		}
		if len(chunk.tools) != 1 {
			t.Fatalf("len(tools) = %d, want 1", len(chunk.tools))
		}

		failure, events := executeSyntheticWithEvents(t, sseData)
		if fact, present := failure.Fact(); present {
			t.Fatalf("failure fact = %v, want no failure (present=false)", fact)
		}

		for _, ev := range events {
			if ev.Kind() == app.ExecutionEventContent {
				t.Fatalf("unexpected content event emitted: %v", ev)
			}
		}
	})

}

func executeSyntheticWithEvents(t *testing.T, sseData string) (app.ExecutionFailure, []app.ExecutionEvent) {
	t.Helper()
	account := executionTestAccount(t, personalKind, personalScope)
	tools := continuationTestTools(t)
	request := executionTestRequest(t, "gemini", account, "gemini-personal", true, tools)

	calls := 0
	transport, err := NewHTTPTransport(roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return response(http.StatusOK, `{"cloudaicompanionProject":"personal-project"}`), nil
		}
		return response(http.StatusOK, "data: "+sseData+"\n\n"), nil
	}))
	if err != nil {
		t.Fatal(err)
	}

	credentials := &testExecutionCredentialPort{account: account, token: []byte("SENTINEL_EXECUTION_ACCESS_TOKEN")}
	executor, err := NewExecutor(credentials, transport, func() time.Time { return executionTestNow })
	if err != nil {
		t.Fatal(err)
	}

	var events []app.ExecutionEvent
	failure := executor.Execute(context.Background(), account, request, func(event app.ExecutionEvent) error {
		events = append(events, event)
		return nil
	})
	return failure, events
}
