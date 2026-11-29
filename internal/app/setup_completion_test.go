package app

import (
	"context"
	"fmt"
	"testing"

	"github.com/abenzerps/w8ro/internal/core/accounts"
)

type setupTestCredential struct {
	usable bool
}

func (c *setupTestCredential) String() string             { return redactedValue }
func (c *setupTestCredential) GoString() string           { return redactedValue }
func (c *setupTestCredential) Format(s fmt.State, v rune) { formatRedacted(s, v) }
func (c *setupTestCredential) MarshalJSON() ([]byte, error) {
	return nil, sensitiveValueNotSerializableError{}
}
func (c *setupTestCredential) Dispose()     {}
func (c *setupTestCredential) Usable() bool { return c.usable }

func setupTestFact(enabled bool, auth AccountAuthenticationReadiness, setup AccountSetupReadiness) AccountReadinessFact {
	id, _ := accounts.ParseAccountID("account-setup-test")
	return AccountReadinessFact{
		AccountID:      id,
		DisplayLabel:   "test@example.invalid",
		Enabled:        enabled,
		Authentication: auth,
		Setup:          setup,
	}
}

func TestEvaluateSetupCompletionRuleTable(t *testing.T) {
	ready := setupTestFact(true, AccountAuthenticationReady, AccountSetupReady)
	disabled := setupTestFact(false, AccountAuthenticationReady, AccountSetupReady)
	needsAuth := setupTestFact(true, AccountAuthenticationActionRequired, AccountSetupReady)
	needsSetup := setupTestFact(true, AccountAuthenticationReady, AccountSetupActionRequired)

	tests := []struct {
		name  string
		input SetupCompletionInput
		want  SetupCompletion
	}{
		{
			name: "ready account running service one connected tool",
			input: SetupCompletionInput{
				Accounts:       []AccountReadinessFact{ready},
				ServiceRunning: true,
				ConnectedTools: 1,
				GenericAPIKeys: 0,
			},
			want: SetupCompletion{AccountReady: true, ClientReady: true, ServiceReady: true, Complete: true},
		},
		{
			name: "ready account running service no tools one generic api key",
			input: SetupCompletionInput{
				Accounts:       []AccountReadinessFact{ready},
				ServiceRunning: true,
				ConnectedTools: 0,
				GenericAPIKeys: 1,
			},
			want: SetupCompletion{AccountReady: true, ClientReady: true, ServiceReady: true, Complete: true},
		},
		{
			name: "disabled account only",
			input: SetupCompletionInput{
				Accounts:       []AccountReadinessFact{disabled},
				ServiceRunning: true,
				ConnectedTools: 1,
			},
			want: SetupCompletion{AccountReady: false, ClientReady: true, ServiceReady: true, Complete: false},
		},
		{
			name: "account needs authentication",
			input: SetupCompletionInput{
				Accounts:       []AccountReadinessFact{needsAuth},
				ServiceRunning: true,
				ConnectedTools: 1,
			},
			want: SetupCompletion{AccountReady: false, ClientReady: true, ServiceReady: true, Complete: false},
		},
		{
			name: "account needs setup",
			input: SetupCompletionInput{
				Accounts:       []AccountReadinessFact{needsSetup},
				ServiceRunning: true,
				ConnectedTools: 1,
			},
			want: SetupCompletion{AccountReady: false, ClientReady: true, ServiceReady: true, Complete: false},
		},
		{
			name: "no tools and no generic api keys",
			input: SetupCompletionInput{
				Accounts:       []AccountReadinessFact{ready},
				ServiceRunning: true,
				ConnectedTools: 0,
				GenericAPIKeys: 0,
			},
			want: SetupCompletion{AccountReady: true, ClientReady: false, ServiceReady: true, Complete: false},
		},
		{
			name: "service stopped",
			input: SetupCompletionInput{
				Accounts:       []AccountReadinessFact{ready},
				ServiceRunning: false,
				ConnectedTools: 1,
				GenericAPIKeys: 1,
			},
			want: SetupCompletion{AccountReady: true, ClientReady: true, ServiceReady: false, Complete: false},
		},
		{
			name: "mixed accounts with one ready succeeds",
			input: SetupCompletionInput{
				Accounts:       []AccountReadinessFact{disabled, needsAuth, needsSetup, ready},
				ServiceRunning: true,
				GenericAPIKeys: 1,
			},
			want: SetupCompletion{AccountReady: true, ClientReady: true, ServiceReady: true, Complete: true},
		},
		{
			name:  "empty input",
			input: SetupCompletionInput{},
			want:  SetupCompletion{},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := EvaluateSetupCompletion(test.input); got != test.want {
				t.Fatalf("EvaluateSetupCompletion(%+v) = %+v, want %+v", test.input, got, test.want)
			}
		})
	}
}

