package app

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const expectedHelp = `w8ro

Usage:
  w8ro <command> [arguments]

Commands:
  install   Install or repair the current binary and background service
  update    Check for or install a verified product update
  uninstall Remove w8ro and optionally delete accounts and settings
  setup     Set up accounts, platforms, and the service
  account   Manage accounts
  api-key   Manage API keys
  models    Manage the model catalog
  quota     Inspect and refresh quota
  gateway   Run and inspect the gateway
  platform  Manage platform connections
  service   Manage the service
  doctor    Check the system, local state and updates
  version   Show version
  help      Show help

Flags:
  -h, --help     Show help
      --version  Show version

Run 'w8ro <command> --help' for details.
`

const expectedUnknownCommand = `w8ro: unknown_command
Run 'w8ro help' for usage.
`

func TestRunHelp(t *testing.T) {
	descriptors := []PlatformDescriptor{
		{ID: "hermes"},
		{ID: "openclaw"},
	}
	tests := []struct {
		name string
		args []string
	}{
		{name: "no args"},
		{name: "help", args: []string{"help"}},
		{name: "short help", args: []string{"-h"}},
		{name: "long help", args: []string{"--help"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertRun(t, tt.args, 0, expectedHelp, "", descriptors...)
		})
	}
}

func TestRunHelpDoesNotDependOnDescriptors(t *testing.T) {
	for _, descriptors := range [][]PlatformDescriptor{nil, {}, {{ID: "SENTINEL_NOT_A_PUBLIC_PLATFORM"}}} {
		assertRun(t, []string{"help"}, 0, expectedHelp, "", descriptors...)
	}
}

func TestRunVersion(t *testing.T) {
	for _, args := range [][]string{{"version"}, {"--version"}} {
		assertRun(t, args, 0, "w8ro v0.0.0-dev\nrevision dev\n", "")
	}
}

func TestRunVersionJSONReportsExactSchema(t *testing.T) {
	assertRun(t, []string{"version", "--json"}, 0, `{
  "schema_version": 1,
  "version": "v0.0.0-dev",
  "revision": "dev"
}
`, "")
	for _, args := range [][]string{
		{"version", "--json", "extra"},
		{"version", "--json=1"},
		{"--version", "--json"},
	} {
		assertRun(t, args, 2, "", "w8ro: invalid_arguments\nRun 'w8ro version --help' for usage.\n")
	}
}

func TestRunInvalidUsage(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{name: "unknown command", args: []string{"does-not-exist"}},
		{name: "unknown flag", args: []string{"--unknown"}},
		{name: "unsupported short version", args: []string{"-v"}},
		{name: "help extra", args: []string{"help", "extra"}},
		{name: "version extra", args: []string{"version", "extra"}},
		{name: "long help extra", args: []string{"--help", "extra"}},
		{name: "long version extra", args: []string{"--version", "extra"}},
		{name: "secret-like unknown", args: []string{"TOKEN_SENTINEL_DO_NOT_ECHO"}},
		{name: "control characters", args: []string{"bad\n\x1b[31m"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			expected := expectedUnknownCommand
			if tt.args[0] == "version" || tt.args[0] == "--version" {
				expected = "w8ro: invalid_arguments\nRun 'w8ro version --help' for usage.\n"
			}
			if tt.args[0] == "--help" {
				expected = "w8ro: invalid_arguments\nRun 'w8ro --help' for usage.\n"
			}
			assertRun(t, tt.args, 2, "", expected)
		})
	}
}

func TestRunRejectsNilWriters(t *testing.T) {
	t.Run("nil stdout", func(t *testing.T) {
		var stderr bytes.Buffer
		if code := Run([]string{"help"}, nil, &stderr, nil); code != 1 {
			t.Fatalf("Run() exit = %d, want 1", code)
		}
		if stderr.Len() != 0 {
			t.Fatalf("stderr = %q, want empty", stderr.String())
		}
	})

	t.Run("nil stderr", func(t *testing.T) {
		var stdout bytes.Buffer
		if code := Run([]string{"does-not-exist"}, &stdout, nil, nil); code != 1 {
			t.Fatalf("Run() exit = %d, want 1", code)
		}
		if stdout.Len() != 0 {
			t.Fatalf("stdout = %q, want empty", stdout.String())
		}
	})
}

