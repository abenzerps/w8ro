package hermes

import (
	"bytes"
	"context"
	"crypto/sha256"
	"strconv"

	"github.com/abenzerps/w8ro/internal/app"
)

func (adapter *Adapter) writeModelList(ctx context.Context, inspected InspectResult, desired []ModelDescriptor, coordinator app.PlatformCredentialCoordinator) error {
	adapter.applyMu.Lock()
	defer adapter.applyMu.Unlock()

	source, err := adapter.planSource(inspected)
	if err != nil {
		return err
	}
	safety, err := adapter.inspectConnectionSafety(ctx)
	if err != nil {
		return err
	}
	if safety != "" {
		return inspectError(safety)
	}
	current, err := adapter.currentSource(ctx)
	if err != nil {
		return err
	}
	if source != current {
		return inspectError(CodeApplyStale)
	}
	_, err = coordinator.WithGatewayKey(ctx, PlatformID, (*app.PlatformGatewayKey).Validate,
		func() (*app.PlatformGatewayKey, error) { return nil, inspectError(CodeApplyUnavailable) },
		func(key *app.PlatformGatewayKey, action app.PlatformCredentialAction) error {
			if action != app.PlatformCredentialReused {
				return inspectError(CodeApplyUnavailable)
			}
			return key.UseBytes(func(value []byte) error {
				return adapter.applyModelList(ctx, source, desired, value)
			})
		})
	return err
}

func (adapter *Adapter) applyModelList(ctx context.Context, source SourcePrecondition, desired []ModelDescriptor, key []byte) error {
	primary, err := modelListCandidate(ctx, source.ConfigPath, source.RawSHA256, desired, key)
	if err != nil {
		return err
	}
	defer clear(primary)
	var secondary []byte
	if source.Dual {
		secondary, err = modelListCandidate(ctx, source.SecondaryConfigPath, source.SecondaryRawSHA256, desired, key)
		if err != nil {
			return err
		}
		defer clear(secondary)
	}
	if primary != nil && secondary != nil {
		_, err := adapter.commitDualApply(ctx, source, source.ConfigPath, primary, source.SecondaryConfigPath, secondary, false, EndpointVisible)
		return err
	}
	path, candidate := source.ConfigPath, primary
	if secondary != nil {
		path, candidate = source.SecondaryConfigPath, secondary
	}
	if candidate == nil {
		return nil
	}
	if err := adapter.commitApplyDocumentExact(ctx, source, path, candidate, false); err != nil {
		return err
	}
	if err := adapter.verifyMutatedTarget(context.WithoutCancel(ctx), path, candidate); err != nil {
		return err
	}
	return adapter.verifyCurrent(ctx, EndpointVisible, true)
}

func modelListCandidate(ctx context.Context, path string, digest [32]byte, desired []ModelDescriptor, key []byte) ([]byte, error) {
	raw, err := readBounded(ctx, path)
	if err != nil {
		return nil, err
	}
	defer clear(raw)
	if sha256.Sum256(raw) != digest {
		return nil, inspectError(CodeApplyStale)
	}
	format := formatForPath(path)
	root, err := parseModelConfig(raw, format)
	if err != nil {
		return nil, err
	}
	document := applyDocument{path: path, format: format, raw: raw, root: root}
	stored := inspectOwnedModels(root, raw, format)
	if !stored.valid || legacyOwnedEndpoint(document.root) || !modelListKeyMatches(document, key) {
		return nil, inspectError(CodeApplyUnavailable)
	}
	if stored.matches(desired) {
		return nil, nil
	}
	return document.replaceModelList(desired)
}

func modelListKeyMatches(document applyDocument, key []byte) bool {
	var actual []byte
	var state scalarState
	if document.format == configYAML {
		actual, state = extractYAMLKeyMutable(findOwnedKeyNode(document.root), maxCredentialBytes)
	} else {
		actual, state = scanJSONKeyMutable(document.raw, maxCredentialBytes)
	}
	return compareKeysParity(actual, state, bytes.Clone(key), scalarValid)
}

func (document applyDocument) replaceModelList(desired []ModelDescriptor) ([]byte, error) {
	providers, _ := document.root.get("providers")
	owned, _ := findEntry(providers, CustomEndpointName)
	candidate := document.changeModelFlags(owned.value, desired)
	var err error
	if candidate == nil {
		switch document.format {
		case configYAML:
			candidate, err = spliceYAMLModelList(document.raw, owned, desired)
		case configJSON:
			candidate, err = spliceJSONModelList(document.raw, owned, desired)
		}
	}
	if err != nil {
		clear(candidate)
		return nil, mapApplyError(err, CodeApplyUnsupported)
	}
	if len(candidate) == 0 || len(candidate) > maxConfigBytes {
		clear(candidate)
		return nil, inspectError(CodeApplyUnsupported)
	}
	parsed, err := parseModelConfig(candidate, document.format)
	if err != nil || !inspectOwnedModels(parsed, candidate, document.format).matches(desired) {
		clear(candidate)
		return nil, inspectError(CodeApplyVerificationFailed)
	}
	return candidate, nil
}

