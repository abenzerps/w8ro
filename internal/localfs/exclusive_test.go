package localfs

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/sys/unix"
)

const exclusiveHelperEnvironment = "W8RO_LOCALFS_EXCLUSIVE_HELPER"

var _ interface {
	WithExclusive(context.Context, int64, func([]byte, bool, func([]byte) error) error) error
	WithExclusiveRecovery(context.Context, int64, func([]byte, bool, bool, func([]byte) error) error) error
} = (*ScopedEntry)(nil)

func TestWithExclusiveValidation(t *testing.T) {
	parent := safeScratch(t)
	scoped, root := newTestScope(t, parent)
	callback := func([]byte, bool, func([]byte) error) error { return nil }
	deadline, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var nilScoped *ScopedEntry
	assertCode(t, nilScoped.WithExclusive(deadline, 128, callback), CodeInvalidArgument)
	assertCode(t, scoped.WithExclusive(nil, 128, callback), CodeInvalidArgument)
	assertCode(t, scoped.WithExclusive(context.Background(), 128, callback), CodeInvalidArgument)
	for _, limit := range []int64{-1, 0, math.MaxInt64} {
		assertCode(t, scoped.WithExclusive(deadline, limit, callback), CodeInvalidArgument)
	}
	assertCode(t, scoped.WithExclusive(deadline, 128, nil), CodeInvalidArgument)

	canceled, cancelCanceled := context.WithTimeout(context.Background(), 5*time.Second)
	cancelCanceled()
	err := scoped.WithExclusive(canceled, 128, callback)
	assertCode(t, err, CodeCanceled)
	if !errors.Is(err, context.Canceled) {
		t.Fatal("pre-canceled transaction lost its cause")
	}

	expired, cancelExpired := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelExpired()
	err = scoped.WithExclusive(expired, 128, callback)
	assertCode(t, err, CodeCanceled)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("expired transaction lost its deadline cause")
	}
	if _, statErr := os.Lstat(root); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatal("invalid or canceled transaction mutated the filesystem")
	}
}

