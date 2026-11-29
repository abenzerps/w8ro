package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"sort"
	"sync"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/config"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/localfs"
	"github.com/abenzerps/w8ro/internal/providers"
	"github.com/abenzerps/w8ro/internal/quota"
)

var errQuotaComposition = errors.New("quota_composition_unavailable")

const quotaRefreshJobTimeout = 30 * time.Second

type productionQuotaComposer struct{}

func (productionQuotaComposer) Compose(
	ctx context.Context,
) (quotaCommandService, error) {
	if ctx == nil || ctx.Err() != nil {
		return nil, errQuotaComposition
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, errQuotaComposition
	}
	registry := composeProviderRegistry()
	if registry == nil {
		return nil, errQuotaComposition
	}
	stateRepository, err := composeStateRepository(home, registry)
	if err != nil {
		return nil, errQuotaComposition
	}
	paths, err := config.PathsForHome(home)
	if err != nil {
		return nil, errQuotaComposition
	}
	quotaName, err := localfs.NewEntryName(config.QuotaFileName)
	if err != nil {
		return nil, errQuotaComposition
	}
	lockName, err := localfs.NewEntryName(config.MutationLockFileName)
	if err != nil {
		return nil, errQuotaComposition
	}
	quotaEntry, err := localfs.NewScopedEntry(paths.Root, quotaName, lockName)
	if err != nil {
		return nil, errQuotaComposition
	}
	quotaRepository := quota.NewRepository(
		quotaEntry,
		app.NewStateRepositoryChecker(stateRepository),
	)
	// LifecycleDescriptors is used strictly as a static presentation filter and
	// grants no runtime capability authority.
	descriptors, err := providers.LifecycleDescriptors()
	if err != nil {
		return nil, errQuotaComposition
	}
	service, err := app.NewQuotaReadUseCase(quotaRepository, stateRepository, descriptors)
	if err != nil {
		return nil, errQuotaComposition
	}
	return service, nil
}

func (productionQuotaComposer) ComposeRefresh(
	ctx context.Context,
) (quotaRefreshCommandService, quotaRefreshCleanup, error) {
	runtime, err := composeBoundRefresh(ctx, quotaRefreshJobTimeout, errQuotaComposition, func(input modelsRefreshCompositionInput) (*quotaRefreshRuntime, error) {
		return composeQuotaRefresh(quotaRefreshCompositionInput{
			ctx: input.ctx, home: input.home, profiles: input.profiles,
			roundTripper: input.roundTripper, entropy: input.entropy, clock: input.clock,
			jobTimeout: input.jobTimeout, clientPresentationLKG: input.clientPresentationLKG,
		})
	})
	if err != nil {
		return nil, nil, err
	}
	return runtime, runtime.Shutdown, nil
}

type quotaRefreshCompositionInput struct {
	clientPresentationLKG  bool
	clientPresentationLoad func(context.Context, providers.AssemblyInputs) ([]providers.Assembly, error)
	ctx                    context.Context
	home                   string
	profiles               *providers.BoundProfiles
	roundTripper           http.RoundTripper
	entropy                io.Reader
	clock                  func() time.Time
	jobTimeout             time.Duration
}

type quotaRefreshCapabilityResolver interface {
	ResolveQuotaReader(accounts.ProviderID, accounts.AccountKind) (app.QuotaReader, error)
}

type quotaAccountRefresher interface {
	RefreshAccountQuota(context.Context, accounts.AccountID) (app.QuotaSnapshot, error)
	Shutdown(context.Context) error
}

type quotaRefreshRuntime struct {
	state           app.StateRepository
	registry        quotaRefreshCapabilityResolver
	coordinator     quotaAccountRefresher
	credentials     *app.CredentialLifecycle
	providerDispose func()
	cleanupOnce     sync.Once
	cleanupErr      error
}

func composeQuotaRefresh(
	input quotaRefreshCompositionInput,
) (*quotaRefreshRuntime, error) {
	if input.ctx == nil || input.ctx.Err() != nil || input.home == "" ||
		input.profiles == nil || input.profiles.Validate() != nil ||
		input.roundTripper == nil || input.entropy == nil || input.clock == nil ||
		input.jobTimeout <= 0 {
		return nil, errQuotaComposition
	}
	bridge := &credentialUseBridge{}
	assemble := providers.Assemble
	if input.clientPresentationLoad != nil {
		assemble = input.clientPresentationLoad
	}

	assemblies, err := assemble(input.ctx, providers.AssemblyInputs{
		Home: input.home, Profiles: input.profiles, RoundTripper: input.roundTripper,
		Entropy: input.entropy, Clock: input.clock, CredentialUse: bridge,
		ClientPresentationLKG: input.clientPresentationLKG,
	})
	if err != nil || !validProviderAssemblies(assemblies) {
		disposeProviderAssemblies(assemblies)
		return nil, errQuotaComposition
	}
	runtime := &quotaRefreshRuntime{providerDispose: func() { disposeProviderAssemblies(assemblies) }}

	fail := func() (*quotaRefreshRuntime, error) {
		_ = runtime.Shutdown(context.Background())
		return nil, errQuotaComposition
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
	runtime.state = stateRepository
	runtime.registry = registry
	runtime.coordinator = coordinator
	return runtime, nil
}

func (runtime *quotaRefreshRuntime) Refresh(
	ctx context.Context,
) (quotaRefreshResult, error) {
	var snapshot app.StateSnapshot
	defer disposeGatewayStateSnapshot(&snapshot)
	if runtime == nil || runtime.state == nil || runtime.registry == nil ||
		runtime.coordinator == nil || ctx == nil || ctx.Err() != nil {
		return quotaRefreshResult{}, errQuotaComposition
	}
	var err error
	snapshot, err = runtime.state.Load(ctx)
	if err != nil || snapshot.Validate() != nil {
		return quotaRefreshResult{}, errQuotaComposition
	}
	var result quotaRefreshResult
	sort.Slice(snapshot.Accounts, func(left, right int) bool {
		return snapshot.Accounts[left].Account.ID.String() <
			snapshot.Accounts[right].Account.ID.String()
	})
	for _, stateAccount := range snapshot.Accounts {
		account := stateAccount.Account
		if !app.ProviderCredentialUsable(stateAccount.Credential) {
			continue
		}
		if _, err := runtime.registry.ResolveQuotaReader(
			account.ProviderID,
			account.Kind,
		); err != nil {
			continue
		}
		if _, err := runtime.coordinator.RefreshAccountQuota(ctx, account.ID); err != nil {
			if isCompatibilityUpdateRequired(err) {
				return result, err
			}
			result.failed++
			continue
		}
		result.succeeded++
	}
	return result, nil
}

func (runtime *quotaRefreshRuntime) Shutdown(ctx context.Context) error {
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

var _ quotaCommandService = (*app.QuotaReadUseCase)(nil)
var _ quotaRefreshCommandService = (*quotaRefreshRuntime)(nil)
