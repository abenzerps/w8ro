package tui

import (
	"fmt"
	"image/color"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"
)

func TestScreenRenderGoldens(t *testing.T) {
	// API Keys intentionally renders local dates. A fresh process with TZ=UTC
	// fixes that input without racing time.Local reads in existing timer workers.
	// Re-execute only this test; the child runs every assertion, with no skips.
	if os.Getenv("W8RO_SCREEN_GOLDEN_PROCESS") != "1" {
		binary, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		command := exec.Command(binary, "-test.run=^TestScreenRenderGoldens$", "-test.count=1")
		command.Env = append(os.Environ(), "TZ=UTC", "W8RO_SCREEN_GOLDEN_PROCESS=1")
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("screen golden process: %v\n%s", err, output)
		}
		return
	}
	for _, scene := range []string{
		"root", "root_ready", "root_first_run", "root_api_keys", "root_service", "root_system", "root_exit", "api_keys_create", "add_account", "accounts_list", "account_detail", "models_list",
		"model_detail", "models_list_mixed", "quota", "quota_stale", "quota_multi_provider", "platforms_list", "platform_detail", "service",
		"system_list", "system_detail", "api_keys", "help",
		"platforms_list_mixed", "platform_detail_repair", "platform_detail_unknown_reason",
		"diagnostics", "diagnostics_unknown", "gateway_status", "gateway_status_stopped",
	} {
		sizes := []struct {
			width, height int
			colored       bool
		}{
			{120, 36, false}, {80, 24, false}, {54, 14, false}, {80, 24, true},
		}
		if scene == "root_ready" || scene == "root_first_run" {
			sizes = append(sizes, struct {
				width, height int
				colored       bool
			}{96, 28, false})
		}
		if strings.HasPrefix(scene, "root_") && scene != "root_ready" && scene != "root_first_run" {
			sizes = sizes[1:2]
		}
		for _, size := range sizes {
			mode := "plain"
			if size.colored {
				mode = "truecolor"
			}
			name := fmt.Sprintf("%s_%dx%d_%s", scene, size.width, size.height, mode)
			t.Run(name, func(t *testing.T) {
				current := screenGoldenModel(t, scene, size.width, size.height)
				content := current.View().Content
				assertRenderBounds(t, content, size.width, size.height)
				plain := stripRenderStyles(content)
				if strings.TrimSpace(plain) == "" || strings.Contains(plain, "Loading") ||
					strings.Contains(plain, "Checking runtime") {
					t.Fatal("screen fixture is empty or still loading")
				}
				rendered := trimGoldenLines(plain) + "\n"
				if size.colored {
					if !strings.Contains(content, "\x1b[") || !strings.Contains(content, "38;2;") {
						t.Fatal("colored screen lost its TrueColor SGR sequences")
					}
					// One Go-quoted string per terminal row keeps SGR bytes and all
					// padding exact, with readable ESC escapes and no trailing spaces.
					var escaped strings.Builder
					for _, line := range strings.Split(content, "\n") {
						escaped.WriteString(strconv.Quote(line))
						escaped.WriteByte('\n')
					}
					rendered = escaped.String()
				}
				path := filepath.Join("testdata", "screens", name+".golden")
				if os.Getenv("W8RO_UPDATE_GOLDEN") == "1" {
					if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(path, []byte(rendered), 0o644); err != nil {
						t.Fatal(err)
					}
					return
				}
				want, err := os.ReadFile(path)
				if err != nil {
					t.Fatalf("read %s: %v (regenerate with W8RO_UPDATE_GOLDEN=1)", path, err)
				}
				if string(want) != rendered {
					t.Fatalf("screen golden mismatch: %s\n got: %q\nwant: %q", path, rendered, want)
				}
			})
		}
	}
}