func TestWithExclusiveLifecycle(t *testing.T) {
	t.Run("missing root and target", func(t *testing.T) {
		parent := safeScratch(t)
		scoped, root := newTestScope(t, parent)
		ctx, cancel := exclusiveTestContext(t)
		defer cancel()
		called := false
		err := scoped.WithExclusive(ctx, 128, func(current []byte, exists bool, _ func([]byte) error) error {
			called = true
			if current != nil || exists {
				t.Fatal("missing target was not reported as absent")
			}
			return nil
		})
		if err != nil || !called {
			t.Fatal("missing-target transaction failed")
		}
		assertSecureRootAndLock(t, root)
		if _, statErr := os.Lstat(filepath.Join(root, "state.json")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatal("no-op transaction created a target")
		}
	})

	t.Run("existing target and replace share lock", func(t *testing.T) {
		parent := safeScratch(t)
		scoped, root := newTestScope(t, parent)
		prepareExclusiveTarget(t, scoped, []byte("old-value"))
		ctx, cancel := exclusiveTestContext(t)
		defer cancel()
		err := scoped.WithExclusive(ctx, 128, func(current []byte, exists bool, replace func([]byte) error) error {
			if !exists || !bytes.Equal(current, []byte("old-value")) {
				t.Fatal("callback did not receive the current target")
			}
			contended, lockErr := scoped.TryLock(context.Background())
			assertCode(t, lockErr, CodeLockBusy)
			if contended != nil {
				t.Fatal("callback did not run under the canonical lock")
			}
			return replace([]byte("new-value"))
		})
		if err != nil {
			t.Fatal(err)
		}
		assertCanonicalTarget(t, root, "new-value")
	})

	t.Run("orphan cleanup precedes callback", func(t *testing.T) {
		parent := safeScratch(t)
		scoped, root := newTestScope(t, parent)
		prepareExclusiveTarget(t, scoped, []byte("current"))
		temporary := filepath.Join(root, ".state.json.tmp-00000000000000000000000000000011")
		mustWrite(t, temporary, 0o600, []byte("orphan"))
		ctx, cancel := exclusiveTestContext(t)
		defer cancel()
		if err := scoped.WithExclusive(ctx, 128, func(current []byte, exists bool, _ func([]byte) error) error {
			if !exists || !bytes.Equal(current, []byte("current")) {
				t.Fatal("cleanup changed the canonical target")
			}
			if _, statErr := os.Lstat(temporary); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatal("verified orphan was not removed before callback")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("unsafe temporary blocks callback", func(t *testing.T) {
		parent := safeScratch(t)
		scoped, root := newTestScope(t, parent)
		prepareExclusiveTarget(t, scoped, []byte("current"))
		unsafe := filepath.Join(root, ".state.json.tmp-00000000000000000000000000000012")
		mustWrite(t, unsafe, 0o644, []byte("unsafe"))
		before := secureTreeSnapshot(t, root)
		ctx, cancel := exclusiveTestContext(t)
		defer cancel()
		called := false
		err := scoped.WithExclusive(ctx, 128, func([]byte, bool, func([]byte) error) error {
			called = true
			return nil
		})
		assertCode(t, err, CodeTemporaryUnsafe)
		if called || !sameSecureTreeSnapshot(before, secureTreeSnapshot(t, root)) {
			t.Fatal("unsafe temporary reached callback or was mutated")
		}
	})

	t.Run("oversize target blocks callback", func(t *testing.T) {
		parent := safeScratch(t)
		scoped, root := newTestScope(t, parent)
		prepareExclusiveTarget(t, scoped, []byte("oversize"))
		before := secureTreeSnapshot(t, root)
		ctx, cancel := exclusiveTestContext(t)
		defer cancel()
		called := false
		err := scoped.WithExclusive(ctx, 3, func([]byte, bool, func([]byte) error) error {
			called = true
			return nil
		})
		assertCode(t, err, CodeTooLarge)
		if called || !sameSecureTreeSnapshot(before, secureTreeSnapshot(t, root)) {
			t.Fatal("oversize target reached callback or was mutated")
		}
	})

	t.Run("no-op and domain callback error preserve target", func(t *testing.T) {
		parent := safeScratch(t)
		scoped, root := newTestScope(t, parent)
		prepareExclusiveTarget(t, scoped, []byte("unchanged"))
		before := secureTreeSnapshot(t, root)
		ctx, cancel := exclusiveTestContext(t)
		if err := scoped.WithExclusive(ctx, 128, func([]byte, bool, func([]byte) error) error { return nil }); err != nil {
			cancel()
			t.Fatal(err)
		}
		cancel()
		if !sameSecureTreeSnapshot(before, secureTreeSnapshot(t, root)) {
			t.Fatal("no-op transaction changed the target")
		}

		cause := &exclusiveDomainError{code: "state_stale_revision", private: "SENTINEL_EXCLUSIVE_CALLBACK_DO_NOT_ECHO"}
		var retained []byte
		ctx, cancel = exclusiveTestContext(t)
		err := scoped.WithExclusive(ctx, 128, func(current []byte, _ bool, _ func([]byte) error) error {
			retained = current
			return cause
		})
		cancel()
		var typed *exclusiveDomainError
		if err != cause || !errors.Is(err, cause) || !errors.As(err, &typed) || typed != cause ||
			errorCode(err) != "" || err.Error() != "state_stale_revision" || strings.Contains(err.Error(), "SENTINEL_") {
			t.Fatal("domain callback error identity or safe text changed")
		}
		assertZeroBytes(t, retained)
		if !sameSecureTreeSnapshot(before, secureTreeSnapshot(t, root)) {
			t.Fatal("callback error changed the target")
		}
		assertNoTemporaryNames(t, root)
		ctx, cancel = exclusiveTestContext(t)
		if err := scoped.WithExclusive(ctx, 128, func([]byte, bool, func([]byte) error) error { return nil }); err != nil {
			cancel()
			t.Fatal("callback error retained the lock")
		}
		cancel()
	})
}

func TestWithExclusiveBufferAndClosureOwnership(t *testing.T) {
	parent := safeScratch(t)
	scoped, root := newTestScope(t, parent)
	prepareExclusiveTarget(t, scoped, []byte("SENTINEL_EXCLUSIVE_CURRENT_DO_NOT_ECHO"))

	var retained []byte
	var escaped func([]byte) error
	ctx, cancel := exclusiveTestContext(t)
	err := scoped.WithExclusive(ctx, 128, func(current []byte, exists bool, replace func([]byte) error) error {
		if !exists {
			t.Fatal("existing target reported absent")
		}
		retained = current
		escaped = replace
		return nil
	})
	cancel()
	if err != nil {
		t.Fatal(err)
	}
	assertZeroBytes(t, retained)
	assertCode(t, escaped([]byte("late-value")), CodeInvalidArgument)
	assertCanonicalTarget(t, root, "SENTINEL_EXCLUSIVE_CURRENT_DO_NOT_ECHO")

	var secondErr error
	ctx, cancel = exclusiveTestContext(t)
	err = scoped.WithExclusive(ctx, 128, func(_ []byte, _ bool, replace func([]byte) error) error {
		if err := replace([]byte("first-value")); err != nil {
			return err
		}
		secondErr = replace([]byte("second-value"))
		return nil
	})
	cancel()
	if err != nil {
		t.Fatal(err)
	}
	assertCode(t, secondErr, CodeInvalidArgument)
	assertCanonicalTarget(t, root, "first-value")

	ctx, cancel = exclusiveTestContext(t)
	var repeatedErr error
	err = scoped.WithExclusive(ctx, 128, func(_ []byte, _ bool, replace func([]byte) error) error {
		firstErr := replace(nil)
		repeatedErr = replace([]byte("not-installed"))
		return firstErr
	})
	cancel()
	assertCode(t, err, CodeInvalidArgument)
	assertCode(t, repeatedErr, CodeInvalidArgument)
	assertCanonicalTarget(t, root, "first-value")

	input := []byte("SENTINEL_EXCLUSIVE_REPLACE_DO_NOT_ECHO")
	inputBefore := bytes.Clone(input)
	scoped.operations.write = func(int, []byte) (int, error) { return 0, unix.EIO }
	ctx, cancel = exclusiveTestContext(t)
	var directReplaceErr error
	err = scoped.WithExclusive(ctx, 128, func(_ []byte, _ bool, replace func([]byte) error) error {
		directReplaceErr = replace(input)
		return directReplaceErr
	})
	cancel()
	assertCode(t, err, CodeIOUnavailable)
	if err != directReplaceErr {
		t.Fatal("direct replace error was unnecessarily wrapped or joined")
	}

	callbackCause := errors.New("SENTINEL_EXCLUSIVE_REPLACE_CAUSE_DO_NOT_ECHO")
	ctx, cancel = exclusiveTestContext(t)
	err = scoped.WithExclusive(ctx, 128, func(_ []byte, _ bool, replace func([]byte) error) error {
		return errors.Join(replace(input), callbackCause)
	})
	cancel()
	assertCode(t, err, CodeIOUnavailable)
	if !errors.Is(err, callbackCause) || strings.Contains(err.Error(), "SENTINEL_") || !bytes.Equal(input, inputBefore) {
		t.Fatal("replace input leaked or was mutated")
	}
	assertCanonicalTarget(t, root, "first-value")
}

func TestWithExclusivePanicCleanupAndReacquire(t *testing.T) {
	parent := safeScratch(t)
	scoped, _ := newTestScope(t, parent)
	prepareExclusiveTarget(t, scoped, []byte("SENTINEL_EXCLUSIVE_PANIC_DO_NOT_ECHO"))
	var retained []byte
	var recovered any
	func() {
		defer func() { recovered = recover() }()
		ctx, cancel := exclusiveTestContext(t)
		defer cancel()
		_ = scoped.WithExclusive(ctx, 128, func(current []byte, _ bool, _ func([]byte) error) error {
			retained = current
			panic("exclusive-test-panic")
		})
	}()
	if recovered != "exclusive-test-panic" {
		t.Fatal("callback panic was converted or replaced")
	}
	assertZeroBytes(t, retained)

	ctx, cancel := exclusiveTestContext(t)
	defer cancel()
	if err := scoped.WithExclusive(ctx, 128, func([]byte, bool, func([]byte) error) error { return nil }); err != nil {
		t.Fatal("panic path retained the lock")
	}
}

func TestWithExclusiveCommittedThenCallbackError(t *testing.T) {
	parent := safeScratch(t)
	scoped, root := newTestScope(t, parent)
	prepareExclusiveTarget(t, scoped, []byte("before"))
	cause := errors.New("SENTINEL_EXCLUSIVE_COMMITTED_CAUSE_DO_NOT_ECHO")
	ctx, cancel := exclusiveTestContext(t)
	defer cancel()
	err := scoped.WithExclusive(ctx, 128, func(_ []byte, _ bool, replace func([]byte) error) error {
		if err := replace([]byte("committed")); err != nil {
			return err
		}
		return cause
	})
	assertCode(t, err, CodeDurability)
	if !errors.Is(err, cause) || strings.Contains(err.Error(), "SENTINEL_") {
		t.Fatal("committed callback cause was lost or exposed")
	}
	assertCanonicalTarget(t, root, "committed")
	assertNoTemporaryNames(t, root)
}

func TestWithExclusiveContentionAndDescriptorOwnership(t *testing.T) {
	parent := safeScratch(t)
	scoped, _ := newTestScope(t, parent)
	lease, err := scoped.TryLock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		called := false
		deadline, cancelDeadline := context.WithTimeout(context.Background(), 40*time.Millisecond)
		err = scoped.WithExclusive(deadline, 128, func([]byte, bool, func([]byte) error) error {
			called = true
			return nil
		})
		cancelDeadline()
		assertCode(t, err, CodeCanceled)
		if !errors.Is(err, context.DeadlineExceeded) || called {
			t.Fatal("deadline contention reached callback or lost its cause")
		}
	})
	synctest.Test(t, func(t *testing.T) {
		called := false
		canceled, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		cancelTimer := time.AfterFunc(20*time.Millisecond, cancel)
		err = scoped.WithExclusive(canceled, 128, func([]byte, bool, func([]byte) error) error {
			called = true
			return nil
		})
		cancelTimer.Stop()
		cancel()
		assertCode(t, err, CodeCanceled)
		if !errors.Is(err, context.Canceled) || called {
			t.Fatal("explicit cancellation reached callback or lost its cause")
		}
	})
	if err := lease.Close(); err != nil {
		t.Fatal(err)
	}

	beforeFD := descriptorCount(t)
	for range 100 {
		ctx, cancel := exclusiveTestContext(t)
		err := scoped.WithExclusive(ctx, 128, func([]byte, bool, func([]byte) error) error { return nil })
		cancel()
		if err != nil {
			t.Fatal(err)
		}
	}
	afterFD := descriptorCount(t)
	if beforeFD >= 0 && afterFD > beforeFD+2 {
		t.Fatalf("exclusive transaction descriptor count grew from %d to %d", beforeFD, afterFD)
	}
}

func TestWithExclusiveCrossProcessContention(t *testing.T) {
	parent := safeScratch(t)
	root := filepath.Join(parent, "sentinel-root")
	scoped := newScopedForTarget(t, root, "state.json")
	helper := startExclusiveHelper(t, root)
	helper.begin(t)
	if got := helper.entered(t); got != 'E' {
		t.Fatal("subprocess did not enter its exclusive callback")
	}

	called := false
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	err := scoped.WithExclusive(ctx, 128, func([]byte, bool, func([]byte) error) error {
		called = true
		return nil
	})
	cancel()
	assertCode(t, err, CodeCanceled)
	if !errors.Is(err, context.DeadlineExceeded) || called {
		t.Fatal("cross-process contention allowed concurrent callback entry")
	}

	helper.release(t)
	helper.finish(t)
	ctx, cancel = exclusiveTestContext(t)
	defer cancel()
	if err := scoped.WithExclusive(ctx, 128, func([]byte, bool, func([]byte) error) error {
		called = true
		return nil
	}); err != nil || !called {
		t.Fatal("second transaction did not progress after process release")
	}
}

func TestWithExclusiveSubprocessHelper(t *testing.T) {
	if os.Getenv(exclusiveHelperEnvironment) != "1" {
		return
	}
	start := os.NewFile(3, "")
	entered := os.NewFile(4, "")
	release := os.NewFile(5, "")
	if start == nil || entered == nil || release == nil {
		t.Fatal("exclusive helper pipe unavailable")
	}
	defer start.Close()
	defer release.Close()
	_, _ = io.Copy(io.Discard, start)
	scoped := newScopedForTarget(t, os.Getenv("W8RO_LOCALFS_EXCLUSIVE_ROOT"), "state.json")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := scoped.WithExclusive(ctx, 128, func([]byte, bool, func([]byte) error) error {
		if _, err := entered.Write([]byte{'E'}); err != nil {
			return err
		}
		if err := entered.Close(); err != nil {
			return err
		}
		_, err := io.Copy(io.Discard, release)
		return err
	})
	if err != nil {
		t.Fatal("exclusive helper transaction failed")
	}
}

type exclusiveHelperProcess struct {
	command       *exec.Cmd
	startWriter   *os.File
	enteredReader *os.File
	releaseWriter *os.File
	waited        bool
}

func startExclusiveHelper(t *testing.T, root string) *exclusiveHelperProcess {
	t.Helper()
	startReader, startWriter, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	enteredReader, enteredWriter, err := os.Pipe()
	if err != nil {
		startReader.Close()
		startWriter.Close()
		t.Fatal(err)
	}
	releaseReader, releaseWriter, err := os.Pipe()
	if err != nil {
		startReader.Close()
		startWriter.Close()
		enteredReader.Close()
		enteredWriter.Close()
		t.Fatal(err)
	}
	process := &exclusiveHelperProcess{startWriter: startWriter, enteredReader: enteredReader, releaseWriter: releaseWriter}
	process.command = exec.Command(os.Args[0], "-test.run=^TestWithExclusiveSubprocessHelper$")
	process.command.Env = append(os.Environ(), exclusiveHelperEnvironment+"=1", "W8RO_LOCALFS_EXCLUSIVE_ROOT="+root)
	process.command.ExtraFiles = []*os.File{startReader, enteredWriter, releaseReader}
	process.command.Stdout = io.Discard
	process.command.Stderr = io.Discard
	if err := process.command.Start(); err != nil {
		startReader.Close()
		startWriter.Close()
		enteredReader.Close()
		enteredWriter.Close()
		releaseReader.Close()
		releaseWriter.Close()
		t.Fatal(err)
	}
	startReader.Close()
	enteredWriter.Close()
	releaseReader.Close()
	t.Cleanup(func() {
		process.startWriter.Close()
		process.enteredReader.Close()
		process.releaseWriter.Close()
		if !process.waited {
			_ = process.command.Process.Kill()
			_ = process.command.Wait()
		}
	})
	return process
}

func (process *exclusiveHelperProcess) begin(t *testing.T) {
	t.Helper()
	if err := process.startWriter.Close(); err != nil {
		t.Fatal(err)
	}
}

func (process *exclusiveHelperProcess) entered(t *testing.T) byte {
	t.Helper()
	value, err := io.ReadAll(process.enteredReader)
	if err != nil || len(value) != 1 {
		t.Fatal("invalid exclusive helper entry marker")
	}
	return value[0]
}

func (process *exclusiveHelperProcess) release(t *testing.T) {
	t.Helper()
	if err := process.releaseWriter.Close(); err != nil {
		t.Fatal(err)
	}
}

func (process *exclusiveHelperProcess) finish(t *testing.T) {
	t.Helper()
	if err := process.command.Wait(); err != nil {
		t.Fatal("exclusive helper failed")
	}
	process.waited = true
}

func exclusiveTestContext(t *testing.T) (context.Context, context.CancelFunc) {
	t.Helper()
	return context.WithTimeout(context.Background(), 5*time.Second)
}

func prepareExclusiveTarget(t *testing.T, scoped *ScopedEntry, content []byte) {
	t.Helper()
	lease, err := scoped.TryLock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := lease.Replace(context.Background(), content); err != nil {
		_ = lease.Close()
		t.Fatal(err)
	}
	if err := lease.Close(); err != nil {
		t.Fatal(err)
	}
}

func assertZeroBytes(t *testing.T, content []byte) {
	t.Helper()
	if len(content) == 0 {
		t.Fatal("retained buffer was unexpectedly empty")
	}
	for _, value := range content {
		if value != 0 {
			t.Fatal("retained current buffer was not zeroed")
		}
	}
}

type exclusiveDomainError struct {
	code    string
	private string
}

func (err *exclusiveDomainError) Error() string { return err.code }

func TestWithExclusiveRecoveryValidation(t *testing.T) {
	parent := safeScratch(t)
	scoped, root := newTestScope(t, parent)
	callback := func([]byte, bool, bool, func([]byte) error) error { return nil }
	deadline, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var nilScoped *ScopedEntry
	assertCode(t, nilScoped.WithExclusiveRecovery(deadline, 128, callback), CodeInvalidArgument)
	assertCode(t, scoped.WithExclusiveRecovery(nil, 128, callback), CodeInvalidArgument)
	assertCode(t, scoped.WithExclusiveRecovery(context.Background(), 128, callback), CodeInvalidArgument)
	for _, limit := range []int64{-1, 0, math.MaxInt64} {
		assertCode(t, scoped.WithExclusiveRecovery(deadline, limit, callback), CodeInvalidArgument)
	}
	assertCode(t, scoped.WithExclusiveRecovery(deadline, 128, nil), CodeInvalidArgument)

	canceled, cancelCanceled := context.WithTimeout(context.Background(), 5*time.Second)
	cancelCanceled()
	err := scoped.WithExclusiveRecovery(canceled, 128, callback)
	assertCode(t, err, CodeCanceled)
	if !errors.Is(err, context.Canceled) {
		t.Fatal("pre-canceled recovery transaction lost its cause")
	}

	expired, cancelExpired := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelExpired()
	err = scoped.WithExclusiveRecovery(expired, 128, callback)
	assertCode(t, err, CodeCanceled)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("expired recovery transaction lost its deadline cause")
	}
	if _, statErr := os.Lstat(root); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatal("invalid or canceled recovery transaction mutated the filesystem")
	}
}

