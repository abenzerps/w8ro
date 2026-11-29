//go:build openclaw_e2e

package openclaw

import (
	"bufio"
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
	"regexp"
	"strconv"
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

type continuationShapeOnlyFacts struct {
	mu                       sync.Mutex
	requestCount             int
	toolsCount               int
	toolName                 string
	toolType                 string
	parametersType           string
	toolChoicePresent        bool
	toolChoiceIsStringAuto   bool
	parallelToolCallsPresent bool
	storePresent             bool
	developerRolePresent     bool
	strictModePresent        bool
	stream                   bool
}

func TestOpenClawToolContinuation(t *testing.T) {
	binPath, err := resolveOpenClawBinary()
	if err != nil {
		t.Fatalf("acceptance invocation requires openclaw binary")
	}

	// 1. Top-level version verification under sandbox with its own task-owned isolated profile/config/state
	verProf := buildDarwinSandboxProfile(0)
	_, verChildEnv := setupIsolatedE2EProfile(t)
	ctxVer, cancelVer := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelVer()
	ver, err := detectOpenClawVersion(ctxVer, verProf, binPath, verChildEnv)
	if err != nil {
		t.Fatalf("version detection failed")
	}
	if ver != expectedOpenClawVersion {
		t.Fatalf("acceptance invocation requires exact %q, got: %q", expectedOpenClawVersion, ver)
	}

	// 2. Kernel sandbox self-test on task-owned listeners
	runKernelSandboxSelfTest(t)

	// -------------------------------------------------------------
	// Subtest 1: Shape-only Capture Oracle (No raw body stored/reported)
	// -------------------------------------------------------------
	t.Run("shape_only_capture_oracle", func(t *testing.T) {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("failed to listen on loopback")
		}
		port := listener.Addr().(*net.TCPAddr).Port

		facts := &continuationShapeOnlyFacts{}

		mux := http.NewServeMux()
		mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
			r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
			var rawBody struct {
				Stream            bool            `json:"stream"`
				Store             json.RawMessage `json:"store"`
				ToolChoice        json.RawMessage `json:"tool_choice"`
				ParallelToolCalls json.RawMessage `json:"parallel_tool_calls"`
				Tools             []struct {
					Type     string `json:"type"`
					Function struct {
						Name       string          `json:"name"`
						Strict     json.RawMessage `json:"strict"`
						Parameters struct {
							Type string `json:"type"`
						} `json:"parameters"`
					} `json:"function"`
				} `json:"tools"`
				Messages []struct {
					Role string `json:"role"`
				} `json:"messages"`
			}
			var trailing json.RawMessage
			defer func() {
				clear(rawBody.Store)
				clear(rawBody.ToolChoice)
				clear(rawBody.ParallelToolCalls)
				for _, t := range rawBody.Tools {
					clear(t.Function.Strict)
				}
				clear(trailing)
			}()

			dec := json.NewDecoder(r.Body)
			if err := dec.Decode(&rawBody); err != nil {
				http.Error(w, `{"error":"invalid_json"}`, http.StatusBadRequest)
				return
			}
			if err := dec.Decode(&trailing); err != io.EOF {
				http.Error(w, `{"error":"trailing_data"}`, http.StatusBadRequest)
				return
			}

			facts.mu.Lock()
			facts.requestCount++
			facts.stream = rawBody.Stream
			facts.storePresent = len(rawBody.Store) > 0
			facts.toolChoicePresent = len(rawBody.ToolChoice) > 0
			if facts.toolChoicePresent {
				var tcStr string
				if err := json.Unmarshal(rawBody.ToolChoice, &tcStr); err == nil && tcStr == "auto" {
					facts.toolChoiceIsStringAuto = true
				}
			}
			facts.parallelToolCallsPresent = len(rawBody.ParallelToolCalls) > 0
			facts.toolsCount = len(rawBody.Tools)
			if len(rawBody.Tools) > 0 {
				facts.toolName = rawBody.Tools[0].Function.Name
				facts.toolType = rawBody.Tools[0].Type
				facts.parametersType = rawBody.Tools[0].Function.Parameters.Type
				if len(rawBody.Tools[0].Function.Strict) > 0 {
					facts.strictModePresent = true
				}
			}
			for _, m := range rawBody.Messages {
				if m.Role == "developer" {
					facts.developerRolePresent = true
				}
			}
			facts.mu.Unlock()

			// Emitting terminal response to complete agent process cleanly
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-cache")
			w.WriteHeader(http.StatusOK)
			flusher, _ := w.(http.Flusher)
			chunk := `{"id":"c1","choices":[{"delta":{"content":"Oracle verified"},"finish_reason":"stop"}]}`
			_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", chunk)
			if flusher != nil {
				flusher.Flush()
			}
		})

		server := &http.Server{Handler: mux}
		serveErrCh := make(chan error, 1)
		go func() {
			err := server.Serve(listener)
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				serveErrCh <- err
				return
			}
			serveErrCh <- nil
		}()
		defer func() {
			ctxShutdown, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = server.Shutdown(ctxShutdown)
			_ = listener.Close()
			select {
			case err := <-serveErrCh:
				if err != nil {
					t.Errorf("oracle server serve returned unexpected error")
				}
			case <-time.After(2 * time.Second):
				t.Errorf("oracle server goroutine join timed out")
			}
		}()

		sandboxProf := buildDarwinSandboxProfile(port)
		taskRoot, childEnv := setupIsolatedE2EProfile(t)

		generateContinuationConfigWithApply(
			t,
			taskRoot,
			fmt.Sprintf("http://127.0.0.1:%d/v1", port),
			correctGatewayKey,
			"google-gemini/gemini-2.5-flash",
			"Gemini 2.5 Flash",
			`"tools": {"allow": ["session_status"]}`,
		)

		ctxAgent, cancelAgent := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancelAgent()

		cmdAgent := exec.CommandContext(ctxAgent, "/usr/bin/sandbox-exec", "-p", sandboxProf, binPath,
			"agent", "--local", "--session-id", "tool-continuation-oracle-sess",
			"--model", "w8ro.com/google-gemini/gemini-2.5-flash",
			"--message", "Check session status using session_status", "--json")
		cmdAgent.Env = childEnv
		stdoutAgent := newTestBoundedBuffer(256 << 10)
		defer func() { stdoutAgent.Dispose() }()
		stderrAgent := newTestBoundedBuffer(64 << 10)
		defer func() { stderrAgent.Dispose() }()
		cmdAgent.Stdout = stdoutAgent
		cmdAgent.Stderr = stderrAgent

		if err := cmdAgent.Run(); err != nil {
			t.Fatalf("agent run failed (exit_code=%d, stdout_bytes=%d, stderr_bytes=%d)",
				cmdAgent.ProcessState.ExitCode(), stdoutAgent.Len(), stderrAgent.Len())
		}

		facts.mu.Lock()
		defer facts.mu.Unlock()

		if facts.requestCount != 1 {
			t.Fatalf("oracle requestCount = %d, want exact 1", facts.requestCount)
		}
		if facts.toolsCount != 1 {
			t.Fatalf("oracle toolsCount = %d, want 1", facts.toolsCount)
		}
		if facts.toolName != "session_status" {
			t.Fatalf("oracle toolName = %q, want session_status", facts.toolName)
		}
		if facts.toolType != "function" {
			t.Fatalf("oracle toolType = %q, want function", facts.toolType)
		}
		if facts.parametersType != "object" {
			t.Fatalf("oracle parametersType = %q, want object", facts.parametersType)
		}
		// Exact typed proof that OpenClaw sends tool_choice: "auto"
		if !facts.toolChoicePresent || !facts.toolChoiceIsStringAuto {
			t.Fatalf("oracle expected toolChoicePresent=true and toolChoiceIsStringAuto=true (got present=%v, auto=%v)",
				facts.toolChoicePresent, facts.toolChoiceIsStringAuto)
		}
		if facts.parallelToolCallsPresent {
			t.Fatalf("oracle parallelToolCallsPresent = true, want false")
		}
		if facts.storePresent || facts.developerRolePresent || facts.strictModePresent {
			t.Fatalf("oracle forbidden fields: store=%v, devRole=%v, strict=%v",
				facts.storePresent, facts.developerRolePresent, facts.strictModePresent)
		}
		if !facts.stream {
			t.Fatalf("oracle stream = false, want true")
		}
	})

	t.Run("diagnose_unset_policy_tools", func(t *testing.T) {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("failed to listen on loopback")
		}
		port := listener.Addr().(*net.TCPAddr).Port

		type continuationDiagnosedToolFact struct {
			name                string
			toolType            string
			validName           bool
			isUnsupportedSchema bool
			validDecl           bool
		}
		type continuationExtractedProvenanceFact struct {
			sourcePin     string
			sourceTool    string
			safeFieldPath string
			field         string
			acceptedType  string
			integerValued bool
		}

		var diagnosedFacts []continuationDiagnosedToolFact
		var capturedNodesFacts []continuationExtractedProvenanceFact
		var captureMu sync.Mutex

		mux := http.NewServeMux()
		mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
			r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
			type incomingToolItem struct {
				Type     string `json:"type"`
				Function struct {
					Name        string          `json:"name"`
					Description string          `json:"description"`
					Parameters  json.RawMessage `json:"parameters"`
				} `json:"function"`
			}
			var rawBody struct {
				Tools []incomingToolItem `json:"tools"`
			}
			var trailing json.RawMessage
			defer func() {
				for _, item := range rawBody.Tools {
					clear(item.Function.Parameters)
				}
				clear(trailing)
			}()

			dec := json.NewDecoder(r.Body)
			if err := dec.Decode(&rawBody); err != nil {
				http.Error(w, `{"error":"invalid_json"}`, http.StatusBadRequest)
				return
			}
			if err := dec.Decode(&trailing); err != io.EOF {
				http.Error(w, `{"error":"trailing_data"}`, http.StatusBadRequest)
				return
			}

			// Extract typed facts immediately and zero raw parameters buffers
			localFacts := make([]continuationDiagnosedToolFact, 0, len(rawBody.Tools))
			var extractedNodesFacts []continuationExtractedProvenanceFact
			for _, item := range rawBody.Tools {
				paramBytes := item.Function.Parameters

				fact := continuationDiagnosedToolFact{
					name:     item.Function.Name,
					toolType: item.Type,
				}
				name, nameErr := app.ParseToolName(item.Function.Name)
				if nameErr == nil {
					fact.validName = true
				}
				schema, schemaErr := app.NewToolSchema(paramBytes)
				if app.IsUnsupportedToolSchema(schemaErr) {
					fact.isUnsupportedSchema = true
				}
				if nameErr == nil && schemaErr == nil {
					if _, declErr := app.NewToolDeclaration(name, item.Function.Description, schema); declErr == nil {
						fact.validDecl = true
					}
				}

				if item.Function.Name == "nodes" {
					var rawToolSchema map[string]any
					decTool := json.NewDecoder(bytes.NewReader(paramBytes))
					decTool.UseNumber()
					if err := decTool.Decode(&rawToolSchema); err == nil {
						if props, ok := rawToolSchema["properties"].(map[string]any); ok {
							for propName, propSchema := range props {
								if propMap, ok := propSchema.(map[string]any); ok {
									pType, _ := propMap["type"].(string)
									if minVal, ok := propMap["minimum"].(json.Number); ok {
										if _, err := minVal.Int64(); err == nil {
											extractedNodesFacts = append(extractedNodesFacts, continuationExtractedProvenanceFact{
												sourcePin:     ver,
												sourceTool:    "nodes",
												safeFieldPath: fmt.Sprintf("nodes.properties.%s", propName),
												field:         "minimum",
												acceptedType:  pType,
												integerValued: true,
											})
										}
									}
									if maxVal, ok := propMap["maximum"].(json.Number); ok {
										if _, err := maxVal.Int64(); err == nil {
											extractedNodesFacts = append(extractedNodesFacts, continuationExtractedProvenanceFact{
												sourcePin:     ver,
												sourceTool:    "nodes",
												safeFieldPath: fmt.Sprintf("nodes.properties.%s", propName),
												field:         "maximum",
												acceptedType:  pType,
												integerValued: true,
											})
										}
									}
									if excMinVal, ok := propMap["exclusiveMinimum"].(json.Number); ok {
										if _, err := excMinVal.Int64(); err == nil {
											extractedNodesFacts = append(extractedNodesFacts, continuationExtractedProvenanceFact{
												sourcePin:     ver,
												sourceTool:    "nodes",
												safeFieldPath: fmt.Sprintf("nodes.properties.%s", propName),
												field:         "exclusiveMinimum",
												acceptedType:  pType,
												integerValued: true,
											})
										}
									}
								}
							}
						}
					}
				}

				clear(paramBytes)
				localFacts = append(localFacts, fact)
			}

			captureMu.Lock()
			diagnosedFacts = localFacts
			capturedNodesFacts = extractedNodesFacts
			captureMu.Unlock()

			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			chunk := `{"id":"c1","choices":[{"delta":{"content":"Oracle verified"},"finish_reason":"stop"}]}`
			_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", chunk)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
		})

		server := &http.Server{Handler: mux}
		serveErrCh := make(chan error, 1)
		go func() {
			err := server.Serve(listener)
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				serveErrCh <- err
				return
			}
			serveErrCh <- nil
		}()
		defer func() {
			ctxShutdown, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = server.Shutdown(ctxShutdown)
			_ = listener.Close()
			select {
			case err := <-serveErrCh:
				if err != nil {
					t.Errorf("diagnostic server serve returned unexpected error")
				}
			case <-time.After(2 * time.Second):
				t.Errorf("diagnostic server goroutine join timed out")
			}
		}()

		sandboxProf := buildDarwinSandboxProfile(port)
		taskRoot, childEnv := setupIsolatedE2EProfile(t)

		generateContinuationConfigWithApply(
			t,
			taskRoot,
			fmt.Sprintf("http://127.0.0.1:%d/v1", port),
			correctGatewayKey,
			"google-gemini/gemini-2.5-flash",
			"Gemini 2.5 Flash",
			"", // unset policy
		)

		ctxAgent, cancelAgent := context.WithTimeout(context.Background(), 25*time.Second)
		defer cancelAgent()

		cmdAgent := exec.CommandContext(ctxAgent, "/usr/bin/sandbox-exec", "-p", sandboxProf, binPath,
			"agent", "--local", "--session-id", "tool-continuation-diag-sess",
			"--model", "w8ro.com/google-gemini/gemini-2.5-flash",
			"--message", "hello", "--json")
		cmdAgent.Env = childEnv
		stdoutAgent := newTestBoundedBuffer(256 << 10)
		defer func() { stdoutAgent.Dispose() }()
		stderrAgent := newTestBoundedBuffer(64 << 10)
		defer func() { stderrAgent.Dispose() }()
		cmdAgent.Stdout = stdoutAgent
		cmdAgent.Stderr = stderrAgent

		_ = cmdAgent.Run()

		captureMu.Lock()
		defer captureMu.Unlock()

		if len(diagnosedFacts) != 34 {
			t.Fatalf("expected 34 unset policy tools, got %d", len(diagnosedFacts))
		}

		foundNodesTool := false
		for i, fact := range diagnosedFacts {
			if !fact.validName || fact.isUnsupportedSchema || !fact.validDecl {
				t.Fatalf("tool [%d] (name=%q) unexpected invalid declaration/schema fact: validName=%v isUnsupportedSchema=%v validDecl=%v",
					i, fact.name, fact.validName, fact.isUnsupportedSchema, fact.validDecl)
			}
			if fact.name == "nodes" {
				foundNodesTool = true
			}
		}
		if !foundNodesTool {
			t.Fatalf("expected to find 'nodes' tool in unset policy inventory")
		}

		// Exact machine-enforced verification of extracted live OpenClaw request provenance facts:
		expectedProvenanceFacts := []continuationExtractedProvenanceFact{
			{
				sourcePin:     ver,
				sourceTool:    "nodes",
				safeFieldPath: "nodes.properties.fps",
				field:         "exclusiveMinimum",
				acceptedType:  "number",
				integerValued: true,
			},
		}

		if len(capturedNodesFacts) != len(expectedProvenanceFacts) {
			t.Fatalf("expected %d extracted nodes provenance facts, got %d: %+v",
				len(expectedProvenanceFacts), len(capturedNodesFacts), capturedNodesFacts)
		}
		for i, exp := range expectedProvenanceFacts {
			act := capturedNodesFacts[i]
			if act != exp {
				t.Fatalf("extracted provenance fact [%d] mismatch:\n  got:  %+v\n  want: %+v", i, act, exp)
			}
		}
	})

	// -------------------------------------------------------------
	// Leg 1: Minimal session_status Exact Two-Turn Continuation
	// -------------------------------------------------------------
	t.Run("leg1_minimal_session_status_continuation", func(t *testing.T) {
		toolCallRegex := regexp.MustCompile(`^call[0-9a-f]{32}$`)
		if !toolCallRegex.MatchString(continuationToolCallID) || len(continuationToolCallID) != 36 {
			t.Fatalf("continuationToolCallID %q does not match exact ^call[0-9a-f]{32}$ 36-byte contract", continuationToolCallID)
		}

		chatExec := &continuationChatExecution{mode: "continuation"}
		gwServer, boundPort := setupContinuationGatewayServer(t, correctGatewayKey, chatExec)
		defer func() {
			ctxShutdown, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if err := gwServer.Shutdown(ctxShutdown); err != nil {
				t.Errorf("gwServer shutdown error")
			}
		}()

		sandboxProf := buildDarwinSandboxProfile(boundPort)
		taskRoot, childEnv := setupIsolatedE2EProfile(t)
		childEnv = append(childEnv, "OPENCLAW_DEBUG_MODEL_TRANSPORT=1", "OPENCLAW_DEBUG_SSE=events")

		generateContinuationConfigWithApply(
			t,
			taskRoot,
			fmt.Sprintf("http://127.0.0.1:%d/v1", boundPort),
			correctGatewayKey,
			"google-gemini/gemini-2.5-flash",
			"Gemini 2.5 Flash",
			`"tools": {"allow": ["session_status"]}`,
		)

		ctxAgent, cancelAgent := context.WithTimeout(context.Background(), 25*time.Second)
		defer cancelAgent()

		cmdAgent := exec.CommandContext(ctxAgent, "/usr/bin/sandbox-exec", "-p", sandboxProf, binPath,
			"agent", "--local", "--session-id", "tool-continuation-leg1-sess",
			"--model", "w8ro.com/google-gemini/gemini-2.5-flash",
			"--message", "Check session status using session_status", "--json")
		cmdAgent.Env = childEnv
		stdoutAgent := newTestBoundedBuffer(256 << 10)
		defer func() { stdoutAgent.Dispose() }()
		stderrAgent := newTestBoundedBuffer(64 << 10)
		defer func() { stderrAgent.Dispose() }()
		cmdAgent.Stdout = stdoutAgent
		cmdAgent.Stderr = stderrAgent

		runErr := cmdAgent.Run()
		if ctxAgent.Err() != nil {
			t.Fatalf("agent run timed out")
		}
		if stdoutAgent.overflow || stderrAgent.overflow {
			t.Fatalf("agent run output exceeded buffer limit")
		}

		if runErr != nil {
			t.Fatalf("agent run unexpectedly failed (exit_code=%d, stderr_bytes=%d)",
				cmdAgent.ProcessState.ExitCode(), stderrAgent.Len())
		}
		if cmdAgent.ProcessState.ExitCode() != 0 {
			t.Fatalf("OpenClaw process exit code = %d, want exact 0", cmdAgent.ProcessState.ExitCode())
		}

		var agentOutput struct {
			Payloads []struct {
				Text string `json:"text"`
			} `json:"payloads"`
		}
		dec := json.NewDecoder(bytes.NewReader(stdoutAgent.Bytes()))
		if err := dec.Decode(&agentOutput); err != nil {
			t.Fatalf("failed to decode agent JSON stdout (stdout_bytes=%d)", stdoutAgent.Len())
		}
		var trailing json.RawMessage
		if err := dec.Decode(&trailing); err != io.EOF {
			t.Fatalf("unexpected trailing data after agent JSON stdout (stdout_bytes=%d)", stdoutAgent.Len())
		}
		if len(agentOutput.Payloads) == 0 {
			t.Fatalf("agent output empty payloads (stdout_bytes=%d)", stdoutAgent.Len())
		}
		for i, p := range agentOutput.Payloads {
			if strings.TrimSpace(p.Text) == "" {
				t.Fatalf("agent payload %d has blank text (stdout_bytes=%d)", i, stdoutAgent.Len())
			}
		}

		facts := parseContinuationDiagnosticMarkers(stderrAgent.Bytes(), "google-gemini/gemini-2.5-flash")
		if facts.mismatch || facts.errorMarkerPresent || facts.requestCount != 2 || len(facts.responseStatuses) != 2 ||
			facts.responseStatuses[0] != 200 || facts.responseStatuses[1] != 200 {
			t.Fatalf("stderr marker mismatch (mismatch=%v, starts=%d, statuses=%v, error_marker=%v, stderr_bytes=%d)",
				facts.mismatch, facts.requestCount, facts.responseStatuses, facts.errorMarkerPresent, stderrAgent.Len())
		}

		chatExec.mu.Lock()
		defer chatExec.mu.Unlock()

		if chatExec.turnCount != 2 {
			t.Fatalf("chatExec turnCount = %d, want exact 2", chatExec.turnCount)
		}
		if chatExec.errCount > 0 {
			t.Fatalf("chatExec recorded unexpected errors (err_count=%d)", chatExec.errCount)
		}
		if !chatExec.turn1SchemaValid {
			t.Fatalf("turn 1 tool schema was invalid")
		}
		if !chatExec.turn2MatchedAssistantCall || chatExec.turn2AssistantToolCallID != continuationToolCallID {
			t.Fatalf("turn 2 assistant tool call was not matched byte-exact: got %q, want exact %q",
				chatExec.turn2AssistantToolCallID, continuationToolCallID)
		}
		if chatExec.turn2Role != "tool" || !chatExec.turn2CallIDMatched || chatExec.turn2ToolResultCallID != continuationToolCallID || !chatExec.turn2CallNameMatched || chatExec.turn2ContentLen == 0 {
			t.Fatalf("turn 2 invalid tool result (role=%q, callID=%q, wantID=%q, name_matched=%v, content_len=%d)",
				chatExec.turn2Role, chatExec.turn2ToolResultCallID, continuationToolCallID, chatExec.turn2CallNameMatched, chatExec.turn2ContentLen)
		}

		if bytes.Contains(stdoutAgent.Bytes(), []byte(correctGatewayKey)) || bytes.Contains(stderrAgent.Bytes(), []byte(correctGatewayKey)) {
			t.Fatalf("sentinel gateway key leaked in command output")
		}
	})

	// -------------------------------------------------------------
	// Leg 2: Explicit Task-Owned tools.profile: "coding" Built-in Inventory
	// -------------------------------------------------------------
	t.Run("leg2_coding_inventory_explicit_profile", func(t *testing.T) {
		chatExec := &continuationChatExecution{mode: "inventory"}
		gwServer, boundPort := setupContinuationGatewayServer(t, correctGatewayKey, chatExec)
		defer func() {
			ctxShutdown, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if err := gwServer.Shutdown(ctxShutdown); err != nil {
				t.Errorf("gwServer shutdown error")
			}
		}()

		sandboxProf := buildDarwinSandboxProfile(boundPort)
		taskRoot, childEnv := setupIsolatedE2EProfile(t)
		childEnv = append(childEnv, "OPENCLAW_DEBUG_MODEL_TRANSPORT=1", "OPENCLAW_DEBUG_SSE=events")

		generateContinuationConfigWithApply(
			t,
			taskRoot,
			fmt.Sprintf("http://127.0.0.1:%d/v1", boundPort),
			correctGatewayKey,
			"google-gemini/gemini-2.5-flash",
			"Gemini 2.5 Flash",
			`"tools": {"profile": "coding"}`,
		)

		ctxAgent, cancelAgent := context.WithTimeout(context.Background(), 25*time.Second)
		defer cancelAgent()

		cmdAgent := exec.CommandContext(ctxAgent, "/usr/bin/sandbox-exec", "-p", sandboxProf, binPath,
			"agent", "--local", "--session-id", "tool-continuation-leg2-sess",
			"--model", "w8ro.com/google-gemini/gemini-2.5-flash",
			"--message", "Hello coding agent", "--json")
		cmdAgent.Env = childEnv
		stdoutAgent := newTestBoundedBuffer(256 << 10)
		defer func() { stdoutAgent.Dispose() }()
		stderrAgent := newTestBoundedBuffer(64 << 10)
		defer func() { stderrAgent.Dispose() }()
		cmdAgent.Stdout = stdoutAgent
		cmdAgent.Stderr = stderrAgent

		runErr := cmdAgent.Run()
		if ctxAgent.Err() != nil {
			t.Fatalf("agent run timed out")
		}
		if stdoutAgent.overflow || stderrAgent.overflow {
			t.Fatalf("agent run output exceeded buffer limit")
		}

		if runErr != nil {
			t.Fatalf("agent run unexpectedly failed (exit_code=%d, stderr_bytes=%d)",
				cmdAgent.ProcessState.ExitCode(), stderrAgent.Len())
		}
		if cmdAgent.ProcessState.ExitCode() != 0 {
			t.Fatalf("OpenClaw process exit code = %d, want exact 0", cmdAgent.ProcessState.ExitCode())
		}

		var agentOutput struct {
			Payloads []struct {
				Text string `json:"text"`
			} `json:"payloads"`
		}
		dec := json.NewDecoder(bytes.NewReader(stdoutAgent.Bytes()))
		if err := dec.Decode(&agentOutput); err != nil {
			t.Fatalf("failed to decode agent JSON stdout (stdout_bytes=%d)", stdoutAgent.Len())
		}
		var trailing json.RawMessage
		if err := dec.Decode(&trailing); err != io.EOF {
			t.Fatalf("unexpected trailing data after agent JSON stdout (stdout_bytes=%d)", stdoutAgent.Len())
		}
		if len(agentOutput.Payloads) == 0 {
			t.Fatalf("agent output empty payloads (stdout_bytes=%d)", stdoutAgent.Len())
		}
		for i, p := range agentOutput.Payloads {
			if strings.TrimSpace(p.Text) == "" {
				t.Fatalf("agent payload %d has blank text (stdout_bytes=%d)", i, stdoutAgent.Len())
			}
		}

		facts := parseContinuationDiagnosticMarkers(stderrAgent.Bytes(), "google-gemini/gemini-2.5-flash")
		if facts.mismatch || facts.errorMarkerPresent || facts.requestCount != 1 || len(facts.responseStatuses) != 1 ||
			facts.responseStatuses[0] != 200 {
			t.Fatalf("stderr marker mismatch (mismatch=%v, starts=%d, statuses=%v, error_marker=%v, stderr_bytes=%d)",
				facts.mismatch, facts.requestCount, facts.responseStatuses, facts.errorMarkerPresent, stderrAgent.Len())
		}

		chatExec.mu.Lock()
		defer chatExec.mu.Unlock()

		if chatExec.turnCount != 1 {
			t.Fatalf("chatExec turnCount = %d, want exact 1", chatExec.turnCount)
		}
		if chatExec.toolsCount != 23 {
			t.Fatalf("chatExec toolsCount = %d, want exact 23 built-in coding tools", chatExec.toolsCount)
		}
		if chatExec.errCount > 0 {
			t.Fatalf("chatExec recorded schema validation errors (err_count=%d)", chatExec.errCount)
		}

		if bytes.Contains(stdoutAgent.Bytes(), []byte(correctGatewayKey)) || bytes.Contains(stderrAgent.Bytes(), []byte(correctGatewayKey)) {
			t.Fatalf("sentinel gateway key leaked in command output")
		}
	})

	// -------------------------------------------------------------
	// Leg 3: Tools Policy Unset (Default Full Built-in Inventory & Success)
	// -------------------------------------------------------------
	t.Run("leg3_coding_inventory_unset_policy", func(t *testing.T) {
		chatExec := &continuationChatExecution{mode: "inventory"}
		gwServer, boundPort := setupContinuationGatewayServer(t, correctGatewayKey, chatExec)
		defer func() {
			ctxShutdown, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if err := gwServer.Shutdown(ctxShutdown); err != nil {
				t.Errorf("gwServer shutdown error")
			}
		}()

		sandboxProf := buildDarwinSandboxProfile(boundPort)
		taskRoot, childEnv := setupIsolatedE2EProfile(t)
		childEnv = append(childEnv, "OPENCLAW_DEBUG_MODEL_TRANSPORT=1", "OPENCLAW_DEBUG_SSE=events")

		// tools policy truly unset (empty extraJSON)
		generateContinuationConfigWithApply(
			t,
			taskRoot,
			fmt.Sprintf("http://127.0.0.1:%d/v1", boundPort),
			correctGatewayKey,
			"google-gemini/gemini-2.5-flash",
			"Gemini 2.5 Flash",
			"",
		)

		ctxAgent, cancelAgent := context.WithTimeout(context.Background(), 25*time.Second)
		defer cancelAgent()

		cmdAgent := exec.CommandContext(ctxAgent, "/usr/bin/sandbox-exec", "-p", sandboxProf, binPath,
			"agent", "--local", "--session-id", "tool-continuation-leg3-sess",
			"--model", "w8ro.com/google-gemini/gemini-2.5-flash",
			"--message", "Hello unset policy agent", "--json")
		cmdAgent.Env = childEnv
		stdoutAgent := newTestBoundedBuffer(256 << 10)
		defer func() { stdoutAgent.Dispose() }()
		stderrAgent := newTestBoundedBuffer(64 << 10)
		defer func() { stderrAgent.Dispose() }()
		cmdAgent.Stdout = stdoutAgent
		cmdAgent.Stderr = stderrAgent

		runErr := cmdAgent.Run()
		if ctxAgent.Err() != nil {
			t.Fatalf("agent run timed out")
		}
		if stdoutAgent.overflow || stderrAgent.overflow {
			t.Fatalf("agent run output exceeded buffer limit")
		}
		if runErr != nil || cmdAgent.ProcessState.ExitCode() != 0 {
			t.Fatalf("expected unset policy agent run to succeed (exit 0), got err_present=%v exit_code=%d (stderr_bytes=%d, stdout_bytes=%d)",
				runErr != nil, cmdAgent.ProcessState.ExitCode(), stderrAgent.Len(), stdoutAgent.Len())
		}

		var agentOutput struct {
			Payloads []struct {
				Text string `json:"text"`
			} `json:"payloads"`
		}
		dec := json.NewDecoder(bytes.NewReader(stdoutAgent.Bytes()))
		if err := dec.Decode(&agentOutput); err != nil {
			t.Fatalf("agent stdout JSON decode failed: decode_failed=true (stdout_bytes=%d)", stdoutAgent.Len())
		}
		var trailing json.RawMessage
		if err := dec.Decode(&trailing); err != io.EOF {
			t.Fatalf("unexpected trailing data after agent JSON stdout: trailing_present=true (stdout_bytes=%d)", stdoutAgent.Len())
		}
		if len(agentOutput.Payloads) == 0 {
			t.Fatalf("agent output empty payloads: payload_count=0 (stdout_bytes=%d)", stdoutAgent.Len())
		}

		facts := parseContinuationDiagnosticMarkers(stderrAgent.Bytes(), "google-gemini/gemini-2.5-flash")
		if facts.mismatch || facts.errorMarkerPresent || facts.requestCount != 1 || len(facts.responseStatuses) != 1 ||
			facts.responseStatuses[0] != 200 {
			t.Fatalf("stderr marker mismatch: mismatch=%v request_count=%d statuses=%v error_marker=%v (stderr_bytes=%d)",
				facts.mismatch, facts.requestCount, facts.responseStatuses, facts.errorMarkerPresent, stderrAgent.Len())
		}

		chatExec.mu.Lock()
		defer chatExec.mu.Unlock()

		if chatExec.turnCount != 1 {
			t.Fatalf("chatExec turnCount = %d, want exact 1", chatExec.turnCount)
		}
		if chatExec.toolsCount != 34 {
			t.Fatalf("chatExec toolsCount = %d, want exact 34 built-in tools", chatExec.toolsCount)
		}
		if chatExec.errCount > 0 {
			t.Fatalf("chatExec recorded schema validation errors: err_count=%d", chatExec.errCount)
		}

		// Verify no secret leak in output
		if bytes.Contains(stdoutAgent.Bytes(), []byte(correctGatewayKey)) || bytes.Contains(stderrAgent.Bytes(), []byte(correctGatewayKey)) {
			t.Fatalf("sentinel gateway key leaked in command output")
		}
	})
}

