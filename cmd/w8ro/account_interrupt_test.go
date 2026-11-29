package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/providers"
)

// interruptingCompositionInteraction mirrors the production terminal
// interaction for the observable contract without a real terminal: the
// presented authorization URL is written to the presentation writer and the
// input read blocks until the context is cancelled.
type interruptingCompositionInteraction struct {
	output    io.Writer
	presented chan struct{}
	blocked   chan struct{}
}

func (interaction *interruptingCompositionInteraction) Present(
	ctx context.Context,
	presentation app.SetupPresentation,
) error {
	if interaction.output != nil {
		if _, err := io.WriteString(interaction.output, presentation.Text()+"\n"); err != nil {
			return err
		}
	}
	if interaction.presented != nil {
		close(interaction.presented)
	}
	return ctx.Err()
}

func (interaction *interruptingCompositionInteraction) ReadInput(
	ctx context.Context,
	_ app.SetupInputRequest,
) ([]byte, error) {
	if interaction.blocked != nil {
		close(interaction.blocked)
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func setupInputRequest(t *testing.T, mode app.SetupInputMode) app.SetupInputRequest {
	t.Helper()
	prompt, err := app.NewSetupPresentation("Safe prompt")
	if err != nil {
		t.Fatal(err)
	}
	request, err := app.NewSetupInputRequest(prompt, 32, mode)
	if err != nil {
		t.Fatal(err)
	}
	return request
}

func TestTerminalSetupInteractionInterruptsBlockedPollableRead(t *testing.T) {
	request := setupInputRequest(t, app.SetupInputNoEcho)
	for _, test := range []struct {
		name    string
		context func() (context.Context, context.CancelFunc)
	}{
		{
			name: "deadline",
			context: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), 100*time.Millisecond)
			},
		},
		{
			name: "cancel",
			context: func() (context.Context, context.CancelFunc) {
				return context.WithCancel(context.Background())
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			reader, writer, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			defer writer.Close()
			echo := &terminalEchoFake{}
			interaction := &terminalSetupInteraction{
				input: reader, output: io.Discard, echo: echo,
				poll: pollInputDescriptor,
			}
			ctx, cancel := test.context()
			defer cancel()
			if test.name == "cancel" {
				entered := make(chan struct{})
				interaction.poll = func(fd int) (inputPollEvent, error) {
					select {
					case <-entered:
					default:
						close(entered)
					}
					return pollInputDescriptor(fd)
				}
				done := make(chan struct{})
				go func() {
					defer close(done)
					select {
					case <-entered:
						cancel()
					case <-ctx.Done():
					}
				}()
				defer func() {
					cancel()
					<-done
				}()
			}
			started := time.Now()
			input, err := interaction.ReadInput(ctx, request)
			if err == nil || err.Error() != codeAccountUnavailable || input != nil {
				t.Fatalf("interrupted pollable read = %q/%v", input, err)
			}
			if echo.disableCalls != 1 || echo.restoreCalls != 1 {
				t.Fatalf(
					"restore ownership = disable:%d restore:%d",
					echo.disableCalls,
					echo.restoreCalls,
				)
			}
			if elapsed := time.Since(started); elapsed > 5*time.Second {
				t.Fatalf("interrupted read took %v", elapsed)
			}
		})
	}
}

func TestTerminalSetupInteractionReadsAvailablePollableInput(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer writer.Close()
	if _, err := io.WriteString(writer, "raw-code\n"); err != nil {
		t.Fatal(err)
	}
	request := setupInputRequest(t, app.SetupInputNoEcho)
	echo := &terminalEchoFake{}
	var output bytes.Buffer
	interaction := &terminalSetupInteraction{
		input: reader, output: &output, echo: echo,
		poll: pollInputDescriptor,
	}
	input, err := interaction.ReadInput(context.Background(), request)
	if err != nil || string(input) != "raw-code" || output.String() != "Safe prompt\n" ||
		echo.restoreCalls != 1 {
		t.Fatalf(
			"pollable read = %q/%v/%q/%d",
			input,
			err,
			output.String(),
			echo.restoreCalls,
		)
	}
	clear(input)
}

