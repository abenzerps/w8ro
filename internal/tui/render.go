package tui

import (
	"strconv"
	"strings"

	"charm.land/lipgloss/v2"
)

const (
	productName       = "w8ro.com"
	rootPageName      = "Main Menu"
	apiHeaderLabel    = "API"
	tooSmallText      = "Terminal too small"
	quitFooterText    = "q Quit"
	wideSeparatorText = "│"
)

func mainMenuItems() [9]string {
	return [9]string{
		"Add Account",
		"Manage Accounts",
		"Models",
		"Quota Status",
		"Platforms",
		"API Keys",
		"Service",
		"System",
		"Exit",
	}
}

func renderShell(current model) string {
	if current.normalRootPanel() {
		return renderShellWithContext(current, contextPresentation{})
	}
	return renderShellWithContext(current, current.contextPresentation())
}

func renderShellWithContext(current model, presentation contextPresentation) string {
	geometry := current.layout
	var rootRows []rootOverviewRow
	if current.normalRootPanel() && presentation.title == "" {
		rootRows = current.rootOverviewRows(current.contextContentWidth(), geometry.BodyHeight)
		presentation = rootOverviewPresentation(rootRows)
	}
	if geometry.Height <= 0 {
		return ""
	}
	lines := make([]string, 0, geometry.Height)
	lines = append(lines, renderHeaderFacts(
		geometry,
		current.styles,
		presentHeader(
			current.header,
			current.service,
			current.availability,
			current.notice,
		),
		current.serviceFrame,
	)...)
	if current.hasAuthorizationFeedbackRail() {
		railGeometry := geometry
		railGeometry.BodyHeight = max(geometry.BodyHeight-1, 0)
		lines = append(lines, renderBodyWithGeometry(current, presentation, railGeometry, rootRows)...)
		lines = append(lines, renderAuthorizationFeedback(
			current.clipboardFeedbackNotice(),
			geometry.Width,
			current.styles,
		))
	} else {
		lines = append(lines, renderBody(current, presentation, rootRows)...)
	}
	if geometry.FooterHeight > 0 {
		viewport := calculateViewport(
			presentation.lines,
			current.contextHeight(),
			current.contextOffset,
		)
		footer := renderFooter(
			current.keyHints(viewport.Scrollable),
			geometry.Width,
			current.styles,
		)
		lines = append(
			lines,
			current.styles.composedLine(footer, geometry.Width),
		)
	}
	return strings.Join(lines, "\n")
}

func renderHeaderFacts(
	geometry layoutGeometry,
	styles styleSheet,
	presentation headerPresentation,
	serviceFrame uint8,
) []string {
	lines := blankLines(geometry.HeaderHeight, geometry.Width, styles)
	if geometry.HeaderMode == headerGrid {
		if geometry.HeaderHeight > 0 {
			lines[0] = renderHeaderGridLine(
				geometry,
				geometry.HeaderGridRows[0],
				styles,
				renderHeaderIdentityLine(
					styles,
					presentation,
					geometry.HeaderGridRows[0].LeftWidth,
					geometry.HeaderNoticeInline,
				),
				presentation.serviceLabel,
				renderServiceValue(
					styles,
					presentation.serviceKind,
					presentation.serviceText,
					serviceFrame,
				),
			)
		}
		if geometry.HeaderHeight > 1 {
			lines[1] = renderHeaderGridLine(
				geometry,
				geometry.HeaderGridRows[1],
				styles,
				renderHeaderAPIEndpoint(
					styles,
					presentation.apiLabel,
					presentation.apiURL,
					geometry.HeaderGridRows[1].LeftWidth,
				),
				presentation.routingLabel,
				styles.segment(styles.page, presentation.routingText),
			)
		}
	} else {
		renderStackedHeaderFacts(geometry, styles, presentation, serviceFrame, lines)
	}
	renderHeaderNoticeLines(geometry, styles, presentation, lines)
	return lines
}

