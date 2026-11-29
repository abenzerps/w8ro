package tui

import (
	"bytes"
	"context"
	"image/color"
	"reflect"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"
	uv "github.com/charmbracelet/ultraviolet"
)

func TestAPIKeysListEnterLeavesStateAndViewUnchanged(t *testing.T) {
	current := modelAtSize(80, 24)
	current.screen = screenAPIKeys
	current.apiKeys = apiKeysFact{state: apiKeysReady, rows: []APIKeyRow{
		{KeyID: "sentinel-key", Name: "Sentinel", CreatedAt: "2026-01-01T00:00:00Z"},
	}}
	current = updateModel(t, current, tea.WindowSizeMsg{Width: 80, Height: 24})
	before := current.View().Content
	updated, command := current.Update(keyCode(tea.KeyEnter))
	after := updated.(model)
	// Enter currently has no list action.
	if command != nil || after.screen != current.screen || after.apiKeyFlow != apiKeyFlowList ||
		after.apiKeySelection != current.apiKeySelection || after.apiKeysRequest != current.apiKeysRequest ||
		!reflect.DeepEqual(after.apiKeys, current.apiKeys) || after.View().Content != before {
		t.Fatal("Enter changed the API Keys list or scheduled work")
	}
}

func TestHelpEnterDoesNotOpenUnderlyingRootSelection(t *testing.T) {
	current := modelAtSize(80, 24)
	current.selection = 2 // Models: a read command, without an authorization flow.
	current = updateModel(t, current, keyText("?"))
	if !current.helpVisible {
		t.Fatal("help did not open")
	}
	updated, command := current.Update(keyCode(tea.KeyEnter))
	after := updated.(model)
	// Modal help blocks Enter without closing help or opening the underlying selection.
	if command != nil || after.screen != screenRoot ||
		after.models.state != modelsNotLoaded || !after.helpVisible || after.selection != 2 {
		t.Fatal("Enter leaked through modal help to open the underlying screen")
	}
}

func TestPasteDispatchPrioritizesSetupThenAPIKeyInput(t *testing.T) {
	for _, test := range []struct {
		name       string
		screen     screenID
		setup      setupFlowState
		keyFlow    apiKeyFlowState
		wantSetup  string
		wantAPIKey string
	}{
		{"setup before API key input", screenAPIKeys, setupFlowInput, apiKeyFlowCreateInput, "setup-sentinel-paste", "key-"},
		{"setup on root", screenRoot, setupFlowInput, apiKeyFlowList, "setup-sentinel-paste", "key-"},
		{"API key input", screenAPIKeys, setupFlowNone, apiKeyFlowCreateInput, "setup-", "key-sentinel-paste"},
		{"API key list ignores paste", screenAPIKeys, setupFlowNone, apiKeyFlowList, "setup-", "key-"},
		{"other screen ignores API key input", screenRoot, setupFlowNone, apiKeyFlowCreateInput, "setup-", "key-"},
	} {
		t.Run(test.name, func(t *testing.T) {
			current := modelAtSize(80, 24)
			current.screen = test.screen
			current.setupFlow = test.setup
			current.setupInput = []byte("setup-")
			current.setupInputMaximum = 128
			current.apiKeyFlow = test.keyFlow
			current.apiKeyInputName = "key-"
			before := current.View().Content
			updated, command := current.Update(tea.PasteMsg{Content: "sentinel-paste"})
			after := updated.(model)
			if command != nil || string(after.setupInput) != test.wantSetup ||
				after.apiKeyInputName != test.wantAPIKey || after.screen != test.screen ||
				after.setupFlow != test.setup || after.apiKeyFlow != test.keyFlow {
				t.Fatal("paste reached the wrong input or changed navigation")
			}
			if test.wantSetup == "setup-" && test.wantAPIKey == "key-" &&
				after.View().Content != before {
				t.Fatal("ignored paste changed the view")
			}
		})
	}
}

func TestSetupControlCPrecedesGlobalInterrupt(t *testing.T) {
	session := &setupSessionStub{}
	current := modelAtSize(80, 24)
	current.setupFlow = setupFlowInput
	current.setupSession = session
	current.setupInput = []byte("sentinel-input")
	input := current.setupInput
	updated, command := current.Update(tea.KeyPressMsg(tea.Key{Code: 'c', Mod: tea.ModCtrl}))
	after := updated.(model)
	if command == nil || session.cancelCalls != 1 || session.joinCalls != 0 ||
		after.setupFlow != setupFlowJoining || !after.setupInterruptAfterJoin ||
		after.setupPendingOutcome != AccountSetupCancelled || after.setupInput != nil ||
		!bytes.Equal(input, make([]byte, len(input))) {
		t.Fatal("Ctrl-C bypassed setup cancellation, input clearing or join")
	}
	// Only this finite join command is executed; no event loop or tick runner.
	joined, ok := command().(setupJoinedMessage)
	if !ok || !joined.completed || session.joinCalls != 1 {
		t.Fatal("setup Ctrl-C did not return its join command")
	}
	updated, command = after.Update(joined)
	if command == nil || updated.(model).setupSession != nil {
		t.Fatal("completed setup join did not finish the interrupt")
	}
	if _, ok := command().(tea.QuitMsg); !ok {
		t.Fatal("setup Ctrl-C did not quit after joining")
	}
}

func TestRefreshFlowsConsumeHelpAndNavigationBeforeGlobalKeys(t *testing.T) {
	for _, screen := range []screenID{screenQuota, screenModelsList} {
		for _, key := range []struct {
			name string
			msg  tea.KeyPressMsg
		}{
			{"help", keyText("?")},
			{"menu navigation", keyText("s")},
			{"unhandled key", keyText("r")},
			{"focus", keyCode(tea.KeyTab)},
			{"confirmation selection", keyCode(tea.KeyDown)},
			{"back letter", keyText("q")},
			{"escape", keyCode(tea.KeyEscape)},
		} {
			t.Run(screenNameForPrecedence(screen)+"/"+key.name, func(t *testing.T) {
				current := modelAtSize(80, 24)
				current.screen = screen
				current.quotaFlow = quotaFlowConfirmation
				current.modelsFlow = modelsFlowConfirmation
				current = updateModel(t, current, tea.WindowSizeMsg{Width: 80, Height: 24})
				beforeSelection := current.selection
				updated, command := current.Update(key.msg)
				after := updated.(model)
				if command != nil || after.screen != screen || after.helpVisible ||
					after.selection != beforeSelection || after.focus != focusContext {
					t.Fatal("refresh confirmation leaked a key to help or navigation")
				}
				wantConfirmation := 0
				if key.name == "confirmation selection" || key.name == "menu navigation" {
					wantConfirmation = 1
				}
				back := key.name == "back letter" || key.name == "escape"
				if screen == screenQuota {
					wantFlow := quotaFlowConfirmation
					if back {
						wantFlow = quotaFlowBrowse
					}
					if after.quotaFlow != wantFlow || after.quotaConfirmationSelection != wantConfirmation {
						t.Fatal("quota confirmation did not consume the key")
					}
				} else {
					wantFlow := modelsFlowConfirmation
					if back {
						wantFlow = modelsFlowBrowse
					}
					if after.modelsFlow != wantFlow || after.modelsConfirmationSelection != wantConfirmation {
						t.Fatal("models confirmation did not consume the key")
					}
				}
			})
		}
	}
}

func screenNameForPrecedence(screen screenID) string {
	if screen == screenQuota {
		return "quota"
	}
	return "models"
}

func TestAPIKeysCompletionReleasesQueryAwayFromScreen(t *testing.T) {
	for _, draining := range []bool{false, true} {
		t.Run(map[bool]string{false: "active", true: "draining"}[draining], func(t *testing.T) {
			current := modelAtSize(80, 24)
			current.screen = screenSystemList
			current.apiKeysRequest = 7
			current.apiKeys = apiKeysFact{state: apiKeysReady, rows: []APIKeyRow{
				{KeyID: "sentinel-existing", Name: "Existing", CreatedAt: "2026-01-01T00:00:00Z"},
			}}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan struct{})
			current.apiKeysRuntime.own(7, cancel, done)
			if draining {
				current.apiKeysRuntime.cancelActive()
			}
			if !current.apiKeysRuntime.isBusy() {
				t.Fatal("query fixture did not own a slot")
			}
			before := current.View().Content
			updated, command := current.Update(apiKeysMessage{requestID: 7, ok: true})
			after := updated.(model)
			if command != nil || after.apiKeysRuntime.isBusy() ||
				after.screen != screenSystemList || !reflect.DeepEqual(after.apiKeys, current.apiKeys) ||
				after.View().Content != before {
				t.Fatal("off-screen completion did not release ownership without applying rows")
			}
			if !draining && ctx.Err() != nil {
				t.Fatal("completed query was cancelled instead of released")
			}
			close(done)
		})
	}
}

func TestLateSetupStartCancelsSessionOutsideStartingFlow(t *testing.T) {
	for _, flow := range []setupFlowState{
		setupFlowNone, setupFlowProvider, setupFlowKind, setupFlowPresentation,
		setupFlowInput, setupFlowJoining, setupFlowResult,
	} {
		t.Run(string(rune('0'+flow)), func(t *testing.T) {
			session := &setupSessionStub{}
			current := modelAtSize(80, 24)
			current.setupFlow = flow
			before := current.View().Content
			updated, command := current.Update(setupStartedMessage{session: session})
			after := updated.(model)
			if command == nil || session.cancelCalls != 1 || session.joinCalls != 0 ||
				after.setupSession != nil || after.setupFlow != flow || after.View().Content != before {
				t.Fatal("late setup start was retained or did not schedule bounded join")
			}
			if msg := command(); msg != nil || session.joinCalls != 1 {
				t.Fatalf("late setup join command = %T joinCalls=%d, want nil/1", msg, session.joinCalls)
			}
			after.setupRuntime.mu.Lock()
			drainingCount := len(after.setupRuntime.draining)
			after.setupRuntime.mu.Unlock()
			if drainingCount != 0 {
				t.Fatalf("late setup session remained in draining list: %d", drainingCount)
			}
		})
	}
}

