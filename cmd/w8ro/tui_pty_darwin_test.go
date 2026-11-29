//go:build heavy && darwin

package main

import (
	"bytes"
	"errors"
	"image/color"
	"io"
	"os"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/abenzerps/w8ro/internal/platforms"
	"github.com/abenzerps/w8ro/internal/tui"
	"golang.org/x/sys/unix"
)

func TestBuiltBinaryExplicitCLIParityInRealPTY(t *testing.T) {
	// This guard targets the prior multi-second terminal-query init stall, not
	// scheduler latency under full-suite race instrumentation. Three seconds
	// tolerates loaded harness overhead while still rejecting that 5s regression.
	const explicitCLIStartupLimit = 3 * time.Second

	binary := buildBinary(t, "")
	home := t.TempDir()
	workDir := t.TempDir()
	environment := ptyEnvironment(home, ptyColorEnabled)
	tests := []struct {
		name string
		args []string
	}{
		{name: "help", args: []string{"help"}},
		{name: "version", args: []string{"version"}},
		{name: "doctor", args: []string{"doctor"}},
		{name: "account list", args: []string{"account", "list"}},
		{name: "account list json", args: []string{"account", "list", "--json"}},
		{name: "models list json", args: []string{"models", "list", "--json"}},
		{name: "quota show json", args: []string{"quota", "show", "--json"}},
		{name: "unknown", args: []string{"does-not-exist"}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			pipeCode, pipeStdout, pipeStderr := runBinary(
				t,
				binary,
				test.args,
				workDir,
				environment,
			)

			session := startPTYProcess(t, binary, test.args, workDir, environment)
			pty := finishPTYProcess(t, session)
			if pty.code != pipeCode {
				t.Fatalf("PTY exit = %d, pipe exit = %d", pty.code, pipeCode)
			}
			if !bytes.Equal(pty.stdout, []byte(pipeStdout)) {
				t.Fatalf("PTY stdout = %q, pipe stdout = %q", pty.stdout, pipeStdout)
			}
			if !bytes.Equal(pty.stderr, []byte(pipeStderr)) {
				t.Fatalf("PTY stderr = %q, pipe stderr = %q", pty.stderr, pipeStderr)
			}
			if bytes.Contains(pty.stdout, []byte{0x1b}) {
				t.Fatalf("explicit CLI stdout contains escape sequence: %q", pty.stdout)
			}
			if test.name == "help" {
				if pty.duration >= explicitCLIStartupLimit {
					t.Fatalf(
						"explicit TTY help startup = %v, want under %v",
						pty.duration,
						explicitCLIStartupLimit,
					)
				}
			}
		})
	}
}

