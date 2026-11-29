package tui

import (
	"image/color"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/colorprofile"
)

const (
	statusIndicatorFilled = "●"
	statusIndicatorOpen   = "○"
	plainSelectedSuffix   = " [selected]"
	plainFocusedSuffix    = " [focused]"
	lightToastInk         = "#FAF8F5"
	darkToastInk          = "#121316"
	lightAccentStrong     = "#265496"
	darkAccentStrong      = "#84B6FF"
	lightNeutralMuted     = "#5C6470"
	darkNeutralMuted      = "#959EAB"
	lightSuccess          = "#1B714C"
	darkSuccess           = "#77D4A8"
	lightRootDescription  = "#4A596F"
	darkRootDescription   = "#A8B9D1"
	lightWarning          = "#8F5406"
	darkWarning           = "#EDBE62"
	lightFailure          = "#972622"
	darkFailure           = "#F7857F"
	lightTrack            = "#C6CEDB"
	darkTrack             = "#464E58"
)

type spacingTokens struct {
	headerLeftPadding  int
	headerRightPadding int
	headerColumnGap    int
	headerLabelGap     int
	paneLeftPadding    int
	paneRightPadding   int
	wideSeparatorWidth int
}

func shellSpacing() spacingTokens {
	return spacingTokens{
		headerLeftPadding:  1,
		headerRightPadding: 1,
		headerColumnGap:    2,
		headerLabelGap:     1,
		paneLeftPadding:    1,
		paneRightPadding:   1,
		wideSeparatorWidth: 1,
	}
}

type semanticStatus uint8

const (
	statusLoading semanticStatus = iota
	statusIdle
	statusSuccess
	statusWarning
	statusError
)

type palette struct {
	accentStrong    color.Color
	neutralMuted    color.Color
	success         color.Color
	rootDescription color.Color
	warning         color.Color
	failure         color.Color
	track           color.Color
}

type styleSheet struct {
	colorEnabled      bool
	plainTextFallback bool
	headerProduct     lipgloss.Style
	headerVersion     lipgloss.Style
	page              lipgloss.Style
	headerLabel       lipgloss.Style
	menuItem          lipgloss.Style
	menuSelected      lipgloss.Style
	menuInactive      lipgloss.Style
	contextTitle      lipgloss.Style
	contextFocus      lipgloss.Style
	contextText       lipgloss.Style
	separator         lipgloss.Style
	footerKey         lipgloss.Style
	footerAction      lipgloss.Style
	tooSmall          lipgloss.Style
	statusLoading     lipgloss.Style
	statusIdle        lipgloss.Style
	statusOK          lipgloss.Style
	statusWarn        lipgloss.Style
	statusError       lipgloss.Style
	contextSuccess    lipgloss.Style
	rootDescription   lipgloss.Style
	rootCompleted     lipgloss.Style
	toastPill         lipgloss.Style
	quotaAccountLabel lipgloss.Style
	quotaHeaderMuted  lipgloss.Style
	quotaGaugeAccent  lipgloss.Style
	quotaGaugeTrack   lipgloss.Style
}

func newStyleSheet(
	isDark, colorEnabled, plainTextFallback bool,
	profile colorprofile.Profile, backgroundKnown bool,
) styleSheet {
	activeStyle := colorEnabled && !plainTextFallback
	paletteEnabled := activeStyle && profile == colorprofile.TrueColor && backgroundKnown
	colors := newPalette(isDark, paletteEnabled)
	toastInk := lipgloss.LightDark(isDark)(lipgloss.Color(lightToastInk), lipgloss.Color(darkToastInk))
	return styleSheet{
		colorEnabled:      activeStyle,
		plainTextFallback: plainTextFallback,
		headerProduct:     lipgloss.NewStyle().Foreground(colors.accentStrong).Bold(activeStyle),
		headerVersion:     lipgloss.NewStyle().Foreground(colors.neutralMuted),
		page:              lipgloss.NewStyle(),
		headerLabel:       lipgloss.NewStyle().Foreground(colors.neutralMuted),
		menuItem:          lipgloss.NewStyle(),
		menuSelected:      lipgloss.NewStyle().Foreground(colors.accentStrong).Bold(true),
		menuInactive:      lipgloss.NewStyle().Underline(true),
		contextTitle:      lipgloss.NewStyle(),
		contextFocus:      lipgloss.NewStyle().Bold(!plainTextFallback),
		contextText:       lipgloss.NewStyle(),
		contextSuccess:    lipgloss.NewStyle().Foreground(colors.success).Bold(activeStyle),
		rootDescription:   lipgloss.NewStyle().Foreground(colors.rootDescription),
		rootCompleted:     lipgloss.NewStyle().Foreground(colors.success),
		toastPill: lipgloss.NewStyle().Foreground(colorForMode(paletteEnabled, toastInk)).
			Background(colors.success).Bold(activeStyle),
		quotaAccountLabel: lipgloss.NewStyle().Bold(activeStyle),
		quotaHeaderMuted:  lipgloss.NewStyle().Foreground(colors.neutralMuted),
		quotaGaugeAccent:  lipgloss.NewStyle().Foreground(colors.accentStrong),
		quotaGaugeTrack:   lipgloss.NewStyle().Foreground(colors.track),
		separator:         lipgloss.NewStyle().Foreground(colors.track),
		footerKey:         lipgloss.NewStyle().Bold(activeStyle),
		footerAction:      lipgloss.NewStyle().Foreground(colors.neutralMuted),
		tooSmall:          lipgloss.NewStyle().Align(lipgloss.Center),
		statusLoading:     lipgloss.NewStyle(),
		statusIdle:        lipgloss.NewStyle().Foreground(colors.neutralMuted),
		statusOK:          lipgloss.NewStyle().Foreground(colors.success),
		statusWarn:        lipgloss.NewStyle().Foreground(colors.warning),
		statusError:       lipgloss.NewStyle().Foreground(colors.failure),
	}
}

