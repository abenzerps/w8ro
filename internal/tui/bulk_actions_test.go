package tui

import (
	"context"
	"strings"
	"testing"
	"time"
)

type bulkActionExecutorFunc func(
	context.Context,
	BulkActionKind,
) BulkActionResult

func (execute bulkActionExecutorFunc) ExecuteBulkAction(
	ctx context.Context,
	kind BulkActionKind,
) BulkActionResult {
	return execute(ctx, kind)
}

func successfulBulkActionResult() BulkActionResult {
	return BulkActionResult{
		Outcome:         BulkActionRefreshed,
		CleanupVerified: true,
	}
}

func TestBulkActionSlotRejectsDuplicateStartsAndStaleMessages(t *testing.T) {
	calls := 0
	executor := bulkActionExecutorFunc(func(
		context.Context,
		BulkActionKind,
	) BulkActionResult {
		calls++
		return successfulBulkActionResult()
	})
	slot := newBulkActionSlot()
	first, started := slot.start(executor, BulkActionRefreshModels, time.Second)
	if !started || first == nil {
		t.Fatal("first bulk action did not start")
	}
	if duplicate, duplicateStarted := slot.start(
		executor,
		BulkActionRefreshModels,
		time.Second,
	); duplicateStarted || duplicate != nil || calls != 0 {
		t.Fatalf(
			"duplicate start = %t/%v calls=%d",
			duplicateStarted,
			duplicate,
			calls,
		)
	}
	firstMessage := first().(bulkActionMessage)
	result, _, accepted := slot.finish(firstMessage)
	if !accepted || result != successfulBulkActionResult() || calls != 1 ||
		slot.state != bulkActionSlotIdle {
		t.Fatalf("first finish = %#v/%t slot=%#v calls=%d", result, accepted, slot, calls)
	}

	second, started := slot.start(executor, BulkActionRefreshModels, time.Second)
	if !started || second == nil || slot.requestID == firstMessage.requestID {
		t.Fatalf("second start did not allocate a fresh request: %#v", slot)
	}
	if _, _, accepted := slot.finish(firstMessage); accepted ||
		slot.state != bulkActionSlotRunning {
		t.Fatalf("stale first completion changed second action: %#v", slot)
	}
	secondMessage := second().(bulkActionMessage)
	if _, _, accepted := slot.finish(secondMessage); !accepted || calls != 2 {
		t.Fatalf("second completion = accepted=%t calls=%d", accepted, calls)
	}
	if _, _, accepted := slot.finish(secondMessage); accepted {
		t.Fatal("duplicate terminal message was accepted")
	}
}

func TestBulkActionSlotMutuallyExcludesModelsAndQuotaInBothDirections(t *testing.T) {
	calls := make([]BulkActionKind, 0, 2)
	executor := bulkActionExecutorFunc(func(
		_ context.Context,
		kind BulkActionKind,
	) BulkActionResult {
		calls = append(calls, kind)
		return successfulBulkActionResult()
	})
	slot := newBulkActionSlot()

	modelsCommand, started := slot.start(
		executor,
		BulkActionRefreshModels,
		time.Second,
	)
	if !started || modelsCommand == nil {
		t.Fatal("Models bulk action did not acquire the shared slot")
	}
	if quotaCommand, quotaStarted := slot.start(
		executor,
		BulkActionRefreshQuota,
		time.Second,
	); quotaStarted || quotaCommand != nil {
		t.Fatal("Quota bulk action started while Models owned the shared slot")
	}
	modelsMessage := modelsCommand().(bulkActionMessage)
	if _, _, accepted := slot.finish(modelsMessage); !accepted {
		t.Fatal("Models completion was not accepted")
	}

	quotaCommand, started := slot.start(
		executor,
		BulkActionRefreshQuota,
		time.Second,
	)
	if !started || quotaCommand == nil {
		t.Fatal("Quota bulk action did not acquire the released shared slot")
	}
	if modelsAgain, modelsStarted := slot.start(
		executor,
		BulkActionRefreshModels,
		time.Second,
	); modelsStarted || modelsAgain != nil {
		t.Fatal("Models bulk action started while Quota owned the shared slot")
	}
	if _, _, accepted := slot.finish(modelsMessage); accepted ||
		slot.state != bulkActionSlotRunning || slot.kind != BulkActionRefreshQuota {
		t.Fatalf("stale Models completion changed Quota ownership: %#v", slot)
	}
	quotaMessage := quotaCommand().(bulkActionMessage)
	if _, _, accepted := slot.finish(quotaMessage); !accepted {
		t.Fatal("Quota completion was not accepted")
	}
	if len(calls) != 2 || calls[0] != BulkActionRefreshModels ||
		calls[1] != BulkActionRefreshQuota {
		t.Fatalf("executor calls = %#v", calls)
	}
}

