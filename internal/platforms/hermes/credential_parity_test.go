package hermes

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

// This oracle uses the standard JSON decoder on test-only, synthetic bytes.
// Production inspection keeps credentials out of its retained AST.
func referenceJSONCredential(t testing.TB, raw []byte, limit int) ([]byte, scalarState) {
	t.Helper()
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal("invalid reference fixture")
	}
	var selected map[string]json.RawMessage
	for _, field := range []string{"providers", "custom_providers"} {
		value := bytes.TrimSpace(doc[field])
		if len(value) == 0 {
			continue
		}
		if field == "providers" && value[0] == '{' {
			var providers map[string]map[string]json.RawMessage
			if err := json.Unmarshal(value, &providers); err != nil {
				t.Fatal("invalid provider mapping")
			}
			selected = providers[CustomEndpointName]
		} else if value[0] == '[' {
			var providers []map[string]json.RawMessage
			if err := json.Unmarshal(value, &providers); err != nil {
				t.Fatal("invalid provider sequence")
			}
			for _, provider := range providers {
				for _, name := range []string{"id", "name"} {
					var id string
					if json.Unmarshal(provider[name], &id) == nil && id == CustomEndpointName {
						selected = provider
					}
				}
			}
		}
		if selected != nil {
			break
		}
	}
	value, present := selected["api_key"]
	if !present {
		return nil, scalarMissing
	}
	var scalar any
	decoder := json.NewDecoder(bytes.NewReader(value))
	decoder.UseNumber()
	if err := decoder.Decode(&scalar); err != nil {
		t.Fatal("invalid reference scalar")
	}
	if scalar == nil {
		return nil, scalarNull
	}
	text, ok := scalar.(string)
	if !ok {
		return nil, scalarNonString
	}
	if len(text) == 0 {
		return nil, scalarEmpty
	}
	if len(text) > limit {
		return nil, scalarOverflow
	}
	return []byte(text), scalarValid
}

func jsonCredentialShapes(credential string) []string {
	endpoint := `"api":"http://127.0.0.1:8765/v1","transport":"chat_completions"`
	key := ""
	if credential != "" {
		key = `,"api_key":` + credential
	}
	return []string{
		`{"providers":{"w8ro.com":{` + endpoint + key + `}}}`,
		`{"providers":[{"id":"w8ro.com",` + endpoint + key + `}]}`,
		`{"custom_providers":[{"name":"w8ro.com",` + endpoint + key + `}]}`,
	}
}

func TestJSONCredentialExtractionSelectsAcceptedOwnedShapes(t *testing.T) {
	fixtures := append(jsonCredentialShapes(`"SENTINEL_OWNED_KEY"`),
		`{"providers":[{"api_key":"SENTINEL_FOREIGN_BEFORE","name":"w8ro.com.other","api":"https://sentinel.invalid/v1"},{"api_key":"SENTINEL_OWNED_KEY","api":"http://127.0.0.1:8765/v1","name":"w8ro.com"},{"id":"other","api":"https://sentinel.invalid/v1","api_key":"SENTINEL_FOREIGN_AFTER"}]}`,
		`{"providers":{},"custom_providers":[{"api_key":"SENTINEL_OWNED_KEY","id":"w8ro.com","api":"http://127.0.0.1:8765/v1"}]}`,
		`{"providers":null,"custom_providers":[{"api_key":"SENTINEL_OWNED_KEY","name":"w8ro.com","api":"http://127.0.0.1:8765/v1"}]}`,
		`{"providers":{"foreign":{"api_key":"SENTINEL_FOREIGN_KEY","api":"https://sentinel.invalid/v1"}},"custom_providers":[{"name":"w8ro.com","api_key":"SENTINEL_OWNED_KEY","api":"http://127.0.0.1:8765/v1"}]}`,
		`{"custom_providers":[{"name":"foreign","api":"https://sentinel.invalid/v1","api_key":"SENTINEL_FOREIGN_KEY"}],"providers":{"w8ro.com":{"api_key":"SENTINEL_OWNED_KEY","api":"http://127.0.0.1:8765/v1"}}}`,
		`{"\u0070roviders":[{"\u0061pi_key":"SENTINEL_OWNED_\u004bEY","api":"http://127.0.0.1:8765/v1","\u0069d":"\u00778ro.com"}]}`,
		`{"custom_providers":[{"api_key":"SENTINEL_OWNED_\ud83d\ude00","api":"http://127.0.0.1:8765/v1","\u006eame":"w8ro\u002ecom"}]}`,
		`{"providers":[{"id":"w8ro.com.other","api":"https://sentinel.invalid/v1","api_key":"SENTINEL_FOREIGN_KEY"}]}`,
	)
	for i, fixture := range fixtures {
		t.Run(string(rune('a'+i)), func(t *testing.T) {
			raw := []byte(fixture)
			root, err := parseJSON(raw)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := projectConfig(root, ProviderSourceJSON, true); err != nil {
				t.Fatal(err)
			}
			before := bytes.Clone(raw)
			got, state := scanJSONKeyMutable(raw, maxCredentialBytes)
			defer clear(got)
			want, wantState := referenceJSONCredential(t, raw, maxCredentialBytes)
			defer clear(want)
			if state != wantState || !bytes.Equal(got, want) {
				t.Fatal("owned extraction disagrees with accepted shape")
			}
			if !bytes.Equal(raw, before) {
				t.Fatal("scanner changed input")
			}
			// Retention is checked on every credential node, including foreign entries.
			assertJSONCredentialNodesDropped(t, root)
		})
	}
}

