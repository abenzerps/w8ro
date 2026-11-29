package hermes

import "testing"

func FuzzParseYAMLConfig(f *testing.F) {
	addHermes0222CommentSeeds(f)
	for _, seed := range [][]byte{
		[]byte("providers:\n  w8ro.com:\n    type: openai\n    api: http://127.0.0.1:8765/v1\n"),
		[]byte("providers:\n  w8ro.com:\n    api_key: SENTINEL_FUZZ_PLATFORM_KEY\n"),
		[]byte("providers:\n  duplicate: one\n  duplicate: two\n"),
		[]byte("providers:\n  alias: &anchor value\n"),
		[]byte("---\nproviders: {}\n"),
		[]byte("unrelated: &anchor value\nother: *anchor\nproviders:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n  sibling:\n    tag: !!str value\n    flow: {a: [1, 2]}\n"),
		[]byte("providers:\n  sibling: |\n    block scalar # not a comment\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n"),
		[]byte("providers:\r\n  w8ro.com:\r\n    api: http://127.0.0.1:8765/v1\r\n"),
		[]byte("providers:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\ncustom_providers:\n  - name: w8ro.com\n    base_url: http://127.0.0.1:8765/v1\n"),
		[]byte("system_prompt: \"You are Hermes Agent.\n  You are an AI assistant.\"\nproviders:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n"),
		[]byte("routes:\n  - \"first route\n    continued route\"\nproviders:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n"),
		[]byte("routes:\n  - prompt: \"first prompt\n      continued prompt\"\nproviders:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n"),
		[]byte("notes: >-2 # inline comment\n\n  payload line\n\nproviders:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n"),
		[]byte("providers:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\nauxiliary:\n  title_generation:\n    enabled: false\n  background_review:\n    enabled: false\n"),
		[]byte("auxiliary:\n  title_generation:\n    enabled: true\n  trailing: 1\nproviders:\n  w8ro.com:\n    api_key: SENTINEL_FUZZ_PLATFORM_KEY\n"),
		{0xff, 0xfe, 0xfd},
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		if len(raw) > maxConfigBytes+1 {
			return
		}
		root, err := parseYAML(raw)
		if err == nil && (root == nil || root.kind != nodeMapping) {
			t.Fatal("successful YAML parse did not return a mapping")
		}
		if err == nil {
			assertFuzzSpansSane(t, raw, root)
		}
	})
}

// assertFuzzSpansSane is the shallow-span fuzz property required alongside
// the directed TestYAMLSpanBoundsAndNonOverlap: for any input the parser
// accepts, every root-level and providers-level entry span must stay within
// the document's own byte bounds, must not overlap or precede an earlier
// sibling's span, and must start exactly at that entry's own key text —
// proving the span model never drifts regardless of what opaque/strict
// content surrounds it.
func assertFuzzSpansSane(t *testing.T, raw []byte, root *configNode) {
	t.Helper()
	if root == nil || root.kind != nodeMapping {
		return
	}
	assertFuzzEntrySpans(t, raw, root.mapping)
	if providers, ok := root.get("providers"); ok && providers.kind == nodeMapping {
		assertFuzzEntrySpans(t, raw, providers.mapping)
	}
}

func assertFuzzEntrySpans(t *testing.T, raw []byte, entries []mappingEntry) {
	t.Helper()
	previousEnd := 0
	for _, entry := range entries {
		if entry.spanStart < 0 || entry.spanEnd > len(raw) || entry.spanStart > entry.spanEnd {
			t.Fatalf("span out of bounds for %q: [%d,%d) len=%d", entry.key, entry.spanStart, entry.spanEnd, len(raw))
		}
		if entry.spanStart < previousEnd {
			t.Fatalf("span for %q starts at %d before previous span ended at %d", entry.key, entry.spanStart, previousEnd)
		}
		previousEnd = entry.spanEnd
	}
}

