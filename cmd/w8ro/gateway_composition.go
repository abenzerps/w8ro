package main

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/catalog"
	"github.com/abenzerps/w8ro/internal/config"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	corerouter "github.com/abenzerps/w8ro/internal/core/router"
	"github.com/abenzerps/w8ro/internal/gateway"
	"github.com/abenzerps/w8ro/internal/localfs"
	"github.com/abenzerps/w8ro/internal/platforms"
	"github.com/abenzerps/w8ro/internal/providers"
	"github.com/abenzerps/w8ro/internal/quota"
	"github.com/abenzerps/w8ro/internal/state"
)

const (
	gatewayShutdownTimeout       = 6 * time.Second
	gatewayShutdownLogGrace      = 50 * time.Millisecond
	gatewayStateMigrationTimeout = 5 * time.Second
)

var (
	errGatewayComposition = errors.New("gateway_composition_unavailable")
	errUnsupportedState   = errors.New("unsupported_state")
)

type productionGatewayComposer struct{}

func (productionGatewayComposer) Compose(ctx context.Context) (gatewayCommandService, error) {
	if ctx == nil || ctx.Err() != nil {
		return nil, errGatewayComposition
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, errGatewayComposition
	}
	profiles, present := resolveBoundProfiles()
	if !present || profiles == nil || profiles.Validate() != nil {
		profiles.Dispose()
		return nil, unboundCompositionError{sentinel: errGatewayComposition}
	}
	defer profiles.Dispose()
	return composeGatewayServe(productionGatewayCompositionInput(
		ctx,
		home,
		profiles,
	))
}

// classifyGatewayStartup runs the read-only Personal-only validation over the
// durable documents. A validator that cannot be composed fails closed as a
// composition failure, and an unsupported durable document is returned as the
// single typed public classification.
func classifyGatewayStartup(input gatewayCompositionInput) error {
	classify := input.startupGate
	if classify == nil {
		var err error
		classify, err = productionStartupValidation(input.home)
		if err != nil || classify == nil {
			return errGatewayComposition
		}
	}
	return classify(input.ctx)
}

func productionStartupValidation(home string) (startupClassification, error) {
	registry := composeProviderRegistry()
	if registry == nil {
		return nil, errGatewayComposition
	}
	stateRepository, err := composeStateRepository(home, registry)
	if err != nil {
		return nil, errGatewayComposition
	}
	catalogRepository, _, err := composeGatewayRepositories(home, stateRepository)
	if err != nil {
		return nil, errGatewayComposition
	}
	return func(ctx context.Context) error {
		return validatePersonalOnlyDurableState(
			ctx,
			stateRepository,
			catalogRepository,
			registry,
		)
	}, nil
}

func validatePersonalOnlyDurableState(
	ctx context.Context,
	stateRepository app.StateRepository,
	catalogRepository app.CatalogRepository,
	registry *app.ProviderRegistry,
) error {
	if ctx == nil || ctx.Err() != nil || stateRepository == nil ||
		catalogRepository == nil || registry == nil {
		return errGatewayComposition
	}
	stateSnapshot, err := stateRepository.Load(ctx)
	if err != nil {
		disposeGatewayStateSnapshot(&stateSnapshot)
		if ctx.Err() != nil {
			return errGatewayComposition
		}
		return errUnsupportedState
	}
	defer disposeGatewayStateSnapshot(&stateSnapshot)
	if stateSnapshot.Validate() != nil {
		return errUnsupportedState
	}
	for _, record := range stateSnapshot.Accounts {
		if !providerKindSupported(registry, record.Account.ProviderID, record.Account.Kind) {
			return errUnsupportedState
		}
	}

	catalogSnapshot, err := catalogRepository.Load(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return errGatewayComposition
		}
		return errUnsupportedState
	}
	if catalogSnapshot.Validate() != nil || catalogSnapshot.Catalog == nil {
		return errUnsupportedState
	}
	for _, snapshot := range catalogSnapshot.Catalog.Snapshots() {
		owner := snapshot.Owner()
		if !providerKindSupported(registry, owner.ProviderID(), owner.AccountKind()) {
			return errUnsupportedState
		}
	}
	return nil
}

