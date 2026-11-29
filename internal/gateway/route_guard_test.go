package gateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
)

func wireHTTPRequest(t testing.TB, method, target, body string) *http.Request {
	t.Helper()
	req, err := http.ReadRequest(bufio.NewReader(strings.NewReader(
		method + " " + target + " HTTP/1.1\r\nHost: " + Address + "\r\n\r\n",
	)))
	if err != nil {
		t.Fatalf("ReadRequest(%q %q): %v", method, target, err)
	}
	if body != "" {
		req.Body = io.NopCloser(strings.NewReader(body))
		req.ContentLength = int64(len(body))
	}
	return req
}

type routeGuardFixture struct {
	server         *Server
	counting       *countingSuite
	modelListReads int
	modelSyncReads int
	platformKey    string
	genericKey     string
	managementKey  string
}

func newRouteGuardFixture(t testing.TB) *routeGuardFixture {
	t.Helper()
	const (
		platformKey = "SENTINEL_PLATFORM_KEY_123456789"
		genericKey  = "SENTINEL_GENERIC_KEY_1234567890"
	)
	management := bytes.Repeat([]byte("SENTINEL"), 4)
	managementWire := base64.RawURLEncoding.EncodeToString(management)
	verifier, err := app.NewGenericAPIKeyVerifierFromRaw([]byte(genericKey))
	if err != nil {
		t.Fatal(err)
	}
	provider := &dynamicCredentialProvider{slots: 1}
	provider.setGen(1, func() (GatewayCredentials, error) {
		return NewGatewayCredentials([][]byte{[]byte(platformKey)}, []app.GenericAPIKeyVerifier{verifier}, management)
	})
	fixture := &routeGuardFixture{
		counting:      &countingSuite{},
		platformKey:   platformKey,
		genericKey:    genericKey,
		managementKey: managementWire,
	}
	modelList := &modelListResolverFake{resolve: func(context.Context) (ModelListResult, error) {
		fixture.modelListReads++
		return ModelListResult{}, nil
	}}
	server, err := NewServer(
		provider,
		&fixture.counting.acc,
		&fixture.counting.act,
		&fixture.counting.hostModel,
		modelList,
		&fixture.counting.chat,
		net.Listen,
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := server.MarkReady(); err != nil {
		t.Fatal(err)
	}
	if err := server.SetPlatformModelSyncStatus(func(id string) (app.PlatformModelSyncStatus, app.PlatformSyncCodeAllowlist, bool) {
		fixture.modelSyncReads++
		return app.PlatformModelSyncStatus{Result: "not_attempted"}, app.PlatformSyncCodeAllowlist{}, id == "openclaw"
	}); err != nil {
		t.Fatal(err)
	}
	fixture.server = server
	return fixture
}

func authorizationRejectionCount(server *Server) uint64 {
	var total uint64
	for _, count := range server.gatewayObservations.snapshot() {
		if count.Kind == app.ExecutionObservationGatewayPreExecution &&
			count.Fact == app.ExecutionObservationGatewayRejected &&
			count.Stage == app.ExecutionObservationAuthorization {
			total += count.Count
		}
	}
	return total
}

func TestGatewayRouteGuardUnsupportedV1AndTraversalMatrix(t *testing.T) {
	type routeExpectation int
	const (
		expectUnsupportedV1 routeExpectation = iota
		expectModelSyncAlias400
		expectPlain404
		expectModelsGet200
		expectModelsMethodNotAllowed
		expectChatMethodNotAllowed
		expectHostForbidden403
	)

	cases := []struct {
		name   string
		method string
		target string
		want   routeExpectation
	}{
		{name: "v1 bare", method: http.MethodGet, target: "/v1", want: expectUnsupportedV1},
		{name: "v1 trailing slash", method: http.MethodGet, target: "/v1/", want: expectUnsupportedV1},
		{name: "double slash v1", method: http.MethodGet, target: "//v1", want: expectUnsupportedV1},
		{name: "double slash v1 responses", method: http.MethodGet, target: "//v1/responses", want: expectUnsupportedV1},
		{name: "non-v1 dot suffix", method: http.MethodGet, target: "/v1.", want: expectPlain404},
		{name: "non-v1 v10 models", method: http.MethodGet, target: "/v10/models", want: expectPlain404},
		{name: "canonical get models", method: http.MethodGet, target: modelsPath, want: expectModelsGet200},
		{name: "canonical post models", method: http.MethodPost, target: modelsPath, want: expectModelsMethodNotAllowed},
		{name: "canonical get chat completions", method: http.MethodGet, target: chatCompletionsPath, want: expectChatMethodNotAllowed},
		{name: "models trailing slash", method: http.MethodGet, target: "/v1/models/", want: expectUnsupportedV1},
		{name: "models encoded trailing slash", method: http.MethodGet, target: "/v1/models%2f", want: expectUnsupportedV1},
		{name: "encoded slash responses", method: http.MethodGet, target: "/v1%2fresponses", want: expectUnsupportedV1},
		{name: "encoded slash models", method: http.MethodGet, target: "/v1%2fmodels", want: expectUnsupportedV1},
		{name: "encoded slash chat completions", method: http.MethodPost, target: "/v1%2fchat%2fcompletions", want: expectUnsupportedV1},
		{name: "chat completions trailing slash", method: http.MethodGet, target: "/v1/chat/completions/", want: expectUnsupportedV1},
		{name: "v1 traversal to platform model sync", method: http.MethodGet, target: "/v1/../internal/v1/platform-model-sync/openclaw", want: expectModelSyncAlias400},
		{name: "v1 traversal to active account", method: http.MethodGet, target: "/v1/../internal/v1/active-account", want: expectUnsupportedV1},
		{name: "post v1 unknown", method: http.MethodPost, target: "/v1/unknown", want: expectUnsupportedV1},
		{name: "origin connect v1 unknown", method: http.MethodConnect, target: "/v1/unknown", want: expectUnsupportedV1},
		{name: "origin connect canonical models", method: http.MethodConnect, target: modelsPath, want: expectModelsMethodNotAllowed},
		{name: "origin connect non-v1 unknown", method: http.MethodConnect, target: "/unknown", want: expectPlain404},
		{name: "authority connect rejected by host guard", method: http.MethodConnect, target: Address, want: expectHostForbidden403},
		{name: "mixed encoded dot get v1", method: http.MethodGet, target: "/a%2fb/../%761/SENTINEL_PATH", want: expectUnsupportedV1},
		{name: "mixed encoded dot post v1", method: http.MethodPost, target: "/a%2fb/../%761/SENTINEL_PATH", want: expectUnsupportedV1},
		{name: "mixed encoded dot slash v1", method: http.MethodGet, target: "/a%2fb/../%761%2fSENTINEL_PATH", want: expectUnsupportedV1},
		{name: "mixed encoded dot leading slash v1", method: http.MethodGet, target: "/a%2fb/../%2fv1/SENTINEL_PATH", want: expectUnsupportedV1},
		{name: "mixed encoded dot platform model sync", method: http.MethodGet, target: "/a%2fb/../%69nternal/v1/platform-model-sync/openclaw", want: expectModelSyncAlias400},
		{name: "double encoded percent-76 stays non-v1", method: http.MethodGet, target: "/%25761/x", want: expectPlain404},
	}

	authModes := []struct {
		name     string
		tokenFn  func(*routeGuardFixture) string
		isClient bool
	}{
		{name: "anonymous", tokenFn: func(*routeGuardFixture) string { return "" }, isClient: false},
		{name: "invalid", tokenFn: func(*routeGuardFixture) string { return "wrong-key-1234567890" }, isClient: false},
		{name: "management", tokenFn: func(f *routeGuardFixture) string { return f.managementKey }, isClient: false},
		{name: "platform", tokenFn: func(f *routeGuardFixture) string { return f.platformKey }, isClient: true},
		{name: "generic", tokenFn: func(f *routeGuardFixture) string { return f.genericKey }, isClient: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, auth := range authModes {
				t.Run(auth.name, func(t *testing.T) {
					fixture := newRouteGuardFixture(t)
					body := ""
					if tc.method == http.MethodPost {
						body = `{"model":"unused"}`
					}
					req := wireHTTPRequest(t, tc.method, tc.target, body)
					if token := auth.tokenFn(fixture); token != "" {
						req.Header.Set("Authorization", "Bearer "+token)
					}
					rec := httptest.NewRecorder()
					fixture.server.httpServer.Handler.ServeHTTP(rec, req)

					if rec.Code == http.StatusMovedPermanently || rec.Code == http.StatusTemporaryRedirect ||
						rec.Header().Get("Location") != "" {
						t.Fatalf("unexpected redirect: status=%d location=%q body=%q", rec.Code, rec.Header().Get("Location"), rec.Body.String())
					}
					assertOpenAIErrorNoSentinel(t, rec, "SENTINEL_PATH")

					switch tc.want {
					case expectUnsupportedV1:
						if fixture.counting.total() != 0 || fixture.modelListReads != 0 || fixture.modelSyncReads != 0 {
							t.Fatalf("unsupported /v1 route reached downstream: suite=%d models=%d sync=%d",
								fixture.counting.total(), fixture.modelListReads, fixture.modelSyncReads)
						}
						if got := authorizationRejectionCount(fixture.server); got != 0 {
							t.Fatalf("gatewayPreExecutionAuthorization = %d, want 0", got)
						}
						if !auth.isClient {
							assertGatewayResponse(t, rec, http.StatusUnauthorized, testOpenAIErrorBody(codeGatewayUnauthorized))
							if got := rec.Header().Get("Cache-Control"); got != "" {
								t.Fatalf("401 Cache-Control = %q, want empty", got)
							}
						} else {
							assertGatewayResponse(t, rec, http.StatusNotFound, testOpenAIErrorBody(codeUnsupportedEndpoint))
							if got := rec.Header().Get("Cache-Control"); got != "no-store" {
								t.Fatalf("404 Cache-Control = %q, want no-store", got)
							}
							if bytes.Count(rec.Body.Bytes(), []byte{'\n'}) != 1 || !bytes.HasSuffix(rec.Body.Bytes(), []byte{'\n'}) {
								t.Fatalf("404 body does not have one terminal LF: %q", rec.Body.String())
							}
						}

					case expectModelSyncAlias400:
						if fixture.counting.total() != 0 || fixture.modelListReads != 0 || fixture.modelSyncReads != 0 {
							t.Fatalf("model-sync alias reached downstream: suite=%d models=%d sync=%d",
								fixture.counting.total(), fixture.modelListReads, fixture.modelSyncReads)
						}
						if got := authorizationRejectionCount(fixture.server); got != 0 {
							t.Fatalf("gatewayPreExecutionAuthorization = %d, want 0", got)
						}
						assertGatewayResponse(t, rec, http.StatusBadRequest, "{\"error\":\"gateway_invalid_request\"}\n")

					case expectPlain404:
						if fixture.counting.total() != 0 || fixture.modelListReads != 0 || fixture.modelSyncReads != 0 {
							t.Fatalf("non-v1 fallback reached downstream")
						}
						if rec.Code != http.StatusNotFound || rec.Body.String() != "404 page not found\n" {
							t.Fatalf("plain fallback = %d %q, want 404 plain", rec.Code, rec.Body.String())
						}

					case expectModelsGet200:
						if !auth.isClient {
							assertGatewayResponse(t, rec, http.StatusUnauthorized, testOpenAIErrorBody(codeGatewayUnauthorized))
							if got := rec.Header().Get("Cache-Control"); got != "" {
								t.Fatalf("401 Cache-Control = %q, want empty", got)
							}
						} else if rec.Code != http.StatusOK || fixture.modelListReads != 1 {
							t.Fatalf("GET /v1/models = %d reads=%d body=%q", rec.Code, fixture.modelListReads, rec.Body.String())
						}

					case expectModelsMethodNotAllowed:
						if !auth.isClient {
							assertGatewayResponse(t, rec, http.StatusUnauthorized, testOpenAIErrorBody(codeGatewayUnauthorized))
						} else {
							assertGatewayResponse(t, rec, http.StatusMethodNotAllowed, testOpenAIErrorBody(codeInvalidRequest))
							if got := rec.Header().Get("Allow"); got != http.MethodGet {
								t.Fatalf("Allow = %q, want GET", got)
							}
						}

					case expectChatMethodNotAllowed:
						if !auth.isClient {
							assertGatewayResponse(t, rec, http.StatusUnauthorized, testOpenAIErrorBody(codeGatewayUnauthorized))
							if got := authorizationRejectionCount(fixture.server); got != 1 {
								t.Fatalf("canonical chat completions auth rejection count = %d, want 1", got)
							}
						} else {
							assertGatewayResponse(t, rec, http.StatusMethodNotAllowed, testOpenAIErrorBody(codeInvalidRequest))
							if got := rec.Header().Get("Allow"); got != http.MethodPost {
								t.Fatalf("Allow = %q, want POST", got)
							}
						}

					case expectHostForbidden403:
						assertHostRejection(t, rec)
						if fixture.counting.total() != 0 || fixture.modelListReads != 0 || fixture.modelSyncReads != 0 {
							t.Fatalf("host rejection reached downstream")
						}
					}
				})
			}
		})
	}
}

