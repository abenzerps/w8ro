//go:build darwin

package runtime

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

func TestPlistContractIsBoundedAndSecretFree(t *testing.T) {
	home := t.TempDir()
	binary := filepath.Join(home, ".local", "bin", "w8ro")
	value, err := buildPlist(binary)
	if err != nil {
		t.Fatalf("buildPlist() error = %v", err)
	}
	defer clear(value)
	if len(value) > maxPlistBytes {
		t.Fatalf("plist size = %d", len(value))
	}

	var keys []string
	var stringsFound []string
	trueCount := 0
	decoder := xml.NewDecoder(bytes.NewReader(value))
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("parse plist: %v", err)
		}
		start, ok := token.(xml.StartElement)
		if !ok {
			continue
		}
		switch start.Name.Local {
		case "key":
			var key string
			if err := decoder.DecodeElement(&key, &start); err != nil {
				t.Fatal(err)
			}
			keys = append(keys, key)
		case "string":
			var item string
			if err := decoder.DecodeElement(&item, &start); err != nil {
				t.Fatal(err)
			}
			stringsFound = append(stringsFound, item)
		case "true":
			trueCount++
		}
	}
	assertStrings(t, keys, []string{
		"Label", "Program", "ProgramArguments", "KeepAlive", "RunAtLoad",
	})
	assertStrings(t, stringsFound, []string{
		Label, binary, binary, "gateway", "serve", "--managed",
	})
	if trueCount != 2 {
		t.Fatalf("true element count = %d", trueCount)
	}
	assertNoSentinel(t, string(value))
	if strings.Contains(string(value), "EnvironmentVariables") ||
		strings.Contains(string(value), "StandardOutPath") ||
		strings.Contains(string(value), "StandardErrorPath") ||
		strings.Contains(string(value), "WorkingDirectory") {
		t.Fatal("plist contains an unaccepted key")
	}
}

func TestLifecycleCommandsAndIdempotency(t *testing.T) {
	adapter, command := newTestAdapter(t)
	ctx := context.Background()

	result, err := adapter.Install(ctx)
	assertResult(t, result, err, OutcomeInstalled)
	info, err := os.Lstat(adapter.plistPath)
	if err != nil {
		t.Fatal(err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Nlink != 1 || info.Mode().Perm() != 0o600 {
		t.Fatal("published plist does not have the canonical identity")
	}

	result, err = adapter.Install(ctx)
	assertResult(t, result, err, OutcomeAlreadyInstalled)
	result, err = adapter.Stop(ctx)
	assertResult(t, result, err, OutcomeStopped)
	result, err = adapter.Stop(ctx)
	assertResult(t, result, err, OutcomeAlreadyStopped)
	result, err = adapter.Start(ctx)
	assertResult(t, result, err, OutcomeStarted)
	result, err = adapter.Start(ctx)
	assertResult(t, result, err, OutcomeAlreadyRunning)
	result, err = adapter.Restart(ctx)
	assertResult(t, result, err, OutcomeRestarted)
	report, err := adapter.Status(ctx)
	if err != nil || report.Lifecycle != StatusInstalledLoadedRunning || report.Enablement != "" {
		t.Fatalf("Status() = %+v, %v", report, err)
	}
	result, err = adapter.Uninstall(ctx)
	assertResult(t, result, err, OutcomeUninstalled)
	result, err = adapter.Uninstall(ctx)
	assertResult(t, result, err, OutcomeAlreadyUninstalled)

	mutations := command.mutationCalls()
	assertArgumentLists(t, mutations, [][]string{
		{"bootstrap", adapter.domainTarget, adapter.plistPath},
		{"bootout", adapter.serviceTarget},
		{"bootstrap", adapter.domainTarget, adapter.plistPath},
		{"bootout", adapter.serviceTarget},
		{"bootstrap", adapter.domainTarget, adapter.plistPath},
		{"bootout", adapter.serviceTarget},
	})
}

func TestStatusFourStatesAndFailClosedOutput(t *testing.T) {
	tests := []struct {
		name     string
		plist    bool
		loaded   bool
		running  bool
		expected LifecycleStatus
	}{
		{"not installed", false, false, false, StatusNotInstalled},
		{"installed not loaded", true, false, false, StatusInstalledNotLoaded},
		{"loaded running", true, true, true, StatusInstalledLoadedRunning},
		{"loaded not running", true, true, false, StatusInstalledLoadedNotRunning},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			adapter, command := newTestAdapter(t)
			if test.plist {
				writeCanonicalPlist(t, adapter)
			}
			command.loaded = test.loaded
			command.running = test.running
			report, err := adapter.Status(context.Background())
			if err != nil || report.Lifecycle != test.expected || report.Enablement != "" {
				t.Fatalf("Status() = %+v, %v; want %q", report, err, test.expected)
			}
		})
	}

	t.Run("loaded without plist is conflict", func(t *testing.T) {
		adapter, command := newTestAdapter(t)
		command.loaded = true
		command.running = true
		_, err := adapter.Status(context.Background())
		assertErrorCode(t, err, CodeConflict)
	})

	t.Run("top-level state ignores nested states", func(t *testing.T) {
		adapter, command := newTestAdapter(t)
		writeCanonicalPlist(t, adapter)
		exit := 0
		command.printExit = &exit
		command.printOutput = []byte(
			"service = " + Label + "\n" +
				"\tstate = running\n" +
				"\tproperties = {\n" +
				"\t\tstate = active\n" +
				"\t\tstate = active\n" +
				"\t}\n",
		)
		report, err := adapter.Status(context.Background())
		if err != nil || report.Lifecycle != StatusInstalledLoadedRunning || report.Enablement != "" {
			t.Fatalf(
				"Status() = %+v, %v; want %q",
				report,
				err,
				StatusInstalledLoadedRunning,
			)
		}
	})

	for name, output := range map[string]string{
		"missing state":          "service = okay\n",
		"nested state only":      "\t\tstate = active\n",
		"duplicate top-level":    "\tstate = running\n\tstate = waiting\n",
		"unsafe top-level state": "\tstate = running; credential=sentinel\n",
	} {
		t.Run(name, func(t *testing.T) {
			adapter, command := newTestAdapter(t)
			writeCanonicalPlist(t, adapter)
			exit := 0
			command.printExit = &exit
			command.printOutput = []byte(output)
			_, err := adapter.Status(context.Background())
			assertErrorCode(t, err, CodeCommandFailed)
			assertNoSentinel(t, err.Error())
		})
	}

	t.Run("oversize output is rejected and cleared", func(t *testing.T) {
		adapter, command := newTestAdapter(t)
		writeCanonicalPlist(t, adapter)
		exit := 0
		output := bytes.Repeat([]byte{'s'}, maxCommandOutput+1)
		command.printExit = &exit
		command.printOutput = output
		_, err := adapter.Status(context.Background())
		assertErrorCode(t, err, CodeCommandFailed)
		for _, value := range output {
			if value != 0 {
				t.Fatal("rejected command output was not cleared")
			}
		}
	})

	t.Run("unknown exit fails closed", func(t *testing.T) {
		adapter, command := newTestAdapter(t)
		exit := 5
		command.printExit = &exit
		_, err := adapter.Status(context.Background())
		assertErrorCode(t, err, CodeCommandFailed)
	})
}

func TestInstallBootstrapFailureIsRetryable(t *testing.T) {
	adapter, command := newTestAdapter(t)
	command.failOnce["bootstrap"] = errors.New("sentinel_token_api_key")

	_, err := adapter.Install(context.Background())
	assertErrorCode(t, err, CodeCommandFailed)
	assertNoSentinel(t, err.Error())
	if _, statErr := os.Lstat(adapter.plistPath); statErr != nil {
		t.Fatalf("plist must remain for retry: %v", statErr)
	}

	result, err := adapter.Install(context.Background())
	assertResult(t, result, err, OutcomeInstalled)
	if countVerb(command.mutationCalls(), "bootstrap") != 2 {
		t.Fatalf("bootstrap calls = %v", command.mutationCalls())
	}
}

