package gateway

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/config"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/core/models"
	corerouter "github.com/abenzerps/w8ro/internal/core/router"
)

const Address = "127.0.0.1:8765"

// gatewayHTTPRequest models the origin-form requests sent by direct clients.
// httptest.NewRequest otherwise treats an absolute fixture URL as a proxy request.
func gatewayHTTPRequest(method, target string, body io.Reader) *http.Request {
	request := httptest.NewRequest(method, target, body)
	if request.URL.Host == "" {
		request.Host = Address
	}
	request.URL.Scheme = ""
	request.URL.Host = ""
	request.RequestURI = request.URL.RequestURI()
	return request
}

func TestProductionServerKeepsCanonicalAddressAndNoListenerInjection(t *testing.T) {
	if config.GatewayAddress() != "127.0.0.1:8765" {
		t.Fatalf("canonical gateway address = %q", config.GatewayAddress())
	}
	server := productionGatewayTestServer(t)
	if server.httpServer.ReadHeaderTimeout != 10*time.Second {
		t.Fatal("gateway read-header timeout missing")
	}
	if server.httpServer.IdleTimeout != 60*time.Second || server.httpServer.WriteTimeout != 0 {
		t.Fatal("gateway idle or streaming timeout changed")
	}
	if server.allowedHosts != loopbackAuthorities("8765") {
		t.Fatalf("production allowedHosts = %v", server.allowedHosts)
	}
}

func TestServerRejectsNilListener(t *testing.T) {
	server, err := NewServer(
		&foundationKeyProvider{},
		&foundationAccountAccessor{},
		&foundationAccountActivator{},
		&foundationHostModelResolver{},
		&foundationModelListResolver{},
		&foundationChatExecution{},
		nil,
	)
	if server != nil || !errors.Is(err, ErrInvalidServer) {
		t.Fatalf(
			"NewServer(..., nil) = (%v, %v), want nil/ErrInvalidServer",
			server,
			err,
		)
	}
}

func TestInjectedServerBindsLoopbackAndSecondInstanceFailsClosed(t *testing.T) {
	first := gatewayTestServer(t)
	if err := first.Start(); err != nil {
		t.Fatalf("first Start() error = %v", err)
	}
	t.Cleanup(func() {
		if err := first.Shutdown(context.Background()); err != nil {
			t.Errorf("first Shutdown() error = %v", err)
		}
	})

	firstAddress := gatewayServerAddress(t, first)
	if firstAddress == Address {
		t.Fatalf("testing server bound canonical address %q", firstAddress)
	}

	second := gatewayTestServerWithListener(
		t,
		singleIPv4GatewayListener(func(network, _ string) (net.Listener, error) {
			return net.Listen(network, firstAddress)
		}),
	)
	err := second.Start()
	if !errors.Is(err, ErrBindConflict) {
		t.Fatalf("second Start() error = %v, want ErrBindConflict", err)
	}
	if err.Error() != ErrBindConflict.Error() {
		t.Fatalf("bind conflict text = %q, want %q", err, ErrBindConflict)
	}
	if second.started || second.listener != nil || second.serveDone != nil {
		t.Fatal("bind-conflicted server acquired listener or serve goroutine ownership")
	}
	if waitErr := second.Wait(); !errors.Is(waitErr, ErrNotStarted) {
		t.Fatalf("bind-conflicted Wait() error = %v, want ErrNotStarted", waitErr)
	}
}

func TestHealthContractAndSecretFreeBody(t *testing.T) {
	server := gatewayTestServer(t)
	sentinel := "SENTINEL_ACCOUNT_MODEL_PATH_CREDENTIAL_UPSTREAM_DETAIL"
	server.serveErr = errors.New(sentinel)

	tests := []struct {
		name       string
		transition func() error
		wantStatus int
		wantBody   string
	}{
		{
			name:       "starting",
			wantStatus: http.StatusOK,
			wantBody:   "{\"status\":\"starting\",\"serving\":false,\"compatibility_revision_floor\":0,\"compatibility_state\":\"unavailable\",\"version\":\"v0.0.0-dev\",\"revision\":\"dev\"}\n",
		},
		{
			name:       "ready",
			transition: server.MarkReady,
			wantStatus: http.StatusOK,
			wantBody:   "{\"status\":\"ready\",\"serving\":true,\"compatibility_revision_floor\":0,\"compatibility_state\":\"unavailable\",\"version\":\"v0.0.0-dev\",\"revision\":\"dev\"}\n",
		},
		{
			name:       "degraded",
			transition: server.MarkDegraded,
			wantStatus: http.StatusOK,
			wantBody:   "{\"status\":\"degraded\",\"serving\":true,\"compatibility_revision_floor\":0,\"compatibility_state\":\"unavailable\",\"version\":\"v0.0.0-dev\",\"revision\":\"dev\"}\n",
		},
		{
			name:       "stopping",
			transition: func() error { return server.Shutdown(t.Context()) },
			wantStatus: http.StatusServiceUnavailable,
			wantBody:   "{\"status\":\"stopping\",\"serving\":false,\"compatibility_revision_floor\":0,\"compatibility_state\":\"unavailable\",\"version\":\"v0.0.0-dev\",\"revision\":\"dev\"}\n",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if test.transition != nil {
				if err := test.transition(); err != nil {
					t.Fatalf("transition error = %v", err)
				}
			}
			request := gatewayHTTPRequest(http.MethodGet, "http://"+Address+"/healthz?value="+sentinel, nil)
			request.Header.Set("Authorization", "Bearer "+sentinel)
			response := httptest.NewRecorder()
			server.httpServer.Handler.ServeHTTP(response, request)

			if response.Code != test.wantStatus {
				t.Errorf("status code = %d, want %d", response.Code, test.wantStatus)
			}
			if response.Body.String() != test.wantBody {
				t.Errorf("body = %q, want %q", response.Body.String(), test.wantBody)
			}
			if got := response.Header().Get("Content-Type"); got != "application/json" {
				t.Errorf("Content-Type = %q, want application/json", got)
			}
			body := strings.ToLower(response.Body.String())
			for _, forbidden := range []string{
				strings.ToLower(sentinel), "account", "model", "path", "credential", "upstream", "reason",
			} {
				if strings.Contains(body, forbidden) {
					t.Errorf("health body leaked forbidden value %q: %q", forbidden, body)
				}
			}
		})
	}

	if err := server.MarkReady(); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("MarkReady() after stopping error = %v, want ErrInvalidTransition", err)
	}
}

