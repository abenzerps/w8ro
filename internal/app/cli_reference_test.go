package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

const (
	cliReferenceMaxDescriptionLength = 72
	cliReferenceMarkdownTitle        = "CLI reference"
	cliReferenceMarkdownDescription  = "Browse all w8ro CLI commands, actions, usage patterns, and flags."
	cliReferenceMarkdownIntro        = "Reference for public `w8ro` commands, actions, usage syntax, and flags."
)

type cliReferenceDocument struct {
	Commands []cliReferenceCommand `json:"commands"`
}

type cliReferenceCommand struct {
	Path        []string             `json:"path"`
	Description string               `json:"description"`
	Usage       []string             `json:"usage"`
	Flags       []cliReferenceFlag   `json:"flags"`
	Actions     []cliReferenceAction `json:"actions"`
}

type cliReferenceAction struct {
	Path        []string           `json:"path"`
	Description string             `json:"description"`
	Usage       []string           `json:"usage"`
	Flags       []cliReferenceFlag `json:"flags"`
}

type cliReferenceFlag struct {
	Flag        string `json:"flag"`
	Description string `json:"description"`
}

func TestCLIReferenceMatchesHelp(t *testing.T) {
	doc, paths, err := buildCLIReferenceDocument()
	if err != nil {
		t.Fatalf("build CLI reference document: %v", err)
	}
	verifyCLIReferenceContractParity(t, paths)

	generatedJSON, err := encodeCLIReferenceJSON(doc)
	if err != nil {
		t.Fatalf("encode CLI reference JSON: %v", err)
	}
	generatedMarkdown, err := renderCLIReferenceMarkdown(doc)
	if err != nil {
		t.Fatalf("render CLI reference Markdown: %v", err)
	}

	jsonTarget := filepath.Join("..", "..", "docs", "user", "cli.json")
	mdTarget := filepath.Join("..", "..", "docs", "user", "cli.md")
	if os.Getenv("W8RO_UPDATE_CLI_GOLDEN") == "1" {
		if err := os.MkdirAll(filepath.Dir(jsonTarget), 0o755); err != nil {
			t.Fatalf("create docs/user directory: %v", err)
		}
		if err := os.WriteFile(jsonTarget, generatedJSON, 0o644); err != nil {
			t.Fatalf("write docs/user/cli.json: %v", err)
		}
		if err := os.WriteFile(mdTarget, generatedMarkdown, 0o644); err != nil {
			t.Fatalf("write docs/user/cli.md: %v", err)
		}
		return
	}

	recordedJSON, err := os.ReadFile(jsonTarget)
	if err != nil {
		t.Fatalf("read docs/user/cli.json: %v (regenerate with W8RO_UPDATE_CLI_GOLDEN=1)", err)
	}
	if !bytes.Equal(generatedJSON, recordedJSON) {
		t.Fatalf("docs/user/cli.json is stale: %s (regenerate with W8RO_UPDATE_CLI_GOLDEN=1)", firstLineDifference(generatedJSON, recordedJSON))
	}

	var topLevel map[string]json.RawMessage
	if err := json.Unmarshal(recordedJSON, &topLevel); err != nil {
		t.Fatalf("parse recorded cli.json: %v", err)
	}
	if _, hasDescription := topLevel["description"]; hasDescription {
		t.Fatal("docs/user/cli.json must not include a root description field")
	}
	if len(topLevel) != 1 {
		t.Fatalf("docs/user/cli.json top-level keys = %d, want 1", len(topLevel))
	}

	recordedMarkdown, err := os.ReadFile(mdTarget)
	if err != nil {
		t.Fatalf("read docs/user/cli.md: %v (regenerate with W8RO_UPDATE_CLI_GOLDEN=1)", err)
	}
	if !bytes.Equal(generatedMarkdown, recordedMarkdown) {
		t.Fatalf("docs/user/cli.md is stale: %s (regenerate with W8RO_UPDATE_CLI_GOLDEN=1)", firstLineDifference(generatedMarkdown, recordedMarkdown))
	}
}

