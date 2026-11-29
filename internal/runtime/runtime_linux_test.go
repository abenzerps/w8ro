//go:build linux

package runtime

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/abenzerps/w8ro/internal/posixacl"
)

type fakeManager struct {
	mu sync.Mutex

	loaded       bool
	enabled      bool
	active       string
	sub          string
	fragmentPath string
	dropIns      string
	result       string

	unitPath  string
	wantsPath string

	transientRemaining int
	startFails         bool
	startExit          *int
	reloadNoop         bool

	needReload       bool
	needReloadSticky bool

	crashLoopReads int
	crashPID       uint64
	crashRestarts  uint64

	pidScript      []uint64
	restartsScript []uint64
	readCount      int
	showErrorFrom  int
	conflictFrom   int
	waiterFailures int

	deadlineErrorFrom    int
	deadlineErrorUntil   int
	needReloadAfterStart bool
	readTimes            []time.Time
	readFailed           []bool

	calls    [][]string
	failOnce map[string]error
	waits    int
	stopNoop bool
	onWait   func()
	onVerb   func(string)
}

func (manager *fakeManager) unitPresent() bool {
	_, err := os.Lstat(manager.unitPath)
	return err == nil
}

func (manager *fakeManager) wantsPresent() bool {
	_, err := os.Lstat(manager.wantsPath)
	return err == nil
}

func (manager *fakeManager) Run(ctx context.Context, arguments []string) (CommandResult, error) {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return CommandResult{}, err
	}
	manager.calls = append(manager.calls, append([]string(nil), arguments...))
	if len(arguments) < 2 || arguments[0] != systemctlUserFlag {
		return CommandResult{}, errors.New("unexpected command shape")
	}
	verb := arguments[1]
	if manager.onVerb != nil {
		manager.onVerb(verb)
	}
	if err := manager.failOnce[verb]; err != nil {
		delete(manager.failOnce, verb)
		return CommandResult{}, err
	}
	switch verb {
	case systemctlShowCommand:
		manager.readCount++
		manager.readTimes = append(manager.readTimes, time.Now())
		readIndex := len(manager.readFailed)
		manager.readFailed = append(manager.readFailed, false)
		if manager.deadlineErrorFrom > 0 && manager.readCount >= manager.deadlineErrorFrom &&
			(manager.deadlineErrorUntil == 0 || manager.readCount <= manager.deadlineErrorUntil) {
			manager.readFailed[readIndex] = true
			return CommandResult{}, context.DeadlineExceeded
		}
		if manager.showErrorFrom > 0 && manager.readCount >= manager.showErrorFrom {
			manager.readFailed[readIndex] = true
			return CommandResult{}, errors.New("sentinel_transport_failure")
		}
		return CommandResult{Output: manager.renderShowLocked(arguments)}, nil
	case systemctlDaemonReloadCommand:
		if !manager.needReloadSticky {
			manager.needReload = false
		}
		if !manager.reloadNoop {
			manager.loaded = manager.unitPresent()
			manager.enabled = manager.wantsPresent()
			if !manager.loaded {
				manager.active = ""
				manager.sub = ""
			} else if manager.active == "" {
				manager.active = "inactive"
				manager.sub = "dead"
			}
		}
		return CommandResult{}, nil
	case systemctlEnableCommand:
		if err := os.MkdirAll(filepath.Dir(manager.wantsPath), 0o700); err != nil {
			return CommandResult{ExitCode: 1}, nil
		}
		if _, err := os.Lstat(manager.wantsPath); errors.Is(err, os.ErrNotExist) {
			if err := os.Symlink(wantsLinkTarget, manager.wantsPath); err != nil {
				return CommandResult{ExitCode: 1}, nil
			}
		}
		manager.loaded = manager.unitPresent()
		manager.enabled = true
		return CommandResult{}, nil
	case systemctlDisableCommand:
		if err := os.Remove(manager.wantsPath); err != nil &&
			!errors.Is(err, os.ErrNotExist) {
			return CommandResult{ExitCode: 1}, nil
		}
		manager.loaded = manager.unitPresent()
		manager.enabled = false
		return CommandResult{}, nil
	case systemctlStartCommand, systemctlRestartCommand:
		if manager.startExit != nil {
			return CommandResult{ExitCode: *manager.startExit}, nil
		}
		if manager.startFails {
			manager.active = "failed"
			manager.sub = "failed"
			manager.result = "exit-code"
		} else {
			manager.active = "active"
			manager.sub = "running"
			manager.result = "success"
			if manager.needReloadAfterStart {
				manager.needReload = true
			}
		}
		return CommandResult{}, nil
	case systemctlStopCommand:
		if !manager.stopNoop {
			manager.active = "inactive"
			manager.sub = "dead"
		}
		return CommandResult{}, nil
	case systemctlResetFailedCommand:
		if manager.active == "failed" {
			manager.active = "inactive"
			manager.sub = "dead"
			manager.result = ""
		}
		return CommandResult{}, nil
	default:
		return CommandResult{ExitCode: 64}, nil
	}
}

