package app

import (
	"context"
	"errors"
	"math"
	"math/rand/v2"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/abenzerps/w8ro/internal/core/accounts"
	corerouter "github.com/abenzerps/w8ro/internal/core/router"
)

var ErrChatExecutionUseCaseInvalid = errors.New("chat_execution_usecase_invalid")

const failoverObservationFactCount = 5

type ChatExecutionOptions struct {
	OnModelNotEntitled func(context.Context, accounts.AccountID)
}

func clientUpdateFailure(fact ExecutionFailureFact) bool {
	return fact == ExecutionFailureClientUpdateRequired || fact == ExecutionFailureCompatibilityUpdateRequired
}

type ChatExecutionUseCase struct {
	routing            *corerouter.Router
	executor           Executor
	failoverMu         sync.Mutex
	failover           [failoverObservationFactCount]uint64
	retry              [3]uint64
	wait               func(context.Context, time.Duration) error
	jitter             func() time.Duration
	onModelNotEntitled func(context.Context, accounts.AccountID)
}

func NewChatExecutionUseCase(
	routing *corerouter.Router,
	executor Executor,
	options ...ChatExecutionOptions,
) (*ChatExecutionUseCase, error) {
	if routing == nil || isNil(executor) || len(options) > 1 {
		return nil, ErrChatExecutionUseCaseInvalid
	}
	useCase := &ChatExecutionUseCase{routing: routing, executor: executor, wait: waitExecutionRetry, jitter: func() time.Duration {
		return 250*time.Millisecond + time.Duration(rand.Int64N(int64(1250*time.Millisecond)+1)) //nolint:gosec // Retry jitter needs distribution only; no security decision or secret uses this value.
	}}
	if len(options) == 1 {
		useCase.onModelNotEntitled = options[0].OnModelNotEntitled
	}
	return useCase, nil
}

func (useCase *ChatExecutionUseCase) ExecutionObservations() ExecutionObservationSnapshot {
	if useCase == nil {
		return EmptyExecutionObservationSnapshot()
	}
	counts := make([]ExecutionObservationCount, 0)
	if !isNil(useCase.executor) {
		if accessor, ok := useCase.executor.(ExecutionObservationAccessor); ok && !isNil(accessor) {
			snapshot := accessor.ExecutionObservations()
			if snapshot.Validate() != nil {
				return snapshot
			}
			counts = append(counts, snapshot.Counts...)
		}
	}
	counts = append(counts, useCase.failoverSnapshot()...)
	sort.Slice(counts, func(left, right int) bool {
		if counts[left].Kind != counts[right].Kind {
			return counts[left].Kind < counts[right].Kind
		}
		if counts[left].Fact != counts[right].Fact {
			return counts[left].Fact < counts[right].Fact
		}
		if counts[left].Stage != counts[right].Stage {
			return counts[left].Stage < counts[right].Stage
		}
		return counts[left].Reason < counts[right].Reason
	})
	merged := ExecutionObservationSnapshot{
		SchemaVersion: ExecutionObservationSchemaVersion,
		Counts:        counts,
	}
	if merged.Validate() != nil {
		// Return a deliberately invalid snapshot so every consumer fails closed
		// instead of serving partially merged counts.
		return ExecutionObservationSnapshot{}
	}
	return merged
}

func (useCase *ChatExecutionUseCase) failoverSnapshot() []ExecutionObservationCount {
	if useCase == nil {
		return nil
	}
	useCase.failoverMu.Lock()
	defer useCase.failoverMu.Unlock()
	counts := make([]ExecutionObservationCount, 0, failoverObservationFactCount+3)
	for index, count := range useCase.retry {
		if count != 0 {
			counts = append(counts, ExecutionObservationCount{Kind: ExecutionObservationRetry, Fact: []ExecutionObservationFact{"transient", "capacity", "auth_refresh"}[index], Stage: ExecutionObservationObserved, Count: count})
		}
	}
	for index, count := range useCase.failover {
		if count == 0 {
			continue
		}
		fact, ok := failoverObservationFact(index)
		if !ok {
			continue
		}
		counts = append(counts, ExecutionObservationCount{
			Kind:  ExecutionObservationFailover,
			Fact:  ExecutionObservationFact(fact),
			Stage: ExecutionObservationObserved,
			Count: count,
		})
	}
	return counts
}

