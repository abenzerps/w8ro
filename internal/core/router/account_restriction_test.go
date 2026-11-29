package router

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/core/models"
)

func mustGeneration(t *testing.T, value uint64) accounts.Generation {
	t.Helper()
	gen, err := accounts.NewGeneration(value)
	if err != nil {
		t.Fatal(err)
	}
	return gen
}

func restrictCandidate(t *testing.T, f modelFixture, candidate Candidate) {
	t.Helper()
	more, fact, until := f.router.ApplyFailureWithEffective(
		candidate,
		ExecutionFailureAccountRestricted,
		nil,
		false,
		[]accounts.AccountID{candidate.Account().ID},
	)
	if !more || fact != ExecutionFailureAccountRestricted || until != nil {
		t.Fatalf("account restriction outcome = (%t, %q, %v), want (true, %q, nil)", more, fact, until, ExecutionFailureAccountRestricted)
	}
}

func TestAccountRestrictionTTLValidationAndExpiration(t *testing.T) {
	f := newModelFixture(t)
	candidate := f.candidates[0]

	// Reject non-nil reset, started stream, invalid attempted, and zero clock.
	future := f.clock.Now().Add(time.Minute)
	if allow, reason, until := f.router.ApplyFailureWithEffective(candidate, ExecutionFailureAccountRestricted, &future, false, []accounts.AccountID{candidate.Account().ID}); allow || reason != ExecutionFailureInvalidRequest || until != nil {
		t.Fatalf("non-nil reset accepted: (%t, %q, %v)", allow, reason, until)
	}
	if allow, reason, until := f.router.ApplyFailureWithEffective(candidate, ExecutionFailureAccountRestricted, nil, true, []accounts.AccountID{candidate.Account().ID}); allow || reason != ExecutionFailureResponseStarted || until != nil {
		t.Fatalf("post-start restriction accepted: (%t, %q, %v)", allow, reason, until)
	}
	if allow, reason, until := f.router.ApplyFailureWithEffective(candidate, ExecutionFailureAccountRestricted, nil, false, []accounts.AccountID{f.accounts[1].ID}); allow || reason != ExecutionFailureInvalidRequest || until != nil {
		t.Fatalf("mismatched attempted accepted: (%t, %q, %v)", allow, reason, until)
	}
	zeroClockRouter := mustRouter(t, func() time.Time { return time.Time{} })
	if allow, reason, until := zeroClockRouter.ApplyFailureWithEffective(candidate, ExecutionFailureAccountRestricted, nil, false, []accounts.AccountID{candidate.Account().ID}); allow || reason != ExecutionFailureAmbiguousTransport || until != nil {
		t.Fatalf("zero-clock restriction did not fail closed: (%t, %q, %v)", allow, reason, until)
	}

	restrictCandidate(t, f, candidate)
	if len(f.router.locks) != 0 {
		t.Fatal("account restriction wrote quota locks")
	}
	if f.router.CandidateAccountEligible(candidate) {
		t.Fatal("restricted candidate reported eligible")
	}
	assertResolvedOrder(t, f.router, f.offering, f.accessor, f.accounts, "acct-b")

	// Still excluded just before 15 minutes; automatically cleared at exact 15 minutes.
	f.clock.Advance(accountExclusionTTL - time.Nanosecond)
	if f.router.CandidateAccountEligible(candidate) {
		t.Fatal("restriction expired before TTL boundary")
	}
	f.clock.Advance(time.Nanosecond)
	if !f.router.CandidateAccountEligible(candidate) {
		t.Fatal("restriction did not expire at exact TTL boundary")
	}
	assertResolvedOrder(t, f.router, f.offering, f.accessor, f.accounts, "acct-a", "acct-b")

	// Reset clears in-memory account exclusions.
	restrictCandidate(t, f, candidate)
	if f.router.CandidateAccountEligible(candidate) {
		t.Fatal("candidate should be restricted before Reset")
	}
	f.router.Reset()
	if !f.router.CandidateAccountEligible(candidate) {
		t.Fatal("Reset did not clear account restriction")
	}
}

