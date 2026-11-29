package gateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/core/models"
	corerouter "github.com/abenzerps/w8ro/internal/core/router"
	"github.com/abenzerps/w8ro/internal/platforms"
)

const controlTestKey = "control-test-key"

var (
	controlManagementKeyRaw  = bytes.Repeat([]byte{0x5a}, 32)
	controlManagementWireKey = base64.RawURLEncoding.EncodeToString(controlManagementKeyRaw)
)

type controlKeyProvider struct {
	mu           sync.Mutex
	key          []byte
	keys         [][]byte
	mgmtKey      []byte
	slots        int
	err          error
	calls        int
	lastCreds    GatewayCredentials
	lastReturned [][]byte
}

func (provider *controlKeyProvider) GatewayKeySlots() int {
	provider.mu.Lock()
	defer provider.mu.Unlock()
	if provider.slots > 0 {
		return provider.slots
	}
	if provider.keys != nil {
		return len(provider.keys)
	}
	return 1
}

func (provider *controlKeyProvider) CurrentGatewayCredentials(context.Context) (GatewayCredentials, error) {
	provider.mu.Lock()
	defer provider.mu.Unlock()
	provider.calls++
	keys := provider.keys
	if keys == nil {
		keys = [][]byte{provider.key}
	}
	cloned := make([][]byte, len(keys))
	for index := range keys {
		if keys[index] != nil {
			cloned[index] = bytes.Clone(keys[index])
		}
	}
	defer clearGatewayKeyCandidates(cloned)

	mgmt := bytes.Clone(provider.mgmtKey)
	if mgmt == nil {
		mgmt = bytes.Clone(controlManagementKeyRaw)
	}
	defer clear(mgmt)

	creds, buildErr := NewGatewayCredentials(cloned, nil, mgmt)
	if buildErr != nil {
		provider.lastCreds = GatewayCredentials{}
		provider.lastReturned = nil
		if provider.err != nil {
			return GatewayCredentials{}, provider.err
		}
		return GatewayCredentials{}, buildErr
	}

	tracked := make([][]byte, 0, len(creds.state.platformKeys)+1)
	for _, slotKey := range creds.state.platformKeys {
		if slotKey != nil {
			tracked = append(tracked, slotKey)
		}
	}
	if creds.state.managementKey != nil {
		tracked = append(tracked, creds.state.managementKey)
	}
	provider.lastCreds = creds
	provider.lastReturned = tracked
	return creds, provider.err
}

func (provider *controlKeyProvider) set(key string, err error) {
	provider.mu.Lock()
	defer provider.mu.Unlock()
	provider.key = []byte(key)
	provider.keys = nil
	provider.slots = 0
	provider.err = err
}

func (provider *controlKeyProvider) setManagement(key []byte, err error) {
	provider.mu.Lock()
	defer provider.mu.Unlock()
	provider.mgmtKey = bytes.Clone(key)
	provider.err = err
}

func (provider *controlKeyProvider) setCandidates(keys [][]byte, err error) {
	provider.mu.Lock()
	defer provider.mu.Unlock()
	provider.key = nil
	provider.keys = cloneGatewayTestKeys(keys)
	provider.slots = len(keys)
	provider.err = err
}

func (provider *controlKeyProvider) callCount() int {
	provider.mu.Lock()
	defer provider.mu.Unlock()
	return provider.calls
}

func (provider *controlKeyProvider) returnedBufferCleared() bool {
	provider.mu.Lock()
	defer provider.mu.Unlock()
	if provider.lastCreds.state == nil || provider.lastReturned == nil {
		return false
	}
	if !errors.Is(provider.lastCreds.Validate(), ErrCredentialsDisposed) {
		return false
	}
	for _, key := range provider.lastReturned {
		for _, value := range key {
			if value != 0 {
				return false
			}
		}
	}
	return true
}

func cloneGatewayTestKeys(keys [][]byte) [][]byte {
	cloned := make([][]byte, len(keys))
	for index := range keys {
		cloned[index] = append([]byte(nil), keys[index]...)
	}
	return cloned
}

type controlAccountAccessor struct {
	mu       sync.Mutex
	account  accounts.Account
	families []models.FamilyID
	found    bool
	err      error
	calls    int
	ids      []accounts.AccountID
}

func (accessor *controlAccountAccessor) ResolveActiveAccount(
	_ context.Context,
	accountID accounts.AccountID,
) (accounts.Account, bool, error) {
	accessor.mu.Lock()
	defer accessor.mu.Unlock()
	accessor.calls++
	accessor.ids = append(accessor.ids, accountID)
	return accessor.account, accessor.found, accessor.err
}

func (accessor *controlAccountAccessor) callCount() int {
	accessor.mu.Lock()
	defer accessor.mu.Unlock()
	return accessor.calls
}

type controlAccountActivator struct {
	mu       sync.Mutex
	err      error
	calls    int
	accounts []accounts.Account
}

func (activator *controlAccountActivator) ApplyActivation(
	account accounts.Account,
) error {
	activator.mu.Lock()
	defer activator.mu.Unlock()
	activator.calls++
	activator.accounts = append(activator.accounts, account)
	return activator.err
}

func (activator *controlAccountActivator) callCount() int {
	activator.mu.Lock()
	defer activator.mu.Unlock()
	return activator.calls
}

type trackingBody struct {
	reader io.Reader
	reads  int
	closed bool
	err    error
}

type controlObservationExecution struct {
	foundationChatExecution
	mu       sync.Mutex
	snapshot app.ExecutionObservationSnapshot
	calls    int
}

func (execution *controlObservationExecution) ExecutionObservations() app.ExecutionObservationSnapshot {
	execution.mu.Lock()
	defer execution.mu.Unlock()
	execution.calls++
	result := execution.snapshot
	result.Counts = append([]app.ExecutionObservationCount(nil), execution.snapshot.Counts...)
	return result
}

func (execution *controlObservationExecution) callCount() int {
	execution.mu.Lock()
	defer execution.mu.Unlock()
	return execution.calls
}

func (body *trackingBody) Read(buffer []byte) (int, error) {
	body.reads++
	if body.err != nil {
		return 0, body.err
	}
	return body.reader.Read(buffer)
}

func (body *trackingBody) Close() error {
	body.closed = true
	return nil
}