func parseModelConfig(raw []byte, format configFormat) (*configNode, error) {
	switch format {
	case configYAML:
		return parseYAML(raw)
	case configJSON:
		return parseJSON(raw)
	default:
		return nil, inspectError(CodeApplyUnsupported)
	}
}

// With identical IDs and order, retain all formatting and edit only the bools.
func (document applyDocument) changeModelFlags(provider *configNode, desired []ModelDescriptor) []byte {
	stored, found := provider.get("models")
	if !found || stored.kind != nodeMapping || len(desired) == 0 || len(stored.mapping) != len(desired) {
		return nil
	}
	for i, entry := range stored.mapping {
		if entry.key != desired[i].ID || entry.value.kind != nodeMapping ||
			(document.format == configYAML && !yamlModelKeyIsString(document.raw, entry)) {
			return nil
		}
	}
	var candidate []byte
	cursor := 0
	for i, entry := range stored.mapping {
		image, _ := modelImageFlag(entry.value)
		if image == desired[i].ImageInput {
			continue
		}
		if candidate == nil {
			candidate = make([]byte, 0, len(document.raw)+len(desired))
		}
		flag, _ := findEntry(entry.value, "supports_vision")
		start := modelValueStart(document.raw, flag, document.format)
		candidate = append(candidate, document.raw[cursor:start]...)
		candidate = strconv.AppendBool(candidate, desired[i].ImageInput)
		cursor = start + len(flag.value.raw)
	}
	if candidate == nil {
		return nil
	}
	return append(candidate, document.raw[cursor:]...)
}

func modelValueStart(raw []byte, entry mappingEntry, format configFormat) int {
	value := raw[entry.spanStart:entry.spanEnd]
	colon := bytes.IndexByte(value, ':')
	if format == configYAML {
		colon = yamlMappingSeparator(value)
	}
	return entry.spanEnd - len(bytes.TrimLeft(value[colon+1:], " \t\r\n"))
}

func spliceYAMLModelList(raw []byte, owned mappingEntry, desired []ModelDescriptor) ([]byte, error) {
	newline := detectYAMLNewline(raw)
	wantFinalNewline := len(raw) > 0 && raw[len(raw)-1] == '\n'
	models, present := findEntry(owned.value, "models")
	if !present && len(desired) == 0 {
		return bytes.Clone(raw), nil
	}
	var rendered []byte
	if len(desired) != 0 {
		var err error
		rendered, err = renderYAMLModelList(desired, newline)
		if err != nil {
			return nil, err
		}
	}
	if !present {
		candidate := spliceInsert(raw, owned.spanEnd, newline, rendered)
		return matchFinalNewline(candidate, wantFinalNewline, newline), nil
	}
	replacement, err := preserveOwnedYAMLTrivia(raw[models.spanStart:models.spanEnd], rendered)
	if err != nil {
		return nil, err
	}
	candidate := spliceReplace(raw, models.spanStart, models.spanEnd, replacement)
	return matchFinalNewline(candidate, wantFinalNewline, newline), nil
}

func renderYAMLModelList(desired []ModelDescriptor, newline []byte) ([]byte, error) {
	encoder := &boundedEncoder{}
	encoder.writeString("    models:")
	encoder.write(newline)
	for _, model := range desired {
		encoder.writeString("      ")
		encodeQuotedBytes(encoder, []byte(model.ID))
		encoder.writeString(":")
		encoder.write(newline)
		encoder.writeString("        supports_vision: " + strconv.FormatBool(model.ImageInput))
		encoder.write(newline)
	}
	return encoder.bytes()
}

func spliceJSONModelList(raw []byte, owned mappingEntry, desired []ModelDescriptor) ([]byte, error) {
	models, present := findEntry(owned.value, "models")
	if len(desired) == 0 {
		for index, field := range owned.value.mapping {
			if field.key != "models" {
				continue
			}
			start, end := models.memberStart, models.spanEnd
			if index+1 < len(owned.value.mapping) {
				if raw[start] == ',' {
					key := bytes.TrimLeft(raw[start+1:models.spanStart], " \t\r\n")
					start = models.spanStart - len(key)
				}
				end = owned.value.mapping[index+1].memberStart + 1
			}
			return spliceReplace(raw, start, end, nil), nil
		}
		return bytes.Clone(raw), nil
	}
	entries := make([]mappingEntry, 0, len(desired))
	for _, model := range desired {
		flag := scalarNode([]byte(strconv.FormatBool(model.ImageInput)), scalarPlain)
		entry := mappingNode([]mappingEntry{{key: "supports_vision", value: flag}})
		entries = append(entries, mappingEntry{key: model.ID, value: entry})
	}
	encoder := &boundedEncoder{}
	if !present {
		encoder.writeString(",\n      \"models\": ")
	}
	encodeJSONNode(encoder, mappingNode(entries), 6)
	rendered, err := encoder.bytes()
	if err != nil {
		return nil, err
	}
	if !present {
		last := owned.value.mapping[len(owned.value.mapping)-1]
		return spliceReplace(raw, last.spanEnd, last.spanEnd, rendered), nil
	}
	return spliceReplace(raw, modelValueStart(raw, models, configJSON), models.spanEnd, rendered), nil
}
