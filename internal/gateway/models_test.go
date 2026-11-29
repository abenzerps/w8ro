package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/core/models"
	corerouter "github.com/abenzerps/w8ro/internal/core/router"
)

const modelsTestCreated int64 = 1_700_000_000

const textArchitectureFixture = `"architecture":{"input_modalities":["text"],"output_modalities":["text"]}`

const hermesV019ModelsFixture = `{"object":"list","data":[` +
	`{"id":"alpha-primary","object":"model","created":1700000000,` +
	`"owned_by":"w8ro","permission":[],"root":"alpha-primary","parent":null,` + textArchitectureFixture + `},` +
	`{"id":"zeta-primary","object":"model","created":1700000000,` +
	`"owned_by":"w8ro","permission":[],"root":"zeta-primary","parent":null,` + textArchitectureFixture + `},` +
	`{"id":"zeta-alias-a","object":"model","created":1700000000,` +
	`"owned_by":"w8ro","permission":[],"root":"zeta-primary","parent":"zeta-primary",` + textArchitectureFixture + `},` +
	`{"id":"zeta-alias-b","object":"model","created":1700000000,` +
	`"owned_by":"w8ro","permission":[],"root":"zeta-primary","parent":"zeta-primary",` + textArchitectureFixture + `}]}` + "\n"

type modelListResolverFake struct {
	mu               sync.Mutex
	listings         []HostModelListing
	refreshRequired  bool
	identityConflict bool
	err              error
	calls            int
	resolve          func(context.Context) (ModelListResult, error)
}

func (resolver *modelListResolverFake) ListHostModels(
	ctx context.Context,
) (ModelListResult, error) {
	resolver.mu.Lock()
	resolver.calls++
	run := resolver.resolve
	listings := cloneHostModelListings(resolver.listings)
	refreshRequired := resolver.refreshRequired
	identityConflict := resolver.identityConflict
	err := resolver.err
	resolver.mu.Unlock()
	if run != nil {
		return run(ctx)
	}
	return ModelListResult{
		Listings:                     listings,
		ModelCatalogRefreshRequired:  refreshRequired,
		ModelCatalogIdentityConflict: identityConflict,
	}, err
}

func (resolver *modelListResolverFake) callCount() int {
	resolver.mu.Lock()
	defer resolver.mu.Unlock()
	return resolver.calls
}

func TestModelsResponseMatchesHermesV019Shape(t *testing.T) {
	primaryA := parseHostModel(t, "alpha-primary")
	primaryZ := parseHostModel(t, "zeta-primary")
	aliasA := parseHostModel(t, "zeta-alias-a")
	aliasB := parseHostModel(t, "zeta-alias-b")
	resolver := &modelListResolverFake{listings: []HostModelListing{
		{Primary: primaryZ, Aliases: []models.HostModelID{aliasB, aliasA}},
		{Primary: primaryA},
	}}
	server := modelsTestServer(t, resolver, StatusReady)

	response := serveModels(server, http.MethodGet, modelsPath, nil, true)
	assertGatewayResponse(t, response, http.StatusOK, hermesV019ModelsFixture)
	if response.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("Content-Type = %q", response.Header().Get("Content-Type"))
	}
	if resolver.callCount() != 1 {
		t.Fatalf("resolver calls = %d", resolver.callCount())
	}
	assertHermesModelsFixtureShape(t, response.Body.Bytes())
}

func TestModelsResponseHasNoCatalogOmissionExtension(t *testing.T) {
	resolver := &modelListResolverFake{listings: []HostModelListing{{
		Primary: parseHostModel(t, "surviving-model"),
	}}}
	server := modelsTestServer(t, resolver, StatusReady)
	response := serveModels(server, http.MethodGet, modelsPath, nil, true)
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %q", response.Code, response.Body.String())
	}
	if strings.Contains(response.Body.String(), "omitted") ||
		strings.Contains(response.Body.String(), "catalog_variants") {
		t.Fatalf("non-standard omission metadata leaked: %q", response.Body.String())
	}
	assertHermesModelsFixtureShape(t, response.Body.Bytes())
}

func TestModelsResponseContextLengthContract(t *testing.T) {
	minimum, err := models.NewTokenLimit(1)
	if err != nil {
		t.Fatal(err)
	}
	maximum, err := models.NewTokenLimit(^uint64(0))
	if err != nil {
		t.Fatal(err)
	}
	limit, err := models.NewTokenLimit(131072)
	if err != nil {
		t.Fatal(err)
	}
	outputOnly, err := models.NewTokenLimit(32768)
	if err != nil {
		t.Fatal(err)
	}
	outputLimit, err := models.NewTokenLimit(262144)
	if err != nil {
		t.Fatal(err)
	}
	resolver := &modelListResolverFake{
		listings: []HostModelListing{
			{Primary: parseHostModel(t, "zeta-primary"), Aliases: []models.HostModelID{parseHostModel(t, "zeta-alias-b"), parseHostModel(t, "zeta-alias-a")}, ContextTokenLimit: limit, OutputTokenLimit: outputLimit, ImageInput: true},
			{Primary: parseHostModel(t, "gamma-primary"), ContextTokenLimit: maximum, OutputTokenLimit: maximum},
			{Primary: parseHostModel(t, "delta-primary"), Aliases: []models.HostModelID{parseHostModel(t, "delta-alias")}, OutputTokenLimit: outputOnly},
			{Primary: parseHostModel(t, "beta-primary"), ContextTokenLimit: minimum},
			{Primary: parseHostModel(t, "alpha-primary"), Aliases: []models.HostModelID{parseHostModel(t, "alpha-alias")}},
		},
		refreshRequired:  true,
		identityConflict: true,
	}
	server := modelsTestServer(t, resolver, StatusReady)
	response := serveModels(server, http.MethodGet, modelsPath, nil, true)
	want, err := os.ReadFile("testdata/models_response.golden")
	if err != nil {
		t.Fatal(err)
	}
	assertGatewayResponse(t, response, http.StatusOK, string(want))
	assertHermesModelsFixtureShape(t, response.Body.Bytes())
	if resolver.callCount() != 1 || response.Header().Get(modelCatalogRefreshHeader) != "true" ||
		response.Header().Get(modelCatalogIdentityConflictHeader) != "true" {
		t.Fatalf("resolver calls/headers = %d/%v", resolver.callCount(), response.Header())
	}
	// Encoding and sorting must leave the resolver's aliases and limits intact.
	if resolver.listings[0].Aliases[0].String() != "zeta-alias-b" ||
		resolver.listings[0].ContextTokenLimit != limit ||
		resolver.listings[0].OutputTokenLimit != outputLimit {
		t.Fatal("response construction mutated resolver-owned listing")
	}
}

func TestModelsResponseCarriesSanitizedRefreshRequiredHeader(t *testing.T) {
	const excludedIdentity = "SENTINEL-provider-account-model-private-path"
	resolver := &modelListResolverFake{
		listings: []HostModelListing{{
			Primary: parseHostModel(t, "healthy-model"),
		}},
		refreshRequired: true,
	}
	server := modelsTestServer(t, resolver, StatusReady)
	response := serveModels(server, http.MethodGet, modelsPath, nil, true)
	if response.Code != http.StatusOK ||
		response.Header().Get(modelCatalogRefreshHeader) != "true" ||
		strings.Contains(response.Body.String(), "refresh") ||
		strings.Contains(response.Body.String(), excludedIdentity) {
		t.Fatalf(
			"refresh response = status:%d header:%q body:%q",
			response.Code,
			response.Header().Get(modelCatalogRefreshHeader),
			response.Body.String(),
		)
	}
	assertHermesModelsFixtureShape(t, response.Body.Bytes())

	resolver.refreshRequired = false
	response = serveModels(server, http.MethodGet, modelsPath, nil, true)
	if response.Code != http.StatusOK ||
		response.Header().Get(modelCatalogRefreshHeader) != "" {
		t.Fatalf("absent refresh header = %#v", response.Header())
	}
}

func TestModelsResponseCarriesSanitizedIdentityConflictHeader(t *testing.T) {
	const excludedIdentity = "SENTINEL-provider-account-model-private-path"
	resolver := &modelListResolverFake{
		listings: []HostModelListing{{
			Primary: parseHostModel(t, "healthy-model"),
		}},
		identityConflict: true,
	}
	server := modelsTestServer(t, resolver, StatusReady)
	response := serveModels(server, http.MethodGet, modelsPath, nil, true)
	if response.Code != http.StatusOK ||
		response.Header().Get(modelCatalogIdentityConflictHeader) != "true" ||
		response.Header().Get(modelCatalogRefreshHeader) != "" ||
		strings.Contains(response.Body.String(), "identity") ||
		strings.Contains(response.Body.String(), "conflict") ||
		strings.Contains(response.Body.String(), "catalog_variants_omitted") ||
		strings.Contains(response.Body.String(), excludedIdentity) {
		t.Fatalf(
			"identity conflict response = status:%d headers:%#v body:%q",
			response.Code,
			response.Header(),
			response.Body.String(),
		)
	}
	assertHermesModelsFixtureShape(t, response.Body.Bytes())

	resolver.identityConflict = false
	response = serveModels(server, http.MethodGet, modelsPath, nil, true)
	if response.Code != http.StatusOK ||
		response.Header().Get(modelCatalogIdentityConflictHeader) != "" {
		t.Fatalf("absent identity conflict header = %#v", response.Header())
	}
}