func TestGatewayAuthorizationGateAndHealthBypass(t *testing.T) {
	account, family := controlAccountFixture(t, "control-account-a", false, controlTestTime())
	keys := &controlKeyProvider{key: []byte(controlTestKey)}
	accessor := &controlAccountAccessor{
		account: account, families: []models.FamilyID{family}, found: true,
	}
	activator := &controlAccountActivator{}
	server := controlServer(t, keys, accessor, activator, StatusReady)

	health := serveGateway(server, http.MethodGet, "/healthz", "", nil)
	assertGatewayResponse(t, health, http.StatusOK, "{\"status\":\"ready\",\"serving\":true,\"compatibility_revision_floor\":0,\"compatibility_state\":\"unavailable\",\"version\":\"v0.0.0-dev\",\"revision\":\"dev\"}\n")
	if keys.callCount() != 0 {
		t.Fatal("/healthz consulted the protected key provider")
	}

	tests := []struct {
		name    string
		headers []string
	}{
		{name: "missing"},
		{name: "wrong", headers: []string{"Bearer SENTINEL_WRONG_MANAGEMENT_KEY"}},
		{name: "platform key rejected on internal", headers: []string{"Bearer " + controlTestKey}},
		{name: "scheme case", headers: []string{"bearer " + controlManagementWireKey}},
		{name: "leading whitespace", headers: []string{" Bearer " + controlManagementWireKey}},
		{name: "extra separator", headers: []string{"Bearer  " + controlManagementWireKey}},
		{name: "duplicate", headers: []string{"Bearer " + controlManagementWireKey, "Bearer " + controlManagementWireKey}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			body := &trackingBody{reader: strings.NewReader(validControlBody(account.ID))}
			request := gatewayHTTPRequest(http.MethodPut, "http://"+Address+internalActiveAccountPath, nil)
			request.Body = body
			request.ContentLength = int64(len(validControlBody(account.ID)))
			for _, value := range test.headers {
				request.Header.Add("Authorization", value)
			}
			response := httptest.NewRecorder()
			server.httpServer.Handler.ServeHTTP(response, request)

			assertGatewayResponse(
				t,
				response,
				http.StatusUnauthorized,
				"{\"error\":\"gateway_unauthorized\"}\n",
			)
			if body.reads != 0 || body.closed {
				t.Fatal("unauthorized request reached body handling")
			}
			if strings.Contains(response.Body.String(), "SENTINEL") {
				t.Fatal("unauthorized response leaked supplied key material")
			}
		})
	}
	if accessor.callCount() != 0 || activator.callCount() != 0 {
		t.Fatal("unauthorized requests reached account resolution or activation")
	}

	keys.set("", errors.New("SENTINEL_KEY_PROVIDER_FAILURE"))
	unavailableKey := serveControl(server, account.ID, "Bearer "+controlManagementWireKey)
	assertGatewayResponse(
		t,
		unavailableKey,
		http.StatusUnauthorized,
		"{\"error\":\"gateway_unauthorized\"}\n",
	)
	if strings.Contains(unavailableKey.Body.String(), "SENTINEL") {
		t.Fatal("key provider error leaked")
	}

	rotatedMgmtRaw := bytes.Repeat([]byte{0x6b}, 32)
	rotatedMgmtWire := base64.RawURLEncoding.EncodeToString(rotatedMgmtRaw)
	keys.set(controlTestKey, nil)
	keys.setManagement(rotatedMgmtRaw, nil)
	oldKey := serveControl(server, account.ID, "Bearer "+controlManagementWireKey)
	assertGatewayResponse(t, oldKey, http.StatusUnauthorized, "{\"error\":\"gateway_unauthorized\"}\n")
	newKey := serveControl(server, account.ID, "Bearer "+rotatedMgmtWire)
	assertGatewayResponse(t, newKey, http.StatusOK, "{\"status\":\"ok\"}\n")
	if !keys.returnedBufferCleared() {
		t.Fatal("gateway did not clear the caller-owned key copy")
	}
	if accessor.callCount() != 1 || activator.callCount() != 1 {
		t.Fatal("rotated current key did not authorize exactly one handler execution")
	}
}

func TestGatewayAuthorizationAcceptsEveryRegisteredPlatformKeyAndRejectsWrongUnknownAndRotated(t *testing.T) {
	registry, err := platforms.NewRegistry("")
	if err != nil {
		t.Fatal(err)
	}
	descriptors := registry.Descriptors()
	if len(descriptors) < 2 {
		t.Fatalf("registered platform count = %d, want at least 2", len(descriptors))
	}
	candidates := make([][]byte, len(descriptors))
	for index, descriptor := range descriptors {
		candidates[index] = []byte("SENTINEL_" + descriptor.ID + "_GATEWAY_KEY_123")
	}
	keys := &controlKeyProvider{keys: cloneGatewayTestKeys(candidates), slots: len(candidates)}
	account, family := controlAccountFixture(t, "multi-platform-account", false, controlTestTime())
	accessor := &controlAccountAccessor{
		account: account, families: []models.FamilyID{family}, found: true,
	}
	server := controlServer(t, keys, accessor, &controlAccountActivator{}, StatusReady)

	for index, key := range candidates {
		response := serveGateway(server, http.MethodGet, modelsPath, "", []string{"Bearer " + string(key)})
		if response.Code != http.StatusOK {
			t.Fatalf("client models with platform %s key = %d, want 200", descriptors[index].ID, response.Code)
		}
		if strings.Contains(response.Body.String(), descriptors[index].ID) {
			t.Fatal("authorized response leaked the calling platform")
		}
		// Platform keys must never authorize internal control endpoints.
		internalResp := serveControl(server, account.ID, "Bearer "+string(key))
		assertGatewayResponse(
			t, internalResp, http.StatusUnauthorized, "{\"error\":\"gateway_unauthorized\"}\n",
		)
	}
	for _, key := range []string{
		"SENTINEL_WRONG_REGISTERED_PLATFORM_KEY",
		"SENTINEL_UNKNOWN_PLATFORM_GATEWAY_KEY",
	} {
		response := serveGateway(server, http.MethodGet, modelsPath, "", []string{"Bearer " + key})
		if response.Code != http.StatusUnauthorized {
			t.Fatalf("wrong/unknown platform key = %d, want 401", response.Code)
		}
	}

	oldKey := append([]byte(nil), candidates[0]...)
	rotated := cloneGatewayTestKeys(candidates)
	rotated[0] = []byte("SENTINEL_ROTATED_PLATFORM_GATEWAY_KEY")
	keys.setCandidates(rotated, nil)
	oldResponse := serveGateway(server, http.MethodGet, modelsPath, "", []string{"Bearer " + string(oldKey)})
	if oldResponse.Code != http.StatusUnauthorized {
		t.Fatalf("rotated old key = %d, want 401", oldResponse.Code)
	}
	newResponse := serveGateway(server, http.MethodGet, modelsPath, "", []string{"Bearer " + string(rotated[0])})
	if newResponse.Code != http.StatusOK {
		t.Fatalf("rotated new key = %d, want 200", newResponse.Code)
	}
}

func TestGatewayAuthorizationProcessesRegistryWidthWithoutEarlyExit(t *testing.T) {
	registry, err := platforms.NewRegistry("")
	if err != nil {
		t.Fatal(err)
	}
	descriptors := registry.Descriptors()
	if len(descriptors) < 2 {
		t.Fatalf("registered platform count = %d, want at least 2", len(descriptors))
	}
	firstKey := []byte("SENTINEL_FIRST_PLATFORM_GATEWAY_KEY")
	lastKey := []byte("SENTINEL_LAST_PLATFORM_GATEWAY_KEY")
	base := make([][]byte, len(descriptors))
	base[0] = firstKey
	base[len(base)-1] = lastKey
	provider := &controlKeyProvider{keys: cloneGatewayTestKeys(base), slots: len(base)}
	server := controlServer(
		t,
		provider,
		&controlAccountAccessor{},
		&controlAccountActivator{},
		StatusReady,
	)

	tests := []struct {
		name        string
		header      string
		keys        [][]byte
		providerErr error
		want        bool
	}{
		{name: "first slot", header: "Bearer " + string(firstKey), keys: base, want: true},
		{name: "last slot", header: "Bearer " + string(lastKey), keys: base, want: true},
		{
			name: "no candidates", header: "Bearer SENTINEL_NO_PLATFORM_MATCH_KEY",
			keys: make([][]byte, len(descriptors)),
		},
		{
			name: "provider error", header: "Bearer " + string(firstKey), keys: base,
			providerErr: errors.New("SENTINEL_PROVIDER_ERROR"),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			provider.setCandidates(test.keys, test.providerErr)
			request := gatewayHTTPRequest(http.MethodGet, "http://"+Address+modelsPath, nil)
			request.Header.Set("Authorization", test.header)
			result := server.authorize(request)
			if result.authorized != test.want {
				t.Fatalf("authorized = %t, want %t", result.authorized, test.want)
			}
			if result.comparisons != 128 {
				t.Fatalf(
					"comparisons = %d, want accepted client model width 128",
					result.comparisons,
				)
			}
		})
	}
}

