package main

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestAtomicCommitNeverOverwritesRacingTarget(t *testing.T) {
	t.Parallel()
	_, _, home := testConfiguration(t)
	dir, err := openDirectory(home)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	prepared, err := prepareFile(dir, []byte("NEW PUBLIC DOCUMENT"), 0o644, fileOperations{})
	if err != nil {
		t.Fatal(err)
	}
	defer prepared.cleanup()
	if err := os.WriteFile(filepath.Join(home, "rc.json"), []byte("RACING DOCUMENT"), 0o644); err != nil {
		t.Fatal(err)
	}
	committed, err := prepared.commit("rc.json")
	if err == nil || committed || !errors.Is(err, unix.EEXIST) {
		t.Fatal("racing target was overwritten")
	}
	prepared.cleanup()
	raw, _ := os.ReadFile(filepath.Join(home, "rc.json"))
	entries, _ := os.ReadDir(home)
	if string(raw) != "RACING DOCUMENT" || len(entries) != 2 {
		t.Fatal("atomic refusal changed the target or left a temporary file")
	}
}

func TestOutputAncestorsRejectSymlinksAndWritableDirectories(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"symlink", "writable", "relative"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, _, home := testConfiguration(t)
			path := filepath.Join(home, "unsafe")
			expected := "unsafe directory"
			switch name {
			case "symlink":
				if err := os.Symlink(home, path); err != nil {
					t.Fatal(err)
				}
				expected = "directory unavailable"
			case "writable":
				if err := os.Mkdir(path, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(path, 0o777); err != nil {
					t.Fatal(err)
				}
			case "relative":
				path = "."
			}
			if name != "relative" {
				if _, err := os.Lstat(path); err != nil {
					t.Fatal("admission fixture is missing:", err)
				}
			}
			dir, err := openDirectory(path)
			if err == nil {
				dir.Close()
				t.Fatal("unsafe directory accepted")
			}
			assertOperationCode(t, err, expected)
			if errors.Is(err, unix.ENOENT) {
				t.Fatal("fixture reached a missing-path error instead of admission")
			}
		})
	}
}

func TestPublicWriteFailureReportsOnlyCommittedNames(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"write", "file sync", "first rename", "second rename", "directory sync"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg, _, home := testConfiguration(t)
			createTestKey(t, cfg)
			o := testOptions(t, home)
			cause := errors.New("SENTINEL secret-bearing storage cause")
			var order []string
			cfg.files.rename = func(dir int, from, to string) error {
				order = append(order, to)
				if name == "first rename" || name == "second rename" && to == "stable.json" {
					return cause
				}
				return renameNoReplace(dir, from, to)
			}
			switch name {
			case "write":
				cfg.files.write = func(*os.File, []byte) error { return cause }
			case "file sync":
				cfg.files.sync = func(*os.File) error { return cause }
			case "directory sync":
				cfg.files.sync = func(f *os.File) error {
					stat, _ := f.Stat()
					if stat.IsDir() {
						return cause
					}
					return f.Sync()
				}
			}
			err := run(signArgs(o), io.Discard, cfg)
			if err == nil || strings.Contains(err.Error(), "SENTINEL") || strings.Contains(err.Error(), home) {
				t.Fatal("failure succeeded or leaked input/path")
			}
			entries, readErr := os.ReadDir(o.output)
			if readErr != nil {
				t.Fatal(readErr)
			}
			partial := name == "second rename" || name == "directory sync"
			if partial {
				if len(entries) != 1 || entries[0].Name() != "rc.json" ||
					!strings.Contains(err.Error(), "written: rc.json") || !strings.Contains(err.Error(), "new output directory") ||
					strings.Contains(err.Error(), "written: stable.json") {
					t.Fatal("partial failure was not accurately reported")
				}
			} else if len(entries) != 0 {
				t.Fatal("failed preparation/first commit left a file")
			}
			if len(order) > 0 && order[0] != "rc.json" {
				t.Fatal("stable was written before rc")
			}
		})
	}
}

func TestBothChannelsVerifiedBeforeAnyOutputWrite(t *testing.T) {
	t.Parallel()
	cfg, _, home := testConfiguration(t)
	createTestKey(t, cfg)
	o := testOptions(t, home)
	o.firstStable = false
	o.previousStable = writePrevious(t, cfg, o, "stable", "v2.0.0", 10, cfg.now(), false)
	cfg.files.write = func(*os.File, []byte) error { t.Fatal("rc was written before stable validation"); return nil }
	if err := run(signArgs(o), io.Discard, cfg); err == nil {
		t.Fatal("stable rollback was accepted")
	}
	entries, _ := os.ReadDir(o.output)
	if len(entries) != 0 {
		t.Fatal("rc appeared before both channels passed verification")
	}
}
