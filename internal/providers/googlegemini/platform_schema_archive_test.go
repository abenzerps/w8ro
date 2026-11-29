package googlegemini

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
)

func TestHermesArchiveCanonicalMigrationSemanticIdentity(t *testing.T) {
	// Fingerprint of the decoded baseline archive, independently sorted and
	// indented before migration. Object key order is not a schema change.
	b, err := os.ReadFile("testdata/hermes-0.22.2/schemas.json")
	if err != nil {
		t.Fatal(err)
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	var value any
	if err := d.Decode(&value); err != nil {
		t.Fatal(err)
	}
	var canonical bytes.Buffer
	e := json.NewEncoder(&canonical)
	e.SetEscapeHTML(false)
	e.SetIndent("", "  ")
	if err := e.Encode(value); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(canonical.Bytes())
	if hex.EncodeToString(sum[:]) != "772627ff0ad7559f912cead96429ebdabb94b991fe52e63a54233ed0223dd068" {
		t.Fatal("Hermes archive semantics changed during canonical migration")
	}
}

func TestOpenClawSchemaArchivesAndWire(t *testing.T) {
	paths, err := filepath.Glob("testdata/openclaw-*/*.json")
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, path := range paths {
		name := filepath.Base(path)
		if name != "schemas.json" && name != "raw_schemas.json" {
			continue
		}
		count++
		t.Run(strings.TrimPrefix(path, "testdata/"), func(t *testing.T) {
			if filepath.Base(filepath.Dir(path)) != "openclaw-2026.7.1-2" {
				t.Fatal("new archive requires measured inventory assertions")
			}
			want := [3]int{8218, 11, 404}
			if name == "raw_schemas.json" {
				want = [3]int{9606, 14, 526}
			}
			assertOpenClawArchive(t, path, want)
		})
	}
	if count != 2 {
		t.Fatalf("archive file inventory: got %d, want 2", count)
	}
}
func assertOpenClawArchive(t *testing.T, path string, want [3]int) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var archive struct {
		Revision string `json:"source_revision"`
		Schemas  []struct {
			Kind, Name, Source string
			Parameters         json.RawMessage
		}
	}
	if json.Unmarshal(b, &archive) != nil || archive.Revision != "0790d9f593ad30c940ed93b5872a8cf6d6f3cf8c" || len(archive.Schemas) != 30 {
		t.Fatal("OpenClaw provenance/inventory")
	}
	var tools []app.ToolDeclaration
	seen := map[string]bool{}
	maxima := [3]int{}
	for _, record := range archive.Schemas {
		if record.Kind != "builtin" || !strings.HasPrefix(record.Source, "dist/") || !strings.Contains(record.Source, "::") || seen[record.Name] {
			t.Fatal("archive record identity")
		}
		seen[record.Name] = true
		var compact bytes.Buffer
		if json.Compact(&compact, record.Parameters) != nil {
			t.Fatal("invalid archived JSON")
		}
		var value any
		d := json.NewDecoder(bytes.NewReader(record.Parameters))
		d.UseNumber()
		if d.Decode(&value) != nil {
			t.Fatal("invalid archived JSON")
		}
		depth, nodes := archiveSchemaMetrics(value, 1)
		maxima[0] = max(maxima[0], compact.Len())
		maxima[1] = max(maxima[1], depth)
		maxima[2] = max(maxima[2], nodes)
		schema, err := app.NewToolSchema(record.Parameters)
		if err != nil {
			t.Fatalf("core rejection %s rule=%s", record.Name, app.ToolSchemaRule(err))
		}
		if schema.Validate() != nil {
			t.Fatal("schema validation")
		}
		if _, err := projectGoogleToolSchema(schema.JSON()); err != nil {
			t.Fatalf("projection rejection %s rule=%s", record.Name, app.ToolSchemaRule(err))
		}
		name, err := app.ParseToolName(record.Name)
		if err != nil {
			t.Fatal(err)
		}
		tool, err := app.NewToolDeclaration(name, "", schema)
		if err != nil {
			t.Fatal(err)
		}
		tools = append(tools, tool)
	}
	if maxima != want {
		t.Fatalf("measured maxima bytes/depth/nodes=%v, want %v", maxima, want)
	}
	account := executionTestAccount(t, personalKind, personalScope)
	request := executionTestRequest(t, "gemini", account, "publishers/google/models/gemini-test", false, tools)
	store, err := newSignatureStore(func() time.Time { return executionTestNow }, bytes.NewReader(make([]byte, 64)))
	if err != nil {
		t.Fatal(err)
	}
	wire, _, err := translateExecutionRequest(request, account, store)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(wire)
	var decoded struct {
		Tools []struct {
			Declarations []map[string]json.RawMessage `json:"functionDeclarations"`
		}
	}
	if json.Unmarshal(wire, &decoded) != nil || len(decoded.Tools) != 1 || len(decoded.Tools[0].Declarations) != len(tools) {
		t.Fatal("wire tool inventory")
	}
	for i, decl := range decoded.Tools[0].Declarations {
		if _, legacy := decl["parameters"]; legacy {
			t.Fatal("legacy wire parameters")
		}
		want, err := projectGoogleToolSchema(tools[i].Schema().JSON())
		if err != nil {
			t.Fatal(err)
		}
		assertGoogleSchemaJSON(t, decl["parametersJsonSchema"], want)
	}
	t.Logf("schemas=30 max bytes/depth/nodes=%v; core, projection, complete wire accepted", maxima)
}
