package tui

import (
	"reflect"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
)

func TestPlainProviderNamesFallbackAndAccountCollisions(t *testing.T) {
	for _, invalid := range []string{"", " padded", "bad\nname", "bad\x1b[31m", "\xff", strings.Repeat("x", 129)} {
		row := testAccountRow("account", "raw-provider", "kind", true)
		row.ProviderDisplayName = invalid
		if got := accountListText(row, false); got != "raw-provider · Enabled" {
			t.Fatalf("invalid provider name escaped fallback: %q", got)
		}
	}
	rows := []AccountRow{
		testAccountRow("alpha-id", "provider-alpha", "kind-alpha", true),
		testAccountRow("beta-id", "provider-beta", "kind-beta", true),
		testAccountRow("distinct-id", "provider-beta", "kind-alpha", false),
	}
	for index := range rows {
		rows[index].ProviderDisplayName = "Readable Provider"
	}
	p := accountsListPresentation(accountsFact{state: accountsReady, rows: rows}, 1, 120)
	for index, row := range rows {
		if !strings.Contains(p.lines[index], "Readable Provider") || strings.Contains(p.lines[index], row.ProviderID) ||
			strings.Contains(p.lines[index], row.Kind) || strings.Contains(p.lines[index], row.AccountID) != (index < 2) {
			t.Fatalf("display-name collision or identity leak: %q", p.lines[index])
		}
	}
	detail := accountDetailPresentation(rows[1], accountActions(rows[1], activationAvailabilityFact{}, false, false), 0)
	want := []string{"Provider: Readable Provider", "Status: Enabled", "Sign-in: Ready", "Setup: Ready", "Actions",
		"Disable", "Prefer — Checking service status…", "Sign In Again — This build cannot authorize accounts.",
		"Refresh Models — Not available for this provider.", "Delete", "Technical details", "Account ID: beta-id", "Provider ID: provider-beta", "Account kind: kind-beta"}
	if !reflect.DeepEqual(detail.lines, want) || !detail.lineHeadings[10] {
		t.Fatalf("detail order or technical values changed: %#v", detail)
	}
}

func TestPlainAccountSelectedActionsStayVisibleAt54x14(t *testing.T) {
	for _, label := range []string{"", "Sentinel label"} {
		current := modelAtSize(54, 14)
		row := testAccountRow("sentinel-account", "provider", "kind", true)
		row.DisplayLabel = label
		current.screen, current.accounts = screenAccountsList, accountsFact{state: accountsReady, rows: []AccountRow{row}}
		current = updateModel(t, current, keyCode(tea.KeyEnter))
		for range 6 {
			p := current.contextPresentation()
			if p.selectedLine == nil {
				t.Fatal("working account action has no selection")
			}
			viewport := current.contextViewport()
			if *p.selectedLine < viewport.Offset || *p.selectedLine >= viewport.Offset+viewport.Height {
				t.Fatalf("selected action outside short viewport: %d/%#v", *p.selectedLine, viewport)
			}
			view := current.View().Content
			assertRenderBounds(t, view, 54, 14)
			if !strings.Contains(stripRenderStyles(view), p.lines[*p.selectedLine]) {
				t.Fatalf("selected working action hidden: %q", view)
			}
			current = updateModel(t, current, keyCode(tea.KeyDown))
		}
	}
}