func (useCase *ChatExecutionUseCase) recordFailover(fact ExecutionFailureFact) {
	index, ok := failoverObservationFactIndex(fact)
	if useCase == nil || !ok {
		return
	}
	useCase.failoverMu.Lock()
	useCase.failover[index] = saturatingObservationAdd(useCase.failover[index], 1)
	useCase.failoverMu.Unlock()
}

func saturatingObservationAdd(current, additional uint64) uint64 {
	if additional > math.MaxUint64-current {
		return math.MaxUint64
	}
	return current + additional
}

func failoverObservationFactIndex(fact ExecutionFailureFact) (int, bool) {
	switch fact {
	case ExecutionFailureRateLimited:
		return 0, true
	case ExecutionFailureDefinitiveAuthRejection:
		return 1, true
	case ExecutionFailureDefinitivePreExecutionUnavailable:
		return 2, true
	case ExecutionFailureModelNotEntitled:
		return 3, true
	case ExecutionFailureAccountRestricted:
		return 4, true
	default:
		return 0, false
	}
}

func failoverObservationFact(index int) (ExecutionFailureFact, bool) {
	switch index {
	case 0:
		return ExecutionFailureRateLimited, true
	case 1:
		return ExecutionFailureDefinitiveAuthRejection, true
	case 2:
		return ExecutionFailureDefinitivePreExecutionUnavailable, true
	case 3:
		return ExecutionFailureModelNotEntitled, true
	case 4:
		return ExecutionFailureAccountRestricted, true
	default:
		return "", false
	}
}

// chatCandidatePlan is the resolved candidate ordering for one execution request.
type chatCandidatePlan struct {
	candidates      []corerouter.Candidate
	failoverEnabled bool
}

// chatExecutionState carries the bookkeeping shared by every candidate attempt
// of one execution request: the attempted set, the first-event flag and the
// remaining retry wait budget.
type chatExecutionState struct {
	attempted          []accounts.AccountID
	started            bool
	remainingWait      time.Duration
	lastNonLockFailure ExecutionFailure
	refusalCount       int
}

