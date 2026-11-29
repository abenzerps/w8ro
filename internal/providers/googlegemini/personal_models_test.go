package googlegemini

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/core/models"
)

func withPersonalAgentSelector(t testing.TB, input []byte, modelIDs ...string) []byte {
	t.Helper()
	if modelIDs == nil {
		modelIDs = []string{}
	}
	trimmed := bytes.TrimSpace(input)
	if len(trimmed) < 2 || trimmed[0] != '{' || trimmed[len(trimmed)-1] != '}' {
		t.Fatalf("Personal selector fixture requires a complete object: %q", input)
	}
	encodedIDs, err := json.Marshal(modelIDs)
	if err != nil {
		t.Fatal(err)
	}
	result := make([]byte, 0, len(trimmed)+len(encodedIDs)+96)
	result = append(result, trimmed[:len(trimmed)-1]...)
	if len(trimmed) > 2 {
		result = append(result, ',')
	}
	result = append(result, `"agentModelSorts":[{"displayName":"Agents","groups":[{"displayName":"Models","modelIds":`...)
	result = append(result, encodedIDs...)
	result = append(result, `}]}]}`...)
	return result
}

func onlyPersonalModelID(t testing.TB, input string) string {
	t.Helper()
	var decoded struct {
		Models map[string]json.RawMessage `json:"models"`
	}
	if err := json.Unmarshal([]byte(input), &decoded); err != nil || len(decoded.Models) != 1 {
		t.Fatalf("single-model fixture invalid: models=%d err=%v", len(decoded.Models), err)
	}
	for modelID := range decoded.Models {
		return modelID
	}
	t.Fatal("single-model fixture missing model ID")
	return ""
}

func TestDecodePersonalModelsCanonicalFactsAndOrder(t *testing.T) {
	first := []byte(`{"models":{` +
		`"gpt-Z":{"supportsThinking":true,"maxOutputTokens":7,"apiProvider":"API_PROVIDER_OPENAI"},` +
		`"Gemini-A":{"displayName":"Gemini A","maxTokens":18446744073709551615,"thinkingBudget":0,"supportsImages":true,"modelProvider":"MODEL_PROVIDER_GOOGLE"}` +
		`}}`)
	second := []byte(`{"models":{` +
		`"Gemini-A":{"modelProvider":"MODEL_PROVIDER_GOOGLE","supportsImages":true,"thinkingBudget":0,"maxTokens":18446744073709551615,"displayName":"Gemini A"},` +
		`"gpt-Z":{"apiProvider":"API_PROVIDER_OPENAI","maxOutputTokens":7,"supportsThinking":true}` +
		`}}`)
	first = withPersonalAgentSelector(t, first, "gpt-Z", "Gemini-A")
	second = withPersonalAgentSelector(t, second, "Gemini-A", "gpt-Z")
	left, err := decodePersonalModels(first)
	if err != nil {
		t.Fatal(err)
	}
	right, err := decodePersonalModels(second)
	if err != nil || !left.Equal(right) || left.Len() != 2 {
		t.Fatalf("input order changed canonical Personal facts: %v", err)
	}
	values := left.Values()
	gemini := values[0]
	if gemini.HostModelID().String() != "Gemini-A" || gemini.ProviderModelID().String() != "Gemini-A" ||
		gemini.UpstreamExecutionModelID().String() != "Gemini-A" || gemini.FamilyID().String() != "gemini" ||
		gemini.Freshness() != models.FreshnessFresh {
		t.Fatal("Personal Gemini identity facts changed")
	}
	if display, present := gemini.DisplayName().Value(); !present || display != "Gemini A" {
		t.Fatal("Personal display fact changed")
	}
	if contextLimit, present := gemini.ContextTokenLimit().Value(); !present || contextLimit != ^uint64(0) {
		t.Fatal("Personal context limit fact changed")
	}
	wantCapabilities := []models.Capability{models.CapabilityImageInput, models.CapabilityText, models.CapabilityThinking}
	if got := gemini.Capabilities(); len(got) != len(wantCapabilities) ||
		got[0] != wantCapabilities[0] || got[1] != wantCapabilities[1] || got[2] != wantCapabilities[2] {
		t.Fatalf("Personal Gemini capabilities = %v", got)
	}
	gpt := values[1]
	if gpt.ProviderModelID().String() != "gpt-Z" || gpt.UpstreamExecutionModelID().String() != "gpt-Z" ||
		gpt.FamilyID().String() != "other" {
		t.Fatal("Personal provider execution or family mapping changed")
	}
}

func TestPersonalGeminiDisplayHostProjectionGrammarAndFallback(t *testing.T) {
	for _, test := range []struct {
		name        string
		displayName string
		want        string
		recognized  bool
	}{
		{name: "future model", displayName: "Gemini 4.2 Ultra Flash (Adaptive Max)", want: "gemini-4.2-ultra-flash-adaptive-max", recognized: true},
		{name: "no qualifier", displayName: "Gemini 4 Flash", want: "gemini-4-flash", recognized: true},
		{name: "alphanumeric product", displayName: "Gemini 12.03 Flash2 Preview7", want: "gemini-12.03-flash2-preview7", recognized: true},
		{name: "missing display", displayName: "", recognized: false},
		{name: "wrong prefix case", displayName: "gemini 4 Flash", recognized: false},
		{name: "missing numeric version", displayName: "Gemini Pro (High)", recognized: false},
		{name: "trailing version dot", displayName: "Gemini 4. Flash", recognized: false},
		{name: "double space", displayName: "Gemini 4  Flash", recognized: false},
		{name: "punctuated product", displayName: "Gemini 4 Flash-Pro", recognized: false},
		{name: "empty qualifier", displayName: "Gemini 4 Flash ()", recognized: false},
		{name: "trailing qualifier data", displayName: "Gemini 4 Flash (High) Preview", recognized: false},
		{name: "unicode digit", displayName: "Gemini ４ Flash", recognized: false},
		{name: "over display bound", displayName: "Gemini 4 " + strings.Repeat("A", maxPersonalGeminiDisplayNameBytes), recognized: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, recognized := projectPersonalGeminiHostModelID(test.displayName)
			if got != test.want || recognized != test.recognized {
				t.Fatalf("projection = %q/%t, want %q/%t", got, recognized, test.want, test.recognized)
			}
		})
	}

	input := withPersonalAgentSelector(
		t,
		[]byte(`{"models":{`+
			`"gemini-future-agent":{"displayName":"Gemini 4.2 Ultra Flash (Adaptive Max)","modelProvider":"MODEL_PROVIDER_GOOGLE"},`+
			`"gemini-opaque-agent":{"displayName":"Gemini Experimental/Preview","modelProvider":"MODEL_PROVIDER_GOOGLE"},`+
			`"gemini-display-absent":{"modelProvider":"MODEL_PROVIDER_GOOGLE"},`+
			`"gemini-3.7-flash-high":{"displayName":"Gemini 3.7 Flash (High)","modelProvider":"MODEL_PROVIDER_GOOGLE"},`+
			`"claude-sonnet-4-6":{"displayName":"Gemini 4.2 Ultra Flash (Adaptive Max)"},`+
			`"claude-vertex-candidate":{"displayName":"Gemini 4.2 Ultra Flash (Adaptive Max)","apiProvider":"API_PROVIDER_ANTHROPIC_VERTEX"},`+
			`"gpt-oss-120b-medium":{"displayName":"Gemini 4.2 Ultra Flash (Adaptive Max)"}`+
			`}}`),
		"gemini-future-agent",
		"gemini-opaque-agent",
		"gemini-display-absent",
		"gemini-3.7-flash-high",
		"claude-sonnet-4-6",
		"claude-vertex-candidate",
		"gpt-oss-120b-medium",
	)
	result, diagnostics, err := decodePersonalModelsWithDiagnostics(input)
	if err != nil || result.Len() != 7 || !diagnostics.Valid() {
		t.Fatalf("projection characterization failed: result=%d diagnostics=%#v err=%v", result.Len(), diagnostics, err)
	}
	wantHostByProvider := map[string]string{
		"gemini-future-agent":     "gemini-4.2-ultra-flash-adaptive-max",
		"gemini-opaque-agent":     "gemini-opaque-agent",
		"gemini-display-absent":   "gemini-display-absent",
		"gemini-3.7-flash-high":   "gemini-3.7-flash-high",
		"claude-sonnet-4-6":       "claude-sonnet-4-6",
		"claude-vertex-candidate": "claude-vertex-candidate",
		"gpt-oss-120b-medium":     "gpt-oss-120b-medium",
	}
	for _, variant := range result.Values() {
		providerModelID := variant.ProviderModelID().String()
		if variant.HostModelID().String() != wantHostByProvider[providerModelID] ||
			variant.UpstreamExecutionModelID().String() != providerModelID {
			t.Fatalf(
				"projection identity for %q = host:%q upstream:%q",
				providerModelID,
				variant.HostModelID().String(),
				variant.UpstreamExecutionModelID().String(),
			)
		}
	}

	overHostBoundDisplay := "Gemini 4 " + strings.Repeat("A", 247)
	if len(overHostBoundDisplay) != maxPersonalGeminiDisplayNameBytes {
		t.Fatalf("over-Host-bound display fixture bytes = %d", len(overHostBoundDisplay))
	}
	overHostBoundInput := withPersonalAgentSelector(
		t,
		[]byte(fmt.Sprintf(
			`{"models":{"gemini-over-host-bound":{"displayName":%q,"modelProvider":"MODEL_PROVIDER_GOOGLE"}}}`,
			overHostBoundDisplay,
		)),
		"gemini-over-host-bound",
	)
	result, diagnostics, err = decodePersonalModelsWithDiagnostics(overHostBoundInput)
	if err == nil || result.Len() != 0 || !diagnostics.Valid() ||
		diagnostics.FailureReason() != PersonalDiscoveryFailureAgentModelSelectorInvalid ||
		diagnostics.EntriesSeen() != 1 || diagnostics.EntriesSkipped() != 1 ||
		diagnostics.InvalidIdentityCount() != 1 {
		t.Fatalf("over-Host-bound projection accepted: result=%d diagnostics=%#v err=%v", result.Len(), diagnostics, err)
	}
}

