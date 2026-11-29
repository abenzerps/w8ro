package update

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/lifecycle"
	w8runtime "github.com/abenzerps/w8ro/internal/runtime"
)

type rollbackService struct {
	status w8runtime.StatusReport
	calls  []string
	onStop func()
}

func (s *rollbackService) AdmitBinary(context.Context) error {
	s.calls = append(s.calls, "admit")
	return nil
}
func (s *rollbackService) Status(context.Context) (w8runtime.StatusReport, error) {
	return s.status, nil
}
func (s *rollbackService) Install(context.Context) (w8runtime.Result, error) {
	panic("rollback installed service")
}
func (s *rollbackService) Start(context.Context) (w8runtime.Result, error) {
	s.calls = append(s.calls, "start")
	s.status.Lifecycle = w8runtime.StatusInstalledLoadedRunning
	return w8runtime.Result{}, nil
}
func (s *rollbackService) Stop(context.Context) (w8runtime.Result, error) {
	s.calls = append(s.calls, "stop")
	s.status.Lifecycle = w8runtime.StatusInstalledLoadedNotRunning
	if runtime.GOOS == "darwin" {
		s.status.Lifecycle = w8runtime.StatusInstalledNotLoaded
	}
	if s.onStop != nil {
		s.onStop()
	}
	return w8runtime.Result{}, nil
}
func (s *rollbackService) Restart(ctx context.Context) (w8runtime.Result, error) { return s.Start(ctx) }

type rollbackFixture struct {
	u           Updater
	s           *rollbackService
	b, c        []byte
	events      []lifecycle.Event
	legacy, bad bool
	now         time.Time
}

func rollbackBytes(mark byte) []byte {
	raw := make([]byte, 64)
	if runtime.GOOS == "darwin" {
		binary.LittleEndian.PutUint32(raw, 0xfeedfacf)
		binary.LittleEndian.PutUint32(raw[4:], 0x100000c)
		binary.LittleEndian.PutUint32(raw[12:], 2)
	} else {
		copy(raw, []byte{0x7f, 'E', 'L', 'F', 2, 1, 1})
		binary.LittleEndian.PutUint16(raw[16:], 2)
		binary.LittleEndian.PutUint16(raw[18:], 62)
		binary.LittleEndian.PutUint32(raw[20:], 1)
		binary.LittleEndian.PutUint16(raw[52:], 64)
	}
	return append(raw, mark)
}
func newRollbackFixture(t *testing.T) *rollbackFixture {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	os.Chmod(home, 0700)
	f := &rollbackFixture{b: rollbackBytes('B'), c: rollbackBytes('C'), now: time.Now()}
	os.MkdirAll(filepath.Join(home, ".local/bin"), 0700)
	os.WriteFile(filepath.Join(home, ".local/bin/w8ro"), f.c, 0700)
	os.WriteFile(filepath.Join(home, ".local/bin/.w8ro.previous"), f.b, 0600)
	f.s = &rollbackService{status: w8runtime.StatusReport{Lifecycle: w8runtime.StatusInstalledLoadedRunning}}
	if runtime.GOOS == "linux" {
		f.s.status.Enablement = w8runtime.EnablementDisabled
	}
	f.u = Updater{Home: home, Version: "v1.4.2", UID: os.Geteuid(), Platform: runtime.GOOS + "/" + runtime.GOARCH, Now: func() time.Time { return f.now }, PlatformAdmission: func(context.Context) error { return nil }, Admission: func(context.Context) error { return nil }, Do: func(*http.Request) (*http.Response, error) { t.Fatal("rollback used network"); return nil, nil }}
	f.u.Run = func(_ context.Context, path string, args []string) ([]byte, int, error) {
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, 0, err
		}
		id := f.identity(raw)
		if f.legacy && bytes.Equal(raw, f.b) {
			if len(args) == 2 {
				return nil, 2, nil
			}
			return []byte("w8ro " + id.Version + "\nrevision " + id.Revision + "\n"), 0, nil
		}
		return []byte(fmt.Sprintf(`{"schema_version":1,"version":%q,"revision":%q}`, id.Version, id.Revision)), 0, nil
	}
	f.u.Engine = lifecycle.Replacement{Service: f.s, Now: func() time.Time { return f.now }, Wait: func(ctx context.Context, d time.Duration) error { f.now = f.now.Add(d); return ctx.Err() }, Probe: func(context.Context) lifecycle.Health {
		if f.s.status.Lifecycle != w8runtime.StatusInstalledLoadedRunning {
			return lifecycle.Health{Refused: true}
		}
		raw, _ := os.ReadFile(f.path("w8ro"))
		id := f.identity(raw)
		if f.bad && bytes.Equal(raw, f.b) {
			id.Revision = "wrong"
		}
		return lifecycle.Health{Valid: true, Ready: true, Serving: true, Identity: id}
	}, Load: func(context.Context) (w8runtime.StatusReport, error) {
		f.s.status.Lifecycle = w8runtime.StatusInstalledLoadedNotRunning
		return f.s.status, nil
	}}
	f.u.Emit = func(e lifecycle.Event) { f.events = append(f.events, e) }
	return f
}
func (f *rollbackFixture) path(name string) string {
	return filepath.Join(f.u.Home, ".local/bin", name)
}
func (f *rollbackFixture) identity(raw []byte) lifecycle.Identity {
	if bytes.Equal(raw, f.b) {
		return lifecycle.Identity{Version: "v1.4.0", Revision: "B"}
	}
	return lifecycle.Identity{Version: "v1.4.2", Revision: "C"}
}
func (f *rollbackFixture) assert(t *testing.T, w, p []byte) {
	t.Helper()
	for name, want := range map[string][]byte{"w8ro": w, ".w8ro.previous": p} {
		got, e := os.ReadFile(f.path(name))
		if e != nil || !bytes.Equal(got, want) {
			t.Fatalf("%s drift: %v", name, e)
		}
	}
	entries, _ := os.ReadDir(filepath.Dir(f.path("w8ro")))
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".w8ro.stage.") || e.Name() == ".w8ro.txn" || e.Name() == ".w8ro.previous.new" {
			t.Fatal("transaction residue", e.Name())
		}
	}
}

