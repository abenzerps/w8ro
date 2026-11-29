package app

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/core/models"
	corerouter "github.com/abenzerps/w8ro/internal/core/router"
)

func runtimeChatTime() time.Time {
	return time.Date(2026, 7, 27, 10, 0, 0, 0, time.UTC)
}

type runtimeChatAccessor struct {
	host      models.HostModelID
	byAccount map[accounts.AccountID]models.ServingVariants
}

func (accessor *runtimeChatAccessor) HostModelID() models.HostModelID { return accessor.host }

func (accessor *runtimeChatAccessor) Variants(accountID accounts.AccountID) models.ServingVariants {
	return accessor.byAccount[accountID]
}

type runtimeChatStep struct {
	accountID           accounts.AccountID
	events              []ExecutionEvent
	failure             ExecutionFailure
	beforeReturn        func()
	ignoreConsumerError bool
}

type runtimeChatExecutor struct {
	steps    []runtimeChatStep
	calls    []accounts.AccountID
	requests []ExecutionRequest
}

func (executor *runtimeChatExecutor) Execute(
	_ context.Context,
	account accounts.Account,
	request ExecutionRequest,
	consumer ExecutionEventConsumer,
) ExecutionFailure {
	index := len(executor.calls)
	executor.calls = append(executor.calls, account.ID)
	executor.requests = append(executor.requests, request)
	if index >= len(executor.steps) || executor.steps[index].accountID != account.ID {
		return executionFailure(ExecutionFailureInvalidRequest)
	}
	step := executor.steps[index]
	for _, event := range step.events {
		if err := consumer(event); err != nil && !step.ignoreConsumerError {
			return executionFailure(ExecutionFailureResponseStarted)
		}
	}
	if step.beforeReturn != nil {
		step.beforeReturn()
	}
	return step.failure
}

type runtimeChatFixture struct {
	routing   *corerouter.Router
	accessor  *runtimeChatAccessor
	available []accounts.Account
	accountA  accounts.Account
	accountB  accounts.Account
	variantA  models.ServingVariant
	variantB  models.ServingVariant
	request   ExecutionRequest
}

func TestChatExecutionSuccessForwardsOrderedEvents(t *testing.T) {
	fixture := newRuntimeChatFixture(t, nil)
	events := []ExecutionEvent{
		runtimeContentEvent(t, "first"),
		NewExecutionUsageEvent(NewExecutionUsage(7, 3)),
		runtimeFinishEvent(t),
	}
	executor := &runtimeChatExecutor{steps: []runtimeChatStep{{
		accountID: fixture.accountA.ID,
		events:    events,
		failure:   NoExecutionFailure(),
	}}}
	useCase := runtimeChatUseCase(t, fixture.routing, executor)

	var got []ExecutionEventKind
	failure := useCase.Execute(
		t.Context(),
		fixture.request,
		fixture.available,
		fixture.accessor,
		func(event ExecutionEvent) error {
			got = append(got, event.Kind())
			return nil
		},
	)
	if _, present := failure.Fact(); present || failure.Validate() != nil {
		t.Fatalf("success failure = %#v", failure)
	}
	want := []ExecutionEventKind{ExecutionEventContent, ExecutionEventUsage, ExecutionEventFinish}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("event order = %v, want %v", got, want)
	}
	assertRuntimeCalls(t, executor, fixture.accountA.ID)
	if gotVariant := executor.requests[0].Model().Variant(); !gotVariant.Equal(fixture.variantA) {
		t.Fatal("first candidate request did not carry its exact catalog variant")
	}
}

func TestChatExecutionToolCallCarriesProducingAccountOrigin(t *testing.T) {
	fixture := newRuntimeChatFixture(t, nil)
	name, _ := ParseToolName("lookup")
	arguments, _ := NewToolArguments([]byte(`{"city":"Istanbul"}`))
	call, _ := NewToolCall("runtime-call", name, arguments)
	toolEvent, _ := NewExecutionToolCallEvent(call)
	executor := &runtimeChatExecutor{steps: []runtimeChatStep{{
		accountID: fixture.accountA.ID,
		events: []ExecutionEvent{
			toolEvent,
			runtimeFinishEvent(t),
		},
		failure: NoExecutionFailure(),
	}}}
	useCase := runtimeChatUseCase(t, fixture.routing, executor)

	var origins []accounts.AccountID
	failure := useCase.Execute(
		t.Context(),
		fixture.request,
		fixture.available,
		fixture.accessor,
		func(event ExecutionEvent) error {
			origin, present := event.SourceAccount()
			if event.Kind() == ExecutionEventToolCall {
				if !present {
					t.Fatal("forwarded tool call omitted source account")
				}
				origins = append(origins, origin)
			} else if present || origin != (accounts.AccountID{}) {
				t.Fatal("non-tool event carried source account")
			}
			return nil
		},
	)
	if _, present := failure.Fact(); present || len(origins) != 1 ||
		origins[0] != fixture.accountA.ID {
		t.Fatalf("tool origin result = %#v/%v", failure, origins)
	}

	other := fixture.accountB.ID
	spoofed, err := WithExecutionEventSourceAccount(toolEvent, other)
	if err != nil {
		t.Fatal(err)
	}
	executor = &runtimeChatExecutor{steps: []runtimeChatStep{{
		accountID: fixture.accountA.ID,
		events:    []ExecutionEvent{spoofed},
	}}}
	useCase = runtimeChatUseCase(t, fixture.routing, executor)
	failure = useCase.Execute(
		t.Context(),
		fixture.request,
		fixture.available,
		fixture.accessor,
		func(ExecutionEvent) error { return nil },
	)
	assertRuntimeFailure(t, failure, ExecutionFailureInvalidRequest)
}