func TestGatewayAuthorizationClearsAllReturnedKeyCopiesOnSuccessAndProviderError(t *testing.T) {
	registry, err := platforms.NewRegistry("")
	if err != nil {
		t.Fatal(err)
	}
	descriptors := registry.Descriptors()
	candidates := make([][]byte, len(descriptors))
	for index, descriptor := range descriptors {
		candidates[index] = []byte("SENTINEL_CLEAR_" + descriptor.ID + "_GATEWAY_KEY")
	}
	provider := &controlKeyProvider{keys: cloneGatewayTestKeys(candidates), slots: len(candidates)}
	server := controlServer(
		t,
		provider,
		&controlAccountAccessor{},
		&controlAccountActivator{},
		StatusReady,
	)

	for _, test := range []struct {
		name string
		err  error
	}{
		{name: "success"},
		{name: "provider error", err: errors.New("SENTINEL_PROVIDER_ERROR")},
		{name: "uninitialized", err: ErrCredentialsUninitialized},
	} {
		t.Run(test.name, func(t *testing.T) {
			provider.setCandidates(candidates, test.err)
			request := gatewayHTTPRequest(http.MethodGet, "http://"+Address+modelsPath, nil)
			request.Header.Set("Authorization", "Bearer "+string(candidates[0]))
			_ = server.authorize(request)
			if !provider.returnedBufferCleared() {
				t.Fatal("gateway retained a returned key copy")
			}
		})
	}
}

func TestExecutionObservationsAreStrictAuthenticatedInternalControlOnly(t *testing.T) {
	keys := &controlKeyProvider{key: []byte(controlTestKey)}
	execution := &controlObservationExecution{snapshot: app.ExecutionObservationSnapshot{
		SchemaVersion: app.ExecutionObservationSchemaVersion,
		Counts: []app.ExecutionObservationCount{{
			Kind: app.ExecutionObservationPersonalPostFinish, Fact: app.ExecutionObservationBudgetExhausted,
			Stage: app.ExecutionObservationBoundedStop, Count: 2,
		}},
	}}
	server, err := NewServer(
		keys,
		&foundationAccountAccessor{},
		&foundationAccountActivator{},
		&foundationHostModelResolver{},
		&foundationModelListResolver{},
		execution,
		net.Listen,
	)
	if err != nil || server.MarkReady() != nil {
		t.Fatal("could not prepare observation control server")
	}

	unauthorized := serveGateway(
		server, http.MethodGet, internalExecutionObservationsPath, "", nil,
	)
	assertGatewayResponse(
		t, unauthorized, http.StatusUnauthorized, "{\"error\":\"gateway_unauthorized\"}\n",
	)
	if execution.callCount() != 0 {
		t.Fatal("unauthorized observation request reached the accessor")
	}

	platformRejected := serveGateway(
		server,
		http.MethodGet,
		internalExecutionObservationsPath,
		"",
		[]string{"Bearer " + controlTestKey},
	)
	assertGatewayResponse(
		t, platformRejected, http.StatusUnauthorized, "{\"error\":\"gateway_unauthorized\"}\n",
	)

	authorized := serveGateway(
		server,
		http.MethodGet,
		internalExecutionObservationsPath,
		"",
		[]string{"Bearer " + controlManagementWireKey},
	)
	assertGatewayResponse(
		t,
		authorized,
		http.StatusOK,
		"{\"schema_version\":5,\"counts\":[{\"kind\":\"personal_post_finish\","+
			"\"fact\":\"budget_exhausted\",\"stage\":\"bounded_stop\",\"count\":2}]}\n",
	)
	if execution.callCount() != 1 {
		t.Fatal("authorized observation request did not take one snapshot")
	}

	wrongMethod := serveGateway(
		server,
		http.MethodPost,
		internalExecutionObservationsPath,
		"",
		[]string{"Bearer " + controlManagementWireKey},
	)
	assertGatewayResponse(
		t, wrongMethod, http.StatusMethodNotAllowed, "{\"error\":\"gateway_invalid_request\"}\n",
	)
	if allow := wrongMethod.Header().Get("Allow"); allow != http.MethodGet {
		t.Fatalf("observation Allow = %q", allow)
	}

	query := serveGateway(
		server,
		http.MethodGet,
		internalExecutionObservationsPath+"?sentinel=1",
		"",
		[]string{"Bearer " + controlManagementWireKey},
	)
	assertGatewayResponse(
		t, query, http.StatusBadRequest, "{\"error\":\"gateway_invalid_request\"}\n",
	)
	if strings.Contains(query.Body.String(), "sentinel") {
		t.Fatal("observation control response reflected query data")
	}

	body := serveGateway(
		server,
		http.MethodGet,
		internalExecutionObservationsPath,
		"sentinel",
		[]string{"Bearer " + controlManagementWireKey},
	)
	assertGatewayResponse(
		t, body, http.StatusBadRequest, "{\"error\":\"gateway_invalid_request\"}\n",
	)

	chunkedRequest := gatewayHTTPRequest(
		http.MethodGet,
		"http://"+Address+internalExecutionObservationsPath,
		strings.NewReader("sentinel"),
	)
	chunkedRequest.ContentLength = -1
	chunkedRequest.TransferEncoding = []string{"chunked"}
	chunkedRequest.Header.Set("Authorization", "Bearer "+controlManagementWireKey)
	chunked := httptest.NewRecorder()
	server.httpServer.Handler.ServeHTTP(chunked, chunkedRequest)
	assertGatewayResponse(
		t, chunked, http.StatusBadRequest, "{\"error\":\"gateway_invalid_request\"}\n",
	)

	execution.mu.Lock()
	execution.snapshot.Counts[0].Fact = "SENTINEL_PRIVATE_FACT"
	execution.mu.Unlock()
	invalid := serveGateway(
		server,
		http.MethodGet,
		internalExecutionObservationsPath,
		"",
		[]string{"Bearer " + controlManagementWireKey},
	)
	assertGatewayResponse(
		t, invalid, http.StatusServiceUnavailable, "{\"error\":\"runtime_unavailable\"}\n",
	)
	if strings.Contains(invalid.Body.String(), "SENTINEL") {
		t.Fatal("invalid observation snapshot leaked a private fact")
	}
}

