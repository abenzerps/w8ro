package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/config"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"golang.org/x/sys/unix"
)

const processHelp = `w8ro

Usage:
  w8ro <command> [arguments]

Commands:
  install   Install or repair the current binary and background service
  update    Check for or install a verified product update
  uninstall Remove w8ro and optionally delete accounts and settings
  setup     Set up accounts, platforms, and the service
  account   Manage accounts
  api-key   Manage API keys
  models    Manage the model catalog
  quota     Inspect and refresh quota
  gateway   Run and inspect the gateway
  platform  Manage platform connections
  service   Manage the service
  doctor    Check the system, local state and updates
  version   Show version
  help      Show help

Flags:
  -h, --help     Show help
      --version  Show version

Run 'w8ro <command> --help' for details.
`

const processUnknownCommand = `w8ro: unknown_command
Run 'w8ro help' for usage.
`

const processInvalidDoctorArguments = `w8ro: invalid_arguments
Run 'w8ro doctor --help' for usage.
`

func TestRunTUISafeFailureAndSuccess(t *testing.T) {
	t.Run("failure", func(t *testing.T) {
		sentinel := errors.New("RAW_TUI_ERROR_SENTINEL")
		var stdout, stderr bytes.Buffer
		code := runTUI(
			strings.NewReader(""),
			&stdout,
			&stderr,
			func(io.Reader, io.Writer) error { return sentinel },
		)
		if code != 1 || stdout.Len() != 0 || stderr.String() != tuiUnavailableText {
			t.Fatalf("failure result = %d/%q/%q", code, stdout.String(), stderr.String())
		}
		if strings.Contains(stderr.String(), sentinel.Error()) {
			t.Fatal("raw TUI error leaked")
		}
	})

	t.Run("success", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := runTUI(
			strings.NewReader(""),
			&stdout,
			&stderr,
			func(io.Reader, io.Writer) error { return nil },
		)
		if code != 0 || stdout.Len() != 0 || stderr.Len() != 0 {
			t.Fatalf("success result = %d/%q/%q", code, stdout.String(), stderr.String())
		}
	})

	t.Run("invalid composition", func(t *testing.T) {
		var stderr bytes.Buffer
		if code := runTUI(nil, io.Discard, &stderr, runTestTUI); code != 1 ||
			stderr.String() != tuiUnavailableText {
			t.Fatalf("invalid composition = %d/%q", code, stderr.String())
		}
	})
}

func TestRunTUIProgramErrorRestoresBeforeSafeFailure(t *testing.T) {
	sentinel := errors.New("RAW_PROGRAM_ERROR_SENTINEL")
	started := make(chan struct{})
	release := make(chan struct{})
	recorder := &orderedTUIOutput{}
	result := make(chan int, 1)
	go func() {
		result <- runTUI(
			gatedFailingTUIReader{err: sentinel, started: started, release: release},
			recorder.writer("terminal"),
			recorder.writer("stderr"),
			runTestTUI,
		)
	}()
	<-started
	waitForOrderedOutput(t, recorder, "\x1b[?1049h")
	close(release)
	code := <-result
	if code != 1 {
		t.Fatalf("exit = %d, want 1", code)
	}
	combined := recorder.String()
	exit := strings.LastIndex(combined, "\x1b[?1049l")
	safe := strings.LastIndex(combined, tuiUnavailableText)
	if exit < 0 || safe < 0 || safe <= exit {
		t.Fatalf("restore/safe-error order = %q", combined)
	}
	if strings.Contains(combined, sentinel.Error()) {
		t.Fatal("raw program error leaked")
	}
}

func TestTerminalPairFailsClosed(t *testing.T) {
	inputReader, inputWriter, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer inputReader.Close()
	defer inputWriter.Close()
	outputReader, outputWriter, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer outputReader.Close()
	defer outputWriter.Close()

	if isTerminalPair(nil, outputWriter) ||
		isTerminalPair(inputReader, nil) ||
		isTerminalPair(inputReader, outputWriter) {
		t.Fatal("non-TTY or partial terminal pair was accepted")
	}
}

func TestBuiltBinaryCLIMatrix(t *testing.T) {
	binary := buildBinary(t, "")
	tests := []struct {
		name       string
		args       []string
		wantCode   int
		wantStdout string
		wantStderr string
	}{
		{name: "no args", wantStdout: processHelp},
		{name: "help", args: []string{"help"}, wantStdout: processHelp},
		{name: "short help", args: []string{"-h"}, wantStdout: processHelp},
		{name: "long help", args: []string{"--help"}, wantStdout: processHelp},
		{name: "version", args: []string{"version"}, wantStdout: "w8ro v0.0.0-dev\nrevision dev\n"},
		{name: "long version", args: []string{"--version"}, wantStdout: "w8ro v0.0.0-dev\nrevision dev\n"},
		{name: "version json", args: []string{"version", "--json"}, wantStdout: versionJSONOutput("v0.0.0-dev", "dev")},
		{name: "version json extra", args: []string{"version", "--json", "extra"}, wantCode: 2, wantStderr: "w8ro: invalid_arguments\nRun 'w8ro version --help' for usage.\n"},
		{name: "long version json", args: []string{"--version", "--json"}, wantCode: 2, wantStderr: "w8ro: invalid_arguments\nRun 'w8ro version --help' for usage.\n"},
		{name: "unknown command", args: []string{"does-not-exist"}, wantCode: 2, wantStderr: processUnknownCommand},
		{name: "removed migrate check", args: []string{"migrate", "personal-only", "--check"}, wantCode: 2, wantStderr: processUnknownCommand},
		{name: "removed migrate apply", args: []string{"migrate", "personal-only", "--apply", "--confirm"}, wantCode: 2, wantStderr: processUnknownCommand},
		{name: "development updater", args: []string{"update"}, wantStdout: "w8ro update: This is a development build; updates are disabled.\n"},
		{name: "development update check", args: []string{"update", "--check"}, wantStdout: "w8ro update check: This is a development build; updates are disabled.\n"},
		{name: "update help", args: []string{"update", "--help"}, wantStdout: app.CommandHelp("update")},
		{name: "unknown flag", args: []string{"--unknown"}, wantCode: 2, wantStderr: processUnknownCommand},
		{name: "unsupported short version", args: []string{"-v"}, wantCode: 2, wantStderr: processUnknownCommand},
		{name: "help extra", args: []string{"help", "extra"}, wantCode: 2, wantStderr: processUnknownCommand},
		{name: "help short flag extra", args: []string{"help", "-h", "extra"}, wantCode: 2, wantStderr: "w8ro: invalid_arguments\nRun 'w8ro help --help' for usage.\n"},
		{name: "help long flag extra", args: []string{"help", "--help", "extra"}, wantCode: 2, wantStderr: "w8ro: invalid_arguments\nRun 'w8ro help --help' for usage.\n"},
		{name: "version extra", args: []string{"version", "extra"}, wantCode: 2, wantStderr: "w8ro: invalid_arguments\nRun 'w8ro version --help' for usage.\n"},
		{name: "long help extra", args: []string{"--help", "extra"}, wantCode: 2, wantStderr: "w8ro: invalid_arguments\nRun 'w8ro --help' for usage.\n"},
		{name: "long version extra", args: []string{"--version", "extra"}, wantCode: 2, wantStderr: "w8ro: invalid_arguments\nRun 'w8ro version --help' for usage.\n"},
		{name: "secret-like unknown", args: []string{"TOKEN_SENTINEL_DO_NOT_ECHO"}, wantCode: 2, wantStderr: processUnknownCommand},
		{name: "control characters", args: []string{"bad\n\x1b[31m"}, wantCode: 2, wantStderr: processUnknownCommand},
		{name: "doctor case variation", args: []string{"Doctor"}, wantCode: 2, wantStderr: processUnknownCommand},
		{name: "doctor extra", args: []string{"doctor", "extra"}, wantCode: 2, wantStderr: processInvalidDoctorArguments},
		{name: "doctor help", args: []string{"doctor", "--help"}, wantStdout: app.CommandHelp("doctor")},
		{name: "doctor uppercase json", args: []string{"doctor", "--JSON"}, wantCode: 2, wantStderr: processInvalidDoctorArguments},
		{name: "doctor duplicate json", args: []string{"doctor", "--json", "--json"}, wantCode: 2, wantStderr: processInvalidDoctorArguments},
		{name: "api-key no args", args: []string{"api-key"}, wantStdout: app.CommandHelp("api-key")},
		{name: "api-key help", args: []string{"api-key", "help"}, wantStdout: app.CommandHelp("api-key")},
		{name: "api-key short help", args: []string{"api-key", "-h"}, wantStdout: app.CommandHelp("api-key")},
		{name: "api-key long help", args: []string{"api-key", "--help"}, wantStdout: app.CommandHelp("api-key")},
		{name: "api-key help extra", args: []string{"api-key", "help", "extra"}, wantCode: 2, wantStderr: "w8ro: invalid_arguments\nRun 'w8ro api-key --help' for usage.\n"},
		{name: "api-key short help extra", args: []string{"api-key", "-h", "extra"}, wantCode: 2, wantStderr: "w8ro: invalid_arguments\nRun 'w8ro api-key --help' for usage.\n"},
		{name: "api-key long help extra", args: []string{"api-key", "--help", "extra"}, wantCode: 2, wantStderr: "w8ro: invalid_arguments\nRun 'w8ro api-key --help' for usage.\n"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			code, stdout, stderr := runBinary(t, binary, tt.args, "", nil)
			if code != tt.wantCode {
				t.Fatalf("exit = %d, want %d", code, tt.wantCode)
			}
			if stdout != tt.wantStdout {
				t.Fatalf("stdout = %q, want %q", stdout, tt.wantStdout)
			}
			if stderr != tt.wantStderr {
				t.Fatalf("stderr = %q, want %q", stderr, tt.wantStderr)
			}
		})
	}
}

