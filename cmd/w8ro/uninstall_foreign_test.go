package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/lifecycle"
)

func uninstallForeignFixture(t *testing.T, dataPresent bool) (uninstallComposition, map[string][]byte, []byte) {
	t.Helper()
	c := uninstallCommandFixture(t)
	protected := map[string][]byte{
		".local/bin/w8ro.bak-pre-existing":                   []byte("SENTINEL_BACKUP\x00\n"),
		".local/bin/w8ro.bak-arbitrary.suffix":               []byte("SENTINEL_OTHER_BACKUP\n"),
		".local/bin/.w8ro-maintenance.lock":                  []byte("SENTINEL_OLD_LOCK\n"),
		".local/bin/.w8ro-maintenance.state":                 []byte("SENTINEL_OLD_STATE\n"),
		".local/bin/.w8ro-maintenance.XXXXXX/nested/payload": []byte("SENTINEL_OLD_DIRECTORY\x00\n"),
		".local/bin/foreign-tool":                            []byte("SENTINEL_FOREIGN_TOOL\n"),
		".config/foreign/config.json":                        []byte("SENTINEL_FOREIGN_CONFIG\n"),
		"Documents/user-data.txt":                            []byte("SENTINEL_USER_DATA\n"),
		"elsewhere/w8ro":                                     []byte("SENTINEL_OTHER_COPY\n"),
		".profile":                                           []byte("# SENTINEL_USER_PROFILE\n"),
	}
	if dataPresent {
		protected[".w8ro/state.json"] = []byte("SENTINEL_ACCOUNTS_AND_CREDENTIALS\n")
		protected[".w8ro/catalog.json"] = []byte("SENTINEL_CATALOG\n")
	}
	write := func(name string, data []byte, mode os.FileMode) {
		t.Helper()
		path := filepath.Join(c.remover.Home, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, mode); err != nil {
			t.Fatal(err)
		}
	}
	for name, data := range protected {
		write(name, data, 0600)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	binary, err := os.ReadFile(executable)
	if err != nil {
		t.Fatal(err)
	}
	write(".local/bin/w8ro", binary, 0700)
	if runtime.GOOS == "linux" {
		write(".local/bin/.w8ro.linger", []byte("SENTINEL_AMBIGUOUS_OWNERSHIP"), 0600)
	}
	return c, protected, binary
}

func TestUninstallForeignBinEntries(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name        string
		dataPresent bool
		purge       bool
		failure     string
	}{
		{name: "keep/data-present", dataPresent: true},
		{name: "keep/data-absent"},
		{name: "purge/data-present", dataPresent: true, purge: true},
		{name: "purge/data-absent", purge: true},
		{name: "service-failure", dataPresent: true, failure: "service"},
		{name: "platform-failure", dataPresent: true, failure: "platform"},
	} {
		t.Run(test.name, func(t *testing.T) {
			c, protected, binary := uninstallForeignFixture(t, test.dataPresent)
			home := c.remover.Home
			directories := make(map[string]os.FileInfo)
			for _, name := range []string{".local/bin", ".local/bin/.w8ro-maintenance.XXXXXX", ".local/bin/.w8ro-maintenance.XXXXXX/nested"} {
				info, err := os.Lstat(filepath.Join(home, name))
				if err != nil || !info.IsDir() {
					t.Fatalf("fixture directory %s: %v", name, err)
				}
				directories[name] = info
			}
			serviceCalls := 0
			c.remover.RemoveService = func(context.Context) (bool, error) {
				serviceCalls++
				if test.failure == "service" {
					return false, errors.New("SENTINEL_SERVICE_FAILURE")
				}
				return false, nil
			}
			if test.failure == "platform" {
				c.remover.Platforms = func(context.Context) ([]lifecycle.UninstallPlatform, error) {
					return []lifecycle.UninstallPlatform{{ID: "hermes", Name: "Hermes", Connected: true}}, nil
				}
				c.remover.Disconnect = func(context.Context, string) error {
					return errors.New("SENTINEL_PLATFORM_FAILURE")
				}
			}
			args := []string{"--yes"}
			if test.purge {
				args = append(args, "--purge")
			}
			var output, stderr bytes.Buffer
			exit := runUninstallCommand(args, strings.NewReader(""), &output, &stderr, c)
			wantExit, wantService := 0, 1
			wantText := "Kept accounts and settings in ~/.w8ro"
			if test.purge {
				wantText = "Removed accounts and settings in ~/.w8ro"
			}
			if !test.dataPresent {
				wantText = "Removed ~/.local/bin/w8ro"
			}
			switch test.failure {
			case "service":
				wantExit = 1
				wantText = "Could not remove the background service. Run 'w8ro service status', then retry. (service_failed)"
			case "platform":
				wantExit, wantService = 1, 0
				wantText = "Could not disconnect Hermes. Fix its configuration, then retry. (uninstall_blocked)"
			}
			text := output.String()
			if exit != wantExit || stderr.Len() != 0 || serviceCalls != wantService || !strings.Contains(text, wantText) {
				t.Fatalf("exit=%d service=%d stdout=%q stderr=%q", exit, serviceCalls, text, stderr.String())
			}
			if test.failure == "" && !test.dataPresent {
				for _, forbidden := range []string{
					"Accounts and settings in ~/.w8ro will be kept.",
					"Accounts and settings in ~/.w8ro will be deleted.",
					"You will be asked whether to delete accounts and settings in ~/.w8ro.",
					"Also delete your accounts and settings in ~/.w8ro?",
					"Kept accounts and settings in ~/.w8ro",
					"Removed accounts and settings in ~/.w8ro",
					"rm -rf ~/.w8ro",
					"Deleting local data does not revoke Google's authorization.",
				} {
					if strings.Contains(text, forbidden) {
						t.Fatalf("absent-root output contains %q: %q", forbidden, text)
					}
				}
			}
			for name, expected := range protected {
				if test.purge && strings.HasPrefix(name, ".w8ro/") {
					continue
				}
				actual, err := os.ReadFile(filepath.Join(home, name))
				if err != nil || !bytes.Equal(actual, expected) {
					t.Fatalf("protected file %s changed: %v", name, err)
				}
			}
			for name, before := range directories {
				after, err := os.Lstat(filepath.Join(home, name))
				if err != nil || !after.IsDir() || !os.SameFile(before, after) {
					t.Fatalf("protected directory %s changed: %v", name, err)
				}
			}
			actual, err := os.ReadFile(filepath.Join(home, ".local/bin/w8ro"))
			if test.failure != "" {
				if runtime.GOOS == "linux" {
					if raw, err := os.ReadFile(filepath.Join(home, ".local/bin/.w8ro.linger")); err != nil || string(raw) != "SENTINEL_AMBIGUOUS_OWNERSHIP" {
						t.Fatal("failure removed ownership record", err)
					}
				}
				if err != nil || !bytes.Equal(actual, binary) || strings.Contains(text, "Removed ~/.local/bin/w8ro") {
					t.Fatal("failure changed the installed binary", err)
				}
				return
			}
			if !os.IsNotExist(err) || !strings.Contains(text, "Removed ~/.local/bin/w8ro") || strings.Contains(text, "Removed local installation files") != (runtime.GOOS == "linux") {
				t.Fatalf("binary removal result: %v output=%q", err, text)
			}
			if runtime.GOOS == "linux" {
				if _, err := os.Lstat(filepath.Join(home, ".local/bin/.w8ro.linger")); !os.IsNotExist(err) {
					t.Fatal("ownership record remains", err)
				}
			}
			if strings.Contains(text, "next: to delete them, run: rm -rf ~/.w8ro") != (test.dataPresent && !test.purge) || strings.Contains(text, "Deleting local data does not revoke Google's authorization.") != (test.dataPresent && test.purge) {
				t.Fatalf("data instructions: %q", text)
			}
			if test.purge || !test.dataPresent {
				if _, err := os.Lstat(filepath.Join(home, ".w8ro")); !os.IsNotExist(err) {
					t.Fatal("data root remains or was created", err)
				}
			}
			if _, err := os.Lstat(filepath.Join(home, ".local/bin/.w8ro.lock")); !os.IsNotExist(err) {
				t.Fatal("lifecycle lock remains", err)
			}
		})
	}
}
