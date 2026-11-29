package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var corpusDirectories = []string{
	"hermes-v0.22.5",
	"openclaw-2026.10.7",
	"opencode-v2.1.4",
	"generic-openai-sdk",
}

type corpusFormatRow struct {
	format string
	file   string
	source string
}

type corpusExpectation struct {
	code  GatewayDecodeLocalCode
	param string
}

var corpusExpected = map[string]corpusExpectation{
	"hermes-v0.22.5/developer_role.json":         {},
	"hermes-v0.22.5/image_part.json":             {},
	"hermes-v0.22.5/list_tool_result.json":       {},
	"hermes-v0.22.5/long_tool_session.json":      {},
	"hermes-v0.22.5/parallel_tool_turn.json":     {},
	"hermes-v0.22.5/reasoning_content.json":      {},
	"hermes-v0.22.5/undefined_history_tool.json": {},
	"hermes-v0.22.5/user_name.json":              {},

	"openclaw-2026.10.7/store_false.json":          {},
	"openclaw-2026.10.7/prompt_cache_key.json":     {},
	"openclaw-2026.10.7/reasoning_effort.json":     {},
	"openclaw-2026.10.7/stream_options.json":       {},
	"openclaw-2026.10.7/tools_empty.json":          {},
	"openclaw-2026.10.7/stop.json":                 {code: LocalCodeUnsupportedParameter, param: "stop"},
	"openclaw-2026.10.7/tool_choice_required.json": {code: LocalCodeUnsupportedParameter, param: "tool_choice"},
	"openclaw-2026.10.7/frequency_penalty.json":    {code: LocalCodeUnsupportedParameter, param: "frequency_penalty"},
	"openclaw-2026.10.7/presence_penalty.json":     {code: LocalCodeUnsupportedParameter, param: "presence_penalty"},
	"openclaw-2026.10.7/seed.json":                 {},

	"opencode-v2.1.4/title.json":                        {},
	"opencode-v2.1.4/first_tool_turn.json":              {},
	"opencode-v2.1.4/continuation.json":                 {},
	"opencode-v2.1.4/compaction_no_tools.json":          {},
	"opencode-v2.1.4/compaction_with_tool_history.json": {},
	"opencode-v2.1.4/media_warning_user.json":           {},
	"opencode-v2.1.4/subagent_child.json":               {},
	"opencode-v2.1.4/execute_result.json":               {},
	"opencode-v2.1.4/plan_agent.json":                   {},
	"opencode-v2.1.4/tool_choice_none.json":             {},

	"generic-openai-sdk/parallel_tool_calls.json":    {},
	"generic-openai-sdk/user.json":                   {},
	"generic-openai-sdk/metadata.json":               {},
	"generic-openai-sdk/tool_call_index.json":        {},
	"generic-openai-sdk/extra_content.json":          {},
	"generic-openai-sdk/empty_assistant.json":        {},
	"generic-openai-sdk/empty_text.json":             {},
	"generic-openai-sdk/tools_empty.json":            {},
	"generic-openai-sdk/n_one.json":                  {},
	"generic-openai-sdk/n_two.json":                  {code: LocalCodeUnsupportedParameter, param: "n"},
	"generic-openai-sdk/logprobs_false.json":         {},
	"generic-openai-sdk/logprobs_true.json":          {code: LocalCodeUnsupportedParameter, param: "logprobs"},
	"generic-openai-sdk/top_logprobs_zero.json":      {},
	"generic-openai-sdk/top_logprobs_positive.json":  {code: LocalCodeUnsupportedParameter, param: "top_logprobs"},
	"generic-openai-sdk/stop_empty.json":             {},
	"generic-openai-sdk/penalty_zero.json":           {},
	"generic-openai-sdk/penalty_nonzero.json":        {code: LocalCodeUnsupportedParameter, param: "frequency_penalty"},
	"generic-openai-sdk/modalities_text.json":        {},
	"generic-openai-sdk/modalities_audio.json":       {code: LocalCodeUnsupportedParameter, param: "modalities"},
	"generic-openai-sdk/audio.json":                  {code: LocalCodeUnsupportedParameter, param: "audio"},
	"generic-openai-sdk/functions.json":              {code: LocalCodeUnsupportedParameter, param: "functions"},
	"generic-openai-sdk/function_call.json":          {code: LocalCodeUnsupportedParameter, param: "function_call"},
	"generic-openai-sdk/tool_choice_auto.json":       {},
	"generic-openai-sdk/tool_choice_function.json":   {code: LocalCodeUnsupportedParameter, param: "tool_choice"},
	"generic-openai-sdk/tool_choice_none.json":       {},
	"generic-openai-sdk/response_format.json":        {code: LocalCodeUnsupportedResponseFormat},
	"generic-openai-sdk/tool_parameters_absent.json": {},
	"generic-openai-sdk/cache_control.json":          {},
}

var (
	corpusFormatName = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
	corpusSourceRef  = regexp.MustCompile(`^[A-Za-z0-9_./-]+\.[A-Za-z0-9]+:[0-9]+(-[0-9]+)?$`)
	corpusCommit     = regexp.MustCompile(`^[0-9a-f]{7,40}$`)
)

