package lifecycle

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"github.com/abenzerps/w8ro/internal/fsperm"
	"github.com/abenzerps/w8ro/internal/localfs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
)

func pathTestInstaller(t *testing.T, shell string) *Installer {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return &Installer{Home: home, Platform: "linux/amd64", PathEnvironment: PathEnvironment{Shell: "/bin/" + shell, Path: filepath.Join(home, ".local", "bin"), Directory: home, GlobalZshenv: func(string) (bool, error) { return false, nil }}}
}

func TestPathShellTargets(t *testing.T) {
	for _, shell := range []string{"zsh", "bash", "fish", "dash", "", "../zsh", "zsh ", "zsh\n"} {
		t.Run(shell, func(t *testing.T) {
			installer := pathTestInstaller(t, shell)
			installer.preparePath(context.Background())
			names := []string{}
			switch shell {
			case "zsh":
				names = []string{".zshrc"}
			case "bash":
				names = []string{".profile", ".bashrc"}
			case "fish":
				names = []string{".config/fish/conf.d/w8ro.fish"}
			}
			if len(names) == 0 {
				if !installer.PathResult.Manual || installer.PathResult.Added {
					t.Fatal("unsupported shell wrote files")
				}
				entries, _ := os.ReadDir(installer.Home)
				if len(entries) != 0 {
					t.Fatal("unsupported shell mutation")
				}
				return
			}
			block := ShellPathBlock
			if shell == "fish" {
				block = FishPathBlock
			}
			for _, name := range names {
				data, err := os.ReadFile(filepath.Join(installer.Home, name))
				if err != nil || string(data) != block {
					t.Fatalf("%s: %q %v", name, data, err)
				}
			}
			if !installer.PathResult.Added || installer.PathResult.Manual {
				t.Fatalf("first result %+v", installer.PathResult)
			}
			installer.preparePath(context.Background())
			if installer.PathResult.Added || installer.PathResult.Manual {
				t.Fatal("not idempotent")
			}
		})
	}
	for _, login := range []string{".bash_profile", ".bash_login", ".profile"} {
		t.Run(login, func(t *testing.T) {
			installer := pathTestInstaller(t, "bash")
			for _, name := range []string{".profile", ".bash_login", ".bash_profile"} {
				if err := os.WriteFile(filepath.Join(installer.Home, name), []byte("# user\n"), 0640); err != nil {
					t.Fatal(err)
				}
				if name == login {
					break
				}
			}
			installer.preparePath(context.Background())
			data, _ := os.ReadFile(filepath.Join(installer.Home, login))
			if !bytes.HasSuffix(data, []byte(ShellPathBlock)) {
				t.Fatal("login priority")
			}
		})
	}
	for _, kind := range []string{"zdotdir", "empty", "relative", "zshenv", "global", "global-error", "global-linux", "xdg", "xdg-relative", "fish-foreign", "dangling"} {
		t.Run(kind, func(t *testing.T) {
			installer := pathTestInstaller(t, "zsh")
			wantManual := true
			target := ""
			switch kind {
			case "zdotdir":
				installer.PathEnvironment.ZDOTDIRSet = true
				installer.PathEnvironment.ZDOTDIR = filepath.Join(installer.Home, "zdot")
				if err := os.Mkdir(installer.PathEnvironment.ZDOTDIR, 0700); err != nil {
					t.Fatal(err)
				}
				target = filepath.Join(installer.PathEnvironment.ZDOTDIR, ".zshrc")
				wantManual = false
			case "empty":
				installer.PathEnvironment.ZDOTDIRSet = true
			case "relative":
				installer.PathEnvironment.ZDOTDIRSet = true
				installer.PathEnvironment.ZDOTDIR = "relative"
			case "zshenv":
				if err := os.WriteFile(filepath.Join(installer.Home, ".zshenv"), []byte("exit 99\n"), 0600); err != nil {
					t.Fatal(err)
				}
			case "global":
				installer.PathEnvironment.GlobalZshenv = func(string) (bool, error) { return true, nil }
			case "global-error":
				installer.PathEnvironment.GlobalZshenv = func(string) (bool, error) { return false, errors.New("sentinel") }
			case "global-linux":
				installer.PathEnvironment.GlobalZshenv = func(path string) (bool, error) { return path == "/etc/zsh/zshenv", nil }
			case "xdg":
				installer.PathEnvironment.Shell = "/bin/fish"
				installer.PathEnvironment.ConfigHome = filepath.Join(installer.Home, "xdg")
				if err := os.Mkdir(installer.PathEnvironment.ConfigHome, 0700); err != nil {
					t.Fatal(err)
				}
				target = filepath.Join(installer.PathEnvironment.ConfigHome, "fish/conf.d/w8ro.fish")
				wantManual = false
			case "xdg-relative":
				installer.PathEnvironment.Shell = "/bin/fish"
				installer.PathEnvironment.ConfigHome = "relative"
			case "fish-foreign":
				installer.PathEnvironment.Shell = "/bin/fish"
				target = filepath.Join(installer.Home, ".config/fish/conf.d/w8ro.fish")
				if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(target, []byte("# foreign\n"), 0600); err != nil {
					t.Fatal(err)
				}
			case "dangling":
				installer.PathEnvironment.Shell = "/bin/bash"
				if err := os.Symlink("missing", filepath.Join(installer.Home, ".bash_profile")); err != nil {
					t.Fatal(err)
				}
			}
			installer.preparePath(context.Background())
			if installer.PathResult.Manual != wantManual {
				t.Fatalf("result %+v", installer.PathResult)
			}
			if !wantManual {
				if _, err := os.Stat(target); err != nil {
					t.Fatal(err)
				}
			}
			if kind == "dangling" {
				if _, err := os.Stat(filepath.Join(installer.Home, ".profile")); !os.IsNotExist(err) {
					t.Fatal("fell through unsafe login")
				}
				if !installer.PathResult.Added || installer.PathResult.Source != "~/.bashrc" {
					t.Fatal("safe second target not updated")
				}
			}
			if kind == "fish-foreign" {
				data, _ := os.ReadFile(target)
				if string(data) != "# foreign\n" {
					t.Fatal("fish overwritten")
				}
			}
		})
	}
}

