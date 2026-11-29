package googlegemini

import (
	"bytes"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
)

// Test #1 (Primary): Key order drift between store minting and client replay.
func TestContinuationToleratesArgumentKeyOrderDrift(t *testing.T) {
	account := executionTestAccount(t, personalKind, personalScope)
	tools := continuationTestTools(t)
	base := executionTestRequest(t, "gemini", account, "gemini-3.6-flash-low", true, tools)

	sysContent, err := app.NewTextExecutionContent("You are a helpful assistant.")
	if err != nil {
		t.Fatal(err)
	}
	sysMsg, err := app.NewExecutionMessage(app.ExecutionRoleSystem, []app.ExecutionContent{sysContent})
	if err != nil {
		t.Fatal(err)
	}

	userContent, err := app.NewTextExecutionContent("What is the weather in Berlin?")
	if err != nil {
		t.Fatal(err)
	}
	userMsg, err := app.NewExecutionMessage(app.ExecutionRoleUser, []app.ExecutionContent{userContent})
	if err != nil {
		t.Fatal(err)
	}

	toolName, err := app.ParseToolName("tool_call")
	if err != nil {
		t.Fatal(err)
	}

	// Fixture A: ASCII / two keys
	// mint args (Google's default name-first order):
	mintArgs := []byte(`{"name":"mcp__web_tools__web_search","arguments":{"query":"weather in Berlin current"}}`)
	// replay args (Hermes exact dump bytes, arguments-first order):
	replayArgs := []byte(`{"arguments":{"query":"weather in Berlin current"},"name":"mcp__web_tools__web_search"}`)

	store, err := newSignatureStore(func() time.Time { return executionTestNow }, &incrementingEntropy{})
	if err != nil {
		t.Fatal(err)
	}
	binding := continuationBinding{accountID: account.ID, upstream: base.Model().Variant().UpstreamExecutionModelID()}
	publicIDs, err := store.putBatch([]continuationPut{{
		binding:        binding,
		name:           toolName.String(),
		arguments:      mintArgs,
		signature:      []byte(`"SENTINEL_STORED_SIGNATURE"`),
		upstreamCallID: []byte(`"upstream_call_1"`),
	}})
	if err != nil || len(publicIDs) != 1 {
		t.Fatalf("putBatch failed: %v", err)
	}
	callID := publicIDs[0]

	replayArguments, err := app.NewToolArguments(replayArgs)
	if err != nil {
		t.Fatal(err)
	}
	call, err := app.NewToolCall(callID, toolName, replayArguments)
	if err != nil {
		t.Fatal(err)
	}
	assistantMsg := assistantToolCallMessage(t, []app.ToolCall{call})
	toolMsg := toolResultMessage(t, []app.ToolCall{call}, []string{`{"result":"sunny"}`})

	messages := []app.ExecutionMessage{sysMsg, userMsg, assistantMsg, toolMsg}
	request := continuationRequest(t, base, messages, &account.ID)

	translated, _, err := translateExecutionRequest(request, account, store)
	defer clear(translated)
	if err != nil {
		t.Fatalf("continuation translation failed with key-order drift: want err == nil, got %v", err)
	}
	if !bytes.Contains(translated, []byte(`"thoughtSignature":"SENTINEL_STORED_SIGNATURE"`)) {
		t.Fatal("canonical digest did not retain real signature")
	}
}