func (useCase *ChatExecutionUseCase) Execute(
	ctx context.Context,
	request ExecutionRequest,
	available []accounts.Account,
	variants corerouter.VariantAccessor,
	consumer ExecutionEventConsumer,
) ExecutionFailure {
	if useCase == nil || useCase.routing == nil || isNil(useCase.executor) ||
		ctx == nil || request.Validate() != nil || consumer == nil {
		return executionFailure(ExecutionFailureInvalidRequest)
	}
	if ctx.Err() != nil {
		return executionFailure(ExecutionFailureCancellation)
	}

	plan, resolveFailure, resolveFailed := useCase.resolveCandidates(request, available, variants)
	if resolveFailed {
		if ctx.Err() != nil {
			return executionFailure(ExecutionFailureCancellation)
		}
		return resolveFailure
	}
	state := chatExecutionState{
		attempted:     make([]accounts.AccountID, 0, len(plan.candidates)),
		remainingWait: 5 * time.Second,
	}
	for index, candidate := range plan.candidates {
		attemptFailure, done, contractInvalid, locallySkipped := useCase.attemptCandidate(ctx, request, candidate, consumer, &state)
		// Image rejections are terminal even when a probe made the attempt.
		if attemptFailure.publicCode == executionPublicCodeInvalidImage || attemptFailure.publicCode == executionPublicCodeImageURLUnsupported {
			return attemptFailure
		}
		if fact, present := attemptFailure.Fact(); present && fact != ExecutionFailureRateLimited && !state.started {
			shouldRecordNonLock := !state.lastNonLockFailure.present ||
				(fact != ExecutionFailureModelNotEntitled && fact != ExecutionFailureAccountRestricted) ||
				(fact == ExecutionFailureAccountRestricted && state.lastNonLockFailure.fact == ExecutionFailureModelNotEntitled)
			if shouldRecordNonLock {
				state.lastNonLockFailure = attemptFailure
			}
		}
		if locallySkipped {
			if ctx.Err() != nil {
				return executionFailure(ExecutionFailureCancellation)
			}
			if candidate.Probe() || plan.failoverEnabled && index == len(plan.candidates)-1 {
				failure := useCase.failureAfterNoCandidateAttempt(request, available, variants, &state)
				if ctx.Err() != nil {
					return executionFailure(ExecutionFailureCancellation)
				}
				return failure
			}
			if !plan.failoverEnabled {
				return attemptFailure
			}
			useCase.recordFailover(attemptFailure.fact)
			continue
		}
		if done {
			if !state.started && !contractInvalid && ctx.Err() != nil {
				return executionFailure(ExecutionFailureCancellation)
			}
			if candidate.Probe() && !state.started && ctx.Err() == nil && attemptFailure.fact != ExecutionFailureCancellation && !clientUpdateFailure(attemptFailure.fact) {
				failure := useCase.failureAfterNoCandidateAttempt(request, available, variants, &state)
				if ctx.Err() != nil {
					return executionFailure(ExecutionFailureCancellation)
				}
				return failure
			}
			return attemptFailure
		}
		failoverFact := attemptFailure.fact
		modelNotEntitled := !state.started && attemptFailure.fact == ExecutionFailureModelNotEntitled
		attemptFailure, done = useCase.applyCandidateOutcomeWithContext(
			ctx,
			candidate,
			attemptFailure,
			plan.failoverEnabled,
			index == len(plan.candidates)-1,
			&state,
		)
		if modelNotEntitled && useCase.onModelNotEntitled != nil {
			useCase.onModelNotEntitled(ctx, candidate.Account().ID)
		}
		if done {
			if !state.started && ctx.Err() != nil {
				return executionFailure(ExecutionFailureCancellation)
			}
			if attemptFailure.fact == ExecutionFailureUpstreamRefused {
				return attemptFailure
			}
			if !state.started && !clientUpdateFailure(attemptFailure.fact) && (candidate.Probe() && attemptFailure.fact != ExecutionFailureCancellation || attemptFailure.fact == ExecutionFailureRateLimited || (attemptFailure.fact == ExecutionFailureModelNotEntitled || attemptFailure.fact == ExecutionFailureAccountRestricted) && plan.failoverEnabled) {
				failure := useCase.failureAfterNoCandidateAttempt(request, available, variants, &state)
				if ctx.Err() != nil {
					return executionFailure(ExecutionFailureCancellation)
				}
				return failure
			}
			return attemptFailure
		}
		if !state.started && ctx.Err() != nil {
			return executionFailure(ExecutionFailureCancellation)
		}
		useCase.recordFailover(failoverFact)
	}
	return executionFailure(ExecutionFailureDefinitivePreExecutionUnavailable)
}

// resolveCandidates builds the offering key, applies the exact-account and
// tool-continuation constraints and returns the router ordering. done reports
// that Execute must return failure immediately.
func (useCase *ChatExecutionUseCase) resolveCandidates(
	request ExecutionRequest,
	available []accounts.Account,
	variants corerouter.VariantAccessor,
) (chatCandidatePlan, ExecutionFailure, bool) {
	model := request.Model()
	offering, err := executionOfferingKey(request)
	if err != nil {
		return chatCandidatePlan{}, executionFailure(ExecutionFailureInvalidRequest), true
	}
	candidateAccounts, failoverEnabled, exact := constrainCandidates(request, available)
	if exact && len(candidateAccounts) == 0 {
		return chatCandidatePlan{}, executionFailure(ExecutionFailureDefinitivePreExecutionUnavailable), true
	}
	if !exact {
		if accessor, ok := useCase.executor.(PreferredAccountAccessor); ok && !isNil(accessor) {
			if callIDs := request.currentTurnCallIDs(); len(callIDs) != 0 {
				if accountID, present := accessor.PreferredAccount(model.ProviderID(), callIDs); present {
					offering = offering.WithPreferredAccount(model.ProviderID(), accountID)
				}
			}
		}
	}
	candidates, err := useCase.routing.ResolveCandidates(
		offering,
		candidateAccounts,
		variants,
		failoverEnabled,
	)
	if err != nil {
		return chatCandidatePlan{}, routingExecutionFailure(err), true
	}
	if len(candidates) == 0 {
		return chatCandidatePlan{}, executionFailure(ExecutionFailureDefinitivePreExecutionUnavailable), true
	}
	return chatCandidatePlan{candidates: candidates, failoverEnabled: failoverEnabled}, ExecutionFailure{}, false
}