func TestPathBlocksAndMarkers(t *testing.T) {
	if len(ShellPathBlock) != 135 || fmt.Sprintf("%x", sha256.Sum256([]byte(ShellPathBlock))) != "65cfd1f1bc51916533f1021c6794b4c4969024e7fe2939e163e9c7a8fbdc3b38" {
		t.Fatal("block pin")
	}
	fish := "# >>> w8ro >>>\nif not contains -- \"$HOME/.local/bin\" $PATH\n    set -gx PATH \"$HOME/.local/bin\" $PATH\nend\n# <<< w8ro <<<\n"
	if FishPathBlock != fish {
		t.Fatal("fish bytes")
	}
	for _, input := range []string{ShellPathBlock, "# user\n" + ShellPathBlock + "# after\n", "", "# no LF"} {
		result, err := appendPathBlock([]byte(input), true, false)
		if err != nil {
			t.Fatal(err)
		}
		again, err := appendPathBlock(result, true, false)
		if err != nil || !bytes.Equal(result, again) {
			t.Fatal("no-op")
		}
		if input == "# no LF" && string(result) != "# no LF\n"+ShellPathBlock {
			t.Fatal("LF assembly")
		}
	}
	for _, input := range []string{strings.TrimSuffix(ShellPathBlock, "\n"), ShellPathBlock + ShellPathBlock, PathBlockStart + "\n", PathBlockEnd + "\n", PathBlockEnd + "\n" + PathBlockStart + "\n", strings.ReplaceAll(ShellPathBlock, "\n", "\r\n"), " " + ShellPathBlock, strings.Replace(ShellPathBlock, "esac", "true", 1)} {
		if _, err := appendPathBlock([]byte(input), true, false); err == nil {
			t.Fatalf("accepted conflict %q", input)
		}
	}
}

func FuzzPathMarkers(f *testing.F) {
	for _, seed := range []string{"", ShellPathBlock, PathBlockStart, PathBlockEnd, ShellPathBlock + ShellPathBlock} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, input string) {
		if len(input) > 1<<20 {
			return
		}
		out, err := appendPathBlock([]byte(input), true, false)
		if err != nil {
			return
		}
		again, err := appendPathBlock(out, true, false)
		if err != nil || !bytes.Equal(out, again) {
			t.Fatal("not idempotent")
		}
	})
}

