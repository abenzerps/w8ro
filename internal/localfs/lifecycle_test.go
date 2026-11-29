package localfs

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/fsperm"
	"golang.org/x/sys/unix"
)

func TestLifecyclePrivateDirectory(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(home, 0700); err != nil {
		t.Fatal(err)
	}
	lease, err := LockLifecycle(context.Background(), home)
	if err != nil {
		t.Fatalf("lock: %v (%s)", err, home)
	}
	defer lease.Close()
}

func TestLifecycleAncestorAdmission(t *testing.T) {
	uid := uint32(os.Geteuid())
	for _, test := range []struct {
		owner uint32
		mode  uint32
		want  bool
	}{
		{0, 01777, true}, {uid, 01777, false}, {0, 01770, false}, {0, 01775, false}, {0, 01776, false}, {0, 03777, false}, {0, 0755, true}, {uid, 0755, true}, {uid, 0775, false}, {uid, 0555, false},
	} {
		if got := safeLifecycleDirectory(fileMetadata{uid: test.owner, mode: 0040000 | test.mode}, false, fsperm.Policy{}); got != test.want {
			t.Fatalf("owner/mode %d/%o: %v", test.owner, test.mode, got)
		}
	}
	for _, kind := range []string{"group", "sticky", "link"} {
		t.Run(kind, func(t *testing.T) {
			root := t.TempDir()
			home := filepath.Join(root, "home")
			if err := os.Mkdir(home, 0700); err != nil {
				t.Fatal(err)
			}
			switch kind {
			case "group":
				if err := os.Chmod(root, 0775); err != nil {
					t.Fatal(err)
				}
			case "sticky":
				if err := os.Chmod(root, os.ModeSticky|0777); err != nil {
					t.Fatal(err)
				}
			case "link":
				if err := os.Symlink(root, filepath.Join(root, "link")); err != nil {
					t.Fatal(err)
				}
				home = filepath.Join(root, "link", "home")
			}
			if CheckLifecycle(fsperm.WithTestPolicy(context.Background(), fsperm.Policy{Owner: uint32(os.Geteuid())}), home, 0) == nil {
				t.Fatal("unsafe ancestor accepted")
			}
			entries, err := os.ReadDir(filepath.Join(root, "home"))
			if err != nil || len(entries) != 0 {
				t.Fatal("admission mutated HOME")
			}
		})
	}
}

