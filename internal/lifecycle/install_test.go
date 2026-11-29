package lifecycle

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/localfs"
	w8runtime "github.com/abenzerps/w8ro/internal/runtime"
	"github.com/abenzerps/w8ro/internal/testhome"
)

func TestMain(m *testing.M)                { testhome.Main(m.Run) }
func TestRealHomeAccessGuard(t *testing.T) { testhome.Verify(t) }

type fakeService struct {
	status    w8runtime.StatusReport
	calls     []string
	onRestart func()
	fail      bool
}

func (s *fakeService) AdmitBinary(context.Context) error {
	s.calls = append(s.calls, "admit")
	return nil
}
func (s *fakeService) Status(context.Context) (w8runtime.StatusReport, error) {
	s.calls = append(s.calls, "status")
	return s.status, nil
}
func (s *fakeService) Install(context.Context) (w8runtime.Result, error) {
	s.calls = append(s.calls, "install")
	s.status.Lifecycle = w8runtime.StatusInstalledLoadedRunning
	s.status.Enablement = w8runtime.EnablementEnabled
	return w8runtime.Result{}, nil
}
func (s *fakeService) Start(context.Context) (w8runtime.Result, error) {
	s.calls = append(s.calls, "start")
	if s.fail {
		return w8runtime.Result{}, fmt.Errorf("sentinel")
	}
	s.status.Lifecycle = w8runtime.StatusInstalledLoadedRunning
	return w8runtime.Result{}, nil
}
func (s *fakeService) Stop(context.Context) (w8runtime.Result, error) {
	s.calls = append(s.calls, "stop")
	s.status.Lifecycle = w8runtime.StatusInstalledLoadedNotRunning
	if runtime.GOOS == "darwin" {
		s.status.Lifecycle = w8runtime.StatusInstalledNotLoaded
	}
	return w8runtime.Result{}, nil
}
func (s *fakeService) Restart(context.Context) (w8runtime.Result, error) {
	s.calls = append(s.calls, "restart")
	if s.onRestart != nil {
		s.onRestart()
	}
	return w8runtime.Result{}, nil
}

type installFixture struct {
	installer Installer
	service   *fakeService
	events    []Event
	health    Health
	now       time.Time
	waits     []time.Duration
	t         *testing.T
}

func binaryFixture() []byte {
	if runtime.GOOS == "darwin" {
		b := make([]byte, 32)
		binary.LittleEndian.PutUint32(b, 0xfeedfacf)
		binary.LittleEndian.PutUint32(b[4:], 0x100000c)
		binary.LittleEndian.PutUint32(b[12:], 2)
		return b
	}
	b := make([]byte, 64)
	copy(b, []byte{0x7f, 'E', 'L', 'F', 2, 1, 1})
	binary.LittleEndian.PutUint16(b[16:], 2)
	binary.LittleEndian.PutUint16(b[18:], 62)
	binary.LittleEndian.PutUint32(b[20:], 1)
	binary.LittleEndian.PutUint16(b[52:], 64)
	return b
}
func newFixture(t *testing.T) *installFixture {
	t.Helper()
	home := t.TempDir()
	if err := os.Chmod(home, 0700); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(t.TempDir(), "source")
	if err := os.WriteFile(source, binaryFixture(), 0700); err != nil {
		t.Fatal(err)
	}
	f := &installFixture{service: &fakeService{status: w8runtime.StatusReport{Lifecycle: w8runtime.StatusNotInstalled}}, t: t, now: time.Unix(10000, 0)}
	if runtime.GOOS == "linux" {
		f.service.status.Enablement = w8runtime.EnablementDisabled
	}
	identity := Identity{"v0.0.0-dev", "dev"}
	f.installer = Installer{PathEnvironment: PathEnvironment{Shell: "/bin/zsh", GlobalZshenv: func(string) (bool, error) { return false, nil }}, Home: home, Source: source, UID: os.Geteuid(), Platform: runtime.GOOS + "/" + runtime.GOARCH, Candidate: identity, Service: f.service,
		PlatformAdmission: func(context.Context) error { return nil }, Admission: func(context.Context) error { return nil },
		Run: func(context.Context, string, []string) ([]byte, int, error) {
			return []byte(`{"schema_version":1,"version":"v0.0.0-dev","revision":"dev"}`), 0, nil
		},
		Probe: func(context.Context) Health {
			if f.service.status.Lifecycle == w8runtime.StatusInstalledLoadedRunning {
				if f.health.Valid {
					return f.health
				}
				return Health{Valid: true, Ready: true, Serving: true, Identity: identity}
			}
			return Health{Refused: true}
		},
		Wait: func(ctx context.Context, d time.Duration) error {
			f.waits = append(f.waits, d)
			f.now = f.now.Add(d)
			return ctx.Err()
		}, Now: func() time.Time { return f.now }, Emit: func(e Event) { f.events = append(f.events, e) },
	}
	return f
}
func (f *installFixture) target() string {
	return filepath.Join(f.installer.Home, ".local", "bin", "w8ro")
}
func (f *installFixture) installed(content []byte, mode os.FileMode) {
	f.t.Helper()
	if err := os.MkdirAll(filepath.Dir(f.target()), 0700); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(f.target(), content, mode); err != nil {
		f.t.Fatal(err)
	}
}
func (f *installFixture) run() error {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	return f.installer.Install(ctx)
}
func (f *installFixture) noStages() {
	f.t.Helper()
	names, _ := filepath.Glob(filepath.Join(filepath.Dir(f.target()), ".w8ro.stage.*"))
	if len(names) != 0 {
		f.t.Fatal("stages remain")
	}
}

