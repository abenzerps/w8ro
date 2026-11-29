package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/config"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/gateway"
	"github.com/abenzerps/w8ro/internal/providers"
)

func TestGatewayAPIKeyLifecycleIntegration(t *testing.T) {
	profiles := gatewayHarnessProfiles(t)
	defer profiles.Dispose()
	home := gatewayHarnessHome(t)
	_ = seedGatewayHarnessStateAndCatalog(t, home, true)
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

	// 1. Verify /healthz returns 200 and omits removed W8-State-Schema-Max header
	healthReq, err := http.NewRequest(http.MethodGet, "http://"+gatewayAddress+"/healthz", nil)
	if err != nil {
		t.Fatal(err)
	}
	healthResp, err := client.Do(healthReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = healthResp.Body.Close()
	if healthResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on /healthz, got %d", healthResp.StatusCode)
	}
	if schemaMaxHeaders := healthResp.Header.Values("W8-State-Schema-Max"); len(schemaMaxHeaders) != 0 {
		t.Fatalf("expected W8-State-Schema-Max header to be omitted, got %v", schemaMaxHeaders)
	}

	// 2. Platform key authorizes /v1/models
	modelsReq, _ := http.NewRequest(http.MethodGet, "http://"+gatewayAddress+"/v1/models", nil)
	modelsReq.Header.Set("Authorization", "Bearer "+gatewayHarnessKey)
	modelsResp, err := client.Do(modelsReq)
	if err != nil || modelsResp.StatusCode != http.StatusOK {
		t.Fatalf("platform key /v1/models failed: status = %v, err = %v", modelsResp.StatusCode, err)
	}
	_ = modelsResp.Body.Close()

	// 3. Initialize APIKeyManagement with real runtime repository
	keyMgmt, err := app.NewAPIKeyManagement(runtime.repository, fixtureClock, nil)
	if err != nil {
		t.Fatalf("NewAPIKeyManagement() error = %v", err)
	}

	// 4. Create key via APIKeyManagement (triggers admission probe, commits v2 state)
	label, _ := accounts.ParseDisplayLabel("integration-test-key")
	createCtx, createCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer createCancel()
	createdResult, err := keyMgmt.Create(createCtx, label)
	if err != nil {
		t.Fatalf("keyMgmt.Create() error = %v", err)
	}
	defer createdResult.Dispose()

	var rawKey string
	if err := createdResult.UseRawKey(func(raw []byte) error {
		rawKey = string(raw)
		return nil
	}); err != nil || rawKey == "" {
		t.Fatalf("createdResult UseRawKey failed: err=%v len=%d", err, len(rawKey))
	}

	// 5. Immediate request with newly created generic key succeeds without server restart
	genericReq, _ := http.NewRequest(http.MethodGet, "http://"+gatewayAddress+"/v1/models", nil)
	genericReq.Header.Set("Authorization", "Bearer "+rawKey)
	genericResp, err := client.Do(genericReq)
	if err != nil || genericResp.StatusCode != http.StatusOK {
		t.Fatalf("newly created generic key /v1/models failed: status = %v, err = %v", genericResp.StatusCode, err)
	}
	_ = genericResp.Body.Close()

	// 6. Delete key via APIKeyManagement (updates state repository)
	deleteCtx, deleteCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer deleteCancel()
	deleted, err := keyMgmt.Delete(deleteCtx, createdResult.KeyID())
	if err != nil || !deleted {
		t.Fatalf("keyMgmt.Delete() = (%v, %v), want (true, nil)", deleted, err)
	}

	// 7. Immediate request with deleted key is 401 Unauthorized without server restart
	delReq, _ := http.NewRequest(http.MethodGet, "http://"+gatewayAddress+"/v1/models", nil)
	delReq.Header.Set("Authorization", "Bearer "+rawKey)
	delResp, err := client.Do(delReq)
	if err != nil || delResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("deleted generic key /v1/models should be 401, got status = %v, err = %v", delResp.StatusCode, err)
	}
	_ = delResp.Body.Close()

	// 8. Platform key continues to be authorized
	modelsResp2, err := client.Do(modelsReq)
	if err != nil || modelsResp2.StatusCode != http.StatusOK {
		t.Fatalf("platform key after key deletion failed: status = %v, err = %v", modelsResp2.StatusCode, err)
	}
	_ = modelsResp2.Body.Close()
}

type inFlightDeleteRoundTripper struct {
	gatewayHarnessRoundTripper
	onExecution func()
}

func (t *inFlightDeleteRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if !strings.Contains(req.URL.Host, "oauth2.googleapis.com") &&
		!strings.Contains(req.URL.Path, "loadCodeAssist") &&
		t.onExecution != nil {
		t.onExecution()
	}
	return t.gatewayHarnessRoundTripper.RoundTrip(req)
}

