package openclaw

import (
	"context"
	"errors"

	"github.com/abenzerps/w8ro/internal/app"
)

var _ app.PlatformModelListSynchronizer = (*platformPort)(nil)

// Health requires the canonical provider and model fields while the catalog
// determines the desired model list.
func (port *platformPort) modelSyncHealthy(raw []byte, root *json5Node, key []byte) bool {
	_, ok := ownedModelFactsWithKey(raw, root, key, port.baseURL)
	return ok
}

func (port *platformPort) modelListInspection(ctx context.Context, coordinator app.PlatformCredentialCoordinator) (inspection, error) {
	if port == nil || ctx == nil || ctx.Err() != nil {
		return inspection{}, failure("openclaw_inspect_unavailable", contextCause(ctx))
	}
	safe, err := port.connectionAdmission(ctx)
	if err != nil {
		var classified *app.PlatformError
		if errors.As(err, &classified) && classified.Code() == "openclaw_directory_unsafe" {
			unsafe := unsafeConnectionInspection()
			unsafe.unsafeCode = classified.Code()
			return unsafe, nil
		}
		return inspection{}, failure("openclaw_inspect_unavailable", nil)
	}
	if !safe {
		return unsafeConnectionInspection(), nil
	}
	value, err := port.Inspect(ctx)
	if err != nil {
		return inspection{}, err
	}
	inspected := value.(inspection)
	raw, source, err := readSource(ctx, port.configPath)
	if err != nil {
		return inspection{}, configReadError("openclaw_model_sync_unavailable", err)
	}
	defer clear(raw)
	if source != inspected.source {
		return inspection{}, failure("openclaw_apply_stale", nil)
	}
	inspected.view.ModelList = app.PlatformModelListNotConnected
	if source.presence == app.PlatformPresenceAbsent {
		return inspected, nil
	}
	root, err := parseJSON5(raw)
	if err != nil || validateOwnedPathUniqueness(root) != nil {
		return inspection{}, failure("openclaw_model_sync_blocked", nil)
	}
	_, found, err := ownedMember(root)
	if err != nil {
		return inspection{}, failure("openclaw_model_sync_blocked", nil)
	}
	if !found {
		return inspected, nil
	}
	inspected.view.ModelList = app.PlatformModelListBlocked
	inspected.view.EndpointVisibility = app.PlatformEndpointMisconfigured
	inspected.view.ConnectionIssue = app.PlatformIssueConfigInvalid
	structureOK, missing := port.connectionStructure(raw, root)
	if !structureOK {
		return inspected, nil
	}
	inspected.view.ConnectionIssue = app.PlatformIssueKeyMissing
	if missing || coordinator == nil {
		return inspected, nil
	}
	// WithGatewayKey's reuse branch is read-only. Reject generation so inspection
	// and automatic synchronization can never create/rotate durable credentials.
	_, keyErr := coordinator.WithGatewayKey(ctx, PlatformID,
		func(key *app.PlatformGatewayKey) error { return key.Validate() },
		func() (*app.PlatformGatewayKey, error) { return nil, failure("openclaw_model_sync_blocked", nil) },
		func(key *app.PlatformGatewayKey, action app.PlatformCredentialAction) error {
			if action != app.PlatformCredentialReused {
				return failure("openclaw_model_sync_blocked", nil)
			}
			return key.UseBytes(func(keyBytes []byte) error {
				owned, _, _ := ownedMember(root)
				actual, _ := objectString(raw, owned.value, "apiKey")
				defer clear(actual)
				if !connectionKeysEqual(actual, keyBytes) {
					inspected.view.ConnectionIssue = app.PlatformIssueKeyMismatch
					return failure("openclaw_model_sync_blocked", nil)
				}
				if source.file.mode.Perm() != 0o600 {
					inspected.view.ConnectionIssue = app.PlatformIssueConfigPermissions
					return failure("openclaw_model_sync_blocked", nil)
				}
				inspected.view.ConnectionIssue = ""
				if !port.modelSyncHealthy(raw, root, keyBytes) {
					return failure("openclaw_model_sync_blocked", nil)
				}
				// A healthy retained endpoint remains visible independently of whether
				// the catalog currently permits automatic synchronization.
				inspected.view.EndpointVisibility = app.PlatformEndpointVisible
				if port.runtime != nil {
					if _, err := port.runtime.load(ctx); err != nil {
						inspected.view.ModelList = app.PlatformModelListActionRequired
						inspected.view.ModelListReason = "openclaw_cli_unavailable"
						return nil
					}
				}
				inspected.view.ModelList = app.PlatformModelListUnavailable
				if !inspected.snapshot.Available || inspected.snapshot.ModelSyncUnavailable || len(inspected.snapshot.Models) == 0 {
					return nil
				}
				// The resolver supplies the same presentation order used by manual repair.
				desired := append([]ModelDescriptor(nil), inspected.snapshot.Models...)
				seen := make(map[string]bool)
				for _, m := range desired {
					if m.ID == "" || m.Name == "" || seen[m.ID] || m.validateLimits() != nil {
						return nil
					}
					seen[m.ID] = true
				}
				inspected.view.ModelList = app.PlatformModelListPending
				if ownedCanonicalWithKey(raw, root, keyBytes, desired, port.baseURL) {
					inspected.view.ModelList = app.PlatformModelListCurrent
					inspected.view.EndpointVisibility = app.PlatformEndpointVisible
				}
				return nil
			})
		})
	if ctx.Err() != nil {
		return inspection{}, failure("openclaw_model_sync_unavailable", nil)
	}
	if keyErr != nil {
		inspected.view.ModelList = app.PlatformModelListBlocked
	}
	return inspected, nil
}

func (port *platformPort) InspectModelList(ctx context.Context, coordinator app.PlatformCredentialCoordinator) (app.PlatformInspection, error) {
	return port.modelListInspection(ctx, coordinator)
}

func (port *platformPort) SynchronizeModelList(ctx context.Context, coordinator app.PlatformCredentialCoordinator) (app.PlatformModelListStatus, error) {
	inspected, err := port.modelListInspection(ctx, coordinator)
	if err != nil {
		return app.PlatformModelListUnavailable, err
	}
	status := inspected.view.ModelList
	if status == app.PlatformModelListActionRequired {
		return status, failure("openclaw_cli_unavailable", nil)
	}
	if status == app.PlatformModelListBlocked {
		if inspected.unsafeCode == "openclaw_directory_unsafe" {
			return status, failure("openclaw_directory_unsafe", nil)
		}
		return status, failure("openclaw_model_sync_blocked", nil)
	}
	if status != app.PlatformModelListPending {
		return status, nil
	}
	raw, source, err := readSource(ctx, port.configPath)
	if err != nil || source != inspected.source {
		return app.PlatformModelListPending, failure("openclaw_apply_stale", nil)
	}
	defer clear(raw)
	root, err := parseJSON5(raw)
	if err != nil || validateOwnedPathUniqueness(root) != nil {
		return app.PlatformModelListBlocked, failure("openclaw_model_sync_blocked", nil)
	}
	desired := append([]ModelDescriptor(nil), inspected.snapshot.Models...)
	_, err = port.applyConnectedWithPolicy(ctx, source, raw, root, desired, coordinator, true)
	if err != nil {
		var typed *app.PlatformError
		if errors.As(err, &typed) && typed.Code() == "openclaw_cli_unavailable" {
			return app.PlatformModelListActionRequired, err
		}
		return app.PlatformModelListPending, err
	}
	return app.PlatformModelListCurrent, nil
}
