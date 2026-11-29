package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/lifecycle"
	"github.com/abenzerps/w8ro/internal/tui"
)

func TestInstallPathNextAndAfterTUI(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"new", "configured-present", "configured-missing", "manual", "fish", "bash", "bash-partial", "bash-login-source"} {
		for _, launch := range []bool{false, true} {
			t.Run(kind+map[bool]string{false: "/no-launch", true: "/TUI"}[launch], func(t *testing.T) {
				c := installCommandFixture(t)
				home := c.installer.Home
				wantSource := "~/.zshrc"
				added, manual := true, false
				c.installer.PathEnvironment.Path = filepath.Join(home, ".local/bin")
				switch kind {
				case "configured-present", "configured-missing":
					if err := os.WriteFile(filepath.Join(home, ".zshrc"), []byte(lifecycle.ShellPathBlock), 0600); err != nil {
						t.Fatal(err)
					}
					added = false
					if kind == "configured-missing" {
						c.installer.PathEnvironment.Path = ""
					}
				case "manual":
					if err := os.WriteFile(filepath.Join(home, ".zshrc"), []byte("# user\n"), 0600); err != nil {
						t.Fatal(err)
					}
					if err := os.Chmod(filepath.Join(home, ".zshrc"), 0666); err != nil {
						t.Fatal(err)
					}
					added = false
					manual = true
				case "fish":
					c.installer.PathEnvironment.Shell = "/bin/fish"
					wantSource = "~/.config/fish/conf.d/w8ro.fish"
				case "bash", "bash-partial", "bash-login-source":
					c.installer.PathEnvironment.Shell = "/bin/bash"
					wantSource = "~/.bashrc"
					if kind == "bash-partial" {
						if err := os.WriteFile(filepath.Join(home, ".profile"), []byte("# user\n"), 0400); err != nil {
							t.Fatal(err)
						}
						manual = true
					}
					if kind == "bash-login-source" {
						if err := os.WriteFile(filepath.Join(home, ".bashrc"), []byte(lifecycle.ShellPathBlock), 0600); err != nil {
							t.Fatal(err)
						}
						wantSource = "~/.profile"
					}
				}
				launched := false
				c.eligibility = func(io.Reader, io.Writer) bool { return launch }
				c.launch = func(_ io.Reader, output io.Writer) error {
					launched = true
					lease, err := lifecycle.Acquire(context.Background(), home)
					if err != nil {
						t.Fatal("lock held in TUI", err)
					}
					if err := lease.Close(); err != nil {
						t.Fatal(err)
					}
					_, err = io.WriteString(output, "TUI_DONE\n")
					return err
				}
				var out, stderr bytes.Buffer
				if code := runInstallCommand(nil, strings.NewReader(""), &out, &stderr, c); code != 0 {
					t.Fatalf("exit %d %s %s", code, out.String(), stderr.String())
				}
				post := "Open a new terminal or run: source " + wantSource + "\n"
				if launch {
					if !launched {
						t.Fatal("TUI not opened")
					}
					if added {
						if !strings.HasSuffix(out.String(), "TUI_DONE\n"+post) || strings.Count(out.String(), post) != 1 {
							t.Fatalf("post TUI %q", out.String())
						}
					} else if strings.Contains(out.String(), "Open a new terminal") {
						t.Fatal("unnecessary source line")
					}
				} else {
					next := "run 'w8ro'."
					if added || kind == "configured-missing" {
						next = "run 'source " + wantSource + "' then 'w8ro'."
					}
					if manual {
						next = "add the line above, then run 'w8ro'."
					}
					if !strings.Contains(out.String(), "next: "+next+"\n") {
						t.Fatalf("next %q", out.String())
					}
					if strings.Contains(out.String(), "Open a new terminal") {
						t.Fatal("no-launch post line")
					}
				}
			})
		}
	}
	c := installCommandFixture(t)
	c.eligibility = func(io.Reader, io.Writer) bool { return true }
	c.launch = func(io.Reader, io.Writer) error { return errors.New("sentinel") }
	var out, stderr bytes.Buffer
	if code := runInstallCommand(nil, strings.NewReader(""), &out, &stderr, c); code != 1 || !strings.HasSuffix(out.String(), "Open a new terminal or run: source ~/.zshrc\n") {
		t.Fatalf("TUI failure changed result %d %q", code, out.String())
	}
}

func goldenSection(t *testing.T, name, mode string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("../../internal/tui/testdata/lifecycle", name+".golden"))
	if err != nil {
		t.Fatal(err)
	}
	_, section, ok := strings.Cut(string(raw), "mode: "+mode+"\n")
	if !ok {
		t.Fatal("missing mode", mode)
	}
	section, _, _ = strings.Cut(section, "mode: ")
	return section
}

