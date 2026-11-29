package localfs

import (
	"context"
	"crypto/sha256"
	"errors"
	"github.com/abenzerps/w8ro/internal/fsperm"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/abenzerps/w8ro/internal/testhome"
	"golang.org/x/sys/unix"
)

const fileContentSentinel = "SENTINEL_LOCALFS_FILE_CONTENT_DO_NOT_ECHO"

func TestEntryNameAndConstructor(t *testing.T) {
	t.Parallel()
	for _, valid := range []string{"a", "state.json", strings.Repeat("a", 64)} {
		name, err := NewEntryName(valid)
		if err != nil || name.String() != valid || name.Validate() != nil {
			t.Fatalf("valid EntryName rejected: %v", err)
		}
	}
	for _, invalid := range []string{"", strings.Repeat("a", 65), ".", "..", "a/b", `a\b`, "a\x00b", "é", "relative/path"} {
		name, err := NewEntryName(invalid)
		assertCode(t, err, CodeInvalidArgument)
		if name != (EntryName{}) || invalid != "" && strings.Contains(err.Error(), invalid) {
			t.Fatal("invalid entry leaked input or returned a value")
		}
	}
	if (EntryName{}).Validate() == nil {
		t.Fatal("zero EntryName accepted")
	}

	parent := safeScratch(t)
	target := mustName(t, "state.json")
	lock := mustName(t, "mutation.lock")
	root := filepath.Join(parent, "sentinel-root")
	scoped, err := NewScopedEntry(root, target, lock)
	if err != nil || scoped == nil {
		t.Fatalf("NewScopedEntry() error = %v", err)
	}
	if _, err := os.Lstat(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("constructor had a filesystem side effect")
	}
	for _, invalid := range []string{"relative", string(filepath.Separator), root + string(filepath.Separator), root + string(filepath.Separator) + ".." + string(filepath.Separator) + "other"} {
		_, err := NewScopedEntry(invalid, target, lock)
		assertCode(t, err, CodeInvalidArgument)
	}
	_, err = NewScopedEntry(root, target, target)
	assertCode(t, err, CodeInvalidArgument)
}

func TestMissingAndValidRootInspection(t *testing.T) {
	t.Parallel()
	parent := safeScratch(t)
	scoped, root := newTestScope(t, parent)

	inspection, err := scoped.Inspect(context.Background(), 128)
	if err != nil || !inspection.ParentSafe || inspection.Root.Exists || inspection.Target.Exists || inspection.Lock.Exists || inspection.Temporaries == nil {
		t.Fatal("missing inspection facts were invalid")
	}
	content, exists, err := scoped.Read(context.Background(), 128)
	if err != nil || exists || content != nil {
		t.Fatal("missing read facts were invalid")
	}
	if _, err := os.Lstat(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("missing-root operations mutated filesystem")
	}

	mustMkdir(t, root, 0o700)
	inspection, err = scoped.Inspect(context.Background(), 128)
	if err != nil || inspection.Root.Type != EntryTypeDirectory || inspection.Root.Mode != 0o700 || inspection.Root.UID != uint32(os.Geteuid()) {
		t.Fatal("valid root inspection facts were invalid")
	}
}

func TestUnsafeParentAndRootFacts(t *testing.T) {
	t.Parallel()
	t.Run("writable final parent", func(t *testing.T) {
		parent := safeScratch(t)
		if err := os.Chmod(parent, 0o722); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(parent, 0o700) })
		scoped, _ := newTestScope(t, parent)
		_, err := scoped.Inspect(context.Background(), 128)
		assertCode(t, err, CodeParentUnsafe)
	})

	t.Run("ancestor symlink", func(t *testing.T) {
		parent := safeScratch(t)
		realParent := filepath.Join(parent, "real")
		mustMkdir(t, realParent, 0o700)
		link := filepath.Join(parent, "link")
		if err := os.Symlink(realParent, link); err != nil {
			t.Fatal(err)
		}
		target := mustName(t, "state.json")
		lock := mustName(t, "mutation.lock")
		scoped, err := NewScopedEntry(filepath.Join(link, "root"), target, lock)
		if err != nil {
			t.Fatal(err)
		}
		_, err = scoped.Inspect(context.Background(), 128)
		assertCode(t, err, CodeParentUnsafe)
	})

	t.Run("user-owned non-final ancestor symlink", func(t *testing.T) {
		parent := safeScratch(t)
		realAnc := filepath.Join(parent, "real-anc")
		realHome := filepath.Join(realAnc, "home")
		mustMkdir(t, realAnc, 0o700)
		mustMkdir(t, realHome, 0o700)
		linkAnc := filepath.Join(parent, "link-anc")
		if err := os.Symlink(realAnc, linkAnc); err != nil {
			t.Fatal(err)
		}
		target := mustName(t, "state.json")
		lock := mustName(t, "mutation.lock")
		scoped, err := NewScopedEntry(filepath.Join(linkAnc, "home", "root"), target, lock)
		if err != nil {
			t.Fatal(err)
		}
		_, err = scoped.Inspect(context.Background(), 128)
		assertCode(t, err, CodeParentUnsafe)
	})

	t.Run("symlink after non-root directory rejected", func(t *testing.T) {
		parent := safeScratch(t)
		sub := filepath.Join(parent, "sub")
		realDir := filepath.Join(sub, "real")
		child := filepath.Join(realDir, "child")
		mustMkdir(t, sub, 0o700)
		mustMkdir(t, realDir, 0o700)
		mustMkdir(t, child, 0o700)
		linkDir := filepath.Join(sub, "link")
		if err := os.Symlink(realDir, linkDir); err != nil {
			t.Fatal(err)
		}
		target := mustName(t, "state.json")
		lock := mustName(t, "mutation.lock")
		scoped, err := NewScopedEntry(filepath.Join(linkDir, "child", "root"), target, lock)
		if err != nil {
			t.Fatal(err)
		}
		_, err = scoped.Inspect(context.Background(), 128)
		assertCode(t, err, CodeParentUnsafe)
	})

	t.Run("platform parent symlink policy", func(t *testing.T) {
		parent := safeScratch(t)
		target := mustName(t, "state.json")
		lock := mustName(t, "mutation.lock")
		scoped, err := NewScopedEntry(filepath.Join(parent, "root"), target, lock)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := scoped.Inspect(context.Background(), 128); err != nil {
			t.Fatalf("ScopedEntry.Inspect(%q) error = %v", parent, err)
		}
		if runtime.GOOS == "darwin" {
			// macOS ScopedEntry.openParent keeps strict O_NOFOLLOW for /var -> private/var regardless of TMPDIR.
			rawTemp, err := os.MkdirTemp("/var/tmp", "w8ro-var-symlink-*")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(rawTemp) })
			if err := os.Chmod(rawTemp, 0o700); err != nil {
				t.Fatal(err)
			}
			rawScoped, err := NewScopedEntry(filepath.Join(rawTemp, "root"), target, lock)
			if err != nil {
				t.Fatal(err)
			}
			_, err = rawScoped.Inspect(context.Background(), 128)
			assertCode(t, err, CodeParentUnsafe)
		}
	})

	for _, test := range []struct {
		name   string
		create func(*testing.T, string)
		typeOf EntryType
		mode   uint32
	}{
		{name: "symlink", create: func(t *testing.T, root string) {
			if err := os.Symlink("elsewhere", root); err != nil {
				t.Fatal(err)
			}
		}, typeOf: EntryTypeSymlink},
		{name: "regular", create: func(t *testing.T, root string) { mustWrite(t, root, 0o600, nil) }, typeOf: EntryTypeRegular, mode: 0o600},
		{name: "wrong mode", create: func(t *testing.T, root string) { mustMkdir(t, root, 0o755) }, typeOf: EntryTypeDirectory, mode: 0o755},
	} {
		t.Run(test.name, func(t *testing.T) {
			parent := safeScratch(t)
			scoped, root := newTestScope(t, parent)
			test.create(t, root)
			inspection, err := scoped.Inspect(context.Background(), 128)
			if err != nil || !inspection.Root.Exists || inspection.Root.Type != test.typeOf || test.mode != 0 && inspection.Root.Mode != test.mode {
				t.Fatalf("unsafe root classification mismatch for %s", test.name)
			}
			_, _, err = scoped.Read(context.Background(), 128)
			assertCode(t, err, CodeRootUnsafe)
		})
	}

	wrongOwner := fileMetadata{uid: uint32(os.Geteuid() + 1), mode: syscall.S_IFDIR | 0o700}
	if isSafeRoot(wrongOwner) || isSafeParent(wrongOwner, fsperm.Policy{}) {
		t.Fatal("wrong-owner metadata classified safe")
	}
}

