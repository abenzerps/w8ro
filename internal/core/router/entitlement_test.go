package router

import (
	"sync"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/core/accounts"
)

func excludeCandidate(t *testing.T, f modelFixture, index int) {
	t.Helper()
	candidate := f.candidates[index]
	more, fact, until := f.router.ApplyFailureWithEffective(candidate, ExecutionFailureModelNotEntitled, nil, false, []accounts.AccountID{candidate.Account().ID})
	if !more || fact != ExecutionFailureModelNotEntitled || until != nil {
		t.Fatal("entitlement rejection became a quota lock")
	}
}

func TestModelEntitlementExclusionIsIsolatedAndOnlyCatalogCommitClearsIt(t *testing.T) {
	f := newModelFixture(t)
	a, b := f.accounts[0].ID, f.accounts[1].ID
	first, next := [32]byte{1}, [32]byte{2}
	f.router.ObserveCatalogOwner(a, 1, first)
	excludeCandidate(t, f, 0)
	assertResolvedOrder(t, f.router, f.offering, f.accessor, f.accounts, "acct-b")
	if f.router.CandidateEntitled(f.candidates[0]) {
		t.Fatal("precomputed candidate remained entitled")
	}
	if err := f.router.ApplySuccess(f.candidates[0]); err != nil {
		t.Fatal(err)
	}
	f.router.ObserveCatalogOwner(a, 2, first) // An unrelated or identical external commit proves nothing.
	f.router.ApplyCatalogCommit(b, 3, next)
	if f.router.CandidateEntitled(f.candidates[0]) {
		t.Fatal("success or another owner cleared exclusion")
	}
	if len(f.router.locks) != 0 {
		t.Fatal("exclusion wrote quota locks")
	}
	f.router.ObserveCatalogOwner(a, 3, next)
	if !f.router.CandidateEntitled(f.candidates[0]) {
		t.Fatal("fresh external owner change did not clear exclusion")
	}
	excludeCandidate(t, f, 0)
	f.router.ObserveCatalogOwner(a, 2, first)
	if f.router.CandidateEntitled(f.candidates[0]) {
		t.Fatal("delayed old snapshot cleared newer rejection")
	}
	f.router.ApplyCatalogCommit(a, 3, next) // A directly observed identical successful commit is authoritative.
	if !f.router.CandidateEntitled(f.candidates[0]) {
		t.Fatal("authoritative commit did not reopen")
	}
	excludeCandidate(t, f, 0)
	f.router.ObserveCatalogOwner(a, 5, next) // An unrelated document write overtakes the callback.
	f.router.ApplyCatalogCommit(a, 4, next)
	if !f.router.CandidateEntitled(f.candidates[0]) {
		t.Fatal("unrelated revision hid a successful owner commit")
	}
	excludeCandidate(t, f, 0)
	f.router.ApplyCatalogCommit(a, 4, first)
	if f.router.CandidateEntitled(f.candidates[0]) {
		t.Fatal("older owner content cleared newer exclusion")
	}
	excludeCandidate(t, f, 0)
	excludeCandidate(t, f, 1)
	f.resolution(t, f.accounts, ResolutionModelNotEntitled)
	f.router.Reset()
	assertResolvedOrder(t, f.router, f.offering, f.accessor, f.accounts, "acct-a", "acct-b")
}

func TestExcludedModelNeverGetsQuotaProbeAndOtherModelsStayEligible(t *testing.T) {
	f := newModelFixture(t)
	f.limit(t, 0, nil)
	excludeCandidate(t, f, 0)
	if f.router.CandidateEntitled(f.candidates[0]) {
		t.Fatal("quota state overrode entitlement")
	}
	f.limit(t, 1, nil)
	f.resolution(t, f.accounts, ResolutionUnknownReset)
	f.router.ApplyCatalogCommit(f.accounts[0].ID, 1, [32]byte{1})
	if len(f.router.locks) != 2 {
		t.Fatal("catalog commit cleared quota locks")
	}
	other := f.candidates[0]
	other.variant = f.candidates[1].variant
	// Use the same account with a distinct upstream identity.
	other.variant = testVariant(t, mustHostModelID(t, "other-model"), mustOfferingKey(t, f.accounts[0].ProviderID, "other-model").ProviderModelID(), mustFamilyID(t, "family-a"))
	excludeCandidate(t, f, 0)
	if !f.router.CandidateEntitled(other) {
		t.Fatal("exclusion escaped the upstream pair")
	}
}