func TestDecodePersonalModelsProjectedHostCollisionFailsWholeResponse(t *testing.T) {
	input := withPersonalAgentSelector(
		t,
		[]byte(`{"models":{`+
			`"gemini-future-agent-a":{"displayName":"Gemini 4 Flash (High)","modelProvider":"MODEL_PROVIDER_GOOGLE"},`+
			`"gemini-future-agent-b":{"displayName":"Gemini 4 Flash (High)","modelProvider":"MODEL_PROVIDER_GOOGLE"}`+
			`}}`),
		"gemini-future-agent-a",
		"gemini-future-agent-b",
	)
	result, diagnostics, err := decodePersonalModelsWithDiagnostics(input)
	if err == nil || result.Len() != 0 || !diagnostics.Valid() ||
		diagnostics.FailureReason() != PersonalDiscoveryFailureModelsStructureInvalid ||
		diagnostics.EntriesSeen() != 2 || diagnostics.EntriesSkipped() != 0 ||
		diagnostics.SelectorIDsCount() != 2 || diagnostics.SelectorExcludedCount() != 0 {
		t.Fatalf("projected HostModelID collision accepted: result=%d diagnostics=%#v err=%v", result.Len(), diagnostics, err)
	}
}

func TestDecodePersonalModelsAuthoritativeEmptyAndStrictStructureFailure(t *testing.T) {
	empty, err := decodePersonalModels(withPersonalAgentSelector(t, []byte(`{"models":{}}`)))
	if err != nil || empty.Len() != 0 || empty.Validate() != nil {
		t.Fatalf("Personal authoritative empty rejected: %v", err)
	}
	invalid := []string{
		``, `{}`, `{"models":null}`, `{"models":[]}`, `{"models":{}} trailing`,
		`{"models":{},"models":{}}`,
		`{"models":{"gemini-a":{},"gemini-\u0061":{}}}`,
		`{"models":{"gemini-a":`,
	}
	for _, input := range invalid {
		result, diagnostics, decodeErr := decodePersonalModelsWithDiagnostics([]byte(input))
		if decodeErr == nil || result.Len() != 0 || decodeErr.Error() != "google_personal_models_invalid" ||
			errors.Unwrap(decodeErr) != nil || strings.Contains(decodeErr.Error(), "SENTINEL") ||
			diagnostics.FailureReason() == PersonalDiscoveryFailureNone ||
			!diagnostics.Valid() {
			t.Fatalf("unsafe or partial invalid Personal response for %q: %v", input, decodeErr)
		}
	}
}

func TestDecodePersonalModelsAgentSelectorOrderAndDynamicMembership(t *testing.T) {
	modelsFirst := withPersonalAgentSelector(
		t,
		[]byte(`{"models":{"gemini-existing":{},"gemini-future":{}}}`),
		"gemini-existing",
	)
	selectorFirst := []byte(
		`{"agentModelSorts":[{"displayName":"Agents","groups":[{"displayName":"Models","modelIds":["gemini-existing"]}]}],` +
			`"models":{"gemini-existing":{},"gemini-future":{}}}`,
	)
	left, leftDiagnostics, leftErr := decodePersonalModelsWithDiagnostics(modelsFirst)
	right, rightDiagnostics, rightErr := decodePersonalModelsWithDiagnostics(selectorFirst)
	if leftErr != nil || rightErr != nil || !left.Equal(right) || left.Len() != 1 ||
		leftDiagnostics.SelectorIDsCount() != 1 || rightDiagnostics.SelectorIDsCount() != 1 ||
		leftDiagnostics.SelectorExcludedCount() != 1 || rightDiagnostics.SelectorExcludedCount() != 1 {
		t.Fatalf(
			"selector order mismatch: left=%d/%#v/%v right=%d/%#v/%v",
			left.Len(), leftDiagnostics, leftErr, right.Len(), rightDiagnostics, rightErr,
		)
	}

	both, bothDiagnostics, err := decodePersonalModelsWithDiagnostics(withPersonalAgentSelector(
		t,
		[]byte(`{"models":{"gemini-existing":{},"gemini-future":{}}}`),
		"gemini-existing",
		"gemini-future",
	))
	if err != nil || both.Len() != 2 || bothDiagnostics.SelectorIDsCount() != 2 ||
		bothDiagnostics.SelectorExcludedCount() != 0 {
		t.Fatalf("selector add did not become visible: result=%d diagnostics=%#v err=%v", both.Len(), bothDiagnostics, err)
	}

	futureOnly, futureDiagnostics, err := decodePersonalModelsWithDiagnostics(withPersonalAgentSelector(
		t,
		[]byte(`{"models":{"gemini-existing":{},"gemini-future":{}}}`),
		"gemini-future",
	))
	if err != nil || futureOnly.Len() != 1 ||
		futureOnly.Values()[0].HostModelID().String() != "gemini-future" ||
		futureDiagnostics.SelectorExcludedCount() != 1 {
		t.Fatalf("selector removal remained visible: result=%d diagnostics=%#v err=%v", futureOnly.Len(), futureDiagnostics, err)
	}

	multipleSortsAndGroups := []byte(
		`{"agentModelSorts":[` +
			`{"displayName":"Primary","groups":[` +
			`{"displayName":"First","modelIds":["gemini-third","gemini-first"]},` +
			`{"displayName":"Second","modelIds":["gemini-second"]}` +
			`]},` +
			`{"displayName":"Secondary","groups":[{"modelIds":["gemini-fourth"]}]}` +
			`],"models":{` +
			`"gemini-first":{},"gemini-second":{},"gemini-third":{},"gemini-fourth":{},"gemini-excluded":{}` +
			`}}`,
	)
	multiple, multipleDiagnostics, err := decodePersonalModelsWithDiagnostics(multipleSortsAndGroups)
	if err != nil || multiple.Len() != 4 || multipleDiagnostics.SelectorIDsCount() != 4 ||
		multipleDiagnostics.SelectorExcludedCount() != 1 {
		t.Fatalf("multi-sort/group selector mismatch: result=%d diagnostics=%#v err=%v", multiple.Len(), multipleDiagnostics, err)
	}
	wantCanonicalIDs := []string{"gemini-first", "gemini-fourth", "gemini-second", "gemini-third"}
	for index, variant := range multiple.Values() {
		if got := variant.HostModelID().String(); got != wantCanonicalIDs[index] {
			t.Fatalf("canonical serving order[%d] = %q, want %q", index, got, wantCanonicalIDs[index])
		}
	}
}

