package hermes

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
)

func modelSyncFixture(t *testing.T, home, format, yamlModels, jsonModels string) string {
	t.Helper()
	if format == "config.yaml" {
		return writeHermesConfig(t, home, format, "# fixture\nmodel:\n  default: external/model\nproviders:\n  w8ro.com:\n    api: "+canonicalBaseURL()+
			" # preserve API comment\n    api_key: "+applyKeySentinel+"\n    transport: chat_completions\n"+yamlModels+
			"\n  other:\n    api: https://sentinel.invalid/v1 # preserve comment\n\nauxiliary: {}\nagent: {}")
	}
	return writeHermesConfig(t, home, format, "{ \r\n \"model\" : {\"default\":\"external/model\"}, \"providers\"  : {\n \"w8ro.com\" : { \"api\": \""+
		canonicalBaseURL()+"\", \"api_key\":\""+applyKeySentinel+"\", \"transport\":\"chat_completions\""+jsonModels+
		"}, \t\"other\":{\"api\":\"https:\\/\\/sentinel.invalid\\/v1\"} }, \"auxiliary\":{}, \"agent\":{} }")
}

func modelSyncPort(t *testing.T, home string, models *ModelSnapshot) (*platformPort, templateCredentialCoordinator) {
	t.Helper()
	key := mustGatewayKey(t, applyKeySentinel)
	t.Cleanup(key.Dispose)
	return &platformPort{adapter: mustAdapter(t, home), resolveModels: func(context.Context) (ModelSnapshot, error) {
		return *models, nil
	}}, templateCredentialCoordinator{key: key}
}

func TestModelSyncTransitionsPreserveForeignBytesAndNoOp(t *testing.T) {
	for name, formats := range map[string][]string{
		"yaml": {"config.yaml"}, "json": {"config.json"}, "dual": {"config.yaml", "config.json"},
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			paths := make([]string, 0, len(formats))
			for _, format := range formats {
				paths = append(paths, modelSyncFixture(t, home, format, "", ""))
			}
			if formats[0] == "config.yaml" {
				raw := readModelSyncConfig(t, paths[0])
				if err := os.WriteFile(paths[0], bytes.ReplaceAll(raw, []byte("\n"), []byte("\r\n")), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			original := make([][]byte, len(paths))
			for index, path := range paths {
				original[index] = readModelSyncConfig(t, path)
			}
			snapshot := ModelSnapshot{Available: true}
			port, coordinator := modelSyncPort(t, home, &snapshot)
			one := ModelDescriptor{ID: "vendor/one:alias"}
			two := ModelDescriptor{ID: "vendor/two", ImageInput: true}
			for _, step := range []struct {
				name   string
				models []ModelDescriptor
				flip   int
			}{
				{"insert", []ModelDescriptor{two, one}, 0},
				{"text_to_image", []ModelDescriptor{two, {ID: one.ID, ImageInput: true}}, 1},
				{"image_to_text", []ModelDescriptor{two, one}, -1},
				{"remove_model", []ModelDescriptor{one}, 0},
				{"add_model", []ModelDescriptor{one, two}, 0},
				{"reorder", []ModelDescriptor{two, one}, 0},
				{"empty_catalog", nil, 0},
			} {
				t.Run(step.name, func(t *testing.T) {
					snapshot.Models = step.models
					snapshot.ModelSyncUnavailable = false
					stamps, previous := captureModelSyncFiles(t, paths)
					assertModelSyncState(t, port, coordinator, app.PlatformModelListPending)
					status, err := port.SynchronizeModelList(t.Context(), coordinator)
					if err != nil || status != app.PlatformModelListCurrent {
						t.Fatalf("sync wrote status=%s err=%v", status, err)
					}
					for index, path := range paths {
						got := readModelSyncConfig(t, path)
						assertUnownedModelConfigBytes(t, formats[index], original[index], got)
						if formats[index] == "config.yaml" && bytes.Contains(bytes.ReplaceAll(got, []byte("\r\n"), nil), []byte("\n")) {
							t.Fatal("YAML line endings changed")
						}
						if formats[index] == "config.yaml" && (bytes.HasSuffix(got, []byte("\n")) != bytes.HasSuffix(original[index], []byte("\n"))) {
							t.Fatal("YAML final newline changed")
						}
						if statModelSyncFile(t, path).ModTime().Equal(stamps[index]) {
							t.Fatal("the changed model list was not written")
						}
						if step.flip != 0 {
							assertOnlyModelFlagChanged(t, step.flip, previous[index], got)
						}
					}
					stamps, previous = captureModelSyncFiles(t, paths)
					assertModelSyncState(t, port, coordinator, app.PlatformModelListCurrent)
					status, err = port.SynchronizeModelList(t.Context(), coordinator)
					if err != nil || status != app.PlatformModelListCurrent {
						t.Fatalf("repeat sync status=%s err=%v", status, err)
					}
					assertModelSyncFilesUnchanged(t, paths, stamps, previous)
					snapshot.ModelSyncUnavailable = true
					assertModelSyncState(t, port, coordinator, app.PlatformModelListUnavailable)
					status, err = port.SynchronizeModelList(t.Context(), coordinator)
					if err != nil || status != app.PlatformModelListUnavailable {
						t.Fatalf("guarded sync status=%s err=%v", status, err)
					}
					assertModelSyncFilesUnchanged(t, paths, stamps, previous)
				})
			}
		})
	}
}

