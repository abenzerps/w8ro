package app

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/core/accounts"
)

type lifecycleCredential struct {
	mu       sync.Mutex
	disposed int
}

func (*lifecycleCredential) String() string               { return "[REDACTED]" }
func (*lifecycleCredential) GoString() string             { return "[REDACTED]" }
func (*lifecycleCredential) Format(fmt.State, rune)       {}
func (*lifecycleCredential) MarshalJSON() ([]byte, error) { return nil, errors.New("sensitive") }
func (value *lifecycleCredential) Dispose() {
	value.mu.Lock()
	value.disposed++
	value.mu.Unlock()
}

func (value *lifecycleCredential) disposeCount() int {
	value.mu.Lock()
	defer value.mu.Unlock()
	return value.disposed
}

type lifecycleCodec struct{}

func (*lifecycleCodec) Encode(accounts.Account, ProviderCredential) (*EncodedCredential, error) {
	return nil, errors.New("not used")
}
func (*lifecycleCodec) Decode(accounts.Account, *EncodedCredential) (ProviderCredential, error) {
	return nil, errors.New("not used")
}
func (*lifecycleCodec) Validate(account accounts.Account, credential ProviderCredential) error {
	if account.Validate() != nil || nilProviderCredential(credential) {
		return errors.New("invalid")
	}
	return nil
}

type lifecycleConnector struct {
	connection func() *AccountConnection
	err        error
	order      *[]string
}

func (connector *lifecycleConnector) Add(
	context.Context, AddAccountRequest, SetupInteraction,
) (*AccountConnection, error) {
	*connector.order = append(*connector.order, "network")
	if connector.err != nil {
		return nil, connector.err
	}
	return connector.connection(), nil
}

func (connector *lifecycleConnector) Reauthenticate(
	context.Context, accounts.Account, SetupInteraction,
) (*AccountConnection, error) {
	*connector.order = append(*connector.order, "network")
	if connector.err != nil {
		return nil, connector.err
	}
	return connector.connection(), nil
}

type lifecycleRepository struct {
	snapshot    StateSnapshot
	loadErr     error
	commitErr   error
	commitCalls int
	lastCommit  CommitRequest
	order       *[]string
	requestLive bool
	result      CommitResult
}

func (repository *lifecycleRepository) Load(context.Context) (StateSnapshot, error) {
	*repository.order = append(*repository.order, "load")
	return repository.snapshot, repository.loadErr
}

func (repository *lifecycleRepository) Commit(ctx context.Context, request CommitRequest) (CommitResult, error) {
	*repository.order = append(*repository.order, "commit")
	repository.commitCalls++
	repository.lastCommit = request
	repository.requestLive = true
	for _, account := range request.Accounts {
		if credential, ok := account.Credential.(*lifecycleCredential); ok && credential.disposeCount() != 0 {
			repository.requestLive = false
		}
	}
	if _, ok := ctx.Deadline(); !ok {
		return CommitResult{}, errors.New("missing deadline")
	}
	if repository.commitErr != nil {
		return CommitResult{}, repository.commitErr
	}
	if repository.result.Changed || repository.result.Snapshot.Revision != 0 {
		return repository.result, nil
	}
	return CommitResult{Snapshot: StateSnapshot{SchemaVersion: 1, Revision: request.ExpectedRevision + 1}, Changed: true}, nil
}

type lifecycleInteraction struct{}

func (*lifecycleInteraction) Present(context.Context, SetupPresentation) error { return nil }
func (*lifecycleInteraction) ReadInput(context.Context, SetupInputRequest) ([]byte, error) {
	return []byte("SENTINEL"), nil
}

