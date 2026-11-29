package lifecycle

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	w8runtime "github.com/abenzerps/w8ro/internal/runtime"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/localfs"
)

type uninstallFixture struct {
	remover   Uninstaller
	events    []Event
	connected map[string]bool
	service   bool
	state     []byte
}

func newUninstallFixture(t *testing.T) *uninstallFixture {
	t.Helper()
	installed := newFixture(t)
	installed.installed(binaryFixture(), 0700)
	f := &uninstallFixture{connected: map[string]bool{"a": true, "b": true}, service: true, state: []byte("SENTINEL_ACCOUNTS_AND_SETTINGS")}
	home := installed.installer.Home
	write := func(name, data string, mode os.FileMode) {
		t.Helper()
		path := filepath.Join(home, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), mode); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{".w8ro.previous", ".w8ro.previous.new", "..w8ro.txn.tmp-" + strings.Repeat("a", 32), ".w8ro.stage.sentinel"} {
		write(".local/bin/"+name, "installation", 0600)
	}
	write(".w8ro-install.sentinel/nested/w8ro", "bootstrap", 0700)
	write(".local/bin/.w8ro-maintenance.sentinel", "FOREIGN", 0600)
	write(".local/bin/other", "FOREIGN", 0600)
	write(".w8ro/state.json", string(f.state), 0600)
	for _, name := range []string{".zshrc", ".bash_profile", ".bash_login", ".profile", ".bashrc"} {
		write(name, "before\n"+ShellPathBlock+"after\n", 0644)
	}
	write(".config/fish/conf.d/w8ro.fish", FishPathBlock, 0600)
	f.remover = Uninstaller{Home: home, Platform: installed.installer.Platform, UID: os.Geteuid(), Yes: true, PathEnvironment: installed.installer.PathEnvironment,
		Engine: *installed.installer.replacement(), Run: installed.installer.Run,
		PlatformAdmission: func(context.Context) error { return nil },
		Platforms: func(context.Context) ([]UninstallPlatform, error) {
			return []UninstallPlatform{{ID: "a", Name: "Hermes", Connected: f.connected["a"]}, {ID: "b", Name: "OpenCode", Connected: f.connected["b"]}}, nil
		},
		Disconnect:    func(_ context.Context, id string) error { f.connected[id] = false; return nil },
		ConfirmData:   func(context.Context, string) (bool, error) { return false, nil },
		RemoveService: func(context.Context) (bool, error) { old := f.service; f.service = false; return old, nil },
		Emit:          func(e Event) { f.events = append(f.events, e) },
	}
	return f
}
func (f *uninstallFixture) checkData(t *testing.T) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(f.remover.Home, ".w8ro/state.json"))
	if err != nil || !bytes.Equal(raw, f.state) {
		t.Fatal("account data changed")
	}
	for _, name := range []string{"other", ".w8ro-maintenance.sentinel"} {
		raw, err = os.ReadFile(filepath.Join(f.remover.Home, ".local/bin", name))
		if err != nil || string(raw) != "FOREIGN" {
			t.Fatalf("foreign entry %s changed", name)
		}
	}
}
func TestUninstallPreservesDataAndConverges(t *testing.T) {
	f := newUninstallFixture(t)
	if err := f.remover.Uninstall(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.checkData(t)
	if f.service || f.connected["a"] || f.connected["b"] {
		t.Fatal("connections/service remain")
	}
	for _, name := range []string{".local/bin/w8ro", ".local/bin/.w8ro.lock", ".w8ro-install.sentinel", ".config/fish/conf.d/w8ro.fish"} {
		if _, err := os.Lstat(filepath.Join(f.remover.Home, name)); !os.IsNotExist(err) {
			t.Fatalf("remained: %s %v", name, err)
		}
	}
	for _, name := range []string{".zshrc", ".bash_profile", ".bash_login", ".profile", ".bashrc"} {
		raw, err := os.ReadFile(filepath.Join(f.remover.Home, name))
		if err != nil || string(raw) != "before\nafter\n" {
			t.Fatalf("PATH bytes %s", name)
		}
	}
	if err := f.remover.Uninstall(context.Background()); err != nil {
		t.Fatal("repeat", err)
	}
	f.checkData(t)
}
func TestUninstallEveryCheckpointResumes(t *testing.T) {
	t.Parallel()
	base := newUninstallFixture(t)
	var checkpoints []string
	base.remover.checkpoint = func(name string) error { checkpoints = append(checkpoints, name); return nil }
	if err := base.remover.Uninstall(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, point := range checkpoints {
		for _, fault := range []string{"signal", "io"} {
			t.Run(point+"/"+fault, func(t *testing.T) {
				t.Parallel()
				f := newUninstallFixture(t)
				ctx, guard := NewSignalContext(context.Background())
				defer guard.Cancel()
				reached := false
				f.remover.checkpoint = func(name string) error {
					if name != point {
						return nil
					}
					reached = true
					if fault == "signal" {
						guard.Receive()
						return context.Canceled
					}
					return errors.New("sentinel IO boundary")
				}
				if err := f.remover.Uninstall(ctx); err == nil || !reached {
					t.Fatalf("checkpoint %s: %v", point, err)
				}
				f.checkData(t)
				f.remover.checkpoint = nil
				if err := f.remover.Uninstall(context.Background()); err != nil {
					t.Fatal("resume", err)
				}
				f.checkData(t)
				if f.service {
					t.Fatal("service remained")
				}
			})
		}
	}
}
func TestUninstallStepDefersAllSignals(t *testing.T) {
	for _, step := range []string{"platform", "service"} {
		t.Run(step, func(t *testing.T) {
			f := newUninstallFixture(t)
			ctx, guard := NewSignalContext(context.Background())
			defer guard.Cancel()
			signal := func() {
				guard.Receive()
				guard.Receive()
				if ctx.Err() != nil {
					t.Fatal("step interrupted")
				}
			}
			if step == "platform" {
				original := f.remover.Disconnect
				f.remover.Disconnect = func(ctx context.Context, id string) error { signal(); return original(ctx, id) }
			} else {
				original := f.remover.RemoveService
				f.remover.RemoveService = func(ctx context.Context) (bool, error) { signal(); return original(ctx) }
			}
			if err := f.remover.Uninstall(ctx); !errors.Is(err, context.Canceled) {
				t.Fatalf("%v", err)
			}
			f.checkData(t)
			if _, err := os.Stat(filepath.Join(f.remover.Home, ".local/bin/w8ro")); err != nil {
				t.Fatal("binary removed after interruption")
			}
		})
	}
}
func TestUninstallStopsBeforeLaterSteps(t *testing.T) {
	for _, kind := range []string{"root", "platform-admission", "terminal", "invalid-binary", "unsafe", "recovery", "platform", "service", "question"} {
		t.Run(kind, func(t *testing.T) {
			f := newUninstallFixture(t)
			before, _ := os.ReadFile(filepath.Join(f.remover.Home, ".zshrc"))
			switch kind {
			case "root":
				f.remover.UID = 0
			case "platform-admission":
				f.remover.PlatformAdmission = func(context.Context) error { return failure("unsupported_platform") }
			case "terminal":
				f.remover.Yes = false
			case "invalid-binary":
				f.remover.Run = func(context.Context, string, []string) ([]byte, int, error) { return []byte("foreign"), 0, nil }
			case "unsafe":
				if err := os.Chmod(filepath.Join(f.remover.Home, ".local/bin/.w8ro.previous"), 0644); err != nil {
					t.Fatal(err)
				}
			case "recovery":
				if err := os.WriteFile(filepath.Join(f.remover.Home, ".local/bin/.w8ro.txn"), []byte("invalid"), 0600); err != nil {
					t.Fatal(err)
				}
			case "platform":
				f.remover.Disconnect = func(_ context.Context, id string) error {
					if id == "b" {
						return errors.New("sentinel")
					}
					f.connected[id] = false
					return nil
				}
			case "service":
				f.remover.RemoveService = func(context.Context) (bool, error) { return false, errors.New("sentinel") }
			case "question":
				f.remover.Yes = false
				f.remover.Interactive = true
				f.remover.Confirm = func(context.Context, string) (bool, error) { return false, context.Canceled }
			}
			err := f.remover.Uninstall(context.Background())
			if err == nil {
				t.Fatal("failure accepted")
			}
			after, _ := os.ReadFile(filepath.Join(f.remover.Home, ".zshrc"))
			if !bytes.Equal(before, after) {
				t.Fatal("PATH changed after early failure")
			}
			if !f.service {
				t.Fatal("service changed")
			}
			f.checkData(t)
			if kind == "platform" && (f.connected["a"] || !f.connected["b"] || f.remover.StoppedPlatform != "OpenCode") {
				t.Fatal("platform stop boundary")
			}
		})
	}
}
func TestUninstallKeepNoAndQuestionCancellation(t *testing.T) {
	for _, kind := range []string{"keep", "no", "interrupt"} {
		t.Run(kind, func(t *testing.T) {
			f := newUninstallFixture(t)
			f.remover.Yes = false
			f.remover.Interactive = true
			calls := 0
			f.remover.KeepConnections = kind == "keep"
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			f.remover.Confirm = func(_ context.Context, prompt string) (bool, error) {
				calls++
				if prompt != "Disconnect Hermes and OpenCode from w8ro? [Y/n] " {
					t.Fatal(prompt)
				}
				if kind == "interrupt" {
					cancel()
					return false, ctx.Err()
				}
				return false, nil
			}
			err := f.remover.Uninstall(ctx)
			if (kind == "interrupt") != errors.Is(err, context.Canceled) {
				t.Fatalf("%v", err)
			}
			if !reflect.DeepEqual(f.connected, map[string]bool{"a": true, "b": true}) {
				t.Fatal("connections changed")
			}
			if (kind == "keep" && calls != 0) || (kind != "keep" && calls != 1) {
				t.Fatal("prompt count", calls)
			}
			if kind == "interrupt" && !f.service {
				t.Fatal("service changed during question")
			}
			f.checkData(t)
		})
	}
}
func TestUninstallBusyHasNoEffects(t *testing.T) {
	f := newUninstallFixture(t)
	lease, err := localfs.LockLifecycle(context.Background(), f.remover.Home)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	if err := f.remover.Uninstall(context.Background()); ErrorCode(err) != "busy" {
		t.Fatal(err)
	}
	f.checkData(t)
}

func TestRemovePathBlockExactBoundary(t *testing.T) {
	for _, raw := range []string{"before\n" + ShellPathBlock + "after", strings.ReplaceAll(ShellPathBlock, "\n", "\r\n"), ShellPathBlock + ShellPathBlock, strings.TrimSuffix(ShellPathBlock, "\n"), "foreign\n"} {
		out, err := removePathBlock([]byte(raw), true)
		valid := raw == "before\n"+ShellPathBlock+"after" || raw == "foreign\n"
		if (err == nil) != valid {
			t.Fatalf("valid=%v: %v", valid, err)
		}
		if valid && string(out) != strings.Replace(raw, ShellPathBlock, "", 1) {
			t.Fatal("unowned bytes changed")
		}
	}
}

func TestUninstallRecoversBeforeQuestion(t *testing.T) {
	for _, cancelQuestion := range []bool{false, true} {
		t.Run(map[bool]string{true: "cancel", false: "continue"}[cancelQuestion], func(t *testing.T) {
			f := newUninstallFixture(t)
			ctx, guard := NewSignalContext(context.Background())
			defer guard.Cancel()
			lease, err := Acquire(ctx, f.remover.Home)
			if err != nil {
				t.Fatal(err)
			}
			from := sha256.Sum256(binaryFixture())
			to := sha256.Sum256([]byte("SENTINEL_NEW_BINARY"))
			enablement := w8runtime.Enablement("")
			if f.remover.Platform == "linux/amd64" {
				enablement = w8runtime.EnablementDisabled
			}
			record := transaction{Schema: 1, Prior: transactionPrior{w8runtime.StatusNotInstalled, enablement}, From: installedRecord{digestText(from), "v0.0.0-dev", "dev", false}, To: binaryRecord{digestText(to), "v1.1.0", "to"}, Stage: ".w8ro.stage." + strings.Repeat("a", 32), StartedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Format(time.RFC3339Nano)}
			if _, err := lease.WriteTransaction(ctx, encodeTransaction(record)); err != nil {
				t.Fatal(err)
			}
			if err := lease.Close(); err != nil {
				t.Fatal(err)
			}
			if cancelQuestion {
				f.remover.Yes = false
				f.remover.Interactive = true
				f.remover.Confirm = func(context.Context, string) (bool, error) { guard.Receive(); return false, ctx.Err() }
			}
			err = f.remover.Uninstall(ctx)
			if cancelQuestion != errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(f.remover.Home, ".local/bin/.w8ro.txn")); !os.IsNotExist(err) {
				t.Fatal("pending transaction remained")
			}
			recovered := false
			for _, event := range f.events {
				if strings.HasPrefix(event.Text, "Recovered the interrupted update;") {
					recovered = true
				}
			}
			if !recovered {
				t.Fatal("recovery output missing")
			}
			if cancelQuestion && (!f.service || !f.connected["a"]) {
				t.Fatal("uninstall proceeded after question cancel")
			}
			f.checkData(t)
		})
	}
}

func TestUninstallFailureWinsOverDeferredSignal(t *testing.T) {
	f := newUninstallFixture(t)
	ctx, guard := NewSignalContext(context.Background())
	defer guard.Cancel()
	f.remover.RemoveService = func(context.Context) (bool, error) {
		guard.Receive()
		return false, errors.New("SENTINEL_SERVICE_FAILURE")
	}
	if err := f.remover.Uninstall(ctx); ErrorCode(err) != "service_failed" {
		t.Fatal(err)
	}
	f.checkData(t)
}

func TestUninstallKeepConnectionsDoesNotRequirePlatformPorts(t *testing.T) {
	fixture := newUninstallFixture(t)
	fixture.remover.KeepConnections = true
	fixture.remover.Platforms, fixture.remover.Disconnect = nil, nil
	if err := fixture.remover.Uninstall(context.Background()); err != nil {
		t.Fatal(err)
	}
	if fixture.service || !fixture.connected["a"] || !fixture.connected["b"] {
		t.Fatal("keep changed connections or failed to remove service")
	}
	fixture.checkData(t)
}

func TestUninstallPathMissingZdotdirIsSilent(t *testing.T) {
	for _, kind := range []string{"missing", "symlink", "unsafe-parent"} {
		t.Run(kind, func(t *testing.T) {
			home := t.TempDir()
			config := filepath.Join(home, ".config")
			directory := filepath.Join(config, "zsh")
			if kind != "missing" {
				if err := os.Mkdir(config, 0700); err != nil {
					t.Fatal(err)
				}
			}
			if kind == "symlink" {
				if err := os.Symlink("absent-target", directory); err != nil {
					t.Fatal(err)
				}
			}
			if kind == "unsafe-parent" {
				if err := os.Chmod(config, 0777); err != nil {
					t.Fatal(err)
				}
			}
			var events []Event
			remover := Uninstaller{Home: home, Platform: "linux/amd64", PathEnvironment: PathEnvironment{ZDOTDIRSet: true, ZDOTDIR: directory, GlobalZshenv: func(string) (bool, error) { return false, nil }}, Emit: func(e Event) { events = append(events, e) }}
			if err := remover.removePath(context.Background()); err != nil {
				t.Fatal(err)
			}
			warnings := 0
			for _, event := range events {
				if event.Kind == "warning" {
					warnings++
				}
			}
			if (warnings == 0) != (kind == "missing") {
				t.Fatalf("%s events=%+v", kind, events)
			}
		})
	}
}

func TestUninstallPathWarningsKeepPermissionFailures(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, ".config", "zsh", ".zshrc")
	_, missing := localfs.UpdateLifecyclePath(context.Background(), path, "", removePathBlock)
	if !errors.Is(missing, fs.ErrNotExist) {
		t.Fatal("missing-parent fixture did not fail as absent")
	}
	for _, tt := range []struct {
		name string
		err  error
		warn bool
	}{
		{"absent", fmt.Errorf("wrapped: %w", missing), false},
		{"foreign-owner", fmt.Errorf("wrapped: %w", &fs.PathError{Op: "open", Path: path, Err: fs.ErrPermission}), true},
		{"unsafe-parent", errors.New("unsafe fixture parent"), true},
		{"none", nil, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var events []Event
			remover := Uninstaller{Home: home, Emit: func(e Event) { events = append(events, e) }}
			remover.warnPathFailure(path, tt.err)
			if !tt.warn {
				if len(events) != 0 {
					t.Fatalf("unexpected warning %+v", events)
				}
				return
			}
			want := Event{Kind: "warning", Text: "Kept changed or unsafe PATH configuration in ~/.config/zsh/.zshrc; remove the w8ro block manually."}
			if len(events) != 1 || events[0] != want {
				t.Fatalf("events=%+v want=%+v", events, want)
			}
		})
	}
}

