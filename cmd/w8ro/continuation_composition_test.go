package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/core/models"
	corerouter "github.com/abenzerps/w8ro/internal/core/router"
	"github.com/abenzerps/w8ro/internal/gateway"
	"github.com/abenzerps/w8ro/internal/providers/googlegemini"
)

// One hermetic composition fixture wires the real gateway, app, production
// executor delegator and Google executor. All credentials and upstream I/O are fake.
type continuationComposition struct {
	accounts  []accounts.Account
	variant   models.ServingVariant
	identity  app.ExecutionModelIdentity
	routing   *corerouter.Router
	executor  *googlegemini.Executor
	server    *gateway.Server
	address   string
	client    *http.Client
	now       time.Time
	transport func(*http.Request) (*http.Response, error)
}

func newContinuationComposition(t *testing.T, model string, transport func(*http.Request) (*http.Response, error)) *continuationComposition {
	t.Helper()
	f := &continuationComposition{now: time.Date(2026, 10, 25, 10, 0, 0, 0, time.UTC), transport: transport}
	provider, _ := accounts.ParseProviderID("google-gemini")
	kind, _ := accounts.ParseAccountKind("personal")
	scope, _ := accounts.ParseScopeKey("personal")
	generation, _ := accounts.NewGeneration(1)
	label, _ := accounts.ParseDisplayLabel("Sentinel Continuation")
	for _, id := range []string{"sentinel-account-a", "sentinel-account-b"} {
		accountID, _ := accounts.ParseAccountID(id)
		timestamp, _ := accounts.ParseTimestamp(f.now.Add(-time.Hour).Format(time.RFC3339Nano))
		account := accounts.Account{ID: accountID, ProviderID: provider, Kind: kind, ScopeKey: scope, DisplayLabel: label, AuthenticationState: accounts.AuthenticationReady, SetupState: accounts.SetupReady, CredentialGeneration: generation, CreatedAt: timestamp, UpdatedAt: timestamp}
		if err := account.Validate(); err != nil {
			t.Fatal(err)
		}
		f.accounts = append(f.accounts, account)
	}
	f.variant = gatewayHarnessVariant(t, model)
	if strings.HasPrefix(model, "claude") {
		base := f.variant
		family, _ := models.ParseFamilyID("claude-gpt")
		f.variant, _ = models.NewServingVariant(models.ServingVariantInput{HostModelID: base.HostModelID(), ProviderModelID: base.ProviderModelID(), UpstreamExecutionModelID: base.UpstreamExecutionModelID(), FamilyID: family, DisplayName: base.DisplayName(), Capabilities: base.Capabilities(), ContextTokenLimit: base.ContextTokenLimit(), OutputTokenLimit: base.OutputTokenLimit(), Freshness: base.Freshness()})
	}
	f.identity, _ = app.NewExecutionModelIdentity(provider, f.variant)
	var err error
	f.routing, err = corerouter.NewRouter(func() time.Time { return f.now })
	if err != nil {
		t.Fatal(err)
	}
	f.restart(t)
	return f
}

