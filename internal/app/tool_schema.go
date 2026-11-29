package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	MaxToolSchemaBytes                = 262144
	MaxToolSchemaDepth                = 64
	MaxToolSchemaNodes                = 16384
	MaxToolSchemaRefs                 = 256
	MaxToolSchemaExpandedNodes        = 65536
	MaxToolSchemaOutputBytes          = 1048576
	MaxRequestTools                   = 512
	MaxRequestToolSchemaBytes         = 4194304
	MaxRequestToolSchemaNodes         = 262144
	MaxRequestToolSchemaRefs          = 2048
	MaxRequestToolSchemaExpandedNodes = 262144
	MaxRequestToolSchemaOutputBytes   = 8388608
)

// ToolSchema retains strict JSON bytes. Validation never rewrites the schema.
type ToolSchema struct {
	value   []byte
	valid   bool
	metrics schemaMetrics
}

// ToolSchemaError carries only a closed rule and a stable public code.
type ToolSchemaError struct {
	rule string
	code string
}

func (e ToolSchemaError) Error() string { return e.code }
func (e ToolSchemaError) Rule() string  { return e.rule }
func ToolSchemaRule(err error) string {
	var e ToolSchemaError
	if errors.As(err, &e) {
		return e.rule
	}
	return ""
}
func schemaError(rule string) error {
	code := "unsupported_tool_schema"
	switch rule {
	case "schema_invalid_json", "schema_invalid_structure", "schema_root_not_object":
		code = "invalid_request"
	}
	return ToolSchemaError{rule: rule, code: code}
}

func validToolSchemaRule(rule string) bool {
	switch rule {
	case "schema_invalid_json", "schema_invalid_structure", "schema_root_not_object", "schema_too_large", "schema_too_deep", "schema_too_many_nodes", "schema_ref_unresolved", "schema_ref_cycle", "schema_ref_limit", "schema_expansion_limit", "schema_request_budget":
		return true
	}
	return false
}

// ToolSchemaProjectionError is the closed fallback for an unexpected failure
// while preparing an already admitted schema. It carries no raw cause.
func ToolSchemaProjectionError() error { return schemaError("schema_expansion_limit") }

// NewToolSchemaExecutionFailure preserves safe schema metadata across an
// executor boundary. Schema preparation is always a local unsupported request.
func NewToolSchemaExecutionFailure(index int, name ToolName, cause error) ExecutionFailure {
	rule := ToolSchemaRule(cause)
	if !validToolSchemaRule(rule) {
		rule = "schema_expansion_limit"
	}
	if name.Validate() != nil {
		name = ToolName{}
	}
	return ExecutionFailure{fact: ExecutionFailureInvalidRequest, present: true,
		schemaPresent: true, schemaIndex: index, schemaName: name, schemaRule: rule}
}

func (failure ExecutionFailure) ToolSchemaRejection() (index int, name, rule string, present bool) {
	if failure.Validate() != nil || !failure.schemaPresent {
		return 0, "", "", false
	}
	return failure.schemaIndex, failure.schemaName.String(), failure.schemaRule, true
}

func IsUnsupportedToolSchema(err error) bool {
	return err != nil && ToolSchemaRule(err) != "" && err.Error() == "unsupported_tool_schema"
}

func NewToolSchema(value []byte) (ToolSchema, error) {
	_, compact, metrics, err := inspectToolSchema(value)
	if err != nil {
		return ToolSchema{}, err
	}
	metrics.bytes = len(compact)
	return ToolSchema{value: compact, valid: true, metrics: metrics}, nil
}

// ExpandedToolSchema owns the expanded tree and its root-origin schema nodes.
// RootSchemas includes reference targets and sibling nodes moved beneath a
// synthetic conjunction, but excludes genuine child schemas.
type ExpandedToolSchema struct {
	Value       any
	RootSchemas []map[string]any
}

// ExpandToolSchema returns a caller-owned expanded tree using the same
// structural, reference, root and resource checks as NewToolSchema.
// JSON number spellings are retained; no provider normalization is applied.
func ExpandToolSchema(value []byte) (*ExpandedToolSchema, error) {
	expanded, _, _, err := inspectToolSchema(value)
	return expanded, err
}
func (s ToolSchema) JSON() []byte { return bytes.Clone(s.value) }
func (s ToolSchema) Validate() error {
	if !s.valid || len(s.value) == 0 ||
		s.metrics.bytes != len(s.value) ||
		s.metrics.nodes <= 0 ||
		s.metrics.expandedNodes <= 0 ||
		s.metrics.outputBytes <= 0 {
		return schemaError("schema_invalid_json")
	}
	return nil
}

