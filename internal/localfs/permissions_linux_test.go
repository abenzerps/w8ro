//go:build linux

package localfs

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"github.com/abenzerps/w8ro/internal/posixacl"
	"os"
	"path/filepath"
	"testing"

	"github.com/abenzerps/w8ro/internal/fsperm"
	"github.com/abenzerps/w8ro/internal/testhome"
	"golang.org/x/sys/unix"
)

func TestOwnedPermissionCallSites(t *testing.T) {
	uid := uint32(os.Geteuid())
	private := fsperm.Policy{Owner: uid, Primary: 1234, Private: true}
	meta := fileMetadata{uid: uid, gid: 1234, mode: unix.S_IFDIR | 0775}
	for _, tt := range []struct {
		name  string
		check func(fsperm.Policy) bool
	}{
		{"state-parent", func(p fsperm.Policy) bool { return isSafeParent(meta, p) }},
		{"lifecycle-ancestor", func(p fsperm.Policy) bool { return safeLifecycleDirectory(meta, false, p) }},
		{"lifecycle-leaf", func(p fsperm.Policy) bool { return safeLifecycleDirectory(meta, true, p) }},
		{"PATH-file-group-only", func(p fsperm.Policy) bool {
			return safeLifecyclePathFile(fileMetadata{uid: uid, gid: 1234, mode: unix.S_IFREG | 0660, linkCount: 1}, p)
		}},
		{"PATH-file", func(p fsperm.Policy) bool {
			return safeLifecyclePathFile(fileMetadata{uid: uid, gid: 1234, mode: unix.S_IFREG | 0664, linkCount: 1}, p)
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if !tt.check(private) {
				t.Fatal("private group rejected")
			}
			shared := private
			shared.Private = false
			if tt.check(shared) {
				t.Fatal("shared group accepted")
			}
		})
	}
	if !safeConfigParent(meta) {
		t.Fatal("config ancestor group rule changed")
	}
	meta.uid = 0
	if isSafeParent(meta, private) || safeLifecycleDirectory(meta, false, private) {
		t.Fatal("root-owned group-write rule changed")
	}
}

