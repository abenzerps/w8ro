package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/catalog"
	"github.com/abenzerps/w8ro/internal/config"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/localfs"
	"github.com/abenzerps/w8ro/internal/providers"
)

var errModelsComposition = errors.New("models_composition_unavailable")

const modelsRefreshJobTimeout = 30 * time.Second

type productionModelsComposer struct{}

func (productionModelsComposer) Compose(
	ctx context.Context,
) (modelsCommandService, error) {
	if ctx == nil || ctx.Err() != nil {
		return nil, errModelsComposition
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, errModelsComposition
	}
	registry := composeProviderRegistry()
	if registry == nil {
		return nil, errModelsComposition
	}
	stateRepository, err := composeStateRepository(home, registry)
	if err != nil {
		return nil, errModelsComposition
	}
	paths, err := config.PathsForHome(home)
	if err != nil {
		return nil, errModelsComposition
	}
	catalogName, err := localfs.NewEntryName(config.CatalogFileName)
	if err != nil {
		return nil, errModelsComposition
	}
	lockName, err := localfs.NewEntryName(config.MutationLockFileName)
	if err != nil {
		return nil, errModelsComposition
	}
	catalogEntry, err := localfs.NewScopedEntry(paths.Root, catalogName, lockName)
	if err != nil {
		return nil, errModelsComposition
	}
	provenanceName, err := localfs.NewEntryName(config.CatalogProvenanceFileName)
	if err != nil {
		return nil, errModelsComposition
	}
	provenanceEntry, err := localfs.NewScopedEntry(paths.Root, provenanceName, lockName)
	if err != nil {
		return nil, errModelsComposition
	}
	catalogRepository := catalog.NewRepository(
		catalogEntry,
		provenanceEntry,
		app.NewStateRepositoryChecker(stateRepository),
	)
	service, err := app.NewModelReadUseCase(catalogRepository, stateRepository, registry)
	if err != nil {
		return nil, errModelsComposition
	}
	return modelsListReader{state: stateRepository, models: service}, nil
}

// modelsListReader recognizes the repository's absent snapshot before catalog
// access. Existing state reuses the loaded snapshot without a second read.
type modelsListReader struct {
	state  app.StateRepository
	models *app.ModelReadUseCase
}

func (reader modelsListReader) Execute(ctx context.Context) (app.ModelReadResult, error) {
	if reader.state == nil || reader.models == nil || ctx == nil || ctx.Err() != nil {
		return app.ModelReadResult{}, errModelsComposition
	}
	snapshot, err := reader.state.Load(ctx)
	defer disposeGatewayStateSnapshot(&snapshot)
	if err != nil || snapshot.Validate() != nil {
		return app.ModelReadResult{}, errModelsComposition
	}
	if snapshot.Revision == 0 {
		return app.ModelReadResult{Rows: []app.ModelPresentationRow{}}, nil
	}
	return reader.models.ExecuteWithState(ctx, snapshot)
}

func (productionModelsComposer) ComposeRefresh(
	ctx context.Context,
) (modelsRefreshCommandService, modelsRefreshCleanup, error) {
	runtime, err := composeBoundRefresh(ctx, modelsRefreshJobTimeout, errModelsComposition, composeModelsRefresh)
	if err != nil {
		return nil, nil, err
	}
	return runtime, runtime.Shutdown, nil
}

type modelsRefreshCompositionInput struct {
	ctx          context.Context
	home         string
	profiles     *providers.BoundProfiles
	roundTripper http.RoundTripper
	entropy      io.Reader
	clock        func() time.Time
	jobTimeout   time.Duration

	clientPresentationLKG bool
}

type modelsRefreshCoordinatorLifecycle interface {
	Shutdown(context.Context) error
}

type modelsRefreshRuntime struct {
	refresh         *app.ModelRefreshUseCase
	coordinator     modelsRefreshCoordinatorLifecycle
	credentials     *app.CredentialLifecycle
	providerDispose func()
	cleanupOnce     sync.Once
	cleanupErr      error

	clientPresentationRevisions map[accounts.ProviderID]uint64
}

