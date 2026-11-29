//go:build heavy && (darwin || linux)

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/charmbracelet/x/term"
	"golang.org/x/sys/unix"
)

func installerBuildCommand(t *testing.T, tags string) string {
	t.Helper()
	goTool := filepath.Join(runtime.GOROOT(), "bin", "go") //nolint:staticcheck // Match the pinned test compiler.
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	binary := filepath.Join(t.TempDir(), "w8ro")
	args := []string{"build", "-mod=readonly", "-trimpath", "-o", binary, "-ldflags", "-X " + versionSymbol + "=v1.4.2 -X " + revisionSymbol + "=" + strings.Repeat("a", 40)}
	if tags != "" {
		args = append(args, "-tags", tags)
	}
	args = append(args, "./cmd/w8ro")
	c := exec.CommandContext(ctx, goTool, args...)
	c.Dir = root
	c.Env = append(os.Environ(), "CGO_ENABLED=0", "GOTOOLCHAIN=local", "GOPROXY=off", "GOSUMDB=off")
	if output, err := c.CombinedOutput(); err != nil {
		t.Fatalf("test build: %v %s", err, output)
	}
	return binary
}
func TestInstallerProductionBoundary(t *testing.T) {
	started := time.Now()
	binary := installerBuildCommand(t, "")
	raw, err := os.ReadFile(binary)
	if err != nil {
		t.Fatal(err)
	}
	for _, marker := range []string{"bootstrapTestComposition", "bootstraptest tui-ready", "BOOTSTRAP_TEST_PAUSE"} {
		if bytes.Contains(raw, []byte(marker)) {
			t.Fatalf("test seam in production: %s", marker)
		}
	}
	goTool := filepath.Join(runtime.GOROOT(), "bin", "go") //nolint:staticcheck // Match the pinned compiler.
	for _, tag := range []string{"", "bootstraptest"} {
		c := exec.Command(goTool, "list", "-tags", tag, "-f", "{{.GoFiles}}", "../../cmd/w8ro")
		out, err := c.Output()
		if err != nil {
			t.Fatal(err)
		}
		hasTest := bytes.Contains(out, []byte("install_bootstrap_testmain.go"))
		hasMain := bytes.Contains(out, []byte(" main.go"))
		if hasTest != (tag != "") || hasMain != (tag == "") {
			t.Fatalf("entry-point selection: %s", out)
		}
	}
	c := exec.Command(binary, "version", "--json")
	if out, err := c.CombinedOutput(); err != nil || !bytes.Contains(out, []byte("v1.4.2")) {
		t.Fatalf("production version: %v %s", err, out)
	}
	t.Logf("production boundary duration=%s", time.Since(started))
}
func realInstaller(t *testing.T, payload []byte, route string, handler http.HandlerFunc) *installerScriptFixture {
	t.Helper()
	_, _, root := testConfiguration(t)
	home := filepath.Join(root, "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(handler)
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.StartTLS()
	t.Cleanup(server.Close)
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	ca := filepath.Join(root, "test-ca.pem")
	if err := os.WriteFile(ca, cert, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(payload)
	inv := releaseInventory{Version: "v1.4.2", Commit: strings.Repeat("a", 40)}
	for _, target := range releaseTargets {
		inv.Artifacts = append(inv.Artifacts, inventoryArtifact{target.name, int64(len(payload)), hex.EncodeToString(sum[:])})
	}
	f := &installerScriptFixture{home: home, root: root, inv: inv, script: string(renderInstaller(inv, server.URL+route))}
	f.replaceTool(t, "/usr/bin/curl", "exec /usr/bin/curl -q --cacert "+shellLiteral(ca)+" \"$@\"\n")
	return f
}
func TestInstallerRealTransport(t *testing.T) {
	for _, kind := range []string{"ok", "redirect3", "redirect4", "downgrade", "http-error", "chunked-long", "short", "hash", "untrusted", "length-cap", "redirect-credentials"} {
		t.Run(kind, func(t *testing.T) {
			payload := []byte("#!/bin/sh\nexit 0\n")
			f := realInstaller(t, payload, "/"+kind, func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
					t.Error("unexpected transport credential")
				}
				switch {
				case strings.HasPrefix(r.URL.Path, "/redirect3"):
					http.Redirect(w, r, "/r2", http.StatusFound)
				case strings.HasPrefix(r.URL.Path, "/redirect4"):
					http.Redirect(w, r, "/r3", http.StatusFound)
				case r.URL.Path == "/r3":
					http.Redirect(w, r, "/r2", http.StatusFound)
				case r.URL.Path == "/r2":
					http.Redirect(w, r, "/r1", http.StatusFound)
				case r.URL.Path == "/r1":
					http.Redirect(w, r, "/ok", http.StatusFound)
				case kind == "redirect-credentials":
					http.Redirect(w, r, "https://SENTINEL:SECRET@"+r.Host+"/ok", http.StatusFound)
				case kind == "downgrade":
					http.Redirect(w, r, "http://127.0.0.1:1/blocked", http.StatusFound)
				case kind == "http-error":
					w.WriteHeader(503)
				case kind == "length-cap":
					w.Header().Set("Content-Length", "134217729")
					w.WriteHeader(200)
				case kind == "chunked-long":
					w.WriteHeader(200)
					w.(http.Flusher).Flush()
					w.Write(bytes.Repeat([]byte("x"), 1<<20))
				case kind == "short":
					w.Write(payload[:3])
				case kind == "hash":
					w.Write(bytes.Repeat([]byte("x"), len(payload)))
				default:
					w.Write(payload)
				}
			})
			if kind == "untrusted" {
				os.WriteFile(f.curl, []byte("#!/bin/sh\nexec /usr/bin/curl -q \"$@\"\n"), 0o700)
			}
			code, out, stderr := f.run(t, nil)
			want := 1
			if kind == "ok" || kind == "redirect3" {
				want = 0
			}
			if code != want {
				t.Fatalf("exit %d want %d %s/%s", code, want, out, stderr)
			}
			if want == 1 {
				expected := "download_failed"
				if kind == "hash" {
					expected = "checksum_mismatch"
				}
				if !strings.Contains(stderr, "("+expected+")") {
					t.Fatal(stderr)
				}
			}
			f.assertClean(t)
		})
	}
}

