package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/config"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/gateway"
	"github.com/abenzerps/w8ro/internal/platforms"
	"github.com/abenzerps/w8ro/internal/providers"
)

type compositionPresentationSource struct{ initials int }

func (source *compositionPresentationSource) InitialRevision() (uint64, bool) {
	source.initials++
	return 7, true
}
func (*compositionPresentationSource) Update(context.Context) (uint64, bool) { return 0, false }

func TestGatewayCompositionRejectsInvalidInputsBeforeStartupAndAssembly(t *testing.T) {
	t.Parallel()
	for _, invalid := range []string{"context", "canceled", "home", "profiles", "invalid-profiles", "transport", "entropy", "clock", "server-factory", "client-presentation-factory", "startup"} {
		t.Run(invalid, func(t *testing.T) {
			profiles := gatewayHarnessProfiles(t)
			defer profiles.Dispose()
			input := productionGatewayCompositionInput(t.Context(), t.TempDir(), profiles)
			startupCalls := 0
			input.startupGate = func(context.Context) error { startupCalls++; return errUnsupportedState }
			input.clientPresentationFactory = func(context.Context, providers.AssemblyInputs) ([]providers.Assembly, error) {
				t.Fatal("assembled rejected input")
				return nil, nil
			}
			switch invalid {
			case "context":
				input.ctx = nil
			case "canceled":
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				input.ctx = ctx
			case "home":
				input.home = ""
			case "profiles":
				input.profiles = nil
			case "invalid-profiles":
				input.profiles = &providers.BoundProfiles{}
			case "transport":
				input.roundTripper = nil
			case "entropy":
				input.entropy = nil
			case "clock":
				input.clock = nil
			case "server-factory":
				input.serverFactory = nil
			case "client-presentation-factory":
				input.clientPresentationFactory = nil
			}
			runtime, err := composeGatewayServe(input)
			want, wantCalls := errGatewayComposition, 0
			if invalid == "startup" {
				want, wantCalls = errUnsupportedState, 1
			}
			if runtime != nil || !errors.Is(err, want) || startupCalls != wantCalls {
				t.Fatalf("runtime_nil=%t error=%v startup=%d", runtime == nil, err, startupCalls)
			}
			if profiles.Validate() != nil {
				t.Fatal("borrowed profiles disposed by composition")
			}
		})
	}
}

func TestGatewayCompositionFailureCleanupAndSuccessResources(t *testing.T) {
	t.Parallel()
	for _, boundary := range []string{"assembly-error", "assembly-count", "missing-disposer", "registry", "state-path", "migration", "platform-registry", "platform-service", "server", "validation", "startup-clock", "success", "production-server"} {
		t.Run(boundary, func(t *testing.T) {
			profiles := gatewayHarnessProfiles(t)
			defer profiles.Dispose()
			home := t.TempDir()
			if err := os.Chmod(home, 0700); err != nil {
				t.Fatal(err)
			}
			input := productionGatewayCompositionInput(t.Context(), home, profiles)
			input.startupGate = func(context.Context) error { return nil }
			input.roundTripper = testTransportFunc(func(*http.Request) (*http.Response, error) {
				t.Fatal("composition performed upstream request")
				return nil, errors.New("SENTINEL_OFFLINE")
			})
			input.entropy = strings.NewReader(strings.Repeat("S", 4096))
			source := &compositionPresentationSource{}
			var events []string
			input.clientPresentationFactory = func(ctx context.Context, in providers.AssemblyInputs) ([]providers.Assembly, error) {
				events = append(events, "assemble")
				if boundary == "state-path" {
					in.Home = home
				}
				assemblies, err := providers.Assemble(ctx, in)
				if err != nil {
					t.Fatal(err)
				}
				for i := range assemblies {
					index := i
					dispose := assemblies[i].Dispose
					assemblies[i].Dispose = func() { events = append(events, "dispose-"+string(rune('a'+index))); dispose() }
					assemblies[i].ClientPresentation = source
				}
				switch boundary {
				case "assembly-error":
					return assemblies, errors.New("SENTINEL_ASSEMBLY")
				case "assembly-count":
					assemblies = append(assemblies, providers.Assembly{Dispose: func() { events = append(events, "dispose-b") }})
				case "missing-disposer":
					assemblies[0].Dispose()
					events = events[:1]
					assemblies[0].Dispose = nil
				case "registry":
					assemblies[0].Registration = app.ProviderRegistration{}
				}
				return assemblies, nil
			}
			input.serverFactory = func(credentials gateway.GatewayCredentialProvider, accessor gateway.ActiveAccountAccessor, activator gateway.AccountActivator, hosts gateway.HostModelResolver, models gateway.ModelListResolver, execution gateway.ChatExecution) (*gateway.Server, error) {
				events = append(events, "server")
				if credentials == nil || accessor == nil || activator == nil || hosts == nil || models == nil || execution == nil {
					t.Fatal("missing serving dependency")
				}
				if boundary == "server" {
					return nil, errors.New("SENTINEL_SERVER")
				}
				return gateway.NewServer(credentials, accessor, activator, hosts, models, execution, net.Listen)
			}
			switch boundary {
			case "state-path":
				input.home = "relative"
			case "platform-registry":
				input.modelListRegistry = func(string, platforms.ModelResolver) (*app.PlatformRegistry, error) {
					events = append(events, "platform")
					return nil, errors.New("SENTINEL_PLATFORM")
				}
			case "platform-service":
				input.modelListRegistry = func(string, platforms.ModelResolver) (*app.PlatformRegistry, error) {
					events = append(events, "platform")
					return nil, nil
				}
			case "migration":
				root := filepath.Join(home, config.StateDirName)
				if err := os.Mkdir(root, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(root, config.StateFileName), []byte("SENTINEL_INVALID_STATE"), 0600); err != nil {
					t.Fatal(err)
				}
			case "validation":
				root := filepath.Join(home, config.StateDirName)
				if err := os.Mkdir(root, 0700); err != nil {
					t.Fatal(err)
				}
				catalogPath := filepath.Join(root, config.CatalogFileName)
				if err := os.WriteFile(catalogPath, []byte("SENTINEL_UNREADABLE_CATALOG"), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(catalogPath, 0200); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(catalogPath, 0600) })
			case "startup-clock":
				input.clock = func() time.Time { return time.Time{} }
			case "production-server":
				input.serverFactory = productionGatewayServerFactory
			}
			runtime, err := composeGatewayServe(input)
			success := boundary == "success" || boundary == "production-server"
			if success {
				if err != nil || runtime == nil {
					t.Fatal("composition failed", err)
				}
				if runtime.server == nil || runtime.repository == nil || runtime.credentials == nil || runtime.coordinator == nil || len(runtime.clientPresentations) != 1 || runtime.clientPresentationLifecycle == nil || runtime.updateNoticeLifecycle == nil || runtime.providerDispose == nil {
					t.Fatal("runtime missing resource")
				}
				for _, present := range runtime.clientPresentations {
					if present != source {
						t.Fatal("runtime presentation source mismatch")
					}
				}
				if source.initials != 1 || len(runtime.clientPresentationLifecycle.providers) != 1 || runtime.clientPresentationLifecycle.providers[0].pendingRevision != 7 || runtime.clientPresentationLifecycle.rechecks == nil || runtime.clientPresentationLifecycle.quotaFallbackActive == nil || runtime.clientPresentationLifecycle.syncModelLists == nil {
					t.Fatal("presentation wiring changed")
				}
				if !reflect.DeepEqual(events, []string{"assemble", "server"}) && boundary != "production-server" {
					t.Fatalf("premature cleanup: %v", events)
				}
				runtime.dispose()
				runtime.dispose()
			} else if runtime != nil || !errors.Is(err, errGatewayComposition) {
				t.Fatalf("runtime_nil=%t err=%v", runtime == nil, err)
			}
			want := []string{"assemble", "dispose-a"}
			switch boundary {
			case "assembly-count":
				want = append(want, "dispose-b")
			case "missing-disposer":
				want = []string{"assemble"}
			case "platform-registry", "platform-service":
				want = []string{"assemble", "platform", "dispose-a"}
			case "server", "validation", "startup-clock", "success":
				want = []string{"assemble", "server", "dispose-a"}
			}
			if !reflect.DeepEqual(events, want) {
				t.Fatalf("cleanup order/count=%v want=%v", events, want)
			}
			if profiles.Validate() != nil {
				t.Fatal("composition disposed caller-owned profiles")
			}
		})
	}
}

