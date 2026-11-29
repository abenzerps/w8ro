package googlegemini

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/core/models"
)

func TestGoogleOutputTokenLimitProjection(t *testing.T) {
	const (
		hydrogen = "gemini-4-hydrogen-xhigh"
		gptOSS   = "gpt-oss-120b-medium"
		unknown  = "gemini-unknown-output"
	)
	discovery, err := os.ReadFile("testdata/personal_models_output_limits.json")
	if err != nil {
		t.Fatal(err)
	}
	variants, err := decodePersonalModels(withPersonalAgentSelector(t, discovery, hydrogen, gptOSS, unknown))
	if err != nil || variants.Len() != 3 {
		t.Fatalf("output limit catalog: variants=%d err=%v", variants.Len(), err)
	}
	catalog := make(map[string]models.ServingVariant, variants.Len())
	for _, variant := range variants.Values() {
		catalog[variant.ProviderModelID().String()] = variant
	}
	hydrogenLimit, hydrogenKnown := catalog[hydrogen].OutputTokenLimit().Value()
	gptOSSLimit, gptOSSKnown := catalog[gptOSS].OutputTokenLimit().Value()
	_, unknownModelHasLimit := catalog[unknown].OutputTokenLimit().Value()
	if !hydrogenKnown || !gptOSSKnown || unknownModelHasLimit {
		t.Fatal("unexpected output limit presence in discovery fixture")
	}

	account := executionTestAccount(t, personalKind, personalScope)
	base := executionTestRequest(t, "gemini", account, "gemini-output-limit-test", true, nil)
	for _, test := range []struct {
		name      string
		model     string
		requested *uint64
		want      *uint64
	}{
		{"absent_request_limit", hydrogen, nil, nil},
		{"unknown_model_limit", unknown, uint64Pointer(hydrogenLimit + 1), uint64Pointer(hydrogenLimit + 1)},
		{"below_model_limit", hydrogen, uint64Pointer(hydrogenLimit - 1), uint64Pointer(hydrogenLimit - 1)},
		{"at_hydrogen_limit", hydrogen, &hydrogenLimit, &hydrogenLimit},
		{"above_hydrogen_limit", hydrogen, uint64Pointer(hydrogenLimit + 1), &hydrogenLimit},
		{"at_gpt_oss_limit", gptOSS, &gptOSSLimit, &gptOSSLimit},
		{"above_gpt_oss_limit", gptOSS, uint64Pointer(gptOSSLimit + 1), &gptOSSLimit},
	} {
		t.Run(test.name, func(t *testing.T) {
			identity, err := app.NewExecutionModelIdentity(account.ProviderID, catalog[test.model])
			if err != nil {
				t.Fatal(err)
			}
			generation, err := app.NewGenerationParameters(app.GenerationParametersInput{MaxOutputTokens: test.requested})
			if err != nil {
				t.Fatal(err)
			}
			request, err := app.NewExecutionRequest(app.ExecutionRequestInput{
				Model: identity, Messages: base.Messages(), Generation: generation, Stream: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			store, err := newSignatureStore(func() time.Time { return executionTestNow }, bytes.NewReader(make([]byte, 64)))
			if err != nil {
				t.Fatal(err)
			}
			wire, _, err := translateExecutionRequest(request, account, store)
			if err != nil {
				t.Fatal(err)
			}
			defer clear(wire)
			var payload struct {
				GenerationConfig map[string]uint64 `json:"generationConfig"`
			}
			if err := json.Unmarshal(wire, &payload); err != nil {
				t.Fatal(err)
			}
			got, present := payload.GenerationConfig["maxOutputTokens"]
			if test.want == nil {
				if present {
					t.Fatalf("wire maxOutputTokens = %d, want absent", got)
				}
			} else if !present || got != *test.want {
				t.Fatalf("wire maxOutputTokens = %d (present %t), want %d", got, present, *test.want)
			}
			normalized, normalizedPresent := request.Generation().MaxOutputTokens()
			wantNormalized, wantNormalizedPresent := generation.MaxOutputTokens()
			if normalized != wantNormalized || normalizedPresent != wantNormalizedPresent {
				t.Fatal("wire projection changed the normalized request")
			}
		})
	}
}

// TestPersonalGenerationConfigOmitsThinkingConfig pins that no Personal
// upstream model receives generationConfig.thinkingConfig without positive evidence.
func TestPersonalGenerationConfigOmitsThinkingConfig(t *testing.T) {
	tests := []struct {
		name  string
		kind  string
		model string
	}{
		{"claude_without_positive_evidence", personalKind, "claude-sonnet-4-6"},
		{"other_personal_without_positive_evidence", personalKind, "gemini-unobserved"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			account := executionTestAccount(t, test.kind, personalScope)
			request := executionTestRequest(t, "gemini", account, test.model, true, nil)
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
			var wire struct {
				GenerationConfig map[string]json.RawMessage `json:"generationConfig"`
			}
			if json.Unmarshal(translated, &wire) != nil {
				t.Fatal("could not decode translated generation config")
			}
			if _, present := wire.GenerationConfig["thinkingConfig"]; present {
				t.Fatal("thinkingConfig unexpectedly present")
			}
		})
	}
}

func TestApplyExecutionToolsAndGenerationUsesOneContainerPerDeclaration(t *testing.T) {
	account := executionTestAccount(t, personalKind, "project-tool-containers")
	toolInputs := []struct {
		name        string
		description string
		schema      string
	}{
		{
			name:        "first_exact",
			description: "first description exact",
			schema:      `{"type":"object","properties":{"first":{"type":"string","default":"one"}},"required":["first"]}`,
		},
		{
			name:        "second_exact",
			description: "second description exact",
			schema:      `{"type":"object","properties":{"second":{"type":"integer","minimum":1}},"required":["second"]}`,
		},
	}
	tools := make([]app.ToolDeclaration, 0, len(toolInputs))
	wantSchemas := make([]json.RawMessage, 0, len(toolInputs))
	for _, input := range toolInputs {
		name, err := app.ParseToolName(input.name)
		if err != nil {
			t.Fatal(err)
		}
		schema, err := app.NewToolSchema([]byte(input.schema))
		if err != nil {
			t.Fatal(err)
		}
		tool, err := app.NewToolDeclaration(name, input.description, schema)
		if err != nil {
			t.Fatal(err)
		}
		tools = append(tools, tool)
		projected, err := projectGoogleToolSchema(schema.JSON())
		if err != nil {
			t.Fatal(err)
		}
		wantSchemas = append(wantSchemas, projected)
	}
	defer func() {
		for _, schema := range wantSchemas {
			clear(schema)
		}
	}()

	request := executionTestRequest(
		t, "gemini",
		account,
		"publishers/google/models/gemini-tool-containers",
		true,
		tools,
	)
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
		Tools []struct {
			Declarations []struct {
				Name        string          `json:"name"`
				Description string          `json:"description"`
				Parameters  json.RawMessage `json:"parametersJsonSchema"`
			} `json:"functionDeclarations"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(translated, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Tools) != 1 {
		t.Fatalf("tool container count = %d, want single 1xN container", len(got.Tools))
	}
	if len(got.Tools[0].Declarations) != len(toolInputs) {
		t.Fatalf("tool declaration count = %d, want %d", len(got.Tools[0].Declarations), len(toolInputs))
	}
	for index, declaration := range got.Tools[0].Declarations {
		if declaration.Name != toolInputs[index].name ||
			declaration.Description != toolInputs[index].description {
			t.Fatalf("tool declaration %d identity or order changed", index)
		}
		var gotSchema, wantSchema any
		if json.Unmarshal(declaration.Parameters, &gotSchema) != nil ||
			json.Unmarshal(wantSchemas[index], &wantSchema) != nil ||
			!reflect.DeepEqual(gotSchema, wantSchema) {
			t.Fatalf("tool declaration %d projected schema changed", index)
		}
	}

	withoutTools := executionTestRequest(
		t, "gemini",
		account,
		"publishers/google/models/gemini-no-tool-containers",
		true,
		nil,
	)
	translatedWithoutTools, _, err := translateExecutionRequest(withoutTools, account, store)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(translatedWithoutTools)
	var fields map[string]json.RawMessage
	if json.Unmarshal(translatedWithoutTools, &fields) != nil {
		t.Fatal("no-tools request is not valid JSON")
	}
	if _, present := fields["tools"]; present {
		t.Fatal("no-tools request must omit the tools field")
	}
}

// Constraints in the five legacy inputs are preserved by tool schema projection.
func TestProjectGoogleToolSchemaFiveLegacyInputsPreserveConstraints(t *testing.T) {
	input := loadGoogleSchemaSentinelFixture(t, "input_schemas.json")
	expected := loadGoogleSchemaSentinelFixture(t, "input_schemas.json")
	if len(input) != 5 || len(expected) != 5 {
		t.Fatalf("five-tool sentinel fixture size = input:%d expected:%d, want 5/5", len(input), len(expected))
	}

	counts := map[string]int{}
	for name, raw := range input {
		countGoogleSchemaKeywords(t, raw, counts)
		schema, err := app.NewToolSchema(raw)
		if err != nil {
			t.Fatalf("tool %q sentinel schema is not locally accepted: %v", name, err)
		}
		projected, err := projectGoogleToolSchema(schema.JSON())
		if err != nil {
			t.Fatalf("tool %q projection failed: %v", name, err)
		}
		wantRaw, present := expected[name]
		if !present {
			t.Fatalf("tool %q missing from expected goldens", name)
		}
		var gotValue, wantValue any
		if err := json.Unmarshal(projected, &gotValue); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(wantRaw, &wantValue); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(gotValue, wantValue) {
			t.Fatalf("tool %q projected schema mismatch:\ngot:  %s\nwant: %s", name, projected, wantRaw)
		}
	}
	if counts["default"] != 12 || counts["maxItems"] != 1 || counts["minimum"] != 1 || counts["maximum"] != 1 {
		t.Fatalf(
			"sentinel keyword counts = %v, want default:12 maxItems:1 minimum:1 maximum:1 (15 total)",
			counts,
		)
	}

	assertGoogleSchemaPropertyPreserved(t, input, "manage_records", "default")
	assertGoogleSchemaPropertyPreserved(t, input, "configure_alerts", "minimum")
	assertGoogleSchemaNestedItemsKeywordPreserved(t, input, "manage_records", "tags", "default")
}

func TestProjectGoogleToolSchemaFailsClosedOnMalformedInput(t *testing.T) {
	for name, value := range map[string][]byte{
		"trailing_garbage": []byte(`{"type":"object","properties":{}}x`),
		"non_object_root":  []byte(`[1,2,3]`),
		"invalid_json":     []byte(`not json`),
		// properties must be an object (property-name -> schema-node map).
		"properties_not_an_object": []byte(`{"type":"object","properties":["not","an","object"]}`),
		// a properties member must itself be a schema-node object.
		"scalar_property_schema": []byte(`{"type":"object","properties":{"city":"not-a-schema-node"}}`),
		// items must itself be a schema-node object, not a scalar.
		"scalar_items_schema": []byte(`{"type":"object","properties":{"tags":{"type":"array","items":"not-a-schema-node"}}}`),
		// items must itself be a schema-node object, not an array.
		"array_items_schema": []byte(`{"type":"object","properties":{"tags":{"type":"array","items":["not","a","schema-node"]}}}`),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := projectGoogleToolSchema(value); err == nil {
				t.Fatalf("expected fail-closed error for %q", value)
			}
		})
	}
}

func loadGoogleSchemaSentinelFixture(t *testing.T, name string) map[string]json.RawMessage {
	t.Helper()
	data, err := os.ReadFile("testdata/tool_schema_projection/" + name)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]json.RawMessage
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatal(err)
	}
	return decoded
}

func countGoogleSchemaKeywords(t *testing.T, raw json.RawMessage, counts map[string]int) {
	t.Helper()
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	var walk func(any)
	walk = func(value any) {
		object, ok := value.(map[string]any)
		if !ok {
			return
		}
		for keyword, member := range object {
			switch keyword {
			case "default", "maxItems", "minimum", "maximum":
				counts[keyword]++
			}
			switch keyword {
			case "properties":
				properties, ok := member.(map[string]any)
				if !ok {
					continue
				}
				for _, propertySchema := range properties {
					walk(propertySchema)
				}
			case "items":
				walk(member)
			}
		}
	}
	walk(decoded)
}

func assertGoogleSchemaPropertyPreserved(
	t *testing.T,
	input map[string]json.RawMessage,
	tool string,
	propertyName string,
) {
	t.Helper()
	schema, err := app.NewToolSchema(input[tool])
	if err != nil {
		t.Fatal(err)
	}
	projected, err := projectGoogleToolSchema(schema.JSON())
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(projected, &decoded); err != nil {
		t.Fatal(err)
	}
	properties, _ := decoded["properties"].(map[string]any)
	if _, present := properties[propertyName]; !present {
		t.Fatalf(
			"tool %q property named %q (same name as a removed schema keyword) was dropped instead of preserved",
			tool, propertyName,
		)
	}
}

func assertGoogleSchemaNestedItemsKeywordPreserved(
	t *testing.T,
	input map[string]json.RawMessage,
	tool string,
	arrayProperty string,
	keyword string,
) {
	t.Helper()
	schema, err := app.NewToolSchema(input[tool])
	if err != nil {
		t.Fatal(err)
	}
	projected, err := projectGoogleToolSchema(schema.JSON())
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(projected, &decoded); err != nil {
		t.Fatal(err)
	}
	properties, _ := decoded["properties"].(map[string]any)
	arrayNode, ok := properties[arrayProperty].(map[string]any)
	if !ok {
		t.Fatalf("tool %q property %q missing from projected schema", tool, arrayProperty)
	}
	items, ok := arrayNode["items"].(map[string]any)
	if !ok {
		t.Fatalf("tool %q property %q.items missing from projected schema", tool, arrayProperty)
	}
	if _, present := items[keyword]; !present {
		t.Fatalf("tool %q property %q.items.%q was removed by the projection", tool, arrayProperty, keyword)
	}
}

// TestTranslateExecutionRequestNoToolsMatchesPinnedReferenceOracle,
// TestTranslateExecutionRequestToolsMatchPinnedOracleWithCarriedSystem, and
// TestTranslateExecutionRequestContinuationMatchesPinnedReferenceOracle pin
// production translateExecutionRequest output against canonical expected
// Gemini generateContent payloads derived from the pinned reference commit's
// build_gemini_request/gemini_generate_content_payload oracle (see
// testdata/reference_semantic_parity/PROVENANCE.md). Comparison is by
// JSON value (array/message/tool order preserved, object key order ignored),
// matching how Go's map-based marshal differs harmlessly from the Python
// oracle's insertion-ordered dict marshal.

func TestTranslateExecutionRequestNoToolsMatchesPinnedReferenceOracle(t *testing.T) {
	account := executionTestAccount(t, personalKind, personalScope)
	request := parityExecutionRequest(
		t, account, "publishers/google/models/gemini-no-tools-parity",
		nil, nil, "What is the capital of France?",
	)
	store, err := newSignatureStore(func() time.Time { return executionTestNow }, bytes.NewReader(make([]byte, 64)))
	if err != nil {
		t.Fatal(err)
	}
	translated, _, err := translateExecutionRequest(request, account, store)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(translated)
	assertTranslatedMatchesPinnedGolden(t, translated, "no_tools_expected_gemini_request.json", false)
}

func TestTranslateExecutionRequestToolsMatchPinnedOracleWithCarriedSystem(t *testing.T) {
	account := executionTestAccount(t, personalKind, personalScope)
	schema, err := app.NewToolSchema([]byte(`{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}`))
	if err != nil {
		t.Fatal(err)
	}
	name, err := app.ParseToolName("get_weather")
	if err != nil {
		t.Fatal(err)
	}
	tool, err := app.NewToolDeclaration(name, "Get current weather for a city.", schema)
	if err != nil {
		t.Fatal(err)
	}
	systemText := "You are a helpful assistant."
	request := parityExecutionRequest(
		t, account, "publishers/google/models/gemini-tools-parity",
		&systemText, []app.ToolDeclaration{tool}, "What's the weather in Paris?",
	)
	store, err := newSignatureStore(func() time.Time { return executionTestNow }, bytes.NewReader(make([]byte, 64)))
	if err != nil {
		t.Fatal(err)
	}
	translated, _, err := translateExecutionRequest(request, account, store)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(translated)
	assertTranslatedMatchesPinnedGolden(t, translated, "tools_expected_gemini_request.json", false)
}

// TestTranslateExecutionRequestMergesAdjacentTextContentsWithoutEmptyText
// covers the gateway drop rule: removing a contentless message can leave two
// adjacent text-only messages with the same role. The wire must carry one
// content for that role and must never contain an empty text part.
func TestTranslateExecutionRequestMergesAdjacentTextContentsWithoutEmptyText(t *testing.T) {
	account := executionTestAccount(t, personalKind, personalScope)
	build := func(t *testing.T, role app.ExecutionMessageRole, texts ...string) []app.ExecutionMessage {
		t.Helper()
		messages := make([]app.ExecutionMessage, 0, len(texts))
		for _, text := range texts {
			content, err := app.NewTextExecutionContent(text)
			if err != nil {
				t.Fatal(err)
			}
			message, err := app.NewExecutionMessage(role, []app.ExecutionContent{content})
			if err != nil {
				t.Fatal(err)
			}
			messages = append(messages, message)
		}
		return messages
	}
	base := executionTestRequest(t, "gemini", account, "publishers/google/models/merge-test", false, nil)
	generation := base.Generation()
	tests := []struct {
		name         string
		messages     []app.ExecutionMessage
		wantContents int
		mergedIndex  int
	}{
		{
			name: "adjacent user text",
			messages: append(
				build(t, app.ExecutionRoleUser, "first"),
				build(t, app.ExecutionRoleUser, "second")...,
			),
			wantContents: 1,
			mergedIndex:  0,
		},
		{
			name: "adjacent assistant text",
			messages: append(
				build(t, app.ExecutionRoleUser, "question"),
				build(t, app.ExecutionRoleAssistant, "first", "second")...,
			),
			wantContents: 2,
			mergedIndex:  1,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request, err := app.NewExecutionRequest(app.ExecutionRequestInput{
				Model: base.Model(), Messages: test.messages,
				Generation: generation, Stream: false,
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
			if bytes.Contains(translated, []byte(`"text":""`)) {
				t.Fatalf("wire contains an empty text part: %s", translated)
			}
			var wire googleExecutionRequest
			if err := json.Unmarshal(translated, &wire); err != nil {
				t.Fatal(err)
			}
			if len(wire.Contents) != test.wantContents {
				t.Fatalf("content count = %d, want %d: %s", len(wire.Contents), test.wantContents, translated)
			}
			merged := wire.Contents[test.mergedIndex]
			if len(merged.Parts) < 2 {
				t.Fatalf("merged part count = %d, want at least 2", len(merged.Parts))
			}
			for _, part := range merged.Parts {
				if part.Text == nil || *part.Text == "" {
					t.Fatalf("merged part is not non-empty text: %+v", part)
				}
			}
		})
	}
}

// TestClearGoogleRequestPartWipesSignatureAndUpstreamCallIDFields verifies
// directly that the shared cleanup helper used by both clearGoogleRequestSignatures' per-part
// loop and translateExecutionRequest's duplicate-publicID discard branch
// actually zeroes all three provider-private wire fields it claims to --
// ThoughtSignature, FunctionCall.ID and FunctionResponse.ID -- and is safe
// to call on a nil part or on a part with nil FunctionCall/FunctionResponse.
func TestClearGoogleRequestPartWipesSignatureAndUpstreamCallIDFields(t *testing.T) {
	signature := []byte(`"SENTINEL_SIGNATURE"`)
	callID := []byte(`"toolu_vrtx_SENTINEL_CALL"`)
	responseID := []byte(`"toolu_vrtx_SENTINEL_RESPONSE"`)
	part := googleExecutionPart{
		ThoughtSignature: signature,
		FunctionCall:     &googleFunctionCall{Name: "lookup_weather", ID: callID},
		FunctionResponse: &googleFunctionResponse{Name: "lookup_weather", ID: responseID},
	}
	clearGoogleRequestPart(&part)
	zeroed := func(value []byte) bool { return bytes.Equal(value, make([]byte, len(value))) }
	if !zeroed(signature) || !zeroed(callID) || !zeroed(responseID) {
		t.Fatalf(
			"clearGoogleRequestPart did not wipe all three fields: signature=%q id=%q responseID=%q",
			signature, callID, responseID,
		)
	}
	// Must not panic on nil part, or on a part with no FunctionCall/FunctionResponse.
	clearGoogleRequestPart(nil)
	empty := googleExecutionPart{}
	clearGoogleRequestPart(&empty)
}

// TestResolveToolCallPartSharesUpstreamCallIDCloneWithFunctionCallID pins the
// single-clone ownership model:
// resolveToolCallPart must not make an independent second clone of the
// captured upstream call ID for resolvedContinuationCall — it aliases the
// same backing array as the part it just built, so the shared
// clearGoogleRequestPart helper (proven above to actually wipe its fields)
// clears both names through one call.
func TestResolveToolCallPartSharesUpstreamCallIDCloneWithFunctionCallID(t *testing.T) {
	account := executionTestAccount(t, personalKind, personalScope)
	base := executionTestRequest(t, "gemini", account, "gemini-personal-single-clone", true, continuationTestTools(t))
	store, err := newSignatureStore(func() time.Time { return executionTestNow }, &incrementingEntropy{})
	if err != nil {
		t.Fatal(err)
	}
	toolName, err := app.ParseToolName("lookup_weather")
	if err != nil {
		t.Fatal(err)
	}
	arguments, err := app.NewToolArguments([]byte(`{"city":"Istanbul"}`))
	if err != nil {
		t.Fatal(err)
	}
	argumentBytes := arguments.JSON()
	publicIDs, err := store.putBatch([]continuationPut{{
		binding: continuationBinding{accountID: account.ID, upstream: base.Model().Variant().UpstreamExecutionModelID()}, name: toolName.String(), arguments: argumentBytes,
		upstreamCallID: []byte(`"toolu_vrtx_SENTINEL_OWNERSHIP"`),
	}})
	clear(argumentBytes)
	if err != nil || len(publicIDs) != 1 {
		t.Fatalf("could not prepare continuation evidence: ids=%v err=%v", publicIDs, err)
	}
	call, err := app.NewToolCall(publicIDs[0], toolName, arguments)
	if err != nil {
		t.Fatal(err)
	}
	request := continuationRequest(t, base, []app.ExecutionMessage{base.Messages()[0]}, &account.ID)
	part, resolution, err := resolveToolCallPart(request, account, store, nil, call)
	if err != nil {
		t.Fatal(err)
	}
	if part.FunctionCall == nil || len(part.FunctionCall.ID) == 0 || len(resolution.upstreamCallID) == 0 {
		t.Fatal("expected a captured upstream call ID on both part.FunctionCall.ID and resolution.upstreamCallID")
	}
	if &part.FunctionCall.ID[0] != &resolution.upstreamCallID[0] {
		t.Fatal("resolution.upstreamCallID is an independent clone, not an alias of part.FunctionCall.ID")
	}
	clearGoogleRequestPart(&part)
	if !bytes.Equal(resolution.upstreamCallID, make([]byte, len(resolution.upstreamCallID))) {
		t.Fatal("clearGoogleRequestPart(&part) did not wipe the aliased resolution.upstreamCallID")
	}
}

// TestTranslateExecutionRequestDuplicateToolCallIsRejected proves only the
// behavioral half of the duplicate-publicID discard
// path: translateExecutionRequest still rejects a public continuation ID
// reused twice as a tool call within one assistant message. It does not and
// cannot observe whether the discarded part's provider-private bytes were
// wiped -- part/resolution are local to translateExecutionRequest and never
// returned. That byte-wipe guarantee is proven at the unit level instead by
// TestClearGoogleRequestPartWipesSignatureAndUpstreamCallIDFields (the
// shared helper genuinely zeroes all three fields) together with
// TestResolveToolCallPartSharesUpstreamCallIDCloneWithFunctionCallID (calling
// that same helper on FunctionCall.ID also zeroes the aliased
// resolution.upstreamCallID, which is exactly what the duplicate branch now
// calls).
func TestTranslateExecutionRequestDuplicateToolCallIsRejected(t *testing.T) {
	account := executionTestAccount(t, personalKind, personalScope)
	base := executionTestRequest(t, "gemini", account, "gemini-personal-duplicate", true, continuationTestTools(t))
	store, err := newSignatureStore(func() time.Time { return executionTestNow }, &incrementingEntropy{})
	if err != nil {
		t.Fatal(err)
	}
	toolName, err := app.ParseToolName("lookup_weather")
	if err != nil {
		t.Fatal(err)
	}
	arguments, err := app.NewToolArguments([]byte(`{"city":"Istanbul"}`))
	if err != nil {
		t.Fatal(err)
	}
	argumentBytes := arguments.JSON()
	publicIDs, err := store.putBatch([]continuationPut{{
		binding: continuationBinding{accountID: account.ID, upstream: base.Model().Variant().UpstreamExecutionModelID()}, name: toolName.String(), arguments: argumentBytes,
		upstreamCallID: []byte(`"toolu_vrtx_SENTINEL_DUPLICATE"`),
	}})
	clear(argumentBytes)
	if err != nil || len(publicIDs) != 1 {
		t.Fatalf("could not prepare continuation evidence: ids=%v err=%v", publicIDs, err)
	}
	call, err := app.NewToolCall(publicIDs[0], toolName, arguments)
	if err != nil {
		t.Fatal(err)
	}
	user := base.Messages()[0]
	duplicateAssistant := assistantToolCallMessage(t, []app.ToolCall{call, call})
	request := continuationRequest(t, base, []app.ExecutionMessage{user, duplicateAssistant}, &account.ID)
	translated, _, err := translateExecutionRequest(request, account, store)
	clear(translated)
	if !errors.Is(err, errContinuationUnavailable) {
		t.Fatalf("duplicate public tool-call ID was not rejected: %v", err)
	}
}

func parityExecutionRequest(
	t *testing.T,
	account accounts.Account,
	upstream string,
	systemText *string,
	tools []app.ToolDeclaration,
	userText string,
) app.ExecutionRequest {
	t.Helper()
	host, err := models.ParseHostModelID("gemini-parity-test")
	if err != nil {
		t.Fatal(err)
	}
	providerModel, err := models.ParseProviderModelID("gemini-parity-test")
	if err != nil {
		t.Fatal(err)
	}
	upstreamModel, err := models.ParseUpstreamExecutionModelID(upstream)
	if err != nil {
		t.Fatal(err)
	}
	family, err := models.ParseFamilyID("gemini")
	if err != nil {
		t.Fatal(err)
	}
	variant, err := models.NewServingVariant(models.ServingVariantInput{
		HostModelID: host, ProviderModelID: providerModel, UpstreamExecutionModelID: upstreamModel,
		FamilyID: family, DisplayName: models.AbsentDisplayName(), Capabilities: []models.Capability{models.CapabilityText},
		ContextTokenLimit: models.AbsentTokenLimit(), OutputTokenLimit: models.AbsentTokenLimit(), Freshness: models.FreshnessFresh,
	})
	if err != nil {
		t.Fatal(err)
	}
	identity, err := app.NewExecutionModelIdentity(account.ProviderID, variant)
	if err != nil {
		t.Fatal(err)
	}
	messages := make([]app.ExecutionMessage, 0, 2)
	if systemText != nil {
		content, err := app.NewTextExecutionContent(*systemText)
		if err != nil {
			t.Fatal(err)
		}
		message, err := app.NewExecutionMessage(app.ExecutionRoleSystem, []app.ExecutionContent{content})
		if err != nil {
			t.Fatal(err)
		}
		messages = append(messages, message)
	}
	userContent, err := app.NewTextExecutionContent(userText)
	if err != nil {
		t.Fatal(err)
	}
	userMessage, err := app.NewExecutionMessage(app.ExecutionRoleUser, []app.ExecutionContent{userContent})
	if err != nil {
		t.Fatal(err)
	}
	messages = append(messages, userMessage)
	generation, err := app.NewGenerationParameters(app.GenerationParametersInput{})
	if err != nil {
		t.Fatal(err)
	}
	request, err := app.NewExecutionRequest(app.ExecutionRequestInput{
		Model: identity, Messages: messages, Tools: tools, Generation: generation, Stream: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return request
}

func assertTranslatedMatchesPinnedGolden(
	t *testing.T,
	translated []byte,
	goldenFile string,
	stripThoughtSignature bool,
) {
	t.Helper()
	goldenData, err := os.ReadFile("testdata/reference_semantic_parity/" + goldenFile)
	if err != nil {
		t.Fatal(err)
	}
	var got, want any
	if err := json.Unmarshal(translated, &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(goldenData, &want); err != nil {
		t.Fatal(err)
	}
	if stripThoughtSignature {
		stripGoogleThoughtSignatures(got)
	}
	// Intentional parametersJsonSchema field-name mapping relative to the oracle.
	if object, ok := want.(map[string]any); ok {
		if goldenFile == "tools_expected_gemini_request.json" {
			// The historical oracle retains the old system field; amend only its transport.
			delete(object, "systemInstruction")
			first := object["contents"].([]any)[0].(map[string]any)
			first["parts"] = append([]any{map[string]any{
				"text": "<instructions>\nYou are a helpful assistant.\n</instructions>\n\n",
			}}, first["parts"].([]any)...)
		}
		if tools, ok := object["tools"].([]any); ok {
			for _, tool := range tools {
				for _, decl := range tool.(map[string]any)["functionDeclarations"].([]any) {
					fn := decl.(map[string]any)
					fn["parametersJsonSchema"] = fn["parameters"]
					delete(fn, "parameters")
				}
			}
		}
	}
	if !reflect.DeepEqual(got, want) {
		gotJSON, _ := json.MarshalIndent(got, "", "  ")
		wantJSON, _ := json.MarshalIndent(want, "", "  ")
		t.Fatalf(
			"translated request does not match pinned reference oracle golden %s:\ngot:  %s\nwant: %s",
			goldenFile, gotJSON, wantJSON,
		)
	}
}

func stripGoogleThoughtSignatures(value any) {
	switch typed := value.(type) {
	case map[string]any:
		delete(typed, "thoughtSignature")
		for _, member := range typed {
			stripGoogleThoughtSignatures(member)
		}
	case []any:
		for _, item := range typed {
			stripGoogleThoughtSignatures(item)
		}
	}
}

func fixedPersonalContinuationIdentity() personalContinuationIdentity {
	return personalContinuationIdentity{
		sessionID:    "-1234567890123456789",
		cascadeID:    "11111111-1111-4111-8111-111111111111",
		trajectoryID: "22222222-2222-4222-8222-222222222222",
		turn:         0,
	}
}

func fixedPersonalExecutionIdentity() personalExecutionIdentity {
	return personalExecutionIdentity{
		requestID: "agent/01234567-89ab-4def-8123-456789abcdef",
		sessionID: fixedPersonalContinuationIdentity().sessionID,
	}
}

// TestExecutionTranslationRefusesNonPersonalAccount pins the Personal-only
// projection boundary: an account of any other kind is refused before a request is
// translated.
func TestExecutionTranslationRefusesNonPersonalAccount(t *testing.T) {
	account := executionTestAccount(t, personalKind, personalScope)
	request := executionTestRequest(t, "other", account, "gpt-oss-120b-medium", true, nil)
	store, err := newSignatureStore(
		func() time.Time { return executionTestNow },
		bytes.NewReader(make([]byte, 64)),
	)
	if err != nil {
		t.Fatal(err)
	}
	unsupported := executionTestAccount(t, "other-kind", "scope-unsupported")
	translated, _, translateErr := translateExecutionRequest(request, unsupported, store)
	if translateErr == nil {
		clear(translated)
		t.Fatal("a non-Personal account was translated")
	}
	if len(translated) != 0 {
		clear(translated)
		t.Fatal("a refused translation produced a request body")
	}
}

// translateExecutionRequest treats cached continuation data only as optional hints.
// Structural call/result correlation is independent of cache lifetime.
func translateExecutionRequest(
	request app.ExecutionRequest, account accounts.Account, store *signatureStore,
) ([]byte, continuationRequestState, error) {
	return translateExecutionRequestWithObservations(request, account, store, nil)
}

func translateExecutionRequestWithObservations(
	request app.ExecutionRequest, account accounts.Account, store *signatureStore, observations *executionObservationStore,
) ([]byte, continuationRequestState, error) {
	translated, state, err := prepareExecutionRequest(request, account, store, observations)
	if err != nil {
		return nil, state, err
	}
	defer clearGoogleRequestSignatures(translated)
	value, err := json.Marshal(translated)
	return value, state, err
}

func TestPersonalExecutionEnvelopePresizedAndHTMLSafe(t *testing.T) {
	account := executionTestAccount(t, personalKind, personalScope)
	request := executionTestRequest(t, "gemini", account, "gemini-envelope-test", true, nil)
	identity := personalExecutionIdentity{
		requestID: "agent/12345678-1234-4234-8234-1234567890ab",
		sessionID: "-1234567890123456789",
	}

	t.Run("html_escape_and_no_trailing_newline_parity", func(t *testing.T) {
		text := "<script>a & b > c</script>"
		translated := &googleExecutionRequest{
			Contents: []googleExecutionContent{{
				Role:  "user",
				Parts: []googleExecutionPart{{Text: &text}},
			}},
		}
		got, err := personalExecutionEnvelope(request, []byte("sentinel-project"), "account-project", identity, translated)
		if err != nil {
			t.Fatalf("personalExecutionEnvelope: %v", err)
		}
		defer clear(got)
		if len(got) == 0 || got[len(got)-1] == '\n' {
			t.Fatalf("envelope ended with trailing newline: %q", got)
		}
		if !bytes.Contains(got, []byte(`\u003cscript\u003ea \u0026 b \u003e c\u003c/script\u003e`)) {
			t.Fatalf("HTML characters were not escaped: %s", got)
		}
		accountProject := "account-project"
		want, err := json.Marshal(struct {
			RequestID      string                   `json:"requestId"`
			UserAgent      string                   `json:"userAgent"`
			RequestType    string                   `json:"requestType"`
			Model          string                   `json:"model"`
			Project        string                   `json:"project"`
			AccountProject *string                  `json:"accountProject,omitempty"`
			Request        personalExecutionRequest `json:"request"`
		}{
			RequestID:      identity.requestID,
			UserAgent:      personalExecutionBodyUserAgent,
			RequestType:    personalExecutionBodyRequestTypeAgent,
			Model:          request.Model().Variant().UpstreamExecutionModelID().String(),
			Project:        "sentinel-project",
			AccountProject: &accountProject,
			Request:        personalExecutionRequest{googleExecutionRequest: translated, SessionID: identity.sessionID},
		})
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("envelope mismatch:\ngot:  %s\nwant: %s", got, want)
		}
	})

	t.Run("large_inline_image_single_presized_buffer", func(t *testing.T) {
		mime := googleImageString("image/png")
		data := googleImageString(strings.Repeat("A", 48<<20))
		translated := &googleExecutionRequest{
			Contents: []googleExecutionContent{{
				Role: "user",
				Parts: []googleExecutionPart{{
					InlineData: &googleInlineData{MIMEType: &mime, Data: &data},
				}},
			}},
		}
		estimate := estimateEnvelopeJSONSize(
			identity.requestID,
			request.Model().Variant().UpstreamExecutionModelID().String(),
			"sentinel-project",
			"",
			identity.sessionID,
			identity.labels,
			translated,
		)
		got, err := personalExecutionEnvelope(request, []byte("sentinel-project"), "", identity, translated)
		if err != nil {
			t.Fatalf("personalExecutionEnvelope(48MiB): %v", err)
		}
		defer clear(got)
		if len(got) < 48<<20 || got[0] != '{' || got[len(got)-1] != '}' {
			t.Fatalf("unexpected 48MiB envelope bounds: len=%d first=%q last=%q", len(got), got[0], got[len(got)-1])
		}
		if estimate < len(got)+1 || estimate-len(got) > 4096 {
			t.Fatalf("estimateEnvelopeJSONSize = %d, encoded len = %d (want tight upper bound)", estimate, len(got))
		}
		if cap(got) < estimate || cap(got) > estimate+8192 {
			t.Fatalf("cap(got) = %d, want pre-sized capacity within one size class of %d (no buffer doubling)", cap(got), estimate)
		}
	})

	t.Run("large_escaped_text_single_presized_buffer_and_marshal_parity", func(t *testing.T) {
		unit := strings.Repeat("x", 90) + `<>&"\\` + "\n\t\b\f\x00\u2028\u2029"
		text := strings.Repeat(unit, 40000)
		translated := &googleExecutionRequest{
			Contents: []googleExecutionContent{{
				Role:  "user",
				Parts: []googleExecutionPart{{Text: &text}},
			}},
		}
		estimate := estimateEnvelopeJSONSize(
			identity.requestID,
			request.Model().Variant().UpstreamExecutionModelID().String(),
			"sentinel-project",
			"",
			identity.sessionID,
			identity.labels,
			translated,
		)
		got, err := personalExecutionEnvelope(request, []byte("sentinel-project"), "", identity, translated)
		if err != nil {
			t.Fatalf("personalExecutionEnvelope(escaped text): %v", err)
		}
		defer clear(got)
		if estimate < len(got)+1 || estimate-len(got) > 4096 {
			t.Fatalf("estimateEnvelopeJSONSize(escaped) = %d, encoded len = %d", estimate, len(got))
		}
		if cap(got) < estimate || cap(got) > estimate+8192 {
			t.Fatalf("cap(got) = %d, want pre-sized capacity within one size class of %d (no buffer doubling)", cap(got), estimate)
		}
		want, err := json.Marshal(struct {
			RequestID   string                   `json:"requestId"`
			UserAgent   string                   `json:"userAgent"`
			RequestType string                   `json:"requestType"`
			Model       string                   `json:"model"`
			Project     string                   `json:"project"`
			Request     personalExecutionRequest `json:"request"`
		}{
			RequestID:   identity.requestID,
			UserAgent:   personalExecutionBodyUserAgent,
			RequestType: personalExecutionBodyRequestTypeAgent,
			Model:       request.Model().Variant().UpstreamExecutionModelID().String(),
			Project:     "sentinel-project",
			Request:     personalExecutionRequest{googleExecutionRequest: translated, SessionID: identity.sessionID},
		})
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("escaped large text envelope diverged from json.Marshal (len got=%d want=%d)", len(got), len(want))
		}
	})

	t.Run("marshal_error_rejected_with_translation_stage", func(t *testing.T) {
		translated := &googleExecutionRequest{
			Contents: []googleExecutionContent{{
				Role: "model",
				Parts: []googleExecutionPart{{
					FunctionCall: &googleFunctionCall{
						Name: "broken",
						Args: json.RawMessage("{invalid"),
					},
				}},
			}},
		}
		got, err := personalExecutionEnvelope(request, []byte("sentinel-project"), "", identity, translated)
		if err == nil || got != nil {
			t.Fatalf("expected marshal error, got len=%d err=%v", len(got), err)
		}
		var rejection continuationRejectionError
		if !errors.As(err, &rejection) || rejection.stage != executionInternalFailureTranslationMarshal {
			t.Fatalf("unexpected error = %v", err)
		}
	})
}
