package lifecycle

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/abenzerps/w8ro/internal/localfs"
	w8runtime "github.com/abenzerps/w8ro/internal/runtime"
)

type transactionService struct {
	status      w8runtime.StatusReport
	platform    string
	calls       []string
	loadRunning bool
	failStart   bool
	statePath   string
	statusHook  func(context.Context) error
}

func (s *transactionService) save() {
	if s.statePath != "" {
		if err := os.WriteFile(s.statePath, []byte(s.status.Lifecycle), 0600); err != nil {
			panic(err)
		}
	}
}
func (s *transactionService) AdmitBinary(context.Context) error {
	s.calls = append(s.calls, "admit")
	return nil
}
func (s *transactionService) Status(ctx context.Context) (w8runtime.StatusReport, error) {
	if s.statusHook != nil {
		if err := s.statusHook(ctx); err != nil {
			return w8runtime.StatusReport{}, err
		}
	}
	return s.status, nil
}
func (s *transactionService) Install(context.Context) (w8runtime.Result, error) {
	s.calls = append(s.calls, "install")
	s.status.Lifecycle = w8runtime.StatusInstalledLoadedRunning
	s.save()
	return w8runtime.Result{}, nil
}
func (s *transactionService) Start(context.Context) (w8runtime.Result, error) {
	s.calls = append(s.calls, "start")
	if s.failStart {
		return w8runtime.Result{}, errors.New("sentinel")
	}
	s.status.Lifecycle = w8runtime.StatusInstalledLoadedRunning
	s.save()
	return w8runtime.Result{}, nil
}
func (s *transactionService) Stop(context.Context) (w8runtime.Result, error) {
	s.calls = append(s.calls, "stop")
	s.status.Lifecycle = w8runtime.StatusInstalledLoadedNotRunning
	if s.platform == "darwin/arm64" {
		s.status.Lifecycle = w8runtime.StatusInstalledNotLoaded
	}
	s.save()
	return w8runtime.Result{}, nil
}
func (s *transactionService) Restart(ctx context.Context) (w8runtime.Result, error) {
	return s.Start(ctx)
}
func (s *transactionService) load(context.Context) (w8runtime.StatusReport, error) {
	s.calls = append(s.calls, "load")
	s.status.Lifecycle = w8runtime.StatusInstalledLoadedNotRunning
	if s.loadRunning {
		s.status.Lifecycle = w8runtime.StatusInstalledLoadedRunning
	}
	s.save()
	return s.status, nil
}

type transactionFixture struct {
	home           string
	lease          *localfs.LifecycleLease
	engine         *Replacement
	service        *transactionService
	from           ReplacementFrom
	stage          *localfs.LifecycleStage
	now            time.Time
	badTo, badFrom bool
	events         []Event
}

