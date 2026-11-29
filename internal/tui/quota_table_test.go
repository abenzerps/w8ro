package tui

import (
	"fmt"
	"image/color"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/colorprofile"
)

func quotaTestMicros(value int64) *int64 { return &value }

func quotaTableTestNow() time.Time {
	return time.Date(2026, time.January, 2, 12, 0, 0, 0, time.UTC)
}

func quotaNormalTableTestRows() []QuotaRow {
	var rows []QuotaRow
	for accountIndex, account := range []string{"alpha", "bravo", "charlie"} {
		for groupIndex, group := range []string{"Alpha pool", "Bravo pool", "Charlie pool"} {
			windows := []string{"pulse", "cycle"}
			if groupIndex == 2 {
				windows = []string{"cycle"}
			}
			for windowIndex, window := range windows {
				ordinal := uint16(groupIndex)
				reset := quotaTableTestNow().Add(3 * time.Hour)
				if window == "cycle" {
					reset = quotaTableTestNow().Add(72 * time.Hour)
				}
				rows = append(rows, QuotaRow{
					ProviderID: "sentinel-provider", AccountID: "sentinel-" + account,
					AccountLabel: account + "@example.invalid",
					BucketID:     fmt.Sprintf("%02d-%02d-%02d", accountIndex, groupIndex, windowIndex),
					Window:       window, GroupLabel: group, GroupOrdinal: &ordinal,
					BucketLabel:     fmt.Sprintf("slot-%d", len(rows)+1),
					RemainingMicros: quotaTestMicros(990_000 - int64(len(rows))*30_000),
					ResetAt:         reset.Format(time.RFC3339Nano),
					Freshness:       "fresh",
					CapturedAt:      "2026-01-02T11:30:00Z",
				})
			}
		}
	}
	return rows
}

func quotaAssociationTestRows() []QuotaRow {
	var rows []QuotaRow
	for index, spec := range []struct {
		group, window string
		ordinal       int
	}{
		{"Pool", "Delta", 0}, {"Pool", "Alpha", 0},
		{"Pool", "Delta", 1}, {"Pool", "Delta", 1},
		{"Pool", "", 1}, {"Pool", "other", 1},
		{"", "Alpha", 2}, {"", "Alpha", 3},
		{"n/a", "Alpha", 3}, {"n/a", "Alpha", -1},
		{"Pool", "Delta", 0}, {"Pool", "Tail", 0},
	} {
		fact := QuotaRow{
			ProviderID: "provider-a", AccountID: "private-account-a", AccountLabel: "shared",
			BucketID: fmt.Sprintf("bucket-%02d", index), Window: spec.window,
			GroupLabel: spec.group, BucketLabel: "shared",
			RemainingMicros: quotaTestMicros(990_000 - int64(index)*80_000),
			ResetAt:         quotaTableTestNow().Add(time.Duration(index+1) * time.Minute).Format(time.RFC3339Nano),
			Freshness:       "fresh",
			CapturedAt:      "2026-01-02T11:30:00Z",
		}
		if spec.ordinal >= 0 {
			ordinal := uint16(spec.ordinal)
			fact.GroupOrdinal = &ordinal
		}
		if index == 4 {
			fact.RemainingMicros = nil
		}
		if index == 5 {
			fact.ResetAt = ""
		}
		if index == 10 {
			fact.AccountID = "private-account-b"
		}
		if index == 11 {
			fact.ProviderID = "provider-b"
		}
		rows = append(rows, fact)
	}
	return rows
}

