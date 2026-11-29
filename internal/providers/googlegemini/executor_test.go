package googlegemini

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/core/models"
)

var executionTestNow = time.Date(2026, 7, 26, 12, 0, 0, 0, time.UTC)

type asyncRequestObservation struct {
	authorization    string
	body             []byte
	bodyErr          error
	closeErr         error
	contentLength    int64
	transferEncoding []string
	getBodyPresent   bool
}

type earlySSERoundTripper struct {
	start       <-chan struct{}
	observation chan<- asyncRequestObservation
}

func (transport earlySSERoundTripper) RoundTrip(
	request *http.Request,
) (*http.Response, error) {
	go func() {
		<-transport.start
		observation := asyncRequestObservation{
			authorization:    request.Header.Get("Authorization"),
			contentLength:    request.ContentLength,
			transferEncoding: append([]string(nil), request.TransferEncoding...),
			getBodyPresent:   request.GetBody != nil,
		}
		if request.Body == nil {
			observation.bodyErr = errors.New("request body missing after handoff")
		} else {
			observation.body, observation.bodyErr = io.ReadAll(request.Body)
			observation.closeErr = request.Body.Close()
		}
		transport.observation <- observation
	}()
	return &http.Response{
		StatusCode: http.StatusOK,
		Header: http.Header{
			"Content-Type": []string{"text/event-stream"},
		},
		Body: io.NopCloser(strings.NewReader(
			"data: {\"response\":{\"candidates\":[]}}\n\n",
		)),
	}, nil
}

type testExecutionCredentialPort struct {
	mu           sync.Mutex
	account      accounts.Account
	token        []byte
	lastBorrowed []byte
	calls        int
}

func (port *testExecutionCredentialPort) UseCredential(
	ctx context.Context,
	accountID accounts.AccountID,
	consumer app.CredentialUseConsumer,
) error {
	port.mu.Lock()
	port.calls++
	account := port.account
	token := bytes.Clone(port.token)
	port.lastBorrowed = token
	port.mu.Unlock()
	defer clear(token)
	if consumer == nil || accountID != account.ID {
		return errors.New("safe_test_credential_failure")
	}
	return consumer(ctx, account, account.CredentialGeneration, token)
}

func (port *testExecutionCredentialPort) borrowedTokenWiped() bool {
	port.mu.Lock()
	defer port.mu.Unlock()
	return len(port.lastBorrowed) > 0 && bytes.Equal(port.lastBorrowed, make([]byte, len(port.lastBorrowed)))
}

func testExecutorForTransport(t *testing.T, transport *HTTPTransport) *Executor {
	t.Helper()
	executor, err := NewExecutor(&testExecutionCredentialPort{}, transport, func() time.Time {
		return executionTestNow
	})
	if err != nil {
		t.Fatal(err)
	}
	return executor
}

func TestPersonalExecutionUserAgentExactRuntimeProjection(t *testing.T) {
	want := "antigravity/cli/1.5.18 (aidev_client; os_type=" + runtime.GOOS +
		"; arch=" + runtime.GOARCH + "; cl=1030252320; auth_method=consumer)"
	if got := personalExecutionUserAgent(); got != want {
		t.Fatalf("Personal execution User-Agent = %q, want %q", got, want)
	}
}

func TestPostExecutionEarlySSEResponseOwnsRequestUntilTransportClose(t *testing.T) {
	start := make(chan struct{})
	observations := make(chan asyncRequestObservation, 1)
	transport, err := NewHTTPTransport(earlySSERoundTripper{
		start:       start,
		observation: observations,
	})
	if err != nil {
		t.Fatal(err)
	}
	presentation, ok := baselineClientPresentation()
	if !ok {
		t.Fatal("baseline client presentation unavailable")
	}
	executor := &Executor{transport: transport}
	sourceBody := []byte(`{"request":{"contents":[{"parts":[{"inlineData":{"mimeType":"image/png","data":"U0VOVElORUw="}}]}]}}`)
	wantBody := bytes.Clone(sourceBody)
	sourceToken := []byte("SENTINEL_EXECUTION_ACCESS_TOKEN")
	response, err := executor.postExecution(
		context.Background(),
		personalExecutionEndpoint,
		sourceBody,
		sourceToken,
		true,
		presentation,
		clientPresentationPersonalExecution,
	)
	if err != nil || response == nil || response.Body == nil {
		t.Fatalf("postExecution response=%v err=%v", response, err)
	}
	clear(sourceToken)
	close(start)
	observation := <-observations
	if observation.bodyErr != nil || observation.closeErr != nil ||
		!bytes.Equal(observation.body, wantBody) {
		t.Fatal("transport body mismatch or read/close error")
	}
	if !bytes.Equal(sourceBody, make([]byte, len(sourceBody))) {
		t.Fatal("transport close did not wipe the original serialization buffer")
	}
	if observation.authorization != "Bearer SENTINEL_EXECUTION_ACCESS_TOKEN" {
		t.Fatalf("transport Authorization=%q", observation.authorization)
	}
	if observation.contentLength != int64(len(wantBody)) ||
		len(observation.transferEncoding) != 0 || observation.getBodyPresent {
		t.Fatalf(
			"request framing=%d/%v GetBody=%t",
			observation.contentLength,
			observation.transferEncoding,
			observation.getBodyPresent,
		)
	}
	responseBody, readErr := io.ReadAll(response.Body)
	closeErr := response.Body.Close()
	if readErr != nil || closeErr != nil || len(responseBody) == 0 {
		t.Fatalf("live SSE response read=%q readErr=%v closeErr=%v", responseBody, readErr, closeErr)
	}
}

