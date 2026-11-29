package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"runtime"
	"strings"
)

const maxDoctorJSONBytes = 64 * 1024

type StateReason string

const (
	StateReasonNotInitialized     StateReason = "state_not_initialized"
	StateReasonMissing            StateReason = "state_missing"
	StateReasonReady              StateReason = "state_ready"
	StateReasonParentUnsafe       StateReason = "state_parent_unsafe"
	StateReasonRootSymlink        StateReason = "state_root_symlink"
	StateReasonRootWrongType      StateReason = "state_root_wrong_type"
	StateReasonRootWrongOwner     StateReason = "state_root_wrong_owner"
	StateReasonRootPermissions    StateReason = "state_root_permissions"
	StateReasonFileSymlink        StateReason = "state_file_symlink"
	StateReasonFileWrongType      StateReason = "state_file_wrong_type"
	StateReasonFileWrongOwner     StateReason = "state_file_wrong_owner"
	StateReasonFilePermissions    StateReason = "state_file_permissions"
	StateReasonTooLarge           StateReason = "state_too_large"
	StateReasonCorrupt            StateReason = "state_corrupt"
	StateReasonDuplicateField     StateReason = "state_duplicate_field"
	StateReasonUnknownField       StateReason = "state_unknown_field"
	StateReasonTrailingData       StateReason = "state_trailing_data"
	StateReasonUnsupportedVersion StateReason = "state_unsupported_version"
	StateReasonInvalidValue       StateReason = "state_invalid_value"
	StateReasonCodecUnavailable   StateReason = "state_codec_unavailable"
	StateReasonCredentialInvalid  StateReason = "state_credential_invalid" //nolint:gosec // This constant is an allowlisted public error code, not a credential.
	StateReasonLockPathUnsafe     StateReason = "state_lock_path_unsafe"
	StateReasonMutationInProgress StateReason = "state_mutation_in_progress"
	StateReasonTempOrphaned       StateReason = "state_temp_orphaned"
	StateReasonTempUnclassified   StateReason = "state_temp_unclassified"
	StateReasonTempUnsafe         StateReason = "state_temp_unsafe"
	StateReasonInspectionRaced    StateReason = "state_inspection_raced"
	StateReasonIOUnavailable      StateReason = "state_io_unavailable"
)

type StateInspection struct {
	reasons []StateReason
}

func NewStateInspection(reasons []StateReason) (StateInspection, error) {
	inspection := StateInspection{reasons: append([]StateReason(nil), reasons...)}
	if err := inspection.validate(); err != nil {
		return StateInspection{}, err
	}
	return inspection, nil
}

func (inspection StateInspection) Reasons() []StateReason {
	return append([]StateReason(nil), inspection.reasons...)
}

func (inspection StateInspection) validate() error {
	if len(inspection.reasons) == 0 || len(inspection.reasons) > 5 {
		return errors.New("invalid_state_inspection")
	}
	seen := make(map[StateReason]struct{}, len(inspection.reasons))
	lastOrder := -1
	hasRace := false
	hasMutation := false
	hasStableState := false
	hasSafeTemp := false
	hasTerminal := false
	stateResults := 0
	raceRetainedStateOnly := true
	raceStateResults := make([]StateReason, 0, 2)
	for _, reason := range inspection.reasons {
		check, order, terminal, ok := stateCheck(reason)
		if !ok || check.code != string(reason) || order < lastOrder {
			return errors.New("invalid_state_inspection")
		}
		if _, duplicate := seen[reason]; duplicate {
			return errors.New("invalid_state_inspection")
		}
		seen[reason] = struct{}{}
		lastOrder = order
		if terminal && len(inspection.reasons) != 1 {
			return errors.New("invalid_state_inspection")
		}
		hasTerminal = hasTerminal || terminal
		if isStateResult(reason) {
			stateResults++
			raceRetainedStateOnly = raceRetainedStateOnly && isRaceRetainedState(reason)
			raceStateResults = append(raceStateResults, reason)
		}
		switch reason {
		case StateReasonInspectionRaced:
			hasRace = true
		case StateReasonMutationInProgress:
			hasMutation = true
		case StateReasonMissing, StateReasonReady:
			hasStableState = true
		case StateReasonTempOrphaned, StateReasonTempUnclassified:
			hasSafeTemp = true
		case StateReasonIOUnavailable:
			if len(inspection.reasons) != 1 {
				return errors.New("invalid_state_inspection")
			}
			hasTerminal = true
		}
	}
	if hasRace && (hasMutation || hasStableState || hasSafeTemp) {
		return errors.New("invalid_state_inspection")
	}
	if hasMutation && hasSafeTemp {
		return errors.New("invalid_state_inspection")
	}
	if hasRace {
		if stateResults > 2 || !raceRetainedStateOnly {
			return errors.New("invalid_state_inspection")
		}
		if stateResults == 2 && (raceStateResults[0] != StateReasonTooLarge || !isStateFileReason(raceStateResults[1])) {
			return errors.New("invalid_state_inspection")
		}
	} else if !hasTerminal && stateResults != 1 {
		return errors.New("invalid_state_inspection")
	}
	return nil
}