type schemaMetrics struct{ bytes, nodes, refs, expandedNodes, outputBytes int }

// ToolSchemaBudget enforces request totals independently of the HTTP adapter.
type ToolSchemaBudget struct{ metrics schemaMetrics }

func (b *ToolSchemaBudget) Add(index int, schema ToolSchema) error {
	if index >= MaxRequestTools {
		return schemaError("schema_request_budget")
	}
	if err := schema.Validate(); err != nil {
		return err
	}
	m := schema.metrics
	b.metrics.bytes += m.bytes
	b.metrics.nodes += m.nodes
	b.metrics.refs += m.refs
	b.metrics.expandedNodes += m.expandedNodes
	b.metrics.outputBytes += m.outputBytes
	if b.metrics.bytes > MaxRequestToolSchemaBytes || b.metrics.nodes > MaxRequestToolSchemaNodes || b.metrics.refs > MaxRequestToolSchemaRefs || b.metrics.expandedNodes > MaxRequestToolSchemaExpandedNodes || b.metrics.outputBytes > MaxRequestToolSchemaOutputBytes {
		return schemaError("schema_request_budget")
	}
	return nil
}

func inspectToolSchema(value []byte) (*ExpandedToolSchema, []byte, schemaMetrics, error) {
	m := schemaMetrics{bytes: len(value)}
	if len(value) > MaxToolSchemaBytes {
		return nil, nil, m, schemaError("schema_too_large")
	}
	if !validToolSchemaUnicode(value) {
		return nil, nil, m, schemaError("schema_invalid_json")
	}
	// Bound tokens before the recursive strict decoder allocates containers.
	if err := scanToolSchemaJSON(value); err != nil {
		return nil, nil, m, err
	}

	decoded, compact, err := decodeStrictJSON(value)
	if err != nil {
		return nil, nil, m, schemaError("schema_invalid_json")
	}
	if err = countSchemaInput(decoded, 1, &m); err != nil {
		return nil, nil, m, err
	}
	root, ok := decoded.(map[string]any)
	if !ok {
		return nil, nil, m, schemaError("schema_root_not_object")
	}
	if raw, exists := root["type"]; exists {
		name, ok := raw.(string)
		if !ok || !strings.EqualFold(name, "object") {
			return nil, nil, m, schemaError("schema_root_not_object")
		}
	}
	// Malformed schema structure takes precedence over an unsupported ref in
	// another branch; reference resolution must not hide a malformed sibling.
	if err := validateSchemaStructure(root); err != nil {
		return nil, nil, m, err
	}
	a := schemaAnalyzer{root: root, metrics: &m, stack: make(map[string]bool)}
	expanded, walkErr := a.walk(root, 1, true, "", true)
	if walkErr != nil {
		return nil, nil, m, walkErr
	}
	if err := checkExpandedSchemaDepth(expanded, 1); err != nil {
		return nil, nil, m, err
	}
	if err := validateExpandedToolSchemaRoot(expanded); err != nil {
		return nil, nil, m, err
	}
	return &ExpandedToolSchema{Value: expanded, RootSchemas: a.rootSchemas}, compact, m, nil
}

func validateExpandedToolSchemaRoot(value any) error {
	object, ok := value.(map[string]any)
	if !ok {
		return schemaError("schema_root_not_object")
	}
	if raw, present := object["type"]; present {
		name, ok := raw.(string)
		if !ok || !strings.EqualFold(name, "object") {
			return schemaError("schema_root_not_object")
		}
	}
	if branches, ok := object["allOf"].([]any); ok {
		for _, branch := range branches {
			if err := validateExpandedToolSchemaRoot(branch); err != nil {
				return err
			}
		}
	}
	return nil
}