func TestExecutorPersonalNormalizedSSEPath(t *testing.T) {
	for _, test := range []struct {
		name      string
		kind      string
		scope     string
		upstream  string
		stream    bool
		wantCalls int
	}{
		{name: "personal stream", kind: personalKind, scope: personalScope, upstream: "gemini-personal", stream: true, wantCalls: 3},
		{name: "personal collected", kind: personalKind, scope: personalScope, upstream: "gemini-personal", stream: false, wantCalls: 3},
	} {
		t.Run(test.name, func(t *testing.T) {
			account := executionTestAccount(t, test.kind, test.scope)
			var tools []app.ToolDeclaration
			if test.kind == personalKind {
				tools = continuationTestTools(t)
			}
			request := executionTestRequest(t, "gemini", account, test.upstream, test.stream, tools)
			calls := 0
			consumerCallsAtReturn := -1
			consumed := make([]app.ExecutionEvent, 0, 4)
			var capturedExecutionRequest *http.Request
			transport, err := NewHTTPTransport(roundTripFunc(func(httpRequest *http.Request) (*http.Response, error) {
				calls++
				if httpRequest.Header.Get("Authorization") != "Bearer SENTINEL_EXECUTION_ACCESS_TOKEN" {
					t.Fatal("execution authorization header mismatch")
				}
				body, readErr := io.ReadAll(httpRequest.Body)
				if readErr != nil {
					t.Fatal(readErr)
				}
				if test.kind == personalKind && calls == 1 {
					if httpRequest.URL.String() != personalLoadCodeAssistEndpoint ||
						httpRequest.Header.Get("User-Agent") != wantCompatibilityUserAgent {
						t.Fatal("Personal project lookup endpoint mismatch")
					}
					if httpRequest.ContentLength != int64(len(body)) ||
						len(httpRequest.TransferEncoding) != 0 {
						t.Fatal("Personal project lookup framing changed")
					}
					assertSingleUseRequestBody(t, httpRequest)
					return response(http.StatusOK, `{"cloudaicompanionProject":"personal-project"}`), nil
				}
				if test.kind == personalKind && calls == 2 {
					if httpRequest.URL.String() != personalModelsEndpoint {
						t.Fatalf("Personal warm discovery endpoint = %s", httpRequest.URL)
					}
					return response(http.StatusOK, `{"models":{},"agentModelSorts":[]}`), nil
				}
				assertExecutionRequest(t, httpRequest, body, test)
				capturedExecutionRequest = httpRequest
				consumerCallsAtReturn = len(consumed)
				if test.kind == personalKind {
					return response(http.StatusOK,
						"data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":["+
							"{\"text\":\"hello\"},"+
							"{\"functionCall\":{\"name\":\"lookup_weather\",\"args\":{\"city\":\"Istanbul\"}},"+
							"\"thoughtSignature\":\"SENTINEL_PERSONAL_WIRE_SIGNATURE\"}"+
							"]},\"finishReason\":\"STOP\"}],"+
							"\"usageMetadata\":{\"promptTokenCount\":3,\"candidatesTokenCount\":2,"+
							"\"thoughtsTokenCount\":2,\"totalTokenCount\":7}}}\n\n",
					), nil
				}
				return response(http.StatusOK,
					"data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"hello\"}]}}]}\n\n"+
						"data: {\"usageMetadata\":{\"promptTokenCount\":3,\"candidatesTokenCount\":2},\"candidates\":[{\"finishReason\":\"STOP\"}]}\n\n",
				), nil
			}))
			if err != nil {
				t.Fatal(err)
			}
			credentials := &testExecutionCredentialPort{account: account, token: []byte("SENTINEL_EXECUTION_ACCESS_TOKEN")}
			executor, err := NewExecutor(credentials, transport, func() time.Time { return executionTestNow })
			if err != nil {
				t.Fatal(err)
			}
			failure := executor.Execute(context.Background(), account, request, func(event app.ExecutionEvent) error {
				consumed = append(consumed, event)
				return nil
			})
			if fact, present := failure.Fact(); present {
				t.Fatalf("execution failed: %s", fact)
			}
			if !credentials.borrowedTokenWiped() {
				t.Fatal("credential-use callback did not wipe borrowed access-token bytes")
			}
			if capturedExecutionRequest == nil ||
				capturedExecutionRequest.Header.Get("Authorization") !=
					"Bearer SENTINEL_EXECUTION_ACCESS_TOKEN" ||
				capturedExecutionRequest.Body == nil || capturedExecutionRequest.GetBody != nil {
				t.Fatal("execution request ownership contract mismatch")
			}
			if calls != test.wantCalls {
				t.Fatalf("execution call count = %d, want %d", calls, test.wantCalls)
			}
			assertAccountSpecificExecutionEvents(t, test.kind, consumed)
			if test.stream && consumerCallsAtReturn != 0 {
				t.Fatal("stream event was not consumed synchronously")
			}
			if !test.stream && consumerCallsAtReturn != 0 {
				t.Fatal("non-stream collector emitted before SSE completion")
			}
		})
	}
}

func assertAccountSpecificExecutionEvents(t *testing.T, kind string, events []app.ExecutionEvent) {
	t.Helper()
	if len(events) == 0 {
		t.Fatal("execution emitted no events")
	}
	if content, ok := events[0].Content(); !ok || content != "hello" {
		t.Fatal("execution content event mismatch")
	}
	if kind == personalKind {
		if len(events) != 4 {
			t.Fatalf("Personal wrapped execution events = %d, want 4", len(events))
		}
		call, ok := events[2].ToolCall()
		if !ok || call.Name().String() != "lookup_weather" ||
			!bytes.Equal(call.Arguments().JSON(), []byte(`{"city":"Istanbul"}`)) {
			t.Fatal("Personal wrapped tool-call event mismatch")
		}
		usage, ok := events[1].Usage()
		if !ok || usage.InputTokens() != 3 || usage.OutputTokens() != 4 {
			t.Fatal("Personal wrapped usage event mismatch")
		}
		if finish, ok := events[3].Finish(); !ok || finish != app.ExecutionFinishToolCalls {
			t.Fatal("Personal wrapped finish event mismatch")
		}
		return
	}
	if len(events) != 3 || events[1].Kind() != app.ExecutionEventUsage ||
		events[2].Kind() != app.ExecutionEventFinish {
		t.Fatal("execution event ordering changed")
	}
}

func TestPersonalResponseContinuationBindingUsesOutboundSessionID(t *testing.T) {
	account := executionTestAccount(t, personalKind, personalScope)
	base := executionTestRequest(t, "gemini", account, "gemini-continuation-binding", true, nil)
	upstream := base.Model().Variant().UpstreamExecutionModelID()
	for _, session := range []string{"-1234567890123456789", "0", "987654321098765432"} {
		identity := fixedPersonalContinuationIdentity()
		identity.sessionID = session
		binding, err := responseContinuationBinding(account, upstream, identity)
		if err != nil || binding.accountID != account.ID || binding.upstream != upstream || binding.identity != identity {
			t.Fatal("response source metadata mismatch")
		}
	}
	invalid := fixedPersonalContinuationIdentity()
	invalid.sessionID = "invalid"
	if _, err := responseContinuationBinding(account, upstream, invalid); err == nil {
		t.Fatal("invalid session accepted")
	}
}

func TestPersonalExecutionResponseEnvelopeIsObjectOnly(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  string
	}{
		{
			name:  "object response unwrapped",
			value: `{"response":{"candidates":[{"content":{"parts":[{"text":"wrapped"}]}}]}}`,
			want:  "wrapped",
		},
		{
			name:  "missing response unchanged",
			value: `{"candidates":[{"content":{"parts":[{"text":"raw"}]}}]}`,
			want:  "raw",
		},
		{
			name:  "non-object response unchanged",
			value: `{"response":"not-an-object","candidates":[{"content":{"parts":[{"text":"fallback"}]}}]}`,
			want:  "fallback",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			chunk, err := translatePersonalGoogleExecutionEvent([]byte(test.value))
			defer chunk.dispose()
			if err != nil || len(chunk.items) != 1 {
				t.Fatalf("Personal event translation failed: items=%d err=%v", len(chunk.items), err)
			}
			if content, ok := chunk.items[0].event.Content(); !ok || content != test.want {
				t.Fatalf("Personal content = %q, want %q", content, test.want)
			}
		})
	}

	// The Personal translation unwraps the envelope; the bare chunk translator does
	// not, so an envelope that reaches it carries no content.
	chunk, err := translateGoogleExecutionChunk(
		[]byte(`{"response":{"candidates":[{"content":{"parts":[{"text":"Personal only"}]}}]}}`),
	)
	defer chunk.dispose()
	if err != nil || chunk.valid || len(chunk.items) != 0 {
		t.Fatal("bare chunk translator opened the Personal response envelope")
	}
}

func TestPersonalExecutionTranslationRealWireTolerance(t *testing.T) {
	chunk, err := translatePersonalGoogleExecutionEvent([]byte(
		`{"response":{"candidates":[` +
			`{"content":{"role":"unexpected-provider-role","parts":[` +
			`{"text":"SENTINEL_PRIVATE_THOUGHT","thought":true,"unknownThoughtFact":{"nested":[1]}},` +
			`{"text":"visible","thoughtSignature":"SENTINEL_TEXT_SIGNATURE","unknownPartFact":{"nested":true}},` +
			`{"thoughtSignature":"SENTINEL_ORPHAN_SIGNATURE","unknownSignatureFact":7}` +
			`]},"finishReason":"SAFETY"},` +
			`{"content":{"role":"model","parts":[{"text":"SENTINEL_ALTERNATE_CANDIDATE"}]},"finishReason":"MAX_TOKENS"}` +
			`],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":3,` +
			`"thoughtsTokenCount":2,"totalTokenCount":15}}}`,
	))
	defer chunk.dispose()
	if err != nil || !chunk.valid || len(chunk.tools) != 0 || len(chunk.items) != 3 {
		t.Fatalf(
			"Personal real-wire translation mismatch: valid=%t tools=%d items=%d err=%v",
			chunk.valid,
			len(chunk.tools),
			len(chunk.items),
			err,
		)
	}
	if content, ok := chunk.items[0].event.Content(); !ok || content != "visible" {
		t.Fatal("Personal thinking/unknown/candidate filtering changed visible content")
	}
	usage, ok := chunk.items[1].event.Usage()
	if !ok || usage.InputTokens() != 10 || usage.OutputTokens() != 5 {
		t.Fatal("Personal total/thought token usage normalization mismatch")
	}
	if finish, ok := chunk.items[2].event.Finish(); !ok ||
		finish != app.ExecutionFinishContentFilter {
		t.Fatal("Personal safety finish normalization mismatch")
	}

	fallbackUsage, fallbackErr := translatePersonalGoogleExecutionEvent([]byte(
		`{"response":{"usageMetadata":{"promptTokenCount":4,` +
			`"candidatesTokenCount":3,"thoughtsTokenCount":2}}}`,
	))
	defer fallbackUsage.dispose()
	if fallbackErr != nil || len(fallbackUsage.items) != 1 {
		t.Fatalf("Personal thoughts usage fallback failed: %v", fallbackErr)
	}
	usage, ok = fallbackUsage.items[0].event.Usage()
	if !ok || usage.InputTokens() != 4 || usage.OutputTokens() != 5 {
		t.Fatal("Personal thoughtsTokenCount fallback was not read")
	}

	for _, test := range []struct {
		name           string
		functionCall   string
		signature      string
		wantSignature  []byte
		wantUpstreamID []byte
	}{
		{
			name:          "signed",
			functionCall:  `{"name":"lookup_weather","args":{"city":"Istanbul"}}`,
			signature:     `,"thoughtSignature":"SENTINEL_PERSONAL_SIGNATURE"`,
			wantSignature: []byte(`"SENTINEL_PERSONAL_SIGNATURE"`),
		},
		{
			name:         "unsigned",
			functionCall: `{"name":"lookup_weather","args":{"city":"Istanbul"}}`,
		},
		{
			name: "unsigned with bounded unknown fields",
			functionCall: `{"name":"lookup_weather","args":{"city":"Istanbul"},` +
				`"unknownScalar":7,"unknownNested":{"safe":[true]}}`,
		},
		{
			// A Claude-style Personal upstream functionCall.id ("toolu_vrtx_...")
			// is captured alongside its thought signature.
			name: "signed with Claude-style upstream id",
			functionCall: `{"name":"lookup_weather","args":{"city":"Istanbul"},` +
				`"id":"toolu_vrtx_SENTINEL_UPSTREAM_ID"}`,
			signature:      `,"thoughtSignature":"SENTINEL_PERSONAL_SIGNATURE"`,
			wantSignature:  []byte(`"SENTINEL_PERSONAL_SIGNATURE"`),
			wantUpstreamID: []byte(`"toolu_vrtx_SENTINEL_UPSTREAM_ID"`),
		},
		{
			name: "unsigned with upstream id only",
			functionCall: `{"name":"lookup_weather","args":{"city":"Istanbul"},` +
				`"id":"toolu_vrtx_SENTINEL_UPSTREAM_ID_ONLY"}`,
			wantUpstreamID: []byte(`"toolu_vrtx_SENTINEL_UPSTREAM_ID_ONLY"`),
		},
	} {
		t.Run("Personal function call "+test.name, func(t *testing.T) {
			translated, translateErr := translatePersonalGoogleExecutionEvent([]byte(
				`{"response":{"candidates":[{"content":{"parts":[` +
					`{"functionCall":` + test.functionCall + test.signature + `}` +
					`]}}]}}`,
			))
			defer translated.dispose()
			if translateErr != nil || len(translated.tools) != 1 ||
				!bytes.Equal(translated.tools[0].signature, test.wantSignature) ||
				!bytes.Equal(translated.tools[0].upstreamCallID, test.wantUpstreamID) {
				t.Fatalf(
					"Personal function call translation: tools=%d signature=%q upstreamCallID=%q err=%v",
					len(translated.tools),
					translated.tools[0].signature,
					translated.tools[0].upstreamCallID,
					translateErr,
				)
			}
		})
	}
	for _, value := range []string{
		`{"functionCall":{"name":"lookup_weather","args":{}},"thoughtSignature":""}`,
		`{"functionCall":{"args":{}}}`,
		// Present-malformed upstream id fails closed before any
		// tool event is produced.
		`{"functionCall":{"name":"lookup_weather","args":{},"id":""}}`,
		`{"functionCall":{"name":"lookup_weather","args":{},"id":null}}`,
		`{"functionCall":{"name":"lookup_weather","args":{},"id":7}}`,
		// A valid JSON string that Go's default HTML-escaping
		// json.Marshal would rewrite (<, >, &, U+2028, U+2029) is not
		// marshal-stable and must be rejected fail-closed rather than
		// silently drifting on replay.
		`{"functionCall":{"name":"lookup_weather","args":{},"id":"toolu_vrtx_<unsafe>"}}`,
		`{"functionCall":{"name":"lookup_weather","args":{},"id":"toolu_vrtx_a&b"}}`,
		"{\"functionCall\":{\"name\":\"lookup_weather\",\"args\":{},\"id\":\"toolu_vrtx_\u2028\u2029\"}}",
	} {
		translated, translateErr := translatePersonalGoogleExecutionEvent([]byte(
			`{"response":{"candidates":[{"content":{"parts":[` + value + `]}}]}}`,
		))
		if len(translated.tools) != 0 {
			t.Fatalf("Personal strict known-field validation produced a tool for %q", value)
		}
		translated.dispose()
		if !errors.Is(translateErr, errContinuationUnavailable) {
			t.Fatalf("Personal strict known-field validation error = %v", translateErr)
		}
	}
	oversizeID := `"` + strings.Repeat("x", maxContinuationUpstreamIDBytes) + `"`
	oversizeValue := `{"functionCall":{"name":"lookup_weather","args":{},"id":` + oversizeID + `}}`
	translated, translateErr := translatePersonalGoogleExecutionEvent([]byte(
		`{"response":{"candidates":[{"content":{"parts":[` + oversizeValue + `]}}]}}`,
	))
	if len(translated.tools) != 0 {
		t.Fatal("Personal oversize upstream id produced a tool")
	}
	translated.dispose()
	if !errors.Is(translateErr, errContinuationTooLarge) {
		t.Fatalf("Personal oversize upstream id error = %v", translateErr)
	}
}

