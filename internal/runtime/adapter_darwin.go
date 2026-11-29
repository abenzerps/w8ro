//go:build darwin

package runtime

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"
)

type Adapter struct {
	home               string
	launchAgentsPath   string
	plistPath          string
	binaryPath         string
	domainTarget       string
	serviceTarget      string
	uid                int
	command            CommandPort
	mu                 sync.Mutex
	link               func(string, string) error
	remove             func(string) error
	syncFile           func(*os.File) error
	syncDir            func(string) error
	beforePublish      func()
	beforeRemove       func()
	commandOutputLimit int
}

func New(command CommandPort) (*Adapter, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, runtimeError(CodeUnavailable)
	}
	return newAdapter(home, os.Getuid(), command)
}

func newAdapter(home string, uid int, command CommandPort) (*Adapter, error) {
	if nilPort(command) || uid < 0 || !validHomePath(home) {
		return nil, runtimeError(CodeInvalid)
	}
	launchAgentsPath := filepath.Join(home, "Library", "LaunchAgents")
	plistPath := filepath.Join(launchAgentsPath, PlistName)
	binaryPath := filepath.Join(home, ".local", "bin", "w8ro")
	if !validAbsolutePath(launchAgentsPath) ||
		!validAbsolutePath(plistPath) ||
		!validAbsolutePath(binaryPath) {
		return nil, runtimeError(CodeInvalid)
	}
	return &Adapter{
		home:               home,
		launchAgentsPath:   launchAgentsPath,
		plistPath:          plistPath,
		binaryPath:         binaryPath,
		domainTarget:       "gui/" + strconv.Itoa(uid),
		serviceTarget:      "gui/" + strconv.Itoa(uid) + "/" + Label,
		uid:                uid,
		command:            command,
		link:               os.Link,
		remove:             os.Remove,
		syncFile:           func(file *os.File) error { return file.Sync() },
		syncDir:            syncDirectory,
		commandOutputLimit: maxCommandOutput,
	}, nil
}

func (adapter *Adapter) Install(ctx context.Context) (Result, error) {
	if err := adapter.validate(ctx); err != nil {
		return Result{}, err
	}
	adapter.mu.Lock()
	defer adapter.mu.Unlock()

	if err := adapter.validateBinary(); err != nil {
		return Result{}, err
	}
	presence, _, err := adapter.inspectPlist(ctx)
	if err != nil {
		return Result{}, err
	}
	if presence == plistExact {
		return adapter.convergeExistingPlist(ctx)
	}
	if err := adapter.ensureLaunchAgentsDirectory(ctx); err != nil {
		return Result{}, err
	}
	created, err := adapter.publishPlist(ctx)
	if err != nil {
		return Result{}, err
	}
	if !created {
		return adapter.convergeExistingPlist(ctx)
	}
	if err := adapter.runMutation(ctx, "bootstrap", adapter.domainTarget, adapter.plistPath); err != nil {
		return Result{}, err
	}
	if err := adapter.requireStatus(ctx, StatusInstalledLoadedRunning); err != nil {
		return Result{}, err
	}
	return Result{Outcome: OutcomeInstalled}, nil
}

func (adapter *Adapter) convergeExistingPlist(ctx context.Context) (Result, error) {
	status, err := adapter.statusWithRetry(ctx, stopStatusConvergenceDeadline)
	if err != nil {
		return Result{}, err
	}
	switch status {
	case StatusInstalledLoadedRunning:
		return Result{Outcome: OutcomeAlreadyInstalled}, nil
	case StatusInstalledLoadedNotRunning:
		if err := adapter.runBootout(ctx); err != nil {
			return Result{}, err
		}
		fallthrough
	case StatusInstalledNotLoaded:
		if err := adapter.runMutation(ctx, "bootstrap", adapter.domainTarget, adapter.plistPath); err != nil {
			return Result{}, err
		}
		if err := adapter.requireStatus(ctx, StatusInstalledLoadedRunning); err != nil {
			return Result{}, err
		}
		return Result{Outcome: OutcomeInstalled}, nil
	default:
		return Result{}, runtimeError(CodeUncertain)
	}
}

func (adapter *Adapter) Start(ctx context.Context) (Result, error) {
	if err := adapter.validate(ctx); err != nil {
		return Result{}, err
	}
	adapter.mu.Lock()
	defer adapter.mu.Unlock()

	status, err := adapter.statusWithRetry(ctx, stopStatusConvergenceDeadline)
	if err != nil {
		return Result{}, err
	}
	switch status {
	case StatusNotInstalled:
		return Result{}, runtimeError(CodeUnavailable)
	case StatusInstalledLoadedRunning:
		return Result{Outcome: OutcomeAlreadyRunning}, nil
	case StatusInstalledLoadedNotRunning:
		if err := adapter.runBootout(ctx); err != nil {
			return Result{}, err
		}
		fallthrough
	case StatusInstalledNotLoaded:
		err = adapter.runMutation(ctx, "bootstrap", adapter.domainTarget, adapter.plistPath)
	default:
		return Result{}, runtimeError(CodeUncertain)
	}
	if err != nil {
		return Result{}, err
	}
	if err := adapter.requireStatus(ctx, StatusInstalledLoadedRunning); err != nil {
		return Result{}, err
	}
	return Result{Outcome: OutcomeStarted}, nil
}