func TestHealthRejectsUnsupportedMethod(t *testing.T) {
	server := gatewayTestServer(t)
	response := httptest.NewRecorder()
	request := gatewayHTTPRequest(http.MethodPost, "http://"+Address+"/healthz", nil)
	server.httpServer.Handler.ServeHTTP(response, request)
	if response.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST /healthz status = %d, want 405", response.Code)
	}
}

type blockingModelListResolver struct {
	list func(context.Context) (ModelListResult, error)
}

func (b *blockingModelListResolver) ListHostModels(ctx context.Context) (ModelListResult, error) {
	return b.list(ctx)
}

func TestGracefulShutdownDrainsInflightAndJoinsServeGoroutine(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var enterOnce sync.Once
	blocking := &blockingModelListResolver{
		list: func(context.Context) (ModelListResult, error) {
			enterOnce.Do(func() { close(entered) })
			<-release
			return ModelListResult{Listings: []HostModelListing{}}, nil
		},
	}
	server, err := NewServer(
		&foundationKeyProvider{},
		&foundationAccountAccessor{},
		&foundationAccountActivator{},
		&foundationHostModelResolver{},
		blocking,
		&foundationChatExecution{},
		ephemeralGatewayListener,
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := server.MarkReady(); err != nil {
		t.Fatal(err)
	}
	if err := server.Start(); err != nil {
		t.Fatalf("Start() error = %v", err)
	}

	var releaseOnce sync.Once
	closeRelease := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(func() {
		closeRelease()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = server.Shutdown(ctx)
		_ = server.Wait()
	})

	transport := &http.Transport{DisableKeepAlives: true}
	client := &http.Client{Transport: transport}
	t.Cleanup(transport.CloseIdleConnections)
	requestDone := make(chan error, 1)
	serverAddress := gatewayServerAddress(t, server)
	go func() {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+serverAddress+modelsPath, nil)
		if err != nil {
			requestDone <- err
			return
		}
		req.Header.Set("Authorization", "Bearer foundation-test-key")
		response, err := client.Do(req)
		if err == nil {
			body, readErr := io.ReadAll(response.Body)
			_ = response.Body.Close()
			if readErr != nil {
				err = readErr
			} else if response.StatusCode != http.StatusServiceUnavailable || string(body) != testOpenAIErrorBody(codeRuntimeUnavailable) {
				err = fmt.Errorf("inflight response = %d %q, want 503 runtime_unavailable", response.StatusCode, string(body))
			}
		}
		requestDone <- err
	}()
	waitSignal(t, entered, requestDone, "inflight request admission")

	const shutdownCallers = 4
	shutdownStart := make(chan struct{})
	shutdownResults := make(chan error, shutdownCallers)
	for range shutdownCallers {
		go func() {
			<-shutdownStart
			shutdownResults <- server.Shutdown(t.Context())
		}()
	}
	close(shutdownStart)
	waitSignal(t, server.stopping, shutdownResults, "stopping transition")

	health := httptest.NewRecorder()
	server.httpServer.Handler.ServeHTTP(
		health,
		gatewayHTTPRequest(http.MethodGet, "http://"+serverAddress+"/healthz", nil),
	)
	if health.Code != http.StatusServiceUnavailable ||
		health.Body.String() != "{\"status\":\"stopping\",\"serving\":false,\"compatibility_revision_floor\":0,\"compatibility_state\":\"unavailable\",\"version\":\"v0.0.0-dev\",\"revision\":\"dev\"}\n" {
		t.Fatalf("stopping health = status %d body %q", health.Code, health.Body.String())
	}

	rejected := httptest.NewRecorder()
	server.httpServer.Handler.ServeHTTP(
		rejected,
		gatewayHTTPRequest(http.MethodGet, "http://"+serverAddress+"/new-admission", nil),
	)
	if rejected.Code != http.StatusServiceUnavailable {
		t.Fatalf("new admission status = %d, want 503", rejected.Code)
	}

	select {
	case err := <-shutdownResults:
		t.Fatalf("shutdown returned before inflight request drained: %v", err)
	default:
	}

	closeRelease()
	if err := waitResult(t, requestDone, "inflight request completion"); err != nil {
		t.Fatal(err)
	}
	for range shutdownCallers {
		if err := waitResult(t, shutdownResults, "concurrent shutdown completion"); err != nil {
			t.Errorf("Shutdown() error = %v", err)
		}
	}
	if err := server.Wait(); err != nil {
		t.Fatalf("Wait() error = %v", err)
	}
	select {
	case <-server.serveDone:
	default:
		t.Fatal("owned Serve goroutine was not joined")
	}
}

