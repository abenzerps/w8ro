package app

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/core/accounts"
)

type accountReadinessRepository struct {
	snapshot     StateSnapshot
	loadErr      error
	loads        int
	commits      int
	networkCalls int
}

func (repository *accountReadinessRepository) Load(
	context.Context,
) (StateSnapshot, error) {
	repository.loads++
	return repository.snapshot, repository.loadErr
}

func (repository *accountReadinessRepository) Commit(
	context.Context,
	CommitRequest,
) (CommitResult, error) {
	repository.commits++
	return CommitResult{}, errors.New("unexpected_commit")
}

func TestAccountReadinessProjectionProjectsSafeFactsReadOnly(t *testing.T) {
	specs := []modelReadAccountSpec{
		{
			provider: "provider", account: "enabled-ready",
			kind: "personal", scope: "personal", generation: 1,
		},
		{
			provider: "provider", account: "disabled-ready",
			kind: "personal", scope: "personal", generation: 1,
			manualInactive: true,
		},
		{
			provider: "provider", account: "auth-required",
			kind: "personal", scope: "personal", generation: 1,
			authenticationNotReady: true,
		},
		{
			provider: "provider", account: "setup-required",
			kind: "personal", scope: "personal", generation: 1,
			setupIncomplete: true,
		},
	}
	snapshot, credentials := availabilityStateSnapshot(t, specs)
	displayLabel, err := accounts.ParseDisplayLabel(
		"SENTINEL_ACCOUNT_LABEL@example.invalid",
	)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Accounts[0].Account.DisplayLabel = displayLabel
	repository := &accountReadinessRepository{snapshot: snapshot}
	projection, err := NewAccountReadinessProjection(repository)
	if err != nil {
		t.Fatal(err)
	}
	facts, err := projection.Readiness(context.Background())
	if err != nil || len(facts) != 4 {
		t.Fatalf("readiness = %#v/%v", facts, err)
	}
	if facts[0].DisplayLabel != "SENTINEL_ACCOUNT_LABEL@example.invalid" ||
		!facts[0].Enabled ||
		facts[0].Authentication != AccountAuthenticationReady ||
		facts[0].Setup != AccountSetupReady ||
		!facts[0].ActivationReady {
		t.Fatalf("enabled ready fact = %#v", facts[0])
	}
	if facts[1].Enabled || facts[1].ActivationReady {
		t.Fatalf("disabled fact = %#v", facts[1])
	}
	if facts[2].Authentication != AccountAuthenticationActionRequired ||
		facts[2].ActivationReady {
		t.Fatalf("authentication fact = %#v", facts[2])
	}
	if facts[3].Setup != AccountSetupActionRequired ||
		facts[3].ActivationReady {
		t.Fatalf("setup fact = %#v", facts[3])
	}
	if repository.loads != 1 || repository.commits != 0 ||
		repository.networkCalls != 0 {
		t.Fatalf(
			"repository loads=%d commits=%d network=%d",
			repository.loads,
			repository.commits,
			repository.networkCalls,
		)
	}
	for _, credential := range credentials {
		if credential.disposeCalls != 1 ||
			credential.formatCalls != 0 ||
			credential.stringCalls != 0 ||
			credential.goStringCalls != 0 ||
			credential.marshalCalls != 0 {
			t.Fatalf("projection observed credential bytes: %#v", credential)
		}
	}
}

func TestAccountReadinessProjectionEmptyAndFailure(t *testing.T) {
	for _, test := range []struct {
		name       string
		repository *accountReadinessRepository
		wantErr    error
	}{
		{
			name:       "empty",
			repository: &accountReadinessRepository{snapshot: StateSnapshot{SchemaVersion: 1, Revision: 1}},
		},
		{
			name: "read failure",
			repository: &accountReadinessRepository{
				loadErr: errors.New(
					"SENTINEL_ACCOUNT_LABEL@example.invalid " +
						"/private/state.json credential",
				),
			},
			wantErr: ErrAccountReadinessUnavailable,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			projection, err := NewAccountReadinessProjection(test.repository)
			if err != nil {
				t.Fatal(err)
			}
			facts, gotErr := projection.Readiness(context.Background())
			if len(facts) != 0 || !errors.Is(gotErr, test.wantErr) {
				t.Fatalf("readiness = %#v/%v, want %v", facts, gotErr, test.wantErr)
			}
			if gotErr != nil &&
				(strings.Contains(gotErr.Error(), "SENTINEL_ACCOUNT_LABEL") ||
					strings.Contains(gotErr.Error(), "/private/")) {
				t.Fatalf("projection leaked error detail: %v", gotErr)
			}
			if test.repository.commits != 0 {
				t.Fatal("projection committed durable state")
			}
		})
	}
}

func TestAccountReadinessProjectionRejectsInvalidInvocation(t *testing.T) {
	if projection, err := NewAccountReadinessProjection(nil); projection != nil ||
		!errors.Is(err, ErrAccountReadinessProjectionInvalid) {
		t.Fatalf("nil repository constructor = %#v/%v", projection, err)
	}
	projection, err := NewAccountReadinessProjection(
		&accountReadinessRepository{snapshot: StateSnapshot{SchemaVersion: 1, Revision: 1}},
	)
	if err != nil {
		t.Fatal(err)
	}
	if facts, err := projection.Readiness(nil); facts != nil ||
		!errors.Is(err, ErrAccountReadinessProjectionInvalid) {
		t.Fatalf("nil context readiness = %#v/%v", facts, err)
	}
	var nilProjection *AccountReadinessProjection
	if facts, err := nilProjection.Readiness(context.Background()); facts != nil ||
		!errors.Is(err, ErrAccountReadinessProjectionInvalid) {
		t.Fatalf("nil projection readiness = %#v/%v", facts, err)
	}
}
