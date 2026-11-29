package tui

import (
	"context"
	"errors"
	"fmt"
	"github.com/charmbracelet/colorprofile"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

// retiredKindToken is assembled at run time so the policy scan below can forbid the
// retired account-kind literal in TUI sources without carrying it verbatim.
const retiredKindToken = "busi" + "ness"

func testAccountRow(
	accountID, providerID, kind string,
	enabled bool,
) AccountRow {
	return AccountRow{
		AccountID:       accountID,
		ProviderID:      providerID,
		Kind:            kind,
		Enabled:         enabled,
		Authentication:  "ready",
		Setup:           "ready",
		ActivationReady: enabled,
	}
}

func TestAccountsListPreservesOrderAndShowsReadableStatus(t *testing.T) {
	rows := []AccountRow{
		testAccountRow("account-z", "provider-z", "kind-z", true),
		testAccountRow("account-a", "provider-a", "kind-a", false),
	}
	presentation := accountsListPresentation(
		accountsFact{state: accountsReady, rows: rows},
		0,
		120,
	)
	if len(presentation.lines) != 2 ||
		presentation.lines[0] != "provider-z · Enabled" ||
		presentation.lines[1] != "provider-a · Disabled" {
		t.Fatalf("account rows were reordered or altered: %#v", presentation.lines)
	}
	if presentation.lineStatuses[0] != statusSuccess ||
		presentation.lineStatuses[1] != statusIdle {
		t.Fatalf("account semantic colors missing: %#v", presentation.lineStatuses)
	}
}

func TestAccountsListReadinessPrecedenceAndCollisionIdentity(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		for _, auth := range []string{"ready", "action_required"} {
			for _, setup := range []string{"ready", "action_required"} {
				t.Run(fmt.Sprintf("%t/%s/%s", enabled, auth, setup), func(t *testing.T) {
					row := testAccountRow("sentinel-id", "Provider-ID", "Kind-ID", enabled)
					row.DisplayLabel, row.Authentication, row.Setup = "Work", auth, setup
					row.ActivationReady = false // This fact must not choose the list status.
					want, role, warning := "Enabled", statusSuccess, false
					if !enabled {
						want, role = "Disabled", statusIdle
					} else if auth == "action_required" {
						want, role, warning = "Needs sign-in", statusWarning, true
					} else if setup == "action_required" {
						want, role, warning = "Needs setup", statusWarning, true
					}
					p := accountsListPresentation(accountsFact{state: accountsReady, rows: []AccountRow{row}}, 0, 120)
					if p.lines[0] != "Work · Provider-ID · "+want || p.lineStatuses[0] != role || p.lineWarningMarkers[0] != warning {
						t.Fatalf("row=%q status=%v triangle=%t", p.lines[0], p.lineStatuses[0], p.lineWarningMarkers[0])
					}
					detail := accountDetailPresentation(row, nil, 0)
					if detail.lineStatuses[2] != accountSemanticStatus(enabled) || len(detail.lineWarningMarkers) != 0 {
						t.Fatal("list readiness changed detail status or markers")
					}
				})
			}
		}
	}
	rows := []AccountRow{testAccountRow("alpha-id", "p", "k", true), testAccountRow("beta-id", "p", "k", true), testAccountRow("ready-id", "p", "k", true)}
	rows[0].Authentication, rows[1].Authentication = "action_required", "action_required"
	p := accountsListPresentation(accountsFact{state: accountsReady, rows: rows}, 1, 120)
	if !strings.Contains(p.lines[0], "alpha-id") || !strings.Contains(p.lines[1], "beta-id") || strings.Contains(p.lines[2], "ready-id") {
		t.Fatalf("resulting-status collision identity: %#v", p.lines)
	}
	current := modelAtSize(54, 14)
	current.screen, current.accounts, current.accountSelection = screenAccountsList, accountsFact{state: accountsReady, rows: rows}, 1
	current = updateModel(t, current, tea.KeyPressMsg{Code: tea.KeyEnter})
	row, ok := current.selectedAccountRow()
	if !ok || row.AccountID != "beta-id" || current.screen != screenAccountDetail || current.contextOffset != 0 {
		t.Fatal("readiness presentation changed the selected account or detail transition")
	}
}

func TestAccountsAttentionActualViewKeepsFullStatusAndSelectionStyle(t *testing.T) {
	for _, size := range [][2]int{{120, 36}, {80, 24}, {54, 14}, {48, 14}} {
		for _, profile := range []colorprofile.Profile{colorprofile.TrueColor, colorprofile.ANSI256, colorprofile.ANSI, colorprofile.Ascii, colorprofile.NoTTY} {
			for _, dark := range []bool{false, true} {
				for _, known := range []bool{false, true} {
					for _, color := range []bool{false, true} {
						t.Run(fmt.Sprintf("%dx%d/%s/dark=%t/known=%t/color=%t", size[0], size[1], profile, dark, known, color), func(t *testing.T) {
							rows := []AccountRow{testAccountRow("alpha-sentinel-id", "Provider", "Kind", true), testAccountRow("beta-sentinel-id", "Provider", "Kind", true), testAccountRow("setup-id", "Provider", "Kind", true), testAccountRow("disabled-id", "Provider", "Kind", false)}
							for i := range rows {
								rows[i].DisplayLabel = "界\u200d\u202e" + strings.Repeat("long", 30)
							}
							rows[0].Authentication, rows[1].Authentication, rows[2].Setup = "action_required", "action_required", "action_required"
							rows[3].Authentication, rows[3].Setup = "action_required", "action_required"
							current := modelAtSize(size[0], size[1])
							current.screen, current.accounts = screenAccountsList, accountsFact{state: accountsReady, rows: rows}
							current = current.normalized()
							plain := profile == colorprofile.NoTTY
							current.styles = newStyleSheet(dark, color && profile != colorprofile.Ascii, plain, profile, known)
							content := current.View().Content
							assertRenderBounds(t, content, size[0], size[1])
							text := stripRenderStyles(content)
							if strings.Count(text, "▲") != 3 || !strings.Contains(text, "Needs setup") || strings.Count(text, "Needs sign-in") != 2 || !strings.Contains(text, "Disabled") || !strings.Contains(text, "alph") || !strings.Contains(text, "beta") {
								t.Fatalf("status/ID clipped: %q", text)
							}
							if strings.ContainsAny(text, "\u200d\u202e") || strings.Contains(text, "[31m") {
								t.Fatal("untrusted display text escaped sanitization")
							}
							for _, line := range strings.Split(content, "\n") {
								if strings.Contains(line, "alph") {
									marker := strings.Index(line, "▲")
									if marker < 0 || (!plain && !testSGRAttribute(line[marker+len("▲"):], "1")) || (plain && !strings.Contains(line, "[selected]")) {
										t.Fatalf("warning reset erased selection: %q", line)
									}
								}
							}
						})
					}
				}
			}
		}
	}
}

func TestAccountsListMeasuresColumnsAcrossTheVisibleScreen(t *testing.T) {
	rows := []AccountRow{
		testAccountRow("account-a", "p", "short", true),
		testAccountRow("account-b", "provider-with-width", "longer-kind", false),
	}
	wide := accountsListPresentation(
		accountsFact{state: accountsReady, rows: rows},
		0,
		100,
	).lines
	assertAlignedColumnStarts(t, wide)

	for _, width := range []int{52, 32} {
		lines := accountsListPresentation(
			accountsFact{state: accountsReady, rows: rows},
			0,
			width,
		).lines
		for _, line := range lines {
			if got := lipgloss.Width(line); got > width {
				t.Fatalf("account line width = %d, want <= %d: %q", got, width, line)
			}
		}
	}
}

func TestAccountsListAddsAccountIDOnlyToExactTextCollisions(t *testing.T) {
	rows := []AccountRow{
		testAccountRow("account-a", "google-gemini", "personal", true),
		testAccountRow("account-b", "google-gemini", "personal", true),
		testAccountRow("account-c", "google-gemini", "other-kind", true),
		testAccountRow("account-d", "google-gemini", "personal", false),
		testAccountRow("account-e", "google-gemini", "other-kind", false),
		testAccountRow("account-f", "google-gemini", "other-kind", false),
	}
	rows[0].DisplayLabel = "Work"
	rows[1].DisplayLabel = "Work"
	rows[2].DisplayLabel = "Work"
	presentation := accountsListPresentation(
		accountsFact{state: accountsReady, rows: rows},
		0,
		120,
	)
	wantFacts := [][]string{
		{"Work", "google-gemini", "account-a", "Enabled"},
		{"Work", "google-gemini", "account-b", "Enabled"},
		{"Work", "google-gemini", "account-c", "Enabled"},
		{"google-gemini", "account-d", "Disabled"},
		{"google-gemini", "account-e", "Disabled"},
		{"google-gemini", "account-f", "Disabled"},
	}
	if len(presentation.lines) != len(wantFacts) {
		t.Fatalf("collision-resolved rows = %#v", presentation.lines)
	}
	wantProviderColumn := displayColumnStart(presentation.lines[0], "google-gemini")
	wantStatusColumn := displayColumnStart(presentation.lines[0], "Enabled")
	for index, facts := range wantFacts {
		for _, fact := range facts {
			if !strings.Contains(presentation.lines[index], fact) {
				t.Fatalf("row %d omitted %q: %q", index, fact, presentation.lines[index])
			}
		}
		if strings.Count(presentation.lines[index], "account-") != 1 {
			t.Fatalf("row %d must have exactly one collision identity: %q", index, presentation.lines[index])
		}
		status := "Enabled"
		if index >= 3 {
			status = "Disabled"
		}
		if providerColumn := displayColumnStart(presentation.lines[index], "google-gemini"); providerColumn != wantProviderColumn {
			t.Fatalf("row %d provider column = %d, want %d: %q", index, providerColumn, wantProviderColumn, presentation.lines[index])
		}
		if statusColumn := displayColumnStart(presentation.lines[index], status); statusColumn != wantStatusColumn {
			t.Fatalf("row %d status column = %d, want %d: %q", index, statusColumn, wantStatusColumn, presentation.lines[index])
		}
	}
}

func displayColumnStart(line, value string) int {
	index := strings.Index(line, value)
	if index < 0 {
		return -1
	}
	return lipgloss.Width(line[:index])
}

