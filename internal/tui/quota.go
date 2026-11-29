package tui

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

const (
	quotaReadTimeout          = 2 * time.Second
	quotaBarMaximumWidth      = 40
	quotaBarMinimumWidth      = 8
	quotaPercentColumnWidth   = 4
	quotaHeaderCompactGap     = " · "
	quotaPresentationFallback = "n/a"
	quotaMissingValue         = "—"
	quotaResetIndicator       = "↻ "
)

type QuotaReader interface {
	ReadQuotaStatus(context.Context) ([]QuotaRow, error)
}

type QuotaRow struct {
	ProviderID          string
	ProviderDisplayName string
	AccountID           string
	AccountLabel        string
	BucketID            string
	Window              string
	GroupLabel          string
	GroupOrdinal        *uint16
	BucketLabel         string
	RemainingMicros     *int64
	ResetAt             string
	Freshness           string
	CapturedAt          string
}

func (row QuotaRow) valid() bool {
	if !validQuotaIdentity(row.ProviderID) ||
		!validQuotaIdentity(row.AccountID) ||
		!validQuotaOpaqueValue(row.AccountLabel, 256, true) ||
		!validQuotaOpaqueValue(row.BucketID, 256, false) ||
		(row.Window != "" && !validQuotaOpaqueValue(row.Window, 64, false)) ||
		(row.GroupLabel != "" && !validQuotaOpaqueValue(row.GroupLabel, 256, true)) ||
		(row.BucketLabel != "" && !validQuotaOpaqueValue(row.BucketLabel, 256, true)) {
		return false
	}
	if row.GroupOrdinal != nil && *row.GroupOrdinal > 63 {
		return false
	}
	if row.RemainingMicros != nil &&
		(*row.RemainingMicros < 0 || *row.RemainingMicros > 1_000_000) {
		return false
	}
	if row.ResetAt != "" && !validCanonicalUTCTimestamp(row.ResetAt) {
		return false
	}
	if row.Freshness != "fresh" && row.Freshness != "stale" {
		return false
	}
	return validCanonicalUTCTimestamp(row.CapturedAt)
}

func validCanonicalUTCTimestamp(value string) bool {
	if value == "" {
		return false
	}
	parsed, err := time.Parse(time.RFC3339Nano, value)
	return err == nil && parsed.Location() == time.UTC &&
		parsed.Format(time.RFC3339Nano) == value
}

func validQuotaIdentity(value string) bool {
	if value == "" || !utf8.ValidString(value) ||
		strings.TrimSpace(value) != value {
		return false
	}
	for _, character := range value {
		if unicode.IsControl(character) {
			return false
		}
	}
	return true
}

func validQuotaOpaqueValue(value string, maxBytes int, allowInternalWhitespace bool) bool {
	if len(value) == 0 || len(value) > maxBytes || !utf8.ValidString(value) ||
		strings.TrimSpace(value) != value {
		return false
	}
	for _, character := range value {
		if unicode.IsControl(character) || (!allowInternalWhitespace && unicode.IsSpace(character)) {
			return false
		}
	}
	return true
}

type quotaState uint8

const (
	quotaNotLoaded quotaState = iota
	quotaLoading
	quotaReady
	quotaEmpty
	quotaUnavailable
)

type quotaFact struct {
	state quotaState
	rows  []QuotaRow
}

type quotaMessage struct {
	requestID uint64
	rows      []QuotaRow
	ok        bool
}

type quotaFlowState = bulkRefreshFlowPhase

const (
	quotaFlowBrowse       = bulkRefreshFlowBrowse
	quotaFlowConfirmation = bulkRefreshFlowConfirmation
	quotaFlowApplying     = bulkRefreshFlowApplying
	quotaFlowCancelling   = bulkRefreshFlowCancelling
	quotaFlowReloading    = bulkRefreshFlowReloading
	quotaFlowResult       = bulkRefreshFlowResult
)

