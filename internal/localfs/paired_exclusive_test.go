package localfs

import (
	"bytes"
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newTestPairScopes(t *testing.T, parent string) (*ScopedEntry, *ScopedEntry, string) {
	t.Helper()
	root := filepath.Join(parent, "root")
	primaryTarget, err := NewEntryName("catalog.json")
	if err != nil {
		t.Fatal(err)
	}
	secondaryTarget, err := NewEntryName("catalog-provenance.json")
	if err != nil {
		t.Fatal(err)
	}
	lockName, err := NewEntryName("mutation.lock")
	if err != nil {
		t.Fatal(err)
	}
	primary, err := NewScopedEntry(root, primaryTarget, lockName)
	if err != nil {
		t.Fatal(err)
	}
	secondary, err := NewScopedEntry(root, secondaryTarget, lockName)
	if err != nil {
		t.Fatal(err)
	}
	return primary, secondary, root
}

func assertTargetFileContent(t *testing.T, root, name, want string) {
	t.Helper()
	path := filepath.Join(root, name)
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("lstat %s: %v", name, err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		t.Fatalf("unexpected mode for %s: %v", name, info.Mode())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	if string(data) != want {
		t.Fatalf("%s content = %q, want %q", name, string(data), want)
	}
}

func TestWithExclusiveRecoveryPairValidation(t *testing.T) {
	parent := safeScratch(t)
	primary, secondary, root := newTestPairScopes(t, parent)
	noop := func([]byte, bool, bool, func([]byte) error) error { return nil }
	deadline, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var nilScoped *ScopedEntry
	assertCode(t, nilScoped.WithExclusiveRecoveryPair(deadline, secondary, 128, 128, noop, noop), CodeInvalidArgument)
	assertCode(t, primary.WithExclusiveRecoveryPair(deadline, nil, 128, 128, noop, noop), CodeInvalidArgument)
	assertCode(t, primary.WithExclusiveRecoveryPair(nil, secondary, 128, 128, noop, noop), CodeInvalidArgument)
	assertCode(t, primary.WithExclusiveRecoveryPair(context.Background(), secondary, 128, 128, noop, noop), CodeInvalidArgument)
	for _, limit := range []int64{-1, 0, math.MaxInt64} {
		assertCode(t, primary.WithExclusiveRecoveryPair(deadline, secondary, limit, 128, noop, noop), CodeInvalidArgument)
		assertCode(t, primary.WithExclusiveRecoveryPair(deadline, secondary, 128, limit, noop, noop), CodeInvalidArgument)
	}
	assertCode(t, primary.WithExclusiveRecoveryPair(deadline, secondary, 128, 128, nil, noop), CodeInvalidArgument)
	assertCode(t, primary.WithExclusiveRecoveryPair(deadline, secondary, 128, 128, noop, nil), CodeInvalidArgument)

	// Same target name is rejected.
	sameTarget, err := NewScopedEntry(root, primary.target, primary.lock)
	if err != nil {
		t.Fatal(err)
	}
	assertCode(t, primary.WithExclusiveRecoveryPair(deadline, sameTarget, 128, 128, noop, noop), CodeInvalidArgument)
	assertCode(t, primary.WithExclusiveRecoveryPair(deadline, primary, 128, 128, noop, noop), CodeInvalidArgument)

	// Different root name is rejected.
	differentRoot, err := NewScopedEntry(filepath.Join(parent, "other-root"), secondary.target, primary.lock)
	if err != nil {
		t.Fatal(err)
	}
	assertCode(t, primary.WithExclusiveRecoveryPair(deadline, differentRoot, 128, 128, noop, noop), CodeInvalidArgument)

	// Different parent path with identical root leaf name is rejected.
	otherParent := filepath.Join(parent, "nested")
	differentParent, err := NewScopedEntry(filepath.Join(otherParent, "root"), secondary.target, primary.lock)
	if err != nil {
		t.Fatal(err)
	}
	assertCode(t, primary.WithExclusiveRecoveryPair(deadline, differentParent, 128, 128, noop, noop), CodeInvalidArgument)

	// Different lock name is rejected.
	otherLock, err := NewEntryName("other.lock")
	if err != nil {
		t.Fatal(err)
	}
	differentLock, err := NewScopedEntry(root, secondary.target, otherLock)
	if err != nil {
		t.Fatal(err)
	}
	assertCode(t, primary.WithExclusiveRecoveryPair(deadline, differentLock, 128, 128, noop, noop), CodeInvalidArgument)

	// Existing-only / custom admission scopes are rejected.
	admit := func(_, _ int) error { return nil }
	existingPrimary, err := NewExistingScopedEntry(root, primary.target, primary.lock, admit)
	if err != nil {
		t.Fatal(err)
	}
	existingSecondary, err := NewExistingScopedEntry(root, secondary.target, secondary.lock, admit)
	if err != nil {
		t.Fatal(err)
	}
	assertCode(t, primary.WithExclusiveRecoveryPair(deadline, existingSecondary, 128, 128, noop, noop), CodeInvalidArgument)
	assertCode(t, existingPrimary.WithExclusiveRecoveryPair(deadline, secondary, 128, 128, noop, noop), CodeInvalidArgument)
	assertCode(t, existingPrimary.WithExclusiveRecoveryPair(deadline, existingSecondary, 128, 128, noop, noop), CodeInvalidArgument)

	// Zero-value ScopedEntry is rejected.
	assertCode(t, (&ScopedEntry{}).WithExclusiveRecoveryPair(deadline, &ScopedEntry{}, 128, 128, noop, noop), CodeInvalidArgument)

	// Case-insensitive target/lock and cross-temporary-pattern collisions are rejected.
	for _, tc := range []struct {
		name            string
		primaryTarget   string
		secondaryTarget string
		lockName        string
	}{
		{
			name:            "case-folded target collision",
			primaryTarget:   "catalog.json",
			secondaryTarget: "CATALOG.JSON",
			lockName:        "mutation.lock",
		},
		{
			name:            "case-folded primary target and lock collision",
			primaryTarget:   "MUTATION.LOCK",
			secondaryTarget: "catalog-provenance.json",
			lockName:        "mutation.lock",
		},
		{
			name:            "case-folded secondary target and lock collision",
			primaryTarget:   "catalog.json",
			secondaryTarget: "MUTATION.LOCK",
			lockName:        "mutation.lock",
		},
		{
			name:            "secondary target matches primary temp pattern",
			primaryTarget:   "catalog.json",
			secondaryTarget: ".catalog.json.tmp-00000000000000000000000000000001",
			lockName:        "mutation.lock",
		},
		{
			name:            "secondary target case-folded matches primary temp pattern",
			primaryTarget:   "catalog.json",
			secondaryTarget: ".CATALOG.JSON.TMP-abcd",
			lockName:        "mutation.lock",
		},
		{
			name:            "primary target matches secondary temp pattern",
			primaryTarget:   ".catalog-provenance.json.tmp-00000000000000000000000000000002",
			secondaryTarget: "catalog-provenance.json",
			lockName:        "mutation.lock",
		},
		{
			name:            "lock matches primary temp pattern",
			primaryTarget:   "catalog.json",
			secondaryTarget: "catalog-provenance.json",
			lockName:        ".catalog.json.tmp-lock",
		},
		{
			name:            "lock matches secondary temp pattern",
			primaryTarget:   "catalog.json",
			secondaryTarget: "catalog-provenance.json",
			lockName:        ".CATALOG-PROVENANCE.JSON.TMP-lock",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pName, err := NewEntryName(tc.primaryTarget)
			if err != nil {
				t.Fatal(err)
			}
			sName, err := NewEntryName(tc.secondaryTarget)
			if err != nil {
				t.Fatal(err)
			}
			lName, err := NewEntryName(tc.lockName)
			if err != nil {
				t.Fatal(err)
			}
			pScope, err := NewScopedEntry(root, pName, lName)
			if err != nil {
				t.Fatal(err)
			}
			sScope, err := NewScopedEntry(root, sName, lName)
			if err != nil {
				t.Fatal(err)
			}
			assertCode(t, pScope.WithExclusiveRecoveryPair(deadline, sScope, 128, 128, noop, noop), CodeInvalidArgument)
		})
	}

	// Pre-canceled and expired contexts fail closed without mutating the filesystem.
	canceled, cancelCanceled := context.WithTimeout(context.Background(), 5*time.Second)
	cancelCanceled()
	err = primary.WithExclusiveRecoveryPair(canceled, secondary, 128, 128, noop, noop)
	assertCode(t, err, CodeCanceled)
	if !errors.Is(err, context.Canceled) {
		t.Fatal("pre-canceled paired transaction lost its cause")
	}

	expired, cancelExpired := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelExpired()
	err = primary.WithExclusiveRecoveryPair(expired, secondary, 128, 128, noop, noop)
	assertCode(t, err, CodeCanceled)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("expired paired transaction lost its deadline cause")
	}

	if _, statErr := os.Lstat(root); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatal("invalid or canceled paired transaction mutated the filesystem")
	}
}

