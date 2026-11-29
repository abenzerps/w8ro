package tui

import (
	"context"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

func testModelRow(
	hostID, providerID, upstreamID, displayName string,
) ModelRow {
	return ModelRow{
		ProviderID:               "provider",
		HostModelID:              hostID,
		ProviderModelID:          providerID,
		UpstreamExecutionModelID: upstreamID,
		FamilyID:                 "family",
		DisplayName:              displayName,
		Capabilities:             []string{"image_input", "text"},
		Freshness:                "fresh",
	}
}

func TestModelsListPreservesOrderNamesAndHidesDetailIDs(t *testing.T) {
	rows := []ModelRow{
		testModelRow(
			"host-z",
			"provider-model-secret-z",
			"upstream-secret-z",
			"Friendly Z",
		),
		testModelRow(
			"host-a",
			"provider-model-secret-a",
			"upstream-secret-a",
			"",
		),
	}
	rows[0].ProviderID = "Provider-Exact-Z"
	rows[0].FamilyID = "family-hidden-z"
	rows[1].ProviderID = "provider-exact-a"
	rows[1].FamilyID = "family-hidden-a"
	presentation := modelsListPresentation(
		modelsFact{state: modelsReady, rows: rows},
		0,
		120,
		false,
		"",
	)
	if len(presentation.lines) != 2 ||
		!strings.HasPrefix(presentation.lines[0], "Friendly Z · Provider-Exact-Z · Text, Images") ||
		!strings.HasPrefix(presentation.lines[1], "host-a     · provider-exact-a · Text, Images") {
		t.Fatalf("model rows were reordered or misnamed: %#v", presentation.lines)
	}
	for _, line := range presentation.lines {
		if strings.Contains(line, "provider-model-secret") ||
			strings.Contains(line, "upstream-secret") ||
			strings.Contains(line, "family-hidden") {
			t.Fatalf("list leaked detail-only identity: %q", line)
		}
		if !strings.Contains(line, "Text, Images") {
			t.Fatalf("list capability summary missing: %q", line)
		}
	}
}

func TestModelListBoundsCapabilitiesAndKeepsStale(t *testing.T) {
	row := testModelRow("long-host", "provider-model", "upstream-model", "A very long readable model name")
	row.Freshness = "stale"
	full := modelListLine(row, 120)
	compact := modelListLine(row, 32)
	if !strings.Contains(full, "Text, Images") || strings.Contains(compact, "caps") ||
		strings.Contains(compact, "provider") || strings.Contains(compact, "family") ||
		!strings.HasSuffix(compact, " · Stale") || lipgloss.Width(compact) > 32 {
		t.Fatalf("capability names or stale suffix lost: full=%q compact=%q", full, compact)
	}
}

func TestModelsListMeasuresColumnsAcrossTheVisibleScreen(t *testing.T) {
	rows := []ModelRow{
		testModelRow("host-a", "provider-a", "upstream-a", "Short"),
		testModelRow(
			"host-b",
			"provider-b",
			"upstream-b",
			"A substantially longer model name",
		),
	}
	rows[0].ProviderID = "p"
	rows[1].ProviderID = "long-provider"
	rows[0].FamilyID = strings.Repeat("family-hidden-a", 4)
	rows[1].FamilyID = strings.Repeat("family-hidden-b", 4)
	rows[1].Freshness = "stale"
	wide := modelsListPresentation(
		modelsFact{state: modelsReady, rows: rows},
		0,
		120,
		false,
		"",
	).lines
	assertAlignedColumnStarts(t, []string{wide[0], strings.TrimSuffix(wide[1], " · Stale")})

	for _, width := range []int{52, 32} {
		lines := modelsListPresentation(
			modelsFact{state: modelsReady, rows: rows},
			0,
			width,
			false,
			"",
		).lines
		for _, line := range lines {
			if got := lipgloss.Width(line); got > width {
				t.Fatalf("model line width = %d, want <= %d: %q", got, width, line)
			}
		}
	}
	for width := 1; width <= 120; width++ {
		for _, line := range modelListLines(rows, width) {
			if got := lipgloss.Width(line); got > width {
				t.Fatalf("model line width = %d, want <= %d: %q", got, width, line)
			}
		}
	}
}

func TestModelDetailShowsExactFactsAndOmitsAbsentLimits(t *testing.T) {
	contextLimit := uint64(1_000_000)
	outputLimit := uint64(32_000)
	row := testModelRow(
		"host-model",
		"provider-model",
		"upstream-model",
		"Readable Model",
	)
	row.ContextTokenLimit = &contextLimit
	row.OutputTokenLimit = &outputLimit
	detail := strings.Join(modelDetailPresentation(row).lines, "\n")
	for _, fact := range []string{
		"Model ID for tools: host-model",
		"Provider: provider",
		"Provider model ID: provider-model",
		"Upstream model ID: upstream-model",
		"Routing family: family",
		"Capabilities: Text, Images",
		"Context limit: 1,000,000 tokens",
		"Output limit: 32,000 tokens",
		"Status: Up to date",
	} {
		if !strings.Contains(detail, fact) {
			t.Fatalf("detail fact %q missing: %q", fact, detail)
		}
	}
	if strings.Contains(detail, "\nFamily:") {
		t.Fatalf("legacy family label remains: %q", detail)
	}

	row.ContextTokenLimit = nil
	row.OutputTokenLimit = nil
	withoutLimits := strings.Join(modelDetailPresentation(row).lines, "\n")
	if strings.Contains(withoutLimits, "Context limit:") ||
		strings.Contains(withoutLimits, "Output limit:") ||
		strings.Contains(withoutLimits, "unknown") {
		t.Fatalf("absent optional fact produced a row: %q", withoutLimits)
	}
}

func TestModelsNavigationListDetailAndEscapeToMainMenu(t *testing.T) {
	reader := &headerModelsStub{rows: []ModelRow{
		testModelRow("host-a", "provider-a", "upstream-a", ""),
		testModelRow("host-b", "provider-b", "upstream-b", "Model B"),
	}}
	current := modelAtSize(96, 28)
	current.header.Models = reader
	current.selection = 2

	rootFooter := stripRenderStyles(current.View().Content)
	if !strings.Contains(rootFooter, "Enter Open") {
		t.Fatal("Models root entry did not advertise Enter")
	}
	updated, command := current.Update(keyCode(tea.KeyEnter))
	current = updated.(model)
	if command == nil || current.screen != screenModelsList ||
		current.models.state != modelsLoading {
		t.Fatalf("Models did not open in loading state: %#v", current)
	}
	message := command().(modelsMessage)
	current = updateModel(t, current, message)
	if current.models.state != modelsReady || reader.calls != 1 {
		t.Fatalf("Models did not load: %#v, calls=%d", current.models, reader.calls)
	}
	current = updateModel(t, current, keyText("s"))
	current = updateModel(t, current, keyText("s"))
	if current.modelSelection != 1 {
		t.Fatalf("model selection = %d, want 1", current.modelSelection)
	}
	current = updateModel(t, current, keyCode(tea.KeyEnter))
	if current.screen != screenModelDetail {
		t.Fatal("Enter did not open model detail")
	}
	detailFooter := stripRenderStyles(current.View().Content)
	if strings.Contains(detailFooter, "Enter Details") ||
		strings.Contains(
			strings.Join(current.contextPresentation().lines, "\n"),
			"Enter  Open model details",
		) {
		t.Fatal("detail level advertised Enter")
	}
	current = updateModel(t, current, keyCode(tea.KeyEscape))
	if current.screen != screenRoot || current.selection != 2 {
		t.Fatalf(
			"detail Esc did not return to Models root entry: screen=%d selection=%d",
			current.screen,
			current.selection,
		)
	}
}

func TestModelsHelpBackPrecedence(t *testing.T) {
	current := modelAtSize(72, 20)
	current.models = modelsFact{
		state: modelsReady,
		rows: []ModelRow{
			testModelRow("host", "provider-model", "upstream", ""),
		},
	}
	current.screen = screenModelDetail
	current.focus = focusContext
	current = current.normalized()
	current = updateModel(t, current, keyText("?"))
	current = updateModel(t, current, keyText("q"))
	if current.helpVisible || current.screen != screenModelDetail {
		t.Fatal("q did not close help before leaving detail")
	}
	current = updateModel(t, current, keyText("q"))
	if current.screen != screenModelsList {
		t.Fatal("second q did not return to model list")
	}
}

func TestModelsStatesAndErrorRedaction(t *testing.T) {
	for _, state := range []struct {
		fact modelsFact
		text string
	}{
		{modelsFact{state: modelsLoading}, "Loading models…"},
		{modelsFact{state: modelsEmpty}, "No models are available."},
		{modelsFact{state: modelsUnavailable}, "Models could not be read."},
	} {
		got := strings.Join(
			modelsListPresentation(state.fact, 0, 80, false, "").lines,
			"\n",
		)
		if got != state.text {
			t.Fatalf("state %d = %q, want %q", state.fact.state, got, state.text)
		}
	}

	reader := &headerModelsStub{err: errors.New(
		"/private/catalog.json credential=secret provider-body",
	)}
	message := loadModels(reader, time.Second)().(modelsMessage)
	current := modelAtSize(96, 28)
	current.screen = screenModelsList
	current.models = modelsFact{state: modelsLoading}
	current = updateModel(t, current, message)
	rendered := current.View().Content
	if current.models.state != modelsUnavailable ||
		strings.Contains(rendered, "catalog.json") ||
		strings.Contains(rendered, "secret") ||
		strings.Contains(rendered, "provider-body") {
		t.Fatalf("model read error leaked: %q", rendered)
	}
}

func TestModelsPartiallySkippedRowsShowCountAndKeepValidRows(t *testing.T) {
	reader := &headerModelsStub{
		rows: []ModelRow{
			testModelRow("host", "provider-model", "upstream", "Readable"),
		},
		skippedRows: 2,
	}
	message := loadModels(reader, time.Second)().(modelsMessage)
	current := modelAtSize(96, 28)
	current.screen = screenModelsList
	current.models = modelsFact{state: modelsLoading}
	current = updateModel(t, current, message)
	presentation := modelsListPresentation(current.models, 0, 80, false, "")

	if current.models.state != modelsReady || len(current.models.rows) != 1 ||
		current.models.skippedRows != 2 || len(presentation.lines) != 2 ||
		!strings.HasPrefix(presentation.lines[0], "Readable · Text, Images") ||
		presentation.lines[1] != "Models skipped: 2." ||
		presentation.selectedLine == nil || *presentation.selectedLine != 0 {
		t.Fatalf(
			"partial skipped state=%#v presentation=%#v",
			current.models,
			presentation,
		)
	}
}

func TestModelsCatalogOmissionsRemainSeparateFromSkippedRows(t *testing.T) {
	reader := &headerModelsStub{
		rows: []ModelRow{
			testModelRow("host", "provider-model", "upstream", "Readable"),
		},
		skippedRows:                   2,
		catalogVariantsOmitted:        3,
		modelCatalogIdentityConflicts: 4,
		modelCatalogRefreshRequired:   true,
	}
	message := loadModels(reader, time.Second)().(modelsMessage)
	current := modelAtSize(96, 28)
	current.screen = screenModelsList
	current.models = modelsFact{state: modelsLoading}
	current = updateModel(t, current, message)
	presentation := modelsListPresentation(current.models, 0, 80, false, "")
	want := []string{
		"Readable · Text, Images",
		"Model catalog refresh required. Use Refresh All to retry.",
		"Catalog variants omitted: 3. Use Refresh All to retry.",
		"Model identity conflicts: 4.",
		"Models skipped: 2.",
	}
	if current.models.state != modelsReady || current.models.skippedRows != 2 ||
		current.models.catalogVariantsOmitted != 3 ||
		current.models.modelCatalogIdentityConflicts != 4 ||
		!current.models.modelCatalogRefreshRequired ||
		!reflect.DeepEqual(presentation.lines, want) {
		t.Fatalf("separate omission state=%#v presentation=%#v", current.models, presentation)
	}
	for _, forbidden := range []string{
		"catalog.json", "credential", "provider-body", "account-id", "model-id",
	} {
		if strings.Contains(strings.Join(presentation.lines, "\n"), forbidden) {
			t.Fatalf("catalog omission leaked %q", forbidden)
		}
	}
}

func TestModelsIdentityConflictOnlyIsDistinctFromEmptyCatalog(t *testing.T) {
	conflictMessage := loadModels(
		&headerModelsStub{modelCatalogIdentityConflicts: 3},
		time.Second,
	)().(modelsMessage)
	conflict := modelAtSize(96, 28)
	conflict.screen = screenModelsList
	conflict.models = modelsFact{state: modelsLoading}
	conflict = updateModel(t, conflict, conflictMessage)

	emptyMessage := loadModels(&headerModelsStub{}, time.Second)().(modelsMessage)
	empty := modelAtSize(96, 28)
	empty.screen = screenModelsList
	empty.models = modelsFact{state: modelsLoading}
	empty = updateModel(t, empty, emptyMessage)

	conflictLines := modelsListPresentation(
		conflict.models,
		0,
		80,
		false,
		"",
	).lines
	emptyLines := modelsListPresentation(empty.models, 0, 80, false, "").lines
	if conflict.models.state != modelsReady || empty.models.state != modelsEmpty ||
		!reflect.DeepEqual(conflictLines, []string{
			"Model identity conflicts: 3.",
		}) || !reflect.DeepEqual(emptyLines, []string{"No models are available."}) ||
		strings.Contains(strings.Join(conflictLines, "\n"), "Refresh") {
		t.Fatalf(
			"conflict=%d/%#v empty=%d/%#v",
			conflict.models.state,
			conflictLines,
			empty.models.state,
			emptyLines,
		)
	}
}

func TestModelsRefreshRequiredIsDistinctFromEmptyCatalog(t *testing.T) {
	refreshMessage := loadModels(
		&headerModelsStub{modelCatalogRefreshRequired: true},
		time.Second,
	)().(modelsMessage)
	refresh := modelAtSize(96, 28)
	refresh.screen = screenModelsList
	refresh.models = modelsFact{state: modelsLoading}
	refresh = updateModel(t, refresh, refreshMessage)

	emptyMessage := loadModels(&headerModelsStub{}, time.Second)().(modelsMessage)
	empty := modelAtSize(96, 28)
	empty.screen = screenModelsList
	empty.models = modelsFact{state: modelsLoading}
	empty = updateModel(t, empty, emptyMessage)

	refreshLines := modelsListPresentation(refresh.models, 0, 80, false, "").lines
	emptyLines := modelsListPresentation(empty.models, 0, 80, false, "").lines
	if refresh.models.state != modelsReady || empty.models.state != modelsEmpty ||
		!reflect.DeepEqual(refreshLines, []string{
			"Model catalog refresh required. Use Refresh All to retry.",
		}) || !reflect.DeepEqual(emptyLines, []string{"No models are available."}) {
		t.Fatalf(
			"refresh=%d/%#v empty=%d/%#v",
			refresh.models.state,
			refreshLines,
			empty.models.state,
			emptyLines,
		)
	}
}

func TestModelsAllCatalogOmissionsAreDistinctFromEmptyCatalog(t *testing.T) {
	omittedMessage := loadModels(
		&headerModelsStub{catalogVariantsOmitted: 3},
		time.Second,
	)().(modelsMessage)
	omitted := modelAtSize(96, 28)
	omitted.screen = screenModelsList
	omitted.models = modelsFact{state: modelsLoading}
	omitted = updateModel(t, omitted, omittedMessage)

	emptyMessage := loadModels(&headerModelsStub{}, time.Second)().(modelsMessage)
	empty := modelAtSize(96, 28)
	empty.screen = screenModelsList
	empty.models = modelsFact{state: modelsLoading}
	empty = updateModel(t, empty, emptyMessage)

	omittedLines := modelsListPresentation(omitted.models, 0, 80, false, "").lines
	emptyLines := modelsListPresentation(empty.models, 0, 80, false, "").lines
	if omitted.models.state != modelsReady || empty.models.state != modelsEmpty ||
		!reflect.DeepEqual(omittedLines, []string{
			"Catalog variants omitted: 3. Use Refresh All to retry.",
		}) || !reflect.DeepEqual(emptyLines, []string{"No models are available."}) {
		t.Fatalf(
			"all-omitted=%d/%#v empty=%d/%#v",
			omitted.models.state,
			omittedLines,
			empty.models.state,
			emptyLines,
		)
	}
}

func TestModelsAllSkippedRowsAreDistinctFromEmptyCatalog(t *testing.T) {
	allSkippedMessage := loadModels(
		&headerModelsStub{skippedRows: 3},
		time.Second,
	)().(modelsMessage)
	allSkipped := modelAtSize(96, 28)
	allSkipped.screen = screenModelsList
	allSkipped.models = modelsFact{state: modelsLoading}
	allSkipped = updateModel(t, allSkipped, allSkippedMessage)

	emptyMessage := loadModels(&headerModelsStub{}, time.Second)().(modelsMessage)
	empty := modelAtSize(96, 28)
	empty.screen = screenModelsList
	empty.models = modelsFact{state: modelsLoading}
	empty = updateModel(t, empty, emptyMessage)

	allSkippedLines := modelsListPresentation(
		allSkipped.models,
		0,
		80,
		false,
		"",
	).lines
	emptyLines := modelsListPresentation(empty.models, 0, 80, false, "").lines
	if allSkipped.models.state != modelsReady ||
		empty.models.state != modelsEmpty ||
		!reflect.DeepEqual(allSkippedLines, []string{
			"No valid models could be displayed.",
			"Models skipped: 3.",
		}) ||
		!reflect.DeepEqual(emptyLines, []string{"No models are available."}) {
		t.Fatalf(
			"all-skipped=%d/%#v empty=%d/%#v",
			allSkipped.models.state,
			allSkippedLines,
			empty.models.state,
			emptyLines,
		)
	}
}

func TestModelsZeroSkippedRowsAddNoPresentationArtifact(t *testing.T) {
	presentation := modelsListPresentation(
		modelsFact{
			state: modelsReady,
			rows: []ModelRow{
				testModelRow("host", "provider-model", "upstream", "Readable"),
			},
		},
		0,
		80,
		false,
		"",
	)
	if len(presentation.lines) != 1 || presentation.lines[0] == "" ||
		strings.Contains(strings.Join(presentation.lines, "\n"), "Models skipped:") ||
		strings.Contains(strings.Join(presentation.lines, "\n"), "Catalog variants omitted:") ||
		strings.Contains(strings.Join(presentation.lines, "\n"), "Model identity conflicts:") {
		t.Fatalf("zero skipped rows changed presentation: %#v", presentation.lines)
	}
}

func TestModelsLoadIsBoundedReadOnlyAndOnlyRunsOnOpen(t *testing.T) {
	blocked := &blockingModelsReader{}
	if message := loadModels(blocked, time.Millisecond)().(modelsMessage); message.ok {
		t.Fatal("timed-out model read reported success")
	}
	if blocked.calls != 1 {
		t.Fatalf("bounded read calls = %d", blocked.calls)
	}

	reader := &headerModelsStub{}
	current := modelAtSize(96, 28)
	current.header.Models = reader
	current.selection = 2
	for range 2 {
		updated, command := current.Update(keyCode(tea.KeyEnter))
		current = updated.(model)
		current = updateModel(t, current, command().(modelsMessage))
		current = updateModel(t, current, keyCode(tea.KeyEscape))
	}
	if reader.calls != 2 || reader.networkCalls != 0 ||
		reader.mutationCalls != 0 {
		t.Fatalf(
			"models reads=%d network=%d mutation=%d",
			reader.calls,
			reader.networkCalls,
			reader.mutationCalls,
		)
	}
}

type blockingModelsReader struct {
	calls int
}

func (reader *blockingModelsReader) ReadModels(
	ctx context.Context,
) (ModelsReadResult, error) {
	reader.calls++
	<-ctx.Done()
	return ModelsReadResult{}, ctx.Err()
}

func TestModelsPresentationOwnsNoProviderOrAccountKindRule(t *testing.T) {
	for _, name := range []string{
		"model.go", "interaction.go", "models.go", "render.go",
	} {
		content, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		source := string(content)
		for _, forbidden := range []string{
			"google-gemini", "\"personal\"", "AccountKind", "PlatformID",
		} {
			if strings.Contains(source, forbidden) {
				t.Fatalf("%s contains policy token %q", name, forbidden)
			}
		}
	}
}

func TestModelsSizeMatrixListDetailScrollAndHelpRemainBounded(t *testing.T) {
	rows := make([]ModelRow, 24)
	for index := range rows {
		contextLimit := uint64(1_000_000 + index)
		outputLimit := uint64(32_000 + index)
		rows[index] = testModelRow(
			"host-"+strings.Repeat("x", index+1),
			"provider-model",
			"upstream-model",
			"Model "+strings.Repeat("Z", index+1),
		)
		rows[index].ContextTokenLimit = &contextLimit
		rows[index].OutputTokenLimit = &outputLimit
	}
	for _, size := range [][2]int{
		{120, 36}, {96, 28}, {72, 20}, {54, 14}, {40, 12},
	} {
		for _, screen := range []screenID{screenModelsList, screenModelDetail} {
			current := modelAtSize(size[0], size[1])
			current.screen = screen
			current.models = modelsFact{state: modelsReady, rows: rows}
			current.modelSelection = 18
			current.focus = focusContext
			current.contextOffset = 8
			current = current.normalized()
			assertShellFrame(t, current.View().Content, size[0], size[1])
			if size == [2]int{54, 14} && screen == screenModelDetail &&
				!strings.Contains(
					stripRenderStyles(current.View().Content),
					"[↑ ",
				) {
				t.Fatal("scrolled model detail omitted position indicator")
			}

			if current.layout.Mode != layoutTooSmall {
				help := updateModel(t, current, keyText("?"))
				help.contextOffset = 3
				help = help.normalized()
				assertShellFrame(t, help.View().Content, size[0], size[1])
			}
		}
	}
}

func TestModelsProviderAndRoutingFamilyProfilesRemainBounded(t *testing.T) {
	rows := []ModelRow{
		testModelRow(
			"host-alpha",
			"provider-model-alpha",
			"upstream-alpha",
			"A readable model with a long presentation name",
		),
		testModelRow(
			"host-beta",
			"provider-model-beta",
			"upstream-beta",
			"Beta",
		),
	}
	rows[0].ProviderID = "provider-exact-alpha"
	rows[0].FamilyID = "routing-family-exact-alpha"
	rows[1].ProviderID = "provider-exact-beta"
	rows[1].FamilyID = "routing-family-exact-beta"

	profiles := []struct {
		name              string
		isDark            bool
		colorEnabled      bool
		plainTextFallback bool
	}{
		{name: "dark", isDark: true, colorEnabled: true},
		{name: "light", colorEnabled: true},
		{name: "no_color", isDark: true},
		{name: "NoTTY", isDark: true, plainTextFallback: true},
	}
	for _, profile := range profiles {
		for _, size := range [][2]int{
			{120, 36}, {96, 28}, {72, 20}, {54, 14}, {40, 12},
		} {
			for _, screen := range []screenID{screenModelsList, screenModelDetail} {
				name := profile.name + "/" + renderSizeName(size[0], size[1])
				if screen == screenModelDetail {
					name += "/detail"
				} else {
					name += "/list"
				}
				t.Run(name, func(t *testing.T) {
					current := modelAtSize(size[0], size[1])
					current.isDark = profile.isDark
					current.colorEnabled = profile.colorEnabled
					current.plainTextFallback = profile.plainTextFallback
					current.refreshStyles()
					current.screen = screen
					current.models = modelsFact{
						state:                         modelsReady,
						rows:                          rows,
						modelCatalogIdentityConflicts: 2,
					}
					current.focus = focusContext
					current = current.normalized()
					rendered := current.View().Content
					assertShellFrame(t, rendered, size[0], size[1])
					visible := stripRenderStyles(rendered)
					if size == [2]int{120, 36} {
						want := "provider-exact-alpha"
						if screen == screenModelDetail {
							want = "Routing family: routing-family-exact-alpha"
						}
						if !strings.Contains(visible, want) {
							t.Fatalf("%s profile lost exact model fact %q: %q", profile.name, want, visible)
						}
					}
					if profile.plainTextFallback && current.layout.Mode != layoutTooSmall {
						marker := plainSelectedSuffix
						if screen == screenModelDetail {
							marker = plainFocusedSuffix
						}
						if !strings.Contains(visible, marker) {
							t.Fatalf("NoTTY model profile omitted %q: %q", marker, visible)
						}
					}
				})
			}
		}
	}
}

func modelListLine(row ModelRow, width int) string {
	return modelListLines([]ModelRow{row}, width)[0]
}

func modelListLines(rows []ModelRow, width int) []string {
	return modelListPresentationLines(rows, width, modelListHasProviders(rows))
}

func TestModelsLoadRequestIDRejectsStaleAndPreservesErrors(t *testing.T) {
	row1 := testModelRow("host-first", "provider-1", "upstream-1", "First")
	row2 := testModelRow("host-second", "provider-2", "upstream-2", "Second")

	current := modelAtSize(96, 28)
	current.header.Models = &headerModelsStub{rows: []ModelRow{row1}}
	current.selection = 2
	updated, cmd1 := current.Update(keyCode(tea.KeyEnter))
	current = updated.(model)
	req1 := current.modelsRequest
	if req1 == 0 || cmd1 == nil {
		t.Fatalf("open models did not allocate requestID: req=%d cmdNil=%t", req1, cmd1 == nil)
	}
	staleMsg := cmd1().(modelsMessage)
	if staleMsg.requestID != req1 {
		t.Fatalf("first models message requestID = %d, want %d", staleMsg.requestID, req1)
	}

	// Leave and re-open to advance requestID.
	current = updateModel(t, current, keyCode(tea.KeyEscape))
	current.header.Models = &headerModelsStub{rows: []ModelRow{row2}}
	updated, cmd2 := current.Update(keyCode(tea.KeyEnter))
	current = updated.(model)
	req2 := current.modelsRequest
	if req2 <= req1 || cmd2 == nil {
		t.Fatalf("re-open models did not advance requestID: req1=%d req2=%d", req1, req2)
	}

	current = updateModel(t, current, staleMsg)
	if current.models.state != modelsLoading {
		t.Fatalf("stale models message altered loading state: %d", current.models.state)
	}

	freshMsg := cmd2().(modelsMessage)
	current = updateModel(t, current, freshMsg)
	if current.models.state != modelsReady || len(current.models.rows) != 1 || current.models.rows[0].HostModelID != "host-second" {
		t.Fatalf("matching models message did not apply: %#v", current.models)
	}

	// All error and early-return paths must preserve requestID.
	const errReq uint64 = 88
	invalidRow := row1
	invalidRow.HostModelID = ""
	for _, tc := range []struct {
		name    string
		reader  ModelsReader
		timeout time.Duration
	}{
		{name: "nil_reader", reader: nil, timeout: time.Second},
		{name: "zero_timeout", reader: &headerModelsStub{rows: []ModelRow{row1}}, timeout: 0},
		{name: "reader_error", reader: &headerModelsStub{err: errors.New("boom")}, timeout: time.Second},
		{name: "negative_skipped", reader: &headerModelsStub{skippedRows: -1}, timeout: time.Second},
		{name: "invalid_row", reader: &headerModelsStub{rows: []ModelRow{invalidRow}}, timeout: time.Second},
		{name: "timeout", reader: &blockingModelsReader{}, timeout: time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg := loadModelsWithRequest(tc.reader, tc.timeout, errReq)().(modelsMessage)
			if msg.ok || msg.requestID != errReq {
				t.Fatalf("got %#v, want ok=false requestID=%d", msg, errReq)
			}
			m := modelAtSize(96, 28)
			m.screen = screenModelsList
			m.models = modelsFact{state: modelsLoading}
			m.modelsRequest = errReq
			m = updateModel(t, m, msg)
			if m.models.state != modelsUnavailable {
				t.Fatalf("error reply with matching requestID did not transition to unavailable: %d", m.models.state)
			}
		})
	}
}

