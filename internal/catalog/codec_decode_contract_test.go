package catalog

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"strings"
	"testing"
)

const catalogDecodeDocument = `{"schema_version":1,"revision":7,"snapshots":[{"provider_id":"test-provider","account_id":"account-a","account_kind":"personal","scope_key":"scope-a","credential_generation":3,"fetched_at":"2026-07-25T18:00:00Z","freshness":"fresh","variants":[{"host_model_id":"model-a","provider_model_id":"model-a","execution_model_id":"model-a","family_id":"family-a","display_name":null,"capabilities":["text"],"context_token_limit":null,"output_token_limit":null}]}]}`

func catalogDecodeObjects(t *testing.T) (map[string]any, map[string]any, map[string]any) {
	t.Helper()
	var document map[string]any
	if err := json.Unmarshal([]byte(catalogDecodeDocument), &document); err != nil {
		t.Fatal(err)
	}
	snapshot := document["snapshots"].([]any)[0].(map[string]any)
	variant := snapshot["variants"].([]any)[0].(map[string]any)
	return document, snapshot, variant
}

func catalogDecodeBytes(t *testing.T, value any) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func assertCatalogDecodeClass(t *testing.T, data []byte, want error) {
	t.Helper()
	before := bytes.Clone(data)
	cat, revision, err := StrictDecodeCatalog(data)
	if err != want {
		t.Fatalf("decode error = %v, want %v", err, want)
	}
	if want != nil && (cat != nil || revision != 0) {
		t.Fatal("failed decode returned a partial catalog or revision")
	}
	if want == nil && (cat == nil || revision == 0) {
		t.Fatal("successful decode did not return a catalog and persisted revision")
	}
	if !bytes.Equal(data, before) {
		t.Fatal("decode mutated its input")
	}
}

func TestStrictDecodeCatalogFieldPresenceNullAndTypes(t *testing.T) {
	for _, scope := range []struct {
		name   string
		fields []string
	}{
		{"document", []string{"schema_version", "revision", "snapshots"}},
		{"snapshot", []string{"provider_id", "account_id", "account_kind", "scope_key", "credential_generation", "fetched_at", "freshness", "variants"}},
		{"variant", []string{"host_model_id", "provider_model_id", "execution_model_id", "family_id", "display_name", "capabilities", "context_token_limit", "output_token_limit"}},
	} {
		for _, field := range scope.fields {
			for _, mutation := range []string{"missing", "null", "wrong type"} {
				t.Run(scope.name+"/"+field+"/"+mutation, func(t *testing.T) {
					document, snapshot, variant := catalogDecodeObjects(t)
					object := map[string]map[string]any{"document": document, "snapshot": snapshot, "variant": variant}[scope.name]
					switch mutation {
					case "missing":
						delete(object, field)
					case "null":
						object[field] = nil
					default:
						object[field] = map[string]any{}
					}
					want := ErrCatalogCorrupt
					nullable := field == "display_name" || field == "context_token_limit" || field == "output_token_limit"
					if nullable && mutation == "null" {
						want = nil
					}
					assertCatalogDecodeClass(t, catalogDecodeBytes(t, document), want)
				})
			}
		}
	}
}

