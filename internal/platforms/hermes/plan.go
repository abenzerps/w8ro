package hermes

import (
	"fmt"
	"path/filepath"
)

const DesiredProviderType = "chat_completions"

type DesiredState string

const (
	DesiredConnected    DesiredState = "connected"
	DesiredDisconnected DesiredState = "disconnected"
)

type EndpointOperation string

const (
	EndpointEnsure EndpointOperation = "ensure"
	EndpointRemove EndpointOperation = "remove"
)

type PlatformKeyIntent string

const (
	PlatformKeyEnsurePresent      PlatformKeyIntent = "ensure_present"
	PlatformKeyRemoveWithEndpoint PlatformKeyIntent = "remove_with_endpoint"
)

type PlanDisposition string

const (
	PlanReconcileRequired PlanDisposition = "reconcile_required"
	PlanNoOp              PlanDisposition = "no_op"
)

type SourceStatus string

const (
	SourceCurrent SourceStatus = "source_current"
	SourceStale   SourceStatus = "source_stale"
)

type SourcePrecondition struct {
	files               [2]configFileIdentity
	Presence            Presence
	ConfigPath          string
	RawSHA256           [32]byte
	SecondaryConfigPath string
	SecondaryRawSHA256  [32]byte
	Dual                bool
	EndpointVisibility  EndpointVisibility
	HostFallback        HostFallbackStatus
}

func (SourcePrecondition) String() string                 { return "[REDACTED]" }
func (SourcePrecondition) GoString() string               { return "[REDACTED]" }
func (SourcePrecondition) Format(state fmt.State, _ rune) { _, _ = state.Write([]byte("[REDACTED]")) }

type DesiredEndpoint struct {
	Operation   EndpointOperation
	Provider    ProviderSnapshot
	PlatformKey PlatformKeyIntent
}

type Plan struct {
	DesiredState DesiredState
	Disposition  PlanDisposition
	Source       SourcePrecondition
	Endpoint     DesiredEndpoint
}

func (Plan) String() string                 { return "[REDACTED]" }
func (Plan) GoString() string               { return "[REDACTED]" }
func (Plan) Format(state fmt.State, _ rune) { _, _ = state.Write([]byte("[REDACTED]")) }

func (plan Plan) ClassifySource(current SourcePrecondition) SourceStatus {
	if plan.Source == current {
		return SourceCurrent
	}
	return SourceStale
}

func (adapter *Adapter) Plan(inspected InspectResult, desired DesiredState) (Plan, error) {
	if adapter == nil || !validHome(adapter.home) || !filepath.IsAbs(adapter.home) ||
		(desired != DesiredConnected && desired != DesiredDisconnected) {
		return Plan{}, inspectError(CodePlanInvalid)
	}

	if inspected.unsafeCode != "" {
		return Plan{}, inspectError(inspected.unsafeCode)
	}
	source, err := adapter.planSource(inspected)
	if err != nil {
		return Plan{}, err
	}
	plan := Plan{
		DesiredState: desired,
		Source:       source,
	}
	switch desired {
	case DesiredConnected:
		plan.Disposition = PlanReconcileRequired
		plan.Endpoint = DesiredEndpoint{
			Operation: EndpointEnsure,
			Provider: ProviderSnapshot{
				ID:      CustomEndpointName,
				Type:    DesiredProviderType,
				BaseURL: canonicalBaseURL(),
			},
			PlatformKey: PlatformKeyEnsurePresent,
		}
	case DesiredDisconnected:
		plan.Disposition = PlanReconcileRequired
		if source.EndpointVisibility == EndpointAbsent {
			plan.Disposition = PlanNoOp
		}
		plan.Endpoint = DesiredEndpoint{
			Operation: EndpointRemove,
			Provider: ProviderSnapshot{
				ID: CustomEndpointName,
			},
			PlatformKey: PlatformKeyRemoveWithEndpoint,
		}
	default:
		return Plan{}, inspectError(CodePlanInvalid)
	}
	if inspected.actionBlockReason() != "" {
		return Plan{}, inspectError(CodeApplyUnsupported)
	}
	return plan, nil
}

