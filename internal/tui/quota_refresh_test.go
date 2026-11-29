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

func TestQuotaRefreshAllRequiresExplicitConfirmationAndReloadsWithoutSecondTickChain(t *testing.T) {
	remaining := int64(500_000)
	reader := &headerQuotaStub{rows: []QuotaRow{{
		ProviderID:      "provider",
		AccountID:       "account",
		AccountLabel:    "user",
		BucketID:        "bucket",
		RemainingMicros: &remaining,
		Freshness:       "fresh",
		CapturedAt:      "2026-08-25T11:30:00Z",
	}}}
	executor := &headerBulkActionsStub{}
	current := modelAtSize(96, 28)
	current.header.Quota = reader
	current.header.BulkActions = executor
	current.selection = 3

	updated, openCommand := current.Update(keyCode(tea.KeyEnter))
	current = updated.(model)
	if openCommand == nil || executor.calls != 0 || reader.calls != 0 ||
		current.screen != screenQuota || current.quota.state != quotaLoading {
		t.Fatalf(
			"Quota entry was not read-only: %#v calls=%d/%d",
			current,
			executor.calls,
			reader.calls,
		)
	}
	entryGeneration := current.quotaTickGeneration
	openResult := openCommand()
	openBatch, ok := openResult.(tea.BatchMsg)
	if !ok || len(openBatch) != 2 || entryGeneration == 0 {
		t.Fatalf("Quota entry command = %T/%d generation=%d", openResult, len(openBatch), entryGeneration)
	}
	message, ok := openBatch[0]().(quotaMessage)
	if !ok {
		t.Fatalf("Quota entry load command = %T", openBatch[0]())
	}
	current = updateModel(t, current, message)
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
	presentation := current.contextPresentation()
	if len(presentation.lines) == 0 || presentation.lines[0] != "Refresh All" ||
		presentation.selectedLine == nil || *presentation.selectedLine != 0 {
		t.Fatalf("Quota Refresh All affordance = %#v", presentation)
	}

	current = updateModel(t, current, keyCode(tea.KeyEnter))
	confirmation := current.contextPresentation()
	if current.quotaFlow != quotaFlowConfirmation ||
		current.quotaConfirmationSelection != 0 || executor.calls != 0 ||
		confirmation.title != "Confirm Refresh All" ||
		len(confirmation.lines) != 3 ||
		confirmation.lines[0] != "Refresh quota for all eligible accounts." ||
		confirmation.lines[1] != "Cancel" || confirmation.lines[2] != "Confirm" ||
		confirmation.selectedLine == nil || *confirmation.selectedLine != 1 {
		t.Fatalf("unsafe confirmation state: %#v presentation=%#v", current, confirmation)
	}
	current = updateModel(t, current, keyCode(tea.KeyEnter))
	if current.quotaFlow != quotaFlowBrowse || executor.calls != 0 {
		t.Fatalf("default Cancel invoked refresh: flow=%d calls=%d", current.quotaFlow, executor.calls)
	}

	current = updateModel(t, current, keyCode(tea.KeyEnter))
	current = updateModel(t, current, keyCode(tea.KeyDown))
	updated, actionCommand := current.Update(keyCode(tea.KeyEnter))
	current = updated.(model)
	if actionCommand == nil || current.quotaFlow != quotaFlowApplying ||
		executor.calls != 0 {
		t.Fatalf("explicit Confirm did not start a bounded command: %#v", current)
	}
	actionMessage := actionCommand().(bulkActionMessage)
	if executor.calls != 1 || executor.lastKind != BulkActionRefreshQuota {
		t.Fatalf("bulk executor calls=%d kind=%d", executor.calls, executor.lastKind)
	}
	updated, reloadCommand := current.Update(actionMessage)
	current = updated.(model)
	if reloadCommand == nil || current.quotaFlow != quotaFlowReloading ||
		current.quota.state != quotaLoading || reader.calls != 1 ||
		current.quotaTickGeneration != entryGeneration {
		t.Fatalf("terminal result did not gate durable reload: %#v", current)
	}
	reloadResult := reloadCommand()
	batch, ok := reloadResult.(tea.BatchMsg)
	if !ok || len(batch) != 2 {
		t.Fatalf("terminal reload = %T, want quota and availability commands", reloadResult)
	}
	reloadMessage := singleCommandMessage[quotaMessage](t, batch[0])
	singleCommandMessage[availabilityFactMessage](t, batch[1])
	current = updateModel(t, current, reloadMessage)
	if reader.calls != 2 || current.quotaFlow != quotaFlowResult ||
		!current.quotaReloadOK || current.quotaTickGeneration != entryGeneration ||
		current.quotaMinuteTick() == nil ||
		!strings.Contains(strings.Join(current.contextPresentation().lines, "\n"), "Quota refreshed.") {
		t.Fatalf("terminal reload/result = %#v calls=%d", current, reader.calls)
	}

	updated, nextTick := current.Update(quotaMinuteTickMessage{
		generation: entryGeneration,
		now:        time.Date(2026, 8, 25, 12, 1, 0, 0, time.UTC),
	})
	current = updated.(model)
	if nextTick == nil || current.quotaTickGeneration != entryGeneration {
		t.Fatalf("reload replaced or duplicated the original tick chain: %#v", current)
	}
}

