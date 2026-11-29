package localfs

import (
	"bytes"
	"context"
	"errors"
	"github.com/abenzerps/w8ro/internal/fsperm"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

func pathScratch(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	return root
}
func pathAppend(data []byte, _ bool) ([]byte, error) {
	return append(data, []byte("# sentinel\n")...), nil
}
func noPathTemps(t *testing.T, root string) {
	t.Helper()
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".w8ro.path.") {
			t.Fatal("temporary remained")
		}
	}
}

func TestLifecyclePathAdmission(t *testing.T) {
	for _, private := range []bool{false, true} {
		t.Run(map[bool]string{false: "strict", true: "private-group"}[private], func(t *testing.T) {
			groupAllowed := private && runtime.GOOS == "linux"
			for _, mode := range []os.FileMode{0600, 0640, 0644, 0666, 0400, 0444, 0700, 0660, 0664, os.ModeSetuid | 0600, os.ModeSetgid | 0644} {
				t.Run(mode.String(), func(t *testing.T) {
					root := pathScratch(t)
					path := filepath.Join(root, "rc")
					if err := os.WriteFile(path, []byte("user\n"), 0600); err != nil {
						t.Fatal(err)
					}
					if err := os.Chmod(path, mode); err != nil {
						t.Fatal(err)
					}
					before, _ := os.Stat(path)
					added, err := UpdateLifecyclePath(pathPermissionContext(t, path, private), path, "", pathAppend)
					want := mode == 0600 || mode == 0640 || mode == 0644 || groupAllowed && (mode == 0660 || mode == 0664)
					if (err == nil) != want || added != want {
						t.Fatalf("%o: added %v err %v", mode, added, err)
					}
					after, _ := os.Stat(path)
					if before.Mode() != after.Mode() {
						t.Fatal("mode changed")
					}
					if !want {
						data, _ := os.ReadFile(path)
						if string(data) != "user\n" || !os.SameFile(before, after) {
							t.Fatal("rejected file changed")
						}
					}
					noPathTemps(t, root)
				})
			}
			for _, kind := range []string{"symlink", "hardlink", "fifo", "directory", "parent-readonly", "parent-group", "size", "lines", "output-size", "owner"} {
				t.Run(kind, func(t *testing.T) {
					root := pathScratch(t)
					path := filepath.Join(root, "rc")
					switch kind {
					case "symlink":
						if err := os.WriteFile(filepath.Join(root, "other"), []byte("foreign"), 0600); err != nil {
							t.Fatal(err)
						}
						if err := os.Symlink("other", path); err != nil {
							t.Fatal(err)
						}
					case "hardlink":
						if err := os.WriteFile(path, []byte("foreign"), 0600); err != nil {
							t.Fatal(err)
						}
						if err := os.Link(path, filepath.Join(root, "other")); err != nil {
							t.Fatal(err)
						}
					case "fifo":
						if err := unix.Mkfifo(path, 0600); err != nil {
							t.Fatal(err)
						}
					case "directory":
						if err := os.Mkdir(path, 0700); err != nil {
							t.Fatal(err)
						}
					case "parent-readonly":
						if err := os.Chmod(root, 0500); err != nil {
							t.Fatal(err)
						}
						defer os.Chmod(root, 0700)
					case "parent-group":
						if err := os.Chmod(root, 0770); err != nil {
							t.Fatal(err)
						}
					case "size":
						if err := os.WriteFile(path, bytes.Repeat([]byte{'x'}, (1<<20)+1), 0600); err != nil {
							t.Fatal(err)
						}
					case "lines":
						if err := os.WriteFile(path, bytes.Repeat([]byte{'\n'}, 65537), 0600); err != nil {
							t.Fatal(err)
						}
					case "output-size":
						if err := os.WriteFile(path, bytes.Repeat([]byte{'x'}, 1<<20), 0600); err != nil {
							t.Fatal(err)
						}
					case "owner":
						meta := fileMetadata{uid: uint32(os.Geteuid() + 1), mode: 0100600, linkCount: 1}
						if safeLifecyclePathFile(meta, fsperm.Policy{}) {
							t.Fatal("foreign owner")
						}
						return
					}
					added, err := UpdateLifecyclePath(pathPermissionContext(t, root, private), path, "", pathAppend)
					want := kind == "parent-group" && groupAllowed
					if (err == nil) != want || added != want {
						t.Fatalf("%s: added=%v err=%v want=%v", kind, added, err, want)
					}
					if want {
						data, err := os.ReadFile(path)
						if err != nil || string(data) != "# sentinel\n" {
							t.Fatalf("accepted parent contents %q %v", data, err)
						}
					}
					noPathTemps(t, root)
				})
			}
			for _, size := range []int{1 << 20, 65536} {
				root := pathScratch(t)
				path := filepath.Join(root, "rc")
				data := bytes.Repeat([]byte{'x'}, size)
				if size == 65536 {
					data = bytes.Repeat([]byte{'\n'}, size)
				}
				if err := os.WriteFile(path, data, 0600); err != nil {
					t.Fatal(err)
				}
				if _, err := UpdateLifecyclePath(pathPermissionContext(t, root, private), path, "", func(data []byte, _ bool) ([]byte, error) { return data, nil }); err != nil {
					t.Fatal("boundary rejected", err)
				}
			}
		})
	}
}