func (adapter *Adapter) Stop(ctx context.Context) (Result, error) {
	if err := adapter.validate(ctx); err != nil {
		return Result{}, err
	}
	adapter.mu.Lock()
	defer adapter.mu.Unlock()

	status, err := adapter.statusWithRetry(ctx, stopStatusConvergenceDeadline)
	if err != nil {
		return Result{}, err
	}
	switch status {
	case StatusNotInstalled, StatusInstalledNotLoaded:
		return Result{Outcome: OutcomeAlreadyStopped}, nil
	case StatusInstalledLoadedRunning, StatusInstalledLoadedNotRunning:
		if err := adapter.runBootout(ctx); err != nil {
			return Result{}, err
		}
	default:
		return Result{}, runtimeError(CodeUncertain)
	}
	return Result{Outcome: OutcomeStopped}, nil
}

func (adapter *Adapter) Restart(ctx context.Context) (Result, error) {
	if err := adapter.validate(ctx); err != nil {
		return Result{}, err
	}
	adapter.mu.Lock()
	defer adapter.mu.Unlock()

	status, err := adapter.statusWithRetry(ctx, stopStatusConvergenceDeadline)
	if err != nil {
		return Result{}, err
	}
	switch status {
	case StatusNotInstalled:
		return Result{}, runtimeError(CodeUnavailable)
	case StatusInstalledLoadedRunning, StatusInstalledLoadedNotRunning:
		if err := adapter.runBootout(ctx); err != nil {
			return Result{}, err
		}
		fallthrough
	case StatusInstalledNotLoaded:
		err = adapter.runMutation(ctx, "bootstrap", adapter.domainTarget, adapter.plistPath)
	default:
		return Result{}, runtimeError(CodeUncertain)
	}
	if err != nil {
		return Result{}, err
	}
	if err := adapter.requireStatus(ctx, StatusInstalledLoadedRunning); err != nil {
		return Result{}, err
	}
	return Result{Outcome: OutcomeRestarted}, nil
}

func (adapter *Adapter) Status(ctx context.Context) (StatusReport, error) {
	if err := adapter.validate(ctx); err != nil {
		return StatusReport{}, err
	}
	adapter.mu.Lock()
	defer adapter.mu.Unlock()
	status, err := adapter.statusLocked(ctx)
	if err != nil {
		return StatusReport{}, err
	}
	return StatusReport{Lifecycle: status}, nil
}

func (adapter *Adapter) Uninstall(ctx context.Context) (Result, error) {
	if err := adapter.validate(ctx); err != nil {
		return Result{}, err
	}
	adapter.mu.Lock()
	defer adapter.mu.Unlock()

	status, err := adapter.statusWithRetry(ctx, stopStatusConvergenceDeadline)
	if err != nil {
		return Result{}, err
	}
	if status == StatusNotInstalled {
		return Result{Outcome: OutcomeAlreadyUninstalled}, nil
	}
	if status == StatusInstalledLoadedRunning || status == StatusInstalledLoadedNotRunning {
		if err := adapter.runBootout(ctx); err != nil {
			return Result{}, err
		}
	}
	if err := adapter.removePlist(ctx); err != nil {
		return Result{}, err
	}
	if err := adapter.requireStatusWithin(ctx, StatusNotInstalled, stopStatusConvergenceDeadline); err != nil {
		return Result{}, err
	}
	return Result{Outcome: OutcomeUninstalled}, nil
}

