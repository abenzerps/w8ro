package hermes

import (
	"bytes"
	"context"
	"regexp"
	"slices"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/models"
)

// ModelDescriptor is the catalog fact written to the Hermes provider entry.
type ModelDescriptor struct {
	ID         string
	ImageInput bool
}

// ModelSnapshot preserves the shared catalog order and automatic write guard.
type ModelSnapshot struct {
	Available            bool
	ModelSyncUnavailable bool
	Models               []ModelDescriptor
}

type configModelList struct {
	present  bool
	complete bool
	valid    bool
	models   []ModelDescriptor
}

var _ app.PlatformModelListSynchronizer = (*platformPort)(nil)

func (port *platformPort) InspectModelList(ctx context.Context, coordinator app.PlatformCredentialCoordinator) (app.PlatformInspection, error) {
	return port.InspectConnection(ctx, coordinator)
}

func (port *platformPort) inspectModelList(ctx context.Context, coordinator app.PlatformCredentialCoordinator) (InspectResult, []ModelDescriptor, error) {
	result, err := port.inspectConnection(ctx, coordinator)
	if err != nil {
		return InspectResult{}, nil, err
	}
	switch {
	case result.unsafeCode != "" || result.unsupportedConfig:
		result.modelList = app.PlatformModelListBlocked
		return result, nil, nil
	case result.presence == PresenceAbsent || result.snapshot.EndpointVisibility == EndpointAbsent:
		result.modelList = app.PlatformModelListNotConnected
		return result, nil, nil
	case result.issue != "" || result.snapshot.EndpointVisibility != EndpointVisible:
		result.modelList = app.PlatformModelListBlocked
		return result, nil, nil
	}
	for _, stored := range result.ownedModels {
		if !stored.valid {
			result.modelList = app.PlatformModelListBlocked
			return result, nil, nil
		}
	}
	result.modelList = app.PlatformModelListUnavailable
	var snapshot ModelSnapshot
	if port.resolveModels != nil {
		if resolved, err := port.resolveModels(ctx); err == nil {
			snapshot = resolved
		}
	}
	if ctx.Err() != nil {
		return InspectResult{}, nil, translatePlatformError(inspectError(CodeUnavailable))
	}
	if !snapshot.Available || snapshot.ModelSyncUnavailable || !validModelList(snapshot.Models) {
		return result, nil, nil
	}
	result.modelList = app.PlatformModelListCurrent
	for _, stored := range result.ownedModels {
		if !stored.matches(snapshot.Models) {
			result.modelList = app.PlatformModelListPending
			break
		}
	}
	return result, snapshot.Models, nil
}

func (port *platformPort) SynchronizeModelList(ctx context.Context, coordinator app.PlatformCredentialCoordinator) (app.PlatformModelListStatus, error) {
	inspected, desired, err := port.inspectModelList(ctx, coordinator)
	if err != nil {
		if isCode(err, CodeInvalid) || isCode(err, CodeUnsupported) {
			return app.PlatformModelListBlocked, err
		}
		return app.PlatformModelListUnavailable, err
	}
	if inspected.modelList != app.PlatformModelListPending {
		return inspected.modelList, nil
	}
	if err := port.adapter.writeModelList(ctx, inspected, desired, coordinator); err != nil {
		return app.PlatformModelListPending, translatePlatformError(err)
	}
	return app.PlatformModelListCurrent, nil
}

func inspectOwnedModels(root *configNode, raw []byte, format configFormat) configModelList {
	providers, _ := root.get("providers")
	provider, _ := providers.get(CustomEndpointName)
	if !hasCanonicalConnectionFields(provider) {
		return configModelList{}
	}
	stored, present := provider.get("models")
	result := configModelList{present: present, valid: true}
	if !present || stored.kind == nodeNull || isYAMLNullLiteralScalar(stored) {
		return result
	}
	if stored.kind != nodeMapping {
		return configModelList{}
	}
	result.complete = true
	result.models = make([]ModelDescriptor, 0, len(stored.mapping))
	for _, entry := range stored.mapping {
		if format == configYAML && !yamlModelKeyIsString(raw, entry) {
			result.complete = false
			continue
		}
		if _, err := models.ParseHostModelID(entry.key); err != nil {
			return configModelList{}
		}
		if entry.value.kind == nodeNull || isYAMLNullLiteralScalar(entry.value) {
			result.complete = false
			continue
		}
		image, ok := modelImageFlag(entry.value)
		if !ok {
			return configModelList{}
		}
		result.models = append(result.models, ModelDescriptor{ID: entry.key, ImageInput: image})
	}
	return result
}