func TestPlainModelCapabilitiesSearchAndTechnicalDetails(t *testing.T) {
	row := testModelRow("host-id", "provider-model", "upstream-model", "Readable model")
	row.ProviderID, row.ProviderDisplayName = "raw-provider", "Friendly Vendor"
	row.Capabilities = []string{"unknown_z", "thinking", "image_input", "unknown_a", "text"}
	contextLimit, outputLimit := uint64(1234567), uint64(12345)
	row.ContextTokenLimit, row.OutputTokenLimit = &contextLimit, &outputLimit
	row.Freshness = "stale"
	want := []string{"Model ID for tools: host-id", "Capabilities: Text, Images, Thinking, unknown_z, unknown_a",
		"Context limit: 1,234,567 tokens", "Output limit: 12,345 tokens", "Status: Stale", "Technical details",
		"Provider: Friendly Vendor", "Provider ID: raw-provider", "Provider model ID: provider-model",
		"Upstream model ID: upstream-model", "Routing family: family"}
	p := modelDetailPresentation(row)
	if !reflect.DeepEqual(p.lines, want) || !p.lineHeadings[5] {
		t.Fatalf("plain detail facts/order: %#v", p)
	}
	for _, query := range []string{"FRIENDLY VENDOR", "raw-provider", "IMAGES", "image_input", "family", "unknown_z"} {
		if rows := filteredModelRows([]ModelRow{row}, query); len(rows) != 1 || rows[0].HostModelID != "host-id" {
			t.Fatalf("search lost raw/display match %q: %#v", query, rows)
		}
	}
	line := modelListLine(row, 120)
	if line != "Readable model · Text, Images, Thinking, unknown_z, unknown_a · Stale" {
		t.Fatalf("single-provider summary: %q", line)
	}
	other := row
	other.ProviderID, other.ProviderDisplayName, other.DisplayName = "other-provider", "Other Vendor", "Other model"
	fact := modelsFact{state: modelsReady, rows: []ModelRow{row, other}}
	filtered := modelsListPresentation(fact, 0, 120, true, "Friendly Vendor")
	if len(filtered.lines) != 1 || !strings.Contains(filtered.lines[0], "Friendly Vendor") || strings.Contains(filtered.lines[0], "raw-provider") {
		t.Fatalf("search changed provider visibility: %#v", filtered.lines)
	}
}

func TestPlainModelStaleAndTechnicalHeadingStyles(t *testing.T) {
	for _, styles := range []styleSheet{knownStyleSheet(true, true, false), knownStyleSheet(false, true, false), knownStyleSheet(true, false, true)} {
		current := modelAtSize(54, 14)
		current.styles = styles
		row := testModelRow("sentinel-host", "provider-model", "upstream-model", strings.Repeat("Long name ", 20))
		row.Freshness = "stale"
		current.models = modelsFact{state: modelsReady, rows: []ModelRow{row}}
		current.screen, current.modelsRefreshSelected = screenModelsList, false
		current = current.normalized()
		view := current.View().Content
		assertRenderBounds(t, view, 54, 14)
		if !strings.Contains(view, styles.segment(styles.statusWarn, "Stale")) ||
			(styles.plainTextFallback && !strings.Contains(view, "Stale [selected]")) {
			t.Fatalf("stale warning or selection lost: %q", view)
		}
		current.screen = screenModelDetail
		view = current.View().Content
		headingStyle := styles.contextTitle.Bold(styles.colorEnabled && !styles.plainTextFallback)
		if !strings.Contains(view, styles.segment(headingStyle, "Technical details")) {
			t.Fatalf("technical heading lost shared style: %q", view)
		}
	}
}

func TestPlainQuotaProviderNamesKeepRawGrouping(t *testing.T) {
	rows := []QuotaRow{
		{ProviderID: "raw-alpha", ProviderDisplayName: "Same Vendor", AccountID: "same-account", AccountLabel: "Sentinel A", BucketID: "bucket-a", GroupLabel: "Models", Window: "daily", RemainingMicros: quotaTestMicros(900000)},
		{ProviderID: "raw-beta", ProviderDisplayName: "Same Vendor", AccountID: "same-account", AccountLabel: "Sentinel A", BucketID: "bucket-b", GroupLabel: "Models", Window: "daily", RemainingMicros: quotaTestMicros(200000)},
	}
	if table := projectQuotaRows(rows); !table.showProvider || len(table.accounts) != 2 {
		t.Fatalf("display names merged raw owners: %#v", table)
	}
	for _, width := range []int{120, 32} {
		lines := quotaReadyLines(rows, quotaTableTestNow(), width, quotaPlainTestStyles())
		text := strings.Join(lines, "\n")
		if strings.Count(text, "Same Vendor") != 2 || strings.Contains(text, "raw-") || !strings.Contains(text, "90%") || !strings.Contains(text, "20%") {
			t.Fatalf("quota provider facts lost at %d: %q", width, text)
		}
	}
	text := strings.Join(quotaReadyLines(rows[:1], quotaTableTestNow(), 120, quotaPlainTestStyles()), "\n")
	if strings.Contains(text, "Same Vendor") || strings.Contains(text, "PROVIDER") {
		t.Fatalf("single-provider column visible: %q", text)
	}
}
