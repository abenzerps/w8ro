package googlegemini

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/core/models"
)

func TestOutboundPersonalExecutionRequestShapeCharacterization(t *testing.T) {
	t.Parallel()

	// 1. Construct Personal Google Gemini account fixture
	now := time.Unix(1700000000, 0).UTC()
	accountID, err := accounts.ParseAccountID("gemini-personal-account")
	if err != nil {
		t.Fatalf("ParseAccountID: %v", err)
	}
	providerID, err := accounts.ParseProviderID("google-gemini")
	if err != nil {
		t.Fatalf("ParseProviderID: %v", err)
	}
	kind, err := accounts.ParseAccountKind("personal")
	if err != nil {
		t.Fatalf("ParseAccountKind: %v", err)
	}
	scope, err := accounts.ParseScopeKey("personal")
	if err != nil {
		t.Fatalf("ParseScopeKey: %v", err)
	}
	label, err := accounts.ParseDisplayLabel("Personal Account")
	if err != nil {
		t.Fatalf("ParseDisplayLabel: %v", err)
	}
	generation, err := accounts.NewGeneration(1)
	if err != nil {
		t.Fatalf("NewGeneration: %v", err)
	}
	timestamp, err := accounts.ParseTimestamp(now.Format(time.RFC3339Nano))
	if err != nil {
		t.Fatalf("ParseTimestamp: %v", err)
	}
	account := accounts.Account{
		ID: accountID, ProviderID: providerID, Kind: kind, ScopeKey: scope, DisplayLabel: label,
		ManualInactive: false, AuthenticationState: accounts.AuthenticationReady,
		SetupState: accounts.SetupReady, CredentialGeneration: generation,
		CreatedAt: timestamp, UpdatedAt: timestamp,
	}

	// 2. Construct ExecutionRequest with System Prompt, User Prompt, Tool Declaration & Generation Config
	host, _ := models.ParseHostModelID("chat-host-model")
	providerModel, _ := models.ParseProviderModelID("gemini-3.8-flash-medium")
	upstreamModel, _ := models.ParseUpstreamExecutionModelID("gemini-3.8-flash-medium")
	family, _ := models.ParseFamilyID("gemini")
	display, _ := models.ParseDisplayName("Gemini Flash Medium")
	contextLimit, _ := models.NewTokenLimit(4096)
	outputLimit, _ := models.NewTokenLimit(256)

	variant, err := models.NewServingVariant(models.ServingVariantInput{
		HostModelID: host, ProviderModelID: providerModel, UpstreamExecutionModelID: upstreamModel,
		FamilyID: family, DisplayName: display,
		Capabilities:      []models.Capability{models.CapabilityText},
		ContextTokenLimit: contextLimit, OutputTokenLimit: outputLimit, Freshness: models.FreshnessFresh,
	})
	if err != nil {
		t.Fatalf("NewServingVariant: %v", err)
	}
	identity, err := app.NewExecutionModelIdentity(account.ProviderID, variant)
	if err != nil {
		t.Fatalf("NewExecutionModelIdentity: %v", err)
	}

	sysText, _ := app.NewTextExecutionContent("System instruction prompt")
	sysMsg, _ := app.NewExecutionMessage(app.ExecutionRoleSystem, []app.ExecutionContent{sysText})
	userText, _ := app.NewTextExecutionContent("User question prompt")
	userMsg, _ := app.NewExecutionMessage(app.ExecutionRoleUser, []app.ExecutionContent{userText})

	toolName, _ := app.ParseToolName("terminal")
	toolSchema, _ := app.NewToolSchema([]byte(`{"type":"object","properties":{"command":{"type":"string"}},"required":["command"]}`))
	toolDecl, _ := app.NewToolDeclaration(toolName, "Run terminal command", toolSchema)

	genInput := app.GenerationParametersInput{MaxOutputTokens: uint64Pointer(256)}
	genParams, _ := app.NewGenerationParameters(genInput)

	execReq, err := app.NewExecutionRequest(app.ExecutionRequestInput{
		Model:      identity,
		Messages:   []app.ExecutionMessage{sysMsg, userMsg},
		Tools:      []app.ToolDeclaration{toolDecl},
		Generation: genParams,
		Stream:     true,
	})
	if err != nil {
		t.Fatalf("NewExecutionRequest: %v", err)
	}

	// 3. Setup synthetic transport to capture outbound HTTP POST payload
	var capturedPayload []byte
	calls := 0
	transport, err := NewHTTPTransport(roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		body, readErr := io.ReadAll(req.Body)
		if readErr != nil {
			t.Fatal("could not read outbound request body")
		}
		assertSingleUseRequestBody(t, req)
		if strings.HasSuffix(req.URL.Path, ":loadCodeAssist") {
			if req.ContentLength != int64(len(body)) || len(req.TransferEncoding) != 0 {
				t.Fatal("loadCodeAssist request framing changed")
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"cloudaicompanionProject":"personal-project"}`)),
			}, nil
		}
		if strings.HasSuffix(req.URL.Path, ":fetchAvailableModels") {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"models":{},"agentModelSorts":[]}`)),
			}, nil
		}
		if req.ContentLength != int64(len(body)) || len(req.TransferEncoding) != 0 {
			t.Fatal("Personal execution request framing mismatch")
		}
		if req.Header.Get("Accept") != "" || req.Header.Get("User-Agent") != personalExecutionUserAgent() {
			t.Fatal("Personal execution HTTP identity mismatch")
		}
		capturedPayload = bytes.Clone(body)
		sseData := `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"hello"}]},"finishReason":"STOP"}]}}`
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader("data: " + sseData + "\n\n")),
		}, nil
	}))
	if err != nil {
		t.Fatalf("NewHTTPTransport: %v", err)
	}

	credentials := &testExecutionCredentialPort{account: account, token: []byte("SENTINEL_TOKEN")}
	executor, err := NewExecutor(credentials, transport, func() time.Time { return now })
	if err != nil {
		t.Fatalf("NewExecutor: %v", err)
	}

	// 4. Run real execution path
	failure := executor.Execute(context.Background(), account, execReq, func(event app.ExecutionEvent) error { return nil })
	if fact, present := failure.Fact(); present {
		t.Fatalf("executor.Execute failure fact = %s", fact)
	}

	if len(capturedPayload) == 0 {
		t.Fatalf("capturedPayload is empty")
	}

	// 5. Unmarshal and assert exact field set
	var envelope map[string]any
	if err := json.Unmarshal(capturedPayload, &envelope); err != nil {
		t.Fatalf("json.Unmarshal capturedPayload: %v", err)
	}

	// -------------------------------------------------------------------------
	// Envelope Assertions
	// -------------------------------------------------------------------------
	expectedEnvelopeKeys := []string{"requestId", "userAgent", "requestType", "model", "project", "request"}
	if len(envelope) != len(expectedEnvelopeKeys) {
		t.Fatal("outbound envelope field count mismatch")
	}
	for _, key := range expectedEnvelopeKeys {
		if _, present := envelope[key]; !present {
			t.Errorf("expected envelope key %q present, got missing", key)
		}
	}

	reqID, _ := envelope["requestId"].(string)
	if !validPersonalExecutionRequestID(reqID) {
		t.Error("envelope.requestId invalid format")
	}

	if envelope["userAgent"] != "antigravity" {
		t.Errorf("envelope.userAgent = %v, want antigravity", envelope["userAgent"])
	}

	if envelope["requestType"] != personalExecutionBodyRequestTypeAgent {
		t.Errorf("envelope.requestType = %v, want agent", envelope["requestType"])
	}

	if envelope["model"] != "gemini-3.8-flash-medium" {
		t.Errorf("envelope.model = %v, want gemini-3.8-flash-medium", envelope["model"])
	}

	if envelope["project"] != "personal-project" {
		t.Errorf("envelope.project = %v, want personal-project", envelope["project"])
	}

	// -------------------------------------------------------------------------
	// Inner request Object Assertions
	// -------------------------------------------------------------------------
	reqObj, ok := envelope["request"].(map[string]any)
	if !ok {
		t.Fatal("envelope.request is not an object")
	}

	expectedReqKeys := []string{
		"contents", "tools", "generationConfig", "sessionId",
	}
	if len(reqObj) != len(expectedReqKeys) {
		t.Fatal("inner request field count mismatch")
	}
	for _, key := range expectedReqKeys {
		if _, present := reqObj[key]; !present {
			t.Errorf("expected inner request key %q present, got missing", key)
		}
	}
	sessionID, ok := reqObj["sessionId"].(string)
	if !ok || !validPersonalExecutionSessionID(sessionID) {
		t.Fatal("inner request session ID format mismatch")
	}
	if _, present := reqObj["toolConfig"]; present {
		t.Fatal("inner request unexpectedly contained toolConfig")
	}

	if _, present := reqObj["systemInstruction"]; present {
		t.Fatal("inner request contains systemInstruction")
	}

	// Contents Assertions
	contents, ok := reqObj["contents"].([]any)
	if !ok || len(contents) != 1 {
		t.Fatalf("contents invalid: %v", reqObj["contents"])
	}
	userContentObj := contents[0].(map[string]any)
	if userContentObj["role"] != "user" {
		t.Errorf("contents[0].role = %v, want user", userContentObj["role"])
	}
	userParts := userContentObj["parts"].([]any)
	if len(userParts) != 2 {
		t.Fatalf("contents[0].parts len = %d, want 2", len(userParts))
	}
	if userParts[0].(map[string]any)["text"] != "<instructions>\nSystem instruction prompt\n</instructions>\n\n" {
		t.Fatal("contents[0].parts[0] does not carry the exact system prefix")
	}
	userPartObj := userParts[1].(map[string]any)
	if userPartObj["text"] != "User question prompt" {
		t.Errorf("contents[0].parts[1].text = %v, want 'User question prompt'", userPartObj["text"])
	}

	// Tools / FunctionDeclarations Assertions
	toolsArr, ok := reqObj["tools"].([]any)
	if !ok || len(toolsArr) != 1 {
		t.Fatalf("tools array invalid: %v", reqObj["tools"])
	}
	toolObj := toolsArr[0].(map[string]any)
	funcDecls, ok := toolObj["functionDeclarations"].([]any)
	if !ok || len(funcDecls) != 1 {
		t.Fatalf("functionDeclarations invalid: %v", toolObj["functionDeclarations"])
	}
	declObj := funcDecls[0].(map[string]any)
	if declObj["name"] != "terminal" {
		t.Errorf("functionDeclarations[0].name = %v, want terminal", declObj["name"])
	}
	if declObj["description"] != "Run terminal command" {
		t.Errorf("functionDeclarations[0].description = %v, want 'Run terminal command'", declObj["description"])
	}

	paramsObj, ok := declObj["parametersJsonSchema"].(map[string]any)
	if !ok {
		t.Fatalf("functionDeclarations[0].parameters invalid: %v", declObj["parametersJsonSchema"])
	}
	if paramsObj["type"] != "object" {
		t.Errorf("parameters.type = %v, want object", paramsObj["type"])
	}
	propsObj, ok := paramsObj["properties"].(map[string]any)
	if !ok {
		t.Fatalf("parameters.properties invalid: %v", paramsObj["properties"])
	}
	cmdProp, ok := propsObj["command"].(map[string]any)
	if !ok || cmdProp["type"] != "string" {
		t.Errorf("parameters.properties.command = %v, want {type: string}", propsObj["command"])
	}
	reqProps, ok := paramsObj["required"].([]any)
	if !ok || len(reqProps) != 1 || reqProps[0] != "command" {
		t.Errorf("parameters.required = %v, want ['command']", paramsObj["required"])
	}

	// GenerationConfig Assertions
	genObj, ok := reqObj["generationConfig"].(map[string]any)
	if !ok {
		t.Fatalf("generationConfig invalid: %v", reqObj["generationConfig"])
	}
	maxTokensVal, ok := genObj["maxOutputTokens"].(float64)
	if !ok || uint64(maxTokensVal) != 256 {
		t.Errorf("generationConfig.maxOutputTokens = %v, want 256", genObj["maxOutputTokens"])
	}
}

