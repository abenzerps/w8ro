package main

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/config"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/localfs"
	"github.com/abenzerps/w8ro/internal/providers"
	"github.com/abenzerps/w8ro/internal/state"
)

type buildProfilesUnboundError struct{}

func (buildProfilesUnboundError) Error() string { return codeAccountUnavailable }

func isBuildProfilesUnbound(err error) bool {
	var unbound buildProfilesUnboundError
	return errors.As(err, &unbound)
}

type productionAccountComposer struct{}

// accountCompositionSteps carries the interactive composition steps so tests
// can prove the non-TTY guard runs before profile, session, state and network
// composition deterministically instead of relying on an unbound build.
type accountCompositionSteps struct {
	inputIsTerminal  func(io.Reader) bool
	hasBoundProfiles func() bool
	resolveProfiles  func() (*providers.BoundProfiles, bool)
	buildInteraction func(io.Reader, io.Writer) (*terminalSetupInteraction, error)
	composeService   func(
		context.Context,
		string,
		*providers.BoundProfiles,
		app.SetupInteraction,
	) (accountCommandService, accountServiceCleanup, error)
}

func productionAccountCompositionSteps() accountCompositionSteps {
	return accountCompositionSteps{
		inputIsTerminal:  interactiveInputIsTerminal,
		hasBoundProfiles: buildHasBoundProfiles,
		resolveProfiles:  resolveBoundProfiles,
		buildInteraction: newTerminalSetupInteraction,
		composeService: func(
			ctx context.Context,
			home string,
			profiles *providers.BoundProfiles,
			interaction app.SetupInteraction,
		) (accountCommandService, accountServiceCleanup, error) {
			return composeProductionOAuthAccountService(
				ctx,
				home,
				profiles,
				http.DefaultTransport,
				rand.Reader,
				interaction,
			)
		},
	}
}

func (productionAccountComposer) Compose(
	ctx context.Context,
	invocation accountInvocation,
	input io.Reader,
	presentation io.Writer,
) (accountCommandService, accountServiceCleanup, error) {
	registry := composeProviderRegistry()
	if registry == nil {
		return nil, nil, commandError(codeAccountUnavailable)
	}
	return composeAccountInvocation(productionAccountCompositionSteps(), registry.Descriptors(),
		ctx, invocation, input, presentation)
}

func composeAccountInvocation(
	steps accountCompositionSteps,
	descriptors []app.ProviderDescriptor,
	ctx context.Context,
	invocation accountInvocation,
	input io.Reader,
	presentation io.Writer,
) (accountCommandService, accountServiceCleanup, error) {
	if invocation.action == accountActionAdd {
		if ctx == nil || ctx.Err() != nil || steps.inputIsTerminal == nil || !steps.inputIsTerminal(input) {
			return nil, nil, commandError(codeAccountUnavailable)
		}
		if steps.hasBoundProfiles == nil {
			return nil, nil, commandError(codeAccountUnavailable)
		}
		if !steps.hasBoundProfiles() {
			if ctx.Err() != nil {
				return nil, nil, commandError(codeAccountUnavailable)
			}
			return nil, nil, buildProfilesUnboundError{}
		}
		info, err := providerConnectionInfo(descriptors, invocation.providerID, invocation.kind)
		if err != nil {
			return nil, nil, err
		}
		if !info.IsZero() {
			if steps.buildInteraction == nil {
				return nil, nil, commandError(codeAccountUnavailable)
			}
			interaction, err := steps.buildInteraction(input, presentation)
			if err != nil || !confirmAccountConnection(ctx, interaction, info) {
				return nil, nil, commandError(codeAccountUnavailable)
			}
		}
	}
	return composeInteractiveAccountService(steps, ctx, invocation.needsOAuth(), input, presentation)
}

func composeInteractiveAccountService(
	steps accountCompositionSteps,
	ctx context.Context,
	needsOAuth bool,
	input io.Reader,
	presentation io.Writer,
) (accountCommandService, accountServiceCleanup, error) {
	if ctx == nil || ctx.Err() != nil || steps.inputIsTerminal == nil ||
		steps.resolveProfiles == nil || steps.buildInteraction == nil ||
		steps.composeService == nil {
		return nil, nil, commandError(codeAccountUnavailable)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, nil, commandError(codeAccountUnavailable)
	}
	if !needsOAuth {
		return composeLocalAccountService(home)
	}
	// The interactive add/reauth contract requires a terminal input before any
	// profile, session, state or network composition: a non-TTY invocation
	// must fail closed with no presentation at all.
	if !steps.inputIsTerminal(input) {
		return nil, nil, commandError(codeAccountUnavailable)
	}
	profiles, present := steps.resolveProfiles()
	if !present || profiles == nil || profiles.Validate() != nil {
		profiles.Dispose()
		if ctx.Err() != nil {
			return nil, nil, commandError(codeAccountUnavailable)
		}
		return nil, nil, buildProfilesUnboundError{}
	}
	defer profiles.Dispose()
	interaction, err := steps.buildInteraction(input, presentation)
	if err != nil {
		return nil, nil, commandError(codeAccountUnavailable)
	}
	return steps.composeService(ctx, home, profiles, interaction)
}

