package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/abenzerps/w8ro/internal/semver"
)

type buildOptions struct{ version, profiles, output string }

type buildCommand struct {
	directory, executable  string
	environment, arguments []string
}
type buildResult struct{ stdout, stderr []byte }

func (r buildResult) clear() { clear(r.stdout); clear(r.stderr) }

type buildConfiguration struct {
	run       func(buildCommand) (buildResult, error)
	directory string
	getenv    func(string) string
	verify    func(string, buildTarget, string, string) error
}

type boundedCapture struct {
	data     []byte
	exceeded bool
}

func (b *boundedCapture) Write(p []byte) (int, error) {
	n := len(p)
	remaining := 4096 - len(b.data)
	if n > remaining {
		b.exceeded = true
		p = p[:remaining]
	}
	b.data = append(b.data, p...)
	return n, nil
}
func runBuildCommand(c buildCommand) (buildResult, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, c.executable, c.arguments...)
	cmd.Dir, cmd.Env = c.directory, c.environment
	var stdout, stderr boundedCapture
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if stdout.exceeded || stderr.exceeded {
		clear(stdout.data)
		clear(stderr.data)
		return buildResult{}, errors.New("child output limit")
	}
	return buildResult{stdout.data, stderr.data}, err
}

func parseBuild(args []string) (buildOptions, error) {
	var o buildOptions
	flags := flag.NewFlagSet("build", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.StringVar(&o.version, "version", "", "")
	flags.StringVar(&o.profiles, "profiles-dir", "", "")
	flags.StringVar(&o.output, "output-dir", "", "")
	seen := map[string]bool{}
	for _, arg := range args {
		if strings.HasPrefix(arg, "-") {
			name, _, _ := strings.Cut(strings.TrimLeft(arg, "-"), "=")
			if seen[name] {
				return o, failure("build_invalid_arguments", nil)
			}
			seen[name] = true
		}
	}
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 {
		return o, failure("build_invalid_arguments", nil)
	}
	if !semver.IsRelease(o.version) || !canonicalAbsolute(o.profiles) || !canonicalAbsolute(o.output) {
		return o, failure("build_invalid_arguments", nil)
	}
	return o, nil
}
func canonicalAbsolute(path string) bool { return filepath.IsAbs(path) && filepath.Clean(path) == path }

func gitBuild(run func(buildCommand) (buildResult, error), directory string, args ...string) (string, error) {
	result, err := run(buildCommand{directory: directory, executable: "git",
		environment: []string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_NO_LAZY_FETCH=1", "GIT_TERMINAL_PROMPT=0"},
		arguments:   append([]string{"-c", "core.fsmonitor=false", "-C", directory}, args...)})
	defer result.clear()
	if err != nil || len(result.stderr) != 0 {
		return "", failure("build_source_invalid", err)
	}
	return string(result.stdout), nil
}

// inspectBuildSource is the sole release-tool definition of a clean source tree.
func inspectBuildSource(run func(buildCommand) (buildResult, error), root string) (string, error) {
	for _, args := range [][]string{
		{"status", "--porcelain=v1", "--untracked-files=no"},
		{"ls-files", "--others", "--exclude-from=.gitignore", "--"},
	} {
		out, err := gitBuild(run, root, args...)
		if err != nil {
			return "", err
		}
		if out != "" {
			return "", failure("build_worktree_dirty", nil)
		}
	}
	head, err := gitBuild(run, root, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil || !lowerHex(strings.TrimSuffix(head, "\n"), 40) || !strings.HasSuffix(head, "\n") {
		return "", failure("build_source_invalid", err)
	}
	return strings.TrimSuffix(head, "\n"), nil
}

func bootstrapEnvironment(task, goPath, moduleCache string) []string {
	return []string{
		"HOME=" + filepath.Join(task, "home"), "PATH=" + filepath.Dir(goPath) + ":/usr/bin:/bin",
		"GOCACHE=" + filepath.Join(task, "cache"), "GOMODCACHE=" + moduleCache, "GOPATH=" + filepath.Join(task, "gopath"),
		"GOTMPDIR=" + filepath.Join(task, "tmp"), "TMPDIR=" + filepath.Join(task, "tmp"),
		"GOENV=off", "GOFLAGS=", "GOWORK=off", "GOTOOLCHAIN=local", "GOPROXY=off", "GOSUMDB=off", "GOVCS=*:off", "GOTELEMETRY=off", "CGO_ENABLED=0",
	}
}
func binderEnvironment(task, goPath, moduleCache string) []string {
	return []string{"HOME=" + filepath.Join(task, "home"), "PATH=" + filepath.Dir(goPath) + ":/usr/bin:/bin", "GOMODCACHE=" + moduleCache, "GOPATH=" + filepath.Join(task, "gopath"), "TMPDIR=" + filepath.Join(task, "tmp")}
}

func pinnedBuildTool(root string, homeDir func() (string, error)) (string, string, string, error) {
	raw, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		return "", "", "", failure("build_source_invalid", err)
	}
	var expected string
	for line := range strings.SplitSeq(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) > 0 && fields[0] == "toolchain" {
			if expected != "" || len(fields) != 2 || !regexp.MustCompile(`^go[0-9]+\.[0-9]+\.[0-9]+$`).MatchString(fields[1]) {
				return "", "", "", failure("build_toolchain_invalid", nil)
			}
			expected = fields[1]
		}
	}
	if expected == "" {
		return "", "", "", failure("build_toolchain_invalid", nil)
	}
	goPath, err := exec.LookPath("go")
	if err != nil {
		return "", "", "", failure("requires "+expected+" first on PATH", nil)
	}
	goPath, err = filepath.Abs(goPath)
	if err != nil {
		return "", "", "", failure("build_toolchain_invalid", nil)
	}
	cache := os.Getenv("GOMODCACHE")
	if cache == "" {
		gopath := strings.Split(os.Getenv("GOPATH"), string(os.PathListSeparator))[0]
		if gopath == "" {
			if homeDir == nil {
				homeDir = os.UserHomeDir
			}
			home, homeErr := homeDir()
			if homeErr != nil {
				return "", "", "", failure("build_cache_unavailable", nil)
			}
			gopath = filepath.Join(home, "go")
		}
		cache = filepath.Join(gopath, "pkg", "mod")
	}
	if !canonicalAbsolute(cache) {
		return "", "", "", failure("build_cache_unavailable", nil)
	}
	return goPath, expected, cache, nil
}

