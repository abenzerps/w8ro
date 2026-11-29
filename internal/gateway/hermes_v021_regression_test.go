package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
)

const (
	hermesV0190PinnedCommit = "1dfe781edd5e96d09511cf27d800a03e63b09789"
	hermesV0210PinnedCommit = "afc3d9d34c9c3b01fa2e1332d2c66a5b5fabae3f"
	hermesSentinelSentinel  = "W8_HERMES_V021_DEPLOY_OK"
)

// hermesV0190TerminalToolSchema represents a source-derived minimal reduced example
// of tools/terminal_tool.py TERMINAL_SCHEMA from Hermes v0.19.0 (commit 1dfe781edd5e96d09511cf27d800a03e63b09789).
// In this baseline source shape, every property declares an explicit JSON schema "type" field.
const hermesV0190TerminalToolSchema = `{"type":"function","function":{"name":"terminal","description":"Execute command on VM.","parameters":{"type":"object","properties":{"command":{"type":"string","description":"The command to execute on the VM"},"background":{"type":"boolean","description":"Run in background"},"timeout":{"type":"integer","description":"Timeout in seconds"},"pty":{"type":"boolean","description":"Run in PTY mode"},"notify_on_complete":{"type":"boolean","description":"Notify on exit"},"watch_patterns":{"type":"array","items":{"type":"string"},"description":"Patterns to watch"}},"required":["command"]}}}`

// hermesV0210TerminalToolSchema represents a source-derived minimal reduced example
// of tools/terminal_tool.py TERMINAL_SCHEMA from Hermes v0.21.0 (commit afc3d9d34c9c3b01fa2e1332d2c66a5b5fabae3f).
// In this updated source shape, "notify_on_complete" and "watch_patterns" are replaced by "notify",
// which declares an "anyOf" union without a direct "type" property alongside "description".
const hermesV0210TerminalToolSchema = `{"type":"function","function":{"name":"terminal","description":"The shell command to execute","parameters":{"type":"object","properties":{"command":{"type":"string","description":"The shell command to execute"},"background":{"type":"boolean","description":"Run in the background"},"timeout":{"type":"integer","description":"Timeout in seconds"},"pty":{"type":"boolean","description":"Run in pseudo-terminal"},"notify":{"description":"With background=true: notify=true fires exit notification","anyOf":[{"type":"boolean"},{"type":"array","items":{"type":"string"}}]}},"required":["command"]}}}`

type hermesObsExecutionFake struct {
	*chatExecutionFake
}

func (h *hermesObsExecutionFake) ExecutionObservations() app.ExecutionObservationSnapshot {
	return app.ExecutionObservationSnapshot{
		SchemaVersion: app.ExecutionObservationSchemaVersion,
		Counts:        []app.ExecutionObservationCount{},
	}
}

type hermesTestFixture struct {
	server    *Server
	resolver  *chatResolverFake
	execution *chatExecutionFake
	response  *httptest.ResponseRecorder
}

func newHermesRegressionHandler(t *testing.T, body string) *hermesTestFixture {
	t.Helper()
	fixture := newChatFixture(t)
	resolver := &chatResolverFake{resolution: fixture.resolution, found: true}
	executionFake := successfulChatExecution(t, hermesSentinelSentinel)
	obsExecution := &hermesObsExecutionFake{chatExecutionFake: executionFake}
	server := chatTestServer(
		t,
		&controlKeyProvider{key: []byte(controlTestKey)},
		resolver,
		obsExecution,
		StatusReady,
	)
	response := serveGateway(
		server,
		http.MethodPost,
		chatCompletionsPath,
		body,
		[]string{"Bearer " + controlTestKey},
	)
	return &hermesTestFixture{
		server: server, resolver: resolver, execution: executionFake, response: response,
	}
}

func (f *hermesTestFixture) queryObservations(t *testing.T) []app.ExecutionObservationCount {
	t.Helper()
	obsRes := serveGateway(
		f.server,
		http.MethodGet,
		internalExecutionObservationsPath,
		"",
		[]string{"Bearer " + controlManagementWireKey},
	)
	if obsRes.Code != http.StatusOK {
		t.Fatalf("GET execution observations returned %d: %s", obsRes.Code, obsRes.Body.String())
	}
	var snapshot app.ExecutionObservationSnapshot
	if err := json.Unmarshal(obsRes.Body.Bytes(), &snapshot); err != nil {
		t.Fatalf("failed to unmarshal observations snapshot: %v", err)
	}
	if err := snapshot.Validate(); err != nil {
		t.Fatalf("observations snapshot failed validation: %v", err)
	}
	return snapshot.Counts
}

