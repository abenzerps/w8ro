package app

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
)

type doctorTestInspector struct {
	inspection StateInspection
	err        error
	calls      int
}

func (inspector *doctorTestInspector) Inspect(context.Context) (StateInspection, error) {
	inspector.calls++
	return inspector.inspection, inspector.err
}

func (inspector *doctorTestInspector) InspectUpdate(context.Context) (UpdateInspection, error) {
	return NewUpdateInspection(UpdateStatusUnknown, BackgroundUpdateChecksEnabled)
}

func TestDoctorReasonRegistry(t *testing.T) {
	tests := []struct {
		reason  StateReason
		status  string
		action  string
		message string
	}{
		{StateReasonNotInitialized, "info", "", "Local state is not initialized."},
		{StateReasonMissing, "info", "", "Local state has not been created yet."},
		{StateReasonReady, "ok", "", "Local state is ready."},
		{StateReasonParentUnsafe, "unsafe", "review_local_permissions", "The local state parent directory is unsafe. Review local state ownership and permissions."},
		{StateReasonRootSymlink, "unsafe", "review_local_permissions", "The local state root is a symbolic link. Review local state ownership and permissions."},
		{StateReasonRootWrongType, "unsafe", "review_local_permissions", "The local state root is not a directory. Review local state ownership and permissions."},
		{StateReasonRootWrongOwner, "unsafe", "review_local_permissions", "The local state root owner is unsafe. Review local state ownership and permissions."},
		{StateReasonRootPermissions, "unsafe", "review_local_permissions", "Local state root permissions are unsafe. Review local state ownership and permissions."},
		{StateReasonFileSymlink, "unsafe", "review_local_permissions", "The local state file is a symbolic link. Review local state ownership and permissions."},
		{StateReasonFileWrongType, "unsafe", "review_local_permissions", "The local state file is not a regular file. Review local state ownership and permissions."},
		{StateReasonFileWrongOwner, "unsafe", "review_local_permissions", "The local state file owner is unsafe. Review local state ownership and permissions."},
		{StateReasonFilePermissions, "unsafe", "review_local_permissions", "Local state file permissions are unsafe. Review local state ownership and permissions."},
		{StateReasonTooLarge, "unsafe", "", "Local state exceeds the supported size limit."},
		{StateReasonCorrupt, "unsafe", "", "Local state is corrupt."},
		{StateReasonDuplicateField, "unsafe", "", "Local state contains a duplicate field."},
		{StateReasonUnknownField, "unsafe", "", "Local state contains an unknown field."},
		{StateReasonTrailingData, "unsafe", "", "Local state contains trailing data."},
		{StateReasonUnsupportedVersion, "unsafe", "use_compatible_version", "Local state uses an unsupported schema version. Use a compatible w8ro version."},
		{StateReasonInvalidValue, "unsafe", "", "Local state contains an invalid value."},
		{StateReasonCodecUnavailable, "unsafe", "", "A required local state credential codec is unavailable."},
		{StateReasonCredentialInvalid, "unsafe", "", "Local state contains an invalid provider credential."},
		{StateReasonLockPathUnsafe, "unsafe", "review_local_permissions", "The local state lock path is unsafe. Review local state ownership and permissions."},
		{StateReasonMutationInProgress, "warning", "retry", "A local state mutation is in progress. Retry the command."},
		{StateReasonTempOrphaned, "warning", "", "A verified orphaned state temporary file was found."},
		{StateReasonTempUnclassified, "warning", "retry", "A state temporary file could not be classified safely. Retry the command."},
		{StateReasonTempUnsafe, "unsafe", "review_local_permissions", "A local state temporary path is unsafe. Review local state ownership and permissions."},
		{StateReasonInspectionRaced, "warning", "retry", "Local state changed during inspection. Retry the command."},
		{StateReasonIOUnavailable, "unsafe", "retry", "Local state could not be inspected safely. Retry the command."},
	}
	for _, test := range tests {
		t.Run(string(test.reason), func(t *testing.T) {
			check, _, _, ok := stateCheck(test.reason)
			if !ok || check.status != test.status || check.code != string(test.reason) ||
				check.action != test.action || check.message != test.message || check.Message() != test.message {
				t.Fatalf("stateCheck(%q) = %#v", test.reason, check)
			}
		})
	}
}

