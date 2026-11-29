package localfs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestConfigParentsMissingTailAndNestedLinkSpelling(t *testing.T) {
	root := pathScratch(t)
	mustMkdir(t, filepath.Join(root, "target"), 0700)
	mustMkdir(t, filepath.Join(root, "target", "nested"), 0700)
	for name, target := range map[string]string{
		"relative": "target/nested/..", "absolute": filepath.Join(root, "relative"),
		"dots": "./absolute//./nested/../", "root": "/../../",
	} {
		if err := os.Symlink(target, filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}
	for _, test := range []struct{ path, want string }{
		{filepath.Join(root, "missing", "nested", "config"), filepath.Join(root, "missing", "nested", "config")},
		{filepath.Join(root, "dots", "missing", "nested", "config"), filepath.Join(root, "target", "missing", "nested", "config")},
		{filepath.Join(root, "root", "config"), "/config"},
	} {
		got, err := ResolveConfigParents(context.Background(), test.path)
		if err != nil || got != test.want {
			t.Fatalf("resolved=%q want=%q err=%v", got, test.want, err)
		}
	}
	for _, path := range []string{filepath.Join(root, "missing"), filepath.Join(root, "target", "missing")} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("missing tail created", err)
		}
	}
}

func TestConfigParentsRejectOpenedDirectoryDrift(t *testing.T) {
	for _, drift := range []string{"inode", "uid", "mode", "gid", "removed", "symlink", "retained-parent"} {
		t.Run(drift, func(t *testing.T) {
			root := pathScratch(t)
			parent := filepath.Join(root, "parent")
			mustMkdir(t, parent, 0700)
			mustMkdir(t, filepath.Join(parent, "nested"), 0700)
			stat := func(ctx context.Context, fd int, name string) (fileMetadata, bool, error) {
				entry, missing, err := metadataAt(ctx, fd, name)
				if err != nil || missing {
					return entry, missing, err
				}
				if name == "nested" && drift == "retained-parent" {
					if err := os.Chmod(parent, 0777); err != nil {
						t.Fatal(err)
					}
				}
				if name != "parent" {
					return entry, missing, err
				}
				switch drift {
				case "inode":
					entry.inode++
				case "uid":
					if entry.uid == 0 {
						entry.uid = uint32(unix.Geteuid()) + 1
					} else {
						entry.uid = 0
					}
				case "mode":
					entry.mode ^= 0010
				case "gid":
					entry.gid++
				case "removed", "symlink":
					if err := os.Rename(parent, filepath.Join(root, "detached")); err != nil {
						t.Fatal(err)
					}
					if drift == "symlink" {
						if err := os.Symlink("detached", parent); err != nil {
							t.Fatal(err)
						}
					}
				}
				return entry, missing, err
			}
			before := descriptorCount(t)
			got, err := resolveConfigParents(context.Background(), filepath.Join(parent, "nested", "config"), stat)
			want := CodeParentUnsafe
			if drift == "removed" || drift == "symlink" {
				want = CodeRaced
			}
			if got != "" || errorCode(err) != want {
				t.Fatalf("resolved=%q err=%v want=%s", got, err, want)
			}
			if after := descriptorCount(t); before >= 0 && after > before {
				t.Fatalf("directory drift leaked descriptors: %d -> %d", before, after)
			}
		})
	}
}

func TestConfigParentsCancellationDuringTraversal(t *testing.T) {
	for _, point := range []string{"directory-open", "readlink", "pending-component", "final-descriptors"} {
		t.Run(point, func(t *testing.T) {
			root := pathScratch(t)
			mustMkdir(t, filepath.Join(root, "parent"), 0700)
			if err := os.Symlink("parent", filepath.Join(root, "link")); err != nil {
				t.Fatal(err)
			}
			component := "parent"
			if point == "readlink" || point == "pending-component" {
				component = "link"
			} else if point == "final-descriptors" {
				component = "missing"
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			calls := 0
			stat := func(ctx context.Context, fd int, name string) (fileMetadata, bool, error) {
				entry, missing, err := metadataAt(ctx, fd, name)
				if name == component {
					calls++
					if point != "pending-component" || calls == 2 {
						cancel()
					}
				}
				return entry, missing, err
			}
			got, err := resolveConfigParents(ctx, filepath.Join(root, component, "config"), stat)
			if got != "" || errorCode(err) != CodeCanceled || !errors.Is(err, context.Canceled) {
				t.Fatalf("resolved=%q err=%v", got, err)
			}
		})
	}
}

func TestConfigParentLinkLengthAndErrorPrecedence(t *testing.T) {
	t.Run("native-long-target", func(t *testing.T) {
		root := pathScratch(t)
		link := filepath.Join(root, "link")
		// The kernel rejects targets beyond the resolver's 4097-byte buffer.
		if err := os.Symlink(strings.Repeat("x", 4097), link); !errors.Is(err, unix.ENAMETOOLONG) {
			t.Fatal("oversize native symlink target", err)
		}
	})
	t.Run("read-error-before-stat-error", func(t *testing.T) {
		root := pathScratch(t)
		link := filepath.Join(root, "link")
		if err := os.Symlink(".", link); err != nil {
			t.Fatal(err)
		}
		calls := 0
		stat := func(ctx context.Context, fd int, name string) (fileMetadata, bool, error) {
			entry, missing, err := metadataAt(ctx, fd, name)
			if name == "link" {
				calls++
				if calls == 1 {
					if err := os.Remove(link); err != nil {
						t.Fatal(err)
					}
				} else {
					return fileMetadata{}, false, localError(CodeIOUnavailable, unix.EIO)
				}
			}
			return entry, missing, err
		}
		got, err := resolveConfigParents(context.Background(), filepath.Join(link, "config"), stat)
		if got != "" || calls != 2 || errorCode(err) != CodeRaced || !errors.Is(err, unix.ENOENT) || errors.Is(err, unix.EIO) {
			t.Fatalf("resolved=%q calls=%d err=%v", got, calls, err)
		}
	})
}