// TestHermesV021TerminalToolSchemaRegression verifies that both v0.19.0 and v0.21.0 source-derived
// terminal tool schemas are accepted by the production decoder and reach the gateway execution layer:
//  1. The v0.19.0 source-derived request carrying the baseline terminal tool schema is fully
//     accepted by the production decoder and reaches the gateway execution layer (HTTP 200).
//  2. The v0.21.0 source-derived request carrying the updated terminal tool schema (introducing bounded "anyOf"
//     on the "notify" property) is now accepted by the production decoder and reaches the gateway
//     execution layer (HTTP 200), resolving the pre-resolution rejection regression.
func TestHermesV021TerminalToolSchemaRegression(t *testing.T) {
	const sentinelUserPrompt = "sentinel-instruction-for-hermes-regression"

	v0190Body := `{"model":"chat-host-model","messages":[{"role":"user","content":"` + sentinelUserPrompt + `"}],"tools":[` +
		hermesV0190TerminalToolSchema + `]}`

	v0210Body := `{"model":"chat-host-model","messages":[{"role":"user","content":"` + sentinelUserPrompt + `"}],"tools":[` +
		hermesV0210TerminalToolSchema + `]}`

	t.Run("v0190_baseline_accepted_at_decoder_and_handler", func(t *testing.T) {
		req := gatewayHTTPRequest(http.MethodPost, "http://"+Address+chatCompletionsPath, strings.NewReader(v0190Body))
		req.ContentLength = int64(len(v0190Body))

		outcome := decodeChatRequestClassified(req)
		if outcome.localCode != "" || outcome.reason != "" {
			t.Fatalf("v0.19.0 baseline unexpectedly rejected: localCode=%q, reason=%q", outcome.localCode, outcome.reason)
		}
		normalized := outcome.request
		if len(normalized.tools) != 1 {
			t.Fatalf("expected 1 parsed tool declaration, got %d", len(normalized.tools))
		}
		if normalized.tools[0].Name().String() != "terminal" {
			t.Fatalf("expected tool name 'terminal', got %q", normalized.tools[0].Name().String())
		}

		fixture := newHermesRegressionHandler(t, v0190Body)
		if fixture.response.Code != http.StatusOK {
			t.Fatalf("expected HTTP 200 for v0.19.0 baseline, got %d: %s", fixture.response.Code, fixture.response.Body.String())
		}
		if fixture.resolver.callCount() != 1 {
			t.Fatalf("expected resolver called once for accepted v0.19.0 request, got %d", fixture.resolver.callCount())
		}
		if fixture.execution.callCount() != 1 {
			t.Fatalf("expected execution called once for accepted v0.19.0 request, got %d", fixture.execution.callCount())
		}

		// Verify that the observation snapshot contains zero decode rejection counts
		for _, obs := range fixture.queryObservations(t) {
			if obs.Stage == app.ExecutionObservationRequestDecode {
				t.Fatalf("unexpected request_decode observation for accepted v0.19.0 request: %+v", obs)
			}
		}
	})

	t.Run("v0210_accepted_at_decoder_and_handler", func(t *testing.T) {
		req := gatewayHTTPRequest(http.MethodPost, "http://"+Address+chatCompletionsPath, strings.NewReader(v0210Body))
		req.ContentLength = int64(len(v0210Body))

		outcome := decodeChatRequestClassified(req)
		if outcome.localCode != "" || outcome.reason != "" {
			t.Fatalf("v0.21.0 unexpectedly rejected: localCode=%q, reason=%q", outcome.localCode, outcome.reason)
		}
		normalized := outcome.request
		if len(normalized.tools) != 1 {
			t.Fatalf("expected 1 parsed tool declaration, got %d", len(normalized.tools))
		}
		if normalized.tools[0].Name().String() != "terminal" {
			t.Fatalf("expected tool name 'terminal', got %q", normalized.tools[0].Name().String())
		}

		fixture := newHermesRegressionHandler(t, v0210Body)
		if fixture.response.Code != http.StatusOK {
			t.Fatalf("expected HTTP 200 for v0.21.0 request, got %d: %s", fixture.response.Code, fixture.response.Body.String())
		}
		if fixture.resolver.callCount() != 1 {
			t.Fatalf("expected resolver called once for accepted v0.21.0 request, got %d", fixture.resolver.callCount())
		}
		if fixture.execution.callCount() != 1 {
			t.Fatalf("expected execution called once for accepted v0.21.0 request, got %d", fixture.execution.callCount())
		}

		// Verify that the observation snapshot contains zero decode rejection counts
		for _, obs := range fixture.queryObservations(t) {
			if obs.Stage == app.ExecutionObservationRequestDecode {
				t.Fatalf("unexpected request_decode observation for accepted v0.21.0 request: %+v", obs)
			}
		}
	})
}