func TestBulkCompletionReleasesSlotAwayFromOwningScreen(t *testing.T) {
	for _, kind := range []BulkActionKind{BulkActionRefreshModels, BulkActionRefreshQuota} {
		t.Run(map[BulkActionKind]string{BulkActionRefreshModels: "models", BulkActionRefreshQuota: "quota"}[kind], func(t *testing.T) {
			current := modelAtSize(80, 24)
			current.screen = screenSystemList
			_, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := newBulkActionCompletion()
			current.bulkAction.state = bulkActionSlotRunning
			current.bulkAction.requestID = 9
			current.bulkAction.kind = kind
			current.bulkAction.cancel = cancel
			current.bulkAction.done = done
			current.bulkAction.runtime.own(9, cancel, done)
			current = updateModel(t, current, tea.WindowSizeMsg{Width: 80, Height: 24})
			before := current.View().Content
			updated, command := current.Update(bulkActionMessage{
				requestID: 9, kind: kind, result: successfulBulkActionResult(),
			})
			after := updated.(model)
			if after.screen != screenSystemList ||
				after.bulkAction.state != bulkActionSlotIdle || after.bulkAction.locked ||
				after.bulkAction.requestID != 0 || after.bulkAction.kind != 0 ||
				after.bulkAction.cancel != nil || after.bulkAction.done != nil ||
				after.View().Content != before {
				t.Fatal("off-screen bulk completion retained ownership or changed the screen")
			}
			message, ok := singleCommandMessage[tea.Msg](t, command).(availabilityFactMessage)
			if !ok || message.request != after.availabilityRequest {
				t.Fatalf("off-screen completion scheduled an unexpected command: %T", message)
			}
			runtime := after.bulkAction.runtime
			runtime.mutex.Lock()
			released := runtime.requestID == 0 && runtime.cancel == nil && runtime.done == nil
			runtime.mutex.Unlock()
			if !released {
				t.Fatal("off-screen bulk completion retained runtime ownership")
			}
			close(done.done)
		})
	}
}

type precedenceSetupSessionStub struct{}

func (*precedenceSetupSessionStub) NextAccountSetupEvent(context.Context) AccountSetupEvent {
	return AccountSetupEvent{Kind: AccountSetupFinished}
}

func (*precedenceSetupSessionStub) SubmitAccountSetupInput([]byte) {}

func (*precedenceSetupSessionStub) CancelAccountSetup() {}

func (*precedenceSetupSessionStub) JoinAccountSetup(context.Context) AccountSetupOutcome {
	return AccountSetupCancelled
}

type precedenceCreatedResult struct{}

func (*precedenceCreatedResult) KeyID() string                      { return "k-1" }
func (*precedenceCreatedResult) Name() string                       { return "key" }
func (*precedenceCreatedResult) CreatedAt() string                  { return "2026-01-01" }
func (*precedenceCreatedResult) UseRawKey(func([]byte) error) error { return nil }
func (*precedenceCreatedResult) Dispose()                           {}

func selectMenuLabel(t *testing.T, current model, label string) model {
	t.Helper()
	for index, item := range mainMenuItems() {
		if item == label {
			current.selection = index
			return current
		}
	}
	t.Fatalf("root menu item %q not found", label)
	return current
}

func testValidPlatformRow(presence PlatformPresence, endpoint PlatformEndpointStatus) PlatformRow {
	return PlatformRow{
		PlatformID:  "codex",
		DisplayName: "Codex",
		Inspection:  PlatformInspectionReady,
		Presence:    presence,
		Endpoint:    endpoint,
	}
}

func testValidAccountRow() AccountRow {
	return AccountRow{
		AccountID:      "acc-1",
		DisplayLabel:   "Primary",
		ProviderID:     "openai",
		Kind:           "oauth",
		Enabled:        true,
		Authentication: "ready",
		Setup:          "ready",
	}
}

func testValidQuotaRow() QuotaRow {
	remaining := int64(500_000)
	return QuotaRow{
		ProviderID:      "openai",
		AccountID:       "acc-1",
		AccountLabel:    "Primary",
		BucketID:        "bucket-1",
		BucketLabel:     "Daily",
		RemainingMicros: &remaining,
		Freshness:       "fresh",
		CapturedAt:      "2026-01-02T11:30:00Z",
	}
}

func testValidModelRow() ModelRow {
	return ModelRow{
		ProviderID:               "openai",
		HostModelID:              "gpt-5",
		ProviderModelID:          "gpt-5",
		UpstreamExecutionModelID: "gpt-5",
		FamilyID:                 "gpt",
		DisplayName:              "GPT-5",
		Capabilities:             []string{"chat"},
		Freshness:                "fresh",
	}
}

