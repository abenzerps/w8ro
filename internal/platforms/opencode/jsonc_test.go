package opencode

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestJSONCReferenceLoaderSemantics(t *testing.T) {
	// OpenCode v2.1.4 config.ts:112 uses jsonc-parser@3.3.1 (bun.lock)
	// with allowTrailingComma:true. Its scanner rejects BOM; parse assigns
	// currentParent[currentProperty] = value, so foreign duplicate keys use last.
	for _, test := range []struct {
		name, raw string
		valid     bool
	}{
		{"comments_trailing_CRLF", "{\r\n// comment\r\n\"providers\":{},\r\n}", true},
		{"block_comment", `{"a":/*keep*/[1,2,],}`, true},
		{"foreign_duplicate", `{"foreign":{"same":1,"same":2}}`, true},
		{"empty_key_and_surrogate_pair", `{"":"\ud83d\ude00"}`, true},
		{"BOM", "\ufeff{}", false},
		{"single_quote", `{'providers':{}}`, false},
		{"unquoted_key", `{providers:{}}`, false},
		{"bad_escape", `{"a":"\x41"}`, false},
		{"unescaped_control", "{\"a\":\"\t\"}", false},
		{"unterminated_comment", `{}/*`, false},
		{"missing_comma", `{"a":1 "b":2}`, false},
		{"extra_root", `{} {}`, false},
		{"hex_number", `{"a":0x10}`, false},
		{"leading_plus", `{"a":+1}`, false},
		{"leading_zero", `{"a":01}`, false},
		{"array_root", `[]`, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := parseJSONC([]byte(test.raw))
			if (err == nil) != test.valid {
				t.Fatalf("parse validity=%v, want %v", err == nil, test.valid)
			}
		})
	}
	raw := []byte(`{"foreign":{"same":1,"same":2}}`)
	root, err := parseJSONC(raw)
	if err != nil {
		t.Fatal(err)
	}
	foreign, _, _ := findUniqueMember(root, "foreign")
	// The parser retains both spans, and the last value matches the loader's
	// effective value without rewriting either occurrence.
	members := foreign.value.object.members
	if len(members) != 2 || string(raw[members[1].value.start:members[1].value.end]) != "2" {
		t.Fatal("foreign last-wins spans lost")
	}
	var reference map[string]map[string]int
	if json.Unmarshal(raw, &reference) != nil || reference["foreign"]["same"] != 2 {
		t.Fatal("duplicate last value differs")
	}
}

func FuzzJSONCSplicePreservesForeignBytes(f *testing.F) {
	for _, seed := range []string{`{}`, `{"providers":{}}`, "{\r\n//keep\r\n\"provider\":{\"other\":{}},\r\n}", `{"foreign":{"same":1,"same":2},"providers":{"sibling":{},}}`, `{"providers":{"w8ro.com":{}}}`, `{"providers":{},"providers":{}}`, "\ufeff{}", `{'bad':true}`, `{"string":"\ud83d\ude00"}`} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		if len(raw) > 64<<10 {
			return
		}
		root, err := parseJSONC(raw)
		if err != nil {
			return
		}
		// Only unambiguous v2 paths are eligible for the splice operation.
		owned, found, err := ownedMember(root)
		if err != nil {
			return
		}
		models := []ModelDescriptor{{ID: "SENTINEL_MODEL", Name: "Sentinel"}}
		candidate, err := spliceConnected(raw, root, []byte("SENTINEL_KEY"), models, "http://127.0.0.1:8765/v1")
		if err != nil {
			return
		}
		defer clear(candidate)
		parsed, err := parseJSONC(candidate)
		if err != nil || !canonicalWithKey(candidate, parsed, []byte("SENTINEL_KEY"), models, "http://127.0.0.1:8765/v1") {
			t.Fatal("splice produced invalid provider")
		}
		if found && (!bytes.HasPrefix(candidate, raw[:owned.value.start]) || !bytes.HasSuffix(candidate, raw[owned.value.end:])) {
			t.Fatal("repair changed foreign bytes")
		}
		removed, err := spliceDisconnected(candidate, parsed)
		if err != nil {
			t.Fatal("remove failed")
		}
		if _, err := parseJSONC(removed); err != nil {
			t.Fatal("remove produced invalid document")
		}
	})
}

func TestJSONCBounds(t *testing.T) {
	for _, test := range []struct {
		name  string
		raw   []byte
		parse error
	}{
		{"file_size", []byte(strings.Repeat(" ", maxConfigBytes+1)), errConfigInvalid},
		{"nesting_depth", []byte(`{"nested":` + strings.Repeat("[", maxNestingDepth+2) + `0` + strings.Repeat("]", maxNestingDepth+2) + `}`), errConfigTooLarge},
		{"node_count", []byte(`{"nodes":[` + strings.Repeat("0,", maxNodeCount) + `0]}`), errConfigTooLarge},
		{"quoted_token", []byte(`{"token":"` + strings.Repeat("x", maxTokenBytes+1) + `"}`), errConfigTooLarge},
		{"bare_token", []byte(`{"token":` + strings.Repeat("1", maxTokenBytes+1) + `}`), errConfigTooLarge},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := parseJSONC(test.raw); !errors.Is(err, test.parse) {
				t.Fatalf("parse error=%v, want %v", err, test.parse)
			}
			if !errors.Is(test.parse, errConfigTooLarge) {
				return
			}
			port, _, _ := fixture(t)
			path := writeFixture(t, port, "opencode.jsonc", string(test.raw), 0o600)
			_, err := port.Inspect(context.Background())
			assertCode(t, err, "opencode_inspect_too_large")
			if !bytes.Equal(test.raw, readFixture(t, path)) {
				t.Fatal("bounded inspection wrote")
			}
		})
	}
}