func (manager *fakeManager) waitForRuntimeStatus(
	ctx context.Context,
	interval time.Duration,
) error {
	manager.mu.Lock()
	manager.waits++
	onWait := manager.onWait
	if manager.waiterFailures > 0 {
		manager.waiterFailures--
		manager.mu.Unlock()
		return errors.New("sentinel_waiter_failure")
	}
	manager.mu.Unlock()
	if onWait != nil {
		onWait()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if interval <= 0 || interval > time.Second {
		interval = time.Millisecond
	}
	timer := time.NewTimer(interval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (manager *fakeManager) renderShowLocked(arguments []string) []byte {
	var properties []string
	for _, argument := range arguments {
		if strings.HasPrefix(argument, propertyFlagPrefix) {
			properties = strings.Split(strings.TrimPrefix(argument, propertyFlagPrefix), ",")
		}
	}
	transient := manager.transientRemaining > 0
	if transient {
		manager.transientRemaining--
	}
	crash := false
	crashActive := false
	crashSub := ""
	crashResult := ""
	var crashMainPID uint64
	var crashNRestarts uint64
	if manager.crashLoopReads > 0 {
		crash = true
		remaining := manager.crashLoopReads - 1
		manager.crashLoopReads = remaining
		if remaining%2 == 1 {
			manager.crashPID++
			manager.crashRestarts++
			crashActive = true
			crashSub = "running"
			crashResult = "success"
			crashMainPID = manager.crashPID
		} else {
			crashSub = "auto-restart"
		}
		crashNRestarts = manager.crashRestarts
		if remaining == 0 {
			manager.loaded = true
			manager.active = "failed"
			manager.sub = "failed"
			manager.result = "exit-code"
		}
	}
	var buffer bytes.Buffer
	for _, property := range properties {
		var value string
		switch property {
		case "LoadState":
			if manager.loaded {
				value = "loaded"
			} else {
				value = "not-found"
			}
		case "ActiveState":
			if crash {
				if crashActive {
					value = "active"
				} else {
					value = "activating"
				}
			} else if !manager.loaded {
				value = "inactive"
			} else if transient {
				value = "activating"
			} else {
				value = manager.active
			}
		case "SubState":
			if manager.conflictFrom > 0 && manager.readCount >= manager.conflictFrom {
				value = "frobnicating"
			} else if crash {
				value = crashSub
			} else if !manager.loaded {
				value = "dead"
			} else if transient {
				value = "auto-restart"
			} else {
				value = manager.sub
			}
		case "UnitFileState":
			if manager.loaded && manager.enabled {
				value = "enabled"
			} else if manager.loaded {
				value = "disabled"
			}
		case "NeedDaemonReload":
			if manager.loaded && manager.needReload {
				value = "yes"
			} else {
				value = "no"
			}
		case "FragmentPath":
			if manager.loaded {
				value = manager.fragmentPath
			}
		case "DropInPaths":
			if manager.loaded {
				value = manager.dropIns
			}
		case "Result":
			if crash {
				value = crashResult
			} else if manager.loaded && !transient {
				value = manager.result
			}
		case "ExecMainCode":
			value = "0"
		case "ExecMainStatus":
			value = "0"
		case "MainPID":
			if crash {
				if crashActive {
					value = strconv.FormatUint(crashMainPID, 10)
				} else {
					value = "0"
				}
			} else if len(manager.pidScript) > 0 {
				value = strconv.FormatUint(manager.pidScript[0], 10)
				if len(manager.pidScript) > 1 {
					manager.pidScript = manager.pidScript[1:]
				}
			} else if manager.loaded && !transient && manager.active == "active" {
				value = "4242"
			} else {
				value = "0"
			}
		case "NRestarts":
			if crash {
				value = strconv.FormatUint(crashNRestarts, 10)
			} else if len(manager.restartsScript) > 0 {
				value = strconv.FormatUint(manager.restartsScript[0], 10)
				if len(manager.restartsScript) > 1 {
					manager.restartsScript = manager.restartsScript[1:]
				}
			} else {
				value = "0"
			}
		}
		buffer.WriteString(property)
		buffer.WriteString("=")
		buffer.WriteString(value)
		buffer.WriteString("\n")
	}
	return buffer.Bytes()
}

func (manager *fakeManager) callVerbs() []string {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	verbs := make([]string, 0, len(manager.calls))
	for _, call := range manager.calls {
		if len(call) >= 2 && call[0] == systemctlUserFlag {
			verbs = append(verbs, call[1])
		}
	}
	return verbs
}

func (manager *fakeManager) setState(
	loaded bool,
	enabled bool,
	active string,
	sub string,
) {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	manager.loaded = loaded
	manager.enabled = enabled
	manager.active = active
	manager.sub = sub
}

func newTestAdapter(t *testing.T) (*Adapter, *fakeManager, string) {
	t.Helper()
	home := t.TempDir()
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	binaryPath := filepath.Join(home, ".local", "bin", "w8ro")
	if err := os.MkdirAll(filepath.Dir(binaryPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binaryPath, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	manager := &fakeManager{
		unitPath:     unitFilePath(home),
		wantsPath:    wantsEntryPath(home),
		fragmentPath: unitFilePath(home),
		failOnce:     make(map[string]error),
	}
	adapter, err := newAdapter(home, os.Getuid(), manager)
	if err != nil {
		t.Fatal(err)
	}
	return adapter, manager, home
}

func assertResult(t *testing.T, result Result, err error, outcome Outcome) {
	t.Helper()
	if err != nil || result.Outcome != outcome {
		t.Fatalf("result = %+v, %v; want %q", result, err, outcome)
	}
}

func TestUnitFileContractIsBoundedAndSecretFree(t *testing.T) {
	home := t.TempDir()
	binaryPath := filepath.Join(home, ".local", "bin", "w8ro")
	value, err := buildUnitFile(home, binaryPath)
	if err != nil {
		t.Fatalf("buildUnitFile() error = %v", err)
	}
	defer clear(value)
	expected := "[Unit]\n" +
		"StartLimitIntervalSec=30s\n" +
		"StartLimitBurst=3\n" +
		"\n" +
		"[Service]\n" +
		"ExecStart=" + binaryPath + " gateway serve --managed\n" +
		"Restart=always\n" +
		"RestartSec=2s\n" +
		"TimeoutStopSec=15s\n" +
		"UMask=0077\n" +
		"\n" +
		"[Install]\n" +
		"WantedBy=default.target\n"
	if string(value) != expected {
		t.Fatalf("unit file bytes = %q", string(value))
	}
	for _, forbidden := range []string{
		"Environment=",
		"User=",
		"WorkingDirectory=",
		"StandardOutput=",
		"EnvironmentFile=",
	} {
		if strings.Contains(string(value), forbidden) {
			t.Fatalf("unit file contains forbidden key %q", forbidden)
		}
	}
	if _, err := buildUnitFile(home, "/tmp/outside"); err == nil {
		t.Fatal("binary outside home accepted")
	}
	if _, err := buildUnitFile(home, filepath.Join(home, ".w8ro", "w8ro")); err == nil {
		t.Fatal("binary under state root accepted")
	}
}

func TestSnapshotFixturesClassifySteadyStates(t *testing.T) {
	tests := []struct {
		fixture       string
		disposition   classifyDisposition
		steady        steadyClass
		unitFileState string
	}{
		{"not_found", classifyNotFound, steadyNone, ""},
		{"disabled", classifyLoaded, steadyOff, "disabled"},
		{"running", classifyLoaded, steadyRunning, "enabled"},
		{"failed", classifyLoaded, steadyFailed, "enabled"},
		{"auto_restart", classifyTransient, steadyNone, ""},
	}
	for _, test := range tests {
		t.Run(test.fixture, func(t *testing.T) {
			output, err := os.ReadFile(
				filepath.Join("testdata", "systemd255", test.fixture+".txt"),
			)
			if err != nil {
				t.Fatalf("fixture read: %v", err)
			}
			fields, err := parseSnapshotFields(output, false)
			if err != nil {
				t.Fatalf("parseSnapshotFields: %v", err)
			}
			result, err := classifySnapshotFields(fields)
			if err != nil {
				t.Fatalf("classifySnapshotFields: %v", err)
			}
			if result.disposition != test.disposition || result.steady != test.steady {
				t.Fatalf(
					"classification = %d/%d; want %d/%d",
					result.disposition,
					result.steady,
					test.disposition,
					test.steady,
				)
			}
			if test.disposition == classifyLoaded &&
				result.unitFileState != test.unitFileState {
				t.Fatalf(
					"unit file state = %q; want %q",
					result.unitFileState,
					test.unitFileState,
				)
			}
		})
	}
}

func TestSnapshotProtocolFailures(t *testing.T) {
	loaded := "LoadState=loaded\n" +
		"ActiveState=active\n" +
		"SubState=running\n" +
		"UnitFileState=enabled\n" +
		"NeedDaemonReload=no\n" +
		"FragmentPath=/home/u/.config/systemd/user/w8ro.service\n" +
		"DropInPaths=\n"
	protocol := map[string]string{
		"empty":            "",
		"no terminator":    strings.TrimSuffix(loaded, "\n"),
		"missing required": "LoadState=loaded\nActiveState=active\n",
		"missing load":     strings.Replace(loaded, "LoadState=loaded\n", "", 1),
		"duplicate key":    loaded + "LoadState=loaded\n",
		"unknown key":      loaded + "ExecStart=/bin/false\n",
		"malformed line":   loaded + "novalue\n",
		"empty line":       loaded + "\n",
		"invalid utf8":     loaded + "x=\xff\n",
		"carriage return":  strings.Replace(loaded, "\n", "\r\n", 1),
	}
	for name, output := range protocol {
		t.Run(name, func(t *testing.T) {
			fields, err := parseSnapshotFields([]byte(output), false)
			if err == nil {
				_, err = classifySnapshotFields(fields)
			}
			if !errors.Is(err, runtimeError(CodeCommandFailed)) {
				t.Fatalf("error = %v; want command failure", err)
			}
		})
	}

	conflicts := map[string]string{
		"foreign load state": strings.Replace(loaded, "LoadState=loaded", "LoadState=masked", 1),
		"static unit state":  strings.Replace(loaded, "UnitFileState=enabled", "UnitFileState=static", 1),
		"reload unknown":     strings.Replace(loaded, "NeedDaemonReload=no", "NeedDaemonReload=maybe", 1),
		"drop-ins present":   strings.Replace(loaded, "DropInPaths=", "DropInPaths=/run/x.conf", 1),
		"foreign state":      strings.Replace(loaded, "ActiveState=active", "ActiveState=enumerating", 1),
		"substate mismatch":  strings.Replace(loaded, "SubState=running", "SubState=waiting", 1),
		"fragment empty":     strings.Replace(loaded, "FragmentPath=/home/u/.config/systemd/user/w8ro.service", "FragmentPath=", 1),
	}
	for name, output := range conflicts {
		t.Run(name, func(t *testing.T) {
			fields, err := parseSnapshotFields([]byte(output), false)
			if err == nil {
				_, err = classifySnapshotFields(fields)
			}
			if !errors.Is(err, runtimeError(CodeConflict)) {
				t.Fatalf("error = %v; want conflict", err)
			}
		})
	}
}

func TestNotInstalledSnapshotDisposition(t *testing.T) {
	output := "LoadState=not-found\n" +
		"ActiveState=inactive\n" +
		"SubState=dead\n" +
		"UnitFileState=\n" +
		"NeedDaemonReload=no\n" +
		"FragmentPath=\n" +
		"DropInPaths=\n"
	fields, err := parseSnapshotFields([]byte(output), false)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	result, err := classifySnapshotFields(fields)
	if err != nil || result.disposition != classifyNotFound {
		t.Fatalf("not-found classification = %+v, %v", result, err)
	}
}

func TestVerifySnapshotValidation(t *testing.T) {
	base := "LoadState=loaded\n" +
		"ActiveState=active\n" +
		"SubState=running\n" +
		"UnitFileState=enabled\n" +
		"NeedDaemonReload=no\n" +
		"FragmentPath=/home/u/.config/systemd/user/w8ro.service\n" +
		"DropInPaths=\n"
	valid := base + "Result=success\nExecMainCode=0\nExecMainStatus=0\nMainPID=77\nNRestarts=2\n"
	fields, err := parseSnapshotFields([]byte(valid), true)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	classify, err := classifySnapshotFields(fields)
	if err != nil {
		t.Fatalf("classify: %v", err)
	}
	snapshot, err := parseVerifySnapshotFields(classify, fields)
	if err != nil || snapshot.mainPID != 77 || snapshot.nRestarts != 2 {
		t.Fatalf("verify snapshot = %+v, %v", snapshot, err)
	}

	for name, output := range map[string]string{
		"bad result shape":   base + "Result=Bad_Result\n",
		"numeric overflow":   base + "MainPID=999999999999999999999999\n",
		"numeric non-digits": base + "ExecMainStatus=1x\n",
		"running bad result": base + "Result=failure\n",
	} {
		t.Run(name, func(t *testing.T) {
			fields, err := parseSnapshotFields([]byte(output), true)
			if err == nil {
				classify, err = classifySnapshotFields(fields)
			}
			if err == nil {
				_, err = parseVerifySnapshotFields(classify, fields)
			}
			if !errors.Is(err, runtimeError(CodeConflict)) {
				t.Fatalf("error = %v; want conflict", err)
			}
		})
	}

	failed := strings.Replace(base, "ActiveState=active", "ActiveState=failed", 1)
	failed = strings.Replace(failed, "SubState=running", "SubState=failed", 1)
	failed += "Result=exit-code\n"
	fields, err = parseSnapshotFields([]byte(failed), true)
	if err != nil {
		t.Fatalf("parse failed fixture: %v", err)
	}
	classify, err = classifySnapshotFields(fields)
	if err != nil {
		t.Fatalf("classify failed fixture: %v", err)
	}
	if _, err := parseVerifySnapshotFields(classify, fields); err != nil {
		t.Fatalf("failed verify snapshot rejected: %v", err)
	}
	missingResult := strings.Replace(failed, "Result=exit-code\n", "", 1)
	fields, err = parseSnapshotFields([]byte(missingResult), true)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	classify, err = classifySnapshotFields(fields)
	if err != nil {
		t.Fatalf("classify: %v", err)
	}
	if _, err := parseVerifySnapshotFields(classify, fields); !errors.Is(err, runtimeError(CodeConflict)) {
		t.Fatalf("failed unit without Result = %v; want conflict", err)
	}
}

func TestLifecycleAndIdempotencyWithFakeManager(t *testing.T) {
	adapter, manager, home := newTestAdapter(t)
	ctx := context.Background()

	result, err := adapter.Install(ctx)
	assertResult(t, result, err, OutcomeInstalled)
	unitInfo, err := os.Lstat(unitFilePath(home))
	if err != nil || unitInfo.Mode().Perm() != 0o600 {
		t.Fatalf("published unit identity: %v, %v", unitInfo, err)
	}
	link, err := os.Readlink(wantsEntryPath(home))
	if err != nil || link != wantsLinkTarget {
		t.Fatalf("wants link = %q, %v", link, err)
	}

	result, err = adapter.Install(ctx)
	assertResult(t, result, err, OutcomeAlreadyInstalled)
	result, err = adapter.Start(ctx)
	assertResult(t, result, err, OutcomeAlreadyRunning)
	result, err = adapter.Stop(ctx)
	assertResult(t, result, err, OutcomeStopped)
	result, err = adapter.Stop(ctx)
	assertResult(t, result, err, OutcomeAlreadyStopped)
	result, err = adapter.Start(ctx)
	assertResult(t, result, err, OutcomeStarted)
	result, err = adapter.Restart(ctx)
	assertResult(t, result, err, OutcomeRestarted)

	report, err := adapter.Status(ctx)
	if err != nil || report.Lifecycle != StatusInstalledLoadedRunning ||
		report.Enablement != EnablementEnabled {
		t.Fatalf("status = %+v, %v", report, err)
	}

	result, err = adapter.Uninstall(ctx)
	assertResult(t, result, err, OutcomeUninstalled)
	if _, err := os.Lstat(unitFilePath(home)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unit remains after uninstall: %v", err)
	}
	if _, err := os.Lstat(wantsEntryPath(home)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("wants link remains after uninstall: %v", err)
	}
	result, err = adapter.Uninstall(ctx)
	assertResult(t, result, err, OutcomeAlreadyUninstalled)

	mutations := manager.callVerbs()
	filtered := make([]string, 0, len(mutations))
	for _, verb := range mutations {
		if verb != systemctlShowCommand {
			filtered = append(filtered, verb)
		}
	}
	expected := []string{
		systemctlDaemonReloadCommand,
		systemctlEnableCommand,
		systemctlStartCommand,
		systemctlStopCommand,
		systemctlStartCommand,
		systemctlRestartCommand,
		systemctlStopCommand,
		systemctlDisableCommand,
		systemctlDaemonReloadCommand,
	}
	if strings.Join(filtered, ",") != strings.Join(expected, ",") {
		t.Fatalf("mutations = %v; want %v", filtered, expected)
	}
}

func TestStatusProjectionStatesAndEnablement(t *testing.T) {
	tests := []struct {
		name       string
		loaded     bool
		enabled    bool
		active     string
		sub        string
		lifecycle  LifecycleStatus
		enablement Enablement
	}{
		{"not installed", false, false, "", "", StatusNotInstalled, EnablementDisabled},
		{"installed not loaded", false, true, "", "", StatusInstalledNotLoaded, EnablementEnabled},
		{"loaded running", true, true, "active", "running", StatusInstalledLoadedRunning, EnablementEnabled},
		{"loaded stopped", true, false, "inactive", "dead", StatusInstalledLoadedNotRunning, EnablementDisabled},
		{"loaded failed", true, true, "failed", "failed", StatusInstalledLoadedNotRunning, EnablementEnabled},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			adapter, manager, home := newTestAdapter(t)
			if test.name == "not installed" {
				manager.setState(false, false, "", "")
			} else {
				if _, err := adapter.Install(context.Background()); err != nil {
					t.Fatalf("install: %v", err)
				}
				if test.name == "installed not loaded" {
					manager.setState(false, true, "", "")
				} else {
					manager.setState(test.loaded, test.enabled, test.active, test.sub)
				}
				if !test.enabled && test.name != "installed not loaded" {
					if err := os.Remove(wantsEntryPath(home)); err != nil {
						t.Fatal(err)
					}
				}
			}
			report, err := adapter.Status(context.Background())
			if err != nil || report.Lifecycle != test.lifecycle ||
				report.Enablement != test.enablement {
				t.Fatalf(
					"status = %+v, %v; want %q/%q",
					report,
					err,
					test.lifecycle,
					test.enablement,
				)
			}
		})
	}
}

func TestEnablementCrossCheckConflicts(t *testing.T) {
	adapter, manager, home := newTestAdapter(t)
	if _, err := adapter.Install(context.Background()); err != nil {
		t.Fatalf("install: %v", err)
	}
	manager.setState(true, true, "active", "running")
	if err := os.Remove(wantsEntryPath(home)); err != nil {
		t.Fatal(err)
	}
	if _, err := adapter.Status(context.Background()); !errors.Is(err, runtimeError(CodeConflict)) {
		t.Fatalf("missing link under enabled unit = %v; want conflict", err)
	}

	if err := os.Symlink(wantsLinkTarget, wantsEntryPath(home)); err != nil {
		t.Fatal(err)
	}
	manager.setState(true, false, "active", "running")
	if _, err := adapter.Status(context.Background()); !errors.Is(err, runtimeError(CodeConflict)) {
		t.Fatalf("present link under disabled unit = %v; want conflict", err)
	}
}

func TestForeignUnitAndDropInConflicts(t *testing.T) {
	adapter, manager, home := newTestAdapter(t)
	if _, err := adapter.Install(context.Background()); err != nil {
		t.Fatalf("install: %v", err)
	}
	manager.setState(true, true, "active", "running")
	manager.mu.Lock()
	manager.fragmentPath = "/usr/lib/systemd/user/w8ro.service"
	manager.mu.Unlock()
	if _, err := adapter.Status(context.Background()); !errors.Is(err, runtimeError(CodeConflict)) {
		t.Fatalf("foreign fragment = %v; want conflict", err)
	}
	manager.mu.Lock()
	manager.fragmentPath = unitFilePath(home)
	manager.dropIns = "/run/user/1000/w8ro.service.d/override.conf"
	manager.mu.Unlock()
	if _, err := adapter.Status(context.Background()); !errors.Is(err, runtimeError(CodeConflict)) {
		t.Fatalf("drop-in = %v; want conflict", err)
	}
	manager.mu.Lock()
	manager.dropIns = ""
	manager.mu.Unlock()
	if err := os.WriteFile(unitFilePath(home), []byte("[Service]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := adapter.Status(context.Background()); !errors.Is(err, runtimeError(CodeConflict)) {
		t.Fatalf("mutated unit file = %v; want conflict", err)
	}
}

func TestStartAbsorbsAutoRestartTransients(t *testing.T) {
	adapter, manager, _ := newTestAdapter(t)
	ctx := context.Background()
	if _, err := adapter.Install(ctx); err != nil {
		t.Fatalf("install: %v", err)
	}
	if _, err := adapter.Stop(ctx); err != nil {
		t.Fatalf("stop: %v", err)
	}
	manager.mu.Lock()
	manager.transientRemaining = 3
	manager.mu.Unlock()
	result, err := adapter.Start(ctx)
	assertResult(t, result, err, OutcomeStarted)
}

func TestFailedStartObservationReturnsCommandFailure(t *testing.T) {
	adapter, manager, _ := newTestAdapter(t)
	ctx := context.Background()
	if _, err := adapter.Install(ctx); err != nil {
		t.Fatalf("install: %v", err)
	}
	if _, err := adapter.Stop(ctx); err != nil {
		t.Fatalf("stop: %v", err)
	}
	manager.mu.Lock()
	manager.startFails = true
	manager.mu.Unlock()
	if _, err := adapter.Start(ctx); !errors.Is(err, runtimeError(CodeCommandFailed)) {
		t.Fatalf("failing start = %v; want command failure", err)
	}
	manager.mu.Lock()
	manager.startFails = false
	manager.mu.Unlock()
	result, err := adapter.Start(ctx)
	assertResult(t, result, err, OutcomeStarted)
	sawReset := false
	for _, verb := range manager.callVerbs() {
		if verb == systemctlResetFailedCommand {
			sawReset = true
		}
	}
	if !sawReset {
		t.Fatalf("reset-failed not called on failed recovery: %v", manager.callVerbs())
	}
}

func TestStartRejectsCrashLoopingService(t *testing.T) {
	adapter, manager, _ := newTestAdapter(t)
	ctx := context.Background()
	if _, err := adapter.Install(ctx); err != nil {
		t.Fatalf("install: %v", err)
	}
	if _, err := adapter.Stop(ctx); err != nil {
		t.Fatalf("stop: %v", err)
	}
	manager.mu.Lock()
	manager.crashLoopReads = 6
	manager.mu.Unlock()
	start := time.Now()
	if _, err := adapter.Start(ctx); !errors.Is(err, runtimeError(CodeCommandFailed)) {
		t.Fatalf("crash-looping start = %v; want command failure", err)
	}
	if elapsed := time.Since(start); elapsed > startConvergenceDeadline {
		t.Fatalf("crash-loop observation exceeded the start budget: %v", elapsed)
	}
}

func TestExternalPublishIsAdoptedWithoutClobber(t *testing.T) {
	adapter, _, home := newTestAdapter(t)
	ctx := context.Background()
	published := false
	adapter.beforePublish = func() {
		if published {
			return
		}
		published = true
		value, err := buildUnitFile(home, filepath.Join(home, ".local", "bin", "w8ro"))
		if err != nil {
			return
		}
		defer clear(value)
		if err := os.MkdirAll(unitDirectoryPath(home), 0o700); err != nil {
			return
		}
		_ = os.WriteFile(unitFilePath(home), value, 0o600)
	}
	result, err := adapter.Install(ctx)
	assertResult(t, result, err, OutcomeInstalled)
	entries, err := os.ReadDir(unitDirectoryPath(home))
	if err != nil {
		t.Fatalf("read unit directory: %v", err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".w8ro.service.tmp-") {
			t.Fatalf("publish temp remains: %q", entry.Name())
		}
	}
}

func TestRemovalDetectsIdentityDrift(t *testing.T) {
	adapter, manager, home := newTestAdapter(t)
	ctx := context.Background()
	if _, err := adapter.Install(ctx); err != nil {
		t.Fatalf("install: %v", err)
	}
	if _, err := adapter.Stop(ctx); err != nil {
		t.Fatalf("stop: %v", err)
	}
	manager.setState(true, true, "inactive", "dead")
	adapter.beforeRemove = func() {
		_ = os.WriteFile(unitFilePath(home), []byte("[Service]\n"), 0o600)
	}
	if _, err := adapter.Uninstall(ctx); !errors.Is(err, runtimeError(CodeConflict)) {
		t.Fatalf("identity drift during removal = %v; want conflict", err)
	}
}

func TestRecoverableStaleUninstall(t *testing.T) {
	adapter, manager, home := newTestAdapter(t)
	ctx := context.Background()
	if _, err := adapter.Install(ctx); err != nil {
		t.Fatalf("install: %v", err)
	}
	if err := os.Remove(unitFilePath(home)); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(wantsEntryPath(home)); err != nil {
		t.Fatal(err)
	}
	manager.setState(true, false, "inactive", "dead")
	result, err := adapter.Uninstall(ctx)
	assertResult(t, result, err, OutcomeUninstalled)
	verbs := manager.callVerbs()
	foundReload := false
	for _, verb := range verbs {
		if verb == systemctlDaemonReloadCommand {
			foundReload = true
		}
	}
	if !foundReload {
		t.Fatalf("recovery verbs = %v", verbs)
	}
}

func TestHomeTraversalRejectsSymlinkComponent(t *testing.T) {
	base := t.TempDir()
	target := filepath.Join(base, "real")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "linked")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := openHomeDirectory(link); !errors.Is(err, runtimeError(CodeConflict)) {
		t.Fatalf("symlink component = %v; want conflict", err)
	}
	if _, err := openHomeDirectory(base + "/missing"); !errors.Is(err, runtimeError(CodeUnavailable)) {
		t.Fatalf("missing component = %v; want unavailable", err)
	}
}

func TestRuntimeDirectoryPolicyChecks(t *testing.T) {
	adapter, _, home := newTestAdapter(t)
	ctx := context.Background()
	systemdDir := filepath.Join(home, ".config", "systemd")
	if err := os.MkdirAll(filepath.Join(systemdDir, "user"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(systemdDir, 0o777); err != nil {
		t.Fatal(err)
	}
	homeFD, err := openHomeDirectory(home)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(homeFD)
	if _, err := adapter.openTree(ctx, homeFD, false); !errors.Is(err, runtimeError(CodeConflict)) {
		t.Fatalf("group-writable runtime directory = %v; want conflict", err)
	}
}

func TestServiceOperationLockCrossProcess(t *testing.T) {
	if os.Getenv("W8RO_RUNTIME_LOCK_HELPER") == "1" {
		home := os.Getenv("W8RO_RUNTIME_LOCK_HOME")
		fd, err := openHomeDirectory(home)
		if err != nil {
			os.Exit(2)
		}
		defer unix.Close(fd)
		if err := acquireHomeLock(context.Background(), fd, true, CodeConflict); err != nil {
			os.Exit(3)
		}
		os.Stdout.WriteString("LOCKED\n")
		_, _ = io.Copy(io.Discard, os.Stdin)
		return
	}
	home := t.TempDir()
	command := exec.Command(os.Args[0], "-test.run=^TestServiceOperationLockCrossProcess$")
	command.Env = append(os.Environ(),
		"W8RO_RUNTIME_LOCK_HELPER=1",
		"W8RO_RUNTIME_LOCK_HOME="+home,
	)
	stdin, err := command.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	command.Stderr = io.Discard
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(stdout)
	line, err := reader.ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "LOCKED" {
		_ = command.Process.Kill()
		t.Fatalf("helper did not lock: %q, %v", line, err)
	}
	fd, err := openHomeDirectory(home)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	if err := acquireHomeLock(context.Background(), fd, true, CodeConflict); !errors.Is(err, runtimeError(CodeConflict)) {
		t.Fatalf("contended lock = %v; want conflict", err)
	}
	_ = stdin.Close()
	_ = command.Wait()
	if err := acquireHomeLock(context.Background(), fd, true, CodeConflict); err != nil {
		t.Fatalf("released lock = %v; want success", err)
	}
}

func containsVerb(verbs []string, want string) bool {
	for _, verb := range verbs {
		if verb == want {
			return true
		}
	}
	return false
}

func mutationVerbs(manager *fakeManager) []string {
	verbs := make([]string, 0, 8)
	for _, verb := range manager.callVerbs() {
		if verb != systemctlShowCommand {
			verbs = append(verbs, verb)
		}
	}
	return verbs
}

func TestStatusRejectsOrphanEnablementLink(t *testing.T) {
	ctx := context.Background()
	adapter, manager, home := newTestAdapter(t)
	if _, err := adapter.Install(ctx); err != nil {
		t.Fatalf("install: %v", err)
	}
	if err := os.Remove(unitFilePath(home)); err != nil {
		t.Fatal(err)
	}
	manager.setState(false, true, "", "")
	if _, err := adapter.Status(ctx); !errors.Is(err, runtimeError(CodeConflict)) {
		t.Fatalf("orphan enablement link status = %v; want conflict", err)
	}
	operations := map[string]func(context.Context) (Result, error){
		"install":   adapter.Install,
		"start":     adapter.Start,
		"stop":      adapter.Stop,
		"restart":   adapter.Restart,
		"uninstall": adapter.Uninstall,
	}
	for name, operation := range operations {
		if _, err := operation(ctx); !errors.Is(err, runtimeError(CodeConflict)) {
			t.Fatalf("%s with orphan link = %v; want conflict", name, err)
		}
	}
}

func TestStatusNeedDaemonReloadIsUncertain(t *testing.T) {
	ctx := context.Background()
	adapter, manager, _ := newTestAdapter(t)
	if _, err := adapter.Install(ctx); err != nil {
		t.Fatalf("install: %v", err)
	}
	manager.mu.Lock()
	manager.needReload = true
	manager.mu.Unlock()
	if _, err := adapter.Status(ctx); !errors.Is(err, runtimeError(CodeUncertain)) {
		t.Fatalf("need-daemon-reload status = %v; want uncertain", err)
	}
}

func TestMutationNeedDaemonReloadRecovery(t *testing.T) {
	ctx := context.Background()
	t.Run("single bounded recovery", func(t *testing.T) {
		adapter, manager, _ := newTestAdapter(t)
		if _, err := adapter.Install(ctx); err != nil {
			t.Fatalf("install: %v", err)
		}
		manager.mu.Lock()
		manager.needReload = true
		before := len(manager.calls)
		manager.mu.Unlock()
		result, err := adapter.Install(ctx)
		assertResult(t, result, err, OutcomeInstalled)
		manager.mu.Lock()
		reloads := 0
		for _, call := range manager.calls[before:] {
			if len(call) >= 2 && call[1] == systemctlDaemonReloadCommand {
				reloads++
			}
		}
		manager.mu.Unlock()
		if reloads != 1 {
			t.Fatalf("recovery reloads = %d; want 1", reloads)
		}
	})
	t.Run("persistent reload state is uncertain", func(t *testing.T) {
		adapter, manager, _ := newTestAdapter(t)
		if _, err := adapter.Install(ctx); err != nil {
			t.Fatalf("install: %v", err)
		}
		manager.mu.Lock()
		manager.needReload = true
		manager.needReloadSticky = true
		manager.mu.Unlock()
		if _, err := adapter.Install(ctx); !errors.Is(err, runtimeError(CodeUncertain)) {
			t.Fatalf("sticky need-daemon-reload = %v; want uncertain", err)
		}
	})
}

func TestInstallEntryMatrix(t *testing.T) {
	ctx := context.Background()
	t.Run("missing binary fails on every path", func(t *testing.T) {
		adapter, _, home := newTestAdapter(t)
		if _, err := adapter.Install(ctx); err != nil {
			t.Fatalf("install: %v", err)
		}
		if err := os.Remove(filepath.Join(home, ".local", "bin", "w8ro")); err != nil {
			t.Fatal(err)
		}
		if _, err := adapter.Install(ctx); !errors.Is(err, runtimeError(CodeUnavailable)) {
			t.Fatalf("missing binary install = %v; want unavailable", err)
		}
	})
	t.Run("disabled stopped entry is brought up", func(t *testing.T) {
		adapter, manager, home := newTestAdapter(t)
		if _, err := adapter.Install(ctx); err != nil {
			t.Fatalf("install: %v", err)
		}
		if err := os.Remove(wantsEntryPath(home)); err != nil {
			t.Fatal(err)
		}
		manager.setState(true, false, "inactive", "dead")
		result, err := adapter.Install(ctx)
		assertResult(t, result, err, OutcomeInstalled)
		verbs := manager.callVerbs()
		if !containsVerb(verbs, systemctlEnableCommand) ||
			!containsVerb(verbs, systemctlStartCommand) {
			t.Fatalf("bring-up verbs = %v", verbs)
		}
	})
	t.Run("failed entry is brought up", func(t *testing.T) {
		adapter, manager, _ := newTestAdapter(t)
		if _, err := adapter.Install(ctx); err != nil {
			t.Fatalf("install: %v", err)
		}
		manager.mu.Lock()
		manager.active = "failed"
		manager.sub = "failed"
		manager.result = "exit-code"
		manager.mu.Unlock()
		result, err := adapter.Install(ctx)
		assertResult(t, result, err, OutcomeInstalled)
		if !containsVerb(manager.callVerbs(), systemctlResetFailedCommand) {
			t.Fatalf("reset-failed missing: %v", manager.callVerbs())
		}
	})
	t.Run("not loaded entry is brought up", func(t *testing.T) {
		adapter, manager, _ := newTestAdapter(t)
		if _, err := adapter.Install(ctx); err != nil {
			t.Fatalf("install: %v", err)
		}
		manager.setState(false, true, "", "")
		result, err := adapter.Install(ctx)
		assertResult(t, result, err, OutcomeInstalled)
	})
}

func TestRestartEntryMatrix(t *testing.T) {
	ctx := context.Background()
	t.Run("stopped entry is unavailable", func(t *testing.T) {
		adapter, manager, _ := newTestAdapter(t)
		if _, err := adapter.Install(ctx); err != nil {
			t.Fatalf("install: %v", err)
		}
		if _, err := adapter.Stop(ctx); err != nil {
			t.Fatalf("stop: %v", err)
		}
		before := len(mutationVerbs(manager))
		if _, err := adapter.Restart(ctx); !errors.Is(err, runtimeError(CodeUnavailable)) {
			t.Fatalf("restart stopped = %v; want unavailable", err)
		}
		if after := mutationVerbs(manager); len(after) != before {
			t.Fatalf("restart stopped mutated: %v", after)
		}
	})
	t.Run("failed entry is unavailable", func(t *testing.T) {
		adapter, manager, _ := newTestAdapter(t)
		if _, err := adapter.Install(ctx); err != nil {
			t.Fatalf("install: %v", err)
		}
		manager.mu.Lock()
		manager.active = "failed"
		manager.sub = "failed"
		manager.result = "exit-code"
		manager.mu.Unlock()
		if _, err := adapter.Restart(ctx); !errors.Is(err, runtimeError(CodeUnavailable)) {
			t.Fatalf("restart failed = %v; want unavailable", err)
		}
	})
	t.Run("not loaded entry is unavailable", func(t *testing.T) {
		adapter, manager, _ := newTestAdapter(t)
		if _, err := adapter.Install(ctx); err != nil {
			t.Fatalf("install: %v", err)
		}
		manager.setState(false, true, "", "")
		if _, err := adapter.Restart(ctx); !errors.Is(err, runtimeError(CodeUnavailable)) {
			t.Fatalf("restart not loaded = %v; want unavailable", err)
		}
	})
	t.Run("not installed entry is unavailable", func(t *testing.T) {
		adapter, _, _ := newTestAdapter(t)
		if _, err := adapter.Restart(ctx); !errors.Is(err, runtimeError(CodeUnavailable)) {
			t.Fatalf("restart not installed = %v; want unavailable", err)
		}
	})
}

func TestUninstallMatrix(t *testing.T) {
	ctx := context.Background()
	t.Run("failed entry completes reset-failed", func(t *testing.T) {
		adapter, manager, _ := newTestAdapter(t)
		if _, err := adapter.Install(ctx); err != nil {
			t.Fatalf("install: %v", err)
		}
		manager.mu.Lock()
		manager.active = "failed"
		manager.sub = "failed"
		manager.result = "exit-code"
		manager.mu.Unlock()
		result, err := adapter.Uninstall(ctx)
		assertResult(t, result, err, OutcomeUninstalled)
		verbs := manager.callVerbs()
		if !containsVerb(verbs, systemctlDisableCommand) ||
			!containsVerb(verbs, systemctlResetFailedCommand) {
			t.Fatalf("uninstall verbs = %v", verbs)
		}
		resetIndex := -1
		disableIndex := -1
		for index, verb := range verbs {
			if verb == systemctlResetFailedCommand && resetIndex < 0 {
				resetIndex = index
			}
			if verb == systemctlDisableCommand && disableIndex < 0 {
				disableIndex = index
			}
		}
		if resetIndex < 0 || disableIndex < 0 || resetIndex > disableIndex {
			t.Fatalf(
				"failed-entry uninstall order = %v; want reset-failed before disable",
				verbs,
			)
		}
	})
	t.Run("orphan link is rejected", func(t *testing.T) {
		adapter, manager, home := newTestAdapter(t)
		if _, err := adapter.Install(ctx); err != nil {
			t.Fatalf("install: %v", err)
		}
		if err := os.Remove(unitFilePath(home)); err != nil {
			t.Fatal(err)
		}
		manager.setState(false, true, "", "")
		if _, err := adapter.Uninstall(ctx); !errors.Is(err, runtimeError(CodeConflict)) {
			t.Fatalf("orphan link uninstall = %v; want conflict", err)
		}
	})
}

func TestDiskDropInNamespaceConflicts(t *testing.T) {
	ctx := context.Background()
	adapter, _, home := newTestAdapter(t)
	if _, err := adapter.Install(ctx); err != nil {
		t.Fatalf("install: %v", err)
	}
	dropIn := filepath.Join(unitDirectoryPath(home), dropInDirName)
	if err := os.Mkdir(dropIn, 0o700); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(dropIn)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := adapter.Status(ctx); !errors.Is(err, runtimeError(CodeConflict)) {
		t.Fatalf("drop-in status = %v; want conflict", err)
	}
	operations := map[string]func(context.Context) (Result, error){
		"install":   adapter.Install,
		"start":     adapter.Start,
		"stop":      adapter.Stop,
		"restart":   adapter.Restart,
		"uninstall": adapter.Uninstall,
	}
	for name, operation := range operations {
		if _, err := operation(ctx); !errors.Is(err, runtimeError(CodeConflict)) {
			t.Fatalf("%s with disk drop-in = %v; want conflict", name, err)
		}
	}
	after, err := os.Stat(dropIn)
	if err != nil || after.Mode() != before.Mode() || !after.IsDir() {
		t.Fatalf("drop-in namespace was touched: %v, %v", after, err)
	}
}

func TestConfirmRunningStableMatrix(t *testing.T) {
	ctx := context.Background()
	setup := func(t *testing.T, mutate func(*fakeManager), window time.Duration) *Adapter {
		t.Helper()
		adapter, manager, _ := newTestAdapter(t)
		if _, err := adapter.Install(ctx); err != nil {
			t.Fatalf("install: %v", err)
		}
		manager.mu.Lock()
		if mutate != nil {
			mutate(manager)
		}
		manager.mu.Unlock()
		adapter.stabilityWindow = window
		return adapter
	}
	t.Run("stable success", func(t *testing.T) {
		adapter := setup(t, nil, 20*time.Millisecond)
		stable, err := adapter.confirmRunningStable(ctx)
		if err != nil || !stable {
			t.Fatalf("stable = %v, %v; want true", stable, err)
		}
	})
	t.Run("zero main pid is not success", func(t *testing.T) {
		adapter := setup(t, func(manager *fakeManager) {
			manager.pidScript = []uint64{0}
		}, 20*time.Millisecond)
		stable, err := adapter.confirmRunningStable(ctx)
		if err != nil || stable {
			t.Fatalf("zero pid = %v, %v; want false", stable, err)
		}
	})
	t.Run("main pid drift", func(t *testing.T) {
		adapter := setup(t, func(manager *fakeManager) {
			manager.pidScript = []uint64{100, 101}
		}, 200*time.Millisecond)
		stable, err := adapter.confirmRunningStable(ctx)
		if err != nil || stable {
			t.Fatalf("pid drift = %v, %v; want false", stable, err)
		}
	})
	t.Run("restart counter drift", func(t *testing.T) {
		adapter := setup(t, func(manager *fakeManager) {
			manager.restartsScript = []uint64{0, 1}
		}, 200*time.Millisecond)
		stable, err := adapter.confirmRunningStable(ctx)
		if err != nil || stable {
			t.Fatalf("restart drift = %v, %v; want false", stable, err)
		}
	})
	t.Run("transient then failed", func(t *testing.T) {
		adapter := setup(t, func(manager *fakeManager) {
			manager.crashLoopReads = 4
		}, 200*time.Millisecond)
		stable, err := adapter.confirmRunningStable(ctx)
		if err != nil || stable {
			t.Fatalf("transient/failed = %v, %v; want false", stable, err)
		}
	})
	t.Run("final snapshot failure is uncertain", func(t *testing.T) {
		adapter := setup(t, func(manager *fakeManager) {
			manager.deadlineErrorFrom = manager.readCount + 2
		}, 20*time.Millisecond)
		stable, err := adapter.confirmRunningStable(ctx)
		if stable || !errors.Is(err, runtimeError(CodeUncertain)) {
			t.Fatalf("final snapshot failure = %v, %v; want uncertain", stable, err)
		}
	})
	t.Run("early measurement failure does not shorten the window", func(t *testing.T) {
		window := 250 * time.Millisecond
		adapter, manager, _ := newTestAdapter(t)
		if _, err := adapter.Install(ctx); err != nil {
			t.Fatalf("install: %v", err)
		}
		manager.mu.Lock()
		gate := manager.readCount
		manager.deadlineErrorFrom = gate + 1
		manager.deadlineErrorUntil = gate + 2
		manager.mu.Unlock()
		adapter.stabilityWindow = window
		stable, err := adapter.confirmRunningStable(ctx)
		finish := time.Now()
		if err != nil || !stable {
			t.Fatalf("retried measurement run = %v, %v; want stable", stable, err)
		}
		manager.mu.Lock()
		times := append([]time.Time(nil), manager.readTimes...)
		failed := append([]bool(nil), manager.readFailed...)
		manager.mu.Unlock()
		// Reads gate+1 and gate+2 fail with the transient measurement error, so
		// the baseline is read gate+3 and must not start the window early.
		baselineIndex := gate + 2
		if baselineIndex+1 >= len(times) || len(failed) != len(times) {
			t.Fatalf("verify snapshots = %d; want a baseline, window reads and a final snapshot", len(times))
		}
		if !failed[gate] || !failed[gate+1] || failed[baselineIndex] {
			t.Fatalf("transient gate did not hold: %v", failed[gate:baselineIndex+1])
		}
		baseline := times[baselineIndex]
		if observed := finish.Sub(baseline); observed < window {
			t.Fatalf("observed %s after the baseline; the window is %s", observed, window)
		}
		if final := times[len(times)-1]; final.Sub(baseline) < window {
			t.Fatalf("final snapshot %s after the baseline; want the completed window %s",
				final.Sub(baseline), window)
		}
	})
	t.Run("parent deadline cannot fit the window", func(t *testing.T) {
		adapter := setup(t, nil, 300*time.Millisecond)
		bounded, cancel := context.WithTimeout(ctx, 120*time.Millisecond)
		defer cancel()
		stable, err := adapter.confirmRunningStable(bounded)
		if stable || !errors.Is(err, runtimeError(CodeUncertain)) {
			t.Fatalf("short parent deadline = %v, %v; want uncertain", stable, err)
		}
	})
}

func TestRuntimeACLGroupClassExactness(t *testing.T) {
	entries := func(maskPerm *uint16, groupPerm uint16) []posixacl.Entry {
		list := []posixacl.Entry{
			{Tag: posixacl.TagUserObj, Perm: 7, ID: posixacl.UndefinedID},
			{Tag: posixacl.TagGroupObj, Perm: groupPerm, ID: posixacl.UndefinedID},
		}
		if maskPerm != nil {
			list = append(list, posixacl.Entry{
				Tag:  posixacl.TagMask,
				Perm: *maskPerm,
				ID:   posixacl.UndefinedID,
			})
		}
		list = append(list, posixacl.Entry{
			Tag:  posixacl.TagOther,
			Perm: 0,
			ID:   posixacl.UndefinedID,
		})
		return list
	}
	five := uint16(5)
	seven := uint16(7)
	if err := evaluateRuntimeACLRead(entries(&five, 0), 0o750, 1000, false); err != nil {
		t.Fatalf("matching mask rejected: %v", err)
	}
	if err := evaluateRuntimeACLRead(entries(&seven, 0), 0o750, 1000, false); !errors.Is(err, runtimeError(CodeConflict)) {
		t.Fatalf("mask group-class drift = %v; want conflict", err)
	}
	if err := evaluateRuntimeACLRead(entries(nil, five), 0o750, 1000, false); err != nil {
		t.Fatalf("matching group entry rejected: %v", err)
	}
	if err := evaluateRuntimeACLRead(entries(nil, seven), 0o750, 1000, false); !errors.Is(err, runtimeError(CodeConflict)) {
		t.Fatalf("group entry drift = %v; want conflict", err)
	}
}

func TestUnitFileRejectsExpansionCapablePaths(t *testing.T) {
	badHomes := []string{
		"/tmp/ho me",
		"/tmp/ho%me",
		"/tmp/ho$me",
		"/tmp/ho\"me",
		"/tmp/ho'me",
		"/tmp/ho\\me",
		"/tmp/ho\tme",
		"/tmp/ho;me",
	}
	for _, home := range badHomes {
		if _, err := buildUnitFile(home, home+"/.local/bin/w8ro"); err == nil {
			t.Fatalf("expansion-capable home %q accepted", home)
		}
	}
	goodHomes := []string{
		"/tmp/home-1.2_3",
		"/tmp/home+1.2_3~x",
		"/tmp/builds/w8ro+release~1/agent-2",
	}
	for _, home := range goodHomes {
		if _, err := buildUnitFile(home, home+"/.local/bin/w8ro"); err != nil {
			t.Fatalf("accepted safe path %q rejected: %v", home, err)
		}
	}
}

func TestBinaryAncestorSymlinkConflicts(t *testing.T) {
	ctx := context.Background()
	adapter, _, home := newTestAdapter(t)
	if err := os.RemoveAll(filepath.Join(home, ".local")); err != nil {
		t.Fatal(err)
	}
	realLocal := filepath.Join(home, ".local-real")
	if err := os.Mkdir(realLocal, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realLocal, filepath.Join(home, ".local")); err != nil {
		t.Fatal(err)
	}
	if _, err := adapter.Install(ctx); !errors.Is(err, runtimeError(CodeConflict)) {
		t.Fatalf("binary ancestor symlink = %v; want conflict", err)
	}
}

func TestUnitTempSwapIsNeverUnlinked(t *testing.T) {
	ctx := context.Background()
	adapter, _, home := newTestAdapter(t)
	unitDir := unitDirectoryPath(home)
	foreignContent := []byte("foreign-temp-content\n")
	var foreignPath string
	adapter.beforePublish = func() {
		entries, err := os.ReadDir(unitDir)
		if err != nil {
			return
		}
		for _, entry := range entries {
			name := entry.Name()
			if !strings.HasPrefix(name, unitTempPrefix) {
				continue
			}
			swapped := filepath.Join(t.TempDir(), name)
			if err := os.Rename(filepath.Join(unitDir, name), swapped); err != nil {
				return
			}
			foreignPath = filepath.Join(unitDir, name)
			_ = os.WriteFile(foreignPath, foreignContent, 0o600)
		}
	}
	if _, err := adapter.Install(ctx); !errors.Is(err, runtimeError(CodeConflict)) {
		t.Fatalf("swapped unit temp = %v; want conflict", err)
	}
	if foreignPath == "" {
		t.Fatal("swap hook did not observe a unit temp")
	}
	value, err := os.ReadFile(foreignPath)
	if err != nil || !bytes.Equal(value, foreignContent) {
		t.Fatalf("foreign temp was touched: %v, %q", err, value)
	}
}

func TestRecoveryReloadRunsOnlyAfterDiskChecks(t *testing.T) {
	ctx := context.Background()
	t.Run("disk drop-in blocks recovery reload", func(t *testing.T) {
		adapter, manager, home := newTestAdapter(t)
		if _, err := adapter.Install(ctx); err != nil {
			t.Fatalf("install: %v", err)
		}
		manager.mu.Lock()
		manager.needReload = true
		manager.mu.Unlock()
		dropIn := filepath.Join(unitDirectoryPath(home), dropInDirName)
		if err := os.Mkdir(dropIn, 0o700); err != nil {
			t.Fatal(err)
		}
		before := len(mutationVerbs(manager))
		if _, err := adapter.Install(ctx); !errors.Is(err, runtimeError(CodeConflict)) {
			t.Fatalf("drop-in with need-reload = %v; want conflict", err)
		}
		if after := mutationVerbs(manager); len(after) != before {
			t.Fatalf("mutation ran before disk checks: %v", after)
		}
	})
	t.Run("foreign fragment blocks recovery reload", func(t *testing.T) {
		adapter, manager, _ := newTestAdapter(t)
		if _, err := adapter.Install(ctx); err != nil {
			t.Fatalf("install: %v", err)
		}
		manager.mu.Lock()
		manager.needReload = true
		manager.fragmentPath = "/etc/systemd/user/foreign.service"
		manager.mu.Unlock()
		before := len(mutationVerbs(manager))
		if _, err := adapter.Install(ctx); !errors.Is(err, runtimeError(CodeConflict)) {
			t.Fatalf("foreign fragment with need-reload = %v; want conflict", err)
		}
		if after := mutationVerbs(manager); len(after) != before {
			t.Fatalf("mutation ran before foreign checks: %v", after)
		}
	})
}

func TestInstallWithRecoveredReloadIsNeverAlreadyInstalled(t *testing.T) {
	ctx := context.Background()
	adapter, manager, _ := newTestAdapter(t)
	if _, err := adapter.Install(ctx); err != nil {
		t.Fatalf("install: %v", err)
	}
	manager.mu.Lock()
	manager.needReload = true
	manager.mu.Unlock()
	result, err := adapter.Install(ctx)
	assertResult(t, result, err, OutcomeInstalled)
	if !containsVerb(mutationVerbs(manager), systemctlDaemonReloadCommand) {
		t.Fatalf("recovery reload missing: %v", mutationVerbs(manager))
	}
}

func TestPublishIdempotentPathDiscardsVerifiedTemp(t *testing.T) {
	ctx := context.Background()
	adapter, _, home := newTestAdapter(t)
	if _, err := adapter.Install(ctx); err != nil {
		t.Fatalf("install: %v", err)
	}
	homeFD, err := unix.Open(
		adapter.home,
		unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC,
		0,
	)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(homeFD)
	tree, err := adapter.openTree(ctx, homeFD, false)
	if err != nil {
		t.Fatal(err)
	}
	defer tree.close()
	if err := adapter.publishUnit(ctx, tree); err != nil {
		t.Fatalf("idempotent publish: %v", err)
	}
	entries, err := os.ReadDir(unitDirectoryPath(home))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), unitTempPrefix) {
			t.Fatalf("unit temp left behind: %s", entry.Name())
		}
	}
}

func TestPublishIdempotentPathRejectsSwappedTemp(t *testing.T) {
	ctx := context.Background()
	adapter, _, home := newTestAdapter(t)
	if _, err := adapter.Install(ctx); err != nil {
		t.Fatalf("install: %v", err)
	}
	unitDir := unitDirectoryPath(home)
	foreignContent := []byte("foreign-idempotent-temp\n")
	var foreignPath string
	adapter.beforePublish = func() {
		entries, err := os.ReadDir(unitDir)
		if err != nil {
			return
		}
		for _, entry := range entries {
			name := entry.Name()
			if !strings.HasPrefix(name, unitTempPrefix) {
				continue
			}
			swapped := filepath.Join(t.TempDir(), name)
			if err := os.Rename(filepath.Join(unitDir, name), swapped); err != nil {
				return
			}
			foreignPath = filepath.Join(unitDir, name)
			_ = os.WriteFile(foreignPath, foreignContent, 0o600)
		}
	}
	homeFD, err := unix.Open(
		adapter.home,
		unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC,
		0,
	)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(homeFD)
	tree, err := adapter.openTree(ctx, homeFD, false)
	if err != nil {
		t.Fatal(err)
	}
	defer tree.close()
	if err := adapter.publishUnit(ctx, tree); !errors.Is(err, runtimeError(CodeConflict)) {
		t.Fatalf("swapped idempotent temp = %v; want conflict", err)
	}
	if foreignPath == "" {
		t.Fatal("swap hook did not observe a unit temp")
	}
	value, err := os.ReadFile(foreignPath)
	if err != nil || !bytes.Equal(value, foreignContent) {
		t.Fatalf("foreign temp was touched: %v, %q", err, value)
	}
}

func TestPublishRejectsModeDriftedTemp(t *testing.T) {
	ctx := context.Background()
	adapter, _, home := newTestAdapter(t)
	unitDir := unitDirectoryPath(home)
	var driftedPath string
	adapter.beforePublish = func() {
		entries, err := os.ReadDir(unitDir)
		if err != nil {
			return
		}
		for _, entry := range entries {
			name := entry.Name()
			if !strings.HasPrefix(name, unitTempPrefix) {
				continue
			}
			driftedPath = filepath.Join(unitDir, name)
			_ = os.Chmod(driftedPath, 0o644)
		}
	}
	if _, err := adapter.Install(ctx); !errors.Is(err, runtimeError(CodeConflict)) {
		t.Fatalf("mode-drifted temp = %v; want conflict", err)
	}
	if driftedPath == "" {
		t.Fatal("hook did not observe a unit temp")
	}
	if _, err := os.Lstat(driftedPath); err != nil {
		t.Fatalf("unverifiable temp was unlinked: %v", err)
	}
}

func TestStabilityWindowSurvivesEarlyWaiterFailure(t *testing.T) {
	ctx := context.Background()
	window := 120 * time.Millisecond
	adapter, manager, _ := newTestAdapter(t)
	if _, err := adapter.Install(ctx); err != nil {
		t.Fatalf("install: %v", err)
	}
	manager.mu.Lock()
	manager.waiterFailures = 1
	manager.mu.Unlock()
	adapter.stabilityWindow = window
	start := time.Now()
	stable, err := adapter.confirmRunningStable(ctx)
	elapsed := time.Since(start)
	if err != nil || !stable {
		t.Fatalf("early waiter run = %v, %v; want stable", stable, err)
	}
	if elapsed < window {
		t.Fatalf("stability proven in %s; the window is %s", elapsed, window)
	}
}

func TestConfirmRunningStableKeepsTypedFailureClass(t *testing.T) {
	ctx := context.Background()
	adapter, manager, _ := newTestAdapter(t)
	if _, err := adapter.Install(ctx); err != nil {
		t.Fatalf("install: %v", err)
	}
	manager.mu.Lock()
	manager.conflictFrom = manager.readCount + 1
	manager.mu.Unlock()
	adapter.stabilityWindow = 200 * time.Millisecond
	stable, err := adapter.confirmRunningStable(ctx)
	if stable || !errors.Is(err, runtimeError(CodeConflict)) {
		t.Fatalf("typed state failure = %v, %v; want conflict", stable, err)
	}
}

func TestObserveAndStopPropagateTypedFailures(t *testing.T) {
	ctx := context.Background()
	t.Run("observe running", func(t *testing.T) {
		adapter, manager, _ := newTestAdapter(t)
		if _, err := adapter.Install(ctx); err != nil {
			t.Fatalf("install: %v", err)
		}
		manager.mu.Lock()
		manager.conflictFrom = manager.readCount + 2
		manager.mu.Unlock()
		if err := adapter.observeRunning(ctx, nil); !errors.Is(err, runtimeError(CodeConflict)) {
			t.Fatalf("observe typed failure = %v; want conflict", err)
		}
	})
	t.Run("stop until not running", func(t *testing.T) {
		adapter, manager, _ := newTestAdapter(t)
		if _, err := adapter.Install(ctx); err != nil {
			t.Fatalf("install: %v", err)
		}
		manager.mu.Lock()
		manager.conflictFrom = manager.readCount + 2
		manager.mu.Unlock()
		if err := adapter.stopUntilNotRunning(ctx); !errors.Is(err, runtimeError(CodeConflict)) {
			t.Fatalf("stop typed failure = %v; want conflict", err)
		}
	})
}

// staleOursHome drives the manager into the stale-ours shape: loaded but the
// canonical unit is gone from disk while the manager still reports it, with an
// unresolved NeedDaemonReload.
func staleOursHome(t *testing.T) (*Adapter, *fakeManager, string) {
	t.Helper()
	ctx := context.Background()
	adapter, manager, home := newTestAdapter(t)
	if _, err := adapter.Install(ctx); err != nil {
		t.Fatalf("install: %v", err)
	}
	if _, err := adapter.Stop(ctx); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if err := os.Remove(filepath.Join(unitDirectoryPath(home), UnitName)); err != nil {
		t.Fatal(err)
	}
	manager.mu.Lock()
	manager.needReload = true
	manager.mu.Unlock()
	return adapter, manager, home
}

func TestLoadedStaleUnitIsFailClosedForNonUninstallOps(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name string
		code Code
		call func(*Adapter) (Result, error)
	}{
		{"install", CodeConflict, func(a *Adapter) (Result, error) { return a.Install(ctx) }},
		{"start", CodeConflict, func(a *Adapter) (Result, error) { return a.Start(ctx) }},
		{"stop", CodeConflict, func(a *Adapter) (Result, error) { return a.Stop(ctx) }},
		{"restart", CodeUnavailable, func(a *Adapter) (Result, error) { return a.Restart(ctx) }},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			adapter, manager, _ := staleOursHome(t)
			before := len(mutationVerbs(manager))
			result, err := testCase.call(adapter)
			if !errors.Is(err, runtimeError(testCase.code)) {
				t.Fatalf("%s = %+v, %v; want %s", testCase.name, result, err, testCase.code)
			}
			if after := mutationVerbs(manager); len(after) != before {
				t.Fatalf("%s mutated stale state: %v", testCase.name, after[before:])
			}
		})
	}
}

