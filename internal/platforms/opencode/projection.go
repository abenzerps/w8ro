package opencode

import (
	"bytes"
	"encoding/json"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/abenzerps/w8ro/internal/config"
)

type modelLimits struct {
	Context uint64 `json:"context,omitempty"`
	Output  uint64 `json:"output,omitempty"`
}

func quoted(value string) []byte { raw, _ := json.Marshal(value); return raw }

func appendQuotedBytes(dst, src []byte) ([]byte, error) {
	if !utf8.Valid(src) {
		return nil, errConfigInvalid
	}
	const hexDigits = "0123456789abcdef"
	dst = append(dst, '"')
	for _, b := range src {
		switch b {
		case '"', '\\':
			dst = append(dst, '\\', b)
		case '\b':
			dst = append(dst, '\\', 'b')
		case '\f':
			dst = append(dst, '\\', 'f')
		case '\n':
			dst = append(dst, '\\', 'n')
		case '\r':
			dst = append(dst, '\\', 'r')
		case '\t':
			dst = append(dst, '\\', 't')
		default:
			if b < 0x20 {
				dst = append(dst, '\\', 'u', '0', '0', hexDigits[b>>4], hexDigits[b&0x0f])
			} else {
				dst = append(dst, b)
			}
		}
	}
	dst = append(dst, '"')
	return dst, nil
}

func canonicalProvider(key []byte, models []ModelDescriptor, baseURL string) ([]byte, error) {
	if !utf8.Valid(key) || len(key) == 0 || !validModels(models) {
		return nil, errConfigInvalid
	}
	quotedKeyBuf := make([]byte, 0, len(key)*6+2)
	defer func() { clear(quotedKeyBuf[:cap(quotedKeyBuf)]) }()
	quotedKey, err := appendQuotedBytes(quotedKeyBuf, key)
	defer func() { clear(quotedKey[:cap(quotedKey)]) }()
	if err != nil {
		return nil, err
	}

	const (
		headerPrefix   = `{"name":"w8ro.com","package":"@opencode/ai/providers/openai-compatible","settings":{"baseURL":`
		keyFieldPrefix = `,"apiKey":`
		headerKey      = `,"headerTimeout":`
		chunkKey       = `,"chunkTimeout":`
		modelsPrefix   = `},"models":{`
	)
	const timeoutMillis = int64(config.PlatformProviderWait / time.Millisecond)
	var timeoutBuf [20]byte
	timeoutBytes := strconv.AppendInt(timeoutBuf[:0], timeoutMillis, 10)
	quotedBaseURL := quoted(baseURL)

	modelsBuf := make([]byte, 0, len(models)*160)
	for i, model := range models {
		if !utf8.ValidString(model.ID) || !utf8.ValidString(model.Name) {
			return nil, errConfigInvalid
		}
		if i > 0 {
			modelsBuf = append(modelsBuf, ',')
		}
		modelsBuf = append(modelsBuf, quoted(model.ID)...)
		modelsBuf = append(modelsBuf, `:{"name":`...)
		name := model.Name
		if name == "" {
			name = model.ID
		}
		modelsBuf = append(modelsBuf, quoted(name)...)
		modelsBuf = append(modelsBuf, `,"capabilities":{"tools":true,"input":`...)
		if model.ImageInput {
			modelsBuf = append(modelsBuf, `["text","image"]`...)
		} else {
			modelsBuf = append(modelsBuf, `["text"]`...)
		}
		modelsBuf = append(modelsBuf, `,"output":["text"],"reasoning":{"supported":false}},"limit":`...)
		limits := modelLimits{}
		if v, present := model.ContextWindow.Value(); present {
			limits.Context = v
		}
		if v, present := model.OutputTokenLimit.Value(); present {
			limits.Output = v
		}
		encoded, _ := json.Marshal(limits)
		modelsBuf = append(modelsBuf, encoded...)
		modelsBuf = append(modelsBuf, '}')
		if len(modelsBuf) > maxConfigBytes {
			return nil, errConfigTooLarge
		}
	}

	totalLen := len(headerPrefix) + len(quotedBaseURL) + len(keyFieldPrefix) + len(quotedKey) +
		len(headerKey) + len(timeoutBytes) + len(chunkKey) + len(timeoutBytes) +
		len(modelsPrefix) + len(modelsBuf) + 2
	if totalLen > maxConfigBytes {
		return nil, errConfigTooLarge
	}
	raw := make([]byte, 0, totalLen)
	raw = append(raw, headerPrefix...)
	raw = append(raw, quotedBaseURL...)
	raw = append(raw, keyFieldPrefix...)
	raw = append(raw, quotedKey...)
	raw = append(raw, headerKey...)
	raw = append(raw, timeoutBytes...)
	raw = append(raw, chunkKey...)
	raw = append(raw, timeoutBytes...)
	raw = append(raw, modelsPrefix...)
	raw = append(raw, modelsBuf...)
	raw = append(raw, '}', '}')
	return raw, nil
}