func TestShutdownDeadlineForcesCloseAndJoinsServeGoroutine(t *testing.T) {
	entered := make(chan struct{})
	handlerCanceled := make(chan struct{})
	blocking := &blockingModelListResolver{
		list: func(ctx context.Context) (ModelListResult, error) {
			close(entered)
			<-ctx.Done()
			close(handlerCanceled)
			return ModelListResult{}, ctx.Err()
		},
	}
	server, err := NewServer(
		&foundationKeyProvider{},
		&foundationAccountAccessor{},
		&foundationAccountActivator{},
		&foundationHostModelResolver{},
		blocking,
		&foundationChatExecution{},
		ephemeralGatewayListener,
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := server.MarkReady(); err != nil {
		t.Fatal(err)
	}
	if err := server.Start(); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_ = server.Shutdown(ctx)
		_ = server.Wait()
	})

	transport := &http.Transport{DisableKeepAlives: true}
	client := &http.Client{Transport: transport}
	t.Cleanup(transport.CloseIdleConnections)
	requestDone := make(chan error, 1)
	serverAddress := gatewayServerAddress(t, server)
	go func() {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+serverAddress+modelsPath, nil)
		if err != nil {
			requestDone <- err
			return
		}
		req.Header.Set("Authorization", "Bearer foundation-test-key")
		response, err := client.Do(req)
		if err == nil {
			body, readErr := io.ReadAll(response.Body)
			_ = response.Body.Close()
			if readErr != nil {
				err = readErr
			} else {
				err = fmt.Errorf("unexpected response status %d body %q", response.StatusCode, string(body))
			}
		}
		requestDone <- err
	}()
	waitSignal(t, entered, requestDone, "inflight request admission")

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if err := server.Shutdown(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("Shutdown() error = %v, want context.Canceled", err)
	}
	waitSignal(t, handlerCanceled, nil, "forced handler cancellation")
	_ = waitResult(t, requestDone, "forced request completion")
	if err := server.Wait(); err != nil {
		t.Fatalf("Wait() error = %v", err)
	}
}

const gatewayTestWaitTimeout = 5 * time.Second

func waitSignal(t *testing.T, signal <-chan struct{}, abort <-chan error, name string) {
	t.Helper()
	timer := time.NewTimer(gatewayTestWaitTimeout)
	defer timer.Stop()
	select {
	case <-signal:
	case err := <-abort:
		if err != nil {
			t.Fatalf("%s failed: %v", name, err)
		}
		t.Fatalf("%s aborted before signal", name)
	case <-t.Context().Done():
		t.Fatalf("timed out waiting for %s: %v", name, t.Context().Err())
	case <-timer.C:
		t.Fatalf("timed out after %s waiting for %s", gatewayTestWaitTimeout, name)
	}
}

func waitResult(t *testing.T, result <-chan error, name string) error {
	t.Helper()
	timer := time.NewTimer(gatewayTestWaitTimeout)
	defer timer.Stop()
	select {
	case err := <-result:
		return err
	case <-t.Context().Done():
		t.Fatalf("timed out waiting for %s: %v", name, t.Context().Err())
		return t.Context().Err()
	case <-timer.C:
		t.Fatalf("timed out after %s waiting for %s", gatewayTestWaitTimeout, name)
		return context.DeadlineExceeded
	}
}

type foundationKeyProvider struct{}

func (*foundationKeyProvider) GatewayKeySlots() int { return 1 }

func (*foundationKeyProvider) CurrentGatewayCredentials(context.Context) (GatewayCredentials, error) {
	return NewGatewayCredentials([][]byte{[]byte("foundation-test-key")}, nil, controlManagementKeyRaw)
}

type foundationAccountAccessor struct{}

func (*foundationAccountAccessor) ResolveActiveAccount(
	context.Context,
	accounts.AccountID,
) (accounts.Account, bool, error) {
	return accounts.Account{}, false, nil
}

type foundationAccountActivator struct{}

func (*foundationAccountActivator) ApplyActivation(accounts.Account) error {
	return nil
}

type foundationHostModelResolver struct{}

func (*foundationHostModelResolver) ResolveHostModel(
	context.Context,
	models.HostModelID,
) (HostModelResolution, app.ModelHostDisposition, error) {
	return HostModelResolution{}, app.ModelHostUnknown, nil
}

type foundationModelListResolver struct{}

func (*foundationModelListResolver) ListHostModels(
	context.Context,
) (ModelListResult, error) {
	return ModelListResult{Listings: []HostModelListing{}}, nil
}

type foundationChatExecution struct{}