// echoOrderRecording writes a marker into the shared recorder when echo is
// disabled or restored, so the prompt/echo ordering and the restore count are
// observable.
type echoOrderRecording struct {
	recorder *[]string
	output   *bytes.Buffer
	restored bool
}

func (echo *echoOrderRecording) DisableEcho() (func() error, error) {
	*echo.recorder = append(
		*echo.recorder,
		"disable:"+echo.output.String(),
	)
	return func() error {
		echo.restored = true
		*echo.recorder = append(*echo.recorder, "restore")
		return nil
	}, nil
}

func TestTerminalSetupInteractionNoEchoOwnsTerminalBeforePrompt(t *testing.T) {
	request := setupInputRequest(t, app.SetupInputNoEcho)
	for _, test := range []struct {
		name  string
		input string
	}{
		{name: "success", input: "raw-code\n"},
		{name: "oversize", input: "1234567890123456789012345678901234567890\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var recorder []string
			var output bytes.Buffer
			echo := &echoOrderRecording{recorder: &recorder, output: &output}
			interaction := &terminalSetupInteraction{
				input: strings.NewReader(test.input), output: &output, echo: echo,
			}
			_, _ = interaction.ReadInput(context.Background(), request)
			if len(recorder) != 2 || recorder[0] != "disable:" ||
				recorder[1] != "restore" {
				t.Fatalf("echo ordering = %q", recorder)
			}
			if !echo.restored {
				t.Fatal("echo was not restored")
			}
			if !strings.Contains(output.String(), "Safe prompt") {
				t.Fatalf("prompt missing after echo ownership: %q", output.String())
			}
		})
	}
}

func TestTerminalSetupInteractionRestoresOnceOnEveryPath(t *testing.T) {
	request := setupInputRequest(t, app.SetupInputNoEcho)
	tests := []struct {
		name      string
		input     io.Reader
		poll      inputPollFunc
		context   func() (context.Context, context.CancelFunc)
		wantError bool
	}{
		{
			name:  "success",
			input: strings.NewReader("raw-code\n"),
		},
		{
			name:      "oversize",
			input:     strings.NewReader("1234567890123456789012345678901234567890\n"),
			wantError: true,
		},
		{
			name:      "read failure",
			input:     strings.NewReader(""),
			wantError: true,
		},
		{
			name:      "cancelled while waiting",
			input:     strings.NewReader(""),
			wantError: true,
			poll:      func(int) (inputPollEvent, error) { return inputPollTimeout, nil },
			context: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), 50*time.Millisecond)
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			echo := &terminalEchoFake{}
			interaction := &terminalSetupInteraction{
				input: test.input, output: io.Discard, echo: echo,
				poll: test.poll,
			}
			ctx := context.Background()
			if test.context != nil {
				var cancel context.CancelFunc
				ctx, cancel = test.context()
				defer cancel()
			}
			input, err := interaction.ReadInput(ctx, request)
			if test.wantError {
				if err == nil || err.Error() != codeAccountUnavailable || input != nil {
					t.Fatalf("error path = %q/%v", input, err)
				}
			} else if err != nil {
				t.Fatalf("success path = %v", err)
			}
			if echo.disableCalls != 1 || echo.restoreCalls != 1 {
				t.Fatalf(
					"restore ownership = disable:%d restore:%d",
					echo.disableCalls,
					echo.restoreCalls,
				)
			}
		})
	}
}

