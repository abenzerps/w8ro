package quota_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/core/models"
	"github.com/abenzerps/w8ro/internal/quota"
)

func TestStrictDecodeQuota_Valid(t *testing.T) {
	jsonInput := `{
  "schema_version": 3,
  "revision": 1,
  "owners": [
    {
      "provider_id": "google-gemini",
      "account_id": "acct_test",
      "credential_generation": 1,
      "captured_at": "2026-07-25T20:00:00Z",
      "freshness": "fresh",
      "buckets": [
        {
          "bucket_id": "gemini-flash",
          "window": "daily",
          "group_label": "Gemini \"group\"",
          "group_ordinal": 1,
          "bucket_label": "Flash daily",
          "remaining_micros": 1000000,
          "reset_at": "2026-07-26T00:00:00Z"
        }
      ]
    }
  ]
}`

	snap, err := quota.StrictDecodeQuota([]byte(jsonInput))
	if err != nil {
		t.Fatalf("unexpected error decoding valid quota JSON: %v", err)
	}

	if snap.Revision != 1 {
		t.Errorf("expected revision 1, got %d", snap.Revision)
	}
	if len(snap.Owners) != 1 {
		t.Fatalf("expected 1 owner, got %d", len(snap.Owners))
	}
	env := snap.Owners[0]
	if env.ProviderID.String() != "google-gemini" || env.AccountID.String() != "acct_test" {
		t.Errorf("unexpected owner: %s / %s", env.ProviderID, env.AccountID)
	}
	if len(env.Buckets) != 1 {
		t.Fatalf("expected 1 bucket, got %d", len(env.Buckets))
	}
	bucket := env.Buckets[0]
	if bucket.BucketID.String() != "gemini-flash" || bucket.Window == nil ||
		bucket.Window.String() != "daily" || bucket.GroupLabel == nil ||
		bucket.GroupLabel.String() != `Gemini "group"` || bucket.GroupOrdinal == nil ||
		*bucket.GroupOrdinal != 1 || bucket.BucketLabel == nil ||
		bucket.BucketLabel.String() != "Flash daily" {
		t.Errorf("unexpected bucket metadata: %#v", bucket)
	}
	if bucket.RemainingMicros == nil || *bucket.RemainingMicros != 1000000 {
		t.Errorf("unexpected remaining_micros: %v", bucket.RemainingMicros)
	}
}

