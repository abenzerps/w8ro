package opencode

import (
	"context"
	"errors"
	"github.com/abenzerps/w8ro/internal/fsperm"
	"os"

	"github.com/abenzerps/w8ro/internal/app"
)

var _ app.PlatformModelListSynchronizer = (*platformPort)(nil)

func (port *platformPort) InspectModelList(ctx context.Context, coordinator app.PlatformCredentialCoordinator) (app.PlatformInspection, error) {
	if port == nil || ctx == nil || ctx.Err() != nil {
		return nil, failure("opencode_inspect_unavailable", contextCause(ctx))
	}
	ctx, _ = fsperm.ForOperation(ctx, uint32(os.Geteuid())) //nolint:gosec // The supported OS effective UID is nonnegative and fits the native uint32 UID.
	safe, err := port.connectionAdmission(ctx)
	if err != nil {
		var classified *app.PlatformError
		if errors.As(err, &classified) && (classified.Code() == "opencode_directory_unsafe" || classified.Code() == "opencode_apply_unavailable") {
			unsafe := unsafeConnectionInspection()
			unsafe.unsafeCode = classified.Code()
			unsafe.unsafeCause = err
			return unsafe, nil
		}
		return nil, failure("opencode_inspect_unavailable", err)
	}
	if !safe {
		return unsafeConnectionInspection(), nil
	}
	value, err := port.Inspect(ctx)
	if err != nil {
		return nil, err
	}
	inspected := value.(inspection)
	doc, source, err := port.readSource(ctx)
	defer doc.clear()
	if err != nil {
		return nil, configReadError("opencode_model_sync_unavailable", err)
	}
	if !source.equal(inspected.source) {
		return nil, failure("opencode_apply_stale", nil)
	}
	inspected.view.ModelList = app.PlatformModelListBlocked
	if source.conflict || source.unsafeDirectory {
		inspected.view.ConnectionIssue = app.PlatformIssueConfigInvalid
		return inspected, nil
	}
	inspected.view.ModelList = app.PlatformModelListNotConnected
	if !source.files[source.selected].identity.present {
		return inspected, nil
	}
	_, found, err := ownedMember(doc.roots[source.selected])
	if err != nil {
		inspected.view.ModelList = app.PlatformModelListBlocked
		return inspected, nil
	}
	if !found {
		return inspected, nil
	}
	inspected.view.ModelList = app.PlatformModelListBlocked
	inspected.view.EndpointVisibility = app.PlatformEndpointMisconfigured
	inspected.view.ConnectionIssue = app.PlatformIssueConfigInvalid
	structureOK, missing := port.connectionStructure(doc.raw[source.selected], doc.roots[source.selected])
	if !structureOK {
		return inspected, nil
	}
	inspected.view.ConnectionIssue = app.PlatformIssueKeyMissing
	if missing || coordinator == nil {
		return inspected, nil
	}
	_, keyErr := coordinator.WithGatewayKey(ctx, PlatformID,
		func(key *app.PlatformGatewayKey) error { return key.Validate() },
		func() (*app.PlatformGatewayKey, error) { return nil, failure("opencode_model_sync_blocked", nil) },
		func(key *app.PlatformGatewayKey, action app.PlatformCredentialAction) error {
			if action != app.PlatformCredentialReused {
				return failure("opencode_model_sync_blocked", nil)
			}
			return key.UseBytes(func(keyBytes []byte) error {
				owned, _, _ := ownedMember(doc.roots[source.selected])
				settings, _, _ := findUniqueMember(owned.value, "settings")
				actual, _ := stringMember(doc.raw[source.selected], settings.value, "apiKey")
				defer clear(actual)
				if !connectionKeysEqual(actual, keyBytes) {
					inspected.view.ConnectionIssue = app.PlatformIssueKeyMismatch
					return failure("opencode_model_sync_blocked", nil)
				}
				if source.files[source.selected].identity.mode.Perm() != 0o600 {
					inspected.view.ConnectionIssue = app.PlatformIssueConfigPermissions
					return failure("opencode_model_sync_blocked", nil)
				}
				inspected.view.ConnectionIssue = ""
				if !port.modelSyncHealthy(source, doc, keyBytes) {
					return failure("opencode_model_sync_blocked", nil)
				}
				inspected.view.EndpointVisibility = app.PlatformEndpointVisible
				inspected.view.ModelList = app.PlatformModelListUnavailable
				if !inspected.snapshot.Available || inspected.snapshot.ModelSyncUnavailable || !validModels(inspected.snapshot.Models) {
					return nil
				}
				inspected.view.ModelList = app.PlatformModelListPending
				if canonicalWithKey(doc.raw[source.selected], doc.roots[source.selected], keyBytes, inspected.snapshot.Models, port.baseURL) {
					inspected.view.EndpointVisibility = app.PlatformEndpointVisible
					inspected.view.ModelList = app.PlatformModelListCurrent
				}
				return nil
			})
		})
	if ctx.Err() != nil {
		return nil, failure("opencode_model_sync_unavailable", ctx.Err())
	}
	if keyErr != nil {
		inspected.view.ModelList = app.PlatformModelListBlocked
	}
	return inspected, nil
}

func (port *platformPort) SynchronizeModelList(ctx context.Context, coordinator app.PlatformCredentialCoordinator) (app.PlatformModelListStatus, error) {
	value, err := port.InspectModelList(ctx, coordinator)
	if err != nil {
		return app.PlatformModelListUnavailable, err
	}
	inspected := value.(inspection)
	status := inspected.view.ModelList
	if status == app.PlatformModelListBlocked {
		if inspected.unsafeCode == "opencode_directory_unsafe" {
			return status, failure("opencode_directory_unsafe", nil)
		}
		return status, failure("opencode_model_sync_blocked", nil)
	}
	if status != app.PlatformModelListPending {
		return status, nil
	}
	doc, source, err := port.readSource(ctx)
	defer doc.clear()
	if cause := ctx.Err(); cause != nil {
		return status, failure("opencode_apply_unavailable", cause)
	}
	if err != nil || !source.equal(inspected.source) {
		return status, failure("opencode_apply_stale", err)
	}
	if _, err := port.applyConnected(ctx, source, doc, inspected.snapshot.Models, coordinator, true); err != nil {
		return status, err
	}
	return app.PlatformModelListCurrent, nil
}
