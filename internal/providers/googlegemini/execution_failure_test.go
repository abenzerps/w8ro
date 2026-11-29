package googlegemini

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
)

func googleFailureBody(status, reason, delay string) string {
	details := []string{}
	if reason != "" {
		details = append(details, fmt.Sprintf(`{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":%q,"domain":"sentinel.invalid","metadata":{"private":"SENTINEL_PRIVATE"}}`, reason))
	}
	if delay != "" {
		details = append(details, fmt.Sprintf(`{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":%q}`, delay))
	}
	return fmt.Sprintf(`{"error":{"code":429,"status":%q,"message":"SENTINEL_PRIVATE_MESSAGE","details":[%s]}}`, status, strings.Join(details, ","))
}

func TestGoogleErrorDetailsClassificationHTTPAndSSE(t *testing.T) {
	for _, test := range []struct {
		reason string
		class  app.ExecutionRecoveryClass
		fact   app.ExecutionFailureFact
	}{
		{"MODEL_CAPACITY_EXHAUSTED", app.ExecutionRecoveryCapacity, app.ExecutionFailureDefinitivePreExecutionUnavailable},
		{"CAPACITY_EXHAUSTED", app.ExecutionRecoveryCapacity, app.ExecutionFailureDefinitivePreExecutionUnavailable},
		{"MODEL_OVERLOADED", app.ExecutionRecoveryCapacity, app.ExecutionFailureDefinitivePreExecutionUnavailable},
		{"QUOTA_EXCEEDED", app.ExecutionRecoveryNone, app.ExecutionFailureRateLimited},
		{"QUOTA_EXHAUSTED", app.ExecutionRecoveryNone, app.ExecutionFailureRateLimited},
		{"RATE_LIMIT_EXCEEDED", app.ExecutionRecoveryNone, app.ExecutionFailureRateLimited},
		{"SENTINEL_UNKNOWN_REASON", app.ExecutionRecoveryNone, app.ExecutionFailureRateLimited},
		{"", app.ExecutionRecoveryNone, app.ExecutionFailureRateLimited},
	} {
		for _, sse := range []bool{false, true} {
			account := executionTestAccount(t, personalKind, personalScope)
			request := executionTestRequest(t, "gemini", account, "gemini-classification", true, nil)
			body := googleFailureBody("RESOURCE_EXHAUSTED", test.reason, "1.250s")
			status := 429
			if sse {
				status = 200
				body = "data: " + body + "\n\n"
			}
			transport, _ := NewHTTPTransport(personalProjectRoundTrip(func(*http.Request) (*http.Response, error) { return response(status, body), nil }))
			executor := executionTestExecutor(t, account, transport)
			failure := executor.Execute(t.Context(), account, request, func(app.ExecutionEvent) error { return nil })
			if fact, _ := failure.Fact(); fact != test.fact || failure.RecoveryClass() != test.class || failure.Validate() != nil {
				t.Fatalf("reason class mismatch: sse=%v", sse)
			}
			if test.class == app.ExecutionRecoveryCapacity {
				if delay, present := failure.RecoveryDelay(); !present || delay != 1250*time.Millisecond {
					t.Fatal("RetryInfo delay lost")
				}
			}
			if snapshot := executor.ExecutionObservations(); snapshot.Validate() != nil {
				t.Fatal("invalid observation")
			}
		}
	}
}

func TestUnknownErrorReasonUsesTransientStatusFallback(t *testing.T) {
	body := strings.ReplaceAll(googleFailureBody("UNAVAILABLE", "SENTINEL_UNKNOWN_REASON", "30s"), `"code":429`, `"code":503`)
	fields, ok := decodeGoogleExecutionError([]byte(body))
	if !ok {
		t.Fatal("fixture did not decode")
	}
	executor := &Executor{clock: func() time.Time { return executionTestNow }, observations: &executionObservationStore{}}
	failure := executor.classifyProviderFailure(503, "", fields)
	if failure.RecoveryClass() != app.ExecutionRecoveryTransient {
		t.Fatal("unknown reason granted capacity or quota policy")
	}
	if _, present := failure.CapacityRetryAt(); present {
		t.Fatal("unknown reason leaked capacity horizon")
	}
}

