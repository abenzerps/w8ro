// Package testhome isolates test binaries before any test or helper runs.
// It is imported only by tests, never by a production command or adapter.
package testhome

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

const activeEnv = "W8RO_TEST_HOME_GUARDED"
const kernelEnv = "W8RO_TEST_HOME_KERNEL"
const probeEnv = "W8RO_TEST_HOME_DENIED_PROBE"
const realEnv = "W8RO_TEST_REAL_HOME"

const (
	defaultSignalGrace = 2 * time.Second
	pgidDrainTimeout   = 2 * time.Second
	pgidDrainPoll      = 10 * time.Millisecond
	maxRelaxDepth      = 64
)

type parentLaunchOptions struct {
	binary      string
	args        []string
	kernel      bool
	guardCmd    func(binary string, args []string, realHome string, allow []string) (*exec.Cmd, error)
	extraEnv    []string
	signalGrace time.Duration
}

// Main installs a private 0700 HOME and home-derived environment before tests.
// W8RO_TEST_HOME_KERNEL=1 additionally requires the macOS Seatbelt proof. Tests
// which install their own sandbox run separately, without that outer sandbox.
func Main(run func() int) { os.Exit(runIsolated(run)) }

func runIsolated(run func() int) int {
	code, err := runIsolatedWithError(run)
	if err != nil {
		fmt.Fprintln(os.Stderr, "test_home_guard: "+err.Error())
		if code == 0 {
			return 1
		}
	}
	return code
}

func runIsolatedWithError(run func() int) (code int, err error) {
	// Existing evidence helpers deliberately deny the account database inside
	// their own sandbox and pass a clean environment. Recognize only a private,
	// current-UID fixture ancestor before attempting an identity lookup there.
	if home := os.Getenv("HOME"); home != "" {
		if index := strings.Index(home, "/.testhome-"); index > 0 && fixtureHome(home[:index], home) {
			if os.Getenv(kernelEnv) == "1" && verifyGuard() != nil {
				return 1, guardFailure("kernel guard ineffective")
			}
			return run(), nil
		}
	}
	who, err := user.Current()
	if err != nil || !filepath.IsAbs(who.HomeDir) {
		return 1, guardFailure("identity unavailable")
	}
	realHome, err := filepath.EvalSymlinks(who.HomeDir)
	if err != nil {
		return 1, guardFailure("identity path unavailable")
	}
	home := os.Getenv("HOME")
	// Clean-environment helpers can discard our marker. Their HOME must still
	// belong to a private fixture allocated by the parent test binary.
	if os.Getenv(activeEnv) == "1" || fixtureHome(realHome, home) {
		if !fixtureHome(realHome, home) {
			return 1, guardFailure("disposable HOME unavailable")
		}
		if os.Getenv(kernelEnv) == "1" && verifyGuard() != nil {
			return 1, guardFailure("kernel guard ineffective")
		}
		return run(), nil
	}
	binary, err := os.Executable()
	if err != nil {
		return 1, guardFailure("executable unavailable")
	}
	return runIsolatedParent(realHome, parentLaunchOptions{
		binary:      binary,
		args:        os.Args[1:],
		kernel:      os.Getenv(kernelEnv) == "1",
		guardCmd:    guardedCommand,
		signalGrace: defaultSignalGrace,
	})
}

func runIsolatedParent(realHome string, opts parentLaunchOptions) (code int, err error) {
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	root, err := os.MkdirTemp(realHome, ".testhome-")
	if err != nil {
		return 1, guardFailure("fixture allocation failed")
	}
	defer func() {
		if removeErr := removeFixtureTree(root); removeErr != nil {
			fmt.Fprintln(os.Stderr, "test_home_guard: fixture cleanup failed")
			if code == 0 {
				code = 1
			}
		}
	}()
	return launch(realHome, root, sigCh, opts)
}

func removeFixtureTree(root string) error {
	info, err := os.Lstat(root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return os.Remove(root)
	}
	if err := os.RemoveAll(root); err == nil {
		return nil
	}
	relaxFixtureDirs(root)
	return os.RemoveAll(root)
}

func relaxFixtureDirs(root string) {
	relaxDirAt(unix.AT_FDCWD, root, 0)
}

func relaxDirAt(parentFD int, name string, depth int) {
	if depth > maxRelaxDepth {
		return
	}
	fd, err := openRelaxableDirAt(parentFD, name)
	if err != nil {
		return
	}
	dirFile := os.NewFile(uintptr(fd), name)
	defer func() { _ = dirFile.Close() }()

	names, err := dirFile.Readdirnames(-1)
	if err != nil {
		return
	}
	dirFD := int(dirFile.Fd())
	for _, entryName := range names {
		var st unix.Stat_t
		if err := unix.Fstatat(dirFD, entryName, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			continue
		}
		if st.Mode&unix.S_IFMT != unix.S_IFDIR {
			continue
		}
		relaxDirAt(dirFD, entryName, depth+1)
	}
}

