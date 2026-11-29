package tui

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

func TestModelsEntrySelectsEnabledRefreshAction(t *testing.T) {
	reader := &headerModelsStub{rows: []ModelRow{
		testModelRow("host", "provider-model", "upstream", "Readable"),
	}}
	executor := &headerBulkActionsStub{}
	current := modelAtSize(96, 28)
	current.header.Models = reader
	current.header.BulkActions = executor
	current.selection = 2

	updated, load := current.Update(keyCode(tea.KeyEnter))
	current = updated.(model)
	if load == nil || current.screen != screenModelsList ||
		current.models.state != modelsLoading ||
		!current.modelsRefreshSelected || reader.calls != 0 ||
		executor.calls != 0 {
		t.Fatalf(
			"Models entry selection/read-only state = %#v calls=%d/%d",
			current,
			reader.calls,
			executor.calls,
		)
	}
}

func TestModelsLoadKeepsEnabledRefreshActionSelected(t *testing.T) {
	reader := &headerModelsStub{rows: []ModelRow{
		testModelRow("host", "provider-model", "upstream", "Readable"),
	}}
	executor := &headerBulkActionsStub{}
	current := modelAtSize(96, 28)
	current.header.Models = reader
	current.header.BulkActions = executor
	current.selection = 2

	updated, load := current.Update(keyCode(tea.KeyEnter))
	current = updated.(model)
	current = updateModel(t, current, load().(modelsMessage))
	presentation := current.contextPresentation()
	if !current.modelsRefreshSelected || current.modelSelection != 0 ||
		presentation.selectedLine == nil || *presentation.selectedLine != 0 ||
		len(presentation.lines) < 2 || presentation.lines[0] != "Refresh All" ||
		reader.calls != 1 || executor.calls != 0 {
		t.Fatalf(
			"Models load selection = %#v presentation=%#v calls=%d/%d",
			current,
			presentation,
			reader.calls,
			executor.calls,
		)
	}
}

func TestModelsLoadSelectsFirstModelWhenRefreshActionDisabled(t *testing.T) {
	tests := []struct {
		name   string
		locked bool
		state  bulkActionSlotState
		kind   BulkActionKind
	}{
		{
			name:  "busy",
			state: bulkActionSlotRunning,
			kind:  BulkActionRefreshQuota,
		},
		{
			name:   "session_locked",
			locked: true,
			state:  bulkActionSlotIdle,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			reader := &headerModelsStub{rows: []ModelRow{
				testModelRow("host", "provider-model", "upstream", "Readable"),
			}}
			executor := &headerBulkActionsStub{}
			current := modelAtSize(96, 28)
			current.header.Models = reader
			current.header.BulkActions = executor
			current.bulkAction.locked = test.locked
			current.bulkAction.state = test.state
			current.bulkAction.kind = test.kind
			current.selection = 2

			updated, load := current.Update(keyCode(tea.KeyEnter))
			current = updated.(model)
			if current.modelsRefreshSelected {
				t.Fatalf("disabled action selected on entry: %#v", current)
			}
			current = updateModel(t, current, load().(modelsMessage))
			presentation := current.contextPresentation()
			if current.modelsRefreshSelected || current.modelSelection != 0 ||
				presentation.selectedLine == nil || *presentation.selectedLine != 1 {
				t.Fatalf(
					"disabled action did not fall back to first model: %#v presentation=%#v",
					current,
					presentation,
				)
			}
			current = updateModel(t, current, keyCode(tea.KeyEnter))
			if current.screen != screenModelDetail || executor.calls != 0 {
				t.Fatalf(
					"Enter on fallback model did not open detail: %#v calls=%d",
					current,
					executor.calls,
				)
			}
		})
	}
}

func TestModelsRefreshAllRequiresExplicitConfirmationAndReloadsAfterTerminal(t *testing.T) {
	reader := &headerModelsStub{rows: []ModelRow{
		testModelRow("host", "provider-model", "upstream", "Readable"),
	}}
	executor := &headerBulkActionsStub{}
	current := modelAtSize(96, 28)
	current.header.Models = reader
	current.header.BulkActions = executor
	current.selection = 2

	updated, load := current.Update(keyCode(tea.KeyEnter))
	current = updated.(model)
	if load == nil || executor.calls != 0 || reader.calls != 0 ||
		current.screen != screenModelsList || current.models.state != modelsLoading {
		t.Fatalf("Models entry was not read-only: %#v calls=%d/%d", current, executor.calls, reader.calls)
	}
	current = updateModel(t, current, load().(modelsMessage))
	if reader.calls != 1 || reader.networkCalls != 0 ||
		reader.mutationCalls != 0 || executor.calls != 0 {
		t.Fatalf(
			"initial projection calls reader/network/mutation/action=%d/%d/%d/%d",
			reader.calls,
			reader.networkCalls,
			reader.mutationCalls,
			executor.calls,
		)
	}

	current = updateModel(t, current, keyCode(tea.KeyHome))
	if !current.modelsRefreshSelected {
		t.Fatal("Home did not select the Refresh All action")
	}
	current = updateModel(t, current, keyCode(tea.KeyEnter))
	confirmation := current.contextPresentation()
	if current.modelsFlow != modelsFlowConfirmation ||
		current.modelsConfirmationSelection != 0 || executor.calls != 0 ||
		confirmation.title != "Confirm Refresh All" ||
		len(confirmation.lines) != 3 ||
		confirmation.lines[0] != "Refresh models for all eligible accounts." ||
		confirmation.lines[1] != "Cancel" || confirmation.lines[2] != "Confirm" ||
		confirmation.selectedLine == nil || *confirmation.selectedLine != 1 {
		t.Fatalf("unsafe confirmation state: %#v presentation=%#v", current, confirmation)
	}
	current = updateModel(t, current, keyCode(tea.KeyEnter))
	if current.modelsFlow != modelsFlowBrowse || executor.calls != 0 {
		t.Fatalf("default Cancel invoked refresh: flow=%d calls=%d", current.modelsFlow, executor.calls)
	}

	current = updateModel(t, current, keyCode(tea.KeyEnter))
	current = updateModel(t, current, keyCode(tea.KeyDown))
	updated, actionCommand := current.Update(keyCode(tea.KeyEnter))
	current = updated.(model)
	if actionCommand == nil || current.modelsFlow != modelsFlowApplying ||
		executor.calls != 0 {
		t.Fatalf("explicit Confirm did not start a bounded command: %#v", current)
	}
	actionMessage := actionCommand().(bulkActionMessage)
	if executor.calls != 1 || executor.lastKind != BulkActionRefreshModels {
		t.Fatalf("bulk executor calls=%d kind=%d", executor.calls, executor.lastKind)
	}
	updated, reload := current.Update(actionMessage)
	current = updated.(model)
	if reload == nil || current.modelsFlow != modelsFlowReloading ||
		current.models.state != modelsLoading || reader.calls != 1 {
		t.Fatalf("terminal result did not gate durable reload: %#v", current)
	}
	current = updateModel(t, current, singleCommandMessage[modelsMessage](t, reload))
	if reader.calls != 2 || current.modelsFlow != modelsFlowResult ||
		!current.modelsReloadOK ||
		!strings.Contains(strings.Join(current.contextPresentation().lines, "\n"), "Models refreshed.") {
		t.Fatalf("terminal reload/result = %#v calls=%d", current, reader.calls)
	}
}