func TestBuiltBinaryTUITextFallbackInRealPTY(t *testing.T) {
	binary := buildBinary(t, "")
	environment := ptyEnvironment(t.TempDir(), ptyNoTTY)
	session := startPTYProcess(t, binary, nil, t.TempDir(), environment)
	answerPTYBackground(t, session, ptyDarkBackground, false)
	waitForPTYVisibleOutput(t, session, ptyReadyText)
	waitForPTYVisibleOutput(t, session, "Add Account [selected]")

	resizeOffset := len(session.stdout.Bytes())
	if err := unix.IoctlSetWinsize(
		int(session.master.Fd()),
		unix.TIOCSWINSZ,
		&unix.Winsize{Col: 72, Row: 20},
	); err != nil {
		t.Fatal(err)
	}
	if err := session.command.Process.Signal(syscall.SIGWINCH); err != nil {
		t.Fatal(err)
	}
	const rootFooter = "? Help  q Quit"
	waitForPTYVisibleOutputAfter(t, session, resizeOffset, "Add Account [selected]")
	waitForPTYVisibleOutputAfter(t, session, resizeOffset, "Enter Open")
	waitForPTYVisibleOutputAfter(t, session, resizeOffset, rootFooter)
	resized := visiblePTYText(session.stdout.Bytes()[resizeOffset:])
	if strings.Contains(resized, "Tab ") || strings.Contains(resized, "[focused]") {
		t.Fatalf("normal root exposes a context focus target: %q", resized)
	}

	// A navigation probe after Tab must still move the menu selection. Inspect
	// only new output; an inert Tab need not produce a terminal redraw itself.
	tabOffset := len(session.stdout.Bytes())
	if _, err := session.master.Write([]byte("\ts")); err != nil {
		t.Fatal(err)
	}
	waitForPTYVisibleOutputAfter(t, session, tabOffset, "Manage Accounts [selected]")
	if output := visiblePTYText(session.stdout.Bytes()[tabOffset:]); strings.Contains(output, "focused]") {
		t.Fatalf("Tab moved focus away from the root menu: %q", output)
	}

	helpOffset := len(session.stdout.Bytes())
	if _, err := session.master.Write([]byte("?")); err != nil {
		t.Fatal(err)
	}
	waitForPTYVisibleOutputAfter(t, session, helpOffset, "Keyboard Help [focused]")
	waitForPTYVisibleOutputAfter(t, session, helpOffset, "Esc Close")
	returnOffset := len(session.stdout.Bytes())
	if _, err := session.master.Write([]byte("q")); err != nil {
		t.Fatal(err)
	}
	// Returning from help redraws the menu row, exposing the selected item's
	// full identity even when the earlier navigation used cursor-addressed diffs.
	waitForPTYVisibleOutputAfter(t, session, returnOffset, "Manage Accounts [selected]")
	waitForPTYVisibleOutputAfter(t, session, returnOffset, "Enter Open")
	waitForPTYVisibleOutputAfter(t, session, returnOffset, "? Help  q Quit")
	if output := visiblePTYText(session.stdout.Bytes()[returnOffset:]); strings.Contains(output, "Tab ") || strings.Contains(output, "[focused]") {
		t.Fatalf("returned root retained help focus: %q", output)
	}
	if _, err := session.master.Write([]byte("q")); err != nil {
		t.Fatal(err)
	}

	result := finishPTYProcess(t, session)
	if result.code != 0 || len(result.stderr) != 0 {
		t.Fatalf("NoTTY TUI exit = %d, stderr = %q", result.code, result.stderr)
	}
	if containsSGRStyle(result.stdout) {
		t.Fatalf("NoTTY output contains SGR styling: %q", result.stdout)
	}
	visible := visiblePTYText(result.stdout)
	for _, text := range []string{
		"Add Account [selected]",
		"focused]",
	} {
		if !strings.Contains(visible, text) {
			t.Fatalf("NoTTY fallback %q missing: %q", text, visible)
		}
	}
	assertPTYBackground(t, result.stdout)
	assertPTYLifecycle(t, result.stdout)
}