func TestStrictDecodeCatalogScalarAndCollectionFailures(t *testing.T) {
	for _, test := range []struct {
		name  string
		scope string
		field string
		value any
	}{
		{"schema zero", "document", "schema_version", 0},
		{"schema future", "document", "schema_version", 2},
		{"schema fractional", "document", "schema_version", 1.5},
		{"revision zero", "document", "revision", 0},
		{"revision negative", "document", "revision", -1},
		{"revision overflow", "document", "revision", json.Number("18446744073709551616")},
		{"null snapshot", "document", "snapshots", []any{nil}},
		{"invalid provider", "snapshot", "provider_id", "INVALID"},
		{"invalid account", "snapshot", "account_id", " account"},
		{"invalid kind", "snapshot", "account_kind", "INVALID"},
		{"invalid scope", "snapshot", "scope_key", " scope"},
		{"generation zero", "snapshot", "credential_generation", 0},
		{"generation overflow", "snapshot", "credential_generation", json.Number("18446744073709551616")},
		{"noncanonical timestamp", "snapshot", "fetched_at", "2026-07-25T18:00:00+00:00"},
		{"invalid freshness", "snapshot", "freshness", "unknown"},
		{"null variant", "snapshot", "variants", []any{nil}},
		{"invalid host", "variant", "host_model_id", " model"},
		{"invalid provider model", "variant", "provider_model_id", " model"},
		{"invalid execution model", "variant", "execution_model_id", " model"},
		{"invalid family", "variant", "family_id", " family"},
		{"empty display", "variant", "display_name", ""},
		{"zero context limit", "variant", "context_token_limit", 0},
		{"zero output limit", "variant", "output_token_limit", 0},
		{"empty capabilities", "variant", "capabilities", []string{}},
		{"unknown capability", "variant", "capabilities", []string{"other", "text"}},
		{"duplicate capability", "variant", "capabilities", []string{"text", "text"}},
		{"unordered capabilities", "variant", "capabilities", []string{"thinking", "text"}},
		{"missing text", "variant", "capabilities", []string{"thinking"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			document, snapshot, variant := catalogDecodeObjects(t)
			object := map[string]map[string]any{"document": document, "snapshot": snapshot, "variant": variant}[test.scope]
			object[test.field] = test.value
			assertCatalogDecodeClass(t, catalogDecodeBytes(t, document), ErrCatalogCorrupt)
		})
	}
	for _, test := range []struct {
		name string
		from string
		to   string
	}{
		{"snapshot unknown field", `"scope_key":"scope-a"`, `"extra":0,"scope_key":"scope-a"`},
		{"variant unknown field", `"family_id":"family-a"`, `"extra":0,"family_id":"family-a"`},
		{"snapshot duplicate field", `"scope_key":"scope-a"`, `"scope_key":"scope-a","scope_key":"scope-a"`},
		{"variant duplicate field", `"family_id":"family-a"`, `"family_id":"family-a","family_id":"family-a"`},
		{"schema decimal", `"schema_version":1`, `"schema_version":1.0`},
		{"revision exponent", `"revision":7`, `"revision":7e0`},
	} {
		t.Run(test.name, func(t *testing.T) {
			assertCatalogDecodeClass(t, []byte(strings.Replace(catalogDecodeDocument, test.from, test.to, 1)), ErrCatalogCorrupt)
		})
	}
}

func TestStrictDecodeCatalogOrderingAndOfferingCoherence(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(map[string]any, map[string]any, map[string]any)
	}{
		{"duplicate owner", func(doc, snap, _ map[string]any) { doc["snapshots"] = []any{snap, snap} }},
		{"unordered owners", func(doc, snap, _ map[string]any) {
			other := cloneCatalogDecodeObject(snap)
			other["account_id"] = "account-0"
			doc["snapshots"] = []any{snap, other}
		}},
		{"duplicate variant", func(_, snap, variant map[string]any) { snap["variants"] = []any{variant, variant} }},
		{"unordered variants", func(_, snap, variant map[string]any) {
			other := cloneCatalogDecodeObject(variant)
			other["host_model_id"] = "model-0"
			snap["variants"] = []any{variant, other}
		}},
		{"same host different offering", func(_, snap, variant map[string]any) {
			other := cloneCatalogDecodeObject(variant)
			other["provider_model_id"] = "model-b"
			snap["variants"] = []any{variant, other}
		}},
		{"same offering different host", func(_, snap, variant map[string]any) {
			other := cloneCatalogDecodeObject(variant)
			other["host_model_id"] = "model-b"
			other["execution_model_id"] = "model-b"
			snap["variants"] = []any{variant, other}
		}},
		{"duplicate offering identity", func(_, snap, variant map[string]any) {
			other := cloneCatalogDecodeObject(variant)
			other["host_model_id"] = "model-b"
			snap["variants"] = []any{variant, other}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			document, snapshot, variant := catalogDecodeObjects(t)
			test.mutate(document, snapshot, variant)
			assertCatalogDecodeClass(t, catalogDecodeBytes(t, document), ErrCatalogCorrupt)
		})
	}
}