func TestStaleUninstallRecoversWithSingleReload(t *testing.T) {
	ctx := context.Background()
	adapter, manager, _ := staleOursHome(t)
	manager.mu.Lock()
	manager.enabled = false
	if err := os.Remove(manager.wantsPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		manager.mu.Unlock()
		t.Fatal(err)
	}
	before := len(manager.calls)
	manager.mu.Unlock()
	result, err := adapter.Uninstall(ctx)
	assertResult(t, result, err, OutcomeUninstalled)
	manager.mu.Lock()
	reloads := 0
	for _, call := range manager.calls[before:] {
		if len(call) >= 2 && call[1] == systemctlDaemonReloadCommand {
			reloads++
		}
	}
	loaded := manager.loaded
	manager.mu.Unlock()
	if reloads != 1 {
		t.Fatalf("stale recovery reloads = %d; want 1", reloads)
	}
	if loaded {
		t.Fatal("manager still loaded after stale recovery")
	}
}

func TestInstallPreflightBlocksRecoveryMutation(t *testing.T) {
	ctx := context.Background()
	t.Run("missing binary", func(t *testing.T) {
		adapter, manager, home := newTestAdapter(t)
		if _, err := adapter.Install(ctx); err != nil {
			t.Fatalf("install: %v", err)
		}
		if _, err := adapter.Stop(ctx); err != nil {
			t.Fatalf("stop: %v", err)
		}
		if err := os.Remove(filepath.Join(home, ".local", "bin", "w8ro")); err != nil {
			t.Fatal(err)
		}
		manager.mu.Lock()
		manager.needReload = true
		manager.mu.Unlock()
		before := len(mutationVerbs(manager))
		if _, err := adapter.Install(ctx); !errors.Is(err, runtimeError(CodeUnavailable)) {
			t.Fatalf("missing binary install = %v; want unavailable", err)
		}
		if after := mutationVerbs(manager); len(after) != before {
			t.Fatalf("preflight mutated state: %v", after[before:])
		}
	})
	t.Run("unsafe exec start path", func(t *testing.T) {
		adapter, manager, home := newTestAdapter(t)
		if _, err := adapter.Install(ctx); err != nil {
			t.Fatalf("install: %v", err)
		}
		if _, err := adapter.Stop(ctx); err != nil {
			t.Fatalf("stop: %v", err)
		}
		adapter.binaryPath = filepath.Join(home, ".local", "bin", "w8ro bad")
		manager.mu.Lock()
		manager.needReload = true
		manager.mu.Unlock()
		before := len(mutationVerbs(manager))
		if _, err := adapter.Install(ctx); !errors.Is(err, runtimeError(CodeInvalid)) {
			t.Fatalf("unsafe path install = %v; want invalid", err)
		}
		if after := mutationVerbs(manager); len(after) != before {
			t.Fatalf("preflight mutated state: %v", after[before:])
		}
	})
}

