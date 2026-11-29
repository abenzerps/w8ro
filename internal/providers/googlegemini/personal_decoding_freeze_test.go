package googlegemini

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/models"
)

// personalDiscoveryGoldenLines projects decoded Personal serving variants into a
// deterministic, secret-free golden form so that behaviour-preserving refactors
// of the shared bounded parser can be proven byte-for-byte.
func personalDiscoveryGoldenLines(t testing.TB, variants models.ServingVariants) []string {
	t.Helper()
	lines := make([]string, 0, variants.Len())
	for _, variant := range variants.Values() {
		display := "absent"
		if value, present := variant.DisplayName().Value(); present {
			display = value
		}
		contextLimit := "absent"
		if value, present := variant.ContextTokenLimit().Value(); present {
			contextLimit = fmt.Sprintf("%d", value)
		}
		outputLimit := "absent"
		if value, present := variant.OutputTokenLimit().Value(); present {
			outputLimit = fmt.Sprintf("%d", value)
		}
		lines = append(lines, fmt.Sprintf(
			"host=%s provider=%s upstream=%s family=%s display=%s context=%s output=%s caps=%v freshness=%v",
			variant.HostModelID(), variant.ProviderModelID(), variant.UpstreamExecutionModelID(),
			variant.FamilyID(), display, contextLimit, outputLimit,
			variant.Capabilities(), variant.Freshness(),
		))
	}
	return lines
}

func personalDiscoveryGoldenFixture(t testing.TB) []byte {
	t.Helper()
	payload := []byte(`{"models":{` +
		`"gemini-3.7-flash":{"displayName":"Gemini 3.7 Flash","maxTokens":1048576,"maxOutputTokens":65536,` +
		`"supportsImages":true,"supportsThinking":true,"thinkingBudget":24576,"modelProvider":"MODEL_PROVIDER_GOOGLE"},` +
		`"claude-opus-4-6":{"displayName":"Claude Opus 4.6","maxTokens":200000,"maxOutputTokens":32000,` +
		`"apiProvider":"API_PROVIDER_ANTHROPIC"},` +
		`"gpt-oss-120b":{"maxTokens":131072,"apiProvider":"API_PROVIDER_OPENAI"},` +
		`"broken-entry":"not-an-object"` +
		`}}`)
	return withPersonalAgentSelector(t, payload, "gemini-3.7-flash", "claude-opus-4-6", "gpt-oss-120b")
}

// TestPersonalDiscoveryDecodeGoldenSnapshot freezes the exact ordered Personal
// model projection and the bounded diagnostics snapshot produced by the current
// discovery decoder. Family values follow the accepted provider-field mapping;
// every other field is a characterization guard that must stay byte-exact.
func TestPersonalDiscoveryDecodeGoldenSnapshot(t *testing.T) {
	payload := personalDiscoveryGoldenFixture(t)
	variants, diagnostics, err := decodePersonalModelsWithDiagnostics(payload)
	if err != nil {
		t.Fatalf("golden Personal discovery fixture rejected: %v", err)
	}
	got := personalDiscoveryGoldenLines(t, variants)
	want := []string{
		"host=claude-opus-4-6 provider=claude-opus-4-6 upstream=claude-opus-4-6 family=other display=Claude Opus 4.6 context=200000 output=32000 caps=[text] freshness=fresh",
		"host=gemini-3.7-flash provider=gemini-3.7-flash upstream=gemini-3.7-flash family=gemini display=Gemini 3.7 Flash context=1048576 output=65536 caps=[image_input text thinking] freshness=fresh",
		"host=gpt-oss-120b provider=gpt-oss-120b upstream=gpt-oss-120b family=other display=absent context=131072 output=absent caps=[text] freshness=fresh",
	}
	if len(got) != len(want) {
		t.Fatalf("golden line count = %d, want %d\ngot:\n%s", len(got), len(want), strings.Join(got, "\n"))
	}
	for index := range want {
		if got[index] != want[index] {
			t.Fatalf("golden line %d =\n%s\nwant\n%s", index, got[index], want[index])
		}
	}

	gotDiagnostics := fmt.Sprintf(
		"bytes=%d seen=%d skipped=%d notObject=%d invalidFacts=%d invalidIdentity=%d selectorIDs=%d selectorExcluded=%d reason=%s valid=%t",
		diagnostics.ResponseBytes(), diagnostics.EntriesSeen(), diagnostics.EntriesSkipped(),
		diagnostics.EntryNotObjectCount(), diagnostics.InvalidFactsCount(), diagnostics.InvalidIdentityCount(),
		diagnostics.SelectorIDsCount(), diagnostics.SelectorExcludedCount(),
		diagnostics.FailureReason(), diagnostics.Valid(),
	)
	wantDiagnostics := "bytes=602 seen=4 skipped=1 notObject=1 invalidFacts=0 invalidIdentity=0 " +
		"selectorIDs=3 selectorExcluded=0 reason=none valid=true"
	if gotDiagnostics != wantDiagnostics {
		t.Fatalf("golden diagnostics =\n%s\nwant\n%s", gotDiagnostics, wantDiagnostics)
	}

	repeat, repeatDiagnostics, repeatErr := decodePersonalModelsWithDiagnostics(payload)
	if repeatErr != nil || !variants.Equal(repeat) || repeatDiagnostics != diagnostics {
		t.Fatal("Personal discovery decode is not deterministic for identical input")
	}
}