func TestPersonalExecutionUsageContradictionsAreRejected(t *testing.T) {
	totalBelowPrompt := uint64(4)
	for _, test := range []struct {
		name     string
		metadata *googleExecutionUsageMetadata
	}{
		{
			name: "total below prompt",
			metadata: &googleExecutionUsageMetadata{
				PromptTokenCount: 5,
				TotalTokenCount:  &totalBelowPrompt,
			},
		},
		{
			name: "fallback output overflow",
			metadata: &googleExecutionUsageMetadata{
				CandidatesTokenCount: ^uint64(0),
				ThoughtsTokenCount:   1,
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			usage, valid := normalizedGoogleExecutionUsage(test.metadata)
			if valid || usage != (app.ExecutionUsage{}) {
				t.Fatalf(
					"contradictory usage accepted: valid=%t input=%d output=%d",
					valid,
					usage.InputTokens(),
					usage.OutputTokens(),
				)
			}
		})
	}
}

func TestPersonalExecutorContradictoryUsageAbortsAtFirstEventBoundary(t *testing.T) {
	contradictory := "data: {\"response\":{\"usageMetadata\":{" +
		"\"promptTokenCount\":5,\"candidatesTokenCount\":1,\"totalTokenCount\":4}}}\n\n"
	started := "data: {\"response\":{\"candidates\":[{\"content\":{\"parts\":[{" +
		"\"text\":\"started\"}]}}]}}\n\n"
	for _, test := range []struct {
		name         string
		stream       bool
		body         string
		wantFact     app.ExecutionFailureFact
		wantConsumed int
	}{
		{
			name:     "stream before first event",
			stream:   true,
			body:     contradictory,
			wantFact: app.ExecutionFailureAmbiguousTransport,
		},
		{
			name:     "non-stream before first event",
			stream:   false,
			body:     contradictory,
			wantFact: app.ExecutionFailureAmbiguousTransport,
		},
		{
			name:         "stream after first event",
			stream:       true,
			body:         started + contradictory,
			wantFact:     app.ExecutionFailureResponseStarted,
			wantConsumed: 1,
		},
		{
			name:     "non-stream after first event",
			stream:   false,
			body:     started + contradictory,
			wantFact: app.ExecutionFailureResponseStarted,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			account := executionTestAccount(t, personalKind, personalScope)
			request := executionTestRequest(
				t, "gemini",
				account,
				"gemini-personal-contradictory-usage",
				test.stream,
				nil,
			)
			calls := 0
			transport, err := NewHTTPTransport(roundTripFunc(func(httpRequest *http.Request) (*http.Response, error) {
				calls++
				if httpRequest.URL.String() == personalLoadCodeAssistEndpoint {
					return response(http.StatusOK, `{"cloudaicompanionProject":"personal-project"}`), nil
				}
				if httpRequest.URL.String() == personalModelsEndpoint {
					return response(http.StatusOK, `{"models":{},"agentModelSorts":[]}`), nil
				}
				if httpRequest.URL.String() != personalExecutionEndpoint {
					t.Fatalf("unexpected Personal execution endpoint: %s", httpRequest.URL)
				}
				return response(http.StatusOK, test.body), nil
			}))
			if err != nil {
				t.Fatal(err)
			}
			consumed := 0
			failure := executionTestExecutor(t, account, transport).Execute(
				context.Background(),
				account,
				request,
				func(app.ExecutionEvent) error {
					consumed++
					return nil
				},
			)
			if fact, present := failure.Fact(); !present || fact != test.wantFact {
				t.Fatalf("failure fact = %q, want %q", fact, test.wantFact)
			}
			if calls != 3 || consumed != test.wantConsumed {
				t.Fatalf(
					"contradictory usage boundary: calls=%d consumed=%d, want calls=3 consumed=%d",
					calls,
					consumed,
					test.wantConsumed,
				)
			}
		})
	}
}

func TestGoogleExecutionFinishReasonOptionAIsClosedAndSecretFree(t *testing.T) {
	for _, test := range []struct {
		provider string
		want     app.ExecutionFinishReason
	}{
		{provider: "STOP", want: app.ExecutionFinishStop},
		{provider: "MAX_TOKENS", want: app.ExecutionFinishLength},
		{provider: "SAFETY", want: app.ExecutionFinishContentFilter},
		{provider: "RECITATION", want: app.ExecutionFinishContentFilter},
		{provider: "PROHIBITED_CONTENT", want: app.ExecutionFinishContentFilter},
		{provider: "SPII", want: app.ExecutionFinishContentFilter},
		{provider: "BLOCKLIST", want: app.ExecutionFinishContentFilter},
		{provider: "IMAGE_SAFETY", want: app.ExecutionFinishContentFilter},
		{provider: "SENTINEL_PRIVATE_PROVIDER_FINISH", want: app.ExecutionFinishStop},
	} {
		t.Run(test.provider, func(t *testing.T) {
			chunk, err := translatePersonalGoogleExecutionEvent([]byte(
				`{"response":{"candidates":[{"finishReason":"` + test.provider + `"}]}}`,
			))
			defer chunk.dispose()
			if err != nil || len(chunk.items) != 1 {
				t.Fatalf("finish translation failed: items=%d err=%v", len(chunk.items), err)
			}
			if finish, ok := chunk.items[0].event.Finish(); !ok || finish != test.want ||
				strings.Contains(string(finish), "SENTINEL") {
				t.Fatalf("finish = %q, want %q", finish, test.want)
			}
		})
	}
}

