package main

import (
	"bytes"
	"context"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/tui"
)

type lifecycleCLIContextKey struct{}

// The inline renderer can write from its own goroutine in terminal mode.
type lifecycleCLIWriter struct {
	mu     sync.Mutex
	buffer bytes.Buffer
	write  func([]byte) error
}

func (writer *lifecycleCLIWriter) Write(p []byte) (int, error) {
	writer.mu.Lock()
	defer writer.mu.Unlock()
	if writer.write != nil {
		if err := writer.write(p); err != nil {
			return 0, err
		}
	}
	return writer.buffer.Write(p)
}

func (writer *lifecycleCLIWriter) String() string {
	writer.mu.Lock()
	defer writer.mu.Unlock()
	return writer.buffer.String()
}

func TestInstallUninstallUpdateEarlyOutputContracts(t *testing.T) {
	t.Parallel()
	commands := []struct {
		name string
		run  func([]string, io.Writer, io.Writer) int
		args [][]string
	}{
		{"install", func(args []string, out, stderr io.Writer) int {
			return runInstallCommand(args, nil, out, stderr, installComposition{})
		}, [][]string{{"--from-bootstrap", "--from-bootstrap"}, {"--no-launch=true"}, {"SENTINEL_POSITIONAL"}, {"--help", "--no-launch"}}},
		{"uninstall", func(args []string, out, stderr io.Writer) int {
			return runUninstallCommand(args, nil, out, stderr, uninstallComposition{})
		}, [][]string{{"--keep-connections", "--keep-connections"}, {"--purge", "--purge"}, {"--yes=true"}, {"--help", "--yes"}}},
		{"update", func(args []string, out, stderr io.Writer) int {
			return runUpdateCommand(args, out, stderr, updateComposition{})
		}, [][]string{{"--check=true"}, {"--rollback=true"}, {"--help", "--check"}}},
	}
	for _, command := range commands {
		t.Run(command.name, func(t *testing.T) {
			for _, args := range command.args {
				var out, stderr bytes.Buffer
				want := "w8ro: invalid_arguments\nRun 'w8ro " + command.name + " --help' for usage.\n"
				if code := command.run(args, &out, &stderr); code != 2 || out.Len() != 0 || stderr.String() != want {
					t.Fatalf("args=%q: %d/%q/%q", args, code, out.String(), stderr.String())
				}
			}
			for _, flag := range []string{"--help", "-h"} {
				var out, stderr bytes.Buffer
				if code := command.run([]string{flag}, &out, &stderr); code != 0 || out.String() != app.CommandHelp(command.name) || stderr.Len() != 0 {
					t.Fatalf("help: %d/%q/%q", code, out.String(), stderr.String())
				}
			}
			failed := &lifecycleCLIWriter{write: func([]byte) error { return io.ErrClosedPipe }}
			if code := command.run([]string{"--help"}, failed, io.Discard); code != 1 {
				t.Fatalf("failed help write: %d", code)
			}
			if code := command.run(command.args[0], io.Discard, failed); code != 1 {
				t.Fatalf("failed usage write: %d", code)
			}
		})
	}
}

func TestInstallUninstallUpdateMissingPortsAreSilent(t *testing.T) {
	t.Parallel()
	for _, command := range []string{"install", "uninstall", "update"} {
		for _, missing := range []string{"input", "output", "stderr", "snapshot", "context", "eligibility"} {
			if command == "update" && missing == "input" || command != "install" && missing == "eligibility" {
				continue
			}
			t.Run(command+"/"+missing, func(t *testing.T) {
				var out, errout bytes.Buffer
				var input io.Reader = strings.NewReader("")
				var output, stderr io.Writer = &out, &errout
				snapshot := func(io.Writer) tui.OutputSnapshot { t.Fatal("snapshot called"); return tui.OutputSnapshot{} }
				contextPort := func() (context.Context, func()) { t.Fatal("context called"); return nil, nil }
				eligibility := func(io.Reader, io.Writer) bool { t.Fatal("eligibility called"); return false }
				switch missing {
				case "input":
					input = nil
				case "output":
					output = nil
				case "stderr":
					stderr = nil
				case "snapshot":
					snapshot = nil
				case "context":
					contextPort = nil
				case "eligibility":
					eligibility = nil
				}
				var code int
				switch command {
				case "install":
					code = runInstallCommand(nil, input, output, stderr, installComposition{snapshot: snapshot, context: contextPort, eligibility: eligibility})
				case "uninstall":
					code = runUninstallCommand(nil, input, output, stderr, uninstallComposition{snapshot: snapshot, context: contextPort})
				case "update":
					code = runUpdateCommand(nil, output, stderr, updateComposition{snapshot: snapshot, context: contextPort})
				}
				if code != 1 || out.Len() != 0 || errout.Len() != 0 {
					t.Fatalf("missing port: %d/%q/%q", code, out.String(), errout.String())
				}
			})
		}
	}
}

func TestInstallUninstallUpdateInlineCloseFailureExitAndStopOrder(t *testing.T) {
	t.Parallel()
	for _, command := range []string{"install", "uninstall", "update"} {
		for _, interrupted := range []bool{false, true} {
			for _, failClose := range []bool{false, true} {
				name := command
				if interrupted {
					name += "/interrupted"
				}
				if failClose {
					name += "/close-fails"
				}
				t.Run(name, func(t *testing.T) {
					var attemptedClose atomic.Bool
					output := &lifecycleCLIWriter{write: func(p []byte) error {
						if bytes.Equal(p, []byte("\x1b[?25h")) {
							attemptedClose.Store(true)
							if failClose {
								return io.ErrClosedPipe
							}
						}
						return nil
					}}
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					if interrupted {
						cancel()
					}
					stops := 0
					contextPort := func() (context.Context, func()) {
						if !strings.HasPrefix(output.String(), "\x1b[?25l") {
							t.Fatal("context created before inline view began")
						}
						return ctx, func() {
							stops++
							if !attemptedClose.Load() {
								t.Error("stop called before inline view closed")
							}
						}
					}
					snapshot := func(io.Writer) tui.OutputSnapshot { return rollbackOutputMode("nocolor") }
					var stderr bytes.Buffer
					var code int
					switch command {
					case "install":
						c := smallInstallCommandFixture(t)
						c.context, c.snapshot = contextPort, snapshot
						code = runInstallCommand([]string{"--no-launch"}, strings.NewReader(""), output, &stderr, c)
					case "uninstall":
						c := uninstallCommandFixture(t)
						c.context, c.snapshot = contextPort, snapshot
						code = runUninstallCommand([]string{"--yes"}, strings.NewReader(""), output, &stderr, c)
					case "update":
						c := updateCommandFixture(t)
						c.context, c.snapshot = contextPort, snapshot
						if interrupted {
							c.updater.Version = "v1.4.2"
							c.updater.PlatformAdmission = func(ctx context.Context) error { return ctx.Err() }
						}
						code = runUpdateCommand(nil, output, &stderr, c)
					}
					want := 0
					if interrupted {
						want = 130
					}
					if failClose && !(command == "uninstall" && interrupted) {
						want = 1
					}
					if code != want || stops != 1 || !attemptedClose.Load() || stderr.Len() != 0 {
						t.Fatalf("close result: %d want %d, stops=%d closed=%v out=%q err=%q", code, want, stops, attemptedClose.Load(), output.String(), stderr.String())
					}
					if !failClose && !strings.HasSuffix(output.String(), "\x1b[?25h") {
						t.Fatal("cursor not restored last")
					}
				})
			}
		}
	}
}