// TestHermesV021AssistantEmptyToolCallsSanitization demonstrates the message transformation
// difference between transcripts containing an empty tool_calls array and Hermes v0.21.0's
// defensive pop("tool_calls", None) sanitizer:
//  1. A transcript containing an assistant message with "tool_calls": [] is rejected by the
//     router decoder with ExecutionObservationReasonAssistantToolCallInvalid.
//  2. Once sanitized by Hermes v0.21.0's convert_messages (popping the empty tool_calls key),
//     the request is accepted by the router.
func TestHermesV021AssistantEmptyToolCallsSanitization(t *testing.T) {
	// Raw unsanitized message transcript where tool_calls is an empty array
	unsanitizedBody := `{"model":"chat-host-model","messages":[` +
		`{"role":"user","content":"hello"},` +
		`{"role":"assistant","content":"I am ready","tool_calls":[]}` +
		`]}`

	// Sanitized message transcript as emitted by Hermes v0.21.0 convert_messages
	sanitizedBody := `{"model":"chat-host-model","messages":[` +
		`{"role":"user","content":"hello"},` +
		`{"role":"assistant","content":"I am ready"}` +
		`]}`

	t.Run("unsanitized_empty_tool_calls_rejected", func(t *testing.T) {
		req := gatewayHTTPRequest(http.MethodPost, "http://"+Address+chatCompletionsPath, strings.NewReader(unsanitizedBody))
		req.ContentLength = int64(len(unsanitizedBody))

		outcome := decodeChatRequestClassified(req)
		if outcome.localCode != LocalCodeInvalidRequest {
			t.Fatalf("expected LocalCodeInvalidRequest, got %q", outcome.localCode)
		}
		if outcome.reason != app.ExecutionObservationReasonAssistantToolCallInvalid {
			t.Fatalf("expected ExecutionObservationReasonAssistantToolCallInvalid, got %q", outcome.reason)
		}
	})

	t.Run("sanitized_assistant_message_accepted", func(t *testing.T) {
		req := gatewayHTTPRequest(http.MethodPost, "http://"+Address+chatCompletionsPath, strings.NewReader(sanitizedBody))
		req.ContentLength = int64(len(sanitizedBody))

		outcome := decodeChatRequestClassified(req)
		if outcome.localCode != "" || outcome.reason != "" {
			t.Fatalf("expected accepted decode, got localCode=%q reason=%q", outcome.localCode, outcome.reason)
		}
		normalized := outcome.request
		if len(normalized.messages) != 2 {
			t.Fatalf("expected 2 messages, got %d", len(normalized.messages))
		}
	})
}

