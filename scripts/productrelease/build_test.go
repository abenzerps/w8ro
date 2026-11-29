package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"runtime/debug"
	"sort"
	"strings"
	"testing"
)

const buildTestCommitVersion = "v1.0.0-alpha.1"
const buildSentinel = "SENTINEL_RELEASE_PROFILE_SECRET_NOT_FOR_OUTPUT"

type buildHarness struct {
	cfg                configuration
	options            buildOptions
	root, home, commit string
	commands           []buildCommand
	binderReply        func(buildCommand) (buildResult, error)
	afterBinder        func(buildCommand)
}

func buildGit(t *testing.T, root string, args ...string) string {
	t.Helper()
	c := exec.Command("git", append([]string{"-c", "core.fsmonitor=false", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null", "-C", root}, args...)...)
	c.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_AUTHOR_NAME=Sentinel", "GIT_AUTHOR_EMAIL=sentinel@example.invalid", "GIT_COMMITTER_NAME=Sentinel", "GIT_COMMITTER_EMAIL=sentinel@example.invalid")
	out, err := c.CombinedOutput()
	if err != nil {
		t.Fatal("fixture Git failed")
	}
	return strings.TrimSpace(string(out))
}
func newBuildHarness(t *testing.T) *buildHarness {
	t.Helper()
	cfg, _, home := testConfiguration(t)
	writeTestRecord(t, cfg)
	root := filepath.Join(home, "source")
	profiles := filepath.Join(home, "profiles")
	for _, p := range []string{root, profiles} {
		if err := os.Mkdir(p, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.invalid/sentinel\n\ngo 1.26.0\n\ntoolchain go1.27.3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profiles, "sentinel.json"), []byte(buildSentinel), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	buildGit(t, root, "init", "-q")
	buildGit(t, root, "add", ".")
	buildGit(t, root, "commit", "-qm", "sentinel")
	h := &buildHarness{cfg: cfg, root: root, home: home, commit: buildGit(t, root, "rev-parse", "HEAD"), options: buildOptions{buildTestCommitVersion, profiles, filepath.Join(home, "release")}}
	h.cfg.build = buildConfiguration{run: h.run, directory: root, getenv: func(string) string { return "" }, verify: func(_ string, target buildTarget, v, c string) error {
		if v != h.options.version || c != h.commit {
			t.Fatal("metadata verification lost version or commit")
		}
		if target != releaseTargets[0] && target != releaseTargets[1] {
			t.Fatal("unexpected target")
		}
		return nil
	}}
	return h
}
func successBuildEvidence() []byte {
	return []byte(`{"binder_sha256":"` + strings.Repeat("a", 64) + `","profiles":"google-gemini/personal@v1","compile":{"ok":true,"code":"ok"},"leak_count":0,"cleanup":{"raw_artifacts_removed":true,"private_root_removed":true}}` + "\n")
}
func commandOption(c buildCommand, name string) string {
	for i := 0; i+1 < len(c.arguments); i++ {
		if c.arguments[i] == name {
			return c.arguments[i+1]
		}
	}
	return ""
}
func (h *buildHarness) run(c buildCommand) (buildResult, error) {
	h.commands = append(h.commands, c)
	if c.executable == "git" {
		return runBuildCommand(c)
	}
	if filepath.Base(c.executable) == "go" {
		if c.arguments[0] == "env" {
			cache := ""
			for _, e := range c.environment {
				if strings.HasPrefix(e, "GOMODCACHE=") {
					cache = strings.TrimPrefix(e, "GOMODCACHE=")
				}
			}
			return buildResult{stdout: []byte("go1.27.3\n" + cache + "\n")}, nil
		}
		return buildResult{}, os.WriteFile(commandOption(c, "-o"), []byte("SENTINEL BINDER EXECUTABLE"), 0o755)
	}
	if filepath.Base(c.executable) == "w8binder" {
		if h.binderReply != nil {
			return h.binderReply(c)
		}
		if err := os.WriteFile(commandOption(c, "-output"), []byte("SENTINEL BOUND "+commandOption(c, "-goos")), 0o700); err != nil {
			return buildResult{}, err
		}
		if h.afterBinder != nil {
			h.afterBinder(c)
		}
		return buildResult{stdout: successBuildEvidence()}, nil
	}
	if len(c.arguments) == 2 && c.arguments[0] == "version" {
		return buildResult{stdout: []byte(fmt.Sprintf("{\n  \"schema_version\": 1,\n  \"version\": %q,\n  \"revision\": %q\n}\n", h.options.version, h.commit))}, nil
	}
	return buildResult{}, errors.New("unexpected child")
}
func (h *buildHarness) assertClean(t *testing.T, published bool) {
	t.Helper()
	entries, err := os.ReadDir(h.home)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".productrelease-") {
			t.Fatal("private workspace retained")
		}
	}
	_, err = os.Lstat(h.options.output)
	if published && err != nil || !published && !os.IsNotExist(err) {
		t.Fatal("unexpected publication state")
	}
}
func buildArgs(o buildOptions) []string {
	return []string{"build", "--version", o.version, "--profiles-dir", o.profiles, "--output-dir", o.output}
}
func TestBuildOrderEnvironmentAndOutputs(t *testing.T) {
	h := newBuildHarness(t)
	var output bytes.Buffer
	if err := run(buildArgs(h.options), &output, h.cfg); err != nil {
		t.Fatal(err)
	}
	if output.String() != "release artifacts built\n" {
		t.Fatal("unsafe success surface")
	}
	h.assertClean(t, true)
	entries, err := os.ReadDir(h.options.output)
	if err != nil || len(entries) != 4 {
		t.Fatal("package inventory mismatch")
	}
	rootInfo, _ := os.Stat(h.options.output)
	if rootInfo.Mode().Perm() != 0o700 {
		t.Fatal("release root mode")
	}
	for _, e := range entries {
		info, _ := e.Info()
		want := os.FileMode(0o644)
		if strings.HasPrefix(e.Name(), "w8ro-") {
			want = 0o755
		}
		if info.Mode().Perm() != want {
			t.Fatal("package file mode")
		}
	}
	raw, err := os.ReadFile(filepath.Join(h.options.output, "release-inventory.json"))
	if err != nil {
		t.Fatal(err)
	}
	var inventory releaseInventory
	if json.Unmarshal(raw, &inventory) != nil || inventory.Version != h.options.version || inventory.Commit != h.commit || len(inventory.Artifacts) != 2 {
		t.Fatal("inventory tuple mismatch")
	}
	if err := verifyBuildInventory(h.options.output, inventory); err != nil {
		t.Fatal(err)
	}
	binders := 0
	statuses := 0
	for _, c := range h.commands {
		keys := []string{}
		for _, e := range c.environment {
			k, _, _ := strings.Cut(e, "=")
			keys = append(keys, k)
			if strings.Contains(e, buildSentinel) {
				t.Fatal("profile entered environment")
			}
		}
		sort.Strings(keys)
		switch filepath.Base(c.executable) {
		case "git":
			if strings.Contains(strings.Join(c.arguments, " "), "status --porcelain=v1 --untracked-files=no") {
				statuses++
			}
			for _, forbidden := range []string{"push", "tag", "ls-remote", "fetch"} {
				for _, a := range c.arguments {
					if a == forbidden {
						t.Fatal("network or publication command")
					}
				}
			}
		case "go":
			want := []string{"CGO_ENABLED", "GOCACHE", "GOENV", "GOFLAGS", "GOMODCACHE", "GOPATH", "GOPROXY", "GOSUMDB", "GOTELEMETRY", "GOTMPDIR", "GOTOOLCHAIN", "GOVCS", "GOWORK", "HOME", "PATH", "TMPDIR"}
			sort.Strings(want)
			if !reflect.DeepEqual(keys, want) {
				t.Fatal("bootstrap environment changed")
			}
		case "w8binder":
			binders++
			if !reflect.DeepEqual(keys, []string{"GOMODCACHE", "GOPATH", "HOME", "PATH", "TMPDIR"}) {
				t.Fatal("binder environment changed")
			}
			if len(c.arguments) != 16 || commandOption(c, "-version") != h.options.version {
				t.Fatal("binder option boundary changed")
			}
		}
	}
	if binders != 2 || statuses != 2 {
		t.Fatal("missing target or clean bracket")
	}
}
func TestBuildRejectsArgumentsAndUnsafePaths(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"tracked", "untracked", "existing", "relative profiles", "relative output", "dev", "invalid version", "duplicate", "evidence", "symlink", "writable parent", "nonprivate parent", "CI", "GITHUB_ACTIONS", "dirty after", "changed commit", "metadata", "missing binary", "symlink binary", "bootstrap failure", "toolchain mismatch"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newBuildHarness(t)
			args := buildArgs(h.options)
			switch name {
			case "tracked":
				os.WriteFile(filepath.Join(h.root, "go.mod"), []byte("DIRTY SENTINEL"), 0o600)
			case "untracked":
				os.WriteFile(filepath.Join(h.root, "untracked"), []byte("DIRTY SENTINEL"), 0o600)
			case "existing":
				os.Mkdir(h.options.output, 0o700)
			case "relative profiles":
				args[4] = "relative"
			case "relative output":
				args[6] = "relative"
			case "dev":
				args[2] = "v0.0.0-dev"
			case "invalid version":
				args[2] = "1.0.0"
			case "duplicate":
				args = append(args, "--version", h.options.version)
			case "evidence":
				args = append(args, "--tags", "evidence")
			case "symlink":
				p := filepath.Join(h.home, "profile-link")
				os.Symlink(h.options.profiles, p)
				args[4] = p
			case "writable parent":
				parent := filepath.Join(h.home, "writable")
				os.Mkdir(parent, 0o700)
				os.Chmod(parent, 0o777)
				h.options.output = filepath.Join(parent, "release")
				args[6] = h.options.output
			case "nonprivate parent":
				os.Chmod(h.home, 0o755)
			case "CI", "GITHUB_ACTIONS":
				h.cfg.build.getenv = func(k string) string {
					if k == name {
						return "true"
					}
					return ""
				}
			case "dirty after":
				h.afterBinder = func(buildCommand) { os.WriteFile(filepath.Join(h.root, "dirty"), []byte(buildSentinel), 0o600) }
			case "changed commit":
				h.afterBinder = func(buildCommand) { buildGit(t, h.root, "commit", "--allow-empty", "-qm", "changed") }
			case "metadata":
				h.cfg.build.verify = func(string, buildTarget, string, string) error { return failure("build_metadata_invalid", nil) }
			case "missing binary":
				h.binderReply = func(buildCommand) (buildResult, error) { return buildResult{stdout: successBuildEvidence()}, nil }
			case "symlink binary":
				h.afterBinder = func(c buildCommand) {
					p := commandOption(c, "-output")
					os.Remove(p)
					os.Symlink(filepath.Join(h.root, "go.mod"), p)
				}
			case "bootstrap failure", "toolchain mismatch":
				h.cfg.build.run = func(c buildCommand) (buildResult, error) {
					if filepath.Base(c.executable) == "go" && (name == "toolchain mismatch" || c.arguments[0] == "build") {
						return buildResult{stdout: []byte(buildSentinel), stderr: []byte(buildSentinel)}, errors.New(buildSentinel)
					}
					return h.run(c)
				}
			}
			var output bytes.Buffer
			err := run(args, &output, h.cfg)
			if err == nil || output.Len() != 0 || strings.Contains(err.Error(), buildSentinel) {
				t.Fatal("rejection failed or leaked input")
			}

			expected := map[string]string{
				"tracked": "build_worktree_dirty", "untracked": "build_worktree_dirty", "existing": "build_output_exists",
				"relative profiles": "build_invalid_arguments", "relative output": "build_invalid_arguments", "dev": "build_invalid_arguments", "invalid version": "build_invalid_arguments", "duplicate": "build_invalid_arguments", "evidence": "build_invalid_arguments",
				"symlink": "build_profiles_invalid", "writable parent": "build_output_invalid", "nonprivate parent": "build_output_invalid", "CI": "build_owner_local_only", "GITHUB_ACTIONS": "build_owner_local_only",
				"dirty after": "build_worktree_dirty", "changed commit": "build_source_changed", "metadata": "build_metadata_invalid", "missing binary": "build_artifact_invalid", "symlink binary": "build_artifact_invalid", "bootstrap failure": "build_binder_compile_failed", "toolchain mismatch": "requires go1.27.3 first on PATH",
			}
			assertOperationCode(t, err, expected[name])
			if name == "existing" {
				entries, _ := os.ReadDir(h.options.output)
				if len(entries) != 0 {
					t.Fatal("existing directory changed")
				}
			} else {
				h.assertClean(t, false)
			}
		})
	}
}
func TestBuildBinderFailureCodes(t *testing.T) {
	t.Parallel()
	if len(binderCodes) != 14 {
		t.Fatal("closed code inventory changed")
	}
	for _, code := range binderCodes[1:] {
		t.Run(code, func(t *testing.T) {
			t.Parallel()
			h := newBuildHarness(t)
			h.binderReply = func(buildCommand) (buildResult, error) {
				raw := bytes.ReplaceAll(successBuildEvidence(), []byte(`"ok":true,"code":"ok"`), []byte(`"ok":false,"code":"`+code+`"`))
				return buildResult{raw, []byte("w8binder: " + code + "\n")}, errors.New(buildSentinel)
			}
			err := run(buildArgs(h.options), io.Discard, h.cfg)
			assertOperationCode(t, err, code)
			h.assertClean(t, false)
		})
	}
}
func TestBuildBinderEvidenceUnreadable(t *testing.T) {
	t.Parallel()
	raw := successBuildEvidence()
	cases := map[string][]byte{
		"missing": nil, "empty": {}, "oversized": bytes.Repeat([]byte("x"), 4097),
		"extra":              bytes.Replace(raw, []byte(`"profiles":`), []byte(`"extra":true,"profiles":`), 1),
		"reordered":          bytes.Replace(raw, []byte(`"compile":{"ok":true,"code":"ok"}`), []byte(`"compile":{"code":"ok","ok":true}`), 1),
		"unknown code":       bytes.Replace(raw, []byte(`"code":"ok"`), []byte(`"code":"binder_not_allowlisted"`), 1),
		"duplicate profiles": bytes.Replace(raw, []byte("google-gemini/personal@v1"), []byte("a/b@v1;a/b@v1"), 1),
		"unsorted profiles":  bytes.Replace(raw, []byte("google-gemini/personal@v1"), []byte("z/b@v1;a/b@v1"), 1),
		"bad profile":        bytes.Replace(raw, []byte("google-gemini/personal@v1"), []byte(buildSentinel), 1),
		"obsolete":           []byte("{\"schema_version\":1}\n"), "no LF": bytes.TrimSuffix(raw, []byte("\n")),
		"bad digest":    bytes.Replace(raw, []byte(strings.Repeat("a", 64)), []byte("A"), 1),
		"negative leak": bytes.Replace(raw, []byte(`"leak_count":0`), []byte(`"leak_count":-1`), 1),
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newBuildHarness(t)
			h.binderReply = func(buildCommand) (buildResult, error) {
				return buildResult{stdout: bytes.Clone(raw), stderr: []byte(buildSentinel)}, errors.New(buildSentinel)
			}
			err := run(buildArgs(h.options), io.Discard, h.cfg)
			assertOperationCode(t, err, "binder_evidence_unreadable")
			h.assertClean(t, false)
		})
	}
}
func TestBuildBinderEvidenceInconsistent(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"false success", "exit mismatch", "stderr", "failure stderr", "leak", "raw cleanup", "private cleanup", "null leak", "empty digest", "empty profiles"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			raw := successBuildEvidence()
			var err error
			var stderr []byte
			switch name {
			case "false success":
				raw = bytes.Replace(raw, []byte(`"ok":true`), []byte(`"ok":false`), 1)
			case "exit mismatch":
				err = errors.New(buildSentinel)
			case "stderr":
				stderr = []byte(buildSentinel)
			case "failure stderr":
				raw = bytes.Replace(raw, []byte(`"ok":true,"code":"ok"`), []byte(`"ok":false,"code":"binder_compile_failed"`), 1)
				err = errors.New(buildSentinel)
				stderr = []byte("w8binder: binder_cleanup_failed\n")
			case "leak":
				raw = bytes.Replace(raw, []byte(`"leak_count":0`), []byte(`"leak_count":1`), 1)
			case "raw cleanup":
				raw = bytes.Replace(raw, []byte(`"raw_artifacts_removed":true`), []byte(`"raw_artifacts_removed":false`), 1)
			case "private cleanup":
				raw = bytes.Replace(raw, []byte(`"private_root_removed":true`), []byte(`"private_root_removed":false`), 1)
			case "null leak":
				raw = bytes.Replace(raw, []byte(`"leak_count":0`), []byte(`"leak_count":null`), 1)
			case "empty digest":
				raw = bytes.Replace(raw, []byte(strings.Repeat("a", 64)), nil, 1)
			case "empty profiles":
				raw = bytes.Replace(raw, []byte("google-gemini/personal@v1"), nil, 1)
			}
			assertOperationCode(t, checkBinderEvidence(buildResult{raw, stderr}, err), "binder_evidence_inconsistent")
		})
	}
}
func FuzzBuildBinderEvidence(f *testing.F) {
	f.Add(successBuildEvidence())
	f.Add([]byte("{}\n"))
	f.Add([]byte("null"))
	f.Fuzz(func(t *testing.T, raw []byte) {
		e, err := parseBinderEvidence(raw)
		if err == nil {
			canonical, _ := json.Marshal(e)
			if !bytes.Equal(raw, append(canonical, '\n')) {
				t.Fatal("noncanonical evidence accepted")
			}
		}
	})
}
func TestBuildNoReplaceChecksumAndCleanup(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"racing output", "checksum corruption", "artifact corruption", "inventory write failure"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newBuildHarness(t)
			switch name {
			case "racing output":
				h.cfg.files.rename = func(fd int, from, to string) error {
					if to == filepath.Base(h.options.output) {
						if err := os.Mkdir(h.options.output, 0o700); err != nil {
							return err
						}
						os.WriteFile(filepath.Join(h.options.output, "sentinel"), []byte("EXISTING SENTINEL"), 0o600)
					}
					return renameNoReplace(fd, from, to)
				}
			case "checksum corruption", "artifact corruption":
				h.cfg.files.rename = func(fd int, from, to string) error {
					err := renameNoReplace(fd, from, to)
					if to == "SHA256SUMS" && err == nil {
						entries, _ := os.ReadDir(h.home)
						for _, e := range entries {
							if strings.HasPrefix(e.Name(), ".productrelease-staging-") {
								if name == "artifact corruption" {
									os.WriteFile(filepath.Join(h.home, e.Name(), releaseTargets[1].name), []byte("CORRUPTED SENTINEL BINARY"), 0o755)
								} else {
									os.WriteFile(filepath.Join(h.home, e.Name(), to), []byte("BAD SENTINEL CHECKSUM\n"), 0o644)
								}
							}
						}
					}
					return err
				}
			case "inventory write failure":
				h.cfg.files.write = func(*os.File, []byte) error { return errors.New(buildSentinel) }
			}
			if err := run(buildArgs(h.options), io.Discard, h.cfg); err == nil || strings.Contains(err.Error(), buildSentinel) {
				t.Fatal("publication failure lost")
			}
			if name == "racing output" {
				data, _ := os.ReadFile(filepath.Join(h.options.output, "sentinel"))
				if string(data) != "EXISTING SENTINEL" {
					t.Fatal("racing output overwritten")
				}
			} else {
				h.assertClean(t, false)
			}
		})
	}
}
func TestBuildCommandCaptureIsBounded(t *testing.T) {
	t.Parallel()
	c := buildCommand{executable: "/bin/sh", environment: []string{"PATH=/usr/bin:/bin"}, arguments: []string{"-c", "i=0; while [ $i -lt 5000 ]; do printf x; i=$((i+1)); done"}}
	r, err := runBuildCommand(c)
	defer r.clear()
	if err == nil || len(r.stdout) != 0 || len(r.stderr) != 0 {
		t.Fatal("oversized child output retained")
	}
}
func TestBuildBinaryRejectsInvalidMetadata(t *testing.T) {
	t.Parallel()
	_, _, home := testConfiguration(t)
	path := filepath.Join(home, "invalid")
	os.WriteFile(path, []byte("SENTINEL INVALID BINARY"), 0o700)
	assertOperationCode(t, verifyBuildBinary(path, releaseTargets[0], buildTestCommitVersion, strings.Repeat("a", 40)), "build_metadata_invalid")
	if runtime.GOOS == "darwin" {
		if err := verifyNativeBuild(func(buildCommand) (buildResult, error) { return buildResult{stdout: []byte(buildSentinel)}, nil }, home, nil, path, releaseTargets[0], buildTestCommitVersion, strings.Repeat("a", 40)); err == nil {
			t.Fatal("native mismatch accepted")
		}
	}
}

