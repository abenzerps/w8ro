package googlegemini

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

const (
	wantCompatibilityUserAgent               = "antigravity/cli/1.5.18 (aidev_client; os_type=" + runtime.GOOS + "; arch=" + runtime.GOARCH + "; cl=1030252320; auth_method=consumer)"
	wantPersonalModelsCompatibilityUserAgent = wantCompatibilityUserAgent
	personalLoadCodeAssistEndpoint           = "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist"
	personalModelsEndpoint                   = "https://daily-cloudcode-pa.googleapis.com/v1internal:fetchAvailableModels"
	personalQuotaEndpoint                    = "https://daily-cloudcode-pa.googleapis.com/v1internal:retrieveUserQuotaSummary"
)

func (function roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	if request != nil && request.Body != nil {
		defer request.Body.Close()
	}
	return function(request)
}

type personalDiscoveryDiagnosticsRoundTripper struct {
	roundTripFunc
	diagnostics []PersonalDiscoveryDiagnostics
}

type personalQuotaDiagnosticsRoundTripper struct {
	roundTripFunc
	diagnostics []PersonalQuotaDiagnostics
}

func (transport *personalDiscoveryDiagnosticsRoundTripper) ObservePersonalDiscoveryDiagnostics(
	diagnostics PersonalDiscoveryDiagnostics,
) {
	transport.diagnostics = append(transport.diagnostics, diagnostics)
}

func (transport *personalQuotaDiagnosticsRoundTripper) ObservePersonalQuotaDiagnostics(
	diagnostics PersonalQuotaDiagnostics,
) {
	transport.diagnostics = append(transport.diagnostics, diagnostics)
}

func TestHTTPTransportExactRequestsAndResponses(t *testing.T) {
	profile := mustProfile(t, personalKind, personalProfile)
	defer profile.Dispose()
	calls := 0
	var requests []*http.Request
	transport, err := NewHTTPTransport(roundTripFunc(func(request *http.Request) (*http.Response, error) {
		calls++
		requests = append(requests, request)
		switch calls {
		case 1:
			if request.URL.String() != tokenEndpoint || request.Method != http.MethodPost ||
				request.Header.Get("Content-Type") != "application/x-www-form-urlencoded" ||
				request.Header.Get("User-Agent") != "" {
				t.Fatal("token request contract mismatch")
			}
			body, _ := io.ReadAll(request.Body)
			for _, expected := range []string{"client_id=", "client_secret=", "code=SENTINEL_AUTHORIZATION_CODE", "code_verifier=", "grant_type=authorization_code"} {
				if !bytes.Contains(body, []byte(expected)) {
					t.Fatalf("token form missing %s", expected)
				}
			}
			return response(http.StatusOK, `{"access_token":"SENTINEL_ACCESS_TOKEN","refresh_token":"SENTINEL_REFRESH_TOKEN","token_type":"Bearer","expires_in":3600,"ignored":{"nested":true}}`), nil
		case 2:
			if request.URL.String() != userInfoEndpoint || request.Method != http.MethodGet ||
				request.Header.Get("Authorization") != "Bearer SENTINEL_ACCESS_TOKEN" ||
				request.Header.Get("User-Agent") != "" {
				t.Fatal("userinfo request contract mismatch")
			}
			return response(http.StatusOK, `{"sub":"sentinel-subject","email":"user@example.test","email_verified":true,"id":"legacy-must-be-ignored"}`), nil
		default:
			t.Fatal("unexpected HTTP call")
			return nil, nil
		}
	}))
	if err != nil {
		t.Fatal(err)
	}
	verifier := bytes.Repeat([]byte{'A'}, 43)
	token, err := transport.ExchangeCode(context.Background(), profile, []byte("SENTINEL_AUTHORIZATION_CODE"), verifier)
	if err != nil {
		t.Fatal(err)
	}
	defer token.Dispose()
	var info OAuthUserInfo
	err = token.withAccessToken(func(access []byte) error {
		var userErr error
		info, userErr = transport.UserInfo(context.Background(), access)
		return userErr
	})
	if err != nil || info.Identity().String() != "sentinel-subject" || info.DisplayLabel().String() != "user@example.test" {
		t.Fatal("userinfo authoritative values mismatch")
	}
	if requests[0].Body == nil || requests[0].GetBody != nil ||
		requests[0].Header.Get("Authorization") != "" {
		t.Fatal("token request ownership contract mismatch")
	}
	if requests[1].Body != nil || requests[1].GetBody != nil ||
		requests[1].Header.Get("Authorization") != "Bearer SENTINEL_ACCESS_TOKEN" {
		t.Fatal("userinfo request ownership contract mismatch")
	}
}

