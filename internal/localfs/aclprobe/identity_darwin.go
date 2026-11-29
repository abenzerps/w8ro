//go:build darwin && arm64

package aclprobe

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

const (
	ExactFrameBytes          = 37
	MaxHelperStdoutBytes     = 64
	MaxHelperStderrBytes     = 256
	InternalHelperSubcommand = "__w8_internal_aclprobe_lookup_uid__"
)

var (
	ErrInvalidConfig               = errors.New("aclprobe: invalid helper config")
	ErrExecutionTimeout            = errors.New("aclprobe: execution budget exceeded")
	ErrHelperStartFailed           = errors.New("aclprobe: helper start failed")
	ErrProcessCompletionUnverified = errors.New("aclprobe: helper process completion could not be verified")
	ErrKillFailed                  = errors.New("aclprobe: helper process kill failed")
	ErrStdoutOverflow              = errors.New("aclprobe: helper stdout limit exceeded")
	ErrStderrOverflow              = errors.New("aclprobe: helper stderr limit exceeded")
	ErrWaitDelay                   = errors.New("aclprobe: helper wait delay expired")
	ErrHelperExitFailed            = errors.New("aclprobe: helper process exited with non-zero status")
	ErrHelperIO                    = errors.New("aclprobe: helper I/O failure")
	ErrMalformedOutput             = errors.New("aclprobe: malformed helper output framing")
	ErrInvalidArgs                 = errors.New("aclprobe: invalid helper arguments")
	ErrNativeLookupFailed          = errors.New("aclprobe: native mbr_uid_to_uuid lookup failed")
	ErrInvalidIdentityState        = errors.New("aclprobe: invalid identity state")
	ErrUnresolvedOwnerIdentity     = errors.New("aclprobe: unresolved owner identity with positive allow rules")
)

type IdentityState uint8

const (
	IdentityNotAttempted IdentityState = iota
	IdentityResolved
	IdentityFailed
)

type OwnerIdentity struct {
	State IdentityState
	GUID  [16]byte
	Err   error
}

type HelperConfig struct {
	BinaryPath       string
	Args             []string
	ExecutionTimeout time.Duration
	WaitDelay        time.Duration
}

func (c HelperConfig) Validate() error {
	if c.BinaryPath == "" {
		return fmt.Errorf("%w: empty binary path", ErrInvalidConfig)
	}
	if c.ExecutionTimeout <= 0 {
		return fmt.Errorf("%w: execution timeout must be positive", ErrInvalidConfig)
	}
	if c.WaitDelay <= 0 {
		return fmt.Errorf("%w: wait delay must be positive", ErrInvalidConfig)
	}
	return nil
}

type HelperRunner struct {
	sem chan struct{}
}

func NewHelperRunner() *HelperRunner {
	return &HelperRunner{
		sem: make(chan struct{}, 1),
	}
}

type helperRunHooks struct {
	onWaitingSlot  func()
	onSlotAcquired func()
	onStarted      func(pid int)
	onWaitDone     func(ps *os.ProcessState, waitErr error)
	killFn         func(origKill func() error) error
}

func (r *HelperRunner) Run(ctx context.Context, cfg HelperConfig) ([16]byte, error) {
	return r.runWithHooks(ctx, cfg, nil)
}

