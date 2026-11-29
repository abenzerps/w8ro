package googlegemini

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/core/models"
)

func testPersonalAccountWithID(t *testing.T, id string, generation uint64) accounts.Account {
	t.Helper()
	account := executionTestAccount(t, personalKind, personalScope)
	accountID, err := accounts.ParseAccountID(id)
	if err != nil {
		t.Fatal(err)
	}
	gen, err := accounts.NewGeneration(generation)
	if err != nil {
		t.Fatal(err)
	}
	account.ID = accountID
	account.CredentialGeneration = gen
	return account
}

func TestSharedProjectCacheConcurrent401PreservesExecutionPriority(t *testing.T) {
	cases := []struct {
		name         string
		body         string
		wantFact     app.ExecutionFailureFact
		wantRecovery app.ExecutionRecoveryClass
	}{
		{
			name:         "401 unauthenticated maps to auth refresh",
			body:         `{"error":{"code":401,"status":"UNAUTHENTICATED"}}`,
			wantFact:     app.ExecutionFailureDefinitiveAuthRejection,
			wantRecovery: app.ExecutionRecoveryAuthRefresh,
		},
		{
			name:     "401 permission denied maps to permission denied",
			body:     `{"error":{"code":401,"status":"PERMISSION_DENIED"}}`,
			wantFact: app.ExecutionFailurePermissionDenied,
		},
		{
			name:     "401 resource exhausted maps to rate limited",
			body:     `{"error":{"code":401,"status":"RESOURCE_EXHAUSTED"}}`,
			wantFact: app.ExecutionFailureRateLimited,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				account := testPersonalAccountWithID(t, "shared-401-account", 1)
				firstEntered := make(chan struct{})
				releaseFirst := make(chan struct{})
				var loadCalls atomic.Int32
				transport, err := NewHTTPTransport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if !strings.Contains(r.URL.Path, "loadCodeAssist") {
						t.Errorf("unexpected endpoint: %s", r.URL.Path)
						return nil, errors.New("unexpected endpoint")
					}
					n := loadCalls.Add(1)
					if n == 1 {
						close(firstEntered)
						<-releaseFirst
					}
					return response(http.StatusUnauthorized, tc.body), nil
				}))
				if err != nil {
					t.Fatal(err)
				}
				transport.clock = func() time.Time { return executionTestNow }
				executor := executionTestExecutor(t, account, transport)
				request := executionTestRequest(t, "gemini", account, "gemini-test", true, nil)

				var (
					quotaErr    error
					execFailure app.ExecutionFailure
					wg          sync.WaitGroup
				)
				wg.Go(func() {
					_, quotaErr = transport.fetchPersonalQuota(context.Background(), account, []byte("SENTINEL_ACCESS"))
				})
				<-firstEntered
				wg.Go(func() {
					execFailure = executor.Execute(context.Background(), account, request, func(app.ExecutionEvent) error {
						return nil
					})
				})
				synctest.Wait()
				close(releaseFirst)
				wg.Wait()

				if quotaErr == nil {
					t.Fatal("quota unexpectedly succeeded on 401")
				}
				if gotCalls := loadCalls.Load(); gotCalls != 2 {
					t.Fatalf("loadCodeAssist calls = %d, want 2 (errors must not be shared across surfaces)", gotCalls)
				}
				fact, present := execFailure.Fact()
				if !present || fact != tc.wantFact {
					t.Fatalf("execution failure fact = %v (present=%t), want %v", fact, present, tc.wantFact)
				}
				if tc.wantRecovery != 0 && execFailure.RecoveryClass() != tc.wantRecovery {
					t.Fatalf("execution recovery class = %v, want %v", execFailure.RecoveryClass(), tc.wantRecovery)
				}
			})
		})
	}
}

func TestSharedProjectCacheConcurrentDiscoverQuotaExecuteSharesSingleLoad(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		account := testPersonalAccountWithID(t, "shared-success-account", 1)
		loadEntered := make(chan struct{})
		releaseLoad := make(chan struct{})
		var loadCalls, modelCalls, quotaCalls, execCalls atomic.Int32
		var quotaBody atomic.Value

		transport, err := NewHTTPTransport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch {
			case strings.Contains(r.URL.Path, "loadCodeAssist"):
				if loadCalls.Add(1) == 1 {
					close(loadEntered)
					<-releaseLoad
				}
				return response(http.StatusOK, `{"cloudaicompanionProject":"shared-project-id"}`), nil
			case strings.Contains(r.URL.Path, "fetchAvailableModels"):
				modelCalls.Add(1)
				return response(http.StatusOK, `{"models":{"gemini-test":{"displayName":"Gemini Test"}},"agentModelSorts":[{"groups":[{"modelIds":["gemini-test"]}]}]}`), nil
			case strings.Contains(r.URL.Path, "retrieveUserQuotaSummary"):
				quotaCalls.Add(1)
				body, readErr := io.ReadAll(r.Body)
				if readErr != nil {
					return nil, readErr
				}
				quotaBody.Store(string(body))
				return response(http.StatusOK, `{"groups":[{"buckets":[{"bucketId":"gemini-pro","remainingFraction":0.75}]}]}`), nil
			case strings.Contains(r.URL.Path, "streamGenerateContent"):
				execCalls.Add(1)
				return response(http.StatusOK, "data: {\"response\":{\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"ok\"}]},\"finishReason\":\"STOP\"}]}}\n\n"), nil
			default:
				return nil, fmt.Errorf("unexpected endpoint: %s", r.URL.Path)
			}
		}))
		if err != nil {
			t.Fatal(err)
		}
		transport.clock = func() time.Time { return executionTestNow }
		executor := executionTestExecutor(t, account, transport)
		request := executionTestRequest(t, "gemini", account, "gemini-test", true, nil)

		var (
			discoverErr error
			quotaErr    error
			execFailure app.ExecutionFailure
			wg          sync.WaitGroup
		)
		wg.Go(func() {
			_, discoverErr = transport.fetchPersonalModels(context.Background(), account, []byte("SENTINEL_ACCESS"))
		})
		<-loadEntered
		wg.Go(func() {
			_, quotaErr = transport.fetchPersonalQuota(context.Background(), account, []byte("SENTINEL_ACCESS"))
		})
		wg.Go(func() {
			execFailure = executor.Execute(context.Background(), account, request, func(app.ExecutionEvent) error {
				return nil
			})
		})
		synctest.Wait()
		close(releaseLoad)
		wg.Wait()

		if discoverErr != nil {
			t.Fatalf("discover failed: %v", discoverErr)
		}
		if quotaErr != nil {
			t.Fatalf("quota failed: %v", quotaErr)
		}
		if fact, failed := execFailure.Fact(); failed {
			t.Fatalf("execute failed: %s", fact)
		}
		if loadCalls.Load() != 1 || modelCalls.Load() < 1 || modelCalls.Load() > 2 || quotaCalls.Load() != 1 || execCalls.Load() != 1 {
			t.Fatalf("calls = load:%d models:%d quota:%d exec:%d, want load=1 models=1..2 quota=1 exec=1",
				loadCalls.Load(), modelCalls.Load(), quotaCalls.Load(), execCalls.Load())
		}
		if got, _ := quotaBody.Load().(string); got != `{"project":"shared-project-id"}` {
			t.Fatalf("quota request body = %q, want %q", got, `{"project":"shared-project-id"}`)
		}
	})
}