func TestRenderCLIReferenceMarkdown(t *testing.T) {
	doc, _, err := buildCLIReferenceDocument()
	if err != nil {
		t.Fatalf("build CLI reference document: %v", err)
	}
	first, err := renderCLIReferenceMarkdown(doc)
	if err != nil {
		t.Fatalf("render CLI reference Markdown: %v", err)
	}
	second, err := renderCLIReferenceMarkdown(doc)
	if err != nil {
		t.Fatalf("re-render CLI reference Markdown: %v", err)
	}
	if !bytes.Equal(first, second) {
		t.Fatal("renderCLIReferenceMarkdown is not deterministic")
	}

	content := string(first)
	if !strings.HasSuffix(content, "\n") || strings.HasSuffix(content, "\n\n") {
		t.Fatal("rendered Markdown must end with a single LF")
	}
	wantPrefix := "---\ntitle: " + cliReferenceMarkdownTitle + "\ndescription: " + cliReferenceMarkdownDescription + "\n---\n\n" + cliReferenceMarkdownIntro + "\n\n## Commands\n"
	if !strings.HasPrefix(content, wantPrefix) {
		t.Fatalf("unexpected Markdown header:\n%s", content[:min(len(content), len(wantPrefix)+40)])
	}

	var headings []string
	inFence := false
	for _, line := range strings.Split(strings.TrimSuffix(content, "\n"), "\n") {
		if strings.HasPrefix(line, "```") {
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}
		if strings.HasPrefix(line, "|") {
			t.Fatalf("rendered Markdown must not use GFM tables: %q", line)
		}
		if strings.HasPrefix(line, "#") {
			if !strings.HasPrefix(line, "## ") && !strings.HasPrefix(line, "### ") {
				t.Fatalf("disallowed heading level in rendered Markdown: %q", line)
			}
			if strings.HasPrefix(line, "## w8ro ") || strings.HasPrefix(line, "### w8ro ") {
				t.Fatalf("heading must not include w8ro prefix: %q", line)
			}
			headings = append(headings, line)
		}
	}
	if inFence {
		t.Fatal("unclosed code fence in rendered Markdown")
	}
	if len(headings) != 42 {
		t.Fatalf("heading count = %d, want 42", len(headings))
	}
	if headings[0] != "## Commands" {
		t.Fatalf("first heading = %q, want %q", headings[0], "## Commands")
	}
	wantPipeFlag := "- `--background-check=<on|off>` — Enable or disable background update checks"
	if !strings.Contains(content, wantPipeFlag) {
		t.Fatalf("rendered Markdown missing pipe flag bullet %q", wantPipeFlag)
	}
	if got := formatMarkdownCodeSpan("a`b"); got != "``a`b``" {
		t.Fatalf("formatMarkdownCodeSpan(a`b) = %q, want %q", got, "``a`b``")
	}

	badPath := cliReferenceDocument{
		Commands: []cliReferenceCommand{
			{
				Path:        []string{"other", "install"},
				Description: "Install",
				Usage:       []string{"w8ro install"},
			},
		},
	}
	if _, err := renderCLIReferenceMarkdown(badPath); err == nil {
		t.Fatal("invalid command path accepted by Markdown renderer")
	}
	missingUsage := cliReferenceDocument{
		Commands: []cliReferenceCommand{
			{
				Path:        []string{"w8ro", "install"},
				Description: "Install",
			},
		},
	}
	if _, err := renderCLIReferenceMarkdown(missingUsage); err == nil {
		t.Fatal("command without usage accepted by Markdown renderer")
	}
}

