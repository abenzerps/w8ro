package app

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestToolSchemaStructuralFailures(t *testing.T) {
	for _, raw := range [][]byte{[]byte("{\"default\":\"\xff\"}"), []byte(`{"default":"\ud800"}`), []byte(`{"default":"\udc00"}`)} {
		if _, err := NewToolSchema(raw); ToolSchemaRule(err) != "schema_invalid_json" {
			t.Fatal("invalid Unicode accepted")
		}
	}
	for raw, rule := range map[string]string{
		`{"type":"object","type":"object"}`: "schema_invalid_json",
		`{"type":"object"} {}`:              "schema_invalid_json",
		`{"x":`:                             "schema_invalid_json",
		`true`:                              "schema_root_not_object",
		`{"type":["object"]}`:               "schema_root_not_object",
		`{"$ref":"https://SENTINEL_REF_SECRET","properties":{"x":"bad"}}`: "schema_invalid_structure",
		`{"properties":[]}`:          "schema_invalid_structure",
		`{"properties":{"a":"bad"}}`: "schema_invalid_structure",
		`{"required":[1]}`:           "schema_invalid_structure",
		`{"required":["a","a"]}`:     "schema_invalid_structure",
		`{"anyOf":[]}`:               "schema_invalid_structure",
		`{"minItems":-1}`:            "schema_invalid_structure",
		`{"multipleOf":0}`:           "schema_invalid_structure",
		`{"$ref":"https://SENTINEL_SCHEMA_SECRET/target"}`: "schema_ref_unresolved",
		`{"$ref":"#/$defs/missing"}`:                       "schema_ref_unresolved",
		`{"$ref":"#/$defs/~2"}`:                            "schema_ref_unresolved",
		`{"$ref":"#anchor"}`:                               "schema_ref_unresolved",
		`{"$ref":"#"}`:                                     "schema_ref_cycle",
		`{"$defs":{"a":{"$ref":"#/$defs/b"},"b":{"$ref":"#/$defs/a"}}}`: "schema_ref_cycle",
	} {
		t.Run(rule+raw, func(t *testing.T) {
			_, err := NewToolSchema([]byte(raw))
			if ToolSchemaRule(err) != rule {
				t.Fatalf("rule=%q want %q", ToolSchemaRule(err), rule)
			}
			if strings.Contains(err.Error(), "SENTINEL") {
				t.Fatal("raw cause leaked")
			}
		})
	}
	for _, raw := range []string{`{}`, `{"type":"OBJECT"}`, `{"properties":{"type":true,"false":false},"additionalProperties":true}`, `{"default":{"$ref":"remote","type":"not a schema"}}`, `{"properties":{"x":{"type":["string","null"],"minimum":1.5,"pattern":"x"}},"required":["missing"]}`, `{"multipleOf":1e999999999,"minItems":1e999999999}`} {
		assertStructuralToolSchemaAccepted(t, raw)
	}
}

func TestToolSchemaInputThresholds(t *testing.T) {
	for _, delta := range []int{-1, 0, 1} {
		t.Run(fmt.Sprint(delta), func(t *testing.T) {
			base := `{"type":"object"}`
			_, err := NewToolSchema([]byte(base + strings.Repeat(" ", MaxToolSchemaBytes-len(base)+delta)))
			assertSchemaThreshold(t, err, delta, "schema_too_large")
			raw := `{"x":` + strings.Repeat(`[`, MaxToolSchemaDepth-2+delta) + `0` + strings.Repeat(`]`, MaxToolSchemaDepth-2+delta) + `}`
			_, err = NewToolSchema([]byte(raw))
			assertSchemaThreshold(t, err, delta, "schema_too_deep")
			raw = `{"x":[` + strings.TrimSuffix(strings.Repeat("0,", MaxToolSchemaNodes-2+delta), ",") + `]}`
			_, err = NewToolSchema([]byte(raw))
			assertSchemaThreshold(t, err, delta, "schema_too_many_nodes")
			_, err = NewToolSchema(schemaRefFanout(MaxToolSchemaRefs+delta, 0, ""))
			assertSchemaThreshold(t, err, delta, "schema_ref_limit")
		})
	}
}