func TestWithExclusiveRecoveryLifecycle(t *testing.T) {
	t.Run("normal read and replace", func(t *testing.T) {
		parent := safeScratch(t)
		scoped, root := newTestScope(t, parent)
		prepareExclusiveTarget(t, scoped, []byte("old-data"))
		ctx, cancel := exclusiveTestContext(t)
		defer cancel()
		called := false
		err := scoped.WithExclusiveRecovery(ctx, 128, func(current []byte, exists bool, oversize bool, replace func([]byte) error) error {
			called = true
			if !exists || oversize || !bytes.Equal(current, []byte("old-data")) {
				t.Fatal("callback did not receive expected normal target state")
			}
			return replace([]byte("new-data"))
		})
		if err != nil || !called {
			t.Fatal("normal recovery transaction failed")
		}
		assertCanonicalTarget(t, root, "new-data")
	})

	t.Run("corrupt content caller validation and replace", func(t *testing.T) {
		parent := safeScratch(t)
		scoped, root := newTestScope(t, parent)
		prepareExclusiveTarget(t, scoped, []byte("corrupt-catalog-json"))
		ctx, cancel := exclusiveTestContext(t)
		defer cancel()
		called := false
		err := scoped.WithExclusiveRecovery(ctx, 128, func(current []byte, exists bool, oversize bool, replace func([]byte) error) error {
			called = true
			if !exists || oversize || !bytes.Equal(current, []byte("corrupt-catalog-json")) {
				t.Fatal("callback did not receive current target for caller validation")
			}
			return replace([]byte("validated-discovery-catalog"))
		})
		if err != nil || !called {
			t.Fatal("corrupt content recovery failed")
		}
		assertCanonicalTarget(t, root, "validated-discovery-catalog")
	})

	t.Run("real oversize target callback access and recovery", func(t *testing.T) {
		parent := safeScratch(t)
		scoped, root := newTestScope(t, parent)
		oversizeData := bytes.Repeat([]byte("X"), 256)
		prepareExclusiveTarget(t, scoped, oversizeData)
		ctx, cancel := exclusiveTestContext(t)
		defer cancel()

		standardCalled := false
		stdErr := scoped.WithExclusive(ctx, 128, func([]byte, bool, func([]byte) error) error {
			standardCalled = true
			return nil
		})
		assertCode(t, stdErr, CodeTooLarge)
		if standardCalled {
			t.Fatal("standard WithExclusive unexpectedly invoked callback on oversize target")
		}

		recoveryCalled := false
		recErr := scoped.WithExclusiveRecovery(ctx, 128, func(current []byte, exists bool, oversize bool, replace func([]byte) error) error {
			recoveryCalled = true
			if !exists || !oversize || current != nil {
				t.Fatal("recovery callback did not receive expected oversize state")
			}
			return replace([]byte("recovered-discovery-catalog"))
		})
		if recErr != nil || !recoveryCalled {
			t.Fatal("oversize recovery transaction failed")
		}
		assertCanonicalTarget(t, root, "recovered-discovery-catalog")
	})

	t.Run("unvalidated discovery no-op preserves oversize file", func(t *testing.T) {
		parent := safeScratch(t)
		scoped, root := newTestScope(t, parent)
		oversizeData := bytes.Repeat([]byte("Y"), 256)
		prepareExclusiveTarget(t, scoped, oversizeData)
		before := secureTreeSnapshot(t, root)
		ctx, cancel := exclusiveTestContext(t)
		defer cancel()

		called := false
		err := scoped.WithExclusiveRecovery(ctx, 128, func(current []byte, exists bool, oversize bool, _ func([]byte) error) error {
			called = true
			if !exists || !oversize || current != nil {
				t.Fatal("recovery callback did not receive oversize state")
			}
			return nil
		})
		assertCode(t, err, CodeTooLarge)
		if !called || !sameSecureTreeSnapshot(before, secureTreeSnapshot(t, root)) {
			t.Fatal("unvalidated recovery mutated filesystem or failed to return CodeTooLarge")
		}
		assertCanonicalTarget(t, root, string(oversizeData))
	})

	t.Run("unsafe temporary blocks callback", func(t *testing.T) {
		parent := safeScratch(t)
		scoped, root := newTestScope(t, parent)
		prepareExclusiveTarget(t, scoped, []byte("current"))
		unsafe := filepath.Join(root, ".state.json.tmp-00000000000000000000000000000099")
		mustWrite(t, unsafe, 0o644, []byte("unsafe"))
		before := secureTreeSnapshot(t, root)
		ctx, cancel := exclusiveTestContext(t)
		defer cancel()
		called := false
		err := scoped.WithExclusiveRecovery(ctx, 128, func([]byte, bool, bool, func([]byte) error) error {
			called = true
			return nil
		})
		assertCode(t, err, CodeTemporaryUnsafe)
		if called || !sameSecureTreeSnapshot(before, secureTreeSnapshot(t, root)) {
			t.Fatal("unsafe temporary reached recovery callback or was mutated")
		}
	})

	t.Run("corrupt readable target unreplaced callback preserves content without mutation", func(t *testing.T) {
		parent := safeScratch(t)
		scoped, root := newTestScope(t, parent)
		prepareExclusiveTarget(t, scoped, []byte("corrupt-catalog-json"))
		before := secureTreeSnapshot(t, root)
		ctx, cancel := exclusiveTestContext(t)
		defer cancel()

		called := false
		customErr := errors.New("caller rejected corrupt catalog without replacement")
		err := scoped.WithExclusiveRecovery(ctx, 128, func(current []byte, exists bool, oversize bool, _ func([]byte) error) error {
			called = true
			if !exists || oversize || !bytes.Equal(current, []byte("corrupt-catalog-json")) {
				t.Fatal("callback did not receive corrupt readable target state")
			}
			return customErr
		})

		if !errors.Is(err, customErr) {
			t.Fatalf("expected caller error %v, got %v", customErr, err)
		}
		if !called || !sameSecureTreeSnapshot(before, secureTreeSnapshot(t, root)) {
			t.Fatal("corrupt unreplaced recovery transaction mutated filesystem")
		}
		assertCanonicalTarget(t, root, "corrupt-catalog-json")
	})
}