func providerKindSupported(
	registry *app.ProviderRegistry,
	providerID accounts.ProviderID,
	kind accounts.AccountKind,
) bool {
	if registry == nil || providerID.Validate() != nil || kind.Validate() != nil {
		return false
	}
	for _, descriptor := range registry.Descriptors() {
		if descriptor.ProviderID != providerID {
			continue
		}
		for _, kindDescriptor := range descriptor.AccountKinds {
			if kindDescriptor.Kind == kind {
				return true
			}
		}
		return false
	}
	return false
}

func newServiceLogger(out io.Writer) *slog.Logger {
	if out == nil {
		return slog.New(slog.DiscardHandler)
	}
	return slog.New(slog.NewTextHandler(out, &slog.HandlerOptions{Level: slog.LevelWarn}))
}

func productionGatewayServerFactory(
	credentials gateway.GatewayCredentialProvider,
	accessor gateway.ActiveAccountAccessor,
	activator gateway.AccountActivator,
	hosts gateway.HostModelResolver,
	models gateway.ModelListResolver,
	execution gateway.ChatExecution,
) (*gateway.Server, error) {
	return gateway.NewServer(credentials, accessor, activator, hosts, models, execution, net.Listen)
}

func productionGatewayCompositionInput(
	ctx context.Context,
	home string,
	profiles *providers.BoundProfiles,
) gatewayCompositionInput {
	return gatewayCompositionInput{
		ctx:                       ctx,
		home:                      home,
		profiles:                  profiles,
		roundTripper:              http.DefaultTransport,
		manifestRoundTripper:      http.DefaultTransport,
		entropy:                   rand.Reader,
		clock:                     time.Now,
		logger:                    newServiceLogger(os.Stderr),
		serverFactory:             productionGatewayServerFactory,
		clientPresentation:        true,
		modelListRegistry:         platforms.NewRegistryWithModelResolver,
		clientPresentationWaitFn:  waitGatewayClientPresentationInterval,
		clientPresentationFactory: providers.Assemble,
		updateNoticeCheck:         gatewayUpdateNoticeCheck(home, time.Now),
		updateNoticeWaitFn:        waitGatewayUpdateNoticeInterval,
	}
}

func (productionGatewayComposer) ComposeStatus(
	ctx context.Context,
) (gatewayStatusService, error) {
	if ctx == nil || ctx.Err() != nil {
		return nil, errGatewayComposition
	}
	client, err := newProductionGatewayStatusHTTPClient()
	if err != nil {
		return nil, errGatewayComposition
	}
	return client, nil
}

// startupClassification is the read-only durable-state validation seam that guards
// the serving composition. Production binds the Personal-only validator; a test
// binds a closure.
type startupClassification func(context.Context) error

type gatewayCompositionInput struct {
	modelListRegistry    func(string, platforms.ModelResolver) (*app.PlatformRegistry, error)
	ctx                  context.Context
	home                 string
	profiles             *providers.BoundProfiles
	roundTripper         http.RoundTripper
	manifestRoundTripper http.RoundTripper
	entropy              io.Reader
	clock                func() time.Time
	logger               *slog.Logger
	serverFactory        gatewayServerFactory
	startupGate          startupClassification

	clientPresentation        bool
	clientPresentationWaitFn  gatewayClientPresentationWait
	clientPresentationFactory func(context.Context, providers.AssemblyInputs) ([]providers.Assembly, error)
	updateNoticeCheck         func(context.Context) time.Duration
	updateNoticeWaitFn        func(context.Context, time.Duration) bool
}

type gatewayServerFactory func(
	gateway.GatewayCredentialProvider,
	gateway.ActiveAccountAccessor,
	gateway.AccountActivator,
	gateway.HostModelResolver,
	gateway.ModelListResolver,
	gateway.ChatExecution,
) (*gateway.Server, error)

type gatewayStartupScheduler interface {
	ScheduleStartupRefresh(context.Context, time.Time) ([]accounts.AccountID, error)
	ScheduleStartupQuotaRefresh(context.Context, time.Time) ([]accounts.AccountID, error)
}

