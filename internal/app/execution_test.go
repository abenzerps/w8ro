package app

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/core/models"
)

func TestToolNameUsesExactGrammarWithoutSanitation(t *testing.T) {
	for _, value := range []string{"tool", "Tool_1", "_", "_" + strings.Repeat("a", 63), "tool-name", "sentinel-mcp__sentinel_tool"} {
		name, err := ParseToolName(value)
		if err != nil || name.String() != value || name.Validate() != nil {
			t.Fatalf("valid exact tool name %q rejected: %v", value, err)
		}
	}
	for _, value := range []string{
		"", "-tool", "1tool", " tool", "tool ", "tool.name", "tööl", strings.Repeat("a", 65),
	} {
		if name, err := ParseToolName(value); err == nil || name != (ToolName{}) || err.Error() != "invalid_request" {
			t.Fatalf("invalid tool name %q was sanitized or accepted: %#v, %v", value, name, err)
		}
	}
}

func TestToolArgumentsRequireStrictJSONObject(t *testing.T) {
	valid := []byte(` { "city" : "Istanbul", "units": ["c"] } `)
	arguments, err := NewToolArguments(valid)
	if err != nil || string(arguments.JSON()) != `{"city":"Istanbul","units":["c"]}` ||
		arguments.Validate() != nil {
		t.Fatalf("valid arguments rejected: %v", err)
	}
	valid[3] = 'X'
	if string(arguments.JSON()) != `{"city":"Istanbul","units":["c"]}` {
		t.Fatal("tool arguments retained caller-owned JSON bytes")
	}
	returned := arguments.JSON()
	returned[2] = 'X'
	if string(arguments.JSON()) != `{"city":"Istanbul","units":["c"]}` {
		t.Fatal("tool arguments accessor exposed mutable JSON bytes")
	}
	for _, value := range [][]byte{
		[]byte(``),
		[]byte(`{"x":`),
		[]byte(`{"x":1} trailing`),
		[]byte(`null`),
		[]byte(`"raw"`),
		[]byte(`[1,2]`),
		[]byte(`{"x":1,"x":2}`),
	} {
		if result, err := NewToolArguments(value); err == nil || result.value != nil || err.Error() != "invalid_request" {
			t.Fatalf("non-object, malformed, or ambiguous arguments accepted: %q", value)
		}
	}
}

func TestToolArgumentsCanonicalDigestFailsClosed(t *testing.T) {
	// Negative / fail-closed cases
	failClosedCases := []struct {
		name      string
		arguments ToolArguments
	}{
		{
			name:      "zero_value",
			arguments: ToolArguments{},
		},
		{
			name:      "malformed_json",
			arguments: ToolArguments{value: []byte(`{"x":`)},
		},
		{
			name:      "incomplete_json",
			arguments: ToolArguments{value: []byte(`{"a": [1, 2`)},
		},
		{
			name:      "non_json_bytes",
			arguments: ToolArguments{value: []byte(`not json at all`)},
		},
	}

	for _, tc := range failClosedCases {
		t.Run(tc.name, func(t *testing.T) {
			digest, ok := tc.arguments.CanonicalDigest()
			if ok || digest != [sha256.Size]byte{} {
				t.Fatalf("expected false and zero digest for %s, got ok=%v digest=%x", tc.name, ok, digest)
			}
		})
	}

	// Positive control: valid 2-key arguments with different key orders produce identical digest
	arg1, err := NewToolArguments([]byte(`{"name":"search","query":"istanbul"}`))
	if err != nil {
		t.Fatal(err)
	}
	arg2, err := NewToolArguments([]byte(`{"query":"istanbul","name":"search"}`))
	if err != nil {
		t.Fatal(err)
	}
	digest1, ok1 := arg1.CanonicalDigest()
	digest2, ok2 := arg2.CanonicalDigest()
	if !ok1 || !ok2 {
		t.Fatalf("expected ok=true, got ok1=%v, ok2=%v", ok1, ok2)
	}
	if digest1 == [sha256.Size]byte{} {
		t.Fatal("expected non-zero digest")
	}
	if digest1 != digest2 {
		t.Fatalf("canonical digest mismatch for different key orders: %x != %x", digest1, digest2)
	}
}

func TestToolArgumentsCachedValidationAndClone(t *testing.T) {
	args, err := NewToolArguments([]byte(` { "city" : "Istanbul" } `))
	if err != nil {
		t.Fatalf("NewToolArguments() error = %v", err)
	}
	cloned := cloneToolArguments(args)
	if !cloned.valid {
		t.Fatal("cloneToolArguments dropped valid cache flag")
	}
	raw := cloned.JSON()
	raw[0] = '['
	if cloned.Validate() != nil || args.Validate() != nil {
		t.Fatal("JSON() mutation affected ToolArguments validation")
	}

	if allocs := testing.AllocsPerRun(100, func() {
		if err := args.Validate(); err != nil {
			t.Fatalf("Validate() error = %v", err)
		}
		if err := cloned.Validate(); err != nil {
			t.Fatalf("cloned Validate() error = %v", err)
		}
	}); allocs != 0 {
		t.Fatalf("cached ToolArguments.Validate allocs = %v, want 0", allocs)
	}

	for _, tc := range []struct {
		name string
		args ToolArguments
	}{
		{"zero_value", ToolArguments{}},
		{"unconstructed_valid_json", ToolArguments{value: []byte(`{"a":1}`)}},
		{"valid_flag_with_empty_bytes", ToolArguments{valid: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.args.Validate(); err == nil {
				t.Fatal("expected unconstructed ToolArguments.Validate() to fail")
			}
			if digest, ok := tc.args.CanonicalDigest(); ok || digest != [sha256.Size]byte{} {
				t.Fatalf("CanonicalDigest() = (%x, %v), want zero/false", digest, ok)
			}
		})
	}
}

