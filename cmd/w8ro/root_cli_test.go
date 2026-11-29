package main

import (
	"bytes"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/tui"
)

func TestRootEntryRefusesBeforeDispatchAndLeavesHomeUntouched(t *testing.T) {
	home := serviceLockTestHome(t)
	t.Setenv("HOME", home)
	for _, name := range []string{".w8ro/state.json", ".w8ro/mutation.lock", ".config/opencode/opencode.json", ".openclaw/openclaw.json"} {
		path := filepath.Join(home, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("SENTINEL_DO_NOT_OPEN"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	before := rootHomeSnapshot(t, home)
	for _, args := range [][]string{nil, {"install"}, {"update"}, {"update", "--background-check=off"}, {"update", "--background-check=on"}, {"uninstall"}, {"setup"}, {"account", "list"}, {"api-key", "list"}, {"quota", "show"}, {"models", "list"}, {"gateway", "serve"}, {"platform", "setup", "opencode"}, {"service", "status"}, {"doctor"}, {"__w8_internal_aclprobe_lookup_uid__", "0"}, {"evidence", "entitlement-diagnostic"}, {"unknown"}, {"version", "extra"}, {"--version", "--json"}, {"help", "unknown"}, {"models", "list", "extra", "--help"}} {
		t.Run(fmt.Sprint(args), func(t *testing.T) {
			var out, stderr bytes.Buffer
			code := runEntry(args, 0, &out, &stderr, func() bool { return true }, func(io.Writer) tui.OutputSnapshot { return tui.OutputSnapshot{} }, func() int { t.Fatal("root reached dispatch/composition"); return 0 })
			if code != 1 {
				t.Fatalf("root exit %d", code)
			}
			if len(args) > 0 && (args[0] == "install" || args[0] == "update" || args[0] == "uninstall") {
				if stderr.Len() != 0 || !strings.Contains(out.String(), "(root_refused)\n") {
					t.Fatalf("lifecycle output %q/%q", out.String(), stderr.String())
				}
			} else if out.Len() != 0 || stderr.String() != "w8ro: Cannot run as root. Run as your own user. (root_refused)\n" {
				t.Fatalf("root output %q/%q", out.String(), stderr.String())
			}
		})
	}
	if after := rootHomeSnapshot(t, home); before != after {
		t.Fatal("root changed HOME")
	}
	if _, err := os.Lstat(filepath.Join(home, ".w8ro", "update-settings.json")); !os.IsNotExist(err) {
		t.Fatal("root created update settings", err)
	}
	empty := serviceLockTestHome(t)
	t.Setenv("HOME", empty)
	var out, stderr bytes.Buffer
	_ = runEntry([]string{"setup"}, 0, &out, &stderr, func() bool { t.Fatal("unneeded terminal probe"); return false }, func(io.Writer) tui.OutputSnapshot { t.Fatal("unneeded output probe"); return tui.OutputSnapshot{} }, func() int { t.Fatal("composition reached"); return 0 })
	entries, err := os.ReadDir(empty)
	if err != nil || len(entries) != 0 {
		t.Fatal("root initialized an empty HOME")
	}
}

func TestRootEntryAllowsOnlyExactHelpAndVersionForms(t *testing.T) {
	paths := []string{"install", "update", "uninstall", "setup", "doctor", "version", "help", "account", "account add", "account reauth", "account enable", "account disable", "account delete", "account prefer", "account list", "api-key", "api-key create", "api-key list", "api-key delete", "models", "models list", "models refresh", "quota", "quota show", "quota refresh", "gateway", "gateway serve", "gateway status", "platform", "platform inspect", "platform setup", "platform status", "platform repair", "platform remove", "service", "service install", "service start", "service stop", "service restart", "service status", "service uninstall"}
	forms := [][]string{nil, {"help"}, {"-h"}, {"--help"}, {"api-key", "help"}, {"version"}, {"version", "--json"}, {"--version"}, {"account"}, {"api-key"}, {"models"}, {"quota"}, {"gateway"}, {"platform"}, {"service"}}
	for _, path := range paths {
		parts := strings.Fields(path)
		forms = append(forms, append([]string{"help"}, parts...), append(append([]string{}, parts...), "--help"), append(append([]string{}, parts...), "-h"))
	}
	for _, args := range forms {
		var out, stderr, wantOut, wantErr bytes.Buffer
		want := app.Run(args, &wantOut, &wantErr, nil)
		calls := 0
		code := runEntry(args, 0, &out, &stderr, func() bool { return false }, func(io.Writer) tui.OutputSnapshot {
			t.Fatal("help composed lifecycle output")
			return tui.OutputSnapshot{}
		}, func() int { calls++; return app.Run(args, &out, &stderr, nil) })
		if calls != 1 || code != want || out.String() != wantOut.String() || stderr.String() != wantErr.String() {
			t.Fatalf("help/version %q differs", args)
		}
	}
	calls := 0
	code := runEntry([]string{"setup"}, 501, io.Discard, io.Discard, func() bool { t.Fatal("nonroot gate queried terminal"); return false }, nil, func() int { calls++; return 17 })
	if code != 17 || calls != 1 {
		t.Fatal("nonroot dispatch changed")
	}
}

func TestRootLifecyclePreservesExistingRenderModes(t *testing.T) {
	for _, mode := range []string{"plain", "ascii", "nocolor", "light", "dark"} {
		t.Run(mode, func(t *testing.T) {
			snapshot := tui.OutputSnapshot{StdoutTTY: mode != "plain", Width: 80, Environ: []string{"TERM=xterm-256color", "COLORTERM=truecolor", "LC_ALL=en_US.UTF-8", "COLORFGBG=15;0"}}
			switch mode {
			case "ascii":
				snapshot.Environ = append(snapshot.Environ, "LC_ALL=C")
			case "nocolor":
				snapshot.Environ = append(snapshot.Environ, "NO_COLOR=1")
			case "light":
				snapshot.Environ = append(snapshot.Environ, "COLORFGBG=0;15")
			}
			for _, bootstrap := range []bool{false, true} {
				c := installCommandFixture(t)
				c.installer.UID = 0
				c.snapshot = func(io.Writer) tui.OutputSnapshot { return snapshot }
				args := []string{"install"}
				if bootstrap {
					args = append(args, "--from-bootstrap")
				}
				var before, beforeErr, after, afterErr bytes.Buffer
				oldCode := runInstallCommand(args[1:], strings.NewReader(""), &before, &beforeErr, c)
				newCode := runEntry(args, 0, &after, &afterErr, func() bool { return true }, c.snapshot, func() int { t.Fatal("root lifecycle composed"); return 0 })
				if oldCode != newCode || !sameRootLifecycleOutput(before.String(), after.String()) || beforeErr.String() != afterErr.String() {
					t.Fatalf("install root output changed: %q/%q", before.String(), after.String())
				}
			}
			c := uninstallCommandFixture(t)
			c.remover.UID = 0
			c.snapshot = func(io.Writer) tui.OutputSnapshot { return snapshot }
			var before, beforeErr, after, afterErr bytes.Buffer
			oldCode := runUninstallCommand([]string{"--yes"}, strings.NewReader(""), &before, &beforeErr, c)
			newCode := runEntry([]string{"uninstall", "--yes"}, 0, &after, &afterErr, func() bool { return true }, c.snapshot, func() int { t.Fatal("root uninstall composed"); return 0 })
			if oldCode != newCode || !sameRootLifecycleOutput(before.String(), after.String()) || beforeErr.String() != afterErr.String() {
				t.Fatalf("uninstall root output changed: %q/%q", before.String(), after.String())
			}
			for _, args := range [][]string{{"update"}, {"update", "--check"}, {"update", "--rollback"}, {"update", "--background-check=off"}, {"update", "--background-check=on"}} {
				after.Reset()
				afterErr.Reset()
				code := runEntry(args, 0, &after, &afterErr, func() bool { return true }, c.snapshot, func() int { t.Fatal("root update composed"); return 0 })
				if code != 1 || afterErr.Len() != 0 || !strings.Contains(after.String(), updateErrorText("root_refused")) {
					t.Fatal("update root error changed")
				}
				if mode == "plain" {
					action := "update"
					if len(args) == 2 && args[1] == "--check" {
						action = "update check"
					}
					if len(args) == 2 && args[1] == "--rollback" {
						action = "rollback"
					}
					if after.String() != "w8ro "+action+": error: "+updateErrorText("root_refused")+"\n" {
						t.Fatal("plain update root bytes changed")
					}
				}
			}
		})
	}
}

func sameRootLifecycleOutput(before, after string) bool {
	// The renderer may draw intermediate frames on either side of a Note.
	// Preserve cursor restoration and every final SGR/text byte, as the existing
	// lifecycle golden harness does, independently of scheduler interleavings.
	for _, escape := range []string{"\x1b[?25l", "\x1b[?25h"} {
		if strings.Count(before, escape) != strings.Count(after, escape) {
			return false
		}
	}
	return finalRollbackFrame(before) == finalRollbackFrame(after)
}

func rootHomeSnapshot(t *testing.T, home string) string {
	t.Helper()
	var result strings.Builder
	err := filepath.WalkDir(home, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintf(&result, "%s %v %d %d\n", path, info.Mode(), info.Size(), info.ModTime().UnixNano())
		if entry.Type().IsRegular() && info.Mode().Perm()&0400 != 0 {
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			result.Write(data)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return result.String()
}