func TestGoogleErrorDetailsMalformedOrConflictingCannotAuthorizeCapacity(t *testing.T) {
	valid := `{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"MODEL_OVERLOADED"}`
	for _, details := range []string{
		`{}`, `null`, `[null]`, `[` + valid + `,null]`, `[` + valid + `,` + valid + `]`,
		`[` + valid + `,{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"1s"},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"2s"}]`,
		`[{"@type":"google.rpc.ErrorInfo","reason":"MODEL_OVERLOADED"}]`,
		`[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"MODEL_OVERLOADED","reason":"QUOTA_EXHAUSTED"}]`,
		`[` + strings.Repeat(`{},`, 16) + valid + `]`,
	} {
		body := `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":` + details + `}}`
		fields, _ := decodeGoogleExecutionError([]byte(body))
		executor := &Executor{clock: func() time.Time { return executionTestNow }, observations: &executionObservationStore{}}
		failure := executor.classifyProviderFailure(429, "", fields)
		if failure.RecoveryClass() != app.ExecutionRecoveryNone {
			t.Fatal("malformed details granted recovery")
		}
	}
	for _, value := range []string{"1ms", "-1s", "+1s", "1e2s", ".1s", "1.s", "1.0000000001s", "2764800.000000001s"} {
		if _, ok := parseGoogleRetryDelay(value); ok {
			t.Fatal("invalid duration accepted")
		}
	}
}

type brokenExecutionBody struct{}

func (brokenExecutionBody) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }
func (brokenExecutionBody) Close() error             { return nil }

func TestConnectionRetryRequiresMissingHeadersAndNeverExecutionTimeout(t *testing.T) {
	for _, status := range []int{0, 200, 503} {
		account := executionTestAccount(t, personalKind, personalScope)
		request := executionTestRequest(t, "gemini", account, "gemini-connection", true, nil)
		transport, _ := NewHTTPTransport(personalProjectRoundTrip(func(*http.Request) (*http.Response, error) {
			if status == 0 {
				return nil, io.ErrUnexpectedEOF
			}
			r := response(status, "")
			r.Body = brokenExecutionBody{}
			return r, nil
		}))
		failure := executionTestExecutor(t, account, transport).Execute(t.Context(), account, request, func(app.ExecutionEvent) error { return nil })
		want := app.ExecutionRecoveryTransient
		if status == 200 {
			want = app.ExecutionRecoveryNone
		}
		if failure.RecoveryClass() != want {
			t.Fatal("header boundary lost")
		}
		if status == 200 {
			if fact, _ := failure.Fact(); fact != app.ExecutionFailureAmbiguousTransport {
				t.Fatal("200 disconnect opened failover")
			}
		}
	}
	ctx, cancel := context.WithCancelCause(t.Context())
	cancel(errExecutionIdleTimeout)
	executor := &Executor{observations: &executionObservationStore{}}
	state := &executionState{}
	failure := executor.recordContextFailure(ctx, state, newExecutionFailure(app.ExecutionFailureDefinitivePreExecutionUnavailable), executionInternalFailureExecutionPostTransport)
	if failure.RecoveryClass() != app.ExecutionRecoveryNone {
		t.Fatal("timeout granted recovery")
	}
}

