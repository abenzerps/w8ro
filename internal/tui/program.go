package tui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"sync"
	"syscall"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/term"
)

type programUnavailableError struct{}

func (programUnavailableError) Error() string {
	return "tui_program_unavailable"
}

var (
	errClipboardCleanupUnverified = errors.New("tui: clipboard cleanup unverified after timeout")
	errQueryCleanupUnverified     = errors.New("tui: query cleanup unverified after timeout")
	errMutationCleanupUnverified  = errors.New("tui: mutation cleanup unverified after timeout")
	errBulkCleanupUnverified      = errors.New("tui: bulk action cleanup unverified after timeout")
	errActionCleanupUnverified    = errors.New("tui: action cleanup unverified after timeout")
	errSetupCleanupUnverified     = errors.New("tui: setup cleanup unverified after timeout")
	errTEATraceDisallowed         = errors.New("tui: TEA_TRACE is disallowed")
	errOutputWriteFailed          = errors.New("tui: output write failed")
)

type programCleanupTargets struct {
	bulkRuntime                   *bulkActionRuntime
	apiKeysRuntime                *queryRuntime
	activationAvailabilityRuntime *queryRuntime
	apiKeysMutationRuntime        *apiKeyMutationRuntime
	actionRuntime                 *actionRuntime
	setupRuntime                  *setupRuntime
	clipboard                     *clipboardOwner
}

func (targets programCleanupTargets) hasUnverifiedCleanup() bool {
	return (targets.bulkRuntime != nil && targets.bulkRuntime.isJoinUnverified()) ||
		(targets.apiKeysRuntime != nil && targets.apiKeysRuntime.isJoinUnverified()) ||
		(targets.activationAvailabilityRuntime != nil && targets.activationAvailabilityRuntime.isJoinUnverified()) ||
		(targets.apiKeysMutationRuntime != nil && targets.apiKeysMutationRuntime.isJoinUnverified()) ||
		(targets.actionRuntime != nil && targets.actionRuntime.isJoinUnverified()) ||
		(targets.setupRuntime != nil && targets.setupRuntime.isJoinUnverified()) ||
		targets.clipboard.cleanupUnverified()
}

func (current model) cleanupTargets() programCleanupTargets {
	return programCleanupTargets{
		bulkRuntime:                   current.bulkAction.runtime,
		apiKeysRuntime:                current.apiKeysRuntime,
		activationAvailabilityRuntime: current.activationAvailabilityRuntime,
		apiKeysMutationRuntime:        current.apiKeysMutationRuntime,
		actionRuntime:                 current.actionRuntime,
		setupRuntime:                  current.setupRuntime,
		clipboard:                     current.clipboard,
	}
}

type Program struct {
	program            *tea.Program
	cancel             context.CancelFunc
	done               chan struct{}
	initial            model
	mu                 sync.Mutex
	started            bool
	killed             bool
	cleanupDone        bool
	runErr             error
	faultErr           func() error
	themeOutput        io.Writer
	lastCommittedKeyID string
}

func NewProgram(
	input io.Reader,
	output io.Writer,
	header HeaderDependencies,
) (*Program, error) {
	if os.Getenv("TEA_TRACE") != "" {
		return nil, errTEATraceDisallowed
	}
	return newProgram(input, output, header)
}

func newProgram(
	input io.Reader,
	output io.Writer,
	header HeaderDependencies,
	options ...tea.ProgramOption,
) (*Program, error) {
	if input == nil || output == nil || !header.valid() {
		return nil, programUnavailableError{}
	}
	initial := newModel(header)
	return newProgramWithModel(input, output, header, initial, options...)
}

type fdWriter interface {
	io.Writer
	Fd() uintptr
}

type safeOutputWriter struct {
	writer  io.Writer
	onFault func(err error)
}

func (s *safeOutputWriter) Write(p []byte) (int, error) {
	return writeSafeOutput(s.writer, s.onFault, p)
}

type safeOutputWriterFile struct {
	readWriteCloserFD
	onFault func(err error)
}

func (s safeOutputWriterFile) Write(p []byte) (int, error) {
	return writeSafeOutput(s.readWriteCloserFD, s.onFault, p)
}

func writeSafeOutput(writer io.Writer, onFault func(err error), p []byte) (n int, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = errOutputWriteFailed
			n = 0
			if onFault != nil {
				onFault(err)
			}
		}
	}()
	n, err = writer.Write(p)
	if n < len(p) && err == nil {
		err = io.ErrShortWrite
	}
	if err != nil {
		if onFault != nil {
			onFault(err)
		}
		err = errOutputWriteFailed
	}
	return n, err
}

