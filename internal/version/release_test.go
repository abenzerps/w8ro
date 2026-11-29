//go:build heavy

package version

import (
	"bytes"
	"crypto/sha256"
	"debug/buildinfo"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// releaseFixtureVersion is the release version handed to test builds.
const releaseFixtureVersion = "v1.0.0"

func TestReleaseBuildBindsCleanCommitAndIsReproducible(t *testing.T) {
	if testing.Short() {
		t.Skip("builds release artifacts; run without -short for full verification")
	}
	parallelVersionTest(t)
	repository := newReleaseFixture(t)
	commit := strings.TrimSpace(runReleaseTestCommand(t, repository, nil, "git", "rev-parse", "HEAD"))

	runReleaseTestCommand(t, repository, nil, "go", "build", "-o", "w8ro", "./cmd/w8ro")
	assertReleaseTestOutput(t, filepath.Join(repository, "w8ro"), "w8ro v0.0.0-dev\nrevision dev\n", "version")

	timestamp := strings.TrimSpace(runReleaseTestCommand(t, repository, nil, "git", "show", "-s", "--format=%ct", commit))
	artifacts := t.TempDir()
	first := filepath.Join(artifacts, "w8ro-a")
	second := filepath.Join(artifacts, "w8ro-b")
	if !runDarwinReleaseBuild(
		t,
		artifacts,
		releaseTestEnvironment(t, filepath.Join(artifacts, "cache-a"), filepath.Join(artifacts, "tmp-a")),
		filepath.Join(repository, "scripts", "build-artifact"),
		"--repository-root", repository, "--output", first,
		"--source-commit", commit, "--version", releaseFixtureVersion, "--source-date-epoch", timestamp,
		"--goos", "darwin", "--goarch", "arm64", "--goarm64", "v8.0",
		"--gocache", filepath.Join(artifacts, "cache-a"), "--gotmpdir", filepath.Join(artifacts, "tmp-a"),
	) {
		return
	}
	runDarwinReleaseBuild(
		t,
		artifacts,
		releaseTestEnvironment(t, filepath.Join(artifacts, "cache-b"), filepath.Join(artifacts, "tmp-b")),
		filepath.Join(repository, "scripts", "build-artifact"),
		"--repository-root", repository, "--output", second,
		"--source-commit", commit, "--version", releaseFixtureVersion, "--source-date-epoch", timestamp,
		"--goos", "darwin", "--goarch", "arm64", "--goarm64", "v8.0",
		"--gocache", filepath.Join(artifacts, "cache-b"), "--gotmpdir", filepath.Join(artifacts, "tmp-b"),
	)

	build, err := buildinfo.ReadFile(first)
	if err != nil {
		t.Fatal(err)
	}
	defaults := ""
	for _, setting := range build.Settings {
		if setting.Key == "DefaultGODEBUG" {
			defaults = setting.Value
		}
	}
	if defaults != "tracebacklabels=0,x509sslcertoverrideplatform=0" {
		t.Fatalf("release DefaultGODEBUG = %q", defaults)
	}

	firstBytes := readReleaseTestFile(t, first)
	secondBytes := readReleaseTestFile(t, second)
	if !bytes.Equal(firstBytes, secondBytes) {
		t.Fatalf(
			"release hashes differ: first=%x second=%x",
			sha256.Sum256(firstBytes),
			sha256.Sum256(secondBytes),
		)
	}
	t.Logf("unbound_artifact_size=%d sha256=%x byte_identical=true", len(firstBytes), sha256.Sum256(firstBytes))
	if !bytes.Contains(firstBytes, []byte(commit)) {
		t.Fatalf("release binary does not contain source commit %q", commit)
	}

	if runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" {
		want := "w8ro " + releaseFixtureVersion + "\nrevision " + commit + "\n"
		for _, binary := range []string{first, second} {
			assertReleaseTestOutput(t, binary, want, "version")
			assertReleaseTestOutput(t, binary, want, "--version")
		}
	}

	// The lightweight release fixture shares its target artifact across release
	// checks. Complete-product minos retains its separate source condition.
	before, err := os.Lstat(first)
	if err != nil {
		t.Fatal(err)
	}
	t.Run("MacOSMinimumMatchesInstaller", func(t *testing.T) {
		t.Cleanup(func() {
			after, err := os.Lstat(first)
			if err != nil || !os.SameFile(before, after) || before.Mode() != after.Mode() || !bytes.Equal(firstBytes, readReleaseTestFile(t, first)) {
				t.Error("shared release output changed")
			}
		})
		assertReleaseMacOSMinimumMatchesInstaller(t, filepath.Join("..", ".."), first)
	})

}