func TestPersonalModelsExactRequestsAndCompatibilityUserAgent(t *testing.T) {
	accessToken := []byte("SENTINEL_ACCESS_TOKEN")
	var retained []*http.Request
	transport, err := NewHTTPTransport(roundTripFunc(func(request *http.Request) (*http.Response, error) {
		retained = append(retained, request)
		if request.Method != http.MethodPost || request.Header.Get("Content-Type") != "application/json" ||
			request.Header.Get("Authorization") != "Bearer SENTINEL_ACCESS_TOKEN" {
			t.Fatal("Personal discovery request metadata mismatch")
		}
		body, readErr := io.ReadAll(request.Body)
		if readErr != nil {
			t.Fatal(readErr)
		}
		switch len(retained) {
		case 1:
			if request.URL.String() != personalLoadCodeAssistEndpoint ||
				request.Header.Get("User-Agent") != wantCompatibilityUserAgent ||
				string(body) != `{"metadata":{"ideType":"ANTIGRAVITY"}}` {
				t.Fatalf("Personal project request mismatch: url=%s body=%q", request.URL, body)
			}
			return response(http.StatusOK, `{"cloudaicompanionProject":"sentinel-personal-project","ignored":{"safe":true}}`), nil
		case 2:
			if request.URL.String() != personalModelsEndpoint ||
				request.Header.Get("User-Agent") != wantPersonalModelsCompatibilityUserAgent ||
				string(body) != `{"project":"sentinel-personal-project"}` {
				t.Fatalf("Personal models request mismatch: url=%s body=%q", request.URL, body)
			}
			return response(http.StatusOK, `{"models":{"gemini-personal":{"maxTokens":1024}},"agentModelSorts":[{"groups":[{"modelIds":["gemini-personal"]}]}]}`), nil
		default:
			t.Fatal("unexpected Personal discovery request")
			return nil, nil
		}
	}))
	if err != nil {
		t.Fatal(err)
	}
	account := executionTestAccount(t, personalKind, personalScope)
	result, err := transport.fetchPersonalModels(context.Background(), account, accessToken)
	if err != nil || result.Len() != 1 || result.Values()[0].ProviderModelID().String() != "gemini-personal" {
		t.Fatalf("Personal discovery result mismatch: len=%d err=%v", result.Len(), err)
	}
	if len(retained) != 2 {
		t.Fatalf("Personal discovery calls = %d, want 2", len(retained))
	}
	for _, request := range retained {
		wantUserAgent := wantCompatibilityUserAgent
		if request.URL.String() == personalModelsEndpoint {
			wantUserAgent = wantPersonalModelsCompatibilityUserAgent
		}
		if request.Body == nil || request.GetBody != nil ||
			request.Header.Get("Authorization") != "Bearer SENTINEL_ACCESS_TOKEN" ||
			request.Header.Get("User-Agent") != wantUserAgent {
			t.Fatal("Personal discovery request ownership mismatch")
		}
	}
	if string(accessToken) != "SENTINEL_ACCESS_TOKEN" {
		t.Fatal("Personal discovery mutated borrowed access token")
	}
}

func TestRequestOwnedBodySeparatesSourceAndClearsExactlyOnce(t *testing.T) {
	source := []byte("SENTINEL_REQUEST_BODY")
	want := bytes.Clone(source)
	request, err := newOwnedBodyRequest(
		context.Background(),
		http.MethodPost,
		"https://provider.example.test/request",
		source,
	)
	if err != nil {
		t.Fatal(err)
	}
	owned, ok := request.Body.(*requestOwnedBody)
	if !ok || request.GetBody != nil || request.ContentLength != int64(len(want)) ||
		len(request.TransferEncoding) != 0 {
		t.Fatal("request-owned body framing contract mismatch")
	}
	retained := owned.value
	clear(source)
	body, err := io.ReadAll(request.Body)
	if err != nil || !bytes.Equal(body, want) {
		t.Fatalf("request-owned body = %q, want %q, err=%v", body, want, err)
	}
	if err := request.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(retained, make([]byte, len(retained))) {
		t.Fatal("request-owned body was not cleared on transport close")
	}
	retained[0] = 'X'
	if err := request.Body.Close(); err != nil || retained[0] != 'X' {
		t.Fatal("request-owned body cleanup ran more than once")
	}
	clear(retained)
}

