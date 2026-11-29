package scripts

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const (
	releaseTestCommit = "0123456789abcdef0123456789abcdef01234567"
	releaseTestTag    = "v1.0.0"
)

// The build definition only carries the version into the single linker flag
// argument, so it refuses any value that could escape it.
func TestBuildArtifactRejectsUnsafeProductVersion(t *testing.T) {
	// Keep sequential so concurrent test forks on Linux cannot inherit a writable executable FD and trigger ETXTBSY.
	repository := releaseTestRepository(t)
	root := t.TempDir()
	checkout := filepath.Join(root, "repository")
	cache := filepath.Join(root, "cache")
	temporary := filepath.Join(root, "temporary")
	for _, path := range []string{filepath.Join(checkout, "scripts"), cache, temporary} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeReleaseProcedureFile(t, filepath.Join(checkout, "go.mod"), "module example.invalid/artifact\n\ngo 1.27.0\n\ntoolchain go9.9.9\n", 0o600)
	writeReleaseProcedureFile(
		t,
		filepath.Join(checkout, "scripts", "build-artifact"),
		string(readReleaseProcedureFile(t, filepath.Join(repository, "scripts", "build-artifact"))),
		0o700,
	)
	output := filepath.Join(root, "output")
	base := []string{
		"--repository-root", checkout, "--output", output,
		"--source-commit", releaseTestCommit, "--source-date-epoch", "1785542400",
		"--goos", "darwin", "--goarch", "arm64", "--goarm64", "v8.0",
		"--gocache", cache, "--gotmpdir", temporary,
	}
	for _, test := range []struct {
		name       string
		version    string
		wantExit   int
		wantStderr string
	}{
		{
			name:     "missing",
			wantExit: 2,
		},
		{
			name:       "linker flag injection",
			version:    "v1.0.0 -X example.invalid/x=y",
			wantExit:   1,
			wantStderr: "w8ro build artifact: product version must contain only version characters\n",
		},
		{
			name:       "shell metacharacters",
			version:    "v1.0.0;id",
			wantExit:   1,
			wantStderr: "w8ro build artifact: product version must contain only version characters\n",
		},
		{
			name:       "unprefixed",
			version:    "1.0.0",
			wantExit:   1,
			wantStderr: "w8ro build artifact: product version must start with v\n",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			command := exec.Command(
				filepath.Join(checkout, "scripts", "build-artifact"),
				append(append([]string(nil), base...), "--version", test.version)...,
			)
			command.Env = []string{"HOME=" + root, "PATH=/usr/bin:/bin", "TMPDIR=" + temporary}
			out, err := command.CombinedOutput()
			exit, ok := err.(*exec.ExitError)
			if !ok || exit.ExitCode() != test.wantExit {
				t.Fatalf("rejection exit = %v, want %d", err, test.wantExit)
			}
			if test.wantStderr != "" && string(out) != test.wantStderr {
				t.Fatalf("rejection stderr = %q, want %q", out, test.wantStderr)
			}
			if _, err := os.Lstat(output); !os.IsNotExist(err) {
				t.Fatal("rejected version produced a build output")
			}
		})
	}
}