func TestDecodePersonalModelsAgentSelectorFailuresAreWholeResponse(t *testing.T) {
	for _, test := range []struct {
		name       string
		input      string
		wantReason PersonalDiscoveryFailureReason
	}{
		{name: "missing", input: `{"models":{}}`, wantReason: PersonalDiscoveryFailureAgentModelSortsMissing},
		{name: "duplicate top level", input: `{"models":{},"agentModelSorts":[],"agentModelSorts":[]}`, wantReason: PersonalDiscoveryFailureAgentModelSortsDuplicate},
		{name: "not array", input: `{"models":{},"agentModelSorts":{}}`, wantReason: PersonalDiscoveryFailureAgentModelSortsStructureInvalid},
		{name: "sort not object", input: `{"models":{},"agentModelSorts":[null]}`, wantReason: PersonalDiscoveryFailureAgentModelSortsStructureInvalid},
		{name: "groups missing", input: `{"models":{},"agentModelSorts":[{"displayName":"Agents"}]}`, wantReason: PersonalDiscoveryFailureAgentModelSortsStructureInvalid},
		{name: "groups duplicate", input: `{"models":{},"agentModelSorts":[{"groups":[],"groups":[]}]}`, wantReason: PersonalDiscoveryFailureAgentModelSortsStructureInvalid},
		{name: "groups not array", input: `{"models":{},"agentModelSorts":[{"groups":{}}]}`, wantReason: PersonalDiscoveryFailureAgentModelSortsStructureInvalid},
		{name: "group not object", input: `{"models":{},"agentModelSorts":[{"groups":[false]}]}`, wantReason: PersonalDiscoveryFailureAgentModelSortsStructureInvalid},
		{name: "model ids missing", input: `{"models":{},"agentModelSorts":[{"groups":[{"displayName":"Models"}]}]}`, wantReason: PersonalDiscoveryFailureAgentModelSortsStructureInvalid},
		{name: "model ids not array", input: `{"models":{},"agentModelSorts":[{"groups":[{"modelIds":null}]}]}`, wantReason: PersonalDiscoveryFailureAgentModelSortsStructureInvalid},
		{name: "display name wrong type", input: `{"models":{},"agentModelSorts":[{"displayName":1,"groups":[]}]}`, wantReason: PersonalDiscoveryFailureAgentModelSortsStructureInvalid},
		{name: "duplicate selector id", input: `{"models":{"gemini-a":{}},"agentModelSorts":[{"groups":[{"modelIds":["gemini-a","gemini-a"]}]}]}`, wantReason: PersonalDiscoveryFailureAgentModelSelectorInvalid},
		{name: "duplicate selector id across groups", input: `{"models":{"gemini-a":{}},"agentModelSorts":[{"groups":[{"modelIds":["gemini-a"]},{"modelIds":["gemini-a"]}]}]}`, wantReason: PersonalDiscoveryFailureAgentModelSelectorInvalid},
		{name: "invalid selector id", input: `{"models":{},"agentModelSorts":[{"groups":[{"modelIds":["invalid key"]}]}]}`, wantReason: PersonalDiscoveryFailureAgentModelSelectorInvalid},
		{name: "unknown selector id", input: `{"models":{},"agentModelSorts":[{"groups":[{"modelIds":["gemini-unknown"]}]}]}`, wantReason: PersonalDiscoveryFailureAgentModelSelectorInvalid},
		{name: "selected invalid facts", input: `{"models":{"gemini-invalid":{"supportsImages":null}},"agentModelSorts":[{"groups":[{"modelIds":["gemini-invalid"]}]}]}`, wantReason: PersonalDiscoveryFailureAgentModelSelectorInvalid},
		{name: "selected tiered", input: `{"models":{"gemini-future-tiered":{}},"agentModelSorts":[{"groups":[{"modelIds":["gemini-future-tiered"]}]}]}`, wantReason: PersonalDiscoveryFailureAgentModelSelectorInvalid},
	} {
		t.Run(test.name, func(t *testing.T) {
			result, diagnostics, err := decodePersonalModelsWithDiagnostics([]byte(test.input))
			if err == nil || result.Len() != 0 || !diagnostics.Valid() ||
				diagnostics.FailureReason() != test.wantReason {
				t.Fatalf("selector failure accepted: result=%d diagnostics=%#v err=%v", result.Len(), diagnostics, err)
			}
		})
	}
}

func TestDecodePersonalModelsProviderFieldsChooseFamily(t *testing.T) {
	cases := []struct {
		name    string
		modelID string
		facts   string
		family  string
		visible bool
	}{
		{
			name:    "apiProvider priority over modelProvider",
			modelID: "mystery-agent",
			facts:   `"apiProvider":"API_PROVIDER_GOOGLE_GEMINI","modelProvider":"MODEL_PROVIDER_ANTHROPIC"`,
			family:  "gemini",
			visible: true,
		},
		{
			name:    "modelProvider fallback",
			modelID: "mystery-agent",
			facts:   `"modelProvider":"MODEL_PROVIDER_ANTHROPIC"`,
			family:  "claude",
			visible: true,
		},
		{
			name:    "unknown apiProvider blocks modelProvider fallback",
			modelID: "mystery-agent",
			facts:   `"apiProvider":"API_PROVIDER_OPENAI_VERTEX","modelProvider":"MODEL_PROVIDER_GOOGLE"`,
			family:  "other",
			visible: true,
		},
		{
			name:    "anthropic vertex apiProvider",
			modelID: "mystery-agent",
			facts:   `"apiProvider":"API_PROVIDER_ANTHROPIC_VERTEX"`,
			family:  "claude",
			visible: true,
		},
		{
			name:    "absent provider fields default to other",
			modelID: "mystery-agent",
			facts:   `"displayName":"Mystery Agent"`,
			family:  "other",
			visible: true,
		},
		{
			name:    "internal apiProvider rejects the entry",
			modelID: "mystery-agent",
			facts:   `"apiProvider":"API_PROVIDER_INTERNAL"`,
			visible: false,
		},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			input := withPersonalAgentSelector(t, []byte(
				`{"models":{"`+test.modelID+`":{`+test.facts+`}}}`,
			), test.modelID)
			result, diagnostics, err := decodePersonalModelsWithDiagnostics(input)
			if test.visible {
				if err != nil || result.Len() != 1 || !diagnostics.Valid() ||
					result.Values()[0].FamilyID().String() != test.family {
					t.Fatalf("visible case = len:%d diagnostics:%#v err:%v", result.Len(), diagnostics, err)
				}
				return
			}
			if err == nil || result.Len() != 0 || !diagnostics.Valid() ||
				diagnostics.InvalidIdentityCount() != 1 ||
				diagnostics.FailureReason() != PersonalDiscoveryFailureAgentModelSelectorInvalid {
				t.Fatalf("rejected case = len:%d diagnostics:%#v err:%v", result.Len(), diagnostics, err)
			}
		})
	}
}

func TestDecodePersonalModelsPositionIndependentSiblingTolerance(t *testing.T) {
	inputs := []string{
		`{"models":{"Gemini-A":{"displayName":"Gemini A"}},"unknown":"SENTINEL_PRIVATE_PROVIDER_BODY"}`,
		`{"unknown":{"nested":[true,false,null,{"safe":"value"}]},"models":{"Gemini-A":{"displayName":"Gemini A"}}}`,
		`{"before":0,"models":{"Gemini-A":{"displayName":"Gemini A"}},"after":[]}`,
	}
	for _, input := range inputs {
		result, diagnostics, err := decodePersonalModelsWithDiagnostics(
			withPersonalAgentSelector(t, []byte(input), "Gemini-A"),
		)
		if err != nil || result.Len() != 1 || !diagnostics.Valid() ||
			diagnostics.FailureReason() != PersonalDiscoveryFailureNone ||
			diagnostics.EntriesSeen() != 1 || diagnostics.EntriesSkipped() != 0 ||
			result.Values()[0].HostModelID().String() != "Gemini-A" ||
			result.Values()[0].ProviderModelID().String() != "Gemini-A" ||
			result.Values()[0].UpstreamExecutionModelID().String() != "Gemini-A" {
			t.Fatalf("position-independent Personal models mismatch: %#v err=%v", diagnostics, err)
		}
	}
}

