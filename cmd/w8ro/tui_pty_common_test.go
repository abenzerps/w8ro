//go:build heavy && (darwin || linux)

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image/color"
	"io"
	"os"
	"os/exec"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/abenzerps/w8ro/internal/tui"
	"github.com/abenzerps/w8ro/internal/version"
	"github.com/charmbracelet/colorprofile"
	"golang.org/x/sys/unix"
)

const (
	ptyEnterAltScreen    = "\x1b[?1049h"
	ptyExitAltScreen     = "\x1b[?1049l"
	ptyRequestBackground = "\x1b]11;?\x07"
	ptyLightBackground   = "#FAF8F5"
	ptyDarkBackground    = "#121316"
	ptyAssertionTimeout  = 15 * time.Second
	// The stable gateway header is a readiness marker; footer hints vary with interaction state.
	ptyReadyText = "http://127.0.0.1:8765/v1"
)

type ptyColorProfile uint8

const (
	ptyColorEnabled ptyColorProfile = iota
	ptyColorDisabled
	ptyNoTTY
	ptyANSI
	ptyANSI256
)

type synchronizedPTYBuffer struct {
	mutex   sync.Mutex
	buffer  bytes.Buffer
	changed chan struct{}
}

func (buffer *synchronizedPTYBuffer) Write(data []byte) (int, error) {
	buffer.mutex.Lock()
	defer buffer.mutex.Unlock()
	n, err := buffer.buffer.Write(data)
	if n > 0 && buffer.changed != nil {
		close(buffer.changed)
		buffer.changed = nil
	}
	return n, err
}

func (buffer *synchronizedPTYBuffer) Bytes() []byte {
	buffer.mutex.Lock()
	defer buffer.mutex.Unlock()
	return bytes.Clone(buffer.buffer.Bytes())
}

func (buffer *synchronizedPTYBuffer) snapshot() ([]byte, <-chan struct{}) {
	buffer.mutex.Lock()
	defer buffer.mutex.Unlock()
	if buffer.changed == nil {
		buffer.changed = make(chan struct{})
	}
	return bytes.Clone(buffer.buffer.Bytes()), buffer.changed
}

type ptyProcess struct {
	command  *exec.Cmd
	cancel   context.CancelFunc
	master   *os.File
	slave    *os.File
	baseline *unix.Termios
	stdout   synchronizedPTYBuffer
	stderr   synchronizedPTYBuffer
	wait     chan error
	read     chan error
	started  time.Time
}

type ptyResult struct {
	code     int
	stdout   []byte
	stderr   []byte
	duration time.Duration
}

func startPTYProcess(
	t *testing.T,
	binary string,
	args []string,
	directory string,
	environment []string,
	firstOutputSignal ...syscall.Signal,
) *ptyProcess {
	t.Helper()
	master, slave, baseline := openPTY(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	command := exec.CommandContext(ctx, binary, args...)
	command.Dir = directory
	command.Env = environment
	command.Stdin = slave
	command.Stdout = slave
	session := &ptyProcess{
		command:  command,
		cancel:   cancel,
		master:   master,
		slave:    slave,
		baseline: baseline,
		wait:     make(chan error, 1),
		read:     make(chan error, 1),
		started:  time.Now(),
	}
	command.Stderr = &session.stderr
	command.SysProcAttr = &syscall.SysProcAttr{
		Setsid:  true,
		Setctty: true,
		Ctty:    0,
	}
	if err := command.Start(); err != nil {
		cancel()
		_ = master.Close()
		_ = slave.Close()
		t.Fatal(err)
	}
	go func() {
		if len(firstOutputSignal) != 0 {
			// Skip only the theme subscription, then signal at the first Bubble
			// Tea byte without waiting for a complete sequence or visible frame.
			opening := make([]byte, len("\x1b[?2031h"))
			if _, err := io.ReadFull(master, opening); err != nil {
				session.read <- err
				return
			}
			_, _ = session.stdout.Write(opening)
			if !bytes.Equal(opening, []byte("\x1b[?2031h")) {
				session.read <- errors.New("theme subscription missing before startup signal byte")
				return
			}
			var first [1]byte
			if _, err := io.ReadFull(master, first[:]); err != nil {
				session.read <- err
				return
			}
			_, _ = session.stdout.Write(first[:])
			if err := command.Process.Signal(firstOutputSignal[0]); err != nil {
				session.read <- err
				return
			}
		}
		_, err := io.Copy(&session.stdout, master)
		session.read <- err
	}()
	go func() {
		session.wait <- command.Wait()
	}()
	return session
}

func finishPTYProcess(t *testing.T, session *ptyProcess) ptyResult {
	t.Helper()
	var waitErr error
	select {
	case waitErr = <-session.wait:
	case <-time.After(10 * time.Second):
		session.cancel()
		t.Fatal("PTY process did not terminate")
	}
	duration := time.Since(session.started)

	current, err := unix.IoctlGetTermios(int(session.master.Fd()), setupPTYGetTermios)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(current, session.baseline) {
		t.Fatalf("terminal state was not restored:\ncurrent=%#v\nbaseline=%#v", current, session.baseline)
	}
	if err := session.slave.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case readErr := <-session.read:
		if readErr != nil && !errors.Is(readErr, unix.EIO) {
			t.Fatalf("PTY read failed: %v", readErr)
		}
	case <-time.After(2 * time.Second):
		_ = session.master.Close()
		t.Fatal("PTY output reader did not terminate")
	}
	if err := session.master.Close(); err != nil {
		t.Fatal(err)
	}
	session.cancel()

	code := 0
	if waitErr != nil {
		var exitError *exec.ExitError
		if !errors.As(waitErr, &exitError) {
			t.Fatalf("PTY process failed: %v", waitErr)
		}
		code = exitError.ExitCode()
	}
	return ptyResult{
		code:     code,
		stdout:   session.stdout.Bytes(),
		stderr:   session.stderr.Bytes(),
		duration: duration,
	}
}

func answerPTYBackground(
	t *testing.T,
	session *ptyProcess,
	background string,
	expectPalette bool,
) {
	t.Helper()
	waitForPTYOutputCount(t, session, []byte(ptyRequestBackground), 1)
	if _, err := session.master.Write(
		[]byte("\x1b]11;" + background + "\x07"),
	); err != nil {
		t.Fatal(err)
	}
	if expectPalette {
		waitForPTYOutputCount(
			t,
			session,
			[]byte("38;2;"),
			1,
		)
	}
}

