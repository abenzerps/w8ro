package googlegemini

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
)

func TestOpenCodeV214CorpusToolSchemasProjectToGoogle(t *testing.T) {
	raw, err := os.ReadFile("../../gateway/testdata/opencode-v2.1.4/first_tool_turn.json")
	if err != nil {
		t.Fatal(err)
	}
	var body struct {
		Tools []struct {
			Function struct {
				Name       string          `json:"name"`
				Parameters json.RawMessage `json:"parameters"`
			} `json:"function"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Tools) != 12 {
		t.Fatalf("tool count = %d, want 12", len(body.Tools))
	}
	for _, tool := range body.Tools {
		schema, err := app.NewToolSchema(tool.Function.Parameters)
		if err != nil {
			t.Errorf("%s: app schema rejected: %v", tool.Function.Name, err)
			continue
		}
		if _, err := projectGoogleToolSchema(schema.JSON()); err != nil {
			t.Errorf("%s: google projection rejected: %v", tool.Function.Name, err)
		}
	}
}