func TestSharedProjectCacheInvalidationOn403And404AndPreservationOn401(t *testing.T) {
	t.Run("quota and models 403 and 404 invalidate shared cache while 401 preserves entry", func(t *testing.T) {
		for _, surface := range []string{"quota", "models"} {
			for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound} {
				t.Run(fmt.Sprintf("%s_%d", surface, status), func(t *testing.T) {
					account := testPersonalAccountWithID(t, fmt.Sprintf("inv-%s-%d", surface, status), 1)
					var loadCalls, surfaceCalls atomic.Int32
					transport, err := NewHTTPTransport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
						if strings.Contains(r.URL.Path, "loadCodeAssist") {
							n := loadCalls.Add(1)
							return response(http.StatusOK, fmt.Sprintf(`{"cloudaicompanionProject":"project-%d"}`, n)), nil
						}
						n := surfaceCalls.Add(1)
						if n == 1 {
							return response(status, `{"error":{"status":"DENIED"}}`), nil
						}
						if surface == "quota" {
							return response(http.StatusOK, `{"groups":[]}`), nil
						}
						return response(http.StatusOK, `{"models":{"gemini-test":{}},"agentModelSorts":[{"groups":[{"modelIds":["gemini-test"]}]}]}`), nil
					}))
					if err != nil {
						t.Fatal(err)
					}
					transport.clock = func() time.Time { return executionTestNow }
					if surface == "quota" {
						if _, err := transport.fetchPersonalQuota(context.Background(), account, []byte("SENTINEL_ACCESS")); err == nil {
							t.Fatal("first quota call unexpectedly succeeded")
						}
						if _, err := transport.fetchPersonalQuota(context.Background(), account, []byte("SENTINEL_ACCESS")); err != nil {
							t.Fatalf("second quota call failed: %v", err)
						}
					} else {
						if _, err := transport.fetchPersonalModels(context.Background(), account, []byte("SENTINEL_ACCESS")); err == nil {
							t.Fatal("first models call unexpectedly succeeded")
						}
						if _, err := transport.fetchPersonalModels(context.Background(), account, []byte("SENTINEL_ACCESS")); err != nil {
							t.Fatalf("second models call failed: %v", err)
						}
					}
					wantLoads := int32(2)
					if status == http.StatusUnauthorized {
						wantLoads = 1
					}
					if loadCalls.Load() != wantLoads {
						t.Fatalf("loadCodeAssist calls = %d, want %d", loadCalls.Load(), wantLoads)
					}
				})
			}
		}
	})

	t.Run("403 with UNSUPPORTED_CLIENT invalidates project and preserves compatibility signal", func(t *testing.T) {
		account := testPersonalAccountWithID(t, "inv-compat-403", 1)
		var loadCalls, notified atomic.Int32
		transport, err := NewHTTPTransport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if strings.Contains(r.URL.Path, "loadCodeAssist") {
				loadCalls.Add(1)
				return response(http.StatusOK, `{"cloudaicompanionProject":"project-1"}`), nil
			}
			return response(http.StatusForbidden, `{"error":{"details":[{"reason":"UNSUPPORTED_CLIENT"}]}}`), nil
		}))
		if err != nil {
			t.Fatal(err)
		}
		transport.compatibilityRejected = func() { notified.Add(1) }
		_, quotaErr := transport.fetchPersonalQuota(context.Background(), account, []byte("SENTINEL_ACCESS"))
		var lifecycle app.ProviderLifecycleError
		if !errors.As(quotaErr, &lifecycle) || lifecycle.Classification() != app.ProviderLifecycleCompatibilityUpdateRequired {
			t.Fatalf("err = %v, want compatibility_update_required", quotaErr)
		}
		if notified.Load() != 1 || loadCalls.Load() != 1 {
			t.Fatalf("notified=%d loads=%d, want 1/1", notified.Load(), loadCalls.Load())
		}
		// Cache must have been invalidated before boundedPersonalResponse returned.
		transport.projects.mu.Lock()
		_, stillCached := transport.projects.entries[account.ID]
		transport.projects.mu.Unlock()
		if stillCached {
			t.Fatal("403 with UNSUPPORTED_CLIENT failed to invalidate shared project cache")
		}
	})

	t.Run("SSE embedded active and post-finish 403 and 404 invalidate shared transport cache", func(t *testing.T) {
		cases := []struct {
			name string
			sse  string
		}{
			{
				name: "active stream 403",
				sse:  "data: {\"error\":{\"code\":403,\"status\":\"PERMISSION_DENIED\"}}\n\n",
			},
			{
				name: "active stream 404",
				sse:  "data: {\"error\":{\"code\":404,\"status\":\"NOT_FOUND\"}}\n\n",
			},
			{
				name: "post-finish 403",
				sse: "data: {\"response\":{\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"done\"}]},\"finishReason\":\"STOP\"}]}}\n\n" +
					"data: {\"error\":{\"code\":403,\"status\":\"PERMISSION_DENIED\"}}\n\n",
			},
			{
				name: "post-finish 404",
				sse: "data: {\"response\":{\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"done\"}]},\"finishReason\":\"STOP\"}]}}\n\n" +
					"data: {\"error\":{\"code\":404,\"status\":\"NOT_FOUND\"}}\n\n",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				account := testPersonalAccountWithID(t, "sse-inv-"+strings.ReplaceAll(tc.name, " ", "-"), 1)
				var loadCalls atomic.Int32
				transport, err := NewHTTPTransport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
					switch {
					case strings.Contains(r.URL.Path, "loadCodeAssist"):
						loadCalls.Add(1)
						return response(http.StatusOK, `{"cloudaicompanionProject":"sse-project"}`), nil
					case strings.Contains(r.URL.Path, "streamGenerateContent"):
						return response(http.StatusOK, tc.sse), nil
					case strings.Contains(r.URL.Path, "retrieveUserQuotaSummary"):
						return response(http.StatusOK, `{"groups":[]}`), nil
					default:
						return nil, errors.New("unexpected endpoint")
					}
				}))
				if err != nil {
					t.Fatal(err)
				}
				transport.clock = func() time.Time { return executionTestNow }
				executor := executionTestExecutor(t, account, transport)
				request := executionTestRequest(t, "gemini", account, "gemini-test", true, nil)
				failure := executor.Execute(context.Background(), account, request, func(app.ExecutionEvent) error {
					return nil
				})
				if _, failed := failure.Fact(); !failed {
					t.Fatal("SSE provider error unexpectedly succeeded")
				}
				if _, err := transport.fetchPersonalQuota(context.Background(), account, []byte("SENTINEL_ACCESS")); err != nil {
					t.Fatalf("quota after SSE invalidation failed: %v", err)
				}
				if loadCalls.Load() != 2 {
					t.Fatalf("loadCodeAssist calls = %d, want 2 (SSE error must invalidate shared transport.projects)", loadCalls.Load())
				}
			})
		}
	})
}

func TestSharedProjectCacheDelayed403FromStaleEntryDoesNotEvictFreshEntry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		account := testPersonalAccountWithID(t, "stale-403-account", 1)
		now := executionTestNow
		var mu sync.Mutex
		clock := func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		}
		quotaEntered := make(chan struct{})
		releaseQuota := make(chan struct{})
		var loadCalls, quotaCalls atomic.Int32

		transport, err := NewHTTPTransport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch {
			case strings.Contains(r.URL.Path, "loadCodeAssist"):
				n := loadCalls.Add(1)
				return response(http.StatusOK, fmt.Sprintf(`{"cloudaicompanionProject":"project-%d"}`, n)), nil
			case strings.Contains(r.URL.Path, "retrieveUserQuotaSummary"):
				n := quotaCalls.Add(1)
				if n == 1 {
					close(quotaEntered)
					<-releaseQuota
					return response(http.StatusForbidden, `{"error":{"status":"PERMISSION_DENIED"}}`), nil
				}
				return response(http.StatusOK, `{"groups":[]}`), nil
			default:
				return nil, errors.New("unexpected endpoint")
			}
		}))
		if err != nil {
			t.Fatal(err)
		}
		transport.clock = clock

		var firstErr error
		var wg sync.WaitGroup
		wg.Go(func() {
			_, firstErr = transport.fetchPersonalQuota(context.Background(), account, []byte("SENTINEL_ACCESS"))
		})
		<-quotaEntered

		// Advance clock past TTL so the second call loads a fresh project entry.
		mu.Lock()
		now = now.Add(personalProjectTTL + time.Second)
		mu.Unlock()
		if _, err := transport.fetchPersonalQuota(context.Background(), account, []byte("SENTINEL_ACCESS")); err != nil {
			t.Fatalf("fresh quota failed: %v", err)
		}
		close(releaseQuota)
		wg.Wait()
		if firstErr == nil {
			t.Fatal("first quota unexpectedly succeeded")
		}
		// Third call must reuse the fresh entry (loadCalls stays 2).
		if _, err := transport.fetchPersonalQuota(context.Background(), account, []byte("SENTINEL_ACCESS")); err != nil {
			t.Fatalf("third quota failed: %v", err)
		}
		if loadCalls.Load() != 2 {
			t.Fatalf("loadCodeAssist calls = %d, want 2 (delayed 403 must not evict fresh entry)", loadCalls.Load())
		}
	})
}

