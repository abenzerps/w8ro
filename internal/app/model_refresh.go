package app

import (
	"context"
	"errors"
	"sort"

	"github.com/abenzerps/w8ro/internal/core/accounts"
)

var (
	ErrModelRefreshUseCaseInvalid       = errors.New("model_refresh_use_case_invalid")
	ErrModelRefreshCapabilityIneligible = errors.New("model_refresh_capability_ineligible")
)

type ModelRefreshOutcome uint8

const (
	ModelRefreshOutcomeInvalid ModelRefreshOutcome = iota
	ModelRefreshOutcomeRefreshed
	ModelRefreshOutcomePartial
	ModelRefreshOutcomeUnavailable
	ModelRefreshOutcomeUncertain
	ModelRefreshOutcomeCompatibilityUpdateRequired
)

func (outcome ModelRefreshOutcome) valid() bool {
	switch outcome {
	case ModelRefreshOutcomeCompatibilityUpdateRequired, ModelRefreshOutcomeRefreshed,
		ModelRefreshOutcomePartial,
		ModelRefreshOutcomeUnavailable,
		ModelRefreshOutcomeUncertain:
		return true
	default:
		return false
	}
}

type ModelRefreshResult struct {
	outcome ModelRefreshOutcome
}

func NewModelRefreshResult(outcome ModelRefreshOutcome) (ModelRefreshResult, error) {
	if !outcome.valid() {
		return ModelRefreshResult{}, ErrModelRefreshUseCaseInvalid
	}
	return ModelRefreshResult{outcome: outcome}, nil
}

func (result ModelRefreshResult) Outcome() ModelRefreshOutcome { return result.outcome }

func (result ModelRefreshResult) Validate() error {
	if !result.outcome.valid() {
		return ErrModelRefreshUseCaseInvalid
	}
	return nil
}

type ModelRefreshStateLoader interface {
	Load(context.Context) (StateSnapshot, error)
}

type ModelRefreshCapabilityResolver interface {
	ResolveModelSource(
		accounts.ProviderID,
		accounts.AccountKind,
	) (ModelSource, error)
}

type ModelRefreshCatalogRefresher interface {
	RefreshAccountCatalogResult(
		context.Context,
		accounts.AccountID,
	) CatalogRefreshResult
}

type ModelRefreshUseCase struct {
	state       ModelRefreshStateLoader
	capability  ModelRefreshCapabilityResolver
	coordinator ModelRefreshCatalogRefresher
}

func NewModelRefreshUseCase(
	state ModelRefreshStateLoader,
	capability ModelRefreshCapabilityResolver,
	coordinator ModelRefreshCatalogRefresher,
) (*ModelRefreshUseCase, error) {
	if isNil(state) || isNil(capability) || isNil(coordinator) {
		return nil, ErrModelRefreshUseCaseInvalid
	}
	return &ModelRefreshUseCase{
		state:       state,
		capability:  capability,
		coordinator: coordinator,
	}, nil
}

type modelRefreshPlanStatus uint8

const (
	modelRefreshPlanInvalid modelRefreshPlanStatus = iota
	modelRefreshPlanReady
	modelRefreshPlanUnavailable
)

type modelRefreshPlan struct {
	status     modelRefreshPlanStatus
	accountIDs []accounts.AccountID
}

