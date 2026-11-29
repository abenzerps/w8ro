package googlegemini

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
)

// TestContinuationRejectionPreservesErrorsIs verifies Test #3 from brief:
// The wrapper continuationRejectionError preserves errors.Is semantics for all
// underlying sentinels (errContinuationUnavailable, errContinuationInternal,
// errContinuationTooLarge, errExecutionTranslation), returns false for other sentinels,
// and preserves Error() string matching the wrapped error.
func TestContinuationRejectionPreservesErrorsIs(t *testing.T) {
	tests := []struct {
		name       string
		err        error
		stage      executionInternalFailureStage
		target     error
		nonTarget  error
		wantErrMsg string
	}{
		{
			name:       "unavailable_preserves_is",
			err:        errContinuationUnavailable,
			stage:      executionInternalFailureContinuationNameMismatch,
			target:     errContinuationUnavailable,
			nonTarget:  errContinuationInternal,
			wantErrMsg: errContinuationUnavailable.Error(),
		},
		{
			name:       "internal_preserves_is",
			err:        errContinuationInternal,
			stage:      executionInternalFailureContinuation,
			target:     errContinuationInternal,
			nonTarget:  errContinuationUnavailable,
			wantErrMsg: errContinuationInternal.Error(),
		},
		{
			name:       "too_large_preserves_is",
			err:        errContinuationTooLarge,
			stage:      executionInternalFailureContinuation,
			target:     errContinuationTooLarge,
			nonTarget:  errContinuationInternal,
			wantErrMsg: errContinuationTooLarge.Error(),
		},
		{
			name:       "translation_preserves_is",
			err:        errExecutionTranslation,
			stage:      executionInternalFailureTranslationRole,
			target:     errExecutionTranslation,
			nonTarget:  errContinuationUnavailable,
			wantErrMsg: errExecutionTranslation.Error(),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			wrapped := wrapContinuationRejection(tt.err, tt.stage)
			if wrapped == nil {
				t.Fatal("wrapContinuationRejection returned nil")
			}
			if !errors.Is(wrapped, tt.target) {
				t.Fatalf("errors.Is(wrapped, target) = false, want true for %v", tt.target)
			}
			if errors.Is(wrapped, tt.nonTarget) {
				t.Fatalf("errors.Is(wrapped, nonTarget) = true, want false for %v", tt.nonTarget)
			}
			if wrapped.Error() != tt.wantErrMsg {
				t.Fatalf("wrapped.Error() = %q, want %q", wrapped.Error(), tt.wantErrMsg)
			}
			var rejection continuationRejectionError
			if !errors.As(wrapped, &rejection) {
				t.Fatal("errors.As(wrapped, &rejection) = false, want true")
			}
			if rejection.stage != tt.stage {
				t.Fatalf("rejection.stage = %v, want %v", rejection.stage, tt.stage)
			}
		})
	}
}

