package main

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

type failingEntropy struct{ t *testing.T }

func (r failingEntropy) Read([]byte) (int, error) {
	r.t.Fatal("rejected operation generated a key")
	return 0, io.EOF
}

func rootTree(t *testing.T, home string) map[string]os.FileMode {
	t.Helper()
	tree := map[string]os.FileMode{}
	err := filepath.WalkDir(home, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		tree[path] = info.Mode()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return tree
}

func TestReleaseRootRejectsBeforePrivateWork(t *testing.T) {
	t.Parallel()
	for _, command := range []string{"keygen", "verify-backup", "build", "sign", "sign-backup"} {
		for _, rejection := range []string{"missing", "same volume", "home stat", "root stat"} {
			t.Run(command+"/"+rejection, func(t *testing.T) {
				t.Parallel()
				cfg, tty, home := testConfiguration(t)
				o := testOptions(t, home)
				args := []string{command}
				switch command {
				case "build":
					profiles := filepath.Join(home, "unread-profiles")
					if err := os.Mkdir(profiles, 0o700); err != nil {
						t.Fatal(err)
					}
					args = buildArgs(buildOptions{"v1.0.0", profiles, filepath.Join(home, "unwritten-release")})
				case "sign", "sign-backup":
					o.backup = command == "sign-backup"
					args = signArgs(o)
				}
				expected := "release_root_not_separate_volume"
				switch rejection {
				case "missing":
					if err := os.Remove(filepath.Join(home, ".w8ro-release")); err != nil {
						t.Fatal(err)
					}
					expected = "release_root_missing"
				case "same volume":
					cfg.statVolume = nil
				default:
					want := 1
					if rejection == "root stat" {
						want = 2
					}
					calls := 0
					cfg.statVolume = func(fd int, st *unix.Stat_t) error {
						calls++
						if calls == want {
							return errors.New("SENTINEL_STAT_ERROR")
						}
						return unix.Fstat(fd, st)
					}
					expected = "release_root_stat_failed"
				}
				cfg.openTerminal = func() (terminal, error) { t.Fatal("root rejection opened the terminal"); return terminal{}, nil }
				cfg.random = failingEntropy{t}
				cfg.build.getenv = func(string) string { return "" }
				cfg.build.directory = home
				gitCalls, sourceInspected := 0, false
				cfg.build.run = func(c buildCommand) (buildResult, error) {
					if command != "build" || c.executable != "git" {
						t.Fatal("root rejection ran a tool/binder or read profiles")
					}
					gitCalls++
					switch c.arguments[len(c.arguments)-1] {
					case "--show-toplevel":
						return buildResult{stdout: []byte(home + "\n")}, nil
					case "HEAD^{commit}":
						sourceInspected = true
						return buildResult{stdout: []byte(strings.Repeat("a", 40) + "\n")}, nil
					default:
						return buildResult{}, nil
					}
				}
				cfg.home = func() (string, error) {
					if command == "build" {
						if !sourceInspected {
							t.Fatal("release root admission preceded source inspection")
						}
						entries, err := os.ReadDir(home)
						if err != nil {
							t.Fatal(err)
						}
						for _, entry := range entries {
							if strings.HasPrefix(entry.Name(), ".productrelease-task-") {
								t.Fatal("task created before release root admission")
							}
						}
					}
					return home, nil
				}
				cfg.files.write = func(*os.File, []byte) error { t.Fatal("root rejection wrote a file"); return nil }
				before := rootTree(t, home)
				var output bytes.Buffer
				err := run(args, &output, cfg)
				assertOperationCode(t, err, expected)
				if command == "build" && (!sourceInspected || gitCalls != 4) {
					t.Fatal("release root was checked before clean source/commit admission")
				}
				if output.Len() != 0 || tty.writeCalls != 0 || tty.readCalls != 0 || !reflect.DeepEqual(before, rootTree(t, home)) {
					t.Fatal("root rejection had a side effect")
				}
			})
		}
	}
}

func TestProductionReleaseVolumeStatCannotBeOverridden(t *testing.T) {
	t.Parallel()
	if productionConfiguration().statVolume != nil {
		t.Fatal("production enabled a volume stat seam")
	}
}