func TestAccountsListAndDetailShowOptionalDisplayLabel(t *testing.T) {
	row := testAccountRow("account-id", "google-gemini", "personal", true)
	row.DisplayLabel = "Work"
	line := accountsListPresentation(
		accountsFact{state: accountsReady, rows: []AccountRow{row}},
		0,
		120,
	).lines[0]
	if line != "Work · google-gemini · Enabled" {
		t.Fatalf("account label list line = %q", line)
	}
	detail := strings.Join(
		accountDetailPresentation(
			row,
			accountActions(row, activationAvailabilityFact{}, false, false),
			0,
		).lines,
		"\n",
	)
	if !strings.Contains(detail, "Account ID: account-id") ||
		!strings.Contains(detail, "Label: Work") {
		t.Fatalf("account label detail = %q", detail)
	}

	row.DisplayLabel = ""
	line = accountsListPresentation(
		accountsFact{state: accountsReady, rows: []AccountRow{row}},
		0,
		120,
	).lines[0]
	detail = strings.Join(
		accountDetailPresentation(
			row,
			accountActions(row, activationAvailabilityFact{}, false, false),
			0,
		).lines,
		"\n",
	)
	if line != "google-gemini · Enabled" ||
		strings.Contains(line, "account-id") ||
		strings.Contains(detail, "Label:") {
		t.Fatalf("missing account label produced a placeholder: %q / %q", line, detail)
	}
}

func TestAccountCollisionTruncationKeepsDistinctAccountIDSegments(t *testing.T) {
	rows := []AccountRow{
		testAccountRow("alpha-account-"+strings.Repeat("a", 80), "google-gemini", "personal", true),
		testAccountRow("beta-account-"+strings.Repeat("b", 80), "google-gemini", "personal", true),
	}
	for index := range rows {
		rows[index].DisplayLabel =
			"person-" + strings.Repeat("e", 80) + "@example.invalid"
	}
	lines := accountsListPresentation(
		accountsFact{state: accountsReady, rows: rows},
		0,
		48,
	).lines
	if len(lines) != 2 || lines[0] == lines[1] ||
		!strings.Contains(lines[0], "alpha-") ||
		!strings.Contains(lines[1], "beta-") ||
		lipgloss.Width(lines[0]) > 48 ||
		lipgloss.Width(lines[1]) > 48 {
		t.Fatalf("truncated collision rows = %#v", lines)
	}
}

func TestAccountDetailShowsFactsAndStateAwareActions(t *testing.T) {
	row := testAccountRow("account", "provider", "kind", false)
	detail := accountDetailPresentation(
		row,
		accountActions(row, activationAvailabilityFact{}, false, false),
		0,
	)
	rendered := strings.Join(detail.lines, "\n")
	for _, fact := range []string{
		"Account ID: account",
		"Provider: provider",
		"Account kind: kind",
		"Status: Disabled",
		"Sign-in: Ready",
		"Setup: Ready",
		"Enable",
		"Prefer — Account needs sign-in or setup.",
		"Sign In Again — This build cannot authorize accounts.",
		"Refresh Models — Not available for this provider.",
		"Delete",
	} {
		if !strings.Contains(rendered, fact) {
			t.Fatalf("detail fact %q missing: %q", fact, rendered)
		}
	}
	if strings.Contains(rendered, "\nDisable\n") ||
		strings.Contains(rendered, "Preferred for supported models") {
		t.Fatalf("detail exposed mutually exclusive or premature text: %q", rendered)
	}

	// When the build has bound profiles (reauthenticateAvailable=true), Sign In Again
	// is enabled and carries no build-unavailable reason.
	boundActions := accountActions(row, activationAvailabilityFact{}, false, true)
	boundDetail := accountDetailPresentation(row, boundActions, 0)
	boundRendered := strings.Join(boundDetail.lines, "\n")
	if boundActions[2].action != AccountActionReauthenticate || !boundActions[2].enabled || boundActions[2].reason != "" {
		t.Fatalf("bound Sign In Again action = %+v", boundActions[2])
	}
	if !strings.Contains(boundRendered, "\nSign In Again\n") ||
		strings.Contains(boundRendered, "This build cannot authorize accounts.") {
		t.Fatalf("bound detail unexpectedly reported build-unavailable reason: %q", boundRendered)
	}
}

func TestAccountsNavigationListDetailAndEscapeToMainMenu(t *testing.T) {
	reader := &headerAccountsStub{rows: []AccountRow{
		testAccountRow("account-a", "provider", "kind", true),
		testAccountRow("account-b", "provider", "kind", false),
	}}
	availabilityStub := &headerActivationAvailabilityStub{
		availability: ActivationAvailability{
			GatewayServing:  true,
			ManagementReady: true,
		},
	}
	current := modelAtSize(96, 28)
	current.header.Accounts = reader
	current.header.ActivationAvailability = availabilityStub
	current.selection = 1

	updated, command := current.Update(keyCode(tea.KeyEnter))
	current = updated.(model)
	if command == nil || current.screen != screenAccountsList ||
		current.accounts.state != accountsLoading {
		t.Fatalf("Manage Accounts did not open loading state: %#v", current)
	}
	batch, ok := command().(tea.BatchMsg)
	if !ok {
		t.Fatalf("expected batch command, got %T", command())
	}
	for _, cmd := range batch {
		if cmd != nil {
			current = updateModel(t, current, cmd())
		}
	}
	if current.accounts.state != accountsReady || reader.calls != 1 {
		t.Fatalf("accounts did not load: %#v calls=%d", current.accounts, reader.calls)
	}
	current = updateModel(t, current, keyText("s"))
	if current.accountSelection != 1 {
		t.Fatalf("account selection = %d, want 1", current.accountSelection)
	}
	current = updateModel(t, current, keyCode(tea.KeyEnter))
	if current.screen != screenAccountDetail {
		t.Fatal("Enter did not open account detail")
	}
	if strings.Contains(
		stripRenderStyles(current.View().Content),
		"Preferred for supported models",
	) {
		t.Fatal("account detail exposed premature preference explanation")
	}
	current = updateModel(t, current, keyCode(tea.KeyEscape))
	if current.screen != screenRoot || current.selection != 1 {
		t.Fatalf(
			"detail Esc did not return to Manage Accounts root entry: screen=%d selection=%d",
			current.screen,
			current.selection,
		)
	}
}

func TestAccountActionMatrixAndFooterAdvertiseOnlyWorkingSelection(t *testing.T) {
	disabled := testAccountRow("disabled", "provider", "kind", false)
	enabled := testAccountRow("enabled", "provider", "kind", true)
	for _, test := range []struct {
		row          AccountRow
		want         string
		notWant      string
		availability activationAvailabilityFact
		prefer       string
	}{
		{
			row: disabled, want: "\nEnable\n", notWant: "\nDisable\n",
			availability: activationAvailabilityFact{
				state:           activationAvailabilityReady,
				gatewayServing:  true,
				managementReady: true,
			},
			prefer: "Prefer — Account needs sign-in or setup.",
		},
		{
			row: enabled, want: "\nDisable\n", notWant: "\nEnable\n",
			availability: activationAvailabilityFact{
				state:           activationAvailabilityReady,
				gatewayServing:  false,
				managementReady: true,
			},
			prefer: "Prefer — Start the service first.",
		},
	} {
		current := modelAtSize(96, 28)
		current.screen = screenAccountDetail
		current.accounts = accountsFact{
			state: accountsReady,
			rows:  []AccountRow{test.row},
		}
		current.activationAvailability = test.availability
		current = current.normalized()
		rendered := "\n" + strings.Join(
			current.contextPresentation().lines,
			"\n",
		) + "\n"
		if !strings.Contains(rendered, test.want) ||
			strings.Contains(rendered, test.notWant) ||
			!strings.Contains(rendered, test.prefer) {
			t.Fatalf("action matrix = %q", rendered)
		}
		footer := stripRenderStyles(renderFooter(
			current.keyHints(current.contextViewport().Scrollable),
			current.layout.Width,
			current.styles,
		))
		if !strings.Contains(footer, "Enter Select") {
			t.Fatalf("working toggle not advertised: %q", footer)
		}
		for _, action := range []string{
			"Sign In Again", "Refresh Models", "Delete",
		} {
			if strings.Contains(footer, action) {
				t.Fatalf("footer advertised disabled action %q: %q", action, footer)
			}
		}
	}
	readyRow := testAccountRow("account", "provider", "kind", true)
	notReadyRow := testAccountRow("account", "provider", "kind", false)
	notReadyRow.ActivationReady = false

	// Tier 1: !row.ActivationReady -> "Account needs sign-in or setup."
	tier1 := accountActions(notReadyRow, activationAvailabilityFact{
		state:           activationAvailabilityReady,
		gatewayServing:  true,
		managementReady: true,
	}, false, false)
	if tier1[1].enabled || tier1[1].reason != "Account needs sign-in or setup." {
		t.Fatalf("tier 1 Prefer = %#v", tier1[1])
	}

	// Tier 2: notLoaded/loading -> "Checking service status…"
	tier2NotLoaded := accountActions(readyRow, activationAvailabilityFact{
		state: activationAvailabilityNotLoaded,
	}, false, false)
	if tier2NotLoaded[1].enabled || tier2NotLoaded[1].reason != "Checking service status…" {
		t.Fatalf("tier 2 notLoaded Prefer = %#v", tier2NotLoaded[1])
	}
	tier2Loading := accountActions(readyRow, activationAvailabilityFact{
		state: activationAvailabilityLoading,
	}, false, false)
	if tier2Loading[1].enabled || tier2Loading[1].reason != "Checking service status…" {
		t.Fatalf("tier 2 loading Prefer = %#v", tier2Loading[1])
	}

	// Tier 3: unavailable -> "Service status could not be checked."
	tier3 := accountActions(readyRow, activationAvailabilityFact{
		state: activationAvailabilityUnavailable,
	}, false, false)
	if tier3[1].enabled || tier3[1].reason != "Service status could not be checked." {
		t.Fatalf("tier 3 Prefer = %#v", tier3[1])
	}

	// Tier 4: ready + serving=false -> "Start the service first."
	tier4 := accountActions(readyRow, activationAvailabilityFact{
		state:           activationAvailabilityReady,
		gatewayServing:  false,
		managementReady: true,
	}, false, false)
	if tier4[1].enabled || tier4[1].reason != "Start the service first." {
		t.Fatalf("tier 4 Prefer = %#v", tier4[1])
	}

	// Tier 5: ready + serving=true + management=false -> "Local service access is unavailable."
	tier5 := accountActions(readyRow, activationAvailabilityFact{
		state:           activationAvailabilityReady,
		gatewayServing:  true,
		managementReady: false,
	}, false, false)
	if tier5[1].enabled || tier5[1].reason != "Local service access is unavailable." {
		t.Fatalf("tier 5 Prefer = %#v", tier5[1])
	}

	// Tier 6: ready + serving=true + management=true -> enabled, reason=""
	tier6 := accountActions(readyRow, activationAvailabilityFact{
		state:           activationAvailabilityReady,
		gatewayServing:  true,
		managementReady: true,
	}, false, false)
	if !tier6[1].enabled || tier6[1].reason != "" {
		t.Fatalf("tier 6 Prefer = %#v", tier6[1])
	}
}

