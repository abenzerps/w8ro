package app

import (
	"context"
	"errors"
	"reflect"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	maxPlatformMetadataBytes       = 256
	maxPlatformModelSyncErrorCodes = 64
)

type PlatformCapability string

const (
	PlatformCapabilityInspect         PlatformCapability = "inspect"
	PlatformCapabilityPlan            PlatformCapability = "plan"
	PlatformCapabilityApply           PlatformCapability = "apply"
	PlatformCapabilityStaticModelList PlatformCapability = "static_model_list"
)

func (capability PlatformCapability) Validate() error {
	switch capability {
	case PlatformCapabilityInspect, PlatformCapabilityPlan, PlatformCapabilityApply, PlatformCapabilityStaticModelList:
		return nil
	default:
		return platformFailure(PlatformCodeRegistryInvalid, nil)
	}
}

type PlatformDescriptor struct {
	ID                  string
	DisplayName         string
	CustomEndpointName  string
	Protocol            string
	Capabilities        []PlatformCapability
	ModelSyncErrorCodes []PlatformErrorCode
}

func (descriptor PlatformDescriptor) Validate() error {
	if _, err := ParsePlatformID(descriptor.ID); err != nil ||
		!validPlatformMetadata(descriptor.DisplayName) ||
		!validPlatformMetadata(descriptor.Protocol) {
		return platformFailure(PlatformCodeRegistryInvalid, err)
	}
	if !validPlatformConnectionName(descriptor.CustomEndpointName) {
		return platformFailure(PlatformCodeRegistryInvalid, nil)
	}
	if len(descriptor.Capabilities) < 3 || len(descriptor.Capabilities) > 4 {
		return platformFailure(PlatformCodeRegistryInvalid, nil)
	}
	seen := make(map[PlatformCapability]struct{}, len(descriptor.Capabilities))
	for _, capability := range descriptor.Capabilities {
		if capability.Validate() != nil {
			return platformFailure(PlatformCodeRegistryInvalid, nil)
		}
		if _, duplicate := seen[capability]; duplicate {
			return platformFailure(PlatformCodeRegistryInvalid, nil)
		}
		seen[capability] = struct{}{}
	}
	for _, required := range []PlatformCapability{
		PlatformCapabilityInspect,
		PlatformCapabilityPlan,
		PlatformCapabilityApply,
	} {
		if _, present := seen[required]; !present {
			return platformFailure(PlatformCodeRegistryInvalid, nil)
		}
	}
	_, hasStaticModelList := seen[PlatformCapabilityStaticModelList]
	if !hasStaticModelList {
		if len(descriptor.ModelSyncErrorCodes) != 0 {
			return platformFailure(PlatformCodeRegistryInvalid, nil)
		}
		return nil
	}
	if len(descriptor.ModelSyncErrorCodes) > maxPlatformModelSyncErrorCodes {
		return platformFailure(PlatformCodeRegistryInvalid, nil)
	}
	expectedPrefix := strings.ReplaceAll(descriptor.ID, "-", "_") + "_"
	seenCodes := make(map[PlatformErrorCode]struct{}, len(descriptor.ModelSyncErrorCodes))
	for _, code := range descriptor.ModelSyncErrorCodes {
		if code.Validate() != nil ||
			isCorePlatformModelSyncCode(code) ||
			code == PlatformModelSyncStatusUnavailable ||
			!strings.HasPrefix(string(code), expectedPrefix) ||
			len(string(code)) <= len(expectedPrefix) {
			return platformFailure(PlatformCodeRegistryInvalid, nil)
		}
		if _, duplicate := seenCodes[code]; duplicate {
			return platformFailure(PlatformCodeRegistryInvalid, nil)
		}
		seenCodes[code] = struct{}{}
	}
	return nil
}

func (descriptor PlatformDescriptor) Supports(capability PlatformCapability) bool {
	if descriptor.Validate() != nil || capability.Validate() != nil {
		return false
	}
	for _, candidate := range descriptor.Capabilities {
		if candidate == capability {
			return true
		}
	}
	return false
}

