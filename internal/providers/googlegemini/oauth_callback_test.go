package googlegemini

import (
	"bytes"
	"testing"
)

func TestCallbackDecodedBuffersAreZeroedOnFailure(t *testing.T) {
	state := []byte("AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA")
	for _, query := range []string{
		"code=SENTINEL_CODE&broken",
		"state=SENTINEL_STATE&broken",
		"code=SENTINEL_CODE&%GG=state",
		"state=SENTINEL_STATE&%GG=code",
		"code=SENTINEL_CODE&state=SENTINEL%GG",
		"state=SENTINEL_STATE&code=SENTINEL%GG",
		"code=SENTINEL_CODE&code=SENTINEL_DUPLICATE",
		"state=SENTINEL_STATE&state=SENTINEL_DUPLICATE",
		"code=SENTINEL_CODE&other=SENTINEL_OTHER",
		"state=SENTINEL_STATE&other=SENTINEL_OTHER",
		"code=invalid+code&state=" + string(state),
		"state=" + string(state) + "&code=invalid+code",
		"code=SENTINEL_CODE&state=SENTINEL_MISMATCH",
		"state=SENTINEL_MISMATCH&code=SENTINEL_CODE",
	} {
		t.Run(query, func(t *testing.T) {
			var retained [][]byte
			decode := func(input []byte) ([]byte, bool) {
				decoded, ok := decodeQueryComponent(input)
				if decoded != nil {
					retained = append(retained, decoded)
				}
				return decoded, ok
			}
			code, err := parseCallbackWithDecoder([]byte(redirectURI+"?"+query), state, decode)
			if err == nil || code != nil || len(retained) == 0 {
				t.Fatal("expected rejection after decoding")
			}
			for _, decoded := range retained {
				if !allZero(decoded) {
					t.Fatal("decoded callback bytes retained on failure")
				}
			}
		})
	}
	for _, input := range []string{"", redirectURI + "?code=SENTINEL", redirectURI + "?code=x&state=y&other=z", redirectURI + "?code=x&state=y#fragment"} {
		calls := 0
		_, err := parseCallbackWithDecoder([]byte(input), state, func(input []byte) ([]byte, bool) {
			calls++
			return decodeQueryComponent(input)
		})
		if err == nil || calls != 0 {
			t.Fatal("early rejection decoded input")
		}
	}
}

func TestCallbackSuccessTransfersCodeAndClearsState(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		state := []byte("AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA")
		query := "code=SENTINEL_CODE&state=" + string(state)
		codeIndex := 1
		if reverse {
			query = "state=" + string(state) + "&code=SENTINEL_CODE"
			codeIndex = 3
		}
		input := []byte(redirectURI + "?" + query)
		before := bytes.Clone(input)
		var retained [][]byte
		code, err := parseCallbackWithDecoder(input, state, func(input []byte) ([]byte, bool) {
			decoded, ok := decodeQueryComponent(input)
			retained = append(retained, decoded)
			return decoded, ok
		})
		if err != nil || !bytes.Equal(code, []byte("SENTINEL_CODE")) {
			t.Fatal("successful code was lost or zeroed")
		}
		for index, decoded := range retained {
			if index != codeIndex && !allZero(decoded) {
				t.Fatal("successful callback retained state or key")
			}
		}
		if !bytes.Equal(input, before) || !bytes.Equal(state, bytes.Repeat([]byte{'A'}, 43)) {
			t.Fatal("callback changed caller-owned input or expected state")
		}
		clear(code)
		if !allZero(retained[codeIndex]) {
			t.Fatal("returned code does not own the decoded buffer")
		}
	}
}