// TestPersonalDiscoveryProjectDecodeGolden freezes the Personal project lookup
// decoder, which shares the Personal/internal Google Cloud project validator.
func TestPersonalDiscoveryProjectDecodeGolden(t *testing.T) {
	project, err := decodePersonalProject([]byte(
		`{"cloudaicompanionProject":"sentinel-personal-project","unknownFact":{"nested":[1,2]}}`,
	))
	if err != nil || string(project) != "sentinel-personal-project" {
		t.Fatalf("Personal project decode = %q err=%v", string(project), err)
	}
	for _, invalid := range []string{
		`{"cloudaicompanionProject":""}`,
		`{"cloudaicompanionProject":"UPPER-CASE"}`,
		`{"cloudaicompanionProject":"x"}`,
		`{"cloudaicompanionProject":"sentinel","cloudaicompanionProject":"duplicate"}`,
		`{"unrelated":"value"}`,
	} {
		if value, err := decodePersonalProject([]byte(invalid)); err == nil || value != nil {
			t.Fatalf("Personal project decode accepted %q", invalid)
		}
	}
}

// TestPersonalDecodingBoundConstantsRemainExact pins the exact bound values that
// the Personal discovery and Personal quota decoders depend on. The shared bounded
// parser may later move to a provider-neutral file; these values must survive that
// move unchanged. Token ceilings are proven separately through entry-point
// behaviour so no shared parser identifier is pinned here.
func TestPersonalDecodingBoundConstantsRemainExact(t *testing.T) {
	for _, test := range []struct {
		name string
		got  int
		want int
	}{
		{name: "discovery response bytes", got: maxModelDiscoveryResponseBytes, want: 1 << 20},
		{name: "discovery json tokens", got: maxPersonalDiscoveryJSONTokens, want: 262_144},
		{name: "discovery top level fields", got: maxPersonalDiscoveryTopLevelFields, want: 4_096},
		{name: "discovery json depth", got: maxPersonalDiscoveryJSONDepth, want: 64},
		{name: "discovery model members", got: maxPersonalModelMembers, want: 16_384},
		{name: "discovery model fields", got: maxPersonalModelFields, want: 256},
		{name: "discovery display name bytes", got: maxPersonalGeminiDisplayNameBytes, want: 256},
		{name: "quota groups", got: maxPersonalQuotaGroups, want: 64},
		{name: "quota buckets", got: maxPersonalQuotaBuckets, want: 16_384},
		{name: "quota fields", got: maxPersonalQuotaFields, want: 64},
		{name: "quota output rows", got: maxPersonalQuotaRows, want: 64},
	} {
		if test.got != test.want {
			t.Fatalf("%s bound = %d, want %d", test.name, test.got, test.want)
		}
	}
}

// personalQuotaTokenPayload builds a quota response whose parsed token count is
// exact and observable: the decoder charges 7 structural tokens for the response,
// group and bucket containers, 6 tokens for every fully specified bucket and 1
// token for every tolerated unknown top-level key.
func personalQuotaTokenPayload(t testing.TB, buckets, ignoredKeys int) []byte {
	t.Helper()
	var builder strings.Builder
	builder.WriteByte('{')
	for index := 0; index < ignoredKeys; index++ {
		fmt.Fprintf(&builder, `"ignored%d":0,`, index)
	}
	builder.WriteString(`"groups":[{"buckets":[`)
	for index := 0; index < buckets; index++ {
		if index > 0 {
			builder.WriteByte(',')
		}
		builder.WriteString(`{"bucketId":"gemini-pro","disabled":true}`)
	}
	builder.WriteString(`]}]}`)
	return []byte(builder.String())
}