func TestAccountActionsShowPlanInSafeDefaultConfirmation(t *testing.T) {
	tests := []struct {
		name      string
		row       AccountRow
		selection int
		plan      string
	}{
		{
			name: "enable",
			row:  testAccountRow("account", "provider", "kind", false),
			plan: "Confirm: Enable this account.",
		},
		{
			name: "disable",
			row:  testAccountRow("account", "provider", "kind", true),
			plan: "Confirm: Disable this account.",
		},
		{
			name:      "prefer",
			row:       testAccountRow("account", "provider", "kind", true),
			selection: 1,
			plan:      "Confirm: Prefer this account for supported models.",
		},
		{
			name:      "refresh models",
			row:       testAccountRow("account", "provider", "kind", true),
			selection: 3,
			plan:      "Confirm: Refresh models for this account.",
		},
		{
			name:      "delete",
			row:       testAccountRow("account", "provider", "kind", true),
			selection: 4,
			plan:      "Confirm: Delete this local account.",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			executor := &headerAccountActionsStub{
				capabilities: AccountActionCapabilities{
					RefreshModels: true,
				},
			}
			current := accountDetailModel(test.row, executor)
			current.accountActionSelection = test.selection
			current = updateModel(t, current, keyCode(tea.KeyEnter))
			if current.accountFlow != accountFlowConfirmation ||
				current.accountConfirmationSelection != 0 ||
				executor.calls != 0 {
				t.Fatalf("confirmation is not safe-default: %#v", current)
			}
			plan := strings.Join(current.contextPresentation().lines, "\n")
			if !strings.Contains(plan, test.plan) ||
				!strings.Contains(plan, "Account: account") ||
				strings.Contains(plan, "credential=") ||
				strings.Contains(plan, "/private/") {
				t.Fatalf("unsafe or incorrect plan: %q", plan)
			}
			current = updateModel(t, current, keyCode(tea.KeyEnter))
			if current.accountFlow != accountFlowResult ||
				current.accountResult != accountResultCancelled ||
				executor.calls != 0 {
				t.Fatalf("default cancel mutated account: %#v calls=%d", current, executor.calls)
			}
		})
	}
}

func TestAccountDisplayLabelNeverBecomesActionIdentity(t *testing.T) {
	rows := []AccountRow{
		testAccountRow("account-first", "google-gemini", "personal", false),
		testAccountRow("account-authoritative", "google-gemini", "personal", false),
	}
	for index := range rows {
		rows[index].DisplayLabel = "shared@example.invalid"
	}
	executor := &headerAccountActionsStub{}
	current := modelAtSize(96, 28)
	current.screen = screenAccountsList
	current.accounts = accountsFact{state: accountsReady, rows: rows}
	current.accountSelection = 1
	current.header.AccountActions = executor
	list := current.contextPresentation().lines
	if len(list) != 2 || list[0] == list[1] ||
		!strings.Contains(list[0], "account-fi") ||
		!strings.Contains(list[1], "account-au") {
		t.Fatalf("colliding labels did not expose account IDs: %#v", list)
	}
	current = updateModel(t, current, keyCode(tea.KeyEnter))
	current = updateModel(t, current, keyCode(tea.KeyEnter))
	current = updateModel(t, current, keyText("s"))
	updated, command := current.Update(keyCode(tea.KeyEnter))
	current = updated.(model)
	if command == nil || current.accountTargetID != "account-authoritative" {
		t.Fatalf("account action target = %q", current.accountTargetID)
	}
	_ = command().(accountActionMessage)
	if executor.calls != 1 ||
		executor.lastAccountID != "account-authoritative" {
		t.Fatalf(
			"account action used display label: calls=%d target=%q",
			executor.calls,
			executor.lastAccountID,
		)
	}
}

func TestAccountConfirmationEscReturnsToMainMenuWithoutMutation(t *testing.T) {
	executor := &headerAccountActionsStub{}
	row := testAccountRow("account", "provider", "kind", true)
	current := accountDetailModel(row, executor)
	current.activationAvailability = activationAvailabilityFact{
		state:          activationAvailabilityReady,
		gatewayServing: false,
	}
	current.service = serviceFact{
		state:  factReady,
		status: ServiceStatusInstalledNotRunning,
	}
	current = updateModel(t, current, keyText("s"))
	if current.accountActionSelection != 4 {
		t.Fatalf(
			"navigation selected disabled action or skipped Delete: %d",
			current.accountActionSelection,
		)
	}
	current = updateModel(t, current, keyCode(tea.KeyEnter))
	current = updateModel(t, current, keyCode(tea.KeyEscape))
	if current.screen != screenRoot || current.accountFlow != accountFlowDetail ||
		current.accountResult != accountResultNone || executor.calls != 0 {
		t.Fatalf(
			"Esc confirmation return: screen=%d flow=%d result=%d calls=%d",
			current.screen,
			current.accountFlow,
			current.accountResult,
			executor.calls,
		)
	}
}

func TestDeleteConfirmationCarriesMandatoryPlanAndIsSecretFree(t *testing.T) {
	row := testAccountRow("account-delete", "provider", "kind", true)
	actions := accountActions(row, activationAvailabilityFact{
		state:           activationAvailabilityReady,
		gatewayServing:  true,
		managementReady: true,
	}, false, false)
	plan := strings.Join(
		accountConfirmationPresentation(row, actions[4], 0).lines,
		"\n",
	)
	for _, required := range []string{
		"Account: account-delete",
		"The local account record and stored credential will be removed.",
		"Upstream provider access will not be revoked.",
		"This action cannot be undone.",
	} {
		if !strings.Contains(plan, required) {
			t.Fatalf("delete plan omitted %q: %q", required, plan)
		}
	}
	for _, forbidden := range []string{
		"credential=", "token", "/private/", "provider-body",
	} {
		if strings.Contains(plan, forbidden) {
			t.Fatalf("delete plan leaked %q: %q", forbidden, plan)
		}
	}
}

func TestOnlyReauthenticateUsesProviderAuthorization(t *testing.T) {
	for _, action := range []AccountAction{
		AccountActionEnable,
		AccountActionDisable,
		AccountActionPrefer,
		AccountActionDelete,
		AccountActionRefreshModels,
		AccountActionReauthenticate,
	} {
		want := action == AccountActionReauthenticate
		if got := accountActionUsesProviderAuthorization(action); got != want {
			t.Fatalf("action %d provider authorization = %t, want %t", action, got, want)
		}
	}
}

func TestDeleteSuccessReturnsToReloadedListAndClampsSelection(t *testing.T) {
	rows := []AccountRow{
		testAccountRow("account-a", "provider", "kind", true),
		testAccountRow("account-b", "provider", "kind", true),
		testAccountRow("account-c", "provider", "kind", true),
	}
	reader := &headerAccountsStub{rows: cloneAccountRows(rows)}
	executor := &headerAccountActionsStub{}
	executor.onExecute = func(action AccountAction, accountID string) {
		if action != AccountActionDelete || accountID != "account-c" {
			return
		}
		reader.rows = cloneAccountRows(reader.rows[:2])
	}
	current := modelAtSize(96, 28)
	current.screen = screenAccountDetail
	current.accounts = accountsFact{state: accountsReady, rows: rows}
	current.accountSelection = 2
	current.accountActionSelection = 4
	current.header.Accounts = reader
	current.header.AccountActions = executor
	current.service = serviceFact{state: factReady, status: ServiceStatusRunning}
	current = current.normalized()
	current = updateModel(t, current, keyCode(tea.KeyEnter))
	current = updateModel(t, current, keyText("s"))
	updated, command := current.Update(keyCode(tea.KeyEnter))
	current = updated.(model)
	updated, reload := current.Update(command().(accountActionMessage))
	current = updated.(model)
	if batch, ok := reload().(tea.BatchMsg); ok {
		for _, cmd := range batch {
			if cmd != nil {
				current = updateModel(t, current, cmd())
			}
		}
	} else {
		current = updateModel(t, current, reload().(accountsMessage))
	}
	if current.screen != screenAccountsList ||
		current.accountSelection != 1 ||
		executor.deleteCalls != 1 ||
		reader.calls != 1 ||
		len(current.accounts.rows) != 2 ||
		current.accounts.rows[0].AccountID != "account-a" ||
		current.accounts.rows[1].AccountID != "account-b" ||
		!strings.Contains(current.accountListNotice, "Account deleted") {
		t.Fatalf(
			"delete result = %#v calls=%d/%d",
			current,
			executor.deleteCalls,
			reader.calls,
		)
	}
}

func TestAccountActionSuccessReloadsCurrentFacts(t *testing.T) {
	row := testAccountRow("account", "provider", "kind", false)
	reader := &headerAccountsStub{rows: []AccountRow{row}}
	executor := &headerAccountActionsStub{}
	executor.onExecute = func(action AccountAction, _ string) {
		if action == AccountActionEnable {
			reader.rows[0].Enabled = true
			reader.rows[0].ActivationReady = true
		}
	}
	current := accountDetailModel(row, executor)
	current.header.Accounts = reader
	current = updateModel(t, current, keyCode(tea.KeyEnter))
	current = updateModel(t, current, keyText("s"))
	updated, command := current.Update(keyCode(tea.KeyEnter))
	current = updated.(model)
	if command == nil || current.accountFlow != accountFlowApplying {
		t.Fatalf("confirmed action did not start bounded command: %#v", current)
	}
	updated, reload := current.Update(command().(accountActionMessage))
	current = updated.(model)
	if reload == nil || current.accountResult != accountResultSuccess {
		t.Fatalf("successful action did not request reload: %#v", current)
	}
	if batch, ok := reload().(tea.BatchMsg); ok {
		for _, cmd := range batch {
			if cmd != nil {
				current = updateModel(t, current, cmd())
			}
		}
	} else {
		current = updateModel(t, current, reload().(accountsMessage))
	}
	if current.accountFlow != accountFlowResult ||
		current.accountResult != accountResultSuccess ||
		!current.accounts.rows[0].Enabled ||
		executor.enableCalls != 1 || reader.calls != 1 {
		t.Fatalf(
			"successful reload = %#v executor=%d reader=%d",
			current,
			executor.enableCalls,
			reader.calls,
		)
	}
}

