package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/productchannel"
	"golang.org/x/sys/unix"
)

func TestSignMajorApprovalMatrix(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, version, rc, stable string
		increase                  bool
	}{
		{"zero to one", "v1.0.0", "v0.9.0", "v0.9.0", true},
		{"stable promotion", "v2.0.0", "v2.0.0-rc.3", "v1.9.9", true},
		{"decimal boundary", "v10.0.0", "v9.9.9", "v9.9.9", true},
		{"rc major", "v2.0.0-rc.1", "v1.9.0", "", true},
		{"minor", "v1.2.0", "v1.1.0", "v1.1.0", false},
		{"patch", "v1.2.1", "v1.2.0", "v1.2.0", false},
		{"prerelease", "v1.2.0-rc.2", "v1.2.0-rc.1", "", false},
		{"first final", "v2.0.0", "", "", false},
		{"first prerelease", "v2.0.0-rc.1", "", "", false},
		{"first rc previous stable", "v2.0.0", "", "v1.9.0", true},
		{"previous rc first stable", "v2.0.0", "v1.9.0", "", true},
		{"promotion same major", "v2.0.0", "v2.0.0-rc.3", "v2.0.0", false},
	}
	for _, tc := range cases {
		for _, approve := range []bool{false, true} {
			suffix := "/without flag"
			if approve {
				suffix = "/with flag"
			}
			t.Run(tc.name+suffix, func(t *testing.T) {
				t.Parallel()
				cfg, _, home := testConfiguration(t)
				createTestKey(t, cfg)
				o := testOptions(t, home)
				o.version, o.minimum, o.approveMajor = tc.version, "v0.1.0", approve
				if strings.Contains(o.version, "-") {
					o.channel, o.firstStable = "rc", false
				}
				if tc.rc != "" {
					o.firstRC = false
					o.previousRC = writePrevious(t, cfg, o, "rc", tc.rc, 3, cfg.now(), false)
				}
				if tc.stable != "" {
					o.firstStable = false
					o.previousStable = writePrevious(t, cfg, o, "stable", tc.stable, 8, cfg.now(), false)
				}
				writeSigningInventory(t, o)
				accepted := approve == tc.increase
				if !accepted {
					cfg.home = func() (string, error) { t.Fatal("major rejection accessed the private root"); return "", nil }
					cfg.openTerminal = func() (terminal, error) { t.Fatal("major rejection prompted"); return terminal{}, nil }
					cfg.files.write = func(*os.File, []byte) error { t.Fatal("major rejection wrote a file"); return nil }
					o.backup = true
				}
				var output bytes.Buffer
				err := run(signArgs(o), &output, cfg)
				if accepted {
					if err != nil {
						t.Fatal(err)
					}
					verifyOutput(t, cfg, o.output, "rc", productchannel.Floor{})
					if !strings.Contains(o.version, "-") {
						verifyOutput(t, cfg, o.output, "stable", productchannel.Floor{})
					}
				} else {
					code := "major_increase_approval_unused"
					if tc.increase {
						code = "major_increase_approval_required"
					}
					assertOperationCode(t, err, code)
					entries, err := os.ReadDir(o.output)
					if err != nil || len(entries) != 0 || output.Len() != 0 {
						t.Fatal("major rejection wrote output")
					}
				}
			})
		}
	}
}

