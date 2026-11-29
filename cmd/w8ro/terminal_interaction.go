package main

import (
	"context"
	"errors"
	"io"
	"os"

	"golang.org/x/sys/unix"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/tui"
)

const inputReadPollIntervalMillis = 200

type terminalEchoController interface {
	DisableEcho() (func() error, error)
}

type fileDescriptorReader interface {
	Fd() uintptr
}

// inputPollEvent classifies one bounded descriptor poll slice.
type inputPollEvent uint8

const (
	inputPollTimeout inputPollEvent = iota
	inputPollReadable
	inputPollInterrupted
	inputPollFailure
)

// inputPollFunc observes one bounded descriptor poll slice. Tests replace the
// interaction field to drive the event matrix deterministically.
type inputPollFunc func(fd int) (inputPollEvent, error)

var errInputUnavailable = errors.New("interactive input unavailable")

type terminalSetupInteraction struct {
	input  io.Reader
	output io.Writer
	echo   terminalEchoController
	poll   inputPollFunc
}

// newTerminalSetupInteraction creates the interactive terminal interaction.
// The input must already be a terminal: a non-TTY input can never satisfy the
// bounded no-echo contract, so it fails closed before any presentation,
// profile, state or network work happens.
func newTerminalSetupInteraction(
	input io.Reader,
	output io.Writer,
) (*terminalSetupInteraction, error) {
	if input == nil || output == nil || !interactiveInputIsTerminal(input) {
		return nil, commandError(codeAccountUnavailable)
	}
	echo, err := newTerminalEchoController(input)
	if err != nil {
		return nil, commandError(codeAccountUnavailable)
	}
	return &terminalSetupInteraction{
		input:  input,
		output: output,
		echo:   echo,
		poll:   terminalInputDescriptor,
	}, nil
}

// interactiveInputIsTerminal reports whether an interactive account flow can
// own the input terminal.
func interactiveInputIsTerminal(input io.Reader) bool {
	file, ok := input.(*os.File)
	if !ok || file == nil {
		return false
	}
	return isTerminalFile(file)
}

func (interaction *terminalSetupInteraction) Present(
	ctx context.Context,
	presentation app.SetupPresentation,
) error {
	if interaction == nil || interaction.output == nil || ctx == nil ||
		presentation.Validate() != nil || ctx.Err() != nil {
		return commandError(codeAccountUnavailable)
	}
	value := presentation.Text() + "\n"
	written, err := io.WriteString(interaction.output, value)
	if err != nil || written != len(value) {
		return commandError(codeAccountUnavailable)
	}
	return nil
}

func (interaction *terminalSetupInteraction) ReadInput(
	ctx context.Context,
	request app.SetupInputRequest,
) (result []byte, err error) {
	result, _, err = interaction.readInput(ctx, request, terminalInputOptions{})
	return result, err
}

// The connection question opts in to an empty answer, an inline prompt and
// literal carriage returns. Authorization and setup input retain their defaults.
type terminalInputOptions struct {
	allowEmpty         bool
	inlinePrompt       bool
	keepCarriageReturn bool
}

func (interaction *terminalSetupInteraction) readInput(
	ctx context.Context,
	request app.SetupInputRequest,
	options terminalInputOptions,
) (result []byte, terminated bool, err error) {
	if interaction == nil || interaction.input == nil || interaction.output == nil ||
		interaction.echo == nil || ctx == nil || request.Validate() != nil || ctx.Err() != nil {
		return nil, terminated, commandError(codeAccountUnavailable)
	}
	// No-echo mode must own the terminal before the prompt is visible;
	// otherwise the typed authorization input can be echoed back in the
	// window between the prompt and the echo suppression.
	var restore func() error
	if request.Mode() == app.SetupInputNoEcho {
		restore, err = interaction.echo.DisableEcho()
		if err != nil || restore == nil {
			return nil, terminated, commandError(codeAccountUnavailable)
		}
		defer func() {
			restoreErr := restore()
			if restoreErr != nil {
				clear(result)
				result = nil
				err = commandError(codeAccountUnavailable)
			}
		}()
	}
	prompt := request.Prompt().Text()
	if !options.inlinePrompt {
		prompt += "\n"
	}
	written, writeErr := io.WriteString(interaction.output, prompt)
	if writeErr != nil || written != len(prompt) {
		return nil, terminated, commandError(codeAccountUnavailable)
	}
	maximum := int(request.MaximumBytes())
	result = make([]byte, 0, maximum)
	pollFD, pollable := pollableInput(interaction.input)
	var one [1]byte
	for {
		if ctx.Err() != nil {
			clear(result)
			return nil, terminated, commandError(codeAccountUnavailable)
		}
		if pollable {
			if err := waitForInput(ctx, pollFD, interaction.poll); err != nil {
				clear(result)
				return nil, terminated, commandError(codeAccountUnavailable)
			}
		}
		count, readErr := interaction.input.Read(one[:])
		if count == 1 {
			if one[0] == '\n' {
				terminated = true
				break
			}
			if one[0] == '\r' && !options.keepCarriageReturn {
				continue
			}
			if len(result) == maximum {
				clear(result)
				return nil, terminated, commandError(codeAccountUnavailable)
			}
			result = append(result, one[0])
		}
		if readErr != nil {
			// Any read failure — including EOF with partial input — fails
			// closed: a closed stream must never turn into a successful
			// authorization input.
			clear(result)
			return nil, terminated, commandError(codeAccountUnavailable)
		}
		if count == 0 {
			clear(result)
			return nil, terminated, commandError(codeAccountUnavailable)
		}
	}
	if len(result) == 0 && !options.allowEmpty {
		return nil, terminated, commandError(codeAccountUnavailable)
	}
	return result, terminated, nil
}

