package app

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/core/models"
	corerouter "github.com/abenzerps/w8ro/internal/core/router"
)

func mustAppGeneration(t *testing.T, value uint64) accounts.Generation {
	t.Helper()
	gen, err := accounts.NewGeneration(value)
	if err != nil {
		t.Fatal(err)
	}
	return gen
}

func TestAccountRestrictedExecutionFailureValidation(t *testing.T) {
	plain, err := NewExecutionFailure(ExecutionFailureAccountRestricted)
	if err != nil || plain.Validate() != nil {
		t.Fatalf("plain account_restricted rejected: %#v err=%v", plain, err)
	}
	if gen, present := plain.AccountGeneration(); present || gen != 0 {
		t.Fatalf("plain account_restricted generation = (%v, %t), want (0, false)", gen, present)
	}

	gen2 := mustAppGeneration(t, 2)
	withGen, err := NewAccountRestrictedExecutionFailure(gen2)
	if err != nil || withGen.Validate() != nil {
		t.Fatalf("generation-bearing account_restricted rejected: %#v err=%v", withGen, err)
	}
	if gen, present := withGen.AccountGeneration(); !present || gen != gen2 {
		t.Fatalf("AccountGeneration() = (%v, %t), want (%v, true)", gen, present, gen2)
	}

	if _, err := NewAccountRestrictedExecutionFailure(0); err == nil {
		t.Fatal("zero generation accepted by NewAccountRestrictedExecutionFailure")
	}

	invalid := []struct {
		name    string
		failure ExecutionFailure
	}{
		{
			name:    "generation_without_present_flag",
			failure: ExecutionFailure{fact: ExecutionFailureAccountRestricted, present: true, accountGeneration: gen2},
		},
		{
			name:    "generation_present_with_zero_value",
			failure: ExecutionFailure{fact: ExecutionFailureAccountRestricted, present: true, accountGenerationPresent: true},
		},
		{
			name:    "generation_on_no_failure",
			failure: ExecutionFailure{accountGeneration: gen2, accountGenerationPresent: true},
		},
		{
			name:    "generation_on_wrong_fact",
			failure: ExecutionFailure{fact: ExecutionFailureRateLimited, present: true, accountGeneration: gen2, accountGenerationPresent: true},
		},
		{
			name: "generation_with_routing_resolution",
			failure: ExecutionFailure{
				fact:                     ExecutionFailureAccountRestricted,
				present:                  true,
				routingPresent:           true,
				routingResolution:        corerouter.ResolutionError{Kind: corerouter.ResolutionAccountRestricted},
				accountGeneration:        gen2,
				accountGenerationPresent: true,
			},
		},
		{
			name: "generation_with_recovery",
			failure: ExecutionFailure{
				fact:                     ExecutionFailureAccountRestricted,
				present:                  true,
				recovery:                 ExecutionRecoveryTransient,
				accountGeneration:        gen2,
				accountGenerationPresent: true,
			},
		},
		{
			name: "generation_with_public_code",
			failure: ExecutionFailure{
				fact:                     ExecutionFailureAccountRestricted,
				present:                  true,
				publicCode:               executionPublicCodeInvalidImage,
				accountGeneration:        gen2,
				accountGenerationPresent: true,
			},
		},
		{
			name: "generation_with_schema",
			failure: ExecutionFailure{
				fact:                     ExecutionFailureAccountRestricted,
				present:                  true,
				schemaPresent:            true,
				schemaRule:               "unsupported_keyword",
				accountGeneration:        gen2,
				accountGenerationPresent: true,
			},
		},
		{
			name: "routing_resolution_mismatch_fact",
			failure: ExecutionFailure{
				fact:              ExecutionFailurePermissionDenied,
				present:           true,
				routingPresent:    true,
				routingResolution: corerouter.ResolutionError{Kind: corerouter.ResolutionAccountRestricted},
			},
		},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			if tc.failure.Validate() == nil {
				t.Fatalf("invalid failure unexpectedly passed Validate(): %#v", tc.failure)
			}
		})
	}

	validRouting := ExecutionFailure{
		fact:              ExecutionFailureAccountRestricted,
		present:           true,
		routingPresent:    true,
		routingResolution: corerouter.ResolutionError{Kind: corerouter.ResolutionAccountRestricted},
	}
	if validRouting.Validate() != nil {
		t.Fatalf("valid routing ResolutionAccountRestricted failed Validate(): %v", validRouting.Validate())
	}
}

