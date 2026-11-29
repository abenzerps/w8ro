//go:build openclaw_e2e

package openclaw

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/core/models"
	corerouter "github.com/abenzerps/w8ro/internal/core/router"
	"github.com/abenzerps/w8ro/internal/gateway"
)

type fakeMCPServerSnapshot struct {
	initCount   int
	initedCount int
	listCount   int
	callCount   int
	closeCount  int
}

type sentinelFakeMCPServer struct {
	mu            sync.Mutex
	initCount     int
	initedCount   int
	listCount     int
	callCount     int
	closeCount    int
	toolSchema    json.RawMessage
	customTools   []map[string]any
	executeResult string
	server        *http.Server
	listener      net.Listener
	port          int
	serveErrCh    chan error
}

func (s *sentinelFakeMCPServer) setExecuteResult(res string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.executeResult = res
}

func (s *sentinelFakeMCPServer) setCustomTools(tools []map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.customTools = tools
}

func startSentinelFakeMCPServer(t *testing.T, schema string) *sentinelFakeMCPServer {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen on loopback for fake MCP: %v", err)
	}
	s := &sentinelFakeMCPServer{
		listener:   listener,
		port:       listener.Addr().(*net.TCPAddr).Port,
		toolSchema: json.RawMessage(schema),
		serveErrCh: make(chan error, 1),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/mcp", s.handleMCP)
	s.server = &http.Server{Handler: mux}

	t.Cleanup(func() {
		ctxShutdown, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := s.server.Shutdown(ctxShutdown); err != nil {
			t.Errorf("fake MCP server shutdown failed: %v", err)
		}
		_ = s.listener.Close()
		select {
		case err := <-s.serveErrCh:
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				t.Errorf("fake MCP server serve returned unexpected error: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Errorf("fake MCP server goroutine join timed out")
		}
	})

	go func() {
		err := s.server.Serve(listener)
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.serveErrCh <- err
			return
		}
		s.serveErrCh <- nil
	}()
	return s
}

func (s *sentinelFakeMCPServer) snapshot() fakeMCPServerSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return fakeMCPServerSnapshot{
		initCount:   s.initCount,
		initedCount: s.initedCount,
		listCount:   s.listCount,
		callCount:   s.callCount,
		closeCount:  s.closeCount,
	}
}

func (s *sentinelFakeMCPServer) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.initCount = 0
	s.initedCount = 0
	s.listCount = 0
	s.callCount = 0
	s.closeCount = 0
}

func (s *sentinelFakeMCPServer) handleMCP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if r.Method == http.MethodDelete {
		s.mu.Lock()
		s.closeCount++
		s.mu.Unlock()
		w.WriteHeader(http.StatusOK)
		return
	}
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var msg struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      any             `json:"id"`
		Method  string          `json:"method"`
		Params  json.RawMessage `json:"params"`
	}
	if err := json.NewDecoder(r.Body).Decode(&msg); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	switch msg.Method {
	case "initialize":
		s.mu.Lock()
		s.initCount++
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Mcp-Session-Id", "sentinel-mcp-session-1")
		resp := map[string]any{
			"jsonrpc": "2.0",
			"id":      msg.ID,
			"result": map[string]any{
				"protocolVersion": "2025-11-25",
				"capabilities": map[string]any{
					"tools": map[string]any{},
				},
				"serverInfo": map[string]any{
					"name":    "sentinel-fake-mcp",
					"version": "1.0.0",
				},
			},
		}
		_ = json.NewEncoder(w).Encode(resp)
	case "notifications/initialized":
		s.mu.Lock()
		s.initedCount++
		s.mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
	case "tools/list":
		s.mu.Lock()
		s.listCount++
		schema := s.toolSchema
		customTools := s.customTools
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		toolsList := customTools
		if toolsList == nil {
			toolsList = []map[string]any{
				{
					"name":        "sentinel_tool",
					"description": "SENTINEL tool description for MCP regression probe",
					"inputSchema": schema,
				},
			}
		}
		resp := map[string]any{
			"jsonrpc": "2.0",
			"id":      msg.ID,
			"result": map[string]any{
				"tools": toolsList,
			},
		}
		_ = json.NewEncoder(w).Encode(resp)
	case "tools/call":
		s.mu.Lock()
		s.callCount++
		res := s.executeResult
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if res != "" {
			resp := map[string]any{
				"jsonrpc": "2.0",
				"id":      msg.ID,
				"result": map[string]any{
					"content": []map[string]any{
						{
							"type": "text",
							"text": res,
						},
					},
					"isError": false,
				},
			}
			_ = json.NewEncoder(w).Encode(resp)
			return
		}
		resp := map[string]any{
			"jsonrpc": "2.0",
			"id":      msg.ID,
			"error": map[string]any{
				"code":    -32601,
				"message": "Tool execution is not allowed in regression probe",
			},
		}
		_ = json.NewEncoder(w).Encode(resp)
	default:
		w.Header().Set("Content-Type", "application/json")
		resp := map[string]any{
			"jsonrpc": "2.0",
			"id":      msg.ID,
			"error": map[string]any{
				"code":    -32601,
				"message": "Method not found",
			},
		}
		_ = json.NewEncoder(w).Encode(resp)
	}
}

func buildDarwinSandboxProfileWithPorts(ports ...int) string {
	var b strings.Builder
	b.WriteString("(version 1)\n(allow default)\n(deny network-outbound)\n")
	for _, port := range ports {
		if port > 0 {
			fmt.Fprintf(&b, "(allow network-outbound (remote ip \"localhost:%d\"))\n", port)
		}
	}
	return b.String()
}

func runKernelSandboxTwoPortSelfTest(t *testing.T) {
	t.Helper()
	lAllowed1, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("self-test listen allowed 1 failed: %v", err)
	}
	t.Cleanup(func() { _ = lAllowed1.Close() })
	allowedPort1 := lAllowed1.Addr().(*net.TCPAddr).Port

	lAllowed2, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("self-test listen allowed 2 failed: %v", err)
	}
	t.Cleanup(func() { _ = lAllowed2.Close() })
	allowedPort2 := lAllowed2.Addr().(*net.TCPAddr).Port

	lDenied, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("self-test listen denied failed: %v", err)
	}
	t.Cleanup(func() { _ = lDenied.Close() })
	deniedPort := lDenied.Addr().(*net.TCPAddr).Port

	prof := buildDarwinSandboxProfileWithPorts(allowedPort1, allowedPort2)

	probePort := func(port int, expectSuccess bool) {
		t.Helper()
		ctxProbe, cancelProbe := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancelProbe()
		cmdProbe := exec.CommandContext(ctxProbe, "/usr/bin/sandbox-exec", "-p", prof, "/usr/bin/nc", "-z", "-G", "1", "127.0.0.1", fmt.Sprintf("%d", port))
		cmdProbe.Env = []string{"PATH=/usr/bin:/bin"}
		stdoutProbe := newTestBoundedBuffer(4096)
		defer func() { stdoutProbe.Dispose() }()
		stderrProbe := newTestBoundedBuffer(4096)
		defer func() { stderrProbe.Dispose() }()
		cmdProbe.Stdout = stdoutProbe
		cmdProbe.Stderr = stderrProbe

		errProbe := cmdProbe.Run()
		if ctxProbe.Err() != nil {
			t.Fatalf("sandbox self-test probe port %d timed out: %v", port, ctxProbe.Err())
		}
		if stdoutProbe.overflow || stderrProbe.overflow {
			t.Fatalf("sandbox self-test probe port %d buffer overflowed", port)
		}
		if expectSuccess && errProbe != nil {
			t.Fatalf("sandbox self-test probe allowed port %d failed: %v (stderr: %s)", port, errProbe, stderrProbe.String())
		}
		if !expectSuccess && errProbe == nil {
			t.Fatalf("sandbox self-test probe denied port %d unexpectedly succeeded", port)
		}
	}

	probePort(allowedPort1, true)
	probePort(allowedPort2, true)
	probePort(deniedPort, false)
}

type continuationMCPCountingHostResolver struct {
	mu          sync.Mutex
	calls       int
	resolution  gateway.HostModelResolution
	resolutions map[models.HostModelID]gateway.HostModelResolution
}

func (r *continuationMCPCountingHostResolver) ResolveHostModel(_ context.Context, host models.HostModelID) (gateway.HostModelResolution, app.ModelHostDisposition, error) {
	r.mu.Lock()
	r.calls++
	if r.resolutions != nil {
		if res, ok := r.resolutions[host]; ok {
			r.mu.Unlock()
			return res, app.ModelHostServing, nil
		}
	}
	res := r.resolution
	r.mu.Unlock()
	return res, app.ModelHostServing, nil
}

func (r *continuationMCPCountingHostResolver) callCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

type continuationMCPAcceptingChatExecution struct {
	mu                       sync.Mutex
	calls                    int
	lastRequest              app.ExecutionRequest
	requestCheck             error
	expectedToolName         string
	expectedSchemaSubstrings []string
}

