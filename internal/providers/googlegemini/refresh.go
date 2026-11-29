package googlegemini

import (
	"bytes"
	"context"
	"io"
	"math"
	"net/http"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
)

type refreshTokenTransport interface {
	refreshToken(context.Context, *OAuthProfile, []byte) (*refreshHTTPResult, error)
}

var _ app.CredentialRefresher = (*Connector)(nil)

func (connector *Connector) refreshTransport() (refreshTokenTransport, bool) {
	if connector == nil {
		return nil, false
	}
	transport, ok := connector.flow.transport.(refreshTokenTransport)
	if !ok || interfaceNil(transport) {
		return nil, false
	}
	return transport, true
}

type refreshHTTPResult struct {
	accessToken    []byte
	refreshToken   []byte
	refreshPresent bool
	lifetime       time.Duration
	hasLifetime    bool
}

func (result *refreshHTTPResult) Dispose() {
	if result == nil {
		return
	}
	clear(result.accessToken)
	clear(result.refreshToken)
	result.accessToken = nil
	result.refreshToken = nil
	result.refreshPresent = false
	result.lifetime = 0
	result.hasLifetime = false
}

func (connector *Connector) Refresh(
	ctx context.Context,
	account accounts.Account,
	value app.ProviderCredential,
	consumer app.AccessTokenConsumer,
) (*app.CredentialRefreshResult, error) {
	credential, ok := value.(*Credential)
	if connector == nil || connector.validate() != nil || ctx == nil || consumer == nil || !ok ||
		credential == nil || validateContext(account, credential) != nil {
		return nil, oauthError()
	}
	if !credential.Usable() {
		failure, _ := app.NewProviderLifecycleError(app.ProviderLifecycleReauthRequired)
		return nil, failure
	}
	if account.Kind.String() != personalKind || account.ScopeKey.String() != personalScope {
		return nil, oauthError()
	}
	transport, ok := connector.refreshTransport()
	if !ok {
		return nil, oauthError()
	}
	profile, err := connector.binding.profile()
	if err != nil {
		return nil, oauthError()
	}

	var response *refreshHTTPResult
	defer func() { response.Dispose() }()
	var returnedIdentical bool
	err = credential.withRefreshToken(func(refreshToken []byte) error {
		var refreshErr error
		response, refreshErr = transport.refreshToken(ctx, profile, refreshToken)
		if refreshErr == nil && response != nil && response.refreshPresent {
			returnedIdentical = bytes.Equal(response.refreshToken, refreshToken)
		}
		return refreshErr
	})
	if err != nil || response == nil {
		if err == nil {
			err = oauthError()
		}
		return nil, err
	}
	if !validOAuthToken(response.accessToken) {
		return nil, oauthError()
	}

	var refreshResult *app.CredentialRefreshResult
	transferred := false
	defer func() {
		if !transferred {
			refreshResult.Dispose()
		}
	}()
	if !response.refreshPresent || returnedIdentical {
		if response.hasLifetime {
			refreshResult, err = app.NewUnchangedCredentialRefreshWithLifetime(response.lifetime)
		} else {
			refreshResult = app.NewUnchangedCredentialRefresh()
		}
	} else {
		replacement, replacementErr := NewCredential(account.Kind, credential.subject, response.refreshToken)
		if replacementErr != nil || validateContext(account, replacement) != nil {
			replacement.Dispose()
			return nil, oauthError()
		}
		if response.hasLifetime {
			refreshResult, err = app.NewReplacementCredentialRefreshWithLifetime(
				replacement, response.lifetime,
			)
		} else {
			refreshResult, err = app.NewReplacementCredentialRefresh(replacement)
		}
		if err != nil {
			replacement.Dispose()
		}
	}
	if err != nil || refreshResult == nil {
		return nil, oauthError()
	}
	borrowed := bytes.Clone(response.accessToken)
	defer clear(borrowed)
	if consumerErr := consumer(borrowed); consumerErr != nil {
		return nil, oauthError()
	}
	transferred = true
	return refreshResult, nil
}