// The fake pinned toolchain records the real build script's argv/environment;
// no compiler, profile input or network is used by this contract test.
func TestBuildArtifactRejectsTagsOption(t *testing.T) {
	// Keep sequential so concurrent test forks on Linux cannot inherit a writable executable FD and trigger ETXTBSY.
	repository := releaseTestRepository(t)
	root := t.TempDir()
	checkout := filepath.Join(root, "repository")
	bin := filepath.Join(root, "bin")
	cache := filepath.Join(root, "cache")
	temporary := filepath.Join(root, "temporary")
	moduleCache := filepath.Join(root, "modules")
	for _, path := range []string{filepath.Join(checkout, "scripts"), bin, cache, temporary, moduleCache} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeReleaseProcedureFile(t, filepath.Join(checkout, "go.mod"), "module example.invalid/artifact\n\ngo 1.27.0\n\ntoolchain go9.9.9\n", 0o600)
	for _, name := range []string{"build-artifact"} {
		writeReleaseProcedureFile(t, filepath.Join(checkout, "scripts", name), string(readReleaseProcedureFile(t, filepath.Join(repository, "scripts", name))), 0o700)
	}
	arguments := filepath.Join(root, "arguments")
	environment := filepath.Join(root, "environment")
	writeReleaseProcedureFile(t, filepath.Join(bin, "go"), fmt.Sprintf(`#!/bin/sh
set -eu
[ "${GOFLAGS-unset}" = "" ] && [ "$GOENV" = off ] || exit 1
if [ "$1" = env ]; then
 case "$2" in
 GOVERSION) printf 'go9.9.9\n' ;;
 GOMODCACHE) printf '%%s\n' %s ;;
 *) exit 1 ;;
 esac
 exit 0
fi
[ "$1" = build ] || exit 1
/usr/bin/env | /usr/bin/sort >%s
printf '%%s\n' "$@" >%s
`, shellQuote(moduleCache), shellQuote(environment), shellQuote(arguments)), 0o700)
	writeReleaseProcedureFile(t, filepath.Join(bin, "git"), fmt.Sprintf(`#!/bin/sh
set -eu
while [ "$#" -ge 2 ]; do
 case "$1" in -c|-C) shift 2 ;; *) break ;; esac
done
case "$1" in
 status|ls-files) exit 0 ;;
 rev-parse) case "$2" in --show-toplevel) printf '%%s\n' %s ;; --verify) printf '%%s\n' %s ;; *) exit 1 ;; esac ;;
 show) printf '1785542400\n' ;;
 *) exit 1 ;;
esac
`, shellQuote(checkout), shellQuote(releaseTestCommit)), 0o700)
	output := filepath.Join(root, "output")
	base := []string{
		"--repository-root", checkout, "--output", output,
		"--source-commit", releaseTestCommit, "--version", releaseTestTag, "--source-date-epoch", "1785542400",
		"--goos", "linux", "--goarch", "amd64", "--goarm64", "",
		"--gocache", cache, "--gotmpdir", temporary,
	}
	want := []string{"build", "-mod=readonly", "-pgo=off", "-buildmode=exe", "-compiler=gc", "-trimpath", "-buildvcs=false"}
	for _, test := range []struct {
		name  string
		extra []string
		valid bool
	}{
		{"plain", nil, true},
		{"tags", []string{"--tags", "evidence"}, false},
		{"missing", []string{"--tags"}, false},
		{"equals", []string{"--tags=evidence"}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			_ = os.Remove(arguments)
			command := exec.Command(filepath.Join(checkout, "scripts", "build-artifact"), append(append([]string(nil), base...), test.extra...)...)
			command.Env = []string{"HOME=" + root, "PATH=" + bin + ":/usr/bin:/bin", "GOFLAGS=-tags=heavy,evidence", "GOENV=/invalid", "W8RO_EVIDENCE=1", "BUILD_TAGS=heavy,evidence", "TMPDIR=" + temporary}
			out, err := command.CombinedOutput()
			if !test.valid {
				if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 2 {
					t.Fatalf("invalid tags: exit=%v", err)
				}
				if _, err := os.Lstat(arguments); !os.IsNotExist(err) {
					t.Fatal("invalid tags reached compiler")
				}
				return
			}
			if err != nil || len(out) != 0 {
				t.Fatalf("artifact build: %v output=%q", err, out)
			}
			expected := append([]string(nil), want...)
			expected = append(expected, "-ldflags", "-w -buildid= -X github.com/abenzerps/w8ro/internal/version.buildVersion="+releaseTestTag+" -X github.com/abenzerps/w8ro/internal/version.buildRevision="+releaseTestCommit, "-o", output, "./cmd/w8ro")
			if got := string(readReleaseProcedureFile(t, arguments)); got != strings.Join(expected, "\n")+"\n" {
				t.Fatalf("compiler argv=%q", got)
			}
			captured := string(readReleaseProcedureFile(t, environment))
			if !strings.Contains(captured, "GOFLAGS=\n") || !strings.Contains(captured, "GOENV=off\n") || strings.Contains(captured, "W8RO_EVIDENCE=") || strings.Contains(captured, "BUILD_TAGS=") {
				t.Fatal("ambient build options escaped hermetic environment")
			}
		})
	}
}