// TestTerminalSetupInteractionSkipsEchoForPreCancelledContext pins the
// boundary: an already cancelled context never takes terminal ownership, so
// there is nothing to restore.
func TestTerminalSetupInteractionSkipsEchoForPreCancelledContext(t *testing.T) {
	request := setupInputRequest(t, app.SetupInputNoEcho)
	echo := &terminalEchoFake{}
	interaction := &terminalSetupInteraction{
		input: strings.NewReader("raw-code\n"), output: io.Discard, echo: echo,
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	input, err := interaction.ReadInput(ctx, request)
	if err == nil || err.Error() != codeAccountUnavailable || input != nil {
		t.Fatalf("pre-cancelled read = %q/%v", input, err)
	}
	if echo.disableCalls != 0 || echo.restoreCalls != 0 {
		t.Fatalf(
			"pre-cancelled echo ownership = disable:%d restore:%d",
			echo.disableCalls,
			echo.restoreCalls,
		)
	}
}

func TestWaitForInputEventMatrix(t *testing.T) {
	tests := []struct {
		name    string
		events  []inputPollEvent
		pollErr error
		context func() (context.Context, context.CancelFunc)
		wantErr bool
	}{
		{name: "readable", events: []inputPollEvent{inputPollReadable}},
		{
			name:   "timeout then readable",
			events: []inputPollEvent{inputPollTimeout, inputPollReadable},
		},
		{
			name:   "interrupted then readable",
			events: []inputPollEvent{inputPollInterrupted, inputPollReadable},
		},
		{
			name:    "hangup fails closed",
			events:  []inputPollEvent{inputPollFailure},
			wantErr: true,
		},
		{
			name:    "poll failure fails closed",
			pollErr: errors.New("poll failed"),
			wantErr: true,
		},
		{
			name:   "timeout until deadline",
			events: []inputPollEvent{inputPollTimeout},
			context: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), 50*time.Millisecond)
			},
			wantErr: true,
		},
		{
			name:   "immediate cancellation",
			events: []inputPollEvent{inputPollTimeout},
			context: func() (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx, func() {}
			},
			wantErr: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			poll := func(int) (inputPollEvent, error) {
				if test.pollErr != nil {
					return inputPollFailure, test.pollErr
				}
				event := inputPollTimeout
				if calls < len(test.events) {
					event = test.events[calls]
				}
				calls++
				return event, nil
			}
			ctx := context.Background()
			if test.context != nil {
				var cancel context.CancelFunc
				ctx, cancel = test.context()
				defer cancel()
			}
			err := waitForInput(ctx, 0, poll)
			if test.wantErr != (err != nil) {
				t.Fatalf("waitForInput = %v, wantErr=%v", err, test.wantErr)
			}
		})
	}

	if err := waitForInput(context.Background(), 0, nil); err == nil {
		t.Fatal("nil poll func must fail closed")
	}
}

func TestReadInputPartialInputThenFailureFailsClosed(t *testing.T) {
	request := setupInputRequest(t, app.SetupInputNoEcho)
	tests := []struct {
		name   string
		events []inputPollEvent
	}{
		{
			name:   "hangup after partial input",
			events: []inputPollEvent{inputPollReadable, inputPollFailure},
		},
		{
			name:   "hangup immediately",
			events: []inputPollEvent{inputPollFailure},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			poll := func(int) (inputPollEvent, error) {
				event := test.events[len(test.events)-1]
				if calls < len(test.events) {
					event = test.events[calls]
				}
				calls++
				return event, nil
			}
			echo := &terminalEchoFake{}
			var output bytes.Buffer
			interaction := &terminalSetupInteraction{
				input: strings.NewReader("partial"), output: &output, echo: echo,
				poll: poll,
			}
			input, err := interaction.ReadInput(context.Background(), request)
			if err == nil || err.Error() != codeAccountUnavailable || input != nil {
				t.Fatalf("partial input with descriptor failure = %q/%v", input, err)
			}
			if echo.restoreCalls != 1 {
				t.Fatalf("restore calls = %d", echo.restoreCalls)
			}
		})
	}
}

// partialEOForNewlineLessInput proves a stream that ends without the newline
// terminator never becomes successful authorization input.
func TestReadInputEOFWithoutTerminatorFailsClosed(t *testing.T) {
	request := setupInputRequest(t, app.SetupInputNoEcho)
	echo := &terminalEchoFake{}
	interaction := &terminalSetupInteraction{
		input: strings.NewReader("partial-code"), output: io.Discard, echo: echo,
	}
	input, err := interaction.ReadInput(context.Background(), request)
	if err == nil || err.Error() != codeAccountUnavailable || input != nil {
		t.Fatalf("EOF without terminator = %q/%v", input, err)
	}
	if echo.restoreCalls != 1 {
		t.Fatalf("restore calls = %d", echo.restoreCalls)
	}
}