func newClockRuntimeChatFixture(t *testing.T, clock func() time.Time) runtimeChatFixture {
	t.Helper()
	fixture := newRuntimeChatFixture(t, nil)
	routing, err := corerouter.NewRouter(clock)
	if err != nil {
		t.Fatal(err)
	}
	fixture.routing = routing
	fixture.available = []accounts.Account{fixture.accountA, fixture.accountB}
	return fixture
}

func TestChatExecutionAccountRestrictedFailoverGenerationCarryAndObservation(t *testing.T) {
	now := runtimeChatTime()
	fixture := newClockRuntimeChatFixture(t, func() time.Time { return now })
	gen2 := mustAppGeneration(t, fixture.accountA.CredentialGeneration.Uint64()+1)
	gen3 := mustAppGeneration(t, fixture.accountA.CredentialGeneration.Uint64()+2)
	restrictedGen2, err := NewAccountRestrictedExecutionFailure(gen2)
	if err != nil {
		t.Fatal(err)
	}
	executor := &runtimeChatExecutor{steps: []runtimeChatStep{
		{accountID: fixture.accountA.ID, failure: restrictedGen2},
		{
			accountID: fixture.accountB.ID,
			events:    []ExecutionEvent{runtimeContentEvent(t, "from-b"), runtimeFinishEvent(t)},
			failure:   NoExecutionFailure(),
		},
	}}
	useCase := runtimeChatUseCase(t, fixture.routing, executor)

	failure := useCase.Execute(t.Context(), fixture.request, fixture.available, fixture.accessor, func(ExecutionEvent) error { return nil })
	if _, present := failure.Fact(); present {
		t.Fatalf("unexpected failover error: %#v", failure)
	}
	assertRuntimeCalls(t, executor, fixture.accountA.ID, fixture.accountB.ID)

	// Observation records failover/account_restricted/observed and no internal_failure/account_restricted.
	snapshot := useCase.ExecutionObservations()
	if snapshot.Validate() != nil {
		t.Fatalf("invalid observation snapshot: %#v", snapshot)
	}
	foundFailover := false
	for _, count := range snapshot.Counts {
		if count.Kind == ExecutionObservationInternalFailure && count.Fact == ExecutionObservationFact(ExecutionFailureAccountRestricted) {
			t.Fatalf("unexpected internal_failure/account_restricted observation: %#v", count)
		}
		if count.Kind == ExecutionObservationFailover && count.Fact == ExecutionObservationFact(ExecutionFailureAccountRestricted) && count.Stage == ExecutionObservationObserved && count.Count == 1 {
			foundFailover = true
		}
	}
	if !foundFailover {
		t.Fatalf("missing failover/account_restricted/observed=1 in %#v", snapshot.Counts)
	}

	// Verify carried generation (gen2) was stored in Router: gen2 remains excluded while gen3 reopens.
	availableGen2 := append([]accounts.Account(nil), fixture.available...)
	availableGen2[0].CredentialGeneration = gen2
	offering, _ := executionOfferingKey(fixture.request)
	candidatesGen2, err := fixture.routing.ResolveCandidates(offering, availableGen2, fixture.accessor, true)
	if err != nil || len(candidatesGen2) != 1 || candidatesGen2[0].Account().ID != fixture.accountB.ID {
		t.Fatalf("carried generation gen2 was not excluded in Router: candidates=%v err=%v", candidatesGen2, err)
	}
	availableGen3 := append([]accounts.Account(nil), fixture.available...)
	availableGen3[0].CredentialGeneration = gen3
	candidatesGen3, err := fixture.routing.ResolveCandidates(offering, availableGen3, fixture.accessor, true)
	if err != nil || len(candidatesGen3) != 2 {
		t.Fatalf("reauth gen3 did not reopen account A: candidates=%v err=%v", candidatesGen3, err)
	}
}

func newThreeAccountRuntimeFixture(t *testing.T, clock func() time.Time) (runtimeChatFixture, accounts.Account) {
	t.Helper()
	fixture := newClockRuntimeChatFixture(t, clock)
	accountC := runtimeAccount(t, "runtime-account-c", fixture.accountB.CreatedAt.Time().Add(time.Hour))
	variantC := fixture.variantB
	fixture.available = append(fixture.available, accountC)
	fixture.accessor.byAccount[accountC.ID] = mustRuntimeVariants(t, variantC)
	return fixture, accountC
}

