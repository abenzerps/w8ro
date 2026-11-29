package main

import (
	"bytes"
	"context"
	"fmt"
	"github.com/abenzerps/w8ro/internal/fsperm"
	"github.com/abenzerps/w8ro/internal/lifecycle"
	"github.com/abenzerps/w8ro/internal/tui"
	"github.com/abenzerps/w8ro/internal/update"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func updateCommandFixture(t *testing.T) updateComposition {
	t.Helper()
	home := serviceLockTestHome(t)
	return updateComposition{updater: update.Updater{Home: home, Version: "v0.0.0-dev", UID: os.Geteuid(), PlatformAdmission: func(context.Context) error { return nil }}, snapshot: func(io.Writer) tui.OutputSnapshot { return tui.OutputSnapshot{} }, context: func() (context.Context, func()) { return context.Background(), func() {} }}
}
func TestUpdateUsageAndHelp(t *testing.T) {
	for _, args := range [][]string{{"--rollback", "--rollback"}, {"--rollback", "--check"}, {"--check", "--check"}, {"SENTINEL_UNKNOWN"}, {"--check", "--rollback"}} {
		var out, errout bytes.Buffer
		if code := runUpdateCommand(args, &out, &errout, updateComposition{}); code != 2 || out.Len() != 0 || strings.Contains(errout.String(), "SENTINEL") {
			t.Fatal(code, out.String(), errout.String())
		}
	}
	for _, args := range [][]string{{"--help"}, {"-h"}} {
		var out, errout bytes.Buffer
		if code := runUpdateCommand(args, &out, &errout, updateComposition{}); code != 0 || !strings.Contains(out.String(), "w8ro update [--check | --rollback | --background-check=<on|off>]") {
			t.Fatal(code, out.String())
		}
	}
}
func TestUpdateDevelopmentBuild(t *testing.T) {
	c := updateCommandFixture(t)
	c.updater.Home = "invalid-relative"
	c.updater.UID = 0
	c.updater.PlatformAdmission = func(context.Context) error { t.Fatal("development touched platform"); return nil }
	var out, errout bytes.Buffer
	if code := runUpdateCommand(nil, &out, &errout, c); code != 0 || out.String() != "w8ro update: This is a development build; updates are disabled.\n" {
		t.Fatal(code, out.String())
	}
}
func TestUpdateNotInstalled(t *testing.T) {
	c := updateCommandFixture(t)
	c.updater.Version = "v1.4.2"
	var out, errout bytes.Buffer
	if code := runUpdateCommand(nil, &out, &errout, c); code != 1 || !strings.Contains(out.String(), "(not_installed)") {
		t.Fatal(code, out.String())
	}
	entries, err := os.ReadDir(c.updater.Home)
	if err != nil || len(entries) != 0 {
		t.Fatal("missing install created files", err)
	}
	if _, err := os.Lstat(filepath.Join(c.updater.Home, ".local")); !os.IsNotExist(err) {
		t.Fatal("created parent")
	}
}
func TestUpdateErrorMessages(t *testing.T) {
	for _, code := range []string{"channel_unavailable", "channel_invalid", "channel_expired", "clock_skew", "download_failed", "checksum_mismatch", "not_installed", "update_pending", "recovery_required", "rollback_failed", "busy", "nothing_to_rollback", "rollback_legacy", "profile_unavailable", "unsupported_state", "runtime_unavailable", "runtime_uncertain"} {
		text := updateErrorText(code)
		if !strings.HasSuffix(text, "("+code+")") {
			t.Fatal(text)
		}
		if strings.Contains(text, "Installation stopped.") || strings.Contains(text, "Retry the installation.") {
			t.Fatalf("updateErrorText(%q) leaked install wording: %q", code, text)
		}
	}
	wantProfileUnavailable := "This build does not include provider profiles. Install an official release from https://w8ro.com/install.sh. (profile_unavailable)"
	if got := updateErrorText("profile_unavailable"); got != wantProfileUnavailable {
		t.Fatalf("updateErrorText(profile_unavailable) = %q, want %q", got, wantProfileUnavailable)
	}
	if got := installErrorText("profile_unavailable"); got != wantProfileUnavailable {
		t.Fatalf("installErrorText(profile_unavailable) = %q, want %q", got, wantProfileUnavailable)
	}
}

func TestUpdateCheckPendingGuidance(t *testing.T) {
	for _, valid := range []bool{false, true} {
		t.Run(fmt.Sprint(valid), func(t *testing.T) {
			composition := updateCommandFixture(t)
			home, err := filepath.EvalSymlinks(composition.updater.Home)
			if err != nil {
				t.Fatal(err)
			}
			composition.updater.Home = home
			composition.updater.Version = "v1.0.0"
			composition.updater.Platform = runtime.GOOS + "/" + runtime.GOARCH
			bin := filepath.Join(home, ".local/bin")
			if err := os.MkdirAll(bin, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(bin, "w8ro"), []byte("SENTINEL INSTALLED"), 0700); err != nil {
				t.Fatal(err)
			}
			enablement := ""
			if runtime.GOOS == "linux" {
				enablement = "disabled"
			}
			raw := fmt.Sprintf("{\"schema\":1,\"prior\":{\"lifecycle\":\"not_installed\",\"enablement\":%q},\"from\":{\"sha256\":%q,\"version\":\"v1.0.0\",\"revision\":\"SENTINEL_FROM\",\"legacy\":false},\"to\":{\"sha256\":%q,\"version\":\"v1.1.0\",\"revision\":\"SENTINEL_TO\"},\"stage\":\".w8ro.stage.0123456789abcdef0123456789abcdef\",\"started_at\":\"2026-01-01T00:00:00Z\"}\n", enablement, strings.Repeat("a", 64), strings.Repeat("b", 64))
			if !valid {
				raw = "CORRUPT SENTINEL"
			}
			if err := os.WriteFile(filepath.Join(bin, ".w8ro.txn"), []byte(raw), 0600); err != nil {
				t.Fatal(err)
			}
			var output, stderr bytes.Buffer
			if code := runUpdateCommand([]string{"--check"}, &output, &stderr, composition); code != 1 || stderr.Len() != 0 {
				t.Fatalf("code=%d stderr=%q", code, stderr.String())
			}
			want := "w8ro update check: error: An interrupted update is pending; run 'w8ro update' to finish it. (update_pending)\n"
			if !valid {
				want = "w8ro update check: error: Interrupted update needs a reinstall. (recovery_required)\nw8ro update check: Run: rm ~/.local/bin/.w8ro.txn ~/.local/bin/w8ro\nw8ro update check: Then: curl -fsSL https://w8ro.com/install.sh | sh\n"
			}
			if output.String() != want {
				t.Fatalf("guidance=%q, want %q", output.String(), want)
			}
		})
	}
}

func TestUpdateFailureTextPriority(t *testing.T) {
	home := t.TempDir()
	wrappedPerm := fmt.Errorf("wrap: %w", &lifecycle.Error{Code: "unsupported_state", Cause: &fsperm.Violation{Path: filepath.Join(home, ".local")}})
	admissionErr := lifecycle.AdmissionFailure(context.Background(), wrappedPerm)
	if got := updateFailureText(home, update.ErrorCode(admissionErr), admissionErr); got != updateErrorText("unsupported_state") {
		t.Fatalf("admission with wrapped violation = %q; want %q", got, updateErrorText("unsupported_state"))
	}
	aclErr := fmt.Errorf("fs: %w", &fsperm.NamedACLViolation{Path: filepath.Join(home, ".local")})
	wantACL, ok := namedACLPermissionText(home, aclErr)
	if !ok {
		t.Fatal("expected named ACL text")
	}
	if got := updateFailureText(home, "permission_denied", aclErr); got != wantACL {
		t.Fatalf("named ACL text = %q; want %q", got, wantACL)
	}
	permErr := fmt.Errorf("fs: %w", &fsperm.Violation{Path: filepath.Join(home, ".local")})
	wantPerm, ok := unsafePermissionText(home, permErr)
	if !ok {
		t.Fatal("expected unsafe permission text")
	}
	if got := updateFailureText(home, "permission_denied", permErr); got != wantPerm {
		t.Fatalf("unsafe permission text = %q; want %q", got, wantPerm)
	}
}

func TestPresentUpdateResultAdmissionNotOverriddenByWrappedRolledBack(t *testing.T) {
	home := t.TempDir()
	var out bytes.Buffer
	view := tui.NewInlineView(&out, tui.DetectOutputMode(tui.OutputSnapshot{}), tui.InlineHeader{Action: "update", From: "v1.4.2"}, tui.InlineOptions{})
	view.Begin()
	err := lifecycle.AdmissionFailure(context.Background(), &lifecycle.Error{Code: "rolled_back", Version: "v9.9.9"})
	exit := presentUpdateResult(context.Background(), home, view, err, false)
	if closeErr := view.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if exit != 1 {
		t.Fatalf("exit = %d; want 1", exit)
	}
	got := out.String()
	if !strings.Contains(got, updateErrorText("candidate_invalid")) {
		t.Fatalf("output = %q; want candidate_invalid text", got)
	}
	if strings.Contains(got, "v9.9.9") || strings.Contains(got, "rolled_back") {
		t.Fatalf("wrapped rolled_back cause leaked into admission output: %q", got)
	}
}