func TestToolSchemaHostileInputEarlyRejection(t *testing.T) {
	for _, tc := range []struct{ raw, rule string }{
		{`{"x":` + strings.Repeat(`[`, 50000) + `0` + strings.Repeat(`]`, 50000) + `}`, "schema_too_deep"},
		{strings.Repeat("x", 4*MaxToolSchemaBytes), "schema_too_large"},
		{`{"$defs":{"a":{"$ref":"#/$defs/a"}},"properties":{"p":{"$ref":"#/$defs/a"}}}`, "schema_ref_cycle"},
	} {
		_, err := NewToolSchema([]byte(tc.raw))
		if ToolSchemaRule(err) != tc.rule {
			t.Fatalf("hostile input rule=%q want=%q", ToolSchemaRule(err), tc.rule)
		}
	}
	// Conjunction introduced by reference siblings also participates in depth.
	deep := `{"description":"target","default":` + strings.Repeat(`[`, 60) + `0` + strings.Repeat(`]`, 60) + `}`
	raw := `{"$defs":{"a":` + deep + `},"properties":{"p":{"$ref":"#/$defs/a","description":"sibling"}}}`
	_, err := NewToolSchema([]byte(raw))
	if ToolSchemaRule(err) != "schema_too_deep" {
		t.Fatalf("expanded depth rule=%q", ToolSchemaRule(err))
	}
}

func schemaRefFanout(count int, targetNodes int, padding string) []byte {
	properties := map[string]any{}
	for i := 0; i < count; i++ {
		properties[fmt.Sprint(i)] = map[string]any{"$ref": "#/$defs/a"}
	}
	var value any = padding
	if targetNodes > 0 {
		values := make([]any, targetNodes)
		for i := range values {
			values[i] = 0
		}
		value = values
	}
	raw, _ := json.Marshal(map[string]any{"$defs": map[string]any{"a": map[string]any{"default": value}}, "properties": properties, "pad": ""})
	return raw
}

func TestToolSchemaExpansionThresholds(t *testing.T) {
	// Four uses plus the definition itself count five traversals. This tests
	// amplification from a small source, not a large already-expanded input.
	base := schemaRefFanout(4, 0, "")
	_, _, m, err := inspectToolSchema(base)
	if err != nil {
		t.Fatal(err)
	}
	for _, delta := range []int{-1, 0, 1} {
		t.Run(fmt.Sprint(delta), func(t *testing.T) {
			n := (MaxToolSchemaOutputBytes - m.outputBytes) / 5
			rem := (MaxToolSchemaOutputBytes - m.outputBytes) % 5
			if rem == 0 {
				n--
				rem = 5
			}
			var root map[string]any
			if json.Unmarshal(schemaRefFanout(4, 0, strings.Repeat("a", n)), &root) != nil {
				t.Fatal("fixture")
			}
			root["pad"] = strings.Repeat("b", rem+delta)
			raw, _ := json.Marshal(root)
			_, _, metrics, err := inspectToolSchema(raw)
			if metrics.outputBytes != MaxToolSchemaOutputBytes+delta {
				t.Fatalf("output cost=%d", metrics.outputBytes)
			}
			assertSchemaThreshold(t, err, delta, "schema_expansion_limit")
		})
	}
	// Exercise the independent expanded-node cap with tiny scalar values.
	for _, delta := range []int{-1, 0, 1} {
		raw := schemaRefFanout(4, 13103, "")
		var root map[string]any
		_ = json.Unmarshal(raw, &root)
		_, _, metrics, err := inspectToolSchema(raw)
		if err != nil {
			t.Fatal(err)
		}
		missing := MaxToolSchemaExpandedNodes - metrics.expandedNodes + delta
		// Replace the existing pad scalar with a list: +len(list) nodes.
		values := make([]any, missing)
		for i := range values {
			values[i] = 0
		}
		root["pad"] = values
		raw, _ = json.Marshal(root)
		_, _, metrics, err = inspectToolSchema(raw)
		if metrics.expandedNodes != MaxToolSchemaExpandedNodes+delta {
			t.Fatalf("expanded nodes=%d", metrics.expandedNodes)
		}
		assertSchemaThreshold(t, err, delta, "schema_expansion_limit")
	}
}

