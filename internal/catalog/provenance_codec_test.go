package catalog

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
	corecatalog "github.com/abenzerps/w8ro/internal/core/catalog"
)

func mustProvenanceBinding(
	t *testing.T,
	snapshot corecatalog.Snapshot,
	revision app.ModelCatalogSemanticRevision,
) app.CatalogProvenanceBinding {
	t.Helper()
	binding, err := provenanceBindingForSnapshot(snapshot, revision)
	if err != nil {
		t.Fatal(err)
	}
	return binding
}

func TestCatalogV1CanonicalEncodingByteContractIsUnchanged(t *testing.T) {
	encoded, err := CanonicalEncodeCatalog(corecatalog.NewCatalog(), 7)
	if err != nil {
		t.Fatal(err)
	}
	want := "{\n  \"schema_version\": 1,\n  \"revision\": 7,\n  \"snapshots\": []\n}\n"
	if string(encoded) != want {
		t.Fatalf("catalog v1 canonical bytes changed:\n%s", encoded)
	}

	owner := mustOwner(t, "google-gemini", "acct-1", "personal", "personal")
	catalogValue := corecatalog.NewCatalog()
	if err := catalogValue.Put(mustSnapshot(t, owner, "gemini-1.5-flash")); err != nil {
		t.Fatal(err)
	}
	encoded, err = CanonicalEncodeCatalog(catalogValue, 9)
	if err != nil {
		t.Fatal(err)
	}
	want = `{
  "schema_version": 1,
  "revision": 9,
  "snapshots": [
    {
      "provider_id": "google-gemini",
      "account_id": "acct-1",
      "account_kind": "personal",
      "scope_key": "personal",
      "credential_generation": 1,
      "fetched_at": "2026-07-25T18:00:00Z",
      "freshness": "fresh",
      "variants": [
        {
          "host_model_id": "gemini-1.5-flash",
          "provider_model_id": "gemini-1.5-flash",
          "execution_model_id": "gemini-1.5-flash",
          "family_id": "family-a",
          "display_name": "Gemini Model",
          "capabilities": [
            "text",
            "thinking"
          ],
          "context_token_limit": 1048576,
          "output_token_limit": 8192
        }
      ]
    }
  ]
}
`
	if string(encoded) != want {
		t.Fatalf("non-empty catalog v1 canonical bytes changed:\n%s", encoded)
	}
}

