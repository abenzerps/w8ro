package taskboundary

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

const sourceFile = "taskboundary.go"

// newBoundary allocates the binder-shaped manifest: root and three regular files.
func newBoundary(t *testing.T) (*Boundary, *Node) {
	t.Helper()
	boundary, err := OpenExact(filepath.Join(t.TempDir(), "sentinel"))
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	home := boundary.Root()
	for _, name := range []string{".marker", "config.yaml", "state.db"} {
		if _, err := boundary.File(home, name, []byte("sentinel")); err != nil {
			t.Fatalf("File(%s) failed: %v", name, err)
		}
	}
	return boundary, home
}

func TestAllocationRegistersEveryNodeBeforeUse(t *testing.T) {
	boundary, home := newBoundary(t)

	if got := len(boundary.records); got != 4 {
		t.Fatalf("expected 4 manifest records, got %d", got)
	}
	for index, entry := range boundary.records {
		if !entry.sealed {
			t.Errorf("record %d is not sealed", index)
		}
		if _, err := os.Lstat(entry.path); err != nil {
			t.Errorf("record %d path missing after allocation: %v", index, err)
		}
	}
	info, err := os.Lstat(home.Path())
	if err != nil || !info.IsDir() || info.Mode().Perm() != dirMode {
		t.Fatalf("home is not a 0700 directory: %v %v", info, err)
	}

	facts, removed := boundary.Cleanup()
	if !facts.Allocated || !facts.ManifestComplete {
		t.Errorf("expected allocated and complete manifest: %+v", facts)
	}
	if facts.NodesAllocated != 4 || facts.NodesRemoved != 4 || facts.NodesAbsentAfter != 4 {
		t.Errorf("expected every allocated node removed and absent: %+v", facts)
	}
	if !facts.CleanupVerified || !facts.RetentionZero || facts.HarnessInvalid {
		t.Errorf("expected verified cleanup: %+v", facts)
	}
	if facts.OpaqueUnits != 0 {
		t.Errorf("this slice owns no opaque units, got %d", facts.OpaqueUnits)
	}
	if removed.Files != 3 || removed.Dirs != 1 {
		t.Errorf("expected 3 files and 2 dirs, got %+v", removed)
	}
}

// TestCleanupRemovesInReverseAllocationOrder pins the order observationally:
// residue in the first-allocated directory blocks only that directory, while
// the later-allocated sibling and its child are still removed. Allocation
// order would have failed to remove the later sibling directory.
func TestCleanupRemovesInReverseAllocationOrder(t *testing.T) {
	boundary, err := OpenExact(filepath.Join(t.TempDir(), "order"))
	if err != nil {
		t.Fatal(err)
	}
	first, err := boundary.OpaqueUnit(boundary.Root(), "first")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := boundary.File(boundary.Root(), "one", []byte("1")); err != nil {
		t.Fatal(err)
	}
	second, err := boundary.OpaqueUnit(boundary.Root(), "second")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(second.Path(), "two"), []byte("2"), 0o600); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	residue := filepath.Join(first.Path(), "residue")
	if err := os.Symlink(outside, residue); err != nil {
		t.Fatal(err)
	}
	facts, removed := boundary.Cleanup()
	if facts.NodesRemoved != 2 || removed.Files != 1 || removed.Dirs != 1 {
		t.Fatalf("reverse cleanup counts: %+v %+v", facts, removed)
	}
	if _, err := os.Lstat(second.Path()); !os.IsNotExist(err) {
		t.Errorf("later sibling must be removed")
	}
	if _, err := os.Lstat(first.Path()); err != nil {
		t.Errorf("blocked directory must remain: %v", err)
	}
	if !facts.HarnessInvalid || facts.CleanupVerified || facts.RetentionZero {
		t.Errorf("expected fail-closed cleanup: %+v", facts)
	}
	if _, err := os.Lstat(residue); err != nil {
		t.Errorf("residue must not be removed: %v", err)
	}
	assertBytesUnchanged(t, outside, "outside")
	// Once the refused foreign entry is removed by its owner, reverse order
	// must remove the remaining unit before its manifest parent, in one pass.
	if err := os.Remove(residue); err != nil {
		t.Fatal(err)
	}
	recovered, unlinked := boundary.Cleanup()
	if !recovered.CleanupVerified || !recovered.RetentionZero || recovered.HarnessInvalid || recovered.NodesAbsentAfter != 4 || recovered.NodesRemoved != 2 || unlinked.Dirs != 2 || unlinked.Files != 0 {
		t.Fatalf("reverse-order recovery: %+v %+v", recovered, unlinked)
	}
	if _, err := os.Lstat(boundary.Root().Path()); !os.IsNotExist(err) {
		t.Error("manifest parent was not removed after its children")
	}
}

func TestCleanupIsIdempotentForAbsentNodes(t *testing.T) {
	boundary, _ := newBoundary(t)

	if facts, _ := boundary.Cleanup(); !facts.CleanupVerified {
		t.Fatalf("first cleanup not verified: %+v", facts)
	}
	facts, removed := boundary.Cleanup()
	if facts.HarnessInvalid {
		t.Errorf("already-absent nodes must not flag harness invalid: %+v", facts)
	}
	if !facts.CleanupVerified || !facts.RetentionZero {
		t.Errorf("already-absent nodes count as verified absent: %+v", facts)
	}
	if facts.NodesRemoved != 0 || removed.Files != 0 || removed.Dirs != 0 {
		t.Errorf("second cleanup must remove nothing: %+v %+v", facts, removed)
	}
}

