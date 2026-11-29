package scripts

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"
)

const (
	userDocMaxTitleRunes       = 48
	userDocMaxDescriptionRunes = 72
)

var expectedUserDocFiles = []string{
	"README.md",
	"accounts.md",
	"api-keys.md",
	"api.md",
	"cli.json",
	"cli.md",
	"compatibility.md",
	"files.md",
	"install.md",
	"models.md",
	"quick-start.md",
	"quota.md",
	"routing.md",
	"service.md",
	"terminal-interface.md",
	"tools/hermes-agent.md",
	"tools/openai-compatible.md",
	"tools/openclaw.md",
	"tools/opencode.md",
	"troubleshooting.md",
	"update-and-uninstall.md",
}

var (
	userDocHTMLPattern          = regexp.MustCompile(`<[A-Za-z/!][^>]*>`)
	userDocPlaceholderPattern   = regexp.MustCompile(`\b(?i:todo|tbd|lorem)\b`)
	userDocMultiSentencePattern = regexp.MustCompile(`[.!?]\s+\S`)
)

func TestUserDocsInventoryAndModes(t *testing.T) {
	parallelScriptTest(t)

	root := markdownRepositoryRoot(t)
	userRoot := filepath.Join(root, "docs", "user")
	if rootInfo, statErr := os.Lstat(userRoot); statErr != nil {
		t.Fatalf("lstat docs/user: %v", statErr)
	} else if rootInfo.Mode()&os.ModeSymlink != 0 || !rootInfo.IsDir() {
		t.Fatalf("docs/user must be a real directory")
	}

	var found []string
	err := filepath.WalkDir(userRoot, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == userRoot {
			return nil
		}
		if !utf8.ValidString(path) {
			return fmt.Errorf("non-UTF-8 path: %q", path)
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(userRoot, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("symlink is not allowed: %s", rel)
		}
		if info.IsDir() {
			if rel != "tools" {
				return fmt.Errorf("unexpected directory: %s", rel)
			}
			return nil
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("non-regular file: %s", rel)
		}
		if info.Mode().Perm()&0o111 != 0 {
			return fmt.Errorf("file must not be executable: %s (%#o)", rel, info.Mode().Perm())
		}
		found = append(found, rel)
		return nil
	})
	if err != nil {
		t.Fatalf("walk docs/user: %v", err)
	}
	slices.Sort(found)
	if !slices.Equal(found, expectedUserDocFiles) {
		t.Fatalf("docs/user file set mismatch:\ngot:  %v\nwant: %v", found, expectedUserDocFiles)
	}

	out, err := exec.Command("git", "-C", root, "ls-files", "-s", "--", "docs/user").Output()
	if err != nil {
		t.Fatalf("git ls-files -s docs/user: %v", err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 4 {
			t.Fatalf("unexpected git ls-files line: %q", line)
		}
		if fields[0] != "100644" {
			t.Fatalf("git mode for %s = %s, want 100644", fields[3], fields[0])
		}
	}
}

func TestUserDocsStructureAndContent(t *testing.T) {
	parallelScriptTest(t)

	root := markdownRepositoryRoot(t)
	userRoot := filepath.Join(root, "docs", "user")
	if rootInfo, statErr := os.Lstat(userRoot); statErr != nil {
		t.Fatalf("lstat docs/user: %v", statErr)
	} else if rootInfo.Mode()&os.ModeSymlink != 0 || !rootInfo.IsDir() {
		t.Fatalf("docs/user must be a real directory")
	}

	cliRaw, err := os.ReadFile(filepath.Join(userRoot, "cli.json"))
	if err != nil {
		t.Fatalf("read docs/user/cli.json: %v", err)
	}
	if err := validateProviderExclusion(string(cliRaw)); err != nil {
		t.Fatalf("docs/user/cli.json: %v", err)
	}
	cliAnchors := extractCLIReferenceAnchors(cliRaw)

	pages := make(map[string]string, len(expectedUserDocFiles))
	anchorsByFile := make(map[string]map[string]struct{}, len(expectedUserDocFiles))
	for _, rel := range expectedUserDocFiles {
		if !strings.HasSuffix(rel, ".md") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(userRoot, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("read docs/user/%s: %v", rel, err)
		}
		content := string(raw)
		pages[rel] = content
		anchorSource := content
		if rel != "README.md" {
			if _, body, fmErr := validateUserDocFrontMatter(content); fmErr == nil {
				anchorSource = body
			}
		}
		anchorsByFile[rel] = extractMarkdownAnchors(anchorSource)
	}

	if err := validateCLIMarkdownAnchors(anchorsByFile["cli.md"], cliAnchors); err != nil {
		t.Errorf("docs/user/cli.md: %v", err)
	}

	seenDescriptions := make(map[string]string, len(pages))
	for _, rel := range expectedUserDocFiles {
		if !strings.HasSuffix(rel, ".md") {
			continue
		}
		content := pages[rel]
		if err := validateProviderExclusion(content); err != nil {
			t.Errorf("docs/user/%s: %v", rel, err)
		}
		if rel == "README.md" {
			if err := validateUserDocsReadme(content); err != nil {
				t.Errorf("docs/user/README.md: %v", err)
			}
		} else {
			meta, body, err := validateUserDocFrontMatter(content)
			if err != nil {
				t.Errorf("docs/user/%s: %v", rel, err)
			} else {
				if first, dup := seenDescriptions[meta.description]; dup {
					t.Errorf("docs/user/%s duplicates description from %s: %q", rel, first, meta.description)
				} else {
					seenDescriptions[meta.description] = rel
				}
				if err := validateUserDocBody(body); err != nil {
					t.Errorf("docs/user/%s: %v", rel, err)
				}
			}
			if rel == "install.md" {
				if err := validateInstallPageRequirements(content); err != nil {
					t.Errorf("docs/user/install.md: %v", err)
				}
			}
		}
		if err := validateUserDocLinks(rel, content, nil, anchorsByFile); err != nil {
			t.Errorf("docs/user/%s: %v", rel, err)
		}
	}
}

func TestUserDocsCLIReferenceSchema(t *testing.T) {
	parallelScriptTest(t)

	root := markdownRepositoryRoot(t)
	raw, err := os.ReadFile(filepath.Join(root, "docs", "user", "cli.json"))
	if err != nil {
		t.Fatalf("read docs/user/cli.json: %v", err)
	}
	if err := validateUserDocsCLIJSON(raw); err != nil {
		t.Fatalf("validate docs/user/cli.json: %v", err)
	}
}

func TestUserDocsValidationFixtures(t *testing.T) {
	parallelScriptTest(t)

	validPage := "---\ntitle: Sample page\ndescription: Explain one specific task cleanly.\n---\n\nLead paragraph.\n\n## First task\n\nBody text.\n"
	validAnchors := map[string]map[string]struct{}{
		"sample.md": extractMarkdownAnchors(validPage),
		"other.md":  {"section": {}},
		"cli.md":    {"commands": {}, "install": {}, "account-add": {}},
	}
	validFiles := map[string]struct{}{
		"sample.md": {},
		"other.md":  {},
		"cli.json":  {},
		"cli.md":    {},
	}
	validCLI := map[string]struct{}{
		"install":     {},
		"account-add": {},
	}

	if _, body, err := validateUserDocFrontMatter(validPage); err != nil {
		t.Fatalf("valid front matter rejected: %v", err)
	} else if err := validateUserDocBody(body); err != nil {
		t.Fatalf("valid body rejected: %v", err)
	}
	if err := validateUserDocLinks("sample.md", validPage+"See [Other](other.md#section) and [Add](cli.md#account-add) and [Privacy](https://w8ro.com/privacy/).\n", validFiles, validAnchors); err != nil {
		t.Fatalf("valid links rejected: %v", err)
	}
	if err := validateCLIMarkdownAnchors(validAnchors["cli.md"], validCLI); err != nil {
		t.Fatalf("valid cli.md anchors rejected: %v", err)
	}
	if err := validateCLIMarkdownAnchors(map[string]struct{}{"install": {}, "account-add": {}}, validCLI); err == nil {
		t.Error("cli.md anchors missing commands unexpectedly passed")
	}
	if err := validateCLIMarkdownAnchors(map[string]struct{}{"commands": {}, "install": {}}, validCLI); err == nil {
		t.Error("cli.md anchors missing action anchor unexpectedly passed")
	}
	if err := validateCLIMarkdownAnchors(map[string]struct{}{"commands": {}, "install": {}, "account-add": {}, "extra": {}}, validCLI); err == nil {
		t.Error("cli.md anchors with unexpected extra anchor passed")
	}

	badFrontMatters := []struct {
		name    string
		content string
	}{
		{"missing front matter", "## Task\n\nBody.\n"},
		{"extra key", "---\ntitle: One\ndescription: Single sentence.\nsection: guides\n---\n\n## Task\n\nText.\n"},
		{"title too long", fmt.Sprintf("---\ntitle: %s\ndescription: Single sentence.\n---\n\n## Task\n\nText.\n", strings.Repeat("a", userDocMaxTitleRunes+1))},
		{"description too long", fmt.Sprintf("---\ntitle: Short\ndescription: %s.\n---\n\n## Task\n\nText.\n", strings.Repeat("a", userDocMaxDescriptionRunes))},
		{"description multiple sentences", "---\ntitle: Short\ndescription: First sentence. Second sentence.\n---\n\n## Task\n\nText.\n"},
		{"description missing punctuation", "---\ntitle: Short\ndescription: Missing trailing period\n---\n\n## Task\n\nText.\n"},
		{"quoted multiline description", "---\ntitle: Short\ndescription: |\n  Multi line\n---\n\n## Task\n\nText.\n"},
	}
	for _, tc := range badFrontMatters {
		if _, _, err := validateUserDocFrontMatter(tc.content); err == nil {
			t.Errorf("fixture %q unexpectedly passed front matter validation", tc.name)
		}
	}

	badBodies := []struct {
		name string
		body string
	}{
		{"empty body", "\n  \n"},
		{"h1 heading", "\n# Top Heading\n\n## Sub\n\nText.\n"},
		{"h4 heading", "\n## Top\n\n#### Deep\n\nText.\n"},
		{"raw html anchor", "\n## Verify\n\n<a id=\"verify\"></a>\nText.\n"},
		{"markdown image", "\n## Diagram\n\n![alt](diagram.png)\n"},
		{"placeholder TODO", "\n## Task\n\nTODO fill this in.\n"},
		{"placeholder TBD", "\n## Task\n\nSupport TBD.\n"},
		{"placeholder lorem", "\n## Task\n\nLorem ipsum dolor.\n"},
	}
	for _, tc := range badBodies {
		if err := validateUserDocBody(tc.body); err == nil {
			t.Errorf("fixture %q unexpectedly passed body validation", tc.name)
		}
	}

	badLinks := []struct {
		name    string
		content string
	}{
		{"root relative link", "[Privacy](/privacy/)\n"},
		{"outside docs/user", "[Releasing](../RELEASING.md)\n"},
		{"missing target file", "[Missing](missing.md)\n"},
		{"missing markdown anchor", "[Broken](other.md#missing)\n"},
		{"bare cli.json link", "[CLI](cli.json)\n"},
		{"cli.json anchor link", "[Add](cli.json#account-add)\n"},
		{"missing cli.md anchor", "[Unknown](cli.md#unknown)\n"},
	}
	for _, tc := range badLinks {
		if err := validateUserDocLinks("sample.md", tc.content, validFiles, validAnchors); err == nil {
			t.Errorf("fixture %q unexpectedly passed link validation", tc.name)
		}
	}

	validInstall := "## Requirements\n\n- macOS 13 or later on Apple silicon.\n- Ubuntu 24.04 LTS or later on x86_64. Other Linux distributions are not tested.\n- Other item.\n"
	if err := validateInstallPageRequirements(validInstall); err != nil {
		t.Fatalf("valid install requirements rejected: %v", err)
	}
	if err := validateInstallPageRequirements(validInstall + "\n## Connect an account\n\nNope.\n"); err == nil {
		t.Error("install.md with Connect an account heading unexpectedly passed")
	}
	if err := validateInstallPageRequirements("## Requirements\n\n- Linux x86_64 with systemd.\n"); err == nil {
		t.Error("install.md without required OS lines unexpectedly passed")
	}
	if err := validateInstallPageRequirements("## Requirements\n\n- macOS 13 or later on Apple silicon.\n- Ubuntu 24.04 on x86_64. Other Linux distributions are not tested.\n"); err == nil {
		t.Error("install.md with narrowed Ubuntu requirement unexpectedly passed")
	}
	if err := validateProviderExclusion("Use Antigravity for sign-in.\n"); err == nil {
		t.Error("forbidden provider branding unexpectedly passed")
	}
	if err := validateUserDocsCLIJSON([]byte(`{"description":"Forbidden root","commands":[]}`)); err == nil {
		t.Error("cli.json with root description unexpectedly passed")
	}
}

type userDocFrontMatter struct {
	title       string
	description string
}

func validateUserDocFrontMatter(content string) (userDocFrontMatter, string, error) {
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	if len(lines) < 4 || lines[0] != "---" {
		return userDocFrontMatter{}, "", fmt.Errorf("missing opening YAML front matter delimiter")
	}
	end := -1
	for i := 1; i < len(lines); i++ {
		if lines[i] == "---" {
			end = i
			break
		}
	}
	if end < 0 {
		return userDocFrontMatter{}, "", fmt.Errorf("missing closing YAML front matter delimiter")
	}

	values := make(map[string]string, 2)
	for _, line := range lines[1:end] {
		if strings.TrimSpace(line) == "" {
			return userDocFrontMatter{}, "", fmt.Errorf("blank line inside front matter")
		}
		if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
			return userDocFrontMatter{}, "", fmt.Errorf("indented line inside front matter: %q", line)
		}
		key, val, ok := strings.Cut(line, ":")
		if !ok || strings.TrimSpace(key) != key {
			return userDocFrontMatter{}, "", fmt.Errorf("invalid front matter entry %q", line)
		}
		if key != "title" && key != "description" {
			return userDocFrontMatter{}, "", fmt.Errorf("unexpected front matter key %q", key)
		}
		if _, dup := values[key]; dup {
			return userDocFrontMatter{}, "", fmt.Errorf("duplicate front matter key %q", key)
		}
		if !strings.HasPrefix(val, " ") {
			return userDocFrontMatter{}, "", fmt.Errorf("front matter key %q requires a single space before value", key)
		}
		trimmed := val[1:]
		if trimmed == "" || strings.TrimSpace(trimmed) != trimmed {
			return userDocFrontMatter{}, "", fmt.Errorf("front matter key %q must be a non-empty single-line string", key)
		}
		if strings.HasPrefix(trimmed, "|") || strings.HasPrefix(trimmed, ">") ||
			strings.HasPrefix(trimmed, "\"") || strings.HasPrefix(trimmed, "'") {
			return userDocFrontMatter{}, "", fmt.Errorf("front matter key %q must be unquoted single-line plain text", key)
		}
		if !isSingleLinePlainText(trimmed) {
			return userDocFrontMatter{}, "", fmt.Errorf("front matter key %q contains invalid characters", key)
		}
		values[key] = trimmed
	}
	if len(values) != 2 {
		return userDocFrontMatter{}, "", fmt.Errorf("front matter must define exactly title and description")
	}
	meta := userDocFrontMatter{title: values["title"], description: values["description"]}
	if utf8.RuneCountInString(meta.title) > userDocMaxTitleRunes {
		return userDocFrontMatter{}, "", fmt.Errorf("title exceeds %d characters (%d): %q", userDocMaxTitleRunes, utf8.RuneCountInString(meta.title), meta.title)
	}
	if utf8.RuneCountInString(meta.description) > userDocMaxDescriptionRunes {
		return userDocFrontMatter{}, "", fmt.Errorf("description exceeds %d characters (%d): %q", userDocMaxDescriptionRunes, utf8.RuneCountInString(meta.description), meta.description)
	}
	last := meta.description[len(meta.description)-1]
	if last != '.' && last != '!' && last != '?' {
		return userDocFrontMatter{}, "", fmt.Errorf("description must be a single sentence ending in punctuation: %q", meta.description)
	}
	if userDocMultiSentencePattern.MatchString(meta.description) {
		return userDocFrontMatter{}, "", fmt.Errorf("description must contain a single sentence: %q", meta.description)
	}
	body := strings.Join(lines[end+1:], "\n")
	return meta, body, nil
}

