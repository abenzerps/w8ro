package main

import (
	"context"
	"errors"
	"github.com/abenzerps/w8ro/internal/fsperm"
	"github.com/abenzerps/w8ro/internal/lifecycle"
	"io"
	"os"

	w8runtime "github.com/abenzerps/w8ro/internal/runtime"
)

type serviceAction string

const (
	serviceActionInstall   serviceAction = "install"
	serviceActionStart     serviceAction = "start"
	serviceActionStop      serviceAction = "stop"
	serviceActionRestart   serviceAction = "restart"
	serviceActionStatus    serviceAction = "status"
	serviceActionUninstall serviceAction = "uninstall"
)

type serviceCommandService interface {
	Install(context.Context) (w8runtime.Result, error)
	Start(context.Context) (w8runtime.Result, error)
	Stop(context.Context) (w8runtime.Result, error)
	Restart(context.Context) (w8runtime.Result, error)
	Status(context.Context) (w8runtime.StatusReport, error)
	Uninstall(context.Context) (w8runtime.Result, error)
}

type serviceComposer interface {
	Compose(context.Context) (serviceCommandService, error)
}

func runServiceCommand(
	args []string,
	stdout io.Writer,
	stderr io.Writer,
	composer serviceComposer,
) (exit int) {
	if code, handled := commandHelp("service", args, stdout, stderr); handled {
		return code
	}

	if stdout == nil || stderr == nil || composer == nil {
		return 1
	}
	action, ok := parseServiceInvocation(args)
	if !ok {
		return writeCommandUsage(stderr, "service", args)
	}
	ctx, _ := fsperm.ForOperation(context.Background(), uint32(os.Geteuid())) //nolint:gosec // The supported OS effective UID is nonnegative and fits the native uint32 UID.
	if action != serviceActionStatus {
		home := os.Getenv("HOME")
		lease, lockErr := lifecycle.Acquire(ctx, home)
		if lockErr != nil {
			if lifecycle.ErrorCode(lockErr) == "busy" {
				return writeServiceText(stderr, "w8ro: busy\n", 1)
			}
			return writeServiceError(stderr, lockErr)
		}
		defer func() {
			if err := lease.Close(); err != nil {
				exit = writeServiceError(stderr, err)
			}
		}()
	}
	service, err := composer.Compose(ctx)
	if err != nil || service == nil {
		return writeServiceError(stderr, err)
	}
	if action == serviceActionStatus {
		report, err := service.Status(ctx)
		if err != nil {
			return writeServiceError(stderr, err)
		}
		text, ok := renderServiceStatus(report)
		if !ok {
			return writeServiceError(stderr, nil)
		}
		return writeServiceText(stdout, text, 0)
	}

	var result w8runtime.Result
	switch action {
	case serviceActionInstall:
		result, err = service.Install(ctx)
	case serviceActionStart:
		result, err = service.Start(ctx)
	case serviceActionStop:
		result, err = service.Stop(ctx)
	case serviceActionRestart:
		result, err = service.Restart(ctx)
	case serviceActionUninstall:
		result, err = service.Uninstall(ctx)
	default:
		return writeCommandUsage(stderr, "service", args)
	}
	if err != nil {
		return writeServiceError(stderr, err)
	}
	if !validRuntimeOutcome(result.Outcome) {
		return writeServiceError(stderr, nil)
	}
	return writeServiceText(
		stdout,
		"service "+string(action)+" "+string(result.Outcome)+"\n",
		0,
	)
}

func parseServiceInvocation(args []string) (serviceAction, bool) {
	if len(args) != 1 {
		return "", false
	}
	action := serviceAction(args[0])
	switch action {
	case serviceActionInstall,
		serviceActionStart,
		serviceActionStop,
		serviceActionRestart,
		serviceActionStatus,
		serviceActionUninstall:
		return action, true
	default:
		return "", false
	}
}

func validRuntimeOutcome(value w8runtime.Outcome) bool {
	switch value {
	case w8runtime.OutcomeInstalled,
		w8runtime.OutcomeAlreadyInstalled,
		w8runtime.OutcomeStarted,
		w8runtime.OutcomeAlreadyRunning,
		w8runtime.OutcomeStopped,
		w8runtime.OutcomeAlreadyStopped,
		w8runtime.OutcomeRestarted,
		w8runtime.OutcomeUninstalled,
		w8runtime.OutcomeAlreadyUninstalled:
		return true
	default:
		return false
	}
}

func validRuntimeStatus(value w8runtime.LifecycleStatus) bool {
	switch value {
	case w8runtime.StatusInstalledLoadedRunning,
		w8runtime.StatusInstalledLoadedNotRunning,
		w8runtime.StatusInstalledNotLoaded,
		w8runtime.StatusNotInstalled:
		return true
	default:
		return false
	}
}

func writeServiceError(writer io.Writer, err error) int {
	if text, ok := currentNamedACLPermissionText(err); ok {
		return writeServiceText(writer, "w8ro: "+text+"\n", 1)
	}
	if text, ok := currentUnsafePermissionText(err); ok {
		return writeServiceText(writer, "w8ro: "+text+"\n", 1)
	}
	code := w8runtime.CodeUnavailable
	var runtimeError *w8runtime.Error
	if errors.As(err, &runtimeError) && validRuntimeCode(runtimeError.Code()) {
		code = runtimeError.Code()
	}
	return writeServiceText(writer, "w8ro: "+string(code)+"\n", 1)
}

func validRuntimeCode(code w8runtime.Code) bool {
	switch code {
	case w8runtime.CodeInvalid,
		w8runtime.CodeUnsupported,
		w8runtime.CodeUnavailable,
		w8runtime.CodeConflict,
		w8runtime.CodeCommandFailed,
		w8runtime.CodeUncertain:
		return true
	default:
		return false
	}
}

func writeServiceText(writer io.Writer, value string, exitCode int) int {
	if writer == nil {
		return 1
	}
	written, err := io.WriteString(writer, value)
	if err != nil || written != len(value) {
		return 1
	}
	return exitCode
}