func TestChatExecutionNonFailoverFailuresStopAfterFirstCandidate(t *testing.T) {
	for _, fact := range []ExecutionFailureFact{
		ExecutionFailureCompatibilityUpdateRequired,
		ExecutionFailureClientUpdateRequired,
		ExecutionFailureInvalidRequest,
		ExecutionFailurePermissionDenied,
		ExecutionFailureResponseStarted,
		ExecutionFailureCancellation,
	} {
		t.Run(string(fact), func(t *testing.T) {
			fixture := newRuntimeChatFixture(t, nil)
			executor := &runtimeChatExecutor{steps: []runtimeChatStep{{
				accountID: fixture.accountA.ID,
				failure:   runtimeFailure(t, fact),
			}}}
			useCase := runtimeChatUseCase(t, fixture.routing, executor)

			failure := useCase.Execute(
				t.Context(),
				fixture.request,
				fixture.available,
				fixture.accessor,
				func(ExecutionEvent) error { return nil },
			)
			assertRuntimeFailure(t, failure, fact)
			assertRuntimeCalls(t, executor, fixture.accountA.ID)
			if clientUpdateFailure(fact) {
				candidates := runtimeResolve(t, fixture)
				if len(candidates) != 2 || candidates[0].Account().ID != fixture.accountA.ID {
					t.Fatal("client rejection changed routing eligibility")
				}
			}
		})
	}
}

func TestChatExecutionClientUpdateAfterFirstEventIsResponseStarted(t *testing.T) {
	fixture := newRuntimeChatFixture(t, nil)
	executor := &runtimeChatExecutor{steps: []runtimeChatStep{{
		accountID: fixture.accountA.ID,
		events:    []ExecutionEvent{runtimeContentEvent(t, "partial")},
		failure:   runtimeFailure(t, ExecutionFailureClientUpdateRequired),
	}}}
	useCase := runtimeChatUseCase(t, fixture.routing, executor)
	failure := useCase.Execute(t.Context(), fixture.request, fixture.available, fixture.accessor,
		func(ExecutionEvent) error { return nil })
	assertRuntimeFailure(t, failure, ExecutionFailureResponseStarted)
	assertRuntimeCalls(t, executor, fixture.accountA.ID)
}

func TestChatExecutionAllowlistedFailuresFailOverThenApplySuccess(t *testing.T) {
	for _, fact := range []ExecutionFailureFact{
		ExecutionFailureUpstreamRefused,
		ExecutionFailureModelNotEntitled,
		ExecutionFailureAccountRestricted,
		ExecutionFailureRateLimited,
		ExecutionFailureDefinitiveAuthRejection,
		ExecutionFailureDefinitivePreExecutionUnavailable,
	} {
		t.Run(string(fact), func(t *testing.T) {
			fixture := newRuntimeChatFixture(t, nil)
			executor := &runtimeChatExecutor{steps: []runtimeChatStep{
				{accountID: fixture.accountA.ID, failure: runtimeFailure(t, fact)},
				{
					accountID: fixture.accountB.ID,
					events:    []ExecutionEvent{runtimeContentEvent(t, "from-b"), runtimeFinishEvent(t)},
					failure:   NoExecutionFailure(),
				},
			}}
			useCase := runtimeChatUseCase(t, fixture.routing, executor)

			var content []string
			failure := useCase.Execute(
				t.Context(),
				fixture.request,
				fixture.available,
				fixture.accessor,
				func(event ExecutionEvent) error {
					if text, ok := event.Content(); ok {
						content = append(content, text)
					}
					return nil
				},
			)
			if _, present := failure.Fact(); present {
				t.Fatalf("failover success returned failure %v", failure)
			}
			assertRuntimeCalls(t, executor, fixture.accountA.ID, fixture.accountB.ID)
			if fmt.Sprint(content) != fmt.Sprint([]string{"from-b"}) {
				t.Fatalf("forwarded content = %v, want only second-attempt content", content)
			}
			if gotVariant := executor.requests[1].Model().Variant(); !gotVariant.Equal(fixture.variantB) {
				t.Fatal("failover request did not carry the producing candidate variant")
			}
			candidates := runtimeResolve(t, fixture)
			if candidates[0].Account().ID != fixture.accountB.ID {
				t.Fatal("ApplySuccess did not make the producing account active")
			}
		})
	}
}

func TestChatExecutionFailoverObservationCountsReason(t *testing.T) {
	fixture := newRuntimeChatFixture(t, nil)
	executor := &runtimeChatExecutor{steps: []runtimeChatStep{
		{accountID: fixture.accountA.ID, failure: runtimeFailure(t, ExecutionFailureRateLimited)},
		{
			accountID: fixture.accountB.ID,
			events:    []ExecutionEvent{runtimeContentEvent(t, "from-b"), runtimeFinishEvent(t)},
			failure:   NoExecutionFailure(),
		},
	}}
	useCase := runtimeChatUseCase(t, fixture.routing, executor)
	failure := useCase.Execute(
		t.Context(),
		fixture.request,
		fixture.available,
		fixture.accessor,
		func(ExecutionEvent) error { return nil },
	)
	if _, present := failure.Fact(); present {
		t.Fatalf("failover success returned failure %v", failure)
	}
	snapshot := useCase.ExecutionObservations()
	if err := snapshot.Validate(); err != nil {
		t.Fatalf("execution observations invalid: %v", err)
	}
	if len(snapshot.Counts) != 1 {
		t.Fatalf("failover observation counts = %+v, want one tuple", snapshot.Counts)
	}
	count := snapshot.Counts[0]
	if count.Kind != ExecutionObservationFailover ||
		count.Fact != ExecutionObservationFact(ExecutionFailureRateLimited) ||
		count.Stage != ExecutionObservationObserved ||
		count.Count != 1 {
		t.Fatalf("failover observation = %+v", count)
	}
}

func TestChatExecutionFailoverObservationsConcurrentSnapshot(t *testing.T) {
	fixture := newRuntimeChatFixture(t, nil)
	useCase := runtimeChatUseCase(t, fixture.routing, &runtimeChatExecutor{})
	const writers, readers, iterations = 8, 8, 1000
	var wait sync.WaitGroup
	for range writers {
		wait.Add(1)
		go func() {
			defer wait.Done()
			for range iterations {
				useCase.recordFailover(ExecutionFailureRateLimited)
			}
		}()
	}
	for range readers {
		wait.Add(1)
		go func() {
			defer wait.Done()
			for range iterations {
				_ = useCase.failoverSnapshot()
			}
		}()
	}
	wait.Wait()
	snapshot := useCase.ExecutionObservations()
	if err := snapshot.Validate(); err != nil {
		t.Fatalf("execution observations invalid: %v", err)
	}
	if len(snapshot.Counts) != 1 ||
		snapshot.Counts[0].Kind != ExecutionObservationFailover ||
		snapshot.Counts[0].Fact != ExecutionObservationFact(ExecutionFailureRateLimited) ||
		snapshot.Counts[0].Count != writers*iterations {
		t.Fatalf("concurrent failover observations = %+v", snapshot.Counts)
	}
}

