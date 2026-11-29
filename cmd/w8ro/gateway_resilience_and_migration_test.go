package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/catalog"
	"github.com/abenzerps/w8ro/internal/config"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/core/models"
	"github.com/abenzerps/w8ro/internal/gateway"
	"github.com/abenzerps/w8ro/internal/localfs"
	"github.com/abenzerps/w8ro/internal/providers"
	"github.com/abenzerps/w8ro/internal/quota"
)

func seedLegacyV1HarnessState(t *testing.T, home string, revision uint64) accounts.Account {
	t.Helper()
	account := seedGatewayHarnessStateAndCatalog(t, home, true)
	statePath := filepath.Join(home, config.StateDirName, config.StateFileName)
	raw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	doc["schema_version"] = 1
	doc["revision"] = revision
	delete(doc, "generic_api_keys")
	delete(doc, "management_credential")
	legacyRaw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statePath, legacyRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	return account
}

type failingAcceptListener struct {
	addr    net.Addr
	fail    chan struct{}
	closed  chan struct{}
	failErr error
	once    sync.Once
}

func newFailingAcceptListener(t *testing.T, failErr error) *failingAcceptListener {
	t.Helper()
	addr, err := net.ResolveTCPAddr("tcp", "127.0.0.1:49152")
	if err != nil {
		t.Fatal(err)
	}
	return &failingAcceptListener{
		addr:    addr,
		fail:    make(chan struct{}),
		closed:  make(chan struct{}),
		failErr: failErr,
	}
}

