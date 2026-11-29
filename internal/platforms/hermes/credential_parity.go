package hermes

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

const maxCredentialBytes = 4096

type scalarState uint8

const (
	scalarMissing scalarState = iota
	scalarNull
	scalarNonString
	scalarEmpty
	scalarOverflow
	scalarValid
)

func scanJSONKeyMutable(raw []byte, limit int) ([]byte, scalarState) {
	if len(raw) == 0 || len(raw) > maxConfigBytes {
		return nil, scalarMissing
	}
	s := &jsonPathScanner{src: raw, limit: limit}
	return s.scanTargetKey()
}

type jsonPathScanner struct {
	src   []byte
	pos   int
	limit int
}

func (s *jsonPathScanner) skipWhitespace() {
	for s.pos < len(s.src) {
		switch s.src[s.pos] {
		case ' ', '\t', '\n', '\r':
			s.pos++
		default:
			return
		}
	}
}

// The existing parser/projection validates shape and ambiguity before this
// scanner runs. Only the selected credential is decoded into mutable bytes.
func (s *jsonPathScanner) scanTargetKey() ([]byte, scalarState) {
	s.skipWhitespace()
	if s.pos >= len(s.src) || s.src[s.pos] != '{' {
		return nil, scalarMissing
	}
	s.pos++
	for {
		s.skipWhitespace()
		if s.pos >= len(s.src) || s.src[s.pos] == '}' {
			return nil, scalarMissing
		}
		key, ok := s.readStringKey()
		if !ok {
			return nil, scalarMissing
		}
		s.skipWhitespace()
		if s.pos >= len(s.src) || s.src[s.pos] != ':' {
			return nil, scalarMissing
		}
		s.pos++
		s.skipWhitespace()
		var credential []byte
		state, found := scalarMissing, false
		switch {
		case bytes.Equal(key, []byte("providers")):
			credential, state, found = s.scanProviders()
		case bytes.Equal(key, []byte("custom_providers")):
			credential, state, found = s.scanProviderSequence()
		default:
			if !s.skipValue() {
				return nil, scalarMissing
			}
		}
		if found {
			return credential, state
		}
		s.skipWhitespace()
		if s.pos < len(s.src) && s.src[s.pos] == ',' {
			s.pos++
		}
	}
}

func (s *jsonPathScanner) scanProviders() ([]byte, scalarState, bool) {
	s.skipWhitespace()
	if s.pos < len(s.src) && s.src[s.pos] == '[' {
		return s.scanProviderSequence()
	}
	if s.pos >= len(s.src) || s.src[s.pos] != '{' {
		s.skipValue()
		return nil, scalarMissing, false
	}
	s.pos++
	for {
		s.skipWhitespace()
		if s.pos >= len(s.src) {
			return nil, scalarMissing, false
		}
		if s.src[s.pos] == '}' {
			s.pos++
			return nil, scalarMissing, false
		}
		key, ok := s.readStringKey()
		if !ok {
			return nil, scalarMissing, false
		}
		s.skipWhitespace()
		if s.pos >= len(s.src) || s.src[s.pos] != ':' {
			return nil, scalarMissing, false
		}
		s.pos++
		s.skipWhitespace()
		if bytes.Equal(key, []byte(CustomEndpointName)) {
			return s.scanEndpoint(true)
		}
		if !s.skipValue() {
			return nil, scalarMissing, false
		}
		s.skipWhitespace()
		if s.pos < len(s.src) && s.src[s.pos] == ',' {
			s.pos++
		}
	}
}

func (s *jsonPathScanner) scanProviderSequence() ([]byte, scalarState, bool) {
	s.skipWhitespace()
	if s.pos >= len(s.src) || s.src[s.pos] != '[' {
		s.skipValue()
		return nil, scalarMissing, false
	}
	s.pos++
	for {
		s.skipWhitespace()
		if s.pos >= len(s.src) {
			return nil, scalarMissing, false
		}
		if s.src[s.pos] == ']' {
			s.pos++
			return nil, scalarMissing, false
		}
		start := s.pos
		if s.src[s.pos] == '{' {
			credential, state, owned := s.scanEndpoint(false)
			if owned {
				return credential, state, true
			}
		} else if !s.skipValue() {
			return nil, scalarMissing, false
		}
		if s.pos <= start {
			return nil, scalarMissing, false
		}
		s.skipWhitespace()
		if s.pos < len(s.src) && s.src[s.pos] == ',' {
			s.pos++
		}
	}
}