// assertPTYBackground permits only OSC 11 queries, never a background set or
// reset. Parse every OSC payload, including C1 and all supported terminators;
// checking two known RGB strings would miss other colours and reset spellings.
func assertPTYBackground(t *testing.T, output []byte) {
	t.Helper()
	if containsPTYBackgroundMutation(output) {
		t.Fatalf("PTY sets/resets terminal background: %q", output)
	}
}

func containsPTYBackgroundMutation(output []byte) bool {
	for index := 0; index < len(output); index++ {
		start := index
		if output[index] == 0x9d {
			start++
		} else if output[index] == 0x1b && index+1 < len(output) && output[index+1] == ']' {
			start += 2
		} else {
			continue
		}
		end := start
		for end < len(output) && output[end] != 0x07 && output[end] != 0x9c &&
			!(output[end] == 0x1b && end+1 < len(output) && output[end+1] == '\\') {
			end++
		}
		code, data, _ := strings.Cut(string(output[start:end]), ";")
		number, err := strconv.Atoi(code)
		if err == nil && (number == 111 || number == 11 && data != "?") {
			return true
		}
		index = end
	}
	return false
}

func TestPTYBackgroundMutationRejectsAllSetResetForms(t *testing.T) {
	for _, prefix := range []string{"\x1b]", "\x9d"} {
		for _, suffix := range []string{"\x07", "\x1b\\", "\x9c"} {
			for _, payload := range []string{"11;#abcdef", "11;rgb:0000/ffff/1234", "11;red", "11;", "11", "111", "111;", "011;#abcdef"} {
				if !containsPTYBackgroundMutation([]byte(prefix + payload + suffix)) {
					t.Fatalf("missed mutation %q", payload)
				}
			}
			if containsPTYBackgroundMutation([]byte(prefix + "11;?" + suffix)) {
				t.Fatal("query classified as mutation")
			}
		}
	}
}

func assertPTYLifecycle(t *testing.T, output []byte) {
	t.Helper()
	assertPTYBackground(t, output)
	enter := bytes.Index(output, []byte(ptyEnterAltScreen))
	content := bytes.Index(output, []byte(ptyReadyText))
	exit := bytes.LastIndex(output, []byte(ptyExitAltScreen))
	if enter < 0 || content <= enter || exit <= content {
		t.Fatalf("alternate screen lifecycle missing or reversed: %q", output)
	}
	if bytes.Count(output, []byte(ptyEnterAltScreen)) != 1 ||
		bytes.Count(output, []byte(ptyExitAltScreen)) != 1 {
		t.Fatalf("alternate screen lifecycle is unbalanced: %q", output)
	}
}

func assertPTYThemeLifecycle(t *testing.T, output []byte) {
	t.Helper()
	sequences := []string{"\x1b[?2031h", ptyEnterAltScreen, "\x1b[?1004h", ptyExitAltScreen, "\x1b[?1004l", "\x1b[?2031l"}
	previous := -1
	for _, sequence := range sequences {
		index := bytes.Index(output, []byte(sequence))
		if bytes.Count(output, []byte(sequence)) != 1 || index <= previous {
			t.Fatalf("theme/focus lifecycle sequence %q missing, repeated or out of order: %q", sequence, output)
		}
		previous = index
	}
}

func ptyEnvironment(home string, profile ptyColorProfile) []string {
	environment := removeEnvironmentValues(
		os.Environ(),
		"NO_COLOR",
		"CLICOLOR",
		"CLICOLOR_FORCE",
		"COLORTERM",
		"FORCE_COLOR",
	)
	environment = replaceEnvironmentValue(environment, "HOME", home)
	environment = replaceEnvironmentValue(environment, "TERM", "xterm-256color")
	switch profile {
	case ptyColorEnabled:
		environment = replaceEnvironmentValue(environment, "COLORTERM", "truecolor")
		environment = replaceEnvironmentValue(environment, "CLICOLOR", "1")
		environment = replaceEnvironmentValue(environment, "CLICOLOR_FORCE", "1")
	case ptyColorDisabled:
		environment = replaceEnvironmentValue(environment, "NO_COLOR", "1")
		environment = replaceEnvironmentValue(environment, "CLICOLOR", "0")
		environment = replaceEnvironmentValue(environment, "CLICOLOR_FORCE", "0")
	case ptyANSI:
		environment = replaceEnvironmentValue(environment, "TERM", "xterm")
	case ptyANSI256:
	// TERM=xterm-256color without COLORTERM keeps 256 colours.
	case ptyNoTTY:
		environment = replaceEnvironmentValue(environment, "TERM", "dumb")
		environment = replaceEnvironmentValue(environment, "CLICOLOR", "0")
		environment = replaceEnvironmentValue(environment, "CLICOLOR_FORCE", "0")
	}
	return ptyPlatformEnvironment(environment)
}

func removeEnvironmentValues(environment []string, keys ...string) []string {
	removed := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		removed[key+"="] = struct{}{}
	}
	result := make([]string, 0, len(environment))
	for _, entry := range environment {
		remove := false
		for prefix := range removed {
			if strings.HasPrefix(entry, prefix) {
				remove = true
				break
			}
		}
		if !remove {
			result = append(result, entry)
		}
	}
	return result
}

func waitForPTYBufferMatch(
	t *testing.T,
	output *synchronizedPTYBuffer,
	session *ptyProcess,
	target string,
	matches func([]byte) bool,
) {
	t.Helper()
	var exited <-chan error
	if session != nil {
		exited = session.wait
	}
	timeout := time.NewTimer(ptyAssertionTimeout)
	defer timeout.Stop()
	for {
		value, changed := output.snapshot()
		if matches(value) {
			return
		}
		select {
		case <-changed:
		case err := <-exited:
			t.Fatalf("PTY process exited before %s: %v, stdout=%q, stderr=%q",
				target, err, output.Bytes(), session.stderr.Bytes())
		case <-timeout.C:
			value = output.Bytes()
			if matches(value) {
				return
			}
			if session == nil {
				t.Fatalf("PTY buffer did not contain %s: %q", target, value)
			}
			t.Fatalf("PTY output did not contain %s: stdout=%q, stderr=%q",
				target, value, session.stderr.Bytes())
		}
	}
}

