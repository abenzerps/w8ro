package googlegemini

import (
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
)

// Compare the complete value, including absent schema/routing fields and time
// presence bits, rather than only the primary failure fact.
func TestProviderFailureClassificationPrecedenceAndRetryHeaders(t *testing.T) {
	for _, test := range []struct {
		name         string
		http         []int
		fields       googleExecutionError
		fact         app.ExecutionFailureFact
		recovery     app.ExecutionRecoveryClass
		observation  app.ExecutionObservationFact
		publicCode   string
		modelRefusal bool
	}{
		{"ambiguous statuses", []int{0, 100, 200, 204, 301, 399, 501, 505, 600}, googleExecutionError{}, app.ExecutionFailureAmbiguousTransport, app.ExecutionRecoveryNone, "", "", false},
		{"other client statuses", []int{400, 404, 408, 409, 418, 499}, googleExecutionError{}, app.ExecutionFailureInvalidRequest, app.ExecutionRecoveryNone, "", "", false},
		{"unauthorized without status", []int{401}, googleExecutionError{}, app.ExecutionFailureDefinitiveAuthRejection, app.ExecutionRecoveryAuthRefresh, "auth", "", false},
		{"permission http", []int{403}, googleExecutionError{}, app.ExecutionFailurePermissionDenied, app.ExecutionRecoveryNone, "permission", "", false},
		{"quota http becomes model refusal", []int{429}, googleExecutionError{}, app.ExecutionFailureRateLimited, app.ExecutionRecoveryNone, "quota", "", true},
		{"transient http", []int{500, 502, 503, 504}, googleExecutionError{}, app.ExecutionFailureDefinitivePreExecutionUnavailable, app.ExecutionRecoveryTransient, "transient", "", false},
		{"compatibility precedes all", []int{0, 200, 400, 401, 403, 404, 429, 503}, googleExecutionError{Code: 429, Status: "RESOURCE_EXHAUSTED", reason: "UNSUPPORTED_CLIENT"}, app.ExecutionFailureCompatibilityUpdateRequired, app.ExecutionRecoveryNone, "", "", false},
		{"message alone does not authorize compatibility", []int{400}, googleExecutionError{Message: "This client is no longer supported"}, app.ExecutionFailureInvalidRequest, app.ExecutionRecoveryNone, "", "", false},
		{"entitlement absent code", []int{0, 200, 404}, googleExecutionError{Status: "NOT_FOUND"}, app.ExecutionFailureModelNotEntitled, app.ExecutionRecoveryNone, "", "", false},
		{"entitlement explicit code", []int{0, 200, 404}, googleExecutionError{Code: 404, codePresent: true, Status: "NOT_FOUND"}, app.ExecutionFailureModelNotEntitled, app.ExecutionRecoveryNone, "", "", false},
		{"explicit zero is not absent", []int{404}, googleExecutionError{codePresent: true, Status: "NOT_FOUND"}, app.ExecutionFailureInvalidRequest, app.ExecutionRecoveryNone, "", "", false},
		{"entitlement does not override permission", []int{403}, googleExecutionError{Code: 404, Status: "NOT_FOUND"}, app.ExecutionFailurePermissionDenied, app.ExecutionRecoveryNone, "permission", "", false},
		{"conflicting entitlement code", []int{404}, googleExecutionError{Code: 500, Status: "NOT_FOUND"}, app.ExecutionFailureDefinitivePreExecutionUnavailable, app.ExecutionRecoveryTransient, "transient", "", false},
		{"structured auth precedes quota and transient", []int{0, 200, 429, 503}, googleExecutionError{Code: 401, Status: "UNAUTHENTICATED"}, app.ExecutionFailureDefinitiveAuthRejection, app.ExecutionRecoveryAuthRefresh, "auth", "", false},
		{"http auth precedes quota", []int{401}, googleExecutionError{Code: 429, Status: "UNAUTHENTICATED"}, app.ExecutionFailureDefinitiveAuthRejection, app.ExecutionRecoveryAuthRefresh, "auth", "", false},
		{"mixed HTTP auth and structured quota with status", []int{401}, googleExecutionError{Code: 429, Status: "UNAUTHENTICATED"}, app.ExecutionFailureDefinitiveAuthRejection, app.ExecutionRecoveryAuthRefresh, "auth", "", false},
		{"mixed HTTP auth and structured quota without status", []int{401}, googleExecutionError{Code: 429}, app.ExecutionFailureDefinitiveAuthRejection, app.ExecutionRecoveryAuthRefresh, "auth", "", false},
		{"mixed HTTP quota and structured auth with status", []int{429}, googleExecutionError{Code: 401, Status: "UNAUTHENTICATED"}, app.ExecutionFailureDefinitiveAuthRejection, app.ExecutionRecoveryAuthRefresh, "auth", "", false},
		{"mixed HTTP quota and structured auth without status", []int{429}, googleExecutionError{Code: 401}, app.ExecutionFailureDefinitiveAuthRejection, app.ExecutionRecoveryAuthRefresh, "auth", "", false},
		{"auth status mismatch", []int{401}, googleExecutionError{Status: "INVALID_ARGUMENT"}, app.ExecutionFailurePermissionDenied, app.ExecutionRecoveryNone, "permission", "", false},
		{"capacity http", []int{429, 503}, googleExecutionError{Status: "UNAVAILABLE", reason: "MODEL_OVERLOADED"}, app.ExecutionFailureDefinitivePreExecutionUnavailable, app.ExecutionRecoveryCapacity, "capacity", "", false},
		{"capacity structured precedes permission", []int{0, 200, 403}, googleExecutionError{Code: 429, Status: "RESOURCE_EXHAUSTED", reason: "CAPACITY_EXHAUSTED"}, app.ExecutionFailureDefinitivePreExecutionUnavailable, app.ExecutionRecoveryCapacity, "capacity", "", false},
		{"capacity needs compatible status", []int{429}, googleExecutionError{Status: "PERMISSION_DENIED", reason: "MODEL_CAPACITY_EXHAUSTED"}, app.ExecutionFailureRateLimited, app.ExecutionRecoveryNone, "quota", "", false},
		{"capacity needs overload code", []int{400}, googleExecutionError{Status: "UNAVAILABLE", reason: "MODEL_CAPACITY_EXHAUSTED"}, app.ExecutionFailureInvalidRequest, app.ExecutionRecoveryNone, "", "", false},
		{"unknown capacity reason", []int{503}, googleExecutionError{Status: "UNAVAILABLE", reason: "SENTINEL_UNKNOWN"}, app.ExecutionFailureDefinitivePreExecutionUnavailable, app.ExecutionRecoveryTransient, "transient", "", false},
		{"validation required http 403", []int{403}, googleExecutionError{Code: 403, codePresent: true, Status: "PERMISSION_DENIED", reason: "VALIDATION_REQUIRED"}, app.ExecutionFailureAccountRestricted, app.ExecutionRecoveryNone, "", "", false},
		{"validation required sse 200 code 403", []int{0, 200}, googleExecutionError{Code: 403, codePresent: true, Status: "PERMISSION_DENIED", reason: "VALIDATION_REQUIRED"}, app.ExecutionFailureAccountRestricted, app.ExecutionRecoveryNone, "", "", false},
		{"validation required sse 200 status only", []int{0, 200}, googleExecutionError{Status: "PERMISSION_DENIED", reason: "VALIDATION_REQUIRED"}, app.ExecutionFailureAccountRestricted, app.ExecutionRecoveryNone, "", "", false},
		{"validation required sse explicit zero code rejected", []int{0, 200}, googleExecutionError{codePresent: true, Status: "PERMISSION_DENIED", reason: "VALIDATION_REQUIRED"}, app.ExecutionFailurePermissionDenied, app.ExecutionRecoveryNone, "permission", "", false},
		{"outer 429 with inner 403 validation required preserves quota", []int{429}, googleExecutionError{Code: 403, codePresent: true, Status: "PERMISSION_DENIED", reason: "VALIDATION_REQUIRED"}, app.ExecutionFailureRateLimited, app.ExecutionRecoveryNone, "quota", "", false},
		{"resource status becomes model refusal before permission", []int{0, 200, 403, 500}, googleExecutionError{Status: "RESOURCE_EXHAUSTED"}, app.ExecutionFailureRateLimited, app.ExecutionRecoveryNone, "quota", "", true},
		{"quota reason http", []int{400, 403}, googleExecutionError{reason: "QUOTA_EXCEEDED"}, app.ExecutionFailureRateLimited, app.ExecutionRecoveryNone, "quota", "", false},
		{"quota reason structured", []int{0, 200, 503}, googleExecutionError{Code: 403, reason: "RATE_LIMIT_EXCEEDED"}, app.ExecutionFailureRateLimited, app.ExecutionRecoveryNone, "quota", "", false},
		{"quota phrase is case insensitive", []int{400, 403}, googleExecutionError{Message: "SENTINEL: RATE LIMIT EXCEEDED"}, app.ExecutionFailureRateLimited, app.ExecutionRecoveryNone, "quota", "", false},
		{"quota phrase requires http status", []int{200}, googleExecutionError{Code: 400, Message: "rate limit exceeded"}, app.ExecutionFailureInvalidRequest, app.ExecutionRecoveryNone, "", "", false},
		{"quota reason alone", []int{200}, googleExecutionError{reason: "QUOTA_EXHAUSTED"}, app.ExecutionFailureAmbiguousTransport, app.ExecutionRecoveryNone, "", "", false},
		{"structured permission precedes transient", []int{200, 503}, googleExecutionError{Code: 403}, app.ExecutionFailurePermissionDenied, app.ExecutionRecoveryNone, "permission", "", false},
		{"permission status precedes transient", []int{200, 503}, googleExecutionError{Status: "PERMISSION_DENIED"}, app.ExecutionFailurePermissionDenied, app.ExecutionRecoveryNone, "permission", "", false},
		{"structured transient precedes context", []int{400}, googleExecutionError{Code: 502, Status: "INVALID_ARGUMENT", Message: "input token count exceeds"}, app.ExecutionFailureDefinitivePreExecutionUnavailable, app.ExecutionRecoveryTransient, "transient", "", false},
		{"context http", []int{400}, googleExecutionError{Status: "INVALID_ARGUMENT", Message: "INPUT TOKEN COUNT EXCEEDS the maximum"}, app.ExecutionFailureInvalidRequest, app.ExecutionRecoveryNone, "", publicCodeContextLengthExceeded, false},
		{"context structured", []int{200}, googleExecutionError{Code: 400, Status: "INVALID_ARGUMENT", Message: "input token count exceeds"}, app.ExecutionFailureInvalidRequest, app.ExecutionRecoveryNone, "", publicCodeContextLengthExceeded, false},
		{"context needs status", []int{400}, googleExecutionError{Message: "input token count exceeds"}, app.ExecutionFailureInvalidRequest, app.ExecutionRecoveryNone, "", "", false},
	} {
		for _, status := range test.http {
			for _, header := range []string{"", "37", executionTestNow.Add(time.Minute).Format(http.TimeFormat), "SENTINEL_BAD_HEADER"} {
				for _, path := range []string{"provider", "model"} {
					t.Run(fmt.Sprintf("%s/%d/%s/%s", test.name, status, header, path), func(t *testing.T) {
						observations := &executionObservationStore{}
						rejected := 0
						executor := &Executor{clock: func() time.Time { return executionTestNow }, observations: observations,
							transport: &HTTPTransport{compatibilityRejected: func() { rejected++ }}}
						var got app.ExecutionFailure
						fact, observation := test.fact, test.observation
						if path == "provider" {
							got = executor.classifyProviderFailure(status, header, test.fields)
						} else {
							fields := decodedClassificationFields(t, test.fields)
							got = executor.classifyModelExecutionFailure(status, http.Header{"Retry-After": {header}}, fields, false, app.ExecutionRequest{})
							// Only these named quota rows have a valid detail-free envelope
							// and become unexplained refusals when Retry-After is empty.
							if test.modelRefusal && header == "" {
								fact, observation = app.ExecutionFailureUpstreamRefused, ""
							}
						}
						want, err := app.NewExecutionFailure(fact)
						if test.recovery != app.ExecutionRecoveryNone {
							want, err = app.NewRecoverableExecutionFailure(test.recovery, nil, time.Time{})
						} else if test.publicCode != "" {
							want, err = app.NewPublicCodeExecutionFailure(fact, test.publicCode)
						} else if fact == app.ExecutionFailureRateLimited {
							var reset *time.Time
							if header == "37" {
								value := executionTestNow.Add(37 * time.Second)
								reset = &value
							} else if header == executionTestNow.Add(time.Minute).Format(http.TimeFormat) {
								value := executionTestNow.Add(time.Minute)
								reset = &value
							}
							want, err = app.NewRateLimitedExecutionFailure(reset)
						}
						if err != nil || got.Validate() != nil || !reflect.DeepEqual(got, want) {
							t.Fatalf("complete failure mismatch: got=%#v want=%#v constructor=%v", got, want, err)
						}
						wantObservations := &executionObservationStore{}
						wantObservations.recordFailureClass(observation)
						if !reflect.DeepEqual(observations.snapshot(), wantObservations.snapshot()) || (rejected == 1) != (fact == app.ExecutionFailureCompatibilityUpdateRequired) || rejected > 1 {
							t.Fatalf("classification side effects changed: observations=%#v rejected=%d", observations.snapshot(), rejected)
						}
					})
				}
			}
		}
	}
}

