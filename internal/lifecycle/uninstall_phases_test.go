package lifecycle

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/localfs"
)

func TestUninstallOrderedEventsAndLeaseBoundaries(t *testing.T) {
	f := newUninstallFixture(t)
	f.remover.Yes, f.remover.Interactive = false, true
	var phases []string
	phase := func(name string) {
		t.Helper()
		requireLifecycleHeld(t, f.remover.Home)
		phases = append(phases, name)
	}
	f.remover.checkpoint = func(name string) error {
		if name == "lock" {
			phases = append(phases, name)
			return nil
		}
		phase(name)
		return nil
	}
	f.remover.Platforms = func(context.Context) ([]UninstallPlatform, error) {
		phase("platforms")
		return []UninstallPlatform{{ID: "a", Name: "Hermes", Misconfigured: true}, {ID: "b", Name: "OpenCode", Unknown: true}, {ID: "c", Name: "Unconnected"}}, nil
	}
	f.remover.DataPresence = func(context.Context, string) (bool, error) {
		if f.remover.BinaryGone {
			if _, err := os.Lstat(filepath.Join(f.remover.Home, ".local/bin/.w8ro.lock")); !os.IsNotExist(err) {
				t.Fatal("final observation preceded lock removal", err)
			}
			phases = append(phases, "final-presence")
		} else {
			phase("presence")
		}
		return true, nil
	}
	f.remover.Confirm = func(_ context.Context, prompt string) (bool, error) {
		phase("confirm")
		if prompt != "Disconnect Hermes and OpenCode from w8ro? [Y/n] " {
			t.Fatal(prompt)
		}
		return true, nil
	}
	f.remover.ConfirmData = func(context.Context, string) (bool, error) { phase("confirm-data"); return false, nil }
	disconnect := f.remover.Disconnect
	f.remover.Disconnect = func(ctx context.Context, id string) error {
		phase("disconnect:" + id)
		return disconnect(ctx, id)
	}
	service := f.remover.RemoveService
	f.remover.RemoveService = func(ctx context.Context) (bool, error) { phase("remove-service"); return service(ctx) }
	f.remover.RemoveBoot = func(_ context.Context, _ *localfs.LifecycleLease, emit func(Event)) {
		phase("boot")
		emit(Event{"warning", "SENTINEL_BOOT_WARNING"})
	}
	if err := f.remover.Uninstall(context.Background()); err != nil {
		t.Fatal(err)
	}
	wantPhases := []string{"recovery", "platforms", "presence", "confirm", "confirm-data", "question", "disconnect:a", "platform:a", "disconnect:b", "platform:b", "remove-service", "service", "boot", "path:.zshrc", "path:.bash_profile", "path:.bash_login", "path:.profile", "path:.bashrc", "path:w8ro.fish", "file:0", "file:1", "file:2", "file:3", "file:4", "file:5", "file:6", "binary", "lock", "final-presence"}
	if !reflect.DeepEqual(phases, wantPhases) {
		t.Fatalf("phases=%v", phases)
	}
	wantEvents := []Event{
		{"warning", "Hermes has a misconfigured w8ro connection."},
		{"warning", "Could not inspect OpenCode; disconnecting it may fail."},
		{"plan", "Will disconnect: Hermes and OpenCode"},
		{"plan", "Will remove the background service, PATH entries, and ~/.local/bin/w8ro."},
		{"plan", "You will be asked whether to delete accounts and settings in ~/.w8ro."},
		{"done", "Disconnected Hermes"}, {"done", "Disconnected OpenCode"},
		{"done", "Removed the background service"}, {"warning", "SENTINEL_BOOT_WARNING"},
		{"done", "Removed PATH from ~/.zshrc"}, {"done", "Removed PATH from ~/.bash_profile"},
		{"done", "Removed PATH from ~/.bash_login"}, {"done", "Removed PATH from ~/.profile"},
		{"done", "Removed PATH from ~/.bashrc"}, {"done", "Removed PATH from ~/.config/fish/conf.d/w8ro.fish"},
		{"done", "Removed local installation files"}, {"done", "Removed ~/.local/bin/w8ro"},
		{"done", "Kept accounts and settings in ~/.w8ro"},
	}
	if !reflect.DeepEqual(f.events, wantEvents) {
		t.Fatalf("events=%#v", f.events)
	}
	f.checkData(t)
	f.events = nil
	f.remover.KeepConnections, f.remover.Yes = true, true
	f.remover.checkpoint, f.remover.RemoveBoot = nil, nil
	if err := f.remover.Uninstall(context.Background()); err != nil {
		t.Fatal("repeat", err)
	}
	wantRepeat := []Event{{"plan", "Platform connections will be kept."}, {"plan", "Will remove the background service, PATH entries, and ~/.local/bin/w8ro."}, {"plan", "Accounts and settings in ~/.w8ro will be kept."}, {"done", "Kept platform connections"}, {"done", "The background service was already removed"}, {"done", "~/.local/bin/w8ro was already removed"}, {"done", "Kept accounts and settings in ~/.w8ro"}}
	if !reflect.DeepEqual(f.events, wantRepeat) {
		t.Fatalf("repeat events=%#v", f.events)
	}
}

