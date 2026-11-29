package localfs

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestLifecyclePathCallbackFailureAndAbsentNoOp(t *testing.T) {
	for _, existing := range []bool{false, true} {
		for _, outcome := range []string{"error", "oversize", "too-many-lines", "no-op"} {
			t.Run(map[bool]string{false: "absent/", true: "existing/"}[existing]+outcome, func(t *testing.T) {
				root := pathScratch(t)
				path := filepath.Join(root, "rc")
				original := []byte("user\n")
				if existing {
					mustWrite(t, path, 0600, original)
				}
				sentinel := errors.New("callback failed")
				var points []string
				calls := 0
				added, err := updateLifecyclePath(context.Background(), path, "", func(data []byte, exists bool) ([]byte, error) {
					calls++
					if exists != existing || existing && !bytes.Equal(data, original) || !existing && data != nil {
						t.Fatal("callback received a different snapshot")
					}
					switch outcome {
					case "error":
						if len(data) != 0 {
							data[0] = 'x'
						}
						return data, sentinel
					case "oversize":
						return bytes.Repeat([]byte{'x'}, lifecyclePathLimit+1), nil
					case "too-many-lines":
						return bytes.Repeat([]byte{'\n'}, 65537), nil
					default:
						return data, nil
					}
				}, func(point string) error { points = append(points, point); return nil })
				if added || calls != 1 {
					t.Fatalf("added=%v callback calls=%d", added, calls)
				}
				if outcome == "no-op" {
					if err != nil || !reflect.DeepEqual(points, []string{"snapshot"}) {
						t.Fatalf("no-op: points=%v err=%v", points, err)
					}
				} else if errorCode(err) != CodeTargetUnsafe || len(points) != 0 || (outcome == "error" && !errors.Is(err, sentinel)) {
					t.Fatalf("callback failure: points=%v err=%v", points, err)
				}
				data, readErr := os.ReadFile(path)
				if existing && (readErr != nil || !bytes.Equal(data, original)) || !existing && !errors.Is(readErr, os.ErrNotExist) {
					t.Fatal("callback failure or no-op changed target", readErr)
				}
				noPathTemps(t, root)
			})
		}
	}
}

func TestLifecyclePathCallbackCanEditInputInPlace(t *testing.T) {
	root := pathScratch(t)
	path := filepath.Join(root, "rc")
	mustWrite(t, path, 0600, []byte("user\n"))
	added, err := UpdateLifecyclePath(context.Background(), path, "", func(data []byte, exists bool) ([]byte, error) {
		if !exists || string(data) != "user\n" {
			t.Fatal("callback snapshot")
		}
		copy(data, "edit\n")
		return data, nil
	})
	if err != nil || !added {
		t.Fatalf("in-place callback: added=%v err=%v", added, err)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "edit\n" {
		t.Fatal("callback edit not published", err)
	}
	noPathTemps(t, root)
}

func TestLifecyclePathCreateFromBoundary(t *testing.T) {
	for _, outcome := range []string{"create", "callback-error", "missing-base", "outside-base", "relative-base", "unclean-base", "linked-parent"} {
		t.Run(outcome, func(t *testing.T) {
			root := pathScratch(t)
			path := filepath.Join(root, "new", "nested", "rc")
			createFrom := root
			switch outcome {
			case "missing-base":
				createFrom = filepath.Join(root, "new")
			case "outside-base":
				createFrom = filepath.Join(root, "elsewhere")
			case "relative-base":
				createFrom = "relative"
			case "unclean-base":
				createFrom = root + "/."
			case "linked-parent":
				mustMkdir(t, filepath.Join(root, "real"), 0700)
				if err := os.Symlink("real", filepath.Join(root, "new")); err != nil {
					t.Fatal(err)
				}
			}
			calls := 0
			sentinel := errors.New("callback failed")
			added, err := UpdateLifecyclePath(context.Background(), path, createFrom, func(data []byte, exists bool) ([]byte, error) {
				calls++
				if exists || data != nil {
					t.Fatal("new target reported as existing")
				}
				if outcome == "callback-error" {
					return nil, sentinel
				}
				return []byte("# sentinel\n"), nil
			})
			switch outcome {
			case "create", "callback-error":
				if calls != 1 || added != (outcome == "create") || outcome == "create" && err != nil || outcome == "callback-error" && (errorCode(err) != CodeTargetUnsafe || !errors.Is(err, sentinel)) {
					t.Fatalf("calls=%d added=%v err=%v", calls, added, err)
				}
				for _, directory := range []string{filepath.Join(root, "new"), filepath.Dir(path)} {
					info, err := os.Stat(directory)
					if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
						t.Fatal("private parents not retained", err)
					}
				}
				noPathTemps(t, filepath.Dir(path))
			default:
				if calls != 0 || added || errorCode(err) != CodeParentUnsafe {
					t.Fatalf("invalid createFrom: calls=%d added=%v err=%v", calls, added, err)
				}
			}
			data, readErr := os.ReadFile(path)
			if outcome == "create" {
				if readErr != nil || string(data) != "# sentinel\n" {
					t.Fatal("new target contents", readErr)
				}
			} else if !errors.Is(readErr, os.ErrNotExist) {
				t.Fatal("failed update created target", readErr)
			}
		})
	}
}