func TestYAMLModelSyncRepairsImplicitModelKeys(t *testing.T) {
	for _, id := range []string{
		"y", "N", "Yes", "NO", "true", "false", "ON", "Off", "null", "NULL", "~",
		"123", "1.5", "077", "0xFF", "-0b10", "1:20", "1:20.5", "1.5e-3", ".NaN", "-.Inf",
		"2026-01-02", "2026-01-02T03:04:05Z",
	} {
		t.Run(id, func(t *testing.T) {
			home := t.TempDir()
			value := "\n        supports_vision: false\n"
			if id == "true" {
				value = " {}\n"
			}
			path := modelSyncFixture(t, home, "config.yaml", "    models:\n      "+id+":"+value, "")
			// An empty entry or a flag difference still requires rewriting the key.
			snapshot := ModelSnapshot{Available: true, Models: []ModelDescriptor{{ID: id, ImageInput: true}}}
			port, coordinator := modelSyncPort(t, home, &snapshot)
			assertModelSyncState(t, port, coordinator, app.PlatformModelListPending)
			if status, err := port.SynchronizeModelList(t.Context(), coordinator); err != nil || status != app.PlatformModelListCurrent {
				t.Fatalf("model sync status=%s err=%v", status, err)
			}
			got := readModelSyncConfig(t, path)
			if !bytes.Contains(got, []byte(`"`+id+`":`+"\n        supports_vision: true")) || bytes.HasSuffix(got, []byte("\n")) {
				t.Fatal("expected a quoted key and preservation of the final line")
			}
			stamps, raw := captureModelSyncFiles(t, []string{path})
			assertModelSyncState(t, port, coordinator, app.PlatformModelListCurrent)
			if status, err := port.SynchronizeModelList(t.Context(), coordinator); err != nil || status != app.PlatformModelListCurrent {
				t.Fatalf("repeat sync status=%s err=%v", status, err)
			}
			assertModelSyncFilesUnchanged(t, []string{path}, stamps, raw)
		})
	}
}