func TestTerminalSetupInteractionRejectsNonTTYInputAtConstruction(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer writer.Close()
	var output bytes.Buffer
	interaction, err := newTerminalSetupInteraction(reader, &output)
	if err == nil || err.Error() != codeAccountUnavailable || interaction != nil {
		t.Fatalf("non-TTY interaction = %v/%v", interaction, err)
	}
	if output.Len() != 0 {
		t.Fatalf("non-TTY construction wrote %q", output.String())
	}
}

func TestProductionAccountComposeRejectsNonTTYBeforeComposition(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer writer.Close()
	var presentation bytes.Buffer
	service, cleanup, err := (productionAccountComposer{}).Compose(
		context.Background(),
		accountInvocation{action: accountActionReauthenticate},
		reader,
		&presentation,
	)
	if cleanup != nil {
		cleanup()
	}
	if err == nil || err.Error() != codeAccountUnavailable || service != nil {
		t.Fatalf("non-TTY compose = %v/%v", service, err)
	}
	if presentation.Len() != 0 {
		t.Fatalf("non-TTY compose presented %q", presentation.String())
	}
	if _, statErr := os.Lstat(home + "/.w8ro"); statErr == nil {
		t.Fatal("non-TTY compose created durable state")
	}
}

// compositionStepCounters records which interactive composition steps ran, so
// the non-TTY guard order is proven directly instead of inferred from an
// unbound build that stops at the profile stage anyway.
type compositionStepCounters struct {
	steps  accountCompositionSteps
	counts map[string]int
}

func newCompositionStepCounters() *compositionStepCounters {
	counters := &compositionStepCounters{counts: map[string]int{}}
	step := func(name string) {
		counters.counts[name]++
	}
	counters.steps = accountCompositionSteps{
		inputIsTerminal: func(input io.Reader) bool {
			step("inputIsTerminal")
			_, ok := input.(*terminalSentinelInput)
			return ok
		},
		resolveProfiles: func() (*providers.BoundProfiles, bool) {
			step("resolveProfiles")
			return nil, false
		},
		buildInteraction: func(io.Reader, io.Writer) (*terminalSetupInteraction, error) {
			step("buildInteraction")
			return nil, errors.New("unexpected interaction build")
		},
		composeService: func(
			context.Context,
			string,
			*providers.BoundProfiles,
			app.SetupInteraction,
		) (accountCommandService, accountServiceCleanup, error) {
			step("composeService")
			return nil, nil, errors.New("unexpected service composition")
		},
	}
	return counters
}

// terminalSentinelInput stands in for a terminal input in the ordering test.
type terminalSentinelInput struct{}

func (terminalSentinelInput) Read([]byte) (int, error) { return 0, io.EOF }

func TestInteractiveAccountCompositionGuardPrecedesEveryStep(t *testing.T) {
	counters := newCompositionStepCounters()
	var presentation bytes.Buffer
	_, _, err := composeInteractiveAccountService(
		counters.steps,
		context.Background(),
		true,
		strings.NewReader(""),
		&presentation,
	)
	if err == nil || err.Error() != codeAccountUnavailable {
		t.Fatalf("non-TTY compose error = %v", err)
	}
	for name, count := range counters.counts {
		if count != 1 && name == "inputIsTerminal" {
			t.Fatalf("terminal check count = %d", count)
		}
		if count != 0 && name != "inputIsTerminal" {
			t.Fatalf(
				"non-TTY composition reached %s %d times",
				name,
				count,
			)
		}
	}
	if presentation.Len() != 0 {
		t.Fatalf("non-TTY composition presented %q", presentation.String())
	}

	// With a terminal input the same steps run in order, proving the guard is
	// what gates them and not an unrelated early failure.
	terminal := newCompositionStepCounters()
	_, _, err = composeInteractiveAccountService(
		terminal.steps,
		context.Background(),
		true,
		&terminalSentinelInput{},
		&presentation,
	)
	if err == nil || err.Error() != codeAccountUnavailable {
		t.Fatalf("terminal compose error = %v", err)
	}
	if terminal.counts["inputIsTerminal"] != 1 ||
		terminal.counts["resolveProfiles"] != 1 {
		t.Fatalf("terminal composition counts = %v", terminal.counts)
	}
	if terminal.counts["composeService"] != 0 {
		t.Fatalf("terminal composition skipped the profile gate: %v", terminal.counts)
	}
}