func TestPathShadowWarning(t *testing.T) {
	for _, kind := range []string{"earlier", "later", "absent", "alias", "nonexec", "relative", "empty", "long", "many", "bad-cwd"} {
		t.Run(kind, func(t *testing.T) {
			installer := pathTestInstaller(t, "zsh")
			root := installer.Home
			canonical := filepath.Join(root, ".local/bin")
			other := filepath.Join(root, "other")
			for _, dir := range []string{canonical, other} {
				if err := os.MkdirAll(dir, 0700); err != nil {
					t.Fatal(err)
				}
			}
			binary := filepath.Join(canonical, "w8ro")
			if err := os.WriteFile(binary, []byte("sentinel"), 0700); err != nil {
				t.Fatal(err)
			}
			foreign := filepath.Join(other, "w8ro")
			if err := os.WriteFile(foreign, []byte("foreign"), 0700); err != nil {
				t.Fatal(err)
			}
			env := installer.PathEnvironment
			env.Path = other + ":" + canonical
			wantShadow, wantIncomplete, wantMember := true, false, true
			switch kind {
			case "later":
				env.Path = canonical + ":" + other
				wantShadow = false
			case "absent":
				env.Path = other
				wantMember = false
			case "alias":
				if err := os.Remove(foreign); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(binary, foreign); err != nil {
					t.Fatal(err)
				}
				wantShadow = false
			case "nonexec":
				if err := os.Chmod(foreign, 0600); err != nil {
					t.Fatal(err)
				}
				wantShadow = false
			case "relative":
				env.Path = "other:" + canonical
			case "empty":
				env.Directory = other
				env.Path = ":" + canonical
			case "long":
				env.Path = strings.Repeat("x", (64<<10)+1)
				wantShadow = false
				wantIncomplete = true
				wantMember = false
			case "many":
				env.Path = strings.Repeat(canonical+"/missing:", 257)
				wantShadow = false
				wantIncomplete = true
				wantMember = false
			case "bad-cwd":
				env.Path = "other"
				env.Directory = ""
				wantShadow = false
				wantIncomplete = true
				wantMember = false
			}
			shadow, incomplete, member := inspectPath(env, canonical)
			if shadow != wantShadow || incomplete != wantIncomplete || member != wantMember {
				t.Fatalf("%v/%v/%v", shadow, incomplete, member)
			}
			data, _ := os.ReadFile(binary)
			if string(data) != "sentinel" {
				t.Fatal("binary mutation")
			}
		})
	}
}