type gatewayServeRuntime struct {
	server          *gateway.Server
	coordinator     *app.CatalogCoordinator
	credentials     *app.CredentialLifecycle
	providerDispose func()
	repository      app.StateRepository
	logger          *slog.Logger
	shutdownTimeout time.Duration

	clientPresentations         map[accounts.ProviderID]clientPresentationSource
	clientPresentationLifecycle *gatewayClientPresentationLifecycle
	platformSyncCodeRules       map[string]app.PlatformSyncCodeAllowlist
	updateNoticeLifecycle       *gatewayUpdateNoticeLifecycle
	serverShutdownIncomplete    atomic.Bool
	cleanupOnce                 sync.Once
}

func composeGatewayServe(input gatewayCompositionInput) (*gatewayServeRuntime, error) {
	if input.ctx == nil || input.ctx.Err() != nil ||
		input.home == "" || input.profiles == nil || input.profiles.Validate() != nil ||
		input.roundTripper == nil || input.entropy == nil || input.clock == nil ||
		input.serverFactory == nil || input.clientPresentationFactory == nil {
		return nil, errGatewayComposition
	}
	if input.logger == nil {
		input.logger = slog.New(slog.DiscardHandler)
	}

	// Durable-state validation runs before any transport, client presentation,
	// connector, executor, lifecycle registration, coordinator or listener is built,
	// and the typed unsupported-state result reaches the command surface unchanged.
	if err := classifyGatewayStartup(input); err != nil {
		return nil, err
	}

	bridge := &credentialUseBridge{}
	recheck := &gatewayCompatibilityRecheck{now: input.clock, wake: make(chan struct{}, 1)}
	assemblies, err := assembleGatewayProviders(input, bridge, recheck)
	if err != nil {
		return nil, err
	}
	return composeGatewayServeWithAssemblies(input, assemblies, bridge, recheck)
}

func composeGatewayServeWithAssemblies(
	input gatewayCompositionInput,
	assemblies []providers.Assembly,
	bridge *credentialUseBridge,
	recheck *gatewayCompatibilityRecheck,
) (*gatewayServeRuntime, error) {
	if len(assemblies) == 0 {
		return nil, errGatewayComposition
	}
	for _, assembly := range assemblies {
		if assembly.Dispose == nil {
			disposeProviderAssemblies(assemblies)
			return nil, errGatewayComposition
		}
	}
	if input.logger == nil {
		input.logger = slog.New(slog.DiscardHandler)
	}
	presentations := make(map[accounts.ProviderID]clientPresentationSource, len(assemblies))
	for _, assembly := range assemblies {
		if assembly.ClientPresentation != nil && assembly.Registration.ProviderID.Validate() == nil {
			presentations[assembly.Registration.ProviderID] = assembly.ClientPresentation
		}
	}
	runtime := &gatewayServeRuntime{
		providerDispose:     func() { disposeProviderAssemblies(assemblies) },
		logger:              input.logger,
		clientPresentations: presentations,
	}
	fail := func() (*gatewayServeRuntime, error) {
		runtime.dispose()
		return nil, errGatewayComposition
	}
	resources, err := composeGatewayServingResources(input, runtime, assemblies, bridge)
	if err != nil {
		return fail()
	}
	if err := migrateLegacyState(input.ctx, resources.state); err != nil {
		return fail()
	}
	if err := composeGatewayPresentation(input, runtime, resources, assemblies, recheck); err != nil {
		return fail()
	}
	if input.updateNoticeCheck != nil {
		notice, ok := newGatewayUpdateNoticeLifecycle(input.updateNoticeCheck, input.updateNoticeWaitFn, input.logger)
		if !ok {
			return fail()
		}
		runtime.updateNoticeLifecycle = notice
	}

	adapter, err := composeGatewayServer(input, runtime, resources, assemblies)
	if err != nil {
		return fail()
	}
	if err := validateGatewayComposition(
		input.ctx,
		resources.state,
		resources.catalog,
		resources.quota,
		adapter,
	); err != nil {
		return fail()
	}
	if err := scheduleGatewayStartup(
		input.ctx,
		runtime.coordinator,
		input.clock().UTC(),
	); err != nil {
		return fail()
	}
	return runtime, nil
}

// gatewayServingResources is borrowed only while the serving composition is
// built. Runtime cleanup continues to own the coordinator and credentials.
type gatewayServingResources struct {
	registry *app.ProviderRegistry
	state    *state.Repository
	catalog  app.CatalogRepository
	quota    *quota.ServingRepository
	routing  *corerouter.Router
}