func (useCase *ModelRefreshUseCase) Refresh(
	ctx context.Context,
	targetAccountID *accounts.AccountID,
) ModelRefreshResult {
	result := modelRefreshResult(ModelRefreshOutcomeUnavailable)
	var snapshot StateSnapshot
	defer func() {
		disposeStateCredentials(&snapshot)
	}()

	if useCase == nil || isNil(useCase.state) || isNil(useCase.capability) ||
		isNil(useCase.coordinator) || ctx == nil || ctx.Err() != nil {
		return result
	}
	if targetAccountID != nil && targetAccountID.Validate() != nil {
		return result
	}

	loaded, err := useCase.state.Load(ctx)
	snapshot = loaded
	if err != nil || snapshot.Validate() != nil {
		return result
	}

	plan := useCase.plan(snapshot, targetAccountID)
	if plan.status != modelRefreshPlanReady {
		return result
	}
	if len(plan.accountIDs) == 0 {
		return modelRefreshResult(ModelRefreshOutcomeRefreshed)
	}

	succeeded := 0
	failed := 0
	unknown := false
	for _, accountID := range plan.accountIDs {
		if ctx.Err() != nil {
			unknown = true
			break
		}
		attempt := useCase.coordinator.RefreshAccountCatalogResult(ctx, accountID)
		if attempt.Validate() != nil {
			unknown = true
			continue
		}
		if attempt.TerminalStatus() == CatalogRefreshTerminalDefiniteFailure &&
			isLifecycleClassification(attempt.Err(), ProviderLifecycleCompatibilityUpdateRequired) {
			return modelRefreshResult(ModelRefreshOutcomeCompatibilityUpdateRequired)
		}
		switch attempt.TerminalStatus() {
		case CatalogRefreshTerminalSucceeded:
			if attempt.Err() != nil {
				unknown = true
				continue
			}
			succeeded++
		case CatalogRefreshTerminalDefiniteFailure:
			if attempt.Err() == nil {
				unknown = true
				continue
			}
			failed++
		case CatalogRefreshTerminalOutcomeUnknown:
			unknown = true
		default:
			unknown = true
		}
	}

	if unknown {
		return modelRefreshResult(ModelRefreshOutcomeUncertain)
	}
	if succeeded > 0 && failed > 0 {
		return modelRefreshResult(ModelRefreshOutcomePartial)
	}
	if failed > 0 {
		return modelRefreshResult(ModelRefreshOutcomeUnavailable)
	}
	return modelRefreshResult(ModelRefreshOutcomeRefreshed)
}

func (useCase *ModelRefreshUseCase) plan(
	snapshot StateSnapshot,
	targetAccountID *accounts.AccountID,
) modelRefreshPlan {
	ordered := append([]StateAccount(nil), snapshot.Accounts...)
	sort.Slice(ordered, func(left, right int) bool {
		return ordered[left].Account.ID.String() < ordered[right].Account.ID.String()
	})

	if targetAccountID != nil {
		for _, stateAccount := range ordered {
			account := stateAccount.Account
			if account.ID != *targetAccountID {
				continue
			}
			if !ProviderCredentialUsable(stateAccount.Credential) {
				return modelRefreshPlan{status: modelRefreshPlanUnavailable}
			}
			source, err := useCase.capability.ResolveModelSource(
				account.ProviderID,
				account.Kind,
			)
			if err != nil || nilModelSource(source) {
				return modelRefreshPlan{status: modelRefreshPlanUnavailable}
			}
			return modelRefreshPlan{
				status:     modelRefreshPlanReady,
				accountIDs: []accounts.AccountID{account.ID},
			}
		}
		return modelRefreshPlan{status: modelRefreshPlanUnavailable}
	}

	plan := modelRefreshPlan{status: modelRefreshPlanReady}
	for _, stateAccount := range ordered {
		account := stateAccount.Account
		if !ProviderCredentialUsable(stateAccount.Credential) {
			continue
		}
		source, err := useCase.capability.ResolveModelSource(
			account.ProviderID,
			account.Kind,
		)
		if err != nil {
			if modelRefreshCapabilityIneligible(err) {
				continue
			}
			return modelRefreshPlan{status: modelRefreshPlanUnavailable}
		}
		if nilModelSource(source) {
			return modelRefreshPlan{status: modelRefreshPlanUnavailable}
		}
		plan.accountIDs = append(plan.accountIDs, account.ID)
	}
	return plan
}

func modelRefreshCapabilityIneligible(err error) bool {
	var registryErr safeProviderRegistryError
	return errors.Is(err, ErrModelRefreshCapabilityIneligible) ||
		(errors.As(err, &registryErr) &&
			registryErr.code == "provider_capability_unavailable")
}

func modelRefreshResult(outcome ModelRefreshOutcome) ModelRefreshResult {
	return ModelRefreshResult{outcome: outcome}
}