// ResolveUID executes a trusted, child-isolated UID-to-GUID resolution.
// It fixes the executable path to os.Executable() and the exact child arguments:
//
//	__w8_internal_aclprobe_lookup_uid__ <expectedUID>
//
// It uses a caller-owned shared runner (*HelperRunner) to guarantee maxInFlight=1 without package-global mutable state.
func ResolveUID(ctx context.Context, runner *HelperRunner, expectedUID uint32, timeout, waitDelay time.Duration) ([16]byte, error) {
	if ctx == nil {
		return [16]byte{}, fmt.Errorf("%w: nil context", ErrInvalidConfig)
	}
	if timeout <= 0 {
		return [16]byte{}, fmt.Errorf("%w: execution timeout must be positive", ErrInvalidConfig)
	}
	if waitDelay <= 0 {
		return [16]byte{}, fmt.Errorf("%w: wait delay must be positive", ErrInvalidConfig)
	}
	if runner == nil {
		return [16]byte{}, fmt.Errorf("%w: nil runner", ErrInvalidConfig)
	}
	execPath, err := os.Executable()
	if err != nil {
		return [16]byte{}, fmt.Errorf("%w: %w", ErrHelperStartFailed, err)
	}
	cfg := HelperConfig{
		BinaryPath:       execPath,
		Args:             []string{InternalHelperSubcommand, strconv.FormatUint(uint64(expectedUID), 10)},
		ExecutionTimeout: timeout,
		WaitDelay:        waitDelay,
	}
	return resolveUIDWithConfig(ctx, runner, cfg)
}

// ResolveOwnerIdentity resolves the owner GUID for expectedUID using the runner,
// returning an OwnerIdentity with exact state without using sentinel GUIDs.
func ResolveOwnerIdentity(ctx context.Context, runner *HelperRunner, expectedUID uint32, timeout, waitDelay time.Duration) OwnerIdentity {
	if runner == nil {
		return OwnerIdentity{
			State: IdentityFailed,
			Err:   fmt.Errorf("%w: nil runner", ErrInvalidConfig),
		}
	}
	guid, err := ResolveUID(ctx, runner, expectedUID, timeout, waitDelay)
	if err != nil {
		return OwnerIdentity{
			State: IdentityFailed,
			Err:   err,
		}
	}
	return OwnerIdentity{
		State: IdentityResolved,
		GUID:  guid,
	}
}

// IdentityResolver is a caller-owned concrete resolver that wraps a single HelperRunner.
// It serializes all child launches with maxInFlight=1 and caches only successful
// resolutions keyed by exact EUID. Failures, timeouts, cancellations, and malformed
// outputs are never cached, allowing subsequent calls to retry.
type IdentityResolver struct {
	runner    *HelperRunner
	mu        sync.Mutex
	cache     map[uint32][16]byte
	resolveFn func(ctx context.Context, runner *HelperRunner, uid uint32, timeout, waitDelay time.Duration) ([16]byte, error)
}

// NewIdentityResolver creates a new caller-owned IdentityResolver with its own HelperRunner.
func NewIdentityResolver() *IdentityResolver {
	return &IdentityResolver{
		runner: NewHelperRunner(),
		cache:  make(map[uint32][16]byte),
	}
}

// NewIdentityResolverWithRunner creates a new caller-owned IdentityResolver with a specified HelperRunner.
func NewIdentityResolverWithRunner(runner *HelperRunner) *IdentityResolver {
	if runner == nil {
		runner = NewHelperRunner()
	}
	return &IdentityResolver{
		runner: runner,
		cache:  make(map[uint32][16]byte),
	}
}

// Runner returns the underlying HelperRunner.
func (r *IdentityResolver) Runner() *HelperRunner {
	if r == nil {
		return nil
	}
	return r.runner
}