func waitForPTYBufferOutput(
	t *testing.T,
	output *synchronizedPTYBuffer,
	target []byte,
) {
	t.Helper()
	waitForPTYBufferMatch(t, output, nil, fmt.Sprintf("%q", target), func(value []byte) bool {
		return bytes.Contains(value, target)
	})
}

func waitForPTYBufferVisibleOutputAfter(
	t *testing.T,
	output *synchronizedPTYBuffer,
	offset int,
	target string,
) {
	t.Helper()
	waitForPTYBufferMatch(t, output, nil, fmt.Sprintf("%q after offset %d", target, offset), func(value []byte) bool {
		return offset <= len(value) && strings.Contains(visiblePTYText(value[offset:]), target)
	})
}

func waitForPTYVisibleOutput(t *testing.T, session *ptyProcess, target string) {
	t.Helper()
	waitForPTYVisibleOutputAfter(t, session, 0, target)
}

func waitForPTYVisibleOutputAfter(
	t *testing.T,
	session *ptyProcess,
	offset int,
	target string,
) {
	t.Helper()
	waitForPTYBufferMatch(t, &session.stdout, session, fmt.Sprintf("%q after offset %d", target, offset), func(value []byte) bool {
		return offset <= len(value) && strings.Contains(visiblePTYText(value[offset:]), target)
	})
}

func waitForPTYOutputCount(
	t *testing.T,
	session *ptyProcess,
	target []byte,
	count int,
) {
	t.Helper()
	waitForPTYBufferMatch(t, &session.stdout, session, fmt.Sprintf("%d occurrences of %q", count, target), func(value []byte) bool {
		return bytes.Count(value, target) >= count
	})
}

func visiblePTYText(output []byte) string {
	visible := make([]byte, 0, len(output))
	for index := 0; index < len(output); {
		if output[index] != 0x1b {
			if output[index] >= 0x20 || output[index] == '\n' {
				visible = append(visible, output[index])
			}
			index++
			continue
		}
		index++
		if index >= len(output) {
			break
		}
		switch output[index] {
		case '[':
			index++
			parametersStart := index
			for index < len(output) {
				value := output[index]
				index++
				if value >= 0x40 && value <= 0x7e {
					switch value {
					case 'C':
						advance := 1
						parameters := strings.TrimPrefix(
							string(output[parametersStart:index-1]),
							"?",
						)
						if parsed, err := strconv.Atoi(parameters); err == nil {
							advance = parsed
						}
						visible = append(
							visible,
							bytes.Repeat([]byte(" "), max(advance, 0))...,
						)
					case 'H', 'f':
						parameters := strings.Split(
							string(output[parametersStart:index-1]),
							";",
						)
						column := 1
						if len(parameters) > 1 {
							if parsed, err := strconv.Atoi(parameters[1]); err == nil {
								column = parsed
							}
						}
						lineStart := bytes.LastIndexByte(visible, '\n') + 1
						lineWidth := lipgloss.Width(string(visible[lineStart:]))
						if gap := column - 1 - lineWidth; gap > 0 {
							visible = append(
								visible,
								bytes.Repeat([]byte(" "), gap)...,
							)
						}
					case 'B', 'E', 'd':
						// Preserve row boundaries in the text transcript without emulating a screen.
						if len(visible) > 0 && visible[len(visible)-1] != '\n' {
							visible = append(visible, '\n')
						}
					case 'J':
						parameters := string(output[parametersStart : index-1])
						if parameters == "2" &&
							len(visible) > 0 &&
							visible[len(visible)-1] != '\n' {
							visible = append(visible, '\n')
						}
					}
					break
				}
			}
		case ']':
			index++
			for index < len(output) {
				if output[index] == 0x07 {
					index++
					break
				}
				if output[index] == 0x1b &&
					index+1 < len(output) && output[index+1] == '\\' {
					index += 2
					break
				}
				index++
			}
		case 'P', 'X', '^', '_':
			index++
			for index+1 < len(output) {
				if output[index] == 0x1b && output[index+1] == '\\' {
					index += 2
					break
				}
				index++
			}
		default:
			index++
		}
	}
	return string(visible)
}

func containsSGRStyle(output []byte) bool {
	for index := 0; index+2 < len(output); index++ {
		if output[index] != 0x1b || output[index+1] != '[' {
			continue
		}
		for cursor := index + 2; cursor < len(output); cursor++ {
			value := output[cursor]
			if value >= 0x40 && value <= 0x7e {
				if value == 'm' {
					return true
				}
				break
			}
			if (value < '0' || value > '9') &&
				value != ';' && value != ':' {
				break
			}
		}
	}
	return false
}

func containsSGRAttribute(output []byte, wanted string) bool {
	for index := 0; index+2 < len(output); index++ {
		if output[index] != 0x1b || output[index+1] != '[' {
			continue
		}
		cursor := index + 2
		for ; cursor < len(output); cursor++ {
			value := output[cursor]
			if value >= 0x40 && value <= 0x7e {
				if value != 'm' {
					break
				}
				parameters := strings.Split(
					string(output[index+2:cursor]),
					";",
				)
				for _, parameter := range parameters {
					if parameter == wanted {
						return true
					}
				}
				break
			}
			if (value < '0' || value > '9') && value != ';' {
				break
			}
		}
		index = cursor
	}
	return false
}

func assertPTYColorProfile(
	t *testing.T,
	output []byte,
	profile ptyColorProfile,
) {
	t.Helper()
	hasForegroundColor := bytes.Contains(output, []byte("\x1b[38;"))
	hasBoldEmphasis := containsSGRAttribute(output, "1")
	hasReverse := containsSGRAttribute(output, "7")
	hasBackground := containsSGRBackground(output)
	if hasReverse || hasBackground {
		t.Fatalf(
			"PTY emitted reverse/background styling: reverse=%t background=%t output=%q",
			hasReverse,
			hasBackground,
			output,
		)
	}
	switch profile {
	case ptyColorEnabled:
		if !hasForegroundColor {
			t.Fatalf("color-enabled PTY emitted no foreground style: %q", output)
		}
		if !hasBoldEmphasis {
			t.Fatalf("color-enabled PTY emitted no bold emphasis: %q", output)
		}
	case ptyColorDisabled, ptyANSI, ptyANSI256:
		if hasForegroundColor {
			t.Fatalf("color-disabled PTY emitted foreground style: %q", output)
		}
		if !hasBoldEmphasis {
			t.Fatalf("color-disabled PTY lost bold selection: %q", output)
		}
	default:
		t.Fatalf("unknown PTY color profile: %d", profile)
	}
}