func TestDecodePersonalModelsOmitsUnusableEntriesWithBoundedDiagnostics(t *testing.T) {
	input := []byte(`{"models":{` +
		`"not-object":null,` +
		`"gemini-invalid-fact":{"supportsImages":null},` +
		`"chat_internal":{"displayName":"SENTINEL_PRIVATE_MODEL"},` +
		`"invalid key":{},` +
		`"Gemini-Valid":{"displayName":"Gemini Valid","supportsImages":true,"modelProvider":"MODEL_PROVIDER_GOOGLE"}` +
		`}}`)
	input = withPersonalAgentSelector(t, input, "Gemini-Valid")
	result, diagnostics, err := decodePersonalModelsWithDiagnostics(input)
	if err != nil || result.Len() != 1 || !diagnostics.Valid() ||
		diagnostics.FailureReason() != PersonalDiscoveryFailureNone ||
		diagnostics.EntriesSeen() != 5 || diagnostics.EntriesSkipped() != 4 ||
		diagnostics.EntryNotObjectCount() != 1 ||
		diagnostics.InvalidFactsCount() != 1 ||
		diagnostics.InvalidIdentityCount() != 2 {
		t.Fatalf("mixed Personal diagnostics = %#v result=%d err=%v", diagnostics, result.Len(), err)
	}
	variant := result.Values()[0]
	if variant.HostModelID().String() != "Gemini-Valid" ||
		variant.ProviderModelID().String() != "Gemini-Valid" ||
		variant.UpstreamExecutionModelID().String() != "Gemini-Valid" ||
		variant.FamilyID().String() != "gemini" {
		t.Fatal("Personal unusable-entry omission rewrote or substituted model identity")
	}
}

func TestDecodePersonalModelsAllEntriesSkippedRemainDiagnosable(t *testing.T) {
	result, diagnostics, err := decodePersonalModelsWithDiagnostics(withPersonalAgentSelector(t, []byte(
		`{"models":{"chat_internal":{},"not-object":false,"internal-only":{"apiProvider":"API_PROVIDER_INTERNAL"}}}`,
	)))
	if err != nil || result.Len() != 0 || !diagnostics.Valid() ||
		diagnostics.FailureReason() != PersonalDiscoveryFailureNone ||
		diagnostics.EntriesSeen() != 3 || diagnostics.EntriesSkipped() != 3 ||
		diagnostics.EntryNotObjectCount() != 1 ||
		diagnostics.InvalidFactsCount() != 0 ||
		diagnostics.InvalidIdentityCount() != 2 {
		t.Fatalf("all-skipped Personal diagnostics = %#v result=%d err=%v", diagnostics, result.Len(), err)
	}
}

func TestDecodePersonalModelsRejectsOnlyExactTieredSuffix(t *testing.T) {
	input := []byte(`{"models":{` +
		`"gemini-next-tiered":{},` +
		`"Gemini-Next-TIERED":{},` +
		`"gemini-tiered-preview":{},` +
		`"gemini-untiered":{},` +
		`"gemini-tiered-next":{}` +
		`}}`)
	input = withPersonalAgentSelector(
		t,
		input,
		"gemini-tiered-preview",
		"gemini-untiered",
		"gemini-tiered-next",
	)
	result, diagnostics, err := decodePersonalModelsWithDiagnostics(input)
	if err != nil || !diagnostics.Valid() ||
		diagnostics.EntriesSeen() != 5 || diagnostics.EntriesSkipped() != 2 ||
		diagnostics.InvalidIdentityCount() != 2 || diagnostics.InvalidFactsCount() != 0 ||
		diagnostics.EntryNotObjectCount() != 0 || result.Len() != 3 {
		t.Fatalf("tiered suffix boundary = %#v result=%d err=%v", diagnostics, result.Len(), err)
	}

	visible := make(map[string]struct{}, result.Len())
	for _, variant := range result.Values() {
		visible[variant.HostModelID().String()] = struct{}{}
	}
	for _, modelID := range []string{"gemini-tiered-preview", "gemini-untiered", "gemini-tiered-next"} {
		if _, ok := visible[modelID]; !ok {
			t.Fatalf("non-suffix model %q was rejected", modelID)
		}
	}
	for _, modelID := range []string{"gemini-next-tiered", "Gemini-Next-TIERED"} {
		if _, ok := visible[modelID]; ok {
			t.Fatalf("tiered suffix model %q remained visible", modelID)
		}
	}
}

func TestDecodePersonalModelsEntryFieldToleranceAndStrictKnownFacts(t *testing.T) {
	input := []byte(`{"models":{` +
		`"vertex-gemini-valid":{` +
		`"displayName":"Vertex Gemini Valid","modelProvider":"MODEL_PROVIDER_GOOGLE",` +
		`"unknownString":"ignored",` +
		`"unknownNumber":42,` +
		`"unknownBoolean":true,` +
		`"unknownNull":null,` +
		`"unknownObject":{"nested":[1,2,{"safe":false}]},` +
		`"unknownArray":[null,{"deep":"value"}],` +
		`"unknownSeven":7,` +
		`"unknownEight":8,` +
		`"unknownNine":9,` +
		`"unknownTen":10},` +
		`"gemini-invalid-type":{"supportsImages":null},` +
		`"gemini-invalid-range":{"maxTokens":0}` +
		`}}`)
	input = withPersonalAgentSelector(t, input, "vertex-gemini-valid")
	result, diagnostics, err := decodePersonalModelsWithDiagnostics(input)
	if err != nil || result.Len() != 1 || !diagnostics.Valid() ||
		diagnostics.EntriesSeen() != 3 || diagnostics.EntriesSkipped() != 2 ||
		diagnostics.EntryNotObjectCount() != 0 ||
		diagnostics.InvalidFactsCount() != 2 ||
		diagnostics.InvalidIdentityCount() != 0 {
		t.Fatalf("entry field tolerance = %#v result=%d err=%v", diagnostics, result.Len(), err)
	}
	variant := result.Values()[0]
	if variant.HostModelID().String() != "vertex-gemini-valid" ||
		variant.ProviderModelID().String() != "vertex-gemini-valid" ||
		variant.UpstreamExecutionModelID().String() != "vertex-gemini-valid" ||
		variant.FamilyID().String() != "gemini" {
		t.Fatal("entry field tolerance rewrote exact model identity")
	}
}

func TestDecodePersonalModelsEntryFieldBound(t *testing.T) {
	exact := personalModelFieldResponse(maxPersonalModelFields)
	result, diagnostics, err := decodePersonalModelsWithDiagnostics(exact)
	if err != nil || result.Len() != 1 || !diagnostics.Valid() ||
		diagnostics.EntriesSeen() != 1 || diagnostics.EntriesSkipped() != 0 {
		t.Fatalf("exact entry field bound rejected: %#v err=%v", diagnostics, err)
	}

	over := personalModelFieldResponse(maxPersonalModelFields + 1)
	result, diagnostics, err = decodePersonalModelsWithDiagnostics(over)
	if err == nil || result.Len() != 0 || !diagnostics.Valid() ||
		diagnostics.EntriesSeen() != 1 || diagnostics.EntriesSkipped() != 1 ||
		diagnostics.EntryNotObjectCount() != 0 ||
		diagnostics.InvalidFactsCount() != 1 ||
		diagnostics.InvalidIdentityCount() != 0 ||
		diagnostics.FailureReason() != PersonalDiscoveryFailureAgentModelSelectorInvalid {
		t.Fatalf("one-over entry field bound was not isolated: %#v err=%v", diagnostics, err)
	}
}