func TestTargetLockAndTemporaryInspection(t *testing.T) {
	t.Parallel()
	parent := safeScratch(t)
	scoped, root := newTestScope(t, parent)
	mustMkdir(t, root, 0o700)
	target := filepath.Join(root, "state.json")
	lock := filepath.Join(root, "mutation.lock")
	mustWrite(t, target, 0o600, []byte(fileContentSentinel))
	mustWrite(t, lock, 0o600, nil)

	exactA := ".state.json.tmp-0000000000000000000000000000000a"
	exactB := ".state.json.tmp-0000000000000000000000000000000b"
	exactC := ".state.json.tmp-0000000000000000000000000000000c"
	mustWrite(t, filepath.Join(root, exactB), 0o644, nil)
	mustMkdir(t, filepath.Join(root, exactC), 0o700)
	if err := os.Symlink("state.json", filepath.Join(root, exactA)); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(root, ".state.json.tmp-short"), 0o600, nil)
	mustWrite(t, filepath.Join(root, "unrelated"), 0o600, nil)

	inspection, err := scoped.Inspect(context.Background(), 128)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(inspection.TargetContent)
	if inspection.Target.Type != EntryTypeRegular || inspection.Target.Mode != 0o600 || inspection.Target.Size != int64(len(fileContentSentinel)) ||
		inspection.TargetState != TargetStateRead || inspection.Lock.Type != EntryTypeRegular || inspection.Lock.Mode != 0o600 ||
		inspection.LockState != LockStateShared || inspection.Stability != InspectionStable {
		t.Fatal("target or lock inspection facts were invalid")
	}
	if len(inspection.Temporaries) != 0 || len(inspection.UnsafeTemporaries) != 3 ||
		inspection.UnsafeTemporaries[0].Name.String() != exactA || inspection.UnsafeTemporaries[0].Entry.Type != EntryTypeSymlink ||
		inspection.UnsafeTemporaries[1].Name.String() != exactB || inspection.UnsafeTemporaries[1].Entry.Mode != 0o644 ||
		inspection.UnsafeTemporaries[2].Name.String() != exactC || inspection.UnsafeTemporaries[2].Entry.Type != EntryTypeDirectory {
		t.Fatal("temporary classification facts were invalid")
	}

	if err := os.Remove(target); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("unrelated", target); err != nil {
		t.Fatal(err)
	}
	inspection, err = scoped.Inspect(context.Background(), 128)
	if err != nil || inspection.Target.Type != EntryTypeSymlink {
		t.Fatal("target symlink classification was invalid")
	}
	_, _, err = scoped.Read(context.Background(), 128)
	assertCode(t, err, CodeTargetUnsafe)

	wrongOwner := fileMetadata{uid: uint32(os.Geteuid() + 1), mode: syscall.S_IFREG | 0o600}
	if isSafeOwnedFile(wrongOwner) {
		t.Fatal("wrong-owner file metadata classified safe")
	}
}

