package googlegemini

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
)

func TestExecutorCarriedSystemPrefixSurvivesToolContinuation(t *testing.T) {
	bodies := make(chan []byte, 3)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		if r.URL.Path == "/v1internal:loadCodeAssist" {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"cloudaicompanionProject":"sentinel-project"}`)
			return
		}
		if r.URL.Path == "/v1internal:fetchAvailableModels" {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"models":{},"agentModelSorts":[]}`)
			return
		}
		if r.URL.Path != "/v1internal:streamGenerateContent" || r.URL.RawQuery != "alt=sse" {
			http.Error(w, "unexpected endpoint", http.StatusBadRequest)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "request body unavailable", http.StatusBadRequest)
			return
		}
		select {
		case bodies <- body:
		default:
			http.Error(w, "unexpected extra execution", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if !bytes.Contains(body, []byte(`"functionCall":`)) {
			fmt.Fprint(w, "data: "+`{"response":{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"lookup_weather","args":{"city":"Istanbul"},"id":"SENTINEL_WEATHER_ID"},"thoughtSignature":"SENTINEL_SIGNATURE"},{"functionCall":{"name":"lookup_time","args":{"city":"Istanbul"},"id":"SENTINEL_TIME_ID"}}]},"finishReason":"STOP"}]}}`+"\n\n")
			return
		}
		fmt.Fprint(w, "data: "+`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"SENTINEL_COMPLETED"}]},"finishReason":"STOP"}]}}`+"\n\n")
	}))
	t.Cleanup(server.Close)
	target, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	client := server.Client()
	t.Cleanup(client.CloseIdleConnections)
	transport, err := NewHTTPTransport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != personalLoadCodeAssistEndpoint &&
			r.URL.String() != personalModelsEndpoint &&
			r.URL.String() != personalExecutionEndpoint {
			t.Fatal("executor changed its upstream endpoint")
		}
		if r.Header.Get("Authorization") != "Bearer SENTINEL_EXECUTION_ACCESS_TOKEN" ||
			r.Header.Get("User-Agent") != wantCompatibilityUserAgent {
			t.Fatal("executor changed its request headers")
		}
		if r.URL.String() == personalExecutionEndpoint && r.Header.Get("Accept") != "" {
			t.Fatal("execution request unexpectedly set Accept header")
		}
		local := r.Clone(r.Context())
		local.URL.Scheme, local.URL.Host = target.Scheme, target.Host
		return client.Transport.RoundTrip(local)
	}))
	if err != nil {
		t.Fatal(err)
	}
	account := executionTestAccount(t, personalKind, personalScope)
	base := continuationFamilyRequest(t, account, "gemini", continuationTestTools(t))
	executor := continuationTestExecutor(t, account, transport, &incrementingEntropy{}, func() time.Time { return executionTestNow })
	messages := []app.ExecutionMessage{
		requestTextMessage(t, app.ExecutionRoleSystem, "SENTINEL_FIRST", "SENTINEL_SECOND"),
		requestTextMessage(t, app.ExecutionRoleSystem, "SENTINEL_THIRD"),
		base.Messages()[0],
	}
	events := executeContinuationRequest(t, executor, account, continuationRequest(t, base, messages, nil))
	calls := toolCallsFromEvents(t, events)
	if len(calls) != 2 || finishFromEvents(t, events) != app.ExecutionFinishToolCalls {
		t.Fatal("initial execution did not complete both tool calls")
	}
	messages = append(messages,
		assistantToolCallMessage(t, calls),
		toolResultMessage(t, []app.ToolCall{calls[1], calls[0]}, []string{"SENTINEL_TIME", "SENTINEL_WEATHER"}),
	)
	events = executeContinuationRequest(t, executor, account, continuationRequest(t, base, messages, nil))
	if len(events) != 2 || finishFromEvents(t, events) != app.ExecutionFinishStop {
		t.Fatal("tool-result execution did not finish normally")
	}
	if text, ok := events[0].Content(); !ok || text != "SENTINEL_COMPLETED" {
		t.Fatal("tool-result execution lost its continuation content")
	}
	messages = append(messages,
		requestTextMessage(t, app.ExecutionRoleAssistant, "SENTINEL_COMPLETED"),
		requestTextMessage(t, app.ExecutionRoleUser, "SENTINEL_NEXT"),
	)
	events = executeContinuationRequest(t, executor, account, continuationRequest(t, base, messages, nil))
	if finishFromEvents(t, events) != app.ExecutionFinishStop || len(bodies) != 3 {
		t.Fatal("follow-up turn did not finish with exactly three upstream executions")
	}
	wantPrefix := `{"text":"\u003cinstructions\u003e\nSENTINEL_FIRST\nSENTINEL_SECOND\n\nSENTINEL_THIRD\n\u003c/instructions\u003e\n\n"}`
	wantCalls := []string{
		`{"functionCall":{"name":"lookup_weather","args":{"city":"Istanbul"},"id":"SENTINEL_WEATHER_ID"},"thoughtSignature":"SENTINEL_SIGNATURE"}`,
		`{"functionCall":{"name":"lookup_time","args":{"city":"Istanbul"},"id":"SENTINEL_TIME_ID"}}`,
	}
	wantResults := []string{
		`{"functionResponse":{"name":"lookup_weather","response":{"output":"SENTINEL_WEATHER"},"id":"SENTINEL_WEATHER_ID"}}`,
		`{"functionResponse":{"name":"lookup_time","response":{"output":"SENTINEL_TIME"},"id":"SENTINEL_TIME_ID"}}`,
	}
	var firstSession string
	var firstTools, firstGeneration json.RawMessage
	for turn := range 3 {
		var got struct {
			RequestType string `json:"requestType"`
			Request     struct {
				Contents []struct {
					Role  string            `json:"role"`
					Parts []json.RawMessage `json:"parts"`
				} `json:"contents"`
				System     json.RawMessage `json:"systemInstruction"`
				Tools      json.RawMessage `json:"tools"`
				Generation json.RawMessage `json:"generationConfig"`
				SessionID  string          `json:"sessionId"`
				ToolConfig json.RawMessage `json:"toolConfig"`
			} `json:"request"`
		}
		body := <-bodies
		if json.Unmarshal(body, &got) != nil || got.Request.System != nil ||
			got.RequestType != "agent" || got.Request.ToolConfig != nil ||
			!validPersonalExecutionSessionID(got.Request.SessionID) {
			t.Fatalf("turn %d changed the execution envelope or emitted systemInstruction", turn)
		}
		contents := got.Request.Contents
		if len(contents) != 1+2*turn || contents[0].Role != "user" || len(contents[0].Parts) != 2 ||
			string(contents[0].Parts[0]) != wantPrefix || string(contents[0].Parts[1]) != `{"text":"continue"}` {
			t.Fatalf("turn %d changed the byte-exact system prefix or original user part", turn)
		}
		if turn == 0 {
			firstSession, firstTools, firstGeneration = got.Request.SessionID, got.Request.Tools, got.Request.Generation
			continue
		}
		if (turn == 1 && got.Request.SessionID != firstSession) || !bytes.Equal(got.Request.Tools, firstTools) ||
			!bytes.Equal(got.Request.Generation, firstGeneration) {
			t.Fatalf("turn %d changed continuation session selection, tools or generation", turn)
		}
		if contents[1].Role != "model" || contents[2].Role != "user" || len(contents[1].Parts) != 2 || len(contents[2].Parts) != 2 {
			t.Fatalf("turn %d changed tool call/result grouping", turn)
		}
		for i := range wantCalls {
			if string(contents[1].Parts[i]) != wantCalls[i] || string(contents[2].Parts[i]) != wantResults[i] {
				t.Fatalf("turn %d changed tool order, upstream IDs or thought signature", turn)
			}
		}
	}
}
