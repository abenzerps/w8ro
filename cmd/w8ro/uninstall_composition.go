package main

import (
	"context"
	"os"
	"runtime"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/lifecycle"
	"github.com/abenzerps/w8ro/internal/platforms"
	w8runtime "github.com/abenzerps/w8ro/internal/runtime"
)

func productionUninstallComposition() uninstallComposition {
	home := os.Getenv("HOME")
	zdotdir, set := os.LookupEnv("ZDOTDIR")
	service := &installServiceComposition{}
	connections := &uninstallPlatformComposition{home: home}
	return uninstallComposition{
		remover: lifecycle.Uninstaller{Home: home, UID: os.Geteuid(), Platform: runtime.GOOS + "/" + runtime.GOARCH,
			PlatformAdmission: installPlatformAdmission,
			RemoveBoot:        platformBootRemoval(home),
			PathEnvironment:   lifecycle.PathEnvironment{ZDOTDIR: zdotdir, ZDOTDIRSet: set, ConfigHome: os.Getenv("XDG_CONFIG_HOME")},
			Engine:            lifecycle.Replacement{Service: service, Load: installServiceLoader(service), Probe: newInstallHealthProbe()},
			Platforms:         connections.inspect, Disconnect: connections.disconnect,
			RemoveService: func(ctx context.Context) (bool, error) {
				adapter, err := service.get()
				if err != nil {
					return false, err
				}
				result, err := adapter.Uninstall(ctx)
				return result.Outcome != w8runtime.OutcomeAlreadyUninstalled, err
			},
		}, snapshot: installOutputSnapshot, context: installSignalContext, terminal: openUninstallTerminal,
	}
}

type uninstallPlatformComposition struct {
	home       string
	service    *app.PlatformService
	repository app.StateRepository
}

func (composition *uninstallPlatformComposition) get() (*app.PlatformService, error) {
	if composition.service != nil && composition.repository != nil {
		return composition.service, nil
	}
	if composition.repository == nil {
		providers := composeProviderRegistry()
		if providers == nil {
			return nil, errPlatformComposition
		}
		repository, err := composeStateRepository(composition.home, providers)
		if err != nil {
			return nil, err
		}
		composition.repository = repository
	}
	if composition.service != nil {
		return composition.service, nil
	}
	// No model resolver or connection-health inspect participates in uninstall.
	registry, err := platforms.NewRegistry(composition.home)
	if err != nil {
		return nil, err
	}
	composition.service, err = app.NewPlatformService(registry, &statePlatformKeyCoordinator{repository: composition.repository})
	return composition.service, err
}

// keyPresence observes identities only. Key bytes never participate in planning.
func (composition *uninstallPlatformComposition) keyPresence(ctx context.Context) (map[string]bool, error) {
	snapshot, err := composition.repository.Load(ctx)
	defer disposeGatewayStateSnapshot(&snapshot)
	if err != nil {
		return nil, err
	}
	if err := snapshot.Validate(); err != nil {
		return nil, err
	}
	present := make(map[string]bool, len(snapshot.PlatformCredentials))
	for _, credential := range snapshot.PlatformCredentials {
		present[credential.PlatformID.String()] = true
	}
	return present, nil
}

func (composition *uninstallPlatformComposition) inspect(ctx context.Context) ([]lifecycle.UninstallPlatform, error) {
	service, err := composition.get()
	if err != nil {
		return nil, err
	}
	keys, err := composition.keyPresence(ctx)
	if err != nil {
		return nil, err
	}
	var result []lifecycle.UninstallPlatform
	for _, descriptor := range service.Descriptors() {
		platform := lifecycle.UninstallPlatform{ID: descriptor.ID, Name: descriptor.DisplayName}
		inspection, err := service.InspectConfiguration(ctx, descriptor.ID)
		if err != nil {
			platform.Unknown = true
		} else {
			view := inspection.View()
			platform.Connected = view.EndpointVisibility == app.PlatformEndpointVisible || keys[descriptor.ID]
			platform.Misconfigured = view.EndpointVisibility == app.PlatformEndpointMisconfigured
		}
		result = append(result, platform)
	}
	return result, ctx.Err()
}

func (composition *uninstallPlatformComposition) disconnect(ctx context.Context, id string) error {
	service, err := composition.get()
	if err != nil {
		return err
	}
	inspection, err := service.InspectConfiguration(ctx, id)
	if err != nil {
		return err
	}
	// Reinspection and the coordinator's fresh Load/generation precondition
	// recompute the removal under the caller's lifecycle lease.
	if inspection.View().EndpointVisibility == app.PlatformEndpointAbsent {
		_, err := (&statePlatformKeyCoordinator{repository: composition.repository}).RemoveGatewayKeyAfter(ctx, id, func() error { return nil })
		return err
	}
	plan, err := service.Plan(id, inspection, app.PlatformDesiredDisconnected)
	if err != nil {
		return err
	}
	_, err = service.Apply(ctx, id, plan)
	return err
}
