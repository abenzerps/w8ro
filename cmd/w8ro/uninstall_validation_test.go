package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/localfs"
)

func TestUninstallPurgeValidationWorkspaceSuccessBusyAndForeign(t *testing.T) {
	var baseline string
	for _, kind := range []string{"baseline", "orphan", "live", "unsafe"} {
		t.Run(kind, func(t *testing.T) {
			c := uninstallCommandFixture(t)
			home := c.remover.Home
			t.Setenv("HOME", home)
			writeStateFixture(t, home, []byte("SENTINEL_CANONICAL"), 0600)
			root := filepath.Join(home, ".w8ro")
			workspace := filepath.Join(root, ".openclaw-validate-"+strings.Repeat("a", 32))
			if kind == "live" {
				target, _ := localfs.NewEntryName("state.json")
				lock, _ := localfs.NewEntryName("mutation.lock")
				entry, err := localfs.NewScopedEntry(root, target, lock)
				if err != nil {
					t.Fatal(err)
				}
				active, err := entry.CreateValidationDirectory(context.Background(), []byte("SENTINEL_LIVE_KEY"))
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := active.Close(context.Background()); err != nil {
						t.Error(err)
					}
				})
			} else if kind != "baseline" {
				if err := os.MkdirAll(filepath.Join(workspace, "state"), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(workspace, "openclaw.json"), []byte("SENTINEL_CONFIG_KEY"), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(workspace, "state", "sentinel"), []byte("SENTINEL_STATE_KEY"), 0600); err != nil {
					t.Fatal(err)
				}
				if kind == "unsafe" {
					if err := os.Symlink(filepath.Join(root, "state.json"), filepath.Join(workspace, "state", "link")); err != nil {
						t.Fatal(err)
					}
				}
			}
			// Prepare the existing canonical lock before the no-mutation snapshot.
			lock := filepath.Join(root, "mutation.lock")
			if _, err := os.Stat(lock); errors.Is(err, os.ErrNotExist) {
				if err := os.WriteFile(lock, nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			before := rootHomeSnapshot(t, root)
			waits := 0
			if kind == "live" {
				c.context = func() (context.Context, func()) {
					return context.WithCancel(t.Context())
				}
				c.remover.CheckData = func(ctx context.Context, home string) error {
					return localfs.CheckUninstallDataWithWait(ctx, home, func(waitCtx context.Context) error {
						waits++
						if _, ok := waitCtx.Deadline(); !ok {
							return errors.New("missing validation lock deadline")
						}
						return context.DeadlineExceeded
					})
				}
			}
			serviceCalls := 0
			c.remover.RemoveService = func(context.Context) (bool, error) { serviceCalls++; return false, nil }
			var stdout, stderr bytes.Buffer
			code := runUninstallCommand([]string{"--yes", "--purge", "--keep-connections"}, strings.NewReader(""), &stdout, &stderr, c)
			if kind == "live" && waits != 1 {
				t.Fatalf("live validation lock wait calls = %d, want 1", waits)
			}
			switch kind {
			case "baseline", "orphan":
				if code != 0 || stderr.Len() != 0 || !strings.Contains(stdout.String(), "w8ro uninstall: Removed accounts and settings in ~/.w8ro\n") {
					t.Fatalf("purge success %d/%q/%q", code, stdout.String(), stderr.String())
				}
				if kind == "baseline" {
					baseline = stdout.String()
				} else if stdout.String() != baseline {
					t.Fatal("workspace changed existing success output")
				}
				if _, err := os.Lstat(root); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("purge retained root/workspace", err)
				}
			case "live", "unsafe":
				want := "Another operation is running. Wait for it to finish, then retry. (busy)"
				if kind == "unsafe" {
					want = "Some files in ~/.w8ro have unsafe ownership or permissions. Run 'w8ro doctor' for details, or keep your data. (uninstall_blocked)"
				}
				if code != 1 || stderr.Len() != 0 || serviceCalls != 0 || !strings.Contains(stdout.String(), "w8ro uninstall: error: "+want+"\n") {
					t.Fatalf("purge rejection %d/%q/%q service=%d", code, stdout.String(), stderr.String(), serviceCalls)
				}
				if after := rootHomeSnapshot(t, root); before != after {
					t.Fatal("rejected purge changed data entries")
				}
			}
			if strings.Contains(stdout.String(), "SENTINEL") {
				t.Fatal("purge disclosed candidate bytes")
			}
		})
	}
}