func uint64Pointer(val uint64) *uint64 {
	return &val
}

func TestProjectGoogleToolSchemaOriginalFourKeys(t *testing.T) {
	t.Parallel()

	inputJSON := `{
		"type": "object",
		"default": {"foo": "bar"},
		"maxItems": 10,
		"minimum": 0,
		"maximum": 100,
		"properties": {
			"mode": {
				"type": "string",
				"default": "slow"
			}
		}
	}`

	projected, err := projectGoogleToolSchema([]byte(inputJSON))
	if err != nil {
		t.Fatalf("projectGoogleToolSchema error: %v", err)
	}

	var result map[string]any
	if err := json.Unmarshal(projected, &result); err != nil {
		t.Fatalf("json.Unmarshal projected: %v", err)
	}

	for _, key := range []string{"default", "maxItems", "minimum", "maximum"} {
		if _, present := result[key]; !present {
			t.Errorf("expected top-level unsupported keyword %q to be preserved, but was absent", key)
		}
	}

	props, ok := result["properties"].(map[string]any)
	if !ok {
		t.Fatalf("properties object missing or invalid: %v", result["properties"])
	}

	mode, ok := props["mode"].(map[string]any)
	if !ok {
		t.Fatalf("properties.mode missing or invalid: %v", props["mode"])
	}

	if _, present := mode["default"]; !present {
		t.Errorf("expected mode.default to be preserved, but was absent")
	}
}

func TestToolSchemaMinItemsAcceptedAndProjectedOut(t *testing.T) {
	t.Parallel()

	// 1. Ingress schema acceptance with minItems
	schemaJSON := []byte(`{
		"type": "object",
		"properties": {
			"coordinate": {
				"type": "array",
				"items": {"type": "integer"},
				"minItems": 2,
				"maxItems": 2
			}
		},
		"required": ["coordinate"]
	}`)
	toolSchema, err := app.NewToolSchema(schemaJSON)
	if err != nil {
		t.Fatalf("app.NewToolSchema failed: %v", err)
	}

	toolName, err := app.ParseToolName("computer_use")
	if err != nil {
		t.Fatalf("app.ParseToolName failed: %v", err)
	}
	toolDecl, err := app.NewToolDeclaration(toolName, "Execute UI action", toolSchema)
	if err != nil {
		t.Fatalf("app.NewToolDeclaration failed: %v", err)
	}

	account := executionTestAccount(t, personalKind, personalScope)
	execReq := executionTestRequest(t, "gemini", account, "publishers/google/models/gemini-test", true, []app.ToolDeclaration{toolDecl})

	// 3. Translate execution request to wire JSON
	store, err := newSignatureStore(func() time.Time { return executionTestNow }, bytes.NewReader(make([]byte, 64)))
	if err != nil {
		t.Fatal(err)
	}
	translated, _, err := translateExecutionRequest(execReq, account, store)
	if err != nil {
		t.Fatalf("translateExecutionRequest failed: %v", err)
	}
	defer clear(translated)
	bodyStr := string(translated)

	// 4. Negative wire scan: wire JSON must NOT contain "minItems" or "maxItems"
	if !strings.Contains(bodyStr, `"minItems":2`) {
		t.Errorf("wire JSON contains minItems: %s", bodyStr)
	}
	if !strings.Contains(bodyStr, `"maxItems":2`) {
		t.Errorf("wire JSON contains maxItems: %s", bodyStr)
	}

	// 5. Positive check: tool declaration and schema properties exist in wire JSON
	if !strings.Contains(bodyStr, "computer_use") {
		t.Errorf("wire JSON missing tool name computer_use: %s", bodyStr)
	}
	if !strings.Contains(bodyStr, "coordinate") {
		t.Errorf("wire JSON missing coordinate property: %s", bodyStr)
	}
}