func TestDecodePersonalModelsProviderFieldsDriveFamilyAndInternalFiltering(t *testing.T) {
	result, diagnostics, err := decodePersonalModelsWithDiagnostics(withPersonalAgentSelector(t, []byte(
		`{"models":{`+
			`"vertex-gemini-2.5-pro":{"modelProvider":"MODEL_PROVIDER_GOOGLE"},`+
			`"gpt-Z":{"apiProvider":"API_PROVIDER_OPENAI_VERTEX"},`+
			`"vertex-claude-unmapped":{"apiProvider":"API_PROVIDER_ANTHROPIC_VERTEX"},`+
			`"chat_vertex-gemini-private":{},`+
			`"tab_vertex-gemini-private":{},`+
			`"internal-only":{"apiProvider":"API_PROVIDER_INTERNAL"}`+
			`}}`,
	), "vertex-gemini-2.5-pro", "gpt-Z", "vertex-claude-unmapped"))
	if err != nil || result.Len() != 3 || !diagnostics.Valid() ||
		diagnostics.EntriesSeen() != 6 || diagnostics.EntriesSkipped() != 3 ||
		diagnostics.EntryNotObjectCount() != 0 ||
		diagnostics.InvalidFactsCount() != 0 ||
		diagnostics.InvalidIdentityCount() != 3 ||
		diagnostics.SelectorIDsCount() != 3 ||
		diagnostics.SelectorExcludedCount() != 0 {
		t.Fatalf("provider-field family classification = %#v result=%d err=%v", diagnostics, result.Len(), err)
	}
	wantFamily := map[string]string{
		"gpt-Z":                  "other",
		"vertex-claude-unmapped": "claude",
		"vertex-gemini-2.5-pro":  "gemini",
	}
	for _, variant := range result.Values() {
		providerModelID := variant.ProviderModelID().String()
		want, known := wantFamily[providerModelID]
		if !known || variant.FamilyID().String() != want ||
			variant.UpstreamExecutionModelID().String() != providerModelID {
			t.Fatalf(
				"provider-field family for %q = %q, want %q",
				providerModelID,
				variant.FamilyID().String(),
				want,
			)
		}
	}
}

func TestDecodePersonalModelsThinkingBudgetAgnosticValues(t *testing.T) {
	cases := []struct {
		name             string
		input            string
		wantLen          int
		wantInvalidFacts int
		wantThinkingCap  bool
	}{
		{
			name:             "negative one dynamic thinking budget is valid",
			input:            `{"models":{"gemini-test-dynamic":{"displayName":"Gemini Dynamic","thinkingBudget":-1}}}`,
			wantLen:          1,
			wantInvalidFacts: 0,
			wantThinkingCap:  true,
		},
		{
			name:             "zero thinking budget is valid",
			input:            `{"models":{"gemini-test-zero":{"displayName":"Gemini Zero","thinkingBudget":0}}}`,
			wantLen:          1,
			wantInvalidFacts: 0,
			wantThinkingCap:  true,
		},
		{
			name:             "positive thinking budget is valid",
			input:            `{"models":{"gemini-test-positive":{"displayName":"Gemini Positive","thinkingBudget":8192}}}`,
			wantLen:          1,
			wantInvalidFacts: 0,
			wantThinkingCap:  true,
		},
		{
			name:             "max uint64 thinking budget is valid",
			input:            `{"models":{"gemini-test-maxuint64":{"displayName":"Gemini Max","thinkingBudget":18446744073709551615}}}`,
			wantLen:          1,
			wantInvalidFacts: 0,
			wantThinkingCap:  true,
		},
		{
			name:             "negative zero is invalid",
			input:            `{"models":{"gemini-test-neg-zero":{"displayName":"Gemini Neg Zero","thinkingBudget":-0}}}`,
			wantLen:          0,
			wantInvalidFacts: 1,
			wantThinkingCap:  false,
		},
		{
			name:             "negative two is invalid",
			input:            `{"models":{"gemini-test-neg-two":{"displayName":"Gemini Neg Two","thinkingBudget":-2}}}`,
			wantLen:          0,
			wantInvalidFacts: 1,
			wantThinkingCap:  false,
		},
		{
			name:             "negative ten is invalid",
			input:            `{"models":{"gemini-test-neg-ten":{"displayName":"Gemini Neg Ten","thinkingBudget":-10}}}`,
			wantLen:          0,
			wantInvalidFacts: 1,
			wantThinkingCap:  false,
		},
		{
			name:             "negative one point zero is invalid",
			input:            `{"models":{"gemini-test-neg-float":{"displayName":"Gemini Neg Float","thinkingBudget":-1.0}}}`,
			wantLen:          0,
			wantInvalidFacts: 1,
			wantThinkingCap:  false,
		},
		{
			name:             "negative one exp is invalid",
			input:            `{"models":{"gemini-test-neg-exp":{"displayName":"Gemini Neg Exp","thinkingBudget":-1e0}}}`,
			wantLen:          0,
			wantInvalidFacts: 1,
			wantThinkingCap:  false,
		},
		{
			name:             "min int64 thinking budget is invalid",
			input:            `{"models":{"gemini-test-min":{"displayName":"Gemini Min","thinkingBudget":-9223372036854775808}}}`,
			wantLen:          0,
			wantInvalidFacts: 1,
			wantThinkingCap:  false,
		},
		{
			name:             "overflow max uint64 plus one is invalid",
			input:            `{"models":{"gemini-test-over":{"displayName":"Gemini Over","thinkingBudget":18446744073709551616}}}`,
			wantLen:          0,
			wantInvalidFacts: 1,
			wantThinkingCap:  false,
		},
		{
			name:             "positive float is invalid",
			input:            `{"models":{"gemini-test-float":{"displayName":"Gemini Float","thinkingBudget":1.5}}}`,
			wantLen:          0,
			wantInvalidFacts: 1,
			wantThinkingCap:  false,
		},
		{
			name:             "string thinking budget is invalid",
			input:            `{"models":{"gemini-test-string":{"displayName":"Gemini String","thinkingBudget":"dynamic"}}}`,
			wantLen:          0,
			wantInvalidFacts: 1,
			wantThinkingCap:  false,
		},
		{
			name:             "null thinking budget is invalid",
			input:            `{"models":{"gemini-test-null":{"displayName":"Gemini Null","thinkingBudget":null}}}`,
			wantLen:          0,
			wantInvalidFacts: 1,
			wantThinkingCap:  false,
		},
		{
			name:             "boolean thinking budget is invalid",
			input:            `{"models":{"gemini-test-bool":{"displayName":"Gemini Bool","thinkingBudget":true}}}`,
			wantLen:          0,
			wantInvalidFacts: 1,
			wantThinkingCap:  false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result, diagnostics, err := decodePersonalModelsWithDiagnostics(
				withPersonalAgentSelector(t, []byte(tc.input), onlyPersonalModelID(t, tc.input)),
			)
			if err != nil && tc.wantLen > 0 {
				t.Fatalf("unexpected error: %v", err)
			}
			if result.Len() != tc.wantLen {
				t.Fatalf("result len = %d, want %d", result.Len(), tc.wantLen)
			}
			if diagnostics.InvalidFactsCount() != tc.wantInvalidFacts {
				t.Fatalf("invalid facts = %d, want %d", diagnostics.InvalidFactsCount(), tc.wantInvalidFacts)
			}
			if tc.wantLen > 0 {
				variant := result.Values()[0]
				hasThinking := false
				for _, cap := range variant.Capabilities() {
					if cap == models.CapabilityThinking {
						hasThinking = true
						break
					}
				}
				if hasThinking != tc.wantThinkingCap {
					t.Fatalf("hasThinking = %v, want %v", hasThinking, tc.wantThinkingCap)
				}
			}
		})
	}
}

