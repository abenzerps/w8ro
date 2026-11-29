package main

import (
	"context"
	"errors"
	"io"
	"os"

	"github.com/abenzerps/w8ro/internal/lifecycle"
	"github.com/abenzerps/w8ro/internal/tui"
	"github.com/abenzerps/w8ro/internal/version"
)

type uninstallComposition struct {
	remover  lifecycle.Uninstaller
	snapshot func(io.Writer) tui.OutputSnapshot
	context  func() (context.Context, func())
	terminal func(io.Reader, io.Writer) (*os.File, error)
}

func runUninstallCommand(args []string, input io.Reader, output, stderr io.Writer, composition uninstallComposition) int {
	if code, handled := commandHelp("uninstall", args, output, stderr); handled {
		return code
	}
	remover := composition.remover
	for _, arg := range args {
		switch {
		case arg == "--yes" && !remover.Yes:
			remover.Yes = true
		case arg == "--keep-connections" && !remover.KeepConnections:
			remover.KeepConnections = true
		case arg == "--purge" && !remover.Purge:
			remover.Purge = true
		default:
			return writeCommandUsage(stderr, "uninstall", args)
		}
	}
	if input == nil || output == nil || stderr == nil || composition.snapshot == nil || composition.context == nil {
		return 1
	}
	if !remover.Yes && composition.terminal != nil {
		tty, err := composition.terminal(input, output)
		if err == nil && tty != nil {
			remover.Interactive = true
			defer func() { _ = tty.Close() }()
			remover.Confirm = func(ctx context.Context, prompt string) (bool, error) {
				return readUninstallConfirmation(ctx, tty, prompt)
			}
			remover.ConfirmData = func(ctx context.Context, prompt string) (bool, error) {
				return readUninstallAnswer(ctx, tty, prompt, false)
			}
		}
	}
	view := tui.NewInlineView(output, tui.DetectOutputMode(composition.snapshot(output)), tui.InlineHeader{Action: "uninstall", From: version.Product()}, tui.InlineOptions{})
	view.Begin()
	configureUninstallPrompts(&remover, view)
	remover.Emit = lifecycleInlineEmitter(view)
	ctx, stop := composition.context()
	defer stop()
	err := remover.Uninstall(ctx)
	if errors.Is(ctx.Err(), context.Canceled) && (err == nil || lifecycle.ErrorCode(err) == "interrupted" || lifecycle.ErrorCode(err) == "rolled_back") {
		err = ctx.Err()
	}
	exit := presentUninstallResult(view, &remover, err)
	if err := view.Close(); err != nil && exit == 0 {
		return 1
	}
	return exit
}

func configureUninstallPrompts(remover *lifecycle.Uninstaller, view *tui.InlineView) {
	confirm := remover.Confirm
	if confirm != nil {
		remover.Confirm = func(ctx context.Context, prompt string) (answer bool, err error) {
			err = view.Prompt(func() error { var readErr error; answer, readErr = confirm(ctx, prompt); return readErr })
			return answer, err
		}
	}
	confirmData := remover.ConfirmData
	if confirmData != nil {
		remover.ConfirmData = func(ctx context.Context, prompt string) (answer bool, err error) {
			err = view.Prompt(func() error { var readErr error; answer, readErr = confirmData(ctx, prompt); return readErr })
			return answer, err
		}
	}
}

func presentUninstallResult(view *tui.InlineView, remover *lifecycle.Uninstaller, err error) int {
	code := lifecycle.ErrorCode(err)
	exit := 0
	if err != nil {
		exit = 1
		if errors.Is(err, context.Canceled) {
			exit = 130
			text := "Interrupted; run 'w8ro uninstall' again to finish."
			if remover.BinaryGone {
				text = "Interrupted; w8ro was removed and your data was kept."
				if remover.DataAbsent {
					text = "Interrupted; w8ro was removed."
				}
			}
			if remover.DataDeletionObserved {
				text = "Interrupted; local data was deleted. Run 'w8ro uninstall' again to finish."
				if remover.BinaryGone {
					text = "Interrupted; w8ro and your local data were removed."
				}
			}
			view.Note(tui.StepWarning, text)
		} else if remover.RecoveryError {
			view.Note(tui.StepFailed, uninstallRecoveryText(err))
			if code == "recovery_required" || code == "rollback_failed" || code == "installed_invalid" {
				showManualRecovery(view)
			}
		} else {
			view.Note(tui.StepFailed, uninstallFailureText(code, err, remover))
			if remover.StoppedPlatform != "" {
				view.Detail("Stopped at " + remover.StoppedPlatform + "; the service, PATH entries, installation files, and data were kept.")
			}
		}
	} else if !remover.DataRemoved && !remover.DataAbsent {
		view.Next("to delete them, run: rm -rf ~/.w8ro")
	}
	return exit
}

func uninstallFailureText(code string, err error, remover *lifecycle.Uninstaller) string {
	if detail, ok := unsafePermissionText(remover.Home, err); ok {
		return detail
	}
	if remover.StoppedPlatform == "" && remover.BlockReason == "" && (code == "candidate_invalid" || code == "uninstall_blocked") && errors.Is(err, context.DeadlineExceeded) {
		return "Uninstall timed out. Retry the command. (uninstall_blocked)"
	}
	return uninstallErrorText(code, remover)
}

func uninstallErrorText(code string, remover *lifecycle.Uninstaller) string {
	if remover.StoppedPlatform != "" {
		return "Could not disconnect " + remover.StoppedPlatform + ". Fix its configuration, then retry. (uninstall_blocked)"
	}
	switch code {
	case "root_refused":
		return "Cannot uninstall as root. Run as your own user. (root_refused)"
	case "unsupported_platform", "busy", "systemd_user_unavailable":
		return installErrorText(code)
	case "installed_invalid":
		return "The installed file is not a recognized w8ro. Keep it or remove it manually. (installed_invalid)"
	case "service_failed":
		return "Could not remove the background service. Run 'w8ro service status', then retry. (service_failed)"
	case "permission_denied":
		return "Could not finish removing installation files. Check permissions, then retry. (permission_denied)"
	default:
		switch remover.BlockReason {
		case "data_foreign":
			return "Some files in ~/.w8ro have unsafe ownership or permissions. Run 'w8ro doctor' for details, or keep your data. (uninstall_blocked)"
		case "data_runtime":
			return "Could not prove the gateway has stopped. Stop it, then retry. (uninstall_blocked)"
		case "data_io":
			return "Could not finish deleting local data. Check permissions, then retry. (uninstall_blocked)"
		case "platform_detection":
			return "Could not read w8ro settings to find platform connections. Retry, or run 'w8ro uninstall --keep-connections'. (uninstall_blocked)"
		case "terminal":
			return "Uninstall needs a terminal. Run with --yes to continue. (uninstall_blocked)"
		case "confirmation":
			return "Could not confirm uninstall. Run it again and answer yes or no. (uninstall_blocked)"
		}
		return "Uninstall found unsafe installation files. Check permissions, then retry. (uninstall_blocked)"
	}
}

func uninstallRecoveryText(err error) string {
	var typed *lifecycle.Error
	if errors.As(err, &typed) && typed.Code == "rolled_back" {
		what := "Replacement failed; "
		if typed.HealthFailure {
			what = "Health check failed; "
		}
		return what + typed.Version + " restored. Retry later. (rolled_back)"
	}
	return installErrorText(lifecycle.ErrorCode(err))
}
