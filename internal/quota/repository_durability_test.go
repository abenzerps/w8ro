package quota

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/core/models"
	"github.com/abenzerps/w8ro/internal/localfs"
	"github.com/abenzerps/w8ro/internal/testhome"
)

type codedQuotaFilesystemError struct {
	code  localfs.Code
	cause error
}

func (e codedQuotaFilesystemError) Error() string      { return string(e.code) }
func (e codedQuotaFilesystemError) Code() localfs.Code { return e.code }
func (e codedQuotaFilesystemError) Unwrap() error      { return e.cause }

type durabilityInjectingQuotaFilesystem struct {
	scoped                *localfs.ScopedEntry
	postReplaceCallbackEr error
	postCloseErr          error
}

func (f *durabilityInjectingQuotaFilesystem) Read(ctx context.Context, limit int64) ([]byte, bool, error) {
	return f.scoped.Read(ctx, limit)
}

func (f *durabilityInjectingQuotaFilesystem) WithExclusiveRecovery(
	ctx context.Context,
	limit int64,
	callback func(current []byte, exists bool, oversize bool, replace func([]byte) error) error,
) error {
	replaced := false
	err := f.scoped.WithExclusiveRecovery(ctx, limit, func(current []byte, exists bool, oversize bool, replace func([]byte) error) error {
		wrappedReplace := func(content []byte) error {
			if rErr := replace(content); rErr != nil {
				return rErr
			}
			replaced = true
			return nil
		}
		if cbErr := callback(current, exists, oversize, wrappedReplace); cbErr != nil {
			return cbErr
		}
		if replaced && f.postReplaceCallbackEr != nil {
			// Returning an error after replace inside real localfs.WithExclusiveRecovery
			// causes localfs itself to wrap it as a real *localfs.Error{CodeDurability}.
			return f.postReplaceCallbackEr
		}
		return nil
	})
	if err != nil {
		return err
	}
	if replaced && f.postCloseErr != nil {
		return codedQuotaFilesystemError{
			code:  localfs.CodeDurability,
			cause: f.postCloseErr,
		}
	}
	return nil
}

type internalStaticStateChecker struct {
	acc app.StateAccountPrecondition
}

func (c internalStaticStateChecker) CheckStatePrecondition(
	_ context.Context,
	_ accounts.ProviderID,
	_ accounts.AccountID,
) (app.StateAccountPrecondition, bool, error) {
	return c.acc, true, nil
}

func quotaDurabilityFixture(t *testing.T) (*localfs.ScopedEntry, string, app.StatePreconditionChecker, app.QuotaCommitRequest) {
	t.Helper()
	root := filepath.Join(testhome.PrivateDir(t, ".w8ro-quota-durability-"), "state-root")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	targetName, err := localfs.NewEntryName("quota.json")
	if err != nil {
		t.Fatal(err)
	}
	lockName, err := localfs.NewEntryName("mutation.lock")
	if err != nil {
		t.Fatal(err)
	}
	scoped, err := localfs.NewScopedEntry(root, targetName, lockName)
	if err != nil {
		t.Fatal(err)
	}

	pID, _ := accounts.ParseProviderID("google-gemini")
	aID, _ := accounts.ParseAccountID("acct-quota-dur")
	kind, _ := accounts.ParseAccountKind("personal")
	sKey, _ := accounts.ParseScopeKey("scope-main")
	gen, _ := accounts.NewGeneration(1)
	ts, _ := accounts.ParseTimestamp("2026-01-01T00:00:00Z")
	bucketID, _ := models.ParseQuotaBucketID("daily")
	remaining := int64(500_000)

	checker := internalStaticStateChecker{
		acc: app.StateAccountPrecondition{
			AccountID:            aID,
			ProviderID:           pID,
			Kind:                 kind,
			ScopeKey:             sKey,
			AuthenticationState:  accounts.AuthenticationReady,
			SetupState:           accounts.SetupReady,
			CredentialGeneration: gen,
		},
	}
	req := app.QuotaCommitRequest{
		ExpectedRevision: 0,
		Envelope: app.QuotaOwnerEnvelope{
			ProviderID:           pID,
			AccountID:            aID,
			CredentialGeneration: gen,
			CapturedAt:           ts,
			Freshness:            models.FreshnessFresh,
			Buckets: []app.QuotaBucketRow{{
				BucketID:        bucketID,
				RemainingMicros: &remaining,
			}},
		},
		OwnerPreconditions: []app.QuotaOwnerPrecondition{{
			ProviderID:       pID,
			AccountID:        aID,
			ExpectedPresence: false,
		}},
	}
	return scoped, root, checker, req
}

