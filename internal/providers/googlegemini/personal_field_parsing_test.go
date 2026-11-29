package googlegemini

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
)

func TestPersonalAgentSelectorObjectsPreserveGrammarAndPartialDiagnostics(t *testing.T) {
	for _, kind := range []string{"sort", "group"} {
		key, child := "groups", `[{"modelIds":["gemini-z","gemini-a"]}]`
		if kind == "group" {
			key, child = "modelIds", `["gemini-z","gemini-a"]`
		}
		required := fmt.Sprintf("%q:%s", key, child)
		fields := make([]string, maxPersonalModelFields-1)
		for i := range fields {
			fields[i] = fmt.Sprintf(`"extra%d":null`, i)
		}
		for _, test := range []struct {
			name, object string
			ok           bool
			ids          int
		}{
			{"unknown nested value before required", `{"extra":{"nested":[null,true,2]},` + required + `}`, true, 2},
			{"unknown after required", `{` + required + `,"extra":[false,{}]}`, true, 2},
			{"display name after required", `{` + required + `,"displayName":"Agents"}`, true, 2},
			{"display name empty", `{"displayName":"",` + required + `}`, true, 2},
			{"exact field limit", `{` + required + `,` + strings.Join(fields, ",") + `}`, true, 2},
			{"over field limit after ids", `{` + required + `,` + strings.Join(fields, ",") + `,"overflow":0}`, false, 2},
			{"empty object", `{}`, false, 0},
			{"missing required", `{"extra":[]}`, false, 0},
			{"duplicate display name", `{"displayName":"A","display\u004eame":"B",` + required + `}`, false, 0},
			{"duplicate unknown after ids", `{` + required + `,"extra":1,"extra":2}`, false, 2},
			{"wrong display type after ids", `{` + required + `,"displayName":null}`, false, 2},
			{"missing colon", `{"extra" 1,` + required + `}`, false, 0},
			{"missing separator after ids", `{` + required + ` "displayName":"A"}`, false, 2},
			{"trailing comma after ids", `{` + required + `,}`, false, 2},
			{"invalid key after ids", `{` + required + `,false:1}`, false, 2},
			{"truncated unknown after ids", `{` + required + `,"extra":[`, false, 2},
			{"non string key", `{1:[]}`, false, 0},
		} {
			t.Run(kind+"/"+test.name, func(t *testing.T) {
				parser := newBoundedJSONParser([]byte(test.object), maxPersonalDiscoveryJSONTokens, maxModelDiscoveryResponseBytes)
				selector := personalAgentModelSelector{ids: []string{}, seen: map[string]struct{}{}}
				var ok bool
				if kind == "sort" {
					ok = parsePersonalAgentModelSort(&parser, &selector)
				} else {
					ok = parsePersonalAgentModelGroup(&parser, &selector)
				}
				if ok != test.ok || len(selector.ids) != test.ids || selector.invalid {
					t.Fatalf("parse result=%t selector=%#v", ok, selector)
				}
				if test.ids == 2 && !reflect.DeepEqual(selector.ids, []string{"gemini-z", "gemini-a"}) {
					t.Fatal("selector wire order changed")
				}
				object := test.object
				if kind == "group" {
					object = `{"groups":[` + object + `]}`
				}
				input := `{"models":{"gemini-a":{},"gemini-z":{}},"agentModelSorts":[` + object + `]}`
				variants, diagnostics, err := decodePersonalModelsWithDiagnostics([]byte(input))
				want := PersonalDiscoveryDiagnostics{responseBytes: len(input), entriesSeen: 2, selectorIDsCount: test.ids, failureReason: PersonalDiscoveryFailureNone}
				if !test.ok {
					want.failureReason = PersonalDiscoveryFailureAgentModelSortsStructureInvalid
				}
				if (err == nil) != test.ok || diagnostics != want || !diagnostics.Valid() || (variants.Len() == 2) != test.ok {
					t.Fatalf("whole response: rows=%d diagnostics=%#v want=%#v err=%v", variants.Len(), diagnostics, want, err)
				}
			})
		}
	}
}

func TestPersonalAgentSelectorObjectBudgetsAndSemanticFailures(t *testing.T) {
	for _, parse := range []struct {
		name  string
		fn    func(*boundedJSONParser, *personalAgentModelSelector) bool
		input string
	}{
		{"sort", parsePersonalAgentModelSort, `{"groups":[]}`},
		{"group", parsePersonalAgentModelGroup, `{"modelIds":[]}`},
	} {
		t.Run(parse.name, func(t *testing.T) {
			for _, limit := range []int{0, 1, 2} {
				parser := newBoundedJSONParser([]byte(parse.input), limit, maxModelDiscoveryResponseBytes)
				selector := personalAgentModelSelector{seen: map[string]struct{}{}}
				if parse.fn(&parser, &selector) || selector.invalid || len(selector.ids) != 0 || parser.tokens != limit+1 {
					t.Fatalf("token limit=%d parser=%#v selector=%#v", limit, parser, selector)
				}
			}
			parser := newBoundedJSONParser([]byte(parse.input), maxPersonalDiscoveryJSONTokens, 0)
			if parse.fn(&parser, nil) || parser.tokens != 0 {
				t.Fatal("nil selector consumed tokens")
			}
			selector := personalAgentModelSelector{seen: map[string]struct{}{}}
			if parse.fn(&parser, &selector) || selector.invalid {
				t.Fatal("string byte budget ignored")
			}
		})
	}
	for _, ids := range []string{`["gemini-a","gemini-a"]`, `["gemini-a","invalid key"]`, `["gemini-a",""]`} {
		input := `{"models":{"gemini-a":{}},"agentModelSorts":[{"groups":[{"modelIds":` + ids + `}]}]}`
		_, diagnostics, err := decodePersonalModelsWithDiagnostics([]byte(input))
		want := PersonalDiscoveryDiagnostics{responseBytes: len(input), entriesSeen: 1, selectorIDsCount: 1, failureReason: PersonalDiscoveryFailureAgentModelSelectorInvalid}
		if err == nil || diagnostics != want {
			t.Fatalf("semantic failure diagnostics=%#v want=%#v", diagnostics, want)
		}
	}
}

