package localfs

import (
	"context"
	"errors"
	"fmt"
	"github.com/abenzerps/w8ro/internal/fsperm"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestConfigParentsResolveAndEnforcePolicy(t *testing.T) {
	for _, test := range []struct {
		name   string
		mode   os.FileMode
		unsafe bool
	}{
		{"private", 0700, false}, {"group_writable", 0775, false}, {"other_writable", 0777, true}, {"sticky", os.ModeSticky | 0777, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			parent := filepath.Join(root, "parent")
			if err := os.Mkdir(parent, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(parent, test.mode); err != nil {
				t.Fatal(err)
			}
			directory := filepath.Join(parent, "missing", "config")
			_, err := ResolveConfigParents(context.Background(), directory)
			if (errorCode(err) == CodeParentUnsafe) != test.unsafe || !test.unsafe && err != nil {
				t.Fatalf("unsafe=%v: %v", test.unsafe, err)
			}
			entries, err := os.ReadDir(parent)
			if err != nil || len(entries) != 0 {
				t.Fatal("parent validation mutated tree")
			}
		})
	}
	// These native paths cover Linux /tmp and macOS /tmp and /var aliases.
	for _, directory := range []string{filepath.Join(t.TempDir(), "config"), "/tmp/w8ro-config-parent-probe"} {
		if _, err := ResolveConfigParents(context.Background(), directory); err != nil {
			t.Fatal(err)
		}
	}
	for _, uid := range []uint32{0, uint32(os.Geteuid())} {
		if !safeConfigParent(fileMetadata{uid: uid, mode: unix.S_IFDIR | unix.S_ISVTX | 0777}) {
			t.Fatal("owned sticky parent rejected")
		}
	}
}

func TestConfigParentSymlinkResolution(t *testing.T) {
	for _, kind := range []string{"relative", "absolute", "dotdot", "unsafe_target", "unsafe_before_dotdot", "loop", "dangling", "file", "foreign_link", "foreign_directory"} {
		t.Run(kind, func(t *testing.T) {
			root := t.TempDir()
			target := filepath.Join(root, "target")
			link := filepath.Join(root, "link")
			if err := os.Mkdir(target, 0700); err != nil {
				t.Fatal(err)
			}
			destination := "target"
			unsafe := false
			switch kind {
			case "absolute":
				destination = target
			case "dotdot":
				if err := os.Mkdir(filepath.Join(target, "nested"), 0700); err != nil {
					t.Fatal(err)
				}
				destination = "target/nested/.."
			case "unsafe_target":
				if err := os.Chmod(target, 0777); err != nil {
					t.Fatal(err)
				}
				unsafe = true
			case "unsafe_before_dotdot":
				if err := os.Mkdir(filepath.Join(target, "nested"), 0777); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(filepath.Join(target, "nested"), 0777); err != nil {
					t.Fatal(err)
				}
				destination = "target/nested/.."
				unsafe = true
			case "loop":
				destination = "link"
				unsafe = true
			case "dangling":
				destination = "missing"
				unsafe = true
			case "file":
				if err := os.WriteFile(filepath.Join(root, "file"), []byte("SENTINEL"), 0600); err != nil {
					t.Fatal(err)
				}
				destination = "file"
				unsafe = true
			case "foreign_link", "foreign_directory":
				unsafe = true
			}
			if err := os.Symlink(destination, link); err != nil {
				t.Fatal(err)
			}
			stat := metadataAt
			if strings.HasPrefix(kind, "foreign_") {
				name := "link"
				if kind == "foreign_directory" {
					name = "target"
				}
				stat = func(ctx context.Context, fd int, component string) (fileMetadata, bool, error) {
					entry, absent, err := metadataAt(ctx, fd, component)
					if component == name {
						entry.uid = uint32(os.Geteuid()) + 1
						if entry.uid == 0 {
							entry.uid = 1
						}
					}
					return entry, absent, err
				}
			}
			got, err := resolveConfigParents(context.Background(), filepath.Join(link, "config"), stat)
			if unsafe {
				if errorCode(err) != CodeParentUnsafe {
					t.Fatalf("expected unsafe, got %v", err)
				}
				return
			}
			canonical, err2 := filepath.EvalSymlinks(target)
			if err != nil || err2 != nil || got != filepath.Join(canonical, "config") {
				t.Fatalf("resolution mismatch: %v %v", err, err2)
			}
		})
	}
}

func TestConfigParentSymlinkHopLimit(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for i := 32; i >= 0; i-- {
		target := "target"
		if i < 32 {
			target = fmt.Sprintf("link%d", i+1)
		}
		if err := os.Symlink(target, filepath.Join(root, fmt.Sprintf("link%d", i))); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(root, "target"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveConfigParents(context.Background(), filepath.Join(root, "link1", "config")); err != nil {
		t.Fatal("32 links rejected", err)
	}
	if _, err := ResolveConfigParents(context.Background(), filepath.Join(root, "link0", "config")); errorCode(err) != CodeParentUnsafe {
		t.Fatal("33 links admitted", err)
	}
}

func TestConfigParentsKeepTargetPolicySeparate(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "config")
	if err := os.Symlink("missing", target); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveConfigParents(context.Background(), target); err != nil {
		t.Fatal("target was inspected by parent policy", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := ResolveConfigParents(ctx, target); !errors.Is(err, context.Canceled) {
		t.Fatal("cancellation lost", err)
	}
	for _, invalid := range []string{"relative", "/bad\x00path"} {
		if _, err := ResolveConfigParents(context.Background(), invalid); errorCode(err) != CodeInvalidArgument {
			t.Fatal("invalid path admitted")
		}
	}
	if _, err := ResolveConfigParents(nil, target); errorCode(err) != CodeInvalidArgument {
		t.Fatal("nil context admitted")
	}
}

func TestConfigParentsPreserveIOErrorsAndRejectLinkDrift(t *testing.T) {
	for _, mode := range []string{"io_before_link", "io_after_link", "link_drift"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			if err := os.Mkdir(filepath.Join(root, "target"), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("target", filepath.Join(root, "link")); err != nil {
				t.Fatal(err)
			}
			calls := 0
			stat := func(ctx context.Context, fd int, name string) (fileMetadata, bool, error) {
				entry, absent, err := metadataAt(ctx, fd, name)
				if name == "link" {
					calls++
					if mode == "io_before_link" || mode == "io_after_link" && calls == 2 {
						return fileMetadata{}, false, localError(CodeIOUnavailable, unix.EIO)
					}
					if mode == "link_drift" && calls == 2 {
						entry.inode++
					}
				}
				return entry, absent, err
			}
			_, err := resolveConfigParents(context.Background(), filepath.Join(root, "link", "config"), stat)
			if mode == "link_drift" {
				if errorCode(err) != CodeParentUnsafe {
					t.Fatal("link drift admitted", err)
				}
			} else if errorCode(err) != CodeIOUnavailable || !errors.Is(err, unix.EIO) {
				t.Fatal("I/O classification lost", err)
			}
		})
	}
}

func TestConfigParentsRejectNoncanonicalInput(t *testing.T) {
	root := t.TempDir()
	for _, directory := range []string{root + "/config/", root + "/link/../config", root + "//config", root + "/./config"} {
		if _, err := ResolveConfigParents(context.Background(), directory); errorCode(err) != CodeInvalidArgument {
			t.Fatal("noncanonical path admitted", err)
		}
	}
}

func TestConfigParentReadlinkRetriesAndClassifiesRaces(t *testing.T) {
	for _, test := range []struct {
		name       string
		failure    error
		interrupts int
		want       Code
	}{
		{"replaced", unix.EINVAL, 0, CodeRaced}, {"removed", unix.ENOENT, 0, CodeRaced},
		{"retry", nil, 2, ""}, {"exhausted", nil, maximumEINTRRetries, CodeIOUnavailable}, {"io", unix.EIO, 0, CodeIOUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			read := func(int, string, []byte) (int, error) {
				calls++
				if calls <= test.interrupts {
					return 0, unix.EINTR
				}
				return 1, test.failure
			}
			_, err := readConfigParentLink(context.Background(), 0, "link", make([]byte, 16), read)
			if errorCode(err) != test.want {
				t.Fatal("wrong readlink class", err)
			}
			wantCalls := test.interrupts + 1
			if test.interrupts == maximumEINTRRetries {
				wantCalls = maximumEINTRRetries
			}
			if calls != wantCalls {
				t.Fatalf("calls=%d want %d", calls, wantCalls)
			}
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	_, err := readConfigParentLink(ctx, 0, "link", make([]byte, 16), func(int, string, []byte) (int, error) { calls++; cancel(); return 0, unix.EINTR })
	if !errors.Is(err, context.Canceled) || calls != 1 {
		t.Fatal("retry ignored caller cancellation", err)
	}
}

func TestConfigParentsRejectLinkReplacementRace(t *testing.T) {
	for _, replacement := range []string{"file", "absent"} {
		t.Run(replacement, func(t *testing.T) {
			root := t.TempDir()
			link := filepath.Join(root, "link")
			if err := os.Symlink(".", link); err != nil {
				t.Fatal(err)
			}
			changed := false
			stat := func(ctx context.Context, fd int, name string) (fileMetadata, bool, error) {
				entry, missing, err := metadataAt(ctx, fd, name)
				if name == "link" && !changed {
					changed = true
					if err := os.Remove(link); err != nil {
						t.Fatal(err)
					}
					if replacement == "file" {
						if err := os.WriteFile(link, []byte("SENTINEL"), 0600); err != nil {
							t.Fatal(err)
						}
					}
				}
				return entry, missing, err
			}
			_, err := resolveConfigParents(context.Background(), filepath.Join(link, "config"), stat)
			if errorCode(err) != CodeRaced {
				t.Fatal("replacement race lost", err)
			}
		})
	}
}

func TestConfigAncestorFailureDoesNotCarryOwnedPermissionPath(t *testing.T) {
	home := t.TempDir()
	parent := filepath.Join(home, ".config")
	if err := os.Mkdir(parent, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0777); err != nil {
		t.Fatal(err)
	}
	_, err := ResolveConfigParents(context.Background(), filepath.Join(parent, "opencode"))
	var typed *Error
	var violation *fsperm.Violation
	if !errors.As(err, &typed) || typed.Code() != CodeParentUnsafe || errors.As(err, &violation) {
		t.Fatalf("ancestor classification: %v", err)
	}
}
