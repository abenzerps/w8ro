package app

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestAutomaticModelSyncStatusHasClosedResultsAndCodes(t *testing.T) {
	now := time.Date(2026, 11, 14, 5, 0, 0, 123, time.FixedZone("fixture", 3600))
	descriptor := platformDescriptorFixture()
	descriptor.ID = "openclaw"
	descriptor.Capabilities = append(descriptor.Capabilities, PlatformCapabilityStaticModelList)
	descriptor.ModelSyncErrorCodes = []PlatformErrorCode{"openclaw_validation_unavailable"}
	allowlist, err := NewPlatformSyncCodeAllowlist(descriptor)
	if err != nil {
		t.Fatal(err)
	}
	// Mutating the caller slice after allowlist creation must not leak.
	descriptor.ModelSyncErrorCodes[0] = "openclaw_mutated"
	if !allowlist.Permits("openclaw_validation_unavailable") || allowlist.Permits("openclaw_mutated") {
		t.Fatal("allowlist retained mutable caller slice")
	}
	known, _ := NewPlatformError("openclaw_validation_unavailable", errors.New("SENTINEL_PRIVATE"))
	crossPlatform, _ := NewPlatformError("hermes_apply_stale", nil)
	unknown, _ := NewPlatformError("sentinel_private", nil)
	for _, tc := range []struct {
		models PlatformModelListStatus
		err    error
		result string
		code   PlatformErrorCode
	}{
		{PlatformModelListCurrent, nil, "success", ""},
		{PlatformModelListUnavailable, nil, "skipped", ""},
		{PlatformModelListPending, known, "failed", "openclaw_validation_unavailable"},
		{PlatformModelListPending, crossPlatform, "failed", PlatformCodeModelSyncUnavailable},
		{PlatformModelListPending, unknown, "failed", PlatformCodeModelSyncUnavailable},
		{PlatformModelListPending, errors.New("SENTINEL_PRIVATE /private/path"), "failed", PlatformCodeModelSyncUnavailable},
	} {
		got := NewPlatformModelSyncStatus(tc.models, tc.err, now, allowlist)
		if got.ValidateForPlatform("openclaw", allowlist) != nil || got.Result != tc.result || got.Code != tc.code || got.CompletedAt != "2026-11-14T04:00:00Z" {
			t.Fatalf("invalid public projection: %+v", got)
		}
	}
	// Core-only Validate rejects adapter-specific codes; ValidateForPlatform rejects mismatched or invalid platform IDs.
	adapterFailed := NewPlatformModelSyncStatus(PlatformModelListPending, known, now, allowlist)
	if adapterFailed.Validate() == nil {
		t.Fatal("core-only Validate accepted adapter-specific code")
	}
	if adapterFailed.ValidateForPlatform("hermes", allowlist) == nil {
		t.Fatal("ValidateForPlatform accepted allowlist belonging to another platform")
	}
	if adapterFailed.ValidateForPlatform("", allowlist) == nil || adapterFailed.ValidateForPlatform("INVALID", allowlist) == nil {
		t.Fatal("ValidateForPlatform accepted invalid platform ID")
	}
	// Zero-value allowlist permits only the four core codes.
	for _, coreCode := range []PlatformErrorCode{
		PlatformCodeModelSyncUnavailable, PlatformCodeRegistryInvalid, PlatformCodeUnavailable, PlatformCodeInspectionInvalid,
	} {
		coreErr, _ := NewPlatformError(coreCode, nil)
		got := NewPlatformModelSyncStatus(PlatformModelListPending, coreErr, now, PlatformSyncCodeAllowlist{})
		if got.Code != coreCode || got.Validate() != nil || got.ValidateForPlatform("openclaw", PlatformSyncCodeAllowlist{}) != nil {
			t.Fatalf("zero allowlist rejected core code %s: %+v", coreCode, got)
		}
	}
	for _, bad := range []PlatformModelSyncStatus{
		{Result: "SENTINEL_PRIVATE"},
		{Result: "not_attempted", Code: "openclaw_cli_unavailable"},
		{Result: "success", Models: PlatformModelListPending, CompletedAt: "2026-11-14T04:00:00Z"},
		{Result: "skipped", Models: PlatformModelListCurrent, CompletedAt: "2026-11-14T04:00:00Z"},
		{Result: "failed", Models: PlatformModelListPending, Code: "sentinel_private", CompletedAt: "2026-11-14T04:00:00Z"},
		{Result: "failed", Models: PlatformModelListPending, Code: "hermes_apply_stale", CompletedAt: "2026-11-14T04:00:00Z"},
		{Result: "success", Models: PlatformModelListCurrent, CompletedAt: "2026-11-14T04:00:00.1Z"},
		{Result: "success", Models: PlatformModelListCurrent, CompletedAt: "2026-11-14T04:00:00+00:00"},
	} {
		if bad.ValidateForPlatform("openclaw", allowlist) == nil {
			t.Fatalf("accepted invalid status: %+v", bad)
		}
	}
}

