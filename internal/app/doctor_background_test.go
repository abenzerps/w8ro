package app

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

type doctorBackgroundInspector struct {
	doctorTestInspector
	background BackgroundUpdateCheckStatus
}

func (inspector doctorBackgroundInspector) InspectUpdate(context.Context) (UpdateInspection, error) {
	return NewUpdateInspection(UpdateStatusUnknown, inspector.background)
}

func TestDoctorBackgroundUpdateChecksGoldenMessagesAndActions(t *testing.T) {
	for _, test := range []struct {
		background             BackgroundUpdateCheckStatus
		label, message, action string
		exit                   int
	}{
		{BackgroundUpdateChecksEnabled, "INFO", "Background update checks are enabled.", "", 0},
		{BackgroundUpdateChecksDisabled, "INFO", "Background update checks are disabled. Run 'w8ro update --check' to check manually.", "", 0},
		{BackgroundUpdateChecksInvalid, "WARN", "Background update check setting is invalid; background checks are disabled. Run 'w8ro update --background-check=on' to reset it.", "reset_setting", 1},
		{BackgroundUpdateChecksUnsafe, "UNSAFE", "Background update check setting is unsafe; background checks are disabled. Review local state ownership and permissions.", "review_local_permissions", 2},
		{BackgroundUpdateChecksUnavailable, "WARN", "Background update check setting could not be read; background checks are disabled. Retry the command.", "retry", 1},
	} {
		t.Run(string(test.background), func(t *testing.T) {
			inspection, err := NewStateInspection([]StateReason{StateReasonReady})
			if err != nil {
				t.Fatal(err)
			}
			doctor, err := NewDoctor(&doctorBackgroundInspector{doctorTestInspector: doctorTestInspector{inspection: inspection}, background: test.background})
			if err != nil {
				t.Fatal(err)
			}
			report, err := doctor.Report(context.Background())
			if err != nil || report.ExitCode() != test.exit {
				t.Fatalf("report = %d/%v", report.ExitCode(), err)
			}
			checks := report.Groups()[2].Checks()
			if len(checks) != 2 || checks[0].Code() != "update_unknown" || checks[1].Code() != "background_update_checks_"+string(test.background) || checks[1].Action() != test.action {
				t.Fatalf("checks = %#v", checks)
			}
			human, err := renderDoctorHuman(report)
			want := "System\n[OK] Supported operating system and architecture.\n\nLocal state\n[OK] Local state is ready.\n\nUpdates\n[INFO] Update status is unknown. Run 'w8ro update --check' to check.\n[" + test.label + "] " + test.message + "\n"
			if err != nil || string(human) != want {
				t.Fatalf("human = %q/%v, want %q", human, err, want)
			}
			encoded, err := renderDoctorJSON(report)
			if err != nil || !bytes.Contains(encoded, []byte(`"code": "background_update_checks_`+string(test.background)+`"`)) || (test.action != "" && !bytes.Contains(encoded, []byte(`"action": "`+test.action+`"`))) || strings.Contains(string(encoded), test.message) {
				t.Fatalf("JSON = %s/%v", encoded, err)
			}
			// A bad preference never hides a more severe state result.
			doctor.inspector = &doctorTestInspector{inspection: mustUnsafeBackgroundState(t)}
			report, err = doctor.Report(context.Background())
			if err != nil || report.ExitCode() != 2 {
				t.Fatal(report, err)
			}
		})
	}
	if _, err := NewUpdateInspection(UpdateStatusUnknown, "SENTINEL_UNKNOWN"); err == nil {
		t.Fatal("unknown preference classification accepted")
	}
}

func mustUnsafeBackgroundState(t *testing.T) StateInspection {
	t.Helper()
	inspection, err := NewStateInspection([]StateReason{StateReasonRootPermissions})
	if err != nil {
		t.Fatal(err)
	}
	return inspection
}
