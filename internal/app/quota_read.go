package app

import (
	"context"
	"errors"
	"sort"

	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/core/models"
)

var (
	ErrQuotaReadUseCaseInvalid = errors.New("quota_read_usecase_invalid")
)

type QuotaPresentationRow struct {
	ProviderID      accounts.ProviderID
	AccountID       accounts.AccountID
	AccountLabel    models.QuotaLabel
	BucketID        models.QuotaBucketID
	Window          *models.QuotaWindow
	GroupLabel      *models.QuotaLabel
	GroupOrdinal    *uint16
	BucketLabel     *models.QuotaLabel
	RemainingMicros *int64
	ResetAt         *accounts.Timestamp
	Freshness       models.Freshness
	CapturedAt      accounts.Timestamp
}

func (r QuotaPresentationRow) Validate() error {
	if err := r.ProviderID.Validate(); err != nil {
		return invalidContract("quota_presentation_row", err.Error())
	}
	if err := r.AccountID.Validate(); err != nil {
		return invalidContract("quota_presentation_row", err.Error())
	}
	if err := r.AccountLabel.Validate(); err != nil {
		return invalidContract("quota_presentation_row", err.Error())
	}
	if err := r.BucketID.Validate(); err != nil {
		return invalidContract("quota_presentation_row", err.Error())
	}
	if r.Window != nil {
		if err := r.Window.Validate(); err != nil {
			return invalidContract("quota_presentation_row", err.Error())
		}
	}
	if r.GroupLabel != nil {
		if err := r.GroupLabel.Validate(); err != nil {
			return invalidContract("quota_presentation_row", err.Error())
		}
	}
	if r.GroupOrdinal != nil && *r.GroupOrdinal > MaxQuotaGroupOrdinal {
		return invalidContract("quota_presentation_row", "group_ordinal out of bounds 0..63")
	}
	if r.BucketLabel != nil {
		if err := r.BucketLabel.Validate(); err != nil {
			return invalidContract("quota_presentation_row", err.Error())
		}
	}
	if r.RemainingMicros == nil && r.ResetAt == nil {
		return invalidContract("quota_presentation_row", "remaining_micros and reset_at cannot both be null")
	}
	if r.RemainingMicros != nil {
		val := *r.RemainingMicros
		if val < 0 || val > 1_000_000 {
			return invalidContract("quota_presentation_row", "remaining_micros out of bounds 0..1000000")
		}
	}
	if r.ResetAt != nil {
		if err := r.ResetAt.Validate(); err != nil {
			return invalidContract("quota_presentation_row", err.Error())
		}
	}
	if err := r.Freshness.Validate(); err != nil {
		return invalidContract("quota_presentation_row", err.Error())
	}
	if err := r.CapturedAt.Validate(); err != nil {
		return invalidContract("quota_presentation_row", err.Error())
	}
	return nil
}

type quotaTargetKey struct {
	providerID accounts.ProviderID
	kind       accounts.AccountKind
}

type quotaStateAccountKey struct {
	providerID accounts.ProviderID
	accountID  accounts.AccountID
}

type QuotaReadUseCase struct {
	quotaRepo      QuotaRepository
	stateRepo      StateRepository
	quotaSupported map[quotaTargetKey]struct{}
}

// NewQuotaReadUseCase builds a read-only quota presentation use-case using
// static provider descriptors strictly for presentation target filtering.
func NewQuotaReadUseCase(
	quotaRepo QuotaRepository,
	stateRepo StateRepository,
	descriptors []ProviderDescriptor,
) (*QuotaReadUseCase, error) {
	if isNil(quotaRepo) {
		return nil, invalidContract("quota_read_usecase", "quota repository must not be nil")
	}
	if nilStateRepository(stateRepo) {
		return nil, invalidContract("quota_read_usecase", "state repository must not be nil")
	}
	quotaSupported, err := validateQuotaReadDescriptors(descriptors)
	if err != nil {
		return nil, err
	}
	return &QuotaReadUseCase{
		quotaRepo:      quotaRepo,
		stateRepo:      stateRepo,
		quotaSupported: quotaSupported,
	}, nil
}

func validateQuotaReadDescriptors(
	descriptors []ProviderDescriptor,
) (map[quotaTargetKey]struct{}, error) {
	if len(descriptors) == 0 {
		return nil, invalidContract("quota_read_usecase", "provider descriptors must not be empty")
	}
	seenProviders := make(map[accounts.ProviderID]struct{}, len(descriptors))
	supported := make(map[quotaTargetKey]struct{})
	for _, descriptor := range descriptors {
		if descriptor.ProviderID.Validate() != nil ||
			!validProviderDisplayName(descriptor.DisplayName) ||
			len(descriptor.AccountKinds) == 0 {
			return nil, invalidContract("quota_read_usecase", "provider descriptor invalid")
		}
		if _, duplicate := seenProviders[descriptor.ProviderID]; duplicate {
			return nil, invalidContract("quota_read_usecase", "duplicate provider descriptor")
		}
		seenProviders[descriptor.ProviderID] = struct{}{}
		seenKinds := make(map[accounts.AccountKind]struct{}, len(descriptor.AccountKinds))
		for _, kindDescriptor := range descriptor.AccountKinds {
			if kindDescriptor.Kind.Validate() != nil || kindDescriptor.ConnectionInfo.Validate() != nil {
				return nil, invalidContract("quota_read_usecase", "provider kind descriptor invalid")
			}
			if _, duplicate := seenKinds[kindDescriptor.Kind]; duplicate {
				return nil, invalidContract("quota_read_usecase", "duplicate account kind descriptor")
			}
			seenKinds[kindDescriptor.Kind] = struct{}{}
			seenCapabilities := make(map[ProviderCapability]struct{}, len(kindDescriptor.Capabilities))
			for _, capability := range kindDescriptor.Capabilities {
				if capability.Validate() != nil {
					return nil, invalidContract("quota_read_usecase", "provider capability invalid")
				}
				if _, duplicate := seenCapabilities[capability]; duplicate {
					return nil, invalidContract("quota_read_usecase", "duplicate provider capability")
				}
				seenCapabilities[capability] = struct{}{}
				if capability == ProviderCapabilityQuota {
					supported[quotaTargetKey{
						providerID: descriptor.ProviderID,
						kind:       kindDescriptor.Kind,
					}] = struct{}{}
				}
			}
		}
	}
	return supported, nil
}

