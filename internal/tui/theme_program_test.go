//go:build darwin || linux

package tui

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
)

type themeStalledRestoreOutput struct {
	*os.File
	ready sync.Once
}

func (writer *themeStalledRestoreOutput) Write(raw []byte) (int, error) {
	if strings.Contains(string(raw), enterAltScreen) {
		writer.ready.Do(func() { fmt.Fprintln(os.Stdout, "THEME_READY") })
	}
	if strings.Contains(string(raw), exitAltScreen) {
		fmt.Fprintln(os.Stdout, "THEME_RESTORE_BLOCKED")
		select {} // Only the disposable subprocess stalls; the second signal must end it.
	}
	return len(raw), nil
}

func TestProgramThemeFirstSignalRestoresSecondSignalEscape(t *testing.T) {
	if os.Getenv("W8RO_THEME_SIGNAL_HELPER") == "1" {
		writer := &themeStalledRestoreOutput{File: themeTerminal(t)}
		program, err := newProgram(strings.NewReader(""), writer, testHeaderDependencies(),
			tea.WithWindowSize(80, 24), tea.WithEnvironment([]string{"TERM=dumb"}))
		if err != nil {
			t.Fatal(err)
		}
		if program.themeOutput == nil {
			t.Fatal("helper did not enter the terminal theme path")
		}
		_, _ = program.Run()
		t.Fatal("helper returned before the second signal")
	}
	for _, first := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		t.Run(first.String(), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			command := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestProgramThemeFirstSignalRestoresSecondSignalEscape$")
			command.Env = append(os.Environ(), "W8RO_THEME_SIGNAL_HELPER=1")
			stdout, err := command.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			var stderr synchronizedBuffer
			command.Stderr = &stderr
			if err := command.Start(); err != nil {
				t.Fatal(err)
			}
			joined := false
			defer func() {
				if !joined {
					_ = command.Process.Kill()
					_ = command.Wait()
				}
			}()
			scanner := bufio.NewScanner(stdout)
			for _, stage := range []struct {
				marker string
				signal syscall.Signal
			}{
				{marker: "THEME_READY", signal: first},
				{marker: "THEME_RESTORE_BLOCKED", signal: syscall.SIGTERM},
			} {
				if !scanner.Scan() || scanner.Text() != stage.marker {
					t.Fatalf("missing %s barrier: %q, scan=%v, stderr=%q", stage.marker, scanner.Text(), scanner.Err(), stderr.String())
				}
				if err := command.Process.Signal(stage.signal); err != nil {
					t.Fatal(err)
				}
			}
			err = command.Wait()
			joined = true
			var exitError *exec.ExitError
			if ctx.Err() != nil || !errors.As(err, &exitError) {
				t.Fatalf("second signal did not terminate stalled theme restore: %v, context=%v", err, ctx.Err())
			}
			status, ok := exitError.Sys().(syscall.WaitStatus)
			if !ok || !status.Signaled() || status.Signal() != syscall.SIGTERM {
				t.Fatalf("second signal exit status = %v, want SIGTERM", exitError.Sys())
			}
		})
	}
}

type themeOutputProbe struct {
	*os.File
	output    synchronizedBuffer
	mu        sync.Mutex
	faultAt   string
	faultKind string
	fired     bool
	opening   chan struct{}
	release   <-chan struct{}
}

func (writer *themeOutputProbe) Write(raw []byte) (int, error) {
	writer.output.Write(raw)
	writer.mu.Lock()
	fault := strings.Contains(string(raw), writer.faultAt) && writer.faultAt != "" &&
		(!writer.fired || writer.faultKind == "persistent")
	if fault {
		writer.fired = true
	}
	writer.mu.Unlock()
	if string(raw) == "\x1b[?2031h" && writer.opening != nil {
		close(writer.opening)
		<-writer.release
	}
	if fault {
		switch writer.faultKind {
		case "panic":
			panic("THEME_WRITER_PANIC_SENTINEL")
		case "short":
			return len(raw) / 2, nil
		default:
			return 0, errors.New("THEME_WRITER_ERROR_SENTINEL")
		}
	}
	return len(raw), nil
}

type themeQuitModel struct{ setupPlatformSelectionModel }

func (themeQuitModel) Init() tea.Cmd { return tea.Quit }

type themePanicMessage struct{}
type themeCommandPanicMessage struct{}
type themePanicModel struct{ model }