func generateContinuationConfigWithApply(
	t *testing.T,
	taskRoot string,
	baseURL string,
	gatewayKey string,
	modelID string,
	modelName string,
	extraJSON string,
) string {
	t.Helper()
	cfgPath := filepath.Join(taskRoot, "openclaw.json")
	sentinelModels := []ModelDescriptor{
		{ID: modelID, Name: modelName},
	}
	validator := acceptingValidator{}
	resolver := staticResolver{descriptors: sentinelModels}
	portInst, err := newPlatformPort(cfgPath, validator, resolver, baseURL)
	if err != nil {
		t.Fatalf("newPlatformPort failed")
	}
	ctxApp, cancelApp := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelApp()

	insp, err := portInst.Inspect(ctxApp)
	if err != nil {
		t.Fatalf("Inspect failed")
	}
	planned, err := portInst.Plan(insp, app.PlatformDesiredConnected)
	if err != nil {
		t.Fatalf("Plan failed")
	}
	coord := newE2ECoordinator(t, gatewayKey)
	res, err := portInst.Apply(ctxApp, planned, coord)
	if err != nil {
		t.Fatalf("Apply failed")
	}
	if res.Status != app.PlatformApplyChanged || res.EndpointVisibility != app.PlatformEndpointVisible {
		t.Fatalf("Apply unexpected result (status_changed=%v, visible=%v)",
			res.Status == app.PlatformApplyChanged, res.EndpointVisibility == app.PlatformEndpointVisible)
	}

	// 1. Read generated config and verify pure canonical output: exact 1 supportsTools:true, exact 0 supportsTools:false
	baselineRaw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read generated config failed")
	}
	defer clear(baselineRaw)

	countCompactTrue := bytes.Count(baselineRaw, []byte(`"supportsTools":true`))
	countSpacedTrue := bytes.Count(baselineRaw, []byte(`"supportsTools": true`))
	totalBaselineTrue := countCompactTrue + countSpacedTrue
	if totalBaselineTrue != 1 {
		t.Fatalf("config supportsTools:true token count = %d, want exact 1", totalBaselineTrue)
	}

	countCompactFalse := bytes.Count(baselineRaw, []byte(`"supportsTools":false`))
	countSpacedFalse := bytes.Count(baselineRaw, []byte(`"supportsTools": false`))
	totalBaselineFalse := countCompactFalse + countSpacedFalse
	if totalBaselineFalse != 0 {
		t.Fatalf("config supportsTools:false token count = %d, want exact 0", totalBaselineFalse)
	}

	// Semantic read-back check on generated config
	var baselineParsed struct {
		Models struct {
			Providers struct {
				Endpoint struct {
					Models []struct {
						ID     string         `json:"id"`
						Name   string         `json:"name"`
						Compat map[string]any `json:"compat"`
					} `json:"models"`
				} `json:"w8ro.com"`
			} `json:"providers"`
		} `json:"models"`
	}
	if err := json.Unmarshal(baselineRaw, &baselineParsed); err != nil {
		t.Fatalf("parse generated config failed")
	}
	if len(baselineParsed.Models.Providers.Endpoint.Models) != 1 {
		t.Fatalf("models count = %d, want 1", len(baselineParsed.Models.Providers.Endpoint.Models))
	}
	baselineCompat := baselineParsed.Models.Providers.Endpoint.Models[0].Compat
	if len(baselineCompat) != 5 {
		t.Fatalf("compat keys count = %d, want 5", len(baselineCompat))
	}
	if baselineCompat["supportsStore"] != false || baselineCompat["supportsDeveloperRole"] != false ||
		baselineCompat["supportsStrictMode"] != false || baselineCompat["supportsTools"] != true ||
		baselineCompat["toolSchemaProfile"] != "gemini" {
		t.Fatalf("compat values mismatch: want store=false, dev=false, strict=false, tools=true, profile=gemini, got %+v", baselineCompat)
	}

	if extraJSON != "" {
		raw, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatalf("read config for extraJSON failed")
		}
		defer clear(raw)

		root, err := parseJSON5(raw)
		if err != nil {
			t.Fatalf("parse generated config JSON5 failed")
		}
		withExtra, err := insertObjectMember(raw, root.object, []byte(extraJSON), "  ")
		if err != nil {
			t.Fatalf("insert extra member failed")
		}
		defer clear(withExtra)

		if err := os.WriteFile(cfgPath, withExtra, 0o600); err != nil {
			t.Fatalf("write modified config failed")
		}
	}

	return cfgPath
}