func TestQuotaTableBucketAssociations(t *testing.T) {
	rows := quotaAssociationTestRows()
	table := projectQuotaRows(rows)
	if !table.showProvider || len(table.accounts) != 3 ||
		!reflect.DeepEqual(table.windows, []string{"Delta", "Alpha", "other", "Tail"}) {
		t.Fatalf("global first appearance or owner identity changed: %#v", table)
	}
	wantSources := [][][]int{{{0, 1}, {2}, {3}, {4}, {5}, {6}, {7}, {8}, {9}}, {{10}}, {{11}}}
	wantPercent := []string{"99%", "91%", "83%", "75%", "—", "59%", "51%", "43%", "35%", "27%", "19%", "11%"}
	wantReset := []string{"1m", "2m", "3m", "4m", "5m", "—", "7m", "8m", "9m", "10m", "11m", "12m"}
	layout := newQuotaTableLayout(table, quotaTableTestNow(), 400)
	lines := quotaReadyLines(rows, quotaTableTestNow(), 400, quotaPlainTestStyles())
	lineIndex, represented := 1, 0
	for accountIndex, account := range table.accounts {
		if len(account.rows) != len(wantSources[accountIndex]) {
			t.Fatalf("owner %d source rows: %#v", accountIndex, account.rows)
		}
		for rowIndex, row := range account.rows {
			want := wantSources[accountIndex][rowIndex]
			if len(row.facts) != len(want) || len(row.cells) != len(want) {
				t.Fatalf("bucket lost or merged in %d/%d: %#v", accountIndex, rowIndex, row)
			}
			for sourcePosition, inputIndex := range want {
				fact := rows[inputIndex]
				cellIndex, found := row.cells[quotaWindow(fact)]
				if !found || cellIndex != sourcePosition || !reflect.DeepEqual(row.facts[cellIndex], fact) {
					t.Fatalf("source identity mismatch: bucket %s at %d/%d/%d", fact.BucketID, accountIndex, rowIndex, cellIndex)
				}
				start := layout.accountWidth + 2 + layout.providerWidth + 2 + layout.modelWidth
				for windowIndex, window := range table.windows {
					start += 2
					if window == quotaWindow(fact) {
						cell := quotaTestDisplaySlice(lines[lineIndex], start, layout.cellWidth(windowIndex))
						if !strings.Contains(cell, wantPercent[inputIndex]) || !strings.HasSuffix(strings.TrimSpace(cell), wantReset[inputIndex]) {
							t.Fatalf("bucket %s lost its own percent/reset pair: %q, want %s/%s", fact.BucketID, cell, wantPercent[inputIndex], wantReset[inputIndex])
						}
						if fact.RemainingMicros == nil && strings.ContainsAny(cell, "━╸─") {
							t.Fatalf("absent remaining invented a gauge: %q", cell)
						}
						if fact.ResetAt == "" && strings.Contains(cell, "↻") {
							t.Fatalf("absent reset invented a reset: %q", cell)
						}
					}
					start += layout.cellWidth(windowIndex)
				}
				represented++
			}
			lineIndex++
		}
		lineIndex++
	}
	if represented != len(rows) {
		t.Fatalf("represented %d buckets, want %d", represented, len(rows))
	}
	// A missing window slot must not become a real bucket or borrow a sibling.
	start := layout.accountWidth + 2 + layout.providerWidth + 2 + layout.modelWidth + 2
	start += layout.cellWidth(0) + 2 + layout.cellWidth(1) + 2
	if got := strings.TrimSpace(quotaTestDisplaySlice(lines[1], start, layout.cellWidth(2))); got != "—" {
		t.Fatalf("missing cell invented data: %q", got)
	}
	for _, width := range []int{400, 46} {
		joined := strings.Join(quotaReadyLines(rows, quotaTableTestNow(), width, quotaPlainTestStyles()), "\n")
		if strings.Contains(joined, "private-account") || strings.Count(joined, "shared") < 3 {
			t.Fatalf("owner labels/hidden identities at width %d: %q", width, joined)
		}
	}
	// In fallback every source has a separate line, with its independent reset.
	fallback := quotaReadyLines(rows, quotaTableTestNow(), 46, quotaPlainTestStyles())
	for index, lineIndex := range []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 13, 16} {
		line := fallback[lineIndex]
		if !strings.Contains(line, wantPercent[index]) || !strings.HasSuffix(line, wantReset[index]) {
			t.Fatalf("fallback bucket %s percent/reset: %q", rows[index].BucketID, line)
		}
	}
}

func quotaTestDisplaySlice(value string, start, width int) string {
	var result strings.Builder
	position := 0
	for _, character := range stripRenderStyles(value) {
		if position >= start && position < start+width {
			result.WriteRune(character)
		}
		position += lipgloss.Width(string(character))
	}
	return result.String()
}