func TestDoctorHumanGoldenBytes(t *testing.T) {
	tests := []struct {
		name    string
		reasons []StateReason
		want    string
	}{
		{
			name: "fresh install", reasons: []StateReason{StateReasonNotInitialized},
			want: "System\n[OK] Supported operating system and architecture.\n\nLocal state\n[INFO] Local state is not initialized.\n" + doctorUpdateUnknownHuman,
		},
		{
			name: "valid", reasons: []StateReason{StateReasonReady},
			want: "System\n[OK] Supported operating system and architecture.\n\nLocal state\n[OK] Local state is ready.\n" + doctorUpdateUnknownHuman,
		},
		{
			name: "orphan", reasons: []StateReason{StateReasonReady, StateReasonTempOrphaned},
			want: "System\n[OK] Supported operating system and architecture.\n\nLocal state\n[OK] Local state is ready.\n[WARN] A verified orphaned state temporary file was found.\n" + doctorUpdateUnknownHuman,
		},
		{
			name: "unclassified", reasons: []StateReason{StateReasonReady, StateReasonTempUnclassified},
			want: "System\n[OK] Supported operating system and architecture.\n\nLocal state\n[OK] Local state is ready.\n[WARN] A state temporary file could not be classified safely. Retry the command.\n" + doctorUpdateUnknownHuman,
		},
		{
			name: "root permissions", reasons: []StateReason{StateReasonRootPermissions},
			want: "System\n[OK] Supported operating system and architecture.\n\nLocal state\n[UNSAFE] Local state root permissions are unsafe. Review local state ownership and permissions.\n" + doctorUpdateUnknownHuman,
		},
		{
			name: "corrupt", reasons: []StateReason{StateReasonCorrupt},
			want: "System\n[OK] Supported operating system and architecture.\n\nLocal state\n[UNSAFE] Local state is corrupt.\n" + doctorUpdateUnknownHuman,
		},
		{
			name: "oversize", reasons: []StateReason{StateReasonTooLarge},
			want: "System\n[OK] Supported operating system and architecture.\n\nLocal state\n[UNSAFE] Local state exceeds the supported size limit.\n" + doctorUpdateUnknownHuman,
		},
		{
			name: "mutation", reasons: []StateReason{StateReasonMutationInProgress, StateReasonReady},
			want: "System\n[OK] Supported operating system and architecture.\n\nLocal state\n[WARN] A local state mutation is in progress. Retry the command.\n[OK] Local state is ready.\n" + doctorUpdateUnknownHuman,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			report := doctorReportForReasons(t, test.reasons)
			got, err := renderDoctorHuman(report)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != test.want {
				t.Fatalf("human = %q, want %q", got, test.want)
			}
		})
	}
}

func TestDoctorJSONGoldenBytes(t *testing.T) {
	report := doctorReportForReasons(t, []StateReason{StateReasonNotInitialized})
	got, err := renderDoctorJSON(report)
	if err != nil {
		t.Fatal(err)
	}
	want := `{
  "schema_version": 1,
  "status": "ok",
  "groups": [
    {
      "id": "system",
      "label": "System",
      "checks": [
        {
          "status": "ok",
          "code": "system_supported"
        }
      ]
    },
    {
      "id": "local_state",
      "label": "Local state",
      "checks": [
        {
          "status": "info",
          "code": "state_not_initialized"
        }
      ]
    },
    {
      "id": "updates",
      "label": "Updates",
      "checks": [
        {
          "status": "info",
          "code": "update_unknown"
        },
        {
          "status": "info",
          "code": "background_update_checks_enabled"
        }
      ]
    }
  ]
}
`
	if string(got) != want {
		t.Fatalf("JSON = %q, want %q", got, want)
	}
	if len(got) > maxDoctorJSONBytes || !bytes.HasSuffix(got, []byte("}\n")) {
		t.Fatalf("JSON bounds/final LF invalid")
	}

	warning := doctorReportForReasons(t, []StateReason{StateReasonMutationInProgress, StateReasonReady})
	encoded, err := renderDoctorJSON(warning)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(encoded, []byte(`"action": "retry"`)) || bytes.Contains(encoded, []byte(`"message"`)) {
		t.Fatalf("JSON action/message contract violated: %s", encoded)
	}
}

