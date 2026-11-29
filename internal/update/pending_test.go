package update

import (
	"context"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func pendingRecord() []byte {
	enablement := ""
	if runtime.GOOS == "linux" {
		enablement = "disabled"
	}
	return []byte(fmt.Sprintf("{\"schema\":1,\"prior\":{\"lifecycle\":\"not_installed\",\"enablement\":%q},\"from\":{\"sha256\":%q,\"version\":\"v1.0.0\",\"revision\":\"SENTINEL_FROM\",\"legacy\":false},\"to\":{\"sha256\":%q,\"version\":\"v1.1.0\",\"revision\":\"SENTINEL_TO\"},\"stage\":\".w8ro.stage.0123456789abcdef0123456789abcdef\",\"started_at\":\"2026-01-01T00:00:00Z\"}\n", enablement, strings.Repeat("a", 64), strings.Repeat("b", 64)))
}

func pendingUpdater(t *testing.T) Updater {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".local/bin"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".local/bin/w8ro"), []byte("SENTINEL INSTALLED"), 0700); err != nil {
		t.Fatal(err)
	}
	return Updater{Home: home, Version: "v1.0.0", Platform: runtime.GOOS + "/" + runtime.GOARCH, UID: os.Geteuid(), PlatformAdmission: func(context.Context) error { return nil }, Admission: func(context.Context) error { t.Fatal("check reached admission"); return nil }, Do: func(*http.Request) (*http.Response, error) { t.Fatal("check reached network"); return nil, nil }, Run: func(context.Context, string, []string) ([]byte, int, error) {
		t.Fatal("pending check ran identity")
		return nil, 0, nil
	}}
}

type pendingDiskEntry struct {
	Mode fs.FileMode
	Size int64
	Time int64
	Data string
}

func pendingDisk(t *testing.T, home string) map[string]pendingDiskEntry {
	t.Helper()
	entries := map[string]pendingDiskEntry{}
	err := filepath.WalkDir(home, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		value := pendingDiskEntry{Mode: info.Mode(), Size: info.Size(), Time: info.ModTime().UnixNano()}
		if info.Mode()&os.ModeSymlink != 0 {
			value.Data, err = os.Readlink(path)
		} else if info.Mode().IsRegular() {
			var raw []byte
			raw, err = os.ReadFile(path)
			value.Data = string(raw)
		}
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(home, path)
		entries[relative] = value
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return entries
}

func TestUpdateCheckPendingTransaction(t *testing.T) {
	for _, kind := range []string{"valid", "corrupt", "schema", "oversize", "mode", "symlink", "directory"} {
		for _, direct := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/direct=%v", kind, direct), func(t *testing.T) {
				updater := pendingUpdater(t)
				path := filepath.Join(updater.Home, ".local/bin/.w8ro.txn")
				raw := pendingRecord()
				switch kind {
				case "corrupt":
					raw = []byte("CORRUPT SENTINEL")
				case "schema":
					raw = []byte(strings.Replace(string(raw), `"schema":1`, `"schema":2`, 1))
				case "oversize":
					raw = []byte(strings.Repeat("S", (16<<10)+1))
				}
				if kind == "directory" {
					if err := os.Mkdir(path, 0700); err != nil {
						t.Fatal(err)
					}
				} else if kind == "symlink" {
					if err := os.Symlink("w8ro", path); err != nil {
						t.Fatal(err)
					}
				} else if err := os.WriteFile(path, raw, 0600); err != nil {
					t.Fatal(err)
				}
				if kind == "mode" {
					if err := os.Chmod(path, 0644); err != nil {
						t.Fatal(err)
					}
				}
				before := pendingDisk(t, updater.Home)
				var err error
				if direct {
					err = updater.check(context.Background())
				} else {
					err = updater.Update(context.Background(), true)
				}
				want := "recovery_required"
				if kind == "valid" {
					want = "update_pending"
				}
				if ErrorCode(err) != want {
					t.Fatalf("check code=%s, want %s", ErrorCode(err), want)
				}
				if !reflect.DeepEqual(before, pendingDisk(t, updater.Home)) {
					t.Fatal("pending check changed disk")
				}
			})
		}
	}
}

func TestUpdateCheckPendingAfterIdentity(t *testing.T) {
	for _, valid := range []bool{false, true} {
		t.Run(fmt.Sprint(valid), func(t *testing.T) {
			updater := pendingUpdater(t)
			var before map[string]pendingDiskEntry
			updater.Run = func(context.Context, string, []string) ([]byte, int, error) {
				raw := pendingRecord()
				if !valid {
					raw = []byte("CORRUPT SENTINEL")
				}
				if err := os.WriteFile(filepath.Join(updater.Home, ".local/bin/.w8ro.txn"), raw, 0600); err != nil {
					t.Fatal(err)
				}
				before = pendingDisk(t, updater.Home)
				return []byte(`{"schema_version":1,"version":"v1.0.0","revision":"SENTINEL_FROM"}`), 0, nil
			}
			want := "recovery_required"
			if valid {
				want = "update_pending"
			}
			if err := updater.Update(context.Background(), true); ErrorCode(err) != want {
				t.Fatalf("check code=%s, want %s", ErrorCode(err), want)
			}
			if before == nil || !reflect.DeepEqual(before, pendingDisk(t, updater.Home)) {
				t.Fatal("second pending snapshot changed disk")
			}
		})
	}
}

func TestUpdatePendingCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	updater := Updater{}
	if ErrorCode(updater.pendingUpdate(ctx, nil, nil)) != "interrupted" {
		t.Fatal("pending masked cancellation")
	}
}
