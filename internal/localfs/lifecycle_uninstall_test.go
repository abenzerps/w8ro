package localfs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func removalFixture(t *testing.T) (string, *LifecycleLease) {
	t.Helper()
	home := pathScratch(t)
	lease, err := LockLifecycle(context.Background(), home)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lease.Close() })
	return home, lease
}
func TestLifecycleRemovalForeignBoundaryAndLock(t *testing.T) {
	home, lease := removalFixture(t)
	names := []string{previousName, previousNewName, "..w8ro.txn.tmp-" + strings.Repeat("b", 32), ".w8ro.stage.fixture", ".w8ro-maintenance.fixture", ".w8ro.stage.", "..w8ro.txn.tmp-invalid", "foreign"}
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(home, ".local/bin", name), []byte("sentinel"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	plan, err := lease.PlanRemoval(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for plan.Remaining() > 0 {
		if _, err := plan.RemoveNext(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	for index, name := range names {
		_, err := os.Lstat(filepath.Join(home, ".local/bin", name))
		if (index < 4) != os.IsNotExist(err) {
			t.Fatalf("boundary %s %v", name, err)
		}
	}
	if other, err := LockLifecycle(context.Background(), home); err == nil {
		other.Close()
		t.Fatal("second lease before unlink")
	}
	if err := plan.RemoveLock(context.Background()); err != nil {
		t.Fatal(err)
	}
	next, err := LockLifecycle(context.Background(), home)
	if err != nil {
		t.Fatal("new inode after final mutation", err)
	}
	defer next.Close()
	if err := lease.validate(context.Background()); err == nil {
		t.Fatal("retired lease used new lock inode")
	}
}
func TestLifecycleRemovalRejectsUnsafeBeforeMutation(t *testing.T) {
	for _, kind := range []string{"symlink", "hardlink", "mode", "directory", "fifo", "bootstrap-link", "bootstrap-child-link", "bootstrap-child-mode", "bootstrap-file", "bootstrap-foreign-mode"} {
		t.Run(kind, func(t *testing.T) {
			home, lease := removalFixture(t)
			bin := filepath.Join(home, ".local/bin")
			safe := filepath.Join(bin, previousName)
			if err := os.WriteFile(safe, []byte("safe"), 0600); err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(bin, previousNewName)
			switch kind {
			case "symlink":
				if err := os.Symlink(safe, target); err != nil {
					t.Fatal(err)
				}
			case "hardlink":
				if err := os.Link(safe, target); err != nil {
					t.Fatal(err)
				}
			case "mode":
				mustWrite(t, target, 0644, nil)
			case "directory":
				if err := os.Mkdir(target, 0700); err != nil {
					t.Fatal(err)
				}
			case "fifo":
				if err := unix.Mkfifo(target, 0600); err != nil {
					t.Fatal(err)
				}
			default:
				root := filepath.Join(home, ".w8ro-install.fixture")
				if kind == "bootstrap-link" {
					if err := os.Symlink(bin, root); err != nil {
						t.Fatal(err)
					}
				} else if kind == "bootstrap-file" {
					if err := os.WriteFile(root, nil, 0600); err != nil {
						t.Fatal(err)
					}
				} else {
					if err := os.Mkdir(root, 0700); err != nil {
						t.Fatal(err)
					}
					if kind == "bootstrap-child-link" {
						if err := os.Symlink(safe, filepath.Join(root, "child")); err != nil {
							t.Fatal(err)
						}
					} else if kind == "bootstrap-child-mode" {
						mustWrite(t, filepath.Join(root, "child"), 0644, nil)
					} else {
						if err := os.Chmod(root, 0777); err != nil {
							t.Fatal(err)
						}
					}
				}
			}
			if _, err := lease.PlanRemoval(context.Background()); err == nil {
				t.Fatal("unsafe plan admitted")
			}
			raw, err := os.ReadFile(safe)
			if err != nil || string(raw) != "safe" {
				t.Fatal("preflight deleted safe file")
			}
		})
	}
}
func TestLifecycleRemovalNestedAndDrift(t *testing.T) {
	for _, kind := range []string{"success", "replace-file", "replace-parent", "new-child"} {
		t.Run(kind, func(t *testing.T) {
			home, lease := removalFixture(t)
			root := filepath.Join(home, ".w8ro-install.fixture")
			nested := filepath.Join(root, "nested")
			if err := os.MkdirAll(nested, 0700); err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(nested, "binary")
			if err := os.WriteFile(file, []byte("sentinel"), 0700); err != nil {
				t.Fatal(err)
			}
			plan, err := lease.PlanRemoval(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			switch kind {
			case "replace-file":
				if err := os.Rename(file, file+".saved"); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(file, []byte("foreign"), 0700); err != nil {
					t.Fatal(err)
				}
			case "replace-parent":
				if err := os.Rename(nested, nested+".saved"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(nested+".saved", nested); err != nil {
					t.Fatal(err)
				}
			case "new-child":
				if err := os.WriteFile(filepath.Join(nested, "foreign"), []byte("foreign"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			for plan.Remaining() > 0 {
				_, err = plan.RemoveNext(context.Background())
				if err != nil {
					break
				}
			}
			if (err == nil) != (kind == "success") {
				t.Fatalf("drift %s: %v", kind, err)
			}
			if kind == "new-child" {
				raw, e := os.ReadFile(filepath.Join(nested, "foreign"))
				if e != nil || string(raw) != "foreign" {
					t.Fatal("unplanned child removed")
				}
			}
		})
	}
}
func TestLifecycleRemovalUnlinkSyncFaultAndRetry(t *testing.T) {
	for _, point := range []string{"before-unlink", "after-unlink", "after-sync"} {
		t.Run(point, func(t *testing.T) {
			home, lease := removalFixture(t)
			path := filepath.Join(home, ".local/bin", previousName)
			if err := os.WriteFile(path, []byte("sentinel"), 0600); err != nil {
				t.Fatal(err)
			}
			plan, err := lease.PlanRemoval(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			var observed []string
			plan.hook = func(name string) error {
				observed = append(observed, name)
				if name == point {
					return errors.New("sentinel fault")
				}
				return nil
			}
			removed, err := plan.RemoveNext(context.Background())
			if err == nil || removed != (point != "before-unlink") {
				t.Fatalf("removed=%v error=%v", removed, err)
			}
			if point == "after-sync" && strings.Join(observed, ",") != "before-unlink,after-unlink,after-sync" {
				t.Fatal("sync order", observed)
			}
			retry, err := lease.PlanRemoval(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			for retry.Remaining() > 0 {
				if _, err := retry.RemoveNext(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatal("retry left file")
			}
		})
	}
}
func TestRemoveLifecycleFishExactAndSnapshot(t *testing.T) {
	for _, kind := range []string{"exact", "changed", "symlink", "drift", "absent"} {
		t.Run(kind, func(t *testing.T) {
			root := pathScratch(t)
			path := filepath.Join(root, "w8ro.fish")
			expected := []byte("SENTINEL_FISH_BLOCK\n")
			if kind != "absent" {
				if err := os.WriteFile(path, expected, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if kind == "changed" {
				if err := os.WriteFile(path, []byte("foreign"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if kind == "symlink" {
				if err := os.Rename(path, path+".target"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(path+".target", path); err != nil {
					t.Fatal(err)
				}
			}
			hook := func(name string) error {
				if kind == "drift" && name == "snapshot" {
					return os.WriteFile(path, []byte("foreign"), 0600)
				}
				return nil
			}
			changed, err := removeLifecyclePathFile(context.Background(), path, expected, hook)
			if changed != (kind == "exact") || (err == nil) != (kind == "exact" || kind == "absent") {
				t.Fatalf("changed=%v err=%v", changed, err)
			}
			if kind == "changed" || kind == "drift" {
				raw, _ := os.ReadFile(path)
				if !bytes.Equal(raw, []byte("foreign")) {
					t.Fatal("foreign fish modified")
				}
			}
		})
	}
}

func TestLifecycleRemovalCancellationClosesSync(t *testing.T) {
	home, lease := removalFixture(t)
	path := filepath.Join(home, ".local/bin", previousName)
	if err := os.WriteFile(path, []byte("sentinel"), 0600); err != nil {
		t.Fatal(err)
	}
	plan, err := lease.PlanRemoval(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	synced := false
	plan.hook = func(point string) error {
		if point == "after-unlink" {
			cancel()
		}
		if point == "after-sync" {
			synced = true
		}
		return nil
	}
	removed, err := plan.RemoveNext(ctx)
	if err != nil || !removed || !synced || ctx.Err() == nil {
		t.Fatalf("removed=%v synced=%v err=%v", removed, synced, err)
	}
}

func TestRemoveLifecyclePathAbsentDirectory(t *testing.T) {
	home := t.TempDir()
	target := filepath.Join(home, ".config", "fish", "conf.d", "w8ro.fish")
	changed, err := RemoveLifecyclePathFile(context.Background(), target, []byte("sentinel\n"))
	if changed || err != nil {
		t.Fatalf("absent fish: %v %v", changed, err)
	}
	if err := os.Mkdir(filepath.Join(home, ".config"), 0700); err != nil {
		t.Fatal(err)
	}
	changed, err = RemoveLifecyclePathFile(context.Background(), target, []byte("sentinel\n"))
	if changed || err != nil {
		t.Fatalf("absent fish tail: %v %v", changed, err)
	}
	if err := os.Symlink(home, filepath.Join(home, ".config", "fish")); err != nil {
		t.Fatal(err)
	}
	if _, err := RemoveLifecyclePathFile(context.Background(), target, []byte("sentinel\n")); err == nil {
		t.Fatal("unsafe symlink hidden by absent tail")
	}
}

func TestLifecycleRemovalBootstrapStreamFIFO(t *testing.T) {
	t.Run("admitted 0600 direct child stream fifo unlinked without blocking", func(t *testing.T) {
		home, lease := removalFixture(t)
		root := filepath.Join(home, ".w8ro-install.fifo1")
		if err := os.Mkdir(root, 0o700); err != nil {
			t.Fatal(err)
		}
		fifoPath := filepath.Join(root, "stream")
		if err := unix.Mkfifo(fifoPath, 0o600); err != nil {
			t.Fatal(err)
		}
		plan, err := lease.PlanRemoval(context.Background())
		if err != nil {
			t.Fatalf("PlanRemoval() with stream FIFO error = %v", err)
		}
		for plan.Remaining() > 0 {
			if _, err := plan.RemoveNext(context.Background()); err != nil {
				t.Fatalf("RemoveNext() error = %v", err)
			}
		}
		if _, err := os.Lstat(root); !os.IsNotExist(err) {
			t.Fatalf("bootstrap dir with stream FIFO still exists: %v", err)
		}
	})

	t.Run("stream fifo ACL failure rejects unlink without removing fifo", func(t *testing.T) {
		home, lease := removalFixture(t)
		root := filepath.Join(home, ".w8ro-install.fifo-acl")
		if err := os.Mkdir(root, 0o700); err != nil {
			t.Fatal(err)
		}
		fifoPath := filepath.Join(root, "stream")
		if err := unix.Mkfifo(fifoPath, 0o600); err != nil {
			t.Fatal(err)
		}
		plan, err := lease.PlanRemoval(context.Background())
		if err != nil {
			t.Fatalf("PlanRemoval() error = %v", err)
		}
		rootFD, err := openAt(context.Background(), lease.chain[lease.homeIndex].fd, ".w8ro-install.fifo-acl", openDirectoryFlags)
		if err != nil {
			t.Fatal(err)
		}
		defer closeDescriptor(rootFD)
		meta, absent, err := metadataAt(context.Background(), rootFD, "stream")
		if err != nil || absent {
			t.Fatalf("metadataAt = %v, absent=%v", err, absent)
		}
		removed, err := plan.unlinkWithACL(context.Background(), rootFD, "stream", meta, func(context.Context, int) error {
			return errors.New("injected fifo ACL")
		})
		if removed || errorCode(err) != CodeRaced {
			t.Fatalf("unlinkWithACL(fifo with ACL) = removed=%v err=%v; want false, raced", removed, err)
		}
		if _, statErr := os.Lstat(fifoPath); statErr != nil {
			t.Fatalf("ACL-rejected stream FIFO was removed: %v", statErr)
		}
	})

	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, root string)
	}{
		{
			name: "wrong name fifo rejected",
			setup: func(t *testing.T, root string) {
				if err := unix.Mkfifo(filepath.Join(root, "other"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "wrong mode stream fifo rejected",
			setup: func(t *testing.T, root string) {
				path := filepath.Join(root, "stream")
				if err := unix.Mkfifo(path, 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(path, 0o644); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "nested stream fifo rejected",
			setup: func(t *testing.T, root string) {
				nested := filepath.Join(root, "sub")
				if err := os.Mkdir(nested, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := unix.Mkfifo(filepath.Join(nested, "stream"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home, lease := removalFixture(t)
			root := filepath.Join(home, ".w8ro-install.fifo-bad")
			if err := os.Mkdir(root, 0o700); err != nil {
				t.Fatal(err)
			}
			tc.setup(t, root)
			if _, err := lease.PlanRemoval(context.Background()); errorCode(err) != CodeTargetUnsafe {
				t.Fatalf("PlanRemoval() = %v; want target_unsafe", err)
			}
		})
	}
}

func TestUpdateLifecyclePathAbsentParentIsTypedNotExist(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, ".config", "zsh", ".zshrc")
	called := false
	_, err := UpdateLifecyclePath(context.Background(), path, "", func(data []byte, _ bool) ([]byte, error) { called = true; return data, nil })
	var typed *Error
	if called || !errors.As(err, &typed) || !errors.Is(err, fs.ErrNotExist) || typed.Code() != CodeParentUnsafe {
		t.Fatalf("absent parent %v callback=%v", err, called)
	}
}

func TestLifecycleRemovalSkipsManyUnrelatedHomeEntries(t *testing.T) {
	home, lease := removalFixture(t)
	const unrelatedCount = uninstallEntryLimit + 4
	regularNames := make([]string, 0, unrelatedCount)
	dirNames := make([]string, 0, 64)
	linkNames := make([]string, 0, 64)
	for i := range unrelatedCount {
		switch {
		case i < 64:
			name := fmt.Sprintf("user-dir-%04d", i)
			if err := os.Mkdir(filepath.Join(home, name), 0o700); err != nil {
				t.Fatal(err)
			}
			dirNames = append(dirNames, name)
		case i < 128:
			name := fmt.Sprintf("user-link-%04d", i)
			if err := os.Symlink("target-absent", filepath.Join(home, name)); err != nil {
				t.Fatal(err)
			}
			linkNames = append(linkNames, name)
		default:
			name := fmt.Sprintf("user-file-%04d", i)
			if err := os.WriteFile(filepath.Join(home, name), []byte("u"), 0o600); err != nil {
				t.Fatal(err)
			}
			regularNames = append(regularNames, name)
		}
	}
	for _, suffix := range []string{"b", "a"} {
		dir := filepath.Join(home, ".w8ro-install."+suffix)
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "child"), []byte("bootstrap-"+suffix), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	plan, err := lease.PlanRemoval(context.Background())
	if err != nil {
		t.Fatalf("PlanRemoval() with >4096 unrelated home entries error = %v", err)
	}
	gotOrder := make([]string, len(plan.entries))
	for i, entry := range plan.entries {
		parts := make([]string, 0, len(entry.parents)+1)
		for _, parent := range entry.parents {
			parts = append(parts, parent.name)
		}
		parts = append(parts, entry.name)
		gotOrder[i] = strings.Join(parts, "/")
	}
	wantOrder := []string{
		".w8ro-install.a/child",
		".w8ro-install.a",
		".w8ro-install.b/child",
		".w8ro-install.b",
	}
	if !slices.Equal(gotOrder, wantOrder) {
		t.Fatalf("bootstrap post-order = %v, want %v", gotOrder, wantOrder)
	}
	for plan.Remaining() > 0 {
		if _, err := plan.RemoveNext(context.Background()); err != nil {
			t.Fatalf("RemoveNext() error = %v", err)
		}
	}
	for _, suffix := range []string{"a", "b"} {
		if _, err := os.Lstat(filepath.Join(home, ".w8ro-install."+suffix)); !os.IsNotExist(err) {
			t.Fatalf("bootstrap .w8ro-install.%s remained: %v", suffix, err)
		}
	}
	for _, name := range dirNames {
		info, err := os.Lstat(filepath.Join(home, name))
		if err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
			t.Fatalf("unrelated dir %s altered: info=%v err=%v", name, info, err)
		}
	}
	for _, name := range linkNames {
		linkPath := filepath.Join(home, name)
		info, err := os.Lstat(linkPath)
		if err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("unrelated symlink %s altered: info=%v err=%v", name, info, err)
		}
		target, err := os.Readlink(linkPath)
		if err != nil || target != "target-absent" {
			t.Fatalf("unrelated symlink %s target = %q err=%v, want %q", name, target, err, "target-absent")
		}
	}
	for i, name := range regularNames {
		path := filepath.Join(home, name)
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || info.Size() != 1 || info.Mode().Perm() != 0o600 {
			t.Fatalf("unrelated file %s altered: info=%v err=%v", name, info, err)
		}
		if i == 0 || i == len(regularNames)-1 {
			raw, readErr := os.ReadFile(path)
			if readErr != nil || !bytes.Equal(raw, []byte("u")) {
				t.Fatalf("unrelated file %s bytes altered: %q %v", name, raw, readErr)
			}
		}
	}
}

func TestLifecycleRemovalSkipsManyUnrelatedBinEntriesAndPreservesOrder(t *testing.T) {
	home, lease := removalFixture(t)
	bin := filepath.Join(home, ".local/bin")
	const unrelatedCount = uninstallEntryLimit + 4
	unrelatedFiles := make([]string, 0, unrelatedCount)
	unrelatedLinks := make([]string, 0, 64)
	for i := range unrelatedCount {
		if i < 64 {
			name := fmt.Sprintf("tool-link-%04d", i)
			if err := os.Symlink("nonexistent-target", filepath.Join(bin, name)); err != nil {
				t.Fatal(err)
			}
			unrelatedLinks = append(unrelatedLinks, name)
			continue
		}
		name := fmt.Sprintf("tool-bin-%04d", i)
		if err := os.WriteFile(filepath.Join(bin, name), []byte("b"), 0o600); err != nil {
			t.Fatal(err)
		}
		unrelatedFiles = append(unrelatedFiles, name)
	}

	txnA := "..w8ro.txn.tmp-" + strings.Repeat("a", 32)
	txnB := "..w8ro.txn.tmp-" + strings.Repeat("b", 32)
	stageA := ".w8ro.stage.a"
	stageZ := ".w8ro.stage.z"
	fixedNames := append([]string{previousName, previousNewName, transactionName}, lifecycleLingerRemovalNames()...)
	matched := append(append([]string(nil), fixedNames...), txnB, txnA, stageZ, stageA)
	for _, name := range matched {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("owned"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	keptSpecial := []string{".w8ro.stage.", "..w8ro.txn.tmp-invalid", ".w8ro-maintenance.keep"}
	for _, name := range keptSpecial {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	plan, err := lease.PlanRemoval(context.Background())
	if err != nil {
		t.Fatalf("PlanRemoval() with >4096 unrelated bin entries error = %v", err)
	}
	gotOrder := make([]string, len(plan.entries))
	for i, entry := range plan.entries {
		gotOrder[i] = entry.name
	}
	wantOrder := append(append([]string(nil), fixedNames...), txnA, txnB, stageA, stageZ)
	if !slices.Equal(gotOrder, wantOrder) {
		t.Fatalf("bin removal order = %v, want %v", gotOrder, wantOrder)
	}
	for plan.Remaining() > 0 {
		if _, err := plan.RemoveNext(context.Background()); err != nil {
			t.Fatalf("RemoveNext() error = %v", err)
		}
	}
	for _, name := range wantOrder {
		if _, err := os.Lstat(filepath.Join(bin, name)); !os.IsNotExist(err) {
			t.Fatalf("owned bin artifact %s remained: %v", name, err)
		}
	}
	for _, name := range keptSpecial {
		raw, err := os.ReadFile(filepath.Join(bin, name))
		if err != nil || string(raw) != "keep" {
			t.Fatalf("invalid/foreign bin entry %s altered: %q %v", name, raw, err)
		}
	}
	for _, name := range unrelatedLinks {
		linkPath := filepath.Join(bin, name)
		info, err := os.Lstat(linkPath)
		if err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("unrelated bin symlink %s altered: %v %v", name, info, err)
		}
		target, err := os.Readlink(linkPath)
		if err != nil || target != "nonexistent-target" {
			t.Fatalf("unrelated bin symlink %s target = %q err=%v, want %q", name, target, err, "nonexistent-target")
		}
	}
	for _, name := range unrelatedFiles {
		info, err := os.Lstat(filepath.Join(bin, name))
		if err != nil || !info.Mode().IsRegular() || info.Size() != 1 {
			t.Fatalf("unrelated bin file %s altered: %v %v", name, info, err)
		}
	}
}

func TestLifecycleRemovalFailsClosedOnUnsafeTargetAmongManyUnrelatedFiles(t *testing.T) {
	home, lease := removalFixture(t)
	bin := filepath.Join(home, ".local/bin")
	for i := range uninstallEntryLimit + 4 {
		name := fmt.Sprintf("unrelated-%04d", i)
		if err := os.WriteFile(filepath.Join(home, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bin, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	safe := filepath.Join(bin, previousName)
	if err := os.WriteFile(safe, []byte("safe"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name  string
		path  string
		setup func(string) error
	}{
		{
			name:  "bootstrap-file",
			path:  filepath.Join(home, ".w8ro-install.bad"),
			setup: func(p string) error { return os.WriteFile(p, []byte("x"), 0o600) },
		},
		{
			name:  "bootstrap-symlink",
			path:  filepath.Join(home, ".w8ro-install.bad"),
			setup: func(p string) error { return os.Symlink(bin, p) },
		},
		{
			name: "bootstrap-world-writable-dir",
			path: filepath.Join(home, ".w8ro-install.bad"),
			setup: func(p string) error {
				if err := os.Mkdir(p, 0o700); err != nil {
					return err
				}
				return os.Chmod(p, 0o777)
			},
		},
		{
			name:  "stage-symlink",
			path:  filepath.Join(bin, ".w8ro.stage.bad"),
			setup: func(p string) error { return os.Symlink(safe, p) },
		},
		{
			name: "stage-mode-0644",
			path: filepath.Join(bin, ".w8ro.stage.bad"),
			setup: func(p string) error {
				if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
					return err
				}
				return os.Chmod(p, 0o644)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.setup(tc.path); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = os.RemoveAll(tc.path) }()
			if _, err := lease.PlanRemoval(context.Background()); errorCode(err) != CodeTargetUnsafe {
				t.Fatalf("PlanRemoval() = %v; want %q", err, CodeTargetUnsafe)
			}
			raw, err := os.ReadFile(safe)
			if err != nil || string(raw) != "safe" {
				t.Fatalf("preflight mutated safe file: %q %v", raw, err)
			}
		})
	}
}

func TestLifecycleRemovalEnforcesMatchedEntryLimitsAndCombinedBudget(t *testing.T) {
	t.Run("bin-stage-limit-and-combined-home-budget", func(t *testing.T) {
		home, lease := removalFixture(t)
		bin := filepath.Join(home, ".local/bin")
		for i := range uninstallEntryLimit {
			name := fmt.Sprintf(".w8ro.stage.%04d", i)
			if err := os.WriteFile(filepath.Join(bin, name), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		plan, err := lease.PlanRemoval(context.Background())
		if err != nil || plan.Remaining() != uninstallEntryLimit {
			t.Fatalf("exact %d stage files: remaining=%d err=%v", uninstallEntryLimit, plan.Remaining(), err)
		}

		extraStage := filepath.Join(bin, ".w8ro.stage.extra")
		if err := os.WriteFile(extraStage, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := lease.PlanRemoval(context.Background()); errorCode(err) != CodeTargetUnsafe {
			t.Fatalf("4097 stage files error = %v; want %q", err, CodeTargetUnsafe)
		}
		if err := os.Remove(extraStage); err != nil {
			t.Fatal(err)
		}

		bootstrapOne := filepath.Join(home, ".w8ro-install.one")
		if err := os.Mkdir(bootstrapOne, 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := lease.PlanRemoval(context.Background()); errorCode(err) != CodeTargetUnsafe {
			t.Fatalf("combined 4096 bin + 1 home bootstrap error = %v; want %q", err, CodeTargetUnsafe)
		}
	})

	t.Run("home-bootstrap-matched-limit", func(t *testing.T) {
		home, lease := removalFixture(t)
		for i := range uninstallEntryLimit + 1 {
			name := fmt.Sprintf(".w8ro-install.%04d", i)
			if err := os.Mkdir(filepath.Join(home, name), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := lease.PlanRemoval(context.Background()); errorCode(err) != CodeTargetUnsafe {
			t.Fatalf("4097 bootstrap dirs error = %v; want %q", err, CodeTargetUnsafe)
		}
	})
}

func TestLifecycleRemovalEnforcesBootstrapTreeEntryBudget(t *testing.T) {
	t.Run("flat-bootstrap-exact-and-overflow", func(t *testing.T) {
		home, lease := removalFixture(t)
		root := filepath.Join(home, ".w8ro-install.big")
		if err := os.Mkdir(root, 0o700); err != nil {
			t.Fatal(err)
		}
		for i := range uninstallEntryLimit - 1 {
			if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("f%04d", i)), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		plan, err := lease.PlanRemoval(context.Background())
		if err != nil || plan.Remaining() != uninstallEntryLimit {
			t.Fatalf("4095 files + root: remaining=%d err=%v", plan.Remaining(), err)
		}
		if err := os.WriteFile(filepath.Join(root, "f-overflow"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := lease.PlanRemoval(context.Background()); errorCode(err) != CodeTargetUnsafe {
			t.Fatalf("4096 files + root error = %v; want %q", err, CodeTargetUnsafe)
		}
	})

	t.Run("nested-bootstrap-accounts-for-parent-ancestors", func(t *testing.T) {
		home, lease := removalFixture(t)
		sub := filepath.Join(home, ".w8ro-install.big", "sub")
		if err := os.MkdirAll(sub, 0o700); err != nil {
			t.Fatal(err)
		}
		for i := range uninstallEntryLimit - 1 {
			if err := os.WriteFile(filepath.Join(sub, fmt.Sprintf("f%04d", i)), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := lease.PlanRemoval(context.Background()); errorCode(err) != CodeTargetUnsafe {
			t.Fatalf("nested 4095 files + sub + root (=4097) error = %v; want %q", err, CodeTargetUnsafe)
		}
	})
}

func TestLifecycleRemovalLeaseReusesDirectoryDescriptorsAcrossCleanupAndPlans(t *testing.T) {
	home, lease := removalFixture(t)
	bin := filepath.Join(home, ".local/bin")
	for i := range lifecycleDirReadChunk * 2 {
		name := fmt.Sprintf("unrelated-%03d", i)
		if err := os.WriteFile(filepath.Join(home, name), []byte("h"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bin, name), []byte("b"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(bin, ".w8ro.stage.before"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	freshDir := filepath.Join(home, ".w8ro-install.fresh")
	if err := os.Mkdir(freshDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(freshDir, "child"), []byte("fresh"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := lease.Cleanup(context.Background(), time.Now(), ""); err != nil {
		t.Fatalf("Cleanup() error = %v", err)
	}

	planPaths := func(plan *LifecycleRemoval) []string {
		out := make([]string, len(plan.entries))
		for i, entry := range plan.entries {
			parts := make([]string, 0, len(entry.parents)+1)
			for _, parent := range entry.parents {
				parts = append(parts, parent.name)
			}
			parts = append(parts, entry.name)
			out[i] = strings.Join(parts, "/")
		}
		return out
	}

	plan1, err := lease.PlanRemoval(context.Background())
	if err != nil {
		t.Fatalf("PlanRemoval() #1 error = %v", err)
	}
	want1 := []string{".w8ro-install.fresh/child", ".w8ro-install.fresh"}
	if got1 := planPaths(plan1); !slices.Equal(got1, want1) {
		t.Fatalf("PlanRemoval() #1 entries = %v, want %v", got1, want1)
	}

	afterStage := filepath.Join(bin, ".w8ro.stage.after")
	if err := os.WriteFile(afterStage, []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	afterDir := filepath.Join(home, ".w8ro-install.after")
	if err := os.Mkdir(afterDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(afterDir, "after-child"), []byte("after"), 0o600); err != nil {
		t.Fatal(err)
	}

	plan2, err := lease.PlanRemoval(context.Background())
	if err != nil {
		t.Fatalf("PlanRemoval() #2 error = %v", err)
	}
	want2 := []string{
		".w8ro.stage.after",
		".w8ro-install.after/after-child",
		".w8ro-install.after",
		".w8ro-install.fresh/child",
		".w8ro-install.fresh",
	}
	if got2 := planPaths(plan2); !slices.Equal(got2, want2) {
		t.Fatalf("PlanRemoval() #2 entries = %v, want %v", got2, want2)
	}
	for plan2.Remaining() > 0 {
		if _, err := plan2.RemoveNext(context.Background()); err != nil {
			t.Fatalf("RemoveNext() error = %v", err)
		}
	}
	for _, removed := range []string{afterStage, afterDir, freshDir} {
		if _, err := os.Lstat(removed); !os.IsNotExist(err) {
			t.Fatalf("%s remained after removal: %v", removed, err)
		}
	}
	for _, i := range []int{0, lifecycleDirReadChunk*2 - 1} {
		name := fmt.Sprintf("unrelated-%03d", i)
		if _, err := os.Lstat(filepath.Join(home, name)); err != nil {
			t.Fatalf("home unrelated %s altered: %v", name, err)
		}
		if _, err := os.Lstat(filepath.Join(bin, name)); err != nil {
			t.Fatalf("bin unrelated %s altered: %v", name, err)
		}
	}
}

type removalErrAfterChecksContext struct {
	context.Context
	mu        sync.Mutex
	failAt    int
	checks    int
	cause     error
	triggered bool
	done      chan struct{}
}

func newRemovalErrAfterChecksContext(parent context.Context, failAt int, cause error) *removalErrAfterChecksContext {
	return &removalErrAfterChecksContext{
		Context: parent,
		failAt:  failAt,
		cause:   cause,
		done:    make(chan struct{}),
	}
}

func (c *removalErrAfterChecksContext) Done() <-chan struct{} {
	return c.done
}

func (c *removalErrAfterChecksContext) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.checks++
	if c.failAt > 0 && c.checks >= c.failAt {
		if !c.triggered {
			c.triggered = true
			close(c.done)
		}
		return c.cause
	}
	return c.Context.Err()
}

func (c *removalErrAfterChecksContext) stats() (checks int, triggered bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.checks, c.triggered
}

func TestLifecycleRemovalCancellationPreservesCodeCanceledAcrossScansAndACL(t *testing.T) {
	home, lease := removalFixture(t)
	bin := filepath.Join(home, ".local/bin")
	const multiChunkCount = lifecycleDirReadChunk * 3
	for i := range multiChunkCount {
		name := fmt.Sprintf("unrelated-%03d", i)
		if err := os.WriteFile(filepath.Join(bin, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	bootstrap := filepath.Join(home, ".w8ro-install.one")
	if err := os.Mkdir(bootstrap, 0o700); err != nil {
		t.Fatal(err)
	}
	for i := range multiChunkCount {
		if err := os.WriteFile(filepath.Join(bootstrap, fmt.Sprintf("c-%03d", i)), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	targetFile := filepath.Join(bootstrap, "child")
	if err := os.WriteFile(targetFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	makeContexts := func() []struct {
		name  string
		ctx   func() (context.Context, context.CancelFunc)
		cause error
	} {
		return []struct {
			name  string
			ctx   func() (context.Context, context.CancelFunc)
			cause error
		}{
			{
				name: "canceled",
				ctx: func() (context.Context, context.CancelFunc) {
					ctx, cancel := context.WithCancel(context.Background())
					cancel()
					return ctx, cancel
				},
				cause: context.Canceled,
			},
			{
				name: "deadline_exceeded",
				ctx: func() (context.Context, context.CancelFunc) {
					return context.WithDeadline(context.Background(), time.Unix(0, 0))
				},
				cause: context.DeadlineExceeded,
			},
		}
	}

	bootFD, err := openAt(context.Background(), lease.chain[lease.homeIndex].fd, ".w8ro-install.one", openDirectoryFlags)
	if err != nil {
		t.Fatal(err)
	}
	defer closeDescriptor(bootFD)

	for _, tc := range makeContexts() {
		t.Run("scan/"+tc.name, func(t *testing.T) {
			ctx, cancel := tc.ctx()
			defer cancel()

			if _, err := lease.PlanRemoval(ctx); errorCode(err) != CodeCanceled || !errors.Is(err, tc.cause) {
				t.Fatalf("PlanRemoval(%s) = %v; want %q wrapping %v", tc.name, err, CodeCanceled, tc.cause)
			}
			for _, scan := range []struct {
				label string
				fd    int
				match func(string) (bool, error)
			}{
				{"binFD", lease.binFD(), isBinRemovalCandidate},
				{"homeFD", lease.chain[lease.homeIndex].fd, isBootstrapRemovalCandidate},
				{"inspectSubdir", bootFD, nil},
			} {
				if _, err := uninstallDirectoryNames(ctx, scan.fd, scan.match, uninstallEntryLimit); errorCode(err) != CodeCanceled || !errors.Is(err, tc.cause) {
					t.Fatalf("uninstallDirectoryNames(%s, %s) = %v; want %q wrapping %v", scan.label, tc.name, err, CodeCanceled, tc.cause)
				}
			}
		})
	}

	causes := []struct {
		name  string
		cause error
	}{
		{"canceled", context.Canceled},
		{"deadline_exceeded", context.DeadlineExceeded},
	}

	t.Run("mid_scan_uninstall_directory_names", func(t *testing.T) {
		for _, surface := range []struct {
			label string
			fd    int
			match func(string) (bool, error)
		}{
			{"binFD", lease.binFD(), isBinRemovalCandidate},
			{"homeFD", lease.chain[lease.homeIndex].fd, isBootstrapRemovalCandidate},
			{"inspectSubdir", bootFD, nil},
		} {
			for _, tc := range causes {
				t.Run(surface.label+"/"+tc.name, func(t *testing.T) {
					// Check #1 is openAt, check #2 is chunk 1 (32 entries), check #3 triggers mid-scan before chunk 2.
					ctx := newRemovalErrAfterChecksContext(context.Background(), 3, tc.cause)
					_, err := uninstallDirectoryNames(ctx, surface.fd, surface.match, uninstallEntryLimit)
					checks, triggered := ctx.stats()
					if !triggered || checks != 3 || errorCode(err) != CodeCanceled || !errors.Is(err, tc.cause) {
						t.Fatalf("mid-scan %s/%s: checks=%d triggered=%v err=%v; want checks=3 triggered=true code=%q wrapping %v",
							surface.label, tc.name, checks, triggered, err, CodeCanceled, tc.cause)
					}
				})
			}
		}
	})

	t.Run("mid_scan_plan_removal", func(t *testing.T) {
		measure := func(fn func(context.Context) error) int {
			t.Helper()
			c := newRemovalErrAfterChecksContext(context.Background(), 0, nil)
			if err := fn(c); err != nil {
				t.Fatalf("baseline measurement failed: %v", err)
			}
			checks, _ := c.stats()
			return checks
		}
		valChecks := measure(func(ctx context.Context) error {
			return lease.validate(ctx)
		})
		binChecks := measure(func(ctx context.Context) error {
			_, err := uninstallDirectoryNames(ctx, lease.binFD(), isBinRemovalCandidate, uninstallEntryLimit)
			return err
		})
		fixedChecks := measure(func(ctx context.Context) error {
			fixed := append([]string{previousName, previousNewName, transactionName}, lifecycleLingerRemovalNames()...)
			for _, name := range fixed {
				if _, _, err := metadataAt(ctx, lease.binFD(), name); err != nil {
					return err
				}
			}
			return nil
		})
		homeFD := lease.chain[lease.homeIndex].fd
		homeChecks := measure(func(ctx context.Context) error {
			_, err := uninstallDirectoryNames(ctx, homeFD, isBootstrapRemovalCandidate, uninstallEntryLimit)
			return err
		})
		bootHeaderChecks := measure(func(ctx context.Context) error {
			meta, absent, err := metadataAt(ctx, homeFD, ".w8ro-install.one")
			if err != nil || absent {
				return errors.New("missing bootstrap root")
			}
			fd, err := openAt(ctx, homeFD, ".w8ro-install.one", openDirectoryFlags)
			if err != nil {
				return err
			}
			defer closeDescriptor(fd)
			return verifyRemovalDescriptor(ctx, fd, meta, func(ctx context.Context, fd int) error {
				return lifecycleACL(ctx, fd, false)
			})
		})

		surfaces := []struct {
			label  string
			failAt int
		}{
			{"binFD", valChecks + 3},
			{"homeFD", valChecks + binChecks + fixedChecks + 3},
			{"inspectSubdir", valChecks + binChecks + fixedChecks + homeChecks + bootHeaderChecks + 3},
		}
		for _, surface := range surfaces {
			for _, tc := range causes {
				t.Run(surface.label+"/"+tc.name, func(t *testing.T) {
					ctx := newRemovalErrAfterChecksContext(context.Background(), surface.failAt, tc.cause)
					_, err := lease.PlanRemoval(ctx)
					checks, triggered := ctx.stats()
					if !triggered || checks != surface.failAt || errorCode(err) != CodeCanceled || !errors.Is(err, tc.cause) {
						t.Fatalf("PlanRemoval mid-scan %s/%s: checks=%d/%d triggered=%v err=%v; want code=%q wrapping %v",
							surface.label, tc.name, checks, surface.failAt, triggered, err, CodeCanceled, tc.cause)
					}
				})
			}
		}
	})

	t.Run("verify_descriptor_preserves_metadata_and_acl_cancellation", func(t *testing.T) {
		childFD, err := openAt(context.Background(), bootFD, "child", openFileFlags)
		if err != nil {
			t.Fatal(err)
		}
		defer closeDescriptor(childFD)
		meta, err := metadataForFD(context.Background(), childFD)
		if err != nil {
			t.Fatal(err)
		}

		for _, tc := range makeContexts() {
			t.Run("metadataForFD/"+tc.name, func(t *testing.T) {
				ctx, cancel := tc.ctx()
				defer cancel()
				err := verifyRemovalDescriptor(ctx, childFD, meta, func(ctx context.Context, fd int) error {
					return lifecycleACL(ctx, fd, false)
				})
				if errorCode(err) != CodeCanceled || !errors.Is(err, tc.cause) {
					t.Fatalf("verifyRemovalDescriptor metadataForFD(%s) = %v; want %q wrapping %v", tc.name, err, CodeCanceled, tc.cause)
				}
			})

			t.Run("lifecycleACL/"+tc.name, func(t *testing.T) {
				aclCtx, cancel := tc.ctx()
				defer cancel()
				err := verifyRemovalDescriptor(context.Background(), childFD, meta, func(_ context.Context, fd int) error {
					return lifecycleACL(aclCtx, fd, false)
				})
				if errorCode(err) != CodeCanceled || !errors.Is(err, tc.cause) {
					t.Fatalf("verifyRemovalDescriptor lifecycleACL(%s) = %v; want %q wrapping %v", tc.name, err, CodeCanceled, tc.cause)
				}
			})
		}

		if err := verifyRemovalDescriptor(context.Background(), -1, meta, func(context.Context, int) error { return nil }); errorCode(err) != CodeTargetUnsafe {
			t.Fatalf("verifyRemovalDescriptor invalid fd = %v; want %q", err, CodeTargetUnsafe)
		}
		if err := verifyRemovalDescriptor(context.Background(), childFD, meta, func(context.Context, int) error {
			return errors.New("lifecycle ACL rejected")
		}); errorCode(err) != CodeTargetUnsafe {
			t.Fatalf("verifyRemovalDescriptor ACL failure = %v; want %q", err, CodeTargetUnsafe)
		}
	})
}
