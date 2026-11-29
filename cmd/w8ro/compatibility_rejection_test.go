package main

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/tui"
)

func TestCompatibilityRecheckWakeIsCoalescedAndHourlyBounded(t *testing.T) {
	var clock atomic.Int64
	clock.Store(time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC).UnixNano())
	recheck := &gatewayCompatibilityRecheck{now: func() time.Time { return time.Unix(0, clock.Load()) }, wake: make(chan struct{}, 1)}
	var wg sync.WaitGroup
	for range 64 {
		wg.Add(1)
		go func() { defer wg.Done(); recheck.notify() }()
	}
	wg.Wait()
	if len(recheck.wake) != 1 {
		t.Fatal("rejections did not coalesce")
	}
	lifecycle, _, _, calls := presentationSweepFixture(t)
	updates := 0
	lifecycle.providers[0].update = func(context.Context) (uint64, bool) { updates++; return 0, false }
	ctx, cancel := context.WithCancel(t.Context())
	if waitGatewayClientPresentationInterval(ctx, time.Hour, recheck.wake, func(ctx context.Context) { lifecycle.recheckCompatibility(ctx); cancel() }) {
		t.Fatal("cancelled wait ticked")
	}
	if updates != 1 || len(*calls) != 0 {
		t.Fatal("recheck repeated rejected discovery")
	}
	recheck.notify()
	if len(recheck.wake) != 0 {
		t.Fatal("second rejection bypassed hourly budget")
	}
	clock.Add(int64(time.Hour))
	recheck.notify()
	if len(recheck.wake) != 1 {
		t.Fatal("next hour did not reopen")
	}
	ctx2, cancel2 := context.WithCancel(t.Context())
	defer cancel2()
	lifecycle.providers[0].update = func(context.Context) (uint64, bool) { updates++; return 7, true }
	lifecycle.syncModelLists = func(context.Context) { *calls = append(*calls, "sync") }
	if waitGatewayClientPresentationInterval(ctx2, time.Hour, recheck.wake, func(ctx context.Context) { lifecycle.recheckCompatibility(ctx); cancel2() }) {
		t.Fatal("cancelled wait ticked")
	}
	if updates != 2 || len(*calls) != 1 || (*calls)[0] != "sync" {
		t.Fatalf("applied revision did not use normal sync: %v", *calls)
	}
}

func TestCompatibilityErrorIsConsistentInCLIAndTUIWithoutManifestFetch(t *testing.T) {
	service := &modelsCLIRefreshFakeService{outcome: app.ModelRefreshOutcomeCompatibilityUpdateRequired}
	composer := &modelsCLIFakeComposer{refreshService: service}
	var out, errout bytes.Buffer
	if exit := runModelsCommand([]string{"refresh"}, &out, &errout, composer); exit != 1 || out.Len() != 0 || errout.String() != "w8ro: compatibility_update_required: w8ro needs a compatibility update. Try again later or update w8ro.\n" {
		t.Fatalf("CLI exit/body=%d %q", exit, errout.String())
	}
	adapter := tuiBulkActionsAdapter{models: composer, refreshAvailable: true}
	result := adapter.ExecuteBulkAction(t.Context(), tui.BulkActionRefreshModels)
	if result.Outcome != tui.BulkActionCompatibilityUpdateRequired || !result.CleanupVerified || composer.cleanupCalls != 2 {
		t.Fatalf("TUI result=%+v cleanup=%d", result, composer.cleanupCalls)
	}
}

func TestCompatibilityDiscoveryPreservesStateAndShortRuntimeNeverFetchesManifest(t *testing.T) {
	home := gatewayHarnessHome(t)
	seedGatewayHarnessStateAndCatalog(t, home, false)
	before := readProfileFixtureState(t, home)
	profiles := accountCLITestProfiles(t)
	defer profiles.Dispose()
	calls := 0
	transport := benchmarkRewriteFunc(func(request *http.Request) (*http.Response, error) {
		calls++
		if strings.Contains(request.URL.Path, "token") {
			return gatewayHarnessResponse(200, `{"access_token":"SENTINEL_ACCESS","token_type":"Bearer","expires_in":3600}`, "application/json"), nil
		}
		if strings.Contains(request.URL.Path, "loadCodeAssist") {
			return gatewayHarnessResponse(400, `{"error":{"details":[{"reason":"UNSUPPORTED_CLIENT"}]}}`, "application/json"), nil
		}
		t.Fatal("short runtime retried discovery or fetched a manifest")
		return nil, nil
	})
	runtime, err := composeModelsRefresh(modelsRefreshCompositionInput{ctx: t.Context(), home: home, profiles: profiles, roundTripper: transport, entropy: strings.NewReader(strings.Repeat("S", 4096)), clock: gateTestClock(), jobTimeout: 30 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	result := runtime.RefreshOutcome(t.Context(), nil)
	if err := runtime.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	if result.Outcome() != app.ModelRefreshOutcomeCompatibilityUpdateRequired || calls != 2 || !bytes.Equal(before, readProfileFixtureState(t, home)) {
		t.Fatalf("outcome=%v calls=%d or state changed", result, calls)
	}
}

func TestTUISingleAccountRefreshPreservesCompatibilityGuidance(t *testing.T) {
	service := &modelsCLIRefreshFakeService{outcome: app.ModelRefreshOutcomeCompatibilityUpdateRequired}
	composer := &modelsCLIFakeComposer{refreshService: service}
	adapter := tuiAccountActionsAdapter{source: &accountCLIFakeService{}, refresh: composer, refreshAvailable: true}
	outcome := adapter.ExecuteAccountAction(t.Context(), tui.AccountActionRefreshModels, "sentinel-account")
	if outcome != tui.AccountActionCompatibilityUpdateRequired || composer.refreshCalls != 1 || composer.cleanupCalls != 1 || len(service.targets) != 1 || service.targets[0] == nil || service.targets[0].String() != "sentinel-account" {
		t.Fatalf("outcome=%v compose/cleanup=%d/%d targets=%v", outcome, composer.refreshCalls, composer.cleanupCalls, service.targets)
	}
}
