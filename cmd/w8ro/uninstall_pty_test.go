//go:build heavy && (darwin || linux)

package main

import (
	"context"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/lifecycle"
	"golang.org/x/sys/unix"
)

func TestUninstallPTYChild(t *testing.T) {
	mode := os.Getenv("W8RO_UNINSTALL_PTY_MODE")
	if mode == "" {
		return
	}
	c := uninstallCommandFixture(t)
	c.remover.Home = os.Getenv("HOME")
	c.remover.Platforms = func(context.Context) ([]lifecycle.UninstallPlatform, error) {
		return []lifecycle.UninstallPlatform{{ID: "hermes", Name: "Hermes", Connected: true}}, nil
	}
	c.remover.Disconnect = func(context.Context, string) error { return nil }
	c.remover.RemoveService = func(context.Context) (bool, error) { return true, nil }
	c.context = installSignalContext
	c.snapshot = installOutputSnapshot
	c.terminal = openUninstallTerminal
	if mode == "service" {
		ctx, guard := lifecycle.NewSignalContext(context.Background())
		signals := make(chan os.Signal, 1)
		signal.Notify(signals, os.Interrupt)
		received, joined, stop := make(chan struct{}), make(chan struct{}), make(chan struct{})
		go func() {
			defer close(joined)
			select {
			case <-signals:
				guard.Receive()
				close(received)
			case <-stop:
			}
		}()
		c.context = func() (context.Context, func()) {
			return ctx, func() { signal.Stop(signals); close(stop); guard.Cancel(); <-joined }
		}
		c.remover.RemoveService = func(ctx context.Context) (bool, error) {
			_, _ = io.WriteString(os.Stderr, "fixture service\n")
			select {
			case <-received:
			case <-time.After(10 * time.Second):
				t.Fatal("signal not received")
			}
			if ctx.Err() != nil {
				t.Fatal("step was interrupted")
			}
			return true, nil
		}
	}
	args := []string{}
	if mode == "yes" || mode == "service" || mode == "canonical" || mode == "othercopy" {
		args = []string{"--yes"}
	}
	if mode == "purge" || mode == "keep-purge" {
		args = []string{"--yes", "--purge"}
		if mode == "keep-purge" {
			args = append(args, "--keep-connections")
		}
	}
	if mode == "absent-purge" {
		args = []string{"--yes", "--purge", "--keep-connections"}
	}
	if mode == "keep" || mode == "absent-keep" {
		args = []string{"--keep-connections"}
	}
	os.Exit(runUninstallCommand(args, os.Stdin, os.Stdout, os.Stderr, c))
}

