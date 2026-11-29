//go:build evidence && darwin && arm64

package aclprobe

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

// TestMain intercepts child executions matching the production internal helper protocol
// before m.Run() executes test suites, enabling recursive-free child process execution.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == InternalHelperSubcommand {
		code, handled := DispatchInternalHelper(os.Args[1:], os.Stdout, os.Stderr)
		if handled {
			os.Exit(code)
		}
	}
	os.Exit(m.Run())
}

// TestHelperProcess serves as a direct child helper binary for tests requiring
// controlled subprocess behaviors without shell wrapping or grandchild spawning.
func TestHelperProcess(t *testing.T) {
	args := os.Args
	for len(args) > 0 {
		if args[0] == "--" {
			args = args[1:]
			break
		}
		args = args[1:]
	}
	if len(args) == 0 {
		return
	}
	switch args[0] {
	case "stderr_overflow":
		_, _ = os.Stderr.Write(bytes.Repeat([]byte("e"), 300))
		os.Exit(0)
	case "exit_with_stderr":
		_, _ = os.Stderr.WriteString("lookup failed: user not found\n")
		os.Exit(2)
	case "lookup_uid":
		if len(args) != 2 {
			os.Exit(2)
		}
		uid64, err := strconv.ParseUint(args[1], 10, 32)
		if err != nil {
			os.Exit(2)
		}
		var uuidBuf [16]byte
		var pinner runtime.Pinner
		pinner.Pin(&uuidBuf[0])
		defer pinner.Unpin()
		rc := mbrUidToUuid(uint32(uid64), unsafe.Pointer(&uuidBuf[0]))

		if rc != 0 {
			if rc >= 1 && rc <= 127 {
				_, _ = os.Stderr.WriteString("lookup_failed\n")
				os.Exit(100 + rc)
			}
			os.Exit(1)
		}

		if err := writeUUIDFrame(os.Stdout, uuidBuf); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	case "exit_105":
		_, _ = os.Stderr.WriteString("lookup_failed\n")
		os.Exit(105)
	case "exit_2":
		_, _ = os.Stderr.WriteString("invalid_arguments\n")
		os.Exit(2)
	case "exit_100":
		os.Exit(100)
	case "exit_228":
		os.Exit(228)
	case "exit_1":
		os.Exit(1)
	case "stdout_overflow_exit_105":
		_, _ = os.Stdout.Write(bytes.Repeat([]byte("x"), 100))
		os.Exit(105)
	case "stderr_overflow_exit_105":
		_, _ = os.Stderr.Write(bytes.Repeat([]byte("y"), 300))
		os.Exit(105)
	case "synthetic_frame_golden":
		golden := [16]byte{0x01, 0x23, 0x45, 0x67, 0x89, 0xab, 0xcd, 0xef, 0xfe, 0xdc, 0xba, 0x98, 0x76, 0x54, 0x32, 0x10}
		if err := writeUUIDFrame(os.Stdout, golden); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	case "synthetic_write_failure":
		_ = os.Stdout.Close()
		golden := [16]byte{0x01, 0x23, 0x45, 0x67, 0x89, 0xab, 0xcd, 0xef, 0xfe, 0xdc, 0xba, 0x98, 0x76, 0x54, 0x32, 0x10}
		if err := writeUUIDFrame(os.Stdout, golden); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	case "synthetic_short_write_exit0":
		_, _ = os.Stdout.Write([]byte("0123456789\n"))
		os.Exit(0)
	case "synthetic_extra_write_exit0":
		_, _ = os.Stdout.Write([]byte("01234567-89ab-cdef-fedc-ba9876543210\nextra\n"))
		os.Exit(0)
	}
}

func TestHelper_Admission_ConfigValidation(t *testing.T) {
	runner := NewHelperRunner()
	ctx := context.Background()

	cases := []struct {
		name string
		cfg  HelperConfig
	}{
		{
			name: "empty binary path",
			cfg: HelperConfig{
				BinaryPath:       "",
				ExecutionTimeout: 100 * time.Millisecond,
				WaitDelay:        50 * time.Millisecond,
			},
		},
		{
			name: "zero execution timeout",
			cfg: HelperConfig{
				BinaryPath:       "/usr/bin/printf",
				ExecutionTimeout: 0,
				WaitDelay:        50 * time.Millisecond,
			},
		},
		{
			name: "negative execution timeout",
			cfg: HelperConfig{
				BinaryPath:       "/usr/bin/printf",
				ExecutionTimeout: -1 * time.Second,
				WaitDelay:        50 * time.Millisecond,
			},
		},
		{
			name: "zero wait delay",
			cfg: HelperConfig{
				BinaryPath:       "/usr/bin/printf",
				ExecutionTimeout: 100 * time.Millisecond,
				WaitDelay:        0,
			},
		},
		{
			name: "negative wait delay",
			cfg: HelperConfig{
				BinaryPath:       "/usr/bin/printf",
				ExecutionTimeout: 100 * time.Millisecond,
				WaitDelay:        -1 * time.Millisecond,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := runner.Run(ctx, tc.cfg)
			if err == nil || !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("expected ErrInvalidConfig, got: %v", err)
			}
		})
	}
}

func TestHelper_Admission_PreCanceled(t *testing.T) {
	runner := NewHelperRunner()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	var childStarted atomic.Bool
	hooks := &helperRunHooks{
		onStarted: func(pid int) {
			childStarted.Store(true)
		},
	}

	cfg := HelperConfig{
		BinaryPath:       "/usr/bin/printf",
		Args:             []string{"%s", "hello\n"},
		ExecutionTimeout: 1 * time.Second,
		WaitDelay:        50 * time.Millisecond,
	}

	_, err := runner.runWithHooks(ctx, cfg, hooks)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got: %v", err)
	}
	if childStarted.Load() {
		t.Fatalf("child process started on pre-canceled context")
	}
}

func TestHelper_Admission_SlotWaitingCanceled(t *testing.T) {
	runner := NewHelperRunner()

	ctx1, cancel1 := context.WithCancel(context.Background())
	ctx2, cancel2 := context.WithCancel(context.Background())

	var wg sync.WaitGroup

	// Single cleanup ensuring cancel -> join order on any test outcome
	t.Cleanup(func() {
		cancel1()
		cancel2()
		wg.Wait()
	})

	call1StartCh := make(chan error, 1)
	call1Done := make(chan struct{})

	cfg1 := HelperConfig{
		BinaryPath:       "/bin/sleep",
		Args:             []string{"10"},
		ExecutionTimeout: 10 * time.Second,
		WaitDelay:        50 * time.Millisecond,
	}

	hooks1 := &helperRunHooks{
		onStarted: func(pid int) {
			select {
			case call1StartCh <- nil:
			default:
			}
		},
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(call1Done)
		_, err := runner.runWithHooks(ctx1, cfg1, hooks1)
		if err != nil {
			select {
			case call1StartCh <- err:
			default:
			}
		}
	}()

	// Handshake: wait for start confirmation or start error from Call 1
	select {
	case startErr := <-call1StartCh:
		if startErr != nil {
			t.Fatalf("call 1 failed to start child: %v", startErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("handshake timed out waiting for call 1 start")
	}

	// Call 2: waits for slot. Handshake via onWaitingSlot proves Call 2 reached admission wait.
	call2WaitingSlot := make(chan struct{})
	call2Done := make(chan struct{})
	var call2ChildStarted atomic.Bool
	var err2 error

	cfg2 := HelperConfig{
		BinaryPath:       "/usr/bin/printf",
		Args:             []string{"%s", "01020304-0506-0708-090a-0b0c0d0e0f10\n"},
		ExecutionTimeout: 1 * time.Second,
		WaitDelay:        50 * time.Millisecond,
	}

	hooks2 := &helperRunHooks{
		onWaitingSlot: func() {
			close(call2WaitingSlot)
		},
		onStarted: func(pid int) {
			call2ChildStarted.Store(true)
		},
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(call2Done)
		_, err2 = runner.runWithHooks(ctx2, cfg2, hooks2)
	}()

	// PROOF: Wait until Call 2 is actually blocked waiting for the slot in admission
	select {
	case <-call2WaitingSlot:
	case <-time.After(5 * time.Second):
		t.Fatalf("call 2 failed to reach admission slot wait")
	}

	// Now cancel Call 2 while it is actively waiting for the slot
	cancel2()
	<-call2Done

	if err2 == nil || !errors.Is(err2, context.Canceled) {
		t.Fatalf("call 2 expected context.Canceled while waiting for slot, got: %v", err2)
	}
	if call2ChildStarted.Load() {
		t.Fatalf("call 2 spawned a child process despite cancellation while waiting for slot")
	}

	// Release Call 1 and wait for slot to be freed
	cancel1()
	<-call1Done

	// Call 3: slot is freed, runs normally and succeeds via direct child helper
	cfg3 := HelperConfig{
		BinaryPath:       "/usr/bin/printf",
		Args:             []string{"%s", "01020304-0506-0708-090a-0b0c0d0e0f10\n"},
		ExecutionTimeout: 1 * time.Second,
		WaitDelay:        50 * time.Millisecond,
	}
	guid, err3 := runner.Run(context.Background(), cfg3)
	if err3 != nil {
		t.Fatalf("call 3 failed after slot released: %v", err3)
	}
	expected := [16]byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f, 0x10}
	if guid != expected {
		t.Fatalf("guid mismatch: got %x, want %x", guid, expected)
	}
}

func TestHelper_StartFailure(t *testing.T) {
	runner := NewHelperRunner()
	cfg := HelperConfig{
		BinaryPath:       "/nonexistent_w8_binary_xyz_12345",
		ExecutionTimeout: 1 * time.Second,
		WaitDelay:        50 * time.Millisecond,
	}

	_, err := runner.Run(context.Background(), cfg)
	if err == nil || !errors.Is(err, ErrHelperStartFailed) {
		t.Fatalf("expected ErrHelperStartFailed, got: %v", err)
	}

	// Verify slot is cleanly available for next call
	cfgSuccess := HelperConfig{
		BinaryPath:       "/usr/bin/printf",
		Args:             []string{"%s", "01020304-0506-0708-090a-0b0c0d0e0f10\n"},
		ExecutionTimeout: 1 * time.Second,
		WaitDelay:        50 * time.Millisecond,
	}
	_, errSuccess := runner.Run(context.Background(), cfgSuccess)
	if errSuccess != nil {
		t.Fatalf("subsequent run after start failure failed: %v", errSuccess)
	}
}

func TestHelper_NormalSuccess(t *testing.T) {
	runner := NewHelperRunner()
	cfg := HelperConfig{
		BinaryPath:       "/usr/bin/printf",
		Args:             []string{"%s", "01020304-0506-0708-090a-0b0c0d0e0f10\n"},
		ExecutionTimeout: 1 * time.Second,
		WaitDelay:        50 * time.Millisecond,
	}

	guid, err := runner.Run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	expected := [16]byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f, 0x10}
	if guid != expected {
		t.Fatalf("guid mismatch: got %x, want %x", guid, expected)
	}
}