var (
	yamlModelIntegerKey = regexp.MustCompile(`^[-+]?(?:0b[01_]+|0?[0-7_]+|0|[1-9][0-9_]*|` +
		`0x[0-9a-fA-F_]+|[1-9][0-9_]*(?::[0-5]?[0-9])+)$`)
	yamlModelFloatKey = regexp.MustCompile(`^(?:` +
		`[-+]?[0-9][0-9_]*(?:\.[0-9_]*(?:[eE][-+]?[0-9]+)?|[eE][-+]?[0-9]+|(?::[0-5]?[0-9])+\.[0-9_]*)|` +
		`\.[0-9_]+(?:[eE][-+][0-9]+)?|[-+]?\.(?:inf|Inf|INF)|\.(?:nan|NaN|NAN))$`)
	yamlModelTimestampKey = regexp.MustCompile(`^(?:[0-9]{4}-[0-9]{2}-[0-9]{2}|` +
		`[0-9]{4}-[0-9]{1,2}-[0-9]{1,2}(?:[Tt]|[ \t]+)[0-9]{1,2}:[0-9]{2}:[0-9]{2}(?:\.[0-9]*)?` +
		`(?:[ \t]*(?:Z|[-+][0-9]{1,2}(?::[0-9]{2})?))?)$`)
)

// Hermes's YAML 1.1 loader resolves these plain keys to non-string types.
// Keep the resolution local to the owned model IDs and use the original span
// to distinguish a plain key from the same ID written in quotes.
func yamlModelKeyIsString(raw []byte, entry mappingEntry) bool {
	if bytes.HasPrefix(bytes.TrimLeft(raw[entry.spanStart:entry.spanEnd], " "), []byte(`"`)) {
		return true
	}
	switch entry.key {
	case "y", "Y", "yes", "Yes", "YES", "n", "N", "no", "No", "NO",
		"true", "True", "TRUE", "false", "False", "FALSE", "on", "On", "ON", "off", "Off", "OFF",
		"~", "null", "Null", "NULL":
		return false
	}
	return !(entry.key[0] != '_' && yamlModelIntegerKey.MatchString(entry.key)) &&
		!yamlModelFloatKey.MatchString(entry.key) && !yamlModelTimestampKey.MatchString(entry.key)
}

func hasCanonicalConnectionFields(provider *configNode) bool {
	if provider == nil || provider.kind != nodeMapping {
		return false
	}
	_, hasModels := provider.get("models")
	if len(provider.mapping) != 3 && !(hasModels && len(provider.mapping) == 4) {
		return false
	}
	api, apiOK := exactScalar(provider, "api")
	transport, transportOK := exactScalar(provider, "transport")
	_, hasKey := provider.get("api_key")
	return apiOK && api == canonicalBaseURL() && transportOK && transport == DesiredProviderType && hasKey
}

func modelImageFlag(model *configNode) (bool, bool) {
	if model.kind != nodeMapping || len(model.mapping) != 1 {
		return false, false
	}
	flag, ok := model.get("supports_vision")
	if !ok || flag.kind != nodeScalar || flag.style != scalarPlain || len(flag.parts) != 0 {
		return false, false
	}
	switch string(flag.raw) {
	case "true", "True", "TRUE":
		return true, true
	case "false", "False", "FALSE":
		return false, true
	default:
		return false, false
	}
}

func (list configModelList) matches(desired []ModelDescriptor) bool {
	if len(desired) == 0 {
		return list.valid && !list.present
	}
	return list.complete && slices.Equal(list.models, desired)
}

func validModelList(desired []ModelDescriptor) bool {
	seen := make(map[string]struct{}, len(desired))
	for _, model := range desired {
		if _, err := models.ParseHostModelID(model.ID); err != nil {
			return false
		}
		if _, duplicate := seen[model.ID]; duplicate {
			return false
		}
		seen[model.ID] = struct{}{}
	}
	return true
}
