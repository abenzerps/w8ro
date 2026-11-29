package googlegemini

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
)

type sentinelInteraction struct {
	input       []byte
	presented   []app.SetupPresentation
	lastRequest app.SetupInputRequest
	err         error
}

func (interaction *sentinelInteraction) Present(_ context.Context, value app.SetupPresentation) error {
	interaction.presented = append(interaction.presented, value)
	return interaction.err
}

func (interaction *sentinelInteraction) ReadInput(_ context.Context, request app.SetupInputRequest) ([]byte, error) {
	interaction.lastRequest = request
	return bytes.Clone(interaction.input), interaction.err
}

type sentinelOAuthTransport struct {
	info          OAuthUserInfo
	exchangeCalls int
	userInfoCalls int
}

func (transport *sentinelOAuthTransport) ExchangeCode(
	_ context.Context, _ *OAuthProfile, code, verifier []byte,
) (*OAuthToken, error) {
	transport.exchangeCalls++
	if string(code) != "SENTINEL_AUTHORIZATION_CODE" || !validVerifier(verifier) {
		return nil, errors.New("sentinel_exchange_rejected")
	}
	return NewOAuthToken([]byte("SENTINEL_ACCESS_TOKEN"), []byte("SENTINEL_REFRESH_TOKEN"))
}

func (transport *sentinelOAuthTransport) UserInfo(_ context.Context, token []byte) (OAuthUserInfo, error) {
	transport.userInfoCalls++
	if string(token) != "SENTINEL_ACCESS_TOKEN" {
		return OAuthUserInfo{}, errors.New("sentinel_token_rejected")
	}
	return transport.info, nil
}

func TestPKCEGolden(t *testing.T) {
	verifier := []byte("iMnq5o6zALKXGivsnlom_0F5_WYda32GHkxlV7mq7hQ")
	if got := string(pkceChallenge(verifier)); got != "0hPACMZBmvGDCaBn33ELx9ShC7snmkvqYqs3IR7Q6mk" {
		t.Fatalf("PKCE challenge = %q", got)
	}
}

func TestAuthorizationPresentationAndNoEchoBoundedInput(t *testing.T) {
	binding := testPersonalBinding(t)
	defer binding.Dispose()
	info, _ := NewOAuthUserInfo("sentinel-subject", "user@example.test")
	transport := &sentinelOAuthTransport{info: info}
	interaction := &sentinelInteraction{input: []byte("SENTINEL_AUTHORIZATION_CODE")}
	flow := oauthFlow{binding: binding, transport: transport, entropy: bytes.NewReader(bytes.Repeat([]byte{7}, 96))}
	result, err := flow.authorize(context.Background(), mustKind(t, personalKind), interaction)
	if err != nil {
		t.Fatal(err)
	}
	defer result.Dispose()
	if len(interaction.presented) != 1 || interaction.lastRequest.Mode() != app.SetupInputNoEcho ||
		interaction.lastRequest.MaximumBytes() != maxAuthorizationInput {
		t.Fatal("authorization interaction contract mismatch")
	}
	parsed, err := url.Parse(interaction.presented[0].Text())
	if err != nil || parsed.Scheme != "https" || parsed.Host != "accounts.google.com" {
		t.Fatal("authorization URL origin mismatch")
	}
	query := parsed.Query()
	for key, expected := range map[string]string{
		"response_type": "code", "access_type": "offline", "prompt": "consent",
		"redirect_uri": redirectURI, "code_challenge_method": "S256",
	} {
		if query.Get(key) != expected {
			t.Fatalf("authorization parameter %s mismatch", key)
		}
	}
	exactScopes := strings.Join([]string{
		"openid",
		"https://www.googleapis.com/auth/cloud-platform",
		"https://www.googleapis.com/auth/userinfo.email",
		"https://www.googleapis.com/auth/userinfo.profile",
		"https://www.googleapis.com/auth/cclog",
		"https://www.googleapis.com/auth/experimentsandconfigs",
	}, " ")
	if query.Get("scope") != exactScopes || transport.exchangeCalls != 1 || transport.userInfoCalls != 1 {
		t.Fatal("authorization scope or call count mismatch")
	}
}

