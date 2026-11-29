package models

import (
	"math"
	"sort"
	"strings"
	"testing"
)

func TestModelIdentifierAndFamilyGrammar(t *testing.T) {
	parsers := []func(string) error{
		func(value string) error { _, err := ParseHostModelID(value); return err },
		func(value string) error { _, err := ParseProviderModelID(value); return err },
		func(value string) error { _, err := ParseUpstreamExecutionModelID(value); return err },
	}
	for _, parse := range parsers {
		for _, valid := range []string{"A", "Case-Sensitive_V1", strings.Repeat("x", 255)} {
			if err := parse(valid); err != nil {
				t.Fatalf("valid model identifier rejected: %v", err)
			}
		}
		for _, invalid := range []string{"", "with space", "nul\x00byte", "non-ascii-é", strings.Repeat("x", 256)} {
			if err := parse(invalid); err == nil {
				t.Fatalf("invalid model identifier accepted: %q", invalid)
			}
		}
	}
	for _, valid := range []string{"a", "family-1", "a" + strings.Repeat("1", 63)} {
		if family, err := ParseFamilyID(valid); err != nil || family.String() != valid {
			t.Fatalf("valid family rejected: %q", valid)
		}
	}
	for _, invalid := range []string{"", "A", "1family", "family_name", "é", "a" + strings.Repeat("1", 64)} {
		if _, err := ParseFamilyID(invalid); err == nil {
			t.Fatalf("invalid family accepted: %q", invalid)
		}
	}
}

func TestQuotaOpaqueValueTypesAreBoundedWithoutWindowAllowlist(t *testing.T) {
	const sentinel = "SENTINEL_QUOTA_VALUE"
	windowAtLimit := strings.Repeat("\u00e9", 32)
	for _, value := range []string{"bucket-daily", "3p-5h", "opaque-é"} {
		parsed, err := ParseQuotaBucketID(value)
		if err != nil || parsed.String() != value || parsed.Validate() != nil {
			t.Fatalf("valid quota bucket id rejected: %q, %v", value, err)
		}
	}
	for _, value := range []string{"5h", "weekly", "daily", "monthly", "provider-v99", windowAtLimit} {
		parsed, err := ParseQuotaWindow(value)
		if err != nil || parsed.String() != value || parsed.Validate() != nil {
			t.Fatalf("valid opaque quota window rejected: %q, %v", value, err)
		}
	}
	if _, err := ParseQuotaWindow(windowAtLimit + "x"); err == nil {
		t.Fatal("65-byte quota window accepted")
	}
	for _, value := range []string{"Group label", `Quoted "label"`, "Label \u00e9", "Group\u00a0label"} {
		parsed, err := ParseQuotaLabel(value)
		if err != nil || parsed.String() != value || parsed.Validate() != nil {
			t.Fatalf("valid opaque quota label rejected: %q, %v", value, err)
		}
	}
	for _, test := range []struct {
		name               string
		parse              func(string) error
		allowInternalSpace bool
	}{
		{"bucket ID", func(value string) error { _, err := ParseQuotaBucketID(value); return err }, false},
		{"window", func(value string) error { _, err := ParseQuotaWindow(value); return err }, false},
		{"label", func(value string) error { _, err := ParseQuotaLabel(value); return err }, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			invalid := []string{"", " " + sentinel, sentinel + "\nvalue", strings.Repeat("x", 257), "\xff", sentinel + "\xff"}
			if !test.allowInternalSpace {
				invalid = append(invalid, sentinel+" value", sentinel+"\u00a0value")
			}
			for _, value := range invalid {
				err := test.parse(value)
				if err == nil {
					t.Fatalf("invalid opaque quota value accepted: %q", value)
				}
				if strings.Contains(err.Error(), sentinel) {
					t.Fatal("validation error echoed its input")
				}
			}
		})
	}
}

func TestNullableModelFactsAndVariantCanonicalization(t *testing.T) {
	if AbsentDisplayName().Validate() != nil || AbsentTokenLimit().Validate() != nil {
		t.Fatal("absent nullable fact rejected")
	}
	for _, valid := range []string{"M", "Model é", strings.Repeat("x", 256)} {
		if value, err := ParseDisplayName(valid); err != nil || value.Validate() != nil {
			t.Fatalf("valid display name rejected: %v", err)
		}
	}
	for _, invalid := range []string{"", " leading", "trailing ", "control\n", strings.Repeat("x", 257)} {
		if _, err := ParseDisplayName(invalid); err == nil {
			t.Fatalf("invalid display name accepted: %q", invalid)
		}
	}
	for _, valid := range []uint64{1, math.MaxUint64} {
		if value, err := NewTokenLimit(valid); err != nil || value.Validate() != nil {
			t.Fatalf("valid token limit rejected: %v", err)
		}
	}
	if _, err := NewTokenLimit(0); err == nil {
		t.Fatal("zero token limit accepted")
	}

	variant := mustVariant(t, "a", []Capability{CapabilityThinking, CapabilityText, CapabilityImageInput})
	want := []Capability{CapabilityImageInput, CapabilityText, CapabilityThinking}
	if got := variant.Capabilities(); len(got) != len(want) || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Fatalf("capabilities are not canonical: %v", got)
	}
	input := variantInput(t, "duplicate", []Capability{CapabilityText, CapabilityText})
	if _, err := NewServingVariant(input); err == nil {
		t.Fatal("duplicate capability accepted")
	}
	input = variantInput(t, "missing-text", []Capability{CapabilityThinking})
	if _, err := NewServingVariant(input); err == nil {
		t.Fatal("variant without text accepted")
	}
}