func TestYAMLModelSyncStringKeysAndBooleanSpellingsStayCurrent(t *testing.T) {
	home := t.TempDir()
	list := "    models:\n      \"true\":\n        supports_vision: True\n      _123:\n        supports_vision: TRUE\n" +
		"      08:\n        supports_vision: False\n      tRuE:\n        supports_vision: FALSE\n"
	path := modelSyncFixture(t, home, "config.yaml", list, "")
	snapshot := ModelSnapshot{Available: true, Models: []ModelDescriptor{
		{ID: "true", ImageInput: true}, {ID: "_123", ImageInput: true}, {ID: "08"}, {ID: "tRuE"},
	}}
	port, coordinator := modelSyncPort(t, home, &snapshot)
	stamps, raw := captureModelSyncFiles(t, []string{path})
	assertModelSyncState(t, port, coordinator, app.PlatformModelListCurrent)
	if status, err := port.SynchronizeModelList(t.Context(), coordinator); err != nil || status != app.PlatformModelListCurrent {
		t.Fatalf("model sync status=%s err=%v", status, err)
	}
	assertModelSyncFilesUnchanged(t, []string{path}, stamps, raw)
}

func TestModelSyncRemovesEmptyMappingAndPreservesLastKnownGood(t *testing.T) {
	home := t.TempDir()
	path := modelSyncFixture(t, home, "config.yaml", "    models: {}\n", "")
	paths := []string{path}
	snapshot := ModelSnapshot{Available: true}
	port, coordinator := modelSyncPort(t, home, &snapshot)
	assertModelSyncState(t, port, coordinator, app.PlatformModelListPending)
	if status, err := port.SynchronizeModelList(t.Context(), coordinator); err != nil || status != app.PlatformModelListCurrent {
		t.Fatalf("empty mapping sync status=%s err=%v", status, err)
	}
	stamps, raw := captureModelSyncFiles(t, paths)
	if bytes.Contains(raw[0], []byte("    models:")) {
		t.Fatal("empty model mapping should be removed")
	}
	if status, err := port.SynchronizeModelList(t.Context(), coordinator); err != nil || status != app.PlatformModelListCurrent {
		t.Fatalf("repeat empty model sync status=%s err=%v", status, err)
	}
	assertModelSyncFilesUnchanged(t, paths, stamps, raw)

	snapshot.Models = []ModelDescriptor{{ID: "vendor/last-known", ImageInput: true}}
	if status, err := port.SynchronizeModelList(t.Context(), coordinator); err != nil || status != app.PlatformModelListCurrent {
		t.Fatalf("model sync status=%s err=%v", status, err)
	}
	stamps, raw = captureModelSyncFiles(t, paths)
	for _, guarded := range []ModelSnapshot{
		{Available: false},
		{Available: true, ModelSyncUnavailable: true, Models: []ModelDescriptor{{ID: "vendor/different"}}},
	} {
		snapshot = guarded
		assertModelSyncState(t, port, coordinator, app.PlatformModelListUnavailable)
		if status, err := port.SynchronizeModelList(t.Context(), coordinator); err != nil || status != app.PlatformModelListUnavailable {
			t.Fatalf("guarded sync status=%s err=%v", status, err)
		}
		assertModelSyncFilesUnchanged(t, paths, stamps, raw)
	}
}

