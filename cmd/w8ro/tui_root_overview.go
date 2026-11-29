package main

import (
	"context"

	"github.com/abenzerps/w8ro/internal/app"
	w8runtime "github.com/abenzerps/w8ro/internal/runtime"
	"github.com/abenzerps/w8ro/internal/tui"
)

type tuiRootOverviewAdapter struct {
	source setupCommandService
}

func evaluateSetupFromService(ctx context.Context, source setupCommandService) (tui.RootOverview, error) {
	var result tui.RootOverview
	if source == nil || ctx == nil || ctx.Err() != nil {
		return result, errTUIFactUnavailable
	}
	descriptors := source.PlatformDescriptors()
	if len(descriptors) == 0 {
		return result, errTUIFactUnavailable
	}
	seen := make(map[string]bool, len(descriptors))
	for _, descriptor := range descriptors {
		if descriptor.Validate() != nil || seen[descriptor.ID] {
			return tui.RootOverview{}, errTUIFactUnavailable
		}
		seen[descriptor.ID] = true
		result.Platforms = append(result.Platforms, tui.RootPlatform{DisplayName: descriptor.DisplayName})
	}
	result.PlatformsKnown = true
	if ctx.Err() != nil {
		return result, errTUIFactUnavailable
	}
	accountFacts, genericAPIKeys, readErr := source.ReadSetupState(ctx)
	if readErr != nil || ctx.Err() != nil {
		return result, errTUIFactUnavailable
	}
	connectedTools := 0
	for index, descriptor := range descriptors {
		if ctx.Err() != nil {
			return result, errTUIFactUnavailable
		}
		inspection, inspectErr := source.InspectPlatform(ctx, descriptor.ID)
		if inspectErr == nil {
			ready, blocked, readinessErr := setupPlatformReadiness(inspection)
			if readinessErr == nil && ready && !blocked {
				result.Platforms[index].Ready = true
				connectedTools++
			}
		}
	}
	if ctx.Err() != nil {
		return result, errTUIFactUnavailable
	}
	status, err := source.ServiceStatus(ctx)
	if err != nil || !validRuntimeStatus(status) || ctx.Err() != nil {
		return result, errTUIFactUnavailable
	}
	completion := app.EvaluateSetupCompletion(app.SetupCompletionInput{
		Accounts:       accountFacts,
		ServiceRunning: status == w8runtime.StatusInstalledLoadedRunning,
		ConnectedTools: connectedTools,
		GenericAPIKeys: genericAPIKeys,
	})
	result.AnyPlatformReady = connectedTools > 0
	result.HasGenericAPIKey = genericAPIKeys > 0
	result.Readiness = tui.SetupReadiness{
		AccountReady:  completion.AccountReady,
		PlatformReady: completion.ClientReady,
		ServiceReady:  completion.ServiceReady,
	}
	return result, nil
}

func (adapter tuiRootOverviewAdapter) ReadRootOverview(ctx context.Context) (tui.RootOverview, error) {
	return evaluateSetupFromService(ctx, adapter.source)
}

type unavailableTUIRootOverview struct{}

func (unavailableTUIRootOverview) ReadRootOverview(context.Context) (tui.RootOverview, error) {
	return tui.RootOverview{}, errTUIFactUnavailable
}