func TestAccountActionFailuresStaySafeAndDistinct(t *testing.T) {
	tests := []struct {
		outcome AccountActionOutcome
		result  accountResultState
		text    string
	}{
		{
			AccountActionAccountUnavailable,
			accountResultAccountUnavailable,
			"Account change could not be completed.",
		},
		{
			AccountActionTransient,
			accountResultTransient,
			"temporary conflict",
		},
		{
			AccountActionRuntimeUnavailable,
			accountResultRuntimeUnavailable,
			"Local service is unavailable.",
		},
		{
			AccountActionRefreshUnavailable,
			accountResultModelsRefreshUnavailable,
			"Model refresh is unavailable.",
		},
		{AccountActionCompatibilityUpdateRequired, accountResultCompatibilityUpdateRequired, compatibilityUpdateGuidance},
	}
	for _, test := range tests {
		executor := &headerAccountActionsStub{outcome: test.outcome}
		current := accountDetailModel(
			testAccountRow("account", "provider", "kind", false),
			executor,
		)
		current.accountFlow = accountFlowApplying
		current.accountPendingAction = AccountActionEnable
		current.accountTargetID = "account"
		current = updateModel(t, current, accountActionMessage{
			action:  AccountActionEnable,
			outcome: test.outcome,
		})
		rendered := strings.Join(current.contextPresentation().lines, "\n")
		if current.accountResult != test.result ||
			!strings.Contains(rendered, test.text) ||
			strings.Contains(rendered, "SENTINEL") ||
			strings.Contains(rendered, "/private/") {
			t.Fatalf("safe result = %#v, %q", current, rendered)
		}
	}
}

func TestRefreshModelsRunsOnlyAfterExplicitConfirmation(t *testing.T) {
	executor := &headerAccountActionsStub{
		capabilities: AccountActionCapabilities{RefreshModels: true},
	}
	current := accountDetailModel(
		testAccountRow("account", "provider", "kind", true),
		executor,
	)
	if executor.refreshCalls != 0 {
		t.Fatalf("opening account detail refreshed models: %d", executor.refreshCalls)
	}
	current = updateModel(t, current, keyText("s"))
	current = updateModel(t, current, keyText("s"))
	if current.accountActionSelection != 3 {
		t.Fatalf("Refresh Models selection = %d", current.accountActionSelection)
	}
	current = updateModel(t, current, keyCode(tea.KeyEnter))
	if executor.refreshCalls != 0 ||
		current.accountFlow != accountFlowConfirmation {
		t.Fatalf(
			"pre-confirmation refresh calls=%d flow=%d",
			executor.refreshCalls,
			current.accountFlow,
		)
	}
	current = updateModel(t, current, keyText("s"))
	updated, command := current.Update(keyCode(tea.KeyEnter))
	current = updated.(model)
	if command == nil || executor.refreshCalls != 0 {
		t.Fatalf("explicit refresh did not return command: %#v", current)
	}
	updated, _ = current.Update(command().(accountActionMessage))
	current = updated.(model)
	if executor.refreshCalls != 1 {
		t.Fatalf("explicit refresh calls = %d", executor.refreshCalls)
	}
}

func TestAccountActionCommandIsBounded(t *testing.T) {
	executor := &blockingAccountActionExecutor{}
	message := executeAccountAction(
		executor,
		AccountActionEnable,
		"account",
		time.Millisecond,
	)().(accountActionMessage)
	if executor.calls != 1 ||
		message.outcome != AccountActionRuntimeUnavailable {
		t.Fatalf("bounded action = %#v calls=%d", message, executor.calls)
	}
}

type blockingAccountActionExecutor struct {
	calls int
}

func (executor *blockingAccountActionExecutor) ExecuteAccountAction(
	ctx context.Context,
	_ AccountAction,
	_ string,
) AccountActionOutcome {
	executor.calls++
	<-ctx.Done()
	return AccountActionRuntimeUnavailable
}

func (executor *blockingAccountActionExecutor) AccountActionCapabilities() AccountActionCapabilities {
	return AccountActionCapabilities{}
}

func accountDetailModel(
	row AccountRow,
	executor AccountActionExecutor,
) model {
	current := modelAtSize(96, 28)
	current.screen = screenAccountDetail
	current.accounts = accountsFact{
		state: accountsReady,
		rows:  []AccountRow{row},
	}
	current.header.AccountActions = executor
	current.activationAvailability = activationAvailabilityFact{
		state:           activationAvailabilityReady,
		gatewayServing:  true,
		managementReady: true,
	}
	current.service = serviceFact{
		state:  factReady,
		status: ServiceStatusRunning,
	}
	return current.normalized()
}

func TestAccountsStatesAndErrorRedaction(t *testing.T) {
	for _, state := range []struct {
		fact accountsFact
		text string
	}{
		{accountsFact{state: accountsLoading}, "Loading accounts…"},
		{accountsFact{state: accountsEmpty}, "No accounts are configured."},
		{accountsFact{state: accountsUnavailable}, "Accounts could not be read."},
	} {
		got := strings.Join(
			accountsListPresentation(state.fact, 0, 80).lines,
			"\n",
		)
		if got != state.text {
			t.Fatalf("state %d = %q, want %q", state.fact.state, got, state.text)
		}
	}

	reader := &headerAccountsStub{err: errors.New(
		"/private/state.json credential=secret provider-body " +
			"SENTINEL_ACCOUNT_LABEL@example.invalid",
	)}
	message := loadAccounts(reader, time.Second)().(accountsMessage)
	current := modelAtSize(96, 28)
	current.screen = screenAccountsList
	current.accounts = accountsFact{state: accountsLoading}
	current = updateModel(t, current, message)
	rendered := current.View().Content
	for _, forbidden := range []string{
		"state.json", "credential", "secret", "provider-body",
		"SENTINEL_ACCOUNT_LABEL",
	} {
		if strings.Contains(rendered, forbidden) {
			t.Fatalf("account read error leaked %q: %q", forbidden, rendered)
		}
	}
}

func TestAccountsLoadIsBoundedReadOnlyAndOnlyRunsOnOpen(t *testing.T) {
	blocked := &blockingAccountsReader{}
	if message := loadAccounts(
		blocked,
		time.Millisecond,
	)().(accountsMessage); message.ok {
		t.Fatal("timed-out account read reported success")
	}
	if blocked.calls != 1 {
		t.Fatalf("bounded account reads = %d", blocked.calls)
	}

	reader := &headerAccountsStub{}
	current := modelAtSize(96, 28)
	current.header.Accounts = reader
	current.selection = 1
	for range 2 {
		updated, command := current.Update(keyCode(tea.KeyEnter))
		current = updated.(model)
		if batch, ok := command().(tea.BatchMsg); ok {
			for _, cmd := range batch {
				if cmd != nil {
					current = updateModel(t, current, cmd())
				}
			}
		}
		current = updateModel(t, current, keyCode(tea.KeyEscape))
	}
	if reader.calls != 2 || reader.oauthCalls != 0 ||
		reader.networkCalls != 0 || reader.mutationCalls != 0 ||
		reader.credentialReads != 0 {
		t.Fatalf(
			"reads=%d oauth=%d network=%d mutation=%d credential=%d",
			reader.calls,
			reader.oauthCalls,
			reader.networkCalls,
			reader.mutationCalls,
			reader.credentialReads,
		)
	}
}

type blockingAccountsReader struct {
	calls int
}

