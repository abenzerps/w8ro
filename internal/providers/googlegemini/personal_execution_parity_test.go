package googlegemini

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
)

func TestPersonalExecutionSessionIDAndRequestIDValidators(t *testing.T) {
	for _, valid := range []string{
		"0",
		"1",
		"-1",
		"9223372036854775807",
		"-9223372036854775808",
		"-1234567890123456789",
	} {
		if !validPersonalExecutionSessionID(valid) {
			t.Errorf("validPersonalExecutionSessionID(%q) = false, want true", valid)
		}
	}
	for _, invalid := range []string{
		"",
		"-0",
		"+1",
		"01",
		"-01",
		" 1",
		"1 ",
		"1234567890-123456789",
		"9223372036854775808",
		"-9223372036854775809",
		"abc",
	} {
		if validPersonalExecutionSessionID(invalid) {
			t.Errorf("validPersonalExecutionSessionID(%q) = true, want false", invalid)
		}
	}

	const uuidA = "11111111-1111-4111-8111-111111111111"
	const uuidB = "22222222-2222-4222-9222-222222222222"
	for _, valid := range []string{
		"agent/" + uuidA,
		"agent/" + uuidA + "/1760000000000/" + uuidB + "/1",
		"agent/" + uuidA + "/1760000000001/" + uuidB + "/3",
		"agent/" + uuidA + "/1760000000002/" + uuidB + "/5",
	} {
		if !validPersonalExecutionRequestID(valid) {
			t.Errorf("validPersonalExecutionRequestID(%q) = false, want true", valid)
		}
	}
	for _, invalid := range []string{
		"",
		uuidA,
		"agent/",
		"agent/not-a-uuid",
		"agent/" + uuidA + "/0/" + uuidB + "/1",
		"agent/" + uuidA + "/-1/" + uuidB + "/1",
		"agent/" + uuidA + "/01/" + uuidB + "/1",
		"agent/" + uuidA + "/1760000000000/" + uuidB + "/0",
		"agent/" + uuidA + "/1760000000000/" + uuidB + "/2",
		"agent/" + uuidA + "/1760000000000/" + uuidB + "/-1",
		"agent/" + uuidA + "/1760000000000/" + uuidB + "/01",
		"agent/" + uuidA + "/1760000000000/" + uuidB + "/1/extra",
		"agent/" + uuidA + "/1760000000000/bad/" + "/1",
	} {
		if validPersonalExecutionRequestID(invalid) {
			t.Errorf("validPersonalExecutionRequestID(%q) = true, want false", invalid)
		}
	}
}

func TestNextRequestUnixMilliMonotonicCASAndMaxInt64Guard(t *testing.T) {
	frozen := executionTestNow
	executor := &Executor{clock: func() time.Time { return frozen }}

	const workers = 16
	const perWorker = 32
	results := make(chan int64, workers*perWorker)
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for range perWorker {
				ms, err := executor.nextRequestUnixMilli()
				if err != nil {
					t.Errorf("nextRequestUnixMilli error: %v", err)
					return
				}
				results <- ms
			}
		})
	}
	wg.Wait()
	close(results)

	seen := make(map[int64]struct{}, workers*perWorker)
	baseMS := frozen.UnixMilli()
	for ms := range results {
		if ms < baseMS {
			t.Fatalf("ms=%d < base=%d", ms, baseMS)
		}
		if _, dup := seen[ms]; dup {
			t.Fatalf("duplicate unix_ms=%d under concurrent CAS", ms)
		}
		seen[ms] = struct{}{}
	}
	if len(seen) != workers*perWorker {
		t.Fatalf("unique values=%d want %d", len(seen), workers*perWorker)
	}

	// Zero time and non-positive unix_ms must fail closed.
	zeroExec := &Executor{clock: func() time.Time { return time.Time{} }}
	if _, err := zeroExec.nextRequestUnixMilli(); err != errContinuationInternal {
		t.Fatalf("zero clock err=%v want %v", err, errContinuationInternal)
	}
	epochExec := &Executor{clock: func() time.Time { return time.UnixMilli(0).UTC() }}
	if _, err := epochExec.nextRequestUnixMilli(); err != errContinuationInternal {
		t.Fatalf("epoch clock err=%v want %v", err, errContinuationInternal)
	}

	// MaxInt64 boundary must succeed at MaxInt64-1 -> MaxInt64 and then fail closed without overflow.
	maxExec := &Executor{clock: func() time.Time { return executionTestNow }}
	maxExec.lastRequestUnixMilli.Store(math.MaxInt64 - 1)
	got, err := maxExec.nextRequestUnixMilli()
	if err != nil || got != math.MaxInt64 {
		t.Fatalf("MaxInt64-1 -> got=%d err=%v, want MaxInt64/nil", got, err)
	}
	if _, err := maxExec.nextRequestUnixMilli(); err != errContinuationInternal {
		t.Fatalf("MaxInt64 overflow guard err=%v want %v", err, errContinuationInternal)
	}
}