func executableSentinel(version string) []byte {
	return []byte("#!/bin/sh\nprintf '" + version + "'\n")
}
func newTransactionFixture(t *testing.T, platform string, prior w8runtime.LifecycleStatus) *transactionFixture {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return transactionFixtureAt(t, home, platform, prior, true)
}
func transactionFixtureAt(t *testing.T, home, platform string, prior w8runtime.LifecycleStatus, prepare bool) *transactionFixture {
	t.Helper()
	f := &transactionFixture{home: home, now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	f.service = &transactionService{platform: platform, status: w8runtime.StatusReport{Lifecycle: prior}}
	if platform == "linux/amd64" {
		f.service.status.Enablement = w8runtime.EnablementDisabled
	}
	lease, err := Acquire(context.Background(), home)
	if err != nil {
		t.Fatal(err)
	}
	f.lease = lease
	t.Cleanup(func() { _ = lease.Close() })
	if prepare {
		for name, value := range map[string]string{"w8ro": "B", ".w8ro.previous": "A", "source": "C"} {
			mode := os.FileMode(0600)
			if name != ".w8ro.previous" {
				mode = 0700
			}
			if err := os.WriteFile(f.path(name), executableSentinel(value), mode); err != nil {
				t.Fatal(err)
			}
		}
	}
	f.engine = &Replacement{Home: home, Platform: platform, Service: f.service, Load: f.service.load, Now: func() time.Time { return f.now }, Wait: func(ctx context.Context, d time.Duration) error { f.now = f.now.Add(d); return ctx.Err() }, Emit: func(e Event) { f.events = append(f.events, e) }}
	f.engine.Probe = func(context.Context) Health {
		if f.service.status.Lifecycle != w8runtime.StatusInstalledLoadedRunning {
			return Health{Refused: true}
		}
		raw, err := os.ReadFile(f.path("w8ro"))
		if err != nil {
			return Health{}
		}
		id := Identity{"v1.0.0", "B"}
		bad := f.badFrom
		if bytes.Equal(raw, executableSentinel("C")) {
			id = Identity{"v1.1.0", "C"}
			bad = f.badTo
		}
		if bad {
			return Health{Valid: true, Ready: true, Serving: true, Identity: Identity{"v9.0.0", "wrong"}}
		}
		return Health{Valid: true, Ready: true, Serving: true, Identity: id}
	}
	if prepare {
		source, err := os.Open(f.path("source"))
		if err != nil {
			t.Fatal(err)
		}
		defer source.Close()
		f.stage, err = lease.CreateStage(context.Background(), source)
		if err != nil {
			t.Fatal(err)
		}
		installed, _, err := lease.OpenInstalled(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = installed.Close() })
		f.from = ReplacementFrom{Identity: Identity{"v1.0.0", "B"}, SHA256: sha256.Sum256(executableSentinel("B")), Prior: f.service.status, File: installed}
	}
	return f
}
func (f *transactionFixture) path(name string) string {
	return filepath.Join(f.home, ".local", "bin", name)
}
func (f *transactionFixture) record() transaction {
	return transaction{1, transactionPrior{f.from.Prior.Lifecycle, f.from.Prior.Enablement}, installedRecord{digestText(f.from.SHA256), f.from.Identity.Version, f.from.Identity.Revision, f.from.Legacy}, binaryRecord{digestText(f.stage.SHA256), "v1.1.0", "C"}, f.stage.Name, f.now.Format(time.RFC3339Nano)}
}
func (f *transactionFixture) journal(t *testing.T) {
	t.Helper()
	if err := f.lease.PreparePrevious(context.Background(), f.from.File, f.from.SHA256, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := f.lease.WriteTransaction(context.Background(), encodeTransaction(f.record())); err != nil {
		t.Fatal(err)
	}
}
func (f *transactionFixture) assertDisk(t *testing.T, w, p string, j bool) {
	t.Helper()
	for name, want := range map[string]string{"w8ro": w, ".w8ro.previous": p} {
		raw, err := os.ReadFile(f.path(name))
		if err != nil || !bytes.Equal(raw, executableSentinel(want)) {
			t.Fatalf("%s=%q/%v want %s", name, raw, err, want)
		}
		info, err := os.Stat(f.path(name))
		if err != nil {
			t.Fatal(err)
		}
		stat := info.Sys().(*syscall.Stat_t)
		mode := os.FileMode(0600)
		if name == "w8ro" {
			mode = 0700
		}
		if info.Mode().Perm() != mode || stat.Nlink != 1 {
			t.Fatalf("%s metadata %v links=%d", name, info.Mode(), stat.Nlink)
		}
	}
	_, err := os.Stat(f.path(".w8ro.txn"))
	if j != (err == nil) {
		t.Fatalf("journal presence %v want %v", err, j)
	}
	command := exec.Command(f.path("w8ro"))
	command.Env = []string{"HOME=" + f.home, "PATH=/usr/bin:/bin"}
	output, err := command.Output()
	if err != nil || string(output) != w {
		t.Fatalf("executable invariant %q/%v", output, err)
	}
}
func (f *transactionFixture) replace() error {
	return f.engine.Replace(context.Background(), f.lease, f.stage, f.from, Identity{"v1.1.0", "C"})
}

func TestReplacementServiceTargetMatrix(t *testing.T) {
	t.Parallel()
	for _, platform := range []string{"darwin/arm64", "linux/amd64"} {
		for _, prior := range []w8runtime.LifecycleStatus{w8runtime.StatusInstalledLoadedRunning, w8runtime.StatusInstalledLoadedNotRunning, w8runtime.StatusInstalledNotLoaded, w8runtime.StatusNotInstalled} {
			for _, enabled := range []bool{false, true} {
				t.Run(platform+"/"+string(prior)+fmt.Sprint(enabled), func(t *testing.T) {
					t.Parallel()
					f := newTransactionFixture(t, platform, prior)
					if platform == "linux/amd64" && enabled {
						f.service.status.Enablement = w8runtime.EnablementEnabled
						f.from.Prior = f.service.status
					}
					before := f.service.status.Enablement
					if err := f.replace(); err != nil {
						t.Fatal(err)
					}
					f.assertDisk(t, "C", "B", false)
					if f.service.status.Enablement != before {
						t.Fatal("enablement changed")
					}
					want := prior
					if platform == "darwin/arm64" && prior == w8runtime.StatusInstalledLoadedNotRunning {
						want = w8runtime.StatusInstalledLoadedNotRunning
						if len(f.events) < 2 {
							t.Fatal("loaded warning absent")
						}
					}
					if f.service.status.Lifecycle != want {
						t.Fatalf("service %s want %s", f.service.status.Lifecycle, want)
					}
					if prior != w8runtime.StatusInstalledLoadedRunning && !(platform == "darwin/arm64" && prior == w8runtime.StatusInstalledLoadedNotRunning) {
						if len(f.service.calls) != 0 {
							t.Fatal("stopped service was mutated", f.service.calls)
						}
					}
				})
			}
		}
	}
}
func TestReplacementFailureBoundaries(t *testing.T) {
	t.Parallel()
	for _, point := range []string{"during_previous_copy", "after_previous_copy", "after_record", "after_stop", "after_publish", "after_commit_unlink"} {
		t.Run(point, func(t *testing.T) {
			t.Parallel()
			f := newTransactionFixture(t, "darwin/arm64", w8runtime.StatusInstalledLoadedRunning)
			f.engine.checkpoint = func(at string) error {
				if at == point {
					return errors.New("sentinel")
				}
				return nil
			}
			err := f.replace()
			want := "rolled_back"
			if point == "during_previous_copy" || point == "after_previous_copy" || point == "after_commit_unlink" {
				want = "permission_denied"
			}
			if ErrorCode(err) != want {
				t.Fatalf("%v want %s", err, want)
			}
			if point == "after_commit_unlink" {
				f.assertDisk(t, "C", "A", false)
				if err := f.lease.Cleanup(context.Background(), f.now, ""); err != nil {
					t.Fatal(err)
				}
				f.assertDisk(t, "C", "B", false)
			} else {
				f.assertDisk(t, "B", "A", false)
			}
		})
	}
}
func TestReplacementHealthRollbackAndFailedRollback(t *testing.T) {
	for _, brokenFrom := range []bool{false, true} {
		t.Run(fmt.Sprint(brokenFrom), func(t *testing.T) {
			f := newTransactionFixture(t, "darwin/arm64", w8runtime.StatusInstalledLoadedRunning)
			f.badTo = true
			f.badFrom = brokenFrom
			err := f.replace()
			want := "rolled_back"
			if brokenFrom {
				want = "rollback_failed"
			}
			if ErrorCode(err) != want {
				t.Fatal(err)
			}
			f.assertDisk(t, "B", "A", brokenFrom)
		})
	}
}
func TestReplacementLegacyHealth(t *testing.T) {
	f := newTransactionFixture(t, "darwin/arm64", w8runtime.StatusInstalledLoadedRunning)
	f.from.Legacy = true
	f.badFrom = true
	f.badTo = true
	if ErrorCode(f.replace()) != "rolled_back" {
		t.Fatal("legacy did not use disk hash")
	}
	f.assertDisk(t, "B", "A", false)
}
func TestReplacementAutostartValidation(t *testing.T) {
	for _, bad := range []bool{false, true} {
		t.Run(fmt.Sprint(bad), func(t *testing.T) {
			f := newTransactionFixture(t, "linux/amd64", w8runtime.StatusInstalledNotLoaded)
			f.journal(t)
			if err := f.lease.Publish(context.Background(), f.stage, f.from.File); err != nil {
				t.Fatal(err)
			}
			f.service.status.Lifecycle = w8runtime.StatusInstalledLoadedRunning
			f.badTo = bad
			_, err := f.engine.Recover(context.Background(), f.lease)
			if bad {
				if ErrorCode(err) != "rolled_back" {
					t.Fatal(err)
				}
				f.assertDisk(t, "B", "A", false)
			} else {
				if err != nil {
					t.Fatal(err)
				}
				f.assertDisk(t, "C", "B", false)
			}
		})
	}
}

func TestRecoveryBranches(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"from", "to", "to-unhealthy", "other", "missing", "bad-previous", "legacy"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			f := newTransactionFixture(t, "darwin/arm64", w8runtime.StatusInstalledLoadedRunning)
			if kind == "legacy" {
				f.from.Legacy = true
			}
			f.journal(t)
			switch kind {
			case "to", "to-unhealthy", "bad-previous":
				if err := f.lease.Publish(context.Background(), f.stage, f.from.File); err != nil {
					t.Fatal(err)
				}
				f.badTo = kind != "to"
			case "other":
				if err := os.WriteFile(f.path("w8ro"), executableSentinel("unknown"), 0700); err != nil {
					t.Fatal(err)
				}
			case "missing":
				if err := os.Remove(f.path("w8ro")); err != nil {
					t.Fatal(err)
				}
			}
			if kind == "bad-previous" {
				if err := os.WriteFile(f.path(".w8ro.previous.new"), []byte("wrong"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			before, _ := os.ReadFile(f.path(".w8ro.previous"))
			result, err := f.engine.Recover(context.Background(), f.lease)
			switch kind {
			case "from", "legacy":
				if err != nil || !result.Recovered {
					t.Fatal(err)
				}
				f.assertDisk(t, "B", "A", false)
			case "to":
				if err != nil || !result.Recovered {
					t.Fatal(err)
				}
				f.assertDisk(t, "C", "B", false)
			case "to-unhealthy":
				if ErrorCode(err) != "rolled_back" {
					t.Fatal(err)
				}
				f.assertDisk(t, "B", "A", false)
			default:
				if ErrorCode(err) != "rollback_failed" {
					t.Fatal(err)
				}
				after, _ := os.ReadFile(f.path(".w8ro.previous"))
				if !bytes.Equal(before, after) {
					t.Fatal("previous changed")
				}
				if _, err := os.Stat(f.path(".w8ro.txn")); err != nil {
					t.Fatal("record disappeared")
				}
			}
		})
	}
}
func TestRecoveryRejectsUnknownRecordWithoutMutation(t *testing.T) {
	for _, raw := range []string{"{}\n", "{\"schema\":2}\n", strings.Repeat("x", transactionLimit+1), "{bad"} {
		t.Run(fmt.Sprint(len(raw)), func(t *testing.T) {
			f := newTransactionFixture(t, "darwin/arm64", w8runtime.StatusNotInstalled)
			if err := os.WriteFile(f.path(".w8ro.txn"), []byte(raw), 0600); err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadDir(filepath.Dir(f.path("w8ro")))
			if err != nil {
				t.Fatal(err)
			}
			_, err = f.engine.Recover(context.Background(), f.lease)
			if ErrorCode(err) != "recovery_required" {
				t.Fatal(err)
			}
			after, _ := os.ReadDir(filepath.Dir(f.path("w8ro")))
			if len(before) != len(after) || len(f.service.calls) != 0 {
				t.Fatal("unknown record mutated namespace")
			}
			actual, _ := os.ReadFile(f.path(".w8ro.txn"))
			if string(actual) != raw {
				t.Fatal("record changed")
			}
		})
	}
}
func TestRecoveryOrphanRules(t *testing.T) {
	for _, same := range []bool{false, true} {
		t.Run(fmt.Sprint(same), func(t *testing.T) {
			f := newTransactionFixture(t, "darwin/arm64", w8runtime.StatusNotInstalled)
			if err := f.lease.PreparePrevious(context.Background(), f.from.File, f.from.SHA256, nil); err != nil {
				t.Fatal(err)
			}
			if !same {
				if err := f.lease.Publish(context.Background(), f.stage, f.from.File); err != nil {
					t.Fatal(err)
				}
			}
			if err := f.lease.Cleanup(context.Background(), f.now, ""); err != nil {
				t.Fatal(err)
			}
			if same {
				f.assertDisk(t, "B", "A", false)
			} else {
				f.assertDisk(t, "C", "B", false)
			}
		})
	}
}
func FuzzDecodeTransaction(f *testing.F) {
	seed := transaction{Schema: 1, Prior: transactionPrior{w8runtime.StatusInstalledLoadedRunning, w8runtime.EnablementDisabled}, From: installedRecord{strings.Repeat("a", 64), "v1.0.0", "sentinel", false}, To: binaryRecord{strings.Repeat("b", 64), "v1.1.0", "sentinel"}, Stage: ".w8ro.stage.0123456789abcdef0123456789abcdef", StartedAt: "2026-01-01T00:00:00Z"}
	f.Add(encodeTransaction(seed))
	f.Add([]byte("{}\n"))
	f.Add([]byte(`{"schema":1,"schema":2}`))
	f.Fuzz(func(t *testing.T, raw []byte) {
		record, err := decodeTransaction(raw, "linux/amd64")
		if err == nil && !bytes.Equal(raw, encodeTransaction(record)) {
			t.Fatal("noncanonical record accepted")
		}
	})
}

func TestInstallLegacyRecoveryContinuesReplacement(t *testing.T) {
	f := newFixture(t)
	old := append(binaryFixture(), byte(1))
	f.installed(old, 0700)
	f.service.status.Lifecycle = w8runtime.StatusInstalledLoadedRunning
	lease, err := Acquire(context.Background(), f.installer.Home)
	if err != nil {
		t.Fatal(err)
	}
	record := transaction{Schema: 1, Prior: transactionPrior{f.service.status.Lifecycle, f.service.status.Enablement}, From: installedRecord{digestText(sha256.Sum256(old)), "v1.0.0", "legacy", true}, To: binaryRecord{digestText(sha256.Sum256(binaryFixture())), f.installer.Candidate.Version, f.installer.Candidate.Revision}, Stage: ".w8ro.stage.0123456789abcdef0123456789abcdef", StartedAt: "2026-01-01T00:00:00Z"}
	if _, err := lease.WriteTransaction(context.Background(), encodeTransaction(record)); err != nil {
		t.Fatal(err)
	}
	if err := lease.Close(); err != nil {
		t.Fatal(err)
	}
	f.installer.Run = func(_ context.Context, path string, args []string) ([]byte, int, error) {
		if path == f.target() {
			if len(args) == 2 {
				return nil, 2, nil
			}
			return []byte("w8ro v1.0.0\nrevision legacy\n"), 0, nil
		}
		return []byte(`{"schema_version":1,"version":"v0.0.0-dev","revision":"dev"}`), 0, nil
	}
	if err := f.installer.Install(context.Background()); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(f.target())
	if err != nil || !bytes.Equal(raw, binaryFixture()) {
		t.Fatal("install did not replace legacy after recovery", err)
	}
	seenRecovery, seenReplacement := false, false
	for _, event := range f.events {
		seenRecovery = seenRecovery || strings.Contains(event.Text, "Recovered the interrupted update; v1.0.0")
		seenReplacement = seenReplacement || event.Text == "Replaced binary at ~/.local/bin/w8ro"
	}
	if !seenRecovery || !seenReplacement {
		t.Fatal(f.events)
	}
}

func TestReplacementLoadedServiceVerification(t *testing.T) {
	for _, bad := range []bool{false, true} {
		t.Run(fmt.Sprint(bad), func(t *testing.T) {
			f := newTransactionFixture(t, "darwin/arm64", w8runtime.StatusInstalledLoadedNotRunning)
			f.service.loadRunning = true
			f.badTo = bad
			err := f.replace()
			if bad {
				if ErrorCode(err) != "rolled_back" {
					t.Fatal(err)
				}
				f.assertDisk(t, "B", "A", false)
			} else {
				if err != nil {
					t.Fatal(err)
				}
				f.assertDisk(t, "C", "B", false)
			}
			if f.service.status.Lifecycle != w8runtime.StatusInstalledLoadedRunning {
				t.Fatal("Load running target lost")
			}
		})
	}
}
func TestTransactionRejectsNoncanonicalAndInvalidFields(t *testing.T) {
	f := newTransactionFixture(t, "linux/amd64", w8runtime.StatusInstalledLoadedRunning)
	raw := encodeTransaction(f.record())
	if _, err := decodeTransaction(raw, "linux/amd64"); err != nil {
		t.Fatal(err)
	}
	for _, bad := range [][]byte{bytes.Replace(raw, []byte(`"schema":1`), []byte(`"schema":1,"schema":1`), 1), bytes.Replace(raw, []byte(`"schema":1`), []byte(`"schema":2`), 1), append(bytes.Clone(raw), ' '), bytes.Replace(raw, []byte(`"legacy":false`), []byte(`"legacy":null`), 1), bytes.Replace(raw, []byte(f.stage.Name), []byte("../w8ro"), 1), bytes.Replace(raw, []byte(`"disabled"`), []byte(`"unknown"`), 1)} {
		if _, err := decodeTransaction(bad, "linux/amd64"); ErrorCode(err) != "recovery_required" {
			t.Fatal("invalid record admitted", err)
		}
	}
}
func TestReplacementPreviousPublishFailureDoesNotRollBack(t *testing.T) {
	f := newTransactionFixture(t, "darwin/arm64", w8runtime.StatusInstalledLoadedRunning)
	f.engine.checkpoint = func(point string) error {
		if point == "after_commit_unlink" {
			if err := os.Remove(f.path(".w8ro.previous")); err != nil {
				t.Fatal(err)
			}
			return os.Mkdir(f.path(".w8ro.previous"), 0700)
		}
		return nil
	}
	if ErrorCode(f.replace()) != "permission_denied" {
		t.Fatal("post-commit error missing")
	}
	raw, err := os.ReadFile(f.path("w8ro"))
	if err != nil || !bytes.Equal(raw, executableSentinel("C")) {
		t.Fatal("post-commit rollback", err)
	}
	if _, err := os.Stat(f.path(".w8ro.txn")); !os.IsNotExist(err) {
		t.Fatal("journal recreated")
	}
	if err := os.Remove(f.path(".w8ro.previous")); err != nil {
		t.Fatal(err)
	}
	if err := f.lease.Cleanup(context.Background(), f.now, ""); err != nil {
		t.Fatal(err)
	}
	f.assertDisk(t, "C", "B", false)
}

func TestReplacementLoadedWindowUsesOperationContext(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"status-at-end", "probe-at-end", "running-near-end", "load-counts-toward-window", "operation-cancelled", "operation-deadline"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				f := newTransactionFixture(t, "darwin/arm64", w8runtime.StatusInstalledLoadedNotRunning)
				f.engine.Now = time.Now
				f.engine.Wait = Wait
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				loaded := false
				observed := false
				var started time.Time
				f.engine.Load = func(loadCtx context.Context) (w8runtime.StatusReport, error) {
					started = time.Now()
					loaded = true
					if kind == "load-counts-toward-window" {
						time.Sleep(4 * time.Second)
					}
					if err := loadCtx.Err(); err != nil {
						return w8runtime.StatusReport{}, err
					}
					return f.service.load(loadCtx)
				}
				f.service.statusHook = func(statusCtx context.Context) error {
					if loaded && !observed && (kind == "status-at-end" || kind == "running-near-end") {
						observed = true
						if kind == "running-near-end" {
							time.Sleep(4900 * time.Millisecond)
							f.service.status.Lifecycle = w8runtime.StatusInstalledLoadedRunning
						} else {
							time.Sleep(5001 * time.Millisecond)
						}
						return statusCtx.Err()
					}
					return nil
				}
				probe := f.engine.Probe
				f.engine.Probe = func(probeCtx context.Context) Health {
					if loaded && !observed && kind == "probe-at-end" {
						observed = true
						time.Sleep(5001 * time.Millisecond)
						if probeCtx.Err() != nil {
							return Health{}
						}
					}
					if loaded && kind == "operation-cancelled" {
						cancel()
						return Health{Refused: true}
					}
					if loaded && kind == "operation-deadline" {
						time.Sleep(31 * time.Second)
						return Health{Refused: true}
					}
					return probe(probeCtx)
				}
				if strings.HasPrefix(kind, "operation-") {
					f.journal(t)
					if err := f.lease.Publish(ctx, f.stage, f.from.File); err != nil {
						t.Fatal(err)
					}
					err := f.engine.restoreTarget(ctx, f.lease, f.record().Prior, f.record().To, false)
					want := context.Canceled
					if kind == "operation-deadline" {
						want = context.DeadlineExceeded
					}
					if !errors.Is(err, want) {
						t.Fatal("operation context was treated as window expiry", err)
					}
					f.assertDisk(t, "C", "A", true)
					return
				}
				err := f.engine.Replace(ctx, f.lease, f.stage, f.from, Identity{"v1.1.0", "C"})
				if err != nil {
					t.Fatal("loaded window incorrectly caused rollback", err)
				}
				f.assertDisk(t, "C", "B", false)
				warning := false
				for _, e := range f.events {
					warning = warning || strings.Contains(e.Text, "loaded but not running")
				}
				if kind == "running-near-end" {
					if warning || time.Since(started) < 5900*time.Millisecond {
						t.Fatal("running service was not verified for a full second", warning, time.Since(started))
					}
				} else if !warning {
					t.Fatal("loaded warning missing")
				}
				if kind == "load-counts-toward-window" && time.Since(started) != 5*time.Second {
					t.Fatal("Load extended the single observation window", time.Since(started))
				}
			})
		})
	}
}