func TestCLIReferenceValidation(t *testing.T) {
	if err := validateHelpDescription("cmd", ""); err == nil {
		t.Fatal("empty description accepted")
	}
	if err := validateHelpDescription("cmd", strings.Repeat("a", cliReferenceMaxDescriptionLength+1)); err == nil {
		t.Fatal("overlong description accepted")
	}
	if err := validatePublicCommandName("overview"); err == nil {
		t.Fatal("overview command accepted")
	}
	if err := validatePublicCommandName("evidence"); err == nil {
		t.Fatal("evidence command accepted")
	}
	if err := validatePublicFlag("--managed"); err == nil {
		t.Fatal("--managed flag accepted")
	}
	if err := validatePublicFlag("--from-bootstrap"); err == nil {
		t.Fatal("--from-bootstrap flag accepted")
	}
	missingServe := cliReferenceDocument{
		Commands: []cliReferenceCommand{
			{
				Path:        []string{"w8ro", "gateway"},
				Description: "Run and inspect the gateway",
				Usage:       []string{"w8ro gateway <action> [arguments]"},
				Flags:       []cliReferenceFlag{},
				Actions: []cliReferenceAction{
					{
						Path:        []string{"w8ro", "gateway", "status"},
						Description: "Show gateway status",
						Usage:       []string{"w8ro gateway status [--json]"},
						Flags:       []cliReferenceFlag{},
					},
				},
			},
		},
	}
	if err := validateCLIReferenceDocument(missingServe); err == nil {
		t.Fatal("document missing gateway serve accepted")
	}
}

func buildCLIReferenceDocument() (cliReferenceDocument, []string, error) {
	rootHelp := CommandHelp("")
	if rootHelp == "" || !strings.HasSuffix(rootHelp, "\n") {
		return cliReferenceDocument{}, nil, fmt.Errorf("root help is not an LF-terminated block")
	}
	rootParsed, err := parseHelpBlock(rootHelp)
	if err != nil {
		return cliReferenceDocument{}, nil, fmt.Errorf("parse root help: %w", err)
	}
	if len(rootParsed.commands) == 0 {
		return cliReferenceDocument{}, nil, fmt.Errorf("root help listed zero commands")
	}

	doc := cliReferenceDocument{
		Commands: make([]cliReferenceCommand, 0, len(rootParsed.commands)),
	}
	paths := []string{""}

	for _, entry := range rootParsed.commands {
		if err := validateHelpDescription(entry.name, entry.description); err != nil {
			return cliReferenceDocument{}, nil, err
		}
		if err := validatePublicCommandName(entry.name); err != nil {
			return cliReferenceDocument{}, nil, err
		}

		cmdHelp := CommandHelp(entry.name)
		if cmdHelp == "" || !strings.HasSuffix(cmdHelp, "\n") {
			return cliReferenceDocument{}, nil, fmt.Errorf("help for %q is not an LF-terminated block", entry.name)
		}
		cmdParsed, err := parseHelpBlock(cmdHelp)
		if err != nil {
			return cliReferenceDocument{}, nil, fmt.Errorf("parse %q help: %w", entry.name, err)
		}
		if len(cmdParsed.usage) == 0 {
			return cliReferenceDocument{}, nil, fmt.Errorf("command %q has no usage lines", entry.name)
		}
		flags, err := buildCLIFlags(entry.name, cmdParsed.flags)
		if err != nil {
			return cliReferenceDocument{}, nil, err
		}
		paths = append(paths, entry.name)

		actions := make([]cliReferenceAction, 0, len(cmdParsed.actions))
		for _, act := range cmdParsed.actions {
			actionPath := entry.name + " " + act.name
			if err := validateHelpDescription(actionPath, act.description); err != nil {
				return cliReferenceDocument{}, nil, err
			}
			actionHelp := CommandHelp(actionPath)
			if actionHelp == "" || !strings.HasSuffix(actionHelp, "\n") {
				return cliReferenceDocument{}, nil, fmt.Errorf("help for %q is not an LF-terminated block", actionPath)
			}
			actionParsed, err := parseHelpBlock(actionHelp)
			if err != nil {
				return cliReferenceDocument{}, nil, fmt.Errorf("parse %q help: %w", actionPath, err)
			}
			if len(actionParsed.usage) == 0 {
				return cliReferenceDocument{}, nil, fmt.Errorf("action %q has no usage lines", actionPath)
			}
			if len(actionParsed.actions) != 0 {
				return cliReferenceDocument{}, nil, fmt.Errorf("action %q unexpectedly declares nested actions", actionPath)
			}
			actionFlags, err := buildCLIFlags(actionPath, actionParsed.flags)
			if err != nil {
				return cliReferenceDocument{}, nil, err
			}
			actions = append(actions, cliReferenceAction{
				Path:        []string{"w8ro", entry.name, act.name},
				Description: act.description,
				Usage:       actionParsed.usage,
				Flags:       actionFlags,
			})
			paths = append(paths, actionPath)
		}

		doc.Commands = append(doc.Commands, cliReferenceCommand{
			Path:        []string{"w8ro", entry.name},
			Description: entry.description,
			Usage:       cmdParsed.usage,
			Flags:       flags,
			Actions:     actions,
		})
	}

	if err := validateCLIReferenceDocument(doc); err != nil {
		return cliReferenceDocument{}, nil, err
	}
	return doc, paths, nil
}

