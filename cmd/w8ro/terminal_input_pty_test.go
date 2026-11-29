//go:build heavy && (darwin || linux)

package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"golang.org/x/sys/unix"
)

// The child exercises the real terminal interaction with fixture services.
// info-unbound also exercises production composition without a bound profile,
// using a test-owned HOME; it observes the unavailable output and exit status.
func TestSetupTerminalPTYChild(t *testing.T) {
	mode := os.Getenv("W8RO_TEST_SETUP_PTY_MODE")
	if mode == "" {
		return
	}
	input := os.Stdin
	if path := os.Getenv("W8RO_TEST_SETUP_PTY_INPUT"); path != "" {
		var err error
		input, err = os.OpenFile(path, os.O_RDONLY|syscall.O_NOCTTY, 0)
		if err != nil {
			t.Fatal("cannot open fixture terminal")
		}
		defer input.Close()
		os.Stdin = input
	}
	interaction, err := newTerminalSetupInteraction(input, os.Stdout)
	if err != nil {
		t.Fatal("terminal construction failed")
	}
	bound := 8 * time.Second
	if mode == "deadline" || mode == "info-deadline" {
		bound = 2 * time.Second
	}
	ctx, release := accountCommandContext(true, bound)
	defer release()
	if strings.HasPrefix(mode, "info-") {
		runConnectionInfoPTYChild(t, ctx, input, interaction, mode)
	} else if mode == "guided" {
		service := &setupCLIFakeService{accountReadiness: []bool{false}, errAt: "account_add"}
		var stderr bytes.Buffer
		code := executeSetup(ctx, service, interaction, true, os.Stdout, &stderr)
		if code != 1 || service.addCalls != 1 || stderr.String() != "w8ro: setup_unavailable\n" {
			t.Fatal("guided setup did not consume its first approval")
		}
	} else {
		result, err := interaction.ReadInput(ctx, setupInputRequest(t, app.SetupInputNoEcho))
		defer clear(result)
		if mode == "secret" {
			if err != nil || !bytes.Equal(result, []byte("SENTINEL_PTY_SECRET")) {
				t.Fatal("no-echo read failed")
			}
		} else if err == nil || err.Error() != codeAccountUnavailable || result != nil || ctx.Err() == nil {
			t.Fatal("interrupted read did not fail closed")
		}
	}
	if _, err := io.WriteString(os.Stdout, "\nfixture interaction complete\n"); err != nil {
		t.Fatal(err)
	}
}

