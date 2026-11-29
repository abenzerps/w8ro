package googlegemini

import (
	"context"
	"errors"
	"net/http"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
)

// sseExecution keeps one consumption's event delivery and failure bookkeeping
// together. Active chunks, trailing chunks and finalization share this state;
// the caller continues to own the context and response body cleanup.
type sseExecution struct {
	executor     *Executor
	response     *http.Response
	account      accounts.Account
	request      app.ExecutionRequest
	identity     personalContinuationIdentity
	projectEntry *executionProjectEntry
	consumer     app.ExecutionEventConsumer
	state        *executionState
	collector    *executionCollector
	pending      *pendingExecutionTools

	callbackFailure         app.ExecutionFailure
	internalFailureRecorded bool
	recordedFailure         app.ExecutionFailure
}

func (execution *sseExecution) recordInternalFailure(
	ctx context.Context,
	failure app.ExecutionFailure,
	stage executionInternalFailureStage,
) app.ExecutionFailure {
	if execution.internalFailureRecorded {
		return execution.recordedFailure
	}
	execution.recordedFailure = execution.executor.recordContextFailure(ctx, execution.state, failure, stage)
	execution.internalFailureRecorded = true
	return execution.recordedFailure
}

func (execution *sseExecution) setCallbackFailure(ctx context.Context, failure app.ExecutionFailure, stage executionInternalFailureStage) {
	execution.callbackFailure = execution.recordInternalFailure(ctx, failure, stage)
}

func (execution *sseExecution) recordBudgetExhausted() {
	if execution.state.postFinishBudgetHit {
		return
	}
	execution.state.postFinishBudgetHit = true
	execution.executor.observations.recordPostFinish(executionObservationBudgetExhausted, 1)
}

func (execution *sseExecution) consume(ctx context.Context, data []byte) error {
	if ctx.Err() != nil {
		execution.recordInternalFailure(ctx, execution.state.contextFailure(ctx), executionInternalFailureContext)
		return ctx.Err()
	}
	if execution.state.terminalCommitted {
		return execution.consumePostFinish(ctx, data)
	}
	return execution.consumeActive(ctx, data)
}

func (execution *sseExecution) rejectTranslation(ctx context.Context, err error) error {
	if errors.Is(err, errContinuationInternal) || errors.Is(err, errContinuationUnavailable) ||
		errors.Is(err, errContinuationTooLarge) {
		execution.setCallbackFailure(ctx, newExecutionFailure(app.ExecutionFailureAmbiguousTransport), executionInternalFailureContinuation)
		return errExecutionStopped
	}
	execution.recordInternalFailure(ctx, newExecutionFailure(app.ExecutionFailureAmbiguousTransport), executionInternalFailureTranslateEvent)
	return err
}

func (execution *sseExecution) invalidateProjectOnProviderError(fields googleExecutionError) {
	if invalidatesStructuredExecutionProject(fields) &&
		(!isExecutionUnauthorized(execution.response.StatusCode, fields) || execution.request.CredentialRetryUsed()) {
		execution.executor.transport.projects.invalidate(execution.account.ID, execution.projectEntry, execution.executor.observations)
	}
}

func (execution *sseExecution) rejectProviderError(ctx context.Context, fields googleExecutionError) error {
	execution.setCallbackFailure(ctx, execution.executor.classifyModelExecutionFailure(
		execution.response.StatusCode,
		execution.response.Header,
		fields,
		execution.state.started,
		execution.request,
	), executionInternalFailureProviderError)
	return errExecutionStopped
}

func (execution *sseExecution) consumeActive(ctx context.Context, data []byte) error {
	chunk, translateErr := translatePersonalGoogleExecutionEvent(data)
	defer chunk.dispose()
	execution.state.suppressedThoughtParts += chunk.suppressedThoughtParts
	if chunk.valid {
		execution.state.started = true
	}
	if chunk.providerError != nil {
		execution.invalidateProjectOnProviderError(*chunk.providerError)
		return execution.rejectProviderError(ctx, *chunk.providerError)
	}
	if translateErr != nil {
		return execution.rejectTranslation(ctx, translateErr)
	}
	if err := execution.appendPendingTools(ctx, chunk.tools); err != nil {
		return err
	}
	for _, item := range chunk.items {
		if item.isTool {
			continue
		}
		event, err := execution.prepareFinish(ctx, item.event, chunk.successfulFinish)
		if err != nil {
			return err
		}
		if err := execution.deliverActiveEvent(ctx, event); err != nil {
			return err
		}
	}
	return nil
}

