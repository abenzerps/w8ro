package googlegemini

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/core/models"
)

const (
	maxProviderResponseBytes       = 65_536
	providerRequestTimeout         = 30 * time.Second
	providerExecutionIdleTimeout   = 900 * time.Second
	providerExecutionHeaderTimeout = 900 * time.Second
	maxProviderJSONFields          = 64
	maxProviderJSONDepth           = 16
)

type personalDiscoveryDiagnosticsObserver interface {
	ObservePersonalDiscoveryDiagnostics(PersonalDiscoveryDiagnostics)
}

type personalQuotaDiagnosticsObserver interface {
	ObservePersonalQuotaDiagnostics(PersonalQuotaDiagnostics)
}

// HTTPTransport is the narrow provider-owned OAuth HTTP boundary. It never
// follows redirects and never carries provider response material in errors.
type HTTPTransport struct {
	compatibilityRejected        func()
	client                       *http.Client
	personalClient               *http.Client
	executionClient              *http.Client
	ownedPersonalTransport       *http.Transport
	ownedExecutionTransport      *http.Transport
	clientPresentation           *clientPresentationStore
	clock                        func() time.Time
	projects                     executionProjectCache
	modelMeta                    personalModelMetaCache
	personalDiscoveryDiagnostics personalDiscoveryDiagnosticsObserver
	personalQuotaDiagnostics     personalQuotaDiagnosticsObserver
}

func NewHTTPTransport(roundTripper http.RoundTripper) (*HTTPTransport, error) {
	return newHTTPTransportWithTimeouts(roundTripper, providerRequestTimeout)
}

func newHTTPTransportWithTimeouts(
	roundTripper http.RoundTripper,
	controlTimeout time.Duration,
) (*HTTPTransport, error) {
	if interfaceNil(roundTripper) || controlTimeout <= 0 {
		return nil, oauthError()
	}
	presentation, ok := newClientPresentationStore()
	if !ok {
		return nil, oauthError()
	}
	noRedirect := func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	personalRT, ownedPersonal := personalControlRoundTripper(roundTripper)
	executionRT, ownedExecution := executionRoundTripper(roundTripper)
	transport := &HTTPTransport{
		client: &http.Client{
			Transport:     roundTripper,
			Timeout:       controlTimeout,
			CheckRedirect: noRedirect,
		},
		personalClient: &http.Client{
			Transport:     personalRT,
			Timeout:       controlTimeout,
			CheckRedirect: noRedirect,
		},
		executionClient: &http.Client{
			Transport:     executionRT,
			CheckRedirect: noRedirect,
		},
		ownedPersonalTransport:  ownedPersonal,
		ownedExecutionTransport: ownedExecution,
		clientPresentation:      presentation,
		clock:                   time.Now,
	}
	if observer, ok := roundTripper.(personalDiscoveryDiagnosticsObserver); ok {
		transport.personalDiscoveryDiagnostics = observer
	}
	if observer, ok := roundTripper.(personalQuotaDiagnosticsObserver); ok {
		transport.personalQuotaDiagnostics = observer
	}
	return transport, nil
}

// enforceHTTP11 restricts a cloned transport to HTTP/1.1 without mutating its
// source configuration or dropping caller TLS roots.
func enforceHTTP11(clone *http.Transport) {
	if clone == nil {
		return
	}
	clone.ForceAttemptHTTP2 = false
	clone.TLSNextProto = make(map[string]func(authority string, c *tls.Conn) http.RoundTripper)
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	clone.Protocols = &protocols
	if clone.TLSClientConfig == nil {
		clone.TLSClientConfig = &tls.Config{
			MinVersion: tls.VersionTLS12,
			NextProtos: []string{"http/1.1"},
		}
	} else {
		if clone.TLSClientConfig.MinVersion < tls.VersionTLS12 {
			clone.TLSClientConfig.MinVersion = tls.VersionTLS12
		}
		clone.TLSClientConfig.NextProtos = []string{"http/1.1"}
	}
}

// Only concrete transports can be cloned without bypassing a caller's wrapper.
// Wrappers keep ownership of protocol, dial, TLS, and header limits.
func personalControlRoundTripper(source http.RoundTripper) (http.RoundTripper, *http.Transport) {
	if transport, ok := source.(*http.Transport); ok && transport != nil {
		clone := transport.Clone()
		enforceHTTP11(clone)
		return clone, clone
	}
	return source, nil
}

