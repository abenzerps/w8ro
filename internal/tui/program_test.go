package tui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	tea "charm.land/bubbletea/v2"
)

const (
	enterAltScreen = "\x1b[?1049h"
	exitAltScreen  = "\x1b[?1049l"
)

type programResult struct {
	model tea.Model
	err   error
}

type gatedFailingReader struct {
	err     error
	started chan<- struct{}
	release <-chan struct{}
}

func TestProgramSignalForwarderDeliversStartupSignalAndJoins(t *testing.T) {
	for _, test := range []struct {
		name    string
		signal  os.Signal
		wantErr error
	}{
		{name: "SIGINT", signal: syscall.SIGINT, wantErr: tea.ErrInterrupted},
		{name: "SIGTERM", signal: syscall.SIGTERM},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			program := tea.NewProgram(
				setupPlatformSelectionModel{},
				tea.WithContext(ctx),
				tea.WithInput(strings.NewReader("")),
				tea.WithOutput(io.Discard),
				tea.WithoutRenderer(),
				tea.WithoutSignalHandler(),
			)
			signals := make(chan os.Signal, 1)
			signals <- test.signal
			stop := make(chan struct{})
			done := forwardProgramSignal(program, signals, stop, func() {})
			defer close(stop)
			result := make(chan error, 1)
			go func() {
				_, err := program.Run()
				result <- err
			}()
			select {
			case err := <-result:
				if !errors.Is(err, test.wantErr) {
					t.Fatalf("signal run error = %v, want %v", err, test.wantErr)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("startup signal did not terminate Run")
			}
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("signal forwarder did not join after Run")
			}
		})
	}
}

func TestProgramSignalForwarderStopsWithoutSignal(t *testing.T) {
	program := tea.NewProgram(setupPlatformSelectionModel{}, tea.WithoutSignalHandler())
	stop := make(chan struct{})
	released := false
	done := forwardProgramSignal(program, make(chan os.Signal), stop, func() {
		released = true
	})
	close(stop)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("idle signal forwarder did not join")
	}
	if released {
		t.Fatal("idle signal forwarder released signal registration")
	}
}

func TestProgramSignalForwarderReleasesRegistrationBeforeBlockedSend(t *testing.T) {
	for _, received := range []os.Signal{syscall.SIGINT, syscall.SIGTERM} {
		t.Run(received.String(), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			// Run never starts, so Send remains blocked until cancellation.
			program := tea.NewProgram(setupPlatformSelectionModel{}, tea.WithContext(ctx))
			signals := make(chan os.Signal, 1)
			signals <- received
			stop := make(chan struct{})
			defer close(stop)
			released := make(chan struct{})
			done := forwardProgramSignal(program, signals, stop, func() {
				close(released)
			})
			select {
			case <-released:
			case <-time.After(5 * time.Second):
				t.Fatal("signal registration was not released before blocked Send")
			}
			select {
			case <-done:
				t.Fatal("signal Send completed before Run or cancellation")
			default:
			}
			cancel()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("signal forwarder did not join after cancellation")
			}
		})
	}
}

func TestProgramSignalForwarderUnblocksSendAfterRun(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	program := tea.NewProgram(
		setupPlatformSelectionModel{},
		tea.WithContext(ctx),
		tea.WithInput(strings.NewReader("")),
		tea.WithOutput(io.Discard),
		tea.WithoutRenderer(),
		tea.WithoutSignalHandler(),
	)
	cancel()
	if _, err := program.Run(); !errors.Is(err, tea.ErrProgramKilled) {
		t.Fatalf("cancelled run error = %v", err)
	}
	signals := make(chan os.Signal, 1)
	signals <- syscall.SIGTERM
	stop := make(chan struct{})
	defer close(stop)
	done := forwardProgramSignal(program, signals, stop, func() {})
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("signal Send blocked after Run returned")
	}
}

func (reader gatedFailingReader) Read([]byte) (int, error) {
	close(reader.started)
	<-reader.release
	return 0, reader.err
}

func TestNewProgramRejectsInvalidIO(t *testing.T) {
	var output synchronizedBuffer
	var unavailable programUnavailableError
	if program, err := NewProgram(nil, &output, testHeaderDependencies()); program != nil || !errors.As(err, &unavailable) {
		t.Fatalf("nil input result = %T/%v", program, err)
	}
	if program, err := NewProgram(strings.NewReader("q"), nil, testHeaderDependencies()); program != nil ||
		!errors.As(err, &unavailable) {
		t.Fatalf("nil output result = %T/%v", program, err)
	}
	if program, err := NewProgram(
		strings.NewReader("q"),
		&output,
		HeaderDependencies{},
	); program != nil || !errors.As(err, &unavailable) {
		t.Fatalf("invalid header result = %T/%v", program, err)
	}
}

func TestRunErrorClassificationStaysInsideTUIBoundary(t *testing.T) {
	if err := classifyRunError(fmt.Errorf("wrapped: %w", tea.ErrInterrupted)); err != nil {
		t.Fatalf("deliberate interrupt classified as failure: %v", err)
	}
	sentinel := errors.New("RUN_FAILURE_SENTINEL")
	if err := classifyRunError(sentinel); !errors.Is(err, sentinel) {
		t.Fatalf("run failure classification = %v", err)
	}
}

func TestProgramNormalQuitAndResizeRestoreAltScreen(t *testing.T) {
	input, writer := io.Pipe()
	defer writer.Close()
	var output synchronizedBuffer
	program, err := newProgram(
		input,
		&output,
		testHeaderDependencies(),
		tea.WithWindowSize(80, 24),
	)
	if err != nil {
		t.Fatal(err)
	}

	result := make(chan programResult, 1)
	go func() {
		final, runErr := program.Run()
		result <- programResult{model: final, err: runErr}
	}()
	go func() {
		program.Send(tea.WindowSizeMsg{Width: 72, Height: 20})
		waitForProgramOutput(t, &output, "API http://127.0.0.1:8765/v1")
		program.Send(tea.KeyPressMsg(tea.Key{Text: "q", Code: 'q'}))
	}()

	completed := awaitProgramResult(t, result)
	if completed.err != nil {
		t.Fatalf("Run returned error: %v", completed.err)
	}
	final, ok := completed.model.(model)
	if !ok {
		t.Fatalf("final model type = %T", completed.model)
	}
	view := final.View()
	if !view.AltScreen ||
		!strings.Contains(view.Content, productName) ||
		!strings.Contains(view.Content, "API http://127.0.0.1:8765/v1") {
		t.Fatalf("final view = %#v", view)
	}
	assertRenderBounds(t, view.Content, final.layout.Width, final.layout.Height)
	assertRestoredOutput(t, output.String(), true)
}