func (l *failingAcceptListener) Accept() (net.Conn, error) {
	select {
	case <-l.fail:
		return nil, l.failErr
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *failingAcceptListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *failingAcceptListener) Addr() net.Addr { return l.addr }

func TestGatewayServeStartupMigratesLegacyV1AndFailsClosedOnLockTimeout(t *testing.T) {
	t.Run("legacy_v1_migrates_atomically_and_enforces_management_auth", func(t *testing.T) {
		home := gatewayHarnessHome(t)
		account := seedLegacyV1HarnessState(t, home, 5)

		listener := newGatewayHarnessListener()
		input := gateCompositionInput(t, home, nil)
		input.serverFactory = listener.newServer
		input.roundTripper = &gatewayHarnessRoundTripper{}
		input.manifestRoundTripper = activationRoundTripperFunc(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("SENTINEL_OFFLINE")
		})
		runtime, err := composeGatewayServe(input)
		if err != nil {
			t.Fatalf("composeGatewayServe() on legacy v1 error = %v", err)
		}

		// Verify atomic on-disk migration completed before serving starts.
		snapshot, err := runtime.repository.Load(t.Context())
		if err != nil {
			runtime.dispose()
			t.Fatalf("repository.Load() after migration error = %v", err)
		}
		defer disposeGatewayStateSnapshot(&snapshot)
		if snapshot.SchemaVersion != 2 || snapshot.Revision != 6 {
			runtime.dispose()
			t.Fatalf("migrated state = schema %d rev %d, want schema 2 rev 6", snapshot.SchemaVersion, snapshot.Revision)
		}
		if snapshot.ManagementCredential == nil || snapshot.ManagementCredential.Validate() != nil {
			runtime.dispose()
			t.Fatal("migrated state missing valid management credential")
		}
		if len(snapshot.Accounts) != 1 || snapshot.Accounts[0].Account.ID != account.ID ||
			snapshot.Accounts[0].Account.CredentialGeneration != account.CredentialGeneration {
			runtime.dispose()
			t.Fatalf("migrated accounts count=%d, want 1 preserved account %s", len(snapshot.Accounts), account.ID)
		}
		if len(snapshot.PlatformCredentials) != 1 || snapshot.PlatformCredentials[0].Generation != account.CredentialGeneration {
			runtime.dispose()
			t.Fatalf("migrated platforms count=%d, want 1 with preserved generation", len(snapshot.PlatformCredentials))
		}
		var preservedKey []byte
		if err := snapshot.PlatformCredentials[0].GatewayKey.UseBytes(func(b []byte) error {
			preservedKey = bytes.Clone(b)
			return nil
		}); err != nil || string(preservedKey) != gatewayHarnessKey {
			runtime.dispose()
			t.Fatalf("preserved platform key mismatch: err=%v", err)
		}
		mgmtWireKey := readTestManagementWireKey(t, runtime.repository)
		runtime.clientPresentationLifecycle.modelListMu.Lock()
		runtime.clientPresentationLifecycle.modelListResults = map[string]app.PlatformModelSyncStatus{
			"openclaw": {Result: "not_attempted"},
		}
		runtime.clientPresentationLifecycle.modelListMu.Unlock()

		serveCtx, cancelServe := context.WithCancel(t.Context())
		serveErrCh := make(chan error, 1)
		go func() { serveErrCh <- runtime.Serve(serveCtx) }()
		address := listener.waitAddress(t)
		client := &http.Client{Timeout: 5 * time.Second}

		// Platform key authorizes OpenAI endpoints only.
		if status, _ := gatewayHarnessRequestWithStatus(t, client, address, http.MethodGet, "/v1/models", "", gatewayHarnessKey); status != http.StatusOK {
			t.Fatalf("platform key GET /v1/models = %d, want 200", status)
		}
		// Platform key never authorizes internal control endpoints.
		for _, tc := range []struct {
			method string
			path   string
			body   string
		}{
			{http.MethodPut, "/internal/v1/active-account", `{"account_id":"` + account.ID.String() + `"}`},
			{http.MethodGet, "/internal/v1/execution-observations", ""},
			{http.MethodGet, "/internal/v1/platform-model-sync/openclaw", ""},
		} {
			status, _ := gatewayHarnessRequestWithStatus(t, client, address, tc.method, tc.path, tc.body, gatewayHarnessKey)
			if status != http.StatusUnauthorized {
				t.Fatalf("platform key %s %s = %d, want 401", tc.method, tc.path, status)
			}
		}

		// Management key authorizes all internal control endpoints and never authorizes /v1/models.
		for _, tc := range []struct {
			method string
			path   string
			body   string
		}{
			{http.MethodPut, "/internal/v1/active-account", `{"account_id":"` + account.ID.String() + `"}`},
			{http.MethodGet, "/internal/v1/execution-observations", ""},
			{http.MethodGet, "/internal/v1/platform-model-sync/openclaw", ""},
		} {
			status, _ := gatewayHarnessRequestWithStatus(t, client, address, tc.method, tc.path, tc.body, mgmtWireKey)
			if status != http.StatusOK {
				t.Fatalf("management key %s %s = %d, want 200", tc.method, tc.path, status)
			}
		}
		if status, _ := gatewayHarnessRequestWithStatus(t, client, address, http.MethodGet, "/v1/models", "", mgmtWireKey); status != http.StatusUnauthorized {
			t.Fatalf("management key GET /v1/models = %d, want 401", status)
		}

		// W8-State-Schema-Max header is no longer advertised.
		healthReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+address+"/healthz", nil)
		if err != nil {
			t.Fatal(err)
		}
		healthResp, err := client.Do(healthReq)
		if err != nil {
			t.Fatal(err)
		}
		_ = healthResp.Body.Close()
		if got := healthResp.Header.Get("W8-State-Schema-Max"); got != "" {
			t.Fatalf("unexpected W8-State-Schema-Max header = %q", got)
		}

		cancelServe()
		if err := <-serveErrCh; err != nil {
			t.Fatalf("Serve() on cancel error = %v", err)
		}
	})

	t.Run("absent_state_creates_no_files_or_lock", func(t *testing.T) {
		home := gatewayHarnessHome(t)
		input := gateCompositionInput(t, home, nil)
		input.serverFactory = newGatewayHarnessListener().newServer
		runtime, err := composeGatewayServe(input)
		if err != nil {
			t.Fatalf("composeGatewayServe() on absent state error = %v", err)
		}
		runtime.dispose()
		stateDir := filepath.Join(home, config.StateDirName)
		for _, name := range []string{config.StateFileName, config.MutationLockFileName} {
			if _, statErr := os.Stat(filepath.Join(stateDir, name)); !os.IsNotExist(statErr) {
				t.Fatalf("absent startup created %s: err=%v", name, statErr)
			}
		}
	})

	t.Run("corrupt_state_fails_closed_without_lock_or_mutation", func(t *testing.T) {
		home := gatewayHarnessHome(t)
		stateDir := filepath.Join(home, config.StateDirName)
		if err := os.MkdirAll(stateDir, 0o700); err != nil {
			t.Fatal(err)
		}
		corrupt := []byte("SENTINEL_CORRUPT_STATE{{{")
		statePath := filepath.Join(stateDir, config.StateFileName)
		if err := os.WriteFile(statePath, corrupt, 0o600); err != nil {
			t.Fatal(err)
		}
		serverFactoryCalls := 0
		input := gateCompositionInput(t, home, nil)
		input.serverFactory = func(
			gateway.GatewayCredentialProvider,
			gateway.ActiveAccountAccessor,
			gateway.AccountActivator,
			gateway.HostModelResolver,
			gateway.ModelListResolver,
			gateway.ChatExecution,
		) (*gateway.Server, error) {
			serverFactoryCalls++
			return nil, errors.New("unexpected serverFactory call")
		}
		runtime, err := composeGatewayServe(input)
		if runtime != nil || !errors.Is(err, errUnsupportedState) {
			t.Fatalf("composeGatewayServe() on corrupt state = (%v, %v), want (nil, errUnsupportedState)", runtime, err)
		}
		if serverFactoryCalls != 0 {
			t.Fatalf("serverFactoryCalls = %d, want 0", serverFactoryCalls)
		}
		if _, statErr := os.Stat(filepath.Join(stateDir, config.MutationLockFileName)); !os.IsNotExist(statErr) {
			t.Fatalf("corrupt state startup created mutation lock: err=%v", statErr)
		}
		after, err := os.ReadFile(statePath)
		if err != nil || !bytes.Equal(after, corrupt) {
			t.Fatalf("corrupt state file was modified: err=%v", err)
		}
	})

	t.Run("lock_held_migration_timeout_fails_closed_before_listener", func(t *testing.T) {
		home := gatewayHarnessHome(t)
		seedLegacyV1HarnessState(t, home, 5)
		stateDir := filepath.Join(home, config.StateDirName)
		statePath := filepath.Join(stateDir, config.StateFileName)
		beforeRaw, err := os.ReadFile(statePath)
		if err != nil {
			t.Fatal(err)
		}

		target, err := localfs.NewEntryName(config.StateFileName)
		if err != nil {
			t.Fatal(err)
		}
		lockName, err := localfs.NewEntryName(config.MutationLockFileName)
		if err != nil {
			t.Fatal(err)
		}
		scoped, err := localfs.NewScopedEntry(stateDir, target, lockName)
		if err != nil {
			t.Fatal(err)
		}

		lockHeld := make(chan struct{})
		releaseLock := make(chan struct{})
		lockDone := make(chan error, 1)
		go func() {
			holdCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			lockDone <- scoped.WithExclusive(holdCtx, 1_048_576, func([]byte, bool, func([]byte) error) error {
				close(lockHeld)
				<-releaseLock
				return nil
			})
		}()
		<-lockHeld
		defer func() {
			close(releaseLock)
			if lockErr := <-lockDone; lockErr != nil {
				t.Errorf("lock holder error = %v", lockErr)
			}
		}()

		serverFactoryCalls := 0
		composeCtx, cancelCompose := context.WithTimeout(t.Context(), 150*time.Millisecond)
		defer cancelCompose()
		input := gateCompositionInput(t, home, nil)
		input.ctx = composeCtx
		input.serverFactory = func(
			gateway.GatewayCredentialProvider,
			gateway.ActiveAccountAccessor,
			gateway.AccountActivator,
			gateway.HostModelResolver,
			gateway.ModelListResolver,
			gateway.ChatExecution,
		) (*gateway.Server, error) {
			serverFactoryCalls++
			return nil, errors.New("unexpected serverFactory call")
		}

		runtime, err := composeGatewayServe(input)
		if runtime != nil || !errors.Is(err, errGatewayComposition) {
			t.Fatalf("composeGatewayServe() under held lock = (%v, %v), want (nil, errGatewayComposition)", runtime, err)
		}
		if serverFactoryCalls != 0 {
			t.Fatalf("serverFactoryCalls = %d, want 0 (listener must not open when migration fails)", serverFactoryCalls)
		}
		afterRaw, err := os.ReadFile(statePath)
		if err != nil || !bytes.Equal(afterRaw, beforeRaw) {
			t.Fatalf("failed migration mutated legacy v1 state: err=%v", err)
		}
	})
}

