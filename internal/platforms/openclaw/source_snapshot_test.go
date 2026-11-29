package openclaw

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestConfigSourceRejectsDescriptorMetadataDrift(t *testing.T) {
	for _, phase := range []string{"before_open", "after_read"} {
		for _, change := range []string{"hardlink", "mode", "size", "mtime", "path_replacement"} {
			t.Run(phase+"/"+change, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "openclaw.json")
				original := []byte("{\"foreign\":\"SENTINEL_SOURCE\"}\n")
				if err := os.WriteFile(path, original, 0o600); err != nil {
					t.Fatal(err)
				}
				stamp := time.Unix(1234567890, 0)
				if err := os.Chtimes(path, stamp, stamp); err != nil {
					t.Fatal(err)
				}
				before, err := os.Stat(path)
				if err != nil {
					t.Fatal(err)
				}
				calls := 0
				mutate := func() {
					calls++
					var err error
					switch change {
					case "hardlink":
						err = os.Link(path, path+".link")
					case "mode":
						err = os.Chmod(path, 0o644)
					case "size":
						err = os.WriteFile(path, append(bytes.Clone(original), ' '), 0o600)
					case "mtime":
						err = os.Chtimes(path, stamp.Add(time.Second), stamp.Add(time.Second))
					case "path_replacement":
						err = os.Rename(path, path+".original")
						if err == nil {
							err = os.WriteFile(path, original, 0o600)
						}
					}
					if err != nil {
						t.Fatal(err)
					}
					after, err := os.Stat(path)
					if err != nil {
						t.Fatal(err)
					}
					if change != "path_replacement" && !os.SameFile(before, after) {
						t.Fatal("fixture unexpectedly replaced the inode")
					}
				}
				reader := configSourceReader{}
				if phase == "before_open" {
					reader.beforeOpen = mutate
				} else {
					reader.afterRead = mutate
				}
				raw, source, err := reader.read(context.Background(), path)
				if calls != 1 {
					t.Fatal("drift hook did not run exactly once")
				}
				if !errors.Is(err, errConfigInvalid) || len(raw) != 0 || source != (sourcePrecondition{}) {
					t.Fatalf("drifting source admitted: err=%v rawBytes=%d present=%s", err, len(raw), source.presence)
				}
			})
		}
	}
}

func TestConfigSourceBindsSafePrivateAndWideSnapshots(t *testing.T) {
	for _, mode := range []os.FileMode{0o600, 0o644} {
		t.Run(mode.String(), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "openclaw.json")
			expected := []byte("{\"foreign\":\"SENTINEL_SOURCE\"}\n")
			if err := os.WriteFile(path, expected, mode); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, mode); err != nil {
				t.Fatal(err)
			}
			raw, source, err := readSource(context.Background(), path)
			if err != nil {
				t.Fatal(err)
			}
			defer clear(raw)
			info, err := os.Lstat(path)
			if err != nil {
				t.Fatal(err)
			}
			id, err := filesystemIdentityFromInfo(info)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(raw, expected) || source.digest != sha256.Sum256(raw) || source.file != id || source.file.mode.Perm() != mode {
				t.Fatal("returned bytes and source are not the same verified snapshot")
			}
		})
	}
}

func TestConfigSourceIdentityRejectsForeignOwnerWithSameInode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "openclaw.json")
	if err := os.WriteFile(path, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	expected, err := filesystemIdentityFromInfo(info)
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := foreignStat(path)(path)
	if err != nil {
		t.Fatal(err)
	}
	foreignIdentity, err := filesystemIdentityFromInfo(foreign)
	if err != nil || expected.device != foreignIdentity.device || expected.inode != foreignIdentity.inode || expected.uid == foreignIdentity.uid {
		t.Fatal("fixture did not isolate owner drift on the same device/inode")
	}
	if matchesSourceFile(foreign, expected) {
		t.Fatal("same device/inode admitted a different owner")
	}
}