func (reader *blockingAccountsReader) ReadAccounts(
	ctx context.Context,
) ([]AccountRow, error) {
	reader.calls++
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestAccountsPresentationOwnsNoProviderOrAccountKindRule(t *testing.T) {
	for _, name := range []string{
		"accounts.go", "model.go", "interaction.go", "render.go",
	} {
		content, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		for _, forbidden := range []string{
			"google-gemini", "\"personal\"", "\"" + retiredKindToken + "\"",
			"AccountKind", "PlatformID", "ManualInactive",
			"AuthenticationState", "SetupState", "SetupReason",
		} {
			if strings.Contains(string(content), forbidden) {
				t.Fatalf("%s contains policy token %q", name, forbidden)
			}
		}
	}
}

func TestAccountsSizeMatrixListDetailScrollAndHelpRemainBounded(t *testing.T) {
	rows := make([]AccountRow, 24)
	for index := range rows {
		rows[index] = testAccountRow(
			"account-"+strings.Repeat("x", index+1),
			"provider",
			"kind",
			index%2 == 0,
		)
		rows[index].DisplayLabel =
			"person-" + strings.Repeat("e", index+1) + "@example.invalid"
	}
	for _, size := range [][2]int{
		{120, 36}, {96, 28}, {72, 20}, {54, 14}, {40, 12},
	} {
		for _, profile := range []byte{0, 2, 1} {
			for _, screen := range []screenID{
				screenAccountsList,
				screenAccountDetail,
			} {
				current := modelAtSize(size[0], size[1])
				current = updateModel(t, current, colorProfileMessage(t, profile))
				current.screen = screen
				current.accounts = accountsFact{
					state: accountsReady,
					rows:  rows,
				}
				current.accountSelection = 18
				current.contextOffset = 8
				current = current.normalized()
				assertShellFrame(t, current.View().Content, size[0], size[1])
				if current.layout.Mode != layoutTooSmall {
					help := updateModel(t, current, keyText("?"))
					help.contextOffset = 3
					help = help.normalized()
					assertShellFrame(t, help.View().Content, size[0], size[1])
				}
			}
			for _, flow := range []accountFlowState{
				accountFlowConfirmation,
			} {
				current := modelAtSize(size[0], size[1])
				current = updateModel(t, current, colorProfileMessage(t, profile))
				current.screen = screenAccountDetail
				current.accounts = accountsFact{
					state: accountsReady,
					rows:  rows,
				}
				current.accountSelection = 18
				current.accountFlow = flow
				current.accountPendingAction = AccountActionDelete
				current.accountTargetID = rows[18].AccountID
				current.contextOffset = 8
				current = current.normalized()
				assertShellFrame(t, current.View().Content, size[0], size[1])
				if current.layout.Mode != layoutTooSmall {
					help := updateModel(t, current, keyText("?"))
					help.contextOffset = 2
					help = help.normalized()
					assertShellFrame(t, help.View().Content, size[0], size[1])
				}
			}
		}
	}
}

func TestAccountActionRequiredKeepsReauthenticationAvailable(t *testing.T) {
	row := testAccountRow("sentinel-old-account", "google-gemini", "personal", true)
	row.Authentication = "action_required"
	row.ActivationReady = false
	actions := accountActions(row, activationAvailabilityFact{}, true, true)
	found := false
	for _, action := range actions {
		if action.action == AccountActionReauthenticate {
			found = action.enabled
		}
	}
	if !found {
		t.Fatal("account needing authentication cannot reauthenticate")
	}
	presentation := accountDetailPresentation(row, actions, 0)
	if !strings.Contains(strings.Join(presentation.lines, "\n"), "Sign-in: Action required") {
		t.Fatal("account needing authentication appears ready")
	}
}

type capturingAccountsReader struct {
	rows       []AccountRow
	err        error
	calls      int
	ctx        context.Context
	deadline   time.Time
	hasDead    bool
	errInRead  error
	returnRows bool
}

func (reader *capturingAccountsReader) ReadAccounts(ctx context.Context) ([]AccountRow, error) {
	reader.calls++
	reader.ctx = ctx
	reader.deadline, reader.hasDead = ctx.Deadline()
	reader.errInRead = ctx.Err()
	if reader.returnRows {
		return reader.rows, reader.err
	}
	return nil, reader.err
}

func TestLoadAccountsContract(t *testing.T) {
	validA := testAccountRow("acc-1", "prov-a", "personal", true)
	validB := testAccountRow("acc-2", "prov-b", "personal", true)
	validC := testAccountRow("acc-3", "prov-c", "personal", false)
	invalid := validA
	invalid.Authentication = "bad"

	t.Run("nil_reader_and_non_positive_timeout", func(t *testing.T) {
		var typedNil *capturingAccountsReader
		for _, tc := range []struct {
			name    string
			reader  AccountsReader
			timeout time.Duration
		}{
			{"untyped_nil", nil, time.Second},
			{"typed_nil", typedNil, time.Second},
			{"zero_timeout", &capturingAccountsReader{rows: []AccountRow{validA}, returnRows: true}, 0},
			{"negative_timeout", &capturingAccountsReader{rows: []AccountRow{validA}, returnRows: true}, -time.Second},
		} {
			t.Run(tc.name, func(t *testing.T) {
				msg := loadAccounts(tc.reader, tc.timeout)()
				got, ok := msg.(accountsMessage)
				if !ok || got.ok || got.rows != nil {
					t.Fatalf("got %#v (type %T), want zero accountsMessage", msg, msg)
				}
				if r, isStub := tc.reader.(*capturingAccountsReader); isStub && r != nil && r.calls != 0 {
					t.Fatalf("reader was called %d times, want 0", r.calls)
				}
			})
		}
	})

	t.Run("read_error_even_with_rows", func(t *testing.T) {
		reader := &capturingAccountsReader{
			rows:       []AccountRow{validA},
			err:        errors.New("boom"),
			returnRows: true,
		}
		got := loadAccounts(reader, time.Second)().(accountsMessage)
		if got.ok || got.rows != nil || reader.calls != 1 {
			t.Fatalf("got %#v calls=%d, want zero accountsMessage", got, reader.calls)
		}
		if !errors.Is(reader.ctx.Err(), context.Canceled) {
			t.Fatalf("context not canceled on error return: %v", reader.ctx.Err())
		}
	})

	t.Run("invalid_rows_rejected_at_any_index", func(t *testing.T) {
		for _, badIdx := range []int{0, 1, 2} {
			rows := []AccountRow{validA, validB, validC}
			rows[badIdx] = invalid
			reader := &capturingAccountsReader{rows: rows, returnRows: true}
			got := loadAccounts(reader, time.Second)().(accountsMessage)
			if got.ok || got.rows != nil {
				t.Fatalf("badIdx=%d: got %#v, want zero accountsMessage", badIdx, got)
			}
			if !errors.Is(reader.ctx.Err(), context.Canceled) {
				t.Fatalf("badIdx=%d: context not canceled on return: %v", badIdx, reader.ctx.Err())
			}
		}
	})

	t.Run("empty_nil_and_empty_slice", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			rows []AccountRow
		}{
			{"nil_slice", nil},
			{"empty_slice", []AccountRow{}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				reader := &capturingAccountsReader{rows: tc.rows, returnRows: true}
				got := loadAccounts(reader, time.Second)().(accountsMessage)
				if !got.ok || len(got.rows) != 0 {
					t.Fatalf("got %#v, want ok=true with 0 rows", got)
				}
			})
		}
	})

	t.Run("valid_rows_copy_isolation_and_context_lifecycle", func(t *testing.T) {
		reader := &capturingAccountsReader{
			rows:       []AccountRow{validA, validB},
			returnRows: true,
		}
		timeout := 2 * time.Second
		before := time.Now()
		raw := loadAccounts(reader, timeout)()
		after := time.Now()

		got, ok := raw.(accountsMessage)
		if !ok || !got.ok || !reflect.DeepEqual(got.rows, []AccountRow{validA, validB}) {
			t.Fatalf("got %#v (type %T), want ok=true with copied rows", raw, raw)
		}
		if !reader.hasDead || reader.errInRead != nil {
			t.Fatalf("during read: hasDead=%t err=%v", reader.hasDead, reader.errInRead)
		}
		if reader.deadline.Before(before.Add(timeout)) || reader.deadline.After(after.Add(timeout)) {
			t.Fatalf("deadline %v outside [%v, %v]", reader.deadline, before.Add(timeout), after.Add(timeout))
		}
		if !errors.Is(reader.ctx.Err(), context.Canceled) {
			t.Fatalf("context after return: %v, want Canceled", reader.ctx.Err())
		}

		reader.rows[0].AccountID = "mutated-source"
		if got.rows[0].AccountID != "acc-1" {
			t.Fatalf("mutating source slice affected message rows: %q", got.rows[0].AccountID)
		}
		got.rows[1].AccountID = "mutated-msg"
		if reader.rows[1].AccountID != "acc-2" {
			t.Fatalf("mutating message rows affected source slice: %q", reader.rows[1].AccountID)
		}
	})
}