// Only concrete transports can be cloned without bypassing a caller's wrapper.
// Wrappers keep ownership of dial/TLS/header limits; request timers still apply.
func executionRoundTripper(source http.RoundTripper) (http.RoundTripper, *http.Transport) {
	if transport, ok := source.(*http.Transport); ok && transport != nil {
		clone := transport.Clone()
		clone.DialContext = (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext
		clone.TLSHandshakeTimeout = 10 * time.Second
		clone.ResponseHeaderTimeout = providerExecutionHeaderTimeout
		enforceHTTP11(clone)
		return clone, clone
	}
	return source, nil
}

func (transport *HTTPTransport) closeOwnedIdleConnections() {
	if transport == nil {
		return
	}
	if transport.ownedPersonalTransport != nil {
		transport.ownedPersonalTransport.CloseIdleConnections()
	}
	if transport.ownedExecutionTransport != nil {
		transport.ownedExecutionTransport.CloseIdleConnections()
	}
}

func (transport *HTTPTransport) ExchangeCode(
	ctx context.Context,
	profile *OAuthProfile,
	code []byte,
	verifier []byte,
) (*OAuthToken, error) {
	if transport == nil || transport.client == nil || ctx == nil || profile == nil ||
		profile.Validate() != nil || !validRawAuthorizationCode(code) || !validVerifier(verifier) {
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
			body, ok = appendFormField(body, false, "code", code)
		}
		if ok {
			body, ok = appendFormField(body, false, "code_verifier", verifier)
		}
		if ok {
			body, ok = appendFormField(body, false, "grant_type", []byte("authorization_code"))
		}
		if ok {
			body, ok = appendFormField(body, false, "redirect_uri", []byte(redirectURI))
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
	completed := false
	defer func() {
		if !completed {
			_ = request.Body.Close()
		}
	}()
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := transport.client.Do(request)
	completed = true
	if err != nil {
		closeResponseBody(response)
		return nil, safeTransportError(ctx, err)
	}
	responseBody, err := boundedCodeExchangeResponse(ctx, response)
	if err != nil {
		return nil, err
	}
	defer clear(responseBody)
	return parseTokenResponse(responseBody)
}

func (transport *HTTPTransport) UserInfo(
	ctx context.Context,
	accessToken []byte,
) (OAuthUserInfo, error) {
	if transport == nil || transport.client == nil || ctx == nil || !validOAuthToken(accessToken) {
		return OAuthUserInfo{}, oauthError()
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, userInfoEndpoint, nil)
	if err != nil {
		return OAuthUserInfo{}, oauthError()
	}
	header := make([]byte, 0, len(accessToken)+len("Bearer "))
	header = append(header, "Bearer "...)
	header = append(header, accessToken...)
	defer clear(header)
	request.Header.Set("Authorization", string(header))
	response, err := transport.client.Do(request)
	if err != nil {
		closeResponseBody(response)
		return OAuthUserInfo{}, safeTransportError(ctx, err)
	}
	responseBody, err := boundedResponse(ctx, response)
	if err != nil {
		return OAuthUserInfo{}, err
	}
	defer clear(responseBody)
	return parseUserInfoResponse(responseBody)
}

func (transport *HTTPTransport) now() time.Time {
	if transport != nil && transport.clock != nil {
		return transport.clock()
	}
	return time.Now()
}

// fetchPersonalModels composes only the Personal Cloud Code discovery flow.
// Provider-private response material is cleared before return.
func (transport *HTTPTransport) fetchPersonalModels(
	ctx context.Context,
	account accounts.Account,
	accessToken []byte,
) (result models.ServingVariants, err error) {
	if transport == nil || transport.personalClient == nil || ctx == nil ||
		account.Validate() != nil || !validOAuthToken(accessToken) {
		return models.ServingVariants{}, oauthError()
	}
	presentation, presentationKey, ok := transport.clientPresentation.snapshotWithContext()
	if !ok {
		return models.ServingVariants{}, oauthError()
	}
	project, projectEntry, err := transport.projects.getError(
		ctx,
		account,
		transport.now,
		func() ([]byte, error) {
			return transport.loadPersonalProject(ctx, accessToken, presentation)
		},
	)
	if err != nil {
		return models.ServingVariants{}, err
	}
	defer clear(project)
	seq := transport.modelMeta.nextFetchSeq()
	body := buildPersonalProjectJSONBody(project)
	defer clear(body)
	userAgent, ok := presentation.userAgent(clientPresentationPersonalDiscovery)
	if !ok {
		return models.ServingVariants{}, oauthError()
	}
	discoveryEndpoint, ok := presentation.endpoint(clientPresentationPersonalDiscovery)
	if !ok {
		return models.ServingVariants{}, oauthError()
	}
	request, err := newOwnedBodyRequest(ctx, http.MethodPost, discoveryEndpoint, body)
	if err != nil {
		return models.ServingVariants{}, oauthError()
	}
	completed := false
	defer func() {
		if !completed {
			_ = request.Body.Close()
		}
	}()
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("User-Agent", userAgent)
	setBearerAuthorization(request, accessToken)
	response, err := transport.personalClient.Do(request)
	completed = true
	if err != nil {
		closeResponseBody(response)
		return models.ServingVariants{}, safeTransportError(ctx, err)
	}
	if response != nil && (response.StatusCode == http.StatusForbidden || response.StatusCode == http.StatusNotFound) {
		transport.projects.invalidate(account.ID, projectEntry, nil)
	}
	responseBody, responseBytes, oversized, err := transport.boundedPersonalResponse(
		ctx,
		response,
		maxModelDiscoveryResponseBytes,
	)
	if err != nil {
		if oversized && response != nil &&
			response.StatusCode >= http.StatusOK &&
			response.StatusCode < http.StatusMultipleChoices {
			diagnostics := newPersonalDiscoveryDiagnostics(responseBytes)
			diagnostics.failureReason = PersonalDiscoveryFailureResponseOversize
			transport.observePersonalDiscoveryDiagnostics(diagnostics)
		}
		return models.ServingVariants{}, err
	}
	defer clear(responseBody)
	result, metaSnapshot, diagnostics, decodeErr := decodePersonalModelsWithMetaAndDiagnostics(responseBody)
	transport.observePersonalDiscoveryDiagnostics(diagnostics)
	if decodeErr == nil {
		transport.modelMeta.publish(
			account.ID, projectEntry, presentationKey, seq, metaSnapshot,
			&transport.projects, transport.clientPresentation,
		)
	}
	return result, decodeErr
}

// fetchPersonalQuota composes only the Personal Cloud Code quota flow.
func (transport *HTTPTransport) fetchPersonalQuota(
	ctx context.Context,
	account accounts.Account,
	accessToken []byte,
) (result []app.QuotaBucketRow, err error) {
	if transport == nil || transport.personalClient == nil || ctx == nil ||
		account.Validate() != nil || !validOAuthToken(accessToken) {
		return nil, oauthError()
	}
	presentation, ok := transport.clientPresentation.snapshot()
	if !ok {
		return nil, oauthError()
	}
	project, projectEntry, err := transport.projects.getError(
		ctx,
		account,
		transport.now,
		func() ([]byte, error) {
			return transport.loadPersonalProject(ctx, accessToken, presentation)
		},
	)
	if err != nil {
		return nil, err
	}
	defer clear(project)
	body := buildPersonalProjectJSONBody(project)
	defer clear(body)
	quotaEndpoint, ok := presentation.endpoint(clientPresentationPersonalQuota)
	if !ok {
		return nil, oauthError()
	}
	request, err := newOwnedBodyRequest(ctx, http.MethodPost, quotaEndpoint, body)
	if err != nil {
		return nil, oauthError()
	}
	completed := false
	defer func() {
		if !completed {
			_ = request.Body.Close()
		}
	}()
	request.Header.Set("Content-Type", "application/json")
	userAgent, ok := presentation.userAgent(clientPresentationPersonalQuota)
	if !ok {
		return nil, oauthError()
	}
	request.Header.Set("User-Agent", userAgent)
	setBearerAuthorization(request, accessToken)
	response, err := transport.personalClient.Do(request)
	completed = true
	if err != nil {
		closeResponseBody(response)
		return nil, safeTransportError(ctx, err)
	}
	if response != nil && (response.StatusCode == http.StatusForbidden || response.StatusCode == http.StatusNotFound) {
		transport.projects.invalidate(account.ID, projectEntry, nil)
	}
	responseBody, responseBytes, oversized, err := transport.boundedPersonalResponse(
		ctx,
		response,
		maxModelDiscoveryResponseBytes,
	)
	if err != nil {
		if oversized && response != nil &&
			response.StatusCode >= http.StatusOK &&
			response.StatusCode < http.StatusMultipleChoices {
			transport.observePersonalQuotaDiagnostics(
				newPersonalQuotaDiagnostics(responseBytes),
			)
		}
		return nil, err
	}
	defer clear(responseBody)
	result, diagnostics, decodeErr := decodePersonalQuotaWithDiagnostics(responseBody)
	transport.observePersonalQuotaDiagnostics(diagnostics)
	return result, decodeErr
}

func (transport *HTTPTransport) loadPersonalProject(
	ctx context.Context,
	accessToken []byte,
	presentation clientPresentationSnapshot,
) ([]byte, error) {
	if transport == nil || transport.personalClient == nil {
		return nil, oauthError()
	}
	body := []byte(`{"metadata":{"ideType":"ANTIGRAVITY"}}`)
	defer clear(body)
	userAgent, ok := presentation.userAgent(clientPresentationPersonalLoad)
	if !ok {
		return nil, oauthError()
	}
	loadEndpoint, ok := presentation.endpoint(clientPresentationPersonalLoad)
	if !ok {
		return nil, oauthError()
	}
	request, err := newOwnedBodyRequest(
		ctx, http.MethodPost, loadEndpoint, body,
	)
	if err != nil {
		return nil, oauthError()
	}
	completed := false
	defer func() {
		if !completed {
			_ = request.Body.Close()
		}
	}()
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("User-Agent", userAgent)
	setBearerAuthorization(request, accessToken)
	response, err := transport.personalClient.Do(request)
	completed = true
	if err != nil {
		closeResponseBody(response)
		return nil, safeTransportError(ctx, err)
	}
	responseBody, _, _, err := transport.boundedPersonalResponse(ctx, response, maxProviderResponseBytes)
	if err != nil {
		return nil, err
	}
	defer clear(responseBody)
	return decodePersonalProject(responseBody)
}

func closeResponseBody(response *http.Response) {
	if response != nil && response.Body != nil {
		_ = response.Body.Close()
	}
}

func setBearerAuthorization(request *http.Request, accessToken []byte) {
	header := make([]byte, 0, len(accessToken)+len("Bearer "))
	header = append(header, "Bearer "...)
	header = append(header, accessToken...)
	request.Header.Set("Authorization", string(header))
	clear(header)
}

type requestOwnedBody struct {
	mu     sync.Mutex
	value  []byte
	offset int
	closed bool
}

func newOwnedBodyRequest(
	ctx context.Context,
	method string,
	endpoint string,
	source []byte,
) (*http.Request, error) {
	return takeBodyRequest(ctx, method, endpoint, bytes.Clone(source))
}

func takeBodyRequest(ctx context.Context, method, endpoint string, value []byte) (*http.Request, error) {
	body := &requestOwnedBody{value: value}
	request, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		_ = body.Close()
		return nil, err
	}
	request.ContentLength = int64(len(value))
	return request, nil
}

func (body *requestOwnedBody) Read(target []byte) (int, error) {
	if body == nil {
		return 0, io.ErrClosedPipe
	}
	body.mu.Lock()
	defer body.mu.Unlock()
	if body.closed {
		return 0, io.ErrClosedPipe
	}
	if body.offset >= len(body.value) {
		return 0, io.EOF
	}
	read := copy(target, body.value[body.offset:])
	body.offset += read
	return read, nil
}

func (body *requestOwnedBody) Close() error {
	if body == nil {
		return nil
	}
	body.mu.Lock()
	defer body.mu.Unlock()
	if body.closed {
		return nil
	}
	clear(body.value)
	body.value = nil
	body.offset = 0
	body.closed = true
	return nil
}

func (transport *HTTPTransport) observePersonalDiscoveryDiagnostics(
	diagnostics PersonalDiscoveryDiagnostics,
) {
	if transport == nil || transport.personalDiscoveryDiagnostics == nil ||
		!diagnostics.Valid() {
		return
	}
	transport.personalDiscoveryDiagnostics.ObservePersonalDiscoveryDiagnostics(
		diagnostics,
	)
}

func (transport *HTTPTransport) observePersonalQuotaDiagnostics(
	diagnostics PersonalQuotaDiagnostics,
) {
	if transport == nil || transport.personalQuotaDiagnostics == nil ||
		!diagnostics.Valid() {
		return
	}
	transport.personalQuotaDiagnostics.ObservePersonalQuotaDiagnostics(
		diagnostics,
	)
}

// Only the OAuth token endpoint recognizes built-in client rejection responses.
func boundedCodeExchangeResponse(ctx context.Context, response *http.Response) ([]byte, error) {
	if response == nil || response.Body == nil ||
		(response.StatusCode != http.StatusBadRequest && response.StatusCode != http.StatusUnauthorized) {
		return boundedResponse(ctx, response)
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(response.Body, maxProviderResponseBytes+1))
	defer clear(body)
	if err != nil {
		return nil, safeTransportError(ctx, err)
	}
	if len(body) <= maxProviderResponseBytes && parseOAuthTokenError(body) == oauthTokenErrorClientUpdateRequired {
		failure, _ := app.NewProviderLifecycleError(app.ProviderLifecycleClientUpdateRequired)
		return nil, failure
	}
	return nil, oauthError()
}

func boundedResponse(ctx context.Context, response *http.Response) ([]byte, error) {
	body, _, _, err := boundedResponseWithLimit(
		ctx,
		response,
		maxProviderResponseBytes,
	)
	return body, err
}

func boundedResponseWithLimit(
	ctx context.Context,
	response *http.Response,
	limit int,
) ([]byte, int, bool, error) {
	return boundedResponseWithSignal(ctx, response, limit, nil, false)
}

func (transport *HTTPTransport) boundedPersonalResponse(ctx context.Context, response *http.Response, limit int) ([]byte, int, bool, error) {
	return boundedResponseWithSignal(ctx, response, limit, transport.compatibilityRejected, true)
}

func boundedResponseWithSignal(ctx context.Context, response *http.Response, limit int, notify func(), personal bool) ([]byte, int, bool, error) {
	if response == nil || response.Body == nil {
		return nil, 0, false, oauthError()
	}
	defer func() { _ = response.Body.Close() }()
	if limit <= 0 || limit > maxModelDiscoveryResponseBytes {
		return nil, 0, false, oauthError()
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, int64(limit)+1))
	responseBytes := len(body)
	if err != nil {
		clear(body)
		return nil, responseBytes, false, safeTransportError(ctx, err)
	}
	if len(body) > limit {
		clear(body)
		return nil, responseBytes, true, oauthError()
	}
	if personal {
		if fields, valid := decodeGoogleExecutionError(body); valid && fields.compatibilityUpdateRequired() {
			clear(body)
			if notify != nil {
				notify()
			}
			failure, _ := app.NewProviderLifecycleError(app.ProviderLifecycleCompatibilityUpdateRequired)
			return nil, responseBytes, false, failure
		}
	}
	if response.StatusCode < 200 || response.StatusCode > 299 {
		clear(body)
		if response.StatusCode == http.StatusTooManyRequests || response.StatusCode >= 500 {
			failure, _ := appLifecycleTransient()
			return nil, responseBytes, false, failure
		}
		return nil, responseBytes, false, oauthError()
	}
	return body, responseBytes, false, nil
}