func (*foundationChatExecution) Execute(
	context.Context,
	app.ExecutionRequest,
	[]accounts.Account,
	corerouter.VariantAccessor,
	app.ExecutionEventConsumer,
) app.ExecutionFailure {
	failure, _ := app.NewExecutionFailure(app.ExecutionFailureUnsupportedModel)
	return failure
}

func gatewayTestServer(t *testing.T) *Server {
	t.Helper()
	return gatewayTestServerWithListener(t, ephemeralGatewayListener)
}

func singleIPv4GatewayListener(
	listen func(string, string) (net.Listener, error),
) func(string, string) (net.Listener, error) {
	return func(network, address string) (net.Listener, error) {
		if network == "tcp6" {
			return nil, syscall.EAFNOSUPPORT
		}
		return listen(network, address)
	}
}

func ephemeralGatewayListener(
	network string,
	_ string,
) (net.Listener, error) {
	if network == "tcp6" {
		return nil, syscall.EAFNOSUPPORT
	}
	return net.Listen(network, "127.0.0.1:0")
}

func gatewayTestServerWithListener(
	t *testing.T,
	listen func(string, string) (net.Listener, error),
) *Server {
	t.Helper()
	server, err := NewServer(
		&foundationKeyProvider{},
		&foundationAccountAccessor{},
		&foundationAccountActivator{},
		&foundationHostModelResolver{},
		&foundationModelListResolver{},
		&foundationChatExecution{},
		listen,
	)
	if err != nil {
		t.Fatal(err)
	}
	return server
}

func productionGatewayTestServer(t *testing.T) *Server {
	t.Helper()
	server, err := NewServer(
		&foundationKeyProvider{},
		&foundationAccountAccessor{},
		&foundationAccountActivator{},
		&foundationHostModelResolver{},
		&foundationModelListResolver{},
		&foundationChatExecution{},
		net.Listen,
	)
	if err != nil {
		t.Fatal(err)
	}
	return server
}

func gatewayServerAddress(t *testing.T, server *Server) string {
	t.Helper()
	if server == nil || server.listener == nil {
		t.Fatal("gateway test server has no listener")
	}
	address := server.listener.Addr().String()
	host, _, err := net.SplitHostPort(address)
	if err != nil || host != "127.0.0.1" {
		t.Fatalf("gateway test listener = %q", address)
	}
	return address
}

type mockCompatibilityDiagnostics struct {
	mu    sync.RWMutex
	floor uint64
	state string
}

func (m *mockCompatibilityDiagnostics) CompatibilityDiagnostics() (uint64, string) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.floor, m.state
}

func (m *mockCompatibilityDiagnostics) set(floor uint64, state string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.floor = floor
	m.state = state
}

func TestHealthDiagnosticsAllStatesAndRaceSafety(t *testing.T) {
	mock := &mockCompatibilityDiagnostics{floor: 0, state: "baseline"}
	server := gatewayTestServer(t)
	server.compatibilityDiagnostics = mock
	if err := server.MarkReady(); err != nil {
		t.Fatal(err)
	}

	testCases := []struct {
		name       string
		floor      uint64
		state      string
		wantStatus int
		wantFloor  uint64
		wantState  string
	}{
		{
			name:       "baseline",
			floor:      0,
			state:      "baseline",
			wantStatus: http.StatusOK,
			wantFloor:  0,
			wantState:  "baseline",
		},
		{
			name:       "active",
			floor:      42,
			state:      "active",
			wantStatus: http.StatusOK,
			wantFloor:  42,
			wantState:  "active",
		},
		{
			name:       "fallback",
			floor:      17,
			state:      "fallback",
			wantStatus: http.StatusOK,
			wantFloor:  17,
			wantState:  "fallback",
		},
		{
			name:       "unavailable",
			floor:      0,
			state:      "unavailable",
			wantStatus: http.StatusOK,
			wantFloor:  0,
			wantState:  "unavailable",
		},
		{
			name:       "invalid zero floor with active state sanitizes to unavailable",
			floor:      0,
			state:      "active",
			wantStatus: http.StatusOK,
			wantFloor:  0,
			wantState:  "unavailable",
		},
		{
			name:       "invalid zero floor with fallback state sanitizes to unavailable",
			floor:      0,
			state:      "fallback",
			wantStatus: http.StatusOK,
			wantFloor:  0,
			wantState:  "unavailable",
		},
		{
			name:       "invalid positive floor with baseline state sanitizes to unavailable",
			floor:      10,
			state:      "baseline",
			wantStatus: http.StatusOK,
			wantFloor:  0,
			wantState:  "unavailable",
		},
		{
			name:       "invalid positive floor with unavailable state sanitizes to unavailable",
			floor:      10,
			state:      "unavailable",
			wantStatus: http.StatusOK,
			wantFloor:  0,
			wantState:  "unavailable",
		},
		{
			name:       "empty state sanitizes to unavailable with zero floor",
			floor:      0,
			state:      "",
			wantStatus: http.StatusOK,
			wantFloor:  0,
			wantState:  "unavailable",
		},
		{
			name:       "unsupported state sanitizes to unavailable with zero floor",
			floor:      99,
			state:      "corrupted_or_unexpected",
			wantStatus: http.StatusOK,
			wantFloor:  0,
			wantState:  "unavailable",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			mock.set(tc.floor, tc.state)
			req := gatewayHTTPRequest(http.MethodGet, "http://"+Address+"/healthz", nil)
			rec := httptest.NewRecorder()
			server.httpServer.Handler.ServeHTTP(rec, req)

			if rec.Code != tc.wantStatus {
				t.Fatalf("code = %d, want %d", rec.Code, tc.wantStatus)
			}
			var resp healthResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatalf("json decode: %v", err)
			}
			if resp.CompatibilityRevisionFloor != tc.wantFloor {
				t.Fatalf("revision_floor = %d, want %d", resp.CompatibilityRevisionFloor, tc.wantFloor)
			}
			if resp.CompatibilityState != tc.wantState {
				t.Fatalf("state = %q, want %q", resp.CompatibilityState, tc.wantState)
			}
			if !resp.Serving || resp.Status != StatusReady {
				t.Fatalf("unexpected status/serving: %s/%v", resp.Status, resp.Serving)
			}

			// Verify secret-free: no URL, endpoint, API/UA version, timestamp, path, signature, key
			bodyStr := rec.Body.String()
			for _, forbidden := range []string{
				"http://", "https://", "/api/", ".json", "bearer", "token", "pem", "ed25519",
			} {
				if strings.Contains(strings.ToLower(bodyStr), forbidden) {
					t.Fatalf("health body leaked forbidden item %q: %s", forbidden, bodyStr)
				}
			}
		})
	}

	// Concurrent race safety check
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					req := gatewayHTTPRequest(http.MethodGet, "http://"+Address+"/healthz", nil)
					rec := httptest.NewRecorder()
					server.httpServer.Handler.ServeHTTP(rec, req)
					if rec.Code != http.StatusOK {
						t.Errorf("concurrent healthz code = %d", rec.Code)
						return
					}
				}
			}
		}()
	}

	for i := 0; i < 50; i++ {
		mock.set(uint64(i), testCases[i%len(testCases)].state)
	}

	close(stop)
	wg.Wait()
}