func TestClientRequestCorpusMatchesDocumentedFormats(t *testing.T) {
	seenFiles := make(map[string]struct{}, len(corpusExpected))
	for _, directory := range corpusDirectories {
		root := filepath.Join("testdata", directory)
		readme, err := os.ReadFile(filepath.Join(root, "README.md"))
		if err != nil {
			t.Fatal(err)
		}
		corpusMetadata(t, directory, string(readme))
		rows := corpusFormatRows(t, directory, string(readme))
		entries, err := os.ReadDir(root)
		if err != nil {
			t.Fatal(err)
		}
		files := make(map[string]struct{})
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
				continue
			}
			files[entry.Name()] = struct{}{}
		}
		if len(rows) != len(files) {
			t.Fatalf("%s documents %d formats for %d JSON inputs", directory, len(rows), len(files))
		}
		listed := make(map[string]struct{}, len(rows))
		for _, row := range rows {
			if !corpusFormatName.MatchString(row.format) {
				t.Errorf("%s has invalid format name %q", directory, row.format)
			}
			if !strings.HasSuffix(row.file, ".json") || strings.ContainsAny(row.file, `/\`) {
				t.Errorf("%s format %q has invalid file %q", directory, row.format, row.file)
			}
			if _, duplicate := listed[row.file]; duplicate {
				t.Errorf("%s lists %q more than once", directory, row.file)
			}
			listed[row.file] = struct{}{}
			if _, present := files[row.file]; !present {
				t.Errorf("%s lists missing file %q", directory, row.file)
			}
			if !corpusSourceRef.MatchString(row.source) {
				t.Errorf("%s format %q lacks a file:line source note: %q", directory, row.format, row.source)
			}
			corpusInput(t, filepath.Join(root, row.file))
			seenFiles[directory+"/"+row.file] = struct{}{}
		}
		for file := range files {
			if _, present := listed[file]; !present {
				t.Errorf("%s does not document input %q", directory, file)
			}
		}
	}
	if len(seenFiles) != len(corpusExpected) {
		t.Fatalf("documented corpus files = %d, expected classification table = %d", len(seenFiles), len(corpusExpected))
	}
	for path := range seenFiles {
		if _, present := corpusExpected[path]; !present {
			t.Errorf("corpus file %q has no expected classification", path)
		}
	}
}

func TestClientRequestCorpusExpectedClassification(t *testing.T) {
	for path, want := range corpusExpected {
		t.Run(path, func(t *testing.T) {
			body, err := os.ReadFile(filepath.Join("testdata", filepath.FromSlash(path)))
			if err != nil {
				t.Fatal(err)
			}
			normalized := strings.ReplaceAll(string(body), "SENTINEL_HOST_MODEL", "chat-host-model")
			request := httptest.NewRequest(
				http.MethodPost,
				"http://"+Address+chatCompletionsPath,
				strings.NewReader(normalized),
			)
			request.ContentLength = int64(len(normalized))
			result := decodeChatRequestClassified(request)
			if result.localCode != want.code || result.param != want.param {
				t.Fatalf(
					"classification = %q/%q, want %q/%q",
					result.localCode, result.param, want.code, want.param,
				)
			}
			if want.code == "" && len(result.request.messages) == 0 {
				t.Fatal("accepted corpus input normalized to zero messages")
			}
		})
	}
}

func corpusMetadata(t *testing.T, directory string, readme string) {
	t.Helper()
	client, commit := "", ""
	for _, line := range strings.Split(readme, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "- Client:"):
			client = strings.TrimSpace(strings.TrimPrefix(line, "- Client:"))
		case strings.HasPrefix(line, "- Commit:"):
			commit = strings.TrimSpace(strings.TrimPrefix(line, "- Commit:"))
		}
	}
	if client == "" {
		t.Errorf("%s README has no client version note", directory)
	}
	if !corpusCommit.MatchString(commit) {
		t.Errorf("%s README has invalid commit note %q", directory, commit)
	}
}

func corpusFormatRows(t *testing.T, directory string, readme string) []corpusFormatRow {
	t.Helper()
	inFormats := false
	rows := make([]corpusFormatRow, 0, 16)
	for _, line := range strings.Split(readme, "\n") {
		line = strings.TrimSpace(line)
		if line == "## Formats" {
			inFormats = true
			continue
		}
		if inFormats && strings.HasPrefix(line, "## ") {
			break
		}
		if !inFormats || !strings.HasPrefix(line, "|") {
			continue
		}
		cells := strings.Split(strings.Trim(line, "|"), "|")
		if len(cells) != 3 {
			t.Errorf("%s format row has %d columns: %q", directory, len(cells), line)
			continue
		}
		for index := range cells {
			cells[index] = strings.TrimSpace(cells[index])
		}
		if cells[0] == "Format" || strings.HasPrefix(cells[0], "---") {
			continue
		}
		rows = append(rows, corpusFormatRow{format: cells[0], file: cells[1], source: cells[2]})
	}
	if len(rows) == 0 {
		t.Errorf("%s README has an empty format list", directory)
	}
	return rows
}

func corpusInput(t *testing.T, path string) {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !json.Valid(body) {
		t.Errorf("%s is not valid JSON", path)
		return
	}
	var request map[string]json.RawMessage
	if err := json.Unmarshal(body, &request); err != nil {
		t.Errorf("%s is not a JSON object: %v", path, err)
		return
	}
	var messages []json.RawMessage
	if err := json.Unmarshal(request["messages"], &messages); err != nil || len(messages) == 0 {
		t.Errorf("%s has no non-empty messages array", path)
	}
}