func TestChatExecutionFirstEventClosesFailover(t *testing.T) {
	fixture := newRuntimeChatFixture(t, nil)
	executor := &runtimeChatExecutor{steps: []runtimeChatStep{{
		accountID: fixture.accountA.ID,
		events:    []ExecutionEvent{runtimeContentEvent(t, "partial")},
		failure:   runtimeFailure(t, ExecutionFailureRateLimited),
	}}}
	useCase := runtimeChatUseCase(t, fixture.routing, executor)

	var content []string
	failure := useCase.Execute(
		t.Context(),
		fixture.request,
		fixture.available,
		fixture.accessor,
		func(event ExecutionEvent) error {
			text, _ := event.Content()
			content = append(content, text)
			return nil
		},
	)
	assertRuntimeFailure(t, failure, ExecutionFailureResponseStarted)
	assertRuntimeCalls(t, executor, fixture.accountA.ID)
	if fmt.Sprint(content) != fmt.Sprint([]string{"partial"}) {
		t.Fatalf("event was lost or re-emitted: %v", content)
	}
	if candidates := runtimeResolve(t, fixture); candidates[0].Account().ID != fixture.accountA.ID {
		t.Fatal("post-event rate limit applied cooldown despite response_started boundary")
	}
}

func TestChatExecutionExactAccountNeverIteratesAnotherCandidate(t *testing.T) {
	exactFixture := newRuntimeChatFixture(t, nil)
	exactID := exactFixture.accountB.ID
	exactFixture.request = runtimeRequest(t, exactFixture.variantA, &exactID)
	executor := &runtimeChatExecutor{steps: []runtimeChatStep{{
		accountID: exactFixture.accountB.ID,
		failure:   runtimeFailure(t, ExecutionFailureDefinitiveAuthRejection),
	}}}
	useCase := runtimeChatUseCase(t, exactFixture.routing, executor)

	failure := useCase.Execute(
		t.Context(),
		exactFixture.request,
		exactFixture.available,
		exactFixture.accessor,
		func(ExecutionEvent) error { return nil },
	)
	assertRuntimeFailure(t, failure, ExecutionFailureDefinitiveAuthRejection)
	assertRuntimeCalls(t, executor, exactFixture.accountB.ID)
	if exact, present := executor.requests[0].ExactAccountConstraint(); !present || exact != exactID {
		t.Fatal("candidate request lost the exact-account constraint")
	}
}

func TestChatExecutionCancellationAtEntryAndBetweenAttempts(t *testing.T) {
	t.Run("entry", func(t *testing.T) {
		fixture := newRuntimeChatFixture(t, nil)
		executor := &runtimeChatExecutor{}
		useCase := runtimeChatUseCase(t, fixture.routing, executor)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		failure := useCase.Execute(
			ctx,
			fixture.request,
			fixture.available,
			fixture.accessor,
			func(ExecutionEvent) error { return nil },
		)
		assertRuntimeFailure(t, failure, ExecutionFailureCancellation)
		assertRuntimeCalls(t, executor)
	})

	t.Run("between attempts", func(t *testing.T) {
		fixture := newRuntimeChatFixture(t, nil)
		ctx, cancel := context.WithCancel(t.Context())
		executor := &runtimeChatExecutor{steps: []runtimeChatStep{{
			accountID:    fixture.accountA.ID,
			failure:      runtimeFailure(t, ExecutionFailureDefinitivePreExecutionUnavailable),
			beforeReturn: cancel,
		}}}
		useCase := runtimeChatUseCase(t, fixture.routing, executor)

		failure := useCase.Execute(
			ctx,
			fixture.request,
			fixture.available,
			fixture.accessor,
			func(ExecutionEvent) error { return nil },
		)
		assertRuntimeFailure(t, failure, ExecutionFailureCancellation)
		assertRuntimeCalls(t, executor, fixture.accountA.ID)
	})
}

func TestChatExecutionConsumerErrorCannotOpenFailover(t *testing.T) {
	fixture := newRuntimeChatFixture(t, nil)
	executor := &runtimeChatExecutor{steps: []runtimeChatStep{{
		accountID:           fixture.accountA.ID,
		events:              []ExecutionEvent{runtimeContentEvent(t, "partial")},
		failure:             runtimeFailure(t, ExecutionFailureRateLimited),
		ignoreConsumerError: true,
	}}}
	useCase := runtimeChatUseCase(t, fixture.routing, executor)

	failure := useCase.Execute(
		t.Context(),
		fixture.request,
		fixture.available,
		fixture.accessor,
		func(ExecutionEvent) error { return errors.New("consumer_stopped") },
	)
	assertRuntimeFailure(t, failure, ExecutionFailureResponseStarted)
	assertRuntimeCalls(t, executor, fixture.accountA.ID)
}

func TestChatExecutionZeroEventSuccessFailsClosed(t *testing.T) {
	fixture := newRuntimeChatFixture(t, nil)
	executor := &runtimeChatExecutor{steps: []runtimeChatStep{{
		accountID: fixture.accountA.ID,
		failure:   NoExecutionFailure(),
	}}}
	useCase := runtimeChatUseCase(t, fixture.routing, executor)

	failure := useCase.Execute(
		t.Context(),
		fixture.request,
		fixture.available,
		fixture.accessor,
		func(ExecutionEvent) error { return nil },
	)
	assertRuntimeFailure(t, failure, ExecutionFailureAmbiguousTransport)
	assertRuntimeCalls(t, executor, fixture.accountA.ID)
}