func loadQuota(reader QuotaReader, timeout time.Duration) tea.Cmd {
	return loadQuotaWithRequest(reader, timeout, 0)
}

func loadQuotaWithRequest(
	reader QuotaReader,
	timeout time.Duration,
	requestID uint64,
) tea.Cmd {
	return func() tea.Msg {
		rows, ok := loadValidatedRows(
			reader,
			timeout,
			func(ctx context.Context) ([]QuotaRow, error) {
				return reader.ReadQuotaStatus(ctx)
			},
		)
		return quotaMessage{requestID: requestID, rows: rows, ok: ok}
	}
}

func quotaPresentation(
	fact quotaFact,
	now time.Time,
	width int,
	styles styleSheet,
) contextPresentation {
	switch fact.state {
	case quotaLoading:
		return contextPresentation{
			title: "Quota Status",
			lines: []string{"Loading quota status…"},
		}
	case quotaEmpty:
		return contextPresentation{
			title: "Quota Status",
			lines: []string{"No Personal quota data is available."},
		}
	case quotaUnavailable:
		return contextPresentation{
			title: "Quota Status",
			lines: []string{"Quota status could not be read."},
		}
	case quotaReady:
		return contextPresentation{
			title: "Quota Status",
			lines: quotaReadyLines(fact.rows, now, width, styles),
		}
	default:
		return contextPresentation{title: "Quota Status"}
	}
}

func quotaScreenPresentation(
	fact quotaFact,
	now time.Time,
	width int,
	styles styleSheet,
	refreshAction actionPresentationItem,
) contextPresentation {
	presentation := quotaPresentation(fact, now, width, styles)
	if fact.state == quotaNotLoaded || fact.state == quotaLoading {
		return presentation
	}
	if fact.state == quotaReady && len(presentation.lines) > 0 {
		presentation.lines = append([]string{""}, presentation.lines...)
	}
	presentation.lines = append(
		[]string{truncateModelText(refreshAction.plainLine(), width)},
		presentation.lines...,
	)
	if refreshAction.enabled {
		selected := 0
		presentation.selectedLine = &selected
	}
	return presentation
}

func quotaRefreshConfirmationPresentation(selection int) contextPresentation {
	return confirmationPresentation(
		"Confirm Refresh All",
		[]string{"Refresh quota for all eligible accounts."},
		selection,
	)
}

func quotaRefreshProgressPresentation(flow quotaFlowState) contextPresentation {
	line := "Refreshing quota…"
	switch flow {
	case quotaFlowCancelling:
		line = "Cancelling quota refresh…"
	case quotaFlowReloading:
		line = "Reloading quota status…"
	}
	return contextPresentation{
		title: "Refresh All",
		lines: []string{line},
	}
}

func quotaRefreshResultPresentation(
	result BulkActionResult,
	reloadOK bool,
	locked bool,
) contextPresentation {
	line := "Quota refresh outcome is uncertain."
	if result.valid() && result.CleanupVerified {
		switch result.Outcome {
		case BulkActionCompatibilityUpdateRequired:
			line = compatibilityUpdateGuidance
		case BulkActionRefreshed:
			line = "Quota refreshed."
		case BulkActionPartial:
			line = "Some quota statuses were refreshed; others could not be refreshed."
		case BulkActionUnavailable:
			line = "Quota could not be refreshed."
		case BulkActionBuildUnavailable:
			line = "This build cannot refresh quota. Install an official release."
		case BulkActionUncertain:
			line = "Quota refresh outcome is uncertain."
		}
	}
	lines := []string{line}
	if !reloadOK {
		lines = append(lines, "Quota status could not be read.")
	}
	if locked {
		lines = append(lines, "Refresh All is disabled for this TUI session.")
	}
	return contextPresentation{title: "Refresh All", lines: lines}
}

type quotaAccountKey struct {
	providerID string
	accountID  string
}

type quotaGroupKey struct {
	label      string
	ordinal    uint16
	hasOrdinal bool
}

