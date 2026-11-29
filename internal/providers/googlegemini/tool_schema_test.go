package googlegemini

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
)

const schemaRequiredSyntheticAllOf = `{"$defs":{"base":{"type":"object","properties":{"a":{"type":"string"}},"required":["a"]}},"$ref":"#/$defs/base","type":"object","properties":{"b":{"type":"string"}},"required":["b"]}`
const schemaRootDialectSyntheticAllOf = `{"$schema":"https://json-schema.org/draft/2020-12/schema","$defs":{"s":{"type":"object","description":"d1"}},"$ref":"#/$defs/s","description":"d2"}`

func TestGoogleToolSchemaMinimalNormalizationGoldens(t *testing.T) {
	for name, fixture := range map[string][2]string{
		"ref escape and siblings":                {`{"$schema":"https://example.invalid/schema","$defs":{"a/b~c":{"type":"STRING","pattern":"p"}},"properties":{"x":{"$ref":"#/$defs/a~1b~0c","description":"X"}},"type":"OBJECT"}`, `{"properties":{"x":{"description":"X","pattern":"p","type":"string"}},"type":"object"}`},
		"definitions percent pointer":            {`{"definitions":{"a b":{"type":"NUMBER","default":1.2300e+2}},"properties":{"x":{"$ref":"#/definitions/a%20b"}}}`, `{"properties":{"x":{"type":"number","default":1.2300e+2}}}`},
		"array pointer":                          {`{"anyOf":[{"type":"OBJECT"}],"properties":{"x":{"$ref":"#/anyOf/0"}}}`, `{"anyOf":[{"type":"object"}],"properties":{"x":{"type":"object"}}}`},
		"type is a property name":                {`{"properties":{"type":{"type":["STRING","NULL"],"default":{"type":"UPPER","required":[],"$ref":"literal"}},"required":true},"required":["missing","type"],"additionalProperties":false}`, `{"properties":{"type":{"type":["string","null"],"default":{"type":"UPPER","required":[],"$ref":"literal"}},"required":{}},"required":["type"],"additionalProperties":false}`},
		"boolean schema positions":               {`{"properties":{"p":true,"f":false},"items":true,"prefixItems":[true,false],"anyOf":[true,false],"allOf":[{}],"oneOf":[true],"additionalProperties":true,"unevaluatedProperties":true,"not":true,"if":true,"then":true,"else":true,"contains":true,"propertyNames":true,"dependentSchemas":{"a":true},"dependencies":{"a":["b"],"b":true},"default":true}`, `{"properties":{"p":{},"f":false},"items":{},"prefixItems":[{},false],"anyOf":[{},false],"allOf":[{}],"oneOf":[{}],"additionalProperties":{},"unevaluatedProperties":{},"not":{},"if":{},"then":{},"else":{},"contains":{},"propertyNames":{},"dependentSchemas":{"a":{}},"dependencies":{"a":["b"],"b":{}},"default":true}`},
		"ref sibling conflict":                   {`{"$defs":{"x":{"type":"STRING","maxLength":8}},"properties":{"p":{"$ref":"#/$defs/x","maxLength":4}}}`, `{"properties":{"p":{"allOf":[{"type":"string","maxLength":8},{"maxLength":4}]}}}`},
		"false ref with siblings":                {`{"$defs":{"x":false},"properties":{"p":{"$ref":"#/$defs/x","description":"kept"}}}`, `{"properties":{"p":false}}`},
		"constraints and unknown keys preserved": {`{"properties":{"x":{"type":"STRING","pattern":"^a","enum":["a"],"default":"z","minimum":0.25,"maxItems":4}},"required":[],"x-extension":{"type":"UPPER","$schema":"literal"}}`, `{"properties":{"x":{"type":"string","pattern":"^a","enum":["a"],"default":"z","minimum":0.25,"maxItems":4}},"x-extension":{"type":"UPPER","$schema":"literal"}}`},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := projectGoogleToolSchema([]byte(fixture[0]))
			if err != nil {
				t.Fatal(err)
			}
			assertGoogleSchemaJSON(t, got, []byte(fixture[1]))
			again, err := projectGoogleToolSchema([]byte(fixture[0]))
			if err != nil || !bytes.Equal(got, again) {
				t.Fatal("nondeterministic normalization")
			}
		})
	}
}
func assertGoogleSchemaJSON(t *testing.T, got, want []byte) {
	t.Helper()
	decode := func(raw []byte) any {
		d := json.NewDecoder(bytes.NewReader(raw))
		d.UseNumber()
		var v any
		if d.Decode(&v) != nil {
			t.Fatal("invalid golden JSON")
		}
		return v
	}
	if !reflect.DeepEqual(decode(got), decode(want)) {
		t.Fatalf("normalized JSON mismatch\ngot %s\nwant %s", got, want)
	}
}

