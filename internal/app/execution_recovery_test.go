package app

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/abenzerps/w8ro/internal/core/accounts"
)

func recoveryFailure(t *testing.T, class ExecutionRecoveryClass, delay *time.Duration) ExecutionFailure {
	t.Helper()
	failure, err := NewRecoverableExecutionFailure(class, delay, runtimeChatTime())
	if err != nil {
		t.Fatal(err)
	}
	return failure
}

func TestExecutionRecoveryMetadataIsClosed(t *testing.T) {
	delay := time.Second
	for _, class := range []ExecutionRecoveryClass{ExecutionRecoveryTransient, ExecutionRecoveryCapacity, ExecutionRecoveryAuthRefresh} {
		failure := recoveryFailure(t, class, nil)
		if failure.Validate() != nil || failure.RecoveryClass() != class {
			t.Fatal("invalid recovery")
		}
		failure.fact = ExecutionFailureAmbiguousTransport
		if failure.Validate() == nil {
			t.Fatal("cross-pair accepted")
		}
	}
	for _, class := range []ExecutionRecoveryClass{ExecutionRecoveryNone, ExecutionRecoveryTransient, ExecutionRecoveryAuthRefresh, 99} {
		if _, err := NewRecoverableExecutionFailure(class, &delay, runtimeChatTime()); err == nil {
			t.Fatal("invalid delay/class accepted")
		}
	}
	for _, delay := range []time.Duration{-1, 25 * time.Hour} {
		if _, err := NewRecoverableExecutionFailure(ExecutionRecoveryCapacity, &delay, runtimeChatTime()); err == nil {
			t.Fatal("invalid delay accepted")
		}
	}
}

func TestChatRetrySuccessHasNoFailoverAndExactAccountRecovers(t *testing.T) {
	for _, class := range []ExecutionRecoveryClass{ExecutionRecoveryTransient, ExecutionRecoveryCapacity, ExecutionRecoveryAuthRefresh} {
		for _, exact := range []bool{false, true} {
			fixture := newRuntimeChatFixture(t, nil)
			request := fixture.request
			if exact {
				request = runtimeRequest(t, fixture.variantA, &fixture.accountA.ID)
			}
			executor := &runtimeChatExecutor{steps: []runtimeChatStep{
				{accountID: fixture.accountA.ID, failure: recoveryFailure(t, class, nil)},
				{accountID: fixture.accountA.ID, events: []ExecutionEvent{runtimeFinishEvent(t)}},
			}}
			useCase := runtimeChatUseCase(t, fixture.routing, executor)
			var delays []time.Duration
			useCase.jitter = func() time.Duration { return 1500 * time.Millisecond }
			useCase.wait = func(_ context.Context, d time.Duration) error { delays = append(delays, d); return nil }
			failure := useCase.Execute(t.Context(), request, fixture.available, fixture.accessor, func(ExecutionEvent) error { return nil })
			if _, failed := failure.Fact(); failed {
				t.Fatal("retry failed")
			}
			assertRuntimeCalls(t, executor, fixture.accountA.ID, fixture.accountA.ID)
			if len(delays) != 1 || len(useCase.failoverSnapshot()) != 1 || useCase.failoverSnapshot()[0].Kind != ExecutionObservationRetry {
				t.Fatal("retry counted as failover")
			}
			if class == ExecutionRecoveryAuthRefresh && !executor.requests[1].CredentialRetryUsed() {
				t.Fatal("auth retry state lost")
			}
		}
	}
}