func TestLifecyclePathInvalidArgumentsAndCreatedCheckpoint(t *testing.T) {
	root := pathScratch(t)
	path := filepath.Join(root, "rc")
	for _, test := range []struct {
		ctx    context.Context
		path   string
		update func([]byte, bool) ([]byte, error)
	}{
		{nil, path, pathAppend}, {context.Background(), path, nil},
		{context.Background(), "relative", pathAppend}, {context.Background(), root + "/./rc", pathAppend},
	} {
		added, err := UpdateLifecyclePath(test.ctx, test.path, "", test.update)
		if added || errorCode(err) != CodeInvalidArgument {
			t.Fatal("invalid argument admitted", err)
		}
	}
	for _, cancel := range []bool{false, true} {
		ctx, stop := context.WithCancel(context.Background())
		sentinel := errors.New("created checkpoint failed")
		var points []string
		added, err := updateLifecyclePath(ctx, path, "", pathAppend, func(point string) error {
			points = append(points, point)
			if point == "created" {
				if cancel {
					stop()
					return nil
				}
				return sentinel
			}
			return nil
		})
		stop()
		want := sentinel
		if cancel {
			want = context.Canceled
		}
		if added || !errors.Is(err, want) || !reflect.DeepEqual(points, []string{"snapshot", "created"}) {
			t.Fatalf("created: added=%v points=%v err=%v", added, points, err)
		}
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("created checkpoint published target", err)
		}
		noPathTemps(t, root)
	}
}

func pathTemporary(t *testing.T, root string) string {
	t.Helper()
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	var temporary string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".w8ro.path.") {
			if temporary != "" {
				t.Fatal("multiple temporaries")
			}
			temporary = filepath.Join(root, entry.Name())
		}
	}
	if temporary == "" {
		t.Fatal("temporary absent")
	}
	return temporary
}