// ResolveUID resolves the owner GUID for expectedUID.
// If the result for expectedUID is already cached from a previous successful resolution,
// it returns immediately without launching a child process.
// If the child resolution fails, the error is returned and NOT cached.
func (r *IdentityResolver) ResolveUID(ctx context.Context, expectedUID uint32, timeout, waitDelay time.Duration) ([16]byte, error) {
	if ctx == nil {
		return [16]byte{}, fmt.Errorf("%w: nil context", ErrInvalidConfig)
	}
	if timeout <= 0 {
		return [16]byte{}, fmt.Errorf("%w: execution timeout must be positive", ErrInvalidConfig)
	}
	if waitDelay <= 0 {
		return [16]byte{}, fmt.Errorf("%w: wait delay must be positive", ErrInvalidConfig)
	}
	if r == nil || r.runner == nil {
		return [16]byte{}, fmt.Errorf("%w: nil resolver or runner", ErrInvalidConfig)
	}
	if err := ctx.Err(); err != nil {
		return [16]byte{}, err
	}

	// 1. Fast path: check cache under lock (only after full input validation)
	r.mu.Lock()
	if guid, ok := r.cache[expectedUID]; ok {
		r.mu.Unlock()
		return guid, nil
	}
	r.mu.Unlock()

	// 2. Perform resolution (serialized by r.runner with maxInFlight=1)
	fn := r.resolveFn
	if fn == nil {
		fn = ResolveUID
	}
	guid, err := fn(ctx, r.runner, expectedUID, timeout, waitDelay)
	if err != nil {
		// Terminal errors, timeouts, cancellations, and malformed outputs must NOT be cached.
		return [16]byte{}, err
	}

	// 3. Re-check cache under lock. The first successful resolution is immutable, and all concurrent
	// callers converge to this single cached identity without overwriting it.
	r.mu.Lock()
	if existing, ok := r.cache[expectedUID]; ok {
		r.mu.Unlock()
		return existing, nil
	}
	r.cache[expectedUID] = guid
	r.mu.Unlock()

	return guid, nil
}

// ResolveOwnerIdentity resolves the owner identity for expectedUID using the IdentityResolver,
// returning an OwnerIdentity with exact state.
func (r *IdentityResolver) ResolveOwnerIdentity(ctx context.Context, expectedUID uint32, timeout, waitDelay time.Duration) OwnerIdentity {
	if r == nil {
		return OwnerIdentity{
			State: IdentityFailed,
			Err:   fmt.Errorf("%w: nil resolver", ErrInvalidConfig),
		}
	}
	guid, err := r.ResolveUID(ctx, expectedUID, timeout, waitDelay)
	if err != nil {
		return OwnerIdentity{
			State: IdentityFailed,
			Err:   err,
		}
	}
	return OwnerIdentity{
		State: IdentityResolved,
		GUID:  guid,
	}
}

// DispatchInternalHelper implements the exact __w8_internal_aclprobe_lookup_uid__ protocol.
// It verifies argc == 2, canonical uint32 format, and uid == syscall.Geteuid() before
// invoking native identity resolution. All error messages are static and secret-free.
func DispatchInternalHelper(args []string, stdout, stderr io.Writer) (int, bool) {
	if len(args) == 0 || args[0] != InternalHelperSubcommand {
		return 0, false
	}

	// 1. Exact argc verification (must be exact 2: subcommand + uid)
	if len(args) != 2 {
		if stderr != nil {
			_, _ = io.WriteString(stderr, "w8ro: invalid helper arguments\n")
		}
		return 2, true
	}

	// 2. Strict canonical uint32 parsing
	rawUID := args[1]
	if rawUID == "" {
		if stderr != nil {
			_, _ = io.WriteString(stderr, "w8ro: invalid helper arguments\n")
		}
		return 2, true
	}
	parsedUID, err := strconv.ParseUint(rawUID, 10, 32)
	if err != nil || strconv.FormatUint(parsedUID, 10) != rawUID {
		if stderr != nil {
			_, _ = io.WriteString(stderr, "w8ro: invalid helper arguments\n")
		}
		return 2, true
	}

	// 3. Exact process EUID match
	processEUID := uint32(syscall.Geteuid())
	if uint32(parsedUID) != processEUID {
		if stderr != nil {
			_, _ = io.WriteString(stderr, "w8ro: invalid helper arguments\n")
		}
		return 2, true
	}

	// 4. Native lookup (only invoked after all precondition checks pass)
	var uuidBuf [16]byte
	var pinner runtime.Pinner
	pinner.Pin(&uuidBuf[0])
	defer pinner.Unpin()
	rc := mbrUidToUuid(processEUID, unsafe.Pointer(&uuidBuf[0]))

	if rc != 0 {
		if stderr != nil {
			_, _ = io.WriteString(stderr, "w8ro: native lookup failed\n")
		}
		if rc >= 1 && rc <= 127 {
			return 100 + rc, true
		}
		return 1, true
	}

	// 5. Output framing: exact 37 bytes (36-char lowercase UUID + '\n')
	if err := writeUUIDFrame(stdout, uuidBuf); err != nil {
		if stderr != nil {
			_, _ = io.WriteString(stderr, "w8ro: helper output write failed\n")
		}
		return 1, true
	}

	return 0, true
}