func collectClientPresentationRevisions(
	assemblies []providers.Assembly,
) map[accounts.ProviderID]uint64 {
	revisions := make(map[accounts.ProviderID]uint64, len(assemblies))
	for _, assembly := range assemblies {
		if assembly.Registration.ProviderID.Validate() == nil {
			revisions[assembly.Registration.ProviderID] = assembly.ClientPresentationRevision
		}
	}
	return revisions
}

func composeModelsRefresh(
	input modelsRefreshCompositionInput,
) (*modelsRefreshRuntime, error) {
	if input.ctx == nil || input.ctx.Err() != nil || input.home == "" ||
		input.profiles == nil || input.profiles.Validate() != nil ||
		input.roundTripper == nil || input.entropy == nil || input.clock == nil ||
		input.jobTimeout <= 0 {
		return nil, errModelsComposition
	}
	bridge := &credentialUseBridge{}
	assemble := providers.Assemble

	assemblies, err := assemble(input.ctx, providers.AssemblyInputs{
		Home: input.home, Profiles: input.profiles, RoundTripper: input.roundTripper,
		Entropy: input.entropy, Clock: input.clock, CredentialUse: bridge,
		ClientPresentationLKG: input.clientPresentationLKG,
	})
	if err != nil || !validProviderAssemblies(assemblies) {
		disposeProviderAssemblies(assemblies)
		return nil, errModelsComposition
	}
	runtime := &modelsRefreshRuntime{
		providerDispose:             func() { disposeProviderAssemblies(assemblies) },
		clientPresentationRevisions: collectClientPresentationRevisions(assemblies),
	}

	fail := func() (*modelsRefreshRuntime, error) {
		_ = runtime.Shutdown(context.Background())
		return nil, errModelsComposition
	}
	registry := validatedProviderRegistry(providerRegistrations(assemblies))
	if registry == nil {
		return fail()
	}
	stateRepository, err := composeStateRepository(input.home, registry)
	if err != nil {
		return fail()
	}
	credentials, err := app.NewCredentialLifecycle(
		stateRepository,
		registry,
		input.clock,
	)
	if err != nil {
		return fail()
	}
	runtime.credentials = credentials
	if err := bridge.Bind(credentials); err != nil {
		return fail()
	}
	catalogRepository, quotaRepository, err := composeGatewayRepositories(
		input.home,
		stateRepository,
	)
	if err != nil {
		return fail()
	}
	coordinator, err := app.NewCatalogCoordinator(
		catalogRepository,
		quotaRepository,
		credentials,
		registry,
		app.CatalogCoordinatorOptions{
			JobTimeout: input.jobTimeout,
			Clock:      input.clock,
		},
	)
	if err != nil {
		return fail()
	}
	runtime.coordinator = coordinator
	refresh, err := app.NewModelRefreshUseCase(
		stateRepository,
		registry,
		coordinator,
	)
	if err != nil {
		return fail()
	}
	runtime.refresh = refresh
	return runtime, nil
}

func (runtime *modelsRefreshRuntime) RefreshOutcome(
	ctx context.Context,
	targetAccountID *accounts.AccountID,
) app.ModelRefreshResult {
	if runtime == nil || runtime.refresh == nil {
		result, _ := app.NewModelRefreshResult(app.ModelRefreshOutcomeUnavailable)
		return result
	}
	return runtime.refresh.Refresh(ctx, targetAccountID)
}

func (runtime *modelsRefreshRuntime) Refresh(
	ctx context.Context,
	targetAccountID *accounts.AccountID,
) error {
	result := runtime.RefreshOutcome(ctx, targetAccountID)
	if result.Validate() == nil && result.Outcome() == app.ModelRefreshOutcomeRefreshed {
		return nil
	}
	return errModelsComposition
}

func (runtime *modelsRefreshRuntime) Shutdown(ctx context.Context) error {
	if runtime == nil {
		return nil
	}
	runtime.cleanupOnce.Do(func() {
		if runtime.coordinator != nil {
			runtime.cleanupErr = runtime.coordinator.Shutdown(ctx)
		}
		if runtime.credentials != nil {
			runtime.credentials.Dispose()
		}
		if runtime.providerDispose != nil {
			runtime.providerDispose()
		}
	})
	return runtime.cleanupErr
}

var _ modelsCommandService = (*app.ModelReadUseCase)(nil)
var _ modelsRefreshCommandService = (*modelsRefreshRuntime)(nil)