func TestModelsRefreshActionDoesNotAffectColumnMeasurement(t *testing.T) {
	rows := []ModelRow{
		testModelRow("short", "provider-a", "upstream-a", "Short"),
		testModelRow("long", "provider-b", "upstream-b", "A longer model name"),
	}
	fact := modelsFact{
		state:                         modelsReady,
		rows:                          rows,
		skippedRows:                   2,
		catalogVariantsOmitted:        3,
		modelCatalogIdentityConflicts: 4,
		modelCatalogRefreshRequired:   true,
	}
	const width = 48
	base := modelsListPresentation(
		fact,
		0,
		width,
		false,
		"",
	)
	action := actionPresentationItem{
		label:   "Refresh All",
		enabled: false,
		reason:  strings.Repeat("very long disabled reason ", 8),
	}
	withAction := modelsScreenPresentation(
		fact,
		0,
		width,
		false,
		"",
		false,
		action,
	)
	if len(withAction.lines) != len(base.lines)+1 {
		t.Fatalf("action line count = %#v", withAction.lines)
	}
	if withAction.lines[0] != truncateModelText(action.plainLine(), width) {
		t.Fatalf("action was not prepended or bounded: %#v", withAction.lines)
	}
	for index := range base.lines {
		if withAction.lines[index+1] != base.lines[index] {
			t.Fatalf(
				"action changed logical model columns at %d: %q != %q",
				index,
				withAction.lines[index+1],
				base.lines[index],
			)
		}
	}
	if base.selectedLine == nil || withAction.selectedLine == nil ||
		*withAction.selectedLine != *base.selectedLine+1 {
		t.Fatalf(
			"prepended action did not shift model selection: base=%#v action=%#v",
			base.selectedLine,
			withAction.selectedLine,
		)
	}
}

func TestModelsRefreshActionPrecedesModelsAndHighlightsSelectedModelRow(t *testing.T) {
	current := modelsSearchModel([]ModelRow{
		testModelRow("host-a", "provider-a", "upstream-a", "Alpha"),
		testModelRow("host-b", "provider-b", "upstream-b", "Beta"),
	})
	current.styles = knownStyleSheet(true, false, true)
	current.modelSelection = 1
	current = current.normalized()

	presentation := current.contextPresentation()
	if len(presentation.lines) < 3 || presentation.lines[0] != "Refresh All" ||
		presentation.selectedLine == nil || *presentation.selectedLine != 2 ||
		!strings.HasPrefix(presentation.lines[2], "Beta ") {
		t.Fatalf("prepended model selection = %#v", presentation)
	}
	rendered := stripRenderStyles(current.View().Content)
	if !strings.Contains(
		rendered,
		presentation.lines[2]+plainSelectedSuffix,
	) || strings.Contains(rendered, "Refresh All"+plainSelectedSuffix) {
		t.Fatalf("selected model row was not highlighted: %q", rendered)
	}

	current = updateModel(t, current, keyCode(tea.KeyHome))
	presentation = current.contextPresentation()
	if !current.modelsRefreshSelected || presentation.selectedLine == nil ||
		*presentation.selectedLine != 0 {
		t.Fatalf("Home did not select the prepended action: %#v", current)
	}
	rendered = stripRenderStyles(current.View().Content)
	if !strings.Contains(rendered, "Refresh All"+plainSelectedSuffix) {
		t.Fatalf("prepended action row was not highlighted: %q", rendered)
	}

	current = updateModel(t, current, keyCode(tea.KeyDown))
	presentation = current.contextPresentation()
	if current.modelsRefreshSelected || current.modelSelection != 0 ||
		presentation.selectedLine == nil || *presentation.selectedLine != 1 ||
		!strings.HasPrefix(presentation.lines[1], "Alpha ") {
		t.Fatalf("Down did not move from action to first model: %#v", current)
	}

	current = updateModel(t, current, keyCode(tea.KeyUp))
	presentation = current.contextPresentation()
	if !current.modelsRefreshSelected || presentation.selectedLine == nil ||
		*presentation.selectedLine != 0 {
		t.Fatalf("Up did not move from first model to action: %#v", current)
	}
}

