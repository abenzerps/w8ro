package app

import (
	"context"
	"errors"

	"github.com/abenzerps/w8ro/internal/core/accounts"
)

var (
	ErrAccountReadinessProjectionInvalid = errors.New("account_readiness_projection_invalid")
	ErrAccountReadinessUnavailable       = errors.New("account_readiness_unavailable")
)

type AccountAuthenticationReadiness string

const (
	AccountAuthenticationReady          AccountAuthenticationReadiness = "ready"
	AccountAuthenticationActionRequired AccountAuthenticationReadiness = "action_required"
)

type AccountSetupReadiness string

const (
	AccountSetupReady          AccountSetupReadiness = "ready"
	AccountSetupActionRequired AccountSetupReadiness = "action_required"
)

type AccountReadinessFact struct {
	AccountID       accounts.AccountID
	DisplayLabel    string
	Enabled         bool
	Authentication  AccountAuthenticationReadiness
	Setup           AccountSetupReadiness
	ActivationReady bool
}

type AccountReadinessProjection struct {
	stateRepo StateRepository
}

func NewAccountReadinessProjection(
	stateRepo StateRepository,
) (*AccountReadinessProjection, error) {
	if nilStateRepository(stateRepo) {
		return nil, ErrAccountReadinessProjectionInvalid
	}
	return &AccountReadinessProjection{stateRepo: stateRepo}, nil
}

func (projection *AccountReadinessProjection) Readiness(
	ctx context.Context,
) (facts []AccountReadinessFact, err error) {
	var snapshot StateSnapshot
	defer func() {
		disposeStateCredentials(&snapshot)
	}()
	if projection == nil || nilStateRepository(projection.stateRepo) ||
		ctx == nil || ctx.Err() != nil {
		return nil, ErrAccountReadinessProjectionInvalid
	}
	snapshot, err = projection.stateRepo.Load(ctx)
	if err != nil || snapshot.Validate() != nil {
		return nil, ErrAccountReadinessUnavailable
	}
	return ProjectAccountReadiness(snapshot), nil
}

// ProjectAccountReadiness maps validated snapshot accounts to readiness facts
// without performing network I/O or durable mutations.
func ProjectAccountReadiness(snapshot StateSnapshot) []AccountReadinessFact {
	facts := make([]AccountReadinessFact, len(snapshot.Accounts))
	for index, stateAccount := range snapshot.Accounts {
		account := stateAccount.Account
		facts[index] = AccountReadinessFact{
			AccountID:       account.ID,
			DisplayLabel:    account.DisplayLabel.String(),
			Enabled:         !account.ManualInactive,
			Authentication:  authenticationReadiness(stateAccount),
			Setup:           setupReadiness(account.SetupState),
			ActivationReady: modelStateAccountEligible(stateAccount),
		}
	}
	return facts
}

func authenticationReadiness(
	stateAccount StateAccount,
) AccountAuthenticationReadiness {
	if stateAccount.Account.AuthenticationState == accounts.AuthenticationReady &&
		ProviderCredentialUsable(stateAccount.Credential) {
		return AccountAuthenticationReady
	}
	return AccountAuthenticationActionRequired
}

func setupReadiness(state accounts.SetupState) AccountSetupReadiness {
	if state == accounts.SetupReady {
		return AccountSetupReady
	}
	return AccountSetupActionRequired
}
