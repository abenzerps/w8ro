//go:build linux

package localfs

import (
	"context"
	"encoding/binary"
	"golang.org/x/sys/unix"
	"os"
	"path/filepath"
	"testing"
)

func TestRollbackSourceACL(t *testing.T) {
	home := updateHome(t)
	lease, err := LockLifecycle(context.Background(), home)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	path := filepath.Join(home, ".local/bin/.w8ro.previous")
	os.WriteFile(path, []byte("SENTINEL"), 0600)
	entries := []struct {
		tag, permission uint16
		id              uint32
	}{{1, 6, ^uint32(0)}, {2, 4, uint32(os.Geteuid()) + 1}, {4, 0, ^uint32(0)}, {16, 4, ^uint32(0)}, {32, 0, ^uint32(0)}}
	raw := make([]byte, 4+8*len(entries))
	binary.LittleEndian.PutUint32(raw, 2)
	for i, entry := range entries {
		offset := 4 + 8*i
		binary.LittleEndian.PutUint16(raw[offset:], entry.tag)
		binary.LittleEndian.PutUint16(raw[offset+2:], entry.permission)
		binary.LittleEndian.PutUint32(raw[offset+4:], entry.id)
	}
	if err := unix.Setxattr(path, "system.posix_acl_access", raw, 0); err != nil {
		t.Fatal(err)
	}
	if stage, err := lease.CreateRollbackStage(context.Background(), [32]byte{}); err == nil || stage != nil {
		t.Fatal("previous ACL admitted")
	}
}