func TestQuotaRefreshAffordancePreservesPinnedBodyAtEveryLayout(t *testing.T) {
	remainingA := int64(750_000)
	remainingB := int64(250_000)
	rows := []QuotaRow{
		{
			ProviderID: "provider-a", AccountID: "account-a", AccountLabel: "alpha",
			BucketID: "daily", Window: "daily", GroupLabel: "First group",
			RemainingMicros: &remainingA, ResetAt: "2026-08-25T13:00:00Z",
		},
		{
			ProviderID: "provider-a", AccountID: "account-a", AccountLabel: "alpha",
			BucketID: "weekly", Window: "provider-window-long", GroupLabel: "Second group",
			RemainingMicros: &remainingB, ResetAt: "2026-09-01T12:00:00Z",
		},
		{
			ProviderID: "provider-b", AccountID: "account-b", AccountLabel: "beta",
			BucketID: "monthly", Window: "monthly", GroupLabel: "Third group",
			RemainingMicros: &remainingA, ResetAt: "2026-09-25T12:00:00Z",
		},
	}
	now := time.Date(2026, 8, 25, 12, 0, 0, 0, time.UTC)
	for _, size := range [][2]int{
		{120, 36}, {96, 28}, {72, 20}, {54, 14}, {40, 12},
	} {
		current := modelAtSize(size[0], size[1])
		current.screen = screenQuota
		current.quota = quotaFact{state: quotaReady, rows: rows}
		current.quotaFlow = quotaFlowBrowse
		current.quotaNow = now
		current.focus = focusContext
		current = current.normalized()

		presentationWidth := current.contextContentWidth()
		if current.layout.Mode == layoutTooSmall {
			presentationWidth = size[0]
		}
		body := quotaPresentation(
			current.quota,
			current.quotaNow,
			presentationWidth,
			current.styles,
		)
		withAction := quotaScreenPresentation(
			current.quota,
			current.quotaNow,
			presentationWidth,
			current.styles,
			bulkRefreshActionItem(false, bulkActionSlotIdle),
		)
		if len(withAction.lines) != len(body.lines)+2 ||
			withAction.lines[0] != "Refresh All" ||
			withAction.lines[1] != "" ||
			!equalStrings(withAction.lines[2:], body.lines) {
			t.Fatalf(
				"Refresh All changed quota body at %dx%d: action=%#v body=%#v",
				size[0],
				size[1],
				withAction.lines,
				body.lines,
			)
		}
		joined := stripRenderStyles(strings.Join(body.lines, "\n"))
		for _, token := range []string{"alpha", "beta", "First", "Sec", "Third", "75%", "25%", "↻"} {
			if !strings.Contains(joined, token) {
				t.Fatalf("quota table/fallback omitted %q at %dx%d: %q", token, size[0], size[1], body.lines)
			}
		}
		if body.lines[len(body.lines)-1] == "" {
			t.Fatal("quota table retained trailing blank line")
		}

		rendered := current.View().Content
		assertRenderBounds(t, rendered, size[0], size[1])
		if current.layout.Mode == layoutTooSmall &&
			!strings.Contains(stripRenderStyles(rendered), tooSmallText) {
			t.Fatalf("too-small fallback missing at %dx%d", size[0], size[1])
		}
	}
}

