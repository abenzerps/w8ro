package hermes

import (
	"strings"

	"github.com/abenzerps/w8ro/internal/config"
)

func canonicalBaseURL() string {
	return config.GatewayBaseURL()
}

type configProjection struct {
	providers      []ProviderSnapshot
	bytes          int
	ownedDefective bool
	ownedPresent   bool
}

func projectConfig(root *configNode, source ProviderSource, allowDefectiveOwned bool) (configProjection, error) {
	if err := source.Validate(); err != nil {
		return configProjection{}, err
	}
	if root == nil || root.kind != nodeMapping {
		return configProjection{}, inspectError(CodeInvalid)
	}
	projection := configProjection{
		providers: make([]ProviderSnapshot, 0),
	}
	seen := make(map[string]struct{})

	if providers, exists := root.get("providers"); exists && providers.kind != nodeNull {
		switch providers.kind {
		case nodeMapping:
			for _, entry := range providers.mapping {
				if entry.value == nil {
					// A nil value means this sibling entry was never
					// strict-parsed: under the bounded lexical envelope
					// (Option A), only the owned w8ro.com entry's YAML
					// value is recursively parsed, so every other YAML
					// sibling has a nil, opaque value here and is skipped.
					// JSON always fully retains and parses every provider
					// entry (parseJSONWithRetention never leaves a value
					// nil), so this loop still projects every JSON
					// provider exactly as before.
					continue
				}
				if entry.key == CustomEndpointName {
					projection.ownedPresent = true
					provider, err := projectProvider(entry.value, entry.key, false, source)
					if err != nil {
						if isCode(err, CodeTooLarge) || !allowDefectiveOwned {
							return configProjection{}, err
						}
						projection.ownedDefective = true
						continue
					}
					if err := projection.appendProvider(provider, seen); err != nil {
						if isCode(err, CodeTooLarge) || !allowDefectiveOwned {
							return configProjection{}, err
						}
						projection.ownedDefective = true
						continue
					}
					continue
				}
				provider, err := projectProvider(entry.value, entry.key, false, source)
				if err != nil {
					return configProjection{}, err
				}
				if err := projection.appendProvider(provider, seen); err != nil {
					return configProjection{}, err
				}
			}
		case nodeSequence:
			for _, entry := range providers.sequence {
				provider, err := projectProvider(entry, "", true, source)
				if err != nil {
					return configProjection{}, err
				}
				if err := projection.appendProvider(provider, seen); err != nil {
					return configProjection{}, err
				}
			}
		default:
			return configProjection{}, inspectError(CodeInvalid)
		}
	}

	if legacy, exists := root.get("custom_providers"); exists && legacy.kind != nodeNull {
		if legacy.kind != nodeSequence {
			return configProjection{}, inspectError(CodeInvalid)
		}
		for _, entry := range legacy.sequence {
			provider, err := projectProvider(entry, "", true, source)
			if err != nil {
				return configProjection{}, err
			}
			if err := projection.appendProvider(provider, seen); err != nil {
				return configProjection{}, err
			}
		}
	}
	return projection, nil
}