func TestModelSyncOwnedMalformedAndNull(t *testing.T) {
	for _, test := range []struct {
		name, yaml, json string
		pending          bool
	}{
		{"null_list", "    models: null\n", ",\"models\":null", true},
		{"null_model", "    models:\n      vendor/model: ~\n", ",\"models\":{\"vendor/model\":null}", true},
		{"quoted_flags", "    models:\n      vendor/model:\n        supports_vision: \"true\"\n", ",\"models\":{\"vendor/model\":{\"supports_vision\":\"false\"}}", false},
		{"non_boolean_flags", "    models:\n      vendor/model:\n        supports_vision: tRuE\n", ",\"models\":{\"vendor/model\":{\"supports_vision\":1}}", false},
		{"unrecognized_fields", "    models:\n      vendor/model:\n        visual: true\n", ",\"models\":{\"vendor/model\":{\"supports_vision\":false,\"visual\":true}}", false},
		{"non_mapping", "    models: []\n", ",\"models\":[]", false},
		{"duplicate_model", "    models:\n      vendor/model: null\n      vendor/model: null\n", ",\"models\":{\"vendor/model\":null,\"vendor/model\":null}", false},
		{"duplicate_flag", "    models:\n      vendor/model:\n        supports_vision: true\n        supports_vision: false\n", ",\"models\":{\"vendor/model\":{\"supports_vision\":true,\"supports_vision\":false}}", false},
	} {
		for _, format := range []string{"config.yaml", "config.json"} {
			t.Run(test.name+"/"+format, func(t *testing.T) {
				home := t.TempDir()
				yaml, json := "", ""
				if format == "config.yaml" {
					yaml = test.yaml
				} else {
					json = test.json
				}
				paths := []string{modelSyncFixture(t, home, "config.yaml", yaml, ""), modelSyncFixture(t, home, "config.json", "", json)}
				snapshot := ModelSnapshot{Available: true, Models: []ModelDescriptor{{ID: "vendor/model", ImageInput: true}}}
				port, coordinator := modelSyncPort(t, home, &snapshot)
				stamps, raw := captureModelSyncFiles(t, paths)
				if test.pending {
					assertModelSyncState(t, port, coordinator, app.PlatformModelListPending)
				}
				status, err := port.SynchronizeModelList(t.Context(), coordinator)
				if test.pending {
					if err != nil || status != app.PlatformModelListCurrent {
						t.Fatalf("null sync status=%s err=%v", status, err)
					}
					assertModelSyncState(t, port, coordinator, app.PlatformModelListCurrent)
				} else {
					if status != app.PlatformModelListBlocked {
						t.Fatalf("malformed sync status=%s err=%v", status, err)
					}
					assertModelSyncFilesUnchanged(t, paths, stamps, raw)
				}
			})
		}
	}
}

func TestModelSyncFlagEditPreservesFormatting(t *testing.T) {
	for _, format := range []string{"config.yaml", "config.json"} {
		t.Run(format, func(t *testing.T) {
			home := t.TempDir()
			path := modelSyncFixture(t, home, format,
				"    models: # catalog\n\n      vendor/model:\n        supports_vision:  false # keep flag comment\n",
				`, "models"   :  {"vendor\/model":{"supports_vision"   :  false }} `)
			before := readModelSyncConfig(t, path)
			snapshot := ModelSnapshot{Available: true, Models: []ModelDescriptor{{ID: "vendor/model", ImageInput: true}}}
			port, coordinator := modelSyncPort(t, home, &snapshot)
			status, err := port.SynchronizeModelList(t.Context(), coordinator)
			if status != app.PlatformModelListCurrent || err != nil {
				t.Fatalf("formatted model list sync status=%s err=%v", status, err)
			}
			assertOnlyModelFlagChanged(t, 1, before, readModelSyncConfig(t, path))
		})
	}
}

func TestJSONModelSyncRemovesFirstOrMiddleMember(t *testing.T) {
	for _, first := range []bool{true, false} {
		home := t.TempDir()
		path := modelSyncFixture(t, home, "config.json", "", "")
		want := readModelSyncConfig(t, path)
		models := []byte(`"\u006dodels" : {"id":{"supports_vision":false}},`)
		field := []byte(`"api":`)
		if !first {
			field = []byte(`"transport":`)
		}
		at := bytes.Index(want, field)
		raw := spliceReplace(want, at, at, models)
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		snapshot := ModelSnapshot{Available: true}
		port, coordinator := modelSyncPort(t, home, &snapshot)
		status, err := port.SynchronizeModelList(t.Context(), coordinator)
		if status != app.PlatformModelListCurrent || err != nil {
			t.Fatalf("empty model list sync status=%s err=%v", status, err)
		}
		if !bytes.Equal(readModelSyncConfig(t, path), want) {
			t.Fatal("removing the models member changed other JSON bytes")
		}
	}
}

