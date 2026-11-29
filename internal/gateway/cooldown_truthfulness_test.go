package gateway

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/core/models"
	corerouter "github.com/abenzerps/w8ro/internal/core/router"
)

type cooldownTruthfulnessExecutor struct {
	mu    sync.Mutex
	calls int
	t     *testing.T
}

func (executor *cooldownTruthfulnessExecutor) Execute(
	_ context.Context,
	_ accounts.Account,
	request app.ExecutionRequest,
	consumer app.ExecutionEventConsumer,
) app.ExecutionFailure {
	executor.mu.Lock()
	executor.calls++
	call := executor.calls
	executor.mu.Unlock()
	if call == 1 {
		failure, err := app.NewRateLimitedExecutionFailure(nil)
		if err != nil {
			executor.t.Fatal(err)
		}
		return failure
	}
	content, err := app.NewExecutionContentEvent("cooldown-reopened")
	if err != nil {
		executor.t.Fatal(err)
	}
	if err := consumer(content); err != nil {
		executor.t.Fatal(err)
	}
	finish, err := app.NewExecutionFinishEvent(app.ExecutionFinishStop)
	if err != nil {
		executor.t.Fatal(err)
	}
	if err := consumer(finish); err != nil {
		executor.t.Fatal(err)
	}
	return app.NoExecutionFailure()
}

func (executor *cooldownTruthfulnessExecutor) callCount() int {
	executor.mu.Lock()
	defer executor.mu.Unlock()
	return executor.calls
}

type cooldownKnownResetExecutor struct {
	mu    sync.Mutex
	reset time.Time
	fail  bool
}

func (executor *cooldownKnownResetExecutor) Execute(
	_ context.Context,
	_ accounts.Account,
	request app.ExecutionRequest,
	_ app.ExecutionEventConsumer,
) app.ExecutionFailure {
	executor.mu.Lock()
	defer executor.mu.Unlock()
	reset := executor.reset
	if !executor.fail {
		executor.fail = true
		failure, err := app.NewRateLimitedExecutionFailure(&reset)
		if err != nil {
			panic(err)
		}
		return failure
	}
	return app.NoExecutionFailure()
}

func cooldownChatFixture(
	t *testing.T,
	accountID string,
	familyValue string,
	hostValue string,
	providerModelValue string,
	created time.Time,
) chatFixture {
	t.Helper()
	account, _ := controlAccountFixture(t, accountID, false, created)
	family, err := models.ParseFamilyID(familyValue)
	if err != nil {
		t.Fatal(err)
	}
	host, err := models.ParseHostModelID(hostValue)
	if err != nil {
		t.Fatal(err)
	}
	providerModel, err := models.ParseProviderModelID(providerModelValue)
	if err != nil {
		t.Fatal(err)
	}
	upstream, err := models.ParseUpstreamExecutionModelID("cooldown-upstream-" + familyValue)
	if err != nil {
		t.Fatal(err)
	}
	display, _ := models.ParseDisplayName("Cooldown Model")
	contextLimit, _ := models.NewTokenLimit(4096)
	outputLimit, _ := models.NewTokenLimit(256)
	variant, err := models.NewServingVariant(models.ServingVariantInput{
		HostModelID: host, ProviderModelID: providerModel, UpstreamExecutionModelID: upstream,
		FamilyID: family, DisplayName: display,
		Capabilities:      []models.Capability{models.CapabilityText},
		ContextTokenLimit: contextLimit, OutputTokenLimit: outputLimit,
		Freshness: models.FreshnessFresh,
	})
	if err != nil {
		t.Fatal(err)
	}
	identity, err := app.NewExecutionModelIdentity(account.ProviderID, variant)
	if err != nil {
		t.Fatal(err)
	}
	variants, err := models.NewServingVariants([]models.ServingVariant{variant})
	if err != nil {
		t.Fatal(err)
	}
	accessor := &controlVariantAccessor{
		host: host,
		byAccount: map[accounts.AccountID]models.ServingVariants{
			account.ID: variants,
		},
	}
	return chatFixture{
		account: account, host: host, identity: identity, variants: accessor,
		resolution: HostModelResolution{
			Identity: identity, AvailableAccounts: []accounts.Account{account}, Variants: accessor,
		},
	}
}

func cooldownChatRequest(host string, stream bool) string {
	return `{"model":"` + host + `","messages":[{"role":"user","content":"hello"}],"stream":` +
		strconvBool(stream) + `}`
}