func TestProgramKeyboardInterruptRestoresAltScreen(t *testing.T) {
	input, writer := io.Pipe()
	defer writer.Close()
	var output synchronizedBuffer
	program, err := newProgram(
		input,
		&output,
		testHeaderDependencies(),
		tea.WithWindowSize(80, 24),
	)
	if err != nil {
		t.Fatal(err)
	}

	result := make(chan programResult, 1)
	go func() {
		final, runErr := program.Run()
		result <- programResult{model: final, err: runErr}
	}()
	go func() {
		program.Send(tea.WindowSizeMsg{Width: 80, Height: 24})
		waitForProgramOutput(t, &output, "API http://127.0.0.1:8765/v1")
		program.Send(tea.KeyPressMsg(tea.Key{Code: 'c', Mod: tea.ModCtrl}))
	}()

	completed := awaitProgramResult(t, result)
	if completed.err != nil {
		t.Fatalf("Run returned error: %v", completed.err)
	}
	assertRestoredOutput(t, output.String(), true)
}

func TestProgramInterruptAndInputErrorRestoreAltScreen(t *testing.T) {
	t.Run("interrupt message", func(t *testing.T) {
		input, writer := io.Pipe()
		defer writer.Close()
		var output synchronizedBuffer
		program, err := newProgram(
			input,
			&output,
			testHeaderDependencies(),
			tea.WithWindowSize(80, 24),
		)
		if err != nil {
			t.Fatal(err)
		}

		result := make(chan programResult, 1)
		go func() {
			final, runErr := program.Run()
			result <- programResult{model: final, err: runErr}
		}()
		go func() {
			program.Send(tea.WindowSizeMsg{Width: 80, Height: 24})
			waitForProgramOutput(t, &output, "API http://127.0.0.1:8765/v1")
			program.Send(tea.Interrupt())
		}()

		completed := awaitProgramResult(t, result)
		if !errors.Is(completed.err, tea.ErrProgramKilled) ||
			!errors.Is(completed.err, tea.ErrInterrupted) {
			t.Fatalf("interrupt error = %v", completed.err)
		}
		assertRestoredOutput(t, output.String(), false)
	})

	t.Run("input error", func(t *testing.T) {
		sentinel := errors.New("INPUT_ERROR_SENTINEL")
		started := make(chan struct{})
		release := make(chan struct{})
		var output synchronizedBuffer
		result := make(chan error, 1)
		go func() {
			result <- Run(
				gatedFailingReader{err: sentinel, started: started, release: release},
				&output,
				testHeaderDependencies(),
			)
		}()
		<-started
		waitForProgramOutput(t, &output, enterAltScreen)
		close(release)
		err := <-result
		if !errors.Is(err, tea.ErrProgramKilled) || !errors.Is(err, sentinel) {
			t.Fatalf("input error = %v", err)
		}
		assertRestoredOutput(t, output.String(), false)
		if strings.Contains(output.String(), sentinel.Error()) {
			t.Fatal("raw input error leaked to terminal output")
		}
	})
}

func TestProgramBulkActionExitPathsCancelJoinAndRestoreAltScreen(t *testing.T) {
	for _, test := range []struct {
		name      string
		interrupt bool
	}{
		{name: "normal quit and SIGTERM message"},
		{name: "SIGINT message", interrupt: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			input, writer := io.Pipe()
			defer writer.Close()
			var output synchronizedBuffer
			started := make(chan struct{})
			cleanup := make(chan struct{})
			header := testHeaderDependencies()
			header.Models = &headerModelsStub{}
			header.BulkActions = &headerBulkActionsStub{
				onExecute: func(ctx context.Context, _ BulkActionKind) {
					close(started)
					<-ctx.Done()
					close(cleanup)
				},
			}
			program, err := newProgram(
				input,
				&output,
				header,
				tea.WithWindowSize(80, 24),
			)
			if err != nil {
				t.Fatal(err)
			}
			result := make(chan programResult, 1)
			go func() {
				final, runErr := program.Run()
				result <- programResult{model: final, err: runErr}
			}()
			openAndConfirmProgramModelsRefresh(t, program, &output)
			select {
			case <-started:
			case <-time.After(time.Second):
				t.Fatal("bulk action did not start")
			}
			if test.interrupt {
				program.Send(tea.Interrupt())
			} else {
				program.Send(tea.Quit())
			}
			completed := awaitProgramResult(t, result)
			if test.interrupt {
				if !errors.Is(completed.err, tea.ErrProgramKilled) ||
					!errors.Is(completed.err, tea.ErrInterrupted) {
					t.Fatalf("interrupt error = %v", completed.err)
				}
			} else if completed.err != nil {
				t.Fatalf("normal quit error = %v", completed.err)
			}
			select {
			case <-cleanup:
			default:
				t.Fatal("program exited before bulk action cleanup joined")
			}
			assertRestoredOutput(t, output.String(), true)
		})
	}
}

func TestProgramBulkActionInputErrorCancelsJoinAndRestoresAltScreen(t *testing.T) {
	sentinel := errors.New("BULK_INPUT_ERROR_SENTINEL")
	inputStarted := make(chan struct{})
	releaseInput := make(chan struct{})
	var output synchronizedBuffer
	actionStarted := make(chan struct{})
	cleanup := make(chan struct{})
	header := testHeaderDependencies()
	header.Models = &headerModelsStub{}
	header.BulkActions = &headerBulkActionsStub{
		onExecute: func(ctx context.Context, _ BulkActionKind) {
			close(actionStarted)
			<-ctx.Done()
			close(cleanup)
		},
	}
	program, err := newProgram(
		gatedFailingReader{
			err:     sentinel,
			started: inputStarted,
			release: releaseInput,
		},
		&output,
		header,
		tea.WithWindowSize(80, 24),
	)
	if err != nil {
		t.Fatal(err)
	}
	result := make(chan programResult, 1)
	go func() {
		final, runErr := program.Run()
		result <- programResult{model: final, err: runErr}
	}()
	select {
	case <-inputStarted:
	case <-time.After(time.Second):
		t.Fatal("input reader did not start")
	}
	openAndConfirmProgramModelsRefresh(t, program, &output)
	select {
	case <-actionStarted:
	case <-time.After(time.Second):
		t.Fatal("bulk action did not start")
	}
	close(releaseInput)
	completed := awaitProgramResult(t, result)
	if !errors.Is(completed.err, tea.ErrProgramKilled) ||
		!errors.Is(completed.err, sentinel) {
		t.Fatalf("input error = %v", completed.err)
	}
	select {
	case <-cleanup:
	default:
		t.Fatal("input error exited before bulk action cleanup joined")
	}
	assertRestoredOutput(t, output.String(), false)
	if strings.Contains(output.String(), sentinel.Error()) {
		t.Fatal("raw input error leaked to terminal output")
	}
}

func openAndConfirmProgramModelsRefresh(
	t *testing.T,
	program *Program,
	output *synchronizedBuffer,
) {
	t.Helper()
	program.Send(tea.WindowSizeMsg{Width: 80, Height: 24})
	waitForProgramOutput(t, output, "API http://127.0.0.1:8765/v1")
	program.Send(keyCode(tea.KeyDown))
	program.Send(keyCode(tea.KeyDown))
	program.Send(keyCode(tea.KeyEnter))
	waitForProgramOutput(t, output, "Refresh All")
	program.Send(keyCode(tea.KeyEnter))
	waitForProgramOutput(t, output, "Refresh models for all eligible accounts.")
	program.Send(keyCode(tea.KeyDown))
	program.Send(keyCode(tea.KeyEnter))
}

