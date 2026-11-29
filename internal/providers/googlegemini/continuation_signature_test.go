package googlegemini

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestThoughtSignatureValidationWipesDecodedBytes(t *testing.T) {
	for _, test := range []struct {
		name  string
		wire  []byte
		valid bool
	}{
		{"ascii", []byte(`"SENTINEL"`), true},
		{"large", append(append([]byte{'"'}, bytes.Repeat([]byte{'S'}, 70384)...), '"'), true},
		{"event_bound", append(append([]byte{'"'}, bytes.Repeat([]byte{'S'}, maxContinuationSignatureBytes-2)...), '"'), true},
		{"oversize", append(append([]byte{'"'}, bytes.Repeat([]byte{'S'}, maxContinuationSignatureBytes-1)...), '"'), false},
		{"utf8", []byte(`"SENTINEL_İ_😀"`), true},
		{"escaped_unicode", []byte(`"SENTINEL_\u0130_\ud83d\ude00"`), true},
		{"escaped_controls", []byte(`"SENTINEL_\b\f\n\r\t\/\\\""`), true},
		{"whitespace", []byte(" \t\"SENTINEL\"\n"), true},
		{"empty", []byte(`""`), false},
		{"null", []byte(`null`), false},
		{"unterminated", []byte(`"SENTINEL`), false},
		{"unknown_escape", []byte(`"SENTINEL_\x"`), false},
		{"unterminated_escape", []byte(`"SENTINEL_\`), false},
		{"invalid_utf8", []byte{'"', 'S', 0xff, '"'}, false},
		{"replacement", []byte(`"SENTINEL_�"`), false},
		{"escaped_replacement", []byte(`"SENTINEL_\ufffd"`), false},
		{"lone_high_surrogate", []byte(`"SENTINEL_\ud800"`), false},
		{"lone_low_surrogate", []byte(`"SENTINEL_\udc00"`), false},
		{"bad_surrogate_pair", []byte(`"SENTINEL_\ud800\u0041"`), false},
		{"bad_hex", []byte(`"SENTINEL_\u0xxx"`), false},
		{"raw_control", []byte{'"', 'S', '\n', '"'}, false},
		{"trailing_value", []byte(`"SENTINEL" true`), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			before := bytes.Clone(test.wire)
			scratch := bytes.Repeat([]byte{0xa5}, len(test.wire))
			if got := validateThoughtSignatureBytes(json.RawMessage(test.wire), scratch); got != test.valid {
				t.Fatalf("byte validation=%t, want %t", got, test.valid)
			}
			if !bytes.Equal(scratch, make([]byte, len(scratch))) {
				t.Fatal("decoded signature buffer was not wiped")
			}
			if !bytes.Equal(before, test.wire) {
				t.Fatal("borrowed JSON was changed")
			}
			if got := validThoughtSignature(test.wire); got != test.valid {
				t.Fatalf("validation wrapper=%t, want %t", got, test.valid)
			}
		})
	}
	scratch := []byte{0xa5}
	if validateThoughtSignatureBytes([]byte(`"SENTINEL"`), scratch) || scratch[0] != 0 {
		t.Fatal("undersized scratch was accepted or not wiped")
	}
}

func FuzzThoughtSignatureValidation(f *testing.F) {
	for _, seed := range [][]byte{[]byte(`"SENTINEL"`), []byte(`"\ud83d\ude00"`), []byte(`"\ud800"`), []byte(`"\ufffd"`), []byte(`"truncated`), []byte{0xff}, append(append([]byte{'"'}, bytes.Repeat([]byte{'S'}, 70384)...), '"')} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, value []byte) {
		if len(value) > maxContinuationSignatureBytes+1 {
			return
		}
		before := bytes.Clone(value)
		scratch := bytes.Repeat([]byte{0xa5}, len(value))
		got := validateThoughtSignatureBytes(value, scratch)
		// The standard decoder is a test-only oracle; production retains no string.
		var decoded string
		want := len(value) > 0 && len(value) <= maxContinuationSignatureBytes && json.Unmarshal(value, &decoded) == nil && decoded != "" && utf8.ValidString(decoded) && !strings.ContainsRune(decoded, utf8.RuneError)
		if got != want {
			t.Fatal("byte validation differs from JSON string/Unicode contract")
		}
		if !bytes.Equal(before, value) || !bytes.Equal(scratch, make([]byte, len(scratch))) {
			t.Fatal("borrowed bytes changed or decoded buffer retained")
		}
	})
}
