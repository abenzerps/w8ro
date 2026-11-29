package googlegemini

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
)

func TestPersonalOptionalSignatureRoundTripOmitsAbsentField(t *testing.T) {
	account := executionTestAccount(t, personalKind, personalScope)
	base := executionTestRequest(
		t, "gemini",
		account,
		"gemini-personal-optional-signature",
		true,
		continuationTestTools(t),
	)
	chunk, err := translatePersonalGoogleExecutionEvent([]byte(
		`{"response":{"candidates":[{"content":{"parts":[` +
			`{"functionCall":{"name":"lookup_weather","args":{"city":"Istanbul"}},` +
			`"thoughtSignature":"SENTINEL_STORED_SIGNATURE"},` +
			`{"functionCall":{"name":"lookup_time","args":{"city":"Istanbul"},` +
			`"unknownResponseField":{"bounded":true}}}` +
			`]}}]}}`,
	))
	defer chunk.dispose()
	if err != nil || len(chunk.tools) != 2 {
		t.Fatalf("Personal optional-signature response: tools=%d err=%v", len(chunk.tools), err)
	}
	store, err := newSignatureStore(
		func() time.Time { return executionTestNow },
		&incrementingEntropy{},
	)
	if err != nil {
		t.Fatal(err)
	}
	puts := make([]continuationPut, 0, len(chunk.tools))
	for index := range chunk.tools {
		arguments := chunk.tools[index].arguments.JSON()
		defer clear(arguments)
		puts = append(puts, continuationPut{
			binding: continuationBinding{accountID: account.ID, upstream: base.Model().Variant().UpstreamExecutionModelID()},
			name:    chunk.tools[index].name.String(), arguments: arguments,
			signature: chunk.tools[index].signature,
		})
	}
	publicIDs, err := store.putBatch(puts)
	if err != nil || len(publicIDs) != 2 {
		t.Fatalf("Personal optional-signature store: ids=%v err=%v", publicIDs, err)
	}
	calls := make([]app.ToolCall, 0, len(chunk.tools))
	for index := range chunk.tools {
		call, callErr := app.NewToolCall(
			publicIDs[index],
			chunk.tools[index].name,
			chunk.tools[index].arguments,
		)
		if callErr != nil {
			t.Fatal(callErr)
		}
		calls = append(calls, call)
	}
	request := continuationRequest(
		t,
		base,
		[]app.ExecutionMessage{
			base.Messages()[0],
			assistantToolCallMessage(t, calls),
			toolResultMessage(t, calls, []string{"sunny", "12:00"}),
		},
		&account.ID,
	)
	common, _, err := prepareExecutionRequest(request, account, store, nil)
	defer clearGoogleRequestSignatures(common)
	if err != nil {
		t.Fatalf("Personal optional-signature request translation: err=%v", err)
	}
	envelope, err := personalExecutionEnvelope(
		request,
		[]byte("personal-project"),
		"",
		fixedPersonalExecutionIdentity(),
		common,
	)
	defer clear(envelope)
	if err != nil {
		t.Fatal(err)
	}
	storedSignature := "SENTINEL_STORED_SIGNATURE"
	assertPersonalContinuationSignatures(t, envelope, map[string]*string{
		"lookup_weather": &storedSignature,
		"lookup_time":    nil,
	})
	for _, publicID := range publicIDs {
		if bytes.Contains(envelope, []byte(publicID)) {
			t.Fatal("public tool-call ID crossed into Personal continuation envelope")
		}
	}
}