func TestModelsBulkRefreshConfirmationClampsWithArrowAndWSKeys(t *testing.T) {
	for _, upKey := range []tea.KeyPressMsg{keyCode(tea.KeyUp), keyText("w")} {
		m := modelAtSize(96, 28)
		m.screen = screenModelsList
		m.modelsFlow = modelsFlowConfirmation
		m.modelsConfirmationSelection = 0
		m = updateModel(t, m, upKey)
		if m.modelsConfirmationSelection != 0 {
			t.Fatalf("models confirm %q wrapped 0->%d, want 0", upKey.String(), m.modelsConfirmationSelection)
		}
		m.modelsConfirmationSelection = 1
		m = updateModel(t, m, upKey)
		if m.modelsConfirmationSelection != 0 {
			t.Fatalf("models confirm %q 1->%d, want 0", upKey.String(), m.modelsConfirmationSelection)
		}
	}
	for _, downKey := range []tea.KeyPressMsg{keyCode(tea.KeyDown), keyText("s")} {
		m := modelAtSize(96, 28)
		m.screen = screenModelsList
		m.modelsFlow = modelsFlowConfirmation
		m.modelsConfirmationSelection = 0
		m = updateModel(t, m, downKey)
		if m.modelsConfirmationSelection != 1 {
			t.Fatalf("models confirm %q 0->%d, want 1", downKey.String(), m.modelsConfirmationSelection)
		}
		m = updateModel(t, m, downKey)
		if m.modelsConfirmationSelection != 1 {
			t.Fatalf("models confirm %q wrapped 1->%d, want 1", downKey.String(), m.modelsConfirmationSelection)
		}
	}
}
