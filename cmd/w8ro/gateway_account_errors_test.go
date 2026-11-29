package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	corecatalog "github.com/abenzerps/w8ro/internal/core/catalog"
	"github.com/abenzerps/w8ro/internal/core/models"
	corerouter "github.com/abenzerps/w8ro/internal/core/router"
	"github.com/abenzerps/w8ro/internal/gateway"
)

func TestGatewayChatAccountDiagnosticsDoNotMakeAccountsExecutableOrListed(t *testing.T) {
	const action = "{\"error\":{\"message\":\"Your accounts need attention before they can use this model. Run \\\"w8ro account list\\\" to see which one and what to do.\",\"type\":\"invalid_request_error\",\"code\":\"account_action_required\"}}\n"
	const noAccount = "{\"error\":{\"message\":\"None of your accounts can use this model right now. Run \\\"w8ro account list\\\" to check your accounts, or \\\"w8ro setup\\\" to add one.\",\"type\":\"invalid_request_error\",\"code\":\"no_account\"}}\n"
	const unknown = "{\"error\":{\"message\":\"The requested model is not available.\",\"type\":\"invalid_request_error\",\"code\":\"unsupported_model\"}}\n"
	const runtimeUnavailable = "{\"error\":{\"message\":\"The local runtime is unavailable.\",\"type\":\"server_error\",\"code\":\"runtime_unavailable\"}}\n"
	for _, test := range []struct {
		name           string
		mutate         func(*app.StateAccount)
		empty          bool
		ownerMismatch  bool
		wantFailClosed bool
		want           string
	}{
		{name: "no accounts without catalog", empty: true, want: noAccount},
		{name: "manual inactive", mutate: func(a *app.StateAccount) { a.Account.ManualInactive = true }, want: noAccount},
		{name: "reauth required", mutate: func(a *app.StateAccount) { a.Account.AuthenticationState = accounts.AuthenticationReauthRequired }, want: action},
		{name: "setup incomplete", mutate: func(a *app.StateAccount) {
			a.Account.SetupState = accounts.SetupIncomplete
			a.Account.SetupReason = accounts.SetupReasonScopeUnavailable
		}, want: action},
		{name: "manual inactive overrides reauth", mutate: func(a *app.StateAccount) {
			a.Account.ManualInactive = true
			a.Account.AuthenticationState = accounts.AuthenticationReauthRequired
		}, want: noAccount},
		{name: "reauth with unusable credential", mutate: func(a *app.StateAccount) {
			a.Credential = &servingParityCredential{unusable: true}
			a.Account.AuthenticationState = accounts.AuthenticationReauthRequired
		}, want: action},
		{name: "reauth with typed nil credential", wantFailClosed: true, mutate: func(a *app.StateAccount) {
			var credential *servingParityCredential
			a.Credential = credential
			a.Account.AuthenticationState = accounts.AuthenticationReauthRequired
		}, want: runtimeUnavailable},
		{name: "unmatched catalog owner", ownerMismatch: true, mutate: func(a *app.StateAccount) { a.Account.AuthenticationState = accounts.AuthenticationReauthRequired }, want: unknown},
	} {
		t.Run(test.name, func(t *testing.T) {
			entry := servingParityStateAccount(t)
			owner := entry.Account
			if test.mutate != nil {
				test.mutate(&entry)
			}
			state := &servingParityStateRepository{snapshot: app.StateSnapshot{Revision: 1, Accounts: []app.StateAccount{entry}, PlatformCredentials: []app.PlatformCredential{}}}
			if test.ownerMismatch {
				owner.ScopeKey, _ = accounts.ParseScopeKey("other-scope")
			}
			catalog := &servingParityCatalogRepository{snapshot: servingParityCatalogSnapshot(t, owner, 1, models.FreshnessFresh)}
			if test.empty {
				state.snapshot.Accounts = nil
				catalog.snapshot = app.CatalogSnapshot{}
			}
			adapter := &gatewayStateCatalogAdapter{models: testModelServingProjection(t, catalog, state, &testModelCatalogSemanticResolver{})}
			execution := &hermeticServingChatExecution{}
			client, address := startAccountErrorGateway(t, adapter, execution)
			for _, stream := range []bool{false, true} {
				for _, host := range []string{"parity-host", "unknown-host"} {
					response := accountErrorRequest(t, client, address, fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"sentinel"}],"stream":%v}`, host, stream))
					body, err := io.ReadAll(response.Body)
					_ = response.Body.Close()
					if err != nil {
						t.Fatal(err)
					}
					want, status := test.want, 400
					if test.wantFailClosed {
						want, status = runtimeUnavailable, http.StatusServiceUnavailable
					} else {
						if want == unknown {
							status = 404
						}
						if host == "unknown-host" && !test.empty || test.ownerMismatch {
							want, status = unknown, 404
						}
					}
					if response.StatusCode != status || string(body) != want || response.Header.Get("Retry-After") != "" || response.Header.Get("Content-Type") != "application/json" {
						t.Fatalf("%s stream=%v: status=%d body=%q headers=%v", host, stream, response.StatusCode, body, response.Header)
					}
				}
			}
			if execution.calls.Load() != 0 {
				t.Fatal("non-serving account reached execution")
			}
			if !test.empty {
				request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, address+"/v1/models", nil)
				if err != nil {
					t.Fatal(err)
				}
				request.Header.Set("Authorization", "Bearer "+gatewayHarnessKey)
				response, err := client.Do(request)
				if err != nil {
					t.Fatal(err)
				}
				listed, readErr := io.ReadAll(response.Body)
				_ = response.Body.Close()
				if test.wantFailClosed {
					if readErr != nil || response.StatusCode != http.StatusServiceUnavailable || string(listed) != runtimeUnavailable {
						t.Fatalf("typed-nil state did not fail closed on /v1/models: %d/%q/%v", response.StatusCode, listed, readErr)
					}
					if _, err := adapter.ListHostModels(t.Context()); err == nil {
						t.Fatal("typed-nil state did not fail closed in ListHostModels")
					}
					read, err := app.NewModelReadUseCase(catalog, state, &testModelCatalogSemanticResolver{})
					if err != nil {
						t.Fatal(err)
					}
					if _, err := read.Execute(t.Context()); !errors.Is(err, app.ErrCatalogUnavailable) {
						t.Fatalf("ModelReadUseCase.Execute() err = %v, want ErrCatalogUnavailable", err)
					}
				} else {
					if readErr != nil || response.StatusCode != 200 || string(listed) != "{\"object\":\"list\",\"data\":[]}\n" {
						t.Fatalf("diagnostic model leaked through /v1/models: %d/%q/%v", response.StatusCode, listed, readErr)
					}
					list, err := adapter.ListHostModels(t.Context())
					if err != nil || len(list.Listings) != 0 {
						t.Fatalf("diagnostic model became listed: %v", err)
					}
					read, err := app.NewModelReadUseCase(catalog, state, &testModelCatalogSemanticResolver{})
					if err != nil {
						t.Fatal(err)
					}
					result, err := read.Execute(t.Context())
					if err != nil || len(result.Rows) != 0 {
						t.Fatalf("diagnostic model entered model read: %v", err)
					}
				}
			}
			if state.commits.Load() != 0 || catalog.commits.Load() != 0 {
				t.Fatal("chat diagnostics mutated durable repositories")
			}
			if test.empty && catalog.loads.Load() != 0 {
				t.Fatal("no-account response depended on unavailable catalog")
			}
		})
	}
}

func TestGatewayChatAttentionFromNonServingCatalogCombinesWithRouter(t *testing.T) {
	now := time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		name       string
		reset      *time.Time
		locked     bool
		fact       app.ExecutionFailureFact
		wantStatus int
		wantCode   string
	}{
		{name: "open candidate succeeds", wantStatus: 200},
		{name: "permission failure remains independent", fact: app.ExecutionFailurePermissionDenied, wantStatus: 403, wantCode: "permission_denied"},
		{name: "model exclusion yields to account attention", fact: app.ExecutionFailureModelNotEntitled, wantStatus: 400, wantCode: "account_action_required"},
		{name: "account restriction yields to account attention", fact: app.ExecutionFailureAccountRestricted, wantStatus: 400, wantCode: "account_action_required"},
		{name: "auth failure remains independent", fact: app.ExecutionFailureDefinitiveAuthRejection, wantStatus: 502, wantCode: "definitive_auth_rejection"},
		{name: "transport failure remains independent", fact: app.ExecutionFailureAmbiguousTransport, wantStatus: 502, wantCode: "ambiguous_transport"},
		{name: "timed lock and attention", locked: true, reset: timePointer(now.Add(24 * time.Hour)), wantStatus: 400, wantCode: "account_action_required"},
		{name: "unknown lock and attention", locked: true, wantStatus: 400, wantCode: "account_action_required"},
		{name: "brief lock precedes attention", locked: true, reset: timePointer(now.Add(30 * time.Second)), wantStatus: 429, wantCode: "rate_limited"},
	} {
		t.Run(test.name, func(t *testing.T) {
			ready := servingParityStateAccount(t)
			attention := servingParityStateAccount(t)
			attention.Account.ID, _ = accounts.ParseAccountID("attention-account")
			attention.Account.AuthenticationState = accounts.AuthenticationReauthRequired
			state := &servingParityStateRepository{snapshot: app.StateSnapshot{Revision: 1, Accounts: []app.StateAccount{ready, attention}}}
			merged := corecatalog.NewCatalog()
			for _, entry := range []app.StateAccount{ready, attention} {
				for _, snapshot := range servingParityCatalogSnapshot(t, entry.Account, 1, models.FreshnessFresh).Catalog.Snapshots() {
					if err := merged.Put(snapshot); err != nil {
						t.Fatal(err)
					}
				}
			}
			catalog := &servingParityCatalogRepository{snapshot: testCatalogSnapshot(t, merged)}
			adapter := &gatewayStateCatalogAdapter{models: testModelServingProjection(t, catalog, state, &testModelCatalogSemanticResolver{})}
			host, _ := models.ParseHostModelID("parity-host")
			resolution, disposition, err := adapter.ResolveHostModel(t.Context(), host)
			if err != nil || disposition != app.ModelHostServing || !resolution.AccountActionRequired || len(resolution.AvailableAccounts) != 1 || resolution.AvailableAccounts[0].ID != ready.Account.ID || resolution.Variants.Variants(attention.Account.ID).Len() != 0 {
				t.Fatalf("mixed resolution lost executable boundary: %v", err)
			}
			list, err := adapter.ListHostModels(t.Context())
			if err != nil || len(list.Listings) != 1 {
				t.Fatalf("serving listing changed: %v", err)
			}
			routing, _ := corerouter.NewRouter(func() time.Time { return now })
			if test.locked {
				offering, _ := corerouter.NewOfferingKey(ready.Account.ProviderID, resolution.Identity.Variant().ProviderModelID())
				candidates, err := routing.ResolveCandidates(offering, resolution.AvailableAccounts, resolution.Variants, true)
				if err != nil || len(candidates) != 1 {
					t.Fatalf("candidates %v", err)
				}
				routing.ApplyFailure(candidates[0], corerouter.ExecutionFailureRateLimited, test.reset, false, []accounts.AccountID{ready.Account.ID})
			}
			useCase, err := app.NewChatExecutionUseCase(routing, accountErrorExecutor{fact: test.fact})
			if err != nil {
				t.Fatal(err)
			}
			client, address := startAccountErrorGateway(t, adapter, useCase)
			for _, stream := range []bool{false, true} {
				response := accountErrorRequest(t, client, address, fmt.Sprintf(`{"model":"parity-host","messages":[{"role":"user","content":"sentinel"}],"stream":%v}`, stream))
				body, err := io.ReadAll(response.Body)
				_ = response.Body.Close()
				if err != nil {
					t.Fatal(err)
				}
				if response.StatusCode != test.wantStatus || test.wantCode != "" && !strings.Contains(string(body), `"code":"`+test.wantCode+`"`) {
					t.Fatalf("mixed status=%d body=%q", response.StatusCode, body)
				}
				if test.wantCode == "account_action_required" && response.Header.Get("Retry-After") != "" {
					t.Fatal("E leaked Retry-After")
				}
			}
		})
	}
}

type accountErrorExecutor struct{ fact app.ExecutionFailureFact }

func (executor accountErrorExecutor) Execute(_ context.Context, _ accounts.Account, _ app.ExecutionRequest, consume app.ExecutionEventConsumer) app.ExecutionFailure {
	if executor.fact != "" {
		failure, _ := app.NewExecutionFailure(executor.fact)
		return failure
	}
	event, _ := app.NewExecutionContentEvent("sentinel-success")
	if err := consume(event); err != nil {
		failure, _ := app.NewExecutionFailure(app.ExecutionFailureResponseStarted)
		return failure
	}
	finish, _ := app.NewExecutionFinishEvent(app.ExecutionFinishStop)
	if err := consume(finish); err != nil {
		failure, _ := app.NewExecutionFailure(app.ExecutionFailureResponseStarted)
		return failure
	}
	return app.NoExecutionFailure()
}
func timePointer(value time.Time) *time.Time { return &value }
func startAccountErrorGateway(t *testing.T, adapter *gatewayStateCatalogAdapter, execution gateway.ChatExecution) (*http.Client, string) {
	t.Helper()
	listener := newGatewayHarnessListener()
	server, err := listener.newServer(&hermeticServingGatewayCredentialProvider{}, adapter, &hermeticServingAccountActivator{}, adapter, adapter, execution)
	if err != nil {
		t.Fatal(err)
	}
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	if err := server.MarkReady(); err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Timeout: 5 * time.Second}
	t.Cleanup(func() {
		client.CloseIdleConnections()
		if err := server.Shutdown(context.Background()); err != nil {
			t.Error(err)
		}
	})
	return client, "http://" + listener.waitAddress(t)
}
func accountErrorRequest(t *testing.T, client *http.Client, address, body string) *http.Response {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, address+"/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+gatewayHarnessKey)
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	return response
}