func validateUserDocsReadme(content string) error {
	if strings.HasPrefix(content, "---\n") {
		return fmt.Errorf("README.md must not contain YAML front matter")
	}
	if strings.TrimSpace(content) == "" {
		return fmt.Errorf("README.md must not be empty")
	}
	return validateCommonMarkdownSafety(content)
}

func validateUserDocBody(body string) error {
	if strings.TrimSpace(body) == "" {
		return fmt.Errorf("document body is empty")
	}
	if err := validateCommonMarkdownSafety(body); err != nil {
		return err
	}
	outside := stripFencedCodeBlocks(body)
	for _, line := range strings.Split(outside, "\n") {
		if !strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "## ") || strings.HasPrefix(line, "### ") {
			continue
		}
		return fmt.Errorf("heading must use ## or ### only: %q", line)
	}
	return nil
}

func validateCommonMarkdownSafety(content string) error {
	if userDocPlaceholderPattern.MatchString(content) {
		return fmt.Errorf("forbidden placeholder word found")
	}
	outside := stripInlineCodeSpans(stripFencedCodeBlocks(content))
	if match := userDocHTMLPattern.FindString(outside); match != "" {
		return fmt.Errorf("raw HTML is forbidden: %q", match)
	}
	if strings.Contains(outside, "![") {
		return fmt.Errorf("images are forbidden")
	}
	return nil
}