// pollableInput reports the descriptor to poll before reading. Readers
// without a descriptor keep the blocking read path.
func pollableInput(input io.Reader) (int, bool) {
	descriptor, ok := input.(fileDescriptorReader)
	if !ok || descriptor == nil {
		return 0, false
	}
	return int(descriptor.Fd()), true
}

// pollDescriptorResult is one raw bounded poll slice outcome.
type pollDescriptorResult struct {
	count   int
	revents int16
	err     error
}

// pollDescriptor runs one bounded poll slice and returns the raw result.
func pollDescriptor(fd int) pollDescriptorResult {
	descriptors := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}} //nolint:gosec // Native file descriptors, ownership IDs and mode bits preserve their OS representation.
	count, err := unix.Poll(descriptors, inputReadPollIntervalMillis)
	result := pollDescriptorResult{count: count, err: err}
	if count > 0 {
		result.revents = descriptors[0].Revents
	}
	return result
}

// classifyPollDescriptor converts the raw descriptor flags into the
// interaction event. A descriptor error, hangup or invalid descriptor is
// never reported as readable input, and an interrupted slice only retries
// after the context is re-checked.
func classifyPollDescriptor(result pollDescriptorResult) (inputPollEvent, error) {
	if result.err != nil {
		if errors.Is(result.err, unix.EINTR) {
			return inputPollInterrupted, nil
		}
		return inputPollFailure, result.err
	}
	if result.revents&(unix.POLLERR|unix.POLLHUP|unix.POLLNVAL) != 0 {
		return inputPollFailure, nil
	}
	if result.revents&unix.POLLIN != 0 {
		return inputPollReadable, nil
	}
	return inputPollTimeout, nil
}

// pollInputDescriptor runs one bounded poll slice and classifies the result.
func pollInputDescriptor(fd int) (inputPollEvent, error) {
	return classifyPollDescriptor(pollDescriptor(fd))
}

// waitForInput blocks until the descriptor reports readable input or the
// context is cancelled. Polling keeps interactive reads interruptible without
// a read goroutine; the bounded poll slice keeps cancellation latency small
// and the interrupted slice only retries after the context is re-checked.
func waitForInput(ctx context.Context, fd int, poll inputPollFunc) error {
	if poll == nil {
		return errInputUnavailable
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		event, err := poll(fd)
		if err != nil {
			return err
		}
		switch event {
		case inputPollReadable:
			return nil
		case inputPollTimeout, inputPollInterrupted:
			continue
		default:
			return errInputUnavailable
		}
	}
}

func (interaction *terminalSetupInteraction) SelectSetupPlatforms(
	ctx context.Context,
	options []setupPlatformSelectionOption,
) (setupPlatformSelection, error) {
	if interaction == nil || interaction.input == nil || interaction.output == nil ||
		ctx == nil || ctx.Err() != nil || len(options) == 0 {
		return setupPlatformSelection{}, commandError(codeSetupUnavailable)
	}
	tuiOptions := make([]tui.SetupPlatformOption, len(options))
	for index, option := range options {
		tuiOptions[index] = tui.SetupPlatformOption{
			ID:          option.ID,
			DisplayName: option.DisplayName,
			Blocked:     option.Blocked,
		}
	}
	selected, err := tui.RunSetupPlatformSelection(
		interaction.input,
		interaction.output,
		tuiOptions,
	)
	if err != nil || ctx.Err() != nil {
		return setupPlatformSelection{}, commandError(codeSetupUnavailable)
	}
	return setupPlatformSelection{
		SelectedIDs: append([]string(nil), selected.SelectedIDs...),
		Cancelled:   selected.Cancelled,
	}, nil
}

var _ setupPlatformSelector = (*terminalSetupInteraction)(nil)