func assertExecutionRequest(
	t *testing.T,
	request *http.Request,
	body []byte,
	test struct {
		name      string
		kind      string
		scope     string
		upstream  string
		stream    bool
		wantCalls int
	},
) {
	t.Helper()
	if request.Header.Get("Content-Type") != "application/json" {
		t.Fatal("execution Content-Type mismatch")
	}
	assertSingleUseRequestBody(t, request)
	if bytes.Contains(body, []byte("streamFunctionCallArguments")) {
		t.Fatal("preview streamFunctionCallArguments was enabled")
	}
	if test.kind == personalKind {
		if request.Header.Get("Accept") != "" {
			t.Fatal("Personal execution must omit Accept header")
		}
		if request.ContentLength != int64(len(body)) || len(request.TransferEncoding) != 0 {
			t.Fatal("Personal execution request framing mismatch")
		}
		if request.URL.String() != personalExecutionEndpoint ||
			request.Header.Get("User-Agent") != personalExecutionUserAgent() {
			t.Fatal("Personal execution strategy mismatch")
		}
		var envelope struct {
			RequestID      string          `json:"requestId"`
			UserAgent      string          `json:"userAgent"`
			RequestType    string          `json:"requestType"`
			Model          string          `json:"model"`
			Project        string          `json:"project"`
			AccountProject *string         `json:"accountProject"`
			Request        json.RawMessage `json:"request"`
		}
		if json.Unmarshal(body, &envelope) != nil || envelope.Model != test.upstream ||
			envelope.Project != "personal-project" ||
			envelope.AccountProject != nil ||
			!validPersonalExecutionRequestID(envelope.RequestID) ||
			envelope.UserAgent != personalExecutionBodyUserAgent ||
			envelope.RequestType != personalExecutionBodyRequestTypeAgent ||
			envelope.UserAgent == request.Header.Get("User-Agent") ||
			len(envelope.Request) == 0 {
			t.Fatal("Personal compatibility envelope mismatch")
		}
		var fields map[string]json.RawMessage
		if json.Unmarshal(body, &fields) != nil || !exactStringSet(
			mapKeys(fields),
			[]string{
				"model",
				"project",
				"request",
				"requestId",
				"requestType",
				"userAgent",
			},
		) {
			t.Fatalf("Personal envelope fields = %v", mapKeys(fields))
		}
		var requestFields map[string]json.RawMessage
		if json.Unmarshal(envelope.Request, &requestFields) != nil {
			t.Fatal("Personal inner request is not JSON")
		}
		if _, present := requestFields["labels"]; present {
			t.Fatal("unknown Personal model gained labels")
		}
		var sessionID string
		if json.Unmarshal(requestFields["sessionId"], &sessionID) != nil ||
			!validPersonalExecutionSessionID(sessionID) {
			t.Fatal("Personal session ID format mismatch")
		}
		if _, present := requestFields["toolConfig"]; present {
			t.Fatal("Personal execution request unexpectedly contained toolConfig")
		}
		var generationConfig map[string]json.RawMessage
		if json.Unmarshal(requestFields["generationConfig"], &generationConfig) != nil {
			t.Fatal("Personal generation configuration mismatch")
		}
		if _, present := generationConfig["thinkingConfig"]; present {
			t.Fatal("Personal model without positive evidence gained thinkingConfig")
		}
		return
	}
	t.Fatalf("execution ran for an unsupported account kind %q", test.kind)
}

func assertSingleUseRequestBody(t *testing.T, request *http.Request) {
	t.Helper()
	if request.Body == nil || request.GetBody != nil {
		t.Fatal("request body must be single-use and non-replayable")
	}
}

func TestPersonalExecutionEnvelopeAccountProjectConditionAndFixedFields(t *testing.T) {
	account := executionTestAccount(t, personalKind, personalScope)
	request := executionTestRequest(
		t, "gemini",
		account,
		"gemini-personal-envelope",
		true,
		nil,
	)
	identity := fixedPersonalExecutionIdentity()
	for _, test := range []struct {
		name           string
		accountProject string
		wantPresent    bool
	}{
		{name: "account project absent"},
		{
			name:           "account project equals resolved",
			accountProject: "resolved-project",
		},
		{
			name:           "account project differs",
			accountProject: "account-project",
			wantPresent:    true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			body, err := personalExecutionEnvelope(
				request,
				[]byte("resolved-project"),
				test.accountProject,
				identity,
				&googleExecutionRequest{Contents: []googleExecutionContent{}},
			)
			defer clear(body)
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]json.RawMessage
			if json.Unmarshal(body, &fields) != nil {
				t.Fatal("Personal envelope is not JSON")
			}
			wantFields := []string{
				"model",
				"project",
				"request",
				"requestId",
				"requestType",
				"userAgent",
			}
			if test.wantPresent {
				wantFields = append(wantFields, "accountProject")
			}
			if !exactStringSet(mapKeys(fields), wantFields) {
				t.Fatalf("Personal envelope fields = %v, want %v", mapKeys(fields), wantFields)
			}
			var got struct {
				RequestID      string  `json:"requestId"`
				UserAgent      string  `json:"userAgent"`
				RequestType    string  `json:"requestType"`
				Model          string  `json:"model"`
				Project        string  `json:"project"`
				AccountProject *string `json:"accountProject"`
			}
			if json.Unmarshal(body, &got) != nil ||
				got.RequestID != identity.requestID ||
				got.UserAgent != "antigravity" ||
				got.RequestType != "agent" ||
				got.Model != "gemini-personal-envelope" ||
				got.Project != "resolved-project" ||
				(got.AccountProject != nil) != test.wantPresent {
				t.Fatalf("Personal envelope values = %#v", got)
			}
			if test.wantPresent && *got.AccountProject != test.accountProject {
				t.Fatalf("accountProject = %q", *got.AccountProject)
			}
			var inner map[string]json.RawMessage
			if json.Unmarshal(fields["request"], &inner) != nil ||
				!exactStringSet(mapKeys(inner), []string{"contents", "sessionId"}) {
				t.Fatalf("Personal inner request fields = %v", mapKeys(inner))
			}
			var sessionID string
			if json.Unmarshal(inner["sessionId"], &sessionID) != nil ||
				sessionID != identity.sessionID || !validPersonalExecutionSessionID(sessionID) {
				t.Fatal("Personal no-tools session ID format mismatch")
			}
			if _, present := inner["toolConfig"]; present {
				t.Fatal("Personal no-tools request gained toolConfig")
			}
		})
	}
}