func (e *continuationMCPAcceptingChatExecution) Execute(
	_ context.Context,
	req app.ExecutionRequest,
	_ []accounts.Account,
	_ corerouter.VariantAccessor,
	consumer app.ExecutionEventConsumer,
) app.ExecutionFailure {
	e.mu.Lock()
	e.calls++
	e.lastRequest = req

	tools := req.Tools()
	if len(tools) != 1 {
		e.requestCheck = fmt.Errorf("expected 1 tool in ExecutionRequest, got %d", len(tools))
	} else {
		tool := tools[0]
		expectedName := e.expectedToolName
		if expectedName == "" {
			expectedName = "sentinel_mcp__sentinel_tool"
		}
		if tool.Name().String() != expectedName {
			e.requestCheck = fmt.Errorf("expected tool name %q, got %q", expectedName, tool.Name().String())
		} else {
			schemaJSON := string(tool.Schema().JSON())
			for _, sub := range e.expectedSchemaSubstrings {
				if !strings.Contains(schemaJSON, sub) {
					e.requestCheck = fmt.Errorf("expected tool schema to contain %q, got %s", sub, schemaJSON)
					break
				}
			}
		}
	}
	checkErr := e.requestCheck
	e.mu.Unlock()

	if checkErr != nil {
		f, _ := app.NewExecutionFailure(app.ExecutionFailureInvalidRequest)
		return f
	}

	contentEv, err := app.NewExecutionContentEvent("SENTINEL response from fake provider: baseline verified.")
	if err != nil {
		f, _ := app.NewExecutionFailure(app.ExecutionFailureResponseStarted)
		return f
	}
	if err := consumer(contentEv); err != nil {
		f, _ := app.NewExecutionFailure(app.ExecutionFailureResponseStarted)
		return f
	}
	finishEv, err := app.NewExecutionFinishEvent(app.ExecutionFinishStop)
	if err != nil {
		f, _ := app.NewExecutionFailure(app.ExecutionFailureResponseStarted)
		return f
	}
	if err := consumer(finishEv); err != nil {
		f, _ := app.NewExecutionFailure(app.ExecutionFailureResponseStarted)
		return f
	}
	return app.NoExecutionFailure()
}

func (e *continuationMCPAcceptingChatExecution) ExecutionObservations() app.ExecutionObservationSnapshot {
	return app.ExecutionObservationSnapshot{
		SchemaVersion: app.ExecutionObservationSchemaVersion,
		Counts:        []app.ExecutionObservationCount{},
	}
}

func (e *continuationMCPAcceptingChatExecution) callCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.calls
}

func (e *continuationMCPAcceptingChatExecution) checkError() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.requestCheck
}

func setupContinuationMCPGatewayServer(
	t *testing.T,
	keyStr string,
	chatExec gateway.ChatExecution,
	hostResolver *continuationMCPCountingHostResolver,
) (*gateway.Server, int) {
	t.Helper()
	modelSpecs := []struct {
		hostID   string
		familyID string
		display  string
	}{
		{"google-gemini/gemini-2.5-flash", "google-gemini", "Gemini 2.5 Flash"},
		{"gemini-3.8-flash-medium", "gemini", "Gemini 3.8 Flash Medium"},
		{"claude-sonnet-4-6", "claude-gpt", "Claude Sonnet 4.6"},
		{"gpt-oss-120b-medium", "claude-gpt", "GPT-OSS 120B Medium"},
	}

	providerID, err := accounts.ParseProviderID("google-gemini")
	if err != nil {
		t.Fatalf("ParseProviderID google-gemini failed: %v", err)
	}

	listings := make([]gateway.HostModelListing, 0, len(modelSpecs))
	resolutions := make(map[models.HostModelID]gateway.HostModelResolution, len(modelSpecs))

	for _, spec := range modelSpecs {
		host, err := models.ParseHostModelID(spec.hostID)
		if err != nil {
			t.Fatalf("ParseHostModelID %s failed: %v", spec.hostID, err)
		}
		providerModel, err := models.ParseProviderModelID(spec.hostID)
		if err != nil {
			t.Fatalf("ParseProviderModelID %s failed: %v", spec.hostID, err)
		}
		upstreamModel, err := models.ParseUpstreamExecutionModelID(spec.hostID)
		if err != nil {
			t.Fatalf("ParseUpstreamExecutionModelID %s failed: %v", spec.hostID, err)
		}
		family, err := models.ParseFamilyID(spec.familyID)
		if err != nil {
			t.Fatalf("ParseFamilyID %s failed: %v", spec.familyID, err)
		}
		display, err := models.ParseDisplayName(spec.display)
		if err != nil {
			t.Fatalf("ParseDisplayName %s failed: %v", spec.display, err)
		}
		contextLimit, _ := models.NewTokenLimit(128000)
		outputLimit, _ := models.NewTokenLimit(8192)

		variant, err := models.NewServingVariant(models.ServingVariantInput{
			HostModelID: host, ProviderModelID: providerModel, UpstreamExecutionModelID: upstreamModel,
			FamilyID: family, DisplayName: display,
			Capabilities:      []models.Capability{models.CapabilityText},
			ContextTokenLimit: contextLimit, OutputTokenLimit: outputLimit, Freshness: models.FreshnessFresh,
		})
		if err != nil {
			t.Fatalf("NewServingVariant %s failed: %v", spec.hostID, err)
		}

		cleanID := strings.ReplaceAll(strings.ReplaceAll(strings.ReplaceAll(spec.hostID, "-", "_"), "/", "_"), ".", "_")
		accountID, err := accounts.ParseAccountID("acc_sentinel_" + cleanID)
		if err != nil {
			t.Fatalf("ParseAccountID failed: %v", err)
		}
		kind, _ := accounts.ParseAccountKind("personal")
		scope, err := accounts.ParseScopeKey("sentinel_scope_" + cleanID)
		if err != nil {
			t.Fatalf("ParseScopeKey failed: %v", err)
		}
		label, _ := accounts.ParseDisplayLabel("Sentinel " + spec.display)
		generation, _ := accounts.NewGeneration(1)
		now := time.Now().UTC()
		timestamp, _ := accounts.ParseTimestamp(now.Format(time.RFC3339Nano))

		account := accounts.Account{
			ID: accountID, ProviderID: providerID, Kind: kind, ScopeKey: scope, DisplayLabel: label,
			ManualInactive: false, AuthenticationState: accounts.AuthenticationReady,
			SetupState: accounts.SetupReady, CredentialGeneration: generation,
			CreatedAt: timestamp, UpdatedAt: timestamp,
		}
		if err := account.Validate(); err != nil {
			t.Fatalf("account.Validate failed: %v", err)
		}

		identity, err := app.NewExecutionModelIdentity(account.ProviderID, variant)
		if err != nil {
			t.Fatalf("NewExecutionModelIdentity failed: %v", err)
		}
		variants, err := models.NewServingVariants([]models.ServingVariant{variant})
		if err != nil {
			t.Fatalf("NewServingVariants failed: %v", err)
		}
		accessor := &continuationVariantAccessor{
			host:      host,
			byAccount: map[accounts.AccountID]models.ServingVariants{account.ID: variants},
		}
		res := gateway.HostModelResolution{
			Identity: identity, AvailableAccounts: []accounts.Account{account}, Variants: accessor,
		}
		resolutions[host] = res
		listings = append(listings, gateway.HostModelListing{Primary: host})
	}

	hostResolver.resolutions = resolutions
	firstHost, _ := models.ParseHostModelID(modelSpecs[0].hostID)
	hostResolver.resolution = resolutions[firstHost]

	keyProvider := &continuationKeyProvider{key: []byte(keyStr)}
	modelListResolver := &continuationModelListResolver{
		listings: listings,
	}

	var boundPort int
	listenFunc := func(network, _ string) (net.Listener, error) {
		if network == "tcp6" {
			return nil, syscall.EAFNOSUPPORT
		}
		l, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			return nil, err
		}
		boundPort = l.Addr().(*net.TCPAddr).Port
		return l, nil
	}

	gwServer, err := gateway.NewServer(
		keyProvider,
		&continuationAccountAccessor{},
		&continuationAccountActivator{},
		hostResolver,
		modelListResolver,
		chatExec,
		listenFunc,
	)
	if err != nil {
		t.Fatalf("gateway.NewServer failed: %v", err)
	}
	if err := gwServer.Start(); err != nil {
		t.Fatalf("gwServer.Start failed: %v", err)
	}

	t.Cleanup(func() {
		ctxShutdown, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := gwServer.Shutdown(ctxShutdown); err != nil {
			t.Errorf("gwServer.Shutdown failed: %v", err)
		}
		if err := gwServer.Wait(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("gwServer.Wait returned unexpected error: %v", err)
		}
	})

	if err := gwServer.MarkReady(); err != nil {
		t.Fatalf("gwServer.MarkReady failed: %v", err)
	}
	return gwServer, boundPort
}