func renderStackedHeaderFacts(
	geometry layoutGeometry,
	styles styleSheet,
	presentation headerPresentation,
	serviceFrame uint8,
	lines []string,
) {
	if geometry.HeaderHeight > 0 {
		contentWidth := max(
			geometry.Width-geometry.HeaderLeftPad-geometry.HeaderRightPad,
			0,
		)
		lines[0] = strings.Repeat(" ", geometry.HeaderLeftPad) +
			renderHeaderIdentity(
				styles,
				presentation.productName,
				presentation.version,
				contentWidth,
			) +
			strings.Repeat(" ", geometry.HeaderRightPad)
	}
	if geometry.HeaderHeight > 1 {
		contentWidth := max(
			geometry.Width-geometry.HeaderLeftPad-geometry.HeaderRightPad,
			0,
		)
		lines[1] = strings.Repeat(" ", geometry.HeaderLeftPad) +
			renderHeaderAPIEndpoint(
				styles,
				presentation.apiLabel,
				presentation.apiURL,
				contentWidth,
			) +
			strings.Repeat(" ", geometry.HeaderRightPad)
	}
	if geometry.HeaderHeight > 2 {
		lines[2] = renderStackedHeaderFactLine(
			geometry,
			styles,
			presentation.serviceLabel,
			renderServiceValue(
				styles,
				presentation.serviceKind,
				presentation.serviceText,
				serviceFrame,
			),
		)
	}
	if geometry.HeaderHeight > 3 {
		lines[3] = renderStackedHeaderFactLine(
			geometry,
			styles,
			presentation.routingLabel,
			styles.segment(styles.page, presentation.routingText),
		)
	}
}

func renderHeaderNoticeLines(
	geometry layoutGeometry,
	styles styleSheet,
	presentation headerPresentation,
	lines []string,
) {
	if geometry.HeaderNoticeLines == 0 {
		return
	}
	start := stackedHeaderContentHeight
	if geometry.HeaderMode == headerGrid {
		start = gridHeaderContentHeight
	}
	for index := 0; index < geometry.HeaderNoticeLines; index++ {
		if geometry.HeaderHeight <= start+index {
			return
		}
		text := presentation.notice
		switch geometry.HeaderNoticeVariant {
		case headerNoticeSplit:
			text = presentation.noticeFirst
			if index > 0 {
				text = presentation.noticeSecond
			}
		case headerNoticeCompact:
			text = presentation.noticeCompact
		case headerNoticeCommand:
			text = presentation.noticeSecond
		}
		lines[start+index] = renderHeaderNoticeLine(geometry, styles, text)
	}
}

func renderHeaderIdentityLine(
	styles styleSheet,
	presentation headerPresentation,
	width int,
	notice bool,
) string {
	if width <= 0 {
		return ""
	}
	if !notice || presentation.notice == "" {
		return renderHeaderIdentity(
			styles,
			presentation.productName,
			presentation.version,
			width,
		)
	}
	identity := renderHeaderIdentityContent(
		styles,
		presentation.productName,
		presentation.version,
	)
	used := lipgloss.Width(presentation.identity) +
		headerNoticeGap +
		lipgloss.Width(presentation.notice)
	return identity +
		strings.Repeat(" ", headerNoticeGap) +
		renderHeaderNotice(styles, presentation.notice) +
		strings.Repeat(" ", max(width-used, 0))
}

func renderHeaderNoticeLine(
	geometry layoutGeometry,
	styles styleSheet,
	text string,
) string {
	contentWidth := max(
		geometry.Width-geometry.HeaderLeftPad-geometry.HeaderRightPad,
		0,
	)
	padding := strings.Repeat(
		" ",
		max(contentWidth-lipgloss.Width(text), 0),
	)
	return strings.Repeat(" ", geometry.HeaderLeftPad) +
		renderHeaderNotice(styles, text) +
		padding +
		strings.Repeat(" ", geometry.HeaderRightPad)
}

func renderHeaderIdentityContent(
	styles styleSheet,
	product, version string,
) string {
	plain := product + " " + version
	if styles.plainTextFallback || !styles.colorEnabled {
		return plain
	}
	return styles.segment(styles.headerProduct, product) +
		" " +
		styles.segment(styles.headerVersion, version)
}

func renderHeaderNotice(styles styleSheet, text string) string {
	if styles.plainTextFallback || !styles.colorEnabled {
		return text
	}
	return styles.segment(styles.statusWarn, text)
}

func renderHeaderIdentity(
	styles styleSheet,
	product, version string,
	width int,
) string {
	if width <= 0 {
		return ""
	}
	plain := product + " " + version
	preview := truncateModelText(plain, width)
	previewWidth := lipgloss.Width(preview)
	padding := strings.Repeat(" ", max(width-previewWidth, 0))

	if styles.plainTextFallback || !styles.colorEnabled {
		return preview + padding
	}

	productWidth := lipgloss.Width(product)
	if previewWidth <= productWidth {
		return styles.segment(styles.headerProduct, preview) + padding
	}
	if previewWidth <= productWidth+1 {
		return styles.segment(styles.headerProduct, product) +
			preview[len(product):] +
			padding
	}
	return styles.segment(styles.headerProduct, product) +
		" " +
		styles.segment(styles.headerVersion, preview[len(product)+1:]) +
		padding
}