func TestInstallDecisionTable(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"absent", "same", "invalid", "legacy", "older", "equal-different", "newer"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			want := ""
			if kind != "absent" {
				data := binaryFixture()
				if kind != "same" {
					data = append(data, 1)
				}
				f.installed(data, 0700)
			}
			f.installer.Run = func(_ context.Context, path string, args []string) ([]byte, int, error) {
				v := "v0.0.0-dev"
				rev := "dev"
				if filepath.Base(path) == "w8ro" {
					switch kind {
					case "invalid":
						return []byte("unrecognized"), 0, nil
					case "legacy":
						if len(args) == 2 {
							return nil, 2, nil
						}
						return []byte("w8ro v1.0.0\nrevision legacy\n"), 0, nil
					case "older":
						v = "v0.0.0-alpha"
					case "newer":
						v = "v1.0.0"
					}
				}
				return []byte(fmt.Sprintf(`{"schema_version":1,"version":%q,"revision":%q}`, v, rev)), 0, nil
			}
			switch kind {
			case "invalid":
				want = "installed_invalid"
			case "legacy", "older", "equal-different":
				want = ""
			case "newer":
				want = "newer_installed"
			}
			var before []byte
			if kind != "absent" {
				before, _ = os.ReadFile(f.target())
			}
			if got := ErrorCode(f.run()); got != want {
				t.Fatalf("code %s want %s", got, want)
			}
			f.noStages()
			after, _ := os.ReadFile(f.target())
			if want != "" {
				if !bytes.Equal(before, after) {
					t.Fatal("rejected target changed")
				}
				if len(f.service.calls) != 0 {
					t.Fatal("rejected candidate touched service")
				}
			} else {
				source, _ := os.ReadFile(f.installer.Source)
				if sha256.Sum256(after) != sha256.Sum256(source) {
					t.Fatal("published digest mismatch")
				}
				info, err := os.Stat(f.target())
				if err != nil || info.Mode().Perm() != 0700 {
					t.Fatal("invalid published mode")
				}
				if len(f.events) == 0 {
					t.Fatal("no progress events")
				}
			}
		})
	}
}

