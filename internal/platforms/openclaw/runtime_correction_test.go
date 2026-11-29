package openclaw

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
)

func TestRuntimeAndDefaultConfigUseExplicitHome(t *testing.T) {
	home, executable, _ := runtimeFixture(t)
	ambient := filepath.Join(home, "not-a-home")
	sentinel := []byte("SENTINEL_AMBIENT_HOME_MUST_NOT_BE_OPENED")
	if err := os.WriteFile(ambient, sentinel, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", ambient)
	t.Setenv("OPENCLAW_CONFIG_PATH", "")
	t.Setenv("OPENCLAW_STATE_DIR", "")
	t.Setenv("PATH", filepath.Dir(executable)+":"+servicePATH)
	value, err := NewPlatformPortWithResolver(home, staticTestResolver{snapshot: ModelSnapshot{Available: true, Models: presentationSyncModels()}})
	if err != nil {
		t.Fatal(err)
	}
	port := value.(*platformPort)
	if port.configPath != filepath.Join(home, ".openclaw", configFileName) {
		t.Fatal("config used ambient HOME")
	}
	runtimeConnect(t, port, newTestCoordinator(t))
	if _, err := os.Stat(filepath.Join(home, ".w8ro", RuntimeFileName)); err != nil {
		t.Fatal("runtime did not use explicit home")
	}
	if _, err := NewPlatformPort(""); err == nil {
		t.Fatal("missing home fell back to environment")
	}
	after, err := os.ReadFile(ambient)
	if err != nil || !bytes.Equal(after, sentinel) {
		t.Fatal("ambient home sentinel changed")
	}
}

func TestRuntimeRejectsScriptInterpreter(t *testing.T) {
	home, executable, interpreter := runtimeFixture(t)
	t.Setenv("PATH", filepath.Dir(executable)+":"+servicePATH)
	if err := os.Remove(interpreter); err != nil {
		t.Fatal(err)
	}
	for _, script := range []string{"#!/bin/sh\nexit 0\n", "#!/usr/bin/env sh\nexit 0\n"} {
		if err := os.WriteFile(interpreter, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		binding := runtimeBinding{1, executable, interpreter}
		for _, check := range []func() error{func() error { _, err := resolveRuntime(context.Background(), home); return err }, func() error { return binding.validate(context.Background(), home) }, func() error {
			return (registeredValidator{binding: binding, home: home}).Validate(context.Background(), []byte("{}"))
		}} {
			if err := check(); err == nil || err.Error() != "openclaw_cli_unavailable" {
				t.Fatal("script interpreter admitted")
			}
		}
	}
}

func TestRuntimeWalksSymlinkBeforeDotDot(t *testing.T) {
	home, executable, _ := runtimeFixture(t)
	// exploit -> link/../openclaw: lexical cleaning would inspect home/openclaw
	// while the kernel executes home/elsewhere/openclaw after resolving link.
	elsewhere := filepath.Join(home, "elsewhere")
	if err := os.Mkdir(elsewhere, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(elsewhere, "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("elsewhere/nested", filepath.Join(home, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "openclaw"), []byte("#!/bin/sh\nprintf safe\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(elsewhere, "openclaw")
	if err := os.WriteFile(target, []byte("#!/bin/sh\nprintf unsafe\n"), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(target, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("link/../openclaw", filepath.Join(home, "exploit")); err != nil {
		t.Fatal(err)
	}
	if _, err := admitExecutable(context.Background(), filepath.Join(home, "exploit"), home); err == nil {
		t.Fatal("lexically hidden unsafe executable admitted")
	}
	if err := os.Chmod(target, 0o700); err != nil {
		t.Fatal(err)
	}
	admitted, err := openRuntimeExecutable(context.Background(), filepath.Join(home, "exploit"), home)
	if err != nil {
		t.Fatal(err)
	}
	defer admitted.file.Close()
	if admitted.path != target || !bytes.Contains(admitted.header, []byte("unsafe")) {
		t.Fatal("walk did not match kernel target")
	}
	// Execute only the target that the component walk actually admitted.
	if err := os.WriteFile(target, []byte("#!/bin/sh\nprintf '{\"valid\":true}\\n'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := (registeredValidator{binding: runtimeBinding{1, filepath.Join(home, "exploit"), "/bin/sh"}, tempBase: home, home: home}).Validate(context.Background(), []byte("{}")); err != nil {
		t.Fatal("resolved target execution failed", err)
	}
	// An unsafe intermediate node remains forbidden even if later .. leaves it.
	if err := os.Chmod(filepath.Join(elsewhere, "nested"), 0o777); err != nil {
		t.Fatal(err)
	}
	if _, err := admitExecutable(context.Background(), filepath.Join(home, "exploit"), home); err == nil {
		t.Fatal("unwalked intermediate component")
	}
	if err := os.Chmod(filepath.Join(elsewhere, "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	// A pinned descriptor must not be confused with a replaced path at use time.
	replacement := filepath.Join(home, "replacement")
	if err := os.WriteFile(replacement, []byte("#!/bin/sh\nprintf replacement\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, target); err != nil {
		t.Fatal(err)
	}
	if err := admitted.revalidate(context.Background()); err == nil {
		t.Fatal("replacement path accepted for old descriptor")
	}
	// Original symlink spelling cannot redirect a pinned validated program.
	pinned, err := openRuntimeExecutable(context.Background(), executable, home)
	if err != nil {
		t.Fatal(err)
	}
	defer pinned.file.Close()
	if err := os.Remove(executable); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, executable); err != nil {
		t.Fatal(err)
	}
	if err := pinned.revalidate(context.Background()); err == nil {
		t.Fatal("changed link accepted")
	}
}

func TestRuntimeSetupRepairRemoveWaitForStateLockAndCleanup(t *testing.T) {
	for _, action := range []string{"setup", "repair", "remove"} {
		t.Run(action, func(t *testing.T) {
			home, executable, _ := runtimeFixture(t)
			t.Setenv("PATH", filepath.Dir(executable)+":"+servicePATH)
			port, coordinator := runtimeTestPort(t, home)
			if action != "setup" {
				runtimeConnect(t, port, coordinator)
			}
			inspected, err := port.Inspect(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			desired := app.PlatformDesiredConnected
			if action == "remove" {
				desired = app.PlatformDesiredDisconnected
			}
			plan, err := port.Plan(inspected, desired)
			if err != nil {
				t.Fatal(err)
			}
			lock, err := port.runtime.entry.TryLock(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Close()
			orphan := filepath.Join(home, ".w8ro", "."+RuntimeFileName+".tmp-"+strings.Repeat("a", 32))
			if err := os.WriteFile(orphan, []byte("SENTINEL_ORPHAN"), 0o600); err != nil {
				t.Fatal(err)
			}
			synctest.Test(t, func(t *testing.T) {
				done := make(chan error, 1)
				go func() { _, err := port.Apply(t.Context(), plan, coordinator); done <- err }()
				// The held lease makes the lock retry timer the first durable block.
				synctest.Wait()
				select {
				case err := <-done:
					t.Fatalf("short lock contention aborted operation: %v", err)
				default:
				}
				if err := lock.Close(); err != nil {
					t.Fatal(err)
				}
				select {
				case err := <-done:
					if err != nil {
						t.Fatal(err)
					}
				case <-time.After(3 * time.Second):
					t.Fatal("operation failed to join after lock release")
				}
			})
			if _, err := os.Lstat(orphan); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("verified orphan not cleaned")
			}
			_, err = port.runtime.load(context.Background())
			if (err == nil) != (action != "remove") {
				t.Fatal("wrong runtime registration outcome")
			}
		})
	}
}

func TestRuntimeLockDeadlineAndStaleRemainTyped(t *testing.T) {
	home, executable, _ := runtimeFixture(t)
	t.Setenv("PATH", filepath.Dir(executable)+":"+servicePATH)
	port, coordinator := runtimeTestPort(t, home)
	runtimeConnect(t, port, coordinator)
	raw, source, err := readSource(context.Background(), port.configPath)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(raw)
	lock, err := port.runtime.entry.TryLock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 25*time.Millisecond)
		defer cancel()
		if err := port.runtime.mutate(ctx, port.sourceGuard(ctx, source), nil); err == nil || err.Error() != "openclaw_apply_unavailable" {
			t.Fatalf("deadline was masked: %v", err)
		}
	})
	inspected, err := port.Inspect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	plan, err := port.Plan(inspected, app.PlatformDesiredConnected)
	if err != nil {
		t.Fatal(err)
	}
	changed := append(bytes.Clone(raw), '\n')
	synctest.Test(t, func(t *testing.T) {
		done := make(chan error, 1)
		go func() { _, err := port.Apply(t.Context(), plan, coordinator); done <- err }()
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("did not wait: %v", err)
		default:
		}
		if err := os.WriteFile(port.configPath, changed, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := lock.Close(); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-done:
			if err == nil || err.Error() != "openclaw_apply_stale" {
				t.Fatalf("stale was masked: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("stale operation did not join")
		}
	})
	after, err := os.ReadFile(port.configPath)
	if err != nil || !bytes.Equal(after, changed) {
		t.Fatal("stale writer changed config")
	}
	if got := runtimePublicationFailure(failure("openclaw_apply_stale", nil)); got.Error() != "openclaw_apply_stale" {
		t.Fatal("publication masked stale")
	}
	if got := runtimePublicationFailure(failure("openclaw_apply_uncertain", nil)); got.Error() != "openclaw_apply_uncertain" {
		t.Fatal("publication masked uncertainty")
	}
}

func TestRuntimePublicationAndRemovePreserveStaleCode(t *testing.T) {
	for _, desired := range []app.PlatformDesiredState{app.PlatformDesiredConnected, app.PlatformDesiredDisconnected} {
		t.Run(string(desired), func(t *testing.T) {
			home, executable, _ := runtimeFixture(t)
			t.Setenv("PATH", filepath.Dir(executable)+":"+servicePATH)
			port, coordinator := runtimeTestPort(t, home)
			runtimeConnect(t, port, coordinator)
			inspected, err := port.Inspect(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			plan, err := port.Plan(inspected, desired)
			if err != nil {
				t.Fatal(err)
			}
			drift := &runtimePublicationDriftCoordinator{testCoordinator: coordinator, configPath: port.configPath}
			if _, err := port.Apply(context.Background(), plan, drift); err == nil || err.Error() != "openclaw_apply_stale" {
				t.Fatalf("source conflict code lost: %v", err)
			}
			if desired == app.PlatformDesiredConnected {
				if _, err := os.Lstat(filepath.Join(home, ".w8ro", RuntimeFileName)); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("stale publication retained runtime record")
				}
			}
		})
	}
}

type runtimePublicationDriftCoordinator struct {
	*testCoordinator
	configPath string
}

func (c *runtimePublicationDriftCoordinator) drift() error {
	raw, err := os.ReadFile(c.configPath)
	if err != nil {
		return err
	}
	return os.WriteFile(c.configPath, append(raw, '\n'), 0o600)
}
func (c *runtimePublicationDriftCoordinator) WithGatewayKey(ctx context.Context, id string, validate func(*app.PlatformGatewayKey) error, generate func() (*app.PlatformGatewayKey, error), apply func(*app.PlatformGatewayKey, app.PlatformCredentialAction) error) (app.PlatformCredentialAction, error) {
	action, err := c.testCoordinator.WithGatewayKey(ctx, id, validate, generate, apply)
	if err == nil {
		err = c.drift()
	}
	return action, err
}
func (c *runtimePublicationDriftCoordinator) RemoveGatewayKeyAfter(ctx context.Context, id string, remove func() error) (app.PlatformCredentialAction, error) {
	action, err := c.testCoordinator.RemoveGatewayKeyAfter(ctx, id, remove)
	if err == nil {
		err = c.drift()
	}
	return action, err
}