func TestDoctorRacedCombinedFindingsGoldenBytes(t *testing.T) {
	reasons := []StateReason{
		StateReasonLockPathUnsafe,
		StateReasonTooLarge,
		StateReasonFilePermissions,
		StateReasonTempUnsafe,
		StateReasonInspectionRaced,
	}
	report := doctorReportForReasons(t, reasons)
	if report.Status() != "unsafe" || report.ExitCode() != 2 {
		t.Fatalf("report = %q/%d, want unsafe/2", report.Status(), report.ExitCode())
	}

	human, err := renderDoctorHuman(report)
	if err != nil {
		t.Fatal(err)
	}
	wantHuman := "System\n[OK] Supported operating system and architecture.\n\n" +
		"Local state\n" +
		"[UNSAFE] The local state lock path is unsafe. Review local state ownership and permissions.\n" +
		"[UNSAFE] Local state exceeds the supported size limit.\n" +
		"[UNSAFE] Local state file permissions are unsafe. Review local state ownership and permissions.\n" +
		"[UNSAFE] A local state temporary path is unsafe. Review local state ownership and permissions.\n" +
		"[WARN] Local state changed during inspection. Retry the command.\n" +
		doctorUpdateUnknownHuman
	if string(human) != wantHuman {
		t.Fatalf("human output = %q, want %q", human, wantHuman)
	}

	jsonOutput, err := renderDoctorJSON(report)
	if err != nil {
		t.Fatal(err)
	}
	wantJSON := `{
  "schema_version": 1,
  "status": "unsafe",
  "groups": [
    {
      "id": "system",
      "label": "System",
      "checks": [
        {
          "status": "ok",
          "code": "system_supported"
        }
      ]
    },
    {
      "id": "local_state",
      "label": "Local state",
      "checks": [
        {
          "status": "unsafe",
          "code": "state_lock_path_unsafe",
          "action": "review_local_permissions"
        },
        {
          "status": "unsafe",
          "code": "state_too_large"
        },
        {
          "status": "unsafe",
          "code": "state_file_permissions",
          "action": "review_local_permissions"
        },
        {
          "status": "unsafe",
          "code": "state_temp_unsafe",
          "action": "review_local_permissions"
        },
        {
          "status": "warning",
          "code": "state_inspection_raced",
          "action": "retry"
        }
      ]
    },
    {
      "id": "updates",
      "label": "Updates",
      "checks": [
        {
          "status": "info",
          "code": "update_unknown"
        },
        {
          "status": "info",
          "code": "background_update_checks_enabled"
        }
      ]
    }
  ]
}
`
	if string(jsonOutput) != wantJSON {
		t.Fatalf("JSON output = %q, want %q", jsonOutput, wantJSON)
	}
}

