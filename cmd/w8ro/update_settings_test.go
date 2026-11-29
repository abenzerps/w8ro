package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/config"
	"github.com/abenzerps/w8ro/internal/update"
)

const backgroundUpdateHelp = `w8ro update

Usage:
  w8ro update [--check | --rollback | --background-check=<on|off>]

Flags:
      --check                      Check for updates without changing any files
      --rollback                   Restore the previous installed version
      --background-check=<on|off>  Enable or disable background update checks
  -h, --help                       Show help for update
`

func TestUpdateBackgroundCheckCommandAndHelp(t *testing.T) {
	composition := updateCommandFixture(t)
	composition.snapshot = nil // The preference command does not use lifecycle rendering.
	composition.updater.Admission = func(context.Context) error { t.Fatal("setting ran admission"); return nil }
	for _, value := range []string{"off", "off", "on", "on"} {
		var stdout, stderr bytes.Buffer
		if code := runUpdateCommand([]string{"--background-check=" + value}, &stdout, &stderr, composition); code != 0 || stderr.Len() != 0 {
			t.Fatalf("setting result = %d/%q/%q", code, stdout.String(), stderr.String())
		}
		want := "Background update checks disabled.\n"
		if value == "on" {
			want = "Background update checks enabled.\n"
		}
		if stdout.String() != want {
			t.Fatalf("stdout = %q, want %q", stdout.String(), want)
		}
		if enabled, err := update.ReadBackgroundChecks(context.Background(), composition.updater.Home); err != nil || enabled != (value == "on") {
			t.Fatal(enabled, err)
		}
	}
	for _, args := range [][]string{{"--help"}, {"-h"}} {
		var stdout, stderr bytes.Buffer
		if code := runUpdateCommand(args, &stdout, &stderr, updateComposition{}); code != 0 || stdout.String() != backgroundUpdateHelp || stderr.Len() != 0 {
			t.Fatalf("help = %d/%q/%q", code, stdout.String(), stderr.String())
		}
	}
}

func TestUpdateBackgroundCheckArgumentsBeforeComposition(t *testing.T) {
	for _, args := range [][]string{
		{"--background-check"}, {"--background-check", "off"}, {"--background-check="}, {"--background-check=OFF"},
		{"--background-check=unknown"}, {"--background-check=off", "--check"}, {"--rollback", "--background-check=on"},
		{"--background-check=on", "--background-check=on"}, {"--background-check=off", "--background-check=on"},
	} {
		var stdout, stderr bytes.Buffer
		if code := runUpdateCommand(args, &stdout, &stderr, updateComposition{}); code != 2 || stdout.Len() != 0 || stderr.String() != "w8ro: invalid_arguments\nRun 'w8ro update --help' for usage.\n" {
			t.Fatalf("%q result = %d/%q/%q", args, code, stdout.String(), stderr.String())
		}
	}
}

