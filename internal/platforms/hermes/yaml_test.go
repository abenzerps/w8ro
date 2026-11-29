package hermes

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
)

// wrapAuxiliary indents content by two spaces and nests it under a strict,
// allowlisted top-level key (auxiliary). Under Option A only allowlisted
// top-level keys are recursively strict-parsed, so the generic YAML-subset
// grammar tests below (mapping/sequence/quoting/depth/node/line bounds) must
// exercise that grammar through an allowlisted entry point rather than an
// arbitrary top-level key, which is now treated as an opaque span instead.
func wrapAuxiliary(content string) string {
	var out strings.Builder
	out.WriteString("auxiliary:\n")
	for _, line := range strings.Split(strings.TrimSuffix(content, "\n"), "\n") {
		if line != "" {
			out.WriteString("  ")
			out.WriteString(line)
		}
		out.WriteString("\n")
	}
	return out.String()
}

func TestYAMLSubsetParsesBlockMappingsSequencesAndQuotedScalars(t *testing.T) {
	t.Parallel()

	root, err := parseYAML([]byte(wrapAuxiliary(`
root:
  enabled: true
  count: 3
  empty_map: {}
  empty_list: []
  single: 'it''s safe'
  items:
    - plain
    - "quoted\u0020value"
    - name: first
      nested:
        value: null
folded: 'first
  second'
`)))
	if err != nil {
		t.Fatalf("parseYAML() error = %v", err)
	}
	aux, ok := root.get("auxiliary")
	if !ok || aux.kind != nodeMapping {
		t.Fatalf("auxiliary node = %#v", aux)
	}
	rootNode, ok := aux.get("root")
	if !ok || rootNode.kind != nodeMapping {
		t.Fatalf("root node = %#v", rootNode)
	}
	items, ok := rootNode.get("items")
	if !ok || items.kind != nodeSequence || len(items.sequence) != 3 {
		t.Fatalf("items = %#v", items)
	}
	quoted, ok := items.sequence[1].scalarString()
	if !ok || quoted != "quoted value" {
		t.Fatalf("quoted scalar = %q, ok = %v", quoted, ok)
	}
	singleNode, ok := rootNode.get("single")
	if !ok {
		t.Fatal("single-quoted scalar is missing")
	}
	single, ok := singleNode.scalarString()
	if !ok || single != "it's safe" {
		t.Fatalf("single-quoted scalar = %q, ok = %v", single, ok)
	}
	foldedNode, ok := aux.get("folded")
	if !ok {
		t.Fatal("folded single-quoted scalar is missing")
	}
	folded, ok := foldedNode.scalarString()
	if !ok || folded != "first second" {
		t.Fatalf("folded single-quoted scalar = %q, ok = %v", folded, ok)
	}
}

func TestYAMLSubsetRejectsUnsupportedOrAmbiguousSyntax(t *testing.T) {
	t.Parallel()

	for name, testCase := range map[string]struct {
		content string
		code    Code
	}{
		"duplicate":          {"root:\n  key: one\n  key: two\n", CodeInvalid},
		"anchor":             {"root: &anchor value\n", CodeUnsupported},
		"alias":              {"root: *anchor\n", CodeUnsupported},
		"merge":              {"root:\n  <<: *anchor\n", CodeInvalid},
		"tag":                {"root: !tag value\n", CodeUnsupported},
		"directive":          {"%YAML 1.2\nroot: value\n", CodeUnsupported},
		"multi document":     {"---\nroot: value\n", CodeUnsupported},
		"block scalar":       {"root: |\n  value\n", CodeUnsupported},
		"folded scalar":      {"root: >\n  value\n", CodeUnsupported},
		"nonempty flow map":  {"root: {key: value}\n", CodeUnsupported},
		"nonempty flow list": {"root: [one, two]\n", CodeUnsupported},
		"complex key":        {"? key\n: value\n", CodeInvalid},
		"tab indentation":    {"root:\n\tkey: value\n", CodeInvalid},
		"odd indentation":    {"root:\n key: value\n", CodeInvalid},
		"mixed root":         {"root: value\n- item\n", CodeInvalid},
		"trailing child":     {"root: value\n  child: value\n", CodeInvalid},
	} {
		t.Run(name, func(t *testing.T) {
			// Nested under a strict allowlisted key (auxiliary) so the
			// tested grammar — still exactly parseMapping/parseBlock/
			// parseScalar etc., unchanged — is reachable under Option A's
			// key-routed dispatch. Document markers/directives are rejected
			// by the universal envelope lexer regardless of indentation, so
			// wrapping does not change their outcome either.
			content := wrapAuxiliary(testCase.content)
			_, err := parseYAML([]byte(content))
			assertCode(t, err, testCase.code)
		})
	}
}