func TestGatewayAPIKeyInFlightStreamSurvivesKeyDeletion(t *testing.T) {
	profiles := gatewayHarnessProfiles(t)
	defer profiles.Dispose()
	home := gatewayHarnessHome(t)
	_ = seedGatewayHarnessStateAndCatalog(t, home, true)
	transport := &inFlightDeleteRoundTripper{}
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
	defer func() {
		cancel()
		select {
		case <-serveResult:
		case <-time.After(8 * time.Second):
			t.Error("gateway serve cleanup did not join")
		}
	}()
	client := newTestGatewayHTTPClient(t, 5*time.Second)
	gatewayAddress := listenerHarness.waitAddress(t)
	waitForGatewayReady(t, client, gatewayAddress)

	// Create key via APIKeyManagement
	keyMgmt, err := app.NewAPIKeyManagement(runtime.repository, fixtureClock, nil)
	if err != nil {
		t.Fatalf("NewAPIKeyManagement() error = %v", err)
	}
	label, _ := accounts.ParseDisplayLabel("stream-key")
	createCtx, createCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer createCancel()
	res, err := keyMgmt.Create(createCtx, label)
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	defer res.Dispose()
	var rawKey string
	if err := res.UseRawKey(func(raw []byte) error {
		rawKey = string(raw)
		return nil
	}); err != nil || rawKey == "" {
		t.Fatalf("res.UseRawKey() failed: err=%v len=%d", err, len(rawKey))
	}

	// Hook in-flight execution to delete key while request is executing
	deleteDone := make(chan struct{})
	var deleteErr error
	var deleted bool
	transport.onExecution = func() {
		transport.onExecution = nil // once
		delCtx, delCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer delCancel()
		deleted, deleteErr = keyMgmt.Delete(delCtx, res.KeyID())
		close(deleteDone)
	}

	// Send chat completions streaming request
	chatReqBody := `{"model":"` + gatewayHarnessHostModel + `","stream":true,"messages":[{"role":"user","content":"hello"}]}`
	req, _ := http.NewRequest(http.MethodPost, "http://"+gatewayAddress+"/v1/chat/completions", strings.NewReader(chatReqBody))
	req.Header.Set("Authorization", "Bearer "+rawKey)
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("in-flight stream failed: status = %v, err = %v", resp.StatusCode, err)
	}
	body, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if readErr != nil {
		t.Fatalf("in-flight stream ReadAll failed: %v", readErr)
	}

	<-deleteDone
	if deleteErr != nil || !deleted {
		t.Fatalf("in-flight Delete failed: %v, deleted: %v", deleteErr, deleted)
	}
	if !strings.Contains(string(body), "data: ") {
		t.Fatalf("in-flight stream body did not contain SSE chunks: %s", string(body))
	}
	if !strings.Contains(string(body), "data: [DONE]") {
		t.Fatalf("in-flight stream did not complete with terminal [DONE] event: %s", string(body))
	}

	// Subsequent request with deleted key is 401
	subReq, _ := http.NewRequest(http.MethodGet, "http://"+gatewayAddress+"/v1/models", nil)
	subReq.Header.Set("Authorization", "Bearer "+rawKey)
	subResp, err := client.Do(subReq)
	if err != nil || subResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on subsequent request with deleted key, got: %v, err: %v", subResp.StatusCode, err)
	}
	_ = subResp.Body.Close()
}

type trackingAccountActivator struct {
	wrapped gateway.AccountActivator
	mu      sync.Mutex
	calls   []accounts.AccountID
}

func (t *trackingAccountActivator) ApplyActivation(acc accounts.Account) error {
	t.mu.Lock()
	t.calls = append(t.calls, acc.ID)
	t.mu.Unlock()
	if t.wrapped == nil {
		return nil
	}
	return t.wrapped.ApplyActivation(acc)
}

func (t *trackingAccountActivator) activatedIDs() []accounts.AccountID {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]accounts.AccountID(nil), t.calls...)
}

