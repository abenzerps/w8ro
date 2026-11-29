package hermes

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"

	"golang.org/x/sys/unix"

	"github.com/abenzerps/w8ro/internal/app"
)

const generatedKeyEntropyBytes = 32

type ApplyStatus string

const (
	ApplyChanged ApplyStatus = "changed"
	ApplyNoOp    ApplyStatus = "no_op"
)

type PlatformKeyAction string

const (
	PlatformKeyReused    PlatformKeyAction = "reused"
	PlatformKeyGenerated PlatformKeyAction = "generated"
	PlatformKeyRemoved   PlatformKeyAction = "removed"
	PlatformKeyUnchanged PlatformKeyAction = "unchanged"
)

type ApplyResult struct {
	Status             ApplyStatus
	EndpointVisibility EndpointVisibility
	PlatformKeyAction  PlatformKeyAction
}

// PlatformKeyCoordinator owns the durable platform-key transaction and its
// participation in the process-wide mutation lock. Implementations call
// validate before deciding whether an existing key can be reused, call
// generate only for a missing or invalid key, and invoke apply with a
// caller-owned key value. RemoveGatewayKeyAfter must invoke remove and observe
// its successful read-back before deleting the durable key record.
type PlatformKeyCoordinator interface {
	WithGatewayKey(
		ctx context.Context,
		platformID string,
		validate func(*app.PlatformGatewayKey) error,
		generate func() (*app.PlatformGatewayKey, error),
		apply func(*app.PlatformGatewayKey, PlatformKeyAction) error,
	) (PlatformKeyAction, error)
	RemoveGatewayKeyAfter(
		ctx context.Context,
		platformID string,
		remove func() error,
	) (PlatformKeyAction, error)
}

type applyDocument struct {
	path   string
	format configFormat
	raw    []byte
	root   *configNode
}

func (adapter *Adapter) Apply(
	ctx context.Context,
	plan Plan,
	coordinator PlatformKeyCoordinator,
) (ApplyResult, error) {
	if adapter == nil || !validHome(adapter.home) || ctx == nil ||
		nilInterface(coordinator) || !adapter.validApplyPlan(plan) {
		return ApplyResult{}, inspectError(CodeApplyInvalid)
	}
	if err := ctx.Err(); err != nil {
		return ApplyResult{}, err
	}

	adapter.applyMu.Lock()
	defer adapter.applyMu.Unlock()

	if err := adapter.checkConfigParents(ctx); err != nil {
		return ApplyResult{}, err
	}

	if _, err := adapter.admitApplyHome(ctx, plan); err != nil {
		return ApplyResult{}, mapPrevalidationApplyError(err)
	}

	current, err := adapter.currentSource(ctx)
	if err != nil {
		return ApplyResult{}, mapApplyError(err, CodeApplyUnavailable)
	}
	if plan.ClassifySource(current) != SourceCurrent {
		return ApplyResult{}, inspectError(CodeApplyStale)
	}
	if adapter.beforePrevalidation != nil {
		adapter.beforePrevalidation()
	}
	if err := adapter.prevalidateApplySource(ctx, plan); err != nil {
		return ApplyResult{}, mapPrevalidationApplyError(err)
	}

	switch plan.DesiredState {
	case DesiredConnected:
		return adapter.applyConnected(ctx, plan, coordinator)
	case DesiredDisconnected:
		return adapter.applyDisconnected(ctx, plan, coordinator)
	default:
		return ApplyResult{}, inspectError(CodeApplyInvalid)
	}
}

func (adapter *Adapter) applyConnected(
	ctx context.Context,
	plan Plan,
	coordinator PlatformKeyCoordinator,
) (ApplyResult, error) {
	status := ApplyNoOp
	action, err := coordinator.WithGatewayKey(
		ctx,
		PlatformID,
		validateConfigKey,
		adapter.generateGatewayKey,
		func(key *app.PlatformGatewayKey, keyAction PlatformKeyAction) error {
			if keyAction != PlatformKeyReused && keyAction != PlatformKeyGenerated {
				return inspectError(CodeApplyInvalid)
			}
			materialChanged := (keyAction == PlatformKeyGenerated)
			changed, err := adapter.reconcileConnected(ctx, plan, key, materialChanged)
			if changed {
				status = ApplyChanged
			}
			return err
		},
	)
	if err != nil {
		return ApplyResult{}, mapApplyError(err, CodeApplyUnavailable)
	}
	if action != PlatformKeyReused && action != PlatformKeyGenerated {
		return ApplyResult{}, inspectError(CodeApplyInvalid)
	}
	if status == ApplyNoOp && action == PlatformKeyGenerated {
		status = ApplyChanged
	}
	verifyCtx := ctx
	if status == ApplyChanged {
		verifyCtx = context.WithoutCancel(ctx)
	}
	if _, err := validateApplyDirectory(verifyCtx, filepath.Join(adapter.home, ".hermes"), adapter.lstat); err != nil {
		if status == ApplyChanged {
			return ApplyResult{}, inspectError(CodeApplyUncertain)
		}
		return ApplyResult{}, mapApplyError(err, CodeApplyUnavailable)
	}
	return ApplyResult{
		Status:             status,
		EndpointVisibility: EndpointVisible,
		PlatformKeyAction:  action,
	}, nil
}