func TestGatewayServeExitsNonZeroOnServerFailureAndCleanlyOnCancel(t *testing.T) {
	t.Run("unexpected_server_failure_stops_lifecycles_and_returns_error", func(t *testing.T) {
		home := gatewayHarnessHome(t)
		seedGatewayHarnessStateAndCatalog(t, home, true)

		failingListener := newFailingAcceptListener(t, errors.New("SENTINEL_LISTENER_FAILURE"))
		presStarted := make(chan struct{})
		presStopped := make(chan struct{})
		updateStarted := make(chan struct{})
		updateStopped := make(chan struct{})

		input := gateCompositionInput(t, home, nil)
		input.roundTripper = &gatewayHarnessRoundTripper{}
		input.clientPresentationFactory = func(ctx context.Context, in providers.AssemblyInputs) ([]providers.Assembly, error) {
			assemblies, assembleErr := providers.Assemble(ctx, in)
			if assembleErr != nil {
				return nil, assembleErr
			}
			for i := range assemblies {
				assemblies[i].ClientPresentation = &compositionPresentationSource{}
			}
			return assemblies, nil
		}
		input.serverFactory = func(
			credentials gateway.GatewayCredentialProvider,
			accessor gateway.ActiveAccountAccessor,
			activator gateway.AccountActivator,
			hosts gateway.HostModelResolver,
			models gateway.ModelListResolver,
			execution gateway.ChatExecution,
		) (*gateway.Server, error) {
			return gateway.NewServer(
				credentials,
				accessor,
				activator,
				hosts,
				models,
				execution,
				singleIPv4Listener(failingListener),
			)
		}
		var presOnce, updateOnce sync.Once
		input.clientPresentationWaitFn = func(ctx context.Context, _ time.Duration, _ <-chan struct{}, _ func(context.Context)) bool {
			presOnce.Do(func() { close(presStarted) })
			<-ctx.Done()
			close(presStopped)
			return false
		}
		input.updateNoticeCheck = func(context.Context) time.Duration { return time.Hour }
		input.updateNoticeWaitFn = func(ctx context.Context, _ time.Duration) bool {
			updateOnce.Do(func() { close(updateStarted) })
			<-ctx.Done()
			close(updateStopped)
			return false
		}

		runtime, err := composeGatewayServe(input)
		if err != nil {
			t.Fatalf("composeGatewayServe() error = %v", err)
		}

		serveCtx, cancelServe := context.WithCancel(t.Context())
		defer cancelServe()
		serveErrCh := make(chan error, 1)
		go func() { serveErrCh <- runtime.Serve(serveCtx) }()

		<-presStarted
		<-updateStarted

		// Trigger permanent HTTP server failure while serveCtx remains active.
		close(failingListener.fail)

		select {
		case serveErr := <-serveErrCh:
			if !errors.Is(serveErr, errGatewayComposition) {
				t.Fatalf("Serve() after listener failure = %v, want errGatewayComposition", serveErr)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Serve() hung after HTTP server failure")
		}
		if serveCtx.Err() != nil {
			t.Fatal("serveCtx was canceled unexpectedly")
		}
		select {
		case <-presStopped:
		default:
			t.Fatal("clientPresentationLifecycle did not stop before Serve returned")
		}
		select {
		case <-updateStopped:
		default:
			t.Fatal("updateNoticeLifecycle did not stop before Serve returned")
		}
		select {
		case <-runtime.server.Done():
		default:
			t.Fatal("server.Done() not closed after Serve returned")
		}
	})

	t.Run("context_cancel_stops_lifecycles_and_returns_nil", func(t *testing.T) {
		home := gatewayHarnessHome(t)
		seedGatewayHarnessStateAndCatalog(t, home, true)

		listener := newGatewayHarnessListener()
		presStarted := make(chan struct{})
		presStopped := make(chan struct{})
		updateStarted := make(chan struct{})
		updateStopped := make(chan struct{})

		input := gateCompositionInput(t, home, nil)
		input.roundTripper = &gatewayHarnessRoundTripper{}
		input.clientPresentationFactory = func(ctx context.Context, in providers.AssemblyInputs) ([]providers.Assembly, error) {
			assemblies, assembleErr := providers.Assemble(ctx, in)
			if assembleErr != nil {
				return nil, assembleErr
			}
			for i := range assemblies {
				assemblies[i].ClientPresentation = &compositionPresentationSource{}
			}
			return assemblies, nil
		}
		input.serverFactory = listener.newServer
		var presOnce, updateOnce sync.Once
		input.clientPresentationWaitFn = func(ctx context.Context, _ time.Duration, _ <-chan struct{}, _ func(context.Context)) bool {
			presOnce.Do(func() { close(presStarted) })
			<-ctx.Done()
			close(presStopped)
			return false
		}
		input.updateNoticeCheck = func(context.Context) time.Duration { return time.Hour }
		input.updateNoticeWaitFn = func(ctx context.Context, _ time.Duration) bool {
			updateOnce.Do(func() { close(updateStarted) })
			<-ctx.Done()
			close(updateStopped)
			return false
		}

		runtime, err := composeGatewayServe(input)
		if err != nil {
			t.Fatalf("composeGatewayServe() error = %v", err)
		}

		serveCtx, cancelServe := context.WithCancel(t.Context())
		serveErrCh := make(chan error, 1)
		go func() { serveErrCh <- runtime.Serve(serveCtx) }()

		listener.waitAddress(t)
		<-presStarted
		<-updateStarted

		cancelServe()
		select {
		case serveErr := <-serveErrCh:
			if serveErr != nil {
				t.Fatalf("Serve() on context cancel = %v, want nil", serveErr)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Serve() hung after context cancellation")
		}
		select {
		case <-presStopped:
		default:
			t.Fatal("clientPresentationLifecycle did not stop before Serve returned")
		}
		select {
		case <-updateStopped:
		default:
			t.Fatal("updateNoticeLifecycle did not stop before Serve returned")
		}
	})
}

func discoveryAndQuotaRoundTripper() http.RoundTripper {
	base := &gatewayHarnessRoundTripper{}
	return benchmarkRewriteFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case strings.Contains(req.URL.Path, "fetchAvailableModels"):
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body: io.NopCloser(strings.NewReader(
					`{"models":{"gemini-2.5-pro":{"displayName":"Gemini 2.5 Pro","modelProvider":"MODEL_PROVIDER_GOOGLE"}},` +
						`"agentModelSorts":[{"groups":[{"modelIds":["gemini-2.5-pro"]}]}]}`,
				)),
			}, nil
		case strings.Contains(req.URL.Path, "retrieveUserQuotaSummary"):
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body: io.NopCloser(strings.NewReader(
					`{"groups":[{"buckets":[{"bucketId":"gemini-sentinel","remainingFraction":0.5}]}]}`,
				)),
			}, nil
		default:
			return base.RoundTrip(req)
		}
	})
}

