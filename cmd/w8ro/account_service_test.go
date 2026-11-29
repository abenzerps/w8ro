package main

import (
	"errors"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
)

func TestComposedAccountServiceEnableRequiresManagement(t *testing.T) {
	id := servingParityStateAccount(t).Account.ID
	for _, test := range []struct {
		name    string
		service *composedAccountService
	}{
		{"nil service", nil},
		{"missing management", &composedAccountService{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := test.service.Enable(t.Context(), id); !errors.Is(err, commandError(codeAccountUnavailable)) {
				t.Fatalf("Enable error = %v, want %s", err, codeAccountUnavailable)
			}
		})
	}
}

func TestComposedAccountServiceEnableDelegatesStateChange(t *testing.T) {
	for _, test := range []struct {
		name       string
		inactive   bool
		commitErr  error
		wantErr    string
		wantCommit int
	}{
		{name: "disabled account", inactive: true, wantCommit: 1},
		{name: "already enabled account"},
		{name: "commit fails", inactive: true, commitErr: errors.New("SENTINEL_ENABLE_COMMIT_FAILURE"), wantErr: "transient", wantCommit: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			entry := servingParityStateAccount(t)
			entry.Account.ManualInactive = test.inactive
			now := entry.Account.UpdatedAt.Time().Add(time.Minute)
			var events []string
			repo := &platformCoordinatorRepository{
				snapshot:  app.StateSnapshot{SchemaVersion: 1, Revision: 7, Accounts: []app.StateAccount{entry}},
				commitErr: test.commitErr,
				events:    &events,
			}
			management, err := app.NewAccountManagement(repo, func() time.Time { return now })
			if err != nil {
				t.Fatal(err)
			}
			service := &composedAccountService{management: management}
			err = service.Enable(t.Context(), entry.Account.ID)
			if test.wantErr == "" && err != nil || test.wantErr != "" && (err == nil || err.Error() != test.wantErr) {
				t.Fatalf("Enable error = %v, want %q", err, test.wantErr)
			}
			if repo.commits != test.wantCommit {
				t.Fatalf("state commits = %d, want %d", repo.commits, test.wantCommit)
			}
			wantAccount := entry.Account
			wantRevision := uint64(7)
			if test.inactive && test.wantErr == "" {
				wantAccount.ManualInactive = false
				wantAccount.UpdatedAt, _ = accounts.ParseTimestamp(now.Format(time.RFC3339Nano))
				wantRevision++
			}
			if repo.snapshot.Revision != wantRevision || len(repo.snapshot.Accounts) != 1 || repo.snapshot.Accounts[0].Account != wantAccount {
				t.Fatal("Enable did not preserve the expected account state and revision")
			}
		})
	}
}