func TestWithExclusiveRecoveryPairSingleLockContinuityAndIsolation(t *testing.T) {
	parent := safeScratch(t)
	primary, secondary, root := newTestPairScopes(t, parent)
	prepareExclusiveTarget(t, primary, []byte("primary-v1"))
	prepareExclusiveTarget(t, secondary, []byte("secondary-v1"))

	primaryOrphan := filepath.Join(root, ".catalog.json.tmp-00000000000000000000000000000001")
	secondaryOrphan := filepath.Join(root, ".catalog-provenance.json.tmp-00000000000000000000000000000002")
	mustWrite(t, primaryOrphan, 0o600, []byte("orphan-primary"))
	mustWrite(t, secondaryOrphan, 0o600, []byte("orphan-secondary"))

	var events []string
	var leakedPrimaryReplace func([]byte) error
	var leakedSecondaryReplace func([]byte) error

	secondary.onAfterRecoveryRead = func() {
		events = append(events, "between-phases")
		contendedPrimary, err := primary.TryLock(context.Background())
		assertCode(t, err, CodeLockBusy)
		if contendedPrimary != nil {
			t.Fatal("primary lock was released before phase two")
		}
		contendedSecondary, err := secondary.TryLock(context.Background())
		assertCode(t, err, CodeLockBusy)
		if contendedSecondary != nil {
			t.Fatal("secondary lock was released before phase two")
		}
	}

	ctx, cancel := exclusiveTestContext(t)
	defer cancel()
	err := primary.WithExclusiveRecoveryPair(
		ctx,
		secondary,
		128,
		128,
		func(current []byte, exists bool, oversize bool, replace func([]byte) error) error {
			events = append(events, "phase1")
			leakedPrimaryReplace = replace
			if !exists || oversize || !bytes.Equal(current, []byte("primary-v1")) {
				t.Fatalf("unexpected phase1 state: exists=%v oversize=%v current=%q", exists, oversize, string(current))
			}
			if _, statErr := os.Lstat(primaryOrphan); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatal("primary orphan temporary survived cleanup")
			}
			if _, statErr := os.Lstat(secondaryOrphan); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatal("secondary orphan temporary survived cleanup")
			}
			if lease, lockErr := secondary.TryLock(context.Background()); errorCode(lockErr) != CodeLockBusy || lease != nil {
				t.Fatalf("expected CodeLockBusy during phase1, got %v", lockErr)
			}
			if err := replace([]byte("primary-v2")); err != nil {
				return err
			}
			assertCode(t, replace([]byte("primary-v3")), CodeInvalidArgument)
			return nil
		},
		func(current []byte, exists bool, oversize bool, replace func([]byte) error) error {
			events = append(events, "phase2")
			leakedSecondaryReplace = replace
			if !exists || oversize || !bytes.Equal(current, []byte("secondary-v1")) {
				t.Fatalf("unexpected phase2 state: exists=%v oversize=%v current=%q", exists, oversize, string(current))
			}
			if lease, lockErr := primary.TryLock(context.Background()); errorCode(lockErr) != CodeLockBusy || lease != nil {
				t.Fatalf("expected CodeLockBusy during phase2, got %v", lockErr)
			}
			// Phase 1 replacement is already visible on disk for revalidation.
			primaryBytes, primaryExists, readErr := primary.Read(ctx, 128)
			if readErr != nil || !primaryExists || !bytes.Equal(primaryBytes, []byte("primary-v2")) {
				t.Fatalf("primary read during phase2 = (%q, %v, %v)", string(primaryBytes), primaryExists, readErr)
			}
			if err := replace([]byte("secondary-v2")); err != nil {
				return err
			}
			assertCode(t, replace([]byte("secondary-v3")), CodeInvalidArgument)
			return nil
		},
	)
	if err != nil {
		t.Fatalf("WithExclusiveRecoveryPair failed: %v", err)
	}

	wantOrder := []string{"phase1", "between-phases", "phase2"}
	if strings.Join(events, ",") != strings.Join(wantOrder, ",") {
		t.Fatalf("event order = %v, want %v", events, wantOrder)
	}
	assertCode(t, leakedPrimaryReplace([]byte("late-1")), CodeInvalidArgument)
	assertCode(t, leakedSecondaryReplace([]byte("late-2")), CodeInvalidArgument)

	assertTargetFileContent(t, root, "catalog.json", "primary-v2")
	assertTargetFileContent(t, root, "catalog-provenance.json", "secondary-v2")
	assertNoTemporaryNames(t, root)

	// Lock is cleanly released after the paired transaction returns.
	lease, err := primary.TryLock(context.Background())
	if err != nil {
		t.Fatalf("expected lock to be released after paired transaction, got %v", err)
	}
	if err := lease.Close(); err != nil {
		t.Fatalf("lease close failed: %v", err)
	}
}