func assembleGatewayProviders(
	input gatewayCompositionInput,
	bridge *credentialUseBridge,
	recheck *gatewayCompatibilityRecheck,
) ([]providers.Assembly, error) {
	assemblies, err := input.clientPresentationFactory(input.ctx, providers.AssemblyInputs{
		Home: input.home, Profiles: input.profiles, RoundTripper: input.roundTripper,
		ManifestRoundTripper: input.manifestRoundTripper,
		Entropy:              input.entropy, Clock: input.clock, CredentialUse: bridge,
		ClientPresentation:        input.clientPresentation,
		CompatibilityRejected:     recheck.notify,
		CompatibilityRejectedByID: recheck.notifyProvider,
	})
	if err != nil || !validProviderAssemblies(assemblies) {
		disposeProviderAssemblies(assemblies)
		return nil, errGatewayComposition
	}
	return assemblies, nil
}

func composeGatewayServingResources(
	input gatewayCompositionInput,
	runtime *gatewayServeRuntime,
	assemblies []providers.Assembly,
	bridge *credentialUseBridge,
) (*gatewayServingResources, error) {
	registry := validatedProviderRegistry(providerRegistrations(assemblies))
	if registry == nil {
		return nil, errGatewayComposition
	}
	stateRepository, err := composeStateRepository(input.home, registry)
	if err != nil {
		return nil, errGatewayComposition
	}
	runtime.repository = stateRepository
	credentials, err := app.NewCredentialLifecycle(stateRepository, registry, input.clock)
	if err != nil {
		return nil, errGatewayComposition
	}
	runtime.credentials = credentials
	if err := bridge.Bind(credentials); err != nil {
		return nil, errGatewayComposition
	}

	catalogRepository, quotaRepository, err := composeGatewayRepositories(
		input.home,
		stateRepository,
	)
	if err != nil {
		return nil, errGatewayComposition
	}
	servingQuota := quota.NewServingRepository(quotaRepository)
	quotaRepository = servingQuota
	routing, err := corerouter.NewRouter(input.clock)
	if err != nil {
		return nil, errGatewayComposition
	}
	catalogRepository = &gatewayRoutingCatalog{CatalogRepository: catalogRepository, routing: routing}
	coordinator, err := app.NewCatalogCoordinator(
		catalogRepository,
		quotaRepository,
		credentials,
		registry,
		app.CatalogCoordinatorOptions{Clock: input.clock, Logger: input.logger},
	)
	if err != nil {
		return nil, errGatewayComposition
	}
	runtime.coordinator = coordinator
	return &gatewayServingResources{registry: registry, state: stateRepository, catalog: catalogRepository, quota: servingQuota, routing: routing}, nil
}

func composeGatewayPresentation(
	input gatewayCompositionInput,
	runtime *gatewayServeRuntime,
	resources *gatewayServingResources,
	assemblies []providers.Assembly,
	recheck *gatewayCompatibilityRecheck,
) error {
	stateRepository, coordinator := resources.state, runtime.coordinator
	catalogRepository, quotaRepository := resources.catalog, resources.quota
	servingQuota := resources.quota
	if len(runtime.clientPresentations) == 0 && !input.clientPresentation && input.modelListRegistry == nil {
		return nil
	}
	lifecycle, ok := newGatewayClientPresentationLifecycle(
		assemblies,
		stateRepository,
		coordinator,
		catalogRepository, quotaRepository, input.clock,
		input.clientPresentationWaitFn,
		input.logger,
	)
	if !ok {
		return errGatewayComposition
	}
	lifecycle.quotaFallbackActive = servingQuota.FallbackActive
	if recheck != nil {
		lifecycle.recheck = recheck
		lifecycle.rechecks = recheck.wake
	}
	runtime.clientPresentationLifecycle = lifecycle
	if input.modelListRegistry != nil {
		if err := composeGatewayModelLists(input, runtime, lifecycle, resources); err != nil {
			return err
		}
	}
	return nil
}

