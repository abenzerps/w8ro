package googlegemini

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
)

func requestTextMessage(t *testing.T, role app.ExecutionMessageRole, texts ...string) app.ExecutionMessage {
	t.Helper()
	contents := make([]app.ExecutionContent, 0, len(texts))
	for _, text := range texts {
		content, err := app.NewTextExecutionContent(text)
		if err != nil {
			t.Fatal(err)
		}
		contents = append(contents, content)
	}
	message, err := app.NewExecutionMessage(role, contents)
	if err != nil {
		t.Fatal(err)
	}
	return message
}

func TestExecutionRequestBytesCarrySystemTextAndPreserveToolsAndGeneration(t *testing.T) {
	account := executionTestAccount(t, personalKind, personalScope)
	base := continuationFamilyRequest(t, account, "gemini", continuationTestTools(t))
	temperature, topP, limit := 0.25, 0.75, uint64(123)
	generation, err := app.NewGenerationParameters(app.GenerationParametersInput{Temperature: &temperature, TopP: &topP, MaxOutputTokens: &limit})
	if err != nil {
		t.Fatal(err)
	}
	request, err := app.NewExecutionRequest(app.ExecutionRequestInput{
		Model: base.Model(), Tools: base.Tools(), Generation: generation,
		Messages: []app.ExecutionMessage{
			requestTextMessage(t, app.ExecutionRoleSystem, "system one", "system continuation"),
			requestTextMessage(t, app.ExecutionRoleSystem, "system two"),
			requestTextMessage(t, app.ExecutionRoleUser, "intro", "question"),
			requestTextMessage(t, app.ExecutionRoleAssistant, "answer one", "answer two"),
			requestTextMessage(t, app.ExecutionRoleUser, "next"),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	store, _ := newSignatureStore(func() time.Time { return executionTestNow }, &incrementingEntropy{})
	observations := &executionObservationStore{}
	got, state, err := translateExecutionRequestWithObservations(request, account, store, observations)
	defer clear(got)
	want := `{"contents":[{"role":"user","parts":[{"text":"\u003cinstructions\u003e\nsystem one\nsystem continuation\n\nsystem two\n\u003c/instructions\u003e\n\n"},{"text":"intro"},{"text":"question"}]},{"role":"model","parts":[{"text":"answer one"},{"text":"answer two"}]},{"role":"user","parts":[{"text":"next"}]}],"tools":[{"functionDeclarations":[{"name":"lookup_weather","description":"lookup_weather description","parametersJsonSchema":{"properties":{"city":{"type":"string"}},"required":["city"],"type":"object"}},{"name":"lookup_time","description":"lookup_time description","parametersJsonSchema":{"properties":{"city":{"type":"string"}},"required":["city"],"type":"object"}}]}],"generationConfig":{"temperature":0.25,"topP":0.75,"maxOutputTokens":123}}`
	if err != nil || string(got) != want || state.hasIdentity || len(state.batches) != 0 || !reflect.DeepEqual(observations.snapshot(), app.EmptyExecutionObservationSnapshot()) {
		t.Fatalf("request byte projection changed: err=%v state=%#v\ngot %s\nwant %s", err, state, got, want)
	}
}

func TestExecutionRequestBytesPreserveParallelResultOrderAndSessionSelection(t *testing.T) {
	account := executionTestAccount(t, personalKind, personalScope)
	base := continuationFamilyRequest(t, account, "gemini", nil)
	for _, historical := range []bool{false, true} {
		for _, cached := range []bool{false, true} {
			t.Run(map[bool]string{false: "current", true: "historical"}[historical]+"/"+map[bool]string{false: "unsigned", true: "signed"}[cached], func(t *testing.T) {
				store, _ := newSignatureStore(func() time.Time { return executionTestNow }, &incrementingEntropy{})
				binding := continuationBinding{accountID: account.ID, upstream: base.Model().Variant().UpstreamExecutionModelID(), identity: fixedPersonalContinuationIdentity()}
				var signature []byte
				if cached {
					signature = []byte(`"SENTINEL_SIGNATURE"`)
				}
				ids, err := store.putBatch([]continuationPut{
					{binding: binding, name: "lookup", arguments: []byte(`{}`), signature: signature, upstreamCallID: []byte(`"SENTINEL_FIRST"`)},
					{binding: binding, name: "lookup", arguments: []byte(`{}`), signature: signature, upstreamCallID: []byte(`"SENTINEL_SECOND"`)},
				})
				if err != nil {
					t.Fatal(err)
				}
				name, _ := app.ParseToolName("lookup")
				args, _ := app.NewToolArguments([]byte(`{}`))
				first, _ := app.NewToolCall(ids[0], name, args)
				second, _ := app.NewToolCall(ids[1], name, args)
				text, _ := app.NewTextExecutionContent("before calls")
				firstContent, _ := app.NewToolCallExecutionContent(first)
				secondContent, _ := app.NewToolCallExecutionContent(second)
				assistant, err := app.NewExecutionMessage(app.ExecutionRoleAssistant, []app.ExecutionContent{text, firstContent, secondContent})
				if err != nil {
					t.Fatal(err)
				}
				messages := []app.ExecutionMessage{base.Messages()[0], assistant, toolResultMessage(t, []app.ToolCall{second}, []string{"second result"}), toolResultMessage(t, []app.ToolCall{first}, []string{"first result"})}
				if historical {
					messages = append(messages, requestTextMessage(t, app.ExecutionRoleUser, "next"))
				}
				request := continuationRequest(t, base, messages, nil)
				observations := &executionObservationStore{}
				wire, state, err := translateExecutionRequestWithObservations(request, account, store, observations)
				defer clear(wire)
				firstSignature := `,"thoughtSignature":"skip_thought_signature_validator"`
				if cached {
					firstSignature = `,"thoughtSignature":"SENTINEL_SIGNATURE"`
				} else if historical {
					firstSignature = ""
				}
				want := `{"contents":[{"role":"user","parts":[{"text":"continue"}]},{"role":"model","parts":[{"text":"before calls"},{"functionCall":{"name":"lookup","args":{},"id":"SENTINEL_FIRST"}` + firstSignature + `},{"functionCall":{"name":"lookup","args":{},"id":"SENTINEL_SECOND"}}]},{"role":"user","parts":[{"functionResponse":{"name":"lookup","response":{"output":"first result"},"id":"SENTINEL_FIRST"}},{"functionResponse":{"name":"lookup","response":{"output":"second result"},"id":"SENTINEL_SECOND"}}]}`
				if historical {
					want += `,{"role":"user","parts":[{"text":"next"}]}`
				}
				want += `],"generationConfig":{}}`
				wantHasIdentity := !historical
				wantIdentity := binding.identity
				if historical {
					wantIdentity = personalContinuationIdentity{}
				}
				wantObservations := &executionObservationStore{}
				if !cached {
					wantObservations.recordContinuation(executionContinuationFallbackSignature)
					wantObservations.recordContinuation(executionContinuationFallbackSignature)
				}
				if err != nil || string(wire) != want || state.hasIdentity != wantHasIdentity || state.identity != wantIdentity || !reflect.DeepEqual(observations.snapshot(), wantObservations.snapshot()) {
					t.Fatalf("parallel continuation changed: err=%v state=%#v wantIdentity=%#v\ngot %s\nwant %s", err, state, wantIdentity, wire, want)
				}
			})
		}
	}
}

func TestExecutionRequestRejectionsKeepPriorityAndCompletedObservations(t *testing.T) {
	account := executionTestAccount(t, personalKind, personalScope)
	base := continuationFamilyRequest(t, account, "gemini", nil)
	name, _ := app.ParseToolName("lookup")
	args, _ := app.NewToolArguments([]byte(`{}`))
	call, _ := app.NewToolCall("client-call", name, args)
	assistant := assistantToolCallMessage(t, []app.ToolCall{call})
	system := requestTextMessage(t, app.ExecutionRoleSystem, "system")
	for _, test := range []struct {
		name                                     string
		messages                                 []app.ExecutionMessage
		invalidRequest, invalidAccount, nilStore bool
		stage                                    executionInternalFailureStage
		cause                                    error
		fallback                                 uint64
	}{
		{"invalid request first", nil, true, false, false, executionInternalFailureTranslationInputInvalid, errExecutionTranslation, 0},
		{"invalid account first", base.Messages(), false, true, false, executionInternalFailureTranslationInputInvalid, errExecutionTranslation, 0},
		{"nil store first", base.Messages(), false, false, true, executionInternalFailureTranslationInputInvalid, errExecutionTranslation, 0},
		{"system only", []app.ExecutionMessage{system}, false, false, false, executionInternalFailureTranslationEmptyContents, errExecutionTranslation, 0},
		{"late system", []app.ExecutionMessage{base.Messages()[0], system}, false, false, false, executionInternalFailureTranslationRole, errExecutionTranslation, 0},
		{"outstanding call precedes late system", []app.ExecutionMessage{base.Messages()[0], assistant, system}, false, false, false, executionInternalFailureContinuationUnconsumedResolved, errContinuationUnavailable, 1},
		{"trailing unresolved call", []app.ExecutionMessage{base.Messages()[0], assistant}, false, false, false, executionInternalFailureContinuationUnconsumedResolved, errContinuationUnavailable, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := app.ExecutionRequest{}
			if !test.invalidRequest {
				request = continuationRequest(t, base, test.messages, nil)
			}
			selected := account
			if test.invalidAccount {
				selected = accounts.Account{}
			}
			store, _ := newSignatureStore(func() time.Time { return executionTestNow }, &incrementingEntropy{})
			if test.nilStore {
				store = nil
			}
			observations := &executionObservationStore{}
			wire, state, err := translateExecutionRequestWithObservations(request, selected, store, observations)
			defer clear(wire)
			var rejection continuationRejectionError
			if !errors.Is(err, test.cause) || !errors.As(err, &rejection) || rejection.stage != test.stage || wire != nil || state.hasIdentity || len(state.batches) != 0 {
				t.Fatalf("rejection changed: err=%v state=%#v", err, state)
			}
			want := &executionObservationStore{}
			if test.fallback > 0 {
				want.recordContinuation(executionContinuationFallbackSignature)
				want.recordContinuation(executionContinuationSyntheticUpstreamID)
			}
			if !reflect.DeepEqual(observations.snapshot(), want.snapshot()) {
				t.Fatalf("rejected request observations changed: %#v", observations.snapshot())
			}
		})
	}
}

func TestEstimateEnvelopeJSONSizeFiveStrictCases(t *testing.T) {
	account := executionTestAccount(t, personalKind, personalScope)
	baseReq := executionTestRequest(t, "gemini", account, "gemini-estimate-test", true, nil)
	identity := fixedPersonalExecutionIdentity()
	upstreamModel := baseReq.Model().Variant().UpstreamExecutionModelID().String()

	assertTight := func(t *testing.T, name string, id personalExecutionIdentity, translated *googleExecutionRequest) {
		t.Helper()
		estimate := estimateEnvelopeJSONSize(
			id.requestID,
			upstreamModel,
			"sentinel-project",
			"",
			id.sessionID,
			id.labels,
			translated,
		)
		got, err := personalExecutionEnvelope(baseReq, []byte("sentinel-project"), "", id, translated)
		if err != nil {
			t.Fatalf("%s: personalExecutionEnvelope: %v", name, err)
		}
		defer clear(got)
		if estimate < len(got)+1 || estimate-len(got) > 4096 {
			t.Fatalf("%s: estimate=%d len=%d diff=%d (want >= len+1 and diff <= 4096)", name, estimate, len(got), estimate-len(got))
		}
	}

	t.Run("1_ampersand_fileUri", func(t *testing.T) {
		uri := googleImageString("https://images.example.test/a.png?" + strings.Repeat("k=v&x=y&", 120))
		translated := &googleExecutionRequest{
			Contents: []googleExecutionContent{{
				Role:  "user",
				Parts: []googleExecutionPart{{FileData: &googleFileData{MIMEType: "image/png", FileURI: &uri}}},
			}},
			GenerationConfig: &googleGenerationConfig{},
		}
		assertTight(t, "fileUri", identity, translated)
	})

	t.Run("2_html_escaped_args", func(t *testing.T) {
		args := json.RawMessage(fmt.Sprintf(`{"html":"%s"}`, strings.Repeat("<script>a&b>c</script>", 80)))
		translated := &googleExecutionRequest{
			Contents: []googleExecutionContent{{
				Role: "model",
				Parts: []googleExecutionPart{{
					FunctionCall: &googleFunctionCall{Name: "run", Args: args, ID: json.RawMessage(`"id_1"`)},
				}},
			}},
			GenerationConfig: &googleGenerationConfig{},
		}
		assertTight(t, "args", identity, translated)
	})

	t.Run("3_html_escaped_thought_signature", func(t *testing.T) {
		sig := json.RawMessage(fmt.Sprintf(`"%s"`, strings.Repeat("A<B>&C", 150)))
		translated := &googleExecutionRequest{
			Contents: []googleExecutionContent{{
				Role: "model",
				Parts: []googleExecutionPart{{
					FunctionCall:     &googleFunctionCall{Name: "run", Args: json.RawMessage(`{}`), ID: json.RawMessage(`"id_1"`)},
					ThoughtSignature: sig,
				}},
			}},
			GenerationConfig: &googleGenerationConfig{},
		}
		assertTight(t, "thoughtSignature", identity, translated)
	})

	t.Run("4_forty_tools_1xN", func(t *testing.T) {
		decls := make([]googleFunctionDeclaration, 0, 40)
		for i := range 40 {
			decls = append(decls, googleFunctionDeclaration{
				Name:        fmt.Sprintf("tool_%02d", i),
				Description: fmt.Sprintf("Tool %d description with <tag> & details", i),
				Parameters:  json.RawMessage(`{"type":"object","properties":{"q":{"type":"string","description":"a<b&c>d"}},"required":["q"]}`),
			})
		}
		text := "run tools"
		translated := &googleExecutionRequest{
			Contents:         []googleExecutionContent{{Role: "user", Parts: []googleExecutionPart{{Text: &text}}}},
			Tools:            []googleExecutionTool{{FunctionDeclarations: decls}},
			GenerationConfig: &googleGenerationConfig{},
		}
		assertTight(t, "40_tools_1xN", identity, translated)
	})

	t.Run("5_full_labels_and_thinkingConfig", func(t *testing.T) {
		contID := fixedPersonalContinuationIdentity()
		contID.turn = 2
		mode1ID := personalExecutionIdentity{
			requestID: fmt.Sprintf("agent/%s/1760000000000/%s/5", contID.cascadeID, contID.trajectoryID),
			sessionID: contID.sessionID,
			labels: buildPersonalExecutionLabels(contID, personalModelMeta{
				family:    "claude",
				modelEnum: "MODEL_CLAUDE_SONNET_5_5_HIGH",
			}),
		}
		text := "think deeply"
		for _, level := range []googleThinkingLevel{3, 100} {
			translated := &googleExecutionRequest{
				Contents: []googleExecutionContent{{Role: "user", Parts: []googleExecutionPart{{Text: &text}}}},
				GenerationConfig: &googleGenerationConfig{
					ThinkingConfig: &googleThinkingConfig{IncludeThoughts: true, ThinkingLevel: level},
				},
			}
			assertTight(t, fmt.Sprintf("labels_thinking_%d", level), mode1ID, translated)
		}
	})
}
