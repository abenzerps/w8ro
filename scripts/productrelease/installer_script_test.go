package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

type installerScriptFixture struct {
	home, root, script, payload, trace, curl string
	inv                                      releaseInventory
}

func newInstallerScript(t *testing.T, body string) *installerScriptFixture {
	t.Helper()
	_, _, root := testConfiguration(t)
	home := filepath.Join(root, "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	payload := []byte(body)
	sum := sha256.Sum256(payload)
	f := &installerScriptFixture{home: home, root: root, payload: filepath.Join(root, "payload"), trace: filepath.Join(root, "trace")}
	if err := os.WriteFile(f.payload, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	f.inv = releaseInventory{Version: "v1.4.2", Commit: strings.Repeat("a", 40)}
	for _, target := range releaseTargets {
		f.inv.Artifacts = append(f.inv.Artifacts, inventoryArtifact{target.name, int64(len(payload)), hex.EncodeToString(sum[:])})
	}
	f.script = string(renderInstaller(f.inv, "https://example.invalid/releases"))
	f.replaceTool(t, "/usr/bin/curl", fmt.Sprintf("printf '%%s\\n' \"$@\" >%s\n/bin/cat %s\n", shellLiteral(f.trace), shellLiteral(f.payload)))
	return f
}
func (f *installerScriptFixture) replaceTool(t *testing.T, literal, body string) {
	t.Helper()
	path := filepath.Join(f.root, "tool-"+strconv.Itoa(len(f.script))+"-"+filepath.Base(literal))
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o700); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(f.script, literal) {
		t.Fatalf("missing seam %s", literal)
	}
	f.script = strings.ReplaceAll(f.script, literal, shellLiteral(path))
	if literal == "/usr/bin/curl" {
		f.curl = path
	}
}
func (f *installerScriptFixture) run(t *testing.T, args []string, env ...string) (int, string, string) {
	t.Helper()
	path := filepath.Join(f.root, "installer.sh")
	if err := os.WriteFile(path, []byte(f.script), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c := exec.CommandContext(ctx, "/bin/sh", append([]string{path}, args...)...)
	c.WaitDelay = 2 * time.Second
	c.Env = append([]string{"HOME=" + f.home, "PATH=/nonexistent", "LANG=C.UTF-8", "TERM=dumb", "SHELL=/bin/bash"}, env...)
	var stdout, stderr bytes.Buffer
	c.Stdout = &stdout
	c.Stderr = &stderr
	err := c.Run()
	code := 0
	if err != nil {
		if ctx.Err() != nil {
			t.Fatal("script did not terminate")
		}
		exit, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatal(err)
		}
		code = exit.ExitCode()
	}
	return code, stdout.String(), stderr.String()
}
func (f *installerScriptFixture) assertClean(t *testing.T) {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(f.home, ".w8ro-install.*"))
	if err != nil || len(paths) != 0 {
		t.Fatalf("bootstrap retained %v %v", paths, err)
	}
}
func TestInstallerScriptPreflight(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"root", "unsupported-os", "linux-arm", "rosetta", "old-macos", "bad-macos", "macos-failure", "macos-leading-zero", "huge-major", "extra-newline", "relative-home", "home-owner", "home-group-write", "home-other-write", "home-symlink", "missing-ps", "failed-ps", "proxy-credentials", "usage"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newInstallerScript(t, "#!/bin/sh\nexit 0\n")
			want := 1
			codeName := "unsupported_platform"
			var env, args []string
			switch name {
			case "root":
				f.replaceTool(t, "/usr/bin/id", "printf '0\\n'\n")
				codeName = "root_refused"
			case "unsupported-os":
				f.replaceTool(t, "/usr/bin/uname", "printf 'FreeBSD\\n'\n")
			case "linux-arm":
				f.replaceTool(t, "/usr/bin/uname", "if [ \"$1\" = -s ]; then echo Linux; else echo aarch64; fi\n")
			case "rosetta", "old-macos", "bad-macos", "macos-failure", "macos-leading-zero", "huge-major", "extra-newline":
				f.replaceTool(t, "/usr/bin/uname", "if [ \"$1\" = -s ]; then echo Darwin; else exit 77; fi\n")
				f.replaceTool(t, "/usr/sbin/sysctl", "[ \"$1 $2\" = '-n hw.optional.arm64' ] || exit 1\nprintf '1\\n'\n")
				value := "13.0"
				if name == "old-macos" {
					value = "12.9"
				}
				if name == "bad-macos" {
					value = "13..0"
				}
				if name == "macos-leading-zero" {
					value = "000013.0"
				}
				if name == "huge-major" {
					value = strings.Repeat("9", 100) + ".0"
				}
				if name == "extra-newline" {
					value = "13.0\n"
				}
				body := "[ \"$1\" = -productVersion ] || exit 1\nprintf '%s\\n' " + shellLiteral(value) + "\n"
				if name == "macos-failure" {
					body = "exit 1\n"
				}
				f.replaceTool(t, "/usr/bin/sw_vers", body)
				if name == "rosetta" || name == "macos-leading-zero" || name == "huge-major" {
					want = 0
					f.replaceTool(t, "/usr/bin/shasum", "printf '%s  payload\\n' "+shellLiteral(f.inv.Artifacts[0].SHA256)+"\n")
				}
			case "relative-home":
				env = []string{"HOME=relative"}
				codeName = "permission_denied"
			case "home-owner":
				f.replaceTool(t, "/bin/ls", "printf 'drwx------ 1 987654321 0 1 Jan 1 home\\n'\n")
				codeName = "permission_denied"
			case "home-group-write", "home-other-write":
				mode := os.FileMode(0o720)
				if name == "home-other-write" {
					mode = 0o702
				}
				os.Chmod(f.home, mode)
				codeName = "permission_denied"
			case "home-symlink":
				link := filepath.Join(f.root, "linked")
				os.Symlink(f.home, link)
				env = []string{"HOME=" + link}
				codeName = "permission_denied"
			case "missing-ps":
				f.script = strings.ReplaceAll(f.script, "/bin/ps", "/nonexistent/ps")
				want = 0
			case "failed-ps":
				f.replaceTool(t, "/bin/ps", "exit 1\n")
				want = 0
			case "proxy-credentials":
				env = []string{"HTTPS_PROXY=https://SENTINEL:SECRET@example.invalid"}
				codeName = "permission_denied"
			case "usage":
				args = []string{"--bad"}
				codeName = "invalid_arguments"
				want = 2
			}
			code, out, stderr := f.run(t, args, env...)
			if code != want {
				t.Fatalf("exit %d want %d; %s/%s", code, want, out, stderr)
			}
			if want != 0 {
				if !strings.Contains(stderr, "("+codeName+")") || strings.Count(stderr, "\n") != 1 || strings.Contains(stderr, f.home) || strings.Contains(stderr, "SENTINEL") {
					t.Fatalf("unsafe error %q", stderr)
				}
				if _, err := os.Stat(f.trace); !os.IsNotExist(err) {
					t.Fatal("preflight downloaded")
				}
			}
			f.assertClean(t)
		})
	}
}
func TestInstallerScriptExitAndCleanup(t *testing.T) {
	t.Parallel()
	for _, code := range []int{0, 1, 2, 130} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			t.Parallel()
			f := newInstallerScript(t, fmt.Sprintf("#!/bin/sh\n[ \"$*\" = 'install --from-bootstrap' ] || exit 99\nexit %d\n", code))
			got, out, stderr := f.run(t, nil, "W8RO_ARTIFACT_ROOT=http://evil.invalid", "CURL_URL=http://evil.invalid")
			if got != code || stderr != "" || out != "w8ro install: Downloaded v1.4.2 ("+nativeInstallerPlatform()+") - SHA-256 verified\n" {
				t.Fatalf("exit/output %d %q %q", got, out, stderr)
			}
			raw, _ := os.ReadFile(f.trace)
			for _, arg := range []string{"-q\n", "--proto\n=https\n", "--proto-redir\n=https\n", "--tlsv1.2\n", "--max-redirs\n3\n", "--max-filesize\n134217728\n", "--connect-timeout\n10\n", "--max-time\n600\n", "--speed-time\n30\n", "https://example.invalid/releases/v1.4.2/w8ro-"} {
				if !strings.Contains(string(raw), arg) {
					t.Fatalf("missing curl args %q: %s", arg, raw)
				}
			}
			f.assertClean(t)
		})
	}
}
func TestInstallerScriptRestoresCallerUmask(t *testing.T) {
	t.Parallel()
	statMode := "-c %a"
	if nativeInstallerPlatform() == "darwin/arm64" {
		statMode = "-f %Lp"
	}
	f := newInstallerScript(t, "#!/bin/sh\n"+
		"[ \"$*\" = 'install --from-bootstrap' ] || exit 99\n"+
		"printf 'SENTINEL_CHILD_UMASK='; umask\n"+
		"printf 'SENTINEL_BOOTSTRAP_MODE='; /usr/bin/stat "+statMode+" \"${0%/*}\"\n")
	installer := filepath.Join(f.root, "generated-installer.sh")
	if err := os.WriteFile(installer, []byte(f.script), 0600); err != nil {
		t.Fatal(err)
	}
	// Set the caller's mask in a separate shell before entering the generated
	// script. The test process's global umask is never changed.
	f.script = "umask 022\nexec /bin/sh " + shellLiteral(installer) + "\n"
	code, out, stderr := f.run(t, nil)
	if code != 0 || stderr != "" {
		t.Fatalf("installer exit=%d stderr=%q", code, stderr)
	}
	octalReport := func(prefix string) uint64 {
		t.Helper()
		for _, line := range strings.Split(out, "\n") {
			if value, ok := strings.CutPrefix(line, prefix); ok {
				mode, err := strconv.ParseUint(strings.TrimSpace(value), 8, 32)
				if err != nil {
					t.Fatalf("invalid %s report: %q", prefix, value)
				}
				return mode
			}
		}
		t.Fatalf("missing %s report", prefix)
		return 0
	}
	if mask := octalReport("SENTINEL_CHILD_UMASK="); mask != 0022 {
		t.Fatalf("child umask %03o, want caller umask 022 (not private staging mask 077)", mask)
	}
	if mode := octalReport("SENTINEL_BOOTSTRAP_MODE="); mode != 0700 {
		t.Fatalf("bootstrap directory mode %04o, want 0700", mode)
	}
	f.assertClean(t)
}

