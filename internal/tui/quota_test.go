package tui

import (
	"context"
	"errors"
	"math/rand"
	"os"
	"reflect"
	"strings"
	"testing"
	"testing/quick"
	"time"
	"unicode/utf8"

	coreaccounts "github.com/abenzerps/w8ro/internal/core/accounts"
	coremodels "github.com/abenzerps/w8ro/internal/core/models"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

func TestQuotaNavigationAndContextualKeys(t *testing.T) {
	reader := &headerQuotaStub{}
	current := modelAtSize(96, 28)
	current.header.Quota = reader
	current.selection = 3

	rootFooter := stripRenderStyles(current.View().Content)
	if !strings.Contains(rootFooter, "Enter Open") {
		t.Fatalf("openable selection did not advertise Enter: %q", rootFooter)
	}
	help := updateModel(t, current, keyText("?"))
	if !strings.Contains(
		strings.Join(help.contextPresentation().lines, "\n"),
		"Enter  Open Quota Status",
	) {
		t.Fatal("contextual help omitted Enter for an implemented section")
	}
	current.selection = 3
	updated, command := current.Update(keyCode(tea.KeyEnter))
	current = updated.(model)
	if command == nil || current.screen != screenQuota ||
		current.quota.state != quotaLoading {
		t.Fatalf("quota screen did not open in loading state: %#v", current)
	}
	message := quotaLoadMessageFromCommand(t, command)
	if !message.ok || reader.calls != 1 {
		t.Fatalf("quota command = %#v, calls=%d", message, reader.calls)
	}
	if current.quotaMinuteTick() == nil || current.quotaTickGeneration == 0 {
		t.Fatal("quota screen did not start its minute tick lifecycle")
	}
	current = updateModel(t, current, message)
	current = updateModel(t, current, keyText("q"))
	if current.screen != screenRoot || current.selection != 3 {
		t.Fatalf("q did not return to selected root entry: %#v", current)
	}

	updated, command = current.Update(keyText("q"))
	if command == nil {
		t.Fatal("root q did not quit")
	}
	if _, ok := command().(tea.QuitMsg); !ok {
		t.Fatalf("root q command = %T", command())
	}
	root := updated.(model)
	beforeView := root.View().Content
	root = updateModel(t, root, keyCode(tea.KeyEscape))
	if root.View().Content != beforeView {
		t.Fatal("root Esc changed the model")
	}
}

func TestQuotaScreenBackAndHelpPrecedence(t *testing.T) {
	for _, backKey := range []tea.KeyPressMsg{
		keyText("q"),
		keyCode(tea.KeyEscape),
	} {
		current := modelAtSize(72, 20)
		current.selection = 3
		updated, command := current.Update(keyCode(tea.KeyEnter))
		if command == nil {
			t.Fatal("quota screen open returned no load command")
		}
		current = updated.(model)
		current = updateModel(t, current, keyText("?"))
		if !current.helpVisible || current.screen != screenQuota {
			t.Fatal("help did not open over quota screen")
		}
		current = updateModel(t, current, backKey)
		if current.helpVisible || current.screen != screenQuota {
			t.Fatal("back key did not close help before leaving quota")
		}
		current = updateModel(t, current, backKey)
		if current.screen != screenRoot {
			t.Fatal("second back key did not return to root")
		}
	}
}

func TestQuotaPresentationStatesOrderAndErrorRedaction(t *testing.T) {
	now := time.Date(2026, 7, 31, 9, 0, 0, 0, time.UTC)
	remainingA := int64(750000)
	remainingB := int64(125000)
	rows := []QuotaRow{
		{
			ProviderID:      "provider-z",
			AccountID:       "account-z",
			AccountLabel:    "user-z",
			BucketID:        "family-z",
			RemainingMicros: &remainingA,
		},
		{
			ProviderID:      "provider-a",
			AccountID:       "account-a",
			AccountLabel:    "user-a",
			BucketID:        "family-a",
			RemainingMicros: &remainingB,
			ResetAt:         "2026-07-31T10:00:00Z",
		},
	}
	ready := quotaPresentation(
		quotaFact{state: quotaReady, rows: rows},
		now,
		120,
		quotaPlainTestStyles(),
	)
	first := strings.Index(strings.Join(ready.lines, "\n"), "user-z")
	second := strings.Index(strings.Join(ready.lines, "\n"), "user-a")
	if first < 0 || second <= first ||
		!strings.Contains(strings.Join(ready.lines, "\n"), "family-z") ||
		!strings.Contains(strings.Join(ready.lines, "\n"), "family-a") {
		t.Fatalf("quota rows were reordered or lost: %#v", ready.lines)
	}

	states := []struct {
		fact quotaFact
		text string
	}{
		{quotaFact{state: quotaLoading}, "Loading quota status…"},
		{quotaFact{state: quotaEmpty}, "No Personal quota data is available."},
		{quotaFact{state: quotaUnavailable}, "Quota status could not be read."},
	}
	for _, state := range states {
		got := strings.Join(quotaPresentation(
			state.fact,
			now,
			120,
			quotaPlainTestStyles(),
		).lines, "\n")
		if got != state.text {
			t.Fatalf("state %d = %q, want %q", state.fact.state, got, state.text)
		}
	}

	reader := &headerQuotaStub{err: errors.New(
		"/private/state.json credential=secret provider-body",
	)}
	message := loadQuota(reader, time.Second)().(quotaMessage)
	current := modelAtSize(96, 28)
	current.screen = screenQuota
	current.quota = quotaFact{state: quotaLoading}
	current = updateModel(t, current, message)
	rendered := current.View().Content
	if current.quota.state != quotaUnavailable ||
		strings.Contains(rendered, "state.json") ||
		strings.Contains(rendered, "secret") ||
		strings.Contains(rendered, "provider-body") {
		t.Fatalf("read error leaked into presentation: %q", rendered)
	}
}

func TestQuotaRowOpaqueFactsUseDomainBoundsWithoutWindowAllowlist(t *testing.T) {
	remaining := int64(500_000)
	groupOrdinal := uint16(63)
	valid := QuotaRow{
		ProviderID: "fictional", AccountID: "account-a", AccountLabel: "user-a",
		BucketID: "opaque-bucket", Window: "monthly", GroupLabel: "Opaque group",
		GroupOrdinal: &groupOrdinal, BucketLabel: "Monthly bucket", RemainingMicros: &remaining,
		Freshness: "fresh", CapturedAt: "2026-01-02T11:30:00Z",
	}
	if !valid.valid() {
		t.Fatal("valid provider-opaque quota row rejected")
	}
	stale := valid
	stale.Freshness = "stale"
	if !stale.valid() {
		t.Fatal("valid stale quota row rejected")
	}
	for _, mutate := range []func(*QuotaRow){
		func(row *QuotaRow) { row.BucketID = "bad bucket" },
		func(row *QuotaRow) { row.Window = strings.Repeat("w", 65) },
		func(row *QuotaRow) { row.GroupLabel = strings.Repeat("g", 257) },
		func(row *QuotaRow) { row.BucketLabel = "control\nlabel" },
		func(row *QuotaRow) { row.AccountLabel = strings.Repeat("a", 257) },
		func(row *QuotaRow) { row.AccountLabel = "control\nlabel" },
		func(row *QuotaRow) { row.AccountLabel = "" },
		func(row *QuotaRow) { row.Freshness = "" },
		func(row *QuotaRow) { row.Freshness = "unknown" },
		func(row *QuotaRow) { row.CapturedAt = "" },
		func(row *QuotaRow) { row.CapturedAt = "2026-01-02T11:30:00+03:00" },
		func(row *QuotaRow) {
			invalid := uint16(64)
			row.GroupOrdinal = &invalid
		},
	} {
		row := valid
		mutate(&row)
		if row.valid() {
			t.Fatalf("invalid opaque quota row accepted: %#v", row)
		}
	}
}

func TestQuotaPresentationKeepsUnlabeledOrdinalGroupsDistinct(t *testing.T) {
	rows := quotaAssociationTestRows()[6:10]
	table := projectQuotaRows(rows)
	if len(table.accounts) != 1 || len(table.accounts[0].rows) != 4 {
		t.Fatalf("ordinal/label identities collapsed: %#v", table)
	}
	labels := quotaAccountLabels(table.accounts[0], 28)
	seen := make(map[string]bool)
	for _, label := range labels {
		if !strings.HasPrefix(label, "n/a") || seen[label] {
			t.Fatalf("ambiguous absent/literal group labels: %q", labels)
		}
		seen[label] = true
	}
}

func TestQuotaLoadIsBoundedReadOnlyAndReloadsOnlyOnOpen(t *testing.T) {
	blocked := &blockingQuotaReader{}
	message := loadQuota(blocked, time.Millisecond)().(quotaMessage)
	if message.ok || blocked.calls != 1 {
		t.Fatalf("bounded load = %#v, calls=%d", message, blocked.calls)
	}

	reader := &headerQuotaStub{}
	current := modelAtSize(96, 28)
	current.header.Quota = reader
	current.selection = 3
	for range 2 {
		updated, command := current.Update(keyCode(tea.KeyEnter))
		current = updated.(model)
		message = quotaLoadMessageFromCommand(t, command)
		current = updateModel(t, current, message)
		if current.quota.state != quotaEmpty {
			t.Fatalf("empty read state = %d", current.quota.state)
		}
		current = updateModel(t, current, keyCode(tea.KeyEscape))
	}
	if reader.calls != 2 {
		t.Fatalf("quota reads = %d, want one per open", reader.calls)
	}
	if reader.networkCalls != 0 || reader.mutationCalls != 0 {
		t.Fatalf(
			"quota screen caused network=%d mutation=%d",
			reader.networkCalls,
			reader.mutationCalls,
		)
	}
	if command := current.Init(); command == nil {
		t.Fatal("header init command unexpectedly nil")
	} else if reader.calls != 2 {
		t.Fatal("root initialization read quota")
	}
}

type blockingQuotaReader struct {
	calls int
}

func (reader *blockingQuotaReader) ReadQuotaStatus(
	ctx context.Context,
) ([]QuotaRow, error) {
	reader.calls++
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestTUIQuotaPresentationOwnsNoProviderOrAccountKindRule(t *testing.T) {
	for _, name := range []string{"model.go", "interaction.go", "quota.go", "render.go"} {
		content, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		source := string(content)
		for _, forbidden := range []string{"google-gemini", "\"personal\"", "AccountKind"} {
			if strings.Contains(source, forbidden) {
				t.Fatalf("%s contains a forbidden domain-rule token %q", name, forbidden)
			}
		}
	}
}

func TestQuotaScreenSizeMatrixRemainsBoundedWhileScrolled(t *testing.T) {
	rows := make([]QuotaRow, 24)
	for index := range rows {
		remaining := int64(index)
		rows[index] = QuotaRow{
			ProviderID:      "provider",
			AccountID:       "account",
			AccountLabel:    "user@example.invalid",
			BucketID:        "family",
			Window:          "weekly-\u202e" + strings.Repeat("w", index+1),
			GroupLabel:      "Group " + strings.Repeat("g", index+1),
			RemainingMicros: &remaining,
		}
	}
	for _, size := range [][2]int{
		{120, 36}, {96, 28}, {72, 20}, {54, 14}, {40, 12},
	} {
		for _, style := range []styleSheet{
			knownStyleSheet(true, true, false),
			knownStyleSheet(false, true, false),
			knownStyleSheet(true, false, false),
			knownStyleSheet(true, false, true),
		} {
			current := modelAtSize(size[0], size[1])
			current.styles = style
			current.screen = screenQuota
			current.quota = quotaFact{state: quotaReady, rows: rows}
			current.quotaNow = time.Date(2026, 8, 22, 12, 0, 0, 0, time.UTC)
			current.focus = focusContext
			current.contextOffset = 10
			current = current.normalized()
			assertShellFrame(t, current.View().Content, size[0], size[1])
		}
	}
}

func TestQuotaPresentationRedactsRawAccountID(t *testing.T) {
	remaining := int64(300_000)
	rows := []QuotaRow{
		{
			ProviderID:      "provider-test",
			AccountID:       "acct_abc123",
			AccountLabel:    "developer",
			BucketID:        "gemini-pro",
			RemainingMicros: &remaining,
		},
	}
	presentation := quotaPresentation(
		quotaFact{state: quotaReady, rows: rows},
		time.Date(2026, 8, 22, 12, 0, 0, 0, time.UTC),
		120,
		quotaPlainTestStyles(),
	)
	joined := strings.Join(presentation.lines, "\n")
	for _, line := range presentation.lines {
		if strings.Contains(line, "acct_abc123") {
			t.Fatalf("quota presentation leaked raw account ID: %q", line)
		}
	}
	if !strings.Contains(joined, "developer") {
		t.Fatalf("quota presentation omitted account label: %q", joined)
	}
}

func TestQuotaLabelsMatchProjectedAccountLabelRegression(t *testing.T) {
	for _, rawLabel := range []string{"alice@example.com", "a@b@c", "@x", "John Doe @example.com"} {
		t.Run(rawLabel, func(t *testing.T) {
			displayLabel, err := coreaccounts.ParseDisplayLabel(rawLabel)
			if err != nil {
				t.Fatal(err)
			}
			quotaLabel, err := coremodels.ParseQuotaLabel(displayLabel.String())
			if err != nil {
				t.Fatal(err)
			}
			row := QuotaRow{ProviderID: "provider", AccountID: "account", AccountLabel: quotaLabel.String(), BucketID: "bucket", Window: "pulse", RemainingMicros: quotaTestMicros(500000)}
			if got := quotaAccountHeading(row.AccountLabel, "", 120, quotaPlainTestStyles()); got != rawLabel {
				t.Fatalf("account label derived again: %q", got)
			}
			if quotaGroupCellLabel(row) != "n/a" {
				t.Fatal("absent group fallback changed")
			}
			row.GroupLabel = "Standard Models"
			if quotaGroupCellLabel(row) != "Standard Models" {
				t.Fatal("opaque group changed")
			}
			lines := quotaReadyLines([]QuotaRow{row}, quotaTableTestNow(), 120, quotaPlainTestStyles())
			if len(lines) != 2 || !strings.HasPrefix(lines[0], "Account") || !strings.Contains(lines[1], rawLabel) || !strings.Contains(lines[1], "Standard Models") || strings.Contains(strings.Join(lines, "\n"), "provider") {
				t.Fatalf("table label projection: %q", lines)
			}
		})
	}
}

func TestQuotaPresentationGoldenUsesGroupedMinuteGranularity(t *testing.T) {
	rows := []QuotaRow{
		{ProviderID: "p", AccountID: "a", AccountLabel: "user", BucketID: "a", Window: "pulse", GroupLabel: "First", RemainingMicros: quotaTestMicros(965000), ResetAt: "2026-01-02T16:26:00Z"},
		{ProviderID: "p", AccountID: "a", AccountLabel: "user", BucketID: "b", Window: "cycle", GroupLabel: "First", RemainingMicros: quotaTestMicros(881000), ResetAt: "2026-01-07T17:00:00Z"},
	}
	lines := quotaReadyLines(rows, quotaTableTestNow(), 50, quotaPlainTestStyles())
	want := []string{"Account  Pool    pulse          cycle", "user     First    96% ↻ 4h 26m   88% ↻  5d 5h"}
	if !equalStrings(lines, want) {
		t.Fatalf("grouped minute table\n got: %q\nwant: %q", lines, want)
	}
}

func TestQuotaPresentationHierarchyAndGlobalColumnsGolden(t *testing.T) {
	rows := []QuotaRow{
		{ProviderID: "p", AccountID: "a", AccountLabel: "alpha", BucketID: "a", Window: "x", GroupLabel: "First", RemainingMicros: quotaTestMicros(500000), ResetAt: "2026-01-02T12:04:00Z"},
		{ProviderID: "p", AccountID: "a", AccountLabel: "alpha", BucketID: "b", Window: "monthly", GroupLabel: "Second"},
		{ProviderID: "p", AccountID: "b", AccountLabel: "beta", BucketID: "c", Window: "day", GroupLabel: "Third", RemainingMicros: quotaTestMicros(0), ResetAt: "2026-01-02T12:00:30Z"},
	}
	lines := quotaReadyLines(rows, quotaTableTestNow(), 60, quotaPlainTestStyles())
	want := []string{"Account  Pool    x           monthly     day", "alpha    First    50% ↻  4m  —           —", "         Second  —              —     —  —", "", "beta     Third   —           —             0% ↻ <1m"}
	if !equalStrings(lines, want) {
		t.Fatalf("global columns\n got: %q\nwant: %q", lines, want)
	}
}

func TestQuotaInformationArchitectureScenarioGoldens(t *testing.T) {
	for _, test := range []struct {
		name   string
		rows   []QuotaRow
		counts []int
	}{
		{"one_group_single_account", quotaNormalTableTestRows()[:2], []int{1}},
		{"two_groups_uneven_buckets", quotaNormalTableTestRows()[:5], []int{3}},
		{"three_groups_multiple_accounts", quotaNormalTableTestRows(), []int{3, 3, 3}},
	} {
		t.Run(test.name, func(t *testing.T) {
			table := projectQuotaRows(test.rows)
			if len(table.accounts) != len(test.counts) {
				t.Fatalf("account blocks: %#v", table)
			}
			for index, count := range test.counts {
				if len(table.accounts[index].rows) != count {
					t.Fatalf("group rows: %#v", table.accounts[index])
				}
			}
			lines := quotaReadyLines(test.rows, quotaTableTestNow(), 78, quotaPlainTestStyles())
			blanks := 0
			for _, line := range lines {
				if line == "" {
					blanks++
				}
				if lipgloss.Width(line) > 78 {
					t.Fatalf("overflow: %q", line)
				}
			}
			if blanks != len(test.counts)-1 || lines[len(lines)-1] == "" {
				t.Fatalf("account spacing: %q", lines)
			}
		})
	}
}

func TestQuotaGaugeFormulaAndSemanticStyles(t *testing.T) {
	value := func(micros int64) *int64 { return &micros }
	for _, test := range []struct {
		name      string
		remaining *int64
		width     int
		want      string
	}{
		{name: "zero_width", remaining: value(500_000), width: 0, want: ""},
		{name: "absent", width: 8, want: "────────"},
		{name: "zero", remaining: value(0), width: 8, want: "╸───────"},
		{name: "below_first_step", remaining: value(124_999), width: 8, want: "╸───────"},
		{name: "first_step", remaining: value(125_000), width: 8, want: "━╸──────"},
		{name: "half", remaining: value(500_000), width: 8, want: "━━━━╸───"},
		{name: "below_full", remaining: value(999_999), width: 8, want: "━━━━━━━╸"},
		{name: "full", remaining: value(1_000_000), width: 8, want: "━━━━━━━━"},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := quotaGauge(test.remaining, test.width, quotaPlainTestStyles())
			if got != test.want {
				t.Fatalf("quotaGauge() = %q, want %q", got, test.want)
			}
			if gotWidth := lipgloss.Width(got); gotWidth != test.width {
				t.Fatalf("quotaGauge() width = %d, want %d", gotWidth, test.width)
			}
		})
	}

	remaining := int64(500_000)
	dark := knownStyleSheet(true, true, false)
	light := knownStyleSheet(false, true, false)
	darkPalette := newPalette(true, true)
	lightPalette := newPalette(false, true)
	for name, themed := range map[string]struct {
		styles  styleSheet
		palette palette
	}{
		"dark":  {styles: dark, palette: darkPalette},
		"light": {styles: light, palette: lightPalette},
	} {
		t.Run(name+"_palette_roles", func(t *testing.T) {
			if themed.styles.quotaGaugeAccent.GetForeground() != themed.palette.accentStrong {
				t.Fatalf("quota accent foreground = %v, want %v", themed.styles.quotaGaugeAccent.GetForeground(), themed.palette.accentStrong)
			}
			if themed.styles.quotaGaugeTrack.GetForeground() != themed.palette.track {
				t.Fatalf("quota track foreground = %v, want %v", themed.styles.quotaGaugeTrack.GetForeground(), themed.palette.track)
			}
			if themed.styles.quotaGaugeAccent.GetForeground() == themed.styles.quotaGaugeTrack.GetForeground() {
				t.Fatal("quota gauge accent and track palette roles collapsed")
			}
		})
	}
	darkGauge := quotaGauge(&remaining, 8, dark)
	lightGauge := quotaGauge(&remaining, 8, light)
	for name, styled := range map[string]struct {
		styles styleSheet
		gauge  string
	}{
		"dark":  {styles: dark, gauge: darkGauge},
		"light": {styles: light, gauge: lightGauge},
	} {
		t.Run(name, func(t *testing.T) {
			if !strings.Contains(
				styled.gauge,
				styled.styles.segment(styled.styles.quotaGaugeAccent, "━━━━╸"),
			) || !strings.Contains(
				styled.gauge,
				styled.styles.segment(styled.styles.quotaGaugeTrack, "───"),
			) {
				t.Fatalf("quota gauge did not preserve semantic style segments: %q", styled.gauge)
			}
			if stripped := stripRenderStyles(styled.gauge); stripped != "━━━━╸───" {
				t.Fatalf("styled gauge glyphs = %q", stripped)
			}
		})
	}
	if darkGauge == lightGauge {
		t.Fatal("dark and light gauges did not use their distinct palette colors")
	}
	for name, styles := range map[string]styleSheet{
		"no_color":   knownStyleSheet(true, false, false),
		"plain_text": knownStyleSheet(true, false, true),
	} {
		t.Run(name, func(t *testing.T) {
			gauge := quotaGauge(&remaining, 8, styles)
			if gauge != "━━━━╸───" || strings.Contains(gauge, "\x1b") {
				t.Fatalf("%s gauge = %q", name, gauge)
			}
		})
	}
}