func assertPersonalContinuationSignatures(
	t *testing.T,
	envelope []byte,
	want map[string]*string,
) {
	t.Helper()
	var outer struct {
		Request json.RawMessage `json:"request"`
	}
	if json.Unmarshal(envelope, &outer) != nil || len(outer.Request) == 0 {
		t.Fatal("invalid Personal continuation envelope")
	}
	var request struct {
		Contents []struct {
			Parts []json.RawMessage `json:"parts"`
		} `json:"contents"`
	}
	if json.Unmarshal(outer.Request, &request) != nil {
		t.Fatal("invalid Personal continuation request")
	}
	seen := make(map[string]struct{}, len(want))
	for _, content := range request.Contents {
		for _, rawPart := range content.Parts {
			var fields map[string]json.RawMessage
			if json.Unmarshal(rawPart, &fields) != nil {
				t.Fatal("invalid Personal continuation part")
			}
			rawFunctionCall, present := fields["functionCall"]
			if !present {
				continue
			}
			var functionCall struct {
				Name string `json:"name"`
			}
			if json.Unmarshal(rawFunctionCall, &functionCall) != nil {
				t.Fatal("invalid Personal continuation function call")
			}
			wantSignature, expected := want[functionCall.Name]
			if !expected {
				t.Fatalf("unexpected Personal continuation function call %q", functionCall.Name)
			}
			if _, duplicate := seen[functionCall.Name]; duplicate {
				t.Fatalf("duplicate Personal continuation function call %q", functionCall.Name)
			}
			seen[functionCall.Name] = struct{}{}
			rawSignature, signaturePresent := fields["thoughtSignature"]
			if wantSignature == nil {
				if signaturePresent {
					t.Fatalf(
						"unsigned Personal function call emitted thoughtSignature=%s",
						rawSignature,
					)
				}
				continue
			}
			var signature string
			if !signaturePresent ||
				json.Unmarshal(rawSignature, &signature) != nil ||
				signature != *wantSignature {
				t.Fatalf(
					"Personal function call %q signature=%q present=%t",
					functionCall.Name,
					signature,
					signaturePresent,
				)
			}
		}
	}
	if len(seen) != len(want) {
		t.Fatalf("Personal continuation calls = %v, want %v", seen, want)
	}
}

// TestPersonalUpstreamFunctionCallIDByteExactReplayAndParallelSeparation
// pins the upstream ID replay guarantee: a captured Google Personal upstream
// functionCall.id is written byte-exact to both the historical
// functionCall.id and the matching functionResponse.id, two parallel tool
// calls keep their own IDs one-to-one, a thought signature captured on the
// same call replays alongside it unaffected, and the public tool-call
// ID (call<32hex>) never crosses into the Google continuation payload. The lookup_time
// leg's ID is deliberately a marshal-stable but lexically escaped JSON
// string so this test also proves capture/store/replay
// preserve the exact escaped raw bytes end to end rather than a decoded or
// re-normalized form -- the counterpart to the fail-closed rejection tests
// for non-marshal-stable values.
func TestPersonalUpstreamFunctionCallIDByteExactReplayAndParallelSeparation(t *testing.T) {
	account := executionTestAccount(t, personalKind, personalScope)
	base := executionTestRequest(
		t, "gemini", account, "gemini-personal-upstream-id", true, continuationTestTools(t),
	)
	chunk, err := translatePersonalGoogleExecutionEvent([]byte(
		`{"response":{"candidates":[{"content":{"parts":[` +
			`{"functionCall":{"name":"lookup_weather","args":{"city":"Istanbul"},` +
			`"id":"toolu_vrtx_SENTINEL_WEATHER"},"thoughtSignature":"SENTINEL_SIGNATURE_WEATHER"},` +
			// This ID is deliberately lexically escaped
			// (\u0074 = 't') rather than canonical ASCII. It is
			// marshal-stable (encoding/json.Marshal leaves \uXXXX escapes
			// untouched) and must survive capture/store/replay with these
			// exact escaped raw bytes -- not decoded, not re-escaped, not
			// normalized to plain "toolu_...".
			`{"functionCall":{"name":"lookup_time","args":{"city":"Istanbul"},` +
			`"id":"\u0074oolu_vrtx_SENTINEL_ESCAPED"},"thoughtSignature":"SENTINEL_SIGNATURE_TIME"}` +
			`]}}]}}`,
	))
	defer chunk.dispose()
	if err != nil || len(chunk.tools) != 2 {
		t.Fatalf("Personal upstream id response: tools=%d err=%v", len(chunk.tools), err)
	}
	store, err := newSignatureStore(
		func() time.Time { return executionTestNow },
		&incrementingEntropy{},
	)
	if err != nil {
		t.Fatal(err)
	}
	puts := make([]continuationPut, 0, len(chunk.tools))
	for index := range chunk.tools {
		arguments := chunk.tools[index].arguments.JSON()
		defer clear(arguments)
		puts = append(puts, continuationPut{
			binding: continuationBinding{accountID: account.ID, upstream: base.Model().Variant().UpstreamExecutionModelID()},
			name:    chunk.tools[index].name.String(), arguments: arguments,
			signature: chunk.tools[index].signature, upstreamCallID: chunk.tools[index].upstreamCallID,
		})
	}
	publicIDs, err := store.putBatch(puts)
	if err != nil || len(publicIDs) != 2 {
		t.Fatalf("Personal upstream id store: ids=%v err=%v", publicIDs, err)
	}
	calls := make([]app.ToolCall, 0, len(chunk.tools))
	for index := range chunk.tools {
		call, callErr := app.NewToolCall(publicIDs[index], chunk.tools[index].name, chunk.tools[index].arguments)
		if callErr != nil {
			t.Fatal(callErr)
		}
		calls = append(calls, call)
	}
	request := continuationRequest(
		t,
		base,
		[]app.ExecutionMessage{
			base.Messages()[0],
			assistantToolCallMessage(t, calls),
			toolResultMessage(t, calls, []string{"sunny", "12:00"}),
		},
		&account.ID,
	)
	common, _, err := translateExecutionRequest(request, account, store)
	defer clear(common)
	if err != nil {
		t.Fatalf("Personal upstream id request translation: err=%v", err)
	}
	assertUpstreamCallIDReplay(t, common, map[string]upstreamCallIDExpectation{
		"lookup_weather": {id: []byte(`"toolu_vrtx_SENTINEL_WEATHER"`), signature: "SENTINEL_SIGNATURE_WEATHER"},
		"lookup_time":    {id: []byte(`"\u0074oolu_vrtx_SENTINEL_ESCAPED"`), signature: ""},
	})
	for _, publicID := range publicIDs {
		if bytes.Contains(common, []byte(publicID)) {
			t.Fatal("public tool-call ID crossed into Google continuation payload")
		}
	}
}

