// Package lifecycle installs the running executable and converges its managed service.
package lifecycle

import (
	"context"
	"errors"
	"github.com/abenzerps/w8ro/internal/localfs"
	"os"
	"time"

	w8runtime "github.com/abenzerps/w8ro/internal/runtime"
)

type Service interface {
	AdmitBinary(context.Context) error
	Status(context.Context) (w8runtime.StatusReport, error)
	Install(context.Context) (w8runtime.Result, error)
	Start(context.Context) (w8runtime.Result, error)
	Stop(context.Context) (w8runtime.Result, error)
	Restart(context.Context) (w8runtime.Result, error)
}

type Identity struct{ Version, Revision string }
type Health struct {
	Refused, Valid, Ready, Serving, Starting, Stopping bool
	Identity                                           Identity
}
type Event struct{ Kind, Text string }

// Installer's seams are explicit dependencies, never environment overrides.
type Installer struct {
	PathEnvironment        PathEnvironment
	PathResult             PathResult
	PrepareBoot            func(context.Context, *localfs.LifecycleLease, func(Event))
	Home, Source, Platform string
	FromBootstrap          bool
	UID                    int
	PlatformAdmission      func(context.Context) error
	Admission              func(context.Context) error
	Service                Service
	Load                   func(context.Context) (w8runtime.StatusReport, error)
	checkpoint             func(string) error
	Probe                  func(context.Context) Health
	Run                    func(context.Context, string, []string) ([]byte, int, error)
	Now                    func() time.Time
	Wait                   func(context.Context, time.Duration) error
	Emit                   func(Event)
	Candidate              Identity
}

type Error struct {
	Code          string
	Version       string
	HealthFailure bool
	Cause         error
}

func (err *Error) Error() string { return err.Code }
func (err *Error) Unwrap() error { return err.Cause }
func failure(code string) error  { return &Error{Code: code} }

// installAdmissionError keeps the public admission decision separate from its cause.
type installAdmissionError struct {
	code  string
	cause error
}

func (err *installAdmissionError) Error() string { return err.code }
func (err *installAdmissionError) Unwrap() error { return err.cause }

// InstallAdmissionCode identifies the closed result at the install renderer boundary.
func InstallAdmissionCode(err error) (string, bool) {
	var admission *installAdmissionError
	if errors.As(err, &admission) {
		return admission.code, true
	}
	return "", false
}

func ErrorCode(err error) string {
	if err == nil {
		return ""
	}
	if code, ok := InstallAdmissionCode(err); ok {
		return code
	}
	if errors.Is(err, context.Canceled) {
		return "interrupted"
	}
	var known *Error
	if errors.As(err, &known) {
		return known.Code
	}
	if errors.Is(err, os.ErrPermission) {
		return "permission_denied"
	}
	return "candidate_invalid"
}

func Wait(ctx context.Context, duration time.Duration) error {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (installer *Installer) emit(kind, text string) {
	if installer.Emit != nil {
		installer.Emit(Event{kind, text})
	}
}