func TestQuotaTableContiguousRunsPreserveCanonicalInput(t *testing.T) {
	rows := quotaAssociationTestRows()[:6]
	// A special row closes the run. Later unique cells cannot move before it.
	rows[2].Window = ""
	rows[3].Window = "fresh"
	rows[4].GroupOrdinal = rows[0].GroupOrdinal
	rows[4].Window = "third"
	rows[5].GroupOrdinal = rows[0].GroupOrdinal
	rows[5].Window = "fourth"
	table := projectQuotaRows(rows)
	want := [][]int{{0, 1}, {2}, {3}, {4, 5}}
	if len(table.accounts[0].rows) != len(want) {
		t.Fatalf("run boundaries: %#v", table)
	}
	for index, expected := range want {
		row := table.accounts[0].rows[index]
		for cell, source := range expected {
			if !reflect.DeepEqual(row.facts[cell], rows[source]) {
				t.Fatalf("source crossed a run boundary: %d/%d", index, cell)
			}
		}
	}
}

func TestQuotaTableFinalLabelsRemainDistinct(t *testing.T) {
	for _, width := range []int{6, 12, 28} {
		labels := []string{"same", "same", "same [1]", "same [2]", "Cf\u202e", "Cf\u200e", "abcdef long one", "abcdef long two"}
		for index := 0; index < 110; index++ {
			labels = append(labels, "same")
		}
		got := quotaDistinctLabels(labels, nil, width)
		if !reflect.DeepEqual(got, quotaDistinctLabels(labels, nil, width)) {
			t.Fatal("suffixes are nondeterministic")
		}
		seen := make(map[string]bool)
		for _, label := range got {
			if seen[label] || lipgloss.Width(label) > width || strings.IndexFunc(label, func(r rune) bool { return unicode.Is(unicode.Cf, r) }) >= 0 {
				t.Fatalf("ambiguous final label at %d: %q", width, got)
			}
			seen[label] = true
		}
		if !strings.HasSuffix(got[len(got)-1], "[118]") {
			t.Fatalf("long suffix was cut: %q", got[len(got)-1])
		}
	}
	rows := quotaAssociationTestRows()[2:5]
	for index := range rows {
		rows[index].GroupLabel = "Group " + strings.Repeat("界", 60)
		rows[index].BucketLabel = "same"
	}
	for _, width := range []int{120, 46} {
		lines := quotaReadyLines(rows, quotaTableTestNow(), width, quotaPlainTestStyles())
		seen := make(map[string]bool)
		for index, line := range lines[1:] {
			if seen[line] || (index < 2 && !strings.Contains(line, "[")) || lipgloss.Width(line) > width {
				t.Fatalf("final table/fallback labels lost distinction: %q", lines)
			}
			seen[line] = true
		}
	}
}

func TestQuotaTableWholePercentAndExactWarningBoundary(t *testing.T) {
	for _, test := range []struct {
		micros *int64
		text   string
		role   string
	}{
		{nil, "—", "normal"}, {quotaTestMicros(0), "0%", "error"},
		{quotaTestMicros(1), "<1%", "warning"}, {quotaTestMicros(9999), "<1%", "warning"},
		{quotaTestMicros(10000), "1%", "warning"}, {quotaTestMicros(199999), "19%", "warning"},
		{quotaTestMicros(200000), "20%", "warning"}, {quotaTestMicros(200001), "20%", "normal"},
		{quotaTestMicros(999999), "99%", "normal"}, {quotaTestMicros(1000000), "100%", "normal"},
	} {
		for _, styles := range []styleSheet{knownStyleSheet(true, true, false), knownStyleSheet(false, true, false), knownStyleSheet(true, false, false), knownStyleSheet(true, false, true)} {
			fact := QuotaRow{RemainingMicros: test.micros, ResetAt: "2026-01-02T12:00:30Z"}
			cell := quotaCell(fact, quotaTableTestNow(), 8, 3, styles)
			if strings.TrimSpace(quotaPercent(test.micros)) != test.text || !strings.Contains(stripRenderStyles(cell), test.text) || !strings.HasSuffix(stripRenderStyles(cell), "↻ <1m") {
				t.Fatalf("numeric boundary: %q, want %q", cell, test.text)
			}
			wantStyle := styles.contextText
			if test.role == "warning" {
				wantStyle = styles.statusWarn
			} else if test.role == "error" {
				wantStyle = styles.statusError
			}
			if !strings.Contains(cell, styles.segment(wantStyle, fmt.Sprintf("%4s", test.text))) {
				t.Fatalf("exact raw-micros role %s missing: %q", test.role, cell)
			}
			fact.ProviderID, fact.AccountID, fact.AccountLabel = "provider", "private-account", "user"
			fact.BucketID, fact.Window, fact.GroupLabel = "bucket", "pulse", "Pool"
			current := modelAtSize(96, 28)
			current.styles, current.screen, current.quotaNow = styles, screenQuota, quotaTableTestNow()
			current.quota = quotaFact{state: quotaReady, rows: []QuotaRow{fact}}
			current = current.normalized()
			if !strings.Contains(current.View().Content, styles.segment(wantStyle, fmt.Sprintf("%4s", test.text))) {
				t.Fatalf("full shell lost the %s value style", test.role)
			}
			if test.micros != nil && *test.micros <= 200000 && !strings.Contains(cell, styles.segment(wantStyle, "╸")) && *test.micros < 125000 {
				t.Fatalf("low quota gauge did not inherit its local role: %q", cell)
			}

		}
	}
}