func TestInternalControlStrictBodyAndMethodContract(t *testing.T) {
	account, family := controlAccountFixture(t, "control-account-a", false, controlTestTime())
	valid := validControlBody(account.ID)
	exactLimit := valid + strings.Repeat(" ", maxInternalControlBytes-len(valid))
	oversize := exactLimit + " "

	tests := []struct {
		name       string
		method     string
		body       string
		contentLen *int64
		wantStatus int
		wantBody   string
		wantAllow  string
		wantCalls  int
	}{
		{
			name: "valid", method: http.MethodPut, body: valid,
			wantStatus: http.StatusOK, wantBody: "{\"status\":\"ok\"}\n", wantCalls: 1,
		},
		{
			name: "exact 4096 bytes", method: http.MethodPut, body: exactLimit,
			wantStatus: http.StatusOK, wantBody: "{\"status\":\"ok\"}\n", wantCalls: 1,
		},
		{
			name: "4097 bytes", method: http.MethodPut, body: oversize,
			wantStatus: http.StatusBadRequest, wantBody: "{\"error\":\"gateway_invalid_request\"}\n",
		},
		{
			name: "declared oversize", method: http.MethodPut, body: valid,
			contentLen: int64Pointer(maxInternalControlBytes + 1),
			wantStatus: http.StatusBadRequest, wantBody: "{\"error\":\"gateway_invalid_request\"}\n",
		},
		{
			name: "empty", method: http.MethodPut,
			wantStatus: http.StatusBadRequest, wantBody: "{\"error\":\"gateway_invalid_request\"}\n",
		},
		{
			name: "missing", method: http.MethodPut, body: `{}`,
			wantStatus: http.StatusBadRequest, wantBody: "{\"error\":\"gateway_invalid_request\"}\n",
		},
		{
			name: "unknown", method: http.MethodPut, body: `{"account_id":"control-account-a","extra":true}`,
			wantStatus: http.StatusBadRequest, wantBody: "{\"error\":\"gateway_invalid_request\"}\n",
		},
		{
			name: "duplicate", method: http.MethodPut,
			body:       `{"account_id":"control-account-a","account_id":"control-account-b"}`,
			wantStatus: http.StatusBadRequest, wantBody: "{\"error\":\"gateway_invalid_request\"}\n",
		},
		{
			name: "trailing data", method: http.MethodPut, body: valid + `{}`,
			wantStatus: http.StatusBadRequest, wantBody: "{\"error\":\"gateway_invalid_request\"}\n",
		},
		{
			name: "null", method: http.MethodPut, body: `null`,
			wantStatus: http.StatusBadRequest, wantBody: "{\"error\":\"gateway_invalid_request\"}\n",
		},
		{
			name: "array", method: http.MethodPut, body: `["control-account-a"]`,
			wantStatus: http.StatusBadRequest, wantBody: "{\"error\":\"gateway_invalid_request\"}\n",
		},
		{
			name: "scalar", method: http.MethodPut, body: `"control-account-a"`,
			wantStatus: http.StatusBadRequest, wantBody: "{\"error\":\"gateway_invalid_request\"}\n",
		},
		{
			name: "wrong value type", method: http.MethodPut, body: `{"account_id":1}`,
			wantStatus: http.StatusBadRequest, wantBody: "{\"error\":\"gateway_invalid_request\"}\n",
		},
		{
			name: "invalid account grammar", method: http.MethodPut, body: `{"account_id":" bad "}`,
			wantStatus: http.StatusBadRequest, wantBody: "{\"error\":\"gateway_invalid_request\"}\n",
		},
		{
			name: "non-PUT", method: http.MethodPost, body: valid,
			wantStatus: http.StatusMethodNotAllowed, wantBody: "{\"error\":\"gateway_invalid_request\"}\n",
			wantAllow: http.MethodPut,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			keys := &controlKeyProvider{key: []byte(controlTestKey)}
			accessor := &controlAccountAccessor{
				account: account, families: []models.FamilyID{family}, found: true,
			}
			activator := &controlAccountActivator{}
			server := controlServer(t, keys, accessor, activator, StatusReady)
			var response *httptest.ResponseRecorder
			if test.contentLen != nil {
				request := gatewayHTTPRequest(
					test.method,
					"http://"+Address+internalActiveAccountPath,
					strings.NewReader(test.body),
				)
				request.ContentLength = *test.contentLen
				request.Header.Set("Authorization", "Bearer "+controlManagementWireKey)
				response = httptest.NewRecorder()
				server.httpServer.Handler.ServeHTTP(response, request)
			} else {
				response = serveGateway(
					server,
					test.method,
					internalActiveAccountPath,
					test.body,
					[]string{"Bearer " + controlManagementWireKey},
				)
			}
			assertGatewayResponse(t, response, test.wantStatus, test.wantBody)
			if got := response.Header().Get("Allow"); got != test.wantAllow {
				t.Errorf("Allow = %q, want %q", got, test.wantAllow)
			}
			if accessor.callCount() != test.wantCalls || activator.callCount() != test.wantCalls {
				t.Fatalf(
					"accessor/activator calls = %d/%d, want %d/%d",
					accessor.callCount(), activator.callCount(), test.wantCalls, test.wantCalls,
				)
			}
		})
	}

	t.Run("body read error", func(t *testing.T) {
		keys := &controlKeyProvider{key: []byte(controlTestKey)}
		accessor := &controlAccountAccessor{}
		activator := &controlAccountActivator{}
		server := controlServer(t, keys, accessor, activator, StatusReady)
		body := &trackingBody{reader: strings.NewReader(valid), err: errors.New("SENTINEL_READ_ERROR")}
		request := gatewayHTTPRequest(http.MethodPut, "http://"+Address+internalActiveAccountPath, nil)
		request.Body = body
		request.ContentLength = -1
		request.Header.Set("Authorization", "Bearer "+controlManagementWireKey)
		response := httptest.NewRecorder()
		server.httpServer.Handler.ServeHTTP(response, request)
		assertGatewayResponse(
			t,
			response,
			http.StatusBadRequest,
			"{\"error\":\"gateway_invalid_request\"}\n",
		)
		if !body.closed || strings.Contains(response.Body.String(), "SENTINEL") {
			t.Fatal("body error path did not close ownership or leaked internal error")
		}
	})
}