func setupContinuationGatewayServer(
	t *testing.T,
	keyStr string,
	chatExec gateway.ChatExecution,
) (*gateway.Server, int) {
	t.Helper()
	host, _ := models.ParseHostModelID("google-gemini/gemini-2.5-flash")
	providerModel, _ := models.ParseProviderModelID("google-gemini/gemini-2.5-flash")
	upstreamModel, _ := models.ParseUpstreamExecutionModelID("gemini-2.5-flash")
	family, _ := models.ParseFamilyID("google-gemini")
	display, _ := models.ParseDisplayName("Gemini 2.5 Flash")
	contextLimit, _ := models.NewTokenLimit(4096)
	outputLimit, _ := models.NewTokenLimit(256)

	variant, err := models.NewServingVariant(models.ServingVariantInput{
		HostModelID: host, ProviderModelID: providerModel, UpstreamExecutionModelID: upstreamModel,
		FamilyID: family, DisplayName: display,
		Capabilities:      []models.Capability{models.CapabilityText},
		ContextTokenLimit: contextLimit, OutputTokenLimit: outputLimit, Freshness: models.FreshnessFresh,
	})
	if err != nil {
		t.Fatalf("NewServingVariant failed")
	}

	providerID, _ := accounts.ParseProviderID("google-gemini")
	accountID, _ := accounts.ParseAccountID("acc_continuation_sentinel")
	kind, _ := accounts.ParseAccountKind("personal")
	scope, _ := accounts.ParseScopeKey("sentinel-scope")
	label, _ := accounts.ParseDisplayLabel("Sentinel Account")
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
		t.Fatalf("account.Validate failed")
	}

	identity, err := app.NewExecutionModelIdentity(account.ProviderID, variant)
	if err != nil {
		t.Fatalf("NewExecutionModelIdentity failed")
	}
	variants, err := models.NewServingVariants([]models.ServingVariant{variant})
	if err != nil {
		t.Fatalf("NewServingVariants failed")
	}
	accessor := &continuationVariantAccessor{
		host:      host,
		byAccount: map[accounts.AccountID]models.ServingVariants{account.ID: variants},
	}
	resolution := gateway.HostModelResolution{
		Identity: identity, AvailableAccounts: []accounts.Account{account}, Variants: accessor,
	}

	keyProvider := &continuationKeyProvider{key: []byte(keyStr)}
	hostResolver := &continuationHostResolver{resolution: resolution}
	modelListResolver := &continuationModelListResolver{
		listings: []gateway.HostModelListing{{Primary: host}},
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
		t.Fatalf("gateway.NewServer failed")
	}
	if err := gwServer.Start(); err != nil {
		t.Fatalf("gwServer.Start failed")
	}
	if err := gwServer.MarkReady(); err != nil {
		t.Fatalf("gwServer.MarkReady failed")
	}
	return gwServer, boundPort
}

