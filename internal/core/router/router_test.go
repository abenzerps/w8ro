package router

import (
	"errors"
	"fmt"
	"maps"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/core/models"
)

type modelFixture struct {
	router     *Router
	clock      *fakeClock
	accounts   []accounts.Account
	offering   OfferingKey
	accessor   *fixtureVariantAccessor
	candidates []Candidate
}

func newModelFixture(t *testing.T) modelFixture {
	t.Helper()
	clock := newFakeClock(time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC))
	provider := mustProviderID(t, "provider-a")
	offering := mustOfferingKey(t, provider, "provider-model")
	host := mustHostModelID(t, "host-model")
	family := mustFamilyID(t, "family-a")
	a := testAccount(t, "acct-a", provider, clock.Now().Add(-2*time.Hour))
	b := testAccount(t, "acct-b", provider, clock.Now().Add(-time.Hour))
	accessor := testAccessor(t, host, map[accounts.AccountID][]models.ServingVariant{
		a.ID: {testVariant(t, host, offering.ProviderModelID(), family)},
		b.ID: {testVariant(t, host, offering.ProviderModelID(), family)},
	})
	router := mustRouter(t, clock.Now)
	candidates, err := router.ResolveCandidates(offering, []accounts.Account{a, b}, accessor, true)
	if err != nil {
		t.Fatal(err)
	}
	return modelFixture{router, clock, []accounts.Account{a, b}, offering, accessor, candidates}
}

func (f modelFixture) limit(t *testing.T, index int, reset *time.Time) time.Time {
	t.Helper()
	failover, reason, until := f.router.ApplyFailureWithEffective(f.candidates[index], ExecutionFailureRateLimited, reset, false, []accounts.AccountID{f.accounts[index].ID})
	if !failover || reason != ExecutionFailureRateLimited || until == nil {
		t.Fatal("rate limit was not recorded")
	}
	return *until
}

func (f modelFixture) resolution(t *testing.T, available []accounts.Account, kind ResolutionKind) *ResolutionError {
	t.Helper()
	_, err := f.router.ResolveAfterFailure(f.offering, available, f.accessor, true)
	var resolution *ResolutionError
	if !errors.As(err, &resolution) || resolution.Kind != kind {
		t.Fatalf("resolution = %v, want %s", err, kind)
	}
	return resolution
}

func TestRoutingKeysAndFailureFactsAreClosedValidatedValues(t *testing.T) {
	provider := mustProviderID(t, "provider-a")
	key := mustOfferingKey(t, provider, "model")
	if key.Validate() != nil || key.ProviderID() != provider || key.ProviderModelID().String() != "model" {
		t.Fatal("valid key rejected")
	}
	if _, err := NewOfferingKey(accounts.ProviderID{}, key.ProviderModelID()); err == nil {
		t.Fatal("invalid provider accepted")
	}
	if _, err := NewOfferingKey(provider, models.ProviderModelID{}); err == nil {
		t.Fatal("invalid model accepted")
	}
	for _, fact := range []ExecutionFailureFact{ExecutionFailureModelNotEntitled, ExecutionFailureAccountRestricted, ExecutionFailureRateLimited, ExecutionFailureUpstreamRefused, ExecutionFailureDefinitiveAuthRejection, ExecutionFailureDefinitivePreExecutionUnavailable, ExecutionFailurePermissionDenied, ExecutionFailureInvalidRequest, ExecutionFailureUnsupportedModel, ExecutionFailureAmbiguousTransport, ExecutionFailureResponseStarted, ExecutionFailureCancellation} {
		if fact.Validate() != nil {
			t.Fatal("valid fact rejected")
		}
	}
	if ExecutionFailureFact("retryable").Validate() == nil {
		t.Fatal("generic retry accepted")
	}
	if _, err := NewRouter(nil); err == nil {
		t.Fatal("nil clock accepted")
	}
	if (Candidate{}).Validate() == nil {
		t.Fatal("invalid candidate accepted")
	}
	preferred := key.WithPreferredAccount(provider, mustAccountID(t, "acct-a"))
	if preferred.Validate() != nil || preferred.preferredAccount.String() != "acct-a" {
		t.Fatal("valid preference lost")
	}
	if preferred.WithPreferredAccount(mustProviderID(t, "provider-b"), preferred.preferredAccount).preferredAccount != (accounts.AccountID{}) {
		t.Fatal("cross-provider preference accepted")
	}
}

func TestResolveCandidatesOrdersContinuationActiveSelectionThenStableAccounts(t *testing.T) {
	f := newModelFixture(t)
	if err := f.router.ApplyActivation(f.accounts[0]); err != nil {
		t.Fatal(err)
	}
	if err := f.router.ApplySuccess(f.candidates[1]); err != nil {
		t.Fatal(err)
	}
	assertResolvedOrder(t, f.router, f.offering, f.accessor, f.accounts, "acct-b", "acct-a")
	preferred := f.offering.WithPreferredAccount(f.accounts[0].ProviderID, f.accounts[0].ID)
	assertResolvedOrder(t, f.router, preferred, f.accessor, f.accounts, "acct-a", "acct-b")
	values, err := f.router.ResolveCandidates(preferred, f.accounts, f.accessor, false)
	if err != nil {
		t.Fatal(err)
	}
	assertCandidateOrder(t, values, "acct-a")
	// An unavailable hint is ignored; it cannot expand eligibility.
	unavailable := append([]accounts.Account(nil), f.accounts...)
	unavailable[0].ManualInactive = true
	assertResolvedOrder(t, f.router, preferred, f.accessor, unavailable, "acct-b")
	// Tied timestamps use AccountID regardless of input order.
	f.router.Reset()
	tied := append([]accounts.Account(nil), f.accounts...)
	tied[1].CreatedAt = tied[0].CreatedAt
	assertResolvedOrder(t, f.router, f.offering, f.accessor, []accounts.Account{tied[1], tied[0]}, "acct-a", "acct-b")
}