func TestGatewayRouteGuardStatusStoppingRejectsNonCanonicalV1(t *testing.T) {
	fixture := newRouteGuardFixture(t)
	if err := fixture.server.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}

	rejectedWhileStopping := []struct {
		method string
		target string
	}{
		{http.MethodGet, "/v1/unknown"},
		{http.MethodPost, "/v1/unknown"},
		{http.MethodGet, "/v1"},
		{http.MethodGet, "/v1/"},
		{http.MethodGet, "//v1/models"},
		{http.MethodGet, "/v1%2fmodels"},
		{http.MethodPost, "/v1%2fchat%2fcompletions"},
		{http.MethodGet, "/a%2fb/../%761/x"},
	}
	for _, tc := range rejectedWhileStopping {
		for _, authorized := range []bool{false, true} {
			req := wireHTTPRequest(t, tc.method, tc.target, "")
			if authorized {
				req.Header.Set("Authorization", "Bearer "+fixture.platformKey)
			}
			rec := httptest.NewRecorder()
			fixture.server.httpServer.Handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusServiceUnavailable || rec.Body.Len() != 0 {
				t.Fatalf("%s %s authorized=%t during stopping = %d %q, want 503 empty body",
					tc.method, tc.target, authorized, rec.Code, rec.Body.String())
			}
		}
	}

	// Canonical routes still pass admit() so auth and structured runtime_unavailable preserve behavior.
	for _, tc := range []struct {
		method string
		target string
	}{
		{http.MethodGet, modelsPath},
		{http.MethodPost, chatCompletionsPath},
	} {
		unauthReq := wireHTTPRequest(t, tc.method, tc.target, "")
		unauthRec := httptest.NewRecorder()
		fixture.server.httpServer.Handler.ServeHTTP(unauthRec, unauthReq)
		assertGatewayResponse(t, unauthRec, http.StatusUnauthorized, testOpenAIErrorBody(codeGatewayUnauthorized))

		authReq := wireHTTPRequest(t, tc.method, tc.target, "")
		authReq.Header.Set("Authorization", "Bearer "+fixture.platformKey)
		authRec := httptest.NewRecorder()
		fixture.server.httpServer.Handler.ServeHTTP(authRec, authReq)
		assertGatewayResponse(t, authRec, http.StatusServiceUnavailable, testOpenAIErrorBody(codeRuntimeUnavailable))
	}
}