func TestStopAndVerifyStoppingDrainAndPrePublishAbort(t *testing.T) {
	t.Parallel()
	t.Run("stopping drains cleanly after stopIssued", func(t *testing.T) {
		t.Parallel()
		f := newTransactionFixture(t, "darwin/arm64", w8runtime.StatusInstalledLoadedRunning)
		probes := 0
		baseProbe := f.engine.Probe
		f.engine.Probe = func(ctx context.Context) Health {
			if f.service.status.Lifecycle == w8runtime.StatusInstalledNotLoaded {
				probes++
				if probes <= 3 {
					return Health{Valid: true, Stopping: true, Identity: f.from.Identity}
				}
			}
			return baseProbe(ctx)
		}
		if err := f.replace(); err != nil {
			t.Fatalf("Replace() during stopping drain = %v", err)
		}
		if probes != 4 {
			t.Fatalf("probes during drain = %d; want 4", probes)
		}
		f.assertDisk(t, "C", "B", false)
	})

	t.Run("stopping without stopIssued fails immediately as foreign_gateway", func(t *testing.T) {
		t.Parallel()
		f := newTransactionFixture(t, "darwin/arm64", w8runtime.StatusInstalledNotLoaded)
		probes := 0
		f.engine.Probe = func(context.Context) Health {
			probes++
			return Health{Valid: true, Stopping: true, Identity: f.from.Identity}
		}
		err := f.engine.stopAndVerify(context.Background(), transactionPrior{Lifecycle: w8runtime.StatusInstalledNotLoaded}, f.record().From.binary(), false)
		if ErrorCode(err) != "foreign_gateway" || probes != 1 {
			t.Fatalf("err=%v probes=%d; want foreign_gateway after 1 probe", err, probes)
		}
	})

	t.Run("stopping with mismatched identity fails immediately as foreign_gateway", func(t *testing.T) {
		t.Parallel()
		f := newTransactionFixture(t, "darwin/arm64", w8runtime.StatusInstalledLoadedRunning)
		probes := 0
		f.engine.Probe = func(context.Context) Health {
			probes++
			return Health{Valid: true, Stopping: true, Identity: Identity{Version: "v9.9.9", Revision: "FOREIGN"}}
		}
		err := f.engine.stopAndVerify(context.Background(), transactionPrior{Lifecycle: w8runtime.StatusInstalledLoadedRunning}, f.record().From.binary(), false)
		if ErrorCode(err) != "foreign_gateway" || probes != 1 {
			t.Fatalf("err=%v probes=%d; want foreign_gateway after 1 probe", err, probes)
		}
	})

	t.Run("stopping exceeding 60 turns fails with foreign_gateway", func(t *testing.T) {
		t.Parallel()
		f := newTransactionFixture(t, "darwin/arm64", w8runtime.StatusInstalledLoadedRunning)
		// Keep clock fixed to exercise the independent 60-turn hard cap.
		fixedNow := f.now
		f.engine.Now = func() time.Time { return fixedNow }
		f.engine.Wait = func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
		probes := 0
		f.engine.Probe = func(probeCtx context.Context) Health {
			probes++
			if probes > 1 {
				if _, hasDeadline := probeCtx.Deadline(); !hasDeadline {
					t.Error("stopping drain probe missing deadline")
				}
			}
			return Health{Valid: true, Stopping: true, Identity: f.from.Identity}
		}
		err := f.engine.stopAndVerify(context.Background(), transactionPrior{Lifecycle: w8runtime.StatusInstalledLoadedRunning}, f.record().From.binary(), false)
		if ErrorCode(err) != "foreign_gateway" || probes != 61 {
			t.Fatalf("err=%v probes=%d; want foreign_gateway after 61 probes", err, probes)
		}
	})

	t.Run("stopping 15s budget expires cleanly even when probe blocks on ctx", func(t *testing.T) {
		t.Parallel()
		f := newTransactionFixture(t, "darwin/arm64", w8runtime.StatusInstalledLoadedRunning)
		now := f.now
		f.engine.Now = func() time.Time { return now }
		f.engine.Wait = func(ctx context.Context, d time.Duration) error {
			now = now.Add(16 * time.Second)
			return ctx.Err()
		}
		probes := 0
		f.engine.Probe = func(context.Context) Health {
			probes++
			return Health{Valid: true, Stopping: true, Identity: f.from.Identity}
		}
		err := f.engine.stopAndVerify(context.Background(), transactionPrior{Lifecycle: w8runtime.StatusInstalledLoadedRunning}, f.record().From.binary(), false)
		if ErrorCode(err) != "foreign_gateway" || probes != 1 {
			t.Fatalf("err=%v probes=%d; want foreign_gateway after 1 probe on expired 15s budget", err, probes)
		}
	})

	t.Run("non-timeout Service.Status error during drain is not masked as foreign_gateway", func(t *testing.T) {
		t.Parallel()
		f := newTransactionFixture(t, "darwin/arm64", w8runtime.StatusInstalledLoadedRunning)
		statusCalls := 0
		statusErr := &Error{Code: "service_failed"}
		f.service.statusHook = func(context.Context) error {
			statusCalls++
			// 1: initial status before Stop; 2: first drain turn (sets stoppingDeadline); 3: second drain turn fails.
			if statusCalls == 3 {
				return statusErr
			}
			return nil
		}
		f.engine.Probe = func(context.Context) Health {
			return Health{Valid: true, Stopping: true, Identity: f.from.Identity}
		}
		err := f.engine.stopAndVerify(context.Background(), transactionPrior{Lifecycle: w8runtime.StatusInstalledLoadedRunning}, f.record().From.binary(), false)
		if !errors.Is(err, statusErr) {
			t.Fatalf("err = %v; want %v (must not be masked as foreign_gateway)", err, statusErr)
		}
	})

	t.Run("blocking Probe hitting remaining stopping deadline returns foreign_gateway", func(t *testing.T) {
		t.Parallel()
		f := newTransactionFixture(t, "darwin/arm64", w8runtime.StatusInstalledLoadedRunning)
		now := f.now
		f.engine.Now = func() time.Time { return now }
		f.engine.Wait = func(ctx context.Context, _ time.Duration) error {
			now = now.Add(14990 * time.Millisecond)
			return ctx.Err()
		}
		probes := 0
		f.engine.Probe = func(probeCtx context.Context) Health {
			probes++
			if probes == 2 {
				<-probeCtx.Done()
				return Health{}
			}
			return Health{Valid: true, Stopping: true, Identity: f.from.Identity}
		}
		err := f.engine.stopAndVerify(context.Background(), transactionPrior{Lifecycle: w8runtime.StatusInstalledLoadedRunning}, f.record().From.binary(), false)
		if ErrorCode(err) != "foreign_gateway" || probes != 2 {
			t.Fatalf("err=%v probes=%d; want foreign_gateway after blocking probe timed out", err, probes)
		}
	})

	t.Run("parent ctx cancellation during Probe returns context.Canceled", func(t *testing.T) {
		t.Parallel()
		f := newTransactionFixture(t, "darwin/arm64", w8runtime.StatusInstalledLoadedRunning)
		ctx, cancel := context.WithCancel(context.Background())
		f.engine.Probe = func(context.Context) Health {
			cancel()
			return Health{}
		}
		err := f.engine.stopAndVerify(ctx, transactionPrior{Lifecycle: w8runtime.StatusInstalledLoadedRunning}, f.record().From.binary(), false)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v; want context.Canceled", err)
		}
	})

	t.Run("legacy binary does not wait on 503 stopping", func(t *testing.T) {
		t.Parallel()
		f := newTransactionFixture(t, "darwin/arm64", w8runtime.StatusInstalledLoadedRunning)
		probes := 0
		f.engine.Probe = func(context.Context) Health {
			probes++
			return Health{Valid: true, Stopping: true, Identity: f.from.Identity}
		}
		err := f.engine.stopAndVerify(context.Background(), transactionPrior{Lifecycle: w8runtime.StatusInstalledLoadedRunning}, f.record().From.binary(), true)
		if ErrorCode(err) != "foreign_gateway" || probes != 1 {
			t.Fatalf("legacy stopAndVerify err=%v probes=%d; want foreign_gateway after 1 probe", err, probes)
		}
	})

	t.Run("pre-publish stopAndVerify foreign_gateway aborts cleanly to rolled_back", func(t *testing.T) {
		t.Parallel()
		f := newTransactionFixture(t, "darwin/arm64", w8runtime.StatusInstalledLoadedRunning)
		baseProbe := f.engine.Probe
		stopCalled := false
		f.engine.Probe = func(ctx context.Context) Health {
			if f.service.status.Lifecycle == w8runtime.StatusInstalledNotLoaded && !stopCalled {
				stopCalled = true
				return Health{Valid: false, Refused: false}
			}
			return baseProbe(ctx)
		}
		err := f.replace()
		if ErrorCode(err) != "rolled_back" {
			t.Fatalf("pre-publish stopAndVerify failure = %v; want rolled_back", err)
		}
		f.assertDisk(t, "B", "A", false)
	})
}