func projectProvider(node *configNode, keyedID string, legacy bool, source ProviderSource) (ProviderSnapshot, error) {
	if err := source.Validate(); err != nil {
		return ProviderSnapshot{}, err
	}
	if node == nil || node.kind != nodeMapping {
		return ProviderSnapshot{}, inspectError(CodeInvalid)
	}

	id, idPresent, err := optionalString(node, []string{"id", "name"}, maxIDBytes)
	if err != nil {
		return ProviderSnapshot{}, err
	}
	if keyedID != "" {
		if len(keyedID) > maxIDBytes {
			return ProviderSnapshot{}, inspectError(CodeTooLarge)
		}
		if idPresent && id != keyedID {
			return ProviderSnapshot{}, inspectError(CodeInvalid)
		}
		id = keyedID
	} else if !legacy || !idPresent {
		return ProviderSnapshot{}, inspectError(CodeInvalid)
	}
	if id == "" || strings.TrimSpace(id) != id {
		return ProviderSnapshot{}, inspectError(CodeInvalid)
	}

	providerType, _, err := optionalString(
		node,
		[]string{"type", "transport", "api_mode"},
		maxTypeBytes,
	)
	if err != nil {
		return ProviderSnapshot{}, err
	}
	baseURL, basePresent, err := optionalString(
		node,
		[]string{"base_url", "api", "url"},
		maxURLBytes,
	)
	if err != nil {
		return ProviderSnapshot{}, err
	}
	if !basePresent || strings.TrimSpace(baseURL) == "" {
		return ProviderSnapshot{}, inspectError(CodeInvalid)
	}
	defaultModel, _, err := optionalString(
		node,
		[]string{"default_model", "model"},
		maxModelBytes,
	)
	if err != nil {
		return ProviderSnapshot{}, err
	}

	return ProviderSnapshot{
		ID:           id,
		Type:         providerType,
		BaseURL:      baseURL,
		DefaultModel: defaultModel,
		Source:       source,
	}, nil
}

func optionalString(
	node *configNode,
	keys []string,
	limit int,
) (string, bool, error) {
	var result string
	present := false
	for _, key := range keys {
		valueNode, exists := node.get(key)
		if !exists || valueNode.kind == nodeNull {
			continue
		}
		value, ok, tooLarge := valueNode.scalarStringBounded(limit)
		if tooLarge {
			return "", false, inspectError(CodeTooLarge)
		}
		if !ok {
			return "", false, inspectError(CodeInvalid)
		}
		if present && value != result {
			return "", false, inspectError(CodeInvalid)
		}
		result = value
		present = true
	}
	return result, present, nil
}

func (projection *configProjection) appendProvider(
	provider ProviderSnapshot,
	seen map[string]struct{},
) error {
	if provider.Source != "" {
		if err := provider.Source.Validate(); err != nil {
			return err
		}
	}
	if len(projection.providers) >= maxProviderCount {
		return inspectError(CodeTooLarge)
	}
	if _, duplicate := seen[provider.ID]; duplicate {
		return inspectError(CodeInvalid)
	}
	seen[provider.ID] = struct{}{}

	projection.bytes += len(provider.ID) + len(provider.Type) +
		len(provider.BaseURL) + len(provider.DefaultModel)
	if projection.bytes > maxProjectionBytes {
		return inspectError(CodeTooLarge)
	}
	projection.providers = append(projection.providers, provider)
	return nil
}

func canonicalEndpointVisibility(providers []ProviderSnapshot) EndpointVisibility {
	for _, provider := range providers {
		if provider.ID != CustomEndpointName {
			continue
		}
		if provider.BaseURL != canonicalBaseURL() {
			return EndpointMisconfigured
		}
		if provider.Type == DesiredProviderType {
			return EndpointVisible
		}
		return EndpointMisconfigured
	}
	return EndpointAbsent
}

type routeRisk uint8

const (
	routeNoBypass routeRisk = iota
	routeUnknown
	routeMayBypass
)

func hostFallbackStatus(root *configNode) HostFallbackStatus {
	risk := routeNoBypass
	for _, key := range []string{"fallback_providers", "fallback_model"} {
		if node, exists := root.get(key); exists {
			risk = combineRisk(risk, fallbackNodeRisk(node))
		}
	}
	if auxiliary, exists := root.get("auxiliary"); exists {
		risk = combineRisk(risk, auxiliaryRisk(auxiliary))
	}
	if compression, exists := root.get("compression"); exists {
		risk = combineRisk(risk, legacyCompressionRisk(compression))
	}

	switch risk {
	case routeMayBypass:
		return HostFallbackMayBypass
	case routeUnknown:
		return HostFallbackUnknown
	default:
		return HostFallbackNoBypass
	}
}

