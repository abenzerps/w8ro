package app

import (
	"context"
	"errors"

	"github.com/abenzerps/w8ro/internal/core/accounts"
	corecatalog "github.com/abenzerps/w8ro/internal/core/catalog"
	"github.com/abenzerps/w8ro/internal/core/models"
)

var (
	ErrModelReadUseCaseInvalid     = errors.New("model_read_usecase_invalid")
	ErrModelPresentationRowInvalid = errors.New("model_presentation_row_invalid")
)

type ModelPresentationRow struct {
	ProviderID               accounts.ProviderID
	HostModelID              models.HostModelID
	ProviderModelID          models.ProviderModelID
	UpstreamExecutionModelID models.UpstreamExecutionModelID
	FamilyID                 models.FamilyID
	DisplayName              *string
	Capabilities             []models.Capability
	ContextTokenLimit        *uint64
	OutputTokenLimit         *uint64
	Freshness                models.Freshness
}

type ModelReadResult struct {
	Rows                          []ModelPresentationRow
	OmittedVariants               uint64
	ModelCatalogRefreshRequired   bool
	ModelCatalogIdentityConflicts uint64
}

func (row ModelPresentationRow) Validate() error {
	if err := row.ProviderID.Validate(); err != nil {
		return ErrModelPresentationRowInvalid
	}
	displayName := models.AbsentDisplayName()
	if row.DisplayName != nil {
		value, err := models.ParseDisplayName(*row.DisplayName)
		if err != nil {
			return ErrModelPresentationRowInvalid
		}
		displayName = value
	}
	contextLimit := models.AbsentTokenLimit()
	if row.ContextTokenLimit != nil {
		value, err := models.NewTokenLimit(*row.ContextTokenLimit)
		if err != nil {
			return ErrModelPresentationRowInvalid
		}
		contextLimit = value
	}
	outputLimit := models.AbsentTokenLimit()
	if row.OutputTokenLimit != nil {
		value, err := models.NewTokenLimit(*row.OutputTokenLimit)
		if err != nil {
			return ErrModelPresentationRowInvalid
		}
		outputLimit = value
	}
	_, err := models.NewServingVariant(models.ServingVariantInput{
		HostModelID:              row.HostModelID,
		ProviderModelID:          row.ProviderModelID,
		UpstreamExecutionModelID: row.UpstreamExecutionModelID,
		FamilyID:                 row.FamilyID,
		DisplayName:              displayName,
		Capabilities:             row.Capabilities,
		ContextTokenLimit:        contextLimit,
		OutputTokenLimit:         outputLimit,
		Freshness:                row.Freshness,
	})
	if err != nil {
		return ErrModelPresentationRowInvalid
	}
	return nil
}

type ModelReadUseCase struct {
	serving *ModelServingProjectionUseCase
}

func NewModelReadUseCase(
	catalogRepo CatalogRepository,
	stateRepo StateRepository,
	semantic ModelCatalogSemanticRevisionResolver,
) (*ModelReadUseCase, error) {
	serving, err := NewModelServingProjectionUseCase(catalogRepo, stateRepo, semantic)
	if err != nil {
		return nil, ErrModelReadUseCaseInvalid
	}
	return &ModelReadUseCase{serving: serving}, nil
}

func (useCase *ModelReadUseCase) Execute(
	ctx context.Context,
) (ModelReadResult, error) {
	if useCase == nil || useCase.serving == nil || ctx == nil || ctx.Err() != nil {
		return ModelReadResult{}, ErrModelReadUseCaseInvalid
	}
	projection, err := useCase.serving.Execute(ctx)
	if err != nil {
		if errors.Is(err, ErrModelServingProjectionInvalid) {
			return ModelReadResult{}, ErrModelReadUseCaseInvalid
		}
		return ModelReadResult{}, ErrCatalogUnavailable
	}
	return projectModelReadResult(projection)
}