func containsSGRBackground(output []byte) bool {
	for index := 0; index+2 < len(output); index++ {
		if output[index] != 0x1b || output[index+1] != '[' {
			continue
		}
		cursor := index + 2
		for ; cursor < len(output); cursor++ {
			final := output[cursor]
			if final >= 0x40 && final <= 0x7e {
				if final == 'm' && sgrParametersContainBackground(
					string(output[index+2:cursor]),
				) {
					return true
				}
				break
			}
			if (final < '0' || final > '9') && final != ';' {
				break
			}
		}
		index = cursor
	}
	return false
}

func sgrParametersContainBackground(parameters string) bool {
	parts := strings.Split(parameters, ";")
	for index := 0; index < len(parts); index++ {
		value, err := strconv.Atoi(parts[index])
		if err != nil {
			continue
		}
		switch {
		case value >= 40 && value <= 47:
			return true
		case value >= 100 && value <= 107:
			return true
		case value == 48:
			return true
		case value == 38 || value == 58:
			if index+1 >= len(parts) {
				continue
			}
			mode, err := strconv.Atoi(parts[index+1])
			if err != nil {
				continue
			}
			switch mode {
			case 2:
				index += min(4, len(parts)-index-1)
			case 5:
				index += min(2, len(parts)-index-1)
			}
		}
	}
	return false
}

func runDirectTUIProgramInPTY(
	t *testing.T,
	stop func(*tui.Program),
) ([]byte, error) {
	t.Helper()
	master, slave, baseline := openPTY(t)
	input, inputWriter := io.Pipe()
	defer input.Close()
	defer inputWriter.Close()

	var output synchronizedPTYBuffer
	read := make(chan error, 1)
	go func() {
		_, err := io.Copy(&output, master)
		read <- err
	}()

	program, err := tui.NewProgram(input, slave, testMainTUIHeader())
	if err != nil {
		_ = master.Close()
		_ = slave.Close()
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() {
		_, runErr := program.Run()
		result <- runErr
	}()

	waitForPTYBufferOutput(t, &output, []byte(ptyRequestBackground))
	profile := tea.ColorProfileMsg{}
	profile.Profile = 5
	program.Send(profile)
	program.Send(tea.BackgroundColorMsg{Color: color.Black})
	waitForPTYBufferOutput(
		t,
		&output,
		[]byte("38;2;"),
	)
	stop(program)

	var runErr error
	select {
	case runErr = <-result:
	case <-time.After(5 * time.Second):
		program.Kill()
		t.Fatal("direct PTY program did not terminate")
	}
	current, termiosErr := unix.IoctlGetTermios(int(master.Fd()), setupPTYGetTermios)
	if termiosErr != nil {
		t.Fatal(termiosErr)
	}
	if !reflect.DeepEqual(current, baseline) {
		t.Fatalf(
			"direct PTY terminal state was not restored:\ncurrent=%#v\nbaseline=%#v",
			current,
			baseline,
		)
	}
	if err := slave.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case readErr := <-read:
		if readErr != nil && !errors.Is(readErr, unix.EIO) {
			t.Fatalf("direct PTY read failed: %v", readErr)
		}
	case <-time.After(2 * time.Second):
		_ = master.Close()
		t.Fatal("direct PTY reader did not terminate")
	}
	if err := master.Close(); err != nil {
		t.Fatal(err)
	}
	return output.Bytes(), runErr
}