func TestWithExclusiveRecoveryPairPreFirstWriteZeroMutation(t *testing.T) {
	cases := []struct {
		name     string
		setup    func(t *testing.T, root string)
		wantCode Code
	}{
		{
			name: "unsafe secondary orphan temp mode",
			setup: func(t *testing.T, root string) {
				mustWrite(t, filepath.Join(root, ".catalog-provenance.json.tmp-000000000000000000000000000000aa"), 0o644, []byte("bad"))
			},
			wantCode: CodeTemporaryUnsafe,
		},
		{
			name: "unsafe secondary orphan temp symlink",
			setup: func(t *testing.T, root string) {
				target := filepath.Join(root, "decoy")
				mustWrite(t, target, 0o600, []byte("decoy"))
				if err := os.Symlink(target, filepath.Join(root, ".catalog-provenance.json.tmp-000000000000000000000000000000bb")); err != nil {
					t.Fatal(err)
				}
			},
			wantCode: CodeTemporaryUnsafe,
		},
		{
			name: "unsafe secondary target mode",
			setup: func(t *testing.T, root string) {
				mustWrite(t, filepath.Join(root, "catalog-provenance.json"), 0o644, []byte("world"))
			},
			wantCode: CodeTargetUnsafe,
		},
		{
			name: "unsafe secondary target symlink",
			setup: func(t *testing.T, root string) {
				decoy := filepath.Join(root, "decoy")
				mustWrite(t, decoy, 0o600, []byte("decoy"))
				if err := os.Symlink(decoy, filepath.Join(root, "catalog-provenance.json")); err != nil {
					t.Fatal(err)
				}
			},
			wantCode: CodeTargetUnsafe,
		},
		{
			name: "unsafe secondary target directory",
			setup: func(t *testing.T, root string) {
				if err := os.Mkdir(filepath.Join(root, "catalog-provenance.json"), 0o700); err != nil {
					t.Fatal(err)
				}
			},
			wantCode: CodeTargetUnsafe,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			parent := safeScratch(t)
			primary, secondary, root := newTestPairScopes(t, parent)
			prepareExclusiveTarget(t, primary, []byte("primary-original"))
			primaryOrphan := filepath.Join(root, ".catalog.json.tmp-00000000000000000000000000000009")
			mustWrite(t, primaryOrphan, 0o600, []byte("keep-before-reject"))
			tc.setup(t, root)

			phase1Called := false
			phase2Called := false
			ctx, cancel := exclusiveTestContext(t)
			defer cancel()
			err := primary.WithExclusiveRecoveryPair(
				ctx,
				secondary,
				128,
				128,
				func(_ []byte, _ bool, _ bool, replace func([]byte) error) error {
					phase1Called = true
					return replace([]byte("primary-mutated"))
				},
				func(_ []byte, _ bool, _ bool, replace func([]byte) error) error {
					phase2Called = true
					return replace([]byte("secondary-mutated"))
				},
			)
			assertCode(t, err, tc.wantCode)
			if phase1Called || phase2Called {
				t.Fatalf("callbacks ran despite unsafe secondary precheck: phase1=%v phase2=%v", phase1Called, phase2Called)
			}
			assertTargetFileContent(t, root, "catalog.json", "primary-original")
			if _, statErr := os.Lstat(primaryOrphan); statErr != nil {
				t.Fatalf("precheck failure unexpectedly unlinked primary orphan temp: %v", statErr)
			}
		})
	}
}