// Test #2: Unicode escape drift (UTF-8 vs \uXXXX) with identical key order.
func TestContinuationToleratesArgumentUnicodeEscapeDrift(t *testing.T) {
	account := executionTestAccount(t, personalKind, personalScope)
	tools := continuationTestTools(t)
	base := executionTestRequest(t, "gemini", account, "gemini-3.6-flash-low", true, tools)

	sysContent, err := app.NewTextExecutionContent("You are a helpful assistant.")
	if err != nil {
		t.Fatal(err)
	}
	sysMsg, err := app.NewExecutionMessage(app.ExecutionRoleSystem, []app.ExecutionContent{sysContent})
	if err != nil {
		t.Fatal(err)
	}

	userContent, err := app.NewTextExecutionContent("What is the weather in Zürich and Łódź?")
	if err != nil {
		t.Fatal(err)
	}
	userMsg, err := app.NewExecutionMessage(app.ExecutionRoleUser, []app.ExecutionContent{userContent})
	if err != nil {
		t.Fatal(err)
	}

	toolName, err := app.ParseToolName("tool_call")
	if err != nil {
		t.Fatal(err)
	}

	// Fixture B (escape-only axis): name-first order for both, but mint has raw UTF-8 and replay has \uXXXX escapes.
	mintArgs := []byte(`{"name":"mcp__web_tools__web_search","arguments":{"query":"weather in Zürich and Łódź café"}}`)
	replayArgs := []byte(`{"name":"mcp__web_tools__web_search","arguments":{"query":"weather in Z\u00fcrich and \u0141\u00f3d\u017a caf\u00e9"}}`)

	store, err := newSignatureStore(func() time.Time { return executionTestNow }, &incrementingEntropy{})
	if err != nil {
		t.Fatal(err)
	}
	binding := continuationBinding{accountID: account.ID, upstream: base.Model().Variant().UpstreamExecutionModelID()}
	publicIDs, err := store.putBatch([]continuationPut{{
		binding:        binding,
		name:           toolName.String(),
		arguments:      mintArgs,
		signature:      []byte(`"SENTINEL_STORED_SIGNATURE"`),
		upstreamCallID: []byte(`"upstream_call_1"`),
	}})
	if err != nil || len(publicIDs) != 1 {
		t.Fatalf("putBatch failed: %v", err)
	}
	callID := publicIDs[0]

	replayArguments, err := app.NewToolArguments(replayArgs)
	if err != nil {
		t.Fatal(err)
	}
	call, err := app.NewToolCall(callID, toolName, replayArguments)
	if err != nil {
		t.Fatal(err)
	}
	assistantMsg := assistantToolCallMessage(t, []app.ToolCall{call})
	toolMsg := toolResultMessage(t, []app.ToolCall{call}, []string{`{"result":"cloudy"}`})

	messages := []app.ExecutionMessage{sysMsg, userMsg, assistantMsg, toolMsg}
	request := continuationRequest(t, base, messages, &account.ID)

	translated, _, err := translateExecutionRequest(request, account, store)
	defer clear(translated)
	if err != nil {
		t.Fatalf("continuation translation failed with unicode escape drift: want err == nil, got %v", err)
	}
	if !bytes.Contains(translated, []byte(`"thoughtSignature":"SENTINEL_STORED_SIGNATURE"`)) {
		t.Fatal("canonical digest did not retain real signature")
	}
}

// Test #3: Combined key-order and unicode-escape drift (observed request shape).
func TestContinuationToleratesCombinedKeyOrderAndEscapeDrift(t *testing.T) {
	account := executionTestAccount(t, personalKind, personalScope)
	tools := continuationTestTools(t)
	base := executionTestRequest(t, "gemini", account, "gemini-3.6-flash-low", true, tools)

	sysContent, err := app.NewTextExecutionContent("You are a helpful assistant.")
	if err != nil {
		t.Fatal(err)
	}
	sysMsg, err := app.NewExecutionMessage(app.ExecutionRoleSystem, []app.ExecutionContent{sysContent})
	if err != nil {
		t.Fatal(err)
	}

	userContent, err := app.NewTextExecutionContent("What is the weather in Zürich and Łódź?")
	if err != nil {
		t.Fatal(err)
	}
	userMsg, err := app.NewExecutionMessage(app.ExecutionRoleUser, []app.ExecutionContent{userContent})
	if err != nil {
		t.Fatal(err)
	}

	toolName, err := app.ParseToolName("tool_call")
	if err != nil {
		t.Fatal(err)
	}

	// Fixture B (full): mint raw UTF-8 name-first, replay \uXXXX arguments-first.
	mintArgs := []byte(`{"name":"mcp__web_tools__web_search","arguments":{"query":"weather in Zürich and Łódź café"}}`)
	replayArgs := []byte(`{"arguments":{"query":"weather in Z\u00fcrich and \u0141\u00f3d\u017a caf\u00e9"},"name":"mcp__web_tools__web_search"}`)

	store, err := newSignatureStore(func() time.Time { return executionTestNow }, &incrementingEntropy{})
	if err != nil {
		t.Fatal(err)
	}
	binding := continuationBinding{accountID: account.ID, upstream: base.Model().Variant().UpstreamExecutionModelID()}
	publicIDs, err := store.putBatch([]continuationPut{{
		binding:        binding,
		name:           toolName.String(),
		arguments:      mintArgs,
		signature:      []byte(`"SENTINEL_STORED_SIGNATURE"`),
		upstreamCallID: []byte(`"upstream_call_1"`),
	}})
	if err != nil || len(publicIDs) != 1 {
		t.Fatalf("putBatch failed: %v", err)
	}
	callID := publicIDs[0]

	replayArguments, err := app.NewToolArguments(replayArgs)
	if err != nil {
		t.Fatal(err)
	}
	call, err := app.NewToolCall(callID, toolName, replayArguments)
	if err != nil {
		t.Fatal(err)
	}
	assistantMsg := assistantToolCallMessage(t, []app.ToolCall{call})
	toolMsg := toolResultMessage(t, []app.ToolCall{call}, []string{`{"result":"cloudy"}`})

	messages := []app.ExecutionMessage{sysMsg, userMsg, assistantMsg, toolMsg}
	request := continuationRequest(t, base, messages, &account.ID)

	translated, _, err := translateExecutionRequest(request, account, store)
	defer clear(translated)
	if err != nil {
		t.Fatalf("continuation translation failed with combined key-order and escape drift: want err == nil, got %v", err)
	}
	if !bytes.Contains(translated, []byte(`"thoughtSignature":"SENTINEL_STORED_SIGNATURE"`)) {
		t.Fatal("canonical digest did not retain real signature")
	}
}

