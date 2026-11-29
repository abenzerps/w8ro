package scripts

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

var (
	releaseNoteFilenamePattern = regexp.MustCompile(`^((?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*))\.md$`)
	releaseNoteVersionPattern  = regexp.MustCompile(`^(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)$`)
	releaseNoteDatePattern     = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	releaseNoteSHAPattern      = regexp.MustCompile(`\b(?:[0-9]+[a-f][0-9a-f]{5,}|[a-f]+[0-9][0-9a-f]{5,}|[0-9a-f]{40})\b`)
	releaseNoteGatePattern     = regexp.MustCompile(`\b(?:[Gg]ate\s+[0-9]+|G[0-9]+(?:\.[0-9]+)?)\b`)
	releaseNoteADRPattern      = regexp.MustCompile(`(?i)\bADR-`)
)

var releaseNoteSectionOrder = []string{
	"### Added",
	"### Changed",
	"### Fixed",
	"### Removed",
	"### Security",
	"### Providers",
	"### Tools",
	"### Operating systems",
	"### Known issues",
}

func TestReleaseNotesDirectory(t *testing.T) {
	parallelScriptTest(t)

	root := markdownRepositoryRoot(t)
	releasesDir := filepath.Join(root, "docs", "releases")
	rootInfo, statErr := os.Lstat(releasesDir)
	if os.IsNotExist(statErr) {
		return
	}
	if statErr != nil {
		t.Fatalf("lstat docs/releases: %v", statErr)
	}
	if rootInfo.Mode()&os.ModeSymlink != 0 || !rootInfo.IsDir() {
		t.Fatalf("docs/releases must be a real directory if present")
	}
	entries, err := os.ReadDir(releasesDir)
	if err != nil {
		t.Fatalf("read docs/releases: %v", err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if !utf8.ValidString(name) {
			t.Fatalf("non-UTF-8 entry in docs/releases: %q", name)
		}
		path := filepath.Join(releasesDir, name)
		info, err := os.Lstat(path)
		if err != nil {
			t.Fatalf("stat docs/releases/%s: %v", name, err)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			t.Fatalf("docs/releases/%s must be a regular file", name)
		}
		if info.Mode().Perm()&0o111 != 0 {
			t.Fatalf("docs/releases/%s must not be executable", name)
		}
		match := releaseNoteFilenamePattern.FindStringSubmatch(name)
		if match == nil {
			t.Fatalf("docs/releases/%s must be named <major>.<minor>.<patch>.md without a v prefix or prerelease suffix", name)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read docs/releases/%s: %v", name, err)
		}
		if err := validateReleaseNote(match[1], string(raw)); err != nil {
			t.Fatalf("docs/releases/%s: %v", name, err)
		}
	}
}

func TestReleaseNotesFormatFixtures(t *testing.T) {
	parallelScriptTest(t)

	validAll := `---
version: 1.0.0
date: 2026-11-20
summary: First public release of w8ro.
---

### Added

- Local OpenAI-compatible gateway for signed-in accounts.

### Changed

- Updated help descriptions for local state checks.

### Fixed

- Preserved config comments during platform updates.

### Removed

- Legacy diagnostic flag.

### Security

- Enforced strict Host header validation on local listeners.

### Providers

- Google Gemini Personal support via compatibility mode.

### Tools

- Tested with Hermes Agent v0.22.2, OpenClaw 2026.7.1-2, and OpenCode v2.1.4.

### Operating systems

- macOS 13 or later on Apple silicon.
- Ubuntu 24.04 LTS or later on x86_64.

Tested on macOS 26 and 27, and on Ubuntu 24.04 LTS, 26.04 LTS, and 26.10.

### Known issues

- Local credentials rely on filesystem ownership and permissions.
`

	validMinimal := `---
version: 1.2.3
date: 2026-12-01
summary: Maintenance release with bug fixes!
---

### Fixed

- Fixed service restart timeout handling.
`

	fixtures := []struct {
		name        string
		fileVersion string
		content     string
		wantErr     bool
	}{
		{name: "valid/all sections", fileVersion: "1.0.0", content: validAll},
		{name: "valid/minimal", fileVersion: "1.2.3", content: validMinimal},
		{
			name:        "version/mismatch filename",
			fileVersion: "1.0.1",
			wantErr:     true,
			content:     validMinimal,
		},
		{
			name:        "version/v prefix",
			fileVersion: "v1.0.0",
			wantErr:     true,
			content: `---
version: v1.0.0
date: 2026-11-20
summary: Release summary.
---

### Added

- Gateway binary.
`,
		},
		{
			name:        "version/prerelease",
			fileVersion: "1.0.0-rc.1",
			wantErr:     true,
			content: `---
version: 1.0.0-rc.1
date: 2026-11-20
summary: Release summary.
---

### Added

- Gateway binary.
`,
		},
		{
			name:        "frontmatter/extra key",
			fileVersion: "1.0.0",
			wantErr:     true,
			content: `---
version: 1.0.0
date: 2026-11-20
summary: Release summary.
author: release-bot
---

### Added

- Gateway binary.
`,
		},
		{
			name:        "frontmatter/invalid calendar date",
			fileVersion: "1.0.0",
			wantErr:     true,
			content: `---
version: 1.0.0
date: 2026-02-30
summary: Release summary.
---

### Added

- Gateway binary.
`,
		},
		{
			name:        "frontmatter/summary without terminal punctuation",
			fileVersion: "1.0.0",
			wantErr:     true,
			content: `---
version: 1.0.0
date: 2026-11-20
summary: Release summary without punctuation
---

### Added

- Gateway binary.
`,
		},
		{
			name:        "frontmatter/summary multiple sentences",
			fileVersion: "1.0.0",
			wantErr:     true,
			content: `---
version: 1.0.0
date: 2026-11-20
summary: First sentence. Second sentence.
---

### Added

- Gateway binary.
`,
		},
		{
			name:        "body/h2 heading forbidden",
			fileVersion: "1.0.0",
			wantErr:     true,
			content: `---
version: 1.0.0
date: 2026-11-20
summary: Release summary.
---

## Added

- Gateway binary.
`,
		},
		{
			name:        "body/out of order headings",
			fileVersion: "1.0.0",
			wantErr:     true,
			content: `---
version: 1.0.0
date: 2026-11-20
summary: Release summary.
---

### Fixed

- One fix.

### Added

- One addition.
`,
		},
		{
			name:        "body/duplicate heading",
			fileVersion: "1.0.0",
			wantErr:     true,
			content: `---
version: 1.0.0
date: 2026-11-20
summary: Release summary.
---

### Added

- One addition.

### Added

- Another addition.
`,
		},
		{
			name:        "body/unknown heading",
			fileVersion: "1.0.0",
			wantErr:     true,
			content: `---
version: 1.0.0
date: 2026-11-20
summary: Release summary.
---

### Notes

- Extra note.
`,
		},
		{
			name:        "body/no headings",
			fileVersion: "1.0.0",
			wantErr:     true,
			content: `---
version: 1.0.0
date: 2026-11-20
summary: Release summary.
---

Just a paragraph.
`,
		},
		{
			name:        "body/wrapped bullet",
			fileVersion: "1.0.0",
			wantErr:     true,
			content: `---
version: 1.0.0
date: 2026-11-20
summary: Release summary.
---

### Added

- First line of bullet
  continued on a second line.
`,
		},
		{
			name:        "body/commit sha",
			fileVersion: "1.0.0",
			wantErr:     true,
			content: `---
version: 1.0.0
date: 2026-11-20
summary: Release summary.
---

### Fixed

- Resolved hang introduced in 1a2b3c4d.
`,
		},
		{
			name:        "body/gate name",
			fileVersion: "1.0.0",
			wantErr:     true,
			content: `---
version: 1.0.0
date: 2026-11-20
summary: Release summary.
---

### Added

- Completed Gate 99 release work.
`,
		},
		{
			name:        "body/adr reference",
			fileVersion: "1.0.0",
			wantErr:     true,
			content: `---
version: 1.0.0
date: 2026-11-20
summary: Release summary.
---

### Changed

- Applied ADR-999 URL rules.
`,
		},
		{
			name:        "body/forbidden branding",
			fileVersion: "1.0.0",
			wantErr:     true,
			content: `---
version: 1.0.0
date: 2026-11-20
summary: Release summary.
---

### Providers

- Antigravity account sign-in.
`,
		},
		{
			name:        "valid/operating systems without tested note",
			fileVersion: "1.0.0",
			content: `---
version: 1.0.0
date: 2026-11-20
summary: Release summary.
---

### Operating systems

- macOS 13 or later on Apple silicon.
- Ubuntu 24.04 LTS or later on x86_64.
`,
		},
		{
			name:        "body/operating systems narrowed ubuntu",
			fileVersion: "1.0.0",
			wantErr:     true,
			content: `---
version: 1.0.0
date: 2026-11-20
summary: Release summary.
---

### Operating systems

- macOS 13 or later on Apple silicon.
- Ubuntu 24.04 on x86_64.
`,
		},
		{
			name:        "body/operating systems wrapped note",
			fileVersion: "1.0.0",
			wantErr:     true,
			content: `---
version: 1.0.0
date: 2026-11-20
summary: Release summary.
---

### Operating systems

- macOS 13 or later on Apple silicon.
- Ubuntu 24.04 LTS or later on x86_64.

Tested on macOS 26 and 27,
and on Ubuntu 24.04 LTS.
`,
		},
		{
			name:        "body/operating systems multiple note paragraphs",
			fileVersion: "1.0.0",
			wantErr:     true,
			content: `---
version: 1.0.0
date: 2026-11-20
summary: Release summary.
---

### Operating systems

- macOS 13 or later on Apple silicon.
- Ubuntu 24.04 LTS or later on x86_64.

Tested on macOS 26 and 27.

Second trailing paragraph.
`,
		},
		{
			name:        "body/paragraph after non-os section",
			fileVersion: "1.0.0",
			wantErr:     true,
			content: `---
version: 1.0.0
date: 2026-11-20
summary: Release summary.
---

### Added

- Gateway binary.

Trailing paragraph in another section.
`,
		},
	}

	for _, tc := range fixtures {
		err := validateReleaseNote(tc.fileVersion, tc.content)
		if tc.wantErr && err == nil {
			t.Errorf("%s: expected error, got nil", tc.name)
		}
		if !tc.wantErr && err != nil {
			t.Errorf("%s: unexpected error: %v", tc.name, err)
		}
	}
}

func validateReleaseNote(fileVersion, content string) error {
	if !releaseNoteVersionPattern.MatchString(fileVersion) {
		return fmt.Errorf("invalid release note version %q", fileVersion)
	}
	if err := validateProviderExclusion(content); err != nil {
		return err
	}
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	if len(lines) < 5 || lines[0] != "---" {
		return fmt.Errorf("missing opening YAML front matter")
	}
	end := -1
	for i := 1; i < len(lines); i++ {
		if lines[i] == "---" {
			end = i
			break
		}
	}
	if end < 0 {
		return fmt.Errorf("missing closing YAML front matter")
	}

	values := make(map[string]string, 3)
	for _, line := range lines[1:end] {
		if strings.TrimSpace(line) == "" || strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
			return fmt.Errorf("invalid front matter line %q", line)
		}
		key, val, ok := strings.Cut(line, ":")
		if !ok || strings.TrimSpace(key) != key {
			return fmt.Errorf("invalid front matter key %q", line)
		}
		if key != "version" && key != "date" && key != "summary" {
			return fmt.Errorf("unexpected front matter key %q", key)
		}
		if _, dup := values[key]; dup {
			return fmt.Errorf("duplicate front matter key %q", key)
		}
		if !strings.HasPrefix(val, " ") {
			return fmt.Errorf("front matter key %q missing value separator", key)
		}
		trimmed := val[1:]
		if trimmed == "" || strings.TrimSpace(trimmed) != trimmed || !isSingleLinePlainText(trimmed) {
			return fmt.Errorf("invalid front matter value for %q", key)
		}
		values[key] = trimmed
	}
	if len(values) != 3 {
		return fmt.Errorf("front matter must define version, date, and summary")
	}
	if values["version"] != fileVersion {
		return fmt.Errorf("front matter version %q does not match file version %q", values["version"], fileVersion)
	}
	if !releaseNoteDatePattern.MatchString(values["date"]) {
		return fmt.Errorf("invalid date format %q", values["date"])
	}
	if _, err := time.Parse("2006-01-02", values["date"]); err != nil {
		return fmt.Errorf("invalid calendar date %q: %w", values["date"], err)
	}
	summary := values["summary"]
	last := summary[len(summary)-1]
	if last != '.' && last != '!' && last != '?' {
		return fmt.Errorf("summary must end with sentence punctuation: %q", summary)
	}
	if userDocMultiSentencePattern.MatchString(summary) {
		return fmt.Errorf("summary must be a single sentence: %q", summary)
	}

	bodyLines := lines[end+1:]
	bodyText := strings.Join(bodyLines, "\n")
	if err := validateCommonMarkdownSafety(bodyText); err != nil {
		return err
	}
	if match := releaseNoteSHAPattern.FindString(bodyText); match != "" {
		return fmt.Errorf("commit reference %q is forbidden in release notes", match)
	}
	if match := releaseNoteGatePattern.FindString(bodyText); match != "" {
		return fmt.Errorf("gate reference %q is forbidden in release notes", match)
	}
	if match := releaseNoteADRPattern.FindString(bodyText); match != "" {
		return fmt.Errorf("ADR reference %q is forbidden in release notes", match)
	}

	index := 0
	for index < len(bodyLines) && bodyLines[index] == "" {
		index++
	}
	lastOrder := -1
	sectionCount := 0
	for index < len(bodyLines) {
		line := bodyLines[index]
		if line == "" {
			index++
			continue
		}
		order := -1
		for candidate, heading := range releaseNoteSectionOrder {
			if line == heading {
				order = candidate
				break
			}
		}
		if order < 0 {
			return fmt.Errorf("line %d: expected ordered ### release heading, got %q", index+end+2, line)
		}
		if order <= lastOrder {
			return fmt.Errorf("line %d: heading %q is duplicate or out of order", index+end+2, line)
		}
		headingLine := index + end + 2
		lastOrder = order
		sectionCount++
		index++
		if index >= len(bodyLines) || bodyLines[index] != "" {
			return fmt.Errorf("line %d: heading %q must be followed by a blank line", index+end+1, line)
		}
		index++
		var bullets []string
		for index < len(bodyLines) && bodyLines[index] != "" {
			item := bodyLines[index]
			if !strings.HasPrefix(item, "- ") {
				return fmt.Errorf("line %d: section entries must be single-line bullets starting with '- ': %q", index+end+2, item)
			}
			if strings.TrimSpace(strings.TrimPrefix(item, "- ")) == "" {
				return fmt.Errorf("line %d: empty bullet", index+end+2)
			}
			bullets = append(bullets, item)
			index++
		}
		if len(bullets) == 0 {
			return fmt.Errorf("line %d: section %q must contain at least one bullet", index+end+1, line)
		}
		if line == "### Operating systems" {
			var err error
			index, err = validateOperatingSystemsSection(headingLine, bullets, bodyLines, index, end)
			if err != nil {
				return err
			}
		}
	}
	if sectionCount == 0 {
		return fmt.Errorf("release note must contain at least one section")
	}
	return nil
}

func validateOperatingSystemsSection(headingLine int, bullets, bodyLines []string, index, end int) (int, error) {
	if len(bullets) < 2 ||
		bullets[0] != "- macOS 13 or later on Apple silicon." ||
		bullets[1] != "- Ubuntu 24.04 LTS or later on x86_64." {
		return index, fmt.Errorf("line %d: ### Operating systems bullets mismatch; got %v", headingLine, bullets)
	}
	next := index
	for next < len(bodyLines) && bodyLines[next] == "" {
		next++
	}
	if next >= len(bodyLines) {
		return index, nil
	}
	note := bodyLines[next]
	if strings.HasPrefix(note, "#") || strings.HasPrefix(note, "-") || strings.TrimSpace(note) != note {
		return index, nil
	}
	index = next + 1
	if index < len(bodyLines) && bodyLines[index] != "" {
		return index, fmt.Errorf("line %d: operating systems note must be a single-line paragraph: %q", index+end+2, bodyLines[index])
	}
	return index, nil
}