func TestProviderCompatibilityUserAgentIsRequestLocal(t *testing.T) {
	calls := 0
	transport, err := NewHTTPTransport(roundTripFunc(func(request *http.Request) (*http.Response, error) {
		calls++
		switch calls {
		case 1:
			if request.URL.String() != "https://outside.example.test/request" ||
				request.Header.Get("User-Agent") != "" {
				t.Fatal("compatibility User-Agent spread outside provider-owned requests")
			}
		case 2:
			if request.URL.String() != personalLoadCodeAssistEndpoint ||
				request.Method != http.MethodPost ||
				request.Header.Get("User-Agent") != wantCompatibilityUserAgent {
				t.Fatal("Personal project load compatibility request mismatch")
			}
			return response(http.StatusOK, `{"cloudaicompanionProject":"sentinel-personal-project"}`), nil
		case 3:
			if request.URL.String() != personalQuotaEndpoint ||
				request.Method != http.MethodPost ||
				request.Header.Get("User-Agent") != wantCompatibilityUserAgent {
				t.Fatal("Personal quota compatibility request mismatch")
			}
			body, readErr := io.ReadAll(request.Body)
			if readErr != nil || string(body) != `{"project":"sentinel-personal-project"}` {
				t.Fatalf("Personal quota request body=%q err=%v", body, readErr)
			}
			if request.ContentLength != int64(len(body)) {
				t.Fatalf("Personal quota Content-Length=%d, want %d", request.ContentLength, len(body))
			}
			return response(http.StatusOK, `{"groups":[]}`), nil
		default:
			t.Fatal("unexpected HTTP call")
		}
		return response(http.StatusOK, `{"models":{}}`), nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	request, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://outside.example.test/request", nil)
	response, err := transport.client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	account := executionTestAccount(t, personalKind, personalScope)
	if _, err := transport.fetchPersonalQuota(
		context.Background(), account, []byte("SENTINEL_ACCESS_TOKEN"),
	); err != nil {
		t.Fatal(err)
	}
	if calls != 3 {
		t.Fatalf("HTTP calls = %d, want 3", calls)
	}
}

func TestPersonalQuotaTransportExactByteBoundary(t *testing.T) {
	const quotaPrefix = `{"groups":[{"buckets":[{"bucketId":"gemini-boundary","remainingFraction":0.5}]}]}`
	for _, test := range []struct {
		name      string
		size      int
		wantError bool
	}{
		{name: "exact one mib accepted", size: maxModelDiscoveryResponseBytes},
		{name: "one byte over rejected", size: maxModelDiscoveryResponseBytes + 1, wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			payload := append(
				[]byte(quotaPrefix),
				bytes.Repeat([]byte{' '}, test.size-len(quotaPrefix))...,
			)
			calls := 0
			probe := &personalQuotaDiagnosticsRoundTripper{
				roundTripFunc: roundTripFunc(func(request *http.Request) (*http.Response, error) {
					calls++
					if calls == 1 {
						if request.URL.String() != personalLoadCodeAssistEndpoint ||
							request.Method != http.MethodPost ||
							request.Header.Get("User-Agent") != wantCompatibilityUserAgent {
							t.Fatal("Personal project load request contract mismatch")
						}
						return response(http.StatusOK, `{"cloudaicompanionProject":"sentinel-project"}`), nil
					}
					if calls != 2 ||
						request.URL.String() != personalQuotaEndpoint ||
						request.Method != http.MethodPost ||
						request.Header.Get("User-Agent") != wantCompatibilityUserAgent {
						t.Fatal("Personal quota request contract mismatch")
					}
					body, readErr := io.ReadAll(request.Body)
					if readErr != nil || string(body) != `{"project":"sentinel-project"}` {
						t.Fatalf("Personal quota request body=%q err=%v", body, readErr)
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     make(http.Header),
						Body:       io.NopCloser(bytes.NewReader(payload)),
					}, nil
				}),
			}
			transport, err := NewHTTPTransport(probe)
			if err != nil {
				t.Fatal(err)
			}
			account := executionTestAccount(t, personalKind, personalScope)
			rows, err := transport.fetchPersonalQuota(
				context.Background(),
				account,
				[]byte("SENTINEL_ACCESS_TOKEN"),
			)
			if (err != nil) != test.wantError || calls != 2 {
				t.Fatalf(
					"Personal quota boundary error=%v calls=%d, want error=%v calls=2",
					err,
					calls,
					test.wantError,
				)
			}
			if len(probe.diagnostics) != 1 ||
				probe.diagnostics[0].ResponseBytes() != test.size ||
				!probe.diagnostics[0].Valid() {
				t.Fatalf("Personal quota diagnostics=%#v", probe.diagnostics)
			}
			if test.wantError {
				if rows != nil {
					t.Fatal("oversized Personal quota response returned rows")
				}
				if probe.diagnostics[0].BucketsSeen() != 0 {
					t.Fatal("oversized Personal quota response was decoded")
				}
				return
			}
			if len(rows) != 1 ||
				rows[0].BucketID.String() != "gemini-boundary" {
				t.Fatalf("exact-boundary Personal quota rows=%v", rows)
			}
			if probe.diagnostics[0].BucketsSeen() != 1 {
				t.Fatalf("exact-boundary Personal quota diagnostics=%#v", probe.diagnostics[0])
			}
		})
	}
}

func TestPersonalDiscoveryTransportExactByteBoundaryAndDiagnostics(t *testing.T) {
	const exactPersonalDiscovery = `{"models":{"gemini-boundary":{}},"agentModelSorts":[{"groups":[{"modelIds":["gemini-boundary"]}]}]}`
	for _, test := range []struct {
		name                 string
		response             []byte
		wantError            bool
		wantReason           PersonalDiscoveryFailureReason
		wantSeen             int
		wantSkipped          int
		wantNotObject        int
		wantInvalidFacts     int
		wantInvalidIdentity  int
		wantSelectorIDs      int
		wantSelectorExcluded int
	}{
		{
			name: "exact",
			response: append(
				[]byte(exactPersonalDiscovery),
				bytes.Repeat(
					[]byte{' '},
					maxModelDiscoveryResponseBytes-len(exactPersonalDiscovery),
				)...,
			),
			wantReason:      PersonalDiscoveryFailureNone,
			wantSeen:        1,
			wantSelectorIDs: 1,
		},
		{
			name: "all skipped",
			response: []byte(
				`{"models":{"chat_internal":{},"invalid":null,"internal-only":{"apiProvider":"API_PROVIDER_INTERNAL"}},"agentModelSorts":[]}`,
			),
			wantReason:          PersonalDiscoveryFailureNone,
			wantSeen:            3,
			wantSkipped:         3,
			wantNotObject:       1,
			wantInvalidIdentity: 2,
		},
		{
			name:       "one over",
			response:   bytes.Repeat([]byte{'x'}, maxModelDiscoveryResponseBytes+1),
			wantError:  true,
			wantReason: PersonalDiscoveryFailureResponseOversize,
		},
		{
			name:       "models missing",
			response:   []byte(`{"unknown":"SENTINEL_PRIVATE_PROVIDER_BODY"}`),
			wantError:  true,
			wantReason: PersonalDiscoveryFailureModelsMissing,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			source := &personalDiscoveryDiagnosticsRoundTripper{}
			source.roundTripFunc = func(*http.Request) (*http.Response, error) {
				calls++
				if calls == 1 {
					return response(
						http.StatusOK,
						`{"cloudaicompanionProject":"sentinel-project"}`,
					), nil
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(bytes.NewReader(test.response)),
				}, nil
			}
			transport, err := NewHTTPTransport(source)
			if err != nil {
				t.Fatal(err)
			}
			account := executionTestAccount(t, personalKind, personalScope)
			result, err := transport.fetchPersonalModels(
				context.Background(),
				account,
				[]byte("SENTINEL_ACCESS_TOKEN"),
			)
			if (err != nil) != test.wantError || calls != 2 ||
				len(source.diagnostics) != 1 ||
				source.diagnostics[0].ResponseBytes() != len(test.response) ||
				source.diagnostics[0].FailureReason() != test.wantReason ||
				source.diagnostics[0].EntriesSeen() != test.wantSeen ||
				source.diagnostics[0].EntriesSkipped() != test.wantSkipped ||
				source.diagnostics[0].EntryNotObjectCount() != test.wantNotObject ||
				source.diagnostics[0].InvalidFactsCount() != test.wantInvalidFacts ||
				source.diagnostics[0].InvalidIdentityCount() != test.wantInvalidIdentity ||
				source.diagnostics[0].SelectorIDsCount() != test.wantSelectorIDs ||
				source.diagnostics[0].SelectorExcludedCount() != test.wantSelectorExcluded ||
				!source.diagnostics[0].Valid() {
				t.Fatalf(
					"boundary transport = result:%d err:%v calls:%d diagnostics:%#v",
					result.Len(),
					err,
					calls,
					source.diagnostics,
				)
			}
		})
	}
}

func TestStrictTokenAndUserInfoParserMatrix(t *testing.T) {
	validToken := `{"access_token":"a","refresh_token":"r","token_type":"Bearer"}`
	invalidTokens := []string{
		`{}`, `null`, `[]`, `{"access_token":null,"refresh_token":"r","token_type":"Bearer"}`,
		`{"access_token":1,"refresh_token":"r","token_type":"Bearer"}`,
		`{"access_token":"a","access_token":"b","refresh_token":"r","token_type":"Bearer"}`,
		validToken + ` trailing`, `{"access_token":"a","refresh_token":"r","token_type":"wrong"}`,
		`{"access_token":"\ud800","refresh_token":"r","token_type":"Bearer"}`,
		`{"access_token":"\udc00\ud800","refresh_token":"r","token_type":"Bearer"}`,
		`{"access_token":"a","refresh_token":"r","token_type":"Bearer","ignored":"\ud800"}`,
		`{"access_token":"a","refresh_token":"r","token_type":"Bearer","ignored":1,"ignored":2}`,
	}
	for _, input := range invalidTokens {
		if token, err := parseTokenResponse([]byte(input)); err == nil || token != nil {
			t.Fatalf("invalid token response accepted: %s", input)
		}
	}
	if token, err := parseTokenResponse([]byte(validToken)); err != nil {
		t.Fatal(err)
	} else {
		token.Dispose()
	}
	validInfo := `{"sub":"subject","email":"user@example.test"}`
	invalidInfo := []string{
		`{}`, `{"id":"legacy","email":"user@example.test"}`,
		`{"sub":null,"email":"user@example.test"}`,
		`{"sub":"subject","sub":"other","email":"user@example.test"}`,
		`{"sub":"subject","email":"user@example.test","email_verified":false}`,
		`{"sub":"\ud800","email":"user@example.test"}`,
		`{"sub":"subject","email":"\udc00\ud800"}`,
		validInfo + ` trailing`,
	}
	for _, input := range invalidInfo {
		if _, err := parseUserInfoResponse([]byte(input)); err == nil {
			t.Fatalf("invalid userinfo accepted: %s", input)
		}
	}
	if _, err := parseUserInfoResponse([]byte(validInfo)); err != nil {
		t.Fatal(err)
	}
	if token, err := parseTokenResponse(bytes.Repeat([]byte{'x'}, maxProviderResponseBytes+1)); err == nil || token != nil {
		t.Fatal("oversized response accepted")
	}
	invalidUTF8 := []byte(`{"access_token":"a","refresh_token":"r","token_type":"Bearer"}`)
	invalidUTF8[bytes.Index(invalidUTF8, []byte(`"a"`))+1] = 0xff
	if token, err := parseTokenResponse(invalidUTF8); err == nil || token != nil {
		t.Fatal("invalid UTF-8 token response accepted")
	}
}

func TestHTTPTransportRedirectStatusCancellationAndLeakSafety(t *testing.T) {
	profile := mustProfile(t, personalKind, personalProfile)
	defer profile.Dispose()
	secretBody := "SENTINEL_PRIVATE_PROVIDER_BODY"
	secretHeader := "SENTINEL_PRIVATE_PROVIDER_HEADER"
	for _, test := range []struct {
		name      string
		roundTrip roundTripFunc
	}{
		{name: "redirect", roundTrip: func(*http.Request) (*http.Response, error) {
			value := response(http.StatusFound, secretBody)
			value.Header.Set("Location", "https://evil.example/"+secretHeader)
			return value, nil
		}},
		{name: "provider status", roundTrip: func(*http.Request) (*http.Response, error) {
			value := response(http.StatusBadRequest, secretBody)
			value.Header.Set("X-Private", secretHeader)
			return value, nil
		}},
		{name: "timeout", roundTrip: func(*http.Request) (*http.Response, error) {
			return nil, context.DeadlineExceeded
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			transport, _ := NewHTTPTransport(test.roundTrip)
			_, err := transport.ExchangeCode(context.Background(), profile,
				[]byte("SENTINEL_AUTHORIZATION_CODE"), bytes.Repeat([]byte{'A'}, 43))
			if err == nil || strings.Contains(err.Error(), secretBody) || strings.Contains(err.Error(), secretHeader) {
				t.Fatalf("unsafe transport error: %v", err)
			}
		})
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	transport, _ := NewHTTPTransport(roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("must-not-leak")
	}))
	_, err := transport.UserInfo(canceled, []byte("SENTINEL_ACCESS_TOKEN"))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation classification = %v", err)
	}
}