type safeOutputWriterWithFD struct {
	*safeOutputWriter
	fd fdWriter
}

func (s safeOutputWriterWithFD) Fd() uintptr {
	return s.fd.Fd()
}

func wrapProgramSafeOutput(w io.Writer, onFault func(err error)) io.Writer {
	if file, ok := w.(readWriteCloserFD); ok {
		return safeOutputWriterFile{
			readWriteCloserFD: file,
			onFault:           onFault,
		}
	}
	safe := &safeOutputWriter{
		writer:  w,
		onFault: onFault,
	}
	if f, ok := w.(fdWriter); ok {
		return safeOutputWriterWithFD{
			safeOutputWriter: safe,
			fd:               f,
		}
	}
	return safe
}

func newProgramWithModel(
	input io.Reader,
	output io.Writer,
	header HeaderDependencies,
	initial model,
	options ...tea.ProgramOption,
) (*Program, error) {
	if initial.clipboard == nil {
		initial.clipboard = &clipboardOwner{}
	}
	if initial.actionRuntime == nil {
		initial.actionRuntime = newActionRuntime()
	}
	initial.actionRuntime.seed(initial.platformActionCancel, initial.platformActionDone)
	initial.actionRuntime.seed(initial.serviceActionCancel, initial.serviceActionDone)
	if initial.setupRuntime == nil {
		initial.setupRuntime = newSetupRuntime()
	}
	initial.setupRuntime.seedSession(initial.setupSession)
	initial.setupRuntime.trackInput(initial.setupInput)
	targets := initial.cleanupTargets()
	input = wrapProgramCleanupInput(input, targets)
	ctx, cancel := context.WithCancel(context.Background())
	var faultMu sync.Mutex
	var hasOutputFault bool
	safeOutput := wrapProgramSafeOutput(output, func(_ error) {
		faultMu.Lock()
		hasOutputFault = true
		faultMu.Unlock()
		initial.clipboard.close()
		initial.actionRuntime.cancelActive()
		initial.setupRuntime.cancelActive()
		if cancel != nil {
			cancel()
		}
	})
	programOptions := append([]tea.ProgramOption{
		tea.WithContext(ctx),
		tea.WithInput(input),
		tea.WithOutput(safeOutput),
	}, options...)
	programOptions = append(
		programOptions,
		tea.WithoutSignalHandler(),
		tea.WithFilter(programExitFilter(targets)),
	)
	teaProg := tea.NewProgram(initial, programOptions...)
	done := make(chan struct{})
	// setupRuntime now tracks the initial setupInput buffer; clear the alias
	// on prog.initial so later cleanup never touches a buffer handed off via
	// submit staging.
	initial.setupInput = nil
	prog := &Program{
		program: teaProg,
		cancel:  cancel,
		done:    done,
		initial: initial,
	}
	// Match Bubble Tea's output terminal check, using the preserved descriptor.
	if file, ok := safeOutput.(term.File); ok && term.IsTerminal(file.Fd()) {
		prog.themeOutput = safeOutput
	}
	prog.faultErr = func() error {
		faultMu.Lock()
		fault := hasOutputFault
		faultMu.Unlock()
		if !fault {
			return nil
		}
		if keyID := prog.committedKeyIDLocked(); keyID != "" {
			return fmt.Errorf("%w (key_id=%s)", errOutputWriteFailed, keyID)
		}
		return errOutputWriteFailed
	}
	return prog, nil
}

func (p *Program) committedKeyIDWithModel(m tea.Model) string {
	if mod, ok := m.(model); ok && mod.apiKeyCreatedResult != nil {
		if id := mod.apiKeyCreatedResult.KeyID(); id != "" {
			return id
		}
	}
	if p.initial.apiKeyCreatedResult != nil {
		if id := p.initial.apiKeyCreatedResult.KeyID(); id != "" {
			return id
		}
	}
	if p.initial.apiKeysMutationRuntime != nil {
		if id := p.initial.apiKeysMutationRuntime.committedKeyID(); id != "" {
			return id
		}
	}
	return ""
}

func (p *Program) committedKeyIDLocked() string {
	if p.lastCommittedKeyID != "" {
		return p.lastCommittedKeyID
	}
	return p.committedKeyIDWithModel(nil)
}