func TestApplyActivationRejectsUnusableAccountsWithoutChangingPreference(t *testing.T) {
	f := newModelFixture(t)
	if err := f.router.ApplyActivation(f.accounts[0]); err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{"inactive", "auth", "setup", "invalid"} {
		b := f.accounts[1]
		switch state {
		case "inactive":
			b.ManualInactive = true
		case "auth":
			b.AuthenticationState = accounts.AuthenticationReauthRequired
		case "setup":
			b.SetupState = accounts.SetupState("invalid")
		case "invalid":
			b.ID = accounts.AccountID{}
		}
		if err := f.router.ApplyActivation(b); err == nil {
			t.Fatal("unusable account accepted")
		}
		assertResolvedOrder(t, f.router, f.offering, f.accessor, f.accounts, "acct-a", "acct-b")
	}
	f.limit(t, 1, nil)
	if err := f.router.ApplyActivation(f.accounts[1]); err != nil {
		t.Fatal("model lock rejected prefer")
	}
	assertResolvedOrder(t, f.router, f.offering, f.accessor, f.accounts, "acct-a")
}

func TestResolveCandidatesRejectsInvalidMappingWithoutFamilyPolicy(t *testing.T) {
	f := newModelFixture(t)
	for _, test := range []struct {
		name     string
		accounts []accounts.Account
		accessor VariantAccessor
	}{
		{"duplicate", []accounts.Account{f.accounts[0], f.accounts[0]}, f.accessor},
		{"invalid account", []accounts.Account{{}}, f.accessor},
		{"nil accessor", f.accounts, nil},
		{"typed nil accessor", f.accounts, (*fixtureVariantAccessor)(nil)},
		{"missing host", f.accounts, &fixtureVariantAccessor{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := f.router.ResolveCandidates(f.offering, test.accounts, test.accessor, true); err == nil {
				t.Fatal("invalid mapping accepted")
			}
		})
	}
	host := mustHostModelID(t, "other-host")
	mismatch := testAccessor(t, host, map[accounts.AccountID][]models.ServingVariant{f.accounts[0].ID: {f.candidates[0].variant}})
	if _, err := f.router.ResolveCandidates(f.offering, f.accounts[:1], mismatch, true); err == nil {
		t.Fatal("offering/host drift accepted")
	}
	// Family metadata may differ across variants; it is never a routing key.
	other := testVariant(t, f.accessor.host, f.offering.ProviderModelID(), mustFamilyID(t, "other-family"))
	accessor := testAccessor(t, f.accessor.host, map[accounts.AccountID][]models.ServingVariant{f.accounts[0].ID: {f.candidates[0].variant}, f.accounts[1].ID: {other}})
	assertResolvedOrder(t, f.router, f.offering, accessor, f.accounts, "acct-a", "acct-b")
}

func TestModelLocksUseKnownGraceOrConstantUnknownDuration(t *testing.T) {
	for _, test := range []struct {
		name        string
		hasReset    bool
		resetOffset time.Duration
		wantOpening time.Duration
	}{
		{name: "missing reset", wantOpening: 15 * time.Minute},
		{"past reset", true, -time.Second, 15 * time.Minute},
		{"reset at now", true, 0, 15 * time.Minute},
		{"known reset", true, 37 * time.Hour, 37*time.Hour + time.Minute},
		{"exact horizon", true, 32 * 24 * time.Hour, 32*24*time.Hour + time.Minute},
		{"beyond horizon", true, 32*24*time.Hour + time.Nanosecond, 15 * time.Minute},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newModelFixture(t)
			now := f.clock.Now()
			var reset *time.Time
			if test.hasReset {
				value := now.Add(test.resetOffset)
				reset = &value
			}
			until := f.limit(t, 0, reset)
			want := now.Add(test.wantOpening)
			if !until.Equal(want) || until.Location() != time.UTC {
				t.Fatalf("opening time = %v, want %v", until, want)
			}
			f.clock.Set(want.Add(-time.Nanosecond))
			assertResolvedOrder(t, f.router, f.offering, f.accessor, f.accounts, "acct-b")
			f.clock.Set(want)
			assertResolvedOrder(t, f.router, f.offering, f.accessor, f.accounts, "acct-a", "acct-b")
		})
	}
	f := newModelFixture(t)
	for range 4 {
		if until := f.limit(t, 0, nil); !until.Equal(f.clock.Now().Add(15 * time.Minute)) {
			t.Fatal("unknown reset escalated")
		}
		f.clock.Advance(15 * time.Minute)
	}
}

func TestModelLocksIsolateUpstreamModelsAndProviders(t *testing.T) {
	for _, providerName := range []string{"provider-a", "independent-provider"} {
		t.Run(providerName, func(t *testing.T) {
			f := newModelFixture(t)
			provider := mustProviderID(t, providerName)
			for i := range f.accounts {
				f.accounts[i].ProviderID = provider
				f.candidates[i].account = f.accounts[i]
			}
			f.offering = mustOfferingKey(t, provider, "provider-model")
			f.limit(t, 0, nil)
			assertResolvedOrder(t, f.router, f.offering, f.accessor, f.accounts, "acct-b")
			// Same family, different upstream model remains usable on both accounts.
			model := mustOfferingKey(t, provider, "sibling-model")
			host := mustHostModelID(t, "sibling-host")
			sibling := testVariant(t, host, model.ProviderModelID(), f.candidates[0].variant.FamilyID())
			accessor := testAccessor(t, host, map[accounts.AccountID][]models.ServingVariant{f.accounts[0].ID: {sibling}, f.accounts[1].ID: {sibling}})
			assertResolvedOrder(t, f.router, model, accessor, f.accounts, "acct-a", "acct-b")
		})
	}
}