func TestProviderRegistryComposition(t *testing.T) {
	registry := composeProviderRegistry()
	if registry == nil {
		t.Fatal("production provider registry composition failed")
	}
	descriptors := registry.Descriptors()
	if len(descriptors) != 1 || descriptors[0].ProviderID.String() != "google-gemini" ||
		descriptors[0].DisplayName != "Google Gemini" || len(descriptors[0].AccountKinds) != 1 ||
		descriptors[0].AccountKinds[0].Kind.String() != "personal" {
		t.Fatal("production registry did not contain exact Google registration")
	}
	providerID, err := accounts.ParseProviderID("google-gemini")
	if err != nil {
		t.Fatal(err)
	}
	if codec, err := registry.ResolveCredentialCodec(providerID); err != nil || codec == nil {
		t.Fatal("production registry did not resolve Google credential codec")
	}
	if validatedProviderRegistry(nil) != nil {
		t.Fatal("invalid registry construction did not fail closed")
	}
	invalid := app.ProviderRegistration{ProviderID: providerID}
	if validatedProviderRegistry([]app.ProviderRegistration{invalid}) != nil {
		t.Fatal("invalid production registration did not fail closed")
	}
}

func TestBuiltBinaryDoctorReadOnlyMatrix(t *testing.T) {
	binary := buildBinary(t, "")
	tests := []struct {
		name       string
		prepare    func(*testing.T, string)
		args       []string
		wantCode   int
		wantStdout string
	}{
		{
			name: "missing root",
			args: []string{"doctor"},
			wantStdout: "System\n[OK] Supported operating system and architecture.\n\n" +
				"Local state\n[INFO] Local state is not initialized.\n" +
				"\nUpdates\n[INFO] Update status is unknown. Run 'w8ro update --check' to check.\n[INFO] Background update checks are enabled.\n",
		},
		{
			name:    "missing state",
			prepare: func(t *testing.T, home string) { makeStateRoot(t, home, 0o700) },
			args:    []string{"doctor"},
			wantStdout: "System\n[OK] Supported operating system and architecture.\n\n" +
				"Local state\n[INFO] Local state has not been created yet.\n" +
				"\nUpdates\n[INFO] Update status is unknown. Run 'w8ro update --check' to check.\n[INFO] Background update checks are enabled.\n",
		},
		{
			name:    "valid empty state JSON",
			prepare: func(t *testing.T, home string) { writeStateFixture(t, home, []byte(minimumProcessState), 0o600) },
			args:    []string{"doctor", "--json"},
			wantStdout: "{\n  \"schema_version\": 1,\n  \"status\": \"ok\",\n  \"groups\": [\n" +
				"    {\n      \"id\": \"system\",\n      \"label\": \"System\",\n      \"checks\": [\n" +
				"        {\n          \"status\": \"ok\",\n          \"code\": \"system_supported\"\n        }\n      ]\n    },\n" +
				"    {\n      \"id\": \"local_state\",\n      \"label\": \"Local state\",\n      \"checks\": [\n" +
				"        {\n          \"status\": \"ok\",\n          \"code\": \"state_ready\"\n        }\n      ]\n    },\n" +
				"    {\n      \"id\": \"updates\",\n      \"label\": \"Updates\",\n      \"checks\": [\n" +
				"        {\n          \"status\": \"info\",\n          \"code\": \"update_unknown\"\n        },\n        {\n          \"status\": \"info\",\n          \"code\": \"background_update_checks_enabled\"\n        }\n      ]\n    }\n  ]\n}\n",
		},
		{
			name:     "corrupt state",
			prepare:  func(t *testing.T, home string) { writeStateFixture(t, home, []byte(`{`), 0o600) },
			args:     []string{"doctor"},
			wantCode: 2,
			wantStdout: "System\n[OK] Supported operating system and architecture.\n\n" +
				"Local state\n[UNSAFE] Local state is corrupt.\n" +
				"\nUpdates\n[INFO] Update status is unknown. Run 'w8ro update --check' to check.\n[INFO] Background update checks are enabled.\n",
		},
		{
			name: "legacy preferred accounts state",
			prepare: func(t *testing.T, home string) {
				writeStateFixture(t, home, []byte(legacyPreferredProcessState), 0o600)
			},
			args:     []string{"doctor"},
			wantCode: 2,
			wantStdout: "System\n[OK] Supported operating system and architecture.\n\n" +
				"Local state\n[UNSAFE] Local state contains an unknown field.\n" +
				"\nUpdates\n[INFO] Update status is unknown. Run 'w8ro update --check' to check.\n[INFO] Background update checks are enabled.\n",
		},
		{
			name: "oversize state",
			prepare: func(t *testing.T, home string) {
				writeStateFixture(t, home, bytes.Repeat([]byte("x"), 1_048_577), 0o600)
			},
			args:     []string{"doctor", "--json"},
			wantCode: 2,
			wantStdout: "{\n  \"schema_version\": 1,\n  \"status\": \"unsafe\",\n  \"groups\": [\n" +
				"    {\n      \"id\": \"system\",\n      \"label\": \"System\",\n      \"checks\": [\n" +
				"        {\n          \"status\": \"ok\",\n          \"code\": \"system_supported\"\n        }\n      ]\n    },\n" +
				"    {\n      \"id\": \"local_state\",\n      \"label\": \"Local state\",\n      \"checks\": [\n" +
				"        {\n          \"status\": \"unsafe\",\n          \"code\": \"state_too_large\"\n        }\n      ]\n    },\n" +
				"    {\n      \"id\": \"updates\",\n      \"label\": \"Updates\",\n      \"checks\": [\n" +
				"        {\n          \"status\": \"info\",\n          \"code\": \"update_unknown\"\n        },\n        {\n          \"status\": \"info\",\n          \"code\": \"background_update_checks_enabled\"\n        }\n      ]\n    }\n  ]\n}\n",
		},
		{
			name:     "unsafe root permissions",
			prepare:  func(t *testing.T, home string) { makeStateRoot(t, home, 0o755) },
			args:     []string{"doctor"},
			wantCode: 2,
			wantStdout: "System\n[OK] Supported operating system and architecture.\n\n" +
				"Local state\n[UNSAFE] Local state root permissions are unsafe. Review local state ownership and permissions.\n" +
				"\nUpdates\n[INFO] Update status is unknown. Run 'w8ro update --check' to check.\n[UNSAFE] Background update check setting is unsafe; background checks are disabled. Review local state ownership and permissions.\n",
		},
		{
			name:     "unsafe state permissions",
			prepare:  func(t *testing.T, home string) { writeStateFixture(t, home, []byte(minimumProcessState), 0o644) },
			args:     []string{"doctor"},
			wantCode: 2,
			wantStdout: "System\n[OK] Supported operating system and architecture.\n\n" +
				"Local state\n[UNSAFE] Local state file permissions are unsafe. Review local state ownership and permissions.\n" +
				"\nUpdates\n[INFO] Update status is unknown. Run 'w8ro update --check' to check.\n[INFO] Background update checks are enabled.\n",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			home := privateProcessHome(t)
			if test.prepare != nil {
				test.prepare(t, home)
			}
			before := captureProcessTree(t, home)
			environment := replaceEnvironmentValue(os.Environ(), "HOME", home)
			code, stdout, stderr := runBinary(t, binary, test.args, t.TempDir(), environment)
			if code != test.wantCode || stdout != test.wantStdout || stderr != "" {
				t.Fatalf("doctor result mismatch: exit=%d stdout=%q stderr=%q", code, stdout, stderr)
			}
			after := captureProcessTree(t, home)
			if !reflect.DeepEqual(before, after) {
				t.Fatal("doctor mutated filesystem entry identity or content")
			}
		})
	}
}

