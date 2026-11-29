package app

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/config"
	"github.com/abenzerps/w8ro/internal/core/accounts"
)

func TestPlatformConnectionNameGrammarIsIndependentOfIDs(t *testing.T) {
	for _, name := range []string{config.PlatformConnectionName, "a", "0", "a-b.c9", strings.Repeat("a", 63)} {
		if !validPlatformConnectionName(name) {
			t.Fatalf("valid connection name rejected: %q", name)
		}
		descriptor := platformDescriptorFixture()
		descriptor.CustomEndpointName = name
		if err := descriptor.Validate(); err != nil {
			t.Fatalf("descriptor rejected connection name %q: %v", name, err)
		}
		view := PlatformPlanView{
			PlatformID: descriptor.ID, OwnedEndpoint: name,
			DesiredState: PlatformDesiredConnected, Disposition: PlatformPlanReconcileRequired,
			EndpointOperation: PlatformEndpointEnsure, CredentialIntent: PlatformCredentialEnsurePresent,
		}
		if err := view.Validate(); err != nil {
			t.Fatalf("plan rejected connection name %q: %v", name, err)
		}
	}
	for _, name := range []string{
		"", strings.Repeat("a", 64), "W8ro.com", "w8ro..com", ".w8ro", "w8ro.",
		"w8ro.-com", "w8ro-.com", "-w8ro", "w8ro-", "w8ro_com", "w8ro/com", "w8ro com", "w8rö.com",
	} {
		if validPlatformConnectionName(name) {
			t.Fatalf("invalid connection name accepted: %q", name)
		}
		descriptor := platformDescriptorFixture()
		descriptor.CustomEndpointName = name
		assertPlatformCode(t, descriptor.Validate(), PlatformCodeRegistryInvalid)
		view := PlatformPlanView{PlatformID: descriptor.ID, OwnedEndpoint: name}
		assertPlatformCode(t, view.Validate(), PlatformCodePlanInvalid)
	}
	if _, err := ParsePlatformID(config.PlatformConnectionName); err == nil {
		t.Fatal("connection name accepted as PlatformID")
	}
	if _, err := accounts.ParseProviderID(config.PlatformConnectionName); err == nil {
		t.Fatal("connection name accepted as ProviderID")
	}
}

func TestPlatformRegistryRejectsInvalidAndDuplicateRegistrations(t *testing.T) {
	t.Parallel()

	valid := platformRegistrationFixture()
	tests := map[string][]PlatformRegistration{
		"empty":     nil,
		"duplicate": {valid, valid},
		"nil factory": {{
			Descriptor: valid.Descriptor,
		}},
		"unknown capability": {{
			Descriptor: PlatformDescriptor{
				ID:                 "platform-a",
				DisplayName:        "Platform A",
				CustomEndpointName: "w8ro.com",
				Protocol:           "sentinel protocol",
				Capabilities: []PlatformCapability{
					PlatformCapabilityInspect,
					PlatformCapabilityPlan,
					"unknown",
				},
			},
			Factory: valid.Factory,
		}},
	}
	for name, registrations := range tests {
		registrations := registrations
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			registry, err := NewPlatformRegistry(registrations)
			assertPlatformCode(t, err, PlatformCodeRegistryInvalid)
			if registry != nil {
				t.Fatal("invalid registration returned a registry")
			}
		})
	}
}

func TestPlatformRegistryDescriptorsAreSortedAndDefensivelyCopied(t *testing.T) {
	t.Parallel()

	first := platformRegistrationFixture()
	first.Descriptor.ID = "platform-z"
	first.Descriptor.DisplayName = "Platform Z"
	second := platformRegistrationFixture()
	registry, err := NewPlatformRegistry([]PlatformRegistration{first, second})
	if err != nil {
		t.Fatal(err)
	}

	first.Descriptor.Capabilities[0] = "mutated"
	descriptors := registry.Descriptors()
	if len(descriptors) != 2 || descriptors[0].ID != "platform-a" ||
		descriptors[1].ID != "platform-z" {
		t.Fatalf("descriptors = %+v", descriptors)
	}
	descriptors[0].Capabilities[0] = "mutated"
	again := registry.Descriptors()
	if again[0].Capabilities[0] != PlatformCapabilityInspect {
		t.Fatalf("descriptor retained caller mutation: %+v", again[0])
	}
}

