package hermes

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
)

func newPlatformPort(adapter *Adapter) (app.PlatformPort, error) {
	if adapter == nil {
		return nil, translatePlatformError(inspectError(CodeUnavailable))
	}
	return &platformPort{adapter: adapter}, nil
}

func TestPlatformPortProjectsHermesInspectionAndPlanWithoutSourceFacts(t *testing.T) {
	t.Parallel()

	port, err := newPlatformPort(mustAdapter(t, t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	descriptor := port.Descriptor()
	if descriptor.ID != PlatformID || descriptor.DisplayName != DisplayName ||
		descriptor.CustomEndpointName != CustomEndpointName ||
		descriptor.Protocol != Protocol || descriptor.Validate() != nil {
		t.Fatalf("descriptor = %+v", descriptor)
	}

	inspection, err := port.Inspect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	inspectionView := inspection.View()
	if inspectionView.Validate() != nil ||
		inspectionView.PlatformID != PlatformID ||
		inspectionView.Presence != app.PlatformPresenceAbsent ||
		inspectionView.EndpointVisibility != app.PlatformEndpointAbsent ||
		inspectionView.HostFallback == nil ||
		*inspectionView.HostFallback != app.PlatformHostFallbackUnknown {
		t.Fatalf("inspection view = %+v", inspectionView)
	}

	plan, err := port.Plan(inspection, app.PlatformDesiredConnected)
	if err != nil {
		t.Fatal(err)
	}
	planView := plan.View()
	if planView.Validate() != nil || planView.PlatformID != PlatformID ||
		planView.DesiredState != app.PlatformDesiredConnected ||
		planView.Disposition != app.PlatformPlanReconcileRequired ||
		planView.EndpointOperation != app.PlatformEndpointEnsure ||
		planView.OwnedEndpoint != CustomEndpointName ||
		planView.CredentialIntent != app.PlatformCredentialEnsurePresent {
		t.Fatalf("plan view = %+v", planView)
	}
}

func TestPlatformPortRejectsForeignOpaqueCarriersWithStableHermesCodes(t *testing.T) {
	t.Parallel()

	port, err := newPlatformPort(mustAdapter(t, t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	foreignInspection := foreignPlatformInspection{view: app.PlatformInspectionView{
		PlatformID:         PlatformID,
		Presence:           app.PlatformPresenceAbsent,
		EndpointVisibility: app.PlatformEndpointAbsent,
		HostFallback:       applicationHostFallback(app.PlatformHostFallbackUnknown),
	}}
	_, err = port.Plan(foreignInspection, app.PlatformDesiredDisconnected)
	assertTranslatedPlatformCode(t, err, CodePlanInvalid)

	foreignPlan := foreignPlatformPlan{view: app.PlatformPlanView{
		PlatformID:        PlatformID,
		DesiredState:      app.PlatformDesiredDisconnected,
		Disposition:       app.PlatformPlanNoOp,
		EndpointOperation: app.PlatformEndpointRemove,
		OwnedEndpoint:     CustomEndpointName,
		CredentialIntent:  app.PlatformCredentialRemoveWithEndpoint,
	}}
	_, err = port.Apply(context.Background(), foreignPlan, portCoordinatorStub{})
	assertTranslatedPlatformCode(t, err, CodeApplyInvalid)
}

func TestPlatformPortPreservesHomePrevalidationCodes(t *testing.T) {
	t.Parallel()

	t.Run("missing_home", func(t *testing.T) {
		port, err := newPlatformPort(mustAdapter(t, t.TempDir()))
		if err != nil {
			t.Fatal(err)
		}
		inspection, err := port.Inspect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		plan, err := port.Plan(inspection, app.PlatformDesiredConnected)
		if err != nil {
			t.Fatal(err)
		}
		_, err = port.Apply(context.Background(), plan, portCoordinatorStub{})
		assertTranslatedPlatformCode(t, err, CodeHomeMissing)
	})

	t.Run("unsafe_home", func(t *testing.T) {
		home := t.TempDir()
		writeHermesConfig(t, home, "config.yaml", "providers: {}\n")
		port, err := newPlatformPort(mustAdapter(t, home))
		if err != nil {
			t.Fatal(err)
		}
		inspection, err := port.Inspect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		plan, err := port.Plan(inspection, app.PlatformDesiredConnected)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(filepath.Join(home, ".hermes"), 0o755); err != nil {
			t.Fatal(err)
		}
		_, err = port.Apply(context.Background(), plan, portCoordinatorStub{})
		assertTranslatedPlatformCode(t, err, CodeHomeUnsafe)
	})
}

func TestPlatformRegistrationIsExplicitAndDefensivelyConstructed(t *testing.T) {
	t.Parallel()

	first := PlatformRegistration()
	if first.Factory == nil || first.Descriptor.Validate() != nil ||
		first.Descriptor.ID != PlatformID {
		t.Fatalf("registration = %+v", first.Descriptor)
	}
	first.Descriptor.Capabilities[0] = "mutated"
	second := PlatformRegistration()
	if second.Descriptor.Capabilities[0] != app.PlatformCapabilityInspect {
		t.Fatalf("registration retained mutation: %+v", second.Descriptor)
	}
}

type foreignPlatformInspection struct {
	view app.PlatformInspectionView
}

func (inspection foreignPlatformInspection) View() app.PlatformInspectionView {
	return inspection.view
}

type foreignPlatformPlan struct {
	view app.PlatformPlanView
}

func (plan foreignPlatformPlan) View() app.PlatformPlanView {
	return plan.view
}

type portCoordinatorStub struct{}

func (portCoordinatorStub) WithGatewayKey(
	context.Context,
	string,
	func(*app.PlatformGatewayKey) error,
	func() (*app.PlatformGatewayKey, error),
	func(*app.PlatformGatewayKey, app.PlatformCredentialAction) error,
) (app.PlatformCredentialAction, error) {
	return app.PlatformCredentialReused, nil
}

func (portCoordinatorStub) RemoveGatewayKeyAfter(
	context.Context,
	string,
	func() error,
) (app.PlatformCredentialAction, error) {
	return app.PlatformCredentialUnchanged, nil
}

func assertTranslatedPlatformCode(t *testing.T, err error, expected Code) {
	t.Helper()
	var translated *app.PlatformError
	if !errors.As(err, &translated) || string(translated.Code()) != string(expected) {
		t.Fatalf("translated error = %v, want code %q", err, expected)
	}
	var source *Error
	if !errors.As(err, &source) || source.Code() != expected {
		t.Fatalf("source error = %v, want code %q", err, expected)
	}
}

func TestPlanAndSourcePreconditionRedactFormatting(t *testing.T) {
	t.Parallel()

	source := SourcePrecondition{
		Presence:            PresencePresent,
		ConfigPath:          "/sentinel/private/home/.hermes/config.yaml",
		RawSHA256:           [32]byte{1, 2, 3, 4},
		SecondaryConfigPath: "/sentinel/private/home/.hermes/config.json",
		SecondaryRawSHA256:  [32]byte{5, 6, 7, 8},
		Dual:                true,
		EndpointVisibility:  EndpointVisible,
		HostFallback:        HostFallbackNoBypass,
	}
	plan := Plan{
		DesiredState: DesiredConnected,
		Disposition:  PlanReconcileRequired,
		Source:       source,
	}

	for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
		if got := fmt.Sprintf(verb, source); got != "[REDACTED]" {
			t.Fatalf("fmt.Sprintf(%q, source) = %q, want [REDACTED]", verb, got)
		}
		if got := fmt.Sprintf(verb, plan); got != "[REDACTED]" {
			t.Fatalf("fmt.Sprintf(%q, plan) = %q, want [REDACTED]", verb, got)
		}
	}
	if source.String() != "[REDACTED]" || source.GoString() != "[REDACTED]" {
		t.Fatal("SourcePrecondition String/GoString did not redact")
	}
	if plan.String() != "[REDACTED]" || plan.GoString() != "[REDACTED]" {
		t.Fatal("Plan String/GoString did not redact")
	}
}

func TestPlatformPortDescriptorDeclaresExactModelSyncErrorCodes(t *testing.T) {
	t.Parallel()

	want := []app.PlatformErrorCode{
		"hermes_inspect_unavailable",
		"hermes_inspect_invalid",
		"hermes_inspect_too_large",
		"hermes_inspect_unsupported",
		"hermes_directory_unsafe",
		"hermes_home_unsafe",
		"hermes_apply_stale",
		"hermes_apply_unavailable",
		"hermes_apply_unsupported",
		"hermes_apply_uncertain",
		"hermes_apply_verification_failed",
		"hermes_apply_partial_mutation",
	}
	descriptor := PlatformRegistration().Descriptor
	if err := descriptor.Validate(); err != nil {
		t.Fatalf("descriptor.Validate() = %v", err)
	}
	if len(descriptor.ModelSyncErrorCodes) != len(want) {
		t.Fatalf("ModelSyncErrorCodes len = %d, want %d", len(descriptor.ModelSyncErrorCodes), len(want))
	}
	for index := range want {
		if descriptor.ModelSyncErrorCodes[index] != want[index] {
			t.Fatalf("ModelSyncErrorCodes[%d] = %q, want %q", index, descriptor.ModelSyncErrorCodes[index], want[index])
		}
	}
	descriptor.ModelSyncErrorCodes[0] = "hermes_mutated"
	if fresh := PlatformRegistration().Descriptor; fresh.ModelSyncErrorCodes[0] != want[0] {
		t.Fatal("PlatformRegistration retained caller mutation to ModelSyncErrorCodes")
	}
	allowlist, err := PlatformRegistration().Descriptor.SyncCodeAllowlist()
	if err != nil {
		t.Fatal(err)
	}
	for _, excluded := range []app.PlatformErrorCode{
		"hermes_plan_invalid", "hermes_apply_invalid", "hermes_home_missing", "hermes_unknown",
	} {
		if allowlist.Permits(excluded) {
			t.Fatalf("hermes allowlist unexpectedly permitted %s", excluded)
		}
	}
}
