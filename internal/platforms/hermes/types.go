package hermes

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/config"
)

const (
	PlatformID         = "hermes"
	DisplayName        = "Hermes Agent"
	CustomEndpointName = config.PlatformConnectionName
	Protocol           = "openai-compatible chat_completions"

	CapabilityInspect = "inspect"
	CapabilityPlan    = "plan"
	CapabilityApply   = "apply"
)

type Descriptor struct {
	ID                 string
	DisplayName        string
	CustomEndpointName string
	Protocol           string
	Capabilities       []string
}

func PlatformDescriptor() Descriptor {
	return Descriptor{
		ID:                 PlatformID,
		DisplayName:        DisplayName,
		CustomEndpointName: CustomEndpointName,
		Protocol:           Protocol,
		Capabilities:       []string{CapabilityInspect, CapabilityPlan, CapabilityApply, string(app.PlatformCapabilityStaticModelList)},
	}
}

type Presence string

const (
	PresenceAbsent  Presence = "absent"
	PresencePresent Presence = "present"
)

type configFormat uint8

const (
	configUnknown configFormat = iota
	configYAML
	configJSON
)

type EndpointVisibility string

const (
	EndpointAbsent        EndpointVisibility = "absent"
	EndpointVisible       EndpointVisibility = "visible"
	EndpointMisconfigured EndpointVisibility = "misconfigured"
)

type HostFallbackStatus string

const (
	HostFallbackNoBypass  HostFallbackStatus = "no_bypass"
	HostFallbackMayBypass HostFallbackStatus = "may_bypass"
	HostFallbackUnknown   HostFallbackStatus = "unknown"
)

type ProviderSource string

const (
	ProviderSourceYAML ProviderSource = "config.yaml"
	ProviderSourceJSON ProviderSource = "config.json"
	ProviderSourceBoth ProviderSource = "both"
)

func (s ProviderSource) Validate() error {
	switch s {
	case ProviderSourceYAML, ProviderSourceJSON, ProviderSourceBoth:
		return nil
	default:
		return inspectError(CodeInvalid)
	}
}

type ProviderSnapshot struct {
	ID           string
	Type         string
	BaseURL      string
	DefaultModel string
	Source       ProviderSource
}

type Snapshot struct {
	ConfigPath          string
	RawSHA256           [32]byte
	SecondaryConfigPath string
	SecondaryRawSHA256  [32]byte
	Dual                bool
	Providers           []ProviderSnapshot
	EndpointVisibility  EndpointVisibility
	HostFallback        HostFallbackStatus
}

type InspectResult struct {
	unsupportedConfig bool
	issue             app.PlatformConnectionIssue
	unsafeCode        Code
	files             [2]configFileIdentity
	presence          Presence
	snapshot          Snapshot
	modelList         app.PlatformModelListStatus
	ownedModels       []configModelList
}

func (result InspectResult) Presence() Presence {
	return result.presence
}

func (result InspectResult) IsAbsent() bool {
	return result.presence == PresenceAbsent
}

func (result InspectResult) Snapshot() (Snapshot, bool) {
	if result.presence != PresencePresent {
		return Snapshot{}, false
	}
	return cloneSnapshot(result.snapshot), true
}

func absentResult() InspectResult {
	return InspectResult{presence: PresenceAbsent}
}

func snapshotResult(snapshot Snapshot) InspectResult {
	return InspectResult{
		presence: PresencePresent,
		snapshot: cloneSnapshot(snapshot),
	}
}

// String renders only the public typed accessor facts. Raw config digest,
// metadata and paths never appear in any formatting path.
func (result InspectResult) String() string {
	return "InspectResult{presence:" + string(result.presence) + "}"
}

func (result InspectResult) GoString() string {
	return "InspectResult{<redacted>}"
}

func (result InspectResult) Format(state fmt.State, verb rune) {
	_, _ = io.WriteString(state, result.String())
}

func cloneSnapshot(snapshot Snapshot) Snapshot {
	clone := snapshot
	clone.Providers = append([]ProviderSnapshot(nil), snapshot.Providers...)
	return clone
}

type Code string

const (
	CodeInvalid                 Code = "hermes_inspect_invalid"
	CodeTooLarge                Code = "hermes_inspect_too_large"
	CodeUnavailable             Code = "hermes_inspect_unavailable"
	CodeUnsupported             Code = "hermes_inspect_unsupported"
	CodePlanInvalid             Code = "hermes_plan_invalid"
	CodeApplyInvalid            Code = "hermes_apply_invalid"
	CodeApplyStale              Code = "hermes_apply_stale"
	CodeApplyUnavailable        Code = "hermes_apply_unavailable"
	CodeApplyUnsupported        Code = "hermes_apply_unsupported"
	CodeApplyVerificationFailed Code = "hermes_apply_verification_failed"
	CodeApplyUncertain          Code = "hermes_apply_uncertain"
	CodeApplyPartialMutation    Code = "hermes_apply_partial_mutation"
	CodeHomeMissing             Code = "hermes_home_missing"
	CodeHomeUnsafe              Code = "hermes_home_unsafe"
	CodeDirectoryUnsafe         Code = "hermes_directory_unsafe"
)

func modelSyncErrorCodes() []app.PlatformErrorCode {
	return []app.PlatformErrorCode{
		app.PlatformErrorCode(CodeUnavailable),
		app.PlatformErrorCode(CodeInvalid),
		app.PlatformErrorCode(CodeTooLarge),
		app.PlatformErrorCode(CodeUnsupported),
		app.PlatformErrorCode(CodeDirectoryUnsafe),
		app.PlatformErrorCode(CodeHomeUnsafe),
		app.PlatformErrorCode(CodeApplyStale),
		app.PlatformErrorCode(CodeApplyUnavailable),
		app.PlatformErrorCode(CodeApplyUnsupported),
		app.PlatformErrorCode(CodeApplyUncertain),
		app.PlatformErrorCode(CodeApplyVerificationFailed),
		app.PlatformErrorCode(CodeApplyPartialMutation),
	}
}

type Error struct {
	code Code
}

func (err *Error) Error() string {
	if err == nil {
		return string(CodeUnavailable)
	}
	return string(err.code)
}

func (err *Error) Code() Code {
	if err == nil {
		return CodeUnavailable
	}
	return err.code
}

func (err *Error) Is(target error) bool {
	var other *Error
	return errors.As(target, &other) && err.Code() == other.Code()
}

func inspectError(code Code) error {
	return &Error{code: code}
}

func validHome(home string) bool {
	return strings.TrimSpace(home) != ""
}