// Test #4: Single-key arguments unchanged (regression guard for tool_describe path).
func TestContinuationSingleKeyArgumentsUnchanged(t *testing.T) {
	account := executionTestAccount(t, personalKind, personalScope)
	tools := continuationTestTools(t)
	base := executionTestRequest(t, "gemini", account, "gemini-3.6-flash-low", true, tools)

	sysContent, err := app.NewTextExecutionContent("You are a helpful assistant.")
	if err != nil {
		t.Fatal(err)
	}
	sysMsg, err := app.NewExecutionMessage(app.ExecutionRoleSystem, []app.ExecutionContent{sysContent})
	if err != nil {
		t.Fatal(err)
	}

	userContent, err := app.NewTextExecutionContent("Describe search tool.")
	if err != nil {
		t.Fatal(err)
	}
	userMsg, err := app.NewExecutionMessage(app.ExecutionRoleUser, []app.ExecutionContent{userContent})
	if err != nil {
		t.Fatal(err)
	}

	toolName, err := app.ParseToolName("tool_describe")
	if err != nil {
		t.Fatal(err)
	}

	// Fixture C: single-key arguments, identical in mint and replay.
	mintArgs := []byte(`{"name":"mcp__web_tools__web_search"}`)
	replayArgs := []byte(`{"name":"mcp__web_tools__web_search"}`)

	store, err := newSignatureStore(func() time.Time { return executionTestNow }, &incrementingEntropy{})
	if err != nil {
		t.Fatal(err)
	}
	binding := continuationBinding{accountID: account.ID, upstream: base.Model().Variant().UpstreamExecutionModelID()}
	publicIDs, err := store.putBatch([]continuationPut{{
		binding:        binding,
		name:           toolName.String(),
		arguments:      mintArgs,
		signature:      []byte(`"SENTINEL_STORED_SIGNATURE"`),
		upstreamCallID: []byte(`"upstream_call_1"`),
	}})
	if err != nil || len(publicIDs) != 1 {
		t.Fatalf("putBatch failed: %v", err)
	}
	callID := publicIDs[0]

	replayArguments, err := app.NewToolArguments(replayArgs)
	if err != nil {
		t.Fatal(err)
	}
	call, err := app.NewToolCall(callID, toolName, replayArguments)
	if err != nil {
		t.Fatal(err)
	}
	assistantMsg := assistantToolCallMessage(t, []app.ToolCall{call})
	toolMsg := toolResultMessage(t, []app.ToolCall{call}, []string{`{"description":"search web"}`})

	messages := []app.ExecutionMessage{sysMsg, userMsg, assistantMsg, toolMsg}
	request := continuationRequest(t, base, messages, &account.ID)

	translated, _, err := translateExecutionRequest(request, account, store)
	defer clear(translated)
	if err != nil {
		t.Fatalf("single-key continuation translation failed: want err == nil, got %v", err)
	}
	if !bytes.Contains(translated, []byte(`"thoughtSignature":"SENTINEL_STORED_SIGNATURE"`)) {
		t.Fatal("canonical digest did not retain real signature")
	}
}