func TestGatewayUnsupportedEndpointAbortsUnreadBody(t *testing.T) {
	for _, target := range []string{"/v1/unknown", "/a%2fb/../%761/x"} {
		for _, authorized := range []bool{false, true} {
			fixture := newRouteGuardFixture(t)
			req := wireHTTPRequest(t, http.MethodPost, target, `{"payload":"unread"}`)
			if authorized {
				req.Header.Set("Authorization", "Bearer "+fixture.platformKey)
			}
			writer := &deadlineRecordingWriter{}
			fixture.server.httpServer.Handler.ServeHTTP(writer, req)

			wantStatus := http.StatusUnauthorized
			if authorized {
				wantStatus = http.StatusNotFound
			}
			if writer.status != wantStatus {
				t.Fatalf("target=%s authorized=%t status=%d, want %d", target, authorized, writer.status, wantStatus)
			}
			if len(writer.deadlines) == 0 || !writer.deadlines[0].Equal(time.Unix(1, 0)) {
				t.Fatalf("target=%s authorized=%t did not abort unread body: deadlines=%v", target, authorized, writer.deadlines)
			}
		}
	}
}

func TestGatewayUnsupportedEndpointPanicLogDoesNotReflectPath(t *testing.T) {
	const sentinel = "SENTINEL_UNSUPPORTED_ROUTE_PATH"
	for _, target := range []string{
		"/v1/" + sentinel,
		"/v1%2fmodels",
		"/a%2fb/../%761/" + sentinel,
	} {
		t.Run(target, func(t *testing.T) {
			var buf bytes.Buffer
			server, err := NewServer(
				&panickingGatewayCredentialProvider{value: errors.New("SENTINEL_PANIC_VALUE")},
				&foundationAccountAccessor{},
				&foundationAccountActivator{},
				&foundationHostModelResolver{},
				&foundationModelListResolver{},
				&foundationChatExecution{},
				func(string, string) (net.Listener, error) { return nil, errors.New("unused") },
			)
			if err != nil {
				t.Fatal(err)
			}
			if err := server.SetLogger(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn}))); err != nil {
				t.Fatal(err)
			}
			req := wireHTTPRequest(t, http.MethodGet, target, "")
			req.Header.Set("Authorization", "Bearer "+controlTestKey)
			rec := httptest.NewRecorder()
			server.httpServer.Handler.ServeHTTP(rec, req)

			assertGatewayResponse(t, rec, http.StatusBadGateway, testOpenAIErrorBody(codeAmbiguousTransport))
			assertOpenAIErrorNoSentinel(t, rec, sentinel)
			assertOpenAIErrorNoSentinel(t, rec, "SENTINEL_PANIC_VALUE")

			logOutput := buf.String()
			for _, want := range []string{
				"level=ERROR",
				"msg=http_handler_panic",
				"method=GET",
				"route=other",
				"response_committed=false",
				"error_code=ambiguous_transport",
			} {
				if !strings.Contains(logOutput, want) {
					t.Fatalf("panic log missing %q: %s", want, logOutput)
				}
			}
			if strings.Contains(logOutput, "SENTINEL") {
				t.Fatalf("panic log leaked sentinel: %s", logOutput)
			}
		})
	}
}

