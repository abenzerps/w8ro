package runtime

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// These tests exercise the owned process-group cleanup of the command
// boundary with real /bin/sh children, real process groups and real signals.
// The owned group only ever contains descendants of the owned command and the
// separate sentinel process stands in for a manager-owned process that must
// never be touched.
//
// Cancellation is issued through a bounded handshake: the hook records a
// handshake timeout, cancels the operation and lets the owned command finish
// its Wait, cleanup and watcher join before the test surfaces the timeout. An
// early Fatal inside the hook would leave the command's ownership
// undischarged, so the handshake never fails the test from that point.

func ownedCommandPort(grace time.Duration) *systemCommandPort {
	return &systemCommandPort{path: "/bin/sh", grace: grace}
}

// descendantSpawnScript spawns a real independent descendant: the subshell
// execs a fresh shell, so the descendant has its own PID (recording it through
// $$) instead of inheriting the parent shell's PID. The descendant installs a
// TERM-ignoring trap, records its PID, completes a readiness handshake and
// then keeps the inherited output pipe open. The parent records the $! job PID
// and waits for the handshake before it continues.
func descendantSpawnScript() string {
	return `( exec /bin/sh -c 'trap "" TERM; echo $$ > "$1/descendant.pid";` +
		` : > "$1/descendant.ready"; while :; do sleep 30; done' sh "$1" ) &` +
		` echo $! > "$1/descendant-job.pid";` +
		` while [ ! -f "$1/descendant.ready" ]; do sleep 0.01; done;`
}

