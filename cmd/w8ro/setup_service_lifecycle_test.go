package main

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/lifecycle"
	w8runtime "github.com/abenzerps/w8ro/internal/runtime"
)

type setupServiceLeaseFixture struct {
	*setupCLIFakeService
	t           *testing.T
	ctx         context.Context
	acquireErr  error
	releaseErr  error
	releases    int
	whenRelease func()
}

func (service *setupServiceLeaseFixture) AcquireService(ctx context.Context) (func() error, error) {
	service.ctx = ctx
	service.calls = append(service.calls, "acquire")
	if ctx.Value(lifecycleCLIContextKey{}) != "SENTINEL_SERVICE_CONTEXT" {
		service.t.Fatal("service lease lost caller context")
	}
	return func() error {
		service.releases++
		service.calls = append(service.calls, "release")
		service.whenRelease()
		return service.releaseErr
	}, service.acquireErr
}

func (service *setupServiceLeaseFixture) ServiceStatus(ctx context.Context) (w8runtime.LifecycleStatus, error) {
	if ctx != service.ctx {
		service.t.Fatal("status escaped service lease context")
	}
	return service.setupCLIFakeService.ServiceStatus(ctx)
}

func (service *setupServiceLeaseFixture) InstallService(ctx context.Context) (w8runtime.Result, error) {
	if ctx != service.ctx {
		service.t.Fatal("install escaped service lease context")
	}
	return service.setupCLIFakeService.InstallService(ctx)
}

func (service *setupServiceLeaseFixture) StartService(ctx context.Context) (w8runtime.Result, error) {
	if ctx != service.ctx {
		service.t.Fatal("start escaped service lease context")
	}
	return service.setupCLIFakeService.StartService(ctx)
}