func TestServingVariantsStableOrderUniquenessAndOwnership(t *testing.T) {
	a := mustVariant(t, "a", []Capability{CapabilityText})
	b := mustVariant(t, "b", []Capability{CapabilityText})
	input := []ServingVariant{b, a}
	variants, err := NewServingVariants(input)
	if err != nil || variants.Len() != 2 || variants.Values()[0].HostModelID().String() != "host-a" {
		t.Fatalf("stable collection construction failed: %v", err)
	}
	input[0] = a
	returned := variants.Values()
	returned[0].capabilities[0] = "invalid"
	if variants.Validate() != nil || variants.Values()[0].Capabilities()[0] != CapabilityText {
		t.Fatal("collection ownership escaped")
	}
	duplicate := b
	duplicate.providerModelID = a.providerModelID
	duplicate.upstreamExecutionModelID = a.upstreamExecutionModelID
	if _, err := NewServingVariants([]ServingVariant{a, duplicate}); err == nil {
		t.Fatal("duplicate variant identity accepted")
	}
}

func TestHostPresentationOrderDoesNotChangeServingVariantsCanonicalOrder(t *testing.T) {
	variants, err := NewServingVariants([]ServingVariant{
		mustVariant(t, "effort-medium", []Capability{CapabilityText}),
		mustVariant(t, "effort-low", []Capability{CapabilityText}),
		mustVariant(t, "effort-high", []Capability{CapabilityText}),
	})
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, variants.Len())
	for index, variant := range variants.Values() {
		got[index] = variant.HostModelID().String()
	}
	want := []string{"host-effort-high", "host-effort-low", "host-effort-medium"}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("canonical durable order = %#v, want %#v", got, want)
	}
}

func TestCompareHostModelPresentationKnownEffortNaturalAndUnknownFallback(t *testing.T) {
	want := []string{
		"claude-opus-4-6-thinking",
		"claude-sonnet-4-6",
		"gemini-3.1-pro-low",
		"gemini-3.1-pro-high",
		"gemini-3.5-flash-low",
		"gemini-3.5-flash-medium",
		"gemini-3.5-flash-high",
		"gemini-3.6-flash-low",
		"gemini-3.6-flash-medium",
		"gemini-3.6-flash-high",
		"gemini-3.7-flash-low",
		"gemini-3.7-flash-medium",
		"gemini-3.7-flash-high",
		"gpt-oss-120b-medium",
	}
	input := append([]string(nil), want...)
	for left, right := 0, len(input)-1; left < right; left, right = left+1, right-1 {
		input[left], input[right] = input[right], input[left]
	}
	sort.Slice(input, func(left, right int) bool {
		return CompareHostModelPresentation(
			mustHostModelID(t, input[left]),
			mustHostModelID(t, input[right]),
		) < 0
	})
	if strings.Join(input, "\n") != strings.Join(want, "\n") {
		t.Fatalf("current presentation order = %#v, want %#v", input, want)
	}

	ladder := []string{
		"effort-extra-low",
		"effort-low",
		"effort-medium",
		"effort-high",
		"effort-xhigh",
		"effort-max",
		"effort-ultra",
		"effort-ultracode",
	}
	for index := 1; index < len(ladder); index++ {
		if CompareHostModelPresentation(
			mustHostModelID(t, ladder[index-1]),
			mustHostModelID(t, ladder[index]),
		) >= 0 {
			t.Fatalf("known effort ladder out of order at %q/%q", ladder[index-1], ladder[index])
		}
	}

	for _, ordered := range [][2]string{
		{"model-3.7", "model-3.10"},
		{"model-0007", "model-00000000000000000000000000000000000000000000000008"},
		{"model-99999999999999999999999999999999999999999999999999", "model-100000000000000000000000000000000000000000000000000"},
		{"model-7", "model-07"},
	} {
		if CompareHostModelPresentation(
			mustHostModelID(t, ordered[0]),
			mustHostModelID(t, ordered[1]),
		) >= 0 {
			t.Fatalf("natural order rejected: %q !< %q", ordered[0], ordered[1])
		}
	}

	unknown := []string{
		"effort-extra-high",
		"effort-minimal",
		"effort-none",
		"effort-auto",
		"effort-future-12",
		"effort-future-2",
	}
	sort.Slice(unknown, func(left, right int) bool {
		return CompareHostModelPresentation(
			mustHostModelID(t, unknown[left]),
			mustHostModelID(t, unknown[right]),
		) < 0
	})
	wantUnknown := []string{
		"effort-auto",
		"effort-extra-high",
		"effort-future-2",
		"effort-future-12",
		"effort-minimal",
		"effort-none",
	}
	if strings.Join(unknown, "\n") != strings.Join(wantUnknown, "\n") {
		t.Fatalf("unknown effort fallback = %#v, want %#v", unknown, wantUnknown)
	}
}

