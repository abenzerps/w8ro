//go:build linux

package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/lifecycle"
	w8runtime "github.com/abenzerps/w8ro/internal/runtime"
)

func fakeCommandBoot(t *testing.T) (lifecycle.BootLinger, *w8runtime.LingerSnapshot) {
	t.Helper()
	state := &w8runtime.LingerSnapshot{UID: os.Geteuid(), User: "SENTINEL_USER", Device: 1, Inode: 2, CTimeSec: 3, CTimeNsec: 4}
	return lifecycle.BootLinger{Read: func(ctx context.Context) (w8runtime.LingerSnapshot, error) { return *state, ctx.Err() }, Set: func(ctx context.Context, on bool) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		state.Enabled = on
		return nil
	}}, state
}

func TestInstallLinuxBootOutputAndOrdering(t *testing.T) {
	for _, kind := range []string{"closed", "open", "denied", "record-failure", "bootstrap", "non-tty"} {
		t.Run(kind, func(t *testing.T) {
			c := installCommandFixture(t)
			c.installer.PathEnvironment.Shell = "/bin/bash"
			source := filepath.Join(t.TempDir(), "w8ro")
			args := []string{"--no-launch"}
			if kind == "bootstrap" {
				directory := filepath.Join(c.installer.Home, ".w8ro-install.sentinel")
				if err := os.Mkdir(directory, 0700); err != nil {
					t.Fatal(err)
				}
				source = filepath.Join(directory, "w8ro")
				args = append(args, "--from-bootstrap")
			}
			if kind == "non-tty" {
				args = nil
			}
			if err := os.WriteFile(source, rollbackCLIBytes('A'), 0700); err != nil {
				t.Fatal(err)
			}
			c.installer.Source = source
			boot, state := fakeCommandBoot(t)
			if kind == "open" {
				state.Enabled = true
			}
			oldSet := boot.Set
			boot.Set = func(ctx context.Context, on bool) error {
				for _, name := range []string{".profile", ".bashrc"} {
					raw, err := os.ReadFile(filepath.Join(c.installer.Home, name))
					if err != nil || !bytes.Contains(raw, []byte(lifecycle.ShellPathBlock)) {
						t.Fatal("PATH not prepared before linger", name, err)
					}
				}
				service := c.installer.Service.(*installCommandFakeService)
				if service.report.Lifecycle != w8runtime.StatusNotInstalled {
					t.Fatal("service started before linger")
				}
				if kind == "denied" {
					return os.ErrPermission
				}
				err := oldSet(ctx, on)
				if kind == "record-failure" {
					if err := os.WriteFile(filepath.Join(c.installer.Home, ".local/bin/.w8ro.linger"), []byte("SENTINEL_EXTERNAL"), 0600); err != nil {
						t.Fatal(err)
					}
				}
				return err
			}
			c.installer.PrepareBoot = boot.Enable
			var out, errout bytes.Buffer
			if code := runInstallCommand(args, strings.NewReader(""), &out, &errout, c); code != 0 || errout.Len() != 0 {
				t.Fatal(code, out.String(), errout.String())
			}
			bootLine := "w8ro install: Enabled background service at boot (loginctl enable-linger)\n"
			if kind == "open" {
				bootLine = ""
			}
			if kind == "denied" {
				bootLine = "w8ro install: warning: Could not enable the service at boot. Run 'loginctl enable-linger \"$USER\"'.\n"
			}
			want := "w8ro install: Installed binary to ~/.local/bin/w8ro\nw8ro install: Updated PATH in ~/.profile\nw8ro install: Updated PATH in ~/.bashrc\n" + bootLine + "w8ro install: Started background service (http://127.0.0.1:8765)\nw8ro install: next: run 'source ~/.bashrc' then 'w8ro'.\n"
			if out.String() != want {
				t.Fatalf("want %q\ngot %q", want, out.String())
			}
			if _, err := os.Stat(filepath.Join(c.installer.Home, ".w8ro")); !os.IsNotExist(err) {
				t.Fatal("install created state root")
			}
		})
	}
}

