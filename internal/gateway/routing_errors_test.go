package gateway

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	corerouter "github.com/abenzerps/w8ro/internal/core/router"
)

func TestChatNoCandidateErrorsHaveExactBodiesAndHeaders(t *testing.T) {
	now := time.Date(2025, 11, 1, 12, 0, 0, 0, time.UTC)
	long := time.Date(2025, 11, 3, 13, 59, 0, 0, time.UTC)
	short := now.Add(30*time.Second + 250*time.Millisecond)
	const b = "{\"error\":{\"message\":\"All your accounts have reached their limit for this model. It will be available again on Mon, 3 Nov at 17:00 (UTC+03:00).\",\"type\":\"invalid_request_error\",\"code\":\"all_accounts_limited\"}}\n"
	for _, test := range []struct {
		name      string
		resets    []*time.Time
		attention bool
		code      string
		status    int
		retry     string
	}{
		{"all timed", []*time.Time{&long, &long}, false, codeAllAccountsLimited, 400, ""},
		{"unknown ahead of timed", []*time.Time{nil, &long}, false, codeServerError, 503, ""},
		{"attention ahead of timed", []*time.Time{&long, &long}, true, codeAccountActionRequired, 400, ""},
		{"attention ahead of unknown", []*time.Time{nil, &long}, true, codeAccountActionRequired, 400, ""},
		{"brief ahead of attention and timed", []*time.Time{&short, &long}, true, codeRateLimited, 429, "91"},
		{"brief ahead of attention and unknown", []*time.Time{&short, nil}, true, codeRateLimited, 429, "91"},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%v", test.name, stream), func(t *testing.T) {
				fixture := cooldownChatFixture(t, "routing-a", "routing-family", "routing-host", "routing-provider", now.Add(-time.Hour))
				other := fixture.account
				other.ID, _ = accounts.ParseAccountID("routing-b")
				fixture.resolution.AvailableAccounts = append(fixture.resolution.AvailableAccounts, other)
				fixture.variants.(*controlVariantAccessor).byAccount[other.ID] = fixture.variants.(*controlVariantAccessor).byAccount[fixture.account.ID]
				fixture.resolution.AccountActionRequired = test.attention
				routing, err := corerouter.NewRouter(func() time.Time { return now })
				if err != nil {
					t.Fatal(err)
				}
				offering, _ := corerouter.NewOfferingKey(fixture.account.ProviderID, fixture.identity.Variant().ProviderModelID())
				candidates, err := routing.ResolveCandidates(offering, fixture.resolution.AvailableAccounts, fixture.variants, true)
				if err != nil || len(candidates) != 2 {
					t.Fatalf("candidates: %v", err)
				}
				for i, candidate := range candidates {
					routing.ApplyFailure(candidate, corerouter.ExecutionFailureRateLimited, test.resets[i], false, []accounts.AccountID{candidate.Account().ID})
				}
				useCase, _ := app.NewChatExecutionUseCase(routing, &cooldownKnownResetExecutor{})
				server := chatTestServer(t, &controlKeyProvider{key: []byte(controlTestKey)}, &chatResolverFake{resolution: fixture.resolution, found: true}, useCase, StatusReady)
				server.now = func() time.Time { return now }
				server.location = time.FixedZone("test", 3*3600)
				response := serveGateway(server, http.MethodPost, chatCompletionsPath, cooldownChatRequest("routing-host", stream), []string{"Bearer " + controlTestKey})
				want := testOpenAIErrorBody(test.code)
				if test.code == codeAllAccountsLimited {
					want = b
				}
				assertGatewayResponse(t, response, test.status, want)
				if got := response.Header().Get(retryAfterHeader); got != test.retry {
					t.Fatalf("Retry-After=%q want=%q", got, test.retry)
				}
				if response.Header().Get("Content-Type") != "application/json" {
					t.Fatal("pre-response error was not JSON")
				}
			})
		}
	}
}

