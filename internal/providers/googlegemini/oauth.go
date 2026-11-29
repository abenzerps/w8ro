package googlegemini

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
)

const (
	authorizationEndpoint = "https://accounts.google.com/o/oauth2/v2/auth"
	tokenEndpoint         = "https://oauth2.googleapis.com/token" //nolint:gosec // This is a public protocol endpoint, not a credential.
	userInfoEndpoint      = "https://www.googleapis.com/oauth2/v3/userinfo"
	redirectURI           = "https://antigravity.google/oauth-callback"
	maxAuthorizationInput = 4_096
	stateEntropyBytes     = 32
	verifierEntropyBytes  = 64
)

var oauthScopes = []string{
	"openid",
	"https://www.googleapis.com/auth/cloud-platform",
	"https://www.googleapis.com/auth/userinfo.email",
	"https://www.googleapis.com/auth/userinfo.profile",
	"https://www.googleapis.com/auth/cclog",
	"https://www.googleapis.com/auth/experimentsandconfigs",
}

type OAuthTransport interface {
	ExchangeCode(
		context.Context,
		*OAuthProfile,
		[]byte,
		[]byte,
	) (*OAuthToken, error)
	UserInfo(context.Context, []byte) (OAuthUserInfo, error)
}

type OAuthToken struct {
	mu           sync.Mutex
	accessToken  []byte
	refreshToken []byte
}

func NewOAuthToken(accessToken, refreshToken []byte) (*OAuthToken, error) {
	if !validOAuthToken(accessToken) || !validRefreshToken(refreshToken) {
		return nil, oauthError()
	}
	return &OAuthToken{
		accessToken: bytes.Clone(accessToken), refreshToken: bytes.Clone(refreshToken),
	}, nil
}

func (token *OAuthToken) withAccessToken(callback func([]byte) error) error {
	if token == nil || callback == nil {
		return oauthError()
	}
	token.mu.Lock()
	if !validOAuthToken(token.accessToken) {
		token.mu.Unlock()
		return oauthError()
	}
	value := bytes.Clone(token.accessToken)
	token.mu.Unlock()
	defer clear(value)
	return callback(value)
}

func (token *OAuthToken) takeRefreshToken() ([]byte, error) {
	if token == nil {
		return nil, oauthError()
	}
	token.mu.Lock()
	defer token.mu.Unlock()
	if !validRefreshToken(token.refreshToken) {
		return nil, oauthError()
	}
	value := token.refreshToken
	token.refreshToken = nil
	return value, nil
}

func (token *OAuthToken) Dispose() {
	if token == nil {
		return
	}
	token.mu.Lock()
	clear(token.accessToken)
	clear(token.refreshToken)
	token.accessToken = nil
	token.refreshToken = nil
	token.mu.Unlock()
}

func (*OAuthToken) String() string   { return redactedValue }
func (*OAuthToken) GoString() string { return redactedValue }

func (*OAuthToken) Format(state fmt.State, verb rune) {
	value := redactedValue
	if verb == 'q' {
		value = strconv.Quote(value)
	}
	_, _ = io.WriteString(state, value)
}

func (*OAuthToken) MarshalJSON() ([]byte, error) {
	return nil, errors.New(serializationErr)
}

type OAuthUserInfo struct {
	identity accounts.ProviderIdentityKey
	display  accounts.DisplayLabel
}

func NewOAuthUserInfo(subject, email string) (OAuthUserInfo, error) {
	identity, err := accounts.ParseProviderIdentityKey(subject)
	if err != nil || !validEmail(email) {
		return OAuthUserInfo{}, oauthError()
	}
	display, err := accounts.ParseDisplayLabel(email)
	if err != nil {
		return OAuthUserInfo{}, oauthError()
	}
	return OAuthUserInfo{identity: identity, display: display}, nil
}

