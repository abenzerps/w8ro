package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

type inventoryArtifact struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}
type releaseInventory struct {
	Version   string              `json:"version"`
	Commit    string              `json:"source_commit"`
	Artifacts []inventoryArtifact `json:"artifacts"`
}

func admitBuildFile(path string, mode uint32, public bool) error {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return failure("build_artifact_invalid", nil)
	}
	file := os.NewFile(uintptr(fd), path)
	defer func() { _ = file.Close() }()
	var stat unix.Stat_t
	if unix.Fstat(fd, &stat) != nil {
		return failure("build_artifact_invalid", nil)
	}
	if mode == 0 {
		mode = uint32(stat.Mode) & 0o7777
		if mode != 0o700 && mode != 0o755 {
			return failure("build_artifact_invalid", nil)
		}
	}
	if !safeRegular(stat, mode) || stat.Size <= 0 || stat.Size > 128<<20 {
		return failure("build_artifact_invalid", nil)
	}
	if !public {
		if err := file.Chmod(0o700); err != nil {
			return failure("build_artifact_invalid", nil)
		}
	}
	if public {
		if err := file.Chmod(0o755); err != nil {
			return failure("build_artifact_invalid", nil)
		}
		if err := file.Sync(); err != nil {
			return failure("build_artifact_invalid", nil)
		}
	}
	return nil
}
func measureBuildArtifact(path string) (inventoryArtifact, error) {
	a, err := artifactFromFile(path, "")
	if err != nil {
		return inventoryArtifact{}, failure("build_artifact_read_failed", nil)
	}
	return inventoryArtifact{Name: filepath.Base(path), Size: a.Size, SHA256: hex.EncodeToString(a.SHA256[:])}, nil
}

func measureBuildArtifactFile(file *os.File, name string) (inventoryArtifact, error) {
	a, err := artifactFromOpenFile(file, "")
	if err != nil {
		return inventoryArtifact{}, failure("build_artifact_read_failed", nil)
	}
	return inventoryArtifact{Name: name, Size: a.Size, SHA256: hex.EncodeToString(a.SHA256[:])}, nil
}
func writeBuildInventory(staging, version, commit string, ops fileOperations) error {
	inventory := releaseInventory{Version: version, Commit: commit, Artifacts: []inventoryArtifact{}}
	var sums bytes.Buffer
	for _, target := range releaseTargets {
		a, err := measureBuildArtifact(filepath.Join(staging, target.name))
		if err != nil {
			return err
		}
		inventory.Artifacts = append(inventory.Artifacts, a)
		fmt.Fprintf(&sums, "%s  %s\n", a.SHA256, a.Name)
	}
	raw, err := json.Marshal(inventory)
	if err != nil {
		return failure("build_inventory_failed", nil)
	}
	dir, err := openDirectory(staging)
	if err != nil {
		return failure("build_inventory_failed", nil)
	}
	defer func() { _ = dir.Close() }()
	for _, item := range []struct {
		name string
		data []byte
	}{{"SHA256SUMS", sums.Bytes()}, {"release-inventory.json", append(raw, '\n')}} {
		prepared, err := prepareFile(dir, item.data, 0o644, ops)
		if err != nil {
			return failure("build_inventory_failed", nil)
		}
		_, err = prepared.commit(item.name)
		prepared.cleanup()
		if err != nil {
			return failure("build_inventory_failed", nil)
		}
	}
	return verifyBuildInventory(staging, inventory)
}
func verifyBuildInventory(root string, inventory releaseInventory) error {
	sums, err := os.ReadFile(filepath.Join(root, "SHA256SUMS"))
	if err != nil {
		return failure("build_checksum_invalid", nil)
	}
	raw, err := os.ReadFile(filepath.Join(root, "release-inventory.json"))
	if err != nil {
		return failure("build_inventory_failed", nil)
	}
	canonical, err := json.Marshal(inventory)
	if err != nil || !bytes.Equal(raw, append(canonical, '\n')) {
		return failure("build_inventory_failed", nil)
	}
	var expected bytes.Buffer
	for _, want := range inventory.Artifacts {
		got, err := measureBuildArtifact(filepath.Join(root, want.Name))
		if err != nil || got != want {
			return failure("build_checksum_invalid", nil)
		}
		fmt.Fprintf(&expected, "%s  %s\n", got.SHA256, got.Name)
	}
	if !bytes.Equal(sums, expected.Bytes()) {
		return failure("build_checksum_invalid", nil)
	}
	return nil
}