func TestInstallFinalNeedDaemonReloadDriftIsUncertain(t *testing.T) {
	ctx := context.Background()
	adapter, manager, _ := newTestAdapter(t)
	if _, err := adapter.Install(ctx); err != nil {
		t.Fatalf("install: %v", err)
	}
	if _, err := adapter.Stop(ctx); err != nil {
		t.Fatalf("stop: %v", err)
	}
	manager.mu.Lock()
	manager.needReloadAfterStart = true
	manager.mu.Unlock()
	if _, err := adapter.Install(ctx); !errors.Is(err, runtimeError(CodeUncertain)) {
		t.Fatalf("final need-daemon-reload drift = %v; want uncertain", err)
	}
}

func TestVerifyUnitTempSealPropagatesProbeFailure(t *testing.T) {
	dir := t.TempDir()
	name := unitTempPrefix + "sealprobe"
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("sealed"), 0o600); err != nil {
		t.Fatal(err)
	}
	dirFD, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(dirFD)
	var stat unix.Stat_t
	if err := unix.Fstatat(dirFD, name, &stat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		t.Fatal(err)
	}
	seal := fileIdentity{device: uint64(stat.Dev), inode: uint64(stat.Ino)}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	verified, absent, err := verifyUnitTempSeal(ctx, dirFD, name, seal, os.Geteuid())
	if err == nil || verified || absent {
		t.Fatalf("cancelled probe = %v, %v, %v; want a propagated error", verified, absent, err)
	}
	if _, statErr := os.Lstat(path); statErr != nil {
		t.Fatalf("unverifiable node was removed: %v", statErr)
	}
}