type quotaColumnKey struct {
	account quotaAccountKey
	group   quotaGroupKey
	window  string
}

type quotaPresentationAccount struct {
	accountLabel string
	providerName string
	stale        bool
	capturedAt   string
	rows         []quotaPresentationRow
}

type quotaPresentationRow struct {
	group quotaGroupKey
	label string
	facts []QuotaRow
	cells map[string]int
}

type quotaTable struct {
	accounts     []quotaPresentationAccount
	windows      []string
	showProvider bool
}

type quotaTableLayout struct {
	accountWidth  int
	providerWidth int
	modelWidth    int
	resetWidth    int
	windowWidths  []int
	gaugeWidth    int
	fallback      bool
}

func quotaRowGroup(row QuotaRow) quotaGroupKey {
	key := quotaGroupKey{label: row.GroupLabel}
	if row.GroupOrdinal != nil {
		key.ordinal, key.hasOrdinal = *row.GroupOrdinal, true
	}
	return key
}

func quotaWindow(row QuotaRow) string {
	if row.Window == "" {
		return "other"
	}
	return row.Window
}

func quotaBucketLabel(row QuotaRow) string {
	if row.BucketLabel != "" {
		return layoutSafeText(row.BucketLabel)
	}
	return layoutSafeText(row.BucketID)
}

func quotaGroupCellLabel(row QuotaRow) string {
	if row.GroupLabel == "" {
		return quotaPresentationFallback
	}
	return layoutSafeText(row.GroupLabel)
}

// Every cell indexes its own source fact; labels never identify a bucket.
func projectQuotaRows(rows []QuotaRow) quotaTable {
	table := quotaTable{}
	counts := make(map[quotaColumnKey]int)
	providers := make(map[string]bool)
	for _, fact := range rows {
		account := quotaAccountKey{fact.ProviderID, fact.AccountID}
		counts[quotaColumnKey{account, quotaRowGroup(fact), fact.Window}]++
		providers[fact.ProviderID] = true
	}
	table.showProvider = len(providers) > 1
	accounts := make(map[quotaAccountKey]int)
	windows := make(map[string]bool)
	var previous quotaAccountKey
	openRun := false
	for _, fact := range rows {
		key := quotaAccountKey{fact.ProviderID, fact.AccountID}
		index, found := accounts[key]
		if !found {
			index = len(table.accounts)
			accounts[key] = index
			table.accounts = append(table.accounts, quotaPresentationAccount{
				accountLabel: layoutSafeText(fact.AccountLabel),
				providerName: layoutSafeText(providerDisplayName(fact.ProviderID, fact.ProviderDisplayName)),
			})
		}
		window := quotaWindow(fact)
		if !windows[window] {
			windows[window] = true
			table.windows = append(table.windows, window)
		}
		group := quotaRowGroup(fact)
		single := fact.Window == "" || counts[quotaColumnKey{key, group, fact.Window}] > 1
		account := &table.accounts[index]
		if fact.Freshness == "stale" {
			account.stale = true
			if account.capturedAt == "" {
				account.capturedAt = fact.CapturedAt
			}
		}
		if !openRun || previous != key || single || account.rows[len(account.rows)-1].group != group {
			label := quotaGroupCellLabel(fact)
			if single {
				label += quotaHeaderCompactGap + quotaBucketLabel(fact)
			}
			account.rows = append(account.rows, quotaPresentationRow{
				group: group, label: label, cells: make(map[string]int),
			})
		}
		row := &account.rows[len(account.rows)-1]
		row.cells[window] = len(row.facts)
		row.facts = append(row.facts, fact)
		previous, openRun = key, !single
	}
	return table
}

