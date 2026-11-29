package tui

import (
	"reflect"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
)

func modelsSearchModel(rows []ModelRow) model {
	current := modelAtSize(96, 28)
	current.selection = 2
	current.screen = screenModelsList
	current.models = modelsFact{state: modelsReady, rows: rows}
	current.focus = focusContext
	return current.normalized()
}

func TestModelsSearchOpensAndEscapeClearsToFullList(t *testing.T) {
	current := modelsSearchModel([]ModelRow{
		testModelRow("host-a", "provider-a", "upstream-a", "Alpha"),
	})
	current = updateModel(t, current, keyText("/"))
	if !current.modelsSearch || current.modelsQuery != "" {
		t.Fatalf("search did not open cleanly: %#v", current)
	}
	current = updateModel(t, current, keyText("A"))
	if current.modelsQuery != "A" {
		t.Fatalf("search query = %q, want A", current.modelsQuery)
	}
	current = updateModel(t, current, keyCode(tea.KeyEscape))
	if current.modelsSearch || current.modelsQuery != "" ||
		current.screen != screenModelsList || current.selection != 2 {
		t.Fatalf(
			"Esc did not clear search at the full Models list: screen=%d selection=%d search=%t query=%q",
			current.screen,
			current.selection,
			current.modelsSearch,
			current.modelsQuery,
		)
	}
}

func TestModelsSearchTreatsNavigationLettersAsText(t *testing.T) {
	current := modelsSearchModel([]ModelRow{
		testModelRow("host-a", "provider-a", "upstream-a", "Alpha"),
		testModelRow("host-b", "provider-b", "upstream-b", "Beta"),
	})
	current = updateModel(t, current, keyText("/"))
	beforeSelection := current.modelSelection
	for _, character := range []string{"w", "s", "q", "?"} {
		updated, command := current.Update(keyText(character))
		if command != nil {
			t.Fatalf("search text %q returned a command", character)
		}
		current = updated.(model)
	}
	if current.modelsQuery != "wsq?" ||
		current.modelSelection != beforeSelection ||
		current.helpVisible ||
		current.screen != screenModelsList {
		t.Fatalf("search letters retained command semantics: %#v", current)
	}
}

func TestModelsSearchUsesArrowKeysForSelection(t *testing.T) {
	current := modelsSearchModel([]ModelRow{
		testModelRow("host-a", "provider-a", "upstream-a", "Alpha"),
		testModelRow("host-b", "provider-b", "upstream-b", "Beta"),
		testModelRow("host-c", "provider-c", "upstream-c", "Gamma"),
	})
	for index := range current.models.rows {
		current.models.rows[index].Capabilities = []string{"text"}
	}
	current = updateModel(t, current, keyText("/"))
	current = updateModel(t, current, keyCode(tea.KeyDown))
	if current.modelSelection != 1 {
		t.Fatalf("search Down selection = %d", current.modelSelection)
	}
	current = updateModel(t, current, keyText("s"))
	if current.modelsQuery != "s" || current.modelSelection != 0 {
		t.Fatalf("search s was not text or did not clamp: %#v", current)
	}
	current = updateModel(t, current, keyCode(tea.KeyUp))
	if current.modelSelection != 0 {
		t.Fatalf("search Up selection escaped lower bound: %d", current.modelSelection)
	}
}

func TestModelsSearchPreservesControlCInterrupt(t *testing.T) {
	for _, searchActive := range []bool{false, true} {
		current := modelsSearchModel([]ModelRow{
			testModelRow("host", "provider", "upstream", "Model"),
		})
		current.modelsSearch = searchActive
		updated, command := current.Update(
			tea.KeyPressMsg(tea.Key{Code: 'c', Mod: tea.ModCtrl}),
		)
		if _, ok := updated.(model); !ok || command == nil {
			t.Fatalf("ctrl+c active=%t returned %#v/%v", searchActive, updated, command)
		}
		if _, ok := command().(tea.QuitMsg); !ok {
			t.Fatalf("ctrl+c active=%t command = %T", searchActive, command())
		}
	}
}

