package localfs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestValidationDirectoryPrivateCleanupAndLiveLease(t *testing.T) {
	scoped, root := newTestScope(t, safeScratch(t))
	first, err := scoped.CreateValidationDirectory(context.Background(), []byte("SENTINEL_CONFIG"))
	if err != nil {
		t.Fatal(err)
	}
	for name, mode := range map[string]os.FileMode{"": 0700, "openclaw.json": 0600, "state": 0700} {
		info, err := os.Stat(filepath.Join(first.Path(), name))
		if err != nil || info.Mode().Perm() != mode {
			t.Fatalf("mode %s: %v", name, err)
		}
	}
	if filepath.Dir(first.Path()) != root || !validationDirectoryName(filepath.Base(first.Path())) {
		t.Fatal("workspace escaped root")
	}
	second, err := scoped.CreateValidationDirectory(context.Background(), []byte("SENTINEL_SECOND"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(first.Path()); err != nil {
		t.Fatal("live directory removed")
	}
	if err := second.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := first.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := first.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 1 || entries[0].Name() != "mutation.lock" {
		t.Fatal("private residue after close", err)
	}
}

func TestValidationDirectoryRemovesOnlyVerifiedOrphans(t *testing.T) {
	scoped, root := newTestScope(t, safeScratch(t))
	first, err := scoped.CreateValidationDirectory(context.Background(), []byte("SENTINEL_ORPHAN"))
	if err != nil {
		t.Fatal(err)
	}
	// Releasing the parent descriptors models an interrupted parent. A child
	// deliberately receives no copy of this lease.
	if err := releaseLockedDescriptor(first.fd); err != nil {
		t.Fatal(err)
	}
	closeDescriptor(first.rootFD)
	closeDescriptor(first.parentFD)
	foreign := filepath.Join(root, "user-data")
	if err := os.WriteFile(foreign, []byte("SENTINEL_UNRELATED"), 0600); err != nil {
		t.Fatal(err)
	}
	next, err := scoped.CreateValidationDirectory(context.Background(), []byte("SENTINEL_CURRENT"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(first.Path()); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("orphan retained")
	}
	if data, err := os.ReadFile(foreign); err != nil || string(data) != "SENTINEL_UNRELATED" {
		t.Fatal("unrelated file changed")
	}
	if err := next.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestValidationDirectoryUnsafeAndBoundedCleanupDoesNotDelete(t *testing.T) {
	for _, kind := range []string{"symlink", "hardlink", "wide", "depth", "count"} {
		t.Run(kind, func(t *testing.T) {
			scoped, root := newTestScope(t, safeScratch(t))
			mustMkdir(t, root, 0700)
			orphan := filepath.Join(root, validationDirectoryPrefix+strings.Repeat("a", 32))
			mustMkdir(t, orphan, 0700)
			good := filepath.Join(orphan, "a-good")
			if err := os.WriteFile(good, []byte("SENTINEL_KEEP"), 0600); err != nil {
				t.Fatal(err)
			}
			switch kind {
			case "symlink":
				if err := os.Symlink(good, filepath.Join(orphan, "z-unsafe")); err != nil {
					t.Fatal(err)
				}
			case "hardlink":
				if err := os.Link(good, filepath.Join(orphan, "z-unsafe")); err != nil {
					t.Fatal(err)
				}
			case "wide":
				if err := os.Chmod(good, 0644); err != nil {
					t.Fatal(err)
				}
			case "depth":
				path := orphan
				for range 9 {
					path = filepath.Join(path, "nested")
					mustMkdir(t, path, 0700)
				}
			case "count":
				for i := range 256 {
					if err := os.WriteFile(filepath.Join(orphan, "entry-"+strconv.Itoa(i)), nil, 0600); err != nil {
						t.Fatal(err)
					}
				}
			}
			if _, err := scoped.CreateValidationDirectory(context.Background(), []byte("{}")); err == nil {
				t.Fatal("unsafe/bounded tree admitted")
			}
			if data, err := os.ReadFile(good); err != nil || string(data) != "SENTINEL_KEEP" {
				t.Fatal("partial unsafe cleanup")
			}
		})
	}
}

func TestValidationDirectoryRootSafetyAndLockDeadline(t *testing.T) {
	scoped, root := newTestScope(t, safeScratch(t))
	lease, err := scoped.TryLock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := scoped.CreateValidationDirectory(ctx, []byte("{}")); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("lock ignored context: %v", err)
	}
	if err := lease.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(root, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := scoped.CreateValidationDirectory(context.Background(), []byte("{}")); errorCode(err) != CodeRootUnsafe {
		t.Fatal("unsafe root accepted", err)
	}
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(root, root+"-saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(root+"-saved", root); err != nil {
		t.Fatal(err)
	}
	if _, err := scoped.CreateValidationDirectory(context.Background(), []byte("{}")); err == nil {
		t.Fatal("symlink root accepted")
	}
}

func TestValidationDirectoryCleanupFailureIsReported(t *testing.T) {
	scoped, _ := newTestScope(t, safeScratch(t))
	directory, err := scoped.CreateValidationDirectory(context.Background(), []byte("{}"))
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Fchmodat(directory.fd, "openclaw.json", 0644, 0); err != nil {
		t.Fatal(err)
	}
	if err := directory.Close(context.Background()); err == nil {
		t.Fatal("unsafe cleanup reported success")
	}
}