func TestLifecyclePrivateGroupPathFile(t *testing.T) {
	home := t.TempDir()
	if err := os.Chmod(home, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, ".bashrc")
	if err := os.WriteFile(path, []byte("# user\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0664); err != nil {
		t.Fatal(err)
	}
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		t.Fatal(err)
	}
	ctx := fsperm.WithTestPolicy(context.Background(), fsperm.Policy{Owner: st.Uid, Primary: st.Gid, Private: true})
	added, err := UpdateLifecyclePath(ctx, path, "", func(data []byte, _ bool) ([]byte, error) { return append(data, []byte("# added\n")...), nil })
	if err != nil || !added {
		t.Fatalf("private path: %v %v", added, err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0664 {
		t.Fatal("mode changed")
	}
	strict := fsperm.WithTestPolicy(context.Background(), fsperm.Policy{Owner: st.Uid})
	_, err = UpdateLifecyclePath(strict, path, "", func(data []byte, _ bool) ([]byte, error) { return data, nil })
	var violation *fsperm.Violation
	if !errors.As(err, &violation) || violation.Path != path {
		t.Fatalf("shared path rejection lost: %v", err)
	}
}

func TestStateParentRejectsNamedACLWrite(t *testing.T) {
	for _, kind := range []string{"user", "group", "basic", "absent", "error", "unsupported"} {
		t.Run(kind, func(t *testing.T) {
			// Allocate beneath the isolated test HOME (0700 under CI-checked
			// non-sticky ancestors) rather than the checkout or a sticky /tmp.
			home := testhome.PrivateDir(t, ".acl-parent-")
			if err := os.Chmod(home, 0775); err != nil {
				t.Fatal(err)
			}
			var stat unix.Stat_t
			if err := unix.Stat(home, &stat); err != nil {
				t.Fatal(err)
			}
			scoped, err := NewScopedEntry(filepath.Join(home, ".w8ro"), mustName(t, "state.json"), mustName(t, "mutation.lock"))
			if err != nil {
				t.Fatal(err)
			}
			ops := privateACLFixture(kind)
			probes := 0
			scoped.acl.ops.fgetxattr = func(fd int, attr string, dest []byte) (int, error) {
				probes++
				return ops.Fgetxattr(fd, attr, dest)
			}
			ctx := fsperm.WithTestPolicy(context.Background(), fsperm.Policy{Owner: stat.Uid, Primary: stat.Gid, Private: true})
			fd, err := scoped.openParent(ctx)
			if fd >= 0 {
				defer closeDescriptor(fd)
			}
			want := kind == "basic" || kind == "absent"
			if (err == nil) != want || probes == 0 {
				t.Fatalf("ACL %s: err=%v allowed=%v probes=%d", kind, err, want, probes)
			}
			if !want {
				cause := fsperm.ErrPrivateACL
				if kind == "error" {
					cause = unix.EIO
				}
				if kind == "unsupported" {
					cause = unix.ENOTSUP
				}
				if errorCode(err) != CodeParentUnsafe || !errors.Is(err, cause) {
					t.Fatalf("rejection missed ACL cause %v: %v", cause, err)
				}
				t.Logf("ACL rejection cause verified: %v", cause)
			}
		})
	}
}

func TestStateParentACLCancellation(t *testing.T) {
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
		t.Run(cause.Error(), func(t *testing.T) {
			scoped, err := NewScopedEntry("/SENTINEL/state", mustName(t, "state.json"), mustName(t, "mutation.lock"))
			if err != nil {
				t.Fatal(err)
			}
			scoped.acl.ops.fgetxattr = func(int, string, []byte) (int, error) { return 0, cause }
			ctx := context.Background()
			if cause == context.Canceled {
				canceled, cancel := context.WithCancel(ctx)
				cancel()
				ctx = canceled
			}
			err = scoped.checkParentACL(ctx, -1, fileMetadata{mode: 0775})
			if errorCode(err) != CodeCanceled || !errors.Is(err, cause) {
				t.Fatalf("cancellation lost: %v", err)
			}
		})
	}
}

func privateACLFixture(kind string) posixacl.Ops {
	entries := []posixacl.Entry{{Tag: posixacl.TagUserObj, Perm: 7, ID: posixacl.UndefinedID}, {Tag: posixacl.TagGroupObj, Perm: 7, ID: posixacl.UndefinedID}, {Tag: posixacl.TagOther, Perm: 5, ID: posixacl.UndefinedID}}
	if kind == "user" || kind == "group" {
		tag := posixacl.TagUser
		if kind == "group" {
			tag = posixacl.TagGroup
		}
		entries = append(entries, posixacl.Entry{Tag: posixacl.TagMask, Perm: 7, ID: posixacl.UndefinedID}, posixacl.Entry{Tag: tag, Perm: 7, ID: 424242})
	}
	payload := make([]byte, 4+8*len(entries))
	binary.LittleEndian.PutUint32(payload, posixacl.Version)
	for i, entry := range entries {
		offset := 4 + 8*i
		binary.LittleEndian.PutUint16(payload[offset:], uint16(entry.Tag))
		binary.LittleEndian.PutUint16(payload[offset+2:], entry.Perm)
		binary.LittleEndian.PutUint32(payload[offset+4:], entry.ID)
	}
	ops := posixacl.DefaultOps()
	ops.Fgetxattr = func(_ int, _ string, dest []byte) (int, error) {
		if kind == "error" {
			return 0, unix.EIO
		}
		if kind == "unsupported" {
			return 0, unix.ENOTSUP
		}
		if kind == "absent" {
			return 0, unix.ENODATA
		}
		return copy(dest, payload), nil
	}
	return ops
}

func TestLifecycleUnsupportedACLDoesNotAdmitGroupWrite(t *testing.T) {
	for _, mode := range []uint32{0700, 0775, 01777} {
		t.Run(fmt.Sprintf("%o", mode), func(t *testing.T) {
			ops := privateACLFixture("unsupported")
			ops.Fstat = func(int) (uint32, error) { return mode, nil }
			err := lifecycleACLWithOps(context.Background(), ops, -1)
			if (err == nil) != (mode != 0775) {
				t.Fatalf("mode %o: %v", mode, err)
			}
		})
	}
}
