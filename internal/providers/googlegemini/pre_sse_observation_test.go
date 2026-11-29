package googlegemini

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
)

type errReadCloser struct {
	err error
}

func (r *errReadCloser) Read(p []byte) (int, error) {
	return 0, r.err
}

func (r *errReadCloser) Close() error {
	return nil
}

var preSSEStages = map[app.ExecutionObservationStage]bool{
	app.ExecutionObservationProjectLoadHTTPFailure:  true,
	app.ExecutionObservationProjectLoadTransport:    true,
	app.ExecutionObservationProjectLoadReadOverflow: true,
	app.ExecutionObservationProjectLoadDecode:       true,
	app.ExecutionObservationExecutionHTTPFailure:    true,
	app.ExecutionObservationExecutionPostTransport:  true,
}

func testExecutorForAccountAndTransport(t *testing.T, account accounts.Account, transport *HTTPTransport) *Executor {
	t.Helper()
	executor, err := NewExecutor(
		&testExecutionCredentialPort{account: account, token: []byte("TEST_TOKEN")},
		transport,
		func() time.Time { return executionTestNow },
	)
	if err != nil {
		t.Fatal(err)
	}
	return executor
}

func TestPreSSEObservation_ProjectLoadPaths(t *testing.T) {
	account := executionTestAccount(t, personalKind, personalScope)
	request := executionTestRequest(t, "gemini", account, "gemini-3.6-flash-low", false, nil)

	tests := []struct {
		name      string
		roundTrip func(*http.Request) (*http.Response, error)
		wantFact  app.ExecutionFailureFact
		wantStage app.ExecutionObservationStage
	}{
		{
			name: "transport_error",
			roundTrip: func(req *http.Request) (*http.Response, error) {
				return nil, errors.New("connection reset by peer")
			},
			wantFact:  app.ExecutionFailureAmbiguousTransport,
			wantStage: app.ExecutionObservationProjectLoadTransport,
		},
		{
			name: "http_400_rate_limited",
			roundTrip: func(req *http.Request) (*http.Response, error) {
				return response(http.StatusBadRequest, `{"error":{"message":"Resource has been exhausted (quota exceeded)."}}`), nil
			},
			wantFact:  app.ExecutionFailureRateLimited,
			wantStage: app.ExecutionObservationProjectLoadHTTPFailure,
		},
		{
			name: "http_401_unauthenticated",
			roundTrip: func(req *http.Request) (*http.Response, error) {
				return response(http.StatusUnauthorized, `{"error":{"status":"UNAUTHENTICATED","message":"Invalid token"}}`), nil
			},
			wantFact:  app.ExecutionFailureDefinitiveAuthRejection,
			wantStage: app.ExecutionObservationProjectLoadHTTPFailure,
		},
		{
			name: "http_401_plain_permission_denied",
			roundTrip: func(req *http.Request) (*http.Response, error) {
				return response(http.StatusUnauthorized, `{"error":{"message":"Plain unauthorized"}}`), nil
			},
			wantFact:  app.ExecutionFailureDefinitiveAuthRejection,
			wantStage: app.ExecutionObservationProjectLoadHTTPFailure,
		},
		{
			name: "http_403_permission_denied",
			roundTrip: func(req *http.Request) (*http.Response, error) {
				return response(http.StatusForbidden, `{"error":{"message":"Forbidden access"}}`), nil
			},
			wantFact:  app.ExecutionFailurePermissionDenied,
			wantStage: app.ExecutionObservationProjectLoadHTTPFailure,
		},
		{
			name: "http_429_rate_limited",
			roundTrip: func(req *http.Request) (*http.Response, error) {
				return response(http.StatusTooManyRequests, `{"error":{"message":"Too many requests"}}`), nil
			},
			wantFact:  app.ExecutionFailureRateLimited,
			wantStage: app.ExecutionObservationProjectLoadHTTPFailure,
		},
		{
			name: "http_503_unavailable",
			roundTrip: func(req *http.Request) (*http.Response, error) {
				return response(http.StatusServiceUnavailable, `{"error":{"status":"UNAVAILABLE","message":"Backend overloaded"}}`), nil
			},
			wantFact:  app.ExecutionFailureDefinitivePreExecutionUnavailable,
			wantStage: app.ExecutionObservationProjectLoadHTTPFailure,
		},
		{
			name: "http_503_plain_ambiguous_transport",
			roundTrip: func(req *http.Request) (*http.Response, error) {
				return response(http.StatusServiceUnavailable, `{"error":{"message":"Service down"}}`), nil
			},
			wantFact:  app.ExecutionFailureDefinitivePreExecutionUnavailable,
			wantStage: app.ExecutionObservationProjectLoadHTTPFailure,
		},
		{
			name: "body_read_error",
			roundTrip: func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       &errReadCloser{err: errors.New("read broken")},
				}, nil
			},
			wantFact:  app.ExecutionFailureAmbiguousTransport,
			wantStage: app.ExecutionObservationProjectLoadReadOverflow,
		},
		{
			name: "body_overflow_oversized",
			roundTrip: func(req *http.Request) (*http.Response, error) {
				bigBody := strings.Repeat("x", 65*1024)
				return response(http.StatusOK, bigBody), nil
			},
			wantFact:  app.ExecutionFailureAmbiguousTransport,
			wantStage: app.ExecutionObservationProjectLoadReadOverflow,
		},
		{
			name: "decode_error_invalid_json",
			roundTrip: func(req *http.Request) (*http.Response, error) {
				return response(http.StatusOK, `not-valid-json`), nil
			},
			wantFact:  app.ExecutionFailureAmbiguousTransport,
			wantStage: app.ExecutionObservationProjectLoadDecode,
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			transport, err := NewHTTPTransport(roundTripFunc(tt.roundTrip))
			if err != nil {
				t.Fatal(err)
			}
			executor := testExecutorForAccountAndTransport(t, account, transport)
			failure := executor.Execute(context.Background(), account, request, func(app.ExecutionEvent) error { return nil })
			fact, present := failure.Fact()
			if !present || fact != tt.wantFact {
				t.Fatalf("want failure fact %s, got present=%v fact=%s", tt.wantFact, present, fact)
			}

			snapshot := executor.ExecutionObservations()
			if err := snapshot.Validate(); err != nil {
				t.Fatalf("snapshot.Validate() failed: %v", err)
			}
			assertPreSSEObservationCount(t, snapshot, tt.wantFact, tt.wantStage, 1)
		})
	}
}