func composeLocalAccountService(
	home string,
) (accountCommandService, accountServiceCleanup, error) {
	return composeLocalAccountServiceForRoot(home, nil, "")
}

func composeLocalAccountServiceForRoot(
	home string,
	transport http.RoundTripper,
	gatewayAddress string,
) (accountCommandService, accountServiceCleanup, error) {
	registrations, err := providers.Registrations()
	if err != nil {
		return nil, nil, commandError(codeAccountUnavailable)
	}
	registry := validatedProviderRegistry(registrations)
	if registry == nil {
		return nil, nil, commandError(codeAccountUnavailable)
	}
	repository, err := composeStateRepository(home, registry)
	if err != nil {
		return nil, nil, commandError(codeAccountUnavailable)
	}
	management, err := app.NewAccountManagement(repository, time.Now)
	if err != nil {
		return nil, nil, commandError(codeAccountUnavailable)
	}
	readiness, err := app.NewAccountReadinessProjection(repository)
	if err != nil {
		return nil, nil, commandError(codeAccountUnavailable)
	}
	client, err := newActivationHTTPClientWithAddress(transport, gatewayAddress)
	if err != nil {
		return nil, nil, commandError(codeAccountUnavailable)
	}
	return &composedAccountService{
		management: management,
		readiness:  readiness,
		activation: client,
	}, func() {}, nil
}

func composeProductionOAuthAccountService(
	ctx context.Context,
	home string,
	profiles *providers.BoundProfiles,
	roundTripper http.RoundTripper,
	entropy io.Reader,
	interaction app.SetupInteraction,
) (accountCommandService, accountServiceCleanup, error) {
	return composeOAuthAccountServiceWithClockAndClientPresentation(
		ctx,
		home,
		profiles,
		roundTripper,
		entropy,
		interaction,
		time.Now,
		true,
	)
}

func composeOAuthAccountServiceWithClockAndClientPresentation(
	ctx context.Context,
	home string,
	profiles *providers.BoundProfiles,
	roundTripper http.RoundTripper,
	entropy io.Reader,
	interaction app.SetupInteraction,
	clock func() time.Time,
	clientPresentationLKG bool,
) (accountCommandService, accountServiceCleanup, error) {
	if ctx == nil || profiles == nil || profiles.Validate() != nil || roundTripper == nil ||
		entropy == nil || interaction == nil || clock == nil {
		return nil, nil, commandError(codeAccountUnavailable)
	}
	bridge := &credentialUseBridge{}
	assemblies, err := providers.Assemble(ctx, providers.AssemblyInputs{
		Home: home, Profiles: profiles, RoundTripper: roundTripper,
		Entropy: entropy, Clock: clock, CredentialUse: bridge,
		ClientPresentationLKG: clientPresentationLKG,
	})
	if err != nil || !validProviderAssemblies(assemblies) {
		disposeProviderAssemblies(assemblies)
		return nil, nil, commandError(codeAccountUnavailable)
	}
	registry := validatedProviderRegistry(providerRegistrations(assemblies))
	if registry == nil {
		disposeProviderAssemblies(assemblies)
		return nil, nil, commandError(codeAccountUnavailable)
	}
	repository, err := composeStateRepository(home, registry)
	if err != nil {
		disposeProviderAssemblies(assemblies)
		return nil, nil, commandError(codeAccountUnavailable)
	}
	credentials, err := app.NewCredentialLifecycle(repository, registry, clock)
	if err != nil {
		disposeProviderAssemblies(assemblies)
		return nil, nil, commandError(codeAccountUnavailable)
	}
	if err := bridge.Bind(credentials); err != nil {
		credentials.Dispose()
		disposeProviderAssemblies(assemblies)
		return nil, nil, commandError(codeAccountUnavailable)
	}
	catalogRepository, quotaRepository, err := composeGatewayRepositories(
		home,
		repository,
	)
	if err != nil {
		credentials.Dispose()
		disposeProviderAssemblies(assemblies)
		return nil, nil, commandError(codeAccountUnavailable)
	}
	coordinator, err := app.NewCatalogCoordinator(
		catalogRepository,
		quotaRepository,
		credentials,
		registry,
		app.CatalogCoordinatorOptions{Clock: clock},
	)
	if err != nil {
		credentials.Dispose()
		disposeProviderAssemblies(assemblies)
		return nil, nil, commandError(codeAccountUnavailable)
	}
	dispose := func() {
		// Cleanup must complete even when the interactive context was
		// cancelled; it stays derived from the caller context but ignores
		// its cancellation.
		shutdownCtx, cancel := context.WithTimeout(
			context.WithoutCancel(ctx),
			gatewayShutdownTimeout,
		)
		_ = coordinator.Shutdown(shutdownCtx)
		cancel()
		credentials.Dispose()
		disposeProviderAssemblies(assemblies)
	}
	lifecycle, err := app.NewAccountLifecycle(repository, registry, clock)
	if err != nil {
		dispose()
		return nil, nil, commandError(codeAccountUnavailable)
	}
	management, err := app.NewAccountManagement(repository, clock)
	if err != nil {
		dispose()
		return nil, nil, commandError(codeAccountUnavailable)
	}
	readiness, err := app.NewAccountReadinessProjection(repository)
	if err != nil {
		dispose()
		return nil, nil, commandError(codeAccountUnavailable)
	}
	activation, err := newProductionActivationHTTPClient()
	if err != nil {
		dispose()
		return nil, nil, commandError(codeAccountUnavailable)
	}
	models, err := app.NewModelServingProjectionUseCase(
		catalogRepository,
		repository,
		registry,
	)
	if err != nil {
		dispose()
		return nil, nil, commandError(codeAccountUnavailable)
	}
	refresh := &catalogAccountRefreshTrigger{
		coordinator: coordinator,
		registry:    registry,
		models:      models,
	}
	return &composedAccountService{
		lifecycle: lifecycle, management: management, readiness: readiness,
		interaction: interaction, activation: activation, refresh: refresh,
	}, dispose, nil
}