func TestGatewayServeRebuildsCorruptCachesAndEnforcesFilesystemBoundaries(t *testing.T) {
	t.Run("corrupt_empty_oversize_catalog_and_provenance_start_and_rebuild", func(t *testing.T) {
		cases := []struct {
			name     string
			fileName string
			content  func() []byte
		}{
			{"corrupt_catalog", config.CatalogFileName, func() []byte { return []byte("SENTINEL_CORRUPT_CATALOG{{{") }},
			{"empty_catalog", config.CatalogFileName, func() []byte { return nil }},
			{"oversize_catalog", config.CatalogFileName, func() []byte { return bytes.Repeat([]byte("x"), int(catalog.MaxCatalogDocumentBytes)+1) }},
			{"corrupt_provenance", config.CatalogProvenanceFileName, func() []byte { return []byte("SENTINEL_CORRUPT_PROV{{{") }},
			{"empty_provenance", config.CatalogProvenanceFileName, func() []byte { return nil }},
			{"oversize_provenance", config.CatalogProvenanceFileName, func() []byte {
				return bytes.Repeat([]byte("x"), int(catalog.MaxCatalogProvenanceDocumentBytes)+1)
			}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				home := gatewayHarnessHome(t)
				account := seedGatewayHarnessStateAndCatalog(t, home, true)
				targetPath := filepath.Join(home, config.StateDirName, tc.fileName)
				if err := os.WriteFile(targetPath, tc.content(), 0o600); err != nil {
					t.Fatal(err)
				}

				input := gateCompositionInput(t, home, nil)
				input.serverFactory = newGatewayHarnessListener().newServer
				input.roundTripper = discoveryAndQuotaRoundTripper()
				runtime, err := composeGatewayServe(input)
				if err != nil {
					t.Fatalf("composeGatewayServe() with %s error = %v", tc.name, err)
				}
				defer runtime.dispose()

				if _, err := runtime.coordinator.RefreshAccountCatalog(t.Context(), account.ID); err != nil {
					t.Fatalf("RefreshAccountCatalog() after %s error = %v", tc.name, err)
				}
				stateRepo, err := composeStateRepository(home, composeProviderRegistry())
				if err != nil {
					t.Fatal(err)
				}
				catalogRepo, _, err := composeGatewayRepositories(home, stateRepo)
				if err != nil {
					t.Fatal(err)
				}
				rebuilt, err := catalogRepo.Load(t.Context())
				if err != nil {
					t.Fatalf("rebuilt catalog Load() error = %v", err)
				}
				if tc.fileName == config.CatalogFileName &&
					(rebuilt.Revision < app.CacheRebuildRevisionMin || rebuilt.Revision >= app.CacheRebuildRevisionMin<<1) {
					t.Fatalf("rebuilt catalog revision = %d, want in [2^51, 2^52)", rebuilt.Revision)
				}
				if rebuilt.Revision < 1 || rebuilt.Catalog == nil || len(rebuilt.Catalog.Snapshots()) != 1 {
					t.Fatalf("rebuilt catalog = rev %d snapshots %d, want >=1 snapshot", rebuilt.Revision, len(rebuilt.Catalog.Snapshots()))
				}
				if rebuilt.Provenance.Status() != app.CatalogProvenanceDocumentValid {
					t.Fatalf("rebuilt provenance status = %v, want valid", rebuilt.Provenance.Status())
				}
			})
		}
	})

	t.Run("corrupt_empty_oversize_quota_starts_and_rebuilds", func(t *testing.T) {
		cases := []struct {
			name    string
			content func() []byte
		}{
			{"corrupt_quota", func() []byte { return []byte("SENTINEL_CORRUPT_QUOTA{{{") }},
			{"empty_quota", func() []byte { return nil }},
			{"oversize_quota", func() []byte { return bytes.Repeat([]byte("x"), int(quota.MaxQuotaDocumentBytes)+1) }},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				home := gatewayHarnessHome(t)
				account := seedGatewayHarnessStateAndCatalog(t, home, true)
				quotaPath := filepath.Join(home, config.StateDirName, config.QuotaFileName)
				if err := os.WriteFile(quotaPath, tc.content(), 0o600); err != nil {
					t.Fatal(err)
				}

				input := gateCompositionInput(t, home, nil)
				input.serverFactory = newGatewayHarnessListener().newServer
				input.roundTripper = discoveryAndQuotaRoundTripper()
				runtime, err := composeGatewayServe(input)
				if err != nil {
					t.Fatalf("composeGatewayServe() with %s error = %v", tc.name, err)
				}
				defer runtime.dispose()

				if runtime.clientPresentationLifecycle.quotaFallbackActive() {
					t.Fatalf("%s latched unreadable fallback", tc.name)
				}
				if err := runtime.clientPresentationLifecycle.refreshQuota(t.Context(), account.ID); err != nil {
					t.Fatalf("refreshQuota() after %s error = %v", tc.name, err)
				}
				stateRepo, err := composeStateRepository(home, composeProviderRegistry())
				if err != nil {
					t.Fatal(err)
				}
				_, quotaRepo, err := composeGatewayRepositories(home, stateRepo)
				if err != nil {
					t.Fatal(err)
				}
				rebuilt, err := quotaRepo.Load(t.Context())
				if err != nil {
					t.Fatalf("rebuilt quota Load() error = %v", err)
				}
				if rebuilt.Revision < app.CacheRebuildRevisionMin || rebuilt.Revision >= app.CacheRebuildRevisionMin<<1 || len(rebuilt.Owners) != 1 {
					t.Fatalf("rebuilt quota = rev %d owners %d, want rebuild rev in [2^51, 2^52) owners 1", rebuilt.Revision, len(rebuilt.Owners))
				}
			})
		}
	})

	t.Run("unsafe_catalog_boundaries_fail_closed", func(t *testing.T) {
		for _, kind := range []string{"mode_0200", "mode_0644", "symlink", "directory"} {
			t.Run(kind, func(t *testing.T) {
				home := gatewayHarnessHome(t)
				seedGatewayHarnessStateAndCatalog(t, home, true)
				catalogPath := filepath.Join(home, config.StateDirName, config.CatalogFileName)
				if err := os.Remove(catalogPath); err != nil {
					t.Fatal(err)
				}
				setupUnsafeCacheTarget(t, home, catalogPath, kind)

				input := gateCompositionInput(t, home, nil)
				input.serverFactory = newGatewayHarnessListener().newServer
				runtime, err := composeGatewayServe(input)
				if runtime != nil || !errors.Is(err, errUnsupportedState) {
					if runtime != nil {
						runtime.dispose()
					}
					t.Fatalf("composeGatewayServe() on %s catalog = (%v, %v), want (nil, errUnsupportedState)", kind, runtime, err)
				}
				assertUnsafeCacheTargetIntact(t, catalogPath, kind)
			})
		}
	})

	t.Run("unsafe_quota_boundaries_fail_closed_in_admission_and_corrupt_0600_admitted", func(t *testing.T) {
		for _, kind := range []string{"mode_0200", "mode_0644", "symlink", "directory"} {
			t.Run(kind, func(t *testing.T) {
				home := gatewayHarnessHome(t)
				seedGatewayHarnessStateAndCatalog(t, home, true)
				t.Setenv("HOME", home)
				quotaPath := filepath.Join(home, config.StateDirName, config.QuotaFileName)
				setupUnsafeCacheTarget(t, home, quotaPath, kind)

				prep := runtimePreparation{
					seams: runtimePreparationSeams{
						resolveProfiles: func() (*providers.BoundProfiles, bool) { return gatewayHarnessProfiles(t), true },
					},
				}
				code, ok := prep.admit(t.Context())
				if ok || code != codeRuntimeUnavailable {
					t.Fatalf("admit() on %s quota = (%q, %v), want (%q, false)", kind, code, ok, codeRuntimeUnavailable)
				}
				assertUnsafeCacheTargetIntact(t, quotaPath, kind)
			})
		}

		t.Run("corrupt_0600_admitted", func(t *testing.T) {
			home := gatewayHarnessHome(t)
			seedGatewayHarnessStateAndCatalog(t, home, true)
			t.Setenv("HOME", home)
			quotaPath := filepath.Join(home, config.StateDirName, config.QuotaFileName)
			if err := os.WriteFile(quotaPath, []byte("SENTINEL_CORRUPT_QUOTA{{{"), 0o600); err != nil {
				t.Fatal(err)
			}
			prep := runtimePreparation{
				seams: runtimePreparationSeams{
					resolveProfiles: func() (*providers.BoundProfiles, bool) { return gatewayHarnessProfiles(t), true },
				},
			}
			if code, ok := prep.admit(t.Context()); !ok || code != "" {
				t.Fatalf("admit() on 0600 corrupt quota = (%q, %v), want (\"\", true)", code, ok)
			}
		})
	})
}

