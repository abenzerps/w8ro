package googlegemini

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
)

func TestGoogleRefreshMissingIdenticalRotatedAndExactRequest(t *testing.T) {
	for _, test := range []struct {
		name        string
		kind        string
		scope       string
		response    string
		outcome     app.CredentialRefreshOutcome
		lifetime    time.Duration
		replacement string
	}{
		{
			name: "missing", kind: personalKind, scope: personalScope,
			response: `{"access_token":"SENTINEL_ACCESS","token_type":"Bearer","expires_in":3600}`,
			outcome:  app.CredentialRefreshUnchanged, lifetime: time.Hour,
		},
		{
			name: "identical", kind: personalKind, scope: personalScope,
			response: `{"access_token":"SENTINEL_ACCESS","token_type":"Bearer","refresh_token":"SENTINEL_CURRENT_REFRESH"}`,
			outcome:  app.CredentialRefreshUnchanged,
		},
		{
			name: "rotated", kind: personalKind, scope: personalScope,
			response: `{"access_token":"SENTINEL_ACCESS","token_type":"Bearer","refresh_token":"SENTINEL_ROTATED_REFRESH","expires_in":1}`,
			outcome:  app.CredentialRefreshReplacement, lifetime: time.Second,
			replacement: "SENTINEL_ROTATED_REFRESH",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			connector := refreshTestConnector(t, roundTripFunc(func(request *http.Request) (*http.Response, error) {
				calls++
				if request.Method != http.MethodPost || request.URL.String() != tokenEndpoint ||
					request.Header.Get("Content-Type") != "application/x-www-form-urlencoded" ||
					request.Header.Get("User-Agent") != "" {
					t.Fatal("refresh request metadata mismatch")
				}
				body, _ := io.ReadAll(request.Body)
				for _, required := range []string{
					"client_id=", "client_secret=", "refresh_token=SENTINEL_CURRENT_REFRESH",
					"grant_type=refresh_token",
				} {
					if !bytes.Contains(body, []byte(required)) {
						t.Fatalf("refresh form missing %s", required)
					}
				}
				for _, forbidden := range []string{"code=", "code_verifier=", "redirect_uri="} {
					if bytes.Contains(body, []byte(forbidden)) {
						t.Fatalf("refresh form contained %s", forbidden)
					}
				}
				return response(http.StatusOK, test.response), nil
			}))
			defer connector.Dispose()
			kind := mustKind(t, test.kind)
			identity := mustSubject(t, "refresh-subject")
			account := testAccount(t, kind, identity, test.scope)
			credential, err := NewCredential(kind, identity, []byte("SENTINEL_CURRENT_REFRESH"))
			if err != nil {
				t.Fatal(err)
			}
			defer credential.Dispose()
			var retained []byte
			result, err := connector.Refresh(context.Background(), account, credential, func(token []byte) error {
				retained = token
				if string(token) != "SENTINEL_ACCESS" {
					t.Fatal("access token mismatch")
				}
				return nil
			})
			if err != nil || result == nil || result.Outcome() != test.outcome || calls != 1 {
				t.Fatalf("refresh outcome mismatch: result=%v err=%v calls=%d", result, err, calls)
			}
			defer result.Dispose()
			if lifetime, ok := result.TokenLifetime(); ok != (test.lifetime > 0) || lifetime != test.lifetime {
				t.Fatal("refresh lifetime mismatch")
			}
			if !allZero(retained) {
				t.Fatal("consumer retained non-zero access-token bytes")
			}
			if err := credential.UseRefreshToken(func(token []byte) error {
				if string(token) != "SENTINEL_CURRENT_REFRESH" {
					t.Fatal("refresh mutated input credential")
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if test.replacement != "" {
				value, takeErr := result.TakeReplacement()
				if takeErr != nil {
					t.Fatal(takeErr)
				}
				replacement := value.(*Credential)
				defer replacement.Dispose()
				if replacement.Subject() != identity || replacement.ProfileID() != expectedProfile(test.kind) {
					t.Fatal("replacement credential context mismatch")
				}
				if err := replacement.UseRefreshToken(func(token []byte) error {
					if string(token) != test.replacement {
						t.Fatal("rotated refresh token mismatch")
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestGoogleRefreshSafeFailureClassificationAndNoUserInfo(t *testing.T) {
	kind := mustKind(t, personalKind)
	identity := mustSubject(t, "refresh-failure-subject")
	account := testAccount(t, kind, identity, personalScope)
	credential, _ := NewCredential(kind, identity, []byte("SENTINEL_CURRENT_REFRESH"))
	defer credential.Dispose()

	for _, test := range []struct {
		name       string
		status     int
		body       string
		expected   string
		roundError error
	}{
		{name: "invalid grant", status: http.StatusBadRequest, body: `{"error":"invalid_grant"}`, expected: "reauth_required"},
		{name: "429", status: http.StatusTooManyRequests, body: `{"private":"SENTINEL_PRIVATE"}`, expected: "transient"},
		{name: "500", status: http.StatusInternalServerError, body: `{"private":"SENTINEL_PRIVATE"}`, expected: "transient"},
		{name: "599", status: 599, body: `{"private":"SENTINEL_PRIVATE"}`, expected: "transient"},
		{name: "600", status: 600, body: `{"private":"SENTINEL_PRIVATE"}`, expected: "google_oauth_failed"},
		{name: "other 400", status: http.StatusBadRequest, body: `{"error":"private_failure"}`, expected: "google_oauth_failed"},
		{name: "transport", expected: "transient", roundError: errors.New("SENTINEL_RAW_CAUSE")},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			connector := refreshTestConnector(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
				calls++
				if test.roundError != nil {
					return nil, test.roundError
				}
				return response(test.status, test.body), nil
			}))
			defer connector.Dispose()
			consumerCalls := 0
			result, err := connector.Refresh(context.Background(), account, credential, func([]byte) error {
				consumerCalls++
				return nil
			})
			if err == nil || result != nil || err.Error() != test.expected || errors.Unwrap(err) != nil ||
				calls != 1 || consumerCalls != 0 || strings.Contains(err.Error(), "SENTINEL") {
				t.Fatalf("safe failure mismatch: result=%v err=%v calls=%d consumer=%d", result, err, calls, consumerCalls)
			}
		})
	}

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	connector := refreshTestConnector(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, context.Canceled
	}))
	defer connector.Dispose()
	if result, err := connector.Refresh(canceled, account, credential, func([]byte) error { return nil }); result != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation classification mismatch: %v", err)
	}
}

func TestStrictRefreshParserMatrixAndOverflow(t *testing.T) {
	valid := []string{
		`{"access_token":"a","token_type":"Bearer"}`,
		`{"access_token":"a","token_type":"Bearer","refresh_token":"r","expires_in":1}`,
	}
	for _, input := range valid {
		result, err := parseRefreshSuccess([]byte(input))
		if err != nil {
			t.Fatalf("valid refresh response rejected: %v", err)
		}
		result.Dispose()
	}
	invalid := []string{
		`{}`, `null`, `[]`,
		`{"access_token":null,"token_type":"Bearer"}`,
		`{"access_token":"","token_type":"Bearer"}`,
		`{"access_token":"a","access_token":"b","token_type":"Bearer"}`,
		`{"access_token":"a","token_type":"bearer"}`,
		`{"access_token":"a","token_type":"Bearer","refresh_token":null}`,
		`{"access_token":"a","token_type":"Bearer","refresh_token":""}`,
		`{"access_token":"a","token_type":"Bearer","expires_in":0}`,
		`{"access_token":"a","token_type":"Bearer","expires_in":-1}`,
		`{"access_token":"a","token_type":"Bearer","expires_in":9223372037}`,
		`{"access_token":"a","token_type":"Bearer","expires_in":18446744073709551616}`,
		`{"access_token":"a","token_type":"Bearer","expires_in":1.0}`,
		`{"access_token":"a","token_type":"Bearer","expires_in":"1"}`,
		`{"access_token":"\ud800","token_type":"Bearer"}`,
		`{"access_token":"a","token_type":"Bearer","ignored":"\udc00"}`,
		`{"access_token":"\x","token_type":"Bearer"}`,
		`{"access_token":"a","token_type":"Bearer","refresh_token":true}`,
		`{"access_token":"a","token_type":"Bearer"} trailing`,
	}
	for _, input := range invalid {
		if result, err := parseRefreshSuccess([]byte(input)); err == nil || result != nil {
			result.Dispose()
			t.Fatalf("invalid refresh response accepted: %s", input)
		}
	}
	invalidUTF8 := []byte(`{"access_token":"a","token_type":"Bearer"}`)
	invalidUTF8[bytes.Index(invalidUTF8, []byte(`"a"`))+1] = 0xff
	if result, err := parseRefreshSuccess(invalidUTF8); err == nil || result != nil {
		result.Dispose()
		t.Fatal("invalid UTF-8 refresh response accepted")
	}
	if result, err := parseRefreshSuccess(bytes.Repeat([]byte{'x'}, maxProviderResponseBytes+1)); err == nil || result != nil {
		result.Dispose()
		t.Fatal("oversized refresh response accepted")
	}
	for _, input := range []string{
		`{"error":"invalid_grant"}`,
		`{"ignored":true,"error":"invalid_grant"}`,
	} {
		if parseOAuthTokenError([]byte(input)) != oauthTokenErrorInvalidGrant {
			t.Fatal("strict invalid_grant rejected")
		}
	}
	for _, input := range []string{
		`{}`, `{"error":null}`, `{"error":"invalid_grant","error":"invalid_grant"}`,
		`{"error":"invalid-grant"}`, `{"error":"\ud800"}`, `{"error":"invalid_grant"} trailing`,
	} {
		if parseOAuthTokenError([]byte(input)) == oauthTokenErrorInvalidGrant {
			t.Fatalf("invalid grant payload accepted: %s", input)
		}
	}
}

func TestGoogleRefreshRejectsContextMismatchBeforeNetwork(t *testing.T) {
	calls := 0
	connector := refreshTestConnector(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return response(http.StatusOK, `{"access_token":"a","token_type":"Bearer"}`), nil
	}))
	defer connector.Dispose()
	kind := mustKind(t, personalKind)
	identity := mustSubject(t, "refresh-context-subject")
	credential, _ := NewCredential(kind, identity, []byte("SENTINEL_CURRENT_REFRESH"))
	defer credential.Dispose()
	account := testAccount(t, kind, identity, personalScope)
	account.ScopeKey, _ = accounts.ParseScopeKey("not-personal")
	if result, err := connector.Refresh(context.Background(), account, credential, func([]byte) error { return nil }); err == nil || result != nil || calls != 0 {
		t.Fatal("mismatched account context reached refresh endpoint")
	}
}

func refreshTestConnector(t *testing.T, roundTripper http.RoundTripper) *Connector {
	t.Helper()
	binding := testPersonalBinding(t)
	defer binding.Dispose()
	transport, err := NewHTTPTransport(roundTripper)
	if err != nil {
		t.Fatal(err)
	}
	connector, err := NewConnector(
		binding,
		transport,
		bytes.NewReader(bytes.Repeat([]byte{7}, 96)),
	)
	if err != nil {
		t.Fatal(err)
	}
	return connector
}

func TestRefreshTokenClosesResponseBodyOnDoError(t *testing.T) {
	body := &trackingReadCloser{reader: strings.NewReader("ignored")}
	transport, err := NewHTTPTransport(roundTripFunc(func(*http.Request) (*http.Response, error) {
		header := make(http.Header)
		header.Set("Location", "https://example.test/redirected")
		return &http.Response{
			StatusCode: http.StatusFound,
			Header:     header,
			Body:       body,
		}, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	transport.client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return errors.New("SENTINEL_REFRESH_DO_ERROR")
	}
	profile := mustProfile(t, personalKind, personalProfile)
	defer profile.Dispose()
	if result, refreshErr := transport.refreshToken(
		context.Background(),
		profile,
		[]byte("SENTINEL_REFRESH_TOKEN"),
	); refreshErr == nil || result != nil {
		result.Dispose()
		t.Fatal("refreshToken unexpectedly succeeded")
	}
	if !body.closed.Load() {
		t.Fatal("refreshToken did not close response body on Do error")
	}
}

func TestConnectorRefreshRejectsTypedNilAndUnsupportedRefreshTransport(t *testing.T) {
	binding := testPersonalBinding(t)
	defer binding.Dispose()
	kind := mustKind(t, personalKind)
	identity := mustSubject(t, "refresh-transport-guard")
	credential, err := NewCredential(kind, identity, []byte("SENTINEL_CURRENT_REFRESH"))
	if err != nil {
		t.Fatal(err)
	}
	defer credential.Dispose()
	account := testAccount(t, kind, identity, personalScope)

	var nilHTTPTransport *HTTPTransport
	typedNilConnector := &Connector{
		binding: binding,
		flow: oauthFlow{
			binding:   binding,
			transport: nilHTTPTransport,
			entropy:   bytes.NewReader(bytes.Repeat([]byte{7}, 96)),
		},
	}
	if _, ok := typedNilConnector.refreshTransport(); ok {
		t.Fatal("typed-nil refreshTransport accepted")
	}
	if result, refreshErr := typedNilConnector.Refresh(
		context.Background(), account, credential, func([]byte) error { return nil },
	); refreshErr == nil || result != nil {
		result.Dispose()
		t.Fatal("typed-nil transport succeeded in Refresh")
	}

	info, _ := NewOAuthUserInfo("sentinel-subject", "user@example.test")
	oauthOnlyConnector, err := NewConnector(
		binding,
		&sentinelOAuthTransport{info: info},
		bytes.NewReader(bytes.Repeat([]byte{7}, 96)),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer oauthOnlyConnector.Dispose()
	if _, ok := oauthOnlyConnector.refreshTransport(); ok {
		t.Fatal("OAuth-only transport accepted by refreshTransport")
	}
	if result, refreshErr := oauthOnlyConnector.Refresh(
		context.Background(), account, credential, func([]byte) error { return nil },
	); refreshErr == nil || result != nil {
		result.Dispose()
		t.Fatal("OAuth-only transport succeeded in Refresh")
	}
}