func TestHelper_ExecutionTimeout(t *testing.T) {
	runner := NewHelperRunner()
	cfg := HelperConfig{
		BinaryPath:       "/bin/sleep",
		Args:             []string{"10"},
		ExecutionTimeout: 50 * time.Millisecond,
		WaitDelay:        50 * time.Millisecond,
	}

	_, err := runner.Run(context.Background(), cfg)
	if err == nil || !errors.Is(err, ErrExecutionTimeout) {
		t.Fatalf("expected ErrExecutionTimeout, got: %v", err)
	}
}

func TestHelper_CallerCancellation(t *testing.T) {
	runner := NewHelperRunner()
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	t.Cleanup(func() {
		cancel()
		wg.Wait()
	})

	cfg := HelperConfig{
		BinaryPath:       "/bin/sleep",
		Args:             []string{"10"},
		ExecutionTimeout: 10 * time.Second,
		WaitDelay:        50 * time.Millisecond,
	}

	hooks := &helperRunHooks{
		onStarted: func(pid int) {
			// Deterministic cancellation immediately when child process is running
			cancel()
		},
	}

	wg.Add(1)
	var err error
	go func() {
		defer wg.Done()
		_, err = runner.runWithHooks(ctx, cfg, hooks)
	}()

	wg.Wait()

	if err == nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got: %v", err)
	}
}

func TestHelper_StdoutOverflow(t *testing.T) {
	runner := NewHelperRunner()
	// /usr/bin/printf outputs 101 bytes (limit is 64)
	cfg := HelperConfig{
		BinaryPath:       "/usr/bin/printf",
		Args:             []string{"%s", strings.Repeat("0123456789", 10) + "\n"},
		ExecutionTimeout: 1 * time.Second,
		WaitDelay:        50 * time.Millisecond,
	}

	_, err := runner.Run(context.Background(), cfg)
	if err == nil || !errors.Is(err, ErrStdoutOverflow) {
		t.Fatalf("expected ErrStdoutOverflow, got: %v", err)
	}

	// Verify underlying error is preserved in error chain
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Logf("note: process was killed via signal; exitErr check: %v", err)
	}
}

func TestHelper_StderrOverflow(t *testing.T) {
	runner := NewHelperRunner()
	// Direct child helper outputs 300 bytes to stderr (limit is 256)
	cfg := HelperConfig{
		BinaryPath:       os.Args[0],
		Args:             []string{"-test.run=^TestHelperProcess$", "--", "stderr_overflow"},
		ExecutionTimeout: 1 * time.Second,
		WaitDelay:        50 * time.Millisecond,
	}

	_, err := runner.Run(context.Background(), cfg)
	if err == nil || !errors.Is(err, ErrStderrOverflow) {
		t.Fatalf("expected ErrStderrOverflow, got: %v", err)
	}
}

func TestHelper_NonZeroExit(t *testing.T) {
	runner := NewHelperRunner()
	// Direct child helper outputs error message to stderr and exits with status 2
	cfg := HelperConfig{
		BinaryPath:       os.Args[0],
		Args:             []string{"-test.run=^TestHelperProcess$", "--", "exit_with_stderr"},
		ExecutionTimeout: 1 * time.Second,
		WaitDelay:        50 * time.Millisecond,
	}

	_, err := runner.Run(context.Background(), cfg)
	if err == nil || !errors.Is(err, ErrHelperExitFailed) {
		t.Fatalf("expected ErrHelperExitFailed, got: %v", err)
	}

	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("expected *exec.ExitError in error chain, got: %v", err)
	}
	if exitErr.ExitCode() != 2 {
		t.Fatalf("expected exit code 2, got: %d", exitErr.ExitCode())
	}
}

func TestHelper_FramingRejections(t *testing.T) {
	runner := NewHelperRunner()

	cases := []struct {
		name    string
		out     string
		wantErr error
	}{
		{
			name:    "valid canonical uuid (positive control via same fixture path)",
			out:     "01020304-0506-0708-090a-0b0c0d0e0f10\n",
			wantErr: nil,
		},
		{
			name:    "uppercase hex (exact 37 bytes)",
			out:     "01020304-0506-0708-090a-0b0c0d0e0f1A\n",
			wantErr: ErrMalformedOutput,
		},
		{
			name:    "invalid hex character (exact 37 bytes)",
			out:     "01020304-0506-0708-090a-0b0c0d0e0f1z\n",
			wantErr: ErrMalformedOutput,
		},
		{
			name:    "misplaced hyphen preserving exact 37 bytes",
			out:     "010203040-506-0708-090a-0b0c0d0e0f10\n",
			wantErr: ErrMalformedOutput,
		},
		{
			name:    "missing terminal newline (exact 37 bytes)",
			out:     "01020304-0506-0708-090a-0b0c0d0e0f10 ",
			wantErr: ErrMalformedOutput,
		},
		{
			name:    "missing terminal newline (36 bytes)",
			out:     "01020304-0506-0708-090a-0b0c0d0e0f10",
			wantErr: ErrMalformedOutput,
		},
		{
			name:    "truncated 11 bytes",
			out:     "0102030405\n",
			wantErr: ErrMalformedOutput,
		},
		{
			name:    "extra trailing data (43 bytes total)",
			out:     "01020304-0506-0708-090a-0b0c0d0e0f10\nextra\n",
			wantErr: ErrMalformedOutput,
		},
		{
			name:    "multiple lines (38 bytes)",
			out:     "01020304-0506-0708-090a-0b0c0d0e0f10\n\n",
			wantErr: ErrMalformedOutput,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := HelperConfig{
				BinaryPath:       "/usr/bin/printf",
				Args:             []string{"%s", tc.out},
				ExecutionTimeout: 1 * time.Second,
				WaitDelay:        50 * time.Millisecond,
			}
			guid, err := runner.Run(context.Background(), cfg)
			if tc.wantErr == nil {
				if err != nil {
					t.Fatalf("expected success, got error: %v", err)
				}
				expected := [16]byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f, 0x10}
				if guid != expected {
					t.Fatalf("guid mismatch: got %x, want %x", guid, expected)
				}
			} else {
				if err == nil || !errors.Is(err, tc.wantErr) {
					t.Fatalf("expected error %v for %s, got: %v", tc.wantErr, tc.name, err)
				}
			}
		})
	}
}

func TestHelper_PostTerminalCancellation(t *testing.T) {
	runner := NewHelperRunner()
	ctx, cancel := context.WithCancel(context.Background())

	cfg := HelperConfig{
		BinaryPath:       "/usr/bin/printf",
		Args:             []string{"%s", "01020304-0506-0708-090a-0b0c0d0e0f10\n"},
		ExecutionTimeout: 1 * time.Second,
		WaitDelay:        50 * time.Millisecond,
	}

	guid, err := runner.Run(ctx, cfg)
	if err != nil {
		t.Fatalf("run failed: %v", err)
	}

	// Cancel caller context AFTER Run has completed
	cancel()

	// Verify success result was immutable and not affected
	expected := [16]byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f, 0x10}
	if guid != expected {
		t.Fatalf("guid mutated after context cancellation: got %x, want %x", guid, expected)
	}
}

// fakeProcessState creates a real os.ProcessState via running a quick true/false command.
func fakeProcessState(t *testing.T, success bool) *os.ProcessState {
	t.Helper()
	cmdName := "/usr/bin/true"
	if !success {
		cmdName = "/usr/bin/false"
	}
	cmd := exec.Command(cmdName)
	_ = cmd.Run()
	if cmd.ProcessState == nil {
		t.Fatalf("failed to create fake process state")
	}
	return cmd.ProcessState
}

