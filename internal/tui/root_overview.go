package tui

import (
	"context"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

const rootOverviewReadTimeout = 5 * time.Second

// RootOverviewReader projects local setup facts in one read-only pass.
type RootOverviewReader interface {
	ReadRootOverview(context.Context) (RootOverview, error)
}

type RootPlatform struct {
	DisplayName string
	Ready       bool
}

type RootOverview struct {
	Readiness        SetupReadiness
	AnyPlatformReady bool
	HasGenericAPIKey bool
	Platforms        []RootPlatform
	// PlatformsKnown independently certifies the descriptor names. On error,
	// only these names may be retained; readiness values must be discarded.
	PlatformsKnown bool
}

type rootOverviewFact struct {
	state    factState
	overview RootOverview
}

type rootOverviewMessage struct {
	request uint64
	fact    rootOverviewFact
}

func loadRootOverview(reader RootOverviewReader, request uint64, timeout time.Duration) tea.Cmd {
	return func() tea.Msg {
		message := rootOverviewMessage{request: request, fact: rootOverviewFact{state: factUnknown}}
		if nilInterface(reader) || timeout <= 0 {
			return message
		}
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		overview, err := reader.ReadRootOverview(ctx)
		if !validRootPlatforms(overview) {
			return message
		}
		message.fact.overview.PlatformsKnown = true
		for _, platform := range overview.Platforms {
			message.fact.overview.Platforms = append(message.fact.overview.Platforms, RootPlatform{DisplayName: platform.DisplayName})
		}
		if err != nil || ctx.Err() != nil || !validRootReadiness(overview) {
			return message
		}
		message.fact.state = factReady
		message.fact.overview = overview
		message.fact.overview.Platforms = append([]RootPlatform(nil), overview.Platforms...)
		return message
	}
}

func validRootPlatforms(overview RootOverview) bool {
	if !overview.PlatformsKnown || len(overview.Platforms) == 0 {
		return false
	}
	for _, platform := range overview.Platforms {
		if !validSystemText(platform.DisplayName) {
			return false
		}
	}
	return true
}

func validRootReadiness(overview RootOverview) bool {
	anyReady := false
	for _, platform := range overview.Platforms {
		anyReady = anyReady || platform.Ready
	}
	return overview.AnyPlatformReady == anyReady &&
		overview.Readiness.PlatformReady == (anyReady || overview.HasGenericAPIKey)
}

func (current model) updateRootOverview(message rootOverviewMessage) (tea.Model, tea.Cmd) {
	if !current.rootMenuVisible() || message.request != current.rootOverviewRequest {
		return current, nil
	}
	current.rootOverview = message.fact
	return current.normalized(), nil
}

func (current model) rootTransition(previous model, command tea.Cmd) (tea.Model, tea.Cmd) {
	if current.rootMenuVisible() == previous.rootMenuVisible() {
		return current, command
	}
	current.rootOverviewRequest++
	current.rootOverview = rootOverviewFact{state: factLoading}
	if !current.rootMenuVisible() {
		return current, command
	}
	var availabilityCmd tea.Cmd
	if current.availabilityRequest == previous.availabilityRequest {
		current, availabilityCmd = current.reloadAvailability()
	}
	return current.normalized(), tea.Batch(
		command,
		loadRootOverview(current.header.RootOverview, current.rootOverviewRequest, rootOverviewReadTimeout),
		availabilityCmd,
	)
}

func (current model) normalRootPanel() bool {
	return current.rootMenuVisible() && !current.helpVisible
}

// Root rows retain semantic segments until painting; their plain text is also
// the shared context presentation, without embedding styling or layout state.
type rootOverviewRole uint8

const (
	rootBody rootOverviewRole = iota
	rootHeading
	rootDescriptionRole
	rootCompleted
)

type rootOverviewSegment struct {
	text   string
	role   rootOverviewRole
	strike bool
}

type rootOverviewRow []rootOverviewSegment

func (row rootOverviewRow) text() string {
	var text strings.Builder
	for _, segment := range row {
		text.WriteString(segment.text)
	}
	return text.String()
}

func rootPlainRow(text string) rootOverviewRow {
	return rootOverviewRow{{text: layoutSafeText(text)}}
}

func rootOverviewPresentation(rows []rootOverviewRow) contextPresentation {
	presentation := contextPresentation{lines: make([]string, len(rows))}
	for index, row := range rows {
		presentation.lines[index] = row.text()
	}
	return presentation
}

func (current model) rootOverviewPresentation() contextPresentation {
	return rootOverviewPresentation(current.rootOverviewRows(current.contextContentWidth(), current.layout.BodyHeight))
}

func (current model) rootOverviewRows(width, height int) []rootOverviewRow {
	rows := []rootOverviewRow{rootPlainRow(rootDescription(current.selectedItem()))}
	rows[0][0].role = rootDescriptionRole
	if current.rootOverview.state == factLoading {
		return rows
	}
	overview := current.rootOverview.overview
	if current.rootOverview.state == factReady && overview.Readiness.hasMissingSteps() {
		rows = append(rows, nil)
		return append(rows, rootGettingStartedRows(overview)...)
	}
	blocks := rootGuidanceBlocks(overview)
	for _, drop := range []int{3, 2, 0, -1} {
		guidance := rootGuidanceRows(blocks, width)
		if len(guidance)+2 <= height || drop == -1 {
			return append(append(rows, nil), guidance...)
		}
		blocks[drop] = rootGuidanceBlock{}
	}
	return rows
}

func rootDescription(item string) string {
	switch item {
	case "Add Account":
		return "Connect an account."
	case "Manage Accounts":
		return "View and manage your connected accounts."
	case "Models":
		return "Browse the models your accounts can use."
	case "Quota Status":
		return "See remaining quota and reset times."
	case "Platforms":
		return "Connect supported AI tools to w8ro."
	case "API Keys":
		return "Create keys for OpenAI-compatible tools."
	case "Service":
		return "Install, start or stop the background service."
	case "System":
		return "Check health, gateway status and version."
	case "Exit":
		return "Close this screen. The service is not affected."
	default:
		return ""
	}
}

func rootGettingStartedRows(overview RootOverview) []rootOverviewRow {
	rows := []rootOverviewRow{
		{{text: "Get started", role: rootHeading}},
		rootStepRow(overview.Readiness.AccountReady, "Add an account", true),
		rootStepRow(overview.Readiness.PlatformReady, "Connect a platform", false),
	}
	for _, platform := range overview.Platforms {
		row := append(rootPlainRow("    "), rootStepRow(platform.Ready, platform.DisplayName, false)...)
		rows = append(rows, row)
	}
	return append(rows, rootStepRow(overview.Readiness.ServiceReady, "Set up the service", true))
}

func rootStepRow(ready bool, label string, strike bool) rootOverviewRow {
	row := rootPlainRow(rootStep(ready, label))
	if ready {
		row[0].role, row[0].strike = rootCompleted, strike
	}
	return row
}

func rootStep(ready bool, label string) string {
	marker := statusIndicatorOpen
	if ready {
		marker = statusIndicatorFilled
	}
	return marker + " " + label
}

type rootGuidanceBlock struct {
	label  string
	values []string
}

func rootGuidanceBlocks(overview RootOverview) [4]rootGuidanceBlock {
	blocks := [4]rootGuidanceBlock{
		{},
		{label: "Other tools", values: []string{"Connect OpenAI-compatible tools.", "Create a key in API Keys."}},
		{label: "Feedback", values: []string{"Questions, bugs, and requests.", "w8ro.com/contact"}},
		{label: "Updates", values: []string{"Get new features and improvements.", "w8ro update"}},
	}
	if validRootPlatforms(overview) {
		names := make([]string, 0, len(overview.Platforms))
		for _, platform := range overview.Platforms {
			names = append(names, platform.DisplayName)
		}
		blocks[0] = rootGuidanceBlock{label: "Platforms", values: []string{strings.Join(names, " · "), "Set up in Platforms."}}
	}
	for index := range blocks {
		blocks[index].label = layoutSafeText(blocks[index].label)
		for row := range blocks[index].values {
			blocks[index].values[row] = layoutSafeText(blocks[index].values[row])
		}
	}
	return blocks
}

func (block rootGuidanceBlock) width() int {
	width := lipgloss.Width(block.label)
	for _, value := range block.values {
		width = max(width, lipgloss.Width(value))
	}
	return width
}

func (block rootGuidanceBlock) rows() []rootOverviewRow {
	if block.label == "" {
		return nil
	}
	rows := []rootOverviewRow{{{text: block.label, role: rootHeading}}}
	for _, value := range block.values {
		rows = append(rows, rootPlainRow(value))
	}
	return rows
}

func rootGuidancePair(blocks [4]rootGuidanceBlock, index int) (rootGuidanceBlock, rootGuidanceBlock) {
	left, right := blocks[index], blocks[index+1]
	if left.label == "" {
		return right, rootGuidanceBlock{}
	}
	return left, right
}

func rootGuidanceRows(blocks [4]rootGuidanceBlock, width int) []rootOverviewRow {
	leftWidth, rightWidth := 0, 0
	for index := 0; index < len(blocks); index += 2 {
		left, right := rootGuidancePair(blocks, index)
		leftWidth = max(leftWidth, left.width())
		rightWidth = max(rightWidth, right.width())
	}
	if rightWidth > 0 && leftWidth+4+rightWidth <= width {
		return rootTwoColumnRows(blocks, leftWidth)
	}
	labelWidth := 0
	for _, block := range blocks {
		labelWidth = max(labelWidth, lipgloss.Width(block.label))
	}
	var rows []rootOverviewRow
	for _, block := range blocks {
		for index, value := range block.values {
			row := rootOverviewRow{}
			labelWidthUsed := 0
			if index == 0 {
				row = append(row, rootOverviewSegment{text: block.label, role: rootHeading})
				labelWidthUsed = lipgloss.Width(block.label)
			}
			row = append(row, rootOverviewSegment{text: strings.Repeat(" ", labelWidth-labelWidthUsed+1) + value})
			rows = append(rows, row)
		}
	}
	return rows
}

func rootTwoColumnRows(blocks [4]rootGuidanceBlock, leftWidth int) []rootOverviewRow {
	var rows []rootOverviewRow
	for index := 0; index < len(blocks); index += 2 {
		leftBlock, rightBlock := rootGuidancePair(blocks, index)
		left, right := leftBlock.rows(), rightBlock.rows()
		if len(left) == 0 {
			continue
		}
		if len(rows) > 0 {
			rows = append(rows, nil)
		}
		for row := 0; row < max(len(left), len(right)); row++ {
			var line rootOverviewRow
			if row < len(left) {
				line = append(line, left[row]...)
			}
			if row < len(right) {
				line = append(line, rootOverviewSegment{text: strings.Repeat(" ", leftWidth-lipgloss.Width(line.text())+4)})
				line = append(line, right[row]...)
			}
			rows = append(rows, line)
		}
	}
	return rows
}

func renderRootOverviewPane(current model, rows []rootOverviewRow, width, height int) []string {
	lines := blankLines(height, width, current.styles)
	labelStyle := current.styles.contextTitle.Bold(current.styles.colorEnabled && !current.styles.plainTextFallback)
	for index, row := range rows {
		if index >= height {
			break
		}
		var line strings.Builder
		for _, segment := range row {
			switch segment.role {
			case rootHeading:
				line.WriteString(current.styles.segment(labelStyle, segment.text))
			case rootDescriptionRole:
				line.WriteString(current.styles.segment(current.styles.rootDescription, segment.text))
			case rootCompleted:
				style := current.styles.rootCompleted.Strikethrough(segment.strike && current.styles.colorEnabled && !current.styles.plainTextFallback)
				line.WriteString(current.styles.segment(style, segment.text))
			default:
				line.WriteString(segment.text)
			}
		}
		lines[index] = current.styles.paddedLine(current.styles.contextText, line.String(), width, current.layout.PaneLeftPadding, current.layout.PaneRightPadding)
	}
	return lines
}