func TestUninstallRealPTY(t *testing.T) {
	for _, mode := range []string{"enter", "no", "invalid", "eof", "interrupt", "service", "keep", "yes", "canonical", "othercopy", "data-yes", "data-invalid", "data-eof", "data-interrupt", "purge", "keep-purge", "absent-keep", "absent-purge"} {
		t.Run(mode, func(t *testing.T) {
			master, slave, baseline := openPTY(t)
			defer master.Close()
			defer slave.Close()
			baseline.Lflag |= unix.ECHO | unix.ICANON | unix.ISIG
			baseline.Cc[unix.VEOF] = 4
			if err := unix.IoctlSetTermios(int(slave.Fd()), setupPTYSetTermios, baseline); err != nil {
				t.Fatal(err)
			}
			home := serviceLockTestHome(t)
			if !strings.HasPrefix(mode, "absent-") {
				writeStateFixture(t, home, []byte("SENTINEL_PTY_DATA"), 0600)
			}
			binary := os.Args[0]
			canonical := filepath.Join(home, ".local/bin/w8ro")
			if mode == "canonical" || mode == "othercopy" {
				raw, err := os.ReadFile(binary)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Dir(canonical), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(canonical, raw, 0700); err != nil {
					t.Fatal(err)
				}
				if mode == "canonical" {
					binary = canonical
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			command := exec.CommandContext(ctx, binary, "-test.run=^TestUninstallPTYChild$")
			command.Env = append(ptyEnvironment(home, ptyNoTTY), "W8RO_UNINSTALL_PTY_MODE="+mode, "NO_COLOR=1", "CI=", "TERM=xterm-256color")
			command.Stdin, command.Stdout = slave, slave
			command.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
			var out, stderr synchronizedPTYBuffer
			command.Stderr = &stderr
			if err := command.Start(); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			read := make(chan struct{})
			go func() { done <- command.Wait() }()
			go func() { _, _ = io.Copy(&out, master); close(read) }()
			defer func() { cancel(); _ = command.Process.Kill(); _ = slave.Close(); _ = master.Close(); <-read }()
			if mode == "service" {
				waitForPTYBufferOutput(t, &stderr, []byte("fixture service"))
				if err := command.Process.Signal(os.Interrupt); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "enter" || mode == "no" || mode == "invalid" || mode == "eof" || mode == "interrupt" || strings.HasPrefix(mode, "data-") {
				waitForPTYBufferOutput(t, &out, []byte("Disconnect Hermes from w8ro? [Y/n] "))
				answer := []byte("\n")
				switch mode {
				case "no":
					answer = []byte("n\n")
				case "invalid":
					answer = []byte("maybe\n")
				case "eof":
					answer = []byte{4}
				case "interrupt":
					answer = nil
					if err := command.Process.Signal(os.Interrupt); err != nil {
						t.Fatal(err)
					}
				}
				if len(answer) > 0 {
					if _, err := master.Write(answer); err != nil {
						t.Fatal(err)
					}
				}
			}
			if mode == "enter" || mode == "no" || mode == "keep" || strings.HasPrefix(mode, "data-") {
				waitForPTYBufferOutput(t, &out, []byte("Also delete your accounts and settings in ~/.w8ro? This cannot be undone. [y/N] "))
				answer := []byte("\n")
				switch mode {
				case "data-yes":
					answer = []byte("yes\n")
				case "data-invalid":
					answer = []byte("maybe\n")
				case "data-eof":
					answer = []byte{4}
				case "data-interrupt":
					answer = nil
					if err := command.Process.Signal(os.Interrupt); err != nil {
						t.Fatal(err)
					}
				}
				if len(answer) > 0 {
					if _, err := master.Write(answer); err != nil {
						t.Fatal(err)
					}
				}
			}

			want := 0
			if mode == "interrupt" || mode == "service" || mode == "data-interrupt" {
				want = 130
			}
			if mode == "invalid" || mode == "eof" || mode == "data-invalid" || mode == "data-eof" {
				want = 1
			}
			select {
			case err := <-done:
				code := 0
				if err != nil {
					exit, ok := err.(*exec.ExitError)
					if !ok {
						t.Fatal(err)
					}
					code = exit.ExitCode()
				}
				if code != want {
					t.Fatalf("exit %d want %d stderr=%s output=%q", code, want, stderr.Bytes(), out.Bytes())
				}
			case <-ctx.Done():
				t.Fatal("PTY timeout")
			}
			after, err := unix.IoctlGetTermios(int(master.Fd()), setupPTYGetTermios)
			if err != nil || !reflect.DeepEqual(after, baseline) {
				t.Fatal("terminal settings changed")
			}
			_ = slave.Close()
			select {
			case <-read:
			case <-ctx.Done():
				t.Fatal("PTY reader timeout")
			}
			text := string(out.Bytes())
			if !strings.Contains(text, "\x1b[?25h") || strings.Contains(text, "\x1b[6n") {
				t.Fatal("cursor/query state")
			}
			if (mode == "yes" || mode == "keep") && strings.Contains(text, "[Y/n]") {
				t.Fatal("unexpected question")
			}
			if (mode == "data-yes" || mode == "purge" || mode == "keep-purge") && (!strings.Contains(text, "Removed accounts and settings") || !strings.Contains(text, "Google's authorization.")) {
				t.Fatal("purge output", text)
			}
			if strings.HasPrefix(mode, "absent-") {
				for _, forbidden := range []string{"accounts and settings", "Accounts and settings", "rm -rf ~/.w8ro", "[y/N]", "Google's authorization"} {
					if strings.Contains(text, forbidden) {
						t.Fatal("absent data output", text)
					}
				}
				if _, err := os.Lstat(filepath.Join(home, ".w8ro")); !os.IsNotExist(err) {
					t.Fatal("absent root created", err)
				}
			}
			if mode == "data-interrupt" && !strings.Contains(text, "Interrupted;") {
				t.Fatal("missing interruption")
			}
			if mode == "no" && !strings.Contains(text, "Kept platform connections") {
				t.Fatal("no did not keep connections")
			}
			if mode == "canonical" || mode == "othercopy" {
				if _, err := os.Stat(canonical); !os.IsNotExist(err) {
					t.Fatal("canonical binary remained")
				}
			}
		})
	}
}
