package opencode

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/fsperm"
)

func TestUnsafeConfigParentsRejectBeforeCredentials(t *testing.T) {
	for _, present := range []bool{false, true} {
		for _, desired := range []app.PlatformDesiredState{app.PlatformDesiredConnected, app.PlatformDesiredDisconnected} {
			name := string(desired) + "_absent"
			if present {
				name = string(desired) + "_present"
			}
			t.Run(name, func(t *testing.T) {
				port, _, coord := fixture(t)
				key := coord.key
				if present {
					writeFixture(t, port, "opencode.jsonc", "{}\n", 0600)
				}
				planned := desiredPlan(t, port, desired)
				parent := filepath.Dir(port.directory)
				if err := os.MkdirAll(parent, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(parent, 0777); err != nil {
					t.Fatal(err)
				}
				entropy := bytes.NewReader(bytes.Repeat([]byte{1}, 128))
				port.entropy = entropy
				commitCalls, renameCalls := 0, 0
				port.beforeCommit = func() { commitCalls++ }
				port.beforeRename = func() { renameCalls++ }
				_, err := port.Inspect(context.Background())
				assertCode(t, err, "opencode_directory_unsafe")
				health, err := port.InspectModelList(context.Background(), coord)
				if err != nil || health.View().ConnectionIssue != app.PlatformIssueConfigUnsafe {
					t.Fatalf("unsafe inspection=%v %v", health, err)
				}
				_, err = port.SynchronizeModelList(context.Background(), coord)
				assertCode(t, err, "opencode_directory_unsafe")
				_, err = port.Apply(context.Background(), planned, coord)
				assertCode(t, err, "opencode_directory_unsafe")
				registry, err := app.NewPlatformRegistry([]app.PlatformRegistration{{Descriptor: port.Descriptor(), Factory: func() (app.PlatformPort, error) { return port, nil }}})
				if err != nil {
					t.Fatal(err)
				}
				service, err := app.NewPlatformService(registry, coord)
				if err != nil {
					t.Fatal(err)
				}
				_, err = service.Reconcile(context.Background(), PlatformID, desired)
				assertCode(t, err, "opencode_directory_unsafe")
				if coord.calls != 0 || coord.key != key || entropy.Len() != 128 || commitCalls != 0 || renameCalls != 0 {
					t.Fatal("unsafe parent reached mutation pipeline")
				}
				if present {
					raw := readFixture(t, filepath.Join(port.directory, "opencode.jsonc"))
					if string(raw) != "{}\n" {
						t.Fatal("config changed")
					}
				}
				entries, err := os.ReadDir(parent)
				if err != nil {
					t.Fatal(err)
				}
				want := 0
				if present {
					want = 1
				}
				if len(entries) != want {
					t.Fatal("unexpected directory/temp creation")
				}
			})
		}
	}
}

func TestOpenCodeConfigParentsAllowGroupWriteAndSymlinks(t *testing.T) {
	port, _, coord := fixture(t)
	parent := filepath.Dir(port.directory)
	if err := os.MkdirAll(parent, 0775); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0775); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(filepath.Dir(parent), "linked-config")
	if err := os.Symlink(".config", link); err != nil {
		t.Fatal(err)
	}
	port.directory = filepath.Join(link, "opencode")
	reconcile(t, port, coord, app.PlatformDesiredConnected)
	info, err := os.Lstat(port.directory)
	if err != nil {
		t.Fatal(err)
	}
	id, err := identity(info, true)
	if err != nil {
		t.Fatal(err)
	}
	id.mode = 0775 | os.ModeDir
	if safeConfigDirectory(id, fsperm.Policy{Owner: uint32(os.Geteuid())}) {
		t.Fatal("target group-write policy relaxed")
	}
}

