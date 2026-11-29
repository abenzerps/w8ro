package googlegemini

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
)

// Note: router-internal wire projection and fake upstream continuation characterization;
// Public API definition does not verify or imply live Google Personal endpoint acceptance (live acceptance remains unverified).

func TestProjectGoogleToolSchemaOpenClawKeywords(t *testing.T) {
	t.Parallel()

	inputJSON := `{
		"$schema": "https://json-schema.org/draft/2020-12/schema",
		"type": "object",
		"properties": {
			"query": {
				"type": "string",
				"description": "Search query text",
				"minLength": 1,
				"maxLength": 400
			},
			"url": {
				"type": "string",
				"description": "Target fetch URL",
				"format": "uri"
			},
			"$schema": {
				"type": "string",
				"description": "Property named $schema"
			},
			"default": {
				"type": "integer",
				"description": "Property named default"
			},
			"minimum": {
				"type": "integer",
				"description": "Property named minimum"
			}
		},
		"required": ["query"]
	}`

	toolSchema, err := app.NewToolSchema([]byte(inputJSON))
	if err != nil {
		t.Fatalf("app.NewToolSchema failed: %v", err)
	}

	// 1. Verify accepted keywords and values are preserved in normalized schema
	normJSON := string(toolSchema.JSON())
	for _, expected := range []string{
		`"$schema":"https://json-schema.org/draft/2020-12/schema"`,
		`"minLength":1`,
		`"maxLength":400`,
		`"format":"uri"`,
	} {
		if !strings.Contains(normJSON, expected) {
			t.Errorf("normalized schema missing %q: %s", expected, normJSON)
		}
	}

	// 2. Project to Google parameters schema
	projectedBytes, err := projectGoogleToolSchema(toolSchema.JSON())
	if err != nil {
		t.Fatalf("projectGoogleToolSchema failed: %v", err)
	}

	var projected map[string]any
	if err := json.Unmarshal(projectedBytes, &projected); err != nil {
		t.Fatalf("json.Unmarshal failed: %v", err)
	}

	// Assert root $schema is stripped
	if _, present := projected["$schema"]; present {
		t.Errorf("expected root $schema to be stripped in Google projection, but was present: %v", projected["$schema"])
	}

	// Assert properties map contains all properties, including those named $schema, default, minimum
	props, ok := projected["properties"].(map[string]any)
	if !ok {
		t.Fatalf("projected schema missing properties: %v", projected)
	}
	for _, propName := range []string{"query", "url", "$schema", "default", "minimum"} {
		if _, present := props[propName]; !present {
			t.Errorf("expected property %q to be preserved in properties map, but was missing", propName)
		}
	}

	// Assert minLength and maxLength are preserved as integer json.Number
	queryProp, ok := props["query"].(map[string]any)
	if !ok {
		t.Fatalf("missing properties.query: %v", props)
	}
	minLen, hasMinLen := queryProp["minLength"]
	if !hasMinLen {
		t.Errorf("missing minLength on query")
	} else if fmt.Sprintf("%v", minLen) != "1" {
		t.Errorf("expected minLength 1, got %v", minLen)
	}
	maxLen, hasMaxLen := queryProp["maxLength"]
	if !hasMaxLen {
		t.Errorf("missing maxLength on query")
	} else if fmt.Sprintf("%v", maxLen) != "400" {
		t.Errorf("expected maxLength 400, got %v", maxLen)
	}

	// Assert format is preserved as string
	urlProp, ok := props["url"].(map[string]any)
	if !ok {
		t.Fatalf("missing properties.url: %v", props)
	}
	formatVal, hasFormat := urlProp["format"]
	if !hasFormat || formatVal != "uri" {
		t.Errorf("expected format uri, got %v", formatVal)
	}

	// 3. Verify translation retains hyphenated tool name in googleExecutionTool
	hyphenToolName, err := app.ParseToolName("sentinel-mcp__sentinel_tool")
	if err != nil {
		t.Fatalf("ParseToolName failed for hyphenated name: %v", err)
	}
	decl, err := app.NewToolDeclaration(hyphenToolName, "Sentinel MCP Tool", toolSchema)
	if err != nil {
		t.Fatalf("NewToolDeclaration failed: %v", err)
	}

	account := executionTestAccount(t, personalKind, personalScope)
	req := executionTestRequest(
		t, "gemini", account, "publishers/google/models/gemini-continuation", true, []app.ToolDeclaration{decl},
	)
	store, err := newSignatureStore(func() time.Time { return executionTestNow }, &incrementingEntropy{})
	if err != nil {
		t.Fatalf("newSignatureStore failed: %v", err)
	}
	body, _, err := translateExecutionRequest(req, account, store)
	if err != nil {
		t.Fatalf("translateExecutionRequest failed: %v", err)
	}
	var translatedReq googleExecutionRequest
	if err := json.Unmarshal(body, &translatedReq); err != nil {
		t.Fatalf("unmarshal translated body failed: %v", err)
	}
	if len(translatedReq.Tools) != 1 || len(translatedReq.Tools[0].FunctionDeclarations) != 1 {
		t.Fatalf("translated tools count mismatch: %+v", translatedReq.Tools)
	}
	fnDecl := translatedReq.Tools[0].FunctionDeclarations[0]
	if fnDecl.Name != "sentinel-mcp__sentinel_tool" {
		t.Fatalf("function declaration name mismatch: got %q, want %q", fnDecl.Name, "sentinel-mcp__sentinel_tool")
	}
	if !bytes.Contains(fnDecl.Parameters, []byte(`"minLength":1`)) ||
		!bytes.Contains(fnDecl.Parameters, []byte(`"maxLength":400`)) ||
		!bytes.Contains(fnDecl.Parameters, []byte(`"format":"uri"`)) {
		t.Fatalf("function declaration parameters missing expected keywords: %s", string(fnDecl.Parameters))
	}
	if bytes.Contains(fnDecl.Parameters, []byte(`"https://json-schema.org/draft/2020-12/schema"`)) {
		t.Fatalf("function declaration parameters leaked root $schema: %s", string(fnDecl.Parameters))
	}
}