func (adapter *Adapter) applyDisconnected(
	ctx context.Context,
	plan Plan,
	coordinator PlatformKeyCoordinator,
) (ApplyResult, error) {
	status := ApplyNoOp
	var callbackErr error
	var callbackDone bool
	action, err := coordinator.RemoveGatewayKeyAfter(
		ctx,
		PlatformID,
		func() error {
			changed, err := adapter.reconcileDisconnected(ctx, plan)
			if err != nil {
				callbackErr = err
				return err
			}
			if changed {
				status = ApplyChanged
			}
			callbackDone = true
			return nil
		},
	)
	if callbackErr != nil {
		return ApplyResult{}, mapApplyError(callbackErr, CodeApplyUnavailable)
	}
	if err != nil {
		if callbackDone {
			return ApplyResult{}, inspectError(CodeApplyUncertain)
		}
		return ApplyResult{}, mapApplyError(err, CodeApplyUnavailable)
	}
	if action != PlatformKeyRemoved && action != PlatformKeyUnchanged {
		return ApplyResult{}, inspectError(CodeApplyInvalid)
	}
	if status == ApplyNoOp && action == PlatformKeyRemoved {
		status = ApplyChanged
	}
	return ApplyResult{
		Status:             status,
		EndpointVisibility: EndpointAbsent,
		PlatformKeyAction:  action,
	}, nil
}

func (adapter *Adapter) reconcileConnected(
	ctx context.Context,
	plan Plan,
	key *app.PlatformGatewayKey,
	materialChanged bool,
) (bool, error) {
	if err := validateConfigKey(key); err != nil {
		return false, err
	}
	if !plan.Source.Dual {
		return adapter.reconcileConnectedSingle(ctx, plan, key, materialChanged)
	}
	return adapter.reconcileConnectedDual(ctx, plan, key, materialChanged)
}

func (adapter *Adapter) reconcileConnectedSingle(
	ctx context.Context,
	plan Plan,
	key *app.PlatformGatewayKey,
	materialChanged bool,
) (bool, error) {
	document, err := adapter.loadApplyDocumentForPath(ctx, plan.Source.ConfigPath, plan.Source.Presence, plan.Source.RawSHA256)
	if err != nil {
		if materialChanged {
			return false, inspectError(CodeApplyPartialMutation)
		}
		return false, err
	}
	defer document.dispose()

	if err := rejectLegacyOwnedEndpoint(document.root); err != nil {
		if materialChanged {
			return false, inspectError(CodeApplyPartialMutation)
		}
		return false, err
	}
	providersForCheck, err := providersNodeForEquality(document.root)
	if err != nil {
		if materialChanged {
			return false, inspectError(CodeApplyPartialMutation)
		}
		return false, err
	}

	correct := false
	err = key.UseBytes(func(value []byte) error {
		correct = canonicalProviderEqual(providersForCheck, value)
		return nil
	})
	if err != nil {
		return false, inspectError(CodeApplyUnavailable)
	}
	if correct && !plan.makeConfigPrivate() {
		return false, adapter.verifyCurrent(ctx, EndpointVisible, materialChanged)
	}

	var candidate []byte
	if document.format == configYAML {
		candidate, err = spliceYAMLConnect(document.root, document.raw, key)
		if err != nil {
			if materialChanged {
				return false, inspectError(CodeApplyPartialMutation)
			}
			return false, err
		}
	} else {
		providers, mutErr := mutableProviders(document.root)
		if mutErr != nil {
			if materialChanged {
				return false, inspectError(CodeApplyPartialMutation)
			}
			return false, mutErr
		}
		err = key.UseBytes(func(value []byte) error {
			setMappingEntry(providers, CustomEndpointName, canonicalProviderNode(value))
			return nil
		})
		if err != nil {
			return false, inspectError(CodeApplyUnavailable)
		}
		candidate, err = encodeApplyDocument(document.format, document.root)
		if err != nil {
			if materialChanged {
				return false, inspectError(CodeApplyPartialMutation)
			}
			return false, err
		}
	}
	defer clear(candidate)
	if bytes.Equal(candidate, document.raw) && !plan.makeConfigPrivate() {
		return false, adapter.verifyCurrent(ctx, EndpointVisible, materialChanged)
	}
	if err := adapter.commitApplyDocumentExact(ctx, plan.Source, document.path, candidate, materialChanged); err != nil {
		return false, err
	}
	if err := adapter.verifyMutatedTarget(context.WithoutCancel(ctx), document.path, candidate); err != nil {
		return false, err
	}
	return true, adapter.verifyCurrent(ctx, EndpointVisible, true)
}