// equalNode compares strict field sets, decoded strings, and canonical number
// tokens. Only models' member order has catalog presentation semantics.
func equalNode(aRaw []byte, a *jsoncNode, bRaw []byte, b *jsoncNode, ordered bool) bool {
	if a == nil || b == nil || a.kind != b.kind {
		return false
	}
	switch a.kind {
	case jsoncObject:
		if len(a.object.members) != len(b.object.members) {
			return false
		}
		for i, expected := range b.object.members {
			actual, found, err := findUniqueMember(a, expected.key)
			if err != nil || !found || ordered && a.object.members[i].key != expected.key || !equalMember(aRaw, actual.value, bRaw, expected.value, expected.key) {
				return false
			}
		}
		return true
	case jsoncArray:
		if len(a.array) != len(b.array) {
			return false
		}
		for i := range a.array {
			if !equalNode(aRaw, a.array[i], bRaw, b.array[i], false) {
				return false
			}
		}
		return true
	case jsoncScalar:
		if a.scalarKind != b.scalarKind {
			return false
		}
		if a.scalarKind == '"' {
			x, xOK := decodeNodeString(aRaw, a)
			defer clear(x)
			y, yOK := decodeNodeString(bRaw, b)
			defer clear(y)
			return xOK && yOK && bytes.Equal(x, y) && !bytes.Contains(x, []byte("{env:")) && !bytes.Contains(x, []byte("{file:"))
		}
	}
	return bytes.Equal(aRaw[a.start:a.end], bRaw[b.start:b.end])
}

func equalMember(aRaw []byte, a *jsoncNode, bRaw []byte, b *jsoncNode, field string) bool {
	if field != "apiKey" {
		return equalNode(aRaw, a, bRaw, b, field == "models")
	}
	left, leftOK := decodeNodeString(aRaw, a)
	defer clear(left)
	right, rightOK := decodeNodeString(bRaw, b)
	defer clear(right)
	return leftOK && rightOK && !bytes.Contains(left, []byte("{env:")) && !bytes.Contains(left, []byte("{file:")) && connectionKeysEqual(left, right)
}

func canonicalWithKey(raw []byte, root *jsoncNode, key []byte, models []ModelDescriptor, baseURL string) bool {
	owned, found, err := ownedMember(root)
	if err != nil || !found {
		return false
	}
	canonical, err := canonicalProvider(key, models, baseURL)
	if err != nil {
		return false
	}
	defer clear(canonical)
	expected, err := parseJSONC(canonical)
	return err == nil && equalNode(raw, owned.value, canonical, expected, false)
}

func stringMember(raw []byte, node *jsoncNode, field string) ([]byte, bool) {
	m, found, err := findUniqueMember(node, field)
	if err != nil || !found {
		return nil, false
	}
	return decodeNodeString(raw, m.value)
}