func TestInternalControlLifecycleResolutionAndSafeResults(t *testing.T) {
	account, family := controlAccountFixture(t, "control-account-a", false, controlTestTime())
	tests := []struct {
		name          string
		status        Status
		accessor      *controlAccountAccessor
		activator     *controlAccountActivator
		cancelRequest bool
		wantStatus    int
		wantBody      string
		wantResolve   int
		wantActivate  int
	}{
		{
			name: "starting", status: StatusStarting,
			accessor:   &controlAccountAccessor{account: account, families: []models.FamilyID{family}, found: true},
			activator:  &controlAccountActivator{},
			wantStatus: http.StatusServiceUnavailable, wantBody: "{\"error\":\"runtime_unavailable\"}\n",
		},
		{
			name: "ready", status: StatusReady,
			accessor:   &controlAccountAccessor{account: account, families: []models.FamilyID{family}, found: true},
			activator:  &controlAccountActivator{},
			wantStatus: http.StatusOK, wantBody: "{\"status\":\"ok\"}\n",
			wantResolve: 1, wantActivate: 1,
		},
		{
			name: "degraded", status: StatusDegraded,
			accessor:   &controlAccountAccessor{account: account, families: []models.FamilyID{family}, found: true},
			activator:  &controlAccountActivator{},
			wantStatus: http.StatusOK, wantBody: "{\"status\":\"ok\"}\n",
			wantResolve: 1, wantActivate: 1,
		},
		{
			name: "stopping", status: StatusStopping,
			accessor:   &controlAccountAccessor{account: account, families: []models.FamilyID{family}, found: true},
			activator:  &controlAccountActivator{},
			wantStatus: http.StatusServiceUnavailable, wantBody: "{\"error\":\"runtime_unavailable\"}\n",
		},
		{
			name: "canceled", status: StatusReady, cancelRequest: true,
			accessor:   &controlAccountAccessor{account: account, families: []models.FamilyID{family}, found: true},
			activator:  &controlAccountActivator{},
			wantStatus: http.StatusServiceUnavailable, wantBody: "{\"error\":\"runtime_unavailable\"}\n",
		},
		{
			name: "accessor error", status: StatusReady,
			accessor: &controlAccountAccessor{
				account: account, families: []models.FamilyID{family}, found: true,
				err: errors.New("SENTINEL_ACCESSOR_FAILURE"),
			},
			activator:  &controlAccountActivator{},
			wantStatus: http.StatusServiceUnavailable, wantBody: "{\"error\":\"runtime_unavailable\"}\n",
			wantResolve: 1,
		},
		{
			name: "missing account", status: StatusReady,
			accessor:   &controlAccountAccessor{},
			activator:  &controlAccountActivator{},
			wantStatus: http.StatusConflict, wantBody: "{\"error\":\"activation_rejected\"}\n",
			wantResolve: 1,
		},
		{
			name: "mismatched account", status: StatusReady,
			accessor: &controlAccountAccessor{
				account: controlOtherAccount(t, account), families: []models.FamilyID{family}, found: true,
			},
			activator:  &controlAccountActivator{},
			wantStatus: http.StatusConflict, wantBody: "{\"error\":\"activation_rejected\"}\n",
			wantResolve: 1,
		},
		{
			name: "activator error", status: StatusReady,
			accessor:   &controlAccountAccessor{account: account, families: []models.FamilyID{family}, found: true},
			activator:  &controlAccountActivator{err: errors.New("SENTINEL_ACTIVATION_FAILURE")},
			wantStatus: http.StatusConflict, wantBody: "{\"error\":\"activation_rejected\"}\n",
			wantResolve: 1, wantActivate: 1,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			keys := &controlKeyProvider{key: []byte(controlTestKey)}
			server := controlServer(t, keys, test.accessor, test.activator, test.status)
			request := gatewayHTTPRequest(
				http.MethodPut,
				"http://"+Address+internalActiveAccountPath,
				strings.NewReader(validControlBody(account.ID)),
			)
			request.Header.Set("Authorization", "Bearer "+controlManagementWireKey)
			if test.cancelRequest {
				ctx, cancel := context.WithCancel(request.Context())
				cancel()
				request = request.WithContext(ctx)
			}
			response := httptest.NewRecorder()
			server.httpServer.Handler.ServeHTTP(response, request)

			assertGatewayResponse(t, response, test.wantStatus, test.wantBody)
			if strings.Contains(response.Body.String(), "SENTINEL") {
				t.Fatal("safe result leaked dependency details")
			}
			if test.accessor.callCount() != test.wantResolve ||
				test.activator.callCount() != test.wantActivate {
				t.Fatalf(
					"resolve/activate calls = %d/%d, want %d/%d",
					test.accessor.callCount(), test.activator.callCount(),
					test.wantResolve, test.wantActivate,
				)
			}
		})
	}
}

func TestInternalControlUsesConcreteRouterActivationPolicy(t *testing.T) {
	now := controlTestTime()
	family := controlFamily(t)
	accountA, _ := controlAccountFixture(t, "control-account-a", false, now.Add(-2*time.Hour))
	accountB, _ := controlAccountFixture(t, "control-account-b", false, now.Add(-time.Hour))

	t.Run("success and concurrent same-account activation", func(t *testing.T) {
		routing := controlRouter(t, now)
		keys := &controlKeyProvider{key: []byte(controlTestKey)}
		accessor := &controlAccountAccessor{
			account: accountB, families: []models.FamilyID{family}, found: true,
		}
		server := controlServer(t, keys, accessor, routing, StatusReady)

		const callers = 32
		results := make(chan string, callers)
		var wait sync.WaitGroup
		wait.Add(callers)
		for range callers {
			go func() {
				defer wait.Done()
				response := serveControl(server, accountB.ID, "Bearer "+controlManagementWireKey)
				results <- fmt.Sprintf("%d:%s", response.Code, response.Body.String())
			}()
		}
		wait.Wait()
		close(results)
		for result := range results {
			if result != "200:{\"status\":\"ok\"}\n" {
				t.Fatalf("concurrent activation result = %q", result)
			}
		}

		candidates := controlResolveCandidates(t, routing, family, accountA, accountB)
		if candidates[0].Account().ID != accountB.ID {
			t.Fatal("Router.ApplyActivation did not select the requested runtime account")
		}
	})

	t.Run("model lock permits prefer", func(t *testing.T) {
		routing := controlRouter(t, now)
		candidates := controlResolveCandidates(t, routing, family, accountA, accountB)
		if allow, reason := routing.ApplyFailure(candidates[0], corerouter.ExecutionFailureRateLimited, nil, false, []accounts.AccountID{accountA.ID}); !allow || reason != corerouter.ExecutionFailureRateLimited {
			t.Fatal("could not prepare model lock")
		}
		accessor := &controlAccountAccessor{account: accountA, families: []models.FamilyID{family}, found: true}
		server := controlServer(t, &controlKeyProvider{key: []byte(controlTestKey)}, accessor, routing, StatusReady)
		response := serveControl(server, accountA.ID, "Bearer "+controlManagementWireKey)
		assertGatewayResponse(t, response, http.StatusOK, "{\"status\":\"ok\"}\n")
		candidates = controlResolveCandidates(t, routing, family, accountA, accountB)
		if len(candidates) != 1 || candidates[0].Account().ID != accountB.ID {
			t.Fatal("prefer removed model lock")
		}
	})

	tests := []struct {
		name     string
		account  accounts.Account
		families []models.FamilyID
		prepare  func(*corerouter.Router)
	}{
		{
			name: "unusable account",
			account: func() accounts.Account {
				unusable := accountA
				unusable.ManualInactive = true
				return unusable
			}(),
			families: []models.FamilyID{family},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			routing := controlRouter(t, now)
			if test.prepare != nil {
				test.prepare(routing)
			}
			keys := &controlKeyProvider{key: []byte(controlTestKey)}
			accessor := &controlAccountAccessor{
				account: test.account, families: test.families, found: true,
			}
			server := controlServer(t, keys, accessor, routing, StatusReady)
			response := serveControl(server, test.account.ID, "Bearer "+controlManagementWireKey)
			assertGatewayResponse(
				t,
				response,
				http.StatusConflict,
				"{\"error\":\"activation_rejected\"}\n",
			)
		})
	}
}