func TestUpdatePreservesManualMaintenanceResidue(t *testing.T) {
	for _, test := range []struct {
		action, target, want string
	}{
		{"update", "single", "channel_unavailable"},
		{"check", "single", "channel_unavailable"},
		{"rollback", "single", ""},
		{"update", "linked", "installed_invalid"},
		{"check", "linked", "installed_invalid"},
		{"rollback", "linked", "installed_invalid"},
		{"update", "missing", "not_installed"},
		{"check", "missing", "not_installed"},
		{"rollback", "missing", "not_installed"},
		{"update", "development", ""},
		{"check", "development", ""},
		{"rollback", "development", ""},
	} {
		t.Run(test.action+"-"+test.target, func(t *testing.T) {
			f := newRollbackFixture(t)
			for name, data := range map[string]string{
				".w8ro-maintenance.lock/foreign":       "SENTINEL_LOCK\n",
				".w8ro-maintenance.state":              "SENTINEL_OLD_STATE\n",
				".w8ro-maintenance.ABC123/candidate":   "SENTINEL_CANDIDATE\n",
				".w8ro-maintenance.ABC123/foreign":     "SENTINEL_TASK_FOREIGN\n",
				".w8ro-maintenance.state.tmp.SENTINEL": "SENTINEL_TEMP\n",
				".w8ro-maintenance.inspect.SENTINEL":   "SENTINEL_INSPECTION\n",
				"foreign-tool":                         "SENTINEL_FOREIGN_TOOL\n",
			} {
				path := f.path(name)
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Symlink("../foreign-tool", f.path(".w8ro-maintenance.ABC123/foreign-link")); err != nil {
				t.Fatal(err)
			}
			previous := f.path(".w8ro-maintenance.ABC123/previous")
			switch test.target {
			case "linked":
				if err := os.Link(f.path("w8ro"), previous); err != nil {
					t.Fatal(err)
				}
			case "missing":
				if err := os.Remove(f.path("w8ro")); err != nil {
					t.Fatal(err)
				}
			case "development":
				f.u.Version = "v0.0.0-dev"
			}
			requests, identities, probes := 0, 0, 0
			f.u.Do = func(*http.Request) (*http.Response, error) {
				requests++
				return nil, fmt.Errorf("SENTINEL_OFFLINE")
			}
			run, probe := f.u.Run, f.u.Engine.Probe
			f.u.Run = func(ctx context.Context, path string, args []string) ([]byte, int, error) {
				identities++
				return run(ctx, path, args)
			}
			f.u.Engine.Probe = func(ctx context.Context) lifecycle.Health {
				probes++
				return probe(ctx)
			}
			if test.action == "check" || test.target != "single" {
				f.u.Admission = func(context.Context) error {
					t.Fatal("read-only or rejected operation reached admission")
					return nil
				}
			}
			before := pendingDisk(t, f.u.Home)
			var err error
			if test.action == "rollback" {
				err = f.u.Rollback(context.Background())
			} else {
				err = f.u.Update(context.Background(), test.action == "check")
			}
			if got := ErrorCode(err); got != test.want {
				t.Fatalf("code=%q, want %q", got, test.want)
			}
			after := pendingDisk(t, f.u.Home)
			for path, value := range before {
				if strings.HasPrefix(path, ".local/bin/.w8ro-maintenance.") || path == ".local/bin/foreign-tool" {
					if current, exists := after[path]; !exists || current != value {
						t.Fatalf("maintenance residue changed: %s", path)
					}
				}
			}
			for path := range after {
				if strings.HasPrefix(path, ".local/bin/.w8ro-maintenance.") {
					if _, exists := before[path]; !exists {
						t.Fatalf("unexpected maintenance residue: %s", path)
					}
				}
			}
			if test.action == "check" || test.target != "single" {
				if !reflect.DeepEqual(before, after) || len(f.s.calls) != 0 || probes != 0 {
					t.Fatal("read-only or rejected operation changed disk or used service")
				}
			}
			wantRequests := 0
			if test.target == "single" && test.action != "rollback" {
				wantRequests = 1
			}
			if requests != wantRequests || (test.target != "single" && identities != 0) {
				t.Fatalf("requests=%d, identities=%d", requests, identities)
			}
			if test.action == "rollback" && test.target == "single" {
				f.assert(t, f.b, f.c)
			}
		})
	}
}

func TestRollbackLocalOnlyAndToggle(t *testing.T) {
	for _, kind := range []string{"absent", "corrupt", "unsafe"} {
		t.Run(kind, func(t *testing.T) {
			f := newRollbackFixture(t)
			root := filepath.Join(f.u.Home, ".w8ro")
			var infos []os.FileInfo
			if kind != "absent" {
				os.Mkdir(root, 0700)
				for _, channel := range []string{"stable", "rc"} {
					p := filepath.Join(root, "product-channel-"+channel+".json")
					os.WriteFile(p, []byte("CORRUPT FLOOR SENTINEL"), 0600)
					if kind == "unsafe" {
						os.Chmod(p, 0666)
					}
					info, _ := os.Stat(p)
					infos = append(infos, info)
				}
			}
			for _, pair := range [][2][]byte{{f.b, f.c}, {f.c, f.b}} {
				if err := f.u.Rollback(context.Background()); err != nil {
					t.Fatal(err)
				}
				f.assert(t, pair[0], pair[1])
			}
			if kind == "absent" {
				if _, err := os.Lstat(root); !os.IsNotExist(err) {
					t.Fatal("created state root")
				}
			} else {
				for i, ch := range []string{"stable", "rc"} {
					p := filepath.Join(root, "product-channel-"+ch+".json")
					info, _ := os.Stat(p)
					raw, _ := os.ReadFile(p)
					if !os.SameFile(infos[i], info) || info.Mode() != infos[i].Mode() || !info.ModTime().Equal(infos[i].ModTime()) || string(raw) != "CORRUPT FLOOR SENTINEL" {
						t.Fatal("floor changed")
					}
				}
				entries, _ := os.ReadDir(root)
				if len(entries) != 2 {
					t.Fatal("state mutation")
				}
			}
		})
	}
}
func TestRollbackRefusalsAfterCleanup(t *testing.T) {
	for _, kind := range []string{"absent", "identical", "legacy", "cleanup-identical", "cleanup-legacy", "cleanup-modern"} {
		t.Run(kind, func(t *testing.T) {
			f := newRollbackFixture(t)
			want := "nothing_to_rollback"
			switch kind {
			case "absent":
				os.Remove(f.path(".w8ro.previous"))
			case "identical":
				os.WriteFile(f.path(".w8ro.previous"), f.c, 0600)
			case "legacy":
				f.legacy = true
				want = "rollback_legacy"
			case "cleanup-identical":
				os.WriteFile(f.path(".w8ro.previous"), f.c, 0600)
				os.WriteFile(f.path(".w8ro.previous.new"), f.c, 0600)
			case "cleanup-legacy":
				f.legacy = true
				os.WriteFile(f.path(".w8ro.previous"), f.c, 0600)
				os.WriteFile(f.path(".w8ro.previous.new"), f.b, 0600)
				want = "rollback_legacy"
			case "cleanup-modern":
				os.Remove(f.path(".w8ro.previous"))
				os.WriteFile(f.path(".w8ro.previous.new"), f.b, 0600)
				want = ""
			}
			got := ErrorCode(f.u.Rollback(context.Background()))
			if got != want {
				t.Fatalf("%s want %s", got, want)
			}
			if want != "" {
				raw, _ := os.ReadFile(f.path("w8ro"))
				if !bytes.Equal(raw, f.c) || len(f.s.calls) != 0 {
					t.Fatal("refusal mutated executable/service")
				}
			} else {
				f.assert(t, f.b, f.c)
			}
			if _, err := os.Lstat(f.path(".w8ro.previous.new")); !os.IsNotExist(err) {
				t.Fatal("cleanup order")
			}
		})
	}
}
func TestRollbackAutomaticRecoveryAndSignals(t *testing.T) {
	for _, kind := range []string{"health", "before", "deferred"} {
		t.Run(kind, func(t *testing.T) {
			f := newRollbackFixture(t)
			ctx, guard := lifecycle.NewSignalContext(context.Background())
			defer guard.Cancel()
			switch kind {
			case "health":
				f.bad = true
			case "before":
				f.u.Admission = func(context.Context) error { guard.Receive(); return ctx.Err() }
			case "deferred":
				f.s.onStop = func() {
					if guard.Receive() {
						t.Error("handler released in critical window")
					}
				}
			}
			err := f.u.Rollback(ctx)
			if kind == "health" {
				if ErrorCode(err) != "rolled_back" {
					t.Fatal(err)
				}
				f.assert(t, f.c, f.b)
			} else if kind == "before" {
				if ErrorCode(err) != "interrupted" {
					t.Fatal(err)
				}
				f.assert(t, f.c, f.b)
				if len(f.s.calls) != 0 {
					t.Fatal(f.s.calls)
				}
			} else {
				if err != nil || ctx.Err() != context.Canceled {
					t.Fatal(err, ctx.Err())
				}
				f.assert(t, f.b, f.c)
			}
		})
	}
}
func TestRollbackServiceTargets(t *testing.T) {
	for _, prior := range []w8runtime.LifecycleStatus{w8runtime.StatusNotInstalled, w8runtime.StatusInstalledNotLoaded, w8runtime.StatusInstalledLoadedNotRunning, w8runtime.StatusInstalledLoadedRunning} {
		t.Run(string(prior), func(t *testing.T) {
			f := newRollbackFixture(t)
			f.s.status.Lifecycle = prior
			enablement := f.s.status.Enablement
			if err := f.u.Rollback(context.Background()); err != nil {
				t.Fatal(err)
			}
			if f.s.status.Enablement != enablement {
				t.Fatal("enablement changed")
			}
			if prior == w8runtime.StatusInstalledLoadedRunning && f.s.status.Lifecycle != prior {
				t.Fatal("running lost")
			}
			for _, e := range f.events {
				if prior != w8runtime.StatusInstalledLoadedRunning && strings.HasPrefix(e.Text, "Health check passed") {
					t.Fatal("invented health")
				}
			}
			f.assert(t, f.b, f.c)
		})
	}
}
func TestRollbackAdmission(t *testing.T) {
	f := newRollbackFixture(t)
	os.Remove(f.path("w8ro"))
	if ErrorCode(f.u.Rollback(context.Background())) != "not_installed" {
		t.Fatal("missing canonical")
	}
	if _, e := os.Stat(f.path(".w8ro.lock")); !os.IsNotExist(e) {
		t.Fatal("created lock")
	}
	u := Updater{Version: "v0.0.0-dev", Home: "invalid", UID: 0}
	if err := u.Rollback(context.Background()); err != nil {
		t.Fatal(err)
	}
}
func TestRollbackPendingCommit(t *testing.T) {
	f := newRollbackFixture(t)
	// An interrupted B -> C commit must finalize previous=B before choosing it.
	os.Remove(f.path(".w8ro.previous"))
	os.WriteFile(f.path(".w8ro.previous.new"), f.b, 0600)
	record := fmt.Sprintf("{\"schema\":1,\"prior\":{\"lifecycle\":%q,\"enablement\":%q},\"from\":{\"sha256\":\"%x\",\"version\":\"v1.4.0\",\"revision\":\"B\",\"legacy\":false},\"to\":{\"sha256\":\"%x\",\"version\":\"v1.4.2\",\"revision\":\"C\"},\"stage\":\".w8ro.stage.00000000000000000000000000000000\",\"started_at\":%q}\n", f.s.status.Lifecycle, f.s.status.Enablement, sha256.Sum256(f.b), sha256.Sum256(f.c), f.now.UTC().Format(time.RFC3339Nano))
	os.WriteFile(f.path(".w8ro.txn"), []byte(record), 0600)
	if err := f.u.Rollback(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.assert(t, f.b, f.c)
}

func TestRollbackTitleUsesInstalledIdentity(t *testing.T) {
	f := newRollbackFixture(t)
	f.u.Version = "v1.0.0"
	os.Remove(f.path(".w8ro.previous"))
	var from, to string
	f.u.Versions = func(a, b string) { from, to = a, b }
	if ErrorCode(f.u.Rollback(context.Background())) != "nothing_to_rollback" || from != "v1.4.2" || to != "" {
		t.Fatal("title used caller version", from, to)
	}
}

func TestRollbackUnsafeSourceDoesNotMutate(t *testing.T) {
	for _, kind := range []string{"mode", "symlink", "hardlink"} {
		t.Run(kind, func(t *testing.T) {
			f := newRollbackFixture(t)
			switch kind {
			case "mode":
				os.Chmod(f.path(".w8ro.previous"), 0700)
			case "symlink":
				os.Rename(f.path(".w8ro.previous"), f.path("source"))
				os.Symlink("source", f.path(".w8ro.previous"))
			case "hardlink":
				os.Link(f.path(".w8ro.previous"), f.path("source"))
			}
			if err := f.u.Rollback(context.Background()); ErrorCode(err) != "permission_denied" {
				t.Fatal("unsafe previous admitted", err)
			}
			if len(f.s.calls) != 0 {
				t.Fatal("unsafe previous changed service", f.s.calls)
			}
			f.assert(t, f.c, f.b)
		})
	}
}

func TestRollbackInterruptedRollbackRecoveryDoesNotReverse(t *testing.T) {
	f := newRollbackFixture(t)
	// Simulate crash after Publish during v1.4.2 (C) -> v1.4.0 (B) rollback:
	// installed is now B, .w8ro.previous is still B, .w8ro.previous.new is C, .w8ro.txn is C -> B.
	os.WriteFile(f.path("w8ro"), f.b, 0700)
	os.WriteFile(f.path(".w8ro.previous"), f.b, 0600)
	os.WriteFile(f.path(".w8ro.previous.new"), f.c, 0600)
	record := fmt.Sprintf("{\"schema\":1,\"prior\":{\"lifecycle\":%q,\"enablement\":%q},\"from\":{\"sha256\":\"%x\",\"version\":\"v1.4.2\",\"revision\":\"C\",\"legacy\":false},\"to\":{\"sha256\":\"%x\",\"version\":\"v1.4.0\",\"revision\":\"B\"},\"stage\":\".w8ro.stage.00000000000000000000000000000000\",\"started_at\":%q}\n", f.s.status.Lifecycle, f.s.status.Enablement, sha256.Sum256(f.c), sha256.Sum256(f.b), f.now.UTC().Format(time.RFC3339Nano))
	os.WriteFile(f.path(".w8ro.txn"), []byte(record), 0600)
	var from, to string
	f.u.Versions = func(a, b string) { from, to = a, b }
	if err := f.u.Rollback(context.Background()); err != nil {
		t.Fatalf("Rollback() recovery = %v", err)
	}
	f.assert(t, f.b, f.c)
	if from != "v1.4.0" || to != "" {
		t.Fatalf("Versions = (%q, %q); want (v1.4.0, \"\")", from, to)
	}
	sawNext := false
	for _, ev := range f.events {
		if ev.Kind == "next" && ev.Text == "nothing to do." {
			sawNext = true
		}
	}
	if !sawNext {
		t.Fatalf("missing nothing to do event: %+v", f.events)
	}
}

func TestRollbackInterruptedForwardUpdateAfterPriorRollbackStillRollsBack(t *testing.T) {
	f := newRollbackFixture(t)
	// Simulate state after prior B (v1.4.2) -> A (v1.4.0) rollback (.w8ro.previous == C/v1.4.2),
	// followed by an interrupted forward update A (v1.4.0) -> B (v1.4.2) after Publish and before commit:
	// installed is now C (v1.4.2), .w8ro.previous is still C (v1.4.2), .w8ro.previous.new is B (v1.4.0),
	// .w8ro.txn is B (v1.4.0) -> C (v1.4.2).
	os.WriteFile(f.path("w8ro"), f.c, 0700)
	os.WriteFile(f.path(".w8ro.previous"), f.c, 0600)
	os.WriteFile(f.path(".w8ro.previous.new"), f.b, 0600)
	record := fmt.Sprintf("{\"schema\":1,\"prior\":{\"lifecycle\":%q,\"enablement\":%q},\"from\":{\"sha256\":\"%x\",\"version\":\"v1.4.0\",\"revision\":\"B\",\"legacy\":false},\"to\":{\"sha256\":\"%x\",\"version\":\"v1.4.2\",\"revision\":\"C\"},\"stage\":\".w8ro.stage.00000000000000000000000000000000\",\"started_at\":%q}\n", f.s.status.Lifecycle, f.s.status.Enablement, sha256.Sum256(f.b), sha256.Sum256(f.c), f.now.UTC().Format(time.RFC3339Nano))
	os.WriteFile(f.path(".w8ro.txn"), []byte(record), 0600)

	if err := f.u.Rollback(context.Background()); err != nil {
		t.Fatalf("Rollback() after interrupted forward update = %v", err)
	}
	// Recover finishes forward update (C installed, B becomes .w8ro.previous),
	// then Rollback proceeds to roll back C (v1.4.2) -> B (v1.4.0).
	f.assert(t, f.b, f.c)
}

func TestRollbackAfterCommitUnlinkOrphanedCommit(t *testing.T) {
	t.Run("interrupted rollback after RemoveTransaction keeps target and exits nothing to do", func(t *testing.T) {
		f := newRollbackFixture(t)
		// Interrupted C (v1.4.2) -> B (v1.4.0) rollback after RemoveTransaction and before FinishPrevious:
		// .w8ro.txn is absent, installed is B, .w8ro.previous is still B, .w8ro.previous.new is C.
		os.WriteFile(f.path("w8ro"), f.b, 0700)
		os.WriteFile(f.path(".w8ro.previous"), f.b, 0600)
		os.WriteFile(f.path(".w8ro.previous.new"), f.c, 0600)
		var from, to string
		f.u.Versions = func(a, b string) { from, to = a, b }

		if err := f.u.Rollback(context.Background()); err != nil {
			t.Fatalf("Rollback() orphaned rollback commit = %v", err)
		}
		f.assert(t, f.b, f.c)
		if from != "v1.4.0" || to != "" {
			t.Fatalf("Versions = (%q, %q); want (v1.4.0, \"\")", from, to)
		}
		sawNext := false
		for _, ev := range f.events {
			if ev.Kind == "next" && ev.Text == "nothing to do." {
				sawNext = true
			}
		}
		if !sawNext {
			t.Fatalf("missing nothing to do event: %+v", f.events)
		}
	})

	t.Run("interrupted forward update after RemoveTransaction after prior rollback still rolls back", func(t *testing.T) {
		f := newRollbackFixture(t)
		// Prior rollback left .w8ro.previous == C; then forward B -> C committed RemoveTransaction
		// before FinishPrevious: .w8ro.txn absent, installed is C (v1.4.2), .w8ro.previous is C, .w8ro.previous.new is B (v1.4.0).
		os.WriteFile(f.path("w8ro"), f.c, 0700)
		os.WriteFile(f.path(".w8ro.previous"), f.c, 0600)
		os.WriteFile(f.path(".w8ro.previous.new"), f.b, 0600)

		if err := f.u.Rollback(context.Background()); err != nil {
			t.Fatalf("Rollback() orphaned forward commit = %v", err)
		}
		// Cleanup promotes B to .w8ro.previous, then Rollback detects installed (v1.4.2) > candidate (v1.4.0) and rolls back to B.
		f.assert(t, f.b, f.c)
	})
}

func TestRollbackRestoredEmitOrderAndNoPrematureSuccess(t *testing.T) {
	t.Run("admission failure emits no restored line", func(t *testing.T) {
		f := newRollbackFixture(t)
		f.u.Admission = func(context.Context) error {
			return &lifecycle.Error{Code: "unsupported_state"}
		}
		err := f.u.Rollback(context.Background())
		if ErrorCode(err) != "unsupported_state" {
			t.Fatalf("ErrorCode = %q; want unsupported_state", ErrorCode(err))
		}
		for _, ev := range f.events {
			if strings.Contains(ev.Text, "Restored ") {
				t.Fatalf("premature Restored event emitted on failure: %+v", f.events)
			}
		}
	})

	t.Run("success emits Restored immediately before Replaced binary and does not duplicate", func(t *testing.T) {
		f := newRollbackFixture(t)
		if err := f.u.Rollback(context.Background()); err != nil {
			t.Fatalf("first Rollback = %v", err)
		}
		restoredIdx, replacedIdx, restoredCount := -1, -1, 0
		for i, ev := range f.events {
			if ev.Kind == "done" && ev.Text == "Restored v1.4.0 from the previous copy" {
				restoredIdx = i
				restoredCount++
			}
			if ev.Kind == "done" && ev.Text == "Replaced binary at ~/.local/bin/w8ro" {
				replacedIdx = i
			}
		}
		if restoredCount != 1 || restoredIdx < 0 || replacedIdx != restoredIdx+1 {
			t.Fatalf("unexpected event order: restored=%d replaced=%d count=%d events=%+v", restoredIdx, replacedIdx, restoredCount, f.events)
		}
		f.events = nil
		if err := f.u.Rollback(context.Background()); err != nil {
			t.Fatalf("second Rollback = %v", err)
		}
		secondRestored := 0
		for _, ev := range f.events {
			if strings.HasPrefix(ev.Text, "Restored ") {
				secondRestored++
			}
		}
		if secondRestored != 1 {
			t.Fatalf("second Rollback restored count = %d; want 1 (%+v)", secondRestored, f.events)
		}
	})

	t.Run("chains pre-existing OnCommitted without mutating updater.Engine and does not emit on rolled_back", func(t *testing.T) {
		f := newRollbackFixture(t)
		var order []string
		baseCalls := 0
		f.u.Engine.OnCommitted = func() {
			baseCalls++
			order = append(order, "base_on_committed")
		}
		baseEmit := f.u.Emit
		f.u.Emit = func(ev lifecycle.Event) {
			if baseEmit != nil {
				baseEmit(ev)
			}
			if ev.Kind == "done" && (strings.HasPrefix(ev.Text, "Restored ") || ev.Text == "Replaced binary at ~/.local/bin/w8ro") {
				order = append(order, ev.Text)
			}
		}
		if err := f.u.Rollback(context.Background()); err != nil {
			t.Fatalf("first Rollback = %v", err)
		}
		want := []string{
			"Restored v1.4.0 from the previous copy",
			"base_on_committed",
			"Replaced binary at ~/.local/bin/w8ro",
		}
		if !reflect.DeepEqual(order, want) || baseCalls != 1 {
			t.Fatalf("order = %v baseCalls = %d; want %v, 1", order, baseCalls, want)
		}

		order = nil
		if err := f.u.Rollback(context.Background()); err != nil {
			t.Fatalf("second Rollback = %v", err)
		}
		wantSecond := []string{
			"Restored v1.4.2 from the previous copy",
			"base_on_committed",
			"Replaced binary at ~/.local/bin/w8ro",
		}
		if !reflect.DeepEqual(order, wantSecond) || baseCalls != 2 {
			t.Fatalf("second order = %v baseCalls = %d; want %v, 2", order, baseCalls, wantSecond)
		}

		fBad := newRollbackFixture(t)
		fBad.bad = true
		badBaseCalls := 0
		fBad.u.Engine.OnCommitted = func() { badBaseCalls++ }
		err := fBad.u.Rollback(context.Background())
		if ErrorCode(err) != "rolled_back" {
			t.Fatalf("bad rollback err = %v; want rolled_back", err)
		}
		if badBaseCalls != 0 {
			t.Fatalf("OnCommitted called %d times on rolled_back; want 0", badBaseCalls)
		}
		for _, ev := range fBad.events {
			if strings.Contains(ev.Text, "Restored ") {
				t.Fatalf("unexpected Restored event on rolled_back: %+v", fBad.events)
			}
		}
	})

	t.Run("admission preserves closed 4 codes and deadline", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			err  error
			want string
		}{
			{"profile", &lifecycle.Error{Code: "profile_unavailable"}, "profile_unavailable"},
			{"state", &lifecycle.Error{Code: "unsupported_state"}, "unsupported_state"},
			{"runtime", &lifecycle.Error{Code: "runtime_unavailable"}, "runtime_unavailable"},
			{"uncertain", &lifecycle.Error{Code: "runtime_uncertain"}, "runtime_uncertain"},
			{"deadline", context.DeadlineExceeded, "runtime_uncertain"},
			{"unknown", fmt.Errorf("sentinel"), "candidate_invalid"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newRollbackFixture(t)
				f.u.Admission = func(context.Context) error { return tc.err }
				err := f.u.Rollback(context.Background())
				if got := ErrorCode(err); got != tc.want {
					t.Fatalf("ErrorCode = %q; want %q", got, tc.want)
				}
			})
		}
	})
}