func (adapter *Adapter) reconcileConnectedDual(
	ctx context.Context,
	plan Plan,
	key *app.PlatformGatewayKey,
	materialChanged bool,
) (bool, error) {
	configDir := filepath.Join(adapter.home, ".hermes")
	yamlPath := filepath.Join(configDir, "config.yaml")
	jsonPath := filepath.Join(configDir, "config.json")

	yamlDoc, err := adapter.loadApplyDocumentForPath(ctx, yamlPath, PresencePresent, plan.Source.RawSHA256)
	if err != nil {
		if materialChanged {
			return false, inspectError(CodeApplyPartialMutation)
		}
		return false, err
	}
	defer yamlDoc.dispose()

	jsonDoc, err := adapter.loadApplyDocumentForPath(ctx, jsonPath, PresencePresent, plan.Source.SecondaryRawSHA256)
	if err != nil {
		if materialChanged {
			return false, inspectError(CodeApplyPartialMutation)
		}
		return false, err
	}
	defer jsonDoc.dispose()

	if err := rejectLegacyOwnedEndpoint(yamlDoc.root); err != nil {
		if materialChanged {
			return false, inspectError(CodeApplyPartialMutation)
		}
		return false, err
	}
	if err := rejectLegacyOwnedEndpoint(jsonDoc.root); err != nil {
		if materialChanged {
			return false, inspectError(CodeApplyPartialMutation)
		}
		return false, err
	}

	yamlProviders, err := providersNodeForEquality(yamlDoc.root)
	if err != nil {
		if materialChanged {
			return false, inspectError(CodeApplyPartialMutation)
		}
		return false, err
	}
	yamlMatches := false
	err = key.UseBytes(func(value []byte) error {
		yamlMatches = canonicalProviderEqual(yamlProviders, value)
		return nil
	})
	if err != nil {
		return false, inspectError(CodeApplyUnavailable)
	}

	var candidateYAML []byte
	yamlChanged := false
	if !yamlMatches {
		candidateYAML, err = spliceYAMLConnect(yamlDoc.root, yamlDoc.raw, key)
		if err != nil {
			if materialChanged {
				return false, inspectError(CodeApplyPartialMutation)
			}
			return false, err
		}
		yamlChanged = !bytes.Equal(candidateYAML, yamlDoc.raw)
	} else {
		candidateYAML = bytes.Clone(yamlDoc.raw)
	}
	yamlChanged = yamlChanged || plan.Source.files[0].mode.Perm() != 0o600
	defer clear(candidateYAML)

	jsonProviders, err := providersNodeForEquality(jsonDoc.root)
	if err != nil {
		if materialChanged {
			return false, inspectError(CodeApplyPartialMutation)
		}
		return false, err
	}
	jsonMatches := false
	err = key.UseBytes(func(value []byte) error {
		jsonMatches = canonicalProviderEqual(jsonProviders, value)
		return nil
	})
	if err != nil {
		return false, inspectError(CodeApplyUnavailable)
	}

	var candidateJSON []byte
	jsonChanged := false
	if !jsonMatches {
		mutProviders, mutErr := mutableProviders(jsonDoc.root)
		if mutErr != nil {
			if materialChanged {
				return false, inspectError(CodeApplyPartialMutation)
			}
			return false, mutErr
		}
		err = key.UseBytes(func(value []byte) error {
			setMappingEntry(mutProviders, CustomEndpointName, canonicalProviderNode(value))
			return nil
		})
		if err != nil {
			return false, inspectError(CodeApplyUnavailable)
		}
		candidateJSON, err = encodeApplyDocument(configJSON, jsonDoc.root)
		if err != nil {
			if materialChanged {
				return false, inspectError(CodeApplyPartialMutation)
			}
			return false, err
		}
		jsonChanged = !bytes.Equal(candidateJSON, jsonDoc.raw)
	} else {
		candidateJSON = bytes.Clone(jsonDoc.raw)
	}
	jsonChanged = jsonChanged || plan.Source.files[1].mode.Perm() != 0o600
	defer clear(candidateJSON)

	if !yamlChanged && !jsonChanged {
		return false, adapter.verifyCurrent(ctx, EndpointVisible, materialChanged)
	}
	if yamlChanged && !jsonChanged {
		if err := adapter.commitApplyDocumentExact(ctx, plan.Source, yamlPath, candidateYAML, materialChanged); err != nil {
			return false, err
		}
		if err := adapter.verifyMutatedTarget(context.WithoutCancel(ctx), yamlPath, candidateYAML); err != nil {
			return false, err
		}
		return true, adapter.verifyCurrent(ctx, EndpointVisible, true)
	}
	if !yamlChanged && jsonChanged {
		if err := adapter.commitApplyDocumentExact(ctx, plan.Source, jsonPath, candidateJSON, materialChanged); err != nil {
			return false, err
		}
		if err := adapter.verifyMutatedTarget(context.WithoutCancel(ctx), jsonPath, candidateJSON); err != nil {
			return false, err
		}
		return true, adapter.verifyCurrent(ctx, EndpointVisible, true)
	}

	return adapter.commitDualApply(
		ctx,
		plan.Source,
		yamlPath, candidateYAML,
		jsonPath, candidateJSON,
		materialChanged,
		EndpointVisible,
	)
}

func (adapter *Adapter) reconcileDisconnected(
	ctx context.Context,
	plan Plan,
) (bool, error) {
	if plan.Source.Presence == PresenceAbsent {
		return false, adapter.verifyCurrent(ctx, EndpointAbsent, false)
	}
	if !plan.Source.Dual {
		return adapter.reconcileDisconnectedSingle(ctx, plan)
	}
	return adapter.reconcileDisconnectedDual(ctx, plan)
}

func (adapter *Adapter) reconcileDisconnectedSingle(
	ctx context.Context,
	plan Plan,
) (bool, error) {
	document, err := adapter.loadApplyDocumentForPath(ctx, plan.Source.ConfigPath, plan.Source.Presence, plan.Source.RawSHA256)
	if err != nil {
		return false, err
	}
	defer document.dispose()

	providers, exists := document.root.get("providers")
	if !exists || providers.kind == nodeNull {
		if legacyOwnedEndpoint(document.root) {
			return false, inspectError(CodeApplyUnsupported)
		}
		return false, adapter.verifyCurrent(ctx, EndpointAbsent, false)
	}
	if providers.kind != nodeMapping {
		return false, inspectError(CodeApplyUnsupported)
	}
	if _, found := providers.get(CustomEndpointName); !found {
		if legacyOwnedEndpoint(document.root) {
			return false, inspectError(CodeApplyUnsupported)
		}
		return false, adapter.verifyCurrent(ctx, EndpointAbsent, false)
	}

	var candidate []byte
	if document.format == configYAML {
		candidate, err = spliceYAMLDisconnect(document.raw, document.root)
		if err != nil {
			return false, err
		}
	} else {
		removeMappingEntry(providers, CustomEndpointName)
		candidate, err = encodeApplyDocument(document.format, document.root)
		if err != nil {
			return false, err
		}
	}
	defer clear(candidate)
	if bytes.Equal(candidate, document.raw) && !plan.makeConfigPrivate() {
		return false, adapter.verifyCurrent(ctx, EndpointAbsent, false)
	}
	if err := adapter.commitApplyDocument(ctx, plan.Source, document.path, candidate); err != nil {
		return false, err
	}
	if err := adapter.verifyMutatedTarget(context.WithoutCancel(ctx), document.path, candidate); err != nil {
		return false, err
	}
	return true, adapter.verifyCurrent(ctx, EndpointAbsent, true)
}