func resolveUIDWithConfig(ctx context.Context, runner *HelperRunner, cfg HelperConfig) ([16]byte, error) {
	return resolveUIDWithHooks(ctx, runner, cfg, nil)
}

func resolveUIDWithHooks(ctx context.Context, runner *HelperRunner, cfg HelperConfig, hooks *helperRunHooks) ([16]byte, error) {
	if runner == nil {
		return [16]byte{}, fmt.Errorf("%w: nil runner", ErrInvalidConfig)
	}
	guid, err := runner.runWithHooks(ctx, cfg, hooks)
	if err != nil {
		return [16]byte{}, mapResolveUIDError(ctx, err)
	}
	return guid, nil
}

func mapResolveUIDError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	// All preceding terminal errors (overflow, kill, completion, waitDelay, timeout/cancellation)
	// MUST be strictly preserved with their original priority and causes:
	if errors.Is(err, ErrStdoutOverflow) ||
		errors.Is(err, ErrStderrOverflow) ||
		errors.Is(err, ErrKillFailed) ||
		errors.Is(err, ErrProcessCompletionUnverified) ||
		errors.Is(err, ErrWaitDelay) ||
		errors.Is(err, ErrExecutionTimeout) {
		return err
	}
	if errors.Is(err, context.Canceled) {
		if ctx != nil {
			if cause := context.Cause(ctx); cause != nil && !errors.Is(cause, context.Canceled) {
				return cause
			}
		}
		return err
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return err
	}

	// Only decode closed exit codes if the terminal result is an ordinary ErrHelperExitFailed:
	if errors.Is(err, ErrHelperExitFailed) {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			code := exitErr.ExitCode()
			switch {
			case code == 2:
				return fmt.Errorf("%w: %w", ErrInvalidArgs, err)
			case code >= 101 && code <= 227:
				// Exit 100 (errno=0) is explicitly excluded. Only errno 1..127 is decoded:
				errnoVal := syscall.Errno(code - 100)
				return fmt.Errorf("%w: %w (%w)", ErrNativeLookupFailed, errnoVal, err)
			default:
				// Out-of-range exit codes (e.g. 1, 100, >227) remain the original helper exit error:
				return err
			}
		}
	}
	return err
}