func TestPersonalQuotaStringFieldsPreserveSemanticAndStructuralFailures(t *testing.T) {
	for _, field := range []struct {
		name  string
		parse func(*quotaJSONParser) (string, bool, error)
		limit int
	}{
		{"bucketId", func(p *quotaJSONParser) (string, bool, error) {
			v, ok, err := parseQuotaBucketID(p)
			return v.String(), ok, err
		}, 256},
		{"window", func(p *quotaJSONParser) (string, bool, error) {
			v, ok, err := parseQuotaWindow(p)
			return v.String(), ok, err
		}, 64},
		{"displayName", func(p *quotaJSONParser) (string, bool, error) {
			v, ok, err := parseQuotaLabel(p)
			return v.String(), ok, err
		}, 256},
	} {
		for _, test := range []struct {
			name, input, want string
			ok, unavailable   bool
		}{
			{"valid", `"SENTINEL"`, "SENTINEL", true, false},
			{"empty", `""`, "", false, false},
			{"absent", ``, "", false, true},
			{"null", `null`, "", false, false},
			{"number", `12`, "", false, false},
			{"object", `{"nested":[null,true]}`, "", false, false},
			{"truncated object", `{"nested":`, "", false, true},
			{"unterminated string", `"sentinel`, "", false, true},
			{"invalid escape", `"\q"`, "", false, true},
			{"raw control", "\"a\nb\"", "", false, true},
			{"escaped control", `"a\nb"`, "", false, false},
			{"escaped null", `"a\u0000b"`, "", false, false},
			{"internal space", `"two words"`, "two words", field.name == "displayName", false},
			{"leading space", `" value"`, "", false, false},
			{"exact bound", `"` + strings.Repeat("v", field.limit) + `"`, strings.Repeat("v", field.limit), true, false},
			{"over bound", `"` + strings.Repeat("v", field.limit+1) + `"`, "", false, false},
		} {
			t.Run(field.name+"/"+test.name, func(t *testing.T) {
				parser := newQuotaJSONParser([]byte(test.input))
				got, ok, err := field.parse(&parser)
				want := test.want
				if !test.ok {
					want = ""
				}
				if got != want || ok != test.ok || errors.Is(err, app.ErrQuotaUnavailable) != test.unavailable || (err != nil) != test.unavailable {
					t.Fatalf("value=%q ok=%t err=%v", got, ok, err)
				}
			})
		}
		for _, input := range []string{`"valid"`, `null`} {
			parser := newQuotaJSONParser([]byte(input))
			parser.tokens = maxPersonalQuotaJSONTokens
			value, ok, err := field.parse(&parser)
			if value != "" || ok || (input == `"valid"`) != errors.Is(err, app.ErrQuotaUnavailable) {
				t.Fatalf("exhausted token budget result changed for %s: value=%q ok=%t err=%v", field.name, value, ok, err)
			}
		}
	}
}

func TestPersonalQuotaFieldFailuresKeepSiblingAndDiagnosticCounts(t *testing.T) {
	for _, field := range []string{"bucketId", "window", "displayName"} {
		for _, value := range []string{`null`, `""`, `"bad\nvalue"`, `"` + strings.Repeat("v", 257) + `"`} {
			bucket := map[string]json.RawMessage{"bucketId": json.RawMessage(`"invalid-sibling"`), "remainingFraction": json.RawMessage(`0.5`)}
			bucket[field] = json.RawMessage(value)
			raw, err := json.Marshal(bucket)
			if err != nil {
				t.Fatal(err)
			}
			input := `{"groups":[{"buckets":[{"bucketId":"valid","remainingFraction":0.5},` + string(raw) + `]}]}`
			rows, diagnostics, err := decodePersonalQuotaWithDiagnostics([]byte(input))
			want := PersonalQuotaDiagnostics{responseBytes: len(input), groupsSeen: 1, bucketsSeen: 2, invalidBucketCount: 1}
			if err != nil || len(rows) != 1 || rows[0].BucketID.String() != "valid" || diagnostics != want || !diagnostics.Valid() {
				t.Fatalf("%s: rows=%#v diagnostics=%#v want=%#v err=%v", field, rows, diagnostics, want, err)
			}
		}
	}
}