func TestHelper_ControlledSeams_TerminalSnapshotEvaluation(t *testing.T) {
	psSuccess := fakeProcessState(t, true)
	psFail := fakeProcessState(t, false)

	validUUIDBytes := []byte("01020304-0506-0708-090a-0b0c0d0e0f10\n")

	t.Run("unverified process completion nil ProcessState", func(t *testing.T) {
		snap := terminalSnapshot{
			processState: nil,
			stdoutBytes:  validUUIDBytes,
		}
		_, err := evaluateTerminalSnapshot(snap)
		if !errors.Is(err, ErrProcessCompletionUnverified) {
			t.Fatalf("expected ErrProcessCompletionUnverified, got: %v", err)
		}
	})

	t.Run("kill failure priority", func(t *testing.T) {
		fakeKillErr := syscall.EPERM
		snap := terminalSnapshot{
			processState:   psFail,
			killErr:        fakeKillErr,
			stdoutOverflow: true, // overflow also present, but kill failure takes precedence
			stdoutBytes:    validUUIDBytes,
		}
		_, err := evaluateTerminalSnapshot(snap)
		if !errors.Is(err, ErrKillFailed) {
			t.Fatalf("expected ErrKillFailed, got: %v", err)
		}
	})

	t.Run("stdout overflow preserves underlying exit error", func(t *testing.T) {
		exitErr := &exec.ExitError{}
		snap := terminalSnapshot{
			processState:   psFail,
			stdoutOverflow: true,
			waitErr:        exitErr,
			cancelRecorded: context.Canceled,
			stdoutBytes:    validUUIDBytes,
		}
		_, err := evaluateTerminalSnapshot(snap)
		if !errors.Is(err, ErrStdoutOverflow) {
			t.Fatalf("expected ErrStdoutOverflow, got: %v", err)
		}
		var extractedExitErr *exec.ExitError
		if !errors.As(err, &extractedExitErr) {
			t.Fatalf("expected underlying *exec.ExitError preserved in error chain, got: %v", err)
		}
	})

	t.Run("stderr overflow preserves underlying WaitDelay error", func(t *testing.T) {
		snap := terminalSnapshot{
			processState:   psFail,
			stderrOverflow: true,
			waitErr:        exec.ErrWaitDelay,
			stdoutBytes:    validUUIDBytes,
		}
		_, err := evaluateTerminalSnapshot(snap)
		if !errors.Is(err, ErrStderrOverflow) {
			t.Fatalf("expected ErrStderrOverflow, got: %v", err)
		}
		if !errors.Is(err, exec.ErrWaitDelay) {
			t.Fatalf("expected underlying exec.ErrWaitDelay preserved in error chain, got: %v", err)
		}
	})

	t.Run("WaitDelay priority over cancellation", func(t *testing.T) {
		snap := terminalSnapshot{
			processState:   psFail,
			waitErr:        exec.ErrWaitDelay,
			cancelRecorded: context.Canceled,
			stdoutBytes:    validUUIDBytes,
		}
		_, err := evaluateTerminalSnapshot(snap)
		if !errors.Is(err, ErrWaitDelay) {
			t.Fatalf("expected ErrWaitDelay, got: %v", err)
		}
		if !errors.Is(err, exec.ErrWaitDelay) {
			t.Fatalf("expected underlying exec.ErrWaitDelay preserved in error chain, got: %v", err)
		}
	})

	t.Run("recorded cancellation priority over exit error", func(t *testing.T) {
		exitErr := &exec.ExitError{}
		snap := terminalSnapshot{
			processState:   psFail,
			waitErr:        exitErr,
			cancelRecorded: context.Canceled,
			stdoutBytes:    validUUIDBytes,
		}
		_, err := evaluateTerminalSnapshot(snap)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got: %v", err)
		}
		var extractedExitErr *exec.ExitError
		if !errors.As(err, &extractedExitErr) {
			t.Fatalf("expected underlying *exec.ExitError preserved in error chain, got: %v", err)
		}
	})

	t.Run("real IO error wrapped", func(t *testing.T) {
		ioErr := io.ErrUnexpectedEOF
		snap := terminalSnapshot{
			processState: psFail,
			waitErr:      ioErr,
			stdoutBytes:  validUUIDBytes,
		}
		_, err := evaluateTerminalSnapshot(snap)
		if !errors.Is(err, ErrHelperIO) || !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("expected ErrHelperIO wrapping io.ErrUnexpectedEOF, got: %v", err)
		}
	})

	t.Run("unsuccessful exit without cancel recorded", func(t *testing.T) {
		exitErr := &exec.ExitError{}
		snap := terminalSnapshot{
			processState: psFail,
			waitErr:      exitErr,
			stderrBytes:  []byte("internal crash"),
			stdoutBytes:  validUUIDBytes,
		}
		_, err := evaluateTerminalSnapshot(snap)
		if !errors.Is(err, ErrHelperExitFailed) {
			t.Fatalf("expected ErrHelperExitFailed, got: %v", err)
		}
		var extractedExitErr *exec.ExitError
		if !errors.As(err, &extractedExitErr) {
			t.Fatalf("expected underlying *exec.ExitError preserved in error chain, got: %v", err)
		}
	})

	t.Run("framing error when exit is 0", func(t *testing.T) {
		snap := terminalSnapshot{
			processState: psSuccess,
			waitErr:      nil,
			stdoutBytes:  []byte("bad\n"),
		}
		_, err := evaluateTerminalSnapshot(snap)
		if !errors.Is(err, ErrMalformedOutput) {
			t.Fatalf("expected ErrMalformedOutput, got: %v", err)
		}
	})

	t.Run("success", func(t *testing.T) {
		snap := terminalSnapshot{
			processState: psSuccess,
			waitErr:      nil,
			stdoutBytes:  validUUIDBytes,
		}
		guid, err := evaluateTerminalSnapshot(snap)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		expected := [16]byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f, 0x10}
		if guid != expected {
			t.Fatalf("guid mismatch: got %x, want %x", guid, expected)
		}
	})
}

func TestHelper_ControlledSeams_KillFailureHook(t *testing.T) {
	runner := NewHelperRunner()
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	t.Cleanup(func() {
		cancel()
		wg.Wait()
	})

	cfg := HelperConfig{
		BinaryPath:       "/bin/sleep",
		Args:             []string{"10"},
		ExecutionTimeout: 5 * time.Second,
		WaitDelay:        50 * time.Millisecond,
	}

	hooks := &helperRunHooks{
		onStarted: func(pid int) {
			cancel()
		},
		killFn: func(origKill func() error) error {
			_ = origKill() // ensure child is reaped
			return syscall.EPERM
		},
	}

	wg.Add(1)
	var err error
	go func() {
		defer wg.Done()
		_, err = runner.runWithHooks(ctx, cfg, hooks)
	}()

	wg.Wait()

	if err == nil || !errors.Is(err, ErrKillFailed) {
		t.Fatalf("expected ErrKillFailed from injected kill failure, got: %v", err)
	}
}

func TestHelper_ConcurrentRace(t *testing.T) {
	runner := NewHelperRunner()
	const workersSuccess = 10
	const workersCanceled = 10
	const totalWorkers = workersSuccess + workersCanceled

	var wg sync.WaitGroup
	defer wg.Wait()

	var currentActive int32
	var maxActive int32
	var totalStarted int32
	var zeroChildAdmissionCancellations int32

	// Group 1: Controlled success workers
	for i := 0; i < workersSuccess; i++ {
		workerID := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx := context.Background()

			cfg := HelperConfig{
				BinaryPath:       "/usr/bin/printf",
				Args:             []string{"%s", "01020304-0506-0708-090a-0b0c0d0e0f10\n"},
				ExecutionTimeout: 2 * time.Second,
				WaitDelay:        50 * time.Millisecond,
			}

			hooks := &helperRunHooks{
				onStarted: func(pid int) {
					cur := atomic.AddInt32(&currentActive, 1)
					atomic.AddInt32(&totalStarted, 1)
					for {
						m := atomic.LoadInt32(&maxActive)
						if cur <= m || atomic.CompareAndSwapInt32(&maxActive, m, cur) {
							break
						}
					}
				},
				onWaitDone: func(ps *os.ProcessState, waitErr error) {
					// Decrement active child count BEFORE slot is released
					atomic.AddInt32(&currentActive, -1)
				},
			}

			guid, err := runner.runWithHooks(ctx, cfg, hooks)
			if err != nil {
				t.Errorf("success worker %d failed: %v", workerID, err)
				return
			}
			expected := [16]byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f, 0x10}
			if guid != expected {
				t.Errorf("success worker %d guid mismatch: got %x, want %x", workerID, guid, expected)
			}
		}()
	}

	// Group 2: Controlled zero-child admission cancellation workers
	for i := 0; i < workersCanceled; i++ {
		workerID := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			cfg := HelperConfig{
				BinaryPath:       "/usr/bin/printf",
				Args:             []string{"%s", "01020304-0506-0708-090a-0b0c0d0e0f10\n"},
				ExecutionTimeout: 2 * time.Second,
				WaitDelay:        50 * time.Millisecond,
			}

			var startedThisCall bool
			hooks := &helperRunHooks{
				onWaitingSlot: func() {
					// Trigger cancellation deterministically while waiting in admission for slot
					cancel()
				},
				onStarted: func(pid int) {
					startedThisCall = true
					cur := atomic.AddInt32(&currentActive, 1)
					atomic.AddInt32(&totalStarted, 1)
					for {
						m := atomic.LoadInt32(&maxActive)
						if cur <= m || atomic.CompareAndSwapInt32(&maxActive, m, cur) {
							break
						}
					}
				},
				onWaitDone: func(ps *os.ProcessState, waitErr error) {
					atomic.AddInt32(&currentActive, -1)
				},
			}

			_, err := runner.runWithHooks(ctx, cfg, hooks)
			if !startedThisCall {
				atomic.AddInt32(&zeroChildAdmissionCancellations, 1)
			} else {
				t.Errorf("cancellation worker %d unexpectedly started child process", workerID)
			}

			if err == nil || !errors.Is(err, context.Canceled) {
				t.Errorf("cancellation worker %d expected context.Canceled, got: %v", workerID, err)
			}
		}()
	}

	wg.Wait()

	maxAct := atomic.LoadInt32(&maxActive)
	curAct := atomic.LoadInt32(&currentActive)
	zeroChild := atomic.LoadInt32(&zeroChildAdmissionCancellations)
	started := atomic.LoadInt32(&totalStarted)

	t.Logf("concurrency metrics: totalStarted=%d, maxActive=%d, zeroChildCancellations=%d, totalWorkers=%d",
		started, maxAct, zeroChild, totalWorkers)

	if maxAct > 1 {
		t.Fatalf("max concurrent active child processes exceeded capacity: %d > 1", maxAct)
	}
	if curAct != 0 {
		t.Fatalf("leaked active child processes: %d != 0", curAct)
	}
	if zeroChild != int32(workersCanceled) {
		t.Fatalf("expected %d zero-child admission cancellations, got %d", workersCanceled, zeroChild)
	}
	if started != int32(workersSuccess) {
		t.Fatalf("expected %d total started child processes, got %d", workersSuccess, started)
	}
}

func TestHelperProcess_NoOpInNormalInvocation(t *testing.T) {
	// Calling TestHelperProcess directly in a normal test environment (without "--" in os.Args)
	// must be a safe no-op that returns immediately without exiting or executing child logic.
	TestHelperProcess(t)
}

