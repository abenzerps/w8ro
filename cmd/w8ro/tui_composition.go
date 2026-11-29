package main

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/catalog"
	"github.com/abenzerps/w8ro/internal/config"
	"github.com/abenzerps/w8ro/internal/localfs"
	"github.com/abenzerps/w8ro/internal/providers"
	"github.com/abenzerps/w8ro/internal/tui"
	"github.com/abenzerps/w8ro/internal/version"
)

var errTUIFactUnavailable = errors.New("tui_fact_unavailable")

func runProductionTUI(input io.Reader, output io.Writer) error {
	header, cleanup := composeTUIHeader()
	defer cleanup()
	return tui.Run(input, output, header)
}

func composeTUIHeader() (tui.HeaderDependencies, func()) {
	return composeTUIHeaderForRoot("", nil, nil, "")
}

func composeTUIHeaderForRoot(
	home string,
	transport http.RoundTripper,
	serviceSource tuiServiceStatusSource,
	gatewayAddress string,
) (tui.HeaderDependencies, func()) {
	if home != "" {
		if gatewayAddress == "" {
			gatewayAddress = config.GatewayAddress()
		}
		serviceReader := tui.ServiceStatusReader(unavailableTUIServiceStatus{})
		serviceActions := tui.ServiceActionExecutor(unavailableTUIServiceActions{})
		if serviceSource != nil {
			serviceReader = tuiServiceStatusAdapter{source: serviceSource}
			if cmdSvc, ok := serviceSource.(serviceCommandService); ok {
				serviceActions = tuiServiceActionsAdapter{source: cmdSvc, home: home}
			}
		}

		stateRepo, err := composeStateRepository(home, composeProviderRegistry())
		if err != nil {
			return tui.HeaderDependencies{}, func() {}
		}

		apiKeysReader := tuiAPIKeysAdapter{stateSource: stateRepo}
		apiKeysActions := tuiAPIKeysAdapter{stateSource: stateRepo}
		activationAvailabilityReader := tuiActivationAvailabilityAdapter{
			stateSource: stateRepo,
			httpClient:  newTUIActivationAvailabilityClient(transport),
			address:     gatewayAddress,
		}

		accountsReader := tui.AccountsReader(unavailableTUIAccounts{})
		accountActions := tui.AccountActionExecutor(unavailableTUIAccountActions{})
		if accService, _, err := composeLocalAccountServiceForRoot(home, transport, gatewayAddress); err == nil && accService != nil {
			readiness := composeTUIAccountReadinessForRoot(home)
			accountsReader = tuiAccountsAdapter{source: accService, readiness: readiness,
				providerNames: tuiProviderDisplayNames(composeProviderRegistry().Descriptors())}
			accountActions = tuiAccountActionsAdapter{source: accService}
		}

		dependencies := tui.HeaderDependencies{
			Version:                   version.Product(),
			APIBaseURL:                "http://" + gatewayAddress + "/v1",
			Service:                   serviceReader,
			ServiceActions:            serviceActions,
			Availability:              unavailableTUIAvailability{},
			Quota:                     unavailableTUIQuota{},
			Models:                    unavailableTUIModels{},
			BulkActions:               unavailableTUIBulkActions{},
			Platforms:                 unavailableTUIPlatforms{},
			PlatformActions:           unavailableTUIPlatformActions{},
			Accounts:                  accountsReader,
			AccountActions:            accountActions,
			AccountSetup:              tuiAccountSetupAdapter{},
			SetupReadiness:            unavailableTUISetupReadiness{},
			RootOverview:              unavailableTUIRootOverview{},
			Diagnostics:               unavailableTUIDiagnostics{},
			Gateway:                   unavailableTUIGatewayStatus{},
			APIKeys:                   apiKeysReader,
			APIKeyActions:             apiKeysActions,
			ActivationAvailability:    activationAvailabilityReader,
			ClipboardWriter:           defaultTUIClipboardWriter,
			ClipboardNoFallbackNotice: defaultTUIClipboardNoFallbackNotice,
			About: tui.AboutFacts{
				Product:        "w8ro",
				Executable:     "w8ro",
				Version:        version.Product(),
				Revision:       version.Revision(),
				GatewayAddress: gatewayAddress,
				StateRoot:      "~/" + config.StateDirName,
				License:        "MIT",
				Disclaimer:     "Unsupported compatibility mode; upstream access may change or stop.",
			},
		}
		return dependencies, func() {}
	}

	home, _ = os.UserHomeDir()
	if gatewayAddress == "" {
		gatewayAddress = config.GatewayAddress()
	}
	serviceReader := tui.ServiceStatusReader(unavailableTUIServiceStatus{})
	serviceActions := tui.ServiceActionExecutor(unavailableTUIServiceActions{})
	if serviceSource != nil {
		serviceReader = tuiServiceStatusAdapter{source: serviceSource}
	} else if service, err := (productionServiceComposer{}).Compose(context.Background()); err == nil {
		serviceReader = tuiServiceStatusAdapter{source: service}
		serviceActions = tuiServiceActionsAdapter{source: service, home: home}
	}
	availability, cleanup := composeTUIAvailability(home, http.DefaultTransport, resolveBoundProfiles)
	quotaReader := tui.QuotaReader(unavailableTUIQuota{})
	quotaComposer := productionQuotaComposer{}
	if quotaService, err := quotaComposer.Compose(
		context.Background(),
	); err == nil {
		quotaReader = tuiQuotaAdapter{source: quotaService,
			providerNames: tuiProviderDisplayNames(composeProviderRegistry().Descriptors())}
	}
	modelsComposer := productionModelsComposer{}
	modelsReader := composeTUIModels(modelsComposer.Compose)
	modelsRefreshAvailable := tuiModelsRefreshCapabilityAvailable()
	bulkActions := tui.BulkActionExecutor(unavailableTUIBulkActions{
		buildUnavailable: !modelsRefreshAvailable,
	})
	if modelsRefreshAvailable {
		bulkActions = tuiBulkActionsAdapter{
			models:           modelsComposer,
			quota:            quotaComposer,
			refreshAvailable: true,
		}
	}
	platformsReader, platformActions := composeTUIPlatforms()
	accountsReader, accountActions, accountCleanup := composeTUIAccountsWithAvailability(
		context.Background(),
		productionAccountComposer{},
		composeTUIAccountReadiness(),
		modelsComposer,
		modelsRefreshAvailable,
		!modelsRefreshAvailable,
	)
	setupReadiness, rootOverview, setupCleanup := composeTUISetupReadiness(
		productionSetupComposer{},
	)
	diagnosticsReader := tui.DiagnosticsReader(unavailableTUIDiagnostics{})
	if doctor, err := app.NewDoctor(composeDoctorInspectorForHome(home)); err == nil {
		diagnosticsReader = tuiDiagnosticsAdapter{source: doctor}
	}
	gatewayReader := tui.GatewayStatusReader(unavailableTUIGatewayStatus{})
	if gatewayClient, err := newProductionGatewayStatusHTTPClient(); err == nil {
		gatewayReader = tuiGatewayStatusAdapter{source: gatewayClient}
	}

	apiKeysReader := tui.APIKeysReader(unavailableTUIAPIKeys{})
	apiKeysActions := tui.APIKeysActions(unavailableTUIAPIKeys{})
	activationAvailabilityReader := tui.ActivationAvailabilityReader(unavailableTUIActivationAvailability{})
	if stateRepo, err := composeStateRepository(home, composeProviderRegistry()); err == nil {
		apiKeysReader = tuiAPIKeysAdapter{stateSource: stateRepo}
		apiKeysActions = tuiAPIKeysAdapter{stateSource: stateRepo}
		activationAvailabilityReader = tuiActivationAvailabilityAdapter{
			stateSource: stateRepo,
			httpClient:  newTUIActivationAvailabilityClient(transport),
			address:     gatewayAddress,
		}
	}

	dependencies := tui.HeaderDependencies{
		Version:                   version.Product(),
		APIBaseURL:                config.GatewayBaseURL(),
		Service:                   serviceReader,
		ServiceActions:            serviceActions,
		Availability:              availability,
		Quota:                     quotaReader,
		Models:                    modelsReader,
		BulkActions:               bulkActions,
		Platforms:                 platformsReader,
		PlatformActions:           platformActions,
		Accounts:                  accountsReader,
		AccountActions:            accountActions,
		AccountSetup:              composeTUIAccountSetup(),
		SetupReadiness:            setupReadiness,
		RootOverview:              rootOverview,
		Diagnostics:               diagnosticsReader,
		Gateway:                   gatewayReader,
		APIKeys:                   apiKeysReader,
		APIKeyActions:             apiKeysActions,
		ActivationAvailability:    activationAvailabilityReader,
		ClipboardWriter:           defaultTUIClipboardWriter,
		ClipboardNoFallbackNotice: defaultTUIClipboardNoFallbackNotice,
		UpdateNotice:              composeTUIUpdateNotice(home),
		About: tui.AboutFacts{
			Product:        "w8ro",
			Executable:     "w8ro",
			Version:        version.Product(),
			Revision:       version.Revision(),
			GatewayAddress: gatewayAddress,
			StateRoot:      "~/" + config.StateDirName,
			License:        "MIT",
			Disclaimer:     "Unsupported compatibility mode; upstream access may change or stop.",
		},
	}
	return dependencies, func() {
		setupCleanup()
		accountCleanup()
		cleanup()
	}
}