func TestDecodePersonalModelsSoftParseMetaAndUpstreamExecutionKey(t *testing.T) {
	payload := []byte(`{
		"models": {
			"MODEL_RAW_GEMINI_4_FLASH": {
				"displayName": "Gemini 4 Flash",
				"apiProvider": "API_PROVIDER_GOOGLE_GEMINI",
				"supportsThinking": true,
				"thinkingLevel": 3,
				"model": "MODEL_GEMINI_4_FLASH_001"
			},
			"claude-sonnet-custom": {
				"displayName": "Claude Custom",
				"apiProvider": "API_PROVIDER_ANTHROPIC_VERTEX",
				"supportsThinking": false,
				"thinkingBudget": 1024,
				"thinkingLevel": 100,
				"model": "MODEL_CLAUDE_SONNET_CUSTOM"
			},
			"soft-invalid-types": {
				"displayName": "Soft Invalid Types",
				"thinkingLevel": {"nested": [1, 2, "x"]},
				"model": 12345,
				"supportsThinking": true,
				"maxTokens": 4096
			},
			"soft-out-of-range": {
				"displayName": "Soft Out Of Range",
				"thinkingLevel": 4,
				"model": "lowercase_invalid",
				"supportsThinking": true
			},
			"soft-float-and-long": {
				"displayName": "Soft Float And Long",
				"thinkingLevel": 1.0,
				"model": "` + strings.Repeat("A", 129) + `",
				"supportsThinking": true
			},
			"soft-string-level": {
				"displayName": "Soft String Level",
				"thinkingLevel": "2",
				"model": "1INVALID_START",
				"supportsThinking": true
			},
			"valid-level-1": {
				"displayName": "Valid Level 1",
				"thinkingLevel": 1,
				"model": "A",
				"supportsThinking": true
			},
			"valid-level-2": {
				"displayName": "Valid Level 2",
				"thinkingLevel": 2,
				"model": "` + strings.Repeat("Z", 128) + `",
				"supportsThinking": true
			}
		},
		"agentModelSorts": [{
			"groups": [{
				"modelIds": [
					"MODEL_RAW_GEMINI_4_FLASH",
					"claude-sonnet-custom",
					"soft-invalid-types",
					"soft-out-of-range",
					"soft-float-and-long",
					"soft-string-level",
					"valid-level-1",
					"valid-level-2"
				]
			}]
		}]
	}`)

	variants, metaSnap, diagnostics, err := decodePersonalModelsWithMetaAndDiagnostics(payload)
	if err != nil {
		t.Fatalf("decode failed: %v (reason=%s)", err, diagnostics.FailureReason())
	}
	if variants.Len() != 8 || !diagnostics.Valid() {
		t.Fatalf("variants=%d diagnostics=%#v", variants.Len(), diagnostics)
	}

	// Verify HostModelID != UpstreamExecutionModelID is keyed strictly by UpstreamExecutionModelID.
	projectedHostID, _ := models.ParseUpstreamExecutionModelID("gemini-4-flash")
	rawExecID, _ := models.ParseUpstreamExecutionModelID("MODEL_RAW_GEMINI_4_FLASH")
	if _, wrongKey := metaSnap.models[projectedHostID]; wrongKey {
		t.Fatal("meta map was keyed by projected HostModelID instead of UpstreamExecutionModelID")
	}
	geminiMeta, ok := metaSnap.models[rawExecID]
	if !ok || geminiMeta.family != "gemini" || !geminiMeta.supportsThinking ||
		!geminiMeta.hasThinkingLevel || geminiMeta.thinkingLevel != 3 ||
		geminiMeta.modelEnum != "MODEL_GEMINI_4_FLASH_001" {
		t.Fatalf("gemini meta = %#v (ok=%t)", geminiMeta, ok)
	}

	// Verify supportsThinking comes from facts.supportsThinking (not thinkingBudget).
	claudeExecID, _ := models.ParseUpstreamExecutionModelID("claude-sonnet-custom")
	claudeMeta, ok := metaSnap.models[claudeExecID]
	if !ok || claudeMeta.family != "claude" || claudeMeta.supportsThinking ||
		!claudeMeta.hasThinkingLevel || claudeMeta.thinkingLevel != 100 ||
		claudeMeta.modelEnum != "MODEL_CLAUDE_SONNET_CUSTOM" {
		t.Fatalf("claude meta = %#v (ok=%t)", claudeMeta, ok)
	}

	// Verify soft-invalid values did not reject entries or corrupt subsequent fields.
	for _, id := range []string{"soft-invalid-types", "soft-out-of-range", "soft-float-and-long", "soft-string-level"} {
		execID, _ := models.ParseUpstreamExecutionModelID(id)
		m, found := metaSnap.models[execID]
		if !found || m.hasThinkingLevel || m.modelEnum != "" || !m.supportsThinking || m.family != "other" {
			t.Fatalf("soft-invalid %s meta = %#v (found=%t)", id, m, found)
		}
	}

	// Verify boundary valid levels 1 and 2 and 1-char / 128-char model enums.
	level1ID, _ := models.ParseUpstreamExecutionModelID("valid-level-1")
	if m := metaSnap.models[level1ID]; !m.hasThinkingLevel || m.thinkingLevel != 1 || m.modelEnum != "A" {
		t.Fatalf("valid-level-1 meta = %#v", m)
	}
	level2ID, _ := models.ParseUpstreamExecutionModelID("valid-level-2")
	if m := metaSnap.models[level2ID]; !m.hasThinkingLevel || m.thinkingLevel != 2 || len(m.modelEnum) != 128 {
		t.Fatalf("valid-level-2 meta = %#v", m)
	}
}

