package hermes

import (
	"bytes"

	"github.com/abenzerps/w8ro/internal/app"
)

// spliceYAMLConnect produces the candidate document bytes for a YAML config
// with the owned providers["w8ro.com"] entry ensured, without serializing the
// document: it only replaces, inserts, or (for a null/absent/empty
// providers block) rewrites the exact byte span the parsed tree recorded for
// the owned entry or its immediate parent. Every byte outside that span,
// including sibling provider entries and unrelated top-level sections, is
// copied verbatim from raw.
func spliceYAMLConnect(root *configNode, raw []byte, key *app.PlatformGatewayKey) ([]byte, error) {
	newline := detectYAMLNewline(raw)
	wantFinalNewline := len(raw) > 0 && raw[len(raw)-1] == '\n'

	var keyBytes []byte
	if err := key.UseBytes(func(value []byte) error {
		keyBytes = bytes.Clone(value)
		return nil
	}); err != nil {
		return nil, inspectError(CodeApplyUnavailable)
	}
	defer clear(keyBytes)
	entryText := renderOwnedProviderEntry(keyBytes, newline)
	defer clear(entryText)

	providersEntry, providersExists := findEntry(root, "providers")
	providersEmpty := !providersExists ||
		providersEntry.value.kind == nodeNull ||
		(providersEntry.value.kind == nodeMapping && len(providersEntry.value.mapping) == 0)

	var candidate []byte
	switch {
	case providersEmpty:
		block := concatBytes([]byte("providers:"), newline, entryText)
		defer clear(block)
		if providersExists {
			candidate = spliceReplace(raw, providersEntry.spanStart, providersEntry.spanEnd, block)
		} else {
			candidate = spliceInsert(raw, len(raw), newline, block)
		}
	case providersEntry.value.kind != nodeMapping:
		return nil, inspectError(CodeApplyUnsupported)
	default:
		if owned, ok := findEntry(providersEntry.value, CustomEndpointName); ok {
			// Canonicalize owned fields while retaining the non-semantic gaps
			// between them (comment-only and blank physical lines). Adjacent
			// comments outside this span already remain in the untouched slices.
			replacement, err := preserveOwnedYAMLTrivia(raw[owned.spanStart:owned.spanEnd], entryText)
			if err != nil {
				return nil, err
			}
			defer clear(replacement)
			candidate = spliceReplace(raw, owned.spanStart, owned.spanEnd, replacement)
		} else {
			last := providersEntry.value.mapping[len(providersEntry.value.mapping)-1]
			candidate = spliceInsert(raw, last.spanEnd, newline, entryText)
		}
	}
	if len(candidate) > maxConfigBytes {
		clear(candidate)
		return nil, inspectError(CodeApplyUnsupported)
	}
	return matchFinalNewline(candidate, wantFinalNewline, newline), nil
}

// preserveOwnedYAMLTrivia operates only on an already strict-parsed owned
// mapping. The lexer identifies semantic physical lines, so a hash inside a
// literal is never mistaken for a comment. Each original gap stays before the
// corresponding canonical line; gaps beyond the canonical field count remain
// at the end. Raw gap bytes, including CRLF and indentation, are copied intact.
// The returned buffer contains credential material and belongs to the caller.
// One upper-bound allocation avoids abandoned credential copies during growth.
func preserveOwnedYAMLTrivia(original, canonical []byte) ([]byte, error) {
	lines, err := lexYAMLLines(original)
	if err != nil {
		return nil, err
	}
	result := make([]byte, 0, len(original)+len(canonical))
	previousEnd := 0
	canonicalLines := bytes.SplitAfter(canonical, []byte{'\n'})
	for index := 0; index < len(lines) || index < len(canonicalLines); index++ {
		if index < len(lines) {
			result = append(result, original[previousEnd:lines[index].lineStart]...)
			previousEnd = lines[index].lineEnd
		}
		if index < len(canonicalLines) {
			result = append(result, canonicalLines[index]...)
		}
	}
	result = append(result, original[previousEnd:]...)
	return result, nil
}

// spliceYAMLDisconnect removes the owned providers["w8ro.com"] entry. When
// other sibling providers remain, only the owned entry's own byte span is
// removed, leaving every other byte — sibling entries, embedded comments
// between them, and unrelated sections — untouched. When the owned entry is
// the sole providers child, the whole root-level "providers" entry's own
// span (found via root, not just the providers mapping node — its span is
// not otherwise reachable) is replaced with an explicit "providers: {}"
// line, matching the raw document's own newline style and final-newline
// convention; this deliberately discards any comments embedded strictly
// between the "providers:" key line and the removed child, since there is
// no longer a child for them to describe, while root-level content
// immediately before/after that span (with its own adjacent comments) is
// untouched because it was never part of the replaced span. root must be
// the caller-validated document root containing a providers mapping with
// the owned entry.
func spliceYAMLDisconnect(raw []byte, root *configNode) ([]byte, error) {
	newline := detectYAMLNewline(raw)
	wantFinalNewline := len(raw) > 0 && raw[len(raw)-1] == '\n'

	providersEntry, ok := findEntry(root, "providers")
	if !ok || providersEntry.value == nil || providersEntry.value.kind != nodeMapping {
		return nil, inspectError(CodeApplyUnsupported)
	}
	owned, ok := findEntry(providersEntry.value, CustomEndpointName)
	if !ok {
		return nil, inspectError(CodeApplyUnsupported)
	}

	var candidate []byte
	if len(providersEntry.value.mapping) == 1 {
		block := concatBytes([]byte("providers: {}"), newline)
		defer clear(block)
		candidate = spliceReplace(raw, providersEntry.spanStart, providersEntry.spanEnd, block)
	} else {
		candidate = spliceReplace(raw, owned.spanStart, owned.spanEnd, nil)
	}
	if len(candidate) > maxConfigBytes {
		clear(candidate)
		return nil, inspectError(CodeApplyUnsupported)
	}
	return matchFinalNewline(candidate, wantFinalNewline, newline), nil
}