func TestChatRetryRightsDoNotResetWhenFailureClassChanges(t *testing.T) {
	fixture := newRuntimeChatFixture(t, nil)
	executor := &runtimeChatExecutor{steps: []runtimeChatStep{
		{accountID: fixture.accountA.ID, failure: recoveryFailure(t, ExecutionRecoveryTransient, nil)},
		{accountID: fixture.accountA.ID, failure: recoveryFailure(t, ExecutionRecoveryAuthRefresh, nil)},
		{accountID: fixture.accountA.ID, failure: recoveryFailure(t, ExecutionRecoveryCapacity, nil)},
		{accountID: fixture.accountB.ID, events: []ExecutionEvent{runtimeFinishEvent(t)}},
	}}
	useCase := runtimeChatUseCase(t, fixture.routing, executor)
	useCase.wait = func(context.Context, time.Duration) error { return nil }
	failure := useCase.Execute(t.Context(), fixture.request, fixture.available, fixture.accessor, func(ExecutionEvent) error { return nil })
	if _, failed := failure.Fact(); failed {
		t.Fatal("failover failed")
	}
	assertRuntimeCalls(t, executor, fixture.accountA.ID, fixture.accountA.ID, fixture.accountA.ID, fixture.accountB.ID)
	counts := useCase.failoverSnapshot()
	if len(counts) != 3 {
		t.Fatalf("retry/failover counts=%v", counts)
	}
	for _, count := range counts {
		if count.Count != 1 {
			t.Fatal("duplicate retry/failover")
		}
	}
	// Neither transient nor capacity put this account into cooldown.
	request := runtimeRequest(t, fixture.variantA, &fixture.accountA.ID)
	executor.steps = append(executor.steps, runtimeChatStep{accountID: fixture.accountA.ID, events: []ExecutionEvent{runtimeFinishEvent(t)}})
	if failure = useCase.Execute(t.Context(), request, fixture.available, fixture.accessor, func(ExecutionEvent) error { return nil }); failure.present {
		t.Fatal("capacity cooled account")
	}
}

func TestChatCapacityDelayAndRequestWaitBudget(t *testing.T) {
	for _, hint := range []time.Duration{0, time.Second, 2 * time.Second, 2*time.Second + 1, 24 * time.Hour} {
		fixture := newRuntimeChatFixture(t, nil)
		executor := &runtimeChatExecutor{}
		wantWaits := 0
		var total time.Duration
		for index := 0; index < 4; index++ {
			account := fixture.accountA
			if index > 0 {
				account = runtimeAccount(t, string(rune('c'+index)), fixture.accountA.CreatedAt.Time().Add(time.Duration(index)*time.Second))
			}
			fixture.available = append(fixture.available, account)
			fixture.accessor.byAccount[account.ID] = runtimeServingVariants(t, fixture.variantA)
			executor.steps = append(executor.steps, runtimeChatStep{accountID: account.ID, failure: recoveryFailure(t, ExecutionRecoveryCapacity, &hint)})
			if hint <= 2*time.Second && total+hint <= 5*time.Second {
				wantWaits++
				total += hint
				executor.steps = append(executor.steps, runtimeChatStep{accountID: account.ID, failure: recoveryFailure(t, ExecutionRecoveryCapacity, &hint)})
			}
		}
		// Omit the fixture's unrelated second account and duplicate first account.
		fixture.available = append([]accounts.Account{fixture.accountA}, fixture.available[len(fixture.available)-3:]...)
		useCase := runtimeChatUseCase(t, fixture.routing, executor)
		var waited time.Duration
		waits := 0
		useCase.wait = func(_ context.Context, d time.Duration) error { waited += d; waits++; return nil }
		failure := useCase.Execute(t.Context(), fixture.request, fixture.available, fixture.accessor, func(ExecutionEvent) error { return nil })
		if failure.fact != ExecutionFailureDefinitivePreExecutionUnavailable || waited != total || waited > 5*time.Second || waits != wantWaits || len(executor.calls) != len(executor.steps) {
			t.Fatalf("delay=%v waited=%v waits=%d calls=%d/%d", hint, waited, waits, len(executor.calls), len(executor.steps))
		}
	}
}

func TestChatFirstEventNeverRetriesRecoveryFailure(t *testing.T) {
	for _, class := range []ExecutionRecoveryClass{ExecutionRecoveryTransient, ExecutionRecoveryCapacity, ExecutionRecoveryAuthRefresh} {
		fixture := newRuntimeChatFixture(t, nil)
		executor := &runtimeChatExecutor{steps: []runtimeChatStep{{accountID: fixture.accountA.ID, events: []ExecutionEvent{NewExecutionUsageEvent(NewExecutionUsage(1, 0))}, failure: recoveryFailure(t, class, nil)}}}
		useCase := runtimeChatUseCase(t, fixture.routing, executor)
		useCase.wait = func(context.Context, time.Duration) error { t.Fatal("wait after event"); return nil }
		failure := useCase.Execute(t.Context(), fixture.request, fixture.available, fixture.accessor, func(ExecutionEvent) error { return nil })
		assertRuntimeFailure(t, failure, ExecutionFailureResponseStarted)
		assertRuntimeCalls(t, executor, fixture.accountA.ID)
	}
}

func TestRetryWaitCancellationStopsImmediately(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- waitExecutionRetry(ctx, time.Hour) }()
		synctest.Wait()
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	})
}