func TestMidSequenceAllocationFailureKeepsFactsTruthful(t *testing.T) {
	boundary, home := newBoundary(t)

	// A foreign node occupies the next name: the exclusive create fails after
	// three successful allocations. The test removes no task-owned node.
	collision := filepath.Join(home.Path(), "collide")
	if err := os.WriteFile(collision, []byte("foreign"), 0o600); err != nil {
		t.Fatalf("failed to write collision: %v", err)
	}
	if _, err := boundary.File(home, "collide", []byte("mine")); err == nil {
		t.Fatalf("expected exclusive create to fail on an existing name")
	}
	if len(boundary.records) != 4 {
		t.Fatalf("a collided path must not be counted as allocated, got %d records", len(boundary.records))
	}
	if content, err := os.ReadFile(collision); err != nil || string(content) != "foreign" {
		t.Errorf("a failed allocation must not modify the colliding node: %q %v", content, err)
	}

	facts, removed := boundary.Cleanup()

	if !facts.ManifestComplete {
		t.Errorf("a classified allocation failure leaves the manifest complete: %+v", facts)
	}
	if !facts.HarnessInvalid || facts.CleanupVerified || facts.RetentionZero {
		t.Errorf("the surviving foreign node must fail cleanup closed: %+v", facts)
	}
	if facts.NodesRemoved != 3 || removed.Files != 3 || removed.Dirs != 0 {
		t.Errorf("the three tracked files stay honestly counted: %+v %+v", facts, removed)
	}
	if _, err := os.Lstat(collision); err != nil {
		t.Errorf("the foreign node must never be removed: %v", err)
	}
	if _, err := os.Lstat(home.Path()); err != nil {
		t.Errorf("the containing tracked directory must remain: %v", err)
	}
}

func TestParentChainCheckedBeforeRegistration(t *testing.T) {
	boundary, home := newBoundary(t)
	defer func() {
		if err := os.Chmod(home.Path(), dirMode); err == nil {
			_, _ = boundary.Cleanup()
		}
	}()

	if err := os.Chmod(home.Path(), 0o500); err != nil {
		t.Fatalf("chmod failed: %v", err)
	}
	if _, err := boundary.File(home, "denied", []byte("x")); err == nil {
		t.Fatalf("expected allocation refusal under a drifted parent mode")
	}
	if len(boundary.records) != 4 {
		t.Errorf("a refused allocation attempts no create and adds no record, got %d", len(boundary.records))
	}
}

var errSentinelConsumer = errors.New("sentinel consumer failure")

func TestCleanupRunsOnErrorCancelAndPanicPaths(t *testing.T) {
	t.Run("error", func(t *testing.T) {
		var facts Facts
		var root string
		run := func() (err error) {
			boundary, _ := newBoundary(t)
			root = boundary.Root().Path()
			defer func() { facts, _ = boundary.Cleanup() }()
			return errSentinelConsumer
		}
		err := run()
		if !errors.Is(err, errSentinelConsumer) {
			t.Fatalf("expected the sentinel consumer error, got %v", err)
		}
		assertCleanedUp(t, facts, root)
	})

	t.Run("cancel", func(t *testing.T) {
		var facts Facts
		var root string
		var observed error
		func() {
			ctx, cancel := context.WithCancel(context.Background())
			boundary, _ := newBoundary(t)
			root = boundary.Root().Path()
			defer func() { facts, _ = boundary.Cleanup() }()
			cancel()
			<-ctx.Done()
			observed = ctx.Err()
		}()
		if !errors.Is(observed, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", observed)
		}
		assertCleanedUp(t, facts, root)
	})

	t.Run("panic", func(t *testing.T) {
		var facts Facts
		var root string
		var recovered any
		func() {
			defer func() { recovered = recover() }()
			boundary, _ := newBoundary(t)
			root = boundary.Root().Path()
			defer func() { facts, _ = boundary.Cleanup() }()
			panic("simulated consumer panic")
		}()
		if recovered != "simulated consumer panic" {
			t.Fatalf("expected the panic to be observed, got %v", recovered)
		}
		assertCleanedUp(t, facts, root)
	})
}

func assertCleanedUp(t *testing.T, facts Facts, root string) {
	t.Helper()
	if !facts.CleanupVerified || !facts.RetentionZero || facts.HarnessInvalid {
		t.Errorf("expected verified cleanup: %+v", facts)
	}
	if !facts.ManifestComplete {
		t.Errorf("expected a complete manifest: %+v", facts)
	}
	if root == "" {
		t.Fatalf("root path was never observed")
	}
	if _, err := os.Lstat(root); !os.IsNotExist(err) {
		t.Errorf("boundary root left behind: %v", err)
	}
}