func TestInstallPathOrderAndRepair(t *testing.T) {
	f := newFixture(t)
	old := f.installer.Emit
	f.installer.Emit = func(e Event) {
		old(e)
		if strings.HasPrefix(e.Text, "Updated PATH") {
			data, err := os.ReadFile(filepath.Join(f.installer.Home, ".local/bin/w8ro"))
			if err != nil || !bytes.Equal(data, binaryFixture()) {
				t.Fatal("PATH before binary")
			}
			for _, call := range f.service.calls {
				if call == "install" || call == "start" {
					t.Fatal("service before PATH")
				}
			}
		}
	}
	if err := f.installer.Install(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(f.installer.Home, ".zshrc")); err != nil {
		t.Fatal(err)
	}
	f.service.calls = nil
	if err := f.installer.Install(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !f.installer.PathResult.Added {
		t.Fatal("same SHA failed to repair PATH")
	}
	if err := os.Chmod(filepath.Join(f.installer.Home, ".zshrc"), 0666); err != nil {
		t.Fatal(err)
	}
	if err := f.installer.Install(context.Background()); err != nil || !f.installer.PathResult.Manual {
		t.Fatalf("PATH failed install: %v", err)
	}
}

func TestPathEmptyAndTruncatedEntries(t *testing.T) {
	installer := pathTestInstaller(t, "zsh")
	canonical := filepath.Join(installer.Home, ".local", "bin")
	foreign := filepath.Join(installer.Home, "foreign")
	for _, directory := range []string{canonical, foreign} {
		if err := os.MkdirAll(directory, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(directory, "w8ro"), []byte("SENTINEL"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, cwd := range []string{"", canonical, foreign} {
		env := installer.PathEnvironment
		env.Path = ""
		env.Directory = cwd
		shadow, incomplete, member := inspectPath(env, canonical)
		if shadow || incomplete || member {
			t.Fatalf("empty PATH cwd=%q: %v/%v/%v", cwd, shadow, incomplete, member)
		}
		installer.PathEnvironment = env
		var events []Event
		installer.Emit = func(event Event) { events = append(events, event) }
		installer.preparePath(context.Background())
		if installer.PathResult.InProcessPath {
			t.Fatal("empty PATH counted cwd")
		}
		for _, event := range events {
			if event.Kind == "warning" {
				t.Fatalf("empty PATH warning: %+v", event)
			}
		}
	}
	for _, directory := range []string{canonical, foreign} {
		env := installer.PathEnvironment
		// The 64 KiB boundary falls immediately before _old. Processing the
		// shortened last entry would fabricate membership or a shadow candidate.
		env.Path = strings.Repeat("x", (64<<10)-len(directory)-1) + ":" + directory + "_old"
		shadow, incomplete, member := inspectPath(env, canonical)
		if shadow || !incomplete || member {
			t.Fatalf("partial %q: %v/%v/%v", directory, shadow, incomplete, member)
		}
	}
	// Explicit empty fields still denote cwd at either end of a nonempty PATH.
	for _, path := range []string{":/nonexistent-test-path", "/nonexistent-test-path:"} {
		env := installer.PathEnvironment
		env.Path = path
		env.Directory = canonical
		shadow, incomplete, member := inspectPath(env, canonical)
		if shadow || incomplete || !member {
			t.Fatalf("explicit empty: %v/%v/%v", shadow, incomplete, member)
		}
	}
}

func TestPathTargetFailureMessages(t *testing.T) {
	for _, private := range []bool{false, true} {
		t.Run(map[bool]string{false: "strict", true: "private-group"}[private], func(t *testing.T) {
			for _, shell := range []string{"zsh", "fish"} {
				for _, kind := range []string{"invalid", "missing", "unsafe"} {
					t.Run(shell+"/"+kind, func(t *testing.T) {
						installer := pathTestInstaller(t, shell)
						directory := filepath.Join(installer.Home, "startup")
						if kind == "invalid" {
							directory = "relative"
						}
						if kind == "unsafe" {
							if err := os.Mkdir(directory, 0770); err != nil {
								t.Fatal(err)
							}
							if err := os.Chmod(directory, 0770); err != nil {
								t.Fatal(err)
							}
						}
						if shell == "zsh" {
							installer.PathEnvironment.ZDOTDIRSet = true
							installer.PathEnvironment.ZDOTDIR = directory
						} else {
							installer.PathEnvironment.ConfigHome = directory
						}
						var events []Event
						installer.Emit = func(event Event) { events = append(events, event) }
						installer.preparePath(pathPermissionContext(t, installer.Home, private))
						if kind == "unsafe" && private && runtime.GOOS == "linux" {
							target := filepath.Join(directory, ".zshrc")
							if shell == "fish" {
								target = filepath.Join(directory, "fish/conf.d/w8ro.fish")
							}
							want := Event{Kind: "done", Text: "Updated PATH in " + displayPath(installer.Home, target)}
							if len(events) != 1 || events[0] != want || installer.PathResult.Manual || !installer.PathResult.Added {
								t.Fatalf("events=%+v result=%+v", events, installer.PathResult)
							}
							return
						}
						want := "Could not determine the zsh startup file; add this line to it:"
						if shell == "fish" {
							want = "Could not determine the fish configuration file; add this line to it:"
						}
						if kind != "invalid" {
							target := filepath.Join(directory, ".zshrc")
							if shell == "fish" {
								target = filepath.Join(directory, "fish/conf.d/w8ro.fish")
							}
							want = "Could not update " + displayPath(installer.Home, target) + "; add this line to it:"
						}
						if len(events) != 2 || events[0] != (Event{Kind: "warning", Text: want}) || events[1].Kind != "detail" || !installer.PathResult.Manual || installer.PathResult.Added {
							t.Fatalf("events=%+v result=%+v", events, installer.PathResult)
						}
					})
				}
			}
		})
	}
}

func TestPathPublishedUpdateSurvivesClosingErrors(t *testing.T) {
	for _, point := range []string{"directory-sync", "post-publish-snapshot", "temp-unlink", "first-signal"} {
		t.Run(point, func(t *testing.T) {
			fixture := newFixture(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			fixture.installer.PathEnvironment.updateFile = func(ctx context.Context, path, root string, update func([]byte, bool) ([]byte, error)) (bool, error) {
				added, err := localfs.UpdateLifecyclePath(ctx, path, root, update)
				if err != nil || !added {
					t.Fatalf("publish fixture: %v/%v", added, err)
				}
				if point == "first-signal" {
					cancel()
					return added, ctx.Err()
				}
				return added, fmt.Errorf("injected %s failure", point)
			}
			err := fixture.installer.Install(ctx)
			if point == "first-signal" {
				if ErrorCode(err) != "interrupted" {
					t.Fatal("interruption lost", err)
				}
			} else if err != nil {
				t.Fatal("closing error failed install", err)
			}
			result := fixture.installer.PathResult
			if !result.Added || result.Manual || result.Source != "~/.zshrc" || result.Next() != "run 'source ~/.zshrc' then 'w8ro'." {
				t.Fatalf("published result %+v", result)
			}
			updated := 0
			for _, event := range fixture.events {
				if event.Kind == "detail" || strings.Contains(event.Text, "Could not update") {
					t.Fatalf("manual instruction after publish: %+v", event)
				}
				if event.Text == "Updated PATH in ~/.zshrc" {
					updated++
				}
			}
			if updated != 1 {
				t.Fatalf("Updated count %d: %+v", updated, fixture.events)
			}
			data, readErr := os.ReadFile(filepath.Join(fixture.installer.Home, ".zshrc"))
			if readErr != nil || string(data) != ShellPathBlock {
				t.Fatalf("published bytes: %q %v", data, readErr)
			}
		})
	}
}

func pathPermissionContext(t *testing.T, path string, private bool) context.Context {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatal("missing filesystem identity")
	}
	return fsperm.WithTestPolicy(context.Background(), fsperm.Policy{Owner: uint32(os.Geteuid()), Primary: stat.Gid, Private: private})
}
