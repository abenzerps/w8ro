package app

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/core/models"
)

type mockQuotaRepo struct {
	snapshot  QuotaSnapshot
	loadErr   error
	commitCnt int
}

func (m *mockQuotaRepo) Load(ctx context.Context) (QuotaSnapshot, error) {
	if m.loadErr != nil {
		return QuotaSnapshot{}, m.loadErr
	}
	return m.snapshot, nil
}

func (m *mockQuotaRepo) Commit(ctx context.Context, req QuotaCommitRequest) (QuotaCommitResult, error) {
	m.commitCnt++
	return QuotaCommitResult{}, errors.New("unexpected commit in read usecase")
}

type mockStateRepo struct {
	snapshot  StateSnapshot
	loadErr   error
	commitCnt int
}

func (m *mockStateRepo) Load(ctx context.Context) (StateSnapshot, error) {
	if m.loadErr != nil {
		return StateSnapshot{}, m.loadErr
	}
	return m.snapshot, nil
}

func (m *mockStateRepo) Commit(ctx context.Context, req CommitRequest) (CommitResult, error) {
	m.commitCnt++
	return CommitResult{}, errors.New("unexpected commit in read usecase")
}

type mockCredential struct {
	sentinel string
	unusable bool
	disposed bool
}

func (m *mockCredential) String() string   { return redactedValue }
func (m *mockCredential) GoString() string { return redactedValue }
func (m *mockCredential) Format(state fmt.State, verb rune) {
	formatRedacted(state, verb)
}
func (m *mockCredential) MarshalJSON() ([]byte, error) {
	return nil, sensitiveValueNotSerializableError{}
}
func (m *mockCredential) Dispose() {
	if m != nil {
		m.disposed = true
	}
}

func makeValidStateAccount(
	providerStr, accountStr string,
	kindStr string,
	manualInactive bool,
	authReady bool,
	setupReady bool,
) StateAccount {
	providerID, _ := accounts.ParseProviderID(providerStr)
	accountID, _ := accounts.ParseAccountID(accountStr)
	kind, _ := accounts.ParseAccountKind(kindStr)
	scopeKey, _ := accounts.ParseScopeKey("scope-test")
	displayLabel, _ := accounts.ParseDisplayLabel("Test Account")
	gen := accounts.Generation(1)
	ts, _ := accounts.ParseTimestamp("2026-01-01T00:00:00Z")

	authState := accounts.AuthenticationReady
	if !authReady {
		authState = accounts.AuthenticationReauthRequired
	}

	setupState := accounts.SetupReady
	setupReason := accounts.SetupReason("")
	if !setupReady {
		setupState = accounts.SetupIncomplete
		setupReason = accounts.SetupReasonScopeUnavailable
	}

	return StateAccount{
		Account: accounts.Account{
			ID:                   accountID,
			ProviderID:           providerID,
			Kind:                 kind,
			ScopeKey:             scopeKey,
			DisplayLabel:         displayLabel,
			ManualInactive:       manualInactive,
			AuthenticationState:  authState,
			SetupState:           setupState,
			SetupReason:          setupReason,
			CredentialGeneration: gen,
			CreatedAt:            ts,
			UpdatedAt:            ts,
		},
		Credential: &mockCredential{sentinel: "sentinel-valid-cred"},
	}
}

func makeQuotaEnvelope(
	providerStr, accountStr string,
	families []QuotaBucketRow,
) QuotaOwnerEnvelope {
	providerID, _ := accounts.ParseProviderID(providerStr)
	accountID, _ := accounts.ParseAccountID(accountStr)
	gen := accounts.Generation(1)
	ts, _ := accounts.ParseTimestamp("2026-01-01T00:00:00Z")

	if families == nil {
		families = []QuotaBucketRow{}
	}

	return QuotaOwnerEnvelope{
		ProviderID:           providerID,
		AccountID:            accountID,
		CredentialGeneration: gen,
		CapturedAt:           ts,
		Freshness:            models.FreshnessFresh,
		Buckets:              families,
	}
}

func quotaReadTestDescriptors(t *testing.T, providerIDs ...string) []ProviderDescriptor {
	t.Helper()
	if len(providerIDs) == 0 {
		providerIDs = []string{"google-gemini"}
	}
	personalKind, err := accounts.ParseAccountKind("personal")
	if err != nil {
		t.Fatal(err)
	}
	descriptors := make([]ProviderDescriptor, 0, len(providerIDs))
	for _, rawID := range providerIDs {
		providerID, parseErr := accounts.ParseProviderID(rawID)
		if parseErr != nil {
			t.Fatal(parseErr)
		}
		descriptors = append(descriptors, ProviderDescriptor{
			ProviderID:  providerID,
			DisplayName: "Test Provider " + rawID,
			AccountKinds: []ProviderKindDescriptor{
				{
					Kind:         personalKind,
					Capabilities: []ProviderCapability{ProviderCapabilityQuota},
				},
			},
		})
	}
	return descriptors
}