func TestInstallPathLifecycleGoldens(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"state01_bootstrap_final", "state02_reinstall", "state03_path_warnings", "state04_service_failed"} {
		t.Run(name, func(t *testing.T) {
			c := installCommandFixture(t)
			installer := c.installer
			installer.PathEnvironment.Path = filepath.Join(installer.Home, ".local/bin")
			if name == "state02_reinstall" {
				if err := installer.Install(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			if name == "state03_path_warnings" {
				if err := os.WriteFile(filepath.Join(installer.Home, ".zshrc"), []byte("# user\n"), 0400); err != nil {
					t.Fatal(err)
				}
				foreign := filepath.Join(installer.Home, "foreign")
				if err := os.Mkdir(foreign, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(foreign, "w8ro"), []byte("SENTINEL_FOREIGN"), 0700); err != nil {
					t.Fatal(err)
				}
				installer.PathEnvironment.Path = foreign + ":" + installer.PathEnvironment.Path
			}
			if name == "state04_service_failed" {
				installer.Service.(*installCommandFakeService).failInstall = true
			}
			var events []lifecycle.Event
			installer.Emit = func(e lifecycle.Event) { events = append(events, e) }
			installErr := installer.Install(context.Background())
			if (installErr != nil) != (name == "state04_service_failed") {
				t.Fatal("unexpected install result", installErr)
			}
			for _, mode := range []string{"dark", "light", "nocolor", "ascii", "ansi256", "plain"} {
				if mode == "ansi256" && name != "state01_bootstrap_final" {
					continue
				}
				t.Run(mode, func(t *testing.T) {
					snapshot := tui.OutputSnapshot{StdoutTTY: mode != "plain", Width: 100, Environ: []string{"TERM=xterm-256color", "LANG=en_US.UTF-8"}}
					if mode != "ansi256" {
						snapshot.Environ = append(snapshot.Environ, "COLORTERM=truecolor")
					}
					if mode == "light" {
						snapshot.Environ = append(snapshot.Environ, "COLORFGBG=0;15")
					}
					if mode == "nocolor" {
						snapshot.Environ = append(snapshot.Environ, "NO_COLOR=1")
					}
					if mode == "ascii" {
						snapshot.Environ = append(snapshot.Environ, "LC_ALL=C")
					}
					var buffer bytes.Buffer
					if name == "state01_bootstrap_final" && mode == "plain" {
						buffer.WriteString("w8ro install: downloaded v1.4.2 (darwin/arm64) - SHA-256 verified\n")
					}
					view := tui.NewInlineView(&buffer, tui.DetectOutputMode(snapshot), tui.InlineHeader{Action: "install", From: "v1.4.2"}, tui.InlineOptions{NoHeader: name == "state01_bootstrap_final", Ticks: make(chan time.Time)})
					view.Begin()
					for _, event := range events {
						if event.Kind == "detail" {
							view.Detail(event.Text)
							continue
						}
						status := tui.StepDone
						if event.Kind == "warning" {
							status = tui.StepWarning
						}
						view.Note(status, event.Text)
					}
					if installErr != nil {
						view.Note(tui.StepFailed, installErrorText(lifecycle.ErrorCode(installErr)))
					} else {
						view.Next(installer.PathResult.Next())
					}
					if err := view.Close(); err != nil {
						t.Fatal(err)
					}
					want := goldenSection(t, name, mode)
					got := buffer.String()
					if mode != "plain" {
						frames := strings.Split(want, "---\n")
						want = frames[len(frames)-1]
						up := regexp.MustCompile("\x1b\\[[0-9]+A")
						positions := up.FindAllStringIndex(got, -1)
						if len(positions) > 0 {
							got = got[positions[len(positions)-1][1]:]
						}
						for _, escape := range []string{"\x1b[?25l", "\x1b[?25h", "\r\x1b[2K"} {
							got = strings.ReplaceAll(got, escape, "")
						}
					}
					if got != want {
						t.Fatalf("golden mismatch\nwant %q\n got %q", want, got)
					}
				})
			}
		})
	}
}

type installPathCancelWriter struct {
	bytes.Buffer
	cancel context.CancelFunc
}

func (writer *installPathCancelWriter) Write(data []byte) (int, error) {
	n, err := writer.Buffer.Write(data)
	if bytes.Contains(data, []byte("Updated PATH in ~/.zshrc")) {
		writer.cancel()
	}
	return n, err
}

func (writer *installPathCancelWriter) WriteString(text string) (int, error) {
	return writer.Write([]byte(text))
}

func TestInstallPathPublishedInterruption(t *testing.T) {
	t.Parallel()
	c := installCommandFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c.context = func() (context.Context, func()) { return ctx, func() {} }
	output := &installPathCancelWriter{cancel: cancel}
	var stderr bytes.Buffer
	code := runInstallCommand([]string{"--no-launch"}, strings.NewReader(""), output, &stderr, c)
	text := output.String()
	if code != 130 || strings.Count(text, "Updated PATH in ~/.zshrc") != 1 || !strings.Contains(text, "Interrupted; run the installer again to finish.") {
		t.Fatalf("exit=%d output=%q", code, text)
	}
	for _, forbidden := range []string{"Could not update", "export PATH=", "next:", "Open a new terminal"} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("unexpected %q: %q", forbidden, text)
		}
	}
	data, err := os.ReadFile(filepath.Join(c.installer.Home, ".zshrc"))
	if err != nil || string(data) != lifecycle.ShellPathBlock {
		t.Fatalf("published target %q %v", data, err)
	}
}