func TestGatewayServeShutdownDoesNotBlockOnStuckWorkersAndUsesSingleBudget(t *testing.T) {
	t.Parallel()
	profiles := gatewayHarnessProfiles(t)
	defer profiles.Dispose()
	home := gatewayHarnessHome(t)
	seedGatewayHarnessStateAndCatalog(t, home, true)
	listenerHarness := newGatewayHarnessListener()
	factory := func(
		credentials gateway.GatewayCredentialProvider,
		accessor gateway.ActiveAccountAccessor,
		activator gateway.AccountActivator,
		resolver gateway.HostModelResolver,
		lists gateway.ModelListResolver,
		execution gateway.ChatExecution,
	) (*gateway.Server, error) {
		return gateway.NewServer(credentials, accessor, activator, resolver, lists, execution, listenerHarness.listen)
	}
	runtime, err := composeGatewayServe(gatewayCompositionInput{
		ctx:                       context.Background(),
		home:                      home,
		profiles:                  profiles,
		roundTripper:              &gatewayHarnessRoundTripper{},
		entropy:                   strings.NewReader(strings.Repeat("S", 4096)),
		clock:                     func() time.Time { return time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC) },
		serverFactory:             factory,
		clientPresentationFactory: providers.Assemble,
	})
	if err != nil {
		t.Fatal(err)
	}

	const budget = 300 * time.Millisecond
	runtime.shutdownTimeout = budget

	var disposals atomic.Int32
	disposedCh := make(chan struct{})
	originalDispose := runtime.providerDispose
	runtime.providerDispose = func() {
		disposals.Add(1)
		originalDispose()
		close(disposedCh)
	}

	presentationEntered := make(chan struct{})
	presentationRelease := make(chan struct{})
	var releasePresentationOnce sync.Once
	releasePresentation := func() { releasePresentationOnce.Do(func() { close(presentationRelease) }) }
	updateEntered := make(chan struct{})
	updateRelease := make(chan struct{})
	var releaseUpdateOnce sync.Once
	releaseUpdate := func() { releaseUpdateOnce.Do(func() { close(updateRelease) }) }

	presentationLifecycle := &gatewayClientPresentationLifecycle{
		providers: []gatewayProviderPresentationState{{
			descriptor: clientPresentationTargetDescriptor(t),
			update: func(context.Context) (uint64, bool) {
				close(presentationEntered)
				<-presentationRelease
				return 0, false
			},
		}},
		now:            func() time.Time { return time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC) },
		logger:         newServiceLogger(nil),
		loadState:      func(context.Context) (app.StateSnapshot, error) { return app.StateSnapshot{}, nil },
		loadCatalog:    func(context.Context) (app.CatalogSnapshot, error) { return app.CatalogSnapshot{}, nil },
		loadQuota:      func(context.Context) (app.QuotaSnapshot, error) { return app.QuotaSnapshot{}, nil },
		refreshCatalog: func(context.Context, accounts.AccountID) error { return nil },
		refreshQuota:   func(context.Context, accounts.AccountID) error { return nil },
		wait:           func(context.Context, time.Duration, <-chan struct{}, func(context.Context)) bool { return false },
	}
	updateLifecycle, ok := newGatewayUpdateNoticeLifecycle(
		func(context.Context) time.Duration {
			close(updateEntered)
			<-updateRelease
			return time.Hour
		},
		func(context.Context, time.Duration) bool { return false },
		newServiceLogger(nil),
	)
	if !ok {
		t.Fatal("failed to create update notice lifecycle")
	}
	runtime.clientPresentationLifecycle = presentationLifecycle
	runtime.updateNoticeLifecycle = updateLifecycle

	serveCtx, cancelServe := context.WithCancel(context.Background())
	serveErrCh := make(chan error, 1)
	serveJoined := make(chan struct{})
	go func() {
		defer close(serveJoined)
		serveErrCh <- runtime.Serve(serveCtx)
	}()

	t.Cleanup(func() {
		cancelServe()
		releasePresentation()
		releaseUpdate()
		<-serveJoined
		presentationLifecycle.stop()
		updateLifecycle.stop()
		<-disposedCh
	})

	address := listenerHarness.waitAddress(t)
	client := newTestGatewayHTTPClient(t, 2*time.Second)
	waitForGatewayReady(t, client, address)

	for name, ch := range map[string]chan struct{}{
		"presentation": presentationEntered,
		"updateNotice": updateEntered,
	} {
		select {
		case <-ch:
		case <-time.After(2 * time.Second):
			t.Fatalf("%s worker did not start", name)
		}
	}

	shutdownStart := time.Now()
	cancelServe()

	// HTTP server and coordinator must shut down while both background workers are still wedged and Serve has not returned.
	select {
	case <-runtime.server.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("server.Shutdown blocked behind stuck background workers")
	}

	acctID, _ := accounts.ParseAccountID("acc-shutdown-check")
	deadline := time.Now().Add(2 * time.Second)
	for {
		_, coordErr := runtime.coordinator.RefreshAccountCatalog(context.Background(), acctID)
		if errors.Is(coordErr, app.ErrCatalogCoordinatorClosed) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("coordinator.Shutdown blocked behind stuck background workers; last err=%v", coordErr)
		}
		time.Sleep(time.Millisecond)
	}
	select {
	case err := <-serveErrCh:
		t.Fatalf("Serve returned before stuck workers timed out (err=%v)", err)
	default:
	}

	var serveErr error
	select {
	case serveErr = <-serveErrCh:
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not return within bounded shutdown timeout")
	}
	totalElapsed := time.Since(shutdownStart)
	if !errors.Is(serveErr, errGatewayComposition) {
		t.Fatalf("Serve with wedged workers = %v, want errGatewayComposition", serveErr)
	}
	// Single-budget verification: Serve + deferred dispose must not double-wait 2x budget.
	if totalElapsed >= 2*budget-50*time.Millisecond {
		t.Fatalf("Serve + dispose took %v, expected single budget (~%v) without double wait", totalElapsed, budget)
	}

	// Safe deferred dispose: providerDispose must not run while presentationLifecycle is still wedged.
	if got := disposals.Load(); got != 0 {
		t.Fatalf("providerDispose ran %d times while presentation worker was still active", got)
	}
	releasePresentation()
	releaseUpdate()
	select {
	case <-disposedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("deferred providerDispose did not run after stuck workers exited")
	}
	if got := disposals.Load(); got != 1 {
		t.Fatalf("providerDispose count = %d, want 1", got)
	}
}