func composeTUIModels(
	compose func(context.Context) (modelsCommandService, error),
) tui.ModelsReader {
	if compose == nil {
		return unavailableTUIModels{}
	}
	modelsService, err := compose(context.Background())
	if err != nil || modelsService == nil {
		return unavailableTUIModels{}
	}
	return tuiModelsAdapter{source: modelsService,
		providerNames: tuiProviderDisplayNames(composeProviderRegistry().Descriptors())}
}

func composeTUISetupReadiness(
	composer setupComposer,
) (tui.SetupReadinessReader, tui.RootOverviewReader, setupCleanup) {
	unavailable := tui.SetupReadinessReader(unavailableTUISetupReadiness{})
	noCleanup := setupCleanup(func() {})
	if composer == nil {
		return unavailable, unavailableTUIRootOverview{}, noCleanup
	}
	service, _, _, cleanup, err := composer.Compose(
		context.Background(),
		strings.NewReader(""),
		io.Discard,
	)
	if err != nil || service == nil || cleanup == nil {
		if cleanup != nil {
			cleanup()
		}
		return unavailable, unavailableTUIRootOverview{}, noCleanup
	}
	return tuiSetupReadinessAdapter{source: service}, tuiRootOverviewAdapter{source: service}, cleanup
}

func composeTUIPlatforms() (tui.PlatformsReader, tui.PlatformActionExecutor) {
	descriptors := composePlatformDescriptors()
	if len(descriptors) == 0 {
		return unavailableTUIPlatforms{}, unavailableTUIPlatformActions{}
	}
	ctx := context.Background()
	composer := productionPlatformComposer{}
	entries := make([]tuiPlatformEntry, 0, len(descriptors))
	for _, descriptor := range descriptors {
		if !validTUIPlatformDescriptor(descriptor) {
			return unavailableTUIPlatforms{}, unavailableTUIPlatformActions{}
		}
		unavailable := &tuiUnavailableRegisteredPlatformEntry{descriptor: descriptor}
		service, err := composer.ComposeForPlatform(ctx, descriptor.ID)
		if err != nil {
			entries = append(entries, unavailable)
			continue
		}
		composed, ok := service.(*composedPlatformService)
		if !ok || composed == nil || composed.service == nil ||
			composed.platformID != descriptor.ID ||
			composed.Descriptor().Validate() != nil {
			entries = append(entries, unavailable)
			continue
		}
		entries = append(entries, &tuiRegisteredPlatformEntry{
			source: composed,
		})
	}
	adapter := tuiPlatformsAdapter{entries: entries}
	return adapter, adapter
}