func encodeCLIReferenceJSON(doc cliReferenceDocument) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(doc); err != nil {
		return nil, fmt.Errorf("encode CLI reference JSON: %w", err)
	}
	return buf.Bytes(), nil
}

func renderCLIReferenceMarkdown(doc cliReferenceDocument) ([]byte, error) {
	if len(doc.Commands) == 0 {
		return nil, fmt.Errorf("CLI reference document contains zero commands")
	}

	var out strings.Builder
	fmt.Fprintf(&out, "---\ntitle: %s\ndescription: %s\n---\n\n%s\n\n## Commands\n\n",
		cliReferenceMarkdownTitle,
		cliReferenceMarkdownDescription,
		cliReferenceMarkdownIntro,
	)

	for _, cmd := range doc.Commands {
		if len(cmd.Path) != 2 || cmd.Path[0] != "w8ro" || cmd.Path[1] == "" {
			return nil, fmt.Errorf("invalid command path %v", cmd.Path)
		}
		if cmd.Description == "" {
			return nil, fmt.Errorf("command %q has empty description", cmd.Path[1])
		}
		if len(cmd.Usage) == 0 {
			return nil, fmt.Errorf("command %q has no usage lines", cmd.Path[1])
		}
		name := cmd.Path[1]
		fmt.Fprintf(&out, "- [%s](#%s) — %s\n", formatMarkdownCodeSpan("w8ro "+name), strings.ToLower(name), cmd.Description)
	}

	for _, cmd := range doc.Commands {
		name := cmd.Path[1]
		fmt.Fprintf(&out, "\n## %s\n\n%s\n\n", name, cmd.Description)
		writeMarkdownCodeBlock(&out, cmd.Usage)
		writeMarkdownFlagList(&out, cmd.Flags)

		for _, act := range cmd.Actions {
			if len(act.Path) != 3 || act.Path[0] != "w8ro" || act.Path[1] != name || act.Path[2] == "" {
				return nil, fmt.Errorf("invalid action path %v", act.Path)
			}
			if act.Description == "" {
				return nil, fmt.Errorf("action %q has empty description", strings.Join(act.Path[1:], " "))
			}
			if len(act.Usage) == 0 {
				return nil, fmt.Errorf("action %q has no usage lines", strings.Join(act.Path[1:], " "))
			}
			fmt.Fprintf(&out, "\n### %s %s\n\n%s\n\n", name, act.Path[2], act.Description)
			writeMarkdownCodeBlock(&out, act.Usage)
			writeMarkdownFlagList(&out, act.Flags)
		}
	}

	return []byte(out.String()), nil
}

func writeMarkdownCodeBlock(out *strings.Builder, lines []string) {
	maxTicks := 2
	for _, line := range lines {
		run := 0
		for i := 0; i < len(line); i++ {
			if line[i] == '`' {
				run++
				if run > maxTicks {
					maxTicks = run
				}
			} else {
				run = 0
			}
		}
	}
	fence := strings.Repeat("`", maxTicks+1)
	out.WriteString(fence)
	out.WriteString("text\n")
	for _, line := range lines {
		out.WriteString(line)
		out.WriteByte('\n')
	}
	out.WriteString(fence)
	out.WriteByte('\n')
}

