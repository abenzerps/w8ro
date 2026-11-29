package scripts

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"unicode"
)

type markdownLinkIssue struct {
	source string
	target string
	kind   string
}

func TestMarkdownLinkCheckerFixtures(t *testing.T) {
	parallelScriptTest(t)

	root := t.TempDir()
	writeMarkdownFixture(t, root, "README.md", `# Main Résumé

[valid same file](#main-résumé)
[URL-encoded Unicode anchor](target.md#%C3%BCn%C3%AFc%C3%B6d%C3%A9-section)
[HTTP skipped](http://example.com/missing.md)
[HTTPS skipped](https://example.com/missing.md)
[mailto skipped](mailto:docs@example.com)
[missing file](missing.md)
[missing anchor](target.md#nonexistent-anchor)
[valid cli](docs/user/cli.json#install)
[missing cli](docs/user/cli.json#nonexistent)
`)
	writeMarkdownFixture(t, root, "target.md", "# Ünïcödé Section\n")
	writeMarkdownFixture(t, root, "docs/user/cli.json", `{"commands":[{"path":["w8ro","install"],"description":"Install","usage":["w8ro install"],"flags":[],"actions":[]}]}`)

	issues, err := checkMarkdownLinks(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(issues) != 3 {
		t.Fatalf("fixture issue count = %d, want 3: %s", len(issues), formatMarkdownLinkIssues(issues))
	}
	if issues[0].kind != "missing file" || issues[0].target != "missing.md" {
		t.Fatalf("missing-file fixture not classified exactly: %+v", issues[0])
	}
	if issues[1].kind != "missing anchor" || issues[1].target != "target.md#nonexistent-anchor" {
		t.Fatalf("missing-anchor fixture not classified exactly: %+v", issues[1])
	}
	if issues[2].kind != "missing anchor" || issues[2].target != "docs/user/cli.json#nonexistent" {
		t.Fatalf("missing-cli-anchor fixture not classified exactly: %+v", issues[2])
	}
}

func TestRepositoryMarkdownLinks(t *testing.T) {
	parallelScriptTest(t)

	root := markdownRepositoryRoot(t)
	issues, err := checkMarkdownLinks(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(issues) != 0 {
		t.Fatalf("repository has %d broken Markdown link(s):\n%s", len(issues), formatMarkdownLinkIssues(issues))
	}
}

func checkMarkdownLinks(root string) ([]markdownLinkIssue, error) {
	var markdownFiles []string
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			if path != root && entry.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.EqualFold(filepath.Ext(entry.Name()), ".md") {
			markdownFiles = append(markdownFiles, path)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(markdownFiles)

	anchorCache := make(map[string]map[string]struct{}, len(markdownFiles))
	var issues []markdownLinkIssue
	for _, sourcePath := range markdownFiles {
		content, readErr := os.ReadFile(sourcePath)
		if readErr != nil {
			return nil, readErr
		}
		for _, target := range extractMarkdownLinkTargets(string(content)) {
			parsed, parseErr := url.Parse(target)
			if parseErr != nil {
				issues = append(issues, markdownLinkIssue{source: relativeMarkdownPath(root, sourcePath), target: target, kind: "invalid target"})
				continue
			}
			switch strings.ToLower(parsed.Scheme) {
			case "http", "https", "mailto":
				continue
			}
			if parsed.Scheme != "" || parsed.Host != "" {
				issues = append(issues, markdownLinkIssue{source: relativeMarkdownPath(root, sourcePath), target: target, kind: "invalid target"})
				continue
			}

			decodedPath, decodeErr := url.PathUnescape(parsed.EscapedPath())
			if decodeErr != nil {
				issues = append(issues, markdownLinkIssue{source: relativeMarkdownPath(root, sourcePath), target: target, kind: "invalid target"})
				continue
			}
			destinationPath := sourcePath
			if decodedPath != "" {
				destinationPath = filepath.Clean(filepath.Join(filepath.Dir(sourcePath), filepath.FromSlash(decodedPath)))
			}
			if !markdownPathWithinRoot(root, destinationPath) {
				issues = append(issues, markdownLinkIssue{source: relativeMarkdownPath(root, sourcePath), target: target, kind: "invalid target"})
				continue
			}
			info, statErr := os.Stat(destinationPath)
			if statErr != nil || info.IsDir() {
				issues = append(issues, markdownLinkIssue{source: relativeMarkdownPath(root, sourcePath), target: target, kind: "missing file"})
				continue
			}
			if parsed.Fragment == "" {
				continue
			}
			fragment, decodeErr := url.PathUnescape(parsed.Fragment)
			if decodeErr != nil {
				issues = append(issues, markdownLinkIssue{source: relativeMarkdownPath(root, sourcePath), target: target, kind: "invalid target"})
				continue
			}
			anchors, ok := anchorCache[destinationPath]
			if !ok {
				destination, readErr := os.ReadFile(destinationPath)
				if readErr != nil {
					return nil, readErr
				}
				if relativeMarkdownPath(root, destinationPath) == "docs/user/cli.json" {
					anchors = extractCLIReferenceAnchors(destination)
				} else {
					anchors = extractMarkdownAnchors(string(destination))
				}
				anchorCache[destinationPath] = anchors
			}
			if _, ok := anchors[strings.ToLower(fragment)]; !ok {
				issues = append(issues, markdownLinkIssue{source: relativeMarkdownPath(root, sourcePath), target: target, kind: "missing anchor"})
			}
		}
	}
	return issues, nil
}

func extractCLIReferenceAnchors(content []byte) map[string]struct{} {
	var parsed struct {
		Commands []struct {
			Path    []string `json:"path"`
			Actions []struct {
				Path []string `json:"path"`
			} `json:"actions"`
		} `json:"commands"`
	}
	anchors := make(map[string]struct{})
	if err := json.Unmarshal(content, &parsed); err != nil {
		return anchors
	}
	for _, cmd := range parsed.Commands {
		if len(cmd.Path) >= 2 {
			anchors[strings.ToLower(strings.Join(cmd.Path[1:], "-"))] = struct{}{}
		}
		for _, act := range cmd.Actions {
			if len(act.Path) >= 2 {
				anchors[strings.ToLower(strings.Join(act.Path[1:], "-"))] = struct{}{}
			}
		}
	}
	return anchors
}

func extractMarkdownLinkTargets(content string) []string {
	content = markdownOutsideCode(content)
	var targets []string
	for index := 0; index < len(content); index++ {
		if content[index] != '[' {
			continue
		}
		labelEnd := matchingMarkdownDelimiter(content, index, '[', ']')
		if labelEnd < 0 || labelEnd+1 >= len(content) || content[labelEnd+1] != '(' {
			continue
		}
		target, end, ok := markdownInlineDestination(content, labelEnd+2)
		if !ok {
			continue
		}
		targets = append(targets, target)
		index = end
	}
	return targets
}

func markdownInlineDestination(content string, start int) (string, int, bool) {
	for start < len(content) && (content[start] == ' ' || content[start] == '\t' || content[start] == '\n' || content[start] == '\r') {
		start++
	}
	if start >= len(content) {
		return "", start, false
	}
	if content[start] == '<' {
		for index := start + 1; index < len(content); index++ {
			if content[index] == '\n' || content[index] == '\r' {
				return "", index, false
			}
			if content[index] == '>' && index+1 < len(content) && content[index+1] == ')' {
				return unescapeMarkdownDestination(content[start+1 : index]), index + 1, true
			}
		}
		return "", start, false
	}

	depth := 0
	escaped := false
	for index := start; index < len(content); index++ {
		current := content[index]
		if escaped {
			escaped = false
			continue
		}
		if current == '\\' {
			escaped = true
			continue
		}
		switch current {
		case '(':
			depth++
		case ')':
			if depth == 0 {
				return unescapeMarkdownDestination(content[start:index]), index, true
			}
			depth--
		case ' ', '\t', '\n', '\r':
			if depth == 0 {
				return markdownDestinationWithTitle(content, start, index)
			}
		}
	}
	return "", start, false
}

func markdownDestinationWithTitle(content string, start, separator int) (string, int, bool) {
	index := separator
	for index < len(content) && (content[index] == ' ' || content[index] == '\t' || content[index] == '\n' || content[index] == '\r') {
		index++
	}
	if index >= len(content) || content[index] == ')' {
		if index < len(content) {
			return unescapeMarkdownDestination(content[start:separator]), index, true
		}
		return "", index, false
	}
	closing := byte(0)
	switch content[index] {
	case '\'', '"':
		closing = content[index]
	case '(':
		closing = ')'
	default:
		return "", index, false
	}
	for index++; index < len(content); index++ {
		if content[index] == '\\' {
			index++
			continue
		}
		if content[index] != closing {
			continue
		}
		index++
		for index < len(content) && (content[index] == ' ' || content[index] == '\t' || content[index] == '\n' || content[index] == '\r') {
			index++
		}
		if index < len(content) && content[index] == ')' {
			return unescapeMarkdownDestination(content[start:separator]), index, true
		}
		return "", index, false
	}
	return "", index, false
}

func matchingMarkdownDelimiter(content string, start int, opening, closing byte) int {
	depth := 0
	escaped := false
	for index := start; index < len(content); index++ {
		if escaped {
			escaped = false
			continue
		}
		if content[index] == '\\' {
			escaped = true
			continue
		}
		switch content[index] {
		case opening:
			depth++
		case closing:
			depth--
			if depth == 0 {
				return index
			}
		}
	}
	return -1
}

func unescapeMarkdownDestination(destination string) string {
	var unescaped strings.Builder
	for index := 0; index < len(destination); index++ {
		if destination[index] == '\\' && index+1 < len(destination) {
			index++
		}
		unescaped.WriteByte(destination[index])
	}
	return unescaped.String()
}

func extractMarkdownAnchors(content string) map[string]struct{} {
	content = markdownOutsideFencedCode(content)
	anchors := make(map[string]struct{})
	slugCounts := make(map[string]int)
	lines := strings.Split(content, "\n")
	for index, line := range lines {
		heading, ok := markdownATXHeading(line)
		if !ok && index+1 < len(lines) && markdownSetextUnderline(lines[index+1]) {
			heading = strings.TrimSpace(line)
			ok = heading != ""
		}
		if !ok {
			continue
		}
		slug := githubMarkdownSlug(heading)
		count := slugCounts[slug]
		slugCounts[slug] = count + 1
		if count > 0 {
			slug = fmt.Sprintf("%s-%d", slug, count)
		}
		anchors[slug] = struct{}{}
	}
	for _, attribute := range []string{"id", "name"} {
		needle := attribute + "="
		lower := strings.ToLower(content)
		for offset := 0; offset < len(lower); {
			anchorStart := strings.Index(lower[offset:], "<a ")
			if anchorStart < 0 {
				break
			}
			anchorStart += offset
			anchorEnd := strings.IndexByte(lower[anchorStart:], '>')
			if anchorEnd < 0 {
				break
			}
			anchorEnd += anchorStart
			tag := content[anchorStart:anchorEnd]
			tagLower := lower[anchorStart:anchorEnd]
			attributeStart := strings.Index(tagLower, needle)
			if attributeStart >= 0 {
				valueStart := attributeStart + len(needle)
				if valueStart < len(tag) && (tag[valueStart] == '\'' || tag[valueStart] == '"') {
					quote := tag[valueStart]
					valueEnd := strings.IndexByte(tag[valueStart+1:], quote)
					if valueEnd >= 0 {
						anchors[strings.ToLower(tag[valueStart+1:valueStart+1+valueEnd])] = struct{}{}
					}
				}
			}
			offset = anchorEnd + 1
		}
	}
	return anchors
}

func markdownATXHeading(line string) (string, bool) {
	trimmed := strings.TrimLeft(line, " ")
	if len(line)-len(trimmed) > 3 {
		return "", false
	}
	line = trimmed
	if line == "" || line[0] != '#' {
		return "", false
	}
	count := 0
	for count < len(line) && line[count] == '#' {
		count++
	}
	if count == 0 || count > 6 || count == len(line) || line[count] != ' ' && line[count] != '\t' {
		return "", false
	}
	heading := strings.TrimSpace(line[count:])
	heading = strings.TrimSpace(strings.TrimRight(heading, "#"))
	return heading, heading != ""
}

func markdownSetextUnderline(line string) bool {
	line = strings.TrimSpace(line)
	if len(line) == 0 {
		return false
	}
	marker := line[0]
	if marker != '=' && marker != '-' {
		return false
	}
	for index := 1; index < len(line); index++ {
		if line[index] != marker {
			return false
		}
	}
	return true
}

func githubMarkdownSlug(heading string) string {
	heading = replaceMarkdownLinksWithLabels(heading)
	heading = strings.ReplaceAll(heading, "`", "")
	heading = strings.ToLower(strings.TrimSpace(heading))
	var slug strings.Builder
	for _, character := range heading {
		switch {
		case unicode.IsLetter(character), unicode.IsNumber(character), character == '-', character == '_':
			slug.WriteRune(character)
		case unicode.IsSpace(character):
			slug.WriteByte('-')
		}
	}
	return slug.String()
}

func replaceMarkdownLinksWithLabels(value string) string {
	var result strings.Builder
	for index := 0; index < len(value); index++ {
		if value[index] != '[' {
			result.WriteByte(value[index])
			continue
		}
		labelEnd := matchingMarkdownDelimiter(value, index, '[', ']')
		if labelEnd < 0 || labelEnd+1 >= len(value) || value[labelEnd+1] != '(' {
			result.WriteByte(value[index])
			continue
		}
		_, linkEnd, ok := markdownInlineDestination(value, labelEnd+2)
		if !ok {
			result.WriteByte(value[index])
			continue
		}
		result.WriteString(value[index+1 : labelEnd])
		index = linkEnd
	}
	return result.String()
}

func markdownOutsideCode(content string) string {
	content = markdownOutsideFencedCode(content)
	lines := strings.SplitAfter(content, "\n")
	var result strings.Builder
	for _, line := range lines {
		result.WriteString(markdownOutsideInlineCode(line))
	}
	return result.String()
}

func markdownOutsideFencedCode(content string) string {
	lines := strings.SplitAfter(content, "\n")
	var result strings.Builder
	fenceMarker := byte(0)
	fenceLength := 0
	for _, line := range lines {
		marker, length, isFence := markdownFence(line)
		if fenceMarker == 0 && isFence {
			fenceMarker, fenceLength = marker, length
			result.WriteString(blankMarkdownLine(line))
			continue
		}
		if fenceMarker != 0 {
			if isFence && marker == fenceMarker && length >= fenceLength {
				fenceMarker, fenceLength = 0, 0
			}
			result.WriteString(blankMarkdownLine(line))
			continue
		}
		result.WriteString(line)
	}
	return result.String()
}

func markdownFence(line string) (byte, int, bool) {
	trimmed := strings.TrimLeft(line, " ")
	if len(line)-len(trimmed) > 3 || len(trimmed) < 3 || trimmed[0] != '`' && trimmed[0] != '~' {
		return 0, 0, false
	}
	marker := trimmed[0]
	length := 0
	for length < len(trimmed) && trimmed[length] == marker {
		length++
	}
	return marker, length, length >= 3
}

func markdownOutsideInlineCode(line string) string {
	var result strings.Builder
	for index := 0; index < len(line); {
		if line[index] != '`' {
			result.WriteByte(line[index])
			index++
			continue
		}
		runLength := 1
		for index+runLength < len(line) && line[index+runLength] == '`' {
			runLength++
		}
		closing := strings.Index(line[index+runLength:], strings.Repeat("`", runLength))
		if closing < 0 {
			result.WriteString(line[index : index+runLength])
			index += runLength
			continue
		}
		closing += index + runLength
		result.WriteString(strings.Repeat(" ", closing+runLength-index))
		index = closing + runLength
	}
	return result.String()
}

func blankMarkdownLine(line string) string {
	if strings.HasSuffix(line, "\n") {
		return "\n"
	}
	return ""
}

func relativeMarkdownPath(root, path string) string {
	relative, err := filepath.Rel(root, path)
	if err != nil {
		return path
	}
	return filepath.ToSlash(relative)
}

func markdownPathWithinRoot(root, path string) bool {
	relative, err := filepath.Rel(root, path)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

func formatMarkdownLinkIssues(issues []markdownLinkIssue) string {
	var formatted strings.Builder
	for _, issue := range issues {
		fmt.Fprintf(&formatted, "%s -> %s [%s]\n", issue.source, issue.target, issue.kind)
	}
	return strings.TrimSuffix(formatted.String(), "\n")
}

func markdownRepositoryRoot(t *testing.T) string {
	t.Helper()
	workingDirectory, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Clean(filepath.Join(workingDirectory, ".."))
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("cannot resolve repository root: %v", err)
	}
	return root
}

func writeMarkdownFixture(t *testing.T, root, name, content string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}
