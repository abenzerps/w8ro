package gateway

import (
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

type constructorDependencies struct {
	foundationKeyProvider
	foundationAccountAccessor
	foundationAccountActivator
	foundationHostModelResolver
	foundationModelListResolver
	controlObservationExecution
	mockCompatibilityDiagnostics
	slots int
}

func (d *constructorDependencies) GatewayKeySlots() int { return d.slots }

func TestServerConstructorRejectsNilDependenciesAndInvalidKeySlots(t *testing.T) {
	for index := range 6 {
		for _, typedNil := range []bool{false, true} {
			deps := make([]*constructorDependencies, 6)
			for i := range deps {
				deps[i] = &constructorDependencies{slots: 1}
			}
			deps[index] = nil
			var keys GatewayCredentialProvider = deps[0]
			var accessor ActiveAccountAccessor = deps[1]
			var activator AccountActivator = deps[2]
			var resolver HostModelResolver = deps[3]
			var list ModelListResolver = deps[4]
			var execution ChatExecution = deps[5]
			if !typedNil {
				switch index {
				case 0:
					keys = nil
				case 1:
					accessor = nil
				case 2:
					activator = nil
				case 3:
					resolver = nil
				case 4:
					list = nil
				case 5:
					execution = nil
				}
			}
			server, err := NewServer(keys, accessor, activator, resolver, list, execution, net.Listen)
			if server != nil || !errors.Is(err, ErrInvalidServer) || err.Error() != "gateway_invalid_server" {
				t.Fatalf("dependency %d typed nil %v = %v, %v", index, typedNil, server, err)
			}
		}
	}
	for _, slots := range []int{-1, 0, 1, maxGatewayKeySlots, maxGatewayKeySlots + 1} {
		dep := &constructorDependencies{slots: slots}
		server, err := NewServer(dep, dep, dep, dep, dep, dep, net.Listen)
		if slots > 0 && slots <= maxGatewayKeySlots {
			if err != nil || server == nil || server.gatewayKeySlots != slots {
				t.Fatalf("valid slots %d = %v, %v", slots, server, err)
			}
		} else if server != nil || !errors.Is(err, ErrInvalidServer) {
			t.Fatalf("invalid slots %d = %v, %v", slots, server, err)
		}
	}
}

func TestServerConstructorBindsDiagnosticsInDependencyOrder(t *testing.T) {
	for first := range 6 {
		deps := []any{&foundationHostModelResolver{}, &foundationAccountAccessor{}, &foundationKeyProvider{}, &foundationChatExecution{}, &foundationAccountActivator{}, &foundationModelListResolver{}}
		for i := first; i < len(deps); i++ {
			deps[i] = &constructorDependencies{slots: 1}
		}
		server, err := NewServer(deps[2].(GatewayCredentialProvider), deps[1].(ActiveAccountAccessor), deps[4].(AccountActivator), deps[0].(HostModelResolver), deps[5].(ModelListResolver), deps[3].(ChatExecution), net.Listen)
		if err != nil || server.compatibilityDiagnostics != deps[first] {
			t.Fatalf("diagnostics precedence %d = %v, %v", first, server, err)
		}
		if first <= 3 {
			if server.executionObservations != deps[3] {
				t.Fatal("execution observation accessor was not bound")
			}
		} else if server.executionObservations != nil {
			t.Fatal("plain execution acquired an observation accessor")
		}
	}
}

func TestServerConstructorPreservesHTTPDefaultsAndFallbackRoutes(t *testing.T) {
	server := productionGatewayTestServer(t)
	if server.httpServer.MaxHeaderBytes != 0 || server.httpServer.ReadTimeout != 0 || server.httpServer.Addr != "" ||
		server.httpServer.TLSConfig != nil || server.httpServer.ConnContext != nil || server.httpServer.ConnState != nil || server.httpServer.ErrorLog == nil {
		t.Fatal("HTTP server acquired unexpected defaults or missing safe ErrorLog")
	}
	for _, path := range []string{"/unknown", "/internal/v1/active-account/"} {
		recorder := httptest.NewRecorder()
		server.httpServer.Handler.ServeHTTP(recorder, gatewayHTTPRequest(http.MethodGet, path, nil))
		if recorder.Code != http.StatusNotFound || recorder.Body.String() != "404 page not found\n" {
			t.Fatalf("fallback route %s = %d %q", path, recorder.Code, recorder.Body.String())
		}
	}
	for _, path := range []string{modelsPath, chatCompletionsPath, "/v1/chat/completions/", internalActiveAccountPath, internalExecutionObservationsPath, internalPlatformModelSyncPrefix + "openclaw"} {
		recorder := httptest.NewRecorder()
		server.httpServer.Handler.ServeHTTP(recorder, gatewayHTTPRequest(http.MethodGet, path, nil))
		if recorder.Code != http.StatusUnauthorized {
			t.Fatalf("protected route %s returned %d %q, want 401", path, recorder.Code, recorder.Body.String())
		}
		if path == "/v1/chat/completions/" {
			assertGatewayResponse(t, recorder, http.StatusUnauthorized, testOpenAIErrorBody(codeGatewayUnauthorized))
			if got := recorder.Header().Get("Cache-Control"); got != "" {
				t.Fatalf("401 on %s set unexpected Cache-Control %q", path, got)
			}
		}
	}
}