func isStateResult(reason StateReason) bool {
	switch reason {
	case StateReasonMissing, StateReasonReady,
		StateReasonFileSymlink, StateReasonFileWrongType, StateReasonFileWrongOwner, StateReasonFilePermissions,
		StateReasonTooLarge, StateReasonCorrupt, StateReasonDuplicateField, StateReasonUnknownField,
		StateReasonTrailingData, StateReasonUnsupportedVersion, StateReasonInvalidValue,
		StateReasonCodecUnavailable, StateReasonCredentialInvalid:
		return true
	default:
		return false
	}
}

func isRaceRetainedState(reason StateReason) bool {
	switch reason {
	case StateReasonTooLarge:
		return true
	default:
		return isStateFileReason(reason)
	}
}

func isStateFileReason(reason StateReason) bool {
	switch reason {
	case StateReasonFileSymlink, StateReasonFileWrongType, StateReasonFileWrongOwner, StateReasonFilePermissions:
		return true
	default:
		return false
	}
}

type StateInspector interface {
	Inspect(context.Context) (StateInspection, error)
}

// UpdateStatus is the offline availability class reported by doctor.
type UpdateStatus string

const (
	UpdateStatusUnknown   UpdateStatus = "unknown"
	UpdateStatusUpToDate  UpdateStatus = "up_to_date"
	UpdateStatusAvailable UpdateStatus = "available"
)

func (status UpdateStatus) valid() bool {
	switch status {
	case UpdateStatusUnknown, UpdateStatusUpToDate, UpdateStatusAvailable:
		return true
	default:
		return false
	}
}

// BackgroundUpdateCheckStatus is the offline preference and its safety class.
type BackgroundUpdateCheckStatus string

const (
	BackgroundUpdateChecksEnabled     BackgroundUpdateCheckStatus = "enabled"
	BackgroundUpdateChecksDisabled    BackgroundUpdateCheckStatus = "disabled"
	BackgroundUpdateChecksInvalid     BackgroundUpdateCheckStatus = "invalid"
	BackgroundUpdateChecksUnsafe      BackgroundUpdateCheckStatus = "unsafe"
	BackgroundUpdateChecksUnavailable BackgroundUpdateCheckStatus = "unavailable"
)

// UpdateInspection is one validated offline update observation.
type UpdateInspection struct {
	status     UpdateStatus
	background BackgroundUpdateCheckStatus
}

func NewUpdateInspection(status UpdateStatus, background BackgroundUpdateCheckStatus) (UpdateInspection, error) {
	if _, valid := doctorBackgroundUpdateCheck(background); !status.valid() || !valid {
		return UpdateInspection{}, errors.New("invalid_update_inspection")
	}
	return UpdateInspection{status: status, background: background}, nil
}

func (inspection UpdateInspection) Status() UpdateStatus { return inspection.status }
func (inspection UpdateInspection) BackgroundChecks() BackgroundUpdateCheckStatus {
	return inspection.background
}

// UpdateInspector is the optional doctor capability that reports update
// availability. The state inspector may also implement it.
type UpdateInspector interface {
	InspectUpdate(context.Context) (UpdateInspection, error)
}

// ServiceBootInspector is an optional, read-only local service capability.
type ServiceBootInspector interface {
	ServiceLingerDisabled(context.Context) bool
}

type Doctor struct {
	inspector StateInspector
	update    UpdateInspector
	boot      ServiceBootInspector
}