func TestConcurrentModelEntitlementCommitAndResolve(t *testing.T) {
	f := newModelFixture(t)
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 32; j++ {
				f.router.ApplyFailure(f.candidates[0], ExecutionFailureModelNotEntitled, nil, false, []accounts.AccountID{f.accounts[0].ID})
				f.router.ApplyCatalogCommit(f.accounts[0].ID, 1, [32]byte{1})
				_, _ = f.router.ResolveAfterFailure(f.offering, f.accounts, f.accessor, true)
				_ = f.router.ApplySuccess(f.candidates[0])
			}
		}()
	}
	wg.Wait()
	excludeCandidate(t, f, 0)
	if f.router.CandidateEntitled(f.candidates[0]) {
		t.Fatal("post-commit rejection lost")
	}
	f.router.ApplyCatalogCommit(f.accounts[0].ID, 1, [32]byte{1})
	if !f.router.CandidateEntitled(f.candidates[0]) {
		t.Fatal("final commit lost")
	}
}

func TestModelEntitlementRebuildAndResetRecoveryPreservesStaleRejection(t *testing.T) {
	f := newModelFixture(t)
	a, b := f.accounts[0].ID, f.accounts[1].ID
	t0 := time.Date(2026, 11, 23, 9, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Minute)
	t2 := t1.Add(time.Minute)
	t3 := t2.Add(time.Minute)
	t4 := t3.Add(time.Minute)
	t5 := t4.Add(time.Minute)
	s0, s1, s2, s3, s4, s5 := [32]byte{10}, [32]byte{11}, [32]byte{12}, [32]byte{13}, [32]byte{14}, [32]byte{15}

	highRebuildRev := uint64(3_500_000_000_000_000)
	lowerRebuildRev := uint64(2_800_000_000_000_000)

	// 1. Consecutive corruption rebuild with lower revision (R2 < R1, T2 > T1) reopens exclusion.
	f.router.ObserveCatalogOwnerAt(a, highRebuildRev, s1, t1)
	f.router.ObserveCatalogOwnerAt(b, highRebuildRev, s1, t1)
	excludeCandidate(t, f, 0)
	excludeCandidate(t, f, 1)
	f.router.ApplyCatalogCommitAt(a, lowerRebuildRev, s2, t2)
	if !f.router.CandidateEntitled(f.candidates[0]) {
		t.Fatal("lower rebuild revision commit did not reopen target exclusion")
	}
	if f.router.CandidateEntitled(f.candidates[1]) {
		t.Fatal("target rebuild commit cleared another account's exclusion")
	}
	// Peer account B recovers on the lower revision epoch when its own newer snapshot commits.
	f.router.ApplyCatalogCommitAt(b, lowerRebuildRev+1, s2, t2)
	if !f.router.CandidateEntitled(f.candidates[1]) {
		t.Fatal("peer account did not reopen on lower rebuild revision epoch")
	}

	// 2. External lower-revision rebuild followed by local commit (R2+1 < R1) advances high-water revision.
	f.router.ObserveCatalogOwnerAt(a, highRebuildRev, s2, t2)
	excludeCandidate(t, f, 0)
	f.router.ApplyCatalogCommitAt(a, lowerRebuildRev+1, s3, t3)
	if !f.router.CandidateEntitled(f.candidates[0]) {
		t.Fatal("local commit after external lower-revision rebuild did not reopen exclusion")
	}
	excludeCandidate(t, f, 0)
	f.router.ObserveCatalogOwnerAt(a, lowerRebuildRev+2, s4, t4)
	if !f.router.CandidateEntitled(f.candidates[0]) {
		t.Fatal("high-water revision stayed stuck after lower-revision commit")
	}

	// 3. Delayed lower-revision commit (T1 < T2) and same-tick (T1 == T2, S1 != S2) commit must not clear rev-2 exclusion or regress revision.
	f.router.Reset()
	f.router.ObserveCatalogOwnerAt(a, 2, s2, t2)
	excludeCandidate(t, f, 0)
	f.router.ApplyCatalogCommitAt(a, 1, s1, t1)
	if f.router.CandidateEntitled(f.candidates[0]) {
		t.Fatal("delayed older-timestamp lower-revision commit cleared rev-2 exclusion")
	}
	f.router.ApplyCatalogCommitAt(a, 1, s1, t2)
	if f.router.CandidateEntitled(f.candidates[0]) {
		t.Fatal("same-tick mismatched-stamp lower-revision commit cleared rev-2 exclusion")
	}
	// Verify stored revision stayed at 2 (a delayed rev-2 stale load with s0/t1 must still be rejected).
	f.router.ObserveCatalogOwnerAt(a, 2, s0, t1)
	if f.router.CandidateEntitled(f.candidates[0]) {
		t.Fatal("delayed rev-2 load cleared exclusion after rejected lower-revision commits")
	}

	// 4. Equal-revision external rebuild (rev 1 -> rev 1): T2 > T1 reopens; T2 == T1 must not clear or overwrite stamp.
	f.router.Reset()
	f.router.ObserveCatalogOwnerAt(a, 1, s1, t1)
	excludeCandidate(t, f, 0)
	f.router.ObserveCatalogOwnerAt(a, 1, s2, t1)
	if f.router.CandidateEntitled(f.candidates[0]) {
		t.Fatal("equal-revision same-tick load cleared exclusion")
	}
	// If previous.stamp (s1) had been overwritten with s2 above, observing s2 at rev 2 would look unchanged and fail to reopen.
	f.router.ObserveCatalogOwnerAt(a, 2, s2, t1)
	if !f.router.CandidateEntitled(f.candidates[0]) {
		t.Fatal("equal-revision same-tick load overwrote previous stamp and hid later fresh revision")
	}
	f.router.Reset()
	f.router.ObserveCatalogOwnerAt(a, 1, s1, t1)
	excludeCandidate(t, f, 0)
	f.router.ObserveCatalogOwnerAt(a, 1, s2, t2)
	if !f.router.CandidateEntitled(f.candidates[0]) {
		t.Fatal("equal-revision external rebuild with newer timestamp did not reopen exclusion")
	}

	// 5. Clock rollback (T2 < T1) with higher revision (rev 2 > rev 1) still reopens exclusion.
	f.router.Reset()
	f.router.ObserveCatalogOwnerAt(a, 1, s4, t5)
	excludeCandidate(t, f, 0)
	f.router.ObserveCatalogOwnerAt(a, 2, s5, t0)
	if !f.router.CandidateEntitled(f.candidates[0]) {
		t.Fatal("higher-revision load with rolled-back clock did not reopen exclusion")
	}
}