func TestDecodePersonalModelsRejectsDuplicateAndMalformedMetaFields(t *testing.T) {
	cases := []struct {
		name    string
		payload string
	}{
		{
			name:    "duplicate thinkingLevel rejected as invalid_facts",
			payload: `{"models":{"m1":{"thinkingLevel":1,"thinkingLevel":2}},"agentModelSorts":[]}`,
		},
		{
			name:    "duplicate model rejected as invalid_facts",
			payload: `{"models":{"m1":{"model":"MODEL_A","model":"MODEL_B"}},"agentModelSorts":[]}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			variants, metaSnap, diagnostics, err := decodePersonalModelsWithMetaAndDiagnostics([]byte(tc.payload))
			if err != nil || variants.Len() != 0 || len(metaSnap.models) != 0 || diagnostics.InvalidFactsCount() != 1 {
				t.Fatalf("duplicate meta field handling: err=%v variants=%d meta=%d invalidFacts=%d",
					err, variants.Len(), len(metaSnap.models), diagnostics.InvalidFactsCount())
			}
		})
	}
}

func TestClientPresentationSnapshotWithContextStateVersionAndPhases(t *testing.T) {
	store, ok := newClientPresentationStore()
	if !ok {
		t.Fatal("newClientPresentationStore failed")
	}
	snap, key, ok := store.snapshotWithContext()
	if !ok || snap.stateVersion != 1 || key.stateVersion != 1 || key.storedRevision != 0 ||
		key.phase != personalPresentationPhaseBaseline ||
		key.version != personalClientVersionValue || key.changelist != personalClientChangelistValue {
		t.Fatalf("baseline snapshotWithContext = snap:%+v key:%+v ok:%t", snap, key, ok)
	}

	now := currentMonotonicWallClockUnix()
	futureV3 := personalPresentationV3{
		compatibilityGeneration: 3,
		revision:                2,
		issuedAtUnix:            now + maxFutureStartSecs + 600,
		expiresAtUnix:           now + maxFutureStartSecs + 7200,
		personalAPIVersion:      "v1internal",
		clientVersion:           mustClientVersionForTest(t, "2.0.0"),
		clientChangelist:        "2000000001",
	}
	futureSnap, _ := futureV3.snapshot()
	if !store.setInitialLKG(futureSnap) {
		t.Fatal("setInitialLKG rev 2 failed")
	}
	snapFuture, keyFuture, ok := store.snapshotWithContext()
	if !ok || snapFuture.revision != 0 || keyFuture.stateVersion != 2 || keyFuture.storedRevision != 2 ||
		keyFuture.phase != personalPresentationPhaseFuture ||
		keyFuture.version != personalClientVersionValue || keyFuture.changelist != personalClientChangelistValue {
		t.Fatalf("future phase = snap:%+v key:%+v ok:%t", snapFuture, keyFuture, ok)
	}

	activeV3 := personalPresentationV3{
		compatibilityGeneration: 3,
		revision:                3,
		issuedAtUnix:            now - 60,
		expiresAtUnix:           now + 3600,
		personalAPIVersion:      "v1internal",
		clientVersion:           mustClientVersionForTest(t, "2.1.0"),
		clientChangelist:        "2000000002",
	}
	if !store.applyPersonalV3(activeV3) {
		t.Fatal("applyPersonalV3 rev 3 failed")
	}
	snapActive, keyActive, ok := store.snapshotWithContext()
	if !ok || snapActive.revision != 3 || snapActive.stateVersion != 3 ||
		keyActive.stateVersion != 3 || keyActive.storedRevision != 3 ||
		keyActive.phase != personalPresentationPhaseActive ||
		keyActive.version != "2.1.0" || keyActive.changelist != "2000000002" {
		t.Fatalf("active phase = snap:%+v key:%+v ok:%t", snapActive, keyActive, ok)
	}

	// Rejected downgrade does not advance stateVersion.
	if store.applyPersonalV3(futureV3) {
		t.Fatal("downgrade unexpectedly applied")
	}
	if currentKey, _ := store.currentContextKey(); currentKey != keyActive {
		t.Fatalf("rejected update mutated context key: %+v != %+v", currentKey, keyActive)
	}

	// Apply an already-expired rev 4 to verify Expired phase returns baseline snapshot with storedRevision=4.
	expiredV3 := personalPresentationV3{
		compatibilityGeneration: 3,
		revision:                4,
		issuedAtUnix:            now - 7200,
		expiresAtUnix:           now - 60,
		personalAPIVersion:      "v1internal",
		clientVersion:           mustClientVersionForTest(t, "2.2.0"),
		clientChangelist:        "2000000003",
	}
	if !store.applyPersonalV3(expiredV3) {
		t.Fatal("applyPersonalV3 rev 4 failed")
	}
	snapExpired, keyExpired, ok := store.snapshotWithContext()
	if !ok || snapExpired.revision != 0 || keyExpired.stateVersion != 4 || keyExpired.storedRevision != 4 ||
		keyExpired.phase != personalPresentationPhaseExpired ||
		keyExpired.version != personalClientVersionValue || keyExpired.changelist != personalClientChangelistValue {
		t.Fatalf("expired phase = snap:%+v key:%+v ok:%t", snapExpired, keyExpired, ok)
	}
	if keyFuture == keyExpired || keyActive == keyExpired || key == keyExpired {
		t.Fatal("context keys collided across phases/versions")
	}
}

func TestPersonalModelMetaPublishedSeqSurvives64AccountLRUEviction(t *testing.T) {
	projects := &executionProjectCache{}
	presentation, ok := newClientPresentationStore()
	if !ok {
		t.Fatal("newClientPresentationStore failed")
	}
	_, key, _ := presentation.snapshotWithContext()
	metaCache := &personalModelMetaCache{}
	clock := func() time.Time { return executionTestNow }

	accountA := testPersonalAccountWithID(t, "seq-account-a", 1)
	_, entryA, err := projects.getError(context.Background(), accountA, clock, func() ([]byte, error) {
		return []byte("project-a"), nil
	})
	if err != nil {
		t.Fatal(err)
	}

	seqOld := metaCache.nextFetchSeq()
	seqNew := metaCache.nextFetchSeq()
	execID, _ := models.ParseUpstreamExecutionModelID("gemini-seq")
	newSnap := personalModelMetaSnapshot{
		models: map[models.UpstreamExecutionModelID]personalModelMeta{
			execID: {family: "gemini", supportsThinking: true, thinkingLevel: 3, hasThinkingLevel: true, modelEnum: "MODEL_NEW"},
		},
		bytes: personalModelMetaAccountOverhead + personalModelMetaEntryBytes(execID, personalModelMeta{family: "gemini", modelEnum: "MODEL_NEW"}),
	}
	if !metaCache.publish(accountA.ID, entryA, key, seqNew, newSnap, projects, presentation) {
		t.Fatal("publish seqNew failed")
	}

	// Evict accountA from the 64-account meta LRU by inserting 64 other accounts.
	for i := range maxPersonalModelMetaAccounts {
		other := testPersonalAccountWithID(t, fmt.Sprintf("evict-account-%d", i), 1)
		_, otherEntry, loadErr := projects.getError(context.Background(), other, clock, func() ([]byte, error) {
			return []byte(fmt.Sprintf("project-%d", i)), nil
		})
		if loadErr != nil {
			t.Fatal(loadErr)
		}
		otherSnap := personalModelMetaSnapshot{
			models: map[models.UpstreamExecutionModelID]personalModelMeta{
				execID: {family: "gemini", modelEnum: "MODEL_OTHER"},
			},
			bytes: personalModelMetaAccountOverhead + personalModelMetaEntryBytes(execID, personalModelMeta{family: "gemini", modelEnum: "MODEL_OTHER"}),
		}
		if !metaCache.publish(other.ID, otherEntry, key, metaCache.nextFetchSeq(), otherSnap, projects, presentation) {
			t.Fatalf("publish other account %d failed", i)
		}
	}

	metaCache.mu.Lock()
	_, accountAResident := metaCache.accounts[accountA.ID]
	residentCount := len(metaCache.accounts)
	metaCache.mu.Unlock()
	if accountAResident || residentCount != maxPersonalModelMetaAccounts {
		t.Fatalf("accountA resident=%t count=%d, want false/%d", accountAResident, residentCount, maxPersonalModelMetaAccounts)
	}

	// Stale seqOld arriving after LRU eviction must STILL be rejected via entryA.metaPublishedSeq.
	oldSnap := personalModelMetaSnapshot{
		models: map[models.UpstreamExecutionModelID]personalModelMeta{
			execID: {family: "gemini", modelEnum: "MODEL_STALE"},
		},
		bytes: personalModelMetaAccountOverhead + personalModelMetaEntryBytes(execID, personalModelMeta{family: "gemini", modelEnum: "MODEL_STALE"}),
	}
	if metaCache.publish(accountA.ID, entryA, key, seqOld, oldSnap, projects, presentation) {
		t.Fatal("stale seqOld published after 64-account LRU eviction")
	}

	// A strictly newer seq3 still succeeds.
	seqNewer := metaCache.nextFetchSeq()
	if !metaCache.publish(accountA.ID, entryA, key, seqNewer, newSnap, projects, presentation) {
		t.Fatal("seqNewer failed to publish")
	}
}

func TestPersonalModelMeta513ModelPrefixAndMultiAccount256KiBLRUEviction(t *testing.T) {
	t.Run("513 models keep full catalog and selector-ordered 512 meta prefix", func(t *testing.T) {
		var modelsBuf, selectorBuf strings.Builder
		modelsBuf.WriteString(`{"models":{`)
		selectorBuf.WriteString(`"agentModelSorts":[{"groups":[{"modelIds":[`)
		for i := range 513 {
			if i > 0 {
				modelsBuf.WriteByte(',')
				selectorBuf.WriteByte(',')
			}
			id := fmt.Sprintf("model-order-%03d", i)
			fmt.Fprintf(&modelsBuf, `%q:{"displayName":"Model %d","supportsThinking":true,"thinkingLevel":2,"model":"MODEL_%03d"}`, id, i, i)
			fmt.Fprintf(&selectorBuf, `%q`, id)
		}
		modelsBuf.WriteString(`},`)
		selectorBuf.WriteString(`]}]}]}`)
		payload := []byte(modelsBuf.String() + selectorBuf.String())

		variants, metaSnap, diagnostics, err := decodePersonalModelsWithMetaAndDiagnostics(payload)
		if err != nil {
			t.Fatalf("decode 513 models failed: %v (reason=%s)", err, diagnostics.FailureReason())
		}
		if variants.Len() != 513 {
			t.Fatalf("catalog variants = %d, want 513 (catalog limit unaffected)", variants.Len())
		}
		if len(metaSnap.models) != maxPersonalModelMetaModelsPerAccount {
			t.Fatalf("meta models = %d, want %d", len(metaSnap.models), maxPersonalModelMetaModelsPerAccount)
		}
		firstID, _ := models.ParseUpstreamExecutionModelID("model-order-000")
		lastIncludedID, _ := models.ParseUpstreamExecutionModelID("model-order-511")
		excludedID, _ := models.ParseUpstreamExecutionModelID("model-order-512")
		if _, ok := metaSnap.models[firstID]; !ok {
			t.Fatal("first selector model missing from meta prefix")
		}
		if _, ok := metaSnap.models[lastIncludedID]; !ok {
			t.Fatal("512th selector model missing from meta prefix")
		}
		if _, ok := metaSnap.models[excludedID]; ok {
			t.Fatal("513th selector model was not truncated from meta prefix")
		}
		if metaSnap.bytes > maxPersonalModelMetaBytes {
			t.Fatalf("meta bytes = %d > %d", metaSnap.bytes, maxPersonalModelMetaBytes)
		}
	})

	t.Run("multi-account 256 KiB budget evicts LRU accounts first and preserves new full prefix", func(t *testing.T) {
		projects := &executionProjectCache{}
		presentation, ok := newClientPresentationStore()
		if !ok {
			t.Fatal("newClientPresentationStore failed")
		}
		_, key, _ := presentation.snapshotWithContext()
		metaCache := &personalModelMetaCache{}
		clock := func() time.Time { return executionTestNow }

		makeBigSnapshot := func(tag string, count int) personalModelMetaSnapshot {
			m := make(map[models.UpstreamExecutionModelID]personalModelMeta, count)
			bytesTotal := personalModelMetaAccountOverhead
			enum := strings.Repeat("M", 120)
			for i := range count {
				id, _ := models.ParseUpstreamExecutionModelID(fmt.Sprintf("%s-model-%03d-%s", tag, i, strings.Repeat("x", 60)))
				meta := personalModelMeta{family: "gemini", supportsThinking: true, thinkingLevel: 3, hasThinkingLevel: true, modelEnum: enum}
				m[id] = meta
				bytesTotal += personalModelMetaEntryBytes(id, meta)
			}
			return personalModelMetaSnapshot{models: m, bytes: bytesTotal}
		}

		// Each account snapshot is ~70 KiB (240 models * ~295 B), so 3 fit (~210 KiB)
		// and adding a 4th (~280 KiB > 256 KiB) must evict the LRU account first.
		entries := make([]*executionProjectEntry, 4)
		accts := make([]accounts.Account, 4)
		for i := range 3 {
			accts[i] = testPersonalAccountWithID(t, fmt.Sprintf("budget-acct-%d", i), 1)
			var err error
			_, entries[i], err = projects.getError(context.Background(), accts[i], clock, func() ([]byte, error) {
				return []byte(fmt.Sprintf("proj-%d", i)), nil
			})
			if err != nil {
				t.Fatal(err)
			}
			snap := makeBigSnapshot(fmt.Sprintf("a%d", i), 240)
			if !metaCache.publish(accts[i].ID, entries[i], key, metaCache.nextFetchSeq(), snap, projects, presentation) {
				t.Fatalf("publish account %d failed", i)
			}
		}

		// Touch account 0 so account 1 becomes least recently used.
		touchID, _ := models.ParseUpstreamExecutionModelID(fmt.Sprintf("a0-model-000-%s", strings.Repeat("x", 60)))
		metaCache.mu.Lock()
		_, found, warmed, _ := metaCache.lookupLocked(accts[0].ID, entries[0], key, touchID, clock())
		metaCache.mu.Unlock()
		if !found || !warmed {
			t.Fatal("account 0 lookup missed before eviction test")
		}

		// Publish account 3 (~70 KiB); must evict account 1 (LRU), keep accounts 0, 2, 3 and <= 256 KiB.
		accts[3] = testPersonalAccountWithID(t, "budget-acct-3", 1)
		var err error
		_, entries[3], err = projects.getError(context.Background(), accts[3], clock, func() ([]byte, error) {
			return []byte("proj-3"), nil
		})
		if err != nil {
			t.Fatal(err)
		}
		snap3 := makeBigSnapshot("a3", 240)
		if !metaCache.publish(accts[3].ID, entries[3], key, metaCache.nextFetchSeq(), snap3, projects, presentation) {
			t.Fatal("publish account 3 failed")
		}

		metaCache.mu.Lock()
		_, has0 := metaCache.accounts[accts[0].ID]
		_, has1 := metaCache.accounts[accts[1].ID]
		_, has2 := metaCache.accounts[accts[2].ID]
		acct3Entry := metaCache.accounts[accts[3].ID]
		totalBytes := metaCache.totalBytes
		metaCache.mu.Unlock()

		if has1 {
			t.Fatal("LRU account 1 was not evicted under 256 KiB budget")
		}
		if !has0 || !has2 || acct3Entry == nil || !acct3Entry.warmed || len(acct3Entry.models) != 240 {
			t.Fatalf("unexpected post-eviction residency: has0=%t has2=%t acct3=%v", has0, has2, acct3Entry)
		}
		if totalBytes > maxPersonalModelMetaBytes || totalBytes <= 0 {
			t.Fatalf("totalBytes = %d, want in (0, %d]", totalBytes, maxPersonalModelMetaBytes)
		}

		// Updating an existing account deducts its old bytes first (does not evict unrelated accounts).
		snap3Updated := makeBigSnapshot("a3u", 240)
		if !metaCache.publish(accts[3].ID, entries[3], key, metaCache.nextFetchSeq(), snap3Updated, projects, presentation) {
			t.Fatal("update account 3 failed")
		}
		metaCache.mu.Lock()
		_, stillHas0 := metaCache.accounts[accts[0].ID]
		_, stillHas2 := metaCache.accounts[accts[2].ID]
		updatedTotal := metaCache.totalBytes
		metaCache.mu.Unlock()
		if !stillHas0 || !stillHas2 || updatedTotal > maxPersonalModelMetaBytes {
			t.Fatalf("same-account update over-evicted or broke byte accounting: has0=%t has2=%t bytes=%d",
				stillHas0, stillHas2, updatedTotal)
		}
	})
}

func TestWarmPersonalModelMetaRaw401PreservesProjectNoCooldownAndStopsWaiterStorm(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		account := testPersonalAccountWithID(t, "warm-401-account", 1)
		entered := make(chan struct{})
		release := make(chan struct{})
		var fetchCalls atomic.Int32

		transport, err := NewHTTPTransport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if strings.Contains(r.URL.Path, "loadCodeAssist") {
				return response(http.StatusOK, `{"cloudaicompanionProject":"warm-401-project"}`), nil
			}
			n := fetchCalls.Add(1)
			if n == 1 {
				close(entered)
				<-release
				return response(http.StatusUnauthorized, `{"error":{"code":401,"status":"UNAUTHENTICATED"}}`), nil
			}
			return response(http.StatusOK, `{"models":{"gemini-warm":{"supportsThinking":true,"thinkingLevel":2,"model":"MODEL_GEMINI_WARM"}},"agentModelSorts":[{"groups":[{"modelIds":["gemini-warm"]}]}]}`), nil
		}))
		if err != nil {
			t.Fatal(err)
		}
		clock := func() time.Time { return executionTestNow }
		transport.clock = clock
		presentation, presKey, _ := transport.clientPresentation.snapshotWithContext()
		project, entry, err := transport.projects.getError(context.Background(), account, clock, func() ([]byte, error) {
			return transport.loadPersonalProject(context.Background(), []byte("SENTINEL_ACCESS"), presentation)
		})
		if err != nil {
			t.Fatal(err)
		}
		defer clear(project)
		modelID, _ := models.ParseUpstreamExecutionModelID("gemini-warm")

		var (
			leaderFound, waiterFound     bool
			leaderFailure, waiterFailure app.ExecutionFailure
			wg                           sync.WaitGroup
		)
		wg.Go(func() {
			_, leaderFound, leaderFailure = transport.warmPersonalModelMeta(
				context.Background(), account, []byte("SENTINEL_ACCESS"), project, entry, presentation, presKey, modelID, clock,
			)
		})
		<-entered
		wg.Go(func() {
			_, waiterFound, waiterFailure = transport.warmPersonalModelMeta(
				context.Background(), account, []byte("SENTINEL_ACCESS"), project, entry, presentation, presKey, modelID, clock,
			)
		})
		synctest.Wait()
		close(release)
		wg.Wait()

		if leaderFound || waiterFound {
			t.Fatalf("unexpected hit on 401: leader=%t waiter=%t", leaderFound, waiterFound)
		}
		if _, failed := leaderFailure.Fact(); failed {
			t.Fatalf("leader 401 returned terminal failure: %v", leaderFailure)
		}
		if _, failed := waiterFailure.Fact(); failed {
			t.Fatalf("waiter 401 returned terminal failure: %v", waiterFailure)
		}
		if fetchCalls.Load() != 1 {
			t.Fatalf("fetchAvailableModels calls = %d, want 1 (waiter must drop to Mode 2 without re-storming)", fetchCalls.Load())
		}
		if !transport.projects.isCurrent(account.ID, entry) {
			t.Fatal("raw 401 invalidated projectEntry")
		}
		// No cooldown written: subsequent call immediately attempts warm and succeeds.
		meta, found, failure := transport.warmPersonalModelMeta(
			context.Background(), account, []byte("SENTINEL_ACCESS"), project, entry, presentation, presKey, modelID, clock,
		)
		if _, failed := failure.Fact(); failed || !found || meta.modelEnum != "MODEL_GEMINI_WARM" || fetchCalls.Load() != 2 {
			t.Fatalf("post-401 warm = meta:%+v found:%t failure:%v calls:%d", meta, found, failure, fetchCalls.Load())
		}
	})
}

func TestWarmPersonalModelMetaTimeoutCooldownAndRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		account := testPersonalAccountWithID(t, "warm-timeout-account", 1)
		var fetchCalls atomic.Int32
		transport, err := NewHTTPTransport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if strings.Contains(r.URL.Path, "loadCodeAssist") {
				return response(http.StatusOK, `{"cloudaicompanionProject":"warm-timeout-project"}`), nil
			}
			if fetchCalls.Add(1) == 1 {
				<-r.Context().Done()
				return nil, r.Context().Err()
			}
			return response(http.StatusOK, `{"models":{"gemini-warm":{"supportsThinking":true,"thinkingLevel":1,"model":"MODEL_RECOVERED"}},"agentModelSorts":[{"groups":[{"modelIds":["gemini-warm"]}]}]}`), nil
		}))
		if err != nil {
			t.Fatal(err)
		}
		clock := time.Now
		transport.clock = clock
		presentation, presKey, _ := transport.clientPresentation.snapshotWithContext()
		project, entry, err := transport.projects.getError(context.Background(), account, clock, func() ([]byte, error) {
			return transport.loadPersonalProject(context.Background(), []byte("SENTINEL_ACCESS"), presentation)
		})
		if err != nil {
			t.Fatal(err)
		}
		defer clear(project)
		modelID, _ := models.ParseUpstreamExecutionModelID("gemini-warm")

		start := time.Now()
		_, found, failure := transport.warmPersonalModelMeta(
			context.Background(), account, []byte("SENTINEL_ACCESS"), project, entry, presentation, presKey, modelID, clock,
		)
		elapsed := time.Since(start)
		if _, failed := failure.Fact(); failed || found || elapsed != personalModelMetaWarmTimeout {
			t.Fatalf("timeout result = found:%t failure:%v elapsed:%v", found, failure, elapsed)
		}

		// Within 60s cooldown: returns Mode 2 immediately with 0 additional HTTP calls.
		time.Sleep(personalModelMetaCooldown - time.Second)
		_, found, failure = transport.warmPersonalModelMeta(
			context.Background(), account, []byte("SENTINEL_ACCESS"), project, entry, presentation, presKey, modelID, clock,
		)
		if _, failed := failure.Fact(); failed || found || fetchCalls.Load() != 1 {
			t.Fatalf("cooldown bypassed: found:%t failure:%v calls:%d", found, failure, fetchCalls.Load())
		}

		// After 60s cooldown expires: re-warms and succeeds.
		time.Sleep(time.Second)
		meta, found, failure := transport.warmPersonalModelMeta(
			context.Background(), account, []byte("SENTINEL_ACCESS"), project, entry, presentation, presKey, modelID, clock,
		)
		if _, failed := failure.Fact(); failed || !found || meta.modelEnum != "MODEL_RECOVERED" || fetchCalls.Load() != 2 {
			t.Fatalf("post-cooldown warm = meta:%+v found:%t failure:%v calls:%d", meta, found, failure, fetchCalls.Load())
		}
	})
}

func TestWarmPersonalModelMetaLeaderCancelPromotesWaiterWithRemainingBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		account := testPersonalAccountWithID(t, "warm-promote-account", 1)
		firstEntered := make(chan struct{})
		var fetchCalls atomic.Int32
		transport, err := NewHTTPTransport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if strings.Contains(r.URL.Path, "loadCodeAssist") {
				return response(http.StatusOK, `{"cloudaicompanionProject":"warm-promote-project"}`), nil
			}
			n := fetchCalls.Add(1)
			if n == 1 {
				close(firstEntered)
				<-r.Context().Done()
				return nil, r.Context().Err()
			}
			return response(http.StatusOK, `{"models":{"gemini-warm":{"supportsThinking":true,"thinkingLevel":3,"model":"MODEL_PROMOTED"}},"agentModelSorts":[{"groups":[{"modelIds":["gemini-warm"]}]}]}`), nil
		}))
		if err != nil {
			t.Fatal(err)
		}
		clock := time.Now
		transport.clock = clock
		presentation, presKey, _ := transport.clientPresentation.snapshotWithContext()
		project, entry, err := transport.projects.getError(context.Background(), account, clock, func() ([]byte, error) {
			return transport.loadPersonalProject(context.Background(), []byte("SENTINEL_ACCESS"), presentation)
		})
		if err != nil {
			t.Fatal(err)
		}
		defer clear(project)
		modelID, _ := models.ParseUpstreamExecutionModelID("gemini-warm")

		leaderCtx, cancelLeader := context.WithCancel(context.Background())
		var (
			leaderFailure, waiterFailure app.ExecutionFailure
			waiterMeta                   personalModelMeta
			waiterFound                  bool
			wg                           sync.WaitGroup
		)
		wg.Go(func() {
			_, _, leaderFailure = transport.warmPersonalModelMeta(
				leaderCtx, account, []byte("SENTINEL_ACCESS"), project, entry, presentation, presKey, modelID, clock,
			)
		})
		<-firstEntered
		wg.Go(func() {
			waiterMeta, waiterFound, waiterFailure = transport.warmPersonalModelMeta(
				context.Background(), account, []byte("SENTINEL_ACCESS"), project, entry, presentation, presKey, modelID, clock,
			)
		})
		synctest.Wait()
		time.Sleep(time.Second)
		cancelLeader()
		wg.Wait()

		if fact, _ := leaderFailure.Fact(); fact != app.ExecutionFailureCancellation {
			t.Fatalf("leader failure = %v, want cancellation", fact)
		}
		if _, failed := waiterFailure.Fact(); failed || !waiterFound || waiterMeta.modelEnum != "MODEL_PROMOTED" {
			t.Fatalf("waiter promotion = meta:%+v found:%t failure:%v", waiterMeta, waiterFound, waiterFailure)
		}
		if fetchCalls.Load() != 2 {
			t.Fatalf("fetch calls = %d, want 2", fetchCalls.Load())
		}
	})
}

func TestWarmPersonalModelMetaWaiterCtxErrBeatsCompatRejected(t *testing.T) {
	// Repeat across multiple iterations to prove deterministic priority even when
	// both ctx.Done() and flight.done are ready simultaneously.
	for i := range 20 {
		t.Run(fmt.Sprintf("iter_%d", i), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				account := testPersonalAccountWithID(t, fmt.Sprintf("warm-compat-prio-%d", i), 1)
				entered := make(chan struct{})
				release := make(chan struct{})
				var fetchCalls, notified atomic.Int32
				transport, err := NewHTTPTransport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if strings.Contains(r.URL.Path, "loadCodeAssist") {
						return response(http.StatusOK, `{"cloudaicompanionProject":"warm-compat-project"}`), nil
					}
					fetchCalls.Add(1)
					close(entered)
					<-release
					// Also verify 401 with UNSUPPORTED_CLIENT still reports compatibility rejection.
					return response(http.StatusUnauthorized, `{"error":{"details":[{"reason":"UNSUPPORTED_CLIENT"}]}}`), nil
				}))
				if err != nil {
					t.Fatal(err)
				}
				transport.compatibilityRejected = func() { notified.Add(1) }
				clock := time.Now
				transport.clock = clock
				presentation, presKey, _ := transport.clientPresentation.snapshotWithContext()
				project, entry, err := transport.projects.getError(context.Background(), account, clock, func() ([]byte, error) {
					return transport.loadPersonalProject(context.Background(), []byte("SENTINEL_ACCESS"), presentation)
				})
				if err != nil {
					t.Fatal(err)
				}
				defer clear(project)
				modelID, _ := models.ParseUpstreamExecutionModelID("gemini-warm")

				canceledWaiterCtx, cancelWaiter := context.WithCancel(context.Background())
				var (
					leaderFailure, canceledWaiterFailure, liveWaiterFailure app.ExecutionFailure
					wg                                                      sync.WaitGroup
				)
				wg.Go(func() {
					_, _, leaderFailure = transport.warmPersonalModelMeta(
						context.Background(), account, []byte("SENTINEL_ACCESS"), project, entry, presentation, presKey, modelID, clock,
					)
				})
				<-entered
				wg.Go(func() {
					_, _, canceledWaiterFailure = transport.warmPersonalModelMeta(
						canceledWaiterCtx, account, []byte("SENTINEL_ACCESS"), project, entry, presentation, presKey, modelID, clock,
					)
				})
				wg.Go(func() {
					_, _, liveWaiterFailure = transport.warmPersonalModelMeta(
						context.Background(), account, []byte("SENTINEL_ACCESS"), project, entry, presentation, presKey, modelID, clock,
					)
				})
				synctest.Wait()
				cancelWaiter()
				close(release)
				wg.Wait()

				if fact, _ := leaderFailure.Fact(); fact != app.ExecutionFailureCompatibilityUpdateRequired {
					t.Fatalf("leader failure = %v, want compatibility_update_required", fact)
				}
				if fact, _ := liveWaiterFailure.Fact(); fact != app.ExecutionFailureCompatibilityUpdateRequired {
					t.Fatalf("live waiter failure = %v, want compatibility_update_required", fact)
				}
				if fact, _ := canceledWaiterFailure.Fact(); fact != app.ExecutionFailureCancellation {
					t.Fatalf("canceled waiter failure = %v, want cancellation (ctx.Err() must beat compatRejected)", fact)
				}
				if fetchCalls.Load() != 1 || notified.Load() != 1 {
					t.Fatalf("fetchCalls=%d notified=%d, want 1/1", fetchCalls.Load(), notified.Load())
				}
			})
		})
	}
}

func TestWarmPersonalModelMetaSuccessWinsWhenWarmCtxExpiresBeforeDecode(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		account := testPersonalAccountWithID(t, "warm-decode-wins-account", 1)
		payload := []byte(`{"models":{"gemini-warm":{"supportsThinking":true,"thinkingLevel":2,"model":"MODEL_DECODE_WINS"}},"agentModelSorts":[{"groups":[{"modelIds":["gemini-warm"]}]}]}`)
		transport, err := NewHTTPTransport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if strings.Contains(r.URL.Path, "loadCodeAssist") {
				return response(http.StatusOK, `{"cloudaicompanionProject":"warm-decode-project"}`), nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body: &expireWarmOnEOFBody{
					data:  payload,
					delay: personalModelMetaWarmTimeout + time.Millisecond,
				},
			}, nil
		}))
		if err != nil {
			t.Fatal(err)
		}
		clock := time.Now
		transport.clock = clock
		presentation, presKey, _ := transport.clientPresentation.snapshotWithContext()
		project, entry, err := transport.projects.getError(context.Background(), account, clock, func() ([]byte, error) {
			return transport.loadPersonalProject(context.Background(), []byte("SENTINEL_ACCESS"), presentation)
		})
		if err != nil {
			t.Fatal(err)
		}
		defer clear(project)
		modelID, _ := models.ParseUpstreamExecutionModelID("gemini-warm")

		meta, found, failure := transport.warmPersonalModelMeta(
			context.Background(), account, []byte("SENTINEL_ACCESS"), project, entry, presentation, presKey, modelID, clock,
		)
		if _, failed := failure.Fact(); failed || !found || meta.modelEnum != "MODEL_DECODE_WINS" {
			t.Fatalf("decode-wins result = meta:%+v found:%t failure:%v", meta, found, failure)
		}
		// Must have published with no cooldown set.
		transport.modelMeta.mu.Lock()
		cached, hit, warmed, inCooldown := transport.modelMeta.lookupLocked(account.ID, entry, presKey, modelID, clock())
		transport.modelMeta.mu.Unlock()
		if !hit || !warmed || inCooldown || cached.modelEnum != "MODEL_DECODE_WINS" {
			t.Fatalf("post-decode-wins cache = cached:%+v hit:%t warmed:%t cooldown:%t", cached, hit, warmed, inCooldown)
		}
	})
}

func TestWarmPersonalModelMetaWriteGateRejectionStillReturnsInFlightMeta(t *testing.T) {
	account := testPersonalAccountWithID(t, "warm-gate-reject-account", 1)
	var transport *HTTPTransport
	now := currentMonotonicWallClockUnix()
	var err error
	transport, err = NewHTTPTransport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Path, "loadCodeAssist") {
			return response(http.StatusOK, `{"cloudaicompanionProject":"warm-gate-project"}`), nil
		}
		// Advance clientPresentation mid-flight so the write gate rejects caching.
		transport.clientPresentation.applyPersonalV3(personalPresentationV3{
			compatibilityGeneration: 3,
			revision:                2,
			issuedAtUnix:            now - 60,
			expiresAtUnix:           now + 3600,
			personalAPIVersion:      "v1internal",
			clientVersion:           mustClientVersionForTest(t, "2.0.0"),
			clientChangelist:        "2000000001",
		})
		return response(http.StatusOK, `{"models":{"gemini-warm":{"supportsThinking":true,"thinkingLevel":3,"model":"MODEL_INFLIGHT"}},"agentModelSorts":[{"groups":[{"modelIds":["gemini-warm"]}]}]}`), nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	clock := func() time.Time { return executionTestNow }
	transport.clock = clock
	presentation, presKey, _ := transport.clientPresentation.snapshotWithContext()
	project, entry, err := transport.projects.getError(context.Background(), account, clock, func() ([]byte, error) {
		return transport.loadPersonalProject(context.Background(), []byte("SENTINEL_ACCESS"), presentation)
	})
	if err != nil {
		t.Fatal(err)
	}
	defer clear(project)
	modelID, _ := models.ParseUpstreamExecutionModelID("gemini-warm")

	meta, found, failure := transport.warmPersonalModelMeta(
		context.Background(), account, []byte("SENTINEL_ACCESS"), project, entry, presentation, presKey, modelID, clock,
	)
	if _, failed := failure.Fact(); failed || !found || meta.modelEnum != "MODEL_INFLIGHT" {
		t.Fatalf("in-flight meta = %+v found=%t failure=%v", meta, found, failure)
	}
	transport.modelMeta.mu.Lock()
	_, cached := transport.modelMeta.accounts[account.ID]
	seq := entry.metaPublishedSeq
	transport.modelMeta.mu.Unlock()
	if cached || seq != 0 {
		t.Fatalf("write gate allowed stale-context publish: cached=%t seq=%d", cached, seq)
	}
}

func TestWarmPersonalModelMetaWaiterWarmTimeoutDoesNotWriteCooldown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		account := testPersonalAccountWithID(t, "warm-waiter-timeout-account", 1)
		entered := make(chan struct{})
		release := make(chan struct{})
		transport, err := NewHTTPTransport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if strings.Contains(r.URL.Path, "loadCodeAssist") {
				return response(http.StatusOK, `{"cloudaicompanionProject":"warm-waiter-project"}`), nil
			}
			close(entered)
			<-release
			return response(http.StatusOK, `{"models":{"gemini-warm":{"supportsThinking":true,"thinkingLevel":1,"model":"MODEL_LATE_SUCCESS"}},"agentModelSorts":[{"groups":[{"modelIds":["gemini-warm"]}]}]}`), nil
		}))
		if err != nil {
			t.Fatal(err)
		}
		clock := time.Now
		transport.clock = clock
		presentation, presKey, _ := transport.clientPresentation.snapshotWithContext()
		project, entry, err := transport.projects.getError(context.Background(), account, clock, func() ([]byte, error) {
			return transport.loadPersonalProject(context.Background(), []byte("SENTINEL_ACCESS"), presentation)
		})
		if err != nil {
			t.Fatal(err)
		}
		defer clear(project)
		modelID, _ := models.ParseUpstreamExecutionModelID("gemini-warm")

		// Pre-create an open flight so we can observe waiter warmCtx expiry while flight stays open.
		flightKey := personalModelMetaFlightKey{accountID: account.ID, projectEntry: entry, presentationKey: presKey}
		openFlight := &personalModelMetaFlight{done: make(chan struct{})}
		transport.modelMeta.mu.Lock()
		transport.modelMeta.flights = map[personalModelMetaFlightKey]*personalModelMetaFlight{flightKey: openFlight}
		transport.modelMeta.mu.Unlock()

		start := time.Now()
		_, found, failure := transport.warmPersonalModelMeta(
			context.Background(), account, []byte("SENTINEL_ACCESS"), project, entry, presentation, presKey, modelID, clock,
		)
		elapsed := time.Since(start)
		if _, failed := failure.Fact(); failed || found || elapsed != personalModelMetaWarmTimeout {
			t.Fatalf("waiter timeout = found:%t failure:%v elapsed:%v", found, failure, elapsed)
		}
		transport.modelMeta.mu.Lock()
		cooldownWritten := !entry.metaCooldownUntil.IsZero()
		delete(transport.modelMeta.flights, flightKey)
		close(openFlight.done)
		transport.modelMeta.mu.Unlock()
		if cooldownWritten {
			t.Fatal("waiter warmCtx timeout unexpectedly wrote cooldown")
		}
		// Now a normal warm runs and publishes cleanly.
		var (
			meta    personalModelMeta
			hit     bool
			warmErr app.ExecutionFailure
			wg      sync.WaitGroup
		)
		wg.Go(func() {
			meta, hit, warmErr = transport.warmPersonalModelMeta(
				context.Background(), account, []byte("SENTINEL_ACCESS"), project, entry, presentation, presKey, modelID, clock,
			)
		})
		<-entered
		close(release)
		wg.Wait()
		if _, failed := warmErr.Fact(); failed || !hit || meta.modelEnum != "MODEL_LATE_SUCCESS" {
			t.Fatalf("follow-up warm = meta:%+v hit:%t failure:%v", meta, hit, warmErr)
		}
	})
}

func TestDiscoverPublishesPersonalModelMetaForImmediateWarmHitAnd403Invalidates(t *testing.T) {
	account := testPersonalAccountWithID(t, "discover-warms-meta-account", 1)
	var loadCalls, modelCalls atomic.Int32
	transport, err := NewHTTPTransport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Path, "loadCodeAssist") {
			loadCalls.Add(1)
			return response(http.StatusOK, `{"cloudaicompanionProject":"discover-project"}`), nil
		}
		modelCalls.Add(1)
		return response(http.StatusOK, `{"models":{"gemini-discover":{"displayName":"Gemini Discover","apiProvider":"API_PROVIDER_GOOGLE_GEMINI","supportsThinking":true,"thinkingLevel":3,"model":"MODEL_DISCOVER_HIT"}},"agentModelSorts":[{"groups":[{"modelIds":["gemini-discover"]}]}]}`), nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	clock := func() time.Time { return executionTestNow }
	transport.clock = clock

	if _, err := transport.fetchPersonalModels(context.Background(), account, []byte("SENTINEL_ACCESS")); err != nil {
		t.Fatalf("fetchPersonalModels failed: %v", err)
	}
	presentation, presKey, _ := transport.clientPresentation.snapshotWithContext()
	project, entry, err := transport.projects.getError(context.Background(), account, clock, func() ([]byte, error) {
		return nil, errors.New("should have hit project cache")
	})
	if err != nil {
		t.Fatalf("project cache missed after Discover: %v", err)
	}
	defer clear(project)
	modelID, _ := models.ParseUpstreamExecutionModelID("gemini-discover")
	meta, found, failure := transport.warmPersonalModelMeta(
		context.Background(), account, []byte("SENTINEL_ACCESS"), project, entry, presentation, presKey, modelID, clock,
	)
	if _, failed := failure.Fact(); failed || !found || meta.modelEnum != "MODEL_DISCOVER_HIT" ||
		meta.thinkingLevel != 3 || !meta.hasThinkingLevel || !meta.supportsThinking || meta.family != "gemini" {
		t.Fatalf("warm after Discover = meta:%+v found:%t failure:%v", meta, found, failure)
	}
	if loadCalls.Load() != 1 || modelCalls.Load() != 1 {
		t.Fatalf("calls = load:%d models:%d, want 1/1 (warm must hit cache populated by Discover)", loadCalls.Load(), modelCalls.Load())
	}

	// Verify warmPersonalModelMeta 403/404 invalidates transport.projects.
	for _, status := range []int{http.StatusForbidden, http.StatusNotFound} {
		invAcct := testPersonalAccountWithID(t, fmt.Sprintf("warm-inv-%d", status), 1)
		invTransport, err := NewHTTPTransport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if strings.Contains(r.URL.Path, "loadCodeAssist") {
				return response(http.StatusOK, `{"cloudaicompanionProject":"warm-inv-project"}`), nil
			}
			return response(status, `{"error":{"status":"DENIED"}}`), nil
		}))
		if err != nil {
			t.Fatal(err)
		}
		invTransport.clock = clock
		pres, pk, _ := invTransport.clientPresentation.snapshotWithContext()
		proj, projEntry, loadErr := invTransport.projects.getError(context.Background(), invAcct, clock, func() ([]byte, error) {
			return invTransport.loadPersonalProject(context.Background(), []byte("SENTINEL_ACCESS"), pres)
		})
		if loadErr != nil {
			t.Fatal(loadErr)
		}
		defer clear(proj)
		_, hit, fail := invTransport.warmPersonalModelMeta(
			context.Background(), invAcct, []byte("SENTINEL_ACCESS"), proj, projEntry, pres, pk, modelID, clock,
		)
		if _, failed := fail.Fact(); failed || hit {
			t.Fatalf("warm %d = hit:%t failure:%v", status, hit, fail)
		}
		if invTransport.projects.isCurrent(invAcct.ID, projEntry) {
			t.Fatalf("warm %d did not invalidate transport.projects", status)
		}
	}
}

type expireWarmOnEOFBody struct {
	data  []byte
	read  bool
	delay time.Duration
}

func (b *expireWarmOnEOFBody) Read(p []byte) (int, error) {
	if !b.read {
		b.read = true
		n := copy(p, b.data)
		b.data = b.data[n:]
		if len(b.data) > 0 {
			b.read = false
		}
		return n, nil
	}
	// Advance synthetic time past warmCtx deadline right before returning io.EOF.
	time.Sleep(b.delay)
	return 0, io.EOF
}

func (b *expireWarmOnEOFBody) Close() error { return nil }

func TestWarmPersonalModelMetaSimultaneousWarmTimeoutAndCompatRejected(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		account := testPersonalAccountWithID(t, "warm-simultaneous-compat", 1)
		clock := func() time.Time { return time.Now() }
		transport, err := NewHTTPTransport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if strings.Contains(r.URL.Path, "loadCodeAssist") {
				return response(http.StatusOK, `{"cloudaicompanionProject":"simultaneous-project"}`), nil
			}
			t.Fatalf("unexpected upstream request %s", r.URL.Path)
			return nil, errors.New("unexpected")
		}))
		if err != nil {
			t.Fatal(err)
		}
		transport.clock = clock
		pres, presKey, _ := transport.clientPresentation.snapshotWithContext()
		project, entry, err := transport.projects.getError(context.Background(), account, clock, func() ([]byte, error) {
			return transport.loadPersonalProject(context.Background(), []byte("SENTINEL_ACCESS"), pres)
		})
		if err != nil {
			t.Fatal(err)
		}
		defer clear(project)

		flightKey := personalModelMetaFlightKey{
			accountID:       account.ID,
			projectEntry:    entry,
			presentationKey: presKey,
		}
		// Gate the waiter inside clock() (which runs after warmCtx is created
		// and before claimOrLookup) using a durably-blocking channel so synctest
		// advances virtual time past warmCtx while a closed compatRejected flight
		// is already installed. Both <-waitFlight.done and <-warmCtx.Done() are
		// then ready at the exact same select step across 64 iterations.
		modelID, _ := models.ParseUpstreamExecutionModelID("gemini-simultaneous")
		for range 64 {
			flight := &personalModelMetaFlight{done: make(chan struct{}), compatRejected: true}
			close(flight.done)
			transport.modelMeta.mu.Lock()
			transport.modelMeta.flights = map[personalModelMetaFlightKey]*personalModelMetaFlight{
				flightKey: flight,
			}
			transport.modelMeta.mu.Unlock()

			clockEntered := make(chan struct{})
			releaseClock := make(chan struct{})
			gatedClock := func() time.Time {
				close(clockEntered)
				<-releaseClock
				return time.Now()
			}

			doneCh := make(chan app.ExecutionFailure, 1)
			go func() {
				_, _, fail := transport.warmPersonalModelMeta(
					context.Background(), account, []byte("SENTINEL_ACCESS"), project, entry, pres, presKey, modelID, gatedClock,
				)
				doneCh <- fail
			}()
			<-clockEntered
			synctest.Wait()
			time.Sleep(personalModelMetaWarmTimeout)
			close(releaseClock)

			fail := <-doneCh
			if fact, present := fail.Fact(); !present || fact != app.ExecutionFailureCompatibilityUpdateRequired {
				t.Fatalf("waiter fact=%q present=%t, want compatibility_update_required", fact, present)
			}
		}
	})
}

func TestRecordCooldownSeqAlignmentAndNilResponseGuards(t *testing.T) {
	account := testPersonalAccountWithID(t, "cooldown-seq-account", 1)
	clock := func() time.Time { return executionTestNow }
	projects := &executionProjectCache{}
	presentation, ok := newClientPresentationStore()
	if !ok {
		t.Fatal("newClientPresentationStore failed")
	}
	_, presKey, _ := presentation.snapshotWithContext()
	_, entry, err := projects.getError(context.Background(), account, clock, func() ([]byte, error) {
		return []byte("proj-seq"), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	metaCache := &personalModelMetaCache{}
	modelID, _ := models.ParseUpstreamExecutionModelID("gemini-seq")
	seq1 := metaCache.nextFetchSeq()
	seq2 := metaCache.nextFetchSeq()
	if !metaCache.publish(account.ID, entry, presKey, seq2, personalModelMetaSnapshot{
		models: map[models.UpstreamExecutionModelID]personalModelMeta{modelID: {modelEnum: "MODEL_SEQ"}},
		bytes:  personalModelMetaAccountOverhead + 64,
	}, projects, presentation) {
		t.Fatal("publish seq2 failed")
	}
	if metaCache.recordCooldown(account.ID, entry, presKey, seq1, executionTestNow.Add(time.Minute), projects, presentation) {
		t.Fatal("older seq1 unexpectedly wrote cooldown")
	}
	// Cooldown at seq >= metaPublishedSeq must succeed even while warmed entry exists.
	if !metaCache.recordCooldown(account.ID, entry, presKey, seq2, executionTestNow.Add(time.Minute), projects, presentation) {
		t.Fatal("seq == metaPublishedSeq failed to record cooldown")
	}
	seq3 := metaCache.nextFetchSeq()
	if !metaCache.recordCooldown(account.ID, entry, presKey, seq3, executionTestNow.Add(2*time.Minute), projects, presentation) {
		t.Fatal("seq > metaPublishedSeq failed to record cooldown")
	}

	// Verify nil HTTP response from a misbehaving RoundTripper does not panic on
	// fetchPersonalModels, fetchPersonalQuota, or warmPersonalModelMeta.
	nilRespTransport, err := NewHTTPTransport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Path, "loadCodeAssist") {
			return response(http.StatusOK, `{"cloudaicompanionProject":"nil-resp-project"}`), nil
		}
		return nil, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	nilRespTransport.clock = clock
	if _, err := nilRespTransport.fetchPersonalModels(context.Background(), account, []byte("SENTINEL_ACCESS")); err == nil {
		t.Fatal("fetchPersonalModels accepted nil response")
	}
	if _, err := nilRespTransport.fetchPersonalQuota(context.Background(), account, []byte("SENTINEL_ACCESS")); err == nil {
		t.Fatal("fetchPersonalQuota accepted nil response")
	}
	presSnap, pk, _ := nilRespTransport.clientPresentation.snapshotWithContext()
	proj, projEntry, loadErr := nilRespTransport.projects.getError(context.Background(), account, clock, func() ([]byte, error) {
		return []byte("nil-resp-project"), nil
	})
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	defer clear(proj)
	_, found, warmFail := nilRespTransport.warmPersonalModelMeta(
		context.Background(), account, []byte("SENTINEL_ACCESS"), proj, projEntry, presSnap, pk, modelID, clock,
	)
	if found || warmFail != app.NoExecutionFailure() {
		t.Fatalf("warmPersonalModelMeta nil response = found:%t fail:%v", found, warmFail)
	}
}