func TestYAMLSubsetBoundsDepthNodesAndLines(t *testing.T) {
	t.Parallel()

	t.Run("depth", func(t *testing.T) {
		var content strings.Builder
		for depth := 0; depth <= maxNestingDepth; depth++ {
			fmt.Fprintf(&content, "%slevel-%d:\n", strings.Repeat("  ", depth), depth)
		}
		fmt.Fprintf(
			&content,
			"%svalue: terminal\n",
			strings.Repeat("  ", maxNestingDepth+1),
		)
		_, err := parseYAML([]byte(wrapAuxiliary(content.String())))
		assertCode(t, err, CodeTooLarge)
	})

	t.Run("nodes", func(t *testing.T) {
		var content strings.Builder
		content.Grow(maxNodeCount * 4)
		content.WriteString("items:\n")
		for index := 0; index < maxNodeCount; index++ {
			content.WriteString("  - x\n")
		}
		_, err := parseYAML([]byte(wrapAuxiliary(content.String())))
		assertCode(t, err, CodeTooLarge)
	})

	t.Run("line", func(t *testing.T) {
		content := "value: " + strings.Repeat("x", maxLineBytes)
		_, err := parseYAML([]byte(content))
		assertCode(t, err, CodeTooLarge)
	})
}

// TestYAMLOpaqueTopLevelSectionsAreByteExactAndUnparsed proves the core of
// Option A directly at the parser level: an arbitrary, non-allowlisted
// top-level key may use syntax the strict grammar above rejects (anchors,
// aliases, tags, non-empty flow collections, block scalars), and a
// malformed/oversize value inside it never surfaces as a parse error,
// because the value is never interpreted at all.
func TestYAMLOpaqueTopLevelSectionsAreByteExactAndUnparsed(t *testing.T) {
	t.Parallel()

	for name, content := range map[string]string{
		"anchor and alias":              "model: &m sentinel\nfallback: *m\nproviders:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n",
		"tag":                           "model: !!str sentinel\nproviders:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n",
		"nonempty flow map":             "model: {a: 1, b: [2, 3]}\nproviders:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n",
		"flow sequence":                 "routes: [one, two, {three: 4}]\nproviders:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n",
		"block scalar":                  "notes: |\n  line one\n  line # two\nproviders:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n",
		"folded scalar":                 "notes: >\n  line one\n  line two\nproviders:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n",
		"duplicate-looking nested keys": "model:\n  provider: one\n  provider: one\nproviders:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n",
	} {
		t.Run(name, func(t *testing.T) {
			root, err := parseYAML([]byte(content))
			if err != nil {
				t.Fatalf("parseYAML() error = %v, content = %q", err, content)
			}
			providers, ok := root.get("providers")
			if !ok || providers.kind != nodeMapping {
				t.Fatalf("providers = %#v", providers)
			}
			owned, ok := findEntry(providers, CustomEndpointName)
			if !ok || owned.value == nil || owned.value.kind != nodeMapping {
				t.Fatalf("owned w8ro.com entry = %#v", owned)
			}
		})
	}
}