func cloneCatalogDecodeObject(object map[string]any) map[string]any {
	clone := make(map[string]any, len(object))
	for key, value := range object {
		clone[key] = value
	}
	return clone
}

func TestStrictDecodeCatalogCollectionBoundsAndErrorPriority(t *testing.T) {
	for _, test := range []struct {
		name     string
		owners   int
		variants int
		want     error
	}{
		{"owners at limit", MaxOwnerSnapshots, 0, nil},
		{"owners above limit", MaxOwnerSnapshots + 1, 0, ErrCatalogTooLarge},
		{"variants at owner limit", 1, MaxVariantsPerSnapshot, nil},
		{"variants above owner limit", 1, MaxVariantsPerSnapshot + 1, ErrCatalogTooLarge},
		{"variants at document limit", 4, MaxVariantsPerSnapshot, nil},
		{"variants above document limit", 5, MaxVariantsPerSnapshot, ErrCatalogTooLarge},
	} {
		t.Run(test.name, func(t *testing.T) {
			document, snapshot, variant := catalogDecodeObjects(t)
			variants := make([]any, test.variants)
			for index := range variants {
				value := cloneCatalogDecodeObject(variant)
				value["host_model_id"] = fmt.Sprintf("model-%04d", index)
				value["provider_model_id"] = value["host_model_id"]
				value["execution_model_id"] = value["host_model_id"]
				variants[index] = value
			}
			snapshot["variants"] = variants
			owners := make([]any, test.owners)
			for index := range owners {
				value := cloneCatalogDecodeObject(snapshot)
				value["account_id"] = fmt.Sprintf("account-%04d", index)
				owners[index] = value
			}
			document["snapshots"] = owners
			assertCatalogDecodeClass(t, catalogDecodeBytes(t, document), test.want)
			if test.want == ErrCatalogTooLarge {
				owners[0].(map[string]any)["provider_id"] = "INVALID"
				want := ErrCatalogCorrupt
				if test.owners > MaxOwnerSnapshots {
					want = ErrCatalogTooLarge
				}
				assertCatalogDecodeClass(t, catalogDecodeBytes(t, document), want)

				delete(owners[0].(map[string]any), "provider_id")
				assertCatalogDecodeClass(t, catalogDecodeBytes(t, document), want)
			}
		})
	}
}

func TestStrictDecodeCatalogScannerBoundsAndEnvelope(t *testing.T) {
	var keyDocument strings.Builder
	keyDocument.WriteByte('{')
	for index := 0; index <= MaxDocumentObjectKeyCount; index++ {
		if index != 0 {
			keyDocument.WriteByte(',')
		}
		fmt.Fprintf(&keyDocument, "%q:0", fmt.Sprintf("key-%d", index))
	}
	keyDocument.WriteByte('}')
	for _, test := range []struct {
		name string
		data []byte
		want error
	}{
		{"empty", nil, ErrCatalogCorrupt},
		{"null", []byte("null"), ErrCatalogCorrupt},
		{"array", []byte("[]"), ErrCatalogCorrupt},
		{"scalar", []byte("true"), ErrCatalogCorrupt},
		{"truncated", []byte(catalogDecodeDocument[:len(catalogDecodeDocument)-1]), ErrCatalogCorrupt},
		{"trailing document", []byte(catalogDecodeDocument + "{}"), ErrCatalogCorrupt},
		{"raw invalid utf8 byte in string", []byte(strings.Replace(catalogDecodeDocument, `"display_name":null`, `"display_name":"bad`+"\xff"+`"`, 1)), ErrCatalogCorrupt},
		{"oversize before syntax", make([]byte, MaxCatalogDocumentBytes+1), ErrCatalogTooLarge},
		{"exact byte limit", []byte(catalogDecodeDocument + strings.Repeat(" ", int(MaxCatalogDocumentBytes)-len(catalogDecodeDocument))), nil},
		{"depth overflow", []byte(strings.Repeat("[", MaxDocumentNestingDepth+1) + "0" + strings.Repeat("]", MaxDocumentNestingDepth+1)), ErrCatalogCorrupt},
		{"token overflow", []byte("[" + strings.Repeat("0,", MaxDocumentTokenCount) + "0]"), ErrCatalogCorrupt},
		{"object key overflow", []byte(keyDocument.String()), ErrCatalogCorrupt},
		{"key length overflow", []byte(`{"` + strings.Repeat("a", MaxObjectKeyLength+1) + `":0}`), ErrCatalogCorrupt},
		{"string length overflow", []byte(`"` + strings.Repeat("a", MaxStringTokenLength+1) + `"`), ErrCatalogCorrupt},
	} {
		t.Run(test.name, func(t *testing.T) { assertCatalogDecodeClass(t, test.data, test.want) })
	}
}