func (adapter *Adapter) validate(ctx context.Context) error {
	if adapter == nil || ctx == nil || nilPort(adapter.command) ||
		adapter.uid < 0 || !validHomePath(adapter.home) ||
		!validAbsolutePath(adapter.launchAgentsPath) ||
		!validAbsolutePath(adapter.plistPath) ||
		!validAbsolutePath(adapter.binaryPath) ||
		adapter.domainTarget != "gui/"+strconv.Itoa(adapter.uid) ||
		adapter.serviceTarget != adapter.domainTarget+"/"+Label ||
		adapter.commandOutputLimit <= 0 ||
		adapter.commandOutputLimit > maxCommandOutput ||
		adapter.link == nil || adapter.remove == nil ||
		adapter.syncFile == nil || adapter.syncDir == nil {
		return runtimeError(CodeInvalid)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return nil
}

// AdmitBinary runs the read-only binary admission of the mutating operations
// without composing or touching the service state. It preserves the receiver
// and context validation and the existing binary-permission contract.
func (adapter *Adapter) AdmitBinary(ctx context.Context) error {
	if err := adapter.validate(ctx); err != nil {
		return err
	}
	return adapter.validateBinary()
}

func (adapter *Adapter) statusLocked(ctx context.Context) (LifecycleStatus, error) {
	read := adapter.readStatusLocked(ctx)
	return read.status, read.err
}

type statusReadDisposition uint8

const (
	statusReadSucceeded statusReadDisposition = iota + 1
	statusReadTransient
	statusReadTerminal
)

type statusReadResult struct {
	status      LifecycleStatus
	disposition statusReadDisposition
	err         error
}

func successfulStatusRead(status LifecycleStatus) statusReadResult {
	return statusReadResult{status: status, disposition: statusReadSucceeded}
}

func transientStatusRead(err error) statusReadResult {
	return statusReadResult{disposition: statusReadTransient, err: err}
}

func terminalStatusRead(err error) statusReadResult {
	return statusReadResult{disposition: statusReadTerminal, err: err}
}

func (adapter *Adapter) readStatusLocked(ctx context.Context) statusReadResult {
	presence, _, err := adapter.inspectPlist(ctx)
	if err != nil {
		return terminalStatusRead(err)
	}
	result, err := adapter.runCommand(ctx, "print", adapter.serviceTarget)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return terminalStatusRead(err)
		}
		return transientStatusRead(err)
	}
	defer result.dispose()

	switch result.ExitCode {
	case notLoadedExitCode:
		if presence == plistAbsent {
			return successfulStatusRead(StatusNotInstalled)
		}
		return successfulStatusRead(StatusInstalledNotLoaded)
	case 0:
		if presence == plistAbsent {
			return terminalStatusRead(runtimeError(CodeConflict))
		}
		running, err := parseLaunchctlState(result.Output)
		if err != nil {
			return transientStatusRead(err)
		}
		if running {
			return successfulStatusRead(StatusInstalledLoadedRunning)
		}
		return successfulStatusRead(StatusInstalledLoadedNotRunning)
	default:
		return transientStatusRead(runtimeError(CodeCommandFailed))
	}
}

const (
	statusConvergenceDeadline     = 5 * time.Second
	stopStatusConvergenceDeadline = 10 * time.Second
	statusConvergenceInterval     = 50 * time.Millisecond
	bootoutInProgressExitCode     = 36
	bootoutNotFoundExitCode       = 3
)

func (adapter *Adapter) requireStatus(ctx context.Context, expected LifecycleStatus) error {
	return adapter.requireStatusWithin(ctx, expected, statusConvergenceDeadline)
}

func (adapter *Adapter) statusWithRetry(
	ctx context.Context,
	deadline time.Duration,
) (LifecycleStatus, error) {
	convergenceCtx, cancel := context.WithTimeout(ctx, deadline)
	defer cancel()

	for {
		read := adapter.readStatusLocked(convergenceCtx)
		switch read.disposition {
		case statusReadSucceeded:
			return read.status, nil
		case statusReadTerminal:
			if parentErr := ctx.Err(); parentErr != nil {
				return "", parentErr
			}
			if convergenceCtx.Err() != nil {
				return "", runtimeError(CodeUncertain)
			}
			if read.err != nil {
				return "", read.err
			}
			return "", runtimeError(CodeUncertain)
		case statusReadTransient:
		default:
			return "", runtimeError(CodeUncertain)
		}
		if err := adapter.waitForRuntimeStatus(convergenceCtx); err != nil {
			if parentErr := ctx.Err(); parentErr != nil {
				return "", parentErr
			}
			return "", runtimeError(CodeUncertain)
		}
	}
}

func (adapter *Adapter) requireStatusWithin(
	ctx context.Context,
	expected LifecycleStatus,
	deadline time.Duration,
) error {
	convergenceCtx, cancel := context.WithTimeout(ctx, deadline)
	defer cancel()

	for {
		read := adapter.readStatusLocked(convergenceCtx)
		switch read.disposition {
		case statusReadSucceeded:
			if read.status == expected {
				return nil
			}
			if !statusCanConverge(read.status, expected) {
				return runtimeError(CodeUncertain)
			}
		case statusReadTerminal:
			if parentErr := ctx.Err(); parentErr != nil {
				return parentErr
			}
			if convergenceCtx.Err() != nil {
				return runtimeError(CodeUncertain)
			}
			if read.err != nil {
				return read.err
			}
			return runtimeError(CodeUncertain)
		case statusReadTransient:
		default:
			return runtimeError(CodeUncertain)
		}
		if err := adapter.waitForRuntimeStatus(convergenceCtx); err != nil {
			if parentErr := ctx.Err(); parentErr != nil {
				return parentErr
			}
			return runtimeError(CodeUncertain)
		}
	}
}

