package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/config"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	corecatalog "github.com/abenzerps/w8ro/internal/core/catalog"
	"github.com/abenzerps/w8ro/internal/core/models"
	"github.com/abenzerps/w8ro/internal/gateway"
	"github.com/abenzerps/w8ro/internal/providers"
	"github.com/abenzerps/w8ro/internal/providers/googlegemini"
	"github.com/abenzerps/w8ro/internal/version"
)

const (
	gatewayHarnessKey          = "SENTINEL_GATEWAY_KEY_123456"
	gatewayHarnessRefreshToken = "SENTINEL_REFRESH_TOKEN"
	gatewayHarnessAccessToken  = "SENTINEL_ACCESS_TOKEN"
	gatewayHarnessHostModel    = "gemini-harness"
	gatewayHarnessProfile      = "53c9069f175f373fcaa32b2814508c0e569252b2:7f039227486c7294c3da93377c33030cef716dea"
)

type gatewayHarnessRoundTripper struct {
	mu             sync.Mutex
	tokenCalls     int
	projectCalls   int
	executionCalls int
}

type gatewayHarnessListener struct {
	mu           sync.Mutex
	address      string
	factoryCalls int
	listenCalls  int
	ready        chan string
}

func newGatewayHarnessListener() *gatewayHarnessListener {
	return &gatewayHarnessListener{ready: make(chan string, 1)}
}

func singleIPv4Listener(listener net.Listener) func(string, string) (net.Listener, error) {
	return func(network, _ string) (net.Listener, error) {
		if network == "tcp6" {
			return nil, syscall.EAFNOSUPPORT
		}
		return listener, nil
	}
}

func (harness *gatewayHarnessListener) newServer(
	credentialProvider gateway.GatewayCredentialProvider,
	accountAccessor gateway.ActiveAccountAccessor,
	accountActivator gateway.AccountActivator,
	hostModelResolver gateway.HostModelResolver,
	modelListResolver gateway.ModelListResolver,
	chatExecution gateway.ChatExecution,
) (*gateway.Server, error) {
	harness.mu.Lock()
	harness.factoryCalls++
	harness.mu.Unlock()
	return gateway.NewServer(
		credentialProvider,
		accountAccessor,
		accountActivator,
		hostModelResolver,
		modelListResolver,
		chatExecution,
		harness.listen,
	)
}

func (harness *gatewayHarnessListener) listen(
	network string,
	requestedAddress string,
) (net.Listener, error) {
	if network == "tcp6" {
		return nil, syscall.EAFNOSUPPORT
	}
	harness.mu.Lock()
	defer harness.mu.Unlock()
	harness.listenCalls++
	if requestedAddress != config.GatewayAddress() {
		return nil, gateway.ErrInvalidServer
	}
	address := harness.address
	if address == "" {
		address = "127.0.0.1:0"
	}
	listener, err := net.Listen(network, address)
	if err != nil {
		return nil, err
	}
	if harness.address == "" {
		harness.address = listener.Addr().String()
		harness.ready <- harness.address
	}
	return listener, nil
}

func (harness *gatewayHarnessListener) waitAddress(t *testing.T) string {
	t.Helper()
	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	select {
	case address := <-harness.ready:
		host, port, err := net.SplitHostPort(address)
		if err != nil || host != "127.0.0.1" || port == "0" ||
			address == config.GatewayAddress() {
			t.Fatalf("harness listener address = %q", address)
		}
		return address
	case <-timer.C:
		t.Fatal("timed out waiting for harness listener")
		return ""
	}
}

func (harness *gatewayHarnessListener) counts() (int, int) {
	harness.mu.Lock()
	defer harness.mu.Unlock()
	return harness.factoryCalls, harness.listenCalls
}

func (transport *gatewayHarnessRoundTripper) RoundTrip(
	request *http.Request,
) (*http.Response, error) {
	transport.mu.Lock()
	defer transport.mu.Unlock()
	switch {
	case strings.Contains(request.URL.Host, "oauth2.googleapis.com"):
		transport.tokenCalls++
		return gatewayHarnessResponse(
			http.StatusOK,
			`{"access_token":"`+gatewayHarnessAccessToken+
				`","token_type":"Bearer","expires_in":3600}`,
			"application/json",
		), nil
	case strings.Contains(request.URL.Path, "loadCodeAssist"):
		transport.projectCalls++
		return gatewayHarnessResponse(
			http.StatusOK,
			`{"cloudaicompanionProject":"sentinel-harness-project"}`,
			"application/json",
		), nil
	case strings.Contains(request.URL.Path, "fetchAvailableModels"):
		return gatewayHarnessResponse(
			http.StatusOK,
			`{"models":{},"agentModelSorts":[]}`,
			"application/json",
		), nil
	default:
		transport.executionCalls++
		body, err := io.ReadAll(request.Body)
		if err != nil {
			return nil, err
		}
		defer clear(body)
		response := "" +
			"data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"first\"}]}}]}\n\n" +
			"data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"second\"}]}}]}\n\n" +
			"data: {\"usageMetadata\":{\"promptTokenCount\":3,\"candidatesTokenCount\":2}," +
			"\"candidates\":[{\"finishReason\":\"STOP\"}]}\n\n"
		if bytes.Contains(body, []byte(`"functionResponse"`)) {
			response = "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[" +
				"{\"text\":\"tool-result-accepted\"}]},\"finishReason\":\"STOP\"}]}\n\n"
		} else if bytes.Contains(body, []byte(`"functionDeclarations"`)) {
			response = "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[" +
				"{\"functionCall\":{\"name\":\"lookup_weather\",\"args\":{\"city\":\"Istanbul\"}}," +
				"\"thoughtSignature\":\"SENTINEL_TOOL_SIGNATURE\"}]}," +
				"\"finishReason\":\"STOP\"}]}\n\n"
		}
		return gatewayHarnessResponse(http.StatusOK, response, "text/event-stream"), nil
	}
}