func TestNewServerRejectsTypedNilDependencies(t *testing.T) {
	var nilKeys *controlKeyProvider
	var nilAccessor *controlAccountAccessor
	var nilActivator *controlAccountActivator
	var nilResolver *foundationHostModelResolver
	var nilModelList *foundationModelListResolver
	var nilExecution *foundationChatExecution
	validKeys := &controlKeyProvider{key: []byte(controlTestKey)}
	validAccessor := &controlAccountAccessor{}
	validActivator := &controlAccountActivator{}
	validResolver := &foundationHostModelResolver{}
	validModelList := &foundationModelListResolver{}
	validExecution := &foundationChatExecution{}
	tests := []struct {
		name      string
		keys      GatewayCredentialProvider
		accessor  ActiveAccountAccessor
		activator AccountActivator
		resolver  HostModelResolver
		modelList ModelListResolver
		execution ChatExecution
	}{
		{
			name: "key provider", keys: nilKeys, accessor: validAccessor, activator: validActivator,
			resolver: validResolver, modelList: validModelList, execution: validExecution,
		},
		{
			name: "account accessor", keys: validKeys, accessor: nilAccessor, activator: validActivator,
			resolver: validResolver, modelList: validModelList, execution: validExecution,
		},
		{
			name: "activator", keys: validKeys, accessor: validAccessor, activator: nilActivator,
			resolver: validResolver, modelList: validModelList, execution: validExecution,
		},
		{
			name: "host model resolver", keys: validKeys, accessor: validAccessor, activator: validActivator,
			resolver: nilResolver, modelList: validModelList, execution: validExecution,
		},
		{
			name: "model list resolver", keys: validKeys, accessor: validAccessor, activator: validActivator,
			resolver: validResolver, modelList: nilModelList, execution: validExecution,
		},
		{
			name: "chat execution", keys: validKeys, accessor: validAccessor, activator: validActivator,
			resolver: validResolver, modelList: validModelList, execution: nilExecution,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server, err := NewServer(
				test.keys,
				test.accessor,
				test.activator,
				test.resolver,
				test.modelList,
				test.execution,
				net.Listen,
			)
			if server != nil || !errors.Is(err, ErrInvalidServer) {
				t.Fatalf("NewServer() = (%v, %v), want nil/ErrInvalidServer", server, err)
			}
		})
	}
}

func controlServer(
	t *testing.T,
	keys GatewayCredentialProvider,
	accessor ActiveAccountAccessor,
	activator AccountActivator,
	status Status,
) *Server {
	t.Helper()
	server, err := NewServer(
		keys,
		accessor,
		activator,
		&foundationHostModelResolver{},
		&foundationModelListResolver{},
		&foundationChatExecution{},
		net.Listen,
	)
	if err != nil {
		t.Fatal(err)
	}
	switch status {
	case StatusStarting:
	case StatusReady:
		err = server.MarkReady()
	case StatusDegraded:
		err = server.MarkDegraded()
	case StatusStopping:
		err = server.Shutdown(t.Context())
	default:
		t.Fatalf("unsupported test status %q", status)
	}
	if err != nil {
		t.Fatal(err)
	}
	return server
}

func serveControl(
	server *Server,
	accountID accounts.AccountID,
	authorization string,
) *httptest.ResponseRecorder {
	return serveGateway(
		server,
		http.MethodPut,
		internalActiveAccountPath,
		validControlBody(accountID),
		[]string{authorization},
	)
}

func serveGateway(
	server *Server,
	method string,
	path string,
	body string,
	authorization []string,
) *httptest.ResponseRecorder {
	request := gatewayHTTPRequest(method, "http://"+Address+path, strings.NewReader(body))
	for _, value := range authorization {
		request.Header.Add("Authorization", value)
	}
	response := httptest.NewRecorder()
	server.httpServer.Handler.ServeHTTP(response, request)
	return response
}

func validControlBody(accountID accounts.AccountID) string {
	return `{"account_id":"` + accountID.String() + `"}`
}

func assertGatewayResponse(
	t *testing.T,
	response *httptest.ResponseRecorder,
	wantStatus int,
	wantBody string,
) {
	t.Helper()
	if response.Code != wantStatus || response.Body.String() != wantBody {
		t.Fatalf(
			"response = status %d body %q, want status %d body %q",
			response.Code, response.Body.String(), wantStatus, wantBody,
		)
	}
	if got := response.Header().Get("Content-Type"); got != "application/json" {
		t.Fatalf("Content-Type = %q, want application/json", got)
	}
}

func controlTestTime() time.Time {
	return time.Date(2026, 7, 27, 12, 0, 0, 0, time.UTC)
}

func controlFamily(t testing.TB) models.FamilyID {
	t.Helper()
	family, err := models.ParseFamilyID("control-family")
	if err != nil {
		t.Fatal(err)
	}
	return family
}

func controlAccountFixture(
	t testing.TB,
	id string,
	inactive bool,
	created time.Time,
) (accounts.Account, models.FamilyID) {
	t.Helper()
	accountID, _ := accounts.ParseAccountID(id)
	providerID, _ := accounts.ParseProviderID("control-provider")
	kind, _ := accounts.ParseAccountKind("personal")
	scope, _ := accounts.ParseScopeKey("personal")
	label, _ := accounts.ParseDisplayLabel("Control " + id)
	generation, _ := accounts.NewGeneration(1)
	timestamp, err := accounts.ParseTimestamp(created.Format(time.RFC3339Nano))
	if err != nil {
		t.Fatal(err)
	}
	account := accounts.Account{
		ID: accountID, ProviderID: providerID, Kind: kind, ScopeKey: scope, DisplayLabel: label,
		ManualInactive: inactive, AuthenticationState: accounts.AuthenticationReady,
		SetupState: accounts.SetupReady, CredentialGeneration: generation,
		CreatedAt: timestamp, UpdatedAt: timestamp,
	}
	if err := account.Validate(); err != nil {
		t.Fatal(err)
	}
	return account, controlFamily(t)
}

func controlOtherAccount(t *testing.T, account accounts.Account) accounts.Account {
	t.Helper()
	other, _ := controlAccountFixture(t, "control-account-other", false, account.CreatedAt.Time())
	return other
}