func assertJSONCredentialNodesDropped(t testing.TB, node *configNode) {
	t.Helper()
	if node == nil {
		return
	}
	for _, entry := range node.mapping {
		if credentialField(entry.key) && entry.value != nil && entry.value.kind != nodeNull {
			t.Fatal("inspection retained a credential node")
		}
		assertJSONCredentialNodesDropped(t, entry.value)
	}
	for _, value := range node.sequence {
		assertJSONCredentialNodesDropped(t, value)
	}
}

func TestJSONCredentialExtractionScalarBoundsAndNoRetention(t *testing.T) {
	for _, scalar := range []string{"", `null`, `""`, `false`, `123`, `[]`, `{}`, `"SENTINEL_KEY"`, `"SENTINEL_\ud83d\ude00"`, `"` + strings.Repeat("S", maxCredentialBytes) + `"`, `"` + strings.Repeat("S", maxCredentialBytes+1) + `"`} {
		for _, fixture := range jsonCredentialShapes(scalar) {
			raw := []byte(fixture)
			root, err := parseJSON(raw)
			if err != nil {
				t.Fatal(err)
			}
			assertJSONCredentialNodesDropped(t, root)
			for _, limit := range []int{0, 8, maxCredentialBytes} {
				got, state := scanJSONKeyMutable(raw, limit)
				want, wantState := referenceJSONCredential(t, raw, limit)
				equal := state == wantState && bytes.Equal(got, want)
				clear(got)
				clear(want)
				if !equal {
					t.Fatal("bounded scalar extraction mismatch")
				}
			}
		}
	}
	got, state := scanJSONKeyMutable(bytes.Repeat([]byte{' '}, maxConfigBytes+1), maxCredentialBytes)
	if got != nil || state != scalarMissing {
		t.Fatal("oversize raw input was scanned")
	}
}

func TestJSONCredentialReferenceClassifiesLargeExponentNumbers(t *testing.T) {
	for _, number := range []string{"1e400", "-1e400", "1e-400", "-1e-400"} {
		for shape, fixture := range jsonCredentialShapes(number) {
			t.Run(number+"/"+string(rune('a'+shape)), func(t *testing.T) {
				raw := []byte(fixture)
				root, err := parseJSON(raw)
				if err != nil {
					t.Fatal(err)
				}
				projection, err := projectConfig(root, ProviderSourceJSON, true)
				if err != nil || projection.ownedDefective {
					t.Fatal("syntax-valid numeric credential changed accepted shape")
				}
				want, wantState := referenceJSONCredential(t, raw, maxCredentialBytes)
				defer clear(want)
				got, state := scanJSONKeyMutable(raw, maxCredentialBytes)
				defer clear(got)
				if wantState != scalarNonString || state != scalarNonString || len(want) != 0 || len(got) != 0 {
					t.Fatal("numeric credential was not classified as non-string")
				}
				assertJSONCredentialNodesDropped(t, root)
			})
		}
	}
}