func mustRuntimeVariants(t *testing.T, variant models.ServingVariant) models.ServingVariants {
	t.Helper()
	variants, err := models.NewServingVariants([]models.ServingVariant{variant})
	if err != nil {
		t.Fatal(err)
	}
	return variants
}

// TestChatExecutionLocalSkipDoesNotWritePhantomTTL proves that when
// CandidateAccountEligible returns false, Execute skips ApplyFailureWithEffective
// so concurrent TTL expiration or reactivation is never overwritten with a
// phantom 15-minute window, covering normal failover, last-candidate, exact,
// probe, and cancellation edges.
func TestChatExecutionLocalSkipDoesNotWritePhantomTTL(t *testing.T) {
	t.Run("normal_failover_skips_apply_and_records_failover", func(t *testing.T) {
		t0 := runtimeChatTime()
		var mu sync.Mutex
		now := t0
		clockStep := 0
		expireAfterNextRead := false
		clock := func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			current := now
			if expireAfterNextRead {
				clockStep++
				if clockStep == 1 {
					// Next safeNow() call observes TTL expiration.
					now = t0.Add(16 * time.Minute)
				}
			}
			return current
		}
		fixture, accountC := newThreeAccountRuntimeFixture(t, clock)
		offering, _ := executionOfferingKey(fixture.request)
		allCands, err := fixture.routing.ResolveCandidates(offering, fixture.available, fixture.accessor, true)
		if err != nil || len(allCands) != 3 {
			t.Fatalf("setup candidates = %v err=%v", allCands, err)
		}
		candB := allCands[1]

		executor := &runtimeChatExecutor{steps: []runtimeChatStep{
			{
				accountID: fixture.accountA.ID,
				failure:   runtimeFailure(t, ExecutionFailureDefinitiveAuthRejection),
				beforeReturn: func() {
					// Restrict B at t0 (until = t0 + 15m), then set clock to t0 + 14m
					// so CandidateAccountEligible(B) sees it excluded, and the very
					// next safeNow() advances to t0 + 16m (past TTL).
					fixture.routing.ApplyFailure(candB, corerouter.ExecutionFailureAccountRestricted, nil, false, []accounts.AccountID{candB.Account().ID})
					mu.Lock()
					now = t0.Add(14 * time.Minute)
					expireAfterNextRead = true
					mu.Unlock()
				},
			},
			{
				accountID: accountC.ID,
				events:    []ExecutionEvent{runtimeContentEvent(t, "from-c"), runtimeFinishEvent(t)},
				failure:   NoExecutionFailure(),
			},
		}}
		useCase := runtimeChatUseCase(t, fixture.routing, executor)
		failure := useCase.Execute(t.Context(), fixture.request, fixture.available, fixture.accessor, func(ExecutionEvent) error { return nil })
		if _, present := failure.Fact(); present {
			t.Fatalf("expected failover to C to succeed, got %#v", failure)
		}
		// B was locally skipped without calling executor.
		assertRuntimeCalls(t, executor, fixture.accountA.ID, accountC.ID)
		// At t0 + 16m, B must be eligible (no phantom 15m TTL written at t0 + 16m).
		if !fixture.routing.CandidateAccountEligible(candB) {
			t.Fatal("local skip wrote a phantom 15m TTL for B after TTL expired")
		}
		// Both auth failover (A->B) and account_restricted local-skip failover (B->C) recorded.
		snapshot := useCase.ExecutionObservations()
		restrictedFailovers := uint64(0)
		for _, count := range snapshot.Counts {
			if count.Kind == ExecutionObservationFailover && count.Fact == ExecutionObservationFact(ExecutionFailureAccountRestricted) {
				restrictedFailovers = count.Count
			}
		}
		if restrictedFailovers != 1 {
			t.Fatalf("account_restricted failover count = %d, want 1", restrictedFailovers)
		}
	})

	t.Run("last_candidate_local_skip_upgrades_lastNonLockFailure_R_over_M_and_no_phantom_TTL", func(t *testing.T) {
		t0 := runtimeChatTime()
		var mu sync.Mutex
		now := t0
		armed := false
		clock := func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			current := now
			if armed {
				armed = false
				now = t0.Add(16 * time.Minute)
			}
			return current
		}
		fixture := newClockRuntimeChatFixture(t, clock)
		offering, _ := executionOfferingKey(fixture.request)
		allCands, err := fixture.routing.ResolveCandidates(offering, fixture.available, fixture.accessor, true)
		if err != nil || len(allCands) != 2 {
			t.Fatalf("setup candidates = %v err=%v", allCands, err)
		}
		candB := allCands[1]

		executor := &runtimeChatExecutor{steps: []runtimeChatStep{
			{
				accountID: fixture.accountA.ID,
				failure:   runtimeFailure(t, ExecutionFailureModelNotEntitled),
				beforeReturn: func() {
					// Exclude B at t0 (until = t0 + 15m). CandidateAccountEligible(B)
					// reads t0 + 14m (returns false), then next safeNow() reads t0 + 16m.
					fixture.routing.ApplyFailure(candB, corerouter.ExecutionFailureAccountRestricted, nil, false, []accounts.AccountID{candB.Account().ID})
					mu.Lock()
					now = t0.Add(14 * time.Minute)
					armed = true
					mu.Unlock()
				},
			},
		}}
		useCase := runtimeChatUseCase(t, fixture.routing, executor)
		failure := useCase.Execute(t.Context(), fixture.request, fixture.available, fixture.accessor, func(ExecutionEvent) error { return nil })
		// Because B expired before ResolveAfterFailure, B is open in ResolveAfterFailure
		// but already in state.attempted, so failureAfterNoCandidateAttempt returns
		// state.lastNonLockFailure, which must have been upgraded from M to R (R > M).
		assertRuntimeFailure(t, failure, ExecutionFailureAccountRestricted)
		assertRuntimeCalls(t, executor, fixture.accountA.ID)
		if !fixture.routing.CandidateAccountEligible(candB) {
			t.Fatal("last-candidate local skip wrote a phantom 15m TTL")
		}
	})

	t.Run("probe_local_skip_both_normal_and_exact_no_phantom_TTL", func(t *testing.T) {
		for _, exactMode := range []bool{false, true} {
			name := "failover_enabled"
			if exactMode {
				name = "exact_account"
			}
			t.Run(name, func(t *testing.T) {
				t0 := runtimeChatTime()
				var mu sync.Mutex
				now := t0
				armed := false
				eligibleReads := 0
				clock := func() time.Time {
					mu.Lock()
					defer mu.Unlock()
					current := now
					if armed {
						eligibleReads++
						if eligibleReads == 1 {
							// After CandidateAccountEligible(A) sees t0+75m (excluded),
							// the next safeNow() reads t0+77m (past 15m TTL).
							now = t0.Add(77 * time.Minute)
						}
					}
					return current
				}
				fixture := newClockRuntimeChatFixture(t, clock)
				request := fixture.request
				if exactMode {
					exactID := fixture.accountA.ID
					request = runtimeRequest(t, fixture.variantA, &exactID)
				}
				offering, _ := executionOfferingKey(request)
				cands, err := fixture.routing.ResolveCandidates(offering, fixture.available[:1], fixture.accessor, !exactMode)
				if err != nil || len(cands) != 1 {
					t.Fatalf("setup candidate = %v err=%v", cands, err)
				}
				candA := cands[0]
				reset := t0.Add(2 * time.Hour)
				fixture.routing.ApplyFailure(candA, corerouter.ExecutionFailureRateLimited, &reset, false, []accounts.AccountID{candA.Account().ID})
				// Advance past 1h probe interval so ResolveCandidates reserves a probe on A.
				mu.Lock()
				now = t0.Add(61 * time.Minute)
				mu.Unlock()

				recoverable, err := NewRecoverableExecutionFailure(ExecutionRecoveryTransient, nil, time.Time{})
				if err != nil {
					t.Fatal(err)
				}
				executor := &runtimeChatExecutor{steps: []runtimeChatStep{
					{accountID: fixture.accountA.ID, failure: recoverable},
				}}
				useCase := runtimeChatUseCase(t, fixture.routing, executor)
				useCase.jitter = func() time.Duration { return time.Millisecond }
				useCase.wait = func(context.Context, time.Duration) error {
					// During retry backoff of the probe candidate, restrict A at t0+61m
					// (until t0+76m). Then arm clock so CandidateAccountEligible(A) reads
					// t0+75m (excluded -> locallySkipped), and ResolveAfterFailure reads
					// t0+77m (expired, timed lock still active -> ResolutionAllLimited B,
					// and NO phantom exclusion written at t0+77m).
					fixture.routing.ApplyFailure(candA, corerouter.ExecutionFailureAccountRestricted, nil, false, []accounts.AccountID{candA.Account().ID})
					mu.Lock()
					now = t0.Add(75 * time.Minute)
					armed = true
					mu.Unlock()
					return nil
				}

				failure := useCase.Execute(t.Context(), request, fixture.available[:1], fixture.accessor, func(ExecutionEvent) error { return nil })
				res, present := failure.RoutingResolution()
				if !present || res.Kind != corerouter.ResolutionAllLimited {
					t.Fatalf("probe local-skip resolution = (%+v, %t) failure=%#v, want ResolutionAllLimited", res, present, failure)
				}
				assertRuntimeCalls(t, executor, fixture.accountA.ID)
				if !fixture.routing.CandidateAccountEligible(candA) {
					t.Fatal("probe local skip wrote a phantom 15m TTL")
				}
			})
		}
	})

	t.Run("probe_local_skip_while_still_restricted_returns_ResolutionAccountRestricted", func(t *testing.T) {
		for _, exactMode := range []bool{false, true} {
			name := "failover_enabled"
			if exactMode {
				name = "exact_account"
			}
			t.Run(name, func(t *testing.T) {
				t0 := runtimeChatTime()
				var mu sync.Mutex
				now := t0
				fixture := newClockRuntimeChatFixture(t, func() time.Time {
					mu.Lock()
					defer mu.Unlock()
					return now
				})
				request := fixture.request
				if exactMode {
					exactID := fixture.accountA.ID
					request = runtimeRequest(t, fixture.variantA, &exactID)
				}
				offering, _ := executionOfferingKey(request)
				cands, err := fixture.routing.ResolveCandidates(offering, fixture.available[:1], fixture.accessor, !exactMode)
				if err != nil || len(cands) != 1 {
					t.Fatalf("setup candidate = %v err=%v", cands, err)
				}
				candA := cands[0]
				reset := t0.Add(2 * time.Hour)
				fixture.routing.ApplyFailure(candA, corerouter.ExecutionFailureRateLimited, &reset, false, []accounts.AccountID{candA.Account().ID})
				mu.Lock()
				now = t0.Add(61 * time.Minute)
				mu.Unlock()

				recoverable, _ := NewRecoverableExecutionFailure(ExecutionRecoveryTransient, nil, time.Time{})
				executor := &runtimeChatExecutor{steps: []runtimeChatStep{
					{accountID: fixture.accountA.ID, failure: recoverable},
				}}
				useCase := runtimeChatUseCase(t, fixture.routing, executor)
				useCase.jitter = func() time.Duration { return time.Millisecond }
				useCase.wait = func(context.Context, time.Duration) error {
					// Restrict A during probe retry wait and keep clock inside TTL.
					fixture.routing.ApplyFailure(candA, corerouter.ExecutionFailureAccountRestricted, nil, false, []accounts.AccountID{candA.Account().ID})
					return nil
				}
				failure := useCase.Execute(t.Context(), request, fixture.available[:1], fixture.accessor, func(ExecutionEvent) error { return nil })
				assertRuntimeFailure(t, failure, ExecutionFailureAccountRestricted)
				res, present := failure.RoutingResolution()
				if !present || res.Kind != corerouter.ResolutionAccountRestricted {
					t.Fatalf("active probe local-skip resolution = (%+v, %t), want ResolutionAccountRestricted", res, present)
				}
			})
		}
	})

	t.Run("exact_account_non_probe_local_skip_returns_account_restricted_without_phantom_TTL", func(t *testing.T) {
		t0 := runtimeChatTime()
		var mu sync.Mutex
		now := t0
		armed := false
		fixture := newClockRuntimeChatFixture(t, func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			current := now
			if armed {
				armed = false
				now = t0.Add(16 * time.Minute)
			}
			return current
		})
		exactID := fixture.accountA.ID
		request := runtimeRequest(t, fixture.variantA, &exactID)
		offering, _ := executionOfferingKey(request)
		cands, _ := fixture.routing.ResolveCandidates(offering, fixture.available[:1], fixture.accessor, false)
		candA := cands[0]
		recoverable, _ := NewRecoverableExecutionFailure(ExecutionRecoveryTransient, nil, time.Time{})
		executor := &runtimeChatExecutor{steps: []runtimeChatStep{
			{accountID: fixture.accountA.ID, failure: recoverable},
		}}
		useCase := runtimeChatUseCase(t, fixture.routing, executor)
		useCase.jitter = func() time.Duration { return time.Millisecond }
		useCase.wait = func(context.Context, time.Duration) error {
			fixture.routing.ApplyFailure(candA, corerouter.ExecutionFailureAccountRestricted, nil, false, []accounts.AccountID{candA.Account().ID})
			mu.Lock()
			now = t0.Add(14 * time.Minute)
			armed = true
			mu.Unlock()
			return nil
		}
		failure := useCase.Execute(t.Context(), request, fixture.available, fixture.accessor, func(ExecutionEvent) error { return nil })
		assertRuntimeFailure(t, failure, ExecutionFailureAccountRestricted)
		if _, routingPresent := failure.RoutingResolution(); routingPresent {
			t.Fatalf("non-probe exact local skip unexpectedly set routingPresent: %#v", failure)
		}
		if !fixture.routing.CandidateAccountEligible(candA) {
			t.Fatal("exact non-probe local skip wrote a phantom 15m TTL")
		}
	})

	t.Run("local_skip_with_cancelled_context_returns_cancellation", func(t *testing.T) {
		t0 := runtimeChatTime()
		fixture := newClockRuntimeChatFixture(t, func() time.Time { return t0 })
		offering, _ := executionOfferingKey(fixture.request)
		cands, _ := fixture.routing.ResolveCandidates(offering, fixture.available, fixture.accessor, true)
		candB := cands[1]
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		executor := &runtimeChatExecutor{steps: []runtimeChatStep{
			{
				accountID: fixture.accountA.ID,
				failure:   runtimeFailure(t, ExecutionFailureDefinitiveAuthRejection),
				beforeReturn: func() {
					fixture.routing.ApplyFailure(candB, corerouter.ExecutionFailureAccountRestricted, nil, false, []accounts.AccountID{candB.Account().ID})
					cancel()
				},
			},
		}}
		useCase := runtimeChatUseCase(t, fixture.routing, executor)
		failure := useCase.Execute(ctx, fixture.request, fixture.available, fixture.accessor, func(ExecutionEvent) error { return nil })
		assertRuntimeFailure(t, failure, ExecutionFailureCancellation)
		assertRuntimeCalls(t, executor, fixture.accountA.ID)
	})
}

