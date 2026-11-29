package app

import (
	"sync"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/core/accounts"
	corerouter "github.com/abenzerps/w8ro/internal/core/router"
)

func TestFailedEarlyRenewalReturnsLockStateInsteadOfIntermediateFailure(t *testing.T) {
	for _, fact := range []ExecutionFailureFact{ExecutionFailureRateLimited, ExecutionFailurePermissionDenied, ExecutionFailureInvalidRequest, ExecutionFailureDefinitiveAuthRejection, ExecutionFailureDefinitivePreExecutionUnavailable, ExecutionFailureAmbiguousTransport} {
		t.Run(string(fact), func(t *testing.T) {
			f := newRuntimeChatFixture(t, nil)
			now := runtimeChatTime()
			f.routing, _ = corerouter.NewRouter(func() time.Time { return now })
			candidate := runtimeResolve(t, f)[0]
			reset := now.Add(37 * time.Hour)
			f.routing.ApplyFailure(candidate, corerouter.ExecutionFailureRateLimited, &reset, false, []accounts.AccountID{f.accountA.ID})
			exact := f.accountA.ID
			request := runtimeRequest(t, f.variantA, &exact)
			now = now.Add(time.Hour)
			failure := runtimeFailure(t, fact)
			if fact == ExecutionFailureRateLimited {
				failure, _ = NewRateLimitedExecutionFailure(&reset)
			}
			executor := &runtimeChatExecutor{steps: []runtimeChatStep{{accountID: f.accountA.ID, failure: failure}}}
			useCase := runtimeChatUseCase(t, f.routing, executor)
			result := useCase.Execute(t.Context(), request, f.available, f.accessor, func(ExecutionEvent) error { return nil })
			assertRuntimeFailure(t, result, ExecutionFailureRateLimited)
			horizon, present := result.Reset()
			if !present || !horizon.Equal(reset.Add(time.Minute)) {
				t.Fatal("failed probe lost opening time")
			}
			result = useCase.Execute(t.Context(), request, f.available, f.accessor, func(ExecutionEvent) error { return nil })
			assertRuntimeFailure(t, result, ExecutionFailureRateLimited)
			assertRuntimeCalls(t, executor, f.accountA.ID)
		})
	}
}

func TestSuccessfulEarlyRenewalClearsOnlyItsModelLock(t *testing.T) {
	f := newRuntimeChatFixture(t, nil)
	now := runtimeChatTime()
	f.routing, _ = corerouter.NewRouter(func() time.Time { return now })
	candidate := runtimeResolve(t, f)[0]
	reset := now.Add(37 * time.Hour)
	f.routing.ApplyFailure(candidate, corerouter.ExecutionFailureRateLimited, &reset, false, []accounts.AccountID{f.accountA.ID})
	now = now.Add(time.Hour)
	exact := f.accountA.ID
	request := runtimeRequest(t, f.variantA, &exact)
	executor := &runtimeChatExecutor{steps: []runtimeChatStep{
		{accountID: f.accountA.ID, events: []ExecutionEvent{runtimeContentEvent(t, "renewed"), runtimeFinishEvent(t)}},
		{accountID: f.accountA.ID, events: []ExecutionEvent{runtimeContentEvent(t, "open"), runtimeFinishEvent(t)}},
	}}
	useCase := runtimeChatUseCase(t, f.routing, executor)
	for range 2 {
		result := useCase.Execute(t.Context(), request, f.available, f.accessor, func(ExecutionEvent) error { return nil })
		if _, failed := result.Fact(); failed {
			t.Fatal("successful probe retained lock")
		}
	}
	assertRuntimeCalls(t, executor, f.accountA.ID, f.accountA.ID)
}

func TestRoutingResolutionPreservesTypedNoCandidateFacts(t *testing.T) {
	horizon := runtimeChatTime().Add(time.Hour)
	for _, test := range []struct {
		kind  corerouter.ResolutionKind
		empty bool
		want  ExecutionFailureFact
		reset bool
	}{
		{corerouter.ResolutionBriefLimit, false, ExecutionFailureRateLimited, true},
		{corerouter.ResolutionAllLimited, false, ExecutionFailureRateLimited, true},
		{corerouter.ResolutionUnknownReset, false, ExecutionFailureRateLimited, true},
		{corerouter.ResolutionAccountAction, false, ExecutionFailureDefinitivePreExecutionUnavailable, false},
		{corerouter.ResolutionNoAccount, false, ExecutionFailureDefinitivePreExecutionUnavailable, false},
		{corerouter.ResolutionNoAccount, true, ExecutionFailureDefinitivePreExecutionUnavailable, false},
	} {
		failure := routingExecutionFailure(&corerouter.ResolutionError{Kind: test.kind, EmptyAccounts: test.empty, EarliestEligibleUTC: horizon})
		assertRuntimeFailure(t, failure, test.want)
		resolution, ok := failure.RoutingResolution()
		if !ok || resolution.Kind != test.kind || resolution.EmptyAccounts != test.empty || !resolution.EarliestEligibleUTC.Equal(horizon) {
			t.Fatal("typed resolution facts lost")
		}
		reset, present := failure.Reset()
		if present != test.reset || present && !reset.Equal(horizon) {
			t.Fatal("resolution changed legacy reset")
		}
	}
}