type routeOracleClass uint8

const (
	oracleClassOther routeOracleClass = iota
	oracleClassHostRejected
	oracleClassModelSyncPrefix
	oracleClassModelSyncAlias
	oracleClassCanonicalModels
	oracleClassCanonicalChat
	oracleClassUnsupportedV1
)

// independentRouteOracle classifies HTTP request targets without calling any
// production path-normalization or routing helper. It combines stdlib path
// operations with a shadow http.ServeMux carrying sentinel patterns.
type independentRouteOracle struct {
	shadowMux *http.ServeMux
}

func newIndependentRouteOracle() *independentRouteOracle {
	mux := http.NewServeMux()
	sentinel := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	mux.Handle("/v1/models", sentinel)
	mux.Handle("/v1/chat/completions", sentinel)
	mux.Handle("/v1/", sentinel)
	mux.Handle("/internal/v1/platform-model-sync/", sentinel)
	return &independentRouteOracle{shadowMux: mux}
}

func oracleCleanPath(p string) string {
	if p == "" {
		return "/"
	}
	if p[0] != '/' {
		p = "/" + p
	}
	cleaned := path.Clean(p)
	if strings.HasSuffix(p, "/") && cleaned != "/" {
		cleaned += "/"
	}
	return cleaned
}

func oracleDecodeSegmentsOnce(p string) string {
	if !strings.ContainsRune(p, '%') {
		return p
	}
	segs := strings.Split(p, "/")
	for i, seg := range segs {
		if !strings.ContainsRune(seg, '%') {
			continue
		}
		if decoded, err := url.PathUnescape(seg); err == nil {
			segs[i] = decoded
		}
	}
	return strings.Join(segs, "/")
}