// TestYAMLSiblingProviderOpaqueValueShapesAreByteExactAndUnparsed is the
// providers-mapping-scoped counterpart to
// TestYAMLOpaqueTopLevelSectionsAreByteExactAndUnparsed: a sibling provider
// entry's value (not just an unrelated top-level section) may use
// flow/anchor/alias/tag/simple-block-scalar syntax the strict grammar
// rejects, and the owned w8ro.com entry is still located and strict-parsed
// regardless of what a preceding or following sibling contains.
func TestYAMLSiblingProviderOpaqueValueShapesAreByteExactAndUnparsed(t *testing.T) {
	t.Parallel()

	for name, content := range map[string]string{
		"anchor then alias":          "providers:\n  base: &base\n    api: https://sentinel.invalid/v1\n  clone:\n    <<: *base\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n",
		"tag":                        "providers:\n  sibling: !!str raw\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n",
		"nonempty flow map":          "providers:\n  sibling: {a: 1, b: [2, 3]}\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n",
		"simple block scalar":        "providers:\n  sibling:\n    notes: |\n      line one\n      line # two\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n",
		"folded scalar":              "providers:\n  sibling:\n    notes: >\n      line one\n      line two\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n",
		"owned first, sibling after": "providers:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n  sibling: &s\n    api: https://sentinel.invalid/v1\n  alias_user:\n    <<: *s\n",
	} {
		t.Run(name, func(t *testing.T) {
			root, err := parseYAML([]byte(content))
			if err != nil {
				t.Fatalf("parseYAML() error = %v, content = %q", err, content)
			}
			providers, ok := root.get("providers")
			if !ok || providers.kind != nodeMapping {
				t.Fatalf("providers = %#v", providers)
			}
			owned, ok := findEntry(providers, CustomEndpointName)
			if !ok || owned.value == nil || owned.value.kind != nodeMapping {
				t.Fatalf("owned w8ro.com entry = %#v", owned)
			}
			baseURL, ok := owned.value.get("api")
			if !ok {
				t.Fatal("owned entry lost its own api field")
			}
			value, ok := baseURL.scalarString()
			if !ok || value != canonicalBaseURL() {
				t.Fatalf("owned api = %q, ok = %v", value, ok)
			}
		})
	}
}

// TestYAMLUndecodableSiblingKeyFailsClosed proves a malformed key on a
// sibling (non-owned) providers entry still fails closed even though its
// value would be opaque: only values are exempt from strict parsing, keys
// never are.
func TestYAMLUndecodableSiblingKeyFailsClosed(t *testing.T) {
	t.Parallel()

	for name, testCase := range map[string]struct {
		content string
		code    Code
	}{
		"unterminated double-quoted key": {
			"providers:\n  \"unterminated: value\n",
			CodeInvalid,
		},
		"anchor key": {
			"providers:\n  &anchor: value\n",
			CodeUnsupported,
		},
		"alias key": {
			"providers:\n  *anchor: value\n",
			CodeUnsupported,
		},
		"tag key": {
			"providers:\n  !tag: value\n",
			CodeUnsupported,
		},
		"single-quoted key": {
			"providers:\n  'sibling': value\n",
			CodeUnsupported,
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := parseYAML([]byte(testCase.content))
			assertCode(t, err, testCase.code)
		})
	}
}

// TestYAMLSpanBoundsAndNonOverlap is a differential/shape property test: for
// a document containing several root-level opaque entries plus an owned
// providers.w8ro entry, every recorded span must lie within [0,len(raw)],
// spans must not overlap, spans must be ordered by document position, and
// each entry's own span must start exactly at that entry's key text.
func TestYAMLSpanBoundsAndNonOverlap(t *testing.T) {
	t.Parallel()

	raw := []byte(`unrelated_one: value
unrelated_two:
  nested: true
fallback_providers:
  - provider: w8ro.com
    model: sentinel
providers:
  other_a:
    api: "https://sentinel.invalid/v1"
  w8ro.com:
    api: "http://127.0.0.1:8765/v1"
    api_key: "SENTINEL"
  other_b: &anchor
    api: "https://sentinel.invalid/v2"
trailing_unrelated: value
`)
	root, err := parseYAML(raw)
	if err != nil {
		t.Fatalf("parseYAML() error = %v", err)
	}
	assertSpansSane(t, raw, root.mapping)

	providers, ok := root.get("providers")
	if !ok || providers.kind != nodeMapping {
		t.Fatalf("providers = %#v", providers)
	}
	assertSpansSane(t, raw, providers.mapping)

	owned, ok := findEntry(providers, CustomEndpointName)
	if !ok {
		t.Fatal("owned entry missing")
	}
	ownedSpan := raw[owned.spanStart:owned.spanEnd]
	if !bytes.HasPrefix(bytes.TrimLeft(ownedSpan, " "), []byte("w8ro.com:")) {
		t.Fatalf("owned span does not start at its own key: %q", ownedSpan)
	}
}