func TestHostPresentationEffortSuffixRecognitionBoundary(t *testing.T) {
	tests := []struct {
		raw        string
		wantStem   string
		wantEffort bool
		wantRank   int
	}{
		{raw: "model-extra-low", wantStem: "model", wantEffort: true, wantRank: 0},
		{raw: "model-low", wantStem: "model", wantEffort: true, wantRank: 1},
		{raw: "model-ultracode", wantStem: "model", wantEffort: true, wantRank: 7},
		{raw: "model-extra-high", wantStem: "model-extra-high"},
		{raw: "model-minimal", wantStem: "model-minimal"},
		{raw: "model-none", wantStem: "model-none"},
		{raw: "model-auto", wantStem: "model-auto"},
		{raw: "model-High", wantStem: "model-High"},
		{raw: "model-high-extra", wantStem: "model-high-extra"},
		{raw: "-high", wantStem: "-high"},
	}
	for _, test := range tests {
		got := newHostPresentationKey(test.raw)
		if got.stem != test.wantStem || got.raw != test.raw ||
			got.effort != test.wantEffort || got.effortRank != test.wantRank {
			t.Fatalf("presentation key for %q = %#v", test.raw, got)
		}
	}
}

func TestCompareHostModelPresentationTotalOrderLaws(t *testing.T) {
	values := []string{
		"model",
		"model-low",
		"model-medium",
		"model-high",
		"model-extra-high",
		"model-ki",
		"model-3.7",
		"model-3.07",
		"model-3.10",
		"model-99999999999999999999999999999999999999999999999999",
		"model-100000000000000000000000000000000000000000000000000",
	}
	ids := make([]HostModelID, len(values))
	for index, value := range values {
		ids[index] = mustHostModelID(t, value)
	}
	for left := range ids {
		if CompareHostModelPresentation(ids[left], ids[left]) != 0 {
			t.Fatalf("comparator not reflexive for %q", values[left])
		}
		for right := range ids {
			forward := CompareHostModelPresentation(ids[left], ids[right])
			reverse := CompareHostModelPresentation(ids[right], ids[left])
			if sign(forward) != -sign(reverse) || left != right && forward == 0 {
				t.Fatalf("comparator not antisymmetric/total for %q/%q: %d/%d", values[left], values[right], forward, reverse)
			}
			for third := range ids {
				if forward <= 0 && CompareHostModelPresentation(ids[right], ids[third]) <= 0 &&
					CompareHostModelPresentation(ids[left], ids[third]) > 0 {
					t.Fatalf("comparator not transitive for %q/%q/%q", values[left], values[right], values[third])
				}
			}
		}
	}
}

func mustHostModelID(t *testing.T, value string) HostModelID {
	t.Helper()
	id, err := ParseHostModelID(value)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func sign(value int) int {
	switch {
	case value < 0:
		return -1
	case value > 0:
		return 1
	default:
		return 0
	}
}

func mustVariant(t *testing.T, suffix string, capabilities []Capability) ServingVariant {
	t.Helper()
	variant, err := NewServingVariant(variantInput(t, suffix, capabilities))
	if err != nil {
		t.Fatal(err)
	}
	return variant
}

func variantInput(t *testing.T, suffix string, capabilities []Capability) ServingVariantInput {
	t.Helper()
	host, _ := ParseHostModelID("host-" + suffix)
	provider, _ := ParseProviderModelID("provider-" + suffix)
	execution, _ := ParseUpstreamExecutionModelID("execution-" + suffix)
	family, _ := ParseFamilyID("family-" + suffix)
	return ServingVariantInput{
		HostModelID: host, ProviderModelID: provider, UpstreamExecutionModelID: execution,
		FamilyID: family, DisplayName: AbsentDisplayName(), Capabilities: capabilities,
		ContextTokenLimit: AbsentTokenLimit(), OutputTokenLimit: AbsentTokenLimit(), Freshness: FreshnessFresh,
	}
}