// Resolve collisions after truncation, including a literal label matching a
// generated suffix. Marking every newly involved label makes progress finite.
func quotaDistinctLabels(labels, contexts []string, width int) []string {
	result := make([]string, len(labels))
	marked := make([]bool, len(labels))
	for {
		for index, label := range labels {
			suffix := ""
			if marked[index] {
				suffix = " [" + strconv.Itoa(index+1) + "]"
			}
			result[index] = quotaBoundedModelLabel(layoutSafeText(label), max(width-lipgloss.Width(suffix), 0)) + suffix
			if lipgloss.Width(result[index]) > width {
				result[index] = truncateModelText(result[index], width)
			}
		}
		seen := make(map[string]int)
		changed := false
		for index, label := range result {
			if contexts != nil {
				label += "\x00" + contexts[index]
			}
			if earlier, exists := seen[label]; exists {
				if !marked[earlier] || !marked[index] {
					changed = true
				}
				marked[earlier], marked[index] = true, true
			} else {
				seen[label] = index
			}
		}
		if !changed {
			return result
		}
	}
}

// A middle ellipsis keeps both the group prefix and the bucket discriminator.
func quotaBoundedModelLabel(label string, width int) string {
	if width <= 1 || lipgloss.Width(label) <= width {
		return truncateModelText(label, width)
	}
	prefixWidth := (width - 1) / 2
	prefix := strings.TrimSuffix(truncateModelText(label, prefixWidth+1), "…")
	suffixWidth := width - lipgloss.Width(prefix) - 1
	characters := []rune(label)
	suffix := ""
	for index := len(characters) - 1; index >= 0; index-- {
		candidate := string(characters[index]) + suffix
		if lipgloss.Width(candidate) > suffixWidth {
			break
		}
		suffix = candidate
	}
	return prefix + "…" + suffix
}

func quotaAccountLabels(account quotaPresentationAccount, width int) []string {
	labels := make([]string, len(account.rows))
	for index, row := range account.rows {
		labels[index] = row.label
	}
	return quotaDistinctLabels(labels, nil, width)
}

func newQuotaTableLayout(table quotaTable, now time.Time, width int) quotaTableLayout {
	layout := quotaTableLayout{accountWidth: 7, modelWidth: 6, resetWidth: 1}
	if table.showProvider {
		layout.providerWidth = 8
	}
	for _, account := range table.accounts {
		layout.accountWidth = max(layout.accountWidth, min(lipgloss.Width(account.accountLabel), 24))
		if table.showProvider {
			layout.providerWidth = max(layout.providerWidth, min(lipgloss.Width(account.providerName), 20))
		}
		for _, label := range quotaAccountLabels(account, 28) {
			layout.modelWidth = max(layout.modelWidth, lipgloss.Width(label))
		}
		for _, row := range account.rows {
			for _, fact := range row.facts {
				layout.resetWidth = max(layout.resetWidth, lipgloss.Width(quotaResetText(fact.ResetAt, now)))
			}
		}
	}
	for _, window := range table.windows {
		layout.windowWidths = append(layout.windowWidths, min(lipgloss.Width(layoutSafeText(window)), 16))
	}
	// Text columns stay stable while the common gauge gives up available space.
	for gauge := quotaBarMaximumWidth; gauge >= quotaBarMinimumWidth; gauge-- {
		layout.gaugeWidth = gauge
		if layout.width() <= width {
			return layout
		}
	}
	layout.gaugeWidth = 0
	layout.fallback = layout.width() > width
	return layout
}

func (layout quotaTableLayout) cellWidth(index int) int {
	textWidth := quotaPercentColumnWidth + 1 + lipgloss.Width(quotaResetIndicator) + layout.resetWidth
	if layout.gaugeWidth > 0 {
		textWidth += layout.gaugeWidth + 1
	}
	return max(layout.windowWidths[index], textWidth)
}

func (layout quotaTableLayout) width() int {
	width := layout.accountWidth + 2 + layout.modelWidth
	if layout.providerWidth > 0 {
		width += 2 + layout.providerWidth
	}
	for index := range layout.windowWidths {
		width += 2 + layout.cellWidth(index)
	}
	return width
}

