//go:build heavy

package version

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// Only the test-owned copy substitutes system paths; the production definition
// has no signing override, unsigned mode or host-check bypass.
func writeSigningFixture(t *testing.T, fixture buildDefinitionFixture) string {
	t.Helper()
	root := filepath.Dir(fixture.goPath)
	write := func(name, body string) {
		t.Helper()
		writeReleaseTestFile(t, root, name, []byte("#!/bin/sh\nset -eu\n"+body+"\n"), 0o700)
	}
	write("uname", "printf 'Darwin\\n'")
	write("stat", "case \"$2\" in %u) printf '0\\n' ;; %Lp) printf '755\\n' ;; *) exit 1 ;; esac")
	write("codesign_allocate", "exit 0")
	write("xcrun", "[ \"$*\" = '--find codesign_allocate' ] || exit 1\nprintf '%s\\n' "+strconv.Quote(filepath.Join(root, "codesign_allocate")))
	write("codesign", `case "$1" in
--force) action=sign ;;
--verify) action=verify ;;
*) exit 1 ;;
esac
printf '%s\n' "$@" > `+strconv.Quote(root)+`/"$action"-arguments
/usr/bin/env | /usr/bin/sort > `+strconv.Quote(root)+`/"$action"-environment`)
	definition := string(readReleaseTestFile(t, filepath.Join("..", "..", "scripts", "build-artifact")))
	for _, tool := range []string{"uname", "stat", "codesign", "codesign_allocate", "xcrun"} {
		variable := "darwin_" + tool
		if tool == "codesign_allocate" {
			variable = "darwin_allocate"
		}
		old := variable + "=/usr/bin/" + tool
		if strings.Count(definition, old) != 1 {
			t.Fatalf("system tool assignment %q is not unique", old)
		}
		definition = strings.Replace(definition, old, variable+"="+strconv.Quote(filepath.Join(root, tool)), 1)
	}
	path := filepath.Join(root, "build-artifact")
	writeReleaseTestFile(t, root, "build-artifact", []byte(definition), 0o700)
	return path
}

func assertSigningCalls(t *testing.T, fixture buildDefinitionFixture) {
	t.Helper()
	root := filepath.Dir(fixture.goPath)
	arguments := string(readReleaseTestFile(t, filepath.Join(root, "sign-arguments")))
	lines := strings.Split(strings.TrimSuffix(arguments, "\n"), "\n")
	if len(lines) != 7 {
		t.Fatalf("signing arguments = %q", arguments)
	}
	staged := lines[len(lines)-1]
	want := "--force\n--sign\n-\n--identifier\nw8ro\n--timestamp=none\n" + staged + "\n"
	// Six fixed arguments precede the private staged file.
	if arguments != want || !strings.HasPrefix(staged, filepath.Join(fixture.temporaryPath, ".w8ro-sign.")) || filepath.Base(staged) != "w8ro" {
		t.Fatalf("signing arguments = %q", arguments)
	}
	if got := string(readReleaseTestFile(t, filepath.Join(root, "verify-arguments"))); got != "--verify\n--strict\n"+staged+"\n" {
		t.Fatalf("verification arguments = %q", got)
	}
	for _, action := range []string{"sign", "verify"} {
		environment := string(readReleaseTestFile(t, filepath.Join(root, action+"-environment")))
		values := map[string]string{}
		for _, line := range strings.Split(strings.TrimSpace(environment), "\n") {
			key, value, ok := strings.Cut(line, "=")
			if !ok {
				t.Fatalf("invalid signing environment: %q", line)
			}
			// A shell fixture may add these itself after env -i.
			if key != "PWD" && key != "SHLVL" && key != "_" {
				values[key] = value
			}
		}
		want := map[string]string{"PATH": "/usr/bin:/bin", "HOME": filepath.Join(fixture.temporaryPath, "home"), "TMPDIR": fixture.temporaryPath, "CODESIGN_ALLOCATE": filepath.Join(root, "codesign_allocate")}
		if len(values) != len(want) {
			t.Fatalf("ambient signing environment escaped: %q", environment)
		}
		for key, value := range want {
			if values[key] != value {
				t.Fatalf("signing environment %s = %q, want %q", key, values[key], value)
			}
		}
	}
}