func renderHeaderAPIEndpoint(
	styles styleSheet,
	apiLabel, apiURL string,
	width int,
) string {
	if width <= 0 {
		return ""
	}
	plain := apiLabel + " " + apiURL
	preview := truncateModelText(plain, width)
	previewWidth := lipgloss.Width(preview)
	padding := strings.Repeat(" ", max(width-previewWidth, 0))

	if styles.plainTextFallback || !styles.colorEnabled {
		return preview + padding
	}

	labelWidth := lipgloss.Width(apiLabel)
	labelBytes := len(apiLabel)
	if lipgloss.Width(preview) <= labelWidth {
		return styles.segment(styles.headerLabel, preview) + padding
	}

	labelSegment := styles.segment(styles.headerLabel, apiLabel)
	rest := preview[labelBytes:]
	if strings.HasPrefix(rest, " ") {
		return labelSegment + " " + styles.segment(styles.page, rest[1:]) + padding
	}
	return labelSegment + styles.segment(styles.page, rest) + padding
}

func renderServiceValue(
	styles styleSheet,
	kind semanticStatus,
	text string,
	serviceFrame uint8,
) string {
	return styles.statusIndicator(kind, serviceFrame) +
		" " +
		styles.segment(styles.page, text)
}

func renderHeaderGridLine(
	geometry layoutGeometry,
	row headerGridRowGeometry,
	styles styleSheet,
	leftContent, label, value string,
) string {
	gap := strings.Repeat(" ", geometry.HeaderColumnGap)
	right := renderHeaderFactContent(
		styles,
		label,
		value,
		row.RightWidth,
		row.LabelWidth,
		row.GapWidth,
	)
	return strings.Repeat(" ", geometry.HeaderLeftPad) +
		leftContent +
		gap +
		right +
		strings.Repeat(" ", geometry.HeaderRightPad)
}

func renderStackedHeaderFactLine(
	geometry layoutGeometry,
	styles styleSheet,
	label, value string,
) string {
	contentWidth := max(
		geometry.Width-geometry.HeaderLeftPad-geometry.HeaderRightPad,
		0,
	)
	content := renderHeaderFactContent(
		styles,
		label,
		value,
		contentWidth,
		geometry.HeaderLabelWidth,
		geometry.HeaderGapWidth,
	)
	return strings.Repeat(" ", geometry.HeaderLeftPad) +
		content +
		strings.Repeat(" ", geometry.HeaderRightPad)
}

func renderHeaderFactContent(
	styles styleSheet,
	label, value string,
	width, labelWidth, gapWidth int,
) string {
	labelWidth = min(max(labelWidth, 0), max(width, 0))
	gapWidth = min(max(gapWidth, 0), max(width-labelWidth, 0))
	valueWidth := max(width-labelWidth-gapWidth, 0)
	labelText := styles.line(styles.headerLabel, label, labelWidth)
	gap := strings.Repeat(" ", gapWidth)
	valueText := styles.composedLine(value, valueWidth)
	return labelText + gap + valueText
}

func renderBody(current model, presentation contextPresentation, rootRows []rootOverviewRow) []string {
	return renderBodyWithGeometry(current, presentation, current.layout, rootRows)
}

func renderBodyWithGeometry(current model, presentation contextPresentation, geometry layoutGeometry, rootRows []rootOverviewRow) []string {
	if geometry.BodyHeight == 0 {
		return nil
	}
	if geometry.Mode == layoutTooSmall {
		lines := blankLines(geometry.BodyHeight, geometry.Width, current.styles)
		lines[geometry.BodyHeight/2] = current.styles.line(
			current.styles.tooSmall,
			tooSmallText,
			geometry.Width,
		)
		return lines
	}
	if geometry.ContextWidth == geometry.Width {
		return renderContextPane(
			current,
			presentation,
			geometry.Width,
			geometry.BodyHeight,
			rootRows,
		)
	}

	if geometry.Mode == layoutNarrow {
		if current.focus == focusContext {
			return renderContextPane(
				current,
				presentation,
				geometry.Width,
				geometry.BodyHeight,
				rootRows,
			)
		}
		return renderRail(current, geometry.Width, geometry.BodyHeight)
	}

	rail := renderRail(current, geometry.RailWidth, geometry.BodyHeight)
	context := renderContextPane(
		current,
		presentation,
		geometry.ContextWidth,
		geometry.BodyHeight,
		rootRows,
	)
	lines := make([]string, geometry.BodyHeight)
	for index := range lines {
		separator := current.styles.line(
			current.styles.separator,
			wideSeparatorText,
			geometry.SeparatorWidth,
		)
		lines[index] = rail[index] + separator + context[index]
	}
	return lines
}