func TestRecoverCommittedRollbackFlag(t *testing.T) {
	t.Parallel()
	t.Run("post-publish rollback sets CommittedRollback", func(t *testing.T) {
		t.Parallel()
		f := newTransactionFixture(t, "darwin/arm64", w8runtime.StatusNotInstalled)
		// Previous is A (v1.0.0), installed is B (v1.1.0); rollback transaction B -> A.
		stageA, err := f.lease.CreateRollbackStage(context.Background(), f.from.SHA256)
		if err != nil || stageA == nil {
			t.Fatalf("CreateRollbackStage = %v, %v", stageA, err)
		}
		if err := f.lease.PreparePrevious(context.Background(), f.from.File, f.from.SHA256, nil); err != nil {
			t.Fatal(err)
		}
		record := transaction{
			Schema:    1,
			Prior:     transactionPrior{Lifecycle: w8runtime.StatusNotInstalled},
			From:      installedRecord{SHA256: digestText(f.from.SHA256), Version: "v1.1.0", Revision: "B"},
			To:        binaryRecord{SHA256: digestText(stageA.SHA256), Version: "v1.0.0", Revision: "A"},
			Stage:     stageA.Name,
			StartedAt: "2026-01-01T00:00:00Z",
		}
		if _, err := f.lease.WriteTransaction(context.Background(), encodeTransaction(record)); err != nil {
			t.Fatal(err)
		}
		if err := f.lease.Publish(context.Background(), stageA, f.from.File); err != nil {
			t.Fatal(err)
		}
		rec, err := f.engine.Recover(context.Background(), f.lease)
		if err != nil {
			t.Fatalf("Recover() = %v", err)
		}
		if !rec.Recovered || !rec.CommittedRollback || rec.ToVersion != "v1.0.0" {
			t.Fatalf("RecoveryResult = %+v; want Recovered=true CommittedRollback=true ToVersion=v1.0.0", rec)
		}
		f.assertDisk(t, "A", "B", false)
	})

	t.Run("pre-publish rollback does not set CommittedRollback", func(t *testing.T) {
		t.Parallel()
		f := newTransactionFixture(t, "darwin/arm64", w8runtime.StatusNotInstalled)
		stageA, err := f.lease.CreateRollbackStage(context.Background(), f.from.SHA256)
		if err != nil || stageA == nil {
			t.Fatalf("CreateRollbackStage = %v, %v", stageA, err)
		}
		if err := f.lease.PreparePrevious(context.Background(), f.from.File, f.from.SHA256, nil); err != nil {
			t.Fatal(err)
		}
		record := transaction{
			Schema:    1,
			Prior:     transactionPrior{Lifecycle: w8runtime.StatusNotInstalled},
			From:      installedRecord{SHA256: digestText(f.from.SHA256), Version: "v1.1.0", Revision: "B"},
			To:        binaryRecord{SHA256: digestText(stageA.SHA256), Version: "v1.0.0", Revision: "A"},
			Stage:     stageA.Name,
			StartedAt: "2026-01-01T00:00:00Z",
		}
		if _, err := f.lease.WriteTransaction(context.Background(), encodeTransaction(record)); err != nil {
			t.Fatal(err)
		}
		rec, err := f.engine.Recover(context.Background(), f.lease)
		if err != nil {
			t.Fatalf("Recover() = %v", err)
		}
		if !rec.Recovered || rec.CommittedRollback {
			t.Fatalf("pre-publish RecoveryResult = %+v; want Recovered=true CommittedRollback=false", rec)
		}
		f.assertDisk(t, "B", "A", false)
	})

	t.Run("post-publish forward update does not set CommittedRollback", func(t *testing.T) {
		t.Parallel()
		f := newTransactionFixture(t, "darwin/arm64", w8runtime.StatusNotInstalled)
		f.journal(t)
		if err := f.lease.Publish(context.Background(), f.stage, f.from.File); err != nil {
			t.Fatal(err)
		}
		rec, err := f.engine.Recover(context.Background(), f.lease)
		if err != nil {
			t.Fatalf("Recover() = %v", err)
		}
		if !rec.Recovered || rec.CommittedRollback {
			t.Fatalf("forward RecoveryResult = %+v; want Recovered=true CommittedRollback=false", rec)
		}
	})
}