func oracleMatchesV1(p string) bool {
	return p == "/v1" || strings.HasPrefix(p, "/v1/")
}

func oracleMatchesModelSync(p string) bool {
	return p == "/internal/v1/platform-model-sync" ||
		strings.HasPrefix(p, "/internal/v1/platform-model-sync/")
}

func (o *independentRouteOracle) shadowPatterns(req *http.Request) (string, string) {
	_, direct := o.shadowMux.Handler(req)
	probe := req.Clone(context.Background())
	probe.Method = http.MethodGet
	_, canonical := o.shadowMux.Handler(probe)
	return direct, canonical
}

func (o *independentRouteOracle) classify(req *http.Request) routeOracleClass {
	if req.URL.IsAbs() || req.URL.Host != "" {
		return oracleClassHostRejected
	}
	rawPath := req.URL.Path
	if strings.HasPrefix(rawPath, "/internal/v1/platform-model-sync/") {
		return oracleClassModelSyncPrefix
	}

	rawClean := oracleCleanPath(rawPath)
	escaped := req.URL.EscapedPath()
	escClean := oracleCleanPath(escaped)
	escDecoded := oracleDecodeSegmentsOnce(escClean)
	escDecodedClean := oracleCleanPath(escDecoded)

	directPat, canonicalPat := o.shadowPatterns(req)
	uncleanRaw := rawClean != rawPath
	uncleanEsc := escClean != escaped

	if (uncleanRaw && oracleMatchesModelSync(rawClean)) ||
		(uncleanEsc && (oracleMatchesModelSync(escClean) ||
			oracleMatchesModelSync(escDecoded) ||
			oracleMatchesModelSync(escDecodedClean) ||
			directPat == "/internal/v1/platform-model-sync/" ||
			canonicalPat == "/internal/v1/platform-model-sync/")) {
		return oracleClassModelSyncAlias
	}

	if req.URL.RawPath == "" && rawPath == "/v1/models" {
		return oracleClassCanonicalModels
	}
	if req.URL.RawPath == "" && rawPath == "/v1/chat/completions" {
		return oracleClassCanonicalChat
	}

	shadowV1 := directPat == "/v1/" || directPat == "/v1/models" || directPat == "/v1/chat/completions" ||
		canonicalPat == "/v1/" || canonicalPat == "/v1/models" || canonicalPat == "/v1/chat/completions"
	if shadowV1 ||
		oracleMatchesV1(rawPath) ||
		oracleMatchesV1(rawClean) ||
		oracleMatchesV1(escaped) ||
		oracleMatchesV1(escClean) ||
		oracleMatchesV1(escDecoded) ||
		oracleMatchesV1(escDecodedClean) {
		return oracleClassUnsupportedV1
	}
	return oracleClassOther
}

func (o *independentRouteOracle) isProtectedLocation(loc string) bool {
	locPath := loc
	if idx := strings.IndexByte(locPath, '?'); idx >= 0 {
		locPath = locPath[:idx]
	}
	cleaned := oracleCleanPath(locPath)
	decoded := oracleDecodeSegmentsOnce(cleaned)
	decodedClean := oracleCleanPath(decoded)
	for _, candidate := range []string{locPath, cleaned, decoded, decodedClean} {
		if oracleMatchesV1(candidate) || oracleMatchesModelSync(candidate) {
			return true
		}
	}
	if u, err := url.ParseRequestURI(locPath); err == nil {
		probe := &http.Request{Method: http.MethodGet, URL: u, Host: Address}
		_, pat := o.shadowMux.Handler(probe)
		if pat != "" {
			return true
		}
	}
	return false
}