type upstreamCallIDExpectation struct {
	// id is the exact raw JSON-encoded literal (quotes included) as it
	// appeared in the upstream fixture -- e.g. `"toolu_vrtx_SENTINEL"` --
	// never a Go string re-marshaled by the assertion itself. Re-marshaling
	// an expected Go string would apply the same HTML-escaping transform
	// encoding/json.Marshal applies to the captured bytes, which would mask
	// exactly the byte-exact drift this check exists to prevent.
	id        []byte
	signature string
}

// assertUpstreamCallIDReplay parses a raw (unwrapped) translated Google
// request body and, per named tool call, verifies the historical
// functionCall.id and the matching functionResponse.id are both present and
// byte-exact equal to each other and to the expected raw captured upstream
// ID bytes, alongside the expected thought signature on the same
// functionCall part.
func assertUpstreamCallIDReplay(t *testing.T, body []byte, want map[string]upstreamCallIDExpectation) {
	t.Helper()
	var request struct {
		Contents []struct {
			Parts []struct {
				FunctionCall *struct {
					Name string          `json:"name"`
					ID   json.RawMessage `json:"id"`
				} `json:"functionCall"`
				FunctionResponse *struct {
					Name string          `json:"name"`
					ID   json.RawMessage `json:"id"`
				} `json:"functionResponse"`
				ThoughtSignature string `json:"thoughtSignature"`
			} `json:"parts"`
		} `json:"contents"`
	}
	if json.Unmarshal(body, &request) != nil {
		t.Fatal("invalid captured continuation request")
	}
	type observed struct {
		callID      json.RawMessage
		responseID  json.RawMessage
		signature   string
		sawCall     bool
		sawResponse bool
	}
	seen := make(map[string]*observed, len(want))
	for _, content := range request.Contents {
		for _, part := range content.Parts {
			if part.FunctionCall != nil {
				entry := seen[part.FunctionCall.Name]
				if entry == nil {
					entry = &observed{}
					seen[part.FunctionCall.Name] = entry
				}
				entry.callID = part.FunctionCall.ID
				entry.signature = part.ThoughtSignature
				entry.sawCall = true
			}
			if part.FunctionResponse != nil {
				entry := seen[part.FunctionResponse.Name]
				if entry == nil {
					entry = &observed{}
					seen[part.FunctionResponse.Name] = entry
				}
				entry.responseID = part.FunctionResponse.ID
				entry.sawResponse = true
			}
		}
	}
	for name, expect := range want {
		entry := seen[name]
		if entry == nil || !entry.sawCall || !entry.sawResponse ||
			!bytes.Equal(entry.callID, expect.id) || !bytes.Equal(entry.responseID, expect.id) ||
			!bytes.Equal(entry.callID, entry.responseID) || entry.signature != expect.signature {
			t.Fatalf(
				"upstream call ID/signature replay mismatch for %q: entry=%+v want=%+v",
				name, entry, expect,
			)
		}
	}
	if len(seen) != len(want) {
		t.Fatalf("upstream call ID replay observed %d function names, want %d", len(seen), len(want))
	}
}

