package quota

import (
	"context"
	"errors"
	"sort"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/core/models"
	"github.com/abenzerps/w8ro/internal/localfs"
)

var (
	ErrStaleRevision      = app.ErrQuotaStaleRevision
	ErrPreconditionFailed = app.ErrQuotaPreconditionFailed
)

type QuotaSnapshot = app.QuotaSnapshot
type QuotaOwnerEnvelope = app.QuotaOwnerEnvelope
type QuotaOwnerPrecondition = app.QuotaOwnerPrecondition
type QuotaCommitRequest = app.QuotaCommitRequest
type QuotaCommitResult = app.QuotaCommitResult

type Repository interface {
	app.QuotaRepository
}

// quotaFilesystem is the package-private bounded transaction seam for the
// canonical quota target. Tests substitute deterministic fault doubles.
type quotaFilesystem interface {
	Read(ctx context.Context, limit int64) ([]byte, bool, error)
	WithExclusiveRecovery(
		ctx context.Context,
		limit int64,
		callback func(current []byte, exists bool, oversize bool, replace func([]byte) error) error,
	) error
}

type fileRepository struct {
	entry        quotaFilesystem
	stateChecker app.StatePreconditionChecker
}

func NewRepository(scopedEntry *localfs.ScopedEntry, stateChecker app.StatePreconditionChecker) Repository {
	var entry quotaFilesystem
	if scopedEntry != nil {
		entry = scopedEntry
	}
	return newRepositoryWithFilesystem(entry, stateChecker)
}

func newRepositoryWithFilesystem(entry quotaFilesystem, stateChecker app.StatePreconditionChecker) *fileRepository {
	return &fileRepository{
		entry:        entry,
		stateChecker: stateChecker,
	}
}

func (r *fileRepository) Load(ctx context.Context) (app.QuotaSnapshot, error) {
	if r.entry == nil {
		return app.QuotaSnapshot{}, loadFailure{permanent: true}
	}

	data, exists, err := r.entry.Read(ctx, MaxQuotaDocumentBytes)
	if err != nil {
		var failure *localfs.Error
		if errors.As(err, &failure) {
			if failure.Code() != localfs.CodeTooLarge {
				return app.QuotaSnapshot{}, quotaReadFailure(failure.Code())
			}
			data, exists = nil, false
		} else {
			return app.QuotaSnapshot{}, loadFailure{}
		}
	}

	if exists && len(data) > 0 {
		if snapshot, decodeErr := StrictDecodeQuota(data); decodeErr == nil {
			return snapshot, nil
		}
	}
	return app.QuotaSnapshot{
		Revision: 0,
		Owners:   []app.QuotaOwnerEnvelope{},
	}, nil
}