// attemptCandidate executes one candidate including the auth, transient and
// capacity retry loop. done reports that Execute must return failure
// immediately; contractInvalid distinguishes pre-event contract rejections
// whose precedence stays ahead of caller cancellation; locallySkipped reports
// an in-memory account restriction detected before invoking the executor so
// Execute skips ApplyFailureWithEffective.
func (useCase *ChatExecutionUseCase) attemptCandidate(
	ctx context.Context,
	request ExecutionRequest,
	candidate corerouter.Candidate,
	consumer ExecutionEventConsumer,
	state *chatExecutionState,
) (ExecutionFailure, bool, bool, bool) {
	if ctx.Err() != nil {
		return executionFailure(ExecutionFailureCancellation), true, false, false
	}
	candidateRequest, err := requestForCandidate(request, candidate)
	if err != nil {
		return executionFailure(ExecutionFailureInvalidRequest), true, true, false
	}
	state.attempted = append(state.attempted, candidate.Account().ID)

	recoveryUsed, authUsed := false, false
	for {
		if ctx.Err() != nil {
			return executionFailure(ExecutionFailureCancellation), true, false, false
		}
		if !useCase.routing.CandidateAccountEligible(candidate) {
			return executionFailure(ExecutionFailureAccountRestricted), false, false, true
		}
		if !useCase.routing.CandidateEntitled(candidate) {
			return executionFailure(ExecutionFailureModelNotEntitled), false, false, false
		}
		candidateRequest.authRetryUsed = authUsed
		invalidEvent := false
		consumerRejected := false
		failure := useCase.executor.Execute(
			ctx,
			candidate.Account(),
			candidateRequest,
			func(event ExecutionEvent) error {
				if event.Validate() != nil {
					invalidEvent = true
					return ErrChatExecutionUseCaseInvalid
				}
				if event.Kind() == ExecutionEventToolCall {
					sourced, err := WithExecutionEventSourceAccount(
						event,
						candidate.Account().ID,
					)
					if err != nil {
						invalidEvent = true
						return ErrChatExecutionUseCaseInvalid
					}
					event = sourced
				}
				state.started = true
				if err := consumer(event); err != nil {
					consumerRejected = true
					return err
				}
				return nil
			},
		)
		if invalidEvent {
			if state.started {
				return executionFailure(ExecutionFailureResponseStarted), true, false, false
			}
			return executionFailure(ExecutionFailureInvalidRequest), true, true, false
		}
		if consumerRejected {
			return executionFailure(ExecutionFailureResponseStarted), true, false, false
		}
		if failure.Validate() != nil {
			return invalidExecutorFailure(state.started), true, !state.started, false
		}
		if !state.started && ctx.Err() != nil {
			return executionFailure(ExecutionFailureCancellation), true, false, false
		}
		if state.started {
			if _, failed := failure.Fact(); failed {
				return executionFailure(ExecutionFailureResponseStarted), true, false, false
			}
		}
		class := failure.RecoveryClass()
		retry := false
		var delay time.Duration
		switch class {
		case ExecutionRecoveryAuthRefresh:
			retry = !state.started && !authUsed
			authUsed = true
		case ExecutionRecoveryTransient, ExecutionRecoveryCapacity:
			retry = !state.started && !recoveryUsed
			recoveryUsed = true
			if class == ExecutionRecoveryTransient {
				delay = useCase.jitter()
			} else {
				delay = time.Second
				if hinted, present := failure.RecoveryDelay(); present {
					delay = hinted
				}
				if delay > 2*time.Second {
					retry = false
				}
			}
		}
		if retry && delay >= 0 && delay <= state.remainingWait {
			state.remainingWait -= delay
			if err := useCase.wait(ctx, delay); err != nil {
				return executionFailure(ExecutionFailureCancellation), true, false, false
			}
			useCase.failoverMu.Lock()
			useCase.retry[int(class)-1] = saturatingObservationAdd(useCase.retry[int(class)-1], 1)
			useCase.failoverMu.Unlock()
			continue
		}
		return failure, false, false, false
	}
}