func TestQuotaReadUseCase_ConstructorValidation(t *testing.T) {
	qRepo := &mockQuotaRepo{}
	sRepo := &mockStateRepo{}
	validDescriptors := quotaReadTestDescriptors(t)

	_, err := NewQuotaReadUseCase(nil, sRepo, validDescriptors)
	if err == nil {
		t.Fatal("expected error for nil quota repo")
	}

	_, err = NewQuotaReadUseCase(qRepo, nil, validDescriptors)
	if err == nil {
		t.Fatal("expected error for nil state repo")
	}

	validProviderID, _ := accounts.ParseProviderID("google-gemini")
	validKind, _ := accounts.ParseAccountKind("personal")

	invalidDescriptorCases := []struct {
		name        string
		descriptors []ProviderDescriptor
	}{
		{name: "nil descriptors", descriptors: nil},
		{name: "empty descriptors", descriptors: []ProviderDescriptor{}},
		{
			name: "invalid provider ID",
			descriptors: []ProviderDescriptor{{
				DisplayName:  "Invalid",
				AccountKinds: []ProviderKindDescriptor{{Kind: validKind}},
			}},
		},
		{
			name: "duplicate provider ID",
			descriptors: []ProviderDescriptor{
				{
					ProviderID:   validProviderID,
					DisplayName:  "One",
					AccountKinds: []ProviderKindDescriptor{{Kind: validKind}},
				},
				{
					ProviderID:   validProviderID,
					DisplayName:  "Two",
					AccountKinds: []ProviderKindDescriptor{{Kind: validKind}},
				},
			},
		},
		{
			name: "invalid display name",
			descriptors: []ProviderDescriptor{{
				ProviderID:   validProviderID,
				DisplayName:  " ",
				AccountKinds: []ProviderKindDescriptor{{Kind: validKind}},
			}},
		},
		{
			name: "empty account kinds",
			descriptors: []ProviderDescriptor{{
				ProviderID:  validProviderID,
				DisplayName: "No Kinds",
			}},
		},
		{
			name: "invalid account kind",
			descriptors: []ProviderDescriptor{{
				ProviderID:   validProviderID,
				DisplayName:  "Bad Kind",
				AccountKinds: []ProviderKindDescriptor{{}},
			}},
		},
		{
			name: "duplicate account kind",
			descriptors: []ProviderDescriptor{{
				ProviderID:  validProviderID,
				DisplayName: "Dup Kind",
				AccountKinds: []ProviderKindDescriptor{
					{Kind: validKind, Capabilities: []ProviderCapability{ProviderCapabilityQuota}},
					{Kind: validKind},
				},
			}},
		},
		{
			name: "invalid connection info",
			descriptors: []ProviderDescriptor{{
				ProviderID:  validProviderID,
				DisplayName: "Bad Connection Info",
				AccountKinds: []ProviderKindDescriptor{{
					Kind:           validKind,
					ConnectionInfo: ConnectionInfo{title: "\x00bad"},
				}},
			}},
		},
		{
			name: "invalid capability",
			descriptors: []ProviderDescriptor{{
				ProviderID:  validProviderID,
				DisplayName: "Bad Cap",
				AccountKinds: []ProviderKindDescriptor{{
					Kind:         validKind,
					Capabilities: []ProviderCapability{"unknown_capability"},
				}},
			}},
		},
		{
			name: "duplicate capability",
			descriptors: []ProviderDescriptor{{
				ProviderID:  validProviderID,
				DisplayName: "Dup Cap",
				AccountKinds: []ProviderKindDescriptor{{
					Kind: validKind,
					Capabilities: []ProviderCapability{
						ProviderCapabilityQuota,
						ProviderCapabilityQuota,
					},
				}},
			}},
		},
	}
	for _, tc := range invalidDescriptorCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewQuotaReadUseCase(qRepo, sRepo, tc.descriptors); err == nil {
				t.Fatalf("expected fail-closed constructor error for %s", tc.name)
			}
		})
	}

	uc, err := NewQuotaReadUseCase(qRepo, sRepo, validDescriptors)
	if err != nil || uc == nil {
		t.Fatalf("unexpected construction failure: %v", err)
	}

	zeroUC := &QuotaReadUseCase{quotaRepo: qRepo, stateRepo: sRepo}
	if _, err := zeroUC.Execute(context.Background()); !errors.Is(err, ErrQuotaReadUseCaseInvalid) {
		t.Fatalf("zero-map Execute() = %v, want ErrQuotaReadUseCaseInvalid", err)
	}
}

func TestQuotaReadUseCase_EligiblePersonalRows(t *testing.T) {
	acc1 := makeValidStateAccount("google-gemini", "acc-1111", "personal", false, true, true)
	sRepo := &mockStateRepo{
		snapshot: StateSnapshot{
			SchemaVersion: 1,
			Revision:      1,
			Accounts:      []StateAccount{acc1},
		},
	}

	famID, _ := models.ParseQuotaBucketID("gemini-flash")
	rem := int64(800000)
	groupOrdinal := uint16(2)
	ts, _ := accounts.ParseTimestamp("2026-01-02T00:00:00Z")
	env1 := makeQuotaEnvelope("google-gemini", "acc-1111", []QuotaBucketRow{
		{BucketID: famID, GroupOrdinal: &groupOrdinal, RemainingMicros: &rem, ResetAt: &ts},
	})
	qRepo := &mockQuotaRepo{
		snapshot: QuotaSnapshot{
			Revision: 1,
			Owners:   []QuotaOwnerEnvelope{env1},
		},
	}

	uc, err := NewQuotaReadUseCase(qRepo, sRepo, quotaReadTestDescriptors(t))
	if err != nil {
		t.Fatalf("failed to construct use case: %v", err)
	}

	rows, err := uc.Execute(context.Background())
	if err != nil {
		t.Fatalf("execute failed: %v", err)
	}

	if len(rows) != 1 {
		t.Fatalf("expected 1 row, got %d", len(rows))
	}
	r := rows[0]
	if r.ProviderID.String() != "google-gemini" || r.AccountID.String() != "acc-1111" || r.BucketID.String() != "gemini-flash" {
		t.Fatalf("unexpected row identity: %+v", r)
	}
	if r.AccountLabel.String() != "Test Account" {
		t.Fatalf("unexpected account label: %q", r.AccountLabel.String())
	}
	if r.RemainingMicros == nil || *r.RemainingMicros != 800000 {
		t.Fatalf("unexpected remaining micros: %v", r.RemainingMicros)
	}
	if r.GroupOrdinal == nil || *r.GroupOrdinal != 2 {
		t.Fatalf("unexpected group ordinal: %v", r.GroupOrdinal)
	}
}