// Model classification starts with a valid decoded envelope; zero-value fields
// passed directly to the legacy classifier do not establish that provenance.
func decodedClassificationFields(t *testing.T, fields googleExecutionError) googleExecutionError {
	t.Helper()
	value := map[string]any{"status": fields.Status, "message": fields.Message}
	if fields.codePresent || fields.Code != 0 {
		value["code"] = fields.Code
	}
	if fields.reason != "" {
		value["details"] = []map[string]string{{"@type": "type.googleapis.com/google.rpc.ErrorInfo", "reason": fields.reason}}
	}
	body, err := json.Marshal(map[string]any{"error": value})
	if err != nil {
		t.Fatal(err)
	}
	decoded, valid := decodeGoogleExecutionError(body)
	if !valid {
		t.Fatal("classification fixture did not decode")
	}
	return decoded
}

func TestModelFailureHTTPAndSSEEntryPointsPreservePrecedenceBeforeQuota(t *testing.T) {
	for _, test := range []struct {
		name        string
		status      int
		body        string
		fact        app.ExecutionFailureFact
		recovery    app.ExecutionRecoveryClass
		observation app.ExecutionObservationFact
	}{
		{"HTTP auth and structured quota with status", 401, `{"error":{"code":429,"status":"UNAUTHENTICATED"}}`, app.ExecutionFailureDefinitiveAuthRejection, app.ExecutionRecoveryAuthRefresh, "auth"},
		{"HTTP auth and structured quota without status", 401, `{"error":{"code":429}}`, app.ExecutionFailureDefinitiveAuthRejection, app.ExecutionRecoveryAuthRefresh, "auth"},
		{"HTTP quota and structured auth with status", 429, `{"error":{"code":401,"status":"UNAUTHENTICATED"}}`, app.ExecutionFailureDefinitiveAuthRejection, app.ExecutionRecoveryAuthRefresh, "auth"},
		{"HTTP quota and structured auth without status", 429, `{"error":{"code":401}}`, app.ExecutionFailureDefinitiveAuthRejection, app.ExecutionRecoveryAuthRefresh, "auth"},
		{"unsupported client precedes quota", 429, googleFailureBody("RESOURCE_EXHAUSTED", "UNSUPPORTED_CLIENT", ""), app.ExecutionFailureCompatibilityUpdateRequired, app.ExecutionRecoveryNone, ""},
		{"model not entitled", 404, `{"error":{"code":404,"status":"NOT_FOUND"}}`, app.ExecutionFailureModelNotEntitled, app.ExecutionRecoveryNone, ""},
		{"validation required 403", 403, `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"VALIDATION_REQUIRED","domain":"cloudcode-pa.googleapis.com","metadata":{"validation_url":"https://accounts.example.invalid/verify?plt=SENTINEL_PLT"}}]}}`, app.ExecutionFailureAccountRestricted, app.ExecutionRecoveryNone, ""},
		{"outer 429 inner 403 validation required keeps quota", 429, `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"VALIDATION_REQUIRED"}]}}`, app.ExecutionFailureRateLimited, app.ExecutionRecoveryNone, "quota"},
		{"capacity 429", 429, googleFailureBody("RESOURCE_EXHAUSTED", "MODEL_OVERLOADED", ""), app.ExecutionFailureDefinitivePreExecutionUnavailable, app.ExecutionRecoveryCapacity, "capacity"},
		{"capacity 503", 503, `{"error":{"code":503,"status":"UNAVAILABLE","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"MODEL_OVERLOADED"}]}}`, app.ExecutionFailureDefinitivePreExecutionUnavailable, app.ExecutionRecoveryCapacity, "capacity"},
		{"noncapacity 503", 503, `{"error":{"code":503,"status":"UNAVAILABLE"}}`, app.ExecutionFailureDefinitivePreExecutionUnavailable, app.ExecutionRecoveryTransient, "transient"},
	} {
		// Hold the HTTP status and decoded envelope constant across both error
		// entry points, including contradictory HTTP/structured auth statuses.
		for _, path := range []string{"HTTP", "SSE"} {
			t.Run(test.name+"/"+path, func(t *testing.T) {
				observations := &executionObservationStore{}
				rejected := 0
				executor := &Executor{clock: func() time.Time { return executionTestNow }, observations: observations,
					transport: &HTTPTransport{compatibilityRejected: func() { rejected++ }}}
				upstream := response(test.status, test.body)
				defer upstream.Body.Close()
				state := &executionState{}
				var got app.ExecutionFailure
				if path == "HTTP" {
					got, _ = executor.classifyHTTPFailure(t.Context(), upstream, state, &app.ExecutionRequest{})
				} else {
					fields, valid := decodeGoogleExecutionError([]byte(test.body))
					if !valid {
						t.Fatal("SSE error fixture did not decode")
					}
					execution := &sseExecution{executor: executor, response: upstream, state: state}
					if execution.rejectProviderError(t.Context(), fields) != errExecutionStopped {
						t.Fatal("SSE error did not stop consumption")
					}
					got = execution.callbackFailure
				}
				want, err := app.NewExecutionFailure(test.fact)
				if test.recovery != app.ExecutionRecoveryNone {
					want, err = app.NewRecoverableExecutionFailure(test.recovery, nil, time.Time{})
				}
				if err != nil || got.Validate() != nil || !reflect.DeepEqual(got, want) || state.started {
					t.Fatalf("entry point changed pre-event classification: got=%#v want=%#v", got, want)
				}
				wantObservations := &executionObservationStore{}
				wantObservations.recordFailureClass(test.observation)
				if path == "SSE" {
					wantObservations.recordInternalFailure(test.fact, executionInternalFailureProviderError)
				}
				if !reflect.DeepEqual(observations.snapshot(), wantObservations.snapshot()) || (rejected == 1) != (test.fact == app.ExecutionFailureCompatibilityUpdateRequired) || rejected > 1 {
					t.Fatalf("entry point changed observations: %v", observations.snapshot())
				}
			})
		}
	}
}