func TestModelsResponseUsesHostPresentationOrder(t *testing.T) {
	want := []string{
		"claude-opus-4-6-thinking",
		"claude-sonnet-4-6",
		"gemini-3.1-pro-low",
		"gemini-3.1-pro-high",
		"gemini-3.5-flash-low",
		"gemini-3.5-flash-medium",
		"gemini-3.5-flash-high",
		"gemini-3.6-flash-low",
		"gemini-3.6-flash-medium",
		"gemini-3.6-flash-high",
		"gemini-3.7-flash-low",
		"gemini-3.7-flash-medium",
		"gemini-3.7-flash-high",
		"gpt-oss-120b-medium",
	}
	listings := make([]HostModelListing, 0, len(want))
	for index := len(want) - 1; index >= 0; index-- {
		listings = append(listings, HostModelListing{
			Primary: parseHostModel(t, want[index]),
		})
	}
	resolver := &modelListResolverFake{listings: listings}
	server := modelsTestServer(t, resolver, StatusReady)
	response := serveModels(server, http.MethodGet, modelsPath, nil, true)
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %q", response.Code, response.Body.String())
	}
	var decoded modelsResponse
	if err := json.Unmarshal(response.Body.Bytes(), &decoded); err != nil {
		t.Fatal(err)
	}
	got := make([]string, len(decoded.Data))
	for index, entry := range decoded.Data {
		got[index] = entry.ID
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("encoded model order = %#v, want %#v", got, want)
	}
}

func TestModelsAuthShortCircuitsResolver(t *testing.T) {
	tests := []struct {
		name    string
		headers []string
	}{
		{name: "missing"},
		{name: "wrong", headers: []string{"Bearer SENTINEL_WRONG_MODELS_KEY"}},
		{
			name: "duplicate",
			headers: []string{
				"Bearer " + controlTestKey,
				"Bearer " + controlTestKey,
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			resolver := &modelListResolverFake{listings: []HostModelListing{{
				Primary: parseHostModel(t, "never-resolved"),
			}}}
			server := modelsTestServer(t, resolver, StatusReady)
			request := gatewayHTTPRequest(http.MethodGet, "http://"+Address+modelsPath, nil)
			for _, header := range test.headers {
				request.Header.Add("Authorization", header)
			}
			response := httptest.NewRecorder()
			server.httpServer.Handler.ServeHTTP(response, request)
			assertGatewayResponse(
				t,
				response,
				http.StatusUnauthorized,
				testOpenAIErrorBody(codeGatewayUnauthorized),
			)
			if resolver.callCount() != 0 {
				t.Fatalf("resolver calls = %d", resolver.callCount())
			}
			assertModelsNoLeak(t, response.Body.String())
		})
	}
}

func TestModelsExactMethodQueryAndBodyMatrix(t *testing.T) {
	tests := []struct {
		name     string
		method   string
		target   string
		body     *trackingBody
		status   int
		response string
		allow    string
	}{
		{
			name: "wrong method", method: http.MethodPost, target: modelsPath,
			status:   http.StatusMethodNotAllowed,
			response: testOpenAIErrorBody(codeInvalidRequest),
			allow:    http.MethodGet,
		},
		{
			name: "query", method: http.MethodGet, target: modelsPath + "?limit=1",
			status:   http.StatusBadRequest,
			response: testOpenAIErrorBody(codeInvalidRequest),
		},
		{
			name: "body", method: http.MethodGet, target: modelsPath,
			body:     &trackingBody{reader: strings.NewReader(`{"limit":1}`)},
			status:   http.StatusBadRequest,
			response: testOpenAIErrorBody(codeInvalidRequest),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			resolver := &modelListResolverFake{}
			server := modelsTestServer(t, resolver, StatusReady)
			request := gatewayHTTPRequest(test.method, "http://"+Address+test.target, nil)
			if test.body != nil {
				request.Body = test.body
				request.ContentLength = int64(len(`{"limit":1}`))
			}
			request.Header.Set("Authorization", "Bearer "+controlTestKey)
			response := httptest.NewRecorder()
			server.httpServer.Handler.ServeHTTP(response, request)
			assertGatewayResponse(t, response, test.status, test.response)
			if response.Header().Get("Allow") != test.allow {
				t.Fatalf("Allow = %q, want %q", response.Header().Get("Allow"), test.allow)
			}
			if resolver.callCount() != 0 {
				t.Fatalf("resolver calls = %d", resolver.callCount())
			}
			if test.body != nil && !test.body.closed {
				t.Fatal("request body was not closed")
			}
		})
	}
}

type blockingBody struct {
	readCalled bool
	closed     bool
}

func (b *blockingBody) Read([]byte) (int, error) {
	b.readCalled = true
	return 0, io.EOF
}

func (b *blockingBody) Close() error {
	b.closed = true
	return nil
}

func TestModelsRejectsUnknownLengthAndChunkedWithoutBlockingRead(t *testing.T) {
	tests := []struct {
		name             string
		contentLength    int64
		transferEncoding []string
	}{
		{name: "unknown_content_length", contentLength: -1},
		{name: "chunked_transfer_encoding", contentLength: 0, transferEncoding: []string{"chunked"}},
		{name: "chunked_with_unknown_length", contentLength: -1, transferEncoding: []string{"chunked"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resolver := &modelListResolverFake{}
			server := modelsTestServer(t, resolver, StatusReady)
			body := &blockingBody{}
			request := gatewayHTTPRequest(http.MethodGet, "http://"+Address+modelsPath, nil)
			request.Body = body
			request.ContentLength = tc.contentLength
			request.TransferEncoding = tc.transferEncoding
			request.Header.Set("Authorization", "Bearer "+controlTestKey)

			response := httptest.NewRecorder()
			server.httpServer.Handler.ServeHTTP(response, request)
			assertGatewayResponse(t, response, http.StatusBadRequest, testOpenAIErrorBody(codeInvalidRequest))
			if body.readCalled {
				t.Fatal("validModelsRequest attempted a blocking Read on non-zero/chunked body")
			}
			if !body.closed {
				t.Fatal("request body was not closed")
			}
			if resolver.callCount() != 0 {
				t.Fatalf("resolver calls = %d, want 0", resolver.callCount())
			}
		})
	}
}

func TestModelsLifecycleGating(t *testing.T) {
	tests := []struct {
		status        Status
		responseCode  int
		resolverCalls int
	}{
		{StatusStarting, http.StatusServiceUnavailable, 0},
		{StatusStopping, http.StatusServiceUnavailable, 0},
		{StatusReady, http.StatusOK, 1},
		{StatusDegraded, http.StatusOK, 1},
	}
	for _, test := range tests {
		t.Run(string(test.status), func(t *testing.T) {
			resolver := &modelListResolverFake{listings: []HostModelListing{{
				Primary: parseHostModel(t, "lifecycle-model"),
			}}}
			server := modelsTestServer(t, resolver, test.status)
			response := serveModels(server, http.MethodGet, modelsPath, nil, true)
			if response.Code != test.responseCode {
				t.Fatalf("status = %d, body = %q", response.Code, response.Body.String())
			}
			if resolver.callCount() != test.resolverCalls {
				t.Fatalf("resolver calls = %d, want %d", resolver.callCount(), test.resolverCalls)
			}
			if test.responseCode == http.StatusServiceUnavailable {
				assertGatewayResponse(
					t,
					response,
					http.StatusServiceUnavailable,
					testOpenAIErrorBody(codeRuntimeUnavailable),
				)
			}
		})
	}
}

func TestModelsCancellationAndPostResolutionLifecycleCheck(t *testing.T) {
	t.Run("entry cancellation", func(t *testing.T) {
		resolver := &modelListResolverFake{}
		server := modelsTestServer(t, resolver, StatusReady)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		request := gatewayHTTPRequest(http.MethodGet, "http://"+Address+modelsPath, nil).WithContext(ctx)
		request.Header.Set("Authorization", "Bearer "+controlTestKey)
		response := httptest.NewRecorder()
		server.httpServer.Handler.ServeHTTP(response, request)
		assertGatewayResponse(
			t,
			response,
			http.StatusServiceUnavailable,
			testOpenAIErrorBody(codeRuntimeUnavailable),
		)
		if resolver.callCount() != 0 {
			t.Fatalf("resolver calls = %d", resolver.callCount())
		}
	})

	t.Run("resolver observes cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		resolver := &modelListResolverFake{}
		resolver.resolve = func(requestContext context.Context) (ModelListResult, error) {
			cancel()
			<-requestContext.Done()
			return ModelListResult{Listings: []HostModelListing{{Primary: parseHostModel(t, "canceled-model")}}}, nil
		}
		server := modelsTestServer(t, resolver, StatusReady)
		request := gatewayHTTPRequest(http.MethodGet, "http://"+Address+modelsPath, nil).WithContext(ctx)
		request.Header.Set("Authorization", "Bearer "+controlTestKey)
		response := httptest.NewRecorder()
		server.httpServer.Handler.ServeHTTP(response, request)
		assertGatewayResponse(
			t,
			response,
			http.StatusServiceUnavailable,
			testOpenAIErrorBody(codeRuntimeUnavailable),
		)
		if resolver.callCount() != 1 {
			t.Fatalf("resolver calls = %d", resolver.callCount())
		}
	})

	t.Run("stopping after resolution", func(t *testing.T) {
		resolver := &modelListResolverFake{}
		server := modelsTestServer(t, resolver, StatusReady)
		resolver.resolve = func(context.Context) (ModelListResult, error) {
			if err := server.Shutdown(context.Background()); err != nil {
				t.Fatalf("Shutdown() error = %v", err)
			}
			return ModelListResult{Listings: []HostModelListing{{Primary: parseHostModel(t, "late-model")}}}, nil
		}
		response := serveModels(server, http.MethodGet, modelsPath, nil, true)
		assertGatewayResponse(
			t,
			response,
			http.StatusServiceUnavailable,
			testOpenAIErrorBody(codeRuntimeUnavailable),
		)
	})
}