func TestGatewayServeDeferredDisposeWaitsForStuckCoordinatorJob(t *testing.T) {
	t.Parallel()
	profiles := gatewayHarnessProfiles(t)
	defer profiles.Dispose()
	home := gatewayHarnessHome(t)
	seedGatewayHarnessStateAndCatalog(t, home, true)
	listenerHarness := newGatewayHarnessListener()
	factory := func(
		credentials gateway.GatewayCredentialProvider,
		accessor gateway.ActiveAccountAccessor,
		activator gateway.AccountActivator,
		resolver gateway.HostModelResolver,
		lists gateway.ModelListResolver,
		execution gateway.ChatExecution,
	) (*gateway.Server, error) {
		return gateway.NewServer(credentials, accessor, activator, resolver, lists, execution, listenerHarness.listen)
	}

	jobEntered := make(chan struct{})
	jobRelease := make(chan struct{})
	var enteredOnce, releaseOnce sync.Once
	releaseJob := func() { releaseOnce.Do(func() { close(jobRelease) }) }
	blockingTransport := testTransportFunc(func(*http.Request) (*http.Response, error) {
		enteredOnce.Do(func() { close(jobEntered) })
		<-jobRelease
		return nil, context.Canceled
	})

	runtime, err := composeGatewayServe(gatewayCompositionInput{
		ctx:                       context.Background(),
		home:                      home,
		profiles:                  profiles,
		roundTripper:              blockingTransport,
		entropy:                   strings.NewReader(strings.Repeat("C", 4096)),
		clock:                     func() time.Time { return time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC) },
		serverFactory:             factory,
		clientPresentationFactory: providers.Assemble,
	})
	if err != nil {
		t.Fatal(err)
	}
	runtime.clientPresentationLifecycle = nil
	runtime.updateNoticeLifecycle = nil
	runtime.shutdownTimeout = 120 * time.Millisecond

	var disposals atomic.Int32
	disposedCh := make(chan struct{})
	originalDispose := runtime.providerDispose
	runtime.providerDispose = func() {
		disposals.Add(1)
		originalDispose()
		close(disposedCh)
	}

	stateSnap, err := runtime.repository.Load(context.Background())
	if err != nil || len(stateSnap.Accounts) == 0 {
		t.Fatalf("seeded state unavailable: err=%v accounts=%d", err, len(stateSnap.Accounts))
	}
	accountID := stateSnap.Accounts[0].Account.ID
	disposeGatewayStateSnapshot(&stateSnap)

	serveCtx, cancelServe := context.WithCancel(context.Background())
	serveErrCh := make(chan error, 1)
	serveJoined := make(chan struct{})
	go func() {
		defer close(serveJoined)
		serveErrCh <- runtime.Serve(serveCtx)
	}()

	refreshDone := make(chan struct{})
	refreshStarted := false
	t.Cleanup(func() {
		cancelServe()
		releaseJob()
		<-serveJoined
		if refreshStarted {
			<-refreshDone
		}
		<-disposedCh
	})

	address := listenerHarness.waitAddress(t)
	client := newTestGatewayHTTPClient(t, 2*time.Second)
	waitForGatewayReady(t, client, address)

	refreshStarted = true
	go func() {
		defer close(refreshDone)
		_, _ = runtime.coordinator.RefreshAccountCatalog(context.Background(), accountID)
	}()

	select {
	case <-jobEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("coordinator refresh job did not reach provider transport")
	}

	cancelServe()
	select {
	case serveErr := <-serveErrCh:
		if !errors.Is(serveErr, errGatewayComposition) {
			t.Fatalf("Serve error with stuck coordinator job = %v, want errGatewayComposition", serveErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not return on coordinator shutdown timeout")
	}

	if got := disposals.Load(); got != 0 {
		t.Fatalf("providerDispose ran %d times while coordinator job was still active", got)
	}

	releaseJob()
	select {
	case <-disposedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("deferred providerDispose did not run after coordinator job exited")
	}
	if got := disposals.Load(); got != 1 {
		t.Fatalf("providerDispose count = %d, want 1", got)
	}
}

func TestGatewayServeShutdownLogsAllFailedStagesAndUnblocksOnBlockedLogger(t *testing.T) {
	t.Parallel()
	t.Run("logs every failed stage without masking later stages", func(t *testing.T) {
		profiles := gatewayHarnessProfiles(t)
		defer profiles.Dispose()
		home := gatewayHarnessHome(t)
		seedGatewayHarnessStateAndCatalog(t, home, true)
		listenerHarness := newGatewayHarnessListener()
		var closeObserved atomic.Bool
		factory := func(
			credentials gateway.GatewayCredentialProvider,
			accessor gateway.ActiveAccountAccessor,
			activator gateway.AccountActivator,
			resolver gateway.HostModelResolver,
			lists gateway.ModelListResolver,
			execution gateway.ChatExecution,
		) (*gateway.Server, error) {
			return gateway.NewServer(credentials, accessor, activator, resolver, lists, execution, func(network, address string) (net.Listener, error) {
				listener, err := listenerHarness.listen(network, address)
				if err != nil {
					return nil, err
				}
				return gatewayCloseErrorListener{listener, &closeObserved}, nil
			})
		}
		logBuf := &lockedLogBuffer{}
		runtime, err := composeGatewayServe(gatewayCompositionInput{
			ctx:                       context.Background(),
			home:                      home,
			profiles:                  profiles,
			roundTripper:              &gatewayHarnessRoundTripper{},
			entropy:                   strings.NewReader(strings.Repeat("L", 4096)),
			clock:                     func() time.Time { return time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC) },
			logger:                    newServiceLogger(logBuf),
			serverFactory:             factory,
			clientPresentationFactory: providers.Assemble,
		})
		if err != nil {
			t.Fatal(err)
		}
		runtime.shutdownTimeout = 100 * time.Millisecond

		disposedCh := make(chan struct{})
		originalDispose := runtime.providerDispose
		runtime.providerDispose = func() {
			originalDispose()
			close(disposedCh)
		}

		presEntered, presRelease := make(chan struct{}), make(chan struct{})
		updEntered, updRelease := make(chan struct{}), make(chan struct{})
		var releaseOnce sync.Once
		releaseWorkers := func() {
			releaseOnce.Do(func() {
				close(presRelease)
				close(updRelease)
			})
		}

		runtime.clientPresentationLifecycle = &gatewayClientPresentationLifecycle{
			providers: []gatewayProviderPresentationState{{
				descriptor: clientPresentationTargetDescriptor(t),
				update: func(context.Context) (uint64, bool) {
					close(presEntered)
					<-presRelease
					return 0, false
				},
			}},
			now:            func() time.Time { return time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC) },
			logger:         newServiceLogger(nil),
			loadState:      func(context.Context) (app.StateSnapshot, error) { return app.StateSnapshot{}, nil },
			loadCatalog:    func(context.Context) (app.CatalogSnapshot, error) { return app.CatalogSnapshot{}, nil },
			loadQuota:      func(context.Context) (app.QuotaSnapshot, error) { return app.QuotaSnapshot{}, nil },
			refreshCatalog: func(context.Context, accounts.AccountID) error { return nil },
			refreshQuota:   func(context.Context, accounts.AccountID) error { return nil },
			wait:           func(context.Context, time.Duration, <-chan struct{}, func(context.Context)) bool { return false },
		}
		updateLifecycle, ok := newGatewayUpdateNoticeLifecycle(
			func(context.Context) time.Duration {
				close(updEntered)
				<-updRelease
				return time.Hour
			},
			func(context.Context, time.Duration) bool { return false },
			newServiceLogger(nil),
		)
		if !ok {
			t.Fatal("failed to create update notice lifecycle")
		}
		runtime.updateNoticeLifecycle = updateLifecycle

		serveCtx, cancelServe := context.WithCancel(context.Background())
		serveErrCh := make(chan error, 1)
		serveJoined := make(chan struct{})
		go func() {
			defer close(serveJoined)
			serveErrCh <- runtime.Serve(serveCtx)
		}()
		t.Cleanup(func() {
			cancelServe()
			releaseWorkers()
			<-serveJoined
			runtime.clientPresentationLifecycle.stop()
			runtime.updateNoticeLifecycle.stop()
			<-disposedCh
		})

		_ = listenerHarness.waitAddress(t)
		<-presEntered
		<-updEntered
		cancelServe()

		select {
		case serveErr := <-serveErrCh:
			if !errors.Is(serveErr, errGatewayComposition) {
				t.Fatalf("Serve error = %v, want errGatewayComposition", serveErr)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Serve did not complete")
		}

		output := logBuf.String()
		for _, stage := range []string{
			"stage=server_shutdown",
			"stage=client_presentation_shutdown",
			"stage=update_notice_shutdown",
		} {
			if !strings.Contains(output, stage) {
				t.Fatalf("shutdown log missing %s: %q", stage, output)
			}
		}
	})

	t.Run("blocked logger io.Writer does not hang shutdown", func(t *testing.T) {
		profiles := gatewayHarnessProfiles(t)
		defer profiles.Dispose()
		home := gatewayHarnessHome(t)
		seedGatewayHarnessStateAndCatalog(t, home, true)
		listenerHarness := newGatewayHarnessListener()
		var closeObserved atomic.Bool
		factory := func(
			credentials gateway.GatewayCredentialProvider,
			accessor gateway.ActiveAccountAccessor,
			activator gateway.AccountActivator,
			resolver gateway.HostModelResolver,
			lists gateway.ModelListResolver,
			execution gateway.ChatExecution,
		) (*gateway.Server, error) {
			return gateway.NewServer(credentials, accessor, activator, resolver, lists, execution, func(network, address string) (net.Listener, error) {
				listener, err := listenerHarness.listen(network, address)
				if err != nil {
					return nil, err
				}
				return gatewayCloseErrorListener{listener, &closeObserved}, nil
			})
		}

		writer := &cmdBlockingLogWriter{started: make(chan struct{}), release: make(chan struct{})}
		var releaseWriterOnce sync.Once
		releaseWriter := func() { releaseWriterOnce.Do(func() { close(writer.release) }) }
		defer releaseWriter()

		runtime, err := composeGatewayServe(gatewayCompositionInput{
			ctx:                       context.Background(),
			home:                      home,
			profiles:                  profiles,
			roundTripper:              &gatewayHarnessRoundTripper{},
			entropy:                   strings.NewReader(strings.Repeat("B", 4096)),
			clock:                     func() time.Time { return time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC) },
			logger:                    newServiceLogger(writer),
			serverFactory:             factory,
			clientPresentationFactory: providers.Assemble,
		})
		if err != nil {
			t.Fatal(err)
		}
		runtime.clientPresentationLifecycle = nil
		runtime.updateNoticeLifecycle = nil
		runtime.shutdownTimeout = 200 * time.Millisecond

		serveCtx, cancelServe := context.WithCancel(context.Background())
		serveErrCh := make(chan error, 1)
		serveJoined := make(chan struct{})
		go func() {
			defer close(serveJoined)
			serveErrCh <- runtime.Serve(serveCtx)
		}()
		t.Cleanup(func() {
			cancelServe()
			releaseWriter()
			<-serveJoined
		})

		_ = listenerHarness.waitAddress(t)
		cancelServe()

		select {
		case serveErr := <-serveErrCh:
			if !errors.Is(serveErr, errGatewayComposition) {
				t.Fatalf("Serve with blocked logger = %v, want errGatewayComposition", serveErr)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Serve shutdown hung behind blocked logger io.Writer")
		}

		acctID, _ := accounts.ParseAccountID("acc-blocked-logger-check")
		if _, coordErr := runtime.coordinator.RefreshAccountCatalog(context.Background(), acctID); !errors.Is(coordErr, app.ErrCatalogCoordinatorClosed) {
			t.Fatalf("coordinator was not shut down after blocked logger: %v", coordErr)
		}
	})
}