func validateInstallPageRequirements(content string) error {
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	reqIndex := -1
	for i, line := range lines {
		heading := strings.TrimSpace(line)
		if heading == "## Connect an account" {
			return fmt.Errorf("install.md must not contain a Connect an account section")
		}
		if heading == "## Requirements" {
			reqIndex = i
		}
	}
	if reqIndex < 0 {
		return fmt.Errorf("install.md is missing ## Requirements section")
	}
	var bullets []string
	for i := reqIndex + 1; i < len(lines); i++ {
		trimmed := strings.TrimSpace(lines[i])
		if strings.HasPrefix(trimmed, "## ") {
			break
		}
		if len(bullets) == 0 && trimmed == "" {
			continue
		}
		if strings.HasPrefix(lines[i], "- ") {
			bullets = append(bullets, lines[i])
			continue
		}
		if len(bullets) > 0 {
			break
		}
		return fmt.Errorf("first block under ## Requirements must be a bullet list, found %q", lines[i])
	}
	if len(bullets) < 2 ||
		bullets[0] != "- macOS 13 or later on Apple silicon." ||
		bullets[1] != "- Ubuntu 24.04 LTS or later on x86_64. Other Linux distributions are not tested." {
		return fmt.Errorf("## Requirements first list items mismatch; got %v", bullets)
	}
	return nil
}