func (execution *sseExecution) appendPendingTools(ctx context.Context, tools []googleToolCall) error {
	if len(tools) == 0 {
		return nil
	}
	declared := make(map[string]bool, len(execution.request.Tools()))
	for _, tool := range execution.request.Tools() {
		declared[tool.Name().String()] = true
	}
	for index := range tools {
		if !declared[tools[index].name.String()] {
			execution.setCallbackFailure(ctx, newExecutionFailure(app.ExecutionFailureAmbiguousTransport), executionInternalFailureUndeclaredTool)
			return errExecutionStopped
		}
		execution.state.started = true
		used := 0
		if execution.collector != nil {
			used = execution.collector.bytes
		}
		if err := execution.pending.append(&tools[index], used); err != nil {
			execution.recordInternalFailure(ctx, execution.state.failure(app.ExecutionFailureAmbiguousTransport), executionInternalFailureConsumer)
			return err
		}
	}
	execution.state.toolCalls = true
	return nil
}

func (execution *sseExecution) prepareFinish(ctx context.Context, event app.ExecutionEvent, successful bool) (app.ExecutionEvent, error) {
	finish, isFinish := event.Finish()
	if !isFinish {
		return event, nil
	}
	if ctx.Err() != nil {
		return event, ctx.Err()
	}
	if finish == app.ExecutionFinishStop && successful && len(execution.pending.calls) > 0 {
		toolEvents, failure := execution.executor.pendingToolEvents(
			execution.pending.calls, execution.account, execution.request, execution.identity,
		)
		if _, failed := failure.Fact(); failed {
			execution.setCallbackFailure(ctx, failure, executionInternalFailureToolConstruction)
			return event, errExecutionStopped
		}
		// Release reservations before the collector takes ownership of public events.
		execution.pending.clear()
		if err := execution.deliverPendingTools(ctx, toolEvents); err != nil {
			return event, err
		}
		event, _ = app.NewExecutionFinishEvent(app.ExecutionFinishToolCalls)
	} else {
		execution.pending.clear()
	}
	return event, nil
}

func (execution *sseExecution) deliverPendingTools(ctx context.Context, events []app.ExecutionEvent) error {
	for _, event := range events {
		if execution.collector != nil {
			if err := execution.collector.append(event); err != nil {
				execution.recordInternalFailure(ctx, execution.state.failure(app.ExecutionFailureAmbiguousTransport), executionInternalFailureConsumer)
				return err
			}
		} else if err := execution.consumer(event); err != nil {
			execution.recordInternalFailure(ctx, execution.state.failure(app.ExecutionFailureAmbiguousTransport), executionInternalFailureConsumer)
			return errExecutionStopped
		}
		execution.state.toolCallDelivered = true
	}
	return nil
}