// applyCandidateOutcome reports one candidate outcome to the router and decides
// whether failover continues to the next candidate. done reports that Execute
// must return failure immediately.
func (useCase *ChatExecutionUseCase) applyCandidateOutcome(
	candidate corerouter.Candidate,
	failure ExecutionFailure,
	failoverEnabled bool,
	lastCandidate bool,
	state *chatExecutionState,
) (ExecutionFailure, bool) {
	return useCase.applyCandidateOutcomeWithContext(
		context.Background(),
		candidate,
		failure,
		failoverEnabled,
		lastCandidate,
		state,
	)
}

func (useCase *ChatExecutionUseCase) applyCandidateOutcomeWithContext(
	ctx context.Context,
	candidate corerouter.Candidate,
	failure ExecutionFailure,
	failoverEnabled bool,
	lastCandidate bool,
	state *chatExecutionState,
) (ExecutionFailure, bool) {
	fact, present := failure.Fact()
	if !present {
		if failure.Validate() != nil {
			return invalidExecutorFailure(state.started), true
		}
		if !state.started {
			if ctx != nil && ctx.Err() != nil {
				return executionFailure(ExecutionFailureCancellation), true
			}
			return executionFailure(ExecutionFailureAmbiguousTransport), true
		}
		if err := useCase.routing.ApplySuccess(candidate); err != nil {
			return executionFailure(ExecutionFailureResponseStarted), true
		}
		return NoExecutionFailure(), true
	}

	if clientUpdateFailure(fact) {
		if failure.Validate() != nil || state.started {
			return invalidExecutorFailure(state.started), true
		}
		return failure, true
	}

	routerFact, reset, valid := routerFailureInput(failure)
	if !valid {
		return invalidExecutorFailure(state.started), true
	}
	if gen, present := failure.AccountGeneration(); present {
		candidate = candidate.WithCredentialGeneration(gen)
	}
	shouldFailover, reason, _ := useCase.routing.ApplyFailureWithEffective(
		candidate,
		routerFact,
		reset,
		state.started,
		state.attempted,
	)
	if reason != routerFact {
		return executionFailureFromRouterFact(reason), true
	}
	if fact == ExecutionFailureUpstreamRefused {
		state.refusalCount++
		if state.refusalCount >= 2 {
			return failure, true
		}
	}
	if !shouldFailover || !failoverEnabled || lastCandidate {
		return failure, true
	}
	if fact != ExecutionFailureRateLimited && fact != ExecutionFailureUpstreamRefused &&
		fact != ExecutionFailureModelNotEntitled &&
		fact != ExecutionFailureAccountRestricted &&
		fact != ExecutionFailureDefinitiveAuthRejection &&
		fact != ExecutionFailureDefinitivePreExecutionUnavailable {
		return failure, true
	}
	return ExecutionFailure{}, false
}

func constrainCandidates(
	request ExecutionRequest,
	available []accounts.Account,
) (candidateAccounts []accounts.Account, failover bool, exact bool) {
	exactAccount, exact := request.ExactAccountConstraint()
	if !exact {
		return available, true, false
	}
	candidateAccounts = make([]accounts.Account, 0, 1)
	for _, account := range available {
		if account.ID == exactAccount {
			candidateAccounts = append(candidateAccounts, account)
		}
	}
	return candidateAccounts, false, true
}

func executionOfferingKey(request ExecutionRequest) (corerouter.OfferingKey, error) {
	model := request.Model()
	offering, err := corerouter.NewOfferingKey(model.ProviderID(), model.Variant().ProviderModelID())
	return offering.WithRequirements(corerouter.RequestRequirements{ImageInput: request.RequiresImageInput()}), err
}

