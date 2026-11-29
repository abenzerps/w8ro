package googlegemini

import (
	"encoding/json"
	"sort"
	"strings"

	"github.com/abenzerps/w8ro/internal/app"
)

// projectGoogleToolSchema applies the normalized Personal tool schema preparations.
// Literal data is never walked as a schema. Core retains the original JSON.
func projectGoogleToolSchema(value []byte) (json.RawMessage, error) {
	expanded, err := app.ExpandToolSchema(value)
	if err != nil {
		return nil, err
	}
	// Root origin survives synthetic allOf wrapping. Preparation must remove
	// root dialects from those nodes without touching actual child dialects.
	for _, root := range expanded.RootSchemas {
		delete(root, "$schema")
	}
	result, err := normalizeGoogleSchema(expanded.Value, true)
	if err != nil {
		return nil, err
	}

	encoded, err := json.Marshal(result)
	if err != nil || len(encoded) > app.MaxToolSchemaOutputBytes {
		return nil, app.ToolSchemaProjectionError()
	}
	return encoded, nil
}

func googleSchemaKeys(v map[string]any) []string {
	keys := make([]string, 0, len(v))
	for k := range v {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
func normalizeGoogleSchema(value any, root bool) (any, error) {
	if b, ok := value.(bool); ok {
		if b {
			return map[string]any{}, nil
		}
		return false, nil
	}
	v, ok := value.(map[string]any)
	if !ok {
		return nil, app.ToolSchemaProjectionError()
	}
	result := make(map[string]any, len(v))
	for _, key := range googleSchemaKeys(v) {
		member := v[key]
		switch key {
		case "$schema":
			if !root {
				result[key] = member
			}
		case "$defs", "definitions":
			continue
		case "properties", "patternProperties", "dependentSchemas", "dependencies":
			m, ok := member.(map[string]any)
			if !ok {
				return nil, app.ToolSchemaProjectionError()
			}
			out := make(map[string]any, len(m))
			for _, name := range googleSchemaKeys(m) {
				child := m[name]
				if key == "dependencies" {
					if _, ok := child.([]any); ok {
						out[name] = child
						continue
					}
				}
				normalized, err := normalizeGoogleSchema(child, false)
				if err != nil {
					return nil, err
				}
				out[name] = normalized
			}
			result[key] = out
		case "allOf", "anyOf", "oneOf", "prefixItems":
			values, ok := member.([]any)
			if !ok {
				return nil, app.ToolSchemaProjectionError()
			}
			out := make([]any, len(values))
			for i, child := range values {
				normalized, err := normalizeGoogleSchema(child, false)
				if err != nil {
					return nil, err
				}
				out[i] = normalized
			}
			result[key] = out
		case "items":
			if values, ok := member.([]any); ok {
				out := make([]any, len(values))
				for i, child := range values {
					normalized, err := normalizeGoogleSchema(child, false)
					if err != nil {
						return nil, err
					}
					out[i] = normalized
				}
				result[key] = out
			} else {
				normalized, err := normalizeGoogleSchema(member, false)
				if err != nil {
					return nil, err
				}
				result[key] = normalized
			}
		case "additionalProperties", "unevaluatedProperties", "propertyNames", "contains", "not", "if", "then", "else", "additionalItems", "unevaluatedItems", "contentSchema":
			normalized, err := normalizeGoogleSchema(member, false)
			if err != nil {
				return nil, err
			}
			result[key] = normalized
		case "type":
			switch v := member.(type) {
			case string:
				result[key] = strings.ToLower(v)
			case []any:
				out := make([]any, len(v))
				for i, x := range v {
					text, ok := x.(string)
					if !ok {
						return nil, app.ToolSchemaProjectionError()
					}
					out[i] = strings.ToLower(text)
				}
				result[key] = out
			}
		default:
			result[key] = member
		}
	}

	if err := filterGoogleRequired(result); err != nil {
		return nil, err
	}
	return result, nil
}

func filterGoogleRequired(result map[string]any) error {
	if raw, ok := result["required"].([]any); ok {
		props, _ := result["properties"].(map[string]any)
		filtered := make([]any, 0, len(raw))
		for _, name := range raw {
			key, ok := name.(string)
			if !ok {
				return app.ToolSchemaProjectionError()
			}
			if _, exists := props[key]; exists {
				filtered = append(filtered, name)
			}
		}
		if len(filtered) == 0 {
			delete(result, "required")
		} else {
			result["required"] = filtered
		}
	}
	return nil
}
