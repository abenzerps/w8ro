package tui

const (
	gridHeaderContentHeight    = 2
	stackedHeaderContentHeight = 4
	headerSpacerHeight         = 1
	headerNoticeGap            = 2
	expandedHeaderMinHeight    = 20
	footerHeight               = 1
	wideMinWidth               = 80
	minimumWidth               = 48
	minimumHeight              = 14
	minimumRailWidth           = 28
	maximumRailWidth           = 28
)

type layoutMode uint8

const (
	layoutTooSmall layoutMode = iota
	layoutNarrow
	layoutWide
)

type headerLayoutMode uint8

const (
	headerStacked headerLayoutMode = iota
	headerGrid
)

type headerLayoutInput struct {
	IdentityWidth int
	LeftWidth     int
	Rows          [gridHeaderContentHeight]headerGridRowInput
	LabelWidth    int
	Notice        headerNoticeInput
}

type headerNoticeInput struct {
	Width        int
	FirstWidth   int
	SecondWidth  int
	CompactWidth int
}

type headerNoticeVariant uint8

const (
	headerNoticeNone headerNoticeVariant = iota
	headerNoticeFull
	headerNoticeSplit
	headerNoticeCompact
	headerNoticeCommand
)

type headerGridRowInput struct {
	RightWidth int
	LabelWidth int
}

type headerGridRowGeometry struct {
	LeftWidth  int
	RightWidth int
	LabelWidth int
	GapWidth   int
}

type layoutGeometry struct {
	Width               int
	Height              int
	HeaderHeight        int
	HeaderMode          headerLayoutMode
	HeaderNoticeInline  bool
	HeaderNoticeLines   int
	HeaderNoticeVariant headerNoticeVariant
	HeaderColumnGap     int
	HeaderGridRows      [gridHeaderContentHeight]headerGridRowGeometry
	HeaderLeftPad       int
	HeaderRightPad      int
	HeaderLabelWidth    int
	HeaderGapWidth      int
	HeaderValueWidth    int
	BodyHeight          int
	FooterHeight        int
	RailWidth           int
	RailContentWidth    int
	SeparatorWidth      int
	ContextWidth        int
	ContextContentWidth int
	PaneLeftPadding     int
	PaneRightPadding    int
	Mode                layoutMode
}

