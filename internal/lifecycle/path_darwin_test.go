//go:build darwin && arm64

package lifecycle

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
)

func TestPathMacOSHomeACL(t *testing.T) {
	for _, kind := range []string{"absent", "append", "existing", "allow", "other-deny", "duplicate", "inherited", "file-deny"} {
		t.Run(kind, func(t *testing.T) {
			installer := pathTestInstaller(t, "zsh")
			installer.Platform = "darwin/arm64"
			path := filepath.Join(installer.Home, ".zshrc")
			before := "# SENTINEL user\n"
			if kind == "existing" {
				before += ShellPathBlock
			}
			if kind != "absent" {
				if err := os.WriteFile(path, []byte(before), 0644); err != nil {
					t.Fatal(err)
				}
			}
			info, _ := os.Stat(path)
			ace := "everyone deny delete"
			switch kind {
			case "allow":
				ace = "everyone allow read"
			case "other-deny":
				ace = "everyone deny delete_child"
			case "inherited":
				ace = "everyone deny delete,file_inherit,directory_inherit"
			}
			target := installer.Home
			if kind == "file-deny" {
				target = path
			}
			t.Cleanup(func() {
				if out, err := exec.Command("/bin/chmod", "-N", target).CombinedOutput(); err != nil {
					t.Errorf("fixture cleanup: %v %s", err, out)
				}
			})
			if out, err := exec.Command("/bin/chmod", "+a", ace, target).CombinedOutput(); err != nil {
				t.Fatalf("fixture ACL: %v %s", err, out)
			}
			if kind == "duplicate" {
				if out, err := exec.Command("/bin/chmod", "+a#", "0", "everyone deny delete_child", target).CombinedOutput(); err != nil {
					t.Fatalf("fixture second ACE: %v %s", err, out)
				}
			}
			var events []Event
			installer.Emit = func(event Event) { events = append(events, event) }
			installer.preparePath(context.Background())
			want := []Event{{Kind: "done", Text: "Updated PATH in ~/.zshrc"}}
			switch kind {
			case "absent":
				before = ShellPathBlock
			case "append":
				before += ShellPathBlock
			case "existing":
				want[0].Text = "PATH already configured in ~/.zshrc"
			default:
				want = []Event{{Kind: "warning", Text: "Could not update ~/.zshrc; add this line to it:"}, {Kind: "detail", Text: shellPathLine}}
			}
			if !reflect.DeepEqual(events, want) || installer.PathResult.Manual != (len(want) == 2) || installer.PathResult.Added != (kind == "absent" || kind == "append") {
				t.Fatalf("PATH result: %+v events: %+v", installer.PathResult, events)
			}
			after, err := os.Stat(path)
			data, readErr := os.ReadFile(path)
			if err != nil || readErr != nil || string(data) != before || (info != nil && os.SameFile(info, after) == (kind == "append")) {
				t.Fatalf("unexpected PATH file change: stat=%v read=%v", err, readErr)
			}
			entries, err := os.ReadDir(installer.Home)
			if err != nil || len(entries) != 1 || entries[0].Name() != ".zshrc" {
				t.Fatalf("unexpected fixture entries: %v %v", entries, err)
			}
		})
	}
}