func (p *Program) Run() (tea.Model, error) {
	p.mu.Lock()
	if p.killed {
		p.mu.Unlock()
		return p.initial, tea.ErrProgramKilled
	}
	p.started = true
	p.mu.Unlock()

	defer func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if !p.cleanupDone {
			p.cleanupDone = true
			if id := p.committedKeyIDWithModel(nil); id != "" {
				p.lastCommittedKeyID = id
			}
			p.performCleanupLocked()
		}
		select {
		case <-p.done:
		default:
			close(p.done)
		}
	}()

	m, err := runWithProgramSignals(p.program, p.runWithColorScheme)

	p.mu.Lock()
	if id := p.committedKeyIDWithModel(m); id != "" {
		p.lastCommittedKeyID = id
	}
	if mod, ok := m.(model); ok {
		if mod.apiKeyCreatedResult != nil {
			mod.apiKeyCreatedResult.Dispose()
		}
		p.initial.setupRuntime.clearInput(mod.setupInput)
	}
	p.cleanupDone = true
	p.performCleanupLocked()
	if (p.initial.apiKeysRuntime != nil && p.initial.apiKeysRuntime.isJoinUnverified()) ||
		(p.initial.activationAvailabilityRuntime != nil && p.initial.activationAvailabilityRuntime.isJoinUnverified()) {
		p.runErr = errQueryCleanupUnverified
	} else if p.initial.apiKeysMutationRuntime != nil && p.initial.apiKeysMutationRuntime.isJoinUnverified() {
		p.runErr = errMutationCleanupUnverified
	} else if p.initial.bulkAction.runtime != nil && p.initial.bulkAction.runtime.isJoinUnverified() {
		p.runErr = errBulkCleanupUnverified
	} else if p.initial.actionRuntime != nil && p.initial.actionRuntime.isJoinUnverified() {
		p.runErr = errActionCleanupUnverified
	} else if p.initial.setupRuntime != nil && p.initial.setupRuntime.isJoinUnverified() {
		p.runErr = errSetupCleanupUnverified
	} else if p.initial.clipboard.cleanupUnverified() {
		p.runErr = errClipboardCleanupUnverified
	} else if p.killed {
		p.runErr = tea.ErrProgramKilled
	} else if p.faultErr != nil && p.faultErr() != nil {
		p.runErr = p.faultErr()
	} else if errors.Is(err, errOutputWriteFailed) {
		if keyID := p.committedKeyIDLocked(); keyID != "" {
			p.runErr = fmt.Errorf("%w (key_id=%s)", errOutputWriteFailed, keyID)
		} else {
			p.runErr = errOutputWriteFailed
		}
	} else {
		p.runErr = err
	}
	select {
	case <-p.done:
	default:
		close(p.done)
	}
	runErr := p.runErr
	p.mu.Unlock()

	return m, runErr
}

func runProgramWithSignals(program *tea.Program) (tea.Model, error) {
	return runWithProgramSignals(program, program.Run)
}

func (p *Program) runWithColorScheme() (tea.Model, error) {
	p.mu.Lock()
	if p.killed {
		p.mu.Unlock()
		return p.initial, tea.ErrProgramKilled
	}
	// Passing this check starts the opening attempt. Kill after this point
	// cancels Run, but cannot bypass the matching closing attempt.
	p.mu.Unlock()
	if p.themeOutput == nil {
		return p.program.Run()
	}
	// Signals are already registered. Close after Bubble Tea restores the
	// terminal, before the final signal.Stop or publishing Program.done.
	defer func() { _, _ = io.WriteString(p.themeOutput, "\x1b[?2031l") }()
	if _, err := io.WriteString(p.themeOutput, "\x1b[?2031h"); err != nil {
		return p.initial, errOutputWriteFailed
	}
	return p.program.Run()
}

func runWithProgramSignals(program *tea.Program, run func() (tea.Model, error)) (tea.Model, error) {
	signals := make(chan os.Signal, 1)
	// Register before Run can write to the terminal, even if the forwarder
	// has not been scheduled yet.
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
	stop := make(chan struct{})
	done := forwardProgramSignal(program, signals, stop, func() {
		signal.Stop(signals)
	})
	defer func() {
		signal.Stop(signals)
		close(stop)
		<-done
	}()
	return run()
}

func forwardProgramSignal(
	program *tea.Program,
	signals <-chan os.Signal,
	stop <-chan struct{},
	releaseSignalRegistration func(),
) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		select {
		case <-stop:
			return
		case received := <-signals:
			// Restore the default behavior for a second signal before Send
			// can block on startup or a stalled shutdown.
			releaseSignalRegistration()
			var message tea.Msg = tea.QuitMsg{}
			if received == syscall.SIGINT {
				message = tea.InterruptMsg{}
			}
			// Send unblocks when Run exits, including initialization errors.
			program.Send(message)
		}
	}()
	return done
}

