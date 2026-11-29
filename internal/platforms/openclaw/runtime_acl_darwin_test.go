//go:build darwin

package openclaw

import (
	"context"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestRuntimeDarwinACLAdmission(t *testing.T) {
	home, executable, interpreter := runtimeFixture(t)
	for _, path := range []string{"/", "/Users", filepath.Dir(executable), executable, interpreter, "/bin", "/bin/sh", "/usr", "/usr/bin", "/usr/bin/env"} {
		info, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = runtimeSecurity(path, info)
		if err != nil {
			t.Fatalf("metadata %s: %v", path, err)
		}
		if err := runtimePathACL(path, info, home); err != nil {
			t.Fatalf("admission %s: %v", path, err)
		}
	}
	for _, path := range []string{executable, filepath.Dir(executable)} {
		if err := exec.Command("/bin/chmod", "+a", "everyone allow write", path).Run(); err != nil {
			t.Fatal(err)
		}
		if _, err := admitExecutable(context.Background(), executable, home); err == nil {
			t.Fatal("foreign write ACL admitted")
		}
		if err := exec.Command("/bin/chmod", "-N", path).Run(); err != nil {
			t.Fatal(err)
		}
	}
}

func FuzzRuntimeDarwinACL(f *testing.F) {
	f.Add([]byte{})
	acl := make([]byte, 44)
	binary.LittleEndian.PutUint32(acl, 0x012cc16d)
	f.Add(acl)
	f.Fuzz(func(t *testing.T, raw []byte) {
		if err := validateRuntimeACL(raw, [][16]byte{{1}}); err != nil && err != errRuntimeACL {
			t.Fatal("unexpected ACL error")
		}
	})
}

func TestRuntimeDarwinACLWritePrincipals(t *testing.T) {
	owner := [16]byte{1}
	foreign := [16]byte{2}
	for _, tc := range []struct {
		name          string
		principal     [16]byte
		flags, rights uint32
		safe          bool
	}{
		{"owner_write", owner, 1, 1 << 2, true},
		{"foreign_read", foreign, 1, 1 << 1, true},
		{"foreign_write", foreign, 1, 1 << 2, false},
		{"inherited_foreign_write", foreign, 1 | 1<<4, 1 << 2, false},
		{"foreign_write_inheritance", foreign, 1 | 1<<8, 1 << 2, false},
		{"deny_write", foreign, 2, 1 << 2, true},
		{"unknown_right", owner, 1, 1 << 31, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			acl := make([]byte, 68)
			binary.LittleEndian.PutUint32(acl, 0x012cc16d)
			binary.LittleEndian.PutUint32(acl[36:], 1)
			copy(acl[44:60], tc.principal[:])
			binary.LittleEndian.PutUint32(acl[60:], tc.flags)
			binary.LittleEndian.PutUint32(acl[64:], tc.rights)
			if safe := validateRuntimeACL(acl, [][16]byte{owner}) == nil; safe != tc.safe {
				t.Fatal("ACL principal policy")
			}
			for n := 1; n < len(acl); n++ {
				if validateRuntimeACL(acl[:n], [][16]byte{owner}) == nil {
					t.Fatal("truncated ACL admitted")
				}
			}
		})
	}
}

func TestRuntimeDarwinACLIgnoresAmbientHomeAndEmptyHome(t *testing.T) {
	home, executable, _ := runtimeFixture(t)
	t.Setenv("HOME", filepath.Join(home, "nonexistent-ambient-home"))

	info, err := os.Lstat(executable)
	if err != nil {
		t.Fatal(err)
	}
	if err := runtimePathACL(executable, info, home); err != nil {
		t.Fatalf("explicit home rejected: %v", err)
	}
	if err := runtimePathACL(executable, info, ""); err != nil {
		t.Fatalf("empty home rejected: %v", err)
	}
}
