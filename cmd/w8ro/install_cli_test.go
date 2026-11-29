package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/lifecycle"
	"github.com/abenzerps/w8ro/internal/localfs"
	w8runtime "github.com/abenzerps/w8ro/internal/runtime"
	"github.com/abenzerps/w8ro/internal/tui"
	"github.com/abenzerps/w8ro/internal/update"
	"github.com/abenzerps/w8ro/internal/version"
)

type installCommandFakeService struct {
	report      w8runtime.StatusReport
	calls       int
	failInstall bool
	onStop      func()
}

func (s *installCommandFakeService) AdmitBinary(context.Context) error { s.calls++; return nil }
func (s *installCommandFakeService) Status(context.Context) (w8runtime.StatusReport, error) {
	s.calls++
	return s.report, nil
}
func (s *installCommandFakeService) Install(context.Context) (w8runtime.Result, error) {
	s.calls++
	if s.failInstall {
		return w8runtime.Result{}, errors.New("sentinel")
	}
	s.report.Lifecycle = w8runtime.StatusInstalledLoadedRunning
	s.report.Enablement = w8runtime.EnablementEnabled
	return w8runtime.Result{}, nil
}
func (s *installCommandFakeService) Start(context.Context) (w8runtime.Result, error) {
	s.calls++
	s.report.Lifecycle = w8runtime.StatusInstalledLoadedRunning
	return w8runtime.Result{}, nil
}
func (s *installCommandFakeService) Stop(context.Context) (w8runtime.Result, error) {
	s.calls++
	if s.onStop != nil {
		s.onStop()
	}
	s.report.Lifecycle = w8runtime.StatusInstalledNotLoaded
	return w8runtime.Result{}, nil
}
func (s *installCommandFakeService) Restart(context.Context) (w8runtime.Result, error) {
	s.calls++
	return w8runtime.Result{}, nil
}

// Every install-command fixture has explicit fake manager and health ports.
// No production composition, production CommandPort or 8765 socket is reachable.
func installCommandFixture(t *testing.T) installComposition {
	t.Helper()
	home := serviceLockTestHome(t)
	source := sharedInstallSourceStub(t)
	service := &installCommandFakeService{report: w8runtime.StatusReport{Lifecycle: w8runtime.StatusNotInstalled}}
	identity := lifecycle.Identity{Version: version.Product(), Revision: version.Revision()}
	installer := lifecycle.Installer{PathEnvironment: lifecycle.PathEnvironment{Shell: "/bin/zsh", GlobalZshenv: func(string) (bool, error) { return false, nil }}, Home: home, Source: source, UID: os.Geteuid(), Platform: runtime.GOOS + "/" + runtime.GOARCH, Service: service, Candidate: identity,
		PlatformAdmission: func(context.Context) error { return nil }, Admission: func(context.Context) error { return nil },
		Probe: func(context.Context) lifecycle.Health {
			if service.report.Lifecycle != w8runtime.StatusInstalledLoadedRunning {
				return lifecycle.Health{Refused: true}
			}
			return lifecycle.Health{Valid: true, Ready: true, Serving: true, Identity: identity}
		},
		Run: func(context.Context, string, []string) ([]byte, int, error) {
			raw, _ := json.Marshal(struct {
				Schema   int    `json:"schema_version"`
				Version  string `json:"version"`
				Revision string `json:"revision"`
			}{1, identity.Version, identity.Revision})
			return raw, 0, nil
		},
		Wait: func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
	}
	if _, ok := installer.Service.(*installCommandFakeService); !ok {
		t.Fatal("fixture used production manager")
	}
	return installComposition{installer: installer, eligibility: func(io.Reader, io.Writer) bool { return false }, snapshot: func(io.Writer) tui.OutputSnapshot { return tui.OutputSnapshot{} }, launch: func(io.Reader, io.Writer) error { t.Fatal("unexpected TUI"); return nil }, context: func() (context.Context, func()) { return context.Background(), func() {} }}
}