func TestBuiltBinaryDoctorActiveWriterAndSecretFree(t *testing.T) {
	binary := buildBinary(t, "")

	t.Run("active writer", func(t *testing.T) {
		home := privateProcessHome(t)
		writeStateFixture(t, home, []byte(minimumProcessState), 0o600)
		lockPath := filepath.Join(home, ".w8ro", "mutation.lock")
		lock, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR|os.O_EXCL, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Close()
		if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
			t.Fatal(err)
		}
		defer unix.Flock(int(lock.Fd()), unix.LOCK_UN)

		before := captureProcessTree(t, home)
		code, stdout, stderr := runBinary(t, binary, []string{"doctor"}, t.TempDir(), replaceEnvironmentValue(os.Environ(), "HOME", home))
		if code != 1 || stderr != "" || stdout != "System\n[OK] Supported operating system and architecture.\n\n"+
			"Local state\n[WARN] A local state mutation is in progress. Retry the command.\n[OK] Local state is ready.\n"+
			"\nUpdates\n[INFO] Update status is unknown. Run 'w8ro update --check' to check.\n[INFO] Background update checks are enabled.\n" {
			t.Fatalf("active writer result = %d/%q/%q", code, stdout, stderr)
		}
		if !reflect.DeepEqual(before, captureProcessTree(t, home)) {
			t.Fatal("active-writer doctor mutated filesystem")
		}
	})

	t.Run("credential and platform key sentinel", func(t *testing.T) {
		const credentialSentinel = "SENTINEL_PROCESS_CREDENTIAL_DO_NOT_ECHO"
		const platformSentinel = "SENTINEL_PROCESS_PLATFORM_KEY_DO_NOT_ECHO"
		const profileVersion = "53c9069f175f373fcaa32b2814508c0e569252b2:7f039227486c7294c3da93377c33030cef716dea"
		gatewayKey := base64.RawURLEncoding.EncodeToString([]byte(platformSentinel))
		accountID := processGoogleAccountID(t)
		fixture := []byte(fmt.Sprintf(`{"schema_version":1,"revision":1,"accounts":[{"account_id":%q,"provider_id":"google-gemini","account_kind":"personal","scope_key":"personal","display_label":"Google Personal","manual_inactive":false,"authentication_state":"ready","setup_state":"ready","setup_reason":null,"created_at":"2026-07-13T12:00:00Z","updated_at":"2026-07-13T12:00:00Z","credential_generation":1,"credential":{"version":1,"payload":{"subject":"subject-process-test","profile_id":"antigravity-personal","profile_version":%q,"refresh_token":%q}}}],"platform_credentials":[{"platform_id":"platform-a","generation":1,"gateway_key":%q}]}`, accountID, profileVersion, credentialSentinel, gatewayKey))
		home := privateProcessHome(t)
		writeStateFixture(t, home, fixture, 0o600)
		before := captureProcessTree(t, home)
		code, stdout, stderr := runBinary(t, binary, []string{"doctor", "--json"}, t.TempDir(), replaceEnvironmentValue(os.Environ(), "HOME", home))
		if code != 0 || stderr != "" || !strings.Contains(stdout, `"code": "state_ready"`) {
			t.Fatalf("sentinel fixture result = %d/%q/%q", code, stdout, stderr)
		}
		combined := stdout + stderr
		if strings.Contains(combined, credentialSentinel) || strings.Contains(combined, platformSentinel) || strings.Contains(combined, home) {
			t.Fatal("credential, platform key, or path leaked")
		}
		if !reflect.DeepEqual(before, captureProcessTree(t, home)) {
			t.Fatal("sentinel fixture mutated filesystem")
		}
	})
}