func TestReleaseCleanlinessDefinitionMatchesRemainingConsumers(t *testing.T) {
	parallelScriptTest(t)

	repository := releaseTestRepository(t)

	toolPath := filepath.Join(repository, "scripts", "productrelease", "build.go")
	toolSource := string(readReleaseProcedureFile(t, toolPath))
	for _, exact := range []string{
		`{"status", "--porcelain=v1", "--untracked-files=no"}`,
		`{"ls-files", "--others", "--exclude-from=.gitignore", "--"}`,
		`"GIT_CONFIG_GLOBAL=/dev/null"`, `"GIT_CONFIG_NOSYSTEM=1"`,
	} {
		if strings.Count(toolSource, exact) != 1 {
			t.Fatalf("%s does not consume cleanliness token %q once", toolPath, exact)
		}
	}
	if strings.Contains(toolSource, "--untracked-files=all") {
		t.Fatal("release tool uses ambient excludes")
	}

	binderPath := filepath.Join(repository, "cmd", "w8binder", "binder.go")
	binderSource := string(readReleaseProcedureFile(t, binderPath))
	for _, exact := range []string{
		`[]string{"status", "--porcelain=v1", "--untracked-files=no"}`,
		`[]string{"ls-files", "--others", "--exclude-from=.gitignore", "--"}`,
		`"GIT_CONFIG_GLOBAL=/dev/null"`,
		`"GIT_CONFIG_NOSYSTEM=1"`,
	} {
		if strings.Count(binderSource, exact) != 1 {
			t.Fatalf("%s does not consume the exact cleanliness definition token %q once", binderPath, exact)
		}
	}
	if strings.Contains(binderSource, "--untracked-files=all") {
		t.Fatal("binder retains the ambient-ignore-sensitive cleanliness command")
	}
}

func TestCIHasNoReleaseOrProfileBearingJob(t *testing.T) {
	parallelScriptTest(t)

	repository := releaseTestRepository(t)
	workflowDirectory := filepath.Join(repository, ".github", "workflows")
	if err := checkCIWorkflowDirectory(workflowDirectory); err != nil {
		t.Fatal(err)
	}
}