func TestHermes0222SchemaArchiveAndWire(t *testing.T) {
	data, err := os.ReadFile("testdata/hermes-0.22.2/schemas.json")
	if err != nil {
		t.Fatal(err)
	}
	var archive struct {
		Revision string `json:"source_revision"`
		Schemas  []struct {
			Kind, Name, Source string
			Parameters         json.RawMessage
		}
	}
	if json.Unmarshal(data, &archive) != nil || archive.Revision != "d923a5eb487a17c0a68801bba9ef0f56c81040a8" {
		t.Fatal("archive provenance")
	}
	counts := map[string]int{}
	goldenData, err := os.ReadFile("testdata/hermes-0.22.2/normalization_goldens.json")
	if err != nil {
		t.Fatal(err)
	}
	var goldens map[string]json.RawMessage
	if json.Unmarshal(goldenData, &goldens) != nil || len(goldens) != 5 {
		t.Fatal("representative golden inventory")
	}
	seen := map[string]bool{}
	tools := []app.ToolDeclaration{}
	maxBytes, maxDepth, maxNodes, totalBytes := 0, 0, 0, 0
	for _, record := range archive.Schemas {
		if seen[record.Name] || record.Source == "" {
			t.Fatal("duplicate or missing source")
		}
		seen[record.Name] = true
		counts[record.Kind]++
		var compact bytes.Buffer
		_ = json.Compact(&compact, record.Parameters)
		var value any
		_ = json.Unmarshal(record.Parameters, &value)
		depth, nodes := archiveSchemaMetrics(value, 1)
		if compact.Len() > maxBytes {
			maxBytes = compact.Len()
		}
		if depth > maxDepth {
			maxDepth = depth
		}
		if nodes > maxNodes {
			maxNodes = nodes
		}
		totalBytes += compact.Len()
		schema, err := app.NewToolSchema(record.Parameters)
		if err != nil || schema.Validate() != nil {
			t.Fatalf("archive core rejection %s: %v", record.Name, err)
		}
		name, err := app.ParseToolName(record.Name)
		if err != nil {
			t.Fatal(err)
		}
		decl, err := app.NewToolDeclaration(name, "", schema)
		if err != nil {
			t.Fatal(err)
		}
		tools = append(tools, decl)
		projected, err := projectGoogleToolSchema(schema.JSON())
		if err != nil {
			t.Fatalf("archive projection rejection %s: %v", record.Name, err)
		}
		if golden, present := goldens[record.Name]; present {
			assertGoogleSchemaJSON(t, projected, golden)
		}
		var normalized map[string]any
		if json.Unmarshal(projected, &normalized) != nil {
			t.Fatal("wire schema is not an object")
		}
		if _, exists := normalized["$schema"]; exists {
			t.Fatal("root dialect leaked")
		}
	}
	if len(archive.Schemas) != 40 || counts["builtin"] != 37 || counts["bridge"] != 3 {
		t.Fatalf("archive counts %v", counts)
	}
	t.Logf("40 schemas: max bytes=%d (%.4f%%), depth=%d (%.4f%%), nodes=%d (%.4f%%); total bytes=%d", maxBytes, float64(maxBytes)*100/app.MaxToolSchemaBytes, maxDepth, float64(maxDepth)*100/app.MaxToolSchemaDepth, maxNodes, float64(maxNodes)*100/app.MaxToolSchemaNodes, totalBytes)
	account := executionTestAccount(t, personalKind, personalScope)
	request := executionTestRequest(t, "gemini", account, "publishers/google/models/gemini-test", false, tools)
	store, err := newSignatureStore(func() time.Time { return executionTestNow }, bytes.NewReader(make([]byte, 64)))
	if err != nil {
		t.Fatal(err)
	}
	wire, _, err := translateExecutionRequest(request, account, store)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(wire)
	var decoded struct {
		Tools []struct {
			Declarations []map[string]json.RawMessage `json:"functionDeclarations"`
		}
	}
	if json.Unmarshal(wire, &decoded) != nil || len(decoded.Tools) != 1 || len(decoded.Tools[0].Declarations) != 40 {
		t.Fatal("archive wire declarations")
	}
	for i, decl := range decoded.Tools[0].Declarations {
		if _, legacy := decl["parameters"]; legacy {
			t.Fatal("legacy parameters emitted")
		}
		got := decl["parametersJsonSchema"]
		want, err := projectGoogleToolSchema(tools[i].Schema().JSON())
		if err != nil {
			t.Fatal(err)
		}
		assertGoogleSchemaJSON(t, got, want)
	}
}
func archiveSchemaMetrics(v any, depth int) (int, int) {
	maxDepth, nodes := depth, 1
	values := []any{}
	switch x := v.(type) {
	case map[string]any:
		for _, child := range x {
			values = append(values, child)
		}
	case []any:
		values = x
	}
	for _, child := range values {
		d, n := archiveSchemaMetrics(child, depth+1)
		if d > maxDepth {
			maxDepth = d
		}
		nodes += n
	}
	return maxDepth, nodes
}

