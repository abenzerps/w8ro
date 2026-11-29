package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"reflect"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/core/accounts"
	corecatalog "github.com/abenzerps/w8ro/internal/core/catalog"
	"github.com/abenzerps/w8ro/internal/core/models"
)

type accountManagementCredential struct{ disposed bool }

func (*accountManagementCredential) String() string   { return "[REDACTED]" }
func (*accountManagementCredential) GoString() string { return "[REDACTED]" }
func (*accountManagementCredential) Format(state fmt.State, _ rune) {
	_, _ = io.WriteString(state, "[REDACTED]")
}
func (*accountManagementCredential) MarshalJSON() ([]byte, error) {
	return nil, fmt.Errorf("not_serializable")
}
func (credential *accountManagementCredential) Dispose() { credential.disposed = true }

type accountManagementRepository struct {
	snapshot  StateSnapshot
	loads     int
	commits   []CommitRequest
	changed   bool
	loadErr   error
	commitErr error
}

func (repository *accountManagementRepository) Load(context.Context) (StateSnapshot, error) {
	repository.loads++
	return accountManagementCloneSnapshot(repository.snapshot), repository.loadErr
}

func (repository *accountManagementRepository) Commit(
	ctx context.Context,
	request CommitRequest,
) (CommitResult, error) {
	if _, present := ctx.Deadline(); !present {
		return CommitResult{}, fmt.Errorf("deadline_required")
	}
	repository.commits = append(repository.commits, request)
	if repository.commitErr != nil {
		return CommitResult{}, repository.commitErr
	}
	mgmt := repository.snapshot.ManagementCredential
	if mgmt == nil {
		generated, err := NewManagementCredential(bytes.Repeat([]byte{0x51}, 32))
		if err != nil {
			return CommitResult{}, err
		}
		mgmt = generated
	}
	result := CommitResult{
		Snapshot: StateSnapshot{
			SchemaVersion:        2,
			Revision:             request.ExpectedRevision + 1,
			Accounts:             append([]StateAccount(nil), request.Accounts...),
			PlatformCredentials:  append([]PlatformCredential(nil), request.PlatformCredentials...),
			ManagementCredential: mgmt,
			GenericAPIKeys:       append([]GenericAPIKey(nil), repository.snapshot.GenericAPIKeys...),
		},
		Changed: repository.changed,
	}
	if repository.changed {
		repository.snapshot = accountManagementCloneSnapshot(result.Snapshot)
	}
	result.Snapshot = accountManagementCloneSnapshot(result.Snapshot)
	return result, nil
}

