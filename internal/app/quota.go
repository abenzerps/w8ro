package app

import (
	"context"
	"errors"
	"time"

	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/core/models"
)

const (
	QuotaStaleRefreshDuration  = time.Hour
	MaxQuotaGroupOrdinal       = uint16(63)
	MaxQuotaOwnerPreconditions = 256
)

func IsQuotaEnvelopeStaleForRefresh(envelope QuotaOwnerEnvelope, now time.Time) bool {
	if envelope.Freshness == models.FreshnessStale {
		return true
	}
	capturedAt := envelope.CapturedAt.Time()
	if capturedAt.IsZero() {
		return true
	}
	return now.Sub(capturedAt) > QuotaStaleRefreshDuration
}

var (
	ErrQuotaStaleRevision      = errors.New("stale_revision")
	ErrQuotaPreconditionFailed = errors.New("precondition_failed")
	ErrQuotaUnavailable        = errors.New("quota_unavailable")
)

type QuotaBucketRow struct {
	BucketID        models.QuotaBucketID
	Window          *models.QuotaWindow
	GroupLabel      *models.QuotaLabel
	GroupOrdinal    *uint16
	BucketLabel     *models.QuotaLabel
	RemainingMicros *int64
	ResetAt         *accounts.Timestamp
}

func (r QuotaBucketRow) Validate() error {
	if err := r.BucketID.Validate(); err != nil {
		return invalidContract("quota_bucket_row", err.Error())
	}
	if r.Window != nil {
		if err := r.Window.Validate(); err != nil {
			return invalidContract("quota_bucket_row", err.Error())
		}
	}
	if r.GroupLabel != nil {
		if err := r.GroupLabel.Validate(); err != nil {
			return invalidContract("quota_bucket_row", err.Error())
		}
	}
	if r.GroupOrdinal != nil && *r.GroupOrdinal > MaxQuotaGroupOrdinal {
		return invalidContract("quota_bucket_row", "group_ordinal out of bounds 0..63")
	}
	if r.BucketLabel != nil {
		if err := r.BucketLabel.Validate(); err != nil {
			return invalidContract("quota_bucket_row", err.Error())
		}
	}
	if r.RemainingMicros == nil && r.ResetAt == nil {
		return invalidContract("quota_bucket_row", "remaining_micros and reset_at cannot both be null")
	}
	if r.RemainingMicros != nil {
		val := *r.RemainingMicros
		if val < 0 || val > 1_000_000 {
			return invalidContract("quota_bucket_row", "remaining_micros out of bounds 0..1000000")
		}
	}
	if r.ResetAt != nil {
		if err := r.ResetAt.Validate(); err != nil {
			return invalidContract("quota_bucket_row", err.Error())
		}
	}
	return nil
}

type QuotaOwnerEnvelope struct {
	ProviderID           accounts.ProviderID
	AccountID            accounts.AccountID
	CredentialGeneration accounts.Generation
	CapturedAt           accounts.Timestamp
	Freshness            models.Freshness
	Buckets              []QuotaBucketRow
}

func (env QuotaOwnerEnvelope) Validate() error {
	if err := env.ProviderID.Validate(); err != nil {
		return invalidContract("quota_owner_envelope", err.Error())
	}
	if err := env.AccountID.Validate(); err != nil {
		return invalidContract("quota_owner_envelope", err.Error())
	}
	if err := env.CredentialGeneration.Validate(); err != nil {
		return invalidContract("quota_owner_envelope", err.Error())
	}
	if err := env.CapturedAt.Validate(); err != nil {
		return invalidContract("quota_owner_envelope", err.Error())
	}
	if err := env.Freshness.Validate(); err != nil {
		return invalidContract("quota_owner_envelope", err.Error())
	}
	if env.Buckets == nil {
		return invalidContract("quota_owner_envelope", "buckets slice must not be nil")
	}
	if len(env.Buckets) > 64 {
		return invalidContract("quota_owner_envelope", "buckets count exceeds limit 64")
	}
	seenBuckets := make(map[string]struct{}, len(env.Buckets))
	groupOrdinals := make(map[string]*uint16, len(env.Buckets))
	for _, bucket := range env.Buckets {
		if err := bucket.Validate(); err != nil {
			return err
		}
		bucketID := bucket.BucketID.String()
		if _, dup := seenBuckets[bucketID]; dup {
			return invalidContract("quota_owner_envelope", "duplicate bucket_id in owner envelope")
		}
		seenBuckets[bucketID] = struct{}{}
		if bucket.GroupLabel != nil {
			label := bucket.GroupLabel.String()
			ordinal, seen := groupOrdinals[label]
			if seen && !quotaGroupOrdinalEqual(ordinal, bucket.GroupOrdinal) {
				return invalidContract("quota_owner_envelope", "conflicting group_ordinal for group_label")
			}
			if !seen {
				groupOrdinals[label] = bucket.GroupOrdinal
			}
		}
	}
	return nil
}