func (adapter *Adapter) reconcileDisconnectedDual(
	ctx context.Context,
	plan Plan,
) (bool, error) {
	configDir := filepath.Join(adapter.home, ".hermes")
	yamlPath := filepath.Join(configDir, "config.yaml")
	jsonPath := filepath.Join(configDir, "config.json")

	yamlDoc, err := adapter.loadApplyDocumentForPath(ctx, yamlPath, PresencePresent, plan.Source.RawSHA256)
	if err != nil {
		return false, err
	}
	defer yamlDoc.dispose()

	jsonDoc, err := adapter.loadApplyDocumentForPath(ctx, jsonPath, PresencePresent, plan.Source.SecondaryRawSHA256)
	if err != nil {
		return false, err
	}
	defer jsonDoc.dispose()

	if legacyOwnedEndpoint(yamlDoc.root) || legacyOwnedEndpoint(jsonDoc.root) {
		return false, inspectError(CodeApplyUnsupported)
	}

	var candidateYAML []byte
	yamlChanged := false
	if hasOwnedMappingEntry(yamlDoc.root) {
		candidateYAML, err = spliceYAMLDisconnect(yamlDoc.raw, yamlDoc.root)
		if err != nil {
			return false, err
		}
		yamlChanged = !bytes.Equal(candidateYAML, yamlDoc.raw)
	} else {
		candidateYAML = bytes.Clone(yamlDoc.raw)
	}
	yamlChanged = yamlChanged || plan.makeConfigPrivate() && plan.Source.files[0].mode.Perm() != 0o600
	defer clear(candidateYAML)

	var candidateJSON []byte
	jsonChanged := false
	if hasOwnedMappingEntry(jsonDoc.root) {
		providers, ok := jsonDoc.root.get("providers")
		if !ok || providers == nil || providers.kind != nodeMapping {
			return false, inspectError(CodeApplyUnsupported)
		}
		removeMappingEntry(providers, CustomEndpointName)
		candidateJSON, err = encodeApplyDocument(configJSON, jsonDoc.root)
		if err != nil {
			return false, err
		}
		jsonChanged = !bytes.Equal(candidateJSON, jsonDoc.raw)
	} else {
		candidateJSON = bytes.Clone(jsonDoc.raw)
	}
	jsonChanged = jsonChanged || plan.makeConfigPrivate() && plan.Source.files[1].mode.Perm() != 0o600
	defer clear(candidateJSON)

	if !yamlChanged && !jsonChanged {
		return false, adapter.verifyCurrent(ctx, EndpointAbsent, false)
	}
	if yamlChanged && !jsonChanged {
		if err := adapter.commitApplyDocumentExact(ctx, plan.Source, yamlPath, candidateYAML, false); err != nil {
			return false, err
		}
		if err := adapter.verifyMutatedTarget(context.WithoutCancel(ctx), yamlPath, candidateYAML); err != nil {
			return false, err
		}
		return true, adapter.verifyCurrent(ctx, EndpointAbsent, true)
	}
	if !yamlChanged && jsonChanged {
		if err := adapter.commitApplyDocumentExact(ctx, plan.Source, jsonPath, candidateJSON, false); err != nil {
			return false, err
		}
		if err := adapter.verifyMutatedTarget(context.WithoutCancel(ctx), jsonPath, candidateJSON); err != nil {
			return false, err
		}
		return true, adapter.verifyCurrent(ctx, EndpointAbsent, true)
	}

	return adapter.commitDualApply(
		ctx,
		plan.Source,
		yamlPath, candidateYAML,
		jsonPath, candidateJSON,
		false,
		EndpointAbsent,
	)
}

func hasOwnedMappingEntry(root *configNode) bool {
	if root == nil || root.kind != nodeMapping {
		return false
	}
	providers, exists := root.get("providers")
	if !exists || providers == nil || providers.kind != nodeMapping {
		return false
	}
	_, found := providers.get(CustomEndpointName)
	return found
}

func (adapter *Adapter) commitApplyDocumentExact(
	ctx context.Context,
	source SourcePrecondition,
	path string,
	candidate []byte,
	materialChanged bool,
) error {
	err := adapter.commitApplyDocument(ctx, source, path, candidate)
	if err != nil {
		if isCode(err, CodeApplyUncertain) {
			return err
		}
		if materialChanged {
			return inspectError(CodeApplyPartialMutation)
		}
		return err
	}
	return nil
}