func TestPersonalExecutionMode1LabelsAndOrthogonalThinkingConfig(t *testing.T) {
	for _, tc := range []struct {
		name               string
		family             string
		modelID            string
		discoveryJSON      string
		wantMode1          bool
		wantUsedClaude     string
		wantUsedNonGemini  string
		wantModelEnum      string
		wantThinkingRaw    string
		wantHasThinkingCfg bool
	}{
		{
			name:               "gemini_xhigh_integer_100_and_mode1_labels",
			family:             "gemini",
			modelID:            "gemini-4-neon-xhigh",
			discoveryJSON:      `{"models":{"gemini-4-neon-xhigh":{"displayName":"Gemini Neon XHigh","apiProvider":"API_PROVIDER_GOOGLE_GEMINI","supportsThinking":true,"thinkingLevel":100,"model":"MODEL_GEMINI_4_NEON_XHIGH"}},"agentModelSorts":[{"groups":[{"modelIds":["gemini-4-neon-xhigh"]}]}]}`,
			wantMode1:          true,
			wantUsedClaude:     "false",
			wantUsedNonGemini:  "false",
			wantModelEnum:      "MODEL_GEMINI_4_NEON_XHIGH",
			wantThinkingRaw:    `{"includeThoughts":true,"thinkingLevel":100}`,
			wantHasThinkingCfg: true,
		},
		{
			name:               "gemini_low_string_and_mode1_labels",
			family:             "gemini",
			modelID:            "gemini-4-neon-low",
			discoveryJSON:      `{"models":{"gemini-4-neon-low":{"displayName":"Gemini Neon Low","apiProvider":"API_PROVIDER_GOOGLE_GEMINI","supportsThinking":true,"thinkingLevel":1,"model":"MODEL_GEMINI_4_NEON_LOW"}},"agentModelSorts":[{"groups":[{"modelIds":["gemini-4-neon-low"]}]}]}`,
			wantMode1:          true,
			wantUsedClaude:     "false",
			wantUsedNonGemini:  "false",
			wantModelEnum:      "MODEL_GEMINI_4_NEON_LOW",
			wantThinkingRaw:    `{"includeThoughts":true,"thinkingLevel":"LOW"}`,
			wantHasThinkingCfg: true,
		},
		{
			name:               "claude_high_string_and_mode1_labels",
			family:             "claude",
			modelID:            "claude-sonnet-5-5-high",
			discoveryJSON:      `{"models":{"claude-sonnet-5-5-high":{"displayName":"Claude Sonnet High","apiProvider":"API_PROVIDER_ANTHROPIC_VERTEX","supportsThinking":true,"thinkingLevel":3,"model":"MODEL_CLAUDE_SONNET_5_5_HIGH"}},"agentModelSorts":[{"groups":[{"modelIds":["claude-sonnet-5-5-high"]}]}]}`,
			wantMode1:          true,
			wantUsedClaude:     "true",
			wantUsedNonGemini:  "true",
			wantModelEnum:      "MODEL_CLAUDE_SONNET_5_5_HIGH",
			wantThinkingRaw:    `{"includeThoughts":true,"thinkingLevel":"HIGH"}`,
			wantHasThinkingCfg: true,
		},
		{
			name:               "other_family_gpt_oss_no_thinking_mode1_labels",
			family:             "other",
			modelID:            "gpt-oss-120b-medium",
			discoveryJSON:      `{"models":{"gpt-oss-120b-medium":{"displayName":"GPT OSS Medium","apiProvider":"API_PROVIDER_OPENAI","supportsThinking":false,"thinkingLevel":2,"model":"MODEL_GPT_OSS_120B_MEDIUM"}},"agentModelSorts":[{"groups":[{"modelIds":["gpt-oss-120b-medium"]}]}]}`,
			wantMode1:          true,
			wantUsedClaude:     "false",
			wantUsedNonGemini:  "true",
			wantModelEnum:      "MODEL_GPT_OSS_120B_MEDIUM",
			wantHasThinkingCfg: false,
		},
		{
			name:               "warm_enumless_model_still_emits_orthogonal_thinking_config",
			family:             "gemini",
			modelID:            "gemini-4-neon-medium",
			discoveryJSON:      `{"models":{"gemini-4-neon-medium":{"displayName":"Gemini Neon Medium","apiProvider":"API_PROVIDER_GOOGLE_GEMINI","supportsThinking":true,"thinkingLevel":2}},"agentModelSorts":[{"groups":[{"modelIds":["gemini-4-neon-medium"]}]}]}`,
			wantMode1:          false,
			wantThinkingRaw:    `{"includeThoughts":true,"thinkingLevel":"MEDIUM"}`,
			wantHasThinkingCfg: true,
		},
		{
			name:               "cold_account_mode2_no_labels_no_thinking_config",
			family:             "gemini",
			modelID:            "gemini-4-neon-cold",
			discoveryJSON:      `{"models":{},"agentModelSorts":[]}`,
			wantMode1:          false,
			wantHasThinkingCfg: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account := executionTestAccount(t, personalKind, personalScope)
			request := executionTestRequest(t, tc.family, account, tc.modelID, true, nil)
			var capturedBody []byte
			var capturedAccept string
			transport, err := NewHTTPTransport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch {
				case strings.Contains(r.URL.Path, "loadCodeAssist"):
					return response(http.StatusOK, `{"cloudaicompanionProject":"sentinel-project"}`), nil
				case strings.Contains(r.URL.Path, "fetchAvailableModels"):
					return response(http.StatusOK, tc.discoveryJSON), nil
				case strings.Contains(r.URL.Path, "streamGenerateContent"):
					capturedAccept = r.Header.Get("Accept")
					body, readErr := io.ReadAll(r.Body)
					if readErr != nil {
						return nil, readErr
					}
					capturedBody = body
					return response(http.StatusOK, toolTestFrame(`{"text":"ok"}`, "STOP")), nil
				default:
					return nil, fmt.Errorf("unexpected endpoint %s", r.URL.Path)
				}
			}))
			if err != nil {
				t.Fatal(err)
			}
			executor := continuationTestExecutor(t, account, transport, &incrementingEntropy{}, func() time.Time { return executionTestNow })
			failure := executor.Execute(context.Background(), account, request, func(app.ExecutionEvent) error { return nil })
			if fact, failed := failure.Fact(); failed {
				t.Fatalf("execution failed: %s", fact)
			}
			if capturedAccept != "" {
				t.Fatalf("Accept header = %q, want empty", capturedAccept)
			}

			var env struct {
				RequestID   string          `json:"requestId"`
				RequestType string          `json:"requestType"`
				Request     json.RawMessage `json:"request"`
			}
			if err := json.Unmarshal(capturedBody, &env); err != nil {
				t.Fatalf("unmarshal envelope: %v", err)
			}
			if env.RequestType != "agent" || !validPersonalExecutionRequestID(env.RequestID) {
				t.Fatalf("envelope requestType=%q requestId=%q", env.RequestType, env.RequestID)
			}

			var inner map[string]json.RawMessage
			if err := json.Unmarshal(env.Request, &inner); err != nil {
				t.Fatalf("unmarshal inner request: %v", err)
			}
			if _, hasToolConfig := inner["toolConfig"]; hasToolConfig {
				t.Fatal("toolConfig unexpectedly emitted")
			}

			var genCfg map[string]json.RawMessage
			if err := json.Unmarshal(inner["generationConfig"], &genCfg); err != nil {
				t.Fatalf("unmarshal generationConfig: %v", err)
			}
			if _, hasMaxOut := genCfg["maxOutputTokens"]; hasMaxOut {
				t.Fatal("maxOutputTokens must stay absent when client did not supply one")
			}
			gotThinking, hasThinking := genCfg["thinkingConfig"]
			if hasThinking != tc.wantHasThinkingCfg {
				t.Fatalf("thinkingConfig present=%t want=%t (raw=%s)", hasThinking, tc.wantHasThinkingCfg, gotThinking)
			}
			if tc.wantHasThinkingCfg && string(gotThinking) != tc.wantThinkingRaw {
				t.Fatalf("thinkingConfig = %s, want %s", gotThinking, tc.wantThinkingRaw)
			}

			rawLabels, hasLabels := inner["labels"]
			if tc.wantMode1 {
				if !hasLabels {
					t.Fatal("Mode 1 missing labels")
				}
				if strings.Count(strings.TrimPrefix(env.RequestID, "agent/"), "/") != 3 {
					t.Fatalf("Mode 1 requestId = %q, want 5-part agent/<cascade>/<ms>/<traj>/<odd>", env.RequestID)
				}
				var labels map[string]string
				if err := json.Unmarshal(rawLabels, &labels); err != nil {
					t.Fatalf("unmarshal labels: %v", err)
				}
				if len(labels) != 10 {
					t.Fatalf("labels key count = %d, want 10 (%v)", len(labels), labels)
				}
				parts := strings.Split(strings.TrimPrefix(env.RequestID, "agent/"), "/")
				cascadeID, trajectoryID := parts[0], parts[2]
				if labels["cascade_id"] != cascadeID ||
					labels["root_cascade_id"] != cascadeID ||
					labels["trajectory_id"] != trajectoryID ||
					labels["last_step_index"] != "0" ||
					labels["request_id"] != trajectoryID+"-0" ||
					labels["model_enum"] != tc.wantModelEnum ||
					labels["trajectory_source"] != "CORTEX_TRAJECTORY_SOURCE_CLI" ||
					labels["used_claude"] != tc.wantUsedClaude ||
					labels["used_claude_conservative"] != tc.wantUsedClaude ||
					labels["used_non_gemini_model"] != tc.wantUsedNonGemini {
					t.Fatalf("Mode 1 labels mismatch: %+v (requestId=%q)", labels, env.RequestID)
				}
			} else {
				if hasLabels {
					t.Fatalf("Mode 2 unexpectedly emitted labels: %s", rawLabels)
				}
				if strings.ContainsRune(strings.TrimPrefix(env.RequestID, "agent/"), '/') {
					t.Fatalf("Mode 2 requestId = %q, want 2-part agent/<uuid>", env.RequestID)
				}
			}
		})
	}
}

