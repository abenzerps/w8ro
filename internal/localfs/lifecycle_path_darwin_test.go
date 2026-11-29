//go:build darwin && arm64

package localfs

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestLifecyclePathACLAndAttributes(t *testing.T) {
	for _, kind := range []string{"provenance", "foreign", "temporary", "acl-file", "acl-parent"} {
		t.Run(kind, func(t *testing.T) {
			root := pathScratch(t)
			path := filepath.Join(root, "rc")
			if err := os.WriteFile(path, []byte("user\n"), 0600); err != nil {
				t.Fatal(err)
			}
			before, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			attribute := "com.apple.TextEncoding"
			if kind == "provenance" {
				attribute = "com.apple.provenance"
			}
			if kind == "provenance" || kind == "foreign" {
				if err := unix.Setxattr(path, attribute, []byte("SENTINEL"), 0); err != nil {
					t.Fatal(err)
				}
			}
			if kind == "acl-file" || kind == "acl-parent" {
				target := path
				if kind == "acl-parent" {
					target = root
				}
				if out, err := exec.Command("/bin/chmod", "+a", "everyone allow read", target).CombinedOutput(); err != nil {
					t.Fatalf("fixture ACL: %v %s", err, out)
				}
				t.Cleanup(func() {
					if out, err := exec.Command("/bin/chmod", "-N", target).CombinedOutput(); err != nil {
						t.Errorf("fixture cleanup: %v %s", err, out)
					}
				})
			}
			hook := func(point string) error {
				if kind != "temporary" || point != "created" {
					return nil
				}
				names, err := filepath.Glob(filepath.Join(root, ".w8ro.path.*"))
				if err != nil || len(names) != 1 {
					t.Fatalf("temp seam: %v %v", names, err)
				}
				return unix.Setxattr(names[0], "com.apple.TextEncoding", []byte("SENTINEL"), 0)
			}
			added, err := updateLifecyclePath(context.Background(), path, "", pathAppend, hook)
			if kind == "provenance" {
				if err != nil || !added {
					t.Fatalf("provenance rejected: %v", err)
				}
				after, _ := os.Stat(path)
				if os.SameFile(before, after) {
					t.Fatal("inode not replaced")
				}
				file, err := os.Open(path)
				if err != nil {
					t.Fatal(err)
				}
				defer file.Close()
				names := make([]byte, 65536)
				n, err := unix.Flistxattr(int(file.Fd()), names)
				if err != nil || admitLifecyclePathAttributes(names[:n], false) != nil {
					t.Fatalf("new names %q: %v", names[:n], err)
				}
				t.Logf("published attribute names: %q", names[:n])
			} else {
				if err == nil || added {
					t.Fatal("unsafe metadata accepted")
				}
				after, _ := os.Stat(path)
				data, _ := os.ReadFile(path)
				if !os.SameFile(before, after) || string(data) != "user\n" {
					t.Fatal("unsafe target changed")
				}
			}
			noPathTemps(t, root)
		})
	}
	for _, names := range [][]byte{[]byte("com.apple.quarantine\x00"), []byte("com.apple.provenance\x00com.apple.TextEncoding\x00"), []byte("com.apple.provenance"), []byte("\x00")} {
		if admitLifecyclePathAttributes(names, true) == nil || admitLifecyclePathAttributes(names, false) == nil {
			t.Fatalf("invalid names %q", names)
		}
	}
}