func TestToolArgumentsCanonicalDigestDistinguishesEmptyArrayFromNull(t *testing.T) {
	emptyArrayDecoded, _, err := decodeStrictJSON([]byte(`[]`))
	if err != nil {
		t.Fatalf("decodeStrictJSON([]): %v", err)
	}
	slice, ok := emptyArrayDecoded.([]any)
	if !ok || slice == nil || len(slice) != 0 {
		t.Fatalf("decodeStrictJSON([]) = %#v, want non-nil empty slice", emptyArrayDecoded)
	}

	for _, tc := range []struct {
		name      string
		withArray string
		withNull  string
	}{
		{
			name:      "top_level_field",
			withArray: `{"items":[]}`,
			withNull:  `{"items":null}`,
		},
		{
			name:      "nested_field",
			withArray: `{"filter":{"tags":[],"active":true}}`,
			withNull:  `{"filter":{"tags":null,"active":true}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			arrArgs, err := NewToolArguments([]byte(tc.withArray))
			if err != nil {
				t.Fatalf("NewToolArguments(%s): %v", tc.withArray, err)
			}
			nullArgs, err := NewToolArguments([]byte(tc.withNull))
			if err != nil {
				t.Fatalf("NewToolArguments(%s): %v", tc.withNull, err)
			}
			arrDigest, arrOK := arrArgs.CanonicalDigest()
			nullDigest, nullOK := nullArgs.CanonicalDigest()
			if !arrOK || !nullOK {
				t.Fatalf("CanonicalDigest ok = (%v, %v), want (true, true)", arrOK, nullOK)
			}
			if arrDigest == [sha256.Size]byte{} || nullDigest == [sha256.Size]byte{} {
				t.Fatal("expected non-zero canonical digests")
			}
			if arrDigest == nullDigest {
				t.Fatalf("empty array and null produced identical digest %x", arrDigest)
			}
		})
	}
}

func TestDecodeStrictJSONEnforcesDepthTokenAndKeyCaps(t *testing.T) {
	t.Run("depth_boundary", func(t *testing.T) {
		atLimit := `{"a":` + strings.Repeat("[", maxStrictJSONDepth-1) + `0` + strings.Repeat("]", maxStrictJSONDepth-1) + `}`
		if _, err := NewToolArguments([]byte(atLimit)); err != nil {
			t.Fatalf("depth %d rejected: %v", maxStrictJSONDepth, err)
		}
		overLimit := `{"a":` + strings.Repeat("[", maxStrictJSONDepth) + `0` + strings.Repeat("]", maxStrictJSONDepth) + `}`
		if _, err := NewToolArguments([]byte(overLimit)); err == nil || err.Error() != "invalid_request" {
			t.Fatalf("depth %d = %v, want invalid_request", maxStrictJSONDepth+1, err)
		}
	})

	t.Run("token_boundary", func(t *testing.T) {
		buildArrayArgs := func(elements int) []byte {
			var b strings.Builder
			b.Grow(elements*2 + 12)
			b.WriteString(`{"a":[`)
			for i := 0; i < elements; i++ {
				if i > 0 {
					b.WriteByte(',')
				}
				b.WriteByte('0')
			}
			b.WriteString(`]}`)
			return []byte(b.String())
		}
		// Root '{' + array '[' + elements scalars = maxStrictJSONTokens.
		atLimit := buildArrayArgs(maxStrictJSONTokens - 2)
		if _, err := NewToolArguments(atLimit); err != nil {
			t.Fatalf("exact token limit rejected: %v", err)
		}
		overLimit := buildArrayArgs(maxStrictJSONTokens - 1)
		if _, err := NewToolArguments(overLimit); err == nil || err.Error() != "invalid_request" {
			t.Fatalf("over token limit = %v, want invalid_request", err)
		}
	})

	t.Run("key_boundary", func(t *testing.T) {
		buildObjectArgs := func(keys int) []byte {
			var b strings.Builder
			b.Grow(keys*10 + 2)
			b.WriteByte('{')
			for i := 0; i < keys; i++ {
				if i > 0 {
					b.WriteByte(',')
				}
				b.WriteString(`"k`)
				b.WriteString(strconv.Itoa(i))
				b.WriteString(`":0`)
			}
			b.WriteByte('}')
			return []byte(b.String())
		}
		atLimit := buildObjectArgs(maxStrictJSONKeys)
		if _, err := NewToolArguments(atLimit); err != nil {
			t.Fatalf("exact key limit rejected: %v", err)
		}
		overLimit := buildObjectArgs(maxStrictJSONKeys + 1)
		if _, err := NewToolArguments(overLimit); err == nil || err.Error() != "invalid_request" {
			t.Fatalf("over key limit = %v, want invalid_request", err)
		}
	})
}

func TestExecutionEventSourceAccountIsToolCallOnly(t *testing.T) {
	accountID, _ := accounts.ParseAccountID("source-account")
	name, _ := ParseToolName("lookup")
	arguments, _ := NewToolArguments([]byte(`{"city":"Istanbul"}`))
	call, _ := NewToolCall("source-call", name, arguments)
	tool, _ := NewExecutionToolCallEvent(call)

	sourced, err := WithExecutionEventSourceAccount(tool, accountID)
	if err != nil || sourced.Validate() != nil {
		t.Fatal(err)
	}
	if got, present := sourced.SourceAccount(); !present || got != accountID {
		t.Fatal("tool-call source account was not exposed exactly")
	}
	if _, present := tool.SourceAccount(); present {
		t.Fatal("source decoration mutated the input event")
	}
	content, _ := NewExecutionContentEvent("text")
	if _, err := WithExecutionEventSourceAccount(content, accountID); err == nil {
		t.Fatal("non-tool event accepted source account")
	}
	other, _ := accounts.ParseAccountID("other-account")
	if _, err := WithExecutionEventSourceAccount(sourced, other); err == nil {
		t.Fatal("sourced tool event accepted a conflicting origin")
	}
}

