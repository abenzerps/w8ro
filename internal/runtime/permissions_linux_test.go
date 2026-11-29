//go:build linux

package runtime

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/fsperm"
	"github.com/abenzerps/w8ro/internal/posixacl"
	"golang.org/x/sys/unix"
)

func TestHomePermissionPolicy(t *testing.T) {
	for _, component := range []string{"home", ".config", ".config/systemd", ".config/systemd/user", ".local", ".local/bin"} {
		t.Run(component, func(t *testing.T) {
			adapter, _, home := newTestAdapter(t)
			path := home
			if component != "home" {
				path = filepath.Join(home, component)
			}
			if err := os.MkdirAll(path, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, 0775); err != nil {
				t.Fatal(err)
			}
			var st unix.Stat_t
			if err := unix.Stat(path, &st); err != nil {
				t.Fatal(err)
			}
			private := fsperm.Policy{Owner: st.Uid, Primary: st.Gid, Private: true}
			for _, shared := range []bool{false, true} {
				policy := private
				policy.Private = !shared
				ctx := fsperm.WithTestPolicy(context.Background(), policy)
				var err error
				if component == ".local" || component == ".local/bin" {
					err = adapter.AdmitBinary(ctx)
				} else {
					_, err = adapter.Status(ctx)
				}
				if !shared && err != nil {
					t.Fatalf("private %s: %v", component, err)
				}
				if shared {
					var violation *fsperm.Violation
					if !errors.As(err, &violation) || violation.Path != path {
						t.Fatalf("shared %s accepted or wrong cause: %v", component, err)
					}
				}
			}
		})
	}
}

func TestRuntimeACLGroupWriteFollowsMode(t *testing.T) {
	entries := []posixacl.Entry{{Tag: posixacl.TagUserObj, Perm: 7}, {Tag: posixacl.TagGroupObj, Perm: 7}, {Tag: posixacl.TagOther, Perm: 5}, {Tag: posixacl.TagMask, Perm: 7}, {Tag: posixacl.TagUser, ID: 2000, Perm: 4}}
	if err := evaluateRuntimeACLRead(entries, 0775, 1000, true); err != nil {
		t.Fatalf("private ACL: %v", err)
	}
	if err := evaluateRuntimeACLRead(entries, 0775, 1000, false); err == nil {
		t.Fatal("shared group ACL accepted")
	}
	for _, tag := range []posixacl.Tag{posixacl.TagUser, posixacl.TagGroup} {
		changed := append([]posixacl.Entry(nil), entries...)
		changed[len(changed)-1] = posixacl.Entry{Tag: tag, ID: 2000, Perm: 6}
		if err := evaluateRuntimeACLRead(changed, 0775, 1000, true); err == nil {
			t.Fatalf("named write admitted: %v", tag)
		}
	}
}

func TestRuntimeBinaryParentsRejectNamedACLWrite(t *testing.T) {
	for _, component := range []string{".local", ".local/bin"} {
		for _, kind := range []string{"user", "group", "owner", "read", "basic", "absent", "error", "unsupported", "malformed", "mismatch", "interrupt", "cancel", "deadline"} {
			t.Run(component+"/"+kind, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), component)
				if err := os.MkdirAll(path, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(path, 0775); err != nil {
					t.Fatal(err)
				}
				fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
				if err != nil {
					t.Fatal(err)
				}
				defer unix.Close(fd)
				var stat unix.Stat_t
				if err := unix.Fstat(fd, &stat); err != nil {
					t.Fatal(err)
				}
				policy := fsperm.Policy{Owner: stat.Uid, Primary: stat.Gid, Private: true}
				ctx := context.Background()
				if kind == "cancel" {
					var cancel context.CancelFunc
					ctx, cancel = context.WithCancel(ctx)
					cancel()
				}
				if kind == "deadline" {
					var cancel context.CancelFunc
					ctx, cancel = context.WithDeadline(ctx, time.Time{})
					defer cancel()
				}
				err = withPermissionPath(validateOwnerWritableComponent(ctx, fd, stat.Uid, policy, privateACLFixture(kind)), path, fd, policy)
				want := kind == "basic" || kind == "absent"
				if (err == nil) != want {
					t.Fatalf("ACL %s: err=%v want allowed=%v", kind, err, want)
				}
				var named *fsperm.NamedACLViolation
				found := errors.As(err, &named)
				wantNamed := kind == "user" || kind == "group" || kind == "owner" || kind == "read"
				if found != wantNamed || (found && named.Path != path) {
					t.Fatalf("named attribution %s: %v / %#v", kind, err, named)
				}
				causes := map[string]error{"user": fsperm.ErrPrivateACL, "group": fsperm.ErrPrivateACL, "owner": fsperm.ErrPrivateACL, "read": fsperm.ErrPrivateACL, "mismatch": fsperm.ErrPrivateACL, "error": unix.EIO, "unsupported": unix.ENOTSUP, "malformed": posixacl.ErrMalformed, "interrupt": unix.EINTR, "cancel": context.Canceled, "deadline": context.DeadlineExceeded}
				if cause := causes[kind]; cause != nil && !errors.Is(err, cause) {
					t.Fatalf("lost %s cause: %v", kind, err)
				}
				if !want && kind != "cancel" && kind != "deadline" && !errors.Is(err, runtimeError(CodeConflict)) {
					t.Fatalf("runtime code changed: %v", err)
				}
				var after unix.Stat_t
				if e := unix.Fstat(fd, &after); e != nil || after.Mode != stat.Mode || after.Ino != stat.Ino {
					t.Fatal("ACL rejection mutated the descriptor")
				}
			})
		}
	}
}

