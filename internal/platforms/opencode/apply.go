package opencode

import (
	"context"
	"encoding/hex"
	"io"
	"os"

	"github.com/abenzerps/w8ro/internal/app"
)

func fmtTempName(random []byte) string {
	return ".w8ro-opencode-" + hex.EncodeToString(random) + ".tmp"
}

func (port *platformPort) generateGatewayKey() (*app.PlatformGatewayKey, error) {
	if port == nil || port.entropy == nil {
		return nil, failure("opencode_apply_unavailable", nil)
	}
	raw := make([]byte, 32)
	defer clear(raw)
	if _, err := io.ReadFull(port.entropy, raw); err != nil {
		return nil, failure("opencode_apply_unavailable", err)
	}
	encoded := make([]byte, hex.EncodedLen(len(raw)))
	defer clear(encoded)
	hex.Encode(encoded, raw)
	key, err := app.NewPlatformGatewayKey(encoded)
	if err != nil {
		return nil, failure("opencode_apply_unavailable", err)
	}
	return key, nil
}

func (port *platformPort) Apply(ctx context.Context, value app.PlatformPlan, coordinator app.PlatformCredentialCoordinator) (app.PlatformApplyResult, error) {
	planned, ok := value.(plan)
	if port == nil || ctx == nil || ctx.Err() != nil || coordinator == nil || !ok || planned.source.directory != port.directory || planned.view.PlatformID != PlatformID {
		return app.PlatformApplyResult{}, failure("opencode_apply_invalid", contextCause(ctx))
	}
	doc, source, err := port.readSource(ctx)
	defer doc.clear()
	if cause := ctx.Err(); cause != nil {
		return app.PlatformApplyResult{}, failure("opencode_apply_unavailable", cause)
	}
	if err != nil || !source.equal(planned.source) {
		return app.PlatformApplyResult{}, configReadError("opencode_apply_stale", err)
	}
	if source.conflict {
		return app.PlatformApplyResult{}, failure("opencode_apply_invalid", nil)
	}
	if source.unsafeDirectory {
		return app.PlatformApplyResult{}, failure("opencode_apply_unavailable", errUnsafeDirectory)
	}
	switch planned.view.DesiredState {
	case app.PlatformDesiredConnected:
		if !validModels(planned.models) {
			return app.PlatformApplyResult{}, failure("opencode_apply_invalid", nil)
		}
		return port.applyConnected(ctx, source, doc, planned.models, coordinator, false)
	case app.PlatformDesiredDisconnected:
		return port.applyDisconnected(ctx, source, doc, coordinator)
	default:
		return app.PlatformApplyResult{}, failure("opencode_apply_invalid", nil)
	}
}

