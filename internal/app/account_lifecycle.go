package app

import (
	"context"
	"errors"
	"math"
	"reflect"
	"time"

	"github.com/abenzerps/w8ro/internal/core/accounts"
)

const accountCommitTimeout = 5 * time.Second

// AccountLifecycle coordinates provider setup outside the state lock and one
// bounded CAS commit. It never retries provider interaction after a conflict.
type AccountLifecycle struct {
	repository StateRepository
	registry   *ProviderRegistry
	clock      func() time.Time
}

func NewAccountLifecycle(
	repository StateRepository,
	registry *ProviderRegistry,
	clock func() time.Time,
) (*AccountLifecycle, error) {
	if nilStateRepository(repository) || registry == nil || clock == nil {
		return nil, accountLifecycleError()
	}
	return &AccountLifecycle{repository: repository, registry: registry, clock: clock}, nil
}

func (lifecycle *AccountLifecycle) Add(
	ctx context.Context,
	providerID accounts.ProviderID,
	request AddAccountRequest,
	interaction SetupInteraction,
) (account accounts.Account, err error) {
	account, _, err = lifecycle.addWithReadiness(ctx, providerID, request, interaction)
	if err != nil {
		return accounts.Account{}, err
	}
	return account, nil
}

func (lifecycle *AccountLifecycle) AddWithReadiness(
	ctx context.Context,
	providerID accounts.ProviderID,
	request AddAccountRequest,
	interaction SetupInteraction,
) (AccountLifecycleOutcome, error) {
	_, readiness, err := lifecycle.addWithReadiness(ctx, providerID, request, interaction)
	return readiness, err
}

func (lifecycle *AccountLifecycle) addWithReadiness(
	ctx context.Context,
	providerID accounts.ProviderID,
	request AddAccountRequest,
	interaction SetupInteraction,
) (account accounts.Account, readiness AccountLifecycleOutcome, err error) {
	var connection *AccountConnection
	var snapshot StateSnapshot
	var result CommitResult
	defer disposeStateCredentials(&result.Snapshot)
	defer disposeStateCredentials(&snapshot)
	defer func() { connection.Dispose() }()
	if lifecycle == nil || ctx == nil || providerID.Validate() != nil || request.Validate() != nil ||
		nilSetupInteraction(interaction) {
		return accounts.Account{}, readiness, accountLifecycleError()
	}
	if err := ctx.Err(); err != nil {
		return accounts.Account{}, readiness, err
	}
	connector, err := lifecycle.registry.ResolveAccountConnector(
		providerID, request.Kind(), ProviderCapabilityAdd,
	)
	if err != nil {
		return accounts.Account{}, readiness, accountLifecycleError()
	}
	connection, err = connector.Add(ctx, request, interaction)
	if err != nil {
		return accounts.Account{}, readiness, normalizeAccountLifecycleError(err)
	}
	accountID, err := accounts.DeriveAccountID(
		providerID, request.Kind(), connection.Identity(), connection.Scope(),
	)
	if err != nil {
		return accounts.Account{}, readiness, accountLifecycleError()
	}
	readiness = newAuthorizedAccountLifecycleOutcome(accountID)
	addScope := connection.Scope()
	addDisplay := connection.DisplayLabel()
	credential, err := connection.TakeCredential()
	if err != nil {
		return accounts.Account{}, readiness, accountLifecycleError()
	}
	connection.Dispose()
	connection = nil
	ownedCredential := credential
	defer func() { safeDisposeProviderCredential(ownedCredential) }()

	snapshot, err = lifecycle.repository.Load(ctx)
	if err != nil || snapshot.Validate() != nil {
		return accounts.Account{}, readiness, normalizeAccountLifecycleError(err)
	}
	for _, existing := range snapshot.Accounts {
		if existing.Account.ID == accountID {
			return accounts.Account{}, readiness, accountLifecycleError()
		}
	}
	timestamp, err := lifecycle.timestamp()
	if err != nil {
		return accounts.Account{}, readiness, accountLifecycleError()
	}
	generation, _ := accounts.NewGeneration(1)
	account = accounts.Account{
		ID:                   accountID,
		ProviderID:           providerID,
		Kind:                 request.Kind(),
		ScopeKey:             addScope,
		DisplayLabel:         addDisplay,
		AuthenticationState:  accounts.AuthenticationReady,
		SetupState:           accounts.SetupReady,
		CredentialGeneration: generation,
		CreatedAt:            timestamp,
		UpdatedAt:            timestamp,
	}
	if account.Validate() != nil {
		return accounts.Account{}, readiness, accountLifecycleError()
	}
	codec, err := lifecycle.registry.ResolveCredentialCodec(providerID)
	if err != nil || codec.Validate(account, credential) != nil {
		return accounts.Account{}, readiness, accountLifecycleError()
	}
	next := append([]StateAccount(nil), snapshot.Accounts...)
	next = append(next, StateAccount{Account: account, Credential: credential})
	requestCommit := CommitRequest{
		ExpectedRevision:    snapshot.Revision,
		Accounts:            next,
		PlatformCredentials: append([]PlatformCredential(nil), snapshot.PlatformCredentials...),
		AccountGenerationPreconditions: []AccountGenerationPrecondition{{
			AccountID: accountID, ExpectedPresence: false,
		}},
	}
	result, err = lifecycle.commit(ctx, requestCommit)
	if err != nil || !result.Changed {
		return accounts.Account{}, readiness, normalizeAccountLifecycleError(err)
	}
	ownedCredential = nil
	// The credential in request is still caller-owned; release it after the
	// synchronous commit. Loaded credentials are released by snapshot cleanup.
	safeDisposeProviderCredential(credential)
	readiness = readiness.withPersistedAccount(account)
	return account, readiness, nil
}

