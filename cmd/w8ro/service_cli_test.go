package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"

	w8runtime "github.com/abenzerps/w8ro/internal/runtime"
	"github.com/abenzerps/w8ro/internal/tui"
)

type serviceCLIFakeComposer struct {
	service serviceCommandService
	err     error
	calls   int
}

func (composer *serviceCLIFakeComposer) Compose(
	context.Context,
) (serviceCommandService, error) {
	composer.calls++
	return composer.service, composer.err
}

type serviceCLIFakeService struct {
	action serviceAction
	err    error
	report w8runtime.StatusReport
	calls  int
}

func (service *serviceCLIFakeService) result(
	action serviceAction,
	outcome w8runtime.Outcome,
) (w8runtime.Result, error) {
	service.action = action
	service.calls++
	return w8runtime.Result{Outcome: outcome}, service.err
}

func (service *serviceCLIFakeService) Install(
	context.Context,
) (w8runtime.Result, error) {
	return service.result(serviceActionInstall, w8runtime.OutcomeInstalled)
}

func (service *serviceCLIFakeService) Start(
	context.Context,
) (w8runtime.Result, error) {
	return service.result(serviceActionStart, w8runtime.OutcomeStarted)
}

func (service *serviceCLIFakeService) Stop(
	context.Context,
) (w8runtime.Result, error) {
	return service.result(serviceActionStop, w8runtime.OutcomeStopped)
}

func (service *serviceCLIFakeService) Restart(
	context.Context,
) (w8runtime.Result, error) {
	return service.result(serviceActionRestart, w8runtime.OutcomeRestarted)
}

func (service *serviceCLIFakeService) Status(
	context.Context,
) (w8runtime.StatusReport, error) {
	service.action = serviceActionStatus
	service.calls++
	report := service.report
	if report.Lifecycle == "" {
		report.Lifecycle = w8runtime.StatusInstalledLoadedRunning
	}
	return report, service.err
}

func (service *serviceCLIFakeService) Uninstall(
	context.Context,
) (w8runtime.Result, error) {
	return service.result(serviceActionUninstall, w8runtime.OutcomeUninstalled)
}

func TestServiceCommandExactHarnessMatrix(t *testing.T) {
	t.Setenv("HOME", serviceLockTestHome(t))
	for _, action := range []serviceAction{
		serviceActionInstall,
		serviceActionStart,
		serviceActionStop,
		serviceActionRestart,
		serviceActionStatus,
		serviceActionUninstall,
	} {
		t.Run(string(action), func(t *testing.T) {
			service := &serviceCLIFakeService{report: defaultServiceFakeReport()}
			composer := &serviceCLIFakeComposer{service: service}
			var stdout, stderr bytes.Buffer
			code := runServiceCommand(
				[]string{string(action)},
				&stdout,
				&stderr,
				composer,
			)
			if code != 0 || stderr.Len() != 0 ||
				composer.calls != 1 || service.calls != 1 ||
				service.action != action {
				t.Fatalf(
					"result = %d/%q/%q compose=%d calls=%d action=%q",
					code,
					stdout.String(),
					stderr.String(),
					composer.calls,
					service.calls,
					service.action,
				)
			}
		})
	}

	for name, args := range map[string][]string{

		"extra":      {"status", "extra"},
		"unknown":    {"enable"},
		"wrong case": {"Status"},
	} {
		t.Run(name, func(t *testing.T) {
			composer := &serviceCLIFakeComposer{service: &serviceCLIFakeService{}}
			var stdout, stderr bytes.Buffer
			code := runServiceCommand(args, &stdout, &stderr, composer)
			if code != 2 || stdout.Len() != 0 ||
				stderr.String() != expectedCommandUsage("service", args) ||
				composer.calls != 0 {
				t.Fatalf(
					"result = %d/%q/%q compose=%d",
					code,
					stdout.String(),
					stderr.String(),
					composer.calls,
				)
			}
		})
	}
}

func TestServiceCommandErrorsAreTypedAndSecretFree(t *testing.T) {
	t.Setenv("HOME", serviceLockTestHome(t))
	secret := "SENTINEL_PRIVATE_RUNTIME_DETAIL"
	service := &serviceCLIFakeService{err: errors.New(secret)}
	composer := &serviceCLIFakeComposer{service: service}
	var stdout, stderr bytes.Buffer
	code := runServiceCommand([]string{"start"}, &stdout, &stderr, composer)
	if code != 1 || stdout.Len() != 0 ||
		stderr.String() != "w8ro: runtime_unavailable\n" ||
		bytes.Contains(stderr.Bytes(), []byte(secret)) {
		t.Fatalf("result = %d/%q/%q", code, stdout.String(), stderr.String())
	}
}