func TestStateInspectionAllowsOnlyRacedOversizeUnsafePair(t *testing.T) {
	fileReasons := []StateReason{
		StateReasonFileSymlink,
		StateReasonFileWrongType,
		StateReasonFileWrongOwner,
		StateReasonFilePermissions,
	}
	for _, reason := range fileReasons {
		if _, err := NewStateInspection([]StateReason{
			StateReasonTooLarge,
			reason,
			StateReasonInspectionRaced,
		}); err != nil {
			t.Fatalf("valid raced pair for %q rejected: %v", reason, err)
		}
	}

	invalid := [][]StateReason{
		{StateReasonFilePermissions, StateReasonTooLarge, StateReasonInspectionRaced},
		{StateReasonFileSymlink, StateReasonFilePermissions, StateReasonInspectionRaced},
		{StateReasonTooLarge, StateReasonCorrupt, StateReasonInspectionRaced},
		{StateReasonTooLarge, StateReasonFilePermissions, StateReasonFileWrongOwner, StateReasonInspectionRaced},
	}
	for _, reasons := range invalid {
		if _, err := NewStateInspection(reasons); err == nil {
			t.Fatalf("invalid raced combination %q accepted", reasons)
		}
	}
}

func TestDoctorOverallAndExitMatrix(t *testing.T) {
	tests := []struct {
		reasons []StateReason
		status  string
		exit    int
	}{
		{[]StateReason{StateReasonNotInitialized}, "ok", 0},
		{[]StateReason{StateReasonReady}, "ok", 0},
		{[]StateReason{StateReasonMutationInProgress, StateReasonReady}, "warning", 1},
		{[]StateReason{StateReasonReady, StateReasonTempOrphaned}, "warning", 1},
		{[]StateReason{StateReasonLockPathUnsafe, StateReasonReady}, "unsafe", 2},
	}
	for _, test := range tests {
		report := doctorReportForReasons(t, test.reasons)
		if report.Status() != test.status || report.ExitCode() != test.exit {
			t.Fatalf("report = %q/%d, want %q/%d", report.Status(), report.ExitCode(), test.status, test.exit)
		}
	}
}

func TestDoctorInspectionAndReportOwnership(t *testing.T) {
	reasons := []StateReason{StateReasonReady, StateReasonTempOrphaned}
	inspection, err := NewStateInspection(reasons)
	if err != nil {
		t.Fatal(err)
	}
	reasons[0] = StateReasonCorrupt
	returned := inspection.Reasons()
	returned[0] = StateReasonCorrupt
	if inspection.Reasons()[0] != StateReasonReady {
		t.Fatal("StateInspection shares mutable reason storage")
	}
	report, err := newDoctorReport(inspection)
	if err != nil {
		t.Fatal(err)
	}
	groups := report.Groups()
	groups[1].checks[0].code = "changed"
	if report.Groups()[1].Checks()[0].Code() != string(StateReasonReady) {
		t.Fatal("DoctorReport shares mutable check storage")
	}
}

func TestDoctorRejectsInvalidDTOsAndTypedNil(t *testing.T) {
	invalid := [][]StateReason{
		nil,
		{},
		{StateReasonReady, StateReasonReady},
		{StateReasonLockPathUnsafe},
		{StateReasonTempOrphaned},
		{StateReasonReady, StateReasonLockPathUnsafe},
		{StateReasonReady, StateReasonCorrupt},
		{StateReasonMutationInProgress, StateReasonReady, StateReasonTempOrphaned},
		{StateReasonReady, StateReasonInspectionRaced},
		{StateReasonCorrupt, StateReasonInspectionRaced},
		{StateReason("unknown")},
	}
	for _, reasons := range invalid {
		if _, err := NewStateInspection(reasons); err == nil {
			t.Fatalf("NewStateInspection(%q) succeeded", reasons)
		}
	}
	if _, err := renderDoctorJSON(DoctorReport{}); err == nil {
		t.Fatal("zero report rendered")
	}
	for _, report := range []DoctorReport{
		{status: "ok", groups: []DoctorGroup{{id: "system", label: "System"}}},
		{status: "unsafe", groups: []DoctorGroup{
			{id: "system", label: "System", checks: []DoctorCheck{{status: "ok", code: "system_supported", message: "Supported operating system and architecture."}}},
			{id: "local_state", label: "Local state", checks: []DoctorCheck{{status: "unsafe", code: "unknown"}}},
		}},
	} {
		if _, err := renderDoctorHuman(report); err == nil {
			t.Fatal("invalid report rendered")
		}
	}
	var typedNil *doctorTestInspector
	if _, err := NewDoctor(typedNil); err == nil {
		t.Fatal("NewDoctor(typed nil) succeeded")
	}
}

