package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/abenzerps/w8ro/internal/semver"
	"github.com/abenzerps/w8ro/internal/taskboundary"
)

const (
	maxCommandBytes  = 1 << 20
	maxCommandOutput = maxCommandBytes + 1
	maxEvidenceBytes = 64 << 10

	codeOK                     = "ok"
	codeInvalidArguments       = "binder_invalid_arguments"
	codeSourceInvalid          = "binder_source_invalid"
	codeArtifactInvalid        = "binder_artifact_invalid"
	codeArtifactReadFailed     = "binder_artifact_read_failed"
	codeGeneratedSourceFailed  = "binder_generated_source_failed"
	codeToolchainCompileFailed = "binder_toolchain_compile_failed"
	codeWorktreeDirty          = "binder_worktree_dirty"
	// codeCompileFailed is limited to workspace/build-envelope preparation
	// and integrity failures, not rejection-overlay or toolchain failures.
	codeCompileFailed  = "binder_compile_failed"
	codeLeakDetected   = "binder_leak_detected"
	codeCleanupFailed  = "binder_cleanup_failed"
	codeOutputFailed   = "binder_output_failed"
	codeEvidenceFailed = "binder_evidence_failed"
	codeInternalFailed = "binder_internal_failed"
)

type binderConfig struct {
	profilesDir    string
	repositoryRoot string
	privateRoot    string
	outputPath     string
	productVersion string
	targetGOOS     string
	targetGOARCH   string
	targetGOARM64  string
	entropy        io.Reader
	commands       commandRunner
	executablePath func() (string, error)
	// generateSource is an optional test-only failure seam; nil uses production source generation.
	generateSource func(*profileArtifact) ([]byte, error)

	afterArtifact func(artifactPath string) error
	// afterPublishTemp is a test-only seam; production leaves it nil.
	afterPublishTemp func(publishTemp string)
}

type compileEvidence struct {
	OK   bool   `json:"ok"`
	Code string `json:"code"`
}

type cleanupEvidence struct {
	RawArtifactsRemoved bool `json:"raw_artifacts_removed"`
	PrivateRootRemoved  bool `json:"private_root_removed"`
}

// binderEvidence v2 projects tool identity, public spec metadata and measured
// results only. No profile values or profile-bearing digest is permitted.
type binderEvidence struct {
	BinderSHA256 string          `json:"binder_sha256"`
	Profiles     string          `json:"profiles"`
	Compile      compileEvidence `json:"compile"`
	LeakCount    *int            `json:"leak_count"`
	Cleanup      cleanupEvidence `json:"cleanup"`
}

func emptyEvidence(code string) binderEvidence {
	return binderEvidence{Compile: compileEvidence{Code: code}}
}

type commandRunner interface {
	Run(dir string, env []string, name string, args []string, maximum int) ([]byte, error)
}

type osCommandRunner struct{}

func (osCommandRunner) Run(
	dir string,
	env []string,
	name string,
	args []string,
	maximum int,
) ([]byte, error) {
	if maximum <= 0 || maximum > maxCommandOutput {
		return nil, errors.New(codeInternalFailed)
	}
	command := exec.Command(name, args...)
	command.Dir = dir
	command.Env = env
	var output limitedBuffer
	output.maximum = maximum
	command.Stdout = &output
	command.Stderr = io.Discard
	err := command.Run()
	if output.exceeded {
		clear(output.bytes)
		return nil, errors.New(codeSourceInvalid)
	}
	if err != nil {
		clear(output.bytes)
		return nil, errors.New(codeCompileFailed)
	}
	return output.bytes, nil
}

type limitedBuffer struct {
	bytes    []byte
	maximum  int
	exceeded bool
}

func (buffer *limitedBuffer) Write(value []byte) (int, error) {
	if buffer.exceeded {
		return len(value), nil
	}
	remaining := buffer.maximum - len(buffer.bytes)
	if remaining <= 0 {
		buffer.exceeded = true
		return len(value), nil
	}
	if len(value) > remaining {
		buffer.bytes = append(buffer.bytes, value[:remaining]...)
		buffer.exceeded = true
		return len(value), nil
	}
	buffer.bytes = append(buffer.bytes, value...)
	return len(value), nil
}

