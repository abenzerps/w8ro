package app

import "github.com/abenzerps/w8ro/internal/core/accounts"

type AccountReadinessOutcome string

const (
	AccountAuthorizationSucceeded      AccountReadinessOutcome = "authorization_succeeded"
	AccountPersisted                   AccountReadinessOutcome = "account_persisted"
	AccountCatalogReady                AccountReadinessOutcome = "catalog_ready"
	AccountCatalogRefreshNeeded        AccountReadinessOutcome = "catalog_refresh_needed"
	AccountModelsNotReady              AccountReadinessOutcome = "models_not_ready"
	AccountCompatibilityUpdateRequired AccountReadinessOutcome = "compatibility_update_required"
)

func (outcome AccountReadinessOutcome) String() string { return string(outcome) }

func (outcome AccountReadinessOutcome) terminal() bool {
	switch outcome {
	case AccountCompatibilityUpdateRequired, AccountCatalogReady, AccountCatalogRefreshNeeded, AccountModelsNotReady:
		return true
	default:
		return false
	}
}

// AccountLifecycleOutcome preserves completed add/reauth stages in observable
// order. A failure may carry authorization_succeeded without account_persisted;
// a durable commit is completed with exactly one terminal catalog outcome.
type AccountLifecycleOutcome struct {
	accountID accounts.AccountID
	account   accounts.Account
	outcomes  [3]AccountReadinessOutcome
	count     uint8
}

func NewCompletedAccountLifecycleOutcome(
	account accounts.Account,
	terminal AccountReadinessOutcome,
) (AccountLifecycleOutcome, error) {
	if account.Validate() != nil {
		return AccountLifecycleOutcome{}, invalidContract(
			"account_lifecycle_outcome",
			"valid persisted account is required",
		)
	}
	result := newAuthorizedAccountLifecycleOutcome(account.ID).
		withPersistedAccount(account)
	return result.WithCatalogOutcome(terminal)
}

func newAuthorizedAccountLifecycleOutcome(
	accountID accounts.AccountID,
) AccountLifecycleOutcome {
	if accountID.Validate() != nil {
		return AccountLifecycleOutcome{}
	}
	return AccountLifecycleOutcome{
		accountID: accountID,
		outcomes:  [3]AccountReadinessOutcome{AccountAuthorizationSucceeded},
		count:     1,
	}
}

func (result AccountLifecycleOutcome) withPersistedAccount(
	account accounts.Account,
) AccountLifecycleOutcome {
	if result.count != 1 || result.outcomes[0] != AccountAuthorizationSucceeded ||
		account.Validate() != nil || account.ID != result.accountID {
		return AccountLifecycleOutcome{}
	}
	result.account = account
	result.outcomes[1] = AccountPersisted
	result.count = 2
	return result
}

func (result AccountLifecycleOutcome) WithCatalogOutcome(
	outcome AccountReadinessOutcome,
) (AccountLifecycleOutcome, error) {
	if result.count != 2 || result.outcomes[0] != AccountAuthorizationSucceeded ||
		result.outcomes[1] != AccountPersisted || result.account.Validate() != nil ||
		result.account.ID != result.accountID || !outcome.terminal() {
		return AccountLifecycleOutcome{}, invalidContract(
			"account_lifecycle_outcome",
			"persisted result and terminal catalog outcome are required",
		)
	}
	result.outcomes[2] = outcome
	result.count = 3
	return result, nil
}

func (result AccountLifecycleOutcome) AccountID() (accounts.AccountID, bool) {
	return result.accountID, result.count > 0 && result.accountID.Validate() == nil
}

func (result AccountLifecycleOutcome) Account() (accounts.Account, bool) {
	return result.account, result.count >= 2 && result.account.Validate() == nil &&
		result.account.ID == result.accountID
}

func (result AccountLifecycleOutcome) Outcomes() []AccountReadinessOutcome {
	if result.count == 0 || result.count > uint8(len(result.outcomes)) {
		return nil
	}
	return append([]AccountReadinessOutcome(nil), result.outcomes[:result.count]...)
}

func (result AccountLifecycleOutcome) Terminal() (AccountReadinessOutcome, bool) {
	if result.count != 3 || !result.outcomes[2].terminal() {
		return "", false
	}
	return result.outcomes[2], true
}
