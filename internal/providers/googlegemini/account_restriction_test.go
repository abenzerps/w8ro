package googlegemini

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
)

const sentinelValidationRequiredBody = `{"error":{"code":403,"message":"Verify your account to continue.","status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"VALIDATION_REQUIRED","domain":"cloudcode-pa.googleapis.com","metadata":{"validation_url":"https://accounts.example.invalid/verify?plt=SENTINEL_PLT_TOKEN"}},{"@type":"type.googleapis.com/google.rpc.Help","links":[{"description":"Verify","url":"https://accounts.example.invalid/help"}]}]}}`

func TestExecutionValidationRequiredClassificationMatrix(t *testing.T) {
	tests := []struct {
		name     string
		status   int
		body     string
		sse      bool
		wantFact app.ExecutionFailureFact
		wantObs  app.ExecutionObservationFact
	}{
		{
			name:     "http_403_full_error_info_and_help",
			status:   403,
			body:     sentinelValidationRequiredBody,
			wantFact: app.ExecutionFailureAccountRestricted,
		},
		{
			name:     "http_403_code_absent_status_permission_denied",
			status:   403,
			body:     `{"error":{"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"VALIDATION_REQUIRED"}]}}`,
			wantFact: app.ExecutionFailureAccountRestricted,
		},
		{
			name:     "http_403_code_403_status_absent",
			status:   403,
			body:     `{"error":{"code":403,"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"VALIDATION_REQUIRED"}]}}`,
			wantFact: app.ExecutionFailureAccountRestricted,
		},
		{
			name:     "http_403_code_and_status_absent",
			status:   403,
			body:     `{"error":{"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"VALIDATION_REQUIRED"}]}}`,
			wantFact: app.ExecutionFailureAccountRestricted,
		},
		{
			name:     "sse_200_code_403_status_permission_denied",
			status:   200,
			sse:      true,
			body:     sentinelValidationRequiredBody,
			wantFact: app.ExecutionFailureAccountRestricted,
		},
		{
			name:     "sse_200_code_403_status_absent",
			status:   200,
			sse:      true,
			body:     `{"error":{"code":403,"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"VALIDATION_REQUIRED"}]}}`,
			wantFact: app.ExecutionFailureAccountRestricted,
		},
		{
			name:     "sse_200_code_absent_status_permission_denied",
			status:   200,
			sse:      true,
			body:     `{"error":{"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"VALIDATION_REQUIRED"}]}}`,
			wantFact: app.ExecutionFailureAccountRestricted,
		},
		{
			name:     "sse_200_explicit_code_zero_rejected",
			status:   200,
			sse:      true,
			body:     `{"error":{"code":0,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"VALIDATION_REQUIRED"}]}}`,
			wantFact: app.ExecutionFailurePermissionDenied,
			wantObs:  "permission",
		},
		{
			name:     "sse_200_code_and_status_absent_rejected",
			status:   200,
			sse:      true,
			body:     `{"error":{"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"VALIDATION_REQUIRED"}]}}`,
			wantFact: app.ExecutionFailureAmbiguousTransport,
		},
		{
			name:     "outer_429_inner_403_validation_required_keeps_quota",
			status:   429,
			body:     sentinelValidationRequiredBody,
			wantFact: app.ExecutionFailureRateLimited,
			wantObs:  "quota",
		},
		{
			name:     "outer_403_inner_429_validation_required_keeps_quota",
			status:   403,
			body:     `{"error":{"code":429,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"VALIDATION_REQUIRED"}]}}`,
			wantFact: app.ExecutionFailureRateLimited,
			wantObs:  "quota",
		},
		{
			name:     "outer_403_resource_exhausted_validation_required_keeps_quota",
			status:   403,
			body:     `{"error":{"code":403,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"VALIDATION_REQUIRED"}]}}`,
			wantFact: app.ExecutionFailureRateLimited,
			wantObs:  "quota",
		},
		{
			name:     "untyped_detail_validation_required_rejected",
			status:   403,
			body:     `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"reason":"VALIDATION_REQUIRED"}]}}`,
			wantFact: app.ExecutionFailurePermissionDenied,
			wantObs:  "permission",
		},
		{
			name:     "duplicate_error_info_rejected",
			status:   403,
			body:     `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"VALIDATION_REQUIRED"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"VALIDATION_REQUIRED"}]}}`,
			wantFact: app.ExecutionFailurePermissionDenied,
			wantObs:  "permission",
		},
		{
			name:     "generic_403_permission_denied_unchanged",
			status:   403,
			body:     `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"IAM_PERMISSION_DENIED"}]}}`,
			wantFact: app.ExecutionFailurePermissionDenied,
			wantObs:  "permission",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			account := executionTestAccount(t, personalKind, personalScope)
			request := executionTestRequest(t, "gemini", account, "gemini-validation-sentinel", true, nil)
			status, body := tc.status, tc.body
			if tc.sse {
				body = "data: " + body + "\n\n"
			}
			transport, err := NewHTTPTransport(personalProjectRoundTrip(func(*http.Request) (*http.Response, error) {
				return response(status, body), nil
			}))
			if err != nil {
				t.Fatal(err)
			}
			executor := executionTestExecutor(t, account, transport)
			failure := executor.Execute(t.Context(), account, request, func(app.ExecutionEvent) error {
				t.Fatal("error path emitted event")
				return nil
			})
			fact, present := failure.Fact()
			if !present || fact != tc.wantFact || failure.Validate() != nil || failure.RecoveryClass() != app.ExecutionRecoveryNone {
				t.Fatalf("failure = (%q, %t, recovery=%v, err=%v), want %q", fact, present, failure.RecoveryClass(), failure.Validate(), tc.wantFact)
			}
			if tc.wantFact == app.ExecutionFailureAccountRestricted {
				gen, ok := failure.AccountGeneration()
				if !ok || gen != account.CredentialGeneration {
					t.Fatalf("AccountGeneration() = (%v, %t), want (%v, true)", gen, ok, account.CredentialGeneration)
				}
			}
			snapshot := executor.ExecutionObservations()
			if snapshot.Validate() != nil {
				t.Fatalf("invalid observation snapshot: %#v", snapshot)
			}
			for _, count := range snapshot.Counts {
				if count.Kind == app.ExecutionObservationInternalFailure && count.Fact == app.ExecutionObservationFact(app.ExecutionFailureAccountRestricted) {
					t.Fatalf("unexpected internal_failure/account_restricted observation: %#v", count)
				}
				if tc.wantObs == "" && count.Kind == app.ExecutionObservationFailureClass {
					t.Fatalf("unexpected failure_class observation for %s: %#v", tc.name, count)
				}
			}
		})
	}
}