func (adapter *Adapter) planSource(inspected InspectResult) (SourcePrecondition, error) {
	switch inspected.presence {
	case PresenceAbsent:
		if !emptySnapshot(inspected.snapshot) {
			return SourcePrecondition{}, inspectError(CodePlanInvalid)
		}
		return SourcePrecondition{
			Presence:           PresenceAbsent,
			ConfigPath:         filepath.Join(adapter.home, ".hermes", "config.yaml"),
			EndpointVisibility: EndpointAbsent,
			HostFallback:       HostFallbackUnknown,
		}, nil
	case PresencePresent:
		snapshot := inspected.snapshot
		if !adapter.validSnapshotSource(snapshot) {
			return SourcePrecondition{}, inspectError(CodePlanInvalid)
		}
		return SourcePrecondition{
			files:               inspected.files,
			Presence:            PresencePresent,
			ConfigPath:          snapshot.ConfigPath,
			RawSHA256:           snapshot.RawSHA256,
			SecondaryConfigPath: snapshot.SecondaryConfigPath,
			SecondaryRawSHA256:  snapshot.SecondaryRawSHA256,
			Dual:                snapshot.Dual,
			EndpointVisibility:  snapshot.EndpointVisibility,
			HostFallback:        snapshot.HostFallback,
		}, nil
	default:
		return SourcePrecondition{}, inspectError(CodePlanInvalid)
	}
}

func (adapter *Adapter) validSnapshotSource(snapshot Snapshot) bool {
	if snapshot.ConfigPath == "" || !filepath.IsAbs(snapshot.ConfigPath) ||
		filepath.Clean(snapshot.ConfigPath) != snapshot.ConfigPath ||
		zeroSHA256(snapshot.RawSHA256) ||
		!validEndpointVisibility(snapshot.EndpointVisibility) ||
		!validHostFallback(snapshot.HostFallback) {
		return false
	}
	for _, provider := range snapshot.Providers {
		if err := provider.Source.Validate(); err != nil {
			return false
		}
	}
	configDir := filepath.Join(adapter.home, ".hermes")
	yamlPath := filepath.Join(configDir, "config.yaml")
	jsonPath := filepath.Join(configDir, "config.json")

	if !snapshot.Dual {
		if snapshot.SecondaryConfigPath != "" || !zeroSHA256(snapshot.SecondaryRawSHA256) {
			return false
		}
		return snapshot.ConfigPath == yamlPath || snapshot.ConfigPath == jsonPath
	}

	if snapshot.ConfigPath != yamlPath || snapshot.SecondaryConfigPath != jsonPath ||
		zeroSHA256(snapshot.SecondaryRawSHA256) {
		return false
	}
	return true
}

func emptySnapshot(snapshot Snapshot) bool {
	return snapshot.ConfigPath == "" &&
		snapshot.SecondaryConfigPath == "" &&
		!snapshot.Dual &&
		len(snapshot.Providers) == 0 &&
		snapshot.EndpointVisibility == "" &&
		snapshot.HostFallback == "" &&
		zeroSHA256(snapshot.RawSHA256) &&
		zeroSHA256(snapshot.SecondaryRawSHA256)
}

func zeroSHA256(digest [32]byte) bool {
	return digest == [32]byte{}
}

func validEndpointVisibility(visibility EndpointVisibility) bool {
	switch visibility {
	case EndpointAbsent, EndpointVisible, EndpointMisconfigured:
		return true
	default:
		return false
	}
}

func validHostFallback(status HostFallbackStatus) bool {
	switch status {
	case HostFallbackNoBypass, HostFallbackMayBypass, HostFallbackUnknown:
		return true
	default:
		return false
	}
}

func (plan Plan) makeConfigPrivate() bool {
	if plan.DesiredState == DesiredDisconnected && plan.Source.EndpointVisibility == EndpointAbsent {
		return false
	}
	for _, id := range plan.Source.files {
		if id != (configFileIdentity{}) && id.mode.Perm() != 0o600 {
			return true
		}
	}
	return false
}