func TestPlatformServiceReconcileUsesOneResolvedPortAndSecretFreeViews(t *testing.T) {
	t.Parallel()

	port := &platformPortStub{descriptor: platformDescriptorFixture()}
	registration := platformRegistrationFixture()
	registration.Factory = func() (PlatformPort, error) { return port, nil }
	registry, err := NewPlatformRegistry([]PlatformRegistration{registration})
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewPlatformService(registry, platformCoordinatorStub{})
	if err != nil {
		t.Fatal(err)
	}

	result, err := service.Reconcile(
		context.Background(),
		"platform-a",
		PlatformDesiredConnected,
	)
	if err != nil {
		t.Fatal(err)
	}
	if port.inspectCalls != 1 || port.planCalls != 1 || port.applyCalls != 1 {
		t.Fatalf("calls = inspect:%d plan:%d apply:%d", port.inspectCalls, port.planCalls, port.applyCalls)
	}
	if result.PlatformID != "platform-a" || result.Status != PlatformApplyNoOp ||
		result.EndpointVisibility != PlatformEndpointVisible ||
		result.CredentialAction != PlatformCredentialReused {
		t.Fatalf("result = %+v", result)
	}

	descriptor, err := service.Descriptor("platform-a")
	if err != nil || descriptor.ID != "platform-a" {
		t.Fatalf("descriptor = %+v, err = %v", descriptor, err)
	}
	if _, err := service.Descriptor("unknown"); err == nil {
		t.Fatal("unknown platform resolved")
	}
}

func TestPlatformServiceRejectsTypedNilPortAndForeignCarrierFacts(t *testing.T) {
	t.Parallel()

	t.Run("typed nil port", func(t *testing.T) {
		var port *platformPortStub
		registration := platformRegistrationFixture()
		registration.Factory = func() (PlatformPort, error) { return port, nil }
		registry, err := NewPlatformRegistry([]PlatformRegistration{registration})
		if err != nil {
			t.Fatal(err)
		}
		service, err := NewPlatformService(registry, platformCoordinatorStub{})
		assertPlatformCode(t, err, PlatformCodeUnavailable)
		if service != nil {
			t.Fatal("typed nil port produced a service")
		}
	})

	t.Run("descriptor mismatch", func(t *testing.T) {
		registration := platformRegistrationFixture()
		registration.Factory = func() (PlatformPort, error) {
			descriptor := platformDescriptorFixture()
			descriptor.DisplayName = "Different"
			return &platformPortStub{descriptor: descriptor}, nil
		}
		registry, err := NewPlatformRegistry([]PlatformRegistration{registration})
		if err != nil {
			t.Fatal(err)
		}
		service, err := NewPlatformService(registry, platformCoordinatorStub{})
		assertPlatformCode(t, err, PlatformCodeUnavailable)
		if service != nil {
			t.Fatal("descriptor mismatch produced a service")
		}
	})

	t.Run("foreign platform inspection", func(t *testing.T) {
		registration := platformRegistrationFixture()
		registry, err := NewPlatformRegistry([]PlatformRegistration{registration})
		if err != nil {
			t.Fatal(err)
		}
		service, err := NewPlatformService(registry, platformCoordinatorStub{})
		if err != nil {
			t.Fatal(err)
		}
		_, err = service.Plan("platform-a", platformInspectionStub{view: PlatformInspectionView{
			PlatformID:         "platform-b",
			Presence:           PlatformPresencePresent,
			EndpointVisibility: PlatformEndpointVisible,
			HostFallback:       platformHostFallbackPointer(PlatformHostFallbackNoBypass),
		}}, PlatformDesiredConnected)
		assertPlatformCode(t, err, PlatformCodePlanInvalid)
	})
}

