package tui

import (
	"context"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

const modelsReadTimeout = 2 * time.Second

type ModelsReader interface {
	ReadModels(context.Context) (ModelsReadResult, error)
}

type ModelsReadResult struct {
	Rows                          []ModelRow
	SkippedRows                   int
	CatalogVariantsOmitted        uint64
	ModelCatalogIdentityConflicts uint64
	ModelCatalogRefreshRequired   bool
}

type ModelRow struct {
	ProviderID               string
	ProviderDisplayName      string
	HostModelID              string
	ProviderModelID          string
	UpstreamExecutionModelID string
	FamilyID                 string
	DisplayName              string
	Capabilities             []string
	ContextTokenLimit        *uint64
	OutputTokenLimit         *uint64
	Freshness                string
}

func (row ModelRow) valid() bool {
	if !validQuotaIdentity(row.ProviderID) ||
		!validQuotaIdentity(row.HostModelID) ||
		!validQuotaIdentity(row.ProviderModelID) ||
		!validQuotaIdentity(row.UpstreamExecutionModelID) ||
		!validQuotaIdentity(row.FamilyID) ||
		(row.DisplayName != "" && !validQuotaIdentity(row.DisplayName)) ||
		len(row.Capabilities) == 0 ||
		(row.Freshness != "fresh" && row.Freshness != "stale") {
		return false
	}
	for _, capability := range row.Capabilities {
		if !validQuotaIdentity(capability) {
			return false
		}
	}
	if row.ContextTokenLimit != nil && *row.ContextTokenLimit == 0 {
		return false
	}
	return row.OutputTokenLimit == nil || *row.OutputTokenLimit > 0
}

func (row ModelRow) listName() string {
	if row.DisplayName != "" {
		return row.DisplayName
	}
	return row.HostModelID
}

type modelsState uint8

const (
	modelsNotLoaded modelsState = iota
	modelsLoading
	modelsReady
	modelsEmpty
	modelsUnavailable
)

type modelsFact struct {
	state                         modelsState
	rows                          []ModelRow
	skippedRows                   int
	catalogVariantsOmitted        uint64
	modelCatalogIdentityConflicts uint64
	modelCatalogRefreshRequired   bool
}

type modelsMessage struct {
	requestID                     uint64
	rows                          []ModelRow
	skippedRows                   int
	catalogVariantsOmitted        uint64
	modelCatalogIdentityConflicts uint64
	modelCatalogRefreshRequired   bool
	ok                            bool
}

type modelsFlowState = bulkRefreshFlowPhase

const (
	modelsFlowBrowse       = bulkRefreshFlowBrowse
	modelsFlowConfirmation = bulkRefreshFlowConfirmation
	modelsFlowApplying     = bulkRefreshFlowApplying
	modelsFlowCancelling   = bulkRefreshFlowCancelling
	modelsFlowReloading    = bulkRefreshFlowReloading
	modelsFlowResult       = bulkRefreshFlowResult
)

func loadModels(reader ModelsReader, timeout time.Duration) tea.Cmd {
	return loadModelsWithRequest(reader, timeout, 0)
}

func loadModelsWithRequest(
	reader ModelsReader,
	timeout time.Duration,
	requestID uint64,
) tea.Cmd {
	return func() tea.Msg {
		if nilInterface(reader) || timeout <= 0 {
			return modelsMessage{requestID: requestID}
		}
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		result, err := reader.ReadModels(ctx)
		if err != nil || result.SkippedRows < 0 {
			return modelsMessage{requestID: requestID}
		}
		copied := cloneModelRows(result.Rows)
		for _, row := range copied {
			if !row.valid() {
				return modelsMessage{requestID: requestID}
			}
		}
		return modelsMessage{
			requestID:                     requestID,
			rows:                          copied,
			skippedRows:                   result.SkippedRows,
			catalogVariantsOmitted:        result.CatalogVariantsOmitted,
			modelCatalogIdentityConflicts: result.ModelCatalogIdentityConflicts,
			modelCatalogRefreshRequired:   result.ModelCatalogRefreshRequired,
			ok:                            true,
		}
	}
}

func cloneModelRows(rows []ModelRow) []ModelRow {
	copied := make([]ModelRow, len(rows))
	for index, row := range rows {
		copied[index] = row
		copied[index].Capabilities = append([]string(nil), row.Capabilities...)
		if row.ContextTokenLimit != nil {
			value := *row.ContextTokenLimit
			copied[index].ContextTokenLimit = &value
		}
		if row.OutputTokenLimit != nil {
			value := *row.OutputTokenLimit
			copied[index].OutputTokenLimit = &value
		}
	}
	return copied
}

func modelsListPresentation(
	fact modelsFact,
	selection int,
	width int,
	searchActive bool,
	query string,
) contextPresentation {
	switch fact.state {
	case modelsLoading:
		return contextPresentation{
			title: "Models",
			lines: []string{"Loading models…"},
		}
	case modelsEmpty:
		return contextPresentation{
			title: "Models",
			lines: []string{"No models are available."},
		}
	case modelsUnavailable:
		return contextPresentation{
			title: "Models",
			lines: []string{"Models could not be read."},
		}
	case modelsReady:
		title := "Models"
		if searchActive {
			title += " · Search: " + query
		}
		if len(fact.rows) == 0 && fact.skippedRows > 0 {
			lines := []string{"No valid models could be displayed."}
			lines = appendModelNotices(lines, fact)
			return contextPresentation{
				title: title,
				lines: lines,
			}
		}
		if len(fact.rows) == 0 &&
			(fact.modelCatalogRefreshRequired ||
				fact.catalogVariantsOmitted > 0 ||
				fact.modelCatalogIdentityConflicts > 0) {
			return contextPresentation{
				title: title,
				lines: appendModelNotices(nil, fact),
			}
		}
		rows := filteredModelRows(fact.rows, query)
		if searchActive && len(rows) == 0 {
			lines := appendModelNotices(
				[]string{"No models match your search."},
				fact,
			)
			return contextPresentation{
				title: title,
				lines: lines,
			}
		}
		lines := make([]string, 0, len(rows)+2)
		lines = append(lines, modelListPresentationLines(rows, width, modelListHasProviders(fact.rows))...)
		warnings := make(map[int]string)
		for index, row := range rows {
			if row.Freshness == "stale" {
				warnings[index] = "Stale"
			}
		}
		lines = appendModelNotices(lines, fact)
		selected := clamp(selection, 0, len(rows)-1)
		return contextPresentation{
			title:               title,
			lines:               lines,
			selectedLine:        &selected,
			lineWarningSuffixes: warnings,
		}
	default:
		return contextPresentation{title: "Models"}
	}
}

func modelsScreenPresentation(
	fact modelsFact,
	selection int,
	width int,
	searchActive bool,
	query string,
	refreshSelected bool,
	refreshAction actionPresentationItem,
) contextPresentation {
	presentation := modelsListPresentation(
		fact,
		selection,
		width,
		searchActive,
		query,
	)
	if searchActive || fact.state == modelsNotLoaded || fact.state == modelsLoading {
		return presentation
	}
	presentation.lines = append(
		[]string{truncateModelText(refreshAction.plainLine(), width)},
		presentation.lines...,
	)
	if len(presentation.lineWarningSuffixes) > 0 {
		warnings := make(map[int]string)
		for index, suffix := range presentation.lineWarningSuffixes {
			warnings[index+1] = suffix
		}
		presentation.lineWarningSuffixes = warnings
	}
	if refreshSelected {
		presentation.selectedLine = nil
		if refreshAction.enabled {
			selected := 0
			presentation.selectedLine = &selected
		}
	} else if presentation.selectedLine != nil {
		selected := *presentation.selectedLine + 1
		presentation.selectedLine = &selected
	}
	return presentation
}

func bulkRefreshActionItem(
	locked bool,
	state bulkActionSlotState,
) actionPresentationItem {
	return bulkRefreshActionItemWithAvailability(locked, state, false)
}

func bulkRefreshActionItemWithAvailability(
	locked bool,
	state bulkActionSlotState,
	buildUnavailable bool,
) actionPresentationItem {
	action := actionPresentationItem{
		label:   "Refresh All",
		enabled: true,
	}
	switch {
	case locked:
		action.enabled = false
		action.reason = "A previous refresh could not be confirmed. Restart w8ro to retry."
	case state != bulkActionSlotIdle:
		action.enabled = false
		action.reason = "Another refresh is running."
	case buildUnavailable:
		action.enabled = false
		action.reason = "Unavailable in this build."
	}
	return action
}

func modelsRefreshConfirmationPresentation(selection int) contextPresentation {
	return confirmationPresentation(
		"Confirm Refresh All",
		[]string{"Refresh models for all eligible accounts."},
		selection,
	)
}

func modelsRefreshProgressPresentation(flow modelsFlowState) contextPresentation {
	line := "Refreshing models…"
	switch flow {
	case modelsFlowCancelling:
		line = "Cancelling model refresh…"
	case modelsFlowReloading:
		line = "Reloading models…"
	}
	return contextPresentation{
		title: "Refresh All",
		lines: []string{line},
	}
}

func modelsRefreshResultPresentation(
	result BulkActionResult,
	reloadOK bool,
	locked bool,
) contextPresentation {
	line := "Model refresh outcome is uncertain."
	if result.valid() && result.CleanupVerified {
		switch result.Outcome {
		case BulkActionCompatibilityUpdateRequired:
			line = compatibilityUpdateGuidance
		case BulkActionRefreshed:
			line = "Models refreshed."
		case BulkActionPartial:
			line = "Some model catalogs were refreshed; others could not be refreshed."
		case BulkActionUnavailable:
			line = "Models could not be refreshed."
		case BulkActionBuildUnavailable:
			line = "This build cannot refresh models. Install an official release."
		case BulkActionUncertain:
			line = "Model refresh outcome is uncertain."
		}
	}
	lines := []string{line}
	if !reloadOK {
		lines = append(lines, "Models could not be read.")
	}
	if locked {
		lines = append(lines, "Refresh All is disabled for this TUI session.")
	}
	return contextPresentation{title: "Refresh All", lines: lines}
}

func appendModelNotices(lines []string, fact modelsFact) []string {
	if fact.modelCatalogRefreshRequired {
		lines = append(lines, "Model catalog refresh required. Use Refresh All to retry.")
	}
	if fact.catalogVariantsOmitted > 0 {
		lines = append(lines, modelsCatalogVariantsOmittedLine(
			fact.catalogVariantsOmitted,
		))
	}
	if fact.modelCatalogIdentityConflicts > 0 {
		lines = append(lines, modelsIdentityConflictsLine(
			fact.modelCatalogIdentityConflicts,
		))
	}
	if fact.skippedRows > 0 {
		lines = append(lines, modelsSkippedLine(fact.skippedRows))
	}
	return lines
}

func modelsCatalogVariantsOmittedLine(count uint64) string {
	return "Catalog variants omitted: " + strconv.FormatUint(count, 10) +
		". Use Refresh All to retry."
}

func modelsIdentityConflictsLine(count uint64) string {
	return "Model identity conflicts: " + strconv.FormatUint(count, 10) + "."
}

func modelsSkippedLine(count int) string {
	return "Models skipped: " + strconv.Itoa(count) + "."
}

func filteredModelRows(rows []ModelRow, query string) []ModelRow {
	if query == "" {
		return rows
	}
	needle := strings.ToLower(query)
	filtered := make([]ModelRow, 0, len(rows))
	for _, row := range rows {
		searchable := row.listName() + "\x00" +
			row.ProviderID + "\x00" +
			providerDisplayName(row.ProviderID, row.ProviderDisplayName) + "\x00" +
			row.FamilyID + "\x00" +
			strings.Join(row.Capabilities, "\x00") + "\x00" +
			strings.Join(modelCapabilityNames(row.Capabilities), "\x00")
		if strings.Contains(strings.ToLower(searchable), needle) {
			filtered = append(filtered, row)
		}
	}
	return filtered
}

func modelListHasProviders(rows []ModelRow) bool {
	for _, row := range rows {
		if row.ProviderID != rows[0].ProviderID {
			return true
		}
	}
	return false
}

func modelListPresentationLines(rows []ModelRow, width int, showProvider bool) []string {
	columns := make([][]string, len(rows))
	staleWidth := 0
	for index, row := range rows {
		columns[index] = []string{row.listName()}
		if showProvider {
			columns[index] = append(columns[index], providerDisplayName(row.ProviderID, row.ProviderDisplayName))
		}
		columns[index] = append(columns[index], strings.Join(modelCapabilityNames(row.Capabilities), ", "))
		if row.Freshness == "stale" {
			staleWidth = lipgloss.Width(" · Stale")
		}
	}
	lines := alignedTextRows(columns, max(width-staleWidth, 0), nil, nil)
	for index, row := range rows {
		if row.Freshness == "stale" {
			if width < staleWidth+1 {
				lines[index] = truncateModelText("Stale", width)
			} else {
				lines[index] += " · Stale"
			}
		}
	}
	return lines
}

func modelCapabilityNames(capabilities []string) []string {
	names := make([]string, 0, len(capabilities))
	for _, known := range []struct{ token, name string }{
		{"text", "Text"}, {"image_input", "Images"}, {"thinking", "Thinking"},
	} {
		for _, capability := range capabilities {
			if capability == known.token {
				names = append(names, known.name)
			}
		}
	}
	for _, capability := range capabilities {
		if capability != "text" && capability != "image_input" && capability != "thinking" {
			names = append(names, capability)
		}
	}
	return names
}

func truncateModelText(value string, width int) string {
	if width <= 0 {
		return ""
	}
	if lipgloss.Width(value) <= width {
		return value
	}
	if width == 1 {
		return "…"
	}
	var output strings.Builder
	used := 0
	for _, character := range value {
		characterWidth := lipgloss.Width(string(character))
		if used+characterWidth > width-1 {
			break
		}
		output.WriteRune(character)
		used += characterWidth
	}
	return output.String() + "…"
}

func modelDetailPresentation(row ModelRow) contextPresentation {
	lines := []string{
		"Model ID for tools: " + row.HostModelID,
		"Capabilities: " + strings.Join(modelCapabilityNames(row.Capabilities), ", "),
	}
	if row.ContextTokenLimit != nil {
		lines = append(lines, "Context limit: "+modelTokenLimit(*row.ContextTokenLimit)+" tokens")
	}
	if row.OutputTokenLimit != nil {
		lines = append(lines, "Output limit: "+modelTokenLimit(*row.OutputTokenLimit)+" tokens")
	}
	freshness := "Up to date"
	warnings := make(map[int]string)
	if row.Freshness == "stale" {
		freshness = "Stale"
		warnings[len(lines)] = freshness
	}
	lines = append(lines, "Status: "+freshness)
	headingLine := len(lines)
	lines = append(lines, "Technical details",
		"Provider: "+providerDisplayName(row.ProviderID, row.ProviderDisplayName),
		"Provider ID: "+row.ProviderID,
		"Provider model ID: "+row.ProviderModelID,
		"Upstream model ID: "+row.UpstreamExecutionModelID,
		"Routing family: "+row.FamilyID,
	)
	return contextPresentation{title: row.listName(), lines: lines,
		lineHeadings: map[int]bool{headingLine: true}, lineWarningSuffixes: warnings}
}

func modelTokenLimit(limit uint64) string {
	value := strconv.FormatUint(limit, 10)
	for index := len(value) - 3; index > 0; index -= 3 {
		value = value[:index] + "," + value[index:]
	}
	return value
}

func (current model) updateModels(message modelsMessage) (tea.Model, tea.Cmd) {
	if current.screen != screenModelsList ||
		current.models.state != modelsLoading ||
		message.requestID != current.modelsRequest {
		return current, nil
	}
	reloading := current.modelsFlow == modelsFlowReloading
	current.models = modelsFact{state: modelsUnavailable}
	if message.ok {
		current.models = modelsFact{
			state:                         modelsReady,
			rows:                          cloneModelRows(message.rows),
			skippedRows:                   message.skippedRows,
			catalogVariantsOmitted:        message.catalogVariantsOmitted,
			modelCatalogIdentityConflicts: message.modelCatalogIdentityConflicts,
			modelCatalogRefreshRequired:   message.modelCatalogRefreshRequired,
		}
		if len(message.rows) == 0 && message.skippedRows == 0 &&
			message.catalogVariantsOmitted == 0 &&
			message.modelCatalogIdentityConflicts == 0 &&
			!message.modelCatalogRefreshRequired {
			current.models.state = modelsEmpty
		}
	}
	current.modelSelection = 0
	current.modelsRefreshSelected = current.bulkRefreshActionItem().enabled
	if reloading {
		current.modelsFlow = modelsFlowResult
		current.modelsReloadOK = message.ok
	} else {
		current.modelsFlow = modelsFlowBrowse
		current.modelsReloadOK = false
	}
	current.contextOffset = 0
	current = current.normalized()
	return current, nil
}

func (current model) updateModelsEnterKey(message tea.KeyPressMsg) (tea.Model, tea.Cmd, bool) {
	if current.modelsRefreshSelected {
		action := current.bulkRefreshActionItem()
		if action.enabled {
			current.modelsConfirmationSelection = 0
			current.modelsFlow = modelsFlowConfirmation
			current.contextOffset = 0
		}
		return current.normalized(), nil, true
	}
	if current.models.state == modelsReady &&
		len(current.filteredModels()) > 0 {
		current.screen = screenModelDetail
		current.contextOffset = 0
		return current.normalized(), nil, true
	}
	return current, nil, false
}

func (current model) updateStartModelsSearchKey(message tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	current.modelsSearch = true
	current.modelsQuery = ""
	current.modelSelection = 0
	current.modelsRefreshSelected = false
	current.contextOffset = 0
	return current.normalized(), nil
}

func (current model) updateModelsBrowseKey(message tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	key := message.Key()
	rows := current.filteredModels()
	action := current.bulkRefreshActionItem()
	beforeModel := current.modelSelection
	beforeAction := current.modelsRefreshSelected
	switch {
	case key.Code == tea.KeyUp || key.Text == "w":
		if !current.modelsRefreshSelected && len(rows) > 0 {
			if current.modelSelection > 0 {
				current.modelSelection--
			} else if action.enabled {
				current.modelsRefreshSelected = true
			}
		}
	case key.Code == tea.KeyDown || key.Text == "s":
		if current.modelsRefreshSelected {
			if len(rows) > 0 {
				current.modelsRefreshSelected = false
				current.modelSelection = 0
			}
		} else if len(rows) > 0 &&
			current.modelSelection < len(rows)-1 {
			current.modelSelection++
		}
	case key.Code == tea.KeyPgUp:
		if !current.modelsRefreshSelected && len(rows) > 0 {
			targetLine := current.modelSelection + 1 -
				max(current.contextHeight(), 1)
			if targetLine <= 0 && action.enabled {
				current.modelsRefreshSelected = true
			} else {
				current.modelSelection = max(targetLine-1, 0)
			}
		}
	case key.Code == tea.KeyPgDown:
		if len(rows) > 0 {
			selectedLine := current.modelSelection + 1
			if current.modelsRefreshSelected {
				selectedLine = 0
			}
			current.modelsRefreshSelected = false
			current.modelSelection = min(
				selectedLine+max(current.contextHeight(), 1)-1,
				len(rows)-1,
			)
		}
	case key.Code == tea.KeyHome:
		current.modelsRefreshSelected = action.enabled
		current.modelSelection = 0
	case key.Code == tea.KeyEnd:
		current.modelsRefreshSelected = false
		if len(rows) > 0 {
			current.modelSelection = len(rows) - 1
		} else if action.enabled {
			current.modelsRefreshSelected = true
		}
	default:
		return current, nil
	}
	if len(rows) > 0 {
		current.modelSelection = clamp(
			current.modelSelection,
			0,
			len(rows)-1,
		)
	} else {
		current.modelSelection = 0
	}
	if current.modelSelection != beforeModel ||
		current.modelsRefreshSelected != beforeAction {
		current.ensureModelSelectionVisible()
	}
	return current.normalized(), nil
}

func (current model) updateModelsSearchKey(
	message tea.KeyPressMsg,
) (tea.Model, tea.Cmd) {
	key := message.Key()
	if isEscapeKey(key) {
		current.modelsSearch = false
		current.modelsQuery = ""
		current.modelSelection = 0
		current.modelsRefreshSelected = false
		current.contextOffset = 0
		return current.normalized(), nil
	}
	rows := current.filteredModels()
	switch key.Code {
	case tea.KeyUp:
		current.modelSelection--
	case tea.KeyDown:
		current.modelSelection++
	case tea.KeyEnter:
		if len(rows) > 0 {
			current.screen = screenModelDetail
			current.contextOffset = 0
		}
		return current.normalized(), nil
	case tea.KeyBackspace:
		runes := []rune(current.modelsQuery)
		if len(runes) > 0 {
			current.modelsQuery = string(runes[:len(runes)-1])
			current.resetModelsSearchPosition()
		}
		return current.normalized(), nil
	default:
		if printableSearchText(key.Text) {
			current.modelsQuery += key.Text
			current.resetModelsSearchPosition()
		}
		return current.normalized(), nil
	}
	if len(rows) > 0 {
		current.modelSelection = clamp(
			current.modelSelection,
			0,
			len(rows)-1,
		)
	} else {
		current.modelSelection = 0
	}
	current.ensureModelSelectionVisible()
	return current.normalized(), nil
}

func (current model) updateModelsFlowKey(
	message tea.KeyPressMsg,
) (tea.Model, tea.Cmd) {
	state := bulkRefreshFlowState{
		phase:                 current.modelsFlow,
		confirmationSelection: current.modelsConfirmationSelection,
		pendingResult:         current.modelsPendingResult,
		reloadOK:              current.modelsReloadOK,
	}
	command, normalize, dismissed := (&current).updateBulkRefreshKey(
		message,
		BulkActionRefreshModels,
		&state,
	)
	current.modelsFlow = state.phase
	current.modelsConfirmationSelection = state.confirmationSelection
	current.modelsPendingResult = state.pendingResult
	current.modelsReloadOK = state.reloadOK
	if dismissed {
		current.modelsRefreshSelected = len(current.models.rows) == 0
	}
	if !normalize {
		return current, command
	}
	return current.normalized(), command
}

func (current model) modelsContextPresentation() contextPresentation {
	switch current.modelsFlow {
	case modelsFlowConfirmation:
		return modelsRefreshConfirmationPresentation(
			current.modelsConfirmationSelection,
		)
	case modelsFlowApplying,
		modelsFlowCancelling,
		modelsFlowReloading:
		return modelsRefreshProgressPresentation(current.modelsFlow)
	case modelsFlowResult:
		return modelsRefreshResultPresentation(
			current.modelsPendingResult,
			current.modelsReloadOK,
			current.bulkAction.locked,
		)
	default:
		return modelsScreenPresentation(
			current.models,
			current.modelSelection,
			current.selectableListContentWidth(false),
			current.modelsSearch,
			current.modelsQuery,
			current.modelsRefreshSelected,
			current.bulkRefreshActionItem(),
		)
	}
}

func (current model) modelDetailContextPresentation() contextPresentation {
	rows := current.filteredModels()
	if current.modelSelection < 0 ||
		current.modelSelection >= len(rows) {
		return contextPresentation{
			title: "Models",
			lines: []string{"Models could not be read."},
		}
	}
	return modelDetailPresentation(
		rows[current.modelSelection],
	)
}

func (current model) modelsSearchKeyHints() []keyHint {
	hints := []keyHint{
		{
			key:        "Type",
			action:     "Search",
			helpAction: "Enter search text",
		},
		{
			key:        "↑/↓",
			action:     "Select",
			helpKeys:   []string{"↑", "↓"},
			helpAction: "Select a model",
		},
		{
			key:        "Backspace",
			action:     "Delete",
			helpAction: "Delete the last character",
		},
	}
	if len(current.filteredModels()) > 0 {
		hints = append(hints, keyHint{
			key:        "Enter",
			action:     "Details",
			helpAction: "Open model details",
		})
	}
	return append(hints, keyHint{
		key:            "Esc",
		action:         "Clear",
		helpAction:     "Clear search and return to the full model list",
		footerMustShow: true,
	})
}

func (current model) modelsFlowKeyHints() []keyHint {
	return bulkRefreshFlowKeyHints(current.modelsFlow, "Models")
}

func (current model) modelsBrowseKeyHints(hints []keyHint) []keyHint {
	if current.models.state == modelsReady && len(current.models.rows) > 0 {
		hints = append(hints, keyHint{
			key:        "/",
			action:     "Search",
			helpAction: "Search models",
		})
	}
	if current.modelsRefreshSelected {
		action := current.bulkRefreshActionItem()
		if action.enabled {
			hints = append(hints, keyHint{
				key:        "Enter",
				action:     "Review",
				helpAction: "Review Refresh All",
			})
		}
	} else if current.models.state == modelsReady &&
		len(current.models.rows) > 0 {
		hints = append(hints, keyHint{
			key:        "Enter",
			action:     "Details",
			helpAction: "Open model details",
		})
	}
	return hints
}

func (current model) modelsNavigationKeyHints(hints []keyHint) []keyHint {
	hints = append(hints,
		keyHint{
			key:        "↑/w",
			action:     "Up",
			helpKeys:   []string{"↑", "w"},
			helpAction: "Select the previous model or action",
		},
		keyHint{
			key:        "↓/s",
			action:     "Down",
			helpKeys:   []string{"↓", "s"},
			helpAction: "Select the next model or action",
		},
	)
	return hints
}