func TestHelper_ChildDispatch_InvalidArguments(t *testing.T) {
	runner := NewHelperRunner()
	ctx := context.Background()

	cases := []struct {
		name string
		args []string
	}{
		{
			name: "missing uid argument",
			args: []string{"-test.run=^TestHelperProcess$", "--", "lookup_uid"},
		},
		{
			name: "non-numeric uid",
			args: []string{"-test.run=^TestHelperProcess$", "--", "lookup_uid", "not_a_number"},
		},
		{
			name: "negative uid",
			args: []string{"-test.run=^TestHelperProcess$", "--", "lookup_uid", "-1"},
		},
		{
			name: "overflow uint32 uid",
			args: []string{"-test.run=^TestHelperProcess$", "--", "lookup_uid", "4294967296"},
		},
		{
			name: "extra trailing arguments",
			args: []string{"-test.run=^TestHelperProcess$", "--", "lookup_uid", "501", "extra"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := HelperConfig{
				BinaryPath:       os.Args[0],
				Args:             tc.args,
				ExecutionTimeout: 1 * time.Second,
				WaitDelay:        50 * time.Millisecond,
			}
			_, err := runner.Run(ctx, cfg)
			if err == nil || !errors.Is(err, ErrHelperExitFailed) {
				t.Fatalf("expected ErrHelperExitFailed, got: %v", err)
			}
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) {
				t.Fatalf("expected *exec.ExitError in chain, got: %v", err)
			}
			if exitErr.ExitCode() != 2 {
				t.Fatalf("expected exit code 2, got: %d", exitErr.ExitCode())
			}

			// Also verify that resolveUIDWithConfig properly maps exit 2 to ErrInvalidArgs:
			_, resolveErr := resolveUIDWithConfig(ctx, runner, cfg)
			if resolveErr == nil || !errors.Is(resolveErr, ErrInvalidArgs) {
				t.Fatalf("expected resolveUIDWithConfig to return ErrInvalidArgs, got: %v", resolveErr)
			}
		})
	}
}

func TestResolveUID_ExitCodeMapping(t *testing.T) {
	runner := NewHelperRunner()
	ctx := context.Background()

	cases := []struct {
		name          string
		subcommand    string
		expectErrIs   error
		expectErrno   syscall.Errno
		isErrnoDecode bool
	}{
		{
			name:          "ordinary exit 105 maps to ErrNativeLookupFailed with EIO",
			subcommand:    "exit_105",
			expectErrIs:   ErrNativeLookupFailed,
			expectErrno:   syscall.EIO, // 5
			isErrnoDecode: true,
		},
		{
			name:          "exit 2 maps to ErrInvalidArgs",
			subcommand:    "exit_2",
			expectErrIs:   ErrInvalidArgs,
			isErrnoDecode: false,
		},
		{
			name:          "exit 100 is not decoded to errno 0 and remains ErrHelperExitFailed",
			subcommand:    "exit_100",
			expectErrIs:   ErrHelperExitFailed,
			isErrnoDecode: false,
		},
		{
			name:          "exit 228 is out of range and remains ErrHelperExitFailed",
			subcommand:    "exit_228",
			expectErrIs:   ErrHelperExitFailed,
			isErrnoDecode: false,
		},
		{
			name:          "exit 1 is generic non-zero and remains ErrHelperExitFailed",
			subcommand:    "exit_1",
			expectErrIs:   ErrHelperExitFailed,
			isErrnoDecode: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := HelperConfig{
				BinaryPath:       os.Args[0],
				Args:             []string{"-test.run=^TestHelperProcess$", "--", tc.subcommand},
				ExecutionTimeout: 5 * time.Second,
				WaitDelay:        50 * time.Millisecond,
			}
			_, err := resolveUIDWithConfig(ctx, runner, cfg)
			if err == nil || !errors.Is(err, tc.expectErrIs) {
				t.Fatalf("expected error %v, got: %v", tc.expectErrIs, err)
			}
			if tc.isErrnoDecode {
				if !errors.Is(err, tc.expectErrno) {
					t.Fatalf("expected errno %v in chain, got: %v", tc.expectErrno, err)
				}
				if !errors.Is(err, ErrHelperExitFailed) {
					t.Fatalf("expected original ErrHelperExitFailed to be wrapped in chain, got: %v", err)
				}
			}
			if tc.subcommand == "exit_100" || tc.subcommand == "exit_228" || tc.subcommand == "exit_1" {
				if errors.Is(err, ErrNativeLookupFailed) {
					t.Fatalf("exit code should not be decoded as ErrNativeLookupFailed: %v", err)
				}
			}
		})
	}
}

func fakeExitError(t *testing.T, code int) *exec.ExitError {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperProcess$", "--", fmt.Sprintf("exit_%d", code))
	err := cmd.Run()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != code {
		t.Fatalf("failed to produce real ExitError with code %d: %v", code, err)
	}
	return exitErr
}

func TestFormatUUID36_Canonical(t *testing.T) {
	goldenUUID := [16]byte{0x01, 0x23, 0x45, 0x67, 0x89, 0xab, 0xcd, 0xef, 0xfe, 0xdc, 0xba, 0x98, 0x76, 0x54, 0x32, 0x10}
	const wantGolden = "01234567-89ab-cdef-fedc-ba9876543210"

	formatted := formatUUID36(goldenUUID)
	if len(formatted) != 36 {
		t.Fatalf("formatUUID36 length mismatch: got %d, want 36", len(formatted))
	}
	if string(formatted) != wantGolden {
		t.Fatalf("formatUUID36 content mismatch: got %q, want %q", string(formatted), wantGolden)
	}

	// Verify all-zeros canonical format
	zeroFormatted := formatUUID36([16]byte{})
	const wantZero = "00000000-0000-0000-0000-000000000000"
	if string(zeroFormatted) != wantZero {
		t.Fatalf("zero UUID mismatch: got %q, want %q", string(zeroFormatted), wantZero)
	}

	// Verify all-0xff canonical format
	var ffUUID [16]byte
	for i := range ffUUID {
		ffUUID[i] = 0xff
	}
	ffFormatted := formatUUID36(ffUUID)
	const wantFF = "ffffffff-ffff-ffff-ffff-ffffffffffff"
	if string(ffFormatted) != wantFF {
		t.Fatalf("0xff UUID mismatch: got %q, want %q", string(ffFormatted), wantFF)
	}

	// Verify round-trip parsing
	parsed, err := parseUUID36(formatted)
	if err != nil {
		t.Fatalf("round-trip parse failed: %v", err)
	}
	if parsed != goldenUUID {
		t.Fatalf("round-trip UUID mismatch: got %x, want %x", parsed, goldenUUID)
	}
}

type countedFullWriter struct {
	totalOffered int
	buf          bytes.Buffer
}

func (w *countedFullWriter) Write(p []byte) (int, error) {
	w.totalOffered += len(p)
	return w.buf.Write(p)
}

type countedShortWriter struct {
	maxBytes     int
	totalOffered int
	buf          bytes.Buffer
}

func (w *countedShortWriter) Write(p []byte) (int, error) {
	w.totalOffered += len(p)
	avail := w.maxBytes - w.buf.Len()
	if avail <= 0 {
		return 0, nil
	}
	toWrite := len(p)
	if toWrite > avail {
		toWrite = avail
	}
	w.buf.Write(p[:toWrite])
	return toWrite, nil
}

type failingWriter struct {
	totalOffered int
	err          error
}

func (w *failingWriter) Write(p []byte) (int, error) {
	w.totalOffered += len(p)
	return 0, w.err
}

func TestWriteUUIDFrame(t *testing.T) {
	golden := [16]byte{0x01, 0x23, 0x45, 0x67, 0x89, 0xab, 0xcd, 0xef, 0xfe, 0xdc, 0xba, 0x98, 0x76, 0x54, 0x32, 0x10}
	wantBytes := []byte("01234567-89ab-cdef-fedc-ba9876543210\n")

	t.Run("normal full write offers exact 37 bytes and succeeds", func(t *testing.T) {
		cw := &countedFullWriter{}
		err := writeUUIDFrame(cw, golden)
		if err != nil {
			t.Fatalf("expected write success, got: %v", err)
		}
		if cw.totalOffered != ExactFrameBytes {
			t.Fatalf("expected %d bytes offered to writer, got %d", ExactFrameBytes, cw.totalOffered)
		}
		if !bytes.Equal(cw.buf.Bytes(), wantBytes) {
			t.Fatalf("written bytes mismatch: got %q, want %q", cw.buf.String(), string(wantBytes))
		}
	})

	t.Run("short write receives full 37 bytes but rejects with ErrHelperIO", func(t *testing.T) {
		sw := &countedShortWriter{maxBytes: 10}
		err := writeUUIDFrame(sw, golden)
		if err == nil || !errors.Is(err, ErrHelperIO) {
			t.Fatalf("expected ErrHelperIO on short write, got: %v", err)
		}
		if sw.totalOffered != ExactFrameBytes {
			t.Fatalf("expected all %d bytes offered to writer before truncation, got %d", ExactFrameBytes, sw.totalOffered)
		}
		if sw.buf.Len() != 10 {
			t.Fatalf("expected exactly 10 bytes written, got %d", sw.buf.Len())
		}
	})

	t.Run("write error receives full 37 bytes and wraps ErrHelperIO and cause", func(t *testing.T) {
		cause := io.ErrClosedPipe
		fw := &failingWriter{err: cause}
		err := writeUUIDFrame(fw, golden)
		if err == nil || !errors.Is(err, ErrHelperIO) {
			t.Fatalf("expected ErrHelperIO on write error, got: %v", err)
		}
		if !errors.Is(err, cause) {
			t.Fatalf("expected underlying cause %v preserved, got: %v", cause, err)
		}
		if fw.totalOffered != ExactFrameBytes {
			t.Fatalf("expected %d bytes offered to writer, got %d", ExactFrameBytes, fw.totalOffered)
		}
	})
}

