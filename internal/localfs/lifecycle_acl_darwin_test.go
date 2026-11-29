//go:build darwin && arm64

package localfs

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
)

func TestUninstallDataRejectsACL(t *testing.T) {
	for _, name := range []string{"", "state.json", "mutation.lock", ".state.json.tmp-00000000000000000000000000000000", "quota.json"} {
		t.Run(name, func(t *testing.T) {
			home, root := dataFixture(t)
			target := root
			if name != "" {
				target = filepath.Join(root, name)
				if _, err := os.Lstat(target); os.IsNotExist(err) {
					mustWrite(t, target, 0600, nil)
				}
			}
			t.Cleanup(func() {
				if out, err := exec.Command("/bin/chmod", "-N", target).CombinedOutput(); err != nil {
					t.Errorf("ACL cleanup: %v %s", err, out)
				}
			})
			ace := "everyone deny delete"
			if name == "quota.json" {
				ace = "everyone deny read"
			}
			if out, err := exec.Command("/bin/chmod", "+a", ace, target).CombinedOutput(); err != nil {
				t.Fatalf("ACL fixture: %v %s", err, out)
			}
			before, _ := os.ReadDir(root)
			if err := CheckUninstallData(context.Background(), home); errorCode(err) != CodeTargetUnsafe && errorCode(err) != CodeRootUnsafe {
				t.Fatal("ACL must produce a sanitized unsafe-entry result", err)
			}
			after, _ := os.ReadDir(root)
			if !reflect.DeepEqual(before, after) {
				t.Fatal("ACL rejection mutated entries")
			}
		})
	}
}

func TestLifecycleACLExactBoundary(t *testing.T) {
	for _, kind := range []string{"trusted-deny", "leaf-deny", "allow", "duplicate", "inherited"} {
		t.Run(kind, func(t *testing.T) {
			home := t.TempDir()
			target := home
			trusted := true
			ace := "everyone deny delete"
			switch kind {
			case "leaf-deny":
				target = filepath.Join(home, ".local")
				if err := os.Mkdir(target, 0700); err != nil {
					t.Fatal(err)
				}
				trusted = false
			case "allow":
				ace = "everyone allow read"
			case "inherited":
				ace = "everyone deny delete,file_inherit,directory_inherit"
			}
			t.Cleanup(func() {
				if out, err := exec.Command("/bin/chmod", "-N", target).CombinedOutput(); err != nil {
					t.Errorf("fixture ACL cleanup %v: %s", err, out)
				}
			})
			cmd := exec.Command("/bin/chmod", "+a", ace, target)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("fixture ACL %v: %s", err, out)
			}
			if kind == "duplicate" {
				if out, err := exec.Command("/bin/chmod", "+a#", "0", "everyone deny delete_child", target).CombinedOutput(); err != nil {
					t.Fatalf("fixture ACL %v: %s", err, out)
				}
			}
			file, err := os.Open(target)
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			err = lifecycleACL(context.Background(), int(file.Fd()), trusted)
			if (err == nil) != (kind == "trusted-deny") {
				t.Fatalf("ACL admission %s: %v", kind, err)
			}
		})
	}
}