func TestLifecyclePathSnapshotsAndPublish(t *testing.T) {
	for _, existing := range []bool{false, true} {
		for _, point := range []string{"none", "snapshot", "write", "sync", "close", "publish", "published", "directory-sync"} {
			for _, cancel := range []bool{false, true} {
				t.Run(strings.Join([]string{point, map[bool]string{false: "error", true: "cancel"}[cancel], map[bool]string{false: "absent", true: "existing"}[existing]}, "/"), func(t *testing.T) {
					root := pathScratch(t)
					path := filepath.Join(root, "rc")
					if existing {
						mustWrite(t, path, 0640, []byte("user\n"))
					}
					ctx, stop := context.WithCancel(context.Background())
					defer stop()
					sentinel := errors.New("sentinel")
					hook := func(at string) error {
						if point != at {
							return nil
						}
						if cancel {
							stop()
							return nil
						}
						return sentinel
					}
					added, err := updateLifecyclePath(ctx, path, "", pathAppend, hook)
					committed := point == "none" || point == "published" || point == "directory-sync"
					if point == "none" {
						if err != nil {
							t.Fatal(err)
						}
					} else if err == nil {
						t.Fatal("fault ignored")
					}
					if added != committed {
						t.Fatalf("added=%v committed=%v", added, committed)
					}
					data, readErr := os.ReadFile(path)
					want := ""
					if existing {
						want = "user\n"
					}
					if committed {
						want += "# sentinel\n"
					}
					if (!existing && !committed && !os.IsNotExist(readErr)) || ((existing || committed) && (readErr != nil || string(data) != want)) {
						t.Fatalf("partial target %q %v; want %q", data, readErr, want)
					}
					if committed {
						info, _ := os.Stat(path)
						wantMode := os.FileMode(0600)
						if existing {
							wantMode = 0640
						}
						if info.Mode().Perm() != wantMode {
							t.Fatal("mode")
						}
					}
					noPathTemps(t, root)
				})
			}
		}
	}
	for _, noOp := range []bool{false, true} {
		root := pathScratch(t)
		path := filepath.Join(root, "rc")
		if err := os.WriteFile(path, []byte("user\n"), 0600); err != nil {
			t.Fatal(err)
		}
		update := pathAppend
		if noOp {
			update = func(data []byte, _ bool) ([]byte, error) { return data, nil }
		}
		_, err := updateLifecyclePath(context.Background(), path, "", update, func(point string) error {
			if point == "snapshot" {
				return os.WriteFile(path, []byte("edit\n"), 0600)
			}
			return nil
		})
		if err == nil {
			t.Fatal("drift accepted")
		}
		data, _ := os.ReadFile(path)
		if string(data) != "edit\n" {
			t.Fatal("editor clobbered")
		}
		noPathTemps(t, root)
	}
	root := pathScratch(t)
	path := filepath.Join(root, "rc")
	_, err := updateLifecyclePath(context.Background(), path, "", pathAppend, func(point string) error {
		if point == "publish" {
			return os.WriteFile(path, []byte("racing writer\n"), 0600)
		}
		return nil
	})
	if err == nil {
		t.Fatal("absent race clobbered")
	}
	data, _ := os.ReadFile(path)
	if string(data) != "racing writer\n" {
		t.Fatal("clobber")
	}
	noPathTemps(t, root)
}

func TestLifecyclePathNoOpAndUnreadableAttributes(t *testing.T) {
	root := pathScratch(t)
	path := filepath.Join(root, "rc")
	if err := os.WriteFile(path, []byte("# sentinel\n"), 0644); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	added, err := UpdateLifecyclePath(context.Background(), path, "", func(data []byte, _ bool) ([]byte, error) { return data, nil })
	if err != nil || added {
		t.Fatalf("no-op: %v/%v", added, err)
	}
	after, err := os.Stat(path)
	if err != nil || !os.SameFile(before, after) || before.Mode() != after.Mode() || !before.ModTime().Equal(after.ModTime()) {
		t.Fatal("no-op changed file")
	}
	noPathTemps(t, root)
	if lifecyclePathAttributes(-1, false) == nil || lifecyclePathAttributes(-1, true) == nil {
		t.Fatal("unreadable attribute list accepted")
	}
}