func composeGatewayModelLists(
	input gatewayCompositionInput,
	runtime *gatewayServeRuntime,
	lifecycle *gatewayClientPresentationLifecycle,
	resources *gatewayServingResources,
) error {
	catalogRepository, stateRepository, registry := resources.catalog, resources.state, resources.registry
	projection, err := app.NewModelServingProjectionUseCase(catalogRepository, stateRepository, registry)
	if err != nil {
		return errGatewayComposition
	}
	platformRegistry, err := input.modelListRegistry(input.home, &productionPlatformModelResolver{models: projection, catalog: catalogRepository, now: input.clock})
	if err != nil {
		return errGatewayComposition
	}
	service, err := app.NewPlatformService(platformRegistry, &statePlatformKeyCoordinator{repository: stateRepository})
	if err != nil {
		return errGatewayComposition
	}
	allowlists := make(map[string]app.PlatformSyncCodeAllowlist)
	lifecycle.modelListResults = make(map[string]app.PlatformModelSyncStatus)
	for _, descriptor := range service.Descriptors() {
		if descriptor.Supports(app.PlatformCapabilityStaticModelList) {
			allowlist, allowErr := descriptor.SyncCodeAllowlist()
			if allowErr != nil {
				return errGatewayComposition
			}
			allowlists[descriptor.ID] = allowlist
			lifecycle.modelListResults[descriptor.ID] = app.PlatformModelSyncStatus{Result: "not_attempted"}
		}
	}
	runtime.platformSyncCodeRules = allowlists
	lifecycle.syncModelLists = gatewayModelListSynchronization(service, func(descriptor app.PlatformDescriptor, status app.PlatformModelListStatus, err error) {
		lifecycle.recordModelListResult(descriptor, status, err)
		if err != nil {
			logModelListWarning(input.logger, descriptor, status, err)
		}
	})
	return nil
}

func composeGatewayServer(
	input gatewayCompositionInput,
	runtime *gatewayServeRuntime,
	resources *gatewayServingResources,
	assemblies []providers.Assembly,
) (*gatewayStateCatalogAdapter, error) {
	routing, coordinator, servingQuota := resources.routing, runtime.coordinator, resources.quota
	catalogRepository, stateRepository, registry := resources.catalog, resources.state, resources.registry
	chatExecution, err := app.NewChatExecutionUseCase(routing, assembledProviderExecutor{registrations: providerRegistrations(assemblies), quotaObservations: servingQuota}, app.ChatExecutionOptions{
		OnModelNotEntitled: func(ctx context.Context, account accounts.AccountID) {
			_ = coordinator.ScheduleModelEntitlementRefresh(ctx, account)
		},
	})
	if err != nil {
		return nil, errGatewayComposition
	}
	platformIDs, err := registeredGatewayPlatformIDs()
	if err != nil {
		return nil, errGatewayComposition
	}
	modelProjection, err := app.NewModelServingProjectionUseCase(
		catalogRepository,
		stateRepository,
		registry,
	)
	if err != nil {
		return nil, errGatewayComposition
	}
	adapter := &gatewayStateCatalogAdapter{
		state:         stateRepository,
		models:        modelProjection,
		platformIDs:   platformIDs,
		compatibility: newGatewayCompatibilityDiagnostics(assemblies),
	}
	server, err := input.serverFactory(
		adapter,
		adapter,
		routing,
		adapter,
		adapter,
		chatExecution,
	)
	if err != nil {
		return nil, errGatewayComposition
	}
	if err := server.SetLogger(input.logger); err != nil {
		return nil, errGatewayComposition
	}
	runtime.server = server
	if runtime.clientPresentationLifecycle != nil {
		allowlists := runtime.platformSyncCodeRules
		if err := server.SetPlatformModelSyncStatus(func(id string) (app.PlatformModelSyncStatus, app.PlatformSyncCodeAllowlist, bool) {
			status, found := runtime.clientPresentationLifecycle.modelListResult(id)
			if !found {
				return app.PlatformModelSyncStatus{}, app.PlatformSyncCodeAllowlist{}, false
			}
			return status, allowlists[id], true
		}); err != nil {
			return nil, errGatewayComposition
		}
	}
	return adapter, nil
}