func TestCIWorkflowDirectoryValidation(t *testing.T) {
	parallelScriptTest(t)

	const validWorkflow = "name: CI\npermissions:\n  contents: read\njobs:\n  test:\n    runs-on: ubuntu-latest\n    steps:\n      - uses: actions/checkout@0000000000000000000000000000000000000000\n        with:\n          persist-credentials: false\n"

	for _, test := range []struct {
		name            string
		setup           func(t *testing.T, root string) string
		wantErrContains string
		wantNonNotExist bool
	}{
		{
			name: "missing_directory",
			setup: func(t *testing.T, root string) string {
				return filepath.Join(root, ".github", "workflows")
			},
		},
		{
			name: "valid_workflow",
			setup: func(t *testing.T, root string) string {
				dir := filepath.Join(root, ".github", "workflows")
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				writeReleaseProcedureFile(t, filepath.Join(dir, "ci.yml"), validWorkflow, 0o600)
				return dir
			},
		},
		{
			name: "forbidden_surface",
			setup: func(t *testing.T, root string) string {
				dir := filepath.Join(root, ".github", "workflows")
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				writeReleaseProcedureFile(t, filepath.Join(dir, "ci.yml"), validWorkflow+"  release:\n    permissions:\n      contents: write\n", 0o600)
				return dir
			},
			wantErrContains: `forbidden release surface "contents: write"`,
		},
		{
			name: "missing_persist_credentials",
			setup: func(t *testing.T, root string) string {
				dir := filepath.Join(root, ".github", "workflows")
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				writeReleaseProcedureFile(t, filepath.Join(dir, "ci.yml"), "name: CI\npermissions:\n  contents: read\n", 0o600)
				return dir
			},
			wantErrContains: "CI read-only credential boundary is not pinned",
		},
		{
			name: "non_directory_read_error",
			setup: func(t *testing.T, root string) string {
				parent := filepath.Join(root, ".github")
				if err := os.MkdirAll(parent, 0o700); err != nil {
					t.Fatal(err)
				}
				path := filepath.Join(parent, "workflows")
				writeReleaseProcedureFile(t, path, "not a directory\n", 0o600)
				return path
			},
			wantNonNotExist: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			workflowDirectory := test.setup(t, t.TempDir())
			err := checkCIWorkflowDirectory(workflowDirectory)
			if test.wantErrContains == "" && !test.wantNonNotExist {
				if err != nil {
					t.Fatalf("checkCIWorkflowDirectory(%q) = %v, want nil", workflowDirectory, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("checkCIWorkflowDirectory(%q) = nil, want error", workflowDirectory)
			}
			if test.wantErrContains != "" && !strings.Contains(err.Error(), test.wantErrContains) {
				t.Fatalf("checkCIWorkflowDirectory(%q) error = %q, want substring %q", workflowDirectory, err.Error(), test.wantErrContains)
			}
			if test.wantNonNotExist && errors.Is(err, os.ErrNotExist) {
				t.Fatalf("checkCIWorkflowDirectory(%q) returned os.ErrNotExist for non-directory path: %v", workflowDirectory, err)
			}
		})
	}
}

func checkCIWorkflowDirectory(workflowDirectory string) error {
	if _, err := os.Lstat(workflowDirectory); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	entries, err := os.ReadDir(workflowDirectory)
	if err != nil {
		return err
	}
	var combined strings.Builder
	for _, entry := range entries {
		if entry.IsDir() {
			return errors.New("workflow inventory contains a directory")
		}
		name := entry.Name()
		if !strings.HasSuffix(name, ".yml") && !strings.HasSuffix(name, ".yaml") {
			return fmt.Errorf("unexpected workflow file %q", name)
		}
		content, err := os.ReadFile(filepath.Join(workflowDirectory, name))
		if err != nil {
			return err
		}
		combined.Write(content)
	}
	workflow := strings.ToLower(combined.String())
	for _, forbidden := range []string{
		"gh release", "release create", "actions/create-release", "softprops/action-gh-release",
		"upload-release-asset", "scripts/productrelease build", "cmd/w8binder", "profiles-dir",
		"private-root", "sha256sums", "contents: write",
	} {
		if strings.Contains(workflow, forbidden) {
			return fmt.Errorf("CI workflow contains forbidden release surface %q", forbidden)
		}
	}
	if !strings.Contains(workflow, "contents: read") || !strings.Contains(workflow, "persist-credentials: false") {
		return errors.New("CI read-only credential boundary is not pinned")
	}
	return nil
}

func releaseTestRepository(t *testing.T) string {
	t.Helper()
	workingDirectory, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	repository := filepath.Clean(filepath.Join(workingDirectory, ".."))
	if _, err := os.Stat(filepath.Join(repository, "go.mod")); err != nil {
		t.Fatalf("cannot resolve repository root: %v", err)
	}
	return repository
}

func writeReleaseProcedureFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

func readReleaseProcedureFile(t *testing.T, path string) []byte {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return content
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}