func TestLifecycleLockBusyAndInodeReplacement(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	replaced := false
	lease, err := lockLifecycle(ctx, home, func() {
		if replaced {
			return
		}
		replaced = true
		path := filepath.Join(home, ".local", "bin", ".w8ro.lock")
		if err := os.Rename(path, path+".old"); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	if !replaced {
		t.Fatal("inode seam not reached")
	}
	if second, err := LockLifecycle(ctx, home); errorCode(err) != CodeLockBusy {
		if second != nil {
			_ = second.Close()
		}
		t.Fatalf("contention %v", err)
	}
	old, err := os.OpenFile(filepath.Join(home, ".local", "bin", ".w8ro.lock.old"), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	if err := unix.Flock(int(old.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal("old inode lease retained")
	}
	defer unix.Flock(int(old.Fd()), unix.LOCK_UN)
}

func TestLifecycleDiskPreflightNoMutation(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckLifecycle(context.Background(), home, 1<<62); err == nil {
		t.Fatal("impossible capacity admitted")
	}
	entries, err := os.ReadDir(home)
	if err != nil || len(entries) != 0 {
		t.Fatal("disk preflight created nodes")
	}
}

func TestLifecycleLockMetadataDriftAfterAcquisition(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	lease, err := lockLifecycle(context.Background(), home, func() {
		if err := os.Chmod(filepath.Join(home, ".local", "bin", ".w8ro.lock"), 0777); err != nil {
			t.Fatal(err)
		}
	})
	if lease != nil {
		_ = lease.Close()
	}
	if errorCode(err) != CodeLockUnsafe {
		t.Fatalf("unsafe acquired lock: %v", err)
	}
}

func TestCleanupHandlesManyUnrelatedFilesAndChunkedReader(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	lease, err := LockLifecycle(context.Background(), home)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()

	binDir := filepath.Join(home, ".local", "bin")
	const unrelatedCount = 320
	for i := range unrelatedCount {
		name := fmt.Sprintf("unrelated-%03d", i)
		if err := os.WriteFile(filepath.Join(home, name), []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(binDir, name), []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	orphanStage := filepath.Join(binDir, ".w8ro.stage.0123456789abcdef0123456789abcdef")
	if err := os.WriteFile(orphanStage, []byte("stage"), 0o600); err != nil {
		t.Fatal(err)
	}
	orphanTxn := filepath.Join(binDir, "..w8ro.txn.tmp-0123456789abcdef0123456789abcdef")
	if err := os.WriteFile(orphanTxn, []byte("txn"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldBootstrap := filepath.Join(home, ".w8ro-install.old-many")
	if err := os.Mkdir(oldBootstrap, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(oldBootstrap, "w8ro"), []byte("bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	oldTime := now.Add(-2 * time.Hour)
	if err := os.Chtimes(oldBootstrap, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	if err := lease.Cleanup(context.Background(), now, ""); err != nil {
		t.Fatalf("Cleanup failed with %d unrelated entries: %v", unrelatedCount, err)
	}
	for _, removed := range []string{orphanStage, orphanTxn, oldBootstrap} {
		if _, err := os.Lstat(removed); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected %s to be removed, stat err = %v", removed, err)
		}
	}
	for _, kept := range []string{
		filepath.Join(home, "unrelated-000"),
		filepath.Join(home, fmt.Sprintf("unrelated-%03d", unrelatedCount-1)),
		filepath.Join(binDir, "unrelated-000"),
		filepath.Join(binDir, fmt.Sprintf("unrelated-%03d", unrelatedCount-1)),
	} {
		if _, err := os.Lstat(kept); err != nil {
			t.Fatalf("unrelated file %s missing: %v", kept, err)
		}
	}

	stageMatch := func(name string) (bool, error) {
		return isStageCleanupCandidate(name), nil
	}

	t.Run("prefixed-non-directory-bootstraps-do-not-exhaust-cap", func(t *testing.T) {
		prefixedHome, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(prefixedHome, 0o700); err != nil {
			t.Fatal(err)
		}
		prefixedLease, err := LockLifecycle(context.Background(), prefixedHome)
		if err != nil {
			t.Fatal(err)
		}
		defer prefixedLease.Close()

		const nonOwnedCount = 270
		for i := range nonOwnedCount {
			name := fmt.Sprintf(".w8ro-install.file-%03d", i)
			if err := os.WriteFile(filepath.Join(prefixedHome, name), []byte("keep"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		realOld := filepath.Join(prefixedHome, ".w8ro-install.real-old")
		if err := os.Mkdir(realOld, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(realOld, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}

		if err := prefixedLease.Cleanup(context.Background(), now, ""); err != nil {
			t.Fatalf("Cleanup failed with %d prefixed non-directory entries: %v", nonOwnedCount, err)
		}
		if _, err := os.Lstat(realOld); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected old bootstrap dir to be removed, stat err = %v", err)
		}
		if _, err := os.Lstat(filepath.Join(prefixedHome, ".w8ro-install.file-000")); err != nil {
			t.Fatalf("prefixed regular file missing: %v", err)
		}
		if _, err := os.Lstat(filepath.Join(prefixedHome, fmt.Sprintf(".w8ro-install.file-%03d", nonOwnedCount-1))); err != nil {
			t.Fatalf("prefixed regular file missing: %v", err)
		}
	})

	t.Run("eintr-retry-and-exhaustion", func(t *testing.T) {
		calls := 0
		names, err := readDirectoryNamesChunked(context.Background(), func(n int) ([]string, error) {
			if n != lifecycleDirReadChunk {
				t.Fatalf("chunk size = %d; want %d", n, lifecycleDirReadChunk)
			}
			calls++
			if calls <= 2 {
				return nil, unix.EINTR
			}
			if calls == 3 {
				return []string{"unrelated", ".w8ro.stage.abc"}, nil
			}
			return nil, io.EOF
		}, stageMatch, 4)
		if err != nil || len(names) != 1 || names[0] != ".w8ro.stage.abc" {
			t.Fatalf("names=%v err=%v", names, err)
		}

		exhaustCalls := 0
		_, err = readDirectoryNamesChunked(context.Background(), func(int) ([]string, error) {
			exhaustCalls++
			return nil, unix.EINTR
		}, nil, 4)
		if errorCode(err) != CodeIOUnavailable || exhaustCalls != maximumEINTRRetries {
			t.Fatalf("exhaustion: calls=%d err=%v", exhaustCalls, err)
		}
	})

	t.Run("cancel-and-matched-cap", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		chunks := 0
		_, err := readDirectoryNamesChunked(ctx, func(int) ([]string, error) {
			chunks++
			cancel()
			return []string{"unrelated"}, nil
		}, stageMatch, 4)
		if errorCode(err) != CodeCanceled || chunks != 1 {
			t.Fatalf("cancel: chunks=%d err=%v", chunks, err)
		}

		for _, returnEOF := range []bool{true, false} {
			eofCtx, eofCancel := context.WithCancel(context.Background())
			_, err = readDirectoryNamesChunked(eofCtx, func(int) ([]string, error) {
				eofCancel()
				if returnEOF {
					return nil, io.EOF
				}
				return nil, nil
			}, nil, 4)
			if errorCode(err) != CodeCanceled {
				t.Fatalf("cancel on terminal chunk (eof=%v) error = %v; want canceled", returnEOF, err)
			}
		}

		_, err = readDirectoryNamesChunked(context.Background(), func(int) ([]string, error) {
			return []string{".w8ro.stage.1", ".w8ro.stage.2", ".w8ro.stage.3"}, nil
		}, stageMatch, 2)
		if errorCode(err) != CodeTooLarge {
			t.Fatalf("matched cap error = %v; want too_large", err)
		}
	})
}

func TestRemoveLifecycleTreeBoundsAndACL(t *testing.T) {
	openRoot := func(t *testing.T, dir string) int {
		t.Helper()
		fd, err := openAt(context.Background(), unix.AT_FDCWD, dir, openDirectoryFlags)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { closeDescriptor(fd) })
		return fd
	}

	t.Run("depth-limit", func(t *testing.T) {
		root := t.TempDir()
		cur := root
		for i := 0; i <= maxLifecycleTreeDepth+1; i++ {
			cur = filepath.Join(cur, fmt.Sprintf("d%d", i))
			if err := os.Mkdir(cur, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		err := removeLifecycleTree(context.Background(), openRoot(t, root))
		if errorCode(err) != CodeTargetUnsafe {
			t.Fatalf("depth limit error = %v; want target_unsafe", err)
		}
	})

	t.Run("entry-limit", func(t *testing.T) {
		root := t.TempDir()
		for i := 0; i <= maxLifecycleTreeEntries; i++ {
			if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("f%03d", i)), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		err := removeLifecycleTree(context.Background(), openRoot(t, root))
		if errorCode(err) != CodeTooLarge {
			t.Fatalf("entry limit error = %v; want too_large", err)
		}
	})

	t.Run("canceled-context", func(t *testing.T) {
		root := t.TempDir()
		if err := os.WriteFile(filepath.Join(root, "w8ro"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		err := removeLifecycleTree(ctx, openRoot(t, root))
		if errorCode(err) != CodeCanceled {
			t.Fatalf("canceled error = %v; want canceled", err)
		}
	})

	t.Run("symlink-rejected", func(t *testing.T) {
		root := t.TempDir()
		if err := os.Symlink("/nonexistent", filepath.Join(root, "link")); err != nil {
			t.Fatal(err)
		}
		err := removeLifecycleTree(context.Background(), openRoot(t, root))
		if errorCode(err) != CodeTargetUnsafe {
			t.Fatalf("symlink error = %v; want target_unsafe", err)
		}
		if _, statErr := os.Lstat(filepath.Join(root, "link")); statErr != nil {
			t.Fatalf("rejected symlink was unlinked: %v", statErr)
		}
	})

	t.Run("fifo-nonblocking-removed", func(t *testing.T) {
		root := t.TempDir()
		fifoPath := filepath.Join(root, "stream")
		if err := unix.Mkfifo(fifoPath, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := removeLifecycleTree(context.Background(), openRoot(t, root)); err != nil {
			t.Fatalf("fifo removal failed: %v", err)
		}
		if _, err := os.Lstat(fifoPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("fifo still exists: %v", err)
		}
	})

	t.Run("child-acl-rejected-and-canceled", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			childDir bool
			aclErr   error
			wantCode Code
		}{
			{name: "file-acl", aclErr: errors.New("child file acl"), wantCode: CodeTargetUnsafe},
			{name: "dir-acl", childDir: true, aclErr: errors.New("child dir acl"), wantCode: CodeTargetUnsafe},
			{name: "file-cancel", aclErr: context.Canceled, wantCode: CodeCanceled},
			{name: "dir-cancel", childDir: true, aclErr: context.Canceled, wantCode: CodeCanceled},
		} {
			t.Run(tc.name, func(t *testing.T) {
				root := t.TempDir()
				target := filepath.Join(root, "child")
				if tc.childDir {
					if err := os.Mkdir(target, 0o700); err != nil {
						t.Fatal(err)
					}
				} else {
					if err := os.WriteFile(target, []byte("x"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				err := removeLifecycleTreeWithACL(context.Background(), openRoot(t, root), func(context.Context, int, bool) error {
					return tc.aclErr
				})
				if errorCode(err) != tc.wantCode || !errors.Is(err, tc.aclErr) {
					t.Fatalf("error = %v; want code=%q err=%v", err, tc.wantCode, tc.aclErr)
				}
				if _, statErr := os.Lstat(target); statErr != nil {
					t.Fatalf("rejected child was removed: %v", statErr)
				}
			})
		}
	})

	t.Run("no-partial-unlink-on-sibling-violation", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			wantCode Code
			setupBad func(t *testing.T, badDir string)
		}{
			{
				name:     "sibling-entry-limit",
				wantCode: CodeTooLarge,
				setupBad: func(t *testing.T, badDir string) {
					for i := 0; i <= maxLifecycleTreeEntries-3; i++ {
						if err := os.WriteFile(filepath.Join(badDir, fmt.Sprintf("f%03d", i)), []byte("x"), 0o600); err != nil {
							t.Fatal(err)
						}
					}
				},
			},
			{
				name:     "sibling-symlink",
				wantCode: CodeTargetUnsafe,
				setupBad: func(t *testing.T, badDir string) {
					if err := os.Symlink("/nonexistent", filepath.Join(badDir, "link")); err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name:     "sibling-readonly-dir",
				wantCode: CodeTargetUnsafe,
				setupBad: func(t *testing.T, badDir string) {
					readonlyDir := filepath.Join(badDir, "readonly")
					if err := os.Mkdir(readonlyDir, 0o700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(readonlyDir, "blocked"), []byte("x"), 0o600); err != nil {
						t.Fatal(err)
					}
					if err := os.Chmod(readonlyDir, 0o500); err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = os.Chmod(readonlyDir, 0o700) })
				},
			},
			{
				name:     "sibling-hardlink",
				wantCode: CodeTargetUnsafe,
				setupBad: func(t *testing.T, badDir string) {
					original := filepath.Join(badDir, "original")
					if err := os.WriteFile(original, []byte("x"), 0o600); err != nil {
						t.Fatal(err)
					}
					if err := os.Link(original, filepath.Join(t.TempDir(), "external-link")); err != nil {
						t.Fatal(err)
					}
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				root := t.TempDir()
				goodDir := filepath.Join(root, "a-good")
				badDir := filepath.Join(root, "b-bad")
				if err := os.Mkdir(goodDir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(badDir, 0o700); err != nil {
					t.Fatal(err)
				}
				keepFile := filepath.Join(goodDir, "keep")
				if err := os.WriteFile(keepFile, []byte("keep"), 0o600); err != nil {
					t.Fatal(err)
				}
				tc.setupBad(t, badDir)

				err := removeLifecycleTree(context.Background(), openRoot(t, root))
				if errorCode(err) != tc.wantCode {
					t.Fatalf("error = %v; want code=%q", err, tc.wantCode)
				}
				if _, statErr := os.Lstat(keepFile); statErr != nil {
					t.Fatalf("sibling file was partially removed before error: %v", statErr)
				}
			})
		}
	})

	t.Run("new-entry-between-phases-not-removed", func(t *testing.T) {
		root := t.TempDir()
		orig := filepath.Join(root, "orig")
		if err := os.WriteFile(orig, []byte("orig"), 0o600); err != nil {
			t.Fatal(err)
		}
		injected := filepath.Join(root, "injected")
		created := false
		err := removeLifecycleTreeWithACL(context.Background(), openRoot(t, root), func(context.Context, int, bool) error {
			if !created {
				created = true
				return os.WriteFile(injected, []byte("new"), 0o600)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("removeLifecycleTreeWithACL error = %v; want nil", err)
		}
		if _, statErr := os.Lstat(orig); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("planned entry was not removed: %v", statErr)
		}
		if _, statErr := os.Lstat(injected); statErr != nil {
			t.Fatalf("entry created between phases was removed: %v", statErr)
		}
	})
}

func TestSealStageRevalidatesBeforeFchmod(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	lease, err := LockLifecycle(context.Background(), home)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()

	payload := []byte("SENTINEL_REHASH_HARDLINK")
	stage, file, err := lease.openNewStage(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.Write(payload); err != nil {
		_ = file.Close()
		t.Fatal(err)
	}
	stage.Size = int64(len(payload))
	stage.SHA256 = sha256.Sum256(payload)

	binDir := filepath.Join(home, ".local/bin")
	hardlinkPath := filepath.Join(home, "stage-rehash-hardlink")
	err = lease.sealStageWithACL(context.Background(), stage, file, true, func(context.Context, int, bool) error {
		return os.Link(filepath.Join(binDir, stage.Name), hardlinkPath)
	})
	_ = lease.RemoveStage(context.Background(), stage)
	if errorCode(err) != CodeRaced {
		t.Fatalf("sealStageWithACL error = %v; want raced", err)
	}
	info, statErr := os.Lstat(hardlinkPath)
	if statErr != nil {
		t.Fatal(statErr)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("shared hardlink mode = %o; want 0600 (Fchmod should not have run)", info.Mode().Perm())
	}
}

type cancelAfterErrChecksContext struct {
	context.Context
	remaining int
	err       error
}

func (c *cancelAfterErrChecksContext) Err() error {
	if c.remaining > 0 {
		c.remaining--
		return nil
	}
	return c.err
}

func TestLifecycleCleanupBootstrapsPreservesCancellation(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	lease, err := LockLifecycle(context.Background(), home)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()

	staleBootstrap := filepath.Join(home, ".w8ro-install.stale-cancel")
	stalePayload := filepath.Join(staleBootstrap, "payload")
	oldTime := time.Now().Add(-2 * time.Hour)
	resetStaleBootstrap := func() {
		if err := os.MkdirAll(staleBootstrap, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(stalePayload, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(staleBootstrap, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}
	}

	homeFD := lease.chain[lease.homeIndex].fd
	now := time.Now()
	canceledHits := 0
	completed := false
	for step := 0; step < 32; step++ {
		resetStaleBootstrap()
		ctx := &cancelAfterErrChecksContext{
			Context:   context.Background(),
			remaining: step,
			err:       context.Canceled,
		}
		err := lease.cleanupBootstraps(ctx, homeFD, now, "")
		if err == nil {
			completed = true
			break
		}
		if errorCode(err) != CodeCanceled || !errors.Is(err, context.Canceled) {
			t.Fatalf("step %d cleanupBootstraps error = %v; want CodeCanceled wrapping context.Canceled", step, err)
		}
		canceledHits++
	}
	if !completed {
		t.Fatal("cleanupBootstraps did not complete within 32 cancellation steps")
	}
	if canceledHits < 5 {
		t.Fatalf("expected cancellation to be exercised across multiple checkpoints, got %d hits", canceledHits)
	}
	if _, statErr := os.Lstat(staleBootstrap); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("staleBootstrap still exists after cleanup completion: %v", statErr)
	}
}

func TestCheckTrustedLifecyclePathResolvedPreservesCancellation(t *testing.T) {
	paths := []string{"/usr"}
	for _, candidate := range []string{"/var", "/tmp", "/bin", "/lib"} {
		info, err := os.Lstat(candidate)
		if err == nil && info.Mode()&os.ModeSymlink != 0 {
			paths = append(paths, candidate)
			break
		}
	}

	for _, targetPath := range paths {
		t.Run(targetPath, func(t *testing.T) {
			canceledHits := 0
			for step := 0; step < 32; step++ {
				ctx := &cancelAfterErrChecksContext{
					Context:   context.Background(),
					remaining: step,
					err:       context.Canceled,
				}
				_, _, err := checkTrustedLifecyclePathResolved(ctx, targetPath, 0)
				if err == nil {
					break
				}
				if errorCode(err) != CodeCanceled || !errors.Is(err, context.Canceled) {
					t.Fatalf("step %d checkTrustedLifecyclePathResolved(%q) = %v; want CodeCanceled wrapping context.Canceled", step, targetPath, err)
				}
				canceledHits++
			}
			if canceledHits < 2 {
				t.Fatalf("expected cancellation across multiple checks for %q, got %d hits", targetPath, canceledHits)
			}
		})
	}
}