// TestOpenNeverAdoptsACollidedRootPath forces the collision deterministically
// through the unexported suffix source instead of relying on a probabilistic
// crypto collision.
func TestOpenExactNeverAdoptsACollidedRootPath(t *testing.T) {
	base := t.TempDir()
	foreign := filepath.Join(base, "root")
	if err := os.Mkdir(foreign, dirMode); err != nil {
		t.Fatal(err)
	}
	foreignChild := filepath.Join(foreign, "keep.txt")
	if err := os.WriteFile(foreignChild, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if boundary, err := OpenExact(foreign); err == nil || boundary != nil {
		t.Fatal("existing root must be refused")
	}
	boundary, err := OpenExact(filepath.Join(base, "fresh"))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := boundary.Root().Path(), filepath.Join(base, "fresh"); got != want {
		t.Fatal("Root must bind to the sealed root actually created")
	}
	if len(boundary.records) != 1 {
		t.Fatal("only created root may be counted")
	}
	facts, removed := boundary.Cleanup()
	if !facts.CleanupVerified || facts.NodesAllocated != 1 || facts.NodesRemoved != 1 || removed.Dirs != 1 || removed.Files != 0 {
		t.Fatalf("cleanup: %+v %+v", facts, removed)
	}
	if _, err := os.Lstat(foreign); err != nil {
		t.Errorf("foreign directory removed: %v", err)
	}
	assertBytesUnchanged(t, foreignChild, "keep")
}

func TestCleanupVerificationRequiresRetentionZero(t *testing.T) {
	// On-disk retention failures also set HarnessInvalid. Exercise Cleanup's
	// final fact projection separately so that flag cannot mask a missing
	// RetentionZero requirement on an otherwise complete manifest.
	boundary, home := newBoundary(t)
	defer boundary.Cleanup()
	facts, _ := boundary.cleanupFacts()
	if !facts.ManifestComplete || facts.HarnessInvalid || facts.NodesAllocated != 4 {
		t.Fatalf("expected a complete four-node manifest: %+v", facts)
	}
	// Three children can be absent while the manifest root is still retained.
	for _, entry := range boundary.records[1:] {
		if err := os.Remove(entry.path); err != nil {
			t.Fatal(err)
		}
		facts.NodesAbsentAfter++
	}
	if _, err := os.Lstat(home.Path()); err != nil {
		t.Fatal("manifest root must still be retained")
	}
	facts = boundary.finishCleanupFacts(facts)
	if !facts.ManifestComplete || facts.HarnessInvalid || facts.RetentionZero || facts.CleanupVerified {
		t.Fatalf("complete manifest with retained root must not verify cleanup: %+v", facts)
	}
	// The same manifest verifies once every node is actually absent.
	if err := os.Remove(home.Path()); err != nil {
		t.Fatal(err)
	}
	facts.NodesAbsentAfter++
	facts = boundary.finishCleanupFacts(facts)
	if !facts.RetentionZero || !facts.CleanupVerified {
		t.Fatalf("fully absent complete manifest should verify cleanup: %+v", facts)
	}
}

func TestIncompleteManifestNeverReportsVerifiedCleanup(t *testing.T) {
	t.Run("pending record absent", func(t *testing.T) {
		boundary, home := newBoundary(t)
		// Simulate an interruption between register and the create attempt.
		if _, err := boundary.register(filepath.Join(home.Path(), "pending"), home.index, kindFile); err != nil {
			t.Fatalf("register failed: %v", err)
		}

		facts, _ := boundary.Cleanup()

		if facts.ManifestComplete {
			t.Errorf("an in-flight manifest must not report complete: %+v", facts)
		}
		if !facts.RetentionZero {
			t.Errorf("an absent pending node counts as verified absent: %+v", facts)
		}
		if facts.CleanupVerified {
			t.Errorf("an incomplete manifest must never report verified cleanup: %+v", facts)
		}
	})

	t.Run("pending record exists", func(t *testing.T) {
		boundary, home := newBoundary(t)
		pending := filepath.Join(home.Path(), "pending")
		if _, err := boundary.register(pending, home.index, kindFile); err != nil {
			t.Fatalf("register failed: %v", err)
		}
		if err := os.WriteFile(pending, []byte("interrupted"), 0o600); err != nil {
			t.Fatalf("failed to create the pending node: %v", err)
		}

		facts, _ := boundary.Cleanup()

		if facts.ManifestComplete || facts.CleanupVerified {
			t.Errorf("interrupted allocation must fail closed: %+v", facts)
		}
		if !facts.HarnessInvalid {
			t.Errorf("an unsealed existing node must flag harness invalid: %+v", facts)
		}
		if _, err := os.Lstat(pending); err != nil {
			t.Errorf("an unsealed node must never be removed: %v", err)
		}
	})
}

func TestNodeBoundRefusesCreationAtTheLimit(t *testing.T) {
	boundary, err := OpenExact(filepath.Join(t.TempDir(), "bound"))
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	for index := 0; index < maxNodes-1; index++ {
		if _, err := boundary.File(boundary.Root(), "n"+strconv.Itoa(index), nil); err != nil {
			t.Fatalf("allocation %d failed below the bound: %v", index, err)
		}
	}
	if len(boundary.records) != maxNodes {
		t.Fatalf("expected exactly %d records at the bound, got %d", maxNodes, len(boundary.records))
	}

	overflowName := "one_over"
	if _, err := boundary.File(boundary.Root(), overflowName, nil); err == nil {
		t.Fatalf("expected refusal one node over the bound")
	} else {
		var typed *Error
		if !errors.As(err, &typed) || typed.Code() != CodeNodeBound {
			t.Errorf("expected CodeNodeBound, got %v", err)
		}
	}
	overflowPath := filepath.Join(boundary.Root().Path(), overflowName)
	if _, err := os.Lstat(overflowPath); !os.IsNotExist(err) {
		t.Errorf("no node may be created after the bound: %v", err)
	}

	facts, removed := boundary.Cleanup()
	if !facts.CleanupVerified || facts.NodesAllocated != maxNodes {
		t.Errorf("prior manifest-owned nodes must clean correctly: %+v", facts)
	}
	if removed.Files != maxNodes-1 || removed.Dirs != 1 {
		t.Errorf("unexpected removal counts: %+v", removed)
	}
}

func TestUntrackedResidueLeavesResidueAndDirectoryUntouched(t *testing.T) {
	boundary, home := newBoundary(t)
	residue := filepath.Join(home.Path(), "untracked.txt")
	if err := os.WriteFile(residue, []byte("keep"), 0o600); err != nil {
		t.Fatalf("failed to write residue: %v", err)
	}

	facts, removed := boundary.Cleanup()

	if !facts.HarnessInvalid {
		t.Errorf("expected harness invalid on untracked residue: %+v", facts)
	}
	if facts.CleanupVerified || facts.RetentionZero {
		t.Errorf("cleanup must not report verified: %+v", facts)
	}
	content, err := os.ReadFile(residue)
	if err != nil || string(content) != "keep" {
		t.Errorf("residue must be neither removed nor modified: %q %v", content, err)
	}
	if _, err := os.Lstat(home.Path()); err != nil {
		t.Errorf("containing tracked directory must remain: %v", err)
	}
	if removed.Files != 3 || facts.NodesRemoved != 3 {
		t.Errorf("verified nodes removed earlier stay counted: %+v %+v", facts, removed)
	}
}

func TestSymlinkSubstitutionRefusedAndOutsideTargetUntouched(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(outside, []byte("outside"), 0o600); err != nil {
		t.Fatalf("failed to write outside target: %v", err)
	}
	boundary, home := newBoundary(t)
	tracked := filepath.Join(home.Path(), "config.yaml")
	if err := os.Remove(tracked); err != nil {
		t.Fatalf("failed to remove tracked file: %v", err)
	}
	if err := os.Symlink(outside, tracked); err != nil {
		t.Fatalf("failed to create symlink: %v", err)
	}

	facts, _ := boundary.Cleanup()

	if !facts.HarnessInvalid || facts.CleanupVerified {
		t.Errorf("symlink substitution must fail closed: %+v", facts)
	}
	if _, err := os.Lstat(tracked); err != nil {
		t.Errorf("substituted symlink must not be removed: %v", err)
	}
	if content, err := os.ReadFile(outside); err != nil || string(content) != "outside" {
		t.Errorf("outside target must stay untouched: %q %v", content, err)
	}
}

func TestSpecialFileAndDriftRefusals(t *testing.T) {
	cases := map[string]func(t *testing.T, tracked string){
		"fifo": func(t *testing.T, tracked string) {
			if err := os.Remove(tracked); err != nil {
				t.Fatalf("remove failed: %v", err)
			}
			if err := syscall.Mkfifo(tracked, 0o600); err != nil {
				t.Fatalf("mkfifo failed: %v", err)
			}
		},
		"mode": func(t *testing.T, tracked string) {
			if err := os.Chmod(tracked, 0o644); err != nil {
				t.Fatalf("chmod failed: %v", err)
			}
		},
		"identity": func(t *testing.T, tracked string) {
			// The replacement is created while the tracked node still exists,
			// so its inode is guaranteed to differ.
			replacement := tracked + ".replacement"
			if err := os.WriteFile(replacement, []byte("replaced"), 0o600); err != nil {
				t.Fatalf("write failed: %v", err)
			}
			if err := os.Remove(tracked); err != nil {
				t.Fatalf("remove failed: %v", err)
			}
			if err := os.Rename(replacement, tracked); err != nil {
				t.Fatalf("rename failed: %v", err)
			}
		},
		"nlink": func(t *testing.T, tracked string) {
			if err := os.Link(tracked, filepath.Join(t.TempDir(), "hardlink")); err != nil {
				t.Fatalf("link failed: %v", err)
			}
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			boundary, home := newBoundary(t)
			tracked := filepath.Join(home.Path(), "state.db")
			mutate(t, tracked)

			facts, _ := boundary.Cleanup()

			if !facts.HarnessInvalid || facts.CleanupVerified {
				t.Errorf("%s drift must fail closed: %+v", name, facts)
			}
			if _, err := os.Lstat(tracked); err != nil {
				t.Errorf("%s drift node must not be removed: %v", name, err)
			}
		})
	}
}