func TestBulkActionBusyAndLockedPresentationIsSharedAcrossScreens(t *testing.T) {
	current := modelAtSize(96, 28)
	current.screen = screenQuota
	current.quota = quotaFact{state: quotaEmpty}
	current.quotaFlow = quotaFlowBrowse
	current.bulkAction.state = bulkActionSlotRunning
	current.bulkAction.kind = BulkActionRefreshModels
	current = current.normalized()
	quotaPresentation := current.contextPresentation()
	if got := quotaPresentation.lines[0]; got != "Refresh All — Another refresh is running." ||
		quotaPresentation.selectedLine != nil {
		t.Fatalf("Quota busy presentation = %#v", quotaPresentation)
	}
	current = updateModel(t, current, keyCode('\r'))
	if current.quotaFlow != quotaFlowBrowse {
		t.Fatal("busy Quota action opened confirmation")
	}

	current.screen = screenModelsList
	current.models = modelsFact{state: modelsEmpty}
	current.modelsFlow = modelsFlowBrowse
	current.bulkAction.kind = BulkActionRefreshQuota
	current = current.normalized()
	modelsPresentation := current.contextPresentation()
	if got := modelsPresentation.lines[0]; got != "Refresh All — Another refresh is running." ||
		modelsPresentation.selectedLine != nil {
		t.Fatalf("Models busy presentation = %#v", modelsPresentation)
	}

	current.bulkAction.state = bulkActionSlotIdle
	current.bulkAction.kind = 0
	current.bulkAction.locked = true
	current.screen = screenQuota
	current.quota = quotaFact{state: quotaEmpty}
	current = current.normalized()
	quotaPresentation = current.contextPresentation()
	if got := quotaPresentation.lines[0]; got != "Refresh All — A previous refresh could not be confirmed. Restart w8ro to retry." {
		t.Fatalf("shared locked presentation = %q", got)
	}
}

func TestBulkActionCancelJoinsBeforeSlotCleanupAndReuse(t *testing.T) {
	started := make(chan struct{})
	cleanupComplete := make(chan struct{})
	executor := bulkActionExecutorFunc(func(
		ctx context.Context,
		_ BulkActionKind,
	) BulkActionResult {
		close(started)
		<-ctx.Done()
		close(cleanupComplete)
		return BulkActionResult{
			Outcome:         BulkActionUnavailable,
			CleanupVerified: true,
		}
	})
	slot := newBulkActionSlot()
	command, startedAction := slot.start(
		executor,
		BulkActionRefreshModels,
		time.Second,
	)
	if !startedAction {
		t.Fatal("bulk action did not start")
	}
	commandResult := make(chan bulkActionMessage, 1)
	go func() {
		commandResult <- command().(bulkActionMessage)
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("executor did not start")
	}
	join := slot.cancelAndJoin(false)
	if join == nil || slot.state != bulkActionSlotCancelling {
		t.Fatalf("cancel did not retain joining ownership: %#v", slot)
	}
	joined := join().(bulkActionMessage)
	select {
	case <-cleanupComplete:
	default:
		t.Fatal("join returned before executor cleanup completed")
	}
	if _, _, accepted := slot.finish(joined); !accepted ||
		slot.state != bulkActionSlotIdle || slot.cancel != nil || slot.done != nil {
		t.Fatalf("joined completion did not clean slot: %#v", slot)
	}
	next, ok := slot.start(
		bulkActionExecutorFunc(func(
			context.Context,
			BulkActionKind,
		) BulkActionResult {
			return successfulBulkActionResult()
		}),
		BulkActionRefreshModels,
		time.Second,
	)
	if !ok || next == nil {
		t.Fatal("verified join did not make the slot reusable")
	}
	if _, _, accepted := slot.finish(next().(bulkActionMessage)); !accepted {
		t.Fatal("reused slot did not accept its terminal message")
	}
	<-commandResult
}