type synchronizedBuffer struct {
	mutex  sync.Mutex
	buffer bytes.Buffer
}

func (buffer *synchronizedBuffer) Write(data []byte) (int, error) {
	buffer.mutex.Lock()
	defer buffer.mutex.Unlock()
	return buffer.buffer.Write(data)
}

func (buffer *synchronizedBuffer) String() string {
	buffer.mutex.Lock()
	defer buffer.mutex.Unlock()
	return buffer.buffer.String()
}

func waitForProgramOutput(t *testing.T, output *synchronizedBuffer, target string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(output.String(), target) {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("Bubble Tea output did not contain %q: %q", target, output.String())
}

func awaitProgramResult(t *testing.T, result <-chan programResult) programResult {
	t.Helper()
	select {
	case completed := <-result:
		return completed
	case <-time.After(5 * time.Second):
		t.Fatal("Bubble Tea program did not terminate")
		return programResult{}
	}
}

func assertRestoredOutput(t *testing.T, output string, requireContent bool) {
	t.Helper()
	enter := strings.Index(output, enterAltScreen)
	exit := strings.LastIndex(output, exitAltScreen)
	if enter < 0 || exit < 0 || exit <= enter {
		t.Fatalf("alternate screen lifecycle missing or reversed: %q", output)
	}
	if requireContent && !strings.Contains(output, "API http://127.0.0.1:8765/v1") {
		t.Fatalf("lifecycle text missing: %q", output)
	}
	if strings.LastIndex(output, enterAltScreen) > exit {
		t.Fatalf("terminal left in alternate screen: %q", output)
	}
}

func TestNewProgramRejectsNonEmptyTEATrace(t *testing.T) {
	t.Setenv("TEA_TRACE", "/path/to/trace.log")
	var output synchronizedBuffer
	program, err := NewProgram(strings.NewReader("q"), &output, testHeaderDependencies())
	if program != nil {
		t.Fatalf("expected nil program when TEA_TRACE is non-empty, got: %v", program)
	}
	if !errors.Is(err, errTEATraceDisallowed) {
		t.Fatalf("expected errTEATraceDisallowed, got: %v", err)
	}
	if strings.Contains(err.Error(), "/path/to/trace.log") {
		t.Fatalf("error leaked TEA_TRACE path: %v", err)
	}
}

func TestProgramWaitBeforeRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var output synchronizedBuffer
		program, err := NewProgram(strings.NewReader("q"), &output, testHeaderDependencies())
		if err != nil {
			t.Fatal(err)
		}
		waitErrCh := make(chan error, 1)
		go func() {
			waitErrCh <- program.Wait()
		}()
		synctest.Wait()
		select {
		case err := <-waitErrCh:
			t.Fatalf("Wait returned before Kill: %v", err)
		default:
		}
		program.Kill()
		waitErr := <-waitErrCh
		if !errors.Is(waitErr, tea.ErrProgramKilled) {
			t.Fatalf("wait error = %v, want ErrProgramKilled", waitErr)
		}
	})
}

func TestProgramKillBeforeRun(t *testing.T) {
	var output synchronizedBuffer
	program, err := NewProgram(strings.NewReader("q"), &output, testHeaderDependencies())
	if err != nil {
		t.Fatal(err)
	}
	program.Kill()
	final, runErr := program.Run()
	if !errors.Is(runErr, tea.ErrProgramKilled) {
		t.Fatalf("run error after kill = %v, want ErrProgramKilled", runErr)
	}
	if final == nil {
		t.Fatal("expected non-nil model returned on early killed run")
	}
	waitErr := program.Wait()
	if !errors.Is(waitErr, tea.ErrProgramKilled) {
		t.Fatalf("wait error = %v, want ErrProgramKilled", waitErr)
	}
}

func TestProgramRunKillRace(t *testing.T) {
	for i := 0; i < 20; i++ {
		var output synchronizedBuffer
		program, err := NewProgram(strings.NewReader(""), &output, testHeaderDependencies())
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() {
			_, _ = program.Run()
			close(done)
		}()
		go func() {
			program.Kill()
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("program run/kill race hung")
		}
	}
}

func TestProgramSynchronousCleanupOnRunReturn(t *testing.T) {
	input, writer := io.Pipe()
	defer writer.Close()
	var output synchronizedBuffer

	fakeKey := &fakeCreatedKey{keyID: "test-key-id", name: "test-name"}
	header := testHeaderDependencies()
	program, err := NewProgram(input, &output, header)
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	id, ok := program.initial.apiKeysMutationRuntime.startMutation(func() {}, done)
	if !ok {
		t.Fatal("startMutation failed")
	}
	if !program.initial.apiKeysMutationRuntime.publishResult(id, fakeKey) {
		t.Fatal("publishResult failed")
	}
	if fakeKey.isDisposed() {
		t.Fatal("key was disposed prematurely")
	}
	close(done)

	result := make(chan programResult, 1)
	go func() {
		final, runErr := program.Run()
		result <- programResult{model: final, err: runErr}
	}()

	program.Send(tea.Quit())
	completed := awaitProgramResult(t, result)
	if completed.err != nil {
		t.Fatalf("run error = %v", completed.err)
	}
	if !fakeKey.isDisposed() {
		t.Fatal("expected live result to be disposed synchronously before Run returned")
	}
}

type fakeCreatedKey struct {
	mu       sync.Mutex
	keyID    string
	name     string
	disposed bool
}

func (f *fakeCreatedKey) KeyID() string     { return f.keyID }
func (f *fakeCreatedKey) Name() string      { return f.name }
func (f *fakeCreatedKey) CreatedAt() string { return "2026-10-12T12:00:00Z" }
func (f *fakeCreatedKey) UseRawKey(fn func([]byte) error) error {
	return fn([]byte("abcdefghijklmnopqrstuvwxyz0123456789ABCDEFQ"))
}
func (f *fakeCreatedKey) Dispose() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.disposed = true
}
func (f *fakeCreatedKey) isDisposed() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.disposed
}

func TestProgramClassifiesMutationCleanupUnverified(t *testing.T) {
	header := testHeaderDependencies()
	program, err := NewProgram(strings.NewReader("q"), &synchronizedBuffer{}, header)
	if err != nil {
		t.Fatal(err)
	}
	program.initial.apiKeysMutationRuntime.joinUnverified = true
	_, runErr := program.Run()
	if !errors.Is(runErr, errMutationCleanupUnverified) {
		t.Fatalf("expected errMutationCleanupUnverified, got: %v", runErr)
	}
}

type panickingSecretWriter struct{ fired atomic.Bool }

func (w *panickingSecretWriter) Write(b []byte) (int, error) {
	if strings.Contains(string(b), "abcdefghijklmnopqrstuvwxyz0123456789ABCDEFQ") && !w.fired.Swap(true) {
		panic("SENTINEL_POST_COMMIT_WRITER_PANIC")
	}
	return len(b), nil
}