func writeMarkdownFlagList(out *strings.Builder, flags []cliReferenceFlag) {
	if len(flags) == 0 {
		return
	}
	out.WriteString("\nFlags:\n\n")
	for _, fl := range flags {
		fmt.Fprintf(out, "- %s — %s\n", formatMarkdownCodeSpan(fl.Flag), fl.Description)
	}
}

func formatMarkdownCodeSpan(value string) string {
	maxTicks := 0
	run := 0
	for i := 0; i < len(value); i++ {
		if value[i] == '`' {
			run++
			if run > maxTicks {
				maxTicks = run
			}
		} else {
			run = 0
		}
	}
	ticks := strings.Repeat("`", maxTicks+1)
	if strings.HasPrefix(value, "`") || strings.HasSuffix(value, "`") ||
		(len(value) > 0 && strings.HasPrefix(value, " ") && strings.HasSuffix(value, " ")) {
		return ticks + " " + value + " " + ticks
	}
	return ticks + value + ticks
}

type parsedHelpBlock struct {
	usage    []string
	commands []helpListItem
	actions  []helpListItem
	flags    []helpListItem
}

type helpListItem struct {
	name        string
	description string
}

func parseHelpBlock(block string) (parsedHelpBlock, error) {
	var parsed parsedHelpBlock
	lines := strings.Split(strings.TrimSuffix(block, "\n"), "\n")
	section := ""
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if !strings.HasPrefix(line, " ") {
			switch trimmed {
			case "Usage:":
				section = "usage"
			case "Commands:":
				section = "commands"
			case "Actions:":
				section = "actions"
			case "Flags:":
				section = "flags"
			default:
				section = "other"
			}
			continue
		}
		if !strings.HasPrefix(line, "  ") {
			return parsed, fmt.Errorf("unexpected indentation in line %q", line)
		}
		body := strings.TrimPrefix(line, "  ")
		switch section {
		case "usage":
			parsed.usage = append(parsed.usage, strings.TrimSpace(body))
		case "commands":
			item, err := splitNamedHelpColumn(body)
			if err != nil {
				return parsed, fmt.Errorf("Commands row %q: %w", line, err)
			}
			parsed.commands = append(parsed.commands, item)
		case "actions":
			item, err := splitNamedHelpColumn(body)
			if err != nil {
				return parsed, fmt.Errorf("Actions row %q: %w", line, err)
			}
			parsed.actions = append(parsed.actions, item)
		case "flags":
			item, err := splitHelpColumns(body)
			if err != nil {
				return parsed, fmt.Errorf("Flags row %q: %w", line, err)
			}
			parsed.flags = append(parsed.flags, item)
		}
	}
	return parsed, nil
}

func splitNamedHelpColumn(body string) (helpListItem, error) {
	space := strings.IndexByte(body, ' ')
	if space <= 0 {
		return helpListItem{}, fmt.Errorf("missing column separator in %q", body)
	}
	name := body[:space]
	description := strings.TrimSpace(body[space:])
	if description == "" {
		return helpListItem{}, fmt.Errorf("empty description in %q", body)
	}
	return helpListItem{name: name, description: description}, nil
}

func splitHelpColumns(body string) (helpListItem, error) {
	trimmed := strings.TrimSpace(body)
	for index := 0; index < len(trimmed)-1; index++ {
		if trimmed[index] == ' ' && trimmed[index+1] == ' ' {
			name := strings.TrimSpace(trimmed[:index])
			description := strings.TrimSpace(trimmed[index:])
			if name == "" || description == "" {
				return helpListItem{}, fmt.Errorf("empty column in %q", body)
			}
			return helpListItem{name: name, description: description}, nil
		}
	}
	return helpListItem{}, fmt.Errorf("missing column separator in %q", body)
}

func buildCLIFlags(owner string, raw []helpListItem) ([]cliReferenceFlag, error) {
	flags := make([]cliReferenceFlag, 0, len(raw))
	for _, item := range raw {
		if item.name == "-h, --help" || item.name == "-h" || item.name == "--help" {
			continue
		}
		if err := validatePublicFlag(item.name); err != nil {
			return nil, fmt.Errorf("%s: %w", owner, err)
		}
		if err := validateHelpDescription(owner+" "+item.name, item.description); err != nil {
			return nil, err
		}
		flags = append(flags, cliReferenceFlag{
			Flag:        item.name,
			Description: item.description,
		})
	}
	return flags, nil
}