func TestInstallCommitUnlinkFailureRecoversToCandidate(t *testing.T) {
	f := newFixture(t)
	f.installed(append(binaryFixture(), byte(1)), 0700)
	journal := filepath.Join(filepath.Dir(f.target()), ".w8ro.txn")
	f.installer.checkpoint = func(point string) error {
		if point == "after_publish" {
			return os.Chmod(journal, 0644)
		}
		return nil
	}
	err := f.installer.Install(context.Background())
	if ErrorCode(err) != "permission_denied" {
		t.Fatal("unlink precondition failure classification", err)
	}
	if _, err := os.Stat(journal); err != nil {
		t.Fatal("record removed before commit", err)
	}
	for _, e := range f.events {
		if e.Text == "Replaced binary at ~/.local/bin/w8ro" {
			t.Fatal("announced uncommitted replacement")
		}
	}
	raw, err := os.ReadFile(f.target())
	if err != nil || !bytes.Equal(raw, binaryFixture()) {
		t.Fatal("verified candidate was rolled back", err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(f.target()), ".w8ro.previous.new")); err != nil {
		t.Fatal("from copy lost", err)
	}
	if err := os.Chmod(journal, 0600); err != nil {
		t.Fatal(err)
	}
	f.installer.checkpoint = nil
	if err := f.installer.Install(context.Background()); err != nil {
		t.Fatal("next install did not recover to candidate", err)
	}
	if _, err := os.Stat(journal); !os.IsNotExist(err) {
		t.Fatal("recovery did not commit", err)
	}
	recovered := false
	for _, e := range f.events {
		recovered = recovered || strings.Contains(e.Text, "Recovered the interrupted update;")
	}
	if !recovered {
		t.Fatal("to recovery missing")
	}
}