func (lifecycle *AccountLifecycle) Reauthenticate(
	ctx context.Context,
	accountID accounts.AccountID,
	interaction SetupInteraction,
) (account accounts.Account, err error) {
	account, _, err = lifecycle.reauthenticateWithReadiness(ctx, accountID, interaction)
	if err != nil {
		return accounts.Account{}, err
	}
	return account, nil
}

func (lifecycle *AccountLifecycle) ReauthenticateWithReadiness(
	ctx context.Context,
	accountID accounts.AccountID,
	interaction SetupInteraction,
) (AccountLifecycleOutcome, error) {
	_, readiness, err := lifecycle.reauthenticateWithReadiness(ctx, accountID, interaction)
	return readiness, err
}

func (lifecycle *AccountLifecycle) reauthenticateWithReadiness(
	ctx context.Context,
	accountID accounts.AccountID,
	interaction SetupInteraction,
) (account accounts.Account, readiness AccountLifecycleOutcome, err error) {
	var connection *AccountConnection
	var snapshot StateSnapshot
	var result CommitResult
	defer disposeStateCredentials(&result.Snapshot)
	defer disposeStateCredentials(&snapshot)
	defer func() { connection.Dispose() }()
	if lifecycle == nil || ctx == nil || accountID.Validate() != nil || nilSetupInteraction(interaction) {
		return accounts.Account{}, readiness, accountLifecycleError()
	}
	snapshot, err = lifecycle.repository.Load(ctx)
	if err != nil || snapshot.Validate() != nil {
		return accounts.Account{}, readiness, normalizeAccountLifecycleError(err)
	}
	index := -1
	for candidateIndex := range snapshot.Accounts {
		if snapshot.Accounts[candidateIndex].Account.ID == accountID {
			index = candidateIndex
			break
		}
	}
	if index < 0 {
		return accounts.Account{}, readiness, accountLifecycleError()
	}
	current := snapshot.Accounts[index].Account
	connector, err := lifecycle.registry.ResolveAccountConnector(
		current.ProviderID, current.Kind, ProviderCapabilityReauthenticate,
	)
	if err != nil {
		return accounts.Account{}, readiness, accountLifecycleError()
	}
	connection, err = connector.Reauthenticate(ctx, current, interaction)
	if err != nil {
		return accounts.Account{}, readiness, normalizeAccountLifecycleError(err)
	}
	derived, deriveErr := accounts.DeriveAccountID(
		current.ProviderID, current.Kind, connection.Identity(), connection.Scope(),
	)
	if deriveErr != nil || derived != current.ID || connection.Scope() != current.ScopeKey {
		return accounts.Account{}, readiness, accountLifecycleError()
	}
	readiness = newAuthorizedAccountLifecycleOutcome(current.ID)
	connectionDisplay := connection.DisplayLabel()
	credential, err := connection.TakeCredential()
	if err != nil {
		return accounts.Account{}, readiness, accountLifecycleError()
	}
	connection.Dispose()
	connection = nil
	ownedCredential := credential
	defer func() { safeDisposeProviderCredential(ownedCredential) }()
	if current.CredentialGeneration.Uint64() == math.MaxUint64 {
		return accounts.Account{}, readiness, accountLifecycleError()
	}
	generation, _ := accounts.NewGeneration(current.CredentialGeneration.Uint64() + 1)
	timestamp, err := lifecycle.timestamp()
	if err != nil || timestamp.Time().Before(current.CreatedAt.Time()) {
		return accounts.Account{}, readiness, accountLifecycleError()
	}
	account = current
	account.DisplayLabel = connectionDisplay
	account.AuthenticationState = accounts.AuthenticationReady
	account.SetupState = accounts.SetupReady
	account.SetupReason = ""
	account.CredentialGeneration = generation
	account.UpdatedAt = timestamp
	if account.Validate() != nil {
		return accounts.Account{}, readiness, accountLifecycleError()
	}
	codec, err := lifecycle.registry.ResolveCredentialCodec(current.ProviderID)
	if err != nil || codec.Validate(account, credential) != nil {
		return accounts.Account{}, readiness, accountLifecycleError()
	}
	next := append([]StateAccount(nil), snapshot.Accounts...)
	next[index] = StateAccount{Account: account, Credential: credential}
	expectedGeneration := current.CredentialGeneration
	result, err = lifecycle.commit(ctx, CommitRequest{
		ExpectedRevision:    snapshot.Revision,
		Accounts:            next,
		PlatformCredentials: append([]PlatformCredential(nil), snapshot.PlatformCredentials...),
		AccountGenerationPreconditions: []AccountGenerationPrecondition{{
			AccountID: current.ID, ExpectedPresence: true, ExpectedGeneration: &expectedGeneration,
		}},
	})
	if err != nil || !result.Changed {
		return accounts.Account{}, readiness, normalizeAccountLifecycleError(err)
	}
	ownedCredential = nil
	safeDisposeProviderCredential(credential)
	readiness = readiness.withPersistedAccount(account)
	return account, readiness, nil
}

