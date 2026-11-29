package gateway

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/core/models"
	corerouter "github.com/abenzerps/w8ro/internal/core/router"
)

func TestAccountRestrictedPublicErrorMappingAndNoRetryAfter(t *testing.T) {
	recorder := httptest.NewRecorder()
	writeChatFailure(recorder, app.ExecutionFailureAccountRestricted)
	assertGatewayResponse(t, recorder, http.StatusForbidden, testOpenAIErrorBody(codeAccountRestricted))
	if recorder.Header().Get("Retry-After") != "" {
		t.Fatal("writeChatFailure leaked Retry-After for account_restricted")
	}

	gen, err := accounts.NewGeneration(3)
	if err != nil {
		t.Fatal(err)
	}
	failure, err := app.NewAccountRestrictedExecutionFailure(gen)
	if err != nil {
		t.Fatal(err)
	}
	preRecorder := httptest.NewRecorder()
	(&Server{now: func() time.Time { return time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC) }}).writePreResponseChatFailure(preRecorder, failure)
	assertGatewayResponse(t, preRecorder, http.StatusForbidden, testOpenAIErrorBody(codeAccountRestricted))
	if preRecorder.Header().Get("Retry-After") != "" {
		t.Fatal("writePreResponseChatFailure leaked Retry-After for account_restricted")
	}
}

type twoAccountVariantsFake struct {
	host      models.HostModelID
	byAccount map[accounts.AccountID]models.ServingVariants
}

func (f *twoAccountVariantsFake) HostModelID() models.HostModelID { return f.host }
func (f *twoAccountVariantsFake) Variants(id accounts.AccountID) models.ServingVariants {
	return f.byAccount[id]
}

type twoAccountGatewayFixture struct {
	accountA   accounts.Account
	accountB   accounts.Account
	identity   app.ExecutionModelIdentity
	variants   corerouter.VariantAccessor
	resolution HostModelResolution
}

func newTwoAccountGatewayFixture(t *testing.T, now time.Time) twoAccountGatewayFixture {
	t.Helper()
	base := cooldownChatFixture(t, "acct-a", "sentinel-family", "sentinel-host", "sentinel-model", now.Add(-2*time.Hour))
	acctB, _ := controlAccountFixture(t, "acct-b", false, now.Add(-time.Hour))
	variant := base.identity.Variant()
	accountVariants := base.variants.Variants(base.account.ID)
	variants := &twoAccountVariantsFake{
		host: variant.HostModelID(),
		byAccount: map[accounts.AccountID]models.ServingVariants{
			base.account.ID: accountVariants,
			acctB.ID:        accountVariants,
		},
	}
	resolution := HostModelResolution{
		Identity:          base.identity,
		AvailableAccounts: []accounts.Account{base.account, acctB},
		Variants:          variants,
	}
	return twoAccountGatewayFixture{
		accountA:   base.account,
		accountB:   acctB,
		identity:   base.identity,
		variants:   variants,
		resolution: resolution,
	}
}