// TestClassifyPollDescriptorRawFlags pins the raw poll flag conversions: a
// hangup, error or invalid descriptor is never readable input, even when
// POLLIN is reported together with the error event.
func TestClassifyPollDescriptorRawFlags(t *testing.T) {
	tests := []struct {
		name    string
		result  pollDescriptorResult
		want    inputPollEvent
		wantErr bool
	}{
		{
			name:   "POLLIN",
			result: pollDescriptorResult{count: 1, revents: unix.POLLIN},
			want:   inputPollReadable,
		},
		{
			name:   "POLLHUP",
			result: pollDescriptorResult{count: 1, revents: unix.POLLHUP},
			want:   inputPollFailure,
		},
		{
			name:   "POLLERR",
			result: pollDescriptorResult{count: 1, revents: unix.POLLERR},
			want:   inputPollFailure,
		},
		{
			name:   "POLLNVAL",
			result: pollDescriptorResult{count: 1, revents: unix.POLLNVAL},
			want:   inputPollFailure,
		},
		{
			name:   "POLLIN with POLLHUP",
			result: pollDescriptorResult{count: 1, revents: unix.POLLIN | unix.POLLHUP},
			want:   inputPollFailure,
		},
		{
			name:   "POLLIN with POLLERR",
			result: pollDescriptorResult{count: 1, revents: unix.POLLIN | unix.POLLERR},
			want:   inputPollFailure,
		},
		{
			name:   "timeout",
			result: pollDescriptorResult{},
			want:   inputPollTimeout,
		},
		{
			name:   "EINTR",
			result: pollDescriptorResult{err: unix.EINTR},
			want:   inputPollInterrupted,
		},
		{
			name:    "EBADF",
			result:  pollDescriptorResult{err: unix.EBADF},
			want:    inputPollFailure,
			wantErr: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			event, err := classifyPollDescriptor(test.result)
			if event != test.want {
				t.Fatalf("event = %d, want %d", event, test.want)
			}
			if test.wantErr != (err != nil) {
				t.Fatalf("err = %v, wantErr = %v", err, test.wantErr)
			}
		})
	}
}

// retryRealInputPoll mirrors the caller's EINTR retry without hiding errors or
// other events. The attempt limit is only a guard against an interrupted fixture.
func retryRealInputPoll(t *testing.T, poll func() (inputPollEvent, error)) (inputPollEvent, error) {
	t.Helper()
	const maxAttempts = 32
	for attempt := 1; ; attempt++ {
		event, err := poll()
		if event != inputPollInterrupted || err != nil {
			return event, err
		}
		if attempt == maxAttempts {
			t.Fatalf("real input poll interrupted on all %d attempts", maxAttempts)
		}
	}
}

func retryRealPollDescriptor(t *testing.T, fd int) pollDescriptorResult {
	t.Helper()
	var raw pollDescriptorResult
	retryRealInputPoll(t, func() (inputPollEvent, error) {
		raw = pollDescriptor(fd)
		return classifyPollDescriptor(raw)
	})
	return raw
}

