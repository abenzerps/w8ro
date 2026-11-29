package googlegemini

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
)

const unexplainedExecutionError = `{"error":{"code":429,"message":"Resource has been exhausted (e.g. check quota).","status":"RESOURCE_EXHAUSTED"}}`

func TestUnexplainedRefusalRequiresValidEnvelopeEmptyDetailsAndNoRetryHeader(t *testing.T) {
	for _, test := range []struct {
		name     string
		status   int
		body     string
		headers  []string
		want     app.ExecutionFailureFact
		recovery app.ExecutionRecoveryClass
		reset    bool
		wantSSE  app.ExecutionFailureFact
	}{
		{name: "HTTP status alone", status: 429, body: `{"error":{}}`, want: app.ExecutionFailureUpstreamRefused, wantSSE: app.ExecutionFailureAmbiguousTransport},
		{name: "measured absent details", status: 429, body: unexplainedExecutionError, want: app.ExecutionFailureUpstreamRefused},
		{name: "empty details", status: 429, body: googleFailureBody("RESOURCE_EXHAUSTED", "", ""), want: app.ExecutionFailureUpstreamRefused},
		{name: "whitespace empty array", status: 429, body: `{"error":{"code":429,"details":[  ]}}`, want: app.ExecutionFailureUpstreamRefused},
		{name: "message is not a classifier input", status: 429, body: `{"error":{"code":429,"message":"no longer supported; quota exceeded; SENTINEL_PRIVATE"}}`, want: app.ExecutionFailureUpstreamRefused},
		{name: "structured code", status: 400, body: `{"error":{"code":429}}`, want: app.ExecutionFailureUpstreamRefused},
		{name: "structured status", status: 400, body: `{"error":{"status":"RESOURCE_EXHAUSTED"}}`, want: app.ExecutionFailureUpstreamRefused},
		{name: "empty header ignored", status: 429, body: unexplainedExecutionError, headers: []string{""}, want: app.ExecutionFailureUpstreamRefused},
		{name: "multiple empty headers ignored", status: 429, body: unexplainedExecutionError, headers: []string{"", ""}, want: app.ExecutionFailureUpstreamRefused},
		{name: "structured auth precedes HTTP quota with status", status: 429, body: `{"error":{"code":401,"status":"UNAUTHENTICATED"}}`, want: app.ExecutionFailureDefinitiveAuthRejection, recovery: app.ExecutionRecoveryAuthRefresh},
		{name: "structured auth precedes HTTP quota without status", status: 429, body: `{"error":{"code":401}}`, want: app.ExecutionFailureDefinitiveAuthRejection, recovery: app.ExecutionRecoveryAuthRefresh},
		{name: "compatibility precedes quota", status: 429, body: googleFailureBody("RESOURCE_EXHAUSTED", "UNSUPPORTED_CLIENT", ""), want: app.ExecutionFailureCompatibilityUpdateRequired},
		{name: "model entitlement precedes quota", status: 404, body: `{"error":{"code":404,"status":"NOT_FOUND"}}`, want: app.ExecutionFailureModelNotEntitled},
		{name: "noncapacity 503 remains transient", status: 503, body: `{"error":{"code":503,"status":"UNAVAILABLE"}}`, want: app.ExecutionFailureDefinitivePreExecutionUnavailable, recovery: app.ExecutionRecoveryTransient},
		{name: "reason without time", status: 429, body: googleFailureBody("RESOURCE_EXHAUSTED", "QUOTA_EXHAUSTED", ""), want: app.ExecutionFailureRateLimited},
		{name: "unknown reason", status: 429, body: googleFailureBody("RESOURCE_EXHAUSTED", "SENTINEL_UNKNOWN", ""), want: app.ExecutionFailureRateLimited},
		{name: "retry info", status: 429, body: googleFailureBody("RESOURCE_EXHAUSTED", "", "30s"), want: app.ExecutionFailureRateLimited, reset: true},
		{name: "quota reset delay", status: 429, body: resetFailureBody("QUOTA_EXHAUSTED", "", "", "37h29m46.123s"), want: app.ExecutionFailureRateLimited, reset: true},
		{name: "quota timestamp", status: 429, body: resetFailureBody("QUOTA_EXHAUSTED", executionTestNow.Add(time.Hour).Format(time.RFC3339), "", ""), want: app.ExecutionFailureRateLimited, reset: true},
		{name: "valid header", status: 429, body: unexplainedExecutionError, headers: []string{"60"}, want: app.ExecutionFailureRateLimited, reset: true},
		{name: "invalid header", status: 429, body: unexplainedExecutionError, headers: []string{"SENTINEL_INVALID"}, want: app.ExecutionFailureRateLimited},
		{name: "whitespace header is invalid not absent", status: 429, body: unexplainedExecutionError, headers: []string{" "}, want: app.ExecutionFailureRateLimited},
		{name: "multiple filled headers", status: 429, body: unexplainedExecutionError, headers: []string{"60", "120"}, want: app.ExecutionFailureRateLimited},
		{name: "filled and empty header", status: 429, body: unexplainedExecutionError, headers: []string{"", "60"}, want: app.ExecutionFailureRateLimited},
		{name: "null details", status: 429, body: `{"error":{"code":429,"details":null}}`, want: app.ExecutionFailureRateLimited},
		{name: "unknown detail", status: 429, body: `{"error":{"code":429,"details":[{"@type":"sentinel.Unknown"}]}}`, want: app.ExecutionFailureRateLimited},
		{name: "empty detail object", status: 429, body: `{"error":{"code":429,"details":[{}]}}`, want: app.ExecutionFailureRateLimited},
		{name: "wrong detail shape", status: 429, body: `{"error":{"code":429,"details":{}}}`, want: app.ExecutionFailureRateLimited},
		{name: "bad detail element", status: 429, body: `{"error":{"code":429,"details":[null]}}`, want: app.ExecutionFailureRateLimited},
		{name: "invalid retry detail", status: 429, body: googleFailureBody("RESOURCE_EXHAUSTED", "", "invalid"), want: app.ExecutionFailureRateLimited},
		{name: "broken json", status: 429, body: `{"error":`, want: app.ExecutionFailureRateLimited, wantSSE: app.ExecutionFailureAmbiguousTransport},
		{name: "missing error envelope", status: 429, body: `{}`, want: app.ExecutionFailureRateLimited, wantSSE: app.ExecutionFailureAmbiguousTransport},
		{name: "duplicate key", status: 429, body: `{"error":{"code":429,"code":429}}`, want: app.ExecutionFailureRateLimited, wantSSE: app.ExecutionFailureAmbiguousTransport},
		{name: "invalid utf8", status: 429, body: "{\"error\":{\"message\":\"\xff\"}}", want: app.ExecutionFailureRateLimited, wantSSE: app.ExecutionFailureAmbiguousTransport},
		{name: "oversize error", status: 429, body: `{"error":{"code":429,"message":"` + strings.Repeat("x", maxExecutionErrorBytes) + `"}}`, want: app.ExecutionFailureRateLimited, wantSSE: app.ExecutionFailureAmbiguousTransport},
		{name: "capacity 429", status: 429, body: googleFailureBody("RESOURCE_EXHAUSTED", "MODEL_OVERLOADED", "1s"), want: app.ExecutionFailureDefinitivePreExecutionUnavailable, recovery: app.ExecutionRecoveryCapacity},
		{name: "capacity 503", status: 503, body: strings.ReplaceAll(googleFailureBody("UNAVAILABLE", "MODEL_OVERLOADED", "1s"), `"code":429`, `"code":503`), want: app.ExecutionFailureDefinitivePreExecutionUnavailable, recovery: app.ExecutionRecoveryCapacity},
		{name: "400 quota reason", status: 400, body: `{"error":{"code":400,"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXCEEDED"}]}}`, want: app.ExecutionFailureRateLimited},
		{name: "403 quota reason", status: 403, body: `{"error":{"code":403,"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED"}]}}`, want: app.ExecutionFailureRateLimited},
		{name: "400 quota phrase", status: 400, body: `{"error":{"code":400,"message":"quota exceeded"}}`, want: app.ExecutionFailureRateLimited, wantSSE: app.ExecutionFailureInvalidRequest},
		{name: "403 quota phrase", status: 403, body: `{"error":{"code":403,"message":"rate limit exceeded"}}`, want: app.ExecutionFailureRateLimited, wantSSE: app.ExecutionFailurePermissionDenied},
	} {
		for _, sse := range []bool{false, true} {
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/sse=%v/stream=%v", test.name, sse, stream), func(t *testing.T) {
					account := executionTestAccount(t, personalKind, personalScope)
					request := executionTestRequest(t, "gemini", account, "gemini-refusal", stream, nil)
					transport, _ := NewHTTPTransport(personalProjectRoundTrip(func(*http.Request) (*http.Response, error) {
						status, body := test.status, test.body
						if sse {
							status = http.StatusOK
							body = "data: " + body + "\n\n"
						}
						result := response(status, body)
						for _, value := range test.headers {
							result.Header.Add("Retry-After", value)
						}
						return result, nil
					}))
					executor := executionTestExecutor(t, account, transport)
					failure := executor.Execute(t.Context(), account, request, func(app.ExecutionEvent) error {
						t.Fatal("error response emitted an event")
						return nil
					})
					want := test.want
					if sse && test.wantSSE != "" {
						want = test.wantSSE
					}
					if fact, _ := failure.Fact(); fact != want || failure.Validate() != nil || failure.RecoveryClass() != test.recovery {
						t.Fatalf("failure=%v recovery=%v want=%v/%v", fact, failure.RecoveryClass(), want, test.recovery)
					}
					if _, present := failure.Reset(); present != test.reset {
						t.Fatalf("reset presence=%v want=%v", present, test.reset)
					}
					snapshot := executor.ExecutionObservations()
					if snapshot.Validate() != nil {
						t.Fatal("invalid observations")
					}
					var quotaCount, authCount uint64
					for _, count := range snapshot.Counts {
						if count.Kind == app.ExecutionObservationFailureClass && count.Fact == "quota" {
							quotaCount += count.Count
						}
						if count.Kind == app.ExecutionObservationFailureClass && count.Fact == "auth" {
							authCount += count.Count
						}
						if count.Fact == app.ExecutionObservationFact(app.ExecutionFailureUpstreamRefused) ||
							want == app.ExecutionFailureUpstreamRefused && (count.Kind == app.ExecutionObservationFailureClass || count.Kind == app.ExecutionObservationInternalFailure) {
							t.Fatalf("refusal changed closed failure observations: %v", count)
						}
					}
					if want == app.ExecutionFailureRateLimited && quotaCount != 1 {
						t.Fatalf("quota observations=%d want=1", quotaCount)
					}
					if test.recovery == app.ExecutionRecoveryAuthRefresh && (authCount != 1 || quotaCount != 0) {
						t.Fatalf("auth/quota observations=%d/%d want=1/0", authCount, quotaCount)
					}
				})
			}
		}
	}
}

func TestUnexplainedRefusalAfterFirstEventKeepsResponseStartedAndQuotaObservation(t *testing.T) {
	account := executionTestAccount(t, personalKind, personalScope)
	for _, stream := range []bool{false, true} {
		request := executionTestRequest(t, "gemini", account, "gemini-refusal-boundary", stream, nil)
		transport, _ := NewHTTPTransport(personalProjectRoundTrip(func(*http.Request) (*http.Response, error) {
			return response(200, "data: "+`{"response":{"candidates":[{"content":{"parts":[{"text":"partial"}]}}]}}`+"\n\ndata: "+unexplainedExecutionError+"\n\n"), nil
		}))
		executor := executionTestExecutor(t, account, transport)
		failure := executor.Execute(t.Context(), account, request, func(app.ExecutionEvent) error { return nil })
		if fact, _ := failure.Fact(); fact != app.ExecutionFailureResponseStarted {
			t.Fatalf("post-event failure=%v", fact)
		}
		found := false
		for _, count := range executor.ExecutionObservations().Counts {
			if count.Kind == app.ExecutionObservationFailureClass && count.Fact == "quota" && count.Count == 1 {
				found = true
			}
		}
		if !found {
			t.Fatal("post-event quota observation changed")
		}
	}
}