type triggerableErrorContext struct {
	context.Context
	mu   sync.Mutex
	err  error
	done chan struct{}
}

func newTriggerableErrorContext(parent context.Context) *triggerableErrorContext {
	return &triggerableErrorContext{
		Context: parent,
		done:    make(chan struct{}),
	}
}

func (c *triggerableErrorContext) trigger(err error) {
	c.mu.Lock()
	if c.err == nil {
		c.err = err
		close(c.done)
	}
	c.mu.Unlock()
}

func (c *triggerableErrorContext) Done() <-chan struct{} {
	return c.done
}

func (c *triggerableErrorContext) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return c.err
	}
	return c.Context.Err()
}

func TestUninstallSucceedsWithManyUnrelatedFilesAndMapsPlanRemovalCancellation(t *testing.T) {
	t.Run("end_to_end_with_over_4096_unrelated_home_and_bin_files", func(t *testing.T) {
		f := newUninstallFixture(t)
		home := f.remover.Home
		bin := filepath.Join(home, ".local/bin")
		const unrelatedCount = 4100
		for i := range unrelatedCount {
			name := fmt.Sprintf("user-unrelated-%04d", i)
			if err := os.WriteFile(filepath.Join(home, name), []byte("h"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(bin, name), []byte("b"), 0o600); err != nil {
				t.Fatal(err)
			}
		}

		if err := f.remover.Uninstall(context.Background()); err != nil {
			t.Fatalf("Uninstall() with >4096 unrelated files error = %v", err)
		}
		f.checkData(t)
		for _, removed := range []string{".local/bin/w8ro", ".local/bin/.w8ro.lock", ".local/bin/.w8ro.previous", ".local/bin/.w8ro.stage.sentinel", ".w8ro-install.sentinel"} {
			if _, err := os.Lstat(filepath.Join(home, removed)); !os.IsNotExist(err) {
				t.Fatalf("expected %s to be removed: %v", removed, err)
			}
		}
		for _, i := range []int{0, 2048, unrelatedCount - 1} {
			name := fmt.Sprintf("user-unrelated-%04d", i)
			rawHome, err := os.ReadFile(filepath.Join(home, name))
			if err != nil || string(rawHome) != "h" {
				t.Fatalf("home unrelated file %s altered: %q %v", name, rawHome, err)
			}
			rawBin, err := os.ReadFile(filepath.Join(bin, name))
			if err != nil || string(rawBin) != "b" {
				t.Fatalf("bin unrelated file %s altered: %q %v", name, rawBin, err)
			}
		}
	})

	t.Run("plan_removal_canceled_maps_to_interrupted", func(t *testing.T) {
		f := newUninstallFixture(t)
		ctx := newTriggerableErrorContext(context.Background())
		f.remover.checkpoint = func(name string) error {
			if name == "recovery" {
				ctx.trigger(context.Canceled)
			}
			return nil
		}
		err := f.remover.Uninstall(ctx)
		if ErrorCode(err) != "interrupted" || !errors.Is(err, context.Canceled) {
			t.Fatalf("PlanRemoval canceled error = %v (code=%q); want code=%q wrapping context.Canceled", err, ErrorCode(err), "interrupted")
		}
		f.checkData(t)
		if !f.service {
			t.Fatal("service mutated after PlanRemoval cancellation")
		}
	})

	t.Run("plan_removal_deadline_exceeded_preserves_cause", func(t *testing.T) {
		f := newUninstallFixture(t)
		ctx := newTriggerableErrorContext(context.Background())
		f.remover.checkpoint = func(name string) error {
			if name == "recovery" {
				ctx.trigger(context.DeadlineExceeded)
			}
			return nil
		}
		err := f.remover.Uninstall(ctx)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("PlanRemoval deadline error = %v; want errors.Is(err, context.DeadlineExceeded)", err)
		}
		f.checkData(t)
		if !f.service {
			t.Fatal("service mutated after PlanRemoval deadline exceeded")
		}
	})
}
