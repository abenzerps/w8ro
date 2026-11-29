package googlegemini

import (
	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
)

type pendingExecutionTool struct {
	name           app.ToolName
	arguments      []byte
	signature      []byte
	upstreamCallID []byte
}

type pendingExecutionTools struct {
	calls []pendingExecutionTool
	bytes int
}

func (pending *pendingExecutionTools) append(call *googleToolCall, collected int) error {
	arguments := call.arguments.JSON()
	charge := 512 + len(arguments) + len(call.signature) + len(call.upstreamCallID) + len(call.name.String())
	reservation := charge
	// Reserve the terminal event once for the entire pending batch.
	if len(pending.calls) == 0 {
		reservation += 256
	}
	if reservation > maxNonStreamEventBytes-collected-pending.bytes {
		clear(arguments)
		return errExecutionCollectorLimit
	}
	pending.calls = append(pending.calls, pendingExecutionTool{call.name, arguments, call.signature, call.upstreamCallID})
	call.signature, call.upstreamCallID = nil, nil // transfer sensitive byte ownership
	pending.bytes += reservation
	return nil
}

func (pending *pendingExecutionTools) clear() {
	for index := range pending.calls {
		call := &pending.calls[index]
		clear(call.arguments)
		clear(call.signature)
		clear(call.upstreamCallID)
		*call = pendingExecutionTool{}
	}
	pending.calls = nil
	pending.bytes = 0
}

func (executor *Executor) pendingToolEvents(calls []pendingExecutionTool, account accounts.Account, request app.ExecutionRequest, identity personalContinuationIdentity) ([]app.ExecutionEvent, app.ExecutionFailure) {
	binding, err := responseContinuationBinding(account, request.Model().Variant().UpstreamExecutionModelID(), identity)
	if err != nil {
		return nil, newExecutionFailure(app.ExecutionFailureAmbiguousTransport)
	}
	puts := make([]continuationPut, 0, len(calls))
	for _, call := range calls {
		puts = append(puts, continuationPut{binding: binding, name: call.name.String(), arguments: call.arguments, signature: call.signature, upstreamCallID: call.upstreamCallID})
	}
	ids, err := executor.continuations.putBatch(puts)
	if err != nil {
		return nil, newExecutionFailure(app.ExecutionFailureAmbiguousTransport)
	}
	events := make([]app.ExecutionEvent, 0, len(calls))
	for index, call := range calls {
		arguments, err := app.NewToolArguments(call.arguments)
		if err != nil {
			return nil, newExecutionFailure(app.ExecutionFailureAmbiguousTransport)
		}
		tool, err := app.NewToolCall(ids[index], call.name, arguments)
		if err != nil {
			return nil, newExecutionFailure(app.ExecutionFailureAmbiguousTransport)
		}
		event, err := app.NewExecutionToolCallEvent(tool)
		if err != nil {
			return nil, newExecutionFailure(app.ExecutionFailureAmbiguousTransport)
		}
		events = append(events, event)
	}
	return events, app.NoExecutionFailure()
}