func TestAccountRestrictedNoCandidatePrecedenceOverHTTP(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name           string
		setup          func(t *testing.T, f *twoAccountGatewayFixture, routing *corerouter.Router, cands []corerouter.Candidate)
		wantStatus     int
		wantCode       string
		wantRetryAfter bool
	}{
		{
			name: "C_beats_R",
			setup: func(t *testing.T, f *twoAccountGatewayFixture, routing *corerouter.Router, cands []corerouter.Candidate) {
				reset := now.Add(30 * time.Second)
				routing.ApplyFailure(cands[0], corerouter.ExecutionFailureRateLimited, &reset, false, []accounts.AccountID{f.accountA.ID})
				routing.ApplyFailure(cands[1], corerouter.ExecutionFailureAccountRestricted, nil, false, []accounts.AccountID{f.accountB.ID})
			},
			wantStatus:     http.StatusTooManyRequests,
			wantCode:       codeRateLimited,
			wantRetryAfter: true,
		},
		{
			name: "E_beats_R",
			setup: func(t *testing.T, f *twoAccountGatewayFixture, routing *corerouter.Router, cands []corerouter.Candidate) {
				f.resolution.AvailableAccounts[0].AuthenticationState = accounts.AuthenticationReauthRequired
				routing.ApplyFailure(cands[1], corerouter.ExecutionFailureAccountRestricted, nil, false, []accounts.AccountID{f.accountB.ID})
			},
			wantStatus: http.StatusBadRequest,
			wantCode:   codeAccountActionRequired,
		},
		{
			name: "H_beats_R",
			setup: func(t *testing.T, f *twoAccountGatewayFixture, routing *corerouter.Router, cands []corerouter.Candidate) {
				routing.ApplyFailure(cands[0], corerouter.ExecutionFailureRateLimited, nil, false, []accounts.AccountID{f.accountA.ID})
				routing.ApplyFailure(cands[1], corerouter.ExecutionFailureAccountRestricted, nil, false, []accounts.AccountID{f.accountB.ID})
			},
			wantStatus: http.StatusServiceUnavailable,
			wantCode:   codeServerError,
		},
		{
			name: "B_beats_R",
			setup: func(t *testing.T, f *twoAccountGatewayFixture, routing *corerouter.Router, cands []corerouter.Candidate) {
				reset := now.Add(2 * time.Hour)
				routing.ApplyFailure(cands[0], corerouter.ExecutionFailureRateLimited, &reset, false, []accounts.AccountID{f.accountA.ID})
				routing.ApplyFailure(cands[1], corerouter.ExecutionFailureAccountRestricted, nil, false, []accounts.AccountID{f.accountB.ID})
			},
			wantStatus: http.StatusBadRequest,
			wantCode:   codeAllAccountsLimited,
		},
		{
			name: "R_alone",
			setup: func(t *testing.T, f *twoAccountGatewayFixture, routing *corerouter.Router, cands []corerouter.Candidate) {
				routing.ApplyFailure(cands[0], corerouter.ExecutionFailureAccountRestricted, nil, false, []accounts.AccountID{f.accountA.ID})
				routing.ApplyFailure(cands[1], corerouter.ExecutionFailureAccountRestricted, nil, false, []accounts.AccountID{f.accountB.ID})
			},
			wantStatus: http.StatusForbidden,
			wantCode:   codeAccountRestricted,
		},
		{
			name: "R_beats_M",
			setup: func(t *testing.T, f *twoAccountGatewayFixture, routing *corerouter.Router, cands []corerouter.Candidate) {
				routing.ApplyFailure(cands[0], corerouter.ExecutionFailureAccountRestricted, nil, false, []accounts.AccountID{f.accountA.ID})
				routing.ApplyFailure(cands[1], corerouter.ExecutionFailureModelNotEntitled, nil, false, []accounts.AccountID{f.accountB.ID})
			},
			wantStatus: http.StatusForbidden,
			wantCode:   codeAccountRestricted,
		},
		{
			name: "M_beats_D",
			setup: func(t *testing.T, f *twoAccountGatewayFixture, routing *corerouter.Router, cands []corerouter.Candidate) {
				f.resolution.AvailableAccounts[0].ManualInactive = true
				routing.ApplyFailure(cands[1], corerouter.ExecutionFailureModelNotEntitled, nil, false, []accounts.AccountID{f.accountB.ID})
			},
			wantStatus: http.StatusNotFound,
			wantCode:   codeUpstreamUnsupportedModel,
		},
	}

	for _, tc := range tests {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%v", tc.name, stream), func(t *testing.T) {
				f := newTwoAccountGatewayFixture(t, now)
				routing, err := corerouter.NewRouter(func() time.Time { return now })
				if err != nil {
					t.Fatal(err)
				}
				offering, err := corerouter.NewOfferingKey(f.accountA.ProviderID, f.identity.Variant().ProviderModelID())
				if err != nil {
					t.Fatal(err)
				}
				cands, err := routing.ResolveCandidates(offering, f.resolution.AvailableAccounts, f.variants, true)
				if err != nil || len(cands) != 2 {
					t.Fatalf("resolve setup: %v err=%v", cands, err)
				}
				tc.setup(t, &f, routing, cands)
				useCase, err := app.NewChatExecutionUseCase(routing, &cooldownKnownResetExecutor{})
				if err != nil {
					t.Fatal(err)
				}
				server := chatTestServer(t, &controlKeyProvider{key: []byte(controlTestKey)}, &chatResolverFake{resolution: f.resolution, found: true}, useCase, StatusReady)
				server.now = func() time.Time { return now }
				server.location = time.UTC
				response := serveGateway(server, http.MethodPost, chatCompletionsPath, cooldownChatRequest("sentinel-host", stream), []string{"Bearer " + controlTestKey})
				if response.Code != tc.wantStatus {
					t.Fatalf("status=%d body=%q, want %d", response.Code, response.Body.String(), tc.wantStatus)
				}
				if tc.wantCode == codeAllAccountsLimited {
					if !strings.Contains(response.Body.String(), `"code":"all_accounts_limited"`) {
						t.Fatalf("unexpected body for B: %q", response.Body.String())
					}
				} else if response.Body.String() != testOpenAIErrorBody(tc.wantCode) {
					t.Fatalf("body=%q, want %q", response.Body.String(), testOpenAIErrorBody(tc.wantCode))
				}
				gotRetryAfter := response.Header().Get("Retry-After")
				if tc.wantRetryAfter && gotRetryAfter == "" {
					t.Fatal("expected Retry-After header for C")
				}
				if !tc.wantRetryAfter && gotRetryAfter != "" {
					t.Fatalf("unexpected Retry-After=%q for %s", gotRetryAfter, tc.name)
				}
			})
		}
	}
}