func TestGatewayActivation_GenericOnlyState_ManagedAndForegroundEquivalenceAndZeroDurableMutation(t *testing.T) {
	// 1. Explicitly verify CLI dispatch equivalence between foreground ("serve")
	// and managed ("serve", "--managed") entrypoints. Both routes map to the same
	// composeGatewayServe runtime pipeline.
	if !validGatewayServeInvocation([]string{"serve"}) {
		t.Fatal("gateway serve foreground invocation must be valid CLI dispatch")
	}
	if !validGatewayServeInvocation([]string{"serve", "--managed"}) {
		t.Fatal("gateway serve --managed invocation must be valid CLI dispatch")
	}

	profiles := gatewayHarnessProfiles(t)
	defer profiles.Dispose()
	home := gatewayHarnessHome(t)
	// Seed state and catalog without platform credentials
	account := seedGatewayHarnessStateAndCatalog(t, home, false)
	fixtureClock := func() time.Time {
		return time.Date(2026, 7, 27, 10, 0, 0, 0, time.UTC)
	}

	transport := &gatewayHarnessRoundTripper{}
	listenerHarness := newGatewayHarnessListener()
	activatorTrackerForeground := &trackingAccountActivator{}
	foregroundServerFactory := func(
		credentialProvider gateway.GatewayCredentialProvider,
		accountAccessor gateway.ActiveAccountAccessor,
		accountActivator gateway.AccountActivator,
		hostModelResolver gateway.HostModelResolver,
		modelListResolver gateway.ModelListResolver,
		chatExecution gateway.ChatExecution,
	) (*gateway.Server, error) {
		activatorTrackerForeground.wrapped = accountActivator
		return listenerHarness.newServer(
			credentialProvider,
			accountAccessor,
			activatorTrackerForeground,
			hostModelResolver,
			modelListResolver,
			chatExecution,
		)
	}

	runtime, err := composeGatewayServe(gatewayCompositionInput{
		ctx:                       context.Background(),
		home:                      home,
		profiles:                  profiles,
		roundTripper:              transport,
		entropy:                   strings.NewReader(strings.Repeat("G", 4096)),
		clock:                     fixtureClock,
		serverFactory:             foregroundServerFactory,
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

	// Create key via APIKeyManagement
	keyMgmt, err := app.NewAPIKeyManagement(runtime.repository, fixtureClock, nil)
	if err != nil {
		t.Fatal(err)
	}
	createCtx, createCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer createCancel()
	label, _ := accounts.ParseDisplayLabel("generic-only-key")
	createdResult, err := keyMgmt.Create(createCtx, label)
	if err != nil {
		t.Fatalf("keyMgmt.Create error: %v", err)
	}
	defer createdResult.Dispose()

	// Verify generic-only state: SchemaVersion=2, ManagementCredential!=nil, PlatformCredentials empty
	snap, err := runtime.repository.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if snap.SchemaVersion != 2 || snap.ManagementCredential == nil || len(snap.PlatformCredentials) != 0 {
		t.Fatalf("state is not generic-only schema 2: version=%d mgmt=%v platforms=%d", snap.SchemaVersion, snap.ManagementCredential != nil, len(snap.PlatformCredentials))
	}
	snap.Dispose()

	stateFilePath := filepath.Join(home, config.StateDirName, "state.json")
	initialDiskBytes, err := os.ReadFile(stateFilePath)
	if err != nil {
		t.Fatal(err)
	}
	initialDiskHash := sha256.Sum256(initialDiskBytes)

	// Verify no runtime activation before explicit command
	if len(activatorTrackerForeground.activatedIDs()) != 0 {
		t.Fatal("activator tracker must be empty before activation")
	}

	// Foreground mode activation
	accountMgmt, err := app.NewAccountManagement(runtime.repository, fixtureClock)
	if err != nil {
		t.Fatal(err)
	}
	actClient, err := newActivationHTTPClient(activationRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
		cloned := req.Clone(req.Context())
		cloned.URL.Host = gatewayAddress
		cloned.Host = gatewayAddress
		return http.DefaultTransport.RoundTrip(cloned)
	}))
	if err != nil {
		t.Fatal(err)
	}

	actCtx, actCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer actCancel()
	if err := accountMgmt.Activate(actCtx, account.ID, actClient.Activate); err != nil {
		t.Fatalf("[foreground] accountMgmt.Activate failed on generic-only state: %v", err)
	}

	// Verify activation updated runtime account preference in gateway router
	activatedForeground := activatorTrackerForeground.activatedIDs()
	if len(activatedForeground) != 1 || activatedForeground[0] != account.ID {
		t.Fatalf("[foreground] activation did not select runtime account: %v, want [%v]", activatedForeground, account.ID)
	}

	// Verify zero durable mutation on disk
	diskBytesAfterForeground, err := os.ReadFile(stateFilePath)
	if err != nil {
		t.Fatal(err)
	}
	if sha256.Sum256(diskBytesAfterForeground) != initialDiskHash || !bytes.Equal(diskBytesAfterForeground, initialDiskBytes) {
		t.Fatalf("[foreground] durable state was mutated after activation")
	}

	// Stop foreground gateway
	cancel()
	select {
	case <-serveResult:
		serveStopped = true
	case <-time.After(8 * time.Second):
		t.Error("foreground gateway did not join")
	}

	// Now start gateway in managed mode from the same generic-only state
	listenerHarnessManaged := newGatewayHarnessListener()
	activatorTrackerManaged := &trackingAccountActivator{}

	runtimeManaged, err := composeGatewayServe(gatewayCompositionInput{
		ctx:                       context.Background(),
		home:                      home,
		profiles:                  profiles,
		roundTripper:              transport,
		entropy:                   strings.NewReader(strings.Repeat("M", 4096)),
		clock:                     fixtureClock,
		clientPresentationFactory: providers.Assemble,
		serverFactory: func(
			credentialProvider gateway.GatewayCredentialProvider,
			accountAccessor gateway.ActiveAccountAccessor,
			accountActivator gateway.AccountActivator,
			hostModelResolver gateway.HostModelResolver,
			modelListResolver gateway.ModelListResolver,
			chatExecution gateway.ChatExecution,
		) (*gateway.Server, error) {
			activatorTrackerManaged.wrapped = accountActivator
			return listenerHarnessManaged.newServer(
				credentialProvider,
				accountAccessor,
				activatorTrackerManaged,
				hostModelResolver,
				modelListResolver,
				chatExecution,
			)
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	serveCtxManaged, cancelManaged := context.WithCancel(context.Background())
	serveResultManaged := make(chan error, 1)
	go func() {
		serveResultManaged <- runtimeManaged.Serve(serveCtxManaged)
	}()
	serveStoppedManaged := false
	defer func() {
		cancelManaged()
		if serveStoppedManaged {
			return
		}
		select {
		case <-serveResultManaged:
		case <-time.After(8 * time.Second):
			t.Error("managed gateway serve cleanup did not join")
		}
	}()

	managedAddress := listenerHarnessManaged.waitAddress(t)
	waitForGatewayReady(t, client, managedAddress)

	// Managed mode activation
	accountMgmtManaged, err := app.NewAccountManagement(runtimeManaged.repository, fixtureClock)
	if err != nil {
		t.Fatal(err)
	}
	actClientManaged, err := newActivationHTTPClient(activationRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
		cloned := req.Clone(req.Context())
		cloned.URL.Host = managedAddress
		cloned.Host = managedAddress
		return http.DefaultTransport.RoundTrip(cloned)
	}))
	if err != nil {
		t.Fatal(err)
	}

	actCtxM, actCancelM := context.WithTimeout(context.Background(), 5*time.Second)
	defer actCancelM()
	if err := accountMgmtManaged.Activate(actCtxM, account.ID, actClientManaged.Activate); err != nil {
		t.Fatalf("[managed] accountMgmtManaged.Activate failed: %v", err)
	}

	// Verify managed activation updated runtime account preference in gateway router
	activatedManaged := activatorTrackerManaged.activatedIDs()
	if len(activatedManaged) != 1 || activatedManaged[0] != account.ID {
		t.Fatalf("[managed] activation did not select runtime account: %v, want [%v]", activatedManaged, account.ID)
	}

	// Verify zero durable mutation on disk after managed activation
	diskBytesAfterManaged, err := os.ReadFile(stateFilePath)
	if err != nil {
		t.Fatal(err)
	}
	if sha256.Sum256(diskBytesAfterManaged) != initialDiskHash || !bytes.Equal(diskBytesAfterManaged, initialDiskBytes) {
		t.Fatalf("[managed] durable state was mutated after activation")
	}

	// Stop managed gateway to test control-unavailable failure path
	cancelManaged()
	select {
	case <-serveResultManaged:
		serveStoppedManaged = true
	case <-time.After(8 * time.Second):
		t.Error("managed gateway serve cleanup did not join")
	}

	// In control-unavailable state (gateway stopped), activation must fail closed with runtime_unavailable
	controlDownCtx, controlDownCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer controlDownCancel()
	downErr := accountMgmtManaged.Activate(controlDownCtx, account.ID, actClientManaged.Activate)
	if downErr == nil {
		t.Fatal("activation must fail when gateway control is unavailable")
	}
	if downErr.Error() != codeRuntimeUnavailable {
		t.Fatalf("downErr = %v, want %q", downErr, codeRuntimeUnavailable)
	}

	// Verify zero durable mutation on disk when control is unavailable
	diskBytesAfterDown, err := os.ReadFile(stateFilePath)
	if err != nil {
		t.Fatal(err)
	}
	if sha256.Sum256(diskBytesAfterDown) != initialDiskHash || !bytes.Equal(diskBytesAfterDown, initialDiskBytes) {
		t.Fatalf("[control-unavailable] durable state was mutated after failed activation")
	}
}