func TestStrictDecodeQuota_InvalidInputs(t *testing.T) {
	t.Run("empty bytes", func(t *testing.T) {
		_, err := quota.StrictDecodeQuota([]byte{})
		if err == nil {
			t.Fatal("expected error for empty bytes")
		}
	})

	t.Run("unsupported schema version", func(t *testing.T) {
		jsonInput := `{"schema_version": 4, "revision": 1, "owners": []}`
		_, err := quota.StrictDecodeQuota([]byte(jsonInput))
		if err == nil {
			t.Fatal("expected error for unsupported schema version")
		}
	})

	t.Run("known v1 is not decoded as v3", func(t *testing.T) {
		jsonInput := `{"schema_version": 1, "revision": 1, "owners": []}`
		if _, err := quota.StrictDecodeQuota([]byte(jsonInput)); err == nil {
			t.Fatal("expected strict v3 decoder to reject known v1")
		}
	})

	t.Run("known v2 is not decoded as v3", func(t *testing.T) {
		jsonInput := `{"schema_version": 2, "revision": 1, "owners": []}`
		if _, err := quota.StrictDecodeQuota([]byte(jsonInput)); err == nil {
			t.Fatal("expected strict v3 decoder to reject known v2")
		}
	})

	t.Run("revision zero", func(t *testing.T) {
		jsonInput := `{"schema_version": 3, "revision": 0, "owners": []}`
		_, err := quota.StrictDecodeQuota([]byte(jsonInput))
		if err == nil {
			t.Fatal("expected error for revision 0")
		}
	})

	t.Run("legacy flat snapshots field rejected", func(t *testing.T) {
		jsonInput := `{"schema_version": 3, "revision": 1, "snapshots": [], "owners": []}`
		_, err := quota.StrictDecodeQuota([]byte(jsonInput))
		if err == nil {
			t.Fatal("expected error for unknown field 'snapshots'")
		}
	})

	t.Run("both remaining_micros and reset_at null", func(t *testing.T) {
		jsonInput := `{
  "schema_version": 3,
  "revision": 1,
  "owners": [
    {
      "provider_id": "google-gemini",
      "account_id": "acct_test",
      "credential_generation": 1,
      "captured_at": "2026-07-25T20:00:00Z",
      "freshness": "fresh",
      "buckets": [
        {
          "bucket_id": "gemini-flash",
          "window": null,
          "group_label": null,
          "group_ordinal": null,
          "bucket_label": null,
          "remaining_micros": null,
          "reset_at": null
        }
      ]
    }
  ]
}`
		_, err := quota.StrictDecodeQuota([]byte(jsonInput))
		if err == nil {
			t.Fatal("expected error when both remaining_micros and reset_at are null")
		}
	})

	t.Run("unordered owners", func(t *testing.T) {
		jsonInput := `{
  "schema_version": 3,
  "revision": 1,
  "owners": [
    {
      "provider_id": "google-gemini",
      "account_id": "acct_z",
      "credential_generation": 1,
      "captured_at": "2026-07-25T20:00:00Z",
      "freshness": "fresh",
      "buckets": []
    },
    {
      "provider_id": "google-gemini",
      "account_id": "acct_a",
      "credential_generation": 1,
      "captured_at": "2026-07-25T20:00:00Z",
      "freshness": "fresh",
      "buckets": []
    }
  ]
}`
		_, err := quota.StrictDecodeQuota([]byte(jsonInput))
		if err == nil {
			t.Fatal("expected error for unordered owners")
		}
	})

	t.Run("trailing data", func(t *testing.T) {
		jsonInput := `{"schema_version": 3, "revision": 1, "owners": []} extra_garbage`
		_, err := quota.StrictDecodeQuota([]byte(jsonInput))
		if err == nil {
			t.Fatal("expected error for trailing data")
		}
	})

	t.Run("missing required nullable group ordinal", func(t *testing.T) {
		jsonInput := `{"schema_version":3,"revision":1,"owners":[{"provider_id":"google-gemini","account_id":"acct_test","credential_generation":1,"captured_at":"2026-07-25T20:00:00Z","freshness":"fresh","buckets":[{"bucket_id":"daily","window":null,"group_label":null,"bucket_label":null,"remaining_micros":1,"reset_at":null}]}]}`
		if _, err := quota.StrictDecodeQuota([]byte(jsonInput)); err == nil {
			t.Fatal("expected missing group_ordinal to fail closed")
		}
	})

	t.Run("group ordinal out of bounds", func(t *testing.T) {
		jsonInput := `{"schema_version":3,"revision":1,"owners":[{"provider_id":"google-gemini","account_id":"acct_test","credential_generation":1,"captured_at":"2026-07-25T20:00:00Z","freshness":"fresh","buckets":[{"bucket_id":"daily","window":null,"group_label":null,"group_ordinal":64,"bucket_label":null,"remaining_micros":1,"reset_at":null}]}]}`
		if _, err := quota.StrictDecodeQuota([]byte(jsonInput)); err == nil {
			t.Fatal("expected out-of-bounds group_ordinal to fail closed")
		}
	})

	t.Run("conflicting ordinal for same group label", func(t *testing.T) {
		jsonInput := `{"schema_version":3,"revision":1,"owners":[{"provider_id":"google-gemini","account_id":"acct_test","credential_generation":1,"captured_at":"2026-07-25T20:00:00Z","freshness":"fresh","buckets":[{"bucket_id":"daily","window":null,"group_label":"Same","group_ordinal":0,"bucket_label":null,"remaining_micros":1,"reset_at":null},{"bucket_id":"weekly","window":null,"group_label":"Same","group_ordinal":1,"bucket_label":null,"remaining_micros":1,"reset_at":null}]}]}`
		if _, err := quota.StrictDecodeQuota([]byte(jsonInput)); err == nil {
			t.Fatal("expected conflicting group_ordinal mapping to fail closed")
		}
	})

	t.Run("missing required nullable bucket fields", func(t *testing.T) {
		fullBucket := map[string]string{
			"bucket_id":        `"daily"`,
			"window":           `null`,
			"group_label":      `null`,
			"group_ordinal":    `null`,
			"bucket_label":     `null`,
			"remaining_micros": `1`,
			"reset_at":         `"2026-07-26T00:00:00Z"`,
		}
		order := []string{"bucket_id", "window", "group_label", "group_ordinal", "bucket_label", "remaining_micros", "reset_at"}
		for _, omit := range []string{"window", "group_label", "group_ordinal", "bucket_label", "remaining_micros", "reset_at"} {
			t.Run("missing "+omit, func(t *testing.T) {
				parts := make([]string, 0, len(order)-1)
				for _, key := range order {
					if key == omit {
						continue
					}
					parts = append(parts, `"`+key+`":`+fullBucket[key])
				}
				doc := `{"schema_version":3,"revision":1,"owners":[{"provider_id":"google-gemini","account_id":"acct_test","credential_generation":1,"captured_at":"2026-07-25T20:00:00Z","freshness":"fresh","buckets":[{` + strings.Join(parts, ",") + `}]}]}`
				if _, err := quota.StrictDecodeQuota([]byte(doc)); err == nil {
					t.Fatalf("expected missing %s to fail closed", omit)
				}
			})
		}
	})

	t.Run("case sensitive field names", func(t *testing.T) {
		validDoc := `{"schema_version":3,"revision":1,"owners":[{"provider_id":"google-gemini","account_id":"acct_test","credential_generation":1,"captured_at":"2026-07-25T20:00:00Z","freshness":"fresh","buckets":[{"bucket_id":"daily","window":null,"group_label":null,"group_ordinal":null,"bucket_label":null,"remaining_micros":1,"reset_at":null}]}]}`
		for _, tc := range []struct {
			name string
			from string
			to   string
		}{
			{"document revision", `"revision":1`, `"Revision":1`},
			{"document owners", `"owners":[`, `"Owners":[`},
			{"owner provider_id", `"provider_id":"google-gemini"`, `"Provider_ID":"google-gemini"`},
			{"bucket bucket_id", `"bucket_id":"daily"`, `"Bucket_ID":"daily"`},
			{"bucket window", `"window":null`, `"Window":null`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				mutated := strings.Replace(validDoc, tc.from, tc.to, 1)
				if _, err := quota.StrictDecodeQuota([]byte(mutated)); err == nil {
					t.Fatalf("expected case variant %s to fail closed", tc.name)
				}
			})
		}
	})

	t.Run("trailing delimiters rejected and whitespace accepted", func(t *testing.T) {
		base := `{"schema_version":3,"revision":1,"owners":[]}`
		for _, suffix := range []string{"]", "}"} {
			if _, err := quota.StrictDecodeQuota([]byte(base + suffix)); err == nil {
				t.Fatalf("expected trailing %q to fail closed", suffix)
			}
		}
		if _, err := quota.StrictDecodeQuota([]byte(base + " \n\t")); err != nil {
			t.Fatalf("expected trailing whitespace to succeed, got %v", err)
		}
	})

	t.Run("raw invalid utf8 bytes rejected", func(t *testing.T) {
		validDoc := `{"schema_version":3,"revision":1,"owners":[{"provider_id":"google-gemini","account_id":"acct_test","credential_generation":1,"captured_at":"2026-07-25T20:00:00Z","freshness":"fresh","buckets":[{"bucket_id":"daily","window":null,"group_label":"Group","group_ordinal":null,"bucket_label":null,"remaining_micros":1,"reset_at":null}]}]}`
		for _, tc := range []struct {
			name string
			from string
			to   string
		}{
			{"bucket_id", `"bucket_id":"daily"`, "\"bucket_id\":\"bad\xffid\""},
			{"group_label", `"group_label":"Group"`, "\"group_label\":\"bad\xfflabel\""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				mutated := strings.Replace(validDoc, tc.from, tc.to, 1)
				if _, err := quota.StrictDecodeQuota([]byte(mutated)); err == nil {
					t.Fatalf("expected raw invalid UTF-8 in %s to fail closed", tc.name)
				}
			})
		}
	})
}