func (s *jsonPathScanner) scanEndpoint(owned bool) ([]byte, scalarState, bool) {
	s.skipWhitespace()
	if s.pos >= len(s.src) || s.src[s.pos] != '{' {
		s.skipValue()
		return nil, scalarMissing, owned
	}
	s.pos++
	credentialOffset := -1
	for {
		s.skipWhitespace()
		if s.pos >= len(s.src) {
			return nil, scalarMissing, false
		}
		if s.src[s.pos] == '}' {
			s.pos++
			break
		}
		key, ok := s.readStringKey()
		if !ok {
			return nil, scalarMissing, false
		}
		s.skipWhitespace()
		if s.pos >= len(s.src) || s.src[s.pos] != ':' {
			return nil, scalarMissing, false
		}
		s.pos++
		s.skipWhitespace()
		switch {
		case bytes.Equal(key, []byte("api_key")):
			credentialOffset = s.pos
		case !owned && (bytes.Equal(key, []byte("id")) || bytes.Equal(key, []byte("name"))):
			// Field order is arbitrary. Decode bounded identity bytes, then erase them;
			// foreign credentials are only skipped, never decoded or retained.
			identityScanner := *s
			identity, state := identityScanner.readScalarValue(maxIDBytes)
			owned = state == scalarValid && bytes.Equal(identity, []byte(CustomEndpointName))
			clear(identity)
		}
		if !s.skipValue() {
			return nil, scalarMissing, false
		}
		s.skipWhitespace()
		if s.pos < len(s.src) && s.src[s.pos] == ',' {
			s.pos++
		}
	}
	if !owned || credentialOffset < 0 {
		return nil, scalarMissing, owned
	}
	// An offset binds the credential to this exact object even when api_key
	// precedes id/name; no credential is added to the inspection AST.
	credentialScanner := *s
	credentialScanner.pos = credentialOffset
	credential, state := credentialScanner.readScalarValue(s.limit)
	return credential, state, true
}

func (s *jsonPathScanner) decodeJSONEscape(dst []byte) ([]byte, bool) {
	if s.pos >= len(s.src) {
		return dst, false
	}
	esc := s.src[s.pos]
	s.pos++
	switch esc {
	case '"', '\\', '/':
		return append(dst, esc), true
	case 'b':
		return append(dst, '\b'), true
	case 'f':
		return append(dst, '\f'), true
	case 'n':
		return append(dst, '\n'), true
	case 'r':
		return append(dst, '\r'), true
	case 't':
		return append(dst, '\t'), true
	case 'u':
		if s.pos+4 > len(s.src) {
			return dst, false
		}
		r1, ok := parseHexRune(s.src[s.pos : s.pos+4])
		if !ok {
			return dst, false
		}
		s.pos += 4
		if utf16.IsSurrogate(r1) && s.pos+6 <= len(s.src) && s.src[s.pos] == '\\' && s.src[s.pos+1] == 'u' {
			r2, ok2 := parseHexRune(s.src[s.pos+2 : s.pos+6])
			if ok2 {
				combined := utf16.DecodeRune(r1, r2)
				if combined != unicode.ReplacementChar {
					var utf8Buf [4]byte
					n := utf8.EncodeRune(utf8Buf[:], combined)
					s.pos += 6
					return append(dst, utf8Buf[:n]...), true
				}
			}
		}
		var utf8Buf [4]byte
		n := utf8.EncodeRune(utf8Buf[:], r1)
		return append(dst, utf8Buf[:n]...), true
	default:
		return dst, false
	}
}

func (s *jsonPathScanner) readStringKey() ([]byte, bool) {
	if s.pos >= len(s.src) || s.src[s.pos] != '"' {
		return nil, false
	}
	s.pos++
	var keyBuf [64]byte
	key := keyBuf[:0]

	for s.pos < len(s.src) {
		b := s.src[s.pos]
		if b == '"' {
			s.pos++
			return key, true
		}
		if b == '\\' {
			s.pos++
			var ok bool
			key, ok = s.decodeJSONEscape(key)
			if !ok || len(key) > maxKeyBytes {
				return nil, false
			}
			continue
		}
		key = append(key, b)
		s.pos++
		if len(key) > maxKeyBytes {
			return nil, false
		}
	}
	return nil, false
}

