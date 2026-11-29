//go:build linux

package localfs

import (
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestLifecyclePathACLAndAttributes(t *testing.T) {
	for _, kind := range []string{"foreign", "temporary", "acl-file", "acl-parent"} {
		t.Run(kind, func(t *testing.T) {
			root := pathScratch(t)
			path := filepath.Join(root, "rc")
			if err := os.WriteFile(path, []byte("user\n"), 0600); err != nil {
				t.Fatal(err)
			}
			before, _ := os.Stat(path)
			if kind == "foreign" {
				if err := unix.Setxattr(path, "user.sentinel", []byte("SENTINEL"), 0); err != nil {
					t.Fatal(err)
				}
			}
			if kind == "acl-file" || kind == "acl-parent" {
				target := path
				if kind == "acl-parent" {
					target = root
				}
				entries := []struct {
					tag, perm uint16
					id        uint32
				}{{1, 6, ^uint32(0)}, {2, 4, uint32(os.Geteuid()) + 1}, {4, 0, ^uint32(0)}, {16, 4, ^uint32(0)}, {32, 0, ^uint32(0)}}
				if kind == "acl-parent" {
					entries[0].perm = 7
				}
				raw := make([]byte, 4+8*len(entries))
				binary.LittleEndian.PutUint32(raw, 2)
				for i, e := range entries {
					at := 4 + i*8
					binary.LittleEndian.PutUint16(raw[at:], e.tag)
					binary.LittleEndian.PutUint16(raw[at+2:], e.perm)
					binary.LittleEndian.PutUint32(raw[at+4:], e.id)
				}
				if err := unix.Setxattr(target, "system.posix_acl_access", raw, 0); err != nil {
					t.Fatal(err)
				}
			}
			hook := func(point string) error {
				if kind != "temporary" || point != "created" {
					return nil
				}
				names, err := filepath.Glob(filepath.Join(root, ".w8ro.path.*"))
				if err != nil || len(names) != 1 {
					t.Fatalf("temp seam %v %v", names, err)
				}
				return unix.Setxattr(names[0], "user.sentinel", []byte("SENTINEL"), 0)
			}
			added, err := updateLifecyclePath(context.Background(), path, "", pathAppend, hook)
			if added || err == nil {
				t.Fatal("unsafe metadata accepted")
			}
			after, _ := os.Stat(path)
			data, _ := os.ReadFile(path)
			if !os.SameFile(before, after) || string(data) != "user\n" {
				t.Fatal("target changed")
			}
			noPathTemps(t, root)
		})
	}
	for _, names := range [][]byte{[]byte("com.apple.provenance\x00"), []byte("user.sentinel\x00"), []byte("\x00")} {
		if admitLifecyclePathAttributes(names, true) == nil || admitLifecyclePathAttributes(names, false) == nil {
			t.Fatal("attribute accepted")
		}
	}
}