func TestRestartRejectsFailedMutationWhenOldPIDStillRunning(t *testing.T) {
	ctx := context.Background()
	adapter, manager, _ := newTestAdapter(t)
	if _, err := adapter.Install(ctx); err != nil {
		t.Fatalf("install: %v", err)
	}
	exit := 1
	manager.mu.Lock()
	manager.startExit = &exit
	manager.mu.Unlock()
	if _, err := adapter.Restart(ctx); !errors.Is(err, runtimeError(CodeCommandFailed)) {
		t.Fatalf("failed restart with unchanged MainPID = %v; want command_failed", err)
	}
}

func TestCanonicalFragmentAndWantsLinkMatchCanonicalHome(t *testing.T) {
	adapter, _, home := newTestAdapter(t)
	canonicalHome := filepath.Join("/data", home)
	adapter.canonicalUnitPath = unitFilePath(canonicalHome)

	if err := adapter.requireCanonicalFragment(classifyResult{fragmentPath: adapter.canonicalUnitPath}); err != nil {
		t.Fatalf("canonical fragment rejected: %v", err)
	}
	if err := adapter.requireCanonicalFragment(classifyResult{fragmentPath: "/etc/systemd/user/w8ro.service"}); !errors.Is(err, runtimeError(CodeConflict)) {
		t.Fatalf("foreign fragment = %v; want conflict", err)
	}

	wantsDir := filepath.Join(home, ".config", "systemd", "user", wantsDirName)
	if err := os.MkdirAll(wantsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(adapter.canonicalUnitPath, filepath.Join(wantsDir, UnitName)); err != nil {
		t.Fatal(err)
	}
	wantsFD, err := unix.Open(wantsDir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(wantsFD)
	present, err := inspectWantsLink(wantsFD, adapter.unitPath, adapter.canonicalUnitPath)
	if err != nil || !present {
		t.Fatalf("inspectWantsLink(canonical) = %v, %v; want true, nil", present, err)
	}
}

func TestOpenHomeDirectoryRejectsUserOwnedAncestorSymlink(t *testing.T) {
	base := t.TempDir()
	realAnc := filepath.Join(base, "real-anc")
	realHome := filepath.Join(realAnc, "user")
	if err := os.MkdirAll(realHome, 0o700); err != nil {
		t.Fatal(err)
	}
	linkAnc := filepath.Join(base, "link-anc")
	if err := os.Symlink(realAnc, linkAnc); err != nil {
		t.Fatal(err)
	}
	if _, err := openHomeDirectory(filepath.Join(linkAnc, "user")); !errors.Is(err, runtimeError(CodeConflict)) {
		t.Fatalf("user-owned ancestor symlink = %v; want conflict", err)
	}
}

func TestClassifyConvergedAndStopUntilNotRunningPreserveParentCancellation(t *testing.T) {
	t.Run("classifyConverged wait", func(t *testing.T) {
		adapter, manager, _ := newTestAdapter(t)
		if _, err := adapter.Install(context.Background()); err != nil {
			t.Fatalf("install: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		manager.mu.Lock()
		manager.transientRemaining = 5
		manager.onWait = func() { cancel() }
		manager.mu.Unlock()
		_, err := adapter.classifyConverged(ctx, stopConvergenceDeadline)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("classifyConverged cancel during wait = %v; want context.Canceled", err)
		}
		var typed *Error
		if errors.As(err, &typed) {
			t.Fatalf("classifyConverged wrapped cancellation as runtime error: %v", err)
		}
	})

	t.Run("stopUntilNotRunning classify wait", func(t *testing.T) {
		adapter, manager, _ := newTestAdapter(t)
		if _, err := adapter.Install(context.Background()); err != nil {
			t.Fatalf("install: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		manager.mu.Lock()
		manager.transientRemaining = 5
		manager.onWait = func() { cancel() }
		manager.mu.Unlock()
		err := adapter.stopUntilNotRunning(ctx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("stopUntilNotRunning cancel during classify = %v; want context.Canceled", err)
		}
	})

	t.Run("stopUntilNotRunning stop mutation", func(t *testing.T) {
		adapter, manager, _ := newTestAdapter(t)
		if _, err := adapter.Install(context.Background()); err != nil {
			t.Fatalf("install: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		manager.mu.Lock()
		manager.failOnce[systemctlStopCommand] = errors.New("sentinel_interrupted")
		manager.onVerb = func(verb string) {
			if verb == systemctlStopCommand {
				cancel()
			}
		}
		manager.mu.Unlock()
		err := adapter.stopUntilNotRunning(ctx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("stopUntilNotRunning cancel during stop = %v; want context.Canceled", err)
		}
	})

	t.Run("stopUntilNotRunning verify read", func(t *testing.T) {
		adapter, manager, _ := newTestAdapter(t)
		if _, err := adapter.Install(context.Background()); err != nil {
			t.Fatalf("install: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		stopped := false
		manager.mu.Lock()
		manager.stopNoop = true
		manager.onVerb = func(verb string) {
			if verb == systemctlStopCommand {
				stopped = true
				return
			}
			if stopped && verb == systemctlShowCommand {
				cancel()
				manager.failOnce[systemctlShowCommand] = context.Canceled
			}
		}
		manager.mu.Unlock()
		err := adapter.stopUntilNotRunning(ctx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("stopUntilNotRunning cancel during verify read = %v; want context.Canceled", err)
		}
	})

	t.Run("stopUntilNotRunning verify wait", func(t *testing.T) {
		adapter, manager, _ := newTestAdapter(t)
		if _, err := adapter.Install(context.Background()); err != nil {
			t.Fatalf("install: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		manager.mu.Lock()
		manager.stopNoop = true
		manager.onWait = func() { cancel() }
		manager.mu.Unlock()
		err := adapter.stopUntilNotRunning(ctx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("stopUntilNotRunning cancel during verify wait = %v; want context.Canceled", err)
		}
	})

	t.Run("stopUntilNotRunning preserves typed conflict when deadline expires during initial classify", func(t *testing.T) {
		adapter, manager, _ := newTestAdapter(t)
		if _, err := adapter.Install(context.Background()); err != nil {
			t.Fatalf("install: %v", err)
		}
		ctx := newDeadlineTriggerContext(context.Background())
		manager.mu.Lock()
		manager.conflictFrom = manager.readCount + 1
		manager.onVerb = func(verb string) {
			if verb == systemctlShowCommand {
				ctx.trigger()
			}
		}
		manager.mu.Unlock()
		err := adapter.stopUntilNotRunning(ctx)
		if !errors.Is(err, runtimeError(CodeConflict)) {
			t.Fatalf("stopUntilNotRunning deadline+conflict = %v; want conflict", err)
		}
	})

	t.Run("classifyConverged returns canceled on steady read if parent canceled", func(t *testing.T) {
		adapter, manager, _ := newTestAdapter(t)
		if _, err := adapter.Install(context.Background()); err != nil {
			t.Fatalf("install: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		manager.mu.Lock()
		manager.onVerb = func(verb string) {
			if verb == systemctlShowCommand {
				cancel()
			}
		}
		manager.mu.Unlock()
		_, err := adapter.classifyConverged(ctx, stopConvergenceDeadline)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("classifyConverged steady read after parent cancel = %v; want context.Canceled", err)
		}
	})

	t.Run("stopUntilNotRunning returns canceled on steady off read if parent canceled", func(t *testing.T) {
		adapter, manager, _ := newTestAdapter(t)
		if _, err := adapter.Install(context.Background()); err != nil {
			t.Fatalf("install: %v", err)
		}
		if _, err := adapter.Stop(context.Background()); err != nil {
			t.Fatalf("stop: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		manager.mu.Lock()
		manager.onVerb = func(verb string) {
			if verb == systemctlShowCommand {
				cancel()
			}
		}
		manager.mu.Unlock()
		err := adapter.stopUntilNotRunning(ctx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("stopUntilNotRunning steady off after parent cancel = %v; want context.Canceled", err)
		}
	})

	t.Run("stopUntilNotRunning returns canceled on verify off read if parent canceled", func(t *testing.T) {
		adapter, manager, _ := newTestAdapter(t)
		if _, err := adapter.Install(context.Background()); err != nil {
			t.Fatalf("install: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		stopped := false
		manager.mu.Lock()
		manager.onVerb = func(verb string) {
			if verb == systemctlStopCommand {
				stopped = true
				return
			}
			if stopped && verb == systemctlShowCommand {
				cancel()
			}
		}
		manager.mu.Unlock()
		err := adapter.stopUntilNotRunning(ctx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("stopUntilNotRunning verify off after parent cancel = %v; want context.Canceled", err)
		}
	})
}

type deadlineTriggerContext struct {
	context.Context
	done   chan struct{}
	mu     sync.Mutex
	closed bool
	err    error
	stop   func() bool
}

func newDeadlineTriggerContext(parent context.Context) *deadlineTriggerContext {
	if parent == nil {
		parent = context.Background()
	}
	c := &deadlineTriggerContext{
		Context: parent,
		done:    make(chan struct{}),
	}
	if parent.Done() != nil {
		c.mu.Lock()
		c.stop = context.AfterFunc(parent, func() {
			c.finish(parent.Err())
		})
		c.mu.Unlock()
	}
	return c
}

func (c *deadlineTriggerContext) finish(err error) {
	c.mu.Lock()
	if !c.closed {
		c.err = err
		c.closed = true
		close(c.done)
	}
	stop := c.stop
	c.stop = nil
	c.mu.Unlock()
	if stop != nil {
		stop()
	}
}

func (c *deadlineTriggerContext) trigger() {
	c.finish(context.DeadlineExceeded)
}

func (c *deadlineTriggerContext) Done() <-chan struct{} {
	return c.done
}

func (c *deadlineTriggerContext) Err() error {
	c.mu.Lock()
	if c.closed {
		err := c.err
		c.mu.Unlock()
		return err
	}
	parentErr := c.Context.Err()
	if parentErr == nil {
		c.mu.Unlock()
		return nil
	}
	c.err = parentErr
	c.closed = true
	close(c.done)
	stop := c.stop
	c.stop = nil
	c.mu.Unlock()
	if stop != nil {
		stop()
	}
	return parentErr
}

func TestDeadlineTriggerContextParentCancelAndConcurrentTrigger(t *testing.T) {
	t.Run("parent cancel closes done and propagates Err consistently", func(t *testing.T) {
		parent, cancel := context.WithCancel(context.Background())
		ctx := newDeadlineTriggerContext(parent)
		cancel()
		err := ctx.Err()
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("ctx.Err() = %v; want context.Canceled", err)
		}
		select {
		case <-ctx.Done():
		default:
			t.Fatal("Done channel was still open after non-nil Err()")
		}
		ctx.trigger()
		if !errors.Is(ctx.Err(), context.Canceled) {
			t.Fatalf("trigger after parent cancel overwrote Err: %v", ctx.Err())
		}
	})

	t.Run("concurrent trigger and parent cancel close done once with immutable Err", func(t *testing.T) {
		parent, cancel := context.WithCancel(context.Background())
		ctx := newDeadlineTriggerContext(parent)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			ctx.trigger()
		}()
		go func() {
			defer wg.Done()
			cancel()
		}()
		wg.Wait()
		firstErr := ctx.Err()
		if !errors.Is(firstErr, context.DeadlineExceeded) && !errors.Is(firstErr, context.Canceled) {
			t.Fatalf("unexpected Err after concurrent trigger/cancel: %v", firstErr)
		}
		select {
		case <-ctx.Done():
		default:
			t.Fatal("done channel was not closed")
		}
		if secondErr := ctx.Err(); secondErr != firstErr {
			t.Fatalf("Err changed across reads: first=%v second=%v", firstErr, secondErr)
		}
	})
}
