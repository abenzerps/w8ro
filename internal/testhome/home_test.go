package testhome

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

const (
	overrideCleanupProbe     = "W8RO_TEST_HOME_OVERRIDE_CLEANUP_PROBE"
	overrideCleanupSentinel  = "SENTINEL_OVERRIDE_VALUE"
	signalHelperModeEnv      = "W8RO_TEST_HOME_SIGNAL_HELPER"
	signalHelperFakeHomeEnv  = "W8RO_TEST_HOME_SIGNAL_FAKE_HOME"
	signalHelperChildModeEnv = "W8RO_TEST_HOME_SIGNAL_CHILD_MODE"
	signalHelperGraceMSEnv   = "W8RO_TEST_HOME_SIGNAL_GRACE_MS"
	signalHelperPIDsEnv      = "W8RO_TEST_HOME_SIGNAL_PIDS"
	signalHelperTraceEnv     = "W8RO_TEST_HOME_SIGNAL_TRACE"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func overrideCleanupTestKeys() []string {
	return []string{
		"OPENCODE_CONFIG", "OPENCODE_CONFIG_DIR", "OPENCODE_CONFIG_CONTENT", "OPENCODE_DB", "OPENCODE_TEST_HOME",
		"ZDOTDIR",
	}
}

func TestMain(m *testing.M) {
	if handled, code := runEarlySignalHelper(); handled {
		os.Exit(code)
	}
	if os.Getenv(activeEnv) != "1" {
		// Contaminate the initial entry, before Main creates the fixture and
		// installs Seatbelt. Its re-exec must clear the overrides and retain
		// the probe. A child launched inside Seatbelt cannot allocate another
		// fixture under the real HOME, and would not test this entry path.
		for _, key := range append(overrideCleanupTestKeys(), overrideCleanupProbe) {
			if err := os.Setenv(key, overrideCleanupSentinel); err != nil {
				fmt.Fprintln(os.Stderr, "test_home_guard: environment probe setup failed")
				os.Exit(1)
			}
		}
	}
	Main(m.Run)
}

func runEarlySignalHelper() (bool, int) {
	mode := os.Getenv(signalHelperModeEnv)
	if mode == "" {
		return false, 0
	}
	switch mode {
	case "parent":
		fakeHome := os.Getenv(signalHelperFakeHomeEnv)
		graceMS, err := strconv.Atoi(os.Getenv(signalHelperGraceMSEnv))
		if err != nil || graceMS <= 0 {
			fmt.Fprintln(os.Stderr, "invalid signal grace")
			return true, 2
		}
		code, runErr := runIsolatedParent(fakeHome, parentLaunchOptions{
			binary: os.Args[0],
			kernel: true,
			guardCmd: func(binary string, args []string, _ string, _ []string) (*exec.Cmd, error) {
				return exec.Command(binary, args...), nil
			},
			extraEnv: []string{
				signalHelperModeEnv + "=child",
				signalHelperChildModeEnv + "=" + os.Getenv(signalHelperChildModeEnv),
				signalHelperPIDsEnv + "=" + os.Getenv(signalHelperPIDsEnv),
				signalHelperTraceEnv + "=" + os.Getenv(signalHelperTraceEnv),
			},
			signalGrace: time.Duration(graceMS) * time.Millisecond,
		})
		if runErr != nil {
			fmt.Fprintln(os.Stderr, "test_home_guard: "+runErr.Error())
			if code == 0 {
				return true, 1
			}
		}
		return true, code
	case "child":
		if os.Getenv(activeEnv) != "1" {
			fmt.Fprintln(os.Stderr, "child missing isolation marker")
			return true, 2
		}
		// Leave read-only and unreadable directories inside HOME to verify
		// fd-anchored directory permission recovery during interrupted cleanup.
		lockedDir := filepath.Join(os.Getenv("HOME"), "locked")
		if err := os.Mkdir(lockedDir, 0o700); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return true, 2
		}
		lockedFile := filepath.Join(lockedDir, "readonly")
		if err := os.WriteFile(lockedFile, []byte("SENTINEL"), 0o600); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return true, 2
		}
		if err := os.Chmod(lockedFile, 0o400); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return true, 2
		}
		if err := os.Chmod(lockedDir, 0o500); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return true, 2
		}
		unreadableDir := filepath.Join(os.Getenv("HOME"), "unreadable")
		if err := os.Mkdir(unreadableDir, 0o700); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return true, 2
		}
		if err := os.WriteFile(filepath.Join(unreadableDir, "entry"), []byte("SENTINEL"), 0o600); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return true, 2
		}
		if err := os.Chmod(unreadableDir, 0o000); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return true, 2
		}

		trap := make(chan os.Signal, 4)
		signal.Notify(trap, syscall.SIGINT, syscall.SIGTERM)

		gc := exec.Command(os.Args[0])
		gc.Env = replace(os.Environ(), signalHelperModeEnv, "grandchild")
		gcStdout, err := gc.StdoutPipe()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return true, 2
		}
		if err := gc.Start(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return true, 2
		}
		line, readErr := bufio.NewReader(gcStdout).ReadString('\n')
		if readErr != nil || strings.TrimSpace(line) != "GC_READY" {
			_ = gc.Process.Kill()
			fmt.Fprintln(os.Stderr, "grandchild did not become ready")
			return true, 2
		}
		pids := fmt.Sprintf("%d %d", os.Getpid(), gc.Process.Pid)
		if err := os.WriteFile(os.Getenv(signalHelperPIDsEnv), []byte(pids), 0o600); err != nil {
			_ = gc.Process.Kill()
			fmt.Fprintln(os.Stderr, err)
			return true, 2
		}
		fmt.Println("READY")
		childMode := os.Getenv(signalHelperChildModeEnv)
		tracePath := os.Getenv(signalHelperTraceEnv)
		for sig := range trap {
			name := signalName(sig)
			_ = os.WriteFile(tracePath, []byte(name), 0o600)
			if childMode != "stubborn" {
				return true, signalExitCode(sig)
			}
		}
		return true, 0
	case "grandchild":
		if os.Getenv(signalHelperChildModeEnv) == "stubborn" {
			trap := make(chan os.Signal, 4)
			signal.Notify(trap, syscall.SIGINT, syscall.SIGTERM)
			fmt.Println("GC_READY")
			for range trap {
			}
		}
		fmt.Println("GC_READY")
		<-time.After(time.Hour)
		return true, 0
	default:
		fmt.Fprintln(os.Stderr, "unknown signal helper mode")
		return true, 2
	}
}