func TestSuccessIsModelScopedAndPreferClearsOnlyItsProvider(t *testing.T) {
	f := newModelFixture(t)
	if err := f.router.ApplySuccess(f.candidates[1]); err != nil {
		t.Fatal(err)
	}
	key := modelKey{f.accounts[0].ProviderID, f.offering.ProviderModelID()}
	otherProvider := mustProviderID(t, "provider-b")
	otherKey := modelKey{otherProvider, key.modelID}
	f.router.active[otherKey] = f.accounts[0].ID
	if err := f.router.ApplyActivation(f.accounts[0]); err != nil {
		t.Fatal(err)
	}
	if _, present := f.router.active[key]; present {
		t.Fatal("prefer retained model active account")
	}
	if f.router.active[otherKey] != f.accounts[0].ID {
		t.Fatal("prefer changed another provider")
	}
	f.limit(t, 0, nil)
	if err := f.router.ApplySuccess(f.candidates[1]); err != nil {
		t.Fatal(err)
	}
	f.clock.Advance(15 * time.Minute)
	assertResolvedOrder(t, f.router, f.offering, f.accessor, f.accounts, "acct-b", "acct-a")
	f.router.Reset()
	assertResolvedOrder(t, f.router, f.offering, f.accessor, f.accounts, "acct-a", "acct-b")
	if len(f.router.locks) != 0 || len(f.router.active) != 0 || len(f.router.selected) != 0 {
		t.Fatal("restart retained state")
	}
}

func TestLateNormalSuccessNeverClearsNewModelLock(t *testing.T) {
	f := newModelFixture(t)
	until := f.limit(t, 0, nil)
	if err := f.router.ApplySuccess(f.candidates[0]); err != nil {
		t.Fatal(err)
	}
	if state := f.router.locks[f.candidates[0].lockKey()]; !state.until.Equal(until) {
		t.Fatal("late normal success erased lock")
	}
	assertResolvedOrder(t, f.router, f.offering, f.accessor, f.accounts, "acct-b")
}

func TestNewestRateLimitWinsAndPreservesProbeTimestamp(t *testing.T) {
	f := newModelFixture(t)
	reset := f.clock.Now().Add(20 * time.Hour)
	f.limit(t, 0, &reset)
	firstProbe := f.router.locks[f.candidates[0].lockKey()].lastProbe
	f.clock.Advance(30 * time.Minute)
	shorter := f.clock.Now().Add(time.Hour)
	if until := f.limit(t, 0, &shorter); !until.Equal(shorter.Add(time.Minute)) {
		t.Fatal("newer response could not shorten lock")
	}
	if state := f.router.locks[f.candidates[0].lockKey()]; !state.lastProbe.Equal(firstProbe) {
		t.Fatal("429 reset probe timestamp")
	}
}

func TestResolutionPriorityAndEarliestOpening(t *testing.T) {
	for _, test := range []struct {
		name                string
		a, b                time.Duration
		attention, inactive bool
		want                ResolutionKind
		wantOpening         time.Duration
	}{
		{name: "no accounts", want: ResolutionNoAccount},
		{"all timed", 4 * time.Hour, 2 * time.Hour, false, false, ResolutionAllLimited, 2*time.Hour + time.Minute},
		{"unknown", 0, 2 * time.Hour, false, false, ResolutionUnknownReset, 15 * time.Minute},
		{"attention before unknown", 0, 2 * time.Hour, true, false, ResolutionAccountAction, 15 * time.Minute},
		{"brief before attention", 30 * time.Second, 2 * time.Hour, true, false, ResolutionBriefLimit, 90 * time.Second},
		{"brief limit inclusive", time.Minute, 2 * time.Hour, false, false, ResolutionBriefLimit, 2 * time.Minute},
		{"just above brief limit", time.Minute + time.Nanosecond, 2 * time.Hour, false, false, ResolutionAllLimited, 2*time.Minute + time.Nanosecond},
		{name: "all inactive", inactive: true, want: ResolutionNoAccount},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newModelFixture(t)
			available := append([]accounts.Account(nil), f.accounts...)
			if test.name == "no accounts" {
				available = nil
			} else {
				for i, d := range []time.Duration{test.a, test.b} {
					var reset *time.Time
					if d != 0 {
						v := f.clock.Now().Add(d)
						reset = &v
					}
					f.limit(t, i, reset)
				}
				if test.attention {
					available[1].AuthenticationState = accounts.AuthenticationReauthRequired
				}
				if test.inactive {
					available[0].ManualInactive = true
					available[1].ManualInactive = true
				}
			}
			r := f.resolution(t, available, test.want)
			var wantOpening time.Time
			if test.wantOpening != 0 {
				wantOpening = f.clock.Now().Add(test.wantOpening)
			}
			if !r.EarliestEligibleUTC.Equal(wantOpening) {
				t.Fatalf("earliest opening = %v, want %v", r.EarliestEligibleUTC, wantOpening)
			}
			if r.EmptyAccounts != (test.name == "no accounts") {
				t.Fatal("lost no-account distinction")
			}
		})
	}
}