func TestGatewayUnsupportedV1WireConnectionBehavior(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const platformKey = "SENTINEL_PLATFORM_KEY_123456789"
		management := bytes.Repeat([]byte("SENTINEL"), 4)
		var credentialReads atomic.Int64
		provider := &dynamicCredentialProvider{slots: 1}
		provider.setGen(1, func() (GatewayCredentials, error) {
			credentialReads.Add(1)
			return NewGatewayCredentials([][]byte{[]byte(platformKey)}, nil, management)
		})
		counting := &countingSuite{}
		var modelListReads, modelSyncReads atomic.Int64
		modelList := &modelListResolverFake{resolve: func(context.Context) (ModelListResult, error) {
			modelListReads.Add(1)
			return ModelListResult{}, nil
		}}
		server, err := NewServer(
			provider,
			&counting.acc,
			&counting.act,
			&counting.hostModel,
			modelList,
			&counting.chat,
			net.Listen,
		)
		if err != nil {
			t.Fatal(err)
		}
		if err := server.SetPlatformModelSyncStatus(func(string) (app.PlatformModelSyncStatus, app.PlatformSyncCodeAllowlist, bool) {
			modelSyncReads.Add(1)
			return app.PlatformModelSyncStatus{Result: "not_attempted"}, app.PlatformSyncCodeAllowlist{}, false
		}); err != nil {
			t.Fatal(err)
		}
		first, _ := startDualPipeServer(t, server)
		if err := server.MarkReady(); err != nil {
			t.Fatal(err)
		}

		// 1. Authorized HEAD /v1/unknown returns 404 JSON headers with zero wire body bytes.
		client, observed := first.connect(t)
		if _, err := fmt.Fprintf(
			client,
			"HEAD /v1/unknown HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\nConnection: close\r\n\r\n",
			Address,
			platformKey,
		); err != nil {
			t.Fatal(err)
		}
		rawWire, err := io.ReadAll(client)
		if err != nil {
			t.Fatal(err)
		}
		_ = client.Close()
		<-observed.closed
		sepIdx := bytes.Index(rawWire, []byte("\r\n\r\n"))
		if sepIdx < 0 {
			t.Fatalf("HEAD response missing header terminator: %q", rawWire)
		}
		if trailing := rawWire[sepIdx+4:]; len(trailing) != 0 {
			t.Fatalf("HEAD /v1/unknown emitted %d body bytes: %q", len(trailing), trailing)
		}
		headResp, err := http.ReadResponse(bufio.NewReader(bytes.NewReader(rawWire)), &http.Request{Method: http.MethodHead})
		if err != nil {
			t.Fatal(err)
		}
		headBody, err := io.ReadAll(headResp.Body)
		_ = headResp.Body.Close()
		if err != nil || len(headBody) != 0 ||
			headResp.StatusCode != http.StatusNotFound ||
			headResp.Header.Get("Content-Type") != "application/json" ||
			headResp.Header.Get("Cache-Control") != "no-store" ||
			headResp.Header.Get("Location") != "" {
			t.Fatalf("HEAD /v1/unknown = %d headers=%v body=%q err=%v",
				headResp.StatusCode, headResp.Header, headBody, err)
		}

		// 2. Partial unread POST /v1/unknown body does not block server drain for 401 or 404.
		for _, authorized := range []bool{false, true} {
			postClient, postObserved := first.connect(t)
			var reqBuf strings.Builder
			reqBuf.WriteString("POST /v1/unknown HTTP/1.1\r\nHost: ")
			reqBuf.WriteString(Address)
			reqBuf.WriteString("\r\nContent-Length: 65536\r\n")
			if authorized {
				reqBuf.WriteString("Authorization: Bearer ")
				reqBuf.WriteString(platformKey)
				reqBuf.WriteString("\r\n")
			}
			reqBuf.WriteString("\r\npartial")
			if _, err := io.WriteString(postClient, reqBuf.String()); err != nil {
				t.Fatal(err)
			}
			postResp, err := http.ReadResponse(bufio.NewReader(postClient), nil)
			if err != nil {
				t.Fatalf("authorized=%t ReadResponse: %v", authorized, err)
			}
			postBody, err := io.ReadAll(postResp.Body)
			_ = postResp.Body.Close()
			if err != nil {
				t.Fatalf("authorized=%t ReadAll: %v", authorized, err)
			}
			<-postObserved.closed
			_ = postClient.Close()

			if !authorized {
				if postResp.StatusCode != http.StatusUnauthorized ||
					string(postBody) != testOpenAIErrorBody(codeGatewayUnauthorized) ||
					postResp.Header.Get("Content-Type") != "application/json" ||
					postResp.Header.Get("Cache-Control") != "" {
					t.Fatalf("unauth partial POST = %d headers=%v body=%q", postResp.StatusCode, postResp.Header, postBody)
				}
			} else {
				if postResp.StatusCode != http.StatusNotFound ||
					string(postBody) != testOpenAIErrorBody(codeUnsupportedEndpoint) ||
					postResp.Header.Get("Content-Type") != "application/json" ||
					postResp.Header.Get("Cache-Control") != "no-store" {
					t.Fatalf("auth partial POST = %d headers=%v body=%q", postResp.StatusCode, postResp.Header, postBody)
				}
			}
		}

		// 3. Malformed percent-escape is rejected with fixed 400 before handler/auth.
		credBefore := credentialReads.Load()
		badClient, badObserved := first.connect(t)
		const badEscapeSentinel = "SENTINEL_BAD_ESCAPE"
		if _, err := fmt.Fprintf(
			badClient,
			"GET /v1/%%zz/%s HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\n\r\n",
			badEscapeSentinel,
			Address,
			platformKey,
		); err != nil {
			t.Fatal(err)
		}
		badResp, err := http.ReadResponse(bufio.NewReader(badClient), nil)
		if err != nil {
			t.Fatal(err)
		}
		badBody, err := io.ReadAll(badResp.Body)
		_ = badResp.Body.Close()
		_ = badClient.Close()
		<-badObserved.closed
		if err != nil || badResp.StatusCode != http.StatusBadRequest ||
			badResp.Header.Get("Location") != "" ||
			bytes.Contains(badBody, []byte(badEscapeSentinel)) {
			t.Fatalf("malformed escape = %d headers=%v body=%q err=%v", badResp.StatusCode, badResp.Header, badBody, err)
		}
		if credentialReads.Load() != credBefore || counting.total() != 0 ||
			modelListReads.Load() != 0 || modelSyncReads.Load() != 0 {
			t.Fatalf("malformed escape reached handler/downstream: creds=%d suite=%d models=%d sync=%d",
				credentialReads.Load()-credBefore, counting.total(), modelListReads.Load(), modelSyncReads.Load())
		}

		if err := server.Shutdown(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := server.Wait(); err != nil {
			t.Fatal(err)
		}
	})
}