func TestBuiltBinaryTUILifecycleInRealPTY(t *testing.T) {
	binary := buildBinary(t, "")
	profiles := []struct {
		name          string
		profile       ptyColorProfile
		expectPalette bool
		darwinOnly    bool
	}{
		{name: "color enabled", profile: ptyColorEnabled, expectPalette: true},
		{name: "color disabled", profile: ptyColorDisabled, darwinOnly: true},
		{name: "ANSI", profile: ptyANSI},
		{name: "ANSI256", profile: ptyANSI256},
	}
	for _, profile := range profiles {
		if profile.darwinOnly && runtime.GOOS != "darwin" {
			continue
		}
		t.Run(profile.name, func(t *testing.T) {
			environment := ptyEnvironment(t.TempDir(), profile.profile)
			workDir := t.TempDir()

			for _, test := range []struct {
				name   string
				signal syscall.Signal
			}{
				{name: "SIGINT at first output byte", signal: syscall.SIGINT},
				{name: "SIGTERM at first output byte", signal: syscall.SIGTERM},
			} {
				t.Run(test.name, func(t *testing.T) {
					session := startPTYProcess(t, binary, nil, workDir, environment, test.signal)
					result := finishPTYProcess(t, session)
					if result.code != 0 || len(result.stderr) != 0 {
						t.Fatalf("early signal exit = %d, stderr = %q", result.code, result.stderr)
					}
					assertPTYLifecycle(t, result.stdout)
					assertPTYThemeLifecycle(t, result.stdout)
				})
			}

			t.Run("normal exit and resize", func(t *testing.T) {
				session := startPTYProcess(t, binary, nil, workDir, environment)
				answerPTYBackground(
					t,
					session,
					ptyDarkBackground,
					profile.expectPalette,
				)
				waitForPTYVisibleOutput(t, session, ptyReadyText)
				waitForPTYVisibleOutput(t, session, "Service")
				waitForPTYVisibleOutput(t, session, "Routing")
				// Assert the redraw suffix so cursor-addressed updates from the
				// previous frame cannot satisfy the resized frame checks.
				frameOutputOffset := len(session.stdout.Bytes())
				redrawCount := bytes.Count(
					session.stdout.Bytes(),
					[]byte("\x1b[2J"),
				)
				if err := unix.IoctlSetWinsize(
					int(session.master.Fd()),
					unix.TIOCSWINSZ,
					&unix.Winsize{Col: 96, Row: 28},
				); err != nil {
					t.Fatal(err)
				}
				signalPTY(t, session, syscall.SIGWINCH)
				waitForPTYOutputCount(
					t,
					session,
					[]byte("\x1b[2J"),
					redrawCount+1,
				)
				waitForPTYVisibleOutputAfter(
					t,
					session,
					frameOutputOffset,
					ptyReadyText,
				)
				waitForPTYVisibleOutputAfter(
					t,
					session,
					frameOutputOffset,
					"Service",
				)
				if _, err := session.master.Write([]byte("q")); err != nil {
					t.Fatal(err)
				}
				result := finishPTYProcess(t, session)
				if result.code != 0 || len(result.stderr) != 0 {
					t.Fatalf("normal TUI exit = %d, stderr = %q", result.code, result.stderr)
				}
				visible := visiblePTYText(result.stdout[frameOutputOffset:])
				facts := []string{
					"w8ro.com " + version.Product(),
					"API http://127.0.0.1:8765/v1",
					"Service",
					"Routing",
				}
				if runtime.GOOS == "darwin" {
					facts = append(facts, "Automatic ·")
				}
				for _, fact := range facts {
					if !strings.Contains(visible, fact) {
						t.Fatalf("TUI header fact %q missing: raw=%q visible=%q",
							fact, result.stdout, visible)
					}
				}
				if runtime.GOOS == "darwin" {
					if strings.Contains(visible, "> Add Account") ||
						strings.Contains(visible, "• Add Account") ||
						strings.Contains(visible, "Add Account [selected]") {
						t.Fatalf("styled PTY retained marker or text fallback: %q", visible)
					}
					assertPTYColorProfile(t, result.stdout, profile.profile)
				}
				if runtime.GOOS == "darwin" {
					assertPTYBackground(t, result.stdout)
				}
				assertPTYLifecycle(t, result.stdout)
				assertPTYThemeLifecycle(t, result.stdout)
			})

			t.Run("missing background response", func(t *testing.T) {
				session := startPTYProcess(t, binary, nil, workDir, environment)
				waitForPTYOutputCount(t, session, []byte(ptyRequestBackground), 1)
				waitForPTYVisibleOutput(t, session, ptyReadyText)
				if _, err := session.master.Write([]byte("q")); err != nil {
					t.Fatal(err)
				}
				result := finishPTYProcess(t, session)
				if result.code != 0 || len(result.stderr) != 0 {
					t.Fatalf("missing-background exit=%d stderr=%q", result.code, result.stderr)
				}
				assertPTYColorProfile(t, result.stdout, ptyColorDisabled)
				assertPTYLifecycle(t, result.stdout)
				assertPTYThemeLifecycle(t, result.stdout)
			})

			if runtime.GOOS == "darwin" {
				t.Run("deliberate interrupt", func(t *testing.T) {
					session := startPTYProcess(t, binary, nil, workDir, environment)
					answerPTYBackground(
						t,
						session,
						ptyDarkBackground,
						profile.expectPalette,
					)
					waitForPTYVisibleOutput(t, session, ptyReadyText)
					signalPTY(t, session, syscall.SIGINT)
					result := finishPTYProcess(t, session)
					if result.code != 0 {
						t.Fatalf("interrupt exit = %d, want 0", result.code)
					}
					if len(result.stderr) != 0 {
						t.Fatalf("interrupt stderr = %q, want empty", result.stderr)
					}
					assertPTYBackground(t, result.stdout)
					assertPTYLifecycle(t, result.stdout)
					assertPTYThemeLifecycle(t, result.stdout)
				})

				t.Run("SIGTERM", func(t *testing.T) {
					session := startPTYProcess(t, binary, nil, workDir, environment)
					answerPTYBackground(
						t,
						session,
						ptyDarkBackground,
						profile.expectPalette,
					)
					waitForPTYVisibleOutput(t, session, ptyReadyText)
					signalPTY(t, session, syscall.SIGTERM)
					result := finishPTYProcess(t, session)
					if result.code != 0 {
						t.Fatalf("SIGTERM exit = %d, want 0", result.code)
					}
					if len(result.stderr) != 0 {
						t.Fatalf("SIGTERM stderr = %q, want empty", result.stderr)
					}
					assertPTYBackground(t, result.stdout)
					assertPTYLifecycle(t, result.stdout)
					assertPTYThemeLifecycle(t, result.stdout)
				})
			} else {
				t.Run("keyboard interrupt", func(t *testing.T) {
					session := startPTYProcess(t, binary, nil, workDir, environment)
					answerPTYBackground(t, session, ptyDarkBackground, profile.expectPalette)
					waitForPTYVisibleOutput(t, session, ptyReadyText)
					if _, err := session.master.Write([]byte{0x03}); err != nil {
						t.Fatal(err)
					}
					result := finishPTYProcess(t, session)
					if result.code != 0 || len(result.stderr) != 0 {
						t.Fatalf("ctrl+c exit = %d, stderr = %q", result.code, result.stderr)
					}
					assertPTYLifecycle(t, result.stdout)
					assertPTYThemeLifecycle(t, result.stdout)
				})

				t.Run("SIGINT signal", func(t *testing.T) {
					session := startPTYProcess(t, binary, nil, workDir, environment)
					answerPTYBackground(t, session, ptyDarkBackground, profile.expectPalette)
					waitForPTYVisibleOutput(t, session, ptyReadyText)
					signalPTY(t, session, syscall.SIGINT)
					result := finishPTYProcess(t, session)
					if result.code != 0 || len(result.stderr) != 0 {
						t.Fatalf("SIGINT exit = %d, stderr = %q", result.code, result.stderr)
					}
					assertPTYLifecycle(t, result.stdout)
					assertPTYThemeLifecycle(t, result.stdout)
				})

				t.Run("SIGTERM signal", func(t *testing.T) {
					session := startPTYProcess(t, binary, nil, workDir, environment)
					answerPTYBackground(t, session, ptyDarkBackground, profile.expectPalette)
					waitForPTYVisibleOutput(t, session, ptyReadyText)
					signalPTY(t, session, syscall.SIGTERM)
					result := finishPTYProcess(t, session)
					if result.code != 0 || len(result.stderr) != 0 {
						t.Fatalf("SIGTERM exit = %d, stderr = %q", result.code, result.stderr)
					}
					assertPTYLifecycle(t, result.stdout)
					assertPTYThemeLifecycle(t, result.stdout)
				})
			}
		})
	}

	t.Run("theme changes while open", func(t *testing.T) {
		session := startPTYProcess(t, binary, nil, t.TempDir(), ptyEnvironment(t.TempDir(), ptyColorEnabled))
		answerPTYBackground(t, session, ptyDarkBackground, true)
		for _, transition := range []struct{ event, background, accent string }{
			{"\x1b[I", ptyLightBackground, "38;2;38;84;150"},
			{"\x1b[?997;1n", ptyDarkBackground, "38;2;132;182;255"},
			{"\x1b[?997;2n", ptyLightBackground, "38;2;38;84;150"},
			{"\x1b[I", ptyDarkBackground, "38;2;132;182;255"},
		} {
			queries := bytes.Count(session.stdout.Bytes(), []byte(ptyRequestBackground))
			if _, err := session.master.Write([]byte(transition.event)); err != nil {
				t.Fatal(err)
			}
			waitForPTYOutputCount(t, session, []byte(ptyRequestBackground), queries+1)
			offset := len(session.stdout.Bytes())
			if _, err := session.master.Write([]byte("\x1b]11;" + transition.background + "\x07")); err != nil {
				t.Fatal(err)
			}
			waitForPTYOutputCount(t, session, []byte(transition.accent), bytes.Count(session.stdout.Bytes()[:offset], []byte(transition.accent))+1)
		}
		if _, err := session.master.Write([]byte("q")); err != nil {
			t.Fatal(err)
		}
		result := finishPTYProcess(t, session)
		if result.code != 0 || len(result.stderr) != 0 {
			t.Fatalf("theme-change exit=%d stderr=%q", result.code, result.stderr)
		}
		assertPTYLifecycle(t, result.stdout)
		assertPTYThemeLifecycle(t, result.stdout)
	})

	t.Run("light background", func(t *testing.T) {
		environment := ptyEnvironment(t.TempDir(), ptyColorEnabled)
		session := startPTYProcess(t, binary, nil, t.TempDir(), environment)
		answerPTYBackground(t, session, ptyLightBackground, true)
		waitForPTYVisibleOutput(t, session, ptyReadyText)
		if _, err := session.master.Write([]byte("q")); err != nil {
			t.Fatal(err)
		}
		result := finishPTYProcess(t, session)
		if result.code != 0 || len(result.stderr) != 0 {
			t.Fatalf(
				"light-background exit = %d, stderr = %q",
				result.code,
				result.stderr,
			)
		}
		assertPTYBackground(t, result.stdout)
		assertPTYLifecycle(t, result.stdout)
		assertPTYThemeLifecycle(t, result.stdout)
	})
}