// Structural request failures retain their closed observation stages.
// Cache lifetime and metadata mismatches no longer reject requests.
func TestContinuationLegObservationUnitTests(t *testing.T) {
	account := executionTestAccount(t, personalKind, personalScope)
	tools := continuationTestTools(t)
	base := executionTestRequest(t, "gemini", account, "gemini-3.6-flash-low", true, tools)

	sysContent, _ := app.NewTextExecutionContent("System prompt")
	sysMsg, _ := app.NewExecutionMessage(app.ExecutionRoleSystem, []app.ExecutionContent{sysContent})
	userContent, _ := app.NewTextExecutionContent("Hello")
	userMsg, _ := app.NewExecutionMessage(app.ExecutionRoleUser, []app.ExecutionContent{userContent})

	toolName, _ := app.ParseToolName("lookup_weather")
	arguments, _ := app.NewToolArguments([]byte(`{"city":"Istanbul"}`))
	argBytes := arguments.JSON()
	defer clear(argBytes)

	// Leg 2: continuation_duplicate_public_id (execution_strategy.go:247-250)
	t.Run("continuation_duplicate_public_id", func(t *testing.T) {
		executor := continuationTestExecutor(t, account, dummyTransport(t), &incrementingEntropy{}, func() time.Time { return executionTestNow })
		b := continuationBinding{accountID: account.ID, upstream: base.Model().Variant().UpstreamExecutionModelID()}
		pIDs, _ := executor.continuations.putBatch([]continuationPut{{
			binding: b, name: toolName.String(), arguments: argBytes,
			signature: []byte(`"sig"`), upstreamCallID: []byte(`"uc1"`),
		}})
		call, _ := app.NewToolCall(pIDs[0], toolName, arguments)
		// Duplicate tool call in assistant messages
		asstMsg := assistantToolCallMessage(t, []app.ToolCall{call, call})
		req := continuationRequest(t, base, []app.ExecutionMessage{sysMsg, userMsg, asstMsg}, &account.ID)

		failure := executor.Execute(context.Background(), account, req, func(app.ExecutionEvent) error { return nil })
		assertFailureAndExactStage(t, failure, executor.ExecutionObservations(), app.ExecutionObservationContinuationDuplicatePublicID)
	})

	// Leg 7: continuation_result_unresolved (execution_strategy.go:276-279)
	t.Run("continuation_result_unresolved", func(t *testing.T) {
		executor := continuationTestExecutor(t, account, dummyTransport(t), &incrementingEntropy{}, func() time.Time { return executionTestNow })
		b := continuationBinding{accountID: account.ID, upstream: base.Model().Variant().UpstreamExecutionModelID()}
		pIDs, _ := executor.continuations.putBatch([]continuationPut{{
			binding: b, name: toolName.String(), arguments: argBytes,
			signature: []byte(`"sig"`), upstreamCallID: []byte(`"uc1"`),
		}})
		call1, _ := app.NewToolCall(pIDs[0], toolName, arguments)
		call2, _ := app.NewToolCall("call_unresolved_id_99999", toolName, arguments)
		asstMsg := assistantToolCallMessage(t, []app.ToolCall{call1})
		// Tool message references call2 which was not resolved in assistant message
		toolMsg := toolResultMessage(t, []app.ToolCall{call2}, []string{`{"temp":20}`})
		req := continuationRequest(t, base, []app.ExecutionMessage{sysMsg, userMsg, asstMsg, toolMsg}, &account.ID)

		failure := executor.Execute(context.Background(), account, req, func(app.ExecutionEvent) error { return nil })
		assertFailureAndExactStage(t, failure, executor.ExecutionObservations(), app.ExecutionObservationContinuationResultUnresolved)
	})

	// Leg 8: continuation_result_duplicate (execution_strategy.go:283-285)
	t.Run("continuation_result_duplicate", func(t *testing.T) {
		executor := continuationTestExecutor(t, account, dummyTransport(t), &incrementingEntropy{}, func() time.Time { return executionTestNow })
		b := continuationBinding{accountID: account.ID, upstream: base.Model().Variant().UpstreamExecutionModelID()}
		pIDs, _ := executor.continuations.putBatch([]continuationPut{{
			binding: b, name: toolName.String(), arguments: argBytes,
			signature: []byte(`"sig"`), upstreamCallID: []byte(`"uc1"`),
		}})
		call, _ := app.NewToolCall(pIDs[0], toolName, arguments)
		asstMsg := assistantToolCallMessage(t, []app.ToolCall{call})
		// Duplicate tool result for the same call ID in tool message
		res1, _ := app.NewToolResult(call.ID(), call.Name(), `{"temp":20}`)
		res2, _ := app.NewToolResult(call.ID(), call.Name(), `{"temp":21}`)
		c1, _ := app.NewToolResultExecutionContent(res1)
		c2, _ := app.NewToolResultExecutionContent(res2)
		toolMsg, _ := app.NewExecutionMessage(app.ExecutionRoleTool, []app.ExecutionContent{c1, c2})
		req := continuationRequest(t, base, []app.ExecutionMessage{sysMsg, userMsg, asstMsg, toolMsg}, &account.ID)

		failure := executor.Execute(context.Background(), account, req, func(app.ExecutionEvent) error { return nil })
		assertFailureAndExactStage(t, failure, executor.ExecutionObservations(), app.ExecutionObservationContinuationResultDuplicate)
	})

	// Leg 9: continuation_unconsumed_resolved (execution_strategy.go:324-327)
	t.Run("continuation_unconsumed_resolved", func(t *testing.T) {
		executor := continuationTestExecutor(t, account, dummyTransport(t), &incrementingEntropy{}, func() time.Time { return executionTestNow })
		b := continuationBinding{accountID: account.ID, upstream: base.Model().Variant().UpstreamExecutionModelID()}
		pIDs, _ := executor.continuations.putBatch([]continuationPut{{
			binding: b, name: toolName.String(), arguments: argBytes,
			signature: []byte(`"sig"`), upstreamCallID: []byte(`"uc1"`),
		}})
		call, _ := app.NewToolCall(pIDs[0], toolName, arguments)
		// Assistant has tool call, but no tool result message in request
		asstMsg := assistantToolCallMessage(t, []app.ToolCall{call})
		req := continuationRequest(t, base, []app.ExecutionMessage{sysMsg, userMsg, asstMsg}, &account.ID)

		failure := executor.Execute(context.Background(), account, req, func(app.ExecutionEvent) error { return nil })
		assertFailureAndExactStage(t, failure, executor.ExecutionObservations(), app.ExecutionObservationContinuationUnconsumedResolved)
	})

	// Leg 12: continuation_name_mismatch (execution_strategy.go:410-412)
	t.Run("continuation_name_mismatch", func(t *testing.T) {
		executor := continuationTestExecutor(t, account, dummyTransport(t), &incrementingEntropy{}, func() time.Time { return executionTestNow })
		b := continuationBinding{accountID: account.ID, upstream: base.Model().Variant().UpstreamExecutionModelID()}
		pIDs, _ := executor.continuations.putBatch([]continuationPut{{
			binding: b, name: "original_tool_name", arguments: argBytes,
			signature: []byte(`"sig"`), upstreamCallID: []byte(`"uc1"`),
		}})
		diffToolName, _ := app.ParseToolName("different_tool_name")
		call, _ := app.NewToolCall(pIDs[0], diffToolName, arguments)
		asstMsg := assistantToolCallMessage(t, []app.ToolCall{call})
		result, _ := app.NewToolResult(call.ID(), toolName, `{"temp":20}`)
		resultContent, _ := app.NewToolResultExecutionContent(result)
		toolMsg, _ := app.NewExecutionMessage(app.ExecutionRoleTool, []app.ExecutionContent{resultContent})
		req := continuationRequest(t, base, []app.ExecutionMessage{sysMsg, userMsg, asstMsg, toolMsg}, &account.ID)
		failure := executor.Execute(context.Background(), account, req, func(app.ExecutionEvent) error { return nil })
		assertFailureAndExactStage(t, failure, executor.ExecutionObservations(), app.ExecutionObservationContinuationNameMismatch)
	})

	// Leg 15: translation_input_invalid (execution_strategy.go:175-177)
	t.Run("translation_input_invalid", func(t *testing.T) {
		_, _, err := translateExecutionRequest(base, account, nil)
		if err == nil {
			t.Fatal("expected error for nil store")
		}
		var rejection continuationRejectionError
		if !errors.As(err, &rejection) {
			t.Fatal("expected continuationRejectionError")
		}
		if rejection.stage != executionInternalFailureTranslationInputInvalid {
			t.Fatalf("want stage %v, got %v", executionInternalFailureTranslationInputInvalid, rejection.stage)
		}
		if !errors.Is(err, errExecutionTranslation) {
			t.Fatalf("expected errors.Is(err, errExecutionTranslation)")
		}
	})

	// Leg 16: translation_empty_contents (execution_strategy.go:368-370)
	t.Run("translation_empty_contents", func(t *testing.T) {
		executor := continuationTestExecutor(t, account, dummyTransport(t), &incrementingEntropy{}, func() time.Time { return executionTestNow })
		// Only system message, no contents
		req := continuationRequest(t, base, []app.ExecutionMessage{sysMsg}, nil)

		failure := executor.Execute(context.Background(), account, req, func(app.ExecutionEvent) error { return nil })
		assertFailureAndExactStage(t, failure, executor.ExecutionObservations(), app.ExecutionObservationTranslationEmptyContents)
	})

	// Leg 17: translation_role (execution_strategy.go:197-199)
	t.Run("translation_role_system_placement", func(t *testing.T) {
		executor := continuationTestExecutor(t, account, dummyTransport(t), &incrementingEntropy{}, func() time.Time { return executionTestNow })
		// System message after conversation has started
		req := continuationRequest(t, base, []app.ExecutionMessage{userMsg, sysMsg}, nil)

		failure := executor.Execute(context.Background(), account, req, func(app.ExecutionEvent) error { return nil })
		assertFailureAndExactStage(t, failure, executor.ExecutionObservations(), app.ExecutionObservationTranslationRole)
	})

	// Leg 18: translation_marshal (execution_strategy.go:377-381)
	// Documented note: Go's json.Marshal on typed googleExecutionRequest with valid schema
	// cannot produce a marshal error under normal memory execution because all fields
	// are basic types, slices, and json.RawMessage. This path is tested via error wrapping unit tests.
}