// specialModeBits enumerates every non-empty combination of the three mode
// bits that live outside os.FileMode.Perm(). A classifier that compares only
// permission bits accepts all seven of them.
func specialModeBits() map[string]os.FileMode {
	return map[string]os.FileMode{
		"setuid":               os.ModeSetuid,
		"setgid":               os.ModeSetgid,
		"sticky":               os.ModeSticky,
		"setuid|setgid":        os.ModeSetuid | os.ModeSetgid,
		"setuid|sticky":        os.ModeSetuid | os.ModeSticky,
		"setgid|sticky":        os.ModeSetgid | os.ModeSticky,
		"setuid|setgid|sticky": os.ModeSetuid | os.ModeSetgid | os.ModeSticky,
	}
}

// TestAcceptModeIsTheSingleModeDecision pins the pure classifier that both the
// path and the descriptor classification share. Every accepted node carries the
// exact mode it was allocated with; every other mode, including the three bits
// outside the permission bits, is refused without touching a filesystem.
func TestAcceptModeIsTheSingleModeDecision(t *testing.T) {
	kinds := map[string]struct {
		kind     nodeKind
		accepted os.FileMode
	}{
		"dir":    {kind: kindDir, accepted: os.ModeDir | dirMode},
		"opaque": {kind: kindOpaque, accepted: os.ModeDir | dirMode},
		"file":   {kind: kindFile, accepted: fileMode},
	}
	for kindName, subject := range kinds {
		t.Run(kindName, func(t *testing.T) {
			if !acceptMode(subject.accepted, subject.kind) {
				t.Fatalf("the allocation-time mode %v must be accepted", subject.accepted)
			}
			for bitName, bits := range specialModeBits() {
				if acceptMode(subject.accepted|bits, subject.kind) {
					t.Errorf("%s must be refused on an otherwise accepted node", bitName)
				}
			}
			for shapeName, mode := range map[string]os.FileMode{
				"group permission": subject.accepted | 0o040,
				"world permission": subject.accepted | 0o004,
				"owner execute":    subject.accepted&^os.ModeDir | 0o100,
				"no permission":    subject.accepted &^ os.ModePerm,
				"flipped type":     subject.accepted ^ os.ModeDir,
				"symlink":          os.ModeSymlink | subject.accepted.Perm(),
				"named pipe":       os.ModeNamedPipe | subject.accepted.Perm(),
				"socket":           os.ModeSocket | subject.accepted.Perm(),
				"device":           os.ModeDevice | subject.accepted.Perm(),
				"irregular":        os.ModeIrregular | subject.accepted.Perm(),
			} {
				if mode == subject.accepted {
					t.Fatalf("%s is not a drift from the accepted mode", shapeName)
				}
				if acceptMode(mode, subject.kind) {
					t.Errorf("%s must be refused", shapeName)
				}
			}
		})
	}
	for _, mode := range []os.FileMode{os.ModeDir | dirMode, fileMode} {
		if acceptMode(mode, nodeKind(200)) {
			t.Errorf("an unknown kind must be refused whatever the mode is")
		}
	}
}