func requestForCandidate(
	request ExecutionRequest,
	candidate corerouter.Candidate,
) (ExecutionRequest, error) {
	if candidate.Validate() != nil {
		return ExecutionRequest{}, ErrChatExecutionUseCaseInvalid
	}
	model := request.Model()
	variant := candidate.Variant()
	if candidate.Account().ProviderID != model.ProviderID() ||
		variant.HostModelID() != model.Variant().HostModelID() ||
		variant.ProviderModelID() != model.Variant().ProviderModelID() {
		return ExecutionRequest{}, ErrChatExecutionUseCaseInvalid
	}
	identity, err := NewExecutionModelIdentity(model.ProviderID(), variant)
	if err != nil {
		return ExecutionRequest{}, err
	}
	var exact *accounts.AccountID
	if accountID, present := request.ExactAccountConstraint(); present {
		if accountID != candidate.Account().ID {
			return ExecutionRequest{}, ErrChatExecutionUseCaseInvalid
		}
		exact = &accountID
	}
	return NewExecutionRequest(ExecutionRequestInput{
		Model:        identity,
		Messages:     request.Messages(),
		Tools:        request.Tools(),
		Generation:   request.Generation(),
		Stream:       request.Stream(),
		ExactAccount: exact,
	})
}

func routerFailureInput(
	failure ExecutionFailure,
) (
	fact corerouter.ExecutionFailureFact,
	reset *time.Time,
	valid bool,
) {
	if failure.Validate() != nil {
		return "", nil, false
	}
	appFact, present := failure.Fact()
	if !present {
		return "", nil, false
	}
	fact, valid = executionFailureFactToRouter(appFact)
	if !valid {
		return "", nil, false
	}
	if resetValue, present := failure.Reset(); present {
		if resetValue.IsZero() || resetValue.Location() != time.UTC ||
			appFact != ExecutionFailureRateLimited {
			return "", nil, false
		}
		reset = &resetValue
	}
	return fact, reset, true
}

func executionFailureFactToRouter(
	fact ExecutionFailureFact,
) (corerouter.ExecutionFailureFact, bool) {
	switch fact {
	case ExecutionFailureModelNotEntitled:
		return corerouter.ExecutionFailureModelNotEntitled, true
	case ExecutionFailureAccountRestricted:
		return corerouter.ExecutionFailureAccountRestricted, true
	case ExecutionFailureRateLimited:
		return corerouter.ExecutionFailureRateLimited, true
	case ExecutionFailureUpstreamRefused:
		return corerouter.ExecutionFailureUpstreamRefused, true
	case ExecutionFailureDefinitiveAuthRejection:
		return corerouter.ExecutionFailureDefinitiveAuthRejection, true
	case ExecutionFailureDefinitivePreExecutionUnavailable:
		return corerouter.ExecutionFailureDefinitivePreExecutionUnavailable, true
	case ExecutionFailurePermissionDenied:
		return corerouter.ExecutionFailurePermissionDenied, true
	case ExecutionFailureInvalidRequest:
		return corerouter.ExecutionFailureInvalidRequest, true
	case ExecutionFailureUnsupportedModel:
		return corerouter.ExecutionFailureUnsupportedModel, true
	case ExecutionFailureAmbiguousTransport:
		return corerouter.ExecutionFailureAmbiguousTransport, true
	case ExecutionFailureResponseStarted:
		return corerouter.ExecutionFailureResponseStarted, true
	case ExecutionFailureCancellation:
		return corerouter.ExecutionFailureCancellation, true
	default:
		return "", false
	}
}

func executionFailureFromRouterFact(fact corerouter.ExecutionFailureFact) ExecutionFailure {
	switch fact {
	case corerouter.ExecutionFailureModelNotEntitled:
		return executionFailure(ExecutionFailureModelNotEntitled)
	case corerouter.ExecutionFailureAccountRestricted:
		return executionFailure(ExecutionFailureAccountRestricted)
	case corerouter.ExecutionFailureRateLimited:
		return executionFailure(ExecutionFailureRateLimited)
	case corerouter.ExecutionFailureUpstreamRefused:
		return executionFailure(ExecutionFailureUpstreamRefused)
	case corerouter.ExecutionFailureDefinitiveAuthRejection:
		return executionFailure(ExecutionFailureDefinitiveAuthRejection)
	case corerouter.ExecutionFailureDefinitivePreExecutionUnavailable:
		return executionFailure(ExecutionFailureDefinitivePreExecutionUnavailable)
	case corerouter.ExecutionFailurePermissionDenied:
		return executionFailure(ExecutionFailurePermissionDenied)
	case corerouter.ExecutionFailureInvalidRequest:
		return executionFailure(ExecutionFailureInvalidRequest)
	case corerouter.ExecutionFailureUnsupportedModel:
		return executionFailure(ExecutionFailureUnsupportedModel)
	case corerouter.ExecutionFailureAmbiguousTransport:
		return executionFailure(ExecutionFailureAmbiguousTransport)
	case corerouter.ExecutionFailureResponseStarted:
		return executionFailure(ExecutionFailureResponseStarted)
	case corerouter.ExecutionFailureCancellation:
		return executionFailure(ExecutionFailureCancellation)
	default:
		return executionFailure(ExecutionFailureInvalidRequest)
	}
}