func TestTUIPlatformScreenInRealPTY(t *testing.T) {
	registry, err := platforms.NewRegistry("")
	if err != nil {
		t.Fatal(err)
	}
	descriptors := registry.Descriptors()
	if len(descriptors) == 0 {
		t.Fatal("platform registry is empty")
	}

	userHome, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	home, err := os.MkdirTemp(userHome, ".w8ro-tui-platform-pty-")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(home); err != nil {
			t.Errorf("remove isolated platform PTY home: %v", err)
		}
	})
	homeInfo, err := os.Stat(home)
	if err != nil {
		t.Fatal(err)
	}
	if !homeInfo.IsDir() || homeInfo.Mode().Perm() != 0o700 {
		t.Fatalf("isolated platform PTY home mode = %v", homeInfo.Mode())
	}
	t.Setenv("HOME", home)
	t.Setenv("OPENCLAW_CONFIG_PATH", "")
	t.Setenv("OPENCLAW_STATE_DIR", "")

	platformsReader, platformActions := composeTUIPlatforms()
	header := testMainTUIHeader()
	header.Platforms = platformsReader
	header.PlatformActions = platformActions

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

	program, err := tui.NewProgram(input, slave, header)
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
	program.Send(tea.ColorProfileMsg{Profile: 1})
	program.Send(tea.BackgroundColorMsg{Color: color.Black})
	program.Send(tea.WindowSizeMsg{Width: 80, Height: 24})
	waitForPTYBufferVisibleOutputAfter(t, &output, 0, ptyReadyText)
	settledOffset := len(output.Bytes())
	for range 4 {
		program.Send(tea.KeyPressMsg(tea.Key{Text: "s", Code: 's'}))
	}
	program.Send(tea.KeyPressMsg(tea.Key{Code: tea.KeyEnter}))
	for _, descriptor := range descriptors {
		waitForPTYBufferVisibleOutputAfter(
			t,
			&output,
			settledOffset,
			descriptor.DisplayName,
		)
	}

	frameOutputOffset := len(output.Bytes())
	program.Send(tea.WindowSizeMsg{Width: 96, Height: 28})
	for _, descriptor := range descriptors {
		waitForPTYBufferVisibleOutputAfter(
			t,
			&output,
			frameOutputOffset,
			descriptor.DisplayName,
		)
	}
	for range 2 {
		program.Send(tea.KeyPressMsg(tea.Key{Text: "q", Code: 'q'}))
	}

	var runErr error
	select {
	case runErr = <-result:
	case <-time.After(5 * time.Second):
		program.Kill()
		t.Fatal("platform screen PTY program did not terminate")
	}
	if runErr != nil {
		t.Fatalf("platform screen PTY run error = %v", runErr)
	}
	current, termiosErr := unix.IoctlGetTermios(int(master.Fd()), unix.TIOCGETA)
	if termiosErr != nil {
		t.Fatal(termiosErr)
	}
	if !reflect.DeepEqual(current, baseline) {
		t.Fatalf(
			"platform screen PTY terminal state was not restored:\ncurrent=%#v\nbaseline=%#v",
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
			t.Fatalf("platform screen PTY read failed: %v", readErr)
		}
	case <-time.After(2 * time.Second):
		_ = master.Close()
		t.Fatal("platform screen PTY reader did not terminate")
	}
	if err := master.Close(); err != nil {
		t.Fatal(err)
	}

	ptyOutput := output.Bytes()
	visible := visiblePTYText(ptyOutput[frameOutputOffset:])
	if strings.Contains(visible, "Platforms could not be read.") {
		t.Fatalf("platform screen reported unavailable: %q", visible)
	}
	if strings.Contains(visible, "Identity:") {
		t.Fatalf("platform list fabricated an identity value: %q", visible)
	}
	lines := strings.Split(visible, "\n")
	for _, descriptor := range descriptors {
		expected := descriptor.DisplayName + " · Not connected"
		found := false
		for _, line := range lines {
			normalized := strings.Join(strings.Fields(line), " ")
			normalized = strings.TrimPrefix(normalized, "● ")
			normalized = strings.TrimSuffix(normalized, " [selected]")
			if normalized == expected {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("platform PTY row %q missing: %q", expected, visible)
		}
		t.Logf("platform PTY row: %s", expected)
	}
	assertPTYBackground(t, ptyOutput)
	assertPTYLifecycle(t, ptyOutput)
}

func TestTUIContinueSetupInRealPTY(t *testing.T) {
	tests := []struct {
		name       string
		profile    ptyColorProfile
		background string
	}{
		{
			name:       "dark",
			profile:    ptyColorEnabled,
			background: ptyDarkBackground,
		},
		{
			name:       "light",
			profile:    ptyColorEnabled,
			background: ptyLightBackground,
		},
		{
			name:       "no color",
			profile:    ptyColorDisabled,
			background: ptyDarkBackground,
		},
		{
			name:       "NoTTY",
			profile:    ptyNoTTY,
			background: ptyDarkBackground,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			output, settledOffset, err := runDirectContinueSetupTUIInPTY(
				t,
				test.profile,
				test.background,
			)
			if err != nil {
				t.Fatalf("Continue Setup run error = %v", err)
			}
			visible := visiblePTYText(output[settledOffset:])
			for _, text := range []string{
				"Diagnostics",
				"Gateway Status",
				"About",
				"Continue Setup",
				"Account · Action required",
				"Platform · Action required",
				"Background service · Action required",
			} {
				if !strings.Contains(visible, text) {
					t.Fatalf("System entry %q missing: %q", text, visible)
				}
			}
			if test.profile == ptyNoTTY {
				if containsSGRStyle(output[settledOffset:]) {
					t.Fatalf("NoTTY Continue Setup contains SGR: %q", output)
				}
			} else {
				assertPTYColorProfile(t, output[settledOffset:], test.profile)
			}
			assertPTYBackground(t, output)
			assertPTYLifecycle(t, output)
		})
	}
}