func TestChatExecutionRateLimitResetRequiresNonZeroExactUTC(t *testing.T) {
	tests := []struct {
		name         string
		reset        time.Time
		wantFact     ExecutionFailureFact
		wantCooldown bool
	}{
		{
			name:         "valid UTC",
			reset:        runtimeChatTime().Add(10 * time.Minute),
			wantFact:     ExecutionFailureRateLimited,
			wantCooldown: true,
		},
		{
			name:     "non-UTC",
			reset:    runtimeChatTime().In(time.FixedZone("UTC", 0)),
			wantFact: ExecutionFailureInvalidRequest,
		},
		{
			name:     "zero",
			reset:    time.Time{},
			wantFact: ExecutionFailureInvalidRequest,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture := newRuntimeChatFixture(t, nil)
			exactID := fixture.accountA.ID
			fixture.request = runtimeRequest(t, fixture.variantA, &exactID)
			malformedOrValid := ExecutionFailure{
				fact:         ExecutionFailureRateLimited,
				present:      true,
				reset:        test.reset,
				resetPresent: true,
			}
			executor := &runtimeChatExecutor{steps: []runtimeChatStep{{
				accountID: fixture.accountA.ID,
				failure:   malformedOrValid,
			}}}
			useCase := runtimeChatUseCase(t, fixture.routing, executor)

			failure := useCase.Execute(
				t.Context(),
				fixture.request,
				fixture.available,
				fixture.accessor,
				func(ExecutionEvent) error { return nil },
			)
			assertRuntimeFailure(t, failure, test.wantFact)

			candidates := runtimeResolve(t, fixture)
			firstID := candidates[0].Account().ID
			if test.wantCooldown && firstID != fixture.accountB.ID {
				t.Fatal("valid UTC reset did not apply the source family cooldown")
			}
			if !test.wantCooldown && firstID != fixture.accountA.ID {
				t.Fatal("invalid reset reached Router.ApplyFailure and applied cooldown")
			}
		})
	}
}

func TestChatExecutionRejectsInvalidDependenciesAndExecutorValues(t *testing.T) {
	fixture := newRuntimeChatFixture(t, nil)
	var nilExecutor *runtimeChatExecutor
	if useCase, err := NewChatExecutionUseCase(fixture.routing, nilExecutor); useCase != nil ||
		!errors.Is(err, ErrChatExecutionUseCaseInvalid) {
		t.Fatalf("typed-nil executor result = (%v, %v)", useCase, err)
	}

	invalidEventExecutor := &runtimeChatExecutor{steps: []runtimeChatStep{{
		accountID: fixture.accountA.ID,
		events:    []ExecutionEvent{{}},
		failure:   runtimeFailure(t, ExecutionFailureRateLimited),
	}}}
	useCase := runtimeChatUseCase(t, fixture.routing, invalidEventExecutor)
	failure := useCase.Execute(
		t.Context(),
		fixture.request,
		fixture.available,
		fixture.accessor,
		func(ExecutionEvent) error { return nil },
	)
	assertRuntimeFailure(t, failure, ExecutionFailureInvalidRequest)
	if candidates := runtimeResolve(t, fixture); candidates[0].Account().ID != fixture.accountA.ID {
		t.Fatal("invalid Executor event mutated Router cooldown state")
	}

	unknownFixture := newRuntimeChatFixture(t, nil)
	unknownExecutor := &runtimeChatExecutor{steps: []runtimeChatStep{{
		accountID: unknownFixture.accountA.ID,
		failure: ExecutionFailure{
			fact: ExecutionFailureFact("retryable"), present: true,
		},
	}}}
	unknownUseCase := runtimeChatUseCase(t, unknownFixture.routing, unknownExecutor)
	unknownFailure := unknownUseCase.Execute(
		t.Context(),
		unknownFixture.request,
		unknownFixture.available,
		unknownFixture.accessor,
		func(ExecutionEvent) error { return nil },
	)
	assertRuntimeFailure(t, unknownFailure, ExecutionFailureInvalidRequest)
	if candidates := runtimeResolve(t, unknownFixture); candidates[0].Account().ID != unknownFixture.accountA.ID {
		t.Fatal("unknown Executor failure mutated Router state")
	}
}

func TestChatExecutionFailureFactMappingIsExhaustive(t *testing.T) {
	facts := []ExecutionFailureFact{
		ExecutionFailureModelNotEntitled,
		ExecutionFailureAccountRestricted,
		ExecutionFailureUpstreamRefused,
		ExecutionFailureRateLimited,
		ExecutionFailureDefinitiveAuthRejection,
		ExecutionFailureDefinitivePreExecutionUnavailable,
		ExecutionFailurePermissionDenied,
		ExecutionFailureInvalidRequest,
		ExecutionFailureUnsupportedModel,
		ExecutionFailureAmbiguousTransport,
		ExecutionFailureResponseStarted,
		ExecutionFailureCancellation,
	}
	for _, fact := range facts {
		routerFact, ok := executionFailureFactToRouter(fact)
		if !ok || routerFact.Validate() != nil {
			t.Fatalf("app fact %q did not map to a valid Router fact", fact)
		}
		roundTrip, present := executionFailureFromRouterFact(routerFact).Fact()
		if !present || roundTrip != fact {
			t.Fatalf("fact round trip = (%q, %v), want %q", roundTrip, present, fact)
		}
	}
	if _, ok := executionFailureFactToRouter(ExecutionFailureFact("retryable")); ok {
		t.Fatal("unknown app failure fact mapped to Router")
	}
	assertRuntimeFailure(
		t,
		executionFailureFromRouterFact(corerouter.ExecutionFailureFact("retryable")),
		ExecutionFailureInvalidRequest,
	)
}

func TestChatExecutionTerminalRateLimitCarriesRouterEffectiveUntil(t *testing.T) {
	fixture := newRuntimeChatFixture(t, nil)
	exactID := fixture.accountA.ID
	fixture.request = runtimeRequest(t, fixture.variantA, &exactID)
	executor := &runtimeChatExecutor{steps: []runtimeChatStep{{
		accountID: fixture.accountA.ID,
		failure: ExecutionFailure{
			fact:    ExecutionFailureRateLimited,
			present: true,
		},
	}}}
	useCase := runtimeChatUseCase(t, fixture.routing, executor)

	failure := useCase.Execute(
		t.Context(),
		fixture.request,
		fixture.available,
		fixture.accessor,
		func(ExecutionEvent) error { return nil },
	)
	fact, present := failure.Fact()
	reset, resetPresent := failure.Reset()
	want := runtimeChatTime().Add(15 * time.Minute)
	if !present || fact != ExecutionFailureRateLimited || failure.Validate() != nil ||
		!resetPresent || !reset.Equal(want) || reset.Location() != time.UTC {
		t.Fatalf(
			"terminal failure = (%q, %v, reset=%v/%v, valid=%v)",
			fact, present, reset, resetPresent, failure.Validate(),
		)
	}
	assertRuntimeCalls(t, executor, fixture.accountA.ID)

	immediate := useCase.Execute(
		t.Context(),
		fixture.request,
		fixture.available,
		fixture.accessor,
		func(ExecutionEvent) error { return nil },
	)
	fact, present = immediate.Fact()
	reset, resetPresent = immediate.Reset()
	if !present || fact != ExecutionFailureRateLimited || !resetPresent ||
		!reset.Equal(want) || immediate.Validate() != nil {
		t.Fatalf("immediate retry failure = (%q, %v, reset=%v/%v)", fact, present, reset, resetPresent)
	}
	assertRuntimeCalls(t, executor, fixture.accountA.ID)
}