func executeBinder(config binderConfig) (result binderEvidence, success bool) {
	result = emptyEvidence(codeInternalFailed)
	if validateConfig(config) != nil {
		result.Compile.Code = codeInvalidArguments
		return result, false
	}
	binderHash, err := hashExecutable(config.executablePath)
	if err != nil {
		result.Compile.Code = codeInternalFailed
		return result, false
	}
	result.BinderSHA256 = binderHash

	profilesDir, repositoryRoot, privateRoot, outputPath, err := canonicalPaths(config)
	if err != nil {
		result.Compile.Code = codeInvalidArguments
		return result, false
	}
	config.profilesDir = profilesDir
	config.repositoryRoot = repositoryRoot
	config.privateRoot = privateRoot
	config.outputPath = outputPath

	values, err := loadBinderValues(config)
	if err != nil {
		result.Compile.Code = codeSourceInvalid
		return result, false
	}
	defer disposeProfiles(values)
	result.Profiles = profileIdentities()

	workspace, err := taskboundary.OpenExact(config.privateRoot)
	if err != nil {
		result.Compile.Code = codeInvalidArguments
		return result, false
	}
	cleanupWorkspace := func() (bool, bool) {
		facts, _ := workspace.Cleanup()
		return facts.CleanupVerified, facts.CleanupVerified && absentExact(config.privateRoot)
	}
	cleanupNeeded := true
	defer func() {
		if cleanupNeeded {
			rawRemoved, rootRemoved := cleanupWorkspace()
			result.Cleanup.RawArtifactsRemoved = rawRemoved
			result.Cleanup.PrivateRootRemoved = rootRemoved
			if !rawRemoved || !rootRemoved {
				result.Compile.OK = false
				result.Compile.Code = codeCleanupFailed
				success = false
			}
		}
	}()

	artifact, err := newEncodedArtifact(values, config.entropy)
	if err != nil {
		result.Compile.Code = codeArtifactInvalid
		return result, false
	}
	defer artifact.dispose()

	artifactNode, err := workspace.File(workspace.Root(), "profiles.profile", nil)
	if err != nil {
		result.Compile.Code = codeArtifactInvalid
		return result, false
	}
	artifactPath := artifactNode.Path()
	artifactBytes, err := artifact.marshal()
	if err != nil {
		result.Compile.Code = codeArtifactInvalid
		return result, false
	}
	defer clear(artifactBytes)
	if writePrivateFile(artifactPath, artifactBytes, 0o600) != nil {
		result.Compile.Code = codeArtifactInvalid
		return result, false
	}

	if config.afterArtifact != nil {
		if config.afterArtifact(artifactPath) != nil {
			result.Compile.Code = codeArtifactInvalid
			return result, false
		}
	}

	readArtifact, artifactReadErr := readArtifactFile(artifactPath)
	if readArtifact != nil {
		defer readArtifact.dispose()
	}
	rejectionCode := ""
	replacementNode, err := workspace.File(workspace.Root(), "provider_profiles_bound.go", nil)
	if err != nil {
		result.Compile.Code = codeArtifactInvalid
		return result, false
	}
	replacement := replacementNode.Path()
	if artifactReadErr != nil {
		rejectionCode = codeArtifactReadFailed
		if writeRejectionOverlay(replacement) != nil {
			result.Compile.Code = codeArtifactInvalid
			return result, false
		}
	} else {
		generateSource := generateBoundProfileSource
		if config.generateSource != nil {
			generateSource = config.generateSource
		}
		generated, generateErr := generateSource(readArtifact)
		if generateErr != nil {
			rejectionCode = codeGeneratedSourceFailed
			if writeRejectionOverlay(replacement) != nil {
				result.Compile.Code = codeArtifactInvalid
				return result, false
			}
		} else {
			defer clear(generated)
			if writePrivateFile(replacement, generated, 0o600) != nil {
				result.Compile.Code = codeArtifactInvalid
				return result, false
			}
		}
	}

	overlayNode, err := workspace.File(workspace.Root(), "overlay.json", nil)
	if err != nil {
		result.Compile.Code = codeArtifactInvalid
		return result, false
	}
	overlayPath := overlayNode.Path()
	if writeOverlay(config.repositoryRoot, replacement, overlayPath) != nil {
		result.Compile.Code = codeArtifactInvalid
		return result, false
	}
	stagedNode, err := workspace.File(workspace.Root(), "w8ro.bound", nil)
	if err != nil {
		result.Compile.Code = codeCompileFailed
		return result, false
	}
	stagedBinary := stagedNode.Path()
	if compileErr := compileBoundBinary(config, workspace, overlayPath, stagedBinary); compileErr != nil {
		result.Compile.Code = safeCompileCode(compileErr)
		if rejectionCode != "" {
			result.Compile.Code = rejectionCode
		}
		return result, false
	}
	if rejectionCode != "" {
		result.Compile.Code = rejectionCode
		return result, false
	}
	result.Compile.OK = true
	result.Compile.Code = codeOK

	evidenceCandidate, err := json.Marshal(result)
	if err != nil || len(evidenceCandidate) > maxEvidenceBytes {
		clear(evidenceCandidate)
		result.Compile.OK = false
		result.Compile.Code = codeEvidenceFailed
		return result, false
	}
	defer clear(evidenceCandidate)
	scanPaths := []string{
		artifactPath,
		replacement,
		overlayPath,
		stagedBinary,
	}
	leakCount, err := countLiteralLeaks(profileLiterals(values), scanPaths, evidenceCandidate)
	if err != nil {
		result.Compile.OK = false
		result.Compile.Code = codeLeakDetected
		return result, false
	}
	if leakCount != 0 {
		result.LeakCount = establishedInt(leakCount)
		result.Compile.OK = false
		result.Compile.Code = codeLeakDetected
		return result, false
	}

	publishTemp, err := copyToPrivateOutputTemp(stagedBinary, config.outputPath)
	if err != nil {
		result.Compile.OK = false
		result.Compile.Code = codeOutputFailed
		return result, false
	}
	publish := false
	defer func() {
		if !publish {
			_ = removeExactRegularFile(publishTemp)
		}
	}()
	if config.afterPublishTemp != nil {
		config.afterPublishTemp(publishTemp)
	}
	leakCount, err = countLiteralLeaks(profileLiterals(values), []string{publishTemp}, evidenceCandidate)
	if err != nil {
		result.Compile.OK = false
		result.Compile.Code = codeLeakDetected
		return result, false
	}
	result.LeakCount = establishedInt(leakCount)
	if leakCount != 0 {
		result.Compile.OK = false
		result.Compile.Code = codeLeakDetected
		return result, false
	}
	rawRemoved, rootRemoved := cleanupWorkspace()
	cleanupNeeded = false
	result.Cleanup.RawArtifactsRemoved = rawRemoved
	result.Cleanup.PrivateRootRemoved = rootRemoved
	if !rawRemoved || !rootRemoved {
		result.Compile.OK = false
		result.Compile.Code = codeCleanupFailed
		return result, false
	}
	if os.Rename(publishTemp, config.outputPath) != nil {
		result.Compile.OK = false
		result.Compile.Code = codeOutputFailed
		return result, false
	}
	publish = true
	if syncDirectory(filepath.Dir(config.outputPath)) != nil {
		result.Compile.OK = false
		result.Compile.Code = codeOutputFailed
		_ = removeExactRegularFile(config.outputPath)
		_ = syncDirectory(filepath.Dir(config.outputPath))
		return result, false
	}
	return result, true
}