func TestAccountRestrictedAttentionGuardRespectsExactAccountOverHTTP(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name             string
		attention, exact bool
		wantStatus       int
		wantCode         string
	}{
		{"attention_non_exact_upgrades_to_E", true, false, http.StatusBadRequest, codeAccountActionRequired},
		{"no_attention_non_exact_returns_403", false, false, http.StatusForbidden, codeAccountRestricted},
		{"no_attention_exact_returns_403", false, true, http.StatusForbidden, codeAccountRestricted},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%v", tc.name, stream), func(t *testing.T) {
				fixture := cooldownChatFixture(t, "restricted-a", "sentinel-family", "sentinel-host", "sentinel-model", now.Add(-time.Hour))
				fixture.resolution.AccountActionRequired = tc.attention
				routing, err := corerouter.NewRouter(func() time.Time { return now })
				if err != nil {
					t.Fatal(err)
				}
				offering, err := corerouter.NewOfferingKey(fixture.account.ProviderID, fixture.identity.Variant().ProviderModelID())
				if err != nil {
					t.Fatal(err)
				}
				candidates, err := routing.ResolveCandidates(offering, fixture.resolution.AvailableAccounts, fixture.variants, true)
				if err != nil || len(candidates) != 1 {
					t.Fatalf("candidate fixture failed: %v", err)
				}
				routing.ApplyFailure(candidates[0], corerouter.ExecutionFailureAccountRestricted, nil, false, []accounts.AccountID{fixture.account.ID})
				useCase, err := app.NewChatExecutionUseCase(routing, &cooldownKnownResetExecutor{})
				if err != nil {
					t.Fatal(err)
				}
				var execution ChatExecution = useCase
				if tc.exact {
					execution = exactEntitlementExecution{useCase: useCase, account: fixture.account.ID}
				}
				server := chatTestServer(t, &controlKeyProvider{key: []byte(controlTestKey)}, &chatResolverFake{resolution: fixture.resolution, found: true}, execution, StatusReady)
				response := serveGateway(server, http.MethodPost, chatCompletionsPath, cooldownChatRequest("sentinel-host", stream), []string{"Bearer " + controlTestKey})
				assertGatewayResponse(t, response, tc.wantStatus, testOpenAIErrorBody(tc.wantCode))
				if response.Header().Get("Retry-After") != "" {
					t.Fatal("account_restricted outcome leaked Retry-After")
				}
			})
		}
	}

	// Verify the !exact attention guard directly on writeResolvedChatFailure
	// with both ExactAccount and non-ExactAccount requests (stream & non-stream).
	for _, stream := range []bool{false, true} {
		for _, exact := range []bool{false, true} {
			t.Run(fmt.Sprintf("writeResolvedChatFailure/exact=%v/stream=%v", exact, stream), func(t *testing.T) {
				fixture := cooldownChatFixture(t, "restricted-exact", "sentinel-family", "sentinel-host", "sentinel-model", now.Add(-time.Hour))
				fixture.resolution.AccountActionRequired = true
				routing, err := corerouter.NewRouter(func() time.Time { return now })
				if err != nil {
					t.Fatal(err)
				}
				offering, err := corerouter.NewOfferingKey(fixture.account.ProviderID, fixture.identity.Variant().ProviderModelID())
				if err != nil {
					t.Fatal(err)
				}
				candidates, err := routing.ResolveCandidates(offering, fixture.resolution.AvailableAccounts, fixture.variants, true)
				if err != nil || len(candidates) != 1 {
					t.Fatalf("candidate fixture failed: %v", err)
				}
				routing.ApplyFailure(candidates[0], corerouter.ExecutionFailureAccountRestricted, nil, false, []accounts.AccountID{fixture.account.ID})
				useCase, err := app.NewChatExecutionUseCase(routing, &cooldownKnownResetExecutor{})
				if err != nil {
					t.Fatal(err)
				}
				textContent, err := app.NewTextExecutionContent("sentinel")
				if err != nil {
					t.Fatal(err)
				}
				userMsg, err := app.NewExecutionMessage(app.ExecutionRoleUser, []app.ExecutionContent{textContent})
				if err != nil {
					t.Fatal(err)
				}
				var exactID *accounts.AccountID
				if exact {
					id := fixture.account.ID
					exactID = &id
				}
				request, err := app.NewExecutionRequest(app.ExecutionRequestInput{
					Model:        fixture.identity,
					Messages:     []app.ExecutionMessage{userMsg},
					Stream:       stream,
					ExactAccount: exactID,
				})
				if err != nil {
					t.Fatal(err)
				}
				failure := useCase.Execute(t.Context(), request, fixture.resolution.AvailableAccounts, fixture.variants, func(app.ExecutionEvent) error { return nil })
				if res, present := failure.RoutingResolution(); !present || res.Kind != corerouter.ResolutionAccountRestricted {
					t.Fatalf("expected ResolutionAccountRestricted from Execute, got (%+v, %t)", res, present)
				}
				recorder := httptest.NewRecorder()
				(&Server{now: func() time.Time { return now }, location: time.UTC}).writeResolvedChatFailure(recorder, failure, request, fixture.resolution)
				wantStatus, wantCode := http.StatusBadRequest, codeAccountActionRequired
				if exact {
					wantStatus, wantCode = http.StatusForbidden, codeAccountRestricted
				}
				assertGatewayResponse(t, recorder, wantStatus, testOpenAIErrorBody(wantCode))
				if recorder.Header().Get("Retry-After") != "" {
					t.Fatal("account_restricted attention guard leaked Retry-After")
				}
			})
		}
	}
}

