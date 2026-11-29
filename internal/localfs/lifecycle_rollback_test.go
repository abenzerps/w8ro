package localfs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"os"
	"path/filepath"
	"testing"
)

func TestRollbackStageSource(t *testing.T) {
	for _, kind := range []string{"valid", "absent", "same", "mode", "symlink", "hardlink", "directory", "owner", "swap"} {
		t.Run(kind, func(t *testing.T) {
			ctx := context.Background()
			home := updateHome(t)
			lease, err := LockLifecycle(ctx, home)
			if err != nil {
				t.Fatal(err)
			}
			defer lease.Close()
			path := filepath.Join(home, ".local/bin/.w8ro.previous")
			raw := []byte("SENTINEL PREVIOUS")
			os.WriteFile(path, raw, 0600)
			wantError := false
			switch kind {
			case "absent":
				os.Remove(path)
			case "mode":
				os.Chmod(path, 0700)
				wantError = true
			case "symlink":
				os.Remove(path)
				os.WriteFile(filepath.Join(home, "source"), raw, 0600)
				os.Symlink(filepath.Join(home, "source"), path)
				wantError = true
			case "hardlink":
				os.Link(path, filepath.Join(home, "source"))
				wantError = true
			case "directory":
				os.Remove(path)
				os.Mkdir(path, 0700)
				wantError = true
			case "owner":
				if isOwnedSingleRegular(fileMetadata{uid: uint32(os.Geteuid() + 1), mode: 0100600, linkCount: 1}) {
					t.Fatal("foreign source admitted")
				}
				return
			case "swap":
				file, err := lease.openTransactionFile(ctx, previousName)
				if err != nil {
					t.Fatal(err)
				}
				defer file.Close()
				other := filepath.Join(home, "other")
				os.WriteFile(other, raw, 0600)
				os.Rename(other, path)
				if err := lease.sealTransactionFile(ctx, file, previousName); err == nil {
					t.Fatal("source swap admitted")
				}
				return
			}
			before, _ := os.Lstat(path)
			digest := [32]byte{}
			if kind == "same" {
				digest = sha256.Sum256(raw)
			}
			stage, err := lease.CreateRollbackStage(ctx, digest)
			if (err != nil) != wantError {
				t.Fatal(kind, err)
			}
			if kind == "valid" {
				if stage == nil || stage.SHA256 != sha256.Sum256(raw) {
					t.Fatal("invalid stage")
				}
				f, e := lease.StageFile(ctx, stage)
				if e != nil {
					t.Fatal(e)
				}
				info, _ := f.Stat()
				f.Close()
				if info.Mode().Perm() != 0700 {
					t.Fatal("not executable")
				}
				lease.RemoveStage(ctx, stage)
			} else if stage != nil {
				t.Fatal("unexpected stage")
			}
			after, _ := os.Lstat(path)
			if before != nil && (!os.SameFile(before, after) || before.Mode() != after.Mode() || !before.ModTime().Equal(after.ModTime())) {
				t.Fatal("source mutated")
			}
			if kind == "valid" || kind == "same" {
				got, _ := os.ReadFile(path)
				if !bytes.Equal(got, raw) {
					t.Fatal("source content mutated")
				}
			}
			entries, _ := os.ReadDir(filepath.Dir(path))
			for _, e := range entries {
				if LifecycleStageName(e.Name()) {
					t.Fatal("stage leak")
				}
			}
		})
	}
}