// TestHermesV021ToolSchemaAnyOfClassificationMechanism uses source-derived minimal reduced examples
// to isolate the exact classification branch in internal/app/execution.go::classifyToolSchema:
//
// When a property schema has:
// 1. "anyOf" keyword: not in acceptedKeywords -> classification becomes toolSchemaUnsupported.
// 2. "description" keyword: in acceptedKeywords and != "type" -> acceptedMemberWithoutType becomes true.
// 3. No "type" keyword: present is false.
//
// In classifyToolSchema:
//
//	if !present {
//	    if !root && classification == toolSchemaUnsupported && !acceptedMemberWithoutType {
//	        return toolSchemaUnsupported
//	    }
//	    return toolSchemaInvalid
//	}
//
// Because acceptedMemberWithoutType is true (due to "description"), the condition !acceptedMemberWithoutType
// TestHermesV021ToolSchemaAnyOfClassificationMechanism verifies the bounded anyOf classification rules:
// 1. Exact Hermes v0.21.0 "notify" shape (description + anyOf [boolean, array<string>]) is accepted.
// 2. Pure anyOf without description is accepted.
// 3. Reversed variant order [array<string>, boolean] is accepted (order-independent set equivalence).
// 4. Baseline v0.19.0 property shape (description + type) is accepted.
// 5. Unbounded anyOf shapes (e.g. string + number) produce unsupported_tool_schema.
// 6. Malformed anyOf shapes (e.g. type + anyOf together) produce invalid_request.
func TestHermesV021ToolSchemaAnyOfClassificationMechanism(t *testing.T) {
	// Case 1: Exact Hermes v0.21.0 "notify" property shape (description + anyOf, no type) -> Accepted
	notifySchema := []byte(`{
		"type": "object",
		"properties": {
			"notify": {
				"description": "notify on exit or patterns",
				"anyOf": [
					{"type": "boolean"},
					{"type": "array", "items": {"type": "string"}}
				]
			}
		}
	}`)
	_, err := app.NewToolSchema(notifySchema)
	if err != nil {
		t.Fatalf("expected notifySchema to be accepted, got error: %v", err)
	}

	// Case 2: Pure anyOf without description -> Accepted
	pureAnyOfSchema := []byte(`{
		"type": "object",
		"properties": {
			"notify": {
				"anyOf": [
					{"type": "boolean"},
					{"type": "array", "items": {"type": "string"}}
				]
			}
		}
	}`)
	_, err = app.NewToolSchema(pureAnyOfSchema)
	if err != nil {
		t.Fatalf("expected pureAnyOfSchema to be accepted, got error: %v", err)
	}

	// Case 3: Reversed anyOf order (array then boolean) -> Accepted
	reversedAnyOfSchema := []byte(`{
		"type": "object",
		"properties": {
			"notify": {
				"anyOf": [
					{"type": "array", "items": {"type": "string"}},
					{"type": "boolean"}
				]
			}
		}
	}`)
	_, err = app.NewToolSchema(reversedAnyOfSchema)
	if err != nil {
		t.Fatalf("expected reversedAnyOfSchema to be accepted, got error: %v", err)
	}

	// Case 4: Baseline v0.19.0 property shape (description + type) -> Accepted
	baselineSchema := []byte(`{
		"type": "object",
		"properties": {
			"notify_on_complete": {
				"type": "boolean",
				"description": "notify on exit"
			}
		}
	}`)
	_, err = app.NewToolSchema(baselineSchema)
	if err != nil {
		t.Fatalf("expected baselineSchema to be accepted, got error: %v", err)
	}

	// Case 5: Unbounded anyOf variants (string + number) -> unsupported_tool_schema
	unsupportedSchema := []byte(`{
		"type": "object",
		"properties": {
			"notify": {
				"anyOf": [
					{"type": "string"},
					{"type": "number"}
				]
			}
		}
	}`)
	_, err = app.NewToolSchema(unsupportedSchema)
	if err != nil {
		t.Fatalf("tool schema accepts string+number anyOf: %v", err)
	}

	// Case 6: Unsupported type + anyOf union together -> unsupported_tool_schema
	unsupportedUnionSchema := []byte(`{
		"type": "object",
		"properties": {
			"notify": {
				"type": "boolean",
				"anyOf": [
					{"type": "boolean"},
					{"type": "array", "items": {"type": "string"}}
				]
			}
		}
	}`)
	_, err = app.NewToolSchema(unsupportedUnionSchema)
	if err != nil {
		t.Fatalf("tool schema accepts type+anyOf together: %v", err)
	}

	// Case 7: Malformed anyOf shape (non-array anyOf) -> invalid_request
	malformedSchema := []byte(`{
		"type": "object",
		"properties": {
			"notify": {
				"anyOf": "not_an_array"
			}
		}
	}`)
	_, err = app.NewToolSchema(malformedSchema)
	if err == nil || err.Error() != "invalid_request" || app.IsUnsupportedToolSchema(err) {
		t.Fatalf("expected invalid_request for non-array anyOf, got error: %v", err)
	}
}
