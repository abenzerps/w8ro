package app

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestSchemaShapeKeywordBoundaries(t *testing.T) {
	type keywordCase struct {
		key      string
		accepted []string
		rejected []string
	}
	cases := []keywordCase{
		{"type", []string{`"OBJECT"`, `"array"`, `"string"`, `"integer"`, `"number"`, `"boolean"`, `"null"`, `["OBJECT","array","string","integer","number","boolean","null"]`}, []string{`null`, `1`, `"unknown"`, `[]`, `["string",1]`, `["string","STRING"]`}},
		{"required", []string{`[]`, `["","missing"]`}, []string{`null`, `"name"`, `[false]`, `["",""]`}},
		{"$ref", []string{`""`, `"#"`}, []string{`null`, `1`}},
		{"$schema", []string{`"schema"`}, []string{`""`, `null`}},
		{"enum", []string{`[null]`, `[1,1.0]`, `[{"a":1},{"a":1.0}]`}, []string{`null`, `[]`, `[null,null]`, `[{"a":1,"b":2},{"b":2,"a":1}]`}},
		{"multipleOf", []string{`0.1`, `1e-999999999`}, []string{`null`, `"1"`, `-1`, `-0`, `0e999999999`}},
		{"dependentRequired", []string{`{}`, `{"a":[],"b":["", "missing"]}`}, []string{`[]`, `null`, `{"a":null}`, `{"a":[1]}`, `{"a":["b","b"]}`}},
		{"const", []string{`null`, `{"type":0,"$ref":"remote"}`, `[]`}, nil},
		{"unknown", []string{`null`, `{"type":0,"$ref":"remote"}`, `[]`}, nil},
	}
	for _, key := range []string{"$id", "$anchor", "$dynamicAnchor", "$dynamicRef", "description", "title", "format", "pattern", "$comment"} {
		cases = append(cases, keywordCase{key, []string{`""`, `"value"`}, []string{`null`, `false`}})
	}
	for _, key := range []string{"minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum"} {
		cases = append(cases, keywordCase{key, []string{`-1.5`, `0`, `1e999999999`}, []string{`null`, `"1"`}})
	}
	for _, key := range []string{"minItems", "maxItems", "minLength", "maxLength", "minProperties", "maxProperties", "minContains", "maxContains"} {
		cases = append(cases, keywordCase{key, []string{`-0`, `1.0`, `10e-1`, `1e999999999`}, []string{`null`, `"1"`, `-1`, `0.1`}})
	}
	for _, key := range []string{"uniqueItems", "readOnly", "writeOnly", "deprecated"} {
		cases = append(cases, keywordCase{key, []string{`true`, `false`}, []string{`null`, `0`}})
	}
	for _, tc := range cases {
		for _, accepted := range []bool{true, false} {
			values := tc.rejected
			if accepted {
				values = tc.accepted
			}
			for _, raw := range values {
				t.Run(tc.key+"/"+raw, func(t *testing.T) {
					value, _, err := decodeStrictJSON([]byte(`{"` + tc.key + `":` + raw + `}`))
					if err != nil {
						t.Fatal(err)
					}
					assertSchemaAnalysisError(t, validateSchemaShape(value.(map[string]any)), accepted, "schema_invalid_structure")
				})
			}
		}
	}
}

func TestSchemaWalkSchemaContainersAndLiteralPositions(t *testing.T) {
	for _, tc := range []struct {
		keys     []string
		accepted string
		rejected []string
	}{
		{[]string{"additionalProperties", "unevaluatedProperties", "propertyNames", "contains", "not", "if", "then", "else", "additionalItems", "unevaluatedItems", "contentSchema"}, `false`, []string{`null`, `[]`, `"string"`}},
		{[]string{"anyOf", "oneOf", "allOf", "prefixItems"}, `[{"type":"string"},true,false]`, []string{`[]`, `{}`, `[null]`}},
		{[]string{"properties", "patternProperties", "$defs", "definitions", "dependentSchemas"}, `{"a/b~c":true,"b":{"type":["string","null"]}}`, []string{`null`, `[]`, `{"a":0}`}},
		{[]string{"items"}, `[{"type":"string"},false]`, []string{`[]`, `[null]`}},
		{[]string{"dependencies"}, `{"a":true,"b":["x"],"c":{"type":"string"}}`, []string{`[]`, `{"a":[]}`, `{"a":["b","b"]}`, `{"a":[1]}`}},
	} {
		for _, key := range tc.keys {
			t.Run(key, func(t *testing.T) {
				raw := `{"` + key + `":` + tc.accepted + `}`
				got, _, err := walkSchemaAnalysisFixture(t, raw, true, true)
				assertSchemaAnalysisError(t, err, true, "")
				assertSchemaAnalysisJSON(t, got, raw)
				for _, member := range tc.rejected {
					_, _, err := walkSchemaAnalysisFixture(t, `{"`+key+`":`+member+`}`, true, true)
					assertSchemaAnalysisError(t, err, false, "schema_invalid_structure")
				}
			})
		}
	}
	// Schema keywords inside annotations and unknown members remain literal data.
	raw := `{"const":{"$ref":"remote","type":0},"default":{"empty":[],"items":[null],"required":[1]},"enum":[{"type":"unknown"}],"unknown":{"$ref":"#","properties":false}}`
	got, analyzer, err := walkSchemaAnalysisFixture(t, raw, true, true)
	assertSchemaAnalysisError(t, err, true, "")
	assertSchemaAnalysisJSON(t, got, raw)
	if analyzer.metrics.refs != 0 || len(analyzer.rootSchemas) != 1 {
		t.Fatal("literal data was traversed as a schema")
	}
	got, analyzer, err = walkSchemaAnalysisFixture(t, raw, false, true)
	assertSchemaAnalysisError(t, err, true, "")
	assertSchemaAnalysisJSON(t, got, raw)
	if len(analyzer.rootSchemas) != 0 {
		t.Fatal("a literal position became a root schema")
	}
}