func quotaRemainingStyle(remaining *int64, styles styleSheet) lipgloss.Style {
	if remaining != nil {
		if *remaining == 0 {
			return styles.statusError
		}
		if *remaining <= 200_000 {
			return styles.statusWarn
		}
	}
	return styles.contextText
}

func quotaCell(fact QuotaRow, now time.Time, gaugeWidth, resetWidth int, styles styleSheet) string {
	stale := fact.Freshness == "stale"
	valueStyle := quotaRemainingStyle(fact.RemainingMicros, styles)
	if stale {
		valueStyle = styles.quotaHeaderMuted
	}
	prefix := ""
	if gaugeWidth > 0 {
		prefix = strings.Repeat(" ", gaugeWidth)
		if fact.RemainingMicros != nil {
			gaugeStyles := styles
			if stale {
				gaugeStyles.quotaGaugeAccent = styles.quotaHeaderMuted
			} else if *fact.RemainingMicros <= 200_000 {
				gaugeStyles.quotaGaugeAccent = valueStyle
			}
			prefix = quotaGauge(fact.RemainingMicros, gaugeWidth, gaugeStyles)
		}
		prefix += " "
	}
	reset := quotaResetText(fact.ResetAt, now)
	if reset == quotaMissingValue {
		reset = rightAlignedQuotaColumn(reset, lipgloss.Width(quotaResetIndicator)+resetWidth)
	} else {
		reset = quotaResetIndicator + rightAlignedQuotaColumn(reset, resetWidth)
	}
	if stale {
		reset = styles.segment(styles.quotaHeaderMuted, reset)
	}
	return prefix + styles.segment(valueStyle, quotaPercent(fact.RemainingMicros)) + " " + reset
}

func quotaStaleNoticeLine(capturedAt string, now time.Time, width int, styles styleSheet) string {
	text := "! Stale · last updated " + quotaStaleAgeText(capturedAt, now)
	if width > 0 {
		text = truncateModelText(text, width)
	}
	return styles.segment(styles.statusWarn, text)
}

func quotaStaleAgeText(capturedAt string, now time.Time) string {
	parsed, err := time.Parse(time.RFC3339Nano, capturedAt)
	if err != nil {
		return quotaMissingValue
	}
	if !now.IsZero() && !parsed.After(now) {
		minutes := int64(now.Sub(parsed) / time.Minute)
		if minutes == 0 {
			return "<1m ago"
		}
		return quotaDurationMinutes(minutes) + " ago"
	}
	return parsed.UTC().Format("2006-01-02 15:04 UTC")
}

func quotaTableHeading(table quotaTable, layout quotaTableLayout) string {
	fields := []string{paddedQuotaColumn("Account", layout.accountWidth)}
	if table.showProvider {
		fields = append(fields, paddedQuotaColumn("Provider", layout.providerWidth))
	}
	fields = append(fields, paddedQuotaColumn("Pool", layout.modelWidth))
	for index, window := range table.windows {
		title := truncateModelText(layoutSafeText(window), layout.windowWidths[index])
		fields = append(fields, paddedQuotaColumn(title, layout.cellWidth(index)))
	}
	return strings.TrimRight(strings.Join(fields, "  "), " ")
}

