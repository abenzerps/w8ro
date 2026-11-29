package opencode

import (
	"bytes"
	"encoding/json"
	"errors"
	"regexp"
	"unicode/utf8"
)

const (
	maxConfigBytes  = 8 << 20
	maxLineBytes    = 1 << 20
	maxTokenBytes   = 1 << 20
	maxKeyBytes     = 4096
	maxNestingDepth = 64
	maxNodeCount    = 131072
)

// JSONC matches jsonc-parser 3.3.1 with allowTrailingComma: true.
// BOM and JSON5 extensions are rejected; foreign duplicate members are retained.
var jsoncNumberPattern = regexp.MustCompile(`^-?(?:0|[1-9]\d*)(?:\.\d+)?(?:[eE][+-]?\d+)?$`)

type jsoncKind uint8

const (
	jsoncNull jsoncKind = iota
	jsoncScalar
	jsoncObject
	jsoncArray
)

type jsoncNode struct {
	kind       jsoncKind
	start      int
	end        int
	object     *jsoncObjectValue
	array      []*jsoncNode
	scalarKind byte
}

type jsoncObjectValue struct {
	open    int
	close   int
	members []jsoncMember
}

type jsoncMember struct {
	key      string
	keyStart int
	value    *jsoncNode
	comma    int
}

type jsoncParser struct {
	raw   []byte
	index int
	nodes int
}

func parseJSONC(raw []byte) (*jsoncNode, error) {
	if len(raw) == 0 || len(raw) > maxConfigBytes || !utf8.Valid(raw) || bytes.IndexByte(raw, 0) >= 0 {
		return nil, errConfigInvalid
	}
	lineStart := 0
	for index, value := range raw {
		if value == '\n' {
			if index-lineStart > maxLineBytes {
				return nil, errConfigTooLarge
			}
			lineStart = index + 1
		}
	}
	if len(raw)-lineStart > maxLineBytes {
		return nil, errConfigTooLarge
	}
	parser := &jsoncParser{raw: raw}
	if err := parser.skipTrivia(); err != nil {
		return nil, err
	}
	root, err := parser.parseValue(0)
	if errors.Is(err, errConfigTooLarge) {
		return nil, errConfigTooLarge
	}
	if err != nil || root.kind != jsoncObject {
		return nil, errConfigInvalid
	}
	if err := parser.skipTrivia(); err != nil || parser.index != len(raw) {
		return nil, errConfigInvalid
	}
	return root, nil
}

func (parser *jsoncParser) parseValue(depth int) (*jsoncNode, error) {
	if depth > maxNestingDepth {
		return nil, errConfigTooLarge
	}
	parser.nodes++
	if parser.nodes > maxNodeCount {
		return nil, errConfigTooLarge
	}
	if err := parser.skipTrivia(); err != nil || parser.index >= len(parser.raw) {
		return nil, errConfigInvalid
	}
	start := parser.index
	switch parser.raw[parser.index] {
	case '{':
		return parser.parseObject(depth, start)
	case '[':
		return parser.parseArray(depth, start)
	case '"':
		quote := parser.raw[parser.index]
		if err := parser.parseQuoted(); err != nil {
			return nil, err
		}
		return &jsoncNode{kind: jsoncScalar, start: start, end: parser.index, scalarKind: quote}, nil
	default:
		return parser.parseBareScalar(start)
	}
}

func (parser *jsoncParser) parseObject(depth, start int) (*jsoncNode, error) {
	object := &jsoncObjectValue{open: parser.index}
	parser.index++
	if err := parser.skipTrivia(); err != nil {
		return nil, err
	}
	if parser.consume('}') {
		object.close = parser.index - 1
		return &jsoncNode{kind: jsoncObject, start: start, end: parser.index, object: object}, nil
	}
	for {
		if err := parser.skipTrivia(); err != nil {
			return nil, err
		}
		keyStart := parser.index
		key, err := parser.parseKey()
		if err != nil {
			return nil, err
		}
		if err := parser.skipTrivia(); err != nil || !parser.consume(':') {
			return nil, errConfigInvalid
		}
		value, err := parser.parseValue(depth + 1)
		if err != nil {
			return nil, err
		}
		member := jsoncMember{key: key, keyStart: keyStart, value: value, comma: -1}
		if err := parser.skipTrivia(); err != nil {
			return nil, err
		}
		if parser.consume(',') {
			member.comma = parser.index - 1
			object.members = append(object.members, member)
			if err := parser.skipTrivia(); err != nil {
				return nil, err
			}
			if parser.consume('}') {
				object.close = parser.index - 1
				return &jsoncNode{kind: jsoncObject, start: start, end: parser.index, object: object}, nil
			}
			continue
		}
		object.members = append(object.members, member)
		if !parser.consume('}') {
			return nil, errConfigInvalid
		}
		object.close = parser.index - 1
		return &jsoncNode{kind: jsoncObject, start: start, end: parser.index, object: object}, nil
	}
}