func appendFormField(destination []byte, first bool, key string, value []byte) ([]byte, bool) {
	additional := len(key) + 1 + len(value)*3
	if !first {
		additional++
	}
	if additional < 0 || len(destination)+additional > maxProviderResponseBytes {
		return destination, false
	}
	if !first {
		destination = append(destination, '&')
	}
	destination = append(destination, key...)
	destination = append(destination, '=')
	const hexadecimal = "0123456789ABCDEF"
	for _, character := range value {
		switch {
		case character >= 'a' && character <= 'z',
			character >= 'A' && character <= 'Z',
			character >= '0' && character <= '9',
			character == '-', character == '_', character == '.', character == '~':
			destination = append(destination, character)
		case character == ' ':
			destination = append(destination, '+')
		default:
			destination = append(destination, '%', hexadecimal[character>>4], hexadecimal[character&0x0f])
		}
	}
	return destination, true
}

func parseTokenResponse(input []byte) (*OAuthToken, error) {
	parser := providerJSONParser{jsonByteParser: jsonByteParser{input: input}}
	var access, refresh, tokenType []byte
	defer func() {
		clear(access)
		clear(refresh)
		clear(tokenType)
	}()
	seen := uint8(0)
	err := parser.object(func(key []byte) bool {
		switch {
		case bytes.Equal(key, []byte("access_token")):
			if seen&1 != 0 {
				return false
			}
			seen |= 1
			access = parser.stringValue()
			return access != nil
		case bytes.Equal(key, []byte("refresh_token")):
			if seen&2 != 0 {
				return false
			}
			seen |= 2
			refresh = parser.stringValue()
			return refresh != nil
		case bytes.Equal(key, []byte("token_type")):
			if seen&4 != 0 {
				return false
			}
			seen |= 4
			tokenType = parser.stringValue()
			return tokenType != nil
		case bytes.Equal(key, []byte("expires_in")):
			if seen&8 != 0 {
				return false
			}
			seen |= 8
			return parser.positiveInteger()
		case bytes.Equal(key, []byte("scope")):
			if seen&16 != 0 {
				return false
			}
			seen |= 16
			value := parser.stringValue()
			clear(value)
			return value != nil
		case bytes.Equal(key, []byte("id_token")):
			if seen&32 != 0 {
				return false
			}
			seen |= 32
			value := parser.stringValue()
			clear(value)
			return value != nil
		default:
			return parser.skipValue(1)
		}
	})
	if err != nil || seen&7 != 7 || !bytes.Equal(tokenType, []byte("Bearer")) {
		return nil, oauthError()
	}
	return NewOAuthToken(access, refresh)
}

