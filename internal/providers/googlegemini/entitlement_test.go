package googlegemini

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
)

func TestPersonalModelDisabledIsLocalToEntryAndAccount(t *testing.T) {
	for _, value := range []string{"true", "false", "null", `"true"`, "0", "[]", "{}", "absent"} {
		t.Run(value, func(t *testing.T) {
			fact := `"disabled":` + value
			if value == "absent" {
				fact = `"unknown":true`
			}
			input := withPersonalAgentSelector(t, []byte(`{"models":{"sentinel-disabled":{`+fact+`},"sentinel-other":{}}}`), "sentinel-disabled", "sentinel-other")
			variants, diagnostics, err := decodePersonalModelsWithDiagnostics(input)
			allowed := value == "false" || value == "absent"
			want := 1
			if allowed {
				want = 2
			}
			if err != nil || variants.Len() != want || !diagnostics.Valid() || diagnostics.EntriesSkipped() != 2-want {
				t.Fatalf("local skip failed: count=%d diagnostics=%+v err=%v", variants.Len(), diagnostics, err)
			}
			if value == "true" && diagnostics.DisabledCount() != 1 {
				t.Fatal("disabled counter missing")
			}
			if !allowed && value != "true" && diagnostics.InvalidDisabledCount() != 1 {
				t.Fatal("invalid disabled counter missing")
			}
			// A later fetch is authoritative for the same identity; no flag is cached.
			again := withPersonalAgentSelector(t, []byte(`{"models":{"sentinel-disabled":{"disabled":false}}}`), "sentinel-disabled")
			if next, err := decodePersonalModels(again); err != nil || next.Len() != 1 {
				t.Fatal("entitlement did not reopen")
			}
		})
	}
	input := withPersonalAgentSelector(t, []byte(`{"models":{"sentinel":{"disabled":true}}}`), "sentinel")
	if variants, err := decodePersonalModels(input); err != nil || variants.Len() != 0 {
		t.Fatal("all-disabled response was not authoritative empty")
	}
}

func TestGoogleModelEntitlementAndClientSignalsHTTPAndSSE(t *testing.T) {
	for _, test := range []struct {
		name, body string
		status     int
		want       app.ExecutionFailureFact
	}{
		{"not-found", `{"error":{"code":404,"status":"NOT_FOUND"}}`, 404, app.ExecutionFailureModelNotEntitled},
		{"not-found-no-code", `{"error":{"status":"NOT_FOUND"}}`, 404, app.ExecutionFailureModelNotEntitled},
		{"permission", `{"error":{"code":403,"status":"PERMISSION_DENIED"}}`, 403, app.ExecutionFailurePermissionDenied},
		{"wrong-code", `{"error":{"code":0,"status":"NOT_FOUND"}}`, 404, app.ExecutionFailureInvalidRequest},
		{"html", `<html>NOT_FOUND</html>`, 404, app.ExecutionFailureInvalidRequest},
		{"text", `NOT_FOUND`, 404, app.ExecutionFailureInvalidRequest},
		{"empty", ``, 404, app.ExecutionFailureInvalidRequest},
		{"client-reason", `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"UNSUPPORTED_CLIENT"}]}}`, 429, app.ExecutionFailureCompatibilityUpdateRequired},
		{"client-untyped", `{"error":{"details":[{"reason":"UNSUPPORTED_CLIENT"}]}}`, 400, app.ExecutionFailureCompatibilityUpdateRequired},
		{"retired-model-phrase", `{"error":{"code":404,"status":"NOT_FOUND","message":"This model is no longer supported."}}`, 404, app.ExecutionFailureModelNotEntitled},
		{"execution-phrase-only", `{"error":{"code":400,"message":"This client is NO LONGER SUPPORTED."}}`, 400, app.ExecutionFailureInvalidRequest},
		{"execution-client-reason", `{"error":{"code":400,"details":[{"reason":"UNSUPPORTED_CLIENT"}]}}`, 400, app.ExecutionFailureCompatibilityUpdateRequired},
	} {
		for _, sse := range []bool{false, true} {
			if sse && (test.name == "html" || test.name == "text" || test.name == "empty" || test.name == "wrong-code") {
				continue
			}
			t.Run(fmt.Sprintf("%s/sse=%v", test.name, sse), func(t *testing.T) {
				account := executionTestAccount(t, personalKind, personalScope)
				request := executionTestRequest(t, "gemini", account, "gemini-entitlement-sentinel", true, nil)
				body, status := test.body, test.status
				if sse {
					status = 200
					body = "data: " + body + "\n\n"
				}
				transport, _ := NewHTTPTransport(personalProjectRoundTrip(func(*http.Request) (*http.Response, error) { return response(status, body), nil }))
				notified := 0
				transport.compatibilityRejected = func() { notified++ }
				executor := executionTestExecutor(t, account, transport)
				failure := executor.Execute(t.Context(), account, request, func(app.ExecutionEvent) error { t.Fatal("error emitted a content event"); return nil })
				if fact, _ := failure.Fact(); fact != test.want || failure.RecoveryClass() != app.ExecutionRecoveryNone {
					t.Fatalf("fact=%s recovery=%v", fact, failure.RecoveryClass())
				}
				wantNotify := 0
				if test.want == app.ExecutionFailureCompatibilityUpdateRequired {
					wantNotify = 1
				}
				if notified != wantNotify {
					t.Fatalf("notifications=%d", notified)
				}
			})
		}
	}
}