func TestChatExecutionLastNonLockFailurePrecedenceROverMAndPreservesStrongerFailures(t *testing.T) {
	t.Run("R_before_M_keeps_R_when_reactivated_before_reclassify", func(t *testing.T) {
		t0 := runtimeChatTime()
		fixture := newClockRuntimeChatFixture(t, func() time.Time { return t0 })
		executor := &runtimeChatExecutor{steps: []runtimeChatStep{
			{accountID: fixture.accountA.ID, failure: runtimeFailure(t, ExecutionFailureAccountRestricted)},
			{
				accountID: fixture.accountB.ID,
				failure:   runtimeFailure(t, ExecutionFailureModelNotEntitled),
				beforeReturn: func() {
					// Reactivate A so ResolveAfterFailure finds A open (already attempted)
					// and falls back to state.lastNonLockFailure.
					_ = fixture.routing.ApplyActivation(fixture.accountA)
				},
			},
		}}
		useCase := runtimeChatUseCase(t, fixture.routing, executor)
		failure := useCase.Execute(t.Context(), fixture.request, fixture.available, fixture.accessor, func(ExecutionEvent) error { return nil })
		assertRuntimeFailure(t, failure, ExecutionFailureAccountRestricted)
	})

	t.Run("M_before_R_upgrades_to_R_when_reactivated_before_reclassify", func(t *testing.T) {
		t0 := runtimeChatTime()
		fixture := newClockRuntimeChatFixture(t, func() time.Time { return t0 })
		executor := &runtimeChatExecutor{steps: []runtimeChatStep{
			{accountID: fixture.accountA.ID, failure: runtimeFailure(t, ExecutionFailureModelNotEntitled)},
			{
				accountID: fixture.accountB.ID,
				failure:   runtimeFailure(t, ExecutionFailureAccountRestricted),
				beforeReturn: func() {
					// Note ApplyActivation happens before ApplyFailure on B; instead advance clock?
					// Even simpler: clear A's model exclusion via catalog commit so A is open (already attempted)
					// and ResolveAfterFailure falls back to state.lastNonLockFailure!
					fixture.routing.ApplyCatalogCommit(fixture.accountA.ID, 1, [32]byte{1})
				},
			},
		}}
		useCase := runtimeChatUseCase(t, fixture.routing, executor)
		failure := useCase.Execute(t.Context(), fixture.request, fixture.available, fixture.accessor, func(ExecutionEvent) error { return nil })
		assertRuntimeFailure(t, failure, ExecutionFailureAccountRestricted)
	})

	for _, stronger := range []ExecutionFailureFact{
		ExecutionFailureDefinitiveAuthRejection,
		ExecutionFailureDefinitivePreExecutionUnavailable,
	} {
		t.Run("R_does_not_overwrite_"+string(stronger), func(t *testing.T) {
			t0 := runtimeChatTime()
			fixture := newClockRuntimeChatFixture(t, func() time.Time { return t0 })
			executor := &runtimeChatExecutor{steps: []runtimeChatStep{
				{accountID: fixture.accountA.ID, failure: runtimeFailure(t, stronger)},
				{accountID: fixture.accountB.ID, failure: runtimeFailure(t, ExecutionFailureAccountRestricted)},
			}}
			useCase := runtimeChatUseCase(t, fixture.routing, executor)
			failure := useCase.Execute(t.Context(), fixture.request, fixture.available, fixture.accessor, func(ExecutionEvent) error { return nil })
			// A wrote no lock so ResolveAfterFailure sees A open (already attempted) and
			// returns state.lastNonLockFailure, which must retain the stronger failure.
			assertRuntimeFailure(t, failure, stronger)
		})
	}
}

