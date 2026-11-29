package lifecycle

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/localfs"

	w8runtime "github.com/abenzerps/w8ro/internal/runtime"
)

func TestUninstallPurgeOrderingAndRuntimeProof(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"absent", "running", "unknown", "timeout", "foreign", "starting", "degraded", "ready", "second-status", "probe-cancel", "missing-service", "missing-probe"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			f := newUninstallFixture(t)
			f.remover.Purge = true
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			service := &uninstallProofService{fakeService: *f.remover.Engine.Service.(*fakeService)}
			f.remover.Engine.Service = service
			var order []string
			service.observe = func(ctx context.Context) error {
				if f.service {
					t.Fatal("proof before service removal")
				}
				if _, bounded := ctx.Deadline(); !bounded {
					t.Fatal("unbounded proof")
				}
				order = append(order, "status")
				if kind == "second-status" && len(order) == 3 {
					service.status.Lifecycle = w8runtime.StatusInstalledLoadedRunning
				}
				if kind == "unknown" {
					return errors.New("SENTINEL_STATUS")
				}
				return nil
			}
			if kind == "running" {
				service.status.Lifecycle = w8runtime.StatusInstalledLoadedRunning
			}
			f.remover.Engine.Probe = func(context.Context) Health {
				order = append(order, "probe")
				if kind == "probe-cancel" {
					cancel()
				}
				switch kind {
				case "timeout", "foreign":
					return Health{}
				case "starting":
					return Health{Valid: true, Starting: true}
				case "degraded":
					return Health{Valid: true}
				case "ready":
					return Health{Valid: true, Ready: true, Serving: true}
				}
				return Health{Refused: true}
			}
			if kind == "missing-service" {
				f.remover.Engine.Service = nil
			}
			if kind == "missing-probe" {
				f.remover.Engine.Probe = nil
			}
			err := f.remover.Uninstall(ctx)
			if kind == "absent" {
				if err != nil || !f.remover.DataRemoved {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(order, []string{"status", "probe", "status"}) {
					t.Fatal(order)
				}
				if _, err := os.Lstat(filepath.Join(f.remover.Home, ".w8ro")); !os.IsNotExist(err) {
					t.Fatal("data remains")
				}
				texts := []string{}
				for _, event := range f.events {
					texts = append(texts, event.Text)
				}
				joined := strings.Join(texts, "\n")
				if strings.Index(joined, "Removed accounts") > strings.Index(joined, "Removed PATH") {
					t.Fatal("late data step")
				}
			} else {
				if kind == "probe-cancel" {
					if !errors.Is(err, context.Canceled) {
						t.Fatal(err)
					}
				} else if ErrorCode(err) != "uninstall_blocked" {
					t.Fatal(err)
				}
				f.checkData(t)
				if _, err := os.Stat(filepath.Join(f.remover.Home, ".local/bin/w8ro")); err != nil {
					t.Fatal("binary removed")
				}
			}
		})
	}
}

type uninstallProofService struct {
	fakeService
	observe func(context.Context) error
}

func (s *uninstallProofService) Status(ctx context.Context) (w8runtime.StatusReport, error) {
	return s.status, s.observe(ctx)
}