func TestWithExclusiveRecoveryPairOversizeRecovery(t *testing.T) {
	parent := safeScratch(t)
	primary, secondary, root := newTestPairScopes(t, parent)
	prepareExclusiveTarget(t, primary, bytes.Repeat([]byte("a"), 64))
	prepareExclusiveTarget(t, secondary, bytes.Repeat([]byte("b"), 64))

	ctx, cancel := exclusiveTestContext(t)
	defer cancel()
	err := primary.WithExclusiveRecoveryPair(
		ctx,
		secondary,
		16,
		16,
		func(current []byte, exists bool, oversize bool, replace func([]byte) error) error {
			if !exists || !oversize || current != nil {
				t.Fatalf("phase1 oversize state = (exists=%v, oversize=%v, len=%d)", exists, oversize, len(current))
			}
			return replace([]byte("small-primary"))
		},
		func(current []byte, exists bool, oversize bool, replace func([]byte) error) error {
			if !exists || !oversize || current != nil {
				t.Fatalf("phase2 oversize state = (exists=%v, oversize=%v, len=%d)", exists, oversize, len(current))
			}
			return replace([]byte("small-secondary"))
		},
	)
	if err != nil {
		t.Fatalf("oversize paired recovery failed: %v", err)
	}
	assertTargetFileContent(t, root, "catalog.json", "small-primary")
	assertTargetFileContent(t, root, "catalog-provenance.json", "small-secondary")
}