type cancellationReader struct {
	cancel func()
	err    error
	closed bool
}

func (reader *cancellationReader) Read([]byte) (int, error) {
	if reader.cancel != nil {
		reader.cancel()
		reader.cancel = nil
	}
	return 0, reader.err
}

func (reader *cancellationReader) Close() error {
	reader.closed = true
	return nil
}

func TestResponseBodyCancellationAndReadFailureClassification(t *testing.T) {
	profile := mustProfile(t, personalKind, personalProfile)
	defer profile.Dispose()
	ctx, cancel := context.WithCancel(context.Background())
	transport, _ := NewHTTPTransport(roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: &cancellationReader{
			cancel: cancel, err: errors.New("SENTINEL_PRIVATE_READER_CAUSE"),
		}}, nil
	}))
	_, err := transport.ExchangeCode(ctx, profile, []byte("SENTINEL_AUTHORIZATION_CODE"), bytes.Repeat([]byte{'A'}, 43))
	if !errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "SENTINEL_PRIVATE_READER_CAUSE") {
		t.Fatalf("body-read cancellation classification = %v", err)
	}

	transport, _ = NewHTTPTransport(roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: &cancellationReader{
			err: context.DeadlineExceeded,
		}}, nil
	}))
	_, err = transport.ExchangeCode(context.Background(), profile, []byte("SENTINEL_AUTHORIZATION_CODE"), bytes.Repeat([]byte{'A'}, 43))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("body-read deadline classification = %v", err)
	}

	transport, _ = NewHTTPTransport(roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: &cancellationReader{
			err: errors.New("SENTINEL_PRIVATE_READER_CAUSE"),
		}}, nil
	}))
	_, err = transport.ExchangeCode(context.Background(), profile, []byte("SENTINEL_AUTHORIZATION_CODE"), bytes.Repeat([]byte{'A'}, 43))
	if err == nil || err.Error() != string(app.ProviderLifecycleTransient) ||
		strings.Contains(err.Error(), "SENTINEL_PRIVATE_READER_CAUSE") || errors.Unwrap(err) != nil {
		t.Fatalf("body-read failure classification = %v", err)
	}
}