func (s *jsonPathScanner) readScalarValue(limit int) ([]byte, scalarState) {
	s.skipWhitespace()
	if s.pos >= len(s.src) {
		return nil, scalarMissing
	}
	if bytes.HasPrefix(s.src[s.pos:], []byte("null")) {
		s.pos += 4
		return nil, scalarNull
	}
	if s.src[s.pos] != '"' {
		return nil, scalarNonString
	}
	s.pos++

	buf := make([]byte, 0, 128)
	for s.pos < len(s.src) {
		b := s.src[s.pos]
		if b == '"' {
			s.pos++
			if len(buf) == 0 {
				clear(buf)
				return nil, scalarEmpty
			}
			if len(buf) > limit {
				clear(buf)
				return nil, scalarOverflow
			}
			return buf, scalarValid
		}
		if b == '\\' {
			s.pos++
			var ok bool
			buf, ok = s.decodeJSONEscape(buf)
			if !ok {
				clear(buf)
				return nil, scalarNonString
			}
			if len(buf) > limit {
				clear(buf)
				return nil, scalarOverflow
			}
			continue
		}
		buf = append(buf, b)
		s.pos++
		if len(buf) > limit {
			clear(buf)
			return nil, scalarOverflow
		}
	}
	clear(buf)
	return nil, scalarMissing
}

func (s *jsonPathScanner) skipValue() bool {
	s.skipWhitespace()
	if s.pos >= len(s.src) {
		return false
	}
	switch s.src[s.pos] {
	case '"':
		return s.skipStringValue()
	case '{':
		return s.skipDelimitedValue('{', '}')
	case '[':
		return s.skipDelimitedValue('[', ']')
	default:
		for s.pos < len(s.src) {
			switch s.src[s.pos] {
			case ',', '}', ']', ' ', '\t', '\n', '\r':
				return true
			default:
				s.pos++
			}
		}
		return true
	}
}

func (s *jsonPathScanner) skipStringValue() bool {
	s.pos++
	for s.pos < len(s.src) {
		if s.src[s.pos] == '"' {
			s.pos++
			return true
		}
		if s.src[s.pos] == '\\' {
			s.pos += 2
			continue
		}
		s.pos++
	}
	return false
}

func (s *jsonPathScanner) skipDelimitedValue(open, close byte) bool {
	s.pos++
	depth := 1
	for s.pos < len(s.src) && depth > 0 {
		switch s.src[s.pos] {
		case '"':
			s.skipStringValue()
		case open:
			depth++
			s.pos++
		case close:
			depth--
			s.pos++
		default:
			s.pos++
		}
	}
	return depth == 0
}

func parseHexRune(hex []byte) (rune, bool) {
	if len(hex) != 4 {
		return 0, false
	}
	var val rune
	for _, b := range hex {
		val <<= 4
		switch {
		case b >= '0' && b <= '9':
			val |= rune(b - '0')
		case b >= 'a' && b <= 'f':
			val |= rune(b - 'a' + 10)
		case b >= 'A' && b <= 'F':
			val |= rune(b - 'A' + 10)
		default:
			return 0, false
		}
	}
	return val, true
}

func extractYAMLKeyMutable(node *configNode, limit int) ([]byte, scalarState) {
	if node == nil {
		return nil, scalarMissing
	}
	if node.kind == nodeNull {
		return nil, scalarNull
	}
	if node.kind != nodeScalar {
		return nil, scalarNonString
	}

	switch node.style {
	case scalarPlain:
		if len(node.parts) != 0 {
			size := len(node.parts) - 1
			for _, part := range node.parts {
				size += len(bytes.TrimSpace(part))
			}
			if size > limit {
				return nil, scalarOverflow
			}
			buf := make([]byte, 0, size)
			for index, part := range node.parts {
				if index != 0 {
					buf = append(buf, ' ')
				}
				buf = append(buf, bytes.TrimSpace(part)...)
			}
			if isBareYAMLNull(buf) {
				clear(buf)
				return nil, scalarNull
			}
			if len(buf) == 0 {
				clear(buf)
				return nil, scalarEmpty
			}
			return buf, scalarValid
		}
		raw := bytes.TrimSpace(node.raw)
		if isBareYAMLNull(raw) {
			return nil, scalarNull
		}
		if len(raw) > limit {
			return nil, scalarOverflow
		}
		if len(raw) == 0 {
			return nil, scalarEmpty
		}
		return bytes.Clone(raw), scalarValid

	case scalarDoubleQuoted:
		if len(node.raw) < 2 || node.raw[0] != '"' || node.raw[len(node.raw)-1] != '"' {
			return nil, scalarNonString
		}
		s := &jsonPathScanner{src: node.raw, pos: 0, limit: limit}
		return s.readScalarValue(limit)

	case scalarSingleQuoted:
		parts := node.parts
		if len(parts) == 0 {
			parts = [][]byte{node.raw}
		}
		var joined []byte
		defer func() {
			clear(joined)
		}()
		for index, part := range parts {
			trimmed := bytes.TrimSpace(part)
			if index != 0 {
				joined = append(joined, ' ')
			}
			joined = append(joined, trimmed...)
		}
		if len(joined) < 2 || joined[0] != '\'' || joined[len(joined)-1] != '\'' {
			return nil, scalarNonString
		}
		content := joined[1 : len(joined)-1]
		unescaped := bytes.ReplaceAll(content, []byte("''"), []byte("'"))
		if len(unescaped) > limit {
			clear(unescaped)
			return nil, scalarOverflow
		}
		if len(unescaped) == 0 {
			clear(unescaped)
			return nil, scalarEmpty
		}
		return unescaped, scalarValid

	default:
		return nil, scalarNonString
	}
}

