package googlegemini

import (
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
)

func TestDecodePersonalQuotaOwnerPayloadPreservesEveryBucketAndItsFacts(t *testing.T) {
	input := []byte(`{
		"description":"provider presentation metadata",
		"groups":[
			{
				"displayName":"Gemini models",
				"buckets":[
					{"bucketId":"gemini-weekly","displayName":"Gemini weekly","window":"weekly","remainingFraction":0.75,"resetTime":"2026-08-09T12:00:00Z","description":"weekly owner fact"},
					{"bucketId":"gemini-5h","displayName":"Gemini five hour","window":"5h","remainingFraction":0.5,"resetTime":"2026-08-02T14:00:00+03:00"}
				]
			},
			{
				"displayName":"Third-party models",
				"buckets":[
					{"bucketId":"3p-weekly","displayName":"Third-party weekly","window":"weekly","remainingFraction":0.25,"resetTime":"2026-08-10T12:00:00Z","description":"weekly owner fact"},
					{"bucketId":"3p-5h","displayName":"Third-party five hour","window":"5h","remainingFraction":0.125,"resetTime":"2026-08-02T16:00:00Z"}
				]
			}
		]
	}`)

	rows, diagnostics, err := decodePersonalQuotaWithDiagnostics(input)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 4 {
		t.Fatalf("rows=%v", rows)
	}
	want := []struct {
		bucketID, window, groupLabel, bucketLabel, resetAt string
		remaining                                          int64
		groupOrdinal                                       uint16
	}{
		{"3p-5h", "5h", "Third-party models", "Third-party five hour", "2026-08-02T16:00:00Z", 125_000, 1},
		{"3p-weekly", "weekly", "Third-party models", "Third-party weekly", "2026-08-10T12:00:00Z", 250_000, 1},
		{"gemini-5h", "5h", "Gemini models", "Gemini five hour", "2026-08-02T11:00:00Z", 500_000, 0},
		{"gemini-weekly", "weekly", "Gemini models", "Gemini weekly", "2026-08-09T12:00:00Z", 750_000, 0},
	}
	for index, expected := range want {
		row := rows[index]
		if row.BucketID.String() != expected.bucketID || row.Window == nil ||
			row.Window.String() != expected.window || row.GroupLabel == nil ||
			row.GroupLabel.String() != expected.groupLabel || row.BucketLabel == nil ||
			row.BucketLabel.String() != expected.bucketLabel || row.RemainingMicros == nil ||
			*row.RemainingMicros != expected.remaining || row.ResetAt == nil ||
			row.ResetAt.String() != expected.resetAt || row.GroupOrdinal == nil ||
			*row.GroupOrdinal != expected.groupOrdinal {
			t.Fatalf("row[%d]=%#v", index, row)
		}
	}
	if !diagnostics.Valid() ||
		diagnostics.ResponseBytes() != len(input) ||
		diagnostics.GroupsSeen() != 2 ||
		diagnostics.InvalidGroupCount() != 0 ||
		diagnostics.BucketsSeen() != 4 ||
		diagnostics.InvalidBucketCount() != 0 ||
		diagnostics.DisabledBucketCount() != 0 ||
		diagnostics.AuthoritativeEmpty() {
		t.Fatalf("diagnostics=%#v", diagnostics)
	}
}

func TestDecodePersonalQuotaAuthoritativeEmptyIsExplicit(t *testing.T) {
	for _, test := range []struct {
		name  string
		input string
	}{
		{name: "empty groups", input: `{"groups":[]}`},
		{name: "empty buckets", input: `{"groups":[{"buckets":[]}]}`},
		{
			name:  "all valid buckets disabled",
			input: `{"groups":[{"buckets":[{"bucketId":"gemini-disabled","disabled":true}]}]}`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			rows, diagnostics, err := decodePersonalQuotaWithDiagnostics([]byte(test.input))
			if err != nil {
				t.Fatal(err)
			}
			if rows == nil || len(rows) != 0 {
				t.Fatalf("rows=%v", rows)
			}
			if !diagnostics.Valid() || !diagnostics.AuthoritativeEmpty() {
				t.Fatalf("diagnostics=%#v", diagnostics)
			}
		})
	}
}