func (adapter *Adapter) commitDualApply(
	ctx context.Context,
	source SourcePrecondition,
	yamlPath string, candidateYAML []byte,
	jsonPath string, candidateJSON []byte,
	materialChanged bool,
	wantVisibility EndpointVisibility,
) (bool, error) {
	if ctx == nil {
		return false, inspectError(CodeApplyInvalid)
	}
	if err := ctx.Err(); err != nil {
		if materialChanged {
			return false, inspectError(CodeApplyPartialMutation)
		}
		return false, err
	}
	configDir := filepath.Dir(yamlPath)
	dirDev, err := validateApplyDirectory(ctx, configDir, adapter.lstat)
	if err != nil {
		if materialChanged {
			return false, inspectError(CodeApplyPartialMutation)
		}
		return false, mapApplyError(err, CodeApplyUnavailable)
	}
	if err := validateReplacementSource(yamlPath, PresencePresent, dirDev, adapter.lstat); err != nil {
		if materialChanged {
			return false, inspectError(CodeApplyPartialMutation)
		}
		return false, mapApplyError(err, CodeApplyUnavailable)
	}
	if err := validateReplacementSource(jsonPath, PresencePresent, dirDev, adapter.lstat); err != nil {
		if materialChanged {
			return false, inspectError(CodeApplyPartialMutation)
		}
		return false, mapApplyError(err, CodeApplyUnavailable)
	}
	pinnedDir, err := openPinnedApplyDirectory(configDir, dirDev)
	if err != nil {
		if materialChanged {
			return false, inspectError(CodeApplyPartialMutation)
		}
		return false, mapApplyError(err, CodeApplyUnavailable)
	}
	defer pinnedDir.close()

	// 1. Stage temp files
	tempYAMLFile, tempYAML, err := openStagedTemp(pinnedDir, configDir, ".w8ro-config-yaml-")
	if err != nil {
		if materialChanged {
			return false, inspectError(CodeApplyPartialMutation)
		}
		return false, err
	}
	defer tempYAML.cleanup()

	tempJSONFile, tempJSON, err := openStagedTemp(pinnedDir, configDir, ".w8ro-config-json-")
	if err != nil {
		if materialChanged {
			return false, inspectError(CodeApplyPartialMutation)
		}
		return false, err
	}
	defer tempJSON.cleanup()

	if err := validateOpenTemp(tempYAMLFile, pinnedDir.device); err != nil {
		if materialChanged {
			return false, inspectError(CodeApplyPartialMutation)
		}
		return false, err
	}
	if err := validateOpenTemp(tempJSONFile, pinnedDir.device); err != nil {
		if materialChanged {
			return false, inspectError(CodeApplyPartialMutation)
		}
		return false, err
	}

	if err := writeFull(tempYAMLFile, candidateYAML); err != nil {
		if materialChanged {
			return false, inspectError(CodeApplyPartialMutation)
		}
		return false, inspectError(CodeApplyUnavailable)
	}
	if err := writeFull(tempJSONFile, candidateJSON); err != nil {
		if materialChanged {
			return false, inspectError(CodeApplyPartialMutation)
		}
		return false, inspectError(CodeApplyUnavailable)
	}

	syncFile := adapter.syncFile
	if syncFile == nil {
		syncFile = func(file *os.File) error { return file.Sync() }
	}
	if err := syncFile(tempYAMLFile); err != nil {
		if materialChanged {
			return false, inspectError(CodeApplyPartialMutation)
		}
		return false, inspectError(CodeApplyUnavailable)
	}
	if err := syncFile(tempJSONFile); err != nil {
		if materialChanged {
			return false, inspectError(CodeApplyPartialMutation)
		}
		return false, inspectError(CodeApplyUnavailable)
	}

	// 2. Pre-rename check
	if adapter.beforeRename != nil {
		adapter.beforeRename()
	}
	if err := ctx.Err(); err != nil {
		if materialChanged {
			return false, inspectError(CodeApplyPartialMutation)
		}
		return false, err
	}
	current, err := adapter.currentSource(ctx)
	if err != nil {
		if materialChanged {
			return false, inspectError(CodeApplyPartialMutation)
		}
		return false, mapApplyError(err, CodeApplyUnavailable)
	}
	if source != current {
		if materialChanged {
			return false, inspectError(CodeApplyPartialMutation)
		}
		return false, inspectError(CodeApplyStale)
	}

	dirDev, err = validateApplyDirectory(ctx, configDir, adapter.lstat)
	if err != nil {
		if materialChanged {
			return false, inspectError(CodeApplyPartialMutation)
		}
		return false, mapApplyError(err, CodeApplyUnavailable)
	}
	if err := validateReplacementSource(yamlPath, PresencePresent, dirDev, adapter.lstat); err != nil {
		if materialChanged {
			return false, inspectError(CodeApplyPartialMutation)
		}
		return false, mapApplyError(err, CodeApplyUnavailable)
	}
	if err := validateReplacementSource(jsonPath, PresencePresent, dirDev, adapter.lstat); err != nil {
		if materialChanged {
			return false, inspectError(CodeApplyPartialMutation)
		}
		return false, mapApplyError(err, CodeApplyUnavailable)
	}
	if err := verifyPinnedApplyDirectory(pinnedDir, configDir, dirDev); err != nil {
		if materialChanged {
			return false, inspectError(CodeApplyPartialMutation)
		}
		return false, mapApplyError(err, CodeApplyUnavailable)
	}
	if err := tempYAML.verify(); err != nil {
		if materialChanged {
			return false, inspectError(CodeApplyPartialMutation)
		}
		return false, mapApplyError(err, CodeApplyUnavailable)
	}
	if err := tempJSON.verify(); err != nil {
		if materialChanged {
			return false, inspectError(CodeApplyPartialMutation)
		}
		return false, mapApplyError(err, CodeApplyUnavailable)
	}

	// 3. Rename 1: config.yaml
	if adapter.rename != nil {
		if err := adapter.rename(tempYAML.path, yamlPath); err != nil {
			if materialChanged {
				return false, inspectError(CodeApplyPartialMutation)
			}
			return false, inspectError(CodeApplyUnavailable)
		}
	} else if err := unix.Renameat(pinnedDir.fd, tempYAML.name, pinnedDir.fd, filepath.Base(yamlPath)); err != nil {
		if materialChanged {
			return false, inspectError(CodeApplyPartialMutation)
		}
		return false, inspectError(CodeApplyUnavailable)
	}
	tempYAML.done = true
	if err := tempYAML.closeFile(); err != nil {
		return false, inspectError(CodeApplyUncertain)
	}

	if adapter.syncDir != nil {
		if err := adapter.syncDir(configDir); err != nil {
			return false, inspectError(CodeApplyUncertain)
		}
	} else if err := syncDescriptor(pinnedDir.fd); err != nil {
		return false, inspectError(CodeApplyUncertain)
	}

	// 4. Intermediate check
	if adapter.intermediateCheck != nil {
		adapter.intermediateCheck()
	}
	if err := ctx.Err(); err != nil {
		return false, inspectError(CodeApplyPartialMutation)
	}
	dirDev, err = validateApplyDirectory(ctx, configDir, adapter.lstat)
	if err != nil {
		if isValidationIO(err) {
			return false, inspectError(CodeApplyUncertain)
		}
		return false, inspectError(CodeApplyPartialMutation)
	}
	if err := validateApplyTarget(yamlPath, PresencePresent, dirDev, adapter.lstat); err != nil {
		if isValidationIO(err) {
			return false, inspectError(CodeApplyUncertain)
		}
		return false, inspectError(CodeApplyPartialMutation)
	}
	if err := validateReplacementSource(jsonPath, PresencePresent, dirDev, adapter.lstat); err != nil {
		if isValidationIO(err) {
			return false, inspectError(CodeApplyUncertain)
		}
		return false, inspectError(CodeApplyPartialMutation)
	}
	yamlRawRead, err := readBounded(context.WithoutCancel(ctx), yamlPath)
	if err != nil {
		return false, inspectError(CodeApplyUncertain)
	}
	defer clear(yamlRawRead)
	if sha256.Sum256(yamlRawRead) != sha256.Sum256(candidateYAML) {
		return false, inspectError(CodeApplyPartialMutation)
	}
	jsonRawRead, err := readBounded(context.WithoutCancel(ctx), jsonPath)
	if err != nil {
		return false, inspectError(CodeApplyUncertain)
	}
	defer clear(jsonRawRead)
	if sha256.Sum256(jsonRawRead) != source.SecondaryRawSHA256 {
		return false, inspectError(CodeApplyPartialMutation)
	}

	// The published YAML must be private and safe; the remaining source must
	// still have the metadata that the user approved, including its original mode.
	yamlInfo, e := adapter.lstat(yamlPath)
	if e != nil {
		return false, inspectError(CodeApplyUncertain)
	}
	yamlIdentity, e := configIdentity(yamlInfo)
	if e != nil || yamlIdentity.isUnsafePresent() || yamlIdentity.device != dirDev || yamlIdentity.mode.Perm() != 0o600 {
		return false, inspectError(CodeApplyPartialMutation)
	}
	jsonInfo, e := adapter.lstat(jsonPath)
	if e != nil {
		return false, inspectError(CodeApplyUncertain)
	}
	remaining, e := configIdentity(jsonInfo)
	if e != nil || remaining != source.files[1] {
		return false, inspectError(CodeApplyPartialMutation)
	}
	if err := verifyPinnedApplyDirectory(pinnedDir, configDir, dirDev); err != nil {
		if isValidationIO(err) {
			return false, inspectError(CodeApplyUncertain)
		}
		return false, inspectError(CodeApplyPartialMutation)
	}
	if err := tempJSON.verify(); err != nil {
		if isValidationIO(err) {
			return false, inspectError(CodeApplyUncertain)
		}
		return false, inspectError(CodeApplyPartialMutation)
	}
	// 5. Rename 2: config.json
	if adapter.rename != nil {
		if err := adapter.rename(tempJSON.path, jsonPath); err != nil {
			return false, inspectError(CodeApplyPartialMutation)
		}
	} else if err := unix.Renameat(pinnedDir.fd, tempJSON.name, pinnedDir.fd, filepath.Base(jsonPath)); err != nil {
		return false, inspectError(CodeApplyPartialMutation)
	}
	tempJSON.done = true
	if err := tempJSON.closeFile(); err != nil {
		return false, inspectError(CodeApplyUncertain)
	}

	if adapter.syncDir != nil {
		if err := adapter.syncDir(configDir); err != nil {
			return false, inspectError(CodeApplyUncertain)
		}
	} else if err := syncDescriptor(pinnedDir.fd); err != nil {
		return false, inspectError(CodeApplyUncertain)
	}

	// 6. Full read-back verification
	if adapter.beforeReadBack != nil {
		adapter.beforeReadBack()
	}
	if err := adapter.verifyMutatedTarget(context.WithoutCancel(ctx), yamlPath, candidateYAML); err != nil {
		return false, err
	}
	if err := adapter.verifyMutatedTarget(context.WithoutCancel(ctx), jsonPath, candidateJSON); err != nil {
		return false, err
	}

	if adapter.afterMutatedVerify != nil {
		adapter.afterMutatedVerify()
	}

	if err := adapter.verifyCurrent(ctx, wantVisibility, true); err != nil {
		return false, err
	}

	return true, nil
}