func TestAccountRestrictionGenerationMonotonicStaleGuardAndNonExtendingTTL(t *testing.T) {
	f := newModelFixture(t)
	base := f.candidates[0]
	gen1 := base.Account().CredentialGeneration
	gen2 := mustGeneration(t, gen1.Uint64()+1)
	gen3 := mustGeneration(t, gen1.Uint64()+2)

	// Candidate.WithCredentialGeneration is monotonic and ignores invalid/equal/smaller generations.
	if updated := base.WithCredentialGeneration(0); updated.Account().CredentialGeneration != gen1 {
		t.Fatalf("zero generation mutated candidate: %v", updated.Account().CredentialGeneration)
	}
	if updated := base.WithCredentialGeneration(gen1); updated.Account().CredentialGeneration != gen1 {
		t.Fatalf("equal generation mutated candidate: %v", updated.Account().CredentialGeneration)
	}
	candGen2 := base.WithCredentialGeneration(gen2)
	if candGen2.Account().CredentialGeneration != gen2 || base.Account().CredentialGeneration != gen1 {
		t.Fatalf("WithCredentialGeneration did not return updated value copy: copy=%v base=%v", candGen2.Account().CredentialGeneration, base.Account().CredentialGeneration)
	}
	if unchanged := candGen2.WithCredentialGeneration(gen1); unchanged.Account().CredentialGeneration != gen2 {
		t.Fatalf("older generation downgraded candidate: %v", unchanged.Account().CredentialGeneration)
	}

	// Same generation while active must not extend TTL.
	restrictCandidate(t, f, base)
	f.clock.Advance(10 * time.Minute)
	restrictCandidate(t, f, base)
	f.clock.Advance(5 * time.Minute)
	if !f.router.CandidateAccountEligible(base) {
		t.Fatal("concurrent restriction for same generation extended active TTL")
	}

	// Once expired, same generation can start a fresh 15m window.
	restrictCandidate(t, f, base)
	if f.router.CandidateAccountEligible(base) {
		t.Fatal("expired restriction did not record a fresh window")
	}

	// Higher generation (reauth) automatically clears older exclusion.
	if !f.router.CandidateAccountEligible(candGen2) {
		t.Fatal("newer credential generation did not clear older restriction")
	}

	// Restrict gen2, then verify stale gen1 cannot overwrite or re-exclude it (active or expired).
	restrictCandidate(t, f, candGen2)
	if f.router.CandidateAccountEligible(base) {
		t.Fatal("older snapshot generation should still be blocked while newer generation is restricted")
	}
	f.clock.Advance(5 * time.Minute)
	restrictCandidate(t, f, base) // stale gen1 while gen2 active -> no-op
	f.clock.Advance(10 * time.Minute)
	if !f.router.CandidateAccountEligible(candGen2) {
		t.Fatal("stale generation overwrote or extended active newer generation restriction")
	}

	// Even when existing gen2 entry is expired (before cleanup), stale gen1 must not re-exclude.
	restrictCandidate(t, f, candGen2)
	f.clock.Advance(accountExclusionTTL + time.Minute)
	restrictCandidate(t, f, base)
	if !f.router.CandidateAccountEligible(candGen2) {
		t.Fatal("stale generation re-excluded expired newer generation")
	}

	// Reauth to gen3 clears active gen2 restriction during ResolveCandidates.
	restrictCandidate(t, f, candGen2)
	reauthed := append([]accounts.Account(nil), f.accounts...)
	reauthed[0].CredentialGeneration = gen3
	assertResolvedOrder(t, f.router, f.offering, f.accessor, reauthed, "acct-a", "acct-b")
}

