//go:build linux

package localfs

import (
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"golang.org/x/sys/unix"
)

func TestUninstallDataRejectsACL(t *testing.T) {
	for _, name := range []string{"", "state.json", "mutation.lock", ".state.json.tmp-00000000000000000000000000000000"} {
		t.Run(name, func(t *testing.T) {
			home, root := dataFixture(t)
			target := root
			if name != "" {
				target = filepath.Join(root, name)
				if _, err := os.Lstat(target); os.IsNotExist(err) {
					mustWrite(t, target, 0600, nil)
				}
			}
			fd, err := os.Open(target)
			if err != nil {
				t.Fatal(err)
			}
			defer fd.Close()
			ownerPerm := uint16(6)
			if name == "" {
				ownerPerm = 7
			}
			entries := []struct {
				tag, perm uint16
				id        uint32
			}{{1, ownerPerm, ^uint32(0)}, {2, 0, uint32(os.Geteuid()) + 1}, {4, 0, ^uint32(0)}, {16, 0, ^uint32(0)}, {32, 0, ^uint32(0)}}
			raw := make([]byte, 4+8*len(entries))
			binary.LittleEndian.PutUint32(raw, 2)
			for i, entry := range entries {
				offset := 4 + 8*i
				binary.LittleEndian.PutUint16(raw[offset:], entry.tag)
				binary.LittleEndian.PutUint16(raw[offset+2:], entry.perm)
				binary.LittleEndian.PutUint32(raw[offset+4:], entry.id)
			}
			if err := unix.Fsetxattr(int(fd.Fd()), "system.posix_acl_access", raw, 0); err != nil {
				t.Fatal(err)
			}
			before, _ := os.ReadDir(root)
			if err := CheckUninstallData(context.Background(), home); err == nil {
				t.Fatal("harmless ACL admitted")
			}
			after, _ := os.ReadDir(root)
			if !reflect.DeepEqual(before, after) {
				t.Fatal("ACL rejection mutated entries")
			}
		})
	}
}

func TestLifecycleACLExactBoundary(t *testing.T) {
	for _, attribute := range []string{"", "system.posix_acl_access", "system.posix_acl_default"} {
		t.Run(attribute, func(t *testing.T) {
			directory, err := os.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer directory.Close()
			if attribute != "" {
				// A named read-only grant is rejected even though the mode is not writable
				// by the group or others. Both access and default ACLs are forbidden here.
				entries := []struct {
					tag, permission uint16
					id              uint32
				}{{1, 7, ^uint32(0)}, {2, 4, uint32(os.Geteuid()) + 1}, {4, 0, ^uint32(0)}, {16, 4, ^uint32(0)}, {32, 0, ^uint32(0)}}
				raw := make([]byte, 4+8*len(entries))
				binary.LittleEndian.PutUint32(raw, 2)
				for i, entry := range entries {
					offset := 4 + 8*i
					binary.LittleEndian.PutUint16(raw[offset:], entry.tag)
					binary.LittleEndian.PutUint16(raw[offset+2:], entry.permission)
					binary.LittleEndian.PutUint32(raw[offset+4:], entry.id)
				}
				if err := unix.Fsetxattr(int(directory.Fd()), attribute, raw, 0); err != nil {
					t.Fatal(err)
				}
			}
			if err := lifecycleACL(context.Background(), int(directory.Fd()), true); (err == nil) != (attribute == "") {
				t.Fatalf("ACL admission %s: %v", attribute, err)
			}
		})
	}
}