func TestProbePermissionIsHourlyAtomicAndChoosesEarliestEligibleLock(t *testing.T) {
	f := newModelFixture(t)
	for i, d := range []time.Duration{5 * time.Hour, 4 * time.Hour} {
		r := f.clock.Now().Add(d)
		f.limit(t, i, &r)
	}
	if values, err := f.router.ResolveCandidates(f.offering, f.accounts, f.accessor, true); err == nil || len(values) != 0 {
		t.Fatal("probe before first hour")
	}
	f.clock.Advance(time.Hour)
	// Constrain to one account, as ExactAccount does, to measure one lock's allowance.
	const callers = 64
	var wg sync.WaitGroup
	results := make(chan Candidate, callers)
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			values, err := f.router.ResolveCandidates(f.offering, f.accounts[1:], f.accessor, true)
			if err == nil {
				results <- values[0]
			}
		}()
	}
	wg.Wait()
	close(results)
	if len(results) != 1 {
		t.Fatalf("probe grants = %d", len(results))
	}
	candidate := <-results
	if !candidate.Probe() || candidate.Account().ID != f.accounts[1].ID {
		t.Fatal("wrong probe")
	}
	f.router.ResolveAfterFailure(f.offering, f.accounts, f.accessor, true) // Must not reserve a second permission.
	state := f.router.locks[f.candidates[0].lockKey()]
	if !state.lastProbe.Equal(f.clock.Now().Add(-time.Hour)) {
		t.Fatal("classification reserved probe")
	}
	if err := f.router.ApplySuccess(candidate); err != nil {
		t.Fatal(err)
	}
	if _, present := f.router.locks[candidate.lockKey()]; present {
		t.Fatal("successful probe retained lock")
	}
	assertResolvedOrder(t, f.router, f.offering, f.accessor, f.accounts, "acct-b")
	// One plan contains exactly one probe, for the closest eligible opening.
	f = newModelFixture(t)
	for i, d := range []time.Duration{5 * time.Hour, 4 * time.Hour} {
		r := f.clock.Now().Add(d)
		f.limit(t, i, &r)
	}
	f.clock.Advance(time.Hour)
	values, err := f.router.ResolveCandidates(f.offering, f.accounts, f.accessor, true)
	if err != nil || len(values) != 1 || values[0].Account().ID != f.accounts[1].ID {
		t.Fatal("probe did not choose nearest opening")
	}
}

func TestFailedProbeKeepsHourlyBudgetAndUnknownLocksNeverProbe(t *testing.T) {
	f := newModelFixture(t)
	reset := f.clock.Now().Add(4 * time.Hour)
	f.limit(t, 0, &reset)
	f.clock.Advance(time.Hour)
	values, err := f.router.ResolveCandidates(f.offering, f.accounts[:1], f.accessor, true)
	if err != nil {
		t.Fatal(err)
	}
	f.router.ApplyFailure(values[0], ExecutionFailureRateLimited, &reset, false, []accounts.AccountID{f.accounts[0].ID})
	if _, err := f.router.ResolveCandidates(f.offering, f.accounts[:1], f.accessor, true); err == nil {
		t.Fatal("failed probe renewed permission")
	}
	f.clock.Advance(time.Hour)
	if values, err := f.router.ResolveCandidates(f.offering, f.accounts[:1], f.accessor, true); err != nil || !values[0].Probe() {
		t.Fatal("next hour did not permit probe")
	}
	f = newModelFixture(t)
	f.limit(t, 0, nil)
	f.clock.Advance(14 * time.Minute)
	if _, err := f.router.ResolveCandidates(f.offering, f.accounts[:1], f.accessor, true); err == nil {
		t.Fatal("unknown lock probed")
	}
}

func TestApplyFailureUsesConservativeAllowlistAndAttemptHistory(t *testing.T) {
	for _, test := range []struct {
		fact      ExecutionFailureFact
		wantAllow bool
		wantLock  time.Duration
	}{
		{fact: ExecutionFailureModelNotEntitled, wantAllow: true},
		{fact: ExecutionFailureAccountRestricted, wantAllow: true},
		{fact: ExecutionFailureRateLimited, wantAllow: true, wantLock: 15 * time.Minute},
		{fact: ExecutionFailureUpstreamRefused, wantAllow: true},
		{fact: ExecutionFailureDefinitiveAuthRejection, wantAllow: true},
		{fact: ExecutionFailureDefinitivePreExecutionUnavailable, wantAllow: true},
		{fact: ExecutionFailurePermissionDenied, wantAllow: false},
		{fact: ExecutionFailureInvalidRequest, wantAllow: false},
		{fact: ExecutionFailureUnsupportedModel, wantAllow: false},
		{fact: ExecutionFailureAmbiguousTransport, wantAllow: false},
		{fact: ExecutionFailureResponseStarted, wantAllow: false},
		{fact: ExecutionFailureCancellation, wantAllow: false},
	} {
		t.Run(string(test.fact), func(t *testing.T) {
			f := newModelFixture(t)
			candidate := f.candidates[0]
			allow, reason, until := f.router.ApplyFailureWithEffective(candidate, test.fact, nil, false, []accounts.AccountID{candidate.account.ID})
			if allow != test.wantAllow || reason != test.fact {
				t.Fatalf("failure outcome = (%t, %q), want (%t, %q)", allow, reason, test.wantAllow, test.fact)
			}
			if test.wantLock == 0 {
				if until != nil || len(f.router.locks) != 0 {
					t.Fatal("failure created an unexpected rate limit lock")
				}
				return
			}
			want := f.clock.Now().Add(test.wantLock)
			if until == nil || !until.Equal(want) || len(f.router.locks) != 1 {
				t.Fatalf("rate limit opening = %v, want %v", until, want)
			}
		})
	}
	f := newModelFixture(t)
	candidate := f.candidates[0]
	for _, attempted := range [][]accounts.AccountID{nil, {candidate.account.ID, candidate.account.ID}, {f.accounts[1].ID}} {
		if allow, reason := f.router.ApplyFailure(candidate, ExecutionFailureRateLimited, nil, false, attempted); allow || reason != ExecutionFailureInvalidRequest {
			t.Fatal("bad history accepted")
		}
	}
	if allow, reason, until := f.router.ApplyFailureWithEffective(candidate, ExecutionFailureRateLimited, nil, true, []accounts.AccountID{candidate.account.ID}); allow || reason != ExecutionFailureResponseStarted || until != nil || len(f.router.locks) != 0 {
		t.Fatal("stream boundary changed")
	}
	zero := time.Time{}
	if allow, reason := f.router.ApplyFailure(candidate, ExecutionFailureRateLimited, &zero, false, []accounts.AccountID{candidate.account.ID}); allow || reason != ExecutionFailureInvalidRequest {
		t.Fatal("zero reset accepted")
	}
	if allow, reason := f.router.ApplyFailure(Candidate{}, ExecutionFailureRateLimited, nil, false, []accounts.AccountID{candidate.account.ID}); allow || reason != ExecutionFailureInvalidRequest {
		t.Fatal("invalid candidate accepted")
	}
}