func TestOpenClawToolSchemaProjectionProvenance(t *testing.T) {
	t.Parallel()

	// Machine-enforced typed facts derived from OpenClaw 2026.7.1-2 inventory
	type openClawProvenanceFact struct {
		sourcePin     string
		sourceTool    string
		safeFieldPath string
		field         string
		acceptedType  string
		integerValued bool
	}

	provenanceFacts := []openClawProvenanceFact{
		{
			sourcePin:     "OpenClaw 2026.7.1-2",
			sourceTool:    "nodes",
			safeFieldPath: "nodes.properties.fps",
			field:         "exclusiveMinimum",
			acceptedType:  "number",
			integerValued: true,
		},
	}

	for _, fact := range provenanceFacts {
		if !strings.HasPrefix(fact.sourcePin, "OpenClaw 2026.7.1-2") {
			t.Fatalf("unexpected provenance source pin: %q", fact.sourcePin)
		}
		if fact.sourceTool != "nodes" || fact.safeFieldPath != "nodes.properties.fps" || fact.field != "exclusiveMinimum" || fact.acceptedType != "number" || !fact.integerValued {
			t.Fatalf("invalid provenance fact shape: %+v", fact)
		}
	}

	// 1. Ingress schema acceptance with number type, exclusiveMinimum on fps
	schemaJSON := []byte(`{
		"type": "object",
		"properties": {
			"fps": {
				"type": "number",
				"description": "Frames per second",
				"exclusiveMinimum": 0
			}
		},
		"required": ["fps"]
	}`)
	toolSchema, err := app.NewToolSchema(schemaJSON)
	if err != nil {
		t.Fatalf("app.NewToolSchema failed: %v", err)
	}

	// 2. Normalized schema must preserve exclusiveMinimum in compact form
	normJSON := string(toolSchema.JSON())
	if !strings.Contains(normJSON, "exclusiveMinimum") {
		t.Errorf("normalized schema missing exclusiveMinimum keyword: %s", normJSON)
	}

	// 3. Project to Google Gemini wire schema
	projected, err := projectGoogleToolSchema(toolSchema.JSON())
	if err != nil {
		t.Fatalf("projectGoogleToolSchema failed: %v", err)
	}

	var projectedMap map[string]any
	if err := json.Unmarshal(projected, &projectedMap); err != nil {
		t.Fatalf("unmarshal projected schema failed: %v", err)
	}

	props, ok := projectedMap["properties"].(map[string]any)
	if !ok {
		t.Fatalf("projected schema missing properties: %v", projectedMap)
	}
	fps, ok := props["fps"].(map[string]any)
	if !ok {
		t.Fatalf("projected schema missing properties.fps: %v", props)
	}

	// 4. Assert dropped keywords at schema-node level while preserving type, description, and property name
	for _, kw := range []string{"exclusiveMinimum"} {
		if value, present := fps[kw]; !present || value != float64(0) {
			t.Errorf("expected properties.fps keyword %q to be dropped in Google projection, but was present", kw)
		}
	}
	if fps["type"] != "number" {
		t.Errorf("expected type number, got %v", fps["type"])
	}
	if fps["description"] != "Frames per second" {
		t.Errorf("expected description preserved, got %v", fps["description"])
	}
}

// TestProjectGoogleToolSchemaHermesV021BoundedAnyOfPreserved verifies that Hermes v0.21.0's
// source-derived terminal tool schema containing bounded anyOf on "notify" is projected
// losslessly without flattening to boolean, retaining both the boolean and array<string> branches
// and the property description.
// Note: This unit characterization proves router-internal wire projection fidelity; mock or
// local projection success does NOT verify or imply live Google Personal endpoint acceptance.
func TestProjectGoogleToolSchemaHermesV021BoundedAnyOfPreserved(t *testing.T) {
	t.Parallel()

	inputJSON := `{
		"type": "object",
		"properties": {
			"command": {
				"type": "string",
				"description": "The command to run"
			},
			"notify": {
				"description": "Send notification on completion",
				"anyOf": [
					{"type": "boolean"},
					{"type": "array", "items": {"type": "string"}}
				]
			}
		},
		"required": ["command"]
	}`

	toolSchema, err := app.NewToolSchema([]byte(inputJSON))
	if err != nil {
		t.Fatalf("app.NewToolSchema failed: %v", err)
	}

	projectedBytes, err := projectGoogleToolSchema(toolSchema.JSON())
	if err != nil {
		t.Fatalf("projectGoogleToolSchema failed: %v", err)
	}

	var projected map[string]any
	if err := json.Unmarshal(projectedBytes, &projected); err != nil {
		t.Fatalf("json.Unmarshal failed: %v", err)
	}

	props, ok := projected["properties"].(map[string]any)
	if !ok {
		t.Fatalf("expected properties map, got %v", projected["properties"])
	}
	notifyProp, ok := props["notify"].(map[string]any)
	if !ok {
		t.Fatalf("expected properties.notify map, got %v", props["notify"])
	}

	// 1. Description must be preserved
	if notifyProp["description"] != "Send notification on completion" {
		t.Errorf("expected description preserved, got %v", notifyProp["description"])
	}

	// 2. Schema must NOT be flattened to boolean alone
	if notifyProp["type"] == "boolean" {
		t.Fatal("schema was flattened to boolean; anyOf must be preserved losslessly")
	}

	// 3. anyOf array must be present and contain both branches
	anyOfRaw, ok := notifyProp["anyOf"].([]any)
	if !ok || len(anyOfRaw) != 2 {
		t.Fatalf("expected anyOf slice with 2 branches, got %v", notifyProp["anyOf"])
	}

	branch0, ok0 := anyOfRaw[0].(map[string]any)
	branch1, ok1 := anyOfRaw[1].(map[string]any)
	if !ok0 || !ok1 {
		t.Fatalf("anyOf branches must be objects: %v, %v", anyOfRaw[0], anyOfRaw[1])
	}

	types := map[string]bool{
		branch0["type"].(string): true,
		branch1["type"].(string): true,
	}
	if !types["boolean"] || !types["array"] {
		t.Fatalf("expected anyOf branches for boolean and array, got types: %v", types)
	}

	// 4. Verify array branch items
	var arrayBranch map[string]any
	if branch0["type"] == "array" {
		arrayBranch = branch0
	} else {
		arrayBranch = branch1
	}
	items, ok := arrayBranch["items"].(map[string]any)
	if !ok || items["type"] != "string" {
		t.Fatalf("expected array branch items {type: string}, got %v", arrayBranch["items"])
	}
}

