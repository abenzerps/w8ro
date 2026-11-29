package app

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/core/accounts"
	corerouter "github.com/abenzerps/w8ro/internal/core/router"
)

func TestUnexplainedRefusalsBoundOnlyRefusalsAndPreserveOtherCandidateOutcomes(t *testing.T) {
	const (
		refused     = ExecutionFailureUpstreamRefused
		limited     = ExecutionFailureRateLimited
		transient   = ExecutionFailureDefinitivePreExecutionUnavailable
		entitlement = ExecutionFailureModelNotEntitled
	)
	for _, test := range []struct {
		name   string
		count  int
		order  []int
		facts  []ExecutionFailureFact
		want   ExecutionFailureFact
		exact  bool
		second string
		waits  int
	}{
		{name: "one account stops without lock", count: 1, order: []int{0}, facts: []ExecutionFailureFact{refused}, want: refused},
		{name: "two accounts both refuse", count: 2, order: []int{0, 1}, facts: []ExecutionFailureFact{refused, refused}, want: refused},
		{name: "third account is not attempted after two refusals", count: 3, order: []int{0, 1}, facts: []ExecutionFailureFact{refused, refused}, want: refused},
		{name: "second account succeeds and becomes active", count: 2, order: []int{0, 1}, facts: []ExecutionFailureFact{refused, ""}},
		{name: "exact account disables failover", count: 2, order: []int{0}, facts: []ExecutionFailureFact{refused}, want: refused, exact: true},
		{name: "inactive second account is not attempted", count: 2, order: []int{0}, facts: []ExecutionFailureFact{refused}, want: refused, second: "inactive"},
		{name: "locked second account is not attempted", count: 2, order: []int{0}, facts: []ExecutionFailureFact{refused}, want: refused, second: "locked"},
		{name: "refusal survives later real limit", count: 2, order: []int{0, 1}, facts: []ExecutionFailureFact{refused, limited}, want: refused},
		{name: "transient retry and third account success survive first refusal", count: 3, order: []int{0, 1, 1, 2}, facts: []ExecutionFailureFact{refused, transient, transient, ""}, waits: 1},
		{name: "transient does not consume second refusal allowance", count: 3, order: []int{0, 1, 1, 2}, facts: []ExecutionFailureFact{refused, transient, transient, refused}, want: refused, waits: 1},
		{name: "last transient survives later limit", count: 3, order: []int{0, 1, 1, 2}, facts: []ExecutionFailureFact{refused, transient, transient, limited}, want: transient, waits: 1},
		{name: "real limit before refusal still locks only its account", count: 2, order: []int{0, 1}, facts: []ExecutionFailureFact{limited, refused}, want: refused},
		{name: "entitlement between refusals preserves refusal count", count: 3, order: []int{0, 1, 2}, facts: []ExecutionFailureFact{refused, entitlement, refused}, want: refused},
		{name: "terminal permission after refusal stays terminal", count: 3, order: []int{0, 1}, facts: []ExecutionFailureFact{refused, ExecutionFailurePermissionDenied}, want: ExecutionFailurePermissionDenied},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newRuntimeChatFixture(t, nil)
			all := []accounts.Account{f.accountA, f.accountB, runtimeAccount(t, "runtime-account-c", runtimeChatTime())}
			f.available = append([]accounts.Account(nil), all[:test.count]...)
			f.accessor.byAccount[all[2].ID] = runtimeServingVariants(t, f.variantA)
			locked := make(map[int]bool)
			excluded := make(map[int]bool)
			if test.second == "inactive" {
				f.available[1].ManualInactive = true
			}
			if test.second == "locked" {
				reset := runtimeChatTime().Add(37 * time.Hour)
				candidate := runtimeResolve(t, f)[1]
				f.routing.ApplyFailure(candidate, corerouter.ExecutionFailureRateLimited, &reset, false, []accounts.AccountID{all[1].ID})
				locked[1] = true
			}
			executor := &runtimeChatExecutor{}
			var calls []accounts.AccountID
			for i, index := range test.order {
				step := runtimeChatStep{accountID: all[index].ID}
				fact := test.facts[i]
				if fact == "" {
					step.events = []ExecutionEvent{runtimeContentEvent(t, "success"), runtimeFinishEvent(t)}
				} else if fact == transient {
					step.failure = recoveryFailure(t, ExecutionRecoveryTransient, nil)
				} else {
					step.failure = runtimeFailure(t, fact)
				}
				locked[index] = locked[index] || fact == limited
				excluded[index] = excluded[index] || fact == entitlement
				executor.steps = append(executor.steps, step)
				calls = append(calls, step.accountID)
			}
			useCase := runtimeChatUseCase(t, f.routing, executor)
			useCase.jitter = func() time.Duration { return 250 * time.Millisecond }
			waits := 0
			useCase.wait = func(context.Context, time.Duration) error { waits++; return nil }
			request := f.request
			if test.exact {
				request = runtimeRequest(t, f.variantA, &all[0].ID)
			}
			failure := useCase.Execute(t.Context(), request, f.available, f.accessor, func(ExecutionEvent) error { return nil })
			if test.want == "" {
				if failure.present || failure.Validate() != nil {
					t.Fatalf("success returned %v", failure.fact)
				}
				if runtimeResolve(t, f)[0].Account().ID != calls[len(calls)-1] {
					t.Fatal("success did not select its account")
				}
			} else {
				assertRuntimeFailure(t, failure, test.want)
			}
			assertRuntimeCalls(t, executor, calls...)
			if waits != test.waits {
				t.Fatalf("unexpected retry waits=%d", waits)
			}
			for index, account := range f.available {
				if account.ManualInactive {
					continue
				}
				_, err := f.routing.ResolveAfterFailure(mustRefusalOffering(t, f), []accounts.Account{account}, f.accessor, true)
				var resolution *corerouter.ResolutionError
				if locked[index] {
					kind := corerouter.ResolutionUnknownReset
					if test.second == "locked" && index == 1 {
						kind = corerouter.ResolutionAllLimited
					}
					if !errors.As(err, &resolution) || resolution.Kind != kind {
						t.Fatalf("real limit lost model lock: %v", err)
					}
				} else if excluded[index] {
					if !errors.As(err, &resolution) || resolution.Kind != corerouter.ResolutionModelNotEntitled {
						t.Fatalf("entitlement exclusion lost: %v", err)
					}
				} else if err != nil {
					t.Fatalf("lockless outcome changed eligibility: %v", err)
				}
			}
			for _, count := range useCase.ExecutionObservations().Counts {
				if count.Fact == ExecutionObservationFact(refused) {
					t.Fatal("refusal extended observations")
				}
			}
		})
	}
}