func NewDoctor(inspector StateInspector) (*Doctor, error) {
	if interfaceIsNil(inspector) {
		return nil, errors.New("invalid_state_inspector")
	}
	doctor := &Doctor{inspector: inspector}
	if update, ok := inspector.(UpdateInspector); ok && !interfaceIsNil(update) {
		doctor.update = update
	}
	if boot, ok := inspector.(ServiceBootInspector); ok && !interfaceIsNil(boot) {
		doctor.boot = boot
	}
	return doctor, nil
}

type DoctorCheck struct {
	status  string
	code    string
	action  string
	message string
}

func (check DoctorCheck) Status() string  { return check.status }
func (check DoctorCheck) Code() string    { return check.code }
func (check DoctorCheck) Action() string  { return check.action }
func (check DoctorCheck) Message() string { return check.message }

type DoctorGroup struct {
	id     string
	label  string
	checks []DoctorCheck
}

func (group DoctorGroup) ID() string            { return group.id }
func (group DoctorGroup) Label() string         { return group.label }
func (group DoctorGroup) Checks() []DoctorCheck { return append([]DoctorCheck(nil), group.checks...) }

type DoctorReport struct {
	status string
	groups []DoctorGroup
}

func (report DoctorReport) Status() string { return report.status }

func (report DoctorReport) Groups() []DoctorGroup {
	groups := make([]DoctorGroup, len(report.groups))
	for index, group := range report.groups {
		groups[index] = DoctorGroup{id: group.id, label: group.label, checks: group.Checks()}
	}
	return groups
}

func (doctor *Doctor) Report(ctx context.Context) (DoctorReport, error) {
	if doctor == nil || interfaceIsNil(doctor.inspector) || ctx == nil {
		return DoctorReport{}, errors.New("invalid_doctor")
	}
	inspection, err := doctor.inspector.Inspect(ctx)
	if err != nil {
		inspection, err = NewStateInspection([]StateReason{StateReasonIOUnavailable})
		if err != nil {
			return DoctorReport{}, err
		}
	}
	if err := inspection.validate(); err != nil {
		return DoctorReport{}, err
	}
	updateCheck := doctorUpdateChecks[UpdateStatusUnknown]
	backgroundCheck, _ := doctorBackgroundUpdateCheck(BackgroundUpdateChecksUnavailable)
	if doctor.update != nil {
		inspected, err := doctor.update.InspectUpdate(ctx)
		if err == nil {
			if check, ok := doctorUpdateChecks[inspected.Status()]; ok {
				updateCheck = check
			}
			if check, ok := doctorBackgroundUpdateCheck(inspected.BackgroundChecks()); ok {
				backgroundCheck = check
			}
		}
	}
	report, err := newDoctorReportWithUpdate(inspection, updateCheck, backgroundCheck)
	if err == nil && doctor.boot != nil && doctor.boot.ServiceLingerDisabled(ctx) {
		report.groups[0].checks = append(report.groups[0].checks, doctorLingerCheck())
		report.status = overallStatus(report.groups)
	}
	return report, err
}

func newDoctorReport(inspection StateInspection) (DoctorReport, error) {
	backgroundCheck, _ := doctorBackgroundUpdateCheck(BackgroundUpdateChecksUnavailable)
	return newDoctorReportWithUpdate(inspection, doctorUpdateChecks[UpdateStatusUnknown], backgroundCheck)
}

func newDoctorReportWithUpdate(inspection StateInspection, updateCheck, backgroundCheck DoctorCheck) (DoctorReport, error) {
	return newDoctorReportForPlatform(runtime.GOOS, runtime.GOARCH, inspection, updateCheck, backgroundCheck)
}

func newDoctorReportForPlatform(goos, goarch string, inspection StateInspection, updateCheck, backgroundCheck DoctorCheck) (DoctorReport, error) {
	if err := inspection.validate(); err != nil {
		return DoctorReport{}, err
	}
	stateChecks := make([]DoctorCheck, 0, len(inspection.reasons))
	for _, reason := range inspection.reasons {
		check, _, _, ok := stateCheck(reason)
		if !ok {
			return DoctorReport{}, errors.New("invalid_doctor_reason")
		}
		stateChecks = append(stateChecks, check)
	}
	report := DoctorReport{
		groups: []DoctorGroup{
			{id: "system", label: "System", checks: []DoctorCheck{doctorSystemCheck(goos, goarch)}},
			{id: "local_state", label: "Local state", checks: stateChecks},
			{id: "updates", label: "Updates", checks: []DoctorCheck{updateCheck, backgroundCheck}},
		},
	}
	report.status = overallStatus(report.groups)
	if err := report.validate(); err != nil {
		return DoctorReport{}, err
	}
	return report, nil
}