func TestInspectArgumentsStableContentAndOversize(t *testing.T) {
	var nilScoped *ScopedEntry
	_, err := nilScoped.Inspect(context.Background(), 1)
	assertCode(t, err, CodeInvalidArgument)

	parent := safeScratch(t)
	scoped, root := newTestScope(t, parent)
	for _, limit := range []int64{0, -1, math.MaxInt64} {
		_, err := scoped.Inspect(context.Background(), limit)
		assertCode(t, err, CodeInvalidArgument)
	}
	_, err = scoped.Inspect(nil, 1)
	assertCode(t, err, CodeInvalidArgument)

	missing, err := scoped.Inspect(context.Background(), 1)
	if err != nil || !missing.ParentSafe || missing.Root.Exists || missing.TargetContent != nil {
		t.Fatal("missing inspection returned invalid facts")
	}
	mustMkdir(t, root, 0o700)
	mustWrite(t, filepath.Join(root, "state.json"), 0o600, nil)
	empty, err := scoped.Inspect(context.Background(), 1)
	if err != nil || empty.Stability != InspectionStable || empty.TargetState != TargetStateRead ||
		empty.TargetContent == nil || len(empty.TargetContent) != 0 {
		t.Fatal("empty target was not distinguished from an absent target")
	}
	clear(empty.TargetContent)

	mustWrite(t, filepath.Join(root, "state.json"), 0o600, []byte("owned"))
	owned, err := scoped.Inspect(context.Background(), 5)
	if err != nil || owned.Stability != InspectionStable || owned.TargetState != TargetStateRead || string(owned.TargetContent) != "owned" {
		t.Fatal("stable target read failed")
	}
	owned.TargetContent[0] = 'X'
	onDisk, readErr := os.ReadFile(filepath.Join(root, "state.json"))
	if readErr != nil || string(onDisk) != "owned" {
		t.Fatal("successful inspection content was not caller-owned")
	}
	clear(owned.TargetContent)
	clear(onDisk)

	tooLarge, err := scoped.Inspect(context.Background(), 4)
	if err != nil || tooLarge.Stability != InspectionStable || tooLarge.TargetState != TargetStateTooLarge ||
		!tooLarge.TargetTooLarge || tooLarge.TargetContent != nil {
		t.Fatal("metadata-derived oversize facts were invalid")
	}
}

func TestInspectLockStatesFlagsAndScanning(t *testing.T) {
	parent := safeScratch(t)
	scoped, root := newTestScope(t, parent)
	mustMkdir(t, root, 0o700)
	mustWrite(t, filepath.Join(root, "state.json"), 0o600, []byte("stable"))
	mustWrite(t, filepath.Join(root, "mutation.lock"), 0o600, nil)
	safeTemp := ".state.json.tmp-0123456789abcdef0123456789abcdef"
	mustWrite(t, filepath.Join(root, safeTemp), 0o600, nil)

	defaultOpenAt := scoped.inspection.openAt
	lockOpens := 0
	scoped.inspection.openAt = func(fd int, name string, flags int) (int, error) {
		if name == "mutation.lock" {
			lockOpens++
			if flags != unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK {
				t.Fatal("inspection lock used unexpected open flags")
			}
		}
		return defaultOpenAt(fd, name, flags)
	}
	shared, err := scoped.Inspect(context.Background(), 32)
	if err != nil || lockOpens != 1 || shared.LockState != LockStateShared || !shared.TemporariesScanned ||
		len(shared.Temporaries) != 1 || len(shared.UnsafeTemporaries) != 0 || shared.Stability != InspectionStable {
		t.Fatal("shared-lock inspection facts were invalid")
	}
	clear(shared.TargetContent)

	defaultFlock := scoped.inspection.flock
	flockCalls := 0
	directoryCalls := 0
	scoped.inspection.flock = func(fd int, operation int) error {
		flockCalls++
		if operation == unix.LOCK_SH|unix.LOCK_NB {
			return unix.EWOULDBLOCK
		}
		return defaultFlock(fd, operation)
	}
	defaultDirectoryNames := scoped.inspection.directoryNames
	scoped.inspection.directoryNames = func(ctx context.Context, fd int) ([]string, error) {
		directoryCalls++
		return defaultDirectoryNames(ctx, fd)
	}
	busy, err := scoped.Inspect(context.Background(), 32)
	if err != nil || busy.LockState != LockStateBusy || busy.TargetState != TargetStateRead || busy.Stability != InspectionStable ||
		busy.TemporariesScanned || directoryCalls != 0 || flockCalls != 1 {
		t.Fatal("busy-lock inspection facts were invalid")
	}
	clear(busy.TargetContent)

	scoped.inspection = newInspectionOperations()
	statAt := scoped.inspection.statAt
	scoped.inspection.statAt = func(fd int, name string) (fileMetadata, error) {
		if name == "mutation.lock" {
			return fileMetadata{}, unix.EAGAIN
		}
		return statAt(fd, name)
	}
	_, err = scoped.Inspect(context.Background(), 32)
	assertCode(t, err, CodeIOUnavailable)

	scoped.inspection = newInspectionOperations()
	if err := os.Truncate(filepath.Join(root, "mutation.lock"), 1); err != nil {
		t.Fatal(err)
	}
	unsafeLock, err := scoped.Inspect(context.Background(), 32)
	if err != nil || unsafeLock.LockState != LockStateUnsafe || unsafeLock.TargetState != TargetStateRead ||
		unsafeLock.TemporariesScanned || unsafeLock.Stability != InspectionStable {
		t.Fatal("unsafe-lock inspection facts were invalid")
	}
	clear(unsafeLock.TargetContent)

	scoped.inspection = newInspectionOperations()
	if err := os.Truncate(filepath.Join(root, "mutation.lock"), 0); err != nil {
		t.Fatal(err)
	}
	flock := scoped.inspection.flock
	scoped.inspection.flock = func(fd int, operation int) error {
		if operation == unix.LOCK_SH|unix.LOCK_NB {
			return unix.EWOULDBLOCK
		}
		return flock(fd, operation)
	}
	statAt = scoped.inspection.statAt
	targetStats := 0
	scoped.inspection.statAt = func(fd int, name string) (fileMetadata, error) {
		if name == "state.json" {
			targetStats++
			if targetStats == 2 {
				metadata, statErr := statAt(fd, name)
				metadata.mode = syscall.S_IFREG | 0o644
				return metadata, statErr
			}
		}
		return statAt(fd, name)
	}
	busyRace, err := scoped.Inspect(context.Background(), 32)
	if err != nil || busyRace.Stability != InspectionRaced || busyRace.LockState != LockStateNotInspected ||
		busyRace.TargetState != TargetStateUnsafe || busyRace.TargetContent != nil {
		t.Fatal("busy target race precedence was invalid")
	}
}