func TestOpenCodeRechecksConfigParentsBeforeRename(t *testing.T) {
	port, _, coord := fixture(t)
	path := writeFixture(t, port, "opencode.jsonc", "{}\n", 0600)
	planned := desiredPlan(t, port, app.PlatformDesiredConnected)
	port.beforeRename = func() {
		if err := os.Chmod(filepath.Dir(port.directory), 0777); err != nil {
			t.Fatal(err)
		}
	}
	_, err := port.Apply(context.Background(), planned, coord)
	assertCode(t, err, "opencode_apply_stale")
	if string(readFixture(t, path)) != "{}\n" {
		t.Fatal("target changed")
	}
	entries, err := os.ReadDir(port.directory)
	if err != nil || len(entries) != 1 {
		t.Fatal("temp retained")
	}
}

func TestInspectDirectoryRecheckPreservesUnsafeAndIO(t *testing.T) {
	for _, kind := range []string{"unsafe", "unsafe_entry", "target_entry", "io"} {
		t.Run(kind, func(t *testing.T) {
			port, _, coord := fixture(t)
			path := writeFixture(t, port, "opencode.jsonc", "{}\n", 0600)
			nonDirectory := filepath.Join(t.TempDir(), "entry")
			if err := os.WriteFile(nonDirectory, []byte("SENTINEL"), 0600); err != nil {
				t.Fatal(err)
			}
			checkedDir, err := filepath.EvalSymlinks(port.directory)
			if err != nil {
				t.Fatal(err)
			}
			visitedTarget := false
			port.directoryLstat = func(current string) (os.FileInfo, error) {
				if kind == "unsafe_entry" && visitedTarget && current == filepath.Dir(checkedDir) {
					return os.Lstat(nonDirectory)
				}
				if kind == "target_entry" && visitedTarget && current == checkedDir {
					return os.Lstat(nonDirectory)
				}
				if kind == "io" && visitedTarget {
					return nil, syscall.EIO
				}
				info, err := os.Lstat(current)
				if current == checkedDir && !visitedTarget {
					visitedTarget = true
					if kind == "unsafe" {
						if err := os.Chmod(filepath.Dir(port.directory), 0777); err != nil {
							t.Fatal(err)
						}
					}
				}
				return info, err
			}
			_, err = port.Inspect(context.Background())
			want := "opencode_directory_unsafe"
			if kind == "io" {
				want = "opencode_inspect_unavailable"
			}
			if kind == "target_entry" {
				want = "opencode_inspect_invalid"
			}
			assertCode(t, err, want)
			if kind == "io" && !errors.Is(err, syscall.EIO) {
				t.Fatal("I/O cause lost")
			}
			if !visitedTarget || coord.calls != 0 || string(readFixture(t, path)) != "{}\n" {
				t.Fatal("read-only drift changed config/key")
			}
		})
	}
}

func TestOpenCodeDirectoryChainUsesCallerContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	calls := 0
	_, _, err := directoryChain(ctx, filepath.Join(t.TempDir(), "config"), func(string) (os.FileInfo, error) { calls++; return nil, syscall.EIO })
	if !errors.Is(err, context.Canceled) || calls != 0 {
		t.Fatal("directory chain ignored cancellation", err)
	}
}

func TestInspectRejectsAncestorRaceBeforeConfigRead(t *testing.T) {
	for _, kind := range []string{"file", "symlink"} {
		t.Run(kind, func(t *testing.T) {
			port, _, coord := fixture(t)
			path := writeFixture(t, port, "opencode.jsonc", "SENTINEL_INVALID_CONFIG", 0600)
			checkedDir, err := filepath.EvalSymlinks(port.directory)
			if err != nil {
				t.Fatal(err)
			}
			entry := filepath.Join(t.TempDir(), "entry")
			if kind == "file" {
				err = os.WriteFile(entry, []byte("SENTINEL"), 0600)
			} else {
				err = os.Symlink(".", entry)
			}
			if err != nil {
				t.Fatal(err)
			}
			port.directoryLstat = func(current string) (os.FileInfo, error) {
				if current == filepath.Dir(checkedDir) {
					return os.Lstat(entry)
				}
				return os.Lstat(current)
			}
			inspected, err := port.Inspect(context.Background())
			assertCode(t, err, "opencode_directory_unsafe")
			if inspected != nil || coord.calls != 0 || string(readFixture(t, path)) != "SENTINEL_INVALID_CONFIG" {
				t.Fatal("ancestor race was presented as absent or reached config processing")
			}
		})
	}
}