func TestGatewayCompatibilityDiagnosticsAggregation(t *testing.T) {
	t.Parallel()
	assemblyWith := func(floor uint64, state string) providers.Assembly {
		return providers.Assembly{Diagnostics: func() (uint64, string) { return floor, state }}
	}
	nilDiag := providers.Assembly{}

	tests := []struct {
		name       string
		assemblies []providers.Assembly
		wantFloor  uint64
		wantState  string
	}{
		{name: "zero assemblies", assemblies: nil, wantFloor: 0, wantState: "unavailable"},
		{name: "single nil diagnostics", assemblies: []providers.Assembly{nilDiag}, wantFloor: 0, wantState: "unavailable"},
		{name: "single baseline", assemblies: []providers.Assembly{assemblyWith(0, "baseline")}, wantFloor: 0, wantState: "baseline"},
		{name: "single active", assemblies: []providers.Assembly{assemblyWith(7, "active")}, wantFloor: 7, wantState: "active"},
		{name: "single fallback", assemblies: []providers.Assembly{assemblyWith(5, "fallback")}, wantFloor: 5, wantState: "fallback"},
		{name: "single unavailable", assemblies: []providers.Assembly{assemblyWith(0, "unavailable")}, wantFloor: 0, wantState: "unavailable"},
		{name: "single invalid baseline with floor", assemblies: []providers.Assembly{assemblyWith(7, "baseline")}, wantFloor: 0, wantState: "unavailable"},
		{name: "single invalid active with zero floor", assemblies: []providers.Assembly{assemblyWith(0, "active")}, wantFloor: 0, wantState: "unavailable"},
		{name: "single unknown state", assemblies: []providers.Assembly{assemblyWith(7, "bogus")}, wantFloor: 0, wantState: "unavailable"},
		{name: "one presentation plus one non-presentation preserves single result", assemblies: []providers.Assembly{nilDiag, assemblyWith(9, "active")}, wantFloor: 9, wantState: "active"},
		{name: "two active picks minimum floor", assemblies: []providers.Assembly{assemblyWith(12, "active"), assemblyWith(7, "active")}, wantFloor: 7, wantState: "active"},
		{name: "active plus fallback returns fallback with minimum floor", assemblies: []providers.Assembly{assemblyWith(12, "active"), assemblyWith(7, "fallback")}, wantFloor: 7, wantState: "fallback"},
		{name: "fallback plus active reversed order is identical", assemblies: []providers.Assembly{assemblyWith(7, "fallback"), assemblyWith(12, "active")}, wantFloor: 7, wantState: "fallback"},
		{name: "active plus baseline degrades to baseline floor zero", assemblies: []providers.Assembly{assemblyWith(7, "active"), assemblyWith(0, "baseline")}, wantFloor: 0, wantState: "baseline"},
		{name: "fallback plus baseline degrades to baseline floor zero", assemblies: []providers.Assembly{assemblyWith(7, "fallback"), assemblyWith(0, "baseline")}, wantFloor: 0, wantState: "baseline"},
		{name: "active plus unavailable fails closed to unavailable", assemblies: []providers.Assembly{assemblyWith(7, "active"), assemblyWith(0, "unavailable")}, wantFloor: 0, wantState: "unavailable"},
		{name: "active plus invalid pair fails closed to unavailable", assemblies: []providers.Assembly{assemblyWith(7, "active"), assemblyWith(0, "active")}, wantFloor: 0, wantState: "unavailable"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			accessor := newGatewayCompatibilityDiagnostics(tc.assemblies)
			gotFloor, gotState := accessor.CompatibilityDiagnostics()
			if gotFloor != tc.wantFloor || gotState != tc.wantState {
				t.Fatalf("CompatibilityDiagnostics() = (%d, %q), want (%d, %q)", gotFloor, gotState, tc.wantFloor, tc.wantState)
			}
		})
	}
}