func TestLifecyclePathPublishCheckpointOrder(t *testing.T) {
	for _, existing := range []bool{false, true} {
		t.Run(map[bool]string{false: "absent", true: "existing"}[existing], func(t *testing.T) {
			root := pathScratch(t)
			path := filepath.Join(root, "rc")
			if existing {
				mustWrite(t, path, 0640, []byte("user\n"))
			}
			original, _ := os.Stat(path)
			expected := "# sentinel\n"
			if existing {
				expected = "user\n" + expected
			}
			var staged os.FileInfo
			var points []string
			added, err := updateLifecyclePath(context.Background(), path, "", pathAppend, func(point string) error {
				points = append(points, point)
				switch point {
				case "created", "write", "sync", "close", "publish":
					temp := pathTemporary(t, root)
					info, err := os.Lstat(temp)
					if err != nil || !info.Mode().IsRegular() {
						t.Fatal("stage not regular", err)
					}
					if point == "created" {
						staged = info
						if info.Mode().Perm() != 0600 || info.Size() != 0 {
							t.Fatal("initial stage mode or size")
						}
					}
					data, err := os.ReadFile(temp)
					if err != nil {
						t.Fatal(err)
					}
					if point == "write" && string(data) != expected[:len(expected)/2] || (point == "sync" || point == "close" || point == "publish") && string(data) != expected {
						t.Fatal("stage contents out of order")
					}
					current, statErr := os.Stat(path)
					if existing && (statErr != nil || !os.SameFile(original, current)) || !existing && !errors.Is(statErr, os.ErrNotExist) {
						t.Fatal("target published before publish checkpoint", statErr)
					}
				case "temp-unlink", "published", "directory-sync", "post-publish-snapshot":
					current, err := os.Stat(path)
					if err != nil || !os.SameFile(staged, current) {
						t.Fatal("published target has a different inode", err)
					}
					data, err := os.ReadFile(path)
					if err != nil || string(data) != expected {
						t.Fatal("published target contents", err)
					}
					var meta unix.Stat_t
					if err := unix.Lstat(path, &meta); err != nil {
						t.Fatal(err)
					}
					wantLinks := uint64(1)
					if point == "temp-unlink" {
						wantLinks = 2
					} else {
						noPathTemps(t, root)
					}
					if uint64(meta.Nlink) != wantLinks {
						t.Fatal("temporary unlink out of order")
					}
				}
				return nil
			})
			want := []string{"snapshot", "created", "write", "sync", "close", "publish"}
			if !existing {
				want = append(want, "temp-unlink")
			}
			want = append(want, "published", "directory-sync", "post-publish-snapshot")
			if err != nil || !added || !reflect.DeepEqual(points, want) {
				t.Fatalf("added=%v points=%v err=%v", added, points, err)
			}
		})
	}
}

func TestLifecyclePathRejectsStageAndPublishedDrift(t *testing.T) {
	for _, drift := range []string{"staged-content", "staged-mode", "sealed-content", "replacement-temp", "published-content"} {
		t.Run(drift, func(t *testing.T) {
			root := pathScratch(t)
			path := filepath.Join(root, "rc")
			mustWrite(t, path, 0600, []byte("user\n"))
			var replacement string
			added, err := updateLifecyclePath(context.Background(), path, "", pathAppend, func(point string) error {
				switch {
				case drift == "staged-content" && point == "sync", drift == "sealed-content" && point == "publish":
					return os.WriteFile(pathTemporary(t, root), []byte("editor\n"), 0600)
				case drift == "staged-mode" && point == "sync":
					return os.Chmod(pathTemporary(t, root), 0400)
				case drift == "replacement-temp" && point == "publish":
					replacement = pathTemporary(t, root)
					if err := os.Rename(replacement, filepath.Join(root, "detached")); err != nil {
						return err
					}
					return os.WriteFile(replacement, []byte("editor\n"), 0600)
				case drift == "published-content" && point == "post-publish-snapshot":
					return os.WriteFile(path, []byte("editor\n"), 0600)
				}
				return nil
			})
			wantCode := CodeRaced
			if drift == "staged-mode" {
				wantCode = CodeTemporaryUnsafe
			}
			if added != (drift == "published-content") || errorCode(err) != wantCode {
				t.Fatalf("added=%v err=%v want=%s", added, err, wantCode)
			}
			want := "user\n"
			if added {
				want = "editor\n"
			}
			data, readErr := os.ReadFile(path)
			if readErr != nil || string(data) != want {
				t.Fatal("drift overwrote target", readErr)
			}
			if replacement != "" {
				data, err := os.ReadFile(replacement)
				if err != nil || string(data) != "editor\n" {
					t.Fatal("cleanup removed a replacement temporary", err)
				}
			} else {
				noPathTemps(t, root)
			}
		})
	}
}