func personalQuotaPayloadTokens(buckets, ignoredKeys int) int {
	const structuralTokens = 7
	const tokensPerBucket = 6
	return structuralTokens + tokensPerBucket*buckets + ignoredKeys
}

// TestPersonalQuotaTokenCeilingBoundary proves through the Personal quota entry
// point that exactly 32768 parsed tokens are accepted and 32769 are refused.
func TestPersonalQuotaTokenCeilingBoundary(t *testing.T) {
	const quotaTokenCeiling = 32_768
	const buckets = 5_460
	if buckets >= maxPersonalQuotaBuckets {
		t.Fatalf("quota token fixture exceeds the Personal bucket cap: %d", buckets)
	}
	if personalQuotaPayloadTokens(buckets, 1) != quotaTokenCeiling ||
		personalQuotaPayloadTokens(buckets, 2) != quotaTokenCeiling+1 {
		t.Fatalf(
			"quota token fixture arithmetic drifted: at=%d over=%d",
			personalQuotaPayloadTokens(buckets, 1), personalQuotaPayloadTokens(buckets, 2),
		)
	}

	atCeiling := personalQuotaTokenPayload(t, buckets, 1)
	if len(atCeiling) > maxModelDiscoveryResponseBytes {
		t.Fatalf("quota token fixture exceeded the response byte bound: %d", len(atCeiling))
	}
	rows, diagnostics, err := decodePersonalQuotaWithDiagnostics(atCeiling)
	if err != nil {
		t.Fatalf("quota payload at exactly %d tokens was rejected: %v", quotaTokenCeiling, err)
	}
	if len(rows) != 0 || diagnostics.BucketsSeen() != buckets ||
		diagnostics.InvalidBucketCount() != 0 || !diagnostics.AuthoritativeEmpty() {
		t.Fatalf("quota ceiling diagnostics = %#v rows=%d", diagnostics, len(rows))
	}

	overCeiling := personalQuotaTokenPayload(t, buckets, 2)
	if _, _, err := decodePersonalQuotaWithDiagnostics(overCeiling); !errors.Is(err, app.ErrQuotaUnavailable) {
		t.Fatalf("quota payload at %d tokens was accepted: %v", quotaTokenCeiling+1, err)
	}
}

// TestPersonalDiscoveryToleratesMoreTokensThanQuota proves behaviourally that the
// Personal discovery ceiling is strictly higher than the Personal quota ceiling:
// discovery accepts a response that charges far more parsed tokens than the exact
// quota ceiling refuses.
func TestPersonalDiscoveryToleratesMoreTokensThanQuota(t *testing.T) {
	const quotaTokenCeiling = 32_768
	const entries = 4_000
	const unknownFieldsPerEntry = 10
	lowerBoundTokens := entries * (2 + unknownFieldsPerEntry)
	if lowerBoundTokens <= quotaTokenCeiling+1 {
		t.Fatalf("discovery separation fixture is too small: %d", lowerBoundTokens)
	}

	var builder strings.Builder
	builder.WriteString(`{"models":{"gemini-keeper":{"maxTokens":1024,"modelProvider":"MODEL_PROVIDER_GOOGLE"}`)
	for index := 0; index < entries; index++ {
		fmt.Fprintf(&builder, `,"chat_skipped-%05d":{`, index)
		for field := 0; field < unknownFieldsPerEntry; field++ {
			if field > 0 {
				builder.WriteByte(',')
			}
			fmt.Fprintf(&builder, `"u%02d":0`, field)
		}
		builder.WriteByte('}')
	}
	builder.WriteString(`}}`)
	payload := withPersonalAgentSelector(t, []byte(builder.String()), "gemini-keeper")
	if len(payload) > maxModelDiscoveryResponseBytes {
		t.Fatalf("discovery separation fixture exceeded the response byte bound: %d", len(payload))
	}

	variants, diagnostics, err := decodePersonalModelsWithDiagnostics(payload)
	if err != nil || variants.Len() != 1 || diagnostics.EntriesSkipped() != entries {
		t.Fatalf(
			"discovery rejected a payload of at least %d tokens: len=%d skipped=%d reason=%s err=%v",
			lowerBoundTokens, variants.Len(), diagnostics.EntriesSkipped(), diagnostics.FailureReason(), err,
		)
	}
}