func TestSetupTerminalInteractionInRealPTY(t *testing.T) {
	for _, input := range []string{"inherited", "slave", "controlling"} {
		for _, mode := range []string{"guided", "secret", "deadline", "SIGINT", "SIGTERM", "info-y", "info-yes", "info-empty", "info-n", "info-no", "info-deadline", "info-SIGINT", "info-SIGTERM", "info-unbound"} {
			t.Run(input+"/"+mode, func(t *testing.T) {
				master, slave, baseline := openPTY(t)
				defer master.Close()
				defer slave.Close()
				// Existing TUI helpers start raw. Restore canonical input and
				// enable ECHO so the guided/no-echo contract is exercised as
				// on an ordinary terminal, with a non-vacuous restore check.
				baseline.Lflag |= unix.ECHO | unix.ICANON | unix.ISIG
				if err := unix.IoctlSetTermios(int(slave.Fd()), setupPTYSetTermios, baseline); err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
				defer cancel()
				command := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSetupTerminalPTYChild$")
				command.Dir = t.TempDir()
				home := t.TempDir()
				command.Env = append(ptyEnvironment(home, ptyNoTTY), "W8RO_TEST_SETUP_PTY_MODE="+mode, "W8RO_TEST_SETUP_PTY_HOME="+home)
				if input == "slave" {
					command.Env = append(command.Env, "W8RO_TEST_SETUP_PTY_INPUT="+slave.Name())
				} else if input == "controlling" {
					command.Env = append(command.Env, "W8RO_TEST_SETUP_PTY_INPUT=/dev/tty")
				}
				command.Stdin, command.Stdout = slave, slave
				command.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
				var output, stderr synchronizedPTYBuffer
				command.Stderr = &stderr
				if err := command.Start(); err != nil {
					t.Fatal(err)
				}
				wait := make(chan error, 1)
				read := make(chan error, 1)
				go func() { wait <- command.Wait() }()
				go func() { _, err := io.Copy(&output, master); read <- err }()
				waited := false
				// Cleanup also joins both child and reader on an assertion failure.
				defer func() {
					cancel()
					_ = command.Process.Kill()
					if !waited {
						select {
						case <-wait:
						case <-time.After(2 * time.Second):
							t.Error("fixture process did not stop")
						}
					}
					_ = slave.Close()
					_ = master.Close()
					select {
					case <-read:
					case <-time.After(2 * time.Second):
						t.Error("fixture output reader did not stop")
					}
				}()
				if mode != "info-unbound" {
					prompt := "Safe prompt"
					if mode == "guided" {
						prompt = "Continue with Google account setup? Type yes to continue."
					}
					if strings.HasPrefix(mode, "info-") {
						prompt = "Continue? [Y/n] "
					}
					waitForPTYBufferOutput(t, &output, []byte(prompt))
					settings, err := unix.IoctlGetTermios(int(slave.Fd()), setupPTYGetTermios)
					normalEcho := mode == "guided" || strings.HasPrefix(mode, "info-")
					if err != nil || normalEcho && settings.Lflag&unix.ECHO != baseline.Lflag&unix.ECHO || !normalEcho && settings.Lflag&unix.ECHO != 0 {
						t.Fatal("prompt has the wrong echo mode")
					}
					switch mode {
					case "guided":
						_, err := io.WriteString(master, "yes\n")
						if err != nil {
							t.Fatal(err)
						}
					case "info-y":
						if _, err := io.WriteString(master, "y\n"); err != nil {
							t.Fatal(err)
						}
					case "info-yes":
						if _, err := io.WriteString(master, "yes\n"); err != nil {
							t.Fatal(err)
						}
					case "info-no":
						if _, err := io.WriteString(master, "no\n"); err != nil {
							t.Fatal(err)
						}
					case "info-empty":
						if _, err := io.WriteString(master, "\n"); err != nil {
							t.Fatal(err)
						}
					case "info-n":
						if _, err := io.WriteString(master, "n\n"); err != nil {
							t.Fatal(err)
						}
					case "secret":
						_, err := io.WriteString(master, "SENTINEL_PTY_SECRET\n")
						if err != nil {
							t.Fatal(err)
						}
					case "SIGINT", "SIGTERM", "info-SIGINT", "info-SIGTERM":
						signal := syscall.SIGINT
						if mode == "SIGTERM" || mode == "info-SIGTERM" {
							signal = syscall.SIGTERM
						}
						if err := command.Process.Signal(signal); err != nil {
							t.Fatal(err)
						}
					}
				}
				select {
				case err := <-wait:
					waited = true
					if err != nil {
						t.Fatalf("fixture failed: %v stderr=%q", err, stderr.Bytes())
					}
				case <-ctx.Done():
					t.Fatal("fixture did not terminate within bound")
				}
				settings, err := unix.IoctlGetTermios(int(master.Fd()), setupPTYGetTermios)
				if err != nil || !reflect.DeepEqual(settings, baseline) {
					t.Fatalf("terminal settings were not restored exactly: got=%#v want=%#v err=%v", settings, baseline, err)
				}
				waitForPTYBufferOutput(t, &output, []byte("fixture interaction complete"))
				text := strings.ReplaceAll(string(output.Bytes()), "\r\n", "\n")
				answers := map[string]string{"info-y": "y", "info-yes": "yes", "info-n": "n", "info-no": "no", "info-empty": ""}
				if answer, ok := answers[mode]; ok && !strings.Contains(text, "Continue? [Y/n] "+answer+"\n") {
					t.Fatalf("typed answer was not echoed: %q", text)
				}
				if mode == "info-unbound" {
					wantGuidance := "w8ro: account_unavailable: " + buildProfilesUnboundGuidance + "\n"
					if !strings.Contains(text, wantGuidance) {
						t.Fatalf("unbound output lacks guidance %q: %q", wantGuidance, text)
					}
					for _, forbidden := range []string{accountInfoDescriptor(t).AccountKinds[0].ConnectionInfo.Text(), "Continue? [Y/n] "} {
						if strings.Contains(text, forbidden) {
							t.Fatalf("unbound output must not present %q before rejection: %q", forbidden, text)
						}
					}
				}
				if len(stderr.Bytes()) != 0 || strings.Contains(string(output.Bytes()), "SENTINEL_PTY_SECRET") {
					t.Fatal("interaction emitted stderr or echoed secret input")
				}
			})
		}
	}
}