func TestAccountLifecycleAddCASOrderingDuplicateAndConflict(t *testing.T) {
	provider := mustProviderIDForLifecycle(t, "sentinel-provider")
	kind := mustKindForLifecycle(t, "personal")
	identity := mustIdentityForLifecycle(t, "sentinel-subject")
	scope := mustScopeForLifecycle(t, "personal")
	display := mustDisplayForLifecycle(t, "user@example.test")

	t.Run("success", func(t *testing.T) {
		order := []string{}
		resultCredential := &lifecycleCredential{}
		resultKey, _ := NewPlatformGatewayKey([]byte("SENTINEL_KEY_456"))
		retainedResultKey := resultKey.value
		repository := &lifecycleRepository{
			snapshot: StateSnapshot{SchemaVersion: 1, Revision: 7}, order: &order,
			result: CommitResult{Changed: true, Snapshot: StateSnapshot{
				SchemaVersion:       1,
				Revision:            8,
				Accounts:            []StateAccount{{Credential: resultCredential}},
				PlatformCredentials: []PlatformCredential{{GatewayKey: resultKey}},
			}},
		}
		issued := &lifecycleCredential{}
		lifecycle := mustLifecycle(t, repository, provider, kind, &lifecycleConnector{
			order: &order,
			connection: func() *AccountConnection {
				connection, _ := NewAccountConnection(identity, scope, display, issued)
				return connection
			},
		})
		request, _ := NewAddAccountRequest(kind)
		account, err := lifecycle.Add(context.Background(), provider, request, &lifecycleInteraction{})
		if err != nil {
			t.Fatal(err)
		}
		if fmt.Sprint(order) != "[network load commit]" || repository.commitCalls != 1 ||
			!repository.requestLive || issued.disposeCount() != 1 ||
			resultCredential.disposeCount() != 1 || !allZero(retainedResultKey) ||
			account.CredentialGeneration.Uint64() != 1 || account.AuthenticationState != accounts.AuthenticationReady ||
			account.SetupState != accounts.SetupReady {
			t.Fatalf("add post-condition mismatch: order=%v", order)
		}
		precondition := repository.lastCommit.AccountGenerationPreconditions
		if len(precondition) != 1 || precondition[0].ExpectedPresence ||
			repository.lastCommit.ExpectedRevision != 7 {
			t.Fatal("add CAS precondition mismatch")
		}
	})

	t.Run("duplicate", func(t *testing.T) {
		order := []string{}
		account := lifecycleAccount(t, provider, kind, identity, scope, display, 1)
		repository := &lifecycleRepository{snapshot: StateSnapshot{SchemaVersion: 1, Revision: 1, Accounts: []StateAccount{{
			Account: account, Credential: &lifecycleCredential{},
		}}}, order: &order}
		lifecycle := mustLifecycle(t, repository, provider, kind, &lifecycleConnector{order: &order, connection: func() *AccountConnection {
			connection, _ := NewAccountConnection(identity, scope, display, &lifecycleCredential{})
			return connection
		}})
		request, _ := NewAddAccountRequest(kind)
		if _, err := lifecycle.Add(context.Background(), provider, request, &lifecycleInteraction{}); err == nil || repository.commitCalls != 0 {
			t.Fatal("duplicate add mutated state")
		}
	})

	t.Run("CAS conflict", func(t *testing.T) {
		order := []string{}
		repository := &lifecycleRepository{snapshot: StateSnapshot{SchemaVersion: 1, Revision: 1}, commitErr: errors.New("stale"), order: &order}
		issued := &lifecycleCredential{}
		lifecycle := mustLifecycle(t, repository, provider, kind, &lifecycleConnector{order: &order, connection: func() *AccountConnection {
			connection, _ := NewAccountConnection(identity, scope, display, issued)
			return connection
		}})
		request, _ := NewAddAccountRequest(kind)
		if _, err := lifecycle.Add(context.Background(), provider, request, &lifecycleInteraction{}); err == nil ||
			repository.commitCalls != 1 || !repository.requestLive || issued.disposeCount() != 1 {
			t.Fatal("CAS conflict handling mismatch")
		}
	})
}