func TestInspectInitiallyAbsentLockSemantics(t *testing.T) {
	t.Run("later lock appearance is ignored", func(t *testing.T) {
		parent := safeScratch(t)
		scoped, root := newTestScope(t, parent)
		mustMkdir(t, root, 0o700)
		mustWrite(t, filepath.Join(root, "state.json"), 0o600, []byte("stable"))
		temporary := ".state.json.tmp-0123456789abcdef0123456789abcdef"
		mustWrite(t, filepath.Join(root, temporary), 0o600, nil)
		directoryNames := scoped.inspection.directoryNames
		calls := 0
		scoped.inspection.directoryNames = func(ctx context.Context, fd int) ([]string, error) {
			calls++
			if calls == 1 {
				mustWrite(t, filepath.Join(root, "mutation.lock"), 0o600, []byte("unsafe-after-start"))
			}
			return directoryNames(ctx, fd)
		}
		result, err := scoped.Inspect(context.Background(), 32)
		if err != nil || calls != 2 || result.LockState != LockStateAbsent || result.Lock.Exists ||
			result.Stability != InspectionStable || len(result.Temporaries) != 1 || len(result.UnsafeTemporaries) != 0 {
			t.Fatal("initially absent lock semantics changed")
		}
		clear(result.TargetContent)
	})

	t.Run("temp change races", func(t *testing.T) {
		parent := safeScratch(t)
		scoped, root := newTestScope(t, parent)
		mustMkdir(t, root, 0o700)
		mustWrite(t, filepath.Join(root, "state.json"), 0o600, []byte("stable"))
		directoryNames := scoped.inspection.directoryNames
		calls := 0
		scoped.inspection.directoryNames = func(ctx context.Context, fd int) ([]string, error) {
			calls++
			if calls == 2 {
				mustWrite(t, filepath.Join(root, ".state.json.tmp-0123456789abcdef0123456789abcdef"), 0o600, nil)
			}
			return directoryNames(ctx, fd)
		}
		result, err := scoped.Inspect(context.Background(), 32)
		if err != nil || result.Stability != InspectionRaced || result.LockState != LockStateNotInspected ||
			result.TargetState != TargetStateNotInspected || result.TargetContent != nil || result.Temporaries != nil {
			t.Fatal("temp race retained provisional facts")
		}
	})
}

func TestInspectRaceRetentionAndContentZeroing(t *testing.T) {
	t.Run("verified oversize and unsafe survive race", func(t *testing.T) {
		parent := safeScratch(t)
		scoped, root := newTestScope(t, parent)
		mustMkdir(t, root, 0o700)
		target := filepath.Join(root, "state.json")
		mustWrite(t, target, 0o600, []byte("12345"))
		statAt := scoped.inspection.statAt
		targetStats := 0
		scoped.inspection.statAt = func(fd int, name string) (fileMetadata, error) {
			if name == "state.json" {
				targetStats++
				if targetStats == 2 {
					if err := os.Chmod(target, 0o644); err != nil {
						t.Fatal(err)
					}
				}
			}
			return statAt(fd, name)
		}
		result, err := scoped.Inspect(context.Background(), 4)
		if err != nil || result.Stability != InspectionRaced || result.TargetState != TargetStateUnsafe ||
			!result.TargetTooLarge || result.TargetContent != nil {
			t.Fatal("race lost verified oversize or unsafe target facts")
		}
	})

	t.Run("read-derived oversize races", func(t *testing.T) {
		parent := safeScratch(t)
		scoped, root := newTestScope(t, parent)
		mustMkdir(t, root, 0o700)
		target := filepath.Join(root, "state.json")
		mustWrite(t, target, 0o600, []byte("1234"))
		read := scoped.inspection.read
		readCalls := 0
		scoped.inspection.read = func(fd int, buffer []byte) (int, error) {
			readCalls++
			if readCalls == 1 {
				file, err := os.OpenFile(target, os.O_WRONLY|os.O_APPEND, 0)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := file.Write([]byte("5")); err != nil {
					file.Close()
					t.Fatal(err)
				}
				if err := file.Close(); err != nil {
					t.Fatal(err)
				}
			}
			return read(fd, buffer)
		}
		result, err := scoped.Inspect(context.Background(), 4)
		if err != nil || result.Stability != InspectionRaced || result.TargetState != TargetStateTooLarge ||
			!result.TargetTooLarge || result.TargetContent != nil {
			t.Fatal("read-derived oversize race facts were invalid")
		}
	})

	t.Run("safe content is zeroed on race", func(t *testing.T) {
		parent := safeScratch(t)
		scoped, root := newTestScope(t, parent)
		mustMkdir(t, root, 0o700)
		target := filepath.Join(root, "state.json")
		mustWrite(t, target, 0o600, []byte("sensitive"))
		read := scoped.inspection.read
		var readBuffer []byte
		scoped.inspection.read = func(fd int, buffer []byte) (int, error) {
			readBuffer = buffer
			return read(fd, buffer)
		}
		statAt := scoped.inspection.statAt
		targetStats := 0
		scoped.inspection.statAt = func(fd int, name string) (fileMetadata, error) {
			if name == "state.json" {
				targetStats++
				if targetStats == 2 {
					if err := os.Chmod(target, 0o644); err != nil {
						t.Fatal(err)
					}
				}
			}
			return statAt(fd, name)
		}
		result, err := scoped.Inspect(context.Background(), 32)
		if err != nil || result.Stability != InspectionRaced || result.TargetContent != nil || !allBytesZero(readBuffer) {
			t.Fatal("race retained sensitive content")
		}
	})
}