func TestAllAccountsLimitedDateUsesInjectedLocationAtReset(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name     string
		reset    time.Time
		location *time.Location
		date     string
	}{
		{"UTC", time.Date(2025, 11, 3, 14, 0, 0, 0, time.UTC), time.UTC, "Mon, 3 Nov at 14:00 (UTC+00:00)"},
		{"positive half hour", time.Date(2025, 11, 3, 14, 0, 0, 0, time.UTC), time.FixedZone("test", 19800), "Mon, 3 Nov at 19:30 (UTC+05:30)"},
		{"before DST fallback", time.Date(2025, 11, 2, 5, 30, 0, 0, time.UTC), ny, "Sun, 2 Nov at 01:30 (UTC-04:00)"},
		{"after DST fallback", time.Date(2025, 11, 2, 6, 30, 0, 0, time.UTC), ny, "Sun, 2 Nov at 01:30 (UTC-05:00)"},
	} {
		t.Run(test.name, func(t *testing.T) {
			now := test.reset.Add(-time.Hour)
			fixture := cooldownChatFixture(t, "date-account", "date-family", "date-host", "date-provider", now.Add(-time.Hour))
			routing, _ := corerouter.NewRouter(func() time.Time { return now })
			offering, _ := corerouter.NewOfferingKey(fixture.account.ProviderID, fixture.identity.Variant().ProviderModelID())
			candidates, _ := routing.ResolveCandidates(offering, fixture.resolution.AvailableAccounts, fixture.variants, true)
			reset := test.reset.Add(-time.Minute) // Router adds its contractual safety margin.
			routing.ApplyFailure(candidates[0], corerouter.ExecutionFailureRateLimited, &reset, false, []accounts.AccountID{candidates[0].Account().ID})
			useCase, _ := app.NewChatExecutionUseCase(routing, &cooldownKnownResetExecutor{})
			server := chatTestServer(t, &controlKeyProvider{key: []byte(controlTestKey)}, &chatResolverFake{resolution: fixture.resolution, found: true}, useCase, StatusReady)
			server.now = func() time.Time { return now }
			server.location = test.location
			response := serveGateway(server, http.MethodPost, chatCompletionsPath, cooldownChatRequest("date-host", false), []string{"Bearer " + controlTestKey})
			want := "{\"error\":{\"message\":\"All your accounts have reached their limit for this model. It will be available again on " + test.date + ".\",\"type\":\"invalid_request_error\",\"code\":\"all_accounts_limited\"}}\n"
			assertGatewayResponse(t, response, 400, want)
			if response.Header().Get(retryAfterHeader) != "" {
				t.Fatal("B emitted Retry-After")
			}
		})
	}
}

type failedProbeExecutor struct {
	completeOtherProbe func() error
	calls              int
}

func (executor *failedProbeExecutor) Execute(_ context.Context, _ accounts.Account, _ app.ExecutionRequest, _ app.ExecutionEventConsumer) app.ExecutionFailure {
	executor.calls++
	if err := executor.completeOtherProbe(); err != nil {
		panic(err)
	}
	failure, _ := app.NewExecutionFailure(app.ExecutionFailurePermissionDenied)
	return failure
}

func TestFailedProbeWithOpenedCandidateReturnsBriefLimitWithOneSecondHeader(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%v", stream), func(t *testing.T) {
			now := time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC)
			fixture := cooldownChatFixture(t, "probe-a", "probe-family", "probe-host", "probe-model", now.Add(-time.Hour))
			other := fixture.account
			other.ID, _ = accounts.ParseAccountID("probe-b")
			fixture.resolution.AvailableAccounts = append(fixture.resolution.AvailableAccounts, other)
			accessor := fixture.variants.(*controlVariantAccessor)
			accessor.byAccount[other.ID] = accessor.byAccount[fixture.account.ID]
			routing, _ := corerouter.NewRouter(func() time.Time { return now })
			offering, _ := corerouter.NewOfferingKey(fixture.account.ProviderID, fixture.identity.Variant().ProviderModelID())
			candidates, err := routing.ResolveCandidates(offering, fixture.resolution.AvailableAccounts, accessor, true)
			if err != nil || len(candidates) != 2 {
				t.Fatalf("candidates %v", err)
			}
			reset := now.Add(37 * time.Hour)
			for _, candidate := range candidates {
				routing.ApplyFailure(candidate, corerouter.ExecutionFailureRateLimited, &reset, false, []accounts.AccountID{candidate.Account().ID})
			}
			now = now.Add(time.Hour)
			otherProbe, err := routing.ResolveCandidates(offering, []accounts.Account{other}, accessor, false)
			if err != nil || len(otherProbe) != 1 || !otherProbe[0].Probe() {
				t.Fatalf("other probe %v", err)
			}
			executor := &failedProbeExecutor{completeOtherProbe: func() error { return routing.ApplySuccess(otherProbe[0]) }}
			useCase, _ := app.NewChatExecutionUseCase(routing, executor)
			server := chatTestServer(t, &controlKeyProvider{key: []byte(controlTestKey)}, &chatResolverFake{resolution: fixture.resolution, found: true}, useCase, StatusReady)
			server.now = func() time.Time { return now }
			response := serveGateway(server, http.MethodPost, chatCompletionsPath, cooldownChatRequest("probe-host", stream), []string{"Bearer " + controlTestKey})
			assertGatewayResponse(t, response, 429, testOpenAIErrorBody(codeRateLimited))
			if response.Header().Get(retryAfterHeader) != "1" || executor.calls != 1 {
				t.Fatal("open candidate response invented a reset or made a second attempt")
			}
		})
	}
}

type mixedFailoverExecutor struct {
	first   accounts.AccountID
	failure app.ExecutionFailure
	limit   app.ExecutionFailure
	calls   []accounts.AccountID
}

func (executor *mixedFailoverExecutor) Execute(_ context.Context, account accounts.Account, _ app.ExecutionRequest, _ app.ExecutionEventConsumer) app.ExecutionFailure {
	executor.calls = append(executor.calls, account.ID)
	if account.ID == executor.first {
		return executor.failure
	}
	return executor.limit
}

