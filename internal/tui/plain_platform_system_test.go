package tui

import (
	"reflect"
	"strings"
	"testing"
)

func TestPlainPlatformStatusPreservesEndpointSemanticsAcrossBlockers(t *testing.T) {
	for _, endpoint := range []struct {
		value  PlatformEndpointStatus
		text   string
		status semanticStatus
	}{{PlatformEndpointAbsent, "Not connected", statusIdle}, {PlatformEndpointVisible, "Connected", statusSuccess}, {PlatformEndpointMisconfigured, "Needs repair", statusWarning}} {
		for _, issue := range []string{"", "config_invalid", "key_missing", "key_mismatch", "config_permissions", "config_unsafe"} {
			for _, connected := range []string{"", "unsupported_config_format", "config_conflict", "models_unavailable"} {
				for _, disconnected := range []string{"", "unsupported_config_format", "config_conflict"} {
					row := testPlatformRow(PlatformInspectionReady, PlatformPresencePresent, endpoint.value)
					row.ConnectionIssue = issue
					row.ConnectedActionReason, row.DisconnectedActionReason = connected, disconnected
					if !row.valid() {
						continue
					}
					p := platformDetailPresentation(platformsFact{state: platformsReady, rows: []PlatformRow{row}}, 0, 0)
					if platformListSummary(row) != endpoint.text || p.lines[0] != "Status: "+endpoint.text || p.lineStatuses[0] != endpoint.status {
						t.Fatalf("status changed for %#v: %#v", row, p)
					}
					if p.selectedLine == nil || p.lines[*p.selectedLine] != platformActions(row)[0].label {
						t.Fatalf("action selection changed for %#v: %#v", row, p)
					}
				}
			}
		}
	}
}

func TestPlainPlatformDetailOrdersGuidanceActionsAndTechnicalValues(t *testing.T) {
	row := testPlatformRow(PlatformInspectionReady, PlatformPresencePresent, PlatformEndpointMisconfigured)
	row.ConnectionIssue = "key_missing"
	row.ModelList, row.ModelListReason = "action_required", "adapter_cli_unavailable"
	if !row.valid() {
		t.Fatal("safe unknown reason rejected")
	}
	p := platformDetailPresentation(platformsFact{state: platformsReady, rows: []PlatformRow{row}}, 0, 1)
	want := []string{"Status: Needs repair", "Model list: Needs repair", "Reason: adapter_cli_unavailable",
		"The w8ro key is missing from this config. Repair adds it.", "Run: w8ro platform repair test-platform", "Actions", "Repair", "Remove",
		"Technical details", "Platform ID: test-platform", "Configuration: Present", "Endpoint: Misconfigured"}
	if !reflect.DeepEqual(p.lines, want) || !p.lineHeadings[8] || *p.selectedLine != 7 || p.lineStatuses[1] != statusWarning {
		t.Fatalf("detail order, raw values, headings or selection changed: %#v", p)
	}
	row.ConnectedActionReason = "models_unavailable"
	p = platformDetailPresentation(platformsFact{state: platformsReady, rows: []PlatformRow{row}}, 0, 0)
	text := strings.Join(p.lines, "\n")
	if strings.Contains(text, "Run:") || strings.Contains(text, "Repair adds it") || !strings.Contains(text, platformActionBlockReasonText("models_unavailable")) {
		t.Fatalf("blocked repair guidance changed: %q", text)
	}
	row = row.unavailableInspection()
	p = platformDetailPresentation(platformsFact{state: platformsReady, rows: []PlatformRow{row}}, 0, 0)
	want = []string{"Inspect status: Could not be read.", "Actions", "Retry", "Diagnostics", "Technical details", "Platform ID: test-platform"}
	if !reflect.DeepEqual(p.lines, want) || !p.lineHeadings[4] || platformListSummary(row) != "Status could not be read" {
		t.Fatalf("unreadable inspection invented facts: %#v", p)
	}
}

func TestPlainDiagnosticsPreservesUnknownCodesAndDoctorMessages(t *testing.T) {
	for _, state := range []struct{ raw, overall, label string }{
		{"ok", "OK", "OK"}, {"info", "Info", "INFO"}, {"warning", "Warning", "WARN"}, {"unsafe", "Unsafe", "UNSAFE"},
	} {
		report := DiagnosticsReport{Status: state.raw, Groups: []DiagnosticsGroup{{ID: "future_group", Label: "Future group", Checks: []DiagnosticsCheck{{
			Status: state.raw, Code: "future_check", Message: "A future check needs attention. Retry the command.", Action: "retry",
		}}}}}
		message := loadDiagnostics(&diagnosticsReaderStub{report: report}, diagnosticsReadTimeout)().(diagnosticsMessage)
		if !message.ok {
			t.Fatal("safe future diagnostic rejected")
		}
		p := diagnosticsPresentation(diagnosticsFact{state: systemReady, report: message.report})
		want := []string{"Overall: " + state.overall, "Future group", "[" + state.label + "] A future check needs attention. Retry the command. (future_check)"}
		if !reflect.DeepEqual(p.lines, want) || !p.lineHeadings[1] || p.lineStatuses[2] != diagnosticsSemanticStatus(state.raw) {
			t.Fatalf("diagnostic source message or code changed: %#v", p)
		}
		for _, invalid := range []string{"", "unsafe\nmessage", "unsafe\x1b[31mmessage", " unsafe", "unsafe\rmessage", "unsafe\tmessage"} {
			report.Groups[0].Checks[0].Message = invalid
			if loadDiagnostics(&diagnosticsReaderStub{report: report}, diagnosticsReadTimeout)().(diagnosticsMessage).ok {
				t.Fatalf("unsafe message accepted: %q", invalid)
			}
		}
	}
}

func TestPlainGatewayUsesHeaderServiceFactIndependentlyOfHealth(t *testing.T) {
	for _, service := range []serviceFact{{state: factLoading}, {state: factUnknown},
		{state: factReady, status: ServiceStatusRunning}, {state: factReady, status: ServiceStatusInstalledNotRunning},
		{state: factReady, status: ServiceStatusInstalledNotLoaded}, {state: factReady, status: ServiceStatusNotInstalled}} {
		for _, lifecycle := range []string{"starting", "ready", "degraded", "stopping"} {
			for _, serving := range []bool{false, true} {
				p := gatewayStatusPresentation(gatewayStatusFact{state: systemReady, status: GatewayStatus{Status: lifecycle, Serving: serving}}, service)
				kind, text := serviceFactPresentation(service)
				servingText := "No"
				if serving {
					servingText = "Yes"
				}
				want := []string{"Service: " + text, "Serving requests: " + servingText, "Technical details", "Lifecycle: " + lifecycle}
				if !reflect.DeepEqual(p.lines, want) || !p.lineHeadings[2] || p.lineStatuses[0] != kind {
					t.Fatalf("gateway reinterpreted service/health: %#v", p)
				}
			}
		}
	}
}