func TestRunDoctorDispatchAndOutputFailures(t *testing.T) {
	ready, err := NewStateInspection([]StateReason{StateReasonReady})
	if err != nil {
		t.Fatal(err)
	}
	inspector := &doctorTestInspector{inspection: ready}
	var stdout, stderr bytes.Buffer
	if code := Run([]string{"doctor"}, &stdout, &stderr, inspector); code != 0 {
		t.Fatalf("human exit = %d", code)
	}
	if inspector.calls != 1 || stderr.Len() != 0 || !strings.Contains(stdout.String(), "Local state is ready.") {
		t.Fatalf("human output/calls invalid: calls=%d stdout=%q stderr=%q", inspector.calls, stdout.String(), stderr.String())
	}

	stdout.Reset()
	if code := Run([]string{"doctor", "--json"}, &stdout, &stderr, inspector); code != 0 {
		t.Fatalf("JSON exit = %d", code)
	}
	if inspector.calls != 2 || stderr.Len() != 0 || !strings.Contains(stdout.String(), `"schema_version": 1`) || strings.Contains(stdout.String(), "[OK]") {
		t.Fatalf("JSON output/calls invalid")
	}

	for _, args := range [][]string{{"doctor", "extra"}, {"doctor", "--json", "extra"}, {"doctor", "--JSON"}} {
		stdout.Reset()
		stderr.Reset()
		before := inspector.calls
		if code := Run(args, &stdout, &stderr, inspector); code != 2 || stdout.Len() != 0 || stderr.String() != "w8ro: invalid_arguments\nRun 'w8ro doctor --help' for usage.\n" {
			t.Fatalf("Run(%q) = %d/%q/%q", args, code, stdout.String(), stderr.String())
		}
		if inspector.calls != before {
			t.Fatalf("Run(%q) inspected invalid arguments", args)
		}
	}

	stdout.Reset()
	stderr.Reset()
	invalidInspector := &doctorTestInspector{}
	if code := Run([]string{"doctor"}, &stdout, &stderr, invalidInspector); code != 1 || stdout.Len() != 0 || stderr.String() != doctorOutputFailedText {
		t.Fatalf("construction failure = %d/%q/%q", code, stdout.String(), stderr.String())
	}

	stderr.Reset()
	if code := Run([]string{"doctor"}, shortWriter{}, &stderr, inspector); code != 1 || stderr.Len() != 0 {
		t.Fatalf("short writer exit/stderr = %d/%q", code, stderr.String())
	}
	stderr.Reset()
	if code := Run([]string{"doctor", "--json"}, failingWriter{}, &stderr, inspector); code != 1 || stderr.Len() != 0 {
		t.Fatalf("failing JSON writer exit/stderr = %d/%q", code, stderr.String())
	}
}

