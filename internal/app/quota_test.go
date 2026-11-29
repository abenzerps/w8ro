package app_test

import (
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/core/models"
)

func TestQuotaTypes_Validate(t *testing.T) {
	pID, _ := accounts.ParseProviderID("google-gemini")
	aID, _ := accounts.ParseAccountID("acct_test")
	gen, _ := accounts.NewGeneration(1)
	ts, _ := accounts.ParseTimestamp("2026-07-25T20:00:00Z")
	bucketID, _ := models.ParseQuotaBucketID("gemini-flash")
	window, _ := models.ParseQuotaWindow("weekly")
	groupLabel, _ := models.ParseQuotaLabel("Gemini group")
	bucketLabel, _ := models.ParseQuotaLabel("Gemini weekly")
	groupOrdinal := uint16(63)

	t.Run("QuotaBucketRow validation", func(t *testing.T) {
		row := app.QuotaBucketRow{
			BucketID: bucketID,
		}
		// Both nil
		if err := row.Validate(); err == nil {
			t.Fatal("expected error when both remaining_micros and reset_at are nil")
		}

		// Invalid remaining_micros
		invalidMicros := int64(1_000_001)
		row = app.QuotaBucketRow{
			BucketID:        bucketID,
			RemainingMicros: &invalidMicros,
		}
		if err := row.Validate(); err == nil {
			t.Fatal("expected error for remaining_micros > 1_000_000")
		}

		// Valid row
		validMicros := int64(500_000)
		row = app.QuotaBucketRow{
			BucketID:        bucketID,
			Window:          &window,
			GroupLabel:      &groupLabel,
			GroupOrdinal:    &groupOrdinal,
			BucketLabel:     &bucketLabel,
			RemainingMicros: &validMicros,
			ResetAt:         &ts,
		}
		if err := row.Validate(); err != nil {
			t.Fatalf("unexpected error for valid row: %v", err)
		}
		invalidOrdinal := uint16(64)
		row.GroupOrdinal = &invalidOrdinal
		if err := row.Validate(); err == nil {
			t.Fatal("expected out-of-bounds group_ordinal to fail closed")
		}
		row.GroupOrdinal = &groupOrdinal
		invalidWindow := models.QuotaWindow{}
		row.Window = &invalidWindow
		if err := row.Validate(); err == nil {
			t.Fatal("expected invalid optional window to fail closed")
		}
	})

	t.Run("QuotaOwnerEnvelope validation", func(t *testing.T) {
		validMicros := int64(100)
		env := app.QuotaOwnerEnvelope{
			ProviderID:           pID,
			AccountID:            aID,
			CredentialGeneration: gen,
			CapturedAt:           ts,
			Freshness:            models.FreshnessFresh,
			Buckets: []app.QuotaBucketRow{
				{BucketID: bucketID, RemainingMicros: &validMicros},
			},
		}
		if err := env.Validate(); err != nil {
			t.Fatalf("unexpected error for valid envelope: %v", err)
		}

		// Nil buckets
		invalidEnv := env
		invalidEnv.Buckets = nil
		if err := invalidEnv.Validate(); err == nil {
			t.Fatal("expected error for nil buckets")
		}

		// Duplicate bucket identity
		invalidEnv = env
		invalidEnv.Buckets = []app.QuotaBucketRow{
			{BucketID: bucketID, RemainingMicros: &validMicros},
			{BucketID: bucketID, RemainingMicros: &validMicros},
		}
		if err := invalidEnv.Validate(); err == nil {
			t.Fatal("expected error for duplicate bucket_id")
		}

		otherBucketID, _ := models.ParseQuotaBucketID("gemini-weekly")
		ordinalZero := uint16(0)
		ordinalOne := uint16(1)
		invalidEnv = env
		invalidEnv.Buckets = []app.QuotaBucketRow{
			{BucketID: bucketID, GroupLabel: &groupLabel, GroupOrdinal: &ordinalZero, RemainingMicros: &validMicros},
			{BucketID: otherBucketID, GroupLabel: &groupLabel, GroupOrdinal: &ordinalOne, RemainingMicros: &validMicros},
		}
		if err := invalidEnv.Validate(); err == nil {
			t.Fatal("expected conflicting group_ordinal for same group_label to fail closed")
		}

		validUnlabeled := invalidEnv
		validUnlabeled.Buckets[0].GroupLabel = nil
		validUnlabeled.Buckets[1].GroupLabel = nil
		if err := validUnlabeled.Validate(); err != nil {
			t.Fatalf("unlabeled groups with distinct ordinals must remain valid: %v", err)
		}
	})

	t.Run("QuotaCommitRequest validation", func(t *testing.T) {
		validMicros := int64(100)
		env := app.QuotaOwnerEnvelope{
			ProviderID:           pID,
			AccountID:            aID,
			CredentialGeneration: gen,
			CapturedAt:           ts,
			Freshness:            models.FreshnessFresh,
			Buckets: []app.QuotaBucketRow{
				{BucketID: bucketID, RemainingMicros: &validMicros},
			},
		}

		req := app.QuotaCommitRequest{
			ExpectedRevision: 0,
			Envelope:         env,
			OwnerPreconditions: []app.QuotaOwnerPrecondition{
				{
					ProviderID:         pID,
					AccountID:          aID,
					ExpectedPresence:   true,
					ExpectedGeneration: &gen,
				},
			},
		}

		if err := req.Validate(); err != nil {
			t.Fatalf("unexpected error for valid commit request: %v", err)
		}

		// Missing precondition for target owner
		otherAID, _ := accounts.ParseAccountID("acct_other")
		reqMissing := req
		reqMissing.OwnerPreconditions = []app.QuotaOwnerPrecondition{
			{
				ProviderID:         pID,
				AccountID:          otherAID,
				ExpectedPresence:   true,
				ExpectedGeneration: &gen,
			},
		}
		if err := reqMissing.Validate(); err == nil {
			t.Fatal("expected error when target owner precondition is missing")
		}
	})
}