// TestPersonalQuotaResponseByteBoundary pins the quota response byte bound and the
// shared string-byte accounting budget at exactly 1<<20.
func TestPersonalQuotaResponseByteBoundary(t *testing.T) {
	base := `{"groups":[{"buckets":[{"bucketId":"gemini-pro","remainingFraction":0.5}]}]}`
	padding := maxModelDiscoveryResponseBytes - len(base)
	if padding <= 0 {
		t.Fatal("quota byte boundary fixture is not constructible")
	}
	payload := []byte(base + strings.Repeat(" ", padding))
	if len(payload) != maxModelDiscoveryResponseBytes {
		t.Fatalf("quota byte boundary fixture = %d bytes", len(payload))
	}
	rows, diagnostics, err := decodePersonalQuotaWithDiagnostics(payload)
	if err != nil {
		t.Fatalf("quota payload at the exact byte bound was rejected: %v", err)
	}
	if len(rows) != 1 || diagnostics.ResponseBytes() != maxModelDiscoveryResponseBytes {
		t.Fatalf("quota byte boundary result rows=%d diagnostics=%#v", len(rows), diagnostics)
	}

	over := []byte(base + strings.Repeat(" ", padding+1))
	if _, _, err := decodePersonalQuotaWithDiagnostics(over); !errors.Is(err, app.ErrQuotaUnavailable) {
		t.Fatalf("quota payload one byte over the bound was accepted: %v", err)
	}
}

// TestPersonalQuotaOpaqueStringSemanticBounds pins the domain bounds at the
// provider entry point without introducing an allowlist for opaque values.
func TestPersonalQuotaOpaqueStringSemanticBounds(t *testing.T) {
	tests := []struct {
		name                     string
		limit                    int
		invalidMetadataTolerated bool
		build                    func(string) []byte
	}{
		{
			name: "bucket id", limit: 256,
			build: func(value string) []byte {
				return []byte(`{"groups":[{"buckets":[{"bucketId":"` + value + `","remainingFraction":0.5}]}]}`)
			},
		},
		{
			name: "window", limit: 64,
			build: func(value string) []byte {
				return []byte(`{"groups":[{"buckets":[{"bucketId":"opaque","window":"` + value + `","remainingFraction":0.5}]}]}`)
			},
		},
		{
			name: "group label", limit: 256, invalidMetadataTolerated: true,
			build: func(value string) []byte {
				return []byte(`{"groups":[{"displayName":"` + value + `","buckets":[{"bucketId":"opaque","remainingFraction":0.5}]}]}`)
			},
		},
		{
			name: "bucket label", limit: 256,
			build: func(value string) []byte {
				return []byte(`{"groups":[{"buckets":[{"bucketId":"opaque","displayName":"` + value + `","remainingFraction":0.5}]}]}`)
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			rows, diagnostics, err := decodePersonalQuotaWithDiagnostics(
				test.build(strings.Repeat("u", test.limit)),
			)
			if err != nil || len(rows) != 1 || diagnostics.AuthoritativeEmpty() {
				t.Fatalf("exact bound rows=%d diagnostics=%#v err=%v", len(rows), diagnostics, err)
			}
			overRows, overDiagnostics, overErr := decodePersonalQuotaWithDiagnostics(
				test.build(strings.Repeat("u", test.limit+1)),
			)
			if test.invalidMetadataTolerated {
				if overErr != nil || len(overRows) != 1 || overRows[0].GroupLabel != nil ||
					overDiagnostics.InvalidGroupCount() != 1 || overDiagnostics.AuthoritativeEmpty() {
					t.Fatalf("over bound rows=%#v diagnostics=%#v err=%v", overRows, overDiagnostics, overErr)
				}
				return
			}
			if !errors.Is(overErr, app.ErrQuotaUnavailable) || overDiagnostics.AuthoritativeEmpty() {
				t.Fatalf("over bound diagnostics=%#v err=%v", overDiagnostics, overErr)
			}
		})
	}
}