func (r *HelperRunner) runWithHooks(ctx context.Context, cfg HelperConfig, hooks *helperRunHooks) ([16]byte, error) {
	// 1. Admission: validate config (returns ErrInvalidConfig even if ctx.Err() is nil)
	if err := cfg.Validate(); err != nil {
		return [16]byte{}, err
	}

	// 2. Admission: check caller context before acquiring slot
	if err := ctx.Err(); err != nil {
		return [16]byte{}, err
	}

	// 3. Admission: derive bounded execution budget covering slot wait and execution
	cancelCtx, cancelCause := context.WithCancelCause(ctx)
	defer cancelCause(nil)
	runCtx, cancelTimeout := context.WithTimeoutCause(cancelCtx, cfg.ExecutionTimeout, ErrExecutionTimeout)
	defer cancelTimeout()

	// 4. Admission: acquire slot (maxInFlight = 1)
	if hooks != nil && hooks.onWaitingSlot != nil {
		hooks.onWaitingSlot()
	}

	select {
	case r.sem <- struct{}{}:
	case <-runCtx.Done():
		return [16]byte{}, context.Cause(runCtx)
	}
	// Slot release MUST be the last deferred action upon return
	defer func() {
		<-r.sem
	}()

	// Re-check context after slot acquisition in case select picked ready slot concurrently
	if err := runCtx.Err(); err != nil {
		return [16]byte{}, context.Cause(runCtx)
	}

	if hooks != nil && hooks.onSlotAcquired != nil {
		hooks.onSlotAcquired()
	}

	// 5. Setup CommandContext
	cmd := exec.CommandContext(runCtx, cfg.BinaryPath, cfg.Args...)
	cmd.WaitDelay = cfg.WaitDelay

	var cancelMu sync.Mutex
	var cancelRecorded error
	var killRecorded error

	cmd.Cancel = func() error {
		cancelMu.Lock()
		defer cancelMu.Unlock()

		cause := context.Cause(runCtx)
		var killErr error
		if hooks != nil && hooks.killFn != nil {
			killErr = hooks.killFn(cmd.Process.Kill)
		} else {
			killErr = cmd.Process.Kill()
		}

		if killErr != nil && !errors.Is(killErr, os.ErrProcessDone) {
			killRecorded = killErr
		}
		if !errors.Is(killErr, os.ErrProcessDone) {
			cancelRecorded = cause
		}
		return killErr
	}

	stdoutW := newBoundedWriter(MaxHelperStdoutBytes, cancelCause, ErrStdoutOverflow)
	stderrW := newBoundedWriter(MaxHelperStderrBytes, cancelCause, ErrStderrOverflow)
	cmd.Stdout = stdoutW
	cmd.Stderr = stderrW

	// 6. Start child process
	if err := cmd.Start(); err != nil {
		return [16]byte{}, fmt.Errorf("%w: %w", ErrHelperStartFailed, err)
	}

	if hooks != nil && hooks.onStarted != nil {
		hooks.onStarted(cmd.Process.Pid)
	}

	// 7. Wait (joins watchCtx and internal copy goroutines)
	waitErr := cmd.Wait()

	if hooks != nil && hooks.onWaitDone != nil {
		hooks.onWaitDone(cmd.ProcessState, waitErr)
	}

	// 8. Capture outputs and clear writer buffers before slot release
	stdoutBytes := stdoutW.takeBytes()
	stderrBytes := stderrW.takeBytes()
	defer func() {
		clear(stdoutBytes)
		clear(stderrBytes)
	}()

	cancelMu.Lock()
	cRec := cancelRecorded
	kRec := killRecorded
	cancelMu.Unlock()

	snap := terminalSnapshot{
		waitErr:        waitErr,
		processState:   cmd.ProcessState,
		cancelRecorded: cRec,
		killErr:        kRec,
		stdoutOverflow: stdoutW.isOverflow(),
		stderrOverflow: stderrW.isOverflow(),
		stdoutBytes:    stdoutBytes,
		stderrBytes:    stderrBytes,
	}

	// 9. Single terminal decision point
	return evaluateTerminalSnapshot(snap)
}

type terminalSnapshot struct {
	waitErr        error
	processState   *os.ProcessState
	cancelRecorded error
	killErr        error
	stdoutOverflow bool
	stderrOverflow bool
	stdoutBytes    []byte
	stderrBytes    []byte
}