func invalidExecutorFailure(started bool) ExecutionFailure {
	if started {
		return executionFailure(ExecutionFailureResponseStarted)
	}
	return executionFailure(ExecutionFailureInvalidRequest)
}

func rateLimitedFailureWithEffective(
	effective time.Time,
) ExecutionFailure {
	failure, err := NewRateLimitedExecutionFailure(&effective)
	if err != nil {
		return executionFailure(ExecutionFailureRateLimited)
	}
	return failure
}

// failureAfterNoCandidateAttempt reclassifies exhausted rate limits and failed
// early renewal without reserving another permission or exposing probe errors.
func (useCase *ChatExecutionUseCase) failureAfterNoCandidateAttempt(request ExecutionRequest, available []accounts.Account,
	variants corerouter.VariantAccessor, state *chatExecutionState) ExecutionFailure {
	offering, err := executionOfferingKey(request)
	if err != nil {
		return executionFailure(ExecutionFailureInvalidRequest)
	}
	constrained, failover, _ := constrainCandidates(request, available)
	open, err := useCase.routing.ResolveAfterFailure(offering, constrained, variants, failover)
	if err != nil {
		return routingExecutionFailure(err)
	}
	// Only an unattempted open candidate proves concurrent reopening. An
	// attempted account can remain open after a failure which writes no lock.
	for _, candidate := range open {
		if !slices.Contains(state.attempted, candidate.Account().ID) {
			return routingExecutionFailure(&corerouter.ResolutionError{Kind: corerouter.ResolutionBriefLimit})
		}
	}
	if _, present := state.lastNonLockFailure.Fact(); present {
		return state.lastNonLockFailure
	}
	return executionFailure(ExecutionFailureDefinitivePreExecutionUnavailable)
}

func routingExecutionFailure(err error) ExecutionFailure {
	if err == nil {
		return executionFailure(ExecutionFailureAmbiguousTransport)
	}
	var resolution *corerouter.ResolutionError
	if errors.As(err, &resolution) {
		failure := executionFailure(ExecutionFailureDefinitivePreExecutionUnavailable)
		switch resolution.Kind {
		case corerouter.ResolutionImageInputUnsupported:
			failure = executionFailure(ExecutionFailureInvalidRequest)
		case corerouter.ResolutionModelNotEntitled:
			failure = executionFailure(ExecutionFailureModelNotEntitled)
		case corerouter.ResolutionAccountRestricted:
			failure = executionFailure(ExecutionFailureAccountRestricted)
		case corerouter.ResolutionBriefLimit, corerouter.ResolutionAllLimited, corerouter.ResolutionUnknownReset:
			failure = executionFailure(ExecutionFailureRateLimited)
			if !resolution.EarliestEligibleUTC.IsZero() {
				failure = rateLimitedFailureWithEffective(resolution.EarliestEligibleUTC)
			}
		case corerouter.ResolutionAccountAction, corerouter.ResolutionNoAccount:
		default:
			return executionFailure(ExecutionFailureAmbiguousTransport)
		}
		failure.routingResolution, failure.routingPresent = *resolution, true
		return failure
	}
	switch err.Error() {
	case "unsupported_model":
		return executionFailure(ExecutionFailureUnsupportedModel)
	case "routing_invalid", "router_invalid":
		return executionFailure(ExecutionFailureInvalidRequest)
	case "account_unavailable", "routing_unavailable":
		return executionFailure(ExecutionFailureDefinitivePreExecutionUnavailable)
	default:
		return executionFailure(ExecutionFailureAmbiguousTransport)
	}
}

func waitExecutionRetry(ctx context.Context, delay time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if delay == 0 {
		return nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return ctx.Err()
	}
}