func TestModelsResolverFactsFailClosed(t *testing.T) {
	duplicate := parseHostModel(t, "duplicate-model")
	tests := []struct {
		name     string
		listings []HostModelListing
		err      error
	}{
		{name: "invalid primary", listings: []HostModelListing{{}}},
		{
			name:     "duplicate primary",
			listings: []HostModelListing{{Primary: duplicate}, {Primary: duplicate}},
		},
		{
			name:     "alias equals primary",
			listings: []HostModelListing{{Primary: duplicate, Aliases: []models.HostModelID{duplicate}}},
		},
		{
			name: "alias collides with another primary",
			listings: []HostModelListing{
				{Primary: parseHostModel(t, "primary-a"), Aliases: []models.HostModelID{duplicate}},
				{Primary: duplicate},
			},
		},
		{name: "resolver error", err: errors.New("sentinel_api_key_base_url_upstream")},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			resolver := &modelListResolverFake{listings: test.listings, err: test.err}
			server := modelsTestServer(t, resolver, StatusReady)
			response := serveModels(server, http.MethodGet, modelsPath, nil, true)
			assertGatewayResponse(
				t,
				response,
				http.StatusServiceUnavailable,
				testOpenAIErrorBody(codeRuntimeUnavailable),
			)
			assertModelsNoLeak(t, response.Body.String())
		})
	}

	t.Run("entry bound", func(t *testing.T) {
		listings := make([]HostModelListing, maxModelResponseEntries+1)
		for index := range listings {
			listings[index].Primary = parseHostModel(t, fmt.Sprintf("bounded-model-%04d", index))
		}
		resolver := &modelListResolverFake{listings: listings}
		server := modelsTestServer(t, resolver, StatusReady)
		response := serveModels(server, http.MethodGet, modelsPath, nil, true)
		assertGatewayResponse(
			t,
			response,
			http.StatusServiceUnavailable,
			testOpenAIErrorBody(codeRuntimeUnavailable),
		)
	})

	t.Run("alias bound before clone", func(t *testing.T) {
		aliases := make([]models.HostModelID, maxModelResponseEntries)
		for index := range aliases {
			aliases[index] = parseHostModel(t, fmt.Sprintf("bounded-alias-%04d", index))
		}
		resolver := &modelListResolverFake{listings: []HostModelListing{{
			Primary: parseHostModel(t, "bounded-primary"),
			Aliases: aliases,
		}}}
		server := modelsTestServer(t, resolver, StatusReady)
		response := serveModels(server, http.MethodGet, modelsPath, nil, true)
		assertGatewayResponse(
			t,
			response,
			http.StatusServiceUnavailable,
			testOpenAIErrorBody(codeRuntimeUnavailable),
		)
	})

	t.Run("zero clock", func(t *testing.T) {
		resolver := &modelListResolverFake{}
		server := modelsTestServer(t, resolver, StatusReady)
		server.now = func() time.Time { return time.Time{} }
		response := serveModels(server, http.MethodGet, modelsPath, nil, true)
		assertGatewayResponse(
			t,
			response,
			http.StatusServiceUnavailable,
			testOpenAIErrorBody(codeRuntimeUnavailable),
		)
	})
}

func TestModelsResponseAllocationBound(t *testing.T) {
	oversize := strings.Repeat("x", maxModelsResponseBytes+1)
	response := modelsResponse{
		Object: modelsResponseObject,
		Data: []modelResponseEntry{{
			ID: oversize, Object: modelResponseObject, Created: modelsTestCreated,
			OwnedBy: modelResponseOwner, Permission: []struct{}{}, Root: "root",
		}},
	}
	body, err := encodeModelsResponse(response)
	if !errors.Is(err, errModelsResponseTooLarge) || body != nil {
		t.Fatalf("encodeModelsResponse() = (%d bytes, %v)", len(body), err)
	}

	resolver := &modelListResolverFake{}
	server := modelsTestServer(t, resolver, StatusReady)
	server.now = func() time.Time { return time.Unix(modelsTestCreated, 0) }
	empty := serveModels(server, http.MethodGet, modelsPath, nil, true)
	assertGatewayResponse(t, empty, http.StatusOK, "{\"object\":\"list\",\"data\":[]}\n")
}

func TestLockedOpenAIRequestMatrix(t *testing.T) {
	if modelsRequestMatrix != (endpointRequestMatrix{
		Path: modelsPath, Method: http.MethodGet,
	}) {
		t.Fatalf("models matrix = %#v", modelsRequestMatrix)
	}
	if chatRequestMatrix.Path != chatCompletionsPath ||
		chatRequestMatrix.Method != http.MethodPost ||
		!chatRequestMatrix.AllowBody {
		t.Fatalf("chat endpoint matrix = %#v", chatRequestMatrix)
	}

	expectedTopLevel := map[string]fieldClass{
		"model": fieldMap, "messages": fieldMap, "stream": fieldMap,
		"stream_options": fieldMap, "max_tokens": fieldMap,
		"max_completion_tokens": fieldMap, "temperature": fieldMap,
		"top_p": fieldMap, "tools": fieldMap, "response_format": fieldMap,
		"tool_choice": fieldReject, "n": fieldReject, "logprobs": fieldReject,
		"top_logprobs": fieldReject, "stop": fieldReject,
		"frequency_penalty": fieldReject, "presence_penalty": fieldReject,
		"audio": fieldReject, "modalities": fieldReject,
		"functions": fieldReject, "function_call": fieldReject,
		"parallel_tool_calls": fieldIgnore, "user": fieldIgnore,
		"store": fieldIgnore, "seed": fieldIgnore, "metadata": fieldIgnore,
		"prompt_cache_key": fieldIgnore, "reasoning": fieldIgnore,
		"reasoning_effort": fieldIgnore,
	}
	if len(chatTopLevelRules) != len(expectedTopLevel) {
		t.Fatalf("top-level rule count = %d, want %d", len(chatTopLevelRules), len(expectedTopLevel))
	}
	for key, class := range expectedTopLevel {
		rule, found := chatTopLevelRules[key]
		if !found || rule.class != class {
			t.Fatalf("top-level rule %q = %#v, want class %d", key, rule, class)
		}
	}
	if chatRejectParamOrder != [...]string{
		"n", "logprobs", "top_logprobs", "stop",
		"frequency_penalty", "presence_penalty", "tool_choice",
		"audio", "modalities", "functions", "function_call",
	} {
		t.Fatalf("reject parameter order = %v", chatRejectParamOrder)
	}
	for _, role := range []string{"system", "user", "developer"} {
		rules := chatMessageRules(role)
		if rules["content"].class != fieldMap || rules["name"].class != fieldIgnore ||
			rules["tool_calls"].class != fieldStructure {
			t.Fatalf("%s message rules = %#v", role, rules)
		}
	}
	if chatMessageRules("assistant")["reasoning_content"].class != fieldIgnore ||
		chatMessageRules("assistant")["tool_calls"].class != fieldMap ||
		chatMessageRules("tool")["name"].class != fieldIgnore ||
		chatContentPartRules["cache_control"].class != fieldIgnore ||
		chatToolCallRules["index"].class != fieldIgnore ||
		chatToolCallRules["extra_content"].class != fieldIgnore {
		t.Fatal("classification ignore rules changed")
	}
	assertModelsNoLeak(t, fmt.Sprint(modelsRequestMatrix, chatRequestMatrix, chatTopLevelRules))
}