func TestRouterUsesWallClockAndFailsClosedOnClockFailure(t *testing.T) {
	f := newModelFixture(t)
	monotonic := time.Now()
	if monotonic == monotonic.Round(0) {
		t.Fatal("test clock has no monotonic reading")
	}
	f.clock.Set(monotonic)
	assertWallOnly := func(name string, value time.Time) {
		t.Helper()
		if value != value.Round(0) {
			t.Errorf("%s retains a monotonic reading", name)
		}
	}
	now, ok := f.router.safeNow()
	if !ok || !now.Equal(monotonic) {
		t.Fatal("clock changed the wall instant")
	}
	assertWallOnly("router now", now)
	until := f.limit(t, 0, nil)
	assertWallOnly("returned unknown until", until)
	state := f.router.locks[f.candidates[0].lockKey()]
	assertWallOnly("stored unknown until", state.until)
	assertWallOnly("stored lastProbe", state.lastProbe)
	reset := monotonic.Add(37 * time.Hour)
	until = f.limit(t, 0, &reset)
	assertWallOnly("returned known until", until)
	state = f.router.locks[f.candidates[0].lockKey()]
	assertWallOnly("stored known until", state.until)
	assertWallOnly("preserved lastProbe", state.lastProbe)
	if !until.Equal(reset.Add(time.Minute)) || until.Location() != time.UTC {
		t.Fatal("known opening time changed")
	}
	// Simulate wake-up using a time reconstructed without monotonic data.
	wake := time.Unix(0, reset.Add(time.Minute).UnixNano()).UTC()
	f.clock.Set(wake)
	assertResolvedOrder(t, f.router, f.offering, f.accessor, f.accounts, "acct-a", "acct-b")
	zeroRouter := mustRouter(t, func() time.Time { return time.Time{} })
	if _, err := zeroRouter.ResolveCandidates(f.offering, f.accounts, f.accessor, true); err == nil {
		t.Fatal("zero clock did not fail closed")
	}
	panicRouter := mustRouter(t, func() time.Time { panic("sentinel") })
	panicked := false
	func() {
		defer func() {
			if recover() != nil {
				panicked = true
			}
		}()
		_, _ = panicRouter.ResolveCandidates(f.offering, f.accounts, f.accessor, true)
	}()
	if !panicked {
		t.Fatal("clock panic did not propagate")
	}
}

func TestRouterConcurrentAccessIsRaceFree(t *testing.T) {
	f := newModelFixture(t)
	var wg sync.WaitGroup
	for worker := range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 100 {
				candidate := f.candidates[(worker+i)%2]
				switch (worker + i) % 6 {
				case 0:
					_ = f.router.ApplyActivation(candidate.account)
				case 1:
					_, _ = f.router.ResolveCandidates(f.offering, f.accounts, f.accessor, true)
				case 2:
					_, _ = f.router.ApplyFailure(candidate, ExecutionFailureRateLimited, nil, false, []accounts.AccountID{candidate.account.ID})
				case 3:
					_ = f.router.ApplySuccess(candidate)
				case 4:
					f.router.Reset()
				case 5:
					_, _ = f.router.ApplyFailure(candidate, ExecutionFailureUpstreamRefused, nil, false, []accounts.AccountID{candidate.account.ID})
				}
			}
		}()
	}
	wg.Wait()
	f.router.Reset()
	assertResolvedOrder(t, f.router, f.offering, f.accessor, f.accounts, "acct-a", "acct-b")
}