func TestUninstallPurgePreflightAndQuestions(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"yes", "keep", "none", "data-no", "data-invalid", "data-cancel", "foreign"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			f := newUninstallFixture(t)
			f.remover.Yes = false
			f.remover.Interactive = true
			f.remover.KeepConnections = kind == "keep"
			if kind == "none" {
				f.connected = map[string]bool{}
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var questions []string
			f.remover.Confirm = func(_ context.Context, prompt string) (bool, error) {
				questions = append(questions, "platform")
				return true, nil
			}
			f.remover.ConfirmData = func(_ context.Context, prompt string) (bool, error) {
				questions = append(questions, "data")
				if !f.service {
					t.Fatal("service changed before second answer")
				}
				if prompt != "Also delete your accounts and settings in ~/.w8ro? This cannot be undone. [y/N] " {
					t.Fatal(prompt)
				}
				if kind == "data-cancel" {
					cancel()
					return false, ctx.Err()
				}
				if kind == "data-invalid" {
					return false, errors.New("SENTINEL_ANSWER")
				}
				return kind != "data-no", nil
			}
			if kind == "foreign" {
				if err := os.WriteFile(filepath.Join(f.remover.Home, ".w8ro/foreign"), nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			err := f.remover.Uninstall(ctx)
			want := []string{"platform", "data"}
			if kind == "keep" || kind == "none" {
				want = []string{"data"}
			}
			if !reflect.DeepEqual(questions, want) {
				t.Fatal(questions)
			}
			if kind == "foreign" || kind == "data-invalid" || kind == "data-cancel" {
				if err == nil || !f.service || !f.connected["a"] {
					t.Fatal("early failure mutated uninstall targets", err)
				}
				f.checkData(t)
			} else if err != nil {
				t.Fatal(err)
			} else if kind == "data-no" {
				f.checkData(t)
			} else if !f.remover.DataRemoved {
				t.Fatal("data remained")
			}
		})
	}
}

func TestUninstallPurgeEveryCheckpointResumes(t *testing.T) {
	t.Parallel()
	base := newUninstallFixture(t)
	base.remover.Purge = true
	var points []string
	base.remover.checkpoint = func(name string) error { points = append(points, name); return nil }
	if err := base.remover.Uninstall(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, point := range points {
		t.Run(point, func(t *testing.T) {
			t.Parallel()
			f := newUninstallFixture(t)
			f.remover.Purge = true
			f.remover.checkpoint = func(name string) error {
				if name == point {
					return context.Canceled
				}
				return nil
			}
			if err := f.remover.Uninstall(context.Background()); !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
			f.remover.checkpoint = nil
			if err := f.remover.Uninstall(context.Background()); err != nil {
				t.Fatal(err)
			}
			if !f.remover.DataRemoved || !f.remover.BinaryGone {
				t.Fatal("incomplete resume")
			}
		})
	}
}

func TestUninstallPresenceAppearanceAndConsent(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"absent", "appears", "disappears", "unknown", "final-error", "purge-absent", "purge-appears"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			f := newUninstallFixture(t)
			root := filepath.Join(f.remover.Home, ".w8ro")
			initialAbsent := kind != "disappears" && kind != "unknown"
			if initialAbsent {
				if err := os.Remove(filepath.Join(root, "state.json")); err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(root); err != nil {
					t.Fatal(err)
				}
			}
			f.remover.Yes, f.remover.Interactive, f.remover.KeepConnections = false, true, true
			f.remover.Purge = strings.HasPrefix(kind, "purge-")
			questions := 0
			f.remover.ConfirmData = func(context.Context, string) (bool, error) { questions++; return false, nil }
			probes := 0
			f.remover.DataPresence = func(ctx context.Context, home string) (bool, error) {
				probes++
				if _, ok := ctx.Deadline(); !ok {
					t.Fatal("presence lacks deadline")
				}
				if kind == "unknown" || (kind == "final-error" && probes == 2) {
					return false, errors.New("SENTINEL_PROBE_FAILURE")
				}
				return localfs.UninstallDataPresent(ctx, home)
			}
			f.remover.Platforms = func(context.Context) ([]UninstallPlatform, error) {
				t.Fatal("keep inspected platforms")
				return nil, nil
			}
			f.remover.checkpoint = func(point string) error {
				if point == "question" {
					switch kind {
					case "appears", "purge-appears":
						if err := os.Mkdir(root, 0700); err != nil {
							return err
						}
						return os.WriteFile(filepath.Join(root, "state.json"), []byte("SENTINEL_NEW_ROOT"), 0600)
					case "disappears":
						if err := os.Remove(filepath.Join(root, "state.json")); err != nil {
							return err
						}
						return os.Remove(root)
					}
				}
				return nil
			}
			if err := f.remover.Uninstall(context.Background()); err != nil {
				t.Fatal(err)
			}
			if probes != 2 {
				t.Fatalf("presence calls=%d", probes)
			}
			wantQuestions := 0
			if kind == "disappears" || kind == "unknown" {
				wantQuestions = 1
			}
			if questions != wantQuestions {
				t.Fatalf("data questions=%d want=%d", questions, wantQuestions)
			}
			var texts []string
			for _, event := range f.events {
				texts = append(texts, event.Text)
			}
			text := strings.Join(texts, "\n")
			wantKept := kind == "appears" || kind == "unknown" || kind == "final-error"
			if strings.Contains(text, "Kept accounts and settings") != wantKept {
				t.Fatal("wrong kept fact", text)
			}
			if initialAbsent && strings.Contains(text, "Accounts and settings in ~/.w8ro will be") {
				t.Fatal("invented data plan", text)
			}
			if f.remover.DataDeletionObserved != (kind == "purge-appears") || f.remover.DataRemoved != f.remover.Purge {
				t.Fatal("wrong purge facts")
			}
			if strings.Contains(text, "Removed accounts and settings") != f.remover.DataDeletionObserved || strings.Contains(text, "does not revoke") != f.remover.DataDeletionObserved {
				t.Fatal("invented deletion", text)
			}
			if kind == "appears" {
				b, err := os.ReadFile(filepath.Join(root, "state.json"))
				if err != nil || string(b) != "SENTINEL_NEW_ROOT" {
					t.Fatal("unconsented data removed", err)
				}
			}
		})
	}
}