// retainedProviderKey validates the retained shape, including all model fields,
// before returning the key.
func (port *platformPort) retainedProviderKey(raw []byte, owned *jsoncNode) ([]byte, bool) {
	settings, found, err := findUniqueMember(owned, "settings")
	if err != nil || !found {
		return nil, false
	}
	key, keyOK := stringMember(raw, settings.value, "apiKey")
	if !keyOK || len(key) == 0 {
		clear(key)
		return nil, false
	}
	models, found, err := findUniqueMember(owned, "models")
	if err != nil || !found || models.value.kind != jsoncObject || len(models.value.object.members) == 0 {
		clear(key)
		return nil, false
	}
	previous := make([]ModelDescriptor, 0, len(models.value.object.members))
	seen := map[string]bool{}
	for _, member := range models.value.object.members {
		if member.key == "" || seen[member.key] {
			clear(key)
			return nil, false
		}
		seen[member.key] = true
		name, ok := stringMember(raw, member.value, "name")
		if !ok || len(name) == 0 {
			clear(name)
			clear(key)
			return nil, false
		}
		model := ModelDescriptor{ID: member.key, Name: string(name)}
		clear(name)
		capabilities, found, err := findUniqueMember(member.value, "capabilities")
		if err != nil || !found {
			clear(key)
			return nil, false
		}
		input, found, err := findUniqueMember(capabilities.value, "input")
		if err != nil || !found || input.value.kind != jsoncArray {
			clear(key)
			return nil, false
		}
		// The full comparison below validates the array values and order.
		model.ImageInput = len(input.value.array) == 2
		limit, found, err := findUniqueMember(member.value, "limit")
		if err != nil || !found || limit.value.kind != jsoncObject {
			clear(key)
			return nil, false
		}
		for _, field := range []struct {
			name   string
			target *TokenLimit
		}{{"context", &model.ContextWindow}, {"output", &model.OutputTokenLimit}} {
			value, found, err := findUniqueMember(limit.value, field.name)
			if err != nil {
				clear(key)
				return nil, false
			}
			if !found {
				continue
			}
			if value.value.kind != jsoncScalar || value.value.scalarKind != 'n' {
				clear(key)
				return nil, false
			}
			number, err := strconv.ParseUint(string(raw[value.value.start:value.value.end]), 10, 64)
			if err != nil {
				clear(key)
				return nil, false
			}
			*field.target, err = NewTokenLimit(number)
			if err != nil {
				clear(key)
				return nil, false
			}
		}
		previous = append(previous, model)
	}
	canonical, err := canonicalProvider(key, previous, port.baseURL)
	if err != nil {
		clear(key)
		return nil, false
	}
	defer clear(canonical)
	expected, err := parseJSONC(canonical)
	if err != nil || !equalNode(raw, owned, canonical, expected, false) {
		clear(key)
		return nil, false
	}
	return key, true
}

func spliceReplace(raw []byte, start, end int, replacement []byte) []byte {
	result := make([]byte, 0, len(raw)-(end-start)+len(replacement))
	result = append(result, raw[:start]...)
	result = append(result, replacement...)
	return append(result, raw[end:]...)
}

func insertMember(raw []byte, object *jsoncObjectValue, pair []byte) []byte {
	return insertMemberInto(raw, object, pair, nil)
}

func insertMemberInto(raw []byte, object *jsoncObjectValue, pair, insertion []byte) []byte {
	newline := []byte("\n")
	if bytes.Contains(raw, []byte("\r\n")) {
		newline = []byte("\r\n")
	}
	// Insert before the closing line without moving its comments/indentation.
	position := object.close
	lineStart := bytes.LastIndexByte(raw[:position], '\n') + 1
	indent := []byte("  ")
	if len(object.members) > 0 {
		first := object.members[0].keyStart
		start := bytes.LastIndexByte(raw[:first], '\n') + 1
		if horizontalWhitespace(raw[start:first]) {
			indent = bytes.Clone(raw[start:first])
		}
	}
	closingLine := lineStart > object.open && horizontalWhitespace(raw[lineStart:position])
	if closingLine {
		position = lineStart
	}
	needed := len(indent) + len(pair) + 1 + len(newline)
	if cap(insertion) < needed {
		insertion = make([]byte, 0, needed)
	} else {
		insertion = insertion[:0]
	}
	defer func() { clear(insertion[:cap(insertion)]) }()
	if closingLine {
		insertion = append(insertion, indent...)
	}
	insertion = append(insertion, pair...)
	if len(object.members) > 0 && object.members[len(object.members)-1].comma >= 0 {
		insertion = append(insertion, ',')
	}
	if closingLine {
		insertion = append(insertion, newline...)
	}
	result := spliceReplace(raw, position, position, insertion)
	if len(object.members) > 0 {
		last := object.members[len(object.members)-1]
		if last.comma < 0 {
			withComma := spliceReplace(result, last.value.end, last.value.end, []byte(","))
			clear(result)
			return withComma
		}
	}
	return result
}