func FuzzGoogleExecutionErrorDetails(f *testing.F) {
	f.Add([]byte(`{"error":{"code":429,"message":"Resource has been exhausted (e.g. check quota).","status":"RESOURCE_EXHAUSTED"}}`))
	for _, seed := range []string{`{"error":{"status":"NOT_FOUND"}}`, `{"error":{"code":404,"status":"NOT_FOUND"}}`, `{"error":{"code":403,"status":"PERMISSION_DENIED"}}`, `{"error":{"details":[{"reason":"UNSUPPORTED_CLIENT"}]}}`, `{"error":{"message":"This client is no longer supported"}}`, `{"error":{"details":[{"reason":"UNSUPPORTED_CLIENT"},{"reason":"QUOTA_EXCEEDED"}]}}`} {
		f.Add([]byte(seed))
	}
	f.Add([]byte(googleFailureBody("RESOURCE_EXHAUSTED", "MODEL_OVERLOADED", "1.5s")))
	f.Add([]byte(googleFailureBody("RESOURCE_EXHAUSTED", "QUOTA_EXHAUSTED", "30s")))
	f.Add([]byte(`{"error":{"details":null}}`))
	f.Add([]byte(resetFailureBody("QUOTA_EXHAUSTED", "2026-11-02T01:29:46Z", "134986s", "134986s")))
	f.Add([]byte(resetFailureBody("MODEL_OVERLOADED", "malformed", "999999999999999999999s", "-1s")))
	f.Add([]byte(resetFailureBody("QUOTA_EXHAUSTED", "", "", "37h29m46.123s")))
	f.Add([]byte(resetFailureBody("QUOTA_EXHAUSTED", "", "", "-37h29m46s")))
	f.Fuzz(func(t *testing.T, data []byte) {
		fields, ok := decodeGoogleExecutionError(data)
		if !ok {
			return
		}
		if len(fields.reason) > 128 || fields.hasRetryDelay && (fields.retryDelay < 0 || fields.retryDelay > maxExecutionResetHorizon) {
			t.Fatal("unbounded details")
		}
		executor := &Executor{clock: func() time.Time { return executionTestNow }, observations: &executionObservationStore{}}
		if failure := executor.classifyModelExecutionFailure(429, nil, fields, false, app.ExecutionRequest{}); failure.Validate() != nil {
			t.Fatal("invalid typed failure")
		}
	})
}

func TestExecutionGenerationMayAdvanceButNeverRegress(t *testing.T) {
	expected := executionTestAccount(t, personalKind, personalScope)
	expected.CredentialGeneration, _ = accounts.NewGeneration(2)
	for _, value := range []uint64{1, 2, 3} {
		current := expected
		current.CredentialGeneration, _ = accounts.NewGeneration(value)
		if sameOrNewerExecutionAccount(expected, current, current.CredentialGeneration) != (value >= 2) {
			t.Fatal("generation ordering lost")
		}
		if sameExecutionAccount(expected, current, current.CredentialGeneration) != (value == 2) {
			t.Fatal("evidence generation pin lost")
		}
		wrong, _ := accounts.NewGeneration(4)
		if sameOrNewerExecutionAccount(expected, current, wrong) {
			t.Fatal("callback generation mismatch accepted")
		}
	}
}

func resetFailureBody(reason, timestamp, delay, resetDelay string) string {
	return fmt.Sprintf(`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":%q,"metadata":{"quotaResetTimeStamp":%q,"quotaResetDelay":%q}},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":%q}]}}`, reason, timestamp, resetDelay, delay)
}

func TestGoogleResetSourcesHaveIndependentValidationAndOrderedPrecedence(t *testing.T) {
	now := time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		name, timestamp, delay, resetDelay, header string
		want                                       time.Duration
		present                                    bool
	}{
		{"timestamp first", now.Add(4 * time.Hour).Format(time.RFC3339Nano), "10800s", "7200s", "3600", 4 * time.Hour, true},
		{"retry delay second", "", "10800s", "7200s", "3600", 3 * time.Hour, true},
		{"metadata delay third", "", "", "7200s", "3600", 2 * time.Hour, true},
		{"header last", "", "", "", "134986", 134986 * time.Second, true},
		{"owner long reset", now.Add(134986 * time.Second).Format(time.RFC3339Nano), "134986s", "", "", 134986 * time.Second, true},
		{"past timestamp falls through", now.Add(-time.Second).Format(time.RFC3339Nano), "60s", "", "", time.Minute, true},
		{"invalid delay falls through", "bad", "-1s", "120s", "60", 2 * time.Minute, true},
		{"boundary", now.Add(32 * 24 * time.Hour).Format(time.RFC3339Nano), "", "", "", 32 * 24 * time.Hour, true},
		{"over boundary", now.Add(32*24*time.Hour + time.Nanosecond).Format(time.RFC3339Nano), "2764800.000000001s", "2764801s", "2764801", 0, false},
		{"past only", now.Add(-time.Nanosecond).Format(time.RFC3339Nano), "0s", "0s", "0", 0, false},
		{"http date", "", "", "", now.Add(37 * time.Hour).Format(http.TimeFormat), 37 * time.Hour, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			for _, reason := range []string{"QUOTA_EXHAUSTED", "MODEL_OVERLOADED"} {
				fields, ok := decodeGoogleExecutionError([]byte(resetFailureBody(reason, test.timestamp, test.delay, test.resetDelay)))
				if !ok || fields.reason != reason {
					t.Fatal("time discarded reason")
				}
				reset := fields.reset(now, test.header)
				if (reset != nil) != test.present || reset != nil && (!reset.Equal(now.Add(test.want)) || reset.Location() != time.UTC) {
					t.Fatalf("reset=%v", reset)
				}
				executor := &Executor{clock: func() time.Time { return now }, observations: &executionObservationStore{}}
				failure := executor.classifyProviderFailure(429, test.header, fields)
				if reason == "MODEL_OVERLOADED" && failure.RecoveryClass() != app.ExecutionRecoveryCapacity {
					t.Fatal("time invalidated capacity")
				}
				if reason == "QUOTA_EXHAUSTED" {
					if fact, _ := failure.Fact(); fact != app.ExecutionFailureRateLimited {
						t.Fatal("time invalidated quota")
					}
				}
			}
		})
	}
}