func TestOpenClawMCPToolSchemaRegression(t *testing.T) {
	binPath, err := resolveOpenClawBinary()
	if err != nil {
		t.Fatalf("acceptance invocation requires openclaw binary: %v", err)
	}

	// 1. Verify exact OpenClaw version under task-owned isolated profile
	_, verChildEnv := setupIsolatedE2EProfile(t)
	ctxVer, cancelVer := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelVer()
	versionProfile := buildDarwinSandboxProfileWithPorts() // deny all network outbound
	version, err := detectOpenClawVersion(ctxVer, versionProfile, binPath, verChildEnv)
	if err != nil {
		t.Fatalf("failed to detect openclaw version: %v", err)
	}
	if version != expectedOpenClawVersion {
		t.Fatalf("acceptance invocation requires exact %q, got: %q", expectedOpenClawVersion, version)
	}

	// 2. Verify the 2-port sandbox profile via kernel self-test (2 allowed loopback ports, 1 denied port)
	runKernelSandboxTwoPortSelfTest(t)

	// 3. Matrix of regression and control test cases
	testCases := []struct {
		name                     string
		mcpServerName            string
		sentinelSchema           string
		expectRejection          bool
		expectedReason           app.ExecutionObservationReason
		expectedResolverCalls    int
		expectedProviderCalls    int
		expectedExitZero         bool
		expectedHTTPStatus       int
		expectedSchemaSubstrings []string
	}{
		{
			name:          "hyphen_server_name_clean_schema",
			mcpServerName: "sentinel-mcp",
			// Explicit sentinel fixture with hyphenated server name and clean schema.
			// Verified to succeed end-to-end under tool-call identifier grammar.
			sentinelSchema: `{
				"type": "object",
				"properties": {
					"sentinel_query": {"type": "string"}
				},
				"required": ["sentinel_query"]
			}`,
			expectRejection:          false,
			expectedReason:           "",
			expectedResolverCalls:    1,
			expectedProviderCalls:    1,
			expectedExitZero:         true,
			expectedHTTPStatus:       http.StatusOK,
			expectedSchemaSubstrings: []string{"sentinel_query"},
		},
		{
			name:          "hyphen_server_name_unsupported_schema_priority",
			mcpServerName: "sentinel-mcp",
			// Retained hyphen+$schema success control: validates both hyphenated tool name
			// and root $schema draft-2020-12 are accepted together end-to-end.
			sentinelSchema: `{
				"$schema": "https://json-schema.org/draft/2020-12/schema",
				"type": "object",
				"properties": {
					"sentinel_query": {"type": "string"}
				},
				"required": ["sentinel_query"]
			}`,
			expectRejection:          false,
			expectedReason:           "",
			expectedResolverCalls:    1,
			expectedProviderCalls:    1,
			expectedExitZero:         true,
			expectedHTTPStatus:       http.StatusOK,
			expectedSchemaSubstrings: []string{"sentinel_query", "$schema"},
		},
		{
			name:          "isolated_schema_keyword",
			mcpServerName: "sentinel_mcp",
			// Explicit sentinel fixture isolating "$schema" keyword at schema root.
			sentinelSchema: `{
				"$schema": "https://json-schema.org/draft/2020-12/schema",
				"type": "object",
				"properties": {
					"sentinel_query": {"type": "string"}
				},
				"required": ["sentinel_query"]
			}`,
			expectRejection:          false,
			expectedReason:           "",
			expectedResolverCalls:    1,
			expectedProviderCalls:    1,
			expectedExitZero:         true,
			expectedHTTPStatus:       http.StatusOK,
			expectedSchemaSubstrings: []string{"sentinel_query", "$schema"},
		},
		{
			name:          "isolated_min_length",
			mcpServerName: "sentinel_mcp",
			// Explicit sentinel fixture isolating "minLength" keyword in property schema.
			sentinelSchema: `{
				"type": "object",
				"properties": {
					"sentinel_query": {"type": "string", "minLength": 1}
				},
				"required": ["sentinel_query"]
			}`,
			expectRejection:          false,
			expectedReason:           "",
			expectedResolverCalls:    1,
			expectedProviderCalls:    1,
			expectedExitZero:         true,
			expectedHTTPStatus:       http.StatusOK,
			expectedSchemaSubstrings: []string{"sentinel_query", "minLength"},
		},
		{
			name:          "isolated_max_length",
			mcpServerName: "sentinel_mcp",
			// Explicit sentinel fixture isolating "maxLength" keyword in property schema.
			sentinelSchema: `{
				"type": "object",
				"properties": {
					"sentinel_query": {"type": "string", "maxLength": 400}
				},
				"required": ["sentinel_query"]
			}`,
			expectRejection:          false,
			expectedReason:           "",
			expectedResolverCalls:    1,
			expectedProviderCalls:    1,
			expectedExitZero:         true,
			expectedHTTPStatus:       http.StatusOK,
			expectedSchemaSubstrings: []string{"sentinel_query", "maxLength"},
		},
		{
			name:          "isolated_format",
			mcpServerName: "sentinel_mcp",
			// Explicit sentinel fixture isolating "format" keyword in property schema.
			sentinelSchema: `{
				"type": "object",
				"properties": {
					"sentinel_url": {"type": "string", "format": "uri"}
				},
				"required": ["sentinel_url"]
			}`,
			expectRejection:          false,
			expectedReason:           "",
			expectedResolverCalls:    1,
			expectedProviderCalls:    1,
			expectedExitZero:         true,
			expectedHTTPStatus:       http.StatusOK,
			expectedSchemaSubstrings: []string{"sentinel_url", "format", "uri"},
		},
		{
			name:          "combined_search_shape",
			mcpServerName: "sentinel_mcp",
			// Explicit sentinel fixture combining "$schema" + "minLength" + "maxLength".
			sentinelSchema: `{
				"$schema": "https://json-schema.org/draft/2020-12/schema",
				"type": "object",
				"properties": {
					"sentinel_query": {"type": "string", "minLength": 1, "maxLength": 400}
				},
				"required": ["sentinel_query"]
			}`,
			expectRejection:          false,
			expectedReason:           "",
			expectedResolverCalls:    1,
			expectedProviderCalls:    1,
			expectedExitZero:         true,
			expectedHTTPStatus:       http.StatusOK,
			expectedSchemaSubstrings: []string{"sentinel_query", "$schema", "minLength", "maxLength"},
		},
		{
			name:          "combined_fetch_shape",
			mcpServerName: "sentinel_mcp",
			// Explicit sentinel fixture combining "$schema" + "format".
			sentinelSchema: `{
				"$schema": "https://json-schema.org/draft/2020-12/schema",
				"type": "object",
				"properties": {
					"sentinel_url": {"type": "string", "format": "uri"}
				},
				"required": ["sentinel_url"]
			}`,
			expectRejection:          false,
			expectedReason:           "",
			expectedResolverCalls:    1,
			expectedProviderCalls:    1,
			expectedExitZero:         true,
			expectedHTTPStatus:       http.StatusOK,
			expectedSchemaSubstrings: []string{"sentinel_url", "$schema", "format", "uri"},
		},
		{
			name:          "baseline_control",
			mcpServerName: "sentinel_mcp",
			// Explicit sentinel control fixture containing none of the new keywords.
			sentinelSchema: `{
				"type": "object",
				"properties": {
					"sentinel_query": {"type": "string"}
				},
				"required": ["sentinel_query"]
			}`,
			expectRejection:          false,
			expectedReason:           "",
			expectedResolverCalls:    1,
			expectedProviderCalls:    1,
			expectedExitZero:         true,
			expectedHTTPStatus:       http.StatusOK,
			expectedSchemaSubstrings: []string{"sentinel_query"},
		},
		{
			name:          "unsupported_ref_control",
			mcpServerName: "sentinel_mcp",
			// Explicit sentinel control fixture containing unsupported $ref keyword at schema root.
			// Verifies gateway correctly rejects with tool_schema_unsupported observation.
			sentinelSchema: `{
				"$ref": "#/$defs/SomeType",
				"type": "object",
				"properties": {
					"sentinel_query": {"type": "string"}
				},
				"required": ["sentinel_query"]
			}`,
			expectRejection:          true,
			expectedReason:           app.ExecutionObservationReasonToolSchemaUnsupported,
			expectedResolverCalls:    0,
			expectedProviderCalls:    0,
			expectedExitZero:         false,
			expectedHTTPStatus:       http.StatusBadRequest,
			expectedSchemaSubstrings: nil,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// 1. Start hermetic fake MCP server with the isolated sentinel schema
			// Immediate cleanup registered inside helper
			mcpServer := startSentinelFakeMCPServer(t, tc.sentinelSchema)

			// 2. Start production w8ro gateway server with counting resolver and fake provider execution
			// Immediate cleanup registered inside helper
			chatExec := &continuationMCPAcceptingChatExecution{
				expectedToolName:         fmt.Sprintf("%s__sentinel_tool", tc.mcpServerName),
				expectedSchemaSubstrings: tc.expectedSchemaSubstrings,
			}
			hostResolver := &continuationMCPCountingHostResolver{}
			_, gwPort := setupContinuationMCPGatewayServer(t, correctGatewayKey, chatExec, hostResolver)

			// 3. Setup task-owned isolated profile (ephemeral temp dir with automatic cleanup)
			taskRoot, childEnv := setupIsolatedE2EProfile(t)
			childEnv = append(childEnv, "OPENCLAW_DEBUG_MODEL_TRANSPORT=1")

			toolFullName := fmt.Sprintf("%s__sentinel_tool", tc.mcpServerName)
			extraJSON := fmt.Sprintf(`"mcp": {"servers": {"%s": {"transport": "streamable-http", "url": "http://127.0.0.1:%d/mcp"}}}, "tools": {"allow": ["%s"]}`, tc.mcpServerName, mcpServer.port, toolFullName)
			generateContinuationConfigWithApply(
				t,
				taskRoot,
				fmt.Sprintf("http://127.0.0.1:%d/v1", gwPort),
				correctGatewayKey,
				"google-gemini/gemini-2.5-flash",
				"Gemini 2.5 Flash",
				extraJSON,
			)

			// 4. Run OpenClaw agent under Darwin Seatbelt sandbox (strictly loopback ports only)
			sandboxProf := buildDarwinSandboxProfileWithPorts(gwPort, mcpServer.port)
			ctxAgent, cancelAgent := context.WithTimeout(context.Background(), 25*time.Second)
			defer cancelAgent()

			sessionID := fmt.Sprintf("mcp-test-%s", tc.name)
			cmdAgent := exec.CommandContext(ctxAgent, "/usr/bin/sandbox-exec", "-p", sandboxProf, binPath,
				"agent", "--local", "--session-id", sessionID,
				"--model", "w8ro.com/google-gemini/gemini-2.5-flash",
				"--message", "SENTINEL prompt for MCP regression probe", "--json")
			cmdAgent.Env = childEnv
			stdoutAgent := newTestBoundedBuffer(256 << 10)
			defer func() { stdoutAgent.Dispose() }()
			stderrAgent := newTestBoundedBuffer(64 << 10)
			defer func() { stderrAgent.Dispose() }()
			cmdAgent.Stdout = stdoutAgent
			cmdAgent.Stderr = stderrAgent

			runErr := cmdAgent.Run()

			// Check for timeout/cancellation, buffer overflow, and process start failure
			if ctxAgent.Err() != nil {
				t.Fatalf("[%s] agent run timed out or cancelled: %v", tc.name, ctxAgent.Err())
			}
			if stdoutAgent.overflow || stderrAgent.overflow {
				t.Fatalf("[%s] agent run output exceeded buffer limit (stdout=%d, stderr=%d)", tc.name, stdoutAgent.Len(), stderrAgent.Len())
			}
			if cmdAgent.ProcessState == nil {
				t.Fatalf("[%s] agent process state is nil (process failed to start: %v)", tc.name, runErr)
			}
			exitCode := cmdAgent.ProcessState.ExitCode()

			t.Logf("[%s] OpenClaw exitCode=%d, runErr=%v", tc.name, exitCode, runErr)

			// 5. Verify fake MCP server counters and assert tools/call was never invoked
			mcpSnap := mcpServer.snapshot()
			t.Logf("[%s] Fake MCP init=%d, inited=%d, list=%d, call=%d", tc.name, mcpSnap.initCount, mcpSnap.initedCount, mcpSnap.listCount, mcpSnap.callCount)
			if mcpSnap.listCount < 1 || mcpSnap.initCount < 1 || mcpSnap.initedCount < 1 {
				t.Fatalf("[%s] fake MCP discovery handshake incomplete: %+v", tc.name, mcpSnap)
			}
			if mcpSnap.callCount != 0 {
				t.Fatalf("[%s] unexpected tools/call invocation on fake MCP server (callCount=%d)", tc.name, mcpSnap.callCount)
			}

			// 6. Verify Resolver and Provider call counts
			t.Logf("[%s] Resolver calls=%d, ChatExecution calls=%d", tc.name, hostResolver.callCount(), chatExec.callCount())
			if hostResolver.callCount() != tc.expectedResolverCalls {
				t.Fatalf("[%s] resolver callCount = %d, want %d", tc.name, hostResolver.callCount(), tc.expectedResolverCalls)
			}
			if chatExec.callCount() != tc.expectedProviderCalls {
				t.Fatalf("[%s] provider/chatExec callCount = %d, want %d", tc.name, chatExec.callCount(), tc.expectedProviderCalls)
			}

			// 7. Verify diagnostic transport markers: HTTP status and request count
			diagFacts := parseContinuationDiagnosticMarkers(stderrAgent.Bytes(), "google-gemini/gemini-2.5-flash")
			if diagFacts.mismatch {
				t.Fatalf("[%s] diagnostic marker mismatch in stderr (stderr_bytes=%d):\n%s", tc.name, stderrAgent.Len(), stderrAgent.String())
			}
			if diagFacts.requestCount != 1 {
				t.Fatalf("[%s] expected exactly 1 gateway request marker, got %d", tc.name, diagFacts.requestCount)
			}
			if len(diagFacts.responseStatuses) != 1 {
				t.Fatalf("[%s] expected exactly 1 response status, got %d", tc.name, len(diagFacts.responseStatuses))
			}
			if diagFacts.responseStatuses[0] != tc.expectedHTTPStatus {
				t.Fatalf("[%s] expected HTTP status %d from markers, got %d", tc.name, tc.expectedHTTPStatus, diagFacts.responseStatuses[0])
			}

			// 8. Verify OpenClaw process exit code
			if tc.expectedExitZero {
				if runErr != nil || exitCode != 0 {
					t.Fatalf("[%s] expected OpenClaw exit 0, got exitCode=%d, runErr=%v\nStderr:\n%s", tc.name, exitCode, runErr, stderrAgent.String())
				}
				if err := chatExec.checkError(); err != nil {
					t.Fatalf("[%s] chatExec request validation failed: %v", tc.name, err)
				}
			} else {
				if exitCode == 0 {
					t.Fatalf("[%s] expected OpenClaw failure (exit != 0), but exited with 0", tc.name)
				}
			}

			// 9. Query and verify gateway execution observations with deadline and bounded decode
			ctxObs, cancelObs := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancelObs()
			obsReq, err := http.NewRequestWithContext(ctxObs, http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/internal/v1/execution-observations", gwPort), nil)
			if err != nil {
				t.Fatalf("[%s] NewRequest for observations failed: %v", tc.name, err)
			}
			obsReq.Header.Set("Authorization", "Bearer "+correctGatewayKey)
			obsResp, err := http.DefaultClient.Do(obsReq)
			if err != nil {
				t.Fatalf("[%s] Do observations failed: %v", tc.name, err)
			}
			defer obsResp.Body.Close()
			if obsResp.StatusCode != http.StatusOK {
				t.Fatalf("[%s] observations status = %d, want 200", tc.name, obsResp.StatusCode)
			}
			limitedBody := io.LimitReader(obsResp.Body, 64<<10)
			var snapshot app.ExecutionObservationSnapshot
			if err := json.NewDecoder(limitedBody).Decode(&snapshot); err != nil {
				t.Fatalf("[%s] decode observations failed: %v", tc.name, err)
			}
			if err := snapshot.Validate(); err != nil {
				t.Fatalf("[%s] observations snapshot failed validation: %v", tc.name, err)
			}
			t.Logf("[%s] Observations snapshot count: %d, Counts: %+v", tc.name, len(snapshot.Counts), snapshot.Counts)

			if tc.expectRejection {
				var found bool
				for _, count := range snapshot.Counts {
					if count.Kind == app.ExecutionObservationGatewayPreExecution &&
						count.Stage == app.ExecutionObservationRequestDecode &&
						count.Fact == app.ExecutionObservationGatewayRejected &&
						count.Reason == tc.expectedReason &&
						count.Count >= 1 {
						found = true
						break
					}
				}
				if !found {
					t.Fatalf("[%s] expected observation with Kind=%s, Stage=%s, Fact=%s, Reason=%s; got %+v",
						tc.name,
						app.ExecutionObservationGatewayPreExecution,
						app.ExecutionObservationRequestDecode,
						app.ExecutionObservationGatewayRejected,
						tc.expectedReason,
						snapshot.Counts,
					)
				}
			} else {
				for _, count := range snapshot.Counts {
					if count.Reason == app.ExecutionObservationReasonToolSchemaUnsupported ||
						count.Reason == app.ExecutionObservationReasonToolNameSyntaxInvalid {
						t.Fatalf("[%s] unexpected rejection observation in test case: %+v", tc.name, count)
					}
				}
			}
		})
	}
}