// Test #5: Semantic argument difference remains rejected (fail-closed boundary).
func TestContinuationSemanticArgumentDifferenceUsesFallback(t *testing.T) {
	account := executionTestAccount(t, personalKind, personalScope)
	tools := continuationTestTools(t)
	base := executionTestRequest(t, "gemini", account, "gemini-3.6-flash-low", true, tools)

	mintArgs := []byte(`{"name":"mcp__web_tools__web_search","arguments":{"query":"weather in Berlin current"}}`)

	cases := []struct {
		name       string
		mint       []byte
		replay     []byte
		toolName   string
		extraCheck bool
	}{
		{
			name:     "different_value",
			mint:     mintArgs,
			replay:   []byte(`{"arguments":{"query":"weather in Munich current"},"name":"mcp__web_tools__web_search"}`),
			toolName: "tool_call",
		},
		{
			name:     "added_key",
			mint:     mintArgs,
			replay:   []byte(`{"arguments":{"query":"weather in Berlin current"},"name":"mcp__web_tools__web_search","extra":1}`),
			toolName: "tool_call",
		},
		{
			name:     "missing_key",
			mint:     mintArgs,
			replay:   []byte(`{"arguments":{"query":"weather in Berlin current"}}`),
			toolName: "tool_call",
		},
		{
			name:     "different_array_order",
			mint:     []byte(`{"name":"x","arguments":{"tags":["a","b"]}}`),
			replay:   []byte(`{"arguments":{"tags":["b","a"]},"name":"x"}`),
			toolName: "tool_call",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store, err := newSignatureStore(func() time.Time { return executionTestNow }, &incrementingEntropy{})
			if err != nil {
				t.Fatal(err)
			}
			binding := continuationBinding{accountID: account.ID, upstream: base.Model().Variant().UpstreamExecutionModelID()}
			tName, err := app.ParseToolName(tc.toolName)
			if err != nil {
				t.Fatal(err)
			}
			publicIDs, err := store.putBatch([]continuationPut{{
				binding:        binding,
				name:           tName.String(),
				arguments:      tc.mint,
				signature:      []byte(`"SENTINEL_STORED_SIGNATURE"`),
				upstreamCallID: []byte(`"upstream_call_1"`),
			}})
			if err != nil || len(publicIDs) != 1 {
				t.Fatalf("putBatch failed: %v", err)
			}
			callID := publicIDs[0]

			replayArguments, err := app.NewToolArguments(tc.replay)
			if err != nil {
				t.Fatal(err)
			}
			call, err := app.NewToolCall(callID, tName, replayArguments)
			if err != nil {
				t.Fatal(err)
			}
			assistantMsg := assistantToolCallMessage(t, []app.ToolCall{call})
			toolMsg := toolResultMessage(t, []app.ToolCall{call}, []string{`{"result":"ok"}`})

			messages := []app.ExecutionMessage{assistantMsg, toolMsg}
			request := continuationRequest(t, base, messages, &account.ID)

			translated, _, err := translateExecutionRequest(request, account, store)
			defer clear(translated)
			if err != nil || !bytes.Contains(translated, []byte(`"thoughtSignature":"skip_thought_signature_validator"`)) || bytes.Contains(translated, []byte("SENTINEL_STORED_SIGNATURE")) {
				t.Fatalf("digest mismatch did not select fallback: %v", err)
			}
		})
	}
}

// Test #6: Number literal drift (1 vs 1.0) remains rejected.
func TestContinuationNumberLiteralDriftUsesFallback(t *testing.T) {
	// Intentional UseNumber behavior: decodeStrictJSON preserves number literal text (1 vs 1.0); do not normalize.
	account := executionTestAccount(t, personalKind, personalScope)
	tools := continuationTestTools(t)
	base := executionTestRequest(t, "gemini", account, "gemini-3.6-flash-low", true, tools)

	toolName, err := app.ParseToolName("tool_call")
	if err != nil {
		t.Fatal(err)
	}

	mintArgs := []byte(`{"arguments":{"n":1},"name":"x"}`)
	replayArgs := []byte(`{"arguments":{"n":1.0},"name":"x"}`)

	store, err := newSignatureStore(func() time.Time { return executionTestNow }, &incrementingEntropy{})
	if err != nil {
		t.Fatal(err)
	}
	binding := continuationBinding{accountID: account.ID, upstream: base.Model().Variant().UpstreamExecutionModelID()}
	publicIDs, err := store.putBatch([]continuationPut{{
		binding:        binding,
		name:           toolName.String(),
		arguments:      mintArgs,
		signature:      []byte(`"SENTINEL_STORED_SIGNATURE"`),
		upstreamCallID: []byte(`"upstream_call_1"`),
	}})
	if err != nil || len(publicIDs) != 1 {
		t.Fatalf("putBatch failed: %v", err)
	}
	callID := publicIDs[0]

	replayArguments, err := app.NewToolArguments(replayArgs)
	if err != nil {
		t.Fatal(err)
	}
	call, err := app.NewToolCall(callID, toolName, replayArguments)
	if err != nil {
		t.Fatal(err)
	}
	assistantMsg := assistantToolCallMessage(t, []app.ToolCall{call})
	toolMsg := toolResultMessage(t, []app.ToolCall{call}, []string{`{"result":"ok"}`})

	messages := []app.ExecutionMessage{assistantMsg, toolMsg}
	request := continuationRequest(t, base, messages, &account.ID)

	translated, _, err := translateExecutionRequest(request, account, store)
	defer clear(translated)
	if err != nil || !bytes.Contains(translated, []byte(`"thoughtSignature":"skip_thought_signature_validator"`)) || bytes.Contains(translated, []byte("SENTINEL_STORED_SIGNATURE")) {
		t.Fatalf("digest mismatch did not select fallback: %v", err)
	}
}