func TestUpstreamRefusalLeavesAllRoutingStateUnchangedIncludingReservedProbe(t *testing.T) {
	for _, mode := range []string{"open", "locked", "probe"} {
		t.Run(mode, func(t *testing.T) {
			f := newModelFixture(t)
			candidate := f.candidates[0]
			if err := f.router.ApplyActivation(f.accounts[0]); err != nil {
				t.Fatal(err)
			}
			if err := f.router.ApplySuccess(candidate); err != nil {
				t.Fatal(err)
			}
			f.router.ApplyFailure(f.candidates[1], ExecutionFailureModelNotEntitled, nil, false, []accounts.AccountID{f.accounts[1].ID})
			if mode != "open" {
				reset := f.clock.Now().Add(4 * time.Hour)
				f.limit(t, 0, &reset)
			}
			if mode == "probe" {
				f.clock.Advance(time.Hour)
				values, err := f.router.ResolveCandidates(f.offering, f.accounts, f.accessor, true)
				if err != nil || len(values) != 1 || !values[0].Probe() {
					t.Fatalf("probe not reserved: %v", err)
				}
				candidate = values[0]
			}
			snapshot := func() []any {
				return []any{maps.Clone(f.router.locks), maps.Clone(f.router.excluded), maps.Clone(f.router.active), maps.Clone(f.router.selected), maps.Clone(f.router.catalogOwners)}
			}
			before := snapshot()
			for _, started := range []bool{false, true} {
				allow, fact, until := f.router.ApplyFailureWithEffective(candidate, ExecutionFailureUpstreamRefused, nil, started, []accounts.AccountID{candidate.account.ID})
				want := ExecutionFailureUpstreamRefused
				if started {
					want = ExecutionFailureResponseStarted
				}
				if allow == started || fact != want || until != nil || !reflect.DeepEqual(before, snapshot()) {
					t.Fatal("refusal mutated routing state or first-event policy")
				}
			}
			if mode == "probe" {
				if _, err := f.router.ResolveCandidates(f.offering, f.accounts, f.accessor, true); err == nil {
					t.Fatal("refusal refunded hourly permission")
				}
			}
		})
	}
}