func isBareYAMLNull(raw []byte) bool {
	if len(raw) == 0 {
		return true
	}
	if len(raw) == 1 && raw[0] == '~' {
		return true
	}
	if len(raw) == 4 &&
		(raw[0] == 'n' || raw[0] == 'N') &&
		(raw[1] == 'u' || raw[1] == 'U') &&
		(raw[2] == 'l' || raw[2] == 'L') &&
		(raw[3] == 'l' || raw[3] == 'L') {
		return true
	}
	return false
}

func compareKeysParity(
	yamlKey []byte,
	yamlState scalarState,
	jsonKey []byte,
	jsonState scalarState,
) bool {
	defer clear(yamlKey)
	defer clear(jsonKey)

	if yamlState != scalarValid || jsonState != scalarValid {
		return false
	}

	yamlDigest := sha256.Sum256(yamlKey)
	jsonDigest := sha256.Sum256(jsonKey)
	defer clear(yamlDigest[:])
	defer clear(jsonDigest[:])

	equal := (subtle.ConstantTimeCompare(yamlDigest[:], jsonDigest[:]) == 1)

	clear(yamlDigest[:])
	clear(jsonDigest[:])
	clear(yamlKey)
	clear(jsonKey)

	return equal
}

func hasOwnedKey(root *configNode) bool {
	if root == nil || root.kind != nodeMapping {
		return false
	}
	if providers, ok := root.get("providers"); ok && providers != nil {
		switch providers.kind {
		case nodeMapping:
			if _, exists := providers.get(CustomEndpointName); exists {
				return true
			}
		case nodeSequence:
			for _, item := range providers.sequence {
				if isOwnedProviderNode(item) {
					return true
				}
			}
		}
	}
	if legacy, ok := root.get("custom_providers"); ok && legacy != nil && legacy.kind == nodeSequence {
		for _, item := range legacy.sequence {
			if isOwnedProviderNode(item) {
				return true
			}
		}
	}
	return false
}

func isOwnedProviderNode(node *configNode) bool {
	if node == nil || node.kind != nodeMapping {
		return false
	}
	for _, entry := range node.mapping {
		if (entry.key == "id" || entry.key == "name") && entry.value != nil {
			val, ok := entry.value.scalarString()
			if ok && val == CustomEndpointName {
				return true
			}
		}
	}
	return false
}

func findOwnedKeyNode(root *configNode) *configNode {
	if root == nil || root.kind != nodeMapping {
		return nil
	}
	if providers, ok := root.get("providers"); ok && providers != nil {
		switch providers.kind {
		case nodeMapping:
			if w8Node, exists := providers.get(CustomEndpointName); exists && w8Node != nil && w8Node.kind == nodeMapping {
				if keyNode, hasKey := w8Node.get("api_key"); hasKey {
					return keyNode
				}
			}
		case nodeSequence:
			for _, item := range providers.sequence {
				if isOwnedProviderNode(item) {
					if keyNode, hasKey := item.get("api_key"); hasKey {
						return keyNode
					}
				}
			}
		}
	}
	if legacy, ok := root.get("custom_providers"); ok && legacy != nil && legacy.kind == nodeSequence {
		for _, item := range legacy.sequence {
			if isOwnedProviderNode(item) {
				if keyNode, hasKey := item.get("api_key"); hasKey {
					return keyNode
				}
			}
		}
	}
	return nil
}