// -----------------------------------------------------------------------------
// Gateway Seam Test Helper Types
// -----------------------------------------------------------------------------

type continuationVariantAccessor struct {
	host      models.HostModelID
	byAccount map[accounts.AccountID]models.ServingVariants
}

func (a *continuationVariantAccessor) HostModelID() models.HostModelID { return a.host }
func (a *continuationVariantAccessor) Variants(accountID accounts.AccountID) models.ServingVariants {
	return a.byAccount[accountID]
}

type continuationKeyProvider struct {
	key []byte
}

func (p *continuationKeyProvider) GatewayKeySlots() int { return 1 }

func (p *continuationKeyProvider) CurrentGatewayCredentials(context.Context) (gateway.GatewayCredentials, error) {
	return gateway.NewGatewayCredentials([][]byte{p.key}, nil, bytes.Repeat([]byte("m"), 32))
}

type continuationAccountAccessor struct{}

func (a *continuationAccountAccessor) ResolveActiveAccount(context.Context, accounts.AccountID) (accounts.Account, bool, error) {
	return accounts.Account{}, false, nil
}

type continuationAccountActivator struct{}

func (a *continuationAccountActivator) ApplyActivation(accounts.Account) error {
	return nil
}

type continuationHostResolver struct {
	resolution gateway.HostModelResolution
}