func TestAccountLifecycleReadinessStagesSurviveCASFailure(t *testing.T) {
	provider := mustProviderIDForLifecycle(t, "sentinel-provider")
	kind := mustKindForLifecycle(t, "personal")
	identity := mustIdentityForLifecycle(t, "sentinel-subject")
	scope := mustScopeForLifecycle(t, "personal")
	display := mustDisplayForLifecycle(t, "sentinel@example.test")

	for _, test := range []struct {
		name      string
		commitErr error
		wantErr   bool
		want      string
	}{
		{
			name: "persisted",
			want: "[authorization_succeeded account_persisted]",
		},
		{
			name:      "CAS failure after authorization",
			commitErr: errors.New("SENTINEL_CAS_FAILURE"),
			wantErr:   true,
			want:      "[authorization_succeeded]",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			order := []string{}
			repository := &lifecycleRepository{
				snapshot:  StateSnapshot{SchemaVersion: 1, Revision: 1},
				commitErr: test.commitErr,
				order:     &order,
			}
			lifecycle := mustLifecycle(
				t,
				repository,
				provider,
				kind,
				&lifecycleConnector{
					order: &order,
					connection: func() *AccountConnection {
						connection, _ := NewAccountConnection(
							identity,
							scope,
							display,
							&lifecycleCredential{},
						)
						return connection
					},
				},
			)
			request, _ := NewAddAccountRequest(kind)
			outcome, err := lifecycle.AddWithReadiness(
				context.Background(),
				provider,
				request,
				&lifecycleInteraction{},
			)
			if (err != nil) != test.wantErr ||
				fmt.Sprint(outcome.Outcomes()) != test.want ||
				repository.commitCalls != 1 {
				t.Fatalf(
					"readiness = %v err=%v commits=%d",
					outcome.Outcomes(),
					err,
					repository.commitCalls,
				)
			}
			accountID, authorized := outcome.AccountID()
			account, persisted := outcome.Account()
			if !authorized || accountID.Validate() != nil ||
				persisted == test.wantErr ||
				(!test.wantErr && account.ID != accountID) {
				t.Fatalf(
					"stage facts authorized/persisted=%v/%v",
					authorized,
					persisted,
				)
			}
			if test.wantErr {
				if _, terminal := outcome.Terminal(); terminal {
					t.Fatal("CAS failure fabricated terminal readiness")
				}
				return
			}
			completed, completeErr := outcome.WithCatalogOutcome(
				AccountCatalogReady,
			)
			terminal, terminalPresent := completed.Terminal()
			if completeErr != nil || !terminalPresent ||
				terminal != AccountCatalogReady ||
				fmt.Sprint(completed.Outcomes()) !=
					"[authorization_succeeded account_persisted catalog_ready]" {
				t.Fatalf(
					"completed readiness = %v/%v/%v",
					completed.Outcomes(),
					terminal,
					completeErr,
				)
			}
		})
	}
}

func TestDisposeStateCredentialsExactOwnership(t *testing.T) {
	credential := &lifecycleCredential{}
	key, err := NewPlatformGatewayKey([]byte("SENTINEL_KEY_123"))
	if err != nil {
		t.Fatal(err)
	}
	retainedKey := key.value
	snapshot := StateSnapshot{
		Accounts:            []StateAccount{{Credential: credential}},
		PlatformCredentials: []PlatformCredential{{GatewayKey: key}},
	}
	disposeStateCredentials(&snapshot)
	disposeStateCredentials(&snapshot)
	if credential.disposeCount() != 1 || !allZero(retainedKey) || key.Validate() == nil ||
		len(snapshot.Accounts) != 0 || len(snapshot.PlatformCredentials) != 0 {
		t.Fatal("state snapshot ownership cleanup mismatch")
	}
}

