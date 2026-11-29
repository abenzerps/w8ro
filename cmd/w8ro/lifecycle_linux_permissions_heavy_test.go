//go:build heavy && linux

package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/fsperm"
	"github.com/abenzerps/w8ro/internal/lifecycle"
	w8runtime "github.com/abenzerps/w8ro/internal/runtime"
	"golang.org/x/sys/unix"
)

func TestLinuxPrivateGroupInstallUninstall(t *testing.T) {
	for _, unsafe := range []bool{false, true} {
		t.Run(map[bool]string{false: "private-group", true: "other-write"}[unsafe], func(t *testing.T) {
			fixture := newPreparationFixture(t)
			if err := os.Remove(fixture.binaryPath()); err != nil {
				t.Fatal(err)
			}
			c := installCommandFixture(t)
			c.installer.Home = fixture.home
			c.installer.PathEnvironment = lifecycle.PathEnvironment{Shell: "/bin/bash", Path: "/usr/bin:/bin", Directory: fixture.home, GlobalZshenv: func(string) (bool, error) { return false, nil }}
			for _, relative := range []string{".config", ".local", ".local/bin"} {
				path := filepath.Join(fixture.home, relative)
				if err := os.MkdirAll(path, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(path, 0775); err != nil {
					t.Fatal(err)
				}
			}
			config := filepath.Join(fixture.home, ".config")
			if unsafe {
				if err := os.Chmod(config, 0777); err != nil {
					t.Fatal(err)
				}
			}
			bashrc := filepath.Join(fixture.home, ".bashrc")
			if err := os.WriteFile(bashrc, []byte("# user\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(bashrc, 0664); err != nil {
				t.Fatal(err)
			}
			var st unix.Stat_t
			if err := unix.Stat(config, &st); err != nil {
				t.Fatal(err)
			}
			policy := fsperm.Policy{Owner: st.Uid, Primary: st.Gid, Private: true}
			ctx := fsperm.WithTestPolicy(context.Background(), policy)
			c.context = func() (context.Context, func()) { return ctx, func() {} }
			service := &installServiceComposition{command: fixture.recorder}
			c.installer.Service = service
			c.installer.Probe = func(ctx context.Context) lifecycle.Health {
				report, err := service.Status(ctx)
				if err != nil {
					return lifecycle.Health{}
				}
				if report.Lifecycle != w8runtime.StatusInstalledLoadedRunning {
					return lifecycle.Health{Refused: true}
				}
				return lifecycle.Health{Valid: true, Ready: true, Serving: true, Identity: c.installer.Candidate}
			}
			var out, stderr bytes.Buffer
			code := runInstallCommand([]string{"--no-launch"}, strings.NewReader(""), &out, &stderr, c)
			if unsafe {
				want, _ := unsafePermissionText(fixture.home, &fsperm.Violation{Path: config})
				if code != 1 || !strings.Contains(out.String(), want) {
					t.Fatalf("unsafe install %d %q %q", code, out.String(), stderr.String())
				}
				for _, path := range []string{fixture.binaryPath(), filepath.Join(config, "systemd", "user", w8runtime.UnitName)} {
					if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
						t.Fatal("published despite unsafe config")
					}
				}
				return
			}
			if code != 0 {
				t.Fatalf("private install %d %q %q", code, out.String(), stderr.String())
			}
			data, err := os.ReadFile(bashrc)
			if err != nil || !bytes.Contains(data, []byte(lifecycle.ShellPathBlock)) {
				t.Fatal("PATH block not installed")
			}
			info, err := os.Stat(bashrc)
			if err != nil || info.Mode().Perm() != 0664 {
				t.Fatal("PATH mode changed")
			}
			remover := lifecycle.Uninstaller{Home: fixture.home, UID: os.Geteuid(), Platform: "linux/amd64", PlatformAdmission: c.installer.PlatformAdmission, Run: c.installer.Run, PathEnvironment: c.installer.PathEnvironment, Engine: lifecycle.Replacement{Service: service, Probe: c.installer.Probe}, RemoveService: func(ctx context.Context) (bool, error) {
				adapter, err := service.get()
				if err != nil {
					return false, err
				}
				result, err := adapter.Uninstall(ctx)
				return result.Outcome == w8runtime.OutcomeUninstalled, err
			}}
			uc := uninstallComposition{remover: remover, snapshot: c.snapshot, context: c.context}
			out.Reset()
			stderr.Reset()
			code = runUninstallCommand([]string{"--yes", "--keep-connections"}, strings.NewReader(""), &out, &stderr, uc)
			if code != 0 || strings.Contains(out.String(), "unsafe PATH") || strings.Contains(out.String(), "w8ro.fish") {
				t.Fatalf("private uninstall %d %q %q", code, out.String(), stderr.String())
			}
			data, err = os.ReadFile(bashrc)
			if err != nil || string(data) != "# user\n" {
				t.Fatal("PATH block not removed")
			}
			if _, err := os.Stat(fixture.binaryPath()); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("binary remains")
			}
		})
	}
}