func (adapter *Adapter) verifyMutatedTarget(ctx context.Context, path string, candidate []byte) error {
	configDir := filepath.Dir(path)
	dirDev, err := validateApplyDirectory(ctx, configDir, adapter.lstat)
	if err != nil {
		if isCode(err, CodeDirectoryUnsafe) || isValidationIO(err) {
			return inspectError(CodeApplyUncertain)
		}
		return inspectError(CodeApplyVerificationFailed)
	}
	if err := validateApplyTarget(path, PresencePresent, dirDev, adapter.lstat); err != nil {
		if isValidationIO(err) {
			return inspectError(CodeApplyUncertain)
		}
		return inspectError(CodeApplyVerificationFailed)
	}
	raw, err := readBounded(ctx, path)
	if err != nil {
		return inspectError(CodeApplyUncertain)
	}
	defer clear(raw)
	if sha256.Sum256(raw) != sha256.Sum256(candidate) {
		return inspectError(CodeApplyVerificationFailed)
	}
	return nil
}

// admitApplyHome runs before source reads, and again during prevalidation.
// Only an absent-source remove skips the target directory check, never parents.
func (adapter *Adapter) admitApplyHome(ctx context.Context, plan Plan) (uint64, error) {
	if plan.DesiredState == DesiredDisconnected && plan.Source.Presence == PresenceAbsent {
		return 0, nil
	}
	device, err := validateApplyDirectory(ctx, filepath.Join(adapter.home, ".hermes"), adapter.lstat)
	if err != nil {
		return 0, mapPrevalidationHomeError(err, plan.Source.Presence)
	}
	return device, nil
}

