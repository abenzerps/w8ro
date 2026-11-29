package tui

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
)

func TestFooterModeInventory(t *testing.T) {
	for _, test := range []struct {
		name, scene, left, right string
		configure                func(*model)
	}{
		{"root", "root", "Enter Open", "? Help  q Quit", nil},
		{"exit", "root", "Enter Quit", "? Help  q Quit", func(m *model) { m.selection = 8 }},
		{"help", "help", "", "Esc Close", nil},
		{"provider", "add_account", "Enter Continue", "? Help  Esc Back", nil},
		{"kind", "add_account", "Enter Continue", "? Help  Esc Back", func(m *model) { m.setupFlow = setupFlowKind }},
		{"starting", "add_account", "ctrl+c Interrupt", "? Help  Esc Cancel", func(m *model) { m.setupFlow = setupFlowStarting }},
		{"joining", "add_account", "ctrl+c Interrupt", "? Help  Esc Cancel", func(m *model) { m.setupFlow = setupFlowJoining }},
		{"authorization", "add_account", "c Copy URL  ctrl+c Interrupt", "? Help  Esc Cancel", func(m *model) {
			m.setupFlow = setupFlowPresentation
			m.setupOAuthURL = "https://example.invalid/SENTINEL"
		}},
		{"authorization_input", "add_account", "Enter Submit  c Copy URL  ctrl+c Interrupt", "Esc Cancel", func(m *model) {
			m.setupFlow = setupFlowInput
			m.setupOAuthURL = "https://example.invalid/SENTINEL"
			m.setupInput = []byte("SENTINEL")
			m.setupInputMaximum = 128
		}},
		{"authorization_empty", "add_account", "ctrl+c Interrupt", "Esc Cancel", func(m *model) { m.setupFlow = setupFlowInput }},
		{"setup_result", "add_account", "Enter Continue", "? Help  Esc Back", func(m *model) { m.setupFlow = setupFlowResult }},
		{"accounts", "accounts_list", "Enter Open  r Reload", "? Help  Esc Back", nil},
		{"account", "account_detail", "Enter Select  r Reload", "? Help  Esc Back", nil},
		{"account_confirm", "account_detail", "Enter Select", "? Help  Esc Cancel", func(m *model) { m.accountFlow = accountFlowConfirmation }},
		{"account_result", "account_detail", "Enter Continue", "? Help  Esc Back", func(m *model) { m.accountFlow = accountFlowResult }},
		{"account_applying", "account_detail", "ctrl+c Interrupt", "", func(m *model) { m.accountFlow = accountFlowApplying }},
		{"models", "models_list", "Enter Open  / Search", "? Help  Esc Back", func(m *model) { m.modelsRefreshSelected = false }},
		{"models_refresh", "models_list", "Enter Select  / Search", "? Help  Esc Back", func(m *model) { m.modelsRefreshSelected = true }},
		{"search", "models_list", "Enter Open", "Esc Clear", func(m *model) { m.modelsSearch = true }},
		{"search_empty", "models_list", "", "Esc Clear", func(m *model) { m.modelsSearch = true; m.modelsQuery = "SENTINEL_NO_MATCH" }},
		{"model", "model_detail", "", "? Help  Esc Back", nil},
		{"models_confirm", "models_list", "Enter Select", "Esc Cancel", func(m *model) { m.modelsFlow = modelsFlowConfirmation }},
		{"models_applying", "models_list", "ctrl+c Interrupt", "Esc Cancel", func(m *model) { m.modelsFlow = modelsFlowApplying }},
		{"models_reload", "models_list", "ctrl+c Interrupt", "", func(m *model) { m.modelsFlow = modelsFlowReloading }},
		{"models_result", "models_list", "Enter Continue", "Esc Back", func(m *model) { m.modelsFlow = modelsFlowResult }},
		{"quota", "quota", "Enter Select", "? Help  Esc Back", nil},
		{"quota_confirm", "quota", "Enter Select", "Esc Cancel", func(m *model) { m.quotaFlow = quotaFlowConfirmation }},
		{"quota_applying", "quota", "ctrl+c Interrupt", "Esc Cancel", func(m *model) { m.quotaFlow = quotaFlowApplying }},
		{"quota_reload", "quota", "ctrl+c Interrupt", "", func(m *model) { m.quotaFlow = quotaFlowReloading }},
		{"quota_result", "quota", "Enter Continue", "Esc Back", func(m *model) { m.quotaFlow = quotaFlowResult }},
		{"platforms", "platforms_list", "Enter Open", "? Help  Esc Back", nil},
		{"platform", "platform_detail", "Enter Select", "? Help  Esc Back", nil},
		{"platform_plan", "platform_detail", "Enter Continue", "? Help  Esc Cancel", func(m *model) { m.platformFlow = platformFlowPlan }},
		{"platform_confirm", "platform_detail", "Enter Select", "? Help  Esc Cancel", func(m *model) { m.platformFlow = platformFlowConfirmation }},
		{"platform_result", "platform_detail", "Enter Continue", "? Help  Esc Back", func(m *model) { m.platformFlow = platformFlowResult }},
		{"platform_applying", "platform_detail", "ctrl+c Interrupt", "", func(m *model) { m.platformFlow = platformFlowApplying }},
		{"keys", "api_keys", "c Create  d Delete  r Reload", "? Help  Esc Back", nil},
		{"key_input", "api_keys", "Enter Submit", "Esc Cancel", func(m *model) { m.apiKeyFlow = apiKeyFlowCreateInput; m.apiKeyInputName = "SENTINEL" }},
		{"key_creating", "api_keys", "ctrl+c Interrupt", "Esc Cancel", func(m *model) { m.apiKeyFlow = apiKeyFlowCreating }},
		{"key_created", "api_keys", "c Copy key  Enter Done", "", func(m *model) {
			m.apiKeyFlow = apiKeyFlowCreated
			m.apiKeyCreatedResult = &copyResult{raw: []byte(copySentinel)}
		}},
		{"key_create_error", "api_keys", "Enter Continue", "Esc Back", func(m *model) { m.apiKeyFlow = apiKeyFlowCreateError }},
		{"key_confirm", "api_keys", "Enter Select", "Esc Cancel", func(m *model) { m.apiKeyFlow = apiKeyFlowDeleteConfirm }},
		{"key_deleting", "api_keys", "ctrl+c Interrupt", "Esc Cancel", func(m *model) { m.apiKeyFlow = apiKeyFlowDeleting }},
		{"key_delete_error", "api_keys", "Enter Continue  r Reload", "Esc Back", func(m *model) { m.apiKeyFlow = apiKeyFlowDeleteError }},
		{"service", "service", "Enter Select", "? Help  Esc Back", nil},
		{"service_plan", "service", "Enter Continue", "? Help  Esc Cancel", func(m *model) { m.serviceFlow = serviceFlowPlan }},
		{"service_confirm", "service", "Enter Select", "? Help  Esc Cancel", func(m *model) { m.serviceFlow = serviceFlowConfirmation }},
		{"service_result", "service", "Enter Continue", "? Help  Esc Back", func(m *model) { m.serviceFlow = serviceFlowResult }},
		{"service_applying", "service", "ctrl+c Interrupt", "", func(m *model) { m.serviceFlow = serviceFlowApplying }},
		{"system", "system_list", "Enter Open", "? Help  Esc Back", nil},
		{"system_detail", "system_detail", "", "? Help  Esc Back", nil},
		{"continue_setup", "system_detail", "Enter Continue", "? Help  Esc Back", func(m *model) {
			m.setupReadiness = setupReadinessFact{state: systemReady}
			m.systemSelection = int(systemContinueSetup)
		}},
		{"setup_step_complete", "system_detail", "", "? Help  Esc Back", func(m *model) {
			m.setupReadiness = setupReadinessFact{state: systemReady, readiness: SetupReadiness{AccountReady: true}}
			m.systemSelection = int(systemContinueSetup)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			current := screenGoldenModel(t, test.scene, 120, 36)
			if test.configure != nil {
				test.configure(&current)
			}
			current = current.normalized()
			want := test.left
			if test.right != "" {
				want += strings.Repeat(" ", 120-len(test.left)-len(test.right)) + test.right
			}
			got := stripRenderStyles(renderFooter(current.keyHints(current.contextViewport().Scrollable), 120, current.styles))
			if got != want {
				t.Fatalf("footer=%q, want %q", got, want)
			}
			assertRenderBounds(t, current.View().Content, 120, 36)
			// Store the complete footer with padding intact; viewport-specific
			// body facts remain covered by the full screen golden suite.
			path := filepath.Join("testdata", "footer", test.name+".golden")
			if os.Getenv("W8RO_UPDATE_GOLDEN") == "1" {
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(fmt.Sprintf("%q\n", got)), 0o644); err != nil {
					t.Fatal(err)
				}
			} else {
				stored, err := os.ReadFile(path)
				if err != nil || string(stored) != fmt.Sprintf("%q\n", got) {
					t.Fatalf("footer golden %s: %v", path, err)
				}
			}
		})
	}
}