func TestInstallGuardedHomeAdmission(t *testing.T) {
	home := serviceLockTestHome(t)
	err := localfs.CheckLifecycle(context.Background(), home, 0)
	if err != nil {
		t.Fatalf("%v: %v", err, errors.Unwrap(err))
	}
}
func TestInstallInvocationAndExitCodes(t *testing.T) {
	for _, kind := range []string{"success", "root", "usage", "duplicate", "interrupt", "hup", "term"} {
		t.Run(kind, func(t *testing.T) {
			c := installCommandFixture(t)
			args := []string{"--no-launch"}
			want := 0
			switch kind {
			case "root":
				c.installer.UID = 0
				want = 1
			case "usage":
				args = []string{"--unknown"}
				want = 2
			case "duplicate":
				args = []string{"--no-launch", "--no-launch"}
				want = 2
			case "interrupt", "hup", "term":
				c.installer.Admission = func(context.Context) error { return context.Canceled }
				c.context = func() (context.Context, func()) {
					ctx, cancel := context.WithCancel(context.Background())
					cancel()
					return ctx, func() {}
				}
				want = 130
			}
			var out, stderr bytes.Buffer
			got := runInstallCommand(args, strings.NewReader(""), &out, &stderr, c)
			if got != want {
				t.Fatalf("exit %d want %d, %q/%q", got, want, out.String(), stderr.String())
			}
			if kind == "success" && (!strings.Contains(out.String(), "next: run 'source ~/.zshrc' then 'w8ro'.") || !strings.Contains(out.String(), "Updated PATH in ~/.zshrc")) {
				t.Fatal("wrong persistent PATH output")
			}
			if want == 130 && !strings.Contains(out.String(), "Interrupted; run the installer again to finish.") {
				t.Fatal("interruption missing")
			}
		})
	}
}
func TestInstallTUIEligibilityAndLockRelease(t *testing.T) {
	c := installCommandFixture(t)
	calls := 0
	c.eligibility = func(io.Reader, io.Writer) bool { calls++; return true }
	c.launch = func(io.Reader, io.Writer) error {
		lease, err := lifecycle.Acquire(context.Background(), c.installer.Home)
		if err != nil {
			t.Fatal("TUI inherited lock")
		}
		return lease.Close()
	}
	var out, stderr bytes.Buffer
	if code := runInstallCommand(nil, strings.NewReader(""), &out, &stderr, c); code != 0 {
		t.Fatalf("exit %d: %s", code, out.String())
	}
	if calls != 1 {
		t.Fatal("eligibility evaluated more than once")
	}
}
func TestInstallEntryPointsBusy(t *testing.T) {
	home := serviceLockTestHome(t)
	t.Setenv("HOME", home)
	lease, err := lifecycle.Acquire(context.Background(), home)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	var out, stderr bytes.Buffer
	service := &serviceCLIFakeService{report: defaultServiceFakeReport()}
	composer := &serviceCLIFakeComposer{service: service}
	if code := runServiceCommand([]string{"start"}, &out, &stderr, composer); code != 1 || stderr.String() != "w8ro: busy\n" || service.calls != 0 || composer.calls != 0 {
		t.Fatal("service failed lock boundary")
	}
	stderr.Reset()
	if code := runServiceCommand([]string{"status"}, &out, &stderr, composer); code != 0 {
		t.Fatal("status acquired lifecycle lock")
	}
	service.calls = 0
	adapter := tuiServiceActionsAdapter{source: service, home: home}
	if adapter.ExecuteServiceAction(context.Background(), tui.ServiceActionStart) != tui.ServiceActionBusy || service.calls != 0 {
		t.Fatal("TUI failed lock boundary")
	}
	setup := &productionSetupRuntime{home: home, service: service}
	stderr.Reset()
	if code := executeSetupService(context.Background(), setup, false, nil, nil, 0, 0, &out, &stderr); code != 1 || stderr.String() != "w8ro: busy\n" || service.calls != 0 {
		t.Fatal("setup failed lock boundary")
	}
	c := installCommandFixture(t)
	c.installer.Home = home
	stderr.Reset()
	out.Reset()
	if code := runInstallCommand(nil, strings.NewReader(""), &out, &stderr, c); code != 1 || !strings.Contains(out.String(), "(busy)") {
		t.Fatal("install failed lock boundary")
	}
}

