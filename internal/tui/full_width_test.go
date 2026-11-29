package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
)

func TestRootKeepsSplitLayoutAndEverySubScreenUsesFullWidth(t *testing.T) {
	rows := make([]ModelRow, 24)
	for index := range rows {
		rows[index] = testModelRow(
			"host-model",
			"provider-model",
			"upstream-model",
			"Model "+strings.Repeat("x", index+1),
		)
	}
	accounts := []AccountRow{
		testAccountRow("account-a", "google-gemini", "personal", true),
		testAccountRow("account-b", "google-gemini", "personal", false),
		testAccountRow("account-c", "google-gemini", "personal", true),
	}

	type screenCase struct {
		name               string
		rootSelection      int
		configure          func(*model)
		helpEnabled        bool
		escapeInert        bool
		escapeToList       bool
		escapeClearsSearch bool
	}
	cases := []screenCase{
		{
			name: "quota", rootSelection: 3, helpEnabled: true,
			configure: func(current *model) {
				current.screen = screenQuota
				current.quota = quotaFact{state: quotaLoading}
			},
		},
		{
			name: "models list", rootSelection: 2, helpEnabled: true,
			configure: func(current *model) {
				current.screen = screenModelsList
				current.models = modelsFact{state: modelsReady, rows: rows}
			},
		},
		{
			name: "models search", rootSelection: 2, escapeClearsSearch: true,
			configure: func(current *model) {
				current.screen = screenModelsList
				current.models = modelsFact{state: modelsReady, rows: rows}
				current.modelsSearch = true
				current.modelsQuery = "model"
			},
		},
		{
			name: "model detail", rootSelection: 2, helpEnabled: true,
			configure: func(current *model) {
				current.screen = screenModelDetail
				current.models = modelsFact{state: modelsReady, rows: rows}
			},
		},
		{
			name: "api keys", rootSelection: 5, helpEnabled: true,
			configure: func(current *model) {
				current.screen = screenAPIKeys
				current.apiKeys = apiKeysFact{
					state: apiKeysReady,
					rows: []APIKeyRow{
						{KeyID: "key-1", Name: "Default Key", CreatedAt: "2026-01-01T00:00:00Z"},
					},
				}
			},
		},
		{
			name: "platforms", rootSelection: 4, helpEnabled: true,
			configure: func(current *model) {
				current.screen = screenPlatforms
				current.platforms = platformsFact{
					state: platformsReady,
					rows: []PlatformRow{testPlatformRow(
						PlatformInspectionReady,
						PlatformPresencePresent,
						PlatformEndpointVisible,
					)},
				}
			},
		},
		{
			name:          "platform detail",
			rootSelection: 4,
			helpEnabled:   true,
			escapeToList:  true,
			configure: func(current *model) {
				current.screen = screenPlatformDetail
				current.platforms = platformsFact{
					state: platformsReady,
					rows: []PlatformRow{testPlatformRow(
						PlatformInspectionReady,
						PlatformPresencePresent,
						PlatformEndpointVisible,
					)},
				}
			},
		},
		{
			name: "service", rootSelection: 6, helpEnabled: true,
			configure: func(current *model) {
				current.screen = screenService
				current.service = serviceFact{
					state:  factReady,
					status: ServiceStatusRunning,
				}
			},
		},
		{
			name: "system list", rootSelection: 7, helpEnabled: true,
			configure: func(current *model) {
				current.screen = screenSystemList
			},
		},
		{
			name: "diagnostics", rootSelection: 7, helpEnabled: true,
			configure: func(current *model) {
				current.screen = screenSystemDetail
				current.systemSelection = int(systemDiagnostics)
				current.diagnostics = diagnosticsFact{state: systemLoading}
			},
		},
		{
			name: "gateway status", rootSelection: 7, helpEnabled: true,
			configure: func(current *model) {
				current.screen = screenSystemDetail
				current.systemSelection = int(systemGatewayStatus)
				current.gatewayStatus = gatewayStatusFact{state: systemLoading}
			},
		},
		{
			name: "about", rootSelection: 7, helpEnabled: true,
			configure: func(current *model) {
				current.screen = screenSystemDetail
				current.systemSelection = int(systemAbout)
			},
		},
		{
			name: "accounts list", rootSelection: 1, helpEnabled: true,
			configure: func(current *model) {
				current.screen = screenAccountsList
				current.accounts = accountsFact{state: accountsReady, rows: accounts}
			},
		},
		{
			name: "account detail", rootSelection: 1, helpEnabled: true,
			configure: func(current *model) {
				configureAccountScreen(current, accounts, accountFlowDetail)
			},
		},
		{
			name: "account confirmation", rootSelection: 1, helpEnabled: true,
			configure: func(current *model) {
				configureAccountScreen(current, accounts, accountFlowConfirmation)
			},
		},
		{
			name: "account applying", rootSelection: 1, escapeInert: true,
			configure: func(current *model) {
				configureAccountScreen(current, accounts, accountFlowApplying)
			},
		},
		{
			name: "account result", rootSelection: 1, helpEnabled: true,
			configure: func(current *model) {
				configureAccountScreen(current, accounts, accountFlowResult)
				current.accountResult = accountResultCancelled
			},
		},
	}
	for flow := setupFlowProvider; flow <= setupFlowResult; flow++ {
		flow := flow
		cases = append(cases, screenCase{
			name:          "account setup " + setupFlowName(flow),
			rootSelection: 0,
			helpEnabled:   flow != setupFlowInput,
			configure: func(current *model) {
				current.setupFlow = flow
				current.setupAuthorizationContext =
					"Authorizing: Google Gemini · Personal"
				current.setupPresentationText = "https://example.invalid/authorize"
				current.setupInputPrompt = "Paste authorization input."
				current.setupPendingOutcome = AccountSetupUnavailable
			},
		})
	}
	cases = append(cases, screenCase{
		name:          "account re-authentication authorization",
		rootSelection: 1,
		helpEnabled:   true,
		configure: func(current *model) {
			current.setupFlow = setupFlowPresentation
			current.setupAuthorizationContext =
				"Authorizing: Google Gemini · Personal · " +
					accounts[0].AccountID
			current.setupPresentationText =
				"https://example.invalid/authorize"
		},
	})

	for _, size := range [][2]int{
		{120, 36}, {96, 28}, {72, 20}, {54, 14}, {40, 12},
	} {
		for _, test := range cases {
			t.Run(renderSizeName(size[0], size[1])+"/"+test.name, func(t *testing.T) {
				current := modelAtSize(size[0], size[1])
				current.selection = test.rootSelection
				assertRootBodyGeometry(t, current)
				test.configure(&current)
				current.contextOffset = 8
				current = current.normalized()

				if current.layout.Mode == layoutTooSmall {
					assertPaneWidthSums(t, current.layout)
				} else {
					assertFullWidthBodyGeometry(t, current.layout)
					assertNoActionRail(t, current)
				}
				assertFixedShellFrame(t, current, size[0], size[1])

				beforeView := current.View().Content
				beforeFocus := current.focus
				beforeOffset := current.contextOffset
				beforeLayout := current.layout
				current = updateModel(t, current, keyCode(tea.KeyTab))
				if current.View().Content != beforeView ||
					current.focus != beforeFocus ||
					current.contextOffset != beforeOffset ||
					current.layout != beforeLayout {
					t.Fatal("Tab changed a single-panel sub-screen")
				}
				footer := stripRenderStyles(renderFooter(
					current.keyHints(current.contextViewport().Scrollable),
					current.layout.Width,
					current.styles,
				))
				if strings.Contains(footer, "Tab") {
					t.Fatalf("single-panel footer advertised Tab: %q", footer)
				}

				if test.helpEnabled && current.layout.Mode != layoutTooSmall {
					help := updateModel(t, current, keyText("?"))
					if !help.helpVisible {
						t.Fatal("supported contextual help did not open")
					}
					help.contextOffset = 4
					help = help.normalized()
					assertFullWidthBodyGeometry(t, help.layout)
					assertFixedShellFrame(t, help, size[0], size[1])
					qClosed := updateModel(t, help, keyText("q"))
					if qClosed.helpVisible || qClosed.rootMenuVisible() {
						t.Fatal("q did not close help before leaving the sub-screen")
					}
					help = updateModel(t, help, keyCode(tea.KeyEscape))
					if help.helpVisible || help.rootMenuVisible() {
						t.Fatal("Esc did not close help before leaving the sub-screen")
					}
				}

				if test.escapeInert {
					afterEscape := updateModel(t, current, keyCode(tea.KeyEscape))
					if afterEscape.View().Content != current.View().Content ||
						afterEscape.rootMenuVisible() {
						t.Fatal("Esc changed an in-flight account action")
					}
					return
				}
				current = updateModel(t, current, keyCode(tea.KeyEscape))
				if test.escapeClearsSearch {
					if current.screen != screenModelsList || current.modelsSearch ||
						current.modelsQuery != "" {
						t.Fatalf(
							"Esc search state: screen=%d search=%t query=%q",
							current.screen,
							current.modelsSearch,
							current.modelsQuery,
						)
					}
					current = updateModel(t, current, keyCode(tea.KeyEscape))
				}
				if test.escapeToList {
					expectedFocus := focusContext
					if current.layout.Mode == layoutTooSmall {
						expectedFocus = focusRail
					}
					expectedScreen := screenPlatforms
					if current.screen != expectedScreen ||
						current.selection != test.rootSelection ||
						current.focus != expectedFocus {
						t.Fatalf(
							"Esc parent state: screen=%d selection=%d focus=%d",
							current.screen,
							current.selection,
							current.focus,
						)
					}
					if current.layout.Mode == layoutTooSmall {
						assertPaneWidthSums(t, current.layout)
					} else {
						assertFullWidthBodyGeometry(t, current.layout)
						assertNoActionRail(t, current)
					}
					assertShellFrame(
						t,
						current.View().Content,
						size[0],
						size[1],
					)
					current = updateModel(t, current, keyCode(tea.KeyEscape))
				}
				if !current.rootMenuVisible() || current.selection != test.rootSelection ||
					current.focus != focusRail {
					t.Fatalf(
						"Esc root state: screen=%d setup=%d selection=%d focus=%d",
						current.screen,
						current.setupFlow,
						current.selection,
						current.focus,
					)
				}
				assertRootBodyGeometry(t, current)
				assertShellFrame(t, current.View().Content, size[0], size[1])
			})
		}
	}
}