func scheduleGatewayStartup(
	ctx context.Context,
	scheduler gatewayStartupScheduler,
	now time.Time,
) error {
	if ctx == nil || scheduler == nil || now.IsZero() || ctx.Err() != nil {
		return errGatewayComposition
	}
	if _, err := scheduler.ScheduleStartupRefresh(ctx, now); err != nil {
		return errGatewayComposition
	}
	if _, err := scheduler.ScheduleStartupQuotaRefresh(ctx, now); err != nil {
		return errGatewayComposition
	}
	return nil
}

func composeGatewayRepositories(
	home string,
	stateRepository *state.Repository,
) (app.CatalogRepository, app.QuotaRepository, error) {
	if stateRepository == nil {
		return nil, nil, errGatewayComposition
	}
	paths, err := config.PathsForHome(home)
	if err != nil {
		return nil, nil, errGatewayComposition
	}
	lock, err := localfs.NewEntryName(config.MutationLockFileName)
	if err != nil {
		return nil, nil, errGatewayComposition
	}
	catalogName, err := localfs.NewEntryName(config.CatalogFileName)
	if err != nil {
		return nil, nil, errGatewayComposition
	}
	catalogEntry, err := localfs.NewScopedEntry(paths.Root, catalogName, lock)
	if err != nil {
		return nil, nil, errGatewayComposition
	}
	provenanceName, err := localfs.NewEntryName(config.CatalogProvenanceFileName)
	if err != nil {
		return nil, nil, errGatewayComposition
	}
	provenanceEntry, err := localfs.NewScopedEntry(paths.Root, provenanceName, lock)
	if err != nil {
		return nil, nil, errGatewayComposition
	}
	quotaName, err := localfs.NewEntryName(config.QuotaFileName)
	if err != nil {
		return nil, nil, errGatewayComposition
	}
	quotaEntry, err := localfs.NewScopedEntry(paths.Root, quotaName, lock)
	if err != nil {
		return nil, nil, errGatewayComposition
	}
	checker := app.NewStateRepositoryChecker(stateRepository)
	return catalog.NewRepository(catalogEntry, provenanceEntry, checker),
		quota.NewRepository(quotaEntry, checker),
		nil
}

func validateGatewayComposition(
	ctx context.Context,
	stateRepository app.StateRepository,
	catalogRepository app.CatalogRepository,
	quotaRepository app.QuotaRepository,
	credentialProvider gateway.GatewayCredentialProvider,
) error {
	if ctx == nil || stateRepository == nil || catalogRepository == nil ||
		quotaRepository == nil || credentialProvider == nil {
		return errGatewayComposition
	}
	slots := credentialProvider.GatewayKeySlots()
	if slots <= 0 || slots > maxGatewayCredentialSlots {
		return errGatewayComposition
	}
	snapshot, err := stateRepository.Load(ctx)
	if err != nil || snapshot.Validate() != nil {
		disposeGatewayStateSnapshot(&snapshot)
		return errGatewayComposition
	}
	uninitializedState := (snapshot.Revision == 0 && snapshot.SchemaVersion == 0) ||
		(snapshot.Revision > 0 && snapshot.SchemaVersion == 1)
	disposeGatewayStateSnapshot(&snapshot)
	catalogSnapshot, err := catalogRepository.Load(ctx)
	if err != nil || catalogSnapshot.Validate() != nil ||
		catalogSnapshot.Catalog == nil {
		return errGatewayComposition
	}
	quotaSnapshot, err := quotaRepository.Load(ctx)
	if err != nil || quotaSnapshot.Validate() != nil {
		return errGatewayComposition
	}
	creds, err := credentialProvider.CurrentGatewayCredentials(ctx)
	defer creds.Dispose()
	if err != nil {
		if errors.Is(err, gateway.ErrCredentialsUninitialized) && uninitializedState {
			return nil
		}
		return errGatewayComposition
	}
	if creds.Validate() != nil || creds.PlatformKeyCount() != slots {
		return errGatewayComposition
	}
	return nil
}

func registeredGatewayPlatformIDs() ([]app.PlatformID, error) {
	registry, err := platforms.NewRegistry("")
	if err != nil || registry == nil {
		return nil, errGatewayComposition
	}
	descriptors := registry.Descriptors()
	platformIDs := make([]app.PlatformID, len(descriptors))
	for index, descriptor := range descriptors {
		platformID, parseErr := app.ParsePlatformID(descriptor.ID)
		if parseErr != nil {
			return nil, errGatewayComposition
		}
		platformIDs[index] = platformID
	}
	if !validGatewayPlatformIDs(platformIDs) {
		return nil, errGatewayComposition
	}
	return platformIDs, nil
}