func TestDualModelSyncStaleBeforeRenameLeavesOtherFileUntouched(t *testing.T) {
	home := t.TempDir()
	yaml := modelSyncFixture(t, home, "config.yaml", "", "")
	json := modelSyncFixture(t, home, "config.json", "", "")
	snapshot := ModelSnapshot{Available: true, Models: []ModelDescriptor{{ID: "vendor/model", ImageInput: true}}}
	port, coordinator := modelSyncPort(t, home, &snapshot)
	stamps, before := captureModelSyncFiles(t, []string{yaml, json})
	foreignWrite := append(bytes.Clone(before[1]), '\n')
	port.adapter.beforeRename = func() {
		if err := os.WriteFile(json, foreignWrite, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	status, err := port.SynchronizeModelList(t.Context(), coordinator)
	if status != app.PlatformModelListPending || !isCode(err, CodeApplyStale) {
		t.Fatalf("stale sync status=%s err=%v", status, err)
	}
	assertModelSyncFilesUnchanged(t, []string{yaml}, stamps[:1], before[:1])
	if !bytes.Equal(readModelSyncConfig(t, json), foreignWrite) {
		t.Fatal("sync overwrote a foreign write")
	}
}

func assertModelSyncState(t *testing.T, port *platformPort, coordinator templateCredentialCoordinator, want app.PlatformModelListStatus) {
	t.Helper()
	inspected, err := port.InspectModelList(t.Context(), coordinator)
	if err != nil {
		t.Fatal(err)
	}
	view := inspected.View()
	if view.ModelList != want || view.EndpointVisibility != app.PlatformEndpointVisible || view.ConnectionIssue != "" {
		t.Fatalf("model inspection = %+v, want %s with a visible connection", view, want)
	}
}

func assertUnownedModelConfigBytes(t *testing.T, format string, before, after []byte) {
	t.Helper()
	if format == "config.yaml" {
		prefix, suffix, found := strings.Cut(string(before), "\r\n\r\n  other:")
		if !found || !bytes.HasPrefix(after, []byte(prefix+"\r\n")) || !bytes.HasSuffix(after, []byte("\r\n  other:"+suffix)) {
			t.Fatal("YAML bytes outside the models span changed")
		}
		return
	}
	prefix, _, found := strings.Cut(string(before), "\"w8ro.com\" : {")
	_, suffix, foundEnd := strings.Cut(string(before), ", \t\"other\":")
	if !found || !foundEnd || !bytes.HasPrefix(after, []byte(prefix+"\"w8ro.com\" : {")) || !bytes.HasSuffix(after, []byte(", \t\"other\":"+suffix)) {
		t.Fatal("JSON bytes outside the owned provider span changed")
	}
}

func assertOnlyModelFlagChanged(t *testing.T, flip int, before, after []byte) {
	t.Helper()
	old, next := []byte("false"), []byte("true")
	if flip < 0 {
		before, after = after, before
	}
	last := bytes.LastIndex(before, old)
	if last < 0 || !bytes.Equal(spliceReplace(before, last, last+len(old), next), after) {
		t.Fatal("a capability edit changed bytes outside its flag")
	}
}

func captureModelSyncFiles(t *testing.T, paths []string) ([]time.Time, [][]byte) {
	t.Helper()
	stamp := time.Unix(1500000000, 0)
	stamps, raw := make([]time.Time, len(paths)), make([][]byte, len(paths))
	for i, path := range paths {
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatal(err)
		}
		stamps[i], raw[i] = statModelSyncFile(t, path).ModTime(), readModelSyncConfig(t, path)
	}
	return stamps, raw
}

func assertModelSyncFilesUnchanged(t *testing.T, paths []string, stamps []time.Time, raw [][]byte) {
	t.Helper()
	for i, path := range paths {
		if !statModelSyncFile(t, path).ModTime().Equal(stamps[i]) || !bytes.Equal(readModelSyncConfig(t, path), raw[i]) {
			t.Fatal("model sync changed a guarded or current file")
		}
	}
}

func readModelSyncConfig(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func statModelSyncFile(t *testing.T, path string) os.FileInfo {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("config is unavailable or not private: %v", err)
	}
	return info
}