func (r *continuationHostResolver) ResolveHostModel(context.Context, models.HostModelID) (gateway.HostModelResolution, app.ModelHostDisposition, error) {
	return r.resolution, app.ModelHostServing, nil
}

type continuationModelListResolver struct {
	listings []gateway.HostModelListing
}

func (r *continuationModelListResolver) ListHostModels(context.Context) (gateway.ModelListResult, error) {
	return gateway.ModelListResult{
		Listings: r.listings,
	}, nil
}

const continuationToolCallID = "call0123456789abcdef0123456789abcdef"

type continuationChatExecution struct {
	mu                        sync.Mutex
	mode                      string // "continuation" or "inventory"
	turnCount                 int
	toolsCount                int
	turn1ToolsCount           int
	turn1SchemaValid          bool
	turn2MatchedAssistantCall bool
	turn2AssistantToolCallID  string
	turn2Role                 string
	turn2CallIDMatched        bool
	turn2ToolResultCallID     string
	turn2CallNameMatched      bool
	turn2ContentLen           int
	errCount                  int
}

func (e *continuationChatExecution) recordError(err error) {
	if err != nil {
		e.errCount++
	}
}

func (e *continuationChatExecution) Execute(
	_ context.Context,
	req app.ExecutionRequest,
	accountsList []accounts.Account,
	_ corerouter.VariantAccessor,
	consumer app.ExecutionEventConsumer,
) app.ExecutionFailure {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.turnCount++

	if e.mode == "inventory" {
		tools := req.Tools()
		e.toolsCount = len(tools)
		for _, t := range tools {
			if err := t.Schema().Validate(); err != nil {
				e.recordError(err)
			}
		}
		contentEv, err := app.NewExecutionContentEvent("Inventory verified.")
		if err != nil {
			e.recordError(err)
			failure, _ := app.NewExecutionFailure(app.ExecutionFailureResponseStarted)
			return failure
		}
		if err := consumer(contentEv); err != nil {
			failure, _ := app.NewExecutionFailure(app.ExecutionFailureResponseStarted)
			return failure
		}
		finishEv, err := app.NewExecutionFinishEvent(app.ExecutionFinishStop)
		if err != nil {
			e.recordError(err)
			failure, _ := app.NewExecutionFailure(app.ExecutionFailureResponseStarted)
			return failure
		}
		if err := consumer(finishEv); err != nil {
			failure, _ := app.NewExecutionFailure(app.ExecutionFailureResponseStarted)
			return failure
		}
		return app.NoExecutionFailure()
	}

	// Default / Continuation mode (Leg 1)
	if e.turnCount == 1 {
		tools := req.Tools()
		e.turn1ToolsCount = len(tools)
		e.toolsCount = len(tools)
		if len(tools) != 1 {
			e.recordError(errors.New("turn 1 tools count mismatch"))
		} else {
			if tools[0].Name().String() != "session_status" {
				e.recordError(errors.New("turn 1 tool name mismatch"))
			}
			if err := tools[0].Schema().Validate(); err != nil {
				e.recordError(err)
			} else {
				e.turn1SchemaValid = true
			}
		}

		toolName, err := app.ParseToolName("session_status")
		if err != nil {
			e.recordError(err)
			failure, _ := app.NewExecutionFailure(app.ExecutionFailureResponseStarted)
			return failure
		}
		toolArgs, err := app.NewToolArguments([]byte("{}"))
		if err != nil {
			e.recordError(err)
			failure, _ := app.NewExecutionFailure(app.ExecutionFailureResponseStarted)
			return failure
		}
		toolCall, err := app.NewToolCall(continuationToolCallID, toolName, toolArgs)
		if err != nil {
			e.recordError(err)
			failure, _ := app.NewExecutionFailure(app.ExecutionFailureResponseStarted)
			return failure
		}
		toolCallEv, err := app.NewExecutionToolCallEvent(toolCall)
		if err != nil {
			e.recordError(err)
			failure, _ := app.NewExecutionFailure(app.ExecutionFailureResponseStarted)
			return failure
		}

		if len(accountsList) > 0 {
			if sourcedEv, err := app.WithExecutionEventSourceAccount(toolCallEv, accountsList[0].ID); err == nil {
				toolCallEv = sourcedEv
			} else {
				e.recordError(err)
			}
		}

		if err := consumer(toolCallEv); err != nil {
			failure, _ := app.NewExecutionFailure(app.ExecutionFailureResponseStarted)
			return failure
		}

		finishEv, err := app.NewExecutionFinishEvent(app.ExecutionFinishToolCalls)
		if err != nil {
			e.recordError(err)
			failure, _ := app.NewExecutionFailure(app.ExecutionFailureResponseStarted)
			return failure
		}
		if err := consumer(finishEv); err != nil {
			failure, _ := app.NewExecutionFailure(app.ExecutionFailureResponseStarted)
			return failure
		}
		return app.NoExecutionFailure()
	}

	if e.turnCount == 2 {
		for _, m := range req.Messages() {
			if m.Role() == app.ExecutionRoleAssistant {
				for _, c := range m.Content() {
					if c.Kind() == app.ExecutionContentToolCall {
						if tc, ok := c.ToolCall(); ok && tc.Name().String() == "session_status" {
							e.turn2AssistantToolCallID = tc.ID()
							if tc.ID() == continuationToolCallID {
								e.turn2MatchedAssistantCall = true
							}
						}
					}
				}
			}
			if m.Role() == app.ExecutionRoleTool {
				for _, c := range m.Content() {
					if c.Kind() == app.ExecutionContentToolResult {
						if tr, ok := c.ToolResult(); ok {
							e.turn2Role = "tool"
							e.turn2ToolResultCallID = tr.CallID()
							e.turn2CallIDMatched = tr.CallID() == continuationToolCallID
							e.turn2CallNameMatched = tr.Name().String() == "session_status"
							e.turn2ContentLen = len(tr.Content())
						}
					}
				}
			}
		}

		if !e.turn2MatchedAssistantCall || e.turn2AssistantToolCallID != continuationToolCallID {
			e.recordError(fmt.Errorf("turn 2 missing matching assistant tool call: got %q, want %q", e.turn2AssistantToolCallID, continuationToolCallID))
		}
		if e.turn2Role != "tool" || !e.turn2CallIDMatched || e.turn2ToolResultCallID != continuationToolCallID || !e.turn2CallNameMatched || e.turn2ContentLen == 0 {
			e.recordError(fmt.Errorf("turn 2 invalid tool result: role=%q, callID=%q, wantID=%q, name_matched=%v, len=%d",
				e.turn2Role, e.turn2ToolResultCallID, continuationToolCallID, e.turn2CallNameMatched, e.turn2ContentLen))
		}

		contentEv, err := app.NewExecutionContentEvent("Session is active and ready.")
		if err != nil {
			e.recordError(err)
			failure, _ := app.NewExecutionFailure(app.ExecutionFailureResponseStarted)
			return failure
		}
		if err := consumer(contentEv); err != nil {
			failure, _ := app.NewExecutionFailure(app.ExecutionFailureResponseStarted)
			return failure
		}

		finishEv, err := app.NewExecutionFinishEvent(app.ExecutionFinishStop)
		if err != nil {
			e.recordError(err)
			failure, _ := app.NewExecutionFailure(app.ExecutionFailureResponseStarted)
			return failure
		}
		if err := consumer(finishEv); err != nil {
			failure, _ := app.NewExecutionFailure(app.ExecutionFailureResponseStarted)
			return failure
		}
		return app.NoExecutionFailure()
	}

	return app.NoExecutionFailure()
}