func TestDecodePersonalQuotaUnexplainedInvalidSchemaIsUnavailable(t *testing.T) {
	for _, test := range []struct {
		name  string
		input string
	}{
		{name: "groups missing", input: `{"description":"missing"}`},
		{name: "groups null", input: `{"groups":null}`},
		{name: "groups wrong type", input: `{"groups":{}}`},
		{name: "buckets missing", input: `{"groups":[{"displayName":"missing"}]}`},
		{name: "buckets null", input: `{"groups":[{"buckets":null}]}`},
		{name: "all bucket entries invalid", input: `{"groups":[{"buckets":[null,{}]}]}`},
		{
			name:  "invalid quota facts",
			input: `{"groups":[{"buckets":[{"bucketId":"gemini-pro","remainingFraction":1.1}]}]}`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			rows, diagnostics, err := decodePersonalQuotaWithDiagnostics([]byte(test.input))
			if !errors.Is(err, app.ErrQuotaUnavailable) {
				t.Fatalf("err=%v", err)
			}
			if rows != nil {
				t.Fatalf("rows=%v", rows)
			}
			if !diagnostics.Valid() || diagnostics.AuthoritativeEmpty() {
				t.Fatalf("diagnostics=%#v", diagnostics)
			}
		})
	}
}

func TestDecodePersonalQuotaToleratesInvalidSiblingGroup(t *testing.T) {
	rows, diagnostics, err := decodePersonalQuotaWithDiagnostics([]byte(
		`{"groups":[{},{"buckets":[{"bucketId":"gemini-pro","remainingFraction":0.125}]}]}`,
	))
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 ||
		rows[0].BucketID.String() != "gemini-pro" ||
		rows[0].GroupOrdinal == nil || *rows[0].GroupOrdinal != 1 ||
		rows[0].RemainingMicros == nil ||
		*rows[0].RemainingMicros != 125_000 {
		t.Fatalf("rows=%v", rows)
	}
	if diagnostics.InvalidGroupCount() != 1 ||
		diagnostics.InvalidBucketCount() != 0 ||
		diagnostics.AuthoritativeEmpty() {
		t.Fatalf("diagnostics=%#v", diagnostics)
	}
}

func TestDecodePersonalQuotaGroupOrdinalsFollowPayloadPosition(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  map[string]uint16
	}{
		{
			name: "added groups different bucket counts and absent label",
			input: `{"groups":[` +
				`{"displayName":"Alpha","buckets":[{"bucketId":"alpha-weekly","remainingFraction":0.5}]},` +
				`{},` +
				`{"buckets":[{"bucketId":"unlabeled-5h","remainingFraction":0.4},{"bucketId":"unlabeled-weekly","remainingFraction":0.3}]}` +
				`]}`,
			want: map[string]uint16{
				"alpha-weekly": 0, "unlabeled-5h": 2, "unlabeled-weekly": 2,
			},
		},
		{
			name: "groups reordered",
			input: `{"groups":[` +
				`{"displayName":"Beta","buckets":[{"bucketId":"beta-weekly","remainingFraction":0.5}]},` +
				`{"displayName":"Alpha","buckets":[{"bucketId":"alpha-weekly","remainingFraction":0.5}]}` +
				`]}`,
			want: map[string]uint16{"beta-weekly": 0, "alpha-weekly": 1},
		},
		{
			name:  "single group",
			input: `{"groups":[{"displayName":"Only","buckets":[{"bucketId":"only-daily","remainingFraction":0.5}]}]}`,
			want:  map[string]uint16{"only-daily": 0},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			rows, _, err := decodePersonalQuotaWithDiagnostics([]byte(test.input))
			if err != nil || len(rows) != len(test.want) {
				t.Fatalf("rows=%#v err=%v", rows, err)
			}
			for _, row := range rows {
				ordinal, present := test.want[row.BucketID.String()]
				if !present || row.GroupOrdinal == nil || *row.GroupOrdinal != ordinal {
					t.Fatalf("row=%#v want=%#v", row, test.want)
				}
				if strings.HasPrefix(row.BucketID.String(), "unlabeled-") && row.GroupLabel != nil {
					t.Fatalf("absent group label was synthesized: %#v", row)
				}
			}
		})
	}
}