func TestChatExecutionKnownResetTerminalFailureCarriesRouterHorizon(t *testing.T) {
	fixture := newRuntimeChatFixture(t, nil)
	exactID := fixture.accountA.ID
	fixture.request = runtimeRequest(t, fixture.variantA, &exactID)
	upstreamReset := runtimeChatTime().Add(10 * time.Minute)
	executor := &runtimeChatExecutor{steps: []runtimeChatStep{{
		accountID: fixture.accountA.ID,
		failure: ExecutionFailure{
			fact:         ExecutionFailureRateLimited,
			present:      true,
			reset:        upstreamReset,
			resetPresent: true,
		},
	}}}
	useCase := runtimeChatUseCase(t, fixture.routing, executor)

	failure := useCase.Execute(
		t.Context(),
		fixture.request,
		fixture.available,
		fixture.accessor,
		func(ExecutionEvent) error { return nil },
	)
	reset, resetPresent := failure.Reset()
	want := upstreamReset.Add(60 * time.Second)
	if !resetPresent || !reset.Equal(want) {
		t.Fatalf("known-reset horizon = %v/%v, want %v", reset, resetPresent, want)
	}
}

func TestChatExecutionMultipleRateLimitedCandidatesUseEarliestEligibility(t *testing.T) {
	fixture := newRuntimeChatFixture(t, nil)
	resetA := runtimeChatTime().Add(20 * time.Minute)
	resetB := runtimeChatTime().Add(5 * time.Minute)
	executor := &runtimeChatExecutor{steps: []runtimeChatStep{
		{
			accountID: fixture.accountA.ID,
			failure: ExecutionFailure{
				fact:         ExecutionFailureRateLimited,
				present:      true,
				reset:        resetA,
				resetPresent: true,
			},
		},
		{
			accountID: fixture.accountB.ID,
			failure: ExecutionFailure{
				fact:         ExecutionFailureRateLimited,
				present:      true,
				reset:        resetB,
				resetPresent: true,
			},
		},
	}}
	useCase := runtimeChatUseCase(t, fixture.routing, executor)

	failure := useCase.Execute(
		t.Context(),
		fixture.request,
		fixture.available,
		fixture.accessor,
		func(ExecutionEvent) error { return nil },
	)
	reset, resetPresent := failure.Reset()
	want := resetB.Add(60 * time.Second)
	if !resetPresent || !reset.Equal(want) {
		t.Fatalf("earliest eligibility = %v/%v, want %v", reset, resetPresent, want)
	}
	assertRuntimeCalls(t, executor, fixture.accountA.ID, fixture.accountB.ID)
}

