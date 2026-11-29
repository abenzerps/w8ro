package runtime

import (
	"context"
	"errors"
	"io"
	"os/exec"
	"reflect"
	"sync"
	"syscall"
	"time"
)

const (
	// commandTerminationGrace bounds the owned process-group shutdown. The
	// escalation to SIGKILL is applied at this deadline even when the direct
	// child already exited, because a pipe-holding descendant may outlive it.
	commandTerminationGrace  = 2 * time.Second
	commandGroupPollInterval = 10 * time.Millisecond
)

type CommandResult struct {
	ExitCode int
	Output   []byte
}

func (result *CommandResult) dispose() {
	if result == nil {
		return
	}
	clear(result.Output)
	result.Output = nil
	result.ExitCode = 0
}

// CommandPort is the consumer-owned system command execution boundary. Output
// is caller-owned and must be bounded to maxCommandOutput.
type CommandPort interface {
	Run(context.Context, []string) (CommandResult, error)
}

// systemCommandPort executes one fixed absolute system tool. The consumer owns
// the argument vector; the port owns only the executable path binding.
type systemCommandPort struct {
	path       string
	grace      time.Duration
	signal     func(int, syscall.Signal) error
	afterStart func()
}

func (port *systemCommandPort) Run(
	ctx context.Context,
	arguments []string,
) (CommandResult, error) {
	if ctx == nil || len(arguments) == 0 || port == nil || port.path == "" {
		return CommandResult{}, errCommandInvalid
	}
	if err := ctx.Err(); err != nil {
		return CommandResult{}, err
	}
	args := append([]string(nil), arguments...)
	command := exec.CommandContext(ctx, port.path, args...)
	var output boundedCommandOutput
	command.Stdout = &output
	command.Stderr = &output
	owned, startErr := startOwnedProcess(
		ctx,
		command,
		port.grace,
		port.signal,
		port.afterStart,
	)
	if startErr != nil {
		output.dispose()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return CommandResult{}, ctxErr
		}
		return CommandResult{}, errCommandExecution
	}
	waitErr := command.Wait()
	cleanupErr := owned.finish(ctx, waitErr)
	if output.overflow {
		output.dispose()
		return CommandResult{}, errCommandOutputTooLarge
	}
	if cleanupErr != nil {
		output.dispose()
		return CommandResult{}, errCommandCleanup
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		output.dispose()
		return CommandResult{}, ctxErr
	}
	if waitErr == nil {
		return CommandResult{Output: output.take()}, nil
	}
	if errors.Is(waitErr, exec.ErrWaitDelay) {
		output.dispose()
		return CommandResult{}, errCommandExecution
	}
	var exitError *exec.ExitError
	if errors.As(waitErr, &exitError) {
		return CommandResult{
			ExitCode: exitError.ExitCode(),
			Output:   output.take(),
		}, nil
	}
	output.dispose()
	return CommandResult{}, errCommandExecution
}

// ownedProcess owns one direct child and its isolated process group. A single
// watcher goroutine owns every group signal: on shutdown it sends SIGTERM to
// the group, waits the bounded grace and escalates with SIGKILL to the group.
// Cleanup completion never depends on the direct child's exit: the escalation
// step runs on every initiated sequence, and the terminating side joins the
// watcher before returning. Manager-owned processes (systemd/launchd units and
// the gateway they start) are not descendants of the owned command and can
// never enter this group.
type ownedProcess struct {
	pgid   int
	grace  time.Duration
	signal func(int, syscall.Signal) error

	trigger     chan struct{}
	triggerOnce sync.Once
	released    chan struct{}
	watcherDone chan struct{}
	// waitDone is closed by the single wait owner once the direct child has
	// been reaped; the cleanup probe only runs after it.
	waitDone chan struct{}

	mu         sync.Mutex
	cleanupErr error
}

// startOwnedProcess starts the command with its own process group and a single
// shutdown owner. Cmd.Cancel is cleared so no independent TERM chain is
// started; the watcher is the only sender of group signals. WaitDelay still
// bounds the direct child and the pipe closure at the same grace, but it is
// not the owned group cleanup and never replaces it.
func startOwnedProcess(
	ctx context.Context,
	command *exec.Cmd,
	grace time.Duration,
	signal func(int, syscall.Signal) error,
	afterStart func(),
) (*ownedProcess, error) {
	if grace <= 0 {
		grace = commandTerminationGrace
	}
	if signal == nil {
		signal = syscall.Kill
	}
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	command.Cancel = nil
	command.WaitDelay = grace
	if err := command.Start(); err != nil {
		return nil, err
	}
	owned := &ownedProcess{
		pgid:        command.Process.Pid,
		grace:       grace,
		signal:      signal,
		trigger:     make(chan struct{}),
		released:    make(chan struct{}),
		watcherDone: make(chan struct{}),
		waitDone:    make(chan struct{}),
	}
	if afterStart != nil {
		afterStart()
	}
	go owned.watch(ctx)
	return owned, nil
}

