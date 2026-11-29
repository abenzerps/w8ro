package app

import (
	"fmt"
	"testing"

	"github.com/abenzerps/w8ro/internal/core/accounts"
	corerouter "github.com/abenzerps/w8ro/internal/core/router"
)

type preferredRuntimeExecutor struct {
	*runtimeChatExecutor
	preferred accounts.AccountID
	present   bool
	queries   int
	provider  accounts.ProviderID
	ids       []string
}

func TestCurrentTurnCallIDsWithoutCallsAllocatesNothing(t *testing.T) {
	request := executionRequestFixture(t, false, nil)
	request.messages = request.messages[:1]
	assistant, err := NewExecutionMessage(ExecutionRoleAssistant, []ExecutionContent{mustRuntimeText(t, "plain answer")})
	if err != nil {
		t.Fatal(err)
	}
	for _, oldToolHistory := range []bool{false, true} {
		t.Run(fmt.Sprintf("old_tool_history=%v", oldToolHistory), func(t *testing.T) {
			current := request
			if oldToolHistory {
				current = executionRequestFixture(t, false, nil)
				name, _ := ParseToolName("weather")
				result, _ := NewToolResult("call-1", name, "sunny")
				content, _ := NewToolResultExecutionContent(result)
				tool, _ := NewExecutionMessage(ExecutionRoleTool, []ExecutionContent{content})
				current.messages = append(current.messages, tool)
				current.messages = append(current.messages, request.messages[0])
			}
			current.messages = append(current.messages, assistant)
			var ids []string
			allocations := testing.AllocsPerRun(1000, func() {
				ids = current.currentTurnCallIDs()
			})
			if len(ids) != 0 || allocations != 0 {
				t.Fatalf("no current calls: ids=%v allocations=%v, want 0/0", ids, allocations)
			}
		})
	}
}

func (executor *preferredRuntimeExecutor) PreferredAccount(provider accounts.ProviderID, ids []string) (accounts.AccountID, bool) {
	executor.queries++
	executor.provider = provider
	executor.ids = append([]string(nil), ids...)
	return executor.preferred, executor.present
}

func TestChatExecutionCurrentTurnAccountPreference(t *testing.T) {
	for _, scenario := range []string{"preferred", "cooldown", "disabled", "absent", "failover", "refusal", "exact", "no_current_calls", "event_stops_failover"} {
		t.Run(scenario, func(t *testing.T) {
			fixture := newRuntimeChatFixture(t, nil)
			// An older account A turn must not enter the B preference query.
			request := fixture.request
			messages := request.Messages()[:1]
			name, _ := ParseToolName("weather")
			args, _ := NewToolArguments([]byte(`{}`))
			for _, id := range []string{"old-account-a", "current-account-b"} {
				call, _ := NewToolCall(id, name, args)
				callContent, _ := NewToolCallExecutionContent(call)
				message, err := NewExecutionMessage(ExecutionRoleAssistant, []ExecutionContent{callContent})
				if err != nil {
					t.Fatal(err)
				}
				messages = append(messages, message)
				result, _ := NewToolResult(id, name, "ok")
				resultContent, _ := NewToolResultExecutionContent(result)
				tool, _ := NewExecutionMessage(ExecutionRoleTool, []ExecutionContent{resultContent})
				messages = append(messages, tool)
				if id == "old-account-a" {
					user, _ := NewExecutionMessage(ExecutionRoleUser, []ExecutionContent{mustRuntimeText(t, "new turn")})
					messages = append(messages, user)
				}
			}
			var exact *accounts.AccountID
			if scenario == "exact" {
				exact = &fixture.accountA.ID
			}
			if scenario == "no_current_calls" {
				messages = messages[:len(messages)-2]
			}
			request, err := NewExecutionRequest(ExecutionRequestInput{Model: request.Model(), Messages: messages, Tools: request.Tools(), Generation: request.Generation(), Stream: request.Stream(), ExactAccount: exact})
			if err != nil {
				t.Fatal(err)
			}
			if err := fixture.routing.ApplyActivation(fixture.accountA); err != nil {
				t.Fatal(err)
			}
			preferred := true
			first := fixture.accountB.ID
			switch scenario {
			case "absent", "exact", "no_current_calls":
				first = fixture.accountA.ID
			case "cooldown":
				fixture.routing.ApplyFailure(runtimeResolve(t, fixture)[1], corerouter.ExecutionFailureRateLimited, nil, false, []accounts.AccountID{fixture.accountB.ID})
				first = fixture.accountA.ID
			case "disabled":
				for i := range fixture.available {
					if fixture.available[i].ID == fixture.accountB.ID {
						fixture.available[i].ManualInactive = true
					}
				}
				first = fixture.accountA.ID
			}
			if scenario == "absent" {
				preferred = false
			}
			steps := []runtimeChatStep{{accountID: first, events: []ExecutionEvent{runtimeContentEvent(t, "ok"), runtimeFinishEvent(t)}, failure: NoExecutionFailure()}}
			if scenario == "failover" || scenario == "refusal" || scenario == "event_stops_failover" {
				steps[0].failure = runtimeFailure(t, ExecutionFailureDefinitivePreExecutionUnavailable)
				if scenario == "refusal" {
					steps[0].failure = runtimeFailure(t, ExecutionFailureUpstreamRefused)
				}
				if scenario == "failover" || scenario == "refusal" {
					steps[0].events = nil
				}
				steps = append(steps, runtimeChatStep{accountID: fixture.accountA.ID, events: []ExecutionEvent{runtimeContentEvent(t, "fallback"), runtimeFinishEvent(t)}, failure: NoExecutionFailure()})
			}
			executor := &preferredRuntimeExecutor{runtimeChatExecutor: &runtimeChatExecutor{steps: steps}, preferred: fixture.accountB.ID, present: preferred}
			useCase := runtimeChatUseCase(t, fixture.routing, executor)
			failure := useCase.Execute(t.Context(), request, fixture.available, fixture.accessor, func(ExecutionEvent) error { return nil })
			if scenario == "event_stops_failover" {
				assertRuntimeFailure(t, failure, ExecutionFailureResponseStarted)
			} else if failure.Validate() != nil || failure != NoExecutionFailure() {
				t.Fatalf("failure: %#v", failure)
			}
			wantCalls := []accounts.AccountID{first}
			if scenario == "failover" || scenario == "refusal" {
				wantCalls = append(wantCalls, fixture.accountA.ID)
			}
			assertRuntimeCalls(t, executor.runtimeChatExecutor, wantCalls...)
			if scenario == "exact" || scenario == "no_current_calls" {
				if executor.queries != 0 {
					t.Fatalf("unexpected preference query: %d", executor.queries)
				}
			} else if executor.queries != 1 || executor.provider != request.Model().ProviderID() || fmt.Sprint(executor.ids) != "[current-account-b]" {
				t.Fatalf("query: %d/%s/%v", executor.queries, executor.provider, executor.ids)
			}
		})
	}
}

func mustRuntimeText(t *testing.T, value string) ExecutionContent {
	t.Helper()
	content, err := NewTextExecutionContent(value)
	if err != nil {
		t.Fatal(err)
	}
	return content
}