func newPalette(isDark, enabled bool) palette {
	lightDark := lipgloss.LightDark(isDark)
	return palette{
		accentStrong:    colorForMode(enabled, lightDark(lipgloss.Color(lightAccentStrong), lipgloss.Color(darkAccentStrong))),
		neutralMuted:    colorForMode(enabled, lightDark(lipgloss.Color(lightNeutralMuted), lipgloss.Color(darkNeutralMuted))),
		success:         colorForMode(enabled, lightDark(lipgloss.Color(lightSuccess), lipgloss.Color(darkSuccess))),
		rootDescription: colorForMode(enabled, lightDark(lipgloss.Color(lightRootDescription), lipgloss.Color(darkRootDescription))),
		warning:         colorForMode(enabled, lightDark(lipgloss.Color(lightWarning), lipgloss.Color(darkWarning))),
		failure:         colorForMode(enabled, lightDark(lipgloss.Color(lightFailure), lipgloss.Color(darkFailure))),
		track:           colorForMode(enabled, lightDark(lipgloss.Color(lightTrack), lipgloss.Color(darkTrack))),
	}
}

func colorForMode(enabled bool, value color.Color) color.Color {
	if !enabled {
		return lipgloss.NoColor{}
	}
	return value
}

func (styles styleSheet) segment(
	style lipgloss.Style,
	text string,
) string {
	const anchor = "\ue000"
	envelope := style.Inline(true).Render(anchor)
	before, after, found := strings.Cut(envelope, anchor)
	if !found {
		return style.Inline(true).Render(text)
	}
	return before + text + after
}

func (styles styleSheet) line(style lipgloss.Style, text string, width int) string {
	if width <= 0 {
		return ""
	}
	if !strings.Contains(text, "\x1b") {
		visible := truncateModelText(text, width)
		rendered := styles.segment(style, visible)
		return rendered + strings.Repeat(
			" ",
			max(width-lipgloss.Width(visible), 0),
		)
	}
	return style.
		Inline(true).
		Width(width).
		MaxWidth(width).
		Render(text)
}

func (styles styleSheet) composedLine(text string, width int) string {
	return styles.line(lipgloss.NewStyle(), text, width)
}

func (styles styleSheet) hyperlink(url, text string) string {
	if styles.plainTextFallback || url == "" {
		return text
	}
	return styles.contextText.Hyperlink(url).Render(text)
}

func (styles styleSheet) paddedLine(
	style lipgloss.Style,
	text string,
	width, leftPadding, rightPadding int,
) string {
	if width <= 0 {
		return ""
	}
	leftPadding = clamp(leftPadding, 0, width)
	rightPadding = clamp(rightPadding, 0, width-leftPadding)
	contentWidth := width - leftPadding - rightPadding
	return strings.Repeat(" ", leftPadding) +
		styles.line(style, text, contentWidth) +
		strings.Repeat(" ", rightPadding)
}

func (styles styleSheet) statusIndicator(
	kind semanticStatus,
	animationFrame uint8,
) string {
	indicator := statusIndicatorFilled
	if kind == statusLoading && animationFrame%2 == 1 {
		indicator = statusIndicatorOpen
	}
	switch kind {
	case statusIdle:
		return styles.statusIdle.Render(indicator)
	case statusSuccess:
		return styles.statusOK.Render(indicator)
	case statusWarning:
		return styles.statusWarn.Render(indicator)
	case statusError:
		return styles.statusError.Render(indicator)
	default:
		return styles.statusLoading.Render(indicator)
	}
}

func (styles styleSheet) warningIndicator() string {
	return styles.statusWarn.Render("▲")
}
