package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/config"
	"github.com/abenzerps/w8ro/internal/fsperm"
	"github.com/abenzerps/w8ro/internal/gateway"
	"github.com/abenzerps/w8ro/internal/lifecycle"
	"github.com/abenzerps/w8ro/internal/providers"
)

// admissionBlockingCredentials preserves context classification when a
// validator collapses its error. It never performs network or service
// operations.
type admissionBlockingCredentials struct{}

func (admissionBlockingCredentials) GatewayKeySlots() int { return 1 }
func (admissionBlockingCredentials) CurrentGatewayCredentials(ctx context.Context) (gateway.GatewayCredentials, error) {
	<-ctx.Done()
	return gateway.GatewayCredentials{}, errors.New("SENTINEL_COLLAPSED_KEY_FAILURE")
}

func TestInstallAdmissionValidation(t *testing.T) {
	for _, kind := range []string{"unbound", "absent-profile", "invalid-profile", "invalid-state", "invalid-quota", "key-error", "key-slots", "canceled", "deadline"} {
		t.Run(kind, func(t *testing.T) {
			c := installCommandFixture(t)
			t.Setenv("HOME", c.installer.Home)
			prep := runtimePreparation{seams: runtimePreparationSeams{resolveProfiles: func() (*providers.BoundProfiles, bool) { return gatewayHarnessProfiles(t), true }}}
			want := codeRuntimeUnavailable
			var retainedPath, retained string
			switch kind {
			case "unbound":
				prep = productionRuntimePreparation()
				want = codeProfileUnavailable
			case "absent-profile":
				prep.seams.resolveProfiles = func() (*providers.BoundProfiles, bool) { return nil, false }
				want = codeProfileUnavailable
			case "invalid-profile":
				prep.seams.resolveProfiles = func() (*providers.BoundProfiles, bool) { return &providers.BoundProfiles{}, true }
				want = codeProfileUnavailable
			case "invalid-state":
				retainedPath = filepath.Join(c.installer.Home, config.StateDirName, config.StateFileName)
				retained = "SENTINEL_INVALID_STATE"
				want = codeUnsupportedState
			case "invalid-quota":
				seedPlatformHarnessState(t, c.installer.Home)
				retainedPath = filepath.Join(c.installer.Home, config.StateDirName, config.QuotaFileName)
				retained = "SENTINEL_INVALID_QUOTA"
			case "key-error":
				prep.seams.credentialProvider = &gatewayKeylessCredentialProvider{slots: 2, keys: make([][]byte, 2), err: errors.New("SENTINEL_KEY_FAILURE")}
			case "key-slots":
				prep.seams.credentialProvider = &gatewayKeylessCredentialProvider{slots: 2, keys: make([][]byte, 1)}
			case "canceled":
				prep.seams.credentialProvider = admissionBlockingCredentials{}
				want = codeInterrupted
			case "deadline":
				prep.seams.credentialProvider = admissionBlockingCredentials{}
				want = codeRuntimeUncertain
			}
			if retainedPath != "" {
				if err := os.MkdirAll(filepath.Dir(retainedPath), 0700); err != nil {
					t.Fatal(err)
				}
				mode := os.FileMode(0600)
				if kind == "invalid-quota" {
					mode = 0644
				}
				if err := os.WriteFile(retainedPath, []byte(retained), mode); err != nil {
					t.Fatal(err)
				}
				if kind == "invalid-quota" {
					if err := os.Chmod(retainedPath, 0644); err != nil {
						t.Fatal(err)
					}
				}
			}
			admitted := false
			c.installer.Admission = func(ctx context.Context) error {
				admitted = true
				if kind == "canceled" {
					child, cancel := context.WithCancel(ctx)
					cancel()
					ctx = child
				}
				if kind == "deadline" {
					child, cancel := context.WithDeadline(ctx, time.Unix(0, 0))
					defer cancel()
					ctx = child
				}
				code, ok := prep.admit(ctx)
				if ok || code != want {
					t.Fatalf("admission = %q/%v, want %q/false", code, ok, want)
				}
				return &lifecycle.Error{Code: code}
			}
			c.installer.Probe = func(context.Context) lifecycle.Health {
				t.Fatal("rejected admission reached health probe")
				return lifecycle.Health{}
			}
			var out, stderr bytes.Buffer
			code := runInstallCommand([]string{"--no-launch"}, strings.NewReader(""), &out, &stderr, c)
			if code != 1 || !admitted || c.installer.Service.(*installCommandFakeService).calls != 0 {
				t.Fatalf("admission boundary: exit=%d admitted=%v", code, admitted)
			}
			publicCode := want
			if publicCode == codeInterrupted {
				publicCode = "candidate_invalid"
			}
			if !strings.Contains(out.String()+stderr.String(), publicCode) || strings.Contains(out.String()+stderr.String(), "SENTINEL") {
				t.Fatal("admission error classification or redaction changed")
			}
			if _, err := os.Stat(filepath.Join(c.installer.Home, ".local", "bin", "w8ro")); !os.IsNotExist(err) {
				t.Fatal("rejected admission published binary")
			}
			if retainedPath != "" {
				raw, err := os.ReadFile(retainedPath)
				if err != nil || string(raw) != retained {
					t.Fatal("validation changed rejected input")
				}
			}
		})
	}
}

