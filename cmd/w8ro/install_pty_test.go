//go:build heavy && (darwin || linux)

package main

import (
	"context"
	"golang.org/x/sys/unix"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestInstallPTYChild(t *testing.T) {
	if os.Getenv("W8RO_TEST_INSTALL_PTY") != "1" {
		return
	}
	c := installCommandFixture(t)
	c.installer.Home = os.Getenv("HOME")
	c.eligibility = func(input io.Reader, output io.Writer) bool {
		eligible := installTUIEligible(input, output)
		if !eligible {
			t.Fatal("controlling terminal admission failed")
		}
		return eligible
	}
	c.context = installSignalContext
	c.snapshot = installOutputSnapshot
	c.installer.Admission = func(ctx context.Context) error {
		_, _ = io.WriteString(os.Stderr, "fixture waiting\n")
		<-ctx.Done()
		return ctx.Err()
	}
	os.Exit(runInstallCommand([]string{"--no-launch"}, os.Stdin, os.Stdout, os.Stderr, c))
}
func TestInstallInterruptInRealPTY(t *testing.T) {
	for _, signal := range []syscall.Signal{syscall.SIGINT, syscall.SIGHUP, syscall.SIGTERM} {
		t.Run(signal.String(), func(t *testing.T) {
			master, slave, baseline := openPTY(t)
			defer master.Close()
			defer slave.Close()
			home := serviceLockTestHome(t)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			command := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestInstallPTYChild$")
			command.Env = append(ptyEnvironment(home, ptyNoTTY), "W8RO_TEST_INSTALL_PTY=1", "NO_COLOR=1", "CI=", "TERM=xterm-256color")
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
			waitForPTYBufferOutput(t, &stderr, []byte("fixture waiting"))
			if err := command.Process.Signal(signal); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				exit, ok := err.(*exec.ExitError)
				if !ok || exit.ExitCode() != 130 {
					t.Fatalf("exit %v stderr %s", err, stderr.Bytes())
				}
			case <-ctx.Done():
				t.Fatal("interrupt did not terminate")
			}
			after, err := unix.IoctlGetTermios(int(master.Fd()), setupPTYGetTermios)
			if err != nil || !reflect.DeepEqual(after, baseline) {
				t.Fatal("terminal settings changed")
			}
			// The child exit does not join the parent's PTY reader. Closing
			// our last slave lets the reader drain queued bytes through EOF/EIO.
			_ = slave.Close()
			select {
			case <-read:
			case <-ctx.Done():
				t.Fatal("PTY reader did not drain")
			}
			text := string(out.Bytes())
			if strings.Count(text, "Interrupted; run the installer again to finish.") != 1 || !strings.Contains(text, "\x1b[?25h") || !strings.Contains(text, "w8ro") {
				t.Fatalf("terminal closure %q", text)
			}
			if strings.Contains(text, "\x1b[6n") || strings.Contains(text, "\x1b[c") {
				t.Fatal("terminal query leaked")
			}
			stages, _ := filepath.Glob(filepath.Join(home, ".local", "bin", ".w8ro.stage.*"))
			if len(stages) != 0 {
				t.Fatal("stage survived interrupt")
			}
		})
	}
}