func evaluateTerminalSnapshot(snap terminalSnapshot) ([16]byte, error) {
	// 1. Unverified process completion
	if snap.processState == nil {
		if snap.waitErr != nil {
			return [16]byte{}, fmt.Errorf("%w: %w", ErrProcessCompletionUnverified, snap.waitErr)
		}
		return [16]byte{}, ErrProcessCompletionUnverified
	}
	ws, ok := snap.processState.Sys().(syscall.WaitStatus)
	if !ok || (!ws.Exited() && !ws.Signaled()) {
		return [16]byte{}, ErrProcessCompletionUnverified
	}

	// 2. Kill failure
	if snap.killErr != nil {
		if snap.waitErr != nil {
			return [16]byte{}, fmt.Errorf("%w: %w (%w)", ErrKillFailed, snap.killErr, snap.waitErr)
		}
		return [16]byte{}, fmt.Errorf("%w: %w", ErrKillFailed, snap.killErr)
	}

	// 3. Stdout / Stderr overflow
	if snap.stdoutOverflow || snap.stderrOverflow {
		var overflowErrs []error
		if snap.stdoutOverflow {
			overflowErrs = append(overflowErrs, ErrStdoutOverflow)
		}
		if snap.stderrOverflow {
			overflowErrs = append(overflowErrs, ErrStderrOverflow)
		}
		if snap.waitErr != nil {
			overflowErrs = append(overflowErrs, snap.waitErr)
		}
		return [16]byte{}, errors.Join(overflowErrs...)
	}

	// 4. WaitDelay
	if errors.Is(snap.waitErr, exec.ErrWaitDelay) {
		return [16]byte{}, fmt.Errorf("%w: %w", ErrWaitDelay, snap.waitErr)
	}

	// 5. Recorded cancellation
	if snap.cancelRecorded != nil {
		if snap.waitErr != nil {
			return [16]byte{}, fmt.Errorf("%w: %w", snap.cancelRecorded, snap.waitErr)
		}
		return [16]byte{}, snap.cancelRecorded
	}

	// 6. Exit error / real I/O failure
	if snap.waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(snap.waitErr, &exitErr) {
			return [16]byte{}, fmt.Errorf("%w: %w (stderr: %q)", ErrHelperExitFailed, exitErr, string(snap.stderrBytes))
		}
		return [16]byte{}, fmt.Errorf("%w: %w", ErrHelperIO, snap.waitErr)
	}

	if !snap.processState.Success() {
		return [16]byte{}, fmt.Errorf("%w: process reported unsuccessful exit", ErrHelperExitFailed)
	}

	// 7. Output framing: exact 37 bytes (36-char lowercase UUID + '\n')
	if len(snap.stdoutBytes) != ExactFrameBytes {
		return [16]byte{}, fmt.Errorf("%w: length %d != exact %d bytes", ErrMalformedOutput, len(snap.stdoutBytes), ExactFrameBytes)
	}
	if snap.stdoutBytes[ExactFrameBytes-1] != '\n' {
		return [16]byte{}, fmt.Errorf("%w: missing terminal newline", ErrMalformedOutput)
	}
	guid, err := parseUUID36(snap.stdoutBytes[:ExactFrameBytes-1])
	if err != nil {
		return [16]byte{}, fmt.Errorf("%w: %w", ErrMalformedOutput, err)
	}

	return guid, nil
}

type boundedWriter struct {
	mu          sync.Mutex
	limit       int
	buf         []byte
	overflow    bool
	cancelCause context.CancelCauseFunc
	overflowErr error
}

func newBoundedWriter(limit int, cancelCause context.CancelCauseFunc, overflowErr error) *boundedWriter {
	return &boundedWriter{
		limit:       limit,
		buf:         make([]byte, 0, limit),
		cancelCause: cancelCause,
		overflowErr: overflowErr,
	}
}

func (w *boundedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.overflow {
		return len(p), nil
	}
	space := w.limit - len(w.buf)
	if len(p) > space {
		w.buf = append(w.buf, p[:space]...)
		w.overflow = true
		if w.cancelCause != nil {
			w.cancelCause(w.overflowErr)
		}
		return len(p), nil
	}
	w.buf = append(w.buf, p...)
	return len(p), nil
}

func (w *boundedWriter) isOverflow() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.overflow
}

func (w *boundedWriter) takeBytes() []byte {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([]byte, len(w.buf))
	copy(out, w.buf)
	clear(w.buf)
	w.buf = w.buf[:0]
	return out
}