func TestChatExecutionProbeAccountRestrictedSingleAndMultiAccount(t *testing.T) {
	t.Run("single_account_probe_returns_ResolutionAccountRestricted", func(t *testing.T) {
		now := runtimeChatTime()
		fixture := newClockRuntimeChatFixture(t, func() time.Time { return now })
		offering, _ := executionOfferingKey(fixture.request)
		cands, _ := fixture.routing.ResolveCandidates(offering, fixture.available[:1], fixture.accessor, true)
		reset := now.Add(2 * time.Hour)
		fixture.routing.ApplyFailure(cands[0], corerouter.ExecutionFailureRateLimited, &reset, false, []accounts.AccountID{fixture.accountA.ID})
		now = now.Add(61 * time.Minute)

		executor := &runtimeChatExecutor{steps: []runtimeChatStep{
			{accountID: fixture.accountA.ID, failure: runtimeFailure(t, ExecutionFailureAccountRestricted)},
		}}
		useCase := runtimeChatUseCase(t, fixture.routing, executor)
		failure := useCase.Execute(t.Context(), fixture.request, fixture.available[:1], fixture.accessor, func(ExecutionEvent) error { return nil })
		assertRuntimeFailure(t, failure, ExecutionFailureAccountRestricted)
		res, present := failure.RoutingResolution()
		if !present || res.Kind != corerouter.ResolutionAccountRestricted {
			t.Fatalf("single probe resolution = (%+v, %t), want ResolutionAccountRestricted", res, present)
		}
	})

	t.Run("multi_account_probe_returns_B_for_remaining_locked_account", func(t *testing.T) {
		now := runtimeChatTime()
		fixture := newClockRuntimeChatFixture(t, func() time.Time { return now })
		offering, _ := executionOfferingKey(fixture.request)
		cands, _ := fixture.routing.ResolveCandidates(offering, fixture.available, fixture.accessor, true)
		rA := now.Add(2 * time.Hour)
		rB := now.Add(4 * time.Hour)
		fixture.routing.ApplyFailure(cands[0], corerouter.ExecutionFailureRateLimited, &rA, false, []accounts.AccountID{fixture.accountA.ID})
		_, _, wantB := fixture.routing.ApplyFailureWithEffective(cands[1], corerouter.ExecutionFailureRateLimited, &rB, false, []accounts.AccountID{fixture.accountB.ID})
		now = now.Add(61 * time.Minute)

		executor := &runtimeChatExecutor{steps: []runtimeChatStep{
			{accountID: fixture.accountA.ID, failure: runtimeFailure(t, ExecutionFailureAccountRestricted)},
		}}
		useCase := runtimeChatUseCase(t, fixture.routing, executor)
		failure := useCase.Execute(t.Context(), fixture.request, fixture.available, fixture.accessor, func(ExecutionEvent) error { return nil })
		res, present := failure.RoutingResolution()
		if !present || res.Kind != corerouter.ResolutionAllLimited || !res.EarliestEligibleUTC.Equal(*wantB) {
			t.Fatalf("multi probe resolution = (%+v, %t), want B@%v", res, present, *wantB)
		}
		assertRuntimeCalls(t, executor, fixture.accountA.ID)
	})
}