func (r *fileRepository) Commit(ctx context.Context, req app.QuotaCommitRequest) (app.QuotaCommitResult, error) {
	if err := req.Validate(); err != nil {
		return app.QuotaCommitResult{}, err
	}
	if r.entry == nil {
		return app.QuotaCommitResult{}, ErrQuotaUnavailable
	}

	var result app.QuotaCommitResult
	replaceCommitted := false
	err := r.entry.WithExclusiveRecovery(ctx, MaxQuotaDocumentBytes, func(existingData []byte, exists bool, oversize bool, replace func([]byte) error) error {
		var currentRevision uint64
		var currentOwners []app.QuotaOwnerEnvelope
		corruptContent := false

		if !exists {
			currentOwners = []app.QuotaOwnerEnvelope{}
			currentRevision = 0
		} else if oversize || len(existingData) == 0 {
			corruptContent = true
		} else {
			decodedSnap, decodeErr := StrictDecodeQuota(existingData)
			if decodeErr != nil {
				corruptContent = true
			} else {
				currentOwners = decodedSnap.Owners
				currentRevision = decodedSnap.Revision
			}
		}
		if corruptContent {
			if req.Envelope.Freshness != models.FreshnessFresh {
				return ErrPreconditionFailed
			}
			currentOwners = []app.QuotaOwnerEnvelope{}
			currentRevision = 0
		}

		if req.ExpectedRevision != currentRevision {
			return ErrStaleRevision
		}

		// Re-verify state precondition under lock (mandatory fail-closed if stateChecker is nil)
		if r.stateChecker == nil {
			return ErrPreconditionFailed
		}
		targetEnv := req.Envelope
		stateAcc, found, err := r.stateChecker.CheckStatePrecondition(ctx, targetEnv.ProviderID, targetEnv.AccountID)
		if err != nil || !found {
			return ErrPreconditionFailed
		}

		var genValid bool
		if req.Envelope.Freshness == models.FreshnessFresh {
			genValid = (stateAcc.CredentialGeneration == req.Envelope.CredentialGeneration)
		} else {
			genValid = (req.Envelope.CredentialGeneration.Uint64() <= stateAcc.CredentialGeneration.Uint64())
		}

		if stateAcc.ProviderID != targetEnv.ProviderID ||
			stateAcc.AccountID != targetEnv.AccountID ||
			!genValid ||
			stateAcc.ManualInactive ||
			stateAcc.AuthenticationState != accounts.AuthenticationReady ||
			stateAcc.SetupState != accounts.SetupReady {
			return ErrPreconditionFailed
		}

		// Check owner preconditions
		for _, pc := range req.OwnerPreconditions {
			existingEnv, found := findOwnerEnvelope(currentOwners, pc.ProviderID, pc.AccountID)
			if !pc.ExpectedPresence {
				if found {
					return ErrPreconditionFailed
				}
			} else {
				if !found {
					return ErrPreconditionFailed
				}
				if existingEnv.CredentialGeneration != *pc.ExpectedGeneration {
					return ErrPreconditionFailed
				}
			}
		}

		if req.Envelope.Freshness == models.FreshnessStale {
			preimage, found := findOwnerEnvelope(currentOwners, req.Envelope.ProviderID, req.Envelope.AccountID)
			if !found || !isExactFailureStaleTransition(preimage, req.Envelope) {
				return ErrPreconditionFailed
			}
		}

		// Update or insert target owner envelope
		updatedOwners := putOwnerEnvelope(currentOwners, req.Envelope)

		if exists && !corruptContent && currentRevision > 0 && quotaContentEqual(currentOwners, updatedOwners) {
			result = app.QuotaCommitResult{
				QuotaSnapshot: app.QuotaSnapshot{
					Revision: currentRevision,
					Owners:   currentOwners,
				},
				Changed: false,
			}
			return nil
		}

		var newRevision uint64
		if currentRevision == 0 {
			rev, revErr := app.NextCacheRebuildRevision()
			if revErr != nil {
				return ErrQuotaUnavailable
			}
			newRevision = rev
		} else {
			if currentRevision == ^uint64(0) {
				return ErrQuotaUnavailable
			}
			newRevision = currentRevision + 1
		}

		newSnapshot := app.QuotaSnapshot{
			Revision: newRevision,
			Owners:   updatedOwners,
		}

		if err := newSnapshot.Validate(); err != nil {
			return err
		}

		encodedData, err := CanonicalEncodeQuota(newSnapshot)
		if err != nil {
			return err
		}

		if err := replace(encodedData); err != nil {
			return err
		}
		replaceCommitted = true

		result = app.QuotaCommitResult{
			QuotaSnapshot: newSnapshot,
			Changed:       true,
		}
		return nil
	})

	if err != nil {
		if replaceCommitted || isDurabilityFilesystemError(err) {
			return app.QuotaCommitResult{}, ErrQuotaUnavailable
		}
		if errors.Is(err, ErrStaleRevision) || errors.Is(err, ErrPreconditionFailed) {
			return app.QuotaCommitResult{}, err
		}
		return app.QuotaCommitResult{}, ErrQuotaUnavailable
	}
	return result, nil
}

func isDurabilityFilesystemError(err error) bool {
	if err == nil {
		return false
	}
	if coded, ok := err.(interface{ Code() localfs.Code }); ok && coded.Code() == localfs.CodeDurability {
		return true
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, child := range joined.Unwrap() {
			if isDurabilityFilesystemError(child) {
				return true
			}
		}
		return false
	}
	return isDurabilityFilesystemError(errors.Unwrap(err))
}