func TestQuotaTableLongDurationsProviderAndGaugeFallback(t *testing.T) {
	rows := quotaNormalTableTestRows()[:2]
	rows[0].RemainingMicros = quotaTestMicros(1000000)
	rows[1].RemainingMicros = quotaTestMicros(1)
	rows[0].Window = "CaSe-preserved-long-window"
	rows[1].Window = "second-provider-window"
	rows[0].ResetAt = "2026-01-03T14:03:00Z"
	rows[1].ResetAt = "2026-01-02T16:55:00Z"
	other := rows[0]
	other.ProviderID = "second-provider"
	other.RemainingMicros, other.ResetAt = nil, ""
	rows = append(rows, other)
	table := projectQuotaRows(rows)
	seenGauge, seenNoGauge, seenFallback := false, false, false
	for _, width := range []int{200, 120, 96, 78, 52, 46} {
		layout := newQuotaTableLayout(table, quotaTableTestNow(), width)
		seenGauge = seenGauge || layout.gaugeWidth >= 8 && !layout.fallback
		seenNoGauge = seenNoGauge || layout.gaugeWidth == 0 && !layout.fallback
		seenFallback = seenFallback || layout.fallback
		lines := quotaReadyLines(rows, quotaTableTestNow(), width, quotaPlainTestStyles())
		joined := strings.Join(lines, "\n")
		for _, token := range []string{"100%", "<1%", "1d 2h", "4h 55m", "—", "CaSe"} {
			if !strings.Contains(joined, token) {
				t.Fatalf("width %d lost %q: %q", width, token, joined)
			}
		}
		for _, line := range lines {
			if lipgloss.Width(line) > width {
				t.Fatalf("long duration overflow: %q", line)
			}
		}
		if layout.gaugeWidth == 0 && strings.ContainsAny(joined, "━╸─") {
			t.Fatalf("dropped gauge retained glyphs: %q", joined)
		}
	}
	if !seenGauge || !seenNoGauge || !seenFallback {
		t.Fatalf("gauge transitions not exercised: %v/%v/%v", seenGauge, seenNoGauge, seenFallback)
	}
}