func TestModelsRefreshActionPrecedesModelFreeBrowseStates(t *testing.T) {
	tests := []struct {
		name string
		fact modelsFact
		body []string
	}{
		{
			name: "empty",
			fact: modelsFact{state: modelsEmpty},
			body: []string{"No models are available."},
		},
		{
			name: "unavailable",
			fact: modelsFact{state: modelsUnavailable},
			body: []string{"Models could not be read."},
		},
		{
			name: "notice_only",
			fact: modelsFact{
				state:                         modelsReady,
				modelCatalogRefreshRequired:   true,
				catalogVariantsOmitted:        2,
				modelCatalogIdentityConflicts: 3,
			},
			body: []string{
				"Model catalog refresh required. Use Refresh All to retry.",
				"Catalog variants omitted: 2. Use Refresh All to retry.",
				"Model identity conflicts: 3.",
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			presentation := modelsScreenPresentation(
				test.fact,
				0,
				80,
				false,
				"",
				true,
				actionPresentationItem{label: "Refresh All", enabled: true},
			)
			want := append([]string{"Refresh All"}, test.body...)
			if !equalStrings(presentation.lines, want) ||
				presentation.selectedLine == nil ||
				*presentation.selectedLine != 0 {
				t.Fatalf("model-free action presentation = %#v", presentation)
			}
		})
	}
}

func TestModelsRefreshActionFirstNavigationKeepsScrollClamped(t *testing.T) {
	rows := make([]ModelRow, 24)
	for index := range rows {
		rows[index] = testModelRow(
			"host-"+strings.Repeat("x", index+1),
			"provider",
			"upstream",
			"Model "+strings.Repeat("Z", index+1),
		)
	}
	current := modelAtSize(54, 14)
	current.screen = screenModelsList
	current.models = modelsFact{state: modelsReady, rows: rows}
	current.focus = focusContext
	current = current.normalized()

	current = updateModel(t, current, keyCode(tea.KeyEnd))
	presentation := current.contextPresentation()
	if current.modelsRefreshSelected || current.modelSelection != len(rows)-1 ||
		presentation.selectedLine == nil ||
		*presentation.selectedLine != len(rows) ||
		current.contextOffset <= 0 ||
		*presentation.selectedLine < current.contextOffset ||
		*presentation.selectedLine >= current.contextOffset+current.contextHeight() {
		t.Fatalf("last model was not kept in the scrolled viewport: %#v", current)
	}

	current = updateModel(t, current, keyCode(tea.KeyHome))
	presentation = current.contextPresentation()
	if !current.modelsRefreshSelected || current.contextOffset != 0 ||
		presentation.selectedLine == nil || *presentation.selectedLine != 0 {
		t.Fatalf("prepended action did not clamp scroll to the top: %#v", current)
	}
}

func TestModelsEnterDistinguishesModelRowsFromRefreshAction(t *testing.T) {
	current := modelsSearchModel([]ModelRow{
		testModelRow("host", "provider-model", "upstream", "Readable"),
	})
	current.header.BulkActions = &headerBulkActionsStub{}
	current = updateModel(t, current, keyCode(tea.KeyEnter))
	if current.screen != screenModelDetail {
		t.Fatal("Enter on a model row did not open detail")
	}
	current = updateModel(t, current, keyText("q"))
	current = updateModel(t, current, keyCode(tea.KeyHome))
	current = updateModel(t, current, keyCode(tea.KeyEnter))
	if current.screen != screenModelsList ||
		current.modelsFlow != modelsFlowConfirmation {
		t.Fatalf("Enter on Refresh All did not open confirmation: %#v", current)
	}
}

func TestModelsRefreshActionDoesNotChangeSearchKeyContract(t *testing.T) {
	current := modelsSearchModel([]ModelRow{
		testModelRow("host-a", "provider-a", "upstream-a", "Alpha"),
		testModelRow("host-b", "provider-b", "upstream-b", "Beta"),
	})
	current = updateModel(t, current, keyText("/"))
	presentation := current.contextPresentation()
	if strings.Contains(strings.Join(presentation.lines, "\n"), "Refresh All") {
		t.Fatal("Refresh All entered the search result surface")
	}
	current = updateModel(t, current, keyText("r"))
	if current.modelsQuery != "r" || current.modelsFlow != modelsFlowBrowse {
		t.Fatalf("printable search key triggered an action: %#v", current)
	}
	current = updateModel(t, current, keyCode(tea.KeyBackspace))
	current = updateModel(t, current, keyCode(tea.KeyDown))
	if current.modelsQuery != "" || current.modelSelection != 1 ||
		current.modelsRefreshSelected {
		t.Fatalf("search input/navigation contract changed: %#v", current)
	}
	current = updateModel(t, current, keyCode(tea.KeyEscape))
	if current.screen != screenModelsList || current.modelsSearch ||
		current.modelsQuery != "" || current.modelsRefreshSelected {
		t.Fatalf("Esc did not clear to the full model list: %#v", current)
	}
}

func TestModelsUncertainLockPersistsAcrossNavigationAndDisablesAction(t *testing.T) {
	executor := &headerBulkActionsStub{result: BulkActionResult{
		Outcome:         BulkActionUncertain,
		CleanupVerified: true,
	}}
	reader := &headerModelsStub{}
	current := modelAtSize(96, 28)
	current.header.Models = reader
	current.header.BulkActions = executor
	current.screen = screenModelsList
	current.models = modelsFact{state: modelsEmpty}
	current.modelsRefreshSelected = true
	current.focus = focusContext
	current = current.normalized()
	current = updateModel(t, current, keyCode(tea.KeyEnter))
	current = updateModel(t, current, keyCode(tea.KeyDown))
	updated, command := current.Update(keyCode(tea.KeyEnter))
	current = updated.(model)
	message := command().(bulkActionMessage)
	updated, reload := current.Update(message)
	current = updated.(model)
	current = updateModel(t, current, singleCommandMessage[modelsMessage](t, reload))
	current = updateModel(t, current, keyCode(tea.KeyEnter))
	if !current.bulkAction.locked || executor.calls != 1 {
		t.Fatalf("uncertain result did not lock session: %#v", current.bulkAction)
	}
	line := bulkRefreshActionItem(
		current.bulkAction.locked,
		current.bulkAction.state,
	).plainLine()
	if line != "Refresh All — A previous refresh could not be confirmed. Restart w8ro to retry." {
		t.Fatalf("disabled line = %q", line)
	}
	current = current.backToRoot()
	if !current.bulkAction.locked {
		t.Fatal("backToRoot cleared the session lock")
	}
	current.screen = screenModelsList
	current.models = modelsFact{state: modelsEmpty}
	current = current.normalized()
	if current.modelsRefreshSelected {
		t.Fatal("locked Refresh All remained selectable")
	}
	current = updateModel(t, current, keyCode(tea.KeyEnter))
	if executor.calls != 1 || current.modelsFlow != modelsFlowBrowse {
		t.Fatalf("locked action invoked executor: calls=%d flow=%d", executor.calls, current.modelsFlow)
	}
}