func (p *Program) Kill() {
	p.mu.Lock()
	p.killed = true
	p.initial.clipboard.close()
	if p.cancel != nil {
		p.cancel()
	}
	if !p.started {
		if !p.cleanupDone {
			p.cleanupDone = true
			p.performCleanupLocked()
			p.runErr = tea.ErrProgramKilled
		}
		select {
		case <-p.done:
		default:
			close(p.done)
		}
		p.mu.Unlock()
		return
	}
	if p.initial.apiKeysMutationRuntime != nil {
		p.initial.apiKeysMutationRuntime.cancelActive()
	}
	if p.initial.actionRuntime != nil {
		p.initial.actionRuntime.cancelActive()
	}
	if p.initial.setupRuntime != nil {
		p.initial.setupRuntime.cancelActive()
	}
	p.mu.Unlock()
}

func (p *Program) Send(msg tea.Msg) {
	p.program.Send(msg)
}

func (p *Program) Quit() {
	p.program.Quit()
}

func (p *Program) performCleanupLocked() {
	if p.initial.apiKeyCreatedResult != nil {
		p.initial.apiKeyCreatedResult.Dispose()
		p.initial.apiKeyCreatedResult = nil
	}
	p.initial.setupRuntime.clearInput(p.initial.setupInput)
	p.initial.setupInput = nil
	performProgramCleanup(p.initial.cleanupTargets())
}

func Run(
	input io.Reader,
	output io.Writer,
	header HeaderDependencies,
) error {
	program, err := NewProgram(input, output, header)
	if err != nil {
		return err
	}
	_, err = program.Run()
	return classifyRunError(err)
}

func classifyRunError(err error) error {
	if errors.Is(err, tea.ErrInterrupted) {
		return nil
	}
	return err
}

func performProgramCleanup(targets programCleanupTargets) {
	targets.clipboard.close()
	if targets.bulkRuntime != nil {
		targets.bulkRuntime.cancelAndJoin(bulkActionJoinTimeout)
	}
	if targets.apiKeysRuntime != nil {
		targets.apiKeysRuntime.cancelAndJoin(targets.apiKeysRuntime.cleanupJoinTimeout(queryJoinTimeout))
	}
	if targets.activationAvailabilityRuntime != nil {
		targets.activationAvailabilityRuntime.cancelAndJoin(targets.activationAvailabilityRuntime.cleanupJoinTimeout(queryJoinTimeout))
	}
	if targets.apiKeysMutationRuntime != nil {
		targets.apiKeysMutationRuntime.cancelAndJoin(mutationJoinTimeout)
	}
	if targets.actionRuntime != nil {
		targets.actionRuntime.cancelAndJoin(actionCleanupJoinTimeout)
	}
	if targets.setupRuntime != nil {
		targets.setupRuntime.cancelAndJoin(accountSetupJoinTimeout)
	}
	targets.clipboard.closeAndJoin(accountSetupClipboardTimeout)
}

type programCleanupReader struct {
	reader  io.Reader
	targets programCleanupTargets
}

func (reader programCleanupReader) Read(buffer []byte) (int, error) {
	read, err := reader.reader.Read(buffer)
	if err != nil {
		performProgramCleanup(reader.targets)
	}
	return read, err
}

type readWriteCloserFD interface {
	io.Reader
	io.Writer
	io.Closer
	Fd() uintptr
}

type programCleanupFile struct {
	readWriteCloserFD
	targets programCleanupTargets
}

func (file programCleanupFile) Read(buffer []byte) (int, error) {
	read, err := file.readWriteCloserFD.Read(buffer)
	if err != nil {
		performProgramCleanup(file.targets)
	}
	return read, err
}

func wrapProgramCleanupInput(
	input io.Reader,
	targets programCleanupTargets,
) io.Reader {
	if file, ok := input.(readWriteCloserFD); ok {
		return programCleanupFile{
			readWriteCloserFD: file,
			targets:           targets,
		}
	}
	return programCleanupReader{
		reader:  input,
		targets: targets,
	}
}

func programExitFilter(targets programCleanupTargets) func(tea.Model, tea.Msg) tea.Msg {
	return func(current tea.Model, message tea.Msg) tea.Msg {
		if ready, ok := message.(clipboardFallbackReady); ok {
			mod, valid := current.(model)
			if !valid || mod.clipboard != targets.clipboard || !mod.clipboardCurrent(ready.source, ready.requestID) {
				return nil
			}
			return targets.clipboard.deliver(ready, func() bool { return mod.clipboardAccessible(ready.source) })
		}
		switch message.(type) {
		case tea.QuitMsg, tea.InterruptMsg:
			if mod, valid := current.(model); valid {
				targets.setupRuntime.clearInput(mod.setupInput)
			}
			performProgramCleanup(targets)
			if targets.hasUnverifiedCleanup() {
				return tea.InterruptMsg{}
			}
		}
		return message
	}
}