func TestPersonalDiscoveryCompatibilityErrorStopsAtRejectedEndpoint(t *testing.T) {
	for _, body := range []string{`{"error":{"details":[{"reason":"UNSUPPORTED_CLIENT"}]}}`, `{"error":{"message":"This client is no longer supported."}}`} {
		for _, endpoint := range []string{"loadCodeAssist", "fetchAvailableModels", "retrieveUserQuotaSummary"} {
			t.Run(endpoint, func(t *testing.T) {
				calls, notified := 0, 0
				transport, _ := NewHTTPTransport(roundTripFunc(func(request *http.Request) (*http.Response, error) {
					calls++
					if strings.Contains(request.URL.Path, endpoint) {
						return response(400, body), nil
					}
					if strings.Contains(request.URL.Path, "loadCodeAssist") {
						return response(200, `{"cloudaicompanionProject":"sentinel-project"}`), nil
					}
					t.Fatal("continued after client rejection")
					return nil, errors.New("unexpected")
				}))
				transport.compatibilityRejected = func() { notified++ }
				account := executionTestAccount(t, personalKind, personalScope)
				var err error
				if endpoint == "retrieveUserQuotaSummary" {
					_, err = transport.fetchPersonalQuota(context.Background(), account, []byte("SENTINEL_ACCESS"))
				} else {
					_, err = transport.fetchPersonalModels(context.Background(), account, []byte("SENTINEL_ACCESS"))
				}
				var failure app.ProviderLifecycleError
				wantCalls := 1
				if endpoint == "fetchAvailableModels" || endpoint == "retrieveUserQuotaSummary" {
					wantCalls = 2
				}
				if !errors.As(err, &failure) || failure.Classification() != app.ProviderLifecycleCompatibilityUpdateRequired || calls != wantCalls || notified != 1 {
					t.Fatalf("err=%v calls=%d notified=%d", err, calls, notified)
				}
			})
		}
	}
}

func TestClientSignalParserRejectsWrongLocationsTypesAndMalformedDetails(t *testing.T) {
	for _, body := range []string{
		`{"details":[{"reason":"UNSUPPORTED_CLIENT"}]}`,
		`{"error":{"message":"SENTINEL","details":[{"@type":"other","reason":"UNSUPPORTED_CLIENT"}]}}`,
		`{"error":{"details":[{"@type":"","reason":"UNSUPPORTED_CLIENT"}]}}`,
		`{"error":{"details":[{"@type":null,"reason":"UNSUPPORTED_CLIENT"}]}}`,
		`{"error":{"details":[{"reason":"UNSUPPORTED_CLIENT","reason":"UNSUPPORTED_CLIENT"}]}}`,
		`{"error":{"details":[{"reason":"UNSUPPORTED_CLIENT"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXCEEDED"}]}}`,
		`{"error":{"details":[{"reason":"UNSUPPORTED_CLIENT"},null]}}`,
		`{"error":{"details":[{"reason":"UNSUPPORTED_CLIENT"}],"private":"` + strings.Repeat("S", maxExecutionErrorBytes) + `"}}`,
		`{"error":{"metadata":{"message":"no longer supported"}}}`,
	} {
		fields, valid := decodeGoogleExecutionError([]byte(body))
		if valid && fields.compatibilityUpdateRequired() {
			t.Fatal("malformed or unrelated data authorized client rejection")
		}
	}
}

func TestProjectLoadPhraseStillRequiresCompatibilityUpdate(t *testing.T) {
	for _, status := range []int{200, 400} {
		account := executionTestAccount(t, personalKind, personalScope)
		request := executionTestRequest(t, "gemini", account, "gemini-project-sentinel", true, nil)
		calls, notified := 0, 0
		transport, _ := NewHTTPTransport(roundTripFunc(func(request *http.Request) (*http.Response, error) {
			calls++
			if !strings.Contains(request.URL.Path, "loadCodeAssist") {
				t.Fatal("project rejection reached model execution")
			}
			return response(status, `{"error":{"code":400,"message":"This client is no longer supported."}}`), nil
		}))
		transport.compatibilityRejected = func() { notified++ }
		executor := executionTestExecutor(t, account, transport)
		failure := executor.Execute(t.Context(), account, request, func(app.ExecutionEvent) error { return nil })
		if fact, _ := failure.Fact(); fact != app.ExecutionFailureCompatibilityUpdateRequired || calls != 1 || notified != 1 {
			t.Fatalf("status=%d fact=%s calls=%d notified=%d", status, fact, calls, notified)
		}
	}
}
