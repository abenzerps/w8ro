package lifecycle

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/abenzerps/w8ro/internal/localfs"
)

func requireLifecycleAvailable(t *testing.T, home string) {
	t.Helper()
	lease, err := Acquire(context.Background(), home)
	if err != nil {
		t.Fatal("lifecycle lease escaped operation", err)
	}
	if err := lease.Close(); err != nil {
		t.Fatal(err)
	}
}

func requireLifecycleHeld(t *testing.T, home string) {
	t.Helper()
	lease, err := Acquire(context.Background(), home)
	if lease != nil {
		_ = lease.Close()
	}
	if ErrorCode(err) != "busy" {
		t.Fatal("phase ran outside lifecycle lease", err)
	}
}

func TestInstallAdmissionGuards(t *testing.T) {
	for _, kind := range []string{"missing-platform", "typed-platform", "canceled-platform", "missing-service", "missing-admission", "missing-probe", "invalid-identity", "missing-source", "directory-source", "invalid-bootstrap"} {
		t.Run(kind, func(t *testing.T) {
			f := newFixture(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			want := "candidate_invalid"
			platformError := failure("systemd_user_unavailable")
			switch kind {
			case "missing-platform":
				f.installer.PlatformAdmission = nil
				want = "unsupported_platform"
			case "typed-platform", "canceled-platform":
				want = "systemd_user_unavailable"
				f.installer.PlatformAdmission = func(context.Context) error {
					if kind == "canceled-platform" {
						cancel()
					}
					return platformError
				}
				if kind == "canceled-platform" {
					want = "interrupted"
				}
			case "missing-service":
				f.installer.Service = nil
			case "missing-admission":
				f.installer.Admission = nil
			case "missing-probe":
				f.installer.Probe = nil
			case "invalid-identity":
				f.installer.Candidate = Identity{}
			case "missing-source":
				f.installer.Source += ".absent"
			case "directory-source":
				f.installer.Source = t.TempDir()
			case "invalid-bootstrap":
				f.installer.FromBootstrap = true
			}
			err := f.installer.Install(ctx)
			if ErrorCode(err) != want || len(f.events) != 0 {
				t.Fatalf("code=%s events=%#v, want %s nil", ErrorCode(err), f.events, want)
			}
			if kind == "typed-platform" && !errors.Is(err, platformError) {
				t.Fatal("platform admission cause lost", err)
			}
			if len(f.service.calls) != 0 {
				t.Fatalf("service calls=%v", f.service.calls)
			}
			entries, err := os.ReadDir(f.installer.Home)
			if err != nil || len(entries) != 0 {
				t.Fatal("guard created installation files", entries, err)
			}
		})
	}
}

func TestInstallBootCancellationPreservesPublishedPhases(t *testing.T) {
	for _, same := range []bool{false, true} {
		t.Run(map[bool]string{false: "initial", true: "same-binary-repair"}[same], func(t *testing.T) {
			f := newFixture(t)
			if same {
				f.installed(binaryFixture(), 0700)
			}
			ctx, signals := NewSignalContext(context.Background())
			defer signals.Cancel()
			f.installer.Admission = func(context.Context) error {
				requireLifecycleHeld(t, f.installer.Home)
				return nil
			}
			f.installer.PrepareBoot = func(step context.Context, _ *localfs.LifecycleLease, emit func(Event)) {
				requireLifecycleHeld(t, f.installer.Home)
				raw, err := os.ReadFile(f.target())
				if err != nil || !bytes.Equal(raw, binaryFixture()) {
					t.Fatal("boot preceded binary publication", err)
				}
				raw, err = os.ReadFile(filepath.Join(f.installer.Home, ".zshrc"))
				if err != nil || string(raw) != ShellPathBlock {
					t.Fatal("boot preceded PATH publication", err)
				}
				signals.Receive()
				signals.Receive()
				if step.Err() != nil {
					t.Fatal("boot signal was not deferred")
				}
				emit(Event{"warning", "SENTINEL_BOOT_WARNING"})
			}
			if err := f.installer.Install(ctx); !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
			binaryEvent := "Installed binary to ~/.local/bin/w8ro"
			if same {
				binaryEvent = "Binary already up to date at ~/.local/bin/w8ro"
			}
			want := []Event{{"done", binaryEvent}, {"done", "Updated PATH in ~/.zshrc"}, {"warning", "SENTINEL_BOOT_WARNING"}}
			if !reflect.DeepEqual(f.events, want) || !reflect.DeepEqual(f.service.calls, []string{"status"}) {
				t.Fatalf("events=%#v service=%v", f.events, f.service.calls)
			}
			f.noStages()
			requireLifecycleAvailable(t, f.installer.Home)
		})
	}
}

func TestInstallReplacementRecheckFailureKeepsCommittedBinary(t *testing.T) {
	f := newFixture(t)
	old := append(binaryFixture(), 'O')
	f.installed(old, 0700)
	f.installer.Emit = func(event Event) {
		f.events = append(f.events, event)
		if event.Text == "Replaced binary at ~/.local/bin/w8ro" {
			f.installer.Probe = func(context.Context) Health { return Health{Valid: true} }
		}
	}
	f.installer.PrepareBoot = func(context.Context, *localfs.LifecycleLease, func(Event)) { t.Fatal("failed recheck reached boot") }
	err := f.installer.Install(context.Background())
	var typed *Error
	if !errors.As(err, &typed) || typed.Code != "service_failed" || ErrorCode(typed.Cause) != "foreign_gateway" {
		t.Fatal("post-commit preflight error changed", err)
	}
	want := []Event{{"done", "Replaced binary at ~/.local/bin/w8ro"}}
	if !reflect.DeepEqual(f.events, want) {
		t.Fatalf("events=%#v", f.events)
	}
	for name, wantBytes := range map[string][]byte{"w8ro": binaryFixture(), ".w8ro.previous": old} {
		raw, err := os.ReadFile(filepath.Join(filepath.Dir(f.target()), name))
		if err != nil || !bytes.Equal(raw, wantBytes) {
			t.Fatal("committed replacement changed", name, err)
		}
	}
	for _, name := range []string{".zshrc", ".local/bin/.w8ro.txn"} {
		if _, err := os.Lstat(filepath.Join(f.installer.Home, name)); !os.IsNotExist(err) {
			t.Fatal("post-commit preflight retained transaction or prepared PATH", name, err)
		}
	}
	f.noStages()
	requireLifecycleAvailable(t, f.installer.Home)
}

func TestInstallFinalVerificationRetainsPublishedOutcome(t *testing.T) {
	f := newFixture(t)
	changed := append(binaryFixture(), 'X')
	f.installer.Emit = func(event Event) {
		f.events = append(f.events, event)
		if event.Text == "Started background service (http://127.0.0.1:8765)" {
			if err := os.WriteFile(f.target(), changed, 0700); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := f.installer.Install(context.Background()); ErrorCode(err) != "permission_denied" {
		t.Fatal(err)
	}
	want := []Event{{"done", "Installed binary to ~/.local/bin/w8ro"}, {"done", "Updated PATH in ~/.zshrc"}, {"done", "Started background service (http://127.0.0.1:8765)"}}
	if !reflect.DeepEqual(f.events, want) {
		t.Fatalf("events=%#v", f.events)
	}
	raw, err := os.ReadFile(f.target())
	if err != nil || !bytes.Equal(raw, changed) {
		t.Fatal("final verification rolled back or removed target", err)
	}
	f.noStages()
	requireLifecycleAvailable(t, f.installer.Home)
}