func TestWithExclusiveRecoveryPairFailureAndDurabilitySemantics(t *testing.T) {
	t.Run("phase1 precommit failure skips phase2 without mutating targets", func(t *testing.T) {
		parent := safeScratch(t)
		primary, secondary, root := newTestPairScopes(t, parent)
		prepareExclusiveTarget(t, primary, []byte("primary-before"))
		prepareExclusiveTarget(t, secondary, []byte("secondary-before"))

		injected := errors.New("SENTINEL_PHASE1_RENAME_ERROR")
		primary.operations.rename = func(int, string, int, string) error { return injected }

		phase2Called := false
		ctx, cancel := exclusiveTestContext(t)
		defer cancel()
		err := primary.WithExclusiveRecoveryPair(
			ctx,
			secondary,
			128,
			128,
			func(_ []byte, _ bool, _ bool, replace func([]byte) error) error {
				return replace([]byte("primary-after"))
			},
			func(_ []byte, _ bool, _ bool, replace func([]byte) error) error {
				phase2Called = true
				return replace([]byte("secondary-after"))
			},
		)
		assertCode(t, err, CodeIOUnavailable)
		if !errors.Is(err, injected) || strings.Contains(err.Error(), "SENTINEL_") {
			t.Fatalf("unexpected error chain/message: %v", err)
		}
		if phase2Called {
			t.Fatal("phase2 ran after phase1 precommit failure")
		}
		assertTargetFileContent(t, root, "catalog.json", "primary-before")
		assertTargetFileContent(t, root, "catalog-provenance.json", "secondary-before")
		assertNoTemporaryNames(t, root)
	})

	t.Run("phase1 durability failure skips phase2", func(t *testing.T) {
		parent := safeScratch(t)
		primary, secondary, root := newTestPairScopes(t, parent)
		prepareExclusiveTarget(t, primary, []byte("primary-before"))
		prepareExclusiveTarget(t, secondary, []byte("secondary-before"))

		syncCalls := 0
		injected := errors.New("SENTINEL_DIR_SYNC_FAILURE")
		realSync := primary.operations.sync
		primary.operations.sync = func(fd int) error {
			syncCalls++
			// First sync is temp file fsync; second sync is post-rename directory fsync.
			if syncCalls == 2 {
				return injected
			}
			return realSync(fd)
		}

		phase2Called := false
		ctx, cancel := exclusiveTestContext(t)
		defer cancel()
		err := primary.WithExclusiveRecoveryPair(
			ctx,
			secondary,
			128,
			128,
			func(_ []byte, _ bool, _ bool, replace func([]byte) error) error {
				return replace([]byte("primary-after"))
			},
			func(_ []byte, _ bool, _ bool, replace func([]byte) error) error {
				phase2Called = true
				return replace([]byte("secondary-after"))
			},
		)
		assertCode(t, err, CodeDurability)
		if !errors.Is(err, injected) || strings.Contains(err.Error(), "SENTINEL_") {
			t.Fatalf("phase1 durability error lost or exposed cause: %v", err)
		}
		if phase2Called {
			t.Fatal("phase2 ran after phase1 durability failure")
		}
		assertTargetFileContent(t, root, "catalog.json", "primary-after")
		assertTargetFileContent(t, root, "catalog-provenance.json", "secondary-before")
	})

	t.Run("phase1 commit then phase2 callback error returns CodeDurability preserving cause", func(t *testing.T) {
		parent := safeScratch(t)
		primary, secondary, root := newTestPairScopes(t, parent)
		prepareExclusiveTarget(t, primary, []byte("primary-before"))
		prepareExclusiveTarget(t, secondary, []byte("secondary-before"))

		sentinel := errors.New("SENTINEL_PHASE2_STALE_CAUSE")
		ctx, cancel := exclusiveTestContext(t)
		defer cancel()
		err := primary.WithExclusiveRecoveryPair(
			ctx,
			secondary,
			128,
			128,
			func(_ []byte, _ bool, _ bool, replace func([]byte) error) error {
				return replace([]byte("primary-committed"))
			},
			func(_ []byte, _ bool, _ bool, _ func([]byte) error) error {
				return sentinel
			},
		)
		assertCode(t, err, CodeDurability)
		if !errors.Is(err, sentinel) || strings.Contains(err.Error(), "SENTINEL_") {
			t.Fatalf("phase2 cause lost or exposed: %v", err)
		}
		assertTargetFileContent(t, root, "catalog.json", "primary-committed")
		assertTargetFileContent(t, root, "catalog-provenance.json", "secondary-before")
	})

	t.Run("phase1 noop then phase2 callback error does not promote to CodeDurability", func(t *testing.T) {
		parent := safeScratch(t)
		primary, secondary, _ := newTestPairScopes(t, parent)
		prepareExclusiveTarget(t, primary, []byte("primary-before"))

		sentinel := errors.New("SENTINEL_PHASE2_NOOP_CAUSE")
		ctx, cancel := exclusiveTestContext(t)
		defer cancel()
		err := primary.WithExclusiveRecoveryPair(
			ctx,
			secondary,
			128,
			128,
			func(_ []byte, _ bool, _ bool, _ func([]byte) error) error { return nil },
			func(_ []byte, _ bool, _ bool, _ func([]byte) error) error { return sentinel },
		)
		if !errors.Is(err, sentinel) {
			t.Fatalf("expected sentinel cause, got %v", err)
		}
		if errorCode(err) == CodeDurability {
			t.Fatalf("unexpected CodeDurability when no replace committed: %v", err)
		}
	})

	t.Run("phase1 commit then phase2 precommit replace failure returns CodeDurability", func(t *testing.T) {
		parent := safeScratch(t)
		primary, secondary, root := newTestPairScopes(t, parent)
		prepareExclusiveTarget(t, primary, []byte("primary-before"))
		prepareExclusiveTarget(t, secondary, []byte("secondary-before"))

		injected := errors.New("SENTINEL_PHASE2_RENAME_FAIL")
		secondary.operations.rename = func(int, string, int, string) error { return injected }

		ctx, cancel := exclusiveTestContext(t)
		defer cancel()
		err := primary.WithExclusiveRecoveryPair(
			ctx,
			secondary,
			128,
			128,
			func(_ []byte, _ bool, _ bool, replace func([]byte) error) error {
				return replace([]byte("primary-committed"))
			},
			func(_ []byte, _ bool, _ bool, replace func([]byte) error) error {
				return replace([]byte("secondary-failed"))
			},
		)
		assertCode(t, err, CodeDurability)
		if !errors.Is(err, injected) || strings.Contains(err.Error(), "SENTINEL_") {
			t.Fatalf("phase2 replace failure lost or exposed cause: %v", err)
		}
		assertTargetFileContent(t, root, "catalog.json", "primary-committed")
		assertTargetFileContent(t, root, "catalog-provenance.json", "secondary-before")
		assertNoTemporaryNames(t, root)
	})

	t.Run("lease close error after phase1 commit returns CodeDurability preserving causes", func(t *testing.T) {
		parent := safeScratch(t)
		primary, secondary, _ := newTestPairScopes(t, parent)
		closeErr := errors.New("SENTINEL_CLOSE_FAILURE")
		phase2Err := errors.New("SENTINEL_PHASE2_STALE")
		primary.operations.closeLease = func(lease *LockLease) error {
			_ = lease.Close()
			return closeErr
		}

		ctx, cancel := exclusiveTestContext(t)
		defer cancel()
		err := primary.WithExclusiveRecoveryPair(
			ctx,
			secondary,
			128,
			128,
			func(_ []byte, _ bool, _ bool, replace func([]byte) error) error {
				return replace([]byte("primary-committed"))
			},
			func(_ []byte, _ bool, _ bool, _ func([]byte) error) error {
				return phase2Err
			},
		)
		assertCode(t, err, CodeDurability)
		if !errors.Is(err, closeErr) || !errors.Is(err, phase2Err) || strings.Contains(err.Error(), "SENTINEL_") {
			t.Fatalf("close after commit lost or exposed causes: %v", err)
		}
	})

	t.Run("lease close error after phase2 commit returns CodeDurability", func(t *testing.T) {
		parent := safeScratch(t)
		primary, secondary, _ := newTestPairScopes(t, parent)
		prepareExclusiveTarget(t, primary, []byte("primary-unchanged"))
		closeErr := errors.New("SENTINEL_CLOSE_AFTER_PHASE2")
		primary.operations.closeLease = func(lease *LockLease) error {
			_ = lease.Close()
			return closeErr
		}

		ctx, cancel := exclusiveTestContext(t)
		defer cancel()
		err := primary.WithExclusiveRecoveryPair(
			ctx,
			secondary,
			128,
			128,
			func(_ []byte, _ bool, _ bool, _ func([]byte) error) error { return nil },
			func(_ []byte, _ bool, _ bool, replace func([]byte) error) error {
				return replace([]byte("secondary-committed"))
			},
		)
		assertCode(t, err, CodeDurability)
		if !errors.Is(err, closeErr) || strings.Contains(err.Error(), "SENTINEL_") {
			t.Fatalf("close after phase2 commit lost or exposed cause: %v", err)
		}
	})

	t.Run("lease close error with no committed replace preserves close error without CodeDurability", func(t *testing.T) {
		parent := safeScratch(t)
		primary, secondary, _ := newTestPairScopes(t, parent)
		closeErr := errors.New("SENTINEL_CLOSE_NOOP")
		primary.operations.closeLease = func(lease *LockLease) error {
			_ = lease.Close()
			return closeErr
		}

		ctx, cancel := exclusiveTestContext(t)
		defer cancel()
		err := primary.WithExclusiveRecoveryPair(
			ctx,
			secondary,
			128,
			128,
			func(_ []byte, _ bool, _ bool, _ func([]byte) error) error { return nil },
			func(_ []byte, _ bool, _ bool, _ func([]byte) error) error { return nil },
		)
		if !errors.Is(err, closeErr) {
			t.Fatalf("expected closeErr, got %v", err)
		}
		if errorCode(err) == CodeDurability {
			t.Fatalf("unexpected CodeDurability without any replace: %v", err)
		}
	})
}
