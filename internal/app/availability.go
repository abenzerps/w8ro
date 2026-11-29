package app

import (
	"context"
	"errors"

	"github.com/abenzerps/w8ro/internal/core/accounts"
)

var (
	ErrAvailabilityProjectionInvalid = errors.New("availability_projection_invalid")
	ErrAvailabilityUnavailable       = errors.New("availability_unavailable")
)

// ExecutionCapabilityResolver reports whether a provider/account-kind pair
// owns an executable runtime capability. The projection never calls the
// returned executor.
type ExecutionCapabilityResolver interface {
	ResolveExecutor(
		accounts.ProviderID,
		accounts.AccountKind,
	) (Executor, error)
}

// AvailabilityProjection is the credential-free, read-only account count used
// by presentation adapters. Its only observable result is a safe integer.
type AvailabilityProjection struct {
	models    *ModelServingProjectionUseCase
	execution ExecutionCapabilityResolver
}

func NewAvailabilityProjection(
	models *ModelServingProjectionUseCase,
	execution ExecutionCapabilityResolver,
) (*AvailabilityProjection, error) {
	if models == nil || isNil(execution) {
		return nil, ErrAvailabilityProjectionInvalid
	}
	return &AvailabilityProjection{
		models:    models,
		execution: execution,
	}, nil
}

func (projection *AvailabilityProjection) AvailableAccountCount(
	ctx context.Context,
) (int, error) {
	if projection == nil || projection.models == nil || isNil(projection.execution) ||
		ctx == nil || ctx.Err() != nil {
		return 0, ErrAvailabilityProjectionInvalid
	}

	serving, err := projection.models.Execute(ctx)
	if err != nil {
		return 0, ErrAvailabilityUnavailable
	}
	available := make(map[string]struct{})
	for _, fact := range serving.Accounts() {
		if !modelServingAccountFactValid(fact) {
			return 0, ErrAvailabilityUnavailable
		}
		if !fact.Serving() {
			continue
		}
		account := fact.Account()
		if executor, resolveErr := projection.execution.ResolveExecutor(
			account.ProviderID,
			account.Kind,
		); resolveErr != nil || isNil(executor) {
			continue
		}
		key := modelAccountKey(account.ProviderID, account.ID)
		if _, duplicate := available[key]; duplicate {
			return 0, ErrAvailabilityUnavailable
		}
		available[key] = struct{}{}
	}
	return len(available), nil
}

func modelServingAccountFactValid(fact ModelServingAccount) bool {
	return fact.Account().Validate() == nil
}

// ModelServingProjectionHasServingAccount applies the account consumer
// invariant to an already-final projection. It never re-reads catalog/state or
// reconstructs semantic, merge, collision, or execution facts.
func ModelServingProjectionHasServingAccount(
	projection ModelServingProjection,
	target accounts.Account,
) bool {
	if target.Validate() != nil {
		return false
	}
	found := false
	for _, fact := range projection.Accounts() {
		if !modelServingAccountFactValid(fact) {
			return false
		}
		account := fact.Account()
		if account.ProviderID != target.ProviderID || account.ID != target.ID {
			continue
		}
		if found || account.Kind != target.Kind || account.ScopeKey != target.ScopeKey ||
			!fact.Serving() {
			return false
		}
		found = true
	}
	return found
}