func TestInstallAdmissionPreservesUserData(t *testing.T) {
	for _, stateKind := range []string{"fresh", "existing", "valid-v1"} {
		t.Run(stateKind, func(t *testing.T) {
			c := installCommandFixture(t)
			t.Setenv("HOME", c.installer.Home)
			switch stateKind {
			case "existing":
				seedPlatformHarnessState(t, c.installer.Home)
			case "valid-v1":
				stateDir := filepath.Join(c.installer.Home, config.StateDirName)
				if err := os.MkdirAll(stateDir, 0o700); err != nil {
					t.Fatal(err)
				}
				v1Key := base64.RawStdEncoding.EncodeToString([]byte("SENTINEL_ADMISSION_V1_KEY"))
				v1State := []byte(fmt.Sprintf(`{"schema_version":1,"revision":1,"accounts":[],"platform_credentials":[{"platform_id":"opencode","generation":1,"gateway_key":%q}]}`, v1Key))
				if err := os.WriteFile(filepath.Join(stateDir, config.StateFileName), v1State, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			retained := map[string][]byte{}
			for _, name := range []string{".zshrc", "platform/config.json", "provider-profile.json"} {
				path := filepath.Join(c.installer.Home, name)
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				raw := []byte("SENTINEL_USER_DATA_" + name)
				if err := os.WriteFile(path, raw, 0600); err != nil {
					t.Fatal(err)
				}
				retained[path] = raw
			}
			if stateKind != "fresh" {
				path := filepath.Join(c.installer.Home, config.StateDirName, config.StateFileName)
				raw, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				defer clear(raw)
				retained[path] = raw
			}
			prep := runtimePreparation{seams: runtimePreparationSeams{resolveProfiles: func() (*providers.BoundProfiles, bool) { return gatewayHarnessProfiles(t), true }}}
			if code, ok := prep.admit(context.Background()); !ok {
				t.Fatalf("admission failed: %s", code)
			}
			if c.installer.Service.(*installCommandFakeService).calls != 0 {
				t.Fatal("read-only admission used service")
			}
			if stateKind == "fresh" {
				if _, err := os.Lstat(filepath.Join(c.installer.Home, config.StateDirName)); !os.IsNotExist(err) {
					t.Fatal("fresh admission created durable state")
				}
			}
			for path, before := range retained {
				after, err := os.ReadFile(path)
				if err != nil || !bytes.Equal(before, after) {
					t.Fatal("admission changed user data")
				}
				clear(after)
			}
		})
	}
}

func TestRemovedInstallerEntryUsesUnknownCommand(t *testing.T) {
	binary := buildBinary(t, "")
	home := t.TempDir()
	environment := []string{"HOME=" + home, "PATH=/nonexistent"}
	wantCode, wantOut, wantErr := runBinary(t, binary, []string{"unknown-command"}, home, environment)
	for _, args := range [][]string{{"__w8_internal_prepare_managed_runtime__"}, {"__w8_internal_prepare_managed_runtime__", "extra"}} {
		code, out, stderr := runBinary(t, binary, args, home, environment)
		if code != wantCode || out != wantOut || stderr != wantErr {
			t.Fatalf("removed entry differs from unknown command: %d/%q/%q", code, out, stderr)
		}
	}
	entries, err := os.ReadDir(home)
	if err != nil || len(entries) != 0 {
		t.Fatal("unknown command touched HOME")
	}
}

func TestInstallAdmissionCLIClosedCodesAndCauses(t *testing.T) {
	messages := map[string]string{
		"profile_unavailable": "This build does not include provider profiles. Install an official release from https://w8ro.com/install.sh. (profile_unavailable)",
		"unsupported_state":   "The saved w8ro data could not be validated. Installation stopped. (unsupported_state)",
		"runtime_unavailable": "The local w8ro environment could not be validated. Installation stopped. (runtime_unavailable)",
		"runtime_uncertain":   "The result of the installation checks could not be confirmed. Retry the installation. (runtime_uncertain)",
		"candidate_invalid":   "Installation could not be completed. Download w8ro again, then retry. (candidate_invalid)",
	}
	for _, code := range []string{"profile_unavailable", "unsupported_state", "runtime_unavailable", "runtime_uncertain", "SENTINEL_UNKNOWN", "rolled_back", "interrupted"} {
		for _, causeKind := range []string{"private", "mode", "named-acl", "canceled", "deadline", "untyped-collision"} {
			t.Run(code+"/"+causeKind, func(t *testing.T) {
				c := installCommandFixture(t)
				cause := error(errors.New("SENTINEL_PRIVATE"))
				switch causeKind {
				case "mode":
					cause = &fsperm.Violation{Path: filepath.Join(c.installer.Home, ".config")}
				case "named-acl":
					cause = &fsperm.NamedACLViolation{Path: filepath.Join(c.installer.Home, ".config")}
				case "canceled":
					cause = context.Canceled
				case "deadline":
					cause = context.DeadlineExceeded
				}
				admission := error(fmt.Errorf("SENTINEL_WRAPPER: %w", &lifecycle.Error{Code: code, Cause: cause}))
				want, known := messages[code]
				if !known || causeKind == "untyped-collision" {
					want = messages["candidate_invalid"]
				}
				if causeKind == "untyped-collision" {
					admission = errors.New(code)
				}
				c.installer.Admission = func(context.Context) error { return admission }
				c.installer.Probe = func(context.Context) lifecycle.Health { t.Fatal("admission reached health"); return lifecycle.Health{} }
				var out, stderr bytes.Buffer
				if exit := runInstallCommand([]string{"--no-launch"}, strings.NewReader(""), &out, &stderr, c); exit != 1 {
					t.Fatalf("exit=%d output=%q", exit, out.String())
				}
				if !strings.Contains(out.String(), "w8ro install: error: "+want+"\n") || stderr.Len() != 0 || strings.Contains(out.String(), "SENTINEL") || strings.Contains(out.String(), "permission_denied") || strings.Contains(out.String(), "restored") {
					t.Fatalf("closed admission output=%q stderr=%q", out.String(), stderr.String())
				}
				if c.installer.Service.(*installCommandFakeService).calls != 0 {
					t.Fatal("admission called service")
				}
				if _, err := os.Lstat(filepath.Join(c.installer.Home, ".local/bin/w8ro")); !os.IsNotExist(err) {
					t.Fatal("admission published binary", err)
				}
			})
		}
	}
}

func TestInstallAdmissionCLIInternalTimeoutAndOperationCancel(t *testing.T) {
	for _, kind := range []string{"internal-deadline", "internal-cancel", "operation-cancel"} {
		t.Run(kind, func(t *testing.T) {
			c := installCommandFixture(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			c.context = func() (context.Context, func()) { return ctx, func() {} }
			c.installer.Admission = func(context.Context) error {
				switch kind {
				case "internal-deadline":
					return fmt.Errorf("SENTINEL_TIMEOUT: %w", context.DeadlineExceeded)
				case "operation-cancel":
					cancel()
				}
				return fmt.Errorf("SENTINEL_CANCEL: %w", context.Canceled)
			}
			var out, stderr bytes.Buffer
			exit := runInstallCommand([]string{"--no-launch"}, strings.NewReader(""), &out, &stderr, c)
			wantExit, want := 1, "(candidate_invalid)"
			if kind == "internal-deadline" {
				want = "(runtime_uncertain)"
			}
			if kind == "operation-cancel" {
				wantExit, want = 130, "Interrupted; run the installer again to finish."
			}
			if exit != wantExit || !strings.Contains(out.String(), want) || strings.Contains(out.String(), "SENTINEL") || c.installer.Service.(*installCommandFakeService).calls != 0 {
				t.Fatalf("exit=%d output=%q", exit, out.String())
			}
		})
	}
}