func TestModelsBulkActionQAndEscapeCancelJoinBeforeReload(t *testing.T) {
	for _, test := range []struct {
		name string
		key  tea.KeyPressMsg
	}{
		{name: "q", key: keyText("q")},
		{name: "escape", key: keyCode(tea.KeyEscape)},
	} {
		t.Run(test.name, func(t *testing.T) {
			started := make(chan struct{})
			cleanup := make(chan struct{})
			executor := bulkActionExecutorFunc(func(
				ctx context.Context,
				_ BulkActionKind,
			) BulkActionResult {
				close(started)
				<-ctx.Done()
				close(cleanup)
				return BulkActionResult{
					Outcome:         BulkActionUnavailable,
					CleanupVerified: true,
				}
			})
			current := modelAtSize(96, 28)
			current.header.Models = &headerModelsStub{}
			current.screen = screenModelsList
			current.models = modelsFact{state: modelsEmpty}
			current.modelsFlow = modelsFlowApplying
			command, ok := current.bulkAction.start(
				executor,
				BulkActionRefreshModels,
				time.Second,
			)
			if !ok {
				t.Fatal("bulk action did not start")
			}
			terminal := make(chan bulkActionMessage, 1)
			go func() {
				terminal <- command().(bulkActionMessage)
			}()
			<-started
			updated, join := current.Update(test.key)
			current = updated.(model)
			if join == nil || current.modelsFlow != modelsFlowCancelling {
				t.Fatalf("cancel key did not retain join state: %#v", current)
			}
			joined := join().(bulkActionMessage)
			select {
			case <-cleanup:
			default:
				t.Fatal("join returned before cleanup")
			}
			updated, reload := current.Update(joined)
			current = updated.(model)
			if reload == nil || current.modelsFlow != modelsFlowReloading ||
				current.bulkAction.state != bulkActionSlotIdle {
				t.Fatalf("joined cancel did not start durable reload: %#v", current)
			}
			<-terminal
		})
	}
}

func TestModelsBulkActionControlCJoinsThenQuits(t *testing.T) {
	started := make(chan struct{})
	cleanup := make(chan struct{})
	executor := bulkActionExecutorFunc(func(
		ctx context.Context,
		_ BulkActionKind,
	) BulkActionResult {
		close(started)
		<-ctx.Done()
		close(cleanup)
		return BulkActionResult{
			Outcome:         BulkActionUnavailable,
			CleanupVerified: true,
		}
	})
	current := modelAtSize(96, 28)
	current.screen = screenModelsList
	current.models = modelsFact{state: modelsEmpty}
	current.modelsFlow = modelsFlowApplying
	command, ok := current.bulkAction.start(
		executor,
		BulkActionRefreshModels,
		time.Second,
	)
	if !ok {
		t.Fatal("bulk action did not start")
	}
	terminal := make(chan bulkActionMessage, 1)
	go func() {
		terminal <- command().(bulkActionMessage)
	}()
	<-started
	updated, join := current.Update(
		tea.KeyPressMsg(tea.Key{Code: 'c', Mod: tea.ModCtrl}),
	)
	current = updated.(model)
	if join == nil || !current.bulkAction.quitAfterJoin {
		t.Fatalf("ctrl+c did not retain quit-after-join: %#v", current.bulkAction)
	}
	joined := join().(bulkActionMessage)
	select {
	case <-cleanup:
	default:
		t.Fatal("ctrl+c join returned before cleanup")
	}
	_, quit := current.Update(joined)
	if quit == nil {
		t.Fatal("joined ctrl+c returned no quit command")
	}
	if _, ok := quit().(tea.QuitMsg); !ok {
		t.Fatalf("joined ctrl+c command = %T", quit())
	}
	<-terminal
}

func TestModelsRefreshFlowsRemainBoundedAcrossLayouts(t *testing.T) {
	for _, size := range [][2]int{
		{120, 36}, {96, 28}, {72, 20}, {54, 14}, {40, 12},
	} {
		for _, flow := range []modelsFlowState{
			modelsFlowBrowse,
			modelsFlowConfirmation,
			modelsFlowApplying,
			modelsFlowCancelling,
			modelsFlowReloading,
			modelsFlowResult,
		} {
			current := modelAtSize(size[0], size[1])
			current.screen = screenModelsList
			current.models = modelsFact{
				state: modelsReady,
				rows: []ModelRow{
					testModelRow("host", "provider-model", "upstream", "Readable"),
				},
			}
			current.modelsFlow = flow
			current.modelsPendingResult = BulkActionResult{
				Outcome:         BulkActionUncertain,
				CleanupVerified: false,
			}
			current.modelsReloadOK = true
			current.bulkAction.locked = flow == modelsFlowBrowse ||
				flow == modelsFlowResult
			current.focus = focusContext
			current = current.normalized()
			rendered := current.View().Content
			assertRenderBounds(t, rendered, size[0], size[1])
			lines := strings.Split(rendered, "\n")
			if !strings.Contains(lines[0], productName) ||
				!strings.Contains(lines[1], "API") ||
				strings.TrimSpace(stripRenderStyles(lines[len(lines)-1])) == "" {
				t.Fatalf(
					"header or contextual footer is missing at %dx%d flow=%d: %q",
					size[0],
					size[1],
					flow,
					rendered,
				)
			}
		}
	}
}