func TestDoctorErrorsAndSecretsAreNotRendered(t *testing.T) {
	const sentinel = "SENTINEL_DOCTOR_CREDENTIAL_PATH_CAUSE_DO_NOT_ECHO"
	inspector := &doctorTestInspector{err: errors.New(sentinel + " /private/secret/state.json")}
	var stdout, stderr bytes.Buffer
	if code := Run([]string{"doctor", "--json"}, &stdout, &stderr, inspector); code != 2 {
		t.Fatalf("exit = %d, want 2", code)
	}
	combined := stdout.String() + stderr.String()
	if strings.Contains(combined, sentinel) || strings.Contains(combined, "/private/secret") {
		t.Fatalf("secret/cause leaked: %q", combined)
	}
	if !strings.Contains(stdout.String(), string(StateReasonIOUnavailable)) || stderr.Len() != 0 {
		t.Fatalf("safe fallback missing: stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
}

func TestDoctorUpdateStatusGroup(t *testing.T) {
	tests := []struct {
		name     string
		status   UpdateStatus
		want     string
		wantJSON string
	}{
		{
			name: "available", status: UpdateStatusAvailable,
			want:     "[INFO] A newer w8ro version is available. Run 'w8ro update' to upgrade.",
			wantJSON: "\"status\": \"info\",\n          \"code\": \"update_available\"",
		},
		{
			name: "up to date", status: UpdateStatusUpToDate,
			want:     "[OK] w8ro is up to date.",
			wantJSON: "\"status\": \"ok\",\n          \"code\": \"update_up_to_date\"",
		},
		{
			name: "unknown", status: UpdateStatusUnknown,
			want:     "[INFO] Update status is unknown. Run 'w8ro update --check' to check.",
			wantJSON: "\"status\": \"info\",\n          \"code\": \"update_unknown\"",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			inspector := &doctorUpdateInspectorStub{status: test.status}
			doctor, err := NewDoctor(inspector)
			if err != nil {
				t.Fatal(err)
			}
			report, err := doctor.Report(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if report.Status() != "ok" || report.ExitCode() != 0 {
				t.Fatalf("report = %q/%d, want ok/0", report.Status(), report.ExitCode())
			}
			groups := report.Groups()
			if len(groups) != 3 || groups[2].ID() != "updates" || groups[2].Label() != "Updates" {
				t.Fatalf("groups = %#v", groups)
			}
			human, err := renderDoctorHuman(report)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(human), test.want) || strings.Index(string(human), "Local state") > strings.Index(string(human), "Updates") {
				t.Fatalf("human = %q", human)
			}
			encoded, err := renderDoctorJSON(report)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(encoded), test.wantJSON) || strings.Contains(string(encoded), `"action"`) {
				t.Fatalf("JSON = %s", encoded)
			}
		})
	}
}

type doctorUpdateInspectorStub struct {
	status UpdateStatus
	err    error
	calls  int
}

func (inspector *doctorUpdateInspectorStub) Inspect(context.Context) (StateInspection, error) {
	return NewStateInspection([]StateReason{StateReasonReady})
}

func (inspector *doctorUpdateInspectorStub) InspectUpdate(context.Context) (UpdateInspection, error) {
	inspector.calls++
	if inspector.err != nil {
		return UpdateInspection{}, inspector.err
	}
	return NewUpdateInspection(inspector.status, BackgroundUpdateChecksEnabled)
}

func TestDoctorUpdateFailureFallsBackToUnknown(t *testing.T) {
	inspector := &doctorUpdateInspectorStub{err: errors.New("SENTINEL_UPDATE_FAILURE")}
	doctor, err := NewDoctor(inspector)
	if err != nil {
		t.Fatal(err)
	}
	report, err := doctor.Report(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	groups := report.Groups()
	checks := groups[2].Checks()
	if len(checks) != 2 || checks[0].Code() != "update_unknown" || checks[1].Code() != "background_update_checks_unavailable" || inspector.calls != 1 {
		t.Fatalf("checks = %#v calls = %d", checks, inspector.calls)
	}
	human, err := renderDoctorHuman(report)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(human), "SENTINEL_UPDATE_FAILURE") {
		t.Fatalf("human leaked failure detail: %q", human)
	}
}

const doctorUpdateUnknownHuman = "\nUpdates\n[INFO] Update status is unknown. Run 'w8ro update --check' to check.\n[INFO] Background update checks are enabled.\n"

func doctorReportForReasons(t *testing.T, reasons []StateReason) DoctorReport {
	t.Helper()
	inspection, err := NewStateInspection(reasons)
	if err != nil {
		t.Fatal(err)
	}
	background, _ := doctorBackgroundUpdateCheck(BackgroundUpdateChecksEnabled)
	report, err := newDoctorReportWithUpdate(inspection, doctorUpdateChecks[UpdateStatusUnknown], background)
	if err != nil {
		t.Fatal(err)
	}
	return report
}