func TestPreviouslyRejectedStructuralSchemasReachGoogleWire(t *testing.T) {
	data, err := os.ReadFile("../../app/testdata/structurally_valid_state.json")
	if err != nil {
		t.Fatal(err)
	}
	var corpus map[string]json.RawMessage
	if json.Unmarshal(data, &corpus) != nil || len(corpus) != 80 {
		t.Fatal("migration corpus inventory")
	}
	for name, raw := range corpus {
		t.Run(name, func(t *testing.T) {
			schema, err := app.NewToolSchema(raw)
			if err != nil {
				t.Fatal(err)
			}
			wire, err := projectGoogleToolSchema(schema.JSON())
			if err != nil {
				t.Fatal(err)
			}
			if !json.Valid(wire) {
				t.Fatal("invalid wire schema")
			}
			// These historical cases contain no refs. All scalar constraints and
			// annotations must survive; only explicit schema preparations apply.
			var before, after map[string]any
			_ = json.Unmarshal(raw, &before)
			_ = json.Unmarshal(wire, &after)
			assertConstraintPreservation(t, before, after, true)
		})
	}
}
func assertConstraintPreservation(t *testing.T, before, after map[string]any, root bool) {
	t.Helper()
	if _, hadDialect := before["$schema"]; !hadDialect {
		if _, hasDialect := after["$schema"]; hasDialect {
			t.Fatal("root-origin dialect survived in a synthetic branch")
		}
	}
	compareSchema := func(before, after any) {
		switch value := before.(type) {
		case map[string]any:
			object, ok := after.(map[string]any)
			if !ok {
				t.Fatal("schema object changed kind")
			}
			assertConstraintPreservation(t, value, object, false)
		case bool:
			if value {
				object, ok := after.(map[string]any)
				if !ok || len(object) != 0 {
					t.Fatal("true schema was not normalized to empty object")
				}
			} else if after != false {
				t.Fatal("false schema changed")
			}
		default:
			t.Fatal("malformed migration input")
		}
	}
	for key, value := range before {
		switch key {
		case "$schema":
			if root {
				if _, present := after[key]; present {
					t.Fatal("root dialect retained")
				}
			} else if !reflect.DeepEqual(value, after[key]) {
				t.Fatal("nested dialect changed")
			}
		case "$defs", "definitions":
			if _, present := after[key]; present {
				t.Fatal("definitions retained")
			}
		case "type":
			var want any
			switch v := value.(type) {
			case string:
				want = strings.ToLower(v)
			case []any:
				items := make([]any, len(v))
				for i, x := range v {
					items[i] = strings.ToLower(x.(string))
				}
				want = items
			}
			if !reflect.DeepEqual(want, after[key]) {
				t.Fatal("schema type not preserved modulo lowercase")
			}
		case "required":
			props, _ := before["properties"].(map[string]any)
			want := []any{}
			for _, name := range value.([]any) {
				if _, exists := props[name.(string)]; exists {
					want = append(want, name)
				}
			}
			if len(want) == 0 {
				if _, present := after[key]; present {
					t.Fatal("empty required retained")
				}
			} else if !reflect.DeepEqual(want, after[key]) {
				t.Fatal("required filtering/order changed")
			}
		case "properties", "patternProperties", "dependentSchemas", "dependencies":
			props := value.(map[string]any)
			projected, ok := after[key].(map[string]any)
			if !ok || len(projected) != len(props) {
				t.Fatal("property names dropped")
			}
			for name, child := range props {
				if key == "dependencies" {
					if _, literal := child.([]any); literal {
						if !reflect.DeepEqual(child, projected[name]) {
							t.Fatal("literal dependency names changed")
						}
						continue
					}
				}
				compareSchema(child, projected[name])
			}
		case "items":
			if list, ok := value.([]any); ok {
				projected := after[key].([]any)
				if len(list) != len(projected) {
					t.Fatal("tuple order/size changed")
				}
				for i, child := range list {
					compareSchema(child, projected[i])
				}
			} else {
				compareSchema(value, after[key])
			}
		case "anyOf", "oneOf", "allOf", "prefixItems":
			list := value.([]any)
			projected := after[key].([]any)
			if len(list) != len(projected) {
				t.Fatal("composition order/size changed")
			}
			for i, child := range list {
				compareSchema(child, projected[i])
			}
		case "additionalProperties", "not", "if", "then", "else", "contains", "propertyNames", "additionalItems", "unevaluatedItems", "unevaluatedProperties", "contentSchema":
			compareSchema(value, after[key])
		default:
			if !reflect.DeepEqual(value, after[key]) {
				t.Fatalf("constraint or annotation %q changed", key)
			}
		}
	}
}

