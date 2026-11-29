package runtime

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
)

type statusConvergenceWaiter interface {
	waitForRuntimeStatus(context.Context, time.Duration) error
}

type fileIdentity struct {
	device uint64
	inode  uint64
}

type LifecycleStatus string

const (
	StatusInstalledLoadedRunning    LifecycleStatus = "installed_loaded_running"
	StatusInstalledLoadedNotRunning LifecycleStatus = "installed_loaded_not_running"
	StatusInstalledNotLoaded        LifecycleStatus = "installed_not_loaded"
	StatusNotInstalled              LifecycleStatus = "not_installed"
)

type Enablement string

const (
	EnablementEnabled  Enablement = "enabled"
	EnablementDisabled Enablement = "disabled"
)

func (value Enablement) Validate() bool {
	switch value {
	case EnablementEnabled, EnablementDisabled:
		return true
	default:
		return false
	}
}

type StatusReport struct {
	Lifecycle  LifecycleStatus
	Enablement Enablement
}

func (report StatusReport) Validate() bool {
	if !validStatus(report.Lifecycle) {
		return false
	}
	return report.Enablement == "" || report.Enablement.Validate()
}

type Outcome string

const (
	OutcomeInstalled          Outcome = "installed"
	OutcomeAlreadyInstalled   Outcome = "already_installed"
	OutcomeStarted            Outcome = "started"
	OutcomeAlreadyRunning     Outcome = "already_running"
	OutcomeStopped            Outcome = "stopped"
	OutcomeAlreadyStopped     Outcome = "already_stopped"
	OutcomeRestarted          Outcome = "restarted"
	OutcomeUninstalled        Outcome = "uninstalled"
	OutcomeAlreadyUninstalled Outcome = "already_uninstalled"
)

type Result struct {
	Outcome Outcome
}

type Code string

const (
	CodeInvalid       Code = "runtime_invalid"
	CodeUnsupported   Code = "runtime_unsupported"
	CodeUnavailable   Code = "runtime_unavailable"
	CodeConflict      Code = "runtime_conflict"
	CodeCommandFailed Code = "runtime_command_failed"
	CodeUncertain     Code = "runtime_uncertain"
)

type Error struct {
	cause error
	code  Code
}

func (err *Error) Error() string {
	if err == nil {
		return string(CodeUnavailable)
	}
	return string(err.code)
}

func (err *Error) Code() Code {
	if err == nil {
		return CodeUnavailable
	}
	return err.code
}

func (err *Error) Is(target error) bool {
	var other *Error
	return errors.As(target, &other) && err.Code() == other.Code()
}

func (err *Error) Unwrap() error {
	if err == nil {
		return nil
	}
	return err.cause
}

func runtimeError(code Code) error {
	return &Error{code: code}
}

func validStatus(status LifecycleStatus) bool {
	switch status {
	case StatusInstalledLoadedRunning,
		StatusInstalledLoadedNotRunning,
		StatusInstalledNotLoaded,
		StatusNotInstalled:
		return true
	default:
		return false
	}
}

func validAbsolutePath(path string) bool {
	return path != "" &&
		len(path) <= 4096 &&
		utf8.ValidString(path) &&
		!strings.ContainsAny(path, "\x00\r\n") &&
		filepath.IsAbs(path) &&
		filepath.Clean(path) == path
}

func validHomePath(path string) bool {
	return validAbsolutePath(path) && filepath.Dir(path) != path
}