func TestBuiltBinaryTUINameStyleInRealPTY(t *testing.T) {
	binary := buildBinary(t, "")
	environment := ptyEnvironment(t.TempDir(), ptyColorEnabled)
	session := startPTYProcess(
		t,
		binary,
		nil,
		t.TempDir(),
		environment,
	)
	answerPTYBackground(t, session, ptyDarkBackground, true)
	waitForPTYVisibleOutput(t, session, ptyReadyText)
	if _, err := session.master.Write([]byte("\r")); err != nil {
		t.Fatal(err)
	}
	waitForPTYVisibleOutput(t, session, "Google Gemini")
	offset := len(session.stdout.Bytes())
	if _, err := session.master.Write([]byte("\r")); err != nil {
		t.Fatal(err)
	}
	waitForPTYVisibleOutputAfter(t, session, offset, "About this connection")
	rawTransition := bytes.Clone(session.stdout.Bytes()[offset:])
	if !bytes.Contains(rawTransition, []byte("Google Gemini")) {
		t.Fatalf(
			"logical provider name contains an internal terminal style boundary: %q",
			rawTransition,
		)
	}
	if _, err := session.master.Write([]byte{0x03}); err != nil {
		t.Fatal(err)
	}
	result := finishPTYProcess(t, session)
	if result.code != 0 || len(result.stderr) != 0 {
		t.Fatalf(
			"name-style regression exit=%d stderr=%q",
			result.code,
			result.stderr,
		)
	}
	assertPTYLifecycle(t, result.stdout)
}

func TestBuiltBinaryTUIAddAccountSelectionStartsAuthorizationInRealPTY(t *testing.T) {
	binary := buildBinary(t, "")
	environment := ptyEnvironment(t.TempDir(), ptyNoTTY)
	session := startPTYProcess(
		t,
		binary,
		nil,
		t.TempDir(),
		environment,
	)
	answerPTYBackground(t, session, ptyDarkBackground, false)
	waitForPTYVisibleOutput(t, session, ptyReadyText)
	waitForPTYVisibleOutput(t, session, "Add Account [selected]")
	for _, text := range []string{
		"Google Gemini",
		"About this connection",
	} {
		if _, err := session.master.Write([]byte("\r")); err != nil {
			t.Fatal(err)
		}
		waitForPTYVisibleOutput(t, session, text)
	}
	offset := len(session.stdout.Bytes())
	if _, err := session.master.Write([]byte("\r")); err != nil {
		t.Fatal(err)
	}
	waitForPTYVisibleOutputAfter(
		t,
		session,
		offset,
		"This build cannot authorize accounts.",
	)
	if _, err := session.master.Write([]byte{0x03}); err != nil {
		t.Fatal(err)
	}

	result := finishPTYProcess(t, session)
	if result.code != 0 || len(result.stderr) != 0 {
		t.Fatalf(
			"Add Account direct authorization exit=%d stderr=%q",
			result.code,
			result.stderr,
		)
	}
	visible := visiblePTYText(result.stdout[offset:])
	if !strings.Contains(visible, "This build cannot authorize accounts.") ||
		strings.Contains(visible, "Review Plan") ||
		strings.Contains(visible, "Confirm Account Setup") ||
		strings.Contains(visible, "Cancel [selected]") {
		t.Fatalf("Add Account direct authorization transition = %q", visible)
	}
	if containsSGRStyle(result.stdout[offset:]) {
		t.Fatalf("NoTTY Add Account result contains SGR: %q", result.stdout)
	}
	assertPTYBackground(t, result.stdout)
	assertPTYLifecycle(t, result.stdout)
}