func TestFooterModalEscapeSurvivesBeforeEnter(t *testing.T) {
	for _, screen := range []screenID{screenAccountDetail, screenModelsList, screenQuota, screenPlatformDetail, screenService, screenAPIKeys} {
		current := modelAtSize(120, 36)
		current.screen = screen
		current.accountFlow = accountFlowConfirmation
		current.modelsFlow = modelsFlowConfirmation
		current.quotaFlow = quotaFlowConfirmation
		current.platformFlow = platformFlowConfirmation
		current.serviceFlow = serviceFlowConfirmation
		current.apiKeyFlow = apiKeyFlowDeleteConfirm
		for width := 0; width <= 64; width++ {
			footer := stripRenderStyles(renderFooter(current.keyHints(false), width, current.styles))
			if len(footer) > width || strings.Contains(footer, "Confirm") ||
				(width >= len("Esc Cancel") && !strings.Contains(footer, "Esc Cancel")) ||
				(width < len("Esc Cancel") && footer != "") {
				t.Fatalf("screen=%d width=%d unsafe modal footer: %q", screen, width, footer)
			}
		}
	}
	current := screenGoldenModel(t, "models_list", 120, 36)
	current = updateModel(t, current, keyText("/"))
	for _, width := range []int{9, 10, 20} {
		footer := stripRenderStyles(renderFooter(current.keyHints(false), width, current.styles))
		if !strings.HasSuffix(footer, "Esc Clear") || strings.Contains(footer, "Enter") {
			t.Fatalf("search at width %d lost escape priority: %q", width, footer)
		}
	}
	current = updateModel(t, current, keyCode(tea.KeyEscape))
	current = updateModel(t, current, keyText("?"))
	if footer := stripRenderStyles(renderFooter(current.keyHints(true), 9, current.styles)); footer != "Esc Close" {
		t.Fatalf("help at its exact boundary: %q", footer)
	}
}