func TestPersonalExecutionRequestIDIsFreshBoundedAndDataFree(t *testing.T) {
	account := executionTestAccount(t, personalKind, personalScope)
	request := executionTestRequest(
		t, "gemini",
		account,
		"gemini-personal-request-id",
		true,
		nil,
	)
	requestIDs := make([]string, 0, 2)
	sessionIDs := make([]string, 0, 2)
	transport, err := NewHTTPTransport(roundTripFunc(func(httpRequest *http.Request) (*http.Response, error) {
		if httpRequest.URL.String() == personalLoadCodeAssistEndpoint {
			return response(
				http.StatusOK,
				`{"cloudaicompanionProject":"resolved-project"}`,
			), nil
		}
		if strings.Contains(httpRequest.URL.String(), "fetchAvailableModels") {
			return response(http.StatusOK, `{"models":{},"agentModelSorts":[]}`), nil
		}
		if httpRequest.URL.String() != personalExecutionEndpoint ||
			httpRequest.Header.Get("User-Agent") != personalExecutionUserAgent() ||
			httpRequest.Header.Get("Accept") != "" {
			t.Fatal("Personal execution request transport identity changed")
		}
		body, readErr := io.ReadAll(httpRequest.Body)
		if readErr != nil {
			t.Fatal(readErr)
		}
		var envelope struct {
			RequestID string          `json:"requestId"`
			Request   json.RawMessage `json:"request"`
		}
		if json.Unmarshal(body, &envelope) != nil ||
			!validPersonalExecutionRequestID(envelope.RequestID) {
			t.Fatal("Personal request ID envelope format mismatch")
		}
		var inner struct {
			SessionID string `json:"sessionId"`
		}
		if json.Unmarshal(envelope.Request, &inner) != nil ||
			!validPersonalExecutionSessionID(inner.SessionID) {
			t.Fatal("Personal execution session ID format mismatch")
		}
		requestIDs = append(requestIDs, envelope.RequestID)
		sessionIDs = append(sessionIDs, inner.SessionID)
		return response(
			http.StatusOK,
			`data: {"response":{"candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}]}}`+"\n\n",
		), nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	executor, err := newExecutorWithEntropy(
		&testExecutionCredentialPort{
			account: account,
			token:   []byte("SENTINEL_EXECUTION_ACCESS_TOKEN"),
		},
		transport,
		func() time.Time { return executionTestNow },
		&incrementingEntropy{},
	)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		failure := executor.Execute(
			context.Background(),
			account,
			request,
			func(app.ExecutionEvent) error { return nil },
		)
		if fact, present := failure.Fact(); present {
			t.Fatalf("Personal request ID execution failed: %s", fact)
		}
	}
	if len(requestIDs) != 2 {
		t.Fatal("Personal execution request ID count mismatch")
	}
	if len(sessionIDs) != 2 || sessionIDs[0] == sessionIDs[1] {
		t.Fatal("Personal execution session ID freshness mismatch")
	}
	first := requestIDs[0]
	second := requestIDs[1]
	if first == second ||
		!validPersonalExecutionRequestID(first) ||
		!validPersonalExecutionRequestID(second) {
		t.Fatal("Personal request ID freshness or format mismatch")
	}
	for _, invalid := range []string{
		"agent/0123456789abcdef0123456789abcdef",
		"agent/01234567-89ab-5def-8123-456789abcdef",
		"agent/01234567-89ab-4def-7123-456789abcdef",
		"agent/01234567-89AB-4DEF-8123-456789ABCDEF",
	} {
		if validPersonalExecutionRequestID(invalid) {
			t.Fatalf("invalid Personal request ID accepted: %q", invalid)
		}
	}
	for _, forbidden := range []string{
		"execution-subject-personal",
		"gemini-personal-request-id",
		"SENTINEL_USER_INPUT",
		"account",
		"credential",
	} {
		if strings.Contains(first, forbidden) || strings.Contains(second, forbidden) {
			t.Fatalf("Personal request ID carried %q", forbidden)
		}
	}

	shortExecutor, err := newExecutorWithEntropy(
		&testExecutionCredentialPort{},
		transport,
		func() time.Time { return executionTestNow },
		bytes.NewReader(make([]byte, personalExecutionRequestIDRandomBytes-1)),
	)
	if err != nil {
		t.Fatal(err)
	}
	if value, requestErr := shortExecutor.newPersonalExecutionRequestID(); requestErr == nil || value != "" {
		t.Fatalf("short entropy request ID = %q/%v", value, requestErr)
	}
}

func mapKeys(values map[string]json.RawMessage) []string {
	result := make([]string, 0, len(values))
	for key := range values {
		result = append(result, key)
	}
	return result
}

func exactStringSet(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	values := make(map[string]struct{}, len(left))
	for _, value := range left {
		values[value] = struct{}{}
	}
	for _, value := range right {
		if _, present := values[value]; !present {
			return false
		}
	}
	return true
}

func TestProviderContextLengthPhraseClassification(t *testing.T) {
	executor := &Executor{}
	tests := []struct {
		name       string
		httpStatus int
		code       int
		status     string
		message    string
		wantCode   string
		wantFact   app.ExecutionFailureFact
	}{
		{
			name: "input token count", httpStatus: 400, code: 400, status: "INVALID_ARGUMENT",
			message:  "The input token count (1) exceeds the maximum number of tokens allowed (2).",
			wantCode: publicCodeContextLengthExceeded, wantFact: app.ExecutionFailureInvalidRequest,
		},
		{
			name: "prompt is too long", httpStatus: 400, code: 400, status: "INVALID_ARGUMENT",
			message:  "The prompt is too long for the model.",
			wantCode: publicCodeContextLengthExceeded, wantFact: app.ExecutionFailureInvalidRequest,
		},
		{
			name: "input is too long", httpStatus: 400, code: 400, status: "INVALID_ARGUMENT",
			message:  "Input is too long.",
			wantCode: publicCodeContextLengthExceeded, wantFact: app.ExecutionFailureInvalidRequest,
		},
		{
			name: "exceeds the context window", httpStatus: 400, code: 400, status: "INVALID_ARGUMENT",
			message:  "The input exceeds the context window.",
			wantCode: publicCodeContextLengthExceeded, wantFact: app.ExecutionFailureInvalidRequest,
		},
		{
			name: "stream error code 400", httpStatus: 200, code: 400, status: "INVALID_ARGUMENT",
			message:  "Input is too long.",
			wantCode: publicCodeContextLengthExceeded, wantFact: app.ExecutionFailureInvalidRequest,
		},
		{
			name: "max output tokens is not context", httpStatus: 400, code: 400, status: "INVALID_ARGUMENT",
			message:  "The maximum number of output tokens allowed is 8192.",
			wantFact: app.ExecutionFailureInvalidRequest,
		},
		{
			name: "payload size is not context", httpStatus: 400, code: 400, status: "INVALID_ARGUMENT",
			message:  "Request payload size exceeds the limit: 10485760 bytes.",
			wantFact: app.ExecutionFailureInvalidRequest,
		},
		{
			name: "generic invalid argument is not context", httpStatus: 400, code: 400, status: "INVALID_ARGUMENT",
			message:  "The model name is invalid.",
			wantFact: app.ExecutionFailureInvalidRequest,
		},
		{
			name: "non invalid argument status is not context", httpStatus: 400, code: 400, status: "FAILED_PRECONDITION",
			message:  "Input is too long.",
			wantFact: app.ExecutionFailureInvalidRequest,
		},
		{
			name: "server status is transient", httpStatus: 500, code: 500, status: "INVALID_ARGUMENT",
			message:  "Input is too long.",
			wantFact: app.ExecutionFailureDefinitivePreExecutionUnavailable,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			failure := executor.classifyProviderFailure(
				test.httpStatus,
				"",
				googleExecutionError{Code: test.code, Status: test.status, Message: test.message},
			)
			fact, present := failure.Fact()
			if !present || fact != test.wantFact {
				t.Fatalf("failure fact = %v/%q, want %q", present, fact, test.wantFact)
			}
			code, present := failure.PublicCode()
			if test.wantCode == "" {
				if present {
					t.Fatalf("unexpected public code %q", code)
				}
				return
			}
			if !present || code != test.wantCode {
				t.Fatalf("public code = %v/%q, want %q", present, code, test.wantCode)
			}
		})
	}
}

func TestExecutorContextOverflowGoogleBodyPreservesPublicCode(t *testing.T) {
	account := executionTestAccount(t, personalKind, personalScope)
	request := executionTestRequest(t, "gemini", account, "publishers/google/models/gemini-overflow", true, nil)
	const private = "SENTINEL_CONTEXT_OVERFLOW_PRIVATE_BODY"
	transport, _ := NewHTTPTransport(personalProjectRoundTrip(func(*http.Request) (*http.Response, error) {
		return response(
			http.StatusBadRequest,
			`{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"The input token count (1) exceeds the maximum number of tokens allowed (2). `+private+`"}}`,
		), nil
	}))
	executor := executionTestExecutor(t, account, transport)
	failure := executor.Execute(context.Background(), account, request, func(app.ExecutionEvent) error { return nil })
	fact, present := failure.Fact()
	if !present || fact != app.ExecutionFailureInvalidRequest {
		t.Fatalf("failure fact = %v/%q, want invalid_request", present, fact)
	}
	code, present := failure.PublicCode()
	if !present || code != publicCodeContextLengthExceeded {
		t.Fatalf("public code = %v/%q, want %q", present, code, publicCodeContextLengthExceeded)
	}
	snapshot := executor.ExecutionObservations()
	stages := make(map[app.ExecutionObservationStage]uint64)
	for _, count := range snapshot.Counts {
		if count.Kind == app.ExecutionObservationInternalFailure && count.Fact == app.ExecutionObservationFact(app.ExecutionFailureInvalidRequest) {
			stages[count.Stage] += count.Count
		}
	}
	if stages[app.ExecutionObservationExecutionHTTPFailure] != 1 ||
		stages[app.ExecutionObservationContextLengthExceeded] != 1 {
		t.Fatalf("context overflow stages = %v, want execution_http_failure and context_length_exceeded", stages)
	}
	encoded, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), private) {
		t.Fatal("observation snapshot leaked the upstream body")
	}
}

func TestExecutorConservativeFailureMatrixAndStrictRetryAfter(t *testing.T) {
	account := executionTestAccount(t, personalKind, personalScope)
	request := executionTestRequest(t, "gemini", account, "publishers/google/models/gemini-failure", true, nil)
	tests := []struct {
		name       string
		status     int
		body       string
		retryAfter string
		want       app.ExecutionFailureFact
		wantReset  bool
	}{
		{name: "http 429", status: 429, body: `{"error":{"message":"unclassified"}}`, retryAfter: "60", want: app.ExecutionFailureRateLimited, wantReset: true},
		{name: "invalid retry ignored", status: 429, body: `{"error":{"message":"unclassified"}}`, retryAfter: "2764801", want: app.ExecutionFailureRateLimited},
		{name: "structured rate", status: 400, body: `{"error":{"status":"RESOURCE_EXHAUSTED","message":"Quota exceeded for model"}}`, want: app.ExecutionFailureUpstreamRefused},
		{name: "structured resource without phrase", status: 400, body: `{"error":{"status":"RESOURCE_EXHAUSTED","message":"policy non-quota"}}`, want: app.ExecutionFailureUpstreamRefused},
		{name: "phrase-only rate", status: 400, body: `{"error":{"status":"INVALID_ARGUMENT","message":"quota exceeded"}}`, want: app.ExecutionFailureRateLimited},
		{name: "generic quota marker rejected", status: 400, body: `{"error":{"status":"INVALID_ARGUMENT","message":"quota"}}`, want: app.ExecutionFailureInvalidRequest},
		{name: "auth rejection", status: 401, body: `{"error":{"status":"UNAUTHENTICATED"}}`, want: app.ExecutionFailureDefinitiveAuthRejection},
		{name: "generic 401", status: 401, body: `{"error":{"message":"private"}}`, want: app.ExecutionFailureDefinitiveAuthRejection},
		{name: "permission", status: 400, body: `{"error":{"status":"PERMISSION_DENIED"}}`, want: app.ExecutionFailurePermissionDenied},
		{name: "unavailable", status: 503, body: `{"error":{"status":"UNAVAILABLE"}}`, want: app.ExecutionFailureDefinitivePreExecutionUnavailable},
		{name: "generic 503", status: 503, body: `{"error":{"message":"private"}}`, want: app.ExecutionFailureDefinitivePreExecutionUnavailable},
		{name: "invalid request", status: 422, body: `{"error":{"message":"private"}}`, want: app.ExecutionFailureInvalidRequest},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			transport, _ := NewHTTPTransport(personalProjectRoundTrip(func(*http.Request) (*http.Response, error) {
				result := response(test.status, test.body)
				if test.retryAfter != "" {
					result.Header.Set("Retry-After", test.retryAfter)
				}
				return result, nil
			}))
			executor := executionTestExecutor(t, account, transport)
			failure := executor.Execute(context.Background(), account, request, func(app.ExecutionEvent) error { return nil })
			if fact, present := failure.Fact(); !present || fact != test.want {
				t.Fatalf("failure fact = %q, want %q", fact, test.want)
			}
			reset, resetPresent := failure.Reset()
			if resetPresent != test.wantReset || resetPresent && !reset.Equal(executionTestNow.Add(time.Minute)) {
				t.Fatal("Retry-After reset mismatch")
			}
		})
	}
}