func processGoogleAccountID(t *testing.T) string {
	t.Helper()
	providerID, err := accounts.ParseProviderID("google-gemini")
	if err != nil {
		t.Fatal(err)
	}
	kind, err := accounts.ParseAccountKind("personal")
	if err != nil {
		t.Fatal(err)
	}
	identity, err := accounts.ParseProviderIdentityKey("subject-process-test")
	if err != nil {
		t.Fatal(err)
	}
	scope, err := accounts.ParseScopeKey("personal")
	if err != nil {
		t.Fatal(err)
	}
	accountID, err := accounts.DeriveAccountID(providerID, kind, identity, scope)
	if err != nil {
		t.Fatal(err)
	}
	return accountID.String()
}

func TestBuiltBinaryInvalidDoctorDoesNotInspectOrCreate(t *testing.T) {
	binary := buildBinary(t, "")
	home := privateProcessHome(t)
	before := captureProcessTree(t, home)
	for _, args := range [][]string{{"doctor", "extra"}, {"doctor", "--json", "extra"}} {
		code, stdout, stderr := runBinary(t, binary, args, t.TempDir(), replaceEnvironmentValue(os.Environ(), "HOME", home))
		if code != 2 || stdout != "" || stderr != processInvalidDoctorArguments {
			t.Fatalf("invalid doctor result = %d/%q/%q", code, stdout, stderr)
		}
		if !reflect.DeepEqual(before, captureProcessTree(t, home)) {
			t.Fatal("invalid doctor invocation inspected or created state")
		}
	}
}

func TestBuiltBinaryInjectedRevision(t *testing.T) {
	binary := buildBinary(t, "1.2.3")
	for _, args := range [][]string{{"version"}, {"--version"}} {
		code, stdout, stderr := runBinary(t, binary, args, "", nil)
		if code != 0 {
			t.Fatalf("exit = %d, want 0", code)
		}
		if stdout != "w8ro v0.0.0-dev\nrevision 1.2.3\n" {
			t.Fatalf("stdout = %q, want %q", stdout, "w8ro v0.0.0-dev\nrevision 1.2.3\n")
		}
		if stderr != "" {
			t.Fatalf("stderr = %q, want empty", stderr)
		}
	}
}

func TestBuiltBinaryInjectedProductVersion(t *testing.T) {
	const revision = "53c9069f175f373fcaa32b2814508c0e569252b2"
	binary := buildBinaryWithVersion(t, "v1.4.0-rc.2", revision)
	code, stdout, stderr := runBinary(t, binary, []string{"version"}, "", nil)
	if code != 0 || stdout != "w8ro v1.4.0-rc.2\nrevision "+revision+"\n" || stderr != "" {
		t.Fatalf("version output = %d/%q/%q", code, stdout, stderr)
	}
	code, stdout, stderr = runBinary(t, binary, []string{"version", "--json"}, "", nil)
	if code != 0 || stdout != versionJSONOutput("v1.4.0-rc.2", revision) || stderr != "" {
		t.Fatalf("version --json output = %d/%q/%q", code, stdout, stderr)
	}
}

func versionJSONOutput(productVersion, revision string) string {
	return "{\n  \"schema_version\": 1,\n  \"version\": \"" + productVersion +
		"\",\n  \"revision\": \"" + revision + "\"\n}\n"
}

func TestBuiltBinaryHasNoFilesystemSideEffects(t *testing.T) {
	binary := buildBinary(t, "")
	homeParent := t.TempDir()
	home := filepath.Join(homeParent, "missing-home")
	workDir := t.TempDir()
	env := replaceEnvironmentValue(os.Environ(), "HOME", home)

	for _, args := range [][]string{nil, {"help"}, {"version"}} {
		code, _, stderr := runBinary(t, binary, args, workDir, env)
		if code != 0 {
			t.Fatalf("exit = %d, want 0", code)
		}
		if stderr != "" {
			t.Fatalf("stderr = %q, want empty", stderr)
		}

		if _, err := os.Stat(home); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("os.Stat(temp HOME) error = %v, want os.ErrNotExist", err)
		}
		entries, err := os.ReadDir(workDir)
		if err != nil {
			t.Fatalf("os.ReadDir(workDir) error = %v", err)
		}
		if len(entries) != 0 {
			t.Fatalf("workDir contains %d entries, want none", len(entries))
		}
	}
}

type sharedBinaryCache struct {
	once sync.Once
	dir  string
	path string
	err  error
}

func (c *sharedBinaryCache) get(root, prefix string, build func(target string) error) (string, error) {
	c.once.Do(func() {
		if root == "" {
			root = os.TempDir()
		}
		dir, err := os.MkdirTemp(root, prefix)
		if err != nil {
			c.err = fmt.Errorf("create shared binary dir: %w", err)
			return
		}
		binary := filepath.Join(dir, "w8ro")
		if err := build(binary); err != nil {
			_ = os.RemoveAll(dir)
			c.err = err
			return
		}
		if err := os.Chmod(binary, 0o500); err != nil {
			_ = os.RemoveAll(dir)
			c.err = fmt.Errorf("lock shared binary permissions: %w", err)
			return
		}
		c.dir = dir
		c.path = binary
	})
	return c.path, c.err
}

func (c *sharedBinaryCache) cleanup() {
	if c.dir != "" {
		_ = os.RemoveAll(c.dir)
	}
}

var (
	sharedBinaryTempRoot string
	sharedDefaultBinary  sharedBinaryCache
	sharedInstallStub    sharedBinaryCache
)

func initSharedBinaryTempRoot() {
	sharedBinaryTempRoot = os.TempDir()
}

func cleanupSharedBinary() {
	sharedDefaultBinary.cleanup()
	sharedInstallStub.cleanup()
}

func sharedInstallSourceStub(t *testing.T) string {
	t.Helper()
	source, err := sharedInstallStub.get(sharedBinaryTempRoot, "w8ro-shared-stub-*", func(target string) error {
		return os.WriteFile(target, rollbackCLIBytes('S'), 0o600)
	})
	if err != nil {
		t.Fatal(err)
	}
	return source
}

