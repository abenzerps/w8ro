package openclaw

import (
	"bytes"
	"encoding/json"
	"testing"
	"unicode/utf8"
)

func FuzzOpenClawJSON5String(f *testing.F) {
	seeds := [][]byte{
		[]byte(`""`),
		[]byte(`''`),
		[]byte(`"`),
		[]byte(``),
		[]byte(`"plain-ascii-token"`),
		[]byte(`"escaped\"\\\/\b\f\n\r\t"`),
		[]byte(`"\u0000\u0041\u00e9\u00aB\u2028\uFFFD"`),
		[]byte(`"\uD83D\uDE00"`),
		[]byte(`"\uD800\uDC00\uDBFF\uDFFF"`),
		[]byte(`"utf8-café-😀"`),
		[]byte(`"\uD83D"`),
		[]byte(`"\uDE00"`),
		[]byte(`"\uDE00\uD83D"`),
		[]byte(`"\uD83D\u0041"`),
		[]byte(`"\u12"`),
		[]byte(`"\u123Z"`),
		[]byte("\"a\x01b\""),
		[]byte(`"unescaped"quote"`),
		{'"', 0xff, '"'},
		[]byte(`"\a"`),
		[]byte(`"\x41"`),
		[]byte(`"\U0001F600"`),
		[]byte(`'single-quoted'`),
		[]byte(`'it\'s\n\"ok\"\\\/\b\f\r\t'`),
		[]byte(`'\u0041'`),
		[]byte(`'\x41'`),
		[]byte(`'unterminated\`),
	}
	for _, seed := range seeds {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, raw []byte) {
		got, err := decodeJSON5String(raw)
		if len(raw) == 0 || (raw[0] != '"' && raw[0] != '\'') {
			if err == nil || got != nil {
				t.Fatalf("decodeJSON5String(%q) = (%q, %v), want (nil, err)", raw, got, err)
			}
			return
		}
		if raw[0] == '"' {
			valid := validDoubleQuotedJSON(raw)
			if !valid {
				if err == nil || got != nil {
					t.Fatalf("decodeJSON5String(%q) = (%q, %v), want (nil, err) matching validDoubleQuotedJSON=false", raw, got, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("decodeJSON5String(%q) failed with %v despite validDoubleQuotedJSON=true", raw, err)
			}
			if !utf8.Valid(got) {
				t.Fatalf("decodeJSON5String(%q) returned invalid UTF-8: %x", raw, got)
			}
			var want string
			if unmarshalErr := json.Unmarshal(raw, &want); unmarshalErr != nil {
				t.Fatalf("json.Unmarshal(%q) failed with %v despite validDoubleQuotedJSON=true", raw, unmarshalErr)
			}
			if !bytes.Equal(got, []byte(want)) {
				t.Fatalf("decodeJSON5String(%q) = %x, want %x", raw, got, []byte(want))
			}
			return
		}
		if err != nil && got != nil {
			t.Fatalf("decodeJSON5String(%q) returned non-nil slice %q with error %v", raw, got, err)
		}
	})
}