func nativeInstallerPlatform() string {
	if _, err := os.Stat("/usr/bin/sw_vers"); err == nil {
		return "darwin/arm64"
	}
	return "linux/amd64"
}
func TestInstallerScriptTransferFailures(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"curl-error", "short", "oversized", "hash", "reader", "hash-tool", "chmod", "no-exec", "cleanup"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newInstallerScript(t, "#!/bin/sh\nexit 0\n")
			want := "download_failed"
			switch name {
			case "curl-error":
				os.WriteFile(f.curl, []byte("#!/bin/sh\nexit 22\n"), 0o700)
			case "short":
				os.WriteFile(f.payload, []byte("short"), 0o600)
			case "oversized":
				os.WriteFile(f.payload, bytes.Repeat([]byte("a"), 1024*1024), 0o600)
			case "hash":
				os.WriteFile(f.payload, bytes.Repeat([]byte("a"), int(f.inv.Artifacts[0].Size)), 0o600)
				want = "checksum_mismatch"
			case "reader":
				f.replaceTool(t, "/usr/bin/head", "exit 1\n")
			case "hash-tool":
				f.replaceTool(t, "/usr/bin/shasum", "exit 1\n")
				f.replaceTool(t, "/usr/bin/sha256sum", "exit 1\n")
				want = "candidate_invalid"
			case "chmod":
				f.replaceTool(t, "/bin/chmod", "exit 1\n")
				want = "permission_denied"
			case "no-exec":
				f.replaceTool(t, "/bin/chmod", "exit 0\n")
				want = "candidate_invalid"
			case "cleanup":
				f.replaceTool(t, "/bin/rmdir", "exit 1\n")
				want = "permission_denied"
			}
			code, _, stderr := f.run(t, nil)
			if code != 1 || !strings.Contains(stderr, "("+want+")") {
				t.Fatalf("%d %q", code, stderr)
			}
			if name != "cleanup" {
				f.assertClean(t)
			}
		})
	}
}