func TestBulkActionUnverifiedJoinLocksSessionAndLateCompletionCannotUnlock(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	executor := bulkActionExecutorFunc(func(
		ctx context.Context,
		_ BulkActionKind,
	) BulkActionResult {
		close(started)
		<-ctx.Done()
		<-release
		return successfulBulkActionResult()
	})
	slot := newBulkActionSlot()
	command, ok := slot.start(executor, BulkActionRefreshModels, time.Second)
	if !ok {
		t.Fatal("bulk action did not start")
	}
	terminal := make(chan bulkActionMessage, 1)
	go func() {
		terminal <- command().(bulkActionMessage)
	}()
	<-started
	requestID := slot.requestID
	kind := slot.kind
	if join := slot.cancelAndJoin(false); join == nil {
		t.Fatal("cancel returned no join")
	}
	timeoutMessage := joinBulkAction(
		requestID,
		kind,
		slot.done,
		time.Millisecond,
	)().(bulkActionJoinTimeoutMessage)
	result, _, accepted := slot.joinTimedOut(timeoutMessage)
	if !accepted || result.Outcome != BulkActionUncertain ||
		result.CleanupVerified || !slot.locked ||
		slot.state != bulkActionSlotCleanupUnverified {
		t.Fatalf("unverified join did not lock fail-closed: %#v/%#v", result, slot)
	}
	action := bulkRefreshActionItem(slot.locked, slot.state)
	if action.enabled || !strings.Contains(action.plainLine(),
		"Refresh All — A previous refresh could not be confirmed. Restart w8ro to retry.") {
		t.Fatalf("locked action presentation = %#v/%q", action, action.plainLine())
	}
	if next, startedAgain := slot.start(
		executor,
		BulkActionRefreshModels,
		time.Second,
	); startedAgain || next != nil {
		t.Fatal("unverified cleanup allowed a duplicate action")
	}
	close(release)
	late := <-terminal
	lateResult, _, accepted := slot.finish(late)
	if !accepted || lateResult.Outcome != BulkActionUncertain ||
		lateResult.CleanupVerified || !slot.locked ||
		slot.state != bulkActionSlotIdle {
		t.Fatalf("late completion changed fail-closed lock: %#v/%#v", lateResult, slot)
	}
}