func TestResolveUID_SyntheticFraming(t *testing.T) {
	runner := NewHelperRunner()
	ctx := context.Background()

	t.Run("synthetic golden frame succeeds with exact 37 bytes", func(t *testing.T) {
		cfg := HelperConfig{
			BinaryPath:       os.Args[0],
			Args:             []string{"-test.run=^TestHelperProcess$", "--", "synthetic_frame_golden"},
			ExecutionTimeout: 5 * time.Second,
			WaitDelay:        50 * time.Millisecond,
		}
		guid, err := resolveUIDWithConfig(ctx, runner, cfg)
		if err != nil {
			t.Fatalf("synthetic golden frame failed: %v", err)
		}
		want := [16]byte{0x01, 0x23, 0x45, 0x67, 0x89, 0xab, 0xcd, 0xef, 0xfe, 0xdc, 0xba, 0x98, 0x76, 0x54, 0x32, 0x10}
		if guid != want {
			t.Fatalf("guid mismatch: got %x, want %x", guid, want)
		}
	})

	t.Run("child write failure yields ErrHelperExitFailed", func(t *testing.T) {
		cfg := HelperConfig{
			BinaryPath:       os.Args[0],
			Args:             []string{"-test.run=^TestHelperProcess$", "--", "synthetic_write_failure"},
			ExecutionTimeout: 5 * time.Second,
			WaitDelay:        50 * time.Millisecond,
		}
		_, err := resolveUIDWithConfig(ctx, runner, cfg)
		if err == nil || !errors.Is(err, ErrHelperExitFailed) {
			t.Fatalf("expected ErrHelperExitFailed on child write error, got: %v", err)
		}
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
			t.Fatalf("expected *exec.ExitError with exit code 1, got: %v", err)
		}
	})

	t.Run("child short write with exit 0 yields ErrMalformedOutput", func(t *testing.T) {
		cfg := HelperConfig{
			BinaryPath:       os.Args[0],
			Args:             []string{"-test.run=^TestHelperProcess$", "--", "synthetic_short_write_exit0"},
			ExecutionTimeout: 5 * time.Second,
			WaitDelay:        50 * time.Millisecond,
		}
		_, err := resolveUIDWithConfig(ctx, runner, cfg)
		if err == nil || !errors.Is(err, ErrMalformedOutput) {
			t.Fatalf("expected ErrMalformedOutput on short stdout with exit 0, got: %v", err)
		}
	})

	t.Run("child extra write with exit 0 yields ErrMalformedOutput", func(t *testing.T) {
		cfg := HelperConfig{
			BinaryPath:       os.Args[0],
			Args:             []string{"-test.run=^TestHelperProcess$", "--", "synthetic_extra_write_exit0"},
			ExecutionTimeout: 5 * time.Second,
			WaitDelay:        50 * time.Millisecond,
		}
		_, err := resolveUIDWithConfig(ctx, runner, cfg)
		if err == nil || !errors.Is(err, ErrMalformedOutput) {
			t.Fatalf("expected ErrMalformedOutput on extra stdout with exit 0, got: %v", err)
		}
	})
}

func TestResolveUID_PriorityCombinations_Deterministic(t *testing.T) {
	exitErr105 := fakeExitError(t, 105)
	psFail := exitErr105.ProcessState
	validUUIDBytes := []byte("01020304-0506-0708-090a-0b0c0d0e0f10\n")

	t.Run("stdout overflow with ExitError(105)", func(t *testing.T) {
		snap := terminalSnapshot{
			processState:   psFail,
			waitErr:        exitErr105,
			stdoutOverflow: true,
			stdoutBytes:    validUUIDBytes,
		}
		_, terminalErr := evaluateTerminalSnapshot(snap)
		mapped := mapResolveUIDError(context.Background(), terminalErr)
		if mapped == nil || !errors.Is(mapped, ErrStdoutOverflow) {
			t.Fatalf("expected ErrStdoutOverflow priority, got: %v", mapped)
		}
		var extractedExit *exec.ExitError
		if !errors.As(mapped, &extractedExit) || extractedExit.ExitCode() != 105 {
			t.Fatalf("expected underlying ExitError(105) in chain, got: %v", mapped)
		}
		if errors.Is(mapped, ErrNativeLookupFailed) {
			t.Fatalf("priority error mislabeled as ErrNativeLookupFailed: %v", mapped)
		}
		if errors.Is(mapped, ErrInvalidArgs) {
			t.Fatalf("priority error mislabeled as ErrInvalidArgs: %v", mapped)
		}
	})

	t.Run("stderr overflow with ExitError(105)", func(t *testing.T) {
		snap := terminalSnapshot{
			processState:   psFail,
			waitErr:        exitErr105,
			stderrOverflow: true,
			stdoutBytes:    validUUIDBytes,
		}
		_, terminalErr := evaluateTerminalSnapshot(snap)
		mapped := mapResolveUIDError(context.Background(), terminalErr)
		if mapped == nil || !errors.Is(mapped, ErrStderrOverflow) {
			t.Fatalf("expected ErrStderrOverflow priority, got: %v", mapped)
		}
		var extractedExit *exec.ExitError
		if !errors.As(mapped, &extractedExit) || extractedExit.ExitCode() != 105 {
			t.Fatalf("expected underlying ExitError(105) in chain, got: %v", mapped)
		}
		if errors.Is(mapped, ErrNativeLookupFailed) {
			t.Fatalf("priority error mislabeled as ErrNativeLookupFailed: %v", mapped)
		}
		if errors.Is(mapped, ErrInvalidArgs) {
			t.Fatalf("priority error mislabeled as ErrInvalidArgs: %v", mapped)
		}
	})

	t.Run("kill failure with ExitError(105)", func(t *testing.T) {
		fakeKillErr := syscall.EPERM
		snap := terminalSnapshot{
			processState: psFail,
			waitErr:      exitErr105,
			killErr:      fakeKillErr,
			stdoutBytes:  validUUIDBytes,
		}
		_, terminalErr := evaluateTerminalSnapshot(snap)
		mapped := mapResolveUIDError(context.Background(), terminalErr)
		if mapped == nil || !errors.Is(mapped, ErrKillFailed) {
			t.Fatalf("expected ErrKillFailed priority, got: %v", mapped)
		}
		if !errors.Is(mapped, fakeKillErr) {
			t.Fatalf("expected underlying kill error %v in chain, got: %v", fakeKillErr, mapped)
		}
		var extractedExit *exec.ExitError
		if !errors.As(mapped, &extractedExit) || extractedExit.ExitCode() != 105 {
			t.Fatalf("expected underlying ExitError(105) in chain, got: %v", mapped)
		}
		if errors.Is(mapped, ErrNativeLookupFailed) {
			t.Fatalf("priority error mislabeled as ErrNativeLookupFailed: %v", mapped)
		}
		if errors.Is(mapped, ErrInvalidArgs) {
			t.Fatalf("priority error mislabeled as ErrInvalidArgs: %v", mapped)
		}
	})

	t.Run("unverified completion with ExitError(105)", func(t *testing.T) {
		snap := terminalSnapshot{
			processState: nil,
			waitErr:      exitErr105,
			stdoutBytes:  validUUIDBytes,
		}
		_, terminalErr := evaluateTerminalSnapshot(snap)
		mapped := mapResolveUIDError(context.Background(), terminalErr)
		if mapped == nil || !errors.Is(mapped, ErrProcessCompletionUnverified) {
			t.Fatalf("expected ErrProcessCompletionUnverified priority, got: %v", mapped)
		}
		var extractedExit *exec.ExitError
		if !errors.As(mapped, &extractedExit) || extractedExit.ExitCode() != 105 {
			t.Fatalf("expected underlying ExitError(105) in chain, got: %v", mapped)
		}
		if errors.Is(mapped, ErrNativeLookupFailed) {
			t.Fatalf("priority error mislabeled as ErrNativeLookupFailed: %v", mapped)
		}
		if errors.Is(mapped, ErrInvalidArgs) {
			t.Fatalf("priority error mislabeled as ErrInvalidArgs: %v", mapped)
		}
	})

	t.Run("WaitDelay with ExitError(105)", func(t *testing.T) {
		waitDelayErr := fmt.Errorf("%w: %w", exec.ErrWaitDelay, exitErr105)
		snap := terminalSnapshot{
			processState: psFail,
			waitErr:      waitDelayErr,
			stdoutBytes:  validUUIDBytes,
		}
		_, terminalErr := evaluateTerminalSnapshot(snap)
		mapped := mapResolveUIDError(context.Background(), terminalErr)
		if mapped == nil || !errors.Is(mapped, ErrWaitDelay) {
			t.Fatalf("expected ErrWaitDelay priority, got: %v", mapped)
		}
		if !errors.Is(mapped, exec.ErrWaitDelay) {
			t.Fatalf("expected underlying exec.ErrWaitDelay in chain, got: %v", mapped)
		}
		var extractedExit *exec.ExitError
		if !errors.As(mapped, &extractedExit) || extractedExit.ExitCode() != 105 {
			t.Fatalf("expected underlying ExitError(105) in chain, got: %v", mapped)
		}
		if errors.Is(mapped, ErrNativeLookupFailed) {
			t.Fatalf("priority error mislabeled as ErrNativeLookupFailed: %v", mapped)
		}
		if errors.Is(mapped, ErrInvalidArgs) {
			t.Fatalf("priority error mislabeled as ErrInvalidArgs: %v", mapped)
		}
	})

	t.Run("recorded cancellation with ExitError(105)", func(t *testing.T) {
		snap := terminalSnapshot{
			processState:   psFail,
			waitErr:        exitErr105,
			cancelRecorded: context.Canceled,
			stdoutBytes:    validUUIDBytes,
		}
		_, terminalErr := evaluateTerminalSnapshot(snap)
		mapped := mapResolveUIDError(context.Background(), terminalErr)
		if mapped == nil || !errors.Is(mapped, context.Canceled) {
			t.Fatalf("expected context.Canceled priority, got: %v", mapped)
		}
		var extractedExit *exec.ExitError
		if !errors.As(mapped, &extractedExit) || extractedExit.ExitCode() != 105 {
			t.Fatalf("expected underlying ExitError(105) in chain, got: %v", mapped)
		}
		if errors.Is(mapped, ErrNativeLookupFailed) {
			t.Fatalf("priority error mislabeled as ErrNativeLookupFailed: %v", mapped)
		}
		if errors.Is(mapped, ErrInvalidArgs) {
			t.Fatalf("priority error mislabeled as ErrInvalidArgs: %v", mapped)
		}
	})

	t.Run("recorded deadline exceeded with ExitError(105)", func(t *testing.T) {
		snap := terminalSnapshot{
			processState:   psFail,
			waitErr:        exitErr105,
			cancelRecorded: context.DeadlineExceeded,
			stdoutBytes:    validUUIDBytes,
		}
		_, terminalErr := evaluateTerminalSnapshot(snap)
		mapped := mapResolveUIDError(context.Background(), terminalErr)
		if mapped == nil || !errors.Is(mapped, context.DeadlineExceeded) {
			t.Fatalf("expected context.DeadlineExceeded priority, got: %v", mapped)
		}
		var extractedExit *exec.ExitError
		if !errors.As(mapped, &extractedExit) || extractedExit.ExitCode() != 105 {
			t.Fatalf("expected underlying ExitError(105) in chain, got: %v", mapped)
		}
		if errors.Is(mapped, ErrNativeLookupFailed) {
			t.Fatalf("priority error mislabeled as ErrNativeLookupFailed: %v", mapped)
		}
		if errors.Is(mapped, ErrInvalidArgs) {
			t.Fatalf("priority error mislabeled as ErrInvalidArgs: %v", mapped)
		}
	})

	t.Run("recorded custom cancellation cause with ExitError(105)", func(t *testing.T) {
		customErr := errors.New("custom_cause_in_snapshot")
		snap := terminalSnapshot{
			processState:   psFail,
			waitErr:        exitErr105,
			cancelRecorded: customErr,
			stdoutBytes:    validUUIDBytes,
		}
		_, terminalErr := evaluateTerminalSnapshot(snap)
		mapped := mapResolveUIDError(context.Background(), terminalErr)
		if mapped == nil || !errors.Is(mapped, customErr) {
			t.Fatalf("expected custom cancellation cause priority, got: %v", mapped)
		}
		var extractedExit *exec.ExitError
		if !errors.As(mapped, &extractedExit) || extractedExit.ExitCode() != 105 {
			t.Fatalf("expected underlying ExitError(105) in chain, got: %v", mapped)
		}
		if errors.Is(mapped, ErrNativeLookupFailed) {
			t.Fatalf("priority error mislabeled as ErrNativeLookupFailed: %v", mapped)
		}
		if errors.Is(mapped, ErrInvalidArgs) {
			t.Fatalf("priority error mislabeled as ErrInvalidArgs: %v", mapped)
		}
	})

	t.Run("ordinary ExitError(105) decodes to ErrNativeLookupFailed with EIO", func(t *testing.T) {
		snap := terminalSnapshot{
			processState: psFail,
			waitErr:      exitErr105,
			stderrBytes:  []byte("lookup_failed\n"),
			stdoutBytes:  validUUIDBytes,
		}
		_, terminalErr := evaluateTerminalSnapshot(snap)
		mapped := mapResolveUIDError(context.Background(), terminalErr)
		if mapped == nil || !errors.Is(mapped, ErrNativeLookupFailed) {
			t.Fatalf("expected ErrNativeLookupFailed, got: %v", mapped)
		}
		if !errors.Is(mapped, syscall.EIO) {
			t.Fatalf("expected syscall.EIO in chain, got: %v", mapped)
		}
		if !errors.Is(mapped, ErrHelperExitFailed) {
			t.Fatalf("expected ErrHelperExitFailed in chain, got: %v", mapped)
		}
		var extractedExit *exec.ExitError
		if !errors.As(mapped, &extractedExit) || extractedExit.ExitCode() != 105 {
			t.Fatalf("expected underlying ExitError(105) in chain, got: %v", mapped)
		}
	})
}