func establishedInt(value int) *int {
	return &value
}

func safeCompileCode(err error) string {
	if err != nil {
		switch err.Error() {
		case codeToolchainCompileFailed:
			return codeToolchainCompileFailed
		case codeWorktreeDirty:
			return codeWorktreeDirty
		}
	}
	return codeCompileFailed
}

func validateConfig(config binderConfig) error {
	if config.profilesDir == "" || config.entropy == nil || config.commands == nil ||
		config.executablePath == nil || !validReleaseVersion(config.productVersion) ||
		!validBuildTarget(config.targetGOOS) ||
		!validBuildTarget(config.targetGOARCH) || !validGOARM64(config.targetGOARM64) {
		return errors.New(codeInvalidArguments)
	}
	return nil
}

// validReleaseVersion enforces the accepted product version grammar: an exact
// v-prefixed SemVer 2.0.0 version without build metadata. The development
// version is reserved for builds that carry no release version.
func validReleaseVersion(value string) bool {
	return semver.IsRelease(value)
}

func validBuildTarget(value string) bool {
	if value == "" {
		return false
	}
	for index := 0; index < len(value); index++ {
		character := value[index]
		if (character < 'a' || character > 'z') && (character < '0' || character > '9') {
			return false
		}
	}
	return true
}

func validGOARM64(value string) bool {
	for index := 0; index < len(value); index++ {
		character := value[index]
		if (character < 'a' || character > 'z') &&
			(character < '0' || character > '9') && character != '.' {
			return false
		}
	}
	return true
}