func TestBulkActionUncertainOrUnverifiedCleanupNeverPresentsSuccess(t *testing.T) {
	for _, test := range []struct {
		name   string
		result BulkActionResult
	}{
		{
			name: "outcome uncertain",
			result: BulkActionResult{
				Outcome:         BulkActionUncertain,
				CleanupVerified: true,
			},
		},
		{
			name: "cleanup unverified after refreshed",
			result: BulkActionResult{
				Outcome:         BulkActionRefreshed,
				CleanupVerified: false,
			},
		},
		{
			name: "cleanup unverified after partial",
			result: BulkActionResult{
				Outcome:         BulkActionPartial,
				CleanupVerified: false,
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			slot := newBulkActionSlot()
			command, ok := slot.start(
				bulkActionExecutorFunc(func(
					context.Context,
					BulkActionKind,
				) BulkActionResult {
					return test.result
				}),
				BulkActionRefreshModels,
				time.Second,
			)
			if !ok {
				t.Fatal("bulk action did not start")
			}
			message := command().(bulkActionMessage)
			result, _, accepted := slot.finish(message)
			if !accepted || result.Outcome != BulkActionUncertain ||
				!slot.locked {
				t.Fatalf("fail-closed result = %#v slot=%#v", result, slot)
			}
			presentation := strings.Join(
				modelsRefreshResultPresentation(result, true, slot.locked).lines,
				"\n",
			)
			if strings.Contains(presentation, "Models refreshed.") ||
				strings.Contains(presentation, "Some model catalogs were refreshed") ||
				!strings.Contains(presentation, "outcome is uncertain") {
				t.Fatalf("unverified lifecycle presented success: %q", presentation)
			}
		})
	}
}

func TestBulkActionRuntimeExitJoinIsBounded(t *testing.T) {
	runtime := &bulkActionRuntime{}
	never := newBulkActionCompletion()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runtime.own(1, cancel, never)
	started := time.Now()
	if runtime.cancelAndJoin(time.Millisecond) {
		t.Fatal("non-completing action reported a verified exit join")
	}
	if time.Since(started) > time.Second || ctx.Err() == nil {
		t.Fatalf("bounded exit join duration=%s cancelled=%v", time.Since(started), ctx.Err())
	}
	repeated := time.Now()
	if runtime.cancelAndJoin(time.Second) {
		t.Fatal("unverified exit join became verified without completion")
	}
	if time.Since(repeated) > 100*time.Millisecond {
		t.Fatalf("repeated exit join waited again: %s", time.Since(repeated))
	}
}

func TestBulkActionBroadcastCompletionAvoidsSpuriousTimeoutUnderConcurrentJoin(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	executor := bulkActionExecutorFunc(func(
		ctx context.Context,
		_ BulkActionKind,
	) BulkActionResult {
		close(started)
		<-ctx.Done()
		<-release
		return BulkActionResult{
			Outcome:         BulkActionUnavailable,
			CleanupVerified: true,
		}
	})
	slot := newBulkActionSlot()
	actionCmd, ok := slot.start(executor, BulkActionRefreshModels, 5*time.Second)
	if !ok {
		t.Fatal("bulk action did not start")
	}
	actionResult := make(chan bulkActionMessage, 1)
	go func() {
		actionResult <- actionCmd().(bulkActionMessage)
	}()
	<-started

	// First cancel (Esc) starts the single join command without quit.
	joinCmd := slot.cancelAndJoin(false)
	if joinCmd == nil || slot.state != bulkActionSlotCancelling || slot.quitAfterJoin {
		t.Fatalf("first cancelAndJoin state=%d quit=%t cmd=%v", slot.state, slot.quitAfterJoin, joinCmd != nil)
	}
	// Second cancel (ctrl+c) while already cancelling updates quitAfterJoin
	// without spawning a duplicate join command.
	if duplicate := slot.cancelAndJoin(true); duplicate != nil || !slot.quitAfterJoin {
		t.Fatalf("second cancelAndJoin duplicate=%v quit=%t, want nil/true", duplicate != nil, slot.quitAfterJoin)
	}

	// Race joinBulkAction against program exit runtime.cancelAndJoin (SIGTERM).
	escJoined := make(chan any, 1)
	sigtermJoined := make(chan bool, 1)
	go func() {
		escJoined <- joinCmd()
	}()
	go func() {
		sigtermJoined <- slot.runtime.cancelAndJoin(2 * time.Second)
	}()
	time.Sleep(10 * time.Millisecond)
	close(release)

	msg := <-escJoined
	bulkMsg, ok := msg.(bulkActionMessage)
	if !ok {
		t.Fatalf("concurrent join produced %T instead of bulkActionMessage", msg)
	}
	if !<-sigtermJoined {
		t.Fatal("concurrent runtime exit join did not observe verified broadcast completion")
	}
	result, quit, accepted := slot.finish(bulkMsg)
	if !accepted || !quit || !result.CleanupVerified {
		t.Fatalf("finish after concurrent join = result=%+v quit=%t accepted=%t", result, quit, accepted)
	}
	<-actionResult
}

