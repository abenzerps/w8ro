//go:build linux

package main

import (
	"bytes"
	"context"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/lifecycle"
	"github.com/abenzerps/w8ro/internal/update"
	"golang.org/x/sys/unix"
)

func TestLinuxSystemdUserAdmissionFailuresProduceSingleLineError(t *testing.T) {
	const wantMsg = "Needs a systemd user session. Log in as this user directly (not with su or sudo) and try again. (systemd_user_unavailable)"
	euid := os.Geteuid()

	makeRuntimeDir := func(t *testing.T, mode os.FileMode, withBusSocket bool) string {
		t.Helper()
		dir := filepath.Join(t.TempDir(), "run-user")
		if err := os.Mkdir(dir, mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, mode); err != nil {
			t.Fatal(err)
		}
		if withBusSocket {
			dirFD, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
			if err != nil {
				t.Fatal(err)
			}
			// Bind through /proc/self/fd/<fd>/bus so the sockaddr_un path stays short
			// regardless of test name or runner HOME length, while the socket inode
			// stays inside the isolated test temp directory.
			sockPath := "/proc/self/fd/" + strconv.Itoa(dirFD) + "/bus"
			listener, listenErr := net.ListenUnix("unix", &net.UnixAddr{Name: sockPath, Net: "unix"})
			if listener != nil {
				listener.SetUnlinkOnClose(false)
			}
			closeErr := unix.Close(dirFD)
			if listenErr != nil {
				t.Fatal(listenErr)
			}
			t.Cleanup(func() {
				_ = listener.Close()
				_ = os.Remove(filepath.Join(dir, "bus"))
			})
			if closeErr != nil {
				t.Fatal(closeErr)
			}
			var st unix.Stat_t
			if err := unix.Lstat(filepath.Join(dir, "bus"), &st); err != nil || int64(st.Uid) != int64(euid) || st.Mode&unix.S_IFMT != unix.S_IFSOCK {
				t.Fatalf("bus socket not created at %s (err=%v, mode=%#o)", filepath.Join(dir, "bus"), err, st.Mode)
			}
		}
		return dir
	}

	makeSystemctl := func(t *testing.T, mode os.FileMode) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "systemctl")
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"), mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		return path
	}

	tests := []struct {
		name  string
		setup func(*testing.T) func(context.Context) error
	}{
		{
			name: "missing_runtime_dir",
			setup: func(t *testing.T) func(context.Context) error {
				absent := filepath.Join(t.TempDir(), "absent")
				return func(ctx context.Context) error {
					return admitLinuxSystemdUser(ctx, "amd64", euid, absent, "/usr/bin/systemctl")
				}
			},
		},
		{
			name: "runtime_dir_wrong_mode",
			setup: func(t *testing.T) func(context.Context) error {
				dir := makeRuntimeDir(t, 0o755, false)
				return func(ctx context.Context) error {
					return admitLinuxSystemdUser(ctx, "amd64", euid, dir, "/usr/bin/systemctl")
				}
			},
		},
		{
			name: "missing_bus_socket",
			setup: func(t *testing.T) func(context.Context) error {
				dir := makeRuntimeDir(t, 0o700, false)
				return func(ctx context.Context) error {
					return admitLinuxSystemdUser(ctx, "amd64", euid, dir, "/usr/bin/systemctl")
				}
			},
		},
		{
			name: "bus_not_a_socket",
			setup: func(t *testing.T) func(context.Context) error {
				dir := makeRuntimeDir(t, 0o700, false)
				if err := os.WriteFile(filepath.Join(dir, "bus"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
				return func(ctx context.Context) error {
					return admitLinuxSystemdUser(ctx, "amd64", euid, dir, "/usr/bin/systemctl")
				}
			},
		},
		{
			name: "stale_bus_socket",
			setup: func(t *testing.T) func(context.Context) error {
				dir := filepath.Join(t.TempDir(), "run-user")
				if err := os.Mkdir(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				dirFD, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
				if err != nil {
					t.Fatal(err)
				}
				sockPath := "/proc/self/fd/" + strconv.Itoa(dirFD) + "/bus"
				listener, listenErr := net.ListenUnix("unix", &net.UnixAddr{Name: sockPath, Net: "unix"})
				if listener != nil {
					listener.SetUnlinkOnClose(false)
				}
				closeErr := unix.Close(dirFD)
				if listenErr != nil {
					t.Fatal(listenErr)
				}
				if closeErr != nil {
					_ = listener.Close()
					t.Fatal(closeErr)
				}
				if err := listener.Close(); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Remove(filepath.Join(dir, "bus")) })
				return func(ctx context.Context) error {
					return admitLinuxSystemdUser(ctx, "amd64", euid, dir, "/usr/bin/systemctl")
				}
			},
		},
		{
			name: "missing_systemctl",
			setup: func(t *testing.T) func(context.Context) error {
				dir := makeRuntimeDir(t, 0o700, true)
				missing := filepath.Join(t.TempDir(), "no-systemctl")
				return func(ctx context.Context) error {
					return admitLinuxSystemdUser(ctx, "amd64", euid, dir, missing)
				}
			},
		},
		{
			name: "systemctl_not_root_or_unsafe",
			setup: func(t *testing.T) func(context.Context) error {
				dir := makeRuntimeDir(t, 0o700, true)
				// Group/other writable or non-root fails the systemctl admission check.
				path := makeSystemctl(t, 0o777)
				return func(ctx context.Context) error {
					return admitLinuxSystemdUser(ctx, "amd64", euid, dir, path)
				}
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			admit := tc.setup(t)
			err := admit(context.Background())
			if lifecycle.ErrorCode(err) != "systemd_user_unavailable" {
				t.Fatalf("admit error code = %q (err=%v), want systemd_user_unavailable", lifecycle.ErrorCode(err), err)
			}

			ic := installCommandFixture(t)
			ic.installer.PlatformAdmission = admit
			var installOut, installErr bytes.Buffer
			if code := runInstallCommand([]string{"--no-launch"}, strings.NewReader(""), &installOut, &installErr, ic); code != 1 || installOut.String() != "w8ro install: error: "+wantMsg+"\n" || installErr.Len() != 0 {
				t.Fatalf("install = %d/%q/%q", code, installOut.String(), installErr.String())
			}

			uc := uninstallCommandFixture(t)
			uc.remover.PlatformAdmission = admit
			disconnects := 0
			uc.remover.Platforms = func(context.Context) ([]lifecycle.UninstallPlatform, error) {
				return []lifecycle.UninstallPlatform{{ID: "hermes", Name: "Hermes", Connected: true}}, nil
			}
			uc.remover.Disconnect = func(context.Context, string) error {
				disconnects++
				return nil
			}
			var uninstallOut, uninstallErr bytes.Buffer
			if code := runUninstallCommand([]string{"--yes"}, strings.NewReader(""), &uninstallOut, &uninstallErr, uc); code != 1 || uninstallOut.String() != "w8ro uninstall: error: "+wantMsg+"\n" || uninstallErr.Len() != 0 {
				t.Fatalf("uninstall = %d/%q/%q", code, uninstallOut.String(), uninstallErr.String())
			}
			if disconnects != 0 {
				t.Fatalf("uninstall disconnected %d platforms despite admission failure", disconnects)
			}

			upc := updateComposition{
				updater: update.Updater{
					Home:              ic.installer.Home,
					Version:           "v1.4.2",
					UID:               euid,
					Platform:          ic.installer.Platform,
					PlatformAdmission: admit,
				},
				snapshot: ic.snapshot,
				context:  ic.context,
			}
			var updateOut, updateErr bytes.Buffer
			if code := runUpdateCommand(nil, &updateOut, &updateErr, upc); code != 1 || updateOut.String() != "w8ro update: error: "+wantMsg+"\n" || updateErr.Len() != 0 {
				t.Fatalf("update = %d/%q/%q", code, updateOut.String(), updateErr.String())
			}
		})
	}

	if err := admitLinuxSystemdUser(context.Background(), "arm64", euid, "/run/user/0", "/usr/bin/systemctl"); err == nil || lifecycle.ErrorCode(err) == "systemd_user_unavailable" {
		t.Fatalf("non-amd64 arch = %v, want untyped unsupported platform error", err)
	}
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := admitLinuxSystemdUser(canceledCtx, "amd64", euid, "/run/user/0", "/usr/bin/systemctl"); err != context.Canceled {
		t.Fatalf("canceled ctx = %v, want context.Canceled", err)
	}
}