func TestTUIProgramNeverSetsBackgroundInRealPTY(t *testing.T) {
	tests := []struct {
		name    string
		stop    func(*tui.Program)
		wantErr error
	}{
		{name: "external normal quit", stop: (*tui.Program).Quit},
		{
			name:    "controlled program error",
			stop:    (*tui.Program).Kill,
			wantErr: tea.ErrProgramKilled,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			output, err := runDirectTUIProgramInPTY(t, test.stop)
			if !errors.Is(err, test.wantErr) ||
				(test.wantErr == nil && err != nil) {
				t.Fatalf("program result = %v, want %v", err, test.wantErr)
			}
			if runtime.GOOS == "darwin" {
				assertPTYBackground(t, output)
			}
			assertPTYLifecycle(t, output)
		})
	}
}

func TestVisiblePTYTextStripsStylesAcrossSegments(t *testing.T) {
	raw := []byte(
		"\x1b]11;?\x07" +
			"\x1b[38;2;156;163;175mRouting\x1b[m " +
			"\x1b[38;2;156;163;175mAutomatic · Availability unknown\x1b[m" +
			"\r\n\x1b[2mfooter\x1b[m",
	)
	visible := visiblePTYText(raw)
	if visible != "Routing Automatic · Availability unknown\nfooter" ||
		strings.ContainsRune(visible, '\x1b') {
		t.Fatalf("visible PTY text = %q", visible)
	}
}

func TestVisiblePTYTextPreservesCursorSpacingAndLineBreaks(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "vertical absolute position separates footer",
			raw:  "OpenCode · Endpoint absent\r\x1b[28dEnter Details",
			want: "OpenCode · Endpoint absent\nEnter Details",
		},
		{
			name: "default vertical absolute position",
			raw:  "first\x1b[dsecond",
			want: "first\nsecond",
		},
		{
			name: "vertical position at start",
			raw:  "\x1b[28dfooter",
			want: "footer",
		},
		{
			name: "vertical position after newline",
			raw:  "first\r\n\x1b[28dsecond",
			want: "first\nsecond",
		},
		{
			name: "cursor down separates footer",
			raw:  "OpenCode · Endpoint absent\r\x1b[21BEnter Details",
			want: "OpenCode · Endpoint absent\nEnter Details",
		},
		{
			name: "cursor next line",
			raw:  "first\x1b[Esecond",
			want: "first\nsecond",
		},
		{
			name: "forward cursor spacing",
			raw:  "left\x1b[3Cright\x1b[Cend",
			want: "left   right end",
		},
		{
			name: "cursor position column",
			raw:  "left\x1b[1;8Hright",
			want: "left   right",
		},
		{
			name: "horizontal vertical position column",
			raw:  "left\x1b[1;8fright",
			want: "left   right",
		},
		{
			name: "clear screen separates frames",
			raw:  "first\x1b[2Jsecond",
			want: "first\nsecond",
		},
		{
			name: "clear screen after newline",
			raw:  "first\r\n\x1b[2Jsecond",
			want: "first\nsecond",
		},
		{
			name: "styles across vertical position",
			raw:  "\x1b[1mfirst\x1b[m\r\x1b[28d\x1b[2msecond\x1b[m",
			want: "first\nsecond",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := visiblePTYText([]byte(test.raw)); got != test.want {
				t.Fatalf("visible PTY text = %q, want %q", got, test.want)
			}
		})
	}
}

func TestContainsSGRStyleIgnoresTerminalModes(t *testing.T) {
	if !containsSGRStyle([]byte("\x1b[1;38;2;196;184;232mselected\x1b[m")) {
		t.Fatal("SGR style was not detected")
	}
	if !containsSGRAttribute([]byte("\x1b[1mselected\x1b[m"), "1") {
		t.Fatal("bold SGR attribute was not detected")
	}
	if containsSGRStyle([]byte("\x1b[>4m\x1b[?1049h\x1b[=1;1u")) {
		t.Fatal("terminal lifecycle/input mode was misclassified as SGR styling")
	}
	if containsSGRAttribute([]byte("\x1b[>4m\x1b[?1049h"), "1") {
		t.Fatal("terminal lifecycle/input mode was misclassified as bold styling")
	}
	if containsSGRBackground([]byte("\x1b[38;2;48;146;60mforeground\x1b[m")) ||
		containsSGRBackground([]byte("\x1b[58;2;253;186;116munderline\x1b[m")) {
		t.Fatal("foreground or underline RGB component was misclassified as background")
	}
	if !containsSGRBackground([]byte("\x1b[48;2;48;146;60mbackground\x1b[m")) {
		t.Fatal("truecolor background was not detected")
	}
}

