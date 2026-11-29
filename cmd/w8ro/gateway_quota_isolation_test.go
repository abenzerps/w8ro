package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/config"
	"github.com/abenzerps/w8ro/internal/core/accounts"
)

func readTestManagementWireKey(t *testing.T, repo app.StateRepository) string {
	t.Helper()
	snap, err := repo.Load(context.Background())
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	defer snap.Dispose()
	if snap.SchemaVersion != 2 || snap.ManagementCredential == nil {
		t.Fatalf("expected v2 state with management credential, got schema=%d mgmt=%v", snap.SchemaVersion, snap.ManagementCredential != nil)
	}
	var wire string
	if err := snap.ManagementCredential.UseBytes(func(raw []byte) error {
		wire = base64.RawURLEncoding.EncodeToString(raw)
		return nil
	}); err != nil {
		t.Fatalf("UseBytes() error = %v", err)
	}
	return wire
}

func TestGatewayServesWithUnreadableQuotaIsolationAndCorruptQuotaRebuild(t *testing.T) {
	t.Run("unreadable_0200_latches_fallback_without_repair", func(t *testing.T) {
		home := gatewayHarnessHome(t)
		seedGatewayHarnessStateAndCatalog(t, home, true)
		path := filepath.Join(home, config.StateDirName, config.QuotaFileName)
		original := []byte("SENTINEL_UNREADABLE_QUOTA{{{")
		if err := os.WriteFile(path, original, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, 0200); err != nil {
			t.Fatal(err)
		}
		before, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		listener := newGatewayHarnessListener()
		input := gateCompositionInput(t, home, nil)
		input.serverFactory = listener.newServer
		upstream := &gatewayHarnessRoundTripper{}
		var quotaReads atomic.Int32
		input.roundTripper = benchmarkRewriteFunc(func(request *http.Request) (*http.Response, error) {
			if strings.Contains(request.URL.Path, "retrieveUserQuotaSummary") {
				quotaReads.Add(1)
				return gatewayHarnessResponse(500, `{}`, "application/json"), nil
			}
			return upstream.RoundTrip(request)
		})
		runtime, err := composeGatewayServe(input)
		if err != nil {
			t.Fatal(err)
		}
		lifecycle := runtime.clientPresentationLifecycle
		if lifecycle == nil || lifecycle.quotaFallbackActive == nil || !lifecycle.quotaFallbackActive() {
			runtime.dispose()
			t.Fatal("serving fallback query not wired or not active on unreadable quota")
		}
		lifecycle.providers[0].update = func(context.Context) (uint64, bool) { return 0, false }
		lifecycle.providers[0].pendingRevision = 17
		lifecycle.refreshCatalog = func(context.Context, accounts.AccountID) error { return nil }
		for tick := 0; tick < 8; tick++ {
			lifecycle.cycle(t.Context())
		}
		if quotaReads.Load() != 0 || lifecycle.providers[0].pendingRevision != 0 || lifecycle.providers[0].reconciledRevision != 17 {
			runtime.dispose()
			t.Fatal("fallback quota refresh did not skip/complete")
		}
		if err := runtime.server.Start(); err != nil {
			runtime.dispose()
			t.Fatal(err)
		}
		if err := runtime.server.MarkReady(); err != nil {
			runtime.dispose()
			t.Fatal(err)
		}
		address := listener.waitAddress(t)
		client := &http.Client{Timeout: 3 * time.Second}
		mgmtWireKey := readTestManagementWireKey(t, runtime.repository)

		// Platform key authorizes /v1/models, and must be 401 on /internal/v1/execution-observations.
		modelsReq, _ := http.NewRequestWithContext(t.Context(), "GET", "http://"+address+"/v1/models", nil)
		modelsReq.Header.Set("Authorization", "Bearer "+gatewayHarnessKey)
		modelsResp, err := client.Do(modelsReq)
		if err != nil {
			runtime.dispose()
			t.Fatal(err)
		}
		_, _ = io.ReadAll(modelsResp.Body)
		modelsResp.Body.Close()
		if modelsResp.StatusCode != 200 {
			runtime.dispose()
			t.Fatalf("/v1/models failed: %d", modelsResp.StatusCode)
		}

		platObsReq, _ := http.NewRequestWithContext(t.Context(), "GET", "http://"+address+"/internal/v1/execution-observations", nil)
		platObsReq.Header.Set("Authorization", "Bearer "+gatewayHarnessKey)
		platObsResp, err := client.Do(platObsReq)
		if err != nil {
			runtime.dispose()
			t.Fatal(err)
		}
		_, _ = io.ReadAll(platObsResp.Body)
		platObsResp.Body.Close()
		if platObsResp.StatusCode != 401 {
			runtime.dispose()
			t.Fatalf("platform key on internal observations = %d, want 401", platObsResp.StatusCode)
		}

		obsReq, _ := http.NewRequestWithContext(t.Context(), "GET", "http://"+address+"/internal/v1/execution-observations", nil)
		obsReq.Header.Set("Authorization", "Bearer "+mgmtWireKey)
		obsResp, err := client.Do(obsReq)
		if err != nil {
			runtime.dispose()
			t.Fatal(err)
		}
		data, readErr := io.ReadAll(obsResp.Body)
		obsResp.Body.Close()
		if obsResp.StatusCode != 200 || readErr != nil {
			runtime.dispose()
			t.Fatalf("internal observations failed: %d", obsResp.StatusCode)
		}
		var snapshot app.ExecutionObservationSnapshot
		if json.Unmarshal(data, &snapshot) != nil || snapshot.Validate() != nil {
			runtime.dispose()
			t.Fatal("invalid diagnostics")
		}
		found := false
		for _, count := range snapshot.Counts {
			if count.Kind == app.ExecutionObservationQuotaCache && count.Fact == "unavailable" && count.Count == 1 {
				found = true
			}
		}
		if !found {
			runtime.dispose()
			t.Fatal("fallback diagnostic missing")
		}
		runtime.dispose()
		after, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if before.Mode() != after.Mode() || !before.ModTime().Equal(after.ModTime()) || !os.SameFile(before, after) {
			t.Fatal("startup changed unreadable quota file")
		}
		if err := os.Chmod(path, 0600); err != nil {
			t.Fatal(err)
		}
		rawAfter, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(rawAfter, original) {
			t.Fatal("startup rewrote unreadable quota")
		}
	})

	t.Run("corrupt_0600_starts_without_fallback_and_rebuilds_on_fresh_observation", func(t *testing.T) {
		home := gatewayHarnessHome(t)
		account := seedGatewayHarnessStateAndCatalog(t, home, true)
		path := filepath.Join(home, config.StateDirName, config.QuotaFileName)
		if err := os.WriteFile(path, []byte("SENTINEL_CORRUPT_QUOTA{{{"), 0600); err != nil {
			t.Fatal(err)
		}
		listener := newGatewayHarnessListener()
		input := gateCompositionInput(t, home, nil)
		input.serverFactory = listener.newServer
		baseTransport := &gatewayHarnessRoundTripper{}
		input.roundTripper = benchmarkRewriteFunc(func(req *http.Request) (*http.Response, error) {
			if strings.Contains(req.URL.Path, "retrieveUserQuotaSummary") {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"groups":[{"buckets":[{"bucketId":"gemini-sentinel","remainingFraction":0.5}]}]}`)),
				}, nil
			}
			return baseTransport.RoundTrip(req)
		})
		runtime, err := composeGatewayServe(input)
		if err != nil {
			t.Fatalf("composeGatewayServe() with corrupt quota.json error = %v", err)
		}
		defer runtime.dispose()
		if runtime.clientPresentationLifecycle == nil || runtime.clientPresentationLifecycle.quotaFallbackActive == nil {
			t.Fatal("serving fallback query not wired")
		}
		if runtime.clientPresentationLifecycle.quotaFallbackActive() {
			t.Fatal("corrupt 0600 quota.json must not latch unreadable fallback")
		}
		if err := runtime.clientPresentationLifecycle.refreshQuota(t.Context(), account.ID); err != nil {
			t.Fatalf("refreshQuota() on corrupt quota.json error = %v", err)
		}
		stateRepo, err := composeStateRepository(home, composeProviderRegistry())
		if err != nil {
			t.Fatalf("composeStateRepository() error = %v", err)
		}
		_, quotaRepo, err := composeGatewayRepositories(home, stateRepo)
		if err != nil {
			t.Fatalf("composeGatewayRepositories() error = %v", err)
		}
		rebuilt, err := quotaRepo.Load(t.Context())
		if err != nil {
			t.Fatalf("rebuilt quota Load() error = %v", err)
		}
		if rebuilt.Revision < app.CacheRebuildRevisionMin || len(rebuilt.Owners) != 1 {
			t.Fatalf("rebuilt quota = rev %d owners %d, want rebuild rev >= %d owners 1", rebuilt.Revision, len(rebuilt.Owners), app.CacheRebuildRevisionMin)
		}
	})
}