func FuzzGatewayRoute(f *testing.F) {
	seeds := []struct {
		method string
		target string
	}{
		{http.MethodGet, "/v1"},
		{http.MethodGet, "/v1/"},
		{http.MethodGet, "//v1"},
		{http.MethodGet, "//v1/responses"},
		{http.MethodGet, "/v1."},
		{http.MethodGet, "/v10/models"},
		{http.MethodGet, "/v1/models"},
		{http.MethodPost, "/v1/models"},
		{http.MethodGet, "/v1/models/"},
		{http.MethodGet, "/v1/models%2f"},
		{http.MethodGet, "/v1%2fmodels"},
		{http.MethodGet, "/v1%2fresponses"},
		{http.MethodPost, "/v1%2fchat%2fcompletions"},
		{http.MethodGet, "/v1/chat/completions/"},
		{http.MethodPost, "/v1/unknown"},
		{http.MethodHead, "/v1/unknown"},
		{http.MethodGet, "/%761/x"},
		{http.MethodGet, "/%25761/x"},
		{http.MethodGet, "/a%2fb/../%761/x"},
		{http.MethodPost, "/a%2fb/../%761/x"},
		{http.MethodConnect, "/a%2fb/../%761/x"},
		{http.MethodGet, "/a%2fb/../%761%2fx"},
		{http.MethodGet, "/a%2fb/../%2fv1/x"},
		{http.MethodGet, "/a/%2e%2e/v1/x"},
		{http.MethodGet, "/v1/../internal/v1/platform-model-sync/openclaw"},
		{http.MethodGet, "/v1/../internal/v1/active-account"},
		{http.MethodGet, "/a%2fb/../%69nternal/v1/platform-model-sync/openclaw"},
		{http.MethodConnect, "/a%2fb/../%69nternal/v1/platform-model-sync/openclaw"},
		{http.MethodGet, "//internal/v1/platform-model-sync/"},
		{http.MethodConnect, "/v1/unknown"},
		{http.MethodConnect, "/v1/models"},
		{http.MethodConnect, Address},
		{http.MethodGet, "/unknown"},
		{http.MethodGet, "/healthz"},
	}
	for _, seed := range seeds {
		f.Add(seed.method, seed.target)
	}

	const sentinel = "SENTINEL_FUZZ_ROUTE_SECRET"
	fixture := newRouteGuardFixture(f)
	oracle := newIndependentRouteOracle()

	f.Fuzz(func(t *testing.T, method, target string) {
		if method == "" || target == "" || strings.ContainsAny(method+target, "\r\n \t") {
			return
		}
		parseReq := func(rawTarget string) *http.Request {
			req, err := http.ReadRequest(bufio.NewReader(strings.NewReader(
				method + " " + rawTarget + " HTTP/1.1\r\nHost: " + Address + "\r\n\r\n",
			)))
			if err != nil {
				return nil
			}
			return req
		}

		if parseReq(target) == nil {
			return
		}

		for _, authorized := range []bool{false, true} {
			req := parseReq(target)
			if req == nil {
				return
			}
			if authorized {
				req.Header.Set("Authorization", "Bearer "+fixture.platformKey)
			}

			beforeAuthRejects := authorizationRejectionCount(fixture.server)
			beforeSuite := fixture.counting.total()
			beforeModels := fixture.modelListReads
			beforeSync := fixture.modelSyncReads

			rec := httptest.NewRecorder()
			fixture.server.httpServer.Handler.ServeHTTP(rec, req)

			afterAuthRejects := authorizationRejectionCount(fixture.server)
			authDelta := afterAuthRejects - beforeAuthRejects
			class := oracle.classify(req)

			if class == oracleClassHostRejected {
				assertHostRejection(t, rec)
				if authDelta != 0 {
					t.Fatalf("host rejection incremented auth rejection counter")
				}
				continue
			}

			if class != oracleClassCanonicalChat && authDelta != 0 {
				t.Fatalf("non-canonical chat target %q incremented gatewayPreExecutionAuthorization", target)
			}
			if class == oracleClassCanonicalChat && !authorized && authDelta != 1 {
				t.Fatalf("canonical unauth chat target %q authDelta=%d, want 1", target, authDelta)
			}

			if loc := rec.Header().Get("Location"); loc != "" ||
				rec.Code == http.StatusMovedPermanently || rec.Code == http.StatusTemporaryRedirect {
				if oracle.isProtectedLocation(loc) {
					t.Fatalf("ServeMux redirected %q %q to protected target %q (HTTP %d)", method, target, loc, rec.Code)
				}
			}

			switch class {
			case oracleClassModelSyncPrefix:
				if rec.Code == http.StatusMovedPermanently || rec.Code == http.StatusTemporaryRedirect ||
					rec.Header().Get("Location") != "" {
					t.Fatalf("model-sync prefix redirected %q", target)
				}

			case oracleClassModelSyncAlias:
				assertGatewayResponse(t, rec, http.StatusBadRequest, "{\"error\":\"gateway_invalid_request\"}\n")
				if rec.Header().Get("Location") != "" ||
					fixture.counting.total() != beforeSuite ||
					fixture.modelListReads != beforeModels ||
					fixture.modelSyncReads != beforeSync {
					t.Fatalf("model-sync alias leaked redirect or downstream call for %q", target)
				}

			case oracleClassUnsupportedV1:
				if rec.Header().Get("Location") != "" ||
					fixture.counting.total() != beforeSuite ||
					fixture.modelListReads != beforeModels ||
					fixture.modelSyncReads != beforeSync {
					t.Fatalf("unsupported /v1 route %q leaked redirect or downstream call", target)
				}
				if !authorized {
					assertGatewayResponse(t, rec, http.StatusUnauthorized, testOpenAIErrorBody(codeGatewayUnauthorized))
					if got := rec.Header().Get("Cache-Control"); got != "" {
						t.Fatalf("401 Cache-Control = %q for %q", got, target)
					}
				} else {
					assertGatewayResponse(t, rec, http.StatusNotFound, testOpenAIErrorBody(codeUnsupportedEndpoint))
					if got := rec.Header().Get("Cache-Control"); got != "no-store" {
						t.Fatalf("404 Cache-Control = %q for %q", got, target)
					}
				}
				if strings.Contains(target, sentinel) {
					assertOpenAIErrorNoSentinel(t, rec, sentinel)
				}
			}
		}

		// Verify sentinel path reflection is zero for /v1 and model-sync targets using the independent oracle.
		if !strings.ContainsAny(target, "?#") {
			sentinelTarget := target + "/" + sentinel
			if sReq := parseReq(sentinelTarget); sReq != nil {
				switch oracle.classify(sReq) {
				case oracleClassModelSyncPrefix, oracleClassModelSyncAlias, oracleClassUnsupportedV1:
					sReq.Header.Set("Authorization", "Bearer "+fixture.platformKey)
					sRec := httptest.NewRecorder()
					fixture.server.httpServer.Handler.ServeHTTP(sRec, sReq)
					assertOpenAIErrorNoSentinel(t, sRec, sentinel)
					if sRec.Code == http.StatusMovedPermanently || sRec.Code == http.StatusTemporaryRedirect ||
						sRec.Header().Get("Location") != "" {
						t.Fatalf("sentinel target %q triggered redirect %d %q", sentinelTarget, sRec.Code, sRec.Header().Get("Location"))
					}
				}
			}
		}
	})
}