func TestExecutorClassifiesSSEErrorAndCallerCancellationWithoutRawLeak(t *testing.T) {
	account := executionTestAccount(t, personalKind, personalScope)
	request := executionTestRequest(t, "gemini", account, "publishers/google/models/gemini-safe-failure", true, nil)
	t.Run("SSE structured error", func(t *testing.T) {
		transport, _ := NewHTTPTransport(personalProjectRoundTrip(func(*http.Request) (*http.Response, error) {
			return response(http.StatusOK, "data: {\"error\":{\"code\":429,\"status\":\"RESOURCE_EXHAUSTED\",\"message\":\"rate limit SENTINEL_PRIVATE_MESSAGE\"}}\n\n"), nil
		}))
		failure := executionTestExecutor(t, account, transport).Execute(
			context.Background(), account, request, func(app.ExecutionEvent) error { return nil },
		)
		if fact, _ := failure.Fact(); fact != app.ExecutionFailureUpstreamRefused ||
			strings.Contains(string(fact), "SENTINEL") {
			t.Fatalf("SSE error classification mismatch: %q", fact)
		}
	})
	t.Run("caller cancellation", func(t *testing.T) {
		transport, _ := NewHTTPTransport(roundTripFunc(func(httpRequest *http.Request) (*http.Response, error) {
			return nil, httpRequest.Context().Err()
		}))
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		failure := executionTestExecutor(t, account, transport).Execute(
			ctx, account, request, func(app.ExecutionEvent) error { return nil },
		)
		if fact, _ := failure.Fact(); fact != app.ExecutionFailureCancellation {
			t.Fatalf("caller cancellation fact = %q", fact)
		}
	})
}

func TestExecutionTranslatorPreservesNormalizedValuesAndRejectsContinuationInput(t *testing.T) {
	account := executionTestAccount(t, personalKind, personalScope)
	base := executionTestRequest(t, "gemini", account, "publishers/google/models/gemini-translation", true, nil)
	systemContent, _ := app.NewTextExecutionContent("system exact")
	userContent, _ := app.NewTextExecutionContent("user exact")
	systemMessage, _ := app.NewExecutionMessage(app.ExecutionRoleSystem, []app.ExecutionContent{systemContent})
	userMessage, _ := app.NewExecutionMessage(app.ExecutionRoleUser, []app.ExecutionContent{userContent})
	name, _ := app.ParseToolName("lookup_exact")
	schema, err := app.NewToolSchema([]byte(`{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}`))
	if err != nil {
		t.Fatal(err)
	}
	tool, _ := app.NewToolDeclaration(name, "description exact", schema)
	temperature := 1.25
	topP := 0.75
	generation, _ := app.NewGenerationParameters(app.GenerationParametersInput{Temperature: &temperature, TopP: &topP})
	request, err := app.NewExecutionRequest(app.ExecutionRequestInput{
		Model: base.Model(), Messages: []app.ExecutionMessage{systemMessage, userMessage},
		Tools: []app.ToolDeclaration{tool}, Generation: generation, Stream: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	store, err := newSignatureStore(func() time.Time { return executionTestNow }, bytes.NewReader(make([]byte, 64)))
	if err != nil {
		t.Fatal(err)
	}
	translated, _, err := translateExecutionRequest(request, account, store)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(translated)
	var got struct {
		Contents []struct {
			Role  string `json:"role"`
			Parts []struct {
				Text string `json:"text"`
			} `json:"parts"`
		} `json:"contents"`
		System json.RawMessage `json:"systemInstruction"`
		Tools  []struct {
			Declarations []struct {
				Name        string          `json:"name"`
				Description string          `json:"description"`
				Parameters  json.RawMessage `json:"parametersJsonSchema"`
			} `json:"functionDeclarations"`
		} `json:"tools"`
		Generation struct {
			Temperature float64 `json:"temperature"`
			TopP        float64 `json:"topP"`
		} `json:"generationConfig"`
	}
	if json.Unmarshal(translated, &got) != nil || len(got.Contents) != 1 || got.Contents[0].Role != "user" ||
		len(got.Contents[0].Parts) != 2 ||
		got.Contents[0].Parts[0].Text != "<instructions>\nsystem exact\n</instructions>\n\n" ||
		got.Contents[0].Parts[1].Text != "user exact" || got.System != nil ||
		len(got.Tools) != 1 || len(got.Tools[0].Declarations) != 1 ||
		got.Tools[0].Declarations[0].Name != "lookup_exact" ||
		got.Tools[0].Declarations[0].Description != "description exact" ||
		got.Generation.Temperature != temperature || got.Generation.TopP != topP {
		t.Fatal("normalized request values changed during Google translation")
	}
	if !reflect.DeepEqual(request.Messages(), []app.ExecutionMessage{systemMessage, userMessage}) ||
		!reflect.DeepEqual(request.Generation(), generation) {
		t.Fatal("translation mutated normalized request values")
	}
	var gotSchema, wantSchema any
	if json.Unmarshal(got.Tools[0].Declarations[0].Parameters, &gotSchema) != nil ||
		json.Unmarshal(schema.JSON(), &wantSchema) != nil || !reflect.DeepEqual(gotSchema, wantSchema) {
		t.Fatal("tool schema semantic value changed during Google translation")
	}

	arguments, _ := app.NewToolArguments([]byte(`{"city":"Istanbul"}`))
	call, _ := app.NewToolCall("call_exact", name, arguments)
	callContent, _ := app.NewToolCallExecutionContent(call)
	assistant, _ := app.NewExecutionMessage(app.ExecutionRoleAssistant, []app.ExecutionContent{callContent})
	continuationRequest, err := app.NewExecutionRequest(app.ExecutionRequestInput{
		Model: base.Model(), Messages: []app.ExecutionMessage{userMessage, assistant},
		Generation: generation, Stream: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	transport, _ := NewHTTPTransport(personalProjectRoundTrip(func(*http.Request) (*http.Response, error) {
		calls++
		return nil, errors.New("unexpected provider call")
	}))
	failure := executionTestExecutor(t, account, transport).Execute(
		context.Background(), account, continuationRequest, func(app.ExecutionEvent) error { return nil },
	)
	if fact, _ := failure.Fact(); fact != app.ExecutionFailureInvalidRequest || calls != 0 {
		t.Fatalf("continuation input was not rejected before provider I/O: fact=%q calls=%d", fact, calls)
	}
}

func TestExecutionTranslatorCarriesSystemTextInUserPrefixWireShape(t *testing.T) {
	for _, test := range []struct {
		name     string
		kind     string
		scope    string
		upstream string
		want     string
	}{
		{
			name:     "Personal",
			kind:     personalKind,
			scope:    personalScope,
			upstream: "gemini-system-wire",
			want: `{"contents":[{"role":"user","parts":[{"text":"\u003cinstructions\u003e\nsystem exact\n\u003c/instructions\u003e\n\n"},{"text":"hello"}]}],` +
				`"generationConfig":{}}`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			account := executionTestAccount(t, test.kind, test.scope)
			base := executionTestRequest(t, "gemini", account, test.upstream, true, nil)
			systemContent, _ := app.NewTextExecutionContent("system exact")
			systemMessage, _ := app.NewExecutionMessage(
				app.ExecutionRoleSystem,
				[]app.ExecutionContent{systemContent},
			)
			request, err := app.NewExecutionRequest(app.ExecutionRequestInput{
				Model: base.Model(),
				Messages: []app.ExecutionMessage{
					systemMessage,
					base.Messages()[0],
				},
				Generation: base.Generation(),
				Stream:     true,
			})
			if err != nil {
				t.Fatal(err)
			}
			store, err := newSignatureStore(
				func() time.Time { return executionTestNow },
				bytes.NewReader(make([]byte, 64)),
			)
			if err != nil {
				t.Fatal(err)
			}
			translated, _, err := translateExecutionRequest(request, account, store)
			if err != nil {
				t.Fatal(err)
			}
			defer clear(translated)
			if !bytes.Equal(translated, []byte(test.want)) {
				t.Fatalf("carried system wire shape = %s", translated)
			}
			if bytes.Contains(translated, []byte(`"systemInstruction"`)) {
				t.Fatal("carried system translation emitted systemInstruction")
			}
			if bytes.Contains(translated, []byte(`"functionResponse"`)) {
				t.Fatal("no-tool translation gained a functionResponse")
			}
		})
	}
}

func TestExecutorFirstEventBoundaryToolContinuationAndLimits(t *testing.T) {
	account := executionTestAccount(t, personalKind, personalScope)
	request := executionTestRequest(t, "gemini", account, "publishers/google/models/gemini-boundary", true, nil)
	tests := []struct {
		name string
		body string
		want app.ExecutionFailureFact
	}{
		{name: "pre-event malformed", body: "data: {\n\n", want: app.ExecutionFailureAmbiguousTransport},
		{name: "invalid UTF-8", body: "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"" + string([]byte{0xff}) + "\"}]}}]}\n\n", want: app.ExecutionFailureAmbiguousTransport},
		{name: "invalid Unicode escape", body: "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"\\ud800\"}]}}]}\n\n", want: app.ExecutionFailureAmbiguousTransport},
		{name: "duplicate JSON field", body: "data: {\"candidates\":[],\"candidates\":[{\"finishReason\":\"STOP\"}]}\n\n", want: app.ExecutionFailureAmbiguousTransport},
		{name: "post-event malformed", body: "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"started\"}]}}]}\n\ndata: {\n\n", want: app.ExecutionFailureResponseStarted},
		{name: "tool call missing signature", body: "data: {\"candidates\":[{\"content\":{\"parts\":[{\"functionCall\":{\"name\":\"lookup\",\"args\":{}}}]},\"finishReason\":\"STOP\"}]}\n\n", want: app.ExecutionFailureAmbiguousTransport},
		{name: "tool call oversize signature", body: "data: {\"candidates\":[{\"content\":{\"parts\":[{\"functionCall\":{\"name\":\"lookup\",\"args\":{}},\"thoughtSignature\":\"" + strings.Repeat("x", maxContinuationSignatureBytes) + "\"}]},\"finishReason\":\"STOP\"}]}\n\n", want: app.ExecutionFailureAmbiguousTransport},
		{name: "tool call undeclared", body: "data: {\"candidates\":[{\"content\":{\"parts\":[{\"functionCall\":{\"name\":\"lookup\",\"args\":{}},\"thoughtSignature\":\"signature\"}]},\"finishReason\":\"STOP\"}]}\n\n", want: app.ExecutionFailureAmbiguousTransport},
		{name: "oversize line", body: "data: " + strings.Repeat("x", maxSSEExecutionEventBytes+1) + "\n\n", want: app.ExecutionFailureAmbiguousTransport},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			transport, _ := NewHTTPTransport(personalProjectRoundTrip(func(*http.Request) (*http.Response, error) {
				return response(http.StatusOK, test.body), nil
			}))
			executor := executionTestExecutor(t, account, transport)
			consumed := 0
			failure := executor.Execute(context.Background(), account, request, func(app.ExecutionEvent) error {
				consumed++
				return nil
			})
			if fact, present := failure.Fact(); !present || fact != test.want {
				t.Fatalf("failure fact = %q, want %q", fact, test.want)
			}
			if code, present := failure.PublicCode(); present {
				t.Fatalf("response-side failure unexpectedly carried public code %q", code)
			}
			if strings.HasPrefix(test.name, "tool call") && consumed != 0 {
				t.Fatal("tool call response leaked a normalized event before continuation storage")
			}
		})
	}

	t.Run("Personal wrapped first-event boundary", func(t *testing.T) {
		personal := executionTestAccount(t, personalKind, personalScope)
		personalRequest := executionTestRequest(t, "gemini", personal, "gemini-personal-boundary", true, nil)
		transport, _ := NewHTTPTransport(personalProjectRoundTrip(func(request *http.Request) (*http.Response, error) {
			if request.URL.String() == personalLoadCodeAssistEndpoint {
				return response(http.StatusOK, `{"cloudaicompanionProject":"personal-project"}`), nil
			}
			return response(
				http.StatusOK,
				"data: {\"response\":{\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"started\"}]}}]}}\n\n"+
					"data: {\"response\":{\n\n",
			), nil
		}))
		consumed := 0
		failure := executionTestExecutor(t, personal, transport).Execute(
			context.Background(),
			personal,
			personalRequest,
			func(app.ExecutionEvent) error {
				consumed++
				return nil
			},
		)
		if fact, _ := failure.Fact(); fact != app.ExecutionFailureResponseStarted || consumed != 1 {
			t.Fatalf("Personal wrapped boundary mismatch: fact=%q consumed=%d", fact, consumed)
		}
	})

	t.Run("non-stream first-event boundary", func(t *testing.T) {
		collectedRequest := executionTestRequest(t, "gemini", account, "publishers/google/models/gemini-boundary", false, nil)
		transport, _ := NewHTTPTransport(personalProjectRoundTrip(func(*http.Request) (*http.Response, error) {
			return response(http.StatusOK, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"started\"}]}}]}\n\ndata: {\n\n"), nil
		}))
		consumed := 0
		failure := executionTestExecutor(t, account, transport).Execute(
			context.Background(), account, collectedRequest, func(app.ExecutionEvent) error {
				consumed++
				return nil
			},
		)
		if fact, _ := failure.Fact(); fact != app.ExecutionFailureResponseStarted || consumed != 0 {
			t.Fatalf("non-stream boundary mismatch: fact=%q consumed=%d", fact, consumed)
		}
	})

	t.Run("error body status-only fallback", func(t *testing.T) {
		transport, _ := NewHTTPTransport(personalProjectRoundTrip(func(*http.Request) (*http.Response, error) {
			return response(http.StatusForbidden, strings.Repeat("x", maxExecutionErrorBytes+1)), nil
		}))
		failure := executionTestExecutor(t, account, transport).Execute(
			context.Background(), account, request, func(app.ExecutionEvent) error { return nil },
		)
		if fact, _ := failure.Fact(); fact != app.ExecutionFailurePermissionDenied {
			t.Fatalf("oversize error status fallback = %q", fact)
		}
	})
}

func TestExecutorNonStreamCollectorBoundAndConcurrentUse(t *testing.T) {
	account := executionTestAccount(t, personalKind, personalScope)
	nonStream := executionTestRequest(t, "gemini", account, "publishers/google/models/gemini-concurrent", false, nil)
	chunk := strings.Repeat("x", 900<<10)
	var stream strings.Builder
	for range 19 {
		stream.WriteString("data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":")
		encoded, _ := json.Marshal(chunk)
		stream.Write(encoded)
		stream.WriteString("}]}}]}\n\n")
	}
	transport, _ := NewHTTPTransport(personalProjectRoundTrip(func(*http.Request) (*http.Response, error) {
		return response(http.StatusOK, stream.String()), nil
	}))
	executor := executionTestExecutor(t, account, transport)
	failure := executor.Execute(context.Background(), account, nonStream, func(app.ExecutionEvent) error { return nil })
	if fact, _ := failure.Fact(); fact != app.ExecutionFailureResponseStarted {
		t.Fatalf("collector overflow fact = %q", fact)
	}

	validStream := executionTestRequest(t, "gemini", account, "publishers/google/models/gemini-concurrent", true, nil)
	concurrentTransport, _ := NewHTTPTransport(personalProjectRoundTrip(func(*http.Request) (*http.Response, error) {
		return response(http.StatusOK, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"ok\"}]},\"finishReason\":\"STOP\"}]}\n\n"), nil
	}))
	concurrentExecutor := executionTestExecutor(t, account, concurrentTransport)
	var wait sync.WaitGroup
	for range 16 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			result := concurrentExecutor.Execute(context.Background(), account, validStream, func(app.ExecutionEvent) error { return nil })
			if fact, present := result.Fact(); present {
				t.Errorf("concurrent execution failed: %s", fact)
			}
		}()
	}
	wait.Wait()
}