func TestDecodePersonalModelsSynthetic28FixtureWithDeprecatedMetadata(t *testing.T) {
	input := []byte(`{` +
		`"deprecatedModelIds":{"gemini-3.1-pro-high":{"newModelId":"gemini-pro-agent","oldModelEnum":"MODEL_PLACEHOLDER_M37","newModelEnum":"MODEL_PLACEHOLDER_M16"}},` +
		`"models":{` +
		`"chat_20706":{},` +
		`"chat_23310":{},` +
		`"tab_flash_lite_preview":{},` +
		`"tab_jump_flash_lite_preview":{},` +
		`"claude-opus-4-6-thinking":{"displayName":"Claude Opus 4.6 Thinking","apiProvider":"API_PROVIDER_ANTHROPIC_VERTEX"},` +
		`"claude-sonnet-4-6":{"displayName":"Claude Sonnet 4.6","apiProvider":"API_PROVIDER_ANTHROPIC_VERTEX"},` +
		`"gpt-oss-120b-medium":{"displayName":"GPT OSS 120B Medium","apiProvider":"API_PROVIDER_OPENAI"},` +
		`"gemini-2.5-flash":{"displayName":"Gemini 2.5 Flash","modelProvider":"MODEL_PROVIDER_GOOGLE"},` +
		`"gemini-2.5-flash-lite":{"displayName":"Gemini 2.5 Flash Lite","modelProvider":"MODEL_PROVIDER_GOOGLE"},` +
		`"gemini-2.5-flash-thinking":{"displayName":"Gemini 2.5 Flash Thinking","modelProvider":"MODEL_PROVIDER_GOOGLE"},` +
		`"gemini-2.5-pro":{"displayName":"Gemini 2.5 Pro","modelProvider":"MODEL_PROVIDER_GOOGLE"},` +
		`"gemini-3-flash":{"displayName":"Gemini 3 Flash","thinkingBudget":-1,"modelProvider":"MODEL_PROVIDER_GOOGLE"},` +
		`"gemini-3-flash-agent":{"displayName":"Gemini 3.5 Flash (High)","thinkingBudget":-1,"modelProvider":"MODEL_PROVIDER_GOOGLE"},` +
		`"gemini-3.1-flash-image":{"displayName":"Gemini 3.1 Flash Image","modelProvider":"MODEL_PROVIDER_GOOGLE"},` +
		`"gemini-3.1-flash-lite":{"displayName":"Gemini 3.1 Flash Lite","modelProvider":"MODEL_PROVIDER_GOOGLE"},` +
		`"gemini-3.1-pro-high":{"displayName":"Gemini 3.1 Pro (High)","maxTokens":1048576,"modelProvider":"MODEL_PROVIDER_GOOGLE"},` +
		`"gemini-3.1-pro-low":{"displayName":"Gemini 3.1 Pro (Low)","modelProvider":"MODEL_PROVIDER_GOOGLE"},` +
		`"gemini-3.5-flash-extra-low":{"displayName":"Gemini 3.5 Flash (Low)","modelProvider":"MODEL_PROVIDER_GOOGLE"},` +
		`"gemini-3.5-flash-low":{"displayName":"Gemini 3.5 Flash (Medium)","modelProvider":"MODEL_PROVIDER_GOOGLE"},` +
		`"gemini-3.6-flash-high":{"displayName":"Gemini 3.6 Flash (High)","thinkingBudget":-1,"modelProvider":"MODEL_PROVIDER_GOOGLE"},` +
		`"gemini-3.6-flash-low":{"displayName":"Gemini 3.6 Flash (Low)","modelProvider":"MODEL_PROVIDER_GOOGLE"},` +
		`"gemini-3.6-flash-medium":{"displayName":"Gemini 3.6 Flash (Medium)","modelProvider":"MODEL_PROVIDER_GOOGLE"},` +
		`"gemini-3.6-flash-tiered":{"displayName":"Gemini 3.6 Flash Tiered","thinkingBudget":-1,"modelProvider":"MODEL_PROVIDER_GOOGLE"},` +
		`"gemini-3.7-flash-high":{"displayName":"Gemini 3.7 Flash (High)","thinkingBudget":-1,"modelProvider":"MODEL_PROVIDER_GOOGLE"},` +
		`"gemini-3.7-flash-medium":{"displayName":"Gemini 3.7 Flash (Medium)","modelProvider":"MODEL_PROVIDER_GOOGLE"},` +
		`"gemini-3.7-flash-low":{"displayName":"Gemini 3.7 Flash (Low)","modelProvider":"MODEL_PROVIDER_GOOGLE"},` +
		`"gemini-3.7-flash-tiered":{"displayName":"Gemini 3.7 Flash Tiered","thinkingBudget":-1,"modelProvider":"MODEL_PROVIDER_GOOGLE"},` +
		`"gemini-pro-agent":{"displayName":"Gemini 3.1 Pro (High)","maxTokens":1048576,"modelProvider":"MODEL_PROVIDER_GOOGLE"}` +
		`}}`)
	selected := []string{
		"claude-opus-4-6-thinking",
		"claude-sonnet-4-6",
		"gpt-oss-120b-medium",
		"gemini-3-flash-agent",
		"gemini-3.1-pro-low",
		"gemini-3.5-flash-extra-low",
		"gemini-3.5-flash-low",
		"gemini-3.6-flash-high",
		"gemini-3.6-flash-low",
		"gemini-3.6-flash-medium",
		"gemini-3.7-flash-high",
		"gemini-3.7-flash-medium",
		"gemini-3.7-flash-low",
		"gemini-pro-agent",
	}
	input = withPersonalAgentSelector(t, input, selected...)
	result, diagnostics, err := decodePersonalModelsWithDiagnostics(input)
	if err != nil {
		t.Fatalf("unexpected decode error: %v", err)
	}
	if !diagnostics.Valid() {
		t.Fatalf("diagnostics invalid: %#v", diagnostics)
	}
	if diagnostics.EntriesSeen() != 28 {
		t.Fatalf("entriesSeen = %d, want 28", diagnostics.EntriesSeen())
	}
	if diagnostics.EntriesSkipped() != 6 {
		t.Fatalf("entriesSkipped = %d, want 6", diagnostics.EntriesSkipped())
	}
	if diagnostics.InvalidIdentityCount() != 6 {
		t.Fatalf("invalidIdentityCount = %d, want 6", diagnostics.InvalidIdentityCount())
	}
	if diagnostics.InvalidFactsCount() != 0 {
		t.Fatalf("invalidFactsCount = %d, want 0", diagnostics.InvalidFactsCount())
	}
	if diagnostics.EntryNotObjectCount() != 0 {
		t.Fatalf("entryNotObjectCount = %d, want 0", diagnostics.EntryNotObjectCount())
	}
	if diagnostics.SelectorIDsCount() != 14 {
		t.Fatalf("selectorIDsCount = %d, want 14", diagnostics.SelectorIDsCount())
	}
	if diagnostics.SelectorExcludedCount() != 8 {
		t.Fatalf("selectorExcludedCount = %d, want 8", diagnostics.SelectorExcludedCount())
	}
	if result.Len() != 14 {
		t.Fatalf("result len = %d, want 14", result.Len())
	}

	wantHostByProvider := map[string]string{
		"claude-opus-4-6-thinking":   "claude-opus-4-6-thinking",
		"claude-sonnet-4-6":          "claude-sonnet-4-6",
		"gpt-oss-120b-medium":        "gpt-oss-120b-medium",
		"gemini-3-flash-agent":       "gemini-3.5-flash-high",
		"gemini-3.1-pro-low":         "gemini-3.1-pro-low",
		"gemini-3.5-flash-extra-low": "gemini-3.5-flash-low",
		"gemini-3.5-flash-low":       "gemini-3.5-flash-medium",
		"gemini-3.6-flash-high":      "gemini-3.6-flash-high",
		"gemini-3.6-flash-low":       "gemini-3.6-flash-low",
		"gemini-3.6-flash-medium":    "gemini-3.6-flash-medium",
		"gemini-3.7-flash-high":      "gemini-3.7-flash-high",
		"gemini-3.7-flash-medium":    "gemini-3.7-flash-medium",
		"gemini-3.7-flash-low":       "gemini-3.7-flash-low",
		"gemini-pro-agent":           "gemini-3.1-pro-high",
	}
	visibleByProvider := make(map[string]models.ServingVariant, result.Len())
	for _, variant := range result.Values() {
		visibleByProvider[variant.ProviderModelID().String()] = variant
	}
	for providerModelID, wantHostModelID := range wantHostByProvider {
		variant, ok := visibleByProvider[providerModelID]
		if !ok {
			t.Fatalf("selector offering %q missing", providerModelID)
		}
		if variant.HostModelID().String() != wantHostModelID ||
			variant.ProviderModelID().String() != providerModelID ||
			variant.UpstreamExecutionModelID().String() != providerModelID {
			t.Fatalf(
				"identity mapping for %q = host:%q provider:%q upstream:%q",
				providerModelID,
				variant.HostModelID().String(),
				variant.ProviderModelID().String(),
				variant.UpstreamExecutionModelID().String(),
			)
		}
	}
	for _, modelID := range []string{
		"gemini-2.5-pro",
		"gemini-3.1-pro-high",
		"gemini-3.6-flash-tiered",
		"gemini-3.7-flash-tiered",
	} {
		if _, ok := visibleByProvider[modelID]; ok {
			t.Fatalf("non-selector or internal-only model %q remained visible", modelID)
		}
	}
}