func TestToolSchemaRequestBudgetThresholds(t *testing.T) {
	schema, err := NewToolSchema([]byte(`{"type":"object"}`))
	if err != nil {
		t.Fatal(err)
	}
	_, _, cost, err := inspectToolSchema(schema.JSON())
	if err != nil {
		t.Fatal(err)
	}
	for _, delta := range []int{-1, 0, 1} {
		for name, pair := range map[string][2]int{"bytes": {MaxRequestToolSchemaBytes, cost.bytes}, "nodes": {MaxRequestToolSchemaNodes, cost.nodes}, "refs": {MaxRequestToolSchemaRefs, 1}, "expanded": {MaxRequestToolSchemaExpandedNodes, cost.expandedNodes}, "output": {MaxRequestToolSchemaOutputBytes, cost.outputBytes}} {
			t.Run(fmt.Sprintf("%s/%d", name, delta), func(t *testing.T) {
				var b ToolSchemaBudget
				used := pair[0] - pair[1] + delta
				s := schema
				switch name {
				case "bytes":
					b.metrics.bytes = used
				case "nodes":
					b.metrics.nodes = used
				case "refs":
					b.metrics.refs = used
					s, _ = NewToolSchema([]byte(`{"$defs":{"a":{}},"$ref":"#/$defs/a"}`))
				case "expanded":
					b.metrics.expandedNodes = used
				case "output":
					b.metrics.outputBytes = used
				}
				assertSchemaThreshold(t, b.Add(0, s), delta, "schema_request_budget")
			})
		}
		var b ToolSchemaBudget
		assertSchemaThreshold(t, b.Add(MaxRequestTools-1+delta, schema), delta, "schema_request_budget")
	}
}
func assertSchemaThreshold(t *testing.T, err error, delta int, rule string) {
	t.Helper()
	if delta <= 0 && err != nil {
		t.Fatalf("at/below cap rejected: %v (%s)", err, ToolSchemaRule(err))
	}
	if delta > 0 && ToolSchemaRule(err) != rule {
		t.Fatalf("above cap rule=%q want %q", ToolSchemaRule(err), rule)
	}
}

func FuzzToolSchemaStructuralValidation(f *testing.F) {
	for _, seed := range []string{`{}`, `{"type":"object","properties":{"type":true}}`, `{"$defs":{"x":{"type":"string"}},"properties":{"x":{"$ref":"#/$defs/x"}}}`, `{"$ref":"#"}`, `{"required":[]}`, `{"x":[[[0]]]}`, `{"$defs":{"s":{"type":"string","$defs":{}}},"$ref":"#/$defs/s"}`, `{"$defs":{"s":false},"$ref":"#/$defs/s"}`, `{"type":"object","$defs":{"req":{"required":["a"]}},"$ref":"#/$defs/req","properties":{"a":{"type":"string"}}}`, `{"properties":{"a":{"items":{"$ref":"#/properties/a"}}}}`} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		schema, err := NewToolSchema(raw)
		if err != nil {
			return
		}
		if err := schema.Validate(); err != nil {
			t.Fatal("constructor/validator disagreement")
		}
		first := schema.JSON()
		first[0] = '!'
		if schema.JSON()[0] != '{' {
			t.Fatal("mutable schema")
		}
	})
}

