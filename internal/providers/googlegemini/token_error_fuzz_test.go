package googlegemini

import (
	"bytes"
	"encoding/json"
	"testing"
)

func FuzzOAuthTokenError(f *testing.F) {
	for _, input := range []string{
		`{"error":"invalid_client"}`, `{"error":"unauthorized_client"}`,
		`{"error":"deleted_client"}`, `{"error":"disabled_client"}`, `{"error":"invalid_grant"}`,
		`{"error":"invalid_client","error_description":"SENTINEL_PRIVATE_DESCRIPTION"}`,
		`{"error":"invalid_client","ERROR":"unknown"}`,
		`{"error":"Invalid_Client"}`, `{"error":"unknown"}`, `{"error":null}`,
		`{"nested":{"error":"invalid_client"}}`, `{"error":"invalid_client","error":"disabled_client"}`,
		`{"error":"invalid_client"} trailing`, `{"error":"\ud800"}`, `{"error":`,
	} {
		f.Add([]byte(input))
	}
	valid := []byte(`{"error":"invalid_client"}`)
	f.Add(append(bytes.Clone(valid), bytes.Repeat([]byte{' '}, maxProviderResponseBytes-len(valid))...))
	f.Add(append(bytes.Clone(valid), bytes.Repeat([]byte{' '}, maxProviderResponseBytes+1-len(valid))...))
	f.Fuzz(func(t *testing.T, input []byte) {
		before := bytes.Clone(input)
		classification := parseOAuthTokenError(input)
		if !bytes.Equal(before, input) {
			t.Fatal("parser mutated caller-owned body")
		}
		if classification == oauthTokenErrorUnknown {
			return
		}
		var document map[string]json.RawMessage
		if len(input) > maxProviderResponseBytes || json.Unmarshal(input, &document) != nil {
			t.Fatal("classification from invalid or oversized JSON")
		}
		var code string
		if json.Unmarshal(document["error"], &code) != nil {
			t.Fatal("classification without a top-level error string")
		}
		switch classification {
		case oauthTokenErrorInvalidGrant:
			if code != "invalid_grant" {
				t.Fatal("incorrect grant classification")
			}
		case oauthTokenErrorClientUpdateRequired:
			switch code {
			case "invalid_client", "unauthorized_client", "deleted_client", "disabled_client":
			default:
				t.Fatal("classification outside closed client-error set")
			}
		default:
			t.Fatal("unknown classification escaped parser")
		}
	})
}