func assertSpansSane(t *testing.T, raw []byte, entries []mappingEntry) {
	t.Helper()
	previousEnd := -1
	for _, entry := range entries {
		if entry.spanStart < 0 || entry.spanEnd > len(raw) || entry.spanStart > entry.spanEnd {
			t.Fatalf("entry %q span out of bounds: [%d,%d) len=%d", entry.key, entry.spanStart, entry.spanEnd, len(raw))
		}
		if entry.spanStart < previousEnd {
			t.Fatalf("entry %q span starts before previous span ended: start=%d previousEnd=%d", entry.key, entry.spanStart, previousEnd)
		}
		previousEnd = entry.spanEnd
	}
}

func TestYAMLMultilineOpaqueDoubleQuotedScalars(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		content string
	}{
		"positive opaque root with LF": {
			content: "system_prompt: \"You are Hermes Agent.\n  You are an AI assistant configured by the user.\n  Use available tools.\"\nproviders:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n",
		},
		"positive opaque root with CRLF": {
			content: "system_prompt: \"You are Hermes Agent.\r\n  You are an AI assistant configured by the user.\r\n  Use available tools.\"\r\nproviders:\r\n  w8ro.com:\r\n    api: http://127.0.0.1:8765/v1\r\n",
		},
		"positive opaque sibling provider": {
			content: "providers:\n  sibling:\n    system_prompt: \"Line 1\n      Line 2\"\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n",
		},
		"positive sequence scalar multiline": {
			content: "routes:\n  - \"first route\n    continued route\"\nproviders:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n",
		},
		"positive sequence mapping value multiline": {
			content: "routes:\n  - prompt: \"first prompt\n      continued prompt\"\nproviders:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n",
		},
		"escaped line break with closing quote on continuation line": {
			content: "system_prompt: \"first line\\\n  \"\nproviders:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n",
		},
		"literal hash inside double quotes": {
			content: "system_prompt: \"Has #hash inside\n  and more #hash\"\nproviders:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n",
		},
		"inline comment after closing quote on multiline continuation": {
			content: "system_prompt: \"start\n  end\" # this is an inline comment\nproviders:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n",
		},
		"literal document markers and directives inside double quotes": {
			content: "system_prompt: \"before\n  ---\n  ...\n  %directive\n  after\"\nproviders:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n",
		},
	} {
		t.Run(name, func(t *testing.T) {
			root, err := parseYAML([]byte(tc.content))
			if err != nil {
				t.Fatalf("parseYAML() error = %v, content = %q", err, tc.content)
			}
			providers, ok := root.get("providers")
			if !ok || providers.kind != nodeMapping {
				t.Fatalf("providers = %#v", providers)
			}
			owned, ok := findEntry(providers, CustomEndpointName)
			if !ok || owned.value == nil || owned.value.kind != nodeMapping {
				t.Fatalf("owned w8ro.com entry = %#v", owned)
			}
		})
	}
}