func TestDecodePersonalQuotaConflictingOrdinalForSameGroupLabelFailsClosed(t *testing.T) {
	rows, diagnostics, err := decodePersonalQuotaWithDiagnostics([]byte(
		`{"groups":[` +
			`{"displayName":"Repeated","buckets":[{"bucketId":"daily","remainingFraction":0.5}]},` +
			`{"displayName":"Repeated","buckets":[{"bucketId":"weekly","remainingFraction":0.4}]}` +
			`]}`,
	))
	if !errors.Is(err, app.ErrQuotaUnavailable) || rows != nil || diagnostics.AuthoritativeEmpty() {
		t.Fatalf("rows=%#v diagnostics=%#v err=%v", rows, diagnostics, err)
	}
}

func TestDecodePersonalQuotaInvalidSiblingDoesNotDropValidBucket(t *testing.T) {
	rows, diagnostics, err := decodePersonalQuotaWithDiagnostics([]byte(
		`{"groups":[{"displayName":"opaque group","buckets":[` +
			`{"bucketId":"invalid-window","window":" bad","remainingFraction":0.75},` +
			`{"bucketId":"daily-valid","displayName":"Daily valid","window":"daily","remainingFraction":0.25}` +
			`]}]}`,
	))
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].BucketID.String() != "daily-valid" ||
		rows[0].Window == nil || rows[0].Window.String() != "daily" ||
		rows[0].RemainingMicros == nil || *rows[0].RemainingMicros != 250_000 {
		t.Fatalf("rows=%#v", rows)
	}
	if diagnostics.InvalidBucketCount() != 1 || diagnostics.AuthoritativeEmpty() {
		t.Fatalf("diagnostics=%#v", diagnostics)
	}
}

func TestDecodePersonalQuotaDuplicateBucketIdentityFailsClosed(t *testing.T) {
	rows, diagnostics, err := decodePersonalQuotaWithDiagnostics([]byte(
		`{"groups":[{"buckets":[` +
			`{"bucketId":"same-bucket","window":"daily","remainingFraction":0.75},` +
			`{"bucketId":"same-bucket","window":"monthly","remainingFraction":0.25}` +
			`]}]}`,
	))
	if !errors.Is(err, app.ErrQuotaUnavailable) || rows != nil || diagnostics.AuthoritativeEmpty() {
		t.Fatalf("rows=%#v diagnostics=%#v err=%v", rows, diagnostics, err)
	}
}

func TestDecodePersonalQuotaExact64AcceptedAnd65thValidBucketRejectedWithoutTruncation(t *testing.T) {
	rows, diagnostics, err := decodePersonalQuotaWithDiagnostics(
		personalQuotaValidBucketsPayload(64),
	)
	if err != nil || len(rows) != 64 || diagnostics.BucketsSeen() != 64 ||
		diagnostics.InvalidBucketCount() != 0 || diagnostics.AuthoritativeEmpty() {
		t.Fatalf("exact 64 result rows=%d diagnostics=%#v err=%v", len(rows), diagnostics, err)
	}
	for index, row := range rows {
		want := "bucket-"
		if index < 10 {
			want += "0"
		}
		want += strconv.Itoa(index)
		if row.BucketID.String() != want {
			t.Fatalf("row[%d] bucket=%q, want %q", index, row.BucketID, want)
		}
	}

	rows, diagnostics, err = decodePersonalQuotaWithDiagnostics(
		personalQuotaValidBucketsPayload(65),
	)
	if !errors.Is(err, app.ErrQuotaUnavailable) || rows != nil ||
		diagnostics.BucketsSeen() != 65 ||
		diagnostics.InvalidBucketCount() != 0 || diagnostics.AuthoritativeEmpty() {
		t.Fatalf("65th bucket result rows=%#v diagnostics=%#v err=%v", rows, diagnostics, err)
	}
}

func personalQuotaValidBucketsPayload(count int) []byte {
	var payload strings.Builder
	payload.WriteString(`{"groups":[{"displayName":"All buckets","buckets":[`)
	for index := 0; index < count; index++ {
		if index > 0 {
			payload.WriteByte(',')
		}
		payload.WriteString(`{"bucketId":"bucket-`)
		if index < 10 {
			payload.WriteByte('0')
		}
		payload.WriteString(strconv.Itoa(index))
		payload.WriteString(`","window":"daily","remainingFraction":0.5}`)
	}
	payload.WriteString(`]}]}`)
	return []byte(payload.String())
}

func decodePersonalQuota(input []byte) ([]app.QuotaBucketRow, error) {
	rows, _, err := decodePersonalQuotaWithDiagnostics(input)
	return rows, err
}