func TestGoogleLongResetHasSameHTTPAndSSEMeaning(t *testing.T) {
	for _, sse := range []bool{false, true} {
		account := executionTestAccount(t, personalKind, personalScope)
		request := executionTestRequest(t, "gemini", account, "gemini-long-reset", true, nil)
		reset := executionTestNow.Add(134986 * time.Second)
		body := resetFailureBody("QUOTA_EXHAUSTED", reset.Format(time.RFC3339Nano), "134986s", "")
		status := 429
		if sse {
			status = 200
			body = "data: " + body + "\n\n"
		}
		transport, _ := NewHTTPTransport(personalProjectRoundTrip(func(*http.Request) (*http.Response, error) { return response(status, body), nil }))
		failure := executionTestExecutor(t, account, transport).Execute(t.Context(), account, request, func(app.ExecutionEvent) error { return nil })
		actual, present := failure.Reset()
		if !present || !actual.Equal(reset) || failure.Validate() != nil {
			t.Fatal("long HTTP/SSE reset lost")
		}
	}
}

func TestQuotaResetDelayAcceptsBoundedGoDurationsWithoutChangingRetryInfo(t *testing.T) {
	now := executionTestNow
	for _, test := range []struct {
		value string
		want  time.Duration
		valid bool
	}{
		{"37h29m46s", 134986 * time.Second, true},
		{"134986s", 134986 * time.Second, true},
		{"37h29m46.123s", 134986*time.Second + 123*time.Millisecond, true},
		{"768h", 32 * 24 * time.Hour, true},
		{"-37h29m46s", 0, false}, {"-0s", 0, false},
		{strings.Repeat("1", 33) + "s", 0, false}, {"37hours", 0, false}, {"768h0.000000001s", 0, false},
	} {
		t.Run(test.value, func(t *testing.T) {
			fields, ok := decodeGoogleExecutionError([]byte(resetFailureBody("QUOTA_EXHAUSTED", "", "", test.value)))
			if !ok || fields.reason != "QUOTA_EXHAUSTED" {
				t.Fatal("duration discarded reason")
			}
			reset := fields.reset(now, "")
			if (reset != nil) != test.valid || reset != nil && !reset.Equal(now.Add(test.want)) {
				t.Fatalf("reset=%v valid=%v", reset, test.valid)
			}
			executor := &Executor{clock: func() time.Time { return now }, observations: &executionObservationStore{}}
			failure := executor.classifyProviderFailure(429, "", fields)
			fact, _ := failure.Fact()
			actual, present := failure.Reset()
			if fact != app.ExecutionFailureRateLimited || present != test.valid || present && !actual.Equal(now.Add(test.want)) {
				t.Fatal("typed reset or class changed")
			}
		})
	}
	for _, value := range []string{"37h29m46s", "37h29m46.123s"} {
		if _, ok := parseGoogleRetryDelay(value); ok {
			t.Fatal("RetryInfo accepted Go duration grammar")
		}
	}
}