func TestExecutorOpenClawHyphenToolCallAndContinuation(t *testing.T) {
	account := executionTestAccount(t, personalKind, personalScope)

	hyphenToolName, err := app.ParseToolName("sentinel-mcp__sentinel_tool")
	if err != nil {
		t.Fatalf("ParseToolName failed: %v", err)
	}
	schema, err := app.NewToolSchema([]byte(`{
		"$schema": "https://json-schema.org/draft/2020-12/schema",
		"type": "object",
		"properties": {
			"query": {"type": "string", "minLength": 1, "maxLength": 400}
		},
		"required": ["query"]
	}`))
	if err != nil {
		t.Fatalf("NewToolSchema failed: %v", err)
	}
	decl, err := app.NewToolDeclaration(hyphenToolName, "Sentinel Tool", schema)
	if err != nil {
		t.Fatalf("NewToolDeclaration failed: %v", err)
	}
	tools := []app.ToolDeclaration{decl}

	initial := executionTestRequest(
		t, "gemini", account, "publishers/google/models/gemini-continuation", true, tools,
	)

	responses := []string{
		"data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[" +
			"{\"functionCall\":{\"name\":\"sentinel-mcp__sentinel_tool\",\"args\":{\"query\":\"weather in Istanbul\"}},\"thoughtSignature\":\"SENTINEL_MCP_SIG\"}" +
			"]},\"finishReason\":\"STOP\"}]}\n\n",
		"data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"Final continuation answer with fake MCP.\"}]},\"finishReason\":\"STOP\"}]}\n\n",
	}

	var requestBodies [][]byte
	calls := 0
	transport, err := NewHTTPTransport(personalProjectRoundTrip(func(request *http.Request) (*http.Response, error) {
		if calls >= len(responses) {
			t.Fatal("unexpected continuation provider call")
		}
		body, readErr := io.ReadAll(request.Body)
		if readErr != nil {
			t.Fatal(readErr)
		}
		requestBodies = append(requestBodies, body)
		result := response(http.StatusOK, responses[calls])
		calls++
		return result, nil
	}))
	if err != nil {
		t.Fatal(err)
	}

	executor := continuationTestExecutor(t, account, transport, &incrementingEntropy{}, func() time.Time {
		return executionTestNow
	})

	// Leg 1: Model emits tool call with hyphenated name
	firstEvents := executeContinuationRequest(t, executor, account, initial)
	firstCalls := toolCallsFromEvents(t, firstEvents)
	if len(firstCalls) != 1 || firstCalls[0].Name().String() != "sentinel-mcp__sentinel_tool" {
		t.Fatalf("hyphenated tool-call mismatch: got %+v", firstCalls)
	}
	if reason := finishFromEvents(t, firstEvents); reason != app.ExecutionFinishToolCalls {
		t.Fatalf("tool-call finish reason = %q, want %q", reason, app.ExecutionFinishToolCalls)
	}

	// Verify continuation store recorded binding
	firstSnapshot, found := executor.continuations.lookup(firstCalls[0].ID())
	if !found {
		t.Fatal("continuation hint missing")
	}
	firstSnapshot.dispose()

	// Leg 2: Client provides tool response and continues
	user := initial.Messages()[0]
	assistantMsg := assistantToolCallMessage(t, firstCalls)
	resultMsg := toolResultMessage(t, firstCalls, []string{`{"temperature":"22C"}`})
	secondRequest := continuationRequest(t, initial, []app.ExecutionMessage{
		user, assistantMsg, resultMsg,
	}, &account.ID)

	secondEvents := executeContinuationRequest(t, executor, account, secondRequest)
	if text, ok := secondEvents[0].Content(); !ok || text != "Final continuation answer with fake MCP." ||
		finishFromEvents(t, secondEvents) != app.ExecutionFinishStop {
		t.Fatalf("final continuation response mismatch: %+v", secondEvents)
	}

	// Assert outbound request shape on wire has exact functionCall, thoughtSignature and functionResponse
	assertInjectedContinuationRequest(t, requestBodies[1], []string{
		firstCalls[0].ID(),
	}, []string{
		"SENTINEL_MCP_SIG",
	}, []continuationEnvelopePart{
		{kind: "call", name: "sentinel-mcp__sentinel_tool"},
		{kind: "response", name: "sentinel-mcp__sentinel_tool", result: `{"temperature":"22C"}`},
	})
}

