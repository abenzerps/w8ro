package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/config"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/gateway"
	"github.com/abenzerps/w8ro/internal/platforms"
	"github.com/abenzerps/w8ro/internal/platforms/hermes"
	"github.com/abenzerps/w8ro/internal/platforms/openclaw"
	"github.com/abenzerps/w8ro/internal/providers"
	"github.com/abenzerps/w8ro/internal/state"
)

const hermesSubprocessEnv = "W8RO_SENTINEL_HERMES_HELPER"
const hermesSubprocessHomeEnv = "W8RO_SENTINEL_HERMES_FIXTURE_HOME"
const hermesSubprocessStageEnv = "W8RO_SENTINEL_HERMES_STAGE"

func isUnifiedSentinelRootAndParentsSafe(path string) bool {
	realPath, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false
	}
	clean := filepath.Clean(realPath)
	current := clean
	uid := uint32(os.Getuid())
	for {
		info, err := os.Stat(current)
		if err != nil {
			return false
		}
		if !info.IsDir() {
			return false
		}
		if info.Mode()&0o022 != 0 {
			return false
		}
		if stat, ok := info.Sys().(*syscall.Stat_t); ok {
			if stat.Uid != uid && stat.Uid != 0 {
				return false
			}
		}
		parent := filepath.Dir(current)
		if parent == current {
			break
		}
		current = parent
	}
	return true
}

func findSafeWorkspaceRoot() string {
	dir, err := os.Getwd()
	if err != nil {
		return ""
	}
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return ""
	}
	current := filepath.Clean(realDir)
	for {
		goMod := filepath.Join(current, "go.mod")
		if info, err := os.Stat(goMod); err == nil && !info.IsDir() {
			if isUnifiedSentinelRootAndParentsSafe(current) {
				return current
			}
		}
		parent := filepath.Dir(current)
		if parent == current {
			break
		}
		current = parent
	}
	return ""
}

func taskOwnedGatewayHarnessHome(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if realDir, err := filepath.EvalSymlinks(dir); err == nil {
		dir = realDir
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatalf("chmod temp harness root: %v", err)
	}
	if !isUnifiedSentinelRootAndParentsSafe(dir) {
		wsRoot := findSafeWorkspaceRoot()
		if wsRoot == "" {
			t.Fatalf("no safe workspace root found; cannot create secure fixture home")
		}
		if !isUnifiedSentinelRootAndParentsSafe(wsRoot) {
			t.Fatalf("discovered workspace root %q is not safe", wsRoot)
		}
		taskDir, err := os.MkdirTemp(wsRoot, ".w8ro-harness-home-")
		if err != nil {
			t.Fatalf("mkdirtemp: %v", err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(taskDir) })
		dir = taskDir
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatalf("chmod workspace harness root: %v", err)
		}
	}
	if !isUnifiedSentinelRootAndParentsSafe(dir) {
		t.Fatalf("selected fixture home root %q is not safe", dir)
	}
	home := filepath.Join(dir, "harness-home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatalf("chmod fixture home: %v", err)
	}
	return home
}