func controlRouter(t *testing.T, now time.Time) *corerouter.Router {
	t.Helper()
	routing, err := corerouter.NewRouter(func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	return routing
}

type controlVariantAccessor struct {
	host      models.HostModelID
	byAccount map[accounts.AccountID]models.ServingVariants
}

func (accessor *controlVariantAccessor) HostModelID() models.HostModelID { return accessor.host }

func (accessor *controlVariantAccessor) Variants(
	accountID accounts.AccountID,
) models.ServingVariants {
	return accessor.byAccount[accountID]
}

func controlResolveCandidates(
	t *testing.T,
	routing *corerouter.Router,
	family models.FamilyID,
	available ...accounts.Account,
) []corerouter.Candidate {
	t.Helper()
	host, _ := models.ParseHostModelID("control-host-model")
	providerModel, _ := models.ParseProviderModelID("control-provider-model")
	upstream, _ := models.ParseUpstreamExecutionModelID("control-upstream-model")
	display, _ := models.ParseDisplayName("Control Model")
	contextLimit, _ := models.NewTokenLimit(1024)
	outputLimit, _ := models.NewTokenLimit(256)
	variant, err := models.NewServingVariant(models.ServingVariantInput{
		HostModelID: host, ProviderModelID: providerModel, UpstreamExecutionModelID: upstream,
		FamilyID: family, DisplayName: display,
		Capabilities:      []models.Capability{models.CapabilityText},
		ContextTokenLimit: contextLimit, OutputTokenLimit: outputLimit,
		Freshness: models.FreshnessFresh,
	})
	if err != nil {
		t.Fatal(err)
	}
	byAccount := make(map[accounts.AccountID]models.ServingVariants, len(available))
	for _, account := range available {
		variants, err := models.NewServingVariants([]models.ServingVariant{variant})
		if err != nil {
			t.Fatal(err)
		}
		byAccount[account.ID] = variants
	}
	accessor := &controlVariantAccessor{host: host, byAccount: byAccount}
	offering, err := corerouter.NewOfferingKey(available[0].ProviderID, providerModel)
	if err != nil {
		t.Fatal(err)
	}
	candidates, err := routing.ResolveCandidates(offering, available, accessor, true)
	if err != nil {
		t.Fatal(err)
	}
	return candidates
}

func int64Pointer(value int) *int64 {
	converted := int64(value)
	return &converted
}

type keylessHostModelResolver struct{ calls atomic.Int64 }

func (resolver *keylessHostModelResolver) ResolveHostModel(
	context.Context,
	models.HostModelID,
) (HostModelResolution, app.ModelHostDisposition, error) {
	resolver.calls.Add(1)
	return HostModelResolution{}, app.ModelHostUnknown, nil
}

type keylessModelListResolver struct{ calls atomic.Int64 }

func (resolver *keylessModelListResolver) ListHostModels(
	context.Context,
) (ModelListResult, error) {
	resolver.calls.Add(1)
	return ModelListResult{Listings: []HostModelListing{}}, nil
}

type keylessChatExecution struct{ calls atomic.Int64 }

func (execution *keylessChatExecution) Execute(
	context.Context,
	app.ExecutionRequest,
	[]accounts.Account,
	corerouter.VariantAccessor,
	app.ExecutionEventConsumer,
) app.ExecutionFailure {
	execution.calls.Add(1)
	failure, _ := app.NewExecutionFailure(app.ExecutionFailureUnsupportedModel)
	return failure
}

func TestGatewayProtectedSurfacesFailClosedWithoutConfiguredKeys(t *testing.T) {
	registry, err := platforms.NewRegistry("")
	if err != nil {
		t.Fatal(err)
	}
	slots := len(registry.Descriptors())
	if slots == 0 {
		t.Fatal("no registered platforms")
	}
	keys := &controlKeyProvider{keys: make([][]byte, slots), slots: slots}
	account, family := controlAccountFixture(t, "keyless-control-account", false, controlTestTime())
	accessor := &controlAccountAccessor{
		account: account, families: []models.FamilyID{family}, found: true,
	}
	activator := &controlAccountActivator{}
	hostModels := &keylessHostModelResolver{}
	modelList := &keylessModelListResolver{}
	execution := &keylessChatExecution{}
	server, err := NewServer(keys, accessor, activator, hostModels, modelList, execution, net.Listen)
	if err != nil || server.MarkReady() != nil {
		t.Fatal("could not prepare keyless serving server")
	}

	const openAIUnauthorized = "{\"error\":{\"message\":\"Gateway authorization failed for this request.\"," +
		"\"type\":\"authentication_error\",\"code\":\"gateway_unauthorized\"}}\n"
	unconfiguredKey := "Bearer SENTINEL_KEYLESS_UNCONFIGURED_KEY"
	tests := []struct {
		name          string
		method        string
		path          string
		body          string
		authorization []string
		wantBody      string
	}{
		{
			name: "models without authorization", method: http.MethodGet, path: modelsPath,
			wantBody: openAIUnauthorized,
		},
		{
			name: "models with unconfigured key", method: http.MethodGet, path: modelsPath,
			authorization: []string{unconfiguredKey}, wantBody: openAIUnauthorized,
		},
		{
			name: "chat", method: http.MethodPost, path: chatCompletionsPath,
			body:          `{"model":"keyless-host-model","messages":[{"role":"user","content":"hello"}]}`,
			authorization: []string{unconfiguredKey}, wantBody: openAIUnauthorized,
		},
		{
			name: "internal control", method: http.MethodPut, path: internalActiveAccountPath,
			body:          validControlBody(account.ID),
			authorization: []string{unconfiguredKey},
			wantBody:      "{\"error\":\"gateway_unauthorized\"}\n",
		},
		{
			name: "execution observations", method: http.MethodGet,
			path:          internalExecutionObservationsPath,
			authorization: []string{unconfiguredKey},
			wantBody:      "{\"error\":\"gateway_unauthorized\"}\n",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			response := serveGateway(
				server,
				test.method,
				test.path,
				test.body,
				test.authorization,
			)
			assertGatewayResponse(t, response, http.StatusUnauthorized, test.wantBody)
		})
	}

	health := serveGateway(server, http.MethodGet, "/healthz", "", nil)
	assertGatewayResponse(
		t,
		health,
		http.StatusOK,
		"{\"status\":\"ready\",\"serving\":true,\"compatibility_revision_floor\":0,"+
			"\"compatibility_state\":\"unavailable\",\"version\":\"v0.0.0-dev\",\"revision\":\"dev\"}\n",
	)
	if accessor.callCount() != 0 || activator.callCount() != 0 ||
		hostModels.calls.Load() != 0 || modelList.calls.Load() != 0 ||
		execution.calls.Load() != 0 {
		t.Fatalf(
			"keyless rejection reached downstream work: resolve=%d activate=%d host=%d list=%d execute=%d",
			accessor.callCount(),
			activator.callCount(),
			hostModels.calls.Load(),
			modelList.calls.Load(),
			execution.calls.Load(),
		)
	}
	keyedRequests := 0
	for _, test := range tests {
		if len(test.authorization) != 0 {
			keyedRequests++
		}
	}
	if keys.callCount() != keyedRequests {
		t.Fatalf(
			"key provider calls = %d, want one current-key read per keyed request %d",
			keys.callCount(),
			keyedRequests,
		)
	}

	configured := make([][]byte, slots)
	configured[0] = []byte("SENTINEL_KEYLESS_CONFIGURED_KEY")
	keys.setCandidates(configured, nil)
	authorized := serveGateway(
		server,
		http.MethodGet,
		modelsPath,
		"",
		[]string{"Bearer SENTINEL_KEYLESS_CONFIGURED_KEY"},
	)
	if authorized.Code != http.StatusOK || modelList.calls.Load() != 1 {
		t.Fatalf("configured-key models = %d/%q", authorized.Code, authorized.Body.String())
	}
	keys.setCandidates(make([][]byte, slots), nil)
	removed := serveGateway(
		server,
		http.MethodGet,
		modelsPath,
		"",
		[]string{"Bearer SENTINEL_KEYLESS_CONFIGURED_KEY"},
	)
	assertGatewayResponse(t, removed, http.StatusUnauthorized, openAIUnauthorized)
	if modelList.calls.Load() != 1 {
		t.Fatal("key removal changed downstream work on an unauthorized request")
	}
}