// TestSpecialModeBitDriftFailsClosedOnDisk exercises the same refusal on a real
// filesystem: cleanup refuses drifted files and directories, and File refuses
// allocation under a drifted parent. Platforms that refuse or silently clear
// the bit for an unprivileged owner cannot establish the case, so it is skipped
// rather than asserted weakly.
func TestSpecialModeBitDriftFailsClosedOnDisk(t *testing.T) {
	bits := map[string]os.FileMode{
		"setuid": os.ModeSetuid,
		"setgid": os.ModeSetgid,
		"sticky": os.ModeSticky,
	}
	for name, bit := range bits {
		t.Run("file_"+name, func(t *testing.T) {
			boundary, err := OpenExact(filepath.Join(t.TempDir(), "special"))
			if err != nil {
				t.Fatalf("Open failed: %v", err)
			}
			node, err := boundary.File(boundary.Root(), "candidate", nil)
			if err != nil {
				t.Fatalf("File failed: %v", err)
			}
			file, err := os.OpenFile(node.Path(), os.O_WRONLY, 0)
			if err != nil {
				t.Fatalf("a sealed node must open before the drift: %v", err)
			}
			if _, err := file.Write([]byte("staged bytes")); err != nil {
				t.Fatalf("write failed: %v", err)
			}
			if err := file.Close(); err != nil {
				t.Fatalf("close failed: %v", err)
			}
			establishDrift(t, node.Path(), fileMode|bit, bit)

			assertBytesUnchanged(t, node.Path(), "staged bytes")

			facts, removed := boundary.Cleanup()
			if !facts.HarnessInvalid || facts.CleanupVerified {
				t.Errorf("a %s drift must fail closed: %+v", name, facts)
			}
			if removed.Files != 0 || facts.NodesRemoved != 0 {
				t.Errorf("a drifted artifact must not be removed: %+v %+v", removed, facts)
			}
			assertBytesUnchanged(t, node.Path(), "staged bytes")
		})
		t.Run("directory_"+name, func(t *testing.T) {
			boundary, err := OpenExact(filepath.Join(t.TempDir(), "special"))
			if err != nil {
				t.Fatalf("Open failed: %v", err)
			}
			home := boundary.Root()
			establishDrift(t, home.Path(), dirMode|bit, bit)

			if _, err := boundary.File(home, "late", nil); err == nil {
				t.Errorf("allocation under a %s-drifted parent must fail closed", name)
			}
			facts, removed := boundary.Cleanup()
			if !facts.HarnessInvalid || facts.CleanupVerified {
				t.Errorf("a %s drift must fail closed: %+v", name, facts)
			}
			if removed.Dirs != 0 || facts.NodesRemoved != 0 {
				t.Errorf("a drifted directory must not be removed: %+v %+v", removed, facts)
			}
			if _, err := os.Lstat(home.Path()); err != nil {
				t.Errorf("a drifted directory must stay in place: %v", err)
			}
		})
	}
}

// establishDrift applies an exact mode drift and proves it took effect, so the
// assertions that follow can never pass against an unchanged node.
func establishDrift(t *testing.T, path string, mode, bit os.FileMode) {
	t.Helper()
	if err := os.Chmod(path, mode); err != nil {
		t.Skipf("this platform refuses the mode drift: %v", err)
	}
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("lstat failed: %v", err)
	}
	if info.Mode()&bit == 0 {
		t.Skipf("this filesystem cleared the drifted bit: %v", info.Mode())
	}
}

func assertBytesUnchanged(t *testing.T, path, want string) {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil || string(content) != want {
		t.Errorf("a refused node must keep its bytes: %q %v", content, err)
	}
}

func TestParentChainRevalidationFailsClosed(t *testing.T) {
	boundary, home := newBoundary(t)
	moved := home.Path() + "_moved"
	if err := os.Rename(home.Path(), moved); err != nil {
		t.Fatalf("rename failed: %v", err)
	}
	if err := os.Mkdir(home.Path(), dirMode); err != nil {
		t.Fatalf("mkdir failed: %v", err)
	}

	if _, err := boundary.File(home, "late", []byte("x")); err == nil {
		t.Errorf("allocation under a drifted parent must fail closed")
	}
	facts, _ := boundary.Cleanup()
	if !facts.HarnessInvalid || facts.CleanupVerified {
		t.Errorf("parent-chain drift must fail closed: %+v", facts)
	}
	if _, err := os.Lstat(home.Path()); err != nil {
		t.Errorf("foreign directory at a tracked path must not be removed: %v", err)
	}
}

func TestInvalidNamesRejected(t *testing.T) {
	boundary, home := newBoundary(t)
	defer func() { _, _ = boundary.Cleanup() }()

	for _, name := range []string{
		"", ".", "..", "a/b", "/abs", "nested/../escape",
		string([]byte{'a', 0, 'b'}), strings.Repeat("n", maxNameBytes+1),
	} {
		if _, err := boundary.File(home, name, nil); err == nil {
			t.Errorf("expected rejection for name %q", name)
		}
		if _, err := boundary.OpaqueUnit(home, name); err == nil {
			t.Errorf("expected rejection for dir name %q", name)
		}
	}
}

func TestFactsProjectionKeySetIsExactlyNine(t *testing.T) {
	raw, err := json.Marshal(Facts{})
	if err != nil {
		t.Fatalf("marshal failed: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal failed: %v", err)
	}
	want := []string{
		"boundary_absent_after", "boundary_allocated", "boundary_cleanup_verified",
		"boundary_harness_invalid", "boundary_manifest_complete", "boundary_nodes_allocated",
		"boundary_nodes_removed", "boundary_opaque_units", "boundary_retention_zero",
	}
	want[0] = "boundary_nodes_absent_after"
	sort.Strings(want)
	got := make([]string, 0, len(decoded))
	for key := range decoded {
		got = append(got, key)
	}
	sort.Strings(got)
	if len(got) != 9 || strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("boundary projection key set mismatch:\n got %v\nwant %v", got, want)
	}
}