func (port *platformPort) applyConnected(ctx context.Context, source sourcePrecondition, doc sourceDocument, models []ModelDescriptor, coordinator app.PlatformCredentialCoordinator, automatic bool) (app.PlatformApplyResult, error) {
	status := app.PlatformApplyNoOp
	action, err := coordinator.WithGatewayKey(ctx, PlatformID,
		func(key *app.PlatformGatewayKey) error { return key.Validate() },
		func() (*app.PlatformGatewayKey, error) {
			if automatic {
				return nil, failure("opencode_model_sync_blocked", nil)
			}
			return port.generateGatewayKey()
		},
		func(key *app.PlatformGatewayKey, action app.PlatformCredentialAction) error {
			if action != app.PlatformCredentialReused && (automatic || action != app.PlatformCredentialGenerated) {
				return failure("opencode_apply_invalid", nil)
			}
			return key.UseBytes(func(keyBytes []byte) error {
				if err := port.checkSource(ctx, source); err != nil {
					return err
				}
				raw, root := doc.raw[source.selected], doc.roots[source.selected]
				if automatic && !port.modelSyncHealthy(source, doc, keyBytes) {
					return failure("opencode_model_sync_blocked", nil)
				}
				if root != nil && source.files[source.selected].identity.mode.Perm() == 0o600 && canonicalWithKey(raw, root, keyBytes, models, port.baseURL) {
					return nil
				}
				candidate, err := spliceConnected(raw, root, keyBytes, models, port.baseURL)
				if err != nil {
					return failure("opencode_apply_invalid", err)
				}
				defer clear(candidate)
				parsed, err := parseJSONC(candidate)
				if err != nil || !canonicalWithKey(candidate, parsed, keyBytes, models, port.baseURL) {
					return failure("opencode_apply_invalid", err)
				}
				if err := port.commitCandidate(ctx, source, candidate); err != nil {
					return err
				}
				status = app.PlatformApplyChanged
				return nil
			})
		})
	if err != nil {
		return app.PlatformApplyResult{}, err
	}
	if action != app.PlatformCredentialReused && action != app.PlatformCredentialGenerated {
		return app.PlatformApplyResult{}, failure("opencode_apply_invalid", nil)
	}
	if action == app.PlatformCredentialGenerated {
		status = app.PlatformApplyChanged
	}
	return app.PlatformApplyResult{PlatformID: PlatformID, Status: status, EndpointVisibility: app.PlatformEndpointVisible, CredentialAction: action}, nil
}

func (port *platformPort) applyDisconnected(ctx context.Context, source sourcePrecondition, doc sourceDocument, coordinator app.PlatformCredentialCoordinator) (app.PlatformApplyResult, error) {
	status := app.PlatformApplyNoOp
	// RemoveGatewayKeyAfter executes config mutation first, exactly as the
	// existing platform remove contract requires.
	action, err := coordinator.RemoveGatewayKeyAfter(ctx, PlatformID, func() error {
		if err := port.checkSource(ctx, source); err != nil {
			return err
		}
		raw, root := doc.raw[source.selected], doc.roots[source.selected]
		if root == nil {
			return nil
		}
		_, found, err := ownedMember(root)
		if err != nil {
			return failure("opencode_apply_invalid", err)
		}
		if !found {
			return nil
		}
		candidate, err := spliceDisconnected(raw, root)
		if err != nil {
			return failure("opencode_apply_invalid", err)
		}
		defer clear(candidate)
		parsed, err := parseJSONC(candidate)
		if err != nil {
			return failure("opencode_apply_invalid", err)
		}
		if _, found, err := ownedMember(parsed); err != nil || found {
			return failure("opencode_apply_invalid", err)
		}
		if err := port.commitCandidate(ctx, source, candidate); err != nil {
			return err
		}
		status = app.PlatformApplyChanged
		return nil
	})
	if err != nil {
		return app.PlatformApplyResult{}, err
	}
	if action != app.PlatformCredentialRemoved && action != app.PlatformCredentialUnchanged {
		return app.PlatformApplyResult{}, failure("opencode_apply_invalid", nil)
	}
	if action == app.PlatformCredentialRemoved {
		status = app.PlatformApplyChanged
	}
	return app.PlatformApplyResult{PlatformID: PlatformID, Status: status, EndpointVisibility: app.PlatformEndpointAbsent, CredentialAction: action}, nil
}

func (port *platformPort) modelSyncHealthy(source sourcePrecondition, doc sourceDocument, key []byte) bool {
	id := source.files[source.selected].identity
	if source.conflict || source.unsafeDirectory || !id.present || !id.mode.IsRegular() || id.mode.Perm() != 0o600 || id.uid != uint32(os.Geteuid()) { //nolint:gosec // The supported OS effective UID is nonnegative and fits the native uint32 UID.
		return false
	}
	owned, found, err := ownedMember(doc.roots[source.selected])
	if err != nil || !found {
		return false
	}
	oldKey, ok := port.retainedProviderKey(doc.raw[source.selected], owned.value)
	defer clear(oldKey)
	return ok && connectionKeysEqual(oldKey, key)
}
