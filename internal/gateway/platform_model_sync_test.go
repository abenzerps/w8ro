package gateway

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
)

func TestPlatformModelSyncRequiresManagementPurposeAndSafeHost(t *testing.T) {
	const platform = "SENTINEL_PLATFORM_KEY_123456789"
	const generic = "SENTINEL_GENERIC_KEY_1234567890"
	management := bytes.Repeat([]byte("SENTINEL"), 4)
	managementWire := base64.RawURLEncoding.EncodeToString(management)
	verifier, err := app.NewGenericAPIKeyVerifierFromRaw([]byte(generic))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, key, host string
		want            int
	}{
		{"management", managementWire, Address, 200},
		{"platform", platform, Address, 401},
		{"generic", generic, Address, 401},
		{"missing", "", Address, 401},
		{"host", managementWire, "sentinel.invalid", 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := &dynamicCredentialProvider{slots: 1}
			provider.setGen(1, func() (GatewayCredentials, error) {
				return NewGatewayCredentials([][]byte{[]byte(platform)}, []app.GenericAPIKeyVerifier{verifier}, management)
			})
			counting := &countingSuite{}
			server, err := NewServer(provider, &counting.acc, &counting.act, &counting.hostModel, &counting.modelList, &counting.chat, net.Listen)
			if err != nil {
				t.Fatal(err)
			}
			if err := server.MarkReady(); err != nil {
				t.Fatal(err)
			}
			reads := 0
			if err := server.SetPlatformModelSyncStatus(func(id string) (app.PlatformModelSyncStatus, app.PlatformSyncCodeAllowlist, bool) {
				reads++
				return app.PlatformModelSyncStatus{Result: "not_attempted"}, app.PlatformSyncCodeAllowlist{}, id == "openclaw"
			}); err != nil {
				t.Fatal(err)
			}
			req := gatewayHTTPRequest(http.MethodGet, "http://"+Address+internalPlatformModelSyncPrefix+"openclaw", nil)
			req.Host = tc.host
			if tc.key != "" {
				req.Header.Set("Authorization", "Bearer "+tc.key)
			}
			rec := httptest.NewRecorder()
			server.httpServer.Handler.ServeHTTP(rec, req)
			if rec.Code != tc.want || counting.total() != 0 || (reads != 0) != (tc.want == 200) {
				t.Fatalf("HTTP=%d reads=%d downstream=%d", rec.Code, reads, counting.total())
			}
			if tc.want == 200 && rec.Body.String() != "{\"result\":\"not_attempted\"}\n" {
				t.Fatalf("unexpected body: %s", rec.Body.String())
			}
			if strings.Contains(rec.Body.String(), "SENTINEL") || rec.Body.Len() > 4096 {
				t.Fatal("unsafe control response")
			}
		})
	}
}