func migrateLegacyState(ctx context.Context, repository *state.Repository) error {
	if ctx == nil || repository == nil {
		return errGatewayComposition
	}
	migrateCtx, cancel := context.WithTimeout(ctx, gatewayStateMigrationTimeout)
	defer cancel()
	result, err := repository.MigrateToV2(migrateCtx)
	disposeGatewayStateSnapshot(&result.Snapshot)
	if err != nil {
		return errGatewayComposition
	}
	return nil
}

func (runtime *gatewayServeRuntime) effectiveShutdownTimeout() time.Duration {
	if runtime != nil && runtime.shutdownTimeout > 0 {
		return runtime.shutdownTimeout
	}
	return gatewayShutdownTimeout
}

func (runtime *gatewayServeRuntime) Serve(ctx context.Context) error {
	if ctx == nil || ctx.Err() != nil {
		if runtime != nil {
			runtime.dispose()
		}
		return errGatewayComposition
	}
	defer runtime.dispose()

	if err := runtime.start(); err != nil {
		return err
	}
	cleanupEarly := func() error {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), runtime.effectiveShutdownTimeout())
		defer cancel()
		runtime.shutdownServerContext(shutdownCtx)
		runtime.disposeContext(shutdownCtx)
		return errGatewayComposition
	}
	if err := runtime.markReady(); err != nil {
		return cleanupEarly()
	}
	if err := runtime.startClientPresentation(ctx); err != nil {
		return cleanupEarly()
	}
	if err := runtime.startUpdateNotice(ctx); err != nil {
		return cleanupEarly()
	}

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), runtime.effectiveShutdownTimeout())
		defer cancel()
		err := runtime.shutdown(shutdownCtx)
		runtime.disposeContext(shutdownCtx)
		if err != nil {
			return errGatewayComposition
		}
		return nil
	case <-runtime.server.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), runtime.effectiveShutdownTimeout())
		defer cancel()
		_ = runtime.shutdown(shutdownCtx)
		runtime.disposeContext(shutdownCtx)
		return errGatewayComposition
	}
}

func (runtime *gatewayServeRuntime) start() error {
	if runtime == nil || runtime.server == nil || runtime.coordinator == nil ||
		runtime.credentials == nil || runtime.providerDispose == nil ||
		runtime.repository == nil {
		return errGatewayComposition
	}
	if err := runtime.server.Start(); err != nil {
		if errors.Is(err, gateway.ErrBindConflict) {
			return gateway.ErrBindConflict
		}
		return errGatewayComposition
	}
	return nil
}

func (runtime *gatewayServeRuntime) markReady() error {
	if runtime == nil || runtime.server == nil {
		return errGatewayComposition
	}
	if err := runtime.server.MarkReady(); err != nil {
		return errGatewayComposition
	}
	return nil
}

func (runtime *gatewayServeRuntime) startClientPresentation(ctx context.Context) error {
	if runtime == nil || ctx == nil {
		return errGatewayComposition
	}
	if runtime.clientPresentationLifecycle == nil {
		return nil
	}
	if !runtime.clientPresentationLifecycle.start(ctx) {
		return errGatewayComposition
	}
	return nil
}

func (runtime *gatewayServeRuntime) startUpdateNotice(ctx context.Context) error {
	if runtime == nil || ctx == nil {
		return errGatewayComposition
	}
	if runtime.updateNoticeLifecycle == nil {
		return nil
	}
	if !runtime.updateNoticeLifecycle.start(ctx) {
		return errGatewayComposition
	}
	return nil
}

