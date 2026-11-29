package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/tui"
)

type stubStateSource struct {
	snapshot app.StateSnapshot
	err      error
	loaded   bool
}

func (s *stubStateSource) Load(ctx context.Context) (app.StateSnapshot, error) {
	s.loaded = true
	return s.snapshot, s.err
}

func makeTestGenericAPIKey(t *testing.T, id, name, createdAtStr string) app.GenericAPIKey {
	t.Helper()
	keyID, err := app.ParseGenericAPIKeyID(id)
	if err != nil {
		t.Fatalf("ParseGenericAPIKeyID(%q) error = %v", id, err)
	}
	verifier, err := app.NewGenericAPIKeyVerifierFromRaw(bytes.Repeat([]byte("k"), 32))
	if err != nil {
		t.Fatalf("NewGenericAPIKeyVerifierFromRaw error = %v", err)
	}
	label, err := accounts.ParseDisplayLabel(name)
	if err != nil {
		t.Fatalf("ParseDisplayLabel(%q) error = %v", name, err)
	}
	ts, err := accounts.ParseTimestamp(createdAtStr)
	if err != nil {
		t.Fatalf("ParseTimestamp(%q) error = %v", createdAtStr, err)
	}
	return app.GenericAPIKey{
		ID:        keyID,
		Name:      label,
		CreatedAt: ts,
		Verifier:  verifier,
	}
}

func makeTestManagementCredential(t *testing.T) *app.ManagementCredential {
	t.Helper()
	cred, err := app.NewManagementCredential(bytes.Repeat([]byte{0x42}, 32))
	if err != nil {
		t.Fatalf("NewManagementCredential failed: %v", err)
	}
	return cred
}

type testTransportFunc func(*http.Request) (*http.Response, error)

func (f testTransportFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestTUIAPIKeysAdapter_Schema2_Success(t *testing.T) {
	key1 := makeTestGenericAPIKey(t, "key-1", "Admin Key", "2026-10-11T10:00:00Z")
	key2 := makeTestGenericAPIKey(t, "key-2", "Dev Key", "2026-10-11T11:00:00Z")
	mgmtCred := makeTestManagementCredential(t)

	source := &stubStateSource{
		snapshot: app.StateSnapshot{
			SchemaVersion:        2,
			Revision:             1,
			ManagementCredential: mgmtCred,
			GenericAPIKeys:       []app.GenericAPIKey{key1, key2},
		},
	}

	adapter := tuiAPIKeysAdapter{stateSource: source}
	var rows []tui.APIKeyRow
	rows, err := adapter.ReadAPIKeys(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("expected 2 rows, got %d", len(rows))
	}
	if rows[0].KeyID != "key-1" || rows[0].Name != "Admin Key" {
		t.Errorf("unexpected row 0: %+v", rows[0])
	}
	if rows[1].KeyID != "key-2" || rows[1].Name != "Dev Key" {
		t.Errorf("unexpected row 1: %+v", rows[1])
	}
	if !source.loaded {
		t.Error("expected Load to be called")
	}
}

func TestTUIAPIKeysAdapter_Schema1_Empty(t *testing.T) {
	source := &stubStateSource{
		snapshot: app.StateSnapshot{
			SchemaVersion: 1,
			Revision:      1,
		},
	}

	adapter := tuiAPIKeysAdapter{stateSource: source}
	rows, err := adapter.ReadAPIKeys(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("expected 0 rows for Schema 1, got %d", len(rows))
	}
	if !source.loaded {
		t.Error("expected Load to be called")
	}
}

func TestTUIAPIKeysAdapter_AbsentSnapshot(t *testing.T) {
	source := &stubStateSource{
		snapshot: app.StateSnapshot{},
	}

	adapter := tuiAPIKeysAdapter{stateSource: source}
	rows, err := adapter.ReadAPIKeys(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("expected empty rows for absent snapshot, got %v", rows)
	}
}

func TestTUIAPIKeysAdapter_CorruptState_Error(t *testing.T) {
	expectedErr := errors.New("corrupt disk file")
	source := &stubStateSource{
		err: expectedErr,
	}

	adapter := tuiAPIKeysAdapter{stateSource: source}
	_, err := adapter.ReadAPIKeys(context.Background())
	if err == nil {
		t.Fatal("expected error on Load failure")
	}
}

func TestTUIActivationAvailabilityAdapter_Schema2_ServingAndManagementReady(t *testing.T) {
	mgmtCred := makeTestManagementCredential(t)
	source := &stubStateSource{
		snapshot: app.StateSnapshot{
			SchemaVersion:        2,
			Revision:             1,
			ManagementCredential: mgmtCred,
		},
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ready","serving":true}`))
	}))
	defer server.Close()

	adapter := tuiActivationAvailabilityAdapter{
		address:     server.Listener.Addr().String(),
		httpClient:  server.Client(),
		stateSource: source,
	}

	avail, err := adapter.ReadActivationAvailability(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !avail.GatewayServing {
		t.Error("expected GatewayServing = true")
	}
	if !avail.ManagementReady {
		t.Error("expected ManagementReady = true")
	}
}