func readOwnedPIDFile(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		raw, err := os.ReadFile(path)
		if err == nil {
			pid, conversionErr := strconv.Atoi(strings.TrimSpace(string(raw)))
			if conversionErr == nil && pid > 0 {
				return pid
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("pid file %q was not written", path)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// handshakeResult records whether the handshake files appeared before the
// bounded timeout, and provides synchronization for phased readiness barriers.
type handshakeResult struct {
	mu           sync.Mutex
	timedOut     bool
	cleanupStart time.Time
	barrierCh    chan struct{}
	barrierOnce  sync.Once
}

func (result *handshakeResult) timedOutFlag() bool {
	result.mu.Lock()
	defer result.mu.Unlock()
	return result.timedOut
}

func (result *handshakeResult) recordTimeout() {
	result.mu.Lock()
	defer result.mu.Unlock()
	result.timedOut = true
}

func (result *handshakeResult) markCleanupStart() {
	result.mu.Lock()
	defer result.mu.Unlock()
	result.cleanupStart = time.Now()
}

func (result *handshakeResult) cleanupDuration() time.Duration {
	result.mu.Lock()
	defer result.mu.Unlock()
	if result.cleanupStart.IsZero() {
		return 0
	}
	return time.Since(result.cleanupStart)
}

func (result *handshakeResult) barrierChan() <-chan struct{} {
	result.mu.Lock()
	defer result.mu.Unlock()
	if result.barrierCh == nil {
		result.barrierCh = make(chan struct{})
	}
	return result.barrierCh
}

func (result *handshakeResult) signalBarrier() {
	result.mu.Lock()
	if result.barrierCh == nil {
		result.barrierCh = make(chan struct{})
	}
	ch := result.barrierCh
	result.mu.Unlock()
	result.barrierOnce.Do(func() {
		close(ch)
	})
}

func (result *handshakeResult) waitBarrier(ctx context.Context) error {
	ch := result.barrierChan()
	select {
	case <-ch:
		return ctx.Err()
	case <-ctx.Done():
		return ctx.Err()
	}
}

func isPIDFileReady(path string) bool {
	raw, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	content := string(raw)
	if !strings.HasSuffix(content, "\n") {
		return false
	}
	trimmed := strings.TrimSpace(content)
	if len(trimmed) == 0 {
		return false
	}
	pid, err := strconv.Atoi(trimmed)
	return err == nil && pid > 0
}

// handshakeHook returns an afterStart hook that cancels the operation once
// every handshake file exists, or after the bounded timeout. The timeout is
// recorded and the cancellation still happens, so the owned command always
// completes its Wait, cleanup and watcher join.
func handshakeHook(
	result *handshakeResult,
	timeout time.Duration,
	paths []string,
	cancel context.CancelFunc,
) func() {
	return func() {
		deadline := time.Now().Add(timeout)
		for {
			ready := true
			hasPID := false
			pidReady := false
			missingNonPID := false
			for _, path := range paths {
				if strings.HasSuffix(path, ".pid") {
					hasPID = true
					if isPIDFileReady(path) {
						pidReady = true
					} else {
						ready = false
					}
				} else {
					if _, err := os.Stat(path); err != nil {
						ready = false
						missingNonPID = true
					}
				}
			}
			if hasPID && pidReady && missingNonPID {
				result.signalBarrier()
			}
			if ready {
				break
			}
			if time.Now().After(deadline) {
				result.recordTimeout()
				break
			}
			time.Sleep(2 * time.Millisecond)
		}
		result.markCleanupStart()
		cancel()
	}
}

// waitForOwnedProcessNotRunning treats ESRCH and, on Linux, a zombie state as
// "no longer running" for an owned process. A re-parented descendant is not
// reaped by this test and no reap guarantee is claimed for it.
func waitForOwnedProcessNotRunning(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		probeErr := syscall.Kill(pid, 0)
		if errors.Is(probeErr, syscall.ESRCH) {
			return
		}
		if probeErr == nil && ownedProcessIsZombie(pid) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("owned process %d is still running after cleanup", pid)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// runOwnedHandshakeScript runs one owned script whose cancellation is issued
// once every handshake file exists. A handshake timeout is surfaced only
// after Run has completed the Wait and cleanup ownership.
func runOwnedHandshakeScript(
	t *testing.T,
	port *systemCommandPort,
	temp string,
	handshakes []string,
	script string,
) (time.Duration, error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := &handshakeResult{}
	port.afterStart = handshakeHook(result, 2*time.Second, handshakes, cancel)
	_, err := port.Run(ctx, []string{"-c", script, "sh", temp})
	if result.timedOutFlag() {
		t.Fatalf("handshake files were not written before the bounded timeout")
	}
	return result.cleanupDuration(), err
}

// startManagerOwnedSentinel starts a directly exec'd process in an unrelated
// group; no shell wrapper can leave an unowned descendant behind.
func startManagerOwnedSentinel(t *testing.T) *exec.Cmd {
	t.Helper()
	sentinel := exec.Command("/bin/sleep", "30")
	sentinel.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := sentinel.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = sentinel.Process.Kill()
		_, _ = sentinel.Process.Wait()
	})
	return sentinel
}

func assertManagerOwnedSentinelAlive(t *testing.T, sentinel *exec.Cmd) {
	t.Helper()
	if err := sentinel.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("manager-owned sentinel was affected by owned cleanup: %v", err)
	}
}

// A direct child that ignores SIGTERM survives the TERM phase and is escalated
// to the owned group SIGKILL at the bounded grace.
func TestOwnedCommandTermIgnoringChildIsGroupKilled(t *testing.T) {
	temp := t.TempDir()
	pidPath := filepath.Join(temp, "parent.pid")
	readyPath := filepath.Join(temp, "parent.ready")
	port := ownedCommandPort(200 * time.Millisecond)
	cleanupDuration, err := runOwnedHandshakeScript(
		t,
		port,
		temp,
		[]string{readyPath, pidPath},
		`trap '' TERM; echo $$ > "$1/parent.pid"; : > "$1/parent.ready";`+
			` while :; do sleep 30; done`,
	)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("run result = %v; want context canceled", err)
	}
	if cleanupDuration > 3*time.Second {
		t.Fatalf("group cleanup was not bounded: %s", cleanupDuration)
	}
	waitForOwnedProcessNotRunning(t, readOwnedPIDFile(t, pidPath))
}