func (adapter *Adapter) prevalidateApplySource(ctx context.Context, plan Plan) error {
	if err := adapter.checkConfigParents(ctx); err != nil {
		return err
	}
	directoryDevice, err := adapter.admitApplyHome(ctx, plan)
	if err != nil {
		return err
	}
	if plan.DesiredState == DesiredDisconnected && plan.Source.Presence == PresenceAbsent {
		return nil
	}
	currentFiles, err := adapter.configIdentities()
	if err != nil {
		return err
	}
	if currentFiles != plan.Source.files {
		for _, id := range currentFiles {
			if id.isUnsafePresent() {
				return inspectError(CodeApplyUnavailable)
			}
		}
		return inspectError(CodeApplyStale)
	}
	if !plan.Source.Dual {
		if err := validateReplacementSource(
			plan.Source.ConfigPath,
			plan.Source.Presence,
			directoryDevice,
			adapter.lstat,
		); err != nil {
			return err
		}
		if plan.Source.Presence == PresencePresent {
			doc, err := adapter.loadApplyDocumentForPath(ctx, plan.Source.ConfigPath, PresencePresent, plan.Source.RawSHA256)
			if err != nil {
				return err
			}
			defer doc.dispose()
			if err := rejectLegacyOwnedEndpoint(doc.root); err != nil {
				return err
			}
		}
		return nil
	}

	configDir := filepath.Join(adapter.home, ".hermes")
	yamlPath := filepath.Join(configDir, "config.yaml")
	jsonPath := filepath.Join(configDir, "config.json")
	if err := validateReplacementSource(yamlPath, PresencePresent, directoryDevice, adapter.lstat); err != nil {
		return err
	}
	if err := validateReplacementSource(jsonPath, PresencePresent, directoryDevice, adapter.lstat); err != nil {
		return err
	}
	yamlDoc, err := adapter.loadApplyDocumentForPath(ctx, yamlPath, PresencePresent, plan.Source.RawSHA256)
	if err != nil {
		return err
	}
	defer yamlDoc.dispose()
	if err := rejectLegacyOwnedEndpoint(yamlDoc.root); err != nil {
		return err
	}
	jsonDoc, err := adapter.loadApplyDocumentForPath(ctx, jsonPath, PresencePresent, plan.Source.SecondaryRawSHA256)
	if err != nil {
		return err
	}
	defer jsonDoc.dispose()
	if err := rejectLegacyOwnedEndpoint(jsonDoc.root); err != nil {
		return err
	}
	return nil
}

// mapPrevalidationHomeError maps the shared directory validation failure onto
// the narrow pre-apply home codes. A missing directory with a present plan
// source is a stale plan; a missing directory otherwise is the missing-home
// boundary; an unsafe directory keeps the safety boundary; genuine I/O stays
// on the existing unavailable path.
func mapPrevalidationHomeError(err error, presence Presence) error {
	var ve *validationError
	if errors.As(err, &ve) {
		switch ve.kind {
		case validationErrMissing:
			if presence == PresencePresent {
				return inspectError(CodeApplyStale)
			}
			return inspectError(CodeHomeMissing)
		case validationErrSafety:
			return inspectError(CodeHomeUnsafe)
		}
	}
	return err
}

func (adapter *Adapter) currentSource(ctx context.Context) (SourcePrecondition, error) {
	inspected, err := adapter.inspectWithPolicy(ctx, true)
	if err != nil {
		return SourcePrecondition{}, err
	}
	return adapter.planSource(inspected)
}

func (adapter *Adapter) verifyCurrent(ctx context.Context, want EndpointVisibility, materialChanged bool) error {
	if materialChanged {
		ctx = context.WithoutCancel(ctx)
	}
	current, err := adapter.Inspect(ctx)
	if err != nil {
		if !materialChanged && isCode(err, CodeDirectoryUnsafe) {
			return inspectError(CodeApplyUnavailable)
		}
		return mapApplyError(err, CodeApplyUncertain)
	}
	snapshot, present := current.Snapshot()
	if want == EndpointAbsent && current.IsAbsent() {
		return nil
	}
	if !present || snapshot.EndpointVisibility != want {
		return inspectError(CodeApplyVerificationFailed)
	}
	return nil
}

func (adapter *Adapter) loadApplyDocumentForPath(
	ctx context.Context,
	path string,
	presence Presence,
	expectedSHA [32]byte,
) (applyDocument, error) {
	if presence != PresencePresent {
		return applyDocument{
			path:   path,
			format: formatForPath(path),
			root:   mappingNode(nil),
		}, nil
	}
	raw, err := readBounded(ctx, path)
	if err != nil {
		return applyDocument{}, mapApplyError(err, CodeApplyUnavailable)
	}
	if sha256.Sum256(raw) != expectedSHA {
		clear(raw)
		return applyDocument{}, inspectError(CodeApplyStale)
	}
	format := formatForPath(path)
	var root *configNode
	switch format {
	case configYAML:
		root, err = parseYAML(raw)
	case configJSON:
		root, err = parseJSONForApply(raw)
	default:
		err = inspectError(CodeApplyUnsupported)
	}
	if err != nil {
		clear(raw)
		return applyDocument{}, mapApplyError(err, CodeApplyUnsupported)
	}
	return applyDocument{path: path, format: format, raw: raw, root: root}, nil
}