func (report DoctorReport) validate() error {
	if len(report.groups) != 3 || report.groups[0].id != "system" || report.groups[0].label != "System" ||
		report.groups[1].id != "local_state" || report.groups[1].label != "Local state" ||
		report.groups[2].id != "updates" || report.groups[2].label != "Updates" ||
		(len(report.groups[0].checks) != 1 && len(report.groups[0].checks) != 2) || len(report.groups[1].checks) == 0 ||
		len(report.groups[2].checks) != 2 {
		return errors.New("invalid_doctor_report")
	}
	if len(report.groups[0].checks) == 2 && report.groups[0].checks[1] != doctorLingerCheck() {
		return errors.New("invalid_doctor_report")
	}
	if systemCheck := report.groups[0].checks[0]; systemCheck != doctorSystemSupportedCheck() && systemCheck != doctorSystemUnsupportedCheck() {
		return errors.New("invalid_doctor_report")
	}
	for _, check := range report.groups[1].checks {
		canonical, _, _, ok := stateCheck(StateReason(check.code))
		if !ok || canonical != check {
			return errors.New("invalid_doctor_report")
		}
	}
	if canonical, ok := doctorUpdateCheck(report.groups[2].checks[0].code); !ok || canonical != report.groups[2].checks[0] {
		return errors.New("invalid_doctor_report")
	}
	background := report.groups[2].checks[1]
	backgroundStatus := BackgroundUpdateCheckStatus(strings.TrimPrefix(background.code, "background_update_checks_"))
	if canonical, ok := doctorBackgroundUpdateCheck(backgroundStatus); !ok || canonical != background {
		return errors.New("invalid_doctor_report")
	}
	if report.status != overallStatus(report.groups) {
		return errors.New("invalid_doctor_report")
	}
	return nil
}

func doctorSystemSupportedCheck() DoctorCheck {
	return DoctorCheck{
		status:  "ok",
		code:    "system_supported",
		message: "Supported operating system and architecture.",
	}
}

func doctorSystemUnsupportedCheck() DoctorCheck {
	return DoctorCheck{
		status:  "warning",
		code:    "system_unsupported",
		message: "Unsupported operating system or architecture. w8ro supports macOS on Apple silicon and Linux on x86_64.",
	}
}

func doctorSystemCheck(goos, goarch string) DoctorCheck {
	if (goos == "darwin" && goarch == "arm64") || (goos == "linux" && goarch == "amd64") {
		return doctorSystemSupportedCheck()
	}
	return doctorSystemUnsupportedCheck()
}

func doctorLingerCheck() DoctorCheck {
	return DoctorCheck{status: "warning", code: "service_linger_disabled",
		message: "The background service stops when you log out. Run 'loginctl enable-linger \"$USER\"'."}
}

func overallStatus(groups []DoctorGroup) string {
	status := "ok"
	for _, group := range groups {
		for _, check := range group.checks {
			switch check.status {
			case "unsafe":
				return "unsafe"
			case "warning":
				status = "warning"
			}
		}
	}
	return status
}

func (report DoctorReport) ExitCode() int {
	switch report.status {
	case "ok":
		return 0
	case "warning":
		return 1
	case "unsafe":
		return 2
	default:
		return 1
	}
}

func renderDoctorHuman(report DoctorReport) ([]byte, error) {
	if err := report.validate(); err != nil {
		return nil, err
	}
	var output bytes.Buffer
	for groupIndex, group := range report.groups {
		if groupIndex != 0 {
			output.WriteByte('\n')
		}
		output.WriteString(group.label)
		output.WriteByte('\n')
		for _, check := range group.checks {
			label := map[string]string{"ok": "OK", "info": "INFO", "warning": "WARN", "unsafe": "UNSAFE"}[check.status]
			if label == "" {
				return nil, errors.New("invalid_doctor_status")
			}
			output.WriteByte('[')
			output.WriteString(label)
			output.WriteString("] ")
			output.WriteString(check.message)
			output.WriteByte('\n')
		}
	}
	return output.Bytes(), nil
}

type doctorJSONReport struct {
	SchemaVersion int               `json:"schema_version"`
	Status        string            `json:"status"`
	Groups        []doctorJSONGroup `json:"groups"`
}