// The mandatory case: the direct child exits on TERM while a real, independent
// descendant ignores TERM and keeps the output pipe open. Cleanup must not
// complete with the direct child's exit; the escalation kills the remaining
// owned group member, the watcher joins before Run returns, and a separate
// manager-owned sentinel is never touched.
func TestOwnedCommandTerminatedChildLeavesNoPipeHoldingDescendant(t *testing.T) {
	sentinel := startManagerOwnedSentinel(t)
	temp := t.TempDir()
	parentPath := filepath.Join(temp, "parent.pid")
	descendantPath := filepath.Join(temp, "descendant.pid")
	descendantJobPath := filepath.Join(temp, "descendant-job.pid")
	readyPath := filepath.Join(temp, "descendant.ready")
	parentReadyPath := filepath.Join(temp, "parent.ready")
	port := ownedCommandPort(200 * time.Millisecond)
	script := descendantSpawnScript() +
		` echo $$ > "$1/parent.pid";` +
		` trap 'exit 0' TERM;` +
		` : > "$1/parent.ready";` +
		` while :; do sleep 0.05; done`
	cleanupDuration, err := runOwnedHandshakeScript(
		t,
		port,
		temp,
		[]string{readyPath, parentPath, parentReadyPath},
		script,
	)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("run result = %v; want context canceled", err)
	}
	if cleanupDuration > 3*time.Second {
		t.Fatalf("descendant cleanup was not bounded: %s", cleanupDuration)
	}
	parentPID := readOwnedPIDFile(t, parentPath)
	descendantPID := readOwnedPIDFile(t, descendantPath)
	jobPID := readOwnedPIDFile(t, descendantJobPath)
	if parentPID == descendantPID {
		t.Fatalf(
			"descendant pid %d is not an independent process",
			descendantPID,
		)
	}
	if jobPID != descendantPID {
		t.Fatalf(
			"descendant job pid %d diverged from descendant pid %d",
			jobPID,
			descendantPID,
		)
	}
	waitForOwnedProcessNotRunning(t, parentPID)
	waitForOwnedProcessNotRunning(t, descendantPID)
	assertManagerOwnedSentinelAlive(t, sentinel)
}

// A manager-owned process in an unrelated group stays untouched through an
// owned cleanup that escalates to SIGKILL.
func TestOwnedCommandManagerOwnedSentinelUntouched(t *testing.T) {
	sentinel := startManagerOwnedSentinel(t)
	temp := t.TempDir()
	pidPath := filepath.Join(temp, "parent.pid")
	readyPath := filepath.Join(temp, "parent.ready")
	port := ownedCommandPort(150 * time.Millisecond)
	_, err := runOwnedHandshakeScript(
		t,
		port,
		temp,
		[]string{readyPath, pidPath},
		`trap '' TERM; echo $$ > "$1/parent.pid"; : > "$1/parent.ready";`+
			` while :; do sleep 30; done`,
	)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("run result = %v; want context canceled", err)
	}
	waitForOwnedProcessNotRunning(t, readOwnedPIDFile(t, pidPath))
	assertManagerOwnedSentinelAlive(t, sentinel)
}

// A non-ESRCH group-signal failure is cleanup uncertainty and is never
// converted into success, even when the direct child completed successfully.
func TestOwnedCommandGroupSignalErrorIsNotSuccess(t *testing.T) {
	denied := errors.New("SENTINEL_GROUP_SIGNAL_DENIED")
	temp := t.TempDir()
	pidPath := filepath.Join(temp, "parent.pid")
	readyPath := filepath.Join(temp, "parent.ready")
	port := &systemCommandPort{
		path:  "/bin/sh",
		grace: 100 * time.Millisecond,
		signal: func(pgid int, sig syscall.Signal) error {
			if sig == syscall.SIGKILL {
				return denied
			}
			return syscall.Kill(pgid, sig)
		},
	}
	_, err := runOwnedHandshakeScript(
		t,
		port,
		temp,
		[]string{readyPath, pidPath},
		`trap 'exit 0' TERM; echo $$ > "$1/parent.pid"; : > "$1/parent.ready";`+
			` while :; do sleep 0.05; done`,
	)
	if !errors.Is(err, errCommandCleanup) {
		t.Fatalf("run result = %v; want cleanup failure", err)
	}
	waitForOwnedProcessNotRunning(t, readOwnedPIDFile(t, pidPath))
}