func setupUnsafeCacheTarget(t *testing.T, home, targetPath, kind string) {
	t.Helper()
	switch kind {
	case "mode_0200":
		if err := os.WriteFile(targetPath, []byte("SENTINEL_UNREADABLE"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(targetPath, 0o200); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(targetPath, 0o600) })
	case "mode_0644":
		if err := os.WriteFile(targetPath, []byte("SENTINEL_UNSAFE_MODE"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(targetPath, 0o644); err != nil {
			t.Fatal(err)
		}
	case "symlink":
		other := filepath.Join(home, "sentinel-symlink-target.json")
		if err := os.WriteFile(other, []byte(`{"schema_version":1}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(other, targetPath); err != nil {
			t.Fatal(err)
		}
	case "directory":
		if err := os.Mkdir(targetPath, 0o700); err != nil {
			t.Fatal(err)
		}
	default:
		t.Fatalf("unknown unsafe boundary kind %q", kind)
	}
}

func assertUnsafeCacheTargetIntact(t *testing.T, targetPath, kind string) {
	t.Helper()
	info, err := os.Lstat(targetPath)
	if err != nil {
		t.Fatalf("Lstat(%s) after fail-closed error = %v", kind, err)
	}
	switch kind {
	case "mode_0200":
		if info.Mode().Perm() != 0o200 {
			t.Fatalf("mode changed = %o, want 0200", info.Mode().Perm())
		}
	case "mode_0644":
		if info.Mode().Perm() != 0o644 {
			t.Fatalf("mode changed = %o, want 0644", info.Mode().Perm())
		}
	case "symlink":
		if info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("symlink replaced with mode %v", info.Mode())
		}
	case "directory":
		if !info.IsDir() {
			t.Fatalf("directory replaced with mode %v", info.Mode())
		}
	}
}

func TestGatewayCoordinatorCorruptCacheRebuildPreventsABAOverwrite(t *testing.T) {
	t.Run("quota_failure_stale_commit_rejected_after_corrupt_rebuild", func(t *testing.T) {
		home := gatewayHarnessHome(t)
		account := seedGatewayHarnessStateAndCatalog(t, home, true)

		// Seed valid quota.json at revision 1 (remaining 0.5).
		seedInput := gateCompositionInput(t, home, nil)
		seedInput.serverFactory = newGatewayHarnessListener().newServer
		seedInput.roundTripper = discoveryAndQuotaRoundTripper()
		seedRuntime, err := composeGatewayServe(seedInput)
		if err != nil {
			t.Fatalf("seed composeGatewayServe() error = %v", err)
		}
		if _, err := seedRuntime.coordinator.RefreshAccountQuota(t.Context(), account.ID); err != nil {
			seedRuntime.dispose()
			t.Fatalf("seed RefreshAccountQuota() error = %v", err)
		}
		seedRuntime.dispose()

		stateRepo, err := composeStateRepository(home, composeProviderRegistry())
		if err != nil {
			t.Fatal(err)
		}
		_, quotaRepo, err := composeGatewayRepositories(home, stateRepo)
		if err != nil {
			t.Fatal(err)
		}
		initialQuota, err := quotaRepo.Load(t.Context())
		if err != nil || initialQuota.Revision < app.CacheRebuildRevisionMin || initialQuota.Revision >= app.CacheRebuildRevisionMin<<1 {
			t.Fatalf("seeded quota = (rev=%d, err=%v), want rev in [2^51, 2^52)", initialQuota.Revision, err)
		}

		// Start Job 1: reads initialQuota.Revision, then pauses inside retrieveUserQuotaSummary before failing upstream.
		inFlight := make(chan struct{})
		releaseFailure := make(chan struct{})
		var once sync.Once
		baseTransport := &gatewayHarnessRoundTripper{}
		job1Input := gateCompositionInput(t, home, nil)
		job1Input.serverFactory = newGatewayHarnessListener().newServer
		job1Input.roundTripper = benchmarkRewriteFunc(func(req *http.Request) (*http.Response, error) {
			if strings.Contains(req.URL.Path, "retrieveUserQuotaSummary") {
				once.Do(func() { close(inFlight) })
				<-releaseFailure
				return &http.Response{
					StatusCode: http.StatusInternalServerError,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":"upstream"}`)),
				}, nil
			}
			return baseTransport.RoundTrip(req)
		})
		job1Runtime, err := composeGatewayServe(job1Input)
		if err != nil {
			t.Fatalf("job1 composeGatewayServe() error = %v", err)
		}
		defer job1Runtime.dispose()

		job1Done := make(chan error, 1)
		go func() {
			_, refreshErr := job1Runtime.coordinator.RefreshAccountQuota(t.Context(), account.ID)
			job1Done <- refreshErr
		}()
		<-inFlight

		// Corrupt quota.json while Job 1 is in flight.
		quotaPath := filepath.Join(home, config.StateDirName, config.QuotaFileName)
		if err := os.WriteFile(quotaPath, []byte("SENTINEL_CORRUPT_QUOTA_ABA{{{"), 0o600); err != nil {
			close(releaseFailure)
			t.Fatal(err)
		}

		// Process 2 loads corrupt quota (rev 0) and rebuilds with fresh 0.9 observation.
		job2Base := &gatewayHarnessRoundTripper{}
		job2Input := gateCompositionInput(t, home, nil)
		job2Input.serverFactory = newGatewayHarnessListener().newServer
		job2Input.roundTripper = benchmarkRewriteFunc(func(req *http.Request) (*http.Response, error) {
			if strings.Contains(req.URL.Path, "retrieveUserQuotaSummary") {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"groups":[{"buckets":[{"bucketId":"gemini-sentinel","remainingFraction":0.9}]}]}`)),
				}, nil
			}
			return job2Base.RoundTrip(req)
		})
		job2Runtime, err := composeGatewayServe(job2Input)
		if err != nil {
			close(releaseFailure)
			t.Fatalf("job2 composeGatewayServe() error = %v", err)
		}
		if _, err := job2Runtime.coordinator.RefreshAccountQuota(t.Context(), account.ID); err != nil {
			job2Runtime.dispose()
			close(releaseFailure)
			t.Fatalf("job2 RefreshAccountQuota() error = %v", err)
		}
		job2Runtime.dispose()

		rebuilt, err := quotaRepo.Load(t.Context())
		if err != nil || rebuilt.Revision == initialQuota.Revision || rebuilt.Revision < app.CacheRebuildRevisionMin || rebuilt.Revision >= app.CacheRebuildRevisionMin<<1 {
			close(releaseFailure)
			t.Fatalf("rebuilt quota = (rev=%d, err=%v), want disjoint rev != %d in [2^51, 2^52)", rebuilt.Revision, err, initialQuota.Revision)
		}

		// Release Job 1 failure so it attempts attemptQuotaFailureStaleCommit with initialQuota.Revision.
		close(releaseFailure)
		if job1Err := <-job1Done; job1Err == nil {
			t.Fatal("job1 RefreshAccountQuota() unexpectedly succeeded on HTTP 500")
		}

		after, err := quotaRepo.Load(t.Context())
		if err != nil || after.Revision != rebuilt.Revision || len(after.Owners) != 1 {
			t.Fatalf("quota after Job 1 stale attempt = (rev=%d owners=%d err=%v), want rev=%d", after.Revision, len(after.Owners), err, rebuilt.Revision)
		}
		if after.Owners[0].Freshness != models.FreshnessFresh ||
			len(after.Owners[0].Buckets) != 1 ||
			after.Owners[0].Buckets[0].RemainingMicros == nil ||
			*after.Owners[0].Buckets[0].RemainingMicros != 900_000 {
			t.Fatalf("Job 1 stale commit overwrote rebuilt fresh quota: freshness=%v", after.Owners[0].Freshness)
		}
	})

	t.Run("catalog_stale_discovery_rejected_after_corrupt_rebuild", func(t *testing.T) {
		home := gatewayHarnessHome(t)
		account := seedGatewayHarnessStateAndCatalog(t, home, true)

		stateRepo, err := composeStateRepository(home, composeProviderRegistry())
		if err != nil {
			t.Fatal(err)
		}
		catalogRepo, _, err := composeGatewayRepositories(home, stateRepo)
		if err != nil {
			t.Fatal(err)
		}
		initialCatalog, err := catalogRepo.Load(t.Context())
		if err != nil || initialCatalog.Revision < app.CacheRebuildRevisionMin || initialCatalog.Revision >= app.CacheRebuildRevisionMin<<1 {
			t.Fatalf("seeded catalog = (rev=%d, err=%v), want rev in [2^51, 2^52)", initialCatalog.Revision, err)
		}

		// Start Job 1: reads initialCatalog.Revision, then pauses inside fetchAvailableModels before returning older model list.
		inFlight := make(chan struct{})
		releaseOldDiscovery := make(chan struct{})
		var once sync.Once
		baseTransport := &gatewayHarnessRoundTripper{}
		job1Input := gateCompositionInput(t, home, nil)
		job1Input.serverFactory = newGatewayHarnessListener().newServer
		job1Input.roundTripper = benchmarkRewriteFunc(func(req *http.Request) (*http.Response, error) {
			if strings.Contains(req.URL.Path, "fetchAvailableModels") {
				once.Do(func() { close(inFlight) })
				<-releaseOldDiscovery
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body: io.NopCloser(strings.NewReader(
						`{"models":{"gemini-2.5-old":{"displayName":"Gemini Old","modelProvider":"MODEL_PROVIDER_GOOGLE"}},` +
							`"agentModelSorts":[{"groups":[{"modelIds":["gemini-2.5-old"]}]}]}`,
					)),
				}, nil
			}
			return baseTransport.RoundTrip(req)
		})
		job1Runtime, err := composeGatewayServe(job1Input)
		if err != nil {
			t.Fatalf("job1 composeGatewayServe() error = %v", err)
		}
		defer job1Runtime.dispose()

		job1Done := make(chan error, 1)
		go func() {
			_, refreshErr := job1Runtime.coordinator.RefreshAccountCatalog(t.Context(), account.ID)
			job1Done <- refreshErr
		}()
		<-inFlight

		// Corrupt catalog.json while Job 1 is in flight.
		catalogPath := filepath.Join(home, config.StateDirName, config.CatalogFileName)
		if err := os.WriteFile(catalogPath, []byte("SENTINEL_CORRUPT_CATALOG_ABA{{{"), 0o600); err != nil {
			close(releaseOldDiscovery)
			t.Fatal(err)
		}

		// Process 2 loads corrupt catalog (rev 0) and rebuilds with fresh model list.
		job2Base := &gatewayHarnessRoundTripper{}
		job2Input := gateCompositionInput(t, home, nil)
		job2Input.serverFactory = newGatewayHarnessListener().newServer
		job2Input.roundTripper = benchmarkRewriteFunc(func(req *http.Request) (*http.Response, error) {
			if strings.Contains(req.URL.Path, "fetchAvailableModels") {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body: io.NopCloser(strings.NewReader(
						`{"models":{"gemini-2.5-fresh":{"displayName":"Gemini Fresh","modelProvider":"MODEL_PROVIDER_GOOGLE"}},` +
							`"agentModelSorts":[{"groups":[{"modelIds":["gemini-2.5-fresh"]}]}]}`,
					)),
				}, nil
			}
			return job2Base.RoundTrip(req)
		})
		job2Runtime, err := composeGatewayServe(job2Input)
		if err != nil {
			close(releaseOldDiscovery)
			t.Fatalf("job2 composeGatewayServe() error = %v", err)
		}
		if _, err := job2Runtime.coordinator.RefreshAccountCatalog(t.Context(), account.ID); err != nil {
			job2Runtime.dispose()
			close(releaseOldDiscovery)
			t.Fatalf("job2 RefreshAccountCatalog() error = %v", err)
		}
		job2Runtime.dispose()

		rebuilt, err := catalogRepo.Load(t.Context())
		if err != nil || rebuilt.Revision == initialCatalog.Revision || rebuilt.Revision < app.CacheRebuildRevisionMin || rebuilt.Revision >= app.CacheRebuildRevisionMin<<1 {
			close(releaseOldDiscovery)
			t.Fatalf("rebuilt catalog = (rev=%d, err=%v), want disjoint rev != %d in [2^51, 2^52)", rebuilt.Revision, err, initialCatalog.Revision)
		}

		// Release Job 1 older discovery: must be rejected and never overwrite gemini-2.5-fresh.
		close(releaseOldDiscovery)
		if job1Err := <-job1Done; !errors.Is(job1Err, app.ErrCatalogStaleRevision) {
			t.Fatalf("job1 RefreshAccountCatalog() = %v, want ErrCatalogStaleRevision", job1Err)
		}

		after, err := catalogRepo.Load(t.Context())
		if err != nil || after.Revision != rebuilt.Revision || len(after.Catalog.Snapshots()) != 1 {
			t.Fatalf("catalog after Job 1 stale attempt = (rev=%d snapshots=%d err=%v), want rev=%d", after.Revision, len(after.Catalog.Snapshots()), err, rebuilt.Revision)
		}
		variants := after.Catalog.Snapshots()[0].Variants().Values()
		if len(variants) != 1 || variants[0].ProviderModelID().String() != "gemini-2.5-fresh" {
			t.Fatalf("Job 1 overwrote rebuilt catalog models: count=%d", len(variants))
		}
	})
}