func FuzzGoogleToolSchemaNormalization(f *testing.F) {
	for _, seed := range []string{`{}`, `{"properties":{"type":true},"required":[]}`, `{"$defs":{"x":{"type":"STRING"}},"properties":{"x":{"$ref":"#/$defs/x"}}}`, `{"$ref":"#"}`, `{"default":{"type":"UPPER"}}`, `{"$defs":{"s":{"type":"string","$defs":{}}},"$ref":"#/$defs/s"}`, `{"$defs":{"s":false},"$ref":"#/$defs/s"}`, `{"type":"object","$defs":{"req":{"required":["a"]}},"$ref":"#/$defs/req","properties":{"a":{"type":"string"}}}`, string(googleRefChain(20)), schemaRequiredSyntheticAllOf, schemaRootDialectSyntheticAllOf} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		if _, err := app.NewToolSchema(raw); err != nil {
			return
		}
		out := assertCoreGoogleSchemaProperty(t, raw)

		again, err := projectGoogleToolSchema(raw)
		if err != nil || !bytes.Equal(out, again) {
			t.Fatal("unstable normalization")
		}
	})
}

// Core acceptance must imply bounded, root-valid provider preparation. Check
// the wire independently of the expansion implementation (including allOf).
func assertCoreGoogleSchemaProperty(t *testing.T, raw []byte) []byte {
	t.Helper()
	out, err := projectGoogleToolSchema(raw)
	if err != nil {
		t.Fatalf("core accepted but projection failed: %v", err)
	}
	if !json.Valid(out) || len(out) > app.MaxToolSchemaOutputBytes {
		t.Fatal("invalid or unbounded wire")
	}
	var value any
	d := json.NewDecoder(bytes.NewReader(out))
	d.UseNumber()
	if err := d.Decode(&value); err != nil {
		t.Fatal(err)
	}
	depth, nodes := archiveSchemaMetrics(value, 1)
	if depth > app.MaxToolSchemaDepth || nodes > app.MaxToolSchemaExpandedNodes {
		t.Fatalf("wire depth=%d nodes=%d", depth, nodes)
	}
	var root func(any)
	root = func(v any) {
		m, ok := v.(map[string]any)
		if !ok {
			t.Fatal("non-object expanded root")
		}
		if name, exists := m["type"]; exists && name != "object" {
			t.Fatal("non-object root type")
		}
		if branches, ok := m["allOf"].([]any); ok {
			for _, branch := range branches {
				root(branch)
			}
		}
	}
	root(value)
	// Compare the core tree and provider output node by node. Locally defined
	// required names stay beside those properties, including synthetic allOf
	// branches. Root-origin dialects must be absent at their new locations;
	// actual child dialects and literal annotations must remain unchanged.
	expanded, err := app.ExpandToolSchema(raw)
	if err != nil {
		t.Fatal(err)
	}
	for _, origin := range expanded.RootSchemas {
		delete(origin, "$schema")
	}
	assertConstraintPreservation(t, expanded.Value.(map[string]any), value.(map[string]any), false)
	return out
}

func googleRefChain(count int) []byte {
	defs := make(map[string]any)
	for i := count; i >= 1; i-- {
		node := map[string]any{"description": fmt.Sprint(i)}
		if i < count {
			node["$ref"] = fmt.Sprintf("#/$defs/p%d", i+1)
		}
		defs[fmt.Sprintf("p%d", i)] = node
	}
	raw, _ := json.Marshal(map[string]any{"$defs": defs, "$ref": "#/$defs/p1"})
	return raw
}