func TestExecutionValidationRequiredAfterFirstValidEventKeepsResponseStarted(t *testing.T) {
	account := executionTestAccount(t, personalKind, personalScope)
	request := executionTestRequest(t, "gemini", account, "gemini-stream-sentinel", true, nil)
	streamBody := "data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"hello\"}]}}]}}\n\n" +
		"data: " + sentinelValidationRequiredBody + "\n\n"
	transport, err := NewHTTPTransport(personalProjectRoundTrip(func(*http.Request) (*http.Response, error) {
		return response(http.StatusOK, streamBody), nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	executor := executionTestExecutor(t, account, transport)
	events := 0
	failure := executor.Execute(t.Context(), account, request, func(app.ExecutionEvent) error {
		events++
		return nil
	})
	fact, present := failure.Fact()
	if !present || fact != app.ExecutionFailureResponseStarted || events == 0 {
		t.Fatalf("post-event validation error = (%q, %t, events=%d), want response_started", fact, present, events)
	}
	if _, genPresent := failure.AccountGeneration(); genPresent {
		t.Fatal("response_started unexpectedly carried account generation")
	}
}

func TestExecutorAccountRestrictedProjectLoadCompatGenerationCarryAndCacheInvalidation(t *testing.T) {
	t.Run("loadCodeAssist_compat_phrase_precedes_validation_required", func(t *testing.T) {
		account := executionTestAccount(t, personalKind, personalScope)
		request := executionTestRequest(t, "gemini", account, "gemini-compat-sentinel", true, nil)
		body := `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"This client is no longer supported.","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"VALIDATION_REQUIRED"}]}}`
		notified := 0
		transport, err := NewHTTPTransport(roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if !strings.Contains(req.URL.Path, "loadCodeAssist") {
				t.Fatalf("unexpected non-loadCodeAssist request: %s", req.URL.Path)
			}
			return response(http.StatusForbidden, body), nil
		}))
		if err != nil {
			t.Fatal(err)
		}
		transport.compatibilityRejected = func() { notified++ }
		executor := executionTestExecutor(t, account, transport)
		failure := executor.Execute(t.Context(), account, request, func(app.ExecutionEvent) error { return nil })
		if fact, _ := failure.Fact(); fact != app.ExecutionFailureCompatibilityUpdateRequired || notified != 1 {
			t.Fatalf("fact=%s notified=%d, want compatibility_update_required/1", fact, notified)
		}
	})

	t.Run("loadCodeAssist_403_validation_required_returns_account_restricted_with_refreshed_generation", func(t *testing.T) {
		account := executionTestAccount(t, personalKind, personalScope)
		refreshed := account
		var err error
		refreshed.CredentialGeneration, err = accounts.NewGeneration(account.CredentialGeneration.Uint64() + 1)
		if err != nil {
			t.Fatal(err)
		}
		request := executionTestRequest(t, "gemini", account, "gemini-load-restricted", true, nil)
		transport, err := NewHTTPTransport(roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if !strings.Contains(req.URL.Path, "loadCodeAssist") {
				t.Fatalf("unexpected request after loadCodeAssist 403: %s", req.URL.Path)
			}
			return response(http.StatusForbidden, sentinelValidationRequiredBody), nil
		}))
		if err != nil {
			t.Fatal(err)
		}
		port := &testExecutionCredentialPort{account: refreshed, token: []byte("SENTINEL_REFRESHED_ACCESS")}
		executor, err := NewExecutor(port, transport, func() time.Time { return executionTestNow })
		if err != nil {
			t.Fatal(err)
		}
		failure := executor.Execute(t.Context(), account, request, func(app.ExecutionEvent) error { return nil })
		fact, present := failure.Fact()
		gen, genPresent := failure.AccountGeneration()
		if !present || fact != app.ExecutionFailureAccountRestricted || !genPresent || gen != refreshed.CredentialGeneration {
			t.Fatalf("loadCodeAssist 403 = (%q, %t, gen=%v/%t), want (account_restricted, true, %v/true)", fact, present, gen, genPresent, refreshed.CredentialGeneration)
		}
	})

	t.Run("execution_g_to_g_plus_1_carries_refreshed_generation_and_invalidates_project_cache", func(t *testing.T) {
		for _, sse := range []bool{false, true} {
			t.Run(fmt.Sprintf("sse=%v", sse), func(t *testing.T) {
				account := executionTestAccount(t, personalKind, personalScope)
				refreshed := account
				var err error
				refreshed.CredentialGeneration, err = accounts.NewGeneration(account.CredentialGeneration.Uint64() + 1)
				if err != nil {
					t.Fatal(err)
				}
				request := executionTestRequest(t, "gemini", account, "gemini-exec-restricted", true, nil)
				loadCalls := 0
				execCalls := 0
				transport, err := NewHTTPTransport(roundTripFunc(func(req *http.Request) (*http.Response, error) {
					switch {
					case strings.Contains(req.URL.Path, "loadCodeAssist"):
						loadCalls++
						return response(http.StatusOK, `{"cloudaicompanionProject":"sentinel-project"}`), nil
					case strings.Contains(req.URL.Path, "fetchAvailableModels"):
						return response(http.StatusOK, `{"models":{}}`), nil
					default:
						execCalls++
						if sse {
							return response(http.StatusOK, "data: "+sentinelValidationRequiredBody+"\n\n"), nil
						}
						return response(http.StatusForbidden, sentinelValidationRequiredBody), nil
					}
				}))
				if err != nil {
					t.Fatal(err)
				}
				port := &testExecutionCredentialPort{account: refreshed, token: []byte("SENTINEL_REFRESHED_ACCESS")}
				executor, err := NewExecutor(port, transport, func() time.Time { return executionTestNow })
				if err != nil {
					t.Fatal(err)
				}
				failure := executor.Execute(t.Context(), account, request, func(app.ExecutionEvent) error { return nil })
				fact, present := failure.Fact()
				gen, genPresent := failure.AccountGeneration()
				if !present || fact != app.ExecutionFailureAccountRestricted || !genPresent || gen != refreshed.CredentialGeneration {
					t.Fatalf("execution failure = (%q, %t, gen=%v/%t), want (account_restricted, true, %v/true)", fact, present, gen, genPresent, refreshed.CredentialGeneration)
				}
				if loadCalls != 1 || execCalls != 1 {
					t.Fatalf("calls load=%d exec=%d, want 1/1", loadCalls, execCalls)
				}
				// Verify personalProjectCache was invalidated on 403 by checking observation and reload on second call.
				assertExecutionObservationCount(t, executor.ExecutionObservations(), app.ExecutionObservationProjectCache, app.ExecutionObservationCacheInvalidated, app.ExecutionObservationObserved, 1)
				_ = executor.Execute(t.Context(), account, request, func(app.ExecutionEvent) error { return nil })
				if loadCalls != 2 {
					t.Fatalf("project cache was not invalidated after 403 VALIDATION_REQUIRED: loadCalls=%d, want 2", loadCalls)
				}
			})
		}
	})

	t.Run("decodePersonalProject_with_ineligibleTiers_and_project_still_succeeds", func(t *testing.T) {
		body := []byte(`{"cloudaicompanionProject":"sentinel-project","ineligibleTiers":[{"reasonCode":"VALIDATION_REQUIRED","validationUrl":"https://accounts.example.invalid/verify?plt=SENTINEL"}]}`)
		project, err := decodePersonalProject(body)
		defer clear(project)
		if err != nil || string(project) != "sentinel-project" {
			t.Fatalf("decodePersonalProject with ineligibleTiers = (%q, %v), want (sentinel-project, nil)", string(project), err)
		}
	})
}