func TestExecutorWarmPersonalModelMetaCompatAndCancelZeroModelPosts(t *testing.T) {
	t.Run("compat_rejected_zero_model_posts", func(t *testing.T) {
		account := executionTestAccount(t, personalKind, personalScope)
		request := executionTestRequest(t, "gemini", account, "gemini-compat-warm", true, nil)
		var modelPosts atomic.Int32
		transport, err := NewHTTPTransport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch {
			case strings.Contains(r.URL.Path, "loadCodeAssist"):
				return response(http.StatusOK, `{"cloudaicompanionProject":"sentinel-project"}`), nil
			case strings.Contains(r.URL.Path, "fetchAvailableModels"):
				return response(http.StatusBadRequest, `{"error":{"details":[{"reason":"UNSUPPORTED_CLIENT"}]}}`), nil
			case strings.Contains(r.URL.Path, "streamGenerateContent"):
				modelPosts.Add(1)
				return response(http.StatusOK, toolTestFrame(`{"text":"unreachable"}`, "STOP")), nil
			default:
				return nil, fmt.Errorf("unexpected endpoint %s", r.URL.Path)
			}
		}))
		if err != nil {
			t.Fatal(err)
		}
		executor := executionTestExecutor(t, account, transport)
		failure := executor.Execute(context.Background(), account, request, func(app.ExecutionEvent) error { return nil })
		if fact, present := failure.Fact(); !present || fact != app.ExecutionFailureCompatibilityUpdateRequired {
			t.Fatalf("fact=%q present=%t, want compatibility_update_required", fact, present)
		}
		if modelPosts.Load() != 0 {
			t.Fatalf("model posts=%d, want 0", modelPosts.Load())
		}
	})

	t.Run("caller_cancel_during_warm_zero_model_posts", func(t *testing.T) {
		account := executionTestAccount(t, personalKind, personalScope)
		request := executionTestRequest(t, "gemini", account, "gemini-cancel-warm", true, nil)
		ctx, cancel := context.WithCancel(context.Background())
		var modelPosts atomic.Int32
		transport, err := NewHTTPTransport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch {
			case strings.Contains(r.URL.Path, "loadCodeAssist"):
				return response(http.StatusOK, `{"cloudaicompanionProject":"sentinel-project"}`), nil
			case strings.Contains(r.URL.Path, "fetchAvailableModels"):
				cancel()
				return nil, r.Context().Err()
			case strings.Contains(r.URL.Path, "streamGenerateContent"):
				modelPosts.Add(1)
				return response(http.StatusOK, toolTestFrame(`{"text":"unreachable"}`, "STOP")), nil
			default:
				return nil, fmt.Errorf("unexpected endpoint %s", r.URL.Path)
			}
		}))
		if err != nil {
			t.Fatal(err)
		}
		executor := executionTestExecutor(t, account, transport)
		failure := executor.Execute(ctx, account, request, func(app.ExecutionEvent) error { return nil })
		if fact, present := failure.Fact(); !present || fact != app.ExecutionFailureCancellation {
			t.Fatalf("fact=%q present=%t, want cancellation", fact, present)
		}
		if modelPosts.Load() != 0 {
			t.Fatalf("model posts=%d, want 0", modelPosts.Load())
		}
	})
}