func TestPTYEnvironmentNormalizesColorProfiles(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	t.Setenv("COLORTERM", "inherited")
	t.Setenv("CLICOLOR", "0")
	t.Setenv("CLICOLOR_FORCE", "0")
	t.Setenv("FORCE_COLOR", "0")

	enabled := ptyEnvironment("/private/tmp/pty-color-enabled", ptyColorEnabled)
	assertPTYEnvironmentValue(t, enabled, "HOME", "/private/tmp/pty-color-enabled")
	assertPTYEnvironmentValue(t, enabled, "TERM", "xterm-256color")
	assertPTYEnvironmentValue(t, enabled, "COLORTERM", "truecolor")
	assertPTYEnvironmentValue(t, enabled, "CLICOLOR", "1")
	assertPTYEnvironmentValue(t, enabled, "CLICOLOR_FORCE", "1")
	assertPTYEnvironmentAbsent(t, enabled, "NO_COLOR", "FORCE_COLOR")
	assertPTYTermProgram(t, enabled)

	disabled := ptyEnvironment("/private/tmp/pty-color-disabled", ptyColorDisabled)
	assertPTYEnvironmentValue(t, disabled, "HOME", "/private/tmp/pty-color-disabled")
	assertPTYEnvironmentValue(t, disabled, "TERM", "xterm-256color")
	assertPTYEnvironmentValue(t, disabled, "NO_COLOR", "1")
	assertPTYEnvironmentValue(t, disabled, "CLICOLOR", "0")
	assertPTYEnvironmentValue(t, disabled, "CLICOLOR_FORCE", "0")
	assertPTYEnvironmentAbsent(t, disabled, "COLORTERM", "FORCE_COLOR")
	assertPTYTermProgram(t, disabled)

	noTTY := ptyEnvironment("/private/tmp/pty-no-tty", ptyNoTTY)
	assertPTYEnvironmentValue(t, noTTY, "HOME", "/private/tmp/pty-no-tty")
	assertPTYEnvironmentValue(t, noTTY, "TERM", "dumb")
	assertPTYEnvironmentValue(t, noTTY, "CLICOLOR", "0")
	assertPTYEnvironmentValue(t, noTTY, "CLICOLOR_FORCE", "0")
	assertPTYEnvironmentAbsent(t, noTTY, "NO_COLOR", "COLORTERM", "FORCE_COLOR")
	assertPTYTermProgram(t, noTTY)
}

func assertPTYTermProgram(t *testing.T, environment []string) {
	t.Helper()
	if value := ptyTermProgram(); value != "" {
		assertPTYEnvironmentValue(t, environment, "TERM_PROGRAM", value)
		return
	}
	assertPTYEnvironmentAbsent(t, environment, "TERM_PROGRAM")
}

func assertPTYEnvironmentValue(
	t *testing.T,
	environment []string,
	key string,
	want string,
) {
	t.Helper()
	prefix := key + "="
	matches := 0
	for _, entry := range environment {
		if strings.HasPrefix(entry, prefix) {
			matches++
			if entry != prefix+want {
				t.Fatalf("%s = %q, want %q", key, entry, prefix+want)
			}
		}
	}
	if matches != 1 {
		t.Fatalf("%s occurrence count = %d, want 1", key, matches)
	}
}

func assertPTYEnvironmentAbsent(
	t *testing.T,
	environment []string,
	keys ...string,
) {
	t.Helper()
	for _, key := range keys {
		prefix := key + "="
		for _, entry := range environment {
			if strings.HasPrefix(entry, prefix) {
				t.Fatalf("%s unexpectedly inherited as %q", key, entry)
			}
		}
	}
}

// The kind label uses disjoint glyphs: transcript matching must not depend on
// a renderer reusing a provider-label prefix through cursor edits.
const clipboardPTYKindLabel = "ZZZZZZ"

type clipboardPTYSetup struct {
	events     chan tui.AccountSetupEvent
	submitted  chan []byte
	cancelled  chan struct{}
	cancelOnce sync.Once
}

func (*clipboardPTYSetup) AccountSetupProviders() []tui.AccountSetupProvider {
	return []tui.AccountSetupProvider{{ProviderID: "sentinel", DisplayName: "SENTINEL Provider", Kinds: []tui.AccountSetupKind{{Kind: "personal", DisplayName: clipboardPTYKindLabel}}}}
}
func (*clipboardPTYSetup) AccountSetupAvailable() bool { return true }
func (setup *clipboardPTYSetup) StartAccountSetup(tui.AccountSetupRequest) tui.AccountSetupSession {
	return setup
}
func (setup *clipboardPTYSetup) NextAccountSetupEvent(ctx context.Context) tui.AccountSetupEvent {
	select {
	case event := <-setup.events:
		return event
	case <-ctx.Done():
		return tui.AccountSetupEvent{Kind: tui.AccountSetupFinished, Outcome: tui.AccountSetupCancelled}
	case <-setup.cancelled:
		return tui.AccountSetupEvent{Kind: tui.AccountSetupFinished, Outcome: tui.AccountSetupCancelled}
	}
}
func (setup *clipboardPTYSetup) SubmitAccountSetupInput(raw []byte) {
	setup.submitted <- bytes.Clone(raw)
}
func (setup *clipboardPTYSetup) CancelAccountSetup() {
	setup.cancelOnce.Do(func() { close(setup.cancelled) })
}
func (*clipboardPTYSetup) JoinAccountSetup(context.Context) tui.AccountSetupOutcome {
	return tui.AccountSetupCancelled
}

func TestTUIAuthorizationCopyAndBracketedPasteInRealPTY(t *testing.T) {
	for _, test := range []struct {
		name    string
		profile colorprofile.Profile
		mask    string
	}{
		{"NoTTY", colorprofile.NoTTY, "******"},
		{"TrueColor", colorprofile.TrueColor, "••••••"},
	} {
		t.Run(test.name, func(t *testing.T) { runAuthorizationCopyAndPastePTY(t, test.profile, test.mask) })
	}
}