func (f *continuationComposition) restart(t *testing.T) {
	t.Helper()
	if f.server != nil {
		if err := f.server.Shutdown(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	httpTransport, err := googlegemini.NewHTTPTransport(benchmarkRewriteFunc(func(request *http.Request) (*http.Response, error) {
		if strings.HasSuffix(request.URL.Path, ":fetchAvailableModels") {
			return gatewayHarnessResponse(http.StatusOK, `{"models":{},"agentModelSorts":[]}`, "application/json"), nil
		}
		return f.transport(request)
	}))
	if err != nil {
		t.Fatal(err)
	}
	f.executor, err = googlegemini.NewExecutor(f, httpTransport, func() time.Time { return f.now })
	if err != nil {
		t.Fatal(err)
	}
	registration := app.ProviderRegistration{ProviderID: f.identity.ProviderID(), Executor: f.executor}
	useCase, err := app.NewChatExecutionUseCase(f.routing, assembledProviderExecutor{registrations: []app.ProviderRegistration{registration}})
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	f.server, err = gateway.NewServer(f, f, f.routing, f, &gatewayKeyModelListResolver{}, useCase, singleIPv4Listener(listener))
	if err != nil {
		t.Fatal(err)
	}
	server := f.server
	t.Cleanup(func() {
		if err := server.Shutdown(context.Background()); err != nil {
			t.Error(err)
		}
	})
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	if err := server.MarkReady(); err != nil {
		t.Fatal(err)
	}
	f.address = "http://" + listener.Addr().String()
	f.client = &http.Client{Timeout: 30 * time.Second}
}

const (
	continuationManagementKeyRaw  = "0123456789abcdef0123456789abcdef"
	continuationManagementKeyWire = "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY"
)

func (f *continuationComposition) GatewayKeySlots() int { return 1 }
func (f *continuationComposition) CurrentGatewayCredentials(context.Context) (gateway.GatewayCredentials, error) {
	return gateway.NewGatewayCredentials([][]byte{[]byte(gatewayHarnessKey)}, nil, []byte(continuationManagementKeyRaw))
}
func (f *continuationComposition) ResolveActiveAccount(_ context.Context, id accounts.AccountID) (accounts.Account, bool, error) {
	for _, account := range f.accounts {
		if account.ID == id {
			return account, true, nil
		}
	}
	return accounts.Account{}, false, nil
}
func (f *continuationComposition) ResolveHostModel(context.Context, models.HostModelID) (gateway.HostModelResolution, app.ModelHostDisposition, error) {
	return gateway.HostModelResolution{Identity: f.identity, AvailableAccounts: append([]accounts.Account(nil), f.accounts...), Variants: f}, app.ModelHostServing, nil
}
func (f *continuationComposition) HostModelID() models.HostModelID { return f.variant.HostModelID() }
func (f *continuationComposition) Variants(accounts.AccountID) models.ServingVariants {
	result, _ := models.NewServingVariants([]models.ServingVariant{f.variant})
	return result
}
func (f *continuationComposition) UseCredential(ctx context.Context, id accounts.AccountID, consume app.CredentialUseConsumer) error {
	for _, account := range f.accounts {
		if account.ID == id {
			token := []byte("SENTINEL_TOKEN_" + id.String())
			defer clear(token)
			return consume(ctx, account, account.CredentialGeneration, token)
		}
	}
	return fmt.Errorf("sentinel account unavailable")
}
func (f *continuationComposition) request(t *testing.T, method, path, body string) (int, string) {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), method, f.address+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	token := gatewayHarnessKey
	if strings.HasPrefix(path, "/internal/") {
		token = continuationManagementKeyWire
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", "application/json")
	response, err := f.client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, string(data)
}
func continuationResponse(status int, body string) *http.Response {
	return gatewayHarnessResponse(status, body, "text/event-stream")
}
func continuationOK() *http.Response {
	return continuationResponse(http.StatusOK, "data: "+`{"response":{"candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}]}}`+"\n\n")
}
func continuationBody(model string, stream bool, calls []map[string]any) string {
	messages := []any{map[string]any{"role": "user", "content": "SENTINEL_PROMPT"}}
	if len(calls) != 0 {
		messages = append(messages, map[string]any{"role": "assistant", "content": "", "tool_calls": calls})
		for _, call := range calls {
			messages = append(messages, map[string]any{"role": "tool", "tool_call_id": call["id"], "content": "SENTINEL_RESULT"})
		}
	}
	body, _ := json.Marshal(map[string]any{"model": model, "messages": messages, "stream": stream, "tools": []any{map[string]any{"type": "function", "function": map[string]any{"name": "lookup", "parameters": map[string]any{"type": "object"}}}}})
	return string(body)
}
func continuationCall(id, args string) map[string]any {
	return map[string]any{"id": id, "type": "function", "function": map[string]any{"name": "lookup", "arguments": args}}
}
func continuationPublicCall(t *testing.T, body string) string {
	t.Helper()
	var response struct {
		Choices []struct {
			Message struct {
				ToolCalls []struct{ ID string } `json:"tool_calls"`
			}
		}
	}
	if err := json.Unmarshal([]byte(body), &response); err != nil || len(response.Choices) != 1 || len(response.Choices[0].Message.ToolCalls) != 1 {
		t.Fatal("missing public tool call")
	}
	return response.Choices[0].Message.ToolCalls[0].ID
}

// Moved from internal/gateway/continuation_leg_observability_gateway_test.go.
func TestExecutionObservationsCacheMissIsNotContinuationFailure(t *testing.T) {
	calls := 0
	f := newContinuationComposition(t, "gemini-3.8-flash-medium", func(request *http.Request) (*http.Response, error) {
		if strings.HasSuffix(request.URL.Path, ":loadCodeAssist") {
			return continuationResponse(200, `{"cloudaicompanionProject":"sentinel-project"}`), nil
		}
		calls++
		return continuationOK(), nil
	})
	id := "SENTINEL_CALL_ID_DO_NOT_LEAK"
	status, body := f.request(t, "POST", "/v1/chat/completions", continuationBody(f.HostModelID().String(), false, []map[string]any{continuationCall(id, `{"sentinel_arg":"SENTINEL_SECRET_ARG"}`)}))
	if status != 200 || calls != 1 || !strings.Contains(body, "ok") {
		t.Fatalf("cache miss status=%d calls=%d", status, calls)
	}
	status, raw := f.request(t, "GET", "/internal/v1/execution-observations", "")
	var snapshot app.ExecutionObservationSnapshot
	if status != 200 || len(raw) >= 64<<10 || json.Unmarshal([]byte(raw), &snapshot) != nil || snapshot.Validate() != nil {
		t.Fatal("invalid observation response")
	}
	for _, count := range f.executor.ExecutionObservations().Counts {
		if count.Kind == app.ExecutionObservationInternalFailure && count.Count != 0 {
			t.Fatal("cache miss became internal failure")
		}
	}
	for _, sentinel := range []string{id, "SENTINEL_SECRET_ARG", "sentinel_arg", f.accounts[0].ID.String(), f.HostModelID().String(), "lookup", "sentinel-project"} {
		if strings.Contains(raw, sentinel) {
			t.Fatal("observation leaked request identity")
		}
	}
}

// Moved from internal/gateway/continuation_leg_observability_gateway_test.go.
func TestContinuationRejectionWireCodesUnchanged(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, rejection := range []struct {
			name     string
			status   int
			body     string
			code     string
			message  string
			attempts int
		}{
			{name: "success", attempts: 1},
			{name: "invalid request", status: 400, body: `{"error":{"status":"INVALID_ARGUMENT","message":"SENTINEL_UPSTREAM_REJECTION"}}`, code: "upstream_invalid_request", message: "The upstream request was rejected as invalid.", attempts: 1},
			{name: "unexplained refusal", status: 429, body: `{"error":{"code":429,"message":"Resource has been exhausted (e.g. check quota).","status":"RESOURCE_EXHAUSTED"}}`, code: "upstream_refused", message: "The upstream service refused this request without giving a reason. If this keeps happening, update w8ro.", attempts: 2},
		} {
			t.Run(fmt.Sprintf("stream=%v/%s", stream, rejection.name), func(t *testing.T) {
				calls := 0
				f := newContinuationComposition(t, "gemini-3.8-flash-medium", func(request *http.Request) (*http.Response, error) {
					if strings.HasSuffix(request.URL.Path, ":loadCodeAssist") {
						return continuationResponse(200, `{"cloudaicompanionProject":"sentinel-project"}`), nil
					}
					calls++
					if rejection.status != 0 {
						return continuationResponse(rejection.status, rejection.body), nil
					}
					return continuationOK(), nil
				})
				status, body := f.request(t, "POST", "/v1/chat/completions", continuationBody(f.HostModelID().String(), stream, []map[string]any{continuationCall("client-generated-id", `{}`)}))
				if calls != rejection.attempts {
					t.Fatalf("upstream attempts=%d want=%d", calls, rejection.attempts)
				}
				if rejection.status == 0 {
					if status != 200 || !strings.Contains(body, "ok") || stream && !strings.Contains(body, "[DONE]") {
						t.Fatal("continuation did not complete")
					}
				} else {
					var envelope struct {
						Error struct{ Code, Type, Message string }
					}
					if status != 400 || json.Unmarshal([]byte(body), &envelope) != nil || envelope.Error.Code != rejection.code || envelope.Error.Type != "invalid_request_error" || envelope.Error.Message != rejection.message {
						t.Fatalf("upstream envelope changed: %d/%s", status, body)
					}
					if strings.Contains(body, "SENTINEL_UPSTREAM_REJECTION") {
						t.Fatal("upstream body leaked")
					}
				}
			})
		}
	}
}

func TestContinuationSplitCallsUseCurrentAccountAndSafeWire(t *testing.T) {
	for _, model := range []string{"gemini-3.8-flash-medium", "claude-sonnet-5-5-low"} {
		for _, outcome := range []string{"preferred", "failover", "disabled", "cooldown", "restart", "idle", "unknown"} {
			t.Run(model+"/"+outcome, func(t *testing.T) {
				calls := 0
				var f *continuationComposition
				f = newContinuationComposition(t, model, func(request *http.Request) (*http.Response, error) {
					if strings.HasSuffix(request.URL.Path, ":loadCodeAssist") {
						return continuationResponse(200, `{"cloudaicompanionProject":"sentinel-project"}`), nil
					}
					calls++
					if calls == 1 {
						return continuationResponse(200, "data: "+`{"response":{"candidates":[{"content":{"parts":[{"functionCall":{"id":"sentinel-upstream-id","name":"lookup","args":{"items":[1,2]}},"thoughtSignature":"SENTINEL_PRIVATE_SIGNATURE"}]},"finishReason":"STOP"}]}}`+"\n\n"), nil
					}
					var wire struct {
						Request struct {
							Contents []struct {
								Role  string
								Parts []struct {
									FunctionCall *struct {
										ID   string
										Name string
										Args map[string]any
									}
									FunctionResponse *struct {
										ID   string
										Name string
									}
									ThoughtSignature string
								}
							}
						}
					}
					if err := json.NewDecoder(request.Body).Decode(&wire); err != nil {
						t.Fatal(err)
					}
					if len(wire.Request.Contents) != 3 || wire.Request.Contents[1].Role != "model" || len(wire.Request.Contents[1].Parts) != 2 || wire.Request.Contents[2].Role != "user" || len(wire.Request.Contents[2].Parts) != 2 {
						t.Fatal("split calls/responses were not grouped")
					}
					parts := wire.Request.Contents[1].Parts
					replies := wire.Request.Contents[2].Parts
					for index := range 2 {
						if parts[index].FunctionCall == nil || replies[index].FunctionResponse == nil || parts[index].FunctionCall.ID != replies[index].FunctionResponse.ID || replies[index].FunctionResponse.Name != "lookup" {
							t.Fatal("wire call/result identity mismatch")
						}
						items, ok := parts[index].FunctionCall.Args["items"].([]any)
						if !ok || len(items) != 1 || items[0] != float64(index+1) {
							t.Fatal("split arguments changed during translation")
						}
						if parts[index].ThoughtSignature == "SENTINEL_PRIVATE_SIGNATURE" {
							t.Fatal("changed arguments replayed real signature")
						}
					}
					if parts[1].ThoughtSignature != "" {
						t.Fatal("second split call carried signature")
					}
					want := ""
					if strings.HasPrefix(model, "gemini") {
						want = "skip_thought_signature_validator"
					}
					if parts[0].ThoughtSignature != want {
						t.Fatal("wrong family signature fallback")
					}
					if outcome == "failover" && (calls == 2 || calls == 3) {
						if !strings.Contains(request.Header.Get("Authorization"), "sentinel-account-a") {
							t.Fatal("preferred account was not tried first")
						}
						return continuationResponse(401, `{"error":{"status":"UNAUTHENTICATED"}}`), nil
					}
					if outcome == "preferred" && !strings.Contains(request.Header.Get("Authorization"), "sentinel-account-a") {
						t.Fatal("active account overrode continuation preference")
					}
					if (outcome == "failover" || outcome == "disabled" || outcome == "cooldown" || outcome == "restart" || outcome == "idle" || outcome == "unknown") && !strings.Contains(request.Header.Get("Authorization"), "sentinel-account-b") {
						t.Fatal("unavailable preference blocked fallback")
					}
					return continuationOK(), nil
				})
				status, body := f.request(t, "POST", "/v1/chat/completions", continuationBody(model, false, nil))
				if status != 200 {
					t.Fatalf("seed status=%d body=%s", status, body)
				}
				id := continuationPublicCall(t, body)
				if strings.Contains(body, "SENTINEL_PRIVATE_SIGNATURE") {
					t.Fatal("signature leaked")
				}
				if err := f.routing.ApplyActivation(f.accounts[1]); err != nil {
					t.Fatal(err)
				}
				switch outcome {
				case "restart":
					f.restart(t)
				case "idle":
					f.now = f.now.Add(24 * time.Hour)
				case "unknown":
					id = "client-generated-first"
				case "disabled":
					f.accounts[0].ManualInactive = true
				case "cooldown":
					f.routing.ApplyFailure(f.candidate(t, f.accounts[0].ID), corerouter.ExecutionFailureRateLimited, nil, false, []accounts.AccountID{f.accounts[0].ID})
				}
				status, body = f.request(t, "POST", "/v1/chat/completions", continuationBody(model, false, []map[string]any{continuationCall(id, `{"items":[1]}`), continuationCall("client-generated-second", `{"items":[2]}`)}))
				expected := 2
				if outcome == "failover" {
					expected += 2
				}
				if status != 200 || calls != expected || !strings.Contains(body, "ok") {
					t.Fatalf("split status=%d calls=%d body=%s", status, calls, body)
				}
			})
		}
	}
}

func TestContinuationAccountFallbackNeverReplaysForeignSignature(t *testing.T) {
	for _, model := range []string{"gemini-3.8-flash-medium", "claude-sonnet-5-5-low"} {
		t.Run(model, func(t *testing.T) {
			calls := 0
			f := newContinuationComposition(t, model, func(request *http.Request) (*http.Response, error) {
				if strings.HasSuffix(request.URL.Path, ":loadCodeAssist") {
					return continuationResponse(200, `{"cloudaicompanionProject":"sentinel-project"}`), nil
				}
				calls++
				if calls == 1 {
					return continuationResponse(200, "data: "+`{"response":{"candidates":[{"content":{"parts":[{"functionCall":{"id":"sentinel-upstream-id","name":"lookup","args":{}},"thoughtSignature":"SENTINEL_ACCOUNT_A_SIGNATURE"}]},"finishReason":"STOP"}]}}`+"\n\n"), nil
				}
				data, err := io.ReadAll(request.Body)
				if err != nil {
					t.Fatal(err)
				}
				if calls == 2 || calls == 3 {
					if !strings.Contains(string(data), "SENTINEL_ACCOUNT_A_SIGNATURE") || !strings.Contains(string(data), "sentinel-upstream-id") || !strings.Contains(request.Header.Get("Authorization"), "sentinel-account-a") {
						t.Fatal("source account lost its captured signature/ID")
					}
					// Zero-delay capacity recovery exercises retry + failover without
					// introducing wall-clock jitter into this composition test.
					return continuationResponse(429, `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"MODEL_OVERLOADED"},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"0s"}]}}`), nil
				}
				if calls != 4 || !strings.Contains(request.Header.Get("Authorization"), "sentinel-account-b") || strings.Contains(string(data), "SENTINEL_ACCOUNT_A_SIGNATURE") || strings.Contains(string(data), "sentinel-upstream-id") {
					t.Fatal("cross-account continuation replayed private source data")
				}
				if strings.Contains(string(data), "skip_thought_signature_validator") != strings.HasPrefix(model, "gemini") {
					t.Fatal("wrong cross-account fallback")
				}
				return continuationOK(), nil
			})
			status, body := f.request(t, "POST", "/v1/chat/completions", continuationBody(model, false, nil))
			if status != 200 {
				t.Fatal("seed failed")
			}
			id := continuationPublicCall(t, body)
			if err := f.routing.ApplyActivation(f.accounts[1]); err != nil {
				t.Fatal(err)
			}
			status, body = f.request(t, "POST", "/v1/chat/completions", continuationBody(model, false, []map[string]any{continuationCall(id, `{}`)}))
			if status != 200 || calls != 4 || !strings.Contains(body, "ok") {
				t.Fatalf("fallback=%d/%d", status, calls)
			}
		})
	}
}

func TestContinuationMoreThan2048CallsWithinIdleWindow(t *testing.T) {
	calls := 0
	f := newContinuationComposition(t, "gemini-3.8-flash-medium", func(request *http.Request) (*http.Response, error) {
		if strings.HasSuffix(request.URL.Path, ":loadCodeAssist") {
			return continuationResponse(200, `{"cloudaicompanionProject":"sentinel-project"}`), nil
		}
		calls++
		if calls == 1 {
			parts := make([]any, 2050)
			for index := range parts {
				parts[index] = map[string]any{"functionCall": map[string]any{"name": "lookup", "args": map[string]any{}, "id": fmt.Sprintf("sentinel-upstream-%d", index)}}
			}
			data, _ := json.Marshal(map[string]any{"response": map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"parts": parts}, "finishReason": "STOP"}}}})
			return continuationResponse(200, "data: "+string(data)+"\n\n"), nil
		}
		return continuationOK(), nil
	})
	status, body := f.request(t, "POST", "/v1/chat/completions", continuationBody(f.HostModelID().String(), false, nil))
	var response struct {
		Choices []struct {
			Message struct {
				ToolCalls []struct{ ID string } `json:"tool_calls"`
			}
		}
	}
	if status != 200 || json.Unmarshal([]byte(body), &response) != nil || len(response.Choices) != 1 || len(response.Choices[0].Message.ToolCalls) != 2050 {
		t.Fatalf("capacity status=%d", status)
	}
	f.now = f.now.Add(23 * time.Hour)
	// The first published ID was evicted; both its result and a retained ID must continue.
	public := response.Choices[0].Message.ToolCalls
	status, body = f.request(t, "POST", "/v1/chat/completions", continuationBody(f.HostModelID().String(), false, []map[string]any{continuationCall(public[0].ID, `{}`), continuationCall(public[2049].ID, `{}`)}))
	if status != 200 || calls != 2 || !strings.Contains(body, "ok") {
		t.Fatalf("evicted continuation=%d/%d", status, calls)
	}
}