func TestPlatformInspectionHostFallbackCapabilityValidationAndClone(t *testing.T) {
	t.Parallel()

	withoutCapability := PlatformInspectionView{
		PlatformID:         "platform-a",
		Presence:           PlatformPresencePresent,
		EndpointVisibility: PlatformEndpointVisible,
	}
	if err := withoutCapability.Validate(); err != nil {
		t.Fatalf("nil host fallback rejected: %v", err)
	}

	for _, value := range []PlatformHostFallbackStatus{
		PlatformHostFallbackNoBypass,
		PlatformHostFallbackMayBypass,
		PlatformHostFallbackUnknown,
	} {
		view := withoutCapability
		view.HostFallback = platformHostFallbackPointer(value)
		if err := view.Validate(); err != nil {
			t.Fatalf("host fallback %q rejected: %v", value, err)
		}
	}

	absent := PlatformInspectionView{
		PlatformID:         "platform-a",
		Presence:           PlatformPresenceAbsent,
		EndpointVisibility: PlatformEndpointAbsent,
		HostFallback:       platformHostFallbackPointer(PlatformHostFallbackUnknown),
	}
	if err := absent.Validate(); err != nil {
		t.Fatalf("absent unknown host fallback rejected: %v", err)
	}
	absent.HostFallback = platformHostFallbackPointer(PlatformHostFallbackNoBypass)
	if err := absent.Validate(); err == nil {
		t.Fatal("absent non-unknown host fallback accepted")
	}

	invalid := withoutCapability
	invalid.HostFallback = platformHostFallbackPointer("invalid")
	if err := invalid.Validate(); err == nil {
		t.Fatal("invalid host fallback accepted")
	}

	original := withoutCapability
	original.HostFallback = platformHostFallbackPointer(PlatformHostFallbackMayBypass)
	clone := clonePlatformInspectionView(original)
	if clone.HostFallback == original.HostFallback ||
		clone.HostFallback == nil || *clone.HostFallback != PlatformHostFallbackMayBypass {
		t.Fatalf("host fallback clone = original:%p clone:%p value:%v", original.HostFallback, clone.HostFallback, clone.HostFallback)
	}
	*clone.HostFallback = PlatformHostFallbackNoBypass
	if *original.HostFallback != PlatformHostFallbackMayBypass {
		t.Fatal("host fallback clone shared caller pointer")
	}
}

func platformDescriptorFixture() PlatformDescriptor {
	return PlatformDescriptor{
		ID:                 "platform-a",
		DisplayName:        "Platform A",
		CustomEndpointName: "w8ro.com",
		Protocol:           "sentinel protocol",
		Capabilities: []PlatformCapability{
			PlatformCapabilityInspect,
			PlatformCapabilityPlan,
			PlatformCapabilityApply,
		},
	}
}

func platformHostFallbackPointer(value PlatformHostFallbackStatus) *PlatformHostFallbackStatus {
	return &value
}

func platformRegistrationFixture() PlatformRegistration {
	descriptor := platformDescriptorFixture()
	return PlatformRegistration{
		Descriptor: descriptor,
		Factory: func() (PlatformPort, error) {
			return &platformPortStub{descriptor: platformDescriptorFixture()}, nil
		},
	}
}

type platformInspectionStub struct {
	view PlatformInspectionView
}

func (inspection platformInspectionStub) View() PlatformInspectionView {
	return clonePlatformInspectionView(inspection.view)
}

type platformPlanStub struct {
	view PlatformPlanView
}

func (plan platformPlanStub) View() PlatformPlanView {
	return plan.view
}

type platformPortStub struct {
	descriptor   PlatformDescriptor
	inspectCalls int
	planCalls    int
	applyCalls   int
}

func (port *platformPortStub) Descriptor() PlatformDescriptor {
	return clonePlatformDescriptor(port.descriptor)
}

func (port *platformPortStub) Inspect(context.Context) (PlatformInspection, error) {
	port.inspectCalls++
	return platformInspectionStub{view: PlatformInspectionView{
		PlatformID:         port.descriptor.ID,
		Presence:           PlatformPresencePresent,
		EndpointVisibility: PlatformEndpointVisible,
		HostFallback:       platformHostFallbackPointer(PlatformHostFallbackNoBypass),
	}}, nil
}

func (port *platformPortStub) Plan(
	inspection PlatformInspection,
	desired PlatformDesiredState,
) (PlatformPlan, error) {
	port.planCalls++
	if inspection == nil {
		return nil, errors.New("missing inspection")
	}
	return platformPlanStub{view: PlatformPlanView{
		PlatformID:        port.descriptor.ID,
		DesiredState:      desired,
		Disposition:       PlatformPlanReconcileRequired,
		EndpointOperation: PlatformEndpointEnsure,
		OwnedEndpoint:     port.descriptor.CustomEndpointName,
		CredentialIntent:  PlatformCredentialEnsurePresent,
	}}, nil
}

