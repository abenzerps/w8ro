package openclaw

import (
	"bytes"
	"errors"
	"regexp"
	"unicode"
	"unicode/utf16"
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

// The installed OpenClaw 2026.7.1-2 probe accepted comments, trailing commas,
// single-quoted strings and unquoted keys. The scanner intentionally adds
// only those measured extensions to strict JSON; unmeasured JSON5 numeric
// extensions (hex, Infinity, NaN, leading plus and elided integer/fraction
// digits) remain unsupported and fail closed.
var json5NumberPattern = regexp.MustCompile(`^-?(?:0|[1-9]\d*)(?:\.\d+)?(?:[eE][+-]?\d+)?$`)

type json5Kind uint8

const (
	json5Null json5Kind = iota
	json5Scalar
	json5Object
	json5Array
)

type json5Node struct {
	kind       json5Kind
	start      int
	end        int
	object     *json5ObjectValue
	array      []*json5Node
	scalarKind byte
}

type json5ObjectValue struct {
	open    int
	close   int
	members []json5Member
}

type json5Member struct {
	key      string
	keyStart int
	value    *json5Node
	comma    int
}

type json5Parser struct {
	raw   []byte
	index int
	nodes int
}

func parseJSON5(raw []byte) (*json5Node, error) {
	if len(raw) > maxConfigBytes {
		return nil, errConfigTooLarge
	}
	if len(raw) == 0 || !utf8.Valid(raw) || bytes.IndexByte(raw, 0) >= 0 {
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
	parser := &json5Parser{raw: raw}
	if err := parser.skipTrivia(); err != nil {
		return nil, err
	}
	root, err := parser.parseValue(0)
	if err != nil {
		return nil, err
	}
	if root.kind != json5Object {
		return nil, errConfigInvalid
	}
	if err := parser.skipTrivia(); err != nil || parser.index != len(raw) {
		return nil, errConfigInvalid
	}
	return root, nil
}

func (parser *json5Parser) parseValue(depth int) (*json5Node, error) {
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
	case '\'', '"':
		quote := parser.raw[parser.index]
		if err := parser.parseQuoted(); err != nil {
			return nil, err
		}
		if quote == '"' && !validDoubleQuotedJSON(parser.raw[start:parser.index]) {
			return nil, errConfigInvalid
		}
		return &json5Node{kind: json5Scalar, start: start, end: parser.index, scalarKind: quote}, nil
	default:
		return parser.parseBareScalar(start)
	}
}

func (parser *json5Parser) parseObject(depth, start int) (*json5Node, error) {
	object := &json5ObjectValue{open: parser.index}
	parser.index++
	if err := parser.skipTrivia(); err != nil {
		return nil, err
	}
	if parser.consume('}') {
		object.close = parser.index - 1
		return &json5Node{kind: json5Object, start: start, end: parser.index, object: object}, nil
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
		member := json5Member{key: key, keyStart: keyStart, value: value, comma: -1}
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
				return &json5Node{kind: json5Object, start: start, end: parser.index, object: object}, nil
			}
			continue
		}
		object.members = append(object.members, member)
		if !parser.consume('}') {
			return nil, errConfigInvalid
		}
		object.close = parser.index - 1
		return &json5Node{kind: json5Object, start: start, end: parser.index, object: object}, nil
	}
}

func (parser *json5Parser) parseArray(depth, start int) (*json5Node, error) {
	parser.index++
	values := make([]*json5Node, 0)
	if err := parser.skipTrivia(); err != nil {
		return nil, err
	}
	if parser.consume(']') {
		return &json5Node{kind: json5Array, start: start, end: parser.index, array: values}, nil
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
				return &json5Node{kind: json5Array, start: start, end: parser.index, array: values}, nil
			}
			continue
		}
		if !parser.consume(']') {
			return nil, errConfigInvalid
		}
		return &json5Node{kind: json5Array, start: start, end: parser.index, array: values}, nil
	}
}

func (parser *json5Parser) parseKey() (string, error) {
	if parser.index >= len(parser.raw) {
		return "", errConfigInvalid
	}
	if parser.raw[parser.index] == '\'' || parser.raw[parser.index] == '"' {
		quote := parser.raw[parser.index]
		start := parser.index
		if err := parser.parseQuoted(); err != nil {
			return "", err
		}
		if quote == '"' && !validDoubleQuotedJSON(parser.raw[start:parser.index]) {
			return "", errConfigInvalid
		}
		decoded, err := decodeJSON5String(parser.raw[start:parser.index])
		if err != nil || len(decoded) == 0 {
			return "", errConfigInvalid
		}
		if len(decoded) > maxKeyBytes {
			return "", errConfigTooLarge
		}
		return string(decoded), nil
	}
	start := parser.index
	if !unquotedKeyStart(parser.raw[parser.index]) {
		return "", errConfigInvalid
	}
	parser.index++
	for parser.index < len(parser.raw) && unquotedKeyContinue(parser.raw[parser.index]) {
		parser.index++
	}
	if parser.index-start > maxKeyBytes {
		return "", errConfigTooLarge
	}
	return string(parser.raw[start:parser.index]), nil
}