func TestClassifyPrioritizesAccountAttentionOverEntitlementExclusion(t *testing.T) {
	t.Run("excluded_unusable_account_returns_account_action", func(t *testing.T) {
		f := newModelFixture(t)
		excludeCandidate(t, f, 0)
		excludeCandidate(t, f, 1)

		reauthAccounts := append([]accounts.Account(nil), f.accounts...)
		reauthAccounts[0].AuthenticationState = accounts.AuthenticationReauthRequired
		f.resolution(t, reauthAccounts, ResolutionAccountAction)

		setupIncomplete := f.accounts[0]
		setupIncomplete.SetupState = accounts.SetupIncomplete
		setupIncomplete.SetupReason = accounts.SetupReasonScopeUnavailable
		f.resolution(t, []accounts.Account{setupIncomplete}, ResolutionAccountAction)
	})

	t.Run("brief_lock_beats_excluded_and_unusable_account", func(t *testing.T) {
		f := newModelFixture(t)
		briefReset := f.clock.Now().Add(30 * time.Second)
		f.limit(t, 0, &briefReset)
		excludeCandidate(t, f, 1)

		available := append([]accounts.Account(nil), f.accounts...)
		available[1].AuthenticationState = accounts.AuthenticationReauthRequired
		resolution := f.resolution(t, available, ResolutionBriefLimit)
		if !resolution.EarliestEligibleUTC.Equal(briefReset.Add(knownResetGrace)) {
			t.Fatalf("earliest eligible = %v, want %v", resolution.EarliestEligibleUTC, briefReset.Add(knownResetGrace))
		}
	})

	t.Run("manual_inactive_excluded_does_not_trigger_attention", func(t *testing.T) {
		f := newModelFixture(t)
		excludeCandidate(t, f, 0)
		excludeCandidate(t, f, 1)

		inactive := f.accounts[0]
		inactive.ManualInactive = true
		inactive.AuthenticationState = accounts.AuthenticationReauthRequired

		f.resolution(t, []accounts.Account{inactive}, ResolutionNoAccount)
		f.resolution(t, []accounts.Account{inactive, f.accounts[1]}, ResolutionModelNotEntitled)
	})

	t.Run("usable_excluded_accounts_preserve_model_not_entitled", func(t *testing.T) {
		f := newModelFixture(t)
		excludeCandidate(t, f, 0)
		excludeCandidate(t, f, 1)
		f.resolution(t, f.accounts, ResolutionModelNotEntitled)
	})
}