func privateACLFixture(kind string) posixacl.Ops {
	entries := []posixacl.Entry{{Tag: posixacl.TagUserObj, Perm: 7, ID: posixacl.UndefinedID}, {Tag: posixacl.TagGroupObj, Perm: 7, ID: posixacl.UndefinedID}, {Tag: posixacl.TagOther, Perm: 5, ID: posixacl.UndefinedID}}
	if kind == "user" || kind == "group" || kind == "owner" || kind == "read" || kind == "mismatch" {
		tag := posixacl.TagUser
		if kind == "group" {
			tag = posixacl.TagGroup
		}
		id, perm, mask := uint32(424242), uint16(7), uint16(7)
		if kind == "owner" {
			id = uint32(os.Geteuid())
		}
		if kind == "read" {
			perm = 4
		}
		if kind == "mismatch" {
			mask = 5
		}
		entries = append(entries, posixacl.Entry{Tag: posixacl.TagMask, Perm: mask, ID: posixacl.UndefinedID}, posixacl.Entry{Tag: tag, Perm: perm, ID: id})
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
		if kind == "malformed" {
			return copy(dest, []byte{0, 1}), nil
		}
		if kind == "interrupt" {
			return 0, unix.EINTR
		}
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

func TestRuntimeNamedACLAttributionPreservesReadAndCompoundPriority(t *testing.T) {
	for _, test := range []struct {
		name                     string
		tag                      posixacl.Tag
		id                       uint32
		perm, owner, group, mask uint16
		mode                     uint32
		private, reject, named   bool
	}{
		{"named_user_write", posixacl.TagUser, 2000, 6, 7, 7, 7, 0775, true, true, true},
		{"named_group_write", posixacl.TagGroup, 2000, 6, 7, 7, 7, 0775, true, true, true},
		{"named_owner_write", posixacl.TagUser, 1000, 7, 7, 7, 7, 0775, true, true, true},
		{"harmless_user_read", posixacl.TagUser, 2000, 4, 7, 7, 7, 0775, true, false, false},
		{"harmless_group_search", posixacl.TagGroup, 2000, 1, 7, 7, 7, 0775, true, false, false},
		{"masked_named_write", posixacl.TagUser, 2000, 7, 7, 7, 5, 0755, false, false, false},
		{"mask_mismatch_before_named", posixacl.TagUser, 2000, 7, 7, 7, 5, 0775, true, true, false},
		{"owner_mismatch_before_named", posixacl.TagUser, 2000, 7, 5, 7, 7, 0775, true, true, false},
		{"group_write_before_named_group", posixacl.TagGroup, 2000, 7, 7, 7, 7, 0775, false, true, false},
		{"named_user_before_group_write", posixacl.TagUser, 2000, 7, 7, 7, 7, 0775, false, true, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			entries := []posixacl.Entry{{Tag: posixacl.TagUserObj, Perm: test.owner}, {Tag: posixacl.TagGroupObj, Perm: test.group}, {Tag: posixacl.TagOther, Perm: 5}, {Tag: posixacl.TagMask, Perm: test.mask}, {Tag: test.tag, ID: test.id, Perm: test.perm}}
			err := evaluateRuntimeACLRead(entries, test.mode, 1000, test.private)
			var named *fsperm.NamedACLViolation
			if (err != nil) != test.reject || errors.As(err, &named) != test.named || (err != nil && !errors.Is(err, runtimeError(CodeConflict))) {
				t.Fatalf("result=%v named=%#v", err, named)
			}
		})
	}
	for _, mismatch := range []bool{false, true} {
		entries := []posixacl.Entry{{Tag: posixacl.TagUserObj, Perm: 6}, {Tag: posixacl.TagGroupObj}, {Tag: posixacl.TagOther}, {Tag: posixacl.TagMask}, {Tag: posixacl.TagUser, ID: 2000}}
		if mismatch {
			entries[3].Perm = 2
		}
		err := evaluateOwnerOnlyACLRead(entries, 0600)
		var named *fsperm.NamedACLViolation
		if !errors.Is(err, runtimeError(CodeConflict)) || errors.As(err, &named) == mismatch {
			t.Fatalf("owner-only ACL mismatch=%t err=%v named=%#v", mismatch, err, named)
		}
	}
}

func TestRuntimeNamedPathAttributionRequiresOwnedDirectory(t *testing.T) {
	path := t.TempDir()
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		t.Fatal(err)
	}
	policy := fsperm.Policy{Owner: stat.Uid, Primary: stat.Gid, Private: true}
	for _, foreign := range []bool{false, true} {
		owner := stat.Uid
		if foreign {
			owner++
		}
		err := validateOwnerWritableComponent(context.Background(), fd, owner, policy, privateACLFixture("user"))
		var named *fsperm.NamedACLViolation
		if err != nil && errors.As(err, &named) {
			t.Fatal("foreign owner or non-group-writable directory became a named ACL rejection")
		}
	}
	file := filepath.Join(path, "SENTINEL_FILE")
	if err := os.WriteFile(file, []byte("SENTINEL"), 0600); err != nil {
		t.Fatal(err)
	}
	fileFD, err := unix.Open(file, unix.O_RDONLY|unix.O_NOFOLLOW, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fileFD)
	var named *fsperm.NamedACLViolation
	if err := validateOwnerWritableComponent(context.Background(), fileFD, stat.Uid, policy, privateACLFixture("user")); !errors.Is(err, runtimeError(CodeConflict)) || errors.As(err, &named) {
		t.Fatal("file type failure became named ACL rejection")
	}
	if err := os.Symlink(file, filepath.Join(path, "SENTINEL_LINK")); err != nil {
		t.Fatal(err)
	}
	if child, _, err := openChildDirectory(fd, "SENTINEL_LINK"); !errors.Is(err, runtimeError(CodeConflict)) || child != -1 || errors.As(err, &named) {
		t.Fatal("symlink failure became named ACL rejection")
	}
	for _, test := range []struct {
		err  error
		code Code
	}{
		{context.Canceled, ""}, {context.DeadlineExceeded, ""}, {unix.EINTR, CodeConflict}, {posixacl.ErrMalformed, CodeConflict}, {posixacl.ErrUnsupported, CodeConflict}, {unix.EIO, CodeUnavailable},
	} {
		err := mapRuntimeACLError(test.err)
		if errors.As(err, &named) || (test.code != "" && !errors.Is(err, runtimeError(test.code))) || (test.code == "" && !errors.Is(err, test.err)) {
			t.Fatalf("probe failure changed classification: %v", err)
		}
	}
}

func TestRuntimePrivateGroupRejectsNamedOwnerWrite(t *testing.T) {
	entries := []posixacl.Entry{{Tag: posixacl.TagUserObj, Perm: 7}, {Tag: posixacl.TagGroupObj, Perm: 7}, {Tag: posixacl.TagOther, Perm: 5}, {Tag: posixacl.TagMask, Perm: 7}, {Tag: posixacl.TagUser, ID: 1000, Perm: 7}}
	if err := evaluateRuntimeACLRead(entries, 0775, 1000, true); err == nil {
		t.Fatal("named owner write accepted under private-group exception")
	}
}
