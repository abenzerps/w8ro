package hermes

import (
	"bytes"
	"encoding/json"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

type yamlLine struct {
	number  int
	indent  int
	content []byte
	// lineStart/lineEnd are raw byte offsets bounding this physical line
	// within the document: lineStart is the first byte of the line's own
	// indentation, lineEnd is the first byte of whatever follows (the next
	// physical line, or len(raw) at end of file with no trailing
	// terminator). Any blank or comment-only physical lines between this
	// semantic line and the next are excluded from both ends, so they are
	// never swallowed by a span computed from consecutive yamlLine entries.
	lineStart int
	lineEnd   int
}

type yamlParser struct {
	lines  []yamlLine
	budget nodeBudget
}

// yamlRootStrictKeys are the top-level keys that stay fully, recursively
// strict-parsed under the bounded lexical envelope (Option A): the host
// fallback/auxiliary/compression risk inputs and the legacy custom_providers
// sequence that needs ambiguity detection against the owned w8ro.com entry.
// "providers" itself is handled separately (see parseProvidersValue) since
// only its w8ro.com entry is owned; every other top-level key is treated as
// an opaque, byte-exact-preserved span.
var yamlRootStrictKeys = map[string]bool{
	"fallback_providers": true,
	"fallback_model":     true,
	"auxiliary":          true,
	"compression":        true,
	"custom_providers":   true,
}

func parseYAML(raw []byte) (*configNode, error) {
	if !validateUTF8(raw) {
		return nil, inspectError(CodeInvalid)
	}
	lines, err := lexYAMLLines(raw)
	if err != nil {
		return nil, err
	}
	if len(lines) == 0 || lines[0].indent != 0 || isYAMLSequenceLine(lines[0].content) {
		return nil, inspectError(CodeInvalid)
	}

	parser := &yamlParser{lines: lines}
	root, next, err := parser.parseRootMapping(0, 0, 0)
	if err != nil {
		return nil, err
	}
	if next != len(lines) || root.kind != nodeMapping {
		return nil, inspectError(CodeInvalid)
	}
	return root, nil
}

// parseRootMapping shallow-scans the top-level document mapping: each entry's
// key is read (so duplicates and malformed keys still fail closed), but only
// allowlisted keys are recursively strict-parsed. "providers" gets the
// special owned-entry treatment; every other key's value is skipped as an
// opaque, byte-exact span without being interpreted at all, which is what
// lets unrelated top-level sections use flow/anchor/alias/tag/block-scalar
// syntax the strict grammar below does not otherwise support.
func (parser *yamlParser) parseRootMapping(index, indent, depth int) (*configNode, int, error) {
	if err := parser.budget.take(); err != nil {
		return nil, index, err
	}
	entries := make([]mappingEntry, 0)
	seen := make(map[string]struct{})
	for index < len(parser.lines) {
		line := parser.lines[index]
		if line.indent < indent {
			break
		}
		if line.indent > indent || isYAMLSequenceLine(line.content) {
			return nil, index, inspectError(CodeInvalid)
		}

		key, valueRaw, hasValue, err := splitYAMLMapping(line.content)
		if err != nil {
			return nil, index, err
		}
		if _, duplicate := seen[key]; duplicate {
			return nil, index, inspectError(CodeInvalid)
		}
		seen[key] = struct{}{}
		spanStart := line.lineStart
		index++

		var value *configNode
		switch {
		case key == "providers":
			value, index, err = parser.parseProvidersValue(index, indent, depth, valueRaw, hasValue)
		case yamlRootStrictKeys[key]:
			value, index, err = parser.parseMappingValue(index, indent, depth, valueRaw, hasValue)
		default:
			index, err = parser.skipOpaqueBlock(index, indent)
		}
		if err != nil {
			return nil, index, err
		}
		entries = append(entries, mappingEntry{
			key:       key,
			value:     value,
			spanStart: spanStart,
			spanEnd:   parser.spanEnd(index),
		})
	}
	return mappingNode(entries), index, nil
}

// parseProvidersValue mirrors parseMappingValue's inline/absent/nested-block
// dispatch exactly, except a nested block-mapping value is shallow-scanned
// by parseProvidersMapping instead of the fully recursive parseMapping. A
// nested block-sequence keeps the legacy fully strict parseSequence path
// unchanged, since sequence-form providers entries have no key to locate an
// owned entry by and are not part of the owned-entry contract.
func (parser *yamlParser) parseProvidersValue(
	index, indent, depth int,
	valueRaw []byte,
	hasValue bool,
) (*configNode, int, error) {
	if hasValue {
		if valueRaw[0] == '\'' && !completeSingleQuotedYAML(valueRaw) {
			return parser.consumeSingleQuoted(valueRaw, index, indent)
		}
		value, err := parser.parseScalar(valueRaw)
		if err != nil {
			return nil, index, err
		}
		if index < len(parser.lines) && parser.lines[index].indent > indent {
			return parser.consumePlainContinuations(value, index, indent)
		}
		// A bare (non-continued) plain-scalar YAML null literal — "null" in
		// any case, or "~" — is accepted-shape null for the providers
		// position, exactly like an absent/implicit-null "providers:" line:
		// both are treated identically by projectConfig and by the Apply
		// splice's providers-empty branch. A quoted "null" (e.g. "null" or
		// 'null') is a literal string, not this literal, and is left
		// unchanged as a plain scalar — which is unsupported for the
		// providers position exactly as it already was.
		if isYAMLNullLiteralScalar(value) {
			return nullNode(), index, nil
		}
		return value, index, nil
	}
	if index >= len(parser.lines) || parser.lines[index].indent <= indent {
		if err := parser.budget.take(); err != nil {
			return nil, index, err
		}
		return nullNode(), index, nil
	}
	if parser.lines[index].indent != indent+2 {
		return nil, index, inspectError(CodeInvalid)
	}
	if depth+1 > maxNestingDepth {
		return nil, index, inspectError(CodeTooLarge)
	}
	if isYAMLSequenceLine(parser.lines[index].content) {
		return parser.parseSequence(index, indent+2, depth+1)
	}
	return parser.parseProvidersMapping(index, indent+2, depth+1)
}

// parseProvidersMapping shallow-scans the direct entries of a block-form
// providers mapping. The owned w8ro.com entry is recursively strict-parsed
// exactly as before; every sibling entry's value is skipped as an opaque
// span without validating its internal shape, so anchors/aliases/tags/flow
// collections/simple block scalars anywhere in a sibling provider's value do
// not block Inspect/Apply. Sibling keys still go through splitYAMLMapping,
// so a malformed/undecodable sibling key still fails closed.
func (parser *yamlParser) parseProvidersMapping(index, indent, depth int) (*configNode, int, error) {
	if err := parser.budget.take(); err != nil {
		return nil, index, err
	}
	entries := make([]mappingEntry, 0)
	seen := make(map[string]struct{})
	for index < len(parser.lines) {
		line := parser.lines[index]
		if line.indent < indent {
			break
		}
		if line.indent > indent || isYAMLSequenceLine(line.content) {
			return nil, index, inspectError(CodeInvalid)
		}

		key, valueRaw, hasValue, err := splitYAMLMapping(line.content)
		if err != nil {
			return nil, index, err
		}
		if _, duplicate := seen[key]; duplicate {
			return nil, index, inspectError(CodeInvalid)
		}
		seen[key] = struct{}{}
		spanStart := line.lineStart
		index++

		var value *configNode
		if key == CustomEndpointName {
			value, index, err = parser.parseMappingValue(index, indent, depth, valueRaw, hasValue)
		} else {
			index, err = parser.skipOpaqueBlock(index, indent)
		}
		if err != nil {
			return nil, index, err
		}
		entries = append(entries, mappingEntry{
			key:       key,
			value:     value,
			spanStart: spanStart,
			spanEnd:   parser.spanEnd(index),
		})
	}
	return mappingNode(entries), index, nil
}

// skipOpaqueBlock fast-forwards past an entry's value without interpreting
// it: any physical line more indented than the owning entry's key is part of
// that entry's opaque span, regardless of its own internal syntax. Budget
// accounting still applies so an adversarial number of opaque lines remains
// bounded exactly like strict-parsed content.
func (parser *yamlParser) skipOpaqueBlock(index, indent int) (int, error) {
	for index < len(parser.lines) && parser.lines[index].indent > indent {
		if err := parser.budget.take(); err != nil {
			return index, err
		}
		index++
	}
	return index, nil
}

// spanEnd reports the byte offset marking the end of the span made up of
// lines [0,index) consumed so far, i.e. the start of whatever comes next.
func (parser *yamlParser) spanEnd(index int) int {
	if index == 0 {
		return 0
	}
	return parser.lines[index-1].lineEnd
}

type quoteState uint8

const (
	quoteNone quoteState = iota
	quoteSingle
	quoteDouble
)

func isBlockScalarHeader(val []byte) bool {
	if len(val) == 0 {
		return false
	}
	if val[0] != '|' && val[0] != '>' {
		return false
	}
	idx := 1
	hasChomp := false
	hasIndent := false
	for idx < len(val) {
		b := val[idx]
		if b == '+' || b == '-' {
			if hasChomp {
				return false
			}
			hasChomp = true
			idx++
			continue
		}
		if b >= '1' && b <= '9' {
			if hasIndent {
				return false
			}
			hasIndent = true
			idx++
			continue
		}
		break
	}
	rest := val[idx:]
	if len(rest) == 0 {
		return true
	}
	if rest[0] != ' ' {
		return false
	}
	rest = bytes.TrimLeft(rest, " ")
	if len(rest) == 0 {
		return true
	}
	return rest[0] == '#'
}

func lexYAMLLines(raw []byte) ([]yamlLine, error) {
	capacity := bytes.Count(raw, []byte{'\n'}) + 1
	if capacity > maxNodeCount {
		capacity = maxNodeCount
	}
	lines := make([]yamlLine, 0, capacity)
	lineNumber := 0
	qState := quoteNone
	quoteParentIndent := -1
	blockScalarIndent := -1
	var escaped bool

	for offset := 0; offset <= len(raw); {
		lineNumber++
		end := bytes.IndexByte(raw[offset:], '\n')
		hasNewline := end >= 0
		if end < 0 {
			end = len(raw)
		} else {
			end += offset
		}
		line := raw[offset:end]
		if len(line) > 0 && line[len(line)-1] == '\r' {
			line = line[:len(line)-1]
		}
		if len(line) > maxLineBytes {
			return nil, inspectError(CodeTooLarge)
		}

		indent := 0
		for indent < len(line) && line[indent] == ' ' {
			indent++
		}
		if indent < len(line) && line[indent] == '\t' {
			return nil, inspectError(CodeInvalid)
		}
		if indent%2 != 0 {
			return nil, inspectError(CodeInvalid)
		}
		if bytes.ContainsRune(line[indent:], '\t') {
			return nil, inspectError(CodeInvalid)
		}

		isBlank := len(bytes.TrimSpace(line)) == 0

		nextOffset := end
		if end < len(raw) {
			nextOffset = end + 1
		}

		// Case 1: Inside block scalar
		if blockScalarIndent >= 0 {
			if isBlank {
				// Blank physical lines preserve block scalar state; not emitted.
				if end == len(raw) {
					break
				}
				offset = end + 1
				continue
			}
			if indent > blockScalarIndent {
				// Block scalar payload: indent > blockScalarIndent.
				if len(lines) >= maxNodeCount {
					return nil, inspectError(CodeTooLarge)
				}
				lines = append(lines, yamlLine{
					number:    lineNumber,
					indent:    indent,
					content:   bytes.TrimRight(line[indent:], " "),
					lineStart: offset,
					lineEnd:   nextOffset,
				})
				if end == len(raw) {
					break
				}
				offset = end + 1
				continue
			}
			// First non-empty line with indent <= headerIndent terminates block scalar.
			blockScalarIndent = -1
			// Re-evaluated in document context in the same iteration below.
		}

		// Case 2: Multiline quote active
		if qState != quoteNone {
			if isBlank {
				// Blank physical lines preserve quote state; not emitted.
				if end == len(raw) {
					break
				}
				offset = end + 1
				continue
			}
			if indent <= quoteParentIndent {
				// Dedented or sibling line while quote is still open: fail-closed unclosed quote.
				return nil, inspectError(CodeInvalid)
			}

			// Valid continuation line
			content := line[indent:]
			contentEnd := len(content)
			closedOnLine := false
			escaped = false // Escaped newline was consumed when advancing to this line.

			if qState == quoteDouble {
				for i := 0; i < len(content); i++ {
					b := content[i]
					if escaped {
						escaped = false
						continue
					}
					if b == '\\' {
						escaped = true
						continue
					}
					if b == '"' {
						qState = quoteNone
						quoteParentIndent = -1
						closedOnLine = true
						for j := i + 1; j < len(content); j++ {
							if content[j] == '#' && (content[j-1] == ' ' || content[j-1] == '\t') {
								contentEnd = j
								break
							}
						}
						break
					}
				}
			} else if qState == quoteSingle {
				for i := 0; i < len(content); i++ {
					b := content[i]
					if b == '\'' {
						if i+1 < len(content) && content[i+1] == '\'' {
							i++
							continue
						}
						qState = quoteNone
						quoteParentIndent = -1
						closedOnLine = true
						for j := i + 1; j < len(content); j++ {
							if content[j] == '#' && (content[j-1] == ' ' || content[j-1] == '\t') {
								contentEnd = j
								break
							}
						}
						break
					}
				}
			}

			if !closedOnLine {
				if qState == quoteDouble && escaped {
					if !hasNewline {
						return nil, inspectError(CodeInvalid)
					}
				}
			}

			content = bytes.TrimRight(content[:contentEnd], " ")
			if len(bytes.TrimSpace(content)) != 0 {
				if len(lines) >= maxNodeCount {
					return nil, inspectError(CodeTooLarge)
				}
				lines = append(lines, yamlLine{
					number:    lineNumber,
					indent:    indent,
					content:   content,
					lineStart: offset,
					lineEnd:   nextOffset,
				})
			}
			if end == len(raw) {
				break
			}
			offset = end + 1
			continue
		}

		// Case 3: Normal document context (qState == quoteNone && blockScalarIndent == -1)
		// A comment-only physical line has no scalar value to dispatch. Global
		// indentation/tab checks above still apply; literal payloads were handled
		// before this point and must retain their leading hash bytes.
		if isBlank || line[indent] == '#' {
			if end == len(raw) {
				break
			}
			offset = end + 1
			continue
		}

		content := line[indent:]

		// Outside literal context, check document markers/directives at ANY indentation (comment-aware):
		markerContent := content
		for j := 0; j < len(content); j++ {
			if content[j] == '#' && (j == 0 || content[j-1] == ' ' || content[j-1] == '\t') {
				markerContent = content[:j]
				break
			}
		}
		trimmed := bytes.TrimSpace(markerContent)
		if bytes.Equal(trimmed, []byte("---")) ||
			bytes.Equal(trimmed, []byte("...")) ||
			(len(trimmed) > 0 && trimmed[0] == '%') {
			return nil, inspectError(CodeUnsupported)
		}

		// Find potential scalar value position:
		isSeq := isYAMLSequenceLine(content)
		var val []byte
		var valStart int
		parentIndent := indent

		if isSeq {
			afterSeq := content[1:]
			if len(afterSeq) > 0 && afterSeq[0] == ' ' {
				afterSeq = afterSeq[1:]
			}
			seqColon := yamlMappingSeparator(afterSeq)
			if seqColon >= 0 {
				rawAfterColon := afterSeq[seqColon+1:]
				trimmedVal := bytes.TrimLeft(rawAfterColon, " ")
				val = trimmedVal
				valStart = (len(content) - len(afterSeq)) + seqColon + 1 + (len(rawAfterColon) - len(trimmedVal))
				parentIndent = indent + 2
			} else {
				trimmedVal := bytes.TrimLeft(afterSeq, " ")
				val = trimmedVal
				valStart = (len(content) - len(afterSeq)) + (len(afterSeq) - len(trimmedVal))
				parentIndent = indent
			}
		} else {
			colon := yamlMappingSeparator(content)
			if colon >= 0 {
				rawAfterColon := content[colon+1:]
				trimmedVal := bytes.TrimLeft(rawAfterColon, " ")
				val = trimmedVal
				valStart = colon + 1 + (len(rawAfterColon) - len(trimmedVal))
				parentIndent = indent
			} else {
				if content[0] == '"' {
					// Line starts with quote but has no mapping colon separator on this line: unclosed/invalid key.
					return nil, inspectError(CodeInvalid)
				}
				val = nil
			}
		}

		// Check if value is a block scalar header:
		if isBlockScalarHeader(val) {
			blockScalarIndent = indent
			// Strip trailing comment from header line if present:
			contentEnd := len(content)
			for j := valStart; j < len(content); j++ {
				if content[j] == '#' && (j == 0 || content[j-1] == ' ' || content[j-1] == '\t') {
					contentEnd = j
					break
				}
			}
			content = bytes.TrimRight(content[:contentEnd], " ")
			if len(bytes.TrimSpace(content)) != 0 {
				if len(lines) >= maxNodeCount {
					return nil, inspectError(CodeTooLarge)
				}
				lines = append(lines, yamlLine{
					number:    lineNumber,
					indent:    indent,
					content:   content,
					lineStart: offset,
					lineEnd:   nextOffset,
				})
			}
			if end == len(raw) {
				break
			}
			offset = end + 1
			continue
		}

		// Check if value starts a quoted scalar:
		if len(val) > 0 && (val[0] == '"' || val[0] == '\'') {
			targetQuote := val[0]
			escaped = false
			closed := false
			contentEnd := len(content)
			for i := valStart + 1; i < len(content); i++ {
				b := content[i]
				if targetQuote == '"' {
					if escaped {
						escaped = false
						continue
					}
					if b == '\\' {
						escaped = true
						continue
					}
					if b == '"' {
						closed = true
						for j := i + 1; j < len(content); j++ {
							if content[j] == '#' && (content[j-1] == ' ' || content[j-1] == '\t') {
								contentEnd = j
								break
							}
						}
						break
					}
				} else {
					if b == '\'' {
						if i+1 < len(content) && content[i+1] == '\'' {
							i++
							continue
						}
						closed = true
						for j := i + 1; j < len(content); j++ {
							if content[j] == '#' && (content[j-1] == ' ' || content[j-1] == '\t') {
								contentEnd = j
								break
							}
						}
						break
					}
				}
			}

			if closed {
				content = bytes.TrimRight(content[:contentEnd], " ")
			} else {
				if targetQuote == '"' {
					qState = quoteDouble
				} else {
					qState = quoteSingle
				}
				quoteParentIndent = parentIndent
				if targetQuote == '"' && escaped {
					if !hasNewline {
						return nil, inspectError(CodeInvalid)
					}
				}
				content = bytes.TrimRight(content, " ")
			}
		} else {
			// Plain scalar or unquoted line: strip trailing comment outside quotes
			contentEnd := len(content)
			for j := 0; j < len(content); j++ {
				if content[j] == '#' && (j == 0 || content[j-1] == ' ' || content[j-1] == '\t') {
					contentEnd = j
					break
				}
			}
			content = bytes.TrimRight(content[:contentEnd], " ")
		}

		if len(bytes.TrimSpace(content)) != 0 {
			if len(lines) >= maxNodeCount {
				return nil, inspectError(CodeTooLarge)
			}
			lines = append(lines, yamlLine{
				number:    lineNumber,
				indent:    indent,
				content:   content,
				lineStart: offset,
				lineEnd:   nextOffset,
			})
		}

		if end == len(raw) {
			break
		}
		offset = end + 1
	}

	if qState != quoteNone {
		return nil, inspectError(CodeInvalid)
	}
	return lines, nil
}

func (parser *yamlParser) parseBlock(index, indent, depth int) (*configNode, int, error) {
	if depth > maxNestingDepth {
		return nil, index, inspectError(CodeTooLarge)
	}
	if index >= len(parser.lines) || parser.lines[index].indent != indent {
		return nil, index, inspectError(CodeInvalid)
	}
	if isYAMLSequenceLine(parser.lines[index].content) {
		return parser.parseSequence(index, indent, depth)
	}
	return parser.parseMapping(index, indent, depth)
}

func (parser *yamlParser) parseMapping(index, indent, depth int) (*configNode, int, error) {
	if err := parser.budget.take(); err != nil {
		return nil, index, err
	}
	entries := make([]mappingEntry, 0)
	seen := make(map[string]struct{})
	for index < len(parser.lines) {
		line := parser.lines[index]
		if line.indent < indent {
			break
		}
		if line.indent > indent || isYAMLSequenceLine(line.content) {
			return nil, index, inspectError(CodeInvalid)
		}

		key, valueRaw, hasValue, err := splitYAMLMapping(line.content)
		if err != nil {
			return nil, index, err
		}
		if _, duplicate := seen[key]; duplicate {
			return nil, index, inspectError(CodeInvalid)
		}
		seen[key] = struct{}{}
		index++

		value, next, err := parser.parseMappingValue(index, indent, depth, valueRaw, hasValue)
		if err != nil {
			return nil, index, err
		}
		index = next
		entries = append(entries, mappingEntry{
			key: key, value: value, spanStart: line.lineStart, spanEnd: parser.spanEnd(index),
		})
	}
	return mappingNode(entries), index, nil
}

func (parser *yamlParser) parseMappingValue(
	index, indent, depth int,
	valueRaw []byte,
	hasValue bool,
) (*configNode, int, error) {
	if hasValue {
		if valueRaw[0] == '\'' && !completeSingleQuotedYAML(valueRaw) {
			return parser.consumeSingleQuoted(valueRaw, index, indent)
		}
		value, err := parser.parseScalar(valueRaw)
		if err != nil {
			return nil, index, err
		}
		if index < len(parser.lines) && parser.lines[index].indent > indent {
			return parser.consumePlainContinuations(value, index, indent)
		}
		return value, index, nil
	}
	if index >= len(parser.lines) || parser.lines[index].indent <= indent {
		if err := parser.budget.take(); err != nil {
			return nil, index, err
		}
		return nullNode(), index, nil
	}
	if parser.lines[index].indent != indent+2 {
		return nil, index, inspectError(CodeInvalid)
	}
	return parser.parseBlock(index, indent+2, depth+1)
}

func (parser *yamlParser) parseSequence(index, indent, depth int) (*configNode, int, error) {
	if err := parser.budget.take(); err != nil {
		return nil, index, err
	}
	values := make([]*configNode, 0)
	for index < len(parser.lines) {
		line := parser.lines[index]
		if line.indent < indent {
			break
		}
		if line.indent > indent || !isYAMLSequenceLine(line.content) {
			return nil, index, inspectError(CodeInvalid)
		}
		rest := bytes.TrimSpace(line.content[1:])
		index++

		var value *configNode
		var err error
		switch {
		case len(rest) == 0:
			if index < len(parser.lines) && parser.lines[index].indent > indent {
				if parser.lines[index].indent != indent+2 {
					return nil, index, inspectError(CodeInvalid)
				}
				value, index, err = parser.parseBlock(index, indent+2, depth+1)
			} else {
				err = parser.budget.take()
				value = nullNode()
			}
		case hasYAMLMappingSeparator(rest):
			value, index, err = parser.parseSequenceMapping(rest, index, indent+2, depth+1)
		default:
			if rest[0] == '\'' && !completeSingleQuotedYAML(rest) {
				value, index, err = parser.consumeSingleQuoted(rest, index, indent)
			} else {
				value, err = parser.parseScalar(rest)
			}
			if err == nil && index < len(parser.lines) && parser.lines[index].indent > indent {
				value, index, err = parser.consumePlainContinuations(value, index, indent)
			}
		}
		if err != nil {
			return nil, index, err
		}
		values = append(values, value)
	}
	return sequenceNode(values), index, nil
}

func (parser *yamlParser) parseSequenceMapping(
	first []byte,
	index, indent, depth int,
) (*configNode, int, error) {
	if depth > maxNestingDepth {
		return nil, index, inspectError(CodeTooLarge)
	}
	if err := parser.budget.take(); err != nil {
		return nil, index, err
	}
	entries := make([]mappingEntry, 0)
	seen := make(map[string]struct{})

	appendEntry := func(content []byte) error {
		key, valueRaw, hasValue, err := splitYAMLMapping(content)
		if err != nil {
			return err
		}
		if _, duplicate := seen[key]; duplicate {
			return inspectError(CodeInvalid)
		}
		seen[key] = struct{}{}

		if hasValue {
			var value *configNode
			var scalarErr error
			if valueRaw[0] == '\'' && !completeSingleQuotedYAML(valueRaw) {
				value, index, scalarErr = parser.consumeSingleQuoted(valueRaw, index, indent)
			} else {
				value, scalarErr = parser.parseScalar(valueRaw)
			}
			if scalarErr != nil {
				return scalarErr
			}
			if index < len(parser.lines) && parser.lines[index].indent > indent {
				var next int
				value, next, scalarErr = parser.consumePlainContinuations(value, index, indent)
				if scalarErr != nil {
					return scalarErr
				}
				index = next
			}
			entries = append(entries, mappingEntry{key: key, value: value})
			return nil
		}

		if index < len(parser.lines) && parser.lines[index].indent > indent {
			if parser.lines[index].indent != indent+2 {
				return inspectError(CodeInvalid)
			}
			value, next, childErr := parser.parseBlock(index, indent+2, depth+1)
			if childErr != nil {
				return childErr
			}
			index = next
			entries = append(entries, mappingEntry{key: key, value: value})
			return nil
		}
		if err := parser.budget.take(); err != nil {
			return err
		}
		entries = append(entries, mappingEntry{key: key, value: nullNode()})
		return nil
	}

	if err := appendEntry(first); err != nil {
		return nil, index, err
	}
	for index < len(parser.lines) && parser.lines[index].indent == indent {
		if isYAMLSequenceLine(parser.lines[index].content) {
			return nil, index, inspectError(CodeInvalid)
		}
		content := parser.lines[index].content
		index++
		if err := appendEntry(content); err != nil {
			return nil, index, err
		}
	}
	if index < len(parser.lines) && parser.lines[index].indent > indent {
		return nil, index, inspectError(CodeInvalid)
	}
	return mappingNode(entries), index, nil
}

func (parser *yamlParser) parseScalar(raw []byte) (*configNode, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return nil, inspectError(CodeInvalid)
	}
	if err := parser.budget.take(); err != nil {
		return nil, err
	}
	if bytes.Equal(raw, []byte("{}")) {
		return mappingNode(nil), nil
	}
	if bytes.Equal(raw, []byte("[]")) {
		return sequenceNode(nil), nil
	}
	if raw[0] == '"' {
		if !validDoubleQuotedYAML(raw) {
			return nil, inspectError(CodeInvalid)
		}
		return scalarNode(raw, scalarDoubleQuoted), nil
	}
	if raw[0] == '\'' {
		if !validSingleQuotedYAML(raw) {
			return nil, inspectError(CodeInvalid)
		}
		return scalarNode(raw, scalarSingleQuoted), nil
	}
	if unsupportedPlainYAML(raw) {
		return nil, inspectError(CodeUnsupported)
	}
	return scalarNode(raw, scalarPlain), nil
}