func parseUUID36(s []byte) ([16]byte, error) {
	var guid [16]byte
	if len(s) != 36 {
		return guid, errors.New("uuid: invalid length")
	}
	if s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
		return guid, errors.New("uuid: invalid hyphen placement")
	}
	src := [32]byte{
		s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7],
		s[9], s[10], s[11], s[12],
		s[14], s[15], s[16], s[17],
		s[19], s[20], s[21], s[22],
		s[24], s[25], s[26], s[27], s[28], s[29], s[30], s[31], s[32], s[33], s[34], s[35],
	}
	for i := 0; i < 16; i++ {
		hi, ok1 := fromHexChar(src[i*2])
		lo, ok2 := fromHexChar(src[i*2+1])
		if !ok1 || !ok2 {
			return [16]byte{}, errors.New("uuid: invalid hex character")
		}
		guid[i] = (hi << 4) | lo
	}
	return guid, nil
}

func fromHexChar(c byte) (byte, bool) {
	switch {
	case '0' <= c && c <= '9':
		return c - '0', true
	case 'a' <= c && c <= 'f':
		return c - 'a' + 10, true
	default:
		return 0, false
	}
}

func formatUUID36(uuid [16]byte) []byte {
	const hextable = "0123456789abcdef"
	buf := make([]byte, 36)
	buf[0] = hextable[uuid[0]>>4]
	buf[1] = hextable[uuid[0]&0xf]
	buf[2] = hextable[uuid[1]>>4]
	buf[3] = hextable[uuid[1]&0xf]
	buf[4] = hextable[uuid[2]>>4]
	buf[5] = hextable[uuid[2]&0xf]
	buf[6] = hextable[uuid[3]>>4]
	buf[7] = hextable[uuid[3]&0xf]
	buf[8] = '-'
	buf[9] = hextable[uuid[4]>>4]
	buf[10] = hextable[uuid[4]&0xf]
	buf[11] = hextable[uuid[5]>>4]
	buf[12] = hextable[uuid[5]&0xf]
	buf[13] = '-'
	buf[14] = hextable[uuid[6]>>4]
	buf[15] = hextable[uuid[6]&0xf]
	buf[16] = hextable[uuid[7]>>4]
	buf[17] = hextable[uuid[7]&0xf]
	buf[18] = '-'
	buf[19] = hextable[uuid[8]>>4]
	buf[20] = hextable[uuid[8]&0xf]
	buf[21] = hextable[uuid[9]>>4]
	buf[22] = hextable[uuid[9]&0xf]
	buf[23] = '-'
	buf[24] = hextable[uuid[10]>>4]
	buf[25] = hextable[uuid[10]&0xf]
	buf[26] = hextable[uuid[11]>>4]
	buf[27] = hextable[uuid[11]&0xf]
	buf[28] = hextable[uuid[12]>>4]
	buf[29] = hextable[uuid[12]&0xf]
	buf[30] = hextable[uuid[13]>>4]
	buf[31] = hextable[uuid[13]&0xf]
	buf[32] = hextable[uuid[14]>>4]
	buf[33] = hextable[uuid[14]&0xf]
	buf[34] = hextable[uuid[15]>>4]
	buf[35] = hextable[uuid[15]&0xf]
	return buf
}

// writeUUIDFrame formats uuid as 36 lowercase hex characters followed by a newline (exact 37 bytes)
// and writes the frame to w. It verifies that w accepts the full frame without write error or truncation.
func writeUUIDFrame(w io.Writer, uuid [16]byte) error {
	formatted := formatUUID36(uuid)
	frame := append(formatted, '\n')
	n, err := w.Write(frame)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrHelperIO, err)
	}
	if n != ExactFrameBytes {
		return fmt.Errorf("%w: short write (%d != %d)", ErrHelperIO, n, ExactFrameBytes)
	}
	return nil
}