func TestSetPlatformModelSyncStatusRejectsNilServer(t *testing.T) {
	var nilServer *Server
	err := nilServer.SetPlatformModelSyncStatus(func(string) (app.PlatformModelSyncStatus, app.PlatformSyncCodeAllowlist, bool) {
		return app.PlatformModelSyncStatus{}, app.PlatformSyncCodeAllowlist{}, false
	})
	if !errors.Is(err, ErrInvalidServer) {
		t.Fatalf("nil SetPlatformModelSyncStatus = %v, want ErrInvalidServer", err)
	}
}

func TestGatewayRealTCPSlowBodyBoundedAndKeepAlivePreserved(t *testing.T) {
	fixture := newChatFixture(t)
	account, family := controlAccountFixture(t, "tcp-slow-body-account", false, controlTestTime())
	keys := &controlKeyProvider{key: []byte(controlTestKey)}
	accessor := &controlAccountAccessor{account: account, families: []models.FamilyID{family}, found: true}
	activator := &controlAccountActivator{}
	resolver := &chatResolverFake{resolution: fixture.resolution, found: true}
	modelList := &modelListResolverFake{}

	releaseStream := make(chan struct{})
	var releaseOnce sync.Once
	closeReleaseStream := func() {
		releaseOnce.Do(func() { close(releaseStream) })
	}
	t.Cleanup(closeReleaseStream)
	execution := &chatExecutionFake{execute: func(
		ctx context.Context,
		req app.ExecutionRequest,
		_ []accounts.Account,
		_ corerouter.VariantAccessor,
		consumer app.ExecutionEventConsumer,
	) app.ExecutionFailure {
		if req.Stream() {
			if err := consumer(chatContentEvent(t, "part1")); err != nil {
				return app.NoExecutionFailure()
			}
			select {
			case <-ctx.Done():
				return app.NoExecutionFailure()
			case <-releaseStream:
			}
			if err := consumer(chatContentEvent(t, "part2")); err != nil {
				return app.NoExecutionFailure()
			}
			return app.NoExecutionFailure()
		}
		if err := consumer(chatContentEvent(t, "ok")); err != nil {
			return app.NoExecutionFailure()
		}
		return app.NoExecutionFailure()
	}}

	var addr string
	listen := func(network, _ string) (net.Listener, error) {
		if network == "tcp6" {
			return nil, syscall.EAFNOSUPPORT
		}
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			return nil, err
		}
		addr = ln.Addr().String()
		return ln, nil
	}

	server, err := NewServer(keys, accessor, activator, resolver, modelList, execution, listen)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if server.httpServer.ReadTimeout != 0 || server.httpServer.WriteTimeout != 0 {
		t.Fatalf("httpServer ReadTimeout/WriteTimeout = %v/%v, want 0/0", server.httpServer.ReadTimeout, server.httpServer.WriteTimeout)
	}
	const shortBodyTimeout = 100 * time.Millisecond
	server.chatBodyReadTimeout = shortBodyTimeout
	server.controlBodyReadTimeout = shortBodyTimeout

	if err := server.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = server.Shutdown(ctx)
	})
	if err := server.MarkReady(); err != nil {
		t.Fatalf("MarkReady: %v", err)
	}

	readHTTPResponse := func(t *testing.T, conn net.Conn, reader *bufio.Reader, req *http.Request) (int, string) {
		t.Helper()
		if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
			t.Fatalf("SetReadDeadline: %v", err)
		}
		resp, err := http.ReadResponse(reader, req)
		if err != nil {
			t.Fatalf("ReadResponse: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("ReadAll response body: %v", err)
		}
		return resp.StatusCode, string(body)
	}

	t.Run("chat_slow_body_times_out_and_subsequent_keep_alive_and_sse_succeed", func(t *testing.T) {
		slowConn, err := net.DialTimeout("tcp4", addr, 2*time.Second)
		if err != nil {
			t.Fatalf("Dial slow chat: %v", err)
		}
		defer func() { _ = slowConn.Close() }()
		rawSlow := fmt.Sprintf(
			"POST %s HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\nContent-Length: 100\r\n\r\n{\"model\":",
			chatCompletionsPath, addr, controlTestKey,
		)
		if _, err := io.WriteString(slowConn, rawSlow); err != nil {
			t.Fatalf("write slow chat: %v", err)
		}
		status, body := readHTTPResponse(t, slowConn, bufio.NewReader(slowConn), &http.Request{Method: http.MethodPost})
		if status != http.StatusBadRequest || body != testOpenAIErrorBody(codeInvalidRequest) {
			t.Fatalf("slow chat = %d %q, want 400 invalid_request", status, body)
		}
		if resolver.callCount() != 0 || execution.callCount() != 0 {
			t.Fatalf("slow chat reached downstream: resolver=%d execution=%d", resolver.callCount(), execution.callCount())
		}

		// Two healthy requests on the same keep-alive connection separated by > shortBodyTimeout
		// prove SetReadDeadline(time.Time{}) cleared the body deadline.
		keepAliveConn, err := net.DialTimeout("tcp4", addr, 2*time.Second)
		if err != nil {
			t.Fatalf("Dial keep-alive chat: %v", err)
		}
		defer func() { _ = keepAliveConn.Close() }()
		reader := bufio.NewReader(keepAliveConn)
		validBody := validChatRequest(false)
		rawHealthy := fmt.Sprintf(
			"POST %s HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\nContent-Length: %d\r\n\r\n%s",
			chatCompletionsPath, addr, controlTestKey, len(validBody), validBody,
		)
		if _, err := io.WriteString(keepAliveConn, rawHealthy); err != nil {
			t.Fatalf("write healthy chat #1: %v", err)
		}
		if status, body := readHTTPResponse(t, keepAliveConn, reader, &http.Request{Method: http.MethodPost}); status != http.StatusOK || !strings.Contains(body, `"content":"ok"`) {
			t.Fatalf("healthy chat #1 = %d %q", status, body)
		}

		time.Sleep(shortBodyTimeout + 50*time.Millisecond)
		if _, err := io.WriteString(keepAliveConn, rawHealthy); err != nil {
			t.Fatalf("write healthy chat #2: %v", err)
		}
		if status, body := readHTTPResponse(t, keepAliveConn, reader, &http.Request{Method: http.MethodPost}); status != http.StatusOK || !strings.Contains(body, `"content":"ok"`) {
			t.Fatalf("healthy keep-alive chat #2 after >body timeout = %d %q", status, body)
		}

		// SSE stream lasting longer than shortBodyTimeout after the first frame completes cleanly.
		sseConn, err := net.DialTimeout("tcp4", addr, 2*time.Second)
		if err != nil {
			t.Fatalf("Dial SSE chat: %v", err)
		}
		defer func() { _ = sseConn.Close() }()
		streamBody := validChatRequest(true)
		rawStream := fmt.Sprintf(
			"POST %s HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\nConnection: close\r\nContent-Length: %d\r\n\r\n%s",
			chatCompletionsPath, addr, controlTestKey, len(streamBody), streamBody,
		)
		if _, err := io.WriteString(sseConn, rawStream); err != nil {
			t.Fatalf("write SSE chat: %v", err)
		}
		if err := sseConn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
			t.Fatalf("SetReadDeadline SSE: %v", err)
		}
		sseResp, err := http.ReadResponse(bufio.NewReader(sseConn), &http.Request{Method: http.MethodPost})
		if err != nil {
			t.Fatalf("ReadResponse SSE: %v", err)
		}
		defer func() { _ = sseResp.Body.Close() }()
		if sseResp.StatusCode != http.StatusOK {
			t.Fatalf("SSE status = %d, want 200", sseResp.StatusCode)
		}
		sseReader := bufio.NewReader(sseResp.Body)
		firstFrame, err := sseReader.ReadString('\n')
		if err != nil || !strings.Contains(firstFrame, `"content":"part1"`) {
			t.Fatalf("first SSE frame = %q, err=%v", firstFrame, err)
		}
		time.Sleep(shortBodyTimeout + 50*time.Millisecond)
		closeReleaseStream()
		restBytes, err := io.ReadAll(sseReader)
		if err != nil {
			t.Fatalf("ReadAll remaining SSE: %v", err)
		}
		rest := string(restBytes)
		if !strings.Contains(rest, `"content":"part2"`) || !strings.Contains(rest, "data: [DONE]\n\n") {
			t.Fatalf("SSE stream after >body timeout incomplete: %q", rest)
		}
	})

	t.Run("active_account_slow_body_times_out_and_subsequent_keep_alive_succeeds", func(t *testing.T) {
		slowConn, err := net.DialTimeout("tcp4", addr, 2*time.Second)
		if err != nil {
			t.Fatalf("Dial slow active-account: %v", err)
		}
		defer func() { _ = slowConn.Close() }()
		rawSlow := fmt.Sprintf(
			"PUT %s HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\nContent-Length: 64\r\n\r\n{\"account_",
			internalActiveAccountPath, addr, controlManagementWireKey,
		)
		if _, err := io.WriteString(slowConn, rawSlow); err != nil {
			t.Fatalf("write slow active-account: %v", err)
		}
		status, body := readHTTPResponse(t, slowConn, bufio.NewReader(slowConn), &http.Request{Method: http.MethodPut})
		if status != http.StatusBadRequest || body != "{\"error\":\"gateway_invalid_request\"}\n" {
			t.Fatalf("slow active-account = %d %q, want 400 gateway_invalid_request", status, body)
		}
		if accessor.callCount() != 0 || activator.callCount() != 0 {
			t.Fatalf("slow active-account reached downstream: resolve=%d activate=%d", accessor.callCount(), activator.callCount())
		}

		keepAliveConn, err := net.DialTimeout("tcp4", addr, 2*time.Second)
		if err != nil {
			t.Fatalf("Dial keep-alive active-account: %v", err)
		}
		defer func() { _ = keepAliveConn.Close() }()
		reader := bufio.NewReader(keepAliveConn)
		validBody := validControlBody(account.ID)
		rawHealthy := fmt.Sprintf(
			"PUT %s HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\nContent-Length: %d\r\n\r\n%s",
			internalActiveAccountPath, addr, controlManagementWireKey, len(validBody), validBody,
		)
		if _, err := io.WriteString(keepAliveConn, rawHealthy); err != nil {
			t.Fatalf("write healthy active-account #1: %v", err)
		}
		if status, body := readHTTPResponse(t, keepAliveConn, reader, &http.Request{Method: http.MethodPut}); status != http.StatusOK || body != "{\"status\":\"ok\"}\n" {
			t.Fatalf("healthy active-account #1 = %d %q", status, body)
		}

		time.Sleep(shortBodyTimeout + 50*time.Millisecond)
		if _, err := io.WriteString(keepAliveConn, rawHealthy); err != nil {
			t.Fatalf("write healthy active-account #2: %v", err)
		}
		if status, body := readHTTPResponse(t, keepAliveConn, reader, &http.Request{Method: http.MethodPut}); status != http.StatusOK || body != "{\"status\":\"ok\"}\n" {
			t.Fatalf("healthy keep-alive active-account #2 after >body timeout = %d %q", status, body)
		}
	})

	t.Run("models_chunked_stalled_body_rejected_immediately_over_tcp", func(t *testing.T) {
		conn, err := net.DialTimeout("tcp4", addr, 2*time.Second)
		if err != nil {
			t.Fatalf("Dial chunked models: %v", err)
		}
		defer func() { _ = conn.Close() }()
		rawChunked := fmt.Sprintf(
			"GET %s HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\nTransfer-Encoding: chunked\r\n\r\n",
			modelsPath, addr, controlTestKey,
		)
		if _, err := io.WriteString(conn, rawChunked); err != nil {
			t.Fatalf("write chunked models: %v", err)
		}
		status, body := readHTTPResponse(t, conn, bufio.NewReader(conn), &http.Request{Method: http.MethodGet})
		if status != http.StatusBadRequest || body != testOpenAIErrorBody(codeInvalidRequest) {
			t.Fatalf("chunked models = %d %q, want 400 invalid_request", status, body)
		}
		if modelList.callCount() != 0 {
			t.Fatalf("chunked models reached resolver: calls=%d", modelList.callCount())
		}
	})

	t.Run("early_rejections_and_healthz_with_unread_body_do_not_block", func(t *testing.T) {
		cases := []struct {
			name       string
			method     string
			raw        string
			wantStatus int
			wantSubstr string
		}{
			{
				name:   "unauthenticated_healthz_partial_body",
				method: http.MethodGet,
				raw: fmt.Sprintf(
					"GET /healthz HTTP/1.1\r\nHost: %s\r\nContent-Length: 100\r\n\r\npartial",
					addr,
				),
				wantStatus: http.StatusOK,
				wantSubstr: `"status":"ready"`,
			},
			{
				name:   "invalid_host_403_partial_body",
				method: http.MethodPost,
				raw: fmt.Sprintf(
					"POST %s HTTP/1.1\r\nHost: evil.example:8765\r\nContent-Length: 100\r\n\r\npartial",
					chatCompletionsPath,
				),
				wantStatus: http.StatusForbidden,
				wantSubstr: `"code":"permission_denied"`,
			},
			{
				name:   "unauthenticated_chat_401_stalled_chunked",
				method: http.MethodPost,
				raw: fmt.Sprintf(
					"POST %s HTTP/1.1\r\nHost: %s\r\nTransfer-Encoding: chunked\r\n\r\n",
					chatCompletionsPath, addr,
				),
				wantStatus: http.StatusUnauthorized,
				wantSubstr: `"code":"gateway_unauthorized"`,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				conn, err := net.DialTimeout("tcp4", addr, 2*time.Second)
				if err != nil {
					t.Fatalf("Dial: %v", err)
				}
				defer func() { _ = conn.Close() }()
				if _, err := io.WriteString(conn, tc.raw); err != nil {
					t.Fatalf("write: %v", err)
				}
				status, body := readHTTPResponse(t, conn, bufio.NewReader(conn), &http.Request{Method: tc.method})
				if status != tc.wantStatus || !strings.Contains(body, tc.wantSubstr) {
					t.Fatalf("%s = %d %q, want %d containing %q", tc.name, status, body, tc.wantStatus, tc.wantSubstr)
				}
			})
		}
	})

	t.Run("empty_chunked_eof_preserves_keep_alive_connection", func(t *testing.T) {
		conn, err := net.DialTimeout("tcp4", addr, 2*time.Second)
		if err != nil {
			t.Fatalf("Dial empty chunked: %v", err)
		}
		defer func() { _ = conn.Close() }()
		reader := bufio.NewReader(conn)

		emptyChunked := fmt.Sprintf(
			"POST %s HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\nTransfer-Encoding: chunked\r\n\r\n0\r\n\r\n",
			chatCompletionsPath, addr, controlTestKey,
		)
		if _, err := io.WriteString(conn, emptyChunked); err != nil {
			t.Fatalf("write empty chunked: %v", err)
		}
		status, body := readHTTPResponse(t, conn, reader, &http.Request{Method: http.MethodPost})
		if status != http.StatusBadRequest || body != testOpenAIErrorBody(codeInvalidRequest) {
			t.Fatalf("empty chunked chat = %d %q, want 400 invalid_request", status, body)
		}

		validBody := validChatRequest(false)
		followUp := fmt.Sprintf(
			"POST %s HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\nContent-Length: %d\r\n\r\n%s",
			chatCompletionsPath, addr, controlTestKey, len(validBody), validBody,
		)
		if _, err := io.WriteString(conn, followUp); err != nil {
			t.Fatalf("write follow-up chat on same keep-alive conn: %v", err)
		}
		status, body = readHTTPResponse(t, conn, reader, &http.Request{Method: http.MethodPost})
		if status != http.StatusOK || !strings.Contains(body, `"content":"ok"`) {
			t.Fatalf("follow-up chat after empty chunked EOF = %d %q, want 200 ok", status, body)
		}
	})

	t.Run("oversized_stalled_chunked_active_account_rejects_before_deadline", func(t *testing.T) {
		var longAddr string
		longListen := func(network, _ string) (net.Listener, error) {
			if network == "tcp6" {
				return nil, syscall.EAFNOSUPPORT
			}
			ln, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				return nil, err
			}
			longAddr = ln.Addr().String()
			return ln, nil
		}
		longAccessor := &controlAccountAccessor{account: account, families: []models.FamilyID{family}, found: true}
		longActivator := &controlAccountActivator{}
		longServer, err := NewServer(keys, longAccessor, longActivator, resolver, modelList, execution, longListen)
		if err != nil {
			t.Fatalf("NewServer: %v", err)
		}
		longServer.controlBodyReadTimeout = 5 * time.Second
		if err := longServer.Start(); err != nil {
			t.Fatalf("Start: %v", err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_ = longServer.Shutdown(ctx)
		})
		if err := longServer.MarkReady(); err != nil {
			t.Fatalf("MarkReady: %v", err)
		}

		conn, err := net.DialTimeout("tcp4", longAddr, 2*time.Second)
		if err != nil {
			t.Fatalf("Dial oversized chunked: %v", err)
		}
		defer func() { _ = conn.Close() }()
		chunk := strings.Repeat("a", maxInternalControlBytes+1024)
		raw := fmt.Sprintf(
			"PUT %s HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\nTransfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n",
			internalActiveAccountPath, longAddr, controlManagementWireKey, len(chunk), chunk,
		)
		start := time.Now()
		if _, err := io.WriteString(conn, raw); err != nil {
			t.Fatalf("write oversized chunked: %v", err)
		}
		if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
			t.Fatalf("SetReadDeadline: %v", err)
		}
		resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodPut})
		if err != nil {
			t.Fatalf("ReadResponse oversized stalled chunked: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		respBody, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("ReadAll: %v", err)
		}
		elapsed := time.Since(start)
		if resp.StatusCode != http.StatusBadRequest || string(respBody) != "{\"error\":\"gateway_invalid_request\"}\n" {
			t.Fatalf("oversized chunked = %d %q, want 400 gateway_invalid_request", resp.StatusCode, string(respBody))
		}
		if elapsed >= time.Second {
			t.Fatalf("oversized stalled chunked took %v (waited for body read deadline instead of aborting immediately)", elapsed)
		}
		if longAccessor.callCount() != 0 || longActivator.callCount() != 0 {
			t.Fatalf("oversized chunked reached downstream: resolve=%d activate=%d", longAccessor.callCount(), longActivator.callCount())
		}
	})
}