func validateCLIMarkdownAnchors(mdAnchors, cliAnchors map[string]struct{}) error {
	expected := make(map[string]struct{}, len(cliAnchors)+1)
	expected["commands"] = struct{}{}
	for anchor := range cliAnchors {
		expected[anchor] = struct{}{}
	}

	var missing []string
	for anchor := range expected {
		if _, ok := mdAnchors[anchor]; !ok {
			missing = append(missing, anchor)
		}
	}
	var extra []string
	for anchor := range mdAnchors {
		if _, ok := expected[anchor]; !ok {
			extra = append(extra, anchor)
		}
	}
	if len(missing) == 0 && len(extra) == 0 {
		return nil
	}
	slices.Sort(missing)
	slices.Sort(extra)
	return fmt.Errorf("cli.md anchor mismatch (got %d, want %d): missing=%v extra=%v", len(mdAnchors), len(expected), missing, extra)
}

func validateUserDocLinks(
	sourceRel string,
	content string,
	allowedFiles map[string]struct{},
	anchorsByFile map[string]map[string]struct{},
) error {
	if allowedFiles == nil {
		allowedFiles = make(map[string]struct{}, len(expectedUserDocFiles))
		for _, f := range expectedUserDocFiles {
			allowedFiles[f] = struct{}{}
		}
	}
	for _, target := range extractMarkdownLinkTargets(content) {
		if target == "" || strings.HasPrefix(target, "#") {
			if target == "" {
				return fmt.Errorf("empty link target")
			}
			frag, err := url.PathUnescape(target[1:])
			if err != nil {
				return fmt.Errorf("invalid fragment %q: %w", target, err)
			}
			if _, ok := anchorsByFile[sourceRel][strings.ToLower(frag)]; !ok {
				return fmt.Errorf("missing self anchor %q", target)
			}
			continue
		}
		if strings.HasPrefix(target, "/") {
			return fmt.Errorf("root-relative link %q is forbidden; use full https URL or docs/user relative path", target)
		}
		parsed, err := url.Parse(target)
		if err != nil {
			return fmt.Errorf("invalid link %q: %w", target, err)
		}
		switch parsed.Scheme {
		case "http", "https", "mailto":
			continue
		case "":
		default:
			return fmt.Errorf("unsupported link scheme %q in %q", parsed.Scheme, target)
		}
		decodedPath, err := url.PathUnescape(parsed.Path)
		if err != nil {
			return fmt.Errorf("invalid relative path %q: %w", target, err)
		}
		resolved := filepath.ToSlash(filepath.Clean(filepath.Join(filepath.Dir(filepath.FromSlash(sourceRel)), filepath.FromSlash(decodedPath))))
		if resolved == ".." || strings.HasPrefix(resolved, "../") {
			return fmt.Errorf("link %q escapes docs/user (%q)", target, resolved)
		}
		if resolved == "cli.json" {
			return fmt.Errorf("link %q targets cli.json; link to cli.md instead", target)
		}
		if _, ok := allowedFiles[resolved]; !ok {
			return fmt.Errorf("link %q targets unknown docs/user page %q", target, resolved)
		}
		if parsed.Fragment == "" {
			continue
		}
		frag, err := url.PathUnescape(parsed.Fragment)
		if err != nil {
			return fmt.Errorf("invalid fragment in %q: %w", target, err)
		}
		anchors, ok := anchorsByFile[resolved]
		if !ok {
			return fmt.Errorf("no anchor table for %q", resolved)
		}
		if _, ok := anchors[strings.ToLower(frag)]; !ok {
			return fmt.Errorf("missing anchor %q in %q (link %q)", frag, resolved, target)
		}
	}
	return nil
}