func (parser *yamlParser) consumeSingleQuoted(
	first []byte,
	index, parentIndent int,
) (*configNode, int, error) {
	if err := parser.budget.take(); err != nil {
		return nil, index, err
	}
	parts := [][]byte{bytes.TrimSpace(first)}
	for index < len(parser.lines) {
		line := parser.lines[index]
		if line.indent != parentIndent+2 {
			return nil, index, inspectError(CodeInvalid)
		}
		part := bytes.TrimSpace(line.content)
		if len(part) == 0 {
			return nil, index, inspectError(CodeInvalid)
		}
		if err := parser.budget.take(); err != nil {
			return nil, index, err
		}
		parts = append(parts, part)
		index++
		if closesSingleQuotedYAML(part) {
			node := scalarNode(nil, scalarSingleQuoted)
			node.parts = parts
			return node, index, nil
		}
	}
	return nil, index, inspectError(CodeInvalid)
}

func (parser *yamlParser) consumePlainContinuations(
	node *configNode,
	index, parentIndent int,
) (*configNode, int, error) {
	if node == nil || node.kind != nodeScalar || node.style != scalarPlain {
		return nil, index, inspectError(CodeInvalid)
	}
	parts := [][]byte{node.raw}
	for index < len(parser.lines) && parser.lines[index].indent > parentIndent {
		line := parser.lines[index]
		if line.indent != parentIndent+2 ||
			isYAMLSequenceLine(line.content) ||
			hasYAMLMappingSeparator(line.content) {
			return nil, index, inspectError(CodeInvalid)
		}
		raw := bytes.TrimSpace(line.content)
		if len(raw) == 0 {
			return nil, index, inspectError(CodeInvalid)
		}
		if err := parser.budget.take(); err != nil {
			return nil, index, err
		}
		parts = append(parts, raw)
		index++
	}
	node.raw = nil
	node.parts = parts
	return node, index, nil
}