func (execution *sseExecution) deliverActiveEvent(ctx context.Context, event app.ExecutionEvent) error {
	if execution.state.finished {
		execution.recordInternalFailure(ctx, newExecutionFailure(app.ExecutionFailureAmbiguousTransport), executionInternalFailureEventTranslationPostFinish)
		return errExecutionTranslation
	}
	if event.Kind() == app.ExecutionEventFinish {
		execution.state.finished = true
	}
	if execution.collector != nil {
		if eventCharge(event) > maxNonStreamEventBytes-execution.collector.bytes-execution.pending.bytes {
			execution.recordInternalFailure(ctx, execution.state.failure(app.ExecutionFailureAmbiguousTransport), executionInternalFailureConsumer)
			return errExecutionCollectorLimit
		}
		if err := execution.collector.append(event); err != nil {
			execution.recordInternalFailure(ctx, execution.state.failure(app.ExecutionFailureAmbiguousTransport), executionInternalFailureConsumer)
			return err
		}
		// Establish terminality on the collector (non-stream) path once
		// downstream has accepted the response.
		if event.Kind() == app.ExecutionEventFinish && execution.account.Kind.String() == personalKind {
			execution.state.terminalCommitted = true
		}
		return nil
	}
	if err := execution.consumer(event); err != nil {
		execution.recordInternalFailure(ctx, execution.state.failure(app.ExecutionFailureAmbiguousTransport), executionInternalFailureConsumer)
		return errExecutionStopped
	}
	switch event.Kind() {
	case app.ExecutionEventContent:
		execution.state.contentDelivered = true
	case app.ExecutionEventToolCall:
		execution.state.toolCallDelivered = true
	case app.ExecutionEventFinish:
		if execution.account.Kind.String() == personalKind && execution.request.Stream() {
			execution.state.terminalCommitted = true
		}
	}
	return nil
}

func (execution *sseExecution) consumePostFinish(ctx context.Context, data []byte) error {
	state := execution.state
	observations := execution.executor.observations
	if !state.postFinishObserved {
		state.postFinishObserved = true
		observations.recordPostFinish(executionObservationResponses, 1)
	}
	budgetExceeded := state.postFinishChunks >= maxPersonalPostFinishChunks ||
		len(data) > maxPersonalPostFinishBytes-state.postFinishBytes
	if !budgetExceeded {
		state.postFinishChunks++
		state.postFinishBytes += len(data)
		observations.recordPostFinish(executionObservationChunks, 1)
		observations.recordPostFinish(executionObservationBytes, uint64(len(data)))
	}

	chunk, translateErr := translatePersonalGoogleExecutionEvent(data)
	defer chunk.dispose()
	state.suppressedThoughtParts += chunk.suppressedThoughtParts
	if translateErr != nil {
		observations.recordPostFinish(executionObservationTranslationRejected, 1)
		return execution.rejectTranslation(ctx, translateErr)
	}
	if chunk.providerError != nil {
		execution.invalidateProjectOnProviderError(*chunk.providerError)
		observations.recordPostFinish(executionObservationProviderErrorRejected, 1)
		return execution.rejectProviderError(ctx, *chunk.providerError)
	}
	if len(chunk.tools) > 0 {
		return execution.rejectPostFinishTools(ctx, chunk.tools)
	}
	if budgetExceeded {
		execution.recordBudgetExhausted()
		return errExecutionPostFinishLimit
	}
	if err := execution.deliverPostFinishItems(ctx, chunk.items); err != nil {
		return err
	}
	if ctx.Err() != nil {
		execution.recordInternalFailure(ctx, state.contextFailure(ctx), executionInternalFailureContext)
		return ctx.Err()
	}
	if state.postFinishChunks == maxPersonalPostFinishChunks || state.postFinishBytes == maxPersonalPostFinishBytes {
		execution.recordBudgetExhausted()
		return errExecutionPostFinishLimit
	}
	return nil
}

func (execution *sseExecution) rejectPostFinishTools(ctx context.Context, tools []googleToolCall) error {
	execution.executor.observations.recordPostFinish(executionObservationToolRejected, 1)
	declared := make(map[string]struct{}, len(execution.request.Tools()))
	for _, declaration := range execution.request.Tools() {
		declared[declaration.Name().String()] = struct{}{}
	}
	for index := range tools {
		if _, ok := declared[tools[index].name.String()]; !ok {
			execution.setCallbackFailure(ctx, newExecutionFailure(app.ExecutionFailureAmbiguousTransport), executionInternalFailureUndeclaredTool)
			return errExecutionStopped
		}
	}
	if _, err := responseContinuationBinding(execution.account, execution.request.Model().Variant().UpstreamExecutionModelID(), execution.identity); err != nil {
		execution.setCallbackFailure(ctx, newExecutionFailure(app.ExecutionFailureAmbiguousTransport), executionInternalFailureContinuation)
		return errExecutionStopped
	}
	execution.setCallbackFailure(ctx, newExecutionFailure(app.ExecutionFailureAmbiguousTransport), executionInternalFailurePostFinishTool)
	return errExecutionStopped
}

