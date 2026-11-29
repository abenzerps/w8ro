package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestReleaseRootAdmissionForEveryCommand(t *testing.T) {
	for _, command := range []string{"init-key", "sign-v3"} {
		for _, condition := range []string{"missing", "same volume", "home stat", "root stat", "separate volume"} {
			t.Run(command+"/"+condition, func(t *testing.T) {
				cfg := testConfiguration(t)
				if command != "init-key" {
					public, err := initializeKey(cfg)
					if err != nil {
						t.Fatal(err)
					}
					cfg.publicKey = public
					writeTestRecord(t, cfg)
				}
				// Remove the preexisting transaction lock so rejection must leave it absent.
				if err := os.Remove(filepath.Join(cfg.privateRoot, privateLockName)); err != nil && !errors.Is(err, os.ErrNotExist) {
					t.Fatal(err)
				}
				args := []string{command}
				switch command {
				case "sign-v3":
					args = append(args, "1", "1793577600", "1793664000", "v1internal", "1.1.13", "123", "--output", filepath.Join(cfg.repositoryRoot, "manifest.json"))
				}
				var want error
				switch condition {
				case "missing":
					if err := os.RemoveAll(cfg.privateRoot); err != nil {
						t.Fatal(err)
					}
					want = errReleaseRootMissing
				case "same volume":
					cfg.statVolume = nil
					want = errReleaseRootVolume
				case "home stat", "root stat":
					failAt := 1
					if condition == "root stat" {
						failAt = 2
					}
					calls := 0
					cfg.statVolume = func(fd int, st *unix.Stat_t) error {
						calls++
						if calls == failAt {
							return errors.New("SENTINEL_STAT_CAUSE")
						}
						return unix.Fstat(fd, st)
					}
					want = errReleaseRootStat
				}
				var output bytes.Buffer
				err := run(args, &output, cfg)
				if want == nil {
					if err != nil {
						t.Fatal(err)
					}
					if _, err := os.Stat(filepath.Join(cfg.privateRoot, privateLockName)); err != nil {
						t.Fatal("accepted root did not use transaction lock")
					}
				} else {
					if !errors.Is(err, want) || publicError(err) != want.Error() {
						t.Fatalf("root rejection = %v, want %v", err, want)
					}
					if output.Len() != 0 {
						t.Fatal("rejection wrote stdout")
					}
					if _, err := os.Lstat(filepath.Join(cfg.privateRoot, privateLockName)); !errors.Is(err, os.ErrNotExist) {
						t.Fatal("rejection created lock")
					}
					entries, err := os.ReadDir(cfg.repositoryRoot)
					if err != nil || len(entries) != 0 {
						t.Fatal("rejection wrote public output")
					}
					if condition == "missing" {
						if _, err := os.Lstat(cfg.privateRoot); !errors.Is(err, os.ErrNotExist) {
							t.Fatal("missing root recreated")
						}
					}
				}
			})
		}
	}
}

func TestProductionConfigurationHasNoVolumeStatSeam(t *testing.T) {
	cfg, err := productionConfiguration()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.statVolume != nil {
		t.Fatal("production enabled a volume stat seam")
	}
}

func TestRootAdmissionRetainsPermissionsAndNoFollow(t *testing.T) {
	for _, condition := range []string{"root mode", "root symlink", "ancestor symlink", "ancestor writable"} {
		t.Run(condition, func(t *testing.T) {
			cfg := testConfiguration(t)
			switch condition {
			case "root mode":
				if err := os.Chmod(cfg.privateRoot, 0o750); err != nil {
					t.Fatal(err)
				}
			case "root symlink":
				if err := os.Rename(cfg.privateRoot, cfg.privateRoot+".original"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(cfg.privateRoot+".original", cfg.privateRoot); err != nil {
					t.Fatal(err)
				}
			case "ancestor symlink":
				link := filepath.Join(cfg.repositoryRoot, "link")
				if err := os.Symlink(filepath.Dir(cfg.privateRoot), link); err != nil {
					t.Fatal(err)
				}
				cfg.privateRoot = filepath.Join(link, privateRootName)
			case "ancestor writable":
				if err := os.Chmod(filepath.Dir(cfg.privateRoot), 0o777); err != nil {
					t.Fatal(err)
				}
			}
			var output bytes.Buffer
			if err := run([]string{"init-key"}, &output, cfg); !errors.Is(err, errKeyUnavailable) {
				t.Fatalf("unsafe admission = %v", err)
			}
			if output.Len() != 0 {
				t.Fatal("unsafe root generated a key")
			}
		})
	}
}