func statusCanConverge(status, expected LifecycleStatus) bool {
	switch expected {
	case StatusInstalledLoadedRunning:
		return status == StatusInstalledNotLoaded ||
			status == StatusInstalledLoadedNotRunning
	case StatusInstalledNotLoaded:
		return status == StatusInstalledLoadedRunning ||
			status == StatusInstalledLoadedNotRunning
	default:
		return false
	}
}

func (adapter *Adapter) waitForRuntimeStatus(ctx context.Context) error {
	if waiter, ok := adapter.command.(statusConvergenceWaiter); ok {
		return waiter.waitForRuntimeStatus(ctx, statusConvergenceInterval)
	}
	timer := time.NewTimer(statusConvergenceInterval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (adapter *Adapter) runBootout(ctx context.Context) error {
	result, err := adapter.runCommand(ctx, "bootout", adapter.serviceTarget)
	if err != nil {
		return err
	}
	defer result.dispose()
	switch result.ExitCode {
	case 0, bootoutInProgressExitCode, bootoutNotFoundExitCode:
	default:
		return runtimeError(CodeCommandFailed)
	}
	return adapter.requireStatusWithin(ctx, StatusInstalledNotLoaded, stopStatusConvergenceDeadline)
}

func (adapter *Adapter) runMutation(ctx context.Context, arguments ...string) error {
	result, err := adapter.runCommand(ctx, arguments...)
	if err != nil {
		return err
	}
	defer result.dispose()
	if result.ExitCode != 0 {
		return runtimeError(CodeCommandFailed)
	}
	return nil
}

func (adapter *Adapter) runCommand(ctx context.Context, arguments ...string) (CommandResult, error) {
	if err := ctx.Err(); err != nil {
		return CommandResult{}, err
	}
	copied := append([]string(nil), arguments...)
	result, err := adapter.command.Run(ctx, copied)
	for index := range copied {
		copied[index] = ""
	}
	if err != nil {
		result.dispose()
		return CommandResult{}, mapCommandError(err)
	}
	if result.ExitCode < 0 || len(result.Output) > adapter.commandOutputLimit {
		result.dispose()
		return CommandResult{}, runtimeError(CodeCommandFailed)
	}
	return result, nil
}

func parseLaunchctlState(output []byte) (bool, error) {
	var state []byte
	prefix := []byte("\tstate =")
	for _, rawLine := range bytes.Split(output, []byte{'\n'}) {
		if !bytes.HasPrefix(rawLine, prefix) {
			continue
		}
		if state != nil {
			return false, runtimeError(CodeCommandFailed)
		}
		state = bytes.TrimSpace(bytes.TrimPrefix(rawLine, prefix))
	}
	if len(state) == 0 || len(state) > 64 {
		return false, runtimeError(CodeCommandFailed)
	}
	for _, character := range state {
		if (character < 'a' || character > 'z') &&
			character != ' ' && character != '-' && character != '_' {
			return false, runtimeError(CodeCommandFailed)
		}
	}
	return bytes.Equal(state, []byte("running")), nil
}

// Load bootstraps an existing canonical job without requiring it to run.
// The caller owns the bounded observation window and readiness verification.
func (adapter *Adapter) Load(ctx context.Context) (StatusReport, error) {
	if err := adapter.validate(ctx); err != nil {
		return StatusReport{}, err
	}
	adapter.mu.Lock()
	defer adapter.mu.Unlock()
	if err := adapter.validateBinary(); err != nil {
		return StatusReport{}, err
	}
	status, err := adapter.statusWithRetry(ctx, stopStatusConvergenceDeadline)
	if err != nil {
		return StatusReport{}, err
	}
	switch status {
	case StatusInstalledNotLoaded:
		if err := adapter.runMutation(ctx, "bootstrap", adapter.domainTarget, adapter.plistPath); err != nil {
			return StatusReport{}, err
		}
	case StatusInstalledLoadedNotRunning, StatusInstalledLoadedRunning:
	default:
		return StatusReport{}, runtimeError(CodeUnavailable)
	}
	status, err = adapter.statusWithRetry(ctx, stopStatusConvergenceDeadline)
	if err != nil {
		return StatusReport{}, err
	}
	if status != StatusInstalledLoadedNotRunning && status != StatusInstalledLoadedRunning {
		return StatusReport{}, runtimeError(CodeCommandFailed)
	}
	return StatusReport{Lifecycle: status}, nil
}