func TestChatClassificationToleranceAndStructure(t *testing.T) {
	accepted := map[string]string{
		"baseline":                       validChatRequest(false),
		"stream baseline":                validChatRequest(true),
		"stream options":                 `{"model":"chat-host-model","messages":[{"role":"user","content":"x"}],"stream":true,"stream_options":{"include_usage":true}}`,
		"stream options no usage flag":   `{"model":"chat-host-model","messages":[{"role":"user","content":"x"}],"stream":true,"stream_options":{}}`,
		"stream options null usage flag": `{"model":"chat-host-model","messages":[{"role":"user","content":"x"}],"stream":true,"stream_options":{"include_usage":null}}`,
		"full baseline":                  fullChatRequest(),
		"unknown top-level":              `{"model":"chat-host-model","messages":[{"role":"user","content":"x"}],"unknown":1}`,
		"unknown assistant field":        `{"model":"chat-host-model","messages":[{"role":"user","content":"x"},{"role":"assistant","content":"a","refusal":"unknown"}]}`,
		"ignored top-level fields":       `{"model":"chat-host-model","messages":[{"role":"user","content":"x"}],"seed":1,"parallel_tool_calls":true,"store":false,"user":"u","metadata":{},"prompt_cache_key":"k","reasoning":{},"reasoning_effort":123}`,
		"message name":                   `{"model":"chat-host-model","messages":[{"role":"user","content":"x","name":"n"}]}`,
		"tool call index and extra":      `{"model":"chat-host-model","messages":[{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"lookup","arguments":"{}"},"index":0,"extra_content":{"x":1}}]}]}`,
		"tool result name mismatch":      `{"model":"chat-host-model","messages":[{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"lookup","arguments":"{}"}}]},{"role":"tool","tool_call_id":"c","content":"done","name":"other"}],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object","properties":{}}}}]}`,
		"tool declaration strict":        `{"model":"chat-host-model","messages":[{"role":"user","content":"x"}],"tools":[{"type":"function","strict":true,"function":{"name":"lookup","parameters":{"type":"object","properties":{}},"strict":true}}]}`,
		"empty tools":                    `{"model":"chat-host-model","messages":[{"role":"user","content":"x"}],"tools":[]}`,
		"null tools":                     `{"model":"chat-host-model","messages":[{"role":"user","content":"x"}],"tools":null}`,
		"stream options without stream":  `{"model":"chat-host-model","messages":[{"role":"user","content":"x"}],"stream_options":{"include_usage":true}}`,
		"null optional fields":           `{"model":"chat-host-model","messages":[{"role":"user","content":"x"}],"functions":null,"function_call":null,"response_format":null,"stop":null,"logprobs":null,"top_logprobs":null,"n":null}`,
		"no-op values":                   `{"model":"chat-host-model","messages":[{"role":"user","content":"x"}],"logprobs":false,"top_logprobs":0,"stop":[],"n":1,"modalities":["text"],"frequency_penalty":0,"presence_penalty":0}`,
		"empty assistant dropped":        `{"model":"chat-host-model","messages":[{"role":"user","content":"x"},{"role":"assistant","content":""},{"role":"user","content":"y"}]}`,
		"empty assistant with calls":     `{"model":"chat-host-model","messages":[{"role":"user","content":"x"},{"role":"assistant","content":"","tool_calls":[{"id":"c","type":"function","function":{"name":"lookup","arguments":"{}"}}]}],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object","properties":{}}}}]}`,
		"empty user dropped":             `{"model":"chat-host-model","messages":[{"role":"user","content":""},{"role":"user","content":"x"}]}`,
		"parameters absent":              `{"model":"chat-host-model","messages":[{"role":"user","content":"x"}],"tools":[{"type":"function","function":{"name":"lookup"}}]}`,
		"empty tool description":         `{"model":"chat-host-model","messages":[{"role":"user","content":"x"}],"tools":[{"type":"function","function":{"name":"lookup","description":"","parameters":{"type":"object","properties":{}}}}]}`,
		"undeclared history tool":        `{"model":"chat-host-model","messages":[{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"retired","arguments":"{}"}}]},{"role":"tool","tool_call_id":"c","content":"ok"},{"role":"user","content":"next"}]}`,
	}
	for name, body := range accepted {
		t.Run(name, func(t *testing.T) {
			request := gatewayHTTPRequest(
				http.MethodPost,
				"http://"+Address+chatCompletionsPath,
				strings.NewReader(body),
			)
			if _, ok := decodeChatRequest(request); !ok {
				t.Fatalf("accepted request rejected: %s", body)
			}
		})
	}

	rejected := map[string]string{
		"missing model":                `{"messages":[{"role":"user","content":"x"}]}`,
		"model wrong type":             `{"model":1,"messages":[{"role":"user","content":"x"}]}`,
		"model invalid":                `{"model":"   ","messages":[{"role":"user","content":"x"}]}`,
		"empty messages":               `{"model":"chat-host-model","messages":[]}`,
		"messages wrong type":          `{"model":"chat-host-model","messages":{}}`,
		"message not object":           `{"model":"chat-host-model","messages":[1]}`,
		"missing role":                 `{"model":"chat-host-model","messages":[{"content":"x"}]}`,
		"role wrong type":              `{"model":"chat-host-model","messages":[{"role":1,"content":"x"}]}`,
		"unknown role":                 `{"model":"chat-host-model","messages":[{"role":"other","content":"x"}]}`,
		"system after user":            `{"model":"chat-host-model","messages":[{"role":"user","content":"x"},{"role":"system","content":"s"}]}`,
		"user content missing":         `{"model":"chat-host-model","messages":[{"role":"user"}]}`,
		"user content wrong type":      `{"model":"chat-host-model","messages":[{"role":"user","content":1}]}`,
		"assistant content wrong type": `{"model":"chat-host-model","messages":[{"role":"assistant","content":1}]}`,
		"empty tool_calls":             `{"model":"chat-host-model","messages":[{"role":"assistant","content":"x","tool_calls":[]}]}`,
		"duplicate call id":            `{"model":"chat-host-model","messages":[{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"a","arguments":"{}"}},{"id":"c","type":"function","function":{"name":"b","arguments":"{}"}}]}]}`,
		"orphan result":                `{"model":"chat-host-model","messages":[{"role":"tool","tool_call_id":"c","content":"x"}]}`,
		"tools not array":              `{"model":"chat-host-model","messages":[{"role":"user","content":"x"}],"tools":1}`,
		"tool declaration shape":       `{"model":"chat-host-model","messages":[{"role":"user","content":"x"}],"tools":[1]}`,
		"tool function shape":          `{"model":"chat-host-model","messages":[{"role":"user","content":"x"}],"tools":[{"type":"function","function":1}]}`,
		"tool name invalid":            `{"model":"chat-host-model","messages":[{"role":"user","content":"x"}],"tools":[{"type":"function","function":{"name":"!bad","parameters":{"type":"object","properties":{}}}}]}`,
		"tool parameters wrong type":   `{"model":"chat-host-model","messages":[{"role":"user","content":"x"}],"tools":[{"type":"function","function":{"name":"f","parameters":1}}]}`,
		"duplicate tool names":         `{"model":"chat-host-model","messages":[{"role":"user","content":"x"}],"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object","properties":{}}}},{"type":"function","function":{"name":"f","parameters":{"type":"object","properties":{}}}}]}`,
		"temperature range":            `{"model":"chat-host-model","messages":[{"role":"user","content":"x"}],"temperature":5}`,
		"top_p range":                  `{"model":"chat-host-model","messages":[{"role":"user","content":"x"}],"top_p":2}`,
		"max tokens zero":              `{"model":"chat-host-model","messages":[{"role":"user","content":"x"}],"max_tokens":0}`,
		"both max tokens":              `{"model":"chat-host-model","messages":[{"role":"user","content":"x"}],"max_tokens":1,"max_completion_tokens":1}`,
		"stream wrong type":            `{"model":"chat-host-model","messages":[{"role":"user","content":"x"}],"stream":"true"}`,
		"stream options malformed":     `{"model":"chat-host-model","messages":[{"role":"user","content":"x"}],"stream":true,"stream_options":{"include_usage":"yes"}}`,
		"response format":              `{"model":"chat-host-model","messages":[{"role":"user","content":"x"}],"response_format":{"type":"json_object"}}`,
		"unsupported tool schema":      `{"model":"chat-host-model","messages":[{"role":"user","content":"x"}],"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object","properties":{"x":{"$ref":"#/$defs/missing"}}}}}]}`,
		"n zero":                       `{"model":"chat-host-model","messages":[{"role":"user","content":"x"}],"n":0}`,
		"n non-integer":                `{"model":"chat-host-model","messages":[{"role":"user","content":"x"}],"n":1.5}`,
		"penalty wrong type":           `{"model":"chat-host-model","messages":[{"role":"user","content":"x"}],"frequency_penalty":"0"}`,
		"stop rejected":                `{"model":"chat-host-model","messages":[{"role":"user","content":"x"}],"stop":["x"]}`,
		"logprobs rejected":            `{"model":"chat-host-model","messages":[{"role":"user","content":"x"}],"logprobs":true}`,
		"functions rejected":           `{"model":"chat-host-model","messages":[{"role":"user","content":"x"}],"functions":[]}`,
		"non-text content":             `{"model":"chat-host-model","messages":[{"role":"user","content":[{"type":"input_audio"}]}]}`,
	}
	for name, body := range rejected {
		t.Run(name, func(t *testing.T) {
			request := gatewayHTTPRequest(
				http.MethodPost,
				"http://"+Address+chatCompletionsPath,
				strings.NewReader(body),
			)
			if _, ok := decodeChatRequest(request); ok {
				t.Fatalf("rejected request accepted: %s", body)
			}
		})
	}

	t.Run("query field", func(t *testing.T) {
		fixture := newChatFixture(t)
		resolver := &chatResolverFake{resolution: fixture.resolution, found: true}
		execution := successfulChatExecution(t, "must-not-run")
		server := chatTestServer(
			t,
			&controlKeyProvider{key: []byte(controlTestKey)},
			resolver,
			execution,
			StatusReady,
		)
		request := gatewayHTTPRequest(
			http.MethodPost,
			"http://"+Address+chatCompletionsPath+"?stream=true",
			strings.NewReader(validChatRequest(false)),
		)
		request.Header.Set("Authorization", "Bearer "+controlTestKey)
		response := httptest.NewRecorder()
		server.httpServer.Handler.ServeHTTP(response, request)
		assertGatewayResponse(
			t,
			response,
			http.StatusBadRequest,
			testOpenAIErrorBody(codeInvalidRequest),
		)
		if resolver.callCount() != 0 || execution.callCount() != 0 {
			t.Fatal("rejected query reached chat dependencies")
		}
	})
}