func TestAccountLifecycleReauthExactMatchAndMismatchNoCommit(t *testing.T) {
	provider := mustProviderIDForLifecycle(t, "sentinel-provider")
	kind := mustKindForLifecycle(t, "other-kind")
	identity := mustIdentityForLifecycle(t, "sentinel-subject")
	scope := mustScopeForLifecycle(t, "Project-Exact")
	display := mustDisplayForLifecycle(t, "old@example.test")
	newDisplay := mustDisplayForLifecycle(t, "new@example.test")

	t.Run("success", func(t *testing.T) {
		order := []string{}
		current := lifecycleAccount(t, provider, kind, identity, scope, display, 4)
		current.ManualInactive = true
		repository := &lifecycleRepository{snapshot: StateSnapshot{SchemaVersion: 1, Revision: 9, Accounts: []StateAccount{{
			Account: current, Credential: &lifecycleCredential{},
		}}}, order: &order}
		lifecycle := mustLifecycle(t, repository, provider, kind, &lifecycleConnector{order: &order, connection: func() *AccountConnection {
			connection, _ := NewAccountConnection(identity, scope, newDisplay, &lifecycleCredential{})
			return connection
		}})
		updated, err := lifecycle.Reauthenticate(context.Background(), current.ID, &lifecycleInteraction{})
		if err != nil {
			t.Fatal(err)
		}
		if fmt.Sprint(order) != "[load network commit]" || repository.commitCalls != 1 ||
			updated.CredentialGeneration.Uint64() != 5 || updated.CreatedAt != current.CreatedAt ||
			!updated.ManualInactive || updated.DisplayLabel != newDisplay {
			t.Fatalf("reauth post-condition mismatch: order=%v", order)
		}
		precondition := repository.lastCommit.AccountGenerationPreconditions[0]
		if !precondition.ExpectedPresence || precondition.ExpectedGeneration == nil ||
			precondition.ExpectedGeneration.Uint64() != 4 {
			t.Fatal("reauth generation precondition mismatch")
		}
	})

	for _, test := range []struct {
		name     string
		identity accounts.ProviderIdentityKey
		scope    accounts.ScopeKey
	}{
		{name: "identity", identity: mustIdentityForLifecycle(t, "different-subject"), scope: scope},
		{name: "scope", identity: identity, scope: mustScopeForLifecycle(t, "Different-Scope")},
	} {
		t.Run("reject "+test.name, func(t *testing.T) {
			order := []string{}
			current := lifecycleAccount(t, provider, kind, identity, scope, display, 2)
			repository := &lifecycleRepository{snapshot: StateSnapshot{SchemaVersion: 1, Revision: 3, Accounts: []StateAccount{{
				Account: current, Credential: &lifecycleCredential{},
			}}}, order: &order}
			lifecycle := mustLifecycle(t, repository, provider, kind, &lifecycleConnector{order: &order, connection: func() *AccountConnection {
				connection, _ := NewAccountConnection(test.identity, test.scope, newDisplay, &lifecycleCredential{})
				return connection
			}})
			if _, err := lifecycle.Reauthenticate(context.Background(), current.ID, &lifecycleInteraction{}); err == nil || repository.commitCalls != 0 {
				t.Fatal("reauth mismatch mutated state")
			}
		})
	}
}