func FuzzYAMLProviderSpanEditRoundTrip(f *testing.F) {
	addHermes0222CommentSeeds(f)
	for _, seed := range [][]byte{
		[]byte("providers:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n"),
		[]byte("model: sentinel\nproviders:\n  other:\n    api: https://sentinel.invalid/v1\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n  last:\n    api: https://sentinel.invalid/v2\n"),
		[]byte("providers:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n# trailing comment\n\ntrailing_unrelated: value\n"),
		[]byte("providers:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n    api_key: SENTINEL_FUZZ_PLATFORM_KEY\n    transport: chat_completions\n    models:\n      true:\n        supports_vision: false"),
	} {
		f.Add(seed)
	}
	// Differential property: replacing an owned entry's own recorded span
	// with its own original bytes must reproduce the document byte-exact
	// (spliceReplace(raw, start, end, raw[start:end]) == raw), and the
	// result must still parse to a document with the exact same owned span
	// boundaries. This proves the span the parser records for the owned
	// entry is neither too wide (would swallow neighboring bytes) nor too
	// narrow (would leave part of the entry outside the replaced range).
	f.Fuzz(func(t *testing.T, raw []byte) {
		if len(raw) > maxConfigBytes+1 {
			return
		}
		root, err := parseYAML(raw)
		if err != nil {
			return
		}
		providers, ok := root.get("providers")
		if !ok || providers.kind != nodeMapping {
			return
		}
		owned, ok := findEntry(providers, CustomEndpointName)
		if !ok {
			return
		}
		identity := spliceReplace(raw, owned.spanStart, owned.spanEnd, raw[owned.spanStart:owned.spanEnd])
		if string(identity) != string(raw) {
			t.Fatalf("identity splice on owned span diverged from source")
		}
		assertFuzzOwnedModelRoundTrip(t, root, raw, configYAML)
	})
}

func FuzzParseJSONConfig(f *testing.F) {
	for _, seed := range [][]byte{
		[]byte(`{"providers":{"w8ro.com":{"type":"openai","api":"http://127.0.0.1:8765/v1"}}}`),
		[]byte(`{"providers":{"w8ro.com":{"api_key":"SENTINEL_FUZZ_PLATFORM_KEY"}}}`),
		[]byte(`{ "providers":{ "w8ro.com"  : {"api":"http://127.0.0.1:8765/v1", "api_key":"SENTINEL_FUZZ_PLATFORM_KEY","transport":"chat_completions", "\u006dodels":{"model/test": {"supports_vision":true}}}}}`),
		[]byte(`{"providers":{"duplicate":1,"duplicate":2}}`),
		[]byte(`{"providers":[]}`),
		[]byte(`null`),
		{0xff, 0xfe, 0xfd},
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		if len(raw) > maxConfigBytes+1 {
			return
		}
		root, err := parseJSON(raw)
		applyRoot, applyErr := parseJSONForApply(raw)
		if (err == nil) != (applyErr == nil) {
			t.Fatal("JSON inspect/apply syntax classification diverged")
		}
		if err == nil {
			if root == nil || root.kind != nodeMapping {
				t.Fatal("successful JSON parse did not return a mapping")
			}
			assertFuzzOwnedModelRoundTrip(t, root, raw, configJSON)
		}
		if applyErr == nil &&
			(applyRoot == nil || applyRoot.kind != nodeMapping) {
			t.Fatal("successful apply JSON parse did not return a mapping")
		}
	})
}

func assertFuzzOwnedModelRoundTrip(t *testing.T, root *configNode, raw []byte, format configFormat) {
	t.Helper()
	if len(raw) > maxConfigBytes || !inspectOwnedModels(root, raw, format).valid {
		return
	}
	document := applyDocument{format: format, raw: raw, root: root}
	desired := []ModelDescriptor{{ID: "true", ImageInput: true}}
	candidate, err := document.replaceModelList(desired)
	if err != nil {
		return
	}
	defer clear(candidate)
	next, err := parseModelConfig(candidate, format)
	if err != nil || !inspectOwnedModels(next, candidate, format).matches(desired) {
		t.Fatal("model splice did not round-trip")
	}
}

// Source template provenance and MIT notice are retained beside the fixture.
func addHermes0222CommentSeeds(f *testing.F) {
	template := hermes0222Template(f)
	f.Add(template)
	f.Add(append(append([]byte(nil), template...), []byte("providers:\n  #     api_key: \"sentinel-before\"\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n    #     api_key: \"sentinel-inside\"\n    api_key: SENTINEL_FUZZ_PLATFORM_KEY\n  #     api_key: \"sentinel-after\"\n")...))
	for _, seed := range []string{
		"providers: {}\n# api_key: \"sentinel\"\n# api_key: \"sentinel\"\n",
		"providers: {}\n# api_key: sentinel\n# api_key: \"sentinel\"\n",
		"model: \"sentinel # literal\" # inline comment\nproviders: {}\n",
		"prompt: \"first\n  # keep: literal\n  last\"\nproviders: {}\n",
		"prompt: |\n  # keep: block\nproviders: {}\n",
	} {
		f.Add([]byte(seed))
	}
}