func TestInspectRootLockTempAndReleaseFailures(t *testing.T) {
	t.Run("root replacement", func(t *testing.T) {
		parent := safeScratch(t)
		scoped, root := newTestScope(t, parent)
		mustMkdir(t, root, 0o700)
		mustWrite(t, filepath.Join(root, "state.json"), 0o600, []byte("stable"))
		statAt := scoped.inspection.statAt
		rootStats := 0
		scoped.inspection.statAt = func(fd int, name string) (fileMetadata, error) {
			if name == "sentinel-root" {
				rootStats++
				if rootStats == 2 {
					if err := os.Rename(root, root+"-old"); err != nil {
						t.Fatal(err)
					}
					mustMkdir(t, root, 0o700)
				}
			}
			return statAt(fd, name)
		}
		result, err := scoped.Inspect(context.Background(), 32)
		if err != nil || result.Stability != InspectionRaced || result.TargetContent != nil {
			t.Fatal("root replacement was not invalidated")
		}
	})

	for _, change := range []struct {
		name   string
		modify func(fileMetadata) fileMetadata
	}{
		{name: "root final mode", modify: func(metadata fileMetadata) fileMetadata {
			metadata.mode = syscall.S_IFDIR | 0o755
			return metadata
		}},
		{name: "root final owner", modify: func(metadata fileMetadata) fileMetadata {
			metadata.uid++
			return metadata
		}},
	} {
		t.Run(change.name, func(t *testing.T) {
			parent := safeScratch(t)
			scoped, root := newTestScope(t, parent)
			mustMkdir(t, root, 0o700)
			mustWrite(t, filepath.Join(root, "state.json"), 0o600, []byte("stable"))
			statAt := scoped.inspection.statAt
			rootStats := 0
			scoped.inspection.statAt = func(fd int, name string) (fileMetadata, error) {
				metadata, statErr := statAt(fd, name)
				if name == "sentinel-root" {
					rootStats++
					if rootStats == 2 && statErr == nil {
						metadata = change.modify(metadata)
					}
				}
				return metadata, statErr
			}
			result, err := scoped.Inspect(context.Background(), 32)
			if err != nil || result.Stability != InspectionRaced || isSafeRoot(fileMetadata{
				uid: result.Root.UID, mode: syscall.S_IFDIR | result.Root.Mode,
			}) || result.TargetContent != nil {
				t.Fatal("unsafe final root facts were not retained")
			}
		})
	}

	t.Run("opened lock replacement", func(t *testing.T) {
		parent := safeScratch(t)
		scoped, root := newTestScope(t, parent)
		mustMkdir(t, root, 0o700)
		mustWrite(t, filepath.Join(root, "state.json"), 0o600, []byte("stable"))
		lock := filepath.Join(root, "mutation.lock")
		mustWrite(t, lock, 0o600, nil)
		statAt := scoped.inspection.statAt
		lockStats := 0
		scoped.inspection.statAt = func(fd int, name string) (fileMetadata, error) {
			if name == "mutation.lock" {
				lockStats++
				if lockStats == 2 {
					if err := os.Rename(lock, lock+"-old"); err != nil {
						t.Fatal(err)
					}
					mustWrite(t, lock, 0o600, nil)
				}
			}
			return statAt(fd, name)
		}
		result, err := scoped.Inspect(context.Background(), 32)
		if err != nil || result.Stability != InspectionRaced || result.LockState != LockStateNotInspected || result.TargetContent != nil {
			t.Fatal("opened lock replacement retained provisional facts")
		}
	})

	t.Run("unsafe temp retained across race", func(t *testing.T) {
		parent := safeScratch(t)
		scoped, root := newTestScope(t, parent)
		mustMkdir(t, root, 0o700)
		unsafeName := ".state.json.tmp-0123456789abcdef0123456789abcdef"
		if err := os.Symlink("state.json", filepath.Join(root, unsafeName)); err != nil {
			t.Fatal(err)
		}
		directoryNames := scoped.inspection.directoryNames
		calls := 0
		scoped.inspection.directoryNames = func(ctx context.Context, fd int) ([]string, error) {
			calls++
			if calls == 2 {
				mustWrite(t, filepath.Join(root, ".state.json.tmp-fedcba9876543210fedcba9876543210"), 0o600, nil)
			}
			return directoryNames(ctx, fd)
		}
		result, err := scoped.Inspect(context.Background(), 32)
		if err != nil || result.Stability != InspectionRaced || len(result.UnsafeTemporaries) != 1 || result.Temporaries != nil {
			t.Fatal("temp race lost verified unsafe facts")
		}
	})

	for _, failure := range []struct {
		name       string
		failUnlock bool
		failClose  bool
	}{
		{name: "unlock", failUnlock: true},
		{name: "close", failClose: true},
	} {
		t.Run(failure.name+" failure", func(t *testing.T) {
			parent := safeScratch(t)
			scoped, root := newTestScope(t, parent)
			mustMkdir(t, root, 0o700)
			mustWrite(t, filepath.Join(root, "state.json"), 0o600, []byte("sensitive"))
			mustWrite(t, filepath.Join(root, "mutation.lock"), 0o600, nil)
			flock := scoped.inspection.flock
			closeLock := scoped.inspection.closeLock
			acquires, unlocks, closes := 0, 0, 0
			scoped.inspection.flock = func(fd int, operation int) error {
				if operation == unix.LOCK_UN {
					unlocks++
					err := flock(fd, operation)
					if err == nil && failure.failUnlock {
						return unix.EIO
					}
					return err
				}
				acquires++
				return flock(fd, operation)
			}
			scoped.inspection.closeLock = func(fd int) error {
				closes++
				err := closeLock(fd)
				if err == nil && failure.failClose {
					return unix.EIO
				}
				return err
			}
			result, err := scoped.Inspect(context.Background(), 32)
			assertCode(t, err, CodeIOUnavailable)
			if result.TargetContent != nil || acquires != 1 || unlocks != 1 || closes != 1 {
				t.Fatal("inspection lock release ownership was not exact-once")
			}
		})
	}
}