func TestModelsLockedActionUsesSharedDisabledPresentation(t *testing.T) {
	action := bulkRefreshActionItem(true, bulkActionSlotIdle)
	presentation := modelsScreenPresentation(
		modelsFact{state: modelsEmpty},
		0,
		120,
		false,
		"",
		false,
		action,
	)
	if got := presentation.lines[0]; got != "Refresh All — A previous refresh could not be confirmed. Restart w8ro to retry." {
		t.Fatalf("shared disabled action line = %q", got)
	}
}

func TestUpdateModelsFlowKeyContract(t *testing.T) {
	t.Run("confirmation_arrows_and_ws_clamp_and_normalize", func(t *testing.T) {
		m := modelAtSize(96, 28)
		m.screen = screenModelsList
		m.modelsFlow = modelsFlowConfirmation
		m.modelsConfirmationSelection = 0
		m.selection = 99

		// Up and w at 0 clamp to Cancel (0) and normalize.
		for _, upKey := range []tea.KeyPressMsg{keyCode(tea.KeyUp), keyText("w")} {
			mZero := m
			got, cmd := mZero.updateModelsFlowKey(upKey)
			gotModel := got.(model)
			if cmd != nil || gotModel.modelsFlow != modelsFlowConfirmation ||
				gotModel.modelsConfirmationSelection != 0 || gotModel.selection == 99 {
				t.Fatalf("%q at 0 in confirmation = sel:%d norm:%d cmd:%v",
					upKey.String(), gotModel.modelsConfirmationSelection, gotModel.selection, cmd)
			}
		}

		// Down and s move 0 -> 1, stay clamped at 1, and normalize.
		for _, downKey := range []tea.KeyPressMsg{keyCode(tea.KeyDown), keyText("s")} {
			mDown := m
			down, cmd := mDown.updateModelsFlowKey(downKey)
			gotDown := down.(model)
			if cmd != nil || gotDown.modelsFlow != modelsFlowConfirmation ||
				gotDown.modelsConfirmationSelection != 1 || gotDown.selection == 99 {
				t.Fatalf("%q in confirmation = sel:%d norm:%d cmd:%v",
					downKey.String(), gotDown.modelsConfirmationSelection, gotDown.selection, cmd)
			}
			clamped, cmd := gotDown.updateModelsFlowKey(downKey)
			if cmd != nil || clamped.(model).modelsConfirmationSelection != 1 {
				t.Fatalf("second %q did not stay clamped at 1: sel:%d cmd:%v",
					downKey.String(), clamped.(model).modelsConfirmationSelection, cmd)
			}
		}

		// Up and w move 1 -> 0 and normalize.
		for _, upKey := range []tea.KeyPressMsg{keyCode(tea.KeyUp), keyText("w")} {
			mOne := m
			mOne.modelsConfirmationSelection = 1
			up, cmd := mOne.updateModelsFlowKey(upKey)
			gotUp := up.(model)
			if cmd != nil || gotUp.modelsFlow != modelsFlowConfirmation ||
				gotUp.modelsConfirmationSelection != 0 || gotUp.selection == 99 {
				t.Fatalf("%q from 1 in confirmation = sel:%d norm:%d cmd:%v",
					upKey.String(), gotUp.modelsConfirmationSelection, gotUp.selection, cmd)
			}
		}

		// Unrecognized key leaves selection and state unchanged.
		mOne := m
		mOne.modelsConfirmationSelection = 1
		ignoredX, cmd := mOne.updateModelsFlowKey(keyText("x"))
		if cmd != nil || ignoredX.(model).modelsConfirmationSelection != 1 || ignoredX.(model).selection != 99 {
			t.Fatalf("unrecognized key mutated confirmation: %#v", ignoredX.(model))
		}
	})

	t.Run("confirmation_enter_cancel_and_escape_q", func(t *testing.T) {
		executor := &headerBulkActionsStub{}
		m := modelAtSize(96, 28)
		m.screen = screenModelsList
		m.header.BulkActions = executor
		m.modelsFlow = modelsFlowConfirmation
		m.modelsConfirmationSelection = 0
		m.contextOffset = 3

		pres := m.contextPresentation()
		if pres.title != "Confirm Refresh All" || len(pres.lines) == 0 ||
			pres.lines[0] != "Refresh models for all eligible accounts." {
			t.Fatalf("unexpected models confirmation presentation: %#v", pres)
		}

		canceled, cmd := m.updateModelsFlowKey(keyCode(tea.KeyEnter))
		gotCancel := canceled.(model)
		if cmd != nil || gotCancel.modelsFlow != modelsFlowBrowse ||
			gotCancel.contextOffset != 0 || executor.calls != 0 {
			t.Fatalf("Enter cancel = flow:%d offset:%d calls:%d",
				gotCancel.modelsFlow, gotCancel.contextOffset, executor.calls)
		}

		for _, exitKey := range []tea.KeyPressMsg{
			keyCode(tea.KeyEscape), keyCode(tea.KeyEsc), keyText("q"),
		} {
			mc := m
			mc.modelsConfirmationSelection = 1
			mc.contextOffset = 3
			exited, cmd := mc.updateModelsFlowKey(exitKey)
			gotExit := exited.(model)
			if cmd != nil || gotExit.modelsFlow != modelsFlowBrowse ||
				gotExit.modelsConfirmationSelection != 0 ||
				gotExit.contextOffset != 0 || executor.calls != 0 {
				t.Fatalf("exit key %v = flow:%d sel:%d offset:%d calls:%d",
					exitKey, gotExit.modelsFlow, gotExit.modelsConfirmationSelection,
					gotExit.contextOffset, executor.calls)
			}
		}
	})

	t.Run("confirmation_enter_confirm_start_failure_and_success", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			locked bool
			state  bulkActionSlotState
		}{
			{"locked", true, bulkActionSlotIdle},
			{"already_running", false, bulkActionSlotRunning},
		} {
			t.Run(tc.name, func(t *testing.T) {
				executor := &headerBulkActionsStub{}
				m := modelAtSize(96, 28)
				m.screen = screenModelsList
				m.header.BulkActions = executor
				m.modelsFlow = modelsFlowConfirmation
				m.modelsConfirmationSelection = 1
				m.bulkAction.locked = tc.locked
				m.bulkAction.state = tc.state

				next, cmd := m.updateModelsFlowKey(keyCode(tea.KeyEnter))
				got := next.(model)
				wantResult := BulkActionResult{
					Outcome:         BulkActionUncertain,
					CleanupVerified: false,
				}
				if cmd != nil || got.modelsFlow != modelsFlowResult ||
					got.modelsPendingResult != wantResult ||
					!got.bulkAction.locked || !got.modelsReloadOK ||
					executor.calls != 0 {
					t.Fatalf("start failure = flow:%d res:%#v locked:%t reload:%t calls:%d cmd:%v",
						got.modelsFlow, got.modelsPendingResult, got.bulkAction.locked,
						got.modelsReloadOK, executor.calls, cmd)
				}
				pres := got.contextPresentation()
				if !strings.Contains(strings.Join(pres.lines, "\n"), "Model refresh outcome is uncertain.") {
					t.Fatalf("unexpected uncertain result lines: %#v", pres.lines)
				}
			})
		}

		executor := &headerBulkActionsStub{}
		m := modelAtSize(96, 28)
		m.screen = screenModelsList
		m.header.BulkActions = executor
		m.modelsFlow = modelsFlowConfirmation
		m.modelsConfirmationSelection = 1
		m.contextOffset = 2

		next, cmd := m.updateModelsFlowKey(keyCode(tea.KeyEnter))
		got := next.(model)
		if cmd == nil || got.modelsFlow != modelsFlowApplying ||
			got.contextOffset != 0 || got.bulkAction.state != bulkActionSlotRunning ||
			got.bulkAction.kind != BulkActionRefreshModels {
			t.Fatalf("start success = flow:%d offset:%d slot:%#v",
				got.modelsFlow, got.contextOffset, got.bulkAction)
		}
		if got.contextPresentation().lines[0] != "Refreshing models…" {
			t.Fatalf("unexpected applying line: %#v", got.contextPresentation())
		}
		msg, ok := cmd().(bulkActionMessage)
		if !ok || msg.kind != BulkActionRefreshModels || executor.calls != 1 ||
			executor.lastKind != BulkActionRefreshModels {
			t.Fatalf("executed bulk command = %#v calls=%d kind=%d", msg, executor.calls, executor.lastKind)
		}
	})

	t.Run("applying_cancel_keys_and_ignored_keys", func(t *testing.T) {
		for _, cancelKey := range []tea.KeyPressMsg{
			keyCode(tea.KeyEscape), keyCode(tea.KeyEsc), keyText("q"),
		} {
			started := make(chan struct{})
			cleanup := make(chan struct{})
			executor := bulkActionExecutorFunc(func(ctx context.Context, _ BulkActionKind) BulkActionResult {
				close(started)
				<-ctx.Done()
				close(cleanup)
				return BulkActionResult{Outcome: BulkActionUnavailable, CleanupVerified: true}
			})
			m := modelAtSize(96, 28)
			m.screen = screenModelsList
			m.modelsFlow = modelsFlowApplying
			m.contextOffset = 2
			runCmd, ok := m.bulkAction.start(executor, BulkActionRefreshModels, time.Second)
			if !ok {
				t.Fatal("bulk action failed to start")
			}
			done := make(chan bulkActionMessage, 1)
			go func() { done <- runCmd().(bulkActionMessage) }()
			<-started

			for _, ignored := range []tea.KeyPressMsg{
				keyCode(tea.KeyEnter), keyCode(tea.KeyUp), keyCode(tea.KeyDown),
				keyText("w"), keyText("s"), keyText("x"),
			} {
				mUnnorm := m
				mUnnorm.selection = 99
				kept, cmd := mUnnorm.updateModelsFlowKey(ignored)
				if cmd != nil || kept.(model).modelsFlow != modelsFlowApplying ||
					kept.(model).selection != 99 || kept.(model).bulkAction.state != bulkActionSlotRunning {
					t.Fatalf("applying did not ignore %v", ignored)
				}
			}

			cancelled, joinCmd := m.updateModelsFlowKey(cancelKey)
			got := cancelled.(model)
			if joinCmd == nil || got.modelsFlow != modelsFlowCancelling ||
				got.contextOffset != 0 || got.bulkAction.state != bulkActionSlotCancelling ||
				got.bulkAction.quitAfterJoin {
				t.Fatalf("applying cancel %v = flow:%d slot:%#v", cancelKey, got.modelsFlow, got.bulkAction)
			}
			_ = joinCmd().(bulkActionMessage)
			<-cleanup
			<-done
		}
	})

	t.Run("cancelling_reloading_and_browse_ignore_all_keys", func(t *testing.T) {
		for _, flow := range []modelsFlowState{
			modelsFlowCancelling, modelsFlowReloading, modelsFlowBrowse,
		} {
			for _, msg := range []tea.KeyPressMsg{
				keyCode(tea.KeyEnter), keyCode(tea.KeyEscape), keyCode(tea.KeyEsc),
				keyText("q"), keyCode(tea.KeyUp), keyCode(tea.KeyDown), keyText("x"),
			} {
				m := modelAtSize(96, 28)
				m.screen = screenModelsList
				m.modelsFlow = flow
				m.selection = 99
				next, cmd := m.updateModelsFlowKey(msg)
				got := next.(model)
				if cmd != nil || got.modelsFlow != flow || got.selection != 99 {
					t.Fatalf("flow=%d key=%v mutated state: flow=%d sel=%d cmd=%v",
						flow, msg, got.modelsFlow, got.selection, cmd)
				}
			}
		}
	})

	t.Run("result_dismiss_keys_ignored_keys_and_refresh_selected", func(t *testing.T) {
		nonEmptyRows := []ModelRow{testModelRow("h1", "p1", "u1", "Alpha")}
		for _, dismissKey := range []tea.KeyPressMsg{
			keyCode(tea.KeyEnter), keyCode(tea.KeyEscape), keyCode(tea.KeyEsc), keyText("q"),
		} {
			m := modelAtSize(96, 28)
			m.screen = screenModelsList
			m.models = modelsFact{state: modelsReady, rows: nonEmptyRows}
			m.modelsFlow = modelsFlowResult
			m.modelsConfirmationSelection = 1
			m.modelsPendingResult = BulkActionResult{Outcome: BulkActionRefreshed, CleanupVerified: true}
			m.modelsReloadOK = true
			m.modelsRefreshSelected = true
			m.contextOffset = 2

			next, cmd := m.updateModelsFlowKey(dismissKey)
			got := next.(model)
			if cmd != nil || got.modelsFlow != modelsFlowBrowse ||
				got.modelsConfirmationSelection != 0 ||
				got.modelsPendingResult != (BulkActionResult{}) ||
				got.modelsReloadOK || got.modelsRefreshSelected ||
				got.contextOffset != 0 {
				t.Fatalf("result dismiss %v (non-empty) = %#v", dismissKey, got)
			}
		}

		// Empty rows unlocked -> modelsRefreshSelected becomes true.
		mEmpty := modelAtSize(96, 28)
		mEmpty.screen = screenModelsList
		mEmpty.models = modelsFact{state: modelsEmpty}
		mEmpty.modelsFlow = modelsFlowResult
		mEmpty.modelsRefreshSelected = false
		gotEmpty, _ := mEmpty.updateModelsFlowKey(keyCode(tea.KeyEnter))
		if !gotEmpty.(model).modelsRefreshSelected {
			t.Fatal("empty models result dismiss did not select Refresh All")
		}

		// Empty rows locked -> normalized() clears modelsRefreshSelected.
		mEmptyLocked := mEmpty
		mEmptyLocked.bulkAction.locked = true
		gotLocked, _ := mEmptyLocked.updateModelsFlowKey(keyCode(tea.KeyEnter))
		if gotLocked.(model).modelsRefreshSelected {
			t.Fatal("locked empty models result dismiss selected disabled Refresh All")
		}

		// Other keys in Result do not dismiss or normalize.
		for _, ignored := range []tea.KeyPressMsg{
			keyCode(tea.KeyUp), keyCode(tea.KeyDown), keyText("w"), keyText("s"), keyText("x"),
		} {
			mStay := modelAtSize(96, 28)
			mStay.screen = screenModelsList
			mStay.modelsFlow = modelsFlowResult
			mStay.modelsPendingResult = BulkActionResult{Outcome: BulkActionRefreshed, CleanupVerified: true}
			mStay.modelsReloadOK = true
			mStay.selection = 99
			next, cmd := mStay.updateModelsFlowKey(ignored)
			got := next.(model)
			if cmd != nil || got.modelsFlow != modelsFlowResult ||
				!got.modelsReloadOK || got.selection != 99 {
				t.Fatalf("result did not ignore %v", ignored)
			}
		}
	})
}