func TestChatToolChoiceClassification(t *testing.T) {
	fixture := newChatFixture(t)
	keys := &controlKeyProvider{key: []byte(controlTestKey)}

	validToolsBody := `{"model":"chat-host-model","messages":[{"role":"user","content":"x"}],` +
		`"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object","properties":{}}}}`

	t.Run("valid auto with tools is accepted and not forwarded", func(t *testing.T) {
		resolver := &chatResolverFake{resolution: fixture.resolution, found: true}
		execution := &chatExecutionFake{execute: func(
			_ context.Context,
			request app.ExecutionRequest,
			_ []accounts.Account,
			_ corerouter.VariantAccessor,
			consumer app.ExecutionEventConsumer,
		) app.ExecutionFailure {
			if len(request.Tools()) != 1 || request.Tools()[0].Name().String() != "lookup" {
				t.Fatalf("declared tools = %#v, want [lookup]", request.Tools())
			}
			if err := consumer(chatContentEvent(t, "ok")); err != nil {
				t.Fatal(err)
			}
			if err := consumer(chatFinishEvent(t, app.ExecutionFinishStop)); err != nil {
				t.Fatal(err)
			}
			return app.NoExecutionFailure()
		}}
		server := chatTestServer(t, keys, resolver, execution, StatusReady)
		body := validToolsBody + `],"tool_choice":"auto"}`
		response := serveGateway(
			server,
			http.MethodPost,
			chatCompletionsPath,
			body,
			[]string{"Bearer " + controlTestKey},
		)
		if response.Code != http.StatusOK {
			t.Fatalf("status = %d, want %d", response.Code, http.StatusOK)
		}
		if resolver.callCount() != 1 || execution.callCount() != 1 {
			t.Fatalf("calls = resolver:%d execution:%d, want 1/1", resolver.callCount(), execution.callCount())
		}
	})

	for name, body := range map[string]string{
		"auto without tools":        `{"model":"chat-host-model","messages":[{"role":"user","content":"x"}],"tool_choice":"auto"}`,
		"auto with empty tools":     `{"model":"chat-host-model","messages":[{"role":"user","content":"x"}],"tools":[],"tool_choice":"auto"}`,
		"none without tools":        `{"model":"chat-host-model","messages":[{"role":"user","content":"x"}],"tool_choice":"none"}`,
		"none with empty tools":     `{"model":"chat-host-model","messages":[{"role":"user","content":"x"}],"tools":[],"tool_choice":"none"}`,
		"none with tools":           validToolsBody + `],"tool_choice":"none"}`,
		"tool_choice null":          validToolsBody + `],"tool_choice":null}`,
		"parallel_tool_calls true":  validToolsBody + `],"tool_choice":"auto","parallel_tool_calls":true}`,
		"parallel_tool_calls false": validToolsBody + `],"tool_choice":"auto","parallel_tool_calls":false}`,
	} {
		t.Run(name, func(t *testing.T) {
			request := gatewayHTTPRequest(
				http.MethodPost,
				"http://"+Address+chatCompletionsPath,
				strings.NewReader(body),
			)
			if _, ok := decodeChatRequest(request); !ok {
				t.Fatalf("accepted tool_choice shape rejected: %s", body)
			}
		})
	}

	for name, body := range map[string]string{
		"tool_choice required": validToolsBody + `],"tool_choice":"required"}`,
		"tool_choice object":   validToolsBody + `],"tool_choice":{"type":"function","function":{"name":"lookup"}}}`,
		"tool_choice number":   validToolsBody + `],"tool_choice":1}`,
		"tool_choice bool":     validToolsBody + `],"tool_choice":true}`,
		"tool_choice array":    validToolsBody + `],"tool_choice":["auto"]}`,
	} {
		t.Run(name, func(t *testing.T) {
			request := gatewayHTTPRequest(
				http.MethodPost,
				"http://"+Address+chatCompletionsPath,
				strings.NewReader(body),
			)
			outcome := decodeChatRequestClassified(request)
			if outcome.localCode != LocalCodeUnsupportedParameter || outcome.param != "tool_choice" {
				t.Fatalf("tool_choice outcome = %s/%q, want unsupported_parameter/tool_choice", outcome.localCode, outcome.param)
			}
		})
	}

	t.Run("duplicate tool_choice", func(t *testing.T) {
		request := gatewayHTTPRequest(
			http.MethodPost,
			"http://"+Address+chatCompletionsPath,
			strings.NewReader(validToolsBody+`],"tool_choice":"auto","tool_choice":"auto"}`),
		)
		outcome := decodeChatRequestClassified(request)
		if outcome.localCode != LocalCodeInvalidRequest {
			t.Fatalf("duplicate tool_choice = %q", outcome.localCode)
		}
	})

	t.Run("unsupported tool schema preserves unsupported classification with auto tool_choice", func(t *testing.T) {
		resolver := &chatResolverFake{resolution: fixture.resolution, found: true}
		execution := &chatExecutionFake{}
		server := chatTestServer(t, keys, resolver, execution, StatusReady)
		unsupportedSchemaBody := `{"model":"chat-host-model","messages":[{"role":"user","content":"x"}],` +
			`"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object","properties":{"x":{"$ref":"#/$defs/missing"}}}}}],` +
			`"tool_choice":"auto"}`
		response := serveGateway(
			server,
			http.MethodPost,
			chatCompletionsPath,
			unsupportedSchemaBody,
			[]string{"Bearer " + controlTestKey},
		)
		assertGatewayResponse(t, response, http.StatusBadRequest, schemaRejectionBody(codeUnsupportedToolSchema, 0, "lookup", "schema_ref_unresolved"))
		if resolver.callCount() != 0 || execution.callCount() != 0 {
			t.Fatalf("calls = resolver:%d execution:%d, want 0/0", resolver.callCount(), execution.callCount())
		}
	})
}

func modelsTestServer(
	t *testing.T,
	resolver ModelListResolver,
	status Status,
) *Server {
	t.Helper()
	server, err := NewServer(
		&controlKeyProvider{key: []byte(controlTestKey)},
		&foundationAccountAccessor{},
		&foundationAccountActivator{},
		&foundationHostModelResolver{},
		resolver,
		&foundationChatExecution{},
		net.Listen,
	)
	if err != nil {
		t.Fatal(err)
	}
	server.now = func() time.Time { return time.Unix(modelsTestCreated, 0) }
	switch status {
	case StatusStarting:
	case StatusReady:
		err = server.MarkReady()
	case StatusDegraded:
		err = server.MarkDegraded()
	case StatusStopping:
		err = server.Shutdown(t.Context())
	default:
		t.Fatalf("unsupported status %q", status)
	}
	if err != nil {
		t.Fatal(err)
	}
	return server
}

func serveModels(
	server *Server,
	method string,
	target string,
	body *trackingBody,
	authenticated bool,
) *httptest.ResponseRecorder {
	request := gatewayHTTPRequest(method, "http://"+Address+target, nil)
	if body != nil {
		request.Body = body
	}
	if authenticated {
		request.Header.Set("Authorization", "Bearer "+controlTestKey)
	}
	response := httptest.NewRecorder()
	server.httpServer.Handler.ServeHTTP(response, request)
	return response
}