func TestYAMLBlockScalarHeaderAndPayloadDisambiguation(t *testing.T) {
	t.Parallel()

	// Positive block scalar headers
	for _, header := range []string{
		"|", "|-", "|+", "|2", "|2-", "|-2",
		">", ">-", ">+", ">2", ">2-", ">+2",
		">2+ # inline comment",
	} {
		t.Run("header_"+header, func(t *testing.T) {
			content := "notes: " + header + "\n  line one\n  line two\nproviders:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n"
			root, err := parseYAML([]byte(content))
			if err != nil {
				t.Fatalf("parseYAML() with header %q error = %v", header, err)
			}
			providers, ok := root.get("providers")
			if !ok || providers.kind != nodeMapping {
				t.Fatalf("providers = %#v", providers)
			}
			owned, ok := findEntry(providers, CustomEndpointName)
			if !ok || owned.value == nil || owned.value.kind != nodeMapping {
				t.Fatalf("owned w8ro.com entry = %#v", owned)
			}
		})
	}

	t.Run("blank lines in block scalar payload followed by non-empty continuation and terminating dedented line", func(t *testing.T) {
		content := "notes: |\n\n  payload line one\n\n  payload line two\n\nproviders:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n"
		root, err := parseYAML([]byte(content))
		if err != nil {
			t.Fatalf("parseYAML() error = %v", err)
		}
		providers, ok := root.get("providers")
		if !ok || providers.kind != nodeMapping {
			t.Fatalf("providers = %#v", providers)
		}
		owned, ok := findEntry(providers, CustomEndpointName)
		if !ok || owned.value == nil || owned.value.kind != nodeMapping {
			t.Fatalf("owned w8ro.com entry = %#v", owned)
		}
	})

	t.Run("literal quotes, comments, markers inside block scalar payload do not affect providers discovery", func(t *testing.T) {
		content := "notes: |\n  He said \"hello\" and didn't leave\n  # not a comment\n  ---\n  ...\n  %directive\nproviders:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n"
		root, err := parseYAML([]byte(content))
		if err != nil {
			t.Fatalf("parseYAML() error = %v", err)
		}
		providers, ok := root.get("providers")
		if !ok || providers.kind != nodeMapping {
			t.Fatalf("providers = %#v", providers)
		}
		owned, ok := findEntry(providers, CustomEndpointName)
		if !ok || owned.value == nil || owned.value.kind != nodeMapping {
			t.Fatalf("owned w8ro.com entry = %#v", owned)
		}
	})

	// False positive plain scalars: must NOT trigger block scalar header
	for _, tc := range []struct {
		name    string
		content string
	}{
		{"echo pipe", "command: echo |\nproviders:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n"},
		{"cat grep pipe", "filter: cat | grep foo\nproviders:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n"},
		{"greater than with text", "operator: > foo\nproviders:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n"},
		{"pipe with text", "cmd: | echo hi\nproviders:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n"},
	} {
		t.Run("false_positive_"+tc.name, func(t *testing.T) {
			root, err := parseYAML([]byte(tc.content))
			if err != nil {
				t.Fatalf("parseYAML() error = %v for content = %q", err, tc.content)
			}
			providers, ok := root.get("providers")
			if !ok || providers.kind != nodeMapping {
				t.Fatalf("providers = %#v", providers)
			}
			owned, ok := findEntry(providers, CustomEndpointName)
			if !ok || owned.value == nil || owned.value.kind != nodeMapping {
				t.Fatalf("owned w8ro.com entry = %#v", owned)
			}
		})
	}

	// Table-driven negative headers: invalid forms must NOT open block-scalar state
	// and must not hide subsequent document markers.
	for _, tc := range []struct {
		header string
		desc   string
	}{
		{"|#", "pipe comment without space"},
		{"|+#", "pipe chomp comment without space"},
		{"|-#", "pipe chomp strip comment without space"},
		{"|2#", "pipe indent comment without space"},
		{"|2-#", "pipe indent chomp comment without space"},
		{">#", "folded comment without space"},
		{">+#", "folded chomp comment without space"},
		{">-#", "folded chomp strip comment without space"},
		{">2#", "folded indent comment without space"},
		{">2+#", "folded indent chomp comment without space"},
		{"|23", "multi-digit indent indicator"},
		{"|++", "duplicate chomp indicator"},
		{"|--", "duplicate chomp indicator"},
		{"|0", "zero indent indicator"},
		{"|+0", "zero indent indicator with chomp"},
	} {
		t.Run("negative_header_"+tc.desc, func(t *testing.T) {
			// If header is invalid, followed by an indented document marker on next line,
			// it must NOT be hidden as block scalar payload:
			content := "notes: " + tc.header + "\n  ---\nproviders:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n"
			_, err := parseYAML([]byte(content))
			assertCode(t, err, CodeUnsupported)

			// Also test with commented document marker:
			contentCommented := "notes: " + tc.header + "\n  --- # comment\nproviders:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n"
			_, err = parseYAML([]byte(contentCommented))
			assertCode(t, err, CodeUnsupported)
		})
	}
}

func TestYAMLQuoteStartsScalarFalsePositives(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		content string
	}{
		{"colon without space in value", "field: plain:\"text\nproviders:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n"},
		{"url with colon", "url: http://127.0.0.1:8765/foo:\"bar\nproviders:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n"},
		{"prose with quotes", "text: He said \"hello\"\nproviders:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n"},
		{"single line quoted key", "\"model\": sentinel\nproviders:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, err := parseYAML([]byte(tc.content))
			if err != nil {
				t.Fatalf("parseYAML() error = %v for content = %q", err, tc.content)
			}
			providers, ok := root.get("providers")
			if !ok || providers.kind != nodeMapping {
				t.Fatalf("providers = %#v", providers)
			}
			owned, ok := findEntry(providers, CustomEndpointName)
			if !ok || owned.value == nil || owned.value.kind != nodeMapping {
				t.Fatalf("owned w8ro.com entry = %#v", owned)
			}
		})
	}

	t.Run("unterminated quoted key fails closed CodeInvalid", func(t *testing.T) {
		content := "\"unterminated key: val\nproviders:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n"
		_, err := parseYAML([]byte(content))
		assertCode(t, err, CodeInvalid)
	})
}

