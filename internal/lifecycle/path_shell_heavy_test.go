//go:build heavy && (darwin || linux)

package lifecycle

import (
	"context"
	"golang.org/x/sys/unix"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestPathBlocksInRealShells(t *testing.T) {
	// Native evidence matrix: macOS runs zsh and bash; Linux runs bash.
	shells := []string{"bash"}
	if runtime.GOOS == "darwin" {
		shells = []string{"zsh", "bash"}
	}
	for _, shell := range shells {
		for _, mode := range []string{"unset", "missing", "present"} {
			t.Run(shell+"/"+mode, func(t *testing.T) {
				executable, err := exec.LookPath(shell)
				if err != nil {
					t.Fatal("required native shell unavailable:", err)
				}
				installer := pathTestInstaller(t, shell)
				// User/global startup decisions are fixture-owned. The shell below disables
				// automatic user rc loading and explicitly sources only these generated files.
				installer.preparePath(context.Background())
				if installer.PathResult.Manual {
					t.Fatal("PATH prepare failed")
				}
				bin := filepath.Join(installer.Home, ".local/bin")
				if err := os.MkdirAll(bin, 0700); err != nil {
					t.Fatal(err)
				}
				binary := filepath.Join(bin, "w8ro")
				if err := os.WriteFile(binary, []byte("#!/bin/sh\nprintf 'SENTINEL_W8RO\\n'\n"), 0700); err != nil {
					t.Fatal(err)
				}
				targets := []string{".zshrc"}
				flags := []string{"-d", "-f", "-c"}
				if shell == "bash" {
					targets = []string{".profile", ".bashrc"}
					flags = []string{"--noprofile", "--norc", "-c"}
				}
				for _, target := range targets {
					script := `source "$1"; expected_path=$PATH; source "$1"; test "$PATH" = "$expected_path" || exit 99; command -v w8ro; w8ro`
					switch mode {
					case "unset":
						script = "unset PATH; " + script
					case "present":
						script = `PATH="$HOME/.local/bin:/usr/bin:/bin"; ` + script
					}
					args := append(append([]string{}, flags...), script, "path-test", filepath.Join(installer.Home, target))
					ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
					command := exec.CommandContext(ctx, executable, args...)
					command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
					command.Cancel = func() error { return unix.Kill(-command.Process.Pid, unix.SIGKILL) }
					command.Env = []string{"HOME=" + installer.Home, "ZDOTDIR=" + installer.Home, "XDG_CONFIG_HOME=" + filepath.Join(installer.Home, ".config"), "PATH=/usr/bin:/bin", "LANG=C", "LC_ALL=C"}
					output, err := command.CombinedOutput()
					cancel()
					if err != nil || strings.TrimSpace(string(output)) != binary+"\nSENTINEL_W8RO" {
						t.Fatalf("%s: %v %q", target, err, output)
					}
				}
			})
		}
	}
}
