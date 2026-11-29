// Command platformschemas maintains offline, source-derived platform schema archives.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

//go:embed hermes.py
var hermesHelper string

//go:embed openclaw.mjs
var openclawHelper string

type options struct{ Platform, Source, Revision, Out, Previous, Runtime, Verify string }
type record struct {
	Kind       string `json:"kind"`
	Name       string `json:"name"`
	Source     string `json:"source"`
	Parameters any    `json:"parameters"`
}
type archive struct {
	Revision string   `json:"source_revision"`
	Schemas  []record `json:"schemas"`
}
type helperInput struct {
	Files    map[string]string `json:"files"`
	Revision string            `json:"revision"`
}
type helperOutput struct {
	Schemas []record `json:"schemas"`
	Raw     []record `json:"raw_schemas"`
	Used    []string `json:"used"`
}
type provenance struct {
	Platform       string            `json:"platform"`
	Version        string            `json:"version"`
	Revision       string            `json:"source_revision"`
	Runtime        string            `json:"runtime_path"`
	RuntimeVersion string            `json:"runtime_version"`
	HelperSHA256   string            `json:"helper_sha256"`
	Sources        map[string]string `json:"source_sha256"`
}
type runtimeRunner func(context.Context, options, string, []byte) ([]byte, string, error)