func (current themePanicModel) Update(message tea.Msg) (tea.Model, tea.Cmd) {
	switch message.(type) {
	case themePanicMessage:
		panic("THEME_MODEL_PANIC_SENTINEL")
	case themeCommandPanicMessage:
		return current, func() tea.Msg { panic("THEME_COMMAND_PANIC_SENTINEL") }
	}
	next, command := current.model.Update(message)
	return themePanicModel{next.(model)}, command
}

func newThemeProgram(t *testing.T, writer *themeOutputProbe) (*Program, *io.PipeWriter) {
	t.Helper()
	input, feed := io.Pipe()
	t.Cleanup(func() { _ = feed.Close(); _ = input.Close() })
	program, err := newProgram(input, writer, testHeaderDependencies(),
		tea.WithWindowSize(80, 24), tea.WithEnvironment([]string{"TERM=dumb"}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(program.Kill)
	if program.themeOutput == nil {
		t.Fatal("real terminal descriptor was not accepted")
	}
	return program, feed
}

func assertThemeOutputOrder(t *testing.T, output string, rendered bool) {
	t.Helper()
	enable, disable := "\x1b[?2031h", "\x1b[?2031l"
	if strings.Count(output, enable) != 1 || strings.Count(output, disable) != 1 ||
		!strings.HasPrefix(output, enable) || !strings.HasSuffix(output, disable) {
		t.Fatalf("theme mode attempts are not balanced and outermost: %q", output)
	}
	if rendered {
		enter := strings.Index(output, enterAltScreen)
		focus := strings.Index(output, "\x1b[?1004h")
		exit := strings.LastIndex(output, exitAltScreen)
		unfocus := strings.LastIndex(output, "\x1b[?1004l")
		if enter < len(enable) || focus < enter || exit <= focus || unfocus < exit ||
			unfocus >= len(output)-len(disable) {
			t.Fatalf("expected theme open, alt enter, focus on, alt exit, focus off, theme close: %q", output)
		}
	}
}

func TestProgramThemeModeClosesAfterRestoreOnEveryExit(t *testing.T) {
	tests := []struct {
		name, faultAt, faultKind string
		wantErr                  error
	}{
		{name: "normal"},
		{name: "ctrl-c"},
		{name: "interrupt", wantErr: tea.ErrInterrupted},
		{name: "input error", wantErr: io.ErrClosedPipe},
		{name: "Kill", wantErr: tea.ErrProgramKilled},
		{name: "model panic", wantErr: tea.ErrProgramPanic},
		{name: "command panic", wantErr: tea.ErrProgramPanic},
		{name: "output error", faultAt: enterAltScreen, faultKind: "error", wantErr: errOutputWriteFailed},
		{name: "output short write", faultAt: enterAltScreen, faultKind: "short", wantErr: errOutputWriteFailed},
		{name: "output panic", faultAt: enterAltScreen, faultKind: "panic", wantErr: errOutputWriteFailed},
		{name: "persistent output error", faultAt: "\x1b", faultKind: "persistent", wantErr: errOutputWriteFailed},
		{name: "closing error", faultAt: "\x1b[?2031l", faultKind: "error", wantErr: errOutputWriteFailed},
		{name: "closing panic", faultAt: "\x1b[?2031l", faultKind: "panic", wantErr: errOutputWriteFailed},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			writer := &themeOutputProbe{File: themeTerminal(t), faultAt: test.faultAt, faultKind: test.faultKind}
			program, feed := newThemeProgram(t, writer)
			if strings.Contains(test.name, "panic") && test.faultAt == "" {
				// Exercise Bubble Tea's real panic recovery without adding a production hook.
				program.program = tea.NewProgram(themePanicModel{program.initial},
					tea.WithInput(strings.NewReader("")), tea.WithOutput(program.themeOutput),
					tea.WithWindowSize(80, 24), tea.WithEnvironment([]string{"TERM=dumb"}), tea.WithoutSignalHandler())
			}
			result := make(chan programResult, 1)
			go func() { final, err := program.Run(); result <- programResult{final, err} }()
			if test.faultAt == "" || strings.HasPrefix(test.name, "closing") {
				waitForProgramOutput(t, &writer.output, "\x1b[?1004h")
				switch test.name {
				case "Kill":
					program.Kill()
				case "input error":
					_ = feed.CloseWithError(io.ErrClosedPipe)
				case "interrupt":
					program.Send(tea.InterruptMsg{})
				case "ctrl-c":
					program.Send(tea.KeyPressMsg(tea.Key{Code: 'c', Mod: tea.ModCtrl}))
				case "model panic":
					program.Send(themePanicMessage{})
				case "command panic":
					program.Send(themeCommandPanicMessage{})
				default:
					program.Quit()
				}
			}
			completed := awaitProgramResult(t, result)
			if !errors.Is(completed.err, test.wantErr) {
				t.Fatalf("Run = %v, want %v", completed.err, test.wantErr)
			}
			if !errors.Is(program.Wait(), test.wantErr) {
				t.Fatal("Wait returned a different result")
			}
			// A permanently broken writer fails at opening, before Bubble Tea starts.
			assertThemeOutputOrder(t, writer.output.String(), test.faultAt == "" || strings.HasPrefix(test.name, "closing"))
		})
	}
}

