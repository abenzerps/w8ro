//go:build heavy

package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/lifecycle"
	w8runtime "github.com/abenzerps/w8ro/internal/runtime"
)

func TestInstallReplacementDeferredSignals(t *testing.T) {
	if os.Getenv("W8RO_INSTALL_SIGNAL_CHILD") == "1" {
		c := installCommandFixture(t)
		c.context = installSignalContext
		service := c.installer.Service.(*installCommandFakeService)
		service.report = w8runtime.StatusReport{Lifecycle: w8runtime.StatusInstalledLoadedRunning}
		if strings.HasPrefix(c.installer.Platform, "linux/") {
			service.report.Enablement = w8runtime.EnablementDisabled
		}
		old, err := os.ReadFile(c.installer.Source)
		if err != nil {
			t.Fatal(err)
		}
		old = append(old, 0)
		directory := filepath.Join(c.installer.Home, ".local", "bin")
		if err := os.MkdirAll(directory, 0700); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(directory, "w8ro")
		if err := os.WriteFile(target, old, 0700); err != nil {
			t.Fatal(err)
		}
		c.installer.Run = func(_ context.Context, path string, _ []string) ([]byte, int, error) {
			id := c.installer.Candidate
			if path == target {
				id = lifecycle.Identity{Version: "v0.0.0-alpha", Revision: "old"}
			}
			return []byte(fmt.Sprintf(`{"schema_version":1,"version":%q,"revision":%q}`, id.Version, id.Revision)), 0, nil
		}
		service.onStop = func() {
			fmt.Fprintln(os.Stdout, "critical")
			var b [1]byte
			for {
				if _, err := io.ReadFull(os.Stdin, b[:]); err != nil {
					t.Fatal(err)
				}
				if b[0] == 'r' {
					return
				}
				fmt.Fprintln(os.Stdout, "alive")
			}
		}
		code := runInstallCommand([]string{"--no-launch"}, strings.NewReader(""), os.Stdout, os.Stderr, c)
		if code != 130 {
			t.Fatalf("exit %d want 130", code)
		}
		if _, err := os.Stat(filepath.Join(directory, ".w8ro.txn")); !os.IsNotExist(err) {
			t.Fatal("journal remains", err)
		}
		info, err := os.Stat(target)
		if err != nil || info.Mode().Perm() != 0700 || info.Sys().(*syscall.Stat_t).Nlink != 1 {
			t.Fatal("executable invariant", err)
		}
		return
	}
	for _, sig := range []syscall.Signal{syscall.SIGHUP, syscall.SIGINT, syscall.SIGTERM} {
		t.Run(fmt.Sprint(sig), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
			defer cancel()
			command := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestInstallReplacementDeferredSignals$", "-test.timeout=110s")
			command.Env = append(os.Environ(), "W8RO_INSTALL_SIGNAL_CHILD=1")
			stdin, err := command.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			defer stdin.Close()
			stdout, err := command.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			var stderr strings.Builder
			command.Stderr = &stderr
			if err := command.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = command.Process.Kill() }()
			lines := make(chan string, 64)
			go func() {
				scan := bufio.NewScanner(stdout)
				for scan.Scan() {
					lines <- scan.Text()
				}
				close(lines)
			}()
			await := func(want string) {
				t.Helper()
				timer := time.NewTimer(60 * time.Second)
				defer timer.Stop()
				for {
					select {
					case line, ok := <-lines:
						if !ok {
							_ = command.Wait()
							t.Fatal("child ended", stderr.String())
						}
						if line == want {
							return
						}
					case <-timer.C:
						_ = command.Process.Kill()
						_ = command.Wait()
						t.Fatal("child guard", want, stderr.String())
					}
				}
			}
			await("critical")
			for range 2 {
				if err := command.Process.Signal(sig); err != nil {
					t.Fatal(err)
				}
				time.Sleep(100 * time.Millisecond)
				if _, err := stdin.Write([]byte("p")); err != nil {
					t.Fatal(err)
				}
				await("alive")
			}
			if _, err := stdin.Write([]byte("r")); err != nil {
				t.Fatal(err)
			}
			// Drain before Wait so the child's output cannot block its cleanup.
			for range lines {
			}
			if err := command.Wait(); err != nil {
				t.Fatal(err, stderr.String())
			}
		})
	}
}