func (info OAuthUserInfo) Identity() accounts.ProviderIdentityKey { return info.identity }
func (info OAuthUserInfo) DisplayLabel() accounts.DisplayLabel    { return info.display }

func (info OAuthUserInfo) validate() error {
	if info.identity.Validate() != nil || info.display.Validate() != nil ||
		!validEmail(info.display.String()) {
		return oauthError()
	}
	return nil
}

type authorizationSession struct {
	mu        sync.Mutex
	state     []byte
	verifier  []byte
	url       string
	used      bool
	codeReady bool
}

func newAuthorizationSession(
	profile *OAuthProfile,
	entropy io.Reader,
) (*authorizationSession, error) {
	if profile == nil || profile.Validate() != nil || interfaceNil(entropy) {
		return nil, oauthError()
	}
	stateRaw := make([]byte, stateEntropyBytes)
	verifierRaw := make([]byte, verifierEntropyBytes)
	defer clear(stateRaw)
	defer clear(verifierRaw)
	if _, err := io.ReadFull(entropy, stateRaw); err != nil {
		return nil, oauthError()
	}
	if _, err := io.ReadFull(entropy, verifierRaw); err != nil {
		return nil, oauthError()
	}
	state := []byte(base64.RawURLEncoding.EncodeToString(stateRaw))
	verifier := []byte(base64.RawURLEncoding.EncodeToString(verifierRaw))
	challenge := pkceChallenge(verifier)
	defer clear(challenge)

	var authorizationURL string
	err := profile.UseClientValues(func(clientID, _ []byte) error {
		values := url.Values{
			"access_type":           {"offline"},
			"client_id":             {string(clientID)},
			"code_challenge":        {string(challenge)},
			"code_challenge_method": {"S256"},
			"prompt":                {"consent"},
			"redirect_uri":          {redirectURI},
			"response_type":         {"code"},
			"scope":                 {strings.Join(oauthScopes, " ")},
			"state":                 {string(state)},
		}
		authorizationURL = authorizationEndpoint + "?" + values.Encode()
		return nil
	})
	if err != nil || len(authorizationURL) == 0 || len(authorizationURL) > 4_096 {
		clear(state)
		clear(verifier)
		return nil, oauthError()
	}
	return &authorizationSession{state: state, verifier: verifier, url: authorizationURL}, nil
}

func (session *authorizationSession) presentation() (app.SetupPresentation, error) {
	if session == nil || session.url == "" {
		return app.SetupPresentation{}, oauthError()
	}
	presentation, err := app.NewSetupPresentation(session.url)
	if err != nil {
		return app.SetupPresentation{}, oauthError()
	}
	return presentation, nil
}

func (session *authorizationSession) consume(input []byte) ([]byte, error) {
	if session == nil {
		return nil, oauthError()
	}
	session.mu.Lock()
	if session.used || !validState(session.state) || !validVerifier(session.verifier) {
		session.mu.Unlock()
		return nil, oauthError()
	}
	session.used = true
	expectedState := bytes.Clone(session.state)
	clear(session.state)
	session.state = nil
	session.mu.Unlock()
	defer clear(expectedState)
	if len(input) == 0 || len(input) > maxAuthorizationInput || !utf8.Valid(input) {
		return nil, oauthError()
	}
	var code []byte
	var err error
	if bytes.Contains(input, []byte("://")) {
		code, err = parseCallback(input, expectedState)
	} else if validRawAuthorizationCode(input) {
		code = bytes.Clone(input)
	} else {
		err = oauthError()
	}
	if err != nil {
		clear(code)
		return nil, oauthError()
	}
	session.mu.Lock()
	session.codeReady = true
	session.mu.Unlock()
	return code, nil
}

func (session *authorizationSession) useVerifier(callback func([]byte) error) error {
	if session == nil || callback == nil {
		return oauthError()
	}
	session.mu.Lock()
	if !session.used || !session.codeReady || !validVerifier(session.verifier) {
		session.mu.Unlock()
		return oauthError()
	}
	value := bytes.Clone(session.verifier)
	session.codeReady = false
	clear(session.verifier)
	session.verifier = nil
	session.mu.Unlock()
	defer clear(value)
	return callback(value)
}