func fallbackNodeRisk(node *configNode) routeRisk {
	if node == nil || node.kind == nodeNull {
		return routeNoBypass
	}
	switch node.kind {
	case nodeMapping:
		if len(node.mapping) == 0 {
			return routeNoBypass
		}
		return routeEntryRisk(node)
	case nodeSequence:
		risk := routeNoBypass
		for _, entry := range node.sequence {
			risk = combineRisk(risk, routeEntryRisk(entry))
		}
		return risk
	default:
		return routeUnknown
	}
}

func auxiliaryRisk(node *configNode) routeRisk {
	if node == nil || node.kind == nodeNull {
		return routeNoBypass
	}
	if node.kind != nodeMapping {
		return routeUnknown
	}
	risk := routeNoBypass
	for _, entry := range node.mapping {
		switch entry.key {
		case "transient_retries", "stream_only_base_urls":
			continue
		}
		if entry.value.kind == nodeNull {
			continue
		}
		if entry.value.kind != nodeMapping {
			risk = combineRisk(risk, routeUnknown)
			continue
		}
		risk = combineRisk(risk, routeEntryRisk(entry.value))
	}
	return risk
}

func legacyCompressionRisk(node *configNode) routeRisk {
	if node == nil || node.kind == nodeNull {
		return routeNoBypass
	}
	if node.kind != nodeMapping {
		return routeUnknown
	}
	for _, key := range []string{"provider", "base_url", "model"} {
		if _, exists := node.get(key); exists {
			return routeEntryRisk(node)
		}
	}
	return routeNoBypass
}

func routeEntryRisk(node *configNode) routeRisk {
	if node == nil || node.kind != nodeMapping {
		return routeUnknown
	}
	provider, providerPresent, providerValid := routeString(node, []string{"provider"})
	baseURL, basePresent, baseValid := routeString(node, []string{"base_url", "api", "url"})
	model, modelPresent, modelValid := routeString(node, []string{"model", "default_model"})
	if !providerValid || !baseValid || !modelValid {
		return routeUnknown
	}
	if dynamicRouteValue(provider) || dynamicRouteValue(baseURL) {
		return routeUnknown
	}

	provider = strings.ToLower(strings.TrimSpace(provider))
	baseURL = normalizeBaseURL(baseURL)
	switch {
	case providerPresent && provider != "" && provider != CustomEndpointName:
		return routeMayBypass
	case basePresent && baseURL != "" && baseURL != canonicalBaseURL():
		return routeMayBypass
	case provider == CustomEndpointName:
		if !basePresent || baseURL == "" || baseURL == canonicalBaseURL() {
			return routeNoBypass
		}
		return routeMayBypass
	case baseURL == canonicalBaseURL():
		return routeNoBypass
	case modelPresent && strings.TrimSpace(model) != "":
		return routeUnknown
	case providerPresent || basePresent:
		return routeUnknown
	default:
		return routeNoBypass
	}
}

func routeString(node *configNode, keys []string) (string, bool, bool) {
	value, present, err := optionalString(node, keys, maxURLBytes)
	return value, present, err == nil
}

func combineRisk(first, second routeRisk) routeRisk {
	if first > second {
		return first
	}
	return second
}

func normalizeBaseURL(value string) string {
	return strings.TrimRight(strings.TrimSpace(value), "/")
}

func dynamicRouteValue(value string) bool {
	return strings.Contains(value, "${") ||
		strings.Contains(value, "{{") ||
		strings.Contains(value, "{%")
}

func aggregateHostFallback(yamlStatus, jsonStatus HostFallbackStatus) HostFallbackStatus {
	if yamlStatus == HostFallbackMayBypass || jsonStatus == HostFallbackMayBypass {
		return HostFallbackMayBypass
	}
	if yamlStatus == HostFallbackUnknown || jsonStatus == HostFallbackUnknown {
		return HostFallbackUnknown
	}
	return HostFallbackNoBypass
}