func (port *platformPortStub) Apply(
	context.Context,
	PlatformPlan,
	PlatformCredentialCoordinator,
) (PlatformApplyResult, error) {
	port.applyCalls++
	return PlatformApplyResult{
		PlatformID:         port.descriptor.ID,
		Status:             PlatformApplyNoOp,
		EndpointVisibility: PlatformEndpointVisible,
		CredentialAction:   PlatformCredentialReused,
	}, nil
}

type platformCoordinatorStub struct{}

func (platformCoordinatorStub) WithGatewayKey(
	context.Context,
	string,
	func(*PlatformGatewayKey) error,
	func() (*PlatformGatewayKey, error),
	func(*PlatformGatewayKey, PlatformCredentialAction) error,
) (PlatformCredentialAction, error) {
	return PlatformCredentialReused, nil
}

func (platformCoordinatorStub) RemoveGatewayKeyAfter(
	context.Context,
	string,
	func() error,
) (PlatformCredentialAction, error) {
	return PlatformCredentialUnchanged, nil
}

func assertPlatformCode(t *testing.T, err error, expected PlatformErrorCode) {
	t.Helper()
	var platformError *PlatformError
	if !errors.As(err, &platformError) || platformError.Code() != expected {
		t.Fatalf("error = %v, want code %q", err, expected)
	}
}

// Dynamic adapters borrow the coordinator without claiming model synchronization.
type connectionInspectionPort struct {
	*platformPortStub
	coordinator PlatformCredentialCoordinator
	calls       int
}

func (port *connectionInspectionPort) InspectConnection(_ context.Context, c PlatformCredentialCoordinator) (PlatformInspection, error) {
	port.calls++
	port.coordinator = c
	return platformInspectionStub{view: PlatformInspectionView{PlatformID: port.descriptor.ID, Presence: PlatformPresencePresent, EndpointVisibility: PlatformEndpointMisconfigured, ConnectionIssue: PlatformIssueKeyMissing}}, nil
}
func TestPlatformServiceUsesCredentialAwareInspectionWithoutStaticCapability(t *testing.T) {
	port := &connectionInspectionPort{platformPortStub: &platformPortStub{descriptor: platformDescriptorFixture()}}
	registry, err := NewPlatformRegistry([]PlatformRegistration{{Descriptor: port.Descriptor(), Factory: func() (PlatformPort, error) { return port, nil }}})
	if err != nil {
		t.Fatal(err)
	}
	c := &platformCoordinatorStub{}
	service, err := NewPlatformService(registry, c)
	if err != nil {
		t.Fatal(err)
	}
	value, err := service.Inspect(context.Background(), port.descriptor.ID)
	if err != nil || value.View().ConnectionIssue != PlatformIssueKeyMissing || port.calls != 1 || port.inspectCalls != 0 || port.coordinator != c {
		t.Fatalf("credential inspection was bypassed: %v", err)
	}
}
func TestPlatformConnectionIssueRejectsUnknownAndVisibleReasons(t *testing.T) {
	v := PlatformInspectionView{PlatformID: "platform-a", Presence: PlatformPresencePresent, EndpointVisibility: PlatformEndpointMisconfigured}
	for _, issue := range []PlatformConnectionIssue{PlatformIssueConfigUnsafe, PlatformIssueConfigInvalid, PlatformIssueKeyMissing, PlatformIssueKeyMismatch, PlatformIssueConfigPermissions} {
		v.ConnectionIssue = issue
		if v.Validate() != nil {
			t.Fatal("valid issue rejected")
		}
	}
	v.ConnectionIssue = "SENTINEL_PRIVATE_KEY"
	if v.Validate() == nil {
		t.Fatal("unbounded issue accepted")
	}
	v.ConnectionIssue = PlatformIssueKeyMismatch
	v.EndpointVisibility = PlatformEndpointVisible
	if v.Validate() == nil {
		t.Fatal("visible connection accepted a failure reason")
	}
}