type installerPTYBuffer struct {
	mu   sync.Mutex
	data bytes.Buffer
}

func (b *installerPTYBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.data.Write(p)
}
func (b *installerPTYBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.data.String()
}
func waitInstallerText(ctx context.Context, stdout, stderr *installerPTYBuffer, text string, exited <-chan struct{}, exitError func() error) error {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if strings.Contains(stderr.String(), text) {
			return nil
		}
		select {
		case <-exited:
			err := exitError()
			code := 0
			if err != nil {
				code = -1
				if exit, ok := err.(*exec.ExitError); ok {
					code = exit.ExitCode()
				}
			}
			return fmt.Errorf("child exited before %q: exit=%d (%v) stdout=%q stderr=%q", text, code, err, stdout.String(), stderr.String())
		case <-ctx.Done():
			return fmt.Errorf("waiting for %q: %w stdout=%q stderr=%q", text, ctx.Err(), stdout.String(), stderr.String())
		case <-ticker.C:
		}
	}
}

func TestInstallerWaitObservesEarlyExit(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, "/bin/sh", "-c", "printf SENTINEL_STDOUT; printf SENTINEL_STDERR >&2; exit 17")
	command.Env = []string{"PATH=/usr/bin:/bin", "LC_ALL=C"}
	var stdout, stderr installerPTYBuffer
	command.Stdout, command.Stderr = &stdout, &stderr
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	var runErr error
	go func() { runErr = command.Wait(); close(exited) }()
	defer func() { cancel(); <-exited }()
	err := waitInstallerText(ctx, &stdout, &stderr, "missing-marker", exited, func() error { return runErr })
	if err == nil || ctx.Err() != nil {
		t.Fatalf("early exit was hidden: %v", err)
	}
	for _, text := range []string{"exit=17", "SENTINEL_STDOUT", "SENTINEL_STDERR"} {
		if !strings.Contains(err.Error(), text) {
			t.Fatalf("missing %s: %v", text, err)
		}
	}
}
func TestInstallerEndToEnd(t *testing.T) {
	started := time.Now()
	binary := installerBuildCommand(t, "bootstraptest")
	payload, err := os.ReadFile(binary)
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"nonterminal", "pty", "interrupt", "term", "hup", "missing-ps", "background", "no-tty", "failed-ps", "ascii", "ci", "dumb", "tty-lost", "download-error", "download-interrupt"} {
		t.Run(kind, func(t *testing.T) {
			f := realInstaller(t, payload, "", func(w http.ResponseWriter, r *http.Request) { w.Write(payload) })
			if kind == "nonterminal" {
				for iteration := range 2 {
					code, out, stderr := f.run(t, nil)
					if code != 0 || !strings.Contains(out, "Updated PATH") || !strings.Contains(stderr, "bootstraptest service: install") {
						t.Fatalf("install %d: %d %s/%s", iteration, code, out, stderr)
					}
					f.assertClean(t)
					installed := filepath.Join(f.home, ".local", "bin", "w8ro")
					st, err := os.Stat(installed)
					if err != nil || st.Mode().Perm() != 0o700 || st.Sys().(*syscall.Stat_t).Nlink != 1 {
						t.Fatal("installed postcondition", err)
					}
					data, _ := os.ReadFile(installed)
					if !bytes.Equal(data, payload) {
						t.Fatal("wrong installed bytes")
					}
					profile := filepath.Join(f.home, ".bashrc")
					raw, _ := os.ReadFile(profile)
					if !bytes.Contains(raw, []byte("# >>> w8ro >>>")) {
						t.Fatal("PATH block absent")
					}
					if iteration == 0 {
						os.WriteFile(profile, []byte("# needs repair\n"), 0o600)
						os.Chmod(installed, 0o600)
					}
				}
				return
			}
			if kind == "tty-lost" {
				f.script = strings.Replace(f.script, "run_child 5</dev/tty", "run_child 5</nonexistent/bootstrap-test-tty", 1)
			}
			if kind == "missing-ps" {
				f.script = strings.ReplaceAll(f.script, "/bin/ps", "/nonexistent/ps")
			}
			if kind == "failed-ps" {
				f.replaceTool(t, "/bin/ps", "printf '1 1\\n'; exit 1\n")
			}
			if kind == "background" {
				f.replaceTool(t, "/bin/ps", "printf '123 456\\n'\n")
			}
			if kind == "download-error" {
				os.WriteFile(f.curl, []byte("#!/bin/sh\nexit 22\n"), 0o700)
			}
			if kind == "download-interrupt" {
				os.WriteFile(f.curl, []byte("#!/bin/sh\nprintf 'bootstraptest download-wait\\n' >&2\nexec /bin/sleep 600\n"), 0o700)
				f.script = strings.Replace(f.script, "2>/dev/null & curl_pid", "& curl_pid", 1)
			}
			master, slave := openInstallerPTY(t)
			defer master.Close()
			defer slave.Close()
			baseline, err := term.GetState(master.Fd())
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
			defer cancel()
			c := exec.CommandContext(ctx, "/bin/sh", "-s")
			c.Stdin = strings.NewReader(f.script)
			c.Stdout = slave
			var stdout, stderr installerPTYBuffer
			c.Stderr = &stderr
			pause := ""
			if kind == "interrupt" || kind == "term" {
				pause = "install"
			}
			if kind == "hup" {
				pause = "tui"
			}
			c.Env = []string{"HOME=" + f.home, "PATH=/usr/bin:/bin", "LANG=en_US.UTF-8", "TERM=xterm-256color", "NO_COLOR=1", "SHELL=/bin/bash", "BOOTSTRAP_TEST_PAUSE=" + pause}
			if kind == "ascii" {
				c.Env = append(c.Env, "LANG=C")
			}
			if kind == "ci" {
				c.Env = append(c.Env, "CI=1")
			}
			if kind == "dumb" {
				c.Env = append(c.Env, "TERM=dumb")
			}
			c.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: kind != "no-tty", Ctty: 1}
			if err := c.Start(); err != nil {
				t.Fatal(err)
			}
			read := make(chan struct{})
			go func() { io.Copy(&stdout, master); close(read) }()
			exited := make(chan struct{})
			var runErr error
			go func() { runErr = c.Wait(); close(exited) }()
			defer func() { _ = unix.Kill(-c.Process.Pid, unix.SIGKILL); <-exited; _ = master.Close(); <-read }()
			waitFor := func(text string) {
				t.Helper()
				if err := waitInstallerText(ctx, &stdout, &stderr, text, exited, func() error {
					_ = slave.Close()
					select {
					case <-read:
					case <-ctx.Done():
					}
					return runErr
				}); err != nil {
					t.Fatal(err)
				}
			}
			switch kind {
			case "interrupt":
				waitFor("bootstraptest install-wait")
				master.Write([]byte{3})
			case "term":
				waitFor("bootstraptest install-wait")
				c.Process.Signal(syscall.SIGTERM)
			case "hup":
				waitFor("bootstraptest tui-ready")
				unix.Kill(-c.Process.Pid, unix.SIGHUP)
			case "pty", "ascii", "ci", "dumb":
				waitFor("bootstraptest tui-ready")
				master.Write([]byte("q"))
			case "download-interrupt":
				waitFor("bootstraptest download-wait")
				c.Process.Signal(syscall.SIGTERM)
			}
			select {
			case <-exited:
			case <-ctx.Done():
				t.Fatalf("PTY timeout: %s/%s", stdout.String(), stderr.String())
			}
			want := 0
			if kind == "interrupt" || kind == "term" || kind == "hup" || kind == "download-interrupt" {
				want = 130
			}
			if kind == "download-error" || kind == "tty-lost" {
				want = 1
			}
			code := 0
			if runErr != nil {
				exit, ok := runErr.(*exec.ExitError)
				if !ok {
					t.Fatal(runErr)
				}
				code = exit.ExitCode()
			}
			if code != want {
				t.Fatalf("PTY exit %d want %d %s/%s", code, want, stdout.String(), stderr.String())
			}
			after, err := term.GetState(master.Fd())
			if err != nil || !reflect.DeepEqual(after, baseline) {
				t.Fatal("terminal state not restored")
			}
			slave.Close()
			select {
			case <-read:
			case <-ctx.Done():
				t.Fatal("PTY reader retained")
			}
			text := strings.ReplaceAll(stdout.String(), "\r\n", "\n")
			if kind == "interrupt" || kind == "term" || kind == "hup" {
				if strings.Count(stderr.String(), "bootstraptest signal:") != 1 || strings.Count(text, "Interrupted; run the installer again to finish.") != 1 {
					t.Fatalf("duplicate/missing signal %s/%s", text, stderr.String())
				}
			}
			if kind == "ascii" && (!strings.Contains(text, "w8ro v1.4.2 - install") || !strings.Contains(text, "[ok] Downloaded")) {
				t.Fatalf("ASCII frame %q", text)
			}
			if (kind == "ci" || kind == "dumb") && (strings.Contains(text, "Downloading") || !strings.Contains(text, "w8ro install: Downloaded")) {
				t.Fatalf("plain frame %q", text)
			}
			if kind == "pty" {
				if !strings.Contains(text, "bootstraptest tui-input: q") {
					t.Fatal("stdin not redirected from pipe to tty")
				}
				expected := "w8ro v1.4.2 · install\n  ● Downloading v1.4.2\r\x1b[2K  ✓ Downloaded v1.4.2 (" + nativeInstallerPlatform() + ") · SHA-256 verified\n"
				if !strings.HasPrefix(text, expected) {
					t.Fatalf("download frame %q", text)
				}
			}
			if kind == "missing-ps" || kind == "background" || kind == "failed-ps" || kind == "no-tty" {
				if strings.Contains(stderr.String(), "tui-ready") {
					t.Fatal("ineligible TUI launched")
				}
			}
			if kind == "download-error" {
				if !strings.HasSuffix(text, "  ● Downloading v1.4.2\n") || !strings.HasPrefix(stderr.String(), "  ✗ Download failed.") || strings.Count(stderr.String(), "\n") != 1 {
					t.Fatalf("failure overlaps active line: %q/%q", text, stderr.String())
				}
			}

			if kind == "download-interrupt" {
				if strings.Count(text, "  ! Interrupted; run the installer again to finish.\n") != 1 || strings.Contains(text, "warning: ") {
					t.Fatalf("rich download interrupt %q", text)
				}
			}
			if kind == "tty-lost" && (!strings.Contains(stderr.String(), "(permission_denied)") || strings.Contains(stderr.String(), "/nonexistent")) {
				t.Fatalf("unsafe tty failure %q", stderr.String())
			}
			f.assertClean(t)
			stages, _ := filepath.Glob(filepath.Join(f.home, ".local", "bin", ".w8ro.stage.*"))
			if len(stages) != 0 {
				t.Fatal("stage retained")
			}
		})
	}
	t.Logf("bootstrap end-to-end duration=%s", time.Since(started))
}