func TestProjectAccountReadinessMatchesProjection(t *testing.T) {
	providerID, _ := accounts.ParseProviderID("google-gemini")
	kind, _ := accounts.ParseAccountKind("personal")
	scope, _ := accounts.ParseScopeKey("personal")
	ts, _ := accounts.ParseTimestamp("2026-08-01T00:00:00Z")
	gen, _ := accounts.NewGeneration(1)

	makeAccount := func(idVal, labelVal string, inactive bool, auth accounts.AuthenticationState, setup accounts.SetupState, reason accounts.SetupReason, usable bool) StateAccount {
		id, _ := accounts.ParseAccountID(idVal)
		label, _ := accounts.ParseDisplayLabel(labelVal)
		return StateAccount{
			Account: accounts.Account{
				ID: id, ProviderID: providerID, Kind: kind, ScopeKey: scope, DisplayLabel: label,
				ManualInactive: inactive, AuthenticationState: auth, SetupState: setup, SetupReason: reason,
				CredentialGeneration: gen, CreatedAt: ts, UpdatedAt: ts,
			},
			Credential: &setupTestCredential{usable: usable},
		}
	}

	snapshot := StateSnapshot{
		SchemaVersion: 1,
		Revision:      1,
		Accounts: []StateAccount{
			makeAccount("acc-disabled", "disabled@example.invalid", true, accounts.AuthenticationReady, accounts.SetupReady, "", true),
			makeAccount("acc-auth", "auth@example.invalid", false, accounts.AuthenticationReauthRequired, accounts.SetupReady, "", true),
			makeAccount("acc-unusable", "unusable@example.invalid", false, accounts.AuthenticationReady, accounts.SetupReady, "", false),
			makeAccount("acc-setup", "setup@example.invalid", false, accounts.AuthenticationReady, accounts.SetupIncomplete, accounts.SetupReasonScopeUnavailable, true),
			makeAccount("acc-ready", "ready@example.invalid", false, accounts.AuthenticationReady, accounts.SetupReady, "", true),
		},
		PlatformCredentials: []PlatformCredential{},
	}

	projected := ProjectAccountReadiness(snapshot)
	if len(projected) != 5 {
		t.Fatalf("projected count = %d, want 5", len(projected))
	}
	wantReady := []bool{false, false, false, false, true}
	for index, fact := range projected {
		if got := AccountReadyForSetup(fact); got != wantReady[index] {
			t.Fatalf("fact[%d] (%s) AccountReadyForSetup = %v, want %v (fact=%+v)", index, fact.AccountID, got, wantReady[index], fact)
		}
	}

	repo := &readinessTestStateRepo{snapshot: snapshot}
	useCase, err := NewAccountReadinessProjection(repo)
	if err != nil {
		t.Fatal(err)
	}
	fromUseCase, err := useCase.Readiness(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(fromUseCase) != len(projected) {
		t.Fatalf("use-case count = %d, projected = %d", len(fromUseCase), len(projected))
	}
	for index := range projected {
		if fromUseCase[index] != projected[index] {
			t.Fatalf("mismatch at %d: usecase=%+v projected=%+v", index, fromUseCase[index], projected[index])
		}
	}
}

type readinessTestStateRepo struct {
	snapshot StateSnapshot
}

func (r *readinessTestStateRepo) Load(context.Context) (StateSnapshot, error) {
	return r.snapshot, nil
}

func (r *readinessTestStateRepo) Commit(context.Context, CommitRequest) (CommitResult, error) {
	return CommitResult{}, ErrAccountReadinessUnavailable
}