func TestReplacementOnCommittedHookTimingAndOrdering(t *testing.T) {
	t.Parallel()

	t.Run("fires once immediately before Replaced event and after_commit_unlink", func(t *testing.T) {
		t.Parallel()
		f := newTransactionFixture(t, "darwin/arm64", w8runtime.StatusNotInstalled)
		var order []string
		f.engine.OnCommitted = func() {
			order = append(order, "on_committed")
		}
		baseEmit := f.engine.Emit
		f.engine.Emit = func(ev Event) {
			if baseEmit != nil {
				baseEmit(ev)
			}
			order = append(order, ev.Kind+":"+ev.Text)
		}
		f.engine.checkpoint = func(point string) error {
			if point == "after_commit_unlink" {
				order = append(order, "after_commit_unlink")
			}
			return nil
		}
		if err := f.replace(); err != nil {
			t.Fatalf("Replace() = %v", err)
		}
		want := []string{
			"on_committed",
			"done:Replaced binary at ~/.local/bin/w8ro",
			"after_commit_unlink",
		}
		if len(order) != len(want) {
			t.Fatalf("order = %v; want %v", order, want)
		}
		for i := range want {
			if order[i] != want[i] {
				t.Fatalf("order[%d] = %q; want %q (full=%v)", i, order[i], want[i], order)
			}
		}
	})

	t.Run("does not fire on rollback or failed RemoveTransaction", func(t *testing.T) {
		t.Parallel()
		f := newTransactionFixture(t, "darwin/arm64", w8runtime.StatusInstalledLoadedRunning)
		f.badTo = true
		called := 0
		f.engine.OnCommitted = func() { called++ }
		err := f.replace()
		if ErrorCode(err) != "rolled_back" {
			t.Fatalf("Replace() = %v; want rolled_back", err)
		}
		if called != 0 {
			t.Fatalf("OnCommitted called %d times on rollback; want 0", called)
		}

		f2 := newTransactionFixture(t, "darwin/arm64", w8runtime.StatusNotInstalled)
		journal := filepath.Join(f2.home, ".local", "bin", ".w8ro.txn")
		called2 := 0
		f2.engine.OnCommitted = func() { called2++ }
		f2.engine.checkpoint = func(point string) error {
			if point == "after_publish" {
				return os.Chmod(journal, 0o644)
			}
			return nil
		}
		err = f2.replace()
		if ErrorCode(err) != "permission_denied" {
			t.Fatalf("Replace() with unsafe txn = %v; want permission_denied", err)
		}
		if called2 != 0 {
			t.Fatalf("OnCommitted called %d times when RemoveTransaction failed; want 0", called2)
		}
	})
}