func parseHostModel(t *testing.T, value string) models.HostModelID {
	t.Helper()
	id, err := models.ParseHostModelID(value)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func cloneHostModelListings(input []HostModelListing) []HostModelListing {
	result := make([]HostModelListing, len(input))
	for index, listing := range input {
		result[index] = listing
		result[index].Aliases = append([]models.HostModelID(nil), listing.Aliases...)
	}
	return result
}

func assertHermesModelsFixtureShape(t *testing.T, body []byte) {
	t.Helper()
	var decoded map[string]json.RawMessage
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded) != 2 || decoded["object"] == nil || decoded["data"] == nil {
		t.Fatalf("top-level Hermes shape = %v", decoded)
	}
	var entries []map[string]json.RawMessage
	if err := json.Unmarshal(decoded["data"], &entries); err != nil {
		t.Fatal(err)
	}
	fields := map[string]struct{}{
		"id": {}, "object": {}, "created": {}, "owned_by": {},
		"permission": {}, "root": {}, "parent": {}, "architecture": {},
	}
	topProviderFields := map[string]struct{}{
		"context_length": {}, "max_completion_tokens": {},
	}
	for index, entry := range entries {
		expectedFields := len(fields)
		var contextLength uint64
		hasContextLength := false
		if raw, present := entry["context_length"]; present {
			if err := json.Unmarshal(raw, &contextLength); err != nil || contextLength == 0 {
				t.Fatalf("entry %d context_length is not a positive integer: %s", index, raw)
			}
			hasContextLength = true
			expectedFields++
		}
		if raw, present := entry["top_provider"]; present {
			var topProvider map[string]json.RawMessage
			if err := json.Unmarshal(raw, &topProvider); err != nil || topProvider == nil || len(topProvider) == 0 {
				t.Fatalf("entry %d top_provider is not a non-empty object: %s", index, raw)
			}
			for field, valueRaw := range topProvider {
				if _, accepted := topProviderFields[field]; !accepted {
					t.Fatalf("entry %d unknown top_provider field = %q", index, field)
				}
				var value uint64
				if err := json.Unmarshal(valueRaw, &value); err != nil || value == 0 {
					t.Fatalf("entry %d top_provider.%s is not a positive integer: %s", index, field, valueRaw)
				}
				if field == "context_length" && (!hasContextLength || value != contextLength) {
					t.Fatalf("entry %d top_provider.context_length = %d does not match context_length (%t/%d)", index, value, hasContextLength, contextLength)
				}
			}
			if hasContextLength {
				if _, ok := topProvider["context_length"]; !ok {
					t.Fatalf("entry %d top_provider missing context_length matching top-level %d", index, contextLength)
				}
			}
			expectedFields++
		} else if hasContextLength {
			t.Fatalf("entry %d has context_length %d without top_provider", index, contextLength)
		}
		if len(entry) != expectedFields {
			t.Fatalf("entry %d field count = %d", index, len(entry))
		}
		for field := range entry {
			if field == "context_length" || field == "top_provider" {
				continue
			}
			if _, accepted := fields[field]; !accepted {
				t.Fatalf("entry %d unknown field = %q", index, field)
			}
		}
	}
}

func TestChatTypedRejectionPriority(t *testing.T) {
	decode := func(t *testing.T, body string) chatDecodeResult {
		t.Helper()
		request := httptest.NewRequest(http.MethodPost, chatCompletionsPath, strings.NewReader(body))
		return decodeChatRequestClassified(request)
	}
	for _, test := range []struct {
		name   string
		body   string
		code   GatewayDecodeLocalCode
		param  string
		reason app.ExecutionObservationReason
	}{
		{
			name: "content_over_parameter",
			body: `{"model":"chat-host-model","messages":[{"role":"user","content":[{"type":"input_audio"}]}],"stop":["x"]}`,
			code: LocalCodeUnsupportedContent, reason: app.ExecutionObservationReasonUnsupportedContent,
		},
		{
			name: "content_over_response_format",
			body: `{"model":"chat-host-model","messages":[{"role":"user","content":[{"type":"input_audio","input_audio":{}}]}],"response_format":{"type":"json_object"}}`,
			code: LocalCodeUnsupportedContent, reason: app.ExecutionObservationReasonUnsupportedContent,
		},
		{
			name: "parameter_over_response_format",
			body: `{"model":"chat-host-model","messages":[{"role":"user","content":"x"}],"stop":["x"],"response_format":{"type":"json_object"}}`,
			code: LocalCodeUnsupportedParameter, param: "stop", reason: app.ExecutionObservationReasonUnsupportedParameter,
		},
		{
			name: "parameter_order_n_first",
			body: `{"model":"chat-host-model","messages":[{"role":"user","content":"x"}],"n":2,"stop":["x"],"functions":[]}`,
			code: LocalCodeUnsupportedParameter, param: "n", reason: app.ExecutionObservationReasonUnsupportedParameter,
		},
		{
			name: "parameter_order_functions_last",
			body: `{"model":"chat-host-model","messages":[{"role":"user","content":"x"}],"functions":[],"function_call":{"name":"x"}}`,
			code: LocalCodeUnsupportedParameter, param: "functions", reason: app.ExecutionObservationReasonUnsupportedParameter,
		},
		{
			name: "structure_over_content",
			body: `{"model":"chat-host-model","messages":[{"role":"assistant","content":1},{"role":"user","content":[{"type":"input_audio"}]}]}`,
			code: LocalCodeInvalidRequest, reason: app.ExecutionObservationReasonAssistantMessageShapeInvalid,
		},
		{
			name: "structure_over_parameter",
			body: `{"model":"chat-host-model","messages":[{"role":"user","content":"x"}],"temperature":9,"stop":["x"]}`,
			code: LocalCodeInvalidRequest, reason: app.ExecutionObservationReasonGenerationParametersInvalid,
		},
		{
			name: "response_format_over_tool_schema",
			body: `{"model":"chat-host-model","messages":[{"role":"user","content":"x"}],"response_format":{"type":"json_object"},"tools":[{"type":"function","function":{"name":"lookup","parameters":{"$ref":"#"}}}]}`,
			code: LocalCodeUnsupportedResponseFormat, reason: app.ExecutionObservationReasonResponseFormatUnsupported,
		},
		{
			name: "content_over_tool_schema",
			body: `{"model":"chat-host-model","messages":[{"role":"user","content":[{"type":"input_audio"}]}],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"$ref":"#"}}}]}`,
			code: LocalCodeUnsupportedContent, reason: app.ExecutionObservationReasonUnsupportedContent,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			result := decode(t, test.body)
			if result.localCode != test.code || result.param != test.param || result.reason != test.reason {
				t.Fatalf("classification = %s/%q/%q, want %s/%q/%q",
					result.localCode, result.param, result.reason, test.code, test.param, test.reason)
			}
			if result.classification != (gatewayClassificationTally{}) {
				t.Fatal("rejected request recorded ignored/mapped counters")
			}
		})
	}
}

func TestChatNullAndNoOpValuesAreIgnored(t *testing.T) {
	for _, body := range []string{
		`{"model":"chat-host-model","messages":[{"role":"user","content":"x"}],"stream_options":null,"tools":null,"stop":null,"functions":null,"function_call":null,"response_format":null,"temperature":null,"top_p":null,"max_tokens":null,"stream":null,"tool_choice":null,"n":null,"logprobs":null,"top_logprobs":null,"audio":null,"modalities":null,"frequency_penalty":null,"presence_penalty":null,"reasoning_effort":123,"unknown":true}`,
		`{"model":"chat-host-model","messages":[{"role":"user","content":"x"}],"stop":[],"logprobs":false,"top_logprobs":0,"n":1,"modalities":["text"],"frequency_penalty":0,"presence_penalty":0,"tool_choice":"auto","stream_options":{"include_usage":true},"reasoning_effort":123}`,
	} {
		request := httptest.NewRequest(http.MethodPost, chatCompletionsPath, strings.NewReader(body))
		result := decodeChatRequestClassified(request)
		if result.localCode != "" {
			t.Fatalf("no-op request rejected as %s/%q/%q", result.localCode, result.param, result.reason)
		}
		if len(result.request.messages) == 0 || result.classification == (gatewayClassificationTally{}) {
			t.Fatal("no-op request did not record an ignored classification")
		}
	}
}