func TestQuotaRefreshActionKeepsExistingScrollKeys(t *testing.T) {
	rows := make([]QuotaRow, 24)
	for index := range rows {
		remaining := int64(index)
		rows[index] = QuotaRow{
			ProviderID: "provider", AccountID: "account", AccountLabel: "user",
			BucketID: "bucket-" + string(rune('a'+index)), Window: "daily",
			GroupLabel: "Group", RemainingMicros: &remaining,
		}
	}
	current := modelAtSize(54, 14)
	current.screen = screenQuota
	current.quota = quotaFact{state: quotaReady, rows: rows}
	current.quotaFlow = quotaFlowBrowse
	current.focus = focusContext
	current = current.normalized()
	if !current.contextViewport().Scrollable {
		t.Fatal("quota fixture did not create a scrollable viewport")
	}
	current = updateModel(t, current, keyCode(tea.KeyDown))
	if current.contextOffset != 1 || current.quotaFlow != quotaFlowBrowse {
		t.Fatalf("Down no longer scrolls Quota Status: %#v", current)
	}
	current = updateModel(t, current, keyCode(tea.KeyUp))
	current = updateModel(t, current, keyCode(tea.KeyEnd))
	if current.contextOffset != current.contextViewport().MaxOffset {
		t.Fatalf("End no longer scrolls to the last quota line: %#v", current)
	}
	current = updateModel(t, current, keyCode(tea.KeyHome))
	if current.contextOffset != 0 || current.quotaFlow != quotaFlowBrowse {
		t.Fatalf("Home no longer restores the first quota line: %#v", current)
	}
}