func TestModelsSearchMatchesNameProviderRoutingFamilyAndCapabilitiesCaseInsensitively(t *testing.T) {
	rows := []ModelRow{
		testModelRow("host-a", "provider-a", "upstream-a", "Readable Alpha"),
		testModelRow("host-b", "provider-b", "upstream-b", "Beta"),
		testModelRow("HOST-FALLBACK", "provider-c", "upstream-c", ""),
	}
	rows[0].ProviderID = "Provider-Exact-Alpha"
	rows[1].ProviderID = "provider-exact-beta"
	rows[2].ProviderID = "provider-exact-fallback"
	rows[1].FamilyID = "special-family"
	rows[2].Capabilities = []string{"text", "thinking"}

	tests := []struct {
		query string
		host  string
	}{
		{query: "ALPHA", host: "host-a"},
		{query: "PROVIDER-EXACT-BETA", host: "host-b"},
		{query: "SPECIAL", host: "host-b"},
		{query: "THINK", host: "HOST-FALLBACK"},
		{query: "fallback", host: "HOST-FALLBACK"},
	}
	for _, test := range tests {
		filtered := filteredModelRows(rows, test.query)
		if len(filtered) != 1 || filtered[0].HostModelID != test.host {
			t.Fatalf("query %q = %#v", test.query, filtered)
		}
	}
	if filtered := filteredModelRows(rows, "provider-c"); len(filtered) != 0 {
		t.Fatalf("detail-only ProviderModelID became searchable: %#v", filtered)
	}

	filtered := filteredModelRows(rows, "")
	if len(filtered) != len(rows) {
		t.Fatalf("empty query changed row count: %d", len(filtered))
	}
	for index := range rows {
		if filtered[index].HostModelID != rows[index].HostModelID {
			t.Fatal("search reordered use-case rows")
		}
	}
}

func TestModelsSearchQueryChangeClampsSelectionAndResetsOffset(t *testing.T) {
	rows := []ModelRow{
		testModelRow("host-a", "provider-a", "upstream-a", "Zulu A"),
		testModelRow("host-b", "provider-b", "upstream-b", "Other"),
		testModelRow("host-c", "provider-c", "upstream-c", "Zulu C"),
		testModelRow("host-d", "provider-d", "upstream-d", "Other D"),
	}
	current := modelsSearchModel(rows)
	current.modelsSearch = true
	current.modelSelection = 3
	current.contextOffset = 2
	current = updateModel(t, current, keyText("z"))
	if current.modelSelection != 1 || current.contextOffset != 0 {
		t.Fatalf(
			"query change selection/offset = %d/%d, want 1/0",
			current.modelSelection,
			current.contextOffset,
		)
	}
	current.contextOffset = 1
	current = updateModel(t, current, keyCode(tea.KeyBackspace))
	if current.modelsQuery != "" || current.modelSelection != 1 ||
		current.contextOffset != 0 {
		t.Fatalf("Backspace did not update search deterministically: %#v", current)
	}
}

func TestModelsSearchNoMatchIsDistinctFromEmptyAndUnavailable(t *testing.T) {
	rows := []ModelRow{
		testModelRow("host", "provider", "upstream", "Alpha"),
	}
	noMatch := modelsListPresentation(
		modelsFact{state: modelsReady, rows: rows},
		0,
		80,
		true,
		"zzz",
	)
	empty := modelsListPresentation(
		modelsFact{state: modelsEmpty},
		0,
		80,
		false,
		"",
	)
	unavailable := modelsListPresentation(
		modelsFact{state: modelsUnavailable},
		0,
		80,
		false,
		"",
	)
	got := []string{noMatch.lines[0], empty.lines[0], unavailable.lines[0]}
	want := []string{
		"No models match your search.",
		"No models are available.",
		"Models could not be read.",
	}
	for index := range want {
		if got[index] != want[index] {
			t.Fatalf("state %d = %q, want %q", index, got[index], want[index])
		}
	}
}

func TestModelsSearchNoMatchWithSkippedRowsShowsBothFacts(t *testing.T) {
	presentation := modelsListPresentation(
		modelsFact{
			state: modelsReady,
			rows: []ModelRow{
				testModelRow("host", "provider", "upstream", "Alpha"),
			},
			skippedRows: 2,
		},
		0,
		80,
		true,
		"zzz",
	)
	want := []string{
		"No models match your search.",
		"Models skipped: 2.",
	}
	if len(presentation.lines) != len(want) {
		t.Fatalf("search+skipped lines = %#v", presentation.lines)
	}
	for index := range want {
		if presentation.lines[index] != want[index] {
			t.Fatalf(
				"search+skipped line %d = %q, want %q",
				index,
				presentation.lines[index],
				want[index],
			)
		}
	}
}

func TestModelsSearchNoMatchKeepsCatalogAndPresentationCountsSeparate(t *testing.T) {
	presentation := modelsListPresentation(
		modelsFact{
			state: modelsReady,
			rows: []ModelRow{
				testModelRow("host", "provider", "upstream", "Alpha"),
			},
			skippedRows:                   2,
			catalogVariantsOmitted:        3,
			modelCatalogIdentityConflicts: 4,
			modelCatalogRefreshRequired:   true,
		},
		0,
		80,
		true,
		"zzz",
	)
	want := []string{
		"No models match your search.",
		"Model catalog refresh required. Use Refresh All to retry.",
		"Catalog variants omitted: 3. Use Refresh All to retry.",
		"Model identity conflicts: 4.",
		"Models skipped: 2.",
	}
	if !reflect.DeepEqual(presentation.lines, want) {
		t.Fatalf("search notices = %#v, want %#v", presentation.lines, want)
	}
}