func TestPostCommitWriterPanicIsSanitized(t *testing.T) {
	m := modelAtSize(96, 28)
	m.screen = screenAPIKeys
	m.apiKeyFlow = apiKeyFlowCreated
	k := &stubAPIKeyResult{}
	m.apiKeyCreatedResult = k
	done := make(chan struct{})
	id, _ := m.apiKeysMutationRuntime.startMutation(func() {}, done)
	m.apiKeysMutationRuntime.publishResult(id, k)
	close(done)
	m.apiKeysMutationRuntime.finishMutation(id)
	w := &panickingSecretWriter{}
	p, err := newProgramWithModel(strings.NewReader(""), w, m.header, m, tea.WithInput(nil), tea.WithoutSignalHandler(), tea.WithWindowSize(96, 28))
	if err != nil {
		t.Fatal("setup")
	}
	finished := make(chan error, 1)
	go func() { _, e := p.Run(); finished <- e }()
	defer p.Kill()
	p.Send(tea.WindowSizeMsg{Width: 96, Height: 28})
	select {
	case e := <-finished:
		if !w.fired.Load() {
			t.Fatal("writer sentinel was not reached")
		}
		if errors.Is(e, tea.ErrProgramPanic) {
			t.Error("post-commit writer panic reached Bubble Tea recovery and its stderr logger")
		}
	case <-time.After(3 * time.Second):
		p.Kill()
		select {
		case <-finished:
		case <-time.After(3 * time.Second):
			t.Fatal("writer test failed to join")
		}
		t.Fatal("writer test did not complete")
	}
}

type failingSecretWriter struct {
	fired atomic.Bool
	short bool
}

func (w *failingSecretWriter) Write(b []byte) (int, error) {
	if strings.Contains(string(b), "abcdefghijklmnopqrstuvwxyz0123456789ABCDEFQ") && !w.fired.Swap(true) {
		if w.short {
			return len(b) / 2, nil
		}
		return 0, errors.New("SENTINEL_WRITE_ERROR_CREDENTIAL: abcdefghijklmnopqrstuvwxyz0123456789ABCDEFQ")
	}
	return len(b), nil
}

func TestPostCommitOutputFailureIsSafeAndDetected(t *testing.T) {
	for _, short := range []bool{false, true} {
		name := "returned_error"
		if short {
			name = "short_write"
		}
		t.Run(name, func(t *testing.T) {
			m := modelAtSize(96, 28)
			m.screen = screenAPIKeys
			m.apiKeyFlow = apiKeyFlowCreated
			k := &stubAPIKeyResult{}
			m.apiKeyCreatedResult = k
			done := make(chan struct{})
			id, ok := m.apiKeysMutationRuntime.startMutation(func() {}, done)
			if !ok || !m.apiKeysMutationRuntime.publishResult(id, k) {
				t.Fatal("setup")
			}
			close(done)
			w := &failingSecretWriter{short: short}
			p, err := newProgramWithModel(strings.NewReader(""), w, m.header, m, tea.WithInput(nil), tea.WithoutSignalHandler(), tea.WithWindowSize(96, 28))
			if err != nil {
				t.Fatal("setup")
			}
			defer p.Kill()
			finished := make(chan error, 1)
			go func() { _, e := p.Run(); finished <- e }()
			select {
			case e := <-finished:
				if !w.fired.Load() {
					t.Fatal("fault did not reach the raw-key output")
				}
				if e == nil {
					t.Error("failed key output reported success")
				}
				if e != nil && strings.Contains(e.Error(), "SENTINEL_WRITE_ERROR_CREDENTIAL") {
					t.Error("Run exposes the raw writer error cause containing credential material")
				}
				if e != nil && !strings.Contains(e.Error(), k.KeyID()) {
					t.Error("post-commit output error lost the safe committed key ID")
				}
				if !k.disposed.Load() {
					t.Error("Run returned before result disposal")
				}
				waitErr := p.Wait()
				if waitErr != nil && strings.Contains(waitErr.Error(), "SENTINEL_WRITE_ERROR_CREDENTIAL") {
					t.Error("Wait exposes the raw writer error")
				}
			case <-time.After(time.Second):
				reached := w.fired.Load()
				p.Kill()
				select {
				case <-finished:
				case <-time.After(3 * time.Second):
					t.Fatal("fault probe failed to join")
				}
				if !reached {
					t.Fatal("fault was not reached")
				}
				t.Error("short raw-key output is ignored; program remains running until external Kill")
			}
		})
	}
}

type clipboardFaultWriter struct {
	output synchronizedBuffer
	fail   atomic.Bool
}

func (writer *clipboardFaultWriter) Write(raw []byte) (int, error) {
	if writer.fail.Load() {
		return 0, io.ErrClosedPipe
	}
	return writer.output.Write(raw)
}

func TestProgramClipboardExitPathsOwnCancellationAndCleanup(t *testing.T) {
	for _, exit := range []string{"Quit", "Interrupt", "Kill", "input error", "output fault"} {
		for _, running := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/running=%t", exit, running), func(t *testing.T) {
				m, r := copyKeyModel(80, 24)
				started, returned := make(chan struct{}), make(chan struct{})
				var writes atomic.Int32
				m.header.ClipboardWriter = func(ctx context.Context, _ string) error {
					writes.Add(1)
					close(started)
					<-ctx.Done()
					return ctx.Err()
				}
				next, command := m.Update(keyText("c"))
				m = next.(model)
				owned := m.clipboard.active.payload
				if running {
					go func() { command(); close(returned) }()
					awaitCopySignal(t, started)
				}
				input, inputWriter := io.Pipe()
				defer input.Close()
				defer inputWriter.Close()
				var reader io.Reader = input
				inputStarted, releaseInput := make(chan struct{}), make(chan struct{})
				if exit == "input error" {
					reader = gatedFailingReader{err: io.ErrUnexpectedEOF, started: inputStarted, release: releaseInput}
				}
				output := &clipboardFaultWriter{}
				if exit == "output fault" {
					output.fail.Store(true)
				}
				program, err := newProgramWithModel(reader, output, m.header, m, tea.WithWindowSize(80, 24))
				if err != nil {
					t.Fatal(err)
				}
				if program.initial.clipboard != m.clipboard {
					t.Fatal("model and program do not share clipboard owner")
				}
				result := make(chan programResult, 1)
				go func() { final, runErr := program.Run(); result <- programResult{model: final, err: runErr} }()
				if exit != "output fault" {
					waitForProgramOutput(t, &output.output, enterAltScreen)
				}
				switch exit {
				case "Quit":
					program.Quit()
				case "Interrupt":
					program.Send(tea.Interrupt())
				case "Kill":
					program.Kill()
				case "input error":
					awaitCopySignal(t, inputStarted)
					close(releaseInput)
				}
				completed := awaitProgramResult(t, result)
				if exit == "Quit" && completed.err != nil {
					t.Fatalf("Quit error: %v", completed.err)
				}
				if exit == "output fault" && !errors.Is(completed.err, errOutputWriteFailed) {
					t.Fatalf("output fault classification: %v", completed.err)
				}
				if running {
					awaitCopySignal(t, returned)
				} else if command() != nil || writes.Load() != 0 {
					t.Fatal("queued clipboard command started after Run returned")
				}
				if !bytes.Equal(owned, make([]byte, len(owned))) || !r.disposed {
					t.Fatal("Run returned before secret cleanup")
				}
				if m.clipboard.cleanupUnverified() {
					t.Fatal("cooperative writer was not joined")
				}
				if exit != "output fault" {
					assertRestoredOutput(t, output.output.String(), false)
				}
				program.mu.Lock()
				program.performCleanupLocked()
				program.performCleanupLocked()
				program.mu.Unlock()
			})
		}
	}
}