func (uc *QuotaReadUseCase) supportsQuota(
	providerID accounts.ProviderID,
	kind accounts.AccountKind,
) bool {
	_, ok := uc.quotaSupported[quotaTargetKey{providerID: providerID, kind: kind}]
	return ok
}

func (uc *QuotaReadUseCase) Execute(ctx context.Context) ([]QuotaPresentationRow, error) {
	if uc == nil || isNil(uc.quotaRepo) || nilStateRepository(uc.stateRepo) || uc.quotaSupported == nil || ctx == nil {
		return nil, ErrQuotaReadUseCaseInvalid
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	quotaSnapshot, err := uc.quotaRepo.Load(ctx)
	if err != nil {
		return nil, err
	}
	if err := quotaSnapshot.Validate(); err != nil {
		return nil, err
	}

	stateSnapshot, err := uc.stateRepo.Load(ctx)
	defer disposeStateCredentials(&stateSnapshot)
	if err != nil {
		return nil, err
	}
	if err := stateSnapshot.Validate(); err != nil {
		return nil, err
	}

	stateMap := make(map[quotaStateAccountKey]StateAccount, len(stateSnapshot.Accounts))
	for _, acc := range stateSnapshot.Accounts {
		key := quotaStateAccountKey{providerID: acc.Account.ProviderID, accountID: acc.Account.ID}
		stateMap[key] = acc
	}

	rows := make([]QuotaPresentationRow, 0)
	for _, env := range quotaSnapshot.Owners {
		key := quotaStateAccountKey{providerID: env.ProviderID, accountID: env.AccountID}
		stateAcc, found := stateMap[key]
		if !found {
			continue
		}

		if !uc.supportsQuota(stateAcc.Account.ProviderID, stateAcc.Account.Kind) {
			continue
		}
		if stateAcc.Account.ManualInactive {
			continue
		}
		if stateAcc.Account.AuthenticationState != accounts.AuthenticationReady {
			continue
		}
		if stateAcc.Account.SetupState != accounts.SetupReady {
			continue
		}
		if stateAcc.Account.SetupReason != "" {
			continue
		}
		if err := stateAcc.Account.ScopeKey.Validate(); err != nil {
			continue
		}
		if err := stateAcc.Account.Validate(); err != nil {
			continue
		}
		if !ProviderCredentialUsable(stateAcc.Credential) {
			continue
		}

		if len(env.Buckets) == 0 {
			continue
		}

		accountLabel, err := models.ParseQuotaLabel(
			stateAcc.Account.DisplayLabel.String(),
		)
		if err != nil {
			return nil, err
		}

		for _, bucket := range env.Buckets {
			row := QuotaPresentationRow{
				ProviderID:      env.ProviderID,
				AccountID:       env.AccountID,
				AccountLabel:    accountLabel,
				BucketID:        bucket.BucketID,
				Window:          bucket.Window,
				GroupLabel:      bucket.GroupLabel,
				GroupOrdinal:    bucket.GroupOrdinal,
				BucketLabel:     bucket.BucketLabel,
				RemainingMicros: bucket.RemainingMicros,
				ResetAt:         bucket.ResetAt,
				Freshness:       env.Freshness,
				CapturedAt:      env.CapturedAt,
			}
			if err := row.Validate(); err != nil {
				return nil, err
			}
			rows = append(rows, row)
		}
	}

	sort.SliceStable(rows, func(i, j int) bool {
		li, lj := rows[i].AccountLabel.String(), rows[j].AccountLabel.String()
		if li != lj {
			return li < lj
		}
		pi, pj := rows[i].ProviderID.String(), rows[j].ProviderID.String()
		if pi != pj {
			return pi < pj
		}
		ai, aj := rows[i].AccountID.String(), rows[j].AccountID.String()
		if ai != aj {
			return ai < aj
		}
		oi, oj := rows[i].GroupOrdinal, rows[j].GroupOrdinal
		if (oi == nil) != (oj == nil) {
			return oi != nil
		}
		if oi != nil && *oi != *oj {
			return *oi < *oj
		}
		return rows[i].BucketID.String() < rows[j].BucketID.String()
	})

	return rows, nil
}