func TestUpdateAccountsKeySelectionContract(t *testing.T) {
	makeRows := func(n int) []AccountRow {
		rows := make([]AccountRow, n)
		for i := range rows {
			rows[i] = testAccountRow(fmt.Sprintf("acc-%02d", i), "prov", "personal", true)
		}
		return rows
	}

	t.Run("all_keys_across_start_middle_end", func(t *testing.T) {
		rows := makeRows(30)
		// 54x14 gives contextHeight() == 8 on screenAccountsList.
		base := modelAtSize(54, 14)
		base.screen = screenAccountsList
		base.accounts = accountsFact{state: accountsReady, rows: rows}
		if got := base.contextHeight(); got != 8 {
			t.Fatalf("assumed contextHeight = %d, want 8", got)
		}

		for _, tc := range []struct {
			name    string
			start   int
			msg     tea.KeyPressMsg
			wantSel int
		}{
			{"start_up", 0, keyCode(tea.KeyUp), 0},
			{"start_w", 0, keyText("w"), 0},
			{"start_down", 0, keyCode(tea.KeyDown), 1},
			{"start_s", 0, keyText("s"), 1},
			{"start_pgup", 0, keyCode(tea.KeyPgUp), 0},
			{"start_pgdown", 0, keyCode(tea.KeyPgDown), 8},
			{"start_home", 0, keyCode(tea.KeyHome), 0},
			{"start_end", 0, keyCode(tea.KeyEnd), 29},
			{"mid_up", 12, keyCode(tea.KeyUp), 11},
			{"mid_w", 12, keyText("w"), 11},
			{"mid_down", 12, keyCode(tea.KeyDown), 13},
			{"mid_s", 12, keyText("s"), 13},
			{"mid_pgup", 12, keyCode(tea.KeyPgUp), 4},
			{"mid_pgdown", 12, keyCode(tea.KeyPgDown), 20},
			{"mid_home", 12, keyCode(tea.KeyHome), 0},
			{"mid_end", 12, keyCode(tea.KeyEnd), 29},
			{"end_up", 29, keyCode(tea.KeyUp), 28},
			{"end_w", 29, keyText("w"), 28},
			{"end_down", 29, keyCode(tea.KeyDown), 29},
			{"end_s", 29, keyText("s"), 29},
			{"end_pgup", 29, keyCode(tea.KeyPgUp), 21},
			{"end_pgdown", 29, keyCode(tea.KeyPgDown), 29},
			{"end_home", 29, keyCode(tea.KeyHome), 0},
			{"end_end", 29, keyCode(tea.KeyEnd), 29},
		} {
			t.Run(tc.name, func(t *testing.T) {
				m := base
				m.accountSelection = tc.start
				next, cmd := m.updateAccountsKey(tc.msg)
				got := next.(model)
				if cmd != nil || got.accountSelection != tc.wantSel {
					t.Fatalf("sel=%d cmd=%v, want sel=%d cmd=nil", got.accountSelection, cmd, tc.wantSel)
				}
			})
		}
	})

	t.Run("single_row_and_empty_clamp", func(t *testing.T) {
		m := modelAtSize(54, 14)
		m.screen = screenAccountsList
		m.accounts = accountsFact{state: accountsReady, rows: makeRows(1)}
		for _, msg := range []tea.KeyPressMsg{
			keyCode(tea.KeyUp), keyText("w"), keyCode(tea.KeyDown), keyText("s"),
			keyCode(tea.KeyPgUp), keyCode(tea.KeyPgDown), keyCode(tea.KeyHome), keyCode(tea.KeyEnd),
		} {
			next, cmd := m.updateAccountsKey(msg)
			if cmd != nil || next.(model).accountSelection != 0 {
				t.Fatalf("single row %v -> sel=%d cmd=%v", msg, next.(model).accountSelection, cmd)
			}
		}

		mEmpty := modelAtSize(54, 14)
		mEmpty.screen = screenAccountsList
		mEmpty.accounts = accountsFact{state: accountsReady}
		next, cmd := mEmpty.updateAccountsKey(keyCode(tea.KeyDown))
		if cmd != nil || next.(model).accountSelection != 0 || next.(model).contextOffset != 0 {
			t.Fatalf("empty list sel=%d offset=%d", next.(model).accountSelection, next.(model).contextOffset)
		}

		mClamp := modelAtSize(54, 14)
		mClamp.screen = screenAccountsList
		mClamp.accounts = accountsFact{state: accountsReady, rows: makeRows(5)}
		mClamp.accountSelection = -4
		nextLow, _ := mClamp.updateAccountsKey(keyCode(tea.KeyUp))
		if nextLow.(model).accountSelection != 0 {
			t.Fatalf("low clamp = %d, want 0", nextLow.(model).accountSelection)
		}
		mClamp.accountSelection = 99
		nextHigh, _ := mClamp.updateAccountsKey(keyCode(tea.KeyDown))
		if nextHigh.(model).accountSelection != 4 {
			t.Fatalf("high clamp = %d, want 4", nextHigh.(model).accountSelection)
		}
	})

	t.Run("page_height_zero_one_and_large", func(t *testing.T) {
		rows := makeRows(10)
		mZero := modelAtSize(96, 28)
		mZero.screen = screenAccountsList
		mZero.accounts = accountsFact{state: accountsReady, rows: rows}
		mZero.layout.BodyHeight = 1 // contextHeight() == 0
		mZero.accountSelection = 2
		if got := mZero.contextHeight(); got != 0 {
			t.Fatalf("got height %d, want 0", got)
		}
		nextDown, _ := mZero.updateAccountsKey(keyCode(tea.KeyPgDown))
		if nextDown.(model).accountSelection != 3 {
			t.Fatalf("height=0 PgDown = %d, want 3", nextDown.(model).accountSelection)
		}
		nextUp, _ := mZero.updateAccountsKey(keyCode(tea.KeyPgUp))
		if nextUp.(model).accountSelection != 1 {
			t.Fatalf("height=0 PgUp = %d, want 1", nextUp.(model).accountSelection)
		}

		mOne := mZero
		mOne.layout.BodyHeight = 2 // contextHeight() == 1
		if got := mOne.contextHeight(); got != 1 {
			t.Fatalf("got height %d, want 1", got)
		}
		nextDown, _ = mOne.updateAccountsKey(keyCode(tea.KeyPgDown))
		if nextDown.(model).accountSelection != 3 {
			t.Fatalf("height=1 PgDown = %d, want 3", nextDown.(model).accountSelection)
		}
		nextUp, _ = mOne.updateAccountsKey(keyCode(tea.KeyPgUp))
		if nextUp.(model).accountSelection != 1 {
			t.Fatalf("height=1 PgUp = %d, want 1", nextUp.(model).accountSelection)
		}

		mLarge := modelAtSize(96, 28) // contextHeight() == 23 > 10
		mLarge.screen = screenAccountsList
		mLarge.accounts = accountsFact{state: accountsReady, rows: rows}
		mLarge.accountSelection = 4
		nextDown, _ = mLarge.updateAccountsKey(keyCode(tea.KeyPgDown))
		if nextDown.(model).accountSelection != 9 {
			t.Fatalf("large PgDown = %d, want 9", nextDown.(model).accountSelection)
		}
		nextUp, _ = mLarge.updateAccountsKey(keyCode(tea.KeyPgUp))
		if nextUp.(model).accountSelection != 0 {
			t.Fatalf("large PgUp = %d, want 0", nextUp.(model).accountSelection)
		}
	})

	t.Run("unchanged_selection_skips_ensure_visible_and_unknown_key_skips_normalize", func(t *testing.T) {
		rows := makeRows(30)
		m := modelAtSize(54, 14)
		m.screen = screenAccountsList
		m.accounts = accountsFact{state: accountsReady, rows: rows}
		m.accountSelection = 0
		m.contextOffset = 5
		stillTop, cmd := m.updateAccountsKey(keyCode(tea.KeyUp))
		if cmd != nil || stillTop.(model).accountSelection != 0 || stillTop.(model).contextOffset != 5 {
			t.Fatalf("unchanged top called ensureVisible: sel=%d offset=%d", stillTop.(model).accountSelection, stillTop.(model).contextOffset)
		}

		mMoved := m
		mMoved.accountSelection = 1
		mMoved.contextOffset = 5
		movedTop, _ := mMoved.updateAccountsKey(keyCode(tea.KeyUp))
		if movedTop.(model).accountSelection != 0 || movedTop.(model).contextOffset != 0 {
			t.Fatalf("changed top did not call ensureVisible: sel=%d offset=%d", movedTop.(model).accountSelection, movedTop.(model).contextOffset)
		}

		mEnd := m
		mEnd.accountSelection = 29
		mEnd.contextOffset = 5
		stillEnd, _ := mEnd.updateAccountsKey(keyCode(tea.KeyDown))
		if stillEnd.(model).accountSelection != 29 || stillEnd.(model).contextOffset != 5 {
			t.Fatalf("unchanged end called ensureVisible: sel=%d offset=%d", stillEnd.(model).accountSelection, stillEnd.(model).contextOffset)
		}

		mUnrec := modelAtSize(96, 28)
		mUnrec.screen = screenAccountsList
		mUnrec.accounts = accountsFact{state: accountsReady, rows: makeRows(2)}
		mUnrec.selection = 99
		mUnrec.focus = focusRail
		mUnrec.contextOffset = 7
		unrec, cmd := mUnrec.updateAccountsKey(keyText("x"))
		gotUnrec := unrec.(model)
		if cmd != nil || gotUnrec.selection != 99 || gotUnrec.focus != focusRail || gotUnrec.contextOffset != 7 {
			t.Fatalf("unrecognized key normalized model: sel=%d focus=%d offset=%d", gotUnrec.selection, gotUnrec.focus, gotUnrec.contextOffset)
		}
		normed, _ := mUnrec.updateAccountsKey(keyCode(tea.KeyUp))
		gotNorm := normed.(model)
		if gotNorm.selection == 99 || gotNorm.focus != focusContext || gotNorm.contextOffset != 0 {
			t.Fatalf("recognized key did not normalize model: sel=%d focus=%d offset=%d", gotNorm.selection, gotNorm.focus, gotNorm.contextOffset)
		}
	})
}

func TestAccountActionInterruptCancelsAndJoinsBeforeQuit(t *testing.T) {
	started := make(chan struct{})
	cancelled := make(chan struct{})
	finished := make(chan struct{})
	executor := &blockingAccountActionExecutorHook{
		onExecute: func(ctx context.Context) AccountActionOutcome {
			close(started)
			<-ctx.Done()
			close(cancelled)
			return AccountActionRuntimeUnavailable
		},
	}
	row := testAccountRow("account-interrupt-1", "provider", "kind", true)
	current := accountDetailModel(row, executor)
	current.accountPendingAction = AccountActionDisable
	current.accountTargetID = row.AccountID
	current.accountFlow = accountFlowConfirmation
	current.accountConfirmationSelection = 1

	updated, cmd := current.Update(keyCode(tea.KeyEnter))
	current = updated.(model)
	if cmd == nil || current.accountFlow != accountFlowApplying {
		t.Fatalf("account confirm flow=%d cmd=%v", current.accountFlow, cmd != nil)
	}
	go func() {
		defer close(finished)
		cmd()
	}()
	<-started

	_, quitCmd := current.Update(tea.KeyPressMsg(tea.Key{Code: 'c', Mod: tea.ModCtrl}))
	if quitCmd == nil {
		t.Fatal("ctrl+c during active account action returned nil quit command")
	}
	select {
	case <-cancelled:
	case <-time.After(time.Second):
		t.Fatal("ctrl+c did not cancel active account action context")
	}
	if _, ok := quitCmd().(tea.QuitMsg); !ok {
		t.Fatalf("ctrl+c join command returned %T, want tea.QuitMsg", quitCmd())
	}
	select {
	case <-finished:
	case <-time.After(time.Second):
		t.Fatal("account action worker did not finish before quit")
	}
}

func TestAccountsLoadRequestIDRejectsStaleAndPreservesErrors(t *testing.T) {
	row1 := testAccountRow("acc-first", "prov", "personal", true)
	row2 := testAccountRow("acc-second", "prov", "personal", true)

	current := modelAtSize(96, 28)
	current.header.Accounts = &headerAccountsStub{rows: []AccountRow{row1}}
	current.selection = 1
	updated, cmd1 := current.Update(keyCode(tea.KeyEnter))
	current = updated.(model)
	req1 := current.accountsRequest
	if req1 == 0 || cmd1 == nil {
		t.Fatalf("open accounts did not allocate requestID: req=%d cmdNil=%t", req1, cmd1 == nil)
	}

	current.header.Accounts = &headerAccountsStub{rows: []AccountRow{row2}}
	updated, cmd2 := current.Update(keyText("r"))
	current = updated.(model)
	req2 := current.accountsRequest
	if req2 <= req1 || cmd2 == nil {
		t.Fatalf("refresh accounts did not advance requestID: req1=%d req2=%d", req1, req2)
	}

	staleMsg := loadAccountsWithRequest(&headerAccountsStub{rows: []AccountRow{row1}}, time.Second, req1)().(accountsMessage)
	if staleMsg.requestID != req1 {
		t.Fatalf("stale message requestID = %d, want %d", staleMsg.requestID, req1)
	}
	current = updateModel(t, current, staleMsg)
	if current.accounts.state != accountsLoading {
		t.Fatalf("stale accounts message altered loading state: %d", current.accounts.state)
	}

	freshMsg := loadAccountsWithRequest(&headerAccountsStub{rows: []AccountRow{row2}}, time.Second, req2)().(accountsMessage)
	current = updateModel(t, current, freshMsg)
	if current.accounts.state != accountsReady || len(current.accounts.rows) != 1 || current.accounts.rows[0].AccountID != "acc-second" {
		t.Fatalf("matching accounts message did not apply: %#v", current.accounts)
	}

	// Error, nil-reader, invalid-timeout, and timeout paths must all preserve requestID.
	const errReq uint64 = 77
	for _, tc := range []struct {
		name    string
		reader  AccountsReader
		timeout time.Duration
	}{
		{name: "nil_reader", reader: nil, timeout: time.Second},
		{name: "zero_timeout", reader: &headerAccountsStub{rows: []AccountRow{row1}}, timeout: 0},
		{name: "reader_error", reader: &headerAccountsStub{err: errors.New("boom")}, timeout: time.Second},
		{name: "timeout", reader: &blockingAccountsReader{}, timeout: time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg := loadAccountsWithRequest(tc.reader, tc.timeout, errReq)().(accountsMessage)
			if msg.ok || msg.requestID != errReq {
				t.Fatalf("got %#v, want ok=false requestID=%d", msg, errReq)
			}
			m := modelAtSize(96, 28)
			m.screen = screenAccountsList
			m.accounts = accountsFact{state: accountsLoading}
			m.accountsRequest = errReq
			m = updateModel(t, m, msg)
			if m.accounts.state != accountsUnavailable {
				t.Fatalf("error reply with matching requestID did not transition to unavailable: %d", m.accounts.state)
			}
		})
	}
}