func parseUserInfoResponse(input []byte) (OAuthUserInfo, error) {
	parser := providerJSONParser{jsonByteParser: jsonByteParser{input: input}}
	var subject, email []byte
	defer func() {
		clear(subject)
		clear(email)
	}()
	seen := uint8(0)
	err := parser.object(func(key []byte) bool {
		switch {
		case bytes.Equal(key, []byte("sub")):
			if seen&1 != 0 {
				return false
			}
			seen |= 1
			subject = parser.stringValue()
			return subject != nil
		case bytes.Equal(key, []byte("email")):
			if seen&2 != 0 {
				return false
			}
			seen |= 2
			email = parser.stringValue()
			return email != nil
		case bytes.Equal(key, []byte("email_verified")):
			if seen&4 != 0 {
				return false
			}
			seen |= 4
			return parser.boolean(true)
		default:
			return parser.skipValue(1)
		}
	})
	if err != nil || seen&3 != 3 {
		return OAuthUserInfo{}, oauthError()
	}
	return NewOAuthUserInfo(string(subject), string(email))
}

type providerJSONParser struct{ jsonByteParser }

func (parser *providerJSONParser) object(consume func([]byte) bool) error {
	if len(parser.input) == 0 || len(parser.input) > maxProviderResponseBytes || consume == nil {
		return oauthError()
	}
	parser.skipWhitespace()
	if !parser.take('{') {
		return oauthError()
	}
	keys := make([][]byte, 0, 8)
	defer func() {
		for _, key := range keys {
			clear(key)
		}
	}()
	parser.skipWhitespace()
	if parser.take('}') {
		return oauthError()
	}
	for {
		if len(keys) >= maxProviderJSONFields {
			return oauthError()
		}
		key, ok := parser.parseString()
		if !ok || len(key) == 0 || duplicateBytes(keys, key) {
			clear(key)
			return oauthError()
		}
		keys = append(keys, key)
		parser.skipWhitespace()
		if !parser.take(':') {
			return oauthError()
		}
		parser.skipWhitespace()
		if !consume(key) {
			return oauthError()
		}
		parser.skipWhitespace()
		if parser.take('}') {
			break
		}
		if !parser.take(',') {
			return oauthError()
		}
		parser.skipWhitespace()
		if parser.peek('}') {
			return oauthError()
		}
	}
	parser.skipWhitespace()
	if parser.offset != len(parser.input) {
		return oauthError()
	}
	return nil
}