func TestBuildRecordedMetadata(t *testing.T) {
	t.Parallel()
	version, commit := buildTestCommitVersion, strings.Repeat("a", 40)
	flags := "-buildid= -X " + versionSymbol + "=" + version + " -X " + revisionSymbol + "=" + commit
	for _, name := range []string{"valid", "no flags", "wrong OS", "wrong arch", "CGO", "wrong version", "wrong commit", "duplicate symbol", "conflicting symbol", "duplicate setting"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			settings := []debug.BuildSetting{{Key: "GOOS", Value: "linux"}, {Key: "GOARCH", Value: "amd64"}, {Key: "CGO_ENABLED", Value: "0"}, {Key: "-ldflags", Value: flags}}
			switch name {
			case "no flags":
				settings = settings[:3]
			case "wrong OS":
				settings[0].Value = "darwin"
			case "wrong arch":
				settings[1].Value = "arm64"
			case "CGO":
				settings[2].Value = "1"
			case "wrong version":
				settings[3].Value = strings.Replace(flags, version, "v1.0.0", 1)
			case "wrong commit":
				settings[3].Value = strings.Replace(flags, commit, strings.Repeat("b", 40), 1)
			case "duplicate symbol":
				settings[3].Value += " -X " + versionSymbol + "=" + version
			case "conflicting symbol":
				settings[3].Value += " -X " + versionSymbol + "=v9.0.0"
			case "duplicate setting":
				settings = append(settings, settings[0])
			}
			recorded, err := checkBuildSettings(&debug.BuildInfo{Settings: settings}, releaseTargets[1], version, commit)
			if name == "valid" {
				if err != nil || !recorded {
					t.Fatal("valid metadata rejected")
				}
			} else if name == "no flags" {
				if err != nil || recorded {
					t.Fatal("missing flags did not select symbol fallback")
				}
			} else if err == nil {
				t.Fatal("invalid metadata accepted")
			}
		})
	}
}
func TestBuildSourceRejectsAmbientHiddenUntracked(t *testing.T) {
	t.Parallel()
	h := newBuildHarness(t)
	const name = "ambient-hidden.txt"
	os.WriteFile(filepath.Join(h.root, name), []byte("DIRTY SENTINEL"), 0o600)
	os.WriteFile(filepath.Join(h.root, ".git", "info", "exclude"), []byte(name+"\n"), 0o600)
	ignore := filepath.Join(h.home, "global-ignore")
	os.WriteFile(ignore, []byte(name+"\n"), 0o600)
	os.WriteFile(filepath.Join(h.home, ".gitconfig"), []byte("[core]\n\texcludesFile = "+ignore+"\n"), 0o600)
	if buildGit(t, h.root, "status", "--porcelain=v1", "--untracked-files=all") != "" {
		t.Fatal("fixture path not hidden")
	}
	_, err := inspectBuildSource(h.run, h.root)
	assertOperationCode(t, err, "build_worktree_dirty")
	h.assertClean(t, false)
}