func TestQuotaAccountHeadingResponsiveStyleGoldens(t *testing.T) {
	for _, test := range []struct {
		width int
		want  string
	}{{20, "account · provider"}, {19, "account · provider"}, {12, "acc… · prov…"}} {
		if got := quotaAccountHeading("account", "provider", test.width, quotaPlainTestStyles()); got != test.want {
			t.Fatalf("compact heading = %q, want %q", got, test.want)
		}
	}
	for width := 0; width <= 64; width++ {
		got := quotaAccountHeading("account-label", "provider-id", width, quotaPlainTestStyles())
		if !utf8.ValidString(got) || lipgloss.Width(got) > width {
			t.Fatalf("width %d: %q", width, got)
		}
	}
	for _, styles := range []styleSheet{knownStyleSheet(true, true, false), knownStyleSheet(false, true, false), knownStyleSheet(true, false, false), knownStyleSheet(true, false, true)} {
		got := quotaAccountHeading("alpha", "provider", 30, styles)
		if stripRenderStyles(got) != "alpha · provider" || !strings.Contains(got, styles.segment(styles.quotaAccountLabel, "alpha")) || !strings.Contains(got, styles.segment(styles.quotaHeaderMuted, " · provider")) {
			t.Fatalf("compact semantic heading: %q", got)
		}
	}
}

