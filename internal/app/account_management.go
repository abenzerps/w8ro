package app

import (
	"context"
	"encoding/base64"
	"sort"
	"time"

	"github.com/abenzerps/w8ro/internal/core/accounts"
)

// AccountFact is the bounded, credential-free account view used by the
// composition harness. The CLI layer owns the canonical representation.
type AccountFact struct {
	AccountID  accounts.AccountID
	ProviderID accounts.ProviderID
	Kind       accounts.AccountKind
	Enabled    bool
}

// RuntimeActivationConsumer borrows managementKey only for the callback
// duration. It must not retain or mutate the key bytes.
type RuntimeActivationConsumer func(
	context.Context,
	accounts.AccountID,
	[]byte,
) error

// AccountManagement owns local account list/delete and activation
// preparation. The running gateway remains the sole owner of runtime routing
// validation and mutation.
type AccountManagement struct {
	repository StateRepository
	clock      func() time.Time
}

func NewAccountManagement(
	repository StateRepository,
	clock func() time.Time,
) (*AccountManagement, error) {
	if nilStateRepository(repository) || clock == nil {
		return nil, accountUnavailable()
	}
	return &AccountManagement{
		repository: repository,
		clock:      clock,
	}, nil
}

func (management *AccountManagement) List(
	ctx context.Context,
) (facts []AccountFact, err error) {
	var snapshot StateSnapshot
	defer func() {
		disposeStateCredentials(&snapshot)
	}()
	if management == nil || nilStateRepository(management.repository) || ctx == nil {
		return nil, accountUnavailable()
	}
	if err := ctx.Err(); err != nil {
		return nil, accountUnavailable()
	}
	snapshot, err = management.repository.Load(ctx)
	if err != nil || snapshot.Validate() != nil {
		return nil, accountUnavailable()
	}
	facts = make([]AccountFact, len(snapshot.Accounts))
	for index, value := range snapshot.Accounts {
		facts[index] = AccountFact{
			AccountID:  value.Account.ID,
			ProviderID: value.Account.ProviderID,
			Kind:       value.Account.Kind,
			Enabled:    !value.Account.ManualInactive,
		}
	}
	sort.Slice(facts, func(left, right int) bool {
		return facts[left].AccountID.String() < facts[right].AccountID.String()
	})
	return facts, nil
}

func (management *AccountManagement) Delete(
	ctx context.Context,
	accountID accounts.AccountID,
) (err error) {
	var snapshot StateSnapshot
	var result CommitResult
	defer disposeStateCredentials(&result.Snapshot)
	defer disposeStateCredentials(&snapshot)
	if management == nil || nilStateRepository(management.repository) || ctx == nil ||
		accountID.Validate() != nil {
		return accountUnavailable()
	}
	if err := ctx.Err(); err != nil {
		return accountUnavailable()
	}
	snapshot, err = management.repository.Load(ctx)
	if err != nil || snapshot.Validate() != nil {
		return accountUnavailable()
	}
	index := -1
	for candidate := range snapshot.Accounts {
		if snapshot.Accounts[candidate].Account.ID == accountID {
			index = candidate
			break
		}
	}
	if index < 0 {
		return accountUnavailable()
	}
	expectedGeneration := snapshot.Accounts[index].Account.CredentialGeneration
	next := make([]StateAccount, 0, len(snapshot.Accounts)-1)
	next = append(next, snapshot.Accounts[:index]...)
	next = append(next, snapshot.Accounts[index+1:]...)
	commitContext, cancel := context.WithTimeout(ctx, accountCommitTimeout)
	defer cancel()
	result, err = management.repository.Commit(commitContext, CommitRequest{
		ExpectedRevision:    snapshot.Revision,
		Accounts:            next,
		PlatformCredentials: append([]PlatformCredential(nil), snapshot.PlatformCredentials...),
		AccountGenerationPreconditions: []AccountGenerationPrecondition{{
			AccountID: accountID, ExpectedPresence: true, ExpectedGeneration: &expectedGeneration,
		}},
	})
	if err != nil || !result.Changed {
		return accountUnavailable()
	}
	return nil
}

func (management *AccountManagement) Enable(
	ctx context.Context,
	accountID accounts.AccountID,
) error {
	return management.setManualInactive(ctx, accountID, false)
}

func (management *AccountManagement) Disable(
	ctx context.Context,
	accountID accounts.AccountID,
) error {
	return management.setManualInactive(ctx, accountID, true)
}

