//go:build channeltest

package update

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/lifecycle"
	"github.com/abenzerps/w8ro/internal/localfs"
	"github.com/abenzerps/w8ro/internal/productchannel"
	w8runtime "github.com/abenzerps/w8ro/internal/runtime"
)

var fixtureNow = time.Unix(1793577600, 0)

func homeForTest(t *testing.T) string {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(home, 0700); err != nil {
		t.Fatal(err)
	}
	return home
}

func TestUpdateManualIgnoresBackgroundSetting(t *testing.T) {
	for _, value := range []string{"off", "invalid", "unsafe"} {
		for _, check := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/check=%t", value, check), func(t *testing.T) {
				fixture := newUpdateFixture(t)
				raw := disabledBackgroundSettings
				if value == "invalid" {
					raw = "SENTINEL_INVALID"
				}
				target := writeBackgroundSettings(t, fixture.u.Home, raw)
				if value == "unsafe" {
					if err := os.Chmod(target, 0o644); err != nil {
						t.Fatal(err)
					}
				}
				before := pendingDisk(t, fixture.u.Home)
				var requests atomic.Int64
				fixture.request = func(*http.Request) { requests.Add(1) }
				if err := fixture.u.Update(context.Background(), check); err != nil {
					t.Fatal("manual update read background setting", err)
				}
				wantRequests := int64(1)
				if !check {
					wantRequests = 2
				}
				if requests.Load() != wantRequests {
					t.Fatalf("requests = %d, want %d", requests.Load(), wantRequests)
				}
				if check && !reflect.DeepEqual(before, pendingDisk(t, fixture.u.Home)) {
					t.Fatal("manual check changed files")
				}
				after, err := os.ReadFile(target)
				if err != nil || string(after) != raw {
					t.Fatal("manual update changed setting", err)
				}
			})
		}
	}
}
func sentinelArtifact() []byte {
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
	return raw
}
func signedChannel(t *testing.T, origin string, body []byte, mutate func(*productchannel.SigningInput)) []byte {
	t.Helper()
	seed := sha256.Sum256([]byte("w8ro product channel SENTINEL TEST ONLY v1"))
	key := ed25519.NewKeyFromSeed(seed[:])
	artifact := productchannel.Artifact{URL: origin + "/v1.5.0/w8ro", SHA256: sha256.Sum256(body), Size: int64(len(body))}
	input := productchannel.SigningInput{Channel: Channel(), Sequence: 10, Issued: fixtureNow.Unix(), Expires: fixtureNow.Add(time.Hour).Unix(), Version: "v1.5.0", MinimumVersion: "v1.0.0", DarwinARM64: artifact, LinuxAMD64: artifact, Notices: []string{}, NotesURL: origin + "/notes"}
	if mutate != nil {
		mutate(&input)
	}
	raw, err := productchannel.Sign(input, key)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

type fakeService struct {
	status  w8runtime.StatusReport
	calls   []string
	onStart func()
	onStop  func()
}

func (s *fakeService) AdmitBinary(context.Context) error {
	s.calls = append(s.calls, "admit")
	return nil
}
func (s *fakeService) Status(context.Context) (w8runtime.StatusReport, error) { return s.status, nil }
func (s *fakeService) Install(context.Context) (w8runtime.Result, error) {
	panic("update must not install service")
}
func (s *fakeService) Start(context.Context) (w8runtime.Result, error) {
	s.calls = append(s.calls, "start")
	s.status.Lifecycle = w8runtime.StatusInstalledLoadedRunning
	if s.onStart != nil {
		s.onStart()
	}
	return w8runtime.Result{}, nil
}
func (s *fakeService) Stop(context.Context) (w8runtime.Result, error) {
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
func (s *fakeService) Restart(ctx context.Context) (w8runtime.Result, error) { return s.Start(ctx) }

type updateFixture struct {
	u                        Updater
	raw, artifact, installed []byte
	service                  *fakeService
	server                   *httptest.Server
	events                   []lifecycle.Event
	badHealth                bool
	request                  func(*http.Request)
	respond                  func(http.ResponseWriter, *http.Request) bool
}

func newUpdateFixture(t *testing.T) *updateFixture {
	t.Helper()
	f := &updateFixture{artifact: sentinelArtifact(), installed: []byte("SENTINEL OLD BINARY")}
	home := homeForTest(t)
	bin := filepath.Join(home, ".local/bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(bin, "w8ro"), f.installed, 0700)
	f.service = &fakeService{status: w8runtime.StatusReport{Lifecycle: w8runtime.StatusInstalledLoadedRunning}}
	if runtime.GOOS == "linux" {
		f.service.status.Enablement = w8runtime.EnablementDisabled
	}
	f.server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if f.request != nil {
			f.request(r)
		}
		if f.respond != nil && f.respond(w, r) {
			return
		}
		if strings.HasPrefix(r.URL.Path, "/channel/") {
			w.Write(f.raw)
		} else {
			w.Write(f.artifact)
		}
	}))
	t.Cleanup(f.server.Close)
	previous := TestOrigin
	TestOrigin = f.server.URL
	t.Cleanup(func() { TestOrigin = previous })
	f.raw = signedChannel(t, f.server.URL, f.artifact, nil)
	f.u = Updater{Home: home, UID: os.Geteuid(), Version: "v1.4.2", Platform: runtime.GOOS + "/" + runtime.GOARCH, Now: func() time.Time { return fixtureNow }, PlatformAdmission: func(context.Context) error { return nil }, Admission: func(context.Context) error { return nil }, Do: f.server.Client().Do}
	f.u.Run = func(_ context.Context, path string, _ []string) ([]byte, int, error) {
		v, rev := "v1.4.2", "old"
		if strings.Contains(filepath.Base(path), ".w8ro.stage.") {
			v, rev = "v1.5.0", "new"
		}
		return []byte(fmt.Sprintf(`{"schema_version":1,"version":%q,"revision":%q}`, v, rev)), 0, nil
	}
	f.u.Engine = lifecycle.Replacement{Service: f.service, Wait: func(ctx context.Context, _ time.Duration) error { return ctx.Err() }, Probe: func(context.Context) lifecycle.Health {
		if f.service.status.Lifecycle != w8runtime.StatusInstalledLoadedRunning {
			return lifecycle.Health{Refused: true}
		}
		raw, _ := os.ReadFile(filepath.Join(bin, "w8ro"))
		id := lifecycle.Identity{Version: "v1.4.2", Revision: "old"}
		if bytes.Equal(raw, f.artifact) {
			id = lifecycle.Identity{Version: "v1.5.0", Revision: "new"}
			if f.badHealth {
				id.Revision = "wrong"
			}
		}
		return lifecycle.Health{Valid: true, Ready: true, Serving: true, Identity: id}
	}}
	f.u.Emit = func(e lifecycle.Event) { f.events = append(f.events, e) }
	return f
}
func snapshot(t *testing.T, home string) map[string]string {
	t.Helper()
	values := map[string]string{}
	err := filepath.WalkDir(home, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		relative, _ := filepath.Rel(home, path)
		value := fmt.Sprintf("%v|%d", info.Mode(), info.ModTime().UnixNano())
		if !d.IsDir() {
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			value += "|" + string(raw)
		}
		values[relative] = value
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return values
}
func (f *updateFixture) path(name string) string { return filepath.Join(f.u.Home, ".local/bin", name) }
func (f *updateFixture) assertNoStage(t *testing.T) {
	t.Helper()
	names, _ := os.ReadDir(filepath.Dir(f.path("w8ro")))
	for _, name := range names {
		if localfs.LifecycleStageName(name.Name()) {
			t.Fatal("stage leaked", name.Name())
		}
	}
}
func TestUpdateCheckNoWrites(t *testing.T) {
	f := newUpdateFixture(t)
	before := snapshot(t, f.u.Home)
	f.u.Engine = lifecycle.Replacement{}
	f.u.Admission = func(context.Context) error { t.Fatal("check admission"); return nil }
	if err := f.u.Update(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, snapshot(t, f.u.Home)) {
		t.Fatal("check mutated HOME")
	}
	if len(f.events) == 0 || !strings.Contains(f.events[0].Text, "Update available") {
		t.Fatal(f.events)
	}
	// Check never learns a sequence floor, even after observing a higher sequence.
	floor, err := ReadFloor(context.Background(), f.u.Home, Channel())
	if err != nil || floor != (productchannel.Floor{}) {
		t.Fatal("check saved floor", err)
	}
}
func TestUpdateApply(t *testing.T) {
	f := newUpdateFixture(t)
	f.request = func(r *http.Request) {
		// Network acquisition must not hold the shared state lock.
		entry, _ := channelEntry(f.u.Home, Channel())
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		lock, err := entry.TryLock(ctx)
		if err != nil {
			t.Error("network held state lock", err)
		} else {
			lock.Close()
		}
	}
	if err := f.u.Update(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(f.path("w8ro"))
	previous, _ := os.ReadFile(f.path(".w8ro.previous"))
	if !bytes.Equal(got, f.artifact) || !bytes.Equal(previous, f.installed) {
		t.Fatal("binary transaction")
	}
	stored, _ := os.ReadFile(filepath.Join(f.u.Home, ".w8ro/product-channel-"+Channel()+".json"))
	if !bytes.Equal(stored, f.raw) {
		t.Fatal("metadata not committed")
	}
	f.assertNoStage(t)
	if _, err := os.Stat(f.path(".w8ro.txn")); !os.IsNotExist(err) {
		t.Fatal("transaction remains")
	}
	if !reflect.DeepEqual(f.service.calls, []string{"stop", "admit", "start"}) && runtime.GOOS == "darwin" {
		t.Fatal(f.service.calls)
	}
}
func TestUpdateRollbackKeepsFloor(t *testing.T) {
	f := newUpdateFixture(t)
	f.badHealth = true
	before := signedChannel(t, f.server.URL, f.artifact, func(i *productchannel.SigningInput) { i.Sequence = 9 })
	os.Mkdir(filepath.Join(f.u.Home, ".w8ro"), 0700)
	path := filepath.Join(f.u.Home, ".w8ro/product-channel-"+Channel()+".json")
	os.WriteFile(path, before, 0600)
	if err := f.u.Update(context.Background(), false); ErrorCode(err) != "rolled_back" {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(path)
	binary, _ := os.ReadFile(f.path("w8ro"))
	if !bytes.Equal(got, before) || !bytes.Equal(binary, f.installed) {
		t.Fatal("rollback changed baseline or binary")
	}
	f.assertNoStage(t)
}
func TestUpdatePostCommitStoreFailure(t *testing.T) {
	f := newUpdateFixture(t)
	f.service.onStop = func() {
		os.Mkdir(filepath.Join(f.u.Home, ".w8ro"), 0700)
		os.WriteFile(filepath.Join(f.u.Home, ".w8ro/product-channel-"+Channel()+".json"), []byte("CORRUPT SENTINEL"), 0600)
	}
	if err := f.u.Update(context.Background(), false); ErrorCode(err) != "channel_invalid" {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(f.path("w8ro"))
	if !bytes.Equal(got, f.artifact) {
		t.Fatal("postcommit rollback")
	}
	if _, err := os.Stat(f.path(".w8ro.txn")); !os.IsNotExist(err) {
		t.Fatal("not committed")
	}
}
func TestUpdateInterruptDownload(t *testing.T) {
	f := newUpdateFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	f.u.Progress = func(int64, int64) { cancel() }
	if err := f.u.Update(ctx, false); ErrorCode(err) != "interrupted" {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(f.path("w8ro"))
	if !bytes.Equal(got, f.installed) {
		t.Fatal("interrupted download replaced binary")
	}
	f.assertNoStage(t)
}
func TestUpdateRecovery(t *testing.T) {
	f := newUpdateFixture(t)
	os.WriteFile(f.path(".w8ro.txn"), []byte("CORRUPT SENTINEL"), 0600)
	before := snapshot(t, f.u.Home)
	for _, check := range []bool{true, false} {
		if err := f.u.Update(context.Background(), check); ErrorCode(err) != "recovery_required" {
			t.Fatal(err)
		}
	}
	after := snapshot(t, f.u.Home)
	delete(after, ".local/bin")
	delete(before, ".local/bin")
	delete(after, ".local/bin/.w8ro.lock")
	if !reflect.DeepEqual(before, after) {
		t.Fatal("invalid recovery touched files")
	}
}
func TestUpdateResultTypes(t *testing.T) {
	for _, test := range []struct {
		name, code string
		status     int
		mutate     func(*productchannel.SigningInput)
	}{
		{"unavailable", "channel_unavailable", 503, nil}, {"invalid", "channel_invalid", 200, nil},
		{"expired", "channel_expired", 200, func(i *productchannel.SigningInput) {
			i.Issued = fixtureNow.Add(-2 * time.Hour).Unix()
			i.Expires = fixtureNow.Unix()
		}},
		{"clock", "clock_skew", 200, func(i *productchannel.SigningInput) {
			i.Issued = fixtureNow.Add(301 * time.Second).Unix()
			i.Expires = i.Issued + 1000
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newUpdateFixture(t)
			if test.mutate != nil {
				f.raw = signedChannel(t, f.server.URL, f.artifact, test.mutate)
			}
			if test.name == "invalid" {
				f.raw = []byte("{}")
			}
			if test.status != 200 {
				f.respond = func(w http.ResponseWriter, r *http.Request) bool { w.WriteHeader(test.status); return true }
			}
			before := snapshot(t, f.u.Home)
			if err := f.u.Update(context.Background(), true); ErrorCode(err) != test.code {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(before, snapshot(t, f.u.Home)) {
				t.Fatal("failed check wrote files")
			}
		})
	}
}

func TestUpdatePostCommitFloorUsesVerifiedAtAcrossExpiry(t *testing.T) {
	f := newUpdateFixture(t)
	now := fixtureNow
	f.raw = signedChannel(t, f.server.URL, f.artifact, func(i *productchannel.SigningInput) {
		i.Issued = now.Add(-time.Hour).Unix()
		i.Expires = now.Add(30 * time.Second).Unix()
	})
	f.u.Now = func() time.Time { return now }
	f.service.onStop = func() {
		// Advance clock past channel expiry while Replace is in progress.
		now = now.Add(2 * time.Minute)
	}
	if err := f.u.Update(context.Background(), false); err != nil {
		t.Fatalf("Update() across channel expiry during Replace = %v; want nil", err)
	}
	got, err := os.ReadFile(f.path("w8ro"))
	if err != nil || !bytes.Equal(got, f.artifact) {
		t.Fatalf("binary not replaced: %v", err)
	}
	floor, err := ReadFloor(context.Background(), f.u.Home, Channel())
	if err != nil || floor == (productchannel.Floor{}) {
		t.Fatalf("floor not saved after post-commit: floor=%+v err=%v", floor, err)
	}
}

func TestUpdateAdmissionPreservesClosedCodes(t *testing.T) {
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
			f := newUpdateFixture(t)
			f.u.Admission = func(context.Context) error { return tc.err }
			if got := ErrorCode(f.u.Update(context.Background(), false)); got != tc.want {
				t.Fatalf("ErrorCode = %q; want %q", got, tc.want)
			}
		})
	}
}
func TestUpdateUpToDate(t *testing.T) {
	f := newUpdateFixture(t)
	os.WriteFile(f.path("w8ro"), f.artifact, 0700)
	if err := f.u.Update(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(f.events[0].Text, "Up to date") {
		t.Fatal(f.events)
	}
	if len(f.service.calls) > 0 {
		t.Fatal(f.service.calls)
	}
}
func TestUpdateNotInstalledAndDevelopment(t *testing.T) {
	f := newUpdateFixture(t)
	os.Remove(f.path("w8ro"))
	before := snapshot(t, f.u.Home)
	if err := f.u.Update(context.Background(), false); ErrorCode(err) != "not_installed" {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, snapshot(t, f.u.Home)) {
		t.Fatal("missing installed wrote files")
	}
	u := Updater{Version: "v0.0.0-dev", Home: "relative-invalid", UID: 0}
	if err := u.Update(context.Background(), false); err != nil {
		t.Fatal(err)
	}
}

func TestUpdateRecoveryCompletesCommit(t *testing.T) {
	f := newUpdateFixture(t)
	os.WriteFile(f.path("w8ro"), f.artifact, 0700)
	os.WriteFile(f.path(".w8ro.previous.new"), f.installed, 0600)
	record := fmt.Sprintf("{\"schema\":1,\"prior\":{\"lifecycle\":%q,\"enablement\":%q},\"from\":{\"sha256\":\"%x\",\"version\":\"v1.4.2\",\"revision\":\"old\",\"legacy\":false},\"to\":{\"sha256\":\"%x\",\"version\":\"v1.5.0\",\"revision\":\"new\"},\"stage\":\".w8ro.stage.00000000000000000000000000000000\",\"started_at\":%q}\n", f.service.status.Lifecycle, f.service.status.Enablement, sha256.Sum256(f.installed), sha256.Sum256(f.artifact), fixtureNow.UTC().Format(time.RFC3339Nano))
	os.WriteFile(f.path(".w8ro.txn"), []byte(record), 0600)
	if err := f.u.Update(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	recovered := false
	for _, event := range f.events {
		if strings.HasPrefix(event.Text, "Recovered the interrupted update; v1.5.0") {
			recovered = true
		}
	}
	if !recovered {
		t.Fatal(f.events)
	}
	previous, _ := os.ReadFile(f.path(".w8ro.previous"))
	if !bytes.Equal(previous, f.installed) {
		t.Fatal("previous not finalized")
	}
	stored, _ := os.ReadFile(filepath.Join(f.u.Home, ".w8ro/product-channel-"+Channel()+".json"))
	if !bytes.Equal(stored, f.raw) {
		t.Fatal("recovered metadata missing")
	}
}
func TestUpdateDeferredSignals(t *testing.T) {
	f := newUpdateFixture(t)
	ctx, guard := lifecycle.NewSignalContext(context.Background())
	defer guard.Cancel()
	f.service.onStop = func() {
		for range 3 {
			if guard.Receive() {
				t.Error("critical window released signal handler")
			}
		}
	}
	if err := f.u.Update(ctx, false); err != nil {
		t.Fatal(err)
	}
	if ctx.Err() != context.Canceled {
		t.Fatal("deferred signal lost")
	}
	stored, _ := os.ReadFile(filepath.Join(f.u.Home, ".w8ro/product-channel-"+Channel()+".json"))
	if !bytes.Equal(stored, f.raw) {
		t.Fatal("signal interrupted postcommit metadata")
	}
}