func validatePublicCommandName(name string) error {
	switch name {
	case "overview", "evidence":
		return fmt.Errorf("forbidden public command %q appeared in help", name)
	}
	return nil
}

func validatePublicFlag(flag string) error {
	if strings.Contains(flag, "--from-bootstrap") || strings.Contains(flag, "--managed") {
		return fmt.Errorf("internal flag %q appeared in public help", flag)
	}
	return nil
}

func validateHelpDescription(subject, description string) error {
	if description == "" {
		return fmt.Errorf("%s has empty description", subject)
	}
	if utf8.RuneCountInString(description) > cliReferenceMaxDescriptionLength {
		return fmt.Errorf("%s description exceeds %d characters: %q", subject, cliReferenceMaxDescriptionLength, description)
	}
	return nil
}

func validateCLIReferenceDocument(doc cliReferenceDocument) error {
	hasGatewayServe := false
	for _, cmd := range doc.Commands {
		if len(cmd.Path) != 2 || cmd.Path[0] != "w8ro" {
			return fmt.Errorf("invalid command path %v", cmd.Path)
		}
		if cmd.Path[1] == "gateway" {
			for _, action := range cmd.Actions {
				if len(action.Path) == 3 && action.Path[2] == "serve" {
					hasGatewayServe = true
				}
			}
		}
	}
	if !hasGatewayServe {
		return fmt.Errorf("gateway serve action missing from CLI reference document")
	}
	return nil
}

func verifyCLIReferenceContractParity(t *testing.T, documentedPaths []string) {
	t.Helper()
	golden := loadCLIHelpGolden(t)

	documented := make(map[string]int, len(documentedPaths))
	for _, path := range documentedPaths {
		documented[path]++
	}

	for path := range golden {
		if documented[path] == 0 {
			t.Errorf("golden help section %q is missing from generated CLI reference", path)
		}
	}
	for path, count := range documented {
		if _, ok := golden[path]; !ok {
			t.Errorf("CLI reference includes %q without a golden help section", path)
		}
		if count > 1 {
			t.Errorf("CLI reference includes %q %d times", path, count)
		}
	}
	if len(documentedPaths) != len(slices.Compact(slices.Clone(documentedPaths))) {
		t.Errorf("CLI reference contains adjacent duplicate command paths")
	}
	if t.Failed() {
		t.FailNow()
	}
}

func firstLineDifference(generated, recorded []byte) string {
	genLines := strings.Split(string(generated), "\n")
	recLines := strings.Split(string(recorded), "\n")
	for index := 0; index < len(genLines) && index < len(recLines); index++ {
		if genLines[index] != recLines[index] {
			return fmt.Sprintf("line %d: generated %q, recorded %q", index+1, genLines[index], recLines[index])
		}
	}
	return fmt.Sprintf("generated %d bytes, recorded %d bytes", len(generated), len(recorded))
}

func TestUninstallHelpPurgeLineAlignment(t *testing.T) {
	help := CommandHelp("uninstall")
	const wantPurge = "      --purge             Also delete accounts and settings in ~/.w8ro\n"
	if !strings.Contains(help, wantPurge) {
		t.Fatalf("uninstall help missing aligned purge line:\n%s", help)
	}
	if strings.Contains(help, "Delete accounts and settings without prompting") {
		t.Fatalf("uninstall help still contains legacy purge text:\n%s", help)
	}
	for _, line := range strings.Split(help, "\n") {
		if strings.HasPrefix(line, "      --") || strings.HasPrefix(line, "  -h, --help") {
			descStart := strings.Index(line, "  ")
			// Every flag description begins at column 26.
			if len(line) <= 26 || line[25] != ' ' || line[26] == ' ' || descStart < 0 {
				t.Fatalf("flag alignment drift in line %q", line)
			}
		}
	}
}