func TestInspectCancellationAndDirectoryBound(t *testing.T) {
	t.Run("canceled before mutation", func(t *testing.T) {
		parent := safeScratch(t)
		scoped, root := newTestScope(t, parent)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := scoped.Inspect(ctx, 32)
		assertCode(t, err, CodeCanceled)
		if _, err := os.Lstat(root); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("canceled inspection mutated filesystem")
		}
	})

	t.Run("scanner identity race", func(t *testing.T) {
		parent := safeScratch(t)
		scoped, root := newTestScope(t, parent)
		mustMkdir(t, root, 0o700)
		mustWrite(t, filepath.Join(root, "state.json"), 0o600, []byte("stable"))
		calls := 0
		directoryNames := scoped.inspection.directoryNames
		scoped.inspection.directoryNames = func(ctx context.Context, fd int) ([]string, error) {
			calls++
			if calls == 1 {
				return nil, localError(CodeRaced, nil)
			}
			return directoryNames(ctx, fd)
		}
		result, err := scoped.Inspect(context.Background(), 32)
		if err != nil || result.Stability != InspectionRaced || result.TargetContent != nil {
			t.Fatal("scanner identity race was not invalidated")
		}
	})

	t.Run("flock cancellation", func(t *testing.T) {
		parent := safeScratch(t)
		scoped, root := newTestScope(t, parent)
		mustMkdir(t, root, 0o700)
		mustWrite(t, filepath.Join(root, "mutation.lock"), 0o600, nil)
		ctx, cancel := context.WithCancel(context.Background())
		scoped.inspection.flock = func(int, int) error {
			cancel()
			return unix.EINTR
		}
		_, err := scoped.Inspect(ctx, 32)
		assertCode(t, err, CodeCanceled)
	})

	t.Run("read cancellation", func(t *testing.T) {
		parent := safeScratch(t)
		scoped, root := newTestScope(t, parent)
		mustMkdir(t, root, 0o700)
		mustWrite(t, filepath.Join(root, "state.json"), 0o600, []byte("sensitive"))
		ctx, cancel := context.WithCancel(context.Background())
		var buffer []byte
		scoped.inspection.read = func(_ int, value []byte) (int, error) {
			buffer = value
			cancel()
			return 0, unix.EINTR
		}
		result, err := scoped.Inspect(ctx, 32)
		assertCode(t, err, CodeCanceled)
		if result.TargetContent != nil || !allBytesZero(buffer) {
			t.Fatal("canceled read retained content")
		}
	})

	t.Run("temp scan cancellation", func(t *testing.T) {
		parent := safeScratch(t)
		scoped, root := newTestScope(t, parent)
		mustMkdir(t, root, 0o700)
		ctx, cancel := context.WithCancel(context.Background())
		scoped.inspection.directoryNames = func(context.Context, int) ([]string, error) {
			cancel()
			return nil, checkContext(ctx)
		}
		_, err := scoped.Inspect(ctx, 32)
		assertCode(t, err, CodeCanceled)
	})

	t.Run("directory bound", func(t *testing.T) {
		parent := safeScratch(t)
		scoped, root := newTestScope(t, parent)
		mustMkdir(t, root, 0o700)
		for index := 0; index <= maximumDirectoryEntries; index++ {
			mustWrite(t, filepath.Join(root, "entry-"+strconv.Itoa(index)), 0o600, nil)
		}
		_, err := scoped.Inspect(context.Background(), 32)
		assertCode(t, err, CodeIOUnavailable)
	})
}

func TestUnsafeTargetTypesAndModes(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		create func(*testing.T, string)
		kind   EntryType
		mode   uint32
	}{
		{name: "directory", create: func(t *testing.T, path string) { mustMkdir(t, path, 0o700) }, kind: EntryTypeDirectory, mode: 0o700},
		{name: "fifo", create: func(t *testing.T, path string) {
			if err := syscall.Mkfifo(path, 0o600); err != nil {
				t.Fatal(err)
			}
		}, kind: EntryTypeOther, mode: 0o600},
		{name: "hard link", create: func(t *testing.T, path string) {
			mustWrite(t, path, 0o600, nil)
			if err := os.Link(path, path+"-link"); err != nil {
				t.Fatal(err)
			}
		}, kind: EntryTypeRegular, mode: 0o600},
		{name: "wrong mode", create: func(t *testing.T, path string) { mustWrite(t, path, 0o644, nil) }, kind: EntryTypeRegular, mode: 0o644},
	} {
		t.Run(test.name, func(t *testing.T) {
			parent := safeScratch(t)
			scoped, root := newTestScope(t, parent)
			mustMkdir(t, root, 0o700)
			test.create(t, filepath.Join(root, "state.json"))
			inspection, err := scoped.Inspect(context.Background(), 128)
			if err != nil || inspection.Target.Type != test.kind || inspection.Target.Mode != test.mode {
				t.Fatalf("unsafe target classification mismatch for %s", test.name)
			}
			_, _, err = scoped.Read(context.Background(), 128)
			assertCode(t, err, CodeTargetUnsafe)
		})
	}

	t.Run("wrong owner seam", func(t *testing.T) {
		parent := safeScratch(t)
		scoped, root := newTestScope(t, parent)
		mustMkdir(t, root, 0o700)
		mustWrite(t, filepath.Join(root, "state.json"), 0o600, nil)
		statAt := scoped.inspection.statAt
		scoped.inspection.statAt = func(fd int, name string) (fileMetadata, error) {
			metadata, err := statAt(fd, name)
			if name == "state.json" && err == nil {
				metadata.uid++
			}
			return metadata, err
		}
		result, err := scoped.Inspect(context.Background(), 128)
		if err != nil || result.TargetState != TargetStateUnsafe || result.Stability != InspectionStable {
			t.Fatal("wrong-owner target was not classified unsafe")
		}
	})
}

