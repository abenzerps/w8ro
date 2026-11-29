//go:build linux

package lifecycle

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	w8runtime "github.com/abenzerps/w8ro/internal/runtime"
)

func bootFixture(t *testing.T) (BootLinger, *w8runtime.LingerSnapshot, *[]bool) {
	t.Helper()
	state := &w8runtime.LingerSnapshot{UID: os.Geteuid(), User: "SENTINEL_USER", Device: 1, Inode: 2, CTimeSec: 3, CTimeNsec: 4}
	calls := new([]bool)
	return BootLinger{Read: func(ctx context.Context) (w8runtime.LingerSnapshot, error) { return *state, ctx.Err() }, Set: func(ctx context.Context, enable bool) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		*calls = append(*calls, enable)
		state.Enabled = enable
		return nil
	}}, state, calls
}

func TestBootLingerEnableOwnershipAndTruthfulOutput(t *testing.T) {
	for _, kind := range []string{"closed", "open", "denied", "exit-without-change", "changed-despite-error", "record-failure", "unsafe-record", "unknown", "cancel"} {
		t.Run(kind, func(t *testing.T) {
			home := t.TempDir()
			lease, err := Acquire(context.Background(), home)
			if err != nil {
				t.Fatal(err)
			}
			defer lease.Close()
			boot, state, calls := bootFixture(t)
			ctx := context.Background()
			switch kind {
			case "open":
				state.Enabled = true
			case "denied":
				boot.Set = func(context.Context, bool) error { return os.ErrPermission }
			case "exit-without-change":
				boot.Set = func(context.Context, bool) error { return nil }
			case "changed-despite-error":
				boot.Set = func(context.Context, bool) error { state.Enabled = true; return os.ErrPermission }
			case "record-failure":
				old := boot.Set
				boot.Set = func(ctx context.Context, on bool) error {
					err := old(ctx, on)
					if err := os.WriteFile(filepath.Join(home, ".local/bin/.w8ro.linger"), []byte("SENTINEL_FOREIGN"), 0600); err != nil {
						t.Fatal(err)
					}
					return err
				}
			case "unsafe-record":
				path := filepath.Join(home, ".local/bin/.w8ro.linger")
				if err := os.WriteFile(path, nil, 0644); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(path, 0644); err != nil {
					t.Fatal(err)
				}
			case "unknown":
				boot.Read = func(context.Context) (w8runtime.LingerSnapshot, error) {
					return w8runtime.LingerSnapshot{}, os.ErrPermission
				}
			case "cancel":
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			var events []Event
			boot.Enable(ctx, lease, func(e Event) { events = append(events, e) })
			want := Event{"warning", enableLingerWarning}
			if kind == "closed" || kind == "record-failure" || kind == "changed-despite-error" {
				want = Event{"done", "Enabled background service at boot (loginctl enable-linger)"}
			}
			if kind == "open" {
				if len(events) != 0 || len(*calls) != 0 {
					t.Fatal(events, *calls)
				}
				return
			}
			if len(events) != 1 || events[0] != want {
				t.Fatal(events, want)
			}
			if kind == "closed" {
				raw, err := lease.ReadLinger(context.Background())
				if err != nil || !ownsLinger(raw, *state) {
					t.Fatal(string(raw), err)
				}
				boot.Enable(ctx, lease, func(e Event) { t.Fatal("repeat emitted", e) })
				after, err := lease.ReadLinger(ctx)
				if err != nil || !bytes.Equal(raw, after) || len(*calls) != 1 {
					t.Fatal(string(after), err, *calls)
				}
			}
			if kind == "unsafe-record" && len(*calls) != 0 {
				t.Fatal("changed linger before record admission")
			}
			if kind == "changed-despite-error" {
				raw, err := lease.ReadLinger(ctx)
				if err != nil || len(raw) != 0 {
					t.Fatal("claimed external change", string(raw), err)
				}
			}
			if _, err := os.Stat(filepath.Join(home, ".w8ro")); !os.IsNotExist(err) {
				t.Fatal("state root created")
			}
		})
	}
}

func TestBootLingerDisableRequiresExactOwnership(t *testing.T) {
	for _, kind := range []string{"owned", "user-owned", "changed", "malformed", "missing", "denied", "no-change", "unknown"} {
		t.Run(kind, func(t *testing.T) {
			lease, err := Acquire(context.Background(), t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer lease.Close()
			boot, state, calls := bootFixture(t)
			state.Enabled = true
			if kind != "user-owned" && kind != "missing" {
				raw := encodeLinger(*state)
				if kind == "malformed" {
					raw = []byte("{SENTINEL}")
				}
				if err := lease.WriteLinger(context.Background(), raw); err != nil {
					t.Fatal(err)
				}
			}
			switch kind {
			case "changed":
				state.CTimeNsec++
			case "denied":
				boot.Set = func(context.Context, bool) error { *calls = append(*calls, false); return os.ErrPermission }
			case "no-change":
				boot.Set = func(context.Context, bool) error { return nil }
			case "unknown":
				boot.Read = func(context.Context) (w8runtime.LingerSnapshot, error) {
					return w8runtime.LingerSnapshot{}, os.ErrPermission
				}
			}
			var events []Event
			boot.Disable(context.Background(), lease, func(e Event) { events = append(events, e) })
			if kind == "owned" {
				if state.Enabled || len(*calls) != 1 || len(events) != 1 || events[0] != (Event{"done", "Disabled background service at boot (loginctl disable-linger)"}) {
					t.Fatal(*state, *calls, events)
				}
			} else if kind == "denied" || kind == "no-change" {
				if len(events) != 1 || events[0] != (Event{"warning", disableLingerWarning}) {
					t.Fatal(events)
				}
			} else if len(events) != 0 || len(*calls) != 0 || !state.Enabled {
				t.Fatal("changed ambiguous/user setting", events, *calls)
			}
		})
	}
}

func TestLingerOwnershipSurvivesReplacementRecoveryAndRollback(t *testing.T) {
	for _, kind := range []string{"replacement", "rollback", "recovery"} {
		t.Run(kind, func(t *testing.T) {
			f := newTransactionFixture(t, "linux/amd64", w8runtime.StatusInstalledLoadedRunning)
			boot, state, _ := bootFixture(t)
			boot.Enable(context.Background(), f.lease, nil)
			before, err := f.lease.ReadLinger(context.Background())
			if err != nil || !ownsLinger(before, *state) {
				t.Fatal(err)
			}
			switch kind {
			case "replacement":
				err = f.engine.Replace(context.Background(), f.lease, f.stage, f.from, Identity{"v1.1.0", "C"})
			case "rollback":
				f.badTo = true
				err = f.engine.Replace(context.Background(), f.lease, f.stage, f.from, Identity{"v1.1.0", "C"})
				if ErrorCode(err) == "rolled_back" {
					err = nil
				}
			case "recovery":
				f.journal(t)
				_, err = f.engine.Recover(context.Background(), f.lease)
			}
			if err != nil {
				t.Fatal(err)
			}
			after, err := f.lease.ReadLinger(context.Background())
			if err != nil || !bytes.Equal(before, after) {
				t.Fatal("replacement touched linger ownership", string(after), err)
			}
		})
	}
}

func TestInstallDefersSignalUntilLingerOwnershipIsRecorded(t *testing.T) {
	f := newFixture(t)
	boot, state, _ := bootFixture(t)
	ctx, guard := NewSignalContext(context.Background())
	old := boot.Set
	boot.Set = func(ctx context.Context, on bool) error { guard.Receive(); return old(ctx, on) }
	f.installer.PrepareBoot = boot.Enable
	if err := f.installer.Install(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	lease, err := Acquire(context.Background(), f.installer.Home)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	raw, err := lease.ReadLinger(context.Background())
	if err != nil || !ownsLinger(raw, *state) {
		t.Fatal("signal lost ownership", string(raw), err)
	}
	for _, call := range f.service.calls {
		if call == "install" || call == "start" {
			t.Fatal("service started after signal")
		}
	}
}

func TestUninstallDataNoStillRemovesOwnedLinger(t *testing.T) {
	f := newUninstallFixture(t)
	boot, state, calls := bootFixture(t)
	lease, err := Acquire(context.Background(), f.remover.Home)
	if err != nil {
		t.Fatal(err)
	}
	boot.Enable(context.Background(), lease, nil)
	if err := lease.Close(); err != nil {
		t.Fatal(err)
	}
	f.remover.Yes = false
	f.remover.Interactive = true
	f.remover.Confirm = func(context.Context, string) (bool, error) { return false, nil }
	f.remover.ConfirmData = func(context.Context, string) (bool, error) { return false, nil }
	f.remover.RemoveBoot = boot.Disable
	if err := f.remover.Uninstall(context.Background()); err != nil {
		t.Fatal(err)
	}
	if state.Enabled || len(*calls) != 2 || (*calls)[1] {
		t.Fatal(*state, *calls)
	}
	f.checkData(t)
	if _, err := os.Stat(filepath.Join(f.remover.Home, ".local/bin/.w8ro.linger")); !os.IsNotExist(err) {
		t.Fatal("ownership remains", err)
	}
}

func TestInstallReplacementCommitsBeforePathAndLinger(t *testing.T) {
	f := newFixture(t)
	f.installed(append(binaryFixture(), 'O'), 0700)
	f.service.status.Lifecycle = w8runtime.StatusInstalledLoadedRunning
	f.installer.PathEnvironment.Shell = "/bin/bash"
	boot, _, _ := bootFixture(t)
	f.installer.PrepareBoot = boot.Enable
	if err := f.installer.Install(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := []Event{
		{"done", "Replaced binary at ~/.local/bin/w8ro"},
		{"done", "Updated PATH in ~/.profile"},
		{"done", "Updated PATH in ~/.bashrc"},
		{"done", "Enabled background service at boot (loginctl enable-linger)"},
		{"done", "Background service running (http://127.0.0.1:8765)"},
	}
	if !reflect.DeepEqual(f.events, want) {
		t.Fatalf("want %#v\ngot %#v", want, f.events)
	}
}

func TestFailedReplacementDoesNotPreparePathOrLinger(t *testing.T) {
	for _, kind := range []string{"health_failed", "disk_full", "rollback_failed", "interrupted", "foreign_gateway"} {
		t.Run(kind, func(t *testing.T) {
			f := newFixture(t)
			f.installed(append(binaryFixture(), 'O'), 0700)
			f.service.status.Lifecycle = w8runtime.StatusInstalledLoadedRunning
			f.installer.PathEnvironment.Shell = "/bin/bash"
			original := []byte("# SENTINEL_USER_PATH\n")
			for _, name := range []string{".profile", ".bashrc"} {
				if err := os.WriteFile(filepath.Join(f.installer.Home, name), original, 0600); err != nil {
					t.Fatal(err)
				}
			}
			boot, _, calls := bootFixture(t)
			f.installer.PrepareBoot = boot.Enable
			f.installer.checkpoint = func(point string) error {
				if point == "during_previous_copy" {
					if kind == "disk_full" {
						return syscall.ENOSPC
					}
					if kind == "interrupted" {
						return context.Canceled
					}
				}
				if point == "after_publish" && (kind == "health_failed" || kind == "rollback_failed") {
					f.health = Health{Valid: true, Ready: true, Serving: true, Identity: Identity{"v9.0.0", "SENTINEL_WRONG"}}
				}
				if point == "after_rollback_publish" && kind == "health_failed" {
					f.health = Health{}
				}
				return nil
			}
			if kind == "foreign_gateway" {
				f.service.status.Lifecycle = w8runtime.StatusInstalledLoadedNotRunning
				f.installer.Probe = func(context.Context) Health { return Health{Valid: true} }
			}
			err := f.installer.Install(context.Background())
			wantCode := kind
			if kind == "health_failed" {
				wantCode = "rolled_back"
				var typed *Error
				if !errors.As(err, &typed) || !typed.HealthFailure {
					t.Fatal("health failure was not rolled back", err)
				}
			}
			if ErrorCode(err) != wantCode {
				t.Fatal(kind, err)
			}
			if len(*calls) != 0 {
				t.Fatal("failed replacement changed linger", *calls)
			}
			if _, err := os.Stat(filepath.Join(f.installer.Home, ".local/bin/.w8ro.linger")); !os.IsNotExist(err) {
				t.Fatal("failed replacement wrote ownership", err)
			}
			for _, name := range []string{".profile", ".bashrc"} {
				raw, err := os.ReadFile(filepath.Join(f.installer.Home, name))
				if err != nil || !bytes.Equal(raw, original) {
					t.Fatal("failed replacement changed PATH", name, string(raw), err)
				}
			}
		})
	}
}

func TestBootLingerVerifiesStateAfterCommandDeadline(t *testing.T) {
	for _, enable := range []bool{true, false} {
		for _, changed := range []bool{true, false} {
			name := map[bool]string{true: "enable", false: "disable"}[enable] + "/" + map[bool]string{true: "changed", false: "unchanged"}[changed]
			t.Run(name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					lease, err := Acquire(context.Background(), t.TempDir())
					if err != nil {
						t.Fatal(err)
					}
					defer lease.Close()
					boot, state, _ := bootFixture(t)
					if !enable {
						state.Enabled = true
						if err := lease.WriteLinger(context.Background(), encodeLinger(*state)); err != nil {
							t.Fatal(err)
						}
					}
					reads := 0
					read := boot.Read
					boot.Read = func(ctx context.Context) (w8runtime.LingerSnapshot, error) {
						reads++
						if ctx.Err() != nil {
							t.Fatal("verification inherited expired command context", ctx.Err())
						}
						return read(ctx)
					}
					boot.Set = func(ctx context.Context, on bool) error {
						deadline, ok := ctx.Deadline()
						if !ok || time.Until(deadline) != 5*time.Second {
							t.Fatal("wrong command budget")
						}
						<-ctx.Done()
						if changed {
							state.Enabled = on
						}
						return context.DeadlineExceeded
					}
					var events []Event
					if enable {
						boot.Enable(context.Background(), lease, func(e Event) { events = append(events, e) })
					} else {
						boot.Disable(context.Background(), lease, func(e Event) { events = append(events, e) })
					}
					want := Event{"warning", enableLingerWarning}
					if !enable {
						want.Text = disableLingerWarning
					}
					if changed {
						want = Event{"done", "Enabled background service at boot (loginctl enable-linger)"}
						if !enable {
							want.Text = "Disabled background service at boot (loginctl disable-linger)"
						}
					}
					if reads != 2 || len(events) != 1 || events[0] != want {
						t.Fatal(reads, events, want)
					}
					if enable {
						raw, err := lease.ReadLinger(context.Background())
						if err != nil || len(raw) != 0 {
							t.Fatal("timed-out command claimed ownership", string(raw), err)
						}
					}
				})
			})
		}
	}
}

func TestBootLingerRecordsBoundarySuccessWithFreshBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lease, err := Acquire(context.Background(), t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		defer lease.Close()
		boot, state, _ := bootFixture(t)
		boot.Set = func(ctx context.Context, on bool) error {
			<-ctx.Done()
			state.Enabled = on
			// The command succeeded as its deadline elapsed; its context is exhausted.
			return nil
		}
		var events []Event
		boot.Enable(context.Background(), lease, func(e Event) { events = append(events, e) })
		raw, err := lease.ReadLinger(context.Background())
		if err != nil || !ownsLinger(raw, *state) {
			t.Fatal("boundary success lost ownership", string(raw), err)
		}
		if len(events) != 1 || events[0] != (Event{"done", "Enabled background service at boot (loginctl enable-linger)"}) {
			t.Fatal(events)
		}
	})
}