type doctorJSONGroup struct {
	ID     string            `json:"id"`
	Label  string            `json:"label"`
	Checks []doctorJSONCheck `json:"checks"`
}

type doctorJSONCheck struct {
	Status string `json:"status"`
	Code   string `json:"code"`
	Action string `json:"action,omitempty"`
}

func renderDoctorJSON(report DoctorReport) ([]byte, error) {
	if err := report.validate(); err != nil {
		return nil, err
	}
	encoded := doctorJSONReport{SchemaVersion: 1, Status: report.status, Groups: make([]doctorJSONGroup, 0, 3)}
	for _, group := range report.groups {
		jsonGroup := doctorJSONGroup{ID: group.id, Label: group.label, Checks: make([]doctorJSONCheck, 0, len(group.checks))}
		for _, check := range group.checks {
			jsonGroup.Checks = append(jsonGroup.Checks, doctorJSONCheck{Status: check.status, Code: check.code, Action: check.action})
		}
		encoded.Groups = append(encoded.Groups, jsonGroup)
	}
	output, err := json.MarshalIndent(encoded, "", "  ")
	if err != nil {
		return nil, err
	}
	if len(output)+1 > maxDoctorJSONBytes {
		return nil, errors.New("doctor_json_too_large")
	}
	output = append(output, '\n')
	return output, nil
}

func stateCheck(reason StateReason) (DoctorCheck, int, bool, bool) {
	permissionAction := "review_local_permissions"
	switch reason {
	case StateReasonNotInitialized:
		return DoctorCheck{status: "info", code: string(reason), message: "Local state is not initialized."}, 2, true, true
	case StateReasonMissing:
		return DoctorCheck{status: "info", code: string(reason), message: "Local state has not been created yet."}, 2, false, true
	case StateReasonReady:
		return DoctorCheck{status: "ok", code: string(reason), message: "Local state is ready."}, 2, false, true
	case StateReasonParentUnsafe:
		return DoctorCheck{status: "unsafe", code: string(reason), action: permissionAction, message: "The local state parent directory is unsafe. Review local state ownership and permissions."}, 0, true, true
	case StateReasonRootSymlink:
		return DoctorCheck{status: "unsafe", code: string(reason), action: permissionAction, message: "The local state root is a symbolic link. Review local state ownership and permissions."}, 0, true, true
	case StateReasonRootWrongType:
		return DoctorCheck{status: "unsafe", code: string(reason), action: permissionAction, message: "The local state root is not a directory. Review local state ownership and permissions."}, 0, true, true
	case StateReasonRootWrongOwner:
		return DoctorCheck{status: "unsafe", code: string(reason), action: permissionAction, message: "The local state root owner is unsafe. Review local state ownership and permissions."}, 0, true, true
	case StateReasonRootPermissions:
		return DoctorCheck{status: "unsafe", code: string(reason), action: permissionAction, message: "Local state root permissions are unsafe. Review local state ownership and permissions."}, 0, true, true
	case StateReasonFileSymlink:
		return DoctorCheck{status: "unsafe", code: string(reason), action: permissionAction, message: "The local state file is a symbolic link. Review local state ownership and permissions."}, 2, false, true
	case StateReasonFileWrongType:
		return DoctorCheck{status: "unsafe", code: string(reason), action: permissionAction, message: "The local state file is not a regular file. Review local state ownership and permissions."}, 2, false, true
	case StateReasonFileWrongOwner:
		return DoctorCheck{status: "unsafe", code: string(reason), action: permissionAction, message: "The local state file owner is unsafe. Review local state ownership and permissions."}, 2, false, true
	case StateReasonFilePermissions:
		return DoctorCheck{status: "unsafe", code: string(reason), action: permissionAction, message: "Local state file permissions are unsafe. Review local state ownership and permissions."}, 2, false, true
	case StateReasonTooLarge:
		return DoctorCheck{status: "unsafe", code: string(reason), message: "Local state exceeds the supported size limit."}, 2, false, true
	case StateReasonCorrupt:
		return DoctorCheck{status: "unsafe", code: string(reason), message: "Local state is corrupt."}, 2, false, true
	case StateReasonDuplicateField:
		return DoctorCheck{status: "unsafe", code: string(reason), message: "Local state contains a duplicate field."}, 2, false, true
	case StateReasonUnknownField:
		return DoctorCheck{status: "unsafe", code: string(reason), message: "Local state contains an unknown field."}, 2, false, true
	case StateReasonTrailingData:
		return DoctorCheck{status: "unsafe", code: string(reason), message: "Local state contains trailing data."}, 2, false, true
	case StateReasonUnsupportedVersion:
		return DoctorCheck{status: "unsafe", code: string(reason), action: "use_compatible_version", message: "Local state uses an unsupported schema version. Use a compatible w8ro version."}, 2, false, true
	case StateReasonInvalidValue:
		return DoctorCheck{status: "unsafe", code: string(reason), message: "Local state contains an invalid value."}, 2, false, true
	case StateReasonCodecUnavailable:
		return DoctorCheck{status: "unsafe", code: string(reason), message: "A required local state credential codec is unavailable."}, 2, false, true
	case StateReasonCredentialInvalid:
		return DoctorCheck{status: "unsafe", code: string(reason), message: "Local state contains an invalid provider credential."}, 2, false, true
	case StateReasonLockPathUnsafe:
		return DoctorCheck{status: "unsafe", code: string(reason), action: permissionAction, message: "The local state lock path is unsafe. Review local state ownership and permissions."}, 1, false, true
	case StateReasonMutationInProgress:
		return DoctorCheck{status: "warning", code: string(reason), action: "retry", message: "A local state mutation is in progress. Retry the command."}, 1, false, true
	case StateReasonTempOrphaned:
		return DoctorCheck{status: "warning", code: string(reason), message: "A verified orphaned state temporary file was found."}, 3, false, true
	case StateReasonTempUnclassified:
		return DoctorCheck{status: "warning", code: string(reason), action: "retry", message: "A state temporary file could not be classified safely. Retry the command."}, 3, false, true
	case StateReasonTempUnsafe:
		return DoctorCheck{status: "unsafe", code: string(reason), action: permissionAction, message: "A local state temporary path is unsafe. Review local state ownership and permissions."}, 3, false, true
	case StateReasonInspectionRaced:
		return DoctorCheck{status: "warning", code: string(reason), action: "retry", message: "Local state changed during inspection. Retry the command."}, 4, false, true
	case StateReasonIOUnavailable:
		return DoctorCheck{status: "unsafe", code: string(reason), action: "retry", message: "Local state could not be inspected safely. Retry the command."}, 2, false, true
	default:
		return DoctorCheck{}, 0, false, false
	}
}