const fullFlowToolCallID = "call0123456789abcdef0123456789abcdef"

type continuationMCPFullFlowChatExecution struct {
	mu                     sync.Mutex
	turnCount              int
	mode                   string // "chat" or "tool"
	toolCallID             string
	toolsCount             int
	hasMCPTool             bool
	hasDefaultTools        bool
	errCount               int
	errs                   []error
	turn1ToolCallSent      bool
	turn2AssistantMatched  bool
	turn2ToolResultMatched bool
	turn2ContentLen        int
}

func (e *continuationMCPFullFlowChatExecution) recordError(err error) {
	if err != nil {
		e.errCount++
		e.errs = append(e.errs, err)
	}
}

func (e *continuationMCPFullFlowChatExecution) reset(mode string, toolCallID string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.turnCount = 0
	e.mode = mode
	e.toolCallID = toolCallID
	e.toolsCount = 0
	e.hasMCPTool = false
	e.hasDefaultTools = false
	e.errCount = 0
	e.errs = nil
	e.turn1ToolCallSent = false
	e.turn2AssistantMatched = false
	e.turn2ToolResultMatched = false
	e.turn2ContentLen = 0
}

func (e *continuationMCPFullFlowChatExecution) Execute(
	_ context.Context,
	req app.ExecutionRequest,
	accountsList []accounts.Account,
	_ corerouter.VariantAccessor,
	consumer app.ExecutionEventConsumer,
) app.ExecutionFailure {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.turnCount++

	tools := req.Tools()
	e.toolsCount = len(tools)
	for _, tool := range tools {
		if tool.Name().String() == "sentinel-mcp__sentinel_tool" {
			e.hasMCPTool = true
		} else {
			e.hasDefaultTools = true
		}
		if err := tool.Schema().Validate(); err != nil {
			e.recordError(fmt.Errorf("tool %s schema invalid: %w", tool.Name().String(), err))
		}
	}

	if e.mode == "chat" {
		contentEv, err := app.NewExecutionContentEvent("SENTINEL normal chat response: ready.")
		if err != nil {
			e.recordError(err)
			f, _ := app.NewExecutionFailure(app.ExecutionFailureResponseStarted)
			return f
		}
		if err := consumer(contentEv); err != nil {
			e.recordError(fmt.Errorf("consumer(contentEv) error: %w", err))
			f, _ := app.NewExecutionFailure(app.ExecutionFailureResponseStarted)
			return f
		}
		finishEv, err := app.NewExecutionFinishEvent(app.ExecutionFinishStop)
		if err != nil {
			e.recordError(err)
			f, _ := app.NewExecutionFailure(app.ExecutionFailureResponseStarted)
			return f
		}
		if err := consumer(finishEv); err != nil {
			e.recordError(fmt.Errorf("consumer(finishEv) error: %w", err))
			f, _ := app.NewExecutionFailure(app.ExecutionFailureResponseStarted)
			return f
		}
		return app.NoExecutionFailure()
	}

	// mode == "tool"
	if e.turnCount == 1 {
		toolName, err := app.ParseToolName("sentinel-mcp__sentinel_tool")
		if err != nil {
			e.recordError(err)
			f, _ := app.NewExecutionFailure(app.ExecutionFailureResponseStarted)
			return f
		}
		toolArgs, err := app.NewToolArguments([]byte(`{"sentinel_query":"harmless_probe"}`))
		if err != nil {
			e.recordError(err)
			f, _ := app.NewExecutionFailure(app.ExecutionFailureResponseStarted)
			return f
		}
		callID := e.toolCallID
		if callID == "" {
			callID = fullFlowToolCallID
		}
		toolCall, err := app.NewToolCall(callID, toolName, toolArgs)
		if err != nil {
			e.recordError(err)
			f, _ := app.NewExecutionFailure(app.ExecutionFailureResponseStarted)
			return f
		}
		toolCallEv, err := app.NewExecutionToolCallEvent(toolCall)
		if err != nil {
			e.recordError(err)
			f, _ := app.NewExecutionFailure(app.ExecutionFailureResponseStarted)
			return f
		}
		if len(accountsList) > 0 {
			if sourcedEv, err := app.WithExecutionEventSourceAccount(toolCallEv, accountsList[0].ID); err == nil {
				toolCallEv = sourcedEv
			} else {
				e.recordError(err)
			}
		}
		if err := consumer(toolCallEv); err != nil {
			e.recordError(fmt.Errorf("consumer(toolCallEv) error: %w", err))
			f, _ := app.NewExecutionFailure(app.ExecutionFailureResponseStarted)
			return f
		}
		finishEv, err := app.NewExecutionFinishEvent(app.ExecutionFinishToolCalls)
		if err != nil {
			e.recordError(err)
			f, _ := app.NewExecutionFailure(app.ExecutionFailureResponseStarted)
			return f
		}
		if err := consumer(finishEv); err != nil {
			e.recordError(fmt.Errorf("consumer(finishEv) error: %w", err))
			f, _ := app.NewExecutionFailure(app.ExecutionFailureResponseStarted)
			return f
		}
		e.turn1ToolCallSent = true
		return app.NoExecutionFailure()
	}

	if e.turnCount == 2 {
		callID := e.toolCallID
		if callID == "" {
			callID = fullFlowToolCallID
		}
		for _, m := range req.Messages() {
			if m.Role() == app.ExecutionRoleAssistant {
				for _, c := range m.Content() {
					if c.Kind() == app.ExecutionContentToolCall {
						if tc, ok := c.ToolCall(); ok && tc.Name().String() == "sentinel-mcp__sentinel_tool" && tc.ID() == callID {
							e.turn2AssistantMatched = true
						}
					}
				}
			}
			if m.Role() == app.ExecutionRoleTool {
				for _, c := range m.Content() {
					if c.Kind() == app.ExecutionContentToolResult {
						if tr, ok := c.ToolResult(); ok && tr.CallID() == callID {
							if strings.Contains(tr.Content(), "SENTINEL fake MCP tool execution output") {
								e.turn2ToolResultMatched = true
								e.turn2ContentLen = len(tr.Content())
							}
						}
					}
				}
			}
		}
		if !e.turn2AssistantMatched {
			e.recordError(fmt.Errorf("turn 2 assistant tool call not matched"))
		}
		if !e.turn2ToolResultMatched {
			e.recordError(fmt.Errorf("turn 2 tool result not matched or content missing"))
		}
		contentEv, err := app.NewExecutionContentEvent("SENTINEL continuation response: fake MCP tool result received successfully.")
		if err != nil {
			e.recordError(err)
			f, _ := app.NewExecutionFailure(app.ExecutionFailureResponseStarted)
			return f
		}
		if err := consumer(contentEv); err != nil {
			e.recordError(fmt.Errorf("consumer(contentEv turn2) error: %w", err))
			f, _ := app.NewExecutionFailure(app.ExecutionFailureResponseStarted)
			return f
		}
		finishEv, err := app.NewExecutionFinishEvent(app.ExecutionFinishStop)
		if err != nil {
			e.recordError(err)
			f, _ := app.NewExecutionFailure(app.ExecutionFailureResponseStarted)
			return f
		}
		if err := consumer(finishEv); err != nil {
			e.recordError(fmt.Errorf("consumer(finishEv turn2) error: %w", err))
			f, _ := app.NewExecutionFailure(app.ExecutionFailureResponseStarted)
			return f
		}
		return app.NoExecutionFailure()
	}

	return app.NoExecutionFailure()
}