func TestRunHandlesWriterFailures(t *testing.T) {
	for _, args := range [][]string{{"help"}, {"version"}} {
		var stderr bytes.Buffer
		if code := Run(args, failingWriter{}, &stderr, nil); code != 1 {
			t.Fatalf("Run() exit = %d, want 1", code)
		}
		if stderr.Len() != 0 {
			t.Fatalf("stderr = %q, want empty", stderr.String())
		}
	}

	var stdout bytes.Buffer
	if code := Run([]string{"does-not-exist"}, &stdout, failingWriter{}, nil); code != 1 {
		t.Fatalf("Run() exit = %d, want 1", code)
	}
	if stdout.Len() != 0 {
		t.Fatalf("stdout = %q, want empty", stdout.String())
	}

	var stderr bytes.Buffer
	if code := Run([]string{"help"}, shortWriter{}, &stderr, nil); code != 1 {
		t.Fatalf("Run() exit = %d, want 1", code)
	}
	if stderr.Len() != 0 {
		t.Fatalf("stderr = %q, want empty", stderr.String())
	}
}

func assertRun(t *testing.T, args []string, wantCode int, wantStdout, wantStderr string, descriptors ...PlatformDescriptor) {
	t.Helper()
	var stdout, stderr bytes.Buffer

	if code := Run(args, &stdout, &stderr, nil, descriptors...); code != wantCode {
		t.Fatalf("Run() exit = %d, want %d", code, wantCode)
	}
	if stdout.String() != wantStdout {
		t.Fatalf("stdout = %q, want %q", stdout.String(), wantStdout)
	}
	if stderr.String() != wantStderr {
		t.Fatalf("stderr = %q, want %q", stderr.String(), wantStderr)
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) {
	return 0, errors.New("write failed")
}

type shortWriter struct{}

func (shortWriter) Write(value []byte) (int, error) {
	return len(value) - 1, nil
}

// Each golden block locks the exact help text for every spelling of help, and
// writer failures must not fall through to an operational path.
func TestCommandHelpContractMatrix(t *testing.T) {
	golden := loadCLIHelpGolden(t)
	paths := []string{"", "install", "update", "uninstall", "account", "account add", "account reauth", "account enable", "account disable", "account delete", "account prefer", "account list", "api-key", "api-key create", "api-key list", "api-key delete", "models", "models list", "models refresh", "quota", "quota show", "quota refresh", "gateway", "gateway serve", "gateway status", "platform", "platform inspect", "platform setup", "platform status", "platform repair", "platform remove", "service", "service install", "service start", "service stop", "service restart", "service status", "service uninstall", "setup", "doctor", "version", "help"}
	if len(golden) != len(paths) {
		t.Fatalf("golden help entry count = %d, want %d", len(golden), len(paths))
	}
	for _, path := range paths {
		t.Run(path, func(t *testing.T) {
			want, ok := golden[path]
			if !ok {
				t.Fatalf("missing golden help block for %q", path)
			}
			if CommandHelp(path) != want {
				t.Fatalf("help differs from golden: %q != %q", CommandHelp(path), want)
			}
			words := strings.Fields(path)
			forms := [][]string{append(append([]string{}, words...), "--help"), append(append([]string{}, words...), "-h"), append([]string{"help"}, words...)}
			if path == "" {
				forms = append(forms, nil)
			}
			if commandGroup(path) {
				forms = append(forms, words)
			}
			for _, args := range forms {
				var out, errout bytes.Buffer
				code, handled := HandleHelp(args, &out, &errout)
				if !handled || code != 0 || out.String() != want || errout.Len() != 0 {
					t.Fatalf("%q = %d/%t/%q/%q", args, code, handled, out.String(), errout.String())
				}
				for _, n := range []int{0, 7} {
					w := &cliContractWriter{limit: n}
					errout.Reset()
					code, handled = HandleHelp(args, w, &errout)
					if !handled || code != 1 || w.String() != want[:n] || errout.Len() != 0 {
						t.Fatalf("writer failure %q = %d/%q/%q", args, code, w.String(), errout.String())
					}
				}
			}
		})
	}
}

func loadCLIHelpGolden(t *testing.T) map[string]string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "cli_help.golden"))
	if err != nil {
		t.Fatalf("read testdata/cli_help.golden: %v", err)
	}
	blocks := make(map[string]string)
	remaining := string(raw)
	for len(remaining) > 0 {
		if strings.HasPrefix(remaining, "\n") {
			remaining = remaining[1:]
			continue
		}
		header, afterHeader, ok := strings.Cut(remaining, "\n")
		if !ok {
			t.Fatalf("unterminated golden header %q", remaining)
		}
		label, hasPrefix := strings.CutPrefix(header, "--- help: ")
		label, hasSuffix := strings.CutSuffix(label, " ---")
		if !hasPrefix || !hasSuffix || strings.TrimSpace(label) != label || label == "" {
			t.Fatalf("unexpected golden header %q", header)
		}
		body, afterEnd, ok := strings.Cut(afterHeader, "--- end ---\n")
		if !ok {
			t.Fatalf("unterminated golden help block %q", label)
		}
		path := label
		if path == "root" {
			path = ""
		}
		if _, dup := blocks[path]; dup {
			t.Fatalf("duplicate golden help block %q", label)
		}
		blocks[path] = body
		remaining = afterEnd
	}
	if len(blocks) == 0 {
		t.Fatal("testdata/cli_help.golden contains no help blocks")
	}
	return blocks
}