// -----------------------------------------------------------------------------
// Tool continuation Diagnostic Marker Grammar & Pure Parser
// -----------------------------------------------------------------------------

type continuationDiagnosticFacts struct {
	requestCount       int
	responseStatuses   []int
	errorMarkerPresent bool
	mismatch           bool
}

func parseContinuationDiagnosticMarkers(raw []byte, expectedModel string) continuationDiagnosticFacts {
	facts := continuationDiagnosticFacts{}
	pendingRequest := false
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	scanner.Buffer(make([]byte, 1024), 64<<10)
	for scanner.Scan() {
		line := scanner.Bytes()
		if !bytes.Contains(line, []byte("[model-fetch]")) {
			continue
		}
		switch {
		case continuationContainsMarker(line, "[model-fetch] start"):
			fields, ok := continuationExtractMarkerFields(line, "[model-fetch] start")
			if pendingRequest || !ok || !continuationValidIdentity(fields, expectedModel) || fields["method"] != "POST" {
				facts.mismatch = true
				continue
			}
			facts.requestCount++
			pendingRequest = true
		case continuationContainsMarker(line, "[model-fetch] response"):
			fields, ok := continuationExtractMarkerFields(line, "[model-fetch] response")
			if !pendingRequest || !ok || !continuationValidIdentity(fields, expectedModel) {
				facts.mismatch = true
				continue
			}
			status, err := strconv.Atoi(fields["status"])
			if err != nil || status < 100 || status > 599 || len(facts.responseStatuses) >= facts.requestCount {
				facts.mismatch = true
				continue
			}
			facts.responseStatuses = append(facts.responseStatuses, status)
			pendingRequest = false
		case continuationContainsMarker(line, "[model-fetch] error"):
			facts.errorMarkerPresent = true
			fields, ok := continuationExtractMarkerFields(line, "[model-fetch] error")
			if !pendingRequest || !ok || !continuationValidIdentity(fields, expectedModel) {
				facts.mismatch = true
				continue
			}
			pendingRequest = false
		default:
			facts.mismatch = true
		}
	}
	if scanner.Err() != nil || pendingRequest || len(facts.responseStatuses) > facts.requestCount {
		facts.mismatch = true
	}
	return facts
}