func TestChatCooldownTruthfulnessGatewayRoundTrip(t *testing.T) {
	now := controlTestTime()
	// Isolation is proven on the SAME AccountID: while family X is in
	// cooldown, the same account's family Y request must execute (200) and a
	// repeated family X request must stay H/503 without an executor call.
	fixtureX := cooldownChatFixture(
		t, "cooldown-account", "cooldown-family-x", "cooldown-host-x", "cooldown-provider-x",
		now.Add(-2*time.Hour),
	)
	fixtureY := cooldownChatFixture(
		t, "cooldown-account", "cooldown-family-y", "cooldown-host-y", "cooldown-provider-y",
		now.Add(-2*time.Hour),
	)
	routing, err := corerouter.NewRouter(func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	executor := &cooldownTruthfulnessExecutor{t: t}
	useCase, err := app.NewChatExecutionUseCase(routing, executor)
	if err != nil {
		t.Fatal(err)
	}
	resolver := &chatResolverFake{resolution: fixtureX.resolution, found: true}
	server := chatTestServer(
		t,
		&controlKeyProvider{key: []byte(controlTestKey)},
		resolver,
		useCase,
		StatusReady,
	)
	server.now = func() time.Time { return now }
	authorization := []string{"Bearer " + controlTestKey}

	first := serveGateway(
		server,
		http.MethodPost,
		chatCompletionsPath,
		cooldownChatRequest("cooldown-host-x", false),
		authorization,
	)
	assertGatewayResponse(t, first, http.StatusServiceUnavailable, testOpenAIErrorBody(codeServerError))
	if got := first.Header().Get(retryAfterHeader); got != "" {
		t.Fatalf("first Retry-After = %q, want absent", got)
	}

	immediate := serveGateway(
		server,
		http.MethodPost,
		chatCompletionsPath,
		cooldownChatRequest("cooldown-host-x", true),
		authorization,
	)
	assertGatewayResponse(t, immediate, http.StatusServiceUnavailable, testOpenAIErrorBody(codeServerError))
	if got := immediate.Header().Get(retryAfterHeader); got != "" {
		t.Fatalf("immediate retry Retry-After = %q, want absent", got)
	}
	if got := executor.callCount(); got != 1 {
		t.Fatalf("executor calls during active cooldown = %d, want 1", got)
	}

	resolver.resolution = fixtureY.resolution
	isolated := serveGateway(
		server,
		http.MethodPost,
		chatCompletionsPath,
		cooldownChatRequest("cooldown-host-y", false),
		authorization,
	)
	if isolated.Code != http.StatusOK {
		t.Fatalf("isolated family status = %d, want 200: %q", isolated.Code, isolated.Body.String())
	}
	if got := executor.callCount(); got != 2 {
		t.Fatalf("executor calls after isolated family = %d, want 2", got)
	}

	resolver.resolution = fixtureX.resolution
	still := serveGateway(
		server,
		http.MethodPost,
		chatCompletionsPath,
		cooldownChatRequest("cooldown-host-x", false),
		authorization,
	)
	assertGatewayResponse(t, still, http.StatusServiceUnavailable, testOpenAIErrorBody(codeServerError))
	if got := still.Header().Get(retryAfterHeader); got != "" {
		t.Fatalf("family X cooldown after isolation Retry-After = %q, want absent", got)
	}

	now = now.Add(15 * time.Minute)
	reopened := serveGateway(
		server,
		http.MethodPost,
		chatCompletionsPath,
		cooldownChatRequest("cooldown-host-x", false),
		authorization,
	)
	if reopened.Code != http.StatusOK {
		t.Fatalf("reopened status = %d, want 200: %q", reopened.Code, reopened.Body.String())
	}
	if got := executor.callCount(); got != 3 {
		t.Fatalf("executor calls after expiry = %d, want 3", got)
	}
}

func TestChatKnownResetBriefLimitRetryAfterFollowsRouterHorizon(t *testing.T) {
	now := controlTestTime()
	fixture := cooldownChatFixture(
		t, "cooldown-account-x", "cooldown-family-x", "cooldown-host-x", "cooldown-provider-x",
		now.Add(-2*time.Hour),
	)
	routing, err := corerouter.NewRouter(func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	executor := &cooldownKnownResetExecutor{reset: now.Add(30 * time.Second)}
	useCase, err := app.NewChatExecutionUseCase(routing, executor)
	if err != nil {
		t.Fatal(err)
	}
	server := chatTestServer(
		t,
		&controlKeyProvider{key: []byte(controlTestKey)},
		&chatResolverFake{resolution: fixture.resolution, found: true},
		useCase,
		StatusReady,
	)
	server.now = func() time.Time { return now }

	response := serveGateway(
		server,
		http.MethodPost,
		chatCompletionsPath,
		cooldownChatRequest("cooldown-host-x", false),
		[]string{"Bearer " + controlTestKey},
	)
	assertGatewayResponse(t, response, http.StatusTooManyRequests, testOpenAIErrorBody(codeRateLimited))
	if got := response.Header().Get(retryAfterHeader); got != "90" {
		t.Fatalf("known reset Retry-After = %q, want 90", got)
	}
}

func TestRetryAfterSecondsFailClosedAgainstInvalidClockAndReset(t *testing.T) {
	now := time.Date(2026, 7, 27, 12, 0, 0, 0, time.UTC)
	reset := now.Add(10 * time.Minute)
	tests := []struct {
		name  string
		reset time.Time
		now   func() time.Time
		want  int
		ok    bool
	}{
		{name: "valid future UTC", reset: reset, now: func() time.Time { return now }, want: 600, ok: true},
		{name: "ceiling of positive remaining", reset: now.Add(90*time.Second + 250*time.Millisecond), now: func() time.Time { return now }, want: 91, ok: true},
		{name: "nil clock", reset: reset, now: nil},
		{name: "zero clock", reset: reset, now: func() time.Time { return time.Time{} }},
		{name: "zero reset", reset: time.Time{}, now: func() time.Time { return now }},
		{name: "non-UTC reset", reset: now.Add(30 * time.Second).In(time.FixedZone("UTC", 0)), now: func() time.Time { return now }},
		{name: "past reset", reset: now.Add(-time.Minute), now: func() time.Time { return now }},
		{name: "zero remaining", reset: now, now: func() time.Time { return now }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, ok := retryAfterSeconds(test.reset, test.now)
			if ok != test.ok || got != test.want {
				t.Fatalf("retryAfterSeconds = (%d, %v), want (%d, %v)", got, ok, test.want, test.ok)
			}
		})
	}
}