func TestUninstallFinalPresenceCancellationAndReuse(t *testing.T) {
	f := newUninstallFixture(t)
	f.remover.KeepConnections = true
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	probes := 0
	f.remover.DataPresence = func(probe context.Context, _ string) (bool, error) {
		probes++
		deadline, ok := probe.Deadline()
		if !ok || time.Until(deadline) > 2*time.Second || probe.Err() != nil {
			t.Fatal("invalid final probe budget/context")
		}
		if probes == 1 {
			return false, nil
		}
		return false, errors.New("SENTINEL_FINAL_IO")
	}
	f.remover.checkpoint = func(at string) error {
		if at == "binary" {
			cancel()
			return ctx.Err()
		}
		return nil
	}
	if err := f.remover.Uninstall(ctx); !errors.Is(err, context.Canceled) || probes != 2 || f.remover.DataAbsent {
		t.Fatalf("err=%v probes=%d absent=%v", err, probes, f.remover.DataAbsent)
	}
	f.remover.DataAbsent, f.remover.DataDeletionObserved = true, true
	f.remover.checkpoint = nil
	f.remover.DataPresence = nil
	f.events = nil
	if err := f.remover.Uninstall(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.remover.DataAbsent || f.remover.DataDeletionObserved || f.remover.DataRemoved {
		t.Fatal("stale invocation facts")
	}
	f.checkData(t)
}

func TestUninstallPurgeAbsentStillRequiresRuntimeProof(t *testing.T) {
	f := newUninstallFixture(t)
	root := filepath.Join(f.remover.Home, ".w8ro")
	if err := os.Remove(filepath.Join(root, "state.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(root); err != nil {
		t.Fatal(err)
	}
	f.remover.Purge = true
	proof := 0
	f.remover.Engine.Probe = func(context.Context) Health { proof++; return Health{} }
	if err := f.remover.Uninstall(context.Background()); ErrorCode(err) != "uninstall_blocked" || f.remover.BlockReason != "data_runtime" || proof != 1 || f.remover.DataRemoved || f.remover.DataDeletionObserved {
		t.Fatalf("err=%v proof=%d", err, proof)
	}
}

func TestUninstallPurgeRuntimeProofPollsStoppingDrain(t *testing.T) {
	f := newUninstallFixture(t)
	f.remover.Purge = true
	f.remover.Engine.Wait = func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
	probes := 0
	f.remover.Engine.Probe = func(context.Context) Health {
		probes++
		if probes <= 2 {
			return Health{Valid: true, Stopping: true}
		}
		return Health{Refused: true}
	}
	if err := f.remover.Uninstall(context.Background()); err != nil || !f.remover.DataRemoved || probes != 3 {
		t.Fatalf("err=%v removed=%v probes=%d; want nil, true, 3", err, f.remover.DataRemoved, probes)
	}
}