// ESRCH from the group signals (the owned group is already gone) stays a
// benign outcome and keeps the original typed result.
func TestOwnedCommandGroupGoneIsNotCleanupFailure(t *testing.T) {
	temp := t.TempDir()
	pidPath := filepath.Join(temp, "parent.pid")
	readyPath := filepath.Join(temp, "parent.ready")
	port := ownedCommandPort(500 * time.Millisecond)
	_, err := runOwnedHandshakeScript(
		t,
		port,
		temp,
		[]string{readyPath, pidPath},
		`trap 'exit 0' TERM; echo $$ > "$1/parent.pid"; : > "$1/parent.ready";`+
			` while :; do sleep 0.05; done`,
	)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("run result = %v; want context canceled", err)
	}
	if errors.Is(err, errCommandCleanup) {
		t.Fatal("an empty owned group was reported as cleanup failure")
	}
	waitForOwnedProcessNotRunning(t, readOwnedPIDFile(t, pidPath))
}

// A permission failure from the group signals is not group-absence or
// stopped-process evidence: it is cleanup uncertainty and never becomes
// success, both for a canceled operation and for a normally completed child.
func TestOwnedCommandPermissionErrorIsNotSuccess(t *testing.T) {
	t.Run("cancellation", func(t *testing.T) {
		temp := t.TempDir()
		pidPath := filepath.Join(temp, "parent.pid")
		readyPath := filepath.Join(temp, "parent.ready")
		port := &systemCommandPort{
			path:  "/bin/sh",
			grace: 150 * time.Millisecond,
			signal: func(int, syscall.Signal) error {
				return syscall.EPERM
			},
		}
		// The script has no descendant processes: the signals never reach it,
		// so only the WaitDelay bound of the wait owner terminates it.
		cleanupDuration, err := runOwnedHandshakeScript(
			t,
			port,
			temp,
			[]string{readyPath, pidPath},
			`trap '' TERM; echo $$ > "$1/parent.pid"; : > "$1/parent.ready";`+
				` while :; do :; done`,
		)
		if !errors.Is(err, errCommandCleanup) {
			t.Fatalf("run result = %v; want cleanup failure", err)
		}
		if cleanupDuration > 3*time.Second {
			t.Fatalf("permission-failure cleanup was not bounded: %s", cleanupDuration)
		}
		waitForOwnedProcessNotRunning(t, readOwnedPIDFile(t, pidPath))
	})
	t.Run("normal completion", func(t *testing.T) {
		port := &systemCommandPort{
			path:  "/bin/sh",
			grace: 100 * time.Millisecond,
			signal: func(int, syscall.Signal) error {
				return syscall.EPERM
			},
		}
		_, err := port.Run(
			ctxWithTimeout(t, 3*time.Second),
			[]string{"-c", `exit 0`},
		)
		if err == nil {
			t.Fatal("permission-failure cleanup reported success")
		}
		if !errors.Is(err, errCommandCleanup) {
			t.Fatalf("run result = %v; want cleanup failure", err)
		}
	})
}

// Cancellation issued between the child start and the watcher start still runs
// the single idempotent shutdown path and bounds the run.
func TestOwnedCommandCancelBeforeWatcherStart(t *testing.T) {
	temp := t.TempDir()
	pidPath := filepath.Join(temp, "parent.pid")
	readyPath := filepath.Join(temp, "parent.ready")
	port := ownedCommandPort(150 * time.Millisecond)
	cleanupDuration, err := runOwnedHandshakeScript(
		t,
		port,
		temp,
		[]string{readyPath, pidPath},
		`trap 'exit 0' TERM; echo $$ > "$1/parent.pid"; : > "$1/parent.ready";`+
			` while :; do sleep 0.05; done`,
	)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("run result = %v; want context canceled", err)
	}
	if cleanupDuration > 3*time.Second {
		t.Fatalf("pre-watcher cancellation was not bounded: %s", cleanupDuration)
	}
	waitForOwnedProcessNotRunning(t, readOwnedPIDFile(t, pidPath))
}