func signalName(sig os.Signal) string {
	switch sig {
	case syscall.SIGINT:
		return "SIGINT"
	case syscall.SIGTERM:
		return "SIGTERM"
	default:
		return sig.String()
	}
}

func waitForPIDGone(pid int, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		err := syscall.Kill(pid, 0)
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		if !time.Now().Before(deadline) {
			return err
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestRealHomeAccessGuard(t *testing.T) { Verify(t) }

func TestProtectedHomeRootsRejectGuardExceptions(t *testing.T) {
	realHome := filepath.Join(t.TempDir(), "sentinel-home")
	for _, name := range []string{".config/opencode", ".local/share/opencode", ".local/state/opencode", ".cache/opencode", ".opencode"} {
		for _, suffix := range []string{"", "child"} {
			t.Run(name+"/"+suffix, func(t *testing.T) {
				path := filepath.Join(realHome, filepath.FromSlash(name), suffix)
				if got := validateGuardException(realHome, path); got != guardFailure("unsafe guard exception") {
					t.Fatalf("guard exception %s: err=%v", path, got)
				}
			})
		}
	}
	for _, name := range []string{".config", ".local", ".local/share", ".local/state", ".cache"} {
		t.Run("ancestor/"+name, func(t *testing.T) {
			if got := validateGuardException(realHome, filepath.Join(realHome, filepath.FromSlash(name))); got != guardFailure("unsafe guard exception") {
				t.Fatalf("ancestor guard exception: err=%v", got)
			}
		})
	}
	// A sibling with the same prefix remains a valid exception.
	if err := validateGuardException(realHome, filepath.Join(realHome, ".config", "opencode-sentinel")); err != nil {
		t.Fatalf("sibling guard exception rejected: %v", err)
	}
}

func TestOverrideEnvironmentIsCleared(t *testing.T) {
	if os.Getenv(overrideCleanupProbe) != overrideCleanupSentinel {
		t.Fatal("override environment cleanup probe was not installed before Main")
	}
	for _, key := range overrideCleanupTestKeys() {
		if _, present := os.LookupEnv(key); present {
			t.Fatalf("Main did not clear %s", key)
		}
	}
	Verify(t)
}

func TestPrivateDirAllocatesInsideIsolatedHome(t *testing.T) {
	dir := PrivateDir(t, ".w8ro-testhome-private-")
	info, err := os.Lstat(dir)
	if err != nil {
		t.Fatalf("stat private dir: %v", err)
	}
	if !info.IsDir() || info.Mode().Perm() != 0o700 {
		t.Fatalf("private dir mode = %o, want 0700 dir", info.Mode().Perm())
	}
	if !within(os.Getenv("HOME"), dir) {
		t.Fatalf("private dir %q escaped isolated HOME %q", dir, os.Getenv("HOME"))
	}
}

func TestRealHomeReturnsActiveHostHomeAndFailsClosed(t *testing.T) {
	got := RealHome(t)
	if got == "" || !filepath.IsAbs(got) || filepath.Clean(got) != got {
		t.Fatalf("RealHome returned invalid path: %q", got)
	}
	if got != os.Getenv(realEnv) || got == os.Getenv("HOME") {
		t.Fatal("RealHome did not match pre-isolation host HOME")
	}
	// Verify fail-closed validation rejects inactive or regressed environments.
	home := os.Getenv("HOME")
	if _, _, ok := activeIsolationHomes(home, got, ""); ok {
		t.Fatal("activeIsolationHomes accepted inactive marker")
	}
	if _, _, ok := activeIsolationHomes(got, got, "1"); ok {
		t.Fatal("activeIsolationHomes accepted real HOME regression")
	}
	if _, _, ok := activeIsolationHomes("relative/home", got, "1"); ok {
		t.Fatal("activeIsolationHomes accepted relative HOME")
	}
	if _, _, ok := activeIsolationHomes(home, "", "1"); ok {
		t.Fatal("activeIsolationHomes accepted empty real HOME")
	}
}

func TestRemoveFixtureTreeProtectsSymlinksAndHardLinks(t *testing.T) {
	t.Run("fixture_symlink_target_untouched", func(t *testing.T) {
		outside := t.TempDir()
		extDir := filepath.Join(outside, "external-dir")
		if err := os.Mkdir(extDir, 0o700); err != nil {
			t.Fatal(err)
		}
		extFile := filepath.Join(extDir, "sentinel")
		if err := os.WriteFile(extFile, []byte("SENTINEL_EXTERNAL"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(extDir, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = os.Chmod(extDir, 0o700)
		})

		fixture := filepath.Join(t.TempDir(), "fixture")
		locked := filepath.Join(fixture, "locked")
		if err := os.MkdirAll(locked, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(extDir, filepath.Join(locked, "link-to-outside")); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(locked, 0o500); err != nil {
			t.Fatal(err)
		}
		if err := removeFixtureTree(fixture); err != nil {
			t.Fatalf("removeFixtureTree failed: %v", err)
		}
		if _, err := os.Lstat(fixture); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("fixture still exists: %v", err)
		}
		extInfo, err := os.Lstat(extDir)
		if err != nil {
			t.Fatalf("external dir missing: %v", err)
		}
		if extInfo.Mode().Perm() != 0o500 {
			t.Fatalf("external dir mode changed to %o, want 0500", extInfo.Mode().Perm())
		}
		content, err := os.ReadFile(extFile)
		if err != nil || string(content) != "SENTINEL_EXTERNAL" {
			t.Fatalf("external file modified or unreadable: %v", err)
		}
	})

	t.Run("private_dir_replaced_with_symlink", func(t *testing.T) {
		outside := t.TempDir()
		extDir := filepath.Join(outside, "external-target")
		if err := os.Mkdir(extDir, 0o700); err != nil {
			t.Fatal(err)
		}
		extFile := filepath.Join(extDir, "keep")
		if err := os.WriteFile(extFile, []byte("SENTINEL_KEEP"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(extDir, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = os.Chmod(extDir, 0o700)
		})

		var replacedPath string
		t.Run("allocate_and_swap", func(t *testing.T) {
			replacedPath = PrivateDir(t, ".w8ro-testhome-swap-")
			if err := os.Remove(replacedPath); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(extDir, replacedPath); err != nil {
				t.Fatal(err)
			}
		})

		if _, err := os.Lstat(replacedPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("symlink path still exists after PrivateDir cleanup: %v", err)
		}
		extInfo, err := os.Lstat(extDir)
		if err != nil {
			t.Fatalf("external target missing: %v", err)
		}
		if extInfo.Mode().Perm() != 0o500 {
			t.Fatalf("external target mode changed to %o, want 0500", extInfo.Mode().Perm())
		}
		content, err := os.ReadFile(extFile)
		if err != nil || string(content) != "SENTINEL_KEEP" {
			t.Fatalf("external target file changed: %v", err)
		}
	})

	t.Run("external_hardlink_inside_locked_and_unreadable_dirs", func(t *testing.T) {
		outside := t.TempDir()
		extFile := filepath.Join(outside, "hardlink-target")
		if err := os.WriteFile(extFile, []byte("SENTINEL_HARDLINK"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(extFile, 0o400); err != nil {
			t.Fatal(err)
		}

		fixture := filepath.Join(t.TempDir(), "fixture")
		locked := filepath.Join(fixture, "locked-0500")
		unreadable := filepath.Join(fixture, "unreadable-0000")
		if err := os.MkdirAll(locked, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(unreadable, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(extFile, filepath.Join(locked, "alias1")); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(extFile, filepath.Join(unreadable, "alias2")); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(locked, 0o500); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(unreadable, 0o000); err != nil {
			t.Fatal(err)
		}

		if err := removeFixtureTree(fixture); err != nil {
			t.Fatalf("removeFixtureTree failed: %v", err)
		}
		if _, err := os.Lstat(fixture); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("fixture still exists: %v", err)
		}
		extInfo, err := os.Lstat(extFile)
		if err != nil {
			t.Fatalf("external hardlink target missing: %v", err)
		}
		if extInfo.Mode().Perm() != 0o400 {
			t.Fatalf("external hardlink mode changed to %o, want 0400", extInfo.Mode().Perm())
		}
		content, err := os.ReadFile(extFile)
		if err != nil || string(content) != "SENTINEL_HARDLINK" {
			t.Fatalf("external hardlink content changed: %v", err)
		}
	})
}

func TestSignalCleanupRemovesFixtureProbeAndProcessGroup(t *testing.T) {
	cases := []struct {
		name      string
		sig       syscall.Signal
		wantTrace string
		childMode string
		graceMS   int
		wantExit  int
	}{
		{name: "SIGINT/graceful", sig: syscall.SIGINT, wantTrace: "SIGINT", childMode: "graceful", graceMS: 2000, wantExit: 128 + int(syscall.SIGINT)},
		{name: "SIGTERM/graceful", sig: syscall.SIGTERM, wantTrace: "SIGTERM", childMode: "graceful", graceMS: 2000, wantExit: 128 + int(syscall.SIGTERM)},
		{name: "SIGTERM/stubborn_sigkill", sig: syscall.SIGTERM, wantTrace: "SIGTERM", childMode: "stubborn", graceMS: 150, wantExit: 128 + int(syscall.SIGTERM)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fakeHome, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			metaDir := t.TempDir()
			pidsFile := filepath.Join(metaDir, "pids")
			traceFile := filepath.Join(metaDir, "signal.trace")

			cmd := exec.Command(os.Args[0])
			env := replace(os.Environ(), signalHelperModeEnv, "parent")
			env = replace(env, signalHelperFakeHomeEnv, fakeHome)
			env = replace(env, signalHelperChildModeEnv, tc.childMode)
			env = replace(env, signalHelperGraceMSEnv, strconv.Itoa(tc.graceMS))
			env = replace(env, signalHelperPIDsEnv, pidsFile)
			env = replace(env, signalHelperTraceEnv, traceFile)
			cmd.Env = env
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			var stderr syncBuffer
			cmd.Stderr = &stderr
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			var childPGID int
			waitCh := make(chan error, 1)
			go func() {
				waitCh <- cmd.Wait()
			}()
			waited := false
			defer func() {
				if childPGID > 0 {
					_ = syscall.Kill(-childPGID, syscall.SIGKILL)
				}
				if !waited {
					if cmd.Process != nil {
						_ = cmd.Process.Kill()
					}
					select {
					case <-waitCh:
					case <-time.After(2 * time.Second):
					}
				}
			}()

			readyCh := make(chan string, 1)
			readyErrCh := make(chan error, 1)
			go func() {
				line, readErr := bufio.NewReader(stdout).ReadString('\n')
				if readErr != nil {
					readyErrCh <- readErr
					return
				}
				readyCh <- strings.TrimSpace(line)
			}()
			select {
			case line := <-readyCh:
				if line != "READY" {
					t.Fatalf("unexpected ready line %q (stderr=%q)", line, stderr.String())
				}
			case readErr := <-readyErrCh:
				t.Fatalf("failed reading ready line: %v (stderr=%q)", readErr, stderr.String())
			case <-time.After(10 * time.Second):
				t.Fatalf("timed out waiting for helper readiness (stderr=%q)", stderr.String())
			}

			entriesBefore, err := os.ReadDir(fakeHome)
			if err != nil {
				t.Fatal(err)
			}
			var rootCount, probeCount int
			for _, entry := range entriesBefore {
				if strings.HasPrefix(entry.Name(), ".testhome-") {
					rootCount++
				}
				if strings.HasPrefix(entry.Name(), ".w8ro-test-home-denied-") {
					probeCount++
				}
			}
			if rootCount != 1 || probeCount != 1 {
				t.Fatalf("before signal: roots=%d probes=%d, want 1 each", rootCount, probeCount)
			}

			pidBytes, err := os.ReadFile(pidsFile)
			if err != nil {
				t.Fatalf("read helper pids: %v", err)
			}
			fields := strings.Fields(string(pidBytes))
			if len(fields) != 2 {
				t.Fatalf("invalid helper pids %q", string(pidBytes))
			}
			childPGID, err = strconv.Atoi(fields[0])
			if err != nil || childPGID <= 0 {
				t.Fatalf("invalid child pgid %q", fields[0])
			}
			gcPID, err := strconv.Atoi(fields[1])
			if err != nil || gcPID <= 0 {
				t.Fatalf("invalid grandchild pid %q", fields[1])
			}
			if err := syscall.Kill(gcPID, 0); err != nil {
				t.Fatalf("grandchild %d not alive before signal: %v", gcPID, err)
			}

			sentAt := time.Now()
			if err := cmd.Process.Signal(tc.sig); err != nil {
				t.Fatalf("send signal %v: %v", tc.sig, err)
			}

			var waitErr error
			select {
			case waitErr = <-waitCh:
				waited = true
			case <-time.After(10 * time.Second):
				t.Fatalf("parent did not exit after %v (stderr=%q)", tc.sig, stderr.String())
			}
			elapsed := time.Since(sentAt)

			traceBytes, err := os.ReadFile(traceFile)
			if err != nil {
				t.Fatalf("read signal trace: %v (stderr=%q)", err, stderr.String())
			}
			if gotTrace := strings.TrimSpace(string(traceBytes)); gotTrace != tc.wantTrace {
				t.Fatalf("child observed signal %q, want %q", gotTrace, tc.wantTrace)
			}

			if tc.childMode == "stubborn" {
				if elapsed < time.Duration(tc.graceMS-30)*time.Millisecond {
					t.Fatalf("stubborn child exited too early (%v < grace %dms), SIGKILL escalation not exercised (stderr=%q)", elapsed, tc.graceMS, stderr.String())
				}
			} else {
				if elapsed >= time.Duration(tc.graceMS/2)*time.Millisecond {
					t.Fatalf("graceful child exited too slowly (%v >= %dms), expected early exit before SIGKILL", elapsed, tc.graceMS/2)
				}
			}

			var exitErr *exec.ExitError
			if !errors.As(waitErr, &exitErr) {
				t.Fatalf("expected ExitError after %v, got %v (stderr=%q)", tc.sig, waitErr, stderr.String())
			}
			if exitErr.ExitCode() != tc.wantExit {
				t.Fatalf("exit code = %d, want %d (stderr=%q)", exitErr.ExitCode(), tc.wantExit, stderr.String())
			}
			if stderr.String() != "" {
				t.Fatalf("unexpected stderr after %v: %q", tc.sig, stderr.String())
			}

			entriesAfter, err := os.ReadDir(fakeHome)
			if err != nil {
				t.Fatal(err)
			}
			if len(entriesAfter) != 0 {
				names := make([]string, 0, len(entriesAfter))
				for _, entry := range entriesAfter {
					names = append(names, entry.Name())
				}
				t.Fatalf("leftover entries in fakeHome after %v: %v", tc.sig, names)
			}

			if err := waitForPIDGone(gcPID, 2*time.Second); err != nil {
				_ = syscall.Kill(gcPID, syscall.SIGKILL)
				t.Fatalf("grandchild %d still present after %v: err=%v", gcPID, tc.sig, err)
			}
			if err := waitForPIDGone(childPGID, 2*time.Second); err != nil {
				_ = syscall.Kill(-childPGID, syscall.SIGKILL)
				t.Fatalf("child %d still present after %v: err=%v", childPGID, tc.sig, err)
			}
		})
	}
}