func (parser *providerJSONParser) stringValue() []byte {
	value, ok := parser.parseString()
	if !ok || len(value) == 0 {
		clear(value)
		return nil
	}
	return value
}

func (parser *providerJSONParser) positiveInteger() bool {
	start := parser.offset
	if start >= len(parser.input) || parser.input[start] < '1' || parser.input[start] > '9' {
		return false
	}
	parser.offset++
	for parser.offset < len(parser.input) && parser.input[parser.offset] >= '0' && parser.input[parser.offset] <= '9' {
		parser.offset++
	}
	return parser.offset > start
}

func (parser *providerJSONParser) boolean(expected bool) bool {
	literal := []byte("false")
	if expected {
		literal = []byte("true")
	}
	if parser.offset+len(literal) > len(parser.input) ||
		!bytes.Equal(parser.input[parser.offset:parser.offset+len(literal)], literal) {
		return false
	}
	parser.offset += len(literal)
	return true
}

func (parser *providerJSONParser) skipValue(depth int) bool {
	if depth > maxProviderJSONDepth || parser.offset >= len(parser.input) {
		return false
	}
	switch parser.input[parser.offset] {
	case '"':
		value, ok := parser.parseString()
		clear(value)
		return ok
	case '{':
		parser.offset++
		parser.skipWhitespace()
		if parser.take('}') {
			return true
		}
		count := 0
		for {
			count++
			if count > maxProviderJSONFields {
				return false
			}
			key, ok := parser.parseString()
			clear(key)
			if !ok {
				return false
			}
			parser.skipWhitespace()
			if !parser.take(':') {
				return false
			}
			parser.skipWhitespace()
			if !parser.skipValue(depth + 1) {
				return false
			}
			parser.skipWhitespace()
			if parser.take('}') {
				return true
			}
			if !parser.take(',') {
				return false
			}
			parser.skipWhitespace()
		}
	case '[':
		parser.offset++
		parser.skipWhitespace()
		if parser.take(']') {
			return true
		}
		count := 0
		for {
			count++
			if count > maxProviderJSONFields || !parser.skipValue(depth+1) {
				return false
			}
			parser.skipWhitespace()
			if parser.take(']') {
				return true
			}
			if !parser.take(',') {
				return false
			}
			parser.skipWhitespace()
		}
	case 't':
		return parser.literal([]byte("true"))
	case 'f':
		return parser.literal([]byte("false"))
	case 'n':
		return parser.literal([]byte("null"))
	default:
		return parser.number()
	}
}