func renderAuthorizationFeedback(notice string, width int, styles styleSheet) string {
	if width <= 0 {
		return ""
	}
	if notice != "url copied" && notice != "key copied" {
		return strings.Repeat(" ", width)
	}
	if !styles.colorEnabled || styles.plainTextFallback {
		visibleWidth := lipgloss.Width(notice)
		if visibleWidth >= width {
			return styles.line(lipgloss.NewStyle(), notice, width)
		}
		leftPadding := (width - visibleWidth) / 2
		rightPadding := width - visibleWidth - leftPadding
		return strings.Repeat(" ", leftPadding) + notice + strings.Repeat(" ", rightPadding)
	}

	pillText := " " + notice + " "
	visibleWidth := lipgloss.Width(pillText)
	if visibleWidth >= width {
		return styles.line(styles.toastPill, pillText, width)
	}
	leftPadding := (width - visibleWidth) / 2
	rightPadding := width - visibleWidth - leftPadding
	return strings.Repeat(" ", leftPadding) +
		styles.segment(styles.toastPill, pillText) +
		strings.Repeat(" ", rightPadding)
}

func renderRail(current model, width, height int) []string {
	lines := blankLines(height, width, current.styles)
	items := mainMenuItems()
	start := clamp(current.selection-height+1, 0, max(len(items)-height, 0))
	for index := 0; index < min(len(items), height); index++ {
		itemIndex := start + index
		item := items[itemIndex]
		itemStyle := current.styles.menuItem
		if itemIndex == current.selection {
			if current.styles.plainTextFallback {
				item += plainSelectedSuffix
			}
			itemStyle = current.styles.menuSelected
			if current.focus != focusRail {
				itemStyle = current.styles.menuInactive
			}
		}
		lines[index] = current.styles.paddedLine(
			itemStyle,
			item,
			width,
			current.layout.PaneLeftPadding,
			current.layout.PaneRightPadding,
		)
	}
	return lines
}

func renderContextPane(
	current model,
	presentation contextPresentation,
	width, height int,
	rootPlans ...[]rootOverviewRow,
) []string {
	if len(presentation.fixedActions) > 0 {
		return renderConnectionInfoPane(current, presentation, width, height)
	}
	if current.normalRootPanel() && presentation.title == "" {
		var rows []rootOverviewRow
		if len(rootPlans) > 0 {
			rows = rootPlans[0]
		} else {
			for _, line := range presentation.lines {
				rows = append(rows, rootPlainRow(line))
			}
		}
		return renderRootOverviewPane(current, rows, width, height)
	}
	lines := blankLines(height, width, current.styles)
	if height == 0 {
		return lines
	}

	viewport := calculateViewport(
		presentation.lines,
		max(height-contextTitleHeight, 0),
		current.contextOffset,
	)
	titleWidth := max(
		width-current.layout.PaneLeftPadding-current.layout.PaneRightPadding,
		0,
	)
	title := contextTitle(presentation.title, viewport, titleWidth)
	titleStyle := current.styles.contextTitle
	if current.focus == focusContext {
		titleStyle = current.styles.contextFocus
		if current.styles.plainTextFallback {
			titleWidth = max(titleWidth-lipgloss.Width(plainFocusedSuffix), 0)
			title = truncateModelText(title, titleWidth)
			title += plainFocusedSuffix
		} else {
			title = truncateModelText(title, titleWidth)
		}
	} else {
		title = truncateModelText(title, titleWidth)
	}
	lines[0] = current.styles.paddedLine(
		titleStyle,
		title,
		width,
		current.layout.PaneLeftPadding,
		current.layout.PaneRightPadding,
	)
	leftPad := clamp(current.layout.PaneLeftPadding, 0, width)
	rightPad := clamp(current.layout.PaneRightPadding, 0, width-leftPad)
	contentWidth := width - leftPad - rightPad
	for index, line := range viewport.Lines {
		if index+contextTitleHeight >= len(lines) {
			break
		}
		lineIndex := viewport.Offset + index
		lineStyle := current.styles.contextText
		lineText := line
		if presentation.lineHeadings[lineIndex] {
			lineStyle = current.styles.contextTitle.Bold(current.styles.colorEnabled && !current.styles.plainTextFallback)
		}
		if suffix := presentation.lineWarningSuffixes[lineIndex]; suffix != "" && strings.HasSuffix(lineText, suffix) {
			lineText = strings.TrimSuffix(lineText, suffix) + current.styles.segment(current.styles.statusWarn, suffix)
		}
		if presentation.selectedLine != nil &&
			lineIndex == *presentation.selectedLine {
			lineStyle = current.styles.menuSelected
			if current.styles.plainTextFallback {
				lineText += plainSelectedSuffix
			}
		}
		if status, present := presentation.lineStatuses[lineIndex]; present {
			indicator := current.styles.statusIndicator(status, 0)
			if presentation.lineWarningMarkers[lineIndex] {
				indicator = current.styles.warningIndicator()
			}
			indicator += " "
			indicatorWidth := lipgloss.Width(indicator)
			var renderedLine string
			if contentWidth <= indicatorWidth {
				renderedLine = current.styles.composedLine(indicator, contentWidth)
			} else {
				renderedLine = indicator + current.styles.line(
					lineStyle,
					lineText,
					contentWidth-indicatorWidth,
				)
			}
			lines[index+contextTitleHeight] = strings.Repeat(" ", leftPad) +
				renderedLine +
				strings.Repeat(" ", rightPad)
		} else if presentation.unpaddedLines[lineIndex] {
			if width <= 0 {
				lines[index+contextTitleHeight] = ""
			} else {
				lines[index+contextTitleHeight] = lineText
			}
		} else {
			lines[index+contextTitleHeight] = current.styles.paddedLine(
				lineStyle,
				lineText,
				width,
				current.layout.PaneLeftPadding,
				current.layout.PaneRightPadding,
			)
		}
	}
	return lines
}