func executionTestExecutor(t *testing.T, account accounts.Account, transport *HTTPTransport) *Executor {
	t.Helper()
	executor, err := NewExecutor(
		&testExecutionCredentialPort{account: account, token: []byte("SENTINEL_EXECUTION_ACCESS_TOKEN")},
		transport,
		func() time.Time { return executionTestNow },
	)
	if err != nil {
		t.Fatal(err)
	}
	return executor
}

func executionTestAccount(t *testing.T, kind, scope string) accounts.Account {
	t.Helper()
	return testAccount(t, mustKind(t, kind), mustSubject(t, "execution-subject-"+kind), scope)
}

func executionTestRequest(
	t *testing.T,
	family string,
	account accounts.Account,
	upstream string,
	stream bool,
	tools []app.ToolDeclaration,
) app.ExecutionRequest {
	t.Helper()
	host, _ := models.ParseHostModelID("gemini-test")
	providerModel, _ := models.ParseProviderModelID("gemini-test")
	upstreamModel, err := models.ParseUpstreamExecutionModelID(upstream)
	if err != nil {
		t.Fatal(err)
	}
	familyID, err := models.ParseFamilyID(family)
	if err != nil {
		t.Fatal(err)
	}
	variant, err := models.NewServingVariant(models.ServingVariantInput{
		HostModelID: host, ProviderModelID: providerModel, UpstreamExecutionModelID: upstreamModel,
		FamilyID: familyID, DisplayName: models.AbsentDisplayName(), Capabilities: []models.Capability{models.CapabilityText},
		ContextTokenLimit: models.AbsentTokenLimit(), OutputTokenLimit: models.AbsentTokenLimit(), Freshness: models.FreshnessFresh,
	})
	if err != nil {
		t.Fatal(err)
	}
	identity, _ := app.NewExecutionModelIdentity(account.ProviderID, variant)
	content, _ := app.NewTextExecutionContent("hello")
	message, _ := app.NewExecutionMessage(app.ExecutionRoleUser, []app.ExecutionContent{content})
	generation, _ := app.NewGenerationParameters(app.GenerationParametersInput{})
	request, err := app.NewExecutionRequest(app.ExecutionRequestInput{
		Model: identity, Messages: []app.ExecutionMessage{message}, Tools: tools,
		Generation: generation, Stream: stream,
	})
	if err != nil {
		t.Fatal(err)
	}
	return request
}

// personalProjectRoundTrip answers the Personal project bootstrap and delegates
// every other call to the wrapped handler. It lets an execution test focus on the
// execution exchange while running the single Personal execution path.
func personalProjectRoundTrip(
	inner func(*http.Request) (*http.Response, error),
) roundTripFunc {
	return func(request *http.Request) (*http.Response, error) {
		if strings.Contains(request.URL.String(), "loadCodeAssist") {
			return response(http.StatusOK, `{"cloudaicompanionProject":"personal-project"}`), nil
		}
		if strings.Contains(request.URL.String(), "fetchAvailableModels") {
			return response(http.StatusOK, `{"models":{},"agentModelSorts":[]}`), nil
		}
		return inner(request)
	}
}