func TestChatExecutionRateLimitExpiryReopensExecution(t *testing.T) {
	now := runtimeChatTime()
	request := executionRequestFixture(t, true, nil)
	variantA := request.Model().Variant()
	accountA := runtimeAccount(t, "runtime-account-a", now.Add(-2*time.Hour))
	accessor := &runtimeChatAccessor{
		host: variantA.HostModelID(),
		byAccount: map[accounts.AccountID]models.ServingVariants{
			accountA.ID: runtimeServingVariants(t, variantA),
		},
	}
	routing, err := corerouter.NewRouter(func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	exactID := accountA.ID
	exactRequest := runtimeRequest(t, variantA, &exactID)
	executor := &runtimeChatExecutor{steps: []runtimeChatStep{
		{accountID: accountA.ID, failure: runtimeFailure(t, ExecutionFailureRateLimited)},
		{
			accountID: accountA.ID,
			events:    []ExecutionEvent{runtimeContentEvent(t, "reopened"), runtimeFinishEvent(t)},
			failure:   NoExecutionFailure(),
		},
	}}
	useCase := runtimeChatUseCase(t, routing, executor)

	failure := useCase.Execute(
		t.Context(),
		exactRequest,
		[]accounts.Account{accountA},
		accessor,
		func(ExecutionEvent) error { return nil },
	)
	assertRuntimeFailure(t, failure, ExecutionFailureRateLimited)
	now = now.Add(15 * time.Minute)
	reopened := useCase.Execute(
		t.Context(),
		exactRequest,
		[]accounts.Account{accountA},
		accessor,
		func(ExecutionEvent) error { return nil },
	)
	if _, present := reopened.Fact(); present || reopened.Validate() != nil {
		t.Fatalf("reopened execution failure = %#v", reopened)
	}
	assertRuntimeCalls(t, executor, accountA.ID, accountA.ID)
}

func TestChatExecutionCancellationWindowAndSuccessPreservation(t *testing.T) {
	t.Run("started_success_preserves_apply_success_when_context_cancels", func(t *testing.T) {
		now := runtimeChatTime()
		fixture := newRuntimeChatFixture(t, nil)
		routing, err := corerouter.NewRouter(func() time.Time { return now })
		if err != nil {
			t.Fatal(err)
		}
		fixture.routing = routing
		candidate := runtimeResolve(t, fixture)[0]
		reset := now.Add(37 * time.Hour)
		routing.ApplyFailure(candidate, corerouter.ExecutionFailureRateLimited, &reset, false, []accounts.AccountID{fixture.accountA.ID})
		now = now.Add(time.Hour)

		exactID := fixture.accountA.ID
		request := runtimeRequest(t, fixture.variantA, &exactID)
		ctx, cancel := context.WithCancel(t.Context())
		executor := &runtimeChatExecutor{steps: []runtimeChatStep{{
			accountID:    fixture.accountA.ID,
			events:       []ExecutionEvent{runtimeContentEvent(t, "completed"), runtimeFinishEvent(t)},
			beforeReturn: cancel,
			failure:      NoExecutionFailure(),
		}}}
		useCase := runtimeChatUseCase(t, routing, executor)

		failure := useCase.Execute(ctx, request, fixture.available, fixture.accessor, func(ExecutionEvent) error { return nil })
		if _, failed := failure.Fact(); failed || failure.Validate() != nil {
			t.Fatalf("started success with late cancel = %#v, want NoExecutionFailure", failure)
		}
		offering, err := executionOfferingKey(request)
		if err != nil {
			t.Fatal(err)
		}
		open, err := routing.ResolveCandidates(offering, []accounts.Account{fixture.accountA}, fixture.accessor, false)
		if err != nil || len(open) != 1 || open[0].Probe() {
			t.Fatalf("ApplySuccess did not clear probe lock: open=%+v err=%v", open, err)
		}
	})

	t.Run("started_failure_with_cancelled_context_returns_response_started", func(t *testing.T) {
		for _, returnedFact := range []ExecutionFailureFact{
			ExecutionFailureCancellation,
			ExecutionFailureRateLimited,
		} {
			t.Run(string(returnedFact), func(t *testing.T) {
				fixture := newRuntimeChatFixture(t, nil)
				ctx, cancel := context.WithCancel(t.Context())
				executor := &runtimeChatExecutor{steps: []runtimeChatStep{{
					accountID:    fixture.accountA.ID,
					events:       []ExecutionEvent{runtimeContentEvent(t, "partial")},
					beforeReturn: cancel,
					failure:      runtimeFailure(t, returnedFact),
				}}}
				useCase := runtimeChatUseCase(t, fixture.routing, executor)

				failure := useCase.Execute(ctx, fixture.request, fixture.available, fixture.accessor, func(ExecutionEvent) error { return nil })
				assertRuntimeFailure(t, failure, ExecutionFailureResponseStarted)
				assertRuntimeCalls(t, executor, fixture.accountA.ID)
			})
		}
	})

	t.Run("pre_event_contract_invalid_preserves_invalid_request_over_cancel", func(t *testing.T) {
		t.Run("invalid_event", func(t *testing.T) {
			fixture := newRuntimeChatFixture(t, nil)
			ctx, cancel := context.WithCancel(t.Context())
			executor := &runtimeChatExecutor{steps: []runtimeChatStep{{
				accountID:           fixture.accountA.ID,
				events:              []ExecutionEvent{{}},
				beforeReturn:        cancel,
				failure:             runtimeFailure(t, ExecutionFailureRateLimited),
				ignoreConsumerError: true,
			}}}
			useCase := runtimeChatUseCase(t, fixture.routing, executor)

			failure := useCase.Execute(ctx, fixture.request, fixture.available, fixture.accessor, func(ExecutionEvent) error { return nil })
			assertRuntimeFailure(t, failure, ExecutionFailureInvalidRequest)
		})

		t.Run("invalid_executor_failure", func(t *testing.T) {
			fixture := newRuntimeChatFixture(t, nil)
			ctx, cancel := context.WithCancel(t.Context())
			executor := &runtimeChatExecutor{steps: []runtimeChatStep{{
				accountID:    fixture.accountA.ID,
				beforeReturn: cancel,
				failure:      ExecutionFailure{fact: ExecutionFailureFact("retryable"), present: true},
			}}}
			useCase := runtimeChatUseCase(t, fixture.routing, executor)

			failure := useCase.Execute(ctx, fixture.request, fixture.available, fixture.accessor, func(ExecutionEvent) error { return nil })
			assertRuntimeFailure(t, failure, ExecutionFailureInvalidRequest)
		})
	})

	t.Run("cancel_during_on_model_not_entitled_returns_cancellation", func(t *testing.T) {
		fixture := newRuntimeChatFixture(t, nil)
		exactID := fixture.accountA.ID
		request := runtimeRequest(t, fixture.variantA, &exactID)
		ctx, cancel := context.WithCancel(t.Context())
		executor := &runtimeChatExecutor{steps: []runtimeChatStep{{
			accountID: fixture.accountA.ID,
			failure:   runtimeFailure(t, ExecutionFailureModelNotEntitled),
		}}}
		useCase, err := NewChatExecutionUseCase(fixture.routing, executor, ChatExecutionOptions{
			OnModelNotEntitled: func(_ context.Context, _ accounts.AccountID) {
				cancel()
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		failure := useCase.Execute(ctx, request, fixture.available, fixture.accessor, func(ExecutionEvent) error { return nil })
		assertRuntimeFailure(t, failure, ExecutionFailureCancellation)
		if _, hasResolution := failure.RoutingResolution(); hasResolution {
			t.Fatalf("cancelled outcome unexpectedly carried routing resolution: %#v", failure)
		}
	})

	t.Run("cancel_during_rate_limit_and_probe_outcome_returns_cancellation", func(t *testing.T) {
		t.Run("rate_limited_last_candidate", func(t *testing.T) {
			fixture := newRuntimeChatFixture(t, nil)
			ctx, cancel := context.WithCancel(t.Context())
			var clockCalls int
			routing, err := corerouter.NewRouter(func() time.Time {
				clockCalls++
				// First call resolves candidates; second call runs inside ApplyFailureWithEffective.
				if clockCalls == 2 {
					cancel()
				}
				return runtimeChatTime()
			})
			if err != nil {
				t.Fatal(err)
			}
			exactID := fixture.accountA.ID
			request := runtimeRequest(t, fixture.variantA, &exactID)
			executor := &runtimeChatExecutor{steps: []runtimeChatStep{{
				accountID: fixture.accountA.ID,
				failure:   runtimeFailure(t, ExecutionFailureRateLimited),
			}}}
			useCase := runtimeChatUseCase(t, routing, executor)

			failure := useCase.Execute(ctx, request, fixture.available, fixture.accessor, func(ExecutionEvent) error { return nil })
			assertRuntimeFailure(t, failure, ExecutionFailureCancellation)
		})

		t.Run("probe_candidate_outcome", func(t *testing.T) {
			now := runtimeChatTime()
			fixture := newRuntimeChatFixture(t, nil)
			ctx, cancel := context.WithCancel(t.Context())
			cancelOnNextClock := false
			routing, err := corerouter.NewRouter(func() time.Time {
				if cancelOnNextClock {
					cancelOnNextClock = false
					cancel()
				}
				return now
			})
			if err != nil {
				t.Fatal(err)
			}
			fixture.routing = routing
			candidate := runtimeResolve(t, fixture)[0]
			reset := now.Add(37 * time.Hour)
			routing.ApplyFailure(candidate, corerouter.ExecutionFailureRateLimited, &reset, false, []accounts.AccountID{fixture.accountA.ID})
			now = now.Add(time.Hour)

			exactID := fixture.accountA.ID
			request := runtimeRequest(t, fixture.variantA, &exactID)
			executor := &runtimeChatExecutor{steps: []runtimeChatStep{{
				accountID: fixture.accountA.ID,
				failure:   runtimeFailure(t, ExecutionFailureRateLimited),
				beforeReturn: func() {
					cancelOnNextClock = true
				},
			}}}
			useCase := runtimeChatUseCase(t, routing, executor)

			failure := useCase.Execute(ctx, request, fixture.available, fixture.accessor, func(ExecutionEvent) error { return nil })
			assertRuntimeFailure(t, failure, ExecutionFailureCancellation)
		})
	})

	t.Run("upstream_refused_pre_event_cancel_returns_cancellation", func(t *testing.T) {
		fixture := newRuntimeChatFixture(t, nil)
		ctx, cancel := context.WithCancel(t.Context())
		executor := &runtimeChatExecutor{steps: []runtimeChatStep{
			{
				accountID: fixture.accountA.ID,
				failure:   runtimeFailure(t, ExecutionFailureUpstreamRefused),
			},
			{
				accountID:    fixture.accountB.ID,
				failure:      runtimeFailure(t, ExecutionFailureUpstreamRefused),
				beforeReturn: cancel,
			},
		}}
		useCase := runtimeChatUseCase(t, fixture.routing, executor)

		failure := useCase.Execute(ctx, fixture.request, fixture.available, fixture.accessor, func(ExecutionEvent) error { return nil })
		assertRuntimeFailure(t, failure, ExecutionFailureCancellation)
		assertRuntimeCalls(t, executor, fixture.accountA.ID, fixture.accountB.ID)
	})

	t.Run("apply_candidate_outcome_zero_event_respects_cancel_and_started_success", func(t *testing.T) {
		fixture := newRuntimeChatFixture(t, nil)
		candidate := runtimeResolve(t, fixture)[0]
		useCase := runtimeChatUseCase(t, fixture.routing, &runtimeChatExecutor{})
		cancelledCtx, cancel := context.WithCancel(t.Context())
		cancel()

		unstartedState := chatExecutionState{attempted: []accounts.AccountID{candidate.Account().ID}}
		outcome, done := useCase.applyCandidateOutcomeWithContext(cancelledCtx, candidate, NoExecutionFailure(), true, true, &unstartedState)
		if !done {
			t.Fatal("zero-event cancelled outcome did not finish execution")
		}
		assertRuntimeFailure(t, outcome, ExecutionFailureCancellation)

		startedState := chatExecutionState{attempted: []accounts.AccountID{candidate.Account().ID}, started: true}
		successOutcome, successDone := useCase.applyCandidateOutcomeWithContext(cancelledCtx, candidate, NoExecutionFailure(), true, true, &startedState)
		if !successDone {
			t.Fatal("started success outcome did not finish execution")
		}
		if _, failed := successOutcome.Fact(); failed || successOutcome.Validate() != nil {
			t.Fatalf("started success with cancelled ctx = %#v, want NoExecutionFailure", successOutcome)
		}
	})

	t.Run("cancel_during_resolve_after_failure_returns_cancellation", func(t *testing.T) {
		fixture := newRuntimeChatFixture(t, nil)
		ctx, cancel := context.WithCancel(t.Context())
		var clockCalls int
		routing, err := corerouter.NewRouter(func() time.Time {
			clockCalls++
			// Call 1 resolves candidates, call 2 writes the lock, call 3 runs ResolveAfterFailure.
			if clockCalls == 3 {
				cancel()
			}
			return runtimeChatTime()
		})
		if err != nil {
			t.Fatal(err)
		}
		exactID := fixture.accountA.ID
		request := runtimeRequest(t, fixture.variantA, &exactID)
		executor := &runtimeChatExecutor{steps: []runtimeChatStep{{
			accountID: fixture.accountA.ID,
			failure:   runtimeFailure(t, ExecutionFailureRateLimited),
		}}}
		useCase := runtimeChatUseCase(t, routing, executor)

		failure := useCase.Execute(ctx, request, fixture.available, fixture.accessor, func(ExecutionEvent) error { return nil })
		assertRuntimeFailure(t, failure, ExecutionFailureCancellation)
		if clockCalls != 3 {
			t.Fatalf("router clock calls = %d, want 3", clockCalls)
		}
	})

	t.Run("cancel_during_initial_resolve_candidates_returns_cancellation", func(t *testing.T) {
		fixture := newRuntimeChatFixture(t, nil)
		ctx, cancel := context.WithCancel(t.Context())
		var clockCalls int
		routing, err := corerouter.NewRouter(func() time.Time {
			clockCalls++
			if clockCalls == 1 {
				cancel()
			}
			return runtimeChatTime()
		})
		if err != nil {
			t.Fatal(err)
		}
		executor := &runtimeChatExecutor{}
		useCase := runtimeChatUseCase(t, routing, executor)

		failure := useCase.Execute(ctx, fixture.request, nil, fixture.accessor, func(ExecutionEvent) error { return nil })
		assertRuntimeFailure(t, failure, ExecutionFailureCancellation)
		if clockCalls != 1 {
			t.Fatalf("router clock calls = %d, want 1", clockCalls)
		}
		assertRuntimeCalls(t, executor)
	})

	t.Run("cancel_during_model_not_entitled_failover_does_not_count_failover", func(t *testing.T) {
		fixture := newRuntimeChatFixture(t, nil)
		ctx, cancel := context.WithCancel(t.Context())
		executor := &runtimeChatExecutor{steps: []runtimeChatStep{{
			accountID: fixture.accountA.ID,
			failure:   runtimeFailure(t, ExecutionFailureModelNotEntitled),
		}}}
		useCase, err := NewChatExecutionUseCase(fixture.routing, executor, ChatExecutionOptions{
			OnModelNotEntitled: func(_ context.Context, _ accounts.AccountID) {
				cancel()
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		failure := useCase.Execute(ctx, fixture.request, fixture.available, fixture.accessor, func(ExecutionEvent) error { return nil })
		assertRuntimeFailure(t, failure, ExecutionFailureCancellation)
		assertRuntimeCalls(t, executor, fixture.accountA.ID)
		for _, count := range useCase.ExecutionObservations().Counts {
			if count.Kind == ExecutionObservationFailover {
				t.Fatalf("cancelled transition recorded failover observation: %+v", count)
			}
		}
	})
}

func newRuntimeChatFixture(t *testing.T, exact *accounts.AccountID) runtimeChatFixture {
	t.Helper()
	request := executionRequestFixture(t, true, exact)
	variantA := request.Model().Variant()
	variantB := runtimeAlternateVariant(t, variantA)
	now := runtimeChatTime()
	accountA := runtimeAccount(t, "runtime-account-a", now.Add(-2*time.Hour))
	accountB := runtimeAccount(t, "runtime-account-b", now.Add(-time.Hour))
	accessor := &runtimeChatAccessor{
		host: variantA.HostModelID(),
		byAccount: map[accounts.AccountID]models.ServingVariants{
			accountA.ID: runtimeServingVariants(t, variantA),
			accountB.ID: runtimeServingVariants(t, variantB),
		},
	}
	routing, err := corerouter.NewRouter(func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	return runtimeChatFixture{
		routing: routing, accessor: accessor,
		available: []accounts.Account{accountB, accountA},
		accountA:  accountA, accountB: accountB,
		variantA: variantA, variantB: variantB, request: request,
	}
}

func runtimeChatUseCase(
	t *testing.T,
	routing *corerouter.Router,
	executor Executor,
) *ChatExecutionUseCase {
	t.Helper()
	useCase, err := NewChatExecutionUseCase(routing, executor)
	if err != nil {
		t.Fatal(err)
	}
	return useCase
}

func runtimeRequest(
	t *testing.T,
	variant models.ServingVariant,
	exact *accounts.AccountID,
) ExecutionRequest {
	t.Helper()
	base := executionRequestFixture(t, true, exact)
	identity, err := NewExecutionModelIdentity(base.Model().ProviderID(), variant)
	if err != nil {
		t.Fatal(err)
	}
	request, err := NewExecutionRequest(ExecutionRequestInput{
		Model:        identity,
		Messages:     base.Messages(),
		Tools:        base.Tools(),
		Generation:   base.Generation(),
		Stream:       base.Stream(),
		ExactAccount: exact,
	})
	if err != nil {
		t.Fatal(err)
	}
	return request
}

func runtimeAlternateVariant(
	t *testing.T,
	base models.ServingVariant,
) models.ServingVariant {
	t.Helper()
	upstream, err := models.ParseUpstreamExecutionModelID("upstream-model-alternate")
	if err != nil {
		t.Fatal(err)
	}
	variant, err := models.NewServingVariant(models.ServingVariantInput{
		HostModelID:              base.HostModelID(),
		ProviderModelID:          base.ProviderModelID(),
		UpstreamExecutionModelID: upstream,
		FamilyID:                 base.FamilyID(),
		DisplayName:              base.DisplayName(),
		Capabilities:             base.Capabilities(),
		ContextTokenLimit:        base.ContextTokenLimit(),
		OutputTokenLimit:         base.OutputTokenLimit(),
		Freshness:                base.Freshness(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return variant
}

func runtimeAccount(t *testing.T, id string, createdAt time.Time) accounts.Account {
	t.Helper()
	accountID, _ := accounts.ParseAccountID(id)
	providerID, _ := accounts.ParseProviderID("provider-a")
	kind, _ := accounts.ParseAccountKind("personal")
	scope, _ := accounts.ParseScopeKey("personal")
	label, _ := accounts.ParseDisplayLabel("Runtime " + id)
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

func runtimeServingVariants(
	t *testing.T,
	variants ...models.ServingVariant,
) models.ServingVariants {
	t.Helper()
	result, err := models.NewServingVariants(variants)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func runtimeFailure(t *testing.T, fact ExecutionFailureFact) ExecutionFailure {
	t.Helper()
	failure, err := NewExecutionFailure(fact)
	if err != nil {
		t.Fatal(err)
	}
	return failure
}

func runtimeContentEvent(t *testing.T, text string) ExecutionEvent {
	t.Helper()
	event, err := NewExecutionContentEvent(text)
	if err != nil {
		t.Fatal(err)
	}
	return event
}

func runtimeFinishEvent(t *testing.T) ExecutionEvent {
	t.Helper()
	event, err := NewExecutionFinishEvent(ExecutionFinishStop)
	if err != nil {
		t.Fatal(err)
	}
	return event
}

func runtimeResolve(t *testing.T, fixture runtimeChatFixture) []corerouter.Candidate {
	t.Helper()
	offering, err := corerouter.NewOfferingKey(
		fixture.request.Model().ProviderID(),
		fixture.request.Model().Variant().ProviderModelID(),
	)
	if err != nil {
		t.Fatal(err)
	}
	candidates, err := fixture.routing.ResolveCandidates(
		offering,
		fixture.available,
		fixture.accessor,
		true,
	)
	if err != nil {
		t.Fatal(err)
	}
	return candidates
}

func assertRuntimeFailure(
	t *testing.T,
	failure ExecutionFailure,
	want ExecutionFailureFact,
) {
	t.Helper()
	got, present := failure.Fact()
	if !present || got != want || failure.Validate() != nil {
		t.Fatalf("failure = (%q, present=%v, valid=%v), want %q", got, present, failure.Validate(), want)
	}
}

func assertRuntimeCalls(
	t *testing.T,
	executor *runtimeChatExecutor,
	want ...accounts.AccountID,
) {
	t.Helper()
	if fmt.Sprint(executor.calls) != fmt.Sprint(want) {
		t.Fatalf("executor calls = %v, want %v", executor.calls, want)
	}
}