func TestCanonicalEncodeQuota(t *testing.T) {
	pID, _ := accounts.ParseProviderID("google-gemini")
	aID, _ := accounts.ParseAccountID("acct_test")
	gen, _ := accounts.NewGeneration(1)
	ts, _ := accounts.ParseTimestamp("2026-07-25T20:00:00Z")
	bucketID1, _ := models.ParseQuotaBucketID("gemini-flash")
	bucketID2, _ := models.ParseQuotaBucketID("gemini-pro")
	window, _ := models.ParseQuotaWindow("monthly")
	groupLabel, _ := models.ParseQuotaLabel("Group <opaque>")
	bucketLabel, _ := models.ParseQuotaLabel("Pro monthly")

	micros := int64(500000)
	groupOrdinal := uint16(1)
	snap := app.QuotaSnapshot{
		Revision: 2,
		Owners: []app.QuotaOwnerEnvelope{
			{
				ProviderID:           pID,
				AccountID:            aID,
				CredentialGeneration: gen,
				CapturedAt:           ts,
				Freshness:            models.FreshnessFresh,
				Buckets: []app.QuotaBucketRow{
					{
						BucketID: bucketID2, Window: &window, GroupLabel: &groupLabel,
						GroupOrdinal: &groupOrdinal, BucketLabel: &bucketLabel,
						RemainingMicros: &micros,
					},
					{BucketID: bucketID1, RemainingMicros: &micros},
				},
			},
		},
	}

	encoded, err := quota.CanonicalEncodeQuota(snap)
	if err != nil {
		t.Fatalf("unexpected error encoding quota: %v", err)
	}

	// Verify format: ends with single newline, 2-space indentation
	if !bytes.HasSuffix(encoded, []byte("\n")) {
		t.Error("encoded output must end with single newline")
	}
	if strings.Contains(string(encoded), "\t") {
		t.Error("encoded output must not contain tabs")
	}
	if !strings.Contains(string(encoded), `"schema_version": 3`) ||
		!strings.Contains(string(encoded), `"group_ordinal": 1`) ||
		!strings.Contains(string(encoded), `"group_ordinal": null`) ||
		strings.Contains(string(encoded), `"family_id"`) ||
		strings.Contains(string(encoded), `"families"`) {
		t.Fatalf("encoded output is not canonical schema v3: %s", encoded)
	}
	reordered := snap
	reordered.Owners = append([]app.QuotaOwnerEnvelope(nil), snap.Owners...)
	reordered.Owners[0].Buckets = append(
		[]app.QuotaBucketRow(nil),
		snap.Owners[0].Buckets[1],
		snap.Owners[0].Buckets[0],
	)
	reorderedEncoded, err := quota.CanonicalEncodeQuota(reordered)
	if err != nil || !bytes.Equal(encoded, reorderedEncoded) {
		t.Fatalf("canonical encoding depends on input bucket order: equal=%v err=%v", bytes.Equal(encoded, reorderedEncoded), err)
	}

	// Re-decode to ensure round-trip correctness
	decoded, err := quota.StrictDecodeQuota(encoded)
	if err != nil {
		t.Fatalf("failed to re-decode canonical encoded data: %v", err)
	}
	if decoded.Revision != 2 {
		t.Errorf("expected revision 2, got %d", decoded.Revision)
	}
	// Buckets should be sorted (gemini-flash before gemini-pro)
	if len(decoded.Owners[0].Buckets) != 2 {
		t.Fatalf("expected 2 buckets")
	}
	if decoded.Owners[0].Buckets[0].BucketID.String() != "gemini-flash" {
		t.Errorf("expected first bucket to be gemini-flash, got %s", decoded.Owners[0].Buckets[0].BucketID)
	}
}