func TestReplacementNilNowAndWaitDefaults(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := newTransactionFixture(t, "darwin/arm64", w8runtime.StatusInstalledLoadedRunning)
		f.engine.Now = nil
		f.engine.Wait = nil
		baseProbe := f.engine.Probe
		startingOnce := false
		f.engine.Probe = func(ctx context.Context) Health {
			h := baseProbe(ctx)
			if h.Valid && h.Ready && !startingOnce {
				startingOnce = true
				return Health{Valid: true, Starting: true}
			}
			return h
		}
		started := time.Now()
		if err := f.replace(); err != nil {
			t.Fatalf("Replace with nil Now/Wait = %v", err)
		}
		if !startingOnce || time.Since(started) < 1250*time.Millisecond {
			t.Fatalf("default Wait path not exercised: startingOnce=%t elapsed=%v", startingOnce, time.Since(started))
		}
	})
}

func TestReplacementProbeStopTurnCleanupAndErrors(t *testing.T) {
	t.Parallel()

	t.Run("expired stopping deadline returns foreign_gateway without calling service", func(t *testing.T) {
		t.Parallel()
		now := time.Unix(100, 0)
		called := false
		svc := &transactionService{
			statusHook: func(context.Context) error { called = true; return nil },
		}
		engine := &Replacement{
			Platform: "linux/amd64",
			Service:  svc,
			Now:      func() time.Time { return now },
			Probe:    func(context.Context) Health { return Health{Refused: true} },
		}
		_, _, _, err := engine.probeStopTurn(context.Background(), transactionPrior{}, now)
		if ErrorCode(err) != "foreign_gateway" || called {
			t.Fatalf("probeStopTurn = %v (called=%t); want foreign_gateway, false", err, called)
		}
	})

	t.Run("status timeout maps to foreign_gateway and cancels turn context", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			var observedCtx context.Context
			svc := &transactionService{
				statusHook: func(ctx context.Context) error {
					observedCtx = ctx
					<-ctx.Done()
					return ctx.Err()
				},
			}
			engine := &Replacement{
				Platform: "linux/amd64",
				Service:  svc,
				Now:      time.Now,
				Probe:    func(context.Context) Health { return Health{Refused: true} },
			}
			_, _, _, err := engine.probeStopTurn(context.Background(), transactionPrior{}, time.Now().Add(time.Second))
			if ErrorCode(err) != "foreign_gateway" {
				t.Fatalf("status timeout err = %v; want foreign_gateway", err)
			}
			if observedCtx == nil || observedCtx.Err() == nil {
				t.Fatal("turn context not canceled on status timeout exit")
			}
		})
	})

	t.Run("enablement drift returns service_failed and cancels turn context", func(t *testing.T) {
		t.Parallel()
		var observedCtx context.Context
		svc := &transactionService{
			platform: "linux/amd64",
			status: w8runtime.StatusReport{
				Lifecycle:  w8runtime.StatusInstalledLoadedNotRunning,
				Enablement: w8runtime.EnablementDisabled,
			},
			statusHook: func(ctx context.Context) error {
				observedCtx = ctx
				return nil
			},
		}
		engine := &Replacement{
			Platform: "linux/amd64",
			Service:  svc,
			Now:      time.Now,
			Probe:    func(context.Context) Health { return Health{Refused: true} },
		}
		prior := transactionPrior{Enablement: w8runtime.EnablementEnabled}
		_, _, _, err := engine.probeStopTurn(context.Background(), prior, time.Now().Add(time.Second))
		if ErrorCode(err) != "service_failed" {
			t.Fatalf("enablement drift err = %v; want service_failed", err)
		}
		if observedCtx == nil || observedCtx.Err() == nil {
			t.Fatal("turn context not canceled on enablement drift exit")
		}
	})

	t.Run("probe timeout reports timedOut true and cancels turn context on return", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			var probeCtx context.Context
			svc := &transactionService{
				platform: "linux/amd64",
				status: w8runtime.StatusReport{
					Lifecycle:  w8runtime.StatusInstalledLoadedNotRunning,
					Enablement: w8runtime.EnablementEnabled,
				},
			}
			engine := &Replacement{
				Platform: "linux/amd64",
				Service:  svc,
				Now:      time.Now,
				Probe: func(ctx context.Context) Health {
					probeCtx = ctx
					<-ctx.Done()
					return Health{Valid: true, Stopping: true}
				},
			}
			prior := transactionPrior{Enablement: w8runtime.EnablementEnabled}
			_, _, timedOut, err := engine.probeStopTurn(context.Background(), prior, time.Now().Add(time.Second))
			if err != nil || !timedOut {
				t.Fatalf("probeStopTurn = timedOut:%t err:%v; want true, nil", timedOut, err)
			}
			if probeCtx == nil || probeCtx.Err() == nil {
				t.Fatal("turn context not canceled on return")
			}
		})
	})

	t.Run("active turn without timeout reports timedOut false and cancels turn context on return", func(t *testing.T) {
		t.Parallel()
		var probeCtx context.Context
		svc := &transactionService{
			platform: "linux/amd64",
			status: w8runtime.StatusReport{
				Lifecycle:  w8runtime.StatusInstalledLoadedNotRunning,
				Enablement: w8runtime.EnablementEnabled,
			},
		}
		engine := &Replacement{
			Platform: "linux/amd64",
			Service:  svc,
			Now:      time.Now,
			Probe: func(ctx context.Context) Health {
				probeCtx = ctx
				return Health{Refused: true}
			},
		}
		prior := transactionPrior{Enablement: w8runtime.EnablementEnabled}
		_, health, timedOut, err := engine.probeStopTurn(context.Background(), prior, time.Now().Add(time.Minute))
		if err != nil || timedOut || !health.Refused {
			t.Fatalf("probeStopTurn = health:%+v timedOut:%t err:%v; want Refused=true, false, nil", health, timedOut, err)
		}
		if probeCtx == nil || probeCtx.Err() == nil {
			t.Fatal("turn context not canceled via defer after return")
		}
	})
}