func TestUninstallLinuxBootOwnershipAcrossDataFlags(t *testing.T) {
	for _, flags := range [][]string{{"--yes"}, {"--yes", "--keep-connections"}, {"--yes", "--purge"}, {"--yes", "--keep-connections", "--purge"}} {
		for _, kind := range []string{"owned", "user-owned", "denied", "ambiguous"} {
			t.Run(strings.Join(flags, " ")+"/"+kind, func(t *testing.T) {
				c := uninstallCommandFixture(t)
				home := c.remover.Home
				boot, state := fakeCommandBoot(t)
				lease, err := lifecycle.Acquire(context.Background(), home)
				if err != nil {
					t.Fatal(err)
				}
				if kind != "user-owned" {
					boot.Enable(context.Background(), lease, nil)
				} else {
					state.Enabled = true
				}
				if err := lease.Close(); err != nil {
					t.Fatal(err)
				}
				if kind == "ambiguous" {
					state.CTimeNsec++
				}
				if kind == "denied" {
					boot.Set = func(context.Context, bool) error { return os.ErrPermission }
				}
				removed := false
				c.remover.RemoveService = func(context.Context) (bool, error) { removed = true; return true, nil }
				read := boot.Read
				boot.Read = func(ctx context.Context) (w8runtime.LingerSnapshot, error) {
					if !removed {
						t.Fatal("linger read before service removal")
					}
					return read(ctx)
				}
				c.remover.RemoveBoot = boot.Disable
				writeStateFixture(t, home, []byte("SENTINEL_DATA"), 0600)
				var out, errout bytes.Buffer
				code := runUninstallCommand(flags, strings.NewReader(""), &out, &errout, c)
				if code != 0 || errout.Len() != 0 {
					t.Fatal(code, out.String(), errout.String())
				}
				line := "w8ro uninstall: Disabled background service at boot (loginctl disable-linger)\n"
				if kind == "denied" {
					line = "w8ro uninstall: warning: Could not disable the service at boot. Run 'loginctl disable-linger \"$USER\"'.\n"
				}
				if kind == "owned" || kind == "denied" {
					if !strings.Contains(out.String(), "w8ro uninstall: Removed the background service\n"+line) {
						t.Fatal(out.String())
					}
				} else if strings.Contains(out.String(), "at boot") {
					t.Fatal(out.String())
				}
				if state.Enabled != (kind != "owned") {
					t.Fatal("wrong linger state", kind, state.Enabled)
				}
				if _, err := os.Stat(filepath.Join(home, ".local/bin/.w8ro.linger")); !os.IsNotExist(err) {
					t.Fatal("ownership not cleaned", err)
				}
				if strings.Contains(strings.Join(flags, " "), "--purge") {
					if _, err := os.Stat(filepath.Join(home, ".w8ro")); !os.IsNotExist(err) {
						t.Fatal("purge left state root", err)
					}
				} else {
					raw, err := os.ReadFile(filepath.Join(home, ".w8ro/state.json"))
					if err != nil || string(raw) != "SENTINEL_DATA" {
						t.Fatal("kept data changed", err)
					}
				}
			})
		}
	}
}

func TestUpdateRollbackPreservesLingerRecord(t *testing.T) {
	c := rollbackCLI(t, "success")
	path := filepath.Join(c.updater.Home, ".local/bin/.w8ro.linger")
	raw := []byte("SENTINEL_LINGER_OWNERSHIP\n")
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	var out, errout bytes.Buffer
	if code := runUpdateCommand([]string{"--rollback"}, &out, &errout, c); code != 0 {
		t.Fatal(code, out.String(), errout.String())
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(raw, after) {
		t.Fatal("rollback changed ownership", string(after), err)
	}
}