func (transport *HTTPTransport) refreshToken(
	ctx context.Context,
	profile *OAuthProfile,
	refreshToken []byte,
) (*refreshHTTPResult, error) {
	if transport == nil || transport.client == nil || ctx == nil || profile == nil ||
		profile.Validate() != nil || !validRefreshToken(refreshToken) {
		return nil, oauthError()
	}
	var body []byte
	err := profile.UseClientValues(func(clientID, clientSecret []byte) error {
		var ok bool
		body, ok = appendFormField(body, true, "client_id", clientID)
		if ok {
			body, ok = appendFormField(body, false, "client_secret", clientSecret)
		}
		if ok {
			body, ok = appendFormField(body, false, "refresh_token", refreshToken)
		}
		if ok {
			body, ok = appendFormField(body, false, "grant_type", []byte("refresh_token"))
		}
		if !ok {
			return oauthError()
		}
		return nil
	})
	if err != nil || len(body) == 0 || len(body) > maxProviderResponseBytes {
		clear(body)
		return nil, oauthError()
	}
	defer clear(body)
	request, err := newOwnedBodyRequest(ctx, http.MethodPost, tokenEndpoint, body)
	if err != nil {
		return nil, oauthError()
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := transport.client.Do(request)
	if err != nil {
		closeResponseBody(response)
		return nil, safeTransportError(ctx, err)
	}
	if response == nil || response.Body == nil {
		return nil, oauthError()
	}
	defer func() { _ = response.Body.Close() }()
	responseBody, err := io.ReadAll(io.LimitReader(response.Body, maxProviderResponseBytes+1))
	if err != nil {
		clear(responseBody)
		return nil, safeTransportError(ctx, err)
	}
	defer clear(responseBody)
	if len(responseBody) > maxProviderResponseBytes {
		return nil, oauthError()
	}
	if response.StatusCode >= 200 && response.StatusCode <= 299 {
		return parseRefreshSuccess(responseBody)
	}
	if response.StatusCode == http.StatusBadRequest || response.StatusCode == http.StatusUnauthorized {
		tokenError := parseOAuthTokenError(responseBody)
		if tokenError == oauthTokenErrorClientUpdateRequired {
			failure, _ := app.NewProviderLifecycleError(app.ProviderLifecycleClientUpdateRequired)
			return nil, failure
		}
		if response.StatusCode == http.StatusBadRequest && tokenError == oauthTokenErrorInvalidGrant {
			failure, _ := app.NewProviderLifecycleError(app.ProviderLifecycleReauthRequired)
			return nil, failure
		}
	}
	if response.StatusCode == http.StatusTooManyRequests ||
		(response.StatusCode >= 500 && response.StatusCode <= 599) {
		failure, _ := app.NewProviderLifecycleError(app.ProviderLifecycleTransient)
		return nil, failure
	}
	return nil, oauthError()
}

func parseRefreshSuccess(input []byte) (*refreshHTTPResult, error) {
	parser := providerJSONParser{jsonByteParser: jsonByteParser{input: input}}
	result := &refreshHTTPResult{}
	var tokenType []byte
	defer func() { clear(tokenType) }()
	seen := uint8(0)
	err := parser.object(func(key []byte) bool {
		switch {
		case bytes.Equal(key, []byte("access_token")):
			if seen&1 != 0 {
				return false
			}
			seen |= 1
			result.accessToken = parser.stringValue()
			return result.accessToken != nil
		case bytes.Equal(key, []byte("token_type")):
			if seen&2 != 0 {
				return false
			}
			seen |= 2
			tokenType = parser.stringValue()
			return tokenType != nil
		case bytes.Equal(key, []byte("refresh_token")):
			if seen&4 != 0 {
				return false
			}
			seen |= 4
			result.refreshPresent = true
			result.refreshToken = parser.stringValue()
			return result.refreshToken != nil && validRefreshToken(result.refreshToken)
		case bytes.Equal(key, []byte("expires_in")):
			if seen&8 != 0 {
				return false
			}
			seen |= 8
			seconds, ok := parser.positiveUint64()
			if !ok || seconds > uint64(math.MaxInt64/int64(time.Second)) {
				return false
			}
			result.lifetime = time.Duration(seconds) * time.Second
			result.hasLifetime = true
			return result.lifetime > 0
		default:
			return parser.skipValue(1)
		}
	})
	if err != nil || seen&3 != 3 || !bytes.Equal(tokenType, []byte("Bearer")) ||
		!validOAuthToken(result.accessToken) {
		result.Dispose()
		return nil, oauthError()
	}
	return result, nil
}

type oauthTokenError uint8

const (
	oauthTokenErrorUnknown oauthTokenError = iota
	oauthTokenErrorInvalidGrant
	oauthTokenErrorClientUpdateRequired
)

// parseOAuthTokenError retains only a closed classification of the top-level error.
func parseOAuthTokenError(input []byte) oauthTokenError {
	parser := providerJSONParser{jsonByteParser: jsonByteParser{input: input}}
	var value []byte
	defer func() { clear(value) }()
	seen := false
	err := parser.object(func(key []byte) bool {
		if bytes.Equal(key, []byte("error")) {
			if seen {
				return false
			}
			seen = true
			value = parser.stringValue()
			return value != nil
		}
		return parser.skipValue(1)
	})
	if err != nil || !seen {
		return oauthTokenErrorUnknown
	}
	switch {
	case bytes.Equal(value, []byte("invalid_grant")):
		return oauthTokenErrorInvalidGrant
	case bytes.Equal(value, []byte("invalid_client")),
		bytes.Equal(value, []byte("unauthorized_client")),
		bytes.Equal(value, []byte("deleted_client")),
		bytes.Equal(value, []byte("disabled_client")):
		return oauthTokenErrorClientUpdateRequired
	default:
		return oauthTokenErrorUnknown
	}
}

func (parser *providerJSONParser) positiveUint64() (uint64, bool) {
	if parser.offset >= len(parser.input) || parser.input[parser.offset] < '1' ||
		parser.input[parser.offset] > '9' {
		return 0, false
	}
	var value uint64
	for parser.offset < len(parser.input) && parser.input[parser.offset] >= '0' &&
		parser.input[parser.offset] <= '9' {
		digit := uint64(parser.input[parser.offset] - '0')
		if value > (math.MaxUint64-digit)/10 {
			return 0, false
		}
		value = value*10 + digit
		parser.offset++
	}
	return value, value > 0
}