func TestChatExecutionPreferredAccountRestrictedAndExactAccountDisablesFailover(t *testing.T) {
	t.Run("preferred_account_restricted_silently_skipped_to_healthy_account", func(t *testing.T) {
		now := runtimeChatTime()
		fixture := newClockRuntimeChatFixture(t, func() time.Time { return now })
		offering, _ := executionOfferingKey(fixture.request)
		cands, _ := fixture.routing.ResolveCandidates(offering, fixture.available, fixture.accessor, true)
		fixture.routing.ApplyFailure(cands[0], corerouter.ExecutionFailureAccountRestricted, nil, false, []accounts.AccountID{fixture.accountA.ID})

		// Build a current-turn tool call so PreferredAccount is queried and returns restricted accountA.
		name, _ := ParseToolName("lookup")
		args, _ := NewToolArguments([]byte(`{}`))
		call, _ := NewToolCall("call-1", name, args)
		callContent, _ := NewToolCallExecutionContent(call)
		assistantMsg, _ := NewExecutionMessage(ExecutionRoleAssistant, []ExecutionContent{callContent})
		req, err := NewExecutionRequest(ExecutionRequestInput{
			Model:    fixture.request.Model(),
			Messages: append(fixture.request.Messages(), assistantMsg),
		})
		if err != nil {
			t.Fatal(err)
		}
		inner := &runtimeChatExecutor{steps: []runtimeChatStep{{
			accountID: fixture.accountB.ID,
			events:    []ExecutionEvent{runtimeContentEvent(t, "healthy"), runtimeFinishEvent(t)},
			failure:   NoExecutionFailure(),
		}}}
		executor := &preferredRuntimeExecutor{
			runtimeChatExecutor: inner,
			preferred:           fixture.accountA.ID,
			present:             true,
		}
		useCase := runtimeChatUseCase(t, fixture.routing, executor)
		failure := useCase.Execute(t.Context(), req, fixture.available, fixture.accessor, func(ExecutionEvent) error { return nil })
		if _, present := failure.Fact(); present {
			t.Fatalf("preferred restricted account failed request: %#v", failure)
		}
		if executor.queries != 1 {
			t.Fatalf("preferred queries = %d, want 1", executor.queries)
		}
		assertRuntimeCalls(t, inner, fixture.accountB.ID)
	})

	t.Run("exact_account_account_restricted_does_not_fail_over", func(t *testing.T) {
		now := runtimeChatTime()
		fixture := newClockRuntimeChatFixture(t, func() time.Time { return now })
		exactID := fixture.accountA.ID
		request := runtimeRequest(t, fixture.variantA, &exactID)
		executor := &runtimeChatExecutor{steps: []runtimeChatStep{{
			accountID: fixture.accountA.ID,
			failure:   runtimeFailure(t, ExecutionFailureAccountRestricted),
		}}}
		useCase := runtimeChatUseCase(t, fixture.routing, executor)
		failure := useCase.Execute(t.Context(), request, fixture.available, fixture.accessor, func(ExecutionEvent) error { return nil })
		assertRuntimeFailure(t, failure, ExecutionFailureAccountRestricted)
		assertRuntimeCalls(t, executor, fixture.accountA.ID)
	})
}