func TestToolSchemaSharedExpansionRootAndCycles(t *testing.T) {
	for _, raw := range []string{
		`{"$defs":{"s":{"type":"string","$defs":{}}},"$ref":"#/$defs/s"}`,
		`{"$defs":{"s":false},"$ref":"#/$defs/s"}`,
		`{"allOf":[{}, {"allOf":[{"type":"string"}]}]}`,
		`{"allOf":[false]}`,
		`{"allOf":[true]}`,
	} {
		_, err := NewToolSchema([]byte(raw))
		if ToolSchemaRule(err) != "schema_root_not_object" {
			t.Fatalf("root rule=%q", ToolSchemaRule(err))
		}
	}
	for _, raw := range []string{
		`{"$ref":"#"}`,
		`{"properties":{"a":{"properties":{"b":{"$ref":"#/properties/a"}}}}}`,
		`{"properties":{"a/b~c":{"items":{"$ref":"#/properties/a~1b~0c"}}}}`,
		`{"properties":{"a b":{"items":{"$ref":"#/properties/a%20b"}}}}`,
		`{"allOf":[{"properties":{"x":{"$ref":"#/allOf/0"}}}]}`,
		`{"properties":{"x":{"$ref":"#/properties"}}}`,
		`{"$defs":{"x":{"$ref":"#/$defs"}}}`,
	} {
		_, err := NewToolSchema([]byte(raw))
		if ToolSchemaRule(err) != "schema_ref_cycle" {
			t.Fatalf("cycle rule=%q", ToolSchemaRule(err))
		}
	}
	// A back-edge must win over the next reference/depth/expansion charge.
	root := map[string]any{"$ref": "#"}
	metrics := schemaMetrics{refs: MaxToolSchemaRefs, expandedNodes: MaxToolSchemaExpandedNodes, outputBytes: MaxToolSchemaOutputBytes}
	analyzer := schemaAnalyzer{root: root, metrics: &metrics, stack: map[string]bool{"": true}}
	if _, err := analyzer.walk(root, MaxToolSchemaDepth+1, true, "", true); ToolSchemaRule(err) != "schema_ref_cycle" {
		t.Fatal("cycle lost to a resource limit")
	}
}

func TestToolSchemaExpandedTreeOwnership(t *testing.T) {
	raw := []byte(`{"$defs":{"s":{"type":"object"}},"$ref":"#/$defs/s","default":{"empty":[]}}`)
	schema, err := NewToolSchema(raw)
	if err != nil {
		t.Fatal(err)
	}
	tree, err := ExpandToolSchema(schema.JSON())
	if err != nil {
		t.Fatal(err)
	}
	tree.Value.(map[string]any)["type"] = "string"
	for _, origin := range tree.RootSchemas {
		origin["$schema"] = "mutated-root-origin"
	}
	tree, err = ExpandToolSchema(schema.JSON())
	if err != nil {
		t.Fatal(err)
	}
	if tree.Value.(map[string]any)["type"] != "object" || schema.Validate() != nil {
		t.Fatal("expanded tree aliases schema state")
	}
}

func TestToolSchemaExecutionFailureClosedMetadata(t *testing.T) {
	name, _ := ParseToolName("lookup")
	for _, cause := range []error{schemaError("schema_ref_cycle"), fmt.Errorf("SENTINEL_RAW_CAUSE"), ToolSchemaError{rule: "SENTINEL_RULE"}} {
		failure := NewToolSchemaExecutionFailure(2, name, cause)
		index, gotName, rule, present := failure.ToolSchemaRejection()
		if !present || failure.Validate() != nil || index != 2 || gotName != "lookup" || !validToolSchemaRule(rule) {
			t.Fatal("invalid safe metadata")
		}
		if strings.Contains(rule, "SENTINEL") {
			t.Fatal("cause leaked")
		}
	}
	failure := NewToolSchemaExecutionFailure(-1, name, schemaError("schema_ref_cycle"))
	if _, _, _, present := failure.ToolSchemaRejection(); present {
		t.Fatal("invalid index published")
	}
}