// A command that completes while its context is canceled concurrently resolves
// without a deadlock or a double shutdown: the run is bounded, the watcher is
// joined, and the cancellation keeps precedence over the completion.
func TestOwnedCommandWaitCancelConcurrency(t *testing.T) {
	temp := t.TempDir()
	readyPath := filepath.Join(temp, "parent.ready")
	port := ownedCommandPort(150 * time.Millisecond)
	cleanupDuration, err := runOwnedHandshakeScript(
		t,
		port,
		temp,
		[]string{readyPath},
		`: > "$1/parent.ready"; sleep 0.05; exit 0`,
	)
	if cleanupDuration > 3*time.Second {
		t.Fatalf("concurrent completion was not bounded: %s", cleanupDuration)
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("run result = %v; want context canceled", err)
	}
}

// The direct child exiting successfully while a real, independent pipe-holding
// descendant remains must not be reported as success: the ErrWaitDelay
// completion is a terminal failure and the owned cleanup removes the
// descendant.
func TestOwnedCommandErrWaitDelayIsTerminalFailure(t *testing.T) {
	temp := t.TempDir()
	parentPath := filepath.Join(temp, "parent.pid")
	descendantPath := filepath.Join(temp, "descendant.pid")
	descendantJobPath := filepath.Join(temp, "descendant-job.pid")
	port := ownedCommandPort(200 * time.Millisecond)
	script := `echo $$ > "$1/parent.pid";` + descendantSpawnScript() + ` exit 0`
	start := time.Now()
	_, err := port.Run(
		ctxWithTimeout(t, 5*time.Second),
		[]string{"-c", script, "sh", temp},
	)
	if err == nil {
		t.Fatal("pipe-holding descendant completion was reported as success")
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		t.Fatalf("run result = %v; want a terminal command failure", err)
	}
	if !errors.Is(err, errCommandExecution) {
		t.Fatalf("run result = %v; want the terminal command failure class", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("ErrWaitDelay cleanup was not bounded: %s", elapsed)
	}
	parentPID := readOwnedPIDFile(t, parentPath)
	descendantPID := readOwnedPIDFile(t, descendantPath)
	jobPID := readOwnedPIDFile(t, descendantJobPath)
	if parentPID == descendantPID {
		t.Fatalf(
			"descendant pid %d is not an independent process",
			descendantPID,
		)
	}
	if jobPID != descendantPID {
		t.Fatalf(
			"descendant job pid %d diverged from descendant pid %d",
			jobPID,
			descendantPID,
		)
	}
	waitForOwnedProcessNotRunning(t, parentPID)
	waitForOwnedProcessNotRunning(t, descendantPID)
}

// A handshake that never happens still leaves the owned command's bounded
// cleanup, Wait and watcher join intact: Run returns within the bound, the
// direct child is reaped by its single wait owner and no owned process keeps
// running, while a manager-owned sentinel stays untouched.
func TestOwnedCommandHandshakeTimeoutStillOwnsCleanup(t *testing.T) {
	sentinel := startManagerOwnedSentinel(t)
	temp := t.TempDir()
	pidPath := filepath.Join(temp, "parent.pid")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	port := ownedCommandPort(200 * time.Millisecond)
	result := &handshakeResult{}
	port.afterStart = handshakeHook(
		result,
		300*time.Millisecond,
		[]string{filepath.Join(temp, "never.ready")},
		cancel,
	)
	_, err := port.Run(
		ctx,
		[]string{
			"-c",
			`echo $$ > "$1/parent.pid"; while :; do :; done`,
			"sh",
			temp,
		},
	)
	if !result.timedOutFlag() {
		t.Fatal("the handshake timeout was not recorded")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("run result = %v; want context canceled", err)
	}
	if elapsed := result.cleanupDuration(); elapsed > 3*time.Second {
		t.Fatalf("handshake-timeout cleanup was not bounded: %s", elapsed)
	}
	waitForOwnedProcessNotRunning(t, readOwnedPIDFile(t, pidPath))
	assertManagerOwnedSentinelAlive(t, sentinel)
}

// An empty or partial PID file does not satisfy handshake readiness; only
// valid PID content followed by a newline is considered ready.
func TestOwnedCommandEmptyPIDFileIsNotReady(t *testing.T) {
	temp := t.TempDir()
	pidPath := filepath.Join(temp, "test.pid")

	// 1. A 0-byte file must NOT be ready
	if err := os.WriteFile(pidPath, []byte{}, 0600); err != nil {
		t.Fatal(err)
	}
	res1 := &handshakeResult{}
	cancelled1 := false
	hook1 := handshakeHook(res1, 50*time.Millisecond, []string{pidPath}, func() {
		cancelled1 = true
	})
	hook1()
	if !res1.timedOutFlag() {
		t.Fatal("0-byte PID file was incorrectly treated as ready")
	}
	if !cancelled1 {
		t.Fatal("timeout hook did not invoke cancel function")
	}

	// 2. Partial/invalid PID content without newline must NOT be ready
	if err := os.WriteFile(pidPath, []byte("123"), 0600); err != nil {
		t.Fatal(err)
	}
	res2 := &handshakeResult{}
	hook2 := handshakeHook(res2, 50*time.Millisecond, []string{pidPath}, func() {})
	hook2()
	if !res2.timedOutFlag() {
		t.Fatal("partial PID file without newline was incorrectly treated as ready")
	}

	// 3. Valid PID with newline satisfies readiness immediately
	if err := os.WriteFile(pidPath, []byte("12345\n"), 0600); err != nil {
		t.Fatal(err)
	}
	res3 := &handshakeResult{}
	cancelled3 := false
	hook3 := handshakeHook(res3, 500*time.Millisecond, []string{pidPath}, func() {
		cancelled3 = true
	})
	hook3()
	if res3.timedOutFlag() {
		t.Fatal("valid PID file timed out")
	}
	if !cancelled3 {
		t.Fatal("valid PID file did not trigger cancel function")
	}
}

func phasedReadinessScript() string {
	return `trap 'echo premature > "$1/premature.err"; exit 1' TERM;` +
		` : > "$1/parent.pid";` +
		` while [ ! -f "$1/stage1b.go" ]; do :; done;` +
		` printf "9999" > "$1/parent.pid";` +
		` while [ ! -f "$1/stage2.go" ]; do :; done;` +
		` echo $$ > "$1/parent.pid";` +
		` while [ ! -f "$1/stage3.go" ]; do :; done;` +
		` trap 'echo clean > "$1/clean.exit"; exit 0' TERM;` +
		` : > "$1/parent.ready";` +
		` while :; do :; done`
}

// When a child delays PID file write and TERM trap installation across controlled
// phases, cancellation must not be triggered during the empty-file window (stage 1a),
// partial-PID window (stage 1b), or before the TERM handler is installed (stage 2).
// Cancellation occurs only after the parent.ready barrier is established in stage 3,
// ensuring clean termination without premature cancellation.
func TestOwnedCommandDelayedPIDAndTrapReadiness(t *testing.T) {
	sentinel := startManagerOwnedSentinel(t)
	temp := t.TempDir()
	parentPath := filepath.Join(temp, "parent.pid")
	parentReadyPath := filepath.Join(temp, "parent.ready")
	stage1bPath := filepath.Join(temp, "stage1b.go")
	stage2Path := filepath.Join(temp, "stage2.go")
	stage3Path := filepath.Join(temp, "stage3.go")
	prematureErrPath := filepath.Join(temp, "premature.err")
	cleanExitPath := filepath.Join(temp, "clean.exit")
	port := ownedCommandPort(200 * time.Millisecond)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	t.Cleanup(func() {
		_ = os.WriteFile(stage1bPath, nil, 0600)
		_ = os.WriteFile(stage2Path, nil, 0600)
		_ = os.WriteFile(stage3Path, nil, 0600)
	})

	result := &handshakeResult{}
	port.afterStart = handshakeHook(result, 3*time.Second, []string{parentPath, parentReadyPath}, cancel)

	controllerDone := make(chan struct{})
	controllerErr := make(chan error, 1)

	var joinOnce sync.Once
	joinController := func() {
		joinOnce.Do(func() {
			cancel()
			select {
			case <-controllerDone:
			case <-time.After(5 * time.Second):
				t.Errorf("controller goroutine did not exit within bounded timeout")
			}
		})
	}
	t.Cleanup(joinController)

	go func() {
		defer close(controllerDone)

		// Stage 1a: Wait until empty parent.pid appears
		for {
			if info, err := os.Stat(parentPath); err == nil && info.Size() == 0 {
				break
			}
			select {
			case <-ctx.Done():
				return
			default:
				time.Sleep(2 * time.Millisecond)
			}
		}

		// Stage 1a assertion: empty PID file is not ready
		if isPIDFileReady(parentPath) {
			select {
			case controllerErr <- errors.New("empty parent.pid reported ready in stage 1a"):
			default:
			}
			return
		}

		// Advance to Stage 1b: write partial PID without newline
		_ = os.WriteFile(stage1bPath, nil, 0600)

		// Stage 1b: Wait until partial PID is written
		for {
			if raw, err := os.ReadFile(parentPath); err == nil && string(raw) == "9999" {
				break
			}
			select {
			case <-ctx.Done():
				return
			default:
				time.Sleep(2 * time.Millisecond)
			}
		}

		// Stage 1b assertion: partial PID file is not ready
		if isPIDFileReady(parentPath) {
			select {
			case controllerErr <- errors.New("partial parent.pid reported ready in stage 1b"):
			default:
			}
			return
		}

		// Advance to Stage 2: allow child to write valid PID
		_ = os.WriteFile(stage2Path, nil, 0600)

		// Stage 2: Wait until valid PID is written
		for {
			if isPIDFileReady(parentPath) {
				break
			}
			select {
			case <-ctx.Done():
				return
			default:
				time.Sleep(2 * time.Millisecond)
			}
		}

		// Stage 2 assertion: valid PID is written, but parent.ready is not yet present
		if _, err := os.Stat(parentReadyPath); err == nil {
			select {
			case controllerErr <- errors.New("parent.ready appeared before stage 3"):
			default:
			}
			return
		}

		// Stage 2 barrier check: wait until handshake observer explicitly confirms
		// that valid PID is present while the required non-PID barrier file (parent.ready)
		// is missing. If the barrier was omitted, signalBarrier is never fired, and ctx
		// cancellation arrives instead, preventing advance to stage 3.
		if err := result.waitBarrier(ctx); err != nil {
			return
		}
		if ctx.Err() != nil {
			return
		}

		// Advance to Stage 3: allow child to install clean TERM trap and touch parent.ready
		_ = os.WriteFile(stage3Path, nil, 0600)
	}()

	_, err := port.Run(ctx, []string{"-c", phasedReadinessScript(), "sh", temp})
	joinController()

	select {
	case cErr := <-controllerErr:
		if cErr != nil {
			t.Fatalf("controller failed: %v", cErr)
		}
	default:
	}

	if result.timedOutFlag() {
		t.Fatal("phased readiness timed out before completing")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("run result = %v; want context canceled", err)
	}
	if elapsed := result.cleanupDuration(); elapsed > 3*time.Second {
		t.Fatalf("cleanup duration was not bounded: %s", elapsed)
	}

	if _, err := os.Stat(prematureErrPath); err == nil {
		t.Fatal("premature cancellation occurred: TERM was received before TERM trap was installed")
	}
	if _, err := os.Stat(cleanExitPath); err != nil {
		t.Fatal("clean exit trap was not executed")
	}

	parentPID := readOwnedPIDFile(t, parentPath)
	waitForOwnedProcessNotRunning(t, parentPID)
	assertManagerOwnedSentinelAlive(t, sentinel)
}

// TestOwnedCommandOmissionOfTrapBarrierCatchesEarlyCancellation verifies that if
// the parent.ready barrier is omitted from the handshake requirements, premature
// cancellation in stage 2 (when PID is written but TERM handler is not yet ready)
// is caught by the test via the premature termination handler.
func TestOwnedCommandOmissionOfTrapBarrierCatchesEarlyCancellation(t *testing.T) {
	sentinel := startManagerOwnedSentinel(t)
	temp := t.TempDir()
	parentPath := filepath.Join(temp, "parent.pid")
	stage1bPath := filepath.Join(temp, "stage1b.go")
	stage2Path := filepath.Join(temp, "stage2.go")
	stage3Path := filepath.Join(temp, "stage3.go")
	prematureErrPath := filepath.Join(temp, "premature.err")
	cleanExitPath := filepath.Join(temp, "clean.exit")
	port := ownedCommandPort(200 * time.Millisecond)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	t.Cleanup(func() {
		_ = os.WriteFile(stage1bPath, nil, 0600)
		_ = os.WriteFile(stage2Path, nil, 0600)
		_ = os.WriteFile(stage3Path, nil, 0600)
	})

	result := &handshakeResult{}
	stage2Reached := make(chan struct{})
	// Deliberately omit parent.ready: only wait for parentPath!
	port.afterStart = handshakeHook(result, 2*time.Second, []string{parentPath}, func() {
		// The hook and controller observe the PID independently. Acknowledge
		// the controller's stage 2 observation before cancellation can stop it.
		// Stage 3 remains closed, so the clean TERM trap cannot be installed.
		if !result.timedOutFlag() {
			select {
			case <-stage2Reached:
			case <-time.After(2 * time.Second):
				result.recordTimeout()
			}
		}
		cancel()
	})

	controllerDone := make(chan struct{})
	controllerErr := make(chan error, 1)

	var joinOnce sync.Once
	joinController := func() {
		joinOnce.Do(func() {
			cancel()
			select {
			case <-controllerDone:
			case <-time.After(5 * time.Second):
				t.Errorf("controller goroutine did not exit within bounded timeout")
			}
		})
	}
	t.Cleanup(joinController)

	go func() {
		defer close(controllerDone)
		// Stage 1a: Wait until empty parent.pid appears
		for {
			if info, err := os.Stat(parentPath); err == nil && info.Size() == 0 {
				break
			}
			select {
			case <-ctx.Done():
				return
			default:
				time.Sleep(2 * time.Millisecond)
			}
		}

		// Advance to Stage 1b
		_ = os.WriteFile(stage1bPath, nil, 0600)

		// Stage 1b: Wait until partial PID appears
		for {
			if raw, err := os.ReadFile(parentPath); err == nil && string(raw) == "9999" {
				break
			}
			select {
			case <-ctx.Done():
				return
			default:
				time.Sleep(2 * time.Millisecond)
			}
		}

		// Advance to Stage 2: child writes valid PID, but do NOT advance to stage 3
		_ = os.WriteFile(stage2Path, nil, 0600)

		// Wait until valid PID appears in Stage 2
		for {
			if isPIDFileReady(parentPath) {
				close(stage2Reached)
				break
			}
			select {
			case <-ctx.Done():
				return
			default:
				time.Sleep(2 * time.Millisecond)
			}
		}
	}()

	_, err := port.Run(ctx, []string{"-c", phasedReadinessScript(), "sh", temp})
	joinController()

	select {
	case cErr := <-controllerErr:
		if cErr != nil {
			t.Fatalf("controller failed: %v", cErr)
		}
	default:
	}

	if result.timedOutFlag() {
		t.Fatal("handshake timed out; want early cancellation due to omitted barrier, not startup timeout")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("run result = %v; want context canceled", err)
	}

	select {
	case <-stage2Reached:
	default:
		t.Fatal("stage 2 valid PID was not reached before cancellation occurred")
	}
	if !isPIDFileReady(parentPath) {
		t.Fatal("parent PID was not ready when cancellation occurred")
	}
	if _, err := os.Stat(stage3Path); err == nil {
		t.Fatal("stage 3 was unexpectedly reached despite omission test")
	}

	// Because parent.ready was omitted, cancellation was issued in stage 2
	// before the clean TERM trap could be installed. The initial trap must have caught it:
	if _, err := os.Stat(prematureErrPath); err != nil {
		t.Fatal("expected premature cancellation when trap barrier is omitted, but premature.err was not created")
	}
	if _, err := os.Stat(cleanExitPath); err == nil {
		t.Fatal("clean exit occurred despite omitted trap barrier")
	}

	parentPID := readOwnedPIDFile(t, parentPath)
	waitForOwnedProcessNotRunning(t, parentPID)
	assertManagerOwnedSentinelAlive(t, sentinel)
}

func ctxWithTimeout(t *testing.T, timeout time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	t.Cleanup(cancel)
	return ctx
}