func TestWithExclusiveRecoveryRevalidationRace(t *testing.T) {
	t.Run("target unlinked and replaced with symlink during callback", func(t *testing.T) {
		parent := safeScratch(t)
		scoped, root := newTestScope(t, parent)
		prepareExclusiveTarget(t, scoped, []byte("initial-target"))
		targetPath := filepath.Join(root, "state.json")
		outsidePath := filepath.Join(parent, "outside-victim.txt")
		mustWrite(t, outsidePath, 0o600, []byte("victim-original"))

		ctx, cancel := exclusiveTestContext(t)
		defer cancel()
		err := scoped.WithExclusiveRecovery(ctx, 128, func(_ []byte, _ bool, _ bool, replace func([]byte) error) error {
			if err := os.Remove(targetPath); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outsidePath, targetPath); err != nil {
				t.Fatal(err)
			}
			return replace([]byte("malicious-replacement"))
		})

		assertCode(t, err, CodeTargetUnsafe)
		victimContent, readErr := os.ReadFile(outsidePath)
		if readErr != nil || !bytes.Equal(victimContent, []byte("victim-original")) {
			t.Fatal("unsafe target replacement mutated symlink target")
		}
	})

	t.Run("lock file replaced with symlink during callback causes race rejection", func(t *testing.T) {
		parent := safeScratch(t)
		scoped, root := newTestScope(t, parent)
		prepareExclusiveTarget(t, scoped, []byte("initial-target"))
		lockPath := filepath.Join(root, "mutation.lock")
		outsidePath := filepath.Join(parent, "lock-victim.txt")
		mustWrite(t, outsidePath, 0o600, []byte("lock-victim"))

		ctx, cancel := exclusiveTestContext(t)
		defer cancel()
		err := scoped.WithExclusiveRecovery(ctx, 128, func(_ []byte, _ bool, _ bool, replace func([]byte) error) error {
			if err := os.Remove(lockPath); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outsidePath, lockPath); err != nil {
				t.Fatal(err)
			}
			return replace([]byte("replacement-payload"))
		})

		if errorCode(err) != CodeLockUnsafe && errorCode(err) != CodeRaced {
			t.Fatalf("expected CodeLockUnsafe or CodeRaced, got %v", err)
		}
		assertCanonicalTarget(t, root, "initial-target")
	})

	t.Run("target replaced with directory during callback causes race rejection", func(t *testing.T) {
		parent := safeScratch(t)
		scoped, root := newTestScope(t, parent)
		prepareExclusiveTarget(t, scoped, []byte("initial-target"))
		targetPath := filepath.Join(root, "state.json")

		ctx, cancel := exclusiveTestContext(t)
		defer cancel()
		err := scoped.WithExclusiveRecovery(ctx, 128, func(_ []byte, _ bool, _ bool, replace func([]byte) error) error {
			if err := os.Remove(targetPath); err != nil {
				t.Fatal(err)
			}
			mustMkdir(t, targetPath, 0o755)
			return replace([]byte("replacement-payload"))
		})

		assertCode(t, err, CodeTargetUnsafe)
	})

	t.Run("target replaced with another safe 0600 regular file during callback causes CodeRaced", func(t *testing.T) {
		parent := safeScratch(t)
		scoped, root := newTestScope(t, parent)
		prepareExclusiveTarget(t, scoped, []byte("initial-target"))
		targetPath := filepath.Join(root, "state.json")

		ctx, cancel := exclusiveTestContext(t)
		defer cancel()
		err := scoped.WithExclusiveRecovery(ctx, 128, func(_ []byte, _ bool, _ bool, replace func([]byte) error) error {
			swapPath := targetPath + ".swap"
			mustWrite(t, swapPath, 0o600, []byte("new-safe-file"))
			if err := os.Rename(swapPath, targetPath); err != nil {
				t.Fatal(err)
			}
			return replace([]byte("should-not-overwrite"))
		})

		assertCode(t, err, CodeRaced)
		assertCanonicalTarget(t, root, "new-safe-file")
	})

	t.Run("absent target created with safe 0600 regular file during callback causes CodeRaced", func(t *testing.T) {
		parent := safeScratch(t)
		scoped, root := newTestScope(t, parent)
		targetPath := filepath.Join(root, "state.json")

		ctx, cancel := exclusiveTestContext(t)
		defer cancel()
		err := scoped.WithExclusiveRecovery(ctx, 128, func(_ []byte, exists bool, _ bool, replace func([]byte) error) error {
			if exists {
				t.Fatal("expected non-existent target")
			}
			mustWrite(t, targetPath, 0o600, []byte("created-during-callback"))
			return replace([]byte("should-not-overwrite"))
		})

		assertCode(t, err, CodeRaced)
		assertCanonicalTarget(t, root, "created-during-callback")
	})

	t.Run("read-to-precondition race seam causes CodeRaced on safe target swap during normal recovery", func(t *testing.T) {
		parent := safeScratch(t)
		scoped, root := newTestScope(t, parent)
		prepareExclusiveTarget(t, scoped, []byte("initial-target"))
		targetPath := filepath.Join(root, "state.json")

		scoped.onAfterRecoveryRead = func() {
			swapPath := targetPath + ".swap"
			mustWrite(t, swapPath, 0o600, []byte("seam-swapped-safe-file"))
			if err := os.Rename(swapPath, targetPath); err != nil {
				t.Fatal(err)
			}
		}

		ctx, cancel := exclusiveTestContext(t)
		defer cancel()
		err := scoped.WithExclusiveRecovery(ctx, 128, func(current []byte, exists bool, oversize bool, replace func([]byte) error) error {
			if !exists || oversize || !bytes.Equal(current, []byte("initial-target")) {
				t.Fatal("callback did not receive initial read state")
			}
			return replace([]byte("should-not-overwrite"))
		})

		assertCode(t, err, CodeRaced)
		assertCanonicalTarget(t, root, "seam-swapped-safe-file")
	})

	t.Run("read-to-precondition race seam causes CodeRaced on safe target swap during oversize recovery", func(t *testing.T) {
		parent := safeScratch(t)
		scoped, root := newTestScope(t, parent)
		oversizeData := bytes.Repeat([]byte("Z"), 256)
		prepareExclusiveTarget(t, scoped, oversizeData)
		targetPath := filepath.Join(root, "state.json")

		scoped.onAfterRecoveryRead = func() {
			swapPath := targetPath + ".swap"
			mustWrite(t, swapPath, 0o600, []byte("seam-swapped-safe-file"))
			if err := os.Rename(swapPath, targetPath); err != nil {
				t.Fatal(err)
			}
		}

		ctx, cancel := exclusiveTestContext(t)
		defer cancel()
		err := scoped.WithExclusiveRecovery(ctx, 128, func(current []byte, exists bool, oversize bool, replace func([]byte) error) error {
			if !exists || !oversize || current != nil {
				t.Fatal("callback did not receive expected oversize state")
			}
			return replace([]byte("should-not-overwrite"))
		})

		assertCode(t, err, CodeRaced)
		assertCanonicalTarget(t, root, "seam-swapped-safe-file")
	})
}