func TestToolSchemaCachedValidationAndBudgetParity(t *testing.T) {
	padded := []byte("  { \"type\" : \"object\" , \"properties\" : { \"city\" : { \"type\" : \"string\" } } }  ")
	schema, err := NewToolSchema(padded)
	if err != nil {
		t.Fatalf("NewToolSchema() error = %v", err)
	}
	_, _, compactMetrics, err := inspectToolSchema(schema.JSON())
	if err != nil {
		t.Fatalf("inspectToolSchema(compact) error = %v", err)
	}
	if schema.metrics != compactMetrics {
		t.Fatalf("cached metrics = %+v, want compact parity %+v", schema.metrics, compactMetrics)
	}

	cloned := cloneToolSchema(schema)
	if !cloned.valid || cloned.metrics != schema.metrics {
		t.Fatalf("cloneToolSchema dropped cached state: %+v", cloned)
	}
	clonedBytes := cloned.JSON()
	clonedBytes[0] = '['
	if cloned.Validate() != nil || schema.Validate() != nil {
		t.Fatal("JSON() mutation affected cloned or original schema")
	}

	if allocs := testing.AllocsPerRun(100, func() {
		if err := schema.Validate(); err != nil {
			t.Fatalf("Validate() error = %v", err)
		}
		var budget ToolSchemaBudget
		if err := budget.Add(0, cloned); err != nil {
			t.Fatalf("Add() error = %v", err)
		}
	}); allocs != 0 {
		t.Fatalf("cached schema Validate/Add allocs = %v, want 0", allocs)
	}

	for _, tc := range []struct {
		name   string
		schema ToolSchema
	}{
		{"zero_value", ToolSchema{}},
		{"unconstructed_valid_json", ToolSchema{value: []byte(`{"type":"object"}`)}},
		{"unconstructed_invalid_json", ToolSchema{value: []byte(`{"x":`)}},
		{"valid_flag_with_missing_metrics", ToolSchema{value: []byte(`{}`), valid: true}},
		{"valid_flag_with_mismatched_bytes", ToolSchema{value: []byte(`{}`), valid: true, metrics: schemaMetrics{bytes: 99, nodes: 1, expandedNodes: 1, outputBytes: 2}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.schema.Validate(); ToolSchemaRule(err) != "schema_invalid_json" {
				t.Fatalf("Validate() rule = %q, want schema_invalid_json", ToolSchemaRule(err))
			}
			var budget ToolSchemaBudget
			if err := budget.Add(0, tc.schema); ToolSchemaRule(err) != "schema_invalid_json" {
				t.Fatalf("Add(0) rule = %q, want schema_invalid_json", ToolSchemaRule(err))
			}
			if err := budget.Add(MaxRequestTools, tc.schema); ToolSchemaRule(err) != "schema_request_budget" {
				t.Fatalf("Add(MaxRequestTools) rule = %q, want schema_request_budget", ToolSchemaRule(err))
			}
		})
	}
}

func TestValidateSchemaStructurePrecedenceAndBudget(t *testing.T) {
	// Escaped HTML characters expand 6x under json.Marshal, triggering the
	// output byte budget during structural validation before $ref resolution.
	amplified := `{"$ref":"https://SENTINEL_REF/target","default":"` + strings.Repeat("<", 200000) + `"}`
	_, err := NewToolSchema([]byte(amplified))
	if ToolSchemaRule(err) != "schema_expansion_limit" {
		t.Fatalf("amplified output + unresolved ref rule = %q, want schema_expansion_limit", ToolSchemaRule(err))
	}
	if strings.Contains(err.Error(), "SENTINEL") {
		t.Fatal("error leaked sentinel")
	}

	for _, tc := range []struct {
		name string
		raw  string
	}{
		{"malformed_property_with_unresolved_ref", `{"$ref":"https://SENTINEL_REF/target","properties":{"bad":"not-a-schema"}}`},
		{"malformed_dependencies_with_unresolved_ref", `{"$ref":"https://SENTINEL_REF/target","dependencies":{"a":["dup","dup"]}}`},
		{"malformed_anyOf_with_unresolved_ref", `{"$ref":"https://SENTINEL_REF/target","anyOf":[]}`},
		{"malformed_tuple_items_with_unresolved_ref", `{"$ref":"https://SENTINEL_REF/target","items":[null]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewToolSchema([]byte(tc.raw))
			if ToolSchemaRule(err) != "schema_invalid_structure" {
				t.Fatalf("rule = %q, want schema_invalid_structure", ToolSchemaRule(err))
			}
			if strings.Contains(err.Error(), "SENTINEL") {
				t.Fatal("error leaked sentinel")
			}
		})
	}
}