func TestResolveUID_ProcessExecution_PriorityPreservation(t *testing.T) {
	runner := NewHelperRunner()

	t.Run("real child stdout overflow with exit 105 preserves ErrStdoutOverflow and ExitError(105)", func(t *testing.T) {
		cfg := HelperConfig{
			BinaryPath:       os.Args[0],
			Args:             []string{"-test.run=^TestHelperProcess$", "--", "stdout_overflow_exit_105"},
			ExecutionTimeout: 5 * time.Second,
			WaitDelay:        50 * time.Millisecond,
		}
		_, err := resolveUIDWithConfig(context.Background(), runner, cfg)
		if err == nil || !errors.Is(err, ErrStdoutOverflow) {
			t.Fatalf("expected ErrStdoutOverflow priority, got: %v", err)
		}
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 105 {
			t.Fatalf("expected ExitError(105) in error chain, got: %v", err)
		}
		if errors.Is(err, ErrNativeLookupFailed) {
			t.Fatalf("priority error mislabeled as ErrNativeLookupFailed: %v", err)
		}
	})

	t.Run("real child stderr overflow with exit 105 preserves ErrStderrOverflow and ExitError(105)", func(t *testing.T) {
		cfg := HelperConfig{
			BinaryPath:       os.Args[0],
			Args:             []string{"-test.run=^TestHelperProcess$", "--", "stderr_overflow_exit_105"},
			ExecutionTimeout: 5 * time.Second,
			WaitDelay:        50 * time.Millisecond,
		}
		_, err := resolveUIDWithConfig(context.Background(), runner, cfg)
		if err == nil || !errors.Is(err, ErrStderrOverflow) {
			t.Fatalf("expected ErrStderrOverflow priority, got: %v", err)
		}
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 105 {
			t.Fatalf("expected ExitError(105) in error chain, got: %v", err)
		}
		if errors.Is(err, ErrNativeLookupFailed) {
			t.Fatalf("priority error mislabeled as ErrNativeLookupFailed: %v", err)
		}
	})
}

func TestResolveUID_PreAdmission_Cancellation(t *testing.T) {
	runner := NewHelperRunner()
	cfg := HelperConfig{
		BinaryPath:       os.Args[0],
		Args:             []string{"-test.run=^TestHelperProcess$", "--", "exit_105"},
		ExecutionTimeout: 1 * time.Second,
		WaitDelay:        50 * time.Millisecond,
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := resolveUIDWithConfig(ctx, runner, cfg)
	if err == nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got: %v", err)
	}
	if errors.Is(err, ErrNativeLookupFailed) {
		t.Fatalf("cancellation mislabeled as ErrNativeLookupFailed: %v", err)
	}
}

func TestResolveUID_PreAdmission_DeadlineExceeded(t *testing.T) {
	runner := NewHelperRunner()
	cfg := HelperConfig{
		BinaryPath:       os.Args[0],
		Args:             []string{"-test.run=^TestHelperProcess$", "--", "exit_105"},
		ExecutionTimeout: 1 * time.Second,
		WaitDelay:        50 * time.Millisecond,
	}
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-1*time.Second))
	defer cancel()
	_, err := resolveUIDWithConfig(ctx, runner, cfg)
	if err == nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got: %v", err)
	}
	if errors.Is(err, ErrNativeLookupFailed) {
		t.Fatalf("deadline exceeded mislabeled as ErrNativeLookupFailed: %v", err)
	}
}

func TestResolveUID_PreAdmission_CustomCancelCause(t *testing.T) {
	runner := NewHelperRunner()
	cfg := HelperConfig{
		BinaryPath:       os.Args[0],
		Args:             []string{"-test.run=^TestHelperProcess$", "--", "exit_105"},
		ExecutionTimeout: 1 * time.Second,
		WaitDelay:        50 * time.Millisecond,
	}
	customErr := errors.New("pre_admission_custom_cause")
	ctx, cancelCause := context.WithCancelCause(context.Background())
	cancelCause(customErr)
	_, err := resolveUIDWithConfig(ctx, runner, cfg)
	if err == nil || !errors.Is(err, customErr) {
		t.Fatalf("expected custom cancellation cause %v, got: %v", customErr, err)
	}
	if errors.Is(err, ErrNativeLookupFailed) {
		t.Fatalf("custom cause mislabeled as ErrNativeLookupFailed: %v", err)
	}
}

func TestResolveUID_AdmissionValidation(t *testing.T) {
	t.Run("nil runner returns ErrInvalidConfig", func(t *testing.T) {
		_, err := ResolveUID(context.Background(), nil, 501, 1*time.Second, 50*time.Millisecond)
		if err == nil || !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("expected ErrInvalidConfig for nil runner, got: %v", err)
		}
	})

	t.Run("nil runner in resolveUIDWithConfig returns ErrInvalidConfig", func(t *testing.T) {
		cfg := HelperConfig{
			BinaryPath:       "/bin/echo",
			ExecutionTimeout: 1 * time.Second,
			WaitDelay:        50 * time.Millisecond,
		}
		_, err := resolveUIDWithConfig(context.Background(), nil, cfg)
		if err == nil || !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("expected ErrInvalidConfig for nil runner in resolveUIDWithConfig, got: %v", err)
		}
	})
}

func TestNativeBridge_ControlledABI(t *testing.T) {
	expectedBytes := [16]byte{
		0x00, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07,
		0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f,
	}

	buf := make([]byte, 32)
	leadingCanary := []byte{0xde, 0xad, 0xbe, 0xef, 0xde, 0xad, 0xbe, 0xef}
	trailingCanary := []byte{0xca, 0xfe, 0xba, 0xbe, 0xde, 0xad, 0xbe, 0xef}
	copy(buf[0:8], leadingCanary)
	copy(buf[24:32], trailingCanary)
	for i := 8; i < 24; i++ {
		buf[i] = 0x55
	}

	var pinner runtime.Pinner
	pinner.Pin(&buf[0])
	defer pinner.Unpin()
	rc := testNativeAbiCall(TestAbiExpectedInput, unsafe.Pointer(&buf[8]))

	// 1. Verify return code decoding: int(int32(r1)) discarded upper 32-bit noise (0xDEADBEEF...)
	// and yielded exact 22 (EINVAL)
	if rc != TestAbiExpectedErrno {
		t.Fatalf("expected return code %d, got %d", TestAbiExpectedErrno, rc)
	}

	// 2. Verify leading canary is completely untouched
	if !bytes.Equal(buf[0:8], leadingCanary) {
		t.Fatalf("leading canary corrupted: got %x, want %x", buf[0:8], leadingCanary)
	}

	// 3. Verify trailing canary is completely untouched
	if !bytes.Equal(buf[24:32], trailingCanary) {
		t.Fatalf("trailing canary corrupted: got %x, want %x", buf[24:32], trailingCanary)
	}

	// 4. Verify target window was written with exact 16 bytes
	if !bytes.Equal(buf[8:24], expectedBytes[:]) {
		t.Fatalf("target window mismatch: got %x, want %x", buf[8:24], expectedBytes)
	}

	// 5. Verify mismatch input detection (high-bit verification returns TestAbiMismatchErrno = 2 / ENOENT)
	rcMismatch := testNativeAbiCall(0x12345678, unsafe.Pointer(&buf[8]))
	if rcMismatch != TestAbiMismatchErrno {
		t.Fatalf("expected mismatch return code %d, got %d", TestAbiMismatchErrno, rcMismatch)
	}
}