func TestProgramClipboardKillBeforeRunAndCleanupError(t *testing.T) {
	m, _ := copyKeyModel(80, 24)
	next, cmd := m.Update(keyText("c"))
	m = next.(model)
	program, err := newProgramWithModel(strings.NewReader(""), io.Discard, m.header, m)
	if err != nil {
		t.Fatal(err)
	}
	program.Kill()
	if cmd() != nil {
		t.Fatal("Kill-before-Run allowed queued copy")
	}
	if _, err = program.Run(); !errors.Is(err, tea.ErrProgramKilled) {
		t.Fatalf("Kill-before-Run error: %v", err)
	}
	m, _ = copyKeyModel(80, 24)
	m.clipboard.joinUnverified = true
	program, err = newProgramWithModel(strings.NewReader(""), io.Discard, m.header, m)
	if err != nil {
		t.Fatal(err)
	}
	go program.Quit()
	_, err = program.Run()
	if !errors.Is(err, errClipboardCleanupUnverified) {
		t.Fatalf("clipboard cleanup failure was hidden: %v", err)
	}
}

func (p *Program) Wait() error {
	<-p.done
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.runErr
}

type failingReadWriteCloserFD struct {
	err error
}

func (f failingReadWriteCloserFD) Read([]byte) (int, error) {
	return 0, f.err
}

func (failingReadWriteCloserFD) Write(p []byte) (int, error) {
	return len(p), nil
}

func (failingReadWriteCloserFD) Close() error {
	return nil
}

func (failingReadWriteCloserFD) Fd() uintptr {
	return 0
}

func TestProgramCleanupFileReadTriggersCleanupOnError(t *testing.T) {
	sentinel := errors.New("FD_READ_FAILURE_SENTINEL")
	actions := newActionRuntime()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		<-ctx.Done()
		close(done)
	}()
	actions.own(cancel, done)

	setupRT := newSetupRuntime()
	session := &setupSessionStub{}
	setupRT.ownSession(session)
	secret := []byte("SENTINEL_FD_CLEANUP_INPUT")
	setupRT.trackInput(secret)

	wrapped := wrapProgramCleanupInput(
		failingReadWriteCloserFD{err: sentinel},
		programCleanupTargets{
			actionRuntime: actions,
			setupRuntime:  setupRT,
		},
	)
	cleanupFile, ok := wrapped.(programCleanupFile)
	if !ok {
		t.Fatalf("wrapped reader type = %T, want programCleanupFile", wrapped)
	}

	var buf [8]byte
	if _, err := cleanupFile.Read(buf[:]); !errors.Is(err, sentinel) {
		t.Fatalf("programCleanupFile.Read error = %v, want %v", err, sentinel)
	}
	select {
	case <-done:
	default:
		t.Fatal("programCleanupFile.Read did not cancel and join active action")
	}
	if session.cancelCalls != 1 || session.joinCalls != 1 {
		t.Fatalf("setup session cancel/join = %d/%d, want 1/1", session.cancelCalls, session.joinCalls)
	}
	if !bytes.Equal(secret, make([]byte, len(secret))) {
		t.Fatal("programCleanupFile.Read did not zero setup input bytes")
	}
}

type blockingProgramSetupSession struct {
	mu       sync.Mutex
	cancelCh chan struct{}
	joinedCh chan struct{}
	once     sync.Once
	cancels  int
	joins    int
	stubborn bool
}

func newBlockingProgramSetupSession(stubborn bool) *blockingProgramSetupSession {
	return &blockingProgramSetupSession{
		cancelCh: make(chan struct{}),
		joinedCh: make(chan struct{}),
		stubborn: stubborn,
	}
}

func (s *blockingProgramSetupSession) NextAccountSetupEvent(ctx context.Context) AccountSetupEvent {
	select {
	case <-s.cancelCh:
		return AccountSetupEvent{Kind: AccountSetupFinished, Outcome: AccountSetupCancelled}
	case <-ctx.Done():
		return AccountSetupEvent{Kind: AccountSetupFinished, Outcome: AccountSetupUnavailable}
	}
}

func (*blockingProgramSetupSession) SubmitAccountSetupInput(raw []byte) {
	clear(raw)
}

func (s *blockingProgramSetupSession) CancelAccountSetup() {
	s.mu.Lock()
	s.cancels++
	s.mu.Unlock()
	s.once.Do(func() { close(s.cancelCh) })
}

func (s *blockingProgramSetupSession) JoinAccountSetup(ctx context.Context) AccountSetupOutcome {
	s.mu.Lock()
	s.joins++
	s.mu.Unlock()
	if s.stubborn {
		<-ctx.Done()
		return 0
	}
	<-s.cancelCh
	select {
	case <-s.joinedCh:
	default:
		close(s.joinedCh)
	}
	return AccountSetupCancelled
}