func TestInstallDifferentDigestDecidesByIdentityWithoutMetadataRepair(t *testing.T) {
	for _, kind := range []string{"older-0755", "newer-hardlink"} {
		t.Run(kind, func(t *testing.T) {
			f := newFixture(t)
			data := append(binaryFixture(), byte(1))
			f.installed(data, 0700)
			installedVersion, want := "v0.0.0-alpha", "installed_invalid"
			if kind == "older-0755" {
				if err := os.Chmod(f.target(), 0755); err != nil {
					t.Fatal(err)
				}
			} else {
				installedVersion, want = "v1.0.0", "newer_installed"
				if err := os.Link(f.target(), filepath.Join(f.installer.Home, "other-link")); err != nil {
					t.Fatal(err)
				}
			}
			before, err := os.Stat(f.target())
			if err != nil {
				t.Fatal(err)
			}
			f.installer.Run = func(_ context.Context, path string, _ []string) ([]byte, int, error) {
				identity := f.installer.Candidate
				if path == f.target() {
					identity = Identity{installedVersion, "sentinel"}
				}
				return []byte(fmt.Sprintf(`{"schema_version":1,"version":%q,"revision":%q}`, identity.Version, identity.Revision)), 0, nil
			}
			if got := ErrorCode(f.run()); got != want {
				t.Fatalf("decision %s want %s", got, want)
			}
			after, err := os.Stat(f.target())
			if err != nil {
				t.Fatal(err)
			}
			actual, err := os.ReadFile(f.target())
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(data, actual) || before.Mode() != after.Mode() || !os.SameFile(before, after) {
				t.Fatal("identity rejection changed bytes, mode or inode")
			}
			if len(f.service.calls) != 0 {
				t.Fatal("identity rejection reached service")
			}
			if kind == "newer-hardlink" {
				if len(f.events) != 1 || f.events[0] != (Event{Kind: "warning", Text: "v1.0.0 is already installed; nothing changed."}) {
					t.Fatalf("newer warning = %v", f.events)
				}
				other, err := os.Stat(filepath.Join(f.installer.Home, "other-link"))
				if err != nil || !os.SameFile(before, other) {
					t.Fatal("hard link changed")
				}
			}
			f.noStages()
		})
	}
}

func TestInstallPreflightProbeDeadlineDoesNotPublish(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"deadline", "canceled"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			probed := false
			f.installer.Probe = func(ctx context.Context) Health {
				probed = true
				if kind == "canceled" {
					cancel()
				}
				<-ctx.Done()
				return Health{}
			}
			want := "service_failed"
			if kind == "canceled" {
				want = "interrupted"
			}
			if got := ErrorCode(f.installer.Install(ctx)); got != want {
				t.Fatalf("preflight context %s want %s", got, want)
			}
			if !probed {
				t.Fatal("deadline expired before the probe")
			}
			if _, err := os.Stat(f.target()); !os.IsNotExist(err) {
				t.Fatalf("preflight failure published binary: %v", err)
			}
			if len(f.service.calls) != 1 || f.service.calls[0] != "status" {
				t.Fatalf("service mutation after preflight failure: %v", f.service.calls)
			}
			f.noStages()
		})
	}
}

func TestInstallAdmissionNoMutation(t *testing.T) {
	for _, kind := range []string{"root", "empty-home", "relative-home", "home-mode", "platform", "admission", "symlink-target"} {
		t.Run(kind, func(t *testing.T) {
			f := newFixture(t)
			original := f.installer.Home
			want := "permission_denied"
			switch kind {
			case "root":
				f.installer.UID = 0
				want = "root_refused"
			case "empty-home":
				f.installer.Home = ""
			case "relative-home":
				f.installer.Home = "relative"
			case "home-mode":
				if err := os.Chmod(original, 0777); err != nil {
					t.Fatal(err)
				}
			case "platform":
				f.installer.PlatformAdmission = func(context.Context) error { return fmt.Errorf("sentinel") }
				want = "unsupported_platform"
			case "admission":
				f.installer.Admission = func(context.Context) error { return fmt.Errorf("sentinel") }
				want = "candidate_invalid"
			case "symlink-target":
				f.installed([]byte("foreign"), 0700)
				if err := os.Remove(f.target()); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(f.installer.Source, f.target()); err != nil {
					t.Fatal(err)
				}
			}
			if got := ErrorCode(f.run()); got != want {
				t.Fatalf("%s want %s", got, want)
			}
			if len(f.service.calls) != 0 {
				t.Fatal("admission called runtime")
			}
			if kind != "admission" && kind != "symlink-target" {
				entries, err := os.ReadDir(original)
				if err != nil || len(entries) != 0 {
					t.Fatal("admission created files")
				}
			}
			if kind == "admission" {
				if _, err := os.Stat(f.target()); !os.IsNotExist(err) {
					t.Fatal("admission published target")
				}
				f.noStages()
			}
		})
	}
}