func TestBoundaryAndNodeRedactPointerAndValueForms(t *testing.T) {
	boundary, home := newBoundary(t)
	defer func() { _, _ = boundary.Cleanup() }()

	sentinels := []string{boundary.Root().Path(), home.Path(), t.Name()}
	renders := map[string]string{
		"ptr %v":         fmt.Sprintf("%v", boundary),
		"ptr %+v":        fmt.Sprintf("%+v", boundary),
		"ptr %#v":        fmt.Sprintf("%#v", boundary),
		"ptr %s":         fmt.Sprintf("%s", boundary),
		"value %v":       fmt.Sprintf("%v", *boundary),
		"value %+v":      fmt.Sprintf("%+v", *boundary),
		"value %#v":      fmt.Sprintf("%#v", *boundary),
		"value %s":       fmt.Sprintf("%s", *boundary),
		"node ptr %v":    fmt.Sprintf("%v", home),
		"node ptr %+v":   fmt.Sprintf("%+v", home),
		"node ptr %#v":   fmt.Sprintf("%#v", home),
		"node value %v":  fmt.Sprintf("%v", *home),
		"node value %+v": fmt.Sprintf("%+v", *home),
		"node value %#v": fmt.Sprintf("%#v", *home),
		"node value %s":  fmt.Sprintf("%s", *home),
	}
	for label, rendered := range renders {
		if rendered != redacted {
			t.Errorf("%s must render redacted, got %q", label, rendered)
		}
		for _, sentinel := range sentinels {
			if sentinel != "" && strings.Contains(rendered, sentinel) {
				t.Errorf("%s leaked %q", label, sentinel)
			}
		}
	}

	for label, value := range map[string]any{
		"boundary ptr":   boundary,
		"boundary value": *boundary,
		"node ptr":       home,
		"node value":     *home,
	} {
		if raw, err := json.Marshal(value); err == nil {
			t.Errorf("%s must refuse serialization, got %s", label, raw)
		} else {
			var failure *Error
			if !errors.As(err, &failure) || failure.Code() != CodeNotSerializable ||
				failure.Error() != string(CodeNotSerializable) {
				t.Errorf("%s must return only the safe serialization code: %v", label, err)
			}
		}
	}
}

func TestFactsRemainSerializable(t *testing.T) {
	raw, err := json.Marshal(Facts{NodesAllocated: 5})
	if err != nil {
		t.Fatalf("Facts must stay serializable: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal failed: %v", err)
	}
	if len(decoded) != 9 {
		t.Errorf("expected exactly nine boundary fields, got %d", len(decoded))
	}
}

func TestSourceCarriesNoForbiddenPrimitivesOrIdentifiers(t *testing.T) {
	raw, err := os.ReadFile(sourceFile)
	if err != nil {
		t.Fatalf("failed to read package source: %v", err)
	}
	source := string(raw)

	for _, forbidden := range []string{
		"filepath.Walk", "filepath.Glob", "os.ReadDir", "ReadDir(", "RemoveAll",
		"ioutil.", "sort.", "go func", "\tgo ",
	} {
		if strings.Contains(source, forbidden) {
			t.Errorf("package source must not contain %q", forbidden)
		}
	}
	if !strings.Contains(source, "for index := len(boundary.records) - 1; index >= 0; index--") {
		t.Errorf("cleanup must iterate the manifest in strict reverse allocation order")
	}
	for _, token := range []string{"cleanup_verified", "retention_zero"} {
		cursor := 0
		for {
			at := strings.Index(source[cursor:], token)
			if at < 0 {
				break
			}
			at += cursor
			if at < len("boundary_") || source[at-len("boundary_"):at] != "boundary_" {
				t.Errorf("bare %q identifier is forbidden in this package", token)
			}
			cursor = at + len(token)
		}
	}
}

func TestExportedSurfaceHasNoRawCreateEscape(t *testing.T) {
	fileSet := token.NewFileSet()
	parsed, err := parser.ParseFile(fileSet, sourceFile, nil, 0)
	if err != nil {
		t.Fatalf("parse failed: %v", err)
	}
	exported := map[string]bool{}
	for _, decl := range parsed.Decls {
		switch typed := decl.(type) {
		case *ast.FuncDecl:
			if typed.Recv == nil && typed.Name.IsExported() {
				exported[typed.Name.Name] = true
			}
		case *ast.GenDecl:
			for _, spec := range typed.Specs {
				switch named := spec.(type) {
				case *ast.TypeSpec:
					if named.Name.IsExported() {
						exported[named.Name.Name] = true
					}
				case *ast.ValueSpec:
					for _, name := range named.Names {
						if name.IsExported() {
							exported[name.Name] = true
						}
					}
				}
			}
		}
	}
	want := map[string]bool{
		"OpenExact": true, "Code": true, "Error": true, "Boundary": true, "Node": true,
		"Facts": true, "Removed": true, "CodeInvalidName": true, "CodeInvalidBase": true,
		"CodeAllocationFailed": true, "CodeParentChain": true, "CodeIdentity": true,
		"CodeNodeBound": true, "CodeNotSerializable": true,
	}
	for name := range exported {
		if !want[name] {
			t.Errorf("unexpected exported symbol %q: no raw create or removal helper may escape", name)
		}
	}
	for name := range want {
		if !exported[name] {
			t.Errorf("expected exported symbol %q is missing", name)
		}
	}
}