// renderOwnedProviderEntry renders the fixed three-field canonical provider
// block (api/api_key/transport, matching canonicalProviderNode's field
// order) at the providers-mapping child indent, terminating every line with
// newline. The returned buffer is caller-owned and must be zeroed after use
// since it carries the platform key in plaintext.
func renderOwnedProviderEntry(key []byte, newline []byte) []byte {
	apiNode := quotedScalarNode([]byte(canonicalBaseURL()))
	defer clear(apiNode.raw)
	keyNode := quotedScalarNode(key)
	defer clear(keyNode.raw)
	transportNode := quotedScalarNode([]byte(DesiredProviderType))
	defer clear(transportNode.raw)

	const (
		headerPrefix    = "  " + CustomEndpointName + ":"
		apiPrefix       = "    api: "
		keyFieldPrefix  = "    api_key: "
		transportPrefix = "    transport: "
	)
	var buf bytes.Buffer
	buf.Grow(len(headerPrefix) + len(apiPrefix) + len(apiNode.raw) +
		len(keyFieldPrefix) + len(keyNode.raw) +
		len(transportPrefix) + len(transportNode.raw) +
		4*len(newline))
	buf.WriteString(headerPrefix)
	buf.Write(newline)
	buf.WriteString(apiPrefix)
	buf.Write(apiNode.raw)
	buf.Write(newline)
	buf.WriteString(keyFieldPrefix)
	buf.Write(keyNode.raw)
	buf.Write(newline)
	buf.WriteString(transportPrefix)
	buf.Write(transportNode.raw)
	buf.Write(newline)
	return buf.Bytes()
}

// spliceReplace returns raw with the [start,end) byte range replaced by
// replacement; every byte outside that range is copied unchanged.
func spliceReplace(raw []byte, start, end int, replacement []byte) []byte {
	candidate := make([]byte, 0, len(raw)-(end-start)+len(replacement))
	candidate = append(candidate, raw[:start]...)
	candidate = append(candidate, replacement...)
	candidate = append(candidate, raw[end:]...)
	return candidate
}

// spliceInsert returns raw with text inserted at offset, a clean line
// boundary produced by parsing (the start of some physical line, or
// len(raw)). If the byte immediately before offset is not itself a newline
// — offset is genuinely mid-document with no line break, or offset is the
// end of a file with no trailing newline — a newline is inserted first so
// text always starts its own line.
func spliceInsert(raw []byte, offset int, newline []byte, text []byte) []byte {
	prefix := raw[:offset]
	needsNewline := len(prefix) > 0 && prefix[len(prefix)-1] != '\n'
	candidate := make([]byte, 0, len(raw)+len(newline)+len(text))
	candidate = append(candidate, prefix...)
	if needsNewline {
		candidate = append(candidate, newline...)
	}
	candidate = append(candidate, text...)
	candidate = append(candidate, raw[offset:]...)
	return candidate
}

// detectYAMLNewline reports the line terminator style used by the document's
// first terminated line (LF or CRLF), defaulting to LF when the document has
// no line terminator at all (single line, or empty). It is used only to
// choose the terminator for newly inserted/replaced text; every terminator
// already present in unrelated, untouched bytes is preserved as-is
// regardless of this detection.
func detectYAMLNewline(raw []byte) []byte {
	index := bytes.IndexByte(raw, '\n')
	if index > 0 && raw[index-1] == '\r' {
		return []byte("\r\n")
	}
	return []byte("\n")
}

// matchFinalNewline adjusts only the very last byte(s) of candidate so its
// trailing-newline status matches want; it is a no-op whenever the splice
// did not touch the end of the document, since in that case candidate's
// tail already carries forward the original file's own convention.
func matchFinalNewline(candidate []byte, want bool, newline []byte) []byte {
	if len(candidate) == 0 {
		return candidate
	}
	has := candidate[len(candidate)-1] == '\n'
	if has == want {
		return candidate
	}
	if want {
		return append(candidate, newline...)
	}
	trimmed := candidate[:len(candidate)-1]
	if len(trimmed) > 0 && trimmed[len(trimmed)-1] == '\r' && len(newline) == 2 {
		trimmed = trimmed[:len(trimmed)-1]
	}
	return trimmed
}

func concatBytes(parts ...[]byte) []byte {
	total := 0
	for _, part := range parts {
		total += len(part)
	}
	result := make([]byte, 0, total)
	for _, part := range parts {
		result = append(result, part...)
	}
	return result
}