func (document *applyDocument) dispose() {
	if document == nil {
		return
	}
	disposeNode(document.root)
	clear(document.raw)
	document.raw = nil
	document.root = nil
}

func (adapter *Adapter) validApplyPlan(plan Plan) bool {
	if !adapter.validSourcePrecondition(plan.Source) {
		return false
	}
	switch plan.DesiredState {
	case DesiredConnected:
		return plan.Disposition == PlanReconcileRequired &&
			plan.Endpoint.Operation == EndpointEnsure &&
			plan.Endpoint.PlatformKey == PlatformKeyEnsurePresent &&
			plan.Endpoint.Provider.ID == CustomEndpointName &&
			plan.Endpoint.Provider.Type == DesiredProviderType &&
			plan.Endpoint.Provider.BaseURL == canonicalBaseURL()
	case DesiredDisconnected:
		wantDisposition := PlanReconcileRequired
		if plan.Source.EndpointVisibility == EndpointAbsent {
			wantDisposition = PlanNoOp
		}
		return plan.Disposition == wantDisposition &&
			plan.Endpoint.Operation == EndpointRemove &&
			plan.Endpoint.PlatformKey == PlatformKeyRemoveWithEndpoint &&
			plan.Endpoint.Provider.ID == CustomEndpointName
	default:
		return false
	}
}

func (adapter *Adapter) validSourcePrecondition(source SourcePrecondition) bool {
	if source.ConfigPath == "" || !filepath.IsAbs(source.ConfigPath) ||
		filepath.Clean(source.ConfigPath) != source.ConfigPath ||
		!validEndpointVisibility(source.EndpointVisibility) ||
		!validHostFallback(source.HostFallback) {
		return false
	}
	configDir := filepath.Join(adapter.home, ".hermes")
	yamlPath := filepath.Join(configDir, "config.yaml")
	jsonPath := filepath.Join(configDir, "config.json")

	if !source.Dual {
		if source.SecondaryConfigPath != "" || !zeroSHA256(source.SecondaryRawSHA256) {
			return false
		}
		if source.ConfigPath != yamlPath && source.ConfigPath != jsonPath {
			return false
		}
		switch source.Presence {
		case PresenceAbsent:
			return zeroSHA256(source.RawSHA256) &&
				source.EndpointVisibility == EndpointAbsent &&
				source.HostFallback == HostFallbackUnknown &&
				source.ConfigPath == yamlPath
		case PresencePresent:
			return !zeroSHA256(source.RawSHA256)
		default:
			return false
		}
	}

	if source.Presence != PresencePresent ||
		source.ConfigPath != yamlPath ||
		zeroSHA256(source.RawSHA256) ||
		source.SecondaryConfigPath != jsonPath ||
		zeroSHA256(source.SecondaryRawSHA256) {
		return false
	}
	return true
}

func (adapter *Adapter) generateGatewayKey() (*app.PlatformGatewayKey, error) {
	reader := adapter.entropy
	if reader == nil {
		reader = rand.Reader
	}
	entropy := make([]byte, generatedKeyEntropyBytes)
	defer clear(entropy)
	if _, err := io.ReadFull(reader, entropy); err != nil {
		return nil, inspectError(CodeApplyUnavailable)
	}
	encoded := make([]byte, hex.EncodedLen(len(entropy)))
	defer clear(encoded)
	hex.Encode(encoded, entropy)
	key, err := app.NewPlatformGatewayKey(encoded)
	if err != nil {
		return nil, inspectError(CodeApplyUnavailable)
	}
	return key, nil
}

func validateConfigKey(key *app.PlatformGatewayKey) error {
	if key == nil || key.Validate() != nil {
		return inspectError(CodeApplyInvalid)
	}
	valid := true
	err := key.UseBytes(func(value []byte) error {
		for _, item := range value {
			if item < 0x21 || item > 0x7e {
				valid = false
				break
			}
		}
		return nil
	})
	if err != nil || !valid {
		return inspectError(CodeApplyInvalid)
	}
	return nil
}

func nilInterface(value any) bool {
	if value == nil {
		return true
	}
	reflected := reflect.ValueOf(value)
	switch reflected.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map,
		reflect.Pointer, reflect.Slice:
		return reflected.IsNil()
	default:
		return false
	}
}

func mapApplyError(err error, fallback Code) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var ve *validationError
	if errors.As(err, &ve) {
		switch ve.Code() {
		case CodeApplyInvalid, CodeApplyStale, CodeApplyUnavailable,
			CodeApplyUnsupported, CodeApplyVerificationFailed, CodeApplyUncertain,
			CodeApplyPartialMutation:
			return inspectError(ve.Code())
		}
	}
	var classified *Error
	if errors.As(err, &classified) {
		switch classified.Code() {
		case CodeApplyInvalid, CodeApplyStale, CodeApplyUnavailable,
			CodeApplyUnsupported, CodeApplyVerificationFailed, CodeApplyUncertain,
			CodeApplyPartialMutation:
			return classified
		}
	}
	return inspectError(fallback)
}

// mapPrevalidationApplyError keeps the narrow home codes on the prevalidation
// return path; every other prevalidation failure takes the shared mapping.
func mapPrevalidationApplyError(err error) error {
	var classified *Error
	if errors.As(err, &classified) {
		switch classified.Code() {
		case CodeHomeMissing, CodeHomeUnsafe:
			return classified
		}
	}
	return mapApplyError(err, CodeApplyUnavailable)
}

func isCode(err error, want Code) bool {
	var classified *Error
	if errors.As(err, &classified) && classified.Code() == want {
		return true
	}
	var ve *validationError
	if errors.As(err, &ve) && ve.Code() == want {
		return true
	}
	return false
}