func TestQuotaReadUseCase_OtherKindAccountExcluded(t *testing.T) {
	accBiz := makeValidStateAccount("google-gemini", "acc-biz1", "other-kind", false, true, true)
	sRepo := &mockStateRepo{
		snapshot: StateSnapshot{
			SchemaVersion: 1,
			Revision:      1,
			Accounts:      []StateAccount{accBiz},
		},
	}

	famID, _ := models.ParseQuotaBucketID("gemini-flash")
	rem := int64(500000)
	envBiz := makeQuotaEnvelope("google-gemini", "acc-biz1", []QuotaBucketRow{
		{BucketID: famID, RemainingMicros: &rem},
	})
	qRepo := &mockQuotaRepo{
		snapshot: QuotaSnapshot{
			Revision: 1,
			Owners:   []QuotaOwnerEnvelope{envBiz},
		},
	}

	uc, _ := NewQuotaReadUseCase(qRepo, sRepo, quotaReadTestDescriptors(t))
	rows, err := uc.Execute(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("expected 0 rows for OtherKind account, got %d", len(rows))
	}
}

func TestQuotaReadUseCase_StaticCapabilityFilteringAndIsolation(t *testing.T) {
	secondProvider, _ := accounts.ParseProviderID("second-provider")
	noQuotaProvider, _ := accounts.ParseProviderID("no-quota-provider")
	workspaceKind, _ := accounts.ParseAccountKind("workspace")
	personalKind, _ := accounts.ParseAccountKind("personal")

	descriptors := []ProviderDescriptor{
		{
			ProviderID:  secondProvider,
			DisplayName: "Second Provider",
			AccountKinds: []ProviderKindDescriptor{
				{
					Kind:         workspaceKind,
					Capabilities: []ProviderCapability{ProviderCapabilityQuota},
				},
			},
		},
		{
			ProviderID:  noQuotaProvider,
			DisplayName: "No Quota Provider",
			AccountKinds: []ProviderKindDescriptor{
				{
					Kind:         personalKind,
					Capabilities: []ProviderCapability{ProviderCapabilityExecution},
				},
			},
		},
	}

	workspaceAcc := makeValidStateAccount("second-provider", "acc-ws", "workspace", false, true, true)
	personalNoCapAcc := makeValidStateAccount("no-quota-provider", "acc-no-cap", "personal", false, true, true)
	undeclaredAcc := makeValidStateAccount("undeclared-provider", "acc-undeclared", "personal", false, true, true)

	bucketID, _ := models.ParseQuotaBucketID("shared-bucket")
	rem := int64(750_000)
	qRepo := &mockQuotaRepo{
		snapshot: QuotaSnapshot{
			Revision: 1,
			Owners: []QuotaOwnerEnvelope{
				makeQuotaEnvelope("second-provider", "acc-ws", []QuotaBucketRow{{BucketID: bucketID, RemainingMicros: &rem}}),
				makeQuotaEnvelope("no-quota-provider", "acc-no-cap", []QuotaBucketRow{{BucketID: bucketID, RemainingMicros: &rem}}),
				makeQuotaEnvelope("undeclared-provider", "acc-undeclared", []QuotaBucketRow{{BucketID: bucketID, RemainingMicros: &rem}}),
			},
		},
	}
	sRepo := &mockStateRepo{
		snapshot: StateSnapshot{
			SchemaVersion: 1,
			Revision:      1,
			Accounts:      []StateAccount{workspaceAcc, personalNoCapAcc, undeclaredAcc},
		},
	}

	uc, err := NewQuotaReadUseCase(qRepo, sRepo, descriptors)
	if err != nil {
		t.Fatalf("NewQuotaReadUseCase failed: %v", err)
	}
	// Mutating caller-owned slice after construction must not alter filtering.
	descriptors[0].AccountKinds[0].Capabilities[0] = ProviderCapabilityExecution
	descriptors[1].AccountKinds[0].Capabilities[0] = ProviderCapabilityQuota

	rows, err := uc.Execute(context.Background())
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}
	if len(rows) != 1 || rows[0].ProviderID != secondProvider || rows[0].AccountID.String() != "acc-ws" {
		t.Fatalf("rows = %#v, want only second-provider/acc-ws", rows)
	}

	zeroQuotaStateRepo := &mockStateRepo{
		snapshot: StateSnapshot{
			SchemaVersion: 1,
			Revision:      1,
			Accounts: []StateAccount{
				makeValidStateAccount("second-provider", "acc-ws", "workspace", false, true, true),
				makeValidStateAccount("no-quota-provider", "acc-no-cap", "personal", false, true, true),
			},
		},
	}
	zeroQuotaUC, err := NewQuotaReadUseCase(qRepo, zeroQuotaStateRepo, []ProviderDescriptor{
		{
			ProviderID:  noQuotaProvider,
			DisplayName: "No Quota Provider",
			AccountKinds: []ProviderKindDescriptor{
				{
					Kind:         personalKind,
					Capabilities: []ProviderCapability{ProviderCapabilityExecution},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("NewQuotaReadUseCase with zero quota capabilities failed: %v", err)
	}
	zeroRows, err := zeroQuotaUC.Execute(context.Background())
	if err != nil || len(zeroRows) != 0 {
		t.Fatalf("zero-quota Execute() = (%v, %v), want empty slice", zeroRows, err)
	}
}

func TestQuotaReadUseCase_IneligiblePersonalExcluded(t *testing.T) {
	tests := []struct {
		name           string
		acc            StateAccount
		wantFailClosed bool
	}{
		{
			name: "manual_inactive",
			acc:  makeValidStateAccount("google-gemini", "acc-2222", "personal", true, true, true),
		},
		{
			name: "auth_not_ready",
			acc:  makeValidStateAccount("google-gemini", "acc-2222", "personal", false, false, true),
		},
		{
			name: "setup_not_ready",
			acc:  makeValidStateAccount("google-gemini", "acc-2222", "personal", false, true, false),
		},
		{
			name: "unusable_credential",
			acc: func() StateAccount {
				a := makeValidStateAccount("google-gemini", "acc-2222", "personal", false, true, true)
				a.Credential = &mockCredential{sentinel: "sentinel-unusable-cred", unusable: true}
				return a
			}(),
		},
		{
			name:           "nil_credential",
			wantFailClosed: true,
			acc: func() StateAccount {
				a := makeValidStateAccount("google-gemini", "acc-2222", "personal", false, true, true)
				a.Credential = nil
				return a
			}(),
		},
		{
			name:           "typed_nil_credential",
			wantFailClosed: true,
			acc: func() StateAccount {
				a := makeValidStateAccount("google-gemini", "acc-2222", "personal", false, true, true)
				var cred *mockCredential
				a.Credential = cred
				return a
			}(),
		},
	}

	famID, _ := models.ParseQuotaBucketID("gemini-flash")
	rem := int64(100000)
	env := makeQuotaEnvelope("google-gemini", "acc-2222", []QuotaBucketRow{
		{BucketID: famID, RemainingMicros: &rem},
	})
	qRepo := &mockQuotaRepo{
		snapshot: QuotaSnapshot{
			Revision: 1,
			Owners:   []QuotaOwnerEnvelope{env},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sRepo := &mockStateRepo{
				snapshot: StateSnapshot{
					SchemaVersion: 1,
					Revision:      1,
					Accounts:      []StateAccount{tt.acc},
				},
			}
			uc, _ := NewQuotaReadUseCase(qRepo, sRepo, quotaReadTestDescriptors(t))
			rows, err := uc.Execute(context.Background())
			if tt.wantFailClosed {
				if err == nil {
					t.Fatalf("expected fail-closed error for %s", tt.name)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(rows) != 0 {
				t.Fatalf("expected 0 rows for ineligible account (%s), got %d", tt.name, len(rows))
			}
		})
	}

	t.Run("unusable_credential_hides_account_without_affecting_healthy_sibling", func(t *testing.T) {
		unusable := makeValidStateAccount("google-gemini", "acc-unusable", "personal", false, true, true)
		unusable.Credential = &mockCredential{sentinel: "sentinel-unusable", unusable: true}
		healthy := makeValidStateAccount("google-gemini", "acc-healthy", "personal", false, true, true)
		qRepoSibling := &mockQuotaRepo{
			snapshot: QuotaSnapshot{
				Revision: 1,
				Owners: []QuotaOwnerEnvelope{
					makeQuotaEnvelope("google-gemini", "acc-unusable", []QuotaBucketRow{{BucketID: famID, RemainingMicros: &rem}}),
					makeQuotaEnvelope("google-gemini", "acc-healthy", []QuotaBucketRow{{BucketID: famID, RemainingMicros: &rem}}),
				},
			},
		}
		sRepoSibling := &mockStateRepo{
			snapshot: StateSnapshot{
				SchemaVersion: 1,
				Revision:      1,
				Accounts:      []StateAccount{unusable, healthy},
			},
		}
		uc, _ := NewQuotaReadUseCase(qRepoSibling, sRepoSibling, quotaReadTestDescriptors(t))
		rows, err := uc.Execute(context.Background())
		if err != nil {
			t.Fatalf("unexpected error with unusable sibling: %v", err)
		}
		if len(rows) != 1 || rows[0].AccountID.String() != "acc-healthy" {
			t.Fatalf("rows = %#v, want only acc-healthy", rows)
		}
	})
}

func TestQuotaReadUseCase_AbsentOrEmptyEnvelopeNoRows(t *testing.T) {
	acc1 := makeValidStateAccount("google-gemini", "acc-1111", "personal", false, true, true)
	sRepo := &mockStateRepo{
		snapshot: StateSnapshot{
			SchemaVersion: 1,
			Revision:      1,
			Accounts:      []StateAccount{acc1},
		},
	}

	famID, _ := models.ParseQuotaBucketID("gemini-flash")
	rem := int64(100)

	// Envelope 1: absent owner acc-absent
	envAbsent := makeQuotaEnvelope("google-gemini", "acc-absent", []QuotaBucketRow{
		{BucketID: famID, RemainingMicros: &rem},
	})

	// Envelope 2: present owner acc-1111 but empty families
	envEmpty := makeQuotaEnvelope("google-gemini", "acc-1111", []QuotaBucketRow{})

	qRepo := &mockQuotaRepo{
		snapshot: QuotaSnapshot{
			Revision: 1,
			Owners:   []QuotaOwnerEnvelope{envAbsent, envEmpty},
		},
	}

	uc, _ := NewQuotaReadUseCase(qRepo, sRepo, quotaReadTestDescriptors(t))
	rows, err := uc.Execute(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("expected 0 rows for absent/empty envelopes, got %d", len(rows))
	}
}

func TestQuotaReadUseCase_CanonicalOrdering(t *testing.T) {
	accB := makeValidStateAccount("google-gemini", "acc-b", "personal", false, true, true)
	accA := makeValidStateAccount("google-gemini", "acc-a", "personal", false, true, true)
	sRepo := &mockStateRepo{
		snapshot: StateSnapshot{
			SchemaVersion: 1,
			Revision:      1,
			Accounts:      []StateAccount{accB, accA},
		},
	}

	famPro, _ := models.ParseQuotaBucketID("gemini-pro")
	famFlash, _ := models.ParseQuotaBucketID("gemini-flash")
	rem := int64(500000)

	envB := makeQuotaEnvelope("google-gemini", "acc-b", []QuotaBucketRow{
		{BucketID: famPro, RemainingMicros: &rem},
		{BucketID: famFlash, RemainingMicros: &rem},
	})
	envA := makeQuotaEnvelope("google-gemini", "acc-a", []QuotaBucketRow{
		{BucketID: famPro, RemainingMicros: &rem},
	})

	qRepo := &mockQuotaRepo{
		snapshot: QuotaSnapshot{
			Revision: 1,
			Owners:   []QuotaOwnerEnvelope{envB, envA},
		},
	}

	uc, _ := NewQuotaReadUseCase(qRepo, sRepo, quotaReadTestDescriptors(t))
	rows, err := uc.Execute(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(rows) != 3 {
		t.Fatalf("expected 3 rows, got %d", len(rows))
	}

	// Expected order:
	// 1. (google-gemini, acc-a, gemini-pro)
	// 2. (google-gemini, acc-b, gemini-flash)
	// 3. (google-gemini, acc-b, gemini-pro)
	if rows[0].AccountID.String() != "acc-a" || rows[0].BucketID.String() != "gemini-pro" {
		t.Fatalf("row 0 mismatch: %+v", rows[0])
	}
	if rows[1].AccountID.String() != "acc-b" || rows[1].BucketID.String() != "gemini-flash" {
		t.Fatalf("row 1 mismatch: %+v", rows[1])
	}
	if rows[2].AccountID.String() != "acc-b" || rows[2].BucketID.String() != "gemini-pro" {
		t.Fatalf("row 2 mismatch: %+v", rows[2])
	}
}

func TestQuotaReadUseCase_ProviderDeclaredOrdinalOrderingIsTotal(t *testing.T) {
	accountZ := makeValidStateAccount("provider-z", "account-z", "personal", false, true, true)
	accountA := makeValidStateAccount("provider-a", "account-a", "personal", false, true, true)
	labelAlpha, _ := accounts.ParseDisplayLabel("alpha@example.com")
	labelZulu, _ := accounts.ParseDisplayLabel("zulu@example.com")
	accountZ.Account.DisplayLabel = labelAlpha
	accountA.Account.DisplayLabel = labelZulu
	remaining := int64(500_000)
	ordinalZero := uint16(0)
	ordinalOne := uint16(1)
	bucket := func(id string, ordinal *uint16) QuotaBucketRow {
		t.Helper()
		bucketID, err := models.ParseQuotaBucketID(id)
		if err != nil {
			t.Fatal(err)
		}
		return QuotaBucketRow{
			BucketID: bucketID, GroupOrdinal: ordinal, RemainingMicros: &remaining,
		}
	}
	quotaRepo := &mockQuotaRepo{snapshot: QuotaSnapshot{
		Revision: 1,
		Owners: []QuotaOwnerEnvelope{
			makeQuotaEnvelope("provider-a", "account-a", []QuotaBucketRow{
				bucket("zulu-bucket", &ordinalZero),
			}),
			makeQuotaEnvelope("provider-z", "account-z", []QuotaBucketRow{
				bucket("ordinal-zero-z", &ordinalZero),
				bucket("absent-z", nil),
				bucket("ordinal-one", &ordinalOne),
				bucket("ordinal-zero-a", &ordinalZero),
				bucket("absent-a", nil),
			}),
		},
	}}
	stateRepo := &mockStateRepo{snapshot: StateSnapshot{
		SchemaVersion: 1,
		Revision:      1, Accounts: []StateAccount{accountA, accountZ},
	}}
	useCase, err := NewQuotaReadUseCase(quotaRepo, stateRepo, quotaReadTestDescriptors(t, "provider-a", "provider-z"))
	if err != nil {
		t.Fatal(err)
	}
	rows, err := useCase.Execute(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"alpha@example.com/ordinal-zero-a",
		"alpha@example.com/ordinal-zero-z",
		"alpha@example.com/ordinal-one",
		"alpha@example.com/absent-a",
		"alpha@example.com/absent-z",
		"zulu@example.com/zulu-bucket",
	}
	if len(rows) != len(want) {
		t.Fatalf("rows=%#v", rows)
	}
	for index, row := range rows {
		got := row.AccountLabel.String() + "/" + row.BucketID.String()
		if got != want[index] {
			t.Fatalf("row[%d]=%q want=%q", index, got, want[index])
		}
	}
}

func TestQuotaReadUseCase_FictionalProviderCarriesOpaqueWindowsWithoutCodeBranch(t *testing.T) {
	stateAccount := makeValidStateAccount(
		"fictional-provider", "fictional-account", "personal", false, true, true,
	)
	remaining := int64(500_000)
	dailyID, _ := models.ParseQuotaBucketID("daily-bucket")
	monthlyID, _ := models.ParseQuotaBucketID("monthly-bucket")
	absentID, _ := models.ParseQuotaBucketID("absent-window")
	daily, _ := models.ParseQuotaWindow("daily")
	monthly, _ := models.ParseQuotaWindow("monthly")
	group, _ := models.ParseQuotaLabel("Fictional quota group")
	bucketLabel, _ := models.ParseQuotaLabel("Monthly bucket")
	envelope := makeQuotaEnvelope(
		"fictional-provider",
		"fictional-account",
		[]QuotaBucketRow{
			{BucketID: monthlyID, Window: &monthly, GroupLabel: &group, BucketLabel: &bucketLabel, RemainingMicros: &remaining},
			{BucketID: absentID, GroupLabel: &group, RemainingMicros: &remaining},
			{BucketID: dailyID, Window: &daily, GroupLabel: &group, RemainingMicros: &remaining},
		},
	)
	useCase, err := NewQuotaReadUseCase(
		&mockQuotaRepo{snapshot: QuotaSnapshot{Revision: 1, Owners: []QuotaOwnerEnvelope{envelope}}},
		&mockStateRepo{snapshot: StateSnapshot{SchemaVersion: 1, Revision: 1, Accounts: []StateAccount{stateAccount}}},
		quotaReadTestDescriptors(t, "fictional-provider"),
	)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := useCase.Execute(context.Background())
	if err != nil || len(rows) != 3 {
		t.Fatalf("rows=%#v err=%v", rows, err)
	}
	if rows[0].BucketID.String() != "absent-window" || rows[0].Window != nil ||
		rows[1].BucketID.String() != "daily-bucket" || rows[1].Window == nil ||
		rows[1].Window.String() != "daily" ||
		rows[2].BucketID.String() != "monthly-bucket" || rows[2].Window == nil ||
		rows[2].Window.String() != "monthly" || rows[2].GroupLabel == nil ||
		rows[2].GroupLabel.String() != "Fictional quota group" || rows[2].BucketLabel == nil ||
		rows[2].BucketLabel.String() != "Monthly bucket" {
		t.Fatalf("opaque quota facts were altered: %#v", rows)
	}
}

func TestQuotaReadUseCase_SentinelSafety(t *testing.T) {
	acc1 := makeValidStateAccount("google-gemini", "acc-1111", "personal", false, true, true)
	sRepo := &mockStateRepo{
		snapshot: StateSnapshot{
			SchemaVersion: 1,
			Revision:      1,
			Accounts:      []StateAccount{acc1},
		},
	}

	famID, _ := models.ParseQuotaBucketID("gemini-flash")
	rem := int64(100000)
	env1 := makeQuotaEnvelope("google-gemini", "acc-1111", []QuotaBucketRow{
		{BucketID: famID, RemainingMicros: &rem},
	})
	qRepo := &mockQuotaRepo{
		snapshot: QuotaSnapshot{
			Revision: 1,
			Owners:   []QuotaOwnerEnvelope{env1},
		},
	}

	uc, _ := NewQuotaReadUseCase(qRepo, sRepo, quotaReadTestDescriptors(t))
	rows, err := uc.Execute(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if err := rows[0].Validate(); err != nil {
		t.Fatalf("row validation failed: %v", err)
	}
}

func TestQuotaReadUseCase_ZeroNetworkMutationBackground(t *testing.T) {
	acc1 := makeValidStateAccount("google-gemini", "acc-1111", "personal", false, true, true)
	sRepo := &mockStateRepo{
		snapshot: StateSnapshot{
			SchemaVersion: 1,
			Revision:      1,
			Accounts:      []StateAccount{acc1},
		},
	}
	famID, _ := models.ParseQuotaBucketID("gemini-flash")
	rem := int64(100000)
	env1 := makeQuotaEnvelope("google-gemini", "acc-1111", []QuotaBucketRow{
		{BucketID: famID, RemainingMicros: &rem},
	})
	qRepo := &mockQuotaRepo{
		snapshot: QuotaSnapshot{
			Revision: 1,
			Owners:   []QuotaOwnerEnvelope{env1},
		},
	}

	uc, _ := NewQuotaReadUseCase(qRepo, sRepo, quotaReadTestDescriptors(t))
	_, err := uc.Execute(context.Background())
	if err != nil {
		t.Fatalf("execute failed: %v", err)
	}

	if qRepo.commitCnt != 0 || sRepo.commitCnt != 0 {
		t.Fatalf("expected 0 commits, got qRepo: %d, sRepo: %d", qRepo.commitCnt, sRepo.commitCnt)
	}
}

func TestQuotaReadUseCase_FullDisplayLabelPreservedInAccountLabel(t *testing.T) {
	const email = "secret_developer@enterprise.internal"
	acc := makeValidStateAccount("google-gemini", "acc-secret", "personal", false, true, true)
	display, err := accounts.ParseDisplayLabel(email)
	if err != nil {
		t.Fatal(err)
	}
	acc.Account.DisplayLabel = display

	famID, _ := models.ParseQuotaBucketID("gemini-pro")
	rem := int64(450000)
	env := makeQuotaEnvelope("google-gemini", "acc-secret", []QuotaBucketRow{
		{BucketID: famID, RemainingMicros: &rem},
	})

	qRepo := &mockQuotaRepo{
		snapshot: QuotaSnapshot{
			Revision: 1,
			Owners:   []QuotaOwnerEnvelope{env},
		},
	}
	sRepo := &mockStateRepo{
		snapshot: StateSnapshot{
			SchemaVersion: 1,
			Revision:      1,
			Accounts:      []StateAccount{acc},
		},
	}

	uc, err := NewQuotaReadUseCase(qRepo, sRepo, quotaReadTestDescriptors(t))
	if err != nil {
		t.Fatal(err)
	}

	rows, err := uc.Execute(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("expected 1 row, got %d", len(rows))
	}

	row := rows[0]
	if row.AccountLabel.String() != email {
		t.Fatalf("got AccountLabel %q, want full display label %q", row.AccountLabel.String(), email)
	}
}

func TestQuotaReadUseCase_FullDisplayLabelsProduceRowsWithoutAffectingSiblings(t *testing.T) {
	acc1 := makeValidStateAccount("google-gemini", "acc-1", "personal", false, true, true)
	disp1, err := accounts.ParseDisplayLabel("John Doe @example.com")
	if err != nil {
		t.Fatal(err)
	}
	acc1.Account.DisplayLabel = disp1

	acc2 := makeValidStateAccount("google-gemini", "acc-2", "personal", false, true, true)
	disp2, err := accounts.ParseDisplayLabel("alice@example.com")
	if err != nil {
		t.Fatal(err)
	}
	acc2.Account.DisplayLabel = disp2

	bucket1, _ := models.ParseQuotaBucketID("gemini-pro")
	bucket2, _ := models.ParseQuotaBucketID("gemini-flash")
	rem1 := int64(100000)
	rem2 := int64(200000)

	env1 := makeQuotaEnvelope("google-gemini", "acc-1", []QuotaBucketRow{
		{BucketID: bucket1, RemainingMicros: &rem1},
	})
	env2 := makeQuotaEnvelope("google-gemini", "acc-2", []QuotaBucketRow{
		{BucketID: bucket2, RemainingMicros: &rem2},
	})

	qRepo := &mockQuotaRepo{
		snapshot: QuotaSnapshot{
			Revision: 1,
			Owners:   []QuotaOwnerEnvelope{env1, env2},
		},
	}
	sRepo := &mockStateRepo{
		snapshot: StateSnapshot{
			SchemaVersion: 1,
			Revision:      1,
			Accounts:      []StateAccount{acc1, acc2},
		},
	}

	uc, err := NewQuotaReadUseCase(qRepo, sRepo, quotaReadTestDescriptors(t))
	if err != nil {
		t.Fatal(err)
	}

	rows, err := uc.Execute(context.Background())
	if err != nil {
		t.Fatalf("expected Execute to succeed, got: %v", err)
	}

	if len(rows) != 2 {
		t.Fatalf("expected 2 rows, got %d", len(rows))
	}

	if rows[0].AccountID.String() != "acc-1" || rows[0].AccountLabel.String() != "John Doe @example.com" {
		t.Fatalf("row 0 mismatch: %+v", rows[0])
	}
	if rows[1].AccountID.String() != "acc-2" || rows[1].AccountLabel.String() != "alice@example.com" {
		t.Fatalf("row 1 mismatch: %+v", rows[1])
	}
}

func TestQuotaReadUseCase_ProjectsFreshnessAndCapturedAt(t *testing.T) {
	acc1 := makeValidStateAccount("google-gemini", "acc-fresh", "personal", false, true, true)
	disp1, _ := accounts.ParseDisplayLabel("alpha@example.com")
	acc1.Account.DisplayLabel = disp1

	acc2 := makeValidStateAccount("google-gemini", "acc-stale", "personal", false, true, true)
	disp2, _ := accounts.ParseDisplayLabel("bravo@example.com")
	acc2.Account.DisplayLabel = disp2

	bucket, _ := models.ParseQuotaBucketID("gemini-pro")
	rem := int64(500000)

	envFresh := makeQuotaEnvelope("google-gemini", "acc-fresh", []QuotaBucketRow{{BucketID: bucket, RemainingMicros: &rem}})
	envFresh.Freshness = models.FreshnessFresh
	envFresh.CapturedAt, _ = accounts.ParseTimestamp("2026-08-01T10:00:00Z")

	envStale := makeQuotaEnvelope("google-gemini", "acc-stale", []QuotaBucketRow{{BucketID: bucket, RemainingMicros: &rem}})
	envStale.Freshness = models.FreshnessStale
	envStale.CapturedAt, _ = accounts.ParseTimestamp("2026-07-31T08:15:00Z")

	uc, err := NewQuotaReadUseCase(
		&mockQuotaRepo{snapshot: QuotaSnapshot{Revision: 1, Owners: []QuotaOwnerEnvelope{envFresh, envStale}}},
		&mockStateRepo{snapshot: StateSnapshot{SchemaVersion: 1, Revision: 1, Accounts: []StateAccount{acc1, acc2}}},
		quotaReadTestDescriptors(t),
	)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := uc.Execute(context.Background())
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("expected 2 rows, got %d", len(rows))
	}
	if rows[0].Freshness != models.FreshnessFresh || rows[0].CapturedAt.String() != "2026-08-01T10:00:00Z" {
		t.Fatalf("fresh row mismatch: %+v", rows[0])
	}
	if rows[1].Freshness != models.FreshnessStale || rows[1].CapturedAt.String() != "2026-07-31T08:15:00Z" {
		t.Fatalf("stale row mismatch: %+v", rows[1])
	}
	invalid := rows[0]
	invalid.Freshness = ""
	if invalid.Validate() == nil {
		t.Fatal("row with empty freshness validated")
	}
	invalid = rows[0]
	invalid.CapturedAt = accounts.Timestamp{}
	if invalid.Validate() == nil {
		t.Fatal("row with empty captured_at validated")
	}
}

func (m *mockCredential) Usable() bool { return m != nil && !m.unusable }

type partialStateRepo struct {
	snapshot StateSnapshot
	loadErr  error
	loads    int
}

func (r *partialStateRepo) Load(context.Context) (StateSnapshot, error) {
	r.loads++
	return r.snapshot, r.loadErr
}

func (r *partialStateRepo) Commit(context.Context, CommitRequest) (CommitResult, error) {
	return CommitResult{}, errors.New("unexpected commit")
}

func TestQuotaReadUseCase_ContextGuardsFailClosed(t *testing.T) {
	qRepo := &mockQuotaRepo{}
	sRepo := &partialStateRepo{}
	uc, err := NewQuotaReadUseCase(qRepo, sRepo, quotaReadTestDescriptors(t))
	if err != nil {
		t.Fatal(err)
	}

	if _, err := uc.Execute(nil); !errors.Is(err, ErrQuotaReadUseCaseInvalid) {
		t.Fatalf("Execute(nil) = %v, want ErrQuotaReadUseCaseInvalid", err)
	}
	if sRepo.loads != 0 {
		t.Fatalf("Execute(nil) touched state repo %d times", sRepo.loads)
	}

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := uc.Execute(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("Execute(canceled) = %v, want context.Canceled", err)
	}
	if sRepo.loads != 0 {
		t.Fatalf("Execute(canceled) touched state repo %d times", sRepo.loads)
	}
}

func TestQuotaReadUseCase_DisposesStateCredentialsOnAllExitPaths(t *testing.T) {
	buildFixtures := func(t *testing.T) (StateSnapshot, *mockCredential, *PlatformGatewayKey, *ManagementCredential, []GenericAPIKey) {
		t.Helper()
		cred := &mockCredential{sentinel: "sentinel-quota-read-cred"}
		acc := makeValidStateAccount("google-gemini", "acc-dispose", "personal", false, true, true)
		acc.Credential = cred

		platformID, _ := ParsePlatformID("platform-a")
		platformKey, err := NewPlatformGatewayKey([]byte("0123456789abcdef0123456789abcdef"))
		if err != nil {
			t.Fatal(err)
		}
		mgmtKey, err := NewManagementCredential([]byte("fedcba9876543210fedcba9876543210"))
		if err != nil {
			t.Fatal(err)
		}
		keyID, _ := ParseGenericAPIKeyID("0123456789abcdef0123456789abcdef")
		keyName, _ := accounts.ParseDisplayLabel("quota-key")
		keyTS, _ := accounts.ParseTimestamp("2026-01-01T00:00:00Z")
		verifier, err := NewGenericAPIKeyVerifierFromRaw([]byte("raw_key_sentinel_for_quota_read_disposal_test"))
		if err != nil {
			t.Fatal(err)
		}
		genericKeys := []GenericAPIKey{{ID: keyID, Name: keyName, CreatedAt: keyTS, Verifier: verifier}}
		snapshot := StateSnapshot{
			SchemaVersion:        2,
			Revision:             1,
			Accounts:             []StateAccount{acc},
			PlatformCredentials:  []PlatformCredential{{PlatformID: platformID, GatewayKey: platformKey, Generation: 1}},
			GenericAPIKeys:       genericKeys,
			ManagementCredential: mgmtKey,
		}
		return snapshot, cred, platformKey, mgmtKey, genericKeys
	}

	assertDisposed := func(t *testing.T, cred *mockCredential, platformKey *PlatformGatewayKey, mgmtKey *ManagementCredential, genericKeys []GenericAPIKey) {
		t.Helper()
		if !cred.disposed {
			t.Fatal("provider credential was not disposed")
		}
		if err := platformKey.UseBytes(func([]byte) error { return nil }); err == nil {
			t.Fatal("platform gateway key was not disposed")
		}
		if err := mgmtKey.UseBytes(func([]byte) error { return nil }); err == nil {
			t.Fatal("management credential was not disposed")
		}
		if genericKeys[0] != (GenericAPIKey{}) {
			t.Fatal("generic API key slice entry was not cleared")
		}
	}

	famID, _ := models.ParseQuotaBucketID("gemini-flash")
	rem := int64(500000)
	validQuotaRepo := &mockQuotaRepo{
		snapshot: QuotaSnapshot{
			Revision: 1,
			Owners: []QuotaOwnerEnvelope{
				makeQuotaEnvelope("google-gemini", "acc-dispose", []QuotaBucketRow{{BucketID: famID, RemainingMicros: &rem}}),
			},
		},
	}

	t.Run("success", func(t *testing.T) {
		snapshot, cred, platformKey, mgmtKey, genericKeys := buildFixtures(t)
		uc, err := NewQuotaReadUseCase(validQuotaRepo, &partialStateRepo{snapshot: snapshot}, quotaReadTestDescriptors(t))
		if err != nil {
			t.Fatal(err)
		}
		rows, err := uc.Execute(context.Background())
		if err != nil || len(rows) != 1 {
			t.Fatalf("Execute() = (%v, %v), want 1 row", rows, err)
		}
		assertDisposed(t, cred, platformKey, mgmtKey, genericKeys)
	})

	t.Run("partial_snapshot_on_load_error", func(t *testing.T) {
		snapshot, cred, platformKey, mgmtKey, genericKeys := buildFixtures(t)
		loadErr := errors.New("state_load_partial_failure")
		uc, err := NewQuotaReadUseCase(validQuotaRepo, &partialStateRepo{snapshot: snapshot, loadErr: loadErr}, quotaReadTestDescriptors(t))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := uc.Execute(context.Background()); !errors.Is(err, loadErr) {
			t.Fatalf("Execute() err = %v, want %v", err, loadErr)
		}
		assertDisposed(t, cred, platformKey, mgmtKey, genericKeys)
	})

	t.Run("state_validation_error", func(t *testing.T) {
		snapshot, cred, platformKey, mgmtKey, genericKeys := buildFixtures(t)
		snapshot.SchemaVersion = 99
		uc, err := NewQuotaReadUseCase(validQuotaRepo, &partialStateRepo{snapshot: snapshot}, quotaReadTestDescriptors(t))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := uc.Execute(context.Background()); err == nil {
			t.Fatal("expected state validation failure")
		}
		assertDisposed(t, cred, platformKey, mgmtKey, genericKeys)
	})

	t.Run("ineligible_account_still_disposes_all_credentials", func(t *testing.T) {
		snapshot, cred, platformKey, mgmtKey, genericKeys := buildFixtures(t)
		cred.unusable = true
		uc, err := NewQuotaReadUseCase(validQuotaRepo, &partialStateRepo{snapshot: snapshot}, quotaReadTestDescriptors(t))
		if err != nil {
			t.Fatal(err)
		}
		rows, err := uc.Execute(context.Background())
		if err != nil || len(rows) != 0 {
			t.Fatalf("Execute() = (%v, %v), want 0 rows", rows, err)
		}
		assertDisposed(t, cred, platformKey, mgmtKey, genericKeys)
	})
}