func contextTitle(title string, viewport viewportWindow, width int) string {
	if !viewport.Scrollable {
		return title
	}
	indicators := ""
	if viewport.HasAbove {
		indicators += "↑"
	}
	if viewport.HasBelow {
		indicators += "↓"
	}
	if indicators == "" {
		return title
	}

	position := strconv.Itoa(viewport.Offset+1) +
		"/" +
		strconv.Itoa(viewport.MaxOffset+viewport.Height)
	withPosition := "[" + indicators + " " + position + "] "
	if lipgloss.Width(withPosition) <= width {
		return withPosition + title
	}
	directionsOnly := "[" + indicators + "] "
	if lipgloss.Width(directionsOnly) <= width {
		return directionsOnly + title
	}
	return title
}

func renderFooter(hints []keyHint, width int, styles styleSheet) string {
	if width <= 0 {
		return ""
	}
	left, right := footerGroups(hints)
	if footerGroupsWidth(left, right) > width && len(right) > 0 && !right[len(right)-1].footerMustShow {
		right = right[:len(right)-1]
	}
	for footerGroupsWidth(left, right) > width && len(left) > 1 {
		left = left[:len(left)-1]
	}
	if footerGroupsWidth(left, right) > width && len(right) > 0 {
		left = nil
	}
	if footerGroupsWidth(left, right) > width && len(right) > 1 {
		// A modal Cancel/Close/Clear takes priority when even its help cannot fit.
		right = right[len(right)-1:]
	}
	if footerGroupsWidth(left, right) > width {
		return ""
	}
	leftText := renderFooterGroup(left, styles)
	rightText := renderFooterGroup(right, styles)
	if rightText == "" {
		return leftText
	}
	return leftText + strings.Repeat(" ", width-lipgloss.Width(leftText)-lipgloss.Width(rightText)) + rightText
}

func footerGroups(hints []keyHint) (left, right []keyHint) {
	for _, hint := range hints {
		if hint.footerHidden {
			continue
		}
		if !hint.footerRight {
			left = append(left, hint)
		} else if hint.key == "?" {
			right = append([]keyHint{hint}, right...)
		} else {
			right = append(right, hint)
		}
	}
	return left, right
}

func footerGroupsWidth(left, right []keyHint) int {
	width := 0
	count := 0
	for _, group := range [][]keyHint{left, right} {
		for _, hint := range group {
			width += lipgloss.Width(hint.key)
			if hint.action != "" {
				width += 1 + lipgloss.Width(hint.action)
			}
			count++
		}
	}
	return width + max(count-1, 0)*2
}

func renderFooterGroup(hints []keyHint, styles styleSheet) string {
	parts := make([]string, 0, len(hints))
	for _, hint := range hints {
		text := styles.segment(styles.footerKey, hint.key)
		if hint.action != "" {
			text += " " + styles.segment(styles.footerAction, hint.action)
		}
		parts = append(parts, text)
	}
	return strings.Join(parts, "  ")
}

func blankLines(count, width int, styles styleSheet) []string {
	lines := make([]string, count)
	for index := range lines {
		lines[index] = styles.line(styles.menuItem, "", width)
	}
	return lines
}
