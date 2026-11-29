package hermes

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"path/filepath"
)

type boundedEncoder struct {
	buffer bytes.Buffer
	err    error
}

func (encoder *boundedEncoder) write(value []byte) {
	if encoder.err != nil {
		return
	}
	if len(value) > maxConfigBytes-encoder.buffer.Len() {
		encoder.err = inspectError(CodeApplyUnsupported)
		return
	}
	_, encoder.err = encoder.buffer.Write(value)
}

func (encoder *boundedEncoder) writeString(value string) {
	encoder.write([]byte(value))
}

func (encoder *boundedEncoder) bytes() ([]byte, error) {
	if encoder.err != nil {
		clear(encoder.buffer.Bytes())
		return nil, encoder.err
	}
	result := bytes.Clone(encoder.buffer.Bytes())
	clear(encoder.buffer.Bytes())
	return result, nil
}

// encodeApplyDocument serializes the whole document tree. It is used only
// for JSON: YAML Apply never re-serializes the full document (see
// spliceYAMLConnect/spliceYAMLDisconnect in yaml_apply.go), so that owned
// mutation stays bounded to the owned span and unrelated YAML content never
// passes through a generic node encoder.
func encodeApplyDocument(format configFormat, root *configNode) ([]byte, error) {
	if root == nil || root.kind != nodeMapping {
		return nil, inspectError(CodeApplyUnsupported)
	}
	encoder := &boundedEncoder{}
	switch format {
	case configJSON:
		encodeJSONNode(encoder, root, 0)
		encoder.writeString("\n")
	default:
		return nil, inspectError(CodeApplyUnsupported)
	}
	return encoder.bytes()
}

func encodeQuotedBytes(encoder *boundedEncoder, value []byte) {
	encoder.writeString("\"")
	for _, item := range value {
		switch item {
		case '"', '\\':
			encoder.write([]byte{'\\', item})
		case '\b':
			encoder.writeString(`\b`)
		case '\f':
			encoder.writeString(`\f`)
		case '\n':
			encoder.writeString(`\n`)
		case '\r':
			encoder.writeString(`\r`)
		case '\t':
			encoder.writeString(`\t`)
		default:
			if item < 0x20 {
				encoder.writeString(`\u00`)
				const digits = "0123456789ABCDEF"
				encoder.write([]byte{digits[item>>4], digits[item&0x0f]})
			} else {
				encoder.write([]byte{item})
			}
		}
	}
	encoder.writeString("\"")
}

func encodeJSONNode(encoder *boundedEncoder, node *configNode, indent int) {
	if encoder.err != nil || node == nil || indent > maxNestingDepth*2 {
		if encoder.err == nil {
			encoder.err = inspectError(CodeApplyUnsupported)
		}
		return
	}
	switch node.kind {
	case nodeNull:
		encoder.writeString("null")
	case nodeScalar:
		if len(node.parts) != 0 {
			value, ok, tooLarge := node.scalarStringBounded(maxConfigBytes)
			if !ok || tooLarge {
				encoder.err = inspectError(CodeApplyUnsupported)
				return
			}
			encoded, err := json.Marshal(value)
			if err != nil {
				encoder.err = inspectError(CodeApplyUnsupported)
				return
			}
			defer clear(encoded)
			encoder.write(encoded)
			return
		}
		encoder.write(node.raw)
	case nodeMapping:
		encoder.writeString("{")
		if len(node.mapping) != 0 {
			encoder.writeString("\n")
		}
		for index, entry := range node.mapping {
			if index != 0 {
				encoder.writeString(",\n")
			}
			writeIndent(encoder, indent+2)
			encoded, err := json.Marshal(entry.key)
			if err != nil {
				encoder.err = inspectError(CodeApplyUnsupported)
				return
			}
			encoder.write(encoded)
			clear(encoded)
			encoder.writeString(": ")
			encodeJSONNode(encoder, entry.value, indent+2)
		}
		if len(node.mapping) != 0 {
			encoder.writeString("\n")
			writeIndent(encoder, indent)
		}
		encoder.writeString("}")
	case nodeSequence:
		encoder.writeString("[")
		if len(node.sequence) != 0 {
			encoder.writeString("\n")
		}
		for index, value := range node.sequence {
			if index != 0 {
				encoder.writeString(",\n")
			}
			writeIndent(encoder, indent+2)
			encodeJSONNode(encoder, value, indent+2)
		}
		if len(node.sequence) != 0 {
			encoder.writeString("\n")
			writeIndent(encoder, indent)
		}
		encoder.writeString("]")
	default:
		encoder.err = inspectError(CodeApplyUnsupported)
	}
}

func writeIndent(encoder *boundedEncoder, count int) {
	for count > 0 {
		size := count
		if size > 64 {
			size = 64
		}
		encoder.write(bytes.Repeat([]byte{' '}, size))
		count -= size
	}
}

func mutableProviders(root *configNode) (*configNode, error) {
	if root == nil || root.kind != nodeMapping {
		return nil, inspectError(CodeApplyUnsupported)
	}
	providers, exists := root.get("providers")
	if !exists || providers.kind == nodeNull {
		providers = mappingNode(nil)
		setMappingEntry(root, "providers", providers)
		return providers, nil
	}
	if providers.kind != nodeMapping {
		return nil, inspectError(CodeApplyUnsupported)
	}
	return providers, nil
}