func TestAuthorizationSessionEntropyAndSingleUse(t *testing.T) {
	profile := mustProfile(t, personalKind, personalProfile)
	defer profile.Dispose()
	if session, err := newAuthorizationSession(profile, io.LimitReader(bytes.NewReader([]byte{1}), 1)); err == nil || session != nil {
		t.Fatal("short entropy accepted")
	}
	invalidSession, err := newAuthorizationSession(profile, bytes.NewReader(bytes.Repeat([]byte{4}, 96)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := invalidSession.consume([]byte("invalid code with spaces")); err == nil {
		t.Fatal("invalid code accepted")
	}
	if err := invalidSession.useVerifier(func([]byte) error { return nil }); err == nil {
		t.Fatal("invalid code enabled verifier use")
	}
	invalidSession.Dispose()
	session, err := newAuthorizationSession(profile, bytes.NewReader(bytes.Repeat([]byte{9}, 96)))
	if err != nil {
		t.Fatal(err)
	}
	defer session.Dispose()
	if _, err := session.consume([]byte("SENTINEL_AUTHORIZATION_CODE")); err != nil {
		t.Fatal(err)
	}
	if session.state != nil {
		t.Fatal("authorization state remained stored after code consumption")
	}
	if _, err := session.consume([]byte("SENTINEL_AUTHORIZATION_CODE")); err == nil {
		t.Fatal("authorization session reused")
	}
	if err := session.useVerifier(func([]byte) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if session.verifier != nil {
		t.Fatal("verifier remained stored after first borrow")
	}
	if err := session.useVerifier(func([]byte) error { return nil }); err == nil {
		t.Fatal("verifier reused")
	}

	concurrent, err := newAuthorizationSession(profile, bytes.NewReader(bytes.Repeat([]byte{8}, 96)))
	if err != nil {
		t.Fatal(err)
	}
	defer concurrent.Dispose()
	if _, err := concurrent.consume([]byte("SENTINEL_AUTHORIZATION_CODE")); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	start := make(chan struct{})
	var wait sync.WaitGroup
	wait.Add(2)
	for count := 0; count < 2; count++ {
		go func() {
			defer wait.Done()
			<-start
			_ = concurrent.useVerifier(func([]byte) error {
				calls.Add(1)
				return nil
			})
		}()
	}
	close(start)
	wait.Wait()
	if calls.Load() != 1 {
		t.Fatalf("concurrent verifier callback count = %d", calls.Load())
	}

	panicSession, err := newAuthorizationSession(profile, bytes.NewReader(bytes.Repeat([]byte{6}, 96)))
	if err != nil {
		t.Fatal(err)
	}
	retainedState := panicSession.state
	retainedVerifier := panicSession.verifier
	if _, err := panicSession.consume([]byte("SENTINEL_AUTHORIZATION_CODE")); err != nil {
		t.Fatal(err)
	}
	var borrowedVerifier []byte
	panicked := false
	func() {
		defer func() {
			if recover() != nil {
				panicked = true
			}
		}()
		_ = panicSession.useVerifier(func(value []byte) error {
			borrowedVerifier = value
			panic("SENTINEL_EXCHANGE_PANIC")
		})
	}()
	if !panicked {
		t.Fatal("verifier callback panic did not propagate")
	}
	if !allZero(borrowedVerifier) {
		t.Fatal("borrowed verifier was not zeroed on panic")
	}
	panicSession.Dispose()
	if !allZero(retainedState) || !allZero(retainedVerifier) || panicSession.state != nil ||
		panicSession.verifier != nil {
		t.Fatal("panic session retained state or verifier")
	}
}

func TestCallbackAndRawCodeStrictSeparation(t *testing.T) {
	state := []byte("AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA")
	valid := []byte(redirectURI + "?code=SENTINEL_AUTHORIZATION_CODE&state=" + string(state))
	if code, err := parseCallback(valid, state); err != nil || string(code) != "SENTINEL_AUTHORIZATION_CODE" {
		t.Fatal("valid callback rejected")
	}
	invalid := []string{
		"http://antigravity.google/oauth-callback?code=x&state=" + string(state),
		"https://evil.example/oauth-callback?code=x&state=" + string(state),
		redirectURI + "/extra?code=x&state=" + string(state),
		redirectURI + "?code=x&code=y&state=" + string(state),
		redirectURI + "?code=x&state=" + string(state) + "&state=other",
		redirectURI + "?code=x&state=wrong",
		redirectURI + "?code=x&state=" + string(state) + "&extra=y",
	}
	for _, input := range invalid {
		if _, err := parseCallback([]byte(input), state); err == nil {
			t.Fatalf("invalid callback accepted: %s", input)
		}
	}
	if !validRawAuthorizationCode([]byte("raw-code_123")) || validRawAuthorizationCode([]byte("raw code")) {
		t.Fatal("raw code grammar mismatch")
	}
}

func testPersonalBinding(t *testing.T) *PersonalProfileBinding {
	t.Helper()
	personal := mustProfile(t, personalKind, personalProfile)
	defer personal.Dispose()
	binding, err := NewPersonalProfileBinding(personal)
	if err != nil {
		t.Fatal(err)
	}
	return binding
}