func TestAccountManagementListIsSortedSafeAndReadOnly(t *testing.T) {
	platformID, _ := ParsePlatformID("hermes")
	credentialB := &accountManagementCredential{}
	credentialA := &accountManagementCredential{}
	repository := &accountManagementRepository{snapshot: StateSnapshot{
		SchemaVersion: 1,
		Revision:      4,
		Accounts: []StateAccount{
			{Account: accountManagementAccount(t, "account-b", true), Credential: credentialB},
			{Account: accountManagementAccount(t, "account-a", false), Credential: credentialA},
		},
		PlatformCredentials: []PlatformCredential{accountManagementPlatform(t, platformID)},
	}}
	management, err := NewAccountManagement(repository, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	facts, err := management.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(facts) != 2 || facts[0].AccountID.String() != "account-a" || !facts[0].Enabled ||
		facts[1].AccountID.String() != "account-b" || facts[1].Enabled {
		t.Fatalf("facts = %#v", facts)
	}
	if len(repository.commits) != 0 || repository.loads != 1 {
		t.Fatal("list mutated state or did not perform exactly one load")
	}
	if !credentialA.disposed || !credentialB.disposed ||
		repository.snapshot.PlatformCredentials[0].GatewayKey.Validate() == nil {
		t.Fatal("list retained credential or platform-key ownership")
	}
}

func TestAccountManagementDeleteUsesExactCASAndIsLocalOnly(t *testing.T) {
	platformID, _ := ParsePlatformID("hermes")
	targetCredential := &accountManagementCredential{}
	otherCredential := &accountManagementCredential{}
	target := accountManagementAccount(t, "account-a", false)
	other := accountManagementAccount(t, "account-b", false)
	repository := &accountManagementRepository{
		changed: true,
		snapshot: StateSnapshot{
			SchemaVersion: 1,
			Revision:      7,
			Accounts: []StateAccount{
				{Account: target, Credential: targetCredential},
				{Account: other, Credential: otherCredential},
			},
			PlatformCredentials: []PlatformCredential{accountManagementPlatform(t, platformID)},
		},
	}
	management, _ := NewAccountManagement(repository, time.Now)
	if err := management.Delete(context.Background(), target.ID); err != nil {
		t.Fatal(err)
	}
	if len(repository.commits) != 1 {
		t.Fatalf("commit count = %d", len(repository.commits))
	}
	request := repository.commits[0]
	if request.ExpectedRevision != 7 || len(request.Accounts) != 1 ||
		request.Accounts[0].Account.ID != other.ID ||
		len(request.AccountGenerationPreconditions) != 1 {
		t.Fatal("delete did not issue the exact bounded commit")
	}
	precondition := request.AccountGenerationPreconditions[0]
	if precondition.AccountID != target.ID || !precondition.ExpectedPresence ||
		precondition.ExpectedGeneration == nil ||
		*precondition.ExpectedGeneration != target.CredentialGeneration {
		t.Fatal("delete generation precondition mismatch")
	}
	if !targetCredential.disposed || !otherCredential.disposed {
		t.Fatal("delete retained credential ownership")
	}
}

func TestAccountManagementEnableDisableUsesExactCASAndPreservesSensitiveState(t *testing.T) {
	platformID, _ := ParsePlatformID("hermes")
	targetCredential := &accountManagementCredential{}
	otherCredential := &accountManagementCredential{}
	target := accountManagementAccount(t, "account-a", false)
	other := accountManagementAccount(t, "account-b", false)
	platform := accountManagementPlatform(t, platformID)
	now := time.Date(2026, 7, 28, 13, 0, 0, 0, time.UTC)
	repository := &accountManagementRepository{
		changed: true,
		snapshot: StateSnapshot{
			SchemaVersion: 1,
			Revision:      7,
			Accounts: []StateAccount{
				{Account: target, Credential: targetCredential},
				{Account: other, Credential: otherCredential},
			},
			PlatformCredentials: []PlatformCredential{platform},
		},
	}
	management, err := NewAccountManagement(
		repository,
		func() time.Time { return now },
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := management.Disable(context.Background(), target.ID); err != nil {
		t.Fatal(err)
	}
	if len(repository.commits) != 1 {
		t.Fatalf("commit count = %d", len(repository.commits))
	}
	request := repository.commits[0]
	if request.ExpectedRevision != 7 || len(request.Accounts) != 2 ||
		len(request.PlatformCredentials) != 1 ||
		len(request.AccountGenerationPreconditions) != 1 {
		t.Fatal("disable did not issue the exact bounded commit")
	}
	precondition := request.AccountGenerationPreconditions[0]
	if precondition.AccountID != target.ID || !precondition.ExpectedPresence ||
		precondition.ExpectedGeneration == nil ||
		*precondition.ExpectedGeneration != target.CredentialGeneration {
		t.Fatal("disable generation precondition mismatch")
	}
	changed := request.Accounts[0]
	if !changed.Account.ManualInactive ||
		changed.Account.UpdatedAt.String() != "2026-07-28T13:00:00Z" ||
		changed.Credential != targetCredential {
		t.Fatal("disable did not preserve target credential or exact state transition")
	}
	wantTarget := target
	wantTarget.ManualInactive = true
	wantTarget.UpdatedAt = changed.Account.UpdatedAt
	if !reflect.DeepEqual(changed.Account, wantTarget) ||
		!reflect.DeepEqual(request.Accounts[1].Account, other) ||
		request.Accounts[1].Credential != otherCredential {
		t.Fatal("disable changed authentication, setup, identity, or another account")
	}
	if request.PlatformCredentials[0].PlatformID != platform.PlatformID ||
		request.PlatformCredentials[0].Generation != platform.Generation ||
		request.PlatformCredentials[0].GatewayKey != platform.GatewayKey {
		t.Fatal("disable changed a platform credential")
	}

	disabled := target
	disabled.ManualInactive = true
	disabledRepository := &accountManagementRepository{
		changed: true,
		snapshot: StateSnapshot{
			SchemaVersion: 1,
			Revision:      8,
			Accounts: []StateAccount{{
				Account: disabled, Credential: &accountManagementCredential{},
			}},
		},
	}
	now = time.Date(2026, 7, 28, 14, 0, 0, 0, time.UTC)
	enableManagement, err := NewAccountManagement(
		disabledRepository,
		func() time.Time { return now },
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := enableManagement.Enable(context.Background(), target.ID); err != nil {
		t.Fatal(err)
	}
	if len(disabledRepository.commits) != 1 {
		t.Fatalf("enable commit count = %d", len(disabledRepository.commits))
	}
	enabled := disabledRepository.commits[0].Accounts[0].Account
	if enabled.ManualInactive ||
		enabled.UpdatedAt.String() != "2026-07-28T14:00:00Z" {
		t.Fatal("enable did not restore eligibility with updated bookkeeping")
	}
}

func TestAccountManagementEnableDisableIdempotentNoOpDoesNotCommit(t *testing.T) {
	tests := []struct {
		name     string
		inactive bool
		execute  func(*AccountManagement, context.Context, accounts.AccountID) error
	}{
		{
			name: "enable enabled account",
			execute: func(management *AccountManagement, ctx context.Context, id accounts.AccountID) error {
				return management.Enable(ctx, id)
			},
		},
		{
			name: "disable disabled account", inactive: true,
			execute: func(management *AccountManagement, ctx context.Context, id accounts.AccountID) error {
				return management.Disable(ctx, id)
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			account := accountManagementAccount(t, "account-a", test.inactive)
			repository := &accountManagementRepository{snapshot: StateSnapshot{
				SchemaVersion: 1,
				Revision:      11,
				Accounts: []StateAccount{{
					Account: account, Credential: &accountManagementCredential{},
				}},
			}}
			clockCalls := 0
			management, err := NewAccountManagement(
				repository,
				func() time.Time {
					clockCalls++
					return time.Date(2026, 7, 28, 15, 0, 0, 0, time.UTC)
				},
			)
			if err != nil {
				t.Fatal(err)
			}
			if err := test.execute(management, context.Background(), account.ID); err != nil {
				t.Fatal(err)
			}
			if repository.loads != 1 || len(repository.commits) != 0 ||
				repository.snapshot.Revision != 11 || clockCalls != 0 ||
				!reflect.DeepEqual(repository.snapshot.Accounts[0].Account, account) {
				t.Fatal("idempotent transition committed, bumped revision, or changed state")
			}
		})
	}
}

func TestAccountManagementMutationFailuresAreSafeAndDoNotWrite(t *testing.T) {
	missingID, _ := accounts.ParseAccountID("missing-account")
	account := accountManagementAccount(t, "account-a", false)
	tests := []struct {
		name       string
		target     accounts.AccountID
		commitErr  error
		clock      func() time.Time
		want       string
		wantCommit int
	}{
		{
			name: "unknown account", target: missingID,
			clock: func() time.Time { return time.Date(2026, 7, 28, 13, 0, 0, 0, time.UTC) },
			want:  "account_unavailable",
		},
		{
			name: "stale revision detail", target: account.ID,
			commitErr: errors.New("SENTINEL_STALE_REVISION /private/state.json"),
			clock:     func() time.Time { return time.Date(2026, 7, 28, 13, 0, 0, 0, time.UTC) },
			want:      "transient", wantCommit: 1,
		},
		{
			name: "clock did not advance", target: account.ID,
			clock: func() time.Time { return account.UpdatedAt.Time() },
			want:  "transient",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			repository := &accountManagementRepository{
				changed:   true,
				commitErr: test.commitErr,
				snapshot: StateSnapshot{
					SchemaVersion: 1,
					Revision:      19,
					Accounts: []StateAccount{{
						Account: account, Credential: &accountManagementCredential{},
					}},
				},
			}
			before := accountManagementCloneSnapshot(repository.snapshot)
			management, err := NewAccountManagement(repository, test.clock)
			if err != nil {
				t.Fatal(err)
			}
			err = management.Disable(context.Background(), test.target)
			if err == nil || err.Error() != test.want || errors.Unwrap(err) != nil ||
				len(repository.commits) != test.wantCommit {
				t.Fatalf("failure = %v commits=%d", err, len(repository.commits))
			}
			if repository.snapshot.Revision != before.Revision ||
				!reflect.DeepEqual(repository.snapshot.Accounts[0].Account, before.Accounts[0].Account) {
				t.Fatal("failed transition changed repository state")
			}
		})
	}
}

func TestAccountManagementTransitionsFlowThroughExistingReadEligibility(t *testing.T) {
	stateSnapshot := modelReadStateSnapshot(t, []modelReadAccountSpec{{
		provider: "provider-a", account: "account-a",
		kind: "personal", scope: "personal", generation: 1,
	}})
	repository := &accountManagementRepository{
		changed:  true,
		snapshot: stateSnapshot,
	}
	now := time.Date(2026, 7, 31, 13, 0, 0, 0, time.UTC)
	management, err := NewAccountManagement(
		repository,
		func() time.Time { return now },
	)
	if err != nil {
		t.Fatal(err)
	}
	variant := modelReadVariant(
		t,
		"host-a",
		"provider-model-a",
		"upstream-a",
		"family-a",
		"",
		[]models.Capability{models.CapabilityText},
		0,
		0,
		models.FreshnessFresh,
	)
	catalogRepository := &modelReadCatalogRepository{
		snapshot: modelReadCatalogSnapshot(t, []corecatalog.Snapshot{
			modelReadSnapshot(
				t,
				"provider-a",
				"account-a",
				"personal",
				"personal",
				1,
				models.FreshnessFresh,
				[]models.ServingVariant{variant},
			),
		}),
	}
	modelsUseCase, err := NewModelReadUseCase(
		catalogRepository,
		repository,
		&modelReadSemanticResolver{},
	)
	if err != nil {
		t.Fatal(err)
	}
	familyID, _ := models.ParseQuotaBucketID("family-a")
	remaining := int64(500_000)
	quotaRepository := &mockQuotaRepo{snapshot: QuotaSnapshot{
		Revision: 1,
		Owners: []QuotaOwnerEnvelope{
			makeQuotaEnvelope("provider-a", "account-a", []QuotaBucketRow{{
				BucketID: familyID, RemainingMicros: &remaining,
			}}),
		},
	}}
	quotaUseCase, err := NewQuotaReadUseCase(
		quotaRepository,
		repository,
		quotaReadTestDescriptors(t, "provider-a"),
	)
	if err != nil {
		t.Fatal(err)
	}
	accountID := repository.snapshot.Accounts[0].Account.ID
	assertVisibility := func(wantEnabled bool, wantRows int) {
		t.Helper()
		facts, listErr := management.List(context.Background())
		if listErr != nil || len(facts) != 1 || facts[0].Enabled != wantEnabled {
			t.Fatalf("list visibility = %#v/%v", facts, listErr)
		}
		modelResult, modelErr := modelsUseCase.Execute(context.Background())
		if modelErr != nil || modelResult.OmittedVariants != 0 ||
			len(modelResult.Rows) != wantRows {
			t.Fatalf(
				"model visibility result=%#v err=%v",
				modelResult,
				modelErr,
			)
		}
		quotaRows, quotaErr := quotaUseCase.Execute(context.Background())
		if quotaErr != nil || len(quotaRows) != wantRows {
			t.Fatalf("quota visibility rows=%d err=%v", len(quotaRows), quotaErr)
		}
	}

	assertVisibility(true, 1)
	if err := management.Disable(context.Background(), accountID); err != nil {
		t.Fatal(err)
	}
	assertVisibility(false, 0)
	now = time.Date(2026, 7, 31, 14, 0, 0, 0, time.UTC)
	if err := management.Enable(context.Background(), accountID); err != nil {
		t.Fatal(err)
	}
	assertVisibility(true, 1)
}

func TestAccountManagementActivationBorrowsKeyAndDoesNotDuplicateGatewayValidation(t *testing.T) {
	platformID, _ := ParsePlatformID("hermes")
	account := accountManagementAccount(t, "account-a", false)
	credential := &accountManagementCredential{}
	platform := accountManagementPlatform(t, platformID)
	mgmtRaw := bytes.Repeat([]byte{0x42}, 32)
	wantEncoded := base64.RawURLEncoding.EncodeToString(mgmtRaw)
	mgmt, err := NewManagementCredential(mgmtRaw)
	if err != nil {
		t.Fatal(err)
	}
	repository := &accountManagementRepository{snapshot: StateSnapshot{
		SchemaVersion:        2,
		Revision:             1,
		Accounts:             []StateAccount{{Account: account, Credential: credential}},
		PlatformCredentials:  []PlatformCredential{platform},
		ManagementCredential: mgmt,
	}}
	management, _ := NewAccountManagement(repository, time.Now)
	var retained []byte
	calls := 0
	err = management.Activate(
		context.Background(),
		account.ID,
		func(_ context.Context, accountID accounts.AccountID, key []byte) error {
			calls++
			if accountID != account.ID || string(key) != wantEncoded {
				return fmt.Errorf("unexpected_activation_material")
			}
			retained = key
			return nil
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 || !accountManagementAllZero(retained) || !credential.disposed ||
		platform.GatewayKey.Validate() == nil || len(repository.commits) != 0 {
		t.Fatal("activation did not preserve borrow, cleanup, or no-mutation ownership")
	}
}

func TestAccountManagementActivationAndDeleteFailClosed(t *testing.T) {
	platformID, _ := ParsePlatformID("hermes")
	missingID, _ := accounts.ParseAccountID("missing-account")
	validMgmt := func(t *testing.T) *ManagementCredential {
		t.Helper()
		cred, err := NewManagementCredential(bytes.Repeat([]byte{0x44}, 32))
		if err != nil {
			t.Fatal(err)
		}
		return cred
	}
	tests := []struct {
		name     string
		snapshot StateSnapshot
	}{
		{name: "missing account", snapshot: StateSnapshot{}},
		{
			name: "inactive account",
			snapshot: StateSnapshot{
				SchemaVersion: 2,
				Revision:      1,
				Accounts: []StateAccount{{
					Account:    accountManagementAccount(t, "account-a", true),
					Credential: &accountManagementCredential{},
				}},
				PlatformCredentials:  []PlatformCredential{accountManagementPlatform(t, platformID)},
				ManagementCredential: validMgmt(t),
			},
		},
		{
			name: "v1 state with platform key only",
			snapshot: StateSnapshot{
				SchemaVersion: 1,
				Revision:      1,
				Accounts: []StateAccount{{
					Account:    accountManagementAccount(t, "account-a", false),
					Credential: &accountManagementCredential{},
				}},
				PlatformCredentials: []PlatformCredential{accountManagementPlatform(t, platformID)},
			},
		},
		{
			name: "missing key",
			snapshot: StateSnapshot{
				SchemaVersion: 2,
				Revision:      1,
				Accounts: []StateAccount{{
					Account:    accountManagementAccount(t, "account-a", false),
					Credential: &accountManagementCredential{},
				}},
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			repository := &accountManagementRepository{snapshot: test.snapshot}
			management, _ := NewAccountManagement(repository, time.Now)
			calls := 0
			target := missingID
			if len(test.snapshot.Accounts) != 0 {
				target = test.snapshot.Accounts[0].Account.ID
			}
			err := management.Activate(context.Background(), target, func(context.Context, accounts.AccountID, []byte) error {
				calls++
				return nil
			})
			if err == nil || err.Error() != "runtime_unavailable" || calls != 0 || len(repository.commits) != 0 {
				t.Fatalf("activation result = %v calls=%d commits=%d", err, calls, len(repository.commits))
			}
		})
	}

	repository := &accountManagementRepository{snapshot: StateSnapshot{}}
	management, _ := NewAccountManagement(repository, time.Now)
	if err := management.Delete(context.Background(), missingID); err == nil ||
		err.Error() != "account_unavailable" || len(repository.commits) != 0 {
		t.Fatalf("missing delete result = %v", err)
	}

	account := accountManagementAccount(t, "account-c", false)
	callbackRepository := &accountManagementRepository{snapshot: StateSnapshot{
		SchemaVersion: 2,
		Revision:      1,
		Accounts: []StateAccount{{
			Account: account, Credential: &accountManagementCredential{},
		}},
		PlatformCredentials:  []PlatformCredential{accountManagementPlatform(t, platformID)},
		ManagementCredential: validMgmt(t),
	}}
	callbackManagement, _ := NewAccountManagement(callbackRepository, time.Now)
	err := callbackManagement.Activate(
		context.Background(),
		account.ID,
		func(context.Context, accounts.AccountID, []byte) error {
			return fmt.Errorf("SENTINEL_CALLBACK_DETAIL")
		},
	)
	if err == nil || err.Error() != "runtime_unavailable" ||
		errors.Unwrap(err) != nil {
		t.Fatalf("callback failure was not normalized: %v", err)
	}
}

func accountManagementAccount(t *testing.T, id string, inactive bool) accounts.Account {
	t.Helper()
	accountID, _ := accounts.ParseAccountID(id)
	providerID, _ := accounts.ParseProviderID("google-gemini")
	kind, _ := accounts.ParseAccountKind("personal")
	scope, _ := accounts.ParseScopeKey("personal")
	display, _ := accounts.ParseDisplayLabel("Safe account")
	generation, _ := accounts.NewGeneration(1)
	timestamp, _ := accounts.ParseTimestamp(time.Date(2026, 7, 27, 12, 0, 0, 0, time.UTC).Format(time.RFC3339Nano))
	return accounts.Account{
		ID: accountID, ProviderID: providerID, Kind: kind, ScopeKey: scope,
		DisplayLabel: display, ManualInactive: inactive,
		AuthenticationState:  accounts.AuthenticationReady,
		SetupState:           accounts.SetupReady,
		CredentialGeneration: generation,
		CreatedAt:            timestamp, UpdatedAt: timestamp,
	}
}

func accountManagementPlatform(t *testing.T, platformID PlatformID) PlatformCredential {
	t.Helper()
	key, err := NewPlatformGatewayKey([]byte("sentinel-key-1234"))
	if err != nil {
		t.Fatal(err)
	}
	generation, _ := accounts.NewGeneration(1)
	return PlatformCredential{PlatformID: platformID, GatewayKey: key, Generation: generation}
}

func accountManagementAllZero(value []byte) bool {
	return reflect.DeepEqual(value, make([]byte, len(value)))
}

func accountManagementCloneSnapshot(snapshot StateSnapshot) StateSnapshot {
	cloned := StateSnapshot{
		SchemaVersion:       snapshot.SchemaVersion,
		Revision:            snapshot.Revision,
		Accounts:            append([]StateAccount(nil), snapshot.Accounts...),
		PlatformCredentials: append([]PlatformCredential(nil), snapshot.PlatformCredentials...),
		GenericAPIKeys:      append([]GenericAPIKey(nil), snapshot.GenericAPIKeys...),
	}
	if snapshot.ManagementCredential != nil && snapshot.ManagementCredential.Validate() == nil {
		if mgmt, err := snapshot.ManagementCredential.Clone(); err == nil {
			cloned.ManagementCredential = mgmt
		}
	}
	return cloned
}

func (*accountManagementCredential) Usable() bool { return true }