func TestInstallAtomicPublishSeams(t *testing.T) {
	t.Run("file sync failure leaves no target or temp", func(t *testing.T) {
		adapter, command := newTestAdapter(t)
		if err := os.Mkdir(adapter.launchAgentsPath, 0o700); err != nil {
			t.Fatal(err)
		}
		adapter.syncFile = func(*os.File) error { return errors.New("sentinel_sync") }
		_, err := adapter.Install(context.Background())
		assertErrorCode(t, err, CodeUnavailable)
		assertNoRuntimeArtifacts(t, adapter)
		if len(command.mutationCalls()) != 0 {
			t.Fatal("sync failure invoked launchctl")
		}
	})

	t.Run("link failure leaves no target or temp", func(t *testing.T) {
		adapter, command := newTestAdapter(t)
		if err := os.Mkdir(adapter.launchAgentsPath, 0o700); err != nil {
			t.Fatal(err)
		}
		adapter.link = func(string, string) error { return errors.New("sentinel_link") }
		_, err := adapter.Install(context.Background())
		assertErrorCode(t, err, CodeUnavailable)
		assertNoRuntimeArtifacts(t, adapter)
		if len(command.mutationCalls()) != 0 {
			t.Fatal("link failure invoked launchctl")
		}
	})

	t.Run("directory sync after publish is uncertain", func(t *testing.T) {
		adapter, command := newTestAdapter(t)
		if err := os.Mkdir(adapter.launchAgentsPath, 0o700); err != nil {
			t.Fatal(err)
		}
		adapter.syncDir = func(string) error { return errors.New("sentinel_dir_sync") }
		_, err := adapter.Install(context.Background())
		assertErrorCode(t, err, CodeUncertain)
		if _, statErr := os.Lstat(adapter.plistPath); statErr != nil {
			t.Fatalf("uncertain publish target missing: %v", statErr)
		}
		if len(command.mutationCalls()) != 0 {
			t.Fatal("uncertain publish invoked launchctl")
		}
	})

	t.Run("racing conflicting target fails closed", func(t *testing.T) {
		adapter, command := newTestAdapter(t)
		if err := os.Mkdir(adapter.launchAgentsPath, 0o700); err != nil {
			t.Fatal(err)
		}
		adapter.beforePublish = func() {
			if err := os.WriteFile(adapter.plistPath, []byte("race"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		_, err := adapter.Install(context.Background())
		assertErrorCode(t, err, CodeConflict)
		if len(command.mutationCalls()) != 0 {
			t.Fatal("conflicting race invoked launchctl")
		}
	})
}

func TestPostCommandStateMismatchIsUncertain(t *testing.T) {
	adapter, command := newTestAdapter(t)
	writeCanonicalPlist(t, adapter)
	command.ignoreMutation = "bootstrap"
	_, err := adapter.Start(context.Background())
	assertErrorCode(t, err, CodeUncertain)
}

func TestRequireStatusBoundedConvergence(t *testing.T) {
	t.Run("running becomes observable", func(t *testing.T) {
		adapter, command := newTestAdapter(t)
		writeCanonicalPlist(t, adapter)
		command.loaded = true
		command.running = false
		command.onStatusWait = func(command *fakeCommand) error {
			command.running = true
			return nil
		}

		if err := adapter.requireStatus(
			context.Background(),
			StatusInstalledLoadedRunning,
		); err != nil {
			t.Fatalf("requireStatus() error = %v", err)
		}
		assertStatusWaits(t, command, 1)
	})

	t.Run("unloaded becomes observable", func(t *testing.T) {
		adapter, command := newTestAdapter(t)
		writeCanonicalPlist(t, adapter)
		command.loaded = true
		command.running = true
		command.onStatusWait = func(command *fakeCommand) error {
			command.loaded = false
			command.running = false
			return nil
		}

		if err := adapter.requireStatus(
			context.Background(),
			StatusInstalledNotLoaded,
		); err != nil {
			t.Fatalf("requireStatus() error = %v", err)
		}
		assertStatusWaits(t, command, 1)
	})

	t.Run("deadline remains uncertain", func(t *testing.T) {
		adapter, command := newTestAdapter(t)
		writeCanonicalPlist(t, adapter)
		command.loaded = true
		command.onStatusWait = func(*fakeCommand) error {
			return context.DeadlineExceeded
		}

		err := adapter.requireStatus(
			context.Background(),
			StatusInstalledLoadedRunning,
		)
		assertErrorCode(t, err, CodeUncertain)
		assertStatusWaits(t, command, 1)
	})

	t.Run("transient malformed output retries and succeeds", func(t *testing.T) {
		adapter, command := newTestAdapter(t)
		writeCanonicalPlist(t, adapter)
		command.loaded = true
		command.running = true
		command.printResults = []CommandResult{{Output: []byte("\tstate = running!\n")}}
		command.onStatusWait = func(*fakeCommand) error { return nil }

		if err := adapter.requireStatus(
			context.Background(),
			StatusInstalledLoadedRunning,
		); err != nil {
			t.Fatalf("requireStatus() error = %v", err)
		}
		assertStatusWaits(t, command, 1)
	})

	t.Run("persistent malformed output retries until deadline", func(t *testing.T) {
		adapter, command := newTestAdapter(t)
		writeCanonicalPlist(t, adapter)
		exit := 0
		command.printExit = &exit
		command.printOutput = []byte("\tstate = running!\n")
		command.onStatusWait = func(*fakeCommand) error {
			return context.DeadlineExceeded
		}

		err := adapter.requireStatus(
			context.Background(),
			StatusInstalledLoadedRunning,
		)
		assertErrorCode(t, err, CodeUncertain)
		assertStatusWaits(t, command, 1)
	})

	t.Run("unexpected terminal state fails without retry", func(t *testing.T) {
		adapter, command := newTestAdapter(t)

		err := adapter.requireStatus(
			context.Background(),
			StatusInstalledLoadedRunning,
		)
		assertErrorCode(t, err, CodeUncertain)
		assertStatusWaits(t, command, 0)
	})
}

func TestStopRetriesClosedTransientStatusReadClasses(t *testing.T) {
	tests := []struct {
		name   string
		inject func(*fakeCommand)
	}{
		{
			name: "launchctl print execution failure",
			inject: func(command *fakeCommand) {
				command.failOnce["print"] = errors.New("sentinel command execution")
			},
		},
		{
			name: "unexpected launchctl print exit",
			inject: func(command *fakeCommand) {
				command.printResults = []CommandResult{{ExitCode: 5}}
			},
		},
		{
			name: "missing launchctl state",
			inject: func(command *fakeCommand) {
				command.printResults = []CommandResult{{Output: []byte("service = present\n")}}
			},
		},
		{
			name: "malformed launchctl state",
			inject: func(command *fakeCommand) {
				command.printResults = []CommandResult{{Output: []byte("\tstate = running!\n")}}
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			adapter, command := newTestAdapter(t)
			writeCanonicalPlist(t, adapter)
			command.loaded = true
			command.running = true
			command.onStatusWait = func(*fakeCommand) error { return nil }
			test.inject(command)

			result, err := adapter.Stop(context.Background())
			assertResult(t, result, err, OutcomeStopped)
			assertStatusWaits(t, command, 1)
			if countVerb(command.mutationCalls(), "bootout") != 1 {
				t.Fatalf("Stop() mutations = %v", command.mutationCalls())
			}
		})
	}
}

func TestStopPersistentTransientStatusReadEndsUncertainWithoutWallClockWait(t *testing.T) {
	adapter, command := newTestAdapter(t)
	writeCanonicalPlist(t, adapter)
	command.loaded = true
	command.running = true
	command.runError = errors.New("sentinel persistent command failure")
	command.onStatusWait = func(command *fakeCommand) error {
		if command.statusWaits == 1 {
			return nil
		}
		return context.DeadlineExceeded
	}

	_, err := adapter.Stop(context.Background())
	assertErrorCode(t, err, CodeUncertain)
	assertStatusWaits(t, command, 2)
	if len(command.mutationCalls()) != 0 {
		t.Fatalf("persistent transient status read mutated service: %v", command.mutationCalls())
	}
}

func TestStopRetriesTransientStatusReadAfterBootout(t *testing.T) {
	adapter, command := newTestAdapter(t)
	writeCanonicalPlist(t, adapter)
	command.loaded = true
	command.running = true
	command.printResults = []CommandResult{
		{Output: []byte("\tstate = running\n")},
		{ExitCode: 5},
	}
	command.onStatusWait = func(*fakeCommand) error { return nil }

	result, err := adapter.Stop(context.Background())
	assertResult(t, result, err, OutcomeStopped)
	assertStatusWaits(t, command, 1)
	if countVerb(command.mutationCalls(), "bootout") != 1 {
		t.Fatalf("Stop() mutations = %v", command.mutationCalls())
	}
}

func TestStopPersistentTransientStatusReadAfterBootoutEndsUncertain(t *testing.T) {
	adapter, command := newTestAdapter(t)
	writeCanonicalPlist(t, adapter)
	command.loaded = true
	command.running = true
	command.printResults = []CommandResult{
		{Output: []byte("\tstate = running\n")},
		{Output: []byte("service = present\n")},
		{Output: []byte("service = still-present\n")},
	}
	command.onStatusWait = func(command *fakeCommand) error {
		if command.statusWaits == 1 {
			return nil
		}
		return context.DeadlineExceeded
	}

	_, err := adapter.Stop(context.Background())
	assertErrorCode(t, err, CodeUncertain)
	assertStatusWaits(t, command, 2)
	if countVerb(command.mutationCalls(), "bootout") != 1 {
		t.Fatalf("Stop() mutations = %v", command.mutationCalls())
	}
}

func TestStopTerminalStatusClassesFailImmediately(t *testing.T) {
	t.Run("plist inspection failure", func(t *testing.T) {
		adapter, command := newTestAdapter(t)
		if err := os.Mkdir(adapter.launchAgentsPath, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(adapter.plistPath, []byte("conflict"), 0o600); err != nil {
			t.Fatal(err)
		}

		_, err := adapter.Stop(context.Background())
		assertErrorCode(t, err, CodeConflict)
		assertStatusWaits(t, command, 0)
		if len(command.callsCopy()) != 0 {
			t.Fatalf("plist failure invoked launchctl: %v", command.callsCopy())
		}
	})

	t.Run("loaded service without plist", func(t *testing.T) {
		adapter, command := newTestAdapter(t)
		command.loaded = true
		command.running = true

		_, err := adapter.Stop(context.Background())
		assertErrorCode(t, err, CodeConflict)
		assertStatusWaits(t, command, 0)
		if len(command.mutationCalls()) != 0 {
			t.Fatalf("conflicting status mutated service: %v", command.mutationCalls())
		}
	})

	t.Run("canceled context", func(t *testing.T) {
		adapter, command := newTestAdapter(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		_, err := adapter.Stop(ctx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Stop() error = %v; want context.Canceled", err)
		}
		assertStatusWaits(t, command, 0)
		if len(command.callsCopy()) != 0 {
			t.Fatalf("canceled Stop() invoked launchctl: %v", command.callsCopy())
		}
	})

	t.Run("command context cancellation", func(t *testing.T) {
		adapter, command := newTestAdapter(t)
		writeCanonicalPlist(t, adapter)
		command.loaded = true
		command.running = true
		command.runError = context.Canceled

		_, err := adapter.Stop(context.Background())
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Stop() error = %v; want context.Canceled", err)
		}
		assertStatusWaits(t, command, 0)
		if len(command.mutationCalls()) != 0 {
			t.Fatalf("command cancellation mutated service: %v", command.mutationCalls())
		}
	})

	t.Run("status cannot converge", func(t *testing.T) {
		adapter, command := newTestAdapter(t)
		writeCanonicalPlist(t, adapter)
		command.loaded = true
		command.running = true
		command.onMutation = func(verb string) {
			if verb == "bootout" {
				if err := os.Remove(adapter.plistPath); err != nil {
					t.Fatal(err)
				}
			}
		}

		_, err := adapter.Stop(context.Background())
		assertErrorCode(t, err, CodeUncertain)
		assertStatusWaits(t, command, 0)
		if countVerb(command.mutationCalls(), "bootout") != 1 {
			t.Fatalf("non-converging Stop() mutations = %v", command.mutationCalls())
		}
	})
}

func TestStopConvergenceDeadlineExceedsManagedShutdownBudget(t *testing.T) {
	serverSource, err := os.ReadFile(filepath.Join("..", "gateway", "server.go"))
	if err != nil {
		t.Fatalf("read managed gateway shutdown budget: %v", err)
	}
	const shutdownDeclaration = "const defaultShutdownTimeout = 5 * time.Second"
	if !bytes.Contains(serverSource, []byte(shutdownDeclaration)) {
		t.Fatalf("managed gateway shutdown budget declaration changed")
	}
	const managedProcessShutdownBudget = 5 * time.Second
	if stopStatusConvergenceDeadline <= managedProcessShutdownBudget {
		t.Fatalf(
			"stop convergence deadline = %v; must exceed managed shutdown budget %v",
			stopStatusConvergenceDeadline,
			managedProcessShutdownBudget,
		)
	}
	if statusConvergenceDeadline != managedProcessShutdownBudget {
		t.Fatalf(
			"non-stop convergence deadline = %v; want unchanged %v",
			statusConvergenceDeadline,
			managedProcessShutdownBudget,
		)
	}
}

func TestStartFromLoadedNotRunningUsesBootoutBootstrap(t *testing.T) {
	adapter, command := newTestAdapter(t)
	writeCanonicalPlist(t, adapter)
	command.loaded = true
	command.running = false

	result, err := adapter.Start(context.Background())
	assertResult(t, result, err, OutcomeStarted)
	assertArgumentLists(t, command.mutationCalls(), [][]string{
		{"bootout", adapter.serviceTarget},
		{"bootstrap", adapter.domainTarget, adapter.plistPath},
	})
}

func TestStartRestartInitialStatusReadDispositions(t *testing.T) {
	for _, action := range []string{"start", "restart"} {
		for _, kind := range []string{"execution", "exit", "missing state", "malformed state", "persistent transient", "terminal conflict", "command cancellation", "parent cancellation"} {
			t.Run(action+"/"+kind, func(t *testing.T) {
				adapter, command := newTestAdapter(t)
				writeCanonicalPlist(t, adapter)
				command.loaded = true
				command.running = action == "restart"
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				command.onStatusWait = func(*fakeCommand) error { return nil }
				switch kind {
				case "execution":
					command.failOnce["print"] = errors.New("sentinel initial print")
				case "exit":
					command.printResults = []CommandResult{{ExitCode: 5}}
				case "missing state":
					command.printResults = []CommandResult{{Output: []byte("service = present\n")}}
				case "malformed state":
					command.printResults = []CommandResult{{Output: []byte("\tstate = running!\n")}}
				case "persistent transient", "parent cancellation":
					command.runError = errors.New("sentinel persistent print")
					command.onStatusWait = func(*fakeCommand) error {
						if kind == "parent cancellation" {
							cancel()
							return ctx.Err()
						}
						return context.DeadlineExceeded
					}
				case "terminal conflict":
					if err := os.Remove(adapter.plistPath); err != nil {
						t.Fatal(err)
					}
				case "command cancellation":
					command.runError = context.Canceled
				}
				operation := adapter.Start
				want := OutcomeStarted
				if action == "restart" {
					operation, want = adapter.Restart, OutcomeRestarted
				}
				result, err := operation(ctx)
				switch kind {
				case "terminal conflict":
					assertErrorCode(t, err, CodeConflict)
					assertStatusWaits(t, command, 0)
				case "command cancellation", "parent cancellation":
					if !errors.Is(err, context.Canceled) {
						t.Fatalf("cancellation cause = %v", err)
					}
					waits := 0
					if kind == "parent cancellation" {
						waits = 1
					}
					assertStatusWaits(t, command, waits)
				case "persistent transient":
					assertErrorCode(t, err, CodeUncertain)
					assertStatusWaits(t, command, 1)
				default:
					assertResult(t, result, err, want)
					assertStatusWaits(t, command, 1)
					return
				}
				if result != (Result{}) || len(command.mutationCalls()) != 0 {
					t.Fatalf("failed initial observation mutated service: %+v, %v", result, command.mutationCalls())
				}
			})
		}
	}
}

func TestStartRestartExactLaunchctlSequences(t *testing.T) {
	for _, action := range []string{"start", "restart"} {
		for _, initial := range []LifecycleStatus{
			StatusNotInstalled,
			StatusInstalledNotLoaded,
			StatusInstalledLoadedNotRunning,
			StatusInstalledLoadedRunning,
		} {
			t.Run(action+"/"+string(initial), func(t *testing.T) {
				adapter, command := newTestAdapter(t)
				if initial != StatusNotInstalled {
					writeCanonicalPlist(t, adapter)
				}
				command.loaded = initial == StatusInstalledLoadedNotRunning || initial == StatusInstalledLoadedRunning
				command.running = initial == StatusInstalledLoadedRunning
				operation := adapter.Start
				outcome := OutcomeStarted
				if action == "restart" {
					operation, outcome = adapter.Restart, OutcomeRestarted
				}
				printCall := []string{"print", adapter.serviceTarget}
				expected := [][]string{printCall}
				if initial != StatusNotInstalled {
					if action == "start" && initial == StatusInstalledLoadedRunning {
						outcome = OutcomeAlreadyRunning
					} else {
						if command.loaded {
							expected = append(expected, []string{"bootout", adapter.serviceTarget}, printCall)
						}
						expected = append(expected, []string{"bootstrap", adapter.domainTarget, adapter.plistPath}, printCall)
					}
				}
				result, err := operation(context.Background())
				if initial == StatusNotInstalled {
					assertErrorCode(t, err, CodeUnavailable)
					if result != (Result{}) {
						t.Fatalf("failed operation returned outcome: %+v", result)
					}
				} else {
					assertResult(t, result, err, outcome)
				}
				assertArgumentLists(t, command.callsCopy(), expected)
				assertStatusWaits(t, command, 0)
				if countVerb(command.callsCopy(), "kickstart") != 0 {
					t.Fatal("operation used kickstart")
				}
			})
		}
	}
}

func TestStartRestartReloadFailuresStayClosed(t *testing.T) {
	tests := []struct {
		name        string
		inject      func(*testing.T, *Adapter, *fakeCommand)
		code        Code
		verbs       []string
		statusWaits int
	}{
		{
			name: "bootout execution failure",
			inject: func(_ *testing.T, _ *Adapter, command *fakeCommand) {
				command.failOnce["bootout"] = errors.New("sentinel bootout failure")
			},
			code: CodeCommandFailed, verbs: []string{"print", "bootout"},
		},
		{
			name: "bootout nonzero exit",
			inject: func(_ *testing.T, _ *Adapter, command *fakeCommand) {
				command.mutationExits = map[string]int{"bootout": 5}
			},
			code: CodeCommandFailed, verbs: []string{"print", "bootout"},
		},
		{
			name: "bootout does not unload",
			inject: func(_ *testing.T, _ *Adapter, command *fakeCommand) {
				command.ignoreMutation = "bootout"
			},
			code: CodeUncertain, verbs: []string{"print", "bootout", "print"}, statusWaits: 1,
		},
		{
			name: "intermediate status read never converges",
			inject: func(_ *testing.T, _ *Adapter, command *fakeCommand) {
				command.onMutation = func(verb string) {
					if verb == "bootout" {
						exit := 5
						command.printExit = &exit
					}
				}
			},
			code: CodeUncertain, verbs: []string{"print", "bootout", "print"}, statusWaits: 1,
		},
		{
			name: "intermediate terminal state",
			inject: func(t *testing.T, adapter *Adapter, command *fakeCommand) {
				command.onMutation = func(verb string) {
					if verb == "bootout" {
						if err := os.Remove(adapter.plistPath); err != nil {
							t.Fatal(err)
						}
					}
				}
			},
			code: CodeUncertain, verbs: []string{"print", "bootout", "print"},
		},
		{
			name: "bootstrap execution failure",
			inject: func(_ *testing.T, _ *Adapter, command *fakeCommand) {
				command.failOnce["bootstrap"] = errors.New("sentinel bootstrap failure")
			},
			code: CodeCommandFailed, verbs: []string{"print", "bootout", "print", "bootstrap"},
		},
		{
			name: "bootstrap nonzero exit",
			inject: func(_ *testing.T, _ *Adapter, command *fakeCommand) {
				command.mutationExits = map[string]int{"bootstrap": 5}
			},
			code: CodeCommandFailed, verbs: []string{"print", "bootout", "print", "bootstrap"},
		},
		{
			name: "bootstrap does not start",
			inject: func(_ *testing.T, _ *Adapter, command *fakeCommand) {
				command.ignoreMutation = "bootstrap"
			},
			code: CodeUncertain, verbs: []string{"print", "bootout", "print", "bootstrap", "print"}, statusWaits: 1,
		},
		{
			name: "final status malformed",
			inject: func(_ *testing.T, _ *Adapter, command *fakeCommand) {
				command.onMutation = func(verb string) {
					if verb == "bootstrap" {
						command.printResults = []CommandResult{{Output: []byte("\tstate = running!\n")}}
					}
				}
			},
			code: CodeUncertain, verbs: []string{"print", "bootout", "print", "bootstrap", "print"}, statusWaits: 1,
		},
	}
	for _, action := range []string{"start", "restart"} {
		for _, test := range tests {
			t.Run(action+"/"+test.name, func(t *testing.T) {
				adapter, command := newTestAdapter(t)
				writeCanonicalPlist(t, adapter)
				command.loaded = true
				command.running = action == "restart"
				test.inject(t, adapter, command)
				operation := adapter.Start
				if action == "restart" {
					operation = adapter.Restart
				}
				result, err := operation(context.Background())
				assertErrorCode(t, err, test.code)
				assertNoSentinel(t, err.Error())
				if result != (Result{}) {
					t.Fatalf("failed operation returned outcome: %+v", result)
				}
				expected := make([][]string, 0, len(test.verbs))
				for _, verb := range test.verbs {
					arguments := []string{verb, adapter.serviceTarget}
					if verb == "bootstrap" {
						arguments = []string{verb, adapter.domainTarget, adapter.plistPath}
					}
					expected = append(expected, arguments)
				}
				assertArgumentLists(t, command.callsCopy(), expected)
				assertStatusWaits(t, command, test.statusWaits)
			})
		}
	}
}

func TestStartRestartWaitForUnloadBeforeBootstrap(t *testing.T) {
	for _, action := range []string{"start", "restart"} {
		t.Run(action, func(t *testing.T) {
			adapter, command := newTestAdapter(t)
			writeCanonicalPlist(t, adapter)
			command.loaded = true
			command.running = action == "restart"
			command.ignoreMutation = "bootout"
			command.onStatusWait = func(command *fakeCommand) error {
				command.loaded, command.running = false, false
				return nil
			}
			// An initial transient print after bootout must be retried, then the
			// still-loaded state must converge before bootstrap is allowed.
			command.onMutation = func(verb string) {
				if verb == "bootout" {
					command.printResults = []CommandResult{
						{ExitCode: 5},
						{Output: []byte("\tstate = waiting\n")},
					}
				}
			}
			operation, outcome := adapter.Start, OutcomeStarted
			if action == "restart" {
				operation, outcome = adapter.Restart, OutcomeRestarted
			}
			result, err := operation(context.Background())
			assertResult(t, result, err, outcome)
			printCall := []string{"print", adapter.serviceTarget}
			assertArgumentLists(t, command.callsCopy(), [][]string{
				printCall,
				{"bootout", adapter.serviceTarget},
				printCall, printCall, printCall,
				{"bootstrap", adapter.domainTarget, adapter.plistPath},
				printCall,
			})
			assertStatusWaits(t, command, 2)
		})
	}
}

func TestStartRestartParentContextEndsDuringUnload(t *testing.T) {
	for _, action := range []string{"start", "restart"} {
		for _, expectedErr := range []error{context.Canceled, context.DeadlineExceeded} {
			t.Run(action+"/"+expectedErr.Error(), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					adapter, command := newTestAdapter(t)
					writeCanonicalPlist(t, adapter)
					command.loaded = true
					command.running = action == "restart"
					command.ignoreMutation = "bootout"
					var ctx context.Context
					var cancel context.CancelFunc
					if expectedErr == context.DeadlineExceeded {
						ctx, cancel = context.WithTimeout(context.Background(), time.Second)
					} else {
						ctx, cancel = context.WithCancel(context.Background())
					}
					defer cancel()
					command.onStatusWait = func(*fakeCommand) error {
						if err := ctx.Err(); err != nil {
							t.Fatalf("parent ended before unload wait: %v", err)
						}
						if expectedErr == context.DeadlineExceeded {
							// synctest advances virtual time; no wall-clock wait.
							time.Sleep(time.Second)
							synctest.Wait()
						} else {
							cancel()
						}
						return ctx.Err()
					}
					operation := adapter.Start
					if action == "restart" {
						operation = adapter.Restart
					}
					result, err := operation(ctx)
					if err != expectedErr || result != (Result{}) {
						t.Fatalf("operation = %+v, %v; want zero Result, %v", result, err, expectedErr)
					}
					assertArgumentLists(t, command.callsCopy(), [][]string{
						{"print", adapter.serviceTarget},
						{"bootout", adapter.serviceTarget},
						{"print", adapter.serviceTarget},
					})
					assertStatusWaits(t, command, 1)
				})
			})
		}
	}
}

func TestUninstallOrdersBootoutBeforeRemovalAndRetries(t *testing.T) {
	t.Run("bootout failure preserves plist", func(t *testing.T) {
		adapter, command := newTestAdapter(t)
		result, err := adapter.Install(context.Background())
		assertResult(t, result, err, OutcomeInstalled)
		command.failOnce["bootout"] = errors.New("sentinel_platform_key")
		_, err = adapter.Uninstall(context.Background())
		assertErrorCode(t, err, CodeCommandFailed)
		assertNoSentinel(t, err.Error())
		if _, statErr := os.Lstat(adapter.plistPath); statErr != nil {
			t.Fatalf("bootout failure removed plist: %v", statErr)
		}
		result, err = adapter.Uninstall(context.Background())
		assertResult(t, result, err, OutcomeUninstalled)
	})

	t.Run("remove follows verified bootout", func(t *testing.T) {
		adapter, command := newTestAdapter(t)
		result, err := adapter.Install(context.Background())
		assertResult(t, result, err, OutcomeInstalled)
		var events []string
		command.onMutation = func(verb string) {
			if verb == "bootout" {
				events = append(events, verb)
			}
		}
		adapter.remove = func(path string) error {
			if path == adapter.plistPath {
				events = append(events, "remove")
			}
			return os.Remove(path)
		}
		result, err = adapter.Uninstall(context.Background())
		assertResult(t, result, err, OutcomeUninstalled)
		assertStrings(t, events, []string{"bootout", "remove"})
	})

	t.Run("remove failure is retryable without second bootout", func(t *testing.T) {
		adapter, command := newTestAdapter(t)
		result, err := adapter.Install(context.Background())
		assertResult(t, result, err, OutcomeInstalled)
		adapter.remove = func(path string) error {
			if path == adapter.plistPath {
				return errors.New("sentinel_remove")
			}
			return os.Remove(path)
		}
		_, err = adapter.Uninstall(context.Background())
		assertErrorCode(t, err, CodeUnavailable)
		if _, statErr := os.Lstat(adapter.plistPath); statErr != nil {
			t.Fatalf("remove failure did not preserve plist: %v", statErr)
		}
		adapter.remove = os.Remove
		result, err = adapter.Uninstall(context.Background())
		assertResult(t, result, err, OutcomeUninstalled)
		if countVerb(command.mutationCalls(), "bootout") != 1 {
			t.Fatalf("bootout repeated after verified unload: %v", command.mutationCalls())
		}
	})

	t.Run("identity change before removal is conflict", func(t *testing.T) {
		adapter, command := newTestAdapter(t)
		result, err := adapter.Install(context.Background())
		assertResult(t, result, err, OutcomeInstalled)
		adapter.beforeRemove = func() {
			if err := os.Remove(adapter.plistPath); err != nil {
				t.Fatal(err)
			}
			value, buildErr := buildPlist(adapter.binaryPath)
			if buildErr != nil {
				t.Fatal(buildErr)
			}
			defer clear(value)
			if writeErr := os.WriteFile(adapter.plistPath, value, 0o600); writeErr != nil {
				t.Fatal(writeErr)
			}
		}
		_, err = adapter.Uninstall(context.Background())
		assertErrorCode(t, err, CodeConflict)
		if _, statErr := os.Lstat(adapter.plistPath); statErr != nil {
			t.Fatalf("replacement plist removed: %v", statErr)
		}
		if countVerb(command.mutationCalls(), "bootout") != 1 {
			t.Fatalf("unexpected bootout count: %v", command.mutationCalls())
		}
	})
}

func TestInstallRejectsUnsafePaths(t *testing.T) {
	tests := []struct {
		name  string
		setup func(*testing.T, *Adapter)
		code  Code
	}{
		{
			name: "missing binary",
			setup: func(t *testing.T, adapter *Adapter) {
				t.Helper()
				if err := os.Remove(adapter.binaryPath); err != nil {
					t.Fatal(err)
				}
			},
			code: CodeUnavailable,
		},
		{
			name: "binary symlink",
			setup: func(t *testing.T, adapter *Adapter) {
				t.Helper()
				if err := os.Remove(adapter.binaryPath); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("/bin/echo", adapter.binaryPath); err != nil {
					t.Fatal(err)
				}
			},
			code: CodeConflict,
		},
		{
			name: "binary is writable by others",
			setup: func(t *testing.T, adapter *Adapter) {
				t.Helper()
				if err := os.Chmod(adapter.binaryPath, 0o777); err != nil {
					t.Fatal(err)
				}
			},
			code: CodeConflict,
		},
		{
			name: "binary hard link",
			setup: func(t *testing.T, adapter *Adapter) {
				t.Helper()
				if err := os.Link(adapter.binaryPath, adapter.binaryPath+".other"); err != nil {
					t.Fatal(err)
				}
			},
			code: CodeConflict,
		},
		{
			name: "wrong expected owner",
			setup: func(_ *testing.T, adapter *Adapter) {
				adapter.uid++
				adapter.domainTarget = fmt.Sprintf("gui/%d", adapter.uid)
				adapter.serviceTarget = adapter.domainTarget + "/" + Label
			},
			code: CodeConflict,
		},
		{
			name: "unsafe LaunchAgents group-writable mode",
			setup: func(t *testing.T, adapter *Adapter) {
				t.Helper()
				if err := os.Mkdir(adapter.launchAgentsPath, 0o775); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(adapter.launchAgentsPath, 0o775); err != nil {
					t.Fatal(err)
				}
			},
			code: CodeConflict,
		},
		{
			name: "unsafe LaunchAgents world-writable mode",
			setup: func(t *testing.T, adapter *Adapter) {
				t.Helper()
				if err := os.Mkdir(adapter.launchAgentsPath, 0o777); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(adapter.launchAgentsPath, 0o777); err != nil {
					t.Fatal(err)
				}
			},
			code: CodeConflict,
		},
		{
			name: "conflicting plist",
			setup: func(t *testing.T, adapter *Adapter) {
				t.Helper()
				if err := os.Mkdir(adapter.launchAgentsPath, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(adapter.plistPath, []byte("conflict"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			code: CodeConflict,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			adapter, command := newTestAdapter(t)
			test.setup(t, adapter)
			_, err := adapter.Install(context.Background())
			assertErrorCode(t, err, test.code)
			if len(command.mutationCalls()) != 0 {
				t.Fatalf("unsafe install invoked launchctl: %v", command.mutationCalls())
			}
		})
	}
}

func TestRuntimeDoesNotTouchStateCatalogOrHermes(t *testing.T) {
	adapter, _ := newTestAdapter(t)
	sentinels := map[string][]byte{
		filepath.Join(adapter.home, ".w8ro", "state.json"):         []byte("sentinel_account_id_state"),
		filepath.Join(adapter.home, ".w8ro", "catalog.json"):       []byte("sentinel_catalog"),
		filepath.Join(adapter.home, ".hermes", "config.yaml"):      []byte("api_key: sentinel_fixture_key"),
		filepath.Join(adapter.home, ".hermes", "auxiliary.marker"): []byte("sentinel_auxiliary"),
	}
	for path, value := range sentinels {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, value, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	before := snapshotFiles(t, sentinels)
	result, err := adapter.Install(context.Background())
	assertResult(t, result, err, OutcomeInstalled)
	result, err = adapter.Uninstall(context.Background())
	assertResult(t, result, err, OutcomeUninstalled)
	after := snapshotFiles(t, sentinels)
	for path := range sentinels {
		if before[path] != after[path] {
			t.Fatalf("unrelated file changed: %s", filepath.Base(path))
		}
	}
}

func TestConcurrentInstallSerializesOneBootstrap(t *testing.T) {
	adapter, command := newTestAdapter(t)
	const callers = 12
	results := make(chan Result, callers)
	failures := make(chan error, callers)
	var wait sync.WaitGroup
	for index := 0; index < callers; index++ {
		wait.Add(1)
		go func() {
			defer wait.Done()
			result, err := adapter.Install(context.Background())
			results <- result
			failures <- err
		}()
	}
	wait.Wait()
	close(results)
	close(failures)
	for err := range failures {
		if err != nil {
			t.Fatalf("concurrent Install() error = %v", err)
		}
	}
	installed := 0
	already := 0
	for result := range results {
		switch result.Outcome {
		case OutcomeInstalled:
			installed++
		case OutcomeAlreadyInstalled:
			already++
		default:
			t.Fatalf("unexpected outcome = %q", result.Outcome)
		}
	}
	if installed != 1 || already != callers-1 {
		t.Fatalf("outcomes installed=%d already=%d", installed, already)
	}
	if countVerb(command.mutationCalls(), "bootstrap") != 1 {
		t.Fatalf("bootstrap was not serialized: %v", command.mutationCalls())
	}
}

func TestCancellationAndSafeErrors(t *testing.T) {
	adapter, command := newTestAdapter(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := adapter.Install(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Install() error = %v", err)
	}
	if len(command.callsCopy()) != 0 {
		t.Fatal("canceled operation invoked launchctl")
	}

	writeCanonicalPlist(t, adapter)
	command.runError = errors.New("sentinel_credential_account_id")
	_, err = adapter.Status(context.Background())
	assertErrorCode(t, err, CodeCommandFailed)
	assertNoSentinel(t, err.Error())
}

func TestRealInstalledLaunchAgentSurfaceReadOnly(t *testing.T) {
	if goruntime.GOOS != "darwin" {
		t.Skip("macOS-only verification")
	}
	var checkRealSurface bool
	var launchAgentsPath string
	verifyReal := os.Getenv("W8RO_VERIFY_REAL_LAUNCHAGENTS") == "1"
	if home, err := os.UserHomeDir(); err == nil {
		launchAgentsPath = filepath.Join(home, "Library", "LaunchAgents")
		if verifyReal {
			checkRealSurface = true
		} else if _, err := os.Lstat(filepath.Join(launchAgentsPath, Label+".plist")); err == nil {
			checkRealSurface = true
		}
	} else if verifyReal {
		t.Skip("user home unavailable")
	}
	if checkRealSurface {
		info, err := os.Lstat(launchAgentsPath)
		if errors.Is(err, os.ErrNotExist) {
			t.Skip("user LaunchAgents directory is absent")
		}
		if err != nil {
			t.Fatalf("stat user LaunchAgents: %v", err)
		}
		if err := validateOwnedDirectory(info, os.Getuid(), false); err != nil {
			t.Fatal("real user LaunchAgents directory is outside the supported surface")
		}
	} else {
		for _, mode := range []os.FileMode{0o700, 0o750, 0o755} {
			synthetic := filepath.Join(t.TempDir(), "LaunchAgents")
			if err := os.Mkdir(synthetic, mode); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(synthetic, mode); err != nil {
				t.Fatal(err)
			}
			info, err := os.Lstat(synthetic)
			if err != nil {
				t.Fatal(err)
			}
			if err := validateOwnedDirectory(info, os.Getuid(), false); err != nil {
				t.Fatalf("synthetic LaunchAgents %#o directory rejected: %v", mode, err)
			}
		}
		for _, mode := range []os.FileMode{0o775, 0o777} {
			synthetic := filepath.Join(t.TempDir(), "LaunchAgents")
			if err := os.Mkdir(synthetic, mode); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(synthetic, mode); err != nil {
				t.Fatal(err)
			}
			info, err := os.Lstat(synthetic)
			if err != nil {
				t.Fatal(err)
			}
			if err := validateOwnedDirectory(info, os.Getuid(), false); !errors.Is(err, runtimeError(CodeConflict)) {
				t.Fatalf("synthetic LaunchAgents %#o error = %v; want conflict", mode, err)
			}
		}
	}
	launchctlInfo, err := os.Lstat(LaunchctlPath)
	if err != nil || !launchctlInfo.Mode().IsRegular() {
		t.Skip("launchctl unavailable")
	}

	target := fmt.Sprintf("gui/%d/%s.read-only-nonexistent", os.Getuid(), Label)
	result, err := NewExecCommandPort().Run(
		context.Background(),
		[]string{"print", target},
	)
	if err != nil {
		t.Fatalf("read-only launchctl print failed: %v", err)
	}
	defer result.dispose()
	if result.ExitCode != notLoadedExitCode {
		t.Fatalf("nonexistent launchctl print exit = %d", result.ExitCode)
	}
}

type fakeCommand struct {
	mu             sync.Mutex
	loaded         bool
	running        bool
	calls          [][]string
	failOnce       map[string]error
	mutationExits  map[string]int
	runError       error
	printExit      *int
	printOutput    []byte
	printResults   []CommandResult
	onMutation     func(string)
	ignoreMutation string
	onStatusWait   func(*fakeCommand) error
	statusWaits    int
}

func (command *fakeCommand) Run(ctx context.Context, arguments []string) (CommandResult, error) {
	command.mu.Lock()
	defer command.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return CommandResult{}, err
	}
	copied := append([]string(nil), arguments...)
	command.calls = append(command.calls, copied)
	if command.runError != nil {
		return CommandResult{}, command.runError
	}
	if len(arguments) == 0 {
		return CommandResult{}, errors.New("empty command")
	}
	verb := arguments[0]
	if err := command.failOnce[verb]; err != nil {
		delete(command.failOnce, verb)
		if command.onMutation != nil {
			command.onMutation(verb)
		}
		return CommandResult{}, err
	}
	if verb == "print" {
		if len(command.printResults) > 0 {
			result := command.printResults[0]
			command.printResults = command.printResults[1:]
			return result, nil
		}
		if command.printExit != nil {
			return CommandResult{
				ExitCode: *command.printExit,
				Output:   command.printOutput,
			}, nil
		}
		if !command.loaded {
			return CommandResult{ExitCode: notLoadedExitCode}, nil
		}
		state := "waiting"
		if command.running {
			state = "running"
		}
		return CommandResult{Output: []byte("\tstate = " + state + "\n")}, nil
	}
	if command.onMutation != nil {
		command.onMutation(verb)
	}
	if exit := command.mutationExits[verb]; exit != 0 {
		return CommandResult{ExitCode: exit}, nil
	}
	if command.ignoreMutation == verb {
		return CommandResult{}, nil
	}
	switch verb {
	case "bootstrap":
		command.loaded = true
		command.running = true
	case "bootout":
		command.loaded = false
		command.running = false
	case "kickstart":
		command.loaded = true
		command.running = true
	default:
		return CommandResult{ExitCode: 64}, nil
	}
	return CommandResult{}, nil
}

func (command *fakeCommand) waitForRuntimeStatus(
	ctx context.Context,
	_ time.Duration,
) error {
	command.mu.Lock()
	defer command.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	command.statusWaits++
	if command.onStatusWait == nil {
		return context.DeadlineExceeded
	}
	return command.onStatusWait(command)
}

func (command *fakeCommand) callsCopy() [][]string {
	command.mu.Lock()
	defer command.mu.Unlock()
	result := make([][]string, len(command.calls))
	for index := range command.calls {
		result[index] = append([]string(nil), command.calls[index]...)
	}
	return result
}

func (command *fakeCommand) mutationCalls() [][]string {
	var result [][]string
	for _, call := range command.callsCopy() {
		if len(call) > 0 && call[0] != "print" {
			result = append(result, call)
		}
	}
	return result
}

func assertStatusWaits(t *testing.T, command *fakeCommand, expected int) {
	t.Helper()
	command.mu.Lock()
	defer command.mu.Unlock()
	if command.statusWaits != expected {
		t.Fatalf("status waits = %d; want %d", command.statusWaits, expected)
	}
}

func newTestAdapter(t *testing.T) (*Adapter, *fakeCommand) {
	t.Helper()
	home := t.TempDir()
	if err := os.Mkdir(filepath.Join(home, "Library"), 0o700); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(home, ".local", "bin", "w8ro")
	if err := os.MkdirAll(filepath.Dir(binary), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binary, []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	command := &fakeCommand{failOnce: make(map[string]error)}
	adapter, err := newAdapter(home, os.Getuid(), command)
	if err != nil {
		t.Fatal(err)
	}
	return adapter, command
}

func writeCanonicalPlist(t *testing.T, adapter *Adapter) {
	t.Helper()
	if err := os.Mkdir(adapter.launchAgentsPath, 0o700); err != nil &&
		!errors.Is(err, os.ErrExist) {
		t.Fatal(err)
	}
	value, err := buildPlist(adapter.binaryPath)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(value)
	if err := os.WriteFile(adapter.plistPath, value, 0o600); err != nil {
		t.Fatal(err)
	}
}

func assertResult(t *testing.T, result Result, err error, expected Outcome) {
	t.Helper()
	if err != nil || result.Outcome != expected {
		t.Fatalf("result = %+v, error = %v; want %q", result, err, expected)
	}
}

func assertErrorCode(t *testing.T, err error, expected Code) {
	t.Helper()
	var runtimeErr *Error
	if !errors.As(err, &runtimeErr) || runtimeErr.Code() != expected {
		t.Fatalf("error = %v; want code %q", err, expected)
	}
}

func assertNoSentinel(t *testing.T, value string) {
	t.Helper()
	lower := strings.ToLower(value)
	for _, forbidden := range []string{
		"sentinel", "token", "api_key", "platform-key", "platform_key",
		"credential", "account_id", "/.w8ro",
	} {
		if strings.Contains(lower, forbidden) {
			t.Fatalf("secret/path sentinel leaked: %q", forbidden)
		}
	}
}

func assertStrings(t *testing.T, actual, expected []string) {
	t.Helper()
	if fmt.Sprint(actual) != fmt.Sprint(expected) {
		t.Fatalf("values = %v; want %v", actual, expected)
	}
}

func assertArgumentLists(t *testing.T, actual, expected [][]string) {
	t.Helper()
	if fmt.Sprint(actual) != fmt.Sprint(expected) {
		t.Fatalf("arguments = %v; want %v", actual, expected)
	}
	for _, arguments := range actual {
		for _, argument := range arguments {
			assertNoSentinel(t, argument)
		}
	}
}

func countVerb(calls [][]string, verb string) int {
	count := 0
	for _, call := range calls {
		if len(call) > 0 && call[0] == verb {
			count++
		}
	}
	return count
}

func snapshotFiles(t *testing.T, paths map[string][]byte) map[string]string {
	t.Helper()
	result := make(map[string]string, len(paths))
	for path := range paths {
		value, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		result[path] = fmt.Sprintf("%x:%o:%d", value, info.Mode().Perm(), info.Size())
		clear(value)
	}
	return result
}

func assertNoRuntimeArtifacts(t *testing.T, adapter *Adapter) {
	t.Helper()
	entries, err := os.ReadDir(adapter.launchAgentsPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("runtime artifacts remain: %v", entries)
	}
}

func TestLoadAllowsLoadedNotRunning(t *testing.T) {
	for _, kind := range []string{"stopped", "running", "bootstrap-failed", "absent", "unsafe-binary"} {
		t.Run(kind, func(t *testing.T) {
			adapter, command := newTestAdapter(t)
			ctx := context.Background()
			if kind != "absent" {
				writeCanonicalPlist(t, adapter)
			}
			command.loaded = kind == "running"
			command.running = kind == "running"
			if kind == "stopped" {
				command.onMutation = func(verb string) {
					if verb == "bootstrap" {
						command.loaded = true
						command.running = false
					}
				}
				command.ignoreMutation = "bootstrap"
			}
			if kind == "bootstrap-failed" {
				command.failOnce["bootstrap"] = errors.New("sentinel")
			}
			if kind == "unsafe-binary" {
				if err := os.Chmod(adapter.binaryPath, 0777); err != nil {
					t.Fatal(err)
				}
			}
			report, err := adapter.Load(ctx)
			switch kind {
			case "running":
				if err != nil || report.Lifecycle != StatusInstalledLoadedRunning {
					t.Fatal(report, err)
				}
			case "stopped":
				if err != nil || report.Lifecycle != StatusInstalledLoadedNotRunning {
					t.Fatal(report, err)
				}
			default:
				if err == nil {
					t.Fatal("invalid Load accepted")
				}
			}
		})
	}
}

func TestInstallAcceptsOwnerOnlyLaunchAgentsModes(t *testing.T) {
	for _, mode := range []os.FileMode{0o700, 0o750, 0o755} {
		t.Run(fmt.Sprintf("%#o", mode), func(t *testing.T) {
			adapter, _ := newTestAdapter(t)
			if err := os.Mkdir(adapter.launchAgentsPath, mode); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(adapter.launchAgentsPath, mode); err != nil {
				t.Fatal(err)
			}
			result, err := adapter.Install(context.Background())
			assertResult(t, result, err, OutcomeInstalled)
			plistInfo, err := os.Lstat(adapter.plistPath)
			if err != nil {
				t.Fatal(err)
			}
			if plistInfo.Mode().Perm() != 0o600 {
				t.Fatalf("plist mode = %#o; want 0600", plistInfo.Mode().Perm())
			}
		})
	}
	t.Run("missing creates 0700", func(t *testing.T) {
		adapter, _ := newTestAdapter(t)
		result, err := adapter.Install(context.Background())
		assertResult(t, result, err, OutcomeInstalled)
		dirInfo, err := os.Lstat(adapter.launchAgentsPath)
		if err != nil {
			t.Fatal(err)
		}
		if dirInfo.Mode().Perm() != 0o700 {
			t.Fatalf("created LaunchAgents mode = %#o; want 0700", dirInfo.Mode().Perm())
		}
	})
}

func TestBootoutAcceptsEINPROGRESSAndESRCHWithUnloadConvergence(t *testing.T) {
	for _, exitCode := range []int{bootoutInProgressExitCode, bootoutNotFoundExitCode} {
		t.Run(fmt.Sprintf("exit-%d-converges", exitCode), func(t *testing.T) {
			adapter, command := newTestAdapter(t)
			writeCanonicalPlist(t, adapter)
			command.loaded = true
			command.running = true
			command.mutationExits = map[string]int{"bootout": exitCode}
			command.onMutation = func(verb string) {
				if verb == "bootout" {
					// Still loaded on first print, then unloaded after one wait.
					command.printResults = []CommandResult{{Output: []byte("\tstate = running\n")}}
					command.loaded = false
					command.running = false
				}
			}
			command.onStatusWait = func(*fakeCommand) error { return nil }

			result, err := adapter.Stop(context.Background())
			assertResult(t, result, err, OutcomeStopped)
			assertStatusWaits(t, command, 1)
		})
		t.Run(fmt.Sprintf("exit-%d-fails-when-still-loaded", exitCode), func(t *testing.T) {
			adapter, command := newTestAdapter(t)
			writeCanonicalPlist(t, adapter)
			command.loaded = true
			command.running = true
			command.mutationExits = map[string]int{"bootout": exitCode}

			_, err := adapter.Stop(context.Background())
			assertErrorCode(t, err, CodeUncertain)
			assertStatusWaits(t, command, 1)
		})
	}
}

func TestUninstallRetriesTransientStatusReads(t *testing.T) {
	adapter, command := newTestAdapter(t)
	writeCanonicalPlist(t, adapter)
	command.loaded = true
	command.running = true
	command.printResults = []CommandResult{
		{ExitCode: 5},
		{Output: []byte("\tstate = running\n")},
	}
	command.onMutation = func(verb string) {
		if verb == "bootout" {
			command.printResults = append(command.printResults, CommandResult{ExitCode: 5})
		}
	}
	adapter.beforeRemove = func() {
		command.printResults = append(command.printResults, CommandResult{ExitCode: 5})
	}
	command.onStatusWait = func(*fakeCommand) error { return nil }

	result, err := adapter.Uninstall(context.Background())
	assertResult(t, result, err, OutcomeUninstalled)
	assertStatusWaits(t, command, 3)
}

func TestInstallRejectsLaunchAgentsForeignACLAndAcceptsDenyDelete(t *testing.T) {
	t.Run("foreign write ACL on 0755 LaunchAgents rejected", func(t *testing.T) {
		adapter, command := newTestAdapter(t)
		if err := os.Mkdir(adapter.launchAgentsPath, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(adapter.launchAgentsPath, 0o755); err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command("/bin/chmod", "+a", "everyone allow add_file", adapter.launchAgentsPath).CombinedOutput()
		if err != nil {
			t.Fatalf("chmod +a failed: %v (%s)", err, out)
		}
		t.Cleanup(func() {
			_ = exec.Command("/bin/chmod", "-N", adapter.launchAgentsPath).Run()
		})
		_, err = adapter.Install(context.Background())
		assertErrorCode(t, err, CodeConflict)
		if len(command.mutationCalls()) != 0 {
			t.Fatalf("ACL-rejected install invoked launchctl: %v", command.mutationCalls())
		}
	})

	t.Run("apple everyone deny delete ACL on 0755 LaunchAgents accepted", func(t *testing.T) {
		adapter, _ := newTestAdapter(t)
		if err := os.Mkdir(adapter.launchAgentsPath, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(adapter.launchAgentsPath, 0o755); err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command("/bin/chmod", "+a", "everyone deny delete", adapter.launchAgentsPath).CombinedOutput()
		if err != nil {
			t.Fatalf("chmod +a deny delete failed: %v (%s)", err, out)
		}
		t.Cleanup(func() {
			_ = exec.Command("/bin/chmod", "-N", adapter.launchAgentsPath).Run()
		})
		result, err := adapter.Install(context.Background())
		assertResult(t, result, err, OutcomeInstalled)
	})

	t.Run("unreadable foreign-owner LaunchAgents returns CodeConflict on EACCES", func(t *testing.T) {
		adapter, command := newTestAdapter(t)
		if err := os.Mkdir(adapter.launchAgentsPath, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(adapter.launchAgentsPath, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(adapter.launchAgentsPath, 0o700) })
		adapter.uid++
		adapter.domainTarget = fmt.Sprintf("gui/%d", adapter.uid)
		adapter.serviceTarget = adapter.domainTarget + "/" + Label

		_, err := adapter.Install(context.Background())
		assertErrorCode(t, err, CodeConflict)
		if len(command.mutationCalls()) != 0 {
			t.Fatalf("unreadable foreign LaunchAgents invoked launchctl: %v", command.mutationCalls())
		}
	})

	t.Run("inspectPlist rejects symlink plist via FD-relative openat", func(t *testing.T) {
		adapter, _ := newTestAdapter(t)
		if err := os.Mkdir(adapter.launchAgentsPath, 0o755); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(adapter.home, "outside.plist")
		expected, err := buildPlist(adapter.binaryPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, expected, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, adapter.plistPath); err != nil {
			t.Fatal(err)
		}
		_, _, err = adapter.inspectPlist(context.Background())
		assertErrorCode(t, err, CodeConflict)
	})
}

func TestInstallRejectsUnsafeBinaryEvenWhenCanonicalPlistExists(t *testing.T) {
	cases := []struct {
		name  string
		setup func(*testing.T, *Adapter)
		code  Code
	}{
		{
			name: "missing binary",
			setup: func(t *testing.T, adapter *Adapter) {
				t.Helper()
				if err := os.Remove(adapter.binaryPath); err != nil {
					t.Fatal(err)
				}
			},
			code: CodeUnavailable,
		},
		{
			name: "symlink binary",
			setup: func(t *testing.T, adapter *Adapter) {
				t.Helper()
				if err := os.Remove(adapter.binaryPath); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("/bin/echo", adapter.binaryPath); err != nil {
					t.Fatal(err)
				}
			},
			code: CodeConflict,
		},
		{
			name: "hardlink binary",
			setup: func(t *testing.T, adapter *Adapter) {
				t.Helper()
				if err := os.Link(adapter.binaryPath, adapter.binaryPath+".other"); err != nil {
					t.Fatal(err)
				}
			},
			code: CodeConflict,
		},
		{
			name: "writable binary",
			setup: func(t *testing.T, adapter *Adapter) {
				t.Helper()
				if err := os.Chmod(adapter.binaryPath, 0o777); err != nil {
					t.Fatal(err)
				}
			},
			code: CodeConflict,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			adapter, command := newTestAdapter(t)
			writeCanonicalPlist(t, adapter)
			command.loaded = true
			command.running = true
			tc.setup(t, adapter)

			_, err := adapter.Install(context.Background())
			assertErrorCode(t, err, tc.code)
			if len(command.mutationCalls()) != 0 {
				t.Fatalf("unsafe binary with existing plist invoked launchctl: %v", command.mutationCalls())
			}
		})
	}
}

func TestInstallConvergesLoadedNotRunningViaBootoutBootstrap(t *testing.T) {
	t.Run("existing canonical plist loaded not running retries transient read and converges", func(t *testing.T) {
		adapter, command := newTestAdapter(t)
		writeCanonicalPlist(t, adapter)
		command.loaded = true
		command.running = false
		command.printResults = []CommandResult{
			{ExitCode: 5},
			{Output: []byte("\tstate = waiting\n")},
		}
		command.onStatusWait = func(*fakeCommand) error { return nil }

		result, err := adapter.Install(context.Background())
		assertResult(t, result, err, OutcomeInstalled)
		assertArgumentLists(t, command.mutationCalls(), [][]string{
			{"bootout", adapter.serviceTarget},
			{"bootstrap", adapter.domainTarget, adapter.plistPath},
		})
	})

	t.Run("existing canonical plist loaded running returns already installed", func(t *testing.T) {
		adapter, command := newTestAdapter(t)
		writeCanonicalPlist(t, adapter)
		command.loaded = true
		command.running = true

		result, err := adapter.Install(context.Background())
		assertResult(t, result, err, OutcomeAlreadyInstalled)
		if len(command.mutationCalls()) != 0 {
			t.Fatalf("already-running install invoked launchctl: %v", command.mutationCalls())
		}
	})

	t.Run("racing exact publish with loaded not running converges to installed", func(t *testing.T) {
		adapter, command := newTestAdapter(t)
		if err := os.Mkdir(adapter.launchAgentsPath, 0o700); err != nil {
			t.Fatal(err)
		}
		adapter.beforePublish = func() {
			expected, err := buildPlist(adapter.binaryPath)
			if err != nil {
				t.Fatal(err)
			}
			defer clear(expected)
			if err := os.WriteFile(adapter.plistPath, expected, 0o600); err != nil {
				t.Fatal(err)
			}
			command.loaded = true
			command.running = false
		}

		result, err := adapter.Install(context.Background())
		assertResult(t, result, err, OutcomeInstalled)
		assertArgumentLists(t, command.mutationCalls(), [][]string{
			{"bootout", adapter.serviceTarget},
			{"bootstrap", adapter.domainTarget, adapter.plistPath},
		})
	})
}

func TestPublishAndRemovePlistUsePinnedDirFD(t *testing.T) {
	t.Run("publish fails closed without linking when LaunchAgents path is swapped before link", func(t *testing.T) {
		adapter, _ := newTestAdapter(t)
		if err := os.Mkdir(adapter.launchAgentsPath, 0o700); err != nil {
			t.Fatal(err)
		}
		moved := filepath.Join(adapter.home, "Library", "LaunchAgents.moved")
		adapter.beforePublish = func() {
			if err := os.Rename(adapter.launchAgentsPath, moved); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(adapter.launchAgentsPath, 0o700); err != nil {
				t.Fatal(err)
			}
		}

		created, err := adapter.publishPlist(context.Background())
		if created {
			t.Fatalf("publishPlist() reported created=true after directory swap")
		}
		assertErrorCode(t, err, CodeConflict)
		if _, statErr := os.Lstat(filepath.Join(moved, PlistName)); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("plist was linked into moved directory after swap: %v", statErr)
		}
		entries, err := os.ReadDir(adapter.launchAgentsPath)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("decoy directory was mutated: %v", entries)
		}
	})

	t.Run("install rejects directory swap with foreign decoy plist and invokes zero launchctl mutations", func(t *testing.T) {
		adapter, command := newTestAdapter(t)
		if err := os.Mkdir(adapter.launchAgentsPath, 0o700); err != nil {
			t.Fatal(err)
		}
		moved := filepath.Join(adapter.home, "Library", "LaunchAgents.moved")
		decoyBody := []byte("SENTINEL_FOREIGN_DECOY_PLIST")
		adapter.beforePublish = func() {
			if err := os.Rename(adapter.launchAgentsPath, moved); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(adapter.launchAgentsPath, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(adapter.plistPath, decoyBody, 0o600); err != nil {
				t.Fatal(err)
			}
		}

		_, err := adapter.Install(context.Background())
		assertErrorCode(t, err, CodeConflict)
		if len(command.mutationCalls()) != 0 {
			t.Fatalf("directory swap invoked launchctl: %v", command.mutationCalls())
		}
		got, readErr := os.ReadFile(adapter.plistPath)
		if readErr != nil || string(got) != string(decoyBody) {
			t.Fatalf("decoy plist was mutated: %q, %v", string(got), readErr)
		}
		movedEntries, readDirErr := os.ReadDir(moved)
		if readDirErr != nil || len(movedEntries) != 0 {
			t.Fatalf("moved directory left artifacts after swap: %v, %v", movedEntries, readDirErr)
		}
	})

	t.Run("install rejects directory swap after publish sync with uncertain and zero launchctl mutations", func(t *testing.T) {
		adapter, command := newTestAdapter(t)
		if err := os.Mkdir(adapter.launchAgentsPath, 0o700); err != nil {
			t.Fatal(err)
		}
		moved := filepath.Join(adapter.home, "Library", "LaunchAgents.moved")
		decoyBody := []byte("SENTINEL_POST_SYNC_DECOY")
		adapter.syncDir = func(path string) error {
			if err := syncDirectory(path); err != nil {
				return err
			}
			if err := os.Rename(adapter.launchAgentsPath, moved); err != nil {
				return err
			}
			if err := os.Mkdir(adapter.launchAgentsPath, 0o700); err != nil {
				return err
			}
			return os.WriteFile(adapter.plistPath, decoyBody, 0o600)
		}

		_, err := adapter.Install(context.Background())
		assertErrorCode(t, err, CodeUncertain)
		if len(command.mutationCalls()) != 0 {
			t.Fatalf("post-sync directory swap invoked launchctl: %v", command.mutationCalls())
		}
		got, readErr := os.ReadFile(adapter.plistPath)
		if readErr != nil || string(got) != string(decoyBody) {
			t.Fatalf("decoy plist was mutated: %q, %v", string(got), readErr)
		}
	})

	t.Run("install rejects plist inode swap after publish with uncertain and zero launchctl mutations", func(t *testing.T) {
		adapter, command := newTestAdapter(t)
		if err := os.Mkdir(adapter.launchAgentsPath, 0o700); err != nil {
			t.Fatal(err)
		}
		expected, err := buildPlist(adapter.binaryPath)
		if err != nil {
			t.Fatal(err)
		}
		defer clear(expected)
		syncDirCalled := false
		var syncDirErr error
		adapter.syncDir = func(path string) error {
			syncDirCalled = true
			if err := syncDirectory(path); err != nil {
				syncDirErr = err
				return err
			}
			if err := os.Remove(adapter.plistPath); err != nil {
				syncDirErr = err
				return err
			}
			if err := os.WriteFile(adapter.plistPath, expected, 0o600); err != nil {
				syncDirErr = err
				return err
			}
			return nil
		}

		_, err = adapter.Install(context.Background())
		if !syncDirCalled || syncDirErr != nil {
			t.Fatalf("syncDir hook did not succeed cleanly: called=%v err=%v", syncDirCalled, syncDirErr)
		}
		assertErrorCode(t, err, CodeUncertain)
		if len(command.mutationCalls()) != 0 {
			t.Fatalf("post-publish plist inode swap invoked launchctl: %v", command.mutationCalls())
		}
	})

	t.Run("install preserves context.Canceled across post-publish dir and canonical verification steps", func(t *testing.T) {
		probeAdapter, _ := newTestAdapter(t)
		if err := os.Mkdir(probeAdapter.launchAgentsPath, 0o700); err != nil {
			t.Fatal(err)
		}
		probeCtx := newArmedCancelContext(-1)
		probeAdapter.syncDir = func(path string) error {
			if err := syncDirectory(path); err != nil {
				return err
			}
			probeCtx.arm()
			return nil
		}
		if created, err := probeAdapter.publishPlist(probeCtx); err != nil || !created {
			t.Fatalf("probe post-publish = (created=%v, err=%v); want (true, nil)", created, err)
		}
		totalChecks := probeCtx.checks()
		if totalChecks < 4 {
			t.Fatalf("expected post-publish dir and canonical verification checks >= 4, got %d", totalChecks)
		}

		for step := 0; step < totalChecks; step++ {
			adapter, command := newTestAdapter(t)
			if err := os.Mkdir(adapter.launchAgentsPath, 0o700); err != nil {
				t.Fatal(err)
			}
			ctx := newArmedCancelContext(step)
			adapter.syncDir = func(path string) error {
				if err := syncDirectory(path); err != nil {
					return err
				}
				ctx.arm()
				return nil
			}
			_, err := adapter.Install(ctx)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("step %d/%d post-publish canceled Install error = %v; want context.Canceled", step, totalChecks, err)
			}
			if len(command.mutationCalls()) != 0 {
				t.Fatalf("step %d/%d post-publish cancel invoked launchctl: %v", step, totalChecks, command.mutationCalls())
			}
		}
	})

	t.Run("install preserves context.Canceled across EEXIST dir and canonical verification steps", func(t *testing.T) {
		probeAdapter, _ := newTestAdapter(t)
		if err := os.Mkdir(probeAdapter.launchAgentsPath, 0o700); err != nil {
			t.Fatal(err)
		}
		probeExpected, err := buildPlist(probeAdapter.binaryPath)
		if err != nil {
			t.Fatal(err)
		}
		defer clear(probeExpected)
		probeCtx := newArmedCancelContext(-1)
		probeAdapter.link = func(_, newname string) error {
			if err := os.WriteFile(newname, probeExpected, 0o600); err != nil {
				return err
			}
			probeCtx.arm()
			return os.ErrExist
		}
		if created, err := probeAdapter.publishPlist(probeCtx); err != nil || created {
			t.Fatalf("probe EEXIST publishPlist = (created=%v, err=%v); want (false, nil)", created, err)
		}
		totalChecks := probeCtx.checks()
		if totalChecks < 4 {
			t.Fatalf("expected EEXIST dir and canonical verification checks >= 4, got %d", totalChecks)
		}

		for step := 0; step < totalChecks; step++ {
			adapter, command := newTestAdapter(t)
			if err := os.Mkdir(adapter.launchAgentsPath, 0o700); err != nil {
				t.Fatal(err)
			}
			expected, err := buildPlist(adapter.binaryPath)
			if err != nil {
				t.Fatal(err)
			}
			ctx := newArmedCancelContext(step)
			adapter.link = func(_, newname string) error {
				if err := os.WriteFile(newname, expected, 0o600); err != nil {
					return err
				}
				ctx.arm()
				return os.ErrExist
			}
			_, err = adapter.Install(ctx)
			clear(expected)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("step %d/%d EEXIST canceled Install error = %v; want context.Canceled", step, totalChecks, err)
			}
			if len(command.mutationCalls()) != 0 {
				t.Fatalf("step %d/%d EEXIST cancel invoked launchctl: %v", step, totalChecks, command.mutationCalls())
			}
		}
	})

	t.Run("install rejects directory swap during EEXIST race with conflict and zero launchctl mutations", func(t *testing.T) {
		adapter, command := newTestAdapter(t)
		if err := os.Mkdir(adapter.launchAgentsPath, 0o700); err != nil {
			t.Fatal(err)
		}
		expected, err := buildPlist(adapter.binaryPath)
		if err != nil {
			t.Fatal(err)
		}
		defer clear(expected)
		moved := filepath.Join(adapter.home, "Library", "LaunchAgents.moved")
		adapter.link = func(oldname, newname string) error {
			if err := os.WriteFile(newname, expected, 0o600); err != nil {
				return err
			}
			if err := os.Rename(adapter.launchAgentsPath, moved); err != nil {
				return err
			}
			if err := os.Mkdir(adapter.launchAgentsPath, 0o700); err != nil {
				return err
			}
			if err := os.WriteFile(adapter.plistPath, expected, 0o600); err != nil {
				return err
			}
			return os.ErrExist
		}

		_, err = adapter.Install(context.Background())
		assertErrorCode(t, err, CodeConflict)
		if len(command.mutationCalls()) != 0 {
			t.Fatalf("EEXIST directory swap invoked launchctl: %v", command.mutationCalls())
		}
	})

	t.Run("remove targets pinned directory FD even if LaunchAgents path is swapped", func(t *testing.T) {
		adapter, _ := newTestAdapter(t)
		writeCanonicalPlist(t, adapter)
		moved := filepath.Join(adapter.home, "Library", "LaunchAgents.moved")
		decoyBody := []byte("SENTINEL_DECOY_PLIST")
		adapter.beforeRemove = func() {
			if err := os.Rename(adapter.launchAgentsPath, moved); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(adapter.launchAgentsPath, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(adapter.plistPath, decoyBody, 0o600); err != nil {
				t.Fatal(err)
			}
		}

		if err := adapter.removePlist(context.Background()); err != nil {
			t.Fatalf("removePlist() error = %v", err)
		}
		if _, err := os.Lstat(filepath.Join(moved, PlistName)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("pinned plist still present: %v", err)
		}
		got, err := os.ReadFile(adapter.plistPath)
		if err != nil {
			t.Fatalf("decoy plist removed or unreadable: %v", err)
		}
		if string(got) != string(decoyBody) {
			t.Fatalf("decoy plist modified: %q", string(got))
		}
	})

	t.Run("swapped temp file before link is rejected and not unlinked", func(t *testing.T) {
		adapter, _ := newTestAdapter(t)
		if err := os.Mkdir(adapter.launchAgentsPath, 0o700); err != nil {
			t.Fatal(err)
		}
		var swappedPath string
		adapter.beforePublish = func() {
			entries, err := os.ReadDir(adapter.launchAgentsPath)
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range entries {
				if strings.HasPrefix(entry.Name(), "."+PlistName+".tmp-") {
					swappedPath = filepath.Join(adapter.launchAgentsPath, entry.Name())
					if err := os.Remove(swappedPath); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(swappedPath, []byte("foreign"), 0o600); err != nil {
						t.Fatal(err)
					}
					return
				}
			}
			t.Fatal("temp file not found before publish")
		}

		_, err := adapter.publishPlist(context.Background())
		assertErrorCode(t, err, CodeConflict)
		if _, statErr := os.Lstat(adapter.plistPath); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("swapped temp was linked to target: %v", statErr)
		}
		got, readErr := os.ReadFile(swappedPath)
		if readErr != nil || string(got) != "foreign" {
			t.Fatalf("swapped foreign node was removed or altered: %q, %v", string(got), readErr)
		}
	})

	t.Run("syncDirectory rejects symlink with O_NOFOLLOW", func(t *testing.T) {
		root := t.TempDir()
		realDir := filepath.Join(root, "real")
		if err := os.Mkdir(realDir, 0o700); err != nil {
			t.Fatal(err)
		}
		linkDir := filepath.Join(root, "link")
		if err := os.Symlink(realDir, linkDir); err != nil {
			t.Fatal(err)
		}
		if err := syncDirectory(linkDir); err == nil {
			t.Fatal("syncDirectory accepted symlink directory")
		}
	})
}

type armedCancelContext struct {
	context.Context
	mu          sync.Mutex
	armed       bool
	cancelAfter int
	seen        int
	canceled    bool
	done        chan struct{}
}

func newArmedCancelContext(cancelAfter int) *armedCancelContext {
	return &armedCancelContext{
		Context:     context.Background(),
		cancelAfter: cancelAfter,
		done:        make(chan struct{}),
	}
}

func (c *armedCancelContext) arm() {
	c.mu.Lock()
	c.armed = true
	c.mu.Unlock()
}

func (c *armedCancelContext) checks() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.seen
}

func (c *armedCancelContext) Done() <-chan struct{} {
	return c.done
}

func (c *armedCancelContext) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.canceled {
		return context.Canceled
	}
	if !c.armed {
		return nil
	}
	count := c.seen
	c.seen++
	if c.cancelAfter >= 0 && count >= c.cancelAfter {
		c.canceled = true
		close(c.done)
		return context.Canceled
	}
	return nil
}