func normalizeBuildOutput(arguments string) string {
	lines := strings.Split(arguments, "\n")
	for i := 1; i < len(lines); i++ {
		if lines[i-1] == "-o" {
			lines[i] = "<output>"
		}
	}
	return strings.Join(lines, "\n")
}

func TestDarwinArtifactSigningFailsClosed(t *testing.T) {
	parallelVersionTest(t)
	for _, test := range []struct {
		name, tool, body, code string
		mutation               string
		compiled               bool
	}{
		{name: "signed"},
		{name: "hardlinked allocator", mutation: "hardlink"},
		{name: "ambient env replacement", mutation: "poison env"},
		{name: "wrong host", tool: "uname", body: "printf 'Linux\\n'", code: "darwin_host_required"},
		{name: "missing signer", mutation: "missing", code: "darwin_signing_tool_unavailable"},
		{name: "symlink signer", mutation: "symlink", code: "darwin_signing_tool_unavailable"},
		{name: "nonexecutable signer", mutation: "nonexecutable", code: "darwin_signing_tool_unavailable"},
		{name: "nonroot tool", tool: "stat", body: "printf '501\\n'", code: "darwin_signing_tool_unavailable"},
		{name: "group writable tool", tool: "stat", body: "case \"$2\" in %u) echo 0 ;; %Lp) echo 775 ;; esac", code: "darwin_signing_tool_unavailable"},
		{name: "other writable tool", tool: "stat", body: "case \"$2\" in %u) echo 0 ;; %Lp) echo 757 ;; esac", code: "darwin_signing_tool_unavailable"},
		{name: "missing developer tools", tool: "xcrun", body: "exit 1", code: "darwin_developer_tools_unavailable"},
		{name: "invalid developer tool", tool: "xcrun", body: "printf '/nonexistent/SENTINEL\\n'", code: "darwin_developer_tools_unavailable"},
		{name: "compiler failure", mutation: "compiler", code: "darwin_build_failed", compiled: true},
		{name: "signer failure", tool: "codesign", body: "exit 1", code: "darwin_signing_failed", compiled: true},
		{name: "verification failure", tool: "codesign", body: "[ \"$1\" != --verify ]", code: "darwin_signature_invalid", compiled: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newBuildDefinitionFixture(t, "go9.9.9")
			root := filepath.Dir(fixture.goPath)
			if test.tool != "" {
				writeReleaseTestFile(t, root, test.tool, []byte("#!/bin/sh\nset -eu\n"+test.body+"\n"), 0o700)
			}
			signer := filepath.Join(root, "codesign")
			switch test.mutation {
			case "missing", "symlink":
				if err := os.Remove(signer); err != nil {
					t.Fatal(err)
				}
				if test.mutation == "symlink" {
					if err := os.Symlink(fixture.goPath, signer); err != nil {
						t.Fatal(err)
					}
				}
			case "nonexecutable":
				if err := os.Chmod(signer, 0o600); err != nil {
					t.Fatal(err)
				}
			case "hardlink":
				if err := os.Link(filepath.Join(root, "codesign_allocate"), filepath.Join(root, "allocator-link")); err != nil {
					t.Fatal(err)
				}
			case "compiler":
				source := string(readReleaseTestFile(t, fixture.goPath))
				source = strings.Replace(source, ": > \"$output\"", ": > \"$output\"\nexit 1", 1)
				writeReleaseTestFile(t, root, "go", []byte(source), 0o700)
			case "poison env":
				source := string(readReleaseTestFile(t, fixture.goPath))
				path := strconv.Quote(filepath.Join(root, "env"))
				poison := "printf '#!/bin/sh\\nexit 99\\n' > " + path + "\n/bin/chmod 755 " + path
				source = strings.Replace(source, "/bin/chmod 755 \"$output\"", "/bin/chmod 755 \"$output\"\n"+poison, 1)
				writeReleaseTestFile(t, root, "go", []byte(source), 0o700)
			}
			command := exec.Command(fixture.definitionPath, buildDefinitionArguments(fixture, "darwin", "arm64", "v8.0")...)
			command.Env = append(os.Environ(), "PATH="+root+":/usr/bin:/bin", "CODESIGN_ALLOCATE=/SENTINEL", "DEVELOPER_DIR=/SENTINEL", "SIGNING_SENTINEL=untrusted")
			output, err := command.CombinedOutput()
			if test.code == "" {
				if err != nil || len(output) != 0 {
					t.Fatalf("signing failed: %v: %s", err, output)
				}
				assertSigningCalls(t, fixture)
				if _, err := os.Stat(fixture.outputPath); err != nil {
					t.Fatal("verified artifact not copied", err)
				}
			} else {
				var exit *exec.ExitError
				if !errors.As(err, &exit) || exit.ExitCode() != 1 || string(output) != "w8ro build artifact: "+test.code+"\n" {
					t.Fatalf("rejection: %v: %q", err, output)
				}
				if _, err := os.Lstat(fixture.outputPath); !os.IsNotExist(err) {
					t.Fatal("unverified bytes reached the output path")
				}
				_, err = os.Stat(fixture.argumentCapture)
				if test.compiled != (err == nil) {
					t.Fatalf("compiler reached = %t, want %t", err == nil, test.compiled)
				}
			}
			residue, err := filepath.Glob(filepath.Join(fixture.temporaryPath, ".w8ro-sign.*"))
			if err != nil || len(residue) != 0 {
				t.Fatalf("signing workspace retained: %v/%v", residue, err)
			}
		})
	}
}