func configureAccountScreen(
	current *model,
	accounts []AccountRow,
	flow accountFlowState,
) {
	current.screen = screenAccountDetail
	current.accounts = accountsFact{state: accountsReady, rows: accounts}
	current.accountFlow = flow
	current.accountPendingAction = AccountActionDelete
	current.accountTargetID = accounts[0].AccountID
}

func assertRootBodyGeometry(t *testing.T, current model) {
	t.Helper()
	if !current.rootMenuVisible() {
		t.Fatal("test state is not the root main menu")
	}
	assertPaneWidthSums(t, current.layout)
	if current.layout.Mode != layoutTooSmall {
		body := shellBody(current)
		if strings.Count(body, "Exit") != 1 {
			t.Fatalf("root action rail is not visible exactly once: %q", body)
		}
	}
}

func assertNoActionRail(t *testing.T, current model) {
	t.Helper()
	if strings.Contains(shellBody(current), "Exit") {
		t.Fatalf("sub-screen rendered the root action rail: %q", shellBody(current))
	}
}

func assertFixedShellFrame(t *testing.T, current model, width, height int) {
	t.Helper()
	rendered := current.View().Content
	assertRenderBounds(t, rendered, width, height)
	lines := strings.Split(rendered, "\n")
	if len(lines) != height || !strings.Contains(lines[0], productName) ||
		!strings.Contains(lines[1], "API") {
		t.Fatalf("fixed shell frame is incomplete at %dx%d", width, height)
	}
	if current.layout.FooterHeight > 0 &&
		strings.TrimSpace(stripRenderStyles(lines[len(lines)-1])) == "" {
		t.Fatalf("fixed footer is empty at %dx%d", width, height)
	}
}

func shellBody(current model) string {
	lines := strings.Split(current.View().Content, "\n")
	start := current.layout.HeaderHeight
	end := min(start+current.layout.BodyHeight, len(lines))
	return strings.Join(lines[start:end], "\n")
}

func setupFlowName(flow setupFlowState) string {
	switch flow {
	case setupFlowProvider:
		return "provider"
	case setupFlowKind:
		return "kind"
	case setupFlowStarting:
		return "starting"
	case setupFlowPresentation:
		return "authorization"
	case setupFlowInput:
		return "input"
	case setupFlowJoining:
		return "joining"
	case setupFlowResult:
		return "result"
	default:
		return "unknown"
	}
}