func (e *continuationMCPFullFlowChatExecution) ExecutionObservations() app.ExecutionObservationSnapshot {
	return app.ExecutionObservationSnapshot{
		SchemaVersion: app.ExecutionObservationSchemaVersion,
		Counts:        []app.ExecutionObservationCount{},
	}
}

func generateContinuationMCPModelsConfig(
	t *testing.T,
	taskRoot string,
	baseURL string,
	gatewayKey string,
	descriptors []ModelDescriptor,
	extraJSON string,
) string {
	t.Helper()
	cfgPath := filepath.Join(taskRoot, "openclaw.json")
	validator := acceptingValidator{}
	resolver := staticResolver{descriptors: descriptors}
	portInst, err := newPlatformPort(cfgPath, validator, resolver, baseURL)
	if err != nil {
		t.Fatalf("newPlatformPort failed: %v", err)
	}
	ctxApp, cancelApp := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelApp()

	insp, err := portInst.Inspect(ctxApp)
	if err != nil {
		t.Fatalf("Inspect failed: %v", err)
	}
	planned, err := portInst.Plan(insp, app.PlatformDesiredConnected)
	if err != nil {
		t.Fatalf("Plan failed: %v", err)
	}
	coord := newE2ECoordinator(t, gatewayKey)
	res, err := portInst.Apply(ctxApp, planned, coord)
	if err != nil {
		t.Fatalf("Apply failed: %v", err)
	}
	if res.Status != app.PlatformApplyChanged || res.EndpointVisibility != app.PlatformEndpointVisible {
		t.Fatalf("Apply unexpected result: %v", res)
	}

	if extraJSON != "" {
		raw, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatalf("read config for extraJSON failed: %v", err)
		}
		defer clear(raw)

		root, err := parseJSON5(raw)
		if err != nil {
			t.Fatalf("parse generated config JSON5 failed: %v", err)
		}
		withExtra, err := insertObjectMember(raw, root.object, []byte(extraJSON), "  ")
		if err != nil {
			t.Fatalf("insert extra member failed: %v", err)
		}
		if err := os.WriteFile(cfgPath, withExtra, 0o600); err != nil {
			t.Fatalf("write config with extraJSON failed: %v", err)
		}
	}
	return cfgPath
}