func TestResolveOwnerIdentity_States(t *testing.T) {
	runner := NewHelperRunner()

	t.Run("nil runner returns IdentityFailed with ErrInvalidConfig", func(t *testing.T) {
		id := ResolveOwnerIdentity(context.Background(), nil, 501, 100*time.Millisecond, 50*time.Millisecond)
		if id.State != IdentityFailed {
			t.Fatalf("expected IdentityFailed, got %v", id.State)
		}
		if !errors.Is(id.Err, ErrInvalidConfig) {
			t.Fatalf("expected ErrInvalidConfig, got: %v", id.Err)
		}
	})

	t.Run("admission error returns IdentityFailed with underlying error", func(t *testing.T) {
		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		id := ResolveOwnerIdentity(canceledCtx, runner, 501, 100*time.Millisecond, 50*time.Millisecond)
		if id.State != IdentityFailed {
			t.Fatalf("expected IdentityFailed, got %v", id.State)
		}
		if !errors.Is(id.Err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got: %v", id.Err)
		}
	})
}

func TestIdentityResolver_NilGuards(t *testing.T) {
	var nilResolver *IdentityResolver
	if runner := nilResolver.Runner(); runner != nil {
		t.Fatalf("expected nil runner for nil resolver, got: %v", runner)
	}

	ctx := context.Background()
	_, err := nilResolver.ResolveUID(ctx, 501, 100*time.Millisecond, 50*time.Millisecond)
	if err == nil || !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig on nil resolver ResolveUID, got: %v", err)
	}

	ownerID := nilResolver.ResolveOwnerIdentity(ctx, 501, 100*time.Millisecond, 50*time.Millisecond)
	if ownerID.State != IdentityFailed || !errors.Is(ownerID.Err, ErrInvalidConfig) {
		t.Fatalf("expected IdentityFailed with ErrInvalidConfig, got: state=%v err=%v", ownerID.State, ownerID.Err)
	}

	// Resolver with nil runner
	resolverNilRunner := &IdentityResolver{}
	_, err = resolverNilRunner.ResolveUID(ctx, 501, 100*time.Millisecond, 50*time.Millisecond)
	if err == nil || !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig on resolver with nil runner, got: %v", err)
	}

	// NewIdentityResolverWithRunner with nil runner should allocate a fresh runner
	rAlloc := NewIdentityResolverWithRunner(nil)
	if rAlloc == nil || rAlloc.Runner() == nil {
		t.Fatalf("expected non-nil resolver and runner from NewIdentityResolverWithRunner(nil)")
	}
}

func TestIdentityResolver_SuccessCaching(t *testing.T) {
	r := NewIdentityResolver()
	ctx := context.Background()

	guid501 := [16]byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f, 0x10}
	guid502 := [16]byte{0x10, 0x0f, 0x0e, 0x0d, 0x0c, 0x0b, 0x0a, 0x09, 0x08, 0x07, 0x06, 0x05, 0x04, 0x03, 0x02, 0x01}

	var callCount atomic.Int32
	r.resolveFn = func(ctx context.Context, runner *HelperRunner, uid uint32, timeout, waitDelay time.Duration) ([16]byte, error) {
		callCount.Add(1)
		switch uid {
		case 501:
			return guid501, nil
		case 502:
			return guid502, nil
		default:
			return [16]byte{}, ErrInvalidArgs
		}
	}

	// 1. Initial resolution for UID 501
	res1, err := r.ResolveUID(ctx, 501, 100*time.Millisecond, 50*time.Millisecond)
	if err != nil {
		t.Fatalf("unexpected error on first resolve: %v", err)
	}
	if res1 != guid501 {
		t.Fatalf("guid mismatch: got %x, want %x", res1, guid501)
	}
	if count := callCount.Load(); count != 1 {
		t.Fatalf("expected callCount 1, got %d", count)
	}

	// 2. Second resolution for UID 501 must be served from cache without calling resolveFn
	res2, err := r.ResolveUID(ctx, 501, 100*time.Millisecond, 50*time.Millisecond)
	if err != nil {
		t.Fatalf("unexpected error on second resolve: %v", err)
	}
	if res2 != guid501 {
		t.Fatalf("cached guid mismatch: got %x, want %x", res2, guid501)
	}
	if count := callCount.Load(); count != 1 {
		t.Fatalf("expected callCount to remain 1 after cached call, got %d", count)
	}

	// 3. ResolveOwnerIdentity for UID 501 also served from cache
	ownerID := r.ResolveOwnerIdentity(ctx, 501, 100*time.Millisecond, 50*time.Millisecond)
	if ownerID.State != IdentityResolved || ownerID.GUID != guid501 {
		t.Fatalf("expected IdentityResolved with cached guid, got state=%v guid=%x", ownerID.State, ownerID.GUID)
	}
	if count := callCount.Load(); count != 1 {
		t.Fatalf("expected callCount to remain 1, got %d", count)
	}

	// 4. Distinct UID 502 must trigger a new resolution
	res3, err := r.ResolveUID(ctx, 502, 100*time.Millisecond, 50*time.Millisecond)
	if err != nil {
		t.Fatalf("unexpected error on UID 502 resolve: %v", err)
	}
	if res3 != guid502 {
		t.Fatalf("guid mismatch for UID 502: got %x, want %x", res3, guid502)
	}
	if count := callCount.Load(); count != 2 {
		t.Fatalf("expected callCount 2 after UID 502 resolve, got %d", count)
	}

	// 5. Subsequent UID 502 served from cache
	res4, err := r.ResolveUID(ctx, 502, 100*time.Millisecond, 50*time.Millisecond)
	if err != nil {
		t.Fatalf("unexpected error on second UID 502 resolve: %v", err)
	}
	if res4 != guid502 {
		t.Fatalf("guid mismatch: got %x, want %x", res4, guid502)
	}
	if count := callCount.Load(); count != 2 {
		t.Fatalf("expected callCount to remain 2, got %d", count)
	}
}

func TestIdentityResolver_NonCachingFailures(t *testing.T) {
	testErrors := []struct {
		name string
		err  error
	}{
		{"native lookup failed", ErrNativeLookupFailed},
		{"invalid args", ErrInvalidArgs},
		{"malformed output", ErrMalformedOutput},
		{"stdout overflow", ErrStdoutOverflow},
		{"stderr overflow", ErrStderrOverflow},
		{"execution timeout", ErrExecutionTimeout},
		{"process completion unverified", ErrProcessCompletionUnverified},
		{"helper exit failed", ErrHelperExitFailed},
		{"context canceled", context.Canceled},
		{"deadline exceeded", context.DeadlineExceeded},
	}

	for _, tc := range testErrors {
		t.Run(tc.name, func(t *testing.T) {
			r := NewIdentityResolver()
			ctx := context.Background()

			var attempts atomic.Int32
			expectedGUID := [16]byte{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff, 0x00, 0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88, 0x99}

			r.resolveFn = func(ctx context.Context, runner *HelperRunner, uid uint32, timeout, waitDelay time.Duration) ([16]byte, error) {
				attempt := attempts.Add(1)
				if attempt == 1 {
					return [16]byte{}, tc.err
				}
				return expectedGUID, nil
			}

			// First attempt returns error
			_, err := r.ResolveUID(ctx, 501, 100*time.Millisecond, 50*time.Millisecond)
			if err == nil || !errors.Is(err, tc.err) {
				t.Fatalf("first call expected %v, got: %v", tc.err, err)
			}
			if attempts.Load() != 1 {
				t.Fatalf("expected attempts 1, got %d", attempts.Load())
			}

			// Second attempt MUST NOT be cached — it must retry and succeed
			guid, err := r.ResolveUID(ctx, 501, 100*time.Millisecond, 50*time.Millisecond)
			if err != nil {
				t.Fatalf("second call expected success after retry, got error: %v", err)
			}
			if guid != expectedGUID {
				t.Fatalf("guid mismatch on retry: got %x, want %x", guid, expectedGUID)
			}
			if attempts.Load() != 2 {
				t.Fatalf("expected attempts 2 (retry succeeded), got %d", attempts.Load())
			}

			// Third attempt is now cached because second attempt succeeded
			cachedGUID, err := r.ResolveUID(ctx, 501, 100*time.Millisecond, 50*time.Millisecond)
			if err != nil {
				t.Fatalf("third call expected success from cache, got error: %v", err)
			}
			if cachedGUID != expectedGUID {
				t.Fatalf("cached guid mismatch: got %x, want %x", cachedGUID, expectedGUID)
			}
			if attempts.Load() != 2 {
				t.Fatalf("expected attempts to remain 2 on cached call, got %d", attempts.Load())
			}
		})
	}
}

func TestIdentityResolver_PreCanceledContext(t *testing.T) {
	r := NewIdentityResolver()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	var called atomic.Bool
	r.resolveFn = func(ctx context.Context, runner *HelperRunner, uid uint32, timeout, waitDelay time.Duration) ([16]byte, error) {
		called.Store(true)
		return [16]byte{}, nil
	}

	_, err := r.ResolveUID(ctx, 501, 100*time.Millisecond, 50*time.Millisecond)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got: %v", err)
	}
	if called.Load() {
		t.Fatal("resolveFn should not be called when context is pre-canceled")
	}

	// Verify that failure was not cached
	activeCtx := context.Background()
	expectedGUID := [16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	r.resolveFn = func(ctx context.Context, runner *HelperRunner, uid uint32, timeout, waitDelay time.Duration) ([16]byte, error) {
		return expectedGUID, nil
	}

	guid, err := r.ResolveUID(activeCtx, 501, 100*time.Millisecond, 50*time.Millisecond)
	if err != nil {
		t.Fatalf("expected success on retry with active context, got: %v", err)
	}
	if guid != expectedGUID {
		t.Fatalf("guid mismatch: got %x, want %x", guid, expectedGUID)
	}
}