func TestAccountRestrictionLifecycleAndCandidateAccountEligibleBoundaries(t *testing.T) {
	f := newModelFixture(t)
	a := f.accounts[0]
	candA := f.candidates[0]

	// CandidateAccountEligible fails closed on nil/invalid/zero-clock inputs.
	var nilRouter *Router
	if nilRouter.CandidateAccountEligible(candA) {
		t.Fatal("nil router reported candidate eligible")
	}
	if f.router.CandidateAccountEligible(Candidate{}) {
		t.Fatal("invalid candidate reported eligible")
	}
	zeroClock := mustRouter(t, func() time.Time { return time.Time{} })
	if zeroClock.CandidateAccountEligible(candA) {
		t.Fatal("zero-clock router reported candidate eligible")
	}

	// ApplySuccess and catalog commit/observe methods must not clear account restriction.
	restrictCandidate(t, f, candA)
	excludeCandidate(t, f, 0)
	reset := f.clock.Now().Add(2 * time.Hour)
	f.limit(t, 0, &reset)
	if err := f.router.ApplySuccess(candA); err != nil {
		t.Fatal(err)
	}
	stamp1, stamp2 := [32]byte{1}, [32]byte{2}
	f.router.ObserveCatalogOwner(a.ID, 1, stamp1)
	f.router.ApplyCatalogCommit(a.ID, 2, stamp2)
	f.router.ObserveCatalogOwnerAt(a.ID, 3, [32]byte{3}, f.clock.Now())
	f.router.ApplyCatalogCommitAt(a.ID, 4, [32]byte{4}, f.clock.Now().Add(time.Second))
	if f.router.CandidateAccountEligible(candA) {
		t.Fatal("ApplySuccess or catalog commit cleared account restriction")
	}
	if !f.router.CandidateEntitled(candA) {
		t.Fatal("catalog commit should still clear model entitlement exclusion")
	}

	// ApplyActivation clears accountExcluded while preserving quota locks and model excluded.
	excludeCandidate(t, f, 0)
	if err := f.router.ApplyActivation(a); err != nil {
		t.Fatal(err)
	}
	if !f.router.CandidateAccountEligible(candA) {
		t.Fatal("ApplyActivation did not clear account restriction")
	}
	if f.router.CandidateEntitled(candA) {
		t.Fatal("ApplyActivation cleared model entitlement exclusion")
	}
	if len(f.router.locks) != 1 {
		t.Fatal("ApplyActivation cleared quota lock")
	}

	// reserveProbe skips account-restricted locked candidate and probes another locked candidate.
	f2 := newModelFixture(t)
	rA := f2.clock.Now().Add(2 * time.Hour)
	rB := f2.clock.Now().Add(3 * time.Hour)
	f2.limit(t, 0, &rA)
	f2.limit(t, 1, &rB)
	restrictCandidate(t, f2, f2.candidates[0])
	f2.clock.Advance(time.Hour)
	// Restrict account 0 again after advancing past 15m TTL so it is actively restricted at probe time.
	restrictCandidate(t, f2, f2.candidates[0])
	probed, err := f2.router.ResolveCandidates(f2.offering, f2.accounts, f2.accessor, true)
	if err != nil || len(probed) != 1 || !probed[0].Probe() || probed[0].Account().ID != f2.accounts[1].ID {
		t.Fatalf("reserveProbe did not skip restricted candidate: candidates=%v err=%v", probed, err)
	}
}

func TestAccountRestrictionNoCandidatePrecedenceMatrix(t *testing.T) {
	// C > E > H > B > R > M > D
	t.Run("C beats R", func(t *testing.T) {
		f := newModelFixture(t)
		brief := f.clock.Now().Add(30 * time.Second)
		f.limit(t, 0, &brief)
		restrictCandidate(t, f, f.candidates[1])
		f.resolution(t, f.accounts, ResolutionBriefLimit)
	})
	t.Run("E beats R", func(t *testing.T) {
		f := newModelFixture(t)
		available := append([]accounts.Account(nil), f.accounts...)
		available[0].AuthenticationState = accounts.AuthenticationReauthRequired
		restrictCandidate(t, f, f.candidates[1])
		f.resolution(t, available, ResolutionAccountAction)
	})
	t.Run("H beats R", func(t *testing.T) {
		f := newModelFixture(t)
		f.limit(t, 0, nil)
		restrictCandidate(t, f, f.candidates[1])
		f.resolution(t, f.accounts, ResolutionUnknownReset)
	})
	t.Run("B beats R and preserves earliest timed reset", func(t *testing.T) {
		f := newModelFixture(t)
		reset := f.clock.Now().Add(2 * time.Hour)
		want := f.limit(t, 0, &reset)
		restrictCandidate(t, f, f.candidates[1])
		res := f.resolution(t, f.accounts, ResolutionAllLimited)
		if !res.EarliestEligibleUTC.Equal(want) {
			t.Fatalf("earliest = %v, want %v", res.EarliestEligibleUTC, want)
		}
	})
	t.Run("R beats M", func(t *testing.T) {
		f := newModelFixture(t)
		restrictCandidate(t, f, f.candidates[0])
		excludeCandidate(t, f, 1)
		f.resolution(t, f.accounts, ResolutionAccountRestricted)
	})
	t.Run("R beats D manual inactive", func(t *testing.T) {
		f := newModelFixture(t)
		available := append([]accounts.Account(nil), f.accounts...)
		available[0].ManualInactive = true
		restrictCandidate(t, f, f.candidates[1])
		f.resolution(t, available, ResolutionAccountRestricted)
	})
	t.Run("probe returning account_restricted classifies as R when sole candidate", func(t *testing.T) {
		f := newModelFixture(t)
		reset := f.clock.Now().Add(2 * time.Hour)
		f.limit(t, 0, &reset)
		f.clock.Advance(time.Hour)
		probed, err := f.router.ResolveCandidates(f.offering, f.accounts[:1], f.accessor, true)
		if err != nil || len(probed) != 1 || !probed[0].Probe() {
			t.Fatalf("expected probe candidate, got %v err=%v", probed, err)
		}
		restrictCandidate(t, f, probed[0])
		f.resolution(t, f.accounts[:1], ResolutionAccountRestricted)
	})
	t.Run("probe returning account_restricted yields to other timed lock B", func(t *testing.T) {
		f := newModelFixture(t)
		r0 := f.clock.Now().Add(2 * time.Hour)
		r1 := f.clock.Now().Add(4 * time.Hour)
		f.limit(t, 0, &r0)
		want := f.limit(t, 1, &r1)
		f.clock.Advance(time.Hour)
		probed, err := f.router.ResolveCandidates(f.offering, f.accounts, f.accessor, true)
		if err != nil || len(probed) != 1 || !probed[0].Probe() || probed[0].Account().ID != f.accounts[0].ID {
			t.Fatalf("expected acct-a probe, got %v err=%v", probed, err)
		}
		restrictCandidate(t, f, probed[0])
		res := f.resolution(t, f.accounts, ResolutionAllLimited)
		if !res.EarliestEligibleUTC.Equal(want) {
			t.Fatalf("earliest = %v, want %v", res.EarliestEligibleUTC, want)
		}
	})
}