func gatewayHarnessResponse(status int, body string, contentType string) *http.Response {
	header := make(http.Header)
	header.Set("Content-Type", contentType)
	return &http.Response{
		StatusCode: status,
		Header:     header,
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestProductionGatewayCompositionBindsProductionFactories(
	t *testing.T,
) {
	input := productionGatewayCompositionInput(
		t.Context(),
		t.TempDir(),
		nil,
	)
	if input.serverFactory == nil ||
		reflect.ValueOf(input.serverFactory).Pointer() != reflect.ValueOf(productionGatewayServerFactory).Pointer() {
		t.Fatal("production gateway composition did not bind production server factory")
	}
	if input.clientPresentationFactory == nil ||
		reflect.ValueOf(input.clientPresentationFactory).Pointer() != reflect.ValueOf(providers.Assemble).Pointer() {
		t.Fatal("production gateway composition did not bind providers.Assemble")
	}
	if !input.clientPresentation || input.clientPresentationWaitFn == nil {
		t.Fatal("production gateway composition did not enable fixed ClientPresentation lifecycle")
	}
	if input.manifestRoundTripper != http.DefaultTransport {
		t.Fatal("production gateway composition did not bind explicit default manifest transport")
	}
}

func TestGatewayCompositionHarnessEndToEnd(t *testing.T) {
	profiles := gatewayHarnessProfiles(t)
	defer profiles.Dispose()
	home := gatewayHarnessHome(t)
	account := seedGatewayHarnessStateAndCatalog(t, home, true)
	transport := &gatewayHarnessRoundTripper{}
	fixtureClock := func() time.Time {
		return time.Date(2026, 7, 27, 10, 0, 0, 0, time.UTC)
	}
	listenerHarness := newGatewayHarnessListener()
	runtime, err := composeGatewayServe(gatewayCompositionInput{
		ctx:                       context.Background(),
		home:                      home,
		profiles:                  profiles,
		roundTripper:              transport,
		entropy:                   strings.NewReader(strings.Repeat("E", 4096)),
		clock:                     fixtureClock,
		serverFactory:             listenerHarness.newServer,
		clientPresentationFactory: providers.Assemble,
	})
	if err != nil {
		t.Fatal(err)
	}

	serveCtx, cancel := context.WithCancel(context.Background())
	serveResult := make(chan error, 1)
	go func() {
		serveResult <- runtime.Serve(serveCtx)
	}()
	serveStopped := false
	defer func() {
		cancel()
		if serveStopped {
			return
		}
		select {
		case <-serveResult:
		case <-time.After(8 * time.Second):
			t.Error("gateway serve cleanup did not join")
		}
	}()
	client := newTestGatewayHTTPClient(t, 3*time.Second)
	gatewayAddress := listenerHarness.waitAddress(t)
	waitForGatewayReady(t, client, gatewayAddress)

	var evidence bytes.Buffer
	health := gatewayHarnessRequest(
		t,
		client,
		gatewayAddress,
		http.MethodGet,
		"/healthz",
		"",
		"",
	)
	evidence.WriteString(health)
	if want := gatewayHealthBody("ready", true, 0, "baseline"); health != want {
		t.Fatalf("health = %q, want %q", health, want)
	}

	unauthorizedStatus, unauthorized := gatewayHarnessRequestWithStatus(
		t, client, gatewayAddress, http.MethodGet, "/v1/models", "", "",
	)
	evidence.WriteString(unauthorized)
	if unauthorizedStatus != http.StatusUnauthorized ||
		unauthorized != "{\"error\":{\"message\":\"Gateway authorization failed for this request.\",\"type\":\"authentication_error\",\"code\":\"gateway_unauthorized\"}}\n" {
		t.Fatalf("unauthorized models = %d/%q", unauthorizedStatus, unauthorized)
	}

	modelsStatus, modelsBody := gatewayHarnessRequestWithStatus(
		t,
		client,
		gatewayAddress,
		http.MethodGet,
		"/v1/models",
		"",
		gatewayHarnessKey,
	)
	evidence.WriteString(modelsBody)
	if modelsStatus != http.StatusOK {
		t.Fatalf("models = %d/%q", modelsStatus, modelsBody)
	}
	var modelList struct {
		Object string `json:"object"`
		Data   []struct {
			ID         string `json:"id"`
			Object     string `json:"object"`
			OwnedBy    string `json:"owned_by"`
			Permission []any  `json:"permission"`
			Root       string `json:"root"`
			Parent     any    `json:"parent"`
		} `json:"data"`
	}
	if json.Unmarshal([]byte(modelsBody), &modelList) != nil ||
		modelList.Object != "list" || len(modelList.Data) != 1 ||
		modelList.Data[0].ID != gatewayHarnessHostModel ||
		modelList.Data[0].Object != "model" ||
		modelList.Data[0].OwnedBy != "w8ro" ||
		len(modelList.Data[0].Permission) != 0 ||
		modelList.Data[0].Root != gatewayHarnessHostModel ||
		modelList.Data[0].Parent != nil {
		t.Fatalf("model list shape = %#v", modelList)
	}

	mgmtWireKey := readTestManagementWireKey(t, runtime.repository)
	platformActivationStatus, _ := gatewayHarnessRequestWithStatus(
		t,
		client,
		gatewayAddress,
		http.MethodPut,
		"/internal/v1/active-account",
		`{"account_id":"`+account.ID.String()+`"}`,
		gatewayHarnessKey,
	)
	if platformActivationStatus != http.StatusUnauthorized {
		t.Fatalf("platform key activation = %d, want 401", platformActivationStatus)
	}

	activationStatus, activationBody := gatewayHarnessRequestWithStatus(
		t,
		client,
		gatewayAddress,
		http.MethodPut,
		"/internal/v1/active-account",
		`{"account_id":"`+account.ID.String()+`"}`,
		mgmtWireKey,
	)
	evidence.WriteString(activationBody)
	if activationStatus != http.StatusOK || activationBody != "{\"status\":\"ok\"}\n" {
		t.Fatalf("activation = %d/%q", activationStatus, activationBody)
	}
	invalidControlStatus, invalidControlBody := gatewayHarnessRequestWithStatus(
		t,
		client,
		gatewayAddress,
		http.MethodPut,
		"/internal/v1/active-account",
		`{"account_id":"`+account.ID.String()+`","extra":true}`,
		mgmtWireKey,
	)
	evidence.WriteString(invalidControlBody)
	if invalidControlStatus != http.StatusBadRequest ||
		invalidControlBody != "{\"error\":\"gateway_invalid_request\"}\n" {
		t.Fatalf("bounded internal control = %d/%q", invalidControlStatus, invalidControlBody)
	}

	nonStreamStatus, nonStreamBody := gatewayHarnessRequestWithStatus(
		t,
		client,
		gatewayAddress,
		http.MethodPost,
		"/v1/chat/completions",
		`{"model":"`+gatewayHarnessHostModel+
			`","messages":[{"role":"user","content":"hello"}],"stream":false}`,
		gatewayHarnessKey,
	)
	evidence.WriteString(nonStreamBody)
	if nonStreamStatus != http.StatusOK ||
		!strings.Contains(nonStreamBody, `"content":"firstsecond"`) ||
		!strings.Contains(nonStreamBody, `"finish_reason":"stop"`) {
		t.Fatalf("non-stream = %d/%q", nonStreamStatus, nonStreamBody)
	}

	streamStatus, streamBody := gatewayHarnessRequestWithStatus(
		t,
		client,
		gatewayAddress,
		http.MethodPost,
		"/v1/chat/completions",
		`{"model":"`+gatewayHarnessHostModel+
			`","messages":[{"role":"user","content":"hello"}],"stream":true}`,
		gatewayHarnessKey,
	)
	evidence.WriteString(streamBody)
	firstIndex := strings.Index(streamBody, `"content":"first"`)
	secondIndex := strings.Index(streamBody, `"content":"second"`)
	if streamStatus != http.StatusOK || firstIndex < 0 || secondIndex <= firstIndex ||
		!strings.HasSuffix(streamBody, "data: [DONE]\n\n") {
		t.Fatalf("stream = %d/%q", streamStatus, streamBody)
	}

	toolStatus, toolBody := gatewayHarnessRequestWithStatus(
		t,
		client,
		gatewayAddress,
		http.MethodPost,
		"/v1/chat/completions",
		`{"model":"`+gatewayHarnessHostModel+`","messages":[{"role":"user",`+
			`"content":"weather"}],"tools":[{"type":"function","function":{`+
			`"name":"lookup_weather","parameters":{"type":"object","properties":{`+
			`"city":{"type":"string"}},"required":["city"]}}}],"stream":false}`,
		gatewayHarnessKey,
	)
	evidence.WriteString(toolBody)
	if toolStatus != http.StatusOK {
		t.Fatalf("tool call = %d/%q", toolStatus, toolBody)
	}
	var toolResponse struct {
		Choices []struct {
			Message struct {
				ToolCalls []struct {
					ID       string `json:"id"`
					Type     string `json:"type"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
	}
	if json.Unmarshal([]byte(toolBody), &toolResponse) != nil ||
		len(toolResponse.Choices) != 1 ||
		len(toolResponse.Choices[0].Message.ToolCalls) != 1 {
		t.Fatalf("tool response shape = %q", toolBody)
	}
	call := toolResponse.Choices[0].Message.ToolCalls[0]
	if call.ID == "" || call.Type != "function" ||
		call.Function.Name != "lookup_weather" ||
		call.Function.Arguments != `{"city":"Istanbul"}` {
		t.Fatalf("tool call = %#v", call)
	}
	followUp, err := json.Marshal(map[string]any{
		"model": gatewayHarnessHostModel,
		"messages": []any{
			map[string]any{"role": "user", "content": "weather"},
			map[string]any{
				"role": "assistant", "content": nil,
				"tool_calls": []any{map[string]any{
					"id": call.ID, "type": "function",
					"function": map[string]any{
						"name": call.Function.Name, "arguments": call.Function.Arguments,
					},
				}},
			},
			map[string]any{
				"role": "tool", "tool_call_id": call.ID, "content": "sunny",
			},
		},
		"tools": []any{map[string]any{
			"type": "function",
			"function": map[string]any{
				"name": "lookup_weather",
				"parameters": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"city": map[string]any{"type": "string"},
					},
					"required": []any{"city"},
				},
			},
		}},
		"stream": false,
	})
	if err != nil {
		t.Fatal(err)
	}
	toolResultStatus, toolResultBody := gatewayHarnessRequestWithStatus(
		t,
		client,
		gatewayAddress,
		http.MethodPost,
		"/v1/chat/completions",
		string(followUp),
		gatewayHarnessKey,
	)
	clear(followUp)
	evidence.WriteString(toolResultBody)
	if toolResultStatus != http.StatusOK ||
		!strings.Contains(toolResultBody, `"content":"tool-result-accepted"`) {
		t.Fatalf("tool result = %d/%q", toolResultStatus, toolResultBody)
	}
	secondRuntime, err := composeGatewayServe(gatewayCompositionInput{
		ctx:                       context.Background(),
		home:                      home,
		profiles:                  profiles,
		roundTripper:              transport,
		entropy:                   strings.NewReader(strings.Repeat("F", 4096)),
		clock:                     fixtureClock,
		serverFactory:             listenerHarness.newServer,
		clientPresentationFactory: providers.Assemble,
	})
	if err != nil {
		t.Fatal(err)
	}
	var conflictOutput bytes.Buffer
	conflictCode := runGatewayCommand(
		[]string{"serve"},
		&conflictOutput,
		&gatewayCLIFakeComposer{service: secondRuntime},
	)
	if conflictCode != 1 ||
		conflictOutput.String() != "w8ro: gateway_bind_conflict\n" {
		t.Fatalf(
			"second gateway result = %d/%q",
			conflictCode,
			conflictOutput.String(),
		)
	}
	if factoryCalls, listenCalls := listenerHarness.counts(); factoryCalls != 2 || listenCalls != 2 {
		t.Fatalf(
			"harness ownership calls = factory:%d listen:%d",
			factoryCalls,
			listenCalls,
		)
	}

	for _, sentinel := range []string{
		gatewayHarnessKey,
		gatewayHarnessRefreshToken,
		gatewayHarnessAccessToken,
		"SENTINEL_CLIENT_ID",
		"SENTINEL_CLIENT_SECRET",
		"SENTINEL_TOOL_SIGNATURE",
	} {
		if strings.Contains(evidence.String(), sentinel) {
			t.Fatalf("gateway response evidence leaked sentinel class %q", sentinel)
		}
	}

	cancel()
	select {
	case err := <-serveResult:
		if err != nil {
			t.Fatalf("graceful serve result = %v", err)
		}
		serveStopped = true
	case <-time.After(8 * time.Second):
		t.Fatal("gateway serve did not join after cancellation")
	}
	transport.mu.Lock()
	defer transport.mu.Unlock()
	if transport.tokenCalls != 1 || transport.projectCalls != 1 ||
		transport.executionCalls != 4 {
		t.Fatalf(
			"upstream calls = token:%d project:%d execution:%d",
			transport.tokenCalls,
			transport.projectCalls,
			transport.executionCalls,
		)
	}
}

func seedGatewayHarnessStateAndCatalog(
	t testing.TB,
	home string,
	includePlatformKey bool,
	modelVariants ...models.ServingVariant,
) accounts.Account {
	t.Helper()
	if err := os.Mkdir(filepath.Join(home, config.StateDirName), 0o700); err != nil {
		t.Fatal(err)
	}
	registration, err := googlegemini.NewRegistration()
	if err != nil {
		t.Fatal(err)
	}
	registry := validatedProviderRegistry([]app.ProviderRegistration{registration})
	stateRepository, err := composeStateRepository(home, registry)
	if err != nil {
		t.Fatal(err)
	}
	providerID, _ := accounts.ParseProviderID("google-gemini")
	kind, _ := accounts.ParseAccountKind("personal")
	scope, _ := accounts.ParseScopeKey("personal")
	identity, _ := accounts.ParseProviderIdentityKey("sentinel-harness-subject")
	accountID, _ := accounts.DeriveAccountID(providerID, kind, identity, scope)
	label, _ := accounts.ParseDisplayLabel("Sentinel Harness")
	generation, _ := accounts.NewGeneration(1)
	timestamp, _ := accounts.ParseTimestamp("2026-07-27T10:00:00Z")
	account := accounts.Account{
		ID:                   accountID,
		ProviderID:           providerID,
		Kind:                 kind,
		ScopeKey:             scope,
		DisplayLabel:         label,
		AuthenticationState:  accounts.AuthenticationReady,
		SetupState:           accounts.SetupReady,
		CredentialGeneration: generation,
		CreatedAt:            timestamp,
		UpdatedAt:            timestamp,
	}
	credential, err := googlegemini.NewCredential(
		kind,
		identity,
		[]byte(gatewayHarnessRefreshToken),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer credential.Dispose()
	request := app.CommitRequest{
		Accounts: []app.StateAccount{{Account: account, Credential: credential}},
		AccountGenerationPreconditions: []app.AccountGenerationPrecondition{{
			AccountID: account.ID, ExpectedPresence: false,
		}},
	}
	var key *app.PlatformGatewayKey
	if includePlatformKey {
		platformIDs, platformErr := registeredGatewayPlatformIDs()
		if platformErr != nil || len(platformIDs) == 0 {
			t.Fatal("could not resolve registered gateway platforms")
		}
		platformID := platformIDs[0]
		key, err = app.NewPlatformGatewayKey([]byte(gatewayHarnessKey))
		if err != nil {
			t.Fatal(err)
		}
		defer key.Dispose()
		request.PlatformCredentials = []app.PlatformCredential{{
			PlatformID: platformID, GatewayKey: key, Generation: generation,
		}}
		request.PlatformGenerationPreconditions = []app.PlatformGenerationPrecondition{{
			PlatformID: platformID, ExpectedPresence: false,
		}}
	}
	commitCtx, cancel := testDeadlineContext(t)
	result, err := stateRepository.Commit(commitCtx, request)
	cancel()
	if err != nil {
		t.Fatal(err)
	}
	disposeGatewayStateSnapshot(&result.Snapshot)

	catalogRepository, _, err := composeGatewayRepositories(home, stateRepository)
	if err != nil {
		t.Fatal(err)
	}
	owner, err := corecatalog.NewOwner(providerID, account.ID, kind, scope)
	if err != nil {
		t.Fatal(err)
	}
	if len(modelVariants) == 0 {
		modelVariants = []models.ServingVariant{gatewayHarnessVariant(t, gatewayHarnessHostModel)}
	}
	variants, err := models.NewServingVariants(modelVariants)
	if err != nil {
		t.Fatal(err)
	}
	catalogValue, err := corecatalog.NewSnapshot(
		owner,
		generation,
		timestamp,
		models.FreshnessFresh,
		variants,
	)
	if err != nil {
		t.Fatal(err)
	}
	provenanceTransition, err := app.NewCatalogAuthoritativeDiscoveryTransition(
		registration.ModelCatalogSemanticRevision,
	)
	if err != nil {
		t.Fatal(err)
	}
	catalogCtx, catalogCancel := testDeadlineContext(t)
	_, err = catalogRepository.Commit(catalogCtx, app.CatalogCommitRequest{
		ExpectedRevision: 0,
		Snapshot:         catalogValue,
		Provenance:       provenanceTransition,
		OwnerPreconditions: []app.CatalogOwnerPrecondition{{
			Owner: owner, ExpectedPresence: false,
		}},
	})
	catalogCancel()
	if err != nil {
		t.Fatal(err)
	}
	return account
}

func testDeadlineBudget(t testing.TB) time.Duration {
	if holder, ok := t.(interface{ Deadline() (time.Time, bool) }); ok {
		if deadline, hasDeadline := holder.Deadline(); hasDeadline {
			if remaining := time.Until(deadline); remaining > 0 {
				return remaining
			}
		}
	}
	return time.Hour
}

func testDeadlineContext(t testing.TB) (context.Context, context.CancelFunc) {
	return context.WithTimeout(t.Context(), testDeadlineBudget(t))
}

func gatewayHarnessHome(t testing.TB) string {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	temporary, err := os.MkdirTemp(home, ".w8ro-gateway-harness-")
	if err != nil {
		t.Fatal(err)
	}
	absolute, err := filepath.Abs(temporary)
	if err != nil {
		_ = os.RemoveAll(temporary)
		t.Fatal(err)
	}
	if err := os.Chmod(absolute, 0o700); err != nil {
		_ = os.RemoveAll(absolute)
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(absolute); err != nil {
			t.Error(err)
		}
	})
	return absolute
}

func gatewayHarnessProfiles(t testing.TB) *providers.BoundProfiles {
	t.Helper()
	profiles := profilesFromSentinelValues(t, map[string][]byte{"client_id": []byte("SENTINEL_CLIENT_ID"), "client_secret": []byte("SENTINEL_CLIENT_SECRET")})
	return profiles
}

// gatewayHealthBody renders the exact /healthz body the composed gateway
// produces for a lifecycle state and compatibility diagnostics pair.
func gatewayHealthBody(status string, serving bool, floor uint64, compatibilityState string) string {
	return "{\"status\":\"" + status + "\",\"serving\":" + strconv.FormatBool(serving) +
		",\"compatibility_revision_floor\":" + strconv.FormatUint(floor, 10) +
		",\"compatibility_state\":\"" + compatibilityState + "\"" +
		",\"version\":\"" + version.Product() + "\"" +
		",\"revision\":\"" + version.Revision() + "\"}\n"
}

func newTestGatewayHTTPClient(t testing.TB, timeout time.Duration) *http.Client {
	t.Helper()
	transport := &http.Transport{DisableKeepAlives: true}
	client := &http.Client{
		Timeout:   timeout,
		Transport: transport,
	}
	t.Cleanup(client.CloseIdleConnections)
	return client
}

func waitForGatewayReady(
	t testing.TB,
	client *http.Client,
	address string,
) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		request, _ := http.NewRequest(
			http.MethodGet,
			"http://"+address+"/healthz",
			nil,
		)
		response, err := client.Do(request)
		if err == nil {
			body, _ := io.ReadAll(response.Body)
			_ = response.Body.Close()
			if response.StatusCode == http.StatusOK &&
				string(body) == gatewayHealthBody("ready", true, 0, "baseline") {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("gateway did not become ready")
}

func gatewayHarnessRequest(
	t *testing.T,
	client *http.Client,
	address string,
	method string,
	path string,
	body string,
	key string,
) string {
	t.Helper()
	_, result := gatewayHarnessRequestWithStatus(
		t,
		client,
		address,
		method,
		path,
		body,
		key,
	)
	return result
}

func gatewayHarnessRequestWithStatus(
	t *testing.T,
	client *http.Client,
	address string,
	method string,
	path string,
	body string,
	key string,
) (int, string) {
	t.Helper()
	request, err := http.NewRequest(
		method,
		"http://"+address+path,
		strings.NewReader(body),
	)
	if err != nil {
		t.Fatal(err)
	}
	if key != "" {
		request.Header.Set("Authorization", "Bearer "+key)
	}
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	value, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, string(value)
}

// The first Err call is Serve's entry validation. Any later use is after
// MarkReady and before presentation starts; both Err and Done are covered so
// the injection does not depend on how presentation derives its child context.
type cancelAtPresentationContext struct {
	context.Context
	calls      atomic.Int32
	once       sync.Once
	atBoundary func()
}

func (ctx *cancelAtPresentationContext) Err() error {
	if ctx.calls.Add(1) > 1 {
		ctx.once.Do(ctx.atBoundary)
	}
	return ctx.Context.Err()
}
func (ctx *cancelAtPresentationContext) Done() <-chan struct{} {
	ctx.once.Do(ctx.atBoundary)
	return ctx.Context.Done()
}

type gatewayCloseErrorListener struct {
	net.Listener
	closed *atomic.Bool
}

func (listener gatewayCloseErrorListener) Close() error {
	err := listener.Listener.Close()
	listener.closed.Store(true)
	if err != nil {
		return err
	}
	return errors.New("SENTINEL_LISTENER_CLOSE_FAILURE")
}

func TestGatewayServePresentationCancellationAndFailures(t *testing.T) {
	for _, scenario := range []string{"before presentation", "after presentation", "invalid presentation", "cleanup failure", "without presentation"} {
		t.Run(scenario, func(t *testing.T) {
			profiles := gatewayHarnessProfiles(t)
			defer profiles.Dispose()
			home := gatewayHarnessHome(t)
			seedGatewayHarnessStateAndCatalog(t, home, true)
			harness := newGatewayHarnessListener()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var closeObserved atomic.Bool
			factory := func(credentials gateway.GatewayCredentialProvider, accounts gateway.ActiveAccountAccessor, activator gateway.AccountActivator, resolver gateway.HostModelResolver, lists gateway.ModelListResolver, execution gateway.ChatExecution) (*gateway.Server, error) {
				return gateway.NewServer(credentials, accounts, activator, resolver, lists, execution, func(network, address string) (net.Listener, error) {
					listener, err := harness.listen(network, address)
					if err != nil {
						return nil, err
					}
					if scenario == "invalid presentation" {
						cancel()
					}
					if scenario == "cleanup failure" {
						return gatewayCloseErrorListener{listener, &closeObserved}, nil
					}
					return listener, nil
				})
			}
			runtime, err := composeGatewayServe(gatewayCompositionInput{
				ctx: context.Background(), home: home, profiles: profiles,
				roundTripper: &gatewayHarnessRoundTripper{}, entropy: strings.NewReader(strings.Repeat("E", 4096)),
				clock: func() time.Time { return time.Date(2026, 7, 27, 10, 0, 0, 0, time.UTC) }, serverFactory: factory,
				clientPresentationFactory: providers.Assemble,
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { runtime.shutdownServer(); runtime.dispose() })
			lifecycle := &gatewayClientPresentationLifecycle{
				providers: []gatewayProviderPresentationState{{
					descriptor: clientPresentationTargetDescriptor(t),
					update:     func(context.Context) (uint64, bool) { return 0, false },
				}},
				now: time.Now, logger: newServiceLogger(nil),
				loadState:      func(context.Context) (app.StateSnapshot, error) { return app.StateSnapshot{}, nil },
				loadCatalog:    func(context.Context) (app.CatalogSnapshot, error) { return app.CatalogSnapshot{}, nil },
				loadQuota:      func(context.Context) (app.QuotaSnapshot, error) { return app.QuotaSnapshot{}, nil },
				refreshCatalog: func(context.Context, accounts.AccountID) error { return nil },
				refreshQuota:   func(context.Context, accounts.AccountID) error { return nil },
				wait: func(context.Context, time.Duration, <-chan struct{}, func(context.Context)) bool {
					cancel()
					return false
				},
			}
			runtime.clientPresentationLifecycle = lifecycle
			if scenario == "without presentation" {
				runtime.clientPresentationLifecycle = nil
			}
			if scenario == "invalid presentation" {
				lifecycle.loadState = nil
			}
			disposals := 0
			originalDispose := runtime.providerDispose
			runtime.providerDispose = func() { disposals++; originalDispose() }
			var serveCtx context.Context = ctx
			boundaryReached := false
			if scenario != "after presentation" && scenario != "invalid presentation" {
				serveCtx = &cancelAtPresentationContext{Context: ctx, atBoundary: func() {
					address := harness.waitAddress(t)
					response, probeErr := newTestGatewayHTTPClient(t, 3*time.Second).Get("http://" + address + "/healthz")
					if probeErr != nil {
						t.Fatal(probeErr)
					}
					var health struct {
						Status  string `json:"status"`
						Serving bool   `json:"serving"`
					}
					decodeErr := json.NewDecoder(response.Body).Decode(&health)
					response.Body.Close()
					if decodeErr != nil || health.Status != "ready" || !health.Serving {
						t.Fatalf("cancel boundary was not ready: %+v, %v", health, decodeErr)
					}
					boundaryReached = true
					cancel()
				}}
			}
			err = runtime.Serve(serveCtx)
			wantFailure := scenario == "invalid presentation" || scenario == "cleanup failure"
			if wantFailure {
				if !errors.Is(err, errGatewayComposition) {
					t.Fatalf("real failure was masked by cancellation: %v", err)
				}
			} else if err != nil {
				t.Fatalf("normal cancellation returned %v", err)
			}
			if scenario != "after presentation" && scenario != "invalid presentation" && !boundaryReached {
				t.Fatal("cancel boundary was not exercised")
			}
			if scenario == "cleanup failure" && !closeObserved.Load() {
				t.Fatal("cleanup fault was not exercised")
			}
			if ctx.Err() != context.Canceled {
				t.Fatal("cancellation was not exercised")
			}
			if lifecycle.done != nil {
				select {
				case <-lifecycle.done:
				default:
					t.Fatal("presentation did not join")
				}
			}
			if runtime.clientPresentationLifecycle != nil && !lifecycle.stopped {
				t.Fatal("presentation was not stopped")
			}
			runtime.dispose()
			if disposals != 1 {
				t.Fatalf("provider disposal count = %d", disposals)
			}
			if waitErr := runtime.server.Wait(); waitErr != nil {
				t.Fatalf("server did not join cleanly: %v", waitErr)
			}
		})
	}
}

type lockedLogBuffer struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	written chan struct{}
}

func newLockedLogBuffer() *lockedLogBuffer {
	return &lockedLogBuffer{written: make(chan struct{}, 16)}
}

func (b *lockedLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	n, err := b.buf.Write(p)
	b.mu.Unlock()
	if b.written != nil {
		select {
		case b.written <- struct{}{}:
		default:
		}
	}
	return n, err
}

func (b *lockedLogBuffer) waitWrites(t *testing.T, count int) {
	t.Helper()
	for range count {
		select {
		case <-b.written:
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for %d log writes; got %q", count, b.String())
		}
	}
}

func (b *lockedLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type cmdBlockingLogWriter struct {
	started chan struct{}
	once    sync.Once
	release chan struct{}
}

func (w *cmdBlockingLogWriter) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.started) })
	<-w.release
	return len(p), nil
}

func TestGatewayBackgroundGoroutinePanicsKeepServingAndJoinCleanly(t *testing.T) {
	sentinels := []string{
		"SENTINEL_ACCESS_TOKEN",
		"SENTINEL_PLATFORM_KEY",
		"SENTINEL_API_KEY",
		"sentinel-user@example.invalid",
		"/Users/sentinel/private/state.json",
		"SENTINEL_PROVIDER_BODY",
		"SENTINEL_BG_PANIC_SECRET",
	}
	secretErr := errors.New(strings.Join(sentinels, " "))

	profiles := gatewayHarnessProfiles(t)
	defer profiles.Dispose()
	home := gatewayHarnessHome(t)
	seedGatewayHarnessStateAndCatalog(t, home, true)
	harness := newGatewayHarnessListener()
	logBuf := newLockedLogBuffer()
	logger := newServiceLogger(logBuf)

	var presentationCalls atomic.Int32
	var updateCalls atomic.Int32
	presentationPanicked := make(chan struct{})
	updatePanicked := make(chan struct{})

	factory := func(
		credentials gateway.GatewayCredentialProvider,
		accounts gateway.ActiveAccountAccessor,
		activator gateway.AccountActivator,
		resolver gateway.HostModelResolver,
		lists gateway.ModelListResolver,
		execution gateway.ChatExecution,
	) (*gateway.Server, error) {
		return gateway.NewServer(credentials, accounts, activator, resolver, lists, execution, harness.listen)
	}
	runtime, err := composeGatewayServe(gatewayCompositionInput{
		ctx:                       context.Background(),
		home:                      home,
		profiles:                  profiles,
		roundTripper:              &gatewayHarnessRoundTripper{},
		entropy:                   strings.NewReader(strings.Repeat("E", 4096)),
		clock:                     func() time.Time { return time.Date(2026, 7, 27, 10, 0, 0, 0, time.UTC) },
		logger:                    logger,
		serverFactory:             factory,
		clientPresentationFactory: providers.Assemble,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { runtime.shutdownServer(); runtime.dispose() })

	presentationLifecycle := &gatewayClientPresentationLifecycle{
		providers: []gatewayProviderPresentationState{{
			descriptor: clientPresentationTargetDescriptor(t),
			update: func(context.Context) (uint64, bool) {
				presentationCalls.Add(1)
				defer close(presentationPanicked)
				panic(secretErr)
			},
		}},
		now:            time.Now,
		logger:         logger,
		loadState:      func(context.Context) (app.StateSnapshot, error) { return app.StateSnapshot{}, nil },
		loadCatalog:    func(context.Context) (app.CatalogSnapshot, error) { return app.CatalogSnapshot{}, nil },
		loadQuota:      func(context.Context) (app.QuotaSnapshot, error) { return app.QuotaSnapshot{}, nil },
		refreshCatalog: func(context.Context, accounts.AccountID) error { return nil },
		refreshQuota:   func(context.Context, accounts.AccountID) error { return nil },
		wait:           func(context.Context, time.Duration, <-chan struct{}, func(context.Context)) bool { return false },
	}
	updateLifecycle, ok := newGatewayUpdateNoticeLifecycle(
		func(context.Context) time.Duration {
			updateCalls.Add(1)
			defer close(updatePanicked)
			panic(secretErr)
		},
		func(context.Context, time.Duration) bool { return false },
		logger,
	)
	if !ok {
		t.Fatal("update notice lifecycle rejected")
	}
	runtime.clientPresentationLifecycle = presentationLifecycle
	runtime.updateNoticeLifecycle = updateLifecycle

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	serveErrCh := make(chan error, 1)
	go func() {
		serveErrCh <- runtime.Serve(ctx)
	}()

	address := harness.waitAddress(t)
	select {
	case <-presentationPanicked:
	case <-time.After(3 * time.Second):
		t.Fatal("presentation goroutine did not run")
	}
	select {
	case <-updatePanicked:
	case <-time.After(3 * time.Second):
		t.Fatal("update notice goroutine did not run")
	}

	// Both background goroutines must exit cleanly without restarting.
	select {
	case <-presentationLifecycle.done:
	case <-time.After(3 * time.Second):
		t.Fatal("presentation goroutine did not exit after panic")
	}
	select {
	case <-updateLifecycle.done:
	case <-time.After(3 * time.Second):
		t.Fatal("update notice goroutine did not exit after panic")
	}

	// HTTP serving must continue unaffected.
	resp, probeErr := newTestGatewayHTTPClient(t, 3*time.Second).Get("http://" + address + "/healthz")
	if probeErr != nil {
		t.Fatalf("HTTP /healthz failed after background panics: %v", probeErr)
	}
	var health struct {
		Status  string `json:"status"`
		Serving bool   `json:"serving"`
	}
	decodeErr := json.NewDecoder(resp.Body).Decode(&health)
	_ = resp.Body.Close()
	if decodeErr != nil || resp.StatusCode != http.StatusOK || health.Status != "ready" || !health.Serving {
		t.Fatalf("/healthz after background panics = status:%d health:%+v err:%v", resp.StatusCode, health, decodeErr)
	}

	// Clean cancellation must join Shutdown without hanging.
	cancel()
	select {
	case serveErr := <-serveErrCh:
		if serveErr != nil {
			t.Fatalf("Serve returned error on clean shutdown: %v", serveErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve shutdown deadlocked after background goroutine panics")
	}

	if presentationCalls.Load() != 1 || updateCalls.Load() != 1 {
		t.Fatalf("background goroutines restarted: presentation=%d update=%d", presentationCalls.Load(), updateCalls.Load())
	}

	logBuf.waitWrites(t, 2)
	output := logBuf.String()
	lines := strings.Split(strings.TrimSpace(output), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 panic log lines, got %d: %q", len(lines), output)
	}
	if !strings.Contains(output, "level=ERROR msg=gateway_presentation_panic component=client_presentation") {
		t.Fatalf("missing presentation panic log: %s", output)
	}
	if !strings.Contains(output, "level=ERROR msg=gateway_update_notice_panic component=update_notice") {
		t.Fatalf("missing update notice panic log: %s", output)
	}
	for _, secret := range sentinels {
		if strings.Contains(output, secret) {
			t.Fatalf("log leaked sentinel %q: %s", secret, output)
		}
	}
}

func TestGatewayShutdownLogsErrorWithoutLeakingSecrets(t *testing.T) {
	profiles := gatewayHarnessProfiles(t)
	defer profiles.Dispose()
	home := gatewayHarnessHome(t)
	seedGatewayHarnessStateAndCatalog(t, home, true)
	harness := newGatewayHarnessListener()
	var closeObserved atomic.Bool
	logBuf := &lockedLogBuffer{}
	logger := newServiceLogger(logBuf)

	factory := func(
		credentials gateway.GatewayCredentialProvider,
		accounts gateway.ActiveAccountAccessor,
		activator gateway.AccountActivator,
		resolver gateway.HostModelResolver,
		lists gateway.ModelListResolver,
		execution gateway.ChatExecution,
	) (*gateway.Server, error) {
		return gateway.NewServer(credentials, accounts, activator, resolver, lists, execution, func(network, address string) (net.Listener, error) {
			listener, err := harness.listen(network, address)
			if err != nil {
				return nil, err
			}
			return gatewayCloseErrorListener{listener, &closeObserved}, nil
		})
	}
	runtime, err := composeGatewayServe(gatewayCompositionInput{
		ctx:                       context.Background(),
		home:                      home,
		profiles:                  profiles,
		roundTripper:              &gatewayHarnessRoundTripper{},
		entropy:                   strings.NewReader(strings.Repeat("E", 4096)),
		clock:                     func() time.Time { return time.Date(2026, 7, 27, 10, 0, 0, 0, time.UTC) },
		logger:                    logger,
		serverFactory:             factory,
		clientPresentationFactory: providers.Assemble,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { runtime.shutdownServer(); runtime.dispose() })
	runtime.clientPresentationLifecycle = nil

	ctx, cancel := context.WithCancel(context.Background())
	serveErrCh := make(chan error, 1)
	go func() {
		serveErrCh <- runtime.Serve(ctx)
	}()
	_ = harness.waitAddress(t)
	cancel()
	select {
	case serveErr := <-serveErrCh:
		if !errors.Is(serveErr, errGatewayComposition) {
			t.Fatalf("Serve error = %v, want errGatewayComposition", serveErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not finish")
	}
	if !closeObserved.Load() {
		t.Fatal("close fault was not exercised")
	}
	output := logBuf.String()
	if !strings.Contains(output, "level=ERROR msg=gateway_shutdown_error component=gateway_runtime stage=server_shutdown") {
		t.Fatalf("missing gateway_shutdown_error log: %q", output)
	}
	if strings.Contains(output, "SENTINEL") {
		t.Fatalf("shutdown log leaked sentinel: %q", output)
	}
}

func TestGatewayPresentationBlockedLogWriterDoesNotBlockStop(t *testing.T) {
	writer := &cmdBlockingLogWriter{started: make(chan struct{}), release: make(chan struct{})}
	defer close(writer.release)

	lifecycle := &gatewayClientPresentationLifecycle{
		providers: []gatewayProviderPresentationState{{
			descriptor: clientPresentationTargetDescriptor(t),
			update: func(context.Context) (uint64, bool) {
				panic("SENTINEL_PRESENTATION_PANIC")
			},
		}},
		now:            time.Now,
		logger:         newServiceLogger(writer),
		loadState:      func(context.Context) (app.StateSnapshot, error) { return app.StateSnapshot{}, nil },
		loadCatalog:    func(context.Context) (app.CatalogSnapshot, error) { return app.CatalogSnapshot{}, nil },
		loadQuota:      func(context.Context) (app.QuotaSnapshot, error) { return app.QuotaSnapshot{}, nil },
		refreshCatalog: func(context.Context, accounts.AccountID) error { return nil },
		refreshQuota:   func(context.Context, accounts.AccountID) error { return nil },
		wait:           func(context.Context, time.Duration, <-chan struct{}, func(context.Context)) bool { return false },
	}
	if !lifecycle.start(context.Background()) {
		t.Fatal("presentation lifecycle did not start")
	}
	select {
	case <-writer.started:
	case <-time.After(2 * time.Second):
		t.Fatal("presentation panic log write did not start")
	}
	stopDone := make(chan struct{})
	go func() {
		lifecycle.stop()
		close(stopDone)
	}()
	select {
	case <-stopDone:
	case <-time.After(2 * time.Second):
		t.Fatal("presentation stop blocked behind log write")
	}
}
