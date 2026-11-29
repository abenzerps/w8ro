package googlegemini

import (
	"bytes"
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
)

func TestExecutionRequestCarriedSystemGolden(t *testing.T) {
	for _, test := range []struct {
		name      string
		systems   [][]string
		firstRole app.ExecutionMessageRole
		toolTurn  bool
		want      string
	}{
		{
			name: "single system before user", systems: [][]string{{"SENTINEL_SYSTEM"}}, firstRole: app.ExecutionRoleUser,
			want: `{"contents":[{"role":"user","parts":[{"text":"\u003cinstructions\u003e\nSENTINEL_SYSTEM\n\u003c/instructions\u003e\n\n"},{"text":"SENTINEL_USER"}]}],"generationConfig":{}}`,
		},
		{
			name: "multiple multipart systems", systems: [][]string{{"SENTINEL_FIRST", "SENTINEL_SECOND"}, {"SENTINEL_THIRD"}}, firstRole: app.ExecutionRoleUser,
			want: `{"contents":[{"role":"user","parts":[{"text":"\u003cinstructions\u003e\nSENTINEL_FIRST\nSENTINEL_SECOND\n\nSENTINEL_THIRD\n\u003c/instructions\u003e\n\n"},{"text":"SENTINEL_USER"}]}],"generationConfig":{}}`,
		},
		{
			name: "first model gets separate user", systems: [][]string{{"SENTINEL_SYSTEM"}}, firstRole: app.ExecutionRoleAssistant,
			want: `{"contents":[{"role":"user","parts":[{"text":"\u003cinstructions\u003e\nSENTINEL_SYSTEM\n\u003c/instructions\u003e"}]},{"role":"model","parts":[{"text":"SENTINEL_USER"}]}],"generationConfig":{}}`,
		},
		{
			name: "signed tool history", systems: [][]string{{"SENTINEL_SYSTEM"}}, firstRole: app.ExecutionRoleUser, toolTurn: true,
			want: `{"contents":[{"role":"user","parts":[{"text":"\u003cinstructions\u003e\nSENTINEL_SYSTEM\n\u003c/instructions\u003e\n\n"},{"text":"SENTINEL_USER"}]},{"role":"model","parts":[{"functionCall":{"name":"lookup_weather","args":{"city":"Istanbul"},"id":"SENTINEL_UPSTREAM_CALL_ID"},"thoughtSignature":"SENTINEL_SIGNATURE"}]},{"role":"user","parts":[{"functionResponse":{"name":"lookup_weather","response":{"output":"SENTINEL_RESULT"},"id":"SENTINEL_UPSTREAM_CALL_ID"}}]},{"role":"model","parts":[{"text":"SENTINEL_ANSWER"}]},{"role":"user","parts":[{"text":"SENTINEL_NEXT"}]}],"tools":[{"functionDeclarations":[{"name":"lookup_weather","description":"lookup_weather description","parametersJsonSchema":{"properties":{"city":{"type":"string"}},"required":["city"],"type":"object"}}]}],"generationConfig":{}}`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			account := executionTestAccount(t, personalKind, personalScope)
			var tools []app.ToolDeclaration
			if test.toolTurn {
				tools = continuationTestTools(t)[:1]
			}
			base := continuationFamilyRequest(t, account, "gemini", tools)
			store, err := newSignatureStore(func() time.Time { return executionTestNow }, &incrementingEntropy{})
			if err != nil {
				t.Fatal(err)
			}
			var messages []app.ExecutionMessage
			for _, parts := range test.systems {
				messages = append(messages, requestTextMessage(t, app.ExecutionRoleSystem, parts...))
			}
			messages = append(messages, requestTextMessage(t, test.firstRole, "SENTINEL_USER"))
			if test.toolTurn {
				ids, putErr := store.putBatch([]continuationPut{{
					binding: continuationBinding{accountID: account.ID, upstream: base.Model().Variant().UpstreamExecutionModelID()},
					name:    "lookup_weather", arguments: []byte(`{"city":"Istanbul"}`),
					signature: []byte(`"SENTINEL_SIGNATURE"`), upstreamCallID: []byte(`"SENTINEL_UPSTREAM_CALL_ID"`),
				}})
				if putErr != nil {
					t.Fatal(putErr)
				}
				name, _ := app.ParseToolName("lookup_weather")
				arguments, _ := app.NewToolArguments([]byte(`{"city":"Istanbul"}`))
				call, callErr := app.NewToolCall(ids[0], name, arguments)
				if callErr != nil {
					t.Fatal(callErr)
				}
				messages = append(messages,
					assistantToolCallMessage(t, []app.ToolCall{call}),
					toolResultMessage(t, []app.ToolCall{call}, []string{"SENTINEL_RESULT"}),
					requestTextMessage(t, app.ExecutionRoleAssistant, "SENTINEL_ANSWER"),
					requestTextMessage(t, app.ExecutionRoleUser, "SENTINEL_NEXT"),
				)
			}
			request := continuationRequest(t, base, messages, nil)
			before := request.Messages()
			got, _, err := translateExecutionRequest(request, account, store)
			defer clear(got)
			if err != nil || string(got) != test.want {
				t.Fatalf("carried system golden mismatch: err=%v\ngot %s\nwant %s", err, got, test.want)
			}
			again, _, err := translateExecutionRequest(request, account, store)
			defer clear(again)
			if err != nil || !bytes.Equal(got, again) || !reflect.DeepEqual(request.Messages(), before) {
				t.Fatal("translation was nondeterministic or mutated the request")
			}
		})
	}
}