func TestReadBoundedOwnershipCancellationAndNoMutation(t *testing.T) {
	// Process-wide descriptor counts require exclusive test execution; parallel
	// peers may otherwise open unrelated descriptors between the two snapshots.
	parent := safeScratch(t)
	scoped, root := newTestScope(t, parent)
	mustMkdir(t, root, 0o700)
	target := filepath.Join(root, "state.json")
	mustWrite(t, target, 0o600, []byte(fileContentSentinel))
	before := treeFacts(t, root)

	content, exists, err := scoped.Read(context.Background(), int64(len(fileContentSentinel)))
	if err != nil || !exists || string(content) != fileContentSentinel {
		t.Fatal("bounded read facts were invalid")
	}
	content[0] = 'X'
	onDisk, err := os.ReadFile(target)
	if err != nil || string(onDisk) != fileContentSentinel {
		t.Fatal("caller result aliased or mutated file content")
	}

	_, _, err = scoped.Read(context.Background(), int64(len(fileContentSentinel)-1))
	assertCode(t, err, CodeTooLarge)
	for _, limit := range []int64{0, -1, math.MaxInt64} {
		_, _, err = scoped.Read(context.Background(), limit)
		assertCode(t, err, CodeInvalidArgument)
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err = scoped.Read(canceled, 128)
	assertCode(t, err, CodeCanceled)
	if strings.Contains(err.Error(), fileContentSentinel) || err.Error() != string(CodeCanceled) {
		t.Fatal("read error leaked content")
	}

	mustWrite(t, target, 0o600, nil)
	empty, exists, err := scoped.Read(context.Background(), 1)
	if err != nil || !exists || len(empty) != 0 {
		t.Fatal("empty read facts were invalid")
	}
	after := treeFacts(t, root)
	if !equalTreeExceptTargetSize(before, after) {
		t.Fatal("read/inspect changed filesystem tree identity or modes")
	}

	beforeFD := descriptorCount(t)
	for range 100 {
		if _, _, err := scoped.Read(context.Background(), 1); err != nil {
			t.Fatal(err)
		}
		inspection, err := scoped.Inspect(context.Background(), 128)
		if err != nil {
			t.Fatal(err)
		}
		clear(inspection.TargetContent)
	}
	afterFD := descriptorCount(t)
	if beforeFD >= 0 && afterFD > beforeFD+2 {
		t.Fatalf("descriptor count grew from %d to %d", beforeFD, afterFD)
	}
}

func TestMetadataIdentityAndTemporaryNameClassifiers(t *testing.T) {
	t.Parallel()
	base := fileMetadata{device: 1, inode: 2, uid: uint32(os.Geteuid()), mode: syscall.S_IFREG | 0o600, linkCount: 1}
	if !sameIdentity(base, base) {
		t.Fatal("identical metadata mismatched")
	}
	changed := base
	changed.inode++
	if sameIdentity(base, changed) {
		t.Fatal("race identity mismatch accepted")
	}
	scoped := &ScopedEntry{target: mustName(t, "state.json")}
	valid := ".state.json.tmp-0123456789abcdef0123456789abcdef"
	for _, name := range []string{valid, ".state.json.tmp-ABCDEF0123456789abcdef0123456789", ".state.json.tmp-short", ".other.tmp-0123456789abcdef0123456789abcdef"} {
		want := name == valid
		if scoped.isTemporaryName(name) != want {
			t.Fatalf("isTemporaryName(%q) mismatch", name)
		}
	}
}

func TestFinalParentAndOpenErrorClassification(t *testing.T) {
	t.Parallel()
	effectiveUID := uint32(os.Geteuid())
	valid := fileMetadata{uid: effectiveUID, mode: syscall.S_IFDIR | 0o700}
	tests := []struct {
		name     string
		metadata fileMetadata
		want     bool
	}{
		{name: "valid", metadata: valid, want: true},
		{name: "wrong type", metadata: fileMetadata{uid: effectiveUID, mode: syscall.S_IFREG | 0o700}},
		{name: "wrong owner", metadata: fileMetadata{uid: effectiveUID + 1, mode: syscall.S_IFDIR | 0o700}},
		{name: "writable", metadata: fileMetadata{uid: effectiveUID, mode: syscall.S_IFDIR | 0o722}},
	}
	for _, test := range tests {
		if got := isSafeFinalParent(test.metadata, fsperm.Policy{}); got != test.want {
			t.Fatalf("isSafeFinalParent(%s) = %v, want %v", test.name, got, test.want)
		}
	}

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	classification := []struct {
		name string
		err  error
		code Code
	}{
		{name: "canceled", err: checkContext(canceled), code: CodeCanceled},
		{name: "io", err: unix.EIO, code: CodeIOUnavailable},
		{name: "missing", err: unix.ENOENT, code: CodeRaced},
		{name: "symlink", err: unix.ELOOP, code: CodeRaced},
		{name: "not directory", err: unix.ENOTDIR, code: CodeRaced},
	}
	for _, test := range classification {
		assertCode(t, classifyVerifiedOpenError(test.err), test.code)
	}
	changed := valid
	changed.inode = valid.inode + 1
	if sameIdentity(valid, changed) {
		t.Fatal("identity mismatch accepted")
	}
}

func TestDuplicateDescriptorCloseOnExec(t *testing.T) {
	parent := safeScratch(t)
	directory, err := os.Open(parent)
	if err != nil {
		t.Fatal(err)
	}
	defer directory.Close()

	duplicate, err := duplicateDescriptorCloseOnExec(context.Background(), int(directory.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	flags, err := unix.FcntlInt(uintptr(duplicate), unix.F_GETFD, 0)
	if err != nil {
		closeDescriptor(duplicate)
		t.Fatal(err)
	}
	if flags&unix.FD_CLOEXEC == 0 {
		closeDescriptor(duplicate)
		t.Fatal("duplicated descriptor does not carry FD_CLOEXEC")
	}
	closeDescriptor(duplicate)

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = duplicateDescriptorCloseOnExec(canceled, int(directory.Fd()))
	assertCode(t, err, CodeCanceled)

	before := descriptorCount(t)
	for range 100 {
		duplicate, err := duplicateDescriptorCloseOnExec(context.Background(), int(directory.Fd()))
		if err != nil {
			t.Fatal(err)
		}
		closeDescriptor(duplicate)
	}
	after := descriptorCount(t)
	if before >= 0 && after > before+2 {
		t.Fatalf("descriptor count grew from %d to %d", before, after)
	}
}

func TestReadAndInspectPreserveFilesystemSnapshot(t *testing.T) {
	t.Parallel()
	parent := safeScratch(t)
	scoped, root := newTestScope(t, parent)
	mutationCalls := 0
	scoped.operations = mutationOperations{
		random: func([]byte) error { mutationCalls++; return unix.EIO },
		write:  func(int, []byte) (int, error) { mutationCalls++; return 0, unix.EIO },
		sync:   func(int) error { mutationCalls++; return unix.EIO },
		rename: func(int, string, int, string) error { mutationCalls++; return unix.EIO },
		unlink: func(int, string) error { mutationCalls++; return unix.EIO },
	}
	mustMkdir(t, root, 0o700)
	mustWrite(t, filepath.Join(root, "state.json"), 0o600, []byte(fileContentSentinel))
	mustWrite(t, filepath.Join(root, "mutation.lock"), 0o600, []byte("lock-sentinel"))
	mustWrite(t, filepath.Join(root, ".state.json.tmp-0123456789abcdef0123456789abcdef"), 0o600, []byte("temp-sentinel"))
	mustWrite(t, filepath.Join(root, "unrelated"), 0o600, []byte("unrelated-sentinel"))

	before := secureTreeSnapshot(t, root)
	for range 5 {
		content, exists, err := scoped.Read(context.Background(), 1024)
		if err != nil || !exists || len(content) != len(fileContentSentinel) {
			t.Fatal("bounded read failed")
		}
		inspection, err := scoped.Inspect(context.Background(), 1024)
		if err != nil {
			t.Fatal("inspection failed")
		}
		clear(inspection.TargetContent)
	}
	after := secureTreeSnapshot(t, root)
	if mutationCalls != 0 || !sameSecureTreeSnapshot(before, after) {
		t.Fatal("Read or Inspect changed filesystem identity, metadata, or content")
	}
}

func TestReadBoundedDetectsGrowthBeyondLimit(t *testing.T) {
	t.Parallel()
	parent := safeScratch(t)
	path := filepath.Join(parent, "bounded-read")
	mustWrite(t, path, 0o600, []byte("12345"))
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	_, err = readBounded(context.Background(), int(file.Fd()), 4)
	assertCode(t, err, CodeTooLarge)
}

func safeScratch(t *testing.T) string {
	t.Helper()
	return testhome.PrivateDir(t, ".w8ro-localfs-test-")
}

func newTestScope(t *testing.T, parent string) (*ScopedEntry, string) {
	t.Helper()
	root := filepath.Join(parent, "sentinel-root")
	scoped, err := NewScopedEntry(root, mustName(t, "state.json"), mustName(t, "mutation.lock"))
	if err != nil {
		t.Fatal(err)
	}
	return scoped, root
}

func mustName(t *testing.T, value string) EntryName {
	t.Helper()
	name, err := NewEntryName(value)
	if err != nil {
		t.Fatal(err)
	}
	return name
}

func mustMkdir(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := os.Mkdir(path, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func mustWrite(t *testing.T, path string, mode os.FileMode, content []byte) {
	t.Helper()
	if err := os.WriteFile(path, content, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

type treeFact struct {
	name string
	mode os.FileMode
	size int64
}

func treeFacts(t *testing.T, root string) []treeFact {
	t.Helper()
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	result := make([]treeFact, 0, len(entries))
	for _, entry := range entries {
		info, err := os.Lstat(filepath.Join(root, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		result = append(result, treeFact{name: entry.Name(), mode: info.Mode(), size: info.Size()})
	}
	sort.Slice(result, func(i, j int) bool { return result[i].name < result[j].name })
	return result
}

func equalTreeExceptTargetSize(left, right []treeFact) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index].name != right[index].name || left[index].mode != right[index].mode {
			return false
		}
	}
	return true
}

func descriptorCount(t *testing.T) int {
	t.Helper()
	for _, path := range []string{"/dev/fd", "/proc/self/fd"} {
		entries, err := os.ReadDir(path)
		if err == nil {
			return len(entries)
		}
	}
	if runtime.GOOS == "darwin" || runtime.GOOS == "linux" {
		t.Log("descriptor directory unavailable")
	}
	return -1
}

type secureTreeFact struct {
	name      string
	kind      os.FileMode
	device    uint64
	inode     uint64
	uid       uint32
	mode      os.FileMode
	linkCount uint64
	size      int64
	digest    [sha256.Size]byte
	hasDigest bool
}

func secureTreeSnapshot(t *testing.T, root string) []secureTreeFact {
	t.Helper()
	names := []string{"."}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal("snapshot directory read failed")
	}
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	sort.Strings(names)
	result := make([]secureTreeFact, 0, len(names))
	for _, name := range names {
		path := root
		if name != "." {
			path = filepath.Join(root, name)
		}
		info, err := os.Lstat(path)
		if err != nil {
			t.Fatal("snapshot metadata read failed")
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			t.Fatal("snapshot metadata unavailable")
		}
		fact := secureTreeFact{name: name, kind: info.Mode().Type(), device: uint64(stat.Dev), inode: stat.Ino,
			uid: stat.Uid, mode: info.Mode(), linkCount: uint64(stat.Nlink), size: info.Size()}
		if info.Mode().IsRegular() {
			content, err := os.ReadFile(path)
			if err != nil {
				t.Fatal("snapshot content read failed")
			}
			fact.digest = sha256.Sum256(content)
			fact.hasDigest = true
			clear(content)
		}
		result = append(result, fact)
	}
	return result
}

func sameSecureTreeSnapshot(left, right []secureTreeFact) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

func assertCode(t *testing.T, err error, code Code) {
	t.Helper()
	if err == nil || errorCode(err) != code || err.Error() != string(code) {
		t.Fatalf("error = %v, code = %q, want %q", err, errorCode(err), code)
	}
}

func allBytesZero(value []byte) bool {
	for _, element := range value {
		if element != 0 {
			return false
		}
	}
	return true
}