func TestChatEmptyTextDropsMessageAndKeepsNoEmptyContent(t *testing.T) {
	request := httptest.NewRequest(
		http.MethodPost,
		chatCompletionsPath,
		strings.NewReader(`{"model":"chat-host-model","messages":[{"role":"user","content":""},{"role":"user","content":"survives"}]}`),
	)
	result := decodeChatRequestClassified(request)
	if result.localCode != "" {
		t.Fatalf("empty text request rejected as %s/%q", result.localCode, result.reason)
	}
	if len(result.request.messages) != 1 {
		t.Fatalf("message count = %d, want 1", len(result.request.messages))
	}
	for _, content := range result.request.messages[0].Content() {
		if text, ok := content.Text(); ok && text == "" {
			t.Fatal("empty text content survived normalization")
		}
	}
	if result.classification.mappedCount(app.ExecutionObservationMappedEmptyText) != 1 ||
		result.classification.mappedCount(app.ExecutionObservationMappedEmptyMessage) != 1 {
		t.Fatalf("empty text/message counts = %d/%d",
			result.classification.mappedCount(app.ExecutionObservationMappedEmptyText),
			result.classification.mappedCount(app.ExecutionObservationMappedEmptyMessage))
	}
	for _, test := range []struct {
		name   string
		body   string
		reason app.ExecutionObservationReason
	}{
		{
			name:   "only_system_after_drop",
			body:   `{"model":"chat-host-model","messages":[{"role":"system","content":"s"},{"role":"user","content":""}]}`,
			reason: app.ExecutionObservationReasonMessagesNotNonemptyArray,
		},
		{
			name:   "only_user_empty",
			body:   `{"model":"chat-host-model","messages":[{"role":"user","content":""}]}`,
			reason: app.ExecutionObservationReasonMessagesNotNonemptyArray,
		},
		{
			name:   "only_assistant_empty",
			body:   `{"model":"chat-host-model","messages":[{"role":"assistant","content":""}]}`,
			reason: app.ExecutionObservationReasonMessagesNotNonemptyArray,
		},
		{
			name:   "turn_boundary_shift",
			body:   `{"model":"chat-host-model","messages":[{"role":"user","content":"q1"},{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"lookup","arguments":"{}"}}]},{"role":"tool","tool_call_id":"c1","content":"r1"},{"role":"assistant","content":"a1"},{"role":"user","content":""},{"role":"assistant","tool_calls":[{"id":"c2","type":"function","function":{"name":"lookup","arguments":"{}"}}]},{"role":"tool","tool_call_id":"c2","content":"r2"}]}`,
			reason: app.ExecutionObservationReasonTextMessageInvalid,
		},
		{
			name:   "turn_boundary_repairs_call_order",
			body:   `{"model":"chat-host-model","messages":[{"role":"user","content":"q1"},{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"lookup","arguments":"{}"}}]},{"role":"user","content":""},{"role":"tool","tool_call_id":"c1","content":"r1"}]}`,
			reason: app.ExecutionObservationReasonTextMessageInvalid,
		},
		{
			name:   "trailing_empty_user_after_assistant",
			body:   `{"model":"chat-host-model","messages":[{"role":"user","content":"q1"},{"role":"assistant","content":"a1"},{"role":"user","content":""}]}`,
			reason: app.ExecutionObservationReasonTextMessageInvalid,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, chatCompletionsPath, strings.NewReader(test.body))
			result := decodeChatRequestClassified(request)
			if result.localCode != LocalCodeInvalidRequest || result.reason != test.reason {
				t.Fatalf("drop rule result = %s/%q, want invalid_request/%q",
					result.localCode, result.reason, test.reason)
			}
		})
	}
	for _, test := range []struct {
		name         string
		body         string
		wantMessages int
	}{
		{
			name:         "leading_empty_user",
			body:         `{"model":"chat-host-model","messages":[{"role":"user","content":""},{"role":"user","content":"hi"}]}`,
			wantMessages: 1,
		},
		{
			name:         "system_then_leading_empty_user",
			body:         `{"model":"chat-host-model","messages":[{"role":"system","content":"s"},{"role":"user","content":""},{"role":"user","content":"hi"}]}`,
			wantMessages: 2,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, chatCompletionsPath, strings.NewReader(test.body))
			result := decodeChatRequestClassified(request)
			if result.localCode != "" || len(result.request.messages) != test.wantMessages {
				t.Fatalf("allowed drop = %s/%q with %d messages, want accepted/%d",
					result.localCode, result.reason, len(result.request.messages), test.wantMessages)
			}
		})
	}
}

func TestChatToolParametersAbsentMapsToEmptySchema(t *testing.T) {
	for _, test := range []struct {
		name            string
		tool            string
		wantNullIgnored uint64
	}{
		{name: "absent", tool: `{"type":"function","function":{"name":"lookup"}}`},
		{name: "null", tool: `{"type":"function","function":{"name":"lookup","parameters":null}}`, wantNullIgnored: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			body := `{"model":"chat-host-model","messages":[{"role":"user","content":"x"}],"tools":[` + test.tool + `]}`
			request := httptest.NewRequest(http.MethodPost, chatCompletionsPath, strings.NewReader(body))
			result := decodeChatRequestClassified(request)
			if result.localCode != "" {
				t.Fatalf("missing parameters rejected as %s/%q", result.localCode, result.reason)
			}
			if len(result.request.tools) != 1 ||
				string(result.request.tools[0].Schema().JSON()) != `{"type":"object","properties":{}}` {
				t.Fatalf("parameters projection = %s", result.request.tools[0].Schema().JSON())
			}
			if result.classification.mappedCount(app.ExecutionObservationMappedToolParametersGone) != 1 {
				t.Fatal("missing parameters was not counted")
			}
			if got := result.classification.ignoredCount(app.ExecutionObservationIgnoredNullOptional); got != test.wantNullIgnored {
				t.Fatalf("null optional count = %d, want %d", got, test.wantNullIgnored)
			}
		})
	}
}

func TestChatOptionalNullAndEmptyListCounts(t *testing.T) {
	t.Run("assistant_null_content_and_tool_calls", func(t *testing.T) {
		body := `{"model":"chat-host-model","messages":[{"role":"user","content":"x"},{"role":"assistant","content":null,"tool_calls":null}]}`
		request := httptest.NewRequest(http.MethodPost, chatCompletionsPath, strings.NewReader(body))
		result := decodeChatRequestClassified(request)
		if result.localCode != "" {
			t.Fatalf("null assistant fields = %s/%q", result.localCode, result.reason)
		}
		if got := result.classification.ignoredCount(app.ExecutionObservationIgnoredNullOptional); got != 2 {
			t.Fatalf("null optional count = %d, want 2", got)
		}
	})
	t.Run("assistant_empty_content_list", func(t *testing.T) {
		body := `{"model":"chat-host-model","messages":[{"role":"user","content":"x"},{"role":"assistant","content":[],"tool_calls":[{"id":"c","type":"function","function":{"name":"lookup","arguments":"{}"}}]}]}`
		request := httptest.NewRequest(http.MethodPost, chatCompletionsPath, strings.NewReader(body))
		result := decodeChatRequestClassified(request)
		if result.localCode != "" {
			t.Fatalf("empty assistant content list = %s/%q", result.localCode, result.reason)
		}
		if got := result.classification.mappedCount(app.ExecutionObservationMappedEmptyText); got != 1 {
			t.Fatalf("empty text count = %d, want 1", got)
		}
	})
	t.Run("empty_tool_result_list", func(t *testing.T) {
		body := `{"model":"chat-host-model","messages":[{"role":"user","content":"x"},{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"lookup","arguments":"{}"}}]},{"role":"tool","tool_call_id":"c","content":[]}]}`
		request := httptest.NewRequest(http.MethodPost, chatCompletionsPath, strings.NewReader(body))
		result := decodeChatRequestClassified(request)
		if result.localCode != "" {
			t.Fatalf("empty tool result list = %s/%q", result.localCode, result.reason)
		}
		if got := result.classification.mappedCount(app.ExecutionObservationMappedToolResultText); got != 1 {
			t.Fatalf("tool result text count = %d, want 1", got)
		}
		toolResult, ok := result.request.messages[2].Content()[0].ToolResult()
		if !ok || toolResult.Content() != "" {
			t.Fatal("empty tool result list did not map to empty content")
		}
	})
}

func TestChatStreamOptionsMissingUsageFlagDefaultsFalse(t *testing.T) {
	for _, test := range []struct {
		name            string
		body            string
		wantNullIgnored uint64
	}{
		{
			name: "absent_include_usage",
			body: `{"model":"chat-host-model","messages":[{"role":"user","content":"x"}],"stream":true,"stream_options":{}}`,
		},
		{
			name:            "null_include_usage",
			body:            `{"model":"chat-host-model","messages":[{"role":"user","content":"x"}],"stream":true,"stream_options":{"include_usage":null}}`,
			wantNullIgnored: 1,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, chatCompletionsPath, strings.NewReader(test.body))
			result := decodeChatRequestClassified(request)
			if result.localCode != "" || result.request.includeUsage {
				t.Fatalf("stream options = %s/%q includeUsage=%t", result.localCode, result.reason, result.request.includeUsage)
			}
			if got := result.classification.ignoredCount(app.ExecutionObservationIgnoredNullOptional); got != test.wantNullIgnored {
				t.Fatalf("null optional count = %d, want %d", got, test.wantNullIgnored)
			}
		})
	}
}

func TestChatEmptyToolDescriptionIsAbsent(t *testing.T) {
	for _, test := range []struct {
		name            string
		description     string
		wantEmptyText   uint64
		wantNullIgnored uint64
	}{
		{name: "empty_string", description: `""`, wantEmptyText: 1},
		{name: "null", description: `null`, wantNullIgnored: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			body := `{"model":"chat-host-model","messages":[{"role":"user","content":"x"}],"tools":[{"type":"function","function":{"name":"lookup","description":` + test.description + `,"parameters":{"type":"object","properties":{}}}}]}`
			request := httptest.NewRequest(http.MethodPost, chatCompletionsPath, strings.NewReader(body))
			result := decodeChatRequestClassified(request)
			if result.localCode != "" || len(result.request.tools) != 1 || result.request.tools[0].Description() != "" {
				t.Fatalf("description = %s/%q", result.localCode, result.reason)
			}
			if got := result.classification.mappedCount(app.ExecutionObservationMappedEmptyText); got != test.wantEmptyText {
				t.Fatalf("empty text count = %d, want %d", got, test.wantEmptyText)
			}
			if got := result.classification.ignoredCount(app.ExecutionObservationIgnoredNullOptional); got != test.wantNullIgnored {
				t.Fatalf("null optional count = %d, want %d", got, test.wantNullIgnored)
			}
		})
	}
}