func main() {
	o, err := parseOptions(os.Args[1:])
	if err == nil {
		err = run(context.Background(), o, executeRuntime, os.Stdout)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
func fail(code string) error { return errors.New("platformschemas_" + code) }
func parseOptions(args []string) (options, error) {
	var o options
	f := flag.NewFlagSet("platformschemas", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	f.StringVar(&o.Platform, "platform", "", "")
	f.StringVar(&o.Source, "source", "", "")
	f.StringVar(&o.Revision, "revision", "", "")
	f.StringVar(&o.Out, "out", "", "")
	f.StringVar(&o.Previous, "previous", "", "")
	f.StringVar(&o.Runtime, "runtime", "", "")
	f.StringVar(&o.Verify, "verify", "", "")
	if f.Parse(args) != nil || f.NArg() != 0 {
		return o, fail("arguments_invalid")
	}
	if err := validateOptions(o); err != nil {
		return o, err
	}
	return o, nil
}
func validateOptions(o options) error {
	if o.Platform != "hermes" && o.Platform != "openclaw" {
		return fail("platform_invalid")
	}
	if !regexp.MustCompile(`^[0-9a-f]{7,40}$`).MatchString(o.Revision) {
		return fail("revision_invalid")
	}
	if o.Platform == "hermes" && len(o.Revision) != 40 {
		return fail("revision_invalid")
	}
	if !filepath.IsAbs(o.Source) || !filepath.IsAbs(o.Runtime) || (o.Out == "") == (o.Verify == "") {
		return fail("arguments_invalid")
	}
	for _, p := range []string{o.Out, o.Verify, o.Previous} {
		if p != "" && !filepath.IsAbs(p) {
			return fail("arguments_invalid")
		}
	}
	return nil
}

// readSource refuses symlinks at every component, including the explicit root.
func readSource(root, rel string) ([]byte, error) {
	if !filepath.IsLocal(filepath.FromSlash(rel)) || strings.Contains(rel, "\\") {
		return nil, fail("source_escape")
	}
	p := filepath.Clean(root)
	for q := p; ; q = filepath.Dir(q) {
		s, e := os.Lstat(q)
		if e != nil || s.Mode()&os.ModeSymlink != 0 {
			return nil, fail("source_escape")
		}
		if filepath.Dir(q) == q {
			break
		}
	}
	for _, part := range strings.Split(rel, "/") {
		p = filepath.Join(p, part)
		s, e := os.Lstat(p)
		if e != nil {
			return nil, fail("source_missing")
		}
		if s.Mode()&os.ModeSymlink != 0 {
			return nil, fail("source_escape")
		}
	}
	s, e := os.Stat(p)
	if e != nil || !s.Mode().IsRegular() || s.Size() > 32<<20 {
		return nil, fail("source_invalid")
	}
	b, e := os.ReadFile(p)
	if e != nil {
		return nil, fail("source_unreadable")
	}
	return b, nil
}
func safeDirectory(dir string) error {
	for p := dir; ; p = filepath.Dir(p) {
		s, err := os.Lstat(p)
		if err != nil || !s.IsDir() || s.Mode()&os.ModeSymlink != 0 {
			return fail("source_escape")
		}
		if filepath.Dir(p) == p {
			return nil
		}
	}
}
func gitRead(ctx context.Context, root string, args ...string) ([]byte, error) {
	a := append([]string{"--no-replace-objects", "-c", "core.fsmonitor=false", "-C", root}, args...)
	c := exec.CommandContext(ctx, "/usr/bin/git", a...)
	c.Env = []string{"PATH=/usr/bin:/bin", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_OPTIONAL_LOCKS=0", "GIT_NO_LAZY_FETCH=1"}
	b, e := c.Output()
	if e != nil {
		return nil, fail("revision_unavailable")
	}
	return b, nil
}
func loadSources(ctx context.Context, o options) (map[string]string, string, string, error) {
	if e := safeDirectory(o.Source); e != nil {
		return nil, "", "", e
	}
	files := map[string]string{}
	add := func(rel string) error {
		b, e := readSource(o.Source, rel)
		if e == nil {
			files[rel] = string(b)
		}
		return e
	}
	if o.Platform == "hermes" {
		head, e := gitRead(ctx, o.Source, "rev-parse", "HEAD")
		if e != nil {
			return nil, "", "", e
		}
		if strings.TrimSpace(string(head)) != o.Revision {
			return nil, "", "", fail("revision_mismatch")
		}
		list, e := gitRead(ctx, o.Source, "ls-tree", "-r", "--name-only", o.Revision, "--", "toolsets.py", "pyproject.toml", "LICENSE", "tools")
		if e != nil {
			return nil, "", "", e
		}
		for _, rel := range strings.Split(strings.TrimSpace(string(list)), "\n") {
			if rel != "LICENSE" && rel != "pyproject.toml" && rel != "toolsets.py" && !strings.HasSuffix(rel, ".py") {
				continue
			}
			if e := add(rel); e != nil {
				return nil, "", "", e
			}
			blob, e := gitRead(ctx, o.Source, "cat-file", "blob", o.Revision+":"+rel)
			if e != nil {
				return nil, "", "", e
			}
			if string(blob) != files[rel] {
				return nil, "", "", fail("source_revision_mismatch")
			}
		}
		v, e := gitRead(ctx, o.Source, "describe", "--tags", "--abbrev=0", o.Revision)
		if e != nil || !regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+\n$`).Match(v) {
			return nil, "", "", fail("version_missing")
		}
		return files, strings.TrimPrefix(strings.TrimSpace(string(v)), "v"), o.Revision, nil
	}
	for _, rel := range []string{"package.json", "dist/build-info.json", "LICENSE"} {
		if e := add(rel); e != nil {
			return nil, "", "", e
		}
	}
	var pkg struct {
		Version string `json:"version"`
	}
	var build struct {
		Version string `json:"version"`
		Commit  string `json:"commit"`
	}
	if json.Unmarshal([]byte(files["package.json"]), &pkg) != nil || json.Unmarshal([]byte(files["dist/build-info.json"]), &build) != nil || pkg.Version == "" || pkg.Version != build.Version || !regexp.MustCompile(`^[0-9a-f]{40}$`).MatchString(build.Commit) || !strings.HasPrefix(build.Commit, o.Revision) {
		return nil, "", "", fail("revision_mismatch")
	}
	for _, dir := range []string{"dist", "node_modules/@openclaw/ai/dist", "node_modules/typebox/build"} {
		err := filepath.WalkDir(filepath.Join(o.Source, dir), func(p string, d os.DirEntry, e error) error {
			if e != nil {
				return fail("source_missing")
			}
			if d.Type()&os.ModeSymlink != 0 {
				return fail("source_escape")
			}
			if d.IsDir() {
				if p != filepath.Join(o.Source, dir) && dir != "node_modules/typebox/build" {
					return filepath.SkipDir
				}
				return nil
			}
			if strings.HasSuffix(p, ".js") || strings.HasSuffix(p, ".mjs") {
				rel, e := filepath.Rel(o.Source, p)
				if e != nil {
					return e
				}
				return add(filepath.ToSlash(rel))
			}
			return nil
		})
		if err != nil {
			return nil, "", "", err
		}
	}
	for _, rel := range []string{"node_modules/typebox/package.json", "node_modules/typebox/license", "node_modules/@openclaw/ai/package.json", "node_modules/@openclaw/ai/LICENSE"} {
		if e := add(rel); e != nil {
			return nil, "", "", e
		}
	}
	return files, pkg.Version, build.Commit, nil
}
func decode(data []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	if d.Decode(v) != nil {
		return fail("json_invalid")
	}
	var extra any
	if d.Decode(&extra) != io.EOF {
		return fail("json_invalid")
	}
	return nil
}
func canonical(v any) ([]byte, error) {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	e.SetIndent("", "  ")
	if e.Encode(v) != nil {
		return nil, fail("json_invalid")
	}
	return b.Bytes(), nil
}
func digest(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }
func run(ctx context.Context, o options, runner runtimeRunner, w io.Writer) error {
	if e := validateOptions(o); e != nil {
		return e
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if o.Out != "" {
		if _, e := os.Lstat(o.Out); !errors.Is(e, os.ErrNotExist) {
			return fail("output_exists")
		}
		if e := safeDirectory(filepath.Dir(o.Out)); e != nil {
			return fail("output_unsafe")
		}
		if rel, e := filepath.Rel(o.Source, o.Out); e != nil || rel == "." || filepath.IsLocal(rel) {
			return fail("output_overlaps_source")
		}
	}
	files, version, revision, e := loadSources(ctx, o)
	if e != nil {
		return e
	}
	helper := hermesHelper
	if o.Platform == "openclaw" {
		helper = openclawHelper
	}
	input, _ := json.Marshal(helperInput{Files: files, Revision: revision})
	output, runtimeVersion, e := runner(ctx, o, helper, input)
	if e != nil {
		return e
	}
	var result helperOutput
	if e := decode(output, &result); e != nil {
		return e
	}
	if len(result.Schemas) == 0 || len(result.Used) == 0 {
		return fail("extraction_empty")
	}
	meta := provenance{Platform: o.Platform, Version: version, Revision: revision, Runtime: filepath.Base(o.Runtime), RuntimeVersion: runtimeVersion, HelperSHA256: digest([]byte(helper)), Sources: map[string]string{}}
	mandatory := []string{"LICENSE"}
	if o.Platform == "hermes" {
		mandatory = append(mandatory, "pyproject.toml")
	} else {
		mandatory = append(mandatory, "package.json", "dist/build-info.json")
	}
	for _, rel := range append(result.Used, mandatory...) {
		b, ok := files[rel]
		if !ok {
			return fail("source_escape")
		}
		meta.Sources[rel] = digest([]byte(b))
	}
	products := map[string][]byte{}
	for name, records := range map[string][]record{"schemas.json": result.Schemas, "raw_schemas.json": result.Raw} {
		if len(records) == 0 {
			continue
		}
		seen := map[string]bool{}
		for _, r := range records {
			if r.Name == "" || seen[r.Name] || r.Kind == "" || files[strings.Split(r.Source, "::")[0]] == "" {
				return fail("inventory_invalid")
			}
			if _, ok := r.Parameters.(map[string]any); !ok {
				return fail("schema_invalid")
			}
			seen[r.Name] = true
			source := strings.Split(r.Source, "::")[0]
			meta.Sources[source] = digest([]byte(files[source]))
		}
		products[name], e = canonical(archive{revision, records})
		if e != nil {
			return e
		}
	}
	products["manifest.json"], e = canonical(meta)
	if e != nil {
		return e
	}
	products["LICENSE"] = []byte(files["LICENSE"])
	if o.Platform == "openclaw" {
		for name, rel := range map[string]string{"LICENSE.typebox": "node_modules/typebox/license", "LICENSE.ai": "node_modules/@openclaw/ai/LICENSE"} {
			products[name] = []byte(files[rel])
			meta.Sources[rel] = digest(products[name])
		}
		products["manifest.json"], e = canonical(meta)
		if e != nil {
			return e
		}
	}
	if o.Previous != "" {
		b, e := readSource(o.Previous, "schemas.json")
		if e != nil {
			return fail("previous_invalid")
		}
		var old archive
		if decode(b, &old) != nil {
			return fail("previous_invalid")
		}
		fmt.Fprintln(w, difference(old.Schemas, result.Schemas))
	}
	if o.Verify != "" {
		for name, want := range products {
			got, e := readSource(o.Verify, name)
			if e != nil || !bytes.Equal(got, want) {
				return fail("archive_mismatch")
			}
		}
		fmt.Fprintf(w, "verified %s %s %s schemas=%d raw=%d\n", o.Platform, version, revision, len(result.Schemas), len(result.Raw))
		return nil
	}
	if e := os.Mkdir(o.Out, 0755); e != nil { //nolint:gosec // This public executable or directory needs execution/traversal and contains no credentials.
		return fail("output_create")
	}
	for name, b := range products {
		if e := os.WriteFile(filepath.Join(o.Out, name), b, 0644); e != nil { //nolint:gosec // Generated public schemas/checksums remain readable and contain no credentials.
			return fail("output_write")
		}
	}
	fmt.Fprintf(w, "generated %s %s %s schemas=%d raw=%d\n", o.Platform, version, revision, len(result.Schemas), len(result.Raw))
	return nil
}
func difference(old, next []record) string {
	a, b := map[string]string{}, map[string]string{}
	for _, r := range old {
		x, _ := canonical(r.Parameters)
		a[r.Name] = string(x)
	}
	for _, r := range next {
		x, _ := canonical(r.Parameters)
		b[r.Name] = string(x)
	}
	added, removed, changed := []string{}, []string{}, []string{}
	for n, v := range b {
		if p, ok := a[n]; !ok {
			added = append(added, n)
		} else if p != v {
			changed = append(changed, n)
		}
	}
	for n := range a {
		if _, ok := b[n]; !ok {
			removed = append(removed, n)
		}
	}
	sort.Strings(added)
	sort.Strings(removed)
	sort.Strings(changed)
	return fmt.Sprintf("added=%s removed=%s changed=%s", strings.Join(added, ","), strings.Join(removed, ","), strings.Join(changed, ","))
}
func executeRuntime(ctx context.Context, o options, helper string, input []byte) ([]byte, string, error) {
	if s, e := os.Stat(o.Runtime); e != nil || !s.Mode().IsRegular() || s.Mode()&0111 == 0 {
		return nil, "", fail("runtime_unavailable")
	}
	tmp, e := os.MkdirTemp("", "w8ro-platformschemas-")
	if e != nil {
		return nil, "", fail("temporary_directory")
	}
	defer func(path string) { _ = os.RemoveAll(path) }(tmp)
	tmp, e = filepath.EvalSymlinks(tmp)
	if e != nil {
		return nil, "", fail("temporary_directory")
	}
	env := []string{"HOME=" + tmp, "TMPDIR=" + tmp, "PATH=/usr/bin:/bin", "LANG=C.UTF-8", "PYTHONDONTWRITEBYTECODE=1"}
	version := exec.CommandContext(ctx, o.Runtime, "--version")
	version.Dir = tmp
	version.Env = env
	v, e := version.CombinedOutput()
	if e != nil {
		return nil, "", fail("runtime_unavailable")
	}
	args := []string{"-I", "-S", "-c", helper}
	if o.Platform == "openclaw" {
		args = []string{"--experimental-vm-modules", "--input-type=module", "-e", helper}
	}
	c := exec.CommandContext(ctx, o.Runtime, args...)
	c.Dir = tmp
	c.Env = env
	c.Stdin = bytes.NewReader(input)
	var stderr bytes.Buffer
	c.Stderr = &stderr
	b, e := c.Output()
	if e != nil {
		return nil, "", fail("extraction_failed")
	}
	return b, strings.TrimSpace(string(v)), nil
}