func TestInstallHealthProbeIsHermetic(t *testing.T) {
	for _, kind := range []string{"ready", "starting", "malformed", "oversize", "trailing", "refused"} {
		t.Run(kind, func(t *testing.T) {
			client := &http.Client{Transport: activationRoundTripperFunc(func(request *http.Request) (*http.Response, error) {
				if request.URL.Host != "sentinel.invalid" {
					t.Fatal("test attempted real gateway")
				}
				body := `{"status":"ready","serving":true,"version":"v1.0.0","revision":"sentinel"}`
				switch kind {
				case "starting":
					body = `{"status":"starting","serving":false,"version":"v1.0.0","revision":"sentinel"}`
				case "malformed":
					body = `{}`
				case "oversize":
					body = strings.Repeat("x", 8193)
				case "trailing":
					body += " {}"
				case "refused":
					return nil, errors.New("sentinel transport failure")
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
			})}
			health := installHealthProbe(client, "http://sentinel.invalid/healthz")(context.Background())
			if kind == "ready" && (!health.Valid || !health.Ready || health.Identity.Revision != "sentinel") {
				t.Fatal("valid health lost")
			}
			if kind == "starting" && (!health.Valid || !health.Starting || health.Ready) {
				t.Fatal("starting health classification lost")
			}
			if kind != "ready" && kind != "starting" && health.Valid {
				t.Fatal("invalid health accepted")
			}
		})
	}
}
func TestInstallFromBootstrapSuppressesHeader(t *testing.T) {
	c := installCommandFixture(t)
	parent := filepath.Join(c.installer.Home, ".w8ro-install.test")
	if err := os.Mkdir(parent, 0700); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(c.installer.Source)
	if err != nil {
		t.Fatal(err)
	}
	c.installer.Source = filepath.Join(parent, "w8ro")
	if err := os.WriteFile(c.installer.Source, raw, 0700); err != nil {
		t.Fatal(err)
	}
	var out, stderr bytes.Buffer
	if code := runInstallCommand([]string{"--from-bootstrap", "--no-launch"}, strings.NewReader(""), &out, &stderr, c); code != 0 {
		t.Fatalf("bootstrap: %d %s", code, out.String())
	}
	if _, err := os.Stat(c.installer.Source); !os.IsNotExist(err) {
		t.Fatal("bootstrap source not removed")
	}
}

func TestInstallManagedAdapterUsesFakeCommandPort(t *testing.T) {
	fixture := newPreparationFixture(t)
	if fixture.inner == nil {
		t.Fatal("fake command port missing")
	}
	if err := os.Remove(fixture.binaryPath()); err != nil {
		t.Fatal(err)
	}
	c := installCommandFixture(t)
	c.installer.Home = fixture.home
	service := &installServiceComposition{command: fixture.recorder}
	c.installer.Service = service
	c.installer.Probe = func(ctx context.Context) lifecycle.Health {
		if service.command != fixture.recorder {
			t.Fatal("production CommandPort reached")
		}
		report, err := service.Status(ctx)
		if err != nil {
			return lifecycle.Health{}
		}
		if report.Lifecycle != w8runtime.StatusInstalledLoadedRunning {
			return lifecycle.Health{Refused: true}
		}
		return lifecycle.Health{Valid: true, Ready: true, Serving: true, Identity: c.installer.Candidate}
	}
	var out, stderr bytes.Buffer
	if code := runInstallCommand([]string{"--no-launch"}, strings.NewReader(""), &out, &stderr, c); code != 0 {
		t.Fatalf("managed install: %d: %s/%s", code, out.String(), stderr.String())
	}
	if len(fixture.mutatingCalls()) == 0 {
		t.Fatal("fake manager was not exercised")
	}
}

func TestInstallErrorTextGoldenParity(t *testing.T) {
	for _, test := range []struct{ code, file string }{{"root_refused", "state05_refused_root.golden"}, {"unsupported_platform", "state05_refused_platform.golden"}, {"service_failed", "state04_service_failed.golden"}} {
		golden, err := os.ReadFile(filepath.Join("..", "..", "internal", "tui", "testdata", "lifecycle", test.file))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(golden, []byte(installErrorText(test.code))) {
			t.Fatalf("%s differs from lifecycle golden", test.code)
		}
	}

}

func TestConcurrentInstallAndServiceStart(t *testing.T) {
	c := installCommandFixture(t)
	t.Setenv("HOME", c.installer.Home)
	entered, release := make(chan struct{}), make(chan struct{})
	c.installer.Admission = func(context.Context) error { close(entered); <-release; return nil }
	done := make(chan int, 1)
	var installOut, installErr bytes.Buffer
	go func() {
		done <- runInstallCommand([]string{"--no-launch"}, strings.NewReader(""), &installOut, &installErr, c)
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("install did not enter locked admission")
	}
	service := &serviceCLIFakeService{}
	var out, stderr bytes.Buffer
	code := runServiceCommand([]string{"start"}, &out, &stderr, &serviceCLIFakeComposer{service: service})
	close(release)
	if code != 1 || stderr.String() != "w8ro: busy\n" || service.calls != 0 {
		t.Fatal("concurrent start escaped install lease")
	}
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("install %d: %s", code, installOut.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("install did not finish")
	}
}

func TestSystemdUserUnavailableSingleLineAcrossAdmissionCommands(t *testing.T) {
	const wantMsg = "Needs a systemd user session. Log in as this user directly (not with su or sudo) and try again. (systemd_user_unavailable)"
	admission := func(context.Context) error {
		return &lifecycle.Error{Code: "systemd_user_unavailable"}
	}

	t.Run("install", func(t *testing.T) {
		c := installCommandFixture(t)
		c.installer.PlatformAdmission = admission
		var out, stderr bytes.Buffer
		code := runInstallCommand([]string{"--no-launch"}, strings.NewReader(""), &out, &stderr, c)
		want := "w8ro install: error: " + wantMsg + "\n"
		if code != 1 || out.String() != want || stderr.Len() != 0 {
			t.Fatalf("install = %d/%q/%q, want 1/%q/\"\"", code, out.String(), stderr.String(), want)
		}
	})

	t.Run("uninstall", func(t *testing.T) {
		c := uninstallCommandFixture(t)
		c.remover.PlatformAdmission = admission
		var out, stderr bytes.Buffer
		code := runUninstallCommand([]string{"--yes"}, strings.NewReader(""), &out, &stderr, c)
		want := "w8ro uninstall: error: " + wantMsg + "\n"
		if code != 1 || out.String() != want || stderr.Len() != 0 {
			t.Fatalf("uninstall = %d/%q/%q, want 1/%q/\"\"", code, out.String(), stderr.String(), want)
		}
	})

	for _, tc := range []struct {
		name   string
		args   []string
		prefix string
	}{
		{"update", nil, "w8ro update: error: "},
		{"update_check", []string{"--check"}, "w8ro update check: error: "},
		{"update_rollback", []string{"--rollback"}, "w8ro rollback: error: "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := installCommandFixture(t)
			c := updateComposition{
				updater: update.Updater{
					Home:              base.installer.Home,
					Version:           "v1.4.2",
					UID:               os.Geteuid(),
					Platform:          base.installer.Platform,
					PlatformAdmission: admission,
				},
				snapshot: base.snapshot,
				context:  base.context,
			}
			var out, stderr bytes.Buffer
			code := runUpdateCommand(tc.args, &out, &stderr, c)
			want := tc.prefix + wantMsg + "\n"
			if code != 1 || out.String() != want || stderr.Len() != 0 {
				t.Fatalf("%s = %d/%q/%q, want 1/%q/\"\"", tc.name, code, out.String(), stderr.String(), want)
			}
		})
	}
}

