package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
)

func TestModelsDisplayNameEscapesNonprintingRunesWithoutChangingValue(t *testing.T) {
	name := "A\u202eB\u2066C\U000e0001 café \" \\ <>&"
	row := modelsCLIPresentationRow(t)
	row.DisplayName = &name
	result := app.ModelReadResult{Rows: []app.ModelPresentationRow{row}}
	text, err := renderModelsText(result)
	if err != nil {
		t.Fatal(err)
	}
	literal := `"A\u202eB\u2066C\udb40\udc01 café \" \\ \u003c\u003e\u0026"`
	want := "model provider host-visible provider-visible upstream-visible family-visible display_name=" + literal + " capabilities=text freshness=fresh\n"
	if string(text) != want {
		t.Fatal("text escape or field order changed")
	}
	encoded, err := renderModelsJSON(result)
	if err != nil || !bytes.Contains(encoded, []byte(`"display_name": `+literal)) {
		t.Fatal("JSON escape changed", err)
	}
	var decoded struct {
		Models []struct {
			DisplayName string `json:"display_name"`
		} `json:"models"`
	}
	if json.Unmarshal(encoded, &decoded) != nil || len(decoded.Models) != 1 || decoded.Models[0].DisplayName != name {
		t.Fatal("JSON value changed")
	}
	var textValue string
	if json.Unmarshal([]byte(literal), &textValue) != nil || textValue != name {
		t.Fatal("text literal value changed")
	}
	if string(quoteModelDisplayName("x\n\t\u00a0y")) != `"x\u000a\u0009\u00a0y"` {
		t.Fatal("nonprinting controls were not unicode escaped")
	}
}

func TestModelsFirstRunEmptyAndUnsafeStateRemainDistinct(t *testing.T) {
	for _, kind := range []string{"missing-root", "missing-state", "corrupt", "unreadable", "unsafe-root", "symlink"} {
		t.Run(kind, func(t *testing.T) {
			home := serviceLockTestHome(t)
			t.Setenv("HOME", home)
			root := filepath.Join(home, ".w8ro")
			if kind != "missing-root" {
				if err := os.Mkdir(root, 0700); err != nil {
					t.Fatal(err)
				}
			}
			statePath := filepath.Join(root, "state.json")
			switch kind {
			case "corrupt", "unreadable":
				if err := os.WriteFile(statePath, []byte("{"), 0600); err != nil {
					t.Fatal(err)
				}
				if kind == "unreadable" {
					if err := os.Chmod(statePath, 0000); err != nil {
						t.Fatal(err)
					}
				}
			case "unsafe-root":
				if err := os.Chmod(root, 0755); err != nil {
					t.Fatal(err)
				}
			case "symlink":
				if err := os.Symlink(filepath.Join(home, "absent"), statePath); err != nil {
					t.Fatal(err)
				}
			}
			before := rootHomeSnapshot(t, home)
			for _, jsonOutput := range []bool{false, true} {
				args := []string{"list"}
				if jsonOutput {
					args = append(args, "--json")
				}
				var out, stderr bytes.Buffer
				code := runModelsCommand(args, &out, &stderr, productionModelsComposer{})
				if strings.HasPrefix(kind, "missing-") {
					want := "models_empty\n"
					if jsonOutput {
						want = "{\n  \"schema_version\": 1,\n  \"models\": []\n}\n"
					}
					if code != 0 || out.String() != want || stderr.Len() != 0 {
						t.Fatalf("empty result %d/%q/%q", code, out.String(), stderr.String())
					}
				} else if code != 1 || out.Len() != 0 || stderr.String() != "w8ro: model_list_unavailable\n" {
					t.Fatalf("unsafe result %d/%q/%q", code, out.String(), stderr.String())
				}
			}
			if after := rootHomeSnapshot(t, home); before != after {
				t.Fatal("model listing changed files")
			}
		})
	}
}
