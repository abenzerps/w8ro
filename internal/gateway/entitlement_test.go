package gateway

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	corerouter "github.com/abenzerps/w8ro/internal/core/router"
)

func TestModelEntitlementAndClientRejectionPublicErrors(t *testing.T) {
	for _, test := range []struct {
		fact   app.ExecutionFailureFact
		code   string
		status int
	}{
		{app.ExecutionFailureModelNotEntitled, codeUpstreamUnsupportedModel, http.StatusNotFound},
		{app.ExecutionFailureCompatibilityUpdateRequired, codeCompatibilityUpdateRequired, http.StatusBadRequest},
	} {
		response := httptest.NewRecorder()
		writeChatFailure(response, test.fact)
		if response.Code != test.status || response.Body.String() != testOpenAIErrorBody(test.code) || response.Header().Get("Retry-After") != "" {
			t.Fatalf("response=%d %q", response.Code, response.Body.String())
		}
	}
}

type exactEntitlementExecution struct {
	useCase *app.ChatExecutionUseCase
	account accounts.AccountID
}

func (execution exactEntitlementExecution) Execute(ctx context.Context, request app.ExecutionRequest, available []accounts.Account, variants corerouter.VariantAccessor, consume app.ExecutionEventConsumer) app.ExecutionFailure {
	exact, err := app.NewExecutionRequest(app.ExecutionRequestInput{Model: request.Model(), Messages: request.Messages(), Tools: request.Tools(), Generation: request.Generation(), Stream: request.Stream(), ExactAccount: &execution.account})
	if err != nil {
		failure, _ := app.NewExecutionFailure(app.ExecutionFailureInvalidRequest)
		return failure
	}
	return execution.useCase.Execute(ctx, exact, available, variants, consume)
}

func TestEntitlementResolutionRespectsAttentionAndExactAccountOverHTTP(t *testing.T) {
	for _, test := range []struct {
		name             string
		attention, exact bool
		status           int
		code             string
	}{
		{"attention", true, false, 400, codeAccountActionRequired},
		{"no-attention", false, false, 404, codeUpstreamUnsupportedModel},
		{"exact-account", false, true, 404, codeUpstreamUnsupportedModel},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%v", test.name, stream), func(t *testing.T) {
				now := time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC)
				fixture := cooldownChatFixture(t, "entitlement-a", "sentinel-family", "sentinel-host", "sentinel-model", now.Add(-time.Hour))
				fixture.resolution.AccountActionRequired = test.attention
				routing, _ := corerouter.NewRouter(func() time.Time { return now })
				offering, _ := corerouter.NewOfferingKey(fixture.account.ProviderID, fixture.identity.Variant().ProviderModelID())
				candidates, err := routing.ResolveCandidates(offering, fixture.resolution.AvailableAccounts, fixture.variants, true)
				if err != nil || len(candidates) != 1 {
					t.Fatal("candidate fixture failed", err)
				}
				routing.ApplyFailure(candidates[0], corerouter.ExecutionFailureModelNotEntitled, nil, false, []accounts.AccountID{fixture.account.ID})
				useCase, _ := app.NewChatExecutionUseCase(routing, &cooldownKnownResetExecutor{})
				var execution ChatExecution = useCase
				if test.exact {
					execution = exactEntitlementExecution{useCase: useCase, account: fixture.account.ID}
				}
				server := chatTestServer(t, &controlKeyProvider{key: []byte(controlTestKey)}, &chatResolverFake{resolution: fixture.resolution, found: true}, execution, StatusReady)
				response := serveGateway(server, http.MethodPost, chatCompletionsPath, cooldownChatRequest("sentinel-host", stream), []string{"Bearer " + controlTestKey})
				assertGatewayResponse(t, response, test.status, testOpenAIErrorBody(test.code))
				if response.Header().Get("Retry-After") != "" {
					t.Fatal("entitlement outcome leaked Retry-After")
				}
			})
		}
	}
}