func validateUserDocsCLIJSON(raw []byte) error {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return fmt.Errorf("unmarshal top-level JSON: %w", err)
	}
	if _, hasDesc := top["description"]; hasDesc {
		return fmt.Errorf("root description field is forbidden in docs/user/cli.json")
	}
	if len(top) != 1 {
		return fmt.Errorf("unexpected top-level keys in docs/user/cli.json")
	}

	var doc struct {
		Commands []struct {
			Path        []string `json:"path"`
			Description string   `json:"description"`
			Usage       []string `json:"usage"`
			Flags       []struct {
				Flag        string `json:"flag"`
				Description string `json:"description"`
			} `json:"flags"`
			Actions []struct {
				Path        []string `json:"path"`
				Description string   `json:"description"`
				Usage       []string `json:"usage"`
				Flags       []struct {
					Flag        string `json:"flag"`
					Description string `json:"description"`
				} `json:"flags"`
			} `json:"actions"`
		} `json:"commands"`
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		return fmt.Errorf("strict schema decode failed: %w", err)
	}

	hasGatewayServe := false
	hasDoctor := false
	for _, cmd := range doc.Commands {
		if len(cmd.Path) != 2 || cmd.Path[0] != "w8ro" {
			return fmt.Errorf("invalid command path %v", cmd.Path)
		}
		name := cmd.Path[1]
		if name == "overview" || name == "evidence" {
			return fmt.Errorf("forbidden command %q", name)
		}
		if err := validateCLIDescription(name, cmd.Description); err != nil {
			return err
		}
		if name == "doctor" {
			hasDoctor = true
			if cmd.Description != "Check the system, local state and updates" {
				return fmt.Errorf("unexpected doctor description %q", cmd.Description)
			}
		}
		for _, fl := range cmd.Flags {
			if err := validateCLIFlagEntry(name, fl.Flag, fl.Description); err != nil {
				return err
			}
		}
		for _, act := range cmd.Actions {
			if len(act.Path) != 3 || act.Path[0] != "w8ro" || act.Path[1] != name {
				return fmt.Errorf("invalid action path %v", act.Path)
			}
			full := name + " " + act.Path[2]
			if err := validateCLIDescription(full, act.Description); err != nil {
				return err
			}
			if name == "gateway" && act.Path[2] == "serve" {
				hasGatewayServe = true
			}
			for _, fl := range act.Flags {
				if err := validateCLIFlagEntry(full, fl.Flag, fl.Description); err != nil {
					return err
				}
			}
		}
	}
	if !hasGatewayServe {
		return fmt.Errorf("gateway serve action missing")
	}
	if !hasDoctor {
		return fmt.Errorf("doctor command missing")
	}
	return nil
}