type cliContractWriter struct {
	bytes.Buffer
	limit int
}

func (w *cliContractWriter) Write(p []byte) (int, error) {
	n := min(w.limit, len(p))
	w.Buffer.Write(p[:n])
	return n, errors.New("SENTINEL_WRITE_FAILURE")
}

func (w *cliContractWriter) WriteString(s string) (int, error) { return w.Write([]byte(s)) }

func TestRootUsageRoutingAndWriteFailures(t *testing.T) {
	for _, c := range []struct {
		args    []string
		path    string
		unknown bool
	}{
		{[]string{"SENTINEL_UNKNOWN"}, "", true}, {[]string{"help", "SENTINEL_UNKNOWN"}, "", true},
		{[]string{"version", "extra"}, "version", false}, {[]string{"--version", "--help"}, "version", false},
		{[]string{"--help", "extra"}, "", false}, {[]string{"help", "account", "SENTINEL_UNKNOWN"}, "account", false},
		{[]string{"help", "account", "list", "extra"}, "account list", false}, {[]string{"help", "help", "extra"}, "help", false},
		{[]string{"help", "-h", "extra"}, "help", false}, {[]string{"help", "--help", "extra"}, "help", false},
	} {
		command := "w8ro"
		if c.path != "" {
			command += " " + c.path
		}
		want := "w8ro: invalid_arguments\nRun '" + command + " --help' for usage.\n"
		if c.unknown {
			want = "w8ro: unknown_command\nRun 'w8ro help' for usage.\n"
		}
		var out, errout bytes.Buffer
		if code := Run(c.args, &out, &errout, nil); code != 2 || out.Len() != 0 || errout.String() != want {
			t.Fatalf("%q = %d/%q/%q", c.args, code, out.String(), errout.String())
		}
		for _, n := range []int{0, 8} {
			out.Reset()
			w := &cliContractWriter{limit: n}
			if code := Run(c.args, &out, w, nil); code != 1 || out.Len() != 0 || w.String() != want[:n] {
				t.Fatal("usage write failure did not stop")
			}
		}
	}
}

func FuzzCLIHelpPositions(f *testing.F) {
	for _, s := range []string{"", "--help", "account\x00list\x00-h", "help\x00platform\x00setup", "api-key\x00create\x00--name\x00--help", "--version\x00--help", "help\x00UNKNOWN", "update\x00--help", "update\x00--rollback\x00--help", "update\x00--check\x00--rollback", "help\x00update", "install\x00-h", "uninstall\x00--help", "help\x00uninstall", "uninstall\x00--purge"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		args := strings.Split(s, "\x00")
		if s == "" {
			args = nil
		}
		var out, errout bytes.Buffer
		code, handled := HandleHelp(args, &out, &errout)
		if !handled {
			if out.Len() != 0 || errout.Len() != 0 {
				t.Fatal("unclaimed invocation wrote output")
			}
			return
		}
		if code == 0 {
			found := false
			for _, path := range []string{"", "install", "update", "uninstall", "setup", "account", "account add", "account reauth", "account enable", "account disable", "account delete", "account prefer", "account list", "api-key", "api-key create", "api-key list", "api-key delete", "models", "models list", "models refresh", "quota", "quota show", "quota refresh", "gateway", "gateway serve", "gateway status", "platform", "platform inspect", "platform setup", "platform status", "platform repair", "platform remove", "service", "service install", "service start", "service stop", "service restart", "service status", "service uninstall", "doctor", "version", "help"} {
				if out.String() == CommandHelp(path) {
					found = true
					break
				}
			}
			if !found || errout.Len() != 0 {
				t.Fatal("help produced noncanonical output")
			}
		} else if code != 2 || out.Len() != 0 || !strings.HasPrefix(errout.String(), "w8ro: ") || strings.Count(errout.String(), "\n") != 2 {
			t.Fatal("usage output is not bounded two-line output")
		}
	})
}