func continuationContainsMarker(line []byte, marker string) bool {
	idx := bytes.Index(line, []byte(marker))
	if idx < 0 {
		return false
	}
	if idx > 0 && line[idx-1] != ' ' && line[idx-1] != '\t' {
		return false
	}
	end := idx + len(marker)
	if end < len(line) && line[end] != ' ' && line[end] != '\t' {
		return false
	}
	return true
}

func continuationExtractMarkerFields(line []byte, marker string) (map[string]string, bool) {
	idx := bytes.Index(line, []byte(marker))
	if idx < 0 {
		return nil, false
	}
	parts := bytes.Fields(line[idx+len(marker):])
	if len(parts) == 0 {
		return nil, false
	}
	fields := make(map[string]string, len(parts))
	for _, part := range parts {
		sep := bytes.IndexByte(part, '=')
		if sep <= 0 || sep == len(part)-1 {
			if marker == "[model-fetch] error" {
				continue
			}
			return nil, false
		}
		key := string(part[:sep])
		if _, duplicate := fields[key]; duplicate {
			return nil, false
		}
		fields[key] = string(part[sep+1:])
	}
	return fields, true
}

func continuationValidIdentity(fields map[string]string, expectedModel string) bool {
	return fields["provider"] == "w8ro.com" && fields["api"] == "openai-completions" && fields["model"] == expectedModel
}