func TestBuildSourceInspectionFailures(t *testing.T) {
	for _, name := range []string{"not a worktree", "status error", "ls-files error", "invalid commit", "module missing", "toolchain missing", "cache relative"} {
		t.Run(name, func(t *testing.T) {
			h := newBuildHarness(t)
			switch name {
			case "module missing":
				os.Remove(filepath.Join(h.root, "go.mod"))
				buildGit(t, h.root, "add", "-u")
				buildGit(t, h.root, "commit", "-qm", "remove module")
			case "toolchain missing":
				os.WriteFile(filepath.Join(h.root, "go.mod"), []byte("module example.invalid/sentinel\n"), 0o600)
				buildGit(t, h.root, "add", ".")
				buildGit(t, h.root, "commit", "-qm", "remove pin")
			case "cache relative":
				t.Setenv("GOMODCACHE", "relative")
			default:
				h.cfg.build.run = func(c buildCommand) (buildResult, error) {
					args := strings.Join(c.arguments, " ")
					if c.executable == "git" {
						if name == "not a worktree" && strings.Contains(args, "--show-toplevel") || name == "status error" && strings.Contains(args, "status --porcelain") || name == "ls-files error" && strings.Contains(args, "ls-files --others") {
							return buildResult{stderr: []byte(buildSentinel)}, errors.New(buildSentinel)
						}
						if name == "invalid commit" && strings.Contains(args, "HEAD^{commit}") {
							return buildResult{stdout: []byte("invalid\n")}, nil
						}
					}
					return h.run(c)
				}
			}
			err := run(buildArgs(h.options), io.Discard, h.cfg)
			want := "build_source_invalid"
			if name == "toolchain missing" {
				want = "build_toolchain_invalid"
			}
			if name == "cache relative" {
				want = "build_cache_unavailable"
			}
			assertOperationCode(t, err, want)
			h.assertClean(t, false)
		})
	}
	t.Run("pinnedBuildTool home fallback and injection", func(t *testing.T) {
		h := newBuildHarness(t)
		t.Setenv("GOMODCACHE", "")
		t.Setenv("GOPATH", "")
		t.Setenv("HOME", h.home)
		_, _, cache, err := pinnedBuildTool(h.root, nil)
		if err != nil || cache != filepath.Join(h.home, "go", "pkg", "mod") {
			t.Fatalf("nil homeDir fallback = %q, %v", cache, err)
		}
		injectedHome := filepath.Join(h.home, "injected")
		_, _, cache, err = pinnedBuildTool(h.root, func() (string, error) { return injectedHome, nil })
		if err != nil || cache != filepath.Join(injectedHome, "go", "pkg", "mod") {
			t.Fatalf("injected homeDir = %q, %v", cache, err)
		}
		_, _, _, err = pinnedBuildTool(h.root, func() (string, error) { return "", errors.New("sentinel home error") })
		assertOperationCode(t, err, "build_cache_unavailable")
		_, _, _, err = pinnedBuildTool(h.root, func() (string, error) { return "relative-home", nil })
		assertOperationCode(t, err, "build_cache_unavailable")
	})
}
func TestBuildBinderAndArtifactAdmission(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"missing binder", "symlink binder", "nonexecutable binder", "nonexecutable artifact", "hardlinked artifact"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newBuildHarness(t)
			if strings.Contains(name, "binder") {
				h.cfg.build.run = func(c buildCommand) (buildResult, error) {
					if filepath.Base(c.executable) == "go" && c.arguments[0] == "build" {
						path := commandOption(c, "-o")
						switch name {
						case "missing binder":
							return buildResult{}, nil
						case "symlink binder":
							return buildResult{}, os.Symlink(filepath.Join(h.root, "go.mod"), path)
						default:
							return buildResult{}, os.WriteFile(path, []byte("INVALID SENTINEL BINDER"), 0o600)
						}
					}
					return h.run(c)
				}
			} else {
				h.afterBinder = func(c buildCommand) {
					path := commandOption(c, "-output")
					if name == "nonexecutable artifact" {
						os.Chmod(path, 0o600)
					} else {
						os.Link(path, filepath.Join(h.home, "artifact-link"))
					}
				}
			}
			err := run(buildArgs(h.options), io.Discard, h.cfg)
			want := "build_artifact_invalid"
			if strings.Contains(name, "binder") {
				want = "build_binder_invalid"
			}
			assertOperationCode(t, err, want)
			h.assertClean(t, false)
		})
	}
}

