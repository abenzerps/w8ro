package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/abenzerps/w8ro/internal/lifecycle"
	"github.com/abenzerps/w8ro/internal/tui"
	"github.com/abenzerps/w8ro/internal/version"
)

type installComposition struct {
	installer   lifecycle.Installer
	eligibility func(io.Reader, io.Writer) bool
	snapshot    func(io.Writer) tui.OutputSnapshot
	launch      tuiRunFunc
	context     func() (context.Context, func())
}

func installSignalContext() (context.Context, func()) {
	signals := make(chan os.Signal, 2)
	signal.Notify(signals, syscall.SIGHUP, os.Interrupt, syscall.SIGTERM)
	ctx, stop := newInstallSignalContext(signals, os.Exit)
	return ctx, func() {
		signal.Stop(signals)
		stop()
	}
}

func newInstallSignalContext(signals <-chan os.Signal, exitFn func(int)) (context.Context, func()) {
	return newInstallSignalContextWithObserver(signals, exitFn, nil)
}

func newInstallSignalContextWithObserver(signals <-chan os.Signal, exitFn func(int), onHandled func()) (context.Context, func()) {
	ctx, guard := lifecycle.NewSignalContext(context.Background())
	done, joined := make(chan struct{}), make(chan struct{})
	var exitMu sync.Mutex
	stopped := false
	go func() {
		defer close(joined)
		canceled := false
		for {
			select {
			case sig := <-signals:
				if canceled || ctx.Err() != nil {
					exitMu.Lock()
					if !stopped && exitFn != nil {
						exitFn(installSignalExitCode(sig))
					}
					exitMu.Unlock()
					return
				}
				if guard.Receive() {
					canceled = true
				}
				if onHandled != nil {
					onHandled()
				}
			case <-done:
				return
			}
		}
	}()
	var once sync.Once
	return ctx, func() {
		once.Do(func() {
			exitMu.Lock()
			stopped = true
			exitMu.Unlock()
			close(done)
			guard.Cancel()
			<-joined
		})
	}
}

func installSignalExitCode(sig os.Signal) int {
	switch sig {
	case syscall.SIGTERM:
		return 143
	case syscall.SIGHUP:
		return 129
	default:
		return 130
	}
}

func runInstallCommand(args []string, input io.Reader, output, stderr io.Writer, composition installComposition) int {
	if code, handled := commandHelp("install", args, output, stderr); handled {
		return code
	}
	noLaunch, bootstrap := false, false
	for _, arg := range args {
		switch {
		case arg == "--no-launch" && !noLaunch:
			noLaunch = true
		case arg == "--from-bootstrap" && !bootstrap:
			bootstrap = true
		default:
			return writeCommandUsage(stderr, "install", args)
		}
	}
	if input == nil || output == nil || stderr == nil || composition.eligibility == nil || composition.snapshot == nil || composition.context == nil {
		return 1
	}
	launch := composition.eligibility(input, output) && !noLaunch
	mode := tui.DetectOutputMode(composition.snapshot(output))
	view := tui.NewInlineView(output, mode, tui.InlineHeader{Action: "install", From: version.Product()}, tui.InlineOptions{NoHeader: bootstrap})
	view.Begin()
	ctx, stop := composition.context()
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	installer := composition.installer
	installer.FromBootstrap = bootstrap
	installer.Emit = lifecycleInlineEmitter(view)
	err := installer.Install(ctx)
	if errors.Is(ctx.Err(), context.Canceled) && (err == nil || lifecycle.ErrorCode(err) == "interrupted" || lifecycle.ErrorCode(err) == "rolled_back") {
		err = ctx.Err()
	}
	exit := presentInstallResult(view, &installer, err, launch)
	if err := view.Close(); err != nil {
		return 1
	}
	// Install has released its lease before the view closes and TUI begins.
	if exit == 0 && launch {
		stop()
		code := runTUI(input, output, stderr, composition.launch)
		if installer.PathResult.Added {
			if _, err := fmt.Fprintln(output, "Open a new terminal or run: source "+installer.PathResult.Source); err != nil {
				return 1
			}
		}
		return code
	}
	return exit
}