func TestSentinelLeakage_QuotaErrors(t *testing.T) {
	secretToken := "secret_bearer_token_12345_DO_NOT_LEAK"

	// Construct corrupt JSON embedding secret token
	corruptInput := `{"schema_version": 3, "revision": 1, "owners": "` + secretToken + `"}`

	_, err := quota.StrictDecodeQuota([]byte(corruptInput))
	if err == nil {
		t.Fatal("expected error for corrupt JSON")
	}

	errStr := err.Error()
	if strings.Contains(errStr, secretToken) {
		t.Fatalf("SENTINEL LEAKAGE DETECTED: error string contains secret token: %s", errStr)
	}
}

func TestStrictDecodeFuzzCorpus(t *testing.T) {
	seedCorpus := [][]byte{
		[]byte(`{"schema_version":3,"revision":1,"owners":[]}`),
		[]byte(`{"schema_version":3,"revision":1,"owners":[{"provider_id":"google-gemini","account_id":"acct_test","credential_generation":1,"captured_at":"2026-07-25T20:00:00Z","freshness":"fresh","buckets":[]}]}`),
		[]byte(`{"schema_version":3,"revision":1,"owners":[{"provider_id":"fictional","account_id":"acct_test","credential_generation":1,"captured_at":"2026-07-25T20:00:00Z","freshness":"fresh","buckets":[{"bucket_id":"daily","window":"daily","group_label":"Opaque group","group_ordinal":0,"bucket_label":"Daily bucket","remaining_micros":1,"reset_at":null}]}]}`),
		[]byte(`{"schema_version":2,"revision":1,"owners":[]}`),
		[]byte(`{"schema_version":1,"revision":1,"owners":[]}`),
		[]byte(`{}`),
		[]byte(`null`),
		[]byte(`[1,2,3]`),
		[]byte(strings.Repeat("{", 20)),
		[]byte(strings.Repeat("a", 5*1024*1024)), // > 4 MiB
	}

	for i, seed := range seedCorpus {
		// StrictDecodeQuota should never panic
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("panic on seed index %d: %v", i, r)
				}
			}()
			_, _ = quota.StrictDecodeQuota(seed)
		}()
	}
}