func quotaReadyLines(rows []QuotaRow, now time.Time, width int, styles styleSheet) []string {
	if len(rows) == 0 {
		return nil
	}
	table := projectQuotaRows(rows)
	layout := newQuotaTableLayout(table, now, width)
	if layout.fallback {
		return quotaFallbackLines(table, now, width, styles)
	}
	lines := []string{quotaTableHeading(table, layout)}
	for accountIndex, account := range table.accounts {
		if accountIndex > 0 {
			lines = append(lines, "")
		}
		labels := quotaAccountLabels(account, layout.modelWidth)
		if account.stale {
			header := styles.segment(styles.quotaAccountLabel, truncateModelText(account.accountLabel, layout.accountWidth))
			if table.showProvider {
				header = styles.segment(styles.quotaAccountLabel, paddedQuotaColumn(account.accountLabel, layout.accountWidth)) +
					"  " + styles.segment(styles.quotaHeaderMuted, truncateModelText(account.providerName, layout.providerWidth))
			}
			lines = append(lines, header)
			lines = append(lines, quotaStaleNoticeLine(account.capturedAt, now, width, styles))
		}
		for rowIndex, row := range account.rows {
			accountLabel, provider := "", ""
			if rowIndex == 0 && !account.stale {
				accountLabel, provider = account.accountLabel, account.providerName
			}
			fields := []string{styles.segment(styles.quotaAccountLabel, paddedQuotaColumn(accountLabel, layout.accountWidth))}
			if table.showProvider {
				fields = append(fields, styles.segment(styles.quotaHeaderMuted, paddedQuotaColumn(provider, layout.providerWidth)))
			}
			fields = append(fields, paddedQuotaColumn(labels[rowIndex], layout.modelWidth))
			for index, window := range table.windows {
				cell := quotaMissingValue
				if source, found := row.cells[window]; found {
					cell = quotaCell(row.facts[source], now, layout.gaugeWidth, layout.resetWidth, styles)
				}
				fields = append(fields, paddedQuotaColumn(cell, layout.cellWidth(index)))
			}
			lines = append(lines, strings.TrimRight(strings.Join(fields, "  "), " "))
		}
	}
	return lines
}

func quotaFallbackLines(table quotaTable, now time.Time, width int, styles styleSheet) []string {
	var lines []string
	for accountIndex, account := range table.accounts {
		if accountIndex > 0 {
			lines = append(lines, "")
		}
		provider := ""
		if table.showProvider {
			provider = account.providerName
		}
		lines = append(lines, quotaAccountHeading(account.accountLabel, provider, width, styles))
		if account.stale {
			lines = append(lines, quotaStaleNoticeLine(account.capturedAt, now, width, styles))
		}
		lines = append(lines, quotaFallbackAccount(account, now, width, styles)...)
	}
	return lines
}

func quotaFallbackAccount(account quotaPresentationAccount, now time.Time, width int, styles styleSheet) []string {
	var facts []QuotaRow
	var labels []string
	for _, row := range account.rows {
		for _, fact := range row.facts {
			facts = append(facts, fact)
			labels = append(labels, row.label)
		}
	}
	valueWidth, windowWidth := 0, 0
	for _, fact := range facts {
		valueWidth = max(valueWidth, lipgloss.Width(quotaCell(fact, now, 0, lipgloss.Width(quotaResetText(fact.ResetAt, now)), styleSheet{})))
		windowWidth = max(windowWidth, min(lipgloss.Width(layoutSafeText(quotaWindow(fact))), 16))
	}
	// Preserve the complete numeric suffix before allocating either label field.
	minimumLabel := max(6, len(strconv.Itoa(len(facts)))+3)
	windowWidth = min(windowWidth, max(width-valueWidth-4-minimumLabel, 0))
	labelWidth := max(width-valueWidth-windowWidth-4, 0)
	contexts := make([]string, len(facts))
	for index, fact := range facts {
		contexts[index] = truncateModelText(layoutSafeText(quotaWindow(fact)), windowWidth)
	}
	labels = quotaDistinctLabels(labels, contexts, labelWidth)
	lines := make([]string, len(facts))
	for index, fact := range facts {
		resetWidth := lipgloss.Width(quotaResetText(fact.ResetAt, now))
		cell := quotaCell(fact, now, 0, resetWidth, styles)
		prefix := paddedQuotaColumn(labels[index], labelWidth) + "  " + paddedQuotaColumn(contexts[index], windowWidth) + "  "
		if lipgloss.Width(prefix)+lipgloss.Width(cell) <= width {
			lines[index] = prefix + cell
		} else {
			// Unrenderable terminal sizes are handled by the existing shell fallback.
			lines[index] = truncateModelText(prefix+quotaCell(fact, now, 0, resetWidth, styleSheet{}), width)
		}
	}
	return lines
}

