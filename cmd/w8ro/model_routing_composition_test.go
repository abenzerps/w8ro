package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/core/models"
	corerouter "github.com/abenzerps/w8ro/internal/core/router"
	"github.com/abenzerps/w8ro/internal/gateway"
	"github.com/abenzerps/w8ro/internal/providers/googlegemini"
)

// Real gateway, app, production executor delegation and Google classifier;
// only credentials, the clock and upstream transport are test-owned.
type modelRoutingComposition struct {
	*continuationComposition
	ticks    atomic.Int64
	variants map[models.HostModelID]models.ServingVariant
	callsMu  sync.Mutex
	calls    map[string]int
	upstream func(string, string, int) *http.Response
}

type modelRoutingVariants struct {
	host   models.HostModelID
	values models.ServingVariants
}

func (v modelRoutingVariants) HostModelID() models.HostModelID                    { return v.host }
func (v modelRoutingVariants) Variants(accounts.AccountID) models.ServingVariants { return v.values }

func newModelRoutingComposition(t *testing.T, accountCount int, upstream func(string, string, int) *http.Response, variants ...models.ServingVariant) *modelRoutingComposition {
	t.Helper()
	base := &continuationComposition{now: time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC)}
	f := &modelRoutingComposition{continuationComposition: base, variants: make(map[models.HostModelID]models.ServingVariant), calls: make(map[string]int), upstream: upstream}
	f.ticks.Store(base.now.UnixNano())
	provider, _ := accounts.ParseProviderID("google-gemini")
	for i := range accountCount {
		id, _ := accounts.ParseAccountID(fmt.Sprintf("sentinel-account-%c", 'a'+i))
		kind, _ := accounts.ParseAccountKind("personal")
		scope, _ := accounts.ParseScopeKey("personal")
		label, _ := accounts.ParseDisplayLabel("Sentinel Routing")
		generation, _ := accounts.NewGeneration(1)
		timestamp, _ := accounts.ParseTimestamp(base.now.Add(time.Duration(i-accountCount) * time.Hour).Format(time.RFC3339Nano))
		account := accounts.Account{ID: id, ProviderID: provider, Kind: kind, ScopeKey: scope, DisplayLabel: label, AuthenticationState: accounts.AuthenticationReady, SetupState: accounts.SetupReady, CredentialGeneration: generation, CreatedAt: timestamp, UpdatedAt: timestamp}
		if err := account.Validate(); err != nil {
			t.Fatal(err)
		}
		f.accounts = append(f.accounts, account)
	}
	for _, model := range []string{"gemini-argon", "gemini-flash", "claude-safe"} {
		variant := gatewayHarnessVariant(t, model)
		f.variants[variant.HostModelID()] = variant
	}
	for _, variant := range variants {
		f.variants[variant.HostModelID()] = variant
	}
	var err error
	f.routing, err = corerouter.NewRouter(f.nowTime)
	if err != nil {
		t.Fatal(err)
	}
	transport, err := googlegemini.NewHTTPTransport(benchmarkRewriteFunc(func(request *http.Request) (*http.Response, error) {
		if strings.HasSuffix(request.URL.Path, ":loadCodeAssist") {
			return continuationResponse(200, `{"cloudaicompanionProject":"sentinel-project"}`), nil
		}
		if strings.HasSuffix(request.URL.Path, ":fetchAvailableModels") {
			return gatewayHarnessResponse(200, `{"models":{},"agentModelSorts":[]}`, "application/json"), nil
		}
		var body struct {
			Model string `json:"model"`
		}
		if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
			return nil, err
		}
		id := strings.TrimPrefix(request.Header.Get("Authorization"), "Bearer SENTINEL_TOKEN_")
		f.callsMu.Lock()
		key := id + "/" + body.Model
		f.calls[key]++
		call := f.calls[key]
		f.callsMu.Unlock()
		return f.upstream(id, body.Model, call), nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	f.executor, err = googlegemini.NewExecutor(f, transport, f.nowTime)
	if err != nil {
		t.Fatal(err)
	}
	useCase, err := app.NewChatExecutionUseCase(f.routing, assembledProviderExecutor{registrations: []app.ProviderRegistration{{ProviderID: provider, Executor: f.executor}}})
	if err != nil {
		t.Fatal(err)
	}
	listener := newGatewayHarnessListener()
	f.server, err = listener.newServer(f, f, f.routing, f, &gatewayKeyModelListResolver{}, useCase)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		f.client.CloseIdleConnections()
		if err := f.server.Shutdown(context.Background()); err != nil {
			t.Error(err)
		}
	})
	if err := f.server.Start(); err != nil {
		t.Fatal(err)
	}
	if err := f.server.MarkReady(); err != nil {
		t.Fatal(err)
	}
	f.address = "http://" + listener.waitAddress(t)
	f.client = &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	return f
}
func (f *modelRoutingComposition) nowTime() time.Time      { return time.Unix(0, f.ticks.Load()).UTC() }
func (f *modelRoutingComposition) advance(d time.Duration) { f.ticks.Add(int64(d)) }
func (f *modelRoutingComposition) ResolveHostModel(_ context.Context, host models.HostModelID) (gateway.HostModelResolution, app.ModelHostDisposition, error) {
	variant, ok := f.variants[host]
	if !ok {
		return gateway.HostModelResolution{}, app.ModelHostUnknown, nil
	}
	identity, err := app.NewExecutionModelIdentity(f.accounts[0].ProviderID, variant)
	if err != nil {
		return gateway.HostModelResolution{}, app.ModelHostUnknown, err
	}
	values, _ := models.NewServingVariants([]models.ServingVariant{variant})
	return gateway.HostModelResolution{Identity: identity, AvailableAccounts: append([]accounts.Account(nil), f.accounts...), Variants: modelRoutingVariants{host, values}}, app.ModelHostServing, nil
}
func (f *modelRoutingComposition) count(id, model string) int {
	f.callsMu.Lock()
	defer f.callsMu.Unlock()
	return f.calls[id+"/"+model]
}
func (f *modelRoutingComposition) chat(t *testing.T, model string, stream bool) (int, string) {
	t.Helper()
	return f.request(t, "POST", "/v1/chat/completions", fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"sentinel"}],"stream":%v}`, model, stream))
}
func modelLimit(now time.Time, duration time.Duration) *http.Response {
	timestamp := ""
	delay := ""
	if duration > 0 {
		timestamp = now.Add(duration).Format(time.RFC3339Nano)
		delay = fmt.Sprintf("%ds", int64(duration/time.Second))
	}
	body := fmt.Sprintf(`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED","metadata":{"quotaResetTimeStamp":%q}},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":%q}]}}`, timestamp, delay)
	return gatewayHarnessResponse(429, body, "application/json")
}

func TestModelEntitlementRaceCompositionExcludesOnlyRejectedPair(t *testing.T) {
	f := newModelRoutingComposition(t, 2, func(id, model string, _ int) *http.Response {
		if model == "claude-safe" || model == "gemini-argon" && id == "sentinel-account-a" {
			return gatewayHarnessResponse(404, `{"error":{"code":404,"status":"NOT_FOUND"}}`, "application/json")
		}
		return continuationOK()
	})
	for range 2 {
		if status, body := f.chat(t, "gemini-argon", false); status != 200 {
			t.Fatalf("failover=%d %s", status, body)
		}
	}
	if f.count("sentinel-account-a", "gemini-argon") != 1 || f.count("sentinel-account-b", "gemini-argon") != 2 {
		t.Fatal("excluded account was retried")
	}
	if status, body := f.chat(t, "gemini-flash", false); status != 200 || f.count("sentinel-account-a", "gemini-flash") != 1 {
		t.Fatalf("sibling model was excluded: %d %s", status, body)
	}
	for _, stream := range []bool{false, true} {
		if status, body := f.chat(t, "claude-safe", stream); status != 404 || !strings.Contains(body, `"code":"upstream_unsupported_model"`) {
			t.Fatalf("exhausted entitlement=%d %s", status, body)
		}
	}
	if f.count("sentinel-account-a", "claude-safe") != 1 || f.count("sentinel-account-b", "claude-safe") != 1 {
		t.Fatal("no-candidate request reached upstream")
	}
}

func TestCompatibilityRejectionCompositionNeverRetriesOrFailsOver(t *testing.T) {
	f := newModelRoutingComposition(t, 2, func(_, _ string, _ int) *http.Response {
		return gatewayHarnessResponse(429, `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"reason":"UNSUPPORTED_CLIENT"}]}}`, "application/json")
	})
	for index, stream := range []bool{false, true} {
		status, body := f.chat(t, "gemini-argon", stream)
		if status != 400 || !strings.Contains(body, `"code":"compatibility_update_required"`) || !strings.Contains(body, "w8ro needs a compatibility update. Try again later or update w8ro.") {
			t.Fatalf("client rejection=%d %s", status, body)
		}
		if f.count("sentinel-account-a", "gemini-argon") != index+1 || f.count("sentinel-account-b", "gemini-argon") != 0 {
			t.Fatal("client rejection retried or failed over")
		}
	}
}

func TestModelRoutingCompositionIsolatesModelsAndPreferKeepsLocks(t *testing.T) {
	now := time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC)
	f := newModelRoutingComposition(t, 2, func(id, model string, _ int) *http.Response {
		if id == "sentinel-account-a" && model == "gemini-argon" {
			return modelLimit(now, 134986*time.Second)
		}
		return continuationOK()
	})
	for _, model := range []string{"gemini-argon", "gemini-flash", "claude-safe"} {
		if status, body := f.chat(t, model, false); status != 200 {
			t.Fatalf("%s status=%d body=%s", model, status, body)
		}
	}
	if f.count("sentinel-account-a", "gemini-argon") != 1 || f.count("sentinel-account-b", "gemini-argon") != 1 || f.count("sentinel-account-a", "gemini-flash") != 1 || f.count("sentinel-account-a", "claude-safe") != 1 {
		t.Fatal("model isolation or failover failed")
	}
	status, body := f.request(t, "PUT", "/internal/v1/active-account", `{"account_id":"sentinel-account-a"}`)
	if status != 200 {
		t.Fatalf("prefer status=%d body=%s", status, body)
	}
	if status, _ := f.chat(t, "gemini-argon", false); status != 200 {
		t.Fatal("locked prefer broke failover")
	}
	if status, _ := f.chat(t, "gemini-flash", false); status != 200 {
		t.Fatal("prefer broke sibling model")
	}
	if f.count("sentinel-account-a", "gemini-argon") != 1 || f.count("sentinel-account-a", "gemini-flash") != 2 {
		t.Fatal("prefer removed lock or failed sibling selection")
	}
}

func TestModelRoutingCompositionHourlyProbeAndConcurrentLocalRejection(t *testing.T) {
	for _, probeSucceeds := range []bool{false, true} {
		t.Run(fmt.Sprintf("success=%v", probeSucceeds), func(t *testing.T) {
			now := time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC)
			f := newModelRoutingComposition(t, 1, func(_, _ string, call int) *http.Response {
				if probeSucceeds && call > 1 {
					return continuationOK()
				}
				return modelLimit(now, 134986*time.Second)
			})
			if status, _ := f.chat(t, "gemini-argon", false); status != 400 {
				t.Fatal("initial rate limit lost")
			}
			for range 3 {
				if status, _ := f.chat(t, "gemini-argon", false); status != 400 {
					t.Fatal("locked request changed response")
				}
			}
			if f.count("sentinel-account-a", "gemini-argon") != 1 {
				t.Fatal("upstream called before first hour")
			}
			f.advance(time.Hour)
			if probeSucceeds {
				if status, _ := f.chat(t, "gemini-argon", false); status != 200 {
					t.Fatal("early reset not observed")
				}
				if status, _ := f.chat(t, "gemini-argon", false); status != 200 {
					t.Fatal("successful probe did not remove lock")
				}
			} else {
				const callers = 24
				var wg sync.WaitGroup
				results := make(chan int, callers)
				for range callers {
					wg.Add(1)
					go func() { defer wg.Done(); status, _ := f.chat(t, "gemini-argon", false); results <- status }()
				}
				wg.Wait()
				close(results)
				for status := range results {
					if status != 400 {
						t.Fatal("failed probe exposed intermediate failure")
					}
				}
				if count := f.count("sentinel-account-a", "gemini-argon"); count != 2 {
					t.Fatalf("upstream calls=%d, want 2", count)
				}
			}
		})
	}
}

func TestModelRoutingCompositionLateSuccessCannotUnlockAndSleepExpires(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	now := time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC)
	f := newModelRoutingComposition(t, 1, func(_, _ string, call int) *http.Response {
		if call == 1 {
			close(entered)
			<-release
			return continuationOK()
		}
		return modelLimit(now, 134986*time.Second)
	})
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	result := make(chan int, 1)
	go func() { status, _ := f.chat(t, "gemini-argon", false); result <- status }()
	<-entered
	if status, _ := f.chat(t, "gemini-argon", false); status != 400 {
		t.Fatal("parallel limit lost")
	}
	once.Do(func() { close(release) })
	if <-result != 200 {
		t.Fatal("initial request failed")
	}
	if status, _ := f.chat(t, "gemini-argon", false); status != 400 {
		t.Fatal("late success removed lock")
	}
	if f.count("sentinel-account-a", "gemini-argon") != 2 {
		t.Fatal("late success reopened upstream")
	}
	f.advance(134986*time.Second + time.Minute)
	f.chat(t, "gemini-argon", false)
	if f.count("sentinel-account-a", "gemini-argon") != 3 {
		t.Fatal("wall-clock sleep did not expire lock")
	}
}

func TestModelRoutingCompositionInvalidResetAndMidstreamLimit(t *testing.T) {
	for _, reset := range []string{"2026-10-30T12:00:00Z", "2027-01-01T00:00:00Z"} {
		t.Run(reset, func(t *testing.T) {
			f := newModelRoutingComposition(t, 1, func(_, _ string, _ int) *http.Response {
				return gatewayHarnessResponse(429, fmt.Sprintf(`{"error":{"code":429,"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED","metadata":{"quotaResetTimeStamp":%q}}]}}`, reset), "application/json")
			})
			f.chat(t, "gemini-argon", false)
			f.advance(15*time.Minute - time.Nanosecond)
			f.chat(t, "gemini-argon", false)
			if f.count("sentinel-account-a", "gemini-argon") != 1 {
				t.Fatal("invalid reset bypassed default lock")
			}
			f.advance(time.Nanosecond)
			f.chat(t, "gemini-argon", false)
			if f.count("sentinel-account-a", "gemini-argon") != 2 {
				t.Fatal("invalid reset did not use 15 minutes")
			}
		})
	}
	f := newModelRoutingComposition(t, 1, func(_, _ string, call int) *http.Response {
		if call == 1 {
			return continuationResponse(200, "data: "+`{"response":{"candidates":[{"content":{"parts":[{"text":"partial"}]}}]}}`+"\n\ndata: "+`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED"}}`+"\n\n")
		}
		return continuationOK()
	})
	if status, body := f.chat(t, "gemini-argon", true); status != 200 || !strings.Contains(body, "server_error") {
		t.Fatalf("midstream status=%d body=%s", status, body)
	}
	if status, _ := f.chat(t, "gemini-argon", false); status != 200 || f.count("sentinel-account-a", "gemini-argon") != 2 {
		t.Fatal("midstream error wrote a lock")
	}
}