func TestQuotaSemanticStylesSurviveFullRenderComposition(t *testing.T) {
	for _, styles := range []styleSheet{knownStyleSheet(true, true, false), knownStyleSheet(false, true, false)} {
		current := modelAtSize(96, 28)
		current.styles = styles
		current.screen = screenQuota
		current.quotaNow = quotaTableTestNow()
		current.quota = quotaFact{state: quotaReady, rows: []QuotaRow{{ProviderID: "p", AccountID: "account", AccountLabel: "alpha", BucketID: "bucket", Window: "pulse", GroupLabel: "Models", RemainingMicros: quotaTestMicros(500000), ResetAt: "2026-01-02T13:00:00Z"}}}
		current = current.normalized()
		got := current.View().Content
		for _, segment := range []string{styles.segment(styles.quotaAccountLabel, "alpha  "), styles.segment(styles.quotaGaugeAccent, "━━━━━━━━━━━━━━━━━━━━╸"), styles.segment(styles.quotaGaugeTrack, "───────────────────")} {
			if !strings.Contains(got, segment) {
				t.Fatalf("full shell lost semantic segment %q: %q", segment, got)
			}
		}
		if strings.Contains(stripRenderStyles(got), "provider") {
			t.Fatal("single provider unexpectedly visible")
		}
	}
}