func TestOpenClawFullFlowDefaultInventoryAndMCPContinuation(t *testing.T) {
	binPath, err := resolveOpenClawBinary()
	if err != nil {
		t.Fatalf("acceptance invocation requires openclaw binary: %v", err)
	}

	// 1. Verify exact OpenClaw version under task-owned isolated profile
	_, verChildEnv := setupIsolatedE2EProfile(t)
	ctxVer, cancelVer := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelVer()
	versionProfile := buildDarwinSandboxProfileWithPorts() // deny all network outbound
	version, err := detectOpenClawVersion(ctxVer, versionProfile, binPath, verChildEnv)
	if err != nil {
		t.Fatalf("failed to detect openclaw version: %v", err)
	}
	if version != expectedOpenClawVersion {
		t.Fatalf("acceptance invocation requires exact %q, got: %q", expectedOpenClawVersion, version)
	}

	// 2. Verify the 2-port sandbox profile via kernel self-test
	runKernelSandboxTwoPortSelfTest(t)

	// 3. Start fake MCP server with standard schema and configured execution result
	mcpSchema := `{
		"$schema": "https://json-schema.org/draft/2020-12/schema",
		"type": "object",
		"properties": {
			"sentinel_query": {"type": "string", "minLength": 1, "maxLength": 100}
		},
		"required": ["sentinel_query"]
	}`
	mcpServer := startSentinelFakeMCPServer(t, mcpSchema)
	mcpServer.setExecuteResult("SENTINEL fake MCP tool execution output: success 42")

	// 4. Start production w8ro gateway server with counting resolver and full-flow chat execution
	chatExec := &continuationMCPFullFlowChatExecution{mode: "chat"}
	hostResolver := &continuationMCPCountingHostResolver{}
	_, gwPort := setupContinuationMCPGatewayServer(t, correctGatewayKey, chatExec, hostResolver)

	// 5. Setup task-owned isolated profile without tools.allow filter
	taskRoot, childEnv := setupIsolatedE2EProfile(t)
	childEnv = append(childEnv, "OPENCLAW_DEBUG_MODEL_TRANSPORT=1")

	// Notice: NO "tools": {"allow": ...} filter! Default inventory + fake MCP tool.
	threeModelDescriptors := []ModelDescriptor{
		{ID: "gemini-3.8-flash-medium", Name: "Gemini 3.8 Flash Medium"},
		{ID: "claude-sonnet-4-6", Name: "Claude Sonnet 4.6"},
		{ID: "gpt-oss-120b-medium", Name: "GPT-OSS 120B Medium"},
	}
	extraJSON := fmt.Sprintf(`"mcp": {"servers": {"sentinel-mcp": {"transport": "streamable-http", "url": "http://127.0.0.1:%d/mcp"}}}`, mcpServer.port)
	generateContinuationMCPModelsConfig(
		t,
		taskRoot,
		fmt.Sprintf("http://127.0.0.1:%d/v1", gwPort),
		correctGatewayKey,
		threeModelDescriptors,
		extraJSON,
	)

	sandboxProf := buildDarwinSandboxProfileWithPorts(gwPort, mcpServer.port)

	modelsToTest := []string{
		"gemini-3.8-flash-medium",
		"claude-sonnet-4-6",
		"gpt-oss-120b-medium",
	}

	for idx, modelID := range modelsToTest {
		// -------------------------------------------------------------------------
		// Turn 1: Normal chat succeeds with tools/call = 0
		// -------------------------------------------------------------------------
		t.Run("normal_chat_tools_call_zero_"+modelID, func(t *testing.T) {
			mcpServer.reset()
			chatExec.reset("chat", "")

			ctxNormal, cancelNormal := context.WithTimeout(context.Background(), 25*time.Second)
			defer cancelNormal()

			sessID := fmt.Sprintf("mcp-fullflow-chat-session-%s", modelID)
			cmdNormal := exec.CommandContext(ctxNormal, "/usr/bin/sandbox-exec", "-p", sandboxProf, binPath,
				"agent", "--local", "--session-id", sessID,
				"--model", "w8ro.com/"+modelID,
				"--message", "SENTINEL prompt for normal chat", "--json")
			cmdNormal.Env = childEnv
			stdoutNormal := newTestBoundedBuffer(256 << 10)
			defer func() { stdoutNormal.Dispose() }()
			stderrNormal := newTestBoundedBuffer(64 << 10)
			defer func() { stderrNormal.Dispose() }()
			cmdNormal.Stdout = stdoutNormal
			cmdNormal.Stderr = stderrNormal

			runErr := cmdNormal.Run()
			if ctxNormal.Err() != nil {
				t.Fatalf("[%s] normal chat agent timed out: %v", modelID, ctxNormal.Err())
			}
			if stdoutNormal.overflow || stderrNormal.overflow {
				t.Fatalf("[%s] normal chat buffer overflow", modelID)
			}
			if runErr != nil || cmdNormal.ProcessState.ExitCode() != 0 {
				t.Fatalf("[%s] normal chat agent failed: exit=%d, err=%v\nStderr:\n%s", modelID, cmdNormal.ProcessState.ExitCode(), runErr, stderrNormal.String())
			}

			// Verify fake MCP discovery happened, but tools/call was NEVER invoked (callCount == 0)
			mcpSnap := mcpServer.snapshot()
			if mcpSnap.callCount != 0 {
				t.Fatalf("[%s] expected fake MCP tools/call count = 0 during normal chat, got %d", modelID, mcpSnap.callCount)
			}
			if mcpSnap.listCount < 1 {
				t.Fatalf("[%s] expected fake MCP tools/list discovery >= 1, got %d", modelID, mcpSnap.listCount)
			}

			// Verify inventory in gateway execution
			chatExec.mu.Lock()
			toolsCount := chatExec.toolsCount
			hasMCP := chatExec.hasMCPTool
			hasDefault := chatExec.hasDefaultTools
			errCount := chatExec.errCount
			chatExec.mu.Unlock()

			if !hasMCP {
				t.Fatalf("[%s] expected fake MCP tool sentinel-mcp__sentinel_tool in request tools", modelID)
			}
			if !hasDefault {
				t.Fatalf("[%s] expected default built-in tools in request tools", modelID)
			}
			// OpenClaw reports default inventory + fake MCP tool without assuming exact count
			if toolsCount <= 1 {
				t.Fatalf("[%s] expected default inventory + MCP tool (toolsCount > 1), got %d", modelID, toolsCount)
			}
			if errCount > 0 {
				t.Fatalf("[%s] recorded tool schema validation errors: %d", modelID, errCount)
			}

			// Verify agent output JSON
			var agentOutput struct {
				Payloads []struct {
					Text string `json:"text"`
				} `json:"payloads"`
			}
			if err := json.NewDecoder(bytes.NewReader(stdoutNormal.Bytes())).Decode(&agentOutput); err != nil {
				t.Fatalf("[%s] decode agent output JSON failed: %v", modelID, err)
			}
			if len(agentOutput.Payloads) == 0 || !strings.Contains(agentOutput.Payloads[0].Text, "SENTINEL normal chat response") {
				t.Fatalf("[%s] unexpected agent output payloads: %+v", modelID, agentOutput.Payloads)
			}

			// Verify diagnostic markers: exactly 1 request, 200 OK
			diagFacts := parseContinuationDiagnosticMarkers(stderrNormal.Bytes(), modelID)
			if diagFacts.mismatch || diagFacts.requestCount != 1 || len(diagFacts.responseStatuses) != 1 || diagFacts.responseStatuses[0] != http.StatusOK {
				t.Fatalf("[%s] unexpected diagnostic markers: %+v", modelID, diagFacts)
			}

			// Verify no gateway key leaked
			if bytes.Contains(stdoutNormal.Bytes(), []byte(correctGatewayKey)) || bytes.Contains(stderrNormal.Bytes(), []byte(correctGatewayKey)) {
				t.Fatalf("[%s] gateway key leaked in normal chat output", modelID)
			}
		})

		// -------------------------------------------------------------------------
		// Turn 2: Deterministic fake provider triggers harmless sentinel MCP call,
		// fake MCP result is processed, and final text continuation finishes cleanly.
		// -------------------------------------------------------------------------
		t.Run("mcp_tool_call_and_continuation_"+modelID, func(t *testing.T) {
			mcpServer.reset()
			modelToolCallID := fmt.Sprintf("call%02d0123456789abcdef0123456789", idx)
			chatExec.reset("tool", modelToolCallID)

			ctxTool, cancelTool := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancelTool()

			sessID := fmt.Sprintf("mcp-fullflow-tool-session-%s", modelID)
			cmdTool := exec.CommandContext(ctxTool, "/usr/bin/sandbox-exec", "-p", sandboxProf, binPath,
				"agent", "--local", "--session-id", sessID,
				"--model", "w8ro.com/"+modelID,
				"--message", "SENTINEL trigger harmless MCP probe", "--json")
			cmdTool.Env = childEnv
			stdoutTool := newTestBoundedBuffer(256 << 10)
			defer func() { stdoutTool.Dispose() }()
			stderrTool := newTestBoundedBuffer(64 << 10)
			defer func() { stderrTool.Dispose() }()
			cmdTool.Stdout = stdoutTool
			cmdTool.Stderr = stderrTool

			runErr := cmdTool.Run()
			if ctxTool.Err() != nil {
				t.Fatalf("[%s] tool continuation agent timed out: %v", modelID, ctxTool.Err())
			}
			if stdoutTool.overflow || stderrTool.overflow {
				t.Fatalf("[%s] tool continuation buffer overflow", modelID)
			}
			if runErr != nil || cmdTool.ProcessState.ExitCode() != 0 {
				t.Fatalf("[%s] tool continuation agent failed: exit=%d, err=%v\nStderr:\n%s", modelID, cmdTool.ProcessState.ExitCode(), runErr, stderrTool.String())
			}

			// Verify fake MCP tools/call WAS invoked exactly once
			mcpSnap := mcpServer.snapshot()
			if mcpSnap.callCount != 1 {
				chatExec.mu.Lock()
				tc := chatExec.turnCount
				ce := chatExec.errs
				chatExec.mu.Unlock()
				t.Fatalf("[%s] expected fake MCP tools/call count = 1, got %d (chatExec turnCount=%d errs=%v)\nStdout:\n%s\nStderr:\n%s",
					modelID, mcpSnap.callCount, tc, ce, stdoutTool.String(), stderrTool.String())
			}

			// Verify continuation in chat execution
			chatExec.mu.Lock()
			turnCount := chatExec.turnCount
			callSent := chatExec.turn1ToolCallSent
			asstMatched := chatExec.turn2AssistantMatched
			toolMatched := chatExec.turn2ToolResultMatched
			errCount := chatExec.errCount
			errs := chatExec.errs
			chatExec.mu.Unlock()

			if turnCount != 2 {
				t.Fatalf("[%s] expected chatExec turnCount = 2, got %d", modelID, turnCount)
			}
			if !callSent {
				t.Fatalf("[%s] turn 1 tool call was not sent", modelID)
			}
			if !asstMatched {
				t.Fatalf("[%s] turn 2 assistant tool call was not matched", modelID)
			}
			if !toolMatched {
				t.Fatalf("[%s] turn 2 tool result was not matched with fake MCP result", modelID)
			}
			if errCount > 0 {
				t.Fatalf("[%s] chatExec recorded errors: %v", modelID, errs)
			}

			// Verify agent output JSON
			var agentOutput struct {
				Payloads []struct {
					Text string `json:"text"`
				} `json:"payloads"`
			}
			if err := json.NewDecoder(bytes.NewReader(stdoutTool.Bytes())).Decode(&agentOutput); err != nil {
				t.Fatalf("[%s] decode agent output JSON failed: %v", modelID, err)
			}
			if len(agentOutput.Payloads) == 0 || !strings.Contains(agentOutput.Payloads[0].Text, "SENTINEL continuation response") {
				t.Fatalf("[%s] unexpected agent output payloads: %+v", modelID, agentOutput.Payloads)
			}

			// Verify diagnostic markers: exactly 2 requests, both 200 OK
			diagFacts := parseContinuationDiagnosticMarkers(stderrTool.Bytes(), modelID)
			if diagFacts.mismatch || diagFacts.requestCount != 2 || len(diagFacts.responseStatuses) != 2 ||
				diagFacts.responseStatuses[0] != http.StatusOK || diagFacts.responseStatuses[1] != http.StatusOK {
				t.Fatalf("[%s] unexpected diagnostic markers: %+v", modelID, diagFacts)
			}

			// Verify no gateway key leaked
			if bytes.Contains(stdoutTool.Bytes(), []byte(correctGatewayKey)) || bytes.Contains(stderrTool.Bytes(), []byte(correctGatewayKey)) {
				t.Fatalf("[%s] gateway key leaked in tool continuation output", modelID)
			}
		})
	}
}

type actualWebToolsComparisonChatExecution struct {
	mu          sync.Mutex
	calls       int
	requests    map[string]app.ExecutionRequest
	toolNames   map[string][]string
	toolSchemas map[string]map[string][]byte
}

func newActualWebToolsComparisonChatExecution() *actualWebToolsComparisonChatExecution {
	return &actualWebToolsComparisonChatExecution{
		requests:    make(map[string]app.ExecutionRequest),
		toolNames:   make(map[string][]string),
		toolSchemas: make(map[string]map[string][]byte),
	}
}