func runAuthorizationCopyAndPastePTY(t *testing.T, profile colorprofile.Profile, mask string) {
	t.Helper()
	const oauthURL = "https://sentinel.invalid/authorize?state=SENTINEL_cC"
	const pasted = "https://sentinel.invalid/callback?code=SENTINEL_cC&state=SENTINEL_Cc"
	setup := &clipboardPTYSetup{events: make(chan tui.AccountSetupEvent, 2), submitted: make(chan []byte, 1), cancelled: make(chan struct{})}
	setup.events <- tui.AccountSetupEvent{Kind: tui.AccountSetupPresentation, Text: oauthURL}
	copied := make(chan string, 2)
	header := testMainTUIHeader()
	header.AccountSetup = setup
	header.ClipboardWriter = func(_ context.Context, text string) error { copied <- text; return nil }
	master, slave, baseline := openPTY(t)
	defer master.Close()
	defer slave.Close()
	var output synchronizedPTYBuffer
	read := make(chan error, 1)
	outputUpdated := make(chan struct{}, 1)
	go func() {
		buffer := make([]byte, 4096)
		for {
			n, err := master.Read(buffer)
			if n > 0 {
				_, _ = output.Write(buffer[:n])
				select {
				case outputUpdated <- struct{}{}:
				default:
				}
			}
			if bytes.Contains(output.Bytes(), []byte(ptyExitAltScreen)) {
				read <- nil
				return
			}
			if err != nil {
				read <- err
				return
			}
		}
	}()
	waitForMaskAfter := func(offset int) {
		t.Helper()
		timer := time.NewTimer(ptyAssertionTimeout)
		defer timer.Stop()
		for {
			// Both masks are valid: NoTTY uses ASCII, other profiles use Unicode.
			painted := output.Bytes()
			if offset <= len(painted) && (bytes.Contains(painted[offset:], []byte("******")) || bytes.Contains(painted[offset:], []byte("••••••"))) {
				return
			}
			select {
			case <-outputUpdated:
			case <-timer.C:
				t.Fatal("PTY did not render a contract-valid input mask")
			}
		}
	}
	program, err := tui.NewProgram(slave, slave, header)
	if err != nil {
		t.Fatal(err)
	}
	defer program.Kill()
	result := make(chan error, 1)
	go func() { _, err := program.Run(); result <- err }()
	waitForPTYBufferOutput(t, &output, []byte(ptyRequestBackground))
	program.Send(tea.BackgroundColorMsg{Color: color.Black})
	program.Send(tea.WindowSizeMsg{Width: 80, Height: 24})
	write := func(text string) {
		t.Helper()
		if _, err := master.Write([]byte(text)); err != nil {
			t.Fatal(err)
		}
	}
	waitForPTYBufferVisibleOutputAfter(t, &output, 0, ptyReadyText)
	program.Send(tea.ColorProfileMsg{Profile: profile})
	write("\r")
	waitForPTYBufferVisibleOutputAfter(t, &output, 0, "SENTINEL Provider")
	write("\r")
	waitForPTYBufferVisibleOutputAfter(t, &output, 0, clipboardPTYKindLabel)
	presentationOffset := len(output.Bytes())
	write("\r")
	waitForPTYBufferVisibleOutputAfter(t, &output, presentationOffset, "OAuth URL:")
	waitForPTYBufferVisibleOutputAfter(t, &output, presentationOffset, "Copy URL")
	firstCopyOffset := len(output.Bytes())
	write("c")
	select {
	case got := <-copied:
		if got != oauthURL {
			t.Fatal("PTY key copied altered URL")
		}
	case <-time.After(ptyAssertionTimeout):
		t.Fatal("PTY c did not reach clipboard writer")
	}
	// Wait until the first clipboard result is processed so the second copy
	// cannot race against an in-flight pending flag under load.
	waitForPTYBufferVisibleOutputAfter(t, &output, firstCopyOffset, "url copied")

	inputOffset := len(output.Bytes())
	setup.events <- tui.AccountSetupEvent{Kind: tui.AccountSetupInput, Text: "Paste code or callback.", NoEcho: true, MaximumBytes: 2048}
	waitForPTYBufferVisibleOutputAfter(t, &output, inputOffset, "Authorization code or link...")
	inputFrameOffset := len(output.Bytes())
	program.Send(tea.ClearScreen())
	waitForPTYBufferVisibleOutputAfter(t, &output, inputFrameOffset, "Copy URL")
	write("c")
	select {
	case got := <-copied:
		if got != oauthURL {
			t.Fatal("PTY c in input copied altered URL")
		}
	case <-time.After(ptyAssertionTimeout):
		t.Fatal("PTY c in input did not reach clipboard writer")
	}
	pasteMaskOffset := len(output.Bytes())
	write("\x1b[200~" + pasted + "\x1b[201~")
	// Observe the input transition, then request a full frame: raw transcript
	// matching does not reconstruct arbitrary incremental cursor edits.
	waitForMaskAfter(pasteMaskOffset)
	frameOffset := len(output.Bytes())
	program.Send(tea.ClearScreen())
	waitForPTYBufferVisibleOutputAfter(t, &output, frameOffset, mask+" "+strconv.Itoa(len(pasted))+" characters")
	write("\r")
	select {
	case got := <-setup.submitted:
		if string(got) != pasted {
			t.Fatal("PTY bracketed paste lost c/C or bytes")
		}
		clear(got)
	case <-time.After(ptyAssertionTimeout):
		t.Fatal("PTY paste did not submit")
	}
	select {
	case <-copied:
		t.Fatal("PTY paste triggered copy shortcut")
	default:
	}
	if strings.Contains(string(output.Bytes()), pasted) {
		t.Fatal("PTY echoed authorization input")
	}
	write("\x03")
	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("PTY interrupt: %v", err)
		}
	case <-time.After(ptyAssertionTimeout):
		t.Fatal("PTY authorization did not exit")
	}
	restored, err := unix.IoctlGetTermios(int(master.Fd()), setupPTYGetTermios)
	if err != nil || !reflect.DeepEqual(restored, baseline) {
		t.Fatal("PTY authorization did not restore terminal")
	}
	if err := slave.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-read:
		if err != nil && !errors.Is(err, unix.EIO) {
			t.Fatal(err)
		}
	case <-time.After(ptyAssertionTimeout):
		t.Fatal("PTY reader did not finish")
	}
	assertPTYLifecycle(t, output.Bytes())
	assertPTYBackground(t, output.Bytes())
}