func TestSensitiveSourceHasNoImmutableParserOrFormCopies(t *testing.T) {
	for _, filename := range []string{"transport.go", "oauth.go"} {
		source, err := os.ReadFile(filename)
		if err != nil {
			t.Fatal(err)
		}
		for _, forbidden := range []string{
			`"encoding/json"`, "json.RawMessage", "url.ParseQuery", "url.ParseRequestURI",
			"string(clientSecret)", "string(code)", "string(verifier)", "string(accessToken)",
		} {
			if bytes.Contains(source, []byte(forbidden)) {
				t.Fatalf("%s contains forbidden immutable sensitive surface %q", filename, forbidden)
			}
		}
	}
}

func TestHTTPTransportTimeoutsAndSeam(t *testing.T) {
	dummyRT := roundTripFunc(func(*http.Request) (*http.Response, error) {
		return response(http.StatusOK, "{}"), nil
	})
	transport, err := NewHTTPTransport(dummyRT)
	if err != nil {
		t.Fatalf("NewHTTPTransport error: %v", err)
	}
	if transport.client == nil || transport.client.Timeout != 30*time.Second {
		t.Fatalf("control client timeout = %v, want 30s", transport.client.Timeout)
	}
	if transport.personalClient == nil || transport.personalClient.Timeout != 30*time.Second {
		t.Fatalf("personal client timeout = %v, want 30s", transport.personalClient.Timeout)
	}
	if transport.executionClient == nil || transport.executionClient.Timeout != 0 {
		t.Fatal("execution client must have no total timeout")
	}
	if transport.client.CheckRedirect == nil || transport.client.CheckRedirect(nil, nil) != http.ErrUseLastResponse {
		t.Fatal("control client CheckRedirect mismatch")
	}
	if transport.personalClient.CheckRedirect == nil || transport.personalClient.CheckRedirect(nil, nil) != http.ErrUseLastResponse {
		t.Fatal("personal client CheckRedirect mismatch")
	}
	if transport.executionClient.CheckRedirect == nil || transport.executionClient.CheckRedirect(nil, nil) != http.ErrUseLastResponse {
		t.Fatal("execution client CheckRedirect mismatch")
	}

	// Validation in newHTTPTransportWithTimeouts
	if _, err := newHTTPTransportWithTimeouts(nil, 30*time.Second); err == nil {
		t.Fatal("newHTTPTransportWithTimeouts accepted nil roundTripper")
	}
	if _, err := newHTTPTransportWithTimeouts(dummyRT, 0); err == nil {
		t.Fatal("newHTTPTransportWithTimeouts accepted zero control timeout")
	}
	if _, err := newHTTPTransportWithTimeouts(dummyRT, -1*time.Second); err == nil {
		t.Fatal("newHTTPTransportWithTimeouts accepted negative control timeout")
	}

	customTransport, err := newHTTPTransportWithTimeouts(dummyRT, 10*time.Millisecond)
	if err != nil {
		t.Fatalf("custom newHTTPTransportWithTimeouts error: %v", err)
	}
	if customTransport.client.Timeout != 10*time.Millisecond {
		t.Fatalf("custom control timeout = %v, want 10ms", customTransport.client.Timeout)
	}
	if customTransport.personalClient.Timeout != 10*time.Millisecond {
		t.Fatalf("custom personal timeout = %v, want 10ms", customTransport.personalClient.Timeout)
	}
	if customTransport.executionClient.Timeout != 0 {
		t.Fatalf("execution client timeout = %v, want 0", customTransport.executionClient.Timeout)
	}
}