func TestContinuationDiagnosticMarkerParser(t *testing.T) {
	t.Parallel()
	expectedModel := "google-gemini/gemini-2.5-flash"

	validTwoTurnOutput := `2026-08-31T10:00:00Z info [model-fetch] start provider=w8ro.com api=openai-completions model=google-gemini/gemini-2.5-flash method=POST url=http://127.0.0.1:8765/v1/chat/completions timeoutMs=150000 proxy=none policy=custom
2026-08-31T10:00:01Z info [model-fetch] response provider=w8ro.com api=openai-completions model=google-gemini/gemini-2.5-flash status=200 elapsedMs=1000 contentType=text/event-stream
2026-08-31T10:00:02Z info [model-fetch] start provider=w8ro.com api=openai-completions model=google-gemini/gemini-2.5-flash method=POST url=http://127.0.0.1:8765/v1/chat/completions timeoutMs=150000 proxy=none policy=custom
2026-08-31T10:00:03Z info [model-fetch] response provider=w8ro.com api=openai-completions model=google-gemini/gemini-2.5-flash status=200 elapsedMs=1200 contentType=text/event-stream`

	t.Run("valid two-turn marker sequence parses exact facts", func(t *testing.T) {
		facts := parseContinuationDiagnosticMarkers([]byte(validTwoTurnOutput), expectedModel)
		if facts.mismatch {
			t.Fatal("unexpected mismatch for valid two-turn output")
		}
		if facts.requestCount != 2 || len(facts.responseStatuses) != 2 ||
			facts.responseStatuses[0] != 200 || facts.responseStatuses[1] != 200 ||
			facts.errorMarkerPresent {
			t.Fatalf("unexpected facts: %#v", facts)
		}
	})

	t.Run("misleading substrings and arbitrary lines fail closed or are ignored", func(t *testing.T) {
		arbitrary := "random log line status=200 model=google-gemini/gemini-2.5-flash\n" +
			"debug HTTP response received with code 200\n"
		facts := parseContinuationDiagnosticMarkers([]byte(arbitrary), expectedModel)
		if facts.mismatch || facts.requestCount != 0 || len(facts.responseStatuses) != 0 {
			t.Fatalf("arbitrary non-marker line produced facts: %#v", facts)
		}

		misleading := []string{
			`info [model-fetch] startfake provider=w8ro.com api=openai-completions model=google-gemini/gemini-2.5-flash method=POST`,
			`info [model-fetch] responsefake provider=w8ro.com api=openai-completions model=google-gemini/gemini-2.5-flash status=200`,
			`info fake[model-fetch] start provider=w8ro.com api=openai-completions model=google-gemini/gemini-2.5-flash method=POST`,
			`info [model-fetch] unknown provider=w8ro.com api=openai-completions model=google-gemini/gemini-2.5-flash`,
		}
		for _, raw := range misleading {
			f := parseContinuationDiagnosticMarkers([]byte(raw), expectedModel)
			if !f.mismatch {
				t.Fatalf("misleading substring %q did not produce mismatch", raw)
			}
		}
	})

	t.Run("wrong identity and malformed fields fail closed", func(t *testing.T) {
		negatives := map[string]string{
			"wrong provider in start":      `info [model-fetch] start provider=other api=openai-completions model=google-gemini/gemini-2.5-flash method=POST`,
			"wrong api in start":           `info [model-fetch] start provider=w8ro.com api=openai-responses model=google-gemini/gemini-2.5-flash method=POST`,
			"wrong model in start":         `info [model-fetch] start provider=w8ro.com api=openai-completions model=claude-opus-4-6 method=POST`,
			"wrong method in start":        `info [model-fetch] start provider=w8ro.com api=openai-completions model=google-gemini/gemini-2.5-flash method=GET`,
			"duplicate key in start":       `info [model-fetch] start provider=w8ro.com api=openai-completions model=google-gemini/gemini-2.5-flash method=POST method=POST`,
			"malformed key-value in start": `info [model-fetch] start provider=w8ro.com api=openai-completions model=google-gemini/gemini-2.5-flash not_a_key_value`,
			"wrong provider in response": validTwoTurnOutput[:strings.Index(validTwoTurnOutput, "info [model-fetch] response")] +
				`info [model-fetch] response provider=other api=openai-completions model=google-gemini/gemini-2.5-flash status=200`,
			"wrong model in response": validTwoTurnOutput[:strings.Index(validTwoTurnOutput, "info [model-fetch] response")] +
				`info [model-fetch] response provider=w8ro.com api=openai-completions model=wrong-model status=200`,
			"wrong api in response": validTwoTurnOutput[:strings.Index(validTwoTurnOutput, "info [model-fetch] response")] +
				`info [model-fetch] response provider=w8ro.com api=openai-responses model=google-gemini/gemini-2.5-flash status=200`,
		}
		for name, raw := range negatives {
			f := parseContinuationDiagnosticMarkers([]byte(raw), expectedModel)
			if !f.mismatch {
				t.Fatalf("negative case %q did not fail closed: facts=%#v", name, f)
			}
		}
	})

	t.Run("ordering violations fail closed", func(t *testing.T) {
		f1 := parseContinuationDiagnosticMarkers([]byte(`info [model-fetch] response provider=w8ro.com api=openai-completions model=google-gemini/gemini-2.5-flash status=200`), expectedModel)
		if !f1.mismatch {
			t.Fatal("response before start did not fail closed")
		}

		doubleStart := `info [model-fetch] start provider=w8ro.com api=openai-completions model=google-gemini/gemini-2.5-flash method=POST
info [model-fetch] start provider=w8ro.com api=openai-completions model=google-gemini/gemini-2.5-flash method=POST`
		f2 := parseContinuationDiagnosticMarkers([]byte(doubleStart), expectedModel)
		if !f2.mismatch {
			t.Fatal("double start did not fail closed")
		}

		f3 := parseContinuationDiagnosticMarkers([]byte(`info [model-fetch] start provider=w8ro.com api=openai-completions model=google-gemini/gemini-2.5-flash method=POST`), expectedModel)
		if !f3.mismatch {
			t.Fatal("unclosed start at EOF did not fail closed")
		}
	})

	t.Run("malformed status fails closed", func(t *testing.T) {
		startLine := `info [model-fetch] start provider=w8ro.com api=openai-completions model=google-gemini/gemini-2.5-flash method=POST`
		statuses := []string{
			"status=not-a-number",
			"status=999",
			"status=99",
			"status=",
		}
		for _, s := range statuses {
			raw := startLine + "\ninfo [model-fetch] response provider=w8ro.com api=openai-completions model=google-gemini/gemini-2.5-flash " + s
			f := parseContinuationDiagnosticMarkers([]byte(raw), expectedModel)
			if !f.mismatch {
				t.Fatalf("status %q did not fail closed: %#v", s, f)
			}
		}
	})

	t.Run("extra third pair is reported in facts", func(t *testing.T) {
		threeTurns := validTwoTurnOutput + `
2026-08-31T10:00:04Z info [model-fetch] start provider=w8ro.com api=openai-completions model=google-gemini/gemini-2.5-flash method=POST url=http://127.0.0.1:8765/v1/chat/completions timeoutMs=150000 proxy=none policy=custom
2026-08-31T10:00:05Z info [model-fetch] response provider=w8ro.com api=openai-completions model=google-gemini/gemini-2.5-flash status=200 elapsedMs=1200 contentType=text/event-stream`
		facts := parseContinuationDiagnosticMarkers([]byte(threeTurns), expectedModel)
		if facts.mismatch {
			t.Fatal("valid three turns had unexpected mismatch")
		}
		if facts.requestCount != 3 || len(facts.responseStatuses) != 3 {
			t.Fatalf("facts.requestCount = %d (want 3)", facts.requestCount)
		}
		if facts.requestCount == 2 {
			t.Fatal("three-turn fixture unexpectedly satisfied 2-turn condition")
		}
	})

	t.Run("error marker sets error presence and requires valid pairing", func(t *testing.T) {
		startWithError := `info [model-fetch] start provider=w8ro.com api=openai-completions model=google-gemini/gemini-2.5-flash method=POST
warn [model-fetch] error provider=w8ro.com api=openai-completions model=google-gemini/gemini-2.5-flash elapsedMs=100 private-error-string`
		f1 := parseContinuationDiagnosticMarkers([]byte(startWithError), expectedModel)
		if f1.mismatch || !f1.errorMarkerPresent || f1.requestCount != 1 || len(f1.responseStatuses) != 0 {
			t.Fatalf("unexpected facts for error marker: %#v", f1)
		}

		f2 := parseContinuationDiagnosticMarkers([]byte(`warn [model-fetch] error provider=w8ro.com api=openai-completions model=google-gemini/gemini-2.5-flash elapsedMs=100`), expectedModel)
		if !f2.mismatch {
			t.Fatal("standalone error marker did not fail closed")
		}
	})
}