func TestAccountLifecycleClassifiedFailureCancellationAndPanicNeverCommit(t *testing.T) {
	provider := mustProviderIDForLifecycle(t, "sentinel-provider")
	kind := mustKindForLifecycle(t, "other-kind")
	order := []string{}
	classified, _ := NewProviderLifecycleError(ProviderLifecycleScopeUnavailable)
	for _, test := range []struct {
		name string
		err  error
	}{
		{name: "scope unavailable", err: classified},
		{name: "canceled", err: context.Canceled},
	} {
		t.Run(test.name, func(t *testing.T) {
			order = nil
			repository := &lifecycleRepository{snapshot: StateSnapshot{}, order: &order}
			lifecycle := mustLifecycle(t, repository, provider, kind, &lifecycleConnector{
				order: &order, err: test.err,
			})
			request, _ := NewAddAccountRequest(kind)
			_, err := lifecycle.Add(context.Background(), provider, request, &lifecycleInteraction{})
			if err == nil || repository.commitCalls != 0 || fmt.Sprint(order) != "[network]" {
				t.Fatalf("failure mutation/order mismatch: err=%v order=%v", err, order)
			}
			if test.name == "scope unavailable" && err.Error() != string(ProviderLifecycleScopeUnavailable) {
				t.Fatalf("scope classification = %v", err)
			}
			if test.name == "canceled" && !errors.Is(err, context.Canceled) {
				t.Fatalf("cancellation classification = %v", err)
			}
		})
	}

	order = nil
	repository := &lifecycleRepository{snapshot: StateSnapshot{}, order: &order}
	panicConnector := &lifecycleConnector{order: &order, connection: func() *AccountConnection {
		panic("SENTINEL_PROVIDER_PANIC")
	}}
	lifecycle := mustLifecycle(t, repository, provider, kind, panicConnector)
	request, _ := NewAddAccountRequest(kind)
	panicked := false
	func() {
		defer func() {
			if recover() != nil {
				panicked = true
			}
		}()
		_, _ = lifecycle.Add(context.Background(), provider, request, &lifecycleInteraction{})
	}()
	if !panicked || repository.commitCalls != 0 {
		t.Fatalf("provider panic result: panicked=%v commits=%d", panicked, repository.commitCalls)
	}
}

func mustLifecycle(t *testing.T, repository StateRepository, provider accounts.ProviderID, kind accounts.AccountKind, connector AccountConnector) *AccountLifecycle {
	t.Helper()
	registration := ProviderRegistration{
		ProviderID: provider,
		Descriptor: ProviderDescriptor{ProviderID: provider, DisplayName: "Sentinel Provider", AccountKinds: []ProviderKindDescriptor{{
			Kind: kind, Capabilities: []ProviderCapability{ProviderCapabilityAdd, ProviderCapabilityReauthenticate},
		}}},
		CredentialCodec: &lifecycleCodec{}, AccountConnector: connector,
	}
	registry, err := NewProviderRegistry([]ProviderRegistration{registration})
	if err != nil {
		t.Fatal(err)
	}
	lifecycle, err := NewAccountLifecycle(repository, registry, func() time.Time {
		return time.Date(2026, 7, 16, 12, 0, 0, 0, time.UTC)
	})
	if err != nil {
		t.Fatal(err)
	}
	return lifecycle
}

func lifecycleAccount(t *testing.T, provider accounts.ProviderID, kind accounts.AccountKind, identity accounts.ProviderIdentityKey, scope accounts.ScopeKey, display accounts.DisplayLabel, generationValue uint64) accounts.Account {
	t.Helper()
	id, _ := accounts.DeriveAccountID(provider, kind, identity, scope)
	generation, _ := accounts.NewGeneration(generationValue)
	created, _ := accounts.ParseTimestamp("2026-07-16T10:00:00Z")
	return accounts.Account{ID: id, ProviderID: provider, Kind: kind, ScopeKey: scope, DisplayLabel: display,
		AuthenticationState: accounts.AuthenticationReady, SetupState: accounts.SetupReady,
		CredentialGeneration: generation, CreatedAt: created, UpdatedAt: created}
}

func mustProviderIDForLifecycle(t *testing.T, value string) accounts.ProviderID {
	t.Helper()
	parsed, err := accounts.ParseProviderID(value)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}
func mustKindForLifecycle(t *testing.T, value string) accounts.AccountKind {
	t.Helper()
	parsed, err := accounts.ParseAccountKind(value)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}
func mustIdentityForLifecycle(t *testing.T, value string) accounts.ProviderIdentityKey {
	t.Helper()
	parsed, err := accounts.ParseProviderIdentityKey(value)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}
func mustScopeForLifecycle(t *testing.T, value string) accounts.ScopeKey {
	t.Helper()
	parsed, err := accounts.ParseScopeKey(value)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}
func mustDisplayForLifecycle(t *testing.T, value string) accounts.DisplayLabel {
	t.Helper()
	parsed, err := accounts.ParseDisplayLabel(value)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

func (*lifecycleCredential) Usable() bool { return true }