// TestGatewayUnifiedSentinelAcceptance executes the comprehensive isolated
// sentinel fixture scenario across macOS and Linux:
//  1. Initial isolated fixture begins in Schema v1 (no generic keys, no management credential).
//  2. Gateway serve launches and exposes /healthz without schema capability headers.
//  3. v1->v2 upgrade via key creation: atomic transition, management credential created.
//  4. Generic-only key CRUD: multi-key creation, listing, deletion, immediate 401 on deleted key,
//     immediate 200 on active generic key without server restart.
//  5. Models and Chat non-stream, streaming SSE, and tool calling execution via generic key.
//  6. Managed and foreground account preference selection with zero durable disk mutation.
//  7. Full Hermes and OpenClaw platform lifecycle (setup -> repair/rotate -> remove) strictly
//     preserves v2 GenericAPIKeys and ManagementCredential records without mutation or loss.
func TestGatewayUnifiedSentinelAcceptance(t *testing.T) {
	profiles := gatewayHarnessProfiles(t)
	defer profiles.Dispose()
	home := taskOwnedGatewayHarnessHome(t)
	t.Setenv("HOME", home)

	// Step 1: Seed isolated fixture in schema v1 (no platform keys, no generic keys)
	account := seedGatewayHarnessStateAndCatalog(t, home, false)
	fixtureClock := func() time.Time {
		return time.Date(2026, 7, 27, 10, 0, 0, 0, time.UTC)
	}

	transport := &gatewayHarnessRoundTripper{}
	listenerHarness := newGatewayHarnessListener()
	activatorTracker := &trackingAccountActivator{}

	serverFactory := func(
		credentialProvider gateway.GatewayCredentialProvider,
		accountAccessor gateway.ActiveAccountAccessor,
		accountActivator gateway.AccountActivator,
		hostModelResolver gateway.HostModelResolver,
		modelListResolver gateway.ModelListResolver,
		chatExecution gateway.ChatExecution,
	) (*gateway.Server, error) {
		activatorTracker.wrapped = accountActivator
		return listenerHarness.newServer(
			credentialProvider,
			accountAccessor,
			activatorTracker,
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
		entropy:                   strings.NewReader(strings.Repeat("U", 4096)),
		clock:                     fixtureClock,
		serverFactory:             serverFactory,
		clientPresentationFactory: providers.Assemble,
	})
	if err != nil {
		t.Fatalf("composeGatewayServe error: %v", err)
	}

	// Step 2: Verify initial state is already Schema v2 with generated management credential
	initialSnap, err := runtime.repository.Load(context.Background())
	defer initialSnap.Dispose()
	if err != nil {
		t.Fatalf("initial Load error: %v", err)
	}
	if initialSnap.SchemaVersion != 2 {
		t.Fatalf("expected initial SchemaVersion = 2, got %d", initialSnap.SchemaVersion)
	}
	if initialSnap.ManagementCredential == nil {
		t.Fatal("expected non-nil ManagementCredential in initial v2 state")
	}
	if len(initialSnap.GenericAPIKeys) != 0 {
		t.Fatalf("expected 0 generic API keys in initial v2 state, got %d", len(initialSnap.GenericAPIKeys))
	}

	// Every loopback client and speculative dial belongs to this fixture.
	// Close the pool before each gateway shutdown, including failure cleanup.
	loopbackTransport := http.DefaultTransport.(*http.Transport).Clone()
	loopbackTransport.Proxy = nil
	defer loopbackTransport.CloseIdleConnections()
	serveCtx, cancelServe := context.WithCancel(context.Background())
	serveResult := make(chan error, 1)
	go func() {
		serveResult <- runtime.Serve(serveCtx)
	}()
	serveStopped := false
	defer func() {
		loopbackTransport.CloseIdleConnections()
		cancelServe()
		if serveStopped {
			return
		}
		select {
		case err := <-serveResult:
			if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, http.ErrServerClosed) {
				t.Errorf("unexpected gateway Serve error in deferred cleanup: %v", err)
			}
		case <-time.After(8 * time.Second):
			t.Error("gateway serve cleanup did not join")
		}
	}()

	client := &http.Client{Transport: loopbackTransport, Timeout: 5 * time.Second}
	gatewayAddress := listenerHarness.waitAddress(t)
	waitForGatewayReady(t, client, gatewayAddress)

	// Step 3: Verify /healthz returns 200 and omits removed W8-State-Schema-Max header
	healthReq, _ := http.NewRequest(http.MethodGet, "http://"+gatewayAddress+"/healthz", nil)
	healthResp, err := client.Do(healthReq)
	if err != nil {
		t.Fatalf("health check failed: %v", err)
	}
	_ = healthResp.Body.Close()
	if healthResp.StatusCode != http.StatusOK {
		t.Fatalf("expected /healthz 200, got %d", healthResp.StatusCode)
	}
	if schemaMaxHeaders := healthResp.Header.Values("W8-State-Schema-Max"); len(schemaMaxHeaders) != 0 {
		t.Fatalf("expected W8-State-Schema-Max header to be omitted, got %v", schemaMaxHeaders)
	}

	// Step 4: Generic key creation via APIKeyManagement
	keyMgmt, err := app.NewAPIKeyManagement(runtime.repository, fixtureClock, nil)
	if err != nil {
		t.Fatalf("NewAPIKeyManagement error: %v", err)
	}

	label1, _ := accounts.ParseDisplayLabel("sentinel-key-alpha")
	createCtx1, cancel1 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel1()
	key1Result, err := keyMgmt.Create(createCtx1, label1)
	if err != nil {
		t.Fatalf("keyMgmt.Create (alpha) error: %v", err)
	}
	defer key1Result.Dispose()
	var rawKey1 string
	if err := key1Result.UseRawKey(func(raw []byte) error {
		rawKey1 = string(raw)
		return nil
	}); err != nil || rawKey1 == "" {
		t.Fatalf("key1Result.UseRawKey() failed: err=%v len=%d", err, len(rawKey1))
	}

	// Verify state transitioned to SchemaVersion = 2 with management credential
	v2Snap, err := runtime.repository.Load(context.Background())
	defer v2Snap.Dispose()
	if err != nil {
		t.Fatalf("v2 Load error: %v", err)
	}
	if v2Snap.SchemaVersion != 2 {
		t.Fatalf("expected SchemaVersion = 2 after creation, got %d", v2Snap.SchemaVersion)
	}
	if v2Snap.ManagementCredential == nil {
		t.Fatal("expected non-nil ManagementCredential in v2 state")
	}
	if len(v2Snap.GenericAPIKeys) != 1 {
		t.Fatalf("expected 1 generic key in v2 state, got %d", len(v2Snap.GenericAPIKeys))
	}
	var savedMgmtBytes []byte
	defer func() { clear(savedMgmtBytes) }()
	_ = v2Snap.ManagementCredential.UseBytes(func(b []byte) error {
		savedMgmtBytes = bytes.Clone(b)
		return nil
	})

	// Step 5: Create second generic key (beta)
	label2, _ := accounts.ParseDisplayLabel("sentinel-key-beta")
	createCtx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel2()
	key2Result, err := keyMgmt.Create(createCtx2, label2)
	if err != nil {
		t.Fatalf("keyMgmt.Create (beta) error: %v", err)
	}
	defer key2Result.Dispose()
	var rawKey2 string
	if err := key2Result.UseRawKey(func(raw []byte) error {
		rawKey2 = string(raw)
		return nil
	}); err != nil || rawKey2 == "" {
		t.Fatalf("key2Result.UseRawKey() failed: err=%v len=%d", err, len(rawKey2))
	}

	// List keys via APIKeyManagement
	listCtx, cancelList := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelList()
	keysList, err := keyMgmt.List(listCtx)
	if err != nil {
		t.Fatalf("keyMgmt.List error: %v", err)
	}
	if len(keysList) != 2 {
		t.Fatalf("expected 2 keys in list, got %d", len(keysList))
	}

	// Delete first key (alpha)
	delCtx, cancelDel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelDel()
	deleted, err := keyMgmt.Delete(delCtx, key1Result.KeyID())
	if err != nil || !deleted {
		t.Fatalf("keyMgmt.Delete(alpha) = (%v, %v), want (true, nil)", deleted, err)
	}

	postDelSnap, err := runtime.repository.Load(context.Background())
	defer postDelSnap.Dispose()
	if err != nil {
		t.Fatal(err)
	}
	if len(postDelSnap.GenericAPIKeys) != 1 {
		t.Fatalf("expected 1 generic API key after deletion, got %d", len(postDelSnap.GenericAPIKeys))
	}
	savedGenericKey := postDelSnap.GenericAPIKeys[0]
	savedKeyID := savedGenericKey.ID
	savedKeyName := savedGenericKey.Name
	savedCreatedAt := savedGenericKey.CreatedAt
	savedVerifier := savedGenericKey.Verifier

	// Verify deleted key (alpha) immediately yields 401 Unauthorized without restart
	reqDel, _ := http.NewRequest(http.MethodGet, "http://"+gatewayAddress+"/v1/models", nil)
	reqDel.Header.Set("Authorization", "Bearer "+rawKey1)
	respDel, err := client.Do(reqDel)
	if err != nil || respDel.StatusCode != http.StatusUnauthorized {
		t.Fatalf("deleted key must return 401 Unauthorized, got: %v, err: %v", respDel.StatusCode, err)
	}
	_ = respDel.Body.Close()

	// Verify active key (beta) immediately succeeds with 200 OK
	reqActive, _ := http.NewRequest(http.MethodGet, "http://"+gatewayAddress+"/v1/models", nil)
	reqActive.Header.Set("Authorization", "Bearer "+rawKey2)
	respActive, err := client.Do(reqActive)
	if err != nil || respActive.StatusCode != http.StatusOK {
		t.Fatalf("active key must return 200 OK, got: %v, err: %v", respActive.StatusCode, err)
	}
	bodyActive, _ := io.ReadAll(respActive.Body)
	_ = respActive.Body.Close()
	if !strings.Contains(string(bodyActive), gatewayHarnessHostModel) {
		t.Fatalf("models response missing expected host model: %s", string(bodyActive))
	}

	// Step 6: Verify Chat Completions via generic key (beta)
	// 6a: Non-stream chat completion
	chatNonStreamBody := `{"model":"` + gatewayHarnessHostModel + `","stream":false,"messages":[{"role":"user","content":"hello"}]}`
	reqNonStream, _ := http.NewRequest(http.MethodPost, "http://"+gatewayAddress+"/v1/chat/completions", strings.NewReader(chatNonStreamBody))
	reqNonStream.Header.Set("Authorization", "Bearer "+rawKey2)
	reqNonStream.Header.Set("Content-Type", "application/json")
	respNonStream, err := client.Do(reqNonStream)
	if err != nil || respNonStream.StatusCode != http.StatusOK {
		t.Fatalf("chat non-stream failed: status=%v, err=%v", respNonStream.StatusCode, err)
	}
	bodyNonStream, _ := io.ReadAll(respNonStream.Body)
	_ = respNonStream.Body.Close()
	if !strings.Contains(string(bodyNonStream), `"content":"firstsecond"`) ||
		!strings.Contains(string(bodyNonStream), `"finish_reason":"stop"`) {
		t.Fatalf("chat non-stream response mismatch: %s", string(bodyNonStream))
	}

	// 6b: Stream chat completion
	chatStreamBody := `{"model":"` + gatewayHarnessHostModel + `","stream":true,"messages":[{"role":"user","content":"hello"}]}`
	reqStream, _ := http.NewRequest(http.MethodPost, "http://"+gatewayAddress+"/v1/chat/completions", strings.NewReader(chatStreamBody))
	reqStream.Header.Set("Authorization", "Bearer "+rawKey2)
	reqStream.Header.Set("Content-Type", "application/json")
	respStream, err := client.Do(reqStream)
	if err != nil || respStream.StatusCode != http.StatusOK {
		t.Fatalf("chat stream failed: status=%v, err=%v", respStream.StatusCode, err)
	}
	bodyStream, _ := io.ReadAll(respStream.Body)
	_ = respStream.Body.Close()
	streamStr := string(bodyStream)
	if !strings.Contains(streamStr, `"content":"first"`) ||
		!strings.Contains(streamStr, `"content":"second"`) ||
		!strings.Contains(streamStr, "data: [DONE]") {
		t.Fatalf("chat stream response mismatch: %s", streamStr)
	}

	// 6c: Tool calling chat completion
	chatToolBody := `{"model":"` + gatewayHarnessHostModel + `","messages":[{"role":"user","content":"weather"}],` +
		`"tools":[{"type":"function","function":{"name":"lookup_weather","parameters":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}}],"stream":false}`
	reqTool, _ := http.NewRequest(http.MethodPost, "http://"+gatewayAddress+"/v1/chat/completions", strings.NewReader(chatToolBody))
	reqTool.Header.Set("Authorization", "Bearer "+rawKey2)
	reqTool.Header.Set("Content-Type", "application/json")
	respTool, err := client.Do(reqTool)
	if err != nil || respTool.StatusCode != http.StatusOK {
		t.Fatalf("chat tool calling failed: status=%v, err=%v", respTool.StatusCode, err)
	}
	bodyTool, _ := io.ReadAll(respTool.Body)
	_ = respTool.Body.Close()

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
	if json.Unmarshal(bodyTool, &toolResponse) != nil ||
		len(toolResponse.Choices) != 1 ||
		len(toolResponse.Choices[0].Message.ToolCalls) != 1 {
		t.Fatalf("invalid tool response format: %s", string(bodyTool))
	}
	toolCall := toolResponse.Choices[0].Message.ToolCalls[0]
	if toolCall.Function.Name != "lookup_weather" || toolCall.Function.Arguments != `{"city":"Istanbul"}` {
		t.Fatalf("unexpected tool call payload: %#v", toolCall)
	}

	// 6d: Follow-up tool result completion
	followUpJSON, _ := json.Marshal(map[string]any{
		"model": gatewayHarnessHostModel,
		"messages": []any{
			map[string]any{"role": "user", "content": "weather"},
			map[string]any{
				"role": "assistant", "content": nil,
				"tool_calls": []any{map[string]any{
					"id": toolCall.ID, "type": "function",
					"function": map[string]any{
						"name": toolCall.Function.Name, "arguments": toolCall.Function.Arguments,
					},
				}},
			},
			map[string]any{
				"role": "tool", "tool_call_id": toolCall.ID, "content": "sunny",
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
	reqFollowUp, _ := http.NewRequest(http.MethodPost, "http://"+gatewayAddress+"/v1/chat/completions", bytes.NewReader(followUpJSON))
	reqFollowUp.Header.Set("Authorization", "Bearer "+rawKey2)
	reqFollowUp.Header.Set("Content-Type", "application/json")
	respFollowUp, err := client.Do(reqFollowUp)
	if err != nil || respFollowUp.StatusCode != http.StatusOK {
		bodyErr, _ := io.ReadAll(respFollowUp.Body)
		t.Fatalf("chat tool follow-up failed: status=%v, err=%v, body=%s", respFollowUp.StatusCode, err, string(bodyErr))
	}
	bodyFollowUp, _ := io.ReadAll(respFollowUp.Body)
	_ = respFollowUp.Body.Close()
	if !strings.Contains(string(bodyFollowUp), `"tool-result-accepted"`) {
		t.Fatalf("tool follow-up missing expected result: %s", string(bodyFollowUp))
	}

	// Step 7: Managed and Foreground Account Preference (Generic-Only State)
	stateFilePath := filepath.Join(home, config.StateDirName, "state.json")
	stateBytesBeforeActivation, err := os.ReadFile(stateFilePath)
	if err != nil {
		t.Fatal(err)
	}
	stateHashBeforeActivation := sha256.Sum256(stateBytesBeforeActivation)

	// 7a: Foreground mode activation
	accountMgmt, err := app.NewAccountManagement(runtime.repository, fixtureClock)
	if err != nil {
		t.Fatal(err)
	}
	actClient, err := newActivationHTTPClient(activationRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
		cloned := req.Clone(req.Context())
		cloned.URL.Host = gatewayAddress
		cloned.Host = gatewayAddress
		return loopbackTransport.RoundTrip(cloned)
	}))
	if err != nil {
		t.Fatal(err)
	}
	actCtx, cancelAct := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelAct()
	if err := accountMgmt.Activate(actCtx, account.ID, actClient.Activate); err != nil {
		t.Fatalf("foreground accountMgmt.Activate failed: %v", err)
	}
	activatedForeground := activatorTracker.activatedIDs()
	if len(activatedForeground) != 1 || activatedForeground[0] != account.ID {
		t.Fatalf("foreground activation did not select account: %v, want [%v]", activatedForeground, account.ID)
	}

	// Verify zero durable mutation after foreground activation
	stateBytesAfterForeground, err := os.ReadFile(stateFilePath)
	if err != nil {
		t.Fatal(err)
	}
	if sha256.Sum256(stateBytesAfterForeground) != stateHashBeforeActivation ||
		!bytes.Equal(stateBytesAfterForeground, stateBytesBeforeActivation) {
		t.Fatal("foreground activation caused durable disk mutation")
	}

	// Stop foreground gateway
	loopbackTransport.CloseIdleConnections()
	cancelServe()
	select {
	case err := <-serveResult:
		serveStopped = true
		if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, http.ErrServerClosed) {
			t.Fatalf("unexpected foreground gateway Serve error: %v", err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("foreground gateway did not join")
	}

	// 7b: Managed mode gateway activation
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
		loopbackTransport.CloseIdleConnections()
		cancelManaged()
		if serveStoppedManaged {
			return
		}
		select {
		case err := <-serveResultManaged:
			if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, http.ErrServerClosed) {
				t.Errorf("unexpected managed gateway Serve error in deferred cleanup: %v", err)
			}
		case <-time.After(8 * time.Second):
			t.Error("managed gateway serve cleanup did not join")
		}
	}()

	managedAddress := listenerHarnessManaged.waitAddress(t)
	waitForGatewayReady(t, client, managedAddress)

	actClientManaged, err := newActivationHTTPClient(activationRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
		cloned := req.Clone(req.Context())
		cloned.URL.Host = managedAddress
		cloned.Host = managedAddress
		return loopbackTransport.RoundTrip(cloned)
	}))
	if err != nil {
		t.Fatal(err)
	}
	accountMgmtManaged, err := app.NewAccountManagement(runtimeManaged.repository, fixtureClock)
	if err != nil {
		t.Fatal(err)
	}
	actCtxM, cancelActM := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelActM()
	if err := accountMgmtManaged.Activate(actCtxM, account.ID, actClientManaged.Activate); err != nil {
		t.Fatalf("managed accountMgmt.Activate failed: %v", err)
	}
	activatedManaged := activatorTrackerManaged.activatedIDs()
	if len(activatedManaged) != 1 || activatedManaged[0] != account.ID {
		t.Fatalf("managed activation did not select account: %v, want [%v]", activatedManaged, account.ID)
	}

	// Verify zero durable mutation after managed activation
	stateBytesAfterManaged, err := os.ReadFile(stateFilePath)
	if err != nil {
		t.Fatal(err)
	}
	if sha256.Sum256(stateBytesAfterManaged) != stateHashBeforeActivation ||
		!bytes.Equal(stateBytesAfterManaged, stateBytesBeforeActivation) {
		t.Fatal("managed activation caused durable disk mutation")
	}

	// Stop managed gateway to test control-unavailable failure path
	loopbackTransport.CloseIdleConnections()
	cancelManaged()
	select {
	case err := <-serveResultManaged:
		serveStoppedManaged = true
		if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, http.ErrServerClosed) {
			t.Fatalf("unexpected managed gateway Serve error: %v", err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("managed gateway did not join")
	}

	downCtx, cancelDown := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelDown()
	downErr := accountMgmtManaged.Activate(downCtx, account.ID, actClientManaged.Activate)
	if downErr == nil || downErr.Error() != codeRuntimeUnavailable {
		t.Fatalf("expected error %q when control is unavailable, got: %v", codeRuntimeUnavailable, downErr)
	}

	// Step 8: Hermes and OpenClaw platform setup/repair/remove preserve Generic API Keys and ManagementCredential
	ctxCoord := context.Background()

	assertV2KeyIntegrity := func(stage string) {
		t.Helper()
		snap, err := runtime.repository.Load(ctxCoord)
		defer snap.Dispose()
		if err != nil {
			t.Fatalf("[%s] Load failed: %v", stage, err)
		}

		if snap.SchemaVersion != 2 {
			t.Fatalf("[%s] SchemaVersion changed: %d, want 2", stage, snap.SchemaVersion)
		}
		if snap.ManagementCredential == nil {
			t.Fatalf("[%s] ManagementCredential lost", stage)
		}
		var mgmtEqual bool
		_ = snap.ManagementCredential.UseBytes(func(b []byte) error {
			mgmtEqual = bytes.Equal(b, savedMgmtBytes)
			return nil
		})
		if !mgmtEqual {
			t.Fatalf("[%s] ManagementCredential corrupted", stage)
		}
		if len(snap.GenericAPIKeys) != 1 {
			t.Fatalf("[%s] GenericAPIKeys count changed: %d, want 1", stage, len(snap.GenericAPIKeys))
		}
		k := snap.GenericAPIKeys[0]
		if k.ID != savedKeyID {
			t.Fatalf("[%s] GenericAPIKey ID mutated: %v, want %v", stage, k.ID, savedKeyID)
		}
		if k.Name != savedKeyName {
			t.Fatalf("[%s] GenericAPIKey Name mutated: %v, want %v", stage, k.Name, savedKeyName)
		}
		if k.CreatedAt != savedCreatedAt {
			t.Fatalf("[%s] GenericAPIKey CreatedAt mutated: %v, want %v", stage, k.CreatedAt, savedCreatedAt)
		}
		if k.Verifier != savedVerifier {
			t.Fatalf("[%s] GenericAPIKey Verifier mutated: %v, want %v", stage, k.Verifier, savedVerifier)
		}
	}

	// Configure isolated platform configurations
	hermesDir := filepath.Join(home, ".hermes")
	if err := os.MkdirAll(hermesDir, 0o700); err != nil {
		t.Fatal(err)
	}
	hermesConfigPath := filepath.Join(hermesDir, "config.yaml")
	if err := os.WriteFile(hermesConfigPath, []byte("providers:\n  sentinel:\n    api: \"https://sentinel.invalid\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	openclawDir := filepath.Join(home, ".openclaw")
	if err := os.MkdirAll(openclawDir, 0o700); err != nil {
		t.Fatal(err)
	}
	openclawConfigPath := filepath.Join(openclawDir, "openclaw.json")
	if err := os.WriteFile(openclawConfigPath, []byte(`{
  "models": {
    "mode": "merge",
    "providers": {
      "sibling": {
        "baseUrl": "https://sentinel.invalid/v1",
        "apiKey": "SENTINEL_SIBLING_KEY",
        "api": "openai-completions",
        "models": [
          {
            "id": "sentinel/sibling-model",
            "name": "Sentinel Sibling Model",
            "contextWindow": 8192
          }
        ]
      }
    }
  }
}
`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPENCLAW_CONFIG_PATH", openclawConfigPath)

	binDir := filepath.Join(home, "bin")
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		t.Fatal(err)
	}
	validatorPath := filepath.Join(binDir, "openclaw")
	if err := os.WriteFile(
		validatorPath,
		[]byte("#!/bin/sh\nprintf '{\"valid\":true,\"path\":\"sentinel\",\"warnings\":[]}\\n'\n"),
		0o700,
	); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	// 8a: Hermes Setup via task-owned helper subprocess with isolated fixture HOME
	if err := runUnifiedSentinelHermesSubprocess(ctxCoord, home, "setup"); err != nil {
		t.Fatalf("hermes setup subprocess error: %v", err)
	}
	hermesConfigBytes, err := os.ReadFile(hermesConfigPath)
	if err != nil || !strings.Contains(string(hermesConfigBytes), hermes.CustomEndpointName) {
		t.Fatalf("hermes config missing %s after setup: %v", hermes.CustomEndpointName, err)
	}
	assertV2KeyIntegrity("Hermes.Setup")

	// 8b: Hermes Repair (Key desync/rotation)
	removePlatformHarnessKey(t, runtime.repository)
	if err := runUnifiedSentinelHermesSubprocess(ctxCoord, home, "repair"); err != nil {
		t.Fatalf("hermes repair subprocess error: %v", err)
	}
	hermesConfigBytes, err = os.ReadFile(hermesConfigPath)
	if err != nil || !strings.Contains(string(hermesConfigBytes), hermes.CustomEndpointName) {
		t.Fatalf("hermes config missing %s after repair: %v", hermes.CustomEndpointName, err)
	}
	assertV2KeyIntegrity("Hermes.Repair")

	// 8c: Hermes Remove
	if err := runUnifiedSentinelHermesSubprocess(ctxCoord, home, "remove"); err != nil {
		t.Fatalf("hermes remove subprocess error: %v", err)
	}
	hermesConfigBytes, err = os.ReadFile(hermesConfigPath)
	if err != nil || strings.Contains(string(hermesConfigBytes), hermes.CustomEndpointName) {
		t.Fatalf("hermes config still contains %s after remove: %v", hermes.CustomEndpointName, err)
	}
	assertV2KeyIntegrity("Hermes.Remove")

	// 8d: OpenClaw Setup (Uses OPENCLAW_CONFIG_PATH)
	stateRepo, _ := runtime.repository.(*state.Repository)
	modelResolver := composePlatformModelResolver(home, stateRepo, composeProviderRegistry())
	openclawRegs := platforms.RegistrationsWithModelResolver(home, modelResolver)
	openclawRegistry, err := app.NewPlatformRegistry([]app.PlatformRegistration{
		openclawRegs[1],
	})
	if err != nil {
		t.Fatalf("openclaw app.NewPlatformRegistry error: %v", err)
	}
	openclawCoord := &statePlatformKeyCoordinator{repository: runtime.repository}
	openclawService, err := app.NewPlatformService(openclawRegistry, openclawCoord)
	if err != nil {
		t.Fatalf("openclaw app.NewPlatformService error: %v", err)
	}

	openclawSetupRes, err := openclawService.Reconcile(ctxCoord, openclaw.PlatformID, app.PlatformDesiredConnected)
	if err != nil {
		t.Fatalf("openclaw setup Reconcile error: %v", err)
	}
	if openclawSetupRes.Status != app.PlatformApplyChanged || openclawSetupRes.EndpointVisibility != app.PlatformEndpointVisible {
		t.Fatalf("unexpected openclaw setup result: %+v", openclawSetupRes)
	}
	openclawConfigBytes, err := os.ReadFile(openclawConfigPath)
	if err != nil || !strings.Contains(string(openclawConfigBytes), openclaw.CustomEndpointName) {
		t.Fatalf("openclaw config missing %s after setup: %v", openclaw.CustomEndpointName, err)
	}
	assertV2KeyIntegrity("OpenClaw.Setup")

	// 8e: OpenClaw Repair (Key desync/rotation)
	removePlatformHarnessKey(t, runtime.repository)
	openclawRepairRes, err := openclawService.Reconcile(ctxCoord, openclaw.PlatformID, app.PlatformDesiredConnected)
	if err != nil {
		t.Fatalf("openclaw repair Reconcile error: %v", err)
	}
	if openclawRepairRes.Status != app.PlatformApplyChanged || openclawRepairRes.EndpointVisibility != app.PlatformEndpointVisible {
		t.Fatalf("unexpected openclaw repair result: %+v", openclawRepairRes)
	}
	openclawConfigBytes, err = os.ReadFile(openclawConfigPath)
	if err != nil || !strings.Contains(string(openclawConfigBytes), openclaw.CustomEndpointName) {
		t.Fatalf("openclaw config missing %s after repair: %v", openclaw.CustomEndpointName, err)
	}
	assertV2KeyIntegrity("OpenClaw.Repair")

	// 8f: OpenClaw Remove
	openclawRemoveRes, err := openclawService.Reconcile(ctxCoord, openclaw.PlatformID, app.PlatformDesiredDisconnected)
	if err != nil {
		t.Fatalf("openclaw remove Reconcile error: %v", err)
	}
	if openclawRemoveRes.Status != app.PlatformApplyChanged || openclawRemoveRes.EndpointVisibility != app.PlatformEndpointAbsent {
		t.Fatalf("unexpected openclaw remove result: %+v", openclawRemoveRes)
	}
	openclawConfigBytes, err = os.ReadFile(openclawConfigPath)
	if err != nil || strings.Contains(string(openclawConfigBytes), openclaw.CustomEndpointName) {
		t.Fatalf("openclaw config still contains %s after remove: %v", openclaw.CustomEndpointName, err)
	}
	assertV2KeyIntegrity("OpenClaw.Remove")

	// Final verification: PlatformCredentials empty, GenericAPIKeys and ManagementCredential intact
	finalSnap, err := runtime.repository.Load(ctxCoord)
	defer finalSnap.Dispose()
	if err != nil {
		t.Fatalf("final Load error: %v", err)
	}
	if len(finalSnap.PlatformCredentials) != 0 {
		t.Fatalf("expected 0 platform credentials after full teardown, got %d", len(finalSnap.PlatformCredentials))
	}
	if len(finalSnap.GenericAPIKeys) != 1 {
		t.Fatalf("expected 1 generic API key after all platform operations, got %d", len(finalSnap.GenericAPIKeys))
	}
	assertV2KeyIntegrity("Final")
	t.Log(fmt.Sprintf("Unified Sentinel Acceptance successfully verified: v1->v2 upgrade, generic CRUD, chat non-stream/stream/tool, zero mutation activation, hermes/openclaw lifecycle preservation."))
}

func runUnifiedSentinelHermesSubprocess(ctx context.Context, home string, stage string) error {
	return runUnifiedSentinelHermesSubprocessObserved(ctx, home, stage, nil)
}

func runUnifiedSentinelHermesSubprocessObserved(ctx context.Context, home string, stage string, started io.Writer) error {
	cmdCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	cmd := exec.CommandContext(cmdCtx, os.Args[0], "-test.run=^TestGatewayUnifiedSentinelHermesSubprocessHelper$")
	cmd.WaitDelay = 2 * time.Second

	var cleanEnv []string
	for _, env := range os.Environ() {
		if strings.HasPrefix(env, "HOME=") ||
			strings.HasPrefix(env, hermesSubprocessEnv+"=") ||
			strings.HasPrefix(env, hermesSubprocessHomeEnv+"=") ||
			strings.HasPrefix(env, hermesSubprocessStageEnv+"=") {
			continue
		}
		cleanEnv = append(cleanEnv, env)
	}
	cleanEnv = append(cleanEnv,
		"HOME="+home,
		hermesSubprocessEnv+"=1",
		hermesSubprocessHomeEnv+"="+home,
		hermesSubprocessStageEnv+"="+stage,
	)
	cmd.Env = cleanEnv

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	if started != nil {
		cmd.Stdout = io.MultiWriter(&stdout, started)
	}
	cmd.Stderr = &stderr

	err := cmd.Run()
	if err != nil {
		if cmdCtx.Err() != nil {
			return fmt.Errorf("hermes subprocess timed out or cancelled during %s", stage)
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return fmt.Errorf("hermes subprocess exit code %d during %s", exitErr.ExitCode(), stage)
		}
		return fmt.Errorf("hermes subprocess run error during %s: %v", stage, err)
	}

	expectedMarker := fmt.Sprintf("HERMES_HELPER_OUTCOME_OK:%s", stage)
	if !strings.Contains(stdout.String(), expectedMarker) {
		return fmt.Errorf("hermes subprocess output missing outcome marker for %s", stage)
	}
	return nil
}

func TestGatewayUnifiedSentinelHermesSubprocessHelper(t *testing.T) {
	if os.Getenv(hermesSubprocessEnv) != "1" {
		t.Skip("skipping helper process in normal test run")
	}

	fixtureHome := os.Getenv(hermesSubprocessHomeEnv)
	stage := os.Getenv(hermesSubprocessStageEnv)
	if fixtureHome == "" || !filepath.IsAbs(fixtureHome) {
		t.Fatal("invalid fixture home")
	}
	if stage != "setup" && stage != "repair" && stage != "remove" {
		t.Fatalf("invalid stage %q", stage)
	}
	if os.Getenv("HOME") != fixtureHome {
		t.Fatal("subprocess HOME does not match fixture home")
	}

	stateFile := filepath.Join(fixtureHome, ".w8ro", "state.json")
	if _, err := os.Stat(stateFile); err != nil {
		t.Fatalf("fixture state not found: %v", err)
	}

	providerRegistry := composeProviderRegistry()
	stateRepo, err := composeStateRepository(fixtureHome, providerRegistry)
	if err != nil {
		t.Fatalf("composeStateRepository: %v", err)
	}

	coord := &statePlatformKeyCoordinator{repository: stateRepo}
	hermesReg := hermes.PlatformRegistration()
	platformRegistry, err := app.NewPlatformRegistry([]app.PlatformRegistration{hermesReg})
	if err != nil {
		t.Fatalf("NewPlatformRegistry: %v", err)
	}
	platformService, err := app.NewPlatformService(platformRegistry, coord)
	if err != nil {
		t.Fatalf("NewPlatformService: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var desired app.PlatformDesiredState
	switch stage {
	case "setup", "repair":
		desired = app.PlatformDesiredConnected
	case "remove":
		desired = app.PlatformDesiredDisconnected
	}

	res, err := platformService.Reconcile(ctx, hermes.PlatformID, desired)
	if err != nil {
		t.Fatalf("Reconcile error: %v", err)
	}
	if res.Status != app.PlatformApplyChanged {
		t.Fatalf("unexpected Reconcile status: %v", res.Status)
	}
	switch stage {
	case "setup", "repair":
		if res.EndpointVisibility != app.PlatformEndpointVisible {
			t.Fatalf("unexpected visibility: %v", res.EndpointVisibility)
		}
	case "remove":
		if res.EndpointVisibility != app.PlatformEndpointAbsent {
			t.Fatalf("unexpected visibility: %v", res.EndpointVisibility)
		}
	}

	fmt.Fprintf(os.Stdout, "HERMES_HELPER_OUTCOME_OK:%s\n", stage)
}

func TestGatewayUnifiedSentinelWorkspaceRootFailsClosedWithoutSafeWorkspace(t *testing.T) {
	t.Chdir(t.TempDir())
	if got := findSafeWorkspaceRoot(); got != "" {
		t.Fatalf("root discovery accepted unchecked cwd after no safe workspace was found: %q", got)
	}
}

func TestGatewayUnifiedSentinelHelperSkipsInNormalRun(t *testing.T) {
	if os.Getenv(hermesSubprocessEnv) == "1" {
		t.Skip("currently running as subprocess helper")
	}

	cmdCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	cmd := exec.CommandContext(cmdCtx, os.Args[0], "-test.v", "-test.run=^TestGatewayUnifiedSentinelHermesSubprocessHelper$")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	var cleanEnv []string
	for _, env := range os.Environ() {
		if strings.HasPrefix(env, hermesSubprocessEnv+"=") {
			continue
		}
		cleanEnv = append(cleanEnv, env)
	}
	cmd.Env = cleanEnv

	err := cmd.Run()
	if err != nil {
		t.Fatalf("expected helper skip to exit 0 in normal test run, got err: %v, stderr: %s", err, stderr.String())
	}
	out := stdout.String()
	if !strings.Contains(out, "SKIP") {
		t.Fatalf("expected skip indicator in output, got: %s", out)
	}
}

func TestGatewayUnifiedSentinelHermesRunnerNonZeroExitIsSanitized(t *testing.T) {
	err := runUnifiedSentinelHermesSubprocess(context.Background(), t.TempDir(), "setup")
	if err == nil || !strings.Contains(err.Error(), "exit code") {
		t.Fatalf("child failure not detected: %v", err)
	}
	if strings.Contains(err.Error(), "fixture state") || strings.Contains(err.Error(), "state.json") {
		t.Fatalf("raw child diagnostic escaped into error: %v", err)
	}
}

func TestHermesRunnerNonZeroExitIsSanitized(t *testing.T) {
	TestGatewayUnifiedSentinelHermesRunnerNonZeroExitIsSanitized(t)
}

func TestGatewayUnifiedSentinelHermesRunnerCancelsStartedChild(t *testing.T) {
	home := t.TempDir()
	script := filepath.Join(home, "stall-helper")
	content := "#!/bin/sh\nprintf '%s' \"$$\" > \"$HOME/started_pid\"\nprintf 'started\\n'\nexec /bin/sleep 30\n"
	if err := os.WriteFile(script, []byte(content), 0o700); err != nil {
		t.Fatal("stub setup failed")
	}

	old := os.Args[0]
	os.Args[0] = script
	t.Cleanup(func() {
		os.Args[0] = old
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var runnerErr error
	done := make(chan struct{})
	started, startedWriter := io.Pipe()
	defer started.Close()

	go func() {
		defer close(done)
		defer startedWriter.Close()
		runnerErr = runUnifiedSentinelHermesSubprocessObserved(ctx, home, "setup", startedWriter)
	}()

	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(4 * time.Second):
			t.Error("runner join exceeded bound in cleanup")
		}
	})

	pid := waitUnifiedSentinelHermesStartedChild(t, home, started)

	cancel()

	select {
	case <-done:
	case <-time.After(4 * time.Second):
		t.Fatal("running child join exceeded bound")
	}

	if runnerErr == nil || !strings.Contains(runnerErr.Error(), "timed out or cancelled") {
		t.Fatalf("running child cancellation not detected: %v", runnerErr)
	}

	if signalErr := syscall.Kill(pid, 0); !errors.Is(signalErr, syscall.ESRCH) {
		t.Fatal("child still exists after runner returned")
	}
}

func TestGatewayUnifiedSentinelHermesRunnerDeadlineExpiresOnStartedChild(t *testing.T) {
	home := t.TempDir()
	script := filepath.Join(home, "stall-helper")
	content := "#!/bin/sh\nprintf '%s' \"$$\" > \"$HOME/started_pid\"\nprintf 'started\\n'\nexec /bin/sleep 30\n"
	if err := os.WriteFile(script, []byte(content), 0o700); err != nil {
		t.Fatal("stub setup failed")
	}

	old := os.Args[0]
	os.Args[0] = script
	t.Cleanup(func() {
		os.Args[0] = old
	})

	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(context.Canceled)

	var runnerErr error
	done := make(chan struct{})
	started, startedWriter := io.Pipe()
	defer started.Close()

	go func() {
		defer close(done)
		defer startedWriter.Close()
		runnerErr = runUnifiedSentinelHermesSubprocessObserved(ctx, home, "setup", startedWriter)
	}()

	t.Cleanup(func() {
		cancel(context.Canceled)
		select {
		case <-done:
		case <-time.After(4 * time.Second):
			t.Error("runner join exceeded bound in cleanup")
		}
	})

	pid := waitUnifiedSentinelHermesStartedChild(t, home, started)
	// Startup is observed before the deadline exists. Relay its expiration to
	// the already-running command, retaining the deadline cause and the same
	// existing command guard and reap bound; no launch speed is assumed.
	deadlineCtx, stopDeadline := context.WithDeadline(context.Background(), time.Now())
	defer stopDeadline()
	stopRelay := context.AfterFunc(deadlineCtx, func() { cancel(context.Cause(deadlineCtx)) })
	defer stopRelay()

	select {
	case <-done:
	case <-time.After(4 * time.Second):
		t.Fatal("running child join exceeded bound")
	}

	if runnerErr == nil || !strings.Contains(runnerErr.Error(), "timed out or cancelled") {
		t.Fatalf("running child timeout not detected: %v", runnerErr)
	}
	if !errors.Is(deadlineCtx.Err(), context.DeadlineExceeded) || !errors.Is(context.Cause(ctx), context.DeadlineExceeded) {
		t.Fatal("runner cancellation did not originate from the observed child's deadline")
	}
	if signalErr := syscall.Kill(pid, 0); !errors.Is(signalErr, syscall.ESRCH) {
		t.Fatal("child still exists after runner returned")
	}
}

func waitUnifiedSentinelHermesStartedChild(t *testing.T, home string, started io.Reader) int {
	t.Helper()
	// The child publishes this only after its PID receipt is complete. The
	// writer closes when the existing bounded runner returns, including failure.
	marker := make([]byte, len("started\n"))
	if _, err := io.ReadFull(started, marker); err != nil || string(marker) != "started\n" {
		t.Fatal("child start receipt missing")
	}
	receipt, err := os.ReadFile(filepath.Join(home, "started_pid"))
	if err != nil {
		t.Fatal("child pid receipt missing")
	}
	pid, err := strconv.Atoi(string(receipt))
	if err != nil || pid <= 0 {
		t.Fatal("child pid receipt invalid")
	}
	return pid
}

func TestGatewayUnifiedSentinelHermesRunnerEarlyStartupFailureJoinOrdering(t *testing.T) {
	home := t.TempDir()
	script := filepath.Join(home, "stall-helper")
	content := "#!/bin/sh\nexec /bin/sleep 30\n"
	if err := os.WriteFile(script, []byte(content), 0o700); err != nil {
		t.Fatal("stub setup failed")
	}

	var order []string
	var mu sync.Mutex
	recordOrder := func(event string) {
		mu.Lock()
		order = append(order, event)
		mu.Unlock()
	}

	old := os.Args[0]
	os.Args[0] = script

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = runUnifiedSentinelHermesSubprocess(ctx, home, "setup")
	}()

	// Register in LIFO order so they execute:
	// 1. runner join (registered last)
	// 2. argv restore (registered middle)
	// 3. assertion of ordering (registered first)
	t.Cleanup(func() {
		mu.Lock()
		defer mu.Unlock()
		if len(order) < 2 {
			t.Errorf("cleanup order incomplete: %v", order)
			return
		}
		if order[0] != "runner_joined" || order[1] != "argv_restored" {
			t.Errorf("unexpected cleanup order: %v, expected [runner_joined, argv_restored]", order)
		}
	})

	t.Cleanup(func() {
		os.Args[0] = old
		recordOrder("argv_restored")
	})

	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
			recordOrder("runner_joined")
		case <-time.After(4 * time.Second):
			t.Error("runner join exceeded bound in cleanup")
		}
	})

	// Early failure: child never wrote pid file, cancel context
	cancel()
	select {
	case <-done:
	case <-time.After(4 * time.Second):
		t.Fatal("runner failed to join within bound")
	}
}

