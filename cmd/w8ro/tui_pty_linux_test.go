//go:build heavy && linux

package main

import (
	"bytes"
	"os/exec"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

func TestLinuxPTYSttyBaselineEqualityAcrossTUI(t *testing.T) {
	binary := buildBinary(t, "")
	environment := ptyEnvironment(t.TempDir(), ptyColorEnabled)
	script := "stty -g; " + shellQuote(binary) + "; stty -g"
	session := startPTYProcess(
		t,
		"/bin/sh",
		[]string{"-c", script},
		t.TempDir(),
		environment,
	)
	answerPTYBackground(t, session, ptyDarkBackground, true)
	waitForPTYVisibleOutput(t, session, ptyReadyText)
	if _, err := session.master.Write([]byte("q")); err != nil {
		t.Fatal(err)
	}
	result := finishPTYProcess(t, session)
	if result.code != 0 || len(result.stderr) != 0 {
		t.Fatalf("stty session exit = %d, stderr = %q", result.code, result.stderr)
	}
	assertPTYBackground(t, result.stdout)
	enter := bytes.Index(result.stdout, []byte(ptyEnterAltScreen))
	exit := bytes.LastIndex(result.stdout, []byte(ptyExitAltScreen))
	if enter < 0 || exit <= enter {
		t.Fatalf("stty session alternate screen lifecycle missing: %q", result.stdout)
	}
	before := firstPTYPlainLine(visiblePTYText(result.stdout[:enter]))
	after := lastPTYPlainLine(visiblePTYText(result.stdout[exit+len(ptyExitAltScreen):]))
	if before == "" || after == "" {
		t.Fatalf("stty -g output missing: before=%q after=%q", before, after)
	}
	if before != after {
		t.Fatalf("stty -g state changed across the TUI: before=%q after=%q", before, after)
	}
}

func TestLinuxNonTTYArgumentlessInvocationPrintsByteExactHelp(t *testing.T) {
	binary := buildBinary(t, "")
	code, stdout, stderr := runBinary(t, binary, nil, t.TempDir(), nil)
	if code != 0 {
		t.Fatalf("argumentless non-TTY exit = %d, want 0", code)
	}
	if stderr != "" {
		t.Fatalf("argumentless non-TTY stderr = %q, want empty", stderr)
	}
	if stdout != processHelp {
		t.Fatalf("argumentless non-TTY stdout = %q, want byte-exact help", stdout)
	}
}

// TestLinuxPTYSignalHelperFailsClosedAfterProcessExit pins the PID-reuse
// guarantee: pidfd resolution must fail once the process has been reaped
// instead of addressing a recycled PID.

func TestLinuxPTYSignalHelperFailsClosedAfterProcessExit(t *testing.T) {
	command := exec.Command("/bin/true")
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	if err := command.Wait(); err != nil {
		t.Fatal(err)
	}
	pidfd, err := unix.PidfdOpen(command.Process.Pid, 0)
	if err == nil {
		_ = unix.Close(pidfd)
		t.Fatal("pidfd open succeeded for a reaped process")
	}
}

func signalPTYProcess(t *testing.T, session *ptyProcess, signal unix.Signal) {
	t.Helper()
	if session == nil || session.command == nil || session.command.Process == nil {
		t.Fatal("cannot signal a PTY session without a process")
	}
	pidfd, err := unix.PidfdOpen(session.command.Process.Pid, 0)
	if err != nil {
		t.Fatalf("pidfd open: %v", err)
	}
	defer unix.Close(pidfd)
	if err := unix.PidfdSendSignal(pidfd, signal, nil, 0); err != nil {
		t.Fatalf("pidfd signal: %v", err)
	}
}

func signalPTY(t *testing.T, session *ptyProcess, signal syscall.Signal) {
	t.Helper()
	signalPTYProcess(t, session, unix.Signal(signal))
}

func ptyPlatformEnvironment(environment []string) []string {
	return removeEnvironmentValues(environment, "TERM_PROGRAM")
}

func ptyTermProgram() string {
	return ""
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

func firstPTYPlainLine(visible string) string {
	for _, line := range strings.Split(visible, "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func lastPTYPlainLine(visible string) string {
	lines := strings.Split(visible, "\n")
	for index := len(lines) - 1; index >= 0; index-- {
		if trimmed := strings.TrimSpace(lines[index]); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
