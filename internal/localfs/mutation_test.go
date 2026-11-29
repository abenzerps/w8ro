package localfs

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

const lockHelperEnvironment = "W8RO_LOCALFS_LOCK_HELPER"
const lockHelperUmaskEnvironment = "W8RO_LOCALFS_LOCK_UMASK"

func TestTryLockCreatesSecurePersistentState(t *testing.T) {
	var nilLease *LockLease
	if err := nilLease.Close(); err != nil {
		t.Fatal("nil lease close failed")
	}
	if err := (&LockLease{}).Close(); err != nil {
		t.Fatal("zero-value lease close failed")
	}
	parent := safeScratch(t)
	scoped, root := newTestScope(t, parent)

	if _, err := scoped.Inspect(context.Background(), 128); err != nil {
		t.Fatal(err)
	}
	if _, _, err := scoped.Read(context.Background(), 128); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("read-only operation created root")
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	lease, err := scoped.TryLock(canceled)
	assertCode(t, err, CodeCanceled)
	if lease != nil {
		t.Fatal("canceled lock returned a lease")
	}
	if _, err := os.Lstat(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("canceled lock created root")
	}

	beforeFD := descriptorCount(t)
	lease, err = scoped.TryLock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	assertDescriptorCloseOnExec(t, lease.state.parentFD)
	assertDescriptorCloseOnExec(t, lease.state.rootFD)
	assertDescriptorCloseOnExec(t, lease.state.lockFD)
	assertSecureRootAndLock(t, root)
	if err := lease.Close(); err != nil {
		t.Fatal(err)
	}
	if err := lease.Close(); err != nil {
		t.Fatal("second close was not idempotent")
	}
	assertSecureRootAndLock(t, root)

	parentFD, rootFD, err := scoped.openMutationRoot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	assertDescriptorCloseOnExec(t, rootFD)
	closeDescriptor(rootFD)
	closeDescriptor(parentFD)

	for range 100 {
		lease, err := scoped.TryLock(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if err := lease.Close(); err != nil {
			t.Fatal(err)
		}
	}
	afterFD := descriptorCount(t)
	if beforeFD >= 0 && afterFD > beforeFD+2 {
		t.Fatalf("descriptor count grew from %d to %d", beforeFD, afterFD)
	}
}

func TestLockLeaseCopiesShareOwnership(t *testing.T) {
	parent := safeScratch(t)
	scoped, _ := newTestScope(t, parent)
	unrelated, err := os.Open(parent)
	if err != nil {
		t.Fatal(err)
	}
	defer unrelated.Close()
	beforeFD := descriptorCount(t)

	lease, err := scoped.TryLock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	copyFirst := *lease
	if firstErr := lease.Close(); firstErr != nil {
		t.Fatal(firstErr)
	} else if copyErr := copyFirst.Close(); !errors.Is(copyErr, firstErr) {
		t.Fatal("lease copy returned a different close result")
	}
	if err := lease.Close(); err != nil {
		t.Fatal("repeated original close failed")
	}

	reacquired, err := scoped.TryLock(context.Background())
	if err != nil {
		t.Fatal("lease copy retained lock ownership")
	}
	copySecond := *reacquired
	if firstErr := copySecond.Close(); firstErr != nil {
		t.Fatal(firstErr)
	} else if originalErr := reacquired.Close(); !errors.Is(originalErr, firstErr) {
		t.Fatal("original lease returned a different copy close result")
	}
	var stat unix.Stat_t
	if err := unix.Fstat(int(unrelated.Fd()), &stat); err != nil {
		t.Fatal("lease copy close affected an unrelated descriptor")
	}
	afterFD := descriptorCount(t)
	if beforeFD >= 0 && afterFD > beforeFD+2 {
		t.Fatalf("copied lease descriptor count grew from %d to %d", beforeFD, afterFD)
	}
}

func TestTryLockContentionUsesCanonicalRootLock(t *testing.T) {
	parent := safeScratch(t)
	root := filepath.Join(parent, "sentinel-root")
	first := newScopedForTarget(t, root, "state.json")
	second := newScopedForTarget(t, root, "catalog.json")

	lease, err := first.TryLock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	beforeFD := descriptorCount(t)
	for range 100 {
		contended, err := second.TryLock(context.Background())
		assertCode(t, err, CodeLockBusy)
		if contended != nil || strings.Contains(err.Error(), root) || strings.Contains(err.Error(), fileContentSentinel) {
			t.Fatal("contention error leaked details or returned a lease")
		}
	}
	afterFD := descriptorCount(t)
	if beforeFD >= 0 && afterFD > beforeFD+2 {
		t.Fatalf("busy path descriptor count grew from %d to %d", beforeFD, afterFD)
	}
	if err := lease.Close(); err != nil {
		t.Fatal(err)
	}
	lease, err = second.TryLock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := lease.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestTryLockRejectsUnsafeStateWithoutRepair(t *testing.T) {
	t.Run("unsafe parent", func(t *testing.T) {
		parent := safeScratch(t)
		if err := os.Chmod(parent, 0o722); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(parent, 0o700) })
		scoped, root := newTestScope(t, parent)
		lease, err := scoped.TryLock(context.Background())
		assertCode(t, err, CodeParentUnsafe)
		if lease != nil {
			t.Fatal("unsafe parent returned a lease")
		}
		if _, err := os.Lstat(root); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("unsafe parent allowed root creation")
		}
	})

	rootCases := []struct {
		name   string
		create func(*testing.T, string, string)
	}{
		{name: "symlink", create: func(t *testing.T, parent, root string) {
			realRoot := filepath.Join(parent, "real-root")
			mustMkdir(t, realRoot, 0o700)
			if err := os.Symlink(realRoot, root); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "regular", create: func(t *testing.T, _, root string) { mustWrite(t, root, 0o600, []byte(fileContentSentinel)) }},
		{name: "wrong mode", create: func(t *testing.T, _, root string) { mustMkdir(t, root, 0o755) }},
	}
	for _, test := range rootCases {
		t.Run("root "+test.name, func(t *testing.T) {
			parent := safeScratch(t)
			scoped, root := newTestScope(t, parent)
			test.create(t, parent, root)
			before := secureTreeSnapshot(t, parent)
			beforeFD := descriptorCount(t)
			for range 25 {
				lease, err := scoped.TryLock(context.Background())
				assertCode(t, err, CodeRootUnsafe)
				if lease != nil {
					t.Fatal("unsafe root returned a lease")
				}
			}
			afterFD := descriptorCount(t)
			if beforeFD >= 0 && afterFD > beforeFD+2 {
				t.Fatalf("unsafe root descriptor count grew from %d to %d", beforeFD, afterFD)
			}
			if !sameSecureTreeSnapshot(before, secureTreeSnapshot(t, parent)) {
				t.Fatal("unsafe root was accepted or repaired")
			}
		})
	}

	lockCases := []struct {
		name   string
		create func(*testing.T, string)
	}{
		{name: "symlink", create: func(t *testing.T, path string) {
			if err := os.Symlink("state.json", path); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "directory", create: func(t *testing.T, path string) { mustMkdir(t, path, 0o700) }},
		{name: "fifo", create: func(t *testing.T, path string) {
			if err := syscall.Mkfifo(path, 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "wrong mode", create: func(t *testing.T, path string) { mustWrite(t, path, 0o644, []byte(fileContentSentinel)) }},
		{name: "nonempty", create: func(t *testing.T, path string) { mustWrite(t, path, 0o600, []byte(fileContentSentinel)) }},
	}
	for _, test := range lockCases {
		t.Run("lock "+test.name, func(t *testing.T) {
			parent := safeScratch(t)
			scoped, root := newTestScope(t, parent)
			mustMkdir(t, root, 0o700)
			mustWrite(t, filepath.Join(root, "state.json"), 0o600, []byte(fileContentSentinel))
			test.create(t, filepath.Join(root, "mutation.lock"))
			before := secureTreeSnapshot(t, root)
			beforeFD := descriptorCount(t)
			for range 25 {
				lease, err := scoped.TryLock(context.Background())
				assertCode(t, err, CodeLockUnsafe)
				if lease != nil {
					t.Fatal("unsafe lock returned a lease")
				}
			}
			afterFD := descriptorCount(t)
			if beforeFD >= 0 && afterFD > beforeFD+2 {
				t.Fatalf("unsafe lock descriptor count grew from %d to %d", beforeFD, afterFD)
			}
			if !sameSecureTreeSnapshot(before, secureTreeSnapshot(t, root)) {
				t.Fatal("unsafe lock was accepted or repaired")
			}
		})
	}

	wrongOwner := fileMetadata{uid: uint32(os.Geteuid() + 1), mode: syscall.S_IFREG | 0o600, linkCount: 1}
	if isSafeLock(wrongOwner) {
		t.Fatal("wrong-owner lock metadata classified safe")
	}
	hardLinked := fileMetadata{uid: uint32(os.Geteuid()), mode: syscall.S_IFREG | 0o600, linkCount: 2}
	if isSafeLock(hardLinked) {
		t.Fatal("hard-linked lock metadata classified safe")
	}
}

func TestTryLockCrossProcessAndCreateRace(t *testing.T) {
	parent := safeScratch(t)
	scoped, root := newTestScope(t, parent)
	lease, err := scoped.TryLock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	held := startLockHelper(t, root)
	held.begin(t)
	if got := held.result(t); got != 'B' {
		t.Fatalf("contended subprocess result = %q", got)
	}
	held.finish(t)
	if err := lease.Close(); err != nil {
		t.Fatal(err)
	}

	available := startLockHelper(t, root)
	available.begin(t)
	if got := available.result(t); got != 'L' {
		t.Fatalf("released subprocess result = %q", got)
	}
	available.finish(t)

	raceParent := safeScratch(t)
	raceRoot := filepath.Join(raceParent, "sentinel-root")
	left := startLockHelper(t, raceRoot)
	right := startLockHelper(t, raceRoot)
	left.begin(t)
	right.begin(t)
	leftResult := left.result(t)
	rightResult := right.result(t)
	if !((leftResult == 'L' && rightResult == 'B') || (leftResult == 'B' && rightResult == 'L')) {
		t.Fatalf("create-race results = %q, %q", leftResult, rightResult)
	}
	left.finish(t)
	right.finish(t)
	assertSecureRootAndLock(t, raceRoot)
}

func TestInspectCrossProcessLockStates(t *testing.T) {
	parent := safeScratch(t)
	scoped, root := newTestScope(t, parent)
	lease, err := scoped.TryLock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := lease.Close(); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(root, "state.json"), 0o600, []byte("stable"))

	held := startLockHelper(t, root)
	held.begin(t)
	if got := held.result(t); got != 'L' {
		t.Fatal("subprocess did not acquire exclusive lock")
	}
	busy, err := scoped.Inspect(context.Background(), 32)
	if err != nil || busy.LockState != LockStateBusy || busy.TargetState != TargetStateRead ||
		busy.TemporariesScanned || busy.Stability != InspectionStable {
		t.Fatal("exclusive cross-process lock was not classified busy")
	}
	clear(busy.TargetContent)
	held.finish(t)

	type inspectOutcome struct {
		result Inspection
		err    error
	}
	enteredScan := make(chan struct{})
	releaseScan := make(chan struct{})
	directoryNames := scoped.inspection.directoryNames
	scoped.inspection.directoryNames = func(ctx context.Context, fd int) ([]string, error) {
		select {
		case <-enteredScan:
		default:
			close(enteredScan)
			<-releaseScan
		}
		return directoryNames(ctx, fd)
	}
	outcome := make(chan inspectOutcome, 1)
	go func() {
		result, inspectErr := scoped.Inspect(context.Background(), 32)
		outcome <- inspectOutcome{result: result, err: inspectErr}
	}()
	<-enteredScan
	contended := startLockHelper(t, root)
	contended.begin(t)
	if got := contended.result(t); got != 'B' {
		close(releaseScan)
		t.Fatal("shared inspection lock did not block exclusive subprocess")
	}
	contended.finish(t)
	close(releaseScan)
	shared := <-outcome
	if shared.err != nil || shared.result.LockState != LockStateShared || shared.result.Stability != InspectionStable {
		t.Fatal("shared cross-process inspection failed")
	}
	clear(shared.result.TargetContent)
}

func TestTryLockCreatesExactModesUnderRestrictiveUmask(t *testing.T) {
	parent := safeScratch(t)
	_, root := newTestScope(t, parent)
	helper := startLockHelperWithUmask(t, root)
	helper.begin(t)
	if got := helper.result(t); got != 'L' {
		t.Fatalf("restrictive-umask subprocess result = %q", got)
	}
	helper.finish(t)
	assertSecureRootAndLock(t, root)
}

func TestTryLockRestrictiveUmaskDoesNotRepairExistingRoot(t *testing.T) {
	parent := safeScratch(t)
	_, root := newTestScope(t, parent)
	mustMkdir(t, root, 0o755)
	before := secureTreeSnapshot(t, parent)
	helper := startLockHelperWithUmask(t, root)
	helper.begin(t)
	if got := helper.result(t); got != 'U' {
		t.Fatalf("wrong-mode restrictive-umask subprocess result = %q", got)
	}
	helper.finish(t)
	if !sameSecureTreeSnapshot(before, secureTreeSnapshot(t, parent)) {
		t.Fatal("pre-existing wrong-mode root was changed")
	}
}

func TestTryLockSubprocessHelper(t *testing.T) {
	if os.Getenv(lockHelperEnvironment) != "1" {
		return
	}
	start := os.NewFile(3, "")
	result := os.NewFile(4, "")
	release := os.NewFile(5, "")
	if start == nil || result == nil || release == nil {
		t.Fatal("helper pipe unavailable")
	}
	defer start.Close()
	defer release.Close()
	_, _ = io.Copy(io.Discard, start)
	if os.Getenv(lockHelperUmaskEnvironment) == "1" {
		// Restore before the testing runtime writes coverage files.
		previous := syscall.Umask(0o777)
		defer syscall.Umask(previous)
	}

	scoped := newScopedForTarget(t, os.Getenv("W8RO_LOCALFS_LOCK_ROOT"), "state.json")
	lease, err := scoped.TryLock(context.Background())
	status := byte('L')
	if errorCode(err) == CodeLockBusy {
		status = 'B'
	} else if errorCode(err) == CodeRootUnsafe {
		status = 'U'
	} else if err != nil {
		status = 'E'
	}
	if _, err := result.Write([]byte{status}); err != nil {
		t.Fatal("helper result write failed")
	}
	if err := result.Close(); err != nil {
		t.Fatal("helper result close failed")
	}
	if lease != nil {
		_, _ = io.Copy(io.Discard, release)
		if err := lease.Close(); err != nil {
			t.Fatal("helper lease close failed")
		}
	}
}

type lockHelperProcess struct {
	command       *exec.Cmd
	startWriter   *os.File
	resultReader  *os.File
	releaseWriter *os.File
	output        bytes.Buffer
	waited        bool
}

func startLockHelper(t *testing.T, root string) *lockHelperProcess {
	return startLockHelperMode(t, root, false)
}

func startLockHelperWithUmask(t *testing.T, root string) *lockHelperProcess {
	return startLockHelperMode(t, root, true)
}

func startLockHelperMode(t *testing.T, root string, restrictiveUmask bool) *lockHelperProcess {
	t.Helper()
	startReader, startWriter, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	resultReader, resultWriter, err := os.Pipe()
	if err != nil {
		startReader.Close()
		startWriter.Close()
		t.Fatal(err)
	}
	releaseReader, releaseWriter, err := os.Pipe()
	if err != nil {
		startReader.Close()
		startWriter.Close()
		resultReader.Close()
		resultWriter.Close()
		t.Fatal(err)
	}
	process := &lockHelperProcess{startWriter: startWriter, resultReader: resultReader, releaseWriter: releaseWriter}
	process.command = exec.Command(os.Args[0], "-test.run=^TestTryLockSubprocessHelper$")
	process.command.Env = append(os.Environ(), lockHelperEnvironment+"=1", "W8RO_LOCALFS_LOCK_ROOT="+root)
	if restrictiveUmask {
		process.command.Env = append(process.command.Env, lockHelperUmaskEnvironment+"=1")
	}
	process.command.ExtraFiles = []*os.File{startReader, resultWriter, releaseReader}
	process.command.Stdout = &process.output
	process.command.Stderr = &process.output
	if err := process.command.Start(); err != nil {
		startReader.Close()
		startWriter.Close()
		resultReader.Close()
		resultWriter.Close()
		releaseReader.Close()
		releaseWriter.Close()
		t.Fatal(err)
	}
	startReader.Close()
	resultWriter.Close()
	releaseReader.Close()
	t.Cleanup(func() {
		process.startWriter.Close()
		process.resultReader.Close()
		process.releaseWriter.Close()
		if !process.waited {
			_ = process.command.Process.Kill()
			_ = process.command.Wait()
		}
	})
	return process
}

func (process *lockHelperProcess) begin(t *testing.T) {
	t.Helper()
	if err := process.startWriter.Close(); err != nil {
		t.Fatal(err)
	}
}

func (process *lockHelperProcess) result(t *testing.T) byte {
	t.Helper()
	value, err := io.ReadAll(process.resultReader)
	if err != nil || len(value) != 1 {
		t.Fatal("invalid helper result")
	}
	return value[0]
}

func (process *lockHelperProcess) finish(t *testing.T) {
	t.Helper()
	if err := process.releaseWriter.Close(); err != nil {
		t.Fatal(err)
	}
	if err := process.command.Wait(); err != nil {
		t.Fatal("lock helper failed")
	}
	process.waited = true
	if strings.Contains(process.output.String(), fileContentSentinel) {
		t.Fatal("lock helper leaked sentinel content")
	}
}

func newScopedForTarget(t *testing.T, root, target string) *ScopedEntry {
	t.Helper()
	scoped, err := NewScopedEntry(root, mustName(t, target), mustName(t, "mutation.lock"))
	if err != nil {
		t.Fatal(err)
	}
	return scoped
}

func assertDescriptorCloseOnExec(t *testing.T, fd int) {
	t.Helper()
	flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0)
	if err != nil || flags&unix.FD_CLOEXEC == 0 {
		t.Fatal("descriptor does not carry FD_CLOEXEC")
	}
}

func assertSecureRootAndLock(t *testing.T, root string) {
	t.Helper()
	rootInfo, err := os.Lstat(root)
	if err != nil || !rootInfo.IsDir() || rootInfo.Mode().Perm() != 0o700 {
		t.Fatal("root metadata is not secure")
	}
	rootStat, ok := rootInfo.Sys().(*syscall.Stat_t)
	if !ok || rootStat.Uid != uint32(os.Geteuid()) {
		t.Fatal("root ownership is not secure")
	}
	lockInfo, err := os.Lstat(filepath.Join(root, "mutation.lock"))
	if err != nil || !lockInfo.Mode().IsRegular() || lockInfo.Mode().Perm() != 0o600 || lockInfo.Size() != 0 {
		t.Fatal("lock metadata is not secure")
	}
	lockStat, ok := lockInfo.Sys().(*syscall.Stat_t)
	if !ok || lockStat.Uid != uint32(os.Geteuid()) || lockStat.Nlink != 1 {
		t.Fatal("lock ownership is not secure")
	}
	content, err := os.ReadFile(filepath.Join(root, "mutation.lock"))
	if err != nil || len(content) != 0 {
		t.Fatal("persistent lock is not empty")
	}
}