func TestExecutorNonStreamToolCallUsesBoundedSharedPath(t *testing.T) {
	account := executionTestAccount(t, personalKind, personalScope)
	request := executionTestRequest(
		t, "gemini", account, "publishers/google/models/gemini-continuation-collected", false, continuationTestTools(t),
	)
	consumed := 0
	consumerCallsAtReturn := -1
	var events []app.ExecutionEvent
	transport, _ := NewHTTPTransport(personalProjectRoundTrip(func(*http.Request) (*http.Response, error) {
		consumerCallsAtReturn = consumed
		return response(http.StatusOK,
			"data: {\"candidates\":[{\"content\":{\"parts\":["+
				"{\"functionCall\":{\"name\":\"lookup_weather\",\"args\":{\"city\":\"Istanbul\"}},\"thoughtSignature\":\"signature\"}"+
				"]},\"finishReason\":\"STOP\"}]}\n\n",
		), nil
	}))
	executor := continuationTestExecutor(t, account, transport, &incrementingEntropy{}, func() time.Time {
		return executionTestNow
	})
	var published app.ToolCall
	failure := executor.Execute(context.Background(), account, request, func(event app.ExecutionEvent) error {
		consumed++
		events = append(events, event)
		if call, ok := event.ToolCall(); ok {
			published = call
		}
		return nil
	})
	if fact, present := failure.Fact(); present {
		t.Fatalf("non-stream tool execution failed: %s", fact)
	}
	if consumerCallsAtReturn != 0 || consumed != 2 || !validPublicToolCallID(published.ID()) ||
		finishFromEvents(t, events) != app.ExecutionFinishToolCalls {
		t.Fatal("non-stream tool call did not use the shared bounded collector path")
	}
	snapshot, found := executor.continuations.lookup(published.ID())
	if !found {
		snapshot.dispose()
		t.Fatal("non-stream tool-call metadata was not retained")
	}
	snapshot.dispose()
}

func continuationTestTools(t *testing.T) []app.ToolDeclaration {
	t.Helper()
	schema, err := app.NewToolSchema([]byte(`{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}`))
	if err != nil {
		t.Fatal(err)
	}
	result := make([]app.ToolDeclaration, 0, 2)
	for _, value := range []string{"lookup_weather", "lookup_time"} {
		name, _ := app.ParseToolName(value)
		declaration, declarationErr := app.NewToolDeclaration(name, value+" description", schema)
		if declarationErr != nil {
			t.Fatal(declarationErr)
		}
		result = append(result, declaration)
	}
	return result
}

func continuationTestExecutor(
	t *testing.T,
	account accounts.Account,
	transport *HTTPTransport,
	entropy io.Reader,
	clock func() time.Time,
) *Executor {
	t.Helper()
	executor, err := newExecutorWithEntropy(
		&testExecutionCredentialPort{account: account, token: []byte("SENTINEL_EXECUTION_ACCESS_TOKEN")},
		transport,
		clock,
		entropy,
	)
	if err != nil {
		t.Fatal(err)
	}
	return executor
}

func executeContinuationRequest(
	t *testing.T,
	executor *Executor,
	account accounts.Account,
	request app.ExecutionRequest,
) []app.ExecutionEvent {
	t.Helper()
	var events []app.ExecutionEvent
	failure := executor.Execute(context.Background(), account, request, func(event app.ExecutionEvent) error {
		events = append(events, event)
		return nil
	})
	if fact, present := failure.Fact(); present {
		t.Fatalf("continuation execution failed: %s", fact)
	}
	return events
}

func toolCallsFromEvents(t *testing.T, events []app.ExecutionEvent) []app.ToolCall {
	t.Helper()
	var calls []app.ToolCall
	for _, event := range events {
		if call, ok := event.ToolCall(); ok {
			calls = append(calls, call)
		}
	}
	return calls
}

func finishFromEvents(t *testing.T, events []app.ExecutionEvent) app.ExecutionFinishReason {
	t.Helper()
	for _, event := range events {
		if reason, ok := event.Finish(); ok {
			return reason
		}
	}
	t.Fatal("missing finish event")
	return ""
}