func TestYAMLMultilineQuoteStructuralIndentationAndAccidentalClosure(t *testing.T) {
	t.Parallel()

	t.Run("dedented sibling while quote is open fails closed CodeInvalid", func(t *testing.T) {
		content := "system_prompt: \"start\nother: val\nproviders:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n"
		_, err := parseYAML([]byte(content))
		assertCode(t, err, CodeInvalid)
	})

	t.Run("accidental closure prevention: unclosed quote followed by owned field with quote fails closed CodeInvalid", func(t *testing.T) {
		content := "system_prompt: \"unclosed\nproviders:\n  w8ro.com:\n    transport: \"chat_completions\"\n"
		_, err := parseYAML([]byte(content))
		assertCode(t, err, CodeInvalid)
	})

	t.Run("sequence mapping value with insufficient indentation fails closed CodeInvalid", func(t *testing.T) {
		// Parent indent for sequence mapping is indent+2 (2). Continuation must be > 2.
		content := "routes:\n  - key: \"start\n  invalid_indent\"\nproviders:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n"
		_, err := parseYAML([]byte(content))
		assertCode(t, err, CodeInvalid)
	})
}

func TestYAMLStrictFieldsRejectMultilineScalars(t *testing.T) {
	t.Parallel()

	t.Run("fallback_model with multiline double-quoted string fails closed CodeInvalid", func(t *testing.T) {
		content := "fallback_model: \"line one\n  line two\"\nproviders:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n"
		_, err := parseYAML([]byte(content))
		assertCode(t, err, CodeInvalid)
	})

	t.Run("providers.w8ro.api_key with multiline double-quoted string fails closed CodeInvalid", func(t *testing.T) {
		content := "providers:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n    api_key: \"key line 1\n      key line 2\"\n"
		_, err := parseYAML([]byte(content))
		assertCode(t, err, CodeInvalid)
	})

	t.Run("custom_providers with multiline double-quoted string fails closed CodeInvalid", func(t *testing.T) {
		content := "custom_providers:\n  - name: \"custom 1\n      custom 2\"\nproviders:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n"
		_, err := parseYAML([]byte(content))
		assertCode(t, err, CodeInvalid)
	})
}