func mustAccountID(t *testing.T, value string) accounts.AccountID {
	t.Helper()
	id, err := accounts.ParseAccountID(value)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock(now time.Time) *fakeClock { return &fakeClock{now: now} }

func (clock *fakeClock) Now() time.Time {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	return clock.now
}

func (clock *fakeClock) Set(now time.Time) {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	clock.now = now
}

func (clock *fakeClock) Advance(duration time.Duration) {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	clock.now = clock.now.Add(duration)
}

type fixtureVariantAccessor struct {
	host      models.HostModelID
	byAccount map[accounts.AccountID]models.ServingVariants
}

func (accessor *fixtureVariantAccessor) HostModelID() models.HostModelID { return accessor.host }

func (accessor *fixtureVariantAccessor) Variants(accountID accounts.AccountID) models.ServingVariants {
	return accessor.byAccount[accountID]
}

func testAccessor(
	t *testing.T,
	host models.HostModelID,
	values map[accounts.AccountID][]models.ServingVariant,
) *fixtureVariantAccessor {
	t.Helper()
	byAccount := make(map[accounts.AccountID]models.ServingVariants, len(values))
	for accountID, variants := range values {
		value, err := models.NewServingVariants(variants)
		if err != nil {
			t.Fatal(err)
		}
		byAccount[accountID] = value
	}
	return &fixtureVariantAccessor{host: host, byAccount: byAccount}
}

func testVariant(
	t *testing.T,
	host models.HostModelID,
	providerModelID models.ProviderModelID,
	family models.FamilyID,
	additionalCapabilities ...models.Capability,
) models.ServingVariant {
	t.Helper()
	upstream, err := models.ParseUpstreamExecutionModelID(
		"upstream-" + providerModelID.String() + "-" + family.String(),
	)
	if err != nil {
		t.Fatal(err)
	}
	display, _ := models.ParseDisplayName("Test Model")
	contextLimit, _ := models.NewTokenLimit(4_096)
	outputLimit, _ := models.NewTokenLimit(1_024)
	variant, err := models.NewServingVariant(models.ServingVariantInput{
		HostModelID:              host,
		ProviderModelID:          providerModelID,
		UpstreamExecutionModelID: upstream,
		FamilyID:                 family,
		DisplayName:              display,
		Capabilities:             append([]models.Capability{models.CapabilityText}, additionalCapabilities...),
		ContextTokenLimit:        contextLimit,
		OutputTokenLimit:         outputLimit,
		Freshness:                models.FreshnessFresh,
	})
	if err != nil {
		t.Fatal(err)
	}
	return variant
}

func testAccount(
	t *testing.T,
	id string,
	providerID accounts.ProviderID,
	createdAt time.Time,
) accounts.Account {
	t.Helper()
	accountID, err := accounts.ParseAccountID(id)
	if err != nil {
		t.Fatal(err)
	}
	kind, _ := accounts.ParseAccountKind("personal")
	scope, _ := accounts.ParseScopeKey("personal")
	label, _ := accounts.ParseDisplayLabel("Account " + id)
	generation, _ := accounts.NewGeneration(1)
	timestamp, err := accounts.ParseTimestamp(createdAt.Format(time.RFC3339Nano))
	if err != nil {
		t.Fatal(err)
	}
	account := accounts.Account{
		ID:                   accountID,
		ProviderID:           providerID,
		Kind:                 kind,
		ScopeKey:             scope,
		DisplayLabel:         label,
		AuthenticationState:  accounts.AuthenticationReady,
		SetupState:           accounts.SetupReady,
		CredentialGeneration: generation,
		CreatedAt:            timestamp,
		UpdatedAt:            timestamp,
	}
	if err := account.Validate(); err != nil {
		t.Fatal(err)
	}
	return account
}

func mustRouter(t *testing.T, now func() time.Time) *Router {
	t.Helper()
	router, err := NewRouter(now)
	if err != nil {
		t.Fatal(err)
	}
	return router
}

func mustProviderID(t *testing.T, value string) accounts.ProviderID {
	t.Helper()
	parsed, err := accounts.ParseProviderID(value)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

func mustFamilyID(t *testing.T, value string) models.FamilyID {
	t.Helper()
	parsed, err := models.ParseFamilyID(value)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

func mustHostModelID(t *testing.T, value string) models.HostModelID {
	t.Helper()
	parsed, err := models.ParseHostModelID(value)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

func mustProviderModelID(t *testing.T, value string) models.ProviderModelID {
	t.Helper()
	parsed, err := models.ParseProviderModelID(value)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

func mustOfferingKey(t *testing.T, providerID accounts.ProviderID, providerModel string) OfferingKey {
	t.Helper()
	key, err := NewOfferingKey(providerID, mustProviderModelID(t, providerModel))
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func assertResolvedOrder(
	t *testing.T,
	router *Router,
	offering OfferingKey,
	accessor VariantAccessor,
	available []accounts.Account,
	want ...string,
) {
	t.Helper()
	candidates, err := router.ResolveCandidates(offering, available, accessor, true)
	if err != nil {
		t.Fatal(err)
	}
	assertCandidateOrder(t, candidates, want...)
}

func assertCandidateOrder(t *testing.T, candidates []Candidate, want ...string) {
	t.Helper()
	got := make([]string, len(candidates))
	for index := range candidates {
		got[index] = candidates[index].Account().ID.String()
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("candidate order = %v, want %v", got, want)
	}
}

func TestResolveCandidatesIsolatesProviderAccountCountsSeenKeysAndPriority(t *testing.T) {
	t.Run("other provider accounts do not mask empty target provider", func(t *testing.T) {
		f := newModelFixture(t)
		otherProvider := mustProviderID(t, "provider-b")
		otherAccount := testAccount(t, f.accounts[0].ID.String(), otherProvider, f.clock.Now().Add(-time.Hour))

		resolution := f.resolution(t, []accounts.Account{otherAccount}, ResolutionNoAccount)
		if !resolution.EmptyAccounts {
			t.Fatal("other provider account cleared EmptyAccounts for target provider")
		}
		if !resolution.EarliestEligibleUTC.IsZero() {
			t.Fatalf("unexpected earliest opening: %v", resolution.EarliestEligibleUTC)
		}
	})

	t.Run("same account ID across different providers does not collide and forbids cross-provider failover", func(t *testing.T) {
		f := newModelFixture(t)
		otherProvider := mustProviderID(t, "provider-b")
		sharedID := f.accounts[0].ID.String()
		otherAccount := testAccount(t, sharedID, otherProvider, f.clock.Now().Add(-time.Hour))

		candidates, err := f.router.ResolveCandidates(f.offering, []accounts.Account{otherAccount, f.accounts[0]}, f.accessor, true)
		if err != nil {
			t.Fatalf("same account ID on another provider rejected: %v", err)
		}
		if len(candidates) != 1 || candidates[0].Account().ProviderID != f.offering.ProviderID() || candidates[0].Account().ID != f.accounts[0].ID {
			t.Fatalf("unexpected candidates = %+v", candidates)
		}

		// Duplicate within the same provider still fails closed.
		if _, err := f.router.ResolveCandidates(f.offering, []accounts.Account{otherAccount, otherAccount, f.accounts[0]}, f.accessor, true); err == nil {
			t.Fatal("duplicate account within another provider accepted")
		}
	})

	t.Run("target provider without offering still returns unsupported_model alongside other providers", func(t *testing.T) {
		f := newModelFixture(t)
		otherProvider := mustProviderID(t, "provider-b")
		otherAccount := testAccount(t, "acct-other", otherProvider, f.clock.Now().Add(-time.Hour))
		emptyAccessor := testAccessor(t, f.accessor.host, map[accounts.AccountID][]models.ServingVariant{})

		_, err := f.router.ResolveCandidates(f.offering, []accounts.Account{otherAccount, f.accounts[0]}, emptyAccessor, true)
		if err == nil || err.Error() != "unsupported_model" {
			t.Fatalf("err = %v, want unsupported_model", err)
		}
		var resolution *ResolutionError
		if errors.As(err, &resolution) {
			t.Fatalf("expected unsupported_model error, got ResolutionError: %+v", resolution)
		}
	})

	t.Run("other provider accounts do not alter target provider priority or EarliestEligibleUTC", func(t *testing.T) {
		f := newModelFixture(t)
		otherProvider := mustProviderID(t, "provider-b")
		otherAccount := testAccount(t, f.accounts[0].ID.String(), otherProvider, f.clock.Now().Add(-time.Hour))

		resetA := f.clock.Now().Add(30 * time.Second)
		resetB := f.clock.Now().Add(2 * time.Hour)
		f.limit(t, 0, &resetA)
		f.limit(t, 1, &resetB)

		available := []accounts.Account{otherAccount, f.accounts[0], f.accounts[1]}
		available[2].AuthenticationState = accounts.AuthenticationReauthRequired
		resolution := f.resolution(t, available, ResolutionBriefLimit)
		wantOpening := f.clock.Now().Add(90 * time.Second)
		if !resolution.EarliestEligibleUTC.Equal(wantOpening) {
			t.Fatalf("earliest opening = %v, want %v", resolution.EarliestEligibleUTC, wantOpening)
		}
		if resolution.EmptyAccounts {
			t.Fatal("target provider accounts incorrectly reported EmptyAccounts")
		}
	})

	t.Run("invalid account from another provider still fails closed", func(t *testing.T) {
		f := newModelFixture(t)
		invalidOther := accounts.Account{ProviderID: mustProviderID(t, "provider-b")}
		if _, err := f.router.ResolveCandidates(f.offering, []accounts.Account{invalidOther, f.accounts[0]}, f.accessor, true); err == nil || err.Error() != "routing_invalid" {
			t.Fatalf("err = %v, want routing_invalid", err)
		}
	})
}

func TestRouterLocksAndExclusionsAreScopedByProviderID(t *testing.T) {
	clock := newFakeClock(time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC))
	r, err := NewRouter(clock.Now)
	if err != nil {
		t.Fatal(err)
	}

	providerA := mustProviderID(t, "provider-a")
	providerB := mustProviderID(t, "provider-b")
	offeringA := mustOfferingKey(t, providerA, "shared-model")
	offeringB := mustOfferingKey(t, providerB, "shared-model")
	host := mustHostModelID(t, "shared-host")
	family := mustFamilyID(t, "shared-family")
	variant := testVariant(t, host, offeringA.ProviderModelID(), family)

	sharedAccountA := testAccount(t, "shared-account", providerA, clock.Now().Add(-2*time.Hour))
	sharedAccountB := testAccount(t, "shared-account", providerB, clock.Now().Add(-time.Hour))
	accessor := testAccessor(t, host, map[accounts.AccountID][]models.ServingVariant{
		sharedAccountA.ID: {variant},
	})

	// Rate-limit provider-a on (shared-account, upstream); provider-b must remain open.
	candsA, err := r.ResolveCandidates(offeringA, []accounts.Account{sharedAccountA}, accessor, true)
	if err != nil || len(candsA) != 1 {
		t.Fatalf("ResolveCandidates(A) = %v, %v", candsA, err)
	}
	resetA := clock.Now().Add(3 * time.Hour)
	if failover, reason, _ := r.ApplyFailureWithEffective(candsA[0], ExecutionFailureRateLimited, &resetA, false, []accounts.AccountID{sharedAccountA.ID}); !failover || reason != ExecutionFailureRateLimited {
		t.Fatalf("ApplyFailure(A rate limit) = %t/%v", failover, reason)
	}

	if _, err := r.ResolveCandidates(offeringA, []accounts.Account{sharedAccountA}, accessor, true); err == nil {
		t.Fatal("provider-a was not rate-limited")
	}
	candsB, err := r.ResolveCandidates(offeringB, []accounts.Account{sharedAccountB}, accessor, true)
	if err != nil || len(candsB) != 1 || candsB[0].Account().ProviderID != providerB {
		t.Fatalf("provider-a rate-limit affected provider-b: cands=%+v err=%v", candsB, err)
	}

	// Rate-limit provider-b with a distinct reset and verify ResolutionKind + EarliestEligibleUTC stay isolated.
	resetB := clock.Now().Add(30 * time.Second)
	if failover, reason, _ := r.ApplyFailureWithEffective(candsB[0], ExecutionFailureRateLimited, &resetB, false, []accounts.AccountID{sharedAccountB.ID}); !failover || reason != ExecutionFailureRateLimited {
		t.Fatalf("ApplyFailure(B rate limit) = %t/%v", failover, reason)
	}
	_, errA := r.ResolveAfterFailure(offeringA, []accounts.Account{sharedAccountA}, accessor, true)
	var resA *ResolutionError
	if !errors.As(errA, &resA) || resA.Kind != ResolutionAllLimited || !resA.EarliestEligibleUTC.Equal(resetA.Add(time.Minute)) {
		t.Fatalf("provider-a resolution = %+v (err=%v), want ResolutionAllLimited at %v", resA, errA, resetA.Add(time.Minute))
	}
	_, errB := r.ResolveAfterFailure(offeringB, []accounts.Account{sharedAccountB}, accessor, true)
	var resB *ResolutionError
	if !errors.As(errB, &resB) || resB.Kind != ResolutionBriefLimit || !resB.EarliestEligibleUTC.Equal(resetB.Add(time.Minute)) {
		t.Fatalf("provider-b resolution = %+v (err=%v), want ResolutionBriefLimit at %v", resB, errB, resetB.Add(time.Minute))
	}

	// Exclude provider-a via model_not_entitled; provider-b must remain entitled and selectable after its lock expires.
	clock.Advance(5 * time.Minute)
	if failover, reason := r.ApplyFailure(candsA[0], ExecutionFailureModelNotEntitled, nil, false, []accounts.AccountID{sharedAccountA.ID}); !failover || reason != ExecutionFailureModelNotEntitled {
		t.Fatalf("ApplyFailure(A model_not_entitled) = %t/%v", failover, reason)
	}
	if r.CandidateEntitled(candsA[0]) {
		t.Fatal("provider-a candidate still reported entitled after exclusion")
	}
	if !r.CandidateEntitled(candsB[0]) {
		t.Fatal("provider-a exclusion leaked into provider-b CandidateEntitled")
	}
	candsBAfter, err := r.ResolveCandidates(offeringB, []accounts.Account{sharedAccountB}, accessor, true)
	if err != nil || len(candsBAfter) != 1 || candsBAfter[0].Account().ProviderID != providerB {
		t.Fatalf("provider-a exclusion blocked provider-b: cands=%+v err=%v", candsBAfter, err)
	}
	_, errAExcluded := r.ResolveAfterFailure(offeringA, []accounts.Account{sharedAccountA}, accessor, true)
	var resAExcluded *ResolutionError
	if !errors.As(errAExcluded, &resAExcluded) || resAExcluded.Kind != ResolutionModelNotEntitled {
		t.Fatalf("provider-a excluded resolution = %+v (err=%v), want ResolutionModelNotEntitled", resAExcluded, errAExcluded)
	}
}