// TestPollInputDescriptorRawFlagsFromRealDescriptors drives the real poll
// syscall against descriptors that produce the raw flag combinations.
func TestPollInputDescriptorRawFlagsFromRealDescriptors(t *testing.T) {
	t.Run("POLLIN", func(t *testing.T) {
		reader, writer, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer reader.Close()
		defer writer.Close()
		if _, err := io.WriteString(writer, "x"); err != nil {
			t.Fatal(err)
		}
		event, err := retryRealInputPoll(t, func() (inputPollEvent, error) {
			return pollInputDescriptor(int(reader.Fd()))
		})
		if err != nil || event != inputPollReadable {
			t.Fatalf("POLLIN event = %d/%v", event, err)
		}
	})

	t.Run("POLLHUP without data", func(t *testing.T) {
		reader, writer, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer reader.Close()
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		event, err := retryRealInputPoll(t, func() (inputPollEvent, error) {
			return pollInputDescriptor(int(reader.Fd()))
		})
		if err != nil || event != inputPollFailure {
			t.Fatalf("POLLHUP event = %d/%v", event, err)
		}
	})

	t.Run("POLLIN with POLLHUP", func(t *testing.T) {
		reader, writer, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer reader.Close()
		if _, err := io.WriteString(writer, "partial"); err != nil {
			t.Fatal(err)
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		raw := retryRealPollDescriptor(t, int(reader.Fd()))
		if raw.count == 0 ||
			raw.revents&unix.POLLIN == 0 ||
			raw.revents&unix.POLLHUP == 0 {
			t.Fatalf("raw revents = %#x (count %d)", raw.revents, raw.count)
		}
		event, err := classifyPollDescriptor(raw)
		if err != nil || event != inputPollFailure {
			t.Fatalf("POLLIN|POLLHUP event = %d/%v", event, err)
		}
	})

	t.Run("POLLNVAL", func(t *testing.T) {
		reader, writer, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer writer.Close()
		fd := int(reader.Fd())
		if err := reader.Close(); err != nil {
			t.Fatal(err)
		}
		raw := retryRealPollDescriptor(t, fd)
		if raw.count == 0 || raw.revents&unix.POLLNVAL == 0 {
			t.Fatalf("raw revents = %#x (count %d)", raw.revents, raw.count)
		}
		event, err := classifyPollDescriptor(raw)
		if err != nil || event != inputPollFailure {
			t.Fatalf("POLLNVAL event = %d/%v", event, err)
		}
	})

	t.Run("descriptor error class", func(t *testing.T) {
		// The exact flag for a closed peer is platform dependent (POLLERR on
		// Linux, POLLHUP on Darwin), so the assertion pins the error class.
		reader, writer, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer writer.Close()
		fd := int(writer.Fd())
		if err := reader.Close(); err != nil {
			t.Fatal(err)
		}
		raw := retryRealPollDescriptor(t, fd)
		if raw.count == 0 ||
			raw.revents&(unix.POLLERR|unix.POLLHUP|unix.POLLNVAL) == 0 {
			t.Fatalf("raw revents = %#x (count %d)", raw.revents, raw.count)
		}
		event, err := classifyPollDescriptor(raw)
		if err != nil || event != inputPollFailure {
			t.Fatalf("descriptor error event = %d/%v", event, err)
		}
	})
}

// TestReadInputRealDescriptorHangupAfterPartialInputFailsClosed proves the
// raw POLLIN|POLLHUP combination cannot become successful authorization
// input: the partial buffer is cleared and the error is exact.
func TestReadInputRealDescriptorHangupAfterPartialInputFailsClosed(t *testing.T) {
	request := setupInputRequest(t, app.SetupInputNoEcho)
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if _, err := io.WriteString(writer, "partial-code"); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	echo := &terminalEchoFake{}
	interaction := &terminalSetupInteraction{
		input: reader, output: io.Discard, echo: echo,
		poll: pollInputDescriptor,
	}
	input, err := interaction.ReadInput(context.Background(), request)
	if err == nil || err.Error() != codeAccountUnavailable || input != nil {
		t.Fatalf("hangup after partial input = %q/%v", input, err)
	}
	if echo.disableCalls != 1 || echo.restoreCalls != 1 {
		t.Fatalf(
			"restore ownership = disable:%d restore:%d",
			echo.disableCalls,
			echo.restoreCalls,
		)
	}
}

func TestAccountCommandContextBoundsInteractiveInvocations(t *testing.T) {
	interactive, releaseInteractive := accountCommandContext(true, 5*time.Minute)
	defer releaseInteractive()
	deadline, bounded := interactive.Deadline()
	if !bounded {
		t.Fatal("interactive account context is not bounded")
	}
	remaining := time.Until(deadline)
	if remaining <= 4*time.Minute || remaining > 5*time.Minute {
		t.Fatalf("interactive account bound = %v, want five minutes", remaining)
	}
	releaseInteractive()
	if interactive.Err() == nil {
		t.Fatal("released interactive context is still live")
	}

	plain, releasePlain := accountCommandContext(false, 5*time.Minute)
	defer releasePlain()
	if _, bounded := plain.Deadline(); bounded {
		t.Fatal("non-interactive account context must stay unbounded")
	}
}

// compositionBlockingComposer blocks inside Compose until the caller context
// is done, so the interactive bound and signal cancellation are exercised on
// the composition phase itself.
type compositionBlockingComposer struct {
	entered chan struct{}
	reason  chan error
}

func (composer *compositionBlockingComposer) Compose(
	ctx context.Context,
	_ accountInvocation,
	_ io.Reader,
	_ io.Writer,
) (accountCommandService, accountServiceCleanup, error) {
	close(composer.entered)
	<-ctx.Done()
	composer.reason <- ctx.Err()
	return nil, nil, ctx.Err()
}

func TestAccountCommandCompositionTimeoutFailsClosed(t *testing.T) {
	composer := &compositionBlockingComposer{
		entered: make(chan struct{}),
		reason:  make(chan error, 1),
	}
	var stdout, stderr bytes.Buffer
	code := runAccountCommandBounded(
		[]string{"add", "google-gemini", "--kind", "personal"},
		strings.NewReader(""),
		&stdout,
		&stderr,
		composer,
		100*time.Millisecond,
	)
	if code != 1 {
		t.Fatalf("composition timeout exit = %d, want 1", code)
	}
	if !errors.Is(<-composer.reason, context.DeadlineExceeded) {
		t.Fatal("composition did not observe the interactive deadline")
	}
	if stdout.Len() != 0 {
		t.Fatalf("composition timeout stdout = %q, want empty", stdout.String())
	}
	if stderr.String() != "w8ro: "+codeAccountUnavailable+"\n" {
		t.Fatalf("composition timeout stderr = %q", stderr.String())
	}
}

func TestExecuteAccountInvocationInterruptionKeepsPresentationAndFailsClosed(t *testing.T) {
	tests := []struct {
		name    string
		context func() (context.Context, context.CancelFunc)
	}{
		{
			name: "cancellation",
			context: func() (context.Context, context.CancelFunc) {
				return context.WithCancel(context.Background())
			},
		},
		{
			name: "timeout",
			context: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), 100*time.Millisecond)
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			profiles := accountCLITestProfiles(t)
			defer profiles.Dispose()
			transport := &googleOAuthRoundTripper{}
			presented := make(chan struct{})
			var stderr bytes.Buffer
			interaction := &interruptingCompositionInteraction{
				output:    &stderr,
				presented: presented,
			}
			home := accountCLITestHome(t)
			service, cleanup, err := composeOAuthAccountService(
				context.Background(),
				home,
				profiles,
				transport,
				bytes.NewReader(bytes.Repeat([]byte{7}, 192)),
				interaction,
			)
			if err != nil {
				t.Fatal(err)
			}
			defer cleanup()

			ctx, cancel := test.context()
			defer cancel()
			if test.name == "cancellation" {
				go func() {
					<-presented
					cancel()
				}()
			}
			providerID, _ := accounts.ParseProviderID("google-gemini")
			personal, _ := accounts.ParseAccountKind("personal")
			var stdout bytes.Buffer
			code := executeAccountInvocation(
				ctx,
				accountInvocation{
					action:     accountActionAdd,
					providerID: providerID,
					kind:       personal,
				},
				service,
				&stdout,
				&stderr,
			)
			if code != 1 {
				t.Fatalf("interrupted add exit = %d, want 1", code)
			}
			if stdout.Len() != 0 {
				t.Fatalf("interrupted add stdout = %q, want empty", stdout.String())
			}
			presentation, errorLine, found := strings.Cut(stderr.String(), "\n")
			if !found || !strings.HasPrefix(presentation, "https://") {
				t.Fatalf("interrupted add stderr = %q, want kept presentation", stderr.String())
			}
			if errorLine != "w8ro: "+codeAccountUnavailable+"\n" {
				t.Fatalf("interrupted add final line = %q", errorLine)
			}
			facts, listErr := service.List(context.Background())
			if listErr != nil || len(facts) != 0 {
				t.Fatalf("interrupted add mutation = %v/%d", listErr, len(facts))
			}
			transport.mu.Lock()
			tokenCalls, userInfoCalls := transport.token, transport.userInfo
			transport.mu.Unlock()
			if tokenCalls != 0 || userInfoCalls != 0 {
				t.Fatalf(
					"interrupted add upstream calls = token:%d userinfo:%d",
					tokenCalls,
					userInfoCalls,
				)
			}
		})
	}
}