func validateCLIDescription(subject, description string) error {
	if description == "" || utf8.RuneCountInString(description) > userDocMaxDescriptionRunes {
		return fmt.Errorf("%s invalid description length: %q", subject, description)
	}
	return nil
}

func validateCLIFlagEntry(owner, flag, description string) error {
	if flag == "-h, --help" || flag == "-h" || flag == "--help" ||
		strings.Contains(flag, "--from-bootstrap") || strings.Contains(flag, "--managed") {
		return fmt.Errorf("%s contains forbidden flag %q", owner, flag)
	}
	return validateCLIDescription(owner+" "+flag, description)
}

func validateProviderExclusion(content string) error {
	if strings.Contains(strings.ToLower(content), "antigravity") {
		return fmt.Errorf("forbidden term found")
	}
	return nil
}

func isSingleLinePlainText(value string) bool {
	for _, r := range value {
		if !unicode.IsPrint(r) {
			return false
		}
	}
	return true
}

func stripFencedCodeBlocks(content string) string {
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	var out []string
	var fence byte
	fenceLen := 0
	for _, line := range lines {
		trimmed := strings.TrimLeft(line, " \t")
		if fence == 0 {
			if ch, count := fencePrefix(trimmed); count >= 3 {
				fence = ch
				fenceLen = count
				out = append(out, "")
				continue
			}
			out = append(out, line)
		} else {
			if ch, count := fencePrefix(trimmed); ch == fence && count >= fenceLen && strings.TrimSpace(trimmed[count:]) == "" {
				fence = 0
				fenceLen = 0
			}
			out = append(out, "")
		}
	}
	return strings.Join(out, "\n")
}

func fencePrefix(trimmed string) (byte, int) {
	if trimmed == "" || (trimmed[0] != '`' && trimmed[0] != '~') {
		return 0, 0
	}
	ch := trimmed[0]
	count := 0
	for count < len(trimmed) && trimmed[count] == ch {
		count++
	}
	return ch, count
}

func stripInlineCodeSpans(content string) string {
	var out strings.Builder
	out.Grow(len(content))
	for i := 0; i < len(content); {
		if content[i] != '`' {
			out.WriteByte(content[i])
			i++
			continue
		}
		ticks := 0
		for i+ticks < len(content) && content[i+ticks] == '`' {
			ticks++
		}
		closeIdx := -1
		for j := i + ticks; j < len(content); {
			if content[j] != '`' {
				j++
				continue
			}
			closeTicks := 0
			for j+closeTicks < len(content) && content[j+closeTicks] == '`' {
				closeTicks++
			}
			if closeTicks == ticks {
				closeIdx = j + closeTicks
				break
			}
			j += closeTicks
		}
		if closeIdx < 0 {
			out.WriteString(content[i : i+ticks])
			i += ticks
			continue
		}
		out.WriteByte(' ')
		i = closeIdx
	}
	return out.String()
}
