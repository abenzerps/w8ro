package quota_test

import (
	"bytes"
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/core/models"
	"github.com/abenzerps/w8ro/internal/localfs"
	"github.com/abenzerps/w8ro/internal/quota"
	"github.com/abenzerps/w8ro/internal/testhome"
)

type mockStateChecker struct {
	acc   app.StateAccountPrecondition
	found bool
	err   error
}

func (m *mockStateChecker) CheckStatePrecondition(
	ctx context.Context,
	providerID accounts.ProviderID,
	accountID accounts.AccountID,
) (app.StateAccountPrecondition, bool, error) {
	return m.acc, m.found, m.err
}

func repositoryTestRoot(t *testing.T) string {
	t.Helper()
	return filepath.Join(testhome.PrivateDir(t, ".w8ro-quota-test-"), "state-root")
}

func setupTestRepository(t *testing.T) (quota.Repository, string, *mockStateChecker) {
	t.Helper()
	root := repositoryTestRoot(t)
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatalf("failed to create root dir: %v", err)
	}

	scoped := quotaTestScopedEntry(t, root)

	pID, _ := accounts.ParseProviderID("google-gemini")
	aID, _ := accounts.ParseAccountID("acct_test")
	kind, _ := accounts.ParseAccountKind("personal")
	sKey, _ := accounts.ParseScopeKey("scope_main")
	gen, _ := accounts.NewGeneration(1)

	checker := &mockStateChecker{
		acc: app.StateAccountPrecondition{
			AccountID:            aID,
			ProviderID:           pID,
			Kind:                 kind,
			ScopeKey:             sKey,
			ManualInactive:       false,
			AuthenticationState:  accounts.AuthenticationReady,
			SetupState:           accounts.SetupReady,
			CredentialGeneration: gen,
		},
		found: true,
	}

	repo := quota.NewRepository(scoped, checker)
	return repo, root, checker
}

func quotaTestScopedEntry(t *testing.T, root string) *localfs.ScopedEntry {
	t.Helper()
	targetName, _ := localfs.NewEntryName("quota.json")
	lockName, _ := localfs.NewEntryName("mutation.lock")
	scoped, err := localfs.NewScopedEntry(root, targetName, lockName)
	if err != nil {
		t.Fatalf("failed to create ScopedEntry: %v", err)
	}
	return scoped
}

func deadlineContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func TestRepository_Load_MissingFile(t *testing.T) {
	t.Parallel()
	repo, _, _ := setupTestRepository(t)
	ctx := deadlineContext(t)

	snap, err := repo.Load(ctx)
	if err != nil {
		t.Fatalf("unexpected error loading missing file: %v", err)
	}
	if snap.Revision != 0 {
		t.Errorf("expected revision 0 for missing file, got %d", snap.Revision)
	}
	if len(snap.Owners) != 0 {
		t.Errorf("expected 0 owners for missing file, got %d", len(snap.Owners))
	}
}

func TestRepository_KnownOlderVersionsLoadEmptyAndOrdinaryCommitAtomicallySupersedesToV3(t *testing.T) {
	t.Parallel()
	fixtures := []struct {
		name   string
		legacy []byte
	}{
		{
			name: "v1",
			legacy: []byte(`{
  "schema_version": 1,
  "revision": 7,
  "owners": [{
    "provider_id": "google-gemini",
    "account_id": "acct_test",
    "credential_generation": 1,
    "captured_at": "2026-07-25T20:00:00Z",
    "freshness": "fresh",
    "families": [{"family_id":"gemini","remaining_micros":500000,"reset_at":null}]
  }]
}`),
		},
		{
			name: "v2",
			legacy: []byte(`{
  "schema_version": 2,
  "revision": 8,
  "owners": [{
    "provider_id": "google-gemini",
    "account_id": "acct_test",
    "credential_generation": 1,
    "captured_at": "2026-07-25T20:00:00Z",
    "freshness": "fresh",
    "buckets": [{"bucket_id":"gemini-weekly","window":"weekly","group_label":"Gemini","bucket_label":null,"remaining_micros":500000,"reset_at":null}]
  }]
}`),
		},
	}
	for _, fixture := range fixtures {
		t.Run(fixture.name, func(t *testing.T) {
			t.Parallel()
			repo, root, checker := setupTestRepository(t)
			ctx := deadlineContext(t)
			quotaPath := filepath.Join(root, "quota.json")
			if err := os.WriteFile(quotaPath, fixture.legacy, 0o600); err != nil {
				t.Fatal(err)
			}
			snapshot, err := repo.Load(ctx)
			if err != nil || snapshot.Revision != 0 || snapshot.Owners == nil || len(snapshot.Owners) != 0 {
				t.Fatalf("known %s Load = %#v, %v", fixture.name, snapshot, err)
			}
			envelope := quotaTestEnvelope(t, checker, "gemini-weekly")
			result, err := repo.Commit(ctx, app.QuotaCommitRequest{
				ExpectedRevision: 0,
				Envelope:         envelope,
				OwnerPreconditions: []app.QuotaOwnerPrecondition{{
					ProviderID: envelope.ProviderID, AccountID: envelope.AccountID,
					ExpectedPresence: false,
				}},
			})
			if err != nil || !result.Changed || result.QuotaSnapshot.Revision < app.CacheRebuildRevisionMin || result.QuotaSnapshot.Revision >= app.CacheRebuildRevisionMin<<1 {
				t.Fatalf("known %s ordinary Commit = (changed=%v rev=%d), %v", fixture.name, result.Changed, result.QuotaSnapshot.Revision, err)
			}
			encoded, err := os.ReadFile(quotaPath)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Contains(encoded, []byte(`"schema_version": 3`)) ||
				!bytes.Contains(encoded, []byte(`"group_ordinal": null`)) ||
				!bytes.Contains(encoded, []byte(`"bucket_id": "gemini-weekly"`)) ||
				bytes.Contains(encoded, []byte(`"family_id"`)) || bytes.Contains(encoded, []byte(`"families"`)) {
				t.Fatalf("%s was not superseded by canonical v3: %s", fixture.name, encoded)
			}
		})
	}
}