func TestProductReleaseRejectsDirtyWorktreeHiddenByAmbientExcludes(t *testing.T) {
	parallelVersionTest(t)
	repository := newReleaseFixture(t)
	const dirtyName = "ambient-hidden.txt"
	if err := os.WriteFile(filepath.Join(repository, dirtyName), []byte("dirty\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	infoExclude := filepath.Join(repository, ".git", "info", "exclude")
	if err := os.WriteFile(infoExclude, []byte(dirtyName+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(root, "home")
	workspace := filepath.Join(root, "workspace")
	profiles := filepath.Join(root, "profiles")
	binDirectory := filepath.Join(root, "bin")
	for _, directory := range []string{home, workspace, profiles, binDirectory} {
		if err := os.Mkdir(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	globalIgnore := filepath.Join(home, "global-ignore")
	if err := os.WriteFile(globalIgnore, []byte(dirtyName+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitConfig := "[core]\n\texcludesFile = " + globalIgnore + "\n"
	if err := os.WriteFile(filepath.Join(home, ".gitconfig"), []byte(gitConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(root, "productrelease")
	sourceRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	runReleaseTestCommand(t, sourceRoot, nil, filepath.Join(runtime.GOROOT(), "bin", "go"), "build", "-o", binary, "./scripts/productrelease") //nolint:staticcheck // The test compiles with its pinned toolchain before relocation.

	environment := []string{
		"HOME=" + home,
		"PATH=" + binDirectory + ":/usr/bin:/bin",
		"TMPDIR=" + root,
		"GIT_CONFIG_NOSYSTEM=1",
	}
	rawStatus := exec.Command("git", "-c", "core.fsmonitor=false", "status", "--porcelain=v1", "--untracked-files=all")
	rawStatus.Dir = repository
	rawStatus.Env = environment
	output, err := rawStatus.CombinedOutput()
	if err != nil {
		t.Fatalf("ambient status failed: %v: %s", err, output)
	}
	if len(output) != 0 {
		t.Fatalf("fixture dirty path was not masked by ambient excludes: %q", output)
	}

	command := exec.Command(binary, "build", "--version", "v1.0.0", "--profiles-dir", profiles, "--output-dir", filepath.Join(workspace, "release"))
	command.Dir = repository
	command.Env = environment
	output, err = command.CombinedOutput()
	if err == nil {
		t.Fatal("owner release accepted a dirty path masked by ambient excludes")
	}
	if got, want := string(output), "productrelease: build_worktree_dirty\n"; got != want {
		t.Fatalf("dirty-worktree error = %q, want %q", got, want)
	}
	entries, readErr := os.ReadDir(workspace)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if len(entries) != 0 {
		t.Fatal("owner release created a task workspace after the dirty verdict")
	}
}

func TestReleaseBuildDefinitionProducesReproducibleDarwinAMD64Artifact(t *testing.T) {
	if testing.Short() {
		t.Skip("cross-builds darwin/amd64 twice; run without -short for full verification")
	}
	parallelVersionTest(t)
	repository := newReleaseFixture(t)
	commit := strings.TrimSpace(runReleaseTestCommand(t, repository, nil, "git", "rev-parse", "HEAD"))
	commitTimestamp := strings.TrimSpace(runReleaseTestCommand(t, repository, nil, "git", "show", "-s", "--format=%ct", commit))
	definitionPath := filepath.Join(repository, "scripts", "build-artifact")
	artifacts := t.TempDir()

	outputs := []string{
		filepath.Join(artifacts, "w8ro-darwin-amd64-a"),
		filepath.Join(artifacts, "w8ro-darwin-amd64-b"),
	}
	for index, output := range outputs {
		cache := filepath.Join(artifacts, "cache-"+strconv.Itoa(index))
		temporary := filepath.Join(artifacts, "tmp-"+strconv.Itoa(index))
		if !runDarwinReleaseBuild(
			t,
			artifacts,
			releaseTestEnvironment(t, cache, temporary),
			definitionPath,
			"--repository-root", repository,
			"--output", output,
			"--source-commit", commit,
			"--version", releaseFixtureVersion,
			"--source-date-epoch", commitTimestamp,
			"--goos", "darwin",
			"--goarch", "amd64",
			"--goarm64", "",
			"--gocache", cache,
			"--gotmpdir", temporary,
		) {
			return
		}
	}

	firstBytes := readReleaseTestFile(t, outputs[0])
	secondBytes := readReleaseTestFile(t, outputs[1])
	if !bytes.Equal(firstBytes, secondBytes) {
		t.Fatalf(
			"darwin/amd64 release artifacts differ: first=%x second=%x",
			sha256.Sum256(firstBytes),
			sha256.Sum256(secondBytes),
		)
	}
	if !bytes.Contains(firstBytes, []byte(commit)) {
		t.Fatalf("darwin/amd64 release binary does not contain source commit %q", commit)
	}
}

func TestReleaseBuildDefinitionIsSingleOwnedAndTargetDriven(t *testing.T) {
	parallelVersionTest(t)
	repositoryRoot := filepath.Clean(filepath.Join("..", ".."))
	definitionPath := filepath.Join(repositoryRoot, "scripts", "build-artifact")
	definition := string(readReleaseTestFile(t, definitionPath))
	for _, token := range []string{
		"-mod=readonly",
		"-pgo=off",
		"-buildmode=exe",
		"-compiler=gc",
		"-trimpath",
		"-buildvcs=false",
		"-buildid=",
		"CGO_ENABLED=0",
		"GOPROXY=off",
		"GOSUMDB=off",
		"GOVCS='*:off'",
		"SOURCE_DATE_EPOCH=",
	} {
		if !strings.Contains(definition, token) {
			t.Errorf("canonical build definition is missing %q", token)
		}
		for _, consumer := range []string{
			filepath.Join(repositoryRoot, "cmd", "w8binder", "binder.go"),
		} {
			if strings.Contains(string(readReleaseTestFile(t, consumer)), token) {
				t.Errorf("build token %q is duplicated in %s", token, consumer)
			}
		}
	}
	if strings.Contains(definition, "GOOS=darwin") ||
		strings.Contains(definition, "GOARCH=arm64") ||
		strings.Contains(definition, "GOARM64=v8.0") {
		t.Fatal("canonical build definition hard-codes the V1 target")
	}
	toolSource := string(readReleaseTestFile(t, filepath.Join(repositoryRoot, "scripts", "productrelease", "build.go")))
	if strings.Contains(toolSource, "./cmd/w8ro") || strings.Contains(toolSource, "-ldflags") {
		t.Fatal("release tool duplicates the product build definition")
	}

	binderSource := string(readReleaseTestFile(t, filepath.Join(repositoryRoot, "cmd", "w8binder", "binder.go")))
	if !strings.Contains(binderSource, `"--overlay", overlayPath`) ||
		strings.Contains(binderSource, `"-overlay", overlayPath`) {
		t.Fatal("bound consumer does not add exactly its overlay input")
	}

	fixture := newBuildDefinitionFixture(t, "go9.9.9")
	firstEnvironment, firstArguments := runBuildDefinitionTarget(t, fixture.definitionPath, fixture, "darwin", "arm64", "v8.0")
	assertSigningCalls(t, fixture)
	secondEnvironment, secondArguments := runBuildDefinitionTarget(t, fixture.definitionPath, fixture, "linux", "amd64", "")
	if normalizeBuildOutput(firstArguments) != normalizeBuildOutput(secondArguments) {
		t.Fatalf("target inputs changed build arguments:\nfirst:\n%s\nsecond:\n%s", firstArguments, secondArguments)
	}
	for _, expectation := range []string{"GOOS=darwin\n", "GOARCH=arm64\n", "GOARM64=v8.0\n"} {
		if !strings.Contains(firstEnvironment, expectation) {
			t.Fatalf("first target environment is missing %q", expectation)
		}
	}
	for _, expectation := range []string{"GOOS=linux\n", "GOARCH=amd64\n", "GOARM64=\n"} {
		if !strings.Contains(secondEnvironment, expectation) {
			t.Fatalf("second target environment is missing %q", expectation)
		}
	}
	if stripTargetEnvironment(firstEnvironment) != stripTargetEnvironment(secondEnvironment) {
		t.Fatal("changing target inputs changed non-target build environment")
	}
}

func TestReleaseBuildDefinitionFailsClosedWithoutPinnedLocalToolchain(t *testing.T) {
	parallelVersionTest(t)
	repositoryRoot := filepath.Clean(filepath.Join("..", ".."))
	definitionPath := filepath.Join(repositoryRoot, "scripts", "build-artifact")
	fixture := newBuildDefinitionFixture(t, "go9.9.9")
	writeFakeGo(t, fixture.goPath, "go0.0.1", fixture.moduleCache, fixture.environmentCapture, fixture.argumentCapture)
	command := exec.Command(definitionPath, buildDefinitionArguments(fixture, "darwin", "arm64", "v8.0")...)
	command.Env = append(os.Environ(), "PATH="+filepath.Dir(fixture.goPath)+":/usr/bin:/bin")
	output, err := command.CombinedOutput()
	if err == nil {
		t.Fatal("canonical build definition accepted a missing pinned local toolchain")
	}
	if got, want := string(output), "w8ro build artifact: pinned Go toolchain go9.9.9 is not installed locally\n"; got != want {
		t.Fatalf("missing-toolchain error = %q, want %q", got, want)
	}
}

type buildDefinitionFixture struct {
	definitionPath     string
	repositoryRoot     string
	outputPath         string
	cachePath          string
	temporaryPath      string
	moduleCache        string
	goPath             string
	environmentCapture string
	argumentCapture    string
}

func newBuildDefinitionFixture(t *testing.T, toolchain string) buildDefinitionFixture {
	t.Helper()
	root := t.TempDir()
	repositoryRoot := filepath.Join(root, "repository")
	binPath := filepath.Join(root, "bin")
	for _, directory := range []string{
		repositoryRoot,
		binPath,
		filepath.Join(root, "cache"),
		filepath.Join(root, "temporary"),
		filepath.Join(root, "module-cache"),
	} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeReleaseTestFile(t, repositoryRoot, "go.mod", []byte("module example.invalid/release-test\n\ngo 1.26.0\n\ntoolchain "+toolchain+"\n"), 0o600)
	fixture := buildDefinitionFixture{
		repositoryRoot:     repositoryRoot,
		outputPath:         filepath.Join(root, "w8ro"),
		cachePath:          filepath.Join(root, "cache"),
		temporaryPath:      filepath.Join(root, "temporary"),
		moduleCache:        filepath.Join(root, "module-cache"),
		goPath:             filepath.Join(binPath, "go"),
		environmentCapture: filepath.Join(root, "environment"),
		argumentCapture:    filepath.Join(root, "arguments"),
	}
	writeFakeGo(t, fixture.goPath, toolchain, fixture.moduleCache, fixture.environmentCapture, fixture.argumentCapture)
	fixture.definitionPath = writeSigningFixture(t, fixture)
	return fixture
}

func writeFakeGo(t *testing.T, path, toolchain, moduleCache, environmentCapture, argumentCapture string) {
	t.Helper()
	source := `#!/bin/sh
set -eu
if [ "$#" -eq 2 ] && [ "$1" = env ]; then
	case "$2" in
	GOVERSION) printf '%s\n' ` + strconv.Quote(toolchain) + ` ;;
	GOMODCACHE) printf '%s\n' ` + strconv.Quote(moduleCache) + ` ;;
	GOHOSTOS) printf 'darwin\n' ;;
	GOHOSTARCH) printf 'arm64\n' ;;
	*) exit 1 ;;
	esac
	exit 0
fi
if [ "$#" -gt 0 ] && [ "$1" = build ]; then
	/usr/bin/env | /usr/bin/sort > ` + strconv.Quote(environmentCapture) + `
	printf '%s\n' "$@" > ` + strconv.Quote(argumentCapture) + `
	previous=
	output=
	for argument in "$@"; do
		if [ "$previous" = -o ]; then output=$argument; fi
		previous=$argument
	done
	[ -n "$output" ] || exit 1
	: > "$output"
	/bin/chmod 755 "$output"
	exit 0
fi
exit 1
`
	if err := os.WriteFile(path, []byte(source), 0o700); err != nil {
		t.Fatal(err)
	}
}

func runBuildDefinitionTarget(
	t *testing.T,
	definitionPath string,
	fixture buildDefinitionFixture,
	goos, goarch, goarm64 string,
) (string, string) {
	t.Helper()
	command := exec.Command(definitionPath, buildDefinitionArguments(fixture, goos, goarch, goarm64)...)
	command.Env = append(os.Environ(), "PATH="+filepath.Dir(fixture.goPath)+":/usr/bin:/bin")
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("canonical build definition failed: %v: %s", err, output)
	}
	return string(readReleaseTestFile(t, fixture.environmentCapture)), string(readReleaseTestFile(t, fixture.argumentCapture))
}

func buildDefinitionArguments(fixture buildDefinitionFixture, goos, goarch, goarm64 string) []string {
	return []string{
		"--repository-root", fixture.repositoryRoot,
		"--output", fixture.outputPath,
		"--source-commit", strings.Repeat("a", 40),
		"--version", releaseFixtureVersion,
		"--source-date-epoch", "1785542400",
		"--goos", goos,
		"--goarch", goarch,
		"--goarm64", goarm64,
		"--gocache", fixture.cachePath,
		"--gotmpdir", fixture.temporaryPath,
	}
}

func stripTargetEnvironment(value string) string {
	var kept []string
	for _, line := range strings.Split(value, "\n") {
		if strings.HasPrefix(line, "GOOS=") || strings.HasPrefix(line, "GOARCH=") || strings.HasPrefix(line, "GOARM64=") {
			continue
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n")
}

func newReleaseFixture(t *testing.T) string {
	t.Helper()
	repository := t.TempDir()
	writeReleaseTestFile(t, repository, "go.mod", readReleaseTestFile(t, filepath.Join("..", "..", "go.mod")), 0o600)
	writeReleaseTestFile(t, repository, ".gitignore", []byte("/w8ro\n"), 0o600)
	writeReleaseTestFile(
		t,
		repository,
		"internal/version/version.go",
		readReleaseTestFile(t, "version.go"),
		0o600,
	)
	writeReleaseTestFile(t, repository, "cmd/w8ro/main.go", []byte(`package main

import (
	"fmt"

	"github.com/abenzerps/w8ro/internal/version"
)

func main() {
	fmt.Printf("w8ro %s\nrevision %s\n", version.Product(), version.Revision())
}
`), 0o600)
	writeReleaseTestFile(
		t,
		repository,
		"scripts/build-artifact",
		readReleaseTestFile(t, filepath.Join("..", "..", "scripts", "build-artifact")),
		0o700,
	)

	runReleaseTestCommand(t, repository, nil, "git", "init", "-q")
	runReleaseTestCommand(t, repository, nil, "git", "config", "user.name", "w8ro release test")
	runReleaseTestCommand(t, repository, nil, "git", "config", "user.email", "release-test@example.invalid")
	runReleaseTestCommand(t, repository, nil, "git", "add", ".")
	commitEnvironment := append(
		os.Environ(),
		"GIT_AUTHOR_DATE=2026-08-01T00:00:00Z",
		"GIT_COMMITTER_DATE=2026-08-01T00:00:00Z",
	)
	runReleaseTestCommand(
		t,
		repository,
		commitEnvironment,
		"git",
		"-c",
		"commit.gpgsign=false",
		"-c",
		"core.hooksPath=/dev/null",
		"commit",
		"-q",
		"-m",
		"release fixture",
	)
	return repository
}

func writeReleaseTestFile(t *testing.T, root, relativePath string, content []byte, mode os.FileMode) {
	t.Helper()
	path := filepath.Join(root, relativePath)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, content, mode); err != nil {
		t.Fatal(err)
	}
}

func readReleaseTestFile(t *testing.T, path string) []byte {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return content
}

func runReleaseTestCommand(t *testing.T, directory string, environment []string, name string, args ...string) string {
	t.Helper()
	command := exec.Command(name, args...)
	command.Dir = directory
	if environment != nil {
		command.Env = environment
	}
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("%s failed: %v: %s", strings.Join(append([]string{name}, args...), " "), err, output)
	}
	return string(output)
}

func assertReleaseTestOutput(t *testing.T, binary, want string, args ...string) {
	t.Helper()
	command := exec.Command(binary, args...)
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("%s failed: %v: %s", binary, err, output)
	}
	if got := string(output); got != want {
		t.Fatalf("%s output = %q, want %q", binary, got, want)
	}
}

func releaseTestEnvironment(t *testing.T, cache, temporary string) []string {
	t.Helper()
	for _, directory := range []string{cache, temporary} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return append(
		os.Environ(),
		"GOCACHE="+cache,
		"GOTMPDIR="+temporary,
		"TMPDIR="+temporary,
	)
}