func openRelaxableDirAt(parentFD int, name string) (int, error) {
	flags := unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	fd, err := unix.Openat(parentFD, name, flags, 0)
	if errors.Is(err, unix.EACCES) {
		if relaxErr := relaxUnreadableDirAt(parentFD, name); relaxErr != nil {
			return -1, relaxErr
		}
		fd, err = unix.Openat(parentFD, name, flags, 0)
	}
	if err != nil {
		return -1, err
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		_ = unix.Close(fd)
		return -1, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR || st.Uid != uint32(os.Geteuid()) {
		_ = unix.Close(fd)
		return -1, unix.EPERM
	}
	if st.Mode&0o700 != 0o700 {
		_ = unix.Fchmod(fd, 0o700)
	}
	return fd, nil
}

func fixtureHome(realHome, home string) bool {
	if !filepath.IsAbs(home) || filepath.Clean(home) != home || home == realHome {
		return false
	}
	relative, err := filepath.Rel(realHome, home)
	if err != nil || strings.HasPrefix(relative, "../") {
		return false
	}
	first := strings.Split(relative, string(os.PathSeparator))[0]
	if !strings.HasPrefix(first, ".testhome-") {
		return false
	}
	root := filepath.Join(realHome, first)
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
		return false
	}
	owner, ok := info.Sys().(*syscall.Stat_t)
	if !ok || owner.Uid != uint32(os.Geteuid()) {
		return false
	}
	resolved, err := filepath.EvalSymlinks(home)
	return err == nil && within(root, resolved)
}

func launch(realHome, root string, sigCh <-chan os.Signal, opts parentLaunchOptions) (code int, err error) {
	home, tmp := filepath.Join(root, "home"), filepath.Join(root, "tmp")
	for _, path := range []string{home, tmp} {
		if os.Mkdir(path, 0o700) != nil {
			return 1, guardFailure("fixture preparation failed")
		}
	}
	// Public Go source/cache paths remain explicit, independent of the new HOME.
	goPath := os.Getenv("GOPATH")
	if goPath == "" {
		goPath = filepath.Join(realHome, "go")
	}
	modCache := os.Getenv("GOMODCACHE")
	if modCache == "" {
		modCache = filepath.Join(filepath.SplitList(goPath)[0], "pkg", "mod")
	}
	cache := os.Getenv("GOCACHE")
	if cache == "" {
		parent, cacheErr := os.UserCacheDir()
		if cacheErr != nil {
			return 1, guardFailure("cache unavailable")
		}
		cache = filepath.Join(parent, "go-build")
	}
	env := os.Environ()
	for _, key := range isolatedOverrideKeys() {
		env = remove(env, key)
	}
	for key, value := range map[string]string{
		"HOME": home, "USERPROFILE": home, "HOMEDRIVE": "", "HOMEPATH": home,
		"XDG_CONFIG_HOME": filepath.Join(home, ".config"), "XDG_CACHE_HOME": filepath.Join(home, ".cache"),
		"XDG_DATA_HOME": filepath.Join(home, ".local", "share"), "XDG_STATE_HOME": filepath.Join(home, ".local", "state"), "XDG_RUNTIME_DIR": tmp,
		"TMPDIR": tmp, "TMP": tmp, "TEMP": tmp, "GOENV": "off", "GOPATH": goPath, "GOMODCACHE": modCache, "GOCACHE": cache,
		activeEnv: "1", realEnv: realHome,
	} {
		env = replace(env, key, value)
	}
	for _, entry := range opts.extraEnv {
		if key, value, ok := strings.Cut(entry, "="); ok {
			env = replace(env, key, value)
		}
	}
	command := exec.Command(opts.binary, opts.args...)
	if opts.kernel {
		// This sentinel is newly allocated by the harness; no existing private file
		// is inspected. Its read/write denial proves the kernel boundary is active.
		probe, probeErr := os.CreateTemp(realHome, ".w8ro-test-home-denied-")
		if probeErr != nil {
			return 1, guardFailure("guard probe allocation failed")
		}
		defer func() {
			if removeErr := os.Remove(probe.Name()); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) && err == nil {
				err = guardFailure("guard probe cleanup failed")
			}
		}()
		if _, writeErr := probe.WriteString("SENTINEL_DENIED_HOME"); writeErr != nil {
			_ = probe.Close()
			return 1, guardFailure("probe write failed")
		}
		if probe.Close() != nil {
			return 1, guardFailure("probe close failed")
		}
		env = replace(env, probeEnv, probe.Name())
		cwd, cwdErr := os.Getwd()
		if cwdErr != nil {
			return 1, guardFailure("workspace unavailable")
		}
		workspace := cwd
		for {
			if _, statErr := os.Stat(filepath.Join(workspace, "go.mod")); statErr == nil {
				break
			}
			parent := filepath.Dir(workspace)
			if parent == workspace {
				return 1, guardFailure("workspace unavailable")
			}
			workspace = parent
		}
		allow := []string{root, workspace, runtime.GOROOT(), modCache, cache} //nolint:staticcheck // The harness executes the pinned build toolchain in place, before any binary relocation.
		for index, path := range allow {
			resolved, evalErr := filepath.EvalSymlinks(path)
			if evalErr != nil {
				return 1, guardFailure("guard exception unavailable")
			}
			if checkErr := validateGuardException(realHome, resolved); checkErr != nil {
				return 1, checkErr
			}
			allow[index] = resolved
		}
		guardCmd := opts.guardCmd
		if guardCmd == nil {
			guardCmd = guardedCommand
		}
		guarded, guardErr := guardCmd(opts.binary, opts.args, realHome, allow)
		if guardErr != nil {
			return 1, guardErr
		}
		command = guarded
	}
	select {
	case sig := <-sigCh:
		return signalExitCode(sig), nil
	default:
	}
	command.Env = env
	command.Stdin, command.Stdout, command.Stderr = os.Stdin, os.Stdout, os.Stderr
	if command.SysProcAttr == nil {
		command.SysProcAttr = &syscall.SysProcAttr{}
	}
	command.SysProcAttr.Setpgid = true
	if startErr := command.Start(); startErr != nil {
		return 1, guardFailure("isolated launch failed")
	}
	pgid := command.Process.Pid
	waitCh := make(chan error, 1)
	go func() {
		waitCh <- command.Wait()
	}()
	select {
	case runErr := <-waitCh:
		select {
		case sig := <-sigCh:
			sysSig := toSyscallSignal(sig)
			drainProcessGroup(pgid)
			return 128 + int(sysSig), nil
		default:
		}
		if runErr == nil {
			return 0, nil
		}
		var exit *exec.ExitError
		if errors.As(runErr, &exit) {
			if exit.ExitCode() >= 0 {
				return exit.ExitCode(), nil
			}
			if ws, ok := exit.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
				return 128 + int(ws.Signal()), nil
			}
			return 1, nil
		}
		return 1, guardFailure("isolated launch failed")
	case sig := <-sigCh:
		sysSig := toSyscallSignal(sig)
		terminateProcessGroup(pgid, sysSig, opts.signalGrace, waitCh)
		return 128 + int(sysSig), nil
	}
}