func TestToolSchemaAppliesFrozenRepresentableSubset(t *testing.T) {
	// These schemas are structurally valid under the bounded representable subset rules.
	for name, value := range map[string]string{
		"fractional exclusiveMinimum with default": `{"type":"object","properties":{"x":{"type":"number","default":2,"exclusiveMinimum":0.5}}}`,
		"missing type":                             `{"properties":{}}`,
		"invalid type literal":                     `{"type":"object","properties":{"x":{"type":"null"}}}`,
		"empty nested description":                 `{"type":"object","properties":{"x":{"type":"string","description":""}}}`,
		"empty property name":                      `{"type":"object","properties":{"":{"type":"string"}}}`,
		"property schema wrong type":               `{"type":"object","properties":{"x":true}}`,
		"required empty item":                      `{"type":"object","properties":{"x":{"type":"string"}},"required":[""]}`,
		"required absent property":                 `{"type":"object","properties":{},"required":["missing"]}`,
		"array missing items":                      `{"type":"object","properties":{"x":{"type":"array"}}}`,
		"array items wrong type":                   `{"type":"object","properties":{"x":{"type":"array","items":true}}}`,
		"integer enum fractional":                  `{"type":"object","properties":{"x":{"type":"integer","enum":[1.5]}}}`,
		"string default wrong type":                `{"type":"object","properties":{"x":{"type":"string","default":1}}}`,
		"string default outside enum":              `{"type":"object","properties":{"x":{"type":"string","enum":["a"],"default":"b"}}}`,
		"integer bound fractional":                 `{"type":"object","properties":{"x":{"type":"integer","minimum":1.5}}}`,
		"integer inverted bounds":                  `{"type":"object","properties":{"x":{"type":"integer","minimum":2,"maximum":1}}}`,
		"integer default below bound":              `{"type":"object","properties":{"x":{"type":"integer","default":0,"minimum":1}}}`,
		"number default below exclusiveMinimum":    `{"type":"object","properties":{"x":{"type":"number","default":0,"exclusiveMinimum":0}}}`,
		"number default below exclusiveMinimum 2":  `{"type":"object","properties":{"x":{"type":"number","default":-1,"exclusiveMinimum":0}}}`,
		"min items greater than max items":         `{"type":"object","properties":{"x":{"type":"array","items":{"type":"string"},"minItems":2,"maxItems":1}}}`,
		"root description":                         `{"type":"object","properties":{},"description":"root"}`,
		"additional properties":                    `{"type":"object","properties":{},"additionalProperties":false}`,
		"empty required":                           `{"type":"object","properties":{},"required":[]}`,
		"unknown root keyword":                     `{"type":"object","properties":{},"title":"unsupported"}`,
		"unknown nested keyword":                   `{"type":"object","properties":{"x":{"type":"string","format":"date"}}}`,
		"unsupported union":                        `{"type":"object","properties":{"x":{"type":"string","oneOf":[{"type":"string"}]}}}`,
		"boolean enum":                             `{"type":"object","properties":{"x":{"type":"boolean","enum":[true,false]}}}`,
		"fractional number default":                `{"type":"object","properties":{"x":{"type":"number","default":1.5}}}`,
		"array outside max items":                  `{"type":"object","properties":{"x":{"type":"string","maxItems":1}}}`,
		"object outside properties":                `{"type":"object","properties":{"x":{"type":"string","properties":{}}}}`,
		"number bound minimum":                     `{"type":"object","properties":{"x":{"type":"number","minimum":0}}}`,
		"number bound maximum":                     `{"type":"object","properties":{"x":{"type":"number","maximum":10}}}`,
		"number bound fractional exclusiveMinimum": `{"type":"object","properties":{"x":{"type":"number","exclusiveMinimum":0.5}}}`,
		"integer exclusiveMinimum":                 `{"type":"object","properties":{"x":{"type":"integer","exclusiveMinimum":0}}}`,
		"string exclusiveMinimum":                  `{"type":"object","properties":{"x":{"type":"string","exclusiveMinimum":0}}}`,
		"boolean exclusiveMinimum":                 `{"type":"object","properties":{"x":{"type":"boolean","exclusiveMinimum":0}}}`,
		"array exclusiveMinimum":                   `{"type":"object","properties":{"x":{"type":"array","items":{"type":"string"},"exclusiveMinimum":0}}}`,
		"object exclusiveMinimum":                  `{"type":"object","properties":{"x":{"type":"object","properties":{},"exclusiveMinimum":0}}}`,
		"fractional default with exclusiveMinimum": `{"type":"object","properties":{"x":{"type":"number","default":1.5,"exclusiveMinimum":0}}}`,
	} {
		t.Run("structurally_valid/"+name, func(t *testing.T) { assertStructuralToolSchemaAccepted(t, value) })
	}

	valid := []byte(`{
		"type":"object",
		"properties":{
			"city":{"type":"string","description":"city","enum":["Istanbul","Ankara"],"default":"Istanbul"},
			"days":{"type":"integer","enum":[1,2,3],"default":2,"minimum":1,"maximum":3},
			"ratio":{"type":"number","default":1},
			"enabled":{"type":"boolean","default":true},
			"options":{"type":"array","items":{"type":"object","properties":{"code":{"type":"string"}},"required":["code"]},"maxItems":0}
		},
		"required":["city","days"]
	}`)
	schema, err := NewToolSchema(valid)
	if err != nil || schema.Validate() != nil {
		t.Fatalf("supported schema rejected: %v", err)
	}
	before := schema.JSON()
	valid[2] = 'X'
	returned := schema.JSON()
	returned[0] = '['
	if !bytes.Equal(before, schema.JSON()) {
		t.Fatal("tool schema was not immutable")
	}
	if releasedEmptyObject, err := NewToolSchema([]byte(`{"type":"object"}`)); err != nil ||
		releasedEmptyObject.Validate() != nil {
		t.Fatalf("released internal empty-object schema was narrowed: %v", err)
	}

	if acceptedMinItems, err := NewToolSchema([]byte(`{"type":"object","properties":{"x":{"type":"array","items":{"type":"string"},"minItems":1}}}`)); err != nil ||
		acceptedMinItems.Validate() != nil {
		t.Fatalf("accepted min items schema was rejected: %v", err)
	}

	if acceptedExclusiveMin, err := NewToolSchema([]byte(`{"type":"object","properties":{"x":{"type":"number","exclusiveMinimum":0}}}`)); err != nil ||
		acceptedExclusiveMin.Validate() != nil {
		t.Fatalf("accepted exclusiveMinimum schema was rejected: %v", err)
	}

	if acceptedExclusiveMinWithDefault, err := NewToolSchema([]byte(`{"type":"object","properties":{"x":{"type":"number","exclusiveMinimum":0,"default":1}}}`)); err != nil ||
		acceptedExclusiveMinWithDefault.Validate() != nil {
		t.Fatalf("accepted exclusiveMinimum with default schema was rejected: %v", err)
	}

	for name, value := range map[string]string{
		"non-object root":                 `[]`,
		"non-object root type":            `{"type":"string","properties":{}}`,
		"properties wrong type":           `{"type":"object","properties":[]}`,
		"required wrong type":             `{"type":"object","properties":{},"required":true}`,
		"required duplicate":              `{"type":"object","properties":{"x":{"type":"string"}},"required":["x","x"]}`,
		"string enum wrong type":          `{"type":"object","properties":{"x":{"type":"string","enum":"x"}}}`,
		"string enum empty":               `{"type":"object","properties":{"x":{"type":"string","enum":[]}}}`,
		"string enum duplicate":           `{"type":"object","properties":{"x":{"type":"string","enum":["a","a"]}}}`,
		"number exclusiveMinimum string":  `{"type":"object","properties":{"x":{"type":"number","exclusiveMinimum":"0"}}}`,
		"number exclusiveMinimum bool":    `{"type":"object","properties":{"x":{"type":"number","exclusiveMinimum":true}}}`,
		"number exclusiveMinimum array":   `{"type":"object","properties":{"x":{"type":"number","exclusiveMinimum":[]}}}`,
		"number exclusiveMinimum object":  `{"type":"object","properties":{"x":{"type":"number","exclusiveMinimum":{}}}}`,
		"number exclusiveMinimum null":    `{"type":"object","properties":{"x":{"type":"number","exclusiveMinimum":null}}}`,
		"integer exclusiveMinimum string": `{"type":"object","properties":{"x":{"type":"integer","exclusiveMinimum":"0"}}}`,
		"integer exclusiveMinimum bool":   `{"type":"object","properties":{"x":{"type":"integer","exclusiveMinimum":true}}}`,
		"integer exclusiveMinimum array":  `{"type":"object","properties":{"x":{"type":"integer","exclusiveMinimum":[]}}}`,
		"integer exclusiveMinimum object": `{"type":"object","properties":{"x":{"type":"integer","exclusiveMinimum":{}}}}`,
		"integer exclusiveMinimum null":   `{"type":"object","properties":{"x":{"type":"integer","exclusiveMinimum":null}}}`,
		"string exclusiveMinimum string":  `{"type":"object","properties":{"x":{"type":"string","exclusiveMinimum":"0"}}}`,
		"string exclusiveMinimum bool":    `{"type":"object","properties":{"x":{"type":"string","exclusiveMinimum":true}}}`,
		"boolean exclusiveMinimum array":  `{"type":"object","properties":{"x":{"type":"boolean","exclusiveMinimum":[]}}}`,
		"array exclusiveMinimum object":   `{"type":"object","properties":{"x":{"type":"array","items":{"type":"string"},"exclusiveMinimum":{}}}}`,
		"object exclusiveMinimum null":    `{"type":"object","properties":{"x":{"type":"object","properties":{},"exclusiveMinimum":null}}}`,
		"min items negative":              `{"type":"object","properties":{"x":{"type":"array","items":{"type":"string"},"minItems":-1}}}`,
		"max items negative":              `{"type":"object","properties":{"x":{"type":"array","items":{"type":"string"},"maxItems":-1}}}`,
		"duplicate keyword":               `{"type":"object","properties":{},"type":"object"}`,
	} {
		t.Run(name, func(t *testing.T) {
			if candidate, err := NewToolSchema([]byte(value)); err == nil || candidate.value != nil ||
				err.Error() != "invalid_request" || IsUnsupportedToolSchema(err) {
				t.Fatalf("invalid schema classification = (%v, %q)", err, value)
			}
		})
	}

	for name, value := range map[string]string{
		"unsupported ref": `{"type":"object","properties":{"x":{"type":"string","$ref":"#/$defs/x"}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			candidate, err := NewToolSchema([]byte(value))
			if err == nil || candidate.value != nil || err.Error() != "unsupported_tool_schema" ||
				!IsUnsupportedToolSchema(err) {
				t.Fatalf("unsupported schema classification = (%v, %q)", err, value)
			}
		})
	}
}

func TestGenerationParametersUseAllowlistedExactRanges(t *testing.T) {
	temperature := 2.0
	topP := 0.0
	maximum := uint64(128)
	parameters, err := NewGenerationParameters(GenerationParametersInput{
		Temperature: &temperature, TopP: &topP, MaxOutputTokens: &maximum,
	})
	if err != nil || parameters.Validate() != nil {
		t.Fatalf("boundary generation parameters rejected: %v", err)
	}
	temperature = 0
	topP = 1
	maximum = 1
	if got, present := parameters.Temperature(); !present || got != 2 {
		t.Fatal("generation parameters retained caller pointers")
	}

	for name, input := range map[string]GenerationParametersInput{
		"negative temperature": {Temperature: float64Pointer(-math.SmallestNonzeroFloat64)},
		"high temperature":     {Temperature: float64Pointer(2.000001)},
		"nan temperature":      {Temperature: float64Pointer(math.NaN())},
		"infinite temperature": {Temperature: float64Pointer(math.Inf(1))},
		"negative top p":       {TopP: float64Pointer(-math.SmallestNonzeroFloat64)},
		"high top p":           {TopP: float64Pointer(1.000001)},
		"zero max output":      {MaxOutputTokens: uint64Pointer(0)},
	} {
		t.Run(name, func(t *testing.T) {
			if got, err := NewGenerationParameters(input); err == nil || got != (GenerationParameters{}) ||
				err.Error() != "invalid_request" {
				t.Fatalf("out-of-range generation parameter accepted: %#v", input)
			}
		})
	}

	forged := GenerationParameters{temperature: 1, temperaturePresent: false}
	if forged.Validate() == nil {
		t.Fatal("non-allowlisted hidden generation value passed validation")
	}
}

func TestExecutionRequestIsNormalizedOrderedAndImmutable(t *testing.T) {
	request := executionRequestFixture(t, false, nil)
	if request.Validate() != nil || request.Stream() {
		t.Fatal("valid normalized request rejected")
	}
	variant := request.Model().Variant()
	if request.Model().ProviderID().String() != "provider-a" || variant.HostModelID().String() != "host-model" ||
		variant.ProviderModelID().String() != "provider-model" ||
		variant.UpstreamExecutionModelID().String() != "upstream-model" || variant.FamilyID().String() != "family" {
		t.Fatal("exact serving model identity was not preserved")
	}
	messages := request.Messages()
	if len(messages) != 2 || messages[0].Role() != ExecutionRoleUser || messages[1].Role() != ExecutionRoleAssistant {
		t.Fatal("message order changed")
	}
	messages[0] = ExecutionMessage{}
	if request.Messages()[0].Validate() != nil {
		t.Fatal("message accessor exposed request storage")
	}
	tools := request.Tools()
	if len(tools) != 1 || tools[0].Name().String() != "weather" {
		t.Fatal("tool declaration was not preserved")
	}
	tools[0] = ToolDeclaration{}
	if request.Tools()[0].Validate() != nil {
		t.Fatal("tool accessor exposed request storage")
	}

	tooLarge := uint64(257)
	parameters, err := NewGenerationParameters(GenerationParametersInput{MaxOutputTokens: &tooLarge})
	if err != nil {
		t.Fatal(err)
	}
	input := ExecutionRequestInput{
		Model: request.Model(), Messages: request.Messages(), Generation: parameters,
	}
	got, err := NewExecutionRequest(input)
	if err != nil || got.Validate() != nil {
		t.Fatalf("normalized maximum above advertised model fact was rejected: %v", err)
	}
	if maximum, present := got.Generation().MaxOutputTokens(); !present || maximum != tooLarge {
		t.Fatalf("maximum output tokens = (%d, %v), want (%d, true)", maximum, present, tooLarge)
	}

	absentLimitIdentity := executionModelIdentityFixture(t, false)
	one := uint64(1)
	parameters, _ = NewGenerationParameters(GenerationParametersInput{MaxOutputTokens: &one})
	input.Model = absentLimitIdentity
	input.Generation = parameters
	got, err = NewExecutionRequest(input)
	if err != nil || got.Validate() != nil {
		t.Fatalf("normalized maximum with absent model limit was rejected: %v", err)
	}
	if maximum, present := got.Generation().MaxOutputTokens(); !present || maximum != one {
		t.Fatalf("maximum output tokens = (%d, %v), want (%d, true)", maximum, present, one)
	}
}

func TestExecutionMessageRoleAndContentConsistencyFailsClosed(t *testing.T) {
	text, _ := NewTextExecutionContent("hello")
	name, _ := ParseToolName("weather")
	arguments, _ := NewToolArguments([]byte(`{"city":"Istanbul"}`))
	call, _ := NewToolCall("call-1", name, arguments)
	callContent, _ := NewToolCallExecutionContent(call)
	result, _ := NewToolResult("call-1", name, `sunny`)
	resultContent, _ := NewToolResultExecutionContent(result)

	valid := []struct {
		role    ExecutionMessageRole
		content []ExecutionContent
	}{
		{ExecutionRoleSystem, []ExecutionContent{text}},
		{ExecutionRoleUser, []ExecutionContent{text}},
		{ExecutionRoleAssistant, []ExecutionContent{text, callContent}},
		{ExecutionRoleTool, []ExecutionContent{resultContent}},
	}
	for _, test := range valid {
		if _, err := NewExecutionMessage(test.role, test.content); err != nil {
			t.Fatalf("valid role/content combination rejected: %s", test.role)
		}
	}
	invalid := []struct {
		role    ExecutionMessageRole
		content []ExecutionContent
	}{
		{ExecutionRoleUser, []ExecutionContent{callContent}},
		{ExecutionRoleAssistant, []ExecutionContent{resultContent}},
		{ExecutionRoleTool, []ExecutionContent{text}},
		{ExecutionMessageRole("unknown"), []ExecutionContent{text}},
		{ExecutionRoleUser, nil},
	}
	for _, test := range invalid {
		if _, err := NewExecutionMessage(test.role, test.content); err == nil || err.Error() != "invalid_request" {
			t.Fatalf("invalid role/content combination accepted: %s", test.role)
		}
	}
}

func TestExecutionEventsAndFailureFactsAreClosedUnions(t *testing.T) {
	content, err := NewExecutionContentEvent("hello")
	if err != nil || content.Validate() != nil {
		t.Fatal("valid content event rejected")
	}
	usage := NewExecutionUsageEvent(NewExecutionUsage(10, 3))
	finish, err := NewExecutionFinishEvent(ExecutionFinishStop)
	contentFilter, contentFilterErr := NewExecutionFinishEvent(ExecutionFinishContentFilter)
	if err != nil || contentFilterErr != nil || usage.Validate() != nil ||
		finish.Validate() != nil || contentFilter.Validate() != nil {
		t.Fatal("valid usage or finish event rejected")
	}
	for _, invalid := range []ExecutionEvent{
		{},
		{kind: ExecutionEventContent},
		{kind: ExecutionEventContent, text: "x", finish: ExecutionFinishStop},
		{kind: ExecutionEventFinish, finish: "provider-private"},
	} {
		if invalid.Validate() == nil {
			t.Fatalf("invalid event union accepted: %#v", invalid)
		}
	}

	facts := []ExecutionFailureFact{
		ExecutionFailureUpstreamRefused,
		ExecutionFailureRateLimited,
		ExecutionFailureDefinitiveAuthRejection,
		ExecutionFailureDefinitivePreExecutionUnavailable,
		ExecutionFailurePermissionDenied,
		ExecutionFailureInvalidRequest,
		ExecutionFailureUnsupportedModel,
		ExecutionFailureAmbiguousTransport,
		ExecutionFailureResponseStarted,
		ExecutionFailureCancellation,
	}
	for _, fact := range facts {
		failure, err := NewExecutionFailure(fact)
		if err != nil || failure.Validate() != nil {
			t.Fatalf("allowlisted failure %q rejected", fact)
		}
	}
	if failure, err := NewExecutionFailure("retryable"); err == nil || failure != (ExecutionFailure{}) {
		t.Fatal("unknown generic retry fact accepted")
	}

	reset := time.Date(2026, 7, 26, 12, 0, 0, 0, time.UTC)
	rateLimited, err := NewRateLimitedExecutionFailure(&reset)
	if err != nil || rateLimited.Validate() != nil {
		t.Fatal("valid bounded rate-limit metadata rejected")
	}
	if got, ok := rateLimited.Reset(); !ok || !got.Equal(reset) {
		t.Fatal("rate-limit reset metadata lost")
	}
	localReset := reset.In(time.FixedZone("not-utc", 60))
	if _, err := NewRateLimitedExecutionFailure(&localReset); err == nil {
		t.Fatal("non-exact reset timestamp was normalized")
	}
}

func executionRequestFixture(t *testing.T, stream bool, exactAccount *accounts.AccountID) ExecutionRequest {
	t.Helper()
	identity := executionModelIdentityFixture(t, true)
	name, err := ParseToolName("weather")
	if err != nil {
		t.Fatal(err)
	}
	schema, err := NewToolSchema([]byte(`{
		"type":"object",
		"properties":{"city":{"type":"string"}},
		"required":["city"]
	}`))
	if err != nil {
		t.Fatal(err)
	}
	declaration, err := NewToolDeclaration(name, "Get weather", schema)
	if err != nil {
		t.Fatal(err)
	}
	userText, _ := NewTextExecutionContent("weather in Istanbul")
	user, _ := NewExecutionMessage(ExecutionRoleUser, []ExecutionContent{userText})
	assistantText, _ := NewTextExecutionContent("Checking.")
	arguments, _ := NewToolArguments([]byte(`{"city":"Istanbul"}`))
	call, _ := NewToolCall("call-1", name, arguments)
	callContent, _ := NewToolCallExecutionContent(call)
	assistant, _ := NewExecutionMessage(ExecutionRoleAssistant, []ExecutionContent{assistantText, callContent})
	temperature := 1.0
	topP := 0.95
	maximum := uint64(128)
	generation, err := NewGenerationParameters(GenerationParametersInput{
		Temperature: &temperature, TopP: &topP, MaxOutputTokens: &maximum,
	})
	if err != nil {
		t.Fatal(err)
	}
	request, err := NewExecutionRequest(ExecutionRequestInput{
		Model: identity, Messages: []ExecutionMessage{user, assistant}, Tools: []ToolDeclaration{declaration},
		Generation: generation, Stream: stream, ExactAccount: exactAccount,
	})
	if err != nil {
		t.Fatal(err)
	}
	return request
}

func executionModelIdentityFixture(t *testing.T, outputLimitKnown bool) ExecutionModelIdentity {
	t.Helper()
	host, _ := models.ParseHostModelID("host-model")
	provider, _ := models.ParseProviderModelID("provider-model")
	upstream, _ := models.ParseUpstreamExecutionModelID("upstream-model")
	family, _ := models.ParseFamilyID("family")
	display, _ := models.ParseDisplayName("Model")
	contextLimit, _ := models.NewTokenLimit(1_024)
	outputLimit := models.AbsentTokenLimit()
	if outputLimitKnown {
		outputLimit, _ = models.NewTokenLimit(256)
	}
	variant, err := models.NewServingVariant(models.ServingVariantInput{
		HostModelID:              host,
		ProviderModelID:          provider,
		UpstreamExecutionModelID: upstream,
		FamilyID:                 family,
		DisplayName:              display,
		Capabilities:             []models.Capability{models.CapabilityText},
		ContextTokenLimit:        contextLimit,
		OutputTokenLimit:         outputLimit,
		Freshness:                models.FreshnessFresh,
	})
	if err != nil {
		t.Fatal(err)
	}
	providerID, _ := accounts.ParseProviderID("provider-a")
	identity, err := NewExecutionModelIdentity(providerID, variant)
	if err != nil {
		t.Fatal(err)
	}
	return identity
}

func float64Pointer(value float64) *float64 { return &value }
func uint64Pointer(value uint64) *uint64    { return &value }

func TestToolSchemaBoundedAnyOfAcceptanceAndRejection(t *testing.T) {
	// These schemas are structurally valid under the bounded representable subset rules.
	for name, value := range map[string]string{
		"type and anyOf together": `{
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
		}`,
		"non-anyOf string description with oneOf without type": `{
			"type": "object",
			"properties": {
				"x": {
					"description": "valid string",
					"oneOf": [{"type": "string"}]
				}
			}
		}`,
		"anyOf with properties keyword": `{
			"type": "object",
			"properties": {
				"notify": {
					"properties": {},
					"anyOf": [
						{"type": "boolean"},
						{"type": "array", "items": {"type": "string"}}
					]
				}
			}
		}`,
		"empty description on anyOf": `{
			"type": "object",
			"properties": {
				"notify": {
					"description": "",
					"anyOf": [
						{"type": "boolean"},
						{"type": "array", "items": {"type": "string"}}
					]
				}
			}
		}`,
		"duplicate boolean variants": `{
			"type": "object",
			"properties": {
				"notify": {
					"anyOf": [
						{"type": "boolean"},
						{"type": "boolean"}
					]
				}
			}
		}`,
		"duplicate array variants": `{
			"type": "object",
			"properties": {
				"notify": {
					"anyOf": [
						{"type": "array", "items": {"type": "string"}},
						{"type": "array", "items": {"type": "string"}}
					]
				}
			}
		}`,
		"nested anyOf in variant": `{
			"type": "object",
			"properties": {
				"notify": {
					"anyOf": [
						{"type": "boolean"},
						{"anyOf": [{"type": "string"}]}
					]
				}
			}
		}`,
		"array variant missing items": `{
			"type": "object",
			"properties": {
				"notify": {
					"anyOf": [
						{"type": "boolean"},
						{"type": "array"}
					]
				}
			}
		}`,
		"nested combinator in array items": `{
			"type": "object",
			"properties": {
				"notify": {
					"anyOf": [
						{"type": "boolean"},
						{"type": "array", "items": {"anyOf": [{"type": "string"}]}}
					]
				}
			}
		}`,
		"boolean variant with malformed default": `{
			"type": "object",
			"properties": {
				"notify": {
					"anyOf": [
						{"type": "boolean", "default": "not_a_bool"},
						{"type": "array", "items": {"type": "string"}}
					]
				}
			}
		}`,
		"boolean variant with default true": `{
			"type": "object",
			"properties": {
				"x": {
					"anyOf": [
						{"type": "boolean", "default": true},
						{"type": "array", "items": {"type": "string"}}
					]
				}
			}
		}`,
		"boolean variant with extraneous valid keyword": `{
			"type": "object",
			"properties": {
				"notify": {
					"anyOf": [
						{"type": "boolean", "minItems": 1},
						{"type": "array", "items": {"type": "string"}}
					]
				}
			}
		}`,
		"non-anyOf bare oneOf without type": `{
			"type": "object",
			"properties": {
				"x": {
					"oneOf": [{"type": "string"}]
				}
			}
		}`,
		"single variant anyOf": `{
			"type": "object",
			"properties": {
				"notify": {
					"anyOf": [
						{"type": "boolean"}
					]
				}
			}
		}`,
		"three variants": `{
			"type": "object",
			"properties": {
				"notify": {
					"anyOf": [
						{"type": "boolean"},
						{"type": "array", "items": {"type": "string"}},
						{"type": "string"}
					]
				}
			}
		}`,
		"unsupported variant types string and number": `{
			"type": "object",
			"properties": {
				"notify": {
					"anyOf": [
						{"type": "string"},
						{"type": "number"}
					]
				}
			}
		}`,
		"array variant with non-string items": `{
			"type": "object",
			"properties": {
				"notify": {
					"anyOf": [
						{"type": "boolean"},
						{"type": "array", "items": {"type": "integer"}}
					]
				}
			}
		}`,
		"root level anyOf": `{
			"anyOf": [
				{"type": "boolean"},
				{"type": "array", "items": {"type": "string"}}
			]
		}`,
		"array items level anyOf": `{
			"type": "object",
			"properties": {
				"tags": {
					"type": "array",
					"items": {
						"anyOf": [
							{"type": "boolean"},
							{"type": "array", "items": {"type": "string"}}
						]
					}
				}
			}
		}`,
		"anyOf with unsupported sibling keyword": `{
			"type": "object",
			"properties": {
				"notify": {
					"title": "notify",
					"anyOf": [
						{"type": "boolean"},
						{"type": "array", "items": {"type": "string"}}
					]
				}
			}
		}`,
	} {
		t.Run("structurally_valid/"+name, func(t *testing.T) { assertStructuralToolSchemaAccepted(t, value) })
	}

	t.Parallel()

	// 1. Accepted bounded anyOf shapes (order-independent set equivalence)
	for name, schemaJSON := range map[string]string{
		"boolean then array": `{
			"type": "object",
			"properties": {
				"notify": {
					"description": "Send notification",
					"anyOf": [
						{"type": "boolean"},
						{"type": "array", "items": {"type": "string"}}
					]
				}
			}
		}`,
		"array then boolean": `{
			"type": "object",
			"properties": {
				"notify": {
					"description": "Send notification",
					"anyOf": [
						{"type": "array", "items": {"type": "string"}},
						{"type": "boolean"}
					]
				}
			}
		}`,
		"without property description": `{
			"type": "object",
			"properties": {
				"notify": {
					"anyOf": [
						{"type": "boolean"},
						{"type": "array", "items": {"type": "string"}}
					]
				}
			}
		}`,
		"with variant descriptions": `{
			"type": "object",
			"properties": {
				"notify": {
					"description": "Send notification",
					"anyOf": [
						{"type": "boolean", "description": "Enable all notifications"},
						{"type": "array", "items": {"type": "string", "description": "Channel name"}, "description": "Specific channels"}
					]
				}
			}
		}`,
		"required property with anyOf": `{
			"type": "object",
			"properties": {
				"notify": {
					"anyOf": [
						{"type": "boolean"},
						{"type": "array", "items": {"type": "string"}}
					]
				},
				"command": {"type": "string"}
			},
			"required": ["notify", "command"]
		}`,
	} {
		t.Run("accepted/"+name, func(t *testing.T) {
			schema, err := NewToolSchema([]byte(schemaJSON))
			if err != nil {
				t.Fatalf("expected bounded anyOf schema to be accepted, got error: %v", err)
			}
			if schema.value == nil {
				t.Fatal("expected non-nil schema value")
			}
			if err := schema.Validate(); err != nil {
				t.Fatalf("schema.Validate() failed: %v", err)
			}
		})
	}

	// 2. Invalid shapes -> invalid_request (syntactically malformed / prohibited rules)
	for name, schemaJSON := range map[string]string{
		"anyOf not an array": `{
			"type": "object",
			"properties": {
				"notify": {"anyOf": "not_an_array"}
			}
		}`,
		"anyOf empty array": `{
			"type": "object",
			"properties": {
				"notify": {"anyOf": []}
			}
		}`,
		"array variant non-object items": `{
			"type": "object",
			"properties": {
				"notify": {
					"anyOf": [
						{"type": "boolean"},
						{"type": "array", "items": "string"}
					]
				}
			}
		}`,
		"boolean variant with malformed minItems": `{
			"type": "object",
			"properties": {
				"notify": {
					"anyOf": [
						{"type": "boolean", "minItems": -1},
						{"type": "array", "items": {"type": "string"}}
					]
				}
			}
		}`,
		"non-anyOf malformed description with oneOf": `{
			"type": "object",
			"properties": {
				"x": {
					"description": 7,
					"oneOf": [{"type": "string"}]
				}
			}
		}`,
	} {
		t.Run("invalid/"+name, func(t *testing.T) {
			_, err := NewToolSchema([]byte(schemaJSON))
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			if err.Error() != "invalid_request" || IsUnsupportedToolSchema(err) {
				t.Fatalf("expected invalid_request, got error: %v", err)
			}
		})
	}

	// 3. Unsupported shapes -> unsupported_tool_schema (valid JSON Schema, outside bounded rule)
}

func TestToolSchemaOpenClawMCPKeywordsAcceptanceAndRejection(t *testing.T) {
	// These schemas are structurally valid under the bounded representable subset rules.
	for name, value := range map[string]string{
		"anyOf container with dollarSchema": `{
			"type": "object",
			"properties": {
				"notify": {
					"$schema": "https://json-schema.org/draft/2020-12/schema",
					"anyOf": [
						{"type": "boolean"},
						{"type": "array", "items": {"type": "string"}}
					]
				}
			}
		}`,
		"minLength greater than maxLength": `{
			"type": "object",
			"properties": {"q": {"type": "string", "minLength": 10, "maxLength": 5}}
		}`,
		"default shorter than minLength": `{
			"type": "object",
			"properties": {"q": {"type": "string", "minLength": 5, "default": "abc"}}
		}`,
		"default longer than maxLength": `{
			"type": "object",
			"properties": {"q": {"type": "string", "maxLength": 3, "default": "hello"}}
		}`,
		"default unicode code points exceed maxLength": `{
			"type": "object",
			"properties": {"q": {"type": "string", "maxLength": 4, "default": "café!"}}
		}`,
		"format empty": `{
			"type": "object",
			"properties": {"q": {"type": "string", "format": ""}}
		}`,
		"anyOf container with minLength": `{
			"type": "object",
			"properties": {
				"notify": {
					"minLength": 5,
					"anyOf": [
						{"type": "boolean"},
						{"type": "array", "items": {"type": "string"}}
					]
				}
			}
		}`,
		"root dollarSchema unknown dialect": `{
			"$schema": "https://json-schema.org/draft/2026/schema",
			"type": "object",
			"properties": {"q": {"type": "string"}}
		}`,
		"nested dollarSchema valid dialect in property": `{
			"type": "object",
			"properties": {
				"q": {
					"$schema": "https://json-schema.org/draft/2020-12/schema",
					"type": "string"
				}
			}
		}`,
		"nested dollarSchema valid dialect in items": `{
			"type": "object",
			"properties": {
				"list": {
					"type": "array",
					"items": {
						"$schema": "https://json-schema.org/draft/2020-12/schema",
						"type": "string"
					}
				}
			}
		}`,
		"minLength exceeds maxInt32": `{
			"type": "object",
			"properties": {"q": {"type": "string", "minLength": 2147483648}}
		}`,
		"maxLength exceeds maxInt32": `{
			"type": "object",
			"properties": {"q": {"type": "string", "maxLength": 3000000000}}
		}`,
		"minLength on integer": `{
			"type": "object",
			"properties": {"q": {"type": "integer", "minLength": 1}}
		}`,
		"maxLength on boolean": `{
			"type": "object",
			"properties": {"q": {"type": "boolean", "maxLength": 1}}
		}`,
		"minLength at root object": `{
			"type": "object",
			"minLength": 1,
			"properties": {"q": {"type": "string"}}
		}`,
		"minLength on direct array items": `{
			"type": "object",
			"properties": {
				"items": {"type": "array", "items": {"type": "string", "minLength": 1}}
			}
		}`,
		"format on direct array items": `{
			"type": "object",
			"properties": {
				"items": {"type": "array", "items": {"type": "string", "format": "uri"}}
			}
		}`,
		"format on integer": `{
			"type": "object",
			"properties": {"q": {"type": "integer", "format": "uri"}}
		}`,
		"format unknown string": `{
			"type": "object",
			"properties": {"q": {"type": "string", "format": "custom-format"}}
		}`,
		"format regex": `{
			"type": "object",
			"properties": {"q": {"type": "string", "format": "regex"}}
		}`,
		"anyOf boolean variant with valid extraneous minLength": `{
			"type": "object",
			"properties": {
				"notify": {
					"anyOf": [
						{"type": "boolean", "minLength": 5},
						{"type": "array", "items": {"type": "string"}}
					]
				}
			}
		}`,
		"anyOf boolean variant with valid extraneous format": `{
			"type": "object",
			"properties": {
				"notify": {
					"anyOf": [
						{"type": "boolean", "format": "email"},
						{"type": "array", "items": {"type": "string"}}
					]
				}
			}
		}`,
	} {
		t.Run("structurally_valid/"+name, func(t *testing.T) { assertStructuralToolSchemaAccepted(t, value) })
	}

	// 1. Accepted schemas
	for name, schemaJSON := range map[string]string{
		"root dollarSchema draft-2020-12": `{
			"$schema": "https://json-schema.org/draft/2020-12/schema",
			"type": "object",
			"properties": {"q": {"type": "string"}},
			"required": ["q"]
		}`,
		"root dollarSchema draft-07": `{
			"$schema": "http://json-schema.org/draft-07/schema#",
			"type": "object",
			"properties": {"q": {"type": "string"}}
		}`,
		"root dollarSchema draft-2019-09": `{
			"$schema": "https://json-schema.org/draft/2019-09/schema",
			"type": "object",
			"properties": {"q": {"type": "string"}}
		}`,
		"minLength and maxLength within 0..2147483647": `{
			"type": "object",
			"properties": {
				"q": {"type": "string", "minLength": 1, "maxLength": 400}
			}
		}`,
		"minLength and maxLength boundary 0 and maxInt32": `{
			"type": "object",
			"properties": {
				"q": {"type": "string", "minLength": 0, "maxLength": 2147483647}
			}
		}`,
		"minLength equals maxLength": `{
			"type": "object",
			"properties": {
				"q": {"type": "string", "minLength": 5, "maxLength": 5}
			}
		}`,
		"format uri": `{
			"type": "object",
			"properties": {"u": {"type": "string", "format": "uri"}}
		}`,
		"format date-time": `{
			"type": "object",
			"properties": {"dt": {"type": "string", "format": "date-time"}}
		}`,
		"format email": `{
			"type": "object",
			"properties": {"em": {"type": "string", "format": "email"}}
		}`,
		"format uuid": `{
			"type": "object",
			"properties": {"id": {"type": "string", "format": "uuid"}}
		}`,
		"format ipv4": `{
			"type": "object",
			"properties": {"ip": {"type": "string", "format": "ipv4"}}
		}`,
		"format ipv6": `{
			"type": "object",
			"properties": {"ip": {"type": "string", "format": "ipv6"}}
		}`,
		"format hostname": `{
			"type": "object",
			"properties": {"h": {"type": "string", "format": "hostname"}}
		}`,
		"nested property in object": `{
			"type": "object",
			"properties": {
				"filter": {
					"type": "object",
					"properties": {
						"term": {"type": "string", "minLength": 1, "maxLength": 50, "format": "email"}
					}
				}
			}
		}`,
		"default with unicode code points matching length": `{
			"type": "object",
			"properties": {
				"greeting": {
					"type": "string",
					"minLength": 4,
					"maxLength": 4,
					"default": "café"
				}
			}
		}`,
		"combined root schema minLength maxLength and format": `{
			"$schema": "https://json-schema.org/draft/2020-12/schema",
			"type": "object",
			"properties": {
				"query": {"type": "string", "minLength": 1, "maxLength": 400},
				"url": {"type": "string", "format": "uri"}
			},
			"required": ["query"]
		}`,
	} {
		t.Run("accepted/"+name, func(t *testing.T) {
			schema, err := NewToolSchema([]byte(schemaJSON))
			if err != nil {
				t.Fatalf("expected schema to be accepted, got: %v", err)
			}
			if err := schema.Validate(); err != nil {
				t.Fatalf("schema.Validate() failed: %v", err)
			}
			// Verify normalized preservation
			var compact bytes.Buffer
			_ = json.Compact(&compact, []byte(schemaJSON))
			if !bytes.Equal(schema.JSON(), compact.Bytes()) {
				t.Fatalf("normalized JSON mismatch:\n got:  %s\n want: %s", string(schema.JSON()), compact.String())
			}
		})
	}

	// 2. Invalid schemas -> invalid_request
	for name, schemaJSON := range map[string]string{
		"root dollarSchema empty": `{
			"$schema": "",
			"type": "object"
		}`,
		"root dollarSchema non-string": `{
			"$schema": 123,
			"type": "object"
		}`,
		"root dollarSchema boolean": `{
			"$schema": true,
			"type": "object"
		}`,
		"nested dollarSchema empty": `{
			"type": "object",
			"properties": {"q": {"type": "string", "$schema": ""}}
		}`,
		"nested dollarSchema non-string": `{
			"type": "object",
			"properties": {"q": {"type": "string", "$schema": 123}}
		}`,
		"minLength negative": `{
			"type": "object",
			"properties": {"q": {"type": "string", "minLength": -1}}
		}`,
		"maxLength negative": `{
			"type": "object",
			"properties": {"q": {"type": "string", "maxLength": -1}}
		}`,
		"minLength fractional": `{
			"type": "object",
			"properties": {"q": {"type": "string", "minLength": 1.5}}
		}`,
		"maxLength fractional": `{
			"type": "object",
			"properties": {"q": {"type": "string", "maxLength": 1.5}}
		}`,
		"minLength non-number string": `{
			"type": "object",
			"properties": {"q": {"type": "string", "minLength": "1"}}
		}`,
		"maxLength non-number boolean": `{
			"type": "object",
			"properties": {"q": {"type": "string", "maxLength": true}}
		}`,
		"format non-string number": `{
			"type": "object",
			"properties": {"q": {"type": "string", "format": 123}}
		}`,
		"format non-string on integer": `{
			"type": "object",
			"properties": {"q": {"type": "integer", "format": 123}}
		}`,
		"minLength negative on integer": `{
			"type": "object",
			"properties": {"q": {"type": "integer", "minLength": -1}}
		}`,
		"minLength negative on direct array items": `{
			"type": "object",
			"properties": {
				"items": {"type": "array", "items": {"type": "string", "minLength": -1}}
			}
		}`,
		"anyOf boolean variant with negative minLength": `{
			"type": "object",
			"properties": {
				"notify": {
					"anyOf": [
						{"type": "boolean", "minLength": -1},
						{"type": "array", "items": {"type": "string"}}
					]
				}
			}
		}`,
		"anyOf boolean variant with non-string format": `{
			"type": "object",
			"properties": {
				"notify": {
					"anyOf": [
						{"type": "boolean", "format": 123},
						{"type": "array", "items": {"type": "string"}}
					]
				}
			}
		}`,
	} {
		t.Run("invalid/"+name, func(t *testing.T) {
			_, err := NewToolSchema([]byte(schemaJSON))
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			if err.Error() != "invalid_request" || IsUnsupportedToolSchema(err) {
				t.Fatalf("expected invalid_request, got: %v", err)
			}
		})
	}

	// 3. Unsupported schemas -> unsupported_tool_schema
	for name, schemaJSON := range map[string]string{
		"root object with ref": `{
			"$schema": "https://json-schema.org/draft/2020-12/schema",
			"type": "object",
			"properties": {"q": {"type": "string"}},
			"required": ["q"],
			"$ref": "#/definitions/Foo"
		}`,
	} {
		t.Run("unsupported/"+name, func(t *testing.T) {
			_, err := NewToolSchema([]byte(schemaJSON))
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			if !IsUnsupportedToolSchema(err) {
				t.Fatalf("expected unsupported_tool_schema, got: %v", err)
			}
		})
	}
}

func assertStructuralToolSchemaAccepted(t *testing.T, value string) {
	t.Helper()
	schema, err := NewToolSchema([]byte(value))
	if err != nil || schema.Validate() != nil {
		t.Fatalf("structurally valid schema rejected: %v", err)
	}
	var compact bytes.Buffer
	if json.Compact(&compact, []byte(value)) != nil || !bytes.Equal(schema.JSON(), compact.Bytes()) {
		t.Fatal("structural validation rewrote schema")
	}
}

func TestExecutionFailurePublicCodeIsClosed(t *testing.T) {
	if (ExecutionFailure{present: true, fact: ExecutionFailureInvalidRequest, publicCode: 255}).Validate() == nil {
		t.Fatal("unknown enum accepted")
	}
	for _, code := range []string{"unsupported_parameter", "unsupported_content", "continuation_unavailable", "context_length_exceeded", "invalid_image", "image_url_unsupported"} {
		failure, err := NewPublicCodeExecutionFailure(ExecutionFailureInvalidRequest, code)
		got, present := failure.PublicCode()
		if err != nil || failure.Validate() != nil || !present || got != code {
			t.Fatalf("public code %q invalid", code)
		}
		if _, err := NewPublicCodeExecutionFailure(ExecutionFailureAmbiguousTransport, code); err == nil {
			t.Fatal("code accepted on incompatible failure fact")
		}
	}
	for _, code := range []string{"", "untrusted_provider_body", "continuation_expired", "invalid_request"} {
		if _, err := NewPublicCodeExecutionFailure(ExecutionFailureInvalidRequest, code); err == nil {
			t.Fatal("unknown public code accepted")
		}
	}
	if _, present := NoExecutionFailure().PublicCode(); present {
		t.Fatal("absent failure carried code")
	}
	if (ExecutionFailure{publicCode: executionPublicCodeContinuationUnavailable}).Validate() == nil {
		t.Fatal("absent failure accepted code")
	}
}
