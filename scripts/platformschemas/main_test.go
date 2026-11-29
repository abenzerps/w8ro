package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const fixtureRevision = "0790d9f593ad30c940ed93b5872a8cf6d6f3cf8c"

// The test executable is also a stub interpreter: ordinary tests never need
// Python, Node or either installed platform, including subprocess isolation.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "--version" {
		io.WriteString(os.Stdout, "stub-runtime v1\n")
		os.Exit(0)
	}
	if len(os.Args) > 1 && os.Args[1] == "-I" {
		cwd, err := os.Getwd()
		if err != nil || cwd != os.Getenv("HOME") || cwd != os.Getenv("TMPDIR") || os.Getenv("W8RO_SENTINEL_SECRET") != "" {
			os.Exit(3)
		}
		b, err := io.ReadAll(os.Stdin)
		if err != nil || string(b) != "{}" {
			os.Exit(4)
		}
		io.WriteString(os.Stdout, `{"isolated":true}`)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestRuntimeProcessIsolation(t *testing.T) {
	t.Setenv("W8RO_SENTINEL_SECRET", "PUBLIC TEST SENTINEL")
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if testing.CoverMode() != "" {
		// executeRuntime deliberately clears the environment. The instrumented
		// stub still needs a coverage directory before its init hooks run, or
		// their warning contaminates the exact --version output. Use only the
		// disposable runtime TMPDIR, never the parent's coverage environment.
		wrapper := filepath.Join(t.TempDir(), "coverage-runtime")
		quoted := "'" + strings.ReplaceAll(executable, "'", "'\\''") + "'"
		script := "#!/bin/sh\nexport GOCOVERDIR=\"$TMPDIR\"\nexec " + quoted + " \"$@\"\n"
		if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		executable = wrapper
	}
	b, version, err := executeRuntime(context.Background(), options{Platform: "hermes", Runtime: executable}, "ignored by Go stub", []byte(`{}`))
	if err != nil || string(b) != `{"isolated":true}` || version != "stub-runtime v1" {
		t.Fatal("runtime isolation", err)
	}
}

func fixtureOptions(t *testing.T) options {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(root, "source")
	for name, data := range map[string]string{
		"package.json":         `{"version":"2026.7.1-2"}`,
		"dist/build-info.json": `{"version":"2026.7.1-2","commit":"` + fixtureRevision + `"}`,
		"dist/schema.js":       "const parameters = {};", "LICENSE": "PUBLIC TEST SENTINEL LICENSE\n",
		"node_modules/@openclaw/ai/package.json": "{}", "node_modules/@openclaw/ai/dist/schema.mjs": "",
		"node_modules/typebox/package.json": "{}", "node_modules/typebox/license": "PUBLIC TEST SENTINEL LICENSE\n",
		"node_modules/@openclaw/ai/LICENSE":     "PUBLIC TEST SENTINEL LICENSE\n",
		"node_modules/typebox/build/schema.mjs": "",
	} {
		p := filepath.Join(source, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(data), 0644); err != nil {
			t.Fatal(err)
		}
	}
	return options{Platform: "openclaw", Source: source, Revision: "0790d9f", Out: filepath.Join(root, "archive"), Runtime: filepath.Join(root, "stub-runtime")}
}
func stubRuntime(t *testing.T) runtimeRunner {
	t.Helper()
	return func(_ context.Context, o options, helper string, input []byte) ([]byte, string, error) {
		var request helperInput
		if json.Unmarshal(input, &request) != nil || request.Revision != fixtureRevision || helper != openclawHelper || request.Files["LICENSE"] == "" {
			t.Fatal("runtime input provenance")
		}
		return []byte(`{"schemas":[{"name":"fixture_tool","kind":"builtin","source":"dist/schema.js","parameters":{"type":"object","properties":{"z":{"default":1.2300e+5},"a":{"description":"λ <&>"}}}}],"used":["dist/schema.js"]}`), "stub-runtime v1", nil
	}
}
func TestMaintainerGenerationCanonicalAndProvenance(t *testing.T) {
	o := fixtureOptions(t)
	var summary bytes.Buffer
	if err := run(context.Background(), o, stubRuntime(t), &summary); err != nil {
		t.Fatal(err)
	}
	first, err := os.ReadFile(filepath.Join(o.Out, "schemas.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(first), "{\n  \"source_revision\":") || !bytes.Contains(first, []byte("1.2300e+5")) || !bytes.Contains(first, []byte("λ <&>")) || bytes.Index(first, []byte(`"a"`)) > bytes.Index(first, []byte(`"z"`)) {
		t.Fatal("canonical writing contract")
	}
	var manifest provenance
	b, _ := os.ReadFile(filepath.Join(o.Out, "manifest.json"))
	if json.Unmarshal(b, &manifest) != nil || manifest.Revision != fixtureRevision || manifest.Version != "2026.7.1-2" || manifest.Runtime != filepath.Base(o.Runtime) || manifest.RuntimeVersion != "stub-runtime v1" || manifest.Sources["dist/schema.js"] != digest([]byte("const parameters = {};")) {
		t.Fatal("manifest provenance")
	}
	home, _ := os.UserHomeDir()
	if bytes.Contains(b, []byte(`"/`)) || (home != "" && bytes.Contains(b, []byte(home))) {
		t.Fatal("manifest exposes an absolute runtime path")
	}
	if err := run(context.Background(), o, stubRuntime(t), io.Discard); err == nil || err.Error() != "platformschemas_output_exists" {
		t.Fatal("overwrite was not rejected")
	}
	second := o
	second.Out += "-second"
	if err := run(context.Background(), second, stubRuntime(t), io.Discard); err != nil {
		t.Fatal(err)
	}
	again, _ := os.ReadFile(filepath.Join(second.Out, "schemas.json"))
	if !bytes.Equal(first, again) {
		t.Fatal("independent generation differs")
	}
	verify := o
	verify.Verify = o.Out
	verify.Out = ""
	if err := run(context.Background(), verify, stubRuntime(t), io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(o.Source, "dist/schema.js"), []byte("changed source"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := run(context.Background(), verify, stubRuntime(t), io.Discard); err == nil || err.Error() != "platformschemas_archive_mismatch" {
		t.Fatal("source hash mismatch was not rejected")
	}
}
func TestMaintainerRejectsInvalidBinding(t *testing.T) {
	for name, change := range map[string]func(*options){
		"revision": func(o *options) { o.Revision = "fffffff" },
		"version": func(o *options) {
			if err := os.WriteFile(filepath.Join(o.Source, "package.json"), []byte(`{"version":"other"}`), 0644); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			o := fixtureOptions(t)
			change(&o)
			called := false
			err := run(context.Background(), o, func(context.Context, options, string, []byte) ([]byte, string, error) {
				called = true
				return nil, "", nil
			}, io.Discard)
			if err == nil || err.Error() != "platformschemas_revision_mismatch" || called {
				t.Fatal("unbound runtime invoked", err)
			}
		})
	}
	for _, args := range [][]string{nil, {"--platform", "other"}, {"--unexpected"}, {"--platform", "openclaw", "--source", "relative", "--revision", "0790d9f", "--runtime", "/runtime", "--out", "/out"}} {
		if _, err := parseOptions(args); err == nil {
			t.Fatal("invalid arguments accepted")
		}
	}
}
func TestMaintainerRejectsSourceEscape(t *testing.T) {
	o := fixtureOptions(t)
	for _, rel := range []string{"../LICENSE", "/etc/passwd", "dist/../../LICENSE", "dist\\schema.js"} {
		if _, err := readSource(o.Source, rel); err == nil {
			t.Fatal("escape accepted", rel)
		}
	}
	if err := os.Symlink(filepath.Join(o.Source, "LICENSE"), filepath.Join(o.Source, "dist/link.js")); err != nil {
		t.Fatal(err)
	}
	if _, err := readSource(o.Source, "dist/link.js"); err == nil {
		t.Fatal("symlink accepted")
	}
	called := false
	err := run(context.Background(), o, func(context.Context, options, string, []byte) ([]byte, string, error) {
		called = true
		return nil, "", nil
	}, io.Discard)
	if err == nil || err.Error() != "platformschemas_source_escape" || called {
		t.Fatal("symlink corpus invoked runtime", err)
	}
}
func TestMaintainerDifferenceAndNumbers(t *testing.T) {
	parse := func(raw string) any {
		var v any
		if decode([]byte(raw), &v) != nil {
			t.Fatal("invalid fixture")
		}
		return v
	}
	a := record{Name: "changed", Parameters: parse(`{"b":2,"a":1.0000000000000000001}`)}
	b := a
	b.Parameters = parse(`{"a":1.0000000000000000002,"b":2}`)
	got := difference([]record{a, {Name: "removed"}}, []record{b, {Name: "added"}})
	if got != "added=added removed=removed changed=changed" {
		t.Fatal(got)
	}
	b.Parameters = parse(`{"a":1.0000000000000000001,"b":2}`)
	if difference([]record{a}, []record{b}) != "added= removed= changed=" {
		t.Fatal("map order changed summary")
	}
	if decode([]byte(`{} {}`), new(any)) == nil {
		t.Fatal("trailing JSON accepted")
	}
}

func TestNewRevisionProducesSeparateArchiveAndSummary(t *testing.T) {
	o := fixtureOptions(t)
	if err := run(context.Background(), o, stubRuntime(t), io.Discard); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(filepath.Join(o.Out, "schemas.json"))
	if err != nil {
		t.Fatal(err)
	}
	next := o
	next.Previous = o.Out
	next.Out += "-new-revision"
	next.Revision = strings.Repeat("b", 40)
	build := `{"version":"2026.7.1-2","commit":"` + next.Revision + `"}`
	if err := os.WriteFile(filepath.Join(o.Source, "dist/build-info.json"), []byte(build), 0644); err != nil {
		t.Fatal(err)
	}
	var summary bytes.Buffer
	err = run(context.Background(), next, func(_ context.Context, _ options, _ string, input []byte) ([]byte, string, error) {
		var request helperInput
		if json.Unmarshal(input, &request) != nil || request.Revision != next.Revision {
			t.Fatal("new revision not bound")
		}
		return []byte(`{"schemas":[{"name":"fixture_tool","kind":"builtin","source":"dist/schema.js","parameters":{"type":"object"}},{"name":"added","kind":"builtin","source":"dist/schema.js","parameters":{}}],"used":["dist/schema.js"]}`), "stub-runtime v1", nil
	}, &summary)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(summary.String(), "added=added removed= changed=fixture_tool\n") {
		t.Fatal(summary.String())
	}
	after, err := os.ReadFile(filepath.Join(o.Out, "schemas.json"))
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("previous archive mutated")
	}
	var got archive
	b, err := os.ReadFile(filepath.Join(next.Out, "schemas.json"))
	if err != nil || decode(b, &got) != nil || got.Revision != next.Revision {
		t.Fatal("new archive revision")
	}
}