func (parser *json5Parser) parseQuoted() error {
	quote := parser.raw[parser.index]
	start := parser.index
	parser.index++
	for parser.index < len(parser.raw) {
		value := parser.raw[parser.index]
		if value == '\n' || value == '\r' {
			return errConfigInvalid
		}
		if value == '\\' {
			if parser.index+1 >= len(parser.raw) {
				return errConfigInvalid
			}
			next := parser.raw[parser.index+1]
			if next == '\n' || next == '\r' {
				return errConfigInvalid
			}
			parser.index += 2
			continue
		}
		parser.index++
		if value == quote {
			if parser.index-start > maxTokenBytes {
				return errConfigTooLarge
			}
			return nil
		}
	}
	return errConfigInvalid
}

func (parser *json5Parser) parseBareScalar(start int) (*json5Node, error) {
	for parser.index < len(parser.raw) {
		value := parser.raw[parser.index]
		if isJSON5Space(value) || value == ',' || value == '}' || value == ']' || value == '/' {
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
		return &json5Node{kind: json5Null, start: start, end: parser.index}, nil
	case "true", "false":
		return &json5Node{kind: json5Scalar, start: start, end: parser.index, scalarKind: 'b'}, nil
	default:
		if !json5NumberPattern.MatchString(token) {
			return nil, errConfigInvalid
		}
		return &json5Node{kind: json5Scalar, start: start, end: parser.index, scalarKind: 'n'}, nil
	}
}

func (parser *json5Parser) skipTrivia() error {
	for parser.index < len(parser.raw) {
		if isJSON5Space(parser.raw[parser.index]) {
			parser.index++
			continue
		}
		if parser.index+1 >= len(parser.raw) || parser.raw[parser.index] != '/' {
			return nil
		}
		switch parser.raw[parser.index+1] {
		case '/':
			parser.index += 2
			for parser.index < len(parser.raw) && parser.raw[parser.index] != '\n' {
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

func (parser *json5Parser) consume(value byte) bool {
	if parser.index >= len(parser.raw) || parser.raw[parser.index] != value {
		return false
	}
	parser.index++
	return true
}

func findUniqueMember(node *json5Node, key string) (json5Member, bool, error) {
	if node == nil || node.kind != json5Object || node.object == nil {
		return json5Member{}, false, errConfigInvalid
	}
	var result json5Member
	found := false
	for _, member := range node.object.members {
		if member.key != key {
			continue
		}
		if found {
			return json5Member{}, false, errConfigAmbiguous
		}
		result = member
		found = true
	}
	return result, found, nil
}

func ownedMember(root *json5Node) (json5Member, bool, error) {
	models, found, err := findUniqueMember(root, "models")
	if err != nil || !found {
		return json5Member{}, false, err
	}
	providers, found, err := findUniqueMember(models.value, "providers")
	if err != nil || !found {
		return json5Member{}, false, err
	}
	return findUniqueMember(providers.value, CustomEndpointName)
}

func decodeNodeString(raw []byte, node *json5Node) ([]byte, bool) {
	if node == nil || node.kind != json5Scalar ||
		(node.scalarKind != '\'' && node.scalarKind != '"') {
		return nil, false
	}
	value, err := decodeJSON5String(raw[node.start:node.end])
	return value, err == nil
}

func validDoubleQuotedJSON(raw []byte) bool {
	if len(raw) < 2 || raw[0] != '"' || raw[len(raw)-1] != '"' || !utf8.Valid(raw) {
		return false
	}
	for index := 1; index < len(raw)-1; index++ {
		value := raw[index]
		if value == '"' || value < 0x20 {
			return false
		}
		if value != '\\' {
			continue
		}
		index++
		if index >= len(raw)-1 {
			return false
		}
		switch raw[index] {
		case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
		case 'u':
			if index+4 >= len(raw)-1 {
				return false
			}
			r1, ok := parseJSON5HexRune(raw[index+1 : index+5])
			if !ok {
				return false
			}
			index += 4
			if utf16.IsSurrogate(r1) {
				if index+6 >= len(raw)-1 || raw[index+1] != '\\' || raw[index+2] != 'u' {
					return false
				}
				r2, ok2 := parseJSON5HexRune(raw[index+3 : index+7])
				if !ok2 || utf16.DecodeRune(r1, r2) == unicode.ReplacementChar {
					return false
				}
				index += 6
			}
		default:
			return false
		}
	}
	return true
}

func parseJSON5HexRune(raw []byte) (rune, bool) {
	if len(raw) != 4 {
		return 0, false
	}
	var value rune
	for _, b := range raw {
		value <<= 4
		switch {
		case b >= '0' && b <= '9':
			value |= rune(b - '0')
		case b >= 'a' && b <= 'f':
			value |= rune(b - 'a' + 10)
		case b >= 'A' && b <= 'F':
			value |= rune(b - 'A' + 10)
		default:
			return 0, false
		}
	}
	return value, true
}

func decodeDoubleQuotedJSON(raw []byte) ([]byte, error) {
	if len(raw) < 2 || raw[0] != '"' || raw[len(raw)-1] != '"' || !utf8.Valid(raw) {
		return nil, errConfigInvalid
	}
	result := make([]byte, 0, len(raw)-2)
	for index := 1; index < len(raw)-1; index++ {
		value := raw[index]
		if value == '"' || value < 0x20 {
			clear(result)
			return nil, errConfigInvalid
		}
		if value != '\\' {
			result = append(result, value)
			continue
		}
		index++
		if index >= len(raw)-1 {
			clear(result)
			return nil, errConfigInvalid
		}
		switch raw[index] {
		case '"', '\\', '/':
			result = append(result, raw[index])
		case 'b':
			result = append(result, '\b')
		case 'f':
			result = append(result, '\f')
		case 'n':
			result = append(result, '\n')
		case 'r':
			result = append(result, '\r')
		case 't':
			result = append(result, '\t')
		case 'u':
			if index+4 >= len(raw)-1 {
				clear(result)
				return nil, errConfigInvalid
			}
			r1, ok := parseJSON5HexRune(raw[index+1 : index+5])
			if !ok {
				clear(result)
				return nil, errConfigInvalid
			}
			index += 4
			if utf16.IsSurrogate(r1) {
				if index+6 >= len(raw)-1 || raw[index+1] != '\\' || raw[index+2] != 'u' {
					clear(result)
					return nil, errConfigInvalid
				}
				r2, ok2 := parseJSON5HexRune(raw[index+3 : index+7])
				if !ok2 {
					clear(result)
					return nil, errConfigInvalid
				}
				decoded := utf16.DecodeRune(r1, r2)
				if decoded == unicode.ReplacementChar {
					clear(result)
					return nil, errConfigInvalid
				}
				index += 6
				result = utf8.AppendRune(result, decoded)
			} else {
				result = utf8.AppendRune(result, r1)
			}
		default:
			clear(result)
			return nil, errConfigInvalid
		}
	}
	return result, nil
}

func decodeJSON5String(raw []byte) ([]byte, error) {
	if len(raw) < 2 || (raw[0] != '\'' && raw[0] != '"') || raw[len(raw)-1] != raw[0] {
		return nil, errConfigInvalid
	}
	if raw[0] == '"' {
		return decodeDoubleQuotedJSON(raw)
	}
	result := make([]byte, 0, len(raw)-2)
	for index := 1; index < len(raw)-1; index++ {
		value := raw[index]
		if value != '\\' {
			result = append(result, value)
			continue
		}
		index++
		if index >= len(raw)-1 {
			clear(result)
			return nil, errConfigInvalid
		}
		switch raw[index] {
		case '\'', '"', '\\', '/':
			result = append(result, raw[index])
		case 'b':
			result = append(result, '\b')
		case 'f':
			result = append(result, '\f')
		case 'n':
			result = append(result, '\n')
		case 'r':
			result = append(result, '\r')
		case 't':
			result = append(result, '\t')
		default:
			clear(result)
			return nil, errConfigInvalid
		}
	}
	return result, nil
}

func unquotedKeyStart(value byte) bool {
	return value >= 'a' && value <= 'z' || value >= 'A' && value <= 'Z' || value == '_' || value == '$'
}

func unquotedKeyContinue(value byte) bool {
	return unquotedKeyStart(value) || value >= '0' && value <= '9'
}

func isJSON5Space(value byte) bool {
	switch value {
	case ' ', '\t', '\n', '\r':
		return true
	default:
		return false
	}
}

var (
	errConfigInvalid   = errors.New("openclaw_config_invalid")
	errConfigTooLarge  = errors.New("openclaw_config_too_large")
	errConfigAmbiguous = errors.New("openclaw_config_ambiguous")
)