func quotaGroupOrdinalEqual(left, right *uint16) bool {
	if (left == nil) != (right == nil) {
		return false
	}
	return left == nil || *left == *right
}

type QuotaSnapshot struct {
	Revision uint64
	Owners   []QuotaOwnerEnvelope
}

func (qs QuotaSnapshot) Validate() error {
	if qs.Owners == nil {
		return invalidContract("quota_snapshot", "owners slice must not be nil")
	}
	if len(qs.Owners) > 256 {
		return invalidContract("quota_snapshot", "owners count exceeds limit 256")
	}
	seenOwners := make(map[string]struct{}, len(qs.Owners))
	totalBuckets := 0
	for _, env := range qs.Owners {
		if err := env.Validate(); err != nil {
			return err
		}
		totalBuckets += len(env.Buckets)
		key := env.ProviderID.String() + "\x00" + env.AccountID.String()
		if _, dup := seenOwners[key]; dup {
			return invalidContract("quota_snapshot", "duplicate owner in snapshot")
		}
		seenOwners[key] = struct{}{}
	}
	if totalBuckets > 4096 {
		return invalidContract("quota_snapshot", "total bucket rows exceed limit 4096")
	}
	return nil
}

type QuotaOwnerPrecondition struct {
	ProviderID         accounts.ProviderID
	AccountID          accounts.AccountID
	ExpectedPresence   bool
	ExpectedGeneration *accounts.Generation
}

func (op QuotaOwnerPrecondition) Validate() error {
	if err := op.ProviderID.Validate(); err != nil {
		return invalidContract("quota_owner_precondition", err.Error())
	}
	if err := op.AccountID.Validate(); err != nil {
		return invalidContract("quota_owner_precondition", err.Error())
	}
	if !op.ExpectedPresence {
		if op.ExpectedGeneration != nil {
			return invalidContract("quota_owner_precondition", "absence must not specify a generation")
		}
		return nil
	}
	if op.ExpectedGeneration == nil {
		return invalidContract("quota_owner_precondition", "presence must specify a generation")
	}
	return op.ExpectedGeneration.Validate()
}

type QuotaCommitRequest struct {
	ExpectedRevision   uint64
	Envelope           QuotaOwnerEnvelope
	OwnerPreconditions []QuotaOwnerPrecondition
}

func (cr QuotaCommitRequest) Validate() error {
	if err := cr.Envelope.Validate(); err != nil {
		return err
	}
	if len(cr.OwnerPreconditions) == 0 {
		return invalidContract("quota_commit_request", "target owner precondition is required")
	}
	if len(cr.OwnerPreconditions) > MaxQuotaOwnerPreconditions {
		return invalidContract("quota_commit_request", "owner preconditions count exceeds maximum allowed limit")
	}
	targetKey := cr.Envelope.ProviderID.String() + "\x00" + cr.Envelope.AccountID.String()
	seenOwners := make(map[string]struct{}, len(cr.OwnerPreconditions))
	hasTargetPrecondition := false

	for _, pc := range cr.OwnerPreconditions {
		if err := pc.Validate(); err != nil {
			return err
		}
		k := pc.ProviderID.String() + "\x00" + pc.AccountID.String()
		if _, duplicate := seenOwners[k]; duplicate {
			return invalidContract("quota_commit_request", "duplicate owner precondition")
		}
		seenOwners[k] = struct{}{}
		if k == targetKey {
			hasTargetPrecondition = true
		}
	}
	if !hasTargetPrecondition {
		return invalidContract("quota_commit_request", "missing precondition for target owner")
	}
	return nil
}

type QuotaCommitResult struct {
	QuotaSnapshot QuotaSnapshot
	Changed       bool
}

func (result QuotaCommitResult) Validate() error {
	return result.QuotaSnapshot.Validate()
}

type QuotaRepository interface {
	Load(ctx context.Context) (QuotaSnapshot, error)
	Commit(ctx context.Context, req QuotaCommitRequest) (QuotaCommitResult, error)
}