func TestGatewayCompositionModelListSyncWorksWithNilClientPresentation(t *testing.T) {
	t.Parallel()
	profiles := gatewayHarnessProfiles(t)
	defer profiles.Dispose()

	t.Run("modelListRegistry wires sync and server status when ClientPresentation is nil and waitFn is nil", func(t *testing.T) {
		home := gatewayHarnessHome(t)
		listener := newGatewayHarnessListener()
		input := gatewayCompositionInput{
			ctx:                       t.Context(),
			home:                      home,
			profiles:                  profiles,
			roundTripper:              &gatewayHarnessRoundTripper{},
			entropy:                   strings.NewReader(strings.Repeat("N", 4096)),
			clock:                     func() time.Time { return time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC) },
			serverFactory:             listener.newServer,
			clientPresentation:        false,
			clientPresentationWaitFn:  nil,
			modelListRegistry:         platforms.NewRegistryWithModelResolver,
			clientPresentationFactory: providers.Assemble,
		}
		runtime, err := composeGatewayServe(input)
		if err != nil {
			t.Fatalf("composeGatewayServe with nil ClientPresentation failed: %v", err)
		}
		defer runtime.dispose()
		if len(runtime.clientPresentations) != 0 {
			t.Fatalf("expected 0 ClientPresentation sources, got %d", len(runtime.clientPresentations))
		}
		if runtime.clientPresentationLifecycle == nil {
			t.Fatal("expected lifecycle for modelListRegistry when ClientPresentation is nil")
		}
		if runtime.clientPresentationLifecycle.wait == nil || runtime.clientPresentationLifecycle.syncModelLists == nil {
			t.Fatal("lifecycle missing default wait or syncModelLists")
		}
		status, found := runtime.clientPresentationLifecycle.modelListResult("openclaw")
		if !found || status.Result != "not_attempted" {
			t.Fatalf("modelListResult(openclaw) = (%+v, %t), want not_attempted", status, found)
		}
		if !runtime.clientPresentationLifecycle.start(t.Context()) {
			t.Fatal("lifecycle with nil ClientPresentation failed to start")
		}
		runtime.clientPresentationLifecycle.stop()
	})

	t.Run("without presentation or modelListRegistry no lifecycle goroutine is created", func(t *testing.T) {
		home := gatewayHarnessHome(t)
		listener := newGatewayHarnessListener()
		runtime, err := composeGatewayServe(gatewayCompositionInput{
			ctx:                       t.Context(),
			home:                      home,
			profiles:                  profiles,
			roundTripper:              &gatewayHarnessRoundTripper{},
			entropy:                   strings.NewReader(strings.Repeat("Q", 4096)),
			clock:                     func() time.Time { return time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC) },
			serverFactory:             listener.newServer,
			clientPresentationFactory: providers.Assemble,
		})
		if err != nil {
			t.Fatalf("composeGatewayServe without presentation/modelListRegistry failed: %v", err)
		}
		defer runtime.dispose()
		if runtime.clientPresentationLifecycle != nil {
			t.Fatal("unexpected background presentation lifecycle created")
		}
	})
}