func TestExecutionStreamTimeoutsAndCancellation(t *testing.T) {
	t.Run("pre-event caller cancellation produces cancellation", func(t *testing.T) {
		account := executionTestAccount(t, personalKind, personalScope)
		request := executionTestRequest(t, "gemini", account, "gemini-cancel", true, nil)
		transport, err := NewHTTPTransport(personalProjectRoundTrip(func(httpRequest *http.Request) (*http.Response, error) {
			<-httpRequest.Context().Done()
			return nil, httpRequest.Context().Err()
		}))
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		failure := executionTestExecutor(t, account, transport).Execute(ctx, account, request, func(app.ExecutionEvent) error {
			return nil
		})
		if fact, present := failure.Fact(); !present || fact != app.ExecutionFailureCancellation {
			t.Fatalf("caller cancellation fact = %v, want %v", fact, app.ExecutionFailureCancellation)
		}
	})

	t.Run("control deadline and execution stream parity", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			account := executionTestAccount(t, personalKind, personalScope)
			const controlTimeout = 77 * time.Second
			executionCalls := 0
			mockRT := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				deadline, hasDeadline := req.Context().Deadline()
				if strings.Contains(req.URL.String(), "loadCodeAssist") {
					if !hasDeadline || time.Until(deadline) != controlTimeout {
						t.Errorf("project load deadline remaining = %v, want %v", time.Until(deadline), controlTimeout)
					}
					return response(http.StatusOK, `{"cloudaicompanionProject":"personal-project"}`), nil
				}
				if strings.Contains(req.URL.String(), "fetchAvailableModels") {
					return response(http.StatusOK, `{"models":{},"agentModelSorts":[]}`), nil
				}
				executionCalls++
				if hasDeadline || req.Header.Get("Accept") != "" {
					t.Error("execution must request upstream SSE without a total deadline or Accept header")
				}
				return response(http.StatusOK, toolTestFrame(`{"text":"resp"}`, "STOP")), nil
			})
			transport, err := newHTTPTransportWithTimeouts(mockRT, controlTimeout)
			if err != nil {
				t.Fatal(err)
			}
			executor := executionTestExecutor(t, account, transport)
			for _, stream := range []bool{true, false} {
				request := executionTestRequest(t, "gemini", account, "gemini-stream-parity", stream, nil)
				failure := executor.Execute(context.Background(), account, request, func(app.ExecutionEvent) error { return nil })
				if _, present := failure.Fact(); present {
					t.Fatalf("stream=%t execution failure = %v", stream, failure)
				}
			}
			if executionCalls != 2 {
				t.Fatalf("execution calls = %d, want 2", executionCalls)
			}
		})
	})
}

// Evidence probes pin the exact starting generation; production execution may
// use the newer generation atomically returned by credential refresh.
func sameExecutionAccount(expected, current accounts.Account, generation accounts.Generation) bool {
	return sameOrNewerExecutionAccount(expected, current, generation) && current.CredentialGeneration == expected.CredentialGeneration
}

func newExecutorWithEntropy(
	credentials app.CredentialUsePort,
	transport *HTTPTransport,
	clock func() time.Time,
	entropy io.Reader,
) (*Executor, error) {
	store, err := newSignatureStore(clock, entropy)
	if err != nil {
		return nil, executionFailureError()
	}
	return newExecutorWithStore(credentials, transport, clock, store)
}

func TestExecutorPostExecutionClosesResponseBodyOnDoErrorAndPreservesResponseNilSemantics(t *testing.T) {
	account := executionTestAccount(t, personalKind, personalScope)
	request := executionTestRequest(t, "gemini", account, "publishers/google/models/gemini-bodyclose", true, nil)

	redirectResponse := func(body *trackingReadCloser) *http.Response {
		header := make(http.Header)
		header.Set("Location", "https://example.test/redirected")
		return &http.Response{
			StatusCode: http.StatusFound,
			Header:     header,
			Body:       body,
		}
	}

	t.Run("execution post closes non-nil response body on error without transient misclassification", func(t *testing.T) {
		body := &trackingReadCloser{reader: strings.NewReader("ignored")}
		transport, err := NewHTTPTransport(personalProjectRoundTrip(func(*http.Request) (*http.Response, error) {
			return redirectResponse(body), nil
		}))
		if err != nil {
			t.Fatal(err)
		}
		transport.executionClient.CheckRedirect = func(*http.Request, []*http.Request) error {
			return io.ErrUnexpectedEOF
		}
		executor := executionTestExecutor(t, account, transport)
		failure := executor.Execute(context.Background(), account, request, func(app.ExecutionEvent) error { return nil })
		if !body.closed.Load() {
			t.Fatal("postExecution did not close response body on Do error")
		}
		if fact, present := failure.Fact(); !present || fact != app.ExecutionFailureAmbiguousTransport {
			t.Fatalf("failure fact = %q/%t, want AmbiguousTransport", fact, present)
		}
		if recovery := failure.RecoveryClass(); recovery == app.ExecutionRecoveryTransient {
			t.Fatalf("non-nil response error misclassified as transient recovery: %q", recovery)
		}
	})

	t.Run("project load closes non-nil response body on error without transient misclassification", func(t *testing.T) {
		body := &trackingReadCloser{reader: strings.NewReader("ignored")}
		transport, err := NewHTTPTransport(roundTripFunc(func(*http.Request) (*http.Response, error) {
			return redirectResponse(body), nil
		}))
		if err != nil {
			t.Fatal(err)
		}
		transport.personalClient.CheckRedirect = func(*http.Request, []*http.Request) error {
			return io.ErrUnexpectedEOF
		}
		executor := executionTestExecutor(t, account, transport)
		failure := executor.Execute(context.Background(), account, request, func(app.ExecutionEvent) error { return nil })
		if !body.closed.Load() {
			t.Fatal("project load postExecution did not close response body on Do error")
		}
		if fact, present := failure.Fact(); !present || fact != app.ExecutionFailureAmbiguousTransport {
			t.Fatalf("failure fact = %q/%t, want AmbiguousTransport", fact, present)
		}
		if recovery := failure.RecoveryClass(); recovery == app.ExecutionRecoveryTransient {
			t.Fatalf("non-nil project load response error misclassified as transient recovery: %q", recovery)
		}
	})

	t.Run("nil response with transient connection error keeps transient recovery", func(t *testing.T) {
		transport, err := NewHTTPTransport(personalProjectRoundTrip(func(*http.Request) (*http.Response, error) {
			return nil, io.ErrUnexpectedEOF
		}))
		if err != nil {
			t.Fatal(err)
		}
		executor := executionTestExecutor(t, account, transport)
		failure := executor.Execute(context.Background(), account, request, func(app.ExecutionEvent) error { return nil })
		if recovery := failure.RecoveryClass(); recovery != app.ExecutionRecoveryTransient {
			t.Fatalf("nil-response transient error recovery = %q, want transient", recovery)
		}
	})
}

func TestPersonalExecutionTranslationEnvelopeAndBareDuplicateRejection(t *testing.T) {
	t.Run("wrapped_and_bare_error_envelopes", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			wire string
		}{
			{
				name: "wrapped_error",
				wire: `{"response":{"error":{"code":503,"status":"UNAVAILABLE","message":"busy"}}}`,
			},
			{
				name: "bare_error",
				wire: `{"error":{"code":503,"status":"UNAVAILABLE","message":"busy"}}`,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				chunk, err := translatePersonalGoogleExecutionEvent([]byte(tc.wire))
				defer chunk.dispose()
				if err != nil || chunk.providerError == nil || chunk.providerError.Code != 503 || chunk.providerError.Status != "UNAVAILABLE" {
					t.Fatalf("error envelope = (%+v, %v), want 503 UNAVAILABLE", chunk.providerError, err)
				}
			})
		}
	})

	t.Run("rejects_duplicate_keys_and_malformed_envelopes", func(t *testing.T) {
		invalid := []struct {
			name string
			wire string
		}{
			{name: "duplicate_outer_response", wire: `{"response":{"candidates":[]},"response":{"candidates":[]}}`},
			{name: "duplicate_outer_sibling", wire: `{"response":{"candidates":[{"content":{"parts":[{"text":"hi"}]}}]},"extra":{"a":1,"a":2}}`},
			{name: "duplicate_inner_response", wire: `{"response":{"candidates":[{"content":{"parts":[{"text":"hi","text":"dup"}]}}]}}`},
			{name: "duplicate_bare_error", wire: `{"error":{"code":500,"code":500,"status":"INTERNAL","message":"x"}}`},
			{name: "done_sentinel", wire: `[DONE]`},
			{name: "non_object_array", wire: `[]`},
			{name: "non_object_number", wire: `123`},
			{name: "invalid_utf8", wire: "{\"response\":{\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"\xff\"}]}}]}}"},
		}
		for _, tc := range invalid {
			t.Run(tc.name, func(t *testing.T) {
				chunk, err := translatePersonalGoogleExecutionEvent([]byte(tc.wire))
				chunk.dispose()
				if err == nil {
					t.Fatalf("translatePersonalGoogleExecutionEvent(%s) unexpectedly succeeded", tc.name)
				}
				bareChunk, bareErr := translateGoogleExecutionChunk([]byte(tc.wire))
				bareChunk.dispose()
				if bareErr == nil {
					t.Fatalf("translateGoogleExecutionChunk(%s) unexpectedly succeeded", tc.name)
				}
			})
		}
	})

	t.Run("null_payload_parity", func(t *testing.T) {
		personalChunk, personalErr := translatePersonalGoogleExecutionEvent([]byte(`null`))
		defer personalChunk.dispose()
		bareChunk, bareErr := translateGoogleExecutionChunk([]byte(`null`))
		defer bareChunk.dispose()
		if personalErr != nil || bareErr != nil || personalChunk.valid || bareChunk.valid || len(personalChunk.items) != 0 || len(bareChunk.items) != 0 {
			t.Fatalf("null parity mismatch: personal=(%t,%v) bare=(%t,%v)", personalChunk.valid, personalErr, bareChunk.valid, bareErr)
		}
	})
}