func buildBinary(t *testing.T, injectedRevision string) string {
	t.Helper()
	if injectedRevision == "" {
		binary, err := sharedDefaultBinary.get(sharedBinaryTempRoot, "w8ro-shared-bin-*", func(target string) error {
			command := exec.Command("go", "build", "-trimpath", "-o", target, ".")
			if output, err := command.CombinedOutput(); err != nil {
				return fmt.Errorf("go build failed: %w: %s", err, output)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return binary
	}
	binary := filepath.Join(t.TempDir(), "w8ro")
	args := []string{
		"build", "-trimpath", "-o", binary,
		"-ldflags", "-X github.com/abenzerps/w8ro/internal/version.buildRevision=" + injectedRevision,
		".",
	}

	command := exec.Command("go", args...)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("go build failed: %v: %s", err, output)
	}
	return binary
}

func TestSharedBinaryCacheConcurrentInit(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		root := t.TempDir()
		var cache sharedBinaryCache
		var builds atomic.Int32
		const workers = 8

		start := make(chan struct{})
		type outcome struct {
			path string
			err  error
		}
		outcomes := make(chan outcome, workers)
		var group sync.WaitGroup
		for range workers {
			group.Add(1)
			go func() {
				defer group.Done()
				<-start
				path, err := cache.get(root, "w8ro-cache-test-*", func(target string) error {
					builds.Add(1)
					return os.WriteFile(target, rollbackCLIBytes('B'), 0o600)
				})
				outcomes <- outcome{path: path, err: err}
			}()
		}
		close(start)
		group.Wait()
		close(outcomes)

		if got := builds.Load(); got != 1 {
			t.Fatalf("build calls = %d, want 1", got)
		}
		var sharedPath string
		for res := range outcomes {
			if res.err != nil {
				t.Fatalf("unexpected cache error: %v", res.err)
			}
			if res.path == "" {
				t.Fatal("empty shared binary path")
			}
			if sharedPath == "" {
				sharedPath = res.path
			} else if res.path != sharedPath {
				t.Fatalf("mismatched shared path %q vs %q", res.path, sharedPath)
			}
		}
		info, err := os.Stat(sharedPath)
		if err != nil {
			t.Fatalf("stat shared binary: %v", err)
		}
		if info.Mode().Perm() != 0o500 {
			t.Fatalf("shared binary mode = %o, want 500", info.Mode().Perm())
		}
		cacheDir := filepath.Dir(sharedPath)
		cache.cleanup()
		if _, err := os.Stat(cacheDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("cleanup did not remove %s: %v", cacheDir, err)
		}
	})

	t.Run("build error", func(t *testing.T) {
		root := t.TempDir()
		var cache sharedBinaryCache
		defer cache.cleanup()
		var builds atomic.Int32
		wantErr := errors.New("SENTINEL_SHARED_BINARY_BUILD_ERROR")
		const workers = 8

		start := make(chan struct{})
		type outcome struct {
			path string
			err  error
		}
		outcomes := make(chan outcome, workers)
		var group sync.WaitGroup
		for range workers {
			group.Add(1)
			go func() {
				defer group.Done()
				<-start
				path, err := cache.get(root, "w8ro-cache-err-*", func(string) error {
					builds.Add(1)
					return wantErr
				})
				outcomes <- outcome{path: path, err: err}
			}()
		}
		close(start)
		group.Wait()
		close(outcomes)

		if got := builds.Load(); got != 1 {
			t.Fatalf("build calls = %d, want 1", got)
		}
		for res := range outcomes {
			if res.path != "" || !errors.Is(res.err, wantErr) {
				t.Fatalf("outcome = (%q, %v), want empty path and sentinel error", res.path, res.err)
			}
		}
		entries, err := os.ReadDir(root)
		if err != nil {
			t.Fatalf("read root: %v", err)
		}
		if len(entries) != 0 {
			t.Fatalf("failed build left %d entries in root", len(entries))
		}
	})
}

func buildBinaryWithVersion(t *testing.T, productVersion, injectedRevision string) string {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "w8ro")
	ldflags := "-X github.com/abenzerps/w8ro/internal/version.buildVersion=" + productVersion +
		" -X github.com/abenzerps/w8ro/internal/version.buildRevision=" + injectedRevision
	command := exec.Command("go", "build", "-trimpath", "-o", binary, "-ldflags", ldflags, ".")
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("go build failed: %v: %s", err, output)
	}
	return binary
}

func runBinary(t *testing.T, binary string, args []string, directory string, environment []string) (int, string, string) {
	t.Helper()
	command := exec.Command(binary, args...)
	if directory != "" {
		command.Dir = directory
	}
	if environment != nil {
		command.Env = environment
	}

	var stdout, stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	err := command.Run()
	if err == nil {
		return 0, stdout.String(), stderr.String()
	}

	var exitError *exec.ExitError
	if !errors.As(err, &exitError) {
		t.Fatalf("binary execution failed: %v", err)
	}
	return exitError.ExitCode(), stdout.String(), stderr.String()
}

type gatedFailingTUIReader struct {
	err     error
	started chan<- struct{}
	release <-chan struct{}
}

func (reader gatedFailingTUIReader) Read([]byte) (int, error) {
	close(reader.started)
	<-reader.release
	return 0, reader.err
}

type orderedTUIOutput struct {
	mutex  sync.Mutex
	buffer bytes.Buffer
}

type labeledTUIWriter struct {
	label  string
	target *orderedTUIOutput
}

func (output *orderedTUIOutput) writer(label string) io.Writer {
	return labeledTUIWriter{label: label, target: output}
}

func (writer labeledTUIWriter) Write(data []byte) (int, error) {
	writer.target.mutex.Lock()
	defer writer.target.mutex.Unlock()
	_, _ = writer.target.buffer.WriteString(writer.label + ":")
	_, _ = writer.target.buffer.Write(data)
	return len(data), nil
}

func (output *orderedTUIOutput) String() string {
	output.mutex.Lock()
	defer output.mutex.Unlock()
	return output.buffer.String()
}

