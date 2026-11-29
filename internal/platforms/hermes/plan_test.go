package hermes

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const planCredentialSentinel = "SENTINEL_PLAN_CREDENTIAL_MUST_NOT_ESCAPE"

func TestPlanConnectedCanonicalSecretFreeShape(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	adapter := mustAdapter(t, home)
	inspected := snapshotResult(Snapshot{
		ConfigPath: filepath.Join(home, ".hermes", "config.yaml"),
		Providers: []ProviderSnapshot{{
			ID:           "sentinel-provider",
			Type:         planCredentialSentinel,
			BaseURL:      planCredentialSentinel,
			DefaultModel: planCredentialSentinel,
			Source:       ProviderSourceYAML,
		}},
		EndpointVisibility: EndpointVisible,
		HostFallback:       HostFallbackMayBypass,
		RawSHA256:          sha256.Sum256([]byte("sentinel-config")),
	})

	plan, err := adapter.Plan(inspected, DesiredConnected)
	if err != nil {
		t.Fatalf("Plan() error = %v", err)
	}
	if plan.DesiredState != DesiredConnected ||
		plan.Disposition != PlanReconcileRequired ||
		plan.Endpoint.Operation != EndpointEnsure ||
		plan.Endpoint.PlatformKey != PlatformKeyEnsurePresent ||
		plan.Endpoint.Provider != (ProviderSnapshot{
			ID:      CustomEndpointName,
			Type:    DesiredProviderType,
			BaseURL: canonicalBaseURL(),
		}) {
		t.Fatalf("plan = %+v", plan)
	}
	if plan.Endpoint.Provider.DefaultModel != "" {
		t.Fatalf("connected plan overrides Hermes default model: %+v", plan.Endpoint.Provider)
	}
	if plan.Source.Presence != PresencePresent ||
		plan.Source.ConfigPath != filepath.Join(home, ".hermes", "config.yaml") ||
		plan.Source.RawSHA256 != sha256.Sum256([]byte("sentinel-config")) ||
		plan.Source.EndpointVisibility != EndpointVisible ||
		plan.Source.HostFallback != HostFallbackMayBypass {
		t.Fatalf("source = %+v", plan.Source)
	}
	rendered := fmt.Sprintf("%+v", plan)
	renderedLower := strings.ToLower(rendered)
	if strings.Contains(rendered, planCredentialSentinel) ||
		strings.Contains(renderedLower, "api_key") ||
		strings.Contains(renderedLower, "platform_key") {
		t.Fatal("Plan retained credential or raw provider detail")
	}

	second, err := adapter.Plan(inspected, DesiredConnected)
	if err != nil {
		t.Fatalf("second Plan() error = %v", err)
	}
	if second != plan {
		t.Fatalf("Plan is not deterministic:\nfirst=%+v\nsecond=%+v", plan, second)
	}
}

func TestPlanDisconnectedScopedRemovalAndNoOp(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	adapter := mustAdapter(t, home)
	for name, testCase := range rangePlanDisconnectCases() {
		t.Run(name, func(t *testing.T) {
			inspected := presentPlanInspection(home, testCase.visibility)
			plan, err := adapter.Plan(inspected, DesiredDisconnected)
			if err != nil {
				t.Fatalf("Plan() error = %v", err)
			}
			if plan.DesiredState != DesiredDisconnected ||
				plan.Disposition != testCase.disposition ||
				plan.Endpoint.Operation != EndpointRemove ||
				plan.Endpoint.PlatformKey != PlatformKeyRemoveWithEndpoint ||
				plan.Endpoint.Provider != (ProviderSnapshot{ID: CustomEndpointName}) {
				t.Fatalf("plan = %+v", plan)
			}
			if plan.Endpoint.Provider.Type != "" ||
				plan.Endpoint.Provider.BaseURL != "" ||
				plan.Endpoint.Provider.DefaultModel != "" {
				t.Fatalf("remove plan carries non-owned provider shape: %+v", plan.Endpoint.Provider)
			}
		})
	}

	t.Run("typed absent", func(t *testing.T) {
		plan, err := adapter.Plan(absentResult(), DesiredDisconnected)
		if err != nil {
			t.Fatalf("Plan() error = %v", err)
		}
		if plan.Disposition != PlanNoOp ||
			plan.Source.Presence != PresenceAbsent ||
			plan.Source.ConfigPath != filepath.Join(home, ".hermes", "config.yaml") ||
			!zeroSHA256(plan.Source.RawSHA256) ||
			plan.Source.EndpointVisibility != EndpointAbsent ||
			plan.Source.HostFallback != HostFallbackUnknown {
			t.Fatalf("absent plan = %+v", plan)
		}
		second, err := adapter.Plan(absentResult(), DesiredDisconnected)
		if err != nil {
			t.Fatalf("second Plan() error = %v", err)
		}
		if second != plan {
			t.Fatalf("absent disconnected plan is not idempotent: %+v != %+v", plan, second)
		}
	})
}

func rangePlanDisconnectCases() map[string]struct {
	visibility  EndpointVisibility
	disposition PlanDisposition
} {
	return map[string]struct {
		visibility  EndpointVisibility
		disposition PlanDisposition
	}{
		"visible": {
			visibility:  EndpointVisible,
			disposition: PlanReconcileRequired,
		},
		"misconfigured": {
			visibility:  EndpointMisconfigured,
			disposition: PlanReconcileRequired,
		},
		"already absent": {
			visibility:  EndpointAbsent,
			disposition: PlanNoOp,
		},
	}
}