func TestRepository_CorruptEmptyOversizeAndInvalidContent_LoadEmptyAndCommitRebuilds(t *testing.T) {
	t.Parallel()
	fixtures := []struct {
		name string
		data []byte
	}{
		{name: "empty file", data: []byte{}},
		{name: "malformed JSON", data: []byte(`{"schema_version":`)},
		{name: "missing version", data: []byte(`{"revision":1,"owners":[]}`)},
		{name: "undiscriminated version", data: []byte(`{"schema_version":"1","revision":1,"owners":[]}`)},
		{name: "forward version", data: []byte(`{"schema_version":4,"revision":1,"owners":[]}`)},
		{name: "invalid current v3 missing group ordinal", data: []byte(`{"schema_version":3,"revision":1,"owners":[{"provider_id":"google-gemini","account_id":"acct_test","credential_generation":1,"captured_at":"2026-07-25T20:00:00Z","freshness":"fresh","buckets":[{"bucket_id":"daily","window":null,"group_label":null,"bucket_label":null,"remaining_micros":1,"reset_at":null}]}]}`)},
		{name: "invalid known v1", data: []byte(`{"schema_version":1,"revision":1,"owners":null}`)},
		{name: "known v1 with unknown field", data: []byte(`{"schema_version":1,"revision":1,"owners":[],"unexpected":true}`)},
		{name: "invalid known v2", data: []byte(`{"schema_version":2,"revision":1,"owners":[{"provider_id":"google-gemini","account_id":"acct_test","credential_generation":1,"captured_at":"2026-07-25T20:00:00Z","freshness":"fresh","buckets":null}]}`)},
		{name: "unordered known v2 buckets", data: []byte(`{"schema_version":2,"revision":1,"owners":[{"provider_id":"google-gemini","account_id":"acct_test","credential_generation":1,"captured_at":"2026-07-25T20:00:00Z","freshness":"fresh","buckets":[{"bucket_id":"z","window":null,"group_label":null,"bucket_label":null,"remaining_micros":1,"reset_at":null},{"bucket_id":"a","window":null,"group_label":null,"bucket_label":null,"remaining_micros":1,"reset_at":null}]}]}`)},
		{name: "known v2 with v3 field", data: []byte(`{"schema_version":2,"revision":1,"owners":[{"provider_id":"google-gemini","account_id":"acct_test","credential_generation":1,"captured_at":"2026-07-25T20:00:00Z","freshness":"fresh","buckets":[{"bucket_id":"daily","window":null,"group_label":null,"group_ordinal":0,"bucket_label":null,"remaining_micros":1,"reset_at":null}]}]}`)},
		{name: "oversize", data: bytes.Repeat([]byte("x"), int(quota.MaxQuotaDocumentBytes)+1)},
	}
	for _, fixture := range fixtures {
		t.Run(fixture.name, func(t *testing.T) {
			t.Parallel()
			repo, root, checker := setupTestRepository(t)
			ctx := deadlineContext(t)
			quotaPath := filepath.Join(root, "quota.json")
			if err := os.WriteFile(quotaPath, fixture.data, 0o600); err != nil {
				t.Fatal(err)
			}
			snapshot, err := repo.Load(ctx)
			if err != nil || snapshot.Revision != 0 || len(snapshot.Owners) != 0 {
				t.Fatalf("Load on %s = %#v, %v", fixture.name, snapshot, err)
			}
			// Stale observation cannot overwrite corrupt quota content.
			staleEnv := quotaTestEnvelope(t, checker, "daily")
			staleEnv.Freshness = models.FreshnessStale
			if _, err := repo.Commit(ctx, app.QuotaCommitRequest{
				ExpectedRevision: 0,
				Envelope:         staleEnv,
				OwnerPreconditions: []app.QuotaOwnerPrecondition{{
					ProviderID: staleEnv.ProviderID, AccountID: staleEnv.AccountID,
					ExpectedPresence: false,
				}},
			}); !errors.Is(err, quota.ErrPreconditionFailed) {
				t.Fatalf("stale Commit on %s = %v, want ErrPreconditionFailed", fixture.name, err)
			}
			afterStale, readErr := os.ReadFile(quotaPath)
			if readErr != nil || !bytes.Equal(afterStale, fixture.data) {
				t.Fatalf("stale Commit mutated %s", fixture.name)
			}
			// Fresh observation rebuilds canonical v3 at a CSPRNG non-colliding revision.
			envelope := quotaTestEnvelope(t, checker, "daily")
			res, err := repo.Commit(ctx, app.QuotaCommitRequest{
				ExpectedRevision: 0,
				Envelope:         envelope,
				OwnerPreconditions: []app.QuotaOwnerPrecondition{{
					ProviderID: envelope.ProviderID, AccountID: envelope.AccountID,
					ExpectedPresence: false,
				}},
			})
			rebuiltRev := res.QuotaSnapshot.Revision
			if err != nil || !res.Changed || rebuiltRev < app.CacheRebuildRevisionMin || rebuiltRev >= app.CacheRebuildRevisionMin<<1 {
				t.Fatalf("fresh Commit on %s = (changed=%v rev=%d), %v", fixture.name, res.Changed, rebuiltRev, err)
			}
			// A concurrent second rebuild using ExpectedRevision 0 fails closed with ErrStaleRevision.
			if _, err := repo.Commit(ctx, app.QuotaCommitRequest{
				ExpectedRevision: 0,
				Envelope:         envelope,
				OwnerPreconditions: []app.QuotaOwnerPrecondition{{
					ProviderID: envelope.ProviderID, AccountID: envelope.AccountID,
					ExpectedPresence: false,
				}},
			}); !errors.Is(err, quota.ErrStaleRevision) {
				t.Fatalf("second rebuild at rev 0 on %s = %v, want ErrStaleRevision", fixture.name, err)
			}
			reloaded, err := repo.Load(ctx)
			if err != nil || reloaded.Revision != rebuiltRev || len(reloaded.Owners) != 1 {
				t.Fatalf("reloaded after %s rebuild = (rev=%d owners=%d), %v", fixture.name, reloaded.Revision, len(reloaded.Owners), err)
			}
			// Subsequent normal commit increments monotonically from rebuiltRev.
			updated := quotaTestEnvelope(t, checker, "daily")
			updatedRemaining := int64(250_000)
			updated.Buckets[0].RemainingMicros = &updatedRemaining
			gen := checker.acc.CredentialGeneration
			nextRes, err := repo.Commit(ctx, app.QuotaCommitRequest{
				ExpectedRevision: rebuiltRev,
				Envelope:         updated,
				OwnerPreconditions: []app.QuotaOwnerPrecondition{{
					ProviderID: updated.ProviderID, AccountID: updated.AccountID,
					ExpectedPresence: true, ExpectedGeneration: &gen,
				}},
			})
			if err != nil || !nextRes.Changed || nextRes.QuotaSnapshot.Revision != rebuiltRev+1 {
				t.Fatalf("normal Commit after rebuild on %s = (changed=%v rev=%d), %v", fixture.name, nextRes.Changed, nextRes.QuotaSnapshot.Revision, err)
			}
		})
	}
}