func TestAccountRestrictionIsIsolatedByProviderID(t *testing.T) {
	clock := newFakeClock(time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC))
	r := mustRouter(t, clock.Now)
	providerA := mustProviderID(t, "provider-a")
	providerB := mustProviderID(t, "provider-b")
	offeringA := mustOfferingKey(t, providerA, "shared-model")
	offeringB := mustOfferingKey(t, providerB, "shared-model")
	host := mustHostModelID(t, "shared-host")
	family := mustFamilyID(t, "shared-family")
	acctA := testAccount(t, "shared-acct", providerA, clock.Now().Add(-time.Hour))
	acctB := testAccount(t, "shared-acct", providerB, clock.Now().Add(-time.Hour))
	accessor := testAccessor(t, host, map[accounts.AccountID][]models.ServingVariant{
		acctA.ID: {testVariant(t, host, offeringA.ProviderModelID(), family)},
	})
	candsA, err := r.ResolveCandidates(offeringA, []accounts.Account{acctA}, accessor, true)
	if err != nil || len(candsA) != 1 {
		t.Fatalf("resolve provider-a: %v", err)
	}
	candsB, err := r.ResolveCandidates(offeringB, []accounts.Account{acctB}, accessor, true)
	if err != nil || len(candsB) != 1 {
		t.Fatalf("resolve provider-b: %v", err)
	}
	if allow, reason := r.ApplyFailure(candsA[0], ExecutionFailureAccountRestricted, nil, false, []accounts.AccountID{acctA.ID}); !allow || reason != ExecutionFailureAccountRestricted {
		t.Fatalf("restrict provider-a = (%t, %q)", allow, reason)
	}
	if r.CandidateAccountEligible(candsA[0]) {
		t.Fatal("provider-a candidate remained eligible")
	}
	if !r.CandidateAccountEligible(candsB[0]) {
		t.Fatal("provider-a account restriction leaked into provider-b")
	}
	if _, err := r.ResolveCandidates(offeringB, []accounts.Account{acctB}, accessor, true); err != nil {
		t.Fatalf("provider-b resolve failed: %v", err)
	}
	if err := r.ApplyActivation(acctB); err != nil {
		t.Fatal(err)
	}
	if r.CandidateAccountEligible(candsA[0]) {
		t.Fatal("provider-b activation cleared provider-a restriction")
	}
	_, errA := r.ResolveAfterFailure(offeringA, []accounts.Account{acctA}, accessor, true)
	var resA *ResolutionError
	if !errors.As(errA, &resA) || resA.Kind != ResolutionAccountRestricted {
		t.Fatalf("provider-a resolution = %v, want ResolutionAccountRestricted", errA)
	}
}

func TestAccountRestrictionConcurrentAccessIsRaceFree(t *testing.T) {
	f := newModelFixture(t)
	var wg sync.WaitGroup
	for worker := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for step := range 50 {
				idx := (id + step) % len(f.candidates)
				cand := f.candidates[idx]
				switch step % 5 {
				case 0:
					_, _, _ = f.router.ApplyFailureWithEffective(cand, ExecutionFailureAccountRestricted, nil, false, []accounts.AccountID{cand.Account().ID})
				case 1:
					_ = f.router.CandidateAccountEligible(cand)
				case 2:
					_, _ = f.router.ResolveCandidates(f.offering, f.accounts, f.accessor, true)
				case 3:
					_ = f.router.ApplyActivation(f.accounts[idx])
				case 4:
					_ = f.router.ApplySuccess(cand)
				}
			}
		}(worker)
	}
	wg.Wait()
}