func TestChatToolSchemaPreservedExactly(t *testing.T) {
	const schema = `{"type":"object","properties":{"nested":{"type":"object","properties":{"kind":{"type":"string","enum":["a","b"]},"items":{"type":"array","items":{"type":"integer"}}},"required":["kind"]}},"required":["nested"]}`
	body := `{"model":"chat-host-model","messages":[{"role":"user","content":"x"}],"tools":[{"type":"function","function":{"name":"lookup","parameters":` + schema + `}}]}`
	request := httptest.NewRequest(http.MethodPost, chatCompletionsPath, strings.NewReader(body))
	result := decodeChatRequestClassified(request)
	if result.localCode != "" || len(result.request.tools) != 1 {
		t.Fatalf("schema request = %s/%q with %d tools", result.localCode, result.reason, len(result.request.tools))
	}
	var got, want any
	if err := json.Unmarshal(result.request.tools[0].Schema().JSON(), &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(schema), &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("schema projection differs:\n got=%s\nwant=%s", result.request.tools[0].Schema().JSON(), schema)
	}
}

func TestChatDuplicateToolResultStopsBeforeResolution(t *testing.T) {
	body := `{"model":"chat-host-model","messages":[` +
		`{"role":"user","content":"q"},` +
		`{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"lookup","arguments":"{}"}}]},` +
		`{"role":"tool","tool_call_id":"c","content":"one"},` +
		`{"role":"tool","tool_call_id":"c","content":"two"}]}`
	request := httptest.NewRequest(http.MethodPost, chatCompletionsPath, strings.NewReader(body))
	result := decodeChatRequestClassified(request)
	if result.localCode != LocalCodeInvalidRequest || result.reason != app.ExecutionObservationReasonToolResultInvalid {
		t.Fatalf("duplicate result = %s/%q", result.localCode, result.reason)
	}
}

func TestChatReusedToolCallIDStopsBeforeResolution(t *testing.T) {
	body := `{"model":"chat-host-model","messages":[` +
		`{"role":"user","content":"q"},` +
		`{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"lookup","arguments":"{}"}}]},` +
		`{"role":"tool","tool_call_id":"c","content":"one"},` +
		`{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"lookup","arguments":"{}"}}]}]}`
	request := httptest.NewRequest(http.MethodPost, chatCompletionsPath, strings.NewReader(body))
	result := decodeChatRequestClassified(request)
	if result.localCode != LocalCodeInvalidRequest || result.reason != app.ExecutionObservationReasonAssistantToolCallInvalid {
		t.Fatalf("reused call id = %s/%q", result.localCode, result.reason)
	}
}

func TestGatewayClassificationLabelsHaveProducers(t *testing.T) {
	const prefix = `{"model":"chat-host-model","messages":[{"role":"user","content":"x"}]`
	bodies := map[app.ExecutionObservationReason]string{
		app.ExecutionObservationIgnoredParallelToolCalls: prefix + `,"parallel_tool_calls":true}`,
		app.ExecutionObservationIgnoredUser:              prefix + `,"user":"u"}`,
		app.ExecutionObservationIgnoredStore:             prefix + `,"store":false}`,
		app.ExecutionObservationIgnoredSeed:              prefix + `,"seed":1}`,
		app.ExecutionObservationIgnoredMetadata:          prefix + `,"metadata":{}}`,
		app.ExecutionObservationIgnoredPromptCacheKey:    prefix + `,"prompt_cache_key":"k"}`,
		app.ExecutionObservationIgnoredReasoning:         prefix + `,"reasoning":{}}`,
		app.ExecutionObservationIgnoredReasoningEffort:   prefix + `,"reasoning_effort":123}`,
		app.ExecutionObservationIgnoredN:                 prefix + `,"n":1}`,
		app.ExecutionObservationIgnoredFrequencyPenalty:  prefix + `,"frequency_penalty":0}`,
		app.ExecutionObservationIgnoredPresencePenalty:   prefix + `,"presence_penalty":0}`,
		app.ExecutionObservationIgnoredToolChoice:        prefix + `,"tool_choice":"auto"}`,
		app.ExecutionObservationIgnoredReasoningContent:  `{"model":"chat-host-model","messages":[{"role":"assistant","content":"a","reasoning_content":"r"}]}`,
		app.ExecutionObservationIgnoredReasoningDetails:  `{"model":"chat-host-model","messages":[{"role":"assistant","content":"a","reasoning_details":[]}]}`,
		app.ExecutionObservationIgnoredMessageName:       `{"model":"chat-host-model","messages":[{"role":"user","content":"x","name":"n"}]}`,
		app.ExecutionObservationIgnoredToolCallIndex:     `{"model":"chat-host-model","messages":[{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"lookup","arguments":"{}"},"index":0}]}]}`,
		app.ExecutionObservationIgnoredToolCallExtra:     `{"model":"chat-host-model","messages":[{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"lookup","arguments":"{}"},"extra_content":{}}]}]}`,
		app.ExecutionObservationIgnoredToolResultName:    `{"model":"chat-host-model","messages":[{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"lookup","arguments":"{}"}}]},{"role":"tool","tool_call_id":"c","content":"r","name":"alias"}]}`,
		app.ExecutionObservationIgnoredCacheControl:      `{"model":"chat-host-model","messages":[{"role":"user","content":[{"type":"text","text":"x","cache_control":{}}]}]}`,
		app.ExecutionObservationIgnoredLogprobs:          prefix + `,"logprobs":false}`,
		app.ExecutionObservationIgnoredTopLogprobs:       prefix + `,"top_logprobs":0}`,
		app.ExecutionObservationIgnoredStop:              prefix + `,"stop":[]}`,
		app.ExecutionObservationIgnoredModalities:        prefix + `,"modalities":["text"]}`,
		app.ExecutionObservationIgnoredStreamOptions:     prefix + `,"stream":false,"stream_options":{}}`,
		app.ExecutionObservationIgnoredNullOptional:      prefix + `,"temperature":null}`,
		app.ExecutionObservationIgnoredOther:             prefix + `,"unexpected":1}`,
		app.ExecutionObservationMappedDeveloperRole:      `{"model":"chat-host-model","messages":[{"role":"developer","content":"s"},{"role":"user","content":"x"}]}`,
		app.ExecutionObservationMappedTextParts:          `{"model":"chat-host-model","messages":[{"role":"user","content":[{"type":"text","text":"x"}]}]}`,
		app.ExecutionObservationMappedToolResultText:     `{"model":"chat-host-model","messages":[{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"lookup","arguments":"{}"}}]},{"role":"tool","tool_call_id":"c","content":[{"type":"text","text":"r"}]}]}`,
		app.ExecutionObservationMappedEmptyText:          `{"model":"chat-host-model","messages":[{"role":"user","content":""},{"role":"user","content":"hi"}]}`,
		app.ExecutionObservationMappedEmptyMessage:       `{"model":"chat-host-model","messages":[{"role":"user","content":""},{"role":"user","content":"hi"}]}`,
		app.ExecutionObservationMappedEmptyTools:         prefix + `,"tools":[]}`,
		app.ExecutionObservationMappedUndeclaredHistory:  `{"model":"chat-host-model","messages":[{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"lookup","arguments":"{}"}}]},{"role":"tool","tool_call_id":"c","content":"r"}]}`,
		app.ExecutionObservationMappedToolParametersGone: `{"model":"chat-host-model","messages":[{"role":"user","content":"x"}],"tools":[{"type":"function","function":{"name":"lookup"}}]}`,
	}
	if len(bodies) != gatewayIgnoredLabelCount+gatewayMappedLabelCount {
		t.Fatalf("label producer count = %d, want %d", len(bodies), gatewayIgnoredLabelCount+gatewayMappedLabelCount)
	}
	for _, label := range gatewayIgnoredLabels {
		if _, present := bodies[label]; !present {
			t.Fatalf("ignored label %q has no producer", label)
		}
	}
	for _, label := range gatewayMappedLabels {
		if _, present := bodies[label]; !present {
			t.Fatalf("mapped label %q has no producer", label)
		}
	}
	for label := range bodies {
		if _, ignored := gatewayIgnoredLabelSlot(label); ignored {
			continue
		}
		if _, mapped := gatewayMappedLabelSlot(label); mapped {
			continue
		}
		t.Fatalf("producer label %q is not in the closed sets", label)
	}
	for label, body := range bodies {
		request := httptest.NewRequest(http.MethodPost, chatCompletionsPath, strings.NewReader(body))
		result := decodeChatRequestClassified(request)
		if result.localCode != "" {
			t.Fatalf("label %q body rejected as %s/%q", label, result.localCode, result.reason)
		}
		if result.classification.ignoredCount(label)+result.classification.mappedCount(label) == 0 {
			t.Fatalf("label %q was not produced by its body", label)
		}
	}
}

func assertModelsNoLeak(t *testing.T, value string) {
	t.Helper()
	lower := strings.ToLower(value)
	for _, forbidden := range []string{
		"sentinel", "api_key", "base_url", "credential",
		"upstream", "provider_id", "account_id",
	} {
		if strings.Contains(lower, forbidden) {
			t.Fatalf("models surface leaked %q", forbidden)
		}
	}
}