// providersNodeForEquality is the read-only counterpart to mutableProviders:
// same absent/null/kind validation, but it never mutates root. It exists so
// the pre-splice canonical-equality check for YAML can be performed before
// any span lookup, without inserting a synthetic providers entry that would
// have no span and corrupt the subsequent splice's absent/insert dispatch.
func providersNodeForEquality(root *configNode) (*configNode, error) {
	if root == nil || root.kind != nodeMapping {
		return nil, inspectError(CodeApplyUnsupported)
	}
	providers, exists := root.get("providers")
	if !exists || providers.kind == nodeNull {
		return mappingNode(nil), nil
	}
	if providers.kind != nodeMapping {
		return nil, inspectError(CodeApplyUnsupported)
	}
	return providers, nil
}

func canonicalProviderNode(key []byte) *configNode {
	return mappingNode([]mappingEntry{
		{key: "api", value: quotedScalarNode([]byte(canonicalBaseURL()))},
		{key: "api_key", value: quotedScalarNode(key)},
		{key: "transport", value: quotedScalarNode([]byte(DesiredProviderType))},
	})
}

func quotedScalarNode(value []byte) *configNode {
	encoder := &boundedEncoder{}
	encoder.buffer.Grow(min(len(value)*6+2, maxConfigBytes))
	encodeQuotedBytes(encoder, value)
	encoded, err := encoder.bytes()
	if err != nil {
		return scalarNode(nil, scalarDoubleQuoted)
	}
	return scalarNode(encoded, scalarDoubleQuoted)
}

func canonicalProviderEqual(providers *configNode, key []byte) bool {
	if providers == nil || providers.kind != nodeMapping {
		return false
	}
	provider, exists := providers.get(CustomEndpointName)
	if !exists || !hasCanonicalConnectionFields(provider) {
		return false
	}
	keyNode, hasKey := provider.get("api_key")
	if !hasKey {
		return false
	}
	credentialBytes, state := extractYAMLKeyMutable(keyNode, maxCredentialBytes)
	defer clear(credentialBytes)
	if state != scalarValid {
		return false
	}
	left := sha256.Sum256(credentialBytes)
	right := sha256.Sum256(key)
	defer clear(left[:])
	defer clear(right[:])
	return subtle.ConstantTimeCompare(left[:], right[:]) == 1
}

func exactScalar(node *configNode, key string) (string, bool) {
	value, exists := node.get(key)
	if !exists || value.kind != nodeScalar {
		return "", false
	}
	result, ok, tooLarge := value.scalarStringBounded(maxConfigBytes)
	return result, ok && !tooLarge
}

func setMappingEntry(mapping *configNode, key string, value *configNode) {
	for index := range mapping.mapping {
		if mapping.mapping[index].key == key {
			disposeNode(mapping.mapping[index].value)
			mapping.mapping[index].value = value
			return
		}
	}
	mapping.mapping = append(mapping.mapping, mappingEntry{key: key, value: value})
}

func removeMappingEntry(mapping *configNode, key string) {
	for index := range mapping.mapping {
		if mapping.mapping[index].key != key {
			continue
		}
		disposeNode(mapping.mapping[index].value)
		copy(mapping.mapping[index:], mapping.mapping[index+1:])
		mapping.mapping[len(mapping.mapping)-1] = mappingEntry{}
		mapping.mapping = mapping.mapping[:len(mapping.mapping)-1]
		return
	}
}

func rejectLegacyOwnedEndpoint(root *configNode) error {
	if legacyOwnedEndpoint(root) {
		return inspectError(CodeApplyUnsupported)
	}
	return nil
}

func legacyOwnedEndpoint(root *configNode) bool {
	if root == nil || root.kind != nodeMapping {
		return false
	}
	if providers, exists := root.get("providers"); exists && providers.kind != nodeNull && providers.kind != nodeMapping {
		return true
	}
	legacy, exists := root.get("custom_providers")
	if !exists || legacy.kind == nodeNull || legacy.kind != nodeSequence {
		return false
	}
	for _, entry := range legacy.sequence {
		provider, err := projectProvider(entry, "", true, ProviderSourceYAML)
		if err == nil && provider.ID == CustomEndpointName {
			return true
		}
	}
	return false
}

func disposeNode(node *configNode) {
	if node == nil {
		return
	}
	clear(node.raw)
	for _, part := range node.parts {
		clear(part)
	}
	for index := range node.mapping {
		disposeNode(node.mapping[index].value)
		node.mapping[index] = mappingEntry{}
	}
	for index := range node.sequence {
		disposeNode(node.sequence[index])
		node.sequence[index] = nil
	}
	node.raw = nil
	node.parts = nil
	node.mapping = nil
	node.sequence = nil
}

func formatForPath(path string) configFormat {
	switch filepath.Ext(path) {
	case ".yaml":
		return configYAML
	case ".json":
		return configJSON
	default:
		return configUnknown
	}
}