func TestSetupServiceLeaseOwnershipAndExactOutputOnEveryReturn(t *testing.T) {
	const (
		action     = "setup service action_required\n"
		ready      = "setup service ready\n"
		complete   = "setup complete\n"
		incomplete = "setup incomplete\n"
		failed     = "w8ro: setup_unavailable\n"
		guideStart = "setup service action_required next=\"w8ro service start\"\n"
		guideBoth  = "setup service action_required next=\"w8ro service install && w8ro service start\"\n"
	)
	cases := []struct {
		name           string
		initial        w8runtime.LifecycleStatus
		noninteractive bool
		response       string
		errAt          string
		invalidInstall bool
		invalidStart   bool
		final          w8runtime.LifecycleStatus
		missingFinal   bool
		failWrite      string
		presentFails   bool
		acquireErr     error
		wantOut        string
		wantErr        string
		wantCalls      string
	}{
		{name: "busy", acquireErr: &lifecycle.Error{Code: "busy"}, wantErr: "w8ro: busy\n", wantCalls: "acquire"},
		{name: "acquire error", acquireErr: io.ErrClosedPipe, wantErr: failed, wantCalls: "acquire"},
		{name: "status error", errAt: "service_status", wantErr: failed, wantCalls: "acquire,service_status,release"},
		{name: "invalid status", initial: "SENTINEL_INVALID", wantErr: failed, wantCalls: "acquire,service_status,release"},
		{name: "already ready", initial: w8runtime.StatusInstalledLoadedRunning, wantOut: ready + complete, wantCalls: "acquire,service_status,account_ready,release"},
		{name: "ready write fails", initial: w8runtime.StatusInstalledLoadedRunning, failWrite: "first", wantCalls: "acquire,service_status,release"},
		{name: "complete write fails", initial: w8runtime.StatusInstalledLoadedRunning, failWrite: "second", wantOut: ready, wantCalls: "acquire,service_status,account_ready,release"},
		{name: "noninteractive install", initial: w8runtime.StatusNotInstalled, noninteractive: true, wantOut: guideBoth + incomplete, wantErr: "w8ro: setup_action_required\n", wantCalls: "acquire,service_status,release"},
		{name: "noninteractive not loaded", initial: w8runtime.StatusInstalledNotLoaded, noninteractive: true, wantOut: guideStart + incomplete, wantErr: "w8ro: setup_action_required\n", wantCalls: "acquire,service_status,release"},
		{name: "noninteractive not running", initial: w8runtime.StatusInstalledLoadedNotRunning, noninteractive: true, wantOut: guideStart + incomplete, wantErr: "w8ro: setup_action_required\n", wantCalls: "acquire,service_status,release"},
		{name: "guide write fails", initial: w8runtime.StatusNotInstalled, noninteractive: true, failWrite: "first", wantCalls: "acquire,service_status,release"},
		{name: "incomplete write fails", initial: w8runtime.StatusNotInstalled, noninteractive: true, failWrite: "second", wantOut: guideBoth, wantCalls: "acquire,service_status,release"},
		{name: "action write fails", initial: w8runtime.StatusNotInstalled, failWrite: "first", wantCalls: "acquire,service_status,release"},
		{name: "install presentation fails", initial: w8runtime.StatusNotInstalled, presentFails: true, wantOut: action, wantErr: failed, wantCalls: "acquire,service_status,release"},
		{name: "start presentation fails", initial: w8runtime.StatusInstalledNotLoaded, presentFails: true, wantOut: action, wantErr: failed, wantCalls: "acquire,service_status,release"},
		{name: "install refused", initial: w8runtime.StatusNotInstalled, response: "no", wantOut: action + incomplete, wantErr: failed, wantCalls: "acquire,service_status,release"},
		{name: "start refused", initial: w8runtime.StatusInstalledNotLoaded, response: "no", wantOut: action + incomplete, wantErr: failed, wantCalls: "acquire,service_status,release"},
		{name: "install input fails", initial: w8runtime.StatusNotInstalled, wantOut: action + incomplete, wantErr: failed, wantCalls: "acquire,service_status,release"},
		{name: "start input fails", initial: w8runtime.StatusInstalledNotLoaded, wantOut: action + incomplete, wantErr: failed, wantCalls: "acquire,service_status,release"},
		{name: "install fails", initial: w8runtime.StatusNotInstalled, response: "yes", errAt: "service_install", wantOut: action, wantErr: failed, wantCalls: "acquire,service_status,service_install,release"},
		{name: "invalid install result", initial: w8runtime.StatusNotInstalled, response: "yes", invalidInstall: true, wantOut: action, wantErr: failed, wantCalls: "acquire,service_status,service_install,release"},
		{name: "start fails", initial: w8runtime.StatusInstalledNotLoaded, response: "yes", errAt: "service_start", wantOut: action, wantErr: failed, wantCalls: "acquire,service_status,service_start,release"},
		{name: "invalid start result", initial: w8runtime.StatusInstalledNotLoaded, response: "yes", invalidStart: true, wantOut: action, wantErr: failed, wantCalls: "acquire,service_status,service_start,release"},
		{name: "final status error", initial: w8runtime.StatusInstalledNotLoaded, response: "yes", missingFinal: true, wantOut: action, wantErr: failed, wantCalls: "acquire,service_status,service_start,service_status,release"},
		{name: "final not ready", initial: w8runtime.StatusInstalledNotLoaded, response: "yes", final: w8runtime.StatusInstalledLoadedNotRunning, wantOut: action, wantErr: failed, wantCalls: "acquire,service_status,service_start,service_status,release"},
		{name: "install and start", initial: w8runtime.StatusNotInstalled, response: "yes", final: w8runtime.StatusInstalledLoadedRunning, wantOut: action + ready + complete, wantCalls: "acquire,service_status,service_install,service_start,service_status,account_ready,release"},
		{name: "start only", initial: w8runtime.StatusInstalledNotLoaded, response: "yes", final: w8runtime.StatusInstalledLoadedRunning, wantOut: action + ready + complete, wantCalls: "acquire,service_status,service_start,service_status,account_ready,release"},
	}
	for _, test := range cases {
		for _, releaseFails := range []bool{false, true} {
			name := test.name
			if releaseFails {
				name += "/release fails"
			}
			t.Run(name, func(t *testing.T) {
				service := &setupServiceLeaseFixture{t: t, acquireErr: test.acquireErr, setupCLIFakeService: &setupCLIFakeService{
					accountReadiness: []bool{true},
					statuses:         []w8runtime.LifecycleStatus{test.initial},
					errAt:            test.errAt,
					installResult:    w8runtime.Result{Outcome: w8runtime.OutcomeInstalled},
					startResult:      w8runtime.Result{Outcome: w8runtime.OutcomeStarted},
				}}
				if !test.missingFinal {
					service.statuses = append(service.statuses, test.final)
				}
				if test.invalidInstall {
					service.installResult.Outcome = "SENTINEL_INVALID"
				}
				if test.invalidStart {
					service.startResult.Outcome = "SENTINEL_INVALID"
				}
				if releaseFails {
					service.releaseErr = io.ErrClosedPipe
				}
				out := &setupFailAfterWriter{succeedCalls: 100}
				if test.failWrite == "first" {
					out.succeedCalls = 0
				} else if test.failWrite == "second" {
					out.succeedCalls = 1
				}
				var stderr bytes.Buffer
				service.whenRelease = func() {
					if out.buf.String() != test.wantOut || stderr.String() != test.wantErr {
						t.Errorf("release preceded command output: %q/%q", out.buf.String(), stderr.String())
					}
				}
				interaction := &setupCLIFakeInteraction{output: io.Discard}
				if test.response != "" {
					interaction.responses = [][]byte{[]byte(test.response)}
				}
				if test.presentFails {
					interaction.presentFailAt = 1
				}
				ctx := context.WithValue(t.Context(), lifecycleCLIContextKey{}, "SENTINEL_SERVICE_CONTEXT")
				readyID, _ := accounts.ParseAccountID("account-setup-ready")
				readyFacts := []app.AccountReadinessFact{{AccountID: readyID, DisplayLabel: "Setup Ready", Enabled: true, Authentication: app.AccountAuthenticationReady, Setup: app.AccountSetupReady}}
				code := executeSetupService(ctx, service, !test.noninteractive, interaction, readyFacts, 1, 0, out, &stderr)
				wantErr, wantReleases := test.wantErr, 1
				if test.acquireErr != nil {
					wantReleases = 0
				} else if releaseFails {
					wantErr += failed
				}
				wantCode := 1
				if test.wantErr == "" && test.failWrite == "" && !releaseFails && test.acquireErr == nil {
					wantCode = 0
				}
				if code != wantCode || out.buf.String() != test.wantOut || stderr.String() != wantErr || service.releases != wantReleases || strings.Join(service.calls, ",") != test.wantCalls {
					t.Fatalf("code=%d want=%d out=%q err=%q releases=%d calls=%v", code, wantCode, out.buf.String(), stderr.String(), service.releases, service.calls)
				}
			})
		}
	}
}