func (session *authorizationSession) Dispose() {
	if session == nil {
		return
	}
	session.mu.Lock()
	clear(session.state)
	clear(session.verifier)
	session.state = nil
	session.verifier = nil
	session.url = ""
	session.used = true
	session.codeReady = false
	session.mu.Unlock()
}

type oauthFlow struct {
	binding   *PersonalProfileBinding
	transport OAuthTransport
	entropy   io.Reader
}

type authorizationResult struct {
	info  OAuthUserInfo
	token *OAuthToken
}

func (result *authorizationResult) Dispose() {
	if result == nil {
		return
	}
	result.token.Dispose()
	result.token = nil
}

func (flow *oauthFlow) authorize(
	ctx context.Context,
	kind accounts.AccountKind,
	interaction app.SetupInteraction,
) (*authorizationResult, error) {
	if flow == nil || flow.binding == nil || flow.binding.Validate() != nil ||
		interfaceNil(flow.transport) || interfaceNil(flow.entropy) || interfaceNil(interaction) || ctx == nil ||
		kind.Validate() != nil || kind.String() != personalKind {
		return nil, oauthError()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	profile, err := flow.binding.profile()
	if err != nil {
		return nil, oauthError()
	}
	session, err := newAuthorizationSession(profile, flow.entropy)
	if err != nil {
		return nil, oauthError()
	}
	defer session.Dispose()
	presentation, err := session.presentation()
	if err != nil {
		return nil, oauthError()
	}
	if err := interaction.Present(ctx, presentation); err != nil {
		return nil, err
	}
	prompt, err := app.NewSetupPresentation("Paste the authorization code or link.")
	if err != nil {
		return nil, oauthError()
	}
	request, err := app.NewSetupInputRequest(prompt, maxAuthorizationInput, app.SetupInputNoEcho)
	if err != nil {
		return nil, oauthError()
	}
	input, err := interaction.ReadInput(ctx, request)
	defer clear(input)
	if err != nil {
		return nil, err
	}
	code, err := session.consume(input)
	if err != nil {
		return nil, oauthError()
	}
	defer clear(code)
	var token *OAuthToken
	err = session.useVerifier(func(verifier []byte) error {
		var exchangeErr error
		token, exchangeErr = flow.transport.ExchangeCode(ctx, profile, code, verifier)
		return exchangeErr
	})
	if err != nil || token == nil {
		token.Dispose()
		if err == nil {
			err = oauthError()
		}
		return nil, err
	}
	owned := true
	defer func() {
		if owned {
			token.Dispose()
		}
	}()
	var info OAuthUserInfo
	err = token.withAccessToken(func(accessToken []byte) error {
		var infoErr error
		info, infoErr = flow.transport.UserInfo(ctx, accessToken)
		return infoErr
	})
	if err != nil || info.validate() != nil {
		if err == nil {
			err = oauthError()
		}
		return nil, err
	}
	owned = false
	return &authorizationResult{info: info, token: token}, nil
}

func parseCallback(input, expectedState []byte) ([]byte, error) {
	return parseCallbackWithDecoder(input, expectedState, decodeQueryComponent)
}

func parseCallbackWithDecoder(input, expectedState []byte, decode func([]byte) ([]byte, bool)) ([]byte, error) {
	prefix := []byte(redirectURI + "?")
	if len(input) <= len(prefix) || !bytes.Equal(input[:len(prefix)], prefix) ||
		bytes.Contains(input[len(prefix):], []byte{'#'}) {
		return nil, oauthError()
	}
	query := input[len(prefix):]
	separator := bytes.IndexByte(query, '&')
	if separator <= 0 || separator == len(query)-1 || bytes.IndexByte(query[separator+1:], '&') >= 0 {
		return nil, oauthError()
	}
	var code, state []byte
	defer func() {
		clear(code)
		clear(state)
	}()
	for _, field := range [][]byte{query[:separator], query[separator+1:]} {
		equals := bytes.IndexByte(field, '=')
		if equals <= 0 {
			return nil, oauthError()
		}
		key, ok := decode(field[:equals])
		if !ok {
			return nil, oauthError()
		}
		value, ok := decode(field[equals+1:])
		if !ok {
			clear(key)
			return nil, oauthError()
		}
		switch {
		case bytes.Equal(key, []byte("code")) && code == nil:
			code = value
		case bytes.Equal(key, []byte("state")) && state == nil:
			state = value
		default:
			clear(value)
			clear(key)
			return nil, oauthError()
		}
		clear(key)
	}
	if !validRawAuthorizationCode(code) || !bytes.Equal(state, expectedState) {
		return nil, oauthError()
	}
	result := code
	code = nil // Ownership of the successful code passes to the caller.
	return result, nil
}

func decodeQueryComponent(input []byte) ([]byte, bool) {
	decoded := make([]byte, 0, len(input))
	fail := func() ([]byte, bool) {
		clear(decoded)
		return nil, false
	}
	for index := 0; index < len(input); index++ {
		switch input[index] {
		case '%':
			if index+2 >= len(input) {
				return fail()
			}
			high, highOK := hexValue(input[index+1])
			low, lowOK := hexValue(input[index+2])
			if !highOK || !lowOK {
				return fail()
			}
			decoded = append(decoded, high<<4|low)
			index += 2
		case '+':
			decoded = append(decoded, ' ')
		default:
			decoded = append(decoded, input[index])
		}
	}
	return decoded, true
}

func pkceChallenge(verifier []byte) []byte {
	digest := sha256.Sum256(verifier)
	return []byte(base64.RawURLEncoding.EncodeToString(digest[:]))
}

func validState(value []byte) bool {
	return len(value) == 43 && validBase64URL(value)
}

func validVerifier(value []byte) bool {
	return len(value) >= 43 && len(value) <= 128 && validBase64URL(value)
}

func validBase64URL(value []byte) bool {
	for _, character := range value {
		if character >= 'A' && character <= 'Z' || character >= 'a' && character <= 'z' ||
			character >= '0' && character <= '9' || character == '-' || character == '_' {
			continue
		}
		return false
	}
	return true
}

func validRawAuthorizationCode(value []byte) bool {
	if len(value) == 0 || len(value) > maxAuthorizationInput {
		return false
	}
	for _, character := range value {
		if character < 0x21 || character > 0x7e {
			return false
		}
	}
	return true
}

func validOAuthToken(value []byte) bool {
	return len(value) > 0 && len(value) <= 65_536
}

func validEmail(value string) bool {
	if len(value) == 0 || len(value) > 256 || !utf8.ValidString(value) ||
		strings.TrimSpace(value) != value || strings.Count(value, "@") != 1 {
		return false
	}
	parts := strings.Split(value, "@")
	if len(parts[0]) == 0 || len(parts[1]) == 0 || strings.HasPrefix(parts[0], ".") ||
		strings.HasSuffix(parts[0], ".") || strings.HasPrefix(parts[1], ".") ||
		strings.HasSuffix(parts[1], ".") || !strings.Contains(parts[1], ".") {
		return false
	}
	for _, character := range value {
		if unicode.IsControl(character) || unicode.IsSpace(character) {
			return false
		}
	}
	return true
}

func interfaceNil(value any) bool {
	if value == nil {
		return true
	}
	reflected := reflect.ValueOf(value)
	switch reflected.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return reflected.IsNil()
	default:
		return false
	}
}

type safeOAuthError struct{}

func (safeOAuthError) Error() string { return "google_oauth_failed" }

func oauthError() error { return safeOAuthError{} }