func TestAccountConfirmationClampsAndScrollsSelection(t *testing.T) {
	row := testAccountRow("account", "provider", "kind", true)
	for _, upKey := range []tea.KeyPressMsg{keyCode(tea.KeyUp), keyText("w")} {
		m := accountDetailModel(row, &headerAccountActionsStub{})
		m.accountFlow = accountFlowConfirmation
		m.accountPendingAction = AccountActionDelete
		m.accountConfirmationSelection = 0
		m = updateModel(t, m, upKey)
		if m.accountConfirmationSelection != 0 {
			t.Fatalf("account confirm %q wrapped 0->%d, want 0", upKey.String(), m.accountConfirmationSelection)
		}
		m.accountConfirmationSelection = 1
		m = updateModel(t, m, upKey)
		if m.accountConfirmationSelection != 0 {
			t.Fatalf("account confirm %q 1->%d, want 0", upKey.String(), m.accountConfirmationSelection)
		}
	}
	for _, downKey := range []tea.KeyPressMsg{keyCode(tea.KeyDown), keyText("s")} {
		m := accountDetailModel(row, &headerAccountActionsStub{})
		m.accountFlow = accountFlowConfirmation
		m.accountPendingAction = AccountActionDelete
		m.accountConfirmationSelection = 0
		m = updateModel(t, m, downKey)
		if m.accountConfirmationSelection != 1 {
			t.Fatalf("account confirm %q 0->%d, want 1", downKey.String(), m.accountConfirmationSelection)
		}
		m = updateModel(t, m, downKey)
		if m.accountConfirmationSelection != 1 {
			t.Fatalf("account confirm %q wrapped 1->%d, want 1", downKey.String(), m.accountConfirmationSelection)
		}
	}

	// Short viewport keeps the selected confirmation choice visible on Down and Up.
	short := accountDetailModel(row, &headerAccountActionsStub{})
	short.notice = updateNoticeFact{state: factReady, version: "v9.9.9"}
	short.recalculateLayout(54, 14)
	short.accountFlow = accountFlowConfirmation
	short.accountPendingAction = AccountActionDelete
	short.accountConfirmationSelection = 0
	short.contextOffset = 0
	short = updateModel(t, short, keyCode(tea.KeyDown))
	sel := short.contextPresentation().selectedLine
	if sel == nil || *sel < short.contextOffset || *sel >= short.contextOffset+short.contextHeight() {
		t.Fatalf("54x14 down visibility: offset=%d height=%d selectedLine=%v", short.contextOffset, short.contextHeight(), sel)
	}
	// Verify updateBinaryChoiceKey actively scrolls contextOffset when viewport is shorter than confirmation lines.
	short.layout.BodyHeight = 2
	short.accountConfirmationSelection = 0
	short.contextOffset = 0
	if !(&short).updateBinaryChoiceKey(keyCode(tea.KeyDown).Key(), &short.accountConfirmationSelection) {
		t.Fatal("expected Down to be handled")
	}
	sel = short.contextPresentation().selectedLine
	if sel == nil || short.contextOffset != *sel || short.contextOffset == 0 {
		t.Fatalf("constrained viewport down scroll: offset=%d selectedLine=%v", short.contextOffset, sel)
	}
	if !(&short).updateBinaryChoiceKey(keyCode(tea.KeyUp).Key(), &short.accountConfirmationSelection) {
		t.Fatal("expected Up to be handled")
	}
	sel = short.contextPresentation().selectedLine
	if sel == nil || short.contextOffset != *sel {
		t.Fatalf("constrained viewport up scroll: offset=%d selectedLine=%v", short.contextOffset, sel)
	}
}

func TestNarrowTerminalQuitDuringDeleteReloadAppliesMatchingResponse(t *testing.T) {
	rowA := testAccountRow("acc-a", "provider-a", "personal", true)
	rowB := testAccountRow("acc-b", "provider-a", "personal", true)
	rowC := testAccountRow("acc-c", "provider-a", "personal", true)

	t.Run("deleting_last_row_applies_reload_and_clamps_selection", func(t *testing.T) {
		current := modelAtSize(40, 12)
		if current.layout.Mode != layoutTooSmall {
			t.Fatalf("expected layoutTooSmall at 40x12, got %d", current.layout.Mode)
		}
		current.header.Accounts = &headerAccountsStub{rows: []AccountRow{rowA, rowB}}
		current.accounts = accountsFact{state: accountsReady, rows: []AccountRow{rowA, rowB, rowC}}
		current.screen = screenAccountDetail
		current.accountSelection = 2 // Last row in the list
		current.accountFlow = accountFlowApplying
		current.accountPendingAction = AccountActionDelete
		current.accountTargetID = rowC.AccountID
		current = current.normalized()

		updated, cmd := current.Update(accountActionMessage{
			action:  AccountActionDelete,
			outcome: AccountActionSucceeded,
		})
		current = updated.(model)
		if cmd == nil || current.accountResult != accountResultSuccess || current.accountsRequest == 0 {
			t.Fatalf("successful delete did not start reload: cmdNil=%t result=%d req=%d", cmd == nil, current.accountResult, current.accountsRequest)
		}
		reqID := current.accountsRequest

		// Press q in narrow terminal while the reload is still in flight.
		updated, _ = current.Update(keyText("q"))
		current = updated.(model)
		if current.screen != screenAccountsList {
			t.Fatalf("narrow q did not return to accounts list: screen=%d", current.screen)
		}
		if current.accounts.state != accountsLoading {
			t.Fatalf("narrow q kept stale accounts ready state %d instead of accountsLoading", current.accounts.state)
		}
		if current.accountsRequest != reqID {
			t.Fatalf("narrow q altered accountsRequest: got %d, want %d", current.accountsRequest, reqID)
		}
		if current.accountListNotice != "" {
			t.Fatalf("accountListNotice before reload completed = %q, want empty", current.accountListNotice)
		}

		// Stale reply with an older requestID must still be rejected.
		current = updateModel(t, current, accountsMessage{
			requestID: reqID - 1,
			ok:        true,
			rows:      []AccountRow{rowA, rowB, rowC},
		})
		if current.accounts.state != accountsLoading {
			t.Fatalf("stale reply overwrote loading state: %d", current.accounts.state)
		}

		// Matching reload reply must apply, remove deleted row, keep remaining last row selected, and show delete notice.
		current = updateModel(t, current, accountsMessage{
			requestID: reqID,
			ok:        true,
			rows:      []AccountRow{rowA, rowB},
		})
		if current.accounts.state != accountsReady || len(current.accounts.rows) != 2 {
			t.Fatalf("matching reload reply was dropped: %#v", current.accounts)
		}
		for _, row := range current.accounts.rows {
			if row.AccountID == rowC.AccountID {
				t.Fatalf("deleted account %q remained in list after reload", rowC.AccountID)
			}
		}
		if current.accountSelection != 1 {
			t.Fatalf("accountSelection = %d, want 1 (remaining last row)", current.accountSelection)
		}
		if current.accountListNotice != "Account deleted." {
			t.Fatalf("accountListNotice = %q, want %q", current.accountListNotice, "Account deleted.")
		}
		if current.accountResult != accountResultNone || current.accountPendingAction != 0 || current.accountTargetID != "" {
			t.Fatalf("pending reload metadata was not cleared: result=%d action=%d target=%q",
				current.accountResult, current.accountPendingAction, current.accountTargetID)
		}
	})

	t.Run("deleting_sole_row_transitions_to_empty", func(t *testing.T) {
		current := modelAtSize(40, 12)
		current.header.Accounts = &headerAccountsStub{rows: nil}
		current.accounts = accountsFact{state: accountsReady, rows: []AccountRow{rowA}}
		current.screen = screenAccountDetail
		current.accountSelection = 0
		current.accountFlow = accountFlowApplying
		current.accountPendingAction = AccountActionDelete
		current.accountTargetID = rowA.AccountID
		current = current.normalized()

		current = updateModel(t, current, accountActionMessage{
			action:  AccountActionDelete,
			outcome: AccountActionSucceeded,
		})
		reqID := current.accountsRequest
		current = updateModel(t, current, keyText("q"))
		current = updateModel(t, current, accountsMessage{
			requestID: reqID,
			ok:        true,
			rows:      nil,
		})
		if current.accounts.state != accountsEmpty || len(current.accounts.rows) != 0 || current.accountSelection != 0 {
			t.Fatalf("sole-row delete reload state = %#v selection=%d", current.accounts, current.accountSelection)
		}
		if current.accountListNotice != "Account deleted." {
			t.Fatalf("accountListNotice = %q, want %q", current.accountListNotice, "Account deleted.")
		}
	})

	t.Run("delete_reload_failure_transitions_to_unavailable_with_notice", func(t *testing.T) {
		current := modelAtSize(40, 12)
		current.header.Accounts = &headerAccountsStub{err: errors.New("read failed")}
		current.accounts = accountsFact{state: accountsReady, rows: []AccountRow{rowA}}
		current.screen = screenAccountDetail
		current.accountSelection = 0
		current.accountFlow = accountFlowApplying
		current.accountPendingAction = AccountActionDelete
		current.accountTargetID = rowA.AccountID
		current = current.normalized()

		current = updateModel(t, current, accountActionMessage{
			action:  AccountActionDelete,
			outcome: AccountActionSucceeded,
		})
		reqID := current.accountsRequest
		current = updateModel(t, current, keyText("q"))
		current = updateModel(t, current, accountsMessage{
			requestID: reqID,
			ok:        false,
		})
		if current.accounts.state != accountsUnavailable {
			t.Fatalf("failed reload state = %d, want accountsUnavailable", current.accounts.state)
		}
		if current.accountListNotice != "Account deleted; updated accounts could not be read." {
			t.Fatalf("accountListNotice = %q, want delete reload failure notice", current.accountListNotice)
		}
	})

	t.Run("non_delete_action_reload_preserves_target_selection_and_clears_prior_notice", func(t *testing.T) {
		rowBDisabled := testAccountRow("acc-b", "provider-a", "personal", false)
		current := modelAtSize(40, 12)
		current.header.Accounts = &headerAccountsStub{rows: []AccountRow{rowA, rowBDisabled, rowC}}
		current.accounts = accountsFact{state: accountsReady, rows: []AccountRow{rowA, rowB, rowC}}
		current.screen = screenAccountDetail
		current.accountSelection = 1
		current.accountListNotice = "Account deleted."
		current.accountFlow = accountFlowApplying
		current.accountPendingAction = AccountActionDisable
		current.accountTargetID = rowB.AccountID
		current = current.normalized()

		current = updateModel(t, current, accountActionMessage{
			action:  AccountActionDisable,
			outcome: AccountActionSucceeded,
		})
		reqID := current.accountsRequest
		current = updateModel(t, current, keyText("q"))
		if current.accountListNotice != "" {
			t.Fatalf("prior notice persisted after narrow q: %q", current.accountListNotice)
		}
		current = updateModel(t, current, accountsMessage{
			requestID: reqID,
			ok:        true,
			rows:      []AccountRow{rowA, rowBDisabled, rowC},
		})
		if current.accounts.state != accountsReady || current.accountSelection != 1 || current.accountListNotice != "" {
			t.Fatalf("non-delete reload state = %#v selection=%d notice=%q",
				current.accounts, current.accountSelection, current.accountListNotice)
		}
	})

	t.Run("non_delete_reload_failure_reports_change_without_list", func(t *testing.T) {
		current := modelAtSize(40, 12)
		current.header.Accounts = &headerAccountsStub{err: errors.New("read failed")}
		current.accounts = accountsFact{state: accountsReady, rows: []AccountRow{rowA, rowB}}
		current.screen = screenAccountDetail
		current.accountSelection = 1
		current.accountFlow = accountFlowApplying
		current.accountPendingAction = AccountActionDisable
		current.accountTargetID = rowB.AccountID
		current = current.normalized()

		current = updateModel(t, current, accountActionMessage{
			action:  AccountActionDisable,
			outcome: AccountActionSucceeded,
		})
		reqID := current.accountsRequest
		current = updateModel(t, current, keyText("q"))
		current = updateModel(t, current, accountsMessage{
			requestID: reqID,
			ok:        false,
		})
		if current.accounts.state != accountsUnavailable {
			t.Fatalf("failed non-delete reload state = %d, want accountsUnavailable", current.accounts.state)
		}
		if current.accountListNotice != "Account changed, but the updated list could not be read." {
			t.Fatalf("accountListNotice = %q, want non-delete reload failure notice", current.accountListNotice)
		}
	})

	t.Run("manual_refresh_clears_pending_action_reload_metadata", func(t *testing.T) {
		current := modelAtSize(40, 12)
		current.header.Accounts = &headerAccountsStub{rows: []AccountRow{rowA, rowB}}
		current.accounts = accountsFact{state: accountsReady, rows: []AccountRow{rowA, rowB, rowC}}
		current.screen = screenAccountDetail
		current.accountSelection = 2
		current.accountFlow = accountFlowApplying
		current.accountPendingAction = AccountActionDelete
		current.accountTargetID = rowC.AccountID
		current = current.normalized()

		current = updateModel(t, current, accountActionMessage{
			action:  AccountActionDelete,
			outcome: AccountActionSucceeded,
		})
		current = updateModel(t, current, keyText("q"))
		// Resize to normal layout and press r to trigger manual refresh.
		current = updateModel(t, current, tea.WindowSizeMsg{Width: 96, Height: 28})
		updated, cmd := current.Update(keyText("r"))
		current = updated.(model)
		if cmd == nil {
			t.Fatal("manual refresh did not issue reload command")
		}
		if current.accountResult != accountResultNone || current.accountPendingAction != 0 || current.accountTargetID != "" {
			t.Fatalf("manual refresh kept pending reload metadata: result=%d action=%d target=%q",
				current.accountResult, current.accountPendingAction, current.accountTargetID)
		}
	})
}