func toSyscallSignal(sig os.Signal) syscall.Signal {
	if sysSig, ok := sig.(syscall.Signal); ok {
		return sysSig
	}
	return syscall.SIGTERM
}

func signalExitCode(sig os.Signal) int {
	return 128 + int(toSyscallSignal(sig))
}

func terminateProcessGroup(pgid int, sig syscall.Signal, grace time.Duration, waitCh <-chan error) {
	if grace <= 0 {
		grace = defaultSignalGrace
	}
	_ = syscall.Kill(-pgid, sig)
	timer := time.NewTimer(grace)
	select {
	case _ = <-waitCh:
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
	case <-timer.C:
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
		_ = <-waitCh
	}
	drainProcessGroup(pgid)
}

func drainProcessGroup(pgid int) {
	// Ensure no lingering descendant in the process group keeps writing to the
	// fixture directory while deferred cleanup runs.
	deadline := time.Now().Add(pgidDrainTimeout)
	for {
		if errors.Is(syscall.Kill(-pgid, 0), syscall.ESRCH) {
			return
		}
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
		if !time.Now().Before(deadline) {
			break
		}
		time.Sleep(pgidDrainPoll)
	}
	if !errors.Is(syscall.Kill(-pgid, 0), syscall.ESRCH) {
		fmt.Fprintf(os.Stderr, "test_home_guard: process group %d did not drain before cleanup\n", pgid)
	}
}

// Return fresh lists so callers cannot mutate the isolation policy.
func isolatedOverrideKeys() []string {
	return []string{
		"HERMES_HOME", "OPENCLAW_HOME", "OPENCLAW_CONFIG_PATH", "OPENCLAW_STATE_DIR", "W8RO_HOME",
		"OPENCODE_CONFIG", "OPENCODE_CONFIG_DIR", "OPENCODE_CONFIG_CONTENT", "OPENCODE_DB", "OPENCODE_TEST_HOME",
		"ZDOTDIR",
	}
}

