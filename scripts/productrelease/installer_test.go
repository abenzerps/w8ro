package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func installerFixture(t *testing.T) (configuration, installerOptions, releaseInventory) {
	t.Helper()
	cfg, _, home := testConfiguration(t)
	release := filepath.Join(home, "release")
	if err := os.Mkdir(release, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, target := range releaseTargets {
		path := filepath.Join(release, target.name)
		if err := os.WriteFile(path, []byte("SENTINEL "+target.name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	commit := strings.Repeat("a", 40)
	if err := writeBuildInventory(release, "v1.4.2", commit, fileOperations{}); err != nil {
		t.Fatal(err)
	}
	cfg.build.verify = func(string, buildTarget, string, string) error { return nil }
	dir, err := openDirectory(release)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	inv, err := installerBuildInventory(dir, cfg.build.verify)
	if err != nil {
		t.Fatal(err)
	}
	return cfg, installerOptions{release, "https://example.invalid/releases"}, inv
}

func TestInstallerEmbeddedTupleAndInventory(t *testing.T) {
	t.Parallel()
	cfg, o, inv := installerFixture(t)
	before, _ := os.ReadFile(filepath.Join(o.release, "release-inventory.json"))
	var out bytes.Buffer
	if err := run([]string{"installer", "--release-dir", o.release, "--artifact-root", o.root + "/"}, &out, cfg); err != nil {
		t.Fatal(err)
	}
	if out.String() != "installer artifacts generated\n" {
		t.Fatal(out.String())
	}
	stable, err := os.ReadFile(filepath.Join(o.release, "installer", "install.sh"))
	if err != nil {
		t.Fatal(err)
	}
	versioned, err := os.ReadFile(filepath.Join(o.release, "installer", inv.Version, "install.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(stable, versioned) || !bytes.Equal(stable, renderInstaller(inv, o.root)) {
		t.Fatal("script copies differ")
	}
	for _, a := range inv.Artifacts {
		for _, want := range []string{a.SHA256, fmt.Sprint(a.Size), artifactURL(o.root, inv.Version, a.Name)} {
			if !bytes.Contains(stable, []byte(want)) {
				t.Fatalf("missing embedded %q", want)
			}
		}
	}
	raw, err := os.ReadFile(filepath.Join(o.release, "installer", "installer-inventory.json"))
	if err != nil {
		t.Fatal(err)
	}
	var got installerInventory
	if json.Unmarshal(raw, &got) != nil || got.Version != inv.Version || got.Commit != inv.Commit || got.Root != o.root || len(got.Scripts) != 2 {
		t.Fatal("invalid installer inventory")
	}
	hash := sha256.Sum256(stable)
	for _, a := range got.Scripts {
		if a.SHA256 != hex.EncodeToString(hash[:]) || a.Size != int64(len(stable)) {
			t.Fatal("script inventory mismatch")
		}
		st, err := os.Stat(filepath.Join(o.release, "installer", a.Name))
		if err != nil || st.Mode().Perm() != 0o644 {
			t.Fatal("script mode", err)
		}
	}
	after, _ := os.ReadFile(filepath.Join(o.release, "release-inventory.json"))
	if !bytes.Equal(before, after) {
		t.Fatal("binary inventory changed")
	}
	if err := generateInstaller(cfg, o, io.Discard); err == nil {
		t.Fatal("existing installer overwritten")
	}
}

func TestInstallerRejectsInputs(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"checksum", "extra-checksum", "inventory", "duplicate-field", "version", "commit", "artifact", "symlink", "fifo", "hardlink", "mode", "root-mode", "metadata-size", "metadata"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg, o, inv := installerFixture(t)
			path := filepath.Join(o.release, "SHA256SUMS")
			switch name {
			case "checksum":
				os.WriteFile(path, []byte("bad\n"), 0o644)
			case "extra-checksum":
				f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
				f.WriteString("extra\n")
				f.Close()
			case "inventory":
				os.WriteFile(filepath.Join(o.release, "release-inventory.json"), []byte("{}\n"), 0o644)
			case "duplicate-field":
				raw, _ := os.ReadFile(filepath.Join(o.release, "release-inventory.json"))
				raw = bytes.Replace(raw, []byte("{\"version\":"), []byte("{\"version\":\"v9.0.0\",\"version\":"), 1)
				os.WriteFile(filepath.Join(o.release, "release-inventory.json"), raw, 0o644)
			case "version", "commit":
				if name == "version" {
					inv.Version = "../../bad"
				} else {
					inv.Commit = "dev"
				}
				raw, _ := json.Marshal(inv)
				os.WriteFile(filepath.Join(o.release, "release-inventory.json"), append(raw, '\n'), 0o644)
			case "artifact":
				os.WriteFile(filepath.Join(o.release, inv.Artifacts[0].Name), []byte("CHANGED"), 0o755)
			case "symlink":
				os.Rename(path, path+".old")
				os.Symlink(path+".old", path)
			case "fifo":
				os.Remove(path)
				if err := exec.Command("/usr/bin/mkfifo", path).Run(); err != nil {
					t.Fatal(err)
				}
			case "hardlink":
				os.Link(path, path+".link")
			case "mode":
				os.Chmod(path, 0o666)
			case "root-mode":
				os.Chmod(o.release, 0o755)
			case "metadata-size":
				os.WriteFile(filepath.Join(o.release, "release-inventory.json"), bytes.Repeat([]byte(" "), 16385), 0o644)
			default:
				cfg.build.verify = func(string, buildTarget, string, string) error { return errors.New("SENTINEL metadata mismatch") }
			}
			if err := generateInstaller(cfg, o, io.Discard); err == nil {
				t.Fatal("invalid input accepted")
			}
			if _, err := os.Lstat(filepath.Join(o.release, "installer")); !os.IsNotExist(err) {
				t.Fatal("invalid input published output")
			}
		})
	}
	for _, args := range [][]string{
		nil,
		{"--release-dir", "relative", "--artifact-root", "https://example.invalid"},
		{"--release-dir", "/tmp", "--artifact-root", "http://example.invalid"},
		{"--release-dir", "/tmp", "--artifact-root", "https://user:password@example.invalid"},
		{"--release-dir", "/tmp", "--release-dir", "/tmp", "--artifact-root", "https://example.invalid"},
		{"--release-dir", "/tmp", "--artifact-root", "https://example.invalid", "--artifact-root", "https://example.invalid"},
		{"--unknown"},
	} {
		if _, err := parseInstaller(args); err == nil {
			t.Fatal("bad flags accepted")
		}
	}
}

func TestInstallerAtomicFailures(t *testing.T) {
	t.Parallel()
	for _, step := range []string{"write", "sync", "rename", "publish", "publish-sync", "racing-target"} {
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			cfg, o, _ := installerFixture(t)
			cause := errors.New("SENTINEL private failure")
			if step == "write" {
				cfg.files.write = func(*os.File, []byte) error { return cause }
			}
			if step == "sync" {
				cfg.files.sync = func(*os.File) error { return cause }
			}
			if step == "publish-sync" {
				cfg.files.sync = func(f *os.File) error {
					if f.Name() == o.release {
						return cause
					}
					return f.Sync()
				}
			}
			cfg.files.rename = func(fd int, from, to string) error {
				if step == "rename" || step == "publish" && to == "installer" {
					return cause
				}
				if step == "racing-target" && to == "installer" {
					os.Mkdir(filepath.Join(o.release, "installer"), 0o700)
					os.WriteFile(filepath.Join(o.release, "installer", "foreign"), []byte("FOREIGN"), 0o600)
				}
				return renameNoReplace(fd, from, to)
			}
			err := generateInstaller(cfg, o, io.Discard)
			if err == nil || strings.Contains(err.Error(), "SENTINEL") {
				t.Fatal("failure leaked or succeeded")
			}
			entries, _ := os.ReadDir(o.release)
			for _, e := range entries {
				if strings.HasPrefix(e.Name(), ".installer-") {
					t.Fatal("staging retained")
				}
			}
			_, statErr := os.Stat(filepath.Join(o.release, "installer"))
			if step == "publish-sync" {
				if statErr != nil || !strings.Contains(err.Error(), "written: installer") {
					t.Fatal("published result not reported")
				}
			} else if step != "racing-target" && !os.IsNotExist(statErr) {
				t.Fatal("partial output visible")
			}
		})
	}
}