func (owned *ownedProcess) initiate() {
	owned.triggerOnce.Do(func() {
		close(owned.trigger)
	})
}

func (owned *ownedProcess) watch(ctx context.Context) {
	defer close(owned.watcherDone)
	select {
	case <-ctx.Done():
		owned.initiate()
	case <-owned.trigger:
	case <-owned.released:
		select {
		case <-owned.trigger:
		default:
			return
		}
	}
	owned.cleanup()
}

// cleanup runs the single owned-group shutdown sequence. Every non-ESRCH
// signal failure, including a permission failure, is cleanup uncertainty and
// is recorded; a later result never silently clears an earlier uncertainty,
// and uncertainty is never converted into success.
//
// The group emptiness probe runs only after the wait owner has reaped the
// direct child: before that, signalling the group cannot distinguish our own
// exiting child (an unreaped zombie-only group reports a permission failure on
// Darwin, which is not absence evidence), and the grace escalation already
// covers that window.
func (owned *ownedProcess) cleanup() {
	if err := owned.signal(-owned.pgid, syscall.SIGTERM); err != nil &&
		!errors.Is(err, syscall.ESRCH) {
		owned.recordCleanupError(err)
	}
	deadline := time.NewTimer(owned.grace)
	defer deadline.Stop()
	ticker := time.NewTicker(commandGroupPollInterval)
	defer ticker.Stop()
wait:
	for {
		select {
		case <-deadline.C:
			break wait
		case <-ticker.C:
			select {
			case <-owned.waitDone:
			default:
				continue
			}
			probeErr := owned.signal(-owned.pgid, 0)
			switch {
			case probeErr == nil:
			case errors.Is(probeErr, syscall.ESRCH):
				break wait
			default:
				owned.recordCleanupError(probeErr)
				break wait
			}
		}
	}
	if err := owned.signal(-owned.pgid, syscall.SIGKILL); err != nil &&
		!errors.Is(err, syscall.ESRCH) {
		owned.recordCleanupError(err)
	}
}

// groupPresent reports whether a member of the owned group remains. A signal
// failure other than ESRCH, including a permission failure, is not absence or
// stopped-process evidence and is surfaced to the caller as an error.
func (owned *ownedProcess) groupPresent() (bool, error) {
	err := owned.signal(-owned.pgid, 0)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, syscall.ESRCH):
		return false, nil
	default:
		return true, err
	}
}

func (owned *ownedProcess) recordCleanupError(err error) {
	if err == nil {
		return
	}
	owned.mu.Lock()
	defer owned.mu.Unlock()
	if owned.cleanupErr == nil {
		owned.cleanupErr = err
	}
}

// finish joins the direct-child wait with the owned cleanup. The direct child
// has just been reaped by the single wait owner, which releases the cleanup
// probe. A canceled context or an ErrWaitDelay completion always initiates the
// cleanup sequence; a plain completion initiates it only when members of the
// owned group remain. It returns the recorded cleanup error, if any, after the
// watcher joined.
func (owned *ownedProcess) finish(ctx context.Context, waitErr error) error {
	close(owned.waitDone)
	var needsCleanup bool
	if ctx.Err() != nil || errors.Is(waitErr, exec.ErrWaitDelay) {
		needsCleanup = true
	} else {
		present, err := owned.groupPresent()
		if err != nil {
			owned.recordCleanupError(err)
			needsCleanup = true
		} else {
			needsCleanup = present
		}
	}
	if needsCleanup {
		owned.initiate()
	}
	close(owned.released)
	<-owned.watcherDone
	owned.mu.Lock()
	defer owned.mu.Unlock()
	return owned.cleanupErr
}

var (
	errCommandInvalid        = errors.New("runtime_command_invalid")
	errCommandExecution      = errors.New("runtime_command_execution_failed")
	errCommandOutputTooLarge = errors.New("runtime_command_output_too_large")
	errCommandCleanup        = errors.New("runtime_command_cleanup_failed")
)

type boundedCommandOutput struct {
	value    []byte
	overflow bool
}

func (output *boundedCommandOutput) Write(value []byte) (int, error) {
	if output.overflow {
		return len(value), nil
	}
	remaining := maxCommandOutput - len(output.value)
	if len(value) > remaining {
		if remaining > 0 {
			output.value = append(output.value, value[:remaining]...)
		}
		output.overflow = true
		return len(value), nil
	}
	output.value = append(output.value, value...)
	return len(value), nil
}

func (output *boundedCommandOutput) take() []byte {
	value := output.value
	output.value = nil
	return value
}

func (output *boundedCommandOutput) dispose() {
	clear(output.value)
	output.value = nil
	output.overflow = false
}

func nilPort(value CommandPort) bool {
	if value == nil {
		return true
	}
	reflected := reflect.ValueOf(value)
	switch reflected.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map,
		reflect.Pointer, reflect.Slice:
		return reflected.IsNil()
	default:
		return false
	}
}

func mapCommandError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return runtimeError(CodeCommandFailed)
}

var _ io.Writer = (*boundedCommandOutput)(nil)