type startedThenRestrictedExecutor struct{}

func (startedThenRestrictedExecutor) Execute(_ context.Context, _ accounts.Account, _ app.ExecutionRequest, consume app.ExecutionEventConsumer) app.ExecutionFailure {
	event, _ := app.NewExecutionContentEvent("partial")
	if err := consume(event); err != nil {
		failure, _ := app.NewExecutionFailure(app.ExecutionFailureResponseStarted)
		return failure
	}
	failure, _ := app.NewExecutionFailure(app.ExecutionFailureAccountRestricted)
	return failure
}

func TestAccountRestrictedAfterStreamStartUsesTerminalSSEError(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	fixture := cooldownChatFixture(t, "stream-a", "sentinel-family", "sentinel-host", "sentinel-model", now.Add(-time.Hour))
	routing, err := corerouter.NewRouter(func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	useCase, err := app.NewChatExecutionUseCase(routing, startedThenRestrictedExecutor{})
	if err != nil {
		t.Fatal(err)
	}
	server := chatTestServer(t, &controlKeyProvider{key: []byte(controlTestKey)}, &chatResolverFake{resolution: fixture.resolution, found: true}, useCase, StatusReady)
	response := serveGateway(server, http.MethodPost, chatCompletionsPath, cooldownChatRequest("sentinel-host", true), []string{"Bearer " + controlTestKey})
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%q, want 200 SSE stream", response.Code, response.Body.String())
	}
	body := response.Body.String()
	if !strings.Contains(body, testInterruptedErrorFrame) {
		t.Fatalf("missing generic terminal SSE error frame: %q", body)
	}
	if strings.Contains(body, "[DONE]") || strings.Contains(body, codeAccountRestricted) {
		t.Fatalf("terminal SSE leaked [DONE] or account_restricted: %q", body)
	}
}