func TestPlatformModelSyncClosedResponseAndRequests(t *testing.T) {
	management := bytes.Repeat([]byte("SENTINEL"), 4)
	wire := base64.RawURLEncoding.EncodeToString(management)
	provider := &dynamicCredentialProvider{slots: 1}
	provider.setGen(1, func() (GatewayCredentials, error) { return NewGatewayCredentials([][]byte{nil}, nil, management) })
	counting := &countingSuite{}
	server, err := NewServer(provider, &counting.acc, &counting.act, &counting.hostModel, &counting.modelList, &counting.chat, net.Listen)
	if err != nil {
		t.Fatal(err)
	}
	if err := server.MarkReady(); err != nil {
		t.Fatal(err)
	}
	openclawAllowlist, err := (app.PlatformDescriptor{
		ID:                  "openclaw",
		DisplayName:         "OpenClaw",
		CustomEndpointName:  "w8ro.com",
		Protocol:            "sentinel",
		Capabilities:        []app.PlatformCapability{app.PlatformCapabilityInspect, app.PlatformCapabilityPlan, app.PlatformCapabilityApply, app.PlatformCapabilityStaticModelList},
		ModelSyncErrorCodes: []app.PlatformErrorCode{"openclaw_validation_unavailable"},
	}).SyncCodeAllowlist()
	if err != nil {
		t.Fatal(err)
	}
	hermesAllowlist, err := (app.PlatformDescriptor{
		ID:                  "hermes",
		DisplayName:         "Hermes",
		CustomEndpointName:  "w8ro.com",
		Protocol:            "sentinel",
		Capabilities:        []app.PlatformCapability{app.PlatformCapabilityInspect, app.PlatformCapabilityPlan, app.PlatformCapabilityApply, app.PlatformCapabilityStaticModelList},
		ModelSyncErrorCodes: []app.PlatformErrorCode{"hermes_apply_stale"},
	}).SyncCodeAllowlist()
	if err != nil {
		t.Fatal(err)
	}
	status := app.PlatformModelSyncStatus{Result: "failed", Models: "pending", Code: "openclaw_validation_unavailable", CompletedAt: "2026-11-14T05:00:00Z"}
	activeAllowlist := openclawAllowlist
	reads := 0
	if err := server.SetPlatformModelSyncStatus(func(id string) (app.PlatformModelSyncStatus, app.PlatformSyncCodeAllowlist, bool) {
		reads++
		return status, activeAllowlist, id == "openclaw"
	}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		method, suffix string
		want           int
	}{
		{http.MethodGet, "openclaw", 200},
		{http.MethodPost, "openclaw", 405},
		{http.MethodHead, "openclaw", 405},
		{http.MethodGet, "unknown", 404},
		{http.MethodGet, "hermes", 404},
		{http.MethodGet, "", 400},
		{http.MethodGet, "openclaw/SENTINEL", 400},
		{http.MethodGet, "openclaw?SENTINEL=private", 400},
		{http.MethodGet, "../SENTINEL", 400},
		{http.MethodPost, "open%63law", 400},
	} {
		t.Run(tc.method+tc.suffix, func(t *testing.T) {
			req := gatewayHTTPRequest(tc.method, "http://"+Address+internalPlatformModelSyncPrefix+tc.suffix, nil)
			req.Header.Set("Authorization", "Bearer "+wire)
			rec := httptest.NewRecorder()
			before := reads
			server.httpServer.Handler.ServeHTTP(rec, req)
			if rec.Code != tc.want || rec.Body.Len() > 4096 || strings.Contains(rec.Body.String(), "SENTINEL") || rec.Header().Get("Location") != "" {
				t.Fatalf("HTTP=%d body=%s", rec.Code, rec.Body.String())
			}
			if tc.want == 400 || tc.want == 405 {
				if reads != before {
					t.Fatal("invalid request read snapshot")
				}
			}
			if tc.want == 405 && rec.Header().Get("Allow") != http.MethodGet {
				t.Fatal("missing Allow")
			}
			if tc.want == 200 {
				var decoded app.PlatformModelSyncStatus
				if json.Unmarshal(rec.Body.Bytes(), &decoded) != nil || decoded != status || rec.Header().Get("Cache-Control") != "no-store" {
					t.Fatal("public snapshot changed")
				}
			}
		})
	}
	// Unknown code, foreign-platform code, and mismatched allowlist must all fail closed with 503.
	for _, tc := range []struct {
		name      string
		code      app.PlatformErrorCode
		allowlist app.PlatformSyncCodeAllowlist
	}{
		{"unknown_code", "sentinel_private", openclawAllowlist},
		{"foreign_code", "hermes_apply_stale", openclawAllowlist},
		{"mismatched_allowlist", "hermes_apply_stale", hermesAllowlist},
		{"core_only_rejects_adapter_code", "openclaw_validation_unavailable", app.PlatformSyncCodeAllowlist{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status.Code = tc.code
			activeAllowlist = tc.allowlist
			req := gatewayHTTPRequest(http.MethodGet, "http://"+Address+internalPlatformModelSyncPrefix+"openclaw", nil)
			req.Header.Set("Authorization", "Bearer "+wire)
			rec := httptest.NewRecorder()
			server.httpServer.Handler.ServeHTTP(rec, req)
			if rec.Code != 503 || strings.Contains(rec.Body.String(), string(tc.code)) {
				t.Fatalf("%s: HTTP=%d body=%s", tc.name, rec.Code, rec.Body.String())
			}
		})
	}
}