func findOwnerEnvelope(owners []app.QuotaOwnerEnvelope, pID accounts.ProviderID, aID accounts.AccountID) (app.QuotaOwnerEnvelope, bool) {
	for _, env := range owners {
		if env.ProviderID == pID && env.AccountID == aID {
			return env, true
		}
	}
	return app.QuotaOwnerEnvelope{}, false
}

func putOwnerEnvelope(owners []app.QuotaOwnerEnvelope, env app.QuotaOwnerEnvelope) []app.QuotaOwnerEnvelope {
	env = canonicalQuotaEnvelope(env)
	result := make([]app.QuotaOwnerEnvelope, 0, len(owners)+1)
	replaced := false
	for _, existing := range owners {
		if existing.ProviderID == env.ProviderID && existing.AccountID == env.AccountID {
			result = append(result, env)
			replaced = true
		} else {
			result = append(result, existing)
		}
	}
	if !replaced {
		result = append(result, env)
	}
	sort.Slice(result, func(i, j int) bool {
		k1 := result[i].ProviderID.String() + "\x00" + result[i].AccountID.String()
		k2 := result[j].ProviderID.String() + "\x00" + result[j].AccountID.String()
		return k1 < k2
	})
	return result
}

func canonicalQuotaEnvelope(envelope app.QuotaOwnerEnvelope) app.QuotaOwnerEnvelope {
	buckets := make([]app.QuotaBucketRow, len(envelope.Buckets))
	copy(buckets, envelope.Buckets)
	envelope.Buckets = buckets
	sort.Slice(envelope.Buckets, func(i, j int) bool {
		return envelope.Buckets[i].BucketID.String() < envelope.Buckets[j].BucketID.String()
	})
	return envelope
}

func isExactFailureStaleTransition(preimage, candidate app.QuotaOwnerEnvelope) bool {
	expected := canonicalQuotaEnvelope(preimage)
	expected.Freshness = models.FreshnessStale
	return envelopeEqual(expected, canonicalQuotaEnvelope(candidate))
}

func quotaContentEqual(left, right []app.QuotaOwnerEnvelope) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if !envelopeEqual(left[i], right[i]) {
			return false
		}
	}
	return true
}

func envelopeEqual(left, right app.QuotaOwnerEnvelope) bool {
	if left.ProviderID != right.ProviderID ||
		left.AccountID != right.AccountID ||
		left.CredentialGeneration != right.CredentialGeneration ||
		left.CapturedAt != right.CapturedAt ||
		left.Freshness != right.Freshness ||
		len(left.Buckets) != len(right.Buckets) {
		return false
	}
	for i := range left.Buckets {
		if !bucketRowEqual(left.Buckets[i], right.Buckets[i]) {
			return false
		}
	}
	return true
}

func bucketRowEqual(left, right app.QuotaBucketRow) bool {
	if left.BucketID != right.BucketID ||
		!quotaWindowEqual(left.Window, right.Window) ||
		!quotaLabelEqual(left.GroupLabel, right.GroupLabel) ||
		!quotaGroupOrdinalEqual(left.GroupOrdinal, right.GroupOrdinal) ||
		!quotaLabelEqual(left.BucketLabel, right.BucketLabel) {
		return false
	}
	if (left.RemainingMicros == nil) != (right.RemainingMicros == nil) {
		return false
	}
	if left.RemainingMicros != nil && *left.RemainingMicros != *right.RemainingMicros {
		return false
	}
	if (left.ResetAt == nil) != (right.ResetAt == nil) {
		return false
	}
	if left.ResetAt != nil && *left.ResetAt != *right.ResetAt {
		return false
	}
	return true
}

func quotaGroupOrdinalEqual(left, right *uint16) bool {
	if (left == nil) != (right == nil) {
		return false
	}
	return left == nil || *left == *right
}

func quotaWindowEqual(left, right *models.QuotaWindow) bool {
	if (left == nil) != (right == nil) {
		return false
	}
	return left == nil || *left == *right
}

func quotaLabelEqual(left, right *models.QuotaLabel) bool {
	if (left == nil) != (right == nil) {
		return false
	}
	return left == nil || *left == *right
}
