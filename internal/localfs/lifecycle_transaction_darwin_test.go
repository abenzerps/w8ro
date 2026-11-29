//go:build darwin

package localfs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"golang.org/x/sys/unix"
	"os"
	"path/filepath"
	"testing"
)

func TestReplacementPreservesProvenancePolicy(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	lease, err := LockLifecycle(context.Background(), home)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	target := filepath.Join(home, ".local", "bin", "w8ro")
	old := []byte("#!/bin/sh\nprintf old\n")
	if err := os.WriteFile(target, old, 0700); err != nil {
		t.Fatal(err)
	}
	if err := unix.Setxattr(target, "com.apple.provenance", []byte("SENTINEL"), 0); err != nil {
		t.Fatal(err)
	}
	// A second sentinel attribute makes accidental attribute-copy APIs observable.
	if err := unix.Setxattr(target, "com.w8ro.test-provenance", []byte("SENTINEL"), 0); err != nil {
		t.Fatal(err)
	}
	source, _, err := lease.OpenInstalled(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	before := make([]byte, 1024)
	nBefore, err := unix.Fgetxattr(int(source.Fd()), "com.apple.provenance", before)
	if err != nil {
		t.Fatal(err)
	}
	before = before[:nBefore]
	if err := lease.PreparePrevious(context.Background(), source, sha256.Sum256(old), nil); err != nil {
		t.Fatal(err)
	}
	names := make([]byte, 65536)
	n, err := unix.Listxattr(filepath.Join(home, ".local", "bin", previousNewName), names)
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range []string{"com.w8ro.test-provenance"} {
		if containsAttribute(names[:n], b) {
			t.Fatal("source xattr copied")
		}
	}
	value := make([]byte, 1024)
	if _, err := unix.Getxattr(target, "com.w8ro.test-provenance", value); err != nil {
		t.Fatal("source xattr deleted", err)
	}
	candidate, err := os.CreateTemp(home, "candidate")
	if err != nil {
		t.Fatal(err)
	}
	defer candidate.Close()
	if _, err := candidate.Write([]byte("#!/bin/sh\nprintf new\n")); err != nil {
		t.Fatal(err)
	}
	stage, err := lease.CreateStage(context.Background(), candidate)
	if err != nil {
		t.Fatal(err)
	}
	if err := lease.Publish(context.Background(), stage, source); err != nil {
		t.Fatal("replacement rejected provenance", err)
	}
	n, err = unix.Fgetxattr(int(source.Fd()), "com.apple.provenance", value)
	if err != nil || !bytes.Equal(value[:n], before) {
		t.Fatal("old provenance changed", err)
	}
	n, err = unix.Listxattr(target, names)
	if err != nil || containsAttribute(names[:n], "com.w8ro.test-provenance") {
		t.Fatal("candidate inherited source attribute", err)
	}
}
func containsAttribute(names []byte, want string) bool {
	start := 0
	for i, b := range names {
		if b == 0 {
			if string(names[start:i]) == want {
				return true
			}
			start = i + 1
		}
	}
	return false
}