func TestProgramThemeOpeningFailuresStillCloseOnce(t *testing.T) {
	for _, kind := range []string{"error", "short", "panic"} {
		t.Run(kind, func(t *testing.T) {
			writer := &themeOutputProbe{File: themeTerminal(t), faultAt: "\x1b[?2031h", faultKind: kind}
			program, _ := newThemeProgram(t, writer)
			_, err := program.Run()
			if !errors.Is(err, errOutputWriteFailed) {
				t.Fatalf("Run = %v", err)
			}
			assertThemeOutputOrder(t, writer.output.String(), false)
			if strings.Contains(writer.output.String(), enterAltScreen) {
				t.Fatal("Bubble Tea started after opening failed")
			}
		})
	}
}

func TestProgramThemeInitializationErrorClosesOnce(t *testing.T) {
	writer := &themeOutputProbe{File: themeTerminal(t)}
	program, _ := newThemeProgram(t, writer)
	program.program = tea.NewProgram(nil, tea.WithoutSignalHandler())
	if _, err := program.Run(); err == nil {
		t.Fatal("nil initial model did not fail")
	}
	assertThemeOutputOrder(t, writer.output.String(), false)
}

func TestProgramThemeKillBeforeOpeningWritesNothing(t *testing.T) {
	writer := &themeOutputProbe{File: themeTerminal(t)}
	program, _ := newThemeProgram(t, writer)
	program.Kill()
	if _, err := program.Run(); !errors.Is(err, tea.ErrProgramKilled) {
		t.Fatalf("Run = %v", err)
	}
	if writer.output.String() != "" {
		t.Fatal("Kill before Run wrote terminal modes")
	}
	// Also cover Kill after Program marks itself started, before the opening boundary.
	if _, err := program.runWithColorScheme(); !errors.Is(err, tea.ErrProgramKilled) {
		t.Fatalf("opening = %v", err)
	}
	if writer.output.String() != "" {
		t.Fatal("cancelled opening wrote terminal modes")
	}
}

func TestProgramThemeKillDuringOpeningStillClosesOnce(t *testing.T) {
	opening, release := make(chan struct{}), make(chan struct{})
	writer := &themeOutputProbe{File: themeTerminal(t), opening: opening, release: release}
	program, _ := newThemeProgram(t, writer)
	result := make(chan programResult, 1)
	go func() { final, err := program.Run(); result <- programResult{final, err} }()
	<-opening
	program.Kill()
	close(release)
	completed := awaitProgramResult(t, result)
	if !errors.Is(completed.err, tea.ErrProgramKilled) {
		t.Fatalf("Run = %v", completed.err)
	}
	assertThemeOutputOrder(t, writer.output.String(), false)
}

func TestProgramThemeNonTerminalOutputHasNoModeBytes(t *testing.T) {
	for _, kind := range []string{"writer", "file", "pipe"} {
		t.Run(kind, func(t *testing.T) {
			var output synchronizedBuffer
			writer := &themeOutputProbe{}
			switch kind {
			case "file":
				file, err := os.CreateTemp(t.TempDir(), "output")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = file.Close() })
				writer.File = file
			case "pipe":
				read, write, err := os.Pipe()
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = read.Close(); _ = write.Close() })
				writer.File = write
			}
			var sink io.Writer = &output
			if kind != "writer" {
				sink = writer
			}
			program, err := newProgram(strings.NewReader("q"), sink, testHeaderDependencies(), tea.WithWindowSize(80, 24))
			if err != nil {
				t.Fatal(err)
			}
			if program.themeOutput != nil {
				t.Fatal("non-terminal output accepted")
			}
			// Compare the exact output with a run through the pre-existing signal boundary.
			program.program = tea.NewProgram(themeQuitModel{}, tea.WithInput(nil), tea.WithOutput(sink), tea.WithoutRenderer(), tea.WithoutSignalHandler())
			if _, err := program.Run(); err != nil {
				t.Fatal(err)
			}
			captured := output.String()
			if kind != "writer" {
				captured = writer.output.String()
			}
			if captured != "" {
				t.Fatalf("non-terminal output gained bytes: %q", captured)
			}
		})
	}
}