func TestPlatformModelSyncRoutingRejectsAliasesWithoutReflectingPaths(t *testing.T) {
	management := bytes.Repeat([]byte("SENTINEL"), 4)
	wire := base64.RawURLEncoding.EncodeToString(management)
	provider := &dynamicCredentialProvider{slots: 1}
	provider.setGen(1, func() (GatewayCredentials, error) { return NewGatewayCredentials([][]byte{nil}, nil, management) })
	counting := &countingSuite{}
	server, err := NewServer(provider, &counting.acc, &counting.act, &counting.hostModel, &counting.modelList, &counting.chat, net.Listen)
	if err != nil {
		t.Fatal(err)
	}
	if err := server.MarkReady(); err != nil {
		t.Fatal(err)
	}
	reads := 0
	if err := server.SetPlatformModelSyncStatus(func(id string) (app.PlatformModelSyncStatus, app.PlatformSyncCodeAllowlist, bool) {
		reads++
		return app.PlatformModelSyncStatus{Result: "not_attempted"}, app.PlatformSyncCodeAllowlist{}, id == "openclaw"
	}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path                  string
		authorized, anonymous int
	}{
		{internalPlatformModelSyncPrefix + "openclaw", 200, 401},
		{"/internal/v1/platform-model-sync-foo", 404, 404},
		{"/internal/v1/platform-model-sync", 404, 404},
		{internalPlatformModelSyncPrefix + "open%63law", 400, 401},
		{"/internal/v1/platform-model-sync%2fopenclaw", 400, 401},
		{"//internal/v1/platform-model-sync/SENTINEL_PRIVATE", 400, 400},
		{"/a/../internal/v1/platform-model-sync/SENTINEL_PRIVATE", 400, 400},
		{"//internal/v1/platform-model-sync/", 400, 400},
	} {
		for _, authorized := range []bool{false, true} {
			req := gatewayHTTPRequest(http.MethodGet, "http://"+Address+tc.path, nil)
			if strings.Contains(tc.path, "%") && req.URL.RawPath == "" {
				t.Fatal("fixture did not preserve encoded spelling")
			}
			want := tc.anonymous
			if authorized {
				req.Header.Set("Authorization", "Bearer "+wire)
				want = tc.authorized
			}
			rec := httptest.NewRecorder()
			before := reads
			server.httpServer.Handler.ServeHTTP(rec, req)
			if rec.Code != want || rec.Header().Get("Location") != "" || strings.Contains(rec.Body.String(), "SENTINEL") {
				t.Errorf("path=%q authorized=%t HTTP=%d want=%d body=%q", tc.path, authorized, rec.Code, want, rec.Body.String())
			}
			if (reads != before) != (want == 200) || counting.total() != 0 {
				t.Fatal("rejected alias read snapshot or called downstream")
			}
		}
	}
}

func TestPlatformModelSyncRequiresReadyGateway(t *testing.T) {
	management := bytes.Repeat([]byte("SENTINEL"), 4)
	wire := base64.RawURLEncoding.EncodeToString(management)
	provider := &dynamicCredentialProvider{slots: 1}
	provider.setGen(1, func() (GatewayCredentials, error) { return NewGatewayCredentials([][]byte{nil}, nil, management) })
	counting := &countingSuite{}
	server, err := NewServer(provider, &counting.acc, &counting.act, &counting.hostModel, &counting.modelList, &counting.chat, net.Listen)
	if err != nil {
		t.Fatal(err)
	}
	reads := 0
	if err := server.SetPlatformModelSyncStatus(func(string) (app.PlatformModelSyncStatus, app.PlatformSyncCodeAllowlist, bool) {
		reads++
		return app.PlatformModelSyncStatus{Result: "not_attempted"}, app.PlatformSyncCodeAllowlist{}, true
	}); err != nil {
		t.Fatal(err)
	}
	for _, state := range []Status{StatusStarting, StatusReady, StatusDegraded} {
		if state == StatusReady {
			if err := server.MarkReady(); err != nil {
				t.Fatal(err)
			}
		} else if state == StatusDegraded {
			if err := server.MarkDegraded(); err != nil {
				t.Fatal(err)
			}
		}
		req := gatewayHTTPRequest(http.MethodGet, "http://"+Address+internalPlatformModelSyncPrefix+"openclaw", nil)
		req.Header.Set("Authorization", "Bearer "+wire)
		rec := httptest.NewRecorder()
		before := reads
		server.httpServer.Handler.ServeHTTP(rec, req)
		if state == StatusStarting {
			if rec.Code != 503 || rec.Body.String() != "{\"error\":\"runtime_unavailable\"}\n" || reads != before {
				t.Errorf("starting HTTP=%d body=%q reads=%d", rec.Code, rec.Body.String(), reads-before)
			}
		} else if rec.Code != 200 || reads != before+1 {
			t.Fatalf("state=%s HTTP=%d", state, rec.Code)
		}
	}
}