func canonicalPaths(config binderConfig) (string, string, string, string, error) {
	profilesDir, err := profileDirectoryPath(config.profilesDir)
	if err != nil {
		return "", "", "", "", err
	}
	repositoryRoot, err := existingAbsoluteDirectory(config.repositoryRoot)
	if err != nil {
		return "", "", "", "", err
	}
	privateRoot, err := canonicalNewPath(config.privateRoot)
	if err != nil {
		return "", "", "", "", err
	}
	outputPath, err := canonicalNewPath(config.outputPath)
	if err != nil {
		return "", "", "", "", err
	}
	if !separateProfilePaths(profilesDir, repositoryRoot, privateRoot, outputPath) {
		return "", "", "", "", errors.New(codeInvalidArguments)
	}
	if pathWithin(privateRoot, profilesDir) || pathWithin(privateRoot, repositoryRoot) ||
		pathWithin(outputPath, privateRoot) || pathWithin(outputPath, profilesDir) ||
		pathWithin(outputPath, repositoryRoot) {
		return "", "", "", "", errors.New(codeInvalidArguments)
	}
	if _, err := os.Lstat(privateRoot); !errors.Is(err, os.ErrNotExist) {
		return "", "", "", "", errors.New(codeInvalidArguments)
	}
	if _, err := os.Lstat(outputPath); !errors.Is(err, os.ErrNotExist) {
		return "", "", "", "", errors.New(codeInvalidArguments)
	}
	if validatePrivateParent(filepath.Dir(privateRoot)) != nil ||
		validatePrivateParent(filepath.Dir(outputPath)) != nil {
		return "", "", "", "", errors.New(codeInvalidArguments)
	}
	return profilesDir, repositoryRoot, privateRoot, outputPath, nil
}

func cleanAbsolute(value string) (string, error) {
	if value == "" || !filepath.IsAbs(value) {
		return "", errors.New(codeInvalidArguments)
	}
	cleaned := filepath.Clean(value)
	if cleaned == string(filepath.Separator) || cleaned == "." {
		return "", errors.New(codeInvalidArguments)
	}
	return cleaned, nil
}

func existingAbsoluteDirectory(value string) (string, error) {
	cleaned, err := cleanAbsolute(value)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(cleaned)
	if err != nil {
		return "", errors.New(codeInvalidArguments)
	}
	info, err := os.Lstat(resolved)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", errors.New(codeInvalidArguments)
	}
	return resolved, nil
}

func canonicalNewPath(value string) (string, error) {
	cleaned, err := cleanAbsolute(value)
	if err != nil {
		return "", err
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(cleaned))
	if err != nil {
		return "", errors.New(codeInvalidArguments)
	}
	return filepath.Join(parent, filepath.Base(cleaned)), nil
}