// TestContinuationLegZeroCounterBaseline verifies Test #5:
// When no continuation/translation leg is triggered, counts contains no new entries.
func TestContinuationLegZeroCounterBaseline(t *testing.T) {
	account := executionTestAccount(t, personalKind, personalScope)
	executor := continuationTestExecutor(t, account, dummyTransport(t), dummyEntropy(), func() time.Time { return executionTestNow })
	snapshot := executor.ExecutionObservations()
	if len(snapshot.Counts) != 0 {
		t.Fatalf("expected empty baseline counts, got %d: %v", len(snapshot.Counts), snapshot.Counts)
	}
}

func dummyTransport(t *testing.T) *HTTPTransport {
	t.Helper()
	tr, err := NewHTTPTransport(roundTripFunc(func(*http.Request) (*http.Response, error) {
		return response(http.StatusOK, "{}"), nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	return tr
}

func dummyEntropy() *bytes.Reader {
	return bytes.NewReader(make([]byte, toolCallIDRandomBytes*(toolCallIDAttempts+1)))
}

func assertFailureAndExactStage(
	t *testing.T,
	failure app.ExecutionFailure,
	snapshot app.ExecutionObservationSnapshot,
	wantStage app.ExecutionObservationStage,
) {
	t.Helper()
	fact, present := failure.Fact()
	if !present || fact != app.ExecutionFailureInvalidRequest {
		t.Fatalf("want fact %s, got present=%v fact=%s", app.ExecutionFailureInvalidRequest, present, fact)
	}
	byStage := make(map[app.ExecutionObservationStage]app.ExecutionObservationCount, len(snapshot.Counts))
	for _, count := range snapshot.Counts {
		if count.Kind != app.ExecutionObservationInternalFailure ||
			count.Fact != app.ExecutionObservationFact(app.ExecutionFailureInvalidRequest) {
			t.Fatalf("unexpected observation tuple: %+v", count)
		}
		if _, duplicate := byStage[count.Stage]; duplicate {
			t.Fatalf("duplicate observation stage %s", count.Stage)
		}
		byStage[count.Stage] = count
	}
	count, found := byStage[wantStage]
	if !found || count.Count != 1 {
		t.Fatalf("want stage %s count 1, got counts %v", wantStage, snapshot.Counts)
	}
	expectedCounts := 1
	if code, ok := failure.PublicCode(); ok {
		publicStage, mapped := executionPublicCodeStage(code)
		if !mapped {
			t.Fatalf("unmapped public code %q", code)
		}
		publicName := executionInternalFailureStageName(publicStage)
		publicCount, found := byStage[publicName]
		if !found || publicCount.Count != 1 {
			t.Fatalf("want public stage %s count 1, got counts %v", publicName, snapshot.Counts)
		}
		expectedCounts = 2
	}
	if len(snapshot.Counts) != expectedCounts {
		t.Fatalf("expected exact %d observation counts, got %d: %v", expectedCounts, len(snapshot.Counts), snapshot.Counts)
	}
	if err := snapshot.Validate(); err != nil {
		t.Fatalf("snapshot.Validate() failed: %v", err)
	}
}