func TestRuntimeServiceErrorsMapToSafeCLIAndTUIResults(t *testing.T) {
	for _, test := range []struct {
		code    w8runtime.Code
		allowed bool
		wantCLI string
		wantTUI tui.ServiceActionOutcome
	}{
		{w8runtime.CodeInvalid, true, "runtime_invalid", tui.ServiceActionInvalid},
		{w8runtime.CodeUnsupported, true, "runtime_unsupported", tui.ServiceActionUnsupported},
		{w8runtime.CodeUnavailable, true, "runtime_unavailable", tui.ServiceActionUnavailable},
		{w8runtime.CodeConflict, true, "runtime_conflict", tui.ServiceActionConflict},
		{w8runtime.CodeCommandFailed, true, "runtime_command_failed", tui.ServiceActionCommandFailed},
		{w8runtime.CodeUncertain, true, "runtime_uncertain", tui.ServiceActionUncertain},
		{"SENTINEL_UNKNOWN_RUNTIME_CODE", false, "runtime_unavailable", tui.ServiceActionUnavailable},
	} {
		t.Run(string(test.code), func(t *testing.T) {
			if got := validRuntimeCode(test.code); got != test.allowed {
				t.Errorf("allowed = %t, want %t", got, test.allowed)
			}
			err := fmt.Errorf("SENTINEL_PRIVATE_RUNTIME_DETAIL: %w", serviceRuntimeErrorFixture(t, test.code))
			var stderr bytes.Buffer
			if exit := writeServiceError(&stderr, err); exit != 1 || stderr.String() != "w8ro: "+test.wantCLI+"\n" {
				t.Errorf("CLI result = %d/%q, want exit 1 with code %s", exit, stderr.String(), test.wantCLI)
			}
			if got := tuiServiceErrorOutcome(err); got != test.wantTUI {
				t.Errorf("TUI outcome = %d, want %d", got, test.wantTUI)
			}
		})
	}
}

func serviceRuntimeErrorFixture(t *testing.T, code w8runtime.Code) *w8runtime.Error {
	t.Helper()
	result := &w8runtime.Error{}
	field := reflect.ValueOf(result).Elem().FieldByName("code")
	if !field.IsValid() || !field.CanAddr() || field.Type() != reflect.TypeFor[w8runtime.Code]() {
		t.Fatal("runtime error fixture requires an addressable Code field")
	}
	// Construct typed errors for reserved and unknown codes at the presentation boundary.
	reflect.NewAt(field.Type(), field.Addr().UnsafePointer()).Elem().SetString(string(code))
	return result
}

func TestServiceCommandUnsafeLockPreconditionsFailBeforeComposition(t *testing.T) {
	for _, kind := range []string{"empty-home", "relative-home", "unsafe-bin", "unsafe-lock"} {
		t.Run(kind, func(t *testing.T) {
			home := serviceLockTestHome(t)
			switch kind {
			case "empty-home":
				home = ""
			case "relative-home":
				home = "relative"
			default:
				bin := filepath.Join(home, ".local", "bin")
				if err := os.MkdirAll(bin, 0700); err != nil {
					t.Fatal(err)
				}
				if kind == "unsafe-bin" {
					if err := os.Chmod(bin, 0777); err != nil {
						t.Fatal(err)
					}
				} else {
					lock := filepath.Join(bin, ".w8ro.lock")
					if err := os.WriteFile(lock, nil, 0600); err != nil {
						t.Fatal(err)
					}
					if err := os.Chmod(lock, 0777); err != nil {
						t.Fatal(err)
					}
				}
			}
			t.Setenv("HOME", home)
			service := &serviceCLIFakeService{}
			composer := &serviceCLIFakeComposer{service: service}
			var stdout, stderr bytes.Buffer
			code := runServiceCommand([]string{"start"}, &stdout, &stderr, composer)
			want := "w8ro: runtime_unavailable\n"
			if kind == "unsafe-bin" && runtime.GOOS == "linux" {
				want = "w8ro: ~/.local/bin is writable by group or others. Run 'chmod go-w ~/.local/bin' and try again. (permission_denied)\n"
			}
			if code != 1 || stdout.Len() != 0 || stderr.String() != want || composer.calls != 0 || service.calls != 0 {
				t.Fatalf("unsafe lock result = %d/%q/%q compose=%d service=%d", code, stdout.String(), stderr.String(), composer.calls, service.calls)
			}
		})
	}
}

func serviceLockTestHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	if err := os.Chmod(home, 0700); err != nil {
		t.Fatal(err)
	}
	return home
}