func TestUpdateBackgroundCheckCommandSafeResetAndFailures(t *testing.T) {
	for _, name := range []string{"reset on", "reset off", "reset oversize", "unsafe", "interrupted", "timeout"} {
		t.Run(name, func(t *testing.T) {
			composition := updateCommandFixture(t)
			root := filepath.Join(composition.updater.Home, config.StateDirName)
			if err := os.Mkdir(root, 0o700); err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(root, config.UpdateSettingsFileName)
			raw := []byte("SENTINEL_INVALID")
			if name == "reset oversize" {
				raw = bytes.Repeat([]byte("S"), 257)
			}
			if err := os.WriteFile(target, raw, 0o600); err != nil {
				t.Fatal(err)
			}
			if name == "unsafe" {
				if err := os.Chmod(target, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if name == "interrupted" || name == "timeout" {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				if name == "timeout" {
					ctx, cancel = context.WithDeadline(context.Background(), time.Unix(1, 0))
					defer cancel()
				}
				composition.context = func() (context.Context, func()) { return ctx, func() {} }
			}
			arg := "--background-check=on"
			if name == "reset off" {
				arg = "--background-check=off"
			}
			var stdout, stderr bytes.Buffer
			code := runUpdateCommand([]string{arg}, &stdout, &stderr, composition)
			wantError := map[string]string{"unsafe": "permission_denied", "interrupted": "interrupted", "timeout": "update_settings_write_failed"}[name]
			if wantError == "" {
				if code != 0 || stderr.Len() != 0 {
					t.Fatalf("reset = %d/%q/%q", code, stdout.String(), stderr.String())
				}
				if enabled, err := update.ReadBackgroundChecks(context.Background(), composition.updater.Home); err != nil || enabled != (name != "reset off") {
					t.Fatal(enabled, err)
				}
			} else {
				wantCode := 1
				if name == "interrupted" {
					wantCode = 130
				}
				if code != wantCode || stdout.Len() != 0 || stderr.String() != "w8ro: "+wantError+"\n" {
					t.Fatalf("failure = %d/%q/%q", code, stdout.String(), stderr.String())
				}
				after, err := os.ReadFile(target)
				if err != nil || !bytes.Equal(raw, after) {
					t.Fatal("failure changed target", err)
				}
			}
		})
	}
}

func TestUpdateBackgroundCheckOutputFailure(t *testing.T) {
	composition := updateCommandFixture(t)
	if code := runUpdateCommand([]string{"--background-check=off"}, &cliPartialWriter{limit: 1}, io.Discard, composition); code != 1 {
		t.Fatal(code)
	}
}

func TestDoctorAndTUIDiagnosticsBackgroundChecks(t *testing.T) {
	for _, name := range []string{"default", "off", "invalid", "unsafe"} {
		t.Run(name, func(t *testing.T) {
			home, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if name == "off" {
				if err := update.SetBackgroundChecks(context.Background(), home, false); err != nil {
					t.Fatal(err)
				}
			} else if name == "invalid" || name == "unsafe" {
				root := filepath.Join(home, config.StateDirName)
				if err := os.Mkdir(root, 0o700); err != nil {
					t.Fatal(err)
				}
				mode := os.FileMode(0o600)
				if name == "unsafe" {
					mode = 0o644
				}
				path := filepath.Join(root, config.UpdateSettingsFileName)
				if err := os.WriteFile(path, []byte("SENTINEL_INVALID"), mode); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(path, mode); err != nil {
					t.Fatal(err)
				}
			}
			inspector := unknownUpdateInspector(home)
			inspector.product = func() string { return "v0.0.0-dev" }
			state := doctorStateInspector{StateInspector: cliContractReadyInspector{}, update: inspector}
			doctor, err := app.NewDoctor(state)
			if err != nil {
				t.Fatal(err)
			}
			report, err := doctor.Report(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			checks := report.Groups()[2].Checks()
			want := map[string]string{"default": "enabled", "off": "disabled", "invalid": "invalid", "unsafe": "unsafe"}[name]
			if len(checks) != 2 || checks[1].Code() != "background_update_checks_"+want {
				t.Fatalf("checks = %#v", checks)
			}
			if name == "invalid" && (checks[1].Action() != "reset_setting" || !strings.Contains(checks[1].Message(), "Run 'w8ro update --background-check=on' to reset it.")) {
				t.Fatal(checks[1])
			}
			adapter := tuiDiagnosticsAdapter{source: doctor}
			diagnostics, err := adapter.ReadDiagnostics(context.Background())
			if err != nil || diagnostics.Groups[2].Checks[1].Message != checks[1].Message() || diagnostics.Groups[2].Checks[1].Code != checks[1].Code() {
				t.Fatal("TUI and doctor disagree", diagnostics, err)
			}
			if name == "off" {
				if err := update.SetBackgroundChecks(context.Background(), home, true); err != nil {
					t.Fatal(err)
				}
				diagnostics, err = adapter.ReadDiagnostics(context.Background())
				if err != nil || diagnostics.Groups[2].Checks[1].Code != "background_update_checks_enabled" {
					t.Fatal("TUI did not reread setting", diagnostics, err)
				}
			}
		})
	}
}

func TestUpdateSettingsErrorKeepsSafeCodeAndCause(t *testing.T) {
	err := &update.Error{Code: "update_settings_write_failed"}
	if update.ErrorCode(errors.Join(err, context.Canceled)) != "update_settings_write_failed" {
		t.Fatal("durability failure masked by cancellation")
	}
}

func TestDoctorBackgroundChecksNormalizeHome(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(home, config.StateDirName), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home+"/")
	var stdout, stderr bytes.Buffer
	code := app.Run([]string{"doctor"}, &stdout, &stderr, composeDoctorInspectorForHome(home+"/"))
	want := "System\n[OK] Supported operating system and architecture.\n\nLocal state\n[INFO] Local state has not been created yet.\n\nUpdates\n[INFO] Update status is unknown. Run 'w8ro update --check' to check.\n[INFO] Background update checks are enabled.\n"
	if code != 0 || stdout.String() != want || stderr.Len() != 0 {
		t.Fatalf("normalized doctor = %d/%q/%q", code, stdout.String(), stderr.String())
	}
	if _, err := os.Lstat(filepath.Join(home, config.StateDirName, config.UpdateSettingsFileName)); !os.IsNotExist(err) {
		t.Fatal("doctor created settings", err)
	}
}

func TestDoctorAndUpdateCommandClassifyInvalidHome(t *testing.T) {
	home := serviceLockTestHome(t)
	invalid := home + "\x00SENTINEL_INVALID"
	composition := updateCommandFixture(t)
	composition.updater.Home = invalid
	for _, setting := range []string{"on", "off"} {
		var stdout, stderr bytes.Buffer
		code := runUpdateCommand([]string{"--background-check=" + setting}, &stdout, &stderr, composition)
		if code != 1 || stdout.Len() != 0 || stderr.String() != "w8ro: permission_denied\n" {
			t.Fatalf("invalid home setting = %d/%q/%q", code, stdout.String(), stderr.String())
		}
	}
	inspector := unknownUpdateInspector(invalid)
	inspector.product = func() string { return "v0.0.0-dev" }
	inspection, err := inspector.InspectUpdate(context.Background())
	if err != nil || inspection.BackgroundChecks() != app.BackgroundUpdateChecksUnsafe {
		t.Fatalf("invalid home inspection = %q/%v", inspection.BackgroundChecks(), err)
	}
	if _, err := os.Lstat(filepath.Join(home, config.StateDirName)); !os.IsNotExist(err) {
		t.Fatal("invalid home created settings", err)
	}
}

func TestUpdateBackgroundSettingUninstallPreservesOrPurges(t *testing.T) {
	for _, purge := range []bool{false, true} {
		t.Run(map[bool]string{false: "keep", true: "purge"}[purge], func(t *testing.T) {
			composition := uninstallCommandFixture(t)
			if err := update.SetBackgroundChecks(context.Background(), composition.remover.Home, false); err != nil {
				t.Fatal(err)
			}
			root := filepath.Join(composition.remover.Home, config.StateDirName)
			target := filepath.Join(root, config.UpdateSettingsFileName)
			temporary := filepath.Join(root, "."+config.UpdateSettingsFileName+".tmp-"+strings.Repeat("a", 32))
			if err := os.WriteFile(temporary, []byte("SENTINEL_TEMP"), 0o600); err != nil {
				t.Fatal(err)
			}
			original, err := os.ReadFile(target)
			if err != nil {
				t.Fatal(err)
			}
			args := []string{"--yes", "--keep-connections"}
			if purge {
				args = append(args, "--purge")
			}
			var stdout, stderr bytes.Buffer
			if code := runUninstallCommand(args, strings.NewReader(""), &stdout, &stderr, composition); code != 0 || stderr.Len() != 0 {
				t.Fatalf("uninstall = %d/%q/%q", code, stdout.String(), stderr.String())
			}
			if purge {
				if _, err := os.Lstat(root); !os.IsNotExist(err) {
					t.Fatal("purge left setting or owned temporary", err)
				}
			} else {
				after, err := os.ReadFile(target)
				if err != nil || !bytes.Equal(original, after) {
					t.Fatal("nonpurge changed setting", err)
				}
				if _, err := os.Lstat(temporary); err != nil {
					t.Fatal("nonpurge removed temporary", err)
				}
			}
		})
	}
}