func TestRepository_CorruptQuotaRebuildPreventsABAStaleOverwrite(t *testing.T) {
	t.Parallel()
	repo, root, checker := setupTestRepository(t)
	ctx := deadlineContext(t)
	gen := checker.acc.CredentialGeneration

	// 1. Seed valid quota from absent state with a CSPRNG revision in [2^51, 2^52).
	initialEnv := quotaTestEnvelope(t, checker, "daily")
	seedRes, err := repo.Commit(ctx, app.QuotaCommitRequest{
		ExpectedRevision: 0,
		Envelope:         initialEnv,
		OwnerPreconditions: []app.QuotaOwnerPrecondition{{
			ProviderID: initialEnv.ProviderID, AccountID: initialEnv.AccountID,
			ExpectedPresence: false,
		}},
	})
	initialRev := seedRes.QuotaSnapshot.Revision
	if err != nil || initialRev < app.CacheRebuildRevisionMin || initialRev >= app.CacheRebuildRevisionMin<<1 {
		t.Fatalf("seed absent quota = (rev=%d, err=%v), want rev in [2^51, 2^52)", initialRev, err)
	}

	// Job 1 observes initialRev before corruption.
	observedByOldJob, err := repo.Load(ctx)
	if err != nil || observedByOldJob.Revision != initialRev {
		t.Fatalf("old job Load = (rev=%d, err=%v), want rev %d", observedByOldJob.Revision, err, initialRev)
	}

	// 2. Corrupt quota.json on disk.
	quotaPath := filepath.Join(root, "quota.json")
	if err := os.WriteFile(quotaPath, []byte("corrupt_aba_quota{{{"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 3. Another process loads corrupt quota (rev 0) and rebuilds with fresh observation.
	corruptLoad, err := repo.Load(ctx)
	if err != nil || corruptLoad.Revision != 0 {
		t.Fatalf("corrupt Load = (rev=%d, err=%v), want rev 0", corruptLoad.Revision, err)
	}
	freshEnv := quotaTestEnvelope(t, checker, "daily")
	freshRemaining := int64(900_000)
	freshEnv.Buckets[0].RemainingMicros = &freshRemaining
	rebuildRes, err := repo.Commit(ctx, app.QuotaCommitRequest{
		ExpectedRevision: 0,
		Envelope:         freshEnv,
		OwnerPreconditions: []app.QuotaOwnerPrecondition{{
			ProviderID: freshEnv.ProviderID, AccountID: freshEnv.AccountID,
			ExpectedPresence: false,
		}},
	})
	if err != nil {
		t.Fatalf("rebuild Commit failed: %v", err)
	}
	rebuiltRev := rebuildRes.QuotaSnapshot.Revision
	if rebuiltRev == initialRev || rebuiltRev < app.CacheRebuildRevisionMin || rebuiltRev >= app.CacheRebuildRevisionMin<<1 {
		t.Fatalf("rebuiltRev = %d, want disjoint CSPRNG revision != %d in [2^51, 2^52)", rebuiltRev, initialRev)
	}

	// 4. Old job's failure path attempts to write its pre-corruption envelope as stale using initialRev.
	staleEnv := observedByOldJob.Owners[0]
	staleEnv.Freshness = models.FreshnessStale
	if _, err := repo.Commit(ctx, app.QuotaCommitRequest{
		ExpectedRevision: observedByOldJob.Revision,
		Envelope:         staleEnv,
		OwnerPreconditions: []app.QuotaOwnerPrecondition{{
			ProviderID: staleEnv.ProviderID, AccountID: staleEnv.AccountID,
			ExpectedPresence: true, ExpectedGeneration: &gen,
		}},
	}); !errors.Is(err, quota.ErrStaleRevision) {
		t.Fatalf("old job stale Commit = %v, want ErrStaleRevision", err)
	}

	// 5. Verify fresh rebuilt quota is preserved untouched.
	after, err := repo.Load(ctx)
	if err != nil || after.Revision != rebuiltRev || len(after.Owners) != 1 {
		t.Fatalf("Load after rejected ABA = (rev=%d owners=%d err=%v), want rev=%d", after.Revision, len(after.Owners), err, rebuiltRev)
	}
	if after.Owners[0].Freshness != models.FreshnessFresh ||
		after.Owners[0].Buckets[0].RemainingMicros == nil ||
		*after.Owners[0].Buckets[0].RemainingMicros != freshRemaining {
		t.Fatalf("fresh rebuilt quota was overwritten: freshness=%v", after.Owners[0].Freshness)
	}

	// 6. Repeated corruption chooses a distinct revision so a reader of rebuiltRev cannot ABA-overwrite.
	if err := os.WriteFile(quotaPath, []byte("corrupt_aba_quota_second{{{"), 0o600); err != nil {
		t.Fatal(err)
	}
	secondFresh := quotaTestEnvelope(t, checker, "daily")
	secondRemaining := int64(800_000)
	secondFresh.Buckets[0].RemainingMicros = &secondRemaining
	secondRebuild, err := repo.Commit(ctx, app.QuotaCommitRequest{
		ExpectedRevision: 0,
		Envelope:         secondFresh,
		OwnerPreconditions: []app.QuotaOwnerPrecondition{{
			ProviderID: secondFresh.ProviderID, AccountID: secondFresh.AccountID,
			ExpectedPresence: false,
		}},
	})
	if err != nil {
		t.Fatalf("second rebuild failed: %v", err)
	}
	secondRev := secondRebuild.QuotaSnapshot.Revision
	if secondRev == rebuiltRev || secondRev == initialRev || secondRev < app.CacheRebuildRevisionMin || secondRev >= app.CacheRebuildRevisionMin<<1 {
		t.Fatalf("second rebuild rev = %d collided with prior (%d, %d) or out of range", secondRev, initialRev, rebuiltRev)
	}
	if _, err := repo.Commit(ctx, app.QuotaCommitRequest{
		ExpectedRevision: rebuiltRev,
		Envelope:         staleEnv,
		OwnerPreconditions: []app.QuotaOwnerPrecondition{{
			ProviderID: staleEnv.ProviderID, AccountID: staleEnv.AccountID,
			ExpectedPresence: true, ExpectedGeneration: &gen,
		}},
	}); !errors.Is(err, quota.ErrStaleRevision) {
		t.Fatalf("old job against repeated rebuild = %v, want ErrStaleRevision", err)
	}
}

func TestRepository_DeleteRecreatePreventsABAOldCommitOverwrite(t *testing.T) {
	t.Parallel()
	repo, root, checker := setupTestRepository(t)
	ctx := deadlineContext(t)
	gen := checker.acc.CredentialGeneration

	// 1. Process A seeds absent quota (rev1), then Process B advances it (rev1+1).
	seedEnv := quotaTestEnvelope(t, checker, "daily")
	seedRes, err := repo.Commit(ctx, app.QuotaCommitRequest{
		ExpectedRevision: 0,
		Envelope:         seedEnv,
		OwnerPreconditions: []app.QuotaOwnerPrecondition{{
			ProviderID: seedEnv.ProviderID, AccountID: seedEnv.AccountID,
			ExpectedPresence: false,
		}},
	})
	if err != nil || !seedRes.Changed {
		t.Fatalf("seed Commit failed: %v", err)
	}
	rev1 := seedRes.QuotaSnapshot.Revision
	if rev1 < app.CacheRebuildRevisionMin || rev1 >= app.CacheRebuildRevisionMin<<1 {
		t.Fatalf("rev1 = %d, want in [2^51, 2^52)", rev1)
	}

	stepEnv := quotaTestEnvelope(t, checker, "daily")
	stepRemaining := int64(600_000)
	stepEnv.Buckets[0].RemainingMicros = &stepRemaining
	stepRes, err := repo.Commit(ctx, app.QuotaCommitRequest{
		ExpectedRevision: rev1,
		Envelope:         stepEnv,
		OwnerPreconditions: []app.QuotaOwnerPrecondition{{
			ProviderID: stepEnv.ProviderID, AccountID: stepEnv.AccountID,
			ExpectedPresence: true, ExpectedGeneration: &gen,
		}},
	})
	if err != nil || !stepRes.Changed || stepRes.QuotaSnapshot.Revision != rev1+1 {
		t.Fatalf("step Commit = (changed=%v rev=%d err=%v), want rev=%d", stepRes.Changed, stepRes.QuotaSnapshot.Revision, err, rev1+1)
	}

	// 2. Delete quota.json; Process A recreates fresh data (rev2), then Process B advances it (rev2+1).
	quotaPath := filepath.Join(root, "quota.json")
	if err := os.Remove(quotaPath); err != nil {
		t.Fatal(err)
	}
	deletedLoad, err := repo.Load(ctx)
	if err != nil || deletedLoad.Revision != 0 {
		t.Fatalf("Load after delete = (rev=%d err=%v), want rev 0", deletedLoad.Revision, err)
	}

	recreateEnv := quotaTestEnvelope(t, checker, "daily")
	recreateRemaining := int64(850_000)
	recreateEnv.Buckets[0].RemainingMicros = &recreateRemaining
	recreateRes, err := repo.Commit(ctx, app.QuotaCommitRequest{
		ExpectedRevision: 0,
		Envelope:         recreateEnv,
		OwnerPreconditions: []app.QuotaOwnerPrecondition{{
			ProviderID: recreateEnv.ProviderID, AccountID: recreateEnv.AccountID,
			ExpectedPresence: false,
		}},
	})
	if err != nil || !recreateRes.Changed {
		t.Fatalf("recreate Commit failed: %v", err)
	}
	rev2 := recreateRes.QuotaSnapshot.Revision
	if rev2 == rev1 || rev2 == rev1+1 || rev2 < app.CacheRebuildRevisionMin || rev2 >= app.CacheRebuildRevisionMin<<1 {
		t.Fatalf("rev2 = %d, want disjoint CSPRNG revision != (%d, %d) in [2^51, 2^52)", rev2, rev1, rev1+1)
	}

	latestEnv := quotaTestEnvelope(t, checker, "daily")
	latestRemaining := int64(950_000)
	latestEnv.Buckets[0].RemainingMicros = &latestRemaining
	latestRes, err := repo.Commit(ctx, app.QuotaCommitRequest{
		ExpectedRevision: rev2,
		Envelope:         latestEnv,
		OwnerPreconditions: []app.QuotaOwnerPrecondition{{
			ProviderID: latestEnv.ProviderID, AccountID: latestEnv.AccountID,
			ExpectedPresence: true, ExpectedGeneration: &gen,
		}},
	})
	if err != nil || !latestRes.Changed || latestRes.QuotaSnapshot.Revision != rev2+1 {
		t.Fatalf("latest Commit = (changed=%v rev=%d err=%v), want rev=%d", latestRes.Changed, latestRes.QuotaSnapshot.Revision, err, rev2+1)
	}

	// 3. Process A's old pending retry/stale commit with rev1+1 (and rev1) is rejected with ErrStaleRevision.
	staleFromBeforeDelete := stepEnv
	staleFromBeforeDelete.Freshness = models.FreshnessStale
	for _, oldRev := range []uint64{rev1, rev1 + 1} {
		if _, err := repo.Commit(ctx, app.QuotaCommitRequest{
			ExpectedRevision: oldRev,
			Envelope:         staleFromBeforeDelete,
			OwnerPreconditions: []app.QuotaOwnerPrecondition{{
				ProviderID: staleFromBeforeDelete.ProviderID, AccountID: staleFromBeforeDelete.AccountID,
				ExpectedPresence: true, ExpectedGeneration: &gen,
			}},
		}); !errors.Is(err, quota.ErrStaleRevision) {
			t.Fatalf("old stale Commit at rev %d = %v, want ErrStaleRevision", oldRev, err)
		}
	}

	after, err := repo.Load(ctx)
	if err != nil || after.Revision != rev2+1 || len(after.Owners) != 1 {
		t.Fatalf("Load after rejected delete-recreate ABA = (rev=%d owners=%d err=%v), want rev=%d", after.Revision, len(after.Owners), err, rev2+1)
	}
	if after.Owners[0].Freshness != models.FreshnessFresh ||
		after.Owners[0].Buckets[0].RemainingMicros == nil ||
		*after.Owners[0].Buckets[0].RemainingMicros != latestRemaining {
		t.Fatalf("latest recreated quota was overwritten: freshness=%v", after.Owners[0].Freshness)
	}
}

func quotaTestEnvelope(
	t *testing.T,
	checker *mockStateChecker,
	bucketValue string,
) app.QuotaOwnerEnvelope {
	t.Helper()
	capturedAt, _ := accounts.ParseTimestamp("2026-07-25T20:00:00Z")
	bucketID, err := models.ParseQuotaBucketID(bucketValue)
	if err != nil {
		t.Fatal(err)
	}
	remaining := int64(500_000)
	return app.QuotaOwnerEnvelope{
		ProviderID:           checker.acc.ProviderID,
		AccountID:            checker.acc.AccountID,
		CredentialGeneration: checker.acc.CredentialGeneration,
		CapturedAt:           capturedAt,
		Freshness:            models.FreshnessFresh,
		Buckets: []app.QuotaBucketRow{{
			BucketID: bucketID, RemainingMicros: &remaining,
		}},
	}
}

func TestRepository_Commit_InitialAndIdempotent(t *testing.T) {
	t.Parallel()
	repo, _, checker := setupTestRepository(t)
	ctx := deadlineContext(t)

	pID := checker.acc.ProviderID
	aID := checker.acc.AccountID
	gen := checker.acc.CredentialGeneration
	ts, _ := accounts.ParseTimestamp("2026-07-25T20:00:00Z")
	fID, _ := models.ParseQuotaBucketID("gemini-flash")
	window, _ := models.ParseQuotaWindow("weekly")
	groupLabel, _ := models.ParseQuotaLabel("Gemini group")
	bucketLabel, _ := models.ParseQuotaLabel("Flash weekly")
	micros := int64(100000)
	groupOrdinal := uint16(0)

	env := app.QuotaOwnerEnvelope{
		ProviderID:           pID,
		AccountID:            aID,
		CredentialGeneration: gen,
		CapturedAt:           ts,
		Freshness:            models.FreshnessFresh,
		Buckets: []app.QuotaBucketRow{
			{
				BucketID: fID, Window: &window, GroupLabel: &groupLabel,
				GroupOrdinal: &groupOrdinal, BucketLabel: &bucketLabel,
				RemainingMicros: &micros,
			},
		},
	}

	req := app.QuotaCommitRequest{
		ExpectedRevision: 0,
		Envelope:         env,
		OwnerPreconditions: []app.QuotaOwnerPrecondition{
			{
				ProviderID:         pID,
				AccountID:          aID,
				ExpectedPresence:   false,
				ExpectedGeneration: nil,
			},
		},
	}

	// 1. Initial Commit (Revision 0 -> CSPRNG in [2^51, 2^52))
	res, err := repo.Commit(ctx, req)
	if err != nil {
		t.Fatalf("unexpected error on initial commit: %v", err)
	}
	if !res.Changed {
		t.Error("expected Changed = true on initial commit")
	}
	initialRev := res.QuotaSnapshot.Revision
	if initialRev < app.CacheRebuildRevisionMin || initialRev >= app.CacheRebuildRevisionMin<<1 {
		t.Errorf("expected initial revision in [2^51, 2^52), got %d", initialRev)
	}

	// 2. Idempotent Commit (same data, initialRev)
	req2 := app.QuotaCommitRequest{
		ExpectedRevision: initialRev,
		Envelope:         env,
		OwnerPreconditions: []app.QuotaOwnerPrecondition{
			{
				ProviderID:         pID,
				AccountID:          aID,
				ExpectedPresence:   true,
				ExpectedGeneration: &gen,
			},
		},
	}

	res2, err := repo.Commit(ctx, req2)
	if err != nil {
		t.Fatalf("unexpected error on idempotent commit: %v", err)
	}
	if res2.Changed {
		t.Error("expected Changed = false on idempotent commit")
	}
	if res2.QuotaSnapshot.Revision != initialRev {
		t.Errorf("expected revision to remain %d, got %d", initialRev, res2.QuotaSnapshot.Revision)
	}

	moved := env
	moved.Buckets = append([]app.QuotaBucketRow(nil), env.Buckets...)
	movedOrdinal := uint16(1)
	moved.Buckets[0].GroupOrdinal = &movedOrdinal
	res3, err := repo.Commit(ctx, app.QuotaCommitRequest{
		ExpectedRevision: initialRev,
		Envelope:         moved,
		OwnerPreconditions: []app.QuotaOwnerPrecondition{{
			ProviderID: pID, AccountID: aID, ExpectedPresence: true,
			ExpectedGeneration: &gen,
		}},
	})
	if err != nil || !res3.Changed || res3.QuotaSnapshot.Revision != initialRev+1 ||
		res3.QuotaSnapshot.Owners[0].Buckets[0].GroupOrdinal == nil ||
		*res3.QuotaSnapshot.Owners[0].Buckets[0].GroupOrdinal != 1 {
		t.Fatalf("ordinal-only commit = %#v, %v", res3, err)
	}
}

func TestRepository_AuthoritativeOwnerBucketSetChangesReplaceLKG(t *testing.T) {
	t.Parallel()
	repo, _, checker := setupTestRepository(t)
	ctx := deadlineContext(t)
	capturedAt, _ := accounts.ParseTimestamp("2026-07-25T20:00:00Z")
	remaining := int64(500_000)
	bucket := func(id, label string, ordinal uint16) app.QuotaBucketRow {
		t.Helper()
		bucketID, err := models.ParseQuotaBucketID(id)
		if err != nil {
			t.Fatal(err)
		}
		row := app.QuotaBucketRow{
			BucketID: bucketID, GroupOrdinal: &ordinal, RemainingMicros: &remaining,
		}
		if label != "" {
			groupLabel, err := models.ParseQuotaLabel(label)
			if err != nil {
				t.Fatal(err)
			}
			row.GroupLabel = &groupLabel
		}
		return row
	}
	envelope := func(buckets []app.QuotaBucketRow) app.QuotaOwnerEnvelope {
		return app.QuotaOwnerEnvelope{
			ProviderID:           checker.acc.ProviderID,
			AccountID:            checker.acc.AccountID,
			CredentialGeneration: checker.acc.CredentialGeneration,
			CapturedAt:           capturedAt,
			Freshness:            models.FreshnessFresh,
			Buckets:              buckets,
		}
	}
	commit := func(expectedRevision uint64, buckets []app.QuotaBucketRow) app.QuotaSnapshot {
		t.Helper()
		env := envelope(buckets)
		precondition := app.QuotaOwnerPrecondition{
			ProviderID: env.ProviderID, AccountID: env.AccountID,
			ExpectedPresence: expectedRevision > 0,
		}
		if expectedRevision > 0 {
			generation := env.CredentialGeneration
			precondition.ExpectedGeneration = &generation
		}
		result, err := repo.Commit(ctx, app.QuotaCommitRequest{
			ExpectedRevision: expectedRevision,
			Envelope:         env,
			OwnerPreconditions: []app.QuotaOwnerPrecondition{
				precondition,
			},
		})
		if err != nil || !result.Changed {
			t.Fatalf("commit revision %d = %#v, %v", expectedRevision, result, err)
		}
		if expectedRevision == 0 {
			if result.QuotaSnapshot.Revision < app.CacheRebuildRevisionMin || result.QuotaSnapshot.Revision >= app.CacheRebuildRevisionMin<<1 {
				t.Fatalf("initial commit revision = %d, want in [2^51, 2^52)", result.QuotaSnapshot.Revision)
			}
		} else if result.QuotaSnapshot.Revision != expectedRevision+1 {
			t.Fatalf("commit revision %d = %#v, want %d", expectedRevision, result, expectedRevision+1)
		}
		loaded, err := repo.Load(ctx)
		if err != nil || loaded.Revision != result.QuotaSnapshot.Revision || len(loaded.Owners) != 1 {
			t.Fatalf("load revision %d = %#v, %v", result.QuotaSnapshot.Revision, loaded, err)
		}
		return loaded
	}
	assertBuckets := func(snapshot app.QuotaSnapshot, ids []string, ordinals []uint16) {
		t.Helper()
		buckets := snapshot.Owners[0].Buckets
		if len(buckets) != len(ids) || len(ids) != len(ordinals) {
			t.Fatalf("bucket count = %d, want %d", len(buckets), len(ids))
		}
		for index := range ids {
			if buckets[index].BucketID.String() != ids[index] ||
				buckets[index].GroupOrdinal == nil || *buckets[index].GroupOrdinal != ordinals[index] {
				t.Fatalf("bucket[%d] = %#v, want id=%q ordinal=%d", index, buckets[index], ids[index], ordinals[index])
			}
		}
	}

	initial := commit(0, []app.QuotaBucketRow{
		bucket("alpha-weekly", "Alpha", 0),
	})
	assertBuckets(initial, []string{"alpha-weekly"}, []uint16{0})

	expanded := commit(initial.Revision, []app.QuotaBucketRow{
		bucket("beta-weekly", "Beta", 1),
		bucket("alpha-weekly", "Alpha", 0),
		bucket("unlabeled-daily", "", 2),
		bucket("alpha-5h", "Alpha", 0),
	})
	assertBuckets(
		expanded,
		[]string{"alpha-5h", "alpha-weekly", "beta-weekly", "unlabeled-daily"},
		[]uint16{0, 0, 1, 2},
	)

	reorderedAndNarrowed := commit(expanded.Revision, []app.QuotaBucketRow{
		bucket("beta-weekly", "Beta", 0),
		bucket("alpha-5h", "Alpha", 1),
	})
	assertBuckets(
		reorderedAndNarrowed,
		[]string{"alpha-5h", "beta-weekly"},
		[]uint16{1, 0},
	)

	singleGroup := commit(reorderedAndNarrowed.Revision, []app.QuotaBucketRow{
		bucket("alpha-5h", "Alpha", 0),
	})
	assertBuckets(singleGroup, []string{"alpha-5h"}, []uint16{0})

	empty := commit(singleGroup.Revision, []app.QuotaBucketRow{})
	if len(empty.Owners[0].Buckets) != 0 {
		t.Fatalf("authoritative empty retained LKG buckets: %#v", empty.Owners[0].Buckets)
	}
}

func TestRepository_Commit_StaleRevisionAndPreconditionFailures(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name          string
		wantErr       error
		changeState   func(*app.StateAccountPrecondition)
		stateGen      uint64
		stale         bool
		idempotent    bool
		staleRevision bool
		noEntry       bool
		noChecker     bool
		atMaxRevision bool
	}{
		{name: "stale revision", staleRevision: true, wantErr: quota.ErrStaleRevision},
		{name: "nil scoped entry", noEntry: true, wantErr: quota.ErrQuotaUnavailable},
		{name: "nil state checker", noChecker: true, wantErr: quota.ErrPreconditionFailed},
		{name: "inactive account", wantErr: quota.ErrPreconditionFailed, changeState: func(state *app.StateAccountPrecondition) {
			state.ManualInactive = true
		}},
		{name: "reauth required", wantErr: quota.ErrPreconditionFailed, changeState: func(state *app.StateAccountPrecondition) {
			state.AuthenticationState = accounts.AuthenticationReauthRequired
		}},
		{name: "unrecognized setup pending", wantErr: quota.ErrPreconditionFailed, changeState: func(state *app.StateAccountPrecondition) {
			state.SetupState = accounts.SetupState("setup_pending")
		}},
		{name: "setup incomplete", wantErr: quota.ErrPreconditionFailed, changeState: func(state *app.StateAccountPrecondition) {
			state.SetupState = accounts.SetupIncomplete
		}},
		{name: "stale envelope older than state", stale: true, stateGen: 3},
		{name: "stale envelope matches state generation", stale: true, stateGen: 2},
		{name: "stale envelope newer than state", stale: true, stateGen: 1, wantErr: quota.ErrPreconditionFailed},
		{name: "revision overflow on mutating commit", atMaxRevision: true, wantErr: quota.ErrQuotaUnavailable},
		{name: "max revision idempotent commit returns unchanged", atMaxRevision: true, idempotent: true},
		{name: "max revision idempotent commit still rejects inactive account", atMaxRevision: true, idempotent: true, wantErr: quota.ErrPreconditionFailed, changeState: func(state *app.StateAccountPrecondition) {
			state.ManualInactive = true
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			repo, root, checker := setupTestRepository(t)
			ctx := deadlineContext(t)
			gen, _ := accounts.NewGeneration(2)
			checker.acc.CredentialGeneration = gen
			preimage := quotaTestEnvelope(t, checker, "daily")
			revision := uint64(41)
			if test.atMaxRevision {
				revision = math.MaxUint64
			}
			before, err := quota.CanonicalEncodeQuota(app.QuotaSnapshot{Revision: revision, Owners: []app.QuotaOwnerEnvelope{preimage}})
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(root, "quota.json")
			if err := os.WriteFile(path, before, 0o600); err != nil {
				t.Fatal(err)
			}

			next := quotaTestEnvelope(t, checker, "weekly")
			if test.idempotent {
				next = preimage
			}
			if test.stale {
				next = preimage
				next.Freshness = models.FreshnessStale
				checker.acc.CredentialGeneration, _ = accounts.NewGeneration(test.stateGen)
			}
			if test.changeState != nil {
				test.changeState(&checker.acc)
			}
			if test.noEntry {
				repo = quota.NewRepository(nil, checker)
			}
			if test.noChecker {
				repo = quota.NewRepository(quotaTestScopedEntry(t, root), nil)
			}
			req := app.QuotaCommitRequest{
				ExpectedRevision: revision,
				Envelope:         next,
				OwnerPreconditions: []app.QuotaOwnerPrecondition{{
					ProviderID: preimage.ProviderID, AccountID: preimage.AccountID,
					ExpectedPresence: true, ExpectedGeneration: &gen,
				}},
			}
			if test.staleRevision {
				req.ExpectedRevision--
			}
			result, err := repo.Commit(ctx, req)
			if !errors.Is(err, test.wantErr) {
				t.Fatalf("Commit error = %v, want %v", err, test.wantErr)
			}
			if test.wantErr != nil {
				after, err := os.ReadFile(path)
				if result.Changed || err != nil || !bytes.Equal(before, after) {
					t.Fatalf("rejected commit changed quota: changed = %t, read error = %v", result.Changed, err)
				}
				return
			}
			if test.idempotent {
				after, err := os.ReadFile(path)
				if result.Changed || result.QuotaSnapshot.Revision != revision || err != nil || !bytes.Equal(before, after) {
					t.Fatalf("idempotent commit = (changed=%v rev=%d readErr=%v), want changed=false rev=%d",
						result.Changed, result.QuotaSnapshot.Revision, err, revision)
				}
				return
			}
			if !result.Changed || result.QuotaSnapshot.Revision != revision+1 {
				t.Fatalf("stale commit: changed = %t, revision = %d, want true and %d", result.Changed, result.QuotaSnapshot.Revision, revision+1)
			}
			persisted, err := repo.Load(ctx)
			if err != nil || persisted.Revision != revision+1 || len(persisted.Owners) != 1 ||
				persisted.Owners[0].Freshness != models.FreshnessStale || persisted.Owners[0].CredentialGeneration != gen {
				t.Fatalf("stale commit did not persist the expected revision, freshness and generation: %v", err)
			}
		})
	}
}

func TestRepository_UnsafeQuotaTargets_FailClosed(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		setup func(t *testing.T, root, target string)
	}{
		{
			name: "unreadable 0200",
			setup: func(t *testing.T, _, target string) {
				if err := os.WriteFile(target, []byte("corrupt"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(target, 0o200); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(target, 0o600) })
			},
		},
		{
			name: "unsafe mode 0644",
			setup: func(t *testing.T, _, target string) {
				if err := os.WriteFile(target, []byte("corrupt"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(target, 0o644); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "symlink target",
			setup: func(t *testing.T, root, target string) {
				other := filepath.Join(root, "other.json")
				if err := os.WriteFile(other, []byte("corrupt"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(other, target); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "directory target",
			setup: func(t *testing.T, _, target string) {
				if err := os.Mkdir(target, 0o700); err != nil {
					t.Fatal(err)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			repo, root, checker := setupTestRepository(t)
			ctx := deadlineContext(t)
			targetPath := filepath.Join(root, "quota.json")
			tc.setup(t, root, targetPath)

			before, err := os.Lstat(targetPath)
			if err != nil {
				t.Fatal(err)
			}

			if _, err := repo.Load(ctx); !errors.Is(err, quota.ErrQuotaUnavailable) {
				t.Fatalf("Load on %s = %v, want ErrQuotaUnavailable", tc.name, err)
			}
			envelope := quotaTestEnvelope(t, checker, "gemini-flash")
			if _, err := repo.Commit(ctx, app.QuotaCommitRequest{
				ExpectedRevision: 0,
				Envelope:         envelope,
				OwnerPreconditions: []app.QuotaOwnerPrecondition{{
					ProviderID: envelope.ProviderID, AccountID: envelope.AccountID,
					ExpectedPresence: false,
				}},
			}); !errors.Is(err, quota.ErrQuotaUnavailable) {
				t.Fatalf("Commit on %s = %v, want ErrQuotaUnavailable", tc.name, err)
			}

			after, err := os.Lstat(targetPath)
			if err != nil {
				t.Fatal(err)
			}
			if before.Mode() != after.Mode() || !os.SameFile(before, after) {
				t.Fatalf("unsafe quota target %s was mutated", tc.name)
			}
		})
	}
}

func TestRepository_ConcurrencyRace(t *testing.T) {
	t.Parallel()
	repo, _, checker := setupTestRepository(t)
	ctx := deadlineContext(t)

	pID := checker.acc.ProviderID
	aID := checker.acc.AccountID
	gen := checker.acc.CredentialGeneration
	ts, _ := accounts.ParseTimestamp("2026-07-25T20:00:00Z")
	fID, _ := models.ParseQuotaBucketID("gemini-flash")

	const goroutines = 10
	var wg sync.WaitGroup
	wg.Add(goroutines)

	successCount := 0
	staleCount := 0
	var mu sync.Mutex

	for i := 0; i < goroutines; i++ {
		go func(idx int) {
			defer wg.Done()
			micros := int64(idx * 1000)
			env := app.QuotaOwnerEnvelope{
				ProviderID:           pID,
				AccountID:            aID,
				CredentialGeneration: gen,
				CapturedAt:           ts,
				Freshness:            models.FreshnessFresh,
				Buckets: []app.QuotaBucketRow{
					{BucketID: fID, RemainingMicros: &micros},
				},
			}

			// All goroutines try to commit expecting revision 0
			req := app.QuotaCommitRequest{
				ExpectedRevision: 0,
				Envelope:         env,
				OwnerPreconditions: []app.QuotaOwnerPrecondition{
					{
						ProviderID:         pID,
						AccountID:          aID,
						ExpectedPresence:   false,
						ExpectedGeneration: nil,
					},
				},
			}

			_, err := repo.Commit(ctx, req)
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				successCount++
			} else if err.Error() == "stale_revision" {
				staleCount++
			}
		}(i)
	}

	wg.Wait()

	// Exactly 1 goroutine must succeed from revision 0 to a CSPRNG revision, rest must fail with stale_revision
	if successCount != 1 {
		t.Errorf("expected exactly 1 successful commit from revision 0, got %d", successCount)
	}
	if staleCount != goroutines-1 {
		t.Errorf("expected %d stale_revision failures, got %d", goroutines-1, staleCount)
	}
}

func TestRepository_Commit_FailureStaleTransition(t *testing.T) {
	t.Parallel()
	ctx := deadlineContext(t)

	t.Run("missing target rejects stale without creating file", func(t *testing.T) {
		t.Parallel()
		repo, root, checker := setupTestRepository(t)
		staleEnv := quotaTestEnvelope(t, checker, "daily")
		staleEnv.Freshness = models.FreshnessStale

		if _, err := repo.Commit(ctx, app.QuotaCommitRequest{
			ExpectedRevision: 0,
			Envelope:         staleEnv,
			OwnerPreconditions: []app.QuotaOwnerPrecondition{{
				ProviderID:       staleEnv.ProviderID,
				AccountID:        staleEnv.AccountID,
				ExpectedPresence: false,
			}},
		}); !errors.Is(err, quota.ErrPreconditionFailed) {
			t.Fatalf("missing target stale Commit = %v, want ErrPreconditionFailed", err)
		}
		if _, err := os.Stat(filepath.Join(root, "quota.json")); !os.IsNotExist(err) {
			t.Fatalf("missing target stale Commit created quota.json: err=%v", err)
		}
	})

	t.Run("valid fresh-to-stale unsorted buckets and idempotent stale-to-stale no-write", func(t *testing.T) {
		t.Parallel()
		repo, root, checker := setupTestRepository(t)
		quotaPath := filepath.Join(root, "quota.json")
		gen := checker.acc.CredentialGeneration

		bucketA, _ := models.ParseQuotaBucketID("alpha-daily")
		bucketB, _ := models.ParseQuotaBucketID("beta-weekly")
		remA := int64(400_000)
		remB := int64(800_000)
		ordA := uint16(0)
		ordB := uint16(1)
		capturedAt, _ := accounts.ParseTimestamp("2026-07-25T20:00:00Z")

		freshEnv := app.QuotaOwnerEnvelope{
			ProviderID:           checker.acc.ProviderID,
			AccountID:            checker.acc.AccountID,
			CredentialGeneration: gen,
			CapturedAt:           capturedAt,
			Freshness:            models.FreshnessFresh,
			Buckets: []app.QuotaBucketRow{
				{BucketID: bucketA, GroupOrdinal: &ordA, RemainingMicros: &remA},
				{BucketID: bucketB, GroupOrdinal: &ordB, RemainingMicros: &remB},
			},
		}
		seedRes, err := repo.Commit(ctx, app.QuotaCommitRequest{
			ExpectedRevision: 0,
			Envelope:         freshEnv,
			OwnerPreconditions: []app.QuotaOwnerPrecondition{{
				ProviderID: freshEnv.ProviderID, AccountID: freshEnv.AccountID,
				ExpectedPresence: false,
			}},
		})
		if err != nil || !seedRes.Changed {
			t.Fatalf("seed Commit failed: %v", err)
		}
		initialRev := seedRes.QuotaSnapshot.Revision

		// Supply buckets in reverse (unsorted) order to prove canonicalQuotaEnvelope comparison.
		staleUnsorted := freshEnv
		staleUnsorted.Freshness = models.FreshnessStale
		staleUnsorted.Buckets = []app.QuotaBucketRow{
			{BucketID: bucketB, GroupOrdinal: &ordB, RemainingMicros: &remB},
			{BucketID: bucketA, GroupOrdinal: &ordA, RemainingMicros: &remA},
		}
		staleRes, err := repo.Commit(ctx, app.QuotaCommitRequest{
			ExpectedRevision: initialRev,
			Envelope:         staleUnsorted,
			OwnerPreconditions: []app.QuotaOwnerPrecondition{{
				ProviderID: freshEnv.ProviderID, AccountID: freshEnv.AccountID,
				ExpectedPresence: true, ExpectedGeneration: &gen,
			}},
		})
		if err != nil || !staleRes.Changed || staleRes.QuotaSnapshot.Revision != initialRev+1 {
			t.Fatalf("valid fresh->stale Commit = (changed=%v rev=%d err=%v), want changed=true rev=%d",
				staleRes.Changed, staleRes.QuotaSnapshot.Revision, err, initialRev+1)
		}
		staleRev := staleRes.QuotaSnapshot.Revision
		if staleRes.QuotaSnapshot.Owners[0].Freshness != models.FreshnessStale ||
			len(staleRes.QuotaSnapshot.Owners[0].Buckets) != 2 ||
			staleRes.QuotaSnapshot.Owners[0].Buckets[0].BucketID != bucketA {
			t.Fatalf("unexpected canonical stale snapshot: %#v", staleRes.QuotaSnapshot.Owners[0])
		}

		beforeInfo, err := os.Stat(quotaPath)
		if err != nil {
			t.Fatal(err)
		}
		beforeBytes, err := os.ReadFile(quotaPath)
		if err != nil {
			t.Fatal(err)
		}

		// Idempotent stale->stale returns Changed=false without rewriting the file or advancing revision.
		idemRes, err := repo.Commit(ctx, app.QuotaCommitRequest{
			ExpectedRevision: staleRev,
			Envelope:         staleUnsorted,
			OwnerPreconditions: []app.QuotaOwnerPrecondition{{
				ProviderID: freshEnv.ProviderID, AccountID: freshEnv.AccountID,
				ExpectedPresence: true, ExpectedGeneration: &gen,
			}},
		})
		if err != nil || idemRes.Changed || idemRes.QuotaSnapshot.Revision != staleRev {
			t.Fatalf("idempotent stale->stale Commit = (changed=%v rev=%d err=%v), want changed=false rev=%d",
				idemRes.Changed, idemRes.QuotaSnapshot.Revision, err, staleRev)
		}
		afterInfo, err := os.Stat(quotaPath)
		if err != nil {
			t.Fatal(err)
		}
		afterBytes, err := os.ReadFile(quotaPath)
		if err != nil {
			t.Fatal(err)
		}
		if !os.SameFile(beforeInfo, afterInfo) || !bytes.Equal(beforeBytes, afterBytes) {
			t.Fatal("idempotent stale->stale rewrote quota.json on disk")
		}
	})

	t.Run("absent owner, mutated metadata or buckets, and error precedence", func(t *testing.T) {
		t.Parallel()
		repo, root, checker := setupTestRepository(t)
		quotaPath := filepath.Join(root, "quota.json")
		gen1 := checker.acc.CredentialGeneration

		freshEnv := quotaTestEnvelope(t, checker, "daily")
		seedRes, err := repo.Commit(ctx, app.QuotaCommitRequest{
			ExpectedRevision: 0,
			Envelope:         freshEnv,
			OwnerPreconditions: []app.QuotaOwnerPrecondition{{
				ProviderID: freshEnv.ProviderID, AccountID: freshEnv.AccountID,
				ExpectedPresence: false,
			}},
		})
		if err != nil || !seedRes.Changed {
			t.Fatalf("seed Commit failed: %v", err)
		}
		rev := seedRes.QuotaSnapshot.Revision

		beforeInfo, err := os.Stat(quotaPath)
		if err != nil {
			t.Fatal(err)
		}
		beforeBytes, err := os.ReadFile(quotaPath)
		if err != nil {
			t.Fatal(err)
		}

		// Absent owner in an existing document must fail with ErrPreconditionFailed.
		otherAccountID, _ := accounts.ParseAccountID("acct_other")
		origAcc := checker.acc
		checker.acc.AccountID = otherAccountID
		absentOwnerStale := quotaTestEnvelope(t, checker, "daily")
		absentOwnerStale.Freshness = models.FreshnessStale
		if _, err := repo.Commit(ctx, app.QuotaCommitRequest{
			ExpectedRevision: rev,
			Envelope:         absentOwnerStale,
			OwnerPreconditions: []app.QuotaOwnerPrecondition{{
				ProviderID:       absentOwnerStale.ProviderID,
				AccountID:        absentOwnerStale.AccountID,
				ExpectedPresence: false,
			}},
		}); !errors.Is(err, quota.ErrPreconditionFailed) {
			t.Fatalf("absent owner stale Commit = %v, want ErrPreconditionFailed", err)
		}
		checker.acc = origAcc

		// Mutating any metadata or bucket field on FreshnessStale must fail with ErrPreconditionFailed.
		laterCapturedAt, _ := accounts.ParseTimestamp("2026-07-25T21:00:00Z")
		extraBucketID, _ := models.ParseQuotaBucketID("weekly")
		changedRemaining := int64(123_456)
		extraRemaining := int64(777_000)
		gen2, _ := accounts.NewGeneration(2)
		ord1 := uint16(1)

		mutations := []struct {
			name   string
			mutate func(*app.QuotaOwnerEnvelope)
			prep   func()
		}{
			{
				name: "captured_at_changed",
				mutate: func(env *app.QuotaOwnerEnvelope) {
					env.CapturedAt = laterCapturedAt
				},
			},
			{
				name: "credential_generation_changed",
				prep: func() { checker.acc.CredentialGeneration = gen2 },
				mutate: func(env *app.QuotaOwnerEnvelope) {
					env.CredentialGeneration = gen2
				},
			},
			{
				name: "bucket_remaining_changed",
				mutate: func(env *app.QuotaOwnerEnvelope) {
					env.Buckets[0].RemainingMicros = &changedRemaining
				},
			},
			{
				name: "bucket_ordinal_changed",
				mutate: func(env *app.QuotaOwnerEnvelope) {
					env.Buckets[0].GroupOrdinal = &ord1
				},
			},
			{
				name: "bucket_added",
				mutate: func(env *app.QuotaOwnerEnvelope) {
					env.Buckets = append(env.Buckets, app.QuotaBucketRow{
						BucketID:        extraBucketID,
						RemainingMicros: &extraRemaining,
					})
				},
			},
			{
				name: "bucket_removed",
				mutate: func(env *app.QuotaOwnerEnvelope) {
					env.Buckets = []app.QuotaBucketRow{}
				},
			},
		}

		for _, tc := range mutations {
			checker.acc = origAcc
			if tc.prep != nil {
				tc.prep()
			}
			candidate := quotaTestEnvelope(t, checker, "daily")
			candidate.CredentialGeneration = gen1
			candidate.Freshness = models.FreshnessStale
			tc.mutate(&candidate)

			if _, err := repo.Commit(ctx, app.QuotaCommitRequest{
				ExpectedRevision: rev,
				Envelope:         candidate,
				OwnerPreconditions: []app.QuotaOwnerPrecondition{{
					ProviderID: candidate.ProviderID, AccountID: candidate.AccountID,
					ExpectedPresence: true, ExpectedGeneration: &gen1,
				}},
			}); !errors.Is(err, quota.ErrPreconditionFailed) {
				t.Fatalf("mutated stale Commit (%s) = %v, want ErrPreconditionFailed", tc.name, err)
			}
		}
		checker.acc = origAcc

		// Precedence: stale ExpectedRevision precedes isExactFailureStaleTransition.
		mutatedStale := quotaTestEnvelope(t, checker, "daily")
		mutatedStale.Freshness = models.FreshnessStale
		mutatedStale.Buckets[0].RemainingMicros = &changedRemaining
		if _, err := repo.Commit(ctx, app.QuotaCommitRequest{
			ExpectedRevision: rev + 99,
			Envelope:         mutatedStale,
			OwnerPreconditions: []app.QuotaOwnerPrecondition{{
				ProviderID: mutatedStale.ProviderID, AccountID: mutatedStale.AccountID,
				ExpectedPresence: true, ExpectedGeneration: &gen1,
			}},
		}); !errors.Is(err, quota.ErrStaleRevision) {
			t.Fatalf("stale-rev mutated stale Commit = %v, want ErrStaleRevision", err)
		}

		afterInfo, err := os.Stat(quotaPath)
		if err != nil {
			t.Fatal(err)
		}
		afterBytes, err := os.ReadFile(quotaPath)
		if err != nil {
			t.Fatal(err)
		}
		if !os.SameFile(beforeInfo, afterInfo) || !bytes.Equal(beforeBytes, afterBytes) {
			t.Fatal("rejected stale commits mutated quota.json on disk")
		}
	})
}