func TestStrictDecodeCatalogPreservesAcceptedRepresentationAndUint64(t *testing.T) {
	document, snapshot, variant := catalogDecodeObjects(t)
	document["revision"] = uint64(math.MaxUint64)
	snapshot["credential_generation"] = uint64(math.MaxUint64)
	snapshot["freshness"] = "stale"
	variant["display_name"] = "Model A"
	variant["context_token_limit"] = uint64(math.MaxUint64)
	variant["output_token_limit"] = uint64(math.MaxUint64)
	data := catalogDecodeBytes(t, document)
	before := bytes.Clone(data)
	cat, revision, err := StrictDecodeCatalog(data)
	if err != nil || revision != math.MaxUint64 || cat == nil {
		t.Fatalf("decode max uint64 catalog: revision=%d error=%v", revision, err)
	}
	snapshots := cat.Snapshots()
	if len(snapshots) != 1 || snapshots[0].CredentialGeneration().Uint64() != math.MaxUint64 {
		t.Fatal("snapshot generation did not retain uint64 precision")
	}
	canonical, err := CanonicalEncodeCatalog(cat, revision)
	if err != nil {
		t.Fatal(err)
	}
	expectedCompact := strings.NewReplacer(
		`"revision":7`, `"revision":18446744073709551615`,
		`"credential_generation":3`, `"credential_generation":18446744073709551615`,
		`"freshness":"fresh"`, `"freshness":"stale"`,
		`"display_name":null`, `"display_name":"Model A"`,
		`"context_token_limit":null`, `"context_token_limit":18446744073709551615`,
		`"output_token_limit":null`, `"output_token_limit":18446744073709551615`,
	).Replace(catalogDecodeDocument)
	var expected bytes.Buffer
	if err := json.Indent(&expected, []byte(expectedCompact), "", "  "); err != nil {
		t.Fatal(err)
	}
	expected.WriteByte('\n')
	if !bytes.Equal(canonical, expected.Bytes()) {
		t.Fatal("canonical encoding changed facts or canonical bytes")
	}
	again, againRevision, err := StrictDecodeCatalog(canonical)
	if err != nil || againRevision != revision || !reflect.DeepEqual(again.Snapshots(), cat.Snapshots()) || !bytes.Equal(before, data) {
		t.Fatal("decode did not preserve the catalog and input bytes")
	}
	reencoded, err := CanonicalEncodeCatalog(again, againRevision)
	if err != nil || !bytes.Equal(reencoded, canonical) {
		t.Fatal("canonical round trip changed bytes")
	}
	for _, suffix := range []string{"", " \n\t"} {
		t.Run("accepted suffix "+suffix, func(t *testing.T) {
			assertCatalogDecodeClass(t, []byte(catalogDecodeDocument+suffix), nil)
		})
	}
	for _, suffix := range []string{"]", "}"} {
		t.Run("rejected trailing delimiter "+suffix, func(t *testing.T) {
			assertCatalogDecodeClass(t, []byte(catalogDecodeDocument+suffix), ErrCatalogCorrupt)
		})
	}
	t.Run("case sensitive field names", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			from string
			to   string
		}{
			{"document revision", `"revision":7`, `"Revision":7`},
			{"snapshot provider_id", `"provider_id":"test-provider"`, `"Provider_ID":"test-provider"`},
			{"variant display_name", `"display_name":null`, `"Display_Name":null`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				data := strings.Replace(catalogDecodeDocument, tc.from, tc.to, 1)
				assertCatalogDecodeClass(t, []byte(data), ErrCatalogCorrupt)
			})
		}
	})
}