func TestTUIActivationAvailabilityAdapter_Schema2_DegradedGateway(t *testing.T) {
	mgmtCred := makeTestManagementCredential(t)
	source := &stubStateSource{
		snapshot: app.StateSnapshot{
			SchemaVersion:        2,
			Revision:             1,
			ManagementCredential: mgmtCred,
		},
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"degraded","serving":true}`))
	}))
	defer server.Close()

	adapter := tuiActivationAvailabilityAdapter{
		address:     server.Listener.Addr().String(),
		httpClient:  server.Client(),
		stateSource: source,
	}

	avail, err := adapter.ReadActivationAvailability(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !avail.GatewayServing {
		t.Error("expected GatewayServing = true for degraded gateway")
	}
	if !avail.ManagementReady {
		t.Error("expected ManagementReady = true")
	}
}

func TestTUIActivationAvailabilityAdapter_ConnectionRefused_NotRunning(t *testing.T) {
	mgmtCred := makeTestManagementCredential(t)
	source := &stubStateSource{
		snapshot: app.StateSnapshot{
			SchemaVersion:        2,
			Revision:             1,
			ManagementCredential: mgmtCred,
		},
	}

	transport := testTransportFunc(func(*http.Request) (*http.Response, error) {
		return nil, syscall.ECONNREFUSED
	})

	adapter := tuiActivationAvailabilityAdapter{
		address:     "127.0.0.1:54321",
		httpClient:  &http.Client{Transport: transport},
		stateSource: source,
	}

	avail, err := adapter.ReadActivationAvailability(context.Background())
	if err != nil {
		t.Fatalf("expected nil error for ECONNREFUSED (known not running), got: %v", err)
	}
	if avail.GatewayServing {
		t.Error("expected GatewayServing = false")
	}
	if avail.ManagementReady {
		t.Error("expected ManagementReady = false")
	}
}

func TestTUIActivationAvailabilityAdapter_Timeout_Unavailable(t *testing.T) {
	mgmtCred := makeTestManagementCredential(t)
	source := &stubStateSource{
		snapshot: app.StateSnapshot{
			SchemaVersion:        2,
			Revision:             1,
			ManagementCredential: mgmtCred,
		},
	}

	transport := testTransportFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("i/o timeout")
	})

	adapter := tuiActivationAvailabilityAdapter{
		address:     "127.0.0.1:54321",
		httpClient:  &http.Client{Transport: transport},
		stateSource: source,
	}

	_, err := adapter.ReadActivationAvailability(context.Background())
	if err == nil {
		t.Fatal("expected error for non-ECONNREFUSED dial error")
	}
}

func TestTUIActivationAvailabilityAdapter_BadStatusCode_Unavailable(t *testing.T) {
	mgmtCred := makeTestManagementCredential(t)
	source := &stubStateSource{
		snapshot: app.StateSnapshot{
			SchemaVersion:        2,
			Revision:             1,
			ManagementCredential: mgmtCred,
		},
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	adapter := tuiActivationAvailabilityAdapter{
		address:     server.Listener.Addr().String(),
		httpClient:  server.Client(),
		stateSource: source,
	}

	_, err := adapter.ReadActivationAvailability(context.Background())
	if err == nil {
		t.Fatal("expected error for 500 status code")
	}
}

func TestTUIActivationAvailabilityAdapter_Schema2_AbsentState(t *testing.T) {
	source := &stubStateSource{
		snapshot: app.StateSnapshot{},
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ready","serving":true}`))
	}))
	defer server.Close()

	adapter := tuiActivationAvailabilityAdapter{
		address:     server.Listener.Addr().String(),
		httpClient:  server.Client(),
		stateSource: source,
	}

	avail, err := adapter.ReadActivationAvailability(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !avail.GatewayServing {
		t.Error("expected GatewayServing = true")
	}
	if avail.ManagementReady {
		t.Error("expected ManagementReady = false when state is absent")
	}
}

