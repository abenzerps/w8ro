package hermes

import "testing"

func TestEndpointVisibility(t *testing.T) {
	t.Parallel()

	for name, testCase := range map[string]struct {
		providers []ProviderSnapshot
		want      EndpointVisibility
	}{
		"absent": {
			[]ProviderSnapshot{{ID: "antigravity", BaseURL: canonicalBaseURL()}},
			EndpointAbsent,
		},
		"canonical": {
			[]ProviderSnapshot{{
				ID:      "w8ro.com",
				Type:    DesiredProviderType,
				BaseURL: canonicalBaseURL(),
			}},
			EndpointVisible,
		},
		"empty type": {
			[]ProviderSnapshot{{
				ID:      "w8ro.com",
				Type:    "",
				BaseURL: canonicalBaseURL(),
			}},
			EndpointMisconfigured,
		},
		"type openai": {
			[]ProviderSnapshot{{
				ID:      "w8ro.com",
				Type:    "openai",
				BaseURL: canonicalBaseURL(),
			}},
			EndpointMisconfigured,
		},
		"type openai-compatible": {
			[]ProviderSnapshot{{
				ID:      "w8ro.com",
				Type:    "openai-compatible",
				BaseURL: canonicalBaseURL(),
			}},
			EndpointMisconfigured,
		},
		"trailing slash": {
			[]ProviderSnapshot{{
				ID:      "w8ro.com",
				Type:    DesiredProviderType,
				BaseURL: canonicalBaseURL() + "/",
			}},
			EndpointMisconfigured,
		},
		"wrong url": {
			[]ProviderSnapshot{{
				ID:      "w8ro.com",
				Type:    DesiredProviderType,
				BaseURL: "http://127.0.0.1:9999/v1",
			}},
			EndpointMisconfigured,
		},
		"wrong type": {
			[]ProviderSnapshot{{
				ID:      "w8ro.com",
				Type:    "other",
				BaseURL: canonicalBaseURL(),
			}},
			EndpointMisconfigured,
		},
	} {
		t.Run(name, func(t *testing.T) {
			if got := canonicalEndpointVisibility(testCase.providers); got != testCase.want {
				t.Fatalf("canonicalEndpointVisibility() = %q, want %q", got, testCase.want)
			}
		})
	}
}

func TestHostFallbackTriState(t *testing.T) {
	t.Parallel()

	for name, testCase := range map[string]struct {
		content string
		want    HostFallbackStatus
	}{
		"no settings": {
			"providers: {}\n",
			HostFallbackNoBypass,
		},
		"explicit w8ro.com": {`
fallback_providers:
  - provider: w8ro.com
    model: sentinel
    base_url: http://127.0.0.1:8765/v1
auxiliary:
  compression:
    provider: w8ro.com
    model: sentinel
`, HostFallbackNoBypass},
		"fallback may bypass": {`
fallback_model:
  provider: other
  model: sentinel
`, HostFallbackMayBypass},
		"auxiliary auto may bypass": {`
auxiliary:
  vision:
    provider: auto
    model: sentinel
`, HostFallbackMayBypass},
		"legacy compression may bypass": {`
compression:
  provider: other
  model: sentinel
`, HostFallbackMayBypass},
		"dynamic unknown": {`
fallback_providers:
  - provider: "${SENTINEL_PROVIDER}"
    model: sentinel
`, HostFallbackUnknown},
		"malformed unknown": {`
fallback_providers:
  - sentinel
`, HostFallbackUnknown},
		"model without route unknown": {`
auxiliary:
  compression:
    model: sentinel
`, HostFallbackUnknown},
	} {
		t.Run(name, func(t *testing.T) {
			root, err := parseYAML([]byte(testCase.content))
			if err != nil {
				t.Fatalf("parseYAML() error = %v", err)
			}
			if got := hostFallbackStatus(root); got != testCase.want {
				t.Fatalf("hostFallbackStatus() = %q, want %q", got, testCase.want)
			}
		})
	}
}