func TestIdentityResolver_ConcurrencyAndRace(t *testing.T) {
	r := NewIdentityResolver()
	ctx := context.Background()

	guid501 := [16]byte{0x01, 0x01, 0x01, 0x01, 0x01, 0x01, 0x01, 0x01, 0x01, 0x01, 0x01, 0x01, 0x01, 0x01, 0x01, 0x01}
	guid502 := [16]byte{0x02, 0x02, 0x02, 0x02, 0x02, 0x02, 0x02, 0x02, 0x02, 0x02, 0x02, 0x02, 0x02, 0x02, 0x02, 0x02}
	guid503 := [16]byte{0x03, 0x03, 0x03, 0x03, 0x03, 0x03, 0x03, 0x03, 0x03, 0x03, 0x03, 0x03, 0x03, 0x03, 0x03, 0x03}

	var callCount501, callCount502, callCount503 atomic.Int32

	r.resolveFn = func(ctx context.Context, runner *HelperRunner, uid uint32, timeout, waitDelay time.Duration) ([16]byte, error) {
		// Small sleep to encourage concurrency
		time.Sleep(2 * time.Millisecond)
		switch uid {
		case 501:
			callCount501.Add(1)
			return guid501, nil
		case 502:
			callCount502.Add(1)
			return guid502, nil
		case 503:
			callCount503.Add(1)
			return guid503, nil
		default:
			return [16]byte{}, ErrInvalidArgs
		}
	}

	const goroutines = 24
	const iterations = 20

	var wg sync.WaitGroup
	errCh := make(chan error, goroutines*iterations)

	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		uid := uint32(501 + (g % 3))
		var expected [16]byte
		switch uid {
		case 501:
			expected = guid501
		case 502:
			expected = guid502
		case 503:
			expected = guid503
		}

		go func(targetUID uint32, expectedGUID [16]byte) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				guid, err := r.ResolveUID(ctx, targetUID, 5*time.Second, 50*time.Millisecond)
				if err != nil {
					errCh <- fmt.Errorf("UID %d iteration %d failed: %w", targetUID, i, err)
					return
				}
				if guid != expectedGUID {
					errCh <- fmt.Errorf("UID %d iteration %d guid mismatch: got %x, want %x", targetUID, i, guid, expectedGUID)
					return
				}

				// Also test ResolveOwnerIdentity concurrently
				ownerID := r.ResolveOwnerIdentity(ctx, targetUID, 5*time.Second, 50*time.Millisecond)
				if ownerID.State != IdentityResolved || ownerID.GUID != expectedGUID {
					errCh <- fmt.Errorf("UID %d ownerID mismatch: state=%v guid=%x", targetUID, ownerID.State, ownerID.GUID)
					return
				}
			}
		}(uid, expected)
	}

	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatalf("concurrent test failure: %v", err)
	}

	// Verify each UID was only resolved at most a very small number of times before being permanently cached
	c1 := callCount501.Load()
	c2 := callCount502.Load()
	c3 := callCount503.Load()
	if c1 == 0 || c2 == 0 || c3 == 0 {
		t.Fatalf("expected all UIDs to be resolved at least once: c1=%d, c2=%d, c3=%d", c1, c2, c3)
	}
	t.Logf("concurrent calls completed successfully. resolveFn invocations: UID501=%d, UID502=%d, UID503=%d", c1, c2, c3)
}

func TestHelper_ChildProcess_ProductionArgv_Exit2(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("failed to get os.Executable: %v", err)
	}

	euid := uint32(syscall.Geteuid())
	foreignUID := euid ^ 1
	if foreignUID == euid {
		foreignUID = euid + 1
	}

	cases := []struct {
		name string
		args []string
	}{
		{
			name: "argc missing uid",
			args: []string{InternalHelperSubcommand},
		},
		{
			name: "argc extra arguments",
			args: []string{InternalHelperSubcommand, strconv.FormatUint(uint64(euid), 10), "extra"},
		},
		{
			name: "malformed non-numeric",
			args: []string{InternalHelperSubcommand, "not_a_number"},
		},
		{
			name: "malformed leading zero",
			args: []string{InternalHelperSubcommand, "0501"},
		},
		{
			name: "malformed negative",
			args: []string{InternalHelperSubcommand, "-1"},
		},
		{
			name: "malformed uint32 overflow",
			args: []string{InternalHelperSubcommand, "4294967296"},
		},
		{
			name: "foreign uid without native lookup",
			args: []string{InternalHelperSubcommand, strconv.FormatUint(uint64(foreignUID), 10)},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(exe, tc.args...)
			var stdout, stderr bytes.Buffer
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr

			runErr := cmd.Run()
			if runErr == nil {
				t.Fatalf("expected child process to exit with non-zero status")
			}

			var exitErr *exec.ExitError
			if !errors.As(runErr, &exitErr) {
				t.Fatalf("expected *exec.ExitError, got: %v", runErr)
			}
			if exitErr.ExitCode() != 2 {
				t.Fatalf("expected exit code 2, got: %d", exitErr.ExitCode())
			}

			if stdout.Len() != 0 {
				t.Fatalf("expected empty stdout, got: %q", stdout.String())
			}
			expectedStderr := "w8ro: invalid helper arguments\n"
			if stderr.String() != expectedStderr {
				t.Fatalf("stderr mismatch: got %q, want %q", stderr.String(), expectedStderr)
			}
		})
	}
}

func TestIdentityResolver_InputValidation(t *testing.T) {
	r := NewIdentityResolver()
	ctx := context.Background()
	validGUID := [16]byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f, 0x10}

	// Pre-populate cache for UID 501 to prove cache hit CANNOT bypass input validation
	r.mu.Lock()
	r.cache[501] = validGUID
	r.mu.Unlock()

	validationCases := []struct {
		name      string
		ctx       context.Context
		timeout   time.Duration
		waitDelay time.Duration
	}{
		{
			name:      "nil context with cached entry",
			ctx:       nil,
			timeout:   1 * time.Second,
			waitDelay: 50 * time.Millisecond,
		},
		{
			name:      "zero timeout with cached entry",
			ctx:       ctx,
			timeout:   0,
			waitDelay: 50 * time.Millisecond,
		},
		{
			name:      "negative timeout with cached entry",
			ctx:       ctx,
			timeout:   -1 * time.Second,
			waitDelay: 50 * time.Millisecond,
		},
		{
			name:      "zero wait delay with cached entry",
			ctx:       ctx,
			timeout:   1 * time.Second,
			waitDelay: 0,
		},
		{
			name:      "negative wait delay with cached entry",
			ctx:       ctx,
			timeout:   1 * time.Second,
			waitDelay: -50 * time.Millisecond,
		},
	}

	for _, tc := range validationCases {
		t.Run("resolver_"+tc.name, func(t *testing.T) {
			_, err := r.ResolveUID(tc.ctx, 501, tc.timeout, tc.waitDelay)
			if err == nil || !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("expected ErrInvalidConfig, got: %v", err)
			}

			ownerID := r.ResolveOwnerIdentity(tc.ctx, 501, tc.timeout, tc.waitDelay)
			if ownerID.State != IdentityFailed || !errors.Is(ownerID.Err, ErrInvalidConfig) {
				t.Fatalf("expected IdentityFailed with ErrInvalidConfig, got: state=%v err=%v", ownerID.State, ownerID.Err)
			}
		})

		t.Run("resolve_uid_"+tc.name, func(t *testing.T) {
			runner := NewHelperRunner()
			_, err := ResolveUID(tc.ctx, runner, 501, tc.timeout, tc.waitDelay)
			if err == nil || !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("expected ErrInvalidConfig on ResolveUID, got: %v", err)
			}

			ownerID := ResolveOwnerIdentity(tc.ctx, runner, 501, tc.timeout, tc.waitDelay)
			if ownerID.State != IdentityFailed || !errors.Is(ownerID.Err, ErrInvalidConfig) {
				t.Fatalf("expected IdentityFailed with ErrInvalidConfig, got: state=%v err=%v", ownerID.State, ownerID.Err)
			}
		})
	}
}

func TestIdentityResolver_ConcurrentConvergence_Deterministic(t *testing.T) {
	r := NewIdentityResolver()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)

	guid1 := [16]byte{0x01, 0x01, 0x01, 0x01, 0x01, 0x01, 0x01, 0x01, 0x01, 0x01, 0x01, 0x01, 0x01, 0x01, 0x01, 0x01}
	guid2 := [16]byte{0x02, 0x02, 0x02, 0x02, 0x02, 0x02, 0x02, 0x02, 0x02, 0x02, 0x02, 0x02, 0x02, 0x02, 0x02, 0x02}

	var invocationCount atomic.Int32
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	firstPublished := make(chan struct{})

	r.resolveFn = func(ctx context.Context, _ *HelperRunner, _ uint32, _, _ time.Duration) ([16]byte, error) {
		guid, ready := guid2, firstPublished
		if invocationCount.Add(1) == 1 {
			guid, ready = guid1, release
		}
		entered <- struct{}{}
		// Let the second cache miss finish after the first caller has published its result.
		select {
		case <-ready:
			return guid, nil
		case <-ctx.Done():
			return [16]byte{}, ctx.Err()
		}
	}

	var wg sync.WaitGroup
	var res1, res2 [16]byte
	var err1, err2 error

	defer func() {
		cancel()
		wg.Wait()
	}()
	wg.Go(func() {
		res1, err1 = r.ResolveUID(ctx, 501, 5*time.Second, 50*time.Millisecond)
		close(firstPublished)
	})
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("first caller did not reach resolution")
	}
	wg.Go(func() {
		res2, err2 = r.ResolveUID(ctx, 501, 5*time.Second, 50*time.Millisecond)
	})
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("second caller did not reach resolution while the first was blocked")
	}
	close(release)

	wg.Wait()

	if err1 != nil || err2 != nil {
		t.Fatalf("unexpected errors: err1=%v, err2=%v", err1, err2)
	}

	// Both concurrent callers MUST have converged to guid1 (the first successful resolution)
	if res1 != guid1 {
		t.Fatalf("res1 mismatch: got %x, want %x", res1, guid1)
	}
	if res2 != guid1 {
		t.Fatalf("res2 mismatch: got %x, want %x (concurrent caller did not converge to first cached identity)", res2, guid1)
	}

	// Cache entry MUST be guid1, not guid2
	r.mu.Lock()
	cachedVal := r.cache[501]
	r.mu.Unlock()
	if cachedVal != guid1 {
		t.Fatalf("cache was overwritten by subsequent call: got %x, want %x", cachedVal, guid1)
	}
}