func TestInstallSignalContextSecondSignalExitsAndRespectsDeferWindow(t *testing.T) {
	for _, tc := range []struct {
		name string
		sig  os.Signal
		want int
	}{
		{"int", os.Interrupt, 130},
		{"term", syscall.SIGTERM, 143},
		{"hup", syscall.SIGHUP, 129},
	} {
		t.Run(tc.name, func(t *testing.T) {
			signals := make(chan os.Signal)
			handled := make(chan struct{}, 4)
			exited := make(chan int, 1)
			ctx, stop := newInstallSignalContextWithObserver(signals, func(code int) {
				exited <- code
			}, func() {
				handled <- struct{}{}
			})
			defer stop()

			// While deferred, multiple signals must not cancel immediately or call exitFn.
			release := lifecycle.DeferSignals(ctx)
			signals <- tc.sig
			<-handled
			signals <- tc.sig
			<-handled
			select {
			case code := <-exited:
				t.Fatalf("exitFn(%d) called inside deferred window", code)
			default:
			}
			if ctx.Err() != nil {
				t.Fatalf("ctx canceled inside deferred window: %v", ctx.Err())
			}

			// Releasing the deferred window cancels ctx; the very next signal must exit immediately.
			release()
			<-ctx.Done()
			signals <- tc.sig
			if got := <-exited; got != tc.want {
				t.Fatalf("signal after deferred release exit = %d; want %d", got, tc.want)
			}

			// Outside deferred window: first signal cancels without exiting, second signal exits.
			signals2 := make(chan os.Signal)
			handled2 := make(chan struct{}, 2)
			exited2 := make(chan int, 1)
			ctx2, stop2 := newInstallSignalContextWithObserver(signals2, func(code int) {
				exited2 <- code
			}, func() {
				handled2 <- struct{}{}
			})
			defer stop2()
			signals2 <- tc.sig
			<-handled2
			<-ctx2.Done()
			select {
			case code := <-exited2:
				t.Fatalf("first signal unexpectedly exited with %d", code)
			default:
			}
			signals2 <- tc.sig
			if got := <-exited2; got != tc.want {
				t.Fatalf("second signal exit = %d; want %d", got, tc.want)
			}

			// Calling stop() prevents any exitFn invocation.
			signals3 := make(chan os.Signal, 1)
			exited3 := make(chan int, 1)
			_, stop3 := newInstallSignalContext(signals3, func(code int) {
				exited3 <- code
			})
			stop3()
			signals3 <- tc.sig
			select {
			case code := <-exited3:
				t.Fatalf("exitFn(%d) invoked after stop()", code)
			default:
			}

			// Concurrent stop() vs 2nd signal race must remain data-race-free and cleanly terminate.
			for range 16 {
				signals4 := make(chan os.Signal, 2)
				handled4 := make(chan struct{}, 2)
				exited4 := make(chan int, 1)
				ctx4, stop4 := newInstallSignalContextWithObserver(signals4, func(code int) {
					exited4 <- code
				}, func() {
					handled4 <- struct{}{}
				})
				signals4 <- tc.sig
				<-handled4
				<-ctx4.Done()

				start := make(chan struct{})
				doneRace := make(chan struct{}, 2)
				go func() {
					<-start
					stop4()
					doneRace <- struct{}{}
				}()
				go func() {
					<-start
					signals4 <- tc.sig
					doneRace <- struct{}{}
				}()
				close(start)
				<-doneRace
				<-doneRace
			}
		})
	}
}