func TestProgramExitPathsCancelJoinActiveSetupAndForegroundActions(t *testing.T) {
	for _, exitPath := range []string{"SIGTERM", "Kill", "EOF"} {
		for _, targetKind := range []string{"setup", "accountAction", "platformAction", "serviceAction"} {
			t.Run(exitPath+"/"+targetKind, func(t *testing.T) {
				m := modelAtSize(80, 24)
				var (
					actionDone  <-chan struct{}
					workerDone  chan struct{}
					setupSess   *blockingProgramSetupSession
					secretInput []byte
				)
				switch targetKind {
				case "setup":
					setupSess = newBlockingProgramSetupSession(false)
					m.setupFlow = setupFlowInput
					m.setupSession = setupSess
					secretInput = []byte("SENTINEL_PROGRAM_EXIT_CODE")
					m.setupInput = secretInput
				case "accountAction":
					started := make(chan struct{})
					workerDone = make(chan struct{})
					exec := &blockingAccountActionExecutorHook{
						onExecute: func(ctx context.Context) AccountActionOutcome {
							close(started)
							<-ctx.Done()
							return AccountActionRuntimeUnavailable
						},
					}
					cmd, cancel, done := startAccountAction(exec, AccountActionEnable, "account-1", 5*time.Second)
					actionDone = done
					m.actionRuntime.own(cancel, done)
					go func() {
						cmd()
						close(workerDone)
					}()
					<-started
				case "platformAction":
					started := make(chan struct{})
					workerDone = make(chan struct{})
					cmd, cancel, done := startPlatformCommand(
						5*time.Second,
						func() tea.Msg { return platformApplyMessage{outcome: PlatformActionUnavailable} },
						func(ctx context.Context) tea.Msg {
							close(started)
							<-ctx.Done()
							return platformApplyMessage{outcome: PlatformActionUnavailable}
						},
					)
					actionDone = done
					m.setPlatformCommandOwnership(cancel, done)
					go func() {
						cmd()
						close(workerDone)
					}()
					<-started
				case "serviceAction":
					started := make(chan struct{})
					workerDone = make(chan struct{})
					exec := &blockingServiceActionExecutorHook{
						onExecute: func(ctx context.Context) ServiceActionOutcome {
							close(started)
							<-ctx.Done()
							return ServiceActionUnavailable
						},
					}
					cmd, cancel, done := startServiceAction(exec, ServiceActionRestart, 5*time.Second)
					actionDone = done
					m.serviceActionCancel = cancel
					m.serviceActionDone = done
					m.actionRuntime.own(cancel, done)
					go func() {
						cmd()
						close(workerDone)
					}()
					<-started
				}

				input, writer := io.Pipe()
				defer input.Close()
				defer writer.Close()
				var reader io.Reader = input
				inputStarted, releaseInput := make(chan struct{}), make(chan struct{})
				if exitPath == "EOF" {
					reader = gatedFailingReader{
						err:     io.ErrUnexpectedEOF,
						started: inputStarted,
						release: releaseInput,
					}
				}
				var output synchronizedBuffer

				program, err := newProgramWithModel(
					reader,
					&output,
					m.header,
					m,
					tea.WithWindowSize(80, 24),
				)
				if err != nil {
					t.Fatal(err)
				}
				result := make(chan programResult, 1)
				go func() {
					final, runErr := program.Run()
					result <- programResult{model: final, err: runErr}
				}()
				waitForProgramOutput(t, &output, enterAltScreen)

				switch exitPath {
				case "SIGTERM":
					program.Send(tea.Quit())
				case "Kill":
					program.Kill()
				case "EOF":
					select {
					case <-inputStarted:
					case <-time.After(time.Second):
						t.Fatal("input reader did not start")
					}
					close(releaseInput)
				}

				completed := awaitProgramResult(t, result)
				if exitPath == "SIGTERM" && completed.err != nil {
					t.Fatalf("SIGTERM exit error = %v", completed.err)
				}
				if exitPath == "Kill" && !errors.Is(completed.err, tea.ErrProgramKilled) {
					t.Fatalf("Kill exit error = %v, want ErrProgramKilled", completed.err)
				}
				if exitPath == "EOF" && !errors.Is(completed.err, io.ErrUnexpectedEOF) {
					t.Fatalf("EOF exit error = %v, want ErrUnexpectedEOF", completed.err)
				}

				if targetKind == "setup" {
					select {
					case <-setupSess.joinedCh:
					default:
						t.Fatal("program returned before active setup session was joined")
					}
					if !bytes.Equal(secretInput, make([]byte, len(secretInput))) {
						t.Fatal("program returned before setup input buffer was cleared")
					}
				} else {
					select {
					case <-actionDone:
					default:
						t.Fatalf("program returned before %s joined", targetKind)
					}
					<-workerDone
				}
			})
		}
	}
}

type blockingAccountActionExecutorHook struct {
	onExecute func(context.Context) AccountActionOutcome
}

func (e *blockingAccountActionExecutorHook) ExecuteAccountAction(
	ctx context.Context,
	_ AccountAction,
	_ string,
) AccountActionOutcome {
	return e.onExecute(ctx)
}

func (*blockingAccountActionExecutorHook) AccountActionCapabilities() AccountActionCapabilities {
	return AccountActionCapabilities{}
}

type blockingServiceActionExecutorHook struct {
	onExecute func(context.Context) ServiceActionOutcome
}

func (e *blockingServiceActionExecutorHook) ExecuteServiceAction(
	ctx context.Context,
	_ ServiceAction,
) ServiceActionOutcome {
	return e.onExecute(ctx)
}

func TestProgramClassifiesActionAndSetupCleanupUnverified(t *testing.T) {
	t.Run("action_cleanup_unverified", func(t *testing.T) {
		program, err := NewProgram(strings.NewReader("q"), &synchronizedBuffer{}, testHeaderDependencies())
		if err != nil {
			t.Fatal(err)
		}
		program.initial.actionRuntime.joinUnverified = true
		_, runErr := program.Run()
		if !errors.Is(runErr, errActionCleanupUnverified) {
			t.Fatalf("Run error = %v, want %v", runErr, errActionCleanupUnverified)
		}
		filter := programExitFilter(programCleanupTargets{actionRuntime: program.initial.actionRuntime})
		if _, ok := filter(program.initial, tea.QuitMsg{}).(tea.InterruptMsg); !ok {
			t.Fatal("programExitFilter did not escalate unverified action cleanup to InterruptMsg")
		}
	})

	t.Run("setup_cleanup_unverified", func(t *testing.T) {
		program, err := NewProgram(strings.NewReader("q"), &synchronizedBuffer{}, testHeaderDependencies())
		if err != nil {
			t.Fatal(err)
		}
		program.initial.setupRuntime.joinUnverified = true
		_, runErr := program.Run()
		if !errors.Is(runErr, errSetupCleanupUnverified) {
			t.Fatalf("Run error = %v, want %v", runErr, errSetupCleanupUnverified)
		}
		filter := programExitFilter(programCleanupTargets{setupRuntime: program.initial.setupRuntime})
		if _, ok := filter(program.initial, tea.QuitMsg{}).(tea.InterruptMsg); !ok {
			t.Fatal("programExitFilter did not escalate unverified setup cleanup to InterruptMsg")
		}
	})
}