func (parser *jsoncParser) parseArray(depth, start int) (*jsoncNode, error) {
	parser.index++
	values := make([]*jsoncNode, 0)
	if err := parser.skipTrivia(); err != nil {
		return nil, err
	}
	if parser.consume(']') {
		return &jsoncNode{kind: jsoncArray, start: start, end: parser.index, array: values}, nil
	}
	for {
		value, err := parser.parseValue(depth + 1)
		if err != nil {
			return nil, err
		}
		values = append(values, value)
		if err := parser.skipTrivia(); err != nil {
			return nil, err
		}
		if parser.consume(',') {
			if err := parser.skipTrivia(); err != nil {
				return nil, err
			}
			if parser.consume(']') {
				return &jsoncNode{kind: jsoncArray, start: start, end: parser.index, array: values}, nil
			}
			continue
		}
		if !parser.consume(']') {
			return nil, errConfigInvalid
		}
		return &jsoncNode{kind: jsoncArray, start: start, end: parser.index, array: values}, nil
	}
}

func (parser *jsoncParser) parseKey() (string, error) {
	if parser.index >= len(parser.raw) || parser.raw[parser.index] != '"' {
		return "", errConfigInvalid
	}
	start := parser.index
	if err := parser.parseQuoted(); err != nil {
		return "", err
	}
	decoded, err := decodeJSONCString(parser.raw[start:parser.index])
	if err != nil || len(decoded) > maxKeyBytes {
		return "", errConfigInvalid
	}
	return string(decoded), nil
}

func (parser *jsoncParser) parseQuoted() error {
	quote := parser.raw[parser.index]
	start := parser.index
	parser.index++
	for parser.index < len(parser.raw) {
		value := parser.raw[parser.index]
		if value == '\n' || value == '\r' {
			return errConfigInvalid
		}
		if value == '\\' {
			parser.index += 2
			if parser.index > len(parser.raw) {
				return errConfigInvalid
			}
			continue
		}
		parser.index++
		if value == quote {
			if parser.index-start > maxTokenBytes {
				return errConfigTooLarge
			}
			if _, err := decodeJSONCString(parser.raw[start:parser.index]); err != nil {
				return err
			}
			return nil
		}
	}
	return errConfigInvalid
}

func (parser *jsoncParser) parseBareScalar(start int) (*jsoncNode, error) {
	for parser.index < len(parser.raw) {
		value := parser.raw[parser.index]
		if isJSONCSpace(value) || value == ',' || value == '}' || value == ']' || value == '/' {
			break
		}
		parser.index++
	}
	if parser.index == start {
		return nil, errConfigInvalid
	}
	if parser.index-start > maxTokenBytes {
		return nil, errConfigTooLarge
	}
	token := string(parser.raw[start:parser.index])
	switch token {
	case "null":
		return &jsoncNode{kind: jsoncNull, start: start, end: parser.index}, nil
	case "true", "false":
		return &jsoncNode{kind: jsoncScalar, start: start, end: parser.index, scalarKind: 'b'}, nil
	default:
		if !jsoncNumberPattern.MatchString(token) {
			return nil, errConfigInvalid
		}
		return &jsoncNode{kind: jsoncScalar, start: start, end: parser.index, scalarKind: 'n'}, nil
	}
}

func (parser *jsoncParser) skipTrivia() error {
	for parser.index < len(parser.raw) {
		if isJSONCSpace(parser.raw[parser.index]) {
			parser.index++
			continue
		}
		if parser.index+1 >= len(parser.raw) || parser.raw[parser.index] != '/' {
			return nil
		}
		switch parser.raw[parser.index+1] {
		case '/':
			parser.index += 2
			for parser.index < len(parser.raw) && parser.raw[parser.index] != '\n' && parser.raw[parser.index] != '\r' {
				parser.index++
			}
		case '*':
			end := bytes.Index(parser.raw[parser.index+2:], []byte("*/"))
			if end < 0 {
				return errConfigInvalid
			}
			parser.index += end + 4
		default:
			return nil
		}
	}
	return nil
}

func (parser *jsoncParser) consume(value byte) bool {
	if parser.index >= len(parser.raw) || parser.raw[parser.index] != value {
		return false
	}
	parser.index++
	return true
}

func findUniqueMember(node *jsoncNode, key string) (jsoncMember, bool, error) {
	if node == nil || node.kind != jsoncObject || node.object == nil {
		return jsoncMember{}, false, errConfigInvalid
	}
	var result jsoncMember
	found := false
	for _, member := range node.object.members {
		if member.key != key {
			continue
		}
		if found {
			return jsoncMember{}, false, errConfigAmbiguous
		}
		result = member
		found = true
	}
	return result, found, nil
}

func ownedMember(root *jsoncNode) (jsoncMember, bool, error) {
	providers, found, err := findUniqueMember(root, "providers")
	if err != nil || !found {
		return jsoncMember{}, false, err
	}
	return findUniqueMember(providers.value, CustomEndpointName)
}

func decodeNodeString(raw []byte, node *jsoncNode) ([]byte, bool) {
	if node == nil || node.kind != jsoncScalar ||
		node.scalarKind != '"' {
		return nil, false
	}
	value, err := decodeJSONCString(raw[node.start:node.end])
	return value, err == nil
}

func decodeJSONCString(raw []byte) ([]byte, error) {
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, errConfigInvalid
	}
	return []byte(value), nil
}

func isJSONCSpace(value byte) bool {
	switch value {
	case ' ', '\t', '\n', '\r':
		return true
	default:
		return false
	}
}

var (
	errConfigInvalid   = errors.New("opencode_config_invalid")
	errConfigTooLarge  = errors.New("opencode_config_too_large")
	errConfigAmbiguous = errors.New("opencode_config_ambiguous")
)