func TestFileIsATransparentNode(t *testing.T) {
	boundary, err := OpenExact(filepath.Join(t.TempDir(), "staged"))
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	artifact, err := boundary.File(boundary.Root(), "candidate", nil)
	if err != nil {
		t.Fatalf("File failed: %v", err)
	}

	info, err := os.Lstat(artifact.Path())
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != fileMode {
		t.Fatalf("file must be an owner-only regular file: %v %v", info, err)
	}
	if info.Size() != 0 {
		t.Errorf("a file starts empty, got %d bytes", info.Size())
	}

	// Filling the artifact must not disturb its sealed identity.
	file, err := os.OpenFile(artifact.Path(), os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		t.Fatalf("failed to fill the file: %v", err)
	}
	if _, err := file.Write([]byte("staged bytes")); err != nil {
		t.Fatalf("write failed: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("close failed: %v", err)
	}

	facts, removed := boundary.Cleanup()
	if !facts.CleanupVerified || !facts.RetentionZero || facts.HarnessInvalid {
		t.Errorf("a filled file must still verify: %+v", facts)
	}
	if facts.NodesAllocated != 2 || facts.NodesRemoved != 2 || facts.NodesAbsentAfter != 2 {
		t.Errorf("files join the normal manifest counts: %+v", facts)
	}
	if removed.Files != 1 || removed.Dirs != 1 {
		t.Errorf("unexpected removal counts: %+v", removed)
	}
	if facts.OpaqueUnits != 0 {
		t.Errorf("a file is not an opaque unit: %+v", facts)
	}
}

func TestFileIdentityDriftFailsClosed(t *testing.T) {
	boundary, err := OpenExact(filepath.Join(t.TempDir(), "staged"))
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	artifact, err := boundary.File(boundary.Root(), "backup", nil)
	if err != nil {
		t.Fatalf("File failed: %v", err)
	}
	// The replacement is created while the sealed artifact still exists, so
	// its inode is guaranteed to differ.
	replacement := artifact.Path() + ".replacement"
	if err := os.WriteFile(replacement, []byte("replaced"), 0o600); err != nil {
		t.Fatalf("replace failed: %v", err)
	}
	if err := os.Remove(artifact.Path()); err != nil {
		t.Fatalf("remove failed: %v", err)
	}
	if err := os.Rename(replacement, artifact.Path()); err != nil {
		t.Fatalf("rename failed: %v", err)
	}

	facts, _ := boundary.Cleanup()
	if !facts.HarnessInvalid || facts.CleanupVerified {
		t.Errorf("a replaced file must fail closed: %+v", facts)
	}
	if _, err := os.Lstat(artifact.Path()); err != nil {
		t.Errorf("a drifted node must not be removed: %v", err)
	}
}

func TestFileCleanupBindsToTheAllocationTimeSeal(t *testing.T) {
	boundary, err := OpenExact(filepath.Join(t.TempDir(), "sealed"))
	if err != nil {
		t.Fatal(err)
	}
	node, err := boundary.File(boundary.Root(), "candidate", []byte("staged"))
	if err != nil {
		t.Fatal(err)
	}
	replacement := node.Path() + ".replacement"
	if err := os.WriteFile(replacement, []byte("foreign"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, node.Path()); err != nil {
		t.Fatal(err)
	}
	facts, removed := boundary.Cleanup()
	if !facts.HarnessInvalid || facts.CleanupVerified || removed.Files != 0 || removed.Dirs != 0 {
		t.Fatalf("same-shape replacement accepted: %+v %+v", facts, removed)
	}
	assertBytesUnchanged(t, node.Path(), "foreign")
	if err := os.Remove(node.Path()); err != nil {
		t.Fatal(err)
	}
	if facts, _ := boundary.Cleanup(); !facts.CleanupVerified {
		t.Fatalf("remaining nodes must clean: %+v", facts)
	}
	if _, err := boundary.File(boundary.Root(), "late", nil); err == nil {
		t.Error("removed boundary accepted allocation")
	}
}

func TestAllocationRejectsForeignAndNonDirectoryParents(t *testing.T) {
	first, err := OpenExact(filepath.Join(t.TempDir(), "first"))
	if err != nil {
		t.Fatal(err)
	}
	defer first.Cleanup()
	second, err := OpenExact(filepath.Join(t.TempDir(), "second"))
	if err != nil {
		t.Fatal(err)
	}
	defer second.Cleanup()
	plain, err := second.File(second.Root(), "plain", nil)
	if err != nil {
		t.Fatal(err)
	}
	unit, err := second.OpaqueUnit(second.Root(), "cache")
	if err != nil {
		t.Fatal(err)
	}
	for name, parent := range map[string]*Node{"foreign": second.Root(), "file": plain, "opaque": unit, "nil": nil} {
		t.Run(name, func(t *testing.T) {
			before := len(first.records)
			if _, err := first.File(parent, "candidate", nil); err == nil {
				t.Error("invalid parent accepted")
			}
			if _, err := first.OpaqueUnit(parent, "candidate"); err == nil {
				t.Error("invalid opaque parent accepted")
			}
			if len(first.records) != before {
				t.Error("refusal changed manifest")
			}
		})
	}
	for _, parent := range []*Node{plain, unit, nil} {
		if _, err := second.File(parent, "candidate", nil); err == nil {
			t.Error("own non-directory parent accepted")
		}
	}
}

func TestCleanupRefusesForeignRootAcrossPathABA(t *testing.T) {
	outer := t.TempDir()
	base := filepath.Join(outer, "install")
	if err := os.Mkdir(base, 0o700); err != nil {
		t.Fatal(err)
	}
	boundary, err := OpenExact(filepath.Join(base, "boundary"))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"candidate", "backup"} {
		if _, err := boundary.File(boundary.Root(), name, []byte("sentinel")); err != nil {
			t.Fatal(err)
		}
	}
	moved := filepath.Join(outer, "moved")
	if err := os.Rename(base, moved); err != nil {
		t.Fatal(err)
	}
	foreignRoot := filepath.Join(base, "boundary")
	if err := os.MkdirAll(foreignRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"candidate", "backup", "foreign"} {
		if err := os.WriteFile(filepath.Join(foreignRoot, name), []byte("foreign"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	facts, removed := boundary.Cleanup()
	if !facts.HarnessInvalid || facts.CleanupVerified || facts.RetentionZero || facts.NodesRemoved != 0 || removed.Files != 0 || removed.Dirs != 0 {
		t.Fatalf("foreign replacement accepted: %+v %+v", facts, removed)
	}
	for _, name := range []string{"candidate", "backup", "foreign"} {
		assertBytesUnchanged(t, filepath.Join(foreignRoot, name), "foreign")
	}
	for _, name := range []string{"candidate", "backup"} {
		assertBytesUnchanged(t, filepath.Join(moved, "boundary", name), "sentinel")
	}
	foreignBase := filepath.Join(outer, "foreign")
	if err := os.Rename(base, foreignBase); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(moved, base); err != nil {
		t.Fatal(err)
	}
	facts, removed = boundary.Cleanup()
	if !facts.CleanupVerified || !facts.RetentionZero || facts.HarnessInvalid || facts.NodesAllocated != 3 || facts.NodesRemoved != 3 || facts.NodesAbsentAfter != 3 || removed.Files != 2 || removed.Dirs != 1 {
		t.Fatalf("restored cleanup: %+v %+v", facts, removed)
	}
	if _, err := os.Lstat(boundary.Root().Path()); !os.IsNotExist(err) {
		t.Error("owned boundary survived cleanup")
	}
	assertBytesUnchanged(t, filepath.Join(foreignBase, "boundary", "foreign"), "foreign")
}

func TestCleanupRefusesIdentityDrift(t *testing.T) {
	for _, testCase := range []struct {
		name   string
		mutate func(*testing.T, string, *Boundary, *Node) string
	}{
		{
			name: "root mode drift",
			mutate: func(t *testing.T, _ string, boundary *Boundary, _ *Node) string {
				t.Helper()
				if err := os.Chmod(boundary.Root().Path(), 0o755); err != nil {
					t.Fatal(err)
				}
				return boundary.Root().Path()
			},
		},
		{
			name: "staged symlink substitution",
			mutate: func(t *testing.T, base string, _ *Boundary, staged *Node) string {
				t.Helper()
				outside := filepath.Join(base, "outside")
				if err := os.WriteFile(outside, []byte("outside"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(staged.Path()); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(outside, staged.Path()); err != nil {
					t.Fatal(err)
				}
				return staged.Path()
			},
		},
		{
			name: "staged same-shape inode substitution",
			mutate: func(t *testing.T, _ string, _ *Boundary, staged *Node) string {
				t.Helper()
				// The replacement is created while the staged node still
				// exists, so its inode is guaranteed to differ.
				replacement := staged.Path() + ".replacement"
				if err := os.WriteFile(replacement, []byte("foreign"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(staged.Path()); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(replacement, staged.Path()); err != nil {
					t.Fatal(err)
				}
				return staged.Path()
			},
		},
		{
			name: "staged mode drift",
			mutate: func(t *testing.T, _ string, _ *Boundary, staged *Node) string {
				t.Helper()
				if err := os.Chmod(staged.Path(), 0o644); err != nil {
					t.Fatal(err)
				}
				return staged.Path()
			},
		},
		{
			name: "staged link-count drift",
			mutate: func(t *testing.T, base string, _ *Boundary, staged *Node) string {
				t.Helper()
				if err := os.Link(staged.Path(), filepath.Join(base, "foreign-link")); err != nil {
					t.Fatal(err)
				}
				return staged.Path()
			},
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			base := t.TempDir()
			boundary, err := OpenExact(filepath.Join(base, "identity-refusal"))
			if err != nil {
				t.Fatalf("Open failed: %v", err)
			}
			staged, err := boundary.File(boundary.Root(), "candidate", nil)
			if err != nil {
				t.Fatalf("File failed: %v", err)
			}
			mustSurvive := testCase.mutate(t, base, boundary, staged)

			facts, removed := boundary.Cleanup()
			if !facts.HarnessInvalid || facts.CleanupVerified || facts.RetentionZero ||
				facts.NodesRemoved != 0 || removed.Files != 0 || removed.Dirs != 0 {
				t.Fatalf("identity drift did not fail closed: %+v removed=%+v", facts, removed)
			}
			if _, err := os.Lstat(mustSurvive); err != nil {
				t.Fatalf("refused node was modified: %v", err)
			}
		})
	}

	t.Run("nested parent-chain drift", func(t *testing.T) {
		base := t.TempDir()
		boundary, err := OpenExact(filepath.Join(base, "parent-refusal"))
		if err != nil {
			t.Fatalf("Open failed: %v", err)
		}
		directory := boundary.Root()
		child, err := boundary.File(directory, "child", []byte("sentinel"))
		if err != nil {
			t.Fatalf("File failed: %v", err)
		}
		if err := os.Chmod(directory.Path(), 0o755); err != nil {
			t.Fatal(err)
		}

		facts, removed := boundary.Cleanup()
		if !facts.HarnessInvalid || facts.CleanupVerified || facts.RetentionZero ||
			facts.NodesRemoved != 0 || removed.Files != 0 || removed.Dirs != 0 {
			t.Fatalf("parent-chain drift did not fail closed: %+v removed=%+v", facts, removed)
		}
		if _, err := os.Lstat(child.Path()); err != nil {
			t.Fatalf("child below a refused parent was modified: %v", err)
		}
	})
}

func TestCleanupOwnsOpaqueUnits(t *testing.T) {
	boundary, unit := newOpaqueBoundary(t)
	facts, removed := boundary.Cleanup()
	if !facts.CleanupVerified || !facts.RetentionZero || facts.HarnessInvalid || facts.OpaqueUnits != 1 || facts.NodesRemoved != 2 || removed.Files != 0 || removed.Dirs != 2 {
		t.Fatalf("opaque cleanup: %+v %+v", facts, removed)
	}
	if _, err := os.Lstat(unit.Path()); !os.IsNotExist(err) {
		t.Error("opaque unit survived cleanup")
	}
}