func (runtime *gatewayServeRuntime) shutdown(ctx context.Context) error {
	if runtime == nil || runtime.server == nil || runtime.coordinator == nil ||
		ctx == nil {
		return errGatewayComposition
	}
	if runtime.clientPresentationLifecycle != nil {
		_ = runtime.clientPresentationLifecycle.beginStop()
	}
	if runtime.updateNoticeLifecycle != nil {
		_ = runtime.updateNoticeLifecycle.beginStop()
	}
	var shutdownErr error
	if err := runtime.server.Shutdown(ctx); err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			runtime.serverShutdownIncomplete.Store(true)
		}
		runtime.logShutdownStageError("server_shutdown")
		shutdownErr = errGatewayComposition
	}
	if err := runtime.server.Wait(); err != nil {
		runtime.logShutdownStageError("server_wait")
		shutdownErr = errGatewayComposition
	}
	if err := runtime.coordinator.Shutdown(ctx); err != nil {
		runtime.logShutdownStageError("coordinator_shutdown")
		shutdownErr = errGatewayComposition
	}
	if runtime.clientPresentationLifecycle != nil {
		if err := runtime.clientPresentationLifecycle.stopContext(ctx); err != nil {
			runtime.logShutdownStageError("client_presentation_shutdown")
			shutdownErr = errGatewayComposition
		}
	}
	if runtime.updateNoticeLifecycle != nil {
		if err := runtime.updateNoticeLifecycle.stopContext(ctx); err != nil {
			runtime.logShutdownStageError("update_notice_shutdown")
			shutdownErr = errGatewayComposition
		}
	}
	return shutdownErr
}

func (runtime *gatewayServeRuntime) logShutdownStageError(stage string) {
	if runtime == nil || runtime.logger == nil {
		return
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		runtime.logger.Error(
			"gateway_shutdown_error",
			slog.String("component", "gateway_runtime"),
			slog.String("stage", stage),
		)
	}()
	timer := time.NewTimer(gatewayShutdownLogGrace)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	}
}

func (runtime *gatewayServeRuntime) shutdownServer() {
	if runtime == nil || runtime.server == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), runtime.effectiveShutdownTimeout())
	defer cancel()
	runtime.shutdownServerContext(ctx)
}

func (runtime *gatewayServeRuntime) shutdownServerContext(ctx context.Context) {
	if runtime == nil || runtime.server == nil {
		return
	}
	if err := runtime.server.Shutdown(ctx); err != nil &&
		(errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)) {
		runtime.serverShutdownIncomplete.Store(true)
	}
	_ = runtime.server.Wait()
}

func (runtime *gatewayServeRuntime) dispose() {
	if runtime == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), runtime.effectiveShutdownTimeout())
	defer cancel()
	runtime.disposeContext(ctx)
}

func (runtime *gatewayServeRuntime) disposeContext(ctx context.Context) {
	if runtime == nil {
		return
	}
	runtime.cleanupOnce.Do(func() {
		if runtime.clientPresentationLifecycle != nil {
			_ = runtime.clientPresentationLifecycle.beginStop()
		}
		if runtime.updateNoticeLifecycle != nil {
			_ = runtime.updateNoticeLifecycle.beginStop()
		}
		serverStopped := true
		if runtime.server != nil {
			if runtime.serverShutdownIncomplete.Load() {
				serverStopped = false
			} else {
				select {
				case <-runtime.server.Done():
				default:
					serverStopped = false
				}
			}
		}
		coordJoined := runtime.coordinator == nil || runtime.coordinator.Shutdown(ctx) == nil
		presJoined := runtime.clientPresentationLifecycle == nil || runtime.clientPresentationLifecycle.stopContext(ctx) == nil
		if runtime.updateNoticeLifecycle != nil {
			_ = runtime.updateNoticeLifecycle.stopContext(ctx)
		}
		if serverStopped && coordJoined && presJoined {
			runtime.finalizeResources()
			return
		}
		go func() {
			if !serverStopped && runtime.server != nil {
				_ = runtime.server.Shutdown(context.Background())
				_ = runtime.server.Wait()
			}
			if !coordJoined && runtime.coordinator != nil {
				_ = runtime.coordinator.Shutdown(context.Background())
			}
			if !presJoined && runtime.clientPresentationLifecycle != nil {
				_ = runtime.clientPresentationLifecycle.stopContext(context.Background())
			}
			runtime.finalizeResources()
		}()
	})
}

func (runtime *gatewayServeRuntime) finalizeResources() {
	if runtime.credentials != nil {
		runtime.credentials.Dispose()
	}
	if runtime.providerDispose != nil {
		runtime.providerDispose()
	}
}

var _ gatewayCommandService = (*gatewayServeRuntime)(nil)