func TestInstallerShellSyntaxAndProductionSurface(t *testing.T) {
	t.Parallel()
	_, o, inv := installerFixture(t)
	inv.Artifacts[0].Name = "w8ro-darwin-arm64"
	script := renderInstaller(inv, o.root+"/quote'and$dollar")
	for _, shell := range []struct {
		path string
		args []string
	}{{"/bin/sh", []string{"-n"}}, {"/bin/dash", []string{"-n"}}, {"/bin/bash", []string{"--posix", "-n"}}} {
		if _, err := os.Stat(shell.path); os.IsNotExist(err) {
			continue
		}
		c := exec.Command(shell.path, shell.args...)
		c.Stdin = bytes.NewReader(script)
		if output, err := c.CombinedOutput(); err != nil {
			t.Fatalf("syntax: %v %s", err, output)
		}
	}
	for _, forbidden := range []string{"--insecure", "-k ", "CURL_CA_BUNDLE", "BOOTSTRAP_TEST", "command -v", "eval ", "source ", "rm -rf", "@VERSION@"} {
		if bytes.Contains(script, []byte(forbidden)) {
			t.Fatalf("unexpected production surface %q", forbidden)
		}
	}
	if bytes.Count(script, []byte("minimum_macos_major=13")) != 1 || bytes.Count(script, []byte("/usr/bin/curl")) != 2 {
		t.Fatal("unexpected template seam count")
	}
	if lines := bytes.Count(script, []byte("\n")); lines < 80 || lines > 101 {
		t.Fatalf("script lines %d", lines)
	}
}