func FuzzStrictDecodeQuota(f *testing.F) {
	seeds := [][]byte{
		[]byte(`{"schema_version":3,"revision":1,"owners":[]}`),
		[]byte(`{"schema_version":3,"revision":1,"owners":[{"provider_id":"google-gemini","account_id":"acct_test","credential_generation":1,"captured_at":"2026-07-25T20:00:00Z","freshness":"fresh","buckets":[]}]}`),
		[]byte(`{"schema_version":3,"revision":1,"owners":[{"provider_id":"fictional","account_id":"acct_test","credential_generation":1,"captured_at":"2026-07-25T20:00:00Z","freshness":"fresh","buckets":[{"bucket_id":"monthly","window":"monthly","group_label":"Opaque group","group_ordinal":null,"bucket_label":null,"remaining_micros":null,"reset_at":"2026-08-22T00:00:00Z"}]}]}`),
		[]byte(`{"schema_version":2,"revision":1,"owners":[]}`),
		[]byte(`{"schema_version":1,"revision":1,"owners":[]}`),
		[]byte(`{}`),
		[]byte(`null`),
		[]byte(`[1,2,3]`),
		[]byte(strings.Repeat("{", 20)),
		[]byte(strings.Repeat("a", 5*1024*1024)),
	}

	for _, seed := range seeds {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		snap, err := quota.StrictDecodeQuota(data)
		if err == nil {
			if err := snap.Validate(); err != nil {
				t.Fatalf("StrictDecodeQuota succeeded but produced invalid snapshot: %v", err)
			}
		}
	})
}