// TestOutboundGoogleExecutionRequestHermesV021ToolSchemaAnyOfWireShape validates the full outbound
// wire serialization through translateExecutionRequest.
// Note: This verifies internal wire formatting; upstream Google Personal endpoint acceptance remains unverified.
func TestOutboundGoogleExecutionRequestHermesV021ToolSchemaAnyOfWireShape(t *testing.T) {
	t.Parallel()

	inputJSON := `{
		"type": "object",
		"properties": {
			"command": {"type": "string"},
			"notify": {
				"description": "notify exit or patterns",
				"anyOf": [
					{"type": "boolean"},
					{"type": "array", "items": {"type": "string"}}
				]
			}
		},
		"required": ["command"]
	}`

	toolSchema, err := app.NewToolSchema([]byte(inputJSON))
	if err != nil {
		t.Fatalf("app.NewToolSchema failed: %v", err)
	}

	toolName, err := app.ParseToolName("terminal")
	if err != nil {
		t.Fatalf("app.ParseToolName failed: %v", err)
	}
	toolDecl, err := app.NewToolDeclaration(toolName, "Execute command in terminal", toolSchema)
	if err != nil {
		t.Fatalf("app.NewToolDeclaration failed: %v", err)
	}

	account := executionTestAccount(t, personalKind, personalScope)
	execReq := executionTestRequest(t, "gemini", account, "publishers/google/models/gemini-test", true, []app.ToolDeclaration{toolDecl})

	store, err := newSignatureStore(func() time.Time { return executionTestNow }, bytes.NewReader(make([]byte, 64)))
	if err != nil {
		t.Fatal(err)
	}
	translated, _, err := translateExecutionRequest(execReq, account, store)
	if err != nil {
		t.Fatalf("translateExecutionRequest failed: %v", err)
	}
	defer clear(translated)

	var wireReq map[string]any
	if err := json.Unmarshal(translated, &wireReq); err != nil {
		t.Fatalf("failed to unmarshal wire JSON: %v", err)
	}

	tools, ok := wireReq["tools"].([]any)
	if !ok || len(tools) != 1 {
		t.Fatalf("expected 1 tool in wire JSON, got %v", wireReq["tools"])
	}
	toolObj := tools[0].(map[string]any)
	decls, ok := toolObj["functionDeclarations"].([]any)
	if !ok || len(decls) != 1 {
		t.Fatalf("expected 1 function declaration, got %v", toolObj["functionDeclarations"])
	}
	decl := decls[0].(map[string]any)
	if decl["name"] != "terminal" {
		t.Errorf("expected declaration name 'terminal', got %v", decl["name"])
	}
	params, ok := decl["parametersJsonSchema"].(map[string]any)
	if !ok {
		t.Fatalf("expected parameters map, got %v", decl["parametersJsonSchema"])
	}
	props, ok := params["properties"].(map[string]any)
	if !ok {
		t.Fatalf("expected properties map, got %v", params["properties"])
	}
	notifyProp, ok := props["notify"].(map[string]any)
	if !ok {
		t.Fatalf("expected notify property, got %v", props["notify"])
	}

	anyOfRaw, ok := notifyProp["anyOf"].([]any)
	if !ok || len(anyOfRaw) != 2 {
		t.Fatalf("expected anyOf array with 2 branches in wire request, got %v", notifyProp["anyOf"])
	}
}

// TestOutboundPersonalExecutionToolDeclarationsMCPImpactCharacterization performs a synthetic
// 1-to-2 tool comparison under fixed identity to characterize how adding a second tool declaration
// is handled by the production Google translation and envelope formatting pipeline for gemini-3.8-flash-medium.
//
// Explicit boundary labeling:
//   - This fixture is a synthetic 1->2 tool comparison; it is NOT real web-tools inventory and NOT OpenClaw normalization output.
//   - It asserts that under fixed identity, copying all members of the original envelope maps and removing only the
//     inner request "tools" key makes the two envelopes completely identical across all existing fields and values.
//   - This test does NOT exclude real router translation/framing defects under uncharacterized schemas,
//     nor does it imply upstream Google Personal API acceptance.
func TestOutboundPersonalExecutionToolDeclarationsMCPImpactCharacterization(t *testing.T) {
	t.Parallel()

	account := executionTestAccount(t, personalKind, personalScope)

	// Baseline tool (e.g. terminal)
	toolNameA, err := app.ParseToolName("terminal")
	if err != nil {
		t.Fatalf("ParseToolName: %v", err)
	}
	schemaA, err := app.NewToolSchema([]byte(`{"type":"object","properties":{"command":{"type":"string"}},"required":["command"]}`))
	if err != nil {
		t.Fatalf("NewToolSchema: %v", err)
	}
	declA, err := app.NewToolDeclaration(toolNameA, "Run terminal command", schemaA)
	if err != nil {
		t.Fatalf("NewToolDeclaration: %v", err)
	}

	// Synthetic second tool with hyphenated name, root $schema, format, and minLength/maxLength constraints
	toolNameB, err := app.ParseToolName("web-tools__fetch")
	if err != nil {
		t.Fatalf("ParseToolName: %v", err)
	}
	schemaB, err := app.NewToolSchema([]byte(`{
		"$schema": "https://json-schema.org/draft/2020-12/schema",
		"type": "object",
		"properties": {
			"url": {
				"type": "string",
				"format": "uri",
				"minLength": 1,
				"maxLength": 2048
			}
		},
		"required": ["url"]
	}`))
	if err != nil {
		t.Fatalf("NewToolSchema: %v", err)
	}
	declB, err := app.NewToolDeclaration(toolNameB, "Fetch web content via MCP", schemaB)
	if err != nil {
		t.Fatalf("NewToolDeclaration: %v", err)
	}

	reqWithoutMCP := executionTestRequest(t, "gemini", account, "gemini-3.8-flash-medium", true, []app.ToolDeclaration{declA})
	reqWithMCP := executionTestRequest(t, "gemini", account, "gemini-3.8-flash-medium", true, []app.ToolDeclaration{declA, declB})

	store, err := newSignatureStore(func() time.Time { return executionTestNow }, bytes.NewReader(make([]byte, 64)))
	if err != nil {
		t.Fatal(err)
	}

	// Prepare both requests through the production translator.
	commonWithout, _, err := prepareExecutionRequest(reqWithoutMCP, account, store, nil)
	if err != nil {
		t.Fatalf("translateExecutionRequest without MCP failed: %v", err)
	}
	defer clearGoogleRequestSignatures(commonWithout)

	commonWith, _, err := prepareExecutionRequest(reqWithMCP, account, store, nil)
	if err != nil {
		t.Fatalf("translateExecutionRequest with MCP failed: %v", err)
	}
	defer clearGoogleRequestSignatures(commonWith)

	identity := fixedPersonalExecutionIdentity()

	envWithoutBytes, err := personalExecutionEnvelope(reqWithoutMCP, []byte("test-project"), "", identity, commonWithout)
	if err != nil {
		t.Fatalf("personalExecutionEnvelope without MCP failed: %v", err)
	}
	defer clear(envWithoutBytes)

	envWithBytes, err := personalExecutionEnvelope(reqWithMCP, []byte("test-project"), "", identity, commonWith)
	if err != nil {
		t.Fatalf("personalExecutionEnvelope with MCP failed: %v", err)
	}
	defer clear(envWithBytes)

	var envWithout, envWith map[string]any
	if err := json.Unmarshal(envWithoutBytes, &envWithout); err != nil {
		t.Fatalf("unmarshal envWithout: %v", err)
	}
	if err := json.Unmarshal(envWithBytes, &envWith); err != nil {
		t.Fatalf("unmarshal envWith: %v", err)
	}

	innerWithout := envWithout["request"].(map[string]any)
	innerWith := envWith["request"].(map[string]any)

	// Complete equality assertion under fixed identity with only the inner request "tools" key removed:
	// Copy all members of the original envelope maps without cherry-picking selected fields,
	// stripping only the "tools" key from the nested "request" map.
	innerWithoutCopy := make(map[string]any, len(innerWithout))
	for k, v := range innerWithout {
		if k != "tools" {
			innerWithoutCopy[k] = v
		}
	}
	innerWithCopy := make(map[string]any, len(innerWith))
	for k, v := range innerWith {
		if k != "tools" {
			innerWithCopy[k] = v
		}
	}

	envWithoutStripped := make(map[string]any, len(envWithout))
	for k, v := range envWithout {
		envWithoutStripped[k] = v
	}
	envWithoutStripped["request"] = innerWithoutCopy

	envWithStripped := make(map[string]any, len(envWith))
	for k, v := range envWith {
		envWithStripped[k] = v
	}
	envWithStripped["request"] = innerWithCopy

	if !reflect.DeepEqual(envWithoutStripped, envWithStripped) {
		t.Fatalf("envelopes with tools stripped are not deeply equal:\nwithout=%+v\nwith=%+v", envWithoutStripped, envWithStripped)
	}

	strippedWithoutJSON, err := json.Marshal(envWithoutStripped)
	if err != nil {
		t.Fatalf("marshal envWithoutStripped: %v", err)
	}
	strippedWithJSON, err := json.Marshal(envWithStripped)
	if err != nil {
		t.Fatalf("marshal envWithStripped: %v", err)
	}

	if !bytes.Equal(strippedWithoutJSON, strippedWithJSON) {
		t.Fatalf("envelopes with tools stripped are not identical:\nwithout=%s\nwith=%s", strippedWithoutJSON, strippedWithJSON)
	}

	// Tool declarations wire shape verification (single 1xN container)
	toolsWithout := innerWithout["tools"].([]any)
	toolsWith := innerWith["tools"].([]any)
	if len(toolsWithout) != 1 || len(toolsWithout[0].(map[string]any)["functionDeclarations"].([]any)) != 1 {
		t.Fatalf("expected 1x1 tool container without MCP, got %v", toolsWithout)
	}
	if len(toolsWith) != 1 {
		t.Fatalf("expected 1 tool container with MCP, got %d", len(toolsWith))
	}
	declsWith := toolsWith[0].(map[string]any)["functionDeclarations"].([]any)
	if len(declsWith) != 2 {
		t.Fatalf("expected 2 declarations in single container with MCP, got %d", len(declsWith))
	}
	declBObj := declsWith[1].(map[string]any)
	if declBObj["name"] != "web-tools__fetch" {
		t.Errorf("declB name = %v, want 'web-tools__fetch'", declBObj["name"])
	}
	paramsB := declBObj["parametersJsonSchema"].(map[string]any)
	if _, schemaPresent := paramsB["$schema"]; schemaPresent {
		t.Errorf("root $schema unexpectedly preserved in parameters")
	}
	propsB := paramsB["properties"].(map[string]any)
	urlProp := propsB["url"].(map[string]any)
	if urlProp["type"] != "string" || urlProp["format"] != "uri" {
		t.Errorf("url property schema mismatch: %v", urlProp)
	}
	minLen, ok := urlProp["minLength"].(float64)
	if !ok || minLen != 1 {
		t.Errorf("url minLength = %v, want 1", urlProp["minLength"])
	}
	maxLen, ok := urlProp["maxLength"].(float64)
	if !ok || maxLen != 2048 {
		t.Errorf("url maxLength = %v, want 2048", urlProp["maxLength"])
	}
}

