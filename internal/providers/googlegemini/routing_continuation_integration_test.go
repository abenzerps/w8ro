package googlegemini

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/core/models"
	corerouter "github.com/abenzerps/w8ro/internal/core/router"
)

func TestCompletedContinuationReturnsToNormalRouterCandidates(t *testing.T) {
	clock := &continuationTestClock{now: executionTestNow}
	source := executionTestAccount(t, personalKind, personalScope)
	alternate := testAccount(
		t,
		mustKind(t, personalKind),
		mustSubject(t, "routing-routing-alternate"),
		personalScope,
	)
	base := executionTestRequest(
		t, "gemini",
		source,
		"publishers/google/models/gemini-routing-routing",
		true,
		continuationTestTools(t),
	)
	store, err := newSignatureStore(clock.read, &incrementingEntropy{})
	if err != nil {
		t.Fatal(err)
	}
	name, _ := app.ParseToolName("lookup_weather")
	arguments, _ := app.NewToolArguments([]byte(`{"city":"Istanbul"}`))
	argumentBytes := arguments.JSON()
	publicIDs, err := store.putBatch([]continuationPut{{
		binding: continuationBinding{accountID: source.ID, upstream: base.Model().Variant().UpstreamExecutionModelID()},
		name:    name.String(), arguments: argumentBytes, signature: []byte(`"SENTINEL_ROUTING_SIGNATURE"`),
	}})
	clear(argumentBytes)
	if err != nil || len(publicIDs) != 1 {
		t.Fatal("could not prepare completed continuation evidence")
	}
	call, _ := app.NewToolCall(publicIDs[0], name, arguments)
	user := base.Messages()[0]
	assistant := assistantToolCallMessage(t, []app.ToolCall{call})
	result := toolResultMessage(t, []app.ToolCall{call}, []string{"sunny"})
	finalText, _ := app.NewTextExecutionContent("completed")
	finalAssistant, _ := app.NewExecutionMessage(app.ExecutionRoleAssistant, []app.ExecutionContent{finalText})
	newText, _ := app.NewTextExecutionContent("independent prompt")
	newUser, _ := app.NewExecutionMessage(app.ExecutionRoleUser, []app.ExecutionContent{newText})
	request := continuationRequest(t, base, []app.ExecutionMessage{
		user, assistant, result, finalAssistant, newUser,
	}, nil)

	translated, _, err := translateExecutionRequest(request, alternate, store)
	if err != nil {
		clear(translated)
		t.Fatalf("completed continuation retained an exact-account constraint: %v", err)
	}
	if bytes.Contains(translated, []byte(`"thoughtSignature":"SENTINEL_ROUTING_SIGNATURE"`)) ||
		bytes.Contains(translated, []byte(publicIDs[0])) {
		clear(translated)
		t.Fatal("completed history did not preserve private signature/public-ID separation")
	}
	clear(translated)

	routing, err := corerouter.NewRouter(clock.read)
	if err != nil {
		t.Fatal(err)
	}
	variant := base.Model().Variant()
	offering, err := corerouter.NewOfferingKey(base.Model().ProviderID(), variant.ProviderModelID())
	if err != nil {
		t.Fatal(err)
	}
	accessor := routingVariantAccessor{
		host:      variant.HostModelID(),
		byAccount: routingServingVariants(t, variant, source.ID, alternate.ID),
	}
	initial, err := routing.ResolveCandidates(offering, []accounts.Account{alternate}, accessor, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := routing.ApplySuccess(initial[0]); err != nil {
		t.Fatal(err)
	}
	candidates, err := routing.ResolveCandidates(
		offering,
		[]accounts.Account{source, alternate},
		accessor,
		true,
	)
	if err != nil || len(candidates) != 2 || candidates[0].Account().ID != alternate.ID {
		t.Fatalf("independent prompt did not return to normal candidate routing: %v", err)
	}

	if _, ok := parseExecutionRetryAfter("2764801", clock.read()); ok {
		t.Fatal("invalid Retry-After unexpectedly produced a reset")
	}
	sourceCandidate := candidates[1]
	failover, reason := routing.ApplyFailure(
		sourceCandidate,
		corerouter.ExecutionFailureRateLimited,
		nil,
		false,
		[]accounts.AccountID{source.ID},
	)
	if !failover || reason != corerouter.ExecutionFailureRateLimited {
		t.Fatal("ignored Retry-After did not enter unknown-reset soft probe")
	}
	candidates, err = routing.ResolveCandidates(
		offering,
		[]accounts.Account{source, alternate},
		accessor,
		true,
	)
	if err != nil || len(candidates) != 1 || candidates[0].Account().ID != alternate.ID {
		t.Fatal("unknown-reset cooldown did not suppress the source account")
	}
	clock.advance(15 * time.Minute)
	candidates, err = routing.ResolveCandidates(
		offering,
		[]accounts.Account{source, alternate},
		accessor,
		true,
	)
	if err != nil || len(candidates) != 2 {
		t.Fatal("unknown-reset soft probe did not reopen after fifteen minutes")
	}
	if reset, ok := parseExecutionRetryAfter(
		executionTestNow.Add(24*time.Hour).Format(http.TimeFormat), executionTestNow,
	); !ok || !reset.Equal(executionTestNow.Add(24*time.Hour)) || reset.Location() != time.UTC {
		t.Fatal("24-hour IMF-fixdate was not normalized to UTC")
	}
}

// TestExecutorConcurrentPersonalAccountIsolation runs two distinct Personal
// accounts — same canonical scope, different provider identities — concurrently and
// proves every continuation binding stays with its own account.
func TestExecutorConcurrentPersonalAccountIsolation(t *testing.T) {
	first := testAccount(
		t,
		mustKind(t, personalKind),
		mustSubject(t, "routing-concurrent-first"),
		personalScope,
	)
	second := testAccount(
		t,
		mustKind(t, personalKind),
		mustSubject(t, "routing-concurrent-second"),
		personalScope,
	)
	if first.ID == second.ID {
		t.Fatal("the isolation fixture collapsed into a single account identity")
	}
	tools := continuationTestTools(t)
	requests := map[accounts.AccountID]app.ExecutionRequest{
		first.ID:  executionTestRequest(t, "gemini", first, "gemini-routing-first", true, tools),
		second.ID: executionTestRequest(t, "gemini", second, "gemini-routing-second", true, tools),
	}
	credentials := &routingCredentialPort{accounts: map[accounts.AccountID]accounts.Account{
		first.ID:  first,
		second.ID: second,
	}}
	transport, err := NewHTTPTransport(personalProjectRoundTrip(func(request *http.Request) (*http.Response, error) {
		if request.URL.String() == personalLoadCodeAssistEndpoint {
			return response(http.StatusOK, `{"cloudaicompanionProject":"personal-project"}`), nil
		}
		payload := "{\"candidates\":[{\"content\":{\"parts\":[" +
			"{\"functionCall\":{\"name\":\"lookup_weather\",\"args\":{\"city\":\"Istanbul\"}}," +
			"\"thoughtSignature\":\"SENTINEL_ROUTING_CONCURRENT_SIGNATURE\"}" +
			"]},\"finishReason\":\"STOP\"}]}"
		if request.URL.String() == personalExecutionEndpoint {
			payload = "{\"response\":" + payload + "}"
		}
		return response(http.StatusOK, "data: "+payload+"\n\n"), nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	executor, err := newExecutorWithEntropy(credentials, transport, func() time.Time {
		return executionTestNow
	}, &incrementingEntropy{})
	if err != nil {
		t.Fatal(err)
	}

	type result struct {
		accountID accounts.AccountID
		callID    string
		failure   app.ExecutionFailure
		events    int
		leaked    bool
	}
	results := make(chan result, 24)
	var wait sync.WaitGroup
	for worker := range 24 {
		account := first
		if worker%2 == 1 {
			account = second
		}
		wait.Add(1)
		go func() {
			defer wait.Done()
			outcome := result{accountID: account.ID}
			outcome.failure = executor.Execute(
				context.Background(), account, requests[account.ID], func(event app.ExecutionEvent) error {
					outcome.events++
					outcome.leaked = outcome.leaked || strings.Contains(
						fmt.Sprintf("%#v", event), "SENTINEL_ROUTING_CONCURRENT_SIGNATURE",
					)
					if call, ok := event.ToolCall(); ok {
						outcome.callID = call.ID()
					}
					return nil
				},
			)
			results <- outcome
		}()
	}
	wait.Wait()
	close(results)
	seenIDs := make(map[string]struct{}, 24)
	observed := make(map[accounts.AccountID]int, 2)
	for outcome := range results {
		if fact, present := outcome.failure.Fact(); present {
			t.Fatalf("concurrent execution failed for %s: %s", outcome.accountID, fact)
		}
		if outcome.events != 2 || outcome.leaked || !validPublicToolCallID(outcome.callID) {
			t.Fatal("concurrent execution crossed normalized/signature boundaries")
		}
		if _, duplicate := seenIDs[outcome.callID]; duplicate {
			t.Fatal("cryptographic tool-call ID collided across concurrent executions")
		}
		seenIDs[outcome.callID] = struct{}{}
		observed[outcome.accountID]++
		snapshot, found := executor.continuations.lookup(outcome.callID)
		if !found || snapshot.binding.accountID != outcome.accountID {
			snapshot.dispose()
			t.Fatal("continuation store crossed account bindings")
		}
		snapshot.dispose()
	}
	if observed[first.ID] != 12 || observed[second.ID] != 12 {
		t.Fatalf("per-account execution counts = %d/%d, want 12/12",
			observed[first.ID], observed[second.ID])
	}
}

func TestContinuationCredentialGenerationChangePreservesSignature(t *testing.T) {
	original := executionTestAccount(t, personalKind, personalScope)
	base := executionTestRequest(
		t, "gemini",
		original,
		"publishers/google/models/gemini-routing-generation",
		true,
		continuationTestTools(t),
	)
	store, err := newSignatureStore(func() time.Time { return executionTestNow }, &incrementingEntropy{})
	if err != nil {
		t.Fatal(err)
	}
	weather, _ := app.ParseToolName("lookup_weather")
	clockTool, _ := app.ParseToolName("lookup_time")
	arguments, _ := app.NewToolArguments([]byte(`{"city":"Istanbul"}`))
	argumentBytes := arguments.JSON()
	publicIDs, err := store.putBatch([]continuationPut{
		{
			binding: continuationBinding{accountID: original.ID, upstream: base.Model().Variant().UpstreamExecutionModelID()}, name: weather.String(),
			arguments: argumentBytes, signature: []byte(`"signature-zero"`),
		},
		{
			binding: continuationBinding{accountID: original.ID, upstream: base.Model().Variant().UpstreamExecutionModelID()}, name: clockTool.String(),
			arguments: argumentBytes, signature: []byte(`"signature-one"`),
		},
	})
	clear(argumentBytes)
	if err != nil || len(publicIDs) != 2 {
		t.Fatal("could not prepare generation/step evidence")
	}
	calls := make([]app.ToolCall, 0, 2)
	for index, name := range []app.ToolName{weather, clockTool} {
		call, callErr := app.NewToolCall(publicIDs[index], name, arguments)
		if callErr != nil {
			t.Fatal(callErr)
		}
		calls = append(calls, call)
	}
	user := base.Messages()[0]
	stepMismatch := continuationRequest(t, base, []app.ExecutionMessage{
		user,
		assistantToolCallMessage(t, calls),
		toolResultMessage(t, calls, []string{"sunny", "12:00"}),
	}, &original.ID)
	translated, _, err := translateExecutionRequest(stepMismatch, original, store)
	clear(translated)
	if err != nil {
		t.Fatalf("independent tool records rejected: %v", err)
	}

	oneCall := []app.ToolCall{calls[0]}
	continuation := continuationRequest(t, base, []app.ExecutionMessage{
		user,
		assistantToolCallMessage(t, oneCall),
		toolResultMessage(t, oneCall, []string{"sunny"}),
	}, &original.ID)
	generation, _ := accounts.NewGeneration(original.CredentialGeneration.Uint64() + 1)
	refreshed := original
	refreshed.CredentialGeneration = generation
	credentials := &routingCredentialPort{accounts: map[accounts.AccountID]accounts.Account{
		refreshed.ID: refreshed,
	}}
	providerCalls := 0
	var providerMu sync.Mutex
	transport, _ := NewHTTPTransport(personalProjectRoundTrip(func(request *http.Request) (*http.Response, error) {
		providerMu.Lock()
		providerCalls++
		providerMu.Unlock()
		body, err := io.ReadAll(request.Body)
		if err != nil || !bytes.Contains(body, []byte(`"thoughtSignature":"signature-zero"`)) {
			t.Error("generation change lost real signature")
		}
		clear(body)
		return response(http.StatusOK, "data: "+`{"response":{"candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}]}}`+"\n\n"), nil
	}))
	executor, err := newExecutorWithStore(credentials, transport, func() time.Time {
		return executionTestNow
	}, store)
	if err != nil {
		t.Fatal(err)
	}
	failures := make(chan app.ExecutionFailure, 32)
	var wait sync.WaitGroup
	for range 32 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			failures <- executor.Execute(
				context.Background(), refreshed, continuation, func(app.ExecutionEvent) error { return nil },
			)
		}()
	}
	wait.Wait()
	close(failures)
	for failure := range failures {
		if fact, present := failure.Fact(); present {
			t.Fatalf("generation change failed: %q", fact)
		}
	}
	providerMu.Lock()
	defer providerMu.Unlock()
	if providerCalls != 32 {
		t.Fatalf("generation change executions=%d, want 32", providerCalls)
	}
}

func TestAllocationBoundariesAreExactAndFailClosed(t *testing.T) {
	account := executionTestAccount(t, personalKind, personalScope)
	request := executionTestRequest(
		t, "gemini", account, "publishers/google/models/gemini-routing-bounds", true, nil,
	)
	errorJSON := `{"error":{"status":"INVALID_ARGUMENT","message":"quota exceeded"}}`
	exactErrorBody := errorJSON + strings.Repeat(" ", maxExecutionErrorBytes-len(errorJSON))
	for _, test := range []struct {
		name string
		body string
		want app.ExecutionFailureFact
	}{
		{name: "exact 64 KiB structured", body: exactErrorBody, want: app.ExecutionFailureRateLimited},
		{name: "over 64 KiB status only", body: exactErrorBody + " ", want: app.ExecutionFailureInvalidRequest},
	} {
		t.Run(test.name, func(t *testing.T) {
			transport, _ := NewHTTPTransport(personalProjectRoundTrip(func(*http.Request) (*http.Response, error) {
				return response(http.StatusBadRequest, test.body), nil
			}))
			failure := executionTestExecutor(t, account, transport).Execute(
				context.Background(), account, request, func(app.ExecutionEvent) error { return nil },
			)
			if fact, _ := failure.Fact(); fact != test.want {
				t.Fatalf("error-body boundary fact = %q, want %q", fact, test.want)
			}
		})
	}

	prefix := `{"candidates":[{"content":{"parts":[{"text":"`
	suffix := `"}]},"finishReason":"STOP"}]}`
	exactPayload := prefix + strings.Repeat(
		"x", maxSSEExecutionEventBytes-len("data: ")-len(prefix)-len(suffix),
	) + suffix
	for _, test := range []struct {
		name string
		body string
		want app.ExecutionFailureFact
	}{
		{name: "exact 1 MiB line", body: "data: " + exactPayload + "\n\n"},
		{
			name: "over 1 MiB pre event", body: "data: " + exactPayload + "x\n\n",
			want: app.ExecutionFailureAmbiguousTransport,
		},
		{
			name: "over 1 MiB post event",
			body: "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"started\"}]}}]}\n\n" +
				"data: " + exactPayload + "x\n\n",
			want: app.ExecutionFailureResponseStarted,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			transport, _ := NewHTTPTransport(personalProjectRoundTrip(func(*http.Request) (*http.Response, error) {
				return response(http.StatusOK, test.body), nil
			}))
			failure := executionTestExecutor(t, account, transport).Execute(
				context.Background(), account, request, func(app.ExecutionEvent) error { return nil },
			)
			fact, present := failure.Fact()
			if test.want == "" && present || test.want != "" && (!present || fact != test.want) {
				t.Fatalf("SSE boundary fact = %q, want %q", fact, test.want)
			}
		})
	}

	collector := &executionCollector{}
	content, err := app.NewExecutionContentEvent(strings.Repeat("x", maxNonStreamEventBytes-256))
	if err != nil {
		t.Fatal(err)
	}
	if err := collector.append(content); err != nil || collector.bytes != maxNonStreamEventBytes {
		t.Fatalf("exact 16 MiB collector boundary rejected: %v", err)
	}
	if err := collector.append(app.NewExecutionUsageEvent(app.NewExecutionUsage(1, 1))); !errors.Is(err, errExecutionCollectorLimit) {
		t.Fatalf("over 16 MiB collector boundary accepted: %v", err)
	}
}

type routingCredentialPort struct {
	accounts map[accounts.AccountID]accounts.Account
}

func (port *routingCredentialPort) UseCredential(
	ctx context.Context,
	accountID accounts.AccountID,
	consumer app.CredentialUseConsumer,
) error {
	account, ok := port.accounts[accountID]
	if !ok || consumer == nil {
		return errors.New("routing_credential_unavailable")
	}
	token := []byte("SENTINEL_ROUTING_ACCESS_TOKEN")
	defer clear(token)
	return consumer(ctx, account, account.CredentialGeneration, token)
}

type routingVariantAccessor struct {
	host      models.HostModelID
	byAccount map[accounts.AccountID]models.ServingVariants
}

func (accessor routingVariantAccessor) HostModelID() models.HostModelID { return accessor.host }

func (accessor routingVariantAccessor) Variants(accountID accounts.AccountID) models.ServingVariants {
	return accessor.byAccount[accountID]
}

func routingServingVariants(
	t *testing.T,
	variant models.ServingVariant,
	accountIDs ...accounts.AccountID,
) map[accounts.AccountID]models.ServingVariants {
	t.Helper()
	result := make(map[accounts.AccountID]models.ServingVariants, len(accountIDs))
	for _, accountID := range accountIDs {
		variants, err := models.NewServingVariants([]models.ServingVariant{variant})
		if err != nil {
			t.Fatal(err)
		}
		result[accountID] = variants
	}
	return result
}