func TestInstallSameDigestMetadataRepair(t *testing.T) {
	for _, kind := range []string{"mode", "nlink", "unsafe-mode"} {
		t.Run(kind, func(t *testing.T) {
			f := newFixture(t)
			f.installed(binaryFixture(), 0700)
			before, _ := os.Stat(f.target())
			other := filepath.Join(f.installer.Home, "other")
			switch kind {
			case "mode":
				if err := os.Chmod(f.target(), 0600); err != nil {
					t.Fatal(err)
				}
			case "nlink":
				if err := os.Link(f.target(), other); err != nil {
					t.Fatal(err)
				}
			case "unsafe-mode":
				if err := os.Chmod(f.target(), 0777); err != nil {
					t.Fatal(err)
				}
			}
			err := f.run()
			if kind == "unsafe-mode" {
				if ErrorCode(err) != "permission_denied" {
					t.Fatal(err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			after, _ := os.Stat(f.target())
			if os.SameFile(before, after) || after.Mode().Perm() != 0700 {
				t.Fatal("metadata was repaired in place")
			}
			if kind == "nlink" {
				info, err := os.Stat(other)
				if err != nil || !os.SameFile(before, info) {
					t.Fatal("foreign link changed")
				}
			}
		})
	}
}

func TestInstallPreservesManualMaintenanceResidue(t *testing.T) {
	for _, test := range []struct {
		name                             string
		absent, different, linked, newer bool
		want, message                    string
	}{
		{name: "fresh", absent: true, message: "Installed binary to ~/.local/bin/w8ro"},
		{name: "same", message: "Binary already up to date at ~/.local/bin/w8ro"},
		{name: "replacement", different: true, message: "Replaced binary at ~/.local/bin/w8ro"},
		{name: "same-hardlink", linked: true, message: "Binary already up to date at ~/.local/bin/w8ro"},
		{name: "different-hardlink", different: true, linked: true, want: "installed_invalid"},
		{name: "newer-hardlink", different: true, linked: true, newer: true, want: "newer_installed", message: "v1.0.0 is already installed; nothing changed."},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newFixture(t)
			f.installer.PathEnvironment = PathEnvironment{}
			bin := filepath.Dir(f.target())
			if err := os.MkdirAll(bin, 0700); err != nil {
				t.Fatal(err)
			}
			if !test.absent {
				data := binaryFixture()
				if test.different {
					data = append(data, 1)
				}
				f.installed(data, 0700)
			}
			// Pre-existing locks are persistent; rejecting a candidate may still
			// create and remove a stage, changing only the bin directory's times.
			for name, data := range map[string]string{
				".w8ro.lock":                           "",
				".w8ro-maintenance.lock/foreign":       "SENTINEL_LOCK\n",
				".w8ro-maintenance.state":              "SENTINEL_OLD_STATE\n",
				".w8ro-maintenance.ABC123/candidate":   "SENTINEL_CANDIDATE\n",
				".w8ro-maintenance.ABC123/foreign":     "SENTINEL_TASK_FOREIGN\n",
				".w8ro-maintenance.state.tmp.SENTINEL": "SENTINEL_TEMP\n",
				".w8ro-maintenance.inspect.SENTINEL":   "SENTINEL_INSPECTION\n",
				"foreign-tool":                         "SENTINEL_FOREIGN_TOOL\n",
			} {
				path := filepath.Join(bin, name)
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Symlink("../foreign-tool", filepath.Join(bin, ".w8ro-maintenance.ABC123", "foreign-link")); err != nil {
				t.Fatal(err)
			}
			previous := filepath.Join(bin, ".w8ro-maintenance.ABC123", "previous")
			var old os.FileInfo
			if test.linked {
				if err := os.Link(f.target(), previous); err != nil {
					t.Fatal(err)
				}
				var err error
				old, err = os.Stat(previous)
				if err != nil {
					t.Fatal(err)
				}
			}
			f.installer.Run = func(_ context.Context, path string, _ []string) ([]byte, int, error) {
				identity := f.installer.Candidate
				if path == f.target() {
					identity = Identity{"v0.0.0-alpha", "SENTINEL_OLD"}
					if test.newer {
						identity.Version = "v1.0.0"
					}
				}
				return []byte(fmt.Sprintf(`{"schema_version":1,"version":%q,"revision":%q}`, identity.Version, identity.Revision)), 0, nil
			}
			snapshot := func() map[string]string {
				t.Helper()
				entries := map[string]string{}
				err := filepath.Walk(f.installer.Home, func(path string, info os.FileInfo, err error) error {
					if err != nil {
						return err
					}
					value := info.Mode().String()
					if info.Mode().IsRegular() {
						raw, readErr := os.ReadFile(path)
						if readErr != nil {
							return readErr
						}
						value += fmt.Sprintf("|%d|%d|%s", info.Size(), info.ModTime().UnixNano(), raw)
					} else if info.Mode()&os.ModeSymlink != 0 {
						target, readErr := os.Readlink(path)
						if readErr != nil {
							return readErr
						}
						value += "|" + target
					}
					entries[path] = value
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
				return entries
			}
			before := snapshot()
			if got := ErrorCode(f.run()); got != test.want {
				t.Fatalf("code=%q, want %q", got, test.want)
			}
			after := snapshot()
			for path, value := range before {
				if strings.HasPrefix(path, filepath.Join(bin, ".w8ro-maintenance.")) || path == filepath.Join(bin, "foreign-tool") {
					if after[path] != value {
						t.Fatalf("maintenance residue changed: %s", filepath.Base(path))
					}
				}
			}
			for path := range after {
				if strings.HasPrefix(path, filepath.Join(bin, ".w8ro-maintenance.")) {
					if _, exists := before[path]; !exists {
						t.Fatalf("unexpected maintenance residue: %s", filepath.Base(path))
					}
				}
			}
			if test.want != "" {
				if !reflect.DeepEqual(before, after) || len(f.service.calls) != 0 {
					t.Fatal("rejected install changed disk or used service")
				}
			} else {
				installed, err := os.ReadFile(f.target())
				if err != nil || !bytes.Equal(installed, binaryFixture()) {
					t.Fatal("installed bytes differ", err)
				}
			}
			if test.message != "" {
				found := false
				for _, event := range f.events {
					found = found || event.Text == test.message
				}
				if !found {
					t.Fatalf("missing outcome message %q", test.message)
				}
			}
			if test.linked {
				retained, err := os.Stat(previous)
				if err != nil || !os.SameFile(old, retained) || old.Mode() != retained.Mode() {
					t.Fatal("previous hard link changed", err)
				}
				installed, err := os.Stat(f.target())
				if err != nil || os.SameFile(old, installed) != (test.want != "") {
					t.Fatal("unexpected canonical inode", err)
				}
			}
			f.noStages()
		})
	}
}

func TestInstallRuntimeConvergence(t *testing.T) {
	for _, kind := range []string{"absent", "stopped", "running", "wrong-version", "wrong-after-restart", "foreign", "failure"} {
		t.Run(kind, func(t *testing.T) {
			f := newFixture(t)
			if kind != "absent" && kind != "foreign" {
				f.service.status.Lifecycle = w8runtime.StatusInstalledLoadedRunning
				f.service.status.Enablement = w8runtime.EnablementDisabled
			}
			if kind == "stopped" || kind == "failure" {
				f.service.status.Lifecycle = w8runtime.StatusInstalledLoadedNotRunning
			}
			if strings.HasPrefix(kind, "wrong") {
				f.health = Health{Valid: true, Ready: true, Serving: true, Identity: Identity{"v1.0.0", "old"}}
				if kind == "wrong-version" {
					f.service.onRestart = func() { f.health.Identity = f.installer.Candidate }
				}
			}
			if kind == "foreign" {
				f.installer.Probe = func(context.Context) Health { return Health{Valid: true} }
			}
			if kind == "failure" {
				f.service.fail = true
			}
			err := f.run()
			want := ""
			if kind == "foreign" {
				want = "foreign_gateway"
			}
			if kind == "failure" || kind == "wrong-after-restart" {
				want = "service_failed"
			}
			if ErrorCode(err) != want {
				t.Fatalf("%v want %s", err, want)
			}
			if kind == "foreign" {
				if _, err := os.Stat(f.target()); !os.IsNotExist(err) {
					t.Fatal("foreign published binary")
				}
			} else {
				if _, err := os.Stat(f.target()); err != nil {
					t.Fatal("service failure lost binary")
				}
			}
			calls := strings.Join(f.service.calls, ",")
			if strings.HasPrefix(kind, "wrong") && strings.Count(calls, "restart") != 1 {
				t.Fatalf("restart calls %s", calls)
			}
			if kind == "running" && strings.Contains(calls, "restart") {
				t.Fatal("healthy service restarted")
			}
			if kind == "stopped" && strings.Contains(calls, "install") {
				t.Fatal("existing disabled service reinstalled")
			}
			if err == nil && runtime.GOOS == "darwin" {
				if len(f.waits) != 1 || f.waits[0] < time.Second {
					t.Fatal("macOS stability window missing")
				}
			}
			if err == nil {
				wantText := "Background service running (http://127.0.0.1:8765)"
				if kind != "running" {
					wantText = "Started background service (http://127.0.0.1:8765)"
				}
				if len(f.events) == 0 || f.events[len(f.events)-1].Text != wantText {
					t.Fatalf("service lifecycle text: %v want %s", f.events, wantText)
				}
			}

			f.noStages()
		})
	}
}

func TestInstallBootstrapCleanup(t *testing.T) {
	f := newFixture(t)
	parent := filepath.Join(f.installer.Home, ".w8ro-install.active")
	if err := os.Mkdir(parent, 0700); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(parent, "w8ro")
	if err := os.WriteFile(source, binaryFixture(), 0700); err != nil {
		t.Fatal(err)
	}
	f.installer.Source = source
	f.installer.FromBootstrap = true
	old := filepath.Join(f.installer.Home, ".w8ro-install.old")
	young := filepath.Join(f.installer.Home, ".w8ro-install.young")
	foreign := filepath.Join(f.installer.Home, "w8ro-install.old")
	for _, path := range []string{old, young, foreign} {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{old, parent} {
		if err := os.Chtimes(path, f.now.Add(-2*time.Hour), f.now.Add(-2*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chtimes(young, f.now, f.now); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(f.installer.Home, ".local", "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, ".w8ro.stage.orphan"), []byte("SENTINEL_PARTIAL_STAGE"), 0600); err != nil {
		t.Fatal(err)
	}
	backup := filepath.Join(bin, "w8ro.bak-sentinel")
	if err := os.WriteFile(backup, []byte("SENTINEL_FOREIGN_BACKUP"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := f.run(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(source); !os.IsNotExist(err) {
		t.Fatal("bootstrap binary remained")
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatal("old bootstrap remained")
	}
	for _, path := range []string{parent, young, foreign} {
		if _, err := os.Stat(path); err != nil {
			t.Fatal("unowned namespace/active directory removed")
		}
	}
	if data, err := os.ReadFile(backup); err != nil || string(data) != "SENTINEL_FOREIGN_BACKUP" {
		t.Fatal("unrelated binary directory entry changed")
	}
	f.noStages()
}

func TestConcurrentInstallAndServiceStart(t *testing.T) {
	f := newFixture(t)
	lease, err := localfs.LockLifecycle(context.Background(), f.installer.Home)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	if ErrorCode(f.run()) != "busy" {
		t.Fatal("install did not contend with service lease")
	}
	if len(f.service.calls) != 0 {
		t.Fatal("busy install mutated service")
	}
}

func TestInstallLifecycleStateLockOrder(t *testing.T) {
	f := newFixture(t)
	stateDir := filepath.Join(f.installer.Home, "state-fixture")
	target, _ := localfs.NewEntryName("state.json")
	lock, _ := localfs.NewEntryName("mutation.lock")
	state, err := localfs.NewScopedEntry(stateDir, target, lock)
	if err != nil {
		t.Fatal(err)
	}
	f.installer.Admission = func(ctx context.Context) error {
		other, err := Acquire(ctx, f.installer.Home)
		if other != nil {
			_ = other.Close()
		}
		if ErrorCode(err) != "busy" {
			t.Fatal("state admission preceded lifecycle lease")
		}
		lease, err := state.TryLock(ctx)
		if err != nil {
			return err
		}
		return lease.Close()
	}
	if err := f.run(); err != nil {
		t.Fatal(err)
	}
	lease, err := state.TryLock(context.Background())
	if err != nil {
		t.Fatal("state lease escaped admission")
	}
	defer lease.Close()
}

func TestInstallRuntimeReadinessDecisions(t *testing.T) {
	for _, kind := range []string{"starting", "refused", "degraded", "malformed", "ready-not-serving", "deadline"} {
		t.Run(kind, func(t *testing.T) {
			f := newFixture(t)
			health := Health{Valid: true, Identity: f.installer.Candidate}
			switch kind {
			case "starting", "deadline":
				health.Starting = true
			case "refused":
				health = Health{Refused: true}
			case "malformed":
				health = Health{}
			case "ready-not-serving":
				health.Ready = true
			}
			f.installer.Probe = func(context.Context) Health {
				if f.service.status.Lifecycle != w8runtime.StatusInstalledLoadedRunning {
					return Health{Refused: true}
				}
				return health
			}
			f.installer.Wait = func(ctx context.Context, duration time.Duration) error {
				f.waits = append(f.waits, duration)
				if kind == "deadline" {
					return context.DeadlineExceeded
				}
				health = Health{Valid: true, Ready: true, Serving: true, Identity: f.installer.Candidate}
				return ctx.Err()
			}
			want := "service_failed"
			if kind == "starting" || kind == "refused" {
				want = ""
			}
			var err error
			if kind == "deadline" {
				parent, cancel := context.WithCancel(context.Background())
				defer cancel()
				deadline := &installDeadlineContext{Context: parent}
				f.installer.Wait = func(context.Context, time.Duration) error {
					deadline.expired.Store(true)
					cancel()
					return deadline.Err()
				}
				err = f.installer.Install(deadline)
			} else {
				err = f.run()
			}
			if got := ErrorCode(err); got != want {
				t.Fatalf("readiness %s: %s want %s", kind, got, want)
			}
			if (kind == "degraded" || kind == "malformed" || kind == "ready-not-serving") && len(f.waits) != 0 {
				t.Fatal("terminal health observation was retried")
			}
			f.noStages()
		})
	}
}

// installDeadlineContext lets the fake clock expire an operation after publish.
type installDeadlineContext struct {
	context.Context
	expired atomic.Bool
}

func (ctx *installDeadlineContext) Err() error {
	if ctx.expired.Load() {
		return context.DeadlineExceeded
	}
	return ctx.Context.Err()
}

// deadlineService observes contexts at the actual manager port; embedded
// methods still use the normal fixture's state transitions.
type deadlineService struct {
	Service
	observe func(context.Context)
}

func (s deadlineService) AdmitBinary(ctx context.Context) error {
	s.observe(ctx)
	return s.Service.AdmitBinary(ctx)
}
func (s deadlineService) Status(ctx context.Context) (w8runtime.StatusReport, error) {
	s.observe(ctx)
	return s.Service.Status(ctx)
}
func (s deadlineService) Install(ctx context.Context) (w8runtime.Result, error) {
	s.observe(ctx)
	return s.Service.Install(ctx)
}
func (s deadlineService) Start(ctx context.Context) (w8runtime.Result, error) {
	s.observe(ctx)
	return s.Service.Start(ctx)
}
func (s deadlineService) Restart(ctx context.Context) (w8runtime.Result, error) {
	s.observe(ctx)
	return s.Service.Restart(ctx)
}

func TestInstallOperationDeadlineIsNotRenewed(t *testing.T) {
	f := newFixture(t)
	parent, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	ctx := &installDeadlineContext{Context: parent}
	deadline, _ := ctx.Deadline()
	observations := 0
	observe := func(step context.Context) {
		observations++
		got, ok := step.Deadline()
		if !ok || !got.Equal(deadline) {
			t.Fatal("operation step renewed or dropped its deadline")
		}
		if step.Err() != nil {
			t.Fatal("new service work after operation expiry")
		}
	}
	f.installer.Service = deadlineService{Service: f.service, observe: observe}
	f.installer.Admission = func(step context.Context) error { observe(step); return nil }
	f.installer.Probe = func(step context.Context) Health {
		observe(step)
		if f.service.status.Lifecycle != w8runtime.StatusInstalledLoadedRunning {
			return Health{Refused: true}
		}
		return Health{Valid: true, Starting: true, Identity: f.installer.Candidate}
	}
	waits := 0
	f.installer.Wait = func(step context.Context, duration time.Duration) error {
		observe(step)
		if duration != 250*time.Millisecond {
			t.Fatalf("readiness interval %s", duration)
		}
		waits++
		if waits == 3 {
			ctx.expired.Store(true)
			return ctx.Err()
		}
		return nil
	}
	if code := ErrorCode(f.installer.Install(ctx)); code != "service_failed" {
		t.Fatalf("deadline result %s", code)
	}
	if observations < 8 || waits != 3 {
		t.Fatalf("insufficient deadline observations: %d/%d", observations, waits)
	}
	if _, err := os.Stat(f.target()); err != nil {
		t.Fatal("deadline removed published binary")
	}
	if strings.Contains(strings.Join(f.service.calls, ","), "restart") {
		t.Fatal("deadline restarted runtime")
	}
	f.noStages()
}

func TestInstallAdmissionCauseProjectionAndOperationPriority(t *testing.T) {
	for _, kind := range []string{"known", "unknown", "collision", "child-cancel", "child-deadline", "operation-cancel", "operation-deadline"} {
		t.Run(kind, func(t *testing.T) {
			f := newFixture(t)
			ctx := &admissionTestContext{Context: context.Background()}
			private := errors.New("SENTINEL_PRIVATE")
			cause := error(&Error{Code: "unsupported_state", Cause: private})
			want := "unsupported_state"
			switch kind {
			case "unknown":
				cause, want = &Error{Code: "SENTINEL_UNKNOWN", Cause: context.Canceled}, "candidate_invalid"
			case "collision":
				cause, want = errors.New("unsupported_state"), "candidate_invalid"
			case "child-cancel":
				cause, want = context.Canceled, "candidate_invalid"
			case "child-deadline", "operation-deadline":
				cause, want = context.DeadlineExceeded, "runtime_uncertain"
			case "operation-cancel":
				want = "interrupted"
			}
			f.installer.Admission = func(context.Context) error {
				if kind == "operation-cancel" {
					child, cancel := context.WithCancel(context.Background())
					cancel()
					ctx.Context = child
				}
				if kind == "operation-deadline" {
					child, cancel := context.WithDeadline(context.Background(), time.Unix(0, 0))
					defer cancel()
					ctx.Context = child
				}
				return cause
			}
			err := f.installer.Install(ctx)
			if ErrorCode(err) != want {
				t.Fatalf("code=%q want=%q", ErrorCode(err), want)
			}
			if kind != "operation-cancel" {
				if !errors.Is(err, cause) {
					t.Fatal("admission lost cause")
				}
				if _, ok := InstallAdmissionCode(err); !ok {
					t.Fatal("missing admission boundary")
				}
			}
			if kind == "known" {
				var typed *Error
				if !errors.Is(err, private) || !errors.As(err, &typed) || typed.Code != "unsupported_state" {
					t.Fatal("typed cause lost")
				}
			}
			if len(f.service.calls) != 0 {
				t.Fatal("admission reached service", f.service.calls)
			}
			if _, statErr := os.Lstat(f.target()); !os.IsNotExist(statErr) {
				t.Fatal("admission published", statErr)
			}
		})
	}
	for _, cause := range []error{context.Canceled, &Error{Code: "service_failed", Cause: context.Canceled}, &Error{Code: "permission_denied", Cause: os.ErrPermission}} {
		want := "interrupted"
		if errors.Is(cause, os.ErrPermission) {
			want = "permission_denied"
		}
		if ErrorCode(cause) != want {
			t.Fatal("non-admission priority changed")
		}
		if _, ok := InstallAdmissionCode(cause); ok {
			t.Fatal("non-admission became admission")
		}
	}
}

type admissionTestContext struct{ context.Context }

func TestAdmitInstallSourceResolvedCanonicalHome(t *testing.T) {
	rawHome := t.TempDir()
	resolvedHome, err := filepath.EvalSymlinks(rawHome)
	if err != nil {
		t.Fatal(err)
	}
	bootDir := filepath.Join(resolvedHome, ".w8ro-install.canonical")
	if err := os.Mkdir(bootDir, 0o700); err != nil {
		t.Fatal(err)
	}
	sourcePath := filepath.Join(bootDir, "w8ro")
	if err := os.WriteFile(sourcePath, binaryFixture(), 0o700); err != nil {
		t.Fatal(err)
	}
	sourceFile, err := os.Open(sourcePath)
	if err != nil {
		t.Fatal(err)
	}
	defer sourceFile.Close()
	installer := &Installer{
		Home:          rawHome,
		Source:        sourcePath,
		FromBootstrap: true,
	}
	bootstrap, err := installer.admitInstallSource(context.Background(), sourceFile)
	if err != nil || bootstrap != ".w8ro-install.canonical" {
		t.Fatalf("admitInstallSource(rawHome=%q, resolvedSource=%q) = %q, %v", rawHome, sourcePath, bootstrap, err)
	}
}