func TestPlanSourcePreconditionCurrentAndStale(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	adapter := mustAdapter(t, home)
	plan, err := adapter.Plan(
		presentPlanInspection(home, EndpointVisible),
		DesiredConnected,
	)
	if err != nil {
		t.Fatalf("Plan() error = %v", err)
	}
	if got := plan.ClassifySource(plan.Source); got != SourceCurrent {
		t.Fatalf("ClassifySource(exact) = %q", got)
	}

	mutations := map[string]func(SourcePrecondition) SourcePrecondition{
		"presence": func(value SourcePrecondition) SourcePrecondition {
			value.Presence = PresenceAbsent
			return value
		},
		"path": func(value SourcePrecondition) SourcePrecondition {
			value.ConfigPath = filepath.Join(home, ".hermes", "config.json")
			return value
		},
		"hash": func(value SourcePrecondition) SourcePrecondition {
			value.RawSHA256 = sha256.Sum256([]byte("changed"))
			return value
		},
		"visibility": func(value SourcePrecondition) SourcePrecondition {
			value.EndpointVisibility = EndpointMisconfigured
			return value
		},
		"fallback": func(value SourcePrecondition) SourcePrecondition {
			value.HostFallback = HostFallbackUnknown
			return value
		},
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			if got := plan.ClassifySource(mutate(plan.Source)); got != SourceStale {
				t.Fatalf("ClassifySource(changed %s) = %q", name, got)
			}
		})
	}
}

func TestPlanRejectsMalformedInput(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	adapter := mustAdapter(t, home)
	valid := presentPlanInspection(home, EndpointVisible)

	tests := map[string]struct {
		adapter   *Adapter
		inspected InspectResult
		desired   DesiredState
	}{
		"nil adapter": {
			adapter:   nil,
			inspected: valid,
			desired:   DesiredConnected,
		},
		"invalid desired": {
			adapter:   adapter,
			inspected: valid,
			desired:   "invalid",
		},
		"zero inspection": {
			adapter:   adapter,
			inspected: InspectResult{},
			desired:   DesiredConnected,
		},
		"relative path": {
			adapter: adapter,
			inspected: snapshotResult(planSnapshot(
				"relative/config.yaml",
				EndpointVisible,
				HostFallbackNoBypass,
				sha256.Sum256([]byte("source")),
			)),
			desired: DesiredConnected,
		},
		"foreign path": {
			adapter: adapter,
			inspected: snapshotResult(planSnapshot(
				filepath.Join(t.TempDir(), ".hermes", "config.yaml"),
				EndpointVisible,
				HostFallbackNoBypass,
				sha256.Sum256([]byte("source")),
			)),
			desired: DesiredConnected,
		},
		"zero hash": {
			adapter: adapter,
			inspected: snapshotResult(planSnapshot(
				filepath.Join(home, ".hermes", "config.yaml"),
				EndpointVisible,
				HostFallbackNoBypass,
				[32]byte{},
			)),
			desired: DesiredConnected,
		},
		"invalid visibility": {
			adapter: adapter,
			inspected: snapshotResult(planSnapshot(
				filepath.Join(home, ".hermes", "config.yaml"),
				"invalid",
				HostFallbackNoBypass,
				sha256.Sum256([]byte("source")),
			)),
			desired: DesiredConnected,
		},
		"invalid fallback": {
			adapter: adapter,
			inspected: snapshotResult(planSnapshot(
				filepath.Join(home, ".hermes", "config.yaml"),
				EndpointVisible,
				"invalid",
				sha256.Sum256([]byte("source")),
			)),
			desired: DesiredConnected,
		},
		"malformed absent": {
			adapter: adapter,
			inspected: InspectResult{
				presence: PresenceAbsent,
				snapshot: Snapshot{ConfigPath: planCredentialSentinel},
			},
			desired: DesiredDisconnected,
		},
	}
	for name, testCase := range tests {
		t.Run(name, func(t *testing.T) {
			// A known unsupported fact must not mask invalid carrier/source/desired.
			testCase.inspected.unsupportedConfig = true
			_, err := testCase.adapter.Plan(testCase.inspected, testCase.desired)
			var classified *Error
			if !errors.As(err, &classified) || classified.Code() != CodePlanInvalid {
				t.Fatalf("Plan() error = %v", err)
			}
			if strings.Contains(err.Error(), planCredentialSentinel) {
				t.Fatal("Plan error leaked sentinel detail")
			}
		})
	}
}

func TestPlanDoesNotTouchFilesystem(t *testing.T) {
	t.Parallel()

	home := filepath.Join(t.TempDir(), "absent-home")
	adapter, err := newAdapter(home)
	if err != nil {
		t.Fatalf("newAdapter() error = %v", err)
	}
	plan, err := adapter.Plan(absentResult(), DesiredConnected)
	if err != nil {
		t.Fatalf("Plan() error = %v", err)
	}
	if plan.Source.ConfigPath != filepath.Join(home, ".hermes", "config.yaml") {
		t.Fatalf("source path = %q", plan.Source.ConfigPath)
	}
	if _, err := os.Stat(home); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Plan touched filesystem: stat error = %v", err)
	}
}

func presentPlanInspection(home string, visibility EndpointVisibility) InspectResult {
	return snapshotResult(planSnapshot(
		filepath.Join(home, ".hermes", "config.yaml"),
		visibility,
		HostFallbackMayBypass,
		sha256.Sum256([]byte("source")),
	))
}

func planSnapshot(
	path string,
	visibility EndpointVisibility,
	fallback HostFallbackStatus,
	digest [32]byte,
) Snapshot {
	return Snapshot{
		ConfigPath:         path,
		EndpointVisibility: visibility,
		HostFallback:       fallback,
		RawSHA256:          digest,
	}
}