func (e *actualWebToolsComparisonChatExecution) Execute(
	_ context.Context,
	req app.ExecutionRequest,
	_ []accounts.Account,
	_ corerouter.VariantAccessor,
	consumer app.ExecutionEventConsumer,
) app.ExecutionFailure {
	e.mu.Lock()
	e.calls++
	modelKey := req.Model().Variant().HostModelID().String()
	e.requests[modelKey] = req
	names := make([]string, 0, len(req.Tools()))
	schemas := make(map[string][]byte, len(req.Tools()))
	for _, t := range req.Tools() {
		n := t.Name().String()
		names = append(names, n)
		schemas[n] = bytes.Clone(t.Schema().JSON())
	}
	e.toolNames[modelKey] = names
	e.toolSchemas[modelKey] = schemas
	e.mu.Unlock()

	contentEv, err := app.NewExecutionContentEvent("SENTINEL fake comparison chat OK.")
	if err != nil {
		failure, _ := app.NewExecutionFailure(app.ExecutionFailureResponseStarted)
		return failure
	}
	if err := consumer(contentEv); err != nil {
		failure, _ := app.NewExecutionFailure(app.ExecutionFailureResponseStarted)
		return failure
	}
	finishEv, err := app.NewExecutionFinishEvent(app.ExecutionFinishStop)
	if err != nil {
		failure, _ := app.NewExecutionFailure(app.ExecutionFailureResponseStarted)
		return failure
	}
	if err := consumer(finishEv); err != nil {
		failure, _ := app.NewExecutionFailure(app.ExecutionFailureResponseStarted)
		return failure
	}
	return app.NoExecutionFailure()
}

func (e *actualWebToolsComparisonChatExecution) ExecutionObservations() app.ExecutionObservationSnapshot {
	return app.EmptyExecutionObservationSnapshot()
}