func buildRelease(cfg configuration, o buildOptions, output io.Writer) (result error) {
	c := cfg.build
	if c.run == nil {
		c.run = runBuildCommand
	}
	if c.getenv == nil {
		c.getenv = os.Getenv
	}
	if c.verify == nil {
		c.verify = verifyBuildBinary
	}
	if c.getenv("CI") != "" || c.getenv("GITHUB_ACTIONS") != "" {
		return failure("build_owner_local_only", nil)
	}
	if _, err := parseBuild([]string{"--version", o.version, "--profiles-dir", o.profiles, "--output-dir", o.output}); err != nil {
		return err
	}
	profiles, err := openDirectory(o.profiles)
	if err != nil {
		return failure("build_profiles_invalid", nil)
	}
	_ = profiles.Close()
	parent, err := openDirectory(filepath.Dir(o.output))
	if err != nil {
		return failure("build_output_invalid", nil)
	}
	defer func() { _ = parent.Close() }()
	if !ownedDirectory(parent, 0o700) {
		return failure("build_output_invalid", nil)
	}
	name := filepath.Base(o.output)
	if err := absent(parent, name); err != nil {
		return failure("build_output_exists", nil)
	}
	directory := c.directory
	if directory == "" {
		directory, err = os.Getwd()
		if err != nil {
			return failure("build_source_invalid", nil)
		}
	}
	root, err := gitBuild(c.run, directory, "rev-parse", "--show-toplevel")
	if err != nil {
		return err
	}
	root = strings.TrimSuffix(root, "\n")
	if !canonicalAbsolute(root) {
		return failure("build_source_invalid", nil)
	}
	commit, err := inspectBuildSource(c.run, root)
	if err != nil {
		return err
	}
	releaseRoot, err := keyRoot(cfg)
	if err != nil {
		return err
	}
	defer func() { _ = releaseRoot.Close() }()
	if err := checkPinRecord(cfg, releaseRoot); err != nil {
		return err
	}
	goPath, expected, cache, err := pinnedBuildTool(root, cfg.home)
	if err != nil {
		return err
	}
	task, err := os.MkdirTemp(parent.Name(), ".productrelease-task-")
	if err != nil {
		return failure("build_workspace_failed", nil)
	}
	defer func() {
		if err := os.RemoveAll(task); err != nil && result == nil {
			result = failure("build_cleanup_failed", nil)
		}
	}()
	for _, name := range []string{"home", "cache", "gopath", "tmp"} {
		if err := os.Mkdir(filepath.Join(task, name), 0o700); err != nil {
			return failure("build_workspace_failed", nil)
		}
	}
	env := bootstrapEnvironment(task, goPath, cache)
	version, err := c.run(buildCommand{root, goPath, env, []string{"env", "GOVERSION", "GOMODCACHE"}})
	valid := err == nil && len(version.stderr) == 0 && string(version.stdout) == expected+"\n"+cache+"\n"
	version.clear()
	if !valid {
		return failure("requires "+expected+" first on PATH", nil)
	}
	binder := filepath.Join(task, "w8binder")
	bootstrap, err := c.run(buildCommand{root, goPath, env, []string{"build", "-mod=readonly", "-o", binder, "./cmd/w8binder"}})
	bootstrap.clear()
	if err != nil {
		return failure("build_binder_compile_failed", nil)
	}
	if err := admitBuildFile(binder, 0, false); err != nil {
		return failure("build_binder_invalid", nil)
	}
	staging, err := os.MkdirTemp(parent.Name(), ".productrelease-staging-")
	if err != nil {
		return failure("build_workspace_failed", nil)
	}
	defer func() {
		if err := os.RemoveAll(staging); err != nil && result == nil {
			result = failure("build_cleanup_failed", nil)
		}
	}()
	for index, target := range releaseTargets {
		artifact := filepath.Join(staging, target.name)
		reply, runErr := c.run(buildCommand{root, binder, binderEnvironment(task, goPath, cache), []string{
			"-profiles-dir", o.profiles, "-repository-root", root, "-private-root", filepath.Join(task, fmt.Sprintf("private-%d", index)),
			"-output", artifact, "-version", o.version, "-goos", target.goos, "-goarch", target.goarch, "-goarm64", target.goarm64,
		}})
		evidenceErr := checkBinderEvidence(reply, runErr)
		reply.clear()
		if evidenceErr != nil {
			return evidenceErr
		}
		if err := admitBuildFile(artifact, 0o700, true); err != nil {
			return err
		}
		if err := c.verify(artifact, target, o.version, commit); err != nil {
			return err
		}
		if err := verifyNativeBuild(c.run, root, binderEnvironment(task, goPath, cache), artifact, target, o.version, commit); err != nil {
			return err
		}
	}
	if err := writeBuildInventory(staging, o.version, commit, cfg.files); err != nil {
		return err
	}
	final, err := inspectBuildSource(c.run, root)
	if err != nil {
		return err
	}
	if final != commit {
		return failure("build_source_changed", nil)
	}
	// Clean private material before the only public commit point.
	if err := os.RemoveAll(task); err != nil {
		return failure("build_cleanup_failed", nil)
	}
	rename := cfg.files.rename
	if rename == nil {
		rename = renameNoReplace
	}
	if err := rename(int(parent.Fd()), filepath.Base(staging), name); err != nil {
		return failure("build_publish_failed", nil)
	}
	if err := parent.Sync(); err != nil {
		return failure("build_publish_sync_failed", nil)
	}
	if _, err := fmt.Fprintln(output, "release artifacts built"); err != nil {
		return failure("build_output_failed", nil)
	}
	return nil
}

func verifyNativeBuild(run func(buildCommand) (buildResult, error), root string, env []string, artifact string, target buildTarget, version, commit string) error {
	if !nativeDarwin(target) {
		return nil
	}
	reply, err := run(buildCommand{root, artifact, env, []string{"version", "--json"}})
	defer reply.clear()
	want := fmt.Sprintf("{\n  \"schema_version\": 1,\n  \"version\": %q,\n  \"revision\": %q\n}\n", version, commit)
	if err != nil || len(reply.stderr) != 0 || !bytes.Equal(reply.stdout, []byte(want)) {
		return failure("build_version_mismatch", nil)
	}
	return nil
}