func TestQuotaPercentAndResetTextContract(t *testing.T) {
	value := func(micros int64) *int64 { return &micros }
	for _, test := range []struct {
		remaining *int64
		want      string
	}{
		{want: "   —"},
		{remaining: value(0), want: "  0%"},
		{remaining: value(500_000), want: " 50%"},
		{remaining: value(1_000_000), want: "100%"},
	} {
		if got := quotaPercent(test.remaining); got != test.want {
			t.Fatalf("quotaPercent() = %q, want %q", got, test.want)
		}
	}

	now := time.Date(2026, 8, 22, 12, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		name  string
		value string
		now   time.Time
		want  string
	}{
		{name: "absent", now: now, want: "—"},
		{name: "absent_now", value: "2026-08-22T13:00:00Z", want: "—"},
		{name: "due", value: "2026-08-22T11:59:59Z", now: now, want: "due"},
		{name: "sub_minute", value: "2026-08-22T12:00:59Z", now: now, want: "<1m"},
		{name: "floored_minutes", value: "2026-08-22T12:02:59Z", now: now, want: "2m"},
		{name: "days_hours", value: "2026-08-23T14:00:00Z", now: now, want: "1d 2h"},
		{name: "at_most_two_components", value: "2026-08-24T14:03:00Z", now: now, want: "2d 2h"},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := quotaResetText(test.value, test.now)
			if got != test.want || strings.Contains(got, "reset") || strings.Contains(got, " in ") {
				t.Fatalf("quotaResetText() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestQuotaLayoutDegradesInContractOrderAndRemainsBounded(t *testing.T) {
	rows := quotaNormalTableTestRows()
	table := projectQuotaRows(rows)
	for _, test := range []struct {
		width, gauge int
		fallback     bool
	}{{141, 40, false}, {77, 8, false}, {76, 0, false}, {59, 0, false}, {58, 0, true}} {
		layout := newQuotaTableLayout(table, quotaTableTestNow(), test.width)
		if layout.gaugeWidth != test.gauge || layout.fallback != test.fallback {
			t.Fatalf("width %d: layout %#v", test.width, layout)
		}
	}
	for _, styles := range []styleSheet{knownStyleSheet(true, true, false), knownStyleSheet(false, true, false), knownStyleSheet(true, false, false), knownStyleSheet(true, false, true)} {
		for width := 0; width <= 160; width++ {
			for _, line := range quotaReadyLines(rows, quotaTableTestNow(), width, styles) {
				if !utf8.ValidString(line) || lipgloss.Width(line) > width {
					t.Fatalf("width %d: %q", width, line)
				}
			}
		}
	}
}

func TestQuotaPresentationFiveSizeFourProfileGoldens(t *testing.T) {
	for _, size := range [][2]int{{120, 36}, {96, 28}, {80, 24}, {72, 20}, {54, 14}, {40, 12}} {
		for _, profile := range []struct {
			name    string
			styles  styleSheet
			colored bool
		}{
			{"dark", knownStyleSheet(true, true, false), true}, {"light", knownStyleSheet(false, true, false), true}, {"no_color", knownStyleSheet(true, false, false), false}, {"plain_text", knownStyleSheet(true, false, true), false},
		} {
			t.Run(profile.name+"/"+renderSizeName(size[0], size[1]), func(t *testing.T) {
				current := modelAtSize(size[0], size[1])
				current.styles = profile.styles
				current.screen = screenQuota
				current.quota = quotaFact{state: quotaReady, rows: quotaNormalTableTestRows()}
				current.quotaNow = quotaTableTestNow()
				current = current.normalized()
				got := current.View().Content
				if got != current.View().Content {
					t.Fatal("fixed-now rendering is nondeterministic")
				}
				assertShellFrame(t, got, size[0], size[1])
				if current.layout.Mode == layoutTooSmall {
					if !strings.Contains(stripRenderStyles(got), tooSmallText) {
						t.Fatal("missing too-small fallback")
					}
					return
				}
				lines := current.contextPresentation().lines
				if lines[0] != "Refresh All" || lines[1] != "" {
					t.Fatalf("action/table spacing: %q", lines)
				}
				if strings.Contains(strings.Join(lines, "\n"), "\x1b") != profile.colored {
					t.Fatal("profile styling drift")
				}
				for _, line := range lines {
					if lipgloss.Width(line) > current.contextContentWidth() {
						t.Fatalf("pane overflow: %q", line)
					}
				}
				for _, box := range []string{"┌", "┐", "└", "┘", "│", "├", "┤", "┬", "┴", "┼"} {
					if strings.Contains(strings.Join(lines, ""), box) {
						t.Fatalf("box glyph: %q", box)
					}
				}
			})
		}
	}
}

func TestQuotaPresentationKeepsMissingFactsAndNeutralizesFormatCharacters(t *testing.T) {
	rows := []QuotaRow{
		{ProviderID: "provider\u202e", AccountID: "account-a", AccountLabel: "user-a\u202e", BucketID: "bucket-a\u202e", Freshness: "fresh", CapturedAt: "2026-01-02T11:30:00Z"},
		{ProviderID: "provider", AccountID: "account-b", AccountLabel: "user-b", BucketID: "bucket-b", Window: "Opaque\u202e", GroupLabel: "Group\u202e" + strings.Repeat("g", 80), BucketLabel: "Bucket\u202e", RemainingMicros: quotaTestMicros(500000), ResetAt: "2026-01-02T13:00:00Z", Freshness: "fresh", CapturedAt: "2026-01-02T11:30:00Z"},
		{ProviderID: "provider", AccountID: "account-c", AccountLabel: "user-c", BucketID: "bucket-c", GroupLabel: "Bucket labels", BucketLabel: "Bucket\u202e label", Freshness: "fresh", CapturedAt: "2026-01-02T11:30:00Z"},
	}
	for _, row := range rows {
		if !row.valid() {
			t.Fatalf("optional/format fact rejected: %#v", row)
		}
	}
	loaded := loadQuota(&headerQuotaStub{rows: rows}, time.Second)().(quotaMessage)
	if !loaded.ok || len(loaded.rows) != len(rows) {
		t.Fatal("read boundary dropped optional rows")
	}
	lines := quotaReadyLines(rows, quotaTableTestNow(), 52, quotaPlainTestStyles())
	joined := strings.Join(lines, "\n")
	for _, required := range []string{"user-a", "provider�", "bucket-a", "n/a", "user-b", "Opaque", "user-c", "Bucket", "—"} {
		if !strings.Contains(joined, required) {
			t.Fatalf("missing %q: %q", required, joined)
		}
	}
	if strings.ContainsRune(joined, '\u202e') || !strings.ContainsRune(joined, '\ufffd') {
		t.Fatal("format characters were not neutralized")
	}
	for _, line := range lines {
		if lipgloss.Width(line) > 52 {
			t.Fatalf("pane overflow: %q", line)
		}
	}
	if len(projectQuotaRows(rows).accounts) != 3 {
		t.Fatal("missing-fact owner dropped")
	}
}

func TestQuotaMinuteTickUpdatesModelTimeAndRejectsStaleChains(t *testing.T) {
	current := modelAtSize(96, 28)
	current.screen = screenQuota
	remaining := int64(500_000)
	current.quota = quotaFact{state: quotaReady, rows: []QuotaRow{{
		ProviderID: "provider", AccountID: "account", AccountLabel: "user",
		BucketID: "bucket", RemainingMicros: &remaining,
		ResetAt: "2026-08-22T12:02:00Z",
	}}}
	current.quotaTickGeneration = 7
	current.quotaNow = time.Date(2026, 8, 22, 12, 0, 0, 0, time.UTC)
	current = current.normalized()
	if current.quotaMinuteTick() == nil {
		t.Fatal("active quota screen did not schedule a minute tick")
	}
	beforeLines := current.contextPresentation().lines
	if len(beforeLines) == 0 || !strings.HasSuffix(
		stripRenderStyles(beforeLines[len(beforeLines)-1]),
		"↻ 2m",
	) {
		t.Fatalf("initial countdown missing: %#v", beforeLines)
	}

	updated, command := current.Update(quotaMinuteTickMessage{
		generation: 7,
		now:        time.Date(2026, 8, 22, 12, 1, 47, 0, time.UTC),
	})
	current = updated.(model)
	if command == nil || !current.quotaNow.Equal(
		time.Date(2026, 8, 22, 12, 1, 0, 0, time.UTC),
	) {
		t.Fatalf("minute tick did not update/reschedule: now=%s command=%v", current.quotaNow, command)
	}
	afterLines := current.contextPresentation().lines
	if len(afterLines) == 0 || !strings.HasSuffix(
		stripRenderStyles(afterLines[len(afterLines)-1]),
		"↻ 1m",
	) {
		t.Fatalf("minute tick did not refresh the countdown: %#v", afterLines)
	}

	before := current
	updated, command = current.Update(quotaMinuteTickMessage{
		generation: 6,
		now:        time.Date(2026, 8, 22, 12, 2, 0, 0, time.UTC),
	})
	stale := updated.(model)
	if command != nil || !stale.quotaNow.Equal(before.quotaNow) {
		t.Fatal("stale quota tick changed state or continued its chain")
	}

	root := current.backToRoot()
	updated, command = root.Update(quotaMinuteTickMessage{
		generation: 7,
		now:        time.Date(2026, 8, 22, 12, 2, 0, 0, time.UTC),
	})
	if command != nil || !updated.(model).quotaNow.Equal(root.quotaNow) {
		t.Fatal("off-screen quota tick changed state or continued its chain")
	}

	content, err := os.ReadFile("quota.go")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(content), "time.Now(") {
		t.Fatal("quota rendering source reads the wall clock")
	}
}

func TestDisplayLabelDomainIsContainedByQuotaLabelDomain(t *testing.T) {
	accepted := 0
	property := func(candidate string) bool {
		displayLabel, err := coreaccounts.ParseDisplayLabel(candidate)
		if err != nil {
			return true
		}
		accepted++
		_, err = coremodels.ParseQuotaLabel(displayLabel.String())
		return err == nil
	}
	err := quick.Check(property, &quick.Config{
		MaxCount: 5_000,
		Rand:     rand.New(rand.NewSource(122)),
	})
	if err != nil {
		t.Fatal(err)
	}
	if accepted < 1_000 {
		t.Fatalf("property generator exercised only %d valid DisplayLabel values", accepted)
	}
}

func quotaLoadMessageFromCommand(t *testing.T, command tea.Cmd) quotaMessage {
	t.Helper()
	if command == nil {
		t.Fatal("quota open returned no command")
	}
	result := command()
	batch, ok := result.(tea.BatchMsg)
	if !ok || len(batch) != 2 {
		t.Fatalf("quota open command = %T, want two-command batch", result)
	}
	first := batch[0]()
	message, ok := first.(quotaMessage)
	if !ok {
		t.Fatalf("first quota batch command = %T", first)
	}
	return message
}

func quotaPlainTestStyles() styleSheet {
	return knownStyleSheet(true, false, false)
}

func equalStrings(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

type capturingQuotaReader struct {
	rows       []QuotaRow
	err        error
	calls      int
	ctx        context.Context
	deadline   time.Time
	hasDead    bool
	errInRead  error
	returnRows bool
}

func (reader *capturingQuotaReader) ReadQuotaStatus(ctx context.Context) ([]QuotaRow, error) {
	reader.calls++
	reader.ctx = ctx
	reader.deadline, reader.hasDead = ctx.Deadline()
	reader.errInRead = ctx.Err()
	if reader.returnRows {
		return reader.rows, reader.err
	}
	return nil, reader.err
}

func TestLoadQuotaContract(t *testing.T) {
	remA := int64(500_000)
	remB := int64(250_000)
	validA := QuotaRow{
		ProviderID: "prov-a", AccountID: "acc-1", AccountLabel: "user-1",
		BucketID: "daily", RemainingMicros: &remA,
		Freshness: "fresh", CapturedAt: "2026-01-02T11:30:00Z",
	}
	validB := QuotaRow{
		ProviderID: "prov-b", AccountID: "acc-2", AccountLabel: "user-2",
		BucketID: "weekly", RemainingMicros: &remB,
		Freshness: "stale", CapturedAt: "2026-01-02T09:30:00Z",
	}
	validC := QuotaRow{
		ProviderID: "prov-c", AccountID: "acc-3", AccountLabel: "user-3",
		BucketID:  "monthly",
		Freshness: "fresh", CapturedAt: "2026-01-02T11:30:00Z",
	}
	invalid := validA
	invalid.BucketID = "bad bucket"

	t.Run("nil_reader_and_non_positive_timeout", func(t *testing.T) {
		var typedNil *capturingQuotaReader
		for _, tc := range []struct {
			name    string
			reader  QuotaReader
			timeout time.Duration
		}{
			{"untyped_nil", nil, time.Second},
			{"typed_nil", typedNil, time.Second},
			{"zero_timeout", &capturingQuotaReader{rows: []QuotaRow{validA}, returnRows: true}, 0},
			{"negative_timeout", &capturingQuotaReader{rows: []QuotaRow{validA}, returnRows: true}, -time.Second},
		} {
			t.Run(tc.name, func(t *testing.T) {
				msg := loadQuota(tc.reader, tc.timeout)()
				got, ok := msg.(quotaMessage)
				if !ok || got.ok || got.rows != nil {
					t.Fatalf("got %#v (type %T), want zero quotaMessage", msg, msg)
				}
				if r, isStub := tc.reader.(*capturingQuotaReader); isStub && r != nil && r.calls != 0 {
					t.Fatalf("reader was called %d times, want 0", r.calls)
				}
			})
		}
	})

	t.Run("read_error_even_with_rows", func(t *testing.T) {
		reader := &capturingQuotaReader{
			rows:       []QuotaRow{validA},
			err:        errors.New("boom"),
			returnRows: true,
		}
		got := loadQuota(reader, time.Second)().(quotaMessage)
		if got.ok || got.rows != nil || reader.calls != 1 {
			t.Fatalf("got %#v calls=%d, want zero quotaMessage", got, reader.calls)
		}
		if !errors.Is(reader.ctx.Err(), context.Canceled) {
			t.Fatalf("context not canceled on error return: %v", reader.ctx.Err())
		}
	})

	t.Run("invalid_rows_rejected_at_any_index", func(t *testing.T) {
		for _, badIdx := range []int{0, 1, 2} {
			rows := []QuotaRow{validA, validB, validC}
			rows[badIdx] = invalid
			reader := &capturingQuotaReader{rows: rows, returnRows: true}
			got := loadQuota(reader, time.Second)().(quotaMessage)
			if got.ok || got.rows != nil {
				t.Fatalf("badIdx=%d: got %#v, want zero quotaMessage", badIdx, got)
			}
			if !errors.Is(reader.ctx.Err(), context.Canceled) {
				t.Fatalf("badIdx=%d: context not canceled on return: %v", badIdx, reader.ctx.Err())
			}
		}
	})

	t.Run("empty_nil_and_empty_slice", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			rows []QuotaRow
		}{
			{"nil_slice", nil},
			{"empty_slice", []QuotaRow{}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				reader := &capturingQuotaReader{rows: tc.rows, returnRows: true}
				got := loadQuota(reader, time.Second)().(quotaMessage)
				if !got.ok || len(got.rows) != 0 {
					t.Fatalf("got %#v, want ok=true with 0 rows", got)
				}
			})
		}
	})

	t.Run("valid_rows_copy_isolation_and_context_lifecycle", func(t *testing.T) {
		reader := &capturingQuotaReader{
			rows:       []QuotaRow{validA, validB},
			returnRows: true,
		}
		timeout := 2 * time.Second
		before := time.Now()
		raw := loadQuota(reader, timeout)()
		after := time.Now()

		got, ok := raw.(quotaMessage)
		if !ok || !got.ok || !reflect.DeepEqual(got.rows, []QuotaRow{validA, validB}) {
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

func TestQuotaStalePresentationDistinguishesStaleFromFreshAndFormatsCapturedAt(t *testing.T) {
	now := time.Date(2026, time.January, 2, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name       string
		capturedAt string
		now        time.Time
		want       string
	}{
		{"sub_minute", "2026-01-02T11:59:30Z", now, "<1m ago"},
		{"hours_and_minutes", "2026-01-02T09:30:00Z", now, "2h 30m ago"},
		{"days_and_hours", "2026-01-01T09:00:00Z", now, "1d 3h ago"},
		{"zero_now_falls_back_to_utc", "2026-01-02T09:30:00Z", time.Time{}, "2026-01-02 09:30 UTC"},
		{"clock_skew_future_falls_back_to_utc", "2026-01-02T13:15:00Z", now, "2026-01-02 13:15 UTC"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := quotaStaleAgeText(tc.capturedAt, tc.now); got != tc.want {
				t.Fatalf("quotaStaleAgeText(%q, %v) = %q, want %q", tc.capturedAt, tc.now, got, tc.want)
			}
		})
	}

	rows := quotaNormalTableTestRows()
	for index := range rows {
		if rows[index].AccountID == "sentinel-bravo" {
			rows[index].Freshness = "stale"
			rows[index].CapturedAt = "2026-01-02T09:30:00Z"
		}
	}

	// Plain table (80-wide content pane = 78) and narrow fallback (52) both place
	// the stale notice directly below the account label and before its first
	// bucket row, keeping every line within width.
	const wantStaleLine = "! Stale · last updated 2h 30m ago"
	for _, width := range []int{78, 52} {
		lines := quotaReadyLines(rows, now, width, quotaPlainTestStyles())
		joined := strings.Join(lines, "\n")
		if strings.Count(joined, wantStaleLine) != 1 {
			t.Fatalf("width=%d stale notice count mismatch:\n%s", width, joined)
		}
		labelIdx, noticeIdx, firstBucketIdx := -1, -1, -1
		for index, line := range lines {
			if lipgloss.Width(line) > width {
				t.Fatalf("width=%d overflowed: %q", width, line)
			}
			if strings.Contains(line, "bravo@example.invalid") {
				labelIdx = index
			} else if labelIdx >= 0 && noticeIdx < 0 && strings.Contains(line, wantStaleLine) {
				noticeIdx = index
			} else if labelIdx >= 0 && firstBucketIdx < 0 && strings.Contains(line, "Alpha pool") {
				firstBucketIdx = index
			}
		}
		if labelIdx < 0 || noticeIdx != labelIdx+1 || firstBucketIdx != labelIdx+2 {
			t.Fatalf("width=%d stale order label=%d notice=%d firstBucket=%d:\n%s", width, labelIdx, noticeIdx, firstBucketIdx, joined)
		}
	}

	// Narrow 54x14 plain viewport shows the stale notice on page 1 when the
	// first account is stale (before any of its bucket numbers).
	firstStaleRows := quotaNormalTableTestRows()
	for index := range firstStaleRows {
		if firstStaleRows[index].AccountID == "sentinel-alpha" {
			firstStaleRows[index].Freshness = "stale"
			firstStaleRows[index].CapturedAt = "2026-01-02T09:30:00Z"
		}
	}
	narrowModel := newModel(testHeaderDependencies())
	narrowModel = updateModel(t, narrowModel, tea.WindowSizeMsg{Width: 54, Height: 14})
	narrowModel.selection = 3
	narrowModel.screen = screenQuota
	narrowModel.quota.state = quotaLoading
	narrowModel.quotaNow = now
	narrowModel = updateModel(t, narrowModel, quotaMessage{ok: true, rows: firstStaleRows})
	narrowView := stripRenderStyles(narrowModel.View().Content)
	alphaPos := strings.Index(narrowView, "alpha@example.invalid")
	stalePos := strings.Index(narrowView, wantStaleLine)
	bucketPos := strings.Index(narrowView, "Alpha pool")
	if alphaPos < 0 || stalePos <= alphaPos || bucketPos <= stalePos {
		t.Fatalf("54x14 page-1 stale notice missing or out of order:\n%s", narrowView)
	}

	// Colored mode distinguishes stale cells (muted) from fresh cells (accent)
	// and renders the stale notice in warning style.
	colored := knownStyleSheet(true, true, false)
	freshCell := quotaCell(rows[0], now, 8, 2, colored)
	staleRow := rows[0]
	staleRow.Freshness = "stale"
	staleRow.CapturedAt = "2026-01-02T09:30:00Z"
	staleCell := quotaCell(staleRow, now, 8, 2, colored)
	if freshCell == staleCell {
		t.Fatalf("stale cell was not visually distinguished from fresh cell: %q", staleCell)
	}
	if !strings.Contains(staleCell, colored.segment(colored.quotaHeaderMuted, quotaPercent(staleRow.RemainingMicros))) {
		t.Fatalf("stale percent did not use muted style: %q", staleCell)
	}
	notice := quotaStaleNoticeLine("2026-01-02T09:30:00Z", now, 78, colored)
	wantNotice := colored.segment(colored.statusWarn, "! Stale · last updated 2h 30m ago")
	if notice != wantNotice {
		t.Fatalf("stale notice = %q, want %q", notice, wantNotice)
	}
}

func TestQuotaLoadRequestIDRejectsStaleAndPreservesErrors(t *testing.T) {
	rows1 := quotaNormalTableTestRows()[:1]
	rows2 := quotaNormalTableTestRows()[1:2]

	current := modelAtSize(96, 28)
	current.header.Quota = &headerQuotaStub{rows: rows1}
	current.selection = 3
	updated, cmd1 := current.Update(keyCode(tea.KeyEnter))
	current = updated.(model)
	req1 := current.quotaRequest
	if req1 == 0 || cmd1 == nil {
		t.Fatalf("open quota did not allocate requestID: req=%d cmdNil=%t", req1, cmd1 == nil)
	}
	staleMsg := quotaLoadMessageFromCommand(t, cmd1)
	if staleMsg.requestID != req1 {
		t.Fatalf("first quota message requestID = %d, want %d", staleMsg.requestID, req1)
	}

	current = updateModel(t, current, keyCode(tea.KeyEscape))
	current.header.Quota = &headerQuotaStub{rows: rows2}
	updated, cmd2 := current.Update(keyCode(tea.KeyEnter))
	current = updated.(model)
	req2 := current.quotaRequest
	if req2 <= req1 || cmd2 == nil {
		t.Fatalf("re-open quota did not advance requestID: req1=%d req2=%d", req1, req2)
	}

	current = updateModel(t, current, staleMsg)
	if current.quota.state != quotaLoading {
		t.Fatalf("stale quota message altered loading state: %d", current.quota.state)
	}

	freshMsg := quotaLoadMessageFromCommand(t, cmd2)
	current = updateModel(t, current, freshMsg)
	if current.quota.state != quotaReady || len(current.quota.rows) != 1 || current.quota.rows[0].BucketID != rows2[0].BucketID {
		t.Fatalf("matching quota message did not apply: %#v", current.quota)
	}

	const errReq uint64 = 99
	for _, tc := range []struct {
		name    string
		reader  QuotaReader
		timeout time.Duration
	}{
		{name: "nil_reader", reader: nil, timeout: time.Second},
		{name: "zero_timeout", reader: &headerQuotaStub{rows: rows1}, timeout: 0},
		{name: "reader_error", reader: &headerQuotaStub{err: errors.New("boom")}, timeout: time.Second},
		{name: "timeout", reader: &blockingQuotaReader{}, timeout: time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg := loadQuotaWithRequest(tc.reader, tc.timeout, errReq)().(quotaMessage)
			if msg.ok || msg.requestID != errReq {
				t.Fatalf("got %#v, want ok=false requestID=%d", msg, errReq)
			}
			m := modelAtSize(96, 28)
			m.screen = screenQuota
			m.quota = quotaFact{state: quotaLoading}
			m.quotaRequest = errReq
			m = updateModel(t, m, msg)
			if m.quota.state != quotaUnavailable {
				t.Fatalf("error reply with matching requestID did not transition to unavailable: %d", m.quota.state)
			}
		})
	}
}

func TestQuotaBulkRefreshConfirmationClampsWithArrowAndWSKeys(t *testing.T) {
	for _, upKey := range []tea.KeyPressMsg{keyCode(tea.KeyUp), keyText("w")} {
		m := modelAtSize(96, 28)
		m.screen = screenQuota
		m.quotaFlow = quotaFlowConfirmation
		m.quotaConfirmationSelection = 0
		m = updateModel(t, m, upKey)
		if m.quotaConfirmationSelection != 0 {
			t.Fatalf("quota confirm %q wrapped 0->%d, want 0", upKey.String(), m.quotaConfirmationSelection)
		}
		m.quotaConfirmationSelection = 1
		m = updateModel(t, m, upKey)
		if m.quotaConfirmationSelection != 0 {
			t.Fatalf("quota confirm %q 1->%d, want 0", upKey.String(), m.quotaConfirmationSelection)
		}
	}
	for _, downKey := range []tea.KeyPressMsg{keyCode(tea.KeyDown), keyText("s")} {
		m := modelAtSize(96, 28)
		m.screen = screenQuota
		m.quotaFlow = quotaFlowConfirmation
		m.quotaConfirmationSelection = 0
		m = updateModel(t, m, downKey)
		if m.quotaConfirmationSelection != 1 {
			t.Fatalf("quota confirm %q 0->%d, want 1", downKey.String(), m.quotaConfirmationSelection)
		}
		m = updateModel(t, m, downKey)
		if m.quotaConfirmationSelection != 1 {
			t.Fatalf("quota confirm %q wrapped 1->%d, want 1", downKey.String(), m.quotaConfirmationSelection)
		}
	}
}