func TestBulkActionRuntimeReleasePreservesUnverifiedFlag(t *testing.T) {
	runtime := &bulkActionRuntime{}
	completion := newBulkActionCompletion()
	_, cancel := context.WithCancel(context.Background())
	defer cancel()
	runtime.own(7, cancel, completion)
	runtime.markJoinUnverified(7)
	runtime.release(7)
	if !runtime.isJoinUnverified() {
		t.Fatal("release cleared previously unverified bulk join state")
	}
	if runtime.cancelAndJoin(time.Millisecond) {
		t.Fatal("cancelAndJoin reported verified after unverified join")
	}
	close(completion.done)
}

func TestBulkActionFinishUnverifiedCleanupMarksRuntimeUnverified(t *testing.T) {
	slot := newBulkActionSlot()
	actionCmd, ok := slot.start(
		bulkActionExecutorFunc(func(context.Context, BulkActionKind) BulkActionResult {
			return BulkActionResult{
				Outcome:         BulkActionUnavailable,
				CleanupVerified: false,
			}
		}),
		BulkActionRefreshModels,
		time.Second,
	)
	if !ok {
		t.Fatal("bulk action did not start")
	}
	slot.quitAfterJoin = true
	msg := actionCmd().(bulkActionMessage)
	result, quit, accepted := slot.finish(msg)
	if !accepted || !quit || result.CleanupVerified || !slot.locked {
		t.Fatalf("finish unverified = result=%+v quit=%t accepted=%t locked=%t", result, quit, accepted, slot.locked)
	}
	if !slot.runtime.isJoinUnverified() {
		t.Fatal("slot.finish with CleanupVerified=false did not mark bulkActionRuntime joinUnverified")
	}
}

func TestBulkActionBuildUnavailableResultIsValidAndDoesNotLockSlot(t *testing.T) {
	slot := newBulkActionSlot()
	actionCmd, ok := slot.start(
		bulkActionExecutorFunc(func(context.Context, BulkActionKind) BulkActionResult {
			return BulkActionResult{
				Outcome:         BulkActionBuildUnavailable,
				CleanupVerified: true,
			}
		}),
		BulkActionRefreshModels,
		time.Second,
	)
	if !ok {
		t.Fatal("bulk action did not start")
	}
	msg := actionCmd().(bulkActionMessage)
	result, quit, accepted := slot.finish(msg)
	if !accepted || quit || result.Outcome != BulkActionBuildUnavailable || !result.CleanupVerified || slot.locked {
		t.Fatalf("finish BuildUnavailable = result=%+v quit=%t accepted=%t locked=%t", result, quit, accepted, slot.locked)
	}
	if slot.runtime.isJoinUnverified() {
		t.Fatal("verified BuildUnavailable marked runtime joinUnverified")
	}
	if got := bulkRefreshActionItemWithAvailability(true, bulkActionSlotRunning, true).reason; got != "A previous refresh could not be confirmed. Restart w8ro to retry." {
		t.Fatalf("locked precedence reason = %q", got)
	}
	if got := bulkRefreshActionItemWithAvailability(false, bulkActionSlotRunning, true).reason; got != "Another refresh is running." {
		t.Fatalf("running precedence reason = %q", got)
	}
	if got := bulkRefreshActionItemWithAvailability(false, bulkActionSlotIdle, true); got.enabled || got.reason != "Unavailable in this build." {
		t.Fatalf("build unavailable item = %+v", got)
	}
}