func TestGoogleToolSchemaSharedExpansionRegressions(t *testing.T) {
	for _, tc := range []struct{ name, raw, rule, want string }{
		{"required stays in synthetic branches", schemaRequiredSyntheticAllOf, "", `{"allOf":[{"type":"object","properties":{"a":{"type":"string"}},"required":["a"]},{"type":"object","properties":{"b":{"type":"string"}},"required":["b"]}]}`},
		{"root dialect absent in synthetic branches", schemaRootDialectSyntheticAllOf, "", `{"allOf":[{"type":"object","description":"d1"},{"description":"d2"}]}`},
		{"both root origins and genuine children", `{"$schema":"root-sibling","$defs":{"s":{"$schema":"root-target","description":"d1","properties":{"x":{"$schema":"actual-child","type":"STRING"}}}},"$ref":"#/$defs/s","description":"d2","allOf":[{"$schema":"explicit-composition","type":"OBJECT"}]}`, "", `{"allOf":[{"description":"d1","properties":{"x":{"$schema":"actual-child","type":"string"}}},{"description":"d2","allOf":[{"$schema":"explicit-composition","type":"object"}]}]}`},
		{"nested ref dialect preserved", `{"$defs":{"s":{"$schema":"nested-target","description":"d1"}},"properties":{"x":{"$schema":"nested-sibling","$ref":"#/$defs/s","description":"d2"}}}`, "", `{"properties":{"x":{"allOf":[{"description":"d1"},{"$schema":"nested-sibling","description":"d2"}]}}}`},
		{"A non-object ref with definitions", `{"$defs":{"s":{"type":"string","$defs":{}}},"$ref":"#/$defs/s"}`, "schema_root_not_object", ""},
		{"A2 false root", `{"$defs":{"s":false},"$ref":"#/$defs/s"}`, "schema_root_not_object", ""},
		{"B p1 to p20", string(googleRefChain(20)), "", ""},
		{"C required after merge", `{"type":"object","$defs":{"req":{"required":["a"]}},"$ref":"#/$defs/req","properties":{"a":{"type":"string"}}}`, "", `{"type":"object","required":["a"],"properties":{"a":{"type":"string"}}}`},
		{"ordered required union", `{"$defs":{"s":{"required":["b","a"]}},"$ref":"#/$defs/s","required":["a","c","missing"],"properties":{"a":true,"b":true,"c":true}}`, "", `{"required":["b","a","c"],"properties":{"a":{},"b":{},"c":{}}}`},
		{"true target siblings", `{"$defs":{"s":true},"$ref":"#/$defs/s","properties":{"a":true}}`, "", `{"properties":{"a":{}}}`},
		{"definitions and dialect collisions", `{"$schema":"outer","$defs":{"s":{"$schema":"inner","definitions":{},"$defs":{},"type":"object"}},"definitions":{},"$ref":"#/$defs/s"}`, "", `{"type":"object"}`},
		{"ancestor container", `{"properties":{"x":{"$ref":"#/properties"}}}`, "schema_ref_cycle", ""},
		{"root cycle", `{"$ref":"#"}`, "schema_ref_cycle", ""},
		{"ancestor escaped", `{"properties":{"a/b~c":{"properties":{"x":{"$ref":"#/properties/a~1b~0c"}}}}}`, "schema_ref_cycle", ""},
		{"ancestor percent", `{"properties":{"a b":{"items":{"$ref":"#/properties/a%20b"}}}}`, "schema_ref_cycle", ""},
		{"allOf non-object", `{"allOf":[{}, {"type":"string"}]}`, "schema_root_not_object", ""},
		{"allOf false", `{"allOf":[false]}`, "schema_root_not_object", ""},
		{"literal empty arrays", `{"default":{"required":[],"items":[]},"examples":[[]]}`, "", `{"default":{"required":[],"items":[]},"examples":[[]]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := app.NewToolSchema([]byte(tc.raw))
			if tc.rule != "" {
				if app.ToolSchemaRule(err) != tc.rule {
					t.Fatalf("core rule=%q want=%s", app.ToolSchemaRule(err), tc.rule)
				}
				_, projectionErr := projectGoogleToolSchema([]byte(tc.raw))
				if app.ToolSchemaRule(projectionErr) != tc.rule {
					t.Fatal("provider did not preserve shared expansion rejection")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			out := assertCoreGoogleSchemaProperty(t, []byte(tc.raw))
			if tc.name == "B p1 to p20" {
				if bytes.Count(out, []byte(`"description":`)) != 20 {
					t.Fatal("chain constraints were lost or duplicated")
				}
				for i := 1; i <= 20; i++ {
					if !bytes.Contains(out, []byte(fmt.Sprintf(`"description":"%d"`, i))) {
						t.Fatalf("chain lost p%d", i)
					}
				}
			}
			if tc.want != "" {
				assertGoogleSchemaJSON(t, out, []byte(tc.want))
			}
		})
	}
}

func TestCoreGoogleSchemaDifferentialProperty(t *testing.T) {
	for _, raw := range []string{schemaRequiredSyntheticAllOf, schemaRootDialectSyntheticAllOf} {
		assertCoreGoogleSchemaProperty(t, []byte(raw))
	}
	// Vary the collision separately from required; both single-node union and
	// branch-local lists must satisfy the same preservation invariants.
	for _, collision := range []string{"", `,"description":"sibling"`, `,"type":"object"`} {
		for _, left := range []string{`["a"]`, `["a","b"]`} {
			raw := `{"$schema":"root-sibling","$defs":{"s":{"$schema":"root-target","type":"object","description":"target","properties":{"a":true,"b":true},"required":` + left + `}},"$ref":"#/$defs/s","required":["b"]` + collision + `}`
			assertCoreGoogleSchemaProperty(t, []byte(raw))
		}
	}
	for depth := 1; depth <= 35; depth++ {
		raw := googleRefChain(depth)
		if _, err := app.NewToolSchema(raw); err == nil {
			assertCoreGoogleSchemaProperty(t, raw)
		}
	}
	for _, keyword := range []string{"properties", "patternProperties", "dependentSchemas", "dependencies"} {
		for _, target := range []string{`true`, `false`, `{}`, `{"type":"STRING"}`, `{"required":["a"],"properties":{"a":true}}`} {
			raw := []byte(`{"$defs":{"s":` + target + `},"` + keyword + `":{"type":{"$ref":"#/$defs/s","description":"sibling"}}}`)
			if _, err := app.NewToolSchema(raw); err != nil {
				t.Fatal(err)
			}
			assertCoreGoogleSchemaProperty(t, raw)
		}
	}
}

func TestGoogleToolSchemaPreparationFailureKeepsTypedMetadata(t *testing.T) {
	// Invalid declarations cannot pass normal core request admission. Exercise
	// the defensive provider boundary without weakening that admission contract.
	schema, _ := app.NewToolSchema([]byte(`{}`))
	name, _ := app.ParseToolName("lookup")
	valid, err := app.NewToolDeclaration(name, "", schema)
	if err != nil {
		t.Fatal(err)
	}
	_, err = projectGoogleExecutionTools([]app.ToolDeclaration{valid, {}})
	if err == nil {
		t.Fatal("invalid defensive declaration accepted")
	}
	failure := continuationInputFailure(wrapContinuationRejection(err, executionInternalFailureTranslationToolSchema))
	index, gotName, rule, present := failure.ToolSchemaRejection()
	if !present || index != 1 || gotName != "" || rule != "schema_invalid_json" {
		t.Fatal("provider error lost typed metadata")
	}
	if err.Error() != "unsupported_tool_schema" {
		t.Fatal("provider error exposed raw cause")
	}
}

func TestNormalizeGoogleSchemaRejectsNonStringTypeAndRequiredEntries(t *testing.T) {
	if _, err := normalizeGoogleSchema(map[string]any{
		"type": []any{"STRING", 123},
	}, true); err == nil || err.Error() != app.ToolSchemaProjectionError().Error() {
		t.Fatalf("non-string type list error = %v, want projection error", err)
	}
	if _, err := normalizeGoogleSchema(map[string]any{
		"type":       "object",
		"properties": map[string]any{"a": map[string]any{"type": "string"}},
		"required":   []any{"a", 42},
	}, true); err == nil || err.Error() != app.ToolSchemaProjectionError().Error() {
		t.Fatalf("non-string required list error = %v, want projection error", err)
	}
	if err := filterGoogleRequired(map[string]any{
		"properties": map[string]any{"a": map[string]any{"type": "string"}},
		"required":   []any{true},
	}); err == nil || err.Error() != app.ToolSchemaProjectionError().Error() {
		t.Fatalf("filterGoogleRequired non-string error = %v, want projection error", err)
	}
}