func TestPlatformActionReasonsAreClosedAndOperationSpecific(t *testing.T) {
	for _, connected := range []PlatformActionBlockReason{"", PlatformActionUnsupportedConfigFormat, PlatformActionConfigConflict, PlatformActionModelsUnavailable, "SENTINEL_PRIVATE_KEY /private/config"} {
		for _, disconnected := range []PlatformActionBlockReason{"", PlatformActionUnsupportedConfigFormat, PlatformActionConfigConflict, PlatformActionModelsUnavailable, "SENTINEL_PRIVATE_KEY /private/config"} {
			view := PlatformInspectionView{PlatformID: "synthetic", Presence: PlatformPresencePresent, EndpointVisibility: PlatformEndpointVisible, ConnectedActionReason: connected, DisconnectedActionReason: disconnected}
			valid := connected != "SENTINEL_PRIVATE_KEY /private/config" && disconnected != "SENTINEL_PRIVATE_KEY /private/config" && disconnected != PlatformActionModelsUnavailable
			if (view.Validate() == nil) != valid {
				t.Fatalf("reason boundary: connected=%q disconnected=%q", connected, disconnected)
			}
		}
	}
}

func TestPlatformConfigInspectionBypassesHealth(t *testing.T) {
	port := &connectionInspectionPort{platformPortStub: &platformPortStub{descriptor: platformDescriptorFixture()}}
	registry, err := NewPlatformRegistry([]PlatformRegistration{{Descriptor: port.Descriptor(), Factory: func() (PlatformPort, error) { return port, nil }}})
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewPlatformService(registry, &platformCoordinatorStub{})
	if err != nil {
		t.Fatal(err)
	}
	value, err := service.InspectConfiguration(context.Background(), port.descriptor.ID)
	if err != nil || value.View().EndpointVisibility != PlatformEndpointVisible || port.calls != 0 || port.inspectCalls != 1 || port.coordinator != nil {
		t.Fatalf("config-only inspect: %v", err)
	}
}