func formatHintInventory(hints []keyHint) string {
	parts := make([]string, len(hints))
	for index, hint := range hints {
		parts[index] = fmt.Sprintf("%s:%s:%s:%t", hint.key, hint.action, hint.helpAction, hint.footerMustShow)
	}
	return strings.Join(parts, " | ")
}

func TestActiveKeyHintsPrecedenceAndInventory(t *testing.T) {
	t.Run("precedence_gates_beat_too_small_and_lower_screens", func(t *testing.T) {
		// 1. setupFlow != setupFlowNone && !helpVisible beats modelsSearch and tooSmall.
		setupWins := modelAtSize(20, 8)
		setupWins.setupFlow = setupFlowProvider
		setupWins.screen = screenModelsList
		setupWins.modelsSearch = true
		if got := formatHintInventory(setupWins.activeKeyHints(false)); !strings.Contains(got, "Select") || strings.Contains(got, "Clear") {
			t.Fatalf("expected setupFlow hints to win over modelsSearch and tooSmall, got %q", got)
		}

		// When helpVisible == true during setupFlow, setup shortcut gate is skipped.
		setupWithHelp := modelAtSize(96, 28)
		setupWithHelp.setupFlow = setupFlowProvider
		setupWithHelp.helpVisible = true
		if got := formatHintInventory(setupWithHelp.activeKeyHints(false)); strings.Contains(got, "?:Help") || strings.Contains(got, "Quit") {
			t.Fatalf("expected helpVisible during setup to omit trailing help/quit hints, got %q", got)
		}

		// 2. modelsSearch beats modelsFlow != Browse and tooSmall.
		searchWins := modelAtSize(20, 8)
		searchWins.screen = screenModelsList
		searchWins.modelsSearch = true
		searchWins.modelsFlow = modelsFlowConfirmation
		if got, want := formatHintInventory(searchWins.activeKeyHints(false)), "Type:Search:Enter search text:false | ↑/↓:Select:Select a model:false | Backspace:Delete:Delete the last character:false | Esc:Clear:Clear search and return to the full model list:true"; got != want {
			t.Fatalf("expected modelsSearch hints = %q, want %q", got, want)
		}

		// 3. quotaFlow != Browse beats tooSmall.
		quotaFlowWins := modelAtSize(20, 8)
		quotaFlowWins.screen = screenQuota
		quotaFlowWins.quotaFlow = quotaFlowConfirmation
		if got := formatHintInventory(quotaFlowWins.activeKeyHints(false)); !strings.Contains(got, "Cancel") {
			t.Fatalf("expected quotaFlowConfirmation hints to beat tooSmall, got %q", got)
		}

		// 4. modelsFlow != Browse beats tooSmall.
		modelsFlowWins := modelAtSize(20, 8)
		modelsFlowWins.screen = screenModelsList
		modelsFlowWins.modelsFlow = modelsFlowConfirmation
		if got := formatHintInventory(modelsFlowWins.activeKeyHints(false)); !strings.Contains(got, "Cancel") {
			t.Fatalf("expected modelsFlowConfirmation hints to beat tooSmall, got %q", got)
		}

		// 5. serviceFlowApplying beats tooSmall.
		serviceApplyWins := modelAtSize(20, 8)
		serviceApplyWins.screen = screenService
		serviceApplyWins.serviceFlow = serviceFlowApplying
		if got := formatHintInventory(serviceApplyWins.activeKeyHints(false)); !strings.Contains(got, "Interrupt") {
			t.Fatalf("expected serviceFlowApplying hints to beat tooSmall, got %q", got)
		}

		// 6. platformCommandActive beats tooSmall.
		platformCmdWins := modelAtSize(20, 8)
		platformCmdWins.screen = screenPlatformDetail
		platformCmdWins.platformFlow = platformFlowApplying
		if got := formatHintInventory(platformCmdWins.activeKeyHints(false)); !strings.Contains(got, "Interrupt") {
			t.Fatalf("expected active platform command hints to beat tooSmall, got %q", got)
		}

		// 7. apiKeyFlow != List beats tooSmall.
		apiKeyFlowWins := modelAtSize(20, 8)
		apiKeyFlowWins.screen = screenAPIKeys
		apiKeyFlowWins.apiKeyFlow = apiKeyFlowCreateInput
		if got := formatHintInventory(apiKeyFlowWins.activeKeyHints(false)); !strings.Contains(got, "Type") || !strings.Contains(got, "Cancel") {
			t.Fatalf("expected apiKeyFlowCreateInput hints to beat tooSmall, got %q", got)
		}
	})

	t.Run("too_small_root_and_subscreen_exact_slices", func(t *testing.T) {
		rootSmall := modelAtSize(20, 8)
		if got, want := formatHintInventory(rootSmall.activeKeyHints(true)), "q:Quit:Quit:true"; got != want {
			t.Fatalf("tooSmall root hints = %q, want %q", got, want)
		}

		subSmall := modelAtSize(20, 8)
		subSmall.screen = screenAPIKeys
		if got, want := formatHintInventory(subSmall.activeKeyHints(true)), "q:Back:Back:true"; got != want {
			t.Fatalf("tooSmall subscreen hints = %q, want %q", got, want)
		}
	})

	t.Run("normal_flow_early_returns_and_help_visible_differences", func(t *testing.T) {
		platPlan := modelAtSize(96, 28)
		platPlan.screen = screenPlatformDetail
		platPlan.platformFlow = platformFlowPlan
		if got := formatHintInventory(platPlan.activeKeyHints(false)); !strings.Contains(got, "Continue") || strings.Contains(got, "?:Help") {
			t.Fatalf("expected platformFlowPlan early hints without shared suffix, got %q", got)
		}
		platPlan.helpVisible = true
		if got := platPlan.activeKeyHints(false); len(got) != 0 {
			t.Fatalf("expected platformFlowKeyHints under helpVisible to be nil, got %+v", got)
		}

		svcConfirm := modelAtSize(96, 28)
		svcConfirm.screen = screenService
		svcConfirm.serviceFlow = serviceFlowConfirmation
		if got, want := formatHintInventory(svcConfirm.activeKeyHints(false)), "↑/↓:Choose:Choose cancel or confirm:false | Enter:Select:Select the highlighted choice:false | Esc:Cancel:Cancel and return to the main menu:false | q:Back:Cancel and return to the main menu:true"; got != want {
			t.Fatalf("serviceFlowConfirmation hints = %q, want %q", got, want)
		}
		svcConfirm.helpVisible = true
		if got := svcConfirm.activeKeyHints(false); len(got) != 0 {
			t.Fatalf("expected serviceFlowKeyHints under helpVisible to be nil, got %+v", got)
		}

		accConfirm := modelAtSize(96, 28)
		accConfirm.screen = screenAccountDetail
		accConfirm.accountFlow = accountFlowConfirmation
		if got := formatHintInventory(accConfirm.activeKeyHints(false)); !strings.Contains(got, "Enter:Select") || strings.Contains(got, "?:Help") {
			t.Fatalf("expected accountFlowConfirmation early hints without shared suffix, got %q", got)
		}
		accConfirm.helpVisible = true
		if got := accConfirm.activeKeyHints(false); len(got) != 0 {
			t.Fatalf("expected accountFlowKeyHints under helpVisible to be nil, got %+v", got)
		}

		// quota and models flow hints return hints even when helpVisible is true.
		quotaConfirm := modelAtSize(96, 28)
		quotaConfirm.screen = screenQuota
		quotaConfirm.quotaFlow = quotaFlowConfirmation
		quotaConfirm.helpVisible = true
		if got := formatHintInventory(quotaConfirm.activeKeyHints(false)); !strings.Contains(got, "Select") {
			t.Fatalf("expected quotaFlowKeyHints to stay populated under helpVisible, got %q", got)
		}
	})

	t.Run("main_screens_focus_toggle_scroll_and_shared_suffix_inventory", func(t *testing.T) {
		rootWide := modelAtSize(96, 28)
		if got, want := formatHintInventory(rootWide.activeKeyHints(false)), "Enter:Open:Open Add Account:false | ↑/w:Up:Select the previous menu item:false | ↓/s:Down:Select the next menu item:false | ?:Help:Open contextual help:false | q:Quit:Quit:true"; got != want {
			t.Fatalf("root wide hints = %q, want %q", got, want)
		}

		// Narrow root with helpVisible enables Tab focus toggle between Context and Menu.
		rootNarrowHelp := modelAtSize(50, 28)
		rootNarrowHelp.helpVisible = true
		rootNarrowHelp.focus = focusRail
		if got := formatHintInventory(rootNarrowHelp.activeKeyHints(false)); !strings.HasSuffix(got, "Tab:Context:Focus context:false") || strings.Contains(got, "?:Help") || strings.Contains(got, "q:Quit") {
			t.Fatalf("root narrow help focusRail hints = %q", got)
		}
		rootNarrowHelp.focus = focusContext
		if got := formatHintInventory(rootNarrowHelp.activeKeyHints(true)); !strings.Contains(got, "Scroll") || !strings.HasSuffix(got, "Tab:Menu:Focus menu:false") {
			t.Fatalf("root narrow help focusContext hints = %q", got)
		}

		// Wide root keeps Tab disabled while normalRootPanel holds, and enables Tab on help only when scrollable.
		rootWideHelp := modelAtSize(96, 28)
		rootWideHelp.helpVisible = true
		if got := formatHintInventory(rootWideHelp.activeKeyHints(false)); strings.Contains(got, "Tab:") {
			t.Fatalf("expected non-scrollable wide root help not to show Tab toggle, got %q", got)
		}
		if got, want := formatHintInventory(rootWideHelp.activeKeyHints(true)), "Enter:Open:Open Add Account:false | ↑/w:Up:Select the previous menu item:false | ↓/s:Down:Select the next menu item:false | Tab:Context:Focus context:false"; got != want {
			t.Fatalf("root wide scrollable help hints = %q, want %q", got, want)
		}
		rootWideHelp.focus = focusContext
		if got := formatHintInventory(rootWideHelp.activeKeyHints(true)); !strings.Contains(got, "Tab:Menu:Focus menu:false") {
			t.Fatalf("root wide scrollable help focusContext hints = %q", got)
		}

		// Subscreen systemAbout keeps Tab disabled even when scrollable because rootMenuVisible is false.
		sysAbout := modelAtSize(96, 28)
		sysAbout.screen = screenSystemDetail
		sysAbout.systemSelection = int(systemAbout)
		if got, want := formatHintInventory(sysAbout.activeKeyHints(false)), "↑/w:Up:Select the previous menu item:false | ↓/s:Down:Select the next menu item:false | ?:Help:Open contextual help:false | Esc:Back:Back:false | q:Back:Back:true"; got != want {
			t.Fatalf("systemAbout non-scrollable hints = %q, want %q", got, want)
		}
		if got := formatHintInventory(sysAbout.activeKeyHints(true)); strings.Contains(got, "Tab:") {
			t.Fatalf("expected subscreen not to expose Tab focus toggle, got %q", got)
		}

		sysContinue := modelAtSize(96, 28)
		sysContinue.screen = screenSystemDetail
		sysContinue.systemSelection = int(systemContinueSetup)
		sysContinue.setupReadiness = setupReadinessFact{state: systemReady}
		if got := formatHintInventory(sysContinue.activeKeyHints(false)); !strings.Contains(got, "Enter:") || !strings.HasSuffix(got, "?:Help:Open contextual help:false | Esc:Back:Back:false | q:Back:Back:true") {
			t.Fatalf("systemContinueSetup hints = %q", got)
		}

		sysList := modelAtSize(96, 28)
		sysList.screen = screenSystemList
		if got := formatHintInventory(sysList.activeKeyHints(false)); !strings.Contains(got, "Enter:Open") || !strings.HasSuffix(got, "?:Help:Open contextual help:false | Esc:Back:Back:false | q:Back:Back:true") {
			t.Fatalf("systemList hints = %q", got)
		}

		quotaReadyModel := modelAtSize(96, 28)
		quotaReadyModel.screen = screenQuota
		quotaReadyModel.quota = quotaFact{state: quotaReady}
		if got, want := formatHintInventory(quotaReadyModel.activeKeyHints(false)), "Enter:Review:Review Refresh All:false | ↑/w:Up:Select the previous menu item:false | ↓/s:Down:Select the next menu item:false | ?:Help:Open contextual help:false | Esc:Back:Back:false | q:Back:Back:true"; got != want {
			t.Fatalf("quotaReady hints = %q, want %q", got, want)
		}
		quotaLoadingModel := modelAtSize(96, 28)
		quotaLoadingModel.screen = screenQuota
		quotaLoadingModel.quota = quotaFact{state: quotaLoading}
		if got := formatHintInventory(quotaLoadingModel.activeKeyHints(false)); strings.Contains(got, "Enter:Review") {
			t.Fatalf("expected quotaLoading hints to omit Enter:Review, got %q", got)
		}

		modelsBrowse := modelAtSize(96, 28)
		modelsBrowse.screen = screenModelsList
		modelsBrowse.models = modelsFact{state: modelsReady, rows: []ModelRow{testValidModelRow()}}
		if got := formatHintInventory(modelsBrowse.activeKeyHints(false)); !strings.Contains(got, "/:Search") || !strings.Contains(got, "Esc:Back") {
			t.Fatalf("expected modelsBrowse hints with search and shared back, got %q", got)
		}

		accReadyList := modelAtSize(96, 28)
		accReadyList.screen = screenAccountsList
		accReadyList.accounts = accountsFact{state: accountsReady, rows: []AccountRow{testValidAccountRow()}}
		if got, want := formatHintInventory(accReadyList.activeKeyHints(false)), "Enter:Details:Open account details:false | r:Reload:Reload accounts:false | ↑/w:Up:Select the previous account:false | ↓/s:Down:Select the next account:false | ?:Help:Open contextual help:false | Esc:Back:Back:false | q:Back:Back:true"; got != want {
			t.Fatalf("ready accounts list hints = %q, want %q", got, want)
		}
		accEmptyList := modelAtSize(96, 28)
		accEmptyList.screen = screenAccountsList
		accEmptyList.accounts = accountsFact{state: accountsEmpty}
		if got := formatHintInventory(accEmptyList.activeKeyHints(false)); strings.Contains(got, "Enter:Details") || !strings.Contains(got, "r:Reload:Reload accounts:false") {
			t.Fatalf("expected empty accounts list to omit Enter:Details and include r:Reload, got %q", got)
		}
		accUnavailableList := modelAtSize(96, 28)
		accUnavailableList.screen = screenAccountsList
		accUnavailableList.accounts = accountsFact{state: accountsUnavailable}
		if got := formatHintInventory(accUnavailableList.activeKeyHints(false)); strings.Contains(got, "Enter:Details") || !strings.Contains(got, "r:Reload:Reload accounts:false") {
			t.Fatalf("expected unavailable accounts list to omit Enter:Details and include r:Reload, got %q", got)
		}

		accDetail := modelAtSize(96, 28)
		accDetail.screen = screenAccountDetail
		accDetail.accounts = accReadyList.accounts
		if got := formatHintInventory(accDetail.activeKeyHints(false)); !strings.Contains(got, "r:Reload:Reload service availability:false") || !strings.Contains(got, "?:Help") || !strings.Contains(got, "q:Back") {
			t.Fatalf("expected accountDetail hints with r:Reload and shared suffix, got %q", got)
		}

		platReadyList := modelAtSize(96, 28)
		platReadyList.screen = screenPlatforms
		platReadyList.platforms = platformsFact{
			state: platformsReady,
			rows:  []PlatformRow{testValidPlatformRow(PlatformPresenceAbsent, PlatformEndpointAbsent)},
		}
		if got, want := formatHintInventory(platReadyList.activeKeyHints(false)), "Enter:Details:Open platform details:false | ?:Help:Open contextual help:false | Esc:Back:Back:false | q:Back:Back:true"; got != want {
			t.Fatalf("ready platforms hints = %q, want %q", got, want)
		}
		platEmptyList := modelAtSize(96, 28)
		platEmptyList.screen = screenPlatforms
		platEmptyList.platforms = platformsFact{state: platformsEmpty}
		if got := formatHintInventory(platEmptyList.activeKeyHints(false)); strings.Contains(got, "Enter:Details") {
			t.Fatalf("expected empty platforms to omit Enter:Details, got %q", got)
		}

		apiKeysReadyModel := modelAtSize(96, 28)
		apiKeysReadyModel.screen = screenAPIKeys
		apiKeysReadyModel.apiKeys = apiKeysFact{
			state: apiKeysReady,
			rows:  []APIKeyRow{{KeyID: "k1", Name: "first", CreatedAt: "2026-01-01"}},
		}
		if got := formatHintInventory(apiKeysReadyModel.activeKeyHints(false)); !strings.Contains(got, "c:Create") || !strings.Contains(got, "d:Delete") {
			t.Fatalf("expected apiKeys hints to include Create and Delete, got %q", got)
		}

		platDetail := modelAtSize(96, 28)
		platDetail.screen = screenPlatformDetail
		platDetail.platforms = platReadyList.platforms
		if got := formatHintInventory(platDetail.activeKeyHints(false)); !strings.Contains(got, "Enter:") || !strings.Contains(got, "Esc:Back") {
			t.Fatalf("expected platformDetail hints with shared suffix, got %q", got)
		}

		svcDetail := modelAtSize(96, 28)
		svcDetail.screen = screenService
		svcDetail.service = serviceFact{state: factReady, status: ServiceStatusRunning}
		if got := formatHintInventory(svcDetail.activeKeyHints(false)); !strings.Contains(got, "Enter:") || !strings.Contains(got, "Esc:Back") {
			t.Fatalf("expected serviceDetail hints with shared suffix, got %q", got)
		}
	})
}