// TestOpenClawActualWebToolsDiscoveryDeclarationComparison validates declared web-tool discovery parity:
//
// Measurement Boundary:
//   - Measures post-gateway normalized schema equality at the w8ro.com chat execution interface
//     (ChatExecution.Execute), capturing the exact tool inventory and JSON schema forwarded by
//     OpenClaw's OpenAI Chat Completions client after MCP discovery and tool materialization.
//   - Deliberately does NOT introduce a raw network capture harness, preserving the hermetic
//     gateway contract.
//
// Provenance & Fixture Alignment:
//   - Structural projection of real tools/list schemas from discovery (mcp-declarations.json).
//   - Description/default/examples are omitted; this is NOT live chat capture.
//   - Compares tool names, default tool inventory preservation (matching pinned OpenClaw 2026.7.1-2
//     built-in inventory of 34 tools), exact two MCP tools uniqueness, and normalized schemas across
//     Gemini 3.8 medium, Claude Sonnet 4.6, and GPT-OSS medium generated via production Inspect->Plan->Apply configuration.
//   - In OpenClaw's MCP materialization, normalizeToolParameterSchema(tool.inputSchema) does not
//     accept model options, and the OpenAI Chat Completions pipeline uses convertTools -> projectOpenAITools.
//   - Fixture alignment with TestOutboundPersonalExecutionActualWebToolsDiscoveryTranslation is confirmed
//     via source code review against mcp-declarations.json rather than an automated cross-package assertion.
func TestOpenClawActualWebToolsDiscoveryDeclarationComparison(t *testing.T) {
	binPath, err := resolveOpenClawBinary()
	if err != nil {
		t.Fatalf("acceptance invocation requires openclaw binary: %v", err)
	}

	// 1. Verify exact OpenClaw version under task-owned isolated profile
	_, verChildEnv := setupIsolatedE2EProfile(t)
	ctxVer, cancelVer := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelVer()
	versionProfile := buildDarwinSandboxProfileWithPorts()
	version, err := detectOpenClawVersion(ctxVer, versionProfile, binPath, verChildEnv)
	if err != nil {
		t.Fatalf("failed to detect openclaw version: %v", err)
	}
	if version != expectedOpenClawVersion {
		t.Fatalf("acceptance invocation requires exact %q, got: %q", expectedOpenClawVersion, version)
	}

	// 2. Verify the 2-port sandbox profile via kernel self-test
	runKernelSandboxTwoPortSelfTest(t)

	// 3. Start fake MCP server with the two tools from discovery projection
	actualMCPTools := []map[string]any{
		{
			"name":        "web_search",
			"description": "SENTINEL discovery projection web_search",
			"inputSchema": map[string]any{
				"type":    "object",
				"$schema": "https://json-schema.org/draft/2020-12/schema",
				"properties": map[string]any{
					"query": map[string]any{
						"type":      "string",
						"minLength": 1,
						"maxLength": 500,
					},
					"categories": map[string]any{
						"type": "string",
					},
					"language": map[string]any{
						"type": "string",
					},
					"limit": map[string]any{
						"type":    "integer",
						"minimum": 1,
						"maximum": 10,
					},
				},
				"required": []any{"query"},
			},
		},
		{
			"name":        "scrape_url",
			"description": "SENTINEL discovery projection scrape_url",
			"inputSchema": map[string]any{
				"type":    "object",
				"$schema": "https://json-schema.org/draft/2020-12/schema",
				"properties": map[string]any{
					"url": map[string]any{
						"type":   "string",
						"format": "uri",
					},
					"onlyMainContent": map[string]any{
						"type": "boolean",
					},
					"maxChars": map[string]any{
						"type":    "integer",
						"minimum": 1000,
						"maximum": 100000,
					},
				},
				"required": []any{"url"},
			},
		},
	}
	mcpServer := startSentinelFakeMCPServer(t, "")
	mcpServer.setCustomTools(actualMCPTools)

	// 4. Start production w8ro gateway server with counting resolver and recording chat execution
	chatExec := newActualWebToolsComparisonChatExecution()
	hostResolver := &continuationMCPCountingHostResolver{}
	_, gwPort := setupContinuationMCPGatewayServer(t, correctGatewayKey, chatExec, hostResolver)

	// 5. Setup task-owned isolated profile without tools.allow filter, including web-tools server with toolFilter.include
	taskRoot, childEnv := setupIsolatedE2EProfile(t)
	childEnv = append(childEnv, "OPENCLAW_DEBUG_MODEL_TRANSPORT=1")

	threeModelDescriptors := []ModelDescriptor{
		{ID: "gemini-3.8-flash-medium", Name: "Gemini 3.8 Flash Medium"},
		{ID: "claude-sonnet-4-6", Name: "Claude Sonnet 4.6"},
		{ID: "gpt-oss-120b-medium", Name: "GPT-OSS 120B Medium"},
	}
	extraJSON := fmt.Sprintf(`"mcp": {"servers": {"web-tools": {"transport": "streamable-http", "url": "http://127.0.0.1:%d/mcp", "toolFilter": {"include": ["web_search", "scrape_url"]}}}}`, mcpServer.port)
	generateContinuationMCPModelsConfig(
		t,
		taskRoot,
		fmt.Sprintf("http://127.0.0.1:%d/v1", gwPort),
		correctGatewayKey,
		threeModelDescriptors,
		extraJSON,
	)

	sandboxProf := buildDarwinSandboxProfileWithPorts(gwPort, mcpServer.port)

	modelsToTest := []string{
		"gemini-3.8-flash-medium",
		"claude-sonnet-4-6",
		"gpt-oss-120b-medium",
	}

	for _, modelID := range modelsToTest {
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		defer cancel()

		sessID := fmt.Sprintf("mcp-webtools-compare-%s", modelID)
		cmd := exec.CommandContext(ctx, "/usr/bin/sandbox-exec", "-p", sandboxProf, binPath,
			"agent", "--local", "--session-id", sessID,
			"--model", "w8ro.com/"+modelID,
			"--message", "SENTINEL comparison prompt", "--json")
		cmd.Env = childEnv

		stdoutBuf := newTestBoundedBuffer(256 << 10)
		stderrBuf := newTestBoundedBuffer(64 << 10)
		defer stdoutBuf.Dispose()
		defer stderrBuf.Dispose()
		cmd.Stdout = stdoutBuf
		cmd.Stderr = stderrBuf

		runErr := cmd.Run()
		if ctx.Err() != nil {
			t.Fatalf("[%s] agent timed out: %v", modelID, ctx.Err())
		}
		if stdoutBuf.overflow || stderrBuf.overflow {
			t.Fatalf("[%s] buffer overflowed", modelID)
		}
		if runErr != nil || cmd.ProcessState.ExitCode() != 0 {
			t.Fatalf("[%s] agent run failed: %v (stderr: %s)", modelID, runErr, stderrBuf.String())
		}

		diagFacts := parseContinuationDiagnosticMarkers(stderrBuf.Bytes(), modelID)
		if diagFacts.mismatch || diagFacts.requestCount != 1 || len(diagFacts.responseStatuses) != 1 || diagFacts.responseStatuses[0] != http.StatusOK {
			t.Fatalf("[%s] unexpected diagnostic markers: %+v", modelID, diagFacts)
		}
	}

	// 6. Verify fake MCP discovery happened, but tools/call was NEVER invoked during initial chat turn
	mcpSnap := mcpServer.snapshot()
	if mcpSnap.callCount != 0 {
		t.Fatalf("expected fake MCP tools/call count = 0 during initial chat turn, got %d", mcpSnap.callCount)
	}
	if mcpSnap.listCount < 1 {
		t.Fatalf("expected fake MCP tools/list discovery count >= 1, got %d", mcpSnap.listCount)
	}

	// 7. Cross-model comparison of tool names and normalized schemas
	chatExec.mu.Lock()
	defer chatExec.mu.Unlock()

	if chatExec.calls != 3 {
		t.Fatalf("expected 3 chatExec calls, got %d", chatExec.calls)
	}

	geminiNames := chatExec.toolNames["gemini-3.8-flash-medium"]
	claudeNames := chatExec.toolNames["claude-sonnet-4-6"]
	gptNames := chatExec.toolNames["gpt-oss-120b-medium"]

	if !reflect.DeepEqual(geminiNames, claudeNames) {
		t.Fatalf("tool names mismatch Gemini vs Claude:\nGemini: %v\nClaude: %v", geminiNames, claudeNames)
	}
	if !reflect.DeepEqual(geminiNames, gptNames) {
		t.Fatalf("tool names mismatch Gemini vs GPT:\nGemini: %v\nGPT: %v", geminiNames, gptNames)
	}

	// Expected 34 built-in tools for pinned OpenClaw version (OpenClaw 2026.7.1-2)
	expectedBuiltinTools := []string{
		"agents_list",
		"apply_patch",
		"browser",
		"canvas",
		"create_goal",
		"cron",
		"dir_fetch",
		"dir_list",
		"edit",
		"exec",
		"file_fetch",
		"file_write",
		"gateway",
		"get_goal",
		"memory_get",
		"memory_search",
		"message",
		"node_inference",
		"nodes",
		"process",
		"read",
		"session_status",
		"sessions_history",
		"sessions_list",
		"sessions_send",
		"sessions_spawn",
		"sessions_yield",
		"skill_workshop",
		"subagents",
		"tts",
		"update_goal",
		"web_fetch",
		"web_search",
		"write",
	}
	expectedMCPTools := []string{
		"web-tools__web_search",
		"web-tools__scrape_url",
	}

	// Verify that each model receives the exact 34 pinned built-in tools + exact 2 MCP tools.
	// Any missing, extra, or duplicate tool name drops the test.
	for _, modelID := range modelsToTest {
		names, ok := chatExec.toolNames[modelID]
		if !ok {
			t.Fatalf("[%s] missing from recorded tool names", modelID)
		}

		// 1. Duplicate check across the full tool list
		nameCounts := make(map[string]int, len(names))
		for _, n := range names {
			nameCounts[n]++
			if nameCounts[n] > 1 {
				t.Fatalf("[%s] duplicate tool declaration detected: %q appears %d times", modelID, n, nameCounts[n])
			}
		}

		// 2. Separate into built-in tools and MCP tools
		var builtinActual []string
		var mcpActual []string
		for _, n := range names {
			if strings.HasPrefix(n, "web-tools__") {
				mcpActual = append(mcpActual, n)
			} else {
				builtinActual = append(builtinActual, n)
			}
		}

		// 3. Verify built-in tools against pinned version expected inventory
		if len(builtinActual) != len(expectedBuiltinTools) {
			t.Fatalf("[%s] built-in tools count mismatch: got %d, want %d (actual: %v)", modelID, len(builtinActual), len(expectedBuiltinTools), builtinActual)
		}
		for _, exp := range expectedBuiltinTools {
			if nameCounts[exp] != 1 {
				t.Fatalf("[%s] expected pinned built-in tool %q missing or not unique (count=%d)", modelID, exp, nameCounts[exp])
			}
		}
		for _, act := range builtinActual {
			found := false
			for _, exp := range expectedBuiltinTools {
				if act == exp {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("[%s] unexpected built-in tool %q present in inventory", modelID, act)
			}
		}

		// 4. Verify exact 2 MCP tools
		if len(mcpActual) != len(expectedMCPTools) {
			t.Fatalf("[%s] MCP tools count mismatch: got %d, want %d (actual: %v)", modelID, len(mcpActual), len(expectedMCPTools), mcpActual)
		}
		for _, exp := range expectedMCPTools {
			if nameCounts[exp] != 1 {
				t.Fatalf("[%s] expected MCP tool %q missing or not unique (count=%d)", modelID, exp, nameCounts[exp])
			}
		}
		for _, act := range mcpActual {
			found := false
			for _, exp := range expectedMCPTools {
				if act == exp {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("[%s] unexpected MCP tool %q present in inventory", modelID, act)
			}
		}

		// 5. Total count must be exactly 34 + 2 = 36
		if len(names) != len(expectedBuiltinTools)+len(expectedMCPTools) {
			t.Fatalf("[%s] total tools count = %d, want exact 36 (34 built-in + 2 MCP)", modelID, len(names))
		}
	}

	// Verify all tool schemas are byte-for-byte identical across all three models
	geminiSchemas := chatExec.toolSchemas["gemini-3.8-flash-medium"]
	claudeSchemas := chatExec.toolSchemas["claude-sonnet-4-6"]
	gptSchemas := chatExec.toolSchemas["gpt-oss-120b-medium"]

	for toolName, geminiRaw := range geminiSchemas {
		claudeRaw, okClaude := claudeSchemas[toolName]
		if !okClaude {
			t.Fatalf("Claude missing tool %q", toolName)
		}
		if !bytes.Equal(geminiRaw, claudeRaw) {
			t.Fatalf("tool schema mismatch for %q between Gemini and Claude:\nGemini: %s\nClaude: %s", toolName, geminiRaw, claudeRaw)
		}

		gptRaw, okGPT := gptSchemas[toolName]
		if !okGPT {
			t.Fatalf("GPT missing tool %q", toolName)
		}
		if !bytes.Equal(geminiRaw, gptRaw) {
			t.Fatalf("tool schema mismatch for %q between Gemini and GPT:\nGemini: %s\nGPT: %s", toolName, geminiRaw, gptRaw)
		}
	}

	// Compare normalized MCP schemas against the expected discovery source structure.
	// Note: Provider test fixtures in TestOutboundPersonalExecutionActualWebToolsDiscoveryTranslation
	// use this exact same discovery-derived schema structure.
	expectedSearchJSON, err := json.Marshal(actualMCPTools[0]["inputSchema"])
	if err != nil {
		t.Fatalf("marshal expectedSearchSchema: %v", err)
	}
	var expectedSearch map[string]any
	if err := json.Unmarshal(expectedSearchJSON, &expectedSearch); err != nil {
		t.Fatalf("unmarshal expectedSearch: %v", err)
	}

	expectedScrapeJSON, err := json.Marshal(actualMCPTools[1]["inputSchema"])
	if err != nil {
		t.Fatalf("marshal expectedScrapeSchema: %v", err)
	}
	var expectedScrape map[string]any
	if err := json.Unmarshal(expectedScrapeJSON, &expectedScrape); err != nil {
		t.Fatalf("unmarshal expectedScrape: %v", err)
	}

	var searchSchema map[string]any
	if err := json.Unmarshal(geminiSchemas["web-tools__web_search"], &searchSchema); err != nil {
		t.Fatalf("unmarshal web_search schema: %v", err)
	}
	if !reflect.DeepEqual(searchSchema, expectedSearch) {
		t.Fatalf("web_search normalized schema does not match discovery expected schema:\ngot:  %+v\nwant: %+v", searchSchema, expectedSearch)
	}

	var scrapeSchema map[string]any
	if err := json.Unmarshal(geminiSchemas["web-tools__scrape_url"], &scrapeSchema); err != nil {
		t.Fatalf("unmarshal scrape_url schema: %v", err)
	}
	if !reflect.DeepEqual(scrapeSchema, expectedScrape) {
		t.Fatalf("scrape_url normalized schema does not match discovery expected schema:\ngot:  %+v\nwant: %+v", scrapeSchema, expectedScrape)
	}

	// Detailed field assertions on observed web_search schema:
	// OpenClaw preserves schema constraints (root $schema, minLength, maxLength, minimum, maximum)
	// identically across all three models on the wire to w8ro.com.
	if searchSchema["$schema"] != "https://json-schema.org/draft/2020-12/schema" {
		t.Errorf("web_search schema $schema = %v, want draft/2020-12", searchSchema["$schema"])
	}
	searchProps := searchSchema["properties"].(map[string]any)
	queryProp := searchProps["query"].(map[string]any)
	if queryProp["type"] != "string" {
		t.Errorf("web_search query type = %v, want string", queryProp["type"])
	}
	if minLen, ok := queryProp["minLength"].(float64); !ok || minLen != 1 {
		t.Errorf("web_search query minLength = %v, want 1", queryProp["minLength"])
	}
	if maxLen, ok := queryProp["maxLength"].(float64); !ok || maxLen != 500 {
		t.Errorf("web_search query maxLength = %v, want 500", queryProp["maxLength"])
	}
	limitProp := searchProps["limit"].(map[string]any)
	if limitProp["type"] != "integer" {
		t.Errorf("web_search limit type = %v, want integer", limitProp["type"])
	}
	if minVal, ok := limitProp["minimum"].(float64); !ok || minVal != 1 {
		t.Errorf("web_search limit minimum = %v, want 1", limitProp["minimum"])
	}
	if maxVal, ok := limitProp["maximum"].(float64); !ok || maxVal != 10 {
		t.Errorf("web_search limit maximum = %v, want 10", limitProp["maximum"])
	}
	searchReq := searchSchema["required"].([]any)
	if len(searchReq) != 1 || searchReq[0] != "query" {
		t.Errorf("web_search required = %v, want ['query']", searchReq)
	}

	// Detailed field assertions on observed scrape_url schema:
	// OpenClaw preserves schema constraints (root $schema, format: uri, minimum, maximum)
	// identically across all three models on the wire to w8ro.com.
	if scrapeSchema["$schema"] != "https://json-schema.org/draft/2020-12/schema" {
		t.Errorf("scrape_url schema $schema = %v, want draft/2020-12", scrapeSchema["$schema"])
	}
	scrapeProps := scrapeSchema["properties"].(map[string]any)
	urlProp := scrapeProps["url"].(map[string]any)
	if urlProp["type"] != "string" {
		t.Errorf("scrape_url url type = %v, want string", urlProp["type"])
	}
	if urlProp["format"] != "uri" {
		t.Errorf("scrape_url url format = %v, want uri", urlProp["format"])
	}
	maxCharsProp := scrapeProps["maxChars"].(map[string]any)
	if maxCharsProp["type"] != "integer" {
		t.Errorf("scrape_url maxChars type = %v, want integer", maxCharsProp["type"])
	}
	if minVal, ok := maxCharsProp["minimum"].(float64); !ok || minVal != 1000 {
		t.Errorf("scrape_url maxChars minimum = %v, want 1000", maxCharsProp["minimum"])
	}
	if maxVal, ok := maxCharsProp["maximum"].(float64); !ok || maxVal != 100000 {
		t.Errorf("scrape_url maxChars maximum = %v, want 100000", maxCharsProp["maximum"])
	}
	scrapeReq := scrapeSchema["required"].([]any)
	if len(scrapeReq) != 1 || scrapeReq[0] != "url" {
		t.Errorf("scrape_url required = %v, want ['url']", scrapeReq)
	}
}