func quotaAccountHeading(accountLabel, providerName string, width int, styles styleSheet) string {
	if width <= 0 {
		return ""
	}
	accountLabel = truncateModelText(layoutSafeText(accountLabel), 24)
	providerName = truncateModelText(layoutSafeText(providerName), 20)
	if providerName == "" {
		return styles.segment(styles.quotaAccountLabel, truncateModelText(accountLabel, width))
	}
	label, provider, ok := quotaCompactAccountHeading(accountLabel, providerName, width)
	if !ok {
		return truncateModelText(accountLabel+quotaHeaderCompactGap+providerName, width)
	}
	return styles.segment(styles.quotaAccountLabel, label) + styles.segment(styles.quotaHeaderMuted, quotaHeaderCompactGap+provider)
}

func quotaCompactAccountHeading(accountLabel, providerName string, width int) (string, string, bool) {
	available := width - lipgloss.Width(quotaHeaderCompactGap)
	if available < 2 {
		return "", "", false
	}
	labelWidth, providerWidth := lipgloss.Width(accountLabel), lipgloss.Width(providerName)
	for labelWidth+providerWidth > available {
		if labelWidth > 1 && (labelWidth >= providerWidth || providerWidth <= 1) {
			labelWidth--
		} else {
			providerWidth--
		}
	}
	return truncateModelText(accountLabel, labelWidth), truncateModelText(providerName, providerWidth), true
}

func paddedQuotaColumn(value string, width int) string {
	value = truncateModelText(value, width)
	return value + strings.Repeat(" ", max(width-lipgloss.Width(value), 0))
}

func rightAlignedQuotaColumn(value string, width int) string {
	value = truncateModelText(value, width)
	return strings.Repeat(" ", max(width-lipgloss.Width(value), 0)) + value
}

func quotaGauge(
	remaining *int64,
	width int,
	styles styleSheet,
) string {
	if width <= 0 {
		return ""
	}
	if remaining == nil {
		return styles.segment(
			styles.quotaGaugeTrack,
			strings.Repeat("─", width),
		)
	}
	full := int((*remaining * int64(width)) / 1_000_000)
	full = clamp(full, 0, width)
	if full >= width {
		return styles.segment(
			styles.quotaGaugeAccent,
			strings.Repeat("━", width),
		)
	}
	accent := strings.Repeat("━", full) + "╸"
	track := strings.Repeat("─", width-full-1)
	result := styles.segment(styles.quotaGaugeAccent, accent)
	if track != "" {
		result += styles.segment(styles.quotaGaugeTrack, track)
	}
	return result
}

func quotaPercent(remaining *int64) string {
	text := quotaMissingValue
	if remaining != nil {
		switch {
		case *remaining > 0 && *remaining < 10_000:
			text = "<1%"
		default:
			text = strconv.FormatInt(*remaining/10_000, 10) + "%"
		}
	}
	return fmt.Sprintf("%4s", text)
}

func quotaResetText(value string, now time.Time) string {
	if value == "" || now.IsZero() {
		return quotaMissingValue
	}
	resetAt, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return quotaMissingValue
	}
	until := resetAt.Sub(now)
	if until <= 0 {
		return "due"
	}
	minutes := int64(until / time.Minute)
	if minutes == 0 {
		return "<1m"
	}
	return quotaDurationMinutes(minutes)
}

func quotaDurationMinutes(total int64) string {
	days := total / (24 * 60)
	hours := (total / 60) % 24
	minutes := total % 60
	parts := make([]string, 0, 3)
	if days > 0 {
		parts = append(parts, strconv.FormatInt(days, 10)+"d")
	}
	if hours > 0 {
		parts = append(parts, strconv.FormatInt(hours, 10)+"h")
	}
	if minutes > 0 || len(parts) == 0 {
		parts = append(parts, strconv.FormatInt(minutes, 10)+"m")
	}
	if len(parts) > 2 {
		parts = parts[:2]
	}
	return strings.Join(parts, " ")
}