func TestAccountDetailRefreshModelsDistinguishesBuildUnavailableFromProviderUnsupported(t *testing.T) {
	row := testAccountRow("account-1", "provider", "kind", true)

	t.Run("build_unavailable_and_sign_in_again_preserved", func(t *testing.T) {
		current := modelAtSize(96, 28)
		current.header.AccountActions = &headerAccountActionsStub{
			capabilities: AccountActionCapabilities{
				RefreshModels:                 false,
				RefreshModelsBuildUnavailable: true,
			},
		}
		current.header.AccountSetup = &headerAccountSetupStub{available: false}
		current.screen = screenAccountDetail
		current.accounts = accountsFact{state: accountsReady, rows: []AccountRow{row}}
		current = current.normalized()

		text := strings.Join(current.contextPresentation().lines, "\n")
		if !strings.Contains(text, "Refresh Models — Unavailable in this build.") {
			t.Fatalf("missing build-unavailable Refresh Models reason: %q", text)
		}
		if strings.Contains(text, "Refresh Models — Not available for this provider.") {
			t.Fatalf("build-unavailable build showed provider-unsupported reason: %q", text)
		}
		if !strings.Contains(text, "Sign In Again — This build cannot authorize accounts.") {
			t.Fatalf("Sign In Again wording changed: %q", text)
		}
		for _, size := range [][2]int{{48, 14}, {54, 14}, {80, 24}, {120, 36}} {
			sized := updateModel(t, current, tea.WindowSizeMsg{Width: size[0], Height: size[1]})
			rendered := renderShell(sized)
			for _, line := range strings.Split(rendered, "\n") {
				if lipgloss.Width(line) > size[0] {
					t.Fatalf("account detail overflow at %dx%d: %q", size[0], size[1], line)
				}
			}
		}
	})

	t.Run("bound_provider_unsupported_keeps_provider_reason", func(t *testing.T) {
		current := modelAtSize(96, 28)
		current.header.AccountActions = &headerAccountActionsStub{
			capabilities: AccountActionCapabilities{
				RefreshModels:                 false,
				RefreshModelsBuildUnavailable: false,
			},
		}
		current.header.AccountSetup = &headerAccountSetupStub{available: true}
		current.screen = screenAccountDetail
		current.accounts = accountsFact{state: accountsReady, rows: []AccountRow{row}}
		current = current.normalized()

		text := strings.Join(current.contextPresentation().lines, "\n")
		if !strings.Contains(text, "Refresh Models — Not available for this provider.") {
			t.Fatalf("bound provider-unsupported reason changed: %q", text)
		}
		if strings.Contains(text, "Unavailable in this build.") {
			t.Fatalf("bound provider-unsupported leaked build reason: %q", text)
		}
	})
}

func TestNarrowTerminalSwallowsKeysDuringInFlightAccountMutation(t *testing.T) {
	row := testAccountRow("acc-a", "provider-a", "personal", true)
	current := modelAtSize(40, 12)
	if current.layout.Mode != layoutTooSmall {
		t.Fatalf("expected layoutTooSmall at 40x12, got %d", current.layout.Mode)
	}
	current.accounts = accountsFact{state: accountsReady, rows: []AccountRow{row}}
	current.screen = screenAccountDetail
	current.accountSelection = 0
	current.accountFlow = accountFlowApplying
	current.accountResult = accountResultNone
	current.accountPendingAction = AccountActionDelete
	current.accountTargetID = row.AccountID
	current = current.normalized()

	if !current.consumesHelpKey() {
		t.Fatal("in-flight account mutation must consume help key")
	}
	footer := stripRenderStyles(renderFooter(current.keyHints(false), current.layout.Width, current.styles))
	if !strings.Contains(footer, "ctrl+c Interrupt") || strings.Contains(footer, "? Help") || strings.Contains(footer, "Back") {
		t.Fatalf("narrow in-flight account mutation footer = %q, want only ctrl+c Interrupt", footer)
	}

	for _, msg := range []tea.KeyPressMsg{
		keyText("q"),
		keyCode(tea.KeyEscape),
		keyText("?"),
		keyCode(tea.KeyEnter),
		keyText("r"),
		keyCode(tea.KeyDown),
	} {
		next, cmd := current.Update(msg)
		after := next.(model)
		if cmd != nil || after.screen != screenAccountDetail ||
			after.accountFlow != accountFlowApplying ||
			after.accountResult != accountResultNone ||
			after.helpVisible {
			t.Fatalf("narrow in-flight account mutation did not swallow %v: screen=%d flow=%d result=%d help=%v cmd=%v",
				msg, after.screen, after.accountFlow, after.accountResult, after.helpVisible, cmd != nil)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	current.actionRuntime.seed(cancel, done)
	_, interruptCmd := current.Update(tea.KeyPressMsg(tea.Key{Code: 'c', Mod: tea.ModCtrl}))
	if interruptCmd == nil || ctx.Err() == nil {
		t.Fatalf("ctrl+c did not cancel in-flight account mutation: cmdNil=%v ctxErr=%v", interruptCmd == nil, ctx.Err())
	}
	close(done)
	if _, ok := interruptCmd().(tea.QuitMsg); !ok {
		t.Fatal("ctrl+c join command did not yield tea.QuitMsg")
	}
}