func TestModelsSearchEnterOpensCorrectFilteredDetail(t *testing.T) {
	rows := []ModelRow{
		testModelRow("host-alpha", "provider-alpha", "upstream-alpha", "Alpha"),
		testModelRow("host-beta", "provider-beta", "upstream-beta", "Beta"),
	}
	current := modelsSearchModel(rows)
	current = updateModel(t, current, keyText("/"))
	for _, character := range []string{"b", "E", "t", "A"} {
		current = updateModel(t, current, keyText(character))
	}
	current = updateModel(t, current, keyCode(tea.KeyEnter))
	if current.screen != screenModelDetail {
		t.Fatal("filtered Enter did not open detail")
	}
	detail := strings.Join(current.contextPresentation().lines, "\n")
	if !strings.Contains(detail, "Model ID for tools: host-beta") ||
		strings.Contains(detail, "host-alpha") {
		t.Fatalf("filtered detail opened wrong row: %q", detail)
	}
	current = updateModel(t, current, keyCode(tea.KeyEscape))
	if current.screen != screenRoot || current.selection != 2 ||
		current.modelsSearch || current.modelsQuery != "" {
		t.Fatalf(
			"detail Esc did not return to the Models root entry: screen=%d selection=%d search=%t query=%q",
			current.screen,
			current.selection,
			current.modelsSearch,
			current.modelsQuery,
		)
	}
}

func TestModelsSearchFooterOnlyAdvertisesCurrentModeKeys(t *testing.T) {
	current := modelsSearchModel([]ModelRow{
		testModelRow("host", "provider", "upstream", "Alpha"),
	})
	closed := stripRenderStyles(current.View().Content)
	for _, expected := range []string{"/ Search", "? Help", "Esc Back"} {
		if !strings.Contains(closed, expected) {
			t.Fatalf("closed footer omitted %q: %q", expected, closed)
		}
	}

	current = updateModel(t, current, keyText("/"))
	active := stripRenderStyles(current.View().Content)
	for _, expected := range []string{
		"Enter Open", "Esc Clear",
	} {
		if !strings.Contains(active, expected) {
			t.Fatalf("search footer omitted %q: %q", expected, active)
		}
	}
	for _, invalid := range []string{"/ Search", "? Help", "q Back", "↑/w Up", "Type Search", "↑/↓ Select", "Backspace Delete"} {
		if strings.Contains(active, invalid) {
			t.Fatalf("search footer advertised invalid key %q: %q", invalid, active)
		}
	}

	current = updateModel(t, current, keyText("z"))
	noMatch := stripRenderStyles(current.View().Content)
	if strings.Contains(noMatch, "Enter Open") ||
		!strings.Contains(noMatch, "Esc Clear") {
		t.Fatalf("no-match footer is inaccurate: %q", noMatch)
	}
}

func TestModelsSearchSizeMatrixIsBoundedAcrossModes(t *testing.T) {
	rows := make([]ModelRow, 20)
	for index := range rows {
		rows[index] = testModelRow(
			"host",
			"provider",
			"upstream",
			"Searchable model "+strings.Repeat("x", index+1),
		)
	}
	for _, size := range [][2]int{
		{120, 36}, {96, 28}, {72, 20}, {54, 14}, {40, 12},
	} {
		for _, active := range []bool{false, true} {
			current := modelAtSize(size[0], size[1])
			current.screen = screenModelsList
			current.models = modelsFact{state: modelsReady, rows: rows}
			current.modelsSearch = active
			current.modelsQuery = strings.Repeat("search", 20)
			current.contextOffset = 5
			current = current.normalized()
			rendered := current.View().Content
			if active {
				assertRenderBounds(t, rendered, size[0], size[1])
				if !strings.Contains(
					stripRenderStyles(rendered),
					"Esc Clear",
				) {
					t.Fatal("search mode footer omitted Esc Clear")
				}
			} else {
				assertShellFrame(t, rendered, size[0], size[1])
			}
		}

		detail := modelAtSize(size[0], size[1])
		detail.screen = screenModelDetail
		detail.models = modelsFact{state: modelsReady, rows: rows}
		detail.modelSelection = 10
		detail.contextOffset = 4
		detail = detail.normalized()
		assertShellFrame(t, detail.View().Content, size[0], size[1])
		if detail.layout.Mode != layoutTooSmall {
			help := updateModel(t, detail, keyText("?"))
			assertShellFrame(t, help.View().Content, size[0], size[1])
		}
	}
}