// ExecuteWithState computes the authoritative model listing using a
// caller-owned persisted state snapshot without reloading StateRepository.
// ExecuteWithState borrows stateSnapshot and never disposes its credentials
// on success or failure; the caller retains disposal ownership. Absent
// (Revision == 0) or invalid snapshots return ErrModelReadUseCaseInvalid
// without accessing CatalogRepository or StateRepository.
func (useCase *ModelReadUseCase) ExecuteWithState(
	ctx context.Context,
	stateSnapshot StateSnapshot,
) (ModelReadResult, error) {
	if useCase == nil || useCase.serving == nil || ctx == nil || ctx.Err() != nil {
		return ModelReadResult{}, ErrModelReadUseCaseInvalid
	}
	projection, err := useCase.serving.executeWithState(ctx, stateSnapshot)
	if err != nil {
		if errors.Is(err, ErrModelServingProjectionInvalid) {
			return ModelReadResult{}, ErrModelReadUseCaseInvalid
		}
		return ModelReadResult{}, ErrCatalogUnavailable
	}
	return projectModelReadResult(projection)
}

func projectModelReadResult(projection ModelServingProjection) (ModelReadResult, error) {
	variants := projection.Variants()
	rows := make([]ModelPresentationRow, 0, len(variants))
	for _, variant := range variants {
		owners := variant.merged.Owners()
		if len(owners) == 0 {
			return ModelReadResult{}, ErrCatalogUnavailable
		}
		row, err := projectModelPresentationRow(
			owners[0].ProviderID(),
			variant.merged,
		)
		if err != nil {
			return ModelReadResult{}, err
		}
		rows = append(rows, row)
	}
	return ModelReadResult{
		Rows:                          rows,
		OmittedVariants:               projection.OmittedVariants(),
		ModelCatalogRefreshRequired:   projection.ModelCatalogRefreshRequired(),
		ModelCatalogIdentityConflicts: projection.ModelCatalogIdentityConflicts(),
	}, nil
}

func modelStateAccountEligible(stateAccount StateAccount) bool {
	return ModelStateAccountServingEligible(stateAccount)
}

// ModelStateAccountServingEligible is the shared account eligibility decision
// for model presentation and gateway serving projections.
func ModelStateAccountServingEligible(stateAccount StateAccount) bool {
	account := stateAccount.Account
	return account.Validate() == nil && ProviderCredentialUsable(stateAccount.Credential) &&
		!account.ManualInactive &&
		account.AuthenticationState == accounts.AuthenticationReady &&
		account.SetupState == accounts.SetupReady &&
		account.SetupReason == ""
}

func modelAccountKey(
	providerID accounts.ProviderID,
	accountID accounts.AccountID,
) string {
	return providerID.String() + "\x00" + accountID.String()
}

func projectModelPresentationRow(
	providerID accounts.ProviderID,
	merged corecatalog.MergedVariant,
) (ModelPresentationRow, error) {
	if merged.Validate() != nil {
		return ModelPresentationRow{}, ErrModelPresentationRowInvalid
	}
	variant := merged.Variant()
	row := ModelPresentationRow{
		ProviderID:               providerID,
		HostModelID:              variant.HostModelID(),
		ProviderModelID:          variant.ProviderModelID(),
		UpstreamExecutionModelID: variant.UpstreamExecutionModelID(),
		FamilyID:                 variant.FamilyID(),
		Capabilities:             variant.Capabilities(),
		Freshness:                variant.Freshness(),
	}
	if value, present := variant.DisplayName().Value(); present {
		row.DisplayName = &value
	}
	if value, present := variant.ContextTokenLimit().Value(); present {
		row.ContextTokenLimit = &value
	}
	if value, present := variant.OutputTokenLimit().Value(); present {
		row.OutputTokenLimit = &value
	}
	if err := row.Validate(); err != nil {
		return ModelPresentationRow{}, err
	}
	return row, nil
}