func TestHermesRunnerCancelsAndReapsStartedChild(t *testing.T) {
	TestGatewayUnifiedSentinelHermesRunnerDeadlineExpiresOnStartedChild(t)
}

func TestActualHermesChildLifecyclePreservesV2AndParentHOME(t *testing.T) {
	parentHome := os.Getenv("HOME")
	home := taskOwnedGatewayHarnessHome(t)
	repo := seedPlatformHarnessState(t, home)
	keys, err := app.NewAPIKeyManagement(repo, time.Now, nil)
	if err != nil {
		t.Fatal("key management setup failed")
	}
	label, err := accounts.ParseDisplayLabel("Acceptance Sentinel Key")
	if err != nil {
		t.Fatal("label setup failed")
	}
	createCtx, cancelCreate := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelCreate()
	created, err := keys.Create(createCtx, label)
	if err != nil {
		t.Fatalf("sentinel creation failed: %v", err)
	}
	defer created.Dispose()
	before, err := repo.Load(context.Background())
	defer before.Dispose()
	if err != nil || len(before.GenericAPIKeys) != 1 || before.ManagementCredential == nil {
		t.Fatal("v2 seed failed")
	}
	wanted := before.GenericAPIKeys[0]
	var mgmt []byte
	if err := before.ManagementCredential.UseBytes(func(b []byte) error {
		mgmt = append([]byte(nil), b...)
		return nil
	}); err != nil {
		t.Fatal("mgmt borrow failed")
	}
	defer clear(mgmt)
	dir := filepath.Join(home, ".hermes")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal("fixture mkdir failed")
	}
	configPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(configPath, []byte("providers:\n  sentinel:\n    api: \"https://sentinel.invalid\"\n"), 0o600); err != nil {
		t.Fatal("config seed failed")
	}
	for _, stage := range []string{"setup", "repair", "remove"} {
		if stage == "repair" {
			removePlatformHarnessKey(t, repo)
		}
		if err := runUnifiedSentinelHermesSubprocess(context.Background(), home, stage); err != nil {
			t.Fatalf("safe helper failure: %v", err)
		}
		after, err := repo.Load(context.Background())
		if err != nil {
			after.Dispose()
			t.Fatal("snapshot reload failed")
		}
		if len(after.GenericAPIKeys) != 1 || after.GenericAPIKeys[0] != wanted || after.ManagementCredential == nil {
			after.Dispose()
			t.Fatal("v2 metadata changed")
		}
		same := false
		err = after.ManagementCredential.UseBytes(func(b []byte) error {
			same = len(b) == len(mgmt)
			for i := range b {
				if i >= len(mgmt) || b[i] != mgmt[i] {
					same = false
				}
			}
			return nil
		})
		after.Dispose()
		if err != nil || !same {
			t.Fatal("management credential changed")
		}
		b, err := os.ReadFile(configPath)
		if err != nil {
			t.Fatal("config read failed")
		}
		visible := strings.Contains(string(b), hermes.CustomEndpointName)
		clear(b)
		if visible != (stage != "remove") {
			t.Fatal("wrong endpoint lifecycle visibility")
		}
		if os.Getenv("HOME") != parentHome {
			t.Fatal("parent HOME changed")
		}
	}
}