func TestPreSSEObservation_ProjectLoadContextCancellation(t *testing.T) {
	account := executionTestAccount(t, personalKind, personalScope)
	request := executionTestRequest(t, "gemini", account, "gemini-3.6-flash-low", false, nil)

	ctx, cancel := context.WithCancel(context.Background())

	transport, err := NewHTTPTransport(roundTripFunc(func(req *http.Request) (*http.Response, error) {
		cancel()
		return nil, context.Canceled
	}))
	if err != nil {
		t.Fatal(err)
	}
	executor := testExecutorForAccountAndTransport(t, account, transport)
	failure := executor.Execute(ctx, account, request, func(app.ExecutionEvent) error { return nil })
	fact, present := failure.Fact()
	if !present || fact != app.ExecutionFailureCancellation {
		t.Fatalf("want failure fact cancellation, got present=%v fact=%s", present, fact)
	}

	snapshot := executor.ExecutionObservations()
	if err := snapshot.Validate(); err != nil {
		t.Fatalf("snapshot.Validate() failed: %v", err)
	}
	assertPreSSEObservationCount(t, snapshot, app.ExecutionFailureCancellation, app.ExecutionObservationProjectLoadTransport, 1)
}

func TestPreSSEObservation_ExecutionPostPaths(t *testing.T) {
	account := executionTestAccount(t, personalKind, personalScope)
	request := executionTestRequest(t, "gemini", account, "gemini-3.6-flash-low", false, nil)

	tests := []struct {
		name      string
		roundTrip func(*http.Request) (*http.Response, error)
		wantFact  app.ExecutionFailureFact
		wantStage app.ExecutionObservationStage
	}{
		{
			name: "transport_error",
			roundTrip: personalProjectRoundTrip(func(req *http.Request) (*http.Response, error) {
				return nil, errors.New("post network timeout")
			}),
			wantFact:  app.ExecutionFailureAmbiguousTransport,
			wantStage: app.ExecutionObservationExecutionPostTransport,
		},
		{
			name: "http_400_normal_invalid_request",
			roundTrip: personalProjectRoundTrip(func(req *http.Request) (*http.Response, error) {
				return response(http.StatusBadRequest, `{"error":{"message":"Invalid JSON payload"}}`), nil
			}),
			wantFact:  app.ExecutionFailureInvalidRequest,
			wantStage: app.ExecutionObservationExecutionHTTPFailure,
		},
		{
			name: "http_400_quota_rate_limited",
			roundTrip: personalProjectRoundTrip(func(req *http.Request) (*http.Response, error) {
				return response(http.StatusBadRequest, `{"error":{"message":"Resource has been exhausted (quota exceeded)."}}`), nil
			}),
			wantFact:  app.ExecutionFailureRateLimited,
			wantStage: app.ExecutionObservationExecutionHTTPFailure,
		},
		{
			name: "http_401_unauthenticated",
			roundTrip: personalProjectRoundTrip(func(req *http.Request) (*http.Response, error) {
				return response(http.StatusUnauthorized, `{"error":{"status":"UNAUTHENTICATED","message":"Token expired"}}`), nil
			}),
			wantFact:  app.ExecutionFailureDefinitiveAuthRejection,
			wantStage: app.ExecutionObservationExecutionHTTPFailure,
		},
		{
			name: "http_401_plain_permission_denied",
			roundTrip: personalProjectRoundTrip(func(req *http.Request) (*http.Response, error) {
				return response(http.StatusUnauthorized, `{"error":{"message":"Unauthorized request"}}`), nil
			}),
			wantFact:  app.ExecutionFailureDefinitiveAuthRejection,
			wantStage: app.ExecutionObservationExecutionHTTPFailure,
		},
		{
			name: "http_403_permission_denied",
			roundTrip: personalProjectRoundTrip(func(req *http.Request) (*http.Response, error) {
				return response(http.StatusForbidden, `{"error":{"message":"Forbidden"}}`), nil
			}),
			wantFact:  app.ExecutionFailurePermissionDenied,
			wantStage: app.ExecutionObservationExecutionHTTPFailure,
		},
		{
			name: "http_429_rate_limited",
			roundTrip: personalProjectRoundTrip(func(req *http.Request) (*http.Response, error) {
				return response(http.StatusTooManyRequests, googleFailureBody("RESOURCE_EXHAUSTED", "QUOTA_EXHAUSTED", "")), nil
			}),
			wantFact:  app.ExecutionFailureRateLimited,
			wantStage: app.ExecutionObservationExecutionHTTPFailure,
		},
		{
			name: "http_503_unavailable",
			roundTrip: personalProjectRoundTrip(func(req *http.Request) (*http.Response, error) {
				return response(http.StatusServiceUnavailable, `{"error":{"status":"UNAVAILABLE","message":"Model overloaded"}}`), nil
			}),
			wantFact:  app.ExecutionFailureDefinitivePreExecutionUnavailable,
			wantStage: app.ExecutionObservationExecutionHTTPFailure,
		},
		{
			name: "http_503_plain_ambiguous_transport",
			roundTrip: personalProjectRoundTrip(func(req *http.Request) (*http.Response, error) {
				return response(http.StatusServiceUnavailable, `{"error":{"message":"Server error"}}`), nil
			}),
			wantFact:  app.ExecutionFailureDefinitivePreExecutionUnavailable,
			wantStage: app.ExecutionObservationExecutionHTTPFailure,
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			transport, err := NewHTTPTransport(roundTripFunc(tt.roundTrip))
			if err != nil {
				t.Fatal(err)
			}
			executor := testExecutorForAccountAndTransport(t, account, transport)
			failure := executor.Execute(context.Background(), account, request, func(app.ExecutionEvent) error { return nil })
			fact, present := failure.Fact()
			if !present || fact != tt.wantFact {
				t.Fatalf("want failure fact %s, got present=%v fact=%s", tt.wantFact, present, fact)
			}

			snapshot := executor.ExecutionObservations()
			if err := snapshot.Validate(); err != nil {
				t.Fatalf("snapshot.Validate() failed: %v", err)
			}
			assertPreSSEObservationCount(t, snapshot, tt.wantFact, tt.wantStage, 1)
		})
	}
}