func (parser *providerJSONParser) literal(value []byte) bool {
	if parser.offset+len(value) > len(parser.input) ||
		!bytes.Equal(parser.input[parser.offset:parser.offset+len(value)], value) {
		return false
	}
	parser.offset += len(value)
	return true
}

func (parser *providerJSONParser) number() bool {
	start := parser.offset
	if parser.peek('-') {
		parser.offset++
	}
	if parser.offset >= len(parser.input) {
		return false
	}
	if parser.peek('0') {
		parser.offset++
	} else if parser.input[parser.offset] >= '1' && parser.input[parser.offset] <= '9' {
		for parser.offset < len(parser.input) && parser.input[parser.offset] >= '0' && parser.input[parser.offset] <= '9' {
			parser.offset++
		}
	} else {
		return false
	}
	if parser.peek('.') {
		parser.offset++
		fractionStart := parser.offset
		for parser.offset < len(parser.input) && parser.input[parser.offset] >= '0' && parser.input[parser.offset] <= '9' {
			parser.offset++
		}
		if parser.offset == fractionStart {
			return false
		}
	}
	if parser.peek('e') || parser.peek('E') {
		parser.offset++
		if parser.peek('+') || parser.peek('-') {
			parser.offset++
		}
		exponentStart := parser.offset
		for parser.offset < len(parser.input) && parser.input[parser.offset] >= '0' && parser.input[parser.offset] <= '9' {
			parser.offset++
		}
		if parser.offset == exponentStart {
			return false
		}
	}
	return parser.offset > start
}

func duplicateBytes(values [][]byte, candidate []byte) bool {
	for _, value := range values {
		if bytes.Equal(value, candidate) {
			return true
		}
	}
	return false
}

func safeTransportError(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	failure, _ := appLifecycleTransient()
	return failure
}

func appLifecycleTransient() (app.ProviderLifecycleError, error) {
	return app.NewProviderLifecycleError(app.ProviderLifecycleTransient)
}

func (transport *HTTPTransport) CompatibilityDiagnostics() (uint64, string) {
	if transport == nil || transport.clientPresentation == nil {
		return 0, CompatibilityStateUnavailable
	}
	return transport.clientPresentation.diagnostics()
}