func TestLifecyclePathPublishedClosingFailures(t *testing.T) {
	for _, existing := range []bool{false, true} {
		for _, point := range []string{"directory-sync", "post-publish-snapshot", "temp-unlink", "first-signal"} {
			if existing && point == "temp-unlink" {
				continue
			}
			t.Run(map[bool]string{false: "absent/", true: "existing/"}[existing]+point, func(t *testing.T) {
				root := pathScratch(t)
				path := filepath.Join(root, "rc")
				if existing {
					if err := os.WriteFile(path, []byte("user\n"), 0640); err != nil {
						t.Fatal(err)
					}
				}
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				reached := false
				sentinel := errors.New("closing failure")
				added, err := updateLifecyclePath(ctx, path, "", pathAppend, func(at string) error {
					if point == "first-signal" && at == "published" {
						reached = true
						cancel()
						return nil
					}
					if at == point {
						reached = true
						return sentinel
					}
					return nil
				})
				if !reached || !added || err == nil {
					t.Fatalf("checkpoint=%v added=%v err=%v", reached, added, err)
				}
				if point == "first-signal" && !errors.Is(err, context.Canceled) {
					t.Fatal("cancellation lost", err)
				}
				data, readErr := os.ReadFile(path)
				want := "# sentinel\n"
				if existing {
					want = "user\n" + want
				}
				if readErr != nil || string(data) != want {
					t.Fatalf("target %q %v", data, readErr)
				}
				info, statErr := os.Stat(path)
				if statErr != nil {
					t.Fatal(statErr)
				}
				stat := info.Sys().(*syscall.Stat_t)
				if stat.Nlink != 1 {
					t.Fatalf("publish did not clean temp link: %d", stat.Nlink)
				}
				noPathTemps(t, root)
			})
		}
	}
}

func pathPermissionContext(t *testing.T, path string, private bool) context.Context {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatal("missing filesystem identity")
	}
	return fsperm.WithTestPolicy(context.Background(), fsperm.Policy{Owner: uint32(os.Geteuid()), Primary: stat.Gid, Private: private})
}

func TestOpenLifecycleDirectoryStepPreservesACLErrorAndCancellation(t *testing.T) {
	parentDir := pathScratch(t)
	childName := "leaf"
	childDir := filepath.Join(parentDir, childName)
	if err := os.Mkdir(childDir, 0o700); err != nil {
		t.Fatal(err)
	}
	parentFD, err := openAt(context.Background(), unix.AT_FDCWD, parentDir, openDirectoryFlags)
	if err != nil {
		t.Fatal(err)
	}
	defer closeDescriptor(parentFD)

	entry, absent, err := metadataAt(context.Background(), parentFD, childName)
	if err != nil || absent {
		t.Fatalf("metadataAt: absent=%v err=%v", absent, err)
	}
	policy := fsperm.Policy{Owner: uint32(os.Geteuid())}

	sentinel := errors.New("acl check failed")
	for _, tc := range []struct {
		name     string
		aclErr   error
		wantCode Code
		wantErr  error
	}{
		{name: "acl-failure", aclErr: sentinel, wantCode: CodeParentUnsafe, wantErr: sentinel},
		{name: "canceled", aclErr: context.Canceled, wantCode: CodeCanceled, wantErr: context.Canceled},
		{name: "deadline", aclErr: context.DeadlineExceeded, wantCode: CodeCanceled, wantErr: context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			link, _, err := openLifecycleDirectoryStepWithACL(
				context.Background(), parentFD, childName, childDir, 1, entry, true, true, policy, false,
				func(context.Context, int, bool) error { return tc.aclErr },
			)
			if link.fd > 0 {
				closeDescriptor(link.fd)
			}
			if errorCode(err) != tc.wantCode || !errors.Is(err, tc.wantErr) {
				t.Fatalf("error = %v; want code=%q err=%v", err, tc.wantCode, tc.wantErr)
			}
		})
	}

	t.Run("unsafe-mode-skips-acl", func(t *testing.T) {
		if err := os.Chmod(childDir, 0o777); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Chmod(childDir, 0o700) }()
		unsafeEntry, absent, err := metadataAt(context.Background(), parentFD, childName)
		if err != nil || absent {
			t.Fatalf("metadataAt: absent=%v err=%v", absent, err)
		}
		aclCalled := false
		link, _, err := openLifecycleDirectoryStepWithACL(
			context.Background(), parentFD, childName, childDir, 1, unsafeEntry, true, true, policy, false,
			func(context.Context, int, bool) error {
				aclCalled = true
				return sentinel
			},
		)
		if link.fd > 0 {
			closeDescriptor(link.fd)
		}
		if aclCalled {
			t.Fatal("lifecycleACL called for unsafe mode directory")
		}
		if errorCode(err) != CodeParentUnsafe || errors.Is(err, sentinel) {
			t.Fatalf("error = %v; want parent_unsafe without ACL error", err)
		}
	})
}