func waitForOrderedOutput(t *testing.T, output *orderedTUIOutput, target string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(output.String(), target) {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("TUI output did not contain %q: %q", target, output.String())
}

func replaceEnvironmentValue(environment []string, key, value string) []string {
	prefix := key + "="
	result := make([]string, 0, len(environment)+1)
	for _, entry := range environment {
		if !strings.HasPrefix(entry, prefix) {
			result = append(result, entry)
		}
	}
	return append(result, prefix+value)
}

func removeEnvironmentValue(environment []string, key string) []string {
	prefix := key + "="
	result := make([]string, 0, len(environment))
	for _, entry := range environment {
		if !strings.HasPrefix(entry, prefix) {
			result = append(result, entry)
		}
	}
	return result
}

func closedLoopbackAddress(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	return address
}

const minimumProcessState = `{"schema_version":1,"revision":1,"accounts":[],"platform_credentials":[]}`
const legacyPreferredProcessState = `{"schema_version":1,"revision":1,"preferred_accounts":[],"accounts":[],"platform_credentials":[]}`

func TestCanonicalRootReadsStateBytesWithoutMigration(t *testing.T) {
	home := privateProcessHome(t)
	root := makeStateRoot(t, home, 0o700)
	statePath := filepath.Join(root, config.StateFileName)
	before := []byte(minimumProcessState)
	if err := os.WriteFile(statePath, before, 0o600); err != nil {
		t.Fatal(err)
	}
	legacyRoot := filepath.Join(home, ".w8router")
	if err := os.Mkdir(legacyRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	legacyPath := filepath.Join(legacyRoot, config.StateFileName)
	legacyBytes := []byte("SENTINEL_UNTOUCHED_OLD_STATE")
	if err := os.WriteFile(legacyPath, legacyBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	repository, err := composeStateRepository(home, composeProviderRegistry())
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := repository.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer snapshot.Dispose()
	if snapshot.Revision != 1 || len(snapshot.Accounts) != 0 || len(snapshot.PlatformCredentials) != 0 {
		t.Fatal("state shape changed")
	}
	after, err := os.ReadFile(statePath)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("canonical state bytes changed")
	}
	legacyAfter, err := os.ReadFile(legacyPath)
	if err != nil || !bytes.Equal(legacyBytes, legacyAfter) {
		t.Fatal("old fixture state was touched")
	}
}

func makeStateRoot(t *testing.T, home string, mode os.FileMode) string {
	t.Helper()
	root := filepath.Join(home, ".w8ro")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(root, mode); err != nil {
		t.Fatal(err)
	}
	return root
}

func privateProcessHome(t *testing.T) string {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	temporary, err := os.MkdirTemp(home, ".w8ro-doctor-test-")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(temporary, 0o700); err != nil {
		_ = os.Remove(temporary)
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(temporary); err != nil {
			t.Error("private test HOME cleanup failed")
		}
	})
	return temporary
}

func writeStateFixture(t *testing.T, home string, content []byte, mode os.FileMode) {
	t.Helper()
	root := makeStateRoot(t, home, 0o700)
	path := filepath.Join(root, "state.json")
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

type processTreeFact struct {
	mode   uint32
	uid    uint32
	device uint64
	inode  uint64
	nlink  uint64
	size   int64
	digest [sha256.Size]byte
}

func captureProcessTree(t *testing.T, root string) map[string]processTreeFact {
	t.Helper()
	result := make(map[string]processTreeFact)
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		metadata, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			return errors.New("metadata unavailable")
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		fact := processTreeFact{
			mode: uint32(info.Mode()), uid: metadata.Uid, device: uint64(metadata.Dev),
			inode: uint64(metadata.Ino), nlink: uint64(metadata.Nlink), size: info.Size(),
		}
		if info.Mode().IsRegular() {
			content, readErr := os.ReadFile(path)
			if readErr != nil {
				return readErr
			}
			fact.digest = sha256.Sum256(content)
		}
		result[relative] = fact
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

// These expected paths are deliberately separate from the production resolver.
func expectedCommandUsage(group string, args []string) string {
	actions := map[string][]string{
		"account": {"add", "reauth", "enable", "disable", "delete", "prefer", "list"},
		"api-key": {"create", "list", "delete"}, "models": {"list", "refresh"}, "quota": {"show", "refresh"},
		"gateway": {"serve", "status"}, "platform": {"inspect", "setup", "status", "repair", "remove"},
		"service": {"install", "start", "stop", "restart", "status", "uninstall"},
	}
	path := group
	if len(args) > 0 {
		for _, action := range actions[group] {
			if args[0] == action {
				path += " " + action
				break
			}
		}
	}
	return "w8ro: invalid_arguments\nRun 'w8ro " + path + " --help' for usage.\n"
}

func runCLIContractGroup(group string, args []string, out, errout io.Writer) int {
	switch group {
	case "install":
		return runInstallCommand(args, strings.NewReader(""), out, errout, installComposition{})
	case "update":
		return runUpdateCommand(args, out, errout, updateComposition{})
	case "uninstall":
		return runUninstallCommand(args, strings.NewReader(""), out, errout, uninstallComposition{})
	case "setup":
		return runSetupCommand(args, strings.NewReader(""), out, errout, nil)
	case "account":
		return runAccountCommand(args, strings.NewReader(""), out, errout, nil)
	case "api-key":
		return runAPIKeyCommandWithTerminal(args, strings.NewReader(""), out, errout, nil, func(io.Writer) bool { return true })
	case "models":
		return runModelsCommand(args, out, errout, nil)
	case "quota":
		return runQuotaCommand(args, out, errout, nil)
	case "gateway":
		return runGatewayCLICommand(args, out, errout, nil)
	case "platform":
		return runPlatformCommand(args, out, errout, nil)
	case "service":
		return runServiceCommand(args, out, errout, nil)
	default:
		return app.Run(append([]string{group}, args...), out, errout, nil)
	}
}

func TestCLIHelpBeforeCompositionMatrix(t *testing.T) {
	paths := []string{"install", "update", "uninstall", "account", "account add", "account reauth", "account enable", "account disable", "account delete", "account prefer", "account list", "api-key", "api-key create", "api-key list", "api-key delete", "models", "models list", "models refresh", "quota", "quota show", "quota refresh", "gateway", "gateway serve", "gateway status", "platform", "platform inspect", "platform setup", "platform status", "platform repair", "platform remove", "service", "service install", "service start", "service stop", "service restart", "service status", "service uninstall", "setup", "doctor", "version", "help"}
	for _, path := range paths {
		t.Run(path, func(t *testing.T) {
			words := strings.Fields(path)
			group := words[0]
			rest := words[1:]
			for _, flag := range []string{"-h", "--help"} {
				var out, errout bytes.Buffer
				code := runCLIContractGroup(group, append(append([]string{}, rest...), flag), &out, &errout)
				want := app.CommandHelp(path)
				if code != 0 || out.String() != want || errout.Len() != 0 {
					t.Fatalf("help with nil composer = %d/%q/%q", code, out.String(), errout.String())
				}
				for _, n := range []int{0, 5} {
					w := &cliPartialWriter{limit: n}
					errout.Reset()
					if code := runCLIContractGroup(group, append(append([]string{}, rest...), flag), w, &errout); code != 1 || w.String() != want[:n] || errout.Len() != 0 {
						t.Fatalf("help writer failure = %d/%q/%q", code, w.String(), errout.String())
					}
				}
			}
		})
	}
	var out, errout bytes.Buffer
	if code := runCLIContractGroup("api-key", []string{"help"}, &out, &errout); code != 0 || out.String() != app.CommandHelp("api-key") || errout.Len() != 0 {
		t.Fatal("compatibility help failed")
	}
}

type cliPartialWriter struct {
	bytes.Buffer
	limit int
}

func (w *cliPartialWriter) Write(p []byte) (int, error) {
	n := min(w.limit, len(p))
	w.Buffer.Write(p[:n])
	return n, errors.New("SENTINEL_WRITE_FAILURE")
}

func (w *cliPartialWriter) WriteString(s string) (int, error) { return w.Write([]byte(s)) }

func runCLIUsageFixture(group string, args []string, out, errout io.Writer) (int, int) {
	switch group {
	case "setup":
		c := &setupCLIFakeComposer{}
		code := runSetupCommand(args, strings.NewReader(""), out, errout, c)
		return code, c.calls
	case "account":
		c := &accountCLIFakeComposer{}
		code := runAccountCommand(args, strings.NewReader(""), out, errout, c)
		return code, c.calls
	case "api-key":
		c := &fakeAPIKeyComposer{}
		code := runAPIKeyCommandWithTerminal(args, strings.NewReader(""), out, errout, c, func(io.Writer) bool { return true })
		n := 0
		if c.called {
			n = 1
		}
		return code, n
	case "models":
		c := &modelsCLIFakeComposer{}
		code := runModelsCommand(args, out, errout, c)
		return code, c.calls + c.refreshCalls
	case "quota":
		c := &quotaCLIFakeComposer{}
		code := runQuotaCommand(args, out, errout, c)
		return code, c.calls + c.refreshCalls
	case "gateway":
		c := &gatewayCLIFakeComposer{}
		code := runGatewayCLICommand(args, out, errout, c)
		return code, c.calls + c.statusComposeCalls
	case "platform":
		c := &platformCLIFakeComposer{id: "hermes"}
		code := runPlatformCommand(args, out, errout, c)
		return code, c.calls
	case "service":
		c := &serviceCLIFakeComposer{}
		code := runServiceCommand(args, out, errout, c)
		return code, c.calls
	default:
		return app.Run(append([]string{group}, args...), out, errout, nil), 0
	}
}

func TestCLIUsageAndErrorWriterMatrix(t *testing.T) {
	cases := []struct {
		path       string
		valid      []string
		needsValue bool
	}{
		{"setup", nil, false},
		{"account add", []string{"google-gemini", "--kind", "personal"}, true},
		{"account reauth", []string{"account-123"}, true}, {"account enable", []string{"account-123"}, true},
		{"account disable", []string{"account-123"}, true}, {"account delete", []string{"account-123"}, true}, {"account prefer", []string{"account-123"}, true},
		{"account list", nil, false}, {"api-key create", []string{"--name", "sentinel", "--show-key"}, true},
		{"api-key list", nil, false}, {"api-key delete", []string{"00000000000000000000000000000001"}, true},
		{"models list", nil, false}, {"models refresh", nil, false}, {"quota show", nil, false}, {"quota refresh", nil, false},
		{"gateway serve", nil, false}, {"gateway status", nil, false},
		{"platform inspect", []string{"hermes"}, true}, {"platform setup", []string{"hermes"}, true}, {"platform status", []string{"hermes"}, true}, {"platform repair", []string{"hermes"}, true}, {"platform remove", []string{"hermes"}, true},
		{"service install", nil, false}, {"service start", nil, false}, {"service stop", nil, false}, {"service restart", nil, false}, {"service status", nil, false}, {"service uninstall", nil, false},
		{"doctor", nil, false}, {"version", nil, false},
	}
	for _, c := range cases {
		t.Run(c.path, func(t *testing.T) {
			words := strings.Fields(c.path)
			group := words[0]
			rest := words[1:]
			forms := [][]string{append(append(append([]string{}, rest...), c.valid...), "SENTINEL_UNKNOWN"), append(append([]string{}, rest...), "SENTINEL UNKNOWN")}
			if c.needsValue {
				forms = append(forms, rest)
			}
			want := "w8ro: invalid_arguments\nRun 'w8ro " + c.path + " --help' for usage.\n"
			for _, args := range forms {
				var out, errout bytes.Buffer
				code, composed := runCLIUsageFixture(group, args, &out, &errout)
				if code != 2 || out.Len() != 0 || errout.String() != want || composed != 0 {
					t.Fatalf("%q = %d/%q/%q composed=%d", args, code, out.String(), errout.String(), composed)
				}
				for _, n := range []int{0, 8} {
					out.Reset()
					w := &cliPartialWriter{limit: n}
					code, composed = runCLIUsageFixture(group, args, &out, w)
					if code != 1 || out.Len() != 0 || w.String() != want[:n] || composed != 0 {
						t.Fatalf("error writer = %d/%q/%q composed=%d", code, out.String(), w.String(), composed)
					}
				}
			}
		})
	}
	for _, group := range []string{"account", "api-key", "models", "quota", "gateway", "platform", "service"} {
		var out, errout bytes.Buffer
		code, composed := runCLIUsageFixture(group, nil, &out, &errout)
		if code != 0 || out.String() != app.CommandHelp(group) || errout.Len() != 0 || composed != 0 {
			t.Fatalf("group only %s = %d/%q/%q", group, code, out.String(), errout.String())
		}
		out.Reset()
		errout.Reset()
		code, composed = runCLIUsageFixture(group, []string{"SENTINEL_UNKNOWN"}, &out, &errout)
		want := "w8ro: invalid_arguments\nRun 'w8ro " + group + " --help' for usage.\n"
		if code != 2 || out.Len() != 0 || errout.String() != want || composed != 0 {
			t.Fatalf("unknown action %s = %d/%q/%q", group, code, out.String(), errout.String())
		}
	}
	for _, args := range [][]string{{"create", "--name", "--help", "--show-key"}, {"create", "--name", "-bad", "--show-key"}} {
		var out, errout bytes.Buffer
		code, composed := runCLIUsageFixture("api-key", args, &out, &errout)
		if code != 2 || out.Len() != 0 || errout.String() != "w8ro: invalid_arguments\nRun 'w8ro api-key create --help' for usage.\n" || composed != 0 {
			t.Fatal("name was interpreted as help or reached composition")
		}
	}
}

func TestBuiltBinaryHelpHasNoStateAndIgnoresArgvZero(t *testing.T) {
	binary := buildBinary(t, "")
	parent := t.TempDir()
	// HOME is a regular sentinel file, not a usable state/profile directory.
	home := filepath.Join(parent, "home-sentinel")
	sentinel := []byte("SENTINEL_HOME_MUST_NOT_BE_READ")
	if err := os.WriteFile(home, sentinel, 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{nil, {"--help"}, {"help", "account", "prefer"}, {"platform", "setup", "-h"}, {"api-key", "create", "--help"}, {"doctor", "--help"}, {"version"}} {
		cmd := exec.Command(binary, args...)
		cmd.Args[0] = "SENTINEL_EXECUTABLE_NAME"
		cmd.Env = []string{"HOME=" + home, "PATH=/usr/bin:/bin"}
		var out, errout bytes.Buffer
		cmd.Stdout = &out
		cmd.Stderr = &errout
		if err := cmd.Run(); err != nil || errout.Len() != 0 {
			t.Fatalf("help/version %q failed: %v/%q", args, err, errout.String())
		}
		want := processHelp
		switch {
		case len(args) == 3 && args[0] == "help":
			want = app.CommandHelp("account prefer")
		case len(args) == 3:
			want = app.CommandHelp(args[0] + " " + args[1])
		case len(args) == 2 && args[0] == "doctor":
			want = app.CommandHelp("doctor")
		case len(args) == 1 && args[0] == "version":
			want = "w8ro v0.0.0-dev\nrevision dev\n"
		}
		if out.String() != want {
			t.Fatalf("argv[0] affected output: %q != %q", out.String(), want)
		}
		raw, err := os.ReadFile(home)
		if err != nil || !bytes.Equal(raw, sentinel) {
			t.Fatal("HOME sentinel changed")
		}
		entries, err := os.ReadDir(parent)
		if err != nil || len(entries) != 1 {
			t.Fatal("help created state or profile files")
		}
	}
}

func runCLIWorkFixture(t *testing.T, path string, values []string, out, errout io.Writer) int {
	t.Helper()
	words := strings.Fields(path)
	group := words[0]
	args := append(append([]string{}, words[1:]...), values...)
	switch group {
	case "setup":
		return runSetupCommand(args, strings.NewReader(""), out, errout, cliContractReadySetup(t))
	case "account":
		return runAccountCommand(args, strings.NewReader(""), out, errout, &accountCLIFakeComposer{service: &accountCLIFakeService{account: accountCLIAccount(t, "account-123")}})
	case "api-key":
		repo := &memoryTestRepo{snapshot: app.StateSnapshot{SchemaVersion: 2, Revision: 1, ManagementCredential: makeTestMgmt(t)}}
		defer repo.Dispose()
		management, err := app.NewAPIKeyManagement(repo, testFixedTime, bytes.NewReader(make([]byte, 128)))
		if err != nil {
			t.Fatal(err)
		}
		return runAPIKeyCommandWithTerminal(args, strings.NewReader(""), out, errout, &fakeAPIKeyComposer{management: management}, func(io.Writer) bool { return true })
	case "models":
		return runModelsCommand(args, out, errout, &modelsCLIFakeComposer{service: &modelsCLIFakeService{}, refreshService: &modelsCLIRefreshFakeService{outcome: app.ModelRefreshOutcomeRefreshed}})
	case "quota":
		return runQuotaCommand(args, out, errout, &quotaCLIFakeComposer{service: &quotaCLIFakeService{}, refreshService: &quotaCLIRefreshFakeService{result: quotaRefreshResult{succeeded: 0}}})
	case "gateway":
		return runGatewayCLICommand(args, out, errout, &gatewayCLIFakeComposer{service: &gatewayCLIFakeService{}, statusService: &gatewayCLIFakeStatusService{status: gatewayRuntimeStatus{Status: "ready", Serving: true, CompatibilityState: "baseline"}}})
	case "platform":
		result := app.PlatformApplyResult{PlatformID: "hermes", Status: app.PlatformApplyChanged, EndpointVisibility: app.PlatformEndpointVisible, CredentialAction: app.PlatformCredentialReused}
		if words[1] == "remove" {
			result.EndpointVisibility = app.PlatformEndpointAbsent
			result.CredentialAction = app.PlatformCredentialRemoved
		}
		return runPlatformCommand(args, out, errout, &platformCLIFakeComposer{id: "hermes", service: &platformCLIFakeService{inspected: absentHermesResult(t), applyResult: result}})
	case "service":
		return runServiceCommand(args, out, errout, &serviceCLIFakeComposer{service: &serviceCLIFakeService{report: defaultServiceFakeReport()}})
	case "doctor":
		return app.Run(append([]string{"doctor"}, values...), out, errout, cliContractReadyInspector{})
	default:
		return app.Run(append([]string{group}, values...), out, errout, nil)
	}
}

type cliContractReadyInspector struct{}

func (cliContractReadyInspector) Inspect(context.Context) (app.StateInspection, error) {
	return app.NewStateInspection([]app.StateReason{app.StateReasonReady})
}

func (cliContractReadyInspector) InspectUpdate(context.Context) (app.UpdateInspection, error) {
	return app.NewUpdateInspection(app.UpdateStatusUnknown, app.BackgroundUpdateChecksEnabled)
}

func TestCLIValidAndOutputWriterMatrix(t *testing.T) {
	cases := []struct {
		path   string
		values []string
		want   string
	}{
		{"setup", nil, "setup account ready\nsetup platform detected id=hermes state=ready next=\"w8ro platform status hermes\"\nsetup platform ready\nsetup service ready\nsetup complete\n"},
		{"account add", []string{"google-gemini", "--kind", "personal"}, "authorization_succeeded account-123\naccount_persisted account-123\ncatalog_ready account-123\n"},
		{"account reauth", []string{"account-123"}, "authorization_succeeded account-123\naccount_persisted account-123\ncatalog_ready account-123\n"},
		{"account enable", []string{"account-123"}, "account_enabled account-123\n"}, {"account disable", []string{"account-123"}, "account_disabled account-123\n"}, {"account delete", []string{"account-123"}, "account_deleted account-123\n"}, {"account prefer", []string{"account-123"}, "account_preferred account-123\n"}, {"account list", nil, "No accounts. Run 'w8ro account add google-gemini --kind personal' to add one.\n"},
		{"api-key create", []string{"--name", "sentinel", "--show-key"}, "key_id 00000000000000000000000000000000\napi_key " + strings.Repeat("A", 43) + "\n"},
		{"api-key list", nil, "api_keys_empty\n"}, {"api-key delete", []string{"00000000000000000000000000000001"}, "api_key_deleted 00000000000000000000000000000001\n"},
		{"models list", nil, "models_empty\n"}, {"models refresh", nil, "models_refreshed\n"}, {"quota show", nil, "quota_empty\n"}, {"quota refresh", nil, "quota_refreshed\n"},
		{"gateway serve", nil, ""}, {"gateway status", nil, "gateway status=ready serving=true compatibility_revision_floor=0 compatibility_state=baseline\n"},
		{"platform inspect", []string{"hermes"}, "platform hermes inspect absent absent unknown\n"}, {"platform status", []string{"hermes"}, "platform hermes status absent absent unknown\n"},
		{"platform setup", []string{"hermes"}, "platform hermes setup changed visible reused\n"}, {"platform repair", []string{"hermes"}, "platform hermes repair changed visible reused\n"}, {"platform remove", []string{"hermes"}, "platform hermes remove changed absent removed\n"},
		{"service install", nil, "service install installed\n"}, {"service start", nil, "service start started\n"}, {"service stop", nil, "service stop stopped\n"}, {"service restart", nil, "service restart restarted\n"}, {"service uninstall", nil, "service uninstall uninstalled\n"},
		{"service status", nil, "service status installed_loaded_running" + cliContractServiceSuffix() + "\n"},
		{"doctor", nil, "System\n[OK] Supported operating system and architecture.\n\nLocal state\n[OK] Local state is ready.\n" +
			"\nUpdates\n[INFO] Update status is unknown. Run 'w8ro update --check' to check.\n[INFO] Background update checks are enabled.\n"},
		{"version", nil, "w8ro v0.0.0-dev\nrevision dev\n"}, {"help", nil, processHelp},
	}
	for _, c := range cases {
		t.Run(c.path, func(t *testing.T) {
			var out, errout bytes.Buffer
			if code := runCLIWorkFixture(t, c.path, c.values, &out, &errout); code != 0 || out.String() != c.want || errout.Len() != 0 {
				t.Fatalf("valid = %d/%q/%q want=%q", code, out.String(), errout.String(), c.want)
			}
			if c.want == "" {
				return
			} // serve has no success write; its stderr writer is covered by the usage matrix.
			for _, n := range []int{0, 5} {
				errout.Reset()
				w := &cliPartialWriter{limit: n}
				code := runCLIWorkFixture(t, c.path, c.values, w, &errout)
				wantErr := ""
				if c.path == "api-key create" {
					wantErr = "w8ro: api_key_output_failed: attempt_key_id=00000000000000000000000000000000\n"
				}
				if c.path == "api-key list" || c.path == "api-key delete" {
					wantErr = "w8ro: api_key_unavailable\n"
				}
				if code != 1 || w.String() != c.want[:n] || errout.String() != wantErr {
					t.Fatalf("writer failure = %d/%q/%q want stderr=%q", code, w.String(), errout.String(), wantErr)
				}
			}
		})
	}
}
func cliContractServiceSuffix() string {
	if runtime.GOOS == "linux" {
		return " enablement=enabled"
	}
	return ""
}
