package openclaw

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/config"
	"github.com/abenzerps/w8ro/internal/localfs"
)

func TestCLIValidatorUsesPrivateStateRootAndCleansEveryOutcome(t *testing.T) {
	for _, outcome := range []string{"success", "failure", "cancel", "cleanup-failure"} {
		t.Run(outcome, func(t *testing.T) {
			home, _, _ := runtimeFixture(t)
			root := filepath.Join(home, ".w8ro")
			body := `case "$OPENCLAW_CONFIG_PATH" in "$HOME"/.w8ro/.openclaw-validate-*/openclaw.json) ;; *) exit 4 ;; esac
case "$OPENCLAW_STATE_DIR" in "$HOME"/.w8ro/.openclaw-validate-*/state) ;; *) exit 5 ;; esac
printf '{"valid":true}\n'
`
			if outcome == "failure" {
				body += "exit 1\n"
			}
			if outcome == "cleanup-failure" {
				body += "chmod 644 \"$OPENCLAW_CONFIG_PATH\"\n"
			}
			script := filepath.Join(home, "validator")
			if err := os.WriteFile(script, []byte("#!/bin/sh\n"+body), 0700); err != nil {
				t.Fatal(err)
			}
			validator := newCLIValidator(script, nil, root, []string{"HOME=" + home, "PATH=/usr/bin:/bin"})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			validator.beforeStart = func() error {
				target, _ := localfs.NewEntryName(config.OpenClawRuntimeFileName)
				lock, _ := localfs.NewEntryName(config.MutationLockFileName)
				entry, err := localfs.NewScopedEntry(root, target, lock)
				if err != nil {
					return err
				}
				lease, err := entry.TryLock(context.Background())
				if err != nil {
					t.Fatal("validator retained mutation.lock", err)
				}
				if err := lease.Close(); err != nil {
					return err
				}
				entries, err := os.ReadDir(root)
				if err != nil {
					return err
				}
				for _, entry := range entries {
					if !strings.HasPrefix(entry.Name(), ".openclaw-validate-") {
						continue
					}
					for name, mode := range map[string]os.FileMode{"": 0700, "openclaw.json": 0600, "state": 0700} {
						info, err := os.Stat(filepath.Join(root, entry.Name(), name))
						if err != nil || info.Mode().Perm() != mode {
							t.Fatal("unsafe validator file mode")
						}
					}
				}
				if outcome == "cancel" {
					cancel()
				}
				return nil
			}
			err := validator.Validate(ctx, []byte(`{"SENTINEL":"CONFIG"}`))
			if (err != nil) != (outcome != "success") {
				t.Fatalf("validator outcome %v", err)
			}
			entries, err := os.ReadDir(root)
			if err != nil {
				t.Fatal(err)
			}
			if outcome != "cleanup-failure" && (len(entries) != 1 || entries[0].Name() != "mutation.lock") {
				t.Fatal("validator residue")
			}
		})
	}
}

func TestCLIValidatorStateLockContentionIsContextBounded(t *testing.T) {
	home, executable, _ := runtimeFixture(t)
	paths, _ := config.PathsForHome(home)
	target, _ := localfs.NewEntryName(config.OpenClawRuntimeFileName)
	lock, _ := localfs.NewEntryName(config.MutationLockFileName)
	entry, err := localfs.NewScopedEntry(paths.Root, target, lock)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := entry.TryLock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := lease.Close(); err != nil {
			t.Error(err)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	err = newCLIValidator(executable, nil, paths.Root, nil).Validate(ctx, []byte("{}"))
	var typed *app.PlatformError
	if !errors.As(err, &typed) || typed.Code() != "openclaw_validation_unavailable" || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("lock contention error %v", err)
	}
}
