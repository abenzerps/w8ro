package hermes

import (
	"bytes"
	"strings"
	"testing"
)

func TestJSONSkipValuePreservesDelimiterDepthAndPosition(t *testing.T) {
	for _, test := range []struct {
		name, raw string
		pos       int
		ok        bool
	}{
		{"empty", " \t", 2, false},
		{"empty_object", " {},tail", 3, true},
		{"empty_array", " [] ,tail", 3, true},
		{"nested_object", `{"x":{"y":{}},"z":1},tail`, len(`{"x":{"y":{}},"z":1}`), true},
		{"nested_array", `[[1],[[]]],tail`, len(`[[1],[[]]]`), true},
		{"object_quoted_delimiters", `{"x":"{[}]\\\"}"},tail`, len(`{"x":"{[}]\\\"}"}`), true},
		{"array_quoted_delimiters", `["{[}]\\\"}","x"],tail`, len(`["{[}]\\\"}","x"]`), true},
		{"unclosed_object", `{"x":{}`, len(`{"x":{}`), false},
		{"unclosed_array", `[[1]`, len(`[[1]`), false},
		{"unclosed_object_string", `{"x":"SENTINEL`, len(`{"x":"SENTINEL`), false},
		{"unclosed_array_string", `["SENTINEL`, len(`["SENTINEL`), false},
		{"object_trailing_escape", "{\"x\":\"SENTINEL\\", len("{\"x\":\"SENTINEL\\") + 1, false},
		{"array_trailing_escape", "[\"SENTINEL\\", len("[\"SENTINEL\\") + 1, false},
		{"object_ignores_array_close", "{]}", 3, true},
		{"array_ignores_object_close", "[}]", 3, true},
		{"object_without_own_close", "{]", 2, false},
		{"array_without_own_close", "[}", 2, false},
		{"object_stops_inside_array", "{[}]", 3, true},
		{"array_stops_inside_object", "[{]}", 3, true},
		{"unterminated_string", `"SENTINEL`, len(`"SENTINEL`), false},
		{"scalar_at_eof", "123", 3, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			raw := []byte(test.raw)
			scanner := &jsonPathScanner{src: raw}
			ok := scanner.skipValue()
			if ok != test.ok || scanner.pos != test.pos || !bytes.Equal(raw, []byte(test.raw)) {
				t.Fatalf("skip: ok=%t pos=%d, want ok=%t pos=%d", ok, scanner.pos, test.ok, test.pos)
			}
		})
	}
	for _, delimiters := range [][2]string{{"{", "}"}, {"[", "]"}} {
		raw := strings.Repeat(delimiters[0], maxNestingDepth+1) + strings.Repeat(delimiters[1], maxNestingDepth+1) + ",tail"
		scanner := &jsonPathScanner{src: []byte(raw)}
		if !scanner.skipValue() || scanner.pos != 2*(maxNestingDepth+1) {
			t.Fatal("skip unexpectedly applied the strict parser depth budget")
		}
	}
}