func validatePrivateParent(path string) error {
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 ||
		info.Mode().Perm()&0o077 != 0 {
		return errors.New(codeInvalidArguments)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != uint32(os.Geteuid()) { //nolint:gosec // Effective UID has the native unsigned representation.
		return errors.New(codeInvalidArguments)
	}
	return nil
}

func pathWithin(path, parent string) bool {
	relative, err := filepath.Rel(parent, path)
	return err == nil && relative != ".." &&
		relative != "." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

func hashExecutable(resolve func() (string, error)) (string, error) {
	path, err := resolve()
	if err != nil {
		return "", err
	}
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// openAllocatedRegularForWrite opens an already allocated, sealed manifest node
// without following symlinks and validates type, link count, ownership, and
// exact permission bits on the descriptor before truncating it.
func openAllocatedRegularForWrite(path string, expectedMode os.FileMode) (*os.File, error) {
	if expectedMode&^os.ModePerm != 0 {
		return nil, errors.New(codeInternalFailed)
	}
	fd, err := unix.Open(path, unix.O_WRONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		_ = unix.Close(fd)
		return nil, err
	}
	if uint32(stat.Mode)&unix.S_IFMT != unix.S_IFREG ||
		stat.Nlink != 1 ||
		stat.Uid != uint32(os.Geteuid()) || //nolint:gosec // Effective UID has the native unsigned representation.
		uint32(stat.Mode)&0o7777 != uint32(expectedMode) {
		_ = unix.Close(fd)
		return nil, errors.New(codeInternalFailed)
	}
	if err := unix.Ftruncate(fd, 0); err != nil {
		_ = unix.Close(fd)
		return nil, err
	}
	return os.NewFile(uintptr(fd), path), nil
}

// writePrivateFile writes into an already allocated, sealed manifest node. It
// does not create the target: allocation-before-use is owned by the boundary
// manifest, and removal on failure is owned by its cleanup.
func writePrivateFile(path string, value []byte, mode os.FileMode) error {
	file, err := openAllocatedRegularForWrite(path, mode)
	if err != nil {
		return err
	}
	closed := false
	defer func() {
		if !closed {
			_ = file.Close()
		}
	}()
	if _, err := file.Write(value); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	closed = true
	return file.Close()
}

func writeOverlay(repositoryRoot, replacement, overlayPath string) error {
	tracked := filepath.Join(repositoryRoot, "cmd", "w8ro", "provider_profiles_unbound.go")
	info, err := os.Lstat(tracked)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New(codeArtifactInvalid)
	}
	payload, err := json.Marshal(struct {
		Replace map[string]string `json:"Replace"`
	}{Replace: map[string]string{tracked: replacement}})
	if err != nil {
		return err
	}
	defer clear(payload)
	return writePrivateFile(overlayPath, payload, 0o600)
}

// compileBoundBinary runs the bound build. The Go toolchain writes an unbounded
// tree into its cache and temporary directory, so those two surfaces are exact
// opaque allocation units: their roots are sealed manifest nodes and their
// descendants are cleared by the bounded two-phase unit cleanup. The build
// output lands inside the temporary unit and is then copied into the sealed
// w8ro.bound node, so no manifest-owned node is ever replaced by the toolchain.
func compileBoundBinary(
	config binderConfig,
	workspace *taskboundary.Boundary,
	overlayPath string,
	outputPath string,
) error {
	cacheUnit, err := workspace.OpaqueUnit(workspace.Root(), "gocache")
	if err != nil {
		return errors.New(codeCompileFailed)
	}
	tempUnit, err := workspace.OpaqueUnit(workspace.Root(), "gotmp")
	if err != nil {
		return errors.New(codeCompileFailed)
	}
	cachePath := cacheUnit.Path()
	tempPath := tempUnit.Path()
	buildPath := filepath.Join(tempPath, "w8ro.build")
	sourceCommit, err := verifiedRepositoryCommit(config)
	if err != nil {
		return err
	}
	sourceDateEpoch, err := repositorySourceDateEpoch(config, sourceCommit)
	if err != nil {
		return errors.New(codeCompileFailed)
	}
	definitionPath := filepath.Join(config.repositoryRoot, "scripts", "build-artifact")
	definitionInfo, err := os.Lstat(definitionPath)
	if err != nil || !definitionInfo.Mode().IsRegular() || definitionInfo.Mode()&os.ModeSymlink != 0 {
		return errors.New(codeCompileFailed)
	}
	args := []string{
		definitionPath,
		"--repository-root", config.repositoryRoot,
		"--output", buildPath,
		"--source-commit", sourceCommit,
		"--version", config.productVersion,
		"--source-date-epoch", sourceDateEpoch,
		"--goos", config.targetGOOS,
		"--goarch", config.targetGOARCH,
		"--goarm64", config.targetGOARM64,
		"--gocache", cachePath,
		"--gotmpdir", tempPath,
		"--overlay", overlayPath,
	}
	args, err = artifactBuildArguments(config, args)
	if err != nil {
		return errors.New(codeInvalidArguments)
	}
	output, err := config.commands.Run(
		config.repositoryRoot,
		buildDefinitionEnvironment(),
		"/bin/sh",
		args,
		64<<10,
	)
	clear(output)
	if err != nil {
		return errors.New(codeToolchainCompileFailed)
	}
	info, err := os.Lstat(buildPath)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New(codeCompileFailed)
	}
	if info.Mode().Perm()&0o111 == 0 {
		return errors.New(codeCompileFailed)
	}
	if fillAllocatedFile(outputPath, buildPath) != nil {
		return errors.New(codeCompileFailed)
	}
	return nil
}

// fillAllocatedFile copies the built bytes into an already allocated, sealed
// manifest node. It never creates the target, so a missing node fails closed
// instead of silently adopting a path.
func fillAllocatedFile(target, source string) error {
	srcFD, err := unix.Open(source, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	var srcStat unix.Stat_t
	if err := unix.Fstat(srcFD, &srcStat); err != nil {
		_ = unix.Close(srcFD)
		return err
	}
	if uint32(srcStat.Mode)&unix.S_IFMT != unix.S_IFREG ||
		srcStat.Nlink != 1 ||
		srcStat.Uid != uint32(os.Geteuid()) || //nolint:gosec // Effective UID has the native unsigned representation.
		uint32(srcStat.Mode)&0o111 == 0 {
		_ = unix.Close(srcFD)
		return errors.New(codeCompileFailed)
	}
	src := os.NewFile(uintptr(srcFD), source)
	defer func() { _ = src.Close() }()

	dst, err := openAllocatedRegularForWrite(target, 0o600)
	if err != nil {
		return err
	}
	closed := false
	defer func() {
		if !closed {
			_ = dst.Close()
		}
	}()
	if _, err := io.Copy(dst, src); err != nil {
		return err
	}
	if err := dst.Sync(); err != nil {
		return err
	}
	closed = true
	return dst.Close()
}

func absentExact(path string) bool {
	_, err := os.Lstat(path)
	return errors.Is(err, os.ErrNotExist)
}

// verifiedRepositoryCommit binds the candidate build to the exact
// repository source commit. The HEAD -> tracked status -> repository-owned
// untracked inventory -> HEAD bracket closes the window between confirming a
// clean worktree and trusting which commit that clean state belonged to. Only
// the tracked root .gitignore defines untracked exclusions; ambient global Git
// configuration and .git/info/exclude are intentionally not consulted.
func verifiedRepositoryCommit(config binderConfig) (string, error) {
	gitEnv := safeGitEnvironment()
	first, err := config.commands.Run(
		config.repositoryRoot, gitEnv, "git",
		[]string{"rev-parse", "--verify", "HEAD^{commit}"}, 128,
	)
	if err != nil {
		return "", errors.New(codeCompileFailed)
	}
	firstCommit := strings.TrimSpace(string(first))
	clear(first)

	status, err := config.commands.Run(
		config.repositoryRoot, gitEnv, "git",
		[]string{"status", "--porcelain=v1", "--untracked-files=no"}, maxCommandBytes,
	)
	if err != nil {
		return "", errors.New(codeCompileFailed)
	}
	dirty := len(strings.TrimSpace(string(status))) != 0
	clear(status)
	if dirty {
		return "", errors.New(codeWorktreeDirty)
	}

	untracked, err := config.commands.Run(
		config.repositoryRoot, gitEnv, "git",
		[]string{"ls-files", "--others", "--exclude-from=.gitignore", "--"}, maxCommandBytes,
	)
	if err != nil {
		return "", errors.New(codeCompileFailed)
	}
	dirty = len(strings.TrimSpace(string(untracked))) != 0
	clear(untracked)
	if dirty {
		return "", errors.New(codeWorktreeDirty)
	}

	second, err := config.commands.Run(
		config.repositoryRoot, gitEnv, "git",
		[]string{"rev-parse", "--verify", "HEAD^{commit}"}, 128,
	)
	if err != nil {
		return "", errors.New(codeCompileFailed)
	}
	secondCommit := strings.TrimSpace(string(second))
	clear(second)

	if !validCommitSHA(firstCommit) || !validCommitSHA(secondCommit) || firstCommit != secondCommit {
		return "", errors.New(codeCompileFailed)
	}
	return firstCommit, nil
}

func repositorySourceDateEpoch(config binderConfig, sourceCommit string) (string, error) {
	output, err := config.commands.Run(
		config.repositoryRoot,
		safeGitEnvironment(),
		"git",
		[]string{"show", "-s", "--format=%ct", sourceCommit},
		64,
	)
	if err != nil {
		return "", errors.New(codeCompileFailed)
	}
	defer clear(output)
	value := strings.TrimSpace(string(output))
	seconds, err := strconv.ParseInt(value, 10, 64)
	if err != nil || seconds <= 0 {
		return "", errors.New(codeCompileFailed)
	}
	return value, nil
}

func validCommitSHA(value string) bool {
	if len(value) != 40 {
		return false
	}
	for index := 0; index < len(value); index++ {
		char := value[index]
		if (char < '0' || char > '9') && (char < 'a' || char > 'f') {
			return false
		}
	}
	return true
}

func safeGitEnvironment() []string {
	env := []string{
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_KEY_0=core.fsmonitor",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_VALUE_0=false",
		"GIT_NO_LAZY_FETCH=1",
		"GIT_TERMINAL_PROMPT=0",
	}
	for _, key := range []string{"PATH", "HOME"} {
		if value := os.Getenv(key); value != "" {
			env = append(env, key+"="+value)
		}
	}
	return env
}

func buildDefinitionEnvironment() []string {
	var env []string
	for _, key := range []string{"PATH", "HOME", "GOPATH", "GOMODCACHE"} {
		if value := os.Getenv(key); value != "" {
			env = append(env, key+"="+value)
		}
	}
	return env
}

func countLiteralLeaks(literals [][]byte, paths []string, extra []byte) (int, error) {
	if len(literals) == 0 {
		return 0, nil
	}
	count := 0
	for _, literal := range literals {
		if len(literal) == 0 {
			return 0, errors.New(codeLeakDetected)
		}
		count += bytes.Count(extra, literal)
	}
	for _, path := range paths {
		value, err := os.ReadFile(path)
		if err != nil {
			clear(value)
			return 0, err
		}
		for _, literal := range literals {
			count += bytes.Count(value, literal)
		}
		clear(value)
	}
	return count, nil
}

func copyToPrivateOutputTemp(source, output string) (string, error) {
	parent := filepath.Dir(output)
	temp, err := os.CreateTemp(parent, ".w8binder-*")
	if err != nil {
		return "", err
	}
	tempPath := temp.Name()
	success := false
	defer func() {
		_ = temp.Close()
		if !success {
			_ = os.Remove(tempPath)
		}
	}()
	if err := temp.Chmod(0o700); err != nil {
		return "", err
	}
	input, err := os.Open(source)
	if err != nil {
		return "", err
	}
	_, copyErr := io.Copy(temp, input)
	closeErr := input.Close()
	if copyErr != nil || closeErr != nil {
		return "", errors.New(codeOutputFailed)
	}
	if err := temp.Sync(); err != nil {
		return "", err
	}
	if err := temp.Close(); err != nil {
		return "", err
	}
	success = true
	return tempPath, nil
}

func removeExactRegularFile(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New(codeCleanupFailed)
	}
	return os.Remove(path)
}

func syncDirectory(path string) error {
	directory, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = directory.Close() }()
	return directory.Sync()
}
