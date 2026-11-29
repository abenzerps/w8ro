//go:build bootstraptest

package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime"
	"syscall"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/lifecycle"
	w8runtime "github.com/abenzerps/w8ro/internal/runtime"
	"github.com/abenzerps/w8ro/internal/version"
	"github.com/charmbracelet/x/term"
)

const tuiUnavailableText = "w8ro: tui_unavailable\n"

type tuiRunFunc func(io.Reader, io.Writer) error

// The excluded production entry file also owns these package helpers. The
// alternate entry keeps argument/output helpers, but fails closed for every
// unrelated composition path instead of constructing a production registry.
func composeStateInspector() app.StateInspector                                  { return nil }
func composeProviderRegistry() *app.ProviderRegistry                             { return nil }
func validatedProviderRegistry([]app.ProviderRegistration) *app.ProviderRegistry { return nil }
func commandHelp(group string, args []string, stdout, stderr io.Writer) (int, bool) {
	return app.HandleHelp(append([]string{group}, args...), stdout, stderr)
}
func writeCommandUsage(stderr io.Writer, group string, args []string) int {
	return app.WriteUsageError(append([]string{group}, args...), stderr)
}
func writeTUIUnavailable(stderr io.Writer) {
	if stderr != nil {
		_, _ = io.WriteString(stderr, tuiUnavailableText)
	}
}
func runTUI(input io.Reader, output, stderr io.Writer, run tuiRunFunc) int {
	if input == nil || output == nil || stderr == nil || run == nil {
		writeTUIUnavailable(stderr)
		return 1
	}
	if err := run(input, output); err != nil {
		writeTUIUnavailable(stderr)
		return 1
	}
	return 0
}

// This entry point is absent from production builds. It never constructs a
// production runtime, provider, health client or TUI. Unknown commands fail shut.
func main() {
	args := os.Args[1:]
	if len(args) == 2 && args[0] == "version" && args[1] == "--json" {
		os.Exit(app.Run(args, os.Stdout, os.Stderr, nil))
	}
	if len(args) > 0 && args[0] == "update" {
		os.Exit(runUpdateCommand(args[1:], os.Stdout, os.Stderr, bootstrapUpdateComposition()))
	}
	if len(args) == 0 || args[0] != "install" {
		os.Exit(2)
	}
	stop := bootstrapTestSignals()
	code := runInstallCommand(args[1:], os.Stdin, os.Stdout, os.Stderr, bootstrapTestComposition())
	stop()
	os.Exit(code)
}

// Observation deliberately records every signal, so duplicate delivery cannot
// be hidden by the fixture's graceful cancellation. The real install signal
// context still controls cancellation and its goroutine is joined normally.
func bootstrapTestSignals() func() {
	ch := make(chan os.Signal, 8)
	signal.Notify(ch, os.Interrupt, syscall.SIGHUP, syscall.SIGTERM)
	done, joined := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(joined)
		for {
			select {
			case sig := <-ch:
				fmt.Fprintln(os.Stderr, "bootstraptest signal:", sig)
			case <-done:
				for {
					select {
					case sig := <-ch:
						fmt.Fprintln(os.Stderr, "bootstraptest signal:", sig)
					default:
						return
					}
				}
			}
		}
	}()
	return func() { signal.Stop(ch); close(done); <-joined }
}

type bootstrapTestService struct{ running bool }

func (*bootstrapTestService) AdmitBinary(context.Context) error { return nil }
func (s *bootstrapTestService) Status(context.Context) (w8runtime.StatusReport, error) {
	status := w8runtime.StatusNotInstalled
	if s.running {
		status = w8runtime.StatusInstalledLoadedRunning
	}
	return w8runtime.StatusReport{Lifecycle: status, Enablement: w8runtime.EnablementEnabled}, nil
}
func (s *bootstrapTestService) Install(context.Context) (w8runtime.Result, error) {
	fmt.Fprintln(os.Stderr, "bootstraptest service: install")
	s.running = true
	return w8runtime.Result{}, nil
}
func (s *bootstrapTestService) Start(context.Context) (w8runtime.Result, error) {
	fmt.Fprintln(os.Stderr, "bootstraptest service: start")
	s.running = true
	return w8runtime.Result{}, nil
}
func (s *bootstrapTestService) Stop(context.Context) (w8runtime.Result, error) {
	s.running = false
	return w8runtime.Result{}, nil
}
func (s *bootstrapTestService) Restart(ctx context.Context) (w8runtime.Result, error) {
	return s.Start(ctx)
}

func bootstrapTestComposition() installComposition {
	home := os.Getenv("HOME")
	source, _ := os.Executable()
	identity := lifecycle.Identity{Version: version.Product(), Revision: version.Revision()}
	service := &bootstrapTestService{}
	return installComposition{
		installer: lifecycle.Installer{Home: home, Source: source, UID: os.Geteuid(), Platform: runtime.GOOS + "/" + runtime.GOARCH, Candidate: identity,
			PathEnvironment:   lifecycle.PathEnvironment{Shell: os.Getenv("SHELL"), Path: os.Getenv("PATH"), GlobalZshenv: func(string) (bool, error) { return false, nil }},
			PlatformAdmission: func(ctx context.Context) error { return ctx.Err() },
			Admission: func(ctx context.Context) error {
				if os.Getenv("BOOTSTRAP_TEST_PAUSE") == "install" {
					fmt.Fprintln(os.Stderr, "bootstraptest install-wait")
					<-ctx.Done()
				}
				return ctx.Err()
			},
			Service: service, Probe: func(context.Context) lifecycle.Health {
				if !service.running {
					return lifecycle.Health{Refused: true}
				}
				return lifecycle.Health{Valid: true, Ready: true, Serving: true, Identity: identity}
			},
		},
		eligibility: installTUIEligible, snapshot: installOutputSnapshot, context: installSignalContext, launch: bootstrapTestTUI,
	}
}

func bootstrapTestTUI(input io.Reader, output io.Writer) error {
	file, ok := input.(*os.File)
	if !ok {
		return fmt.Errorf("test input is not a terminal")
	}
	state, err := term.MakeRaw(file.Fd())
	if err != nil {
		return err
	}
	defer func() { _ = term.Restore(file.Fd(), state) }()
	if os.Getenv("BOOTSTRAP_TEST_PAUSE") == "tui" {
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGHUP, syscall.SIGTERM, os.Interrupt)
		defer stop()
		fmt.Fprintln(os.Stderr, "bootstraptest tui-ready")
		<-ctx.Done()
		fmt.Fprintln(output, "Interrupted; run the installer again to finish.")
		return nil
	}
	fmt.Fprintln(os.Stderr, "bootstraptest tui-ready")
	var b [1]byte
	if _, err := io.ReadFull(input, b[:]); err != nil {
		return err
	}
	fmt.Fprintf(output, "bootstraptest tui-input: %c\n", b[0])
	return nil
}