func TestYAMLMarkersAndTabsFailClosed(t *testing.T) {
	t.Parallel()

	// Table-driven commented marker and directive classification
	for _, tc := range []struct {
		name    string
		content string
	}{
		{"marker --- with comment", "auxiliary:\n  --- # inline comment\nproviders:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n"},
		{"marker ... with comment", "auxiliary:\n  ... # inline comment\nproviders:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n"},
		{"root marker --- with space comment", "--- # inline comment\nproviders:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n"},
		{"root marker ... with space comment", "... # inline comment\nproviders:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n"},
		{"indented marker --- without comment", "auxiliary:\n  ---\nproviders:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n"},
		{"indented marker ... without comment", "auxiliary:\n  ...\nproviders:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n"},
		{"root directive %YAML with comment", "%YAML 1.2 # version\nproviders:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n"},
		{"indented directive %YAML with comment", "auxiliary:\n  %YAML 1.2 # version\nproviders:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n"},
		{"root directive %TAG with comment", "%TAG ! yaml!tag: # prefix\nproviders:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n"},
	} {
		t.Run("commented_marker_"+tc.name, func(t *testing.T) {
			_, err := parseYAML([]byte(tc.content))
			assertCode(t, err, CodeUnsupported)
		})
	}

	t.Run("indented marker under auxiliary outside literal context fails closed CodeUnsupported", func(t *testing.T) {
		content := "auxiliary:\n  ---\nproviders:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n"
		_, err := parseYAML([]byte(content))
		assertCode(t, err, CodeUnsupported)
	})

	t.Run("tab in indentation fails closed CodeInvalid", func(t *testing.T) {
		content := "routes:\n\t- name: test\nproviders:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n"
		_, err := parseYAML([]byte(content))
		assertCode(t, err, CodeInvalid)
	})

	t.Run("tab after mapping colon fails closed CodeInvalid", func(t *testing.T) {
		content := "key:\t\"val\"\nproviders:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n"
		_, err := parseYAML([]byte(content))
		assertCode(t, err, CodeInvalid)
	})

	t.Run("tab after sequence hyphen fails closed CodeInvalid", func(t *testing.T) {
		content := "routes:\n  -\t\"val\"\nproviders:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n"
		_, err := parseYAML([]byte(content))
		assertCode(t, err, CodeInvalid)
	})

	t.Run("tab in content fails closed CodeInvalid", func(t *testing.T) {
		content := "key: foo\tbar\nproviders:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n"
		_, err := parseYAML([]byte(content))
		assertCode(t, err, CodeInvalid)
	})

	t.Run("unterminated quote at EOF fails closed CodeInvalid", func(t *testing.T) {
		content := "key: \"unterminated"
		_, err := parseYAML([]byte(content))
		assertCode(t, err, CodeInvalid)
	})

	t.Run("trailing backslash at EOF without newline fails closed CodeInvalid", func(t *testing.T) {
		content := "key: \"foo\\"
		_, err := parseYAML([]byte(content))
		assertCode(t, err, CodeInvalid)
	})
}

func TestDuplicateOwnedEndpointRejection(t *testing.T) {
	t.Parallel()

	content := "providers:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\ncustom_providers:\n  - id: w8ro.com\n    api: http://127.0.0.1:8765/v1\n"
	home := t.TempDir()
	writeHermesConfig(t, home, "config.yaml", content)
	adapter := mustAdapter(t, home)
	_, err := adapter.Inspect(context.Background())
	assertCode(t, err, CodeInvalid)
}

func TestDoubleQuotedYAMLEscapesAndSurrogates(t *testing.T) {
	t.Parallel()

	t.Run("accepts escaped solidus and valid UTF-16 surrogate pair", func(t *testing.T) {
		content := "auxiliary:\n  \"key\\/slash\": \"http:\\/\\/127.0.0.1:8765\\/v1\"\n  emoji: \"hello\\uD83D\\uDE00world\"\n"
		root, err := parseYAML([]byte(content))
		if err != nil {
			t.Fatalf("parseYAML error = %v", err)
		}
		aux, ok := root.get("auxiliary")
		if !ok {
			t.Fatal("missing auxiliary mapping")
		}
		urlNode, ok := aux.get("key/slash")
		if !ok {
			t.Fatal("missing escaped-solidus key")
		}
		gotURL, ok := urlNode.scalarString()
		if !ok || gotURL != "http://127.0.0.1:8765/v1" {
			t.Fatalf("decoded URL = %q, ok = %v", gotURL, ok)
		}
		emojiNode, ok := aux.get("emoji")
		if !ok {
			t.Fatal("missing emoji entry")
		}
		gotEmoji, ok := emojiNode.scalarString()
		if !ok || gotEmoji != "hello\U0001F600world" {
			t.Fatalf("decoded emoji = %q, ok = %v", gotEmoji, ok)
		}
	})

	for _, tc := range []struct {
		name string
		raw  string
	}{
		{"raw_control_byte", "\"a\x01b\""},
		{"go_bell_escape", `"\a"`},
		{"go_vtab_escape", `"\v"`},
		{"go_hex_escape", `"\x41"`},
		{"go_wide_unicode_escape", `"\U0001F600"`},
		{"lone_high_surrogate", `"\uD83D"`},
		{"lone_low_surrogate", `"\uDE00"`},
		{"broken_surrogate_pair", `"\uD83D\u0041"`},
		{"unescaped_interior_quote", `"a"b"`},
		{"invalid_utf8", "\"a\xffb\""},
	} {
		t.Run("rejects_"+tc.name, func(t *testing.T) {
			if validDoubleQuotedYAML([]byte(tc.raw)) {
				t.Fatalf("validDoubleQuotedYAML(%s) = true, want false", tc.raw)
			}
		})
	}
}