func TestExecutorOpenClawNegativeToolCallPaths(t *testing.T) {
	account := executionTestAccount(t, personalKind, personalScope)

	hyphenToolName, err := app.ParseToolName("sentinel-mcp__sentinel_tool")
	if err != nil {
		t.Fatalf("ParseToolName failed: %v", err)
	}
	schema, _ := app.NewToolSchema([]byte(`{"type":"object","properties":{"q":{"type":"string"}}}`))
	decl, _ := app.NewToolDeclaration(hyphenToolName, "Sentinel Tool", schema)
	tools := []app.ToolDeclaration{decl}

	initial := executionTestRequest(
		t, "gemini", account, "publishers/google/models/gemini-continuation", true, tools,
	)

	t.Run("valid syntax but undeclared upstream tool name", func(t *testing.T) {
		transport, err := NewHTTPTransport(personalProjectRoundTrip(func(request *http.Request) (*http.Response, error) {
			respBody := "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[" +
				"{\"functionCall\":{\"name\":\"undeclared-tool\",\"args\":{}},\"thoughtSignature\":\"SIG\"}" +
				"]},\"finishReason\":\"STOP\"}]}\n\n"
			return response(http.StatusOK, respBody), nil
		}))
		if err != nil {
			t.Fatal(err)
		}
		executor := continuationTestExecutor(t, account, transport, &incrementingEntropy{}, func() time.Time {
			return executionTestNow
		})
		failure := executor.Execute(context.Background(), account, initial, func(event app.ExecutionEvent) error {
			return nil
		})
		fact, present := failure.Fact()
		if !present || fact != app.ExecutionFailureAmbiguousTransport {
			t.Fatalf("expected ambiguous_transport for undeclared upstream tool, got present=%v fact=%q", present, fact)
		}
	})

	t.Run("malformed upstream tool name", func(t *testing.T) {
		transport, err := NewHTTPTransport(personalProjectRoundTrip(func(request *http.Request) (*http.Response, error) {
			respBody := "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[" +
				"{\"functionCall\":{\"name\":\"-malformed-name\",\"args\":{}},\"thoughtSignature\":\"SIG\"}" +
				"]},\"finishReason\":\"STOP\"}]}\n\n"
			return response(http.StatusOK, respBody), nil
		}))
		if err != nil {
			t.Fatal(err)
		}
		executor := continuationTestExecutor(t, account, transport, &incrementingEntropy{}, func() time.Time {
			return executionTestNow
		})
		failure := executor.Execute(context.Background(), account, initial, func(event app.ExecutionEvent) error {
			return nil
		})
		fact, present := failure.Fact()
		if !present || fact != app.ExecutionFailureAmbiguousTransport {
			t.Fatalf("expected ambiguous_transport for malformed upstream tool name, got present=%v fact=%q", present, fact)
		}
	})

	t.Run("invalid client replay with altered tool name", func(t *testing.T) {
		// Successful leg 1
		transport, err := NewHTTPTransport(personalProjectRoundTrip(func(request *http.Request) (*http.Response, error) {
			respBody := "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[" +
				"{\"functionCall\":{\"name\":\"sentinel-mcp__sentinel_tool\",\"args\":{\"q\":\"1\"}},\"thoughtSignature\":\"SIG\"}" +
				"]},\"finishReason\":\"STOP\"}]}\n\n"
			return response(http.StatusOK, respBody), nil
		}))
		if err != nil {
			t.Fatal(err)
		}
		executor := continuationTestExecutor(t, account, transport, &incrementingEntropy{}, func() time.Time {
			return executionTestNow
		})
		events := executeContinuationRequest(t, executor, account, initial)
		calls := toolCallsFromEvents(t, events)
		if len(calls) != 1 {
			t.Fatalf("expected 1 call, got %d", len(calls))
		}

		// Replay under mutated tool name
		user := initial.Messages()[0]
		otherName, _ := app.ParseToolName("other_tool")
		mutatedCall, _ := app.NewToolCall(calls[0].ID(), otherName, calls[0].Arguments())
		assistantMsg := assistantToolCallMessage(t, []app.ToolCall{mutatedCall})
		resultMsg := toolResultMessage(t, calls, []string{`{"res":1}`})

		replayReq := continuationRequest(t, initial, []app.ExecutionMessage{
			user, assistantMsg, resultMsg,
		}, &account.ID)

		failure := executor.Execute(context.Background(), account, replayReq, func(event app.ExecutionEvent) error {
			return nil
		})
		fact, present := failure.Fact()
		if !present || fact != app.ExecutionFailureInvalidRequest {
			t.Fatalf("expected invalid_request on replay mismatch, got present=%v fact=%q", present, fact)
		}
	})
}
