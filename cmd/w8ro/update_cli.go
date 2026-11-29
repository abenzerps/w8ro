package main

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/abenzerps/w8ro/internal/lifecycle"
	"github.com/abenzerps/w8ro/internal/tui"
	"github.com/abenzerps/w8ro/internal/update"
)

func runUpdateCommand(args []string, output, stderr io.Writer, composition updateComposition) int {
	if code, handled := commandHelp("update", args, output, stderr); handled {
		return code
	}
	check := len(args) == 1 && args[0] == "--check"
	rollback := len(args) == 1 && args[0] == "--rollback"
	background := len(args) == 1 && (args[0] == "--background-check=on" || args[0] == "--background-check=off")
	if len(args) > 0 && !check && !rollback && !background {
		return writeCommandUsage(stderr, "update", args)
	}
	if background {
		return runBackgroundCheckSetting(args[0] == "--background-check=on", output, stderr, composition)
	}
	if output == nil || stderr == nil || composition.snapshot == nil || composition.context == nil {
		return 1
	}
	action := "update"
	if check {
		action = "update check"
	}
	if rollback {
		action = "rollback"
	}
	updater := composition.updater
	view := tui.NewInlineView(output, tui.DetectOutputMode(composition.snapshot(output)), tui.InlineHeader{Action: action, From: updater.Version}, tui.InlineOptions{})
	view.Begin()
	ctx, stop := composition.context()
	defer stop()
	configureUpdateView(&updater, view)
	var err error
	if rollback {
		err = updater.Rollback(ctx)
	} else {
		err = updater.Update(ctx, check)
	}
	exit := presentUpdateResult(ctx, updater.Home, view, err, rollback)
	if err := view.Close(); err != nil {
		return 1
	}
	return exit
}

func configureUpdateView(updater *update.Updater, view *tui.InlineView) {
	updater.Emit = func(event lifecycle.Event) {
		switch event.Kind {
		case "detail":
			view.Detail(event.Text)
		case "next":
			view.Next(event.Text)
		case "download":
			view.BeginStep(event.Text)
		case "downloaded", "kept":
			view.EndStep(tui.StepDone, event.Text)
		case "warning":
			view.Note(tui.StepWarning, event.Text)
		default:
			view.Note(tui.StepDone, event.Text)
		}
	}
	updater.Versions = view.SetVersions
	updater.Progress = func(done, total int64) { view.Progress(tui.Progress{Done: done, Total: total}) }
}

func presentUpdateResult(ctx context.Context, home string, view *tui.InlineView, err error, rollback bool) int {
	code := update.ErrorCode(err)
	if errors.Is(ctx.Err(), context.Canceled) && (err == nil || code == "interrupted" || code == "rolled_back") {
		code = "interrupted"
	}
	exit := 0
	if code != "" {
		exit = 1
		if code == "interrupted" {
			exit = 130
			text := "Interrupted; run 'w8ro update' again to finish."
			if rollback {
				text = "Interrupted; run 'w8ro version' to see which version is installed."
			}
			view.Note(tui.StepWarning, text)
		} else {
			text := updateFailureText(home, code, err)
			if code == "rolled_back" {
				var replacement *lifecycle.Error
				if errors.As(err, &replacement) && replacement.Code == "rolled_back" {
					what := "Replacement failed; "
					if replacement.HealthFailure {
						what = "Health check failed; "
					}
					text = what + replacement.Version + " restored. Retry later. (rolled_back)"
				}
			}
			view.Note(tui.StepFailed, text)
			if code == "not_installed" {
				view.Next("run 'w8ro install' to install this binary.")
			}
			if code == "recovery_required" || code == "rollback_failed" || code == "installed_invalid" {
				showManualRecovery(view)
			}
		}
	}
	return exit
}

func updateFailureText(home, code string, err error) string {
	if admissionCode, ok := lifecycle.InstallAdmissionCode(err); ok {
		return updateErrorText(admissionCode)
	}
	if text, ok := namedACLPermissionText(home, err); ok {
		return text
	}
	if text, ok := unsafePermissionText(home, err); ok {
		return text
	}
	return updateErrorText(code)
}

func runBackgroundCheckSetting(enabled bool, output, stderr io.Writer, composition updateComposition) int {
	if output == nil || stderr == nil || composition.context == nil {
		return 1
	}
	ctx, stop := composition.context()
	defer stop()
	if err := update.SetBackgroundChecks(ctx, composition.updater.Home, enabled); err != nil {
		code := update.ErrorCode(err)
		fmt.Fprintln(stderr, "w8ro: "+code)
		if code == "interrupted" {
			return 130
		}
		return 1
	}
	text := "Background update checks disabled.\n"
	if enabled {
		text = "Background update checks enabled.\n"
	}
	count, err := io.WriteString(output, text)
	if err != nil || count != len(text) {
		return 1
	}
	return 0
}

func updateErrorText(code string) string {
	switch code {
	case "update_pending":
		return "An interrupted update is pending; run 'w8ro update' to finish it. (update_pending)"
	case "nothing_to_rollback":
		return "Nothing to roll back. Run 'w8ro update' to get a newer version. (nothing_to_rollback)"
	case "rollback_legacy":
		return "The previous version predates self-update; reinstall it to go back. (rollback_legacy)"
	case "channel_unavailable":
		return "Could not check for updates. Check your connection and retry. (channel_unavailable)"
	case "channel_invalid":
		return "Could not verify the update information. Retry later. (channel_invalid)"
	case "channel_expired":
		return "The update information is out of date. Retry later. (channel_expired)"
	case "clock_skew":
		return "Your computer's date and time may be wrong. Check them, then retry. (clock_skew)"
	case "download_failed":
		return "Download failed. Retry 'w8ro update'. (download_failed)"
	case "checksum_mismatch":
		return "The download is damaged. Retry 'w8ro update'. (checksum_mismatch)"
	case "not_installed":
		return "w8ro is not installed in ~/.local/bin. Run 'w8ro install'. (not_installed)"
	case "root_refused":
		return "Cannot update as root. Run as your own user. (root_refused)"
	case "profile_unavailable":
		return buildProfilesUnboundGuidance + " (profile_unavailable)"
	case "unsupported_state":
		return "The saved w8ro data could not be validated. Update stopped. (unsupported_state)"
	case "runtime_unavailable":
		return "The local w8ro environment could not be validated. Update stopped. (runtime_unavailable)"
	case "runtime_uncertain":
		return "The result of the update checks could not be confirmed. Retry later. (runtime_uncertain)"
	default:
		return installErrorText(code)
	}
}