func (current model) updateQuotaMinuteTick(message quotaMinuteTickMessage) (tea.Model, tea.Cmd) {
	if current.screen != screenQuota ||
		message.generation != current.quotaTickGeneration ||
		message.now.IsZero() {
		return current, nil
	}
	current.quotaNow = message.now.UTC().Truncate(time.Minute)
	return current, current.quotaMinuteTick()
}

func (current model) updateQuota(message quotaMessage) (tea.Model, tea.Cmd) {
	if current.screen != screenQuota ||
		current.quota.state != quotaLoading ||
		message.requestID != current.quotaRequest {
		return current, nil
	}
	reloading := current.quotaFlow == quotaFlowReloading
	current.quota = quotaFact{state: quotaUnavailable}
	if message.ok {
		current.quota = quotaFact{
			state: quotaReady,
			rows:  append([]QuotaRow(nil), message.rows...),
		}
		if len(message.rows) == 0 {
			current.quota.state = quotaEmpty
		}
	}
	if reloading {
		current.quotaFlow = quotaFlowResult
		current.quotaReloadOK = message.ok
	} else {
		current.quotaFlow = quotaFlowBrowse
		current.quotaReloadOK = false
	}
	current.contextOffset = 0
	current = current.normalized()
	return current, nil
}

func (current model) updateQuotaEnterKey(message tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	action := current.bulkRefreshActionItem()
	if action.enabled {
		current.quotaConfirmationSelection = 0
		current.quotaFlow = quotaFlowConfirmation
		current.contextOffset = 0
	}
	return current.normalized(), nil
}

func (current model) updateQuotaFlowKey(
	message tea.KeyPressMsg,
) (tea.Model, tea.Cmd) {
	state := bulkRefreshFlowState{
		phase:                 current.quotaFlow,
		confirmationSelection: current.quotaConfirmationSelection,
		pendingResult:         current.quotaPendingResult,
		reloadOK:              current.quotaReloadOK,
	}
	command, normalize, _ := (&current).updateBulkRefreshKey(
		message,
		BulkActionRefreshQuota,
		&state,
	)
	current.quotaFlow = state.phase
	current.quotaConfirmationSelection = state.confirmationSelection
	current.quotaPendingResult = state.pendingResult
	current.quotaReloadOK = state.reloadOK
	if !normalize {
		return current, command
	}
	return current.normalized(), command
}

func (current model) quotaContextPresentation() contextPresentation {
	switch current.quotaFlow {
	case quotaFlowConfirmation:
		return quotaRefreshConfirmationPresentation(
			current.quotaConfirmationSelection,
		)
	case quotaFlowApplying,
		quotaFlowCancelling,
		quotaFlowReloading:
		return quotaRefreshProgressPresentation(current.quotaFlow)
	case quotaFlowResult:
		return quotaRefreshResultPresentation(
			current.quotaPendingResult,
			current.quotaReloadOK,
			current.bulkAction.locked,
		)
	default:
		return quotaScreenPresentation(
			current.quota,
			current.quotaNow,
			current.contextContentWidth(),
			current.styles,
			current.bulkRefreshActionItem(),
		)
	}
}

func (current model) quotaFlowKeyHints() []keyHint {
	return bulkRefreshFlowKeyHints(current.quotaFlow, "Quota Status")
}

func (current model) quotaBrowseKeyHints(hints []keyHint) []keyHint {
	action := current.bulkRefreshActionItem()
	if action.enabled {
		hints = append(hints, keyHint{
			key:        "Enter",
			action:     "Review",
			helpAction: "Review Refresh All",
		})
	}
	return hints
}