func TestQuotaTableFullShellInventoryAndProfiles(t *testing.T) {
	for _, profile := range []struct {
		name    string
		profile colorprofile.Profile
		known   bool
		dark    bool
		noColor bool
		ascii   bool
		noTTY   bool
	}{
		{"dark", colorprofile.TrueColor, true, true, false, false, false},
		{"light", colorprofile.TrueColor, true, false, false, false, false},
		{"unknown", colorprofile.TrueColor, false, false, false, false, false},
		{"ansi", colorprofile.ANSI, true, true, false, false, false},
		{"ansi256", colorprofile.ANSI256, true, true, false, false, false},
		{"no_color", colorprofile.TrueColor, true, true, true, false, false},
		{"ascii", colorprofile.TrueColor, true, true, false, true, false},
		{"no_tty", colorprofile.TrueColor, true, true, false, false, true},
	} {
		for _, size := range [][2]int{{120, 36}, {96, 28}, {80, 24}, {54, 14}} {
			t.Run(profile.name+"/"+renderSizeName(size[0], size[1]), func(t *testing.T) {
				dependencies := testHeaderDependencies()
				current := newModel(dependencies)
				effectiveProfile := profile.profile
				if profile.ascii {
					effectiveProfile = colorprofile.Ascii
				}
				if profile.noTTY {
					effectiveProfile = colorprofile.NoTTY
				}
				current = updateModel(t, current, tea.ColorProfileMsg{Profile: effectiveProfile})
				if profile.known {
					background := color.White
					if profile.dark {
						background = color.Black
					}
					current = updateModel(t, current, tea.BackgroundColorMsg{Color: background})
				}
				if profile.noColor {
					current.colorEnabled = false
					current.refreshStyles()
				}
				current = updateModel(t, current, serviceFactMessage{status: ServiceStatusRunning, ok: true})
				current = updateModel(t, current, availabilityFactMessage{request: current.availabilityRequest, count: 3, ok: true})
				current = updateModel(t, current, updateNoticeFactMessage{})
				current.screen, current.quotaNow = screenQuota, quotaTableTestNow()
				current.quota = quotaFact{state: quotaReady, rows: quotaNormalTableTestRows()}
				current = updateModel(t, current, tea.WindowSizeMsg{Width: size[0], Height: size[1]})
				view := current.View().Content
				assertShellFrame(t, view, size[0], size[1])
				if view != current.View().Content {
					t.Fatal("fixed-now rendering changed")
				}
				colored := profile.profile == colorprofile.TrueColor && profile.known && !profile.noColor && !profile.ascii && !profile.noTTY
				if strings.Contains(view, "38;2;") != colored || strings.Contains(view, "48;2;") {
					t.Fatalf("palette capacity gate changed: %q", view)
				}
				if profile.noTTY {
					if strings.Contains(strings.Join(quotaReadyLines(current.quota.rows, current.quotaNow, current.contextContentWidth(), current.styles), "\n"), "\x1b") {
						t.Fatal("plain quota data emitted ANSI")
					}
					if !strings.Contains(stripRenderStyles(view), "Refresh All [selected]") || !strings.Contains(stripRenderStyles(view), "Quota Status [focused]") {
						t.Fatal("plain shell lost existing text fallbacks")
					}
				}
				presentation := current.contextPresentation()
				if size[0] >= 80 {
					if len(presentation.lines) != 14 || current.contextOffset != 0 || len(presentation.lines) > current.contextHeight() {
						t.Fatalf("normal dataset scrolls: lines=%d height=%d offset=%d", len(presentation.lines), current.contextHeight(), current.contextOffset)
					}
					plain := stripRenderStyles(view)
					for _, line := range presentation.lines {
						if !strings.Contains(plain, stripRenderStyles(line)) {
							t.Fatalf("full shell lost a table line: %q", line)
						}
					}
					for _, token := range []string{"99%", "96%", "93%", "90%", "87%", "84%", "81%", "78%", "75%", "72%", "69%", "66%", "63%", "60%", "57%"} {
						if strings.Count(plain, token) != 1 {
							t.Fatalf("bucket value missing/duplicated: %s", token)
						}
					}
					if size[0] == 80 {
						if current.contextContentWidth() != 78 || current.contextHeight() != 19 {
							t.Fatalf("shell budget changed: %#v", current.layout)
						}
						t.Logf("Actual full-shell 80x24 (%s):\n%s", profile.name, plain)
						table := projectQuotaRows(current.quota.rows)
						for accountIndex, account := range table.accounts {
							for rowIndex, row := range account.rows {
								for _, fact := range row.facts {
									t.Logf("bucket=%s owner=%d row=%d column=%s percent=%s reset=%s", fact.BucketID, accountIndex, rowIndex, quotaWindow(fact), strings.TrimSpace(quotaPercent(fact.RemainingMicros)), quotaResetText(fact.ResetAt, current.quotaNow))
								}
							}
						}
					}
				} else {
					current = updateModel(t, current, keyCode(tea.KeyEnd))
					if current.contextOffset == 0 || !strings.Contains(stripRenderStyles(current.View().Content), "57%") {
						t.Fatal("fallback last bucket is not reachable by scroll")
					}
				}
			})
		}
	}
}