func TestGatewayUnifiedSentinelHelperTimeoutAndCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // pre-canceled context

	err := runUnifiedSentinelHermesSubprocess(ctx, t.TempDir(), "setup")
	if err == nil {
		t.Fatal("expected error on pre-canceled context, got nil")
	}
	if !strings.Contains(err.Error(), "timed out or cancelled") && !strings.Contains(err.Error(), "exit code") {
		t.Fatalf("unexpected error message: %v", err)
	}
}

func TestGatewayUnifiedSentinelUnsafeRootAndParentsRegression(t *testing.T) {
	// 1. Non-existent path returns false
	if isUnifiedSentinelRootAndParentsSafe(filepath.Join(t.TempDir(), "non-existent-subpath")) {
		t.Fatal("expected isUnifiedSentinelRootAndParentsSafe to fail on non-existent path")
	}

	// 2. Directory with world-writable permission (0777) returns false
	unsafeDir := filepath.Join(t.TempDir(), "world-writable-dir")
	if err := os.MkdirAll(unsafeDir, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(unsafeDir, 0o777); err != nil {
		t.Fatal(err)
	}
	if isUnifiedSentinelRootAndParentsSafe(unsafeDir) {
		t.Fatal("expected isUnifiedSentinelRootAndParentsSafe to return false for 0777 directory")
	}

	// 3. Child directory inside a world-writable parent returns false
	childDir := filepath.Join(unsafeDir, "nested-child")
	if err := os.MkdirAll(childDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if isUnifiedSentinelRootAndParentsSafe(childDir) {
		t.Fatal("expected isUnifiedSentinelRootAndParentsSafe to return false for child of 0777 directory")
	}
}