func TestQuotaRefreshFlowsRemainBoundedAcrossLayouts(t *testing.T) {
	remaining := int64(500_000)
	for _, size := range [][2]int{
		{120, 36}, {96, 28}, {72, 20}, {54, 14}, {40, 12},
	} {
		for _, flow := range []quotaFlowState{
			quotaFlowBrowse,
			quotaFlowConfirmation,
			quotaFlowApplying,
			quotaFlowCancelling,
			quotaFlowReloading,
			quotaFlowResult,
		} {
			current := modelAtSize(size[0], size[1])
			current.screen = screenQuota
			current.quota = quotaFact{state: quotaReady, rows: []QuotaRow{{
				ProviderID: "provider", AccountID: "account", AccountLabel: "user",
				BucketID: "bucket", Window: "daily", GroupLabel: "Group",
				RemainingMicros: &remaining,
			}}}
			current.quotaFlow = flow
			current.quotaPendingResult = BulkActionResult{
				Outcome:         BulkActionUncertain,
				CleanupVerified: false,
			}
			current.quotaReloadOK = true
			current.bulkAction.locked = flow == quotaFlowBrowse ||
				flow == quotaFlowResult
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

func TestQuotaBulkActionQAndEscapeCancelJoinBeforeReload(t *testing.T) {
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
			current.header.Quota = &headerQuotaStub{}
			current.screen = screenQuota
			current.quota = quotaFact{state: quotaEmpty}
			current.quotaFlow = quotaFlowApplying
			command, ok := current.bulkAction.start(
				executor,
				BulkActionRefreshQuota,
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
			if join == nil || current.quotaFlow != quotaFlowCancelling {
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
			if reload == nil || current.quotaFlow != quotaFlowReloading ||
				current.bulkAction.state != bulkActionSlotIdle {
				t.Fatalf("joined cancel did not start durable reload: %#v", current)
			}
			singleCommandMessage[quotaMessage](t, reload)
			<-terminal
		})
	}
}

func TestQuotaBulkActionControlCJoinsThenQuits(t *testing.T) {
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
	current.screen = screenQuota
	current.quota = quotaFact{state: quotaEmpty}
	current.quotaFlow = quotaFlowApplying
	command, ok := current.bulkAction.start(
		executor,
		BulkActionRefreshQuota,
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
	if join == nil || current.quotaFlow != quotaFlowCancelling ||
		!current.bulkAction.quitAfterJoin {
		t.Fatalf("ctrl+c did not retain quota quit-after-join: %#v", current.bulkAction)
	}
	joined := join().(bulkActionMessage)
	select {
	case <-cleanup:
	default:
		t.Fatal("ctrl+c join returned before quota cleanup")
	}
	_, quit := current.Update(joined)
	if quit == nil {
		t.Fatal("joined quota ctrl+c returned no quit command")
	}
	if _, ok := quit().(tea.QuitMsg); !ok {
		t.Fatalf("joined quota ctrl+c command = %T", quit())
	}
	<-terminal
}

func TestQuotaUnverifiedCleanupLocksBothRefreshActionsWithoutFakeSuccess(t *testing.T) {
	executor := &headerBulkActionsStub{result: BulkActionResult{
		Outcome:         BulkActionRefreshed,
		CleanupVerified: false,
	}}
	reader := &headerQuotaStub{}
	current := modelAtSize(96, 28)
	current.header.Quota = reader
	current.header.BulkActions = executor
	current.screen = screenQuota
	current.quota = quotaFact{state: quotaEmpty}
	current.quotaFlow = quotaFlowBrowse
	current.focus = focusContext
	current = current.normalized()

	current = updateModel(t, current, keyCode(tea.KeyEnter))
	current = updateModel(t, current, keyCode(tea.KeyDown))
	updated, command := current.Update(keyCode(tea.KeyEnter))
	current = updated.(model)
	message := command().(bulkActionMessage)
	updated, reload := current.Update(message)
	current = updated.(model)
	current = updateModel(t, current, singleCommandMessage[quotaMessage](t, reload))
	resultText := strings.Join(current.contextPresentation().lines, "\n")
	if !current.bulkAction.locked || executor.calls != 1 ||
		!strings.Contains(resultText, "Quota refresh outcome is uncertain.") ||
		strings.Contains(resultText, "Quota refreshed.") {
		t.Fatalf("unverified cleanup presented fake success: %#v %q", current.bulkAction, resultText)
	}

	current = updateModel(t, current, keyCode(tea.KeyEnter))
	quotaLine := bulkRefreshActionItem(
		current.bulkAction.locked,
		current.bulkAction.state,
	).plainLine()
	if quotaLine != "Refresh All — A previous refresh could not be confirmed. Restart w8ro to retry." {
		t.Fatalf("Quota disabled line = %q", quotaLine)
	}
	current = current.backToRoot()
	current.screen = screenModelsList
	current.models = modelsFact{state: modelsEmpty}
	current.modelsFlow = modelsFlowBrowse
	current = current.normalized()
	modelsPresentation := current.contextPresentation()
	if got := modelsPresentation.lines[0]; got != quotaLine ||
		current.modelsRefreshSelected {
		t.Fatalf("Models did not share the quota lock: %#v selected=%t", modelsPresentation.lines, current.modelsRefreshSelected)
	}
	current = updateModel(t, current, keyCode(tea.KeyEnter))
	if executor.calls != 1 || current.modelsFlow != modelsFlowBrowse {
		t.Fatalf("shared lock invoked another executor: calls=%d flow=%d", executor.calls, current.modelsFlow)
	}
}

func TestUpdateQuotaFlowKeyContract(t *testing.T) {
	t.Run("confirmation_arrows_and_ws_clamp_and_normalize", func(t *testing.T) {
		m := modelAtSize(96, 28)
		m.screen = screenQuota
		m.quotaFlow = quotaFlowConfirmation
		m.quotaConfirmationSelection = 0
		m.selection = 99

		// Up and w at 0 clamp to Cancel (0) and normalize.
		for _, upKey := range []tea.KeyPressMsg{keyCode(tea.KeyUp), keyText("w")} {
			mZero := m
			got, cmd := mZero.updateQuotaFlowKey(upKey)
			gotModel := got.(model)
			if cmd != nil || gotModel.quotaFlow != quotaFlowConfirmation ||
				gotModel.quotaConfirmationSelection != 0 || gotModel.selection == 99 {
				t.Fatalf("%q at 0 in confirmation = sel:%d norm:%d cmd:%v",
					upKey.String(), gotModel.quotaConfirmationSelection, gotModel.selection, cmd)
			}
		}

		// Down and s move 0 -> 1, stay clamped at 1, and normalize.
		for _, downKey := range []tea.KeyPressMsg{keyCode(tea.KeyDown), keyText("s")} {
			mDown := m
			down, cmd := mDown.updateQuotaFlowKey(downKey)
			gotDown := down.(model)
			if cmd != nil || gotDown.quotaFlow != quotaFlowConfirmation ||
				gotDown.quotaConfirmationSelection != 1 || gotDown.selection == 99 {
				t.Fatalf("%q in confirmation = sel:%d norm:%d cmd:%v",
					downKey.String(), gotDown.quotaConfirmationSelection, gotDown.selection, cmd)
			}
			clamped, cmd := gotDown.updateQuotaFlowKey(downKey)
			if cmd != nil || clamped.(model).quotaConfirmationSelection != 1 {
				t.Fatalf("second %q did not stay clamped at 1: sel:%d cmd:%v",
					downKey.String(), clamped.(model).quotaConfirmationSelection, cmd)
			}
		}

		// Up and w move 1 -> 0 and normalize.
		for _, upKey := range []tea.KeyPressMsg{keyCode(tea.KeyUp), keyText("w")} {
			mOne := m
			mOne.quotaConfirmationSelection = 1
			up, cmd := mOne.updateQuotaFlowKey(upKey)
			gotUp := up.(model)
			if cmd != nil || gotUp.quotaFlow != quotaFlowConfirmation ||
				gotUp.quotaConfirmationSelection != 0 || gotUp.selection == 99 {
				t.Fatalf("%q from 1 in confirmation = sel:%d norm:%d cmd:%v",
					upKey.String(), gotUp.quotaConfirmationSelection, gotUp.selection, cmd)
			}
		}

		// Unrecognized key leaves selection and state unchanged.
		mOne := m
		mOne.quotaConfirmationSelection = 1
		ignoredX, cmd := mOne.updateQuotaFlowKey(keyText("x"))
		if cmd != nil || ignoredX.(model).quotaConfirmationSelection != 1 || ignoredX.(model).selection != 99 {
			t.Fatalf("unrecognized key mutated confirmation: %#v", ignoredX.(model))
		}
	})

	t.Run("confirmation_enter_cancel_and_escape_q", func(t *testing.T) {
		executor := &headerBulkActionsStub{}
		m := modelAtSize(96, 28)
		m.screen = screenQuota
		m.header.BulkActions = executor
		m.quotaFlow = quotaFlowConfirmation
		m.quotaConfirmationSelection = 0
		m.contextOffset = 3

		pres := m.contextPresentation()
		if pres.title != "Confirm Refresh All" || len(pres.lines) == 0 ||
			pres.lines[0] != "Refresh quota for all eligible accounts." {
			t.Fatalf("unexpected quota confirmation presentation: %#v", pres)
		}

		canceled, cmd := m.updateQuotaFlowKey(keyCode(tea.KeyEnter))
		gotCancel := canceled.(model)
		if cmd != nil || gotCancel.quotaFlow != quotaFlowBrowse ||
			gotCancel.contextOffset != 0 || executor.calls != 0 {
			t.Fatalf("Enter cancel = flow:%d offset:%d calls:%d",
				gotCancel.quotaFlow, gotCancel.contextOffset, executor.calls)
		}

		for _, exitKey := range []tea.KeyPressMsg{
			keyCode(tea.KeyEscape), keyCode(tea.KeyEsc), keyText("q"),
		} {
			mc := m
			mc.quotaConfirmationSelection = 1
			mc.contextOffset = 3
			exited, cmd := mc.updateQuotaFlowKey(exitKey)
			gotExit := exited.(model)
			if cmd != nil || gotExit.quotaFlow != quotaFlowBrowse ||
				gotExit.quotaConfirmationSelection != 0 ||
				gotExit.contextOffset != 0 || executor.calls != 0 {
				t.Fatalf("exit key %v = flow:%d sel:%d offset:%d calls:%d",
					exitKey, gotExit.quotaFlow, gotExit.quotaConfirmationSelection,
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
				m.screen = screenQuota
				m.header.BulkActions = executor
				m.quotaFlow = quotaFlowConfirmation
				m.quotaConfirmationSelection = 1
				m.bulkAction.locked = tc.locked
				m.bulkAction.state = tc.state

				next, cmd := m.updateQuotaFlowKey(keyCode(tea.KeyEnter))
				got := next.(model)
				wantResult := BulkActionResult{
					Outcome:         BulkActionUncertain,
					CleanupVerified: false,
				}
				if cmd != nil || got.quotaFlow != quotaFlowResult ||
					got.quotaPendingResult != wantResult ||
					!got.bulkAction.locked || !got.quotaReloadOK ||
					executor.calls != 0 {
					t.Fatalf("start failure = flow:%d res:%#v locked:%t reload:%t calls:%d cmd:%v",
						got.quotaFlow, got.quotaPendingResult, got.bulkAction.locked,
						got.quotaReloadOK, executor.calls, cmd)
				}
				pres := got.contextPresentation()
				if !strings.Contains(strings.Join(pres.lines, "\n"), "Quota refresh outcome is uncertain.") {
					t.Fatalf("unexpected uncertain result lines: %#v", pres.lines)
				}
			})
		}

		executor := &headerBulkActionsStub{}
		m := modelAtSize(96, 28)
		m.screen = screenQuota
		m.header.BulkActions = executor
		m.quotaFlow = quotaFlowConfirmation
		m.quotaConfirmationSelection = 1
		m.contextOffset = 2

		next, cmd := m.updateQuotaFlowKey(keyCode(tea.KeyEnter))
		got := next.(model)
		if cmd == nil || got.quotaFlow != quotaFlowApplying ||
			got.contextOffset != 0 || got.bulkAction.state != bulkActionSlotRunning ||
			got.bulkAction.kind != BulkActionRefreshQuota {
			t.Fatalf("start success = flow:%d offset:%d slot:%#v",
				got.quotaFlow, got.contextOffset, got.bulkAction)
		}
		if got.contextPresentation().lines[0] != "Refreshing quota…" {
			t.Fatalf("unexpected applying line: %#v", got.contextPresentation())
		}
		msg, ok := cmd().(bulkActionMessage)
		if !ok || msg.kind != BulkActionRefreshQuota || executor.calls != 1 ||
			executor.lastKind != BulkActionRefreshQuota {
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
			m.screen = screenQuota
			m.quotaFlow = quotaFlowApplying
			m.contextOffset = 2
			runCmd, ok := m.bulkAction.start(executor, BulkActionRefreshQuota, time.Second)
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
				kept, cmd := mUnnorm.updateQuotaFlowKey(ignored)
				if cmd != nil || kept.(model).quotaFlow != quotaFlowApplying ||
					kept.(model).selection != 99 || kept.(model).bulkAction.state != bulkActionSlotRunning {
					t.Fatalf("applying did not ignore %v", ignored)
				}
			}

			cancelled, joinCmd := m.updateQuotaFlowKey(cancelKey)
			got := cancelled.(model)
			if joinCmd == nil || got.quotaFlow != quotaFlowCancelling ||
				got.contextOffset != 0 || got.bulkAction.state != bulkActionSlotCancelling ||
				got.bulkAction.quitAfterJoin {
				t.Fatalf("applying cancel %v = flow:%d slot:%#v", cancelKey, got.quotaFlow, got.bulkAction)
			}
			_ = joinCmd().(bulkActionMessage)
			<-cleanup
			<-done
		}
	})

	t.Run("cancelling_reloading_and_browse_ignore_all_keys", func(t *testing.T) {
		for _, flow := range []quotaFlowState{
			quotaFlowCancelling, quotaFlowReloading, quotaFlowBrowse,
		} {
			for _, msg := range []tea.KeyPressMsg{
				keyCode(tea.KeyEnter), keyCode(tea.KeyEscape), keyCode(tea.KeyEsc),
				keyText("q"), keyCode(tea.KeyUp), keyCode(tea.KeyDown), keyText("x"),
			} {
				m := modelAtSize(96, 28)
				m.screen = screenQuota
				m.quotaFlow = flow
				m.selection = 99
				next, cmd := m.updateQuotaFlowKey(msg)
				got := next.(model)
				if cmd != nil || got.quotaFlow != flow || got.selection != 99 {
					t.Fatalf("flow=%d key=%v mutated state: flow=%d sel=%d cmd=%v",
						flow, msg, got.quotaFlow, got.selection, cmd)
				}
			}
		}
	})

	t.Run("result_dismiss_keys_and_ignored_keys", func(t *testing.T) {
		for _, dismissKey := range []tea.KeyPressMsg{
			keyCode(tea.KeyEnter), keyCode(tea.KeyEscape), keyCode(tea.KeyEsc), keyText("q"),
		} {
			m := modelAtSize(96, 28)
			m.screen = screenQuota
			m.quotaFlow = quotaFlowResult
			m.quotaConfirmationSelection = 1
			m.quotaPendingResult = BulkActionResult{Outcome: BulkActionRefreshed, CleanupVerified: true}
			m.quotaReloadOK = true
			m.contextOffset = 2

			next, cmd := m.updateQuotaFlowKey(dismissKey)
			got := next.(model)
			if cmd != nil || got.quotaFlow != quotaFlowBrowse ||
				got.quotaConfirmationSelection != 0 ||
				got.quotaPendingResult != (BulkActionResult{}) ||
				got.quotaReloadOK || got.contextOffset != 0 {
				t.Fatalf("result dismiss %v = %#v", dismissKey, got)
			}
		}

		for _, ignored := range []tea.KeyPressMsg{
			keyCode(tea.KeyUp), keyCode(tea.KeyDown), keyText("w"), keyText("s"), keyText("x"),
		} {
			mStay := modelAtSize(96, 28)
			mStay.screen = screenQuota
			mStay.quotaFlow = quotaFlowResult
			mStay.quotaPendingResult = BulkActionResult{Outcome: BulkActionRefreshed, CleanupVerified: true}
			mStay.quotaReloadOK = true
			mStay.selection = 99
			next, cmd := mStay.updateQuotaFlowKey(ignored)
			got := next.(model)
			if cmd != nil || got.quotaFlow != quotaFlowResult ||
				!got.quotaReloadOK || got.selection != 99 {
				t.Fatalf("result did not ignore %v", ignored)
			}
		}
	})
}

func TestQuotaFlowKeyHintsContract(t *testing.T) {
	wantConfirm := []keyHint{
		{key: "↑/↓", action: "Choose", helpKeys: []string{"↑", "↓"}, helpAction: "Choose cancel or confirm"},
		{key: "Enter", action: "Select", helpAction: "Select the highlighted choice"},
		{key: "Esc", action: "Cancel", helpAction: "Cancel and return to Quota Status"},
		{key: "q", action: "Back", helpAction: "Cancel and return to Quota Status", footerMustShow: true},
	}
	wantApplying := []keyHint{
		{key: "Esc/q", action: "Cancel", helpKeys: []string{"Esc", "q"}, helpAction: "Cancel and join the refresh"},
		{key: "ctrl+c", action: "Interrupt", helpAction: "Cancel, join, and exit", footerMustShow: true},
	}
	wantResult := []keyHint{
		{key: "Enter", action: "Back", helpAction: "Return to Quota Status"},
		{key: "Esc/q", action: "Back", helpKeys: []string{"Esc", "q"}, helpAction: "Return to Quota Status", footerMustShow: true},
	}
	wantDefault := []keyHint{{
		key: "ctrl+c", action: "Interrupt", helpAction: "Cancel, join, and exit", footerMustShow: true,
	}}

	for _, tc := range []struct {
		name string
		flow quotaFlowState
		want []keyHint
	}{
		{"confirmation", quotaFlowConfirmation, wantConfirm},
		{"applying", quotaFlowApplying, wantApplying},
		{"result", quotaFlowResult, wantResult},
		{"default_browse", quotaFlowBrowse, wantDefault},
		{"default_cancelling", quotaFlowCancelling, wantDefault},
		{"default_reloading", quotaFlowReloading, wantDefault},
		{"default_unknown", quotaFlowState(99), wantDefault},
	} {
		for _, helpVisible := range []bool{false, true} {
			suffix := "false"
			if helpVisible {
				suffix = "true"
			}
			t.Run(tc.name+"/help="+suffix, func(t *testing.T) {
				m := modelAtSize(96, 28)
				m.screen = screenQuota
				m.quotaFlow = tc.flow
				m.helpVisible = helpVisible
				got := m.quotaFlowKeyHints()
				if !reflect.DeepEqual(got, tc.want) {
					t.Fatalf("flow=%d help=%t hints = %#v, want %#v", tc.flow, helpVisible, got, tc.want)
				}
			})
		}
	}
}

func TestQuotaRefreshAllDisabledInUnboundBuildAcrossStatesAndWidths(t *testing.T) {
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

	for _, state := range []struct {
		name string
		fact quotaFact
	}{
		{name: "empty", fact: quotaFact{state: quotaEmpty}},
		{name: "unavailable", fact: quotaFact{state: quotaUnavailable}},
		{name: "ready", fact: quotaFact{state: quotaReady, rows: []QuotaRow{{
			ProviderID:   "provider",
			AccountID:    "account-1",
			AccountLabel: "user",
			BucketID:     "bucket-1",
			Freshness:    "fresh",
			CapturedAt:   "2026-08-25T11:30:00Z",
		}}}},
	} {
		t.Run(state.name, func(t *testing.T) {
			current := modelAtSize(96, 28)
			current.header.BulkActions = stub
			current.screen = screenQuota
			current.quota = state.fact
			current.quotaNow = time.Date(2026, 8, 25, 11, 30, 0, 0, time.UTC)
			current = current.normalized()

			presentation := current.contextPresentation()
			if len(presentation.lines) == 0 || presentation.lines[0] != "Refresh All — Unavailable in this build." {
				t.Fatalf("unbound Quota line 0 = %#v", presentation.lines)
			}
			if presentation.selectedLine != nil {
				t.Fatalf("unbound Quota selected disabled Refresh All: %v", *presentation.selectedLine)
			}
			for _, hint := range current.quotaBrowseKeyHints(nil) {
				if hint.action == "Review" {
					t.Fatalf("unbound Quota showed Enter Review hint: %#v", hint)
				}
			}
			current = updateModel(t, current, keyCode(tea.KeyEnter))
			if current.quotaFlow != quotaFlowBrowse || executor.calls != 0 {
				t.Fatalf("Enter on unbound Quota opened confirmation: flow=%d calls=%d", current.quotaFlow, executor.calls)
			}
			for _, size := range [][2]int{{48, 14}, {54, 14}, {80, 24}, {120, 36}} {
				sized := updateModel(t, current, tea.WindowSizeMsg{Width: size[0], Height: size[1]})
				rendered := renderShell(sized)
				plain := stripRenderStyles(rendered)
				if !strings.Contains(plain, "Refresh All") {
					t.Fatalf("unbound Quota at %dx%d missing Refresh All: %q", size[0], size[1], plain)
				}
				if size[0] >= 80 && !strings.Contains(plain, "Unavailable in this build.") {
					t.Fatalf("unbound Quota at %dx%d missing build-unavailable reason: %q", size[0], size[1], plain)
				}
				for _, line := range strings.Split(rendered, "\n") {
					if lipgloss.Width(line) > size[0] {
						t.Fatalf("unbound Quota overflow at %dx%d: %q", size[0], size[1], line)
					}
				}
			}
		})
	}

	t.Run("locked_precedence_and_defensive_result", func(t *testing.T) {
		current := modelAtSize(96, 28)
		current.header.BulkActions = stub
		current.screen = screenQuota
		current.quota = quotaFact{state: quotaEmpty}
		current.bulkAction.locked = true
		current = current.normalized()
		if got := current.contextPresentation().lines[0]; got != "Refresh All — A previous refresh could not be confirmed. Restart w8ro to retry." {
			t.Fatalf("Quota locked precedence line = %q", got)
		}

		got := quotaRefreshResultPresentation(
			BulkActionResult{Outcome: BulkActionBuildUnavailable, CleanupVerified: true},
			true,
			false,
		)
		if len(got.lines) != 1 || got.lines[0] != "This build cannot refresh quota. Install an official release." {
			t.Fatalf("Quota BuildUnavailable result = %#v", got.lines)
		}
	})
}
