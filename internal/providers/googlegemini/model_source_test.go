package googlegemini

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
)

func TestRegisteredPersonalModelSourceSuccessAndAuthoritativeEmpty(t *testing.T) {
	calls := 0
	modelCalls := 0
	source := registeredPersonalModelSource(t, roundTripFunc(func(request *http.Request) (*http.Response, error) {
		calls++
		if request.URL.String() == personalLoadCodeAssistEndpoint {
			return response(http.StatusOK, `{"cloudaicompanionProject":"sentinel-personal-project"}`), nil
		}
		if request.URL.String() != personalModelsEndpoint {
			t.Fatalf("unexpected Personal discovery endpoint: %s", request.URL.String())
		}
		modelCalls++
		if modelCalls == 1 {
			return response(http.StatusOK, `{"models":{"gemini-sentinel":{"displayName":"Gemini Sentinel"}},"agentModelSorts":[{"groups":[{"modelIds":["gemini-sentinel"]}]}]}`), nil
		}
		return response(http.StatusOK, `{"models":{},"agentModelSorts":[]}`), nil
	}))
	account := testAccount(t, mustKind(t, personalKind), mustSubject(t, "personal-source-subject"), personalScope)
	accessToken := []byte("SENTINEL_ACCESS_TOKEN")
	result, err := source.Discover(context.Background(), account, accessToken)
	if err != nil || result.Len() != 1 || result.Validate() != nil ||
		result.Values()[0].UpstreamExecutionModelID().String() != "gemini-sentinel" {
		t.Fatalf("registered Personal model source success mismatch: result=%d err=%v", result.Len(), err)
	}
	empty, err := source.Discover(context.Background(), account, accessToken)
	if err != nil || empty.Len() != 0 || empty.Validate() != nil || calls != 3 || modelCalls != 2 {
		t.Fatalf("Personal authoritative empty mismatch: result=%d err=%v calls=%d modelCalls=%d", empty.Len(), err, calls, modelCalls)
	}
	if string(accessToken) != "SENTINEL_ACCESS_TOKEN" {
		t.Fatal("registered Personal model source mutated borrowed access token")
	}
}

func TestRegisteredPersonalModelSourceContainsProviderPrivateFailures(t *testing.T) {
	account := testAccount(t, mustKind(t, personalKind), mustSubject(t, "personal-failure-subject"), personalScope)
	for _, test := range []struct {
		name       string
		modelReply *http.Response
		wantError  bool
	}{
		{name: "provider status", modelReply: response(http.StatusForbidden, `{"error":"SENTINEL_PRIVATE_PROVIDER_BODY"}`), wantError: true},
		{name: "internal model", modelReply: response(http.StatusOK, `{"models":{"chat_internal":{"displayName":"SENTINEL_PRIVATE_MODEL"}},"agentModelSorts":[]}`)},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			source := registeredPersonalModelSource(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
				calls++
				if calls == 1 {
					return response(http.StatusOK, `{"cloudaicompanionProject":"sentinel-personal-project"}`), nil
				}
				return test.modelReply, nil
			}))
			result, err := source.Discover(context.Background(), account, []byte("SENTINEL_ACCESS_TOKEN"))
			if test.wantError &&
				(err == nil || err.Error() != "provider_model_discovery_failed" ||
					errors.Unwrap(err) != nil || strings.Contains(err.Error(), "SENTINEL")) ||
				!test.wantError && err != nil ||
				result.Len() != 0 || calls != 2 {
				t.Fatalf("Personal discovery failure was not contained safely: err=%v calls=%d", err, calls)
			}
		})
	}
}

func TestConnectorModelSourceRejectsInvalidContextBeforeProviderIO(t *testing.T) {
	calls := 0
	source := connectorModelSource(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return response(http.StatusOK, `{"models":{}}`), nil
	}))
	subject := mustSubject(t, "source-guard-subject")
	unsupportedKind := testAccount(t, mustKind(t, "other-kind"), subject, "sentinel-scope")
	wrongPersonalScope := testAccount(t, mustKind(t, personalKind), subject, "sentinel-project")
	wrongProvider := testAccountWithProvider(
		t, "other-provider", mustKind(t, personalKind), subject, personalScope,
	)
	invalidProject := testAccount(t, mustKind(t, "other-kind"), subject, "Invalid-Project")
	if result, err := source.Discover(nil, unsupportedKind, []byte("SENTINEL_ACCESS_TOKEN")); err == nil ||
		strings.Contains(err.Error(), "SENTINEL") || result.Len() != 0 || calls != 0 {
		t.Fatalf("nil discovery context reached provider I/O: err=%v calls=%d", err, calls)
	}
	for _, test := range []struct {
		name        string
		account     accounts.Account
		accessToken []byte
	}{
		{name: "wrong Personal scope", account: wrongPersonalScope, accessToken: []byte("SENTINEL_ACCESS_TOKEN")},
		{name: "wrong provider", account: wrongProvider, accessToken: []byte("SENTINEL_ACCESS_TOKEN")},
		{name: "invalid unsupported scope", account: invalidProject, accessToken: []byte("SENTINEL_ACCESS_TOKEN")},
		{name: "missing access token", account: unsupportedKind},
	} {
		t.Run(test.name, func(t *testing.T) {
			result, err := source.Discover(context.Background(), test.account, test.accessToken)
			if err == nil || strings.Contains(err.Error(), "SENTINEL") ||
				result.Len() != 0 || calls != 0 {
				t.Fatalf("invalid discovery context reached provider I/O: err=%v calls=%d", err, calls)
			}
		})
	}
	notReady := unsupportedKind
	notReady.AuthenticationState = accounts.AuthenticationReauthRequired
	if result, err := source.Discover(context.Background(), notReady, []byte("SENTINEL_ACCESS_TOKEN")); err == nil || result.Len() != 0 || calls != 0 {
		t.Fatalf("not-ready account reached provider I/O: err=%v calls=%d", err, calls)
	}
	inactive := unsupportedKind
	inactive.ManualInactive = true
	if result, err := source.Discover(context.Background(), inactive, []byte("SENTINEL_ACCESS_TOKEN")); err == nil || result.Len() != 0 || calls != 0 {
		t.Fatalf("inactive account reached provider I/O: err=%v calls=%d", err, calls)
	}
}