func TestDecodePersonalModelsNoExecutionThinkingConfigInference(t *testing.T) {
	account := executionTestAccount(t, personalKind, personalScope)
	store, err := newSignatureStore(
		func() time.Time { return executionTestNow },
		bytes.NewReader(make([]byte, 64)),
	)
	if err != nil {
		t.Fatal(err)
	}

	// Verify that a Personal model with CapabilityThinking (e.g. gemini-3.6-flash-low)
	// does NOT receive thinkingConfig in the translated outbound wire request.
	reqGemini := executionTestRequest(t, "gemini", account, "gemini-3.6-flash-low", true, nil)
	translatedGemini, _, err := translateExecutionRequest(reqGemini, account, store)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(translatedGemini)
	var wireGemini struct {
		GenerationConfig map[string]json.RawMessage `json:"generationConfig"`
	}
	if json.Unmarshal(translatedGemini, &wireGemini) != nil {
		t.Fatal("could not decode translated generation config for gemini")
	}
	if _, present := wireGemini.GenerationConfig["thinkingConfig"]; present {
		t.Fatal("unexpected thinkingConfig present for gemini-3.6-flash-low")
	}
}

func TestDecodePersonalModelsMemberBound(t *testing.T) {
	exact := personalModelsResponse(maxPersonalModelMembers)
	result, err := decodePersonalModels(exact)
	if err != nil || result.Len() != maxPersonalModelMembers {
		t.Fatalf("exact Personal member bound rejected: len=%d err=%v", result.Len(), err)
	}
	over := personalModelsResponse(maxPersonalModelMembers + 1)
	if result, err := decodePersonalModels(over); err == nil || result.Len() != 0 {
		t.Fatal("one-over Personal member bound accepted")
	}
	selectorOver := personalAgentSelectorResponse(maxPersonalModelMembers + 1)
	result, diagnostics, err := decodePersonalModelsWithDiagnostics(selectorOver)
	if err == nil || result.Len() != 0 || !diagnostics.Valid() ||
		diagnostics.SelectorIDsCount() != maxPersonalModelMembers ||
		diagnostics.FailureReason() != PersonalDiscoveryFailureAgentModelSortsStructureInvalid {
		t.Fatalf("one-over Personal selector bound accepted: %#v err=%v", diagnostics, err)
	}
}

func TestDecodePersonalModelsDiscoveryBudgetBoundaryTable(t *testing.T) {
	payload := personalDiscoveryCombinedBoundaryResponse(t)
	if len(payload) != maxModelDiscoveryResponseBytes {
		t.Fatalf("combined boundary bytes = %d", len(payload))
	}
	result, diagnostics, err := decodePersonalModelsWithDiagnostics(payload)
	if err != nil || result.Len() != maxPersonalModelMembers ||
		diagnostics.ResponseBytes() != maxModelDiscoveryResponseBytes ||
		diagnostics.EntriesSeen() != maxPersonalModelMembers ||
		diagnostics.EntriesSkipped() != 0 || !diagnostics.Valid() {
		t.Fatalf("combined discovery boundary rejected: result=%d diagnostics=%#v err=%v", result.Len(), diagnostics, err)
	}
	over := append(bytes.Clone(payload), ' ')
	result, diagnostics, err = decodePersonalModelsWithDiagnostics(over)
	if err == nil || result.Len() != 0 || !diagnostics.Valid() ||
		diagnostics.ResponseBytes() != maxModelDiscoveryResponseBytes+1 ||
		diagnostics.FailureReason() != PersonalDiscoveryFailureResponseOversize {
		t.Fatalf("one-over discovery boundary accepted: diagnostics=%#v err=%v", diagnostics, err)
	}

	t.Run("top-level fields one over", func(t *testing.T) {
		input := personalDiscoveryTopLevelFieldsResponse(
			maxPersonalDiscoveryTopLevelFields,
		)
		result, diagnostics, err := decodePersonalModelsWithDiagnostics(input)
		if err == nil || result.Len() != 0 || !diagnostics.Valid() ||
			diagnostics.FailureReason() != PersonalDiscoveryFailureTopLevelInvalid {
			t.Fatalf("one-over top-level fields accepted: %#v err=%v", diagnostics, err)
		}
	})

	t.Run("depth one over", func(t *testing.T) {
		input := personalDiscoveryDepthResponse(
			maxPersonalDiscoveryJSONDepth,
		)
		result, diagnostics, err := decodePersonalModelsWithDiagnostics(input)
		if err == nil || result.Len() != 0 || !diagnostics.Valid() ||
			diagnostics.FailureReason() != PersonalDiscoveryFailureTopLevelInvalid {
			t.Fatalf("one-over discovery depth accepted: %#v err=%v", diagnostics, err)
		}
	})

	t.Run("token exact and one over", func(t *testing.T) {
		exact := personalDiscoveryTokenResponse(
			maxPersonalDiscoveryJSONTokens - 7,
		)
		result, diagnostics, err := decodePersonalModelsWithDiagnostics(exact)
		if err != nil || result.Len() != 0 || !diagnostics.Valid() {
			t.Fatalf("exact discovery token budget rejected: %#v err=%v", diagnostics, err)
		}
		over := personalDiscoveryTokenResponse(
			maxPersonalDiscoveryJSONTokens - 6,
		)
		result, diagnostics, err = decodePersonalModelsWithDiagnostics(over)
		if err == nil || result.Len() != 0 || !diagnostics.Valid() ||
			diagnostics.FailureReason() != PersonalDiscoveryFailureAgentModelSortsStructureInvalid {
			t.Fatalf("one-over discovery token budget accepted: %#v err=%v", diagnostics, err)
		}
	})
}

func TestDecodePersonalProjectStrictSelectedFact(t *testing.T) {
	project, err := decodePersonalProject([]byte(`{"ignored":{"safe":true},"cloudaicompanionProject":"sentinel-project"}`))
	if err != nil || string(project) != "sentinel-project" {
		t.Fatalf("Personal project fact mismatch: project=%q err=%v", project, err)
	}
	clear(project)
	for _, input := range []string{
		`{}`, `{"cloudaicompanionProject":"Invalid-Project"}`,
		`{"cloudaicompanionProject":"first","cloudaicompanionProject":"second"}`,
		`{"cloudaicompanionProject":null}`, `{"cloudaicompanionProject":"valid"} trailing`,
	} {
		if project, err := decodePersonalProject([]byte(input)); err == nil || project != nil {
			t.Fatalf("invalid Personal project response accepted: %s", input)
		}
	}
}