type syntheticNoopCodec struct{}

func (syntheticNoopCodec) Decode(accounts.Account, *app.EncodedCredential) (app.ProviderCredential, error) {
	return nil, errors.New("not_implemented")
}
func (syntheticNoopCodec) Encode(accounts.Account, app.ProviderCredential) (*app.EncodedCredential, error) {
	return nil, errors.New("not_implemented")
}
func (syntheticNoopCodec) Validate(accounts.Account, app.ProviderCredential) error {
	return errors.New("not_implemented")
}

func TestGatewayCompositionSyntheticMultiProviderAssembliesPreservesValidation(t *testing.T) {
	t.Parallel()
	profiles := gatewayHarnessProfiles(t)
	defer profiles.Dispose()
	home := gatewayHarnessHome(t)
	clock := func() time.Time { return time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC) }
	listener := newGatewayHarnessListener()

	bridge := &credentialUseBridge{}
	recheck := &gatewayCompatibilityRecheck{now: clock, wake: make(chan struct{}, 1)}
	baseAssemblies, err := providers.Assemble(t.Context(), providers.AssemblyInputs{
		Home:                  home,
		Profiles:              profiles,
		RoundTripper:          &gatewayHarnessRoundTripper{},
		ManifestRoundTripper:  &gatewayHarnessRoundTripper{},
		Entropy:               strings.NewReader(strings.Repeat("M", 4096)),
		Clock:                 clock,
		CredentialUse:         bridge,
		ClientPresentation:    true,
		CompatibilityRejected: recheck.notify,
	})
	if err != nil || len(baseAssemblies) != 1 {
		t.Fatalf("base Assemble failed: len=%d err=%v", len(baseAssemblies), err)
	}

	var disposedA, disposedB atomic.Int32
	origDisposeA := baseAssemblies[0].Dispose
	baseAssemblies[0].Dispose = func() {
		disposedA.Add(1)
		origDisposeA()
	}
	baseAssemblies[0].Diagnostics = func() (uint64, string) { return 12, "active" }
	sourceA := &compositionPresentationSource{}
	baseAssemblies[0].ClientPresentation = sourceA

	secondProviderID, _ := accounts.ParseProviderID("second-provider")
	workspaceKind, _ := accounts.ParseAccountKind("workspace")
	secondAssembly := providers.Assembly{
		Registration: app.ProviderRegistration{
			ProviderID: secondProviderID,
			Descriptor: app.ProviderDescriptor{
				ProviderID:  secondProviderID,
				DisplayName: "Second Provider",
				AccountKinds: []app.ProviderKindDescriptor{{
					Kind: workspaceKind,
				}},
			},
			CredentialCodec: syntheticNoopCodec{},
		},
		Dispose:            func() { disposedB.Add(1) },
		ClientPresentation: nil,
		Diagnostics:        func() (uint64, string) { return 7, "fallback" },
	}
	assemblies := []providers.Assembly{baseAssemblies[0], secondAssembly}

	// Production validProviderAssemblies must remain strict against synthetic extra assemblies.
	if validProviderAssemblies(assemblies) {
		t.Fatal("validProviderAssemblies weakened and accepted extra synthetic assembly")
	}

	input := gatewayCompositionInput{
		ctx:                       t.Context(),
		home:                      home,
		profiles:                  profiles,
		roundTripper:              &gatewayHarnessRoundTripper{},
		manifestRoundTripper:      &gatewayHarnessRoundTripper{},
		entropy:                   strings.NewReader(strings.Repeat("M", 4096)),
		clock:                     clock,
		serverFactory:             listener.newServer,
		clientPresentation:        true,
		modelListRegistry:         platforms.NewRegistryWithModelResolver,
		clientPresentationWaitFn:  waitGatewayClientPresentationInterval,
		clientPresentationFactory: providers.Assemble,
	}
	runtime, err := composeGatewayServeWithAssemblies(input, assemblies, bridge, recheck)
	if err != nil {
		t.Fatalf("composeGatewayServeWithAssemblies(2 providers) failed: %v", err)
	}
	if len(runtime.clientPresentations) != 1 {
		runtime.dispose()
		t.Fatalf("clientPresentations count = %d, want 1", len(runtime.clientPresentations))
	}
	if runtime.clientPresentationLifecycle == nil || len(runtime.clientPresentationLifecycle.providers) != 2 {
		runtime.dispose()
		t.Fatalf("lifecycle providers = %d, want 2", len(runtime.clientPresentationLifecycle.providers))
	}
	if runtime.clientPresentationLifecycle.providers[0].descriptor.ProviderID.String() != "google-gemini" ||
		runtime.clientPresentationLifecycle.providers[1].descriptor.ProviderID.String() != "second-provider" {
		runtime.dispose()
		t.Fatalf("lifecycle providers not in stable sorted order: %+v", runtime.clientPresentationLifecycle.providers)
	}
	if runtime.clientPresentationLifecycle.providers[1].update != nil {
		runtime.dispose()
		t.Fatal("second-provider with nil ClientPresentation got non-nil update")
	}
	if status, found := runtime.clientPresentationLifecycle.modelListResult("openclaw"); !found || status.Result != "not_attempted" {
		runtime.dispose()
		t.Fatalf("modelListResult(openclaw) = (%+v, %t), want not_attempted", status, found)
	}

	if err := runtime.start(); err != nil {
		runtime.dispose()
		t.Fatalf("runtime.start failed: %v", err)
	}
	if err := runtime.markReady(); err != nil {
		runtime.shutdownServer()
		runtime.dispose()
		t.Fatalf("runtime.markReady failed: %v", err)
	}
	address := listener.waitAddress(t)
	resp, err := newTestGatewayHTTPClient(t, 3*time.Second).Get("http://" + address + "/healthz")
	if err != nil {
		runtime.shutdownServer()
		runtime.dispose()
		t.Fatalf("GET /healthz failed: %v", err)
	}
	var health struct {
		Status                     string `json:"status"`
		Serving                    bool   `json:"serving"`
		CompatibilityRevisionFloor uint64 `json:"compatibility_revision_floor"`
		CompatibilityState         string `json:"compatibility_state"`
	}
	decodeErr := json.NewDecoder(resp.Body).Decode(&health)
	resp.Body.Close()
	runtime.shutdownServer()
	runtime.dispose()
	if decodeErr != nil {
		t.Fatalf("decode /healthz failed: %v", decodeErr)
	}
	if !health.Serving || health.CompatibilityRevisionFloor != 7 || health.CompatibilityState != "fallback" {
		t.Fatalf("/healthz = %+v, want serving=true floor=7 state=fallback", health)
	}
	if disposedA.Load() != 1 || disposedB.Load() != 1 {
		t.Fatalf("assembly disposals = A:%d B:%d, want 1/1", disposedA.Load(), disposedB.Load())
	}
}