func TestPlatformDescriptorModelSyncErrorCodesValidationCloneAndEquality(t *testing.T) {
	t.Parallel()

	dynamic := platformDescriptorFixture()
	dynamic.ModelSyncErrorCodes = []PlatformErrorCode{"platform_a_apply_stale"}
	assertPlatformCode(t, dynamic.Validate(), PlatformCodeRegistryInvalid)
	if _, err := dynamic.SyncCodeAllowlist(); err == nil {
		t.Fatal("dynamic platform built a sync allowlist")
	}

	staticBase := func(codes ...PlatformErrorCode) PlatformDescriptor {
		descriptor := platformDescriptorFixture()
		descriptor.Capabilities = append(descriptor.Capabilities, PlatformCapabilityStaticModelList)
		descriptor.ModelSyncErrorCodes = codes
		return descriptor
	}

	// Empty declared codes on a static-list platform remain valid (core-only allowlist).
	if err := staticBase().Validate(); err != nil {
		t.Fatalf("empty static codes rejected: %v", err)
	}

	// Hyphenated platform IDs map '-' to '_' for the required code prefix.
	valid := staticBase("platform_a_apply_stale", "platform_a_inspect_invalid")
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid static codes rejected: %v", err)
	}

	tooMany := make([]PlatformErrorCode, maxPlatformModelSyncErrorCodes+1)
	for index := range tooMany {
		tooMany[index] = PlatformErrorCode("platform_a_code_" + string(rune('a'+index/26)) + string(rune('a'+index%26)))
	}

	for name, codes := range map[string][]PlatformErrorCode{
		"invalid grammar":       {"UPPER_CASE"},
		"empty code":            {""},
		"duplicate code":        {"platform_a_apply_stale", "platform_a_apply_stale"},
		"core code":             {PlatformCodeModelSyncUnavailable},
		"core registry code":    {PlatformCodeRegistryInvalid},
		"client status code":    {PlatformModelSyncStatusUnavailable},
		"cross-platform prefix": {"hermes_apply_stale"},
		"bare prefix":           {"platform_a_"},
		"exceeds max":           tooMany,
	} {
		t.Run(name, func(t *testing.T) {
			descriptor := staticBase(codes...)
			assertPlatformCode(t, descriptor.Validate(), PlatformCodeRegistryInvalid)
		})
	}

	// Clone isolation and equality enforcement.
	cloned := clonePlatformDescriptor(valid)
	if !equalPlatformDescriptor(valid, cloned) {
		t.Fatal("cloned descriptor differed from source")
	}
	cloned.ModelSyncErrorCodes[0] = "platform_a_mutated"
	if valid.ModelSyncErrorCodes[0] != "platform_a_apply_stale" {
		t.Fatal("clone mutation leaked into source descriptor")
	}
	if equalPlatformDescriptor(valid, cloned) {
		t.Fatal("descriptors with different ModelSyncErrorCodes compared equal")
	}

	// Registry enforces defensive copy and port descriptor equality on ModelSyncErrorCodes.
	port := &platformPortStub{descriptor: valid}
	registry, err := NewPlatformRegistry([]PlatformRegistration{{
		Descriptor: valid,
		Factory:    func() (PlatformPort, error) { return port, nil },
	}})
	if err != nil {
		t.Fatal(err)
	}
	got := registry.Descriptors()
	got[0].ModelSyncErrorCodes[0] = "platform_a_mutated"
	if registry.Descriptors()[0].ModelSyncErrorCodes[0] != "platform_a_apply_stale" {
		t.Fatal("registry retained caller mutation to ModelSyncErrorCodes")
	}
	mismatchedPort := &platformPortStub{descriptor: staticBase("platform_a_other")}
	mismatchedRegistry, err := NewPlatformRegistry([]PlatformRegistration{{
		Descriptor: valid,
		Factory:    func() (PlatformPort, error) { return mismatchedPort, nil },
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mismatchedRegistry.newPort(valid.ID); err == nil {
		t.Fatal("registry accepted port with mismatched ModelSyncErrorCodes")
	}

	// Two different platforms claiming the same ModelSyncErrorCode must be rejected.
	hermesDesc := staticBase("hermes_apply_stale")
	hermesDesc.ID = "hermes"
	hermesDesc.DisplayName = "Hermes"
	hermesApplyDesc := staticBase("hermes_apply_stale")
	hermesApplyDesc.ID = "hermes-apply"
	hermesApplyDesc.DisplayName = "Hermes Apply"
	if hermesDesc.Validate() != nil || hermesApplyDesc.Validate() != nil {
		t.Fatal("fixture descriptors should each validate individually")
	}
	collidingRegistry, err := NewPlatformRegistry([]PlatformRegistration{
		{Descriptor: hermesDesc, Factory: func() (PlatformPort, error) { return &platformPortStub{descriptor: hermesDesc}, nil }},
		{Descriptor: hermesApplyDesc, Factory: func() (PlatformPort, error) { return &platformPortStub{descriptor: hermesApplyDesc}, nil }},
	})
	assertPlatformCode(t, err, PlatformCodeRegistryInvalid)
	if collidingRegistry != nil {
		t.Fatal("registry accepted cross-platform ModelSyncErrorCodes collision")
	}
}

type modelSyncOnlyPort struct {
	*platformPortStub
	inspectModelListCalls int
	inspectModelListErr   error
	coordinator           PlatformCredentialCoordinator
}

func (port *modelSyncOnlyPort) InspectModelList(_ context.Context, coordinator PlatformCredentialCoordinator) (PlatformInspection, error) {
	port.inspectModelListCalls++
	port.coordinator = coordinator
	if port.inspectModelListErr != nil {
		return nil, port.inspectModelListErr
	}
	return platformInspectionStub{view: PlatformInspectionView{
		PlatformID:         port.descriptor.ID,
		Presence:           PlatformPresencePresent,
		EndpointVisibility: PlatformEndpointVisible,
		ModelList:          PlatformModelListPending,
	}}, nil
}

func (port *modelSyncOnlyPort) SynchronizeModelList(context.Context, PlatformCredentialCoordinator) (PlatformModelListStatus, error) {
	return PlatformModelListCurrent, nil
}

type connectionAndModelSyncPort struct {
	*modelSyncOnlyPort
	inspectConnectionCalls int
	inspectConnectionErr   error
	connectionCoordinator  PlatformCredentialCoordinator
}

func (port *connectionAndModelSyncPort) InspectConnection(_ context.Context, coordinator PlatformCredentialCoordinator) (PlatformInspection, error) {
	port.inspectConnectionCalls++
	port.connectionCoordinator = coordinator
	if port.inspectConnectionErr != nil {
		return nil, port.inspectConnectionErr
	}
	return platformInspectionStub{view: PlatformInspectionView{
		PlatformID:         port.descriptor.ID,
		Presence:           PlatformPresencePresent,
		EndpointVisibility: PlatformEndpointMisconfigured,
		ConnectionIssue:    PlatformIssueKeyMismatch,
		ModelList:          PlatformModelListBlocked,
	}}, nil
}

func TestPlatformServiceInspectPrecedence(t *testing.T) {
	t.Parallel()

	staticDescriptor := func() PlatformDescriptor {
		d := platformDescriptorFixture()
		d.Capabilities = append(d.Capabilities, PlatformCapabilityStaticModelList)
		return d
	}

	t.Run("connection_inspector_wins_over_model_list_synchronizer", func(t *testing.T) {
		t.Parallel()
		base := &platformPortStub{descriptor: staticDescriptor()}
		syncPort := &modelSyncOnlyPort{platformPortStub: base}
		dualPort := &connectionAndModelSyncPort{modelSyncOnlyPort: syncPort}
		registry, err := NewPlatformRegistry([]PlatformRegistration{{
			Descriptor: dualPort.Descriptor(),
			Factory:    func() (PlatformPort, error) { return dualPort, nil },
		}})
		if err != nil {
			t.Fatal(err)
		}
		coordinator := &platformCoordinatorStub{}
		service, err := NewPlatformService(registry, coordinator)
		if err != nil {
			t.Fatal(err)
		}
		got, err := service.Inspect(context.Background(), dualPort.descriptor.ID)
		if err != nil {
			t.Fatalf("Inspect() error = %v", err)
		}
		if got.View().ConnectionIssue != PlatformIssueKeyMismatch ||
			got.View().ModelList != PlatformModelListBlocked ||
			dualPort.inspectConnectionCalls != 1 ||
			dualPort.connectionCoordinator != coordinator ||
			syncPort.inspectModelListCalls != 0 ||
			base.inspectCalls != 0 {
			t.Fatalf("dual port precedence failed: view=%+v conn=%d model=%d base=%d",
				got.View(), dualPort.inspectConnectionCalls, syncPort.inspectModelListCalls, base.inspectCalls)
		}

		// InspectConfiguration must still bypass both optional inspectors.
		cfg, err := service.InspectConfiguration(context.Background(), dualPort.descriptor.ID)
		if err != nil || cfg.View().EndpointVisibility != PlatformEndpointVisible ||
			dualPort.inspectConnectionCalls != 1 ||
			syncPort.inspectModelListCalls != 0 ||
			base.inspectCalls != 1 {
			t.Fatalf("InspectConfiguration did not bypass optional inspectors: err=%v conn=%d model=%d base=%d",
				err, dualPort.inspectConnectionCalls, syncPort.inspectModelListCalls, base.inspectCalls)
		}
	})

	t.Run("model_list_synchronizer_runs_when_static_capability_declared", func(t *testing.T) {
		t.Parallel()
		base := &platformPortStub{descriptor: staticDescriptor()}
		syncPort := &modelSyncOnlyPort{platformPortStub: base}
		registry, err := NewPlatformRegistry([]PlatformRegistration{{
			Descriptor: syncPort.Descriptor(),
			Factory:    func() (PlatformPort, error) { return syncPort, nil },
		}})
		if err != nil {
			t.Fatal(err)
		}
		coordinator := &platformCoordinatorStub{}
		service, err := NewPlatformService(registry, coordinator)
		if err != nil {
			t.Fatal(err)
		}
		got, err := service.Inspect(context.Background(), syncPort.descriptor.ID)
		if err != nil {
			t.Fatalf("Inspect() error = %v", err)
		}
		if got.View().ModelList != PlatformModelListPending ||
			syncPort.inspectModelListCalls != 1 ||
			syncPort.coordinator != coordinator ||
			base.inspectCalls != 0 {
			t.Fatalf("static model sync precedence failed: view=%+v model=%d base=%d",
				got.View(), syncPort.inspectModelListCalls, base.inspectCalls)
		}
	})

	t.Run("model_list_synchronizer_skipped_without_static_capability", func(t *testing.T) {
		t.Parallel()
		base := &platformPortStub{descriptor: platformDescriptorFixture()}
		syncPort := &modelSyncOnlyPort{platformPortStub: base}
		registry, err := NewPlatformRegistry([]PlatformRegistration{{
			Descriptor: syncPort.Descriptor(),
			Factory:    func() (PlatformPort, error) { return syncPort, nil },
		}})
		if err != nil {
			t.Fatal(err)
		}
		service, err := NewPlatformService(registry, &platformCoordinatorStub{})
		if err != nil {
			t.Fatal(err)
		}
		got, err := service.Inspect(context.Background(), syncPort.descriptor.ID)
		if err != nil {
			t.Fatalf("Inspect() error = %v", err)
		}
		if got.View().EndpointVisibility != PlatformEndpointVisible ||
			syncPort.inspectModelListCalls != 0 ||
			base.inspectCalls != 1 {
			t.Fatalf("non-static model sync fallback failed: view=%+v model=%d base=%d",
				got.View(), syncPort.inspectModelListCalls, base.inspectCalls)
		}
	})

	t.Run("plain_port_falls_back_to_inspect", func(t *testing.T) {
		t.Parallel()
		base := &platformPortStub{descriptor: platformDescriptorFixture()}
		registry, err := NewPlatformRegistry([]PlatformRegistration{{
			Descriptor: base.Descriptor(),
			Factory:    func() (PlatformPort, error) { return base, nil },
		}})
		if err != nil {
			t.Fatal(err)
		}
		service, err := NewPlatformService(registry, &platformCoordinatorStub{})
		if err != nil {
			t.Fatal(err)
		}
		got, err := service.Inspect(context.Background(), base.descriptor.ID)
		if err != nil {
			t.Fatalf("Inspect() error = %v", err)
		}
		if got.View().EndpointVisibility != PlatformEndpointVisible || base.inspectCalls != 1 {
			t.Fatalf("plain port fallback failed: view=%+v base=%d", got.View(), base.inspectCalls)
		}
	})

	t.Run("higher_precedence_error_does_not_fall_back", func(t *testing.T) {
		t.Parallel()
		connErr, err := NewPlatformError("platform_a_inspect_unavailable", nil)
		if err != nil {
			t.Fatal(err)
		}
		baseDual := &platformPortStub{descriptor: staticDescriptor()}
		syncDual := &modelSyncOnlyPort{platformPortStub: baseDual}
		dualPort := &connectionAndModelSyncPort{modelSyncOnlyPort: syncDual, inspectConnectionErr: connErr}
		dualRegistry, err := NewPlatformRegistry([]PlatformRegistration{{
			Descriptor: dualPort.Descriptor(),
			Factory:    func() (PlatformPort, error) { return dualPort, nil },
		}})
		if err != nil {
			t.Fatal(err)
		}
		dualService, err := NewPlatformService(dualRegistry, &platformCoordinatorStub{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := dualService.Inspect(context.Background(), dualPort.descriptor.ID); !errors.Is(err, connErr) ||
			dualPort.inspectConnectionCalls != 1 ||
			syncDual.inspectModelListCalls != 0 ||
			baseDual.inspectCalls != 0 {
			t.Fatalf("InspectConnection error fell back: err=%v conn=%d model=%d base=%d",
				err, dualPort.inspectConnectionCalls, syncDual.inspectModelListCalls, baseDual.inspectCalls)
		}

		modelErr, err := NewPlatformError("platform_a_model_inspect_unavailable", nil)
		if err != nil {
			t.Fatal(err)
		}
		baseSync := &platformPortStub{descriptor: staticDescriptor()}
		syncPort := &modelSyncOnlyPort{platformPortStub: baseSync, inspectModelListErr: modelErr}
		syncRegistry, err := NewPlatformRegistry([]PlatformRegistration{{
			Descriptor: syncPort.Descriptor(),
			Factory:    func() (PlatformPort, error) { return syncPort, nil },
		}})
		if err != nil {
			t.Fatal(err)
		}
		syncService, err := NewPlatformService(syncRegistry, &platformCoordinatorStub{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := syncService.Inspect(context.Background(), syncPort.descriptor.ID); !errors.Is(err, modelErr) ||
			syncPort.inspectModelListCalls != 1 ||
			baseSync.inspectCalls != 0 {
			t.Fatalf("InspectModelList error fell back: err=%v model=%d base=%d",
				err, syncPort.inspectModelListCalls, baseSync.inspectCalls)
		}
	})
}