func TestUninstallGuardAndQuestionFailuresReleaseLease(t *testing.T) {
	for _, kind := range []string{"missing-platform", "unknown-platform", "canceled-platform", "missing-service", "missing-platforms", "missing-disconnect", "invalid-metadata", "invalid-header", "detection-error", "detection-canceled", "detection-operation-canceled", "missing-confirm", "failed-confirm", "missing-data-confirm", "data-confirm-canceled"} {
		t.Run(kind, func(t *testing.T) {
			f := newUninstallFixture(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			want, reason := "uninstall_blocked", ""
			switch kind {
			case "missing-platform":
				f.remover.PlatformAdmission = nil
				want = "unsupported_platform"
			case "unknown-platform":
				f.remover.PlatformAdmission = func(context.Context) error { return errors.New("SENTINEL_ADMISSION") }
				want = "unsupported_platform"
			case "canceled-platform":
				f.remover.PlatformAdmission = func(context.Context) error { cancel(); return failure("unsupported_platform") }
				want = "interrupted"
			case "missing-service":
				f.remover.RemoveService = nil
			case "missing-platforms":
				f.remover.Platforms = nil
				reason = "platform_detection"
			case "missing-disconnect":
				f.remover.Disconnect = nil
				reason = "platform_detection"
			case "invalid-metadata", "invalid-header":
				mode, raw := os.FileMode(0755), binaryFixture()
				if kind == "invalid-header" {
					mode, raw = 0700, []byte("SENTINEL_FOREIGN_BINARY")
				}
				path := filepath.Join(f.remover.Home, ".local/bin/w8ro")
				if err := os.WriteFile(path, raw, mode); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(path, mode); err != nil {
					t.Fatal(err)
				}
				if kind == "invalid-header" {
					want = "installed_invalid"
				}
			case "detection-error", "detection-canceled", "detection-operation-canceled":
				reason = "platform_detection"
				if kind != "detection-error" {
					want, reason = "interrupted", ""
				}
				f.remover.Platforms = func(context.Context) ([]UninstallPlatform, error) {
					if kind == "detection-operation-canceled" {
						cancel()
						return nil, errors.New("SENTINEL_DETECTION")
					}
					if kind == "detection-canceled" {
						return nil, context.Canceled
					}
					return nil, errors.New("SENTINEL_DETECTION")
				}
			case "missing-confirm", "failed-confirm", "missing-data-confirm", "data-confirm-canceled":
				f.remover.Yes, f.remover.Interactive = false, true
				reason = "confirmation"
				f.remover.Confirm = nil
				if kind == "failed-confirm" {
					f.remover.Confirm = func(context.Context, string) (bool, error) { return false, errors.New("SENTINEL_ANSWER") }
				}
				if strings.Contains(kind, "data-confirm") {
					f.remover.KeepConnections = true
					f.remover.ConfirmData = nil
					if kind == "data-confirm-canceled" {
						want, reason = "interrupted", ""
						f.remover.ConfirmData = func(context.Context, string) (bool, error) { return false, context.Canceled }
					}
				}
			}
			err := f.remover.Uninstall(ctx)
			if ErrorCode(err) != want || f.remover.BlockReason != reason || f.remover.BinaryGone {
				t.Fatalf("code=%s reason=%s binary-gone=%v, want %s %s", ErrorCode(err), f.remover.BlockReason, f.remover.BinaryGone, want, reason)
			}
			if !f.service || !f.connected["a"] || !f.connected["b"] {
				t.Fatal("early rejection changed service or platforms")
			}
			raw, err := os.ReadFile(filepath.Join(f.remover.Home, ".zshrc"))
			if err != nil || string(raw) != "before\n"+ShellPathBlock+"after\n" {
				t.Fatal("early rejection changed PATH", err)
			}
			f.checkData(t)
			requireLifecycleAvailable(t, f.remover.Home)
		})
	}
}

func TestUninstallBootCancellationKeepsCompletedRemoval(t *testing.T) {
	for _, kind := range []string{"signal", "deadline"} {
		t.Run(kind, func(t *testing.T) {
			f := newUninstallFixture(t)
			ctx, signals := NewSignalContext(context.Background())
			defer signals.Cancel()
			deadline := &installDeadlineContext{Context: ctx}
			f.remover.RemoveBoot = func(step context.Context, _ *localfs.LifecycleLease, emit func(Event)) {
				requireLifecycleHeld(t, f.remover.Home)
				if f.service || f.connected["a"] || f.connected["b"] {
					t.Fatal("boot preceded platform or service removal")
				}
				if kind == "signal" {
					signals.Receive()
					signals.Receive()
					if step.Err() != nil {
						t.Fatal("boot signal was not deferred")
					}
				} else {
					deadline.expired.Store(true)
				}
				emit(Event{"warning", "SENTINEL_BOOT_WARNING"})
			}
			err := f.remover.Uninstall(deadline)
			wantErr := context.Canceled
			if kind == "deadline" {
				wantErr = context.DeadlineExceeded
			}
			if !errors.Is(err, wantErr) || f.remover.BlockReason != "" || f.remover.RecoveryError || f.remover.BinaryGone {
				t.Fatal("boot cancellation facts changed", err, f.remover.BlockReason)
			}
			if f.events[len(f.events)-1] != (Event{"warning", "SENTINEL_BOOT_WARNING"}) {
				t.Fatalf("work continued after boot cancellation: %#v", f.events)
			}
			raw, err := os.ReadFile(filepath.Join(f.remover.Home, ".zshrc"))
			if err != nil || !bytes.Contains(raw, []byte(ShellPathBlock)) {
				t.Fatal("PATH changed after boot cancellation", err)
			}
			if _, err := os.Stat(filepath.Join(f.remover.Home, ".local/bin/w8ro")); err != nil {
				t.Fatal("binary removed after boot cancellation", err)
			}
			f.checkData(t)
			requireLifecycleAvailable(t, f.remover.Home)
		})
	}
}

func TestUninstallBinaryRevalidationPreservesChangedTarget(t *testing.T) {
	f := newUninstallFixture(t)
	target := filepath.Join(f.remover.Home, ".local/bin/w8ro")
	changed := append(binaryFixture(), 'X')
	f.remover.checkpoint = func(point string) error {
		if point == "service" {
			return os.WriteFile(target, changed, 0700)
		}
		return nil
	}
	if err := f.remover.Uninstall(context.Background()); ErrorCode(err) != "uninstall_blocked" || f.remover.BinaryGone {
		t.Fatal("changed binary passed final revalidation", err)
	}
	raw, err := os.ReadFile(target)
	if err != nil || !bytes.Equal(raw, changed) {
		t.Fatal("changed target removed", err)
	}
	for _, event := range f.events {
		if event.Text == "Removed ~/.local/bin/w8ro" || event.Text == "Kept accounts and settings in ~/.w8ro" {
			t.Fatal("failure emitted success tail", event)
		}
	}
	if f.service || f.connected["a"] || f.connected["b"] {
		t.Fatal("binary revalidation rolled back completed removal")
	}
	f.checkData(t)
	requireLifecycleAvailable(t, f.remover.Home)
}

func TestUninstallPlanDataLinePromptingVsNonPrompting(t *testing.T) {
	tests := []struct {
		name       string
		yes        bool
		purge      bool
		dataAbsent bool
		want       string
	}{
		{
			name: "interactive prompt",
			want: "You will be asked whether to delete accounts and settings in ~/.w8ro.",
		},
		{
			name: "yes without purge keeps data",
			yes:  true,
			want: "Accounts and settings in ~/.w8ro will be kept.",
		},
		{
			name:  "purge deletes data",
			purge: true,
			want:  "Accounts and settings in ~/.w8ro will be deleted.",
		},
		{
			name:  "yes with purge deletes data",
			yes:   true,
			purge: true,
			want:  "Accounts and settings in ~/.w8ro will be deleted.",
		},
		{
			name:       "data absent omits data plan line",
			dataAbsent: true,
			want:       "",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var events []Event
			remover := Uninstaller{
				Yes:        tc.yes,
				Purge:      tc.purge,
				DataAbsent: tc.dataAbsent,
				Emit:       func(e Event) { events = append(events, e) },
			}
			remover.emitUninstallPlan(nil, "")
			if tc.want == "" {
				if len(events) != 2 {
					t.Fatalf("events = %#v, want 2 plan lines without data line", events)
				}
				return
			}
			if len(events) != 3 || events[2] != (Event{Kind: "plan", Text: tc.want}) {
				t.Fatalf("events = %#v, want 3rd plan line %q", events, tc.want)
			}
		})
	}
}