func TestPreSSEObservation_ExecutionPostContextCancellation(t *testing.T) {
	account := executionTestAccount(t, personalKind, personalScope)
	request := executionTestRequest(t, "gemini", account, "gemini-3.6-flash-low", false, nil)

	ctx, cancel := context.WithCancel(context.Background())

	transport, err := NewHTTPTransport(personalProjectRoundTrip(func(req *http.Request) (*http.Response, error) {
		cancel()
		return nil, context.Canceled
	}))
	if err != nil {
		t.Fatal(err)
	}
	executor := testExecutorForAccountAndTransport(t, account, transport)
	failure := executor.Execute(ctx, account, request, func(app.ExecutionEvent) error { return nil })
	fact, present := failure.Fact()
	if !present || fact != app.ExecutionFailureCancellation {
		t.Fatalf("want failure fact cancellation, got present=%v fact=%s", present, fact)
	}

	snapshot := executor.ExecutionObservations()
	if err := snapshot.Validate(); err != nil {
		t.Fatalf("snapshot.Validate() failed: %v", err)
	}
	assertPreSSEObservationCount(t, snapshot, app.ExecutionFailureCancellation, app.ExecutionObservationExecutionPostTransport, 1)
}

func TestPreSSEObservation_FullSuccessZeroPreSSEFailureTuples(t *testing.T) {
	account := executionTestAccount(t, personalKind, personalScope)
	request := executionTestRequest(t, "gemini", account, "gemini-3.7-flash-high", false, nil)

	transport, err := NewHTTPTransport(personalProjectRoundTrip(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header: http.Header{
				"Content-Type": []string{"text/event-stream"},
			},
			Body: io.NopCloser(strings.NewReader(
				"data: {\"response\":{\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"OK\"}]},\"finishReason\":\"STOP\"}]}}\n\n",
			)),
		}, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	executor := testExecutorForAccountAndTransport(t, account, transport)
	failure := executor.Execute(context.Background(), account, request, func(app.ExecutionEvent) error { return nil })
	if fact, present := failure.Fact(); present {
		t.Fatalf("unexpected execution failure: %s", fact)
	}

	snapshot := executor.ExecutionObservations()
	if err := snapshot.Validate(); err != nil {
		t.Fatalf("snapshot.Validate() failed: %v", err)
	}

	for _, count := range snapshot.Counts {
		if preSSEStages[count.Stage] {
			t.Fatalf("unexpected pre-SSE failure tuple in successful execution: (Kind=%s, Fact=%s, Stage=%s, Count=%d)",
				count.Kind, count.Fact, count.Stage, count.Count)
		}
	}
}

func TestPreSSEObservation_CountersSaturateAtMaxUint64(t *testing.T) {
	store := &executionObservationStore{}
	store.recordInternalFailure(app.ExecutionFailureRateLimited, executionInternalFailureExecutionHTTPFailure)
	store.mu.Lock()
	idx, _ := executionFailureFactObservationIndex(app.ExecutionFailureRateLimited)
	store.internalFailures[idx][executionInternalFailureExecutionHTTPFailure] = math.MaxUint64
	store.mu.Unlock()

	store.recordInternalFailure(app.ExecutionFailureRateLimited, executionInternalFailureExecutionHTTPFailure)

	snapshot := store.snapshot()
	if err := snapshot.Validate(); err != nil {
		t.Fatalf("snapshot.Validate() failed: %v", err)
	}
	assertPreSSEObservationCount(t, snapshot, app.ExecutionFailureRateLimited, app.ExecutionObservationExecutionHTTPFailure, math.MaxUint64)
}

func TestPreSSEObservation_ConcurrentExecutionNoRace(t *testing.T) {
	account := executionTestAccount(t, personalKind, personalScope)
	request := executionTestRequest(t, "gemini", account, "gemini-3.6-flash-low", false, nil)

	transport, err := NewHTTPTransport(personalProjectRoundTrip(func(req *http.Request) (*http.Response, error) {
		return response(http.StatusTooManyRequests, googleFailureBody("RESOURCE_EXHAUSTED", "QUOTA_EXHAUSTED", "")), nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	executor := testExecutorForAccountAndTransport(t, account, transport)

	const goroutines = 20
	var wg sync.WaitGroup
	wg.Add(goroutines)

	for i := 0; i < goroutines; i++ {
		go func() {
			defer wg.Done()
			_ = executor.Execute(context.Background(), account, request, func(app.ExecutionEvent) error { return nil })
			_ = executor.ExecutionObservations()
		}()
	}
	wg.Wait()

	snapshot := executor.ExecutionObservations()
	if err := snapshot.Validate(); err != nil {
		t.Fatalf("snapshot.Validate() failed: %v", err)
	}
	assertPreSSEObservationCount(t, snapshot, app.ExecutionFailureRateLimited, app.ExecutionObservationExecutionHTTPFailure, uint64(goroutines))
}

func TestPreSSEObservation_ZeroLeakNegativeScan(t *testing.T) {
	account := executionTestAccount(t, personalKind, personalScope)
	request := executionTestRequest(t, "gemini", account, "gemini-3.6-flash-low", false, nil)

	transport, err := NewHTTPTransport(personalProjectRoundTrip(func(req *http.Request) (*http.Response, error) {
		return response(http.StatusBadRequest, `{"error":{"message":"SECRET_UPSTREAM_ERROR_MESSAGE_12345"}}`), nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	executor := testExecutorForAccountAndTransport(t, account, transport)
	_ = executor.Execute(context.Background(), account, request, func(app.ExecutionEvent) error { return nil })

	snapshot := executor.ExecutionObservations()
	data, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatalf("json.Marshal failed: %v", err)
	}

	payloadStr := string(data)
	forbiddenSentinels := []string{
		"SECRET_UPSTREAM_ERROR_MESSAGE_12345",
		"gemini-3.6-flash-low",
		"personal-project",
		"ANTIGRAVITY",
		"Bearer",
		account.ID.String(),
	}

	for _, sentinel := range forbiddenSentinels {
		if strings.Contains(payloadStr, sentinel) {
			t.Fatalf("zero-leak violation: snapshot JSON contains forbidden sentinel %q: %s", sentinel, payloadStr)
		}
	}
}

func assertPreSSEObservationCount(
	t *testing.T,
	snapshot app.ExecutionObservationSnapshot,
	wantFact app.ExecutionFailureFact,
	wantStage app.ExecutionObservationStage,
	wantCount uint64,
) {
	t.Helper()
	var found bool
	for _, count := range snapshot.Counts {
		if preSSEStages[count.Stage] {
			if count.Kind == app.ExecutionObservationInternalFailure &&
				count.Fact == app.ExecutionObservationFact(wantFact) &&
				count.Stage == wantStage {
				if count.Count != wantCount {
					t.Fatalf("tuple (Fact=%s, Stage=%s) count = %d, want %d",
						wantFact, wantStage, count.Count, wantCount)
				}
				found = true
			} else {
				t.Fatalf("unexpected unrelated pre-SSE failure tuple in snapshot: Kind=%s Fact=%s Stage=%s Count=%d (expected only Fact=%s Stage=%s)",
					count.Kind, count.Fact, count.Stage, count.Count, wantFact, wantStage)
			}
		}
	}
	if !found {
		t.Fatalf("target tuple (Kind=%s, Fact=%s, Stage=%s) not found in snapshot: %v",
			app.ExecutionObservationInternalFailure, wantFact, wantStage, snapshot.Counts)
	}
}