func TestQuotaCommitDurabilityErrorsNeverLeakStaleOrPrecondition(t *testing.T) {
	cases := []struct {
		name               string
		realLocalFSCause   error
		injectedCloseCause error
	}{
		{
			name:             "real localfs CodeDurability wrapping ErrPreconditionFailed",
			realLocalFSCause: ErrPreconditionFailed,
		},
		{
			name:             "real localfs CodeDurability wrapping ErrStaleRevision",
			realLocalFSCause: ErrStaleRevision,
		},
		{
			name:               "post-replace close error wrapped as CodeDurability",
			injectedCloseCause: errors.New("SENTINEL_QUOTA_CLOSE_FAILURE"),
		},
		{
			name:               "post-replace close error joined with ErrPreconditionFailed wrapped as CodeDurability",
			injectedCloseCause: errors.Join(errors.New("SENTINEL_QUOTA_CLOSE_FAILURE"), ErrPreconditionFailed),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			scoped, root, checker, req := quotaDurabilityFixture(t)
			fs := &durabilityInjectingQuotaFilesystem{
				scoped:                scoped,
				postReplaceCallbackEr: tc.realLocalFSCause,
				postCloseErr:          tc.injectedCloseCause,
			}
			repo := newRepositoryWithFilesystem(fs, checker)

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			result, err := repo.Commit(ctx, req)
			if !errors.Is(err, ErrQuotaUnavailable) ||
				errors.Is(err, ErrPreconditionFailed) ||
				errors.Is(err, ErrStaleRevision) ||
				result.Changed {
				t.Fatalf("Commit = (%#v, %v); want ErrQuotaUnavailable without stale/precondition, changed=false", result, err)
			}
			if _, statErr := os.Stat(filepath.Join(root, "quota.json")); statErr != nil {
				t.Fatalf("expected replaced quota.json to exist on disk: %v", statErr)
			}
		})
	}

	t.Run("typed-nil ScopedEntry remains nil inside quotaFilesystem interface", func(t *testing.T) {
		_, _, checker, req := quotaDurabilityFixture(t)
		var nilScoped *localfs.ScopedEntry
		repo := NewRepository(nilScoped, checker)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := repo.Load(ctx); !errors.Is(err, ErrQuotaUnavailable) {
			t.Fatalf("Load(nilScoped) = %v; want ErrQuotaUnavailable", err)
		}
		if _, err := repo.Commit(ctx, req); !errors.Is(err, ErrQuotaUnavailable) {
			t.Fatalf("Commit(nilScoped) = %v; want ErrQuotaUnavailable", err)
		}
	})

	t.Run("recursive durability detection handles joined and nested errors", func(t *testing.T) {
		joined := errors.Join(
			ErrStaleRevision,
			codedQuotaFilesystemError{code: localfs.CodeDurability, cause: ErrPreconditionFailed},
		)
		if !isDurabilityFilesystemError(joined) {
			t.Fatal("expected joined durability error to be detected")
		}
		nested := codedQuotaFilesystemError{
			code:  localfs.CodeIOUnavailable,
			cause: codedQuotaFilesystemError{code: localfs.CodeDurability, cause: ErrPreconditionFailed},
		}
		if !isDurabilityFilesystemError(nested) {
			t.Fatal("expected nested durability error to be detected")
		}
	})
}