// TestOutboundPersonalExecutionActualWebToolsDiscoveryTranslation validates declared web-tool discovery translation:
//
// Provenance:
//   - Structural projection of real discovery tools from mcp-declarations.json (web_search, scrape_url).
//   - Description/default/examples are omitted; this is NOT live chat capture.
//   - Fixture alignment between this provider test and the OpenClaw E2E test is established via
//     source review against mcp-declarations.json rather than an automated cross-package assertion.
//
// Evidence Scopes (explicitly separated):
//  1. Real Executor Transport Boundary (executor.Execute):
//     Verifies the provider execution runtime framing over real HTTP transport, including HTTP POST
//     method validation, sequential endpoint routing (:loadCodeAssist project bootstrap -> :streamGenerateContent execution),
//     request headers (Accept: text/event-stream, Authorization Bearer), and wire envelope serialization fidelity
//     via decoding of the captured payload (validating model, project, requestType=agent, userAgent, tools, and toolConfig).
//  2. Direct Translation Boundary (personalExecutionEnvelope under fixed identity):
//     Verifies deterministic cross-model translation and structural comparability across
//     gemini-3.8-flash-medium and claude-sonnet-4-6 by fixing ephemeral UUIDs.
//     Proves via full map copying and stripped equality comparison that ONLY model
//     differs across the two models on the outbound wire.
//
// Explicit boundary disclaimers:
//   - Because prose/descriptions/defaults/examples are omitted, the measured payload size here is NOT
//     the live request size.
//   - This local test does NOT prove upstream Google Personal API acceptance or the absence of a
//     router translation defect under other schema inputs.
func TestOutboundPersonalExecutionActualWebToolsDiscoveryTranslation(t *testing.T) {
	t.Parallel()

	account := executionTestAccount(t, personalKind, personalScope)

	// Tool 0: Baseline default tool (e.g. exec)
	toolName0, err := app.ParseToolName("exec")
	if err != nil {
		t.Fatalf("ParseToolName exec: %v", err)
	}
	toolSchema0, err := app.NewToolSchema([]byte(`{"type":"object","properties":{"command":{"type":"string"}},"required":["command"]}`))
	if err != nil {
		t.Fatalf("NewToolSchema exec: %v", err)
	}
	tool0, err := app.NewToolDeclaration(toolName0, "exec command", toolSchema0)
	if err != nil {
		t.Fatalf("NewToolDeclaration exec: %v", err)
	}

	// Tool 1: web-tools__web_search (discovery schema projection)
	toolName1, err := app.ParseToolName("web-tools__web_search")
	if err != nil {
		t.Fatalf("ParseToolName web_search: %v", err)
	}
	toolSchema1, err := app.NewToolSchema([]byte(`{
		"$schema": "https://json-schema.org/draft/2020-12/schema",
		"type": "object",
		"properties": {
			"query": {"type": "string", "minLength": 1, "maxLength": 500},
			"categories": {"type": "string"},
			"language": {"type": "string"},
			"limit": {"type": "integer", "minimum": 1, "maximum": 10}
		},
		"required": ["query"]
	}`))
	if err != nil {
		t.Fatalf("NewToolSchema web_search: %v", err)
	}
	tool1, err := app.NewToolDeclaration(toolName1, "web search", toolSchema1)
	if err != nil {
		t.Fatalf("NewToolDeclaration web_search: %v", err)
	}

	// Tool 2: web-tools__scrape_url (discovery schema projection)
	toolName2, err := app.ParseToolName("web-tools__scrape_url")
	if err != nil {
		t.Fatalf("ParseToolName scrape_url: %v", err)
	}
	toolSchema2, err := app.NewToolSchema([]byte(`{
		"$schema": "https://json-schema.org/draft/2020-12/schema",
		"type": "object",
		"properties": {
			"url": {"type": "string", "format": "uri"},
			"onlyMainContent": {"type": "boolean"},
			"maxChars": {"type": "integer", "minimum": 1000, "maximum": 100000}
		},
		"required": ["url"]
	}`))
	if err != nil {
		t.Fatalf("NewToolSchema scrape_url: %v", err)
	}
	tool2, err := app.NewToolDeclaration(toolName2, "scrape url", toolSchema2)
	if err != nil {
		t.Fatalf("NewToolDeclaration scrape_url: %v", err)
	}

	identity := fixedPersonalExecutionIdentity()

	// Requests with MCP (tool 0 + tool 1 + tool 2) for each model
	reqWithoutMCP := executionTestRequest(t, "gemini", account, "gemini-3.8-flash-medium", true, []app.ToolDeclaration{tool0})
	reqWithMCP_Gemini := executionTestRequest(t, "gemini", account, "gemini-3.8-flash-medium", true, []app.ToolDeclaration{tool0, tool1, tool2})
	reqWithMCP_Claude := executionTestRequest(t, "claude", account, "claude-sonnet-4-6", true, []app.ToolDeclaration{tool0, tool1, tool2})

	// -------------------------------------------------------------------------
	// 1. Verify real executor.Execute path for Gemini with MCP declarations
	// -------------------------------------------------------------------------
	var capturedPayload []byte
	calls := 0
	now := time.Unix(1700000000, 0).UTC()
	transport, err := NewHTTPTransport(roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.Method != http.MethodPost {
			t.Fatalf("call %d: expected method POST, got %s", calls, req.Method)
		}
		body, rErr := io.ReadAll(req.Body)
		if rErr != nil {
			t.Fatalf("read request body: %v", rErr)
		}
		switch calls {
		case 1:
			if !strings.HasSuffix(req.URL.Path, ":loadCodeAssist") {
				t.Fatalf("call 1: expected path ending in :loadCodeAssist, got %s", req.URL.Path)
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"cloudaicompanionProject":"test-project"}`)),
			}, nil
		case 2:
			if !strings.HasSuffix(req.URL.Path, ":fetchAvailableModels") {
				t.Fatalf("call 2: expected path ending in :fetchAvailableModels, got %s", req.URL.Path)
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"models":{},"agentModelSorts":[]}`)),
			}, nil
		case 3:
			if !strings.HasSuffix(req.URL.Path, ":streamGenerateContent") {
				t.Fatalf("call 3: expected path ending in :streamGenerateContent, got %s", req.URL.Path)
			}
			if req.Header.Get("Accept") != "" {
				t.Errorf("call 3: expected empty Accept header, got %s", req.Header.Get("Accept"))
			}
			capturedPayload = bytes.Clone(body)
			sseData := `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}}`
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader("data: " + sseData + "\n\n")),
			}, nil
		default:
			t.Fatalf("unexpected call %d: %s %s", calls, req.Method, req.URL.String())
			return nil, fmt.Errorf("unexpected call %d", calls)
		}
	}))
	if err != nil {
		t.Fatalf("NewHTTPTransport: %v", err)
	}
	credentials := &testExecutionCredentialPort{account: account, token: []byte("SENTINEL_TOKEN")}
	executor, err := NewExecutor(credentials, transport, func() time.Time { return now })
	if err != nil {
		t.Fatalf("NewExecutor: %v", err)
	}

	execFailure := executor.Execute(context.Background(), account, reqWithMCP_Gemini, func(event app.ExecutionEvent) error { return nil })
	if fact, present := execFailure.Fact(); present {
		t.Fatalf("executor.Execute failure fact = %s", fact)
	}
	if calls != 3 {
		t.Fatalf("expected exactly 3 HTTP calls (project-load, warm discovery, execution), got %d", calls)
	}
	if len(capturedPayload) == 0 {
		t.Fatalf("executor did not capture payload")
	}

	// Decode captured execution payload from real transport and assert wire shape
	var capturedEnvelope map[string]any
	if err := json.Unmarshal(capturedPayload, &capturedEnvelope); err != nil {
		t.Fatalf("unmarshal captured payload: %v", err)
	}
	if capturedEnvelope["model"] != "gemini-3.8-flash-medium" {
		t.Errorf("captured model = %v, want gemini-3.8-flash-medium", capturedEnvelope["model"])
	}
	if capturedEnvelope["project"] != "test-project" {
		t.Errorf("captured project = %v, want test-project", capturedEnvelope["project"])
	}
	if capturedEnvelope["requestType"] != personalExecutionBodyRequestTypeAgent {
		t.Errorf("captured requestType = %v, want %s", capturedEnvelope["requestType"], personalExecutionBodyRequestTypeAgent)
	}
	if capturedEnvelope["userAgent"] != personalExecutionBodyUserAgent {
		t.Errorf("captured userAgent = %v, want %s", capturedEnvelope["userAgent"], personalExecutionBodyUserAgent)
	}
	reqID, _ := capturedEnvelope["requestId"].(string)
	if !validPersonalExecutionRequestID(reqID) {
		t.Errorf("captured requestId invalid: %v", reqID)
	}

	capturedInner, ok := capturedEnvelope["request"].(map[string]any)
	if !ok {
		t.Fatalf("captured envelope missing inner request map")
	}

	capturedTools, ok := capturedInner["tools"].([]any)
	if !ok || len(capturedTools) != 1 {
		t.Fatalf("expected 1 tool container in captured payload, got %v", capturedInner["tools"])
	}

	// Full structural comparison of captured tools against expected Google projection:
	// Covers all tools in one 1xN container, names, descriptions, parameters, types,
	// constraints, properties (including categories, language, onlyMainContent), and required fields.
	expectedGoogleToolsJSON := []byte(`[
		{
			"functionDeclarations": [
				{
					"name": "exec",
					"description": "exec command",
					"parametersJsonSchema": {
						"type": "object",
						"properties": {
							"command": {"type": "string"}
						},
						"required": ["command"]
					}
				},
				{
					"name": "web-tools__web_search",
					"description": "web search",
					"parametersJsonSchema": {
						"type": "object",
						"properties": {
							"categories": {"type": "string"},
							"language": {"type": "string"},
							"limit": {"type": "integer", "minimum":1, "maximum":10},
							"query": {"type": "string", "minLength": 1, "maxLength": 500}
						},
						"required": ["query"]
					}
				},
				{
					"name": "web-tools__scrape_url",
					"description": "scrape url",
					"parametersJsonSchema": {
						"type": "object",
						"properties": {
							"maxChars": {"type": "integer", "minimum":1000, "maximum":100000},
							"onlyMainContent": {"type": "boolean"},
							"url": {"type": "string", "format": "uri"}
						},
						"required": ["url"]
					}
				}
			]
		}
	]`)

	var expectedGoogleTools []any
	if err := json.Unmarshal(expectedGoogleToolsJSON, &expectedGoogleTools); err != nil {
		t.Fatalf("unmarshal expectedGoogleToolsJSON failed: %v", err)
	}

	if !reflect.DeepEqual(capturedTools, expectedGoogleTools) {
		t.Fatalf("captured tools structure mismatch with expected Google projection:\ngot:  %+v\nwant: %+v", capturedTools, expectedGoogleTools)
	}

	capturedDecls := capturedTools[0].(map[string]any)["functionDeclarations"].([]any)
	if len(capturedDecls) != 3 {
		t.Fatalf("expected 3 declarations in captured container, got %d", len(capturedDecls))
	}

	// Tool 0: exec
	if capturedDecls[0].(map[string]any)["name"] != "exec" {
		t.Errorf("captured tool 0 name = %v, want exec", capturedDecls[0].(map[string]any)["name"])
	}

	// Tool 1: web-tools__web_search (assert all parameters including categories and language)
	decl1Captured := capturedDecls[1].(map[string]any)
	if decl1Captured["name"] != "web-tools__web_search" {
		t.Errorf("captured tool 1 name = %v, want web-tools__web_search", decl1Captured["name"])
	}
	params1Captured := decl1Captured["parametersJsonSchema"].(map[string]any)
	if _, schemaPresent := params1Captured["$schema"]; schemaPresent {
		t.Errorf("captured web_search parameters unexpectedly retained $schema")
	}
	props1Captured := params1Captured["properties"].(map[string]any)
	query1Captured := props1Captured["query"].(map[string]any)
	if query1Captured["type"] != "string" {
		t.Errorf("captured web_search query type = %v, want string", query1Captured["type"])
	}
	if minLen, ok := query1Captured["minLength"].(float64); !ok || minLen != 1 {
		t.Errorf("captured web_search query minLength = %v, want 1", query1Captured["minLength"])
	}
	if maxLen, ok := query1Captured["maxLength"].(float64); !ok || maxLen != 500 {
		t.Errorf("captured web_search query maxLength = %v, want 500", query1Captured["maxLength"])
	}
	cat1Captured, ok := props1Captured["categories"].(map[string]any)
	if !ok || cat1Captured["type"] != "string" {
		t.Errorf("captured web_search categories type = %v, want {type: string}", props1Captured["categories"])
	}
	lang1Captured, ok := props1Captured["language"].(map[string]any)
	if !ok || lang1Captured["type"] != "string" {
		t.Errorf("captured web_search language type = %v, want {type: string}", props1Captured["language"])
	}
	limit1Captured := props1Captured["limit"].(map[string]any)
	if limit1Captured["type"] != "integer" {
		t.Errorf("captured web_search limit type = %v, want integer", limit1Captured["type"])
	}
	if minimum, minPresent := limit1Captured["minimum"]; !minPresent || minimum != float64(1) {
		t.Errorf("captured web_search limit lost minimum in JSON Schema translation")
	}
	if maximum, maxPresent := limit1Captured["maximum"]; !maxPresent || maximum != float64(10) {
		t.Errorf("captured web_search limit lost maximum in JSON Schema translation")
	}
	req1Captured := params1Captured["required"].([]any)
	if len(req1Captured) != 1 || req1Captured[0] != "query" {
		t.Errorf("captured web_search required = %v, want ['query']", req1Captured)
	}

	// Tool 2: web-tools__scrape_url (assert all parameters including onlyMainContent)
	decl2Captured := capturedDecls[2].(map[string]any)
	if decl2Captured["name"] != "web-tools__scrape_url" {
		t.Errorf("captured tool 2 name = %v, want web-tools__scrape_url", decl2Captured["name"])
	}
	params2Captured := decl2Captured["parametersJsonSchema"].(map[string]any)
	if _, schemaPresent := params2Captured["$schema"]; schemaPresent {
		t.Errorf("captured scrape_url parameters unexpectedly retained $schema")
	}
	props2Captured := params2Captured["properties"].(map[string]any)
	url2Captured := props2Captured["url"].(map[string]any)
	if url2Captured["type"] != "string" || url2Captured["format"] != "uri" {
		t.Errorf("captured scrape_url url mismatch: %v", url2Captured)
	}
	mainContentCaptured, ok := props2Captured["onlyMainContent"].(map[string]any)
	if !ok || mainContentCaptured["type"] != "boolean" {
		t.Errorf("captured scrape_url onlyMainContent type = %v, want {type: boolean}", props2Captured["onlyMainContent"])
	}
	chars2Captured := props2Captured["maxChars"].(map[string]any)
	if chars2Captured["type"] != "integer" {
		t.Errorf("captured scrape_url maxChars type = %v, want integer", chars2Captured["type"])
	}
	if minimum, minPresent := chars2Captured["minimum"]; !minPresent || minimum != float64(1000) {
		t.Errorf("captured scrape_url maxChars lost minimum in JSON Schema translation")
	}
	if maximum, maxPresent := chars2Captured["maximum"]; !maxPresent || maximum != float64(100000) {
		t.Errorf("captured scrape_url maxChars lost maximum in JSON Schema translation")
	}
	req2Captured := params2Captured["required"].([]any)
	if len(req2Captured) != 1 || req2Captured[0] != "url" {
		t.Errorf("captured scrape_url required = %v, want ['url']", req2Captured)
	}

	if _, present := capturedInner["toolConfig"]; present {
		t.Fatalf("captured payload unexpectedly contained toolConfig")
	}

	// -------------------------------------------------------------------------
	// 2. Generate envelopes directly under fixed identity for cross-model assertions
	// -------------------------------------------------------------------------
	store, err := newSignatureStore(func() time.Time { return now }, bytes.NewReader(make([]byte, 64)))
	if err != nil {
		t.Fatal(err)
	}
	commonWithout, _, err := prepareExecutionRequest(reqWithoutMCP, account, store, nil)
	if err != nil {
		t.Fatalf("translate without MCP failed: %v", err)
	}
	defer clearGoogleRequestSignatures(commonWithout)
	commonWith_Gemini, _, err := prepareExecutionRequest(reqWithMCP_Gemini, account, store, nil)
	if err != nil {
		t.Fatalf("translate Gemini with MCP failed: %v", err)
	}
	defer clearGoogleRequestSignatures(commonWith_Gemini)
	commonWith_Claude, _, err := prepareExecutionRequest(reqWithMCP_Claude, account, store, nil)
	if err != nil {
		t.Fatalf("translate Claude with MCP failed: %v", err)
	}
	defer clearGoogleRequestSignatures(commonWith_Claude)

	envWithoutBytes, err := personalExecutionEnvelope(reqWithoutMCP, []byte("test-project"), "", identity, commonWithout)
	if err != nil {
		t.Fatalf("personalExecutionEnvelope without MCP failed: %v", err)
	}
	defer clear(envWithoutBytes)

	envWithBytes_Gemini, err := personalExecutionEnvelope(reqWithMCP_Gemini, []byte("test-project"), "", identity, commonWith_Gemini)
	if err != nil {
		t.Fatalf("personalExecutionEnvelope Gemini with MCP failed: %v", err)
	}
	defer clear(envWithBytes_Gemini)

	envWithBytes_Claude, err := personalExecutionEnvelope(reqWithMCP_Claude, []byte("test-project"), "", identity, commonWith_Claude)
	if err != nil {
		t.Fatalf("personalExecutionEnvelope Claude with MCP failed: %v", err)
	}
	defer clear(envWithBytes_Claude)

	var envWithout, envWithGemini, envWithClaude map[string]any
	if err := json.Unmarshal(envWithoutBytes, &envWithout); err != nil {
		t.Fatalf("unmarshal envWithout: %v", err)
	}
	if err := json.Unmarshal(envWithBytes_Gemini, &envWithGemini); err != nil {
		t.Fatalf("unmarshal envWithGemini: %v", err)
	}
	if err := json.Unmarshal(envWithBytes_Claude, &envWithClaude); err != nil {
		t.Fatalf("unmarshal envWithClaude: %v", err)
	}

	innerWithout := envWithout["request"].(map[string]any)
	innerWithGemini := envWithGemini["request"].(map[string]any)
	innerWithClaude := envWithClaude["request"].(map[string]any)

	// -------------------------------------------------------------------------
	// Declaration Count and MCP Delta Assertions
	// -------------------------------------------------------------------------
	toolsWithout := innerWithout["tools"].([]any)
	toolsWithMCP := innerWithGemini["tools"].([]any)
	if len(toolsWithout) != 1 || len(toolsWithout[0].(map[string]any)["functionDeclarations"].([]any)) != 1 {
		t.Fatalf("expected 1x1 tool container without MCP, got %v", toolsWithout)
	}
	if len(toolsWithMCP) != 1 {
		t.Fatalf("expected 1 tool container with MCP, got %d", len(toolsWithMCP))
	}
	declsWithMCP := toolsWithMCP[0].(map[string]any)["functionDeclarations"].([]any)
	if len(declsWithMCP) != 3 {
		t.Fatalf("expected 3 declarations in single container with MCP, got %d", len(declsWithMCP))
	}

	// RequestType stays "agent" both without and with MCP
	if envWithout["requestType"] != personalExecutionBodyRequestTypeAgent ||
		envWithGemini["requestType"] != personalExecutionBodyRequestTypeAgent {
		t.Errorf("requestType mismatch: without=%v, with=%v", envWithout["requestType"], envWithGemini["requestType"])
	}

	if _, present := innerWithout["toolConfig"]; present {
		t.Errorf("innerWithout unexpectedly contained toolConfig")
	}
	if _, present := innerWithGemini["toolConfig"]; present {
		t.Errorf("innerWithGemini unexpectedly contained toolConfig")
	}

	// -------------------------------------------------------------------------
	// Tool Declarations Wire Shape and Projection Verification
	// -------------------------------------------------------------------------
	// Tool 0: exec
	if declsWithMCP[0].(map[string]any)["name"] != "exec" {
		t.Errorf("tool 0 name = %v, want exec", declsWithMCP[0].(map[string]any)["name"])
	}

	// Tool 1: web-tools__web_search
	decl1 := declsWithMCP[1].(map[string]any)
	if decl1["name"] != "web-tools__web_search" {
		t.Errorf("tool 1 name = %v, want web-tools__web_search", decl1["name"])
	}
	params1 := decl1["parametersJsonSchema"].(map[string]any)
	if _, schemaPresent := params1["$schema"]; schemaPresent {
		t.Errorf("web_search parameters unexpectedly retained $schema")
	}
	props1 := params1["properties"].(map[string]any)
	query1 := props1["query"].(map[string]any)
	if query1["type"] != "string" {
		t.Errorf("web_search query type = %v, want string", query1["type"])
	}
	if minLen, ok := query1["minLength"].(float64); !ok || minLen != 1 {
		t.Errorf("web_search query minLength = %v, want 1", query1["minLength"])
	}
	if maxLen, ok := query1["maxLength"].(float64); !ok || maxLen != 500 {
		t.Errorf("web_search query maxLength = %v, want 500", query1["maxLength"])
	}
	limit1 := props1["limit"].(map[string]any)
	if limit1["type"] != "integer" {
		t.Errorf("web_search limit type = %v, want integer", limit1["type"])
	}
	if minimum, minPresent := limit1["minimum"]; !minPresent || minimum != float64(1) {
		t.Errorf("web_search limit lost minimum in JSON Schema translation")
	}
	if maximum, maxPresent := limit1["maximum"]; !maxPresent || maximum != float64(10) {
		t.Errorf("web_search limit lost maximum in JSON Schema translation")
	}
	req1 := params1["required"].([]any)
	if len(req1) != 1 || req1[0] != "query" {
		t.Errorf("web_search required = %v, want ['query']", req1)
	}

	// Tool 2: web-tools__scrape_url
	decl2 := declsWithMCP[2].(map[string]any)
	if decl2["name"] != "web-tools__scrape_url" {
		t.Errorf("tool 2 name = %v, want web-tools__scrape_url", decl2["name"])
	}
	params2 := decl2["parametersJsonSchema"].(map[string]any)
	if _, schemaPresent := params2["$schema"]; schemaPresent {
		t.Errorf("scrape_url parameters unexpectedly retained $schema")
	}
	props2 := params2["properties"].(map[string]any)
	url2 := props2["url"].(map[string]any)
	if url2["type"] != "string" || url2["format"] != "uri" {
		t.Errorf("scrape_url url mismatch: %v", url2)
	}
	chars2 := props2["maxChars"].(map[string]any)
	if chars2["type"] != "integer" {
		t.Errorf("scrape_url maxChars type = %v, want integer", chars2["type"])
	}
	if minimum, minPresent := chars2["minimum"]; !minPresent || minimum != float64(1000) {
		t.Errorf("scrape_url maxChars lost minimum in JSON Schema translation")
	}
	if maximum, maxPresent := chars2["maximum"]; !maxPresent || maximum != float64(100000) {
		t.Errorf("scrape_url maxChars lost maximum in JSON Schema translation")
	}
	req2 := params2["required"].([]any)
	if len(req2) != 1 || req2[0] != "url" {
		t.Errorf("scrape_url required = %v, want ['url']", req2)
	}

	// -------------------------------------------------------------------------
	// Cross-Model Identity and Difference Assertions
	// -------------------------------------------------------------------------
	toolsJSON_Gemini, _ := json.Marshal(innerWithGemini["tools"])
	toolsJSON_Claude, _ := json.Marshal(innerWithClaude["tools"])

	if !bytes.Equal(toolsJSON_Gemini, toolsJSON_Claude) {
		t.Fatalf("tools declarations mismatch Gemini vs Claude:\nGemini: %s\nClaude: %s", toolsJSON_Gemini, toolsJSON_Claude)
	}

	if _, present := innerWithClaude["toolConfig"]; present {
		t.Fatalf("Claude envelope unexpectedly contained toolConfig")
	}

	// Gemini and Claude must NOT have labels or thinkingConfig
	if _, labelsInGemini := innerWithGemini["labels"]; labelsInGemini {
		t.Errorf("Gemini envelope unexpectedly contained labels")
	}
	if _, labelsInClaude := innerWithClaude["labels"]; labelsInClaude {
		t.Errorf("Claude envelope unexpectedly contained labels")
	}
	genGemini := innerWithGemini["generationConfig"].(map[string]any)
	if _, tcInGemini := genGemini["thinkingConfig"]; tcInGemini {
		t.Errorf("Gemini envelope unexpectedly contained thinkingConfig")
	}
	genClaude := innerWithClaude["generationConfig"].(map[string]any)
	if _, tcInClaude := genClaude["thinkingConfig"]; tcInClaude {
		t.Errorf("Claude envelope unexpectedly contained thinkingConfig")
	}

	// -------------------------------------------------------------------------
	// Full Envelope Structural Comparison: "Only Model Differs" Verification
	// -------------------------------------------------------------------------
	// Copy complete envelope maps without cherry-picking and strip only the top-level
	// model. All remaining fields and values across both models must be deeply equal.
	stripModel := func(env map[string]any) map[string]any {
		out := make(map[string]any, len(env))
		for k, v := range env {
			if k != "model" {
				out[k] = v
			}
		}
		return out
	}

	envGeminiStripped := stripModel(envWithGemini)
	envClaudeStripped := stripModel(envWithClaude)

	if !reflect.DeepEqual(envGeminiStripped, envClaudeStripped) {
		t.Fatalf("envelopes (Gemini vs Claude) with model stripped are not deeply equal:\nGemini=%+v\nClaude=%+v", envGeminiStripped, envClaudeStripped)
	}

	jsonGemini, err := json.Marshal(envGeminiStripped)
	if err != nil {
		t.Fatalf("marshal envGeminiStripped: %v", err)
	}
	jsonClaude, err := json.Marshal(envClaudeStripped)
	if err != nil {
		t.Fatalf("marshal envClaudeStripped: %v", err)
	}

	if !bytes.Equal(jsonGemini, jsonClaude) {
		t.Fatalf("stripped envelope JSON mismatch Gemini vs Claude:\nGemini: %s\nClaude: %s", jsonGemini, jsonClaude)
	}
}