func calculateBodyLayout(
	width, height int,
	headerInput headerLayoutInput,
	fullWidthBody bool,
) layoutGeometry {
	width = max(width, 0)
	height = max(height, 0)

	spacing := shellSpacing()
	headerLeftPad := min(spacing.headerLeftPadding, width)
	headerRightPad := min(
		spacing.headerRightPadding,
		max(width-headerLeftPad, 0),
	)
	headerContentWidth := max(width-headerLeftPad-headerRightPad, 0)
	headerMode := headerStacked
	headerColumnGap := 0
	var headerGridRows [gridHeaderContentHeight]headerGridRowGeometry
	headerLeftNeed := max(headerInput.LeftWidth, 0)
	headerRightNeed := 0
	for _, row := range headerInput.Rows {
		headerRightNeed = max(headerRightNeed, max(row.RightWidth, 0))
	}
	if headerLeftNeed+spacing.headerColumnGap+headerRightNeed <=
		headerContentWidth {
		headerMode = headerGrid
		headerColumnGap = spacing.headerColumnGap
		for index, input := range headerInput.Rows {
			rightWidth := max(input.RightWidth, 0)
			labelWidth := min(max(input.LabelWidth, 0), rightWidth)
			gapWidth := min(
				spacing.headerLabelGap,
				max(rightWidth-labelWidth, 0),
			)
			headerGridRows[index] = headerGridRowGeometry{
				LeftWidth:  headerContentWidth - headerColumnGap - rightWidth,
				RightWidth: rightWidth,
				LabelWidth: labelWidth,
				GapWidth:   gapWidth,
			}
		}
	}

	footer := min(footerHeight, height)
	noticeInline, noticeVariant, noticeLines := calculateHeaderNotice(
		headerContentWidth, height-footer, headerMode, headerInput,
	)
	header := responsiveHeaderHeight(height, footer, headerMode, noticeLines)
	body := max(height-header-footer, 0)
	labelWidth := min(max(headerInput.LabelWidth, 0), headerContentWidth)
	gapWidth := min(
		spacing.headerLabelGap,
		max(headerContentWidth-labelWidth, 0),
	)
	geometry := layoutGeometry{
		Width:               width,
		Height:              height,
		HeaderHeight:        header,
		HeaderMode:          headerMode,
		HeaderNoticeInline:  noticeInline,
		HeaderNoticeLines:   noticeLines,
		HeaderNoticeVariant: noticeVariant,
		HeaderColumnGap:     headerColumnGap,
		HeaderGridRows:      headerGridRows,
		HeaderLeftPad:       headerLeftPad,
		HeaderRightPad:      headerRightPad,
		HeaderLabelWidth:    labelWidth,
		HeaderGapWidth:      gapWidth,
		HeaderValueWidth:    max(headerContentWidth-labelWidth-gapWidth, 0),
		BodyHeight:          body,
		FooterHeight:        footer,
		PaneLeftPadding:     spacing.paneLeftPadding,
		PaneRightPadding:    spacing.paneRightPadding,
		Mode:                layoutTooSmall,
	}
	if width < minimumWidth || height < minimumHeight {
		return geometry
	}
	if fullWidthBody {
		geometry.Mode = layoutWide
		if width < wideMinWidth {
			geometry.Mode = layoutNarrow
		}
		geometry.ContextWidth = width
		geometry.ContextContentWidth = paneContentWidth(width, spacing)
		return geometry
	}
	if width < wideMinWidth {
		geometry.Mode = layoutNarrow
		geometry.RailWidth = width
		geometry.RailContentWidth = paneContentWidth(width, spacing)
		return geometry
	}

	geometry.Mode = layoutWide
	geometry.RailWidth = clamp(width/4, minimumRailWidth, maximumRailWidth)
	geometry.RailContentWidth = paneContentWidth(geometry.RailWidth, spacing)
	geometry.SeparatorWidth = spacing.wideSeparatorWidth
	geometry.ContextWidth = width - geometry.RailWidth - geometry.SeparatorWidth
	geometry.ContextContentWidth = paneContentWidth(
		geometry.ContextWidth,
		spacing,
	)
	return geometry
}

// Choose a complete notice before reserving header rows, including too-small
// layouts. The renderer never has to discard half of a two-line notice.
func calculateHeaderNotice(width, height int, mode headerLayoutMode, input headerLayoutInput) (bool, headerNoticeVariant, int) {
	notice := input.Notice
	if notice.Width <= 0 || height <= 0 {
		return false, headerNoticeNone, 0
	}
	baseHeight := stackedHeaderContentHeight
	if mode == headerGrid {
		baseHeight = gridHeaderContentHeight
		leftBudget := width - shellSpacing().headerColumnGap - headerRightColumnWidth(input.Rows)
		if input.IdentityWidth+headerNoticeGap+notice.Width <= leftBudget {
			return true, headerNoticeFull, 0
		}
	}
	budget := max(height-baseHeight, 0)
	if budget >= 1 && notice.Width <= width {
		return false, headerNoticeFull, 1
	}
	if budget >= 2 && notice.FirstWidth <= width && notice.SecondWidth <= width {
		return false, headerNoticeSplit, 2
	}
	if budget >= 1 && notice.CompactWidth > 0 && notice.CompactWidth <= width {
		return false, headerNoticeCompact, 1
	}
	if budget >= 1 && notice.SecondWidth > 0 && notice.SecondWidth <= width {
		return false, headerNoticeCommand, 1
	}
	return false, headerNoticeNone, 0
}

func headerRightColumnWidth(rows [gridHeaderContentHeight]headerGridRowInput) int {
	width := 0
	for _, row := range rows {
		width = max(width, max(row.RightWidth, 0))
	}
	return width
}

func paneContentWidth(width int, spacing spacingTokens) int {
	return max(width-spacing.paneLeftPadding-spacing.paneRightPadding, 0)
}

func responsiveHeaderHeight(
	height, footer int,
	mode headerLayoutMode,
	noticeLines int,
) int {
	target := stackedHeaderContentHeight
	if mode == headerGrid {
		target = gridHeaderContentHeight
	}
	target += max(noticeLines, 0)
	if height >= expandedHeaderMinHeight {
		target += headerSpacerHeight
	}
	return min(target, max(height-footer, 0))
}

func clamp(value, low, high int) int {
	return min(max(value, low), high)
}
