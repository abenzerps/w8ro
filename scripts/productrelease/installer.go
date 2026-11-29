package main

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/abenzerps/w8ro/internal/lifecycle"
	"github.com/abenzerps/w8ro/internal/semver"
	"golang.org/x/sys/unix"
)

//go:embed installer.sh.tmpl
var installerTemplate string

type installerOptions struct{ release, root string }
type installerInventory struct {
	Version   string              `json:"version"`
	Commit    string              `json:"source_commit"`
	Root      string              `json:"artifact_root"`
	Artifacts []inventoryArtifact `json:"artifacts"`
	Scripts   []inventoryArtifact `json:"scripts"`
}

func parseInstaller(args []string) (installerOptions, error) {
	var o installerOptions
	f := flag.NewFlagSet("installer", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	f.Var(&onceStringFlag{target: &o.release}, "release-dir", "")
	f.Var(&onceStringFlag{target: &o.root}, "artifact-root", "")
	if err := f.Parse(args); err != nil || f.NArg() != 0 || !canonicalAbsolute(o.release) {
		return o, failure("installer_invalid_arguments", nil)
	}
	root, err := artifactRoot(o.root)
	if err != nil {
		return o, err
	}
	o.root = root
	return o, nil
}

// readInstallerInput admits metadata before reading; no symlink, FIFO or
// unbounded input can reach JSON/checksum parsing.
func readInstallerInput(dir *os.File, name string, mode uint32, limit int64) ([]byte, error) {
	fd, err := unix.Openat(int(dir.Fd()), name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, failure("installer_input_invalid", nil)
	}
	f := os.NewFile(uintptr(fd), name)
	defer func() { _ = f.Close() }()
	var before unix.Stat_t
	if unix.Fstat(fd, &before) != nil || !safeRegular(before, mode) || before.Size < 1 || before.Size > limit {
		return nil, failure("installer_input_invalid", nil)
	}
	info, err := f.Stat()
	if err != nil {
		return nil, failure("installer_input_invalid", nil)
	}
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	var afterStat unix.Stat_t
	after, statErr := f.Stat()
	if err != nil || int64(len(raw)) != before.Size || statErr != nil ||
		unix.Fstat(fd, &afterStat) != nil || !safeRegular(afterStat, mode) ||
		afterStat.Dev != before.Dev || afterStat.Ino != before.Ino ||
		afterStat.Size != before.Size || afterStat.Mode != before.Mode || afterStat.Nlink != 1 ||
		after.Size() != info.Size() || !after.ModTime().Equal(info.ModTime()) {
		return nil, failure("installer_input_invalid", nil)
	}
	return raw, nil
}

func installerBuildInventory(dir *os.File, verify func(string, buildTarget, string, string) error) (releaseInventory, error) {
	var inventory releaseInventory
	raw, err := readInstallerInput(dir, "release-inventory.json", 0o644, 16384)
	if err != nil {
		return inventory, err
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&inventory) != nil || !semver.IsRelease(inventory.Version) || !lowerHex(inventory.Commit, 40) || len(inventory.Artifacts) != 2 {
		return inventory, failure("installer_inventory_invalid", nil)
	}
	canonical, err := json.Marshal(inventory)
	if err != nil || !bytes.Equal(raw, append(canonical, '\n')) {
		return inventory, failure("installer_inventory_invalid", nil)
	}
	sums, err := readInstallerInput(dir, "SHA256SUMS", 0o644, 1024)
	if err != nil {
		return inventory, err
	}
	var expected bytes.Buffer
	for i, target := range releaseTargets {
		want := inventory.Artifacts[i]
		if want.Name != target.name || want.Size < 1 || want.Size > 128<<20 || !lowerHex(want.SHA256, 64) {
			return inventory, failure("installer_inventory_invalid", nil)
		}
		if err := verifyInstallerTarget(dir, target, want, inventory.Version, inventory.Commit, verify); err != nil {
			return inventory, err
		}
		fmt.Fprintf(&expected, "%s  %s\n", want.SHA256, want.Name)
	}
	if !bytes.Equal(sums, expected.Bytes()) {
		return inventory, failure("installer_checksum_invalid", nil)
	}
	return inventory, nil
}

func sameRegularStat(a, b unix.Stat_t) bool {
	return a.Dev == b.Dev &&
		a.Ino == b.Ino &&
		a.Size == b.Size &&
		a.Mode == b.Mode &&
		a.Nlink == b.Nlink &&
		a.Mtim == b.Mtim &&
		a.Ctim == b.Ctim
}

func verifyInstallerTarget(
	dir *os.File,
	target buildTarget,
	want inventoryArtifact,
	version, commit string,
	verify func(string, buildTarget, string, string) error,
) error {
	// Admission is read-only; unlike build finalization it never chmods inputs.
	fd, err := unix.Openat(int(dir.Fd()), target.name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return failure("installer_input_invalid", nil)
	}
	f := os.NewFile(uintptr(fd), target.name)
	defer func() { _ = f.Close() }()
	var before unix.Stat_t
	if unix.Fstat(fd, &before) != nil || !safeRegular(before, 0o755) || before.Size != want.Size {
		return failure("installer_input_invalid", nil)
	}
	got, err := measureBuildArtifactFile(f, target.name)
	var afterMeasure unix.Stat_t
	if unix.Fstat(fd, &afterMeasure) != nil || !safeRegular(afterMeasure, 0o755) || !sameRegularStat(before, afterMeasure) {
		return failure("installer_input_invalid", nil)
	}
	if err != nil || got != want {
		return failure("installer_checksum_invalid", nil)
	}
	if verify == nil {
		if err := verifyInstallerBinaryFile(f, target, version, commit); err != nil {
			return err
		}
	} else {
		path := filepath.Join(dir.Name(), target.name)
		if err := verify(path, target, version, commit); err != nil {
			return err
		}
	}
	var afterVerify, current unix.Stat_t
	if unix.Fstat(fd, &afterVerify) != nil ||
		unix.Fstatat(int(dir.Fd()), target.name, &current, unix.AT_SYMLINK_NOFOLLOW) != nil ||
		!safeRegular(afterVerify, 0o755) ||
		!safeRegular(current, 0o755) ||
		!sameRegularStat(before, afterVerify) ||
		!sameRegularStat(before, current) {
		return failure("installer_input_invalid", nil)
	}
	return nil
}

func shellLiteral(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'" }

func renderInstaller(inventory releaseInventory, root string) []byte {
	replacements := []string{"@VERSION@", shellLiteral(inventory.Version)}
	for i, platform := range []string{"DARWIN", "LINUX"} {
		a := inventory.Artifacts[i]
		replacements = append(replacements, "@"+platform+"_URL@", shellLiteral(artifactURL(root, inventory.Version, a.Name)),
			"@"+platform+"_SHA256@", shellLiteral(a.SHA256), "@"+platform+"_SIZE@", fmt.Sprint(a.Size))
	}
	return []byte(strings.NewReplacer(replacements...).Replace(installerTemplate))
}

func writeInstallerOutput(dir *os.File, name string, data []byte, ops fileOperations) error {
	p, err := prepareFile(dir, data, 0o644, ops)
	if err != nil {
		return err
	}
	defer p.cleanup()
	_, err = p.commit(name)
	return err
}

func generateInstaller(cfg configuration, o installerOptions, output io.Writer) (result error) {
	validated, err := parseInstaller([]string{"--release-dir", o.release, "--artifact-root", o.root})
	if err != nil {
		return err
	}
	o = validated
	dir, err := openDirectory(o.release)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	if !ownedDirectory(dir, 0o700) {
		return failure("installer_release_invalid", nil)
	}
	if err := absent(dir, "installer"); err != nil {
		return err
	}
	inventory, err := installerBuildInventory(dir, cfg.build.verify)
	if err != nil {
		return err
	}
	script := renderInstaller(inventory, o.root)
	staging, err := os.MkdirTemp(o.release, ".installer-")
	if err != nil {
		return failure("installer_prepare_failed", nil)
	}
	defer func() {
		if err := os.RemoveAll(staging); err != nil && result == nil {
			result = failure("installer_cleanup_failed", nil)
		}
	}()
	versionPath := filepath.Join(staging, inventory.Version)
	if err := os.Mkdir(versionPath, 0o700); err != nil {
		return failure("installer_prepare_failed", nil)
	}
	stage, err := openDirectory(staging)
	if err != nil {
		return err
	}
	defer func() { _ = stage.Close() }()
	versionDir, err := openDirectory(versionPath)
	if err != nil {
		return err
	}
	defer func() { _ = versionDir.Close() }()
	if err := versionDir.Chmod(0o755); err != nil {
		return failure("installer_prepare_failed", nil)
	}
	for _, destination := range []*os.File{stage, versionDir} {
		if err := writeInstallerOutput(destination, "install.sh", script, cfg.files); err != nil {
			return err
		}
		readback, err := readInstallerInput(destination, "install.sh", 0o644, 32768)
		if err != nil || !bytes.Equal(readback, script) {
			return failure("installer_verification_failed", nil)
		}
	}
	digest := sha256.Sum256(script)
	sha := hex.EncodeToString(digest[:])
	document := installerInventory{inventory.Version, inventory.Commit, o.root, inventory.Artifacts, []inventoryArtifact{
		{"install.sh", int64(len(script)), sha}, {inventory.Version + "/install.sh", int64(len(script)), sha},
	}}
	raw, err := json.Marshal(document)
	if err != nil {
		return failure("installer_inventory_invalid", nil)
	}
	raw = append(raw, '\n')
	if err := writeInstallerOutput(stage, "installer-inventory.json", raw, cfg.files); err != nil {
		return err
	}
	readback, err := readInstallerInput(stage, "installer-inventory.json", 0o644, 16384)
	if err != nil || !bytes.Equal(raw, readback) {
		return failure("installer_verification_failed", nil)
	}
	if err := stage.Chmod(0o755); err != nil {
		return err
	}
	if err := cfg.files.syncFile(stage); err != nil {
		return failure("installer_sync_failed", nil)
	}
	// Recheck the entire input tuple before the only public commit point.
	final, err := installerBuildInventory(dir, cfg.build.verify)
	if err != nil {
		return err
	}
	if !equalInstallerBuild(inventory, final) {
		return failure("installer_input_changed", nil)
	}
	rename := cfg.files.rename
	if rename == nil {
		rename = renameNoReplace
	}
	if err := rename(int(dir.Fd()), filepath.Base(staging), "installer"); err != nil {
		return failure("installer_publish_failed", nil)
	}
	if err := cfg.files.syncFile(dir); err != nil {
		return &operationError{code: "installer_publish_sync_failed", written: []string{"installer"}}
	}
	if _, err := fmt.Fprintln(output, "installer artifacts generated"); err != nil {
		return failure("installer_output_failed", nil)
	}
	return nil
}

func verifyInstallerBinaryFile(file *os.File, target buildTarget, version, commit string) error {
	if err := verifyBuildBinaryFile(file, target, version, commit); err != nil {
		return err
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return failure("installer_input_invalid", nil)
	}
	if err := lifecycle.CheckPlatform(file, target.goos+"/"+target.goarch); err != nil {
		return failure("installer_input_invalid", nil)
	}
	return nil
}

func equalInstallerBuild(a, b releaseInventory) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return bytes.Equal(x, y)
}