func runDirectContinueSetupTUIInPTY(
	t *testing.T,
	profile ptyColorProfile,
	background string,
) ([]byte, int, error) {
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
	waitForPTYBufferVisibleOutputAfter(t, &output, 0, ptyReadyText)
	initialFrameOffset := len(output.Bytes())
	profileMessage := tea.ColorProfileMsg{}
	switch profile {
	case ptyColorEnabled:
		profileMessage.Profile = 5
	case ptyColorDisabled:
		profileMessage.Profile = 2
	case ptyNoTTY:
		profileMessage.Profile = 1
	default:
		program.Kill()
		t.Fatalf("unknown PTY color profile: %d", profile)
	}
	program.Send(profileMessage)
	backgroundColor := color.Black
	if background == ptyLightBackground {
		backgroundColor = color.White
	}
	program.Send(tea.BackgroundColorMsg{Color: backgroundColor})
	if profile == ptyColorEnabled {
		waitForPTYBufferOutput(t, &output, []byte("38;2;"))
	}
	program.Send(tea.WindowSizeMsg{Width: 96, Height: 28})
	waitForPTYBufferVisibleOutputAfter(
		t,
		&output,
		initialFrameOffset,
		ptyReadyText,
	)
	settledOffset := len(output.Bytes())

	for range 7 {
		program.Send(tea.KeyPressMsg(tea.Key{Text: "s", Code: 's'}))
	}
	program.Send(tea.KeyPressMsg(tea.Key{Code: tea.KeyEnter}))
	waitForPTYBufferVisibleOutputAfter(
		t,
		&output,
		settledOffset,
		"Continue Setup",
	)
	for range 3 {
		program.Send(tea.KeyPressMsg(tea.Key{Text: "s", Code: 's'}))
	}
	program.Send(tea.KeyPressMsg(tea.Key{Code: tea.KeyEnter}))
	for _, text := range []string{
		"Account · Action required",
		"Platform · Action required",
		"Background service · Action required",
	} {
		waitForPTYBufferVisibleOutputAfter(
			t,
			&output,
			settledOffset,
			text,
		)
	}
	for range 3 {
		program.Send(tea.KeyPressMsg(tea.Key{Text: "q", Code: 'q'}))
	}

	var runErr error
	select {
	case runErr = <-result:
	case <-time.After(5 * time.Second):
		program.Kill()
		t.Fatal("direct Continue Setup PTY program did not terminate")
	}
	current, termiosErr := unix.IoctlGetTermios(int(master.Fd()), unix.TIOCGETA)
	if termiosErr != nil {
		t.Fatal(termiosErr)
	}
	if !reflect.DeepEqual(current, baseline) {
		t.Fatalf(
			"direct Continue Setup PTY terminal state was not restored:\ncurrent=%#v\nbaseline=%#v",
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
			t.Fatalf("direct Continue Setup PTY read failed: %v", readErr)
		}
	case <-time.After(2 * time.Second):
		_ = master.Close()
		t.Fatal("direct Continue Setup PTY reader did not terminate")
	}
	if err := master.Close(); err != nil {
		t.Fatal(err)
	}
	return output.Bytes(), settledOffset, runErr
}

func signalPTY(t *testing.T, session *ptyProcess, signal syscall.Signal) {
	t.Helper()
	if err := session.command.Process.Signal(signal); err != nil {
		t.Fatal(err)
	}
}

func ptyPlatformEnvironment(environment []string) []string {
	return replaceEnvironmentValue(environment, "TERM_PROGRAM", "Apple_Terminal")
}

func ptyTermProgram() string {
	return "Apple_Terminal"
}