func TestTUIActivationAvailabilityAdapter_Schema1_NotManagementReady(t *testing.T) {
	hermesID, err := app.ParsePlatformID("hermes")
	if err != nil {
		t.Fatalf("ParsePlatformID failed: %v", err)
	}

	gwKey, err := app.NewPlatformGatewayKey([]byte("sentinel-gateway-key"))
	if err != nil {
		t.Fatalf("NewPlatformGatewayKey failed: %v", err)
	}
	gen, _ := accounts.NewGeneration(1)

	sourceWithCred := &stubStateSource{
		snapshot: app.StateSnapshot{
			SchemaVersion: 1,
			Revision:      1,
			PlatformCredentials: []app.PlatformCredential{
				{
					PlatformID: hermesID,
					GatewayKey: gwKey,
					Generation: gen,
				},
			},
		},
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ready","serving":true}`))
	}))
	defer server.Close()

	adapter := tuiActivationAvailabilityAdapter{
		address:     server.Listener.Addr().String(),
		httpClient:  server.Client(),
		stateSource: sourceWithCred,
	}

	avail, err := adapter.ReadActivationAvailability(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !avail.GatewayServing {
		t.Error("expected GatewayServing = true")
	}
	if avail.ManagementReady {
		t.Error("expected ManagementReady = false for unmigrated Schema 1 state even with platform credential")
	}

	// Schema 1 without platform credential
	sourceWithoutCred := &stubStateSource{
		snapshot: app.StateSnapshot{
			SchemaVersion: 1,
			Revision:      1,
		},
	}
	adapterNoCred := tuiActivationAvailabilityAdapter{
		address:     server.Listener.Addr().String(),
		httpClient:  server.Client(),
		stateSource: sourceWithoutCred,
	}
	availNoCred, err := adapterNoCred.ReadActivationAvailability(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !availNoCred.GatewayServing {
		t.Error("expected GatewayServing = true")
	}
	if availNoCred.ManagementReady {
		t.Error("expected ManagementReady = false for Schema 1 without platform credential")
	}
}

type spyStateSourceWithDeadline struct {
	deadline time.Time
}

func (s *spyStateSourceWithDeadline) Load(ctx context.Context) (app.StateSnapshot, error) {
	var ok bool
	s.deadline, ok = ctx.Deadline()
	if !ok {
		return app.StateSnapshot{}, errors.New("no deadline on context")
	}
	return app.StateSnapshot{}, nil
}

func TestTUIActivationAvailabilityAdapter_ContextBudgetShared(t *testing.T) {
	spy := &spyStateSourceWithDeadline{}
	var requestDeadline time.Time
	client := &http.Client{Transport: testTransportFunc(func(req *http.Request) (*http.Response, error) {
		requestDeadline, _ = req.Context().Deadline()
		return stubHealthResponse(http.StatusOK, `{"status":"ready","serving":true}`), nil
	})}

	adapter := tuiActivationAvailabilityAdapter{
		address:     "127.0.0.1:1",
		httpClient:  client,
		stateSource: spy,
	}

	start := time.Now()
	availability, err := adapter.ReadActivationAvailability(context.Background())
	end := time.Now()
	if err != nil || !availability.GatewayServing {
		t.Fatalf("gateway availability = %+v, err = %v", availability, err)
	}

	if spy.deadline.IsZero() {
		t.Fatal("expected stateReader to receive deadline")
	}
	if !spy.deadline.Equal(requestDeadline) {
		t.Errorf("state deadline %v differs from health request deadline %v", spy.deadline, requestDeadline)
	}
	if spy.deadline.Before(start) || spy.deadline.After(end.Add(2*time.Second)) {
		t.Errorf("state deadline %v outside the call's 2s budget (start %v, end %v)", spy.deadline, start, end)
	}
}

func stubHealthResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

func TestHealthRejectsNon200AndMalformedDecisionFields(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
	}{
		{"HTTP503", 503, `{"status":"ready","serving":true}`},
		{"HTTP500", 500, `{"status":"ready","serving":true}`},
		{"unknown_status", 200, `{"status":"unknown","serving":true}`},
		{"normalized_status", 200, `{"status":" READY ","serving":true}`},
		{"duplicate_serving", 200, `{"status":"ready","serving":false,"serving":true}`},
		{"non_string_version", 200, `{"status":"ready","serving":true,"version":1}`},
		{"null_revision", 200, `{"status":"ready","serving":true,"revision":null}`},
		{"duplicate_version", 200, `{"status":"ready","serving":true,"version":"v1.0.0-rc.1","version":"v1.0.0-rc.1"}`},
		{"case_alias", 200, `{"Status":"ready","Serving":true}`},
		{"invalid_compatibility_pair", 200, `{"status":"ready","serving":true,"compatibility_revision_floor":0,"compatibility_state":"active"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mgmt := makeTestManagementCredential(t)
			defer mgmt.Dispose()
			source := &stubStateSource{snapshot: app.StateSnapshot{SchemaVersion: 2, Revision: 1, ManagementCredential: mgmt}}
			client := &http.Client{Transport: testTransportFunc(func(*http.Request) (*http.Response, error) {
				return stubHealthResponse(tc.status, tc.body), nil
			})}
			got, err := (tuiActivationAvailabilityAdapter{stateSource: source, httpClient: client, address: "127.0.0.1:8765"}).ReadActivationAvailability(context.Background())
			if err == nil {
				t.Fatalf("invalid health accepted: serving=%t management=%t", got.GatewayServing, got.ManagementReady)
			}
		})
	}
}

func TestHealthAcceptsGatewayIdentityFields(t *testing.T) {
	mgmt := makeTestManagementCredential(t)
	defer mgmt.Dispose()
	source := &stubStateSource{snapshot: app.StateSnapshot{SchemaVersion: 2, Revision: 1, ManagementCredential: mgmt}}
	body := `{"status":"ready","serving":true,"compatibility_revision_floor":0,"compatibility_state":"baseline",` +
		`"version":"v1.0.0-rc.1","revision":"` + strings.Repeat("a", 40) + `"}`
	client := &http.Client{Transport: testTransportFunc(func(*http.Request) (*http.Response, error) {
		return stubHealthResponse(http.StatusOK, body), nil
	})}
	avail, err := (tuiActivationAvailabilityAdapter{stateSource: source, httpClient: client, address: "127.0.0.1:8765"}).ReadActivationAvailability(context.Background())
	if err != nil {
		t.Fatalf("health with gateway identity fields rejected: %v", err)
	}
	if !avail.GatewayServing {
		t.Fatal("expected GatewayServing = true for the gateway health body")
	}
	if !avail.ManagementReady {
		t.Fatal("expected ManagementReady = true for the exact schema-max header and management credential")
	}
}

func TestHealthDoesNotFollowRedirect(t *testing.T) {
	mgmt := makeTestManagementCredential(t)
	defer mgmt.Dispose()
	source := &stubStateSource{snapshot: app.StateSnapshot{SchemaVersion: 2, Revision: 1, ManagementCredential: mgmt}}
	calls := 0
	client := &http.Client{Transport: testTransportFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return &http.Response{StatusCode: 302, Header: http.Header{"Location": []string{"http://outside.invalid/healthz"}}, Body: io.NopCloser(strings.NewReader(""))}, nil
		}
		return stubHealthResponse(200, `{"status":"ready","serving":true}`), nil
	})}
	got, err := (tuiActivationAvailabilityAdapter{stateSource: source, httpClient: client, address: "127.0.0.1:8765"}).ReadActivationAvailability(context.Background())
	if calls != 1 || err == nil {
		t.Fatalf("redirect followed: requests=%d serving=%t management=%t err_nil=%t", calls, got.GatewayServing, got.ManagementReady, err == nil)
	}
}

func TestSnapshotOnLoadErrorIsDisposed(t *testing.T) {
	for _, kind := range []string{"APIKeys", "Availability"} {
		t.Run(kind, func(t *testing.T) {
			mgmt := makeTestManagementCredential(t)
			defer mgmt.Dispose()
			source := &stubStateSource{snapshot: app.StateSnapshot{SchemaVersion: 2, Revision: 1, ManagementCredential: mgmt}, err: errors.New("sentinel load error")}
			if kind == "APIKeys" {
				_, _ = (tuiAPIKeysAdapter{stateSource: source}).ReadAPIKeys(context.Background())
			} else {
				client := &http.Client{Transport: testTransportFunc(func(*http.Request) (*http.Response, error) {
					return stubHealthResponse(200, `{"status":"ready","serving":true}`), nil
				})}
				_, _ = (tuiActivationAvailabilityAdapter{stateSource: source, httpClient: client, address: "127.0.0.1:8765"}).ReadActivationAvailability(context.Background())
			}
			if mgmt.Validate() == nil {
				t.Fatal("returned snapshot credential survives Load error")
			}
		})
	}
}