func (s *Server) authorize(r *http.Request) gatewayAuthorizationResult {
	purpose := GatewayPurposeClient
	if r != nil && r.URL != nil && strings.HasPrefix(r.URL.Path, "/internal/") {
		purpose = GatewayPurposeInternalControl
	}
	return s.authorizeForPurpose(r, purpose)
}

func clearGatewayKeyCandidates(candidates [][]byte) {
	for index := range candidates {
		clear(candidates[index])
		candidates[index] = nil
	}
}

func TestActiveAccountRejectsQueryParameters(t *testing.T) {
	account, family := controlAccountFixture(t, "control-account-query", false, controlTestTime())
	keys := &controlKeyProvider{key: []byte(controlTestKey)}
	accessor := &controlAccountAccessor{account: account, families: []models.FamilyID{family}, found: true}
	activator := &controlAccountActivator{}
	server := controlServer(t, keys, accessor, activator, StatusReady)

	response := serveGateway(
		server,
		http.MethodPut,
		internalActiveAccountPath+"?account_id=ignored",
		validControlBody(account.ID),
		[]string{"Bearer " + controlManagementWireKey},
	)
	assertGatewayResponse(t, response, http.StatusBadRequest, "{\"error\":\"gateway_invalid_request\"}\n")
	if accessor.callCount() != 0 || activator.callCount() != 0 {
		t.Fatalf("query-bearing active-account reached downstream: resolve=%d activate=%d", accessor.callCount(), activator.callCount())
	}
}

func TestAuthorizeForPurposeScopesDigestsAndComparisonCounts(t *testing.T) {
	genericRaw := "w8k_scope_test_generic_key_1234567890"
	verifier, err := app.NewGenericAPIKeyVerifierFromRaw([]byte(genericRaw))
	if err != nil {
		t.Fatal(err)
	}
	provider := &cachedCredentialProvider{
		platformKeys: [][]byte{[]byte(controlTestKey)},
		verifiers:    []app.GenericAPIKeyVerifier{verifier},
		mgmtKey:      controlManagementKeyRaw,
		slots:        1,
	}
	counting := &countingSuite{}
	server, err := NewServer(
		provider,
		&counting.acc,
		&counting.act,
		&counting.hostModel,
		&counting.modelList,
		&counting.chat,
		net.Listen,
	)
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name            string
		purpose         GatewayPurpose
		token           string
		wantAuthorized  bool
		wantComparisons int
	}{
		{"client_platform_key", GatewayPurposeClient, controlTestKey, true, 128},
		{"client_generic_key", GatewayPurposeClient, genericRaw, true, 128},
		{"client_rejects_management_key", GatewayPurposeClient, controlManagementWireKey, false, 128},
		{"internal_management_key", GatewayPurposeInternalControl, controlManagementWireKey, true, 1},
		{"internal_rejects_platform_key", GatewayPurposeInternalControl, controlTestKey, false, 1},
		{"internal_rejects_generic_key", GatewayPurposeInternalControl, genericRaw, false, 1},
		{"unknown_purpose_fails_closed", GatewayPurpose(99), controlTestKey, false, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "http://"+Address+modelsPath, nil)
			req.Header.Set("Authorization", "Bearer "+tc.token)
			res := server.authorizeForPurpose(req, tc.purpose)
			if res.authorized != tc.wantAuthorized || res.comparisons != tc.wantComparisons {
				t.Fatalf("authorizeForPurpose = (auth=%v, comp=%d), want (auth=%v, comp=%d)", res.authorized, res.comparisons, tc.wantAuthorized, tc.wantComparisons)
			}
		})
	}
}

func TestClientAuthorizationFailsClosedOnPlatformKeySlotDrift(t *testing.T) {
	keys := &controlKeyProvider{key: []byte(controlTestKey)}
	server := controlServer(t, keys, &controlAccountAccessor{}, &controlAccountActivator{}, StatusReady)
	authorization := "Bearer " + controlTestKey
	request := httptest.NewRequest(http.MethodGet, "http://"+Address+modelsPath, nil)
	request.Header.Set("Authorization", authorization)
	if got := server.authorizeForPurpose(request, GatewayPurposeClient); !got.authorized || got.comparisons != 128 {
		t.Fatalf("matching slot count: authorized = %t, comparisons = %d, want true and 128", got.authorized, got.comparisons)
	}

	keys.setCandidates([][]byte{[]byte(controlTestKey), []byte("SENTINEL_EXTRA_PLATFORM_KEY")}, nil)
	if got := server.authorizeForPurpose(request, GatewayPurposeClient); got.authorized || got.comparisons != 128 {
		t.Fatalf("drifted slot count: authorized = %t, comparisons = %d, want false and 128", got.authorized, got.comparisons)
	}
	response := serveGateway(server, http.MethodGet, modelsPath, "", []string{authorization})
	assertGatewayResponse(t, response, http.StatusUnauthorized, testOpenAIErrorBody(codeGatewayUnauthorized))
}

func TestAuthorizeForPurposeFailsClosedOnUninitializedCredentials(t *testing.T) {
	provider := &controlKeyProvider{
		key: []byte(controlTestKey),
		err: ErrCredentialsUninitialized,
	}
	accessor := &controlAccountAccessor{}
	activator := &controlAccountActivator{}
	server := controlServer(t, provider, accessor, activator, StatusReady)

	clientReq := httptest.NewRequest(http.MethodGet, "http://"+Address+modelsPath, nil)
	clientReq.Header.Set("Authorization", "Bearer "+controlTestKey)
	clientResult := server.authorizeForPurpose(clientReq, GatewayPurposeClient)
	if clientResult.authorized || clientResult.comparisons != 128 {
		t.Fatalf("client uninitialized = (auth=%t, comp=%d), want (false, 128)", clientResult.authorized, clientResult.comparisons)
	}
	if !provider.returnedBufferCleared() {
		t.Fatal("client uninitialized did not dispose returned credentials")
	}

	internalReq := httptest.NewRequest(http.MethodPut, "http://"+Address+internalActiveAccountPath, nil)
	internalReq.Header.Set("Authorization", "Bearer "+controlManagementWireKey)
	internalResult := server.authorizeForPurpose(internalReq, GatewayPurposeInternalControl)
	if internalResult.authorized || internalResult.comparisons != 1 {
		t.Fatalf("internal uninitialized = (auth=%t, comp=%d), want (false, 1)", internalResult.authorized, internalResult.comparisons)
	}
	if !provider.returnedBufferCleared() {
		t.Fatal("internal uninitialized did not dispose returned credentials")
	}

	modelsResp := serveGateway(server, http.MethodGet, modelsPath, "", []string{"Bearer " + controlTestKey})
	assertGatewayResponse(t, modelsResp, http.StatusUnauthorized, testOpenAIErrorBody(codeGatewayUnauthorized))

	controlResp := serveGateway(server, http.MethodPut, internalActiveAccountPath, "", []string{"Bearer " + controlManagementWireKey})
	assertGatewayResponse(t, controlResp, http.StatusUnauthorized, "{\"error\":\"gateway_unauthorized\"}\n")
	if accessor.callCount() != 0 || activator.callCount() != 0 {
		t.Fatal("uninitialized credentials reached protected control dependencies")
	}
}
