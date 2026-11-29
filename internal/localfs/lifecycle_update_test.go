package localfs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func updateHome(t *testing.T) string {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(home, 0700); err != nil {
		t.Fatal(err)
	}
	return home
}
func TestReadInstalledNoWrites(t *testing.T) {
	home := updateHome(t)
	for _, parent := range []string{"", ".local", ".local/bin"} {
		if parent != "" {
			if err := os.Mkdir(filepath.Join(home, parent), 0700); err != nil {
				t.Fatal(err)
			}
		}
		f, valid, _, pending, err := ReadInstalled(context.Background(), home)
		if f != nil || valid || pending || err != nil {
			t.Fatalf("missing: %v %v %v %v", f, valid, pending, err)
		}
		if _, err := os.Lstat(filepath.Join(home, ".local/bin/.w8ro.lock")); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("created lock")
		}
	}
	path := filepath.Join(home, ".local/bin/w8ro")
	os.WriteFile(path, []byte("SENTINEL"), 0700)
	f, valid, _, pending, err := ReadInstalled(context.Background(), home)
	if err != nil || !valid || pending || f == nil {
		t.Fatalf("installed: %v %v %v", valid, pending, err)
	}
	f.Close()
	os.WriteFile(filepath.Join(home, ".local/bin/.w8ro.txn"), []byte("SENTINEL"), 0600)
	f, _, _, pending, err = ReadInstalled(context.Background(), home)
	if f != nil {
		f.Close()
	}
	if err != nil || !pending {
		t.Fatal("pending", err)
	}
}
func TestDownloadedStageSeal(t *testing.T) {
	home := updateHome(t)
	lease, err := LockLifecycle(context.Background(), home)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	raw := []byte("SENTINEL ARTIFACT")
	hash := sha256.Sum256(raw)
	stage, err := lease.CreateDownloadedStage(context.Background(), bytes.NewReader(raw), int64(len(raw)), hash)
	if err != nil {
		t.Fatal(err)
	}
	file, err := lease.StageFile(context.Background(), stage)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	info, _ := file.Stat()
	got, _ := io.ReadAll(file)
	if info.Mode().Perm() != 0700 || !bytes.Equal(got, raw) || stage.SHA256 != hash {
		t.Fatal("unsealed stage")
	}
	lease.RemoveStage(context.Background(), stage)
	for _, test := range []struct {
		raw  []byte
		hash [32]byte
		want error
	}{
		{raw[:2], hash, ErrDownloadSize}, {append(bytes.Clone(raw), 'x'), hash, ErrDownloadSize}, {raw, [32]byte{}, ErrDownloadChecksum},
	} {
		if _, err := lease.CreateDownloadedStage(context.Background(), bytes.NewReader(test.raw), int64(len(raw)), test.hash); !errors.Is(err, test.want) {
			t.Fatal(err)
		}
		names, _ := os.ReadDir(filepath.Join(home, ".local/bin"))
		for _, name := range names {
			if LifecycleStageName(name.Name()) {
				t.Fatal("partial stage leaked")
			}
		}
	}
}
func TestDownloadedStageInterrupt(t *testing.T) {
	home := updateHome(t)
	lease, err := LockLifecycle(context.Background(), home)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	ctx, cancel := context.WithCancel(context.Background())
	reader := &cancelDownload{cancel: cancel}
	if _, err := lease.CreateDownloadedStage(ctx, reader, 10, [32]byte{}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	names, _ := os.ReadDir(filepath.Join(home, ".local/bin"))
	for _, name := range names {
		if LifecycleStageName(name.Name()) {
			t.Fatal("interrupted stage leaked")
		}
	}
}

type cancelDownload struct{ cancel context.CancelFunc }

func (r *cancelDownload) Read(p []byte) (int, error) { r.cancel(); p[0] = 'x'; return 1, nil }
func TestDownloadedStageUnsafeEntries(t *testing.T) {
	home := updateHome(t)
	lease, err := LockLifecycle(context.Background(), home)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	path := filepath.Join(home, ".local/bin/w8ro")
	os.Symlink("missing", path)
	if f, _, _, _, err := ReadInstalled(context.Background(), home); err == nil {
		if f != nil {
			f.Close()
		}
		t.Fatal("symlink admitted")
	}
	os.Remove(path)
	os.WriteFile(path, []byte("SENTINEL"), 0700)
	os.Link(path, path+".link")
	f, valid, _, _, err := ReadInstalled(context.Background(), home)
	if f != nil {
		f.Close()
	}
	if err == nil && valid {
		t.Fatal("hardlink admitted")
	}
}

func TestCreateStageCancelAndReopenChecks(t *testing.T) {
	t.Run("cancel-during-copy-cleans-stage", func(t *testing.T) {
		home := updateHome(t)
		lease, err := LockLifecycle(context.Background(), home)
		if err != nil {
			t.Fatal(err)
		}
		defer lease.Close()
		source, err := os.CreateTemp(home, "source")
		if err != nil {
			t.Fatal(err)
		}
		defer source.Close()
		if _, err := source.Write([]byte("SENTINEL_STAGE_PAYLOAD")); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		_, err = lease.createStage(ctx, source, false, func(string) error {
			cancel()
			return nil
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("createStage error = %v; want context.Canceled", err)
		}
		entries, err := os.ReadDir(filepath.Join(home, ".local/bin"))
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if LifecycleStageName(entry.Name()) {
				t.Fatalf("stage artifact leaked after cancel: %s", entry.Name())
			}
		}
	})

	t.Run("open-stage-acl-error-and-cancel-cleanup", func(t *testing.T) {
		home := updateHome(t)
		lease, err := LockLifecycle(context.Background(), home)
		if err != nil {
			t.Fatal(err)
		}
		defer lease.Close()

		sentinel := errors.New("acl denied")
		_, _, err = lease.openNewStageWithACL(context.Background(), func(context.Context, int, bool) error {
			return sentinel
		})
		if errorCode(err) != CodeTemporaryUnsafe || !errors.Is(err, sentinel) {
			t.Fatalf("openNewStageWithACL error = %v; want temporary_unsafe wrapping sentinel", err)
		}

		_, _, err = lease.openNewStageWithACL(context.Background(), func(context.Context, int, bool) error {
			return context.Canceled
		})
		if errorCode(err) != CodeCanceled || !errors.Is(err, context.Canceled) {
			t.Fatalf("openNewStageWithACL cancel error = %v; want canceled", err)
		}

		entries, err := os.ReadDir(filepath.Join(home, ".local/bin"))
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if LifecycleStageName(entry.Name()) {
				t.Fatalf("stage artifact leaked after open ACL failure: %s", entry.Name())
			}
		}
	})

	t.Run("create-stage-joins-cleanup-error", func(t *testing.T) {
		home := updateHome(t)
		lease, err := LockLifecycle(context.Background(), home)
		if err != nil {
			t.Fatal(err)
		}
		defer lease.Close()
		source, err := os.CreateTemp(home, "source")
		if err != nil {
			t.Fatal(err)
		}
		defer source.Close()
		if _, err := source.Write([]byte("SENTINEL_STAGE_JOIN")); err != nil {
			t.Fatal(err)
		}
		sentinel := errors.New("checkpoint failed")
		binDir := filepath.Join(home, ".local/bin")
		_, err = lease.createStage(context.Background(), source, false, func(string) error {
			entries, readErr := os.ReadDir(binDir)
			if readErr != nil {
				return readErr
			}
			for _, entry := range entries {
				if LifecycleStageName(entry.Name()) {
					stagePath := filepath.Join(binDir, entry.Name())
					if rmErr := os.Remove(stagePath); rmErr != nil {
						return rmErr
					}
					if writeErr := os.WriteFile(stagePath, []byte("SWAPPED"), 0o600); writeErr != nil {
						return writeErr
					}
				}
			}
			return sentinel
		})
		if !errors.Is(err, sentinel) {
			t.Fatalf("primary error lost: %v", err)
		}
		if errorCode(err) != CodeRaced {
			t.Fatalf("cleanup CodeRaced not joined: %v", err)
		}
	})

	t.Run("seal-stage-reopen-identity-and-acl", func(t *testing.T) {
		home := updateHome(t)
		lease, err := LockLifecycle(context.Background(), home)
		if err != nil {
			t.Fatal(err)
		}
		defer lease.Close()

		payload := []byte("SENTINEL_SEAL_PAYLOAD")
		digest := sha256.Sum256(payload)
		sentinel := errors.New("reopen acl denied")
		for _, tc := range []struct {
			name     string
			checkACL func(context.Context, int, bool) error
			wantCode Code
			wantErr  error
		}{
			{
				name:     "acl-error",
				checkACL: func(context.Context, int, bool) error { return sentinel },
				wantCode: CodeRaced,
				wantErr:  sentinel,
			},
			{
				name:     "acl-cancel",
				checkACL: func(context.Context, int, bool) error { return context.Canceled },
				wantCode: CodeCanceled,
				wantErr:  context.Canceled,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				stage, file, err := lease.openNewStage(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				if _, err := file.Write(payload); err != nil {
					_ = file.Close()
					t.Fatal(err)
				}
				stage.Size = int64(len(payload))
				stage.SHA256 = digest
				err = lease.sealStageWithACL(context.Background(), stage, file, true, tc.checkACL)
				_ = lease.RemoveStage(context.Background(), stage)
				if errorCode(err) != tc.wantCode || !errors.Is(err, tc.wantErr) {
					t.Fatalf("sealStageWithACL error = %v; want code=%q err=%v", err, tc.wantCode, tc.wantErr)
				}
			})
		}
	})

	t.Run("hardlink-before-seal-does-not-fchmod", func(t *testing.T) {
		home := updateHome(t)
		lease, err := LockLifecycle(context.Background(), home)
		if err != nil {
			t.Fatal(err)
		}
		defer lease.Close()
		source, err := os.CreateTemp(home, "source")
		if err != nil {
			t.Fatal(err)
		}
		defer source.Close()
		if _, err := source.Write([]byte("SENTINEL_HARDLINK_STAGE")); err != nil {
			t.Fatal(err)
		}
		binDir := filepath.Join(home, ".local/bin")
		hardlinkPath := filepath.Join(home, "stage-hardlink")
		linked := false
		_, err = lease.createStage(context.Background(), source, true, func(string) error {
			entries, readErr := os.ReadDir(binDir)
			if readErr != nil {
				return readErr
			}
			for _, entry := range entries {
				if LifecycleStageName(entry.Name()) {
					if linkErr := os.Link(filepath.Join(binDir, entry.Name()), hardlinkPath); linkErr != nil {
						return linkErr
					}
					linked = true
				}
			}
			return nil
		})
		if !linked {
			t.Fatal("hardlink seam did not find stage file")
		}
		if errorCode(err) != CodeRaced {
			t.Fatalf("createStage error = %v; want raced", err)
		}
		info, statErr := os.Lstat(hardlinkPath)
		if statErr != nil {
			t.Fatal(statErr)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("shared hardlink mode = %o; want 0600 (Fchmod should not have run)", info.Mode().Perm())
		}
		entries, err := os.ReadDir(binDir)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if LifecycleStageName(entry.Name()) {
				t.Fatalf("stage artifact leaked after hardlink race: %s", entry.Name())
			}
		}
	})
}