func (execution *sseExecution) deliverPostFinishItems(ctx context.Context, items []executionChunkItem) error {
	eventCount := 0
	for _, item := range items {
		if item.isTool {
			execution.executor.observations.recordPostFinish(executionObservationToolRejected, 1)
			execution.setCallbackFailure(ctx, newExecutionFailure(app.ExecutionFailureAmbiguousTransport), executionInternalFailurePostFinishTool)
			return errExecutionStopped
		}
		eventCount++
		switch item.event.Kind() {
		case app.ExecutionEventContent:
			execution.executor.observations.recordPostFinish(executionObservationContentDropped, 1)
		case app.ExecutionEventUsage:
			if execution.collector != nil {
				if err := execution.collector.append(item.event); err != nil {
					execution.recordInternalFailure(ctx, execution.state.failure(app.ExecutionFailureAmbiguousTransport), executionInternalFailureConsumer)
					return errExecutionStopped
				}
			} else if err := execution.consumer(item.event); err != nil {
				execution.recordInternalFailure(ctx, execution.state.failure(app.ExecutionFailureAmbiguousTransport), executionInternalFailureConsumer)
				return errExecutionStopped
			}
			execution.executor.observations.recordPostFinish(executionObservationUsageForwarded, 1)
		case app.ExecutionEventFinish:
			execution.executor.observations.recordPostFinish(executionObservationDuplicateFinishDropped, 1)
		default:
			execution.recordInternalFailure(ctx, newExecutionFailure(app.ExecutionFailureAmbiguousTransport), executionInternalFailureEventTranslationUnexpectedKind)
			return errExecutionTranslation
		}
	}
	if eventCount == 0 {
		execution.executor.observations.recordPostFinish(executionObservationNoEvent, 1)
	}
	return nil
}

func (execution *sseExecution) complete(ctx context.Context, err error) app.ExecutionFailure {
	state := execution.state
	if _, present := execution.callbackFailure.Fact(); present {
		return state.projectFailure(execution.callbackFailure)
	}
	if errors.Is(err, errExecutionPostFinishLimit) && state.terminalCommitted && ctx.Err() == nil {
		err = nil
	}
	if err != nil {
		failure := state.contextFailure(ctx)
		if !execution.internalFailureRecorded {
			observed := newExecutionFailure(app.ExecutionFailureAmbiguousTransport)
			stage := executionInternalFailureStreamAborted
			if ctx.Err() != nil {
				observed, stage = failure, executionInternalFailureContext
			}
			execution.recordInternalFailure(ctx, observed, stage)
		}
		return state.projectFailure(execution.recordedFailure)
	}
	if !state.started {
		return newExecutionFailure(app.ExecutionFailureAmbiguousTransport)
	}
	if !state.finished {
		execution.recordInternalFailure(ctx, newExecutionFailure(app.ExecutionFailureAmbiguousTransport), executionInternalFailureMissingFinish)
		return newExecutionFailure(app.ExecutionFailureResponseStarted)
	}
	if execution.collector != nil {
		for _, event := range execution.collector.events {
			if err := execution.consumer(event); err != nil {
				execution.recordInternalFailure(ctx, state.failure(app.ExecutionFailureAmbiguousTransport), executionInternalFailureConsumer)
				return newExecutionFailure(app.ExecutionFailureResponseStarted)
			}
			if event.Kind() == app.ExecutionEventContent {
				state.contentDelivered = true
			}
		}
	}
	if state.contentDelivered {
		execution.executor.observations.recordResponseShape(executionResponseShapeContentProduced)
	} else if state.suppressedThoughtParts > 0 {
		execution.executor.observations.recordResponseShape(executionResponseShapeThoughtOnlySuppressed)
	} else {
		execution.executor.observations.recordResponseShape(executionResponseShapeEmptyNoParts)
	}
	return app.NoExecutionFailure()
}