func TestModelsFlowKeyHintsContract(t *testing.T) {
	wantConfirm := []keyHint{
		{key: "↑/↓", action: "Choose", helpKeys: []string{"↑", "↓"}, helpAction: "Choose cancel or confirm"},
		{key: "Enter", action: "Select", helpAction: "Select the highlighted choice"},
		{key: "Esc", action: "Cancel", helpAction: "Cancel and return to Models"},
		{key: "q", action: "Back", helpAction: "Cancel and return to Models", footerMustShow: true},
	}
	wantApplying := []keyHint{
		{key: "Esc/q", action: "Cancel", helpKeys: []string{"Esc", "q"}, helpAction: "Cancel and join the refresh"},
		{key: "ctrl+c", action: "Interrupt", helpAction: "Cancel, join, and exit", footerMustShow: true},
	}
	wantResult := []keyHint{
		{key: "Enter", action: "Back", helpAction: "Return to Models"},
		{key: "Esc/q", action: "Back", helpKeys: []string{"Esc", "q"}, helpAction: "Return to Models", footerMustShow: true},
	}
	wantDefault := []keyHint{{
		key: "ctrl+c", action: "Interrupt", helpAction: "Cancel, join, and exit", footerMustShow: true,
	}}

	for _, tc := range []struct {
		name string
		flow modelsFlowState
		want []keyHint
	}{
		{"confirmation", modelsFlowConfirmation, wantConfirm},
		{"applying", modelsFlowApplying, wantApplying},
		{"result", modelsFlowResult, wantResult},
		{"default_browse", modelsFlowBrowse, wantDefault},
		{"default_cancelling", modelsFlowCancelling, wantDefault},
		{"default_reloading", modelsFlowReloading, wantDefault},
		{"default_unknown", modelsFlowState(99), wantDefault},
	} {
		for _, helpVisible := range []bool{false, true} {
			suffix := "false"
			if helpVisible {
				suffix = "true"
			}
			t.Run(tc.name+"/help="+suffix, func(t *testing.T) {
				m := modelAtSize(96, 28)
				m.screen = screenModelsList
				m.modelsFlow = tc.flow
				m.helpVisible = helpVisible
				got := m.modelsFlowKeyHints()
				if !reflect.DeepEqual(got, tc.want) {
					t.Fatalf("flow=%d help=%t hints = %#v, want %#v", tc.flow, helpVisible, got, tc.want)
				}
			})
		}
	}
}