func (management *AccountManagement) setManualInactive(
	ctx context.Context,
	accountID accounts.AccountID,
	manualInactive bool,
) (err error) {
	var snapshot StateSnapshot
	var result CommitResult
	defer disposeStateCredentials(&result.Snapshot)
	defer disposeStateCredentials(&snapshot)
	if management == nil || nilStateRepository(management.repository) ||
		management.clock == nil || ctx == nil || accountID.Validate() != nil {
		return accountUnavailable()
	}
	if err := ctx.Err(); err != nil {
		return accountUnavailable()
	}
	snapshot, err = management.repository.Load(ctx)
	if err != nil || snapshot.Validate() != nil {
		return accountUnavailable()
	}
	index := -1
	for candidate := range snapshot.Accounts {
		if snapshot.Accounts[candidate].Account.ID == accountID {
			index = candidate
			break
		}
	}
	if index < 0 {
		return accountUnavailable()
	}
	if snapshot.Accounts[index].Account.ManualInactive == manualInactive {
		return nil
	}
	timestamp, err := accounts.ParseTimestamp(
		management.clock().UTC().Format(time.RFC3339Nano),
	)
	if err != nil ||
		!timestamp.Time().After(snapshot.Accounts[index].Account.UpdatedAt.Time()) {
		return accountTransient()
	}
	expectedGeneration := snapshot.Accounts[index].Account.CredentialGeneration
	next := append([]StateAccount(nil), snapshot.Accounts...)
	next[index].Account.ManualInactive = manualInactive
	next[index].Account.UpdatedAt = timestamp
	commitContext, cancel := context.WithTimeout(ctx, accountCommitTimeout)
	defer cancel()
	result, err = management.repository.Commit(commitContext, CommitRequest{
		ExpectedRevision:    snapshot.Revision,
		Accounts:            next,
		PlatformCredentials: append([]PlatformCredential(nil), snapshot.PlatformCredentials...),
		AccountGenerationPreconditions: []AccountGenerationPrecondition{{
			AccountID: accountID, ExpectedPresence: true, ExpectedGeneration: &expectedGeneration,
		}},
	})
	if err != nil || !result.Changed {
		return accountTransient()
	}
	return nil
}

func (management *AccountManagement) Activate(
	ctx context.Context,
	accountID accounts.AccountID,
	consumer RuntimeActivationConsumer,
) (err error) {
	var snapshot StateSnapshot
	defer func() {
		disposeStateCredentials(&snapshot)
	}()
	if management == nil || nilStateRepository(management.repository) || ctx == nil ||
		accountID.Validate() != nil || consumer == nil {
		return runtimeUnavailable()
	}
	if err := ctx.Err(); err != nil {
		return runtimeUnavailable()
	}
	snapshot, err = management.repository.Load(ctx)
	if err != nil || snapshot.Validate() != nil {
		return runtimeUnavailable()
	}
	accountReady := false
	for _, value := range snapshot.Accounts {
		if value.Account.ID != accountID {
			continue
		}
		accountReady = ModelStateAccountServingEligible(value)
		break
	}
	if !accountReady {
		return runtimeUnavailable()
	}
	if snapshot.SchemaVersion != 2 || snapshot.ManagementCredential == nil ||
		snapshot.ManagementCredential.Validate() != nil {
		return runtimeUnavailable()
	}
	callbackCount := 0
	useErr := snapshot.ManagementCredential.UseBytes(func(rawMgmt []byte) error {
		if len(rawMgmt) < 32 || len(rawMgmt) > 64 {
			return runtimeUnavailable()
		}
		encodedLen := base64.RawURLEncoding.EncodedLen(len(rawMgmt))
		encodedBuf := make([]byte, encodedLen)
		defer clear(encodedBuf)
		base64.RawURLEncoding.Encode(encodedBuf, rawMgmt)

		callbackCount++
		if callbackCount != 1 {
			return runtimeUnavailable()
		}
		return consumer(ctx, accountID, encodedBuf)
	})
	if useErr != nil || callbackCount != 1 {
		return runtimeUnavailable()
	}
	return nil
}

type safeAccountCommandError struct{ code string }

func (err safeAccountCommandError) Error() string { return err.code }

func accountUnavailable() error { return safeAccountCommandError{code: "account_unavailable"} }

func accountTransient() error { return safeAccountCommandError{code: "transient"} }

func runtimeUnavailable() error { return safeAccountCommandError{code: "runtime_unavailable"} }