func horizontalWhitespace(raw []byte) bool { return len(bytes.Trim(raw, " \t\r")) == 0 }

func spliceConnected(raw []byte, root *jsoncNode, key []byte, models []ModelDescriptor, baseURL string) ([]byte, error) {
	provider, err := canonicalProvider(key, models, baseURL)
	if err != nil {
		return nil, err
	}
	defer clear(provider)
	const ownedPrefix = `"w8ro.com":`
	pair := make([]byte, 0, len(ownedPrefix)+len(provider))
	pair = append(pair, ownedPrefix...)
	pair = append(pair, provider...)
	defer clear(pair)
	if root == nil {
		const prefix = "{\n  \"$schema\": \"" + schemaURL + "\",\n  \"providers\": {\n    "
		const suffix = "\n  }\n}\n"
		candidate := make([]byte, 0, len(prefix)+len(pair)+len(suffix))
		candidate = append(candidate, prefix...)
		candidate = append(candidate, pair...)
		candidate = append(candidate, suffix...)
		return candidate, nil
	}
	providers, found, err := findUniqueMember(root, "providers")
	if err != nil {
		return nil, err
	}
	if !found {
		const providersPrefix = `"providers":{`
		newPair := make([]byte, 0, len(providersPrefix)+len(pair)+1)
		newPair = append(newPair, providersPrefix...)
		newPair = append(newPair, pair...)
		newPair = append(newPair, '}')
		defer clear(newPair)
		return insertMember(raw, root.object, newPair), nil
	}
	if providers.value.kind != jsoncObject {
		return nil, errConfigInvalid
	}
	owned, found, err := findUniqueMember(providers.value, CustomEndpointName)
	if err != nil {
		return nil, err
	}
	if !found {
		return insertMember(raw, providers.value.object, pair), nil
	}
	return spliceReplace(raw, owned.value.start, owned.value.end, provider), nil
}

func spliceDisconnected(raw []byte, root *jsoncNode) ([]byte, error) {
	providers, found, err := findUniqueMember(root, "providers")
	if err != nil || !found {
		return bytes.Clone(raw), err
	}
	members := providers.value.object.members
	for i, member := range members {
		if member.key != CustomEndpointName {
			continue
		}
		start, end := member.keyStart, member.value.end
		comma := member.comma
		if comma < 0 && i > 0 {
			comma = members[i-1].comma
		}
		// Delete the delimiter separately: comments between value and comma
		// are foreign trivia and must survive scoped removal.
		lineStart := bytes.LastIndexByte(raw[:start], '\n') + 1
		ownEnd := end
		if member.comma >= 0 && horizontalWhitespace(raw[end:member.comma]) {
			ownEnd = member.comma + 1
		}
		lineEnd := bytes.IndexByte(raw[ownEnd:], '\n')
		if lineEnd >= 0 && horizontalWhitespace(raw[lineStart:start]) && horizontalWhitespace(raw[ownEnd:ownEnd+lineEnd]) {
			start, end = lineStart, ownEnd+lineEnd+1
			if comma >= start && comma < end {
				comma = -1
			}
		}
		var result []byte
		if comma >= end {
			withoutComma := spliceReplace(raw, comma, comma+1, nil)
			result = spliceReplace(withoutComma, start, end, nil)
			clear(withoutComma)
		} else {
			result = spliceReplace(raw, start, end, nil)
			if comma >= 0 && comma < start {
				withoutComma := spliceReplace(result, comma, comma+1, nil)
				clear(result)
				result = withoutComma
			}
		}
		return result, nil
	}
	return bytes.Clone(raw), nil
}
