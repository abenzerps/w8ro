package main

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
)

// This callback runs on the existing presentation lifecycle, after refresh.
// Adapter failures are isolated and re-evaluated on the next hourly cycle.
func gatewayModelListSynchronization(service *app.PlatformService, reporters ...func(app.PlatformDescriptor, app.PlatformModelListStatus, error)) func(context.Context) {
	return func(ctx context.Context) {
		for _, descriptor := range service.Descriptors() {
			if ctx.Err() != nil {
				return
			}
			if !descriptor.Supports(app.PlatformCapabilityStaticModelList) {
				continue
			}
			bounded, cancel := context.WithTimeout(ctx, 30*time.Second)
			status, err := service.SynchronizeModelList(bounded, descriptor.ID)
			cancel()
			if ctx.Err() == nil {
				for _, report := range reporters {
					if report != nil {
						report(descriptor, status, err)
					}
				}
			}
		}
	}
}

func (lifecycle *gatewayClientPresentationLifecycle) recordModelListResult(descriptor app.PlatformDescriptor, models app.PlatformModelListStatus, err error) {
	allowlist, allowErr := descriptor.SyncCodeAllowlist()
	if allowErr != nil {
		return
	}
	result := app.NewPlatformModelSyncStatus(models, err, lifecycle.now(), allowlist)
	if result.ValidateForPlatform(descriptor.ID, allowlist) != nil {
		return
	}
	lifecycle.modelListMu.Lock()
	defer lifecycle.modelListMu.Unlock()
	if _, registered := lifecycle.modelListResults[descriptor.ID]; registered {
		lifecycle.modelListResults[descriptor.ID] = result
	}
}

func (lifecycle *gatewayClientPresentationLifecycle) modelListResult(id string) (app.PlatformModelSyncStatus, bool) {
	lifecycle.modelListMu.RLock()
	defer lifecycle.modelListMu.RUnlock()
	result, found := lifecycle.modelListResults[id]
	return result, found
}

func logModelListWarning(logger *slog.Logger, descriptor app.PlatformDescriptor, status app.PlatformModelListStatus, err error) {
	if err == nil {
		return
	}
	if descriptor.Validate() != nil || status.Validate() != nil {
		return
	}
	allowlist, allowErr := descriptor.SyncCodeAllowlist()
	if allowErr != nil {
		allowlist = app.PlatformSyncCodeAllowlist{}
	}
	reason := app.PlatformCodeModelSyncUnavailable
	var typed *app.PlatformError
	if errors.As(err, &typed) && allowlist.Permits(typed.Code()) {
		reason = typed.Code()
	}
	// Never log err or its cause: child stderr, paths and config bytes are private.
	logger.Warn(
		"platform_model_sync_failed",
		slog.String("platform", descriptor.ID),
		slog.String("models", string(status)),
		slog.String("reason", string(reason)),
		slog.String("next", "w8ro platform status "+descriptor.ID),
	)
}
