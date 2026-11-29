package googlegemini

import (
	"bytes"
	"testing"
)

func FuzzDecodePersonalQuota(f *testing.F) {
	seeds := [][]byte{
		[]byte(`{"groups":[{"buckets":[{"bucketId":"gemini-pro","remainingFraction":0.5,"resetTime":"2026-07-26T12:00:00Z"}]}]}`),
		[]byte(`{"groups":[]}`),
		[]byte(`{"groups":[{"buckets":[]}]}`),
		[]byte(``),
		[]byte(`{bad_json`),
		bytes.Repeat([]byte("x"), maxModelDiscoveryResponseBytes+1),
		[]byte(`{"groups":[{"buckets":[{"bucketId":"gemini-pro","remainingFraction":0.1},{"bucketId":"gemini-flash","remainingFraction":0.2}]}]}`),
		[]byte(`{"groups":[{"buckets":[{"bucketId":"opaque-provider-bucket","window":"monthly","remainingFraction":0.1}]}]}`),
		[]byte(`{"groups":[{"displayName":"Opaque group","buckets":[{"bucketId":"daily","displayName":"Daily bucket","window":"daily","remainingFraction":0.1}]}]}`),
		[]byte(`{"groups":[{"displayName":"Alpha","buckets":[{"bucketId":"alpha","remainingFraction":0.1}]},{},{"buckets":[{"bucketId":"unlabeled","remainingFraction":0.2}]}]}`),
		[]byte(`{"groups":[{"displayName":"Repeated","buckets":[{"bucketId":"daily","remainingFraction":0.1}]},{"displayName":"Repeated","buckets":[{"bucketId":"weekly","remainingFraction":0.2}]}]}`),
		[]byte(`{"groups":[{"buckets":[{"bucketId":"duplicate","remainingFraction":0.1},{"bucketId":"duplicate","remainingFraction":0.2}]}]}`),
		[]byte(`{"groups":[{"buckets":[{"bucketId":"gemini-pro","remainingFraction":2}]}]}`),
	}

	for _, seed := range seeds {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, input []byte) {
		rows, err := decodePersonalQuota(input)
		if err != nil {
			if len(rows) != 0 {
				t.Fatalf("expected nil rows on error, got %v", rows)
			}
			return
		}
		seen := make(map[string]struct{}, len(rows))
		groupOrdinals := make(map[string]uint16, len(rows))
		for _, row := range rows {
			if err := row.Validate(); err != nil {
				t.Fatalf("decoded invalid row: %v", err)
			}
			bucketID := row.BucketID.String()
			if _, dup := seen[bucketID]; dup {
				t.Fatalf("duplicate bucket_id in decoded rows: %s", bucketID)
			}
			seen[bucketID] = struct{}{}
			if row.GroupOrdinal == nil {
				t.Fatalf("provider bucket row omitted group_ordinal: %#v", row)
			}
			if row.GroupLabel != nil {
				label := row.GroupLabel.String()
				if ordinal, present := groupOrdinals[label]; present && ordinal != *row.GroupOrdinal {
					t.Fatalf("conflicting ordinal for group %q: %d/%d", label, ordinal, *row.GroupOrdinal)
				}
				groupOrdinals[label] = *row.GroupOrdinal
			}
		}
	})
}
