//go:build darwin && arm64

package localfs

import (
	"context"
	"os"
	"os/exec"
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
	defer exec.Command("/bin/chmod", "-N", path).Run()
	if out, err := exec.Command("/bin/chmod", "+a", "everyone allow read", path).CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	if stage, err := lease.CreateRollbackStage(context.Background(), [32]byte{}); err == nil || stage != nil {
		t.Fatal("previous ACL admitted")
	}
	entries, _ := os.ReadDir(filepath.Dir(path))
	for _, e := range entries {
		if LifecycleStageName(e.Name()) {
			t.Fatal("unsafe source created stage")
		}
	}
}