func TestInstallerScriptCreationInterrupt(t *testing.T) {
	t.Parallel()
	f := newInstallerScript(t, "#!/bin/sh\nexit 0\n")
	pidFile := filepath.Join(f.root, "script-pid")
	f.script = strings.Replace(f.script, "main() {", "main() {\n    printf '%s' \"$$\" >"+shellLiteral(pidFile), 1)
	f.replaceTool(t, "/usr/bin/mktemp", "/usr/bin/mktemp \"$@\"\n/bin/kill -TERM \"$(/bin/cat "+shellLiteral(pidFile)+")\"\n")
	foreign := filepath.Join(f.home, ".w8ro-install.foreign")
	if err := os.Mkdir(foreign, 0o700); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(foreign, "foreign")
	if err := os.WriteFile(sentinel, []byte("FOREIGN"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, stderr := f.run(t, nil)
	if code != 130 || out != "w8ro install: warning: Interrupted; run the installer again to finish.\n" || stderr != "" {
		t.Fatalf("creation signal: %d %q/%q", code, out, stderr)
	}
	entries, _ := filepath.Glob(filepath.Join(f.home, ".w8ro-install.*"))
	raw, _ := os.ReadFile(sentinel)
	if len(entries) != 1 || entries[0] != foreign || string(raw) != "FOREIGN" {
		t.Fatalf("cleanup crossed namespace or leaked: %v", entries)
	}
}

func TestInstallerGoldenText(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile(filepath.Join("..", "..", "internal", "tui", "testdata", "lifecycle", "state01_download.golden"))
	if err != nil {
		t.Fatal(err)
	}
	plain := strings.Split(strings.Split(string(raw), "mode: plain\n")[1], "\n")[0] + "\n"
	f := newInstallerScript(t, "#!/bin/sh\nexit 0\n")
	code, out, stderr := f.run(t, nil)
	expected := strings.ReplaceAll(plain, "darwin/arm64", nativeInstallerPlatform())
	if code != 0 || out != expected || stderr != "" {
		t.Fatalf("plain golden %d %q/%q", code, out, stderr)
	}
	nocolor := strings.Split(strings.Split(string(raw), "mode: nocolor\n")[1], "mode: ascii")[0]
	frames := strings.Split(nocolor, "---\n")
	last := frames[len(frames)-1]
	if !strings.HasPrefix(last, "w8ro v1.4.2 · install\n  ✓ Downloaded v1.4.2 (darwin/arm64) · SHA-256 verified\n") {
		t.Fatalf("unexpected final golden %q", last)
	}
}

func TestInstallerLateSignalDoesNotRepeatInterruption(t *testing.T) {
	t.Parallel()
	for _, sig := range []syscall.Signal{syscall.SIGHUP, syscall.SIGINT, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			t.Parallel()
			f := newInstallerScript(t, "#!/bin/sh\nprintf 'w8ro install: Interrupted; run the installer again to finish.\\n'\nexit 130\n")
			ready, ack, release := filepath.Join(f.root, "late-ready"), filepath.Join(f.root, "late-ack"), filepath.Join(f.root, "late-release")
			// The completed wait and cleared PID are the first handshake boundary.
			// The controller sends HUP only after this marker; the trap acknowledges it
			// before the release marker lets the shell finish. No timing race or sleep.
			const cleared = "        go_pid=\n"
			if strings.Count(f.script, cleared) != 1 {
				t.Fatal("missing post-wait boundary")
			}
			hook := cleared + "        printf ready >" + shellLiteral(ready) + "\n        while [ ! -f " + shellLiteral(release) + " ]; do :; done\n"
			f.script = strings.Replace(f.script, cleared, hook, 1)
			f.script = strings.Replace(f.script, "interrupted=1; pending_signal=$1", "interrupted=1; pending_signal=$1; printf ack >"+shellLiteral(ack), 1)
			path := filepath.Join(f.root, "late-signal.sh")
			if err := os.WriteFile(path, []byte(f.script), 0o600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			c := exec.CommandContext(ctx, "/bin/sh", path)
			c.Env = []string{"HOME=" + f.home, "PATH=/nonexistent", "LANG=C.UTF-8", "TERM=dumb", "SHELL=/bin/bash"}
			var out, stderr bytes.Buffer
			c.Stdout = &out
			c.Stderr = &stderr
			if err := c.Start(); err != nil {
				t.Fatal(err)
			}
			exited := make(chan struct{})
			var runErr error
			go func() { runErr = c.Wait(); close(exited) }()
			defer func() { cancel(); <-exited }()
			waitMarker := func(path string) {
				t.Helper()
				ticker := time.NewTicker(10 * time.Millisecond)
				defer ticker.Stop()
				for {
					if _, err := os.Stat(path); err == nil {
						return
					}
					select {
					case <-exited:
						t.Fatalf("script exited before handshake: %v %q/%q", runErr, out.String(), stderr.String())
					case <-ctx.Done():
						t.Fatal("late-signal handshake expired")
					case <-ticker.C:
					}
				}
			}
			waitMarker(ready)
			if err := c.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
			waitMarker(ack)
			if err := os.WriteFile(release, []byte("release"), 0o600); err != nil {
				t.Fatal(err)
			}
			select {
			case <-exited:
			case <-ctx.Done():
				t.Fatal("script did not finish after handshake")
			}
			exit, ok := runErr.(*exec.ExitError)
			if !ok || exit.ExitCode() != 130 || strings.Count(out.String(), "Interrupted;") != 1 || stderr.Len() != 0 {
				t.Fatalf("late signal: %v %q/%q", runErr, out.String(), stderr.String())
			}
			f.assertClean(t)
		})
	}
}

func TestInstallerMissingLinuxCurl(t *testing.T) {
	t.Parallel()
	f := newInstallerScript(t, "#!/bin/sh\nexit 99\n")
	f.replaceTool(t, "/usr/bin/uname", "if [ \"$1\" = -s ]; then echo Linux; else echo x86_64; fi\n")
	missing := filepath.Join(f.root, "missing", "curl")
	f.script = strings.ReplaceAll(f.script, shellLiteral(f.curl), shellLiteral(missing))
	code, _, stderr := f.run(t, nil)
	want := "w8ro install: error: Needs curl. Run 'sudo apt install curl' and try again. (unsupported_platform)\n"
	if code != 1 || stderr != want {
		t.Fatalf("missing curl = %d %q, want %q", code, stderr, want)
	}
	f.assertClean(t)
}

func TestInstallerScriptChecksumWithBackslashAndSpaceHome(t *testing.T) {
	t.Parallel()
	f := newInstallerScript(t, "#!/bin/sh\nexit 0\n")
	specialHome := filepath.Join(f.root, `home with space\and\backslash`)
	if err := os.Mkdir(specialHome, 0o700); err != nil {
		t.Fatal(err)
	}
	f.home = specialHome
	code, out, stderr := f.run(t, nil)
	want := "w8ro install: Downloaded v1.4.2 (" + nativeInstallerPlatform() + ") - SHA-256 verified\n"
	if code != 0 || out != want || stderr != "" {
		t.Fatalf("special home checksum: exit=%d out=%q stderr=%q", code, out, stderr)
	}
	f.assertClean(t)
}

func TestInstallerScriptCreatingWindowForwardsPendingSignal(t *testing.T) {
	t.Parallel()
	for _, sig := range []string{"HUP", "INT", "TERM"} {
		t.Run(sig, func(t *testing.T) {
			t.Parallel()
			f := newInstallerScript(t, "#!/bin/sh\nexit 0\n")
			ready := filepath.Join(f.root, "child-ready")
			body := "#!/bin/sh\ntrap 'exit 143' TERM\nprintf ready >" + shellLiteral(ready) + "\nwhile :; do :; done\n"
			payload := []byte(body)
			sum := sha256.Sum256(payload)
			if err := os.WriteFile(f.payload, payload, 0o600); err != nil {
				t.Fatal(err)
			}
			for i := range f.inv.Artifacts {
				f.inv.Artifacts[i].Size = int64(len(payload))
				f.inv.Artifacts[i].SHA256 = hex.EncodeToString(sum[:])
			}
			f.script = string(renderInstaller(f.inv, "https://example.invalid/releases"))
			f.replaceTool(t, "/usr/bin/curl", fmt.Sprintf("printf '%%s\\n' \"$@\" >%s\n/bin/cat %s\n", shellLiteral(f.trace), shellLiteral(f.payload)))

			const needle = `go_pid=$!; go_started=1; creating=0`
			if strings.Count(f.script, needle) != 1 {
				t.Fatal("missing run_child creating seam")
			}
			// Deliver the signal after the child is running but still inside creating=1 (go_started=0).
			replacement := `go_pid=$!; while [ ! -f ` + shellLiteral(ready) + ` ]; do :; done; kill -` + sig + ` "$$"; go_started=1; creating=0`
			f.script = strings.Replace(f.script, needle, replacement, 1)
			code, _, stderr := f.run(t, nil)
			if code != 130 || stderr != "" {
				t.Fatalf("creating window %s: exit=%d stderr=%q", sig, code, stderr)
			}
			f.assertClean(t)
		})
	}
}

func TestInstallerScriptPostGoStartedNoDuplicateSignal(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		sig       string
		wantTerms int
	}{
		{"TERM", 1},
		{"INT", 0},
		{"HUP", 0},
	} {
		t.Run(tc.sig, func(t *testing.T) {
			t.Parallel()
			f := newInstallerScript(t, "#!/bin/sh\nexit 0\n")
			ready := filepath.Join(f.root, "child-ready")
			release := filepath.Join(f.root, "child-release")
			terms := filepath.Join(f.root, "child-terms")
			body := "#!/bin/sh\n" +
				"trap 'printf T >>" + shellLiteral(terms) + "' TERM\n" +
				"printf ready >" + shellLiteral(ready) + "\n" +
				"while [ ! -f " + shellLiteral(release) + " ]; do :; done\n" +
				"exit 0\n"
			payload := []byte(body)
			sum := sha256.Sum256(payload)
			if err := os.WriteFile(f.payload, payload, 0o600); err != nil {
				t.Fatal(err)
			}
			for i := range f.inv.Artifacts {
				f.inv.Artifacts[i].Size = int64(len(payload))
				f.inv.Artifacts[i].SHA256 = hex.EncodeToString(sum[:])
			}
			f.script = string(renderInstaller(f.inv, "https://example.invalid/releases"))
			f.replaceTool(t, "/usr/bin/curl", fmt.Sprintf("printf '%%s\\n' \"$@\" >%s\n/bin/cat %s\n", shellLiteral(f.trace), shellLiteral(f.payload)))

			const afterStarted = "go_pid=$!; go_started=1; creating=0\n"
			const beforeWait = "        while :; do wait \"$go_pid\";"
			if strings.Count(f.script, afterStarted) != 1 || strings.Count(f.script, beforeWait) != 1 {
				t.Fatal("missing post-go_started seam")
			}
			// Deliver the signal right between go_started=1 and line 91 (pending_create check).
			f.script = strings.Replace(f.script, afterStarted,
				"go_pid=$!; go_started=1; creating=0; while [ ! -f "+shellLiteral(ready)+" ]; do :; done; kill -"+tc.sig+" \"$$\"\n", 1)
			// Release the child right after line 91 so any forwarded TERM has already been issued.
			f.script = strings.Replace(f.script, beforeWait,
				"        printf release >"+shellLiteral(release)+"\n"+beforeWait, 1)

			code, _, stderr := f.run(t, nil)
			if code != 130 || stderr != "" {
				t.Fatalf("post-go_started %s: exit=%d stderr=%q", tc.sig, code, stderr)
			}
			raw, err := os.ReadFile(terms)
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			if len(raw) != tc.wantTerms {
				t.Fatalf("post-go_started %s: child received %d TERM(s), want %d", tc.sig, len(raw), tc.wantTerms)
			}
			f.assertClean(t)
		})
	}
}