func screenGoldenModel(t *testing.T, scene string, width, height int) model {
	t.Helper()
	dependencies := testHeaderDependencies()
	dependencies.AccountSetup = &headerAccountSetupStub{
		available: true, providers: setupProviders(),
	}
	current := newModel(dependencies)
	current = updateModel(t, current, tea.ColorProfileMsg{Profile: colorprofile.TrueColor})
	current = updateModel(t, current, tea.BackgroundColorMsg{Color: color.Black})
	current = updateModel(t, current, tea.WindowSizeMsg{Width: width, Height: height})
	current = updateModel(t, current, serviceFactMessage{status: ServiceStatusRunning, ok: true})
	current = updateModel(t, current, availabilityFactMessage{request: current.availabilityRequest, count: 2, ok: true})
	current = updateModel(t, current, updateNoticeFactMessage{})

	// Typed messages supply only sentinel in-memory facts. No Init, async command
	// runner, wall-clock tick or real profile/state read participates in a golden.
	switch scene {
	case "root":
	case "root_api_keys", "root_service", "root_system", "root_exit":
		current.selection = map[string]int{"root_api_keys": 5, "root_service": 6, "root_system": 7, "root_exit": 8}[scene]
		current = updateModel(t, current, rootOverviewMessage{request: current.rootOverviewRequest, fact: rootOverviewFact{state: factReady, overview: rootOverviewFixture(false, false, false, false, false)}})
		if width == 80 && !strings.Contains(stripRenderStyles(current.View().Content), rootDescription(current.selectedItem())) {
			t.Fatal("root description was truncated")
		}
	case "api_keys_create":
		current.screen, current.apiKeyFlow = screenAPIKeys, apiKeyFlowCreateInput
		current.apiKeyInputName, current.apiKeyInputNotice = "sentinel", "Name is invalid."
	case "root_ready", "root_first_run":
		account, service, platform := scene == "root_ready", scene == "root_ready", scene == "root_ready"
		current = updateModel(t, current, rootOverviewMessage{request: current.rootOverviewRequest, fact: rootOverviewFact{state: factReady, overview: rootOverviewFixture(account, service, platform, false, false)}})
	case "add_account":
		current = updateModel(t, current, keyCode(tea.KeyEnter))
		if current.setupFlow != setupFlowProvider {
			t.Fatal("Add Account did not open its first visible provider step")
		}
	case "accounts_list", "account_detail":
		current.selection = 1
		current.screen = screenAccountsList
		current.accounts.state = accountsLoading
		current = updateModel(t, current, accountsMessage{ok: true, rows: screenGoldenAccounts()})
		current = updateModel(t, current, activationAvailabilityMessage{
			requestID: current.activationAvailabilityRequest, ok: true,
			availability: ActivationAvailability{GatewayServing: true, ManagementReady: true},
		})
		if scene == "account_detail" {
			current.screen = screenAccountDetail
		}
	case "models_list", "model_detail", "models_list_mixed":
		current.selection = 2
		current.screen = screenModelsList
		current.models.state = modelsLoading
		current = updateModel(t, current, modelsMessage{ok: true, rows: []ModelRow{
			testModelRow("sentinel-alpha", "sentinel-model-alpha", "sentinel-upstream-alpha", "Sentinel Alpha"),
			testModelRow("sentinel-bravo", "sentinel-model-bravo", "sentinel-upstream-bravo", "Sentinel Bravo"),
		}})
		for index := range current.models.rows {
			current.models.rows[index].ProviderDisplayName = "Sentinel Provider"
		}
		if scene == "models_list_mixed" {
			current.models.rows[0].Capabilities = []string{"unknown_capability", "thinking", "image_input", "text"}
			current.models.rows[1].ProviderID = "second-provider"
			current.models.rows[1].ProviderDisplayName = "Second Sentinel Provider"
			current.models.rows[1].DisplayName = "Sentinel Bravo with a long model name"
			current.models.rows[1].Freshness = "stale"
		}
		if scene == "model_detail" {
			current.screen = screenModelDetail
		}
	case "quota", "quota_stale", "quota_multi_provider":
		current.selection = 3
		current.screen = screenQuota
		current.quota.state = quotaLoading
		current.quotaNow = time.Date(2026, time.January, 2, 12, 0, 0, 0, time.UTC)
		rows := screenGoldenQuota()
		if scene == "quota_stale" {
			for index := range rows {
				if rows[index].AccountID == "sentinel-alpha" {
					rows[index].Freshness = "stale"
					rows[index].CapturedAt = "2026-01-02T09:30:00Z"
				}
			}
		}
		if scene == "quota_multi_provider" {
			for index := range rows {
				if rows[index].AccountID == "sentinel-charlie" {
					rows[index].ProviderID = "second-provider"
					rows[index].ProviderDisplayName = "Second Provider"
				}
			}
		}
		current = updateModel(t, current, quotaMessage{ok: true, rows: rows})
	case "platforms_list", "platform_detail", "platforms_list_mixed", "platform_detail_repair", "platform_detail_unknown_reason":
		current.selection = 4
		current.screen = screenPlatforms
		current.platforms.state = platformsLoading
		current = updateModel(t, current, platformsMessage{ok: true, rows: screenGoldenPlatforms(scene)})
		if strings.HasPrefix(scene, "platform_detail") {
			current.screen = screenPlatformDetail
		}
	case "service":
		current.selection = 6
		current.screen = screenService
	case "system_list":
		current.selection = 7
		current.screen = screenSystemList
		current = updateModel(t, current, setupReadinessMessage{
			request: current.setupReadinessRequest, ok: true,
			readiness: SetupReadiness{AccountReady: true, PlatformReady: true, ServiceReady: true},
		})
	case "diagnostics", "diagnostics_unknown":
		current.selection = 7
		current.screen = screenSystemDetail
		current.systemSelection = int(systemDiagnostics)
		current.diagnostics = diagnosticsFact{state: systemReady, report: screenGoldenDiagnostics(scene)}
	case "gateway_status", "gateway_status_stopped":
		current.selection = 7
		current.screen = screenSystemDetail
		current.systemSelection = int(systemGatewayStatus)
		current.gatewayStatus = gatewayStatusFact{state: systemReady, status: GatewayStatus{Status: "ready", Serving: true}}
		if scene == "gateway_status_stopped" {
			current.service = serviceFact{state: factReady, status: ServiceStatusInstalledNotRunning}
			current.gatewayStatus.status = GatewayStatus{Status: "stopping"}
		}
	case "system_detail":
		current.selection = 7
		current.screen = screenSystemDetail
		current.systemSelection = int(systemAbout)
	case "api_keys":
		current.selection = 5
		current.screen = screenAPIKeys
		current = updateModel(t, current, apiKeysMessage{requestID: current.apiKeysRequest, ok: true, rows: []APIKeyRow{
			{KeyID: "sentinel-key-alpha", Name: "Sentinel Alpha", CreatedAt: "2026-01-02T12:00:00Z"},
			{KeyID: "sentinel-key-bravo", Name: "Sentinel Bravo", CreatedAt: "2026-01-01T09:30:00Z"},
		}})
	case "help":
		current = updateModel(t, current, keyText("?"))
	default:
		t.Fatalf("unknown screen fixture %q", scene)
	}
	return updateModel(t, current, tea.WindowSizeMsg{Width: width, Height: height})
}