type parsedExecutionWire struct {
	requestID    string
	sessionID    string
	hasLabels    bool
	cascadeID    string
	trajectoryID string
	stepOdd      int
	lastStepIdx  string
	labelReqID   string
}

func parseExecutionWireForTest(t *testing.T, body []byte) parsedExecutionWire {
	t.Helper()
	var env struct {
		RequestID string `json:"requestId"`
		Request   struct {
			SessionID string            `json:"sessionId"`
			Labels    map[string]string `json:"labels"`
		} `json:"request"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("unmarshal captured wire: %v", err)
	}
	if !validPersonalExecutionRequestID(env.RequestID) || !validPersonalExecutionSessionID(env.Request.SessionID) {
		t.Fatalf("invalid wire identity requestId=%q sessionId=%q", env.RequestID, env.Request.SessionID)
	}
	out := parsedExecutionWire{
		requestID: env.RequestID,
		sessionID: env.Request.SessionID,
		hasLabels: env.Request.Labels != nil,
	}
	if env.Request.Labels != nil {
		parts := strings.Split(strings.TrimPrefix(env.RequestID, "agent/"), "/")
		if len(parts) != 4 {
			t.Fatalf("Mode 1 requestId=%q malformed", env.RequestID)
		}
		step, err := strconv.Atoi(parts[3])
		if err != nil {
			t.Fatalf("parse step: %v", err)
		}
		out.cascadeID = env.Request.Labels["cascade_id"]
		out.trajectoryID = env.Request.Labels["trajectory_id"]
		out.stepOdd = step
		out.lastStepIdx = env.Request.Labels["last_step_index"]
		out.labelReqID = env.Request.Labels["request_id"]
		if parts[0] != out.cascadeID || parts[2] != out.trajectoryID {
			t.Fatalf("requestId/labels mismatch: requestId=%q labels=%+v", env.RequestID, env.Request.Labels)
		}
	}
	return out
}

func TestExecutorColdHotAndHotColdHotMultiTurnContinuation(t *testing.T) {
	const hotDiscovery = `{"models":{"gemini-transition":{"displayName":"Gemini Transition","apiProvider":"API_PROVIDER_GOOGLE_GEMINI","supportsThinking":true,"thinkingLevel":2,"model":"MODEL_GEMINI_TRANSITION"}},"agentModelSorts":[{"groups":[{"modelIds":["gemini-transition"]}]}]}`
	const coldDiscovery = `{"models":{},"agentModelSorts":[]}`

	t.Run("cold_to_hot_preserves_session_and_turn", func(t *testing.T) {
		account := executionTestAccount(t, personalKind, personalScope)
		base := executionTestRequest(t, "gemini", account, "gemini-transition", true, continuationTestTools(t))
		var warmMode atomic.Bool // false=cold, true=hot
		var bodies [][]byte
		transport, err := NewHTTPTransport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch {
			case strings.Contains(r.URL.Path, "loadCodeAssist"):
				return response(http.StatusOK, `{"cloudaicompanionProject":"sentinel-project"}`), nil
			case strings.Contains(r.URL.Path, "fetchAvailableModels"):
				if warmMode.Load() {
					return response(http.StatusOK, hotDiscovery), nil
				}
				return response(http.StatusOK, coldDiscovery), nil
			case strings.Contains(r.URL.Path, "streamGenerateContent"):
				b, _ := io.ReadAll(r.Body)
				bodies = append(bodies, b)
				if !bytes.Contains(b, []byte(`"functionResponse"`)) {
					return response(http.StatusOK, `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"lookup_weather","args":{"city":"Istanbul"}},"thoughtSignature":"SENTINEL_SIG"}]},"finishReason":"STOP"}]}}`+"\n\n"), nil
				}
				return response(http.StatusOK, toolTestFrame(`{"text":"done"}`, "STOP")), nil
			default:
				return nil, fmt.Errorf("unexpected endpoint %s", r.URL.Path)
			}
		}))
		if err != nil {
			t.Fatal(err)
		}
		executor := continuationTestExecutor(t, account, transport, &incrementingEntropy{}, func() time.Time { return executionTestNow })

		// Turn 0 runs cold (Mode 2).
		events0 := executeContinuationRequest(t, executor, account, base)
		calls0 := toolCallsFromEvents(t, events0)
		if len(calls0) != 1 {
			t.Fatalf("turn 0 calls=%d, want 1", len(calls0))
		}
		// Warm the account via Discover before Turn 1 so Turn 1 runs hot (Mode 1).
		warmMode.Store(true)
		if _, err := transport.fetchPersonalModels(context.Background(), account, []byte("SENTINEL_EXECUTION_ACCESS_TOKEN")); err != nil {
			t.Fatalf("fetchPersonalModels hot: %v", err)
		}
		req1 := continuationRequest(t, base, []app.ExecutionMessage{
			base.Messages()[0],
			assistantToolCallMessage(t, calls0),
			toolResultMessage(t, calls0, []string{"sunny"}),
		}, nil)
		_ = executeContinuationRequest(t, executor, account, req1)

		if len(bodies) != 2 {
			t.Fatalf("captured executions=%d want 2", len(bodies))
		}
		w0 := parseExecutionWireForTest(t, bodies[0])
		w1 := parseExecutionWireForTest(t, bodies[1])
		if w0.hasLabels || !w1.hasLabels {
			t.Fatalf("expected Mode 2 -> Mode 1 transition, got w0=%+v w1=%+v", w0, w1)
		}
		if w0.sessionID != w1.sessionID {
			t.Fatalf("sessionId changed across Cold->Hot: %q -> %q", w0.sessionID, w1.sessionID)
		}
		if w1.stepOdd != 3 || w1.lastStepIdx != "2" || !strings.HasSuffix(w1.labelReqID, "-1") {
			t.Fatalf("Cold->Hot turn progression mismatch: %+v", w1)
		}
	})

	t.Run("hot_to_cold_to_hot_preserves_full_identity", func(t *testing.T) {
		account := executionTestAccount(t, personalKind, personalScope)
		base := executionTestRequest(t, "gemini", account, "gemini-transition", true, continuationTestTools(t))
		var warmMode atomic.Bool
		warmMode.Store(true)
		var bodies [][]byte
		transport, err := NewHTTPTransport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch {
			case strings.Contains(r.URL.Path, "loadCodeAssist"):
				return response(http.StatusOK, `{"cloudaicompanionProject":"sentinel-project"}`), nil
			case strings.Contains(r.URL.Path, "fetchAvailableModels"):
				if warmMode.Load() {
					return response(http.StatusOK, hotDiscovery), nil
				}
				return response(http.StatusOK, coldDiscovery), nil
			case strings.Contains(r.URL.Path, "streamGenerateContent"):
				b, _ := io.ReadAll(r.Body)
				bodies = append(bodies, b)
				if len(bodies) <= 2 {
					return response(http.StatusOK, `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"lookup_weather","args":{"city":"Istanbul"}},"thoughtSignature":"SENTINEL_SIG"}]},"finishReason":"STOP"}]}}`+"\n\n"), nil
				}
				return response(http.StatusOK, toolTestFrame(`{"text":"done"}`, "STOP")), nil
			default:
				return nil, fmt.Errorf("unexpected endpoint %s", r.URL.Path)
			}
		}))
		if err != nil {
			t.Fatal(err)
		}
		executor := continuationTestExecutor(t, account, transport, &incrementingEntropy{}, func() time.Time { return executionTestNow })

		// Turn 0: Hot (Mode 1, step=1)
		events0 := executeContinuationRequest(t, executor, account, base)
		calls0 := toolCallsFromEvents(t, events0)

		// Drop metadata to cold before Turn 1.
		warmMode.Store(false)
		if _, err := transport.fetchPersonalModels(context.Background(), account, []byte("SENTINEL_EXECUTION_ACCESS_TOKEN")); err != nil {
			t.Fatalf("fetchPersonalModels cold: %v", err)
		}
		msgs1 := []app.ExecutionMessage{
			base.Messages()[0],
			assistantToolCallMessage(t, calls0),
			toolResultMessage(t, calls0, []string{"step1"}),
		}
		events1 := executeContinuationRequest(t, executor, account, continuationRequest(t, base, msgs1, nil))
		calls1 := toolCallsFromEvents(t, events1)

		// Restore hot metadata before Turn 2.
		warmMode.Store(true)
		if _, err := transport.fetchPersonalModels(context.Background(), account, []byte("SENTINEL_EXECUTION_ACCESS_TOKEN")); err != nil {
			t.Fatalf("fetchPersonalModels hot2: %v", err)
		}
		msgs2 := append(msgs1,
			assistantToolCallMessage(t, calls1),
			toolResultMessage(t, calls1, []string{"step2"}),
		)
		_ = executeContinuationRequest(t, executor, account, continuationRequest(t, base, msgs2, nil))

		if len(bodies) != 3 {
			t.Fatalf("captured executions=%d want 3", len(bodies))
		}
		w0 := parseExecutionWireForTest(t, bodies[0])
		w1 := parseExecutionWireForTest(t, bodies[1])
		w2 := parseExecutionWireForTest(t, bodies[2])
		if !w0.hasLabels || w1.hasLabels || !w2.hasLabels {
			t.Fatalf("expected Mode1->Mode2->Mode1, got w0=%+v w1=%+v w2=%+v", w0, w1, w2)
		}
		if w0.sessionID != w1.sessionID || w1.sessionID != w2.sessionID {
			t.Fatalf("sessionId drifted across Hot->Cold->Hot: %q %q %q", w0.sessionID, w1.sessionID, w2.sessionID)
		}
		if w0.cascadeID != w2.cascadeID || w0.trajectoryID != w2.trajectoryID {
			t.Fatalf("cascade/trajectory lost across Cold gap: w0=%+v w2=%+v", w0, w2)
		}
		if w0.stepOdd != 1 || w2.stepOdd != 5 || w2.lastStepIdx != "4" || w2.labelReqID != w2.trajectoryID+"-2" {
			t.Fatalf("Hot->Cold->Hot step progression mismatch: w0=%+v w2=%+v", w0, w2)
		}
	})
}

func TestExecutorDisjointForkMidEviction3StepAndConcurrentRace(t *testing.T) {
	const hotDiscovery = `{"models":{"gemini-fork":{"displayName":"Gemini Fork","apiProvider":"API_PROVIDER_GOOGLE_GEMINI","supportsThinking":true,"thinkingLevel":3,"model":"MODEL_GEMINI_FORK"}},"agentModelSorts":[{"groups":[{"modelIds":["gemini-fork"]}]}]}`

	t.Run("linear_3step_disjoint_fork_and_mid_eviction_fork", func(t *testing.T) {
		account := executionTestAccount(t, personalKind, personalScope)
		base := executionTestRequest(t, "gemini", account, "gemini-fork", true, continuationTestTools(t))
		var (
			mu       sync.Mutex
			bodies   [][]byte
			respMode string
		)
		transport, err := NewHTTPTransport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch {
			case strings.Contains(r.URL.Path, "loadCodeAssist"):
				return response(http.StatusOK, `{"cloudaicompanionProject":"sentinel-project"}`), nil
			case strings.Contains(r.URL.Path, "fetchAvailableModels"):
				return response(http.StatusOK, hotDiscovery), nil
			case strings.Contains(r.URL.Path, "streamGenerateContent"):
				b, _ := io.ReadAll(r.Body)
				mu.Lock()
				bodies = append(bodies, b)
				mode := respMode
				mu.Unlock()
				switch mode {
				case "two_calls":
					return response(http.StatusOK, `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"lookup_weather","args":{"city":"Istanbul"}},"thoughtSignature":"SIG_A"},{"functionCall":{"name":"lookup_time","args":{"city":"Istanbul"}}}]},"finishReason":"STOP"}]}}`+"\n\n"), nil
				case "one_call":
					return response(http.StatusOK, `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"lookup_weather","args":{"city":"Ankara"}},"thoughtSignature":"SIG_B"}]},"finishReason":"STOP"}]}}`+"\n\n"), nil
				default:
					return response(http.StatusOK, toolTestFrame(`{"text":"done"}`, "STOP")), nil
				}
			default:
				return nil, fmt.Errorf("unexpected endpoint %s", r.URL.Path)
			}
		}))
		if err != nil {
			t.Fatal(err)
		}
		executor := continuationTestExecutor(t, account, transport, &incrementingEntropy{}, func() time.Time { return executionTestNow })

		// Step 1 (turn=0): model emits two parallel calls [call_A, call_B] sharing one batch.
		mu.Lock()
		respMode = "two_calls"
		mu.Unlock()
		events0 := executeContinuationRequest(t, executor, account, base)
		calls0 := toolCallsFromEvents(t, events0)
		if len(calls0) != 2 {
			t.Fatalf("turn 0 calls=%d want 2", len(calls0))
		}
		callA, callB := calls0[0], calls0[1]

		// Step 2 linear (turn=1, step=3): continue with [call_A] only -> same trajectoryID, marks shared batch continued.
		mu.Lock()
		respMode = "one_call"
		mu.Unlock()
		branchAMsgs1 := []app.ExecutionMessage{
			base.Messages()[0],
			assistantToolCallMessage(t, []app.ToolCall{callA}),
			toolResultMessage(t, []app.ToolCall{callA}, []string{"weather_a"}),
		}
		eventsA1 := executeContinuationRequest(t, executor, account, continuationRequest(t, base, branchAMsgs1, nil))
		callsA1 := toolCallsFromEvents(t, eventsA1)
		if len(callsA1) != 1 {
			t.Fatalf("branch A turn 1 calls=%d want 1", len(callsA1))
		}

		// Step 3 linear (turn=2, step=5): multi-step currentTurn assistant messages -> last-match-wins picks callsA1 (turn=1 -> turn=2).
		mu.Lock()
		respMode = "stop"
		mu.Unlock()
		branchAMsgs2 := append(branchAMsgs1,
			assistantToolCallMessage(t, callsA1),
			toolResultMessage(t, callsA1, []string{"weather_a2"}),
		)
		_ = executeContinuationRequest(t, executor, account, continuationRequest(t, base, branchAMsgs2, nil))

		// Evict record[callA] while keeping record[callB] alive in LRU, then continue [callB]:
		// Because callA and callB shared one *continuationBatchState, branch B must still fork!
		executor.continuations.mu.Lock()
		if recA := executor.continuations.records[callA.ID()]; recA != nil {
			executor.continuations.removeLocked(recA.element)
		}
		executor.continuations.mu.Unlock()

		mu.Lock()
		respMode = "one_call"
		mu.Unlock()
		branchBMsgs1 := []app.ExecutionMessage{
			base.Messages()[0],
			assistantToolCallMessage(t, []app.ToolCall{callB}),
			toolResultMessage(t, []app.ToolCall{callB}, []string{"time_b"}),
		}
		eventsB1 := executeContinuationRequest(t, executor, account, continuationRequest(t, base, branchBMsgs1, nil))
		callsB1 := toolCallsFromEvents(t, eventsB1)
		if len(callsB1) != 1 {
			t.Fatalf("branch B turn 1 calls=%d want 1", len(callsB1))
		}

		// Post-fork step 3->5 on forked trajectory!
		mu.Lock()
		respMode = "stop"
		mu.Unlock()
		branchBMsgs2 := append(branchBMsgs1,
			assistantToolCallMessage(t, callsB1),
			toolResultMessage(t, callsB1, []string{"weather_b2"}),
		)
		_ = executeContinuationRequest(t, executor, account, continuationRequest(t, base, branchBMsgs2, nil))

		mu.Lock()
		captured := append([][]byte(nil), bodies...)
		mu.Unlock()
		if len(captured) != 5 {
			t.Fatalf("captured executions=%d want 5", len(captured))
		}
		w0 := parseExecutionWireForTest(t, captured[0])
		wA1 := parseExecutionWireForTest(t, captured[1])
		wA2 := parseExecutionWireForTest(t, captured[2])
		wB1 := parseExecutionWireForTest(t, captured[3])
		wB2 := parseExecutionWireForTest(t, captured[4])

		// Linear 1 -> 3 -> 5 on branch A.
		if w0.stepOdd != 1 || wA1.stepOdd != 3 || wA2.stepOdd != 5 {
			t.Fatalf("linear steps = %d->%d->%d, want 1->3->5", w0.stepOdd, wA1.stepOdd, wA2.stepOdd)
		}
		if w0.sessionID != wA1.sessionID || wA1.sessionID != wA2.sessionID ||
			w0.cascadeID != wA1.cascadeID || wA1.cascadeID != wA2.cascadeID ||
			w0.trajectoryID != wA1.trajectoryID || wA1.trajectoryID != wA2.trajectoryID {
			t.Fatalf("linear branch A identity changed: w0=%+v wA1=%+v wA2=%+v", w0, wA1, wA2)
		}

		// Disjoint branch B forked even after record[callA] eviction, keeping sessionId/cascadeId and getting fresh trajectoryId; then 3 -> 5 on forked trajectory!
		if wB1.stepOdd != 3 || wB2.stepOdd != 5 {
			t.Fatalf("forked branch B steps = %d->%d, want 3->5", wB1.stepOdd, wB2.stepOdd)
		}
		if wB1.sessionID != w0.sessionID || wB1.cascadeID != w0.cascadeID {
			t.Fatalf("forked branch B lost session/cascade: w0=%+v wB1=%+v", w0, wB1)
		}
		if wB1.trajectoryID == w0.trajectoryID {
			t.Fatalf("disjoint branch B failed to fork trajectoryID after record[callA] eviction: %q", wB1.trajectoryID)
		}
		if wB2.trajectoryID != wB1.trajectoryID || wB2.cascadeID != w0.cascadeID || wB2.sessionID != w0.sessionID {
			t.Fatalf("post-fork 3->5 drifted trajectory: wB1=%+v wB2=%+v", wB1, wB2)
		}
	})

	t.Run("concurrent_fork_race_unique_trajectories", func(t *testing.T) {
		account := executionTestAccount(t, personalKind, personalScope)
		base := executionTestRequest(t, "gemini", account, "gemini-fork", true, continuationTestTools(t))
		var (
			mu     sync.Mutex
			bodies [][]byte
		)
		transport, err := NewHTTPTransport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch {
			case strings.Contains(r.URL.Path, "loadCodeAssist"):
				return response(http.StatusOK, `{"cloudaicompanionProject":"sentinel-project"}`), nil
			case strings.Contains(r.URL.Path, "fetchAvailableModels"):
				return response(http.StatusOK, hotDiscovery), nil
			case strings.Contains(r.URL.Path, "streamGenerateContent"):
				b, _ := io.ReadAll(r.Body)
				mu.Lock()
				bodies = append(bodies, b)
				mu.Unlock()
				if !bytes.Contains(b, []byte(`"functionResponse"`)) {
					return response(http.StatusOK, `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"lookup_weather","args":{"city":"Istanbul"}},"thoughtSignature":"SIG_RACE"}]},"finishReason":"STOP"}]}}`+"\n\n"), nil
				}
				return response(http.StatusOK, toolTestFrame(`{"text":"done"}`, "STOP")), nil
			default:
				return nil, fmt.Errorf("unexpected endpoint %s", r.URL.Path)
			}
		}))
		if err != nil {
			t.Fatal(err)
		}
		executor := continuationTestExecutor(t, account, transport, &incrementingEntropy{}, func() time.Time { return executionTestNow })
		events0 := executeContinuationRequest(t, executor, account, base)
		calls0 := toolCallsFromEvents(t, events0)
		if len(calls0) != 1 {
			t.Fatalf("turn 0 calls=%d want 1", len(calls0))
		}
		followUp := continuationRequest(t, base, []app.ExecutionMessage{
			base.Messages()[0],
			assistantToolCallMessage(t, calls0),
			toolResultMessage(t, calls0, []string{"res"}),
		}, nil)

		const branches = 8
		var wg sync.WaitGroup
		for range branches {
			wg.Go(func() {
				_ = executeContinuationRequest(t, executor, account, followUp)
			})
		}
		wg.Wait()

		mu.Lock()
		captured := append([][]byte(nil), bodies...)
		mu.Unlock()
		if len(captured) != 1+branches {
			t.Fatalf("captured=%d want %d", len(captured), 1+branches)
		}
		w0 := parseExecutionWireForTest(t, captured[0])
		seenTraj := make(map[string]struct{}, branches)
		matchedOriginal := 0
		for i := 1; i < len(captured); i++ {
			w := parseExecutionWireForTest(t, captured[i])
			if w.stepOdd != 3 || w.sessionID != w0.sessionID || w.cascadeID != w0.cascadeID {
				t.Fatalf("branch %d identity mismatch: w=%+v w0=%+v", i, w, w0)
			}
			if w.trajectoryID == w0.trajectoryID {
				matchedOriginal++
			}
			seenTraj[w.trajectoryID] = struct{}{}
		}
		if matchedOriginal != 1 || len(seenTraj) != branches {
			t.Fatalf("concurrent fork uniqueness failed: matchedOriginal=%d uniqueTraj=%d want 1/%d", matchedOriginal, len(seenTraj), branches)
		}
	})
}