func TestLinuxArtifactDoesNotRequireDarwinTools(t *testing.T) {
	parallelVersionTest(t)
	fixture := newBuildDefinitionFixture(t, "go9.9.9")
	root := filepath.Dir(fixture.goPath)
	for _, name := range []string{"uname", "stat", "codesign", "codesign_allocate", "xcrun"} {
		writeReleaseTestFile(t, root, name, []byte("#!/bin/sh\nexit 99\n"), 0o700)
	}
	runBuildDefinitionTarget(t, fixture.definitionPath, fixture, "linux", "amd64", "")
	for _, name := range []string{"sign-arguments", "verify-arguments"} {
		if _, err := os.Stat(filepath.Join(root, name)); !os.IsNotExist(err) {
			t.Fatal("Linux build reached a signer")
		}
	}
}

func runDarwinReleaseBuild(t *testing.T, directory string, environment []string, definition string, args ...string) bool {
	t.Helper()
	command := exec.Command(definition, args...)
	command.Dir, command.Env = directory, environment
	output, err := command.CombinedOutput()
	if runtime.GOOS != "darwin" {
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 1 || string(output) != "w8ro build artifact: darwin_host_required\n" {
			t.Fatalf("non-darwin host rejection: %v: %q", err, output)
		}
		for i := 1; i < len(args); i++ {
			if args[i-1] == "--output" {
				if _, err := os.Stat(args[i]); !os.IsNotExist(err) {
					t.Fatal("rejected host published an artifact")
				}
			}
		}
		return false
	}
	if err != nil {
		t.Fatalf("darwin release build: %v: %s", err, output)
	}
	for i := 1; i < len(args); i++ {
		if args[i-1] != "--output" {
			continue
		}
		artifact := args[i]
		runReleaseTestCommand(t, directory, environment, "/usr/bin/codesign", "--verify", "--strict", artifact)
		metadata := runReleaseTestCommand(t, directory, environment, "/usr/bin/codesign", "-dv", artifact)
		if !strings.Contains(metadata, "\nIdentifier=w8ro\n") || !strings.Contains(metadata, "\nSignature=adhoc\n") {
			t.Fatalf("darwin signature = %s", metadata)
		}
	}
	return true
}
