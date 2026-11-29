package hermes

import (
	"bytes"
	"encoding/json"
	"strings"
	"unicode/utf8"
)

const (
	maxNestingDepth = 64
	maxNodeCount    = 131072
	maxLineBytes    = 1 << 20
	maxKeyBytes     = 4096
)

type nodeKind uint8

const (
	nodeNull nodeKind = iota
	nodeScalar
	nodeMapping
	nodeSequence
)

type scalarStyle uint8

const (
	scalarPlain scalarStyle = iota
	scalarDoubleQuoted
	scalarSingleQuoted
)

type configNode struct {
	kind     nodeKind
	raw      []byte
	parts    [][]byte
	style    scalarStyle
	mapping  []mappingEntry
	sequence []*configNode
}

// For YAML block mappings the span covers the key line through the last
// physical value line. For JSON it covers the delimiter after the key through
// the end of the value. JSON memberStart includes the leading comma, if any.
type mappingEntry struct {
	key         string
	value       *configNode
	spanStart   int
	spanEnd     int
	memberStart int
}

// findEntry looks up key among mapping's direct entries without descending
// further; it is the read-only counterpart to setMappingEntry/
// removeMappingEntry and is safe to call on entries whose value is opaque
// (nil), since it never dereferences the returned entry's value itself.
func findEntry(mapping *configNode, key string) (mappingEntry, bool) {
	if mapping == nil || mapping.kind != nodeMapping {
		return mappingEntry{}, false
	}
	for _, entry := range mapping.mapping {
		if entry.key == key {
			return entry, true
		}
	}
	return mappingEntry{}, false
}

func nullNode() *configNode {
	return &configNode{kind: nodeNull}
}

func scalarNode(raw []byte, style scalarStyle) *configNode {
	return &configNode{kind: nodeScalar, raw: raw, style: style}
}

func mappingNode(entries []mappingEntry) *configNode {
	return &configNode{kind: nodeMapping, mapping: entries}
}

func sequenceNode(values []*configNode) *configNode {
	return &configNode{kind: nodeSequence, sequence: values}
}

func (node *configNode) get(key string) (*configNode, bool) {
	if node == nil || node.kind != nodeMapping {
		return nil, false
	}
	for index := range node.mapping {
		if node.mapping[index].key == key {
			return node.mapping[index].value, true
		}
	}
	return nil, false
}

func (node *configNode) scalarString() (string, bool) {
	value, ok, _ := node.scalarStringBounded(maxConfigBytes)
	return value, ok
}

func (node *configNode) scalarStringBounded(limit int) (string, bool, bool) {
	if node == nil {
		return "", false, false
	}
	if node.kind == nodeNull {
		return "", true, false
	}
	if node.kind != nodeScalar {
		return "", false, false
	}

	switch node.style {
	case scalarPlain:
		if len(node.parts) != 0 {
			size := len(node.parts) - 1
			for _, part := range node.parts {
				size += len(bytes.TrimSpace(part))
				if size > limit {
					return "", false, true
				}
			}
			var builder strings.Builder
			builder.Grow(size)
			for index, part := range node.parts {
				if index != 0 {
					builder.WriteByte(' ')
				}
				builder.Write(bytes.TrimSpace(part))
			}
			return builder.String(), true, false
		}
		raw := bytes.TrimSpace(node.raw)
		if len(raw) > limit {
			return "", false, true
		}
		value := string(raw)
		switch strings.ToLower(value) {
		case "", "null", "~":
			return "", true, false
		}
		return value, true, false
	case scalarDoubleQuoted:
		if len(node.raw) > limit+2 {
			return "", false, true
		}
		var value string
		if err := json.Unmarshal(node.raw, &value); err != nil {
			return "", false, false
		}
		if len(value) > limit {
			return "", false, true
		}
		return value, true, false
	case scalarSingleQuoted:
		size := 0
		var builder strings.Builder
		parts := node.parts
		if len(parts) == 0 {
			parts = [][]byte{node.raw}
		}
		for _, part := range parts {
			size += len(bytes.TrimSpace(part))
			if size > limit+2 {
				return "", false, true
			}
		}
		size += len(parts) - 1
		if size > limit+2 {
			return "", false, true
		}
		builder.Grow(size)
		for index, part := range parts {
			if index != 0 {
				builder.WriteByte(' ')
			}
			builder.Write(bytes.TrimSpace(part))
		}
		value := builder.String()
		if len(value) < 2 || value[0] != '\'' || value[len(value)-1] != '\'' {
			return "", false, false
		}
		value = strings.ReplaceAll(value[1:len(value)-1], "''", "'")
		if len(value) > limit {
			return "", false, true
		}
		return value, true, false
	default:
		return "", false, false
	}
}

func validateUTF8(raw []byte) bool {
	return utf8.Valid(raw) && !bytes.ContainsRune(raw, '\x00')
}

type nodeBudget struct {
	count int
}

func (budget *nodeBudget) take() error {
	budget.count++
	if budget.count > maxNodeCount {
		return inspectError(CodeTooLarge)
	}
	return nil
}