func TestAssembleGatewayProvidersWiresPerProviderCompatibilityRecheck(t *testing.T) {
	t.Parallel()
	profiles := gatewayHarnessProfiles(t)
	defer profiles.Dispose()
	home := gatewayHarnessHome(t)
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	recheck := &gatewayCompatibilityRecheck{now: clock, wake: make(chan struct{}, 1)}

	var captured providers.AssemblyInputs
	input := gatewayCompositionInput{
		ctx:                  t.Context(),
		home:                 home,
		profiles:             profiles,
		roundTripper:         &gatewayHarnessRoundTripper{},
		manifestRoundTripper: &gatewayHarnessRoundTripper{},
		entropy:              strings.NewReader(strings.Repeat("R", 4096)),
		clock:                clock,
		clientPresentation:   true,
		clientPresentationFactory: func(ctx context.Context, inputs providers.AssemblyInputs) ([]providers.Assembly, error) {
			captured = inputs
			return providers.Assemble(ctx, inputs)
		},
	}
	assemblies, err := assembleGatewayProviders(input, &credentialUseBridge{}, recheck)
	if err != nil {
		t.Fatalf("assembleGatewayProviders failed: %v", err)
	}
	defer disposeProviderAssemblies(assemblies)

	if captured.CompatibilityRejected == nil || captured.CompatibilityRejectedByID == nil {
		t.Fatal("assembleGatewayProviders did not wire both CompatibilityRejected and CompatibilityRejectedByID")
	}
	googleID, _ := accounts.ParseProviderID("google-gemini")
	otherID, _ := accounts.ParseProviderID("second-provider")

	// Triggering google-gemini via provider-scoped callback must not consume otherID's latch.
	captured.CompatibilityRejectedByID(googleID)
	select {
	case <-recheck.wake:
	default:
		t.Fatal("provider-scoped callback did not wake recheck")
	}
	all, targets := recheck.consumeTargets()
	if all || len(targets) != 1 {
		t.Fatalf("consumeTargets after google-gemini = all:%t targets:%v, want false/{google-gemini}", all, targets)
	}
	if _, ok := targets[googleID]; !ok {
		t.Fatalf("targets missing google-gemini: %v", targets)
	}

	// Second provider still has an independent hourly latch in the same hour.
	recheck.notifyProvider(otherID)
	select {
	case <-recheck.wake:
	default:
		t.Fatal("google-gemini rejection consumed other provider's hourly latch")
	}
	all, targets = recheck.consumeTargets()
	if all || len(targets) != 1 {
		t.Fatalf("consumeTargets after otherID = all:%t targets:%v, want false/{second-provider}", all, targets)
	}
	if _, ok := targets[otherID]; !ok {
		t.Fatalf("targets missing second-provider: %v", targets)
	}
}