func splitYAMLMapping(content []byte) (string, []byte, bool, error) {
	colon := yamlMappingSeparator(content)
	if colon < 0 {
		return "", nil, false, inspectError(CodeInvalid)
	}
	rawKey := bytes.TrimSpace(content[:colon])
	if len(rawKey) == 0 || len(rawKey) > maxKeyBytes || bytes.Equal(rawKey, []byte("<<")) {
		return "", nil, false, inspectError(CodeInvalid)
	}

	var key string
	if rawKey[0] == '"' {
		if !validDoubleQuotedYAML(rawKey) {
			return "", nil, false, inspectError(CodeInvalid)
		}
		var decoded string
		if err := json.Unmarshal(rawKey, &decoded); err != nil {
			return "", nil, false, inspectError(CodeInvalid)
		}
		key = decoded
	} else {
		if rawKey[0] == '\'' || unsupportedPlainYAML(rawKey) {
			return "", nil, false, inspectError(CodeUnsupported)
		}
		key = string(rawKey)
	}
	if key == "" || len(key) > maxKeyBytes || strings.ContainsAny(key, "\r\n\x00") {
		return "", nil, false, inspectError(CodeInvalid)
	}

	value := bytes.TrimSpace(content[colon+1:])
	return key, value, len(value) != 0, nil
}