func TestWithExclusiveAndRecoveryUnifiedLeaseCloseAndHookParity(t *testing.T) {
	t.Run("WithExclusive lease close error after replace returns CodeDurability preserving cause", func(t *testing.T) {
		parent := safeScratch(t)
		scoped, root := newTestScope(t, parent)
		closeErr := errors.New("SENTINEL_EXCLUSIVE_CLOSE_AFTER_REPLACE")
		scoped.operations.closeLease = func(lease *LockLease) error {
			_ = lease.Close()
			return closeErr
		}

		ctx, cancel := exclusiveTestContext(t)
		defer cancel()
		err := scoped.WithExclusive(ctx, 128, func(_ []byte, _ bool, replace func([]byte) error) error {
			return replace([]byte("committed-state"))
		})
		assertCode(t, err, CodeDurability)
		if !errors.Is(err, closeErr) || strings.Contains(err.Error(), "SENTINEL_") {
			t.Fatalf("close after replace lost or exposed cause: %v", err)
		}
		assertCanonicalTarget(t, root, "committed-state")
	})

	t.Run("WithExclusive lease close error without replace preserves close error without CodeDurability", func(t *testing.T) {
		parent := safeScratch(t)
		scoped, _ := newTestScope(t, parent)
		closeErr := errors.New("SENTINEL_EXCLUSIVE_CLOSE_NOOP")
		scoped.operations.closeLease = func(lease *LockLease) error {
			_ = lease.Close()
			return closeErr
		}

		ctx, cancel := exclusiveTestContext(t)
		defer cancel()
		err := scoped.WithExclusive(ctx, 128, func(_ []byte, _ bool, _ func([]byte) error) error {
			return nil
		})
		if !errors.Is(err, closeErr) || errorCode(err) == CodeDurability {
			t.Fatalf("expected non-durability closeErr, got %v", err)
		}
	})

	t.Run("WithExclusiveRecovery lease close error after replace returns CodeDurability preserving cause", func(t *testing.T) {
		parent := safeScratch(t)
		scoped, root := newTestScope(t, parent)
		closeErr := errors.New("SENTINEL_RECOVERY_CLOSE_AFTER_REPLACE")
		scoped.operations.closeLease = func(lease *LockLease) error {
			_ = lease.Close()
			return closeErr
		}

		ctx, cancel := exclusiveTestContext(t)
		defer cancel()
		err := scoped.WithExclusiveRecovery(ctx, 128, func(_ []byte, _ bool, _ bool, replace func([]byte) error) error {
			return replace([]byte("recovered-state"))
		})
		assertCode(t, err, CodeDurability)
		if !errors.Is(err, closeErr) || strings.Contains(err.Error(), "SENTINEL_") {
			t.Fatalf("recovery close after replace lost or exposed cause: %v", err)
		}
		assertCanonicalTarget(t, root, "recovered-state")
	})

	t.Run("WithExclusiveRecovery lease close error without replace preserves close error without CodeDurability", func(t *testing.T) {
		parent := safeScratch(t)
		scoped, _ := newTestScope(t, parent)
		closeErr := errors.New("SENTINEL_RECOVERY_CLOSE_NOOP")
		scoped.operations.closeLease = func(lease *LockLease) error {
			_ = lease.Close()
			return closeErr
		}

		ctx, cancel := exclusiveTestContext(t)
		defer cancel()
		err := scoped.WithExclusiveRecovery(ctx, 128, func(_ []byte, _ bool, _ bool, _ func([]byte) error) error {
			return nil
		})
		if !errors.Is(err, closeErr) || errorCode(err) == CodeDurability {
			t.Fatalf("expected non-durability closeErr, got %v", err)
		}
	})

	t.Run("read hooks and oversize behavior remain isolated between WithExclusive and WithExclusiveRecovery", func(t *testing.T) {
		parent := safeScratch(t)
		scoped, _ := newTestScope(t, parent)
		prepareExclusiveTarget(t, scoped, bytes.Repeat([]byte("A"), 256))

		exclusiveHookCalls := 0
		recoveryHookCalls := 0
		scoped.onAfterExclusiveRead = func() { exclusiveHookCalls++ }
		scoped.onAfterRecoveryRead = func() { recoveryHookCalls++ }

		ctx, cancel := exclusiveTestContext(t)
		defer cancel()

		exclusiveCallbackCalled := false
		err := scoped.WithExclusive(ctx, 128, func(_ []byte, _ bool, _ func([]byte) error) error {
			exclusiveCallbackCalled = true
			return nil
		})
		assertCode(t, err, CodeTooLarge)
		if exclusiveCallbackCalled || exclusiveHookCalls != 0 || recoveryHookCalls != 0 {
			t.Fatalf("oversize WithExclusive invoked callback/hooks: cb=%v ex=%d rec=%d",
				exclusiveCallbackCalled, exclusiveHookCalls, recoveryHookCalls)
		}

		recoveryCallbackCalled := false
		err = scoped.WithExclusiveRecovery(ctx, 128, func(current []byte, exists bool, oversize bool, _ func([]byte) error) error {
			recoveryCallbackCalled = true
			if current != nil || !exists || !oversize {
				t.Fatalf("unexpected recovery args: current=%d exists=%v oversize=%v", len(current), exists, oversize)
			}
			return nil
		})
		assertCode(t, err, CodeTooLarge)
		if !recoveryCallbackCalled || exclusiveHookCalls != 0 || recoveryHookCalls != 1 {
			t.Fatalf("oversize WithExclusiveRecovery hook mismatch: cb=%v ex=%d rec=%d",
				recoveryCallbackCalled, exclusiveHookCalls, recoveryHookCalls)
		}

		prepareExclusiveTarget(t, scoped, []byte("small"))
		err = scoped.WithExclusive(ctx, 128, func(_ []byte, _ bool, _ func([]byte) error) error {
			return nil
		})
		if err != nil || exclusiveHookCalls != 1 || recoveryHookCalls != 1 {
			t.Fatalf("normal WithExclusive hook mismatch: err=%v ex=%d rec=%d",
				err, exclusiveHookCalls, recoveryHookCalls)
		}
	})
}