func TestCatalogProvenanceCanonicalRoundTripAndOrdering(t *testing.T) {
	ownerA := mustOwner(t, "google-gemini", "acct-1", "personal", "personal")
	ownerB := mustOwner(t, "google-gemini", "acct-2", "personal", "personal")
	snapshotA := mustSnapshot(t, ownerA, "gemini-1.5-flash")
	snapshotB := mustSnapshot(t, ownerB, "gemini-1.5-pro")
	revision := mustSemanticRevision(t)
	provenance, err := app.NewCatalogProvenance(
		app.CatalogProvenanceDocumentValid,
		[]app.CatalogProvenanceBinding{
			mustProvenanceBinding(t, snapshotB, revision),
			mustProvenanceBinding(t, snapshotA, revision),
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	encoded, err := CanonicalEncodeCatalogProvenance(provenance)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasSuffix(encoded, []byte("\n")) || bytes.HasSuffix(encoded, []byte("\n\n")) {
		t.Fatalf("companion canonical encoding must end in one LF: %q", encoded)
	}
	if bytes.Index(encoded, []byte(`"account_id": "acct-1"`)) >=
		bytes.Index(encoded, []byte(`"account_id": "acct-2"`)) {
		t.Fatal("owner bindings are not in canonical owner order")
	}

	decoded, err := StrictDecodeCatalogProvenance(encoded)
	if err != nil {
		t.Fatal(err)
	}
	if !provenanceEqual(decoded, provenance) {
		t.Fatal("canonical companion round-trip changed bindings")
	}
	reencoded, err := CanonicalEncodeCatalogProvenance(decoded)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(encoded, reencoded) {
		t.Fatal("canonical companion encoding is not stable")
	}
}

func TestCanonicalCatalogSnapshotDigestExactBinding(t *testing.T) {
	owner := mustOwner(t, "google-gemini", "acct-1", "personal", "personal")
	snapshot := mustSnapshot(t, owner, "gemini-1.5-flash")
	dto, _, err := canonicalSnapshotDTO(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	canonical, err := encodeCanonicalSnapshotDTO(dto)
	if err != nil {
		t.Fatal(err)
	}
	wantBytes := sha256.Sum256(canonical)
	want := "sha256:" + hex.EncodeToString(wantBytes[:])

	digest, err := CanonicalCatalogSnapshotDigest(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if digest.String() != want {
		t.Fatalf("snapshot digest mismatch: got %s want %s", digest.String(), want)
	}
	binding := mustProvenanceBinding(t, snapshot, mustSemanticRevision(t))
	if !provenanceBindingMatchesSnapshot(binding, snapshot) {
		t.Fatal("exact binding did not match canonical snapshot")
	}

	container := corecatalog.NewCatalog()
	if err := container.Put(snapshot); err != nil {
		t.Fatal(err)
	}
	if err := container.MarkStale(owner); err != nil {
		t.Fatal(err)
	}
	stale, found, err := container.Get(owner)
	if err != nil || !found {
		t.Fatal("stale snapshot missing")
	}
	if provenanceBindingMatchesSnapshot(binding, stale) {
		t.Fatal("binding matched a changed snapshot")
	}
}

func encodeCanonicalSnapshotDTO(dto snapshotDTO) ([]byte, error) {
	buffer := &bytes.Buffer{}
	encoder := json.NewEncoder(buffer)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(dto); err != nil {
		return nil, err
	}
	return buffer.Bytes(), nil
}

func TestStrictDecodeCatalogProvenanceDocumentFailureClasses(t *testing.T) {
	tests := []struct {
		name string
		data string
		want error
	}{
		{name: "empty", data: "", want: ErrCatalogProvenanceCorrupt},
		{name: "missing schema", data: `{"bindings":[]}`, want: ErrCatalogProvenanceCorrupt},
		{name: "null schema", data: `{"schema_version":null,"bindings":[]}`, want: ErrCatalogProvenanceCorrupt},
		{name: "missing bindings", data: `{"schema_version":1}`, want: ErrCatalogProvenanceCorrupt},
		{name: "null bindings", data: `{"schema_version":1,"bindings":null}`, want: ErrCatalogProvenanceCorrupt},
		{name: "unknown field", data: `{"schema_version":1,"bindings":[],"extra":true}`, want: ErrCatalogProvenanceCorrupt},
		{name: "duplicate field", data: `{"schema_version":1,"schema_version":1,"bindings":[]}`, want: ErrCatalogProvenanceCorrupt},
		{name: "trailing value", data: `{"schema_version":1,"bindings":[]} {}`, want: ErrCatalogProvenanceCorrupt},
		{name: "trailing bracket", data: `{"schema_version":1,"bindings":[]}]`, want: ErrCatalogProvenanceCorrupt},
		{name: "trailing brace", data: `{"schema_version":1,"bindings":[]}}`, want: ErrCatalogProvenanceCorrupt},
		{name: "case variant schema_version v1", data: `{"Schema_Version":1,"bindings":[]}`, want: ErrCatalogProvenanceCorrupt},
		{name: "case variant schema_version v2", data: `{"Schema_Version":2,"bindings":[]}`, want: ErrCatalogProvenanceCorrupt},
		{name: "case variant bindings", data: `{"schema_version":1,"Bindings":[]}`, want: ErrCatalogProvenanceCorrupt},
		{name: "unknown version", data: `{"schema_version":0,"bindings":[]}`, want: ErrCatalogProvenanceUnsupported},
		{name: "forward version", data: `{"schema_version":2,"bindings":[],"future_field":{"nested":true}}`, want: ErrCatalogProvenanceUnsupported},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := StrictDecodeCatalogProvenance([]byte(test.data))
			if !errors.Is(err, test.want) {
				t.Fatalf("got %v want %v", err, test.want)
			}
		})
	}
}

func TestStrictDecodeCatalogProvenanceBindingFailureClasses(t *testing.T) {
	owner := mustOwner(t, "google-gemini", "acct-1", "personal", "personal")
	snapshot := mustSnapshot(t, owner, "gemini-1.5-flash")
	valid, err := app.NewCatalogProvenance(
		app.CatalogProvenanceDocumentValid,
		[]app.CatalogProvenanceBinding{
			mustProvenanceBinding(t, snapshot, mustSemanticRevision(t)),
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := CanonicalEncodeCatalogProvenance(valid)
	if err != nil {
		t.Fatal(err)
	}

	malformed := []struct {
		name string
		data []byte
	}{
		{name: "invalid revision", data: bytes.Replace(encoded, []byte("model-catalog-v1"), []byte("/invalid"), 1)},
		{name: "invalid digest", data: bytes.Replace(encoded, []byte("sha256:"), []byte("sha257:"), 1)},
		{name: "zero generation", data: bytes.Replace(encoded, []byte(`"credential_generation": 1`), []byte(`"credential_generation": 0`), 1)},
		{name: "invalid timestamp", data: bytes.Replace(encoded, []byte("2026-07-25T18:00:00Z"), []byte("not-a-timestamp"), 1)},
		{name: "case variant binding field", data: bytes.Replace(encoded, []byte(`"provider_id"`), []byte(`"Provider_ID"`), 1)},
		{name: "missing binding field", data: bytes.Replace(encoded, []byte("\"semantic_revision\": \"model-catalog-v1\",\n"), nil, 1)},
		{name: "raw invalid utf8 byte in string", data: bytes.Replace(encoded, []byte(`"model-catalog-v1"`), []byte("\"bad\xffrev\""), 1)},
	}
	for _, test := range malformed {
		t.Run(test.name, func(t *testing.T) {
			if _, err := StrictDecodeCatalogProvenance(test.data); !errors.Is(err, ErrCatalogProvenanceCorrupt) {
				t.Fatalf("got %v", err)
			}
		})
	}

	otherSnapshot := mustSnapshot(t, owner, "gemini-1.5-pro")
	decoded, err := StrictDecodeCatalogProvenance(encoded)
	if err != nil {
		t.Fatal(err)
	}
	binding, found := decoded.Binding(owner)
	if !found {
		t.Fatal("strict-valid binding missing")
	}
	if provenanceBindingMatchesSnapshot(binding, otherSnapshot) {
		t.Fatal("strict-valid but mismatched owner binding was accepted for another snapshot")
	}
}

func TestCatalogProvenanceCodecBounds(t *testing.T) {
	t.Run("document bytes", func(t *testing.T) {
		_, err := StrictDecodeCatalogProvenance(make([]byte, MaxCatalogProvenanceDocumentBytes+1))
		if !errors.Is(err, ErrCatalogProvenanceTooLarge) {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("bindings", func(t *testing.T) {
		bindings := make([]app.CatalogProvenanceBinding, 0, MaxCatalogProvenanceBindings+1)
		for index := 0; index <= MaxCatalogProvenanceBindings; index++ {
			owner := mustOwner(t, "google-gemini", fmt.Sprintf("acct-%03d", index), "personal", "personal")
			bindings = append(bindings, mustProvenanceBinding(
				t,
				mustSnapshot(t, owner, "gemini-1.5-flash"),
				mustSemanticRevision(t),
			))
		}
		provenance, err := app.NewCatalogProvenance(app.CatalogProvenanceDocumentValid, bindings)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := CanonicalEncodeCatalogProvenance(provenance); !errors.Is(err, ErrCatalogProvenanceTooLarge) {
			t.Fatalf("got %v", err)
		}

		// Decode 257 bindings where bindings[0] omits semantic_revision: TooLarge must precede missing-field Corrupt.
		var rawBindings strings.Builder
		rawBindings.WriteString(`{"schema_version":1,"bindings":[`)
		for index := 0; index <= MaxCatalogProvenanceBindings; index++ {
			if index > 0 {
				rawBindings.WriteByte(',')
			}
			if index == 0 {
				fmt.Fprintf(
					&rawBindings,
					`{"provider_id":"google-gemini","account_id":"acct-%03d","account_kind":"personal","scope_key":"personal","credential_generation":1,"fetched_at":"2026-07-25T18:00:00Z","snapshot_digest":"sha256:%s"}`,
					index,
					strings.Repeat("0", 64),
				)
			} else {
				fmt.Fprintf(
					&rawBindings,
					`{"provider_id":"google-gemini","account_id":"acct-%03d","account_kind":"personal","scope_key":"personal","semantic_revision":"model-catalog-v1","credential_generation":1,"fetched_at":"2026-07-25T18:00:00Z","snapshot_digest":"sha256:%s"}`,
					index,
					strings.Repeat("0", 64),
				)
			}
		}
		rawBindings.WriteString(`]}`)
		if _, err := StrictDecodeCatalogProvenance([]byte(rawBindings.String())); !errors.Is(err, ErrCatalogProvenanceTooLarge) {
			t.Fatalf("257 bindings with missing field got %v, want ErrCatalogProvenanceTooLarge", err)
		}
	})

	t.Run("nesting", func(t *testing.T) {
		data := strings.Repeat("[", MaxProvenanceDocumentNestingDepth+1) + "0" +
			strings.Repeat("]", MaxProvenanceDocumentNestingDepth+1)
		if _, err := StrictDecodeCatalogProvenance([]byte(data)); !errors.Is(err, ErrCatalogProvenanceTooLarge) {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("tokens", func(t *testing.T) {
		var builder strings.Builder
		builder.WriteByte('[')
		for index := 0; index < MaxProvenanceDocumentTokenCount; index++ {
			if index > 0 {
				builder.WriteByte(',')
			}
			builder.WriteByte('0')
		}
		builder.WriteByte(']')
		if _, err := StrictDecodeCatalogProvenance([]byte(builder.String())); !errors.Is(err, ErrCatalogProvenanceTooLarge) {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("object keys", func(t *testing.T) {
		var builder strings.Builder
		builder.WriteByte('{')
		for index := 0; index <= MaxProvenanceDocumentObjectKeyCount; index++ {
			if index > 0 {
				builder.WriteByte(',')
			}
			fmt.Fprintf(&builder, "%q:0", fmt.Sprintf("k%d", index))
		}
		builder.WriteByte('}')
		if _, err := StrictDecodeCatalogProvenance([]byte(builder.String())); !errors.Is(err, ErrCatalogProvenanceTooLarge) {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("string token", func(t *testing.T) {
		data := `{"schema_version":1,"bindings":[],"extra":"` +
			strings.Repeat("x", MaxProvenanceStringTokenLength+1) + `"}`
		if _, err := StrictDecodeCatalogProvenance([]byte(data)); !errors.Is(err, ErrCatalogProvenanceTooLarge) {
			t.Fatalf("got %v", err)
		}
	})
}

func FuzzStrictDecodeCatalogProvenance(f *testing.F) {
	f.Add([]byte(`{"schema_version":1,"bindings":[]}`))
	f.Add([]byte(`{"schema_version":2,"bindings":[]}`))
	f.Add([]byte(`{"schema_version":1,"bindings":null}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		provenance, err := StrictDecodeCatalogProvenance(data)
		if err != nil {
			return
		}
		encoded, err := CanonicalEncodeCatalogProvenance(provenance)
		if err != nil {
			t.Fatalf("accepted provenance did not re-encode: %v", err)
		}
		decoded, err := StrictDecodeCatalogProvenance(encoded)
		if err != nil || !provenanceEqual(provenance, decoded) {
			t.Fatalf("accepted provenance was not canonically stable: %v", err)
		}
	})
}