func TestRuntimeDoubleCleanupShortCircuitsAfterUnverifiedJoin(t *testing.T) {
	t.Run("clipboardOwner", func(t *testing.T) {
		owner := &clipboardOwner{}
		started := make(chan struct{})
		release := make(chan struct{})
		defer close(release)
		cmd := owner.start(clipboardURL, 1, func(context.Context, string) error {
			close(started)
			<-release
			return nil
		}, false, func() ([]byte, error) {
			return []byte("https://example.invalid/auth"), nil
		})
		go cmd()
		<-started
		if owner.closeAndJoin(time.Millisecond) {
			t.Fatal("first closeAndJoin reported verified on blocked writer")
		}
		start := time.Now()
		if owner.closeAndJoin(time.Second) {
			t.Fatal("second closeAndJoin reported verified while still blocked")
		}
		if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
			t.Fatalf("second closeAndJoin waited full timeout: %s", elapsed)
		}
	})

	t.Run("queryRuntime", func(t *testing.T) {
		rt := newQueryRuntime()
		never := make(chan struct{})
		rt.own(1, func() {}, never)
		if rt.cancelAndJoin(time.Millisecond) {
			t.Fatal("first cancelAndJoin reported verified on open query")
		}
		start := time.Now()
		if rt.cancelAndJoin(time.Second) {
			t.Fatal("second cancelAndJoin reported verified on open query")
		}
		if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
			t.Fatalf("second query cancelAndJoin waited full timeout: %s", elapsed)
		}
	})

	t.Run("apiKeyMutationRuntime", func(t *testing.T) {
		rt := newAPIKeyMutationRuntime()
		never := make(chan struct{})
		rt.startMutation(func() {}, never)
		rt.cancelAndJoin(time.Millisecond)
		if !rt.isJoinUnverified() {
			t.Fatal("first mutation cancelAndJoin did not mark unverified")
		}
		start := time.Now()
		rt.cancelAndJoin(time.Second)
		if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
			t.Fatalf("second mutation cancelAndJoin waited full timeout: %s", elapsed)
		}
		if !rt.isJoinUnverified() {
			t.Fatal("second mutation cancelAndJoin cleared unverified status")
		}
	})

	t.Run("actionRuntime", func(t *testing.T) {
		rt := newActionRuntime()
		never := make(chan struct{})
		rt.own(func() {}, never)
		if rt.cancelAndJoin(time.Millisecond) {
			t.Fatal("first action cancelAndJoin reported verified")
		}
		start := time.Now()
		if rt.cancelAndJoin(time.Second) {
			t.Fatal("second action cancelAndJoin reported verified")
		}
		if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
			t.Fatalf("second action cancelAndJoin waited full timeout: %s", elapsed)
		}
	})

	t.Run("setupRuntime", func(t *testing.T) {
		rt := newSetupRuntime()
		sess := newBlockingProgramSetupSession(true)
		rt.ownSession(sess)
		if rt.cancelAndJoin(time.Millisecond) {
			t.Fatal("first setup cancelAndJoin reported verified on stubborn session")
		}
		start := time.Now()
		if rt.cancelAndJoin(time.Second) {
			t.Fatal("second setup cancelAndJoin reported verified on stubborn session")
		}
		if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
			t.Fatalf("second setup cancelAndJoin waited full timeout: %s", elapsed)
		}
	})
}

func TestProgramClassifiesBulkCleanupUnverifiedOnTimeoutAndUnverifiedResult(t *testing.T) {
	t.Run("unverified_cleanup_result_on_SIGTERM", func(t *testing.T) {
		input, writer := io.Pipe()
		defer input.Close()
		defer writer.Close()
		var output synchronizedBuffer
		started := make(chan struct{})
		header := testHeaderDependencies()
		header.Models = &headerModelsStub{}
		header.BulkActions = &headerBulkActionsStub{
			result: BulkActionResult{
				Outcome:         BulkActionUnavailable,
				CleanupVerified: false,
			},
			onExecute: func(ctx context.Context, _ BulkActionKind) {
				close(started)
				<-ctx.Done()
			},
		}
		program, err := newProgram(
			input,
			&output,
			header,
			tea.WithWindowSize(80, 24),
		)
		if err != nil {
			t.Fatal(err)
		}
		result := make(chan programResult, 1)
		go func() {
			final, runErr := program.Run()
			result <- programResult{model: final, err: runErr}
		}()
		openAndConfirmProgramModelsRefresh(t, program, &output)
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("bulk action did not start")
		}
		program.Send(tea.Quit())
		completed := awaitProgramResult(t, result)
		if !errors.Is(completed.err, errBulkCleanupUnverified) {
			t.Fatalf("Run error = %v, want %v", completed.err, errBulkCleanupUnverified)
		}
		filter := programExitFilter(programCleanupTargets{bulkRuntime: program.initial.bulkAction.runtime})
		if _, ok := filter(program.initial, tea.QuitMsg{}).(tea.InterruptMsg); !ok {
			t.Fatal("programExitFilter did not escalate unverified bulk cleanup to InterruptMsg")
		}
	})

	t.Run("join_timeout_marks_unverified", func(t *testing.T) {
		program, err := NewProgram(strings.NewReader("q"), &synchronizedBuffer{}, testHeaderDependencies())
		if err != nil {
			t.Fatal(err)
		}
		never := newBulkActionCompletion()
		_, cancel := context.WithCancel(context.Background())
		defer cancel()
		program.initial.bulkAction.runtime.own(1, cancel, never)
		if program.initial.bulkAction.runtime.cancelAndJoin(time.Millisecond) {
			t.Fatal("bulk cancelAndJoin reported verified on open completion")
		}
		if !program.initial.bulkAction.runtime.isJoinUnverified() {
			t.Fatal("bulk cancelAndJoin timeout did not mark joinUnverified")
		}
		filter := programExitFilter(programCleanupTargets{bulkRuntime: program.initial.bulkAction.runtime})
		if _, ok := filter(program.initial, tea.QuitMsg{}).(tea.InterruptMsg); !ok {
			t.Fatal("programExitFilter did not escalate timed-out bulk cleanup to InterruptMsg")
		}
		_, runErr := program.Run()
		if !errors.Is(runErr, errBulkCleanupUnverified) {
			t.Fatalf("Run error = %v, want %v", runErr, errBulkCleanupUnverified)
		}
	})
}

func TestProgramKillDropsQueuedSubmitAndZeroesInput(t *testing.T) {
	session := newBlockingProgramSetupSession(false)
	m := modelAtSize(80, 24)
	m.setupFlow = setupFlowInput
	m.setupSession = session
	m.setupInputMaximum = 64
	m.setupRuntime.ownSession(session)
	for _, ch := range "SENTINEL_QUEUED_SUBMIT_CODE" {
		m = updateModel(t, m, keyText(string(ch)))
	}
	backing := m.setupInput

	updated, submitCmd := m.Update(keyCode(tea.KeyEnter))
	m = updated.(model)
	if submitCmd == nil || m.setupInput != nil {
		t.Fatal("Enter did not stage submit command")
	}

	program, err := newProgramWithModel(strings.NewReader(""), io.Discard, m.header, m)
	if err != nil {
		t.Fatal(err)
	}
	program.Kill()
	if !bytes.Equal(backing, make([]byte, len(backing))) {
		t.Fatalf("Kill before queued submit ran did not zero staged buffer: %q", string(backing))
	}
	if msg := submitCmd(); msg != nil {
		t.Fatalf("dropped submit command returned %#v after Kill", msg)
	}
}

func TestQuitAfterActionTimeoutMarksUnverifiedAndAvoidsDoubleWait(t *testing.T) {
	rt := newActionRuntime()
	never := make(chan struct{})
	rt.own(func() {}, never)
	done, owned := rt.cancelActiveAndDone()
	if !owned || done == nil {
		t.Fatalf("cancelActiveAndDone = owned=%t done=%v", owned, done != nil)
	}
	quitMsg := quitAfterAction(done, time.Millisecond, rt.markJoinUnverified)()
	if _, ok := quitMsg.(tea.QuitMsg); !ok {
		t.Fatalf("quitAfterAction returned %T, want tea.QuitMsg", quitMsg)
	}
	if !rt.isJoinUnverified() {
		t.Fatal("quitAfterAction timeout did not mark actionRuntime joinUnverified")
	}
	start := time.Now()
	if rt.cancelAndJoin(time.Second) {
		t.Fatal("cancelAndJoin reported verified after quitAfterAction timeout")
	}
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Fatalf("program cleanup waited a second timeout after quitAfterAction timeout: %s", elapsed)
	}
}

