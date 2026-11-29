package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/lifecycle"
	"github.com/abenzerps/w8ro/internal/tui"
	"github.com/abenzerps/w8ro/internal/version"
)

func smallInstallCommandFixture(t *testing.T) installComposition {
	t.Helper()
	c := installCommandFixture(t)
	c.installer.Source = filepath.Join(c.installer.Home, "candidate")
	if err := os.WriteFile(c.installer.Source, rollbackCLIBytes('I'), 0700); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestInstallSignalContextTimeoutAndDeferredCancellation(t *testing.T) {
	t.Parallel()
	for _, shorterParent := range []bool{false, true} {
		t.Run(map[bool]string{false: "command timeout", true: "parent timeout"}[shorterParent], func(t *testing.T) {
			c := installCommandFixture(t)
			parent := context.WithValue(t.Context(), lifecycleCLIContextKey{}, "SENTINEL_CONTEXT")
			var parentDeadline time.Time
			if shorterParent {
				parentDeadline = time.Now().Add(time.Minute)
				bounded, cancel := context.WithDeadline(parent, parentDeadline)
				defer cancel()
				parent = bounded
			}
			var operation context.Context
			contexts, stops := 0, 0
			c.context = func() (context.Context, func()) {
				contexts++
				return parent, func() {
					stops++
					if operation == nil || operation.Err() != context.Canceled || parent.Err() != nil {
						t.Error("timeout child must be cancelled before the signal context stops")
					}
				}
			}
			before := time.Now()
			c.installer.PlatformAdmission = func(ctx context.Context) error {
				operation = ctx
				deadline, ok := ctx.Deadline()
				if !ok || ctx.Value(lifecycleCLIContextKey{}) != "SENTINEL_CONTEXT" {
					t.Fatal("lost signal context or deadline")
				}
				if shorterParent {
					if !deadline.Equal(parentDeadline) {
						t.Fatal("parent deadline extended")
					}
				} else if deadline.Before(before.Add(120*time.Second)) || deadline.After(time.Now().Add(120*time.Second)) {
					t.Fatal("install timeout is not 120 seconds")
				}
				return &lifecycle.Error{Code: "busy"}
			}
			var out, stderr bytes.Buffer
			code := runInstallCommand(nil, strings.NewReader(""), &out, &stderr, c)
			const want = "w8ro install: error: Another operation is running. Wait for it to finish, then retry. (busy)\n"
			if code != 1 || contexts != 1 || stops != 1 || out.String() != want || stderr.Len() != 0 {
				t.Fatalf("%d/%q/%q context=%d stop=%d", code, out.String(), stderr.String(), contexts, stops)
			}
		})
	}
}

func TestInstallClosesViewAndStopsSignalsBeforeTUI(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"launch", "source write failure", "TUI failure", "no launch", "bootstrap"} {
		t.Run(kind, func(t *testing.T) {
			c := smallInstallCommandFixture(t)
			var closed atomic.Bool
			output := &lifecycleCLIWriter{write: func(p []byte) error {
				if bytes.Equal(p, []byte("\x1b[?25h")) {
					closed.Store(true)
				}
				if kind == "source write failure" && bytes.HasPrefix(p, []byte("Open a new terminal")) {
					return io.ErrClosedPipe
				}
				return nil
			}}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			stops, launches, eligible := 0, 0, 0
			c.context = func() (context.Context, func()) {
				return ctx, func() {
					stops++
					if !closed.Load() {
						t.Error("signals stopped before view closure")
					}
					cancel()
				}
			}
			c.snapshot = func(io.Writer) tui.OutputSnapshot { return rollbackOutputMode("nocolor") }
			c.eligibility = func(io.Reader, io.Writer) bool { eligible++; return true }
			c.launch = func(_ io.Reader, out io.Writer) error {
				launches++
				if stops != 1 || ctx.Err() != context.Canceled || !strings.HasSuffix(output.String(), "\x1b[?25h") {
					t.Fatal("TUI inherited active signals or an open inline view")
				}
				lease, err := lifecycle.Acquire(t.Context(), c.installer.Home)
				if err != nil {
					t.Fatal("TUI inherited installation lease", err)
				}
				if err := lease.Close(); err != nil {
					t.Fatal(err)
				}
				if kind == "TUI failure" {
					return io.ErrClosedPipe
				}
				_, err = io.WriteString(out, "TUI_DONE\n")
				return err
			}
			var args []string
			if kind == "no launch" || kind == "bootstrap" {
				args = []string{"--no-launch"}
			}
			if kind == "bootstrap" {
				dir := filepath.Join(c.installer.Home, ".w8ro-install.sentinel")
				if err := os.Mkdir(dir, 0700); err != nil {
					t.Fatal(err)
				}
				source := filepath.Join(dir, "w8ro")
				if err := os.Rename(c.installer.Source, source); err != nil {
					t.Fatal(err)
				}
				c.installer.Source = source
				args = append(args, "--from-bootstrap")
			}
			var stderr bytes.Buffer
			code := runInstallCommand(args, strings.NewReader(""), output, &stderr, c)
			wantCode, wantLaunches, wantStops := 0, 1, 2
			if kind == "source write failure" || kind == "TUI failure" {
				wantCode = 1
			}
			if kind == "no launch" || kind == "bootstrap" {
				wantLaunches, wantStops = 0, 1
			}
			wantStderr := ""
			if kind == "TUI failure" {
				wantStderr = "w8ro: tui_unavailable\n"
			}
			if code != wantCode || launches != wantLaunches || stops != wantStops || eligible != 1 || stderr.String() != wantStderr {
				t.Fatalf("code=%d launches=%d stops=%d eligible=%d out=%q err=%q", code, launches, stops, eligible, output.String(), stderr.String())
			}
			if wantLaunches == 1 && kind != "source write failure" && !strings.HasSuffix(output.String(), "Open a new terminal or run: source ~/.zshrc\n") {
				t.Fatal("source instruction must follow TUI completion")
			}
			if kind == "bootstrap" {
				if strings.Contains(finalRollbackFrame(output.String()), "w8ro "+version.Product()) {
					t.Fatal("bootstrap repeated the inline header")
				}
				if _, err := os.Stat(c.installer.Source); !os.IsNotExist(err) {
					t.Fatal("bootstrap source retained", err)
				}
			}
		})
	}
}