func mustRefusalOffering(t *testing.T, f runtimeChatFixture) corerouter.OfferingKey {
	t.Helper()
	key, err := corerouter.NewOfferingKey(f.request.Model().ProviderID(), f.variantA.ProviderModelID())
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func TestUnexplainedRefusalCountResetsForEachRequestAndLeavesAccountsOpen(t *testing.T) {
	f := newRuntimeChatFixture(t, nil)
	executor := &runtimeChatExecutor{}
	for range 2 {
		for _, account := range []accounts.Account{f.accountA, f.accountB} {
			executor.steps = append(executor.steps, runtimeChatStep{accountID: account.ID, failure: runtimeFailure(t, ExecutionFailureUpstreamRefused)})
		}
	}
	useCase := runtimeChatUseCase(t, f.routing, executor)
	for range 2 {
		failure := useCase.Execute(t.Context(), f.request, f.available, f.accessor, func(ExecutionEvent) error { return nil })
		assertRuntimeFailure(t, failure, ExecutionFailureUpstreamRefused)
	}
	assertRuntimeCalls(t, executor, f.accountA.ID, f.accountB.ID, f.accountA.ID, f.accountB.ID)
	if len(useCase.ExecutionObservations().Counts) != 0 {
		t.Fatal("refusal counted as failover")
	}
}

func TestUnexplainedProbeRefusalIsTerminalAndKeepsHourlyPermissionUsed(t *testing.T) {
	f := newRuntimeChatFixture(t, nil)
	now := runtimeChatTime()
	f.routing, _ = corerouter.NewRouter(func() time.Time { return now })
	candidate := runtimeResolve(t, f)[0]
	reset := now.Add(37 * time.Hour)
	f.routing.ApplyFailure(candidate, corerouter.ExecutionFailureRateLimited, &reset, false, []accounts.AccountID{f.accountA.ID})
	request := runtimeRequest(t, f.variantA, &f.accountA.ID)
	now = now.Add(time.Hour)
	executor := &runtimeChatExecutor{steps: []runtimeChatStep{{accountID: f.accountA.ID, failure: runtimeFailure(t, ExecutionFailureUpstreamRefused)}}}
	useCase := runtimeChatUseCase(t, f.routing, executor)
	failure := useCase.Execute(t.Context(), request, f.available, f.accessor, func(ExecutionEvent) error { return nil })
	assertRuntimeFailure(t, failure, ExecutionFailureUpstreamRefused)
	failure = useCase.Execute(t.Context(), request, f.available, f.accessor, func(ExecutionEvent) error { return nil })
	assertRuntimeFailure(t, failure, ExecutionFailureRateLimited)
	until, present := failure.Reset()
	if !present || !until.Equal(reset.Add(time.Minute)) {
		t.Fatal("refusal changed existing probe lock")
	}
	assertRuntimeCalls(t, executor, f.accountA.ID)
}

func TestUnexplainedRefusalWithFailoverDisabledStopsWithoutChangingEligibility(t *testing.T) {
	f := newRuntimeChatFixture(t, nil)
	candidate := runtimeResolve(t, f)[0]
	useCase := runtimeChatUseCase(t, f.routing, &runtimeChatExecutor{})
	state := chatExecutionState{attempted: []accounts.AccountID{candidate.Account().ID}}
	failure, done := useCase.applyCandidateOutcome(candidate, runtimeFailure(t, ExecutionFailureUpstreamRefused), false, false, &state)
	assertRuntimeFailure(t, failure, ExecutionFailureUpstreamRefused)
	if !done || state.refusalCount != 1 || len(runtimeResolve(t, f)) != 2 {
		t.Fatal("disabled failover did not stop at first refusal")
	}
}

func TestUnexplainedRefusalAfterAnyFirstEventCannotFailOver(t *testing.T) {
	name, _ := ParseToolName("lookup")
	args, _ := NewToolArguments([]byte(`{}`))
	call, _ := NewToolCall("refusal-call", name, args)
	tool, _ := NewExecutionToolCallEvent(call)
	for _, event := range []ExecutionEvent{runtimeContentEvent(t, "partial"), tool, NewExecutionUsageEvent(NewExecutionUsage(1, 0)), runtimeFinishEvent(t)} {
		t.Run(string(event.Kind()), func(t *testing.T) {
			f := newRuntimeChatFixture(t, nil)
			executor := &runtimeChatExecutor{steps: []runtimeChatStep{{accountID: f.accountA.ID, events: []ExecutionEvent{event}, failure: runtimeFailure(t, ExecutionFailureUpstreamRefused)}}}
			useCase := runtimeChatUseCase(t, f.routing, executor)
			failure := useCase.Execute(t.Context(), f.request, f.available, f.accessor, func(ExecutionEvent) error { return nil })
			assertRuntimeFailure(t, failure, ExecutionFailureResponseStarted)
			assertRuntimeCalls(t, executor, f.accountA.ID)
			if runtimeResolve(t, f)[0].Account().ID != f.accountA.ID {
				t.Fatal("post-event refusal changed routing")
			}
		})
	}
}

func TestUnexplainedRefusalCannotOverrideCallerCancellation(t *testing.T) {
	f := newRuntimeChatFixture(t, nil)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	executor := &runtimeChatExecutor{steps: []runtimeChatStep{{accountID: f.accountA.ID, failure: runtimeFailure(t, ExecutionFailureUpstreamRefused), beforeReturn: cancel}}}
	useCase := runtimeChatUseCase(t, f.routing, executor)
	failure := useCase.Execute(ctx, f.request, f.available, f.accessor, func(ExecutionEvent) error { return nil })
	assertRuntimeFailure(t, failure, ExecutionFailureCancellation)
	assertRuntimeCalls(t, executor, f.accountA.ID)
}

func TestUnexplainedRefusalDoesNotExtendObservationSchema(t *testing.T) {
	for _, test := range []struct {
		kind  ExecutionObservationKind
		stage ExecutionObservationStage
	}{
		{ExecutionObservationInternalFailure, ExecutionObservationExecutionHTTPFailure},
		{ExecutionObservationFailover, ExecutionObservationObserved},
		{ExecutionObservationFailureClass, ExecutionObservationObserved},
	} {
		count := ExecutionObservationCount{Kind: test.kind, Fact: ExecutionObservationFact(ExecutionFailureUpstreamRefused), Stage: test.stage, Count: 1}
		if count.Validate() == nil {
			t.Fatal("new failure fact extended observation schema")
		}
	}
}

type concurrentRefusalExecutor struct {
	mu      sync.Mutex
	first   accounts.AccountID
	entered chan struct{}
	release chan struct{}
	calls   map[accounts.AccountID]int
}

func (executor *concurrentRefusalExecutor) Execute(_ context.Context, account accounts.Account, _ ExecutionRequest, _ ExecutionEventConsumer) ExecutionFailure {
	executor.mu.Lock()
	executor.calls[account.ID]++
	executor.mu.Unlock()
	if account.ID == executor.first {
		executor.entered <- struct{}{}
		<-executor.release
	}
	return executionFailure(ExecutionFailureUpstreamRefused)
}

func TestConcurrentRequestsKeepIndependentUnexplainedRefusalBudgets(t *testing.T) {
	f := newRuntimeChatFixture(t, nil)
	const callers = 8
	executor := &concurrentRefusalExecutor{first: f.accountA.ID, entered: make(chan struct{}, callers), release: make(chan struct{}), calls: make(map[accounts.AccountID]int)}
	useCase := runtimeChatUseCase(t, f.routing, executor)
	results := make(chan ExecutionFailure, callers)
	for range callers {
		go func() {
			results <- useCase.Execute(t.Context(), f.request, f.available, f.accessor, func(ExecutionEvent) error { return nil })
		}()
	}
	for range callers {
		<-executor.entered
	}
	close(executor.release)
	for range callers {
		assertRuntimeFailure(t, <-results, ExecutionFailureUpstreamRefused)
	}
	if executor.calls[f.accountA.ID] != callers || executor.calls[f.accountB.ID] != callers {
		t.Fatalf("request-local budgets changed attempts: %v", executor.calls)
	}
}