func TestUpdateKeyFirstMatchPrecedenceAndConflicts(t *testing.T) {
	t.Run("setup_flow_outranks_ctrl_c_flows_help_and_too_small", func(t *testing.T) {
		current := modelAtSize(20, 8)
		current.setupFlow = setupFlowInput
		current.setupInputMaximum = 128
		current.screen = screenAPIKeys
		current.apiKeyFlow = apiKeyFlowCreateInput
		updated := updateModel(t, current, keyText("a"))
		if !bytes.Equal(updated.setupInput, []byte("a")) {
			t.Fatalf("expected setupInput to receive rune, got %q", string(updated.setupInput))
		}
		if updated.apiKeyInputName != "" {
			t.Fatalf("expected setup flow to outrank apiKeyInputName, got %q", updated.apiKeyInputName)
		}

		current.helpVisible = true
		afterHelpQ := updateModel(t, current, keyText("q"))
		if afterHelpQ.helpVisible || afterHelpQ.apiKeyInputName != "" {
			t.Fatalf("expected setup flow help handler to close help without hitting apiKeyInputName: help=%v name=%q", afterHelpQ.helpVisible, afterHelpQ.apiKeyInputName)
		}

		current.setupSession = &precedenceSetupSessionStub{}
		updatedModel, cmd := current.updateKey(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
		afterCtrlC := updatedModel.(model)
		if !afterCtrlC.setupInterruptAfterJoin || cmd == nil {
			t.Fatalf("expected setup flow ctrl+c interrupt join, got %+v cmd=%v", afterCtrlC.setupInterruptAfterJoin, cmd != nil)
		}
	})

	t.Run("ctrl_c_outranks_api_key_input_when_not_in_setup", func(t *testing.T) {
		current := modelAtSize(96, 28)
		current.screen = screenAPIKeys
		current.apiKeyFlow = apiKeyFlowCreateInput
		_, cmd := current.updateKey(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
		if cmd == nil {
			t.Fatal("expected ctrl+c to invoke updateInterruptKey and quit")
		}
	})

	t.Run("api_key_flow_and_models_search_and_flows_outrank_too_small_and_help", func(t *testing.T) {
		apiModel := modelAtSize(20, 8)
		apiModel.screen = screenAPIKeys
		apiModel.apiKeyFlow = apiKeyFlowCreateInput
		apiModel.helpVisible = true
		afterQ := updateModel(t, apiModel, keyText("q"))
		if afterQ.apiKeyInputName != "q" || !afterQ.helpVisible {
			t.Fatalf("expected api key flow to outrank tooSmall/help on q: %+v", afterQ.apiKeyInputName)
		}

		searchModel := modelAtSize(20, 8)
		searchModel.screen = screenModelsList
		searchModel.modelsSearch = true
		searchModel.modelsFlow = modelsFlowConfirmation
		searchModel.helpVisible = true
		afterSearchQ := updateModel(t, searchModel, keyText("q"))
		if afterSearchQ.modelsQuery != "q" || !afterSearchQ.helpVisible {
			t.Fatalf("expected modelsSearch to outrank modelsFlow/tooSmall/help on q: query=%q", afterSearchQ.modelsQuery)
		}

		quotaModel := modelAtSize(20, 8)
		quotaModel.screen = screenQuota
		quotaModel.quotaFlow = quotaFlowConfirmation
		quotaModel.quotaConfirmationSelection = 0
		quotaModel.helpVisible = true
		afterQuotaDown := updateModel(t, quotaModel, keyCode(tea.KeyDown))
		if afterQuotaDown.quotaConfirmationSelection != 1 || !afterQuotaDown.helpVisible {
			t.Fatalf("expected quotaFlow to outrank tooSmall/help: sel=%d", afterQuotaDown.quotaConfirmationSelection)
		}

		modelsFlowModel := modelAtSize(20, 8)
		modelsFlowModel.screen = screenModelsList
		modelsFlowModel.modelsFlow = modelsFlowConfirmation
		modelsFlowModel.modelsConfirmationSelection = 0
		modelsFlowModel.helpVisible = true
		afterModelsDown := updateModel(t, modelsFlowModel, keyCode(tea.KeyDown))
		if afterModelsDown.modelsConfirmationSelection != 1 || !afterModelsDown.helpVisible {
			t.Fatalf("expected modelsFlow to outrank tooSmall/help: sel=%d", afterModelsDown.modelsConfirmationSelection)
		}
	})

	t.Run("models_search_slash_respects_ready_and_help_guard", func(t *testing.T) {
		ready := modelAtSize(96, 28)
		ready.screen = screenModelsList
		ready.models = modelsFact{state: modelsReady, rows: []ModelRow{testValidModelRow()}}
		started := updateModel(t, ready, keyText("/"))
		if !started.modelsSearch {
			t.Fatal("expected / to start models search when ready and help hidden")
		}

		ready.helpVisible = true
		withHelp := updateModel(t, ready, keyText("/"))
		if withHelp.modelsSearch {
			t.Fatal("expected helpVisible to prevent / from starting models search")
		}
	})

	t.Run("service_applying_and_platform_command_active_swallow_keys", func(t *testing.T) {
		serviceModel := modelAtSize(20, 8)
		serviceModel.screen = screenService
		serviceModel.serviceFlow = serviceFlowApplying
		for _, msg := range []tea.KeyPressMsg{keyText("q"), keyCode(tea.KeyEscape), keyText("?"), keyCode(tea.KeyEnter)} {
			after, cmd := serviceModel.updateKey(msg)
			if cmd != nil || after.(model).screen != screenService || after.(model).serviceFlow != serviceFlowApplying {
				t.Fatalf("expected serviceFlowApplying to swallow %v cleanly", msg)
			}
		}

		platformModel := modelAtSize(20, 8)
		platformModel.screen = screenPlatformDetail
		platformModel.platformFlow = platformFlowApplying
		for _, msg := range []tea.KeyPressMsg{keyText("q"), keyCode(tea.KeyEscape), keyText("?"), keyCode(tea.KeyEnter)} {
			after, cmd := platformModel.updateKey(msg)
			if cmd != nil || after.(model).screen != screenPlatformDetail || after.(model).platformFlow != platformFlowApplying {
				t.Fatalf("expected active platform command to swallow %v cleanly", msg)
			}
		}
	})

	t.Run("too_small_outranks_help_quit_escape_and_enter", func(t *testing.T) {
		tooSmallRoot := modelAtSize(20, 8)
		tooSmallRoot = selectMenuLabel(t, tooSmallRoot, "Models")
		tooSmallRoot.helpVisible = true
		afterEsc := updateModel(t, tooSmallRoot, keyCode(tea.KeyEscape))
		if !afterEsc.helpVisible || afterEsc.screen != screenRoot {
			t.Fatalf("expected tooSmall root to ignore Esc before closeHelp: help=%v screen=%v", afterEsc.helpVisible, afterEsc.screen)
		}
		afterEnter := updateModel(t, tooSmallRoot, keyCode(tea.KeyEnter))
		if afterEnter.screen != screenRoot {
			t.Fatalf("expected tooSmall to intercept Enter before opening screen: %v", afterEnter.screen)
		}

		tooSmallSub := modelAtSize(20, 8)
		tooSmallSub.screen = screenAPIKeys
		tooSmallSub.helpVisible = true
		afterSubQ := updateModel(t, tooSmallSub, keyText("q"))
		if afterSubQ.screen != screenRoot {
			t.Fatalf("expected tooSmall sub-screen q to navigate back to root, got screen=%v", afterSubQ.screen)
		}

		normalSub := modelAtSize(96, 28)
		normalSub.screen = screenAPIKeys
		normalSub.helpVisible = true
		afterNormalQ := updateModel(t, normalSub, keyText("q"))
		if afterNormalQ.screen != screenAPIKeys || afterNormalQ.helpVisible {
			t.Fatalf("expected normal sub-screen with helpVisible to close help in place: screen=%v help=%v", afterNormalQ.screen, afterNormalQ.helpVisible)
		}
	})

	t.Run("help_close_and_account_flow_escape_quit_guards", func(t *testing.T) {
		accHelp := modelAtSize(96, 28)
		accHelp.screen = screenAccountDetail
		accHelp.accountFlow = accountFlowConfirmation
		accHelp.helpVisible = true
		closed := updateModel(t, accHelp, keyText("q"))
		if closed.helpVisible || closed.accountFlow != accountFlowConfirmation || closed.screen != screenAccountDetail {
			t.Fatalf("expected helpVisible q to close help before accountFlowQuit: %+v", closed)
		}

		accApplying := modelAtSize(96, 28)
		accApplying.screen = screenAccountDetail
		accApplying.accountFlow = accountFlowApplying
		afterEsc, cmd := accApplying.updateKey(keyCode(tea.KeyEscape))
		if cmd != nil || afterEsc.(model).screen != screenAccountDetail || afterEsc.(model).accountFlow != accountFlowApplying {
			t.Fatal("expected accountFlowApplying to swallow Esc")
		}

		accConfirm := modelAtSize(96, 28)
		accConfirm.screen = screenAccountDetail
		accConfirm.accountFlow = accountFlowConfirmation
		afterQ := updateModel(t, accConfirm, keyText("q"))
		if afterQ.screen != screenAccountDetail || afterQ.accountFlow != accountFlowResult || afterQ.accountResult != accountResultCancelled {
			t.Fatalf("expected accountFlowConfirmation q to route to updateAccountFlowQuitKey, got flow=%v result=%v", afterQ.accountFlow, afterQ.accountResult)
		}

		subEsc := modelAtSize(96, 28)
		subEsc.screen = screenSystemList
		afterSubEsc := updateModel(t, subEsc, keyCode(tea.KeyEscape))
		if afterSubEsc.screen != screenRoot {
			t.Fatalf("expected Escape on screenSystemList to return to root, got %v", afterSubEsc.screen)
		}

		afterHelpToggle := updateModel(t, modelAtSize(96, 28), keyText("?"))
		if !afterHelpToggle.helpVisible {
			t.Fatal("expected ? to open contextual help")
		}
	})

	t.Run("refresh_keys_respect_help_visible_guard", func(t *testing.T) {
		apiModel := newModel(testHeaderDependencies())
		apiModel = updateModel(t, apiModel, tea.WindowSizeMsg{Width: 96, Height: 28})
		apiModel.screen = screenAPIKeys
		apiModel.helpVisible = true
		beforeReq := apiModel.apiKeysRequest
		blockedModel, blockedCmd := apiModel.updateKey(keyText("r"))
		if blockedCmd != nil || blockedModel.(model).apiKeysRequest != beforeReq {
			t.Fatalf("expected helpVisible to block r refresh on screenAPIKeys: req=%d->%d cmd=%v", beforeReq, blockedModel.(model).apiKeysRequest, blockedCmd != nil)
		}
		apiModel.helpVisible = false
		refreshedModel, refreshCmd := apiModel.updateKey(keyText("r"))
		if refreshCmd == nil || refreshedModel.(model).apiKeysRequest != beforeReq+1 || refreshedModel.(model).apiKeys.state != apiKeysLoading {
			t.Fatalf("expected r without helpVisible to trigger API keys reload: req=%d state=%v cmd=%v", refreshedModel.(model).apiKeysRequest, refreshedModel.(model).apiKeys.state, refreshCmd != nil)
		}

		accModel := newModel(testHeaderDependencies())
		accModel = updateModel(t, accModel, tea.WindowSizeMsg{Width: 96, Height: 28})
		accModel.screen = screenAccountsList
		accModel.helpVisible = true
		_, accBlocked := accModel.updateKey(keyText("r"))
		if accBlocked != nil {
			t.Fatal("expected helpVisible to block r refresh on screenAccountsList")
		}
		accModel.helpVisible = false
		accAfter, accCmd := accModel.updateKey(keyText("r"))
		if accCmd == nil || accAfter.(model).accounts.state != accountsLoading {
			t.Fatal("expected r without helpVisible to trigger accounts reload")
		}
	})

	t.Run("screen_dispatch_precedence_guards_and_context_scroll_fallback", func(t *testing.T) {
		rootModel := modelAtSize(50, 28)
		rootModel.helpVisible = true
		rootModel.focus = focusRail
		afterTab := updateModel(t, rootModel, keyCode(tea.KeyTab))
		if !afterTab.helpVisible || afterTab.focus != focusRail {
			t.Fatalf("expected Tab on narrow help root (mode=%v) to remain a no-op under modal help, got focus=%v help=%v", afterTab.layout.Mode, afterTab.focus, afterTab.helpVisible)
		}
		rootFocusModel := modelAtSize(96, 28)
		rootFocusModel.focus = focusRail
		afterDownRoot := updateModel(t, rootFocusModel, keyCode(tea.KeyDown))
		if afterDownRoot.selection == 0 {
			t.Fatal("expected Down on root focusRail to advance selection")
		}

		modelsBrowse := modelAtSize(96, 28)
		modelsBrowse.screen = screenModelsList
		modelsBrowse.helpVisible = true
		modelsBrowse.models = modelsFact{
			state: modelsReady,
			rows:  []ModelRow{testValidModelRow(), testValidModelRow()},
		}
		afterModelsDownHelp := updateModel(t, modelsBrowse, keyCode(tea.KeyDown))
		if afterModelsDownHelp.modelSelection != 0 || !afterModelsDownHelp.helpVisible {
			t.Fatalf("expected modal help to block models browse Down, got sel=%d help=%v", afterModelsDownHelp.modelSelection, afterModelsDownHelp.helpVisible)
		}
		modelsBrowse.helpVisible = false
		afterModelsDown := updateModel(t, modelsBrowse, keyCode(tea.KeyDown))
		if afterModelsDown.modelSelection != 1 {
			t.Fatalf("expected models browse key to run when help is closed, got %d", afterModelsDown.modelSelection)
		}

		sysList := modelAtSize(96, 28)
		sysList.screen = screenSystemList
		sysList.focus = focusContext
		afterSysDown := updateModel(t, sysList, keyCode(tea.KeyDown))
		if afterSysDown.systemSelection != 1 || afterSysDown.contextOffset != 0 {
			t.Fatalf("expected screenSystemList Down to move systemSelection before context scroll: sel=%d offset=%d", afterSysDown.systemSelection, afterSysDown.contextOffset)
		}

		continueModel := modelAtSize(96, 28)
		continueModel.screen = screenSystemDetail
		continueModel.systemSelection = int(systemContinueSetup)
		continueModel.setupReadiness = setupReadinessFact{state: systemReady}
		afterContinueDown := updateModel(t, continueModel, keyCode(tea.KeyDown))
		if afterContinueDown.continueSetupSelection != 1 {
			t.Fatalf("expected Continue Setup Down to move continueSetupSelection, got %d", afterContinueDown.continueSetupSelection)
		}

		// Modal help suppresses both c/d actions and Down selection movement on API keys.
		apiKeysModel := modelAtSize(96, 28)
		apiKeysModel.screen = screenAPIKeys
		apiKeysModel.apiKeys = apiKeysFact{
			state: apiKeysReady,
			rows:  []APIKeyRow{{KeyID: "k1", Name: "first"}, {KeyID: "k2", Name: "second"}},
		}
		apiKeysModel.helpVisible = true
		blockedCreate := updateModel(t, apiKeysModel, keyText("c"))
		if blockedCreate.apiKeyFlow != apiKeyFlowList || !blockedCreate.helpVisible {
			t.Fatal("expected modal help to block API keys create on c")
		}
		blockedSelection := updateModel(t, apiKeysModel, keyCode(tea.KeyDown))
		if blockedSelection.apiKeySelection != 0 || !blockedSelection.helpVisible {
			t.Fatalf("expected modal help to block API keys selection Down, got %d", blockedSelection.apiKeySelection)
		}
		apiKeysModel.helpVisible = false
		movedSelection := updateModel(t, apiKeysModel, keyCode(tea.KeyDown))
		if movedSelection.apiKeySelection != 1 {
			t.Fatalf("expected API keys selection Down to run when help is closed, got %d", movedSelection.apiKeySelection)
		}
		openedCreate := updateModel(t, apiKeysModel, keyText("c"))
		if openedCreate.apiKeyFlow != apiKeyFlowCreateInput {
			t.Fatalf("expected c with help hidden to open apiKeyFlowCreateInput, got %v", openedCreate.apiKeyFlow)
		}

		platList := modelAtSize(96, 28)
		platList.screen = screenPlatforms
		platList.platforms = platformsFact{
			state: platformsReady,
			rows: []PlatformRow{
				testValidPlatformRow(PlatformPresenceAbsent, PlatformEndpointAbsent),
				testValidPlatformRow(PlatformPresencePresent, PlatformEndpointVisible),
			},
		}
		afterPlatDown := updateModel(t, platList, keyCode(tea.KeyDown))
		if afterPlatDown.platformSelection != 1 {
			t.Fatalf("expected Down on ready screenPlatforms to move selection, got %d", afterPlatDown.platformSelection)
		}

		platDetail := modelAtSize(96, 28)
		platDetail.screen = screenPlatformDetail
		platDetail.platforms = platformsFact{
			state: platformsReady,
			rows:  []PlatformRow{testValidPlatformRow(PlatformPresenceAbsent, PlatformEndpointAbsent)},
		}
		platDetail.platformFlow = platformFlowConfirmation
		afterPlatConfirm := updateModel(t, platDetail, keyCode(tea.KeyDown))
		if afterPlatConfirm.platformConfirmationSelection != 1 {
			t.Fatalf("expected updatePlatformDetailKey handled branch to update confirmation selection, got %d", afterPlatConfirm.platformConfirmationSelection)
		}

		accList := modelAtSize(96, 28)
		accList.screen = screenAccountsList
		accList.accounts = accountsFact{
			state: accountsReady,
			rows:  []AccountRow{testValidAccountRow(), testValidAccountRow()},
		}
		afterAccDown := updateModel(t, accList, keyCode(tea.KeyDown))
		if afterAccDown.accountSelection != 1 {
			t.Fatalf("expected Down on ready screenAccountsList to move selection, got %d", afterAccDown.accountSelection)
		}

		accDetail := modelAtSize(96, 28)
		accDetail.screen = screenAccountDetail
		accDetail.accounts = accountsFact{
			state: accountsReady,
			rows:  []AccountRow{testValidAccountRow()},
		}
		accDetail.accountFlow = accountFlowConfirmation
		afterAccConfirm := updateModel(t, accDetail, keyCode(tea.KeyDown))
		if afterAccConfirm.accountConfirmationSelection != 1 {
			t.Fatalf("expected updateAccountDetailKey handled branch to update confirmation selection, got %d", afterAccConfirm.accountConfirmationSelection)
		}

		serviceModel := modelAtSize(96, 28)
		serviceModel.screen = screenService
		serviceModel.service = serviceFact{state: factReady, status: ServiceStatusRunning}
		serviceModel.serviceFlow = serviceFlowConfirmation
		afterSvcConfirm := updateModel(t, serviceModel, keyCode(tea.KeyDown))
		if afterSvcConfirm.serviceConfirmationSelection != 1 {
			t.Fatalf("expected updateServiceKey handled branch to update confirmation selection, got %d", afterSvcConfirm.serviceConfirmationSelection)
		}

		// Unhandled screen/state falls through to updateContextScrollKey.
		scrollFallback := modelAtSize(48, 14)
		scrollFallback.screen = screenSystemDetail
		scrollFallback.systemSelection = int(systemDiagnostics)
		checks := make([]DiagnosticsCheck, 15)
		for i := range checks {
			checks[i] = DiagnosticsCheck{Message: "check", Status: "ok"}
		}
		scrollFallback.diagnostics = diagnosticsFact{
			state: systemReady,
			report: DiagnosticsReport{
				Status: "ok",
				Groups: []DiagnosticsGroup{{ID: "g1", Label: "Group", Checks: checks}},
			},
		}
		scrollFallback.focus = focusContext
		afterScroll := updateModel(t, scrollFallback, keyCode(tea.KeyDown))
		if afterScroll.contextOffset != 1 {
			t.Fatalf("expected non-ContinueSetup system detail Down to fall through to updateContextScrollKey, got contextOffset=%d", afterScroll.contextOffset)
		}

		// Unhandled subflow returns handled=false cleanly without consuming action/confirm selection keys.
		platPlanFallback := modelAtSize(96, 28)
		platPlanFallback.screen = screenPlatformDetail
		platPlanFallback.platforms = platformsFact{
			state: platformsReady,
			rows:  []PlatformRow{testValidPlatformRow(PlatformPresenceAbsent, PlatformEndpointAbsent)},
		}
		platPlanFallback.platformFlow = platformFlowPlan
		afterPlatFallback, platCmd := platPlanFallback.updateKey(keyCode(tea.KeyDown))
		if platCmd != nil || afterPlatFallback.(model).platformFlow != platformFlowPlan ||
			afterPlatFallback.(model).platformActionSelection != 0 || afterPlatFallback.(model).platformConfirmationSelection != 0 {
			t.Fatalf("expected platformFlowPlan handled=false not to mutate platform selections")
		}

		accDetailFallback := modelAtSize(96, 28)
		accDetailFallback.screen = screenAccountDetail
		accDetailFallback.accounts = accountsFact{
			state: accountsReady,
			rows:  []AccountRow{testValidAccountRow()},
		}
		accDetailFallback.accountFlow = accountFlowResult
		accDetailFallback.accountResult = accountResultSuccess
		afterAccFallback, accCmd := accDetailFallback.updateKey(keyCode(tea.KeyDown))
		if accCmd != nil || afterAccFallback.(model).accountActionSelection != 0 || afterAccFallback.(model).accountConfirmationSelection != 0 {
			t.Fatal("expected accountFlowResult handled=false not to mutate account detail selections")
		}
	})
}

func TestUpdateEnterKeyPrecedenceAndFallback(t *testing.T) {
	t.Run("root_enter_opens_targets_and_is_blocked_while_help_visible", func(t *testing.T) {
		exitModel := selectMenuLabel(t, modelAtSize(96, 28), "Exit")
		exitModel.helpVisible = true
		blockedExit, blockedExitCmd := exitModel.Update(keyCode(tea.KeyEnter))
		if blockedExitCmd != nil || !blockedExit.(model).helpVisible || blockedExit.(model).screen != screenRoot {
			t.Fatalf("expected modal help to block Exit Enter: help=%v cmd=%v", blockedExit.(model).helpVisible, blockedExitCmd != nil)
		}
		exitModel.helpVisible = false
		afterExit, exitCmd := exitModel.updateEnterKey(keyCode(tea.KeyEnter))
		if exitCmd == nil || afterExit.(model).helpVisible {
			t.Fatalf("expected Exit Enter to quit when help is closed: help=%v cmd=%v", afterExit.(model).helpVisible, exitCmd != nil)
		}

		addModel := selectMenuLabel(t, modelAtSize(96, 28), "Add Account")
		addModel.helpVisible = true
		blockedAdd, blockedAddCmd := addModel.Update(keyCode(tea.KeyEnter))
		if blockedAddCmd != nil || blockedAdd.(model).setupFlow != setupFlowNone || !blockedAdd.(model).helpVisible {
			t.Fatalf("expected modal help to block Add Account Enter: setupFlow=%v help=%v", blockedAdd.(model).setupFlow, blockedAdd.(model).helpVisible)
		}
		addModel.helpVisible = false
		afterAdd := updateModel(t, addModel, keyCode(tea.KeyEnter))
		if afterAdd.setupFlow != setupFlowProvider || afterAdd.helpVisible {
			t.Fatalf("expected Add Account Enter to open setup when help is closed: setupFlow=%v help=%v", afterAdd.setupFlow, afterAdd.helpVisible)
		}

		otherTargets := []struct {
			label  string
			screen screenID
		}{
			{label: "Quota Status", screen: screenQuota},
			{label: "Models", screen: screenModelsList},
			{label: "Platforms", screen: screenPlatforms},
			{label: "Service", screen: screenService},
			{label: "API Keys", screen: screenAPIKeys},
			{label: "System", screen: screenSystemList},
			{label: "Manage Accounts", screen: screenAccountsList},
		}
		for _, target := range otherTargets {
			t.Run(target.label, func(t *testing.T) {
				current := newModel(testHeaderDependencies())
				current = updateModel(t, current, tea.WindowSizeMsg{Width: 96, Height: 28})
				current = selectMenuLabel(t, current, target.label)
				current.helpVisible = true
				blocked, blockedCmd := current.Update(keyCode(tea.KeyEnter))
				if blockedCmd != nil || !blocked.(model).helpVisible || blocked.(model).screen != screenRoot {
					t.Fatalf("%s Enter leaked through modal help: screen=%v help=%v", target.label, blocked.(model).screen, blocked.(model).helpVisible)
				}
				current.helpVisible = false
				after, _ := current.updateEnterKey(keyCode(tea.KeyEnter))
				got := after.(model)
				if got.helpVisible || got.screen != target.screen {
					t.Fatalf("%s Enter expected screen=%v help=false, got screen=%v help=%v", target.label, target.screen, got.screen, got.helpVisible)
				}
			})
		}
	})

	t.Run("subscreen_enter_branches_and_unmatched_fallback", func(t *testing.T) {
		quotaReady := modelAtSize(96, 28)
		quotaReady.screen = screenQuota
		quotaReady.helpVisible = true
		quotaReady.quotaFlow = quotaFlowBrowse
		quotaReady.quota = quotaFact{state: quotaReadyState(), rows: []QuotaRow{testValidQuotaRow()}}
		blockedQuota, blockedQuotaCmd := quotaReady.Update(keyCode(tea.KeyEnter))
		if blockedQuotaCmd != nil || !blockedQuota.(model).helpVisible || blockedQuota.(model).quotaFlow != quotaFlowBrowse {
			t.Fatalf("expected modal help to block quota browse Enter, got flow=%v help=%v", blockedQuota.(model).quotaFlow, blockedQuota.(model).helpVisible)
		}
		quotaReady.helpVisible = false
		afterQuota := updateModel(t, quotaReady, keyCode(tea.KeyEnter))
		if afterQuota.helpVisible || afterQuota.quotaFlow != quotaFlowConfirmation {
			t.Fatalf("expected ready quota browse Enter to open confirmation, got flow=%v help=%v", afterQuota.quotaFlow, afterQuota.helpVisible)
		}

		quotaLoadingModel := modelAtSize(96, 28)
		quotaLoadingModel.screen = screenQuota
		quotaLoadingModel.quota = quotaFact{state: quotaLoading}
		afterQuotaLoading, cmd := quotaLoadingModel.updateEnterKey(keyCode(tea.KeyEnter))
		if cmd != nil || afterQuotaLoading.(model).helpVisible || afterQuotaLoading.(model).quotaFlow != quotaFlowBrowse {
			t.Fatal("expected quotaLoading Enter to return fallback nil")
		}

		modelsReadyModel := modelAtSize(96, 28)
		modelsReadyModel.screen = screenModelsList
		modelsReadyModel.modelsFlow = modelsFlowBrowse
		modelsReadyModel.models = modelsFact{state: modelsReady, rows: []ModelRow{testValidModelRow()}}
		afterModels := updateModel(t, modelsReadyModel, keyCode(tea.KeyEnter))
		if afterModels.screen != screenModelDetail {
			t.Fatalf("expected models Enter to open screenModelDetail, got %v", afterModels.screen)
		}

		platList := modelAtSize(96, 28)
		platList.screen = screenPlatforms
		platList.platforms = platformsFact{
			state: platformsReady,
			rows:  []PlatformRow{testValidPlatformRow(PlatformPresenceAbsent, PlatformEndpointAbsent)},
		}
		afterPlatList := updateModel(t, platList, keyCode(tea.KeyEnter))
		if afterPlatList.screen != screenPlatformDetail {
			t.Fatalf("expected platforms Enter to open screenPlatformDetail, got %v", afterPlatList.screen)
		}

		platDetail := modelAtSize(96, 28)
		platDetail.screen = screenPlatformDetail
		platDetail.platforms = platList.platforms
		platDetail.platformFlow = platformFlowResult
		afterPlatDetail := updateModel(t, platDetail, keyCode(tea.KeyEnter))
		if afterPlatDetail.platformFlow != platformFlowDetail {
			t.Fatalf("expected platformFlowResult Enter to return to platformFlowDetail, got %v", afterPlatDetail.platformFlow)
		}

		svcModel := modelAtSize(96, 28)
		svcModel.screen = screenService
		svcModel.serviceFlow = serviceFlowResult
		afterSvc := updateModel(t, svcModel, keyCode(tea.KeyEnter))
		if afterSvc.serviceFlow != serviceFlowDetail {
			t.Fatalf("expected serviceFlowResult Enter to return to serviceFlowDetail, got %v", afterSvc.serviceFlow)
		}

		accList := modelAtSize(96, 28)
		accList.screen = screenAccountsList
		accList.accounts = accountsFact{state: accountsReady, rows: []AccountRow{testValidAccountRow()}}
		afterAccList := updateModel(t, accList, keyCode(tea.KeyEnter))
		if afterAccList.screen != screenAccountDetail {
			t.Fatalf("expected accounts list Enter to open screenAccountDetail, got %v", afterAccList.screen)
		}

		accDetail := modelAtSize(96, 28)
		accDetail.screen = screenAccountDetail
		accDetail.accounts = accList.accounts
		accDetail.accountFlow = accountFlowResult
		accDetail.accountResult = accountResultSuccess
		afterAccDetail := updateModel(t, accDetail, keyCode(tea.KeyEnter))
		if afterAccDetail.accountFlow != accountFlowDetail {
			t.Fatalf("expected accountFlowResult Enter to return to accountFlowDetail, got %v", afterAccDetail.accountFlow)
		}

		sysList := modelAtSize(96, 28)
		sysList.screen = screenSystemList
		afterSysList := updateModel(t, sysList, keyCode(tea.KeyEnter))
		if afterSysList.screen != screenSystemDetail {
			t.Fatalf("expected system list Enter to open screenSystemDetail, got %v", afterSysList.screen)
		}

		contSetup := modelAtSize(96, 28)
		contSetup.screen = screenSystemDetail
		contSetup.systemSelection = int(systemContinueSetup)
		contSetup.setupReadiness = setupReadinessFact{state: systemReady}
		afterContinue := updateModel(t, contSetup, keyCode(tea.KeyEnter))
		if afterContinue.setupFlow != setupFlowProvider {
			t.Fatalf("expected Continue Setup Enter to start setupFlowProvider, got %v", afterContinue.setupFlow)
		}

		contComplete := contSetup
		contComplete.setupReadiness = setupReadinessFact{
			state:     systemReady,
			readiness: SetupReadiness{AccountReady: true, PlatformReady: true, ServiceReady: true},
		}
		afterNoStep, noStepCmd := contComplete.updateEnterKey(keyCode(tea.KeyEnter))
		if noStepCmd != nil || afterNoStep.(model).setupFlow != setupFlowNone {
			t.Fatal("expected Continue Setup with zero remaining steps to fall through")
		}
	})
}

func TestUpdateMessageRoutingAndClipboardSourceIsolation(t *testing.T) {
	t.Run("every_message_case_routes_to_intended_handler", func(t *testing.T) {
		now := time.Unix(1_700_000_000, 0).UTC()

		pasteModel := modelAtSize(96, 28)
		pasteModel.screen = screenAPIKeys
		pasteModel.apiKeyFlow = apiKeyFlowCreateInput
		afterPaste := updateModel(t, pasteModel, tea.PasteMsg{Content: "alpha"})
		if afterPaste.apiKeyInputName != "alpha" {
			t.Fatalf("PasteMsg expected alpha, got %q", afterPaste.apiKeyInputName)
		}

		afterResize := updateModel(t, modelAtSize(96, 28), tea.WindowSizeMsg{Width: 120, Height: 40})
		if afterResize.layout.Width != 120 || afterResize.layout.Height != 40 {
			t.Fatalf("WindowSizeMsg did not update layout: %+v", afterResize.layout)
		}

		afterBG := updateModel(t, modelAtSize(96, 28), tea.BackgroundColorMsg{Color: color.White})
		if !afterBG.backgroundKnown || afterBG.isDark {
			t.Fatalf("BackgroundColorMsg unexpected state: known=%v dark=%v", afterBG.backgroundKnown, afterBG.isDark)
		}

		for _, msg := range []tea.Msg{tea.FocusMsg{}, uv.DarkColorSchemeEvent{}, uv.LightColorSchemeEvent{}} {
			_, cmd := modelAtSize(96, 28).updateMessage(msg)
			if cmd == nil {
				t.Fatalf("expected %T to return RequestBackgroundColor cmd", msg)
			}
		}

		afterProfile := updateModel(t, modelAtSize(96, 28), tea.ColorProfileMsg{Profile: colorprofile.NoTTY})
		if afterProfile.colorEnabled || afterProfile.colorProfile != colorprofile.NoTTY {
			t.Fatalf("ColorProfileMsg unexpected state: enabled=%v profile=%v", afterProfile.colorEnabled, afterProfile.colorProfile)
		}

		afterSvcFact := updateModel(t, modelAtSize(96, 28), serviceFactMessage{
			status: ServiceStatusRunning,
			ok:     true,
		})
		if afterSvcFact.service.state != factReady {
			t.Fatalf("serviceFactMessage expected factReady, got %v", afterSvcFact.service.state)
		}

		tickModel := modelAtSize(96, 28)
		tickModel.service.state = factLoading
		afterTick, _ := tickModel.updateMessage(serviceLoadingTickMessage{})
		if afterTick.(model).serviceFrame != 1 {
			t.Fatalf("serviceLoadingTickMessage expected serviceFrame=1, got %d", afterTick.(model).serviceFrame)
		}

		quotaTick := modelAtSize(96, 28)
		quotaTick.screen = screenQuota
		quotaTick.quotaTickGeneration = 7
		afterQuotaTick := updateModel(t, quotaTick, quotaMinuteTickMessage{generation: 7, now: now})
		if !afterQuotaTick.quotaNow.Equal(now.Truncate(time.Minute)) {
			t.Fatalf("quotaMinuteTickMessage expected %v, got %v", now.Truncate(time.Minute), afterQuotaTick.quotaNow)
		}

		beforeAvail := modelAtSize(96, 28)
		afterAvail := updateModel(t, beforeAvail, availabilityFactMessage{request: beforeAvail.availabilityRequest, count: 4, ok: true})
		if afterAvail.availability.state != factReady || afterAvail.availability.count != 4 {
			t.Fatalf("availabilityFactMessage unexpected: %+v", afterAvail.availability)
		}

		afterNotice := updateModel(t, modelAtSize(96, 28), updateNoticeFactMessage{version: "v9.9.9"})
		if afterNotice.notice.version != "v9.9.9" {
			t.Fatalf("updateNoticeFactMessage expected v9.9.9, got %q", afterNotice.notice.version)
		}

		keysModel := modelAtSize(96, 28)
		keysModel.screen = screenAPIKeys
		keysModel.apiKeysRequest = 3
		keysModel.apiKeysPending = false
		afterKeys := updateModel(t, keysModel, apiKeysMessage{
			requestID: 3,
			rows:      []APIKeyRow{{KeyID: "k1", Name: "main", CreatedAt: "2026-01-01"}},
			ok:        true,
		})
		if afterKeys.apiKeys.state != apiKeysReady || len(afterKeys.apiKeys.rows) != 1 {
			t.Fatalf("apiKeysMessage unexpected: %+v", afterKeys.apiKeys)
		}

		createDone := modelAtSize(96, 28)
		createDone.screen = screenAPIKeys
		createDone.apiKeyFlow = apiKeyFlowCreating
		createDone.apiKeysMutationRuntime = newAPIKeyMutationRuntime()
		createDone.apiKeysMutationRuntime.requestID = 9
		afterCreate := updateModel(t, createDone, apiKeyCreateFinishedMessage{
			requestID: 9,
			success:   false,
			attemptID: "att-9",
			errText:   "failed",
		})
		if afterCreate.apiKeyFlow != apiKeyFlowCreateError || afterCreate.apiKeyCreateError != "failed" {
			t.Fatalf("apiKeyCreateFinishedMessage unexpected: flow=%v err=%q", afterCreate.apiKeyFlow, afterCreate.apiKeyCreateError)
		}

		deleteDone := modelAtSize(96, 28)
		deleteDone.screen = screenAPIKeys
		deleteDone.apiKeyFlow = apiKeyFlowDeleting
		deleteDone.apiKeysMutationRuntime = newAPIKeyMutationRuntime()
		deleteDone.apiKeysMutationRuntime.requestID = 11
		afterDelete := updateModel(t, deleteDone, apiKeyDeleteFinishedMessage{
			requestID: 11,
			success:   true,
		})
		if afterDelete.apiKeyFlow != apiKeyFlowList {
			t.Fatalf("apiKeyDeleteFinishedMessage expected list return, got %v", afterDelete.apiKeyFlow)
		}

		actModel := modelAtSize(96, 28)
		actModel.screen = screenAccountsList
		actModel.activationAvailabilityRequest = 5
		actModel.activationAvailabilityPending = false
		afterAct := updateModel(t, actModel, activationAvailabilityMessage{
			requestID:    5,
			availability: ActivationAvailability{GatewayServing: true, ManagementReady: true},
			ok:           true,
		})
		if afterAct.activationAvailability.state != activationAvailabilityReady {
			t.Fatalf("activationAvailabilityMessage unexpected: %+v", afterAct.activationAvailability)
		}

		quotaLoadModel := modelAtSize(96, 28)
		quotaLoadModel.screen = screenQuota
		quotaLoadModel.quota.state = quotaLoading
		afterQuota := updateModel(t, quotaLoadModel, quotaMessage{rows: nil, ok: true})
		if afterQuota.quota.state != quotaEmpty {
			t.Fatalf("quotaMessage expected quotaEmpty, got %v", afterQuota.quota.state)
		}

		bulkDone := modelAtSize(96, 28)
		bulkDone.screen = screenRoot
		bulkDone.bulkAction = newBulkActionSlot()
		bulkDone.bulkAction.state = bulkActionSlotRunning
		bulkDone.bulkAction.requestID = 21
		bulkDone.bulkAction.kind = BulkActionRefreshQuota
		bulkDone.bulkAction.runtime.requestID = 21
		afterBulk := updateModel(t, bulkDone, bulkActionMessage{
			requestID: 21,
			kind:      BulkActionRefreshQuota,
			result:    BulkActionResult{Outcome: BulkActionRefreshed, CleanupVerified: true},
		})
		if afterBulk.bulkAction.state != bulkActionSlotIdle {
			t.Fatalf("bulkActionMessage expected idle slot, got %v", afterBulk.bulkAction.state)
		}

		bulkTimeout := modelAtSize(96, 28)
		bulkTimeout.screen = screenQuota
		bulkTimeout.quotaFlow = quotaFlowCancelling
		bulkTimeout.bulkAction = newBulkActionSlot()
		bulkTimeout.bulkAction.state = bulkActionSlotCancelling
		bulkTimeout.bulkAction.requestID = 22
		bulkTimeout.bulkAction.kind = BulkActionRefreshQuota
		bulkTimeout.bulkAction.runtime.requestID = 22
		afterBulkTimeout := updateModel(t, bulkTimeout, bulkActionJoinTimeoutMessage{
			requestID: 22,
			kind:      BulkActionRefreshQuota,
		})
		if afterBulkTimeout.quotaFlow != quotaFlowReloading || afterBulkTimeout.quota.state != quotaLoading {
			t.Fatalf("bulkActionJoinTimeoutMessage expected quotaFlowReloading/loading, got flow=%v state=%v", afterBulkTimeout.quotaFlow, afterBulkTimeout.quota.state)
		}

		modelsLoadModel := modelAtSize(96, 28)
		modelsLoadModel.screen = screenModelsList
		modelsLoadModel.models.state = modelsLoading
		afterModels := updateModel(t, modelsLoadModel, modelsMessage{ok: true})
		if afterModels.models.state != modelsEmpty {
			t.Fatalf("modelsMessage expected modelsEmpty, got %v", afterModels.models.state)
		}

		platformsLoadModel := modelAtSize(96, 28)
		platformsLoadModel.screen = screenPlatforms
		platformsLoadModel.platforms.state = platformsLoading
		afterPlatforms := updateModel(t, platformsLoadModel, platformsMessage{ok: true})
		if afterPlatforms.platforms.state != platformsEmpty {
			t.Fatalf("platformsMessage expected platformsEmpty, got %v", afterPlatforms.platforms.state)
		}

		platInspect := modelAtSize(96, 28)
		platInspect.screen = screenPlatformDetail
		platInspect.platformFlow = platformFlowInspecting
		afterPlatInspect := updateModel(t, platInspect, platformInspectionMessage{outcome: PlatformActionUnavailable})
		if afterPlatInspect.platformFlow != platformFlowResult {
			t.Fatalf("platformInspectionMessage expected platformFlowResult, got %v", afterPlatInspect.platformFlow)
		}

		platPlan := modelAtSize(96, 28)
		platPlan.screen = screenPlatformDetail
		platPlan.platformFlow = platformFlowPlanning
		afterPlatPlan := updateModel(t, platPlan, platformPlanMessage{outcome: PlatformActionUnavailable})
		if afterPlatPlan.platformFlow != platformFlowResult {
			t.Fatalf("platformPlanMessage expected platformFlowResult, got %v", afterPlatPlan.platformFlow)
		}

		platApply := modelAtSize(96, 28)
		platApply.screen = screenPlatformDetail
		platApply.platformFlow = platformFlowApplying
		afterPlatApply := updateModel(t, platApply, platformApplyMessage{outcome: PlatformActionUnavailable})
		if afterPlatApply.platformFlow != platformFlowResult {
			t.Fatalf("platformApplyMessage expected platformFlowResult, got %v", afterPlatApply.platformFlow)
		}

		accountsLoadModel := modelAtSize(96, 28)
		accountsLoadModel.screen = screenAccountsList
		accountsLoadModel.accounts.state = accountsLoading
		afterAccounts := updateModel(t, accountsLoadModel, accountsMessage{ok: true})
		if afterAccounts.accounts.state != accountsEmpty {
			t.Fatalf("accountsMessage expected accountsEmpty, got %v", afterAccounts.accounts.state)
		}

		accAction := modelAtSize(96, 28)
		accAction.screen = screenAccountDetail
		accAction.accountFlow = accountFlowApplying
		accAction.accountPendingAction = AccountActionEnable
		afterAccAction := updateModel(t, accAction, accountActionMessage{
			action:  AccountActionEnable,
			outcome: AccountActionTransient,
		})
		if afterAccAction.accountFlow != accountFlowResult || afterAccAction.accountResult != accountResultTransient {
			t.Fatalf("accountActionMessage unexpected: flow=%v result=%v", afterAccAction.accountFlow, afterAccAction.accountResult)
		}

		svcAction := modelAtSize(96, 28)
		svcAction.screen = screenService
		svcAction.serviceFlow = serviceFlowApplying
		svcAction.servicePendingAction = ServiceActionStart
		afterSvcAction := updateModel(t, svcAction, serviceActionMessage{
			action:  ServiceActionStart,
			outcome: ServiceActionStarted,
		})
		if !afterSvcAction.serviceRefreshPending || afterSvcAction.servicePendingOutcome != ServiceActionStarted || afterSvcAction.service.state != factLoading {
			t.Fatalf("serviceActionMessage unexpected: pendingRefresh=%v outcome=%v svcState=%v", afterSvcAction.serviceRefreshPending, afterSvcAction.servicePendingOutcome, afterSvcAction.service.state)
		}

		setupStart := modelAtSize(96, 28)
		setupStart.setupFlow = setupFlowStarting
		afterSetupStart := updateModel(t, setupStart, setupStartedMessage{})
		if afterSetupStart.setupFlow != setupFlowResult {
			t.Fatalf("setupStartedMessage expected setupFlowResult, got %v", afterSetupStart.setupFlow)
		}

		setupEv := modelAtSize(96, 28)
		setupEv.setupFlow = setupFlowPresentation
		setupEv.setupSession = &precedenceSetupSessionStub{}
		afterSetupEv := updateModel(t, setupEv, setupEventMessage{event: AccountSetupEvent{Kind: AccountSetupFinished}})
		if afterSetupEv.setupFlow != setupFlowJoining {
			t.Fatalf("setupEventMessage expected setupFlowJoining, got %v", afterSetupEv.setupFlow)
		}

		setupJoin := modelAtSize(96, 28)
		setupJoin.setupFlow = setupFlowJoining
		afterSetupJoin := updateModel(t, setupJoin, setupJoinedMessage{completed: true})
		if afterSetupJoin.setupFlow != setupFlowResult {
			t.Fatalf("setupJoinedMessage expected setupFlowResult, got %v", afterSetupJoin.setupFlow)
		}

		diagModel := modelAtSize(96, 28)
		diagModel.screen = screenSystemDetail
		diagModel.systemSelection = int(systemDiagnostics)
		diagModel.diagnostics = diagnosticsFact{state: systemLoading}
		afterDiag := updateModel(t, diagModel, diagnosticsMessage{
			ok:     true,
			report: DiagnosticsReport{Status: "ok"},
		})
		if afterDiag.diagnostics.state != systemReady {
			t.Fatalf("diagnosticsMessage expected systemReady, got %v", afterDiag.diagnostics.state)
		}

		gwModel := modelAtSize(96, 28)
		gwModel.screen = screenSystemDetail
		gwModel.systemSelection = int(systemGatewayStatus)
		gwModel.gatewayStatus = gatewayStatusFact{state: systemLoading}
		afterGW := updateModel(t, gwModel, gatewayStatusMessage{
			ok:     true,
			status: GatewayStatus{Status: "ready", Serving: true},
		})
		if afterGW.gatewayStatus.state != systemReady {
			t.Fatalf("gatewayStatusMessage expected systemReady, got %v", afterGW.gatewayStatus.state)
		}

		rootOv := modelAtSize(96, 28)
		rootOv.rootOverviewRequest = 13
		afterRootOv := updateModel(t, rootOv, rootOverviewMessage{
			request: 13,
			fact: rootOverviewFact{
				state: factReady,
				overview: RootOverview{
					AnyPlatformReady: true,
					PlatformsKnown:   true,
				},
			},
		})
		if afterRootOv.rootOverview.state != factReady {
			t.Fatalf("rootOverviewMessage expected factReady, got %v", afterRootOv.rootOverview.state)
		}

		readinessModel := modelAtSize(96, 28)
		readinessModel.screen = screenSystemDetail
		readinessModel.setupReadiness = setupReadinessFact{state: systemLoading}
		readinessModel.setupReadinessRequest = 14
		afterReadiness := updateModel(t, readinessModel, setupReadinessMessage{
			request:   14,
			ok:        true,
			readiness: SetupReadiness{AccountReady: true},
		})
		if afterReadiness.setupReadiness.state != systemReady {
			t.Fatalf("setupReadinessMessage expected systemReady, got %v", afterReadiness.setupReadiness.state)
		}

		keyModel := modelAtSize(96, 28)
		afterKeyMsg := updateModel(t, keyModel, keyText("?"))
		if !afterKeyMsg.helpVisible {
			t.Fatal("KeyPressMsg did not route through updateKey")
		}

		unknownBase := modelAtSize(96, 28)
		type unknownMsg struct{}
		afterUnknown, unknownCmd := unknownBase.updateMessage(unknownMsg{})
		gotUnknown := afterUnknown.(model)
		if unknownCmd != nil || gotUnknown.screen != unknownBase.screen || gotUnknown.helpVisible != unknownBase.helpVisible || gotUnknown.View().Content != unknownBase.View().Content {
			t.Fatal("unknown message should leave model unchanged and return nil cmd")
		}
	})

	t.Run("clipboard_result_and_toast_dismiss_isolate_key_and_url_sources", func(t *testing.T) {
		urlReq := uint64(41)
		base := modelAtSize(96, 28)
		urlOp, _ := base.clipboard.prepare(clipboardURL, urlReq, func() ([]byte, error) { return []byte("sentinel-url"), nil })
		if urlOp != nil {
			defer urlOp.cancel()
			close(urlOp.done)
		}
		base.setupFlow = setupFlowPresentation
		base.setupOAuthURL = "https://example.invalid/oauth"
		base.setupClipboardRequest = urlReq
		base.setupClipboardPending = true
		base.setupClipboardNotice = "keep-url"
		base.keyClipboardRequest = urlReq
		base.keyClipboardPending = true
		base.keyClipboardNotice = "keep-key"

		afterURLResult := updateModel(t, base, setupClipboardResultMessage{
			source:    clipboardURL,
			requestID: urlReq,
			success:   true,
		})
		if afterURLResult.setupClipboardPending || afterURLResult.setupClipboardNotice != "url copied" {
			t.Fatalf("expected clipboardURL result to update setup clipboard notice, got %q", afterURLResult.setupClipboardNotice)
		}
		if !afterURLResult.keyClipboardPending || afterURLResult.keyClipboardNotice != "keep-key" {
			t.Fatalf("expected clipboardURL result not to alter key clipboard fields, got pending=%v notice=%q", afterURLResult.keyClipboardPending, afterURLResult.keyClipboardNotice)
		}

		afterURLDismiss := updateModel(t, afterURLResult, setupClipboardToastDismissMessage{
			source:    clipboardURL,
			requestID: urlReq,
		})
		if afterURLDismiss.setupClipboardNotice != "" || afterURLDismiss.keyClipboardNotice != "keep-key" {
			t.Fatalf("expected clipboardURL dismiss to clear setup notice only, got setup=%q key=%q", afterURLDismiss.setupClipboardNotice, afterURLDismiss.keyClipboardNotice)
		}

		keyReq := uint64(42)
		keyBase := modelAtSize(96, 28)
		keyOp, _ := keyBase.clipboard.prepare(clipboardKey, keyReq, func() ([]byte, error) { return []byte("sentinel-key"), nil })
		if keyOp != nil {
			defer keyOp.cancel()
			close(keyOp.done)
		}
		keyBase.screen = screenAPIKeys
		keyBase.apiKeyFlow = apiKeyFlowCreated
		keyBase.apiKeyCreatedResult = &precedenceCreatedResult{}
		keyBase.keyClipboardRequest = keyReq
		keyBase.keyClipboardPending = true
		keyBase.setupClipboardRequest = keyReq
		keyBase.setupClipboardPending = true
		keyBase.setupClipboardNotice = "url copied"

		afterKeyResult := updateModel(t, keyBase, setupClipboardResultMessage{
			source:    clipboardKey,
			requestID: keyReq,
			success:   true,
		})
		if afterKeyResult.keyClipboardPending || afterKeyResult.keyClipboardNotice != "key copied" {
			t.Fatalf("expected clipboardKey result to set key copied, got pending=%v notice=%q", afterKeyResult.keyClipboardPending, afterKeyResult.keyClipboardNotice)
		}
		if !afterKeyResult.setupClipboardPending || afterKeyResult.setupClipboardNotice != "url copied" {
			t.Fatalf("expected clipboardKey result not to alter setup clipboard fields, got pending=%v notice=%q", afterKeyResult.setupClipboardPending, afterKeyResult.setupClipboardNotice)
		}

		// Toast dismiss clears only "key copied" when owner+request match.
		otherNotice := afterKeyResult
		otherNotice.keyClipboardNotice = "other-notice"
		keptOther := updateModel(t, otherNotice, setupClipboardToastDismissMessage{
			source:    clipboardKey,
			requestID: keyReq,
		})
		if keptOther.keyClipboardNotice != "other-notice" {
			t.Fatalf("expected non-'key copied' notice to remain untouched, got %q", keptOther.keyClipboardNotice)
		}

		afterKeyDismiss := updateModel(t, afterKeyResult, setupClipboardToastDismissMessage{
			source:    clipboardKey,
			requestID: keyReq,
		})
		if afterKeyDismiss.keyClipboardNotice != "" || afterKeyDismiss.setupClipboardNotice != "url copied" {
			t.Fatalf("expected clipboardKey dismiss to clear key notice only, got key=%q setup=%q", afterKeyDismiss.keyClipboardNotice, afterKeyDismiss.setupClipboardNotice)
		}
	})
}

func quotaReadyState() quotaState {
	return quotaReady
}

func TestHelpModalIsolatesAllScreensConfirmationsAndSetupFlows(t *testing.T) {
	noopKeys := []tea.KeyPressMsg{
		keyCode(tea.KeyDown),
		keyText("s"),
		keyCode(tea.KeyUp),
		keyText("w"),
		keyCode(tea.KeyPgDown),
		keyCode(tea.KeyPgUp),
		keyCode(tea.KeyHome),
		keyCode(tea.KeyEnd),
		keyCode(tea.KeyEnter),
		keyCode(tea.KeyTab),
		keyText("c"),
		keyText("d"),
		keyText("r"),
		keyText("/"),
		keyText("x"),
	}
	closeKeys := []struct {
		name string
		msg  tea.KeyPressMsg
	}{
		{"question", keyText("?")},
		{"escape", keyCode(tea.KeyEscape)},
		{"q", keyText("q")},
	}

	type screenFixture struct {
		name      string
		configure func(*model)
		verify    func(t *testing.T, before, after model)
	}
	twoAccounts := []AccountRow{testValidAccountRow(), {
		AccountID:      "acc-2",
		DisplayLabel:   "Secondary",
		ProviderID:     "openai",
		Kind:           "oauth",
		Enabled:        true,
		Authentication: "ready",
		Setup:          "ready",
	}}
	twoPlatforms := []PlatformRow{
		testValidPlatformRow(PlatformPresencePresent, PlatformEndpointVisible),
		testValidPlatformRow(PlatformPresenceAbsent, PlatformEndpointAbsent),
	}
	twoModels := []ModelRow{testValidModelRow(), testValidModelRow()}
	twoKeys := []APIKeyRow{
		{KeyID: "k1", Name: "first", CreatedAt: "2026-01-01"},
		{KeyID: "k2", Name: "second", CreatedAt: "2026-01-02"},
	}

	screens := []screenFixture{
		{
			name: "root_exit",
			configure: func(m *model) {
				*m = selectMenuLabel(t, *m, "Exit")
				m.screen = screenRoot
			},
			verify: func(t *testing.T, before, after model) {
				if after.selection != before.selection {
					t.Fatalf("root selection drifted %d -> %d", before.selection, after.selection)
				}
			},
		},
		{
			name: "quota_browse",
			configure: func(m *model) {
				m.screen = screenQuota
				m.quotaFlow = quotaFlowBrowse
				m.quota = quotaFact{state: quotaReady, rows: []QuotaRow{testValidQuotaRow()}}
			},
			verify: func(t *testing.T, before, after model) {
				if after.quotaFlow != quotaFlowBrowse {
					t.Fatalf("quota flow drifted to %v", after.quotaFlow)
				}
			},
		},
		{
			name: "models_list",
			configure: func(m *model) {
				m.screen = screenModelsList
				m.modelsFlow = modelsFlowBrowse
				m.models = modelsFact{state: modelsReady, rows: twoModels}
			},
			verify: func(t *testing.T, before, after model) {
				if after.modelSelection != before.modelSelection || after.modelsSearch || after.modelsFlow != modelsFlowBrowse {
					t.Fatalf("models list mutated under help: sel=%d search=%v flow=%v", after.modelSelection, after.modelsSearch, after.modelsFlow)
				}
			},
		},
		{
			name: "model_detail",
			configure: func(m *model) {
				m.screen = screenModelDetail
				m.models = modelsFact{state: modelsReady, rows: twoModels}
			},
			verify: func(t *testing.T, before, after model) {
				if after.modelSelection != before.modelSelection {
					t.Fatalf("model detail selection drifted to %d", after.modelSelection)
				}
			},
		},
		{
			name: "api_keys_list",
			configure: func(m *model) {
				m.screen = screenAPIKeys
				m.apiKeyFlow = apiKeyFlowList
				m.apiKeys = apiKeysFact{state: apiKeysReady, rows: twoKeys}
			},
			verify: func(t *testing.T, before, after model) {
				if after.apiKeyFlow != apiKeyFlowList || after.apiKeySelection != before.apiKeySelection || after.apiKeysRequest != before.apiKeysRequest {
					t.Fatalf("api keys mutated under help: flow=%v sel=%d req=%d", after.apiKeyFlow, after.apiKeySelection, after.apiKeysRequest)
				}
			},
		},
		{
			name: "platforms_list",
			configure: func(m *model) {
				m.screen = screenPlatforms
				m.platforms = platformsFact{state: platformsReady, rows: twoPlatforms}
			},
			verify: func(t *testing.T, before, after model) {
				if after.platformSelection != before.platformSelection {
					t.Fatalf("platforms selection drifted to %d", after.platformSelection)
				}
			},
		},
		{
			name: "platform_detail",
			configure: func(m *model) {
				m.screen = screenPlatformDetail
				m.platforms = platformsFact{state: platformsReady, rows: twoPlatforms}
				m.platformFlow = platformFlowDetail
			},
			verify: func(t *testing.T, before, after model) {
				if after.platformFlow != platformFlowDetail || after.platformActionSelection != before.platformActionSelection {
					t.Fatalf("platform detail mutated under help: flow=%v sel=%d", after.platformFlow, after.platformActionSelection)
				}
			},
		},
		{
			name: "platform_confirmation_destructive",
			configure: func(m *model) {
				m.screen = screenPlatformDetail
				m.platforms = platformsFact{state: platformsReady, rows: twoPlatforms}
				m.platformFlow = platformFlowConfirmation
				m.platformPendingAction = PlatformActionRemove
				m.platformConfirmationSelection = 0
			},
			verify: func(t *testing.T, before, after model) {
				if after.platformFlow != platformFlowConfirmation || after.platformConfirmationSelection != 0 {
					t.Fatalf("platform confirmation mutated under help: flow=%v sel=%d", after.platformFlow, after.platformConfirmationSelection)
				}
			},
		},
		{
			name: "service_detail",
			configure: func(m *model) {
				m.screen = screenService
				m.service = serviceFact{state: factReady, status: ServiceStatusRunning}
				m.serviceFlow = serviceFlowDetail
			},
			verify: func(t *testing.T, before, after model) {
				if after.serviceFlow != serviceFlowDetail || after.serviceActionSelection != before.serviceActionSelection {
					t.Fatalf("service detail mutated under help: flow=%v sel=%d", after.serviceFlow, after.serviceActionSelection)
				}
			},
		},
		{
			name: "service_confirmation_destructive",
			configure: func(m *model) {
				m.screen = screenService
				m.service = serviceFact{state: factReady, status: ServiceStatusRunning}
				m.serviceFlow = serviceFlowConfirmation
				m.servicePendingAction = ServiceActionUninstall
				m.serviceConfirmationSelection = 0
			},
			verify: func(t *testing.T, before, after model) {
				if after.serviceFlow != serviceFlowConfirmation || after.serviceConfirmationSelection != 0 {
					t.Fatalf("service confirmation mutated under help: flow=%v sel=%d", after.serviceFlow, after.serviceConfirmationSelection)
				}
			},
		},
		{
			name: "system_list",
			configure: func(m *model) {
				m.screen = screenSystemList
			},
			verify: func(t *testing.T, before, after model) {
				if after.systemSelection != before.systemSelection {
					t.Fatalf("system list selection drifted to %d", after.systemSelection)
				}
			},
		},
		{
			name: "system_detail_continue_setup",
			configure: func(m *model) {
				m.screen = screenSystemDetail
				m.systemSelection = int(systemContinueSetup)
				m.setupReadiness = setupReadinessFact{state: systemReady}
			},
			verify: func(t *testing.T, before, after model) {
				if after.continueSetupSelection != before.continueSetupSelection || after.setupFlow != setupFlowNone {
					t.Fatalf("system detail mutated under help: sel=%d setup=%v", after.continueSetupSelection, after.setupFlow)
				}
			},
		},
		{
			name: "accounts_list",
			configure: func(m *model) {
				m.screen = screenAccountsList
				m.accounts = accountsFact{state: accountsReady, rows: twoAccounts}
			},
			verify: func(t *testing.T, before, after model) {
				if after.accountSelection != before.accountSelection || after.accountsRequest != before.accountsRequest {
					t.Fatalf("accounts list mutated under help: sel=%d req=%d", after.accountSelection, after.accountsRequest)
				}
			},
		},
		{
			name: "account_detail",
			configure: func(m *model) {
				m.screen = screenAccountDetail
				m.accounts = accountsFact{state: accountsReady, rows: twoAccounts}
				m.accountFlow = accountFlowDetail
			},
			verify: func(t *testing.T, before, after model) {
				if after.accountFlow != accountFlowDetail || after.accountActionSelection != before.accountActionSelection {
					t.Fatalf("account detail mutated under help: flow=%v sel=%d", after.accountFlow, after.accountActionSelection)
				}
			},
		},
		{
			name: "account_confirmation_destructive",
			configure: func(m *model) {
				m.screen = screenAccountDetail
				m.accounts = accountsFact{state: accountsReady, rows: twoAccounts}
				m.accountFlow = accountFlowConfirmation
				m.accountPendingAction = AccountActionDelete
				m.accountTargetID = twoAccounts[0].AccountID
				m.accountConfirmationSelection = 0
			},
			verify: func(t *testing.T, before, after model) {
				if after.accountFlow != accountFlowConfirmation || after.accountConfirmationSelection != 0 {
					t.Fatalf("account confirmation mutated under help: flow=%v sel=%d", after.accountFlow, after.accountConfirmationSelection)
				}
			},
		},
	}

	for _, tc := range screens {
		t.Run("screen/"+tc.name, func(t *testing.T) {
			current := modelAtSize(54, 14)
			tc.configure(&current)
			current = current.normalized()

			opened, openCmd := current.Update(keyText("?"))
			if openCmd != nil {
				t.Fatal("opening help scheduled unexpected command")
			}
			modal := opened.(model)
			if !modal.helpVisible {
				t.Fatal("help did not open")
			}
			baseline := modal
			for _, key := range noopKeys {
				next, cmd := modal.Update(key)
				if cmd != nil {
					t.Fatalf("key %v returned command while help open", key)
				}
				modal = next.(model)
				if !modal.helpVisible || modal.screen != baseline.screen {
					t.Fatalf("key %v escaped modal help: help=%v screen=%v", key, modal.helpVisible, modal.screen)
				}
				tc.verify(t, baseline, modal)
			}
			if modal.header.AccountActions.(*headerAccountActionsStub).calls != 0 ||
				len(modal.header.ServiceActions.(*headerServiceActionsStub).calls) != 0 ||
				modal.header.BulkActions.(*headerBulkActionsStub).calls != 0 {
				t.Fatal("modal help allowed a mutation executor call")
			}

			// Verify scrolling moves only help offset when help overflows viewport.
			scrolled := baseline
			if scrolled.contextViewport().Scrollable {
				scrolled = updateModel(t, scrolled, keyCode(tea.KeyDown))
				if scrolled.contextOffset != 1 {
					t.Fatalf("help Down did not scroll offset: got %d", scrolled.contextOffset)
				}
				tc.verify(t, baseline, scrolled)
				scrolled = updateModel(t, scrolled, keyCode(tea.KeyUp))
				if scrolled.contextOffset != 0 {
					t.Fatalf("help Up did not return offset to 0: got %d", scrolled.contextOffset)
				}
			}

			for _, ck := range closeKeys {
				closed, closeCmd := baseline.Update(ck.msg)
				if closeCmd != nil {
					t.Fatalf("close key %s returned command", ck.name)
				}
				afterClose := closed.(model)
				if afterClose.helpVisible || afterClose.screen != baseline.screen || afterClose.contextOffset != 0 {
					t.Fatalf("close key %s did not cleanly close help: help=%v screen=%v offset=%d",
						ck.name, afterClose.helpVisible, afterClose.screen, afterClose.contextOffset)
				}
				tc.verify(t, baseline, afterClose)
			}

			// Ctrl+C still interrupts even when help is visible.
			_, ctrlCCmd := baseline.Update(tea.KeyPressMsg(tea.Key{Code: 'c', Mod: tea.ModCtrl}))
			if ctrlCCmd == nil {
				t.Fatal("ctrl+c did not interrupt while help was visible")
			}
		})
	}

	t.Run("setup_flow_blocks_oauth_copy_scrolls_help_and_clears_on_async_input", func(t *testing.T) {
		providers := []AccountSetupProvider{
			{
				ProviderID:  "provider-a",
				DisplayName: "Provider A",
				Kinds: []AccountSetupKind{
					{Kind: "oauth", DisplayName: "Personal"},
					{Kind: "work", DisplayName: "Workspace"},
				},
			},
			{
				ProviderID:  "provider-b",
				DisplayName: "Provider B",
				Kinds:       []AccountSetupKind{{Kind: "oauth", DisplayName: "Standard"}},
			},
		}
		for _, flow := range []setupFlowState{
			setupFlowProvider,
			setupFlowKind,
			setupFlowInfo,
			setupFlowStarting,
			setupFlowPresentation,
			setupFlowJoining,
			setupFlowResult,
		} {
			t.Run(string(rune('0'+flow)), func(t *testing.T) {
				copied := 0
				session := &setupSessionStub{}
				current := modelAtSize(54, 14)
				current.header.AccountSetup = &headerAccountSetupStub{
					providers: providers,
					available: true,
					session:   session,
				}
				current.header.ClipboardWriter = func(context.Context, string) error {
					copied++
					return nil
				}
				current.setupFlow = flow
				current.setupSession = session
				current.setupOAuthURL = "https://example.invalid/oauth/authorize"
				current.setupPresentationText = current.setupOAuthURL
				current = current.normalized()

				modal := updateModel(t, current, keyText("?"))
				if !modal.helpVisible {
					t.Fatalf("help did not open on setupFlow=%d", flow)
				}
				baseline := modal
				for _, key := range noopKeys {
					next, cmd := modal.Update(key)
					if cmd != nil {
						t.Fatalf("setupFlow=%d key %v returned command while help open", flow, key)
					}
					modal = next.(model)
					if !modal.helpVisible || modal.setupFlow != flow ||
						modal.setupProviderSelection != baseline.setupProviderSelection ||
						modal.setupKindSelection != baseline.setupKindSelection ||
						modal.setupInfoSelection != baseline.setupInfoSelection ||
						modal.setupClipboardPending || copied != 0 || session.cancelCalls != 0 {
						t.Fatalf("setupFlow=%d key %v leaked out of help modal (copied=%d cancels=%d)", flow, key, copied, session.cancelCalls)
					}
				}
				if baseline.contextViewport().Scrollable {
					scrolled := updateModel(t, baseline, keyCode(tea.KeyDown))
					if scrolled.contextOffset != 1 {
						t.Fatalf("setupFlow=%d help Down did not scroll offset: %d", flow, scrolled.contextOffset)
					}
				}
				for _, ck := range closeKeys {
					closed, cmd := baseline.Update(ck.msg)
					if cmd != nil {
						t.Fatalf("setupFlow=%d close key %s returned command", flow, ck.name)
					}
					after := closed.(model)
					if after.helpVisible || after.setupFlow != flow || session.cancelCalls != 0 {
						t.Fatalf("setupFlow=%d close key %s escaped setup flow", flow, ck.name)
					}
				}
			})
		}

		// Async AccountSetupInput clears helpVisible so input typing is never trapped behind help.
		session := &setupSessionStub{}
		current := modelAtSize(96, 28)
		current.setupFlow = setupFlowPresentation
		current.setupSession = session
		current.setupOAuthURL = "https://example.invalid/oauth/authorize"
		current = updateModel(t, current, keyText("?"))
		if !current.helpVisible {
			t.Fatal("help did not open on setupFlowPresentation")
		}
		afterInputEvent := updateModel(t, current, setupEventMessage{
			session: session,
			event: AccountSetupEvent{
				Kind:         AccountSetupInput,
				Text:         "Paste authorization code:",
				MaximumBytes: 128,
			},
		})
		if afterInputEvent.setupFlow != setupFlowInput || afterInputEvent.helpVisible {
			t.Fatalf("AccountSetupInput did not clear helpVisible: flow=%d help=%v", afterInputEvent.setupFlow, afterInputEvent.helpVisible)
		}
		afterTyped := updateModel(t, afterInputEvent, keyText("a"))
		if !bytes.Equal(afterTyped.setupInput, []byte("a")) {
			t.Fatalf("setupInput did not receive typed character after help cleared: %q", string(afterTyped.setupInput))
		}
	})

	t.Run("api_keys_list_help_scroll_preserved_with_update_notice", func(t *testing.T) {
		current := headerNoticeModel(54, 14, "v1.0.1")
		current.screen = screenAPIKeys
		current.apiKeyFlow = apiKeyFlowList
		current.apiKeys = apiKeysFact{state: apiKeysReady, rows: twoKeys}
		current = current.normalized()

		modal := updateModel(t, current, keyText("?"))
		if !modal.helpVisible {
			t.Fatal("help did not open on API keys list")
		}
		if !modal.contextViewport().Scrollable {
			t.Fatal("expected API keys modal help at 54x14 with update notice to be scrollable")
		}
		afterDown := updateModel(t, modal, keyCode(tea.KeyDown))
		if !afterDown.helpVisible || afterDown.contextOffset != 1 || afterDown.apiKeySelection != 0 {
			t.Fatalf("Down did not preserve help scroll on API keys list: help=%v offset=%d sel=%d",
				afterDown.helpVisible, afterDown.contextOffset, afterDown.apiKeySelection)
		}
		afterEnd := updateModel(t, afterDown, keyCode(tea.KeyEnd))
		if !afterEnd.helpVisible || afterEnd.contextOffset == 0 || afterEnd.contextOffset != afterEnd.contextViewport().MaxOffset || afterEnd.apiKeySelection != 0 {
			t.Fatalf("End did not preserve help scroll on API keys list: help=%v offset=%d max=%d sel=%d",
				afterEnd.helpVisible, afterEnd.contextOffset, afterEnd.contextViewport().MaxOffset, afterEnd.apiKeySelection)
		}
		closed := updateModel(t, afterEnd, keyCode(tea.KeyEscape))
		if closed.helpVisible || closed.screen != screenAPIKeys || closed.apiKeySelection != 0 || closed.contextOffset != 0 {
			t.Fatalf("Esc did not cleanly close scrolled API keys help: help=%v screen=%v sel=%d offset=%d",
				closed.helpVisible, closed.screen, closed.apiKeySelection, closed.contextOffset)
		}
	})
}