type accountRefreshCoordinator interface {
	RefreshAccountCatalog(context.Context, accounts.AccountID) (app.CatalogSnapshot, error)
	RefreshAccountQuota(context.Context, accounts.AccountID) (app.QuotaSnapshot, error)
}

type accountRefreshCapabilityResolver interface {
	ResolveModelSource(accounts.ProviderID, accounts.AccountKind) (app.ModelSource, error)
	ResolveQuotaReader(accounts.ProviderID, accounts.AccountKind) (app.QuotaReader, error)
}

type catalogAccountRefreshTrigger struct {
	coordinator accountRefreshCoordinator
	registry    accountRefreshCapabilityResolver
	models      *app.ModelServingProjectionUseCase
}

func (trigger *catalogAccountRefreshTrigger) AfterAccountSuccess(
	ctx context.Context,
	account accounts.Account,
) app.AccountReadinessOutcome {
	outcome := app.AccountModelsNotReady
	if trigger == nil || trigger.coordinator == nil || trigger.registry == nil ||
		trigger.models == nil || ctx == nil || account.Validate() != nil {
		return outcome
	}
	if _, err := trigger.registry.ResolveModelSource(
		account.ProviderID,
		account.Kind,
	); err == nil {
		snapshot, refreshErr := trigger.coordinator.RefreshAccountCatalog(ctx, account.ID)
		if isCompatibilityUpdateRequired(refreshErr) {
			return app.AccountCompatibilityUpdateRequired
		}
		if refreshErr == nil && snapshot.Validate() == nil {
			outcome = app.AccountCatalogReady
		}
	}
	if outcome != app.AccountCatalogReady {
		projection, projectionErr := trigger.models.Execute(ctx)
		if projectionErr == nil &&
			app.ModelServingProjectionHasServingAccount(projection, account) {
			outcome = app.AccountCatalogRefreshNeeded
		}
	}
	if _, err := trigger.registry.ResolveQuotaReader(
		account.ProviderID,
		account.Kind,
	); err == nil {
		if _, err := trigger.coordinator.RefreshAccountQuota(ctx, account.ID); isCompatibilityUpdateRequired(err) {
			return app.AccountCompatibilityUpdateRequired
		}
	}
	return outcome
}

func composeStateRepository(
	home string,
	registry *app.ProviderRegistry,
) (*state.Repository, error) {
	if registry == nil {
		return nil, commandError(codeAccountUnavailable)
	}
	paths, err := config.PathsForHome(home)
	if err != nil {
		return nil, commandError(codeAccountUnavailable)
	}
	target, err := localfs.NewEntryName(config.StateFileName)
	if err != nil {
		return nil, commandError(codeAccountUnavailable)
	}
	lock, err := localfs.NewEntryName(config.MutationLockFileName)
	if err != nil {
		return nil, commandError(codeAccountUnavailable)
	}
	filesystem, err := localfs.NewScopedEntry(paths.Root, target, lock)
	if err != nil {
		return nil, commandError(codeAccountUnavailable)
	}
	repository, err := state.NewRepository(filesystem, registry)
	if err != nil {
		return nil, commandError(codeAccountUnavailable)
	}
	return repository, nil
}