func TestFailedEarlyRenewalWithConcurrentOpenCandidateReturnsBriefLimit(t *testing.T) {
	f := newRuntimeChatFixture(t, nil)
	now := runtimeChatTime()
	f.routing, _ = corerouter.NewRouter(func() time.Time { return now })
	candidates := runtimeResolve(t, f)
	reset := now.Add(37 * time.Hour)
	for _, candidate := range candidates {
		f.routing.ApplyFailure(candidate, corerouter.ExecutionFailureRateLimited, &reset, false, []accounts.AccountID{candidate.Account().ID})
	}
	now = now.Add(time.Hour)
	offering, _ := corerouter.NewOfferingKey(f.accountB.ProviderID, f.variantB.ProviderModelID())
	probes, err := f.routing.ResolveCandidates(offering, []accounts.Account{f.accountB}, f.accessor, false)
	if err != nil || len(probes) != 1 || !probes[0].Probe() {
		t.Fatalf("other probe not reserved: %v", err)
	}
	release, completed := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	var completionErr error
	go func() {
		defer close(completed)
		<-release
		completionErr = f.routing.ApplySuccess(probes[0])
	}()
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(release) })
		<-completed
	})
	executor := &runtimeChatExecutor{steps: []runtimeChatStep{{accountID: f.accountA.ID, failure: runtimeFailure(t, ExecutionFailurePermissionDenied), beforeReturn: func() {
		releaseOnce.Do(func() { close(release) })
		<-completed
		if completionErr != nil {
			t.Fatal(completionErr)
		}
	}}}}
	useCase := runtimeChatUseCase(t, f.routing, executor)
	failure := useCase.Execute(t.Context(), f.request, f.available, f.accessor, func(ExecutionEvent) error { return nil })
	resolution, ok := failure.RoutingResolution()
	if failure.Validate() != nil || !ok || resolution.Kind != corerouter.ResolutionBriefLimit || !resolution.EarliestEligibleUTC.IsZero() {
		t.Fatal("open candidate did not produce C without an invented date")
	}
	assertRuntimeCalls(t, executor, f.accountA.ID)
}

func TestMixedFailoverReturnsLastNonLockFailureWhenOpenCandidatesWereAttempted(t *testing.T) {
	for _, test := range []struct {
		name   string
		fact   ExecutionFailureFact
		timed  bool
		middle ExecutionFailureFact
	}{
		{name: "auth then timed limit", fact: ExecutionFailureDefinitiveAuthRejection, timed: true},
		{name: "unavailable then unknown limit", fact: ExecutionFailureDefinitivePreExecutionUnavailable},
		{name: "last unavailable survives earlier auth", fact: ExecutionFailureDefinitiveAuthRejection, timed: true, middle: ExecutionFailureDefinitivePreExecutionUnavailable},
		{name: "last auth survives earlier unavailable", fact: ExecutionFailureDefinitivePreExecutionUnavailable, middle: ExecutionFailureDefinitiveAuthRejection},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newRuntimeChatFixture(t, nil)
			limit := runtimeFailure(t, ExecutionFailureRateLimited)
			if test.timed {
				reset := runtimeChatTime().Add(37 * time.Hour)
				limit, _ = NewRateLimitedExecutionFailure(&reset)
			}
			executor := &runtimeChatExecutor{steps: []runtimeChatStep{
				{accountID: f.accountA.ID, failure: runtimeFailure(t, test.fact)},
				{accountID: f.accountB.ID, failure: limit},
			}}
			want := test.fact
			if test.middle != "" {
				last := runtimeAccount(t, "runtime-account-c", runtimeChatTime())
				f.available = append(f.available, last)
				f.accessor.byAccount[last.ID] = runtimeServingVariants(t, f.variantB)
				executor.steps[1].failure = runtimeFailure(t, test.middle)
				executor.steps = append(executor.steps, runtimeChatStep{accountID: last.ID, failure: limit})
				want = test.middle
			}
			useCase := runtimeChatUseCase(t, f.routing, executor)
			failure := useCase.Execute(t.Context(), f.request, f.available, f.accessor, func(ExecutionEvent) error { return nil })
			assertRuntimeFailure(t, failure, want)
			if _, present := failure.RoutingResolution(); present {
				t.Fatal("attempted open candidate produced no-candidate metadata")
			}
			expected := []accounts.AccountID{f.accountA.ID, f.accountB.ID}
			if test.middle != "" {
				expected = append(expected, f.available[len(f.available)-1].ID)
			}
			assertRuntimeCalls(t, executor, expected...)
		})
	}
}
