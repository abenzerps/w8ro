package gateway

import (
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
)

const hostRejectionBody = "{\"error\":{\"message\":\"The request is not permitted by this gateway.\",\"type\":\"permission_error\",\"code\":\"permission_denied\"}}\n"

func TestHostGuardPrecedesAdmissionRoutingAndAuthentication(t *testing.T) {
	for _, stopping := range []bool{false, true} {
		name := "serving"
		if stopping {
			name = "stopping"
		}
		t.Run(name, func(t *testing.T) {
			keys := &controlKeyProvider{key: []byte(controlTestKey)}
			calls := &countingSuite{}
			server, err := NewServer(keys, &calls.acc, &calls.act, &calls.hostModel, &calls.modelList, &calls.chat, net.Listen)
			if err != nil {
				t.Fatal(err)
			}
			if stopping {
				if err := server.Shutdown(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			spyCalls := 0
			guardedSpy := server.guardHost(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { spyCalls++ }))
			for _, path := range []string{"/healthz", modelsPath, chatCompletionsPath, internalActiveAccountPath, internalExecutionObservationsPath, "/a/../healthz", "//healthz", "/unknown"} {
				for _, host := range []string{"evil.example", "evil.invalid:8765", "127.0.0.1:9999", "LOCALHOST:8765", "localhost", "127.0.0.1", "[::1]", "", "localhost.:8765", "127.0.0.1:80", "127.0.0.1:08765", "[0:0:0:0:0:0:0:1]:8765"} {
					request := gatewayHTTPRequest(http.MethodGet, path, nil)
					request.Host = host
					request.Header.Set("Authorization", "Bearer "+controlTestKey)
					response := httptest.NewRecorder()
					server.httpServer.Handler.ServeHTTP(response, request)
					assertHostRejection(t, response)
					spyResp := httptest.NewRecorder()
					guardedSpy.ServeHTTP(spyResp, request)
					assertHostRejection(t, spyResp)
				}
				for _, host := range []string{Address, "localhost:8765", "[::1]:8765", "evil.invalid:8765"} {
					request := httptest.NewRequest(http.MethodGet, "http://"+host+path, nil)
					request.Host = Address
					response := httptest.NewRecorder()
					server.httpServer.Handler.ServeHTTP(response, request)
					assertHostRejection(t, response)
					spyResp := httptest.NewRecorder()
					guardedSpy.ServeHTTP(spyResp, request)
					assertHostRejection(t, spyResp)
				}
			}
			if keys.callCount() != 0 || calls.total() != 0 || spyCalls != 0 {
				t.Fatalf("Host rejection reached auth/handler: %d / %d / %d", keys.callCount(), calls.total(), spyCalls)
			}
		})
	}
}

func assertHostRejection(t *testing.T, response *httptest.ResponseRecorder) {
	t.Helper()
	if response.Code != http.StatusForbidden || response.Body.String() != hostRejectionBody {
		t.Fatalf("Host rejection = %d %q", response.Code, response.Body.String())
	}
	if response.Header().Get("Content-Type") != "application/json" || response.Header().Get("W8-State-Schema-Max") != "" || response.Header().Get("Location") != "" {
		t.Fatalf("Host rejection headers = %v", response.Header())
	}
}

func TestProductionHostAllowlistExcludesEphemeralAuthority(t *testing.T) {
	server := productionGatewayTestServer(t)
	for _, host := range []string{Address, "localhost:8765", "[::1]:8765"} {
		request := gatewayHTTPRequest(http.MethodGet, "/healthz", nil)
		request.Host = host
		response := httptest.NewRecorder()
		server.httpServer.Handler.ServeHTTP(response, request)
		if response.Code != http.StatusOK || response.Header().Get("W8-State-Schema-Max") != "" {
			t.Fatalf("canonical Host %q rejected or emitted removed schema header: %d %v", host, response.Code, response.Header())
		}
	}
	for _, host := range []string{"127.0.0.1:43210", "localhost:43210", "[::1]:43210", "127.0.0.1:9999", "evil.example", ""} {
		request := gatewayHTTPRequest(http.MethodGet, "/healthz", nil)
		request.Host = host
		response := httptest.NewRecorder()
		server.httpServer.Handler.ServeHTTP(response, request)
		assertHostRejection(t, response)
	}
}

func TestDualListenersRejectAbsoluteFormOnTheWire(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := productionGatewayTestServer(t)
		first, second := startDualPipeServer(t, server)
		for _, listener := range []*pipeListener{first, second} {
			for _, target := range []string{"http://127.0.0.1:8765/healthz", "http://evil.invalid:8765/healthz"} {
				response, client, _ := pipeHTTPRequest(t, listener, target, Address)
				body, err := io.ReadAll(response.Body)
				if err != nil || response.StatusCode != http.StatusForbidden || string(body) != hostRejectionBody || response.Header.Get("W8-State-Schema-Max") != "" {
					t.Fatalf("absolute-form rejection = %d %q / %v", response.StatusCode, body, err)
				}
				_ = client.Close()
			}
		}
		if err := server.Shutdown(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := server.Wait(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestBoundListenerDerivesSingleLoopbackHostAllowlist(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		listener := newPipeListener(t, "127.0.0.1:43210")
		calls := 0
		server := gatewayTestServerWithListener(t, func(network, _ string) (net.Listener, error) {
			if network == "tcp6" {
				return nil, syscall.EAFNOSUPPORT
			}
			calls++
			return listener, nil
		})
		if err := server.Start(); err != nil || calls != 1 {
			t.Fatalf("isolated start = %v, bind calls = %d", err, calls)
		}
		for _, host := range []string{"127.0.0.1:43210", "localhost:43210", "[::1]:43210"} {
			response := httptest.NewRecorder()
			request := gatewayHTTPRequest(http.MethodGet, "/healthz", nil)
			request.Host = host
			server.httpServer.Handler.ServeHTTP(response, request)
			if response.Code != http.StatusOK {
				t.Fatalf("bound port authority %q rejected: %d", host, response.Code)
			}
		}
		for _, host := range []string{Address, "localhost:8765", "[::1]:8765", "127.0.0.1:43211", "127.0.0.1:9999", "evil.example", ""} {
			response := httptest.NewRecorder()
			request := gatewayHTTPRequest(http.MethodGet, "/healthz", nil)
			request.Host = host
			server.httpServer.Handler.ServeHTTP(response, request)
			assertHostRejection(t, response)
		}
		if err := server.Shutdown(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := server.Wait(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestStartRejectsNonLoopbackAndMismatchedPortListeners(t *testing.T) {
	t.Run("non_loopback", func(t *testing.T) {
		for _, addr := range []string{"0.0.0.0:43210", "127.0.0.2:43210"} {
			listener := newPipeListener(t, addr)
			server := gatewayTestServerWithListener(t, singleIPv4GatewayListener(func(string, string) (net.Listener, error) {
				return listener, nil
			}))
			if err := server.Start(); !errors.Is(err, ErrInvalidServer) {
				t.Fatalf("Start(%s) = %v, want ErrInvalidServer", addr, err)
			}
			select {
			case <-listener.closed:
			default:
				t.Fatalf("rejected listener %s remained open", addr)
			}
		}
	})

	t.Run("mismatched_ipv6_port", func(t *testing.T) {
		first := newPipeListener(t, "127.0.0.1:43210")
		second := newPipeListener(t, "[::1]:43211")
		server := gatewayTestServerWithListener(t, func(network, _ string) (net.Listener, error) {
			if network == "tcp4" {
				return first, nil
			}
			return second, nil
		})
		if err := server.Start(); !errors.Is(err, ErrInvalidServer) {
			t.Fatalf("Start(mismatched ports) = %v, want ErrInvalidServer", err)
		}
		for _, listener := range []*pipeListener{first, second} {
			select {
			case <-listener.closed:
			default:
				t.Fatal("mismatched listener remained open")
			}
		}
	})
}

func TestHostGuardConcurrentReadsDuringStartAreRaceFree(t *testing.T) {
	server := gatewayTestServer(t)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					rec := httptest.NewRecorder()
					req := gatewayHTTPRequest(http.MethodGet, "/healthz", nil)
					req.Host = Address
					server.httpServer.Handler.ServeHTTP(rec, req)
				}
			}
		}()
	}
	if err := server.Start(); err != nil {
		close(stop)
		wg.Wait()
		t.Fatal(err)
	}
	addr := gatewayServerAddress(t, server)
	rec := httptest.NewRecorder()
	req := gatewayHTTPRequest(http.MethodGet, "/healthz", nil)
	req.Host = addr
	server.httpServer.Handler.ServeHTTP(rec, req)
	close(stop)
	wg.Wait()
	if rec.Code != http.StatusOK {
		t.Fatalf("bound Host %q rejected: %d", addr, rec.Code)
	}
	if err := server.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := server.Wait(); err != nil {
		t.Fatal(err)
	}
}

func FuzzGatewayHostGuard(f *testing.F) {
	for _, host := range []string{Address, "localhost:8765", "[::1]:8765", "", "LOCALHOST:8765", "localhost.:8765", "127.0.0.1:43210", "evil.invalid:8765", "localhost", "localhost:8765\x00"} {
		f.Add(host, false)
		f.Add(host, true)
	}
	server, err := NewServer(&foundationKeyProvider{}, &foundationAccountAccessor{}, &foundationAccountActivator{}, &foundationHostModelResolver{}, &foundationModelListResolver{}, &foundationChatExecution{}, net.Listen)
	if err != nil {
		f.Fatal(err)
	}
	handler := server.guardHost(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	f.Fuzz(func(t *testing.T, host string, absolute bool) {
		request := httptest.NewRequest(http.MethodGet, "/healthz", nil)
		request.Host = host
		if absolute {
			request.URL.Scheme = "http"
			request.URL.Host = host
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if !absolute && (host == Address || host == "localhost:8765" || host == "[::1]:8765") {
			if response.Code != http.StatusNoContent {
				t.Fatal("allowed origin-form Host rejected")
			}
		} else {
			assertHostRejection(t, response)
		}
	})
}
