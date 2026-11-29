package tui

import (
	"fmt"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
)

func TestResizeKeepsSelectableRowsAndActionsInViewport(t *testing.T) {
	for _, scene := range []string{"accounts_list", "account_detail", "models_list", "platforms_list", "platform_detail", "service", "system_list", "setup", "continue_setup", "account_confirm", "models_confirm", "quota_confirm", "platform_confirm", "service_confirm", "key_confirm"} {
		for _, notice := range []string{"", "v1.0.1-rc.1"} {
			t.Run(scene+"/"+notice, func(t *testing.T) {
				current := resizeSelectionModel(t, scene)
				current.notice = updateNoticeFact{state: factReady, version: notice}
				current = current.normalized()
				selected := *current.contextPresentation().selectedLine
				assertResizedSelection(t, current, selected)
				for _, size := range [][2]int{{54, 14}, {48, 14}, {72, 20}, {40, 12}, {54, 14}, {120, 36}} {
					before := current
					current = updateModel(t, current, tea.WindowSizeMsg{Width: size[0], Height: size[1]})
					if current.selection != before.selection || current.accountSelection != before.accountSelection ||
						current.accountActionSelection != before.accountActionSelection || current.modelSelection != before.modelSelection ||
						current.platformSelection != before.platformSelection || current.platformActionSelection != before.platformActionSelection ||
						current.serviceActionSelection != before.serviceActionSelection {
						t.Fatal("resize changed a selection")
					}
					assertRenderBounds(t, current.View().Content, size[0], size[1])
					if current.layout.Mode != layoutTooSmall {
						assertResizedSelection(t, current, selected)
					}
				}
			})
		}
	}
}

func resizeSelectionModel(t *testing.T, scene string) model {
	t.Helper()
	base := scene
	if strings.HasSuffix(scene, "_confirm") {
		base = map[string]string{"account_confirm": "account_detail", "models_confirm": "models_list", "quota_confirm": "quota", "platform_confirm": "platform_detail", "service_confirm": "service", "key_confirm": "api_keys"}[scene]
	}
	if scene == "setup" || scene == "continue_setup" {
		base = "add_account"
	}
	current := screenGoldenModel(t, base, 120, 36)
	switch scene {
	case "accounts_list":
		for index := 0; index < 24; index++ {
			current.accounts.rows = append(current.accounts.rows, testAccountRow(fmt.Sprint("sentinel-", index), "provider", "kind", true))
		}
		current.accountSelection = 23
	case "account_detail":
		row, _ := current.selectedAccountRow()
		for index, action := range current.currentAccountActions(row) {
			if action.enabled {
				current.accountActionSelection = index
			}
		}
	case "models_list":
		for index := 0; index < 24; index++ {
			current.models.rows = append(current.models.rows, testModelRow("sentinel-host", "provider", fmt.Sprint("sentinel-", index), "Sentinel"))
		}
		current.modelsRefreshSelected = false
		current.modelSelection = 23
	case "platforms_list":
		for index := 0; index < 24; index++ {
			row := current.platforms.rows[0]
			row.PlatformID = fmt.Sprint("sentinel-", index)
			current.platforms.rows = append(current.platforms.rows, row)
		}
		current.platformSelection = 23
	case "platform_detail":
		row, _ := current.selectedPlatformRow()
		current.platformActionSelection = len(platformActions(row)) - 1
	case "service":
		current.serviceActionSelection = len(serviceActions(current.service)) - 1
	case "system_list":
		current.systemSelection = len(current.systemItems()) - 1
	case "setup":
		current.setupProviderSelection = len(current.header.AccountSetup.AccountSetupProviders()) - 1
	case "continue_setup":
		current.setupFlow = setupFlowNone
		current.screen = screenSystemDetail
		current.setupReadiness = setupReadinessFact{state: systemReady}
		current.systemSelection = len(current.systemItems()) - 1
		current.continueSetupSelection = 2
	case "account_confirm":
		current.accountFlow = accountFlowConfirmation
		current.accountPendingAction = AccountActionDelete
		current.accountConfirmationSelection = 1
	case "models_confirm":
		current.modelsFlow = modelsFlowConfirmation
		current.modelsConfirmationSelection = 1
	case "quota_confirm":
		current.quotaFlow = quotaFlowConfirmation
		current.quotaConfirmationSelection = 1
	case "platform_confirm":
		current.platformFlow = platformFlowConfirmation
		current.platformPendingAction = PlatformActionRemove
		current.platformConfirmationSelection = 1
	case "service_confirm":
		current.serviceFlow = serviceFlowConfirmation
		current.serviceConfirmationSelection = 1
	case "key_confirm":
		current.apiKeyFlow = apiKeyFlowDeleteConfirm
		current.apiKeyDeleteConfirmationSelection = 1
	}
	current = current.normalized()
	if current.contextPresentation().selectedLine == nil {
		t.Fatalf("%s fixture has no selection", scene)
	}
	return current
}

func assertResizedSelection(t *testing.T, current model, expected int) {
	t.Helper()
	presentation := current.contextPresentation()
	if presentation.selectedLine == nil || *presentation.selectedLine != expected {
		t.Fatalf("selection line changed: %+v, expected %d", presentation.selectedLine, expected)
	}
	viewport := current.contextViewport()
	if expected < viewport.Offset || expected >= viewport.Offset+viewport.Height {
		t.Fatalf("%dx%d selection %d outside viewport %+v", current.layout.Width, current.layout.Height, expected, viewport)
	}
	visible := stripRenderStyles(current.View().Content)
	if !strings.Contains(visible, presentation.lines[expected]) {
		t.Fatalf("selected row missing: %q", presentation.lines[expected])
	}
}

func TestResizePreservesManualScrollOnHelpAndReadOnlyText(t *testing.T) {
	for _, scene := range []string{"help", "diagnostics"} {
		current := screenGoldenModel(t, scene, 54, 14)
		if scene == "diagnostics" {
			for range 16 {
				current.diagnostics.report.Groups[0].Checks = append(current.diagnostics.report.Groups[0].Checks, DiagnosticsCheck{Message: "Sentinel check is available.", Status: "ok", Code: "sentinel_check"})
			}
		}
		current.contextOffset = current.contextViewport().MaxOffset
		before := current.contextOffset
		if before == 0 {
			t.Fatalf("%s fixture is not scrollable", scene)
		}
		current = updateModel(t, current, tea.WindowSizeMsg{Width: 48, Height: 14})
		if current.contextOffset != before {
			t.Fatalf("%s resize reset manual scroll", scene)
		}
	}
	current := resizeSelectionModel(t, "account_detail")
	current = updateModel(t, current, tea.WindowSizeMsg{Width: 54, Height: 14})
	current.contextOffset = 0
	current = current.normalized()
	if current.contextOffset != 0 {
		t.Fatal("ordinary normalization followed the selected action")
	}
}