func FuzzJSONCredentialExtractionMatchesAcceptedShapes(f *testing.F) {
	for _, number := range []string{"1e400", "-1e400", "1e-400", "-1e-400"} {
		for _, fixture := range jsonCredentialShapes(number) {
			f.Add([]byte(fixture), uint16(maxCredentialBytes))
		}
	}
	for _, fixture := range jsonCredentialShapes(`"SENTINEL_FUZZ_KEY"`) {
		f.Add([]byte(fixture), uint16(maxCredentialBytes))
	}
	for _, raw := range []string{
		`{"providers":{},"custom_providers":[{"api_key":"SENTINEL_FUZZ_\u004bEY","name":"w8ro.com","api":"http://127.0.0.1:8765/v1"}]}`,
		`{"providers":[{"name":"foreign","api":"https://sentinel.invalid/v1","api_key":"SENTINEL_FOREIGN"},{"api_key":"SENTINEL_\ud83d\ude00","id":"w8ro.com","api":"http://127.0.0.1:8765/v1"}]}`,
		`{"providers":[{"name":"w8ro.com.other","api":"https://sentinel.invalid/v1","api_key":"SENTINEL_FOREIGN"}]}`,
		`{"providers":[{"id":"w8ro.com","api":"http://127.0.0.1:8765/v1","api_key":null}]}`,
		`{"providers":[{}}`, `{"providers":{"w8ro.com":{"api_key":"SENTINEL_A","api_key":"SENTINEL_B"}}}`,
	} {
		f.Add([]byte(raw), uint16(12))
	}
	f.Fuzz(func(t *testing.T, raw []byte, bound uint16) {
		if len(raw) > 64<<10 {
			return
		}
		limit := int(bound) % (maxCredentialBytes + 1)
		got, state := scanJSONKeyMutable(raw, limit)
		defer clear(got)
		if len(got) > limit {
			t.Fatal("scanner exceeded credential bound")
		}
		root, err := parseJSON(raw)
		if err != nil {
			return
		}
		projection, err := projectConfig(root, ProviderSourceJSON, true)
		if err != nil || projection.ownedDefective {
			return
		}
		want, wantState := referenceJSONCredential(t, raw, limit)
		defer clear(want)
		if state != wantState || !bytes.Equal(got, want) {
			t.Fatal("scanner diverged from accepted shape and bounded reference")
		}
		assertJSONCredentialNodesDropped(t, root)
	})
}

func TestJSONKeyScannerRejectsOversizedKey(t *testing.T) {
	t.Parallel()

	oversized := `{"` + strings.Repeat("k", maxKeyBytes+1) + `":"v","providers":{"w8ro.com":{"api_key":"SENTINEL"}}}`
	got, state := scanJSONKeyMutable([]byte(oversized), maxCredentialBytes)
	defer clear(got)
	if state != scalarMissing || len(got) != 0 {
		t.Fatalf("oversized key scan = (%q, %v), want (nil, scalarMissing)", got, state)
	}
}

func TestCanonicalProviderEqualUsesMutableKeyExtraction(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		yaml  string
		key   string
		equal bool
	}{
		{
			name:  "double_quoted_escaped_solidus_and_surrogate",
			yaml:  "providers:\n  w8ro.com:\n    api: \"" + canonicalBaseURL() + "\"\n    api_key: \"SENTINEL\\/\\uD83D\\uDE00\"\n    transport: \"chat_completions\"\n",
			key:   "SENTINEL/\U0001F600",
			equal: true,
		},
		{
			name:  "single_quoted_match",
			yaml:  "providers:\n  w8ro.com:\n    api: \"" + canonicalBaseURL() + "\"\n    api_key: 'SENTINEL''KEY'\n    transport: \"chat_completions\"\n",
			key:   "SENTINEL'KEY",
			equal: true,
		},
		{
			name:  "mismatched_key",
			yaml:  "providers:\n  w8ro.com:\n    api: \"" + canonicalBaseURL() + "\"\n    api_key: \"SENTINEL_A\"\n    transport: \"chat_completions\"\n",
			key:   "SENTINEL_B",
			equal: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, err := parseYAML([]byte(tc.yaml))
			if err != nil {
				t.Fatalf("parseYAML error = %v", err)
			}
			providers, ok := root.get("providers")
			if !ok {
				t.Fatal("missing providers")
			}
			if got := canonicalProviderEqual(providers, []byte(tc.key)); got != tc.equal {
				t.Fatalf("canonicalProviderEqual = %v, want %v", got, tc.equal)
			}
		})
	}
}