func FuzzDecodePersonalModels(f *testing.F) {
	seeds := [][]byte{
		[]byte(`{"models":{"sentinel-disabled":{"disabled":true},"sentinel-enabled":{"disabled":false},"sentinel-invalid":{"disabled":null}},"agentModelSorts":[{"groups":[{"modelIds":["sentinel-disabled","sentinel-enabled","sentinel-invalid"]}]}]}`),
		[]byte(`{"models":{}}`),
		[]byte(`{"models":{},"agentModelSorts":[]}`),
		[]byte(`{"models":{"gemini-a":{},"gemini-b":{}},"agentModelSorts":[{"groups":[{"modelIds":["gemini-b"]}]}]}`),
		[]byte(`{"agentModelSorts":[{"groups":[{"modelIds":["gemini-a"]}]}],"models":{"gemini-a":{}}}`),
		[]byte(`{"models":{"gemini-future-agent":{"displayName":"Gemini 4.2 Ultra Flash (Adaptive Max)"}},"agentModelSorts":[{"groups":[{"modelIds":["gemini-future-agent"]}]}]}`),
		[]byte(`{"models":{"gemini-opaque-agent":{"displayName":"Gemini Experimental/Preview"}},"agentModelSorts":[{"groups":[{"modelIds":["gemini-opaque-agent"]}]}]}`),
		[]byte(`{"models":{"gemini-a":{"displayName":"Gemini 4 Flash (High)"},"gemini-b":{"displayName":"Gemini 4 Flash (High)"}},"agentModelSorts":[{"groups":[{"modelIds":["gemini-a","gemini-b"]}]}]}`),
		[]byte(`{"models":{"gemini-a":{}},"agentModelSorts":[{"groups":[{"modelIds":["gemini-a","gemini-a"]}]}]}`),
		[]byte(`{"models":{"gemini-a":{}},"agentModelSorts":[{"groups":[{"modelIds":["gemini-unknown"]}]}]}`),
		[]byte(`{"unknown":true,"models":{"gemini-a":{}}}`),
		[]byte(`{"models":{"gemini-a":{},"chat_internal":{},"invalid":null},"sibling":[]}`),
		[]byte(`{"models":{"gemini-a":{}}}`),
		[]byte(`{"models":{"gpt-b":{"supportsThinking":true},"gemini-a":{"maxTokens":1}}}`),
		[]byte(`{"models":{"gemini-a":{},"gemini-a":{}}}`),
		[]byte(`{"models":{"chat_gemini":{}}}`),
		[]byte(`{"models":{"gemini-a":{"maxTokens":18446744073709551615}}}`),
		[]byte(`{"models":{"gemini-a":{"maxTokens":18446744073709551616}}}`),
		[]byte(`{"models":{"vertex-gemini-a":{"unknown":{"nested":[true]}}}}`),
		[]byte(`{"models":`),
		personalModelsResponse(maxPersonalModelMembers),
		personalModelsResponse(maxPersonalModelMembers + 1),
		personalModelFieldResponse(maxPersonalModelFields),
		personalModelFieldResponse(maxPersonalModelFields + 1),
		personalDiscoveryCombinedBoundaryResponse(f),
	}
	for _, seed := range seeds {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, input []byte) {
		if len(input) > maxModelDiscoveryResponseBytes+1 {
			t.Skip()
		}
		before := bytes.Clone(input)
		first, firstDiagnostics, firstErr := decodePersonalModelsWithDiagnostics(input)
		if !bytes.Equal(input, before) {
			t.Fatal("Personal decoder mutated borrowed provider response")
		}
		second, secondDiagnostics, secondErr := decodePersonalModelsWithDiagnostics(input)
		if (firstErr == nil) != (secondErr == nil) ||
			firstErr == nil && !first.Equal(second) ||
			firstDiagnostics != secondDiagnostics ||
			!firstDiagnostics.Valid() || !secondDiagnostics.Valid() {
			t.Fatal("Personal decoder result is not deterministic")
		}
		if firstErr != nil {
			if first.Len() != 0 || firstErr.Error() != "google_personal_models_invalid" || errors.Unwrap(firstErr) != nil {
				t.Fatal("Personal decoder failure exposed partial or unsafe output")
			}
			return
		}
		if first.Validate() != nil {
			t.Fatal("Personal decoder returned invalid canonical facts")
		}
	})
}

type testingFataler interface {
	Helper()
	Fatalf(string, ...any)
}

func personalDiscoveryCombinedBoundaryResponse(t testingFataler) []byte {
	t.Helper()
	var builder strings.Builder
	builder.Grow(maxModelDiscoveryResponseBytes)
	builder.WriteByte('{')
	for index := 0; index < maxPersonalDiscoveryTopLevelFields-3; index++ {
		_, _ = fmt.Fprintf(&builder, `"s%04d":0,`, index)
	}
	builder.WriteString(`"nested":`)
	for range maxPersonalDiscoveryJSONDepth - 1 {
		builder.WriteByte('[')
	}
	builder.WriteByte('0')
	for range maxPersonalDiscoveryJSONDepth - 1 {
		builder.WriteByte(']')
	}
	builder.WriteString(`,"models":{`)
	for index := 0; index < maxPersonalModelMembers; index++ {
		if index > 0 {
			builder.WriteByte(',')
		}
		_, _ = fmt.Fprintf(&builder, `"gemini-%05d":{}`, index)
	}
	builder.WriteString(`},"agentModelSorts":[{"groups":[{"modelIds":[`)
	for index := 0; index < maxPersonalModelMembers; index++ {
		if index > 0 {
			builder.WriteByte(',')
		}
		_, _ = fmt.Fprintf(&builder, `"gemini-%05d"`, index)
	}
	builder.WriteString(`]}]}]}`)
	if builder.Len() > maxModelDiscoveryResponseBytes {
		t.Fatalf("combined discovery budgets exceed byte boundary: %d", builder.Len())
	}
	for builder.Len() < maxModelDiscoveryResponseBytes {
		builder.WriteByte(' ')
	}
	return []byte(builder.String())
}

func personalDiscoveryTopLevelFieldsResponse(unknownFields int) []byte {
	var builder strings.Builder
	builder.WriteByte('{')
	for index := 0; index < unknownFields; index++ {
		if index > 0 {
			builder.WriteByte(',')
		}
		_, _ = fmt.Fprintf(&builder, `"s%04d":0`, index)
	}
	if unknownFields > 0 {
		builder.WriteByte(',')
	}
	builder.WriteString(`"models":{},"agentModelSorts":[]}`)
	return []byte(builder.String())
}

func personalDiscoveryDepthResponse(arrayDepth int) []byte {
	var builder strings.Builder
	builder.WriteString(`{"unknown":`)
	for range arrayDepth {
		builder.WriteByte('[')
	}
	builder.WriteByte('0')
	for range arrayDepth {
		builder.WriteByte(']')
	}
	builder.WriteString(`,"models":{},"agentModelSorts":[]}`)
	return []byte(builder.String())
}

func personalDiscoveryTokenResponse(arrayMembers int) []byte {
	var builder strings.Builder
	builder.Grow(arrayMembers*2 + 32)
	builder.WriteString(`{"unknown":[`)
	for index := 0; index < arrayMembers; index++ {
		if index > 0 {
			builder.WriteByte(',')
		}
		builder.WriteByte('0')
	}
	builder.WriteString(`],"models":{},"agentModelSorts":[]}`)
	return []byte(builder.String())
}

func personalModelsResponse(count int) []byte {
	var builder strings.Builder
	builder.WriteString(`{"models":{`)
	for index := 0; index < count; index++ {
		if index > 0 {
			builder.WriteByte(',')
		}
		_, _ = fmt.Fprintf(&builder, `"gemini-%04d":{}`, index)
	}
	builder.WriteString(`},"agentModelSorts":[{"groups":[{"modelIds":[`)
	for index := 0; index < count; index++ {
		if index > 0 {
			builder.WriteByte(',')
		}
		_, _ = fmt.Fprintf(&builder, `"gemini-%04d"`, index)
	}
	builder.WriteString(`]}]}]}`)
	return []byte(builder.String())
}

func personalAgentSelectorResponse(count int) []byte {
	var builder strings.Builder
	builder.WriteString(`{"models":{},"agentModelSorts":[{"groups":[{"modelIds":[`)
	for index := 0; index < count; index++ {
		if index > 0 {
			builder.WriteByte(',')
		}
		_, _ = fmt.Fprintf(&builder, `"gemini-selector-%05d"`, index)
	}
	builder.WriteString(`]}]}]}`)
	return []byte(builder.String())
}

func personalModelFieldResponse(fieldCount int) []byte {
	var builder strings.Builder
	builder.WriteString(`{"models":{"gemini-field-bound":{`)
	for index := 0; index < fieldCount; index++ {
		if index > 0 {
			builder.WriteByte(',')
		}
		_, _ = fmt.Fprintf(&builder, `"unknown%03d":{"nested":[%d]}`, index, index)
	}
	builder.WriteString(`}},"agentModelSorts":[{"groups":[{"modelIds":["gemini-field-bound"]}]}]}`)
	return []byte(builder.String())
}

func decodePersonalModels(input []byte) (models.ServingVariants, error) {
	result, _, err := decodePersonalModelsWithDiagnostics(input)
	return result, err
}
