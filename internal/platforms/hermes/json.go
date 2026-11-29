package hermes

import (
	"bytes"
	"encoding/json"
	"io"
)

func parseJSON(raw []byte) (*configNode, error) {
	return parseJSONWithRetention(raw, false)
}

func parseJSONForApply(raw []byte) (*configNode, error) {
	return parseJSONWithRetention(raw, true)
}

func parseJSONWithRetention(raw []byte, retainCredentials bool) (*configNode, error) {
	if !validateUTF8(raw) {
		return nil, inspectError(CodeInvalid)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	budget := &nodeBudget{}
	root, err := decodeJSONNode(decoder, budget, 0, true, retainCredentials)
	if err != nil {
		return nil, err
	}
	if root.kind != nodeMapping {
		return nil, inspectError(CodeInvalid)
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, inspectError(CodeInvalid)
	}
	return root, nil
}

func decodeJSONNode(
	decoder *json.Decoder,
	budget *nodeBudget,
	depth int,
	retain bool,
	retainCredentials bool,
) (*configNode, error) {
	if depth > maxNestingDepth {
		return nil, inspectError(CodeTooLarge)
	}
	if err := budget.take(); err != nil {
		return nil, err
	}

	token, err := decoder.Token()
	if err != nil {
		return nil, inspectError(CodeInvalid)
	}
	switch value := token.(type) {
	case nil:
		return nullNode(), nil
	case string:
		if !retain {
			return nullNode(), nil
		}
		encoded, err := json.Marshal(value)
		if err != nil {
			return nil, inspectError(CodeInvalid)
		}
		return scalarNode(encoded, scalarDoubleQuoted), nil
	case bool:
		if !retain {
			return nullNode(), nil
		}
		if value {
			return scalarNode([]byte("true"), scalarPlain), nil
		}
		return scalarNode([]byte("false"), scalarPlain), nil
	case json.Number:
		if !retain {
			return nullNode(), nil
		}
		return scalarNode([]byte(value.String()), scalarPlain), nil
	case json.Delim:
		switch value {
		case '{':
			return decodeJSONObject(decoder, budget, depth, retain, retainCredentials)
		case '[':
			return decodeJSONArray(decoder, budget, depth, retain, retainCredentials)
		default:
			return nil, inspectError(CodeInvalid)
		}
	default:
		return nil, inspectError(CodeInvalid)
	}
}

func decodeJSONObject(
	decoder *json.Decoder,
	budget *nodeBudget,
	depth int,
	retain bool,
	retainCredentials bool,
) (*configNode, error) {
	entries := make([]mappingEntry, 0)
	seen := make(map[string]struct{})
	for decoder.More() {
		memberStart := int(decoder.InputOffset())
		keyToken, keyErr := decoder.Token()
		key, ok := keyToken.(string)
		if keyErr != nil || !ok || key == "" || len(key) > maxKeyBytes {
			return nil, inspectError(CodeInvalid)
		}
		if _, duplicate := seen[key]; duplicate {
			return nil, inspectError(CodeInvalid)
		}
		seen[key] = struct{}{}
		valueOffset := int(decoder.InputOffset())
		child, childErr := decodeJSONNode(
			decoder,
			budget,
			depth+1,
			retain && (retainCredentials || !credentialField(key)),
			retainCredentials,
		)
		if childErr != nil {
			return nil, childErr
		}
		if retain {
			entries = append(entries, mappingEntry{
				key: key, value: child, spanStart: valueOffset, spanEnd: int(decoder.InputOffset()), memberStart: memberStart,
			})
		}
	}
	end, endErr := decoder.Token()
	if endErr != nil || end != json.Delim('}') {
		return nil, inspectError(CodeInvalid)
	}
	if !retain {
		return nullNode(), nil
	}
	return mappingNode(entries), nil
}

func decodeJSONArray(
	decoder *json.Decoder,
	budget *nodeBudget,
	depth int,
	retain bool,
	retainCredentials bool,
) (*configNode, error) {
	values := make([]*configNode, 0)
	for decoder.More() {
		child, childErr := decodeJSONNode(
			decoder,
			budget,
			depth+1,
			retain,
			retainCredentials,
		)
		if childErr != nil {
			return nil, childErr
		}
		if retain {
			values = append(values, child)
		}
	}
	end, endErr := decoder.Token()
	if endErr != nil || end != json.Delim(']') {
		return nil, inspectError(CodeInvalid)
	}
	if !retain {
		return nullNode(), nil
	}
	return sequenceNode(values), nil
}

func credentialField(key string) bool {
	switch key {
	case "api_key", "apiKey", "platform_key", "platform-key", "gateway_key":
		return true
	default:
		return false
	}
}