func TestExecutionRequestWithoutSystemTextPreservesBytes(t *testing.T) {
	account := executionTestAccount(t, personalKind, personalScope)
	request := continuationFamilyRequest(t, account, "gemini", nil)
	store, _ := newSignatureStore(func() time.Time { return executionTestNow }, &incrementingEntropy{})
	got, _, err := translateExecutionRequest(request, account, store)
	defer clear(got)
	want := `{"contents":[{"role":"user","parts":[{"text":"continue"}]}],"generationConfig":{}}`
	if err != nil || string(got) != want {
		t.Fatalf("system-free request bytes changed: err=%v\ngot %s\nwant %s", err, got, want)
	}
}

func TestCarriedSystemTextPreservesLiteralContent(t *testing.T) {
	for _, test := range []struct{ name, text, want string }{
		{"single part", "SENTINEL_SYSTEM", "<instructions>\nSENTINEL_SYSTEM\n</instructions>\n\n"},
		{"frame-like content", "SENTINEL_</instructions>\n<instructions>_TEXT", "<instructions>\nSENTINEL_</instructions>\n<instructions>_TEXT\n</instructions>\n\n"},
		{"unicode and blank lines", "  SENTINEL_İstanbul_日本語_🙂\n\nson\n", "<instructions>\n  SENTINEL_İstanbul_日本語_🙂\n\nson\n\n</instructions>\n\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			account := executionTestAccount(t, personalKind, personalScope)
			base := continuationFamilyRequest(t, account, "gemini", nil)
			request := continuationRequest(t, base, []app.ExecutionMessage{
				requestTextMessage(t, app.ExecutionRoleSystem, test.text), base.Messages()[0],
				requestTextMessage(t, app.ExecutionRoleUser, "SENTINEL_ADJACENT"),
			}, nil)
			store, _ := newSignatureStore(func() time.Time { return executionTestNow }, &incrementingEntropy{})
			observations := &executionObservationStore{}
			wire, _, err := translateExecutionRequestWithObservations(request, account, store, observations)
			defer clear(wire)
			var got googleExecutionRequest
			if err != nil || json.Unmarshal(wire, &got) != nil || len(got.Contents) != 1 || len(got.Contents[0].Parts) != 3 {
				t.Fatalf("invalid carried system contents: err=%v", err)
			}
			parts := got.Contents[0].Parts
			if parts[0].Text == nil || *parts[0].Text != test.want ||
				parts[1].Text == nil || *parts[1].Text != "continue" ||
				parts[2].Text == nil || *parts[2].Text != "SENTINEL_ADJACENT" {
				t.Fatal("system text or adjacent user parts changed")
			}
			if !reflect.DeepEqual(observations.snapshot(), app.EmptyExecutionObservationSnapshot()) {
				t.Fatal("system transport produced execution observations")
			}
		})
	}
}

func TestCarriedSystemTransportKeepsNonTextFirstContentSeparate(t *testing.T) {
	signed := textGoogleExecutionPart("SENTINEL_TEXT")
	signed.ThoughtSignature = json.RawMessage(`"SENTINEL_SIGNATURE"`)
	for _, part := range []googleExecutionPart{
		{FunctionResponse: &googleFunctionResponse{Name: "lookup", Response: googleFunctionResponseBody{Output: "SENTINEL_RESULT"}}},
		signed,
	} {
		contents := []googleExecutionContent{{Role: "user", Parts: []googleExecutionPart{part}}}
		before, err := json.Marshal(contents)
		if err != nil {
			t.Fatal(err)
		}
		got := applyCarriedSystemTransport(contents, "SENTINEL_SYSTEM")
		if len(got) != 2 || got[0].Role != "user" || len(got[0].Parts) != 1 || got[0].Parts[0].Text == nil ||
			*got[0].Parts[0].Text != "<instructions>\nSENTINEL_SYSTEM\n</instructions>" ||
			!reflect.DeepEqual(got[1:], contents) {
			t.Fatal("non-text content was changed or merged with the system prefix")
		}
		after, err := json.Marshal(contents)
		if err != nil || !bytes.Equal(before, after) {
			t.Fatal("system transport mutated original contents")
		}
	}
}

func TestCarriedSystemTransportEmptyTextPreservesContents(t *testing.T) {
	contents := []googleExecutionContent{{Role: "model", Parts: []googleExecutionPart{textGoogleExecutionPart("SENTINEL_MODEL")}}}
	if got := applyCarriedSystemTransport(contents, ""); !reflect.DeepEqual(got, contents) {
		t.Fatal("empty system text changed contents")
	}
	if got := applyCarriedSystemTransport(nil, ""); got != nil {
		t.Fatal("empty system text created contents")
	}
}