func TestRegisteredModelSourceCancellationPanicAndSafeError(t *testing.T) {
	account := testAccount(
		t, mustKind(t, personalKind), mustSubject(t, "source-failure-subject"), personalScope,
	)
	accessToken := []byte("SENTINEL_ACCESS_TOKEN")

	t.Run("provider safe error", func(t *testing.T) {
		calls := 0
		source := registeredPersonalModelSource(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
			calls++
			return response(http.StatusForbidden, `{"error":"SENTINEL_PRIVATE_PROVIDER_BODY"}`), nil
		}))
		result, err := source.Discover(context.Background(), account, accessToken)
		if err == nil || err.Error() != "provider_model_discovery_failed" || errors.Unwrap(err) != nil ||
			strings.Contains(err.Error(), "SENTINEL") || result.Len() != 0 || calls != 1 {
			t.Fatalf("provider discovery error was not contained safely: %v", err)
		}
	})

	t.Run("invalid result", func(t *testing.T) {
		source := registeredPersonalModelSource(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
			return response(http.StatusOK, `{"models":{"gemini-private":{"vertexModelId":"SENTINEL PRIVATE"}}}`), nil
		}))
		result, err := source.Discover(context.Background(), account, accessToken)
		if err == nil || err.Error() != "provider_model_discovery_failed" || errors.Unwrap(err) != nil ||
			strings.Contains(err.Error(), "SENTINEL") || result.Len() != 0 {
			t.Fatalf("invalid discovery result was not contained safely: %v", err)
		}
	})

	t.Run("cancellation", func(t *testing.T) {
		calls := 0
		ctx, cancel := context.WithCancel(context.Background())
		source := registeredPersonalModelSource(t, roundTripFunc(func(request *http.Request) (*http.Response, error) {
			calls++
			cancel()
			if !errors.Is(request.Context().Err(), context.Canceled) {
				t.Fatal("canceled context did not reach provider transport")
			}
			return nil, errors.New("SENTINEL_PRIVATE_CANCELLATION_CAUSE")
		}))
		result, err := source.Discover(ctx, account, accessToken)
		if !errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "SENTINEL") ||
			result.Len() != 0 || calls != 1 {
			t.Fatalf("registered discovery cancellation mismatch: %v calls=%d", err, calls)
		}
	})

	t.Run("panic", func(t *testing.T) {
		calls := 0
		source := registeredPersonalModelSource(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
			calls++
			panic("SENTINEL_PRIVATE_DISCOVERY_PANIC")
		}))
		panicked := false
		func() {
			defer func() {
				if recover() != nil {
					panicked = true
				}
			}()
			_, _ = source.Discover(context.Background(), account, accessToken)
		}()
		if !panicked || calls != 1 {
			t.Fatalf("registered discovery panic did not propagate: panicked=%v calls=%d", panicked, calls)
		}
	})
}

// connectorModelSource returns the provider connector directly so unsupported
// discovery behaviour stays covered while the registry no longer advertises a
// account kinds can be exercised without the registry's capability guard.
func connectorModelSource(t *testing.T, roundTripper http.RoundTripper) app.ModelSource {
	t.Helper()
	transport, err := NewHTTPTransport(roundTripper)
	if err != nil {
		t.Fatal(err)
	}
	binding := testPersonalBinding(t)
	connector, err := NewConnector(
		binding,
		transport,
		bytes.NewReader(bytes.Repeat([]byte{9}, 96)),
	)
	binding.Dispose()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(connector.Dispose)
	return connector
}

func registeredPersonalModelSource(t *testing.T, roundTripper http.RoundTripper) app.ModelSource {
	return registeredModelSource(t, roundTripper, personalKind)
}

func registeredModelSource(t *testing.T, roundTripper http.RoundTripper, kind string) app.ModelSource {
	t.Helper()
	transport, err := NewHTTPTransport(roundTripper)
	if err != nil {
		t.Fatal(err)
	}
	binding := testPersonalBinding(t)
	connector, err := NewConnector(
		binding,
		transport,
		bytes.NewReader(bytes.Repeat([]byte{9}, 96)),
	)
	binding.Dispose()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(connector.Dispose)
	registration, err := NewLifecycleRegistration(connector, testExecutorForTransport(t, transport))
	if err != nil {
		t.Fatal(err)
	}
	registry, err := app.NewProviderRegistry([]app.ProviderRegistration{registration})
	if err != nil {
		t.Fatal(err)
	}
	source, err := registry.ResolveModelSource(registration.ProviderID, mustKind(t, kind))
	if err != nil {
		t.Fatal(err)
	}
	return source
}