func TestMixedFailoverDoesNotTurnAttemptedOpenCandidateIntoBriefLimit(t *testing.T) {
	for _, test := range []struct {
		name   string
		fact   app.ExecutionFailureFact
		timed  bool
		status int
		code   string
	}{
		{"auth then timed limit", app.ExecutionFailureDefinitiveAuthRejection, true, 502, codeDefinitiveAuthRejection},
		{"unexplained refusal then unknown limit", app.ExecutionFailureUpstreamRefused, false, 400, codeUpstreamRefused},
		{"unavailable then unknown limit", app.ExecutionFailureDefinitivePreExecutionUnavailable, false, 503, codeDefinitivePreExecutionUnavailable},
	} {
		for _, attention := range []bool{false, true} {
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/attention=%v/stream=%v", test.name, attention, stream), func(t *testing.T) {
					now := time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC)
					fixture := cooldownChatFixture(t, "mixed-a", "mixed-family", "mixed-host", "mixed-model", now.Add(-time.Hour))
					other := fixture.account
					other.ID, _ = accounts.ParseAccountID("mixed-b")
					fixture.resolution.AvailableAccounts = append(fixture.resolution.AvailableAccounts, other)
					fixture.resolution.AccountActionRequired = attention
					accessor := fixture.variants.(*controlVariantAccessor)
					accessor.byAccount[other.ID] = accessor.byAccount[fixture.account.ID]
					first, _ := app.NewExecutionFailure(test.fact)
					var reset *time.Time
					if test.timed {
						value := now.Add(37 * time.Hour)
						reset = &value
					}
					limit, _ := app.NewRateLimitedExecutionFailure(reset)
					executor := &mixedFailoverExecutor{first: fixture.account.ID, failure: first, limit: limit}
					routing, _ := corerouter.NewRouter(func() time.Time { return now })
					useCase, _ := app.NewChatExecutionUseCase(routing, executor)
					server := chatTestServer(t, &controlKeyProvider{key: []byte(controlTestKey)}, &chatResolverFake{resolution: fixture.resolution, found: true}, useCase, StatusReady)
					server.now = func() time.Time { return now }
					response := serveGateway(server, http.MethodPost, chatCompletionsPath, cooldownChatRequest("mixed-host", stream), []string{"Bearer " + controlTestKey})
					assertGatewayResponse(t, response, test.status, testOpenAIErrorBody(test.code))
					if response.Header().Get(retryAfterHeader) != "" || response.Header().Get("Content-Type") != "application/json" {
						t.Fatal("mixed failover emitted routing headers or non-JSON response")
					}
					if len(executor.calls) != 2 || executor.calls[0] != fixture.account.ID || executor.calls[1] != other.ID {
						t.Fatalf("execution order=%v", executor.calls)
					}
				})
			}
		}
	}
}

func TestBriefLimitAlwaysCarriesRetryAfterWhenResetPassesBeforeWrite(t *testing.T) {
	for _, elapsed := range []time.Duration{90 * time.Second, 91 * time.Second} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("elapsed=%s/stream=%v", elapsed, stream), func(t *testing.T) {
				now := time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC)
				fixture := cooldownChatFixture(t, "boundary-account", "boundary-family", "boundary-host", "boundary-model", now.Add(-time.Hour))
				routing, _ := corerouter.NewRouter(func() time.Time { return now })
				offering, _ := corerouter.NewOfferingKey(fixture.account.ProviderID, fixture.identity.Variant().ProviderModelID())
				candidates, err := routing.ResolveCandidates(offering, fixture.resolution.AvailableAccounts, fixture.variants, true)
				if err != nil || len(candidates) != 1 {
					t.Fatalf("candidates %v", err)
				}
				reset := now.Add(30 * time.Second)
				routing.ApplyFailure(candidates[0], corerouter.ExecutionFailureRateLimited, &reset, false, []accounts.AccountID{fixture.account.ID})
				useCase, _ := app.NewChatExecutionUseCase(routing, &cooldownKnownResetExecutor{})
				server := chatTestServer(t, &controlKeyProvider{key: []byte(controlTestKey)}, &chatResolverFake{resolution: fixture.resolution, found: true}, useCase, StatusReady)
				reads := 0
				server.now = func() time.Time { reads++; return now.Add(elapsed) }
				response := serveGateway(server, http.MethodPost, chatCompletionsPath, cooldownChatRequest("boundary-host", stream), []string{"Bearer " + controlTestKey})
				assertGatewayResponse(t, response, 429, testOpenAIErrorBody(codeRateLimited))
				if reads != 1 || response.Header().Get(retryAfterHeader) != "1" {
					t.Fatalf("C omitted fallback Retry-After: reads=%d header=%q", reads, response.Header().Get(retryAfterHeader))
				}
			})
		}
	}
}