func TestInstallerTruncatedScriptDoesNotMutate(t *testing.T) {
	t.Parallel()
	f := newInstallerScript(t, "#!/bin/sh\nexit 99\n")
	script := f.script
	invocation := strings.LastIndex(script, "main \"$@\"")
	if invocation < 0 {
		t.Fatal("missing final invocation")
	}
	// A transport can stop at any line or within the final invocation. The
	// function declaration alone must never execute its mutation-capable body.
	cuts := []int{0, invocation, invocation + 1, invocation + len("main") - 1}
	for i, character := range script[:invocation] {
		if character == '\n' {
			cuts = append(cuts, i+1)
		}
	}
	for _, cut := range cuts {
		f.script = script[:cut]
		f.run(t, nil)
		entries, err := os.ReadDir(f.home)
		if err != nil || len(entries) != 0 {
			t.Fatalf("truncation at %d mutated HOME", cut)
		}
		if _, err := os.Stat(f.trace); !os.IsNotExist(err) {
			t.Fatalf("truncation at %d downloaded", cut)
		}
	}
}

func TestInstallerBuildInventoryRejectsMidVerificationMutation(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"replaced-with-file", "replaced-with-symlink", "mode-changed", "in-place-write-preserved-mtime"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			cfg, o, _ := installerFixture(t)
			var beforeStat, afterStat unix.Stat_t
			var statCaptured bool
			cfg.build.verify = func(path string, target buildTarget, _ string, _ string) error {
				if target.name != releaseTargets[0].name {
					return nil
				}
				switch kind {
				case "replaced-with-file":
					replacement := path + ".new"
					data := bytes.Repeat([]byte("X"), len("SENTINEL "+target.name))
					if err := os.WriteFile(replacement, data, 0o755); err != nil {
						return err
					}
					if err := os.Chmod(replacement, 0o755); err != nil {
						return err
					}
					return os.Rename(replacement, path)
				case "replaced-with-symlink":
					other := path + ".other"
					if err := os.Rename(path, other); err != nil {
						return err
					}
					return os.Symlink(other, path)
				case "mode-changed":
					return os.Chmod(path, 0o700)
				case "in-place-write-preserved-mtime":
					if err := unix.Lstat(path, &beforeStat); err != nil {
						return err
					}
					file, err := os.OpenFile(path, os.O_WRONLY, 0)
					if err != nil {
						return err
					}
					payload := bytes.Repeat([]byte("Y"), len("SENTINEL "+target.name))
					_, writeErr := file.WriteAt(payload, 0)
					closeErr := file.Close()
					if writeErr != nil {
						return writeErr
					}
					if closeErr != nil {
						return closeErr
					}
					mtime := time.Unix(beforeStat.Mtim.Sec, beforeStat.Mtim.Nsec)
					if err := os.Chtimes(path, mtime, mtime); err != nil {
						return err
					}
					if err := unix.Lstat(path, &afterStat); err != nil {
						return err
					}
					for deadline := time.Now().Add(250 * time.Millisecond); afterStat.Ctim == beforeStat.Ctim && time.Now().Before(deadline); {
						runtime.Gosched()
						if err := os.Chtimes(path, mtime, mtime); err != nil {
							return err
						}
						if err := unix.Lstat(path, &afterStat); err != nil {
							return err
						}
					}
					statCaptured = true
					return nil
				}
				return nil
			}
			err := generateInstaller(cfg, o, io.Discard)
			if kind == "in-place-write-preserved-mtime" {
				if !statCaptured {
					t.Fatal("in-place mutation hook did not capture stat metadata")
				}
				if beforeStat.Dev != afterStat.Dev || beforeStat.Ino != afterStat.Ino ||
					beforeStat.Size != afterStat.Size || beforeStat.Mode != afterStat.Mode ||
					beforeStat.Nlink != afterStat.Nlink {
					t.Fatalf("in-place mutation altered non-timestamp stat fields: before=%+v after=%+v", beforeStat, afterStat)
				}
				if beforeStat.Mtim != afterStat.Mtim {
					t.Fatalf("in-place mutation did not preserve mtim: before=%+v after=%+v", beforeStat.Mtim, afterStat.Mtim)
				}
				if beforeStat.Ctim == afterStat.Ctim {
					t.Fatalf("in-place mutation did not advance ctim: before=%+v after=%+v", beforeStat.Ctim, afterStat.Ctim)
				}
			}
			assertOperationCode(t, err, "installer_input_invalid")
			if _, statErr := os.Lstat(filepath.Join(o.release, "installer")); !os.IsNotExist(statErr) {
				t.Fatal("mutated input published installer")
			}
		})
	}

	t.Run("sameRegularStat-rejects-ctim-change", func(t *testing.T) {
		t.Parallel()
		base := unix.Stat_t{
			Dev:   1,
			Ino:   2,
			Size:  128,
			Mode:  unix.S_IFREG | 0o755,
			Nlink: 1,
			Mtim:  unix.Timespec{Sec: 1700000000, Nsec: 100},
			Ctim:  unix.Timespec{Sec: 1700000000, Nsec: 100},
		}
		if !sameRegularStat(base, base) {
			t.Fatal("identical stat rejected")
		}
		changed := base
		changed.Ctim.Nsec++
		if sameRegularStat(base, changed) {
			t.Fatal("stat with changed ctim was accepted")
		}
	})

	t.Run("artifactFromOpenFile-rejects-ctim-change", func(t *testing.T) {
		t.Parallel()
		payload := []byte("SENTINEL artifact payload")
		path := filepath.Join(t.TempDir(), "artifact.bin")
		if err := os.WriteFile(path, payload, 0o600); err != nil {
			t.Fatal(err)
		}
		file, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = file.Close() }()

		const address = "https://example.invalid/releases/v1.4.2/w8ro-darwin-arm64"
		got, err := artifactFromOpenFileWithStat(file, address, unix.Fstat)
		if err != nil {
			t.Fatalf("artifactFromOpenFileWithStat(unchanged) failed: %v", err)
		}
		wantSum := sha256.Sum256(payload)
		if got.URL != address || got.Size != int64(len(payload)) || got.SHA256 != wantSum {
			t.Fatalf("artifactFromOpenFileWithStat(unchanged) = %+v, want size=%d sha256=%x", got, len(payload), wantSum)
		}

		calls := 0
		_, err = artifactFromOpenFileWithStat(file, address, func(fd int, st *unix.Stat_t) error {
			calls++
			if statErr := unix.Fstat(fd, st); statErr != nil {
				return statErr
			}
			if calls == 2 {
				st.Ctim.Nsec++
			}
			return nil
		})
		if calls != 2 {
			t.Fatalf("expected 2 fstat calls, got %d", calls)
		}
		assertOperationCode(t, err, "artifact changed during read")
	})

	t.Run("default-open-fd-verifier", func(t *testing.T) {
		t.Parallel()
		cfg, o, _ := installerFixture(t)
		cfg.build.verify = nil
		err := generateInstaller(cfg, o, io.Discard)
		assertOperationCode(t, err, "build_metadata_invalid")
		if _, statErr := os.Lstat(filepath.Join(o.release, "installer")); !os.IsNotExist(statErr) {
			t.Fatal("invalid binary published installer")
		}
	})
}