// Connection names are host configuration keys, independent of durable IDs.
func validPlatformConnectionName(value string) bool {
	alphanumeric := func(c byte) bool {
		return c >= 'a' && c <= 'z' || c >= '0' && c <= '9'
	}
	if len(value) == 0 || len(value) > 63 ||
		!alphanumeric(value[0]) || !alphanumeric(value[len(value)-1]) {
		return false
	}
	for i := 0; i < len(value); i++ {
		switch c := value[i]; {
		case alphanumeric(c), c == '-':
		case c == '.':
			if i == 0 || i+1 == len(value) || !alphanumeric(value[i-1]) || !alphanumeric(value[i+1]) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func clonePlatformDescriptor(descriptor PlatformDescriptor) PlatformDescriptor {
	clone := descriptor
	clone.Capabilities = append([]PlatformCapability(nil), descriptor.Capabilities...)
	clone.ModelSyncErrorCodes = append([]PlatformErrorCode(nil), descriptor.ModelSyncErrorCodes...)
	return clone
}

func equalPlatformDescriptor(left, right PlatformDescriptor) bool {
	if left.ID != right.ID || left.DisplayName != right.DisplayName ||
		left.CustomEndpointName != right.CustomEndpointName ||
		left.Protocol != right.Protocol ||
		len(left.Capabilities) != len(right.Capabilities) ||
		len(left.ModelSyncErrorCodes) != len(right.ModelSyncErrorCodes) {
		return false
	}
	for index := range left.Capabilities {
		if left.Capabilities[index] != right.Capabilities[index] {
			return false
		}
	}
	for index := range left.ModelSyncErrorCodes {
		if left.ModelSyncErrorCodes[index] != right.ModelSyncErrorCodes[index] {
			return false
		}
	}
	return true
}

type PlatformPresence string

const (
	PlatformPresenceAbsent  PlatformPresence = "absent"
	PlatformPresencePresent PlatformPresence = "present"
)

type PlatformEndpointVisibility string

const (
	PlatformEndpointAbsent        PlatformEndpointVisibility = "absent"
	PlatformEndpointVisible       PlatformEndpointVisibility = "visible"
	PlatformEndpointMisconfigured PlatformEndpointVisibility = "misconfigured"
)

// PlatformConnectionIssue is a current observation; it is never persisted.
type PlatformConnectionIssue string

const (
	PlatformIssueConfigUnsafe      PlatformConnectionIssue = "config_unsafe"
	PlatformIssueConfigInvalid     PlatformConnectionIssue = "config_invalid"
	PlatformIssueKeyMissing        PlatformConnectionIssue = "key_missing"
	PlatformIssueKeyMismatch       PlatformConnectionIssue = "key_mismatch"
	PlatformIssueConfigPermissions PlatformConnectionIssue = "config_permissions"
)

func (issue PlatformConnectionIssue) Validate() error {
	switch issue {
	case PlatformIssueConfigUnsafe, PlatformIssueConfigInvalid, PlatformIssueKeyMissing, PlatformIssueKeyMismatch, PlatformIssueConfigPermissions:
		return nil
	default:
		return platformFailure(PlatformCodeInspectionInvalid, nil)
	}
}

// PlatformActionBlockReason is an ephemeral, known admission blocker, not a
// guarantee that an action without a reason will succeed.
type PlatformActionBlockReason string

// Error projects only closed, public blocker metadata into an error chain.
func (reason PlatformActionBlockReason) Error() string {
	if reason.Validate() != nil {
		return "platform_action_block_unknown"
	}
	return string(reason)
}

const (
	PlatformActionUnsupportedConfigFormat PlatformActionBlockReason = "unsupported_config_format"
	PlatformActionConfigConflict          PlatformActionBlockReason = "config_conflict"
	PlatformActionModelsUnavailable       PlatformActionBlockReason = "models_unavailable"
)

func (reason PlatformActionBlockReason) Validate() error {
	switch reason {
	case PlatformActionUnsupportedConfigFormat, PlatformActionConfigConflict, PlatformActionModelsUnavailable:
		return nil
	default:
		return platformFailure(PlatformCodeInspectionInvalid, nil)
	}
}

type PlatformHostFallbackStatus string

const (
	PlatformHostFallbackNoBypass  PlatformHostFallbackStatus = "no_bypass"
	PlatformHostFallbackMayBypass PlatformHostFallbackStatus = "may_bypass"
	PlatformHostFallbackUnknown   PlatformHostFallbackStatus = "unknown"
)

type PlatformInspectionView struct {
	ConnectedActionReason    PlatformActionBlockReason
	DisconnectedActionReason PlatformActionBlockReason
	ConnectionIssue          PlatformConnectionIssue
	PlatformID               string
	Presence                 PlatformPresence
	EndpointVisibility       PlatformEndpointVisibility
	HostFallback             *PlatformHostFallbackStatus
	ModelList                PlatformModelListStatus
	ModelListReason          PlatformErrorCode
}

func (view PlatformInspectionView) Validate() error {
	if view.ConnectedActionReason != "" && view.ConnectedActionReason.Validate() != nil ||
		view.DisconnectedActionReason != "" && (view.DisconnectedActionReason.Validate() != nil || view.DisconnectedActionReason == PlatformActionModelsUnavailable) {
		return platformFailure(PlatformCodeInspectionInvalid, nil)
	}
	if view.ConnectionIssue != "" && (view.ConnectionIssue.Validate() != nil || view.EndpointVisibility != PlatformEndpointMisconfigured) {
		return platformFailure(PlatformCodeInspectionInvalid, nil)
	}
	if view.ModelList == PlatformModelListActionRequired {
		if view.ModelListReason.Validate() != nil {
			return platformFailure(PlatformCodeInspectionInvalid, nil)
		}
	} else if view.ModelListReason != "" {
		return platformFailure(PlatformCodeInspectionInvalid, nil)
	}
	if view.ModelList != "" && view.ModelList.Validate() != nil {
		return platformFailure(PlatformCodeInspectionInvalid, nil)
	}
	if _, err := ParsePlatformID(view.PlatformID); err != nil ||
		!validPlatformEndpointVisibility(view.EndpointVisibility) ||
		view.HostFallback != nil && !validPlatformHostFallback(*view.HostFallback) {
		return platformFailure(PlatformCodeInspectionInvalid, err)
	}
	switch view.Presence {
	case PlatformPresenceAbsent:
		if view.EndpointVisibility != PlatformEndpointAbsent ||
			view.HostFallback != nil && *view.HostFallback != PlatformHostFallbackUnknown {
			return platformFailure(PlatformCodeInspectionInvalid, nil)
		}
	case PlatformPresencePresent:
	default:
		return platformFailure(PlatformCodeInspectionInvalid, nil)
	}
	return nil
}

func clonePlatformInspectionView(view PlatformInspectionView) PlatformInspectionView {
	clone := view
	if view.HostFallback != nil {
		hostFallback := *view.HostFallback
		clone.HostFallback = &hostFallback
	}
	return clone
}

// PlatformInspection is an adapter-owned opaque carrier. Consumers can only
// observe the secret-free View projection; the concrete adapter retains its
// source preconditions and parse state.
type PlatformInspection interface {
	View() PlatformInspectionView
}

type PlatformDesiredState string

const (
	PlatformDesiredConnected    PlatformDesiredState = "connected"
	PlatformDesiredDisconnected PlatformDesiredState = "disconnected"
)

type PlatformPlanDisposition string

const (
	PlatformPlanReconcileRequired PlatformPlanDisposition = "reconcile_required"
	PlatformPlanNoOp              PlatformPlanDisposition = "no_op"
)

type PlatformEndpointOperation string

const (
	PlatformEndpointEnsure PlatformEndpointOperation = "ensure"
	PlatformEndpointRemove PlatformEndpointOperation = "remove"
)

type PlatformCredentialIntent string

const (
	PlatformCredentialEnsurePresent      PlatformCredentialIntent = "ensure_present"
	PlatformCredentialRemoveWithEndpoint PlatformCredentialIntent = "remove_with_endpoint"
)

type PlatformPlanView struct {
	MakeConfigPrivate bool
	PlatformID        string
	DesiredState      PlatformDesiredState
	Disposition       PlatformPlanDisposition
	EndpointOperation PlatformEndpointOperation
	OwnedEndpoint     string
	CredentialIntent  PlatformCredentialIntent
}

func (view PlatformPlanView) Validate() error {
	if _, err := ParsePlatformID(view.PlatformID); err != nil {
		return platformFailure(PlatformCodePlanInvalid, err)
	}
	if !validPlatformConnectionName(view.OwnedEndpoint) {
		return platformFailure(PlatformCodePlanInvalid, nil)
	}
	switch view.DesiredState {
	case PlatformDesiredConnected:
		if view.Disposition != PlatformPlanReconcileRequired ||
			view.EndpointOperation != PlatformEndpointEnsure ||
			view.CredentialIntent != PlatformCredentialEnsurePresent {
			return platformFailure(PlatformCodePlanInvalid, nil)
		}
	case PlatformDesiredDisconnected:
		if (view.Disposition != PlatformPlanReconcileRequired &&
			view.Disposition != PlatformPlanNoOp) ||
			view.EndpointOperation != PlatformEndpointRemove ||
			view.CredentialIntent != PlatformCredentialRemoveWithEndpoint {
			return platformFailure(PlatformCodePlanInvalid, nil)
		}
	default:
		return platformFailure(PlatformCodePlanInvalid, nil)
	}
	return nil
}

// PlatformPlan is an adapter-owned opaque carrier. It cannot expose source
// bytes, source locations, revisions or credential values through this port.
type PlatformPlan interface {
	View() PlatformPlanView
}

type PlatformApplyStatus string

const (
	PlatformApplyChanged PlatformApplyStatus = "changed"
	PlatformApplyNoOp    PlatformApplyStatus = "no_op"
)

type PlatformCredentialAction string

const (
	PlatformCredentialReused    PlatformCredentialAction = "reused"
	PlatformCredentialGenerated PlatformCredentialAction = "generated"
	PlatformCredentialRemoved   PlatformCredentialAction = "removed"
	PlatformCredentialUnchanged PlatformCredentialAction = "unchanged"
)

type PlatformApplyResult struct {
	PlatformID         string
	Status             PlatformApplyStatus
	EndpointVisibility PlatformEndpointVisibility
	CredentialAction   PlatformCredentialAction
}

func (result PlatformApplyResult) Validate() error {
	if _, err := ParsePlatformID(result.PlatformID); err != nil ||
		(result.Status != PlatformApplyChanged && result.Status != PlatformApplyNoOp) ||
		!validPlatformEndpointVisibility(result.EndpointVisibility) {
		return platformFailure(PlatformCodeApplyInvalid, err)
	}
	switch result.EndpointVisibility {
	case PlatformEndpointVisible:
		switch result.CredentialAction {
		case PlatformCredentialReused:
		case PlatformCredentialGenerated:
			if result.Status != PlatformApplyChanged {
				return platformFailure(PlatformCodeApplyInvalid, nil)
			}
		default:
			return platformFailure(PlatformCodeApplyInvalid, nil)
		}
	case PlatformEndpointAbsent:
		switch result.CredentialAction {
		case PlatformCredentialUnchanged:
		case PlatformCredentialRemoved:
			if result.Status != PlatformApplyChanged {
				return platformFailure(PlatformCodeApplyInvalid, nil)
			}
		default:
			return platformFailure(PlatformCodeApplyInvalid, nil)
		}
	default:
		return platformFailure(PlatformCodeApplyInvalid, nil)
	}
	return nil
}

// PlatformCredentialCoordinator owns durable gateway-key transactions and
// their process-wide mutation-lock participation. The key is borrowed only by
// callbacks and never appears in PlatformPlan or any public view.
type PlatformCredentialCoordinator interface {
	WithGatewayKey(
		context.Context,
		string,
		func(*PlatformGatewayKey) error,
		func() (*PlatformGatewayKey, error),
		func(*PlatformGatewayKey, PlatformCredentialAction) error,
	) (PlatformCredentialAction, error)
	RemoveGatewayKeyAfter(
		context.Context,
		string,
		func() error,
	) (PlatformCredentialAction, error)
}

// PlatformConnectionInspector borrows the coordinator for reuse-only health checks.
// Dynamic-discovery adapters do not need a static model synchronization capability.
type PlatformConnectionInspector interface {
	InspectConnection(context.Context, PlatformCredentialCoordinator) (PlatformInspection, error)
}

type PlatformPort interface {
	Descriptor() PlatformDescriptor
	Inspect(context.Context) (PlatformInspection, error)
	Plan(PlatformInspection, PlatformDesiredState) (PlatformPlan, error)
	Apply(context.Context, PlatformPlan, PlatformCredentialCoordinator) (PlatformApplyResult, error)
}

// PlatformPortFactory constructs an inert port. Construction must not start
// services, goroutines or acquire resources that require caller cleanup.
type PlatformPortFactory func() (PlatformPort, error)

type PlatformRegistration struct {
	Descriptor PlatformDescriptor
	Factory    PlatformPortFactory
}

type platformRegistryEntry struct {
	descriptor PlatformDescriptor
	factory    PlatformPortFactory
}

type PlatformRegistry struct {
	entries []platformRegistryEntry
	byID    map[string]int
}

func NewPlatformRegistry(registrations []PlatformRegistration) (*PlatformRegistry, error) {
	if len(registrations) == 0 {
		return nil, platformFailure(PlatformCodeRegistryInvalid, nil)
	}
	entries := make([]platformRegistryEntry, 0, len(registrations))
	seen := make(map[string]struct{}, len(registrations))
	seenSyncCodes := make(map[PlatformErrorCode]struct{})
	for _, registration := range registrations {
		if registration.Descriptor.Validate() != nil || registration.Factory == nil {
			return nil, platformFailure(PlatformCodeRegistryInvalid, nil)
		}
		if _, duplicate := seen[registration.Descriptor.ID]; duplicate {
			return nil, platformFailure(PlatformCodeRegistryInvalid, nil)
		}
		for _, code := range registration.Descriptor.ModelSyncErrorCodes {
			if _, collision := seenSyncCodes[code]; collision {
				return nil, platformFailure(PlatformCodeRegistryInvalid, nil)
			}
			seenSyncCodes[code] = struct{}{}
		}
		seen[registration.Descriptor.ID] = struct{}{}
		entries = append(entries, platformRegistryEntry{
			descriptor: clonePlatformDescriptor(registration.Descriptor),
			factory:    registration.Factory,
		})
	}
	sort.Slice(entries, func(left, right int) bool {
		return entries[left].descriptor.ID < entries[right].descriptor.ID
	})
	byID := make(map[string]int, len(entries))
	for index := range entries {
		byID[entries[index].descriptor.ID] = index
	}
	return &PlatformRegistry{entries: entries, byID: byID}, nil
}

func (registry *PlatformRegistry) Descriptors() []PlatformDescriptor {
	if registry == nil {
		return nil
	}
	descriptors := make([]PlatformDescriptor, len(registry.entries))
	for index := range registry.entries {
		descriptors[index] = clonePlatformDescriptor(registry.entries[index].descriptor)
	}
	return descriptors
}

func (registry *PlatformRegistry) newPort(platformID string) (PlatformPort, error) {
	if registry == nil {
		return nil, platformFailure(PlatformCodeUnavailable, nil)
	}
	index, present := registry.byID[platformID]
	if !present || index < 0 || index >= len(registry.entries) {
		return nil, platformFailure(PlatformCodeUnavailable, nil)
	}
	entry := registry.entries[index]
	port, err := entry.factory()
	if err != nil || nilPlatformInterface(port) {
		return nil, platformFailure(PlatformCodeUnavailable, err)
	}
	descriptor := port.Descriptor()
	if descriptor.Validate() != nil || !equalPlatformDescriptor(descriptor, entry.descriptor) {
		return nil, platformFailure(PlatformCodeUnavailable, nil)
	}
	if descriptor.Supports(PlatformCapabilityStaticModelList) {
		if _, ok := port.(PlatformModelListSynchronizer); !ok {
			return nil, platformFailure(PlatformCodeRegistryInvalid, nil)
		}
	}
	return port, nil
}

type PlatformService struct {
	descriptors []PlatformDescriptor
	ports       map[string]PlatformPort
	coordinator PlatformCredentialCoordinator
}

func NewPlatformService(
	registry *PlatformRegistry,
	coordinator PlatformCredentialCoordinator,
) (*PlatformService, error) {
	if registry == nil || nilPlatformInterface(coordinator) {
		return nil, platformFailure(PlatformCodeUnavailable, nil)
	}
	descriptors := registry.Descriptors()
	if len(descriptors) == 0 {
		return nil, platformFailure(PlatformCodeUnavailable, nil)
	}
	ports := make(map[string]PlatformPort, len(descriptors))
	for _, descriptor := range descriptors {
		port, err := registry.newPort(descriptor.ID)
		if err != nil {
			return nil, err
		}
		ports[descriptor.ID] = port
	}
	return &PlatformService{
		descriptors: descriptors,
		ports:       ports,
		coordinator: coordinator,
	}, nil
}

func (service *PlatformService) Descriptors() []PlatformDescriptor {
	if service == nil {
		return nil
	}
	descriptors := make([]PlatformDescriptor, len(service.descriptors))
	for index := range service.descriptors {
		descriptors[index] = clonePlatformDescriptor(service.descriptors[index])
	}
	return descriptors
}

func (service *PlatformService) Descriptor(platformID string) (PlatformDescriptor, error) {
	if service == nil {
		return PlatformDescriptor{}, platformFailure(PlatformCodeUnavailable, nil)
	}
	for _, descriptor := range service.descriptors {
		if descriptor.ID == platformID {
			return clonePlatformDescriptor(descriptor), nil
		}
	}
	return PlatformDescriptor{}, platformFailure(PlatformCodeUnavailable, nil)
}

// InspectConfiguration reads only adapter configuration, without credential or model health.
func (service *PlatformService) InspectConfiguration(ctx context.Context, platformID string) (PlatformInspection, error) {
	port, err := service.resolve(ctx, platformID)
	if err != nil {
		return nil, err
	}
	inspection, err := port.Inspect(ctx)
	if err != nil {
		return nil, err
	}
	view, err := validatedPlatformInspection(inspection)
	if err != nil || view.PlatformID != platformID {
		return nil, platformFailure(PlatformCodeInspectionInvalid, err)
	}
	return inspection, nil
}

// Inspect runs full platform inspection with strict interface precedence:
// PlatformConnectionInspector.InspectConnection takes priority over
// PlatformModelListSynchronizer.InspectModelList (which applies only when the
// descriptor declares PlatformCapabilityStaticModelList), falling back to
// port.Inspect. Adapters implementing both optional interfaces must include
// model-list status in InspectConnection.
func (service *PlatformService) Inspect(
	ctx context.Context,
	platformID string,
) (PlatformInspection, error) {
	port, err := service.resolve(ctx, platformID)
	if err != nil {
		return nil, err
	}
	var inspection PlatformInspection
	if inspector, ok := port.(PlatformConnectionInspector); ok {
		inspection, err = inspector.InspectConnection(ctx, service.coordinator)
	} else if syncer, ok := port.(PlatformModelListSynchronizer); ok && port.Descriptor().Supports(PlatformCapabilityStaticModelList) {
		inspection, err = syncer.InspectModelList(ctx, service.coordinator)
	} else {
		inspection, err = port.Inspect(ctx)
	}
	if err != nil {
		return nil, err
	}
	view, err := validatedPlatformInspection(inspection)
	if err != nil || view.PlatformID != platformID {
		return nil, platformFailure(PlatformCodeInspectionInvalid, err)
	}
	return inspection, nil
}

func (service *PlatformService) Plan(
	platformID string,
	inspection PlatformInspection,
	desired PlatformDesiredState,
) (PlatformPlan, error) {
	port, err := service.resolveWithoutContext(platformID)
	if err != nil {
		return nil, err
	}
	inspectionView, err := validatedPlatformInspection(inspection)
	if err != nil || inspectionView.PlatformID != platformID {
		return nil, platformFailure(PlatformCodePlanInvalid, err)
	}
	plan, err := port.Plan(inspection, desired)
	if err != nil {
		return nil, err
	}
	view, err := validatedPlatformPlan(plan)
	if err != nil || view.PlatformID != platformID || view.DesiredState != desired {
		return nil, platformFailure(PlatformCodePlanInvalid, err)
	}
	descriptor, descriptorErr := service.Descriptor(platformID)
	if descriptorErr != nil || view.OwnedEndpoint != descriptor.CustomEndpointName {
		return nil, platformFailure(PlatformCodePlanInvalid, descriptorErr)
	}
	return plan, nil
}

func (service *PlatformService) Apply(
	ctx context.Context,
	platformID string,
	plan PlatformPlan,
) (PlatformApplyResult, error) {
	port, err := service.resolve(ctx, platformID)
	if err != nil {
		return PlatformApplyResult{}, err
	}
	view, err := validatedPlatformPlan(plan)
	if err != nil || view.PlatformID != platformID {
		return PlatformApplyResult{}, platformFailure(PlatformCodeApplyInvalid, err)
	}
	result, err := port.Apply(ctx, plan, service.coordinator)
	if err != nil {
		return PlatformApplyResult{}, err
	}
	if result.Validate() != nil || result.PlatformID != platformID {
		return PlatformApplyResult{}, platformFailure(PlatformCodeApplyInvalid, nil)
	}
	return result, nil
}

func (service *PlatformService) Reconcile(
	ctx context.Context,
	platformID string,
	desired PlatformDesiredState,
) (PlatformApplyResult, error) {
	inspection, err := service.Inspect(ctx, platformID)
	if err != nil {
		return PlatformApplyResult{}, err
	}
	plan, err := service.Plan(platformID, inspection, desired)
	if err != nil {
		return PlatformApplyResult{}, err
	}
	return service.Apply(ctx, platformID, plan)
}

func (service *PlatformService) resolve(
	ctx context.Context,
	platformID string,
) (PlatformPort, error) {
	if ctx == nil || ctx.Err() != nil {
		return nil, platformFailure(PlatformCodeUnavailable, ctxError(ctx))
	}
	return service.resolveWithoutContext(platformID)
}

func (service *PlatformService) resolveWithoutContext(platformID string) (PlatformPort, error) {
	if service == nil || nilPlatformInterface(service.coordinator) {
		return nil, platformFailure(PlatformCodeUnavailable, nil)
	}
	if _, err := ParsePlatformID(platformID); err != nil {
		return nil, platformFailure(PlatformCodeUnavailable, err)
	}
	port, present := service.ports[platformID]
	if !present || nilPlatformInterface(port) {
		return nil, platformFailure(PlatformCodeUnavailable, nil)
	}
	return port, nil
}

func validatedPlatformInspection(inspection PlatformInspection) (PlatformInspectionView, error) {
	if nilPlatformInterface(inspection) {
		return PlatformInspectionView{}, platformFailure(PlatformCodeInspectionInvalid, nil)
	}
	view := clonePlatformInspectionView(inspection.View())
	if err := view.Validate(); err != nil {
		return PlatformInspectionView{}, err
	}
	return view, nil
}

func validatedPlatformPlan(plan PlatformPlan) (PlatformPlanView, error) {
	if nilPlatformInterface(plan) {
		return PlatformPlanView{}, platformFailure(PlatformCodePlanInvalid, nil)
	}
	view := plan.View()
	if err := view.Validate(); err != nil {
		return PlatformPlanView{}, err
	}
	return view, nil
}

func validPlatformEndpointVisibility(value PlatformEndpointVisibility) bool {
	switch value {
	case PlatformEndpointAbsent, PlatformEndpointVisible, PlatformEndpointMisconfigured:
		return true
	default:
		return false
	}
}

func validPlatformHostFallback(value PlatformHostFallbackStatus) bool {
	switch value {
	case PlatformHostFallbackNoBypass,
		PlatformHostFallbackMayBypass,
		PlatformHostFallbackUnknown:
		return true
	default:
		return false
	}
}

func validPlatformMetadata(value string) bool {
	if len(value) == 0 || len(value) > maxPlatformMetadataBytes ||
		!utf8.ValidString(value) || strings.TrimSpace(value) != value {
		return false
	}
	for _, character := range value {
		if unicode.IsControl(character) {
			return false
		}
	}
	return true
}

func nilPlatformInterface(value any) bool {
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

func ctxError(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	return ctx.Err()
}

type PlatformErrorCode string

const (
	PlatformCodeRegistryInvalid   PlatformErrorCode = "platform_registry_invalid"
	PlatformCodeUnavailable       PlatformErrorCode = "platform_unavailable"
	PlatformCodeInspectionInvalid PlatformErrorCode = "platform_inspection_invalid"
	PlatformCodePlanInvalid       PlatformErrorCode = "platform_plan_invalid"
	PlatformCodeApplyInvalid      PlatformErrorCode = "platform_apply_invalid"
)

func ParsePlatformErrorCode(value string) (PlatformErrorCode, error) {
	if len(value) == 0 || len(value) > maxPlatformMetadataBytes ||
		value[0] < 'a' || value[0] > 'z' {
		return "", platformFailure(PlatformCodeUnavailable, nil)
	}
	for _, character := range value[1:] {
		if character >= 'a' && character <= 'z' ||
			character >= '0' && character <= '9' || character == '_' {
			continue
		}
		return "", platformFailure(PlatformCodeUnavailable, nil)
	}
	return PlatformErrorCode(value), nil
}

func (code PlatformErrorCode) Validate() error {
	_, err := ParsePlatformErrorCode(string(code))
	return err
}

type PlatformError struct {
	code  PlatformErrorCode
	cause error
}

func NewPlatformError(code PlatformErrorCode, cause error) (*PlatformError, error) {
	if code.Validate() != nil {
		return nil, errors.New("platform_error_code_invalid")
	}
	return &PlatformError{code: code, cause: cause}, nil
}

func (err *PlatformError) Error() string {
	if err == nil || err.code.Validate() != nil {
		return string(PlatformCodeUnavailable)
	}
	return string(err.code)
}

func (err *PlatformError) Code() PlatformErrorCode {
	if err == nil || err.code.Validate() != nil {
		return PlatformCodeUnavailable
	}
	return err.code
}

func (err *PlatformError) Unwrap() error {
	if err == nil {
		return nil
	}
	return err.cause
}

func platformFailure(code PlatformErrorCode, cause error) error {
	failure, err := NewPlatformError(code, cause)
	if err != nil {
		return errors.New("platform_unavailable")
	}
	return failure
}