func (lifecycle *AccountLifecycle) commit(ctx context.Context, request CommitRequest) (CommitResult, error) {
	commitContext, cancel := context.WithTimeout(ctx, accountCommitTimeout)
	defer cancel()
	return lifecycle.repository.Commit(commitContext, request)
}

func (lifecycle *AccountLifecycle) timestamp() (accounts.Timestamp, error) {
	value := lifecycle.clock().UTC().Format(time.RFC3339Nano)
	return accounts.ParseTimestamp(value)
}

func disposeStateCredentials(snapshot *StateSnapshot) {
	if snapshot == nil {
		return
	}
	snapshot.Dispose()
}

func nilStateRepository(value StateRepository) bool {
	if value == nil {
		return true
	}
	reflected := reflect.ValueOf(value)
	switch reflected.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return reflected.IsNil()
	default:
		return false
	}
}

func normalizeAccountLifecycleError(err error) error {
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	var classified ProviderLifecycleError
	if errors.As(err, &classified) && classified.Classification().Validate() == nil {
		return classified
	}
	return accountLifecycleError()
}

type safeAccountLifecycleError struct{}

func (safeAccountLifecycleError) Error() string { return "account_lifecycle_failed" }

func accountLifecycleError() error { return safeAccountLifecycleError{} }