func TestSignInstallerInventoryGuards(t *testing.T) {
	t.Parallel()
	cases := []string{
		"match", "normalized input root", "different root", "missing", "missing directory", "invalid json", "unknown", "duplicate",
		"trailing", "noncanonical", "version", "commit", "artifact size", "artifact hash", "artifact name", "script name", "script hash",
		"script size", "different scripts", "missing root script", "missing version script", "modified root script",
		"modified version script", "both scripts tampered identically", "symlink root script", "symlink version script", "mode root script", "hardlink root script",
		"version dir symlink", "version dir mode", "invalid version traversal", "invalid root", "noncanonical root", "mode", "symlink",
		"hardlink", "fifo", "directory symlink", "different release", "relative artifact",
	}
	for _, name := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg, _, home := testConfiguration(t)
			createTestKey(t, cfg)
			o := testOptions(t, home)
			installerDir := filepath.Join(filepath.Dir(o.darwin), "installer")
			inventoryPath := filepath.Join(installerDir, "installer-inventory.json")
			rootScriptPath := filepath.Join(installerDir, "install.sh")
			versionDirPath := filepath.Join(installerDir, o.version)
			versionScriptPath := filepath.Join(versionDirPath, "install.sh")
			raw, err := os.ReadFile(inventoryPath)
			if err != nil {
				t.Fatal(err)
			}
			var inventory installerInventory
			if err := json.Unmarshal(raw, &inventory); err != nil {
				t.Fatal(err)
			}
			code := "signing_installer_inventory_invalid"
			switch name {
			case "match":
			case "normalized input root":
				o.root += "///"
			case "different root":
				o.root = "https://other.example.invalid/releases"
				code = "signing_installer_root_mismatch"
			case "missing":
				err = os.Remove(inventoryPath)
			case "missing directory":
				err = os.RemoveAll(filepath.Dir(inventoryPath))
			case "invalid json":
				raw = []byte("{invalid}")
			case "unknown":
				raw = bytes.Replace(raw, []byte(`"version":`), []byte(`"extra":true,"version":`), 1)
			case "duplicate":
				raw = bytes.Replace(raw, []byte(`"version":`), []byte(`"version":"v1.0.0","version":`), 1)
			case "trailing":
				raw = append(raw, []byte("{}")...)
			case "noncanonical":
				raw = append([]byte(" "), raw...)
			case "version":
				inventory.Version = "v1.0.1"
			case "commit":
				inventory.Commit = "SENTINEL_NOT_A_COMMIT"
			case "artifact size":
				inventory.Artifacts[0].Size++
			case "artifact hash":
				inventory.Artifacts[0].SHA256 = strings.Repeat("0", 64)
			case "artifact name":
				inventory.Artifacts[0].Name = "wrong"
			case "script name":
				inventory.Scripts[1].Name = "wrong/install.sh"
			case "script hash":
				inventory.Scripts[0].SHA256 = "invalid"
			case "script size":
				inventory.Scripts[0].Size = 0
			case "different scripts":
				inventory.Scripts[1].SHA256 = strings.Repeat("c", 64)
			case "missing root script":
				err = os.Remove(rootScriptPath)
			case "missing version script":
				err = os.Remove(versionScriptPath)
			case "modified root script":
				err = os.WriteFile(rootScriptPath, []byte("#!/bin/sh\n# TAMPERED ROOT\n"), 0o644)
			case "modified version script":
				err = os.WriteFile(versionScriptPath, []byte("#!/bin/sh\n# TAMPERED VER\n"), 0o644)
			case "both scripts tampered identically":
				tampered := []byte("#!/bin/sh\n# TAMPERED BOTH\n")
				err = os.WriteFile(rootScriptPath, tampered, 0o644)
				if err == nil {
					err = os.WriteFile(versionScriptPath, tampered, 0o644)
				}
			case "symlink root script":
				err = os.Rename(rootScriptPath, rootScriptPath+".original")
				if err == nil {
					err = os.Symlink(rootScriptPath+".original", rootScriptPath)
				}
			case "symlink version script":
				err = os.Rename(versionScriptPath, versionScriptPath+".original")
				if err == nil {
					err = os.Symlink(versionScriptPath+".original", versionScriptPath)
				}
			case "mode root script":
				err = os.Chmod(rootScriptPath, 0o600)
			case "hardlink root script":
				err = os.Link(rootScriptPath, rootScriptPath+".link")
			case "version dir symlink":
				err = os.Rename(versionDirPath, versionDirPath+".original")
				if err == nil {
					err = os.Symlink(versionDirPath+".original", versionDirPath)
				}
			case "version dir mode":
				err = os.Chmod(versionDirPath, 0o700)
			case "invalid version traversal":
				o.version = "../escape"
				err = signingInstallerInventory(o, o.root, productchannel.Artifact{}, productchannel.Artifact{})
				assertOperationCode(t, err, "signing_installer_inventory_invalid")
				return
			case "invalid root":
				inventory.Root = "http://example.invalid/releases"
			case "noncanonical root":
				inventory.Root += "/"
			case "mode":
				err = os.Chmod(inventoryPath, 0o600)
			case "symlink":
				err = os.Rename(inventoryPath, inventoryPath+".original")
				if err == nil {
					err = os.Symlink(inventoryPath+".original", inventoryPath)
				}
			case "hardlink":
				err = os.Link(inventoryPath, inventoryPath+".link")
			case "fifo":
				err = os.Remove(inventoryPath)
				if err == nil {
					err = unix.Mkfifo(inventoryPath, 0o644)
				}
			case "directory symlink":
				err = os.Rename(filepath.Dir(inventoryPath), filepath.Dir(inventoryPath)+".original")
				if err == nil {
					err = os.Symlink(filepath.Dir(inventoryPath)+".original", filepath.Dir(inventoryPath))
				}
			case "different release":
				o.linux = filepath.Join(o.output, "linux")
				err = os.WriteFile(o.linux, []byte("LINUX SENTINEL ARTIFACT"), 0o600)
				code = "signing_release_directory_invalid"
			case "relative artifact":
				// The direct guard must reject a relative spelling, regardless of cwd.
				o.darwin = "relative"
				err = signingInstallerInventory(o, o.root, productchannel.Artifact{}, productchannel.Artifact{})
				assertOperationCode(t, err, "signing_release_directory_invalid")
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			switch name {
			case "invalid json", "unknown", "duplicate", "trailing", "noncanonical":
				err = os.WriteFile(inventoryPath, raw, 0o644)
			case "version", "commit", "artifact size", "artifact hash", "artifact name", "script name", "script hash", "script size", "different scripts", "invalid root", "noncanonical root":
				raw, err = json.Marshal(inventory)
				if err == nil {
					err = os.WriteFile(inventoryPath, append(raw, '\n'), 0o644)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			accepted := name == "match" || name == "normalized input root"
			if !accepted {
				cfg.home = func() (string, error) { t.Fatal("inventory rejection accessed private root"); return "", nil }
				cfg.openTerminal = func() (terminal, error) { t.Fatal("inventory rejection prompted"); return terminal{}, nil }
				cfg.files.write = func(*os.File, []byte) error { t.Fatal("inventory rejection wrote"); return nil }
				o.backup = true
			}
			var output bytes.Buffer
			err = run(signArgs(o), &output, cfg)
			if accepted {
				if err != nil {
					t.Fatal(err)
				}
				verifyOutput(t, cfg, o.output, "stable", productchannel.Floor{})
			} else {
				assertOperationCode(t, err, code)
				entries, err := os.ReadDir(o.output)
				if name == "different release" {
					if len(entries) != 1 {
						t.Fatal("output changed")
					}
				} else if len(entries) != 0 {
					t.Fatal("inventory rejection wrote output")
				}
				if err != nil || output.Len() != 0 {
					t.Fatal("inventory rejection emitted output")
				}
			}
		})
	}
}