func presentInstallResult(view *tui.InlineView, installer *lifecycle.Installer, err error, launch bool) int {
	code := lifecycle.ErrorCode(err)
	exit := 0
	if err != nil {
		exit = 1
		if code == "interrupted" {
			exit = 130
			view.Note(tui.StepWarning, "Interrupted; run the installer again to finish.")
		} else if code != "newer_installed" {
			text := installFailureText(installer.Home, err)
			var typed *lifecycle.Error
			if code == "rolled_back" && errors.As(err, &typed) && typed.Code == "rolled_back" {
				what := "Replacement failed; "
				if typed.HealthFailure {
					what = "Health check failed; "
				}
				text = what + typed.Version + " restored. Retry later. (rolled_back)"
			}
			view.Note(tui.StepFailed, text)
			if code == "recovery_required" || code == "rollback_failed" || code == "installed_invalid" {
				showManualRecovery(view)
			}
		}
	} else if !launch {
		view.Next(installer.PathResult.Next())
	}
	return exit
}

func lifecycleInlineEmitter(view *tui.InlineView) func(lifecycle.Event) {
	return func(event lifecycle.Event) {
		if event.Kind == "detail" {
			view.Detail(event.Text)
			return
		}
		status := tui.StepDone
		if event.Kind == "warning" {
			status = tui.StepWarning
		}
		view.Note(status, event.Text)
	}
}

func showManualRecovery(view *tui.InlineView) {
	view.Detail("Run: rm ~/.local/bin/.w8ro.txn ~/.local/bin/w8ro")
	view.Detail("Then: curl -fsSL https://w8ro.com/install.sh | sh")
}

func installErrorText(code string) string {
	switch code {
	case "profile_unavailable":
		return buildProfilesUnboundGuidance + " (profile_unavailable)"
	case "unsupported_state":
		return "The saved w8ro data could not be validated. Installation stopped. (unsupported_state)"
	case "runtime_unavailable":
		return "The local w8ro environment could not be validated. Installation stopped. (runtime_unavailable)"
	case "runtime_uncertain":
		return "The result of the installation checks could not be confirmed. Retry the installation. (runtime_uncertain)"
	case "root_refused":
		return "Cannot install as root. Run as your own user. (root_refused)"
	case "unsupported_platform":
		return "Needs macOS 13+ on arm64 or Linux x86_64. (unsupported_platform)"
	case "systemd_user_unavailable":
		return "Needs a systemd user session. Log in as this user directly (not with su or sudo) and try again. (systemd_user_unavailable)"
	case "busy":
		return "Another operation is running. Wait for it to finish, then retry. (busy)"
	case "permission_denied":
		return "Unsafe installation files. Check permissions. (permission_denied)"
	case "disk_full":
		return "Not enough disk space. Free space, then retry. (disk_full)"
	case "installed_invalid":
		return "The installed file is not a recognized w8ro. Reinstall w8ro. (installed_invalid)"
	case "recovery_required":
		return "Interrupted update needs a reinstall. (recovery_required)"
	case "rollback_failed":
		return "Could not restore the interrupted update. Reinstall w8ro. (rollback_failed)"
	case "foreign_gateway":
		return "Another gateway is using the service address. Stop it, then retry. (foreign_gateway)"
	case "service_failed":
		return "Service did not start. Run 'w8ro service status'. (service_failed)"
	default:
		return "Installation could not be completed. Download w8ro again, then retry. (candidate_invalid)"
	}
}

func installFailureText(home string, err error) string {
	if code, ok := lifecycle.InstallAdmissionCode(err); ok {
		return installErrorText(code)
	}
	if text, ok := namedACLPermissionText(home, err); ok {
		return text
	}
	if text, ok := unsafePermissionText(home, err); ok {
		return text
	}
	return installErrorText(lifecycle.ErrorCode(err))
}