func protectedHomeRoots(realHome string) []string {
	names := []string{
		".w8ro", ".w8router", ".openclaw", ".hermes",
		".config/opencode", ".local/share/opencode", ".local/state/opencode", ".cache/opencode", ".opencode",
	}
	roots := make([]string, 0, len(names))
	for _, name := range names {
		roots = append(roots, filepath.Join(realHome, filepath.FromSlash(name)))
	}
	return roots
}

func validateGuardException(realHome, path string) error {
	if within(path, realHome) || !filepath.IsAbs(path) {
		return guardFailure("unsafe guard exception")
	}
	for _, root := range protectedHomeRoots(realHome) {
		if within(root, path) || within(path, root) {
			return guardFailure("unsafe guard exception")
		}
	}
	return nil
}

func within(root, path string) bool {
	return path == root || strings.HasPrefix(path, root+string(os.PathSeparator))
}
func remove(env []string, key string) []string {
	result := make([]string, 0, len(env))
	for _, entry := range env {
		if !strings.HasPrefix(entry, key+"=") {
			result = append(result, entry)
		}
	}
	return result
}
func replace(env []string, key, value string) []string {
	return append(remove(env, key), key+"="+value)
}

type guardFailure string

func (reason guardFailure) Error() string { return string(reason) }
func verifyGuard() error {
	path := os.Getenv(probeEnv)
	if path == "" {
		return os.ErrInvalid
	}
	if file, err := os.Open(path); err == nil {
		_ = file.Close()
		return os.ErrInvalid
	} else if !errors.Is(err, os.ErrPermission) {
		return err
	}
	if file, err := os.OpenFile(path, os.O_WRONLY, 0); err == nil {
		_ = file.Close()
		return os.ErrInvalid
	} else if !errors.Is(err, os.ErrPermission) {
		return err
	}
	return nil
}

// Verify checks disposable HOME in normal runs, and kernel read/write denial
// in the separate proof run. No existing user state is read by either check.
func Verify(t *testing.T) {
	t.Helper()
	home, realHome := os.Getenv("HOME"), os.Getenv(realEnv)
	if os.Getenv(activeEnv) != "1" || !fixtureHome(realHome, home) {
		t.Fatal("test HOME isolation inactive")
	}
	info, err := os.Stat(home)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
		t.Fatal("test HOME must be private")
	}
	for _, key := range []string{"USERPROFILE", "HOMEPATH", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME"} {
		if !within(home, os.Getenv(key)) {
			t.Fatalf("%s escaped disposable HOME", key)
		}
	}
	for _, key := range isolatedOverrideKeys() {
		if _, present := os.LookupEnv(key); present {
			t.Fatalf("%s escaped environment cleanup", key)
		}
	}
	if os.Getenv(kernelEnv) == "1" && verifyGuard() != nil {
		t.Fatal("host HOME read/write guard ineffective")
	}
	// A helper which inherits the active marker but regresses to the real HOME
	// must fail in TestMain, before even this regression test can execute.
	child := exec.Command(os.Args[0], "-test.run=^TestRealHomeAccessGuard$")
	child.Env = replace(os.Environ(), "HOME", realHome)
	output, err := child.CombinedOutput()
	var status *exec.ExitError
	if !errors.As(err, &status) || status.ExitCode() != 1 || string(output) != "test_home_guard: disposable HOME unavailable\n" {
		t.Fatal("real HOME helper was not refused before test execution")
	}
}

func activeIsolationHomes(home, realHome, active string) (string, string, bool) {
	if active != "1" || !fixtureHome(realHome, home) {
		return "", "", false
	}
	return home, realHome, true
}

// RealHome returns the host HOME path recorded before isolation so nested
// sandboxes can deny host state roots without reading or logging host files.
// It fails the test if HOME isolation is inactive.
func RealHome(t *testing.T) string {
	t.Helper()
	_, realHome, ok := activeIsolationHomes(os.Getenv("HOME"), os.Getenv(realEnv), os.Getenv(activeEnv))
	if !ok {
		t.Fatal("test HOME isolation inactive")
	}
	return realHome
}

// PrivateDir allocates a private 0700 directory inside the isolated test HOME
// and registers cleanup. It fails the test if HOME isolation is inactive.
func PrivateDir(t *testing.T, pattern string) string {
	t.Helper()
	home, _, ok := activeIsolationHomes(os.Getenv("HOME"), os.Getenv(realEnv), os.Getenv(activeEnv))
	if !ok {
		t.Fatal("test HOME isolation inactive")
	}
	dir, err := os.MkdirTemp(home, pattern)
	if err != nil {
		t.Fatal(err)
	}
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // This is a private test directory; owner execute permission is required for traversal.
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = removeFixtureTree(dir)
	})
	return dir
}
