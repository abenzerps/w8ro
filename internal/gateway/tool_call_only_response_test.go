package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/core/models"
	corerouter "github.com/abenzerps/w8ro/internal/core/router"
	"github.com/abenzerps/w8ro/internal/providers/googlegemini"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

type testCredentialPort struct {
	account accounts.Account
	token   []byte
}

func (port *testCredentialPort) UseCredential(
	ctx context.Context,
	accountID accounts.AccountID,
	consumer app.CredentialUseConsumer,
) error {
	if consumer == nil || accountID != port.account.ID {
		return errors.New("safe_test_credential_failure")
	}
	return consumer(ctx, port.account, port.account.CredentialGeneration, port.token)
}

func TestToolCallOnlyEndToEndStreamingSSEFrameSequence(t *testing.T) {
	t.Parallel()

	// 1. Construct Personal Google Gemini account & host model resolution fixture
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
	if err := account.Validate(); err != nil {
		t.Fatalf("account.Validate: %v", err)
	}

	host, _ := models.ParseHostModelID("chat-host-model")
	providerModel, _ := models.ParseProviderModelID("gpt-oss-120b-medium")
	upstreamModel, _ := models.ParseUpstreamExecutionModelID("gpt-oss-120b-medium")
	family, _ := models.ParseFamilyID("gpt-oss")
	display, _ := models.ParseDisplayName("Personal Tool Model")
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
	variants, err := models.NewServingVariants([]models.ServingVariant{variant})
	if err != nil {
		t.Fatalf("NewServingVariants: %v", err)
	}
	accessor := &controlVariantAccessor{
		host:      host,
		byAccount: map[accounts.AccountID]models.ServingVariants{account.ID: variants},
	}
	resolution := HostModelResolution{
		Identity: identity, AvailableAccounts: []accounts.Account{account}, Variants: accessor,
	}

	keys := &controlKeyProvider{key: []byte(controlTestKey)}
	resolver := &chatResolverFake{resolution: resolution, found: true}

	// 2. Synthetic Personal SSE payload for a first-turn tool-call-only response.
	sseData := `{"response":{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"lookup","args":{"key":"SENTINEL"}},"thoughtSignature":"SENTINEL_PERSONAL_WIRE_SIGNATURE"}]},"finishReason":"STOP"}]}}`

	calls := 0
	transport, err := googlegemini.NewHTTPTransport(roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"cloudaicompanionProject":"personal-project"}`)),
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader("data: " + sseData + "\n\n")),
		}, nil
	}))
	if err != nil {
		t.Fatalf("googlegemini.NewHTTPTransport: %v", err)
	}

	credentials := &testCredentialPort{account: account, token: []byte("SENTINEL_TOKEN")}
	executor, err := googlegemini.NewExecutor(credentials, transport, func() time.Time { return now })
	if err != nil {
		t.Fatalf("googlegemini.NewExecutor: %v", err)
	}

	var executionFailure app.ExecutionFailure
	execution := &chatExecutionFake{
		execute: func(
			ctx context.Context,
			request app.ExecutionRequest,
			available []accounts.Account,
			_ corerouter.VariantAccessor,
			consumer app.ExecutionEventConsumer,
		) app.ExecutionFailure {
			executionFailure = executor.Execute(ctx, available[0], request, func(event app.ExecutionEvent) error {
				if event.Kind() == app.ExecutionEventToolCall {
					var err error
					event, err = app.WithExecutionEventSourceAccount(event, available[0].ID)
					if err != nil {
						return err
					}
				}
				return consumer(event)
			})
			return executionFailure
		},
	}

	server := chatTestServer(t, keys, resolver, execution, StatusReady)

	// 3. Drive end-to-end streaming chat HTTP request through gateway handler
	reqBody := `{"model":"chat-host-model","messages":[{"role":"user","content":"hello"}],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object","properties":{"key":{"type":"string"}},"required":["key"]}}}],"stream":true}`
	httpRequest := authenticatedChatHTTPRequest(t, reqBody)
	responseWriter := newRecordingFlusher()

	server.httpServer.Handler.ServeHTTP(responseWriter, httpRequest)

	if responseWriter.statusCode() != http.StatusOK {
		t.Fatalf("status code = %d, want %d. Body: %s", responseWriter.statusCode(), http.StatusOK, responseWriter.bodyString())
	}
	if fact, present := executionFailure.Fact(); present {
		t.Fatalf("Personal tool-call execution failure = %s", fact)
	}
	if executionFailure.Validate() != nil {
		t.Fatal("Personal tool-call execution returned an invalid success value")
	}

	rawSSE := responseWriter.bodyString()

	// 4. Parse SSE frames (separated by "\n\n")
	frames := strings.Split(strings.TrimSuffix(rawSSE, "\n\n"), "\n\n")
	if len(frames) != 3 {
		t.Fatalf("frame count = %d, want 3. Raw frames:\n%v", len(frames), frames)
	}

	// -------------------------------------------------------------------------
	// Frame 1: ToolCall delta chunk
	// -------------------------------------------------------------------------
	if !strings.HasPrefix(frames[0], "data: ") {
		t.Fatalf("frame 1 prefix invalid: %q", frames[0])
	}
	frame1JSON := strings.TrimPrefix(frames[0], "data: ")
	var f1Map map[string]any
	if err := json.Unmarshal([]byte(frame1JSON), &f1Map); err != nil {
		t.Fatalf("frame 1 json unmarshal: %v", err)
	}

	f1ID, _ := f1Map["id"].(string)
	if !strings.HasPrefix(f1ID, "chatcmpl-") || len(f1ID) != len("chatcmpl-")+32 {
		t.Errorf("frame 1 id = %q, want chatcmpl- + 32 hex", f1ID)
	}
	f1Created, ok := f1Map["created"].(float64)
	if !ok {
		t.Errorf("frame 1 created = %T (%v), want numeric unix seconds", f1Map["created"], f1Map["created"])
	}
	if f1Map["object"] != "chat.completion.chunk" {
		t.Errorf("frame 1 object = %v, want chat.completion.chunk", f1Map["object"])
	}

	f1Choices := f1Map["choices"].([]any)
	if len(f1Choices) != 1 {
		t.Fatalf("frame 1 choices len = %d, want 1", len(f1Choices))
	}
	f1Choice := f1Choices[0].(map[string]any)
	if f1Choice["index"].(float64) != 0 {
		t.Errorf("frame 1 choice index = %v, want 0", f1Choice["index"])
	}
	if f1Choice["finish_reason"] != nil {
		t.Errorf("frame 1 finish_reason = %v, want nil", f1Choice["finish_reason"])
	}

	f1Delta := f1Choice["delta"].(map[string]any)
	if f1Delta["role"] != "assistant" {
		t.Errorf("frame 1 delta role = %v, want assistant", f1Delta["role"])
	}
	_, f1HasContent := f1Delta["content"]
	if f1HasContent {
		t.Errorf("frame 1 delta has 'content' key unexpectedly: %v", f1Delta["content"])
	}

	f1ToolCallsVal, f1HasToolCalls := f1Delta["tool_calls"]
	if !f1HasToolCalls {
		t.Fatalf("frame 1 delta missing 'tool_calls' key")
	}
	f1ToolCallsArr := f1ToolCallsVal.([]any)
	if len(f1ToolCallsArr) != 1 {
		t.Fatalf("frame 1 tool_calls len = %d, want 1", len(f1ToolCallsArr))
	}

	toolCall0 := f1ToolCallsArr[0].(map[string]any)
	if toolCall0["index"].(float64) != 0 {
		t.Errorf("tool_calls[0].index = %v, want 0", toolCall0["index"])
	}
	callID, _ := toolCall0["id"].(string)
	if !strings.HasPrefix(callID, "call") || strings.HasPrefix(callID, "call_") || len(callID) != 36 {
		t.Errorf("tool_calls[0].id = %q, want 'call' prefix without underscore and len 36", callID)
	}
	if toolCall0["type"] != "function" {
		t.Errorf("tool_calls[0].type = %v, want function", toolCall0["type"])
	}

	fnObj := toolCall0["function"].(map[string]any)
	if fnObj["name"] != "lookup" {
		t.Errorf("function.name = %v, want lookup", fnObj["name"])
	}
	expectedArgs := `{"key":"SENTINEL"}`
	if fnObj["arguments"] != expectedArgs {
		t.Errorf("function.arguments = %v, want %v", fnObj["arguments"], expectedArgs)
	}

	// -------------------------------------------------------------------------
	// Frame 2: Finish chunk
	// -------------------------------------------------------------------------
	if !strings.HasPrefix(frames[1], "data: ") {
		t.Fatalf("frame 2 prefix invalid: %q", frames[1])
	}
	frame2JSON := strings.TrimPrefix(frames[1], "data: ")
	var f2Map map[string]any
	if err := json.Unmarshal([]byte(frame2JSON), &f2Map); err != nil {
		t.Fatalf("frame 2 json unmarshal: %v", err)
	}

	if f2Map["id"] != f1ID {
		t.Errorf("frame 2 id = %v, want %q", f2Map["id"], f1ID)
	}
	if f2Map["created"] != f1Created {
		t.Errorf("frame 2 created = %v, want %v", f2Map["created"], f1Created)
	}
	if f2Map["object"] != "chat.completion.chunk" {
		t.Errorf("frame 2 object = %v, want chat.completion.chunk", f2Map["object"])
	}

	f2Choices := f2Map["choices"].([]any)
	if len(f2Choices) != 1 {
		t.Fatalf("frame 2 choices len = %d, want 1", len(f2Choices))
	}
	f2Choice := f2Choices[0].(map[string]any)
	if f2Choice["index"].(float64) != 0 {
		t.Errorf("frame 2 choice index = %v, want 0", f2Choice["index"])
	}
	if f2Choice["finish_reason"] != "tool_calls" {
		t.Errorf("frame 2 finish_reason = %v, want tool_calls", f2Choice["finish_reason"])
	}

	f2Delta := f2Choice["delta"].(map[string]any)
	if len(f2Delta) != 0 {
		t.Errorf("frame 2 delta = %v, want empty object {}", f2Delta)
	}
	_, f2HasContent := f2Delta["content"]
	if f2HasContent {
		t.Errorf("frame 2 delta has 'content' key unexpectedly")
	}

	// -------------------------------------------------------------------------
	// Frame 3: Closing [DONE] sentinel
	// -------------------------------------------------------------------------
	if frames[2] != "data: [DONE]" {
		t.Errorf("frame 3 sentinel = %q, want 'data: [DONE]'", frames[2])
	}
}