func TestProviderFailureDetailsPreserveCompleteDelayAndResetValues(t *testing.T) {
	for _, reason := range []string{"MODEL_CAPACITY_EXHAUSTED", "CAPACITY_EXHAUSTED", "MODEL_OVERLOADED", "QUOTA_EXCEEDED", "QUOTA_EXHAUSTED", "RATE_LIMIT_EXCEEDED"} {
		for _, test := range []struct {
			delay string
			want  time.Duration
		}{
			{"", -1}, {"0s", 0}, {"1.250s", 1250 * time.Millisecond}, {"86400s", 24 * time.Hour},
			{"86400.000000001s", -1}, {"-1s", -1}, {"1ms", -1},
		} {
			t.Run(reason+"/"+test.delay, func(t *testing.T) {
				fields, ok := decodeGoogleExecutionError([]byte(googleFailureBody("RESOURCE_EXHAUSTED", reason, test.delay)))
				if !ok {
					t.Fatal("synthetic fixture did not decode")
				}
				executor := &Executor{clock: func() time.Time { return executionTestNow }, observations: &executionObservationStore{}}
				got := executor.classifyProviderFailure(429, "37", fields)
				var want app.ExecutionFailure
				var err error
				if reason == "MODEL_CAPACITY_EXHAUSTED" || reason == "CAPACITY_EXHAUSTED" || reason == "MODEL_OVERLOADED" {
					var delay *time.Duration
					if test.want >= 0 {
						delay = &test.want
					}
					want, err = app.NewRecoverableExecutionFailure(app.ExecutionRecoveryCapacity, delay, executionTestNow)
				} else {
					reset := executionTestNow.Add(37 * time.Second)
					switch test.delay {
					case "1.250s", "86400s":
						reset = executionTestNow.Add(test.want)
					case "86400.000000001s":
						reset = executionTestNow.Add(24*time.Hour + time.Nanosecond)
					}
					want, err = app.NewRateLimitedExecutionFailure(&reset)
				}
				if err != nil || !reflect.DeepEqual(got, want) {
					t.Fatalf("complete detail failure mismatch: got=%#v want=%#v err=%v", got, want, err)
				}
			})
		}
	}
}