func TestStaticModelListCapabilityRequiresSynchronizer(t *testing.T) {
	descriptor := platformDescriptorFixture()
	descriptor.Capabilities = append(descriptor.Capabilities, PlatformCapabilityStaticModelList)
	registry, err := NewPlatformRegistry([]PlatformRegistration{{Descriptor: descriptor, Factory: func() (PlatformPort, error) { return &platformPortStub{descriptor: descriptor}, nil }}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = NewPlatformService(registry, &platformCoordinatorStub{}); err == nil {
		t.Fatal("accepted capability without synchronizer")
	}
}

func TestModelListStatusIsClosed(t *testing.T) {
	for _, status := range []PlatformModelListStatus{PlatformModelListCurrent, PlatformModelListPending, PlatformModelListBlocked, PlatformModelListUnavailable, PlatformModelListNotConnected} {
		view := PlatformInspectionView{PlatformID: "platform-a", Presence: PlatformPresencePresent, EndpointVisibility: PlatformEndpointVisible, ModelList: status}
		if view.Validate() != nil {
			t.Fatalf("rejected %s", status)
		}
		view.ModelList = "SENTINEL_PRIVATE"
		if view.Validate() == nil {
			t.Fatal("accepted arbitrary status")
		}
	}
}

func TestModelListActionRequiredReasonIsSafeAndConsistent(t *testing.T) {
	view := PlatformInspectionView{PlatformID: "platform-a", Presence: PlatformPresencePresent, EndpointVisibility: PlatformEndpointVisible, ModelList: PlatformModelListActionRequired, ModelListReason: "adapter_cli_unavailable"}
	if view.Validate() != nil {
		t.Fatal("action-required rejected")
	}
	for _, reason := range []PlatformErrorCode{"", "raw cause /private/path", "UPPER", "secret\nvalue"} {
		view.ModelListReason = reason
		if view.Validate() == nil {
			t.Fatal("invalid reason accepted")
		}
	}
	view.ModelList = PlatformModelListCurrent
	view.ModelListReason = "adapter_cli_unavailable"
	if view.Validate() == nil {
		t.Fatal("reason without action-required accepted")
	}
}

// Capability absence must not opt a dynamic adapter into synchronization, even
// if a future port happens to implement the optional interface.
type dynamicModelListPort struct {
	platformPortStub
	calls int
}

func (p *dynamicModelListPort) InspectModelList(ctx context.Context, _ PlatformCredentialCoordinator) (PlatformInspection, error) {
	p.calls++
	return p.Inspect(ctx)
}
func (p *dynamicModelListPort) SynchronizeModelList(context.Context, PlatformCredentialCoordinator) (PlatformModelListStatus, error) {
	p.calls++
	return PlatformModelListCurrent, nil
}
func TestDynamicPlatformDoesNotSynchronize(t *testing.T) {
	descriptor := platformDescriptorFixture()
	descriptor.ID = "hermes"
	port := &dynamicModelListPort{platformPortStub: platformPortStub{descriptor: descriptor}}
	registry, err := NewPlatformRegistry([]PlatformRegistration{{Descriptor: descriptor, Factory: func() (PlatformPort, error) { return port, nil }}})
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewPlatformService(registry, &platformCoordinatorStub{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = service.Inspect(context.Background(), descriptor.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = service.SynchronizeModelList(context.Background(), descriptor.ID); err == nil {
		t.Fatal("accepted dynamic sync")
	}
	if port.calls != 0 {
		t.Fatal("dynamic adapter sync invoked")
	}
}