func screenGoldenAccounts() []AccountRow {
	rows := make([]AccountRow, 0, 3)
	for index, name := range []string{"alpha", "bravo", "charlie"} {
		authentication := "ready"
		if index == 2 {
			authentication = "action_required"
		}
		rows = append(rows, AccountRow{
			AccountID: "sentinel-" + name, DisplayLabel: name + "@example.invalid",
			ProviderID: "google-gemini", ProviderDisplayName: "Google Gemini", Kind: "personal", Enabled: true,
			Authentication: authentication, Setup: "ready", ActivationReady: index != 2,
		})
	}
	return rows
}

func screenGoldenQuota() []QuotaRow {
	rows := quotaNormalTableTestRows()
	for index := range rows {
		rows[index].ProviderDisplayName = "Sentinel Provider"
	}
	return rows
}

func screenGoldenPlatforms(scene string) []PlatformRow {
	row := testPlatformRow(PlatformInspectionReady, PlatformPresencePresent, PlatformEndpointVisible)
	if scene == "platform_detail_repair" || scene == "platform_detail_unknown_reason" {
		row.ModelList = "action_required"
		row.ModelListReason = "openclaw_cli_unavailable"
		if scene == "platform_detail_unknown_reason" {
			row.ModelListReason = "adapter_cli_unavailable"

		} else {
			row.DisplayName = "Sentinel Platform with a long display name"
			row.Endpoint = PlatformEndpointMisconfigured
			row.ConnectionIssue = "key_missing"
		}
	}
	rows := []PlatformRow{row}
	if scene == "platforms_list_mixed" {
		row.PlatformID, row.DisplayName = "sentinel-absent", "Sentinel platform with a long display name"
		row.Endpoint = PlatformEndpointAbsent
		rows = append(rows, row)
		row.PlatformID, row.DisplayName = "sentinel-repair", "Sentinel Repair"
		row.Endpoint = PlatformEndpointMisconfigured
		rows = append(rows, row)
	}
	return rows
}

func screenGoldenDiagnostics(scene string) DiagnosticsReport {
	report := DiagnosticsReport{Status: "ok", Groups: []DiagnosticsGroup{
		{ID: "system", Label: "System", Checks: []DiagnosticsCheck{{Status: "ok", Code: "system_supported", Message: "Supported operating system and architecture."}}},
		{ID: "local_state", Label: "Local state", Checks: []DiagnosticsCheck{{Status: "ok", Code: "state_ready", Message: "Local state is ready."}}},
		{ID: "updates", Label: "Updates", Checks: []DiagnosticsCheck{{Status: "info", Code: "update_unknown", Message: "Update status is unknown. Run 'w8ro update --check' to check."}}},
	}}
	if scene == "diagnostics_unknown" {
		report.Status = "warning"
		report.Groups[1].Checks = []DiagnosticsCheck{{Status: "warning", Code: "future_check", Message: "A future diagnostic check needs attention. Retry the command.", Action: "retry"}}
	}
	return report
}