var doctorUpdateChecks = map[UpdateStatus]DoctorCheck{
	UpdateStatusAvailable: {
		status: "info", code: "update_available",
		message: "A newer w8ro version is available. Run 'w8ro update' to upgrade.",
	},
	UpdateStatusUpToDate: {
		status: "ok", code: "update_up_to_date",
		message: "w8ro is up to date.",
	},
	UpdateStatusUnknown: {
		status: "info", code: "update_unknown",
		message: "Update status is unknown. Run 'w8ro update --check' to check.",
	},
}

func doctorUpdateCheck(code string) (DoctorCheck, bool) {
	for _, check := range doctorUpdateChecks {
		if check.code == code {
			return check, true
		}
	}
	return DoctorCheck{}, false
}

func doctorBackgroundUpdateCheck(status BackgroundUpdateCheckStatus) (DoctorCheck, bool) {
	check := DoctorCheck{code: "background_update_checks_" + string(status)}
	switch status {
	case BackgroundUpdateChecksEnabled:
		check.status, check.message = "info", "Background update checks are enabled."
	case BackgroundUpdateChecksDisabled:
		check.status, check.message = "info", "Background update checks are disabled. Run 'w8ro update --check' to check manually."
	case BackgroundUpdateChecksInvalid:
		check.status, check.action = "warning", "reset_setting"
		check.message = "Background update check setting is invalid; background checks are disabled. Run 'w8ro update --background-check=on' to reset it."
	case BackgroundUpdateChecksUnsafe:
		check.status, check.action = "unsafe", "review_local_permissions"
		check.message = "Background update check setting is unsafe; background checks are disabled. Review local state ownership and permissions."
	case BackgroundUpdateChecksUnavailable:
		check.status, check.action = "warning", "retry"
		check.message = "Background update check setting could not be read; background checks are disabled. Retry the command."
	default:
		return DoctorCheck{}, false
	}
	return check, true
}

func interfaceIsNil(value any) bool {
	if value == nil {
		return true
	}
	reflected := reflect.ValueOf(value)
	switch reflected.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return reflected.IsNil()
	default:
		return false
	}
}