type doctorBootInspectorStub struct {
	doctorTestInspector
	disabled bool
}

func (inspector *doctorBootInspectorStub) ServiceLingerDisabled(context.Context) bool {
	return inspector.disabled
}

func TestDoctorServiceLingerWarningUsesExistingExitPrecedence(t *testing.T) {
	for _, unsafe := range []bool{false, true} {
		for _, disabled := range []bool{false, true} {
			reason := StateReasonReady
			if unsafe {
				reason = StateReasonRootPermissions
			}
			inspection, err := NewStateInspection([]StateReason{reason})
			if err != nil {
				t.Fatal(err)
			}
			doctor, err := NewDoctor(&doctorBootInspectorStub{doctorTestInspector: doctorTestInspector{inspection: inspection}, disabled: disabled})
			if err != nil {
				t.Fatal(err)
			}
			report, err := doctor.Report(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			human, err := renderDoctorHuman(report)
			if err != nil {
				t.Fatal(err)
			}
			warning := []byte("[WARN] The background service stops when you log out. Run 'loginctl enable-linger \"$USER\"'.\n")
			if bytes.Contains(human, warning) != disabled {
				t.Fatal(string(human))
			}
			want := 0
			if disabled {
				want = 1
			}
			if unsafe {
				want = 2
			}
			if report.ExitCode() != want {
				t.Fatal(report.ExitCode(), want)
			}
			encoded, err := renderDoctorJSON(report)
			if err != nil {
				t.Fatal(err)
			}
			if bytes.Contains(encoded, []byte(`"code": "service_linger_disabled"`)) != disabled {
				t.Fatal(string(encoded))
			}
		}
	}
}

func TestDoctorSystemPlatformCheckSupportedAndUnsupported(t *testing.T) {
	ready, err := NewStateInspection([]StateReason{StateReasonReady})
	if err != nil {
		t.Fatal(err)
	}
	unsafeState, err := NewStateInspection([]StateReason{StateReasonRootPermissions})
	if err != nil {
		t.Fatal(err)
	}
	background, _ := doctorBackgroundUpdateCheck(BackgroundUpdateChecksEnabled)
	updateUnknown := doctorUpdateChecks[UpdateStatusUnknown]

	for _, platform := range []struct {
		goos      string
		goarch    string
		supported bool
	}{
		{goos: "darwin", goarch: "arm64", supported: true},
		{goos: "linux", goarch: "amd64", supported: true},
		{goos: "darwin", goarch: "amd64", supported: false},
		{goos: "linux", goarch: "arm64", supported: false},
		{goos: "windows", goarch: "amd64", supported: false},
		{goos: "freebsd", goarch: "amd64", supported: false},
	} {
		t.Run(platform.goos+"/"+platform.goarch, func(t *testing.T) {
			report, err := newDoctorReportForPlatform(platform.goos, platform.goarch, ready, updateUnknown, background)
			if err != nil {
				t.Fatalf("newDoctorReportForPlatform() error = %v", err)
			}
			check := report.Groups()[0].Checks()[0]
			human, err := renderDoctorHuman(report)
			if err != nil {
				t.Fatalf("renderDoctorHuman() error = %v", err)
			}
			encoded, err := renderDoctorJSON(report)
			if err != nil {
				t.Fatalf("renderDoctorJSON() error = %v", err)
			}
			if platform.supported {
				if check.Status() != "ok" || check.Code() != "system_supported" || check.Action() != "" ||
					check.Message() != "Supported operating system and architecture." {
					t.Fatalf("supported system check = %+v", check)
				}
				if report.Status() != "ok" || report.ExitCode() != 0 {
					t.Fatalf("supported report status/exit = %q/%d, want ok/0", report.Status(), report.ExitCode())
				}
				wantHuman := "System\n[OK] Supported operating system and architecture.\n\nLocal state\n[OK] Local state is ready.\n" + doctorUpdateUnknownHuman
				if string(human) != wantHuman {
					t.Fatalf("supported human = %q, want %q", human, wantHuman)
				}
				if !strings.Contains(string(encoded), "\"status\": \"ok\",\n          \"code\": \"system_supported\"") {
					t.Fatalf("supported JSON = %s", encoded)
				}
			} else {
				const wantMessage = "Unsupported operating system or architecture. w8ro supports macOS on Apple silicon and Linux on x86_64."
				if check.Status() != "warning" || check.Code() != "system_unsupported" || check.Action() != "" ||
					check.Message() != wantMessage {
					t.Fatalf("unsupported system check = %+v", check)
				}
				if report.Status() != "warning" || report.ExitCode() != 1 {
					t.Fatalf("unsupported report status/exit = %q/%d, want warning/1", report.Status(), report.ExitCode())
				}
				wantHuman := "System\n[WARN] " + wantMessage + "\n\nLocal state\n[OK] Local state is ready.\n" + doctorUpdateUnknownHuman
				if string(human) != wantHuman {
					t.Fatalf("unsupported human = %q, want %q", human, wantHuman)
				}
				wantJSON := "{\n  \"schema_version\": 1,\n  \"status\": \"warning\",\n  \"groups\": [\n    {\n      \"id\": \"system\",\n      \"label\": \"System\",\n      \"checks\": [\n        {\n          \"status\": \"warning\",\n          \"code\": \"system_unsupported\"\n        }\n      ]\n    },"
				if !strings.HasPrefix(string(encoded), wantJSON) {
					t.Fatalf("unsupported JSON = %s", encoded)
				}

				unsafeReport, err := newDoctorReportForPlatform(platform.goos, platform.goarch, unsafeState, updateUnknown, background)
				if err != nil {
					t.Fatalf("unsafe newDoctorReportForPlatform() error = %v", err)
				}
				if unsafeReport.Status() != "unsafe" || unsafeReport.ExitCode() != 2 {
					t.Fatalf("unsafe precedence status/exit = %q/%d, want unsafe/2", unsafeReport.Status(), unsafeReport.ExitCode())
				}
			}
		})
	}
}

func TestDoctorValidateAcceptsCanonicalSystemChecksAndRejectsOthers(t *testing.T) {
	readyCheck, _, _, _ := stateCheck(StateReasonReady)
	updateCheck := doctorUpdateChecks[UpdateStatusUnknown]
	backgroundCheck, _ := doctorBackgroundUpdateCheck(BackgroundUpdateChecksEnabled)
	makeReport := func(systemCheck DoctorCheck) DoctorReport {
		groups := []DoctorGroup{
			{id: "system", label: "System", checks: []DoctorCheck{systemCheck}},
			{id: "local_state", label: "Local state", checks: []DoctorCheck{readyCheck}},
			{id: "updates", label: "Updates", checks: []DoctorCheck{updateCheck, backgroundCheck}},
		}
		return DoctorReport{status: overallStatus(groups), groups: groups}
	}

	for _, canonical := range []DoctorCheck{doctorSystemSupportedCheck(), doctorSystemUnsupportedCheck()} {
		if err := makeReport(canonical).validate(); err != nil {
			t.Fatalf("canonical system check %+v rejected: %v", canonical, err)
		}
	}
	for _, invalid := range []DoctorCheck{
		{status: "ok", code: "system_unsupported", message: doctorSystemUnsupportedCheck().message},
		{status: "warning", code: "system_supported", message: doctorSystemSupportedCheck().message},
		{status: "warning", code: "system_unsupported", action: "retry", message: doctorSystemUnsupportedCheck().message},
		{status: "warning", code: "system_unsupported", message: "Wrong message."},
		{status: "ok", code: "system_unknown", message: "Other."},
	} {
		if err := makeReport(invalid).validate(); err == nil {
			t.Fatalf("invalid system check %+v was accepted", invalid)
		}
	}
}