type compositionPreferenceSpy struct {
	calls    int
	provider accounts.ProviderID
	ids      []string
	account  accounts.AccountID
}

func (*compositionPreferenceSpy) Execute(context.Context, accounts.Account, app.ExecutionRequest, app.ExecutionEventConsumer) app.ExecutionFailure {
	return app.NoExecutionFailure()
}
func (spy *compositionPreferenceSpy) PreferredAccount(provider accounts.ProviderID, ids []string) (accounts.AccountID, bool) {
	spy.calls++
	spy.provider = provider
	spy.ids = append([]string(nil), ids...)
	return spy.account, true
}
func TestAssembledExecutorDelegatesOnlyRequestedProviderPreference(t *testing.T) {
	a, _ := accounts.ParseProviderID("provider-a")
	b, _ := accounts.ParseProviderID("provider-b")
	id, _ := accounts.ParseAccountID("sentinel-account")
	first, second := &compositionPreferenceSpy{account: id}, &compositionPreferenceSpy{account: id}
	executor := assembledProviderExecutor{registrations: []app.ProviderRegistration{{ProviderID: a, Executor: first}, {ProviderID: b, Executor: second}}}
	got, found := executor.PreferredAccount(b, []string{"sentinel-call"})
	if !found || got != id || first.calls != 0 || second.calls != 1 || second.provider != b || len(second.ids) != 1 || second.ids[0] != "sentinel-call" {
		t.Fatal("preference delegation crossed provider scope")
	}
	executor.registrations[1].Executor = nil
	if _, found := executor.PreferredAccount(b, []string{"sentinel-call"}); found {
		t.Fatal("absent optional capability produced preference")
	}
	unknown, _ := accounts.ParseProviderID("unknown-provider")
	if _, found := executor.PreferredAccount(unknown, []string{"sentinel-call"}); found {
		t.Fatal("unknown provider produced preference")
	}
}

func (f *continuationComposition) candidate(t *testing.T, id accounts.AccountID) corerouter.Candidate {
	t.Helper()
	offering, err := corerouter.NewOfferingKey(f.identity.ProviderID(), f.variant.ProviderModelID())
	if err != nil {
		t.Fatal(err)
	}
	values, err := f.routing.ResolveCandidates(offering, f.accounts, f, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, candidate := range values {
		if candidate.Account().ID == id {
			return candidate
		}
	}
	t.Fatal("missing candidate")
	return corerouter.Candidate{}
}