func assistantToolCallMessage(t *testing.T, calls []app.ToolCall) app.ExecutionMessage {
	t.Helper()
	contents := make([]app.ExecutionContent, 0, len(calls))
	for _, call := range calls {
		content, err := app.NewToolCallExecutionContent(call)
		if err != nil {
			t.Fatal(err)
		}
		contents = append(contents, content)
	}
	message, err := app.NewExecutionMessage(app.ExecutionRoleAssistant, contents)
	if err != nil {
		t.Fatal(err)
	}
	return message
}

func toolResultMessage(t *testing.T, calls []app.ToolCall, values []string) app.ExecutionMessage {
	t.Helper()
	if len(calls) != len(values) {
		t.Fatal("tool result fixture mismatch")
	}
	contents := make([]app.ExecutionContent, 0, len(calls))
	for index, call := range calls {
		result, err := app.NewToolResult(call.ID(), call.Name(), values[index])
		if err != nil {
			t.Fatal(err)
		}
		content, err := app.NewToolResultExecutionContent(result)
		if err != nil {
			t.Fatal(err)
		}
		contents = append(contents, content)
	}
	message, err := app.NewExecutionMessage(app.ExecutionRoleTool, contents)
	if err != nil {
		t.Fatal(err)
	}
	return message
}

func continuationRequest(
	t *testing.T,
	base app.ExecutionRequest,
	messages []app.ExecutionMessage,
	exact *accounts.AccountID,
) app.ExecutionRequest {
	t.Helper()
	request, err := app.NewExecutionRequest(app.ExecutionRequestInput{
		Model: base.Model(), Messages: messages, Tools: base.Tools(), Generation: base.Generation(),
		Stream: base.Stream(), ExactAccount: exact,
	})
	if err != nil {
		t.Fatal(err)
	}
	return request
}

func assertInjectedContinuationRequest(
	t *testing.T,
	body []byte,
	forbiddenPublicIDs []string,
	wantSignatures []string,
	wantParts []continuationEnvelopePart,
) {
	t.Helper()
	if strings.Contains(string(body), "call_") {
		t.Fatal("historical public tool-call ID prefix crossed into Google envelope")
	}
	for _, forbiddenID := range forbiddenPublicIDs {
		if len(forbiddenID) > 0 && bytes.Contains(body, []byte(forbiddenID)) {
			t.Fatalf("public tool-call ID %q crossed into Google envelope", forbiddenID)
		}
	}
	body = personalExecutionRequestBody(t, body)
	var request struct {
		Contents []struct {
			Parts []struct {
				FunctionCall *struct {
					Name string `json:"name"`
				} `json:"functionCall"`
				FunctionResponse *struct {
					Name     string `json:"name"`
					Response struct {
						Output string `json:"output"`
					} `json:"response"`
				} `json:"functionResponse"`
				ThoughtSignature string `json:"thoughtSignature"`
			} `json:"parts"`
		} `json:"contents"`
	}
	if json.Unmarshal(body, &request) != nil {
		t.Fatal("invalid captured continuation request")
	}
	var signatures []string
	var parts []continuationEnvelopePart
	for _, content := range request.Contents {
		for _, part := range content.Parts {
			if part.FunctionCall != nil {
				parts = append(parts, continuationEnvelopePart{kind: "call", name: part.FunctionCall.Name})
				signatures = append(signatures, part.ThoughtSignature)
			}
			if part.FunctionResponse != nil {
				parts = append(parts, continuationEnvelopePart{
					kind: "response", name: part.FunctionResponse.Name,
					result: part.FunctionResponse.Response.Output,
				})
			}
		}
	}
	if strings.Join(signatures, "|") != strings.Join(wantSignatures, "|") ||
		!equalContinuationEnvelopeParts(parts, wantParts) {
		t.Fatalf("continuation injection/order mismatch: signatures=%v parts=%v", signatures, parts)
	}
}

type continuationEnvelopePart struct {
	kind   string
	name   string
	result string
}

func equalContinuationEnvelopeParts(left, right []continuationEnvelopePart) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

// personalExecutionRequestBody unwraps the Personal execution envelope so that a
// captured body can be asserted against the provider request shape.
func personalExecutionRequestBody(t *testing.T, body []byte) []byte {
	t.Helper()
	var envelope struct {
		Request json.RawMessage `json:"request"`
	}
	if json.Unmarshal(body, &envelope) != nil || len(envelope.Request) == 0 {
		t.Fatal("captured body is not a Personal execution envelope")
	}
	return envelope.Request
}