type buildUnavailableBulkActionsStub struct {
	*headerBulkActionsStub
	buildUnavailable bool
}

func (stub buildUnavailableBulkActionsStub) BulkActionsBuildUnavailable() bool {
	return stub.buildUnavailable
}

func TestModelsRefreshAllDisabledInUnboundBuildAcrossStatesAndWidths(t *testing.T) {
	executor := &headerBulkActionsStub{
		result: BulkActionResult{
			Outcome:         BulkActionBuildUnavailable,
			CleanupVerified: true,
		},
	}
	stub := buildUnavailableBulkActionsStub{
		headerBulkActionsStub: executor,
		buildUnavailable:      true,
	}

	t.Run("ready_models_and_search_and_widths", func(t *testing.T) {
		rows := []ModelRow{testModelRow("host-a", "provider-a", "upstream-a", "Alpha")}
		current := modelAtSize(96, 28)
		current.header.Models = &headerModelsStub{rows: rows}
		current.header.BulkActions = stub
		current.selection = 2

		updated, load := current.Update(keyCode(tea.KeyEnter))
		current = updated.(model)
		current = updateModel(t, current, singleCommandMessage[modelsMessage](t, load))

		if current.modelsRefreshSelected {
			t.Fatal("unbound Models Refresh All must not be selected")
		}
		presentation := current.contextPresentation()
		if len(presentation.lines) == 0 || presentation.lines[0] != "Refresh All — Unavailable in this build." {
			t.Fatalf("unbound Models line 0 = %#v", presentation.lines)
		}
		if presentation.selectedLine == nil || *presentation.selectedLine != 1 {
			t.Fatalf("selected line = %v, want model row 1", presentation.selectedLine)
		}
		for _, hint := range current.modelsBrowseKeyHints(nil) {
			if hint.action == "Review" {
				t.Fatalf("unbound Models showed Enter Review hint: %#v", hint)
			}
		}

		// Up/Home cannot select disabled Refresh All; Enter opens model detail instead of confirmation.
		current = updateModel(t, current, keyCode(tea.KeyUp))
		current = updateModel(t, current, keyCode(tea.KeyHome))
		if current.modelsRefreshSelected {
			t.Fatal("Up/Home selected disabled Refresh All")
		}
		current = updateModel(t, current, keyCode(tea.KeyEnter))
		if current.screen != screenModelDetail || current.modelsFlow != modelsFlowBrowse || executor.calls != 0 {
			t.Fatalf("Enter on unbound Models did not open model detail: screen=%d flow=%d calls=%d", current.screen, current.modelsFlow, executor.calls)
		}
		current = updateModel(t, current, keyText("q"))
		if current.screen != screenModelsList {
			t.Fatalf("Back from model detail returned to screen=%d, want screenModelsList", current.screen)
		}
		// Search mode hides Refresh All row and keeps searching functional.
		current = updateModel(t, current, keyText("/"))
		if !current.modelsSearch || strings.Contains(strings.Join(current.contextPresentation().lines, "\n"), "Refresh All") {
			t.Fatalf("search mode kept Refresh All: %#v", current.contextPresentation().lines)
		}
		current = updateModel(t, current, keyCode(tea.KeyEscape))

		for _, size := range [][2]int{{48, 14}, {54, 14}, {80, 24}, {120, 36}} {
			sized := updateModel(t, current, tea.WindowSizeMsg{Width: size[0], Height: size[1]})
			rendered := renderShell(sized)
			plain := stripRenderStyles(rendered)
			if !strings.Contains(plain, "Refresh All") {
				t.Fatalf("unbound Models at %dx%d missing Refresh All: %q", size[0], size[1], plain)
			}
			if size[0] >= 80 && !strings.Contains(plain, "Unavailable in this build.") {
				t.Fatalf("unbound Models at %dx%d missing build-unavailable reason: %q", size[0], size[1], plain)
			}
			for _, line := range strings.Split(rendered, "\n") {
				if lipgloss.Width(line) > size[0] {
					t.Fatalf("unbound Models overflow at %dx%d: %q", size[0], size[1], line)
				}
			}
		}

		// Locked reason still takes precedence over build-unavailable reason.
		locked := current
		locked.bulkAction.locked = true
		locked = locked.normalized()
		if got := locked.contextPresentation().lines[0]; got != "Refresh All — A previous refresh could not be confirmed. Restart w8ro to retry." {
			t.Fatalf("locked precedence line = %q", got)
		}
	})

	t.Run("empty_models_cannot_enter_confirmation", func(t *testing.T) {
		current := modelAtSize(96, 28)
		current.header.Models = &headerModelsStub{}
		current.header.BulkActions = stub
		current.screen = screenModelsList
		current.models = modelsFact{state: modelsEmpty}
		current = current.normalized()

		if current.modelsRefreshSelected {
			t.Fatal("empty unbound Models selected disabled Refresh All")
		}
		current = updateModel(t, current, keyCode(tea.KeyEnter))
		if current.modelsFlow != modelsFlowBrowse || executor.calls != 0 {
			t.Fatalf("Enter on empty unbound Models opened confirmation: flow=%d calls=%d", current.modelsFlow, executor.calls)
		}
	})

	t.Run("defensive_result_presentation", func(t *testing.T) {
		got := modelsRefreshResultPresentation(
			BulkActionResult{Outcome: BulkActionBuildUnavailable, CleanupVerified: true},
			true,
			false,
		)
		if len(got.lines) != 1 || got.lines[0] != "This build cannot refresh models. Install an official release." {
			t.Fatalf("Models BuildUnavailable result = %#v", got.lines)
		}
	})
}
