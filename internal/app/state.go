package app

import (
	"context"
	"fmt"

	"github.com/abenzerps/w8ro/internal/core/accounts"
)

type GenericAPIKeyID struct{ value string }

func ParseGenericAPIKeyID(value string) (GenericAPIKeyID, error) {
	if len(value) == 0 || len(value) > 64 {
		return GenericAPIKeyID{}, invalidContract("generic_api_key_id", "must contain 1 to 64 bytes")
	}
	first := value[0]
	if !((first >= 'A' && first <= 'Z') || (first >= 'a' && first <= 'z') || (first >= '0' && first <= '9')) {
		return GenericAPIKeyID{}, invalidContract("generic_api_key_id", "must start with alphanumeric ASCII character")
	}
	for i := 1; i < len(value); i++ {
		ch := value[i]
		if !((ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '.' || ch == '_' || ch == '-') {
			return GenericAPIKeyID{}, invalidContract("generic_api_key_id", "invalid character")
		}
	}
	return GenericAPIKeyID{value: value}, nil
}

func (id GenericAPIKeyID) String() string { return id.value }

func (id GenericAPIKeyID) Validate() error {
	_, err := ParseGenericAPIKeyID(id.value)
	return err
}

type GenericAPIKey struct {
	ID        GenericAPIKeyID
	Name      accounts.DisplayLabel
	CreatedAt accounts.Timestamp
	Verifier  GenericAPIKeyVerifier
}

func (key GenericAPIKey) Validate() error {
	if err := key.ID.Validate(); err != nil {
		return err
	}
	if err := key.Name.Validate(); err != nil {
		return err
	}
	if err := key.CreatedAt.Validate(); err != nil {
		return err
	}
	return key.Verifier.Validate()
}

func (GenericAPIKey) String() string   { return redactedValue }
func (GenericAPIKey) GoString() string { return redactedValue }

func (GenericAPIKey) Format(state fmt.State, verb rune) {
	formatRedacted(state, verb)
}

func (GenericAPIKey) MarshalJSON() ([]byte, error) {
	return nil, sensitiveValueNotSerializableError{}
}

type KeyMutationType uint8

const (
	KeyMutationNone KeyMutationType = iota
	KeyMutationCreate
	KeyMutationDelete
)

type KeyMutation struct {
	Type       KeyMutationType
	CreatedKey *GenericAPIKey
	DeleteID   *GenericAPIKeyID
}

func (m *KeyMutation) Validate() error {
	if m == nil {
		return nil
	}
	switch m.Type {
	case KeyMutationNone:
		if m.CreatedKey != nil || m.DeleteID != nil {
			return invalidContract("key_mutation", "payload not allowed when mutation type is none")
		}
	case KeyMutationCreate:
		if m.CreatedKey == nil {
			return invalidContract("key_mutation", "created_key is required for create mutation")
		}
		if err := m.CreatedKey.Validate(); err != nil {
			return err
		}
		if m.DeleteID != nil {
			return invalidContract("key_mutation", "delete_id not allowed for create mutation")
		}
	case KeyMutationDelete:
		if m.DeleteID == nil {
			return invalidContract("key_mutation", "delete_id is required for delete mutation")
		}
		if err := m.DeleteID.Validate(); err != nil {
			return err
		}
		if m.CreatedKey != nil {
			return invalidContract("key_mutation", "created_key not allowed for delete mutation")
		}
	default:
		return invalidContract("key_mutation_type", "unknown key mutation type")
	}
	return nil
}

type StateSnapshot struct {
	SchemaVersion        uint64
	Revision             uint64
	Accounts             []StateAccount
	PlatformCredentials  []PlatformCredential
	GenericAPIKeys       []GenericAPIKey
	ManagementCredential *ManagementCredential
}

func (snapshot StateSnapshot) Validate() error {
	if snapshot.Revision == 0 {
		if snapshot.SchemaVersion != 0 || len(snapshot.Accounts) != 0 ||
			len(snapshot.PlatformCredentials) != 0 || len(snapshot.GenericAPIKeys) != 0 ||
			snapshot.ManagementCredential != nil {
			return invalidContract("state_snapshot", "absent snapshot must have zero revision and schema version with empty collections and nil management credential")
		}
		return nil
	}
	if snapshot.SchemaVersion != 1 && snapshot.SchemaVersion != 2 {
		return invalidContract("state_snapshot", "persisted schema version must be 1 or 2")
	}
	switch snapshot.SchemaVersion {
	case 1:
		if len(snapshot.GenericAPIKeys) != 0 || snapshot.ManagementCredential != nil {
			return invalidContract("state_snapshot", "v1 snapshot must not have generic api keys or management credential")
		}
	case 2:
		if snapshot.ManagementCredential == nil {
			return invalidContract("state_snapshot", "v2 snapshot must have management credential")
		}
		if err := snapshot.ManagementCredential.Validate(); err != nil {
			return err
		}
		if len(snapshot.GenericAPIKeys) > 64 {
			return invalidContract("generic_api_keys", "exceeds maximum length of 64")
		}
		seenKeys := make(map[string]struct{}, len(snapshot.GenericAPIKeys))
		for _, key := range snapshot.GenericAPIKeys {
			if err := key.Validate(); err != nil {
				return err
			}
			if _, exists := seenKeys[key.ID.String()]; exists {
				return invalidContract("generic_api_keys", "duplicate key id")
			}
			seenKeys[key.ID.String()] = struct{}{}
		}
	}
	return validateStateContent(snapshot.Accounts, snapshot.PlatformCredentials)
}

func (snapshot *StateSnapshot) Dispose() {
	if snapshot == nil {
		return
	}
	if snapshot.ManagementCredential != nil {
		snapshot.ManagementCredential.Dispose()
		snapshot.ManagementCredential = nil
	}
	for index := range snapshot.PlatformCredentials {
		if snapshot.PlatformCredentials[index].GatewayKey != nil {
			snapshot.PlatformCredentials[index].GatewayKey.Dispose()
			snapshot.PlatformCredentials[index].GatewayKey = nil
		}
	}
	snapshot.PlatformCredentials = nil
	for index := range snapshot.GenericAPIKeys {
		snapshot.GenericAPIKeys[index] = GenericAPIKey{}
	}
	snapshot.GenericAPIKeys = nil
	accountsToDispose := snapshot.Accounts
	snapshot.Accounts = nil
	for index := len(accountsToDispose) - 1; index >= 0; index-- {
		credential := accountsToDispose[index].Credential
		accountsToDispose[index].Credential = nil
		if !nilProviderCredential(credential) {
			defer credential.Dispose()
		}
	}
}

type PlatformID struct{ value string }

func ParsePlatformID(value string) (PlatformID, error) {
	if _, err := accounts.ParseProviderID(value); err != nil {
		return PlatformID{}, invalidContract("platform_id", "must use lowercase ASCII ID grammar")
	}
	return PlatformID{value: value}, nil
}

func (id PlatformID) String() string { return id.value }

func (id PlatformID) Validate() error {
	_, err := ParsePlatformID(id.value)
	return err
}

type StateAccount struct {
	Account    accounts.Account
	Credential ProviderCredential
}

func (account StateAccount) Validate() error {
	if err := account.Account.Validate(); err != nil {
		return err
	}
	if nilProviderCredential(account.Credential) {
		return invalidContract("provider_credential", "must not be nil")
	}
	return nil
}

type PlatformCredential struct {
	PlatformID PlatformID
	GatewayKey *PlatformGatewayKey
	Generation accounts.Generation
}

func (credential PlatformCredential) Validate() error {
	if err := credential.PlatformID.Validate(); err != nil {
		return err
	}
	if err := credential.GatewayKey.Validate(); err != nil {
		return err
	}
	return credential.Generation.Validate()
}

type AccountGenerationPrecondition struct {
	AccountID          accounts.AccountID
	ExpectedPresence   bool
	ExpectedGeneration *accounts.Generation
}

func (precondition AccountGenerationPrecondition) Validate() error {
	if err := precondition.AccountID.Validate(); err != nil {
		return err
	}
	return validateGenerationExpectation(
		"account_generation_precondition",
		precondition.ExpectedPresence,
		precondition.ExpectedGeneration,
	)
}

type PlatformGenerationPrecondition struct {
	PlatformID         PlatformID
	ExpectedPresence   bool
	ExpectedGeneration *accounts.Generation
}

func (precondition PlatformGenerationPrecondition) Validate() error {
	if err := precondition.PlatformID.Validate(); err != nil {
		return err
	}
	return validateGenerationExpectation(
		"platform_generation_precondition",
		precondition.ExpectedPresence,
		precondition.ExpectedGeneration,
	)
}

func validateGenerationExpectation(field string, expectedPresence bool, expectedGeneration *accounts.Generation) error {
	if !expectedPresence {
		if expectedGeneration != nil {
			return invalidContract(field, "absence must not specify a generation")
		}
		return nil
	}
	if expectedGeneration == nil {
		return invalidContract(field, "presence must specify a generation")
	}
	if err := expectedGeneration.Validate(); err != nil {
		return invalidContract(field, "generation must be at least one")
	}
	return nil
}

type CommitRequest struct {
	ExpectedRevision                uint64
	Accounts                        []StateAccount
	PlatformCredentials             []PlatformCredential
	KeyMutation                     *KeyMutation
	AccountGenerationPreconditions  []AccountGenerationPrecondition
	PlatformGenerationPreconditions []PlatformGenerationPrecondition
}

func (request CommitRequest) Validate() error {
	if err := validateStateContent(request.Accounts, request.PlatformCredentials); err != nil {
		return err
	}
	if err := request.KeyMutation.Validate(); err != nil {
		return err
	}
	for _, precondition := range request.AccountGenerationPreconditions {
		if err := precondition.Validate(); err != nil {
			return err
		}
	}
	for _, precondition := range request.PlatformGenerationPreconditions {
		if err := precondition.Validate(); err != nil {
			return err
		}
	}
	return nil
}

type CommitResult struct {
	Snapshot StateSnapshot
	Changed  bool
}

func (result CommitResult) Validate() error { return result.Snapshot.Validate() }

type StateRepository interface {
	Load(context.Context) (StateSnapshot, error)
	Commit(context.Context, CommitRequest) (CommitResult, error)
}

type StateAccountPrecondition struct {
	AccountID            accounts.AccountID
	ProviderID           accounts.ProviderID
	Kind                 accounts.AccountKind
	ScopeKey             accounts.ScopeKey
	ManualInactive       bool
	AuthenticationState  accounts.AuthenticationState
	SetupState           accounts.SetupState
	CredentialGeneration accounts.Generation
}

type StatePreconditionChecker interface {
	CheckStatePrecondition(ctx context.Context, providerID accounts.ProviderID, accountID accounts.AccountID) (StateAccountPrecondition, bool, error)
}

func validateStateContent(
	stateAccounts []StateAccount,
	platformCredentials []PlatformCredential,
) error {
	for _, account := range stateAccounts {
		if err := account.Validate(); err != nil {
			return err
		}
	}
	for _, credential := range platformCredentials {
		if err := credential.Validate(); err != nil {
			return err
		}
	}
	return nil
}