func response(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

func TestHTTPTransportClosesResponseBodyOnDoError(t *testing.T) {
	profile := mustProfile(t, personalKind, personalProfile)
	defer profile.Dispose()

	redirectResponse := func(body *trackingReadCloser) *http.Response {
		header := make(http.Header)
		header.Set("Location", "https://example.test/redirected")
		return &http.Response{
			StatusCode: http.StatusFound,
			Header:     header,
			Body:       body,
		}
	}

	newFailingTransport := func() (*HTTPTransport, *trackingReadCloser, *int) {
		calls := 0
		body := &trackingReadCloser{reader: strings.NewReader("ignored")}
		transport, err := NewHTTPTransport(roundTripFunc(func(*http.Request) (*http.Response, error) {
			calls++
			return redirectResponse(body), nil
		}))
		if err != nil {
			t.Fatal(err)
		}
		transport.client.CheckRedirect = func(*http.Request, []*http.Request) error {
			return errors.New("SENTINEL_DO_ERROR")
		}
		transport.personalClient.CheckRedirect = func(*http.Request, []*http.Request) error {
			return errors.New("SENTINEL_DO_ERROR")
		}
		return transport, body, &calls
	}

	t.Run("ExchangeCode", func(t *testing.T) {
		transport, body, calls := newFailingTransport()
		if _, err := transport.ExchangeCode(
			context.Background(),
			profile,
			[]byte("SENTINEL_AUTH_CODE"),
			bytes.Repeat([]byte{'a'}, 43),
		); err == nil {
			t.Fatal("ExchangeCode unexpectedly succeeded")
		}
		if *calls != 1 || !body.closed.Load() {
			t.Fatalf("ExchangeCode calls=%d closed=%t, want 1/true", *calls, body.closed.Load())
		}
	})

	t.Run("UserInfo", func(t *testing.T) {
		transport, body, calls := newFailingTransport()
		if _, err := transport.UserInfo(context.Background(), []byte("SENTINEL_ACCESS_TOKEN")); err == nil {
			t.Fatal("UserInfo unexpectedly succeeded")
		}
		if *calls != 1 || !body.closed.Load() {
			t.Fatalf("UserInfo calls=%d closed=%t, want 1/true", *calls, body.closed.Load())
		}
	})

	t.Run("loadPersonalProject", func(t *testing.T) {
		transport, body, calls := newFailingTransport()
		account := executionTestAccount(t, personalKind, personalScope)
		if _, err := transport.fetchPersonalModels(context.Background(), account, []byte("SENTINEL_ACCESS_TOKEN")); err == nil {
			t.Fatal("fetchPersonalModels unexpectedly succeeded")
		}
		if *calls != 1 || !body.closed.Load() {
			t.Fatalf("loadPersonalProject calls=%d closed=%t, want 1/true", *calls, body.closed.Load())
		}
	})

	t.Run("fetchPersonalModels", func(t *testing.T) {
		discoveryBody := &trackingReadCloser{reader: strings.NewReader("ignored")}
		discoveryCalls := 0
		transport, err := NewHTTPTransport(roundTripFunc(func(request *http.Request) (*http.Response, error) {
			if request.URL.String() == personalLoadCodeAssistEndpoint {
				return response(http.StatusOK, `{"cloudaicompanionProject":"sentinel-project"}`), nil
			}
			discoveryCalls++
			return redirectResponse(discoveryBody), nil
		}))
		if err != nil {
			t.Fatal(err)
		}
		transport.personalClient.CheckRedirect = func(*http.Request, []*http.Request) error {
			return errors.New("SENTINEL_DISCOVERY_DO_ERROR")
		}
		account := executionTestAccount(t, personalKind, personalScope)
		if _, err := transport.fetchPersonalModels(context.Background(), account, []byte("SENTINEL_ACCESS_TOKEN")); err == nil {
			t.Fatal("fetchPersonalModels unexpectedly succeeded")
		}
		if discoveryCalls != 1 || !discoveryBody.closed.Load() {
			t.Fatalf("fetchPersonalModels calls=%d closed=%t, want 1/true", discoveryCalls, discoveryBody.closed.Load())
		}
	})

	t.Run("fetchPersonalQuota", func(t *testing.T) {
		quotaBody := &trackingReadCloser{reader: strings.NewReader("ignored")}
		quotaCalls := 0
		transport, err := NewHTTPTransport(roundTripFunc(func(request *http.Request) (*http.Response, error) {
			if request.URL.String() == personalLoadCodeAssistEndpoint {
				return response(http.StatusOK, `{"cloudaicompanionProject":"sentinel-project"}`), nil
			}
			quotaCalls++
			return redirectResponse(quotaBody), nil
		}))
		if err != nil {
			t.Fatal(err)
		}
		transport.personalClient.CheckRedirect = func(*http.Request, []*http.Request) error {
			return errors.New("SENTINEL_QUOTA_DO_ERROR")
		}
		account := executionTestAccount(t, personalKind, personalScope)
		if _, err := transport.fetchPersonalQuota(context.Background(), account, []byte("SENTINEL_ACCESS_TOKEN")); err == nil {
			t.Fatal("fetchPersonalQuota unexpectedly succeeded")
		}
		if quotaCalls != 1 || !quotaBody.closed.Load() {
			t.Fatalf("fetchPersonalQuota calls=%d closed=%t, want 1/true", quotaCalls, quotaBody.closed.Load())
		}
	})
}
