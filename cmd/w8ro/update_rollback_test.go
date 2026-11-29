package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/lifecycle"
	w8runtime "github.com/abenzerps/w8ro/internal/runtime"
	"github.com/abenzerps/w8ro/internal/tui"
	"github.com/abenzerps/w8ro/internal/update"
)

func rollbackCLIBytes(mark byte) []byte {
	raw := make([]byte, 64)
	if runtime.GOOS == "darwin" {
		binary.LittleEndian.PutUint32(raw, 0xfeedfacf)
		binary.LittleEndian.PutUint32(raw[4:], 0x100000c)
		binary.LittleEndian.PutUint32(raw[12:], 2)
	} else {
		copy(raw, []byte{0x7f, 'E', 'L', 'F', 2, 1, 1})
		binary.LittleEndian.PutUint16(raw[16:], 2)
		binary.LittleEndian.PutUint16(raw[18:], 62)
		binary.LittleEndian.PutUint32(raw[20:], 1)
		binary.LittleEndian.PutUint16(raw[52:], 64)
	}
	return append(raw, mark)
}
func rollbackCLI(t *testing.T, kind string) updateComposition {
	t.Helper()
	base := installCommandFixture(t)
	home, e := filepath.EvalSymlinks(base.installer.Home)
	if e != nil {
		t.Fatal(e)
	}
	os.MkdirAll(filepath.Join(home, ".local/bin"), 0700)
	c, b := rollbackCLIBytes('C'), rollbackCLIBytes('B')
	os.WriteFile(filepath.Join(home, ".local/bin/w8ro"), c, 0700)
	if kind != "nothing" {
		os.WriteFile(filepath.Join(home, ".local/bin/.w8ro.previous"), b, 0600)
	}
	service := base.installer.Service.(*installCommandFakeService)
	service.report.Lifecycle = w8runtime.StatusInstalledLoadedRunning
	if runtime.GOOS == "linux" {
		service.report.Enablement = w8runtime.EnablementDisabled
	}
	id := func(path string) lifecycle.Identity {
		raw, _ := os.ReadFile(path)
		if bytes.Equal(raw, b) {
			return lifecycle.Identity{Version: "v1.4.0", Revision: "B"}
		}
		return lifecycle.Identity{Version: "v1.4.2", Revision: "C"}
	}
	u := update.Updater{Home: home, Version: "v1.4.2", UID: os.Geteuid(), Platform: runtime.GOOS + "/" + runtime.GOARCH, PlatformAdmission: base.installer.PlatformAdmission, Admission: base.installer.Admission, Engine: lifecycle.Replacement{Service: service, Wait: base.installer.Wait, Probe: func(context.Context) lifecycle.Health {
		if service.report.Lifecycle != w8runtime.StatusInstalledLoadedRunning {
			return lifecycle.Health{Refused: true}
		}
		return lifecycle.Health{Valid: true, Ready: true, Serving: true, Identity: id(filepath.Join(home, ".local/bin/w8ro"))}
	}}}
	u.Run = func(_ context.Context, path string, args []string) ([]byte, int, error) {
		i := id(path)
		if kind == "legacy" && i.Revision == "B" {
			if len(args) == 2 {
				return nil, 2, nil
			}
			return []byte("w8ro " + i.Version + "\nrevision " + i.Revision + "\n"), 0, nil
		}
		return []byte(fmt.Sprintf(`{"schema_version":1,"version":%q,"revision":%q}`, i.Version, i.Revision)), 0, nil
	}
	return updateComposition{updater: u, snapshot: base.snapshot, context: base.context}
}
func rollbackOutputMode(name string) tui.OutputSnapshot {
	s := tui.OutputSnapshot{StdoutTTY: name != "plain", Width: 160, Environ: []string{"TERM=xterm-256color", "COLORTERM=truecolor", "LANG=en_US.UTF-8"}}
	switch name {
	case "light":
		s.Environ = append(s.Environ, "COLORFGBG=0;15")
	case "nocolor":
		s.Environ = append(s.Environ, "NO_COLOR=1")
	case "ascii":
		s.Environ = append(s.Environ, "LC_ALL=C")
	}
	return s
}
func finalRollbackFrame(text string) string {
	up := regexp.MustCompile("\x1b\\[[0-9]+A")
	positions := up.FindAllStringIndex(text, -1)
	if len(positions) > 0 {
		text = text[positions[len(positions)-1][1]:]
	}
	for _, escape := range []string{"\x1b[?25l", "\x1b[?25h", "\r\x1b[2K"} {
		text = strings.ReplaceAll(text, escape, "")
	}
	return text
}
func TestRollbackCLIGoldens(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"success", "nothing", "legacy"} {
		t.Run(kind, func(t *testing.T) {
			var generated strings.Builder
			name := "rollback_" + kind
			if kind == "success" {
				name = "state11_rollback_final"
			}
			for _, mode := range []string{"dark", "light", "nocolor", "ascii", "plain"} {
				t.Run(mode, func(t *testing.T) {
					c := rollbackCLI(t, kind)
					c.snapshot = func(io.Writer) tui.OutputSnapshot { return rollbackOutputMode(mode) }
					var out, errout bytes.Buffer
					wantCode := 1
					if kind == "success" {
						wantCode = 0
					}
					if code := runUpdateCommand([]string{"--rollback"}, &out, &errout, c); code != wantCode {
						t.Fatal(code, out.String(), errout.String())
					}
					got := out.String()
					if mode != "plain" {
						got = finalRollbackFrame(got)
					}
					if kind == "success" && runtime.GOOS == "linux" {
						got = strings.ReplaceAll(got, "w8ro.service", "com.w8ro.gateway")
					}
					generated.WriteString("mode: " + mode + "\n" + got)
					if os.Getenv("W8RO_UPDATE_GOLDEN") == "1" && kind != "success" {
						return
					}
					want := goldenSection(t, name, mode)
					if mode != "plain" {
						frames := strings.Split(want, "---\n")
						want = frames[len(frames)-1]
					}
					if got != want {
						t.Fatalf("golden mismatch\nwant %q\n got %q", want, got)
					}
				})
			}
			if os.Getenv("W8RO_UPDATE_GOLDEN") == "1" && kind != "success" {
				if err := os.WriteFile(filepath.Join("../../internal/tui/testdata/lifecycle", name+".golden"), []byte(generated.String()), 0600); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}
func TestRollbackCLIInterrupt(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"before", "deferred"} {
		t.Run(kind, func(t *testing.T) {
			c := rollbackCLI(t, "success")
			ctx, guard := lifecycle.NewSignalContext(context.Background())
			defer guard.Cancel()
			c.context = func() (context.Context, func()) { return ctx, func() {} }
			if kind == "before" {
				c.updater.Admission = func(context.Context) error { guard.Receive(); return ctx.Err() }
			} else {
				c.updater.Engine.Service.(*installCommandFakeService).onStop = func() {
					if guard.Receive() {
						t.Error("critical handler released")
					}
				}
			}
			var out, errout bytes.Buffer
			if code := runUpdateCommand([]string{"--rollback"}, &out, &errout, c); code != 130 {
				t.Fatal(code, out.String())
			}
			if !strings.Contains(out.String(), "Interrupted; run 'w8ro version' to see which version is installed.") {
				t.Fatal(out.String())
			}
			raw, _ := os.ReadFile(filepath.Join(c.updater.Home, ".local/bin/w8ro"))
			want := rollbackCLIBytes('C')
			if kind == "deferred" {
				want = rollbackCLIBytes('B')
				if !strings.Contains(out.String(), "Replaced binary") {
					t.Fatal("committed frame lost")
				}
			}
			if !bytes.Equal(raw, want) {
				t.Fatal("interrupted version")
			}
		})
	}
}
func TestRollbackCLIDevelopmentAndNotInstalled(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"dev", "missing"} {
		c := updateCommandFixture(t)
		if kind == "missing" {
			c.updater.Version = "v1.4.2"
		}
		var out, errout bytes.Buffer
		want := 0
		if kind == "missing" {
			want = 1
		}
		if code := runUpdateCommand([]string{"--rollback"}, &out, &errout, c); code != want {
			t.Fatal(code, out.String())
		}
		entries, _ := os.ReadDir(c.updater.Home)
		if len(entries) != 0 {
			t.Fatal("admission created files")
		}
	}
}