func TestSchemaWalkReferenceMergesAndRootOrigins(t *testing.T) {
	for _, tc := range []struct {
		name, raw, want, origins string
	}{
		{"required union", `{"$ref":"#/definitions/base","definitions":{"base":{"required":["b","a"]}},"required":["a","c",""]}`, `{"definitions":{"base":{"required":["b","a"]}},"required":["b","a","c",""]}`, `[{},{"definitions":{"base":{"required":["b","a"]}},"required":["b","a","c",""]}]`},
		{"collision", `{"$ref":"#/$defs/base","$defs":{"base":{"type":"object","required":["b"]}},"type":"OBJECT","required":["a"]}`, `{"allOf":[{"required":["b"],"type":"object"},{"$defs":{"base":{"required":["b"],"type":"object"}},"required":["a"],"type":"OBJECT"}]}`, `[{"required":["b"],"type":"object"},{"$defs":{"base":{"required":["b"],"type":"object"}},"required":["a"],"type":"OBJECT"}]`},
		{"bookkeeping", `{"$ref":"#/definitions/base","$schema":"outer","$defs":{},"definitions":{"base":{"$schema":"inner","$defs":{},"definitions":{},"type":"object"}}}`, `{"$schema":"outer","$defs":{},"definitions":{"base":{"$schema":"inner","$defs":{},"definitions":{},"type":"object"}},"type":"object"}`, `[{"type":"object"},{"$schema":"outer","$defs":{},"definitions":{"base":{"$schema":"inner","$defs":{},"definitions":{},"type":"object"}},"type":"object"}]`},
		{"true target", `{"$ref":"#/$defs/base","$defs":{"base":true},"description":"sibling"}`, `{"$defs":{"base":true},"description":"sibling"}`, `[{"$defs":{"base":true},"description":"sibling"}]`},
		{"false target", `{"$ref":"#/$defs/base","$defs":{"base":false},"description":"sibling"}`, `false`, `[{"$defs":{"base":false},"description":"sibling"}]`},
		{"nested ref", `{"$defs":{"base":{"type":"string"}},"properties":{"a":{"$ref":"#/$defs/base"}}}`, `{"$defs":{"base":{"type":"string"}},"properties":{"a":{"type":"string"}}}`, `[{"$defs":{"base":{"type":"string"}},"properties":{"a":{"type":"string"}}}]`},
		{"ref chain", `{"$ref":"#/$defs/a","$defs":{"a":{"$ref":"#/$defs/b"},"b":{"required":["b"]}}}`, `{"$defs":{"a":{"required":["b"]},"b":{"required":["b"]}},"required":["b"]}`, `[{"required":["b"]},{"required":["b"]},{"$defs":{"a":{"required":["b"]},"b":{"required":["b"]}},"required":["b"]}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, analyzer, err := walkSchemaAnalysisFixture(t, tc.raw, true, true)
			assertSchemaAnalysisError(t, err, true, "")
			assertSchemaAnalysisJSON(t, got, tc.want)
			assertSchemaAnalysisJSON(t, analyzer.rootSchemas, tc.origins)
			if len(analyzer.stack) != 0 {
				t.Fatal("walk retained source ancestors")
			}
			_, analyzer, err = walkSchemaAnalysisFixture(t, tc.raw, true, false)
			assertSchemaAnalysisError(t, err, true, "")
			if len(analyzer.rootSchemas) != 0 {
				t.Fatal("non-root origin propagated through a ref")
			}
		})
	}
	value, _, err := decodeStrictJSON([]byte(`{"$ref":"remote","properties":{"x":true}}`))
	if err != nil {
		t.Fatal(err)
	}
	assertSchemaAnalysisError(t, validateSchemaStructure(value.(map[string]any)), true, "")
}

func TestSchemaWalkErrorPrecedenceAndPointerCleanup(t *testing.T) {
	for _, tc := range []struct {
		name, raw, rule string
		schema          bool
		depth           int
		metrics         schemaMetrics
		stack           map[string]bool
	}{
		{"depth at schema", `true`, "schema_too_deep", true, MaxToolSchemaDepth + 1, schemaMetrics{}, nil},
		{"depth at literal", `null`, "schema_too_deep", false, MaxToolSchemaDepth + 1, schemaMetrics{}, nil},
		{"literal map child", `{"x":null}`, "schema_too_deep", false, MaxToolSchemaDepth, schemaMetrics{}, nil},
		{"literal array child", `[null]`, "schema_too_deep", false, MaxToolSchemaDepth, schemaMetrics{}, nil},
		{"single schema child", `{"items":true}`, "schema_too_deep", true, MaxToolSchemaDepth, schemaMetrics{}, nil},
		{"tuple child", `{"items":[true]}`, "schema_too_deep", true, MaxToolSchemaDepth - 1, schemaMetrics{}, nil},
		{"invalid scalar", `null`, "schema_invalid_structure", true, 1, schemaMetrics{}, nil},
		{"shape before ref", `{"$ref":0}`, "schema_invalid_structure", true, 1, schemaMetrics{}, nil},
		{"escaped child cycle", `{"properties":{"a/b~c":{}}}`, "schema_ref_cycle", true, 1, schemaMetrics{}, map[string]bool{"/properties/a~1b~0c": true}},
		{"ref target cycle", `{"$ref":"#/definitions/x","definitions":{"x":{}}}`, "schema_ref_cycle", true, 1, schemaMetrics{}, map[string]bool{"/definitions/x": true}},
		{"collision node charge", `{"$ref":"#/default","default":{"title":"left"},"title":"right"}`, "schema_expansion_limit", true, 1, schemaMetrics{expandedNodes: MaxToolSchemaExpandedNodes - 7}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			value, _, err := decodeStrictJSON([]byte(tc.raw))
			if err != nil {
				t.Fatal(err)
			}
			root, _ := value.(map[string]any)
			stack := make(map[string]bool)
			for key, present := range tc.stack {
				stack[key] = present
			}
			analyzer := schemaAnalyzer{root: root, metrics: &tc.metrics, stack: stack}
			got, err := analyzer.walk(value, tc.depth, tc.schema, "", true)
			assertSchemaAnalysisError(t, err, false, tc.rule)
			if got != nil || len(stack) != len(tc.stack) {
				t.Fatal("failed walk returned a value or retained a path")
			}
			for key, present := range tc.stack {
				if stack[key] != present {
					t.Fatal("failed walk removed a caller-owned path")
				}
			}
		})
	}
	for _, schema := range []bool{true, false} {
		metrics := schemaMetrics{}
		analyzer := schemaAnalyzer{metrics: &metrics, stack: make(map[string]bool)}
		got, err := analyzer.walk(true, MaxToolSchemaDepth, schema, "/at-limit", true)
		if err != nil || got != true || len(analyzer.rootSchemas) != 0 {
			t.Fatal("boolean at the depth limit was rejected or recorded as an object")
		}
	}
}

func walkSchemaAnalysisFixture(t *testing.T, raw string, schema, rootOrigin bool) (any, *schemaAnalyzer, error) {
	t.Helper()
	value, _, err := decodeStrictJSON([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	root, _ := value.(map[string]any)
	analyzer := &schemaAnalyzer{root: root, metrics: &schemaMetrics{}, stack: make(map[string]bool)}
	got, err := analyzer.walk(value, 1, schema, "", rootOrigin)
	return got, analyzer, err
}

func assertSchemaAnalysisError(t *testing.T, err error, accepted bool, rule string) {
	t.Helper()
	if accepted {
		if err != nil {
			t.Fatalf("accepted shape failed: %v", err)
		}
		return
	}
	code := "unsupported_tool_schema"
	if rule == "schema_invalid_structure" {
		code = "invalid_request"
	}
	if !reflect.DeepEqual(err, ToolSchemaError{rule: rule, code: code}) || err.Error() != code || ToolSchemaRule(err) != rule {
		t.Fatalf("schema error = %#v, want rule=%q code=%q", err, rule, code)
	}
}

func assertSchemaAnalysisJSON(t *testing.T, got any, want string) {
	t.Helper()
	decoder := json.NewDecoder(strings.NewReader(want))
	decoder.UseNumber()
	var wantValue any
	if err := decoder.Decode(&wantValue); err != nil {
		t.Fatal(err)
	}
	wantJSON, err := json.Marshal(wantValue)
	if err != nil {
		t.Fatal(err)
	}
	gotJSON, err := json.Marshal(got)
	if err != nil || string(gotJSON) != string(wantJSON) {
		t.Fatalf("expanded JSON = %s, %v; want %s", gotJSON, err, wantJSON)
	}
}