func TestUnstartedActionCommandCancelledBeforeStartAvoidsFalseCleanupError(t *testing.T) {
	for _, kind := range []string{"account", "platform", "service"} {
		t.Run(kind, func(t *testing.T) {
			m := modelAtSize(80, 24)
			var (
				called atomic.Int32
				cmd    tea.Cmd
				done   <-chan struct{}
			)
			switch kind {
			case "account":
				exec := &blockingAccountActionExecutorHook{
					onExecute: func(context.Context) AccountActionOutcome {
						called.Add(1)
						return AccountActionSucceeded
					},
				}
				cmd, _, done = startAccountActionWithRuntime(exec, AccountActionEnable, "account-1", 5*time.Second, m.actionRuntime)
			case "platform":
				cmd, _, done = startPlatformCommandWithRuntime(
					5*time.Second,
					m.actionRuntime,
					func() tea.Msg { return platformApplyMessage{outcome: PlatformActionUnavailable} },
					func(context.Context) tea.Msg {
						called.Add(1)
						return platformApplyMessage{outcome: PlatformActionChanged}
					},
				)
			case "service":
				exec := &blockingServiceActionExecutorHook{
					onExecute: func(context.Context) ServiceActionOutcome {
						called.Add(1)
						return ServiceActionStarted
					},
				}
				cmd, _, done = startServiceActionWithRuntime(exec, ServiceActionStart, 5*time.Second, m.actionRuntime)
			}

			program, err := newProgramWithModel(strings.NewReader(""), io.Discard, m.header, m)
			if err != nil {
				t.Fatal(err)
			}
			// Kill before Bubble Tea ever runs cmd.
			program.Kill()
			if m.actionRuntime.isJoinUnverified() {
				t.Fatal("unstarted action command produced false joinUnverified on Kill")
			}
			if _, runErr := program.Run(); !errors.Is(runErr, tea.ErrProgramKilled) {
				t.Fatalf("Run error = %v, want ErrProgramKilled (not errActionCleanupUnverified)", runErr)
			}

			// Executing the dropped command afterward must exit cleanly without invoking executor.
			if msg := cmd(); msg != nil {
				t.Fatalf("dropped action command returned %#v after Kill", msg)
			}
			select {
			case <-done:
			default:
				t.Fatal("dropped action command did not close done")
			}
			if called.Load() != 0 {
				t.Fatalf("dropped action command invoked executor %d times", called.Load())
			}
		})
	}
}

func TestActionRuntimeCancelAndJoinMultipleOpenDoesNotHangWhenFirstClosesAtDeadline(t *testing.T) {
	for range 10 {
		rt := newActionRuntime()
		done1 := make(chan struct{})
		done2 := make(chan struct{})
		rt.own(func() {}, done1)
		rt.own(func() {}, done2)

		time.AfterFunc(2*time.Millisecond, func() { close(done1) })

		finished := make(chan bool, 1)
		start := time.Now()
		go func() {
			finished <- rt.cancelAndJoin(2 * time.Millisecond)
		}()

		select {
		case verified := <-finished:
			if verified || !rt.isJoinUnverified() {
				t.Fatalf("multi-open cancelAndJoin = verified=%t unverified=%t, want false/true", verified, rt.isJoinUnverified())
			}
			if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
				t.Fatalf("multi-open cancelAndJoin took %s", elapsed)
			}
		case <-time.After(time.Second):
			t.Fatal("actionRuntime.cancelAndJoin hung waiting on second open action after deadline expired")
		}
	}
}

func TestProgramCtrlCBulkUnverifiedCleanupReturnsErrBulkCleanupUnverified(t *testing.T) {
	input, writer := io.Pipe()
	defer input.Close()
	defer writer.Close()
	var output synchronizedBuffer
	started := make(chan struct{})
	header := testHeaderDependencies()
	header.Models = &headerModelsStub{}
	header.BulkActions = &headerBulkActionsStub{
		result: BulkActionResult{
			Outcome:         BulkActionUnavailable,
			CleanupVerified: false,
		},
		onExecute: func(ctx context.Context, _ BulkActionKind) {
			close(started)
			<-ctx.Done()
		},
	}
	program, err := newProgram(
		input,
		&output,
		header,
		tea.WithWindowSize(80, 24),
	)
	if err != nil {
		t.Fatal(err)
	}
	result := make(chan programResult, 1)
	go func() {
		final, runErr := program.Run()
		result <- programResult{model: final, err: runErr}
	}()
	openAndConfirmProgramModelsRefresh(t, program, &output)
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("bulk action did not start")
	}

	// ctrl+c finishes via slot.finish(CleanupVerified=false) with quitAfterJoin=true
	// before programExitFilter runs on tea.Quit.
	program.Send(tea.KeyPressMsg(tea.Key{Code: 'c', Mod: tea.ModCtrl}))
	completed := awaitProgramResult(t, result)
	if !errors.Is(completed.err, errBulkCleanupUnverified) {
		t.Fatalf("ctrl+c unverified bulk cleanup error = %v, want %v", completed.err, errBulkCleanupUnverified)
	}
}

func TestProgramKillWhileRunningImmediatelyZeroesStagedSubmitInput(t *testing.T) {
	input, writer := io.Pipe()
	defer input.Close()
	defer writer.Close()
	var output synchronizedBuffer

	program, err := newProgram(
		input,
		&output,
		testHeaderDependencies(),
		tea.WithWindowSize(80, 24),
	)
	if err != nil {
		t.Fatal(err)
	}
	result := make(chan programResult, 1)
	go func() {
		final, runErr := program.Run()
		result <- programResult{model: final, err: runErr}
	}()
	waitForProgramOutput(t, &output, enterAltScreen)

	staged := []byte("SENTINEL_RUNNING_KILL_STAGED_SECRET")
	token, ok := program.initial.setupRuntime.stageSubmitInput(staged)
	if !ok || token == 0 {
		t.Fatal("stageSubmitInput failed")
	}

	// Kill on running program invokes cancelActive() synchronously before Run unwinds.
	program.Kill()
	if !bytes.Equal(staged, make([]byte, len(staged))) {
		t.Fatalf("Kill on running program did not immediately zero pendingSubmit: %q", string(staged))
	}
	if claimed := program.initial.setupRuntime.claimSubmitInput(token); claimed != nil {
		t.Fatalf("claimSubmitInput returned %q after Kill on running program", string(claimed))
	}

	completed := awaitProgramResult(t, result)
	if !errors.Is(completed.err, tea.ErrProgramKilled) {
		t.Fatalf("Run error = %v, want ErrProgramKilled", completed.err)
	}
}