func FuzzSigningInstallerInventory(f *testing.F) {
	inventory := installerInventory{Version: "v1.0.0", Commit: strings.Repeat("a", 40), Root: "https://w8ro.com/releases"}
	for i, content := range []string{"DARWIN SENTINEL ARTIFACT", "LINUX SENTINEL ARTIFACT"} {
		hash := sha256.Sum256([]byte(content))
		inventory.Artifacts = append(inventory.Artifacts, inventoryArtifact{releaseTargets[i].name, int64(len(content)), fmt.Sprintf("%x", hash)})
	}
	scriptSum := fmt.Sprintf("%x", sha256.Sum256(sentinelInstallerScript))
	scriptSize := int64(len(sentinelInstallerScript))
	inventory.Scripts = []inventoryArtifact{{"install.sh", scriptSize, scriptSum}, {"v1.0.0/install.sh", scriptSize, scriptSum}}
	raw, err := json.Marshal(inventory)
	if err != nil {
		f.Fatal(err)
	}
	for _, seed := range [][]byte{append(raw, '\n'), {}, []byte("{}"), []byte(`{"artifact_root":"SENTINEL","artifact_root":"duplicate"}`), bytes.Repeat([]byte("x"), 16385)} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		_, _, home := testConfiguration(t)
		o := testOptions(t, home)
		if err := os.WriteFile(filepath.Join(home, "installer", "installer-inventory.json"), raw, 0o644); err != nil {
			t.Fatal(err)
		}
		darwin, err := artifactFromFile(o.darwin, "")
		if err != nil {
			t.Fatal(err)
		}
		linux, err := artifactFromFile(o.linux, "")
		if err != nil {
			t.Fatal(err)
		}
		before := rootTree(t, home)
		err = signingInstallerInventory(o, o.root, darwin, linux)
		if err != nil {
			var failure *operationError
			if !errors.As(err, &failure) || (failure.code != "signing_installer_inventory_invalid" && failure.code != "signing_installer_root_mismatch") {
				t.Fatal("parser returned an unbounded error")
			}
		}
		if !reflect.DeepEqual(before, rootTree(t, home)) {
			t.Fatal("inventory parser mutated the release")
		}
	})
}