func TestBuildCleanupFailureDoesNotMaskRootBuildError(t *testing.T) {
	t.Parallel()
	for _, targetDir := range []string{"task", "staging"} {
		t.Run(targetDir, func(t *testing.T) {
			t.Parallel()
			h := newBuildHarness(t)
			var lockedDir string
			var lockedParent string
			t.Cleanup(func() {
				if lockedDir != "" {
					_ = os.Chmod(lockedDir, 0o700)
				}
				if lockedParent != "" {
					_ = os.RemoveAll(lockedParent)
				}
			})
			h.cfg.build.verify = func(artifact string, _ buildTarget, _ string, _ string) error {
				parent := filepath.Dir(artifact)
				if targetDir == "task" {
					parent = ""
					entries, err := os.ReadDir(h.home)
					if err != nil {
						t.Fatal(err)
					}
					for _, entry := range entries {
						if strings.HasPrefix(entry.Name(), ".productrelease-task-") {
							parent = filepath.Join(h.home, entry.Name())
							break
						}
					}
					if parent == "" {
						t.Fatal("task directory not found")
					}
				}
				lockedParent = parent
				lockedDir = filepath.Join(parent, "unremovable")
				if err := os.Mkdir(lockedDir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(lockedDir, "child"), []byte("SENTINEL"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(lockedDir, 0o500); err != nil {
					t.Fatal(err)
				}
				return failure("build_metadata_invalid", nil)
			}
			err := run(buildArgs(h.options), io.Discard, h.cfg)
			assertOperationCode(t, err, "build_metadata_invalid")
			if os.Geteuid() != 0 {
				if _, statErr := os.Stat(lockedDir); statErr != nil {
					t.Fatalf("locked %s directory was unexpectedly removed: %v", targetDir, statErr)
				}
			}
		})
	}
}