func countSchemaInput(value any, depth int, m *schemaMetrics) error {
	if depth > MaxToolSchemaDepth {
		return schemaError("schema_too_deep")
	}
	m.nodes++
	if m.nodes > MaxToolSchemaNodes {
		return schemaError("schema_too_many_nodes")
	}
	switch v := value.(type) {
	case map[string]any:
		for _, k := range schemaKeys(v) {
			if err := countSchemaInput(v[k], depth+1, m); err != nil {
				return err
			}
		}
	case []any:
		for _, child := range v {
			if err := countSchemaInput(child, depth+1, m); err != nil {
				return err
			}
		}
	}
	return nil
}
func schemaKeys(v map[string]any) []string {
	keys := make([]string, 0, len(v))
	for k := range v {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// schemaChildKind distinguishes schema positions from literal annotation data.
// 1=single schema, 2=schema array, 3=schema map, 4=legacy dependencies.
func schemaChildKind(key string) int {
	switch key {
	case "additionalProperties", "unevaluatedProperties", "propertyNames", "contains", "not", "if", "then", "else", "additionalItems", "unevaluatedItems", "contentSchema":
		return 1
	case "allOf", "anyOf", "oneOf", "prefixItems":
		return 2
	case "properties", "patternProperties", "$defs", "definitions", "dependentSchemas":
		return 3
	case "dependencies":
		return 4
	case "items":
		return 5
	}
	return 0
}

type schemaAnalyzer struct {
	rootSchemas []map[string]any
	root        map[string]any
	metrics     *schemaMetrics
	stack       map[string]bool
}

func chargeSchemaMetrics(value any, depth int, metrics *schemaMetrics) error {
	if depth > MaxToolSchemaDepth {
		return schemaError("schema_too_deep")
	}
	metrics.expandedNodes++
	if metrics.expandedNodes > MaxToolSchemaExpandedNodes {
		return schemaError("schema_expansion_limit")
	}
	var size int
	switch v := value.(type) {
	case map[string]any:
		size = 2
		for k := range v {
			encoded, _ := json.Marshal(k)
			size += len(encoded) + 2
		}
	case []any:
		size = 2 + len(v)
	default:
		encoded, _ := json.Marshal(value)
		size = len(encoded)
	}
	metrics.outputBytes += size
	if metrics.outputBytes > MaxToolSchemaOutputBytes {
		return schemaError("schema_expansion_limit")
	}
	return nil
}

func validateSchemaStructure(root map[string]any) error {
	var metrics schemaMetrics
	return validateSchemaStructureNode(root, 1, true, &metrics)
}

func validateSchemaStructureNode(value any, depth int, schema bool, metrics *schemaMetrics) error {
	if err := chargeSchemaMetrics(value, depth, metrics); err != nil {
		return err
	}
	if !schema {
		return validateSchemaStructureLiteral(value, depth, metrics)
	}
	if _, ok := value.(bool); ok {
		return nil
	}
	object, ok := value.(map[string]any)
	if !ok {
		return schemaError("schema_invalid_structure")
	}
	if err := validateSchemaShape(object); err != nil {
		return err
	}
	for _, key := range schemaKeys(object) {
		if key == "$ref" {
			continue
		}
		if err := validateSchemaStructureMember(key, object[key], depth+1, metrics); err != nil {
			return err
		}
	}
	return nil
}

func validateSchemaStructureLiteral(value any, depth int, metrics *schemaMetrics) error {
	switch v := value.(type) {
	case map[string]any:
		for _, key := range schemaKeys(v) {
			if err := validateSchemaStructureNode(v[key], depth+1, false, metrics); err != nil {
				return err
			}
		}
	case []any:
		for _, child := range v {
			if err := validateSchemaStructureNode(child, depth+1, false, metrics); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateSchemaStructureMember(key string, member any, depth int, metrics *schemaMetrics) error {
	kind := schemaChildKind(key)
	if kind == 5 {
		kind = 1
		if _, tuple := member.([]any); tuple {
			kind = 2
		}
	}
	switch kind {
	case 1:
		return validateSchemaStructureNode(member, depth, true, metrics)
	case 2, 3, 4:
		return validateSchemaStructureChildren(member, depth, kind, metrics)
	default:
		return validateSchemaStructureNode(member, depth, false, metrics)
	}
}

func validateSchemaStructureChildren(value any, depth int, kind int, metrics *schemaMetrics) error {
	if err := chargeSchemaMetrics(value, depth, metrics); err != nil {
		return err
	}
	if kind == 2 {
		values, ok := value.([]any)
		if !ok || len(values) == 0 {
			return schemaError("schema_invalid_structure")
		}
		for _, child := range values {
			if err := validateSchemaStructureNode(child, depth+1, true, metrics); err != nil {
				return err
			}
		}
		return nil
	}
	values, ok := value.(map[string]any)
	if !ok {
		return schemaError("schema_invalid_structure")
	}
	for _, key := range schemaKeys(values) {
		child := values[key]
		isSchema := true
		if kind == 4 {
			if list, ok := child.([]any); ok {
				if !schemaStringArray(list, false) {
					return schemaError("schema_invalid_structure")
				}
				isSchema = false
			}
		}
		if err := validateSchemaStructureNode(child, depth+1, isSchema, metrics); err != nil {
			return err
		}
	}
	return nil
}

func (a *schemaAnalyzer) charge(value any, depth int) error {
	return chargeSchemaMetrics(value, depth, a.metrics)
}
func schemaPointerChild(path, key string) string {
	return path + "/" + strings.ReplaceAll(strings.ReplaceAll(key, "~", "~0"), "/", "~1")
}

func (a *schemaAnalyzer) walk(value any, depth int, schema bool, path string, rootOrigin bool) (any, error) {
	// Track source locations, including the root and ordinary schema ancestors,
	// before charging budgets. A back-edge is a cycle, not amplification.
	if schema {
		if a.stack[path] {
			return nil, schemaError("schema_ref_cycle")
		}
		a.stack[path] = true
		defer delete(a.stack, path)
	}
	if err := a.charge(value, depth); err != nil {
		return nil, err
	}
	if !schema {
		return a.copySchemaLiteral(value, depth, path)
	}

	if _, ok := value.(bool); ok {
		return value, nil
	}
	object, ok := value.(map[string]any)
	if !ok {
		return nil, schemaError("schema_invalid_structure")
	}
	if err := validateSchemaShape(object); err != nil {
		return nil, err
	}
	target, err := a.walkSchemaReference(object, depth, rootOrigin)
	if err != nil {
		return nil, err
	}
	shape := make(map[string]any, len(object))
	for _, key := range schemaKeys(object) {
		if key == "$ref" {
			continue
		}
		child, err := a.walkSchemaMember(key, object[key], depth+1, schemaPointerChild(path, key))
		if err != nil {
			return nil, err
		}
		shape[key] = child
	}
	if rootOrigin {
		a.rootSchemas = append(a.rootSchemas, shape)
	}
	return a.mergeSchemaReference(target, shape)
}

func (a *schemaAnalyzer) copySchemaLiteral(value any, depth int, path string) (any, error) {
	switch v := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for _, key := range schemaKeys(v) {
			child, err := a.walk(v[key], depth+1, false, schemaPointerChild(path, key), false)
			if err != nil {
				return nil, err
			}
			out[key] = child
		}
		return out, nil
	case []any:
		// The strict decoder represents [] as a nil slice. Preserve its JSON
		// array kind in the caller-owned tree rather than marshaling it as null.
		out := make([]any, len(v))
		for index, child := range v {
			copied, err := a.walk(child, depth+1, false, schemaPointerChild(path, strconv.Itoa(index)), false)
			if err != nil {
				return nil, err
			}
			out[index] = copied
		}
		return out, nil
	}
	return value, nil
}

func (a *schemaAnalyzer) walkSchemaReference(object map[string]any, depth int, rootOrigin bool) (any, error) {
	raw, present := object["$ref"]
	if !present {
		return nil, nil
	}
	ref, ok := raw.(string)
	if !ok {
		return nil, schemaError("schema_invalid_structure")
	}
	node, targetPath, err := resolveSchemaRef(a.root, ref)
	if err != nil {
		return nil, err
	}
	if a.stack[targetPath] {
		return nil, schemaError("schema_ref_cycle")
	}
	a.metrics.refs++
	if a.metrics.refs > MaxToolSchemaRefs {
		return nil, schemaError("schema_ref_limit")
	}
	return a.walk(node, depth, true, targetPath, rootOrigin)
}

func (a *schemaAnalyzer) walkSchemaMember(key string, member any, depth int, path string) (any, error) {
	kind := schemaChildKind(key)
	if kind == 5 {
		kind = 1
		if _, tuple := member.([]any); tuple {
			kind = 2
		}
	}
	switch kind {
	case 1:
		return a.walk(member, depth, true, path, false)
	case 2, 3, 4:
		return a.children(member, depth, path, kind)
	default:
		return a.walk(member, depth, false, path, false)
	}
}

func (a *schemaAnalyzer) mergeSchemaReference(target any, shape map[string]any) (any, error) {
	// Reference bookkeeping is not a constraint collision. Keep it in the
	// transient tree for validation/accounting; the provider removes definitions.
	if target != nil {
		if boolean, ok := target.(bool); ok {
			if !boolean {
				return false, nil
			}
			target = map[string]any{}
		}
		m := target.(map[string]any)
		for _, key := range []string{"$defs", "definitions", "$schema"} {
			if _, present := shape[key]; present {
				delete(m, key)
			}
		}
		if schemaConstraintCollision(m, shape) {
			a.metrics.expandedNodes += 3
			a.metrics.outputBytes += 14
			shape = map[string]any{"allOf": []any{m, shape}}
		} else {
			mergeSchemaRequired(m, shape)
			for key, member := range m {
				shape[key] = member
			}
		}
	}

	if a.metrics.expandedNodes > MaxToolSchemaExpandedNodes || a.metrics.outputBytes > MaxToolSchemaOutputBytes {
		return nil, schemaError("schema_expansion_limit")
	}
	return shape, nil
}

func schemaConstraintCollision(target, shape map[string]any) bool {
	for key := range shape {
		// required is merged only if the result can remain a single node.
		if key != "required" {
			if _, present := target[key]; present {
				return true
			}
		}
	}
	return false
}

func mergeSchemaRequired(target, shape map[string]any) {
	left, leftOK := target["required"].([]any)
	right, rightOK := shape["required"].([]any)
	if !leftOK || !rightOK {
		return
	}
	union := append([]any(nil), left...)
	seen := make(map[string]bool, len(left)+len(right))
	for _, name := range left {
		seen[name.(string)] = true
	}
	for _, name := range right {
		if !seen[name.(string)] {
			union = append(union, name)
			seen[name.(string)] = true
		}
	}
	delete(target, "required")
	shape["required"] = union
}

// Schema-valued maps and arrays are source ancestors too, even though the
// containers themselves are not schema nodes (for example #/properties).
func (a *schemaAnalyzer) children(value any, depth int, path string, kind int) (any, error) {
	if a.stack[path] {
		return nil, schemaError("schema_ref_cycle")
	}
	a.stack[path] = true
	defer delete(a.stack, path)
	if err := a.charge(value, depth); err != nil {
		return nil, err
	}
	if kind == 2 {
		values, ok := value.([]any)
		if !ok || len(values) == 0 {
			return nil, schemaError("schema_invalid_structure")
		}
		out := make([]any, len(values))
		for i, child := range values {
			expanded, err := a.walk(child, depth+1, true, schemaPointerChild(path, strconv.Itoa(i)), false)
			if err != nil {
				return nil, err
			}
			out[i] = expanded
		}
		return out, nil
	}
	values, ok := value.(map[string]any)
	if !ok {
		return nil, schemaError("schema_invalid_structure")
	}
	out := make(map[string]any, len(values))
	for _, key := range schemaKeys(values) {
		child := values[key]
		isSchema := true
		if kind == 4 {
			if list, ok := child.([]any); ok {
				if !schemaStringArray(list, false) {
					return nil, schemaError("schema_invalid_structure")
				}
				isSchema = false
			}
		}
		expanded, err := a.walk(child, depth+1, isSchema, schemaPointerChild(path, key), false)
		if err != nil {
			return nil, err
		}
		out[key] = expanded
	}
	return out, nil
}

func schemaStringArray(v []any, empty bool) bool {
	if !empty && len(v) == 0 {
		return false
	}
	seen := map[string]bool{}
	for _, x := range v {
		s, ok := x.(string)
		if !ok || seen[s] {
			return false
		}
		seen[s] = true
	}
	return true
}
func validateSchemaShape(v map[string]any) error {
	for _, key := range schemaKeys(v) {
		if !validSchemaKeywordShape(key, v[key]) {
			return schemaError("schema_invalid_structure")
		}
	}
	return nil
}

func validSchemaKeywordShape(key string, value any) bool {
	switch key {
	case "type":
		return validSchemaType(value)
	case "required":
		values, ok := value.([]any)
		return ok && schemaStringArray(values, true)
	case "$schema":
		text, ok := value.(string)
		return ok && text != ""
	case "$ref", "$id", "$anchor", "$dynamicAnchor", "$dynamicRef", "description", "title", "format", "pattern", "$comment":
		_, ok := value.(string)
		return ok
	case "enum":
		return validSchemaEnum(value)
	case "minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum", "multipleOf":
		number, ok := value.(json.Number)
		return ok && (key != "multipleOf" || positiveSchemaNumber(number.String()))
	case "minItems", "maxItems", "minLength", "maxLength", "minProperties", "maxProperties", "minContains", "maxContains":
		number, ok := value.(json.Number)
		return ok && nonnegativeSchemaInteger(number.String())
	case "uniqueItems", "readOnly", "writeOnly", "deprecated":
		_, ok := value.(bool)
		return ok
	case "dependentRequired":
		return validSchemaDependentRequired(value)
	}
	return true
}

func validSchemaType(value any) bool {
	values, ok := value.([]any)
	if !ok {
		return validSchemaTypeName(value)
	}
	if len(values) == 0 {
		return false
	}
	seen := map[string]bool{}
	for _, item := range values {
		if !validSchemaTypeName(item) {
			return false
		}
		name := strings.ToLower(item.(string))
		if seen[name] {
			return false
		}
		seen[name] = true
	}
	return true
}

func validSchemaTypeName(value any) bool {
	name, ok := value.(string)
	if !ok {
		return false
	}
	switch strings.ToLower(name) {
	case "object", "array", "string", "integer", "number", "boolean", "null":
		return true
	}
	return false
}

func validSchemaEnum(value any) bool {
	values, ok := value.([]any)
	if !ok || len(values) == 0 {
		return false
	}
	seen := map[string]bool{}
	for _, item := range values {
		encoded, _ := json.Marshal(item)
		if seen[string(encoded)] {
			return false
		}
		seen[string(encoded)] = true
	}
	return true
}

func validSchemaDependentRequired(value any) bool {
	members, ok := value.(map[string]any)
	if !ok {
		return false
	}
	for _, member := range members {
		list, ok := member.([]any)
		if !ok || !schemaStringArray(list, true) {
			return false
		}
	}
	return true
}
func resolveSchemaRef(root map[string]any, ref string) (any, string, error) {
	if !strings.HasPrefix(ref, "#") {
		return nil, "", schemaError("schema_ref_unresolved")
	}
	pointer, err := url.PathUnescape(ref[1:])
	if err != nil || pointer != "" && !strings.HasPrefix(pointer, "/") {
		return nil, "", schemaError("schema_ref_unresolved")
	}
	var node any = root
	if pointer != "" {
		for _, part := range strings.Split(pointer[1:], "/") {
			for i := 0; i < len(part); i++ {
				if part[i] == '~' {
					if i+1 >= len(part) || (part[i+1] != '0' && part[i+1] != '1') {
						return nil, "", schemaError("schema_ref_unresolved")
					}
					i++
				}
			}
			part = strings.ReplaceAll(strings.ReplaceAll(part, "~1", "/"), "~0", "~")
			switch v := node.(type) {
			case map[string]any:
				var ok bool
				node, ok = v[part]
				if !ok {
					return nil, "", schemaError("schema_ref_unresolved")
				}
			case []any:
				i, err := strconv.Atoi(part)
				if err != nil || i < 0 || i >= len(v) || strconv.Itoa(i) != part {
					return nil, "", schemaError("schema_ref_unresolved")
				}
				node = v[i]
			default:
				return nil, "", schemaError("schema_ref_unresolved")
			}
		}
	}
	switch node.(type) {
	case map[string]any, bool:
		return node, pointer, nil
	}
	return nil, "", schemaError("schema_ref_unresolved")
}

func scanToolSchemaJSON(value []byte) error {
	d := json.NewDecoder(bytes.NewReader(value))
	d.UseNumber()
	type frame struct{ object, key bool }
	stack := []frame{}
	nodes := 0
	for {
		token, err := d.Token()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return schemaError("schema_invalid_json")
		}
		if delim, ok := token.(json.Delim); ok && (delim == '}' || delim == ']') {
			if len(stack) == 0 {
				return schemaError("schema_invalid_json")
			}
			stack = stack[:len(stack)-1]
			continue
		}
		if len(stack) > 0 && stack[len(stack)-1].object && stack[len(stack)-1].key {
			stack[len(stack)-1].key = false
			continue
		}
		nodes++
		if nodes > MaxToolSchemaNodes {
			return schemaError("schema_too_many_nodes")
		}
		if len(stack)+1 > MaxToolSchemaDepth {
			return schemaError("schema_too_deep")
		}
		if len(stack) > 0 && stack[len(stack)-1].object {
			stack[len(stack)-1].key = true
		}
		if delim, ok := token.(json.Delim); ok {
			stack = append(stack, frame{object: delim == '{', key: delim == '{'})
		}
	}
}
func positiveSchemaNumber(s string) bool {
	if strings.HasPrefix(s, "-") {
		return false
	}
	mantissa := strings.FieldsFunc(s, func(r rune) bool { return r == 'e' || r == 'E' })[0]
	for _, r := range mantissa {
		if r >= '1' && r <= '9' {
			return true
		}
	}
	return false
}

// Check integrality without exponentiation or float conversion. In particular,
// a hostile 1e999999999 exponent cannot allocate an enormous big integer.
func nonnegativeSchemaInteger(s string) bool {
	negative := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	parts := strings.FieldsFunc(s, func(r rune) bool { return r == 'e' || r == 'E' })
	mantissa := parts[0]
	digits := strings.ReplaceAll(mantissa, ".", "")
	if strings.Trim(digits, "0") == "" {
		return true
	}
	if negative {
		return false
	}
	fraction := 0
	if dot := strings.IndexByte(mantissa, '.'); dot >= 0 {
		fraction = len(mantissa) - dot - 1
	}
	exponent := 0
	if len(parts) == 2 {
		e, err := strconv.Atoi(parts[1])
		if err != nil {
			return !strings.HasPrefix(parts[1], "-")
		}
		if e > MaxToolSchemaBytes {
			return true
		}
		if e < -MaxToolSchemaBytes {
			return false
		}
		exponent = e
	}
	needed := fraction - exponent
	if needed <= 0 {
		return true
	}
	trailing := len(digits) - len(strings.TrimRight(digits, "0"))
	return trailing >= needed
}

func checkExpandedSchemaDepth(value any, depth int) error {
	if depth > MaxToolSchemaDepth {
		return schemaError("schema_too_deep")
	}
	switch v := value.(type) {
	case map[string]any:
		for _, key := range schemaKeys(v) {
			if err := checkExpandedSchemaDepth(v[key], depth+1); err != nil {
				return err
			}
		}
	case []any:
		for _, child := range v {
			if err := checkExpandedSchemaDepth(child, depth+1); err != nil {
				return err
			}
		}
	}
	return nil
}

func validToolSchemaUnicode(value []byte) bool {
	if !utf8.Valid(value) {
		return false
	}
	inString := false
	for index := 0; index < len(value); index++ {
		switch value[index] {
		case '"':
			inString = !inString
		case '\\':
			if !inString || index+1 >= len(value) {
				continue
			}
			index++
			if value[index] != 'u' {
				continue
			}
			first, ok := decodeToolSchemaHexQuad(value, index+1)
			if !ok {
				continue
			}
			index += 4
			if first >= 0xdc00 && first <= 0xdfff {
				return false
			}
			if first < 0xd800 || first > 0xdbff {
				continue
			}
			if index+6 >= len(value) || value[index+1] != '\\' || value[index+2] != 'u' {
				return false
			}
			second, ok := decodeToolSchemaHexQuad(value, index+3)
			if !ok || second < 0xdc00 || second > 0xdfff {
				return false
			}
			index += 6
		}
	}
	return true
}

func decodeToolSchemaHexQuad(value []byte, start int) (uint16, bool) {
	if start < 0 || start+4 > len(value) {
		return 0, false
	}
	var decoded uint16
	for _, character := range value[start : start+4] {
		decoded <<= 4
		switch {
		case character >= '0' && character <= '9':
			decoded += uint16(character - '0')
		case character >= 'a' && character <= 'f':
			decoded += uint16(character-'a') + 10
		case character >= 'A' && character <= 'F':
			decoded += uint16(character-'A') + 10
		default:
			return 0, false
		}
	}
	return decoded, true
}