func composeTUIAvailability(
	home string,
	transport http.RoundTripper,
	resolveProfiles func() (*providers.BoundProfiles, bool),
) (tui.AvailabilityReader, func()) {
	fail := func(dispose func()) (tui.AvailabilityReader, func()) {
		if dispose != nil {
			dispose()
		}
		return unavailableTUIAvailability{}, func() {}
	}
	if home == "" || resolveProfiles == nil {
		return fail(nil)
	}
	profiles, present := resolveProfiles()
	if !present || profiles == nil || profiles.Validate() != nil {
		profiles.Dispose()
		return fail(nil)
	}
	defer profiles.Dispose()
	bridge := &credentialUseBridge{}
	assemblies, err := providers.Assemble(context.Background(), providers.AssemblyInputs{
		Home: home, Profiles: profiles, RoundTripper: transport,
		Entropy: rand.Reader, Clock: time.Now, CredentialUse: bridge,
	})
	if err != nil || !validProviderAssemblies(assemblies) {
		disposeProviderAssemblies(assemblies)
		return fail(nil)
	}
	dispose := func() { disposeProviderAssemblies(assemblies) }
	registry := validatedProviderRegistry(providerRegistrations(assemblies))
	if registry == nil {
		return fail(dispose)
	}
	stateRepository, err := composeStateRepository(home, registry)
	if err != nil {
		return fail(dispose)
	}
	paths, err := config.PathsForHome(home)
	if err != nil {
		return fail(dispose)
	}
	catalogName, err := localfs.NewEntryName(config.CatalogFileName)
	if err != nil {
		return fail(dispose)
	}
	lockName, err := localfs.NewEntryName(config.MutationLockFileName)
	if err != nil {
		return fail(dispose)
	}
	catalogEntry, err := localfs.NewScopedEntry(paths.Root, catalogName, lockName)
	if err != nil {
		return fail(dispose)
	}
	provenanceName, err := localfs.NewEntryName(config.CatalogProvenanceFileName)
	if err != nil {
		return fail(dispose)
	}
	provenanceEntry, err := localfs.NewScopedEntry(paths.Root, provenanceName, lockName)
	if err != nil {
		return fail(dispose)
	}
	catalogRepository := catalog.NewRepository(
		catalogEntry,
		provenanceEntry,
		app.NewStateRepositoryChecker(stateRepository),
	)
	models, err := app.NewModelServingProjectionUseCase(
		catalogRepository,
		stateRepository,
		registry,
	)
	if err != nil {
		return fail(dispose)
	}
	projection, err := app.NewAvailabilityProjection(
		models,
		registry,
	)
	if err != nil {
		return fail(dispose)
	}
	return projection, dispose
}