func isYAMLSequenceLine(content []byte) bool {
	return len(content) != 0 && content[0] == '-' &&
		(len(content) == 1 || content[1] == ' ')
}

func hasYAMLMappingSeparator(content []byte) bool {
	return yamlMappingSeparator(content) >= 0
}

func yamlMappingSeparator(content []byte) int {
	quoted := false
	escaped := false
	for index, value := range content {
		if quoted {
			if escaped {
				escaped = false
				continue
			}
			switch value {
			case '\\':
				escaped = true
			case '"':
				quoted = false
			}
			continue
		}
		if value == '"' {
			quoted = true
			continue
		}
		if value == ':' && (index+1 == len(content) || content[index+1] == ' ') {
			return index
		}
	}
	return -1
}

func validDoubleQuotedYAML(raw []byte) bool {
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
			r1, ok := parseHexRune(raw[index+1 : index+5])
			if !ok {
				return false
			}
			index += 4
			if utf16.IsSurrogate(r1) {
				if index+6 >= len(raw)-1 || raw[index+1] != '\\' || raw[index+2] != 'u' {
					return false
				}
				r2, ok2 := parseHexRune(raw[index+3 : index+7])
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

func completeSingleQuotedYAML(raw []byte) bool {
	if len(raw) < 2 || raw[0] != '\'' {
		return false
	}
	return closesSingleQuotedYAML(raw[1:])
}

func closesSingleQuotedYAML(raw []byte) bool {
	for index := 0; index < len(raw); index++ {
		if raw[index] != '\'' {
			continue
		}
		if index+1 < len(raw) && raw[index+1] == '\'' {
			index++
			continue
		}
		return len(bytes.TrimSpace(raw[index+1:])) == 0
	}
	return false
}

func validSingleQuotedYAML(raw []byte) bool {
	if !completeSingleQuotedYAML(raw) {
		return false
	}
	for index := 1; index < len(raw)-1; index++ {
		if raw[index] < 0x20 {
			return false
		}
		if raw[index] == '\'' {
			if index+1 >= len(raw)-1 || raw[index+1] != '\'' {
				return false
			}
			index++
		}
	}
	return true
}

func unsupportedPlainYAML(raw []byte) bool {
	if len(raw) == 0 {
		return true
	}
	if bytes.Equal(raw, []byte("|")) || bytes.Equal(raw, []byte(">")) ||
		bytes.HasPrefix(raw, []byte("|-")) || bytes.HasPrefix(raw, []byte("|+")) ||
		bytes.HasPrefix(raw, []byte(">-")) || bytes.HasPrefix(raw, []byte(">+")) {
		return true
	}
	if bytes.ContainsAny(raw, "[]{}") {
		return true
	}
	return raw[0] == '?' || raw[0] == '@' || raw[0] == '`' ||
		raw[0] == '!' || raw[0] == '&' || raw[0] == '*'
}

// isYAMLNullLiteralScalar reports whether node is a single-token (non-folded)
// plain scalar spelling a YAML null literal: "~", or "null" in any case.
// This is intentionally narrower than scalarStringBounded's null-like
// tri-state (which also treats "" as null-equivalent for optional leaf
// string fields) — an empty value at the providers position is already
// handled by the separate !hasValue branch, and a quoted "null" is a
// literal string, not this literal.
func isYAMLNullLiteralScalar(node *configNode) bool {
	if node == nil || node.kind != nodeScalar || node.style != scalarPlain || len(node.parts) != 0 {
		return false
	}
	if bytes.Equal(node.raw, []byte("~")) {
		return true
	}
	return strings.EqualFold(string(node.raw), "null")
}
