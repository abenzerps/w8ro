package tui

import (
	"image/color"
	"math"
	"strings"
	"testing"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/colorprofile"
)

func TestSemanticStatusMeaningInDarkLightAndNoColor(t *testing.T) {
	tests := []struct {
		name         string
		isDark       bool
		colorEnabled bool
	}{
		{name: "dark", isDark: true, colorEnabled: true},
		{name: "light", isDark: false, colorEnabled: true},
		{name: "no color", isDark: true, colorEnabled: false},
	}
	statuses := []struct {
		kind semanticStatus
		text string
		want string
	}{
		{kind: statusLoading, text: "Loading", want: "[LOADING] Loading"},
		{kind: statusIdle, text: "Not installed", want: "[IDLE] Not installed"},
		{kind: statusSuccess, text: "Ready", want: "[OK] Ready"},
		{kind: statusWarning, text: "Starting", want: "[WARN] Starting"},
		{kind: statusError, text: "Unavailable", want: "[ERROR] Unavailable"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			styles := knownStyleSheet(test.isDark, test.colorEnabled, false)
			for _, status := range statuses {
				got := styles.status(status.kind, status.text)
				if !strings.Contains(got, status.want) {
					t.Fatalf("status %q does not preserve text fallback: %q", status.want, got)
				}
				if !test.colorEnabled && strings.Contains(got, "\x1b[") {
					t.Fatalf("no-color status contains ANSI styling: %q", got)
				}
			}
		})
	}

	dark := knownStyleSheet(true, true, false).status(statusSuccess, "Ready")
	light := knownStyleSheet(false, true, false).status(statusSuccess, "Ready")
	if dark == light {
		t.Fatal("dark and light semantic colors are identical")
	}
}

func TestStyledLineUsesVisibleCellWidth(t *testing.T) {
	styles := knownStyleSheet(true, true, false)
	rendered := styles.line(styles.menuSelected, "界界", 10)
	if !strings.Contains(rendered, "\x1b[") {
		t.Fatalf("styled line contains no ANSI style: %q", rendered)
	}
	if width := lipgloss.Width(rendered); width != 10 {
		t.Fatalf("styled multibyte line width = %d, want 10: %q", width, rendered)
	}

	clipped := styles.line(styles.menuSelected, "界界界", 6)
	if width := lipgloss.Width(clipped); width != 6 {
		t.Fatalf("clipped multibyte line width = %d, want 6: %q", width, clipped)
	}
}

func TestLogicalNameRendersAsOneContiguousStyleSegment(t *testing.T) {
	const name = "Google Gemini"
	current := modelAtSize(96, 28)
	current.focus = focusContext
	rendered := renderContextPane(
		current,
		contextPresentation{title: name},
		current.layout.Width,
		current.layout.BodyHeight,
	)[0]
	start := strings.Index(rendered, name)
	if start < 0 {
		t.Fatalf("logical name is not contiguous in rendered title: %q", rendered)
	}
	if styledName := rendered[start : start+len(name)]; strings.Contains(
		styledName,
		"\x1b",
	) {
		t.Fatalf(
			"logical name contains an internal style boundary: %q",
			styledName,
		)
	}
	if lipgloss.Width(rendered) != current.layout.Width {
		t.Fatalf(
			"single-segment title width=%d, want %d: %q",
			lipgloss.Width(rendered),
			current.layout.Width,
			rendered,
		)
	}
}

func TestSemanticStatusIndicatorRetainsTextIndependentMeaning(t *testing.T) {
	noColor := knownStyleSheet(true, false, false)
	for _, status := range []semanticStatus{
		statusLoading,
		statusIdle,
		statusSuccess,
		statusWarning,
		statusError,
	} {
		indicator := noColor.statusIndicator(status, 0)
		if indicator != "●" || strings.Contains(indicator, "\x1b[") ||
			lipgloss.Width(indicator) != 1 {
			t.Fatalf("no-color indicator %d = %q", status, indicator)
		}
	}
	if knownStyleSheet(true, true, false).statusIndicator(statusSuccess, 0) ==
		knownStyleSheet(true, true, false).statusIndicator(statusError, 0) {
		t.Fatal("semantic indicators use identical color output")
	}
}

func TestAttentionIndicatorUsesWarningRoleWithoutChangingSharedIndicators(t *testing.T) {
	for _, profile := range []colorprofile.Profile{colorprofile.TrueColor, colorprofile.ANSI256, colorprofile.ANSI, colorprofile.Ascii, colorprofile.NoTTY} {
		for _, dark := range []bool{false, true} {
			for _, known := range []bool{false, true} {
				styles := newStyleSheet(dark, profile >= colorprofile.ANSI, profile == colorprofile.NoTTY, profile, known)
				triangle := styles.warningIndicator()
				if triangle != styles.statusWarn.Render("▲") || stripRenderStyles(triangle) != "▲" || lipgloss.Width(triangle) != 1 {
					t.Fatalf("warning marker: %q", triangle)
				}
				for _, status := range []semanticStatus{statusIdle, statusSuccess, statusWarning, statusError, statusLoading} {
					if stripRenderStyles(styles.statusIndicator(status, 0)) != "●" {
						t.Fatal("account marker changed a shared indicator")
					}
				}
				if (profile != colorprofile.TrueColor || !known) && strings.Contains(triangle, "\x1b[") {
					t.Fatalf("fallback warning writes fixed color: %q", triangle)
				}
			}
		}
	}
}

func TestServiceSemanticRolesUseDistinctColorIndicators(t *testing.T) {
	roles := []semanticStatus{
		statusLoading,
		statusIdle,
		statusSuccess,
		statusWarning,
		statusError,
	}
	for _, isDark := range []bool{false, true} {
		styles := knownStyleSheet(isDark, true, false)
		seen := make(map[string]semanticStatus, len(roles))
		for _, role := range roles {
			rendered := styles.statusIndicator(role, 0)
			if previous, exists := seen[rendered]; exists {
				t.Fatalf(
					"semantic roles %d and %d share an indicator for isDark=%t: %q",
					previous,
					role,
					isDark,
					rendered,
				)
			}
			seen[rendered] = role
		}
	}
}

func TestLoadingAnimationFramesHaveEqualVisibleWidth(t *testing.T) {
	filledWidth := lipgloss.Width(statusIndicatorFilled)
	openWidth := lipgloss.Width(statusIndicatorOpen)
	if filledWidth != openWidth || filledWidth != 1 {
		t.Fatalf(
			"loading frame widths = %d/%d, want equal one-cell frames",
			filledWidth,
			openWidth,
		)
	}
	styles := knownStyleSheet(true, false, false)
	if first, second := styles.statusIndicator(statusLoading, 0),
		styles.statusIndicator(statusLoading, 1); first == second {
		t.Fatalf("loading animation frames are identical: %q", first)
	}
	for _, status := range []semanticStatus{
		statusIdle,
		statusSuccess,
		statusWarning,
		statusError,
	} {
		if first, second := styles.statusIndicator(status, 0),
			styles.statusIndicator(status, 1); first != second {
			t.Fatalf("stable status %d animates: %q/%q", status, first, second)
		}
	}
}

func TestStyleHierarchyKeepsOneStrongFocusAndNoColorAttributes(t *testing.T) {
	for _, test := range []struct {
		name         string
		colorEnabled bool
	}{
		{name: "color", colorEnabled: true},
		{name: "no color", colorEnabled: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			styles := knownStyleSheet(true, test.colorEnabled, false)
			if !styles.menuSelected.GetBold() ||
				styles.menuItem.GetBold() ||
				styles.menuInactive.GetBold() ||
				!styles.menuInactive.GetUnderline() ||
				!styles.contextFocus.GetBold() ||
				styles.contextFocus.GetUnderline() {
				t.Fatal("focused selection styles do not retain non-color emphasis")
			}
			if styles.headerProduct.GetBold() != test.colorEnabled ||
				styles.headerVersion.GetBold() ||
				styles.contextTitle.GetBold() ||
				styles.tooSmall.GetBold() {
				t.Fatal("non-focused hierarchy bold styling mismatch")
			}
			for name, style := range map[string]lipgloss.Style{
				"header product": styles.headerProduct,
				"header version": styles.headerVersion,
				"menu selected":  styles.menuSelected,
				"menu inactive":  styles.menuInactive,
				"context title":  styles.contextTitle,
				"context focus":  styles.contextFocus,
			} {
				if style.GetReverse() {
					t.Fatalf("%s retains reverse styling", name)
				}
				if _, ok := style.GetBackground().(lipgloss.NoColor); !ok {
					t.Fatalf("%s paints a background block", name)
				}
			}
			if test.colorEnabled &&
				styles.headerProduct.GetForeground() != styles.menuSelected.GetForeground() {
				t.Fatal("header product must use accentStrong")
			}
			if _, terminalText := styles.contextTitle.GetForeground().(lipgloss.NoColor); !terminalText {
				t.Fatal("context title does not use terminal text")
			}
			if test.colorEnabled &&
				styles.headerVersion.GetForeground() != styles.headerLabel.GetForeground() {
				t.Fatal("header version does not use neutralMuted")
			}
			if test.colorEnabled &&
				styles.menuInactive.GetForeground() != styles.menuItem.GetForeground() {
				t.Fatal("unfocused selection retained accent instead of muted neutral")
			}
			selected := styles.line(styles.menuSelected, "Add Account", 20)
			unselected := styles.line(styles.menuItem, "Add Account", 20)
			inactive := styles.line(styles.menuInactive, "Add Account", 20)
			if selected == unselected ||
				inactive == unselected ||
				!strings.Contains(selected, "\x1b[") ||
				strings.Contains(unselected, "\x1b[1m") {
				t.Fatalf(
					"selection hierarchy disappeared: selected=%q unselected=%q",
					selected,
					unselected,
				)
			}
			if test.colorEnabled && selected == inactive {
				t.Fatalf(
					"active and inactive accent strengths are identical: %q",
					selected,
				)
			}
		})
	}
}

func TestRailRendersBoldOnlyForSelectedItemWithoutReverseOrBackground(t *testing.T) {
	for _, test := range []struct {
		name         string
		colorEnabled bool
	}{
		{name: "color", colorEnabled: true},
		{name: "ASCII", colorEnabled: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			current := modelAtSize(96, 28)
			current.selection = 3
			current.styles = knownStyleSheet(true, test.colorEnabled, false)
			lines := renderRail(
				current,
				current.layout.RailWidth,
				current.layout.BodyHeight,
			)
			for index := range mainMenuItems() { //nolint:staticcheck // Only the fixed array length is used; evaluating the pure menu constructor is unnecessary.
				hasBold := testSGRAttribute(lines[index], "1")
				if hasBold != (index == current.selection) {
					t.Fatalf(
						"rail line %d bold=%t, selected=%d: %q",
						index,
						hasBold,
						current.selection,
						lines[index],
					)
				}
				if testSGRAttribute(lines[index], "7") ||
					testSGRAttribute(lines[index], "48") {
					t.Fatalf("rail line paints a reverse/background block: %q", lines[index])
				}
			}

			current.focus = focusContext
			lines = renderRail(
				current,
				current.layout.RailWidth,
				current.layout.BodyHeight,
			)
			for index := range mainMenuItems() { //nolint:staticcheck // Only the fixed array length is used; evaluating the pure menu constructor is unnecessary.
				if testSGRAttribute(lines[index], "1") {
					t.Fatalf(
						"context-focused rail line %d retained bold: %q",
						index,
						lines[index],
					)
				}
			}
			if !testSGRAttribute(lines[current.selection], "4") {
				t.Fatalf(
					"ASCII-safe unfocused selection lost underline: %q",
					lines[current.selection],
				)
			}
		})
	}
}

// knownStyleSheet supplies explicit TrueColor/background knowledge to fixtures
// that test rendering roles rather than capability detection.
func knownStyleSheet(isDark, enabled, plain bool) styleSheet {
	return newStyleSheet(isDark, enabled, plain, colorprofile.TrueColor, true)
}

func TestPalettePinsApprovedTerminalCompatibleValues(t *testing.T) {
	for _, test := range []struct {
		dark bool
		want []string
	}{
		{true, []string{"#84B6FF", "#959EAB", "#77D4A8", "#EDBE62", "#F7857F", "#464E58", "#A8B9D1"}},
		{false, []string{"#265496", "#5C6470", "#1B714C", "#8F5406", "#972622", "#C6CEDB", "#4A596F"}},
	} {
		colors := newPalette(test.dark, true)
		got := []color.Color{colors.accentStrong, colors.neutralMuted,
			colors.success, colors.warning, colors.failure, colors.track, colors.rootDescription}
		for index, want := range test.want {
			if got[index] != lipgloss.Color(want) {
				t.Fatalf("dark=%t role=%d got=%v want=%s", test.dark, index, got[index], want)
			}
		}
	}
}

func informationStyles(styles styleSheet) map[string]lipgloss.Style {
	return map[string]lipgloss.Style{
		"headerProduct": styles.headerProduct, "headerVersion": styles.headerVersion,
		"page": styles.page, "headerLabel": styles.headerLabel,
		"menuItem": styles.menuItem, "menuSelected": styles.menuSelected,
		"menuInactive": styles.menuInactive, "contextTitle": styles.contextTitle,
		"contextFocus": styles.contextFocus, "contextText": styles.contextText,
		"footerKey": styles.footerKey, "footerAction": styles.footerAction,
		"tooSmall": styles.tooSmall, "statusLoading": styles.statusLoading,
		"statusIdle": styles.statusIdle, "statusOK": styles.statusOK,
		"statusWarn": styles.statusWarn, "statusError": styles.statusError,
		"contextSuccess": styles.contextSuccess, "quotaAccountLabel": styles.quotaAccountLabel,
		"rootDescription": styles.rootDescription, "rootCompleted": styles.rootCompleted,
		"quotaHeaderMuted": styles.quotaHeaderMuted, "quotaGaugeAccent": styles.quotaGaugeAccent,
	}
}

func TestPaletteContrastBaseline(t *testing.T) {
	// Numeric contrast palette samples for foreground/background verification.
	// These are not verified theme files or a measurement of the Owner terminal.
	samples := []struct {
		name, background string
		dark             bool
	}{
		{"legacy-product-dark", "#121316", true},
		{"Ghostty-numeric-sample", "#282C34", true},
		{"Terminal-app-dark-numeric-sample", "#000000", true},
		{"VS-Code-dark-numeric-sample", "#1F1F1F", true},
		{"GNOME-dark-numeric-sample", "#171421", true},
		{"Solarized-Dark-numeric-sample", "#002B36", true},
		{"Dracula-numeric-sample", "#282A36", true},
		{"Tokyo-Night-numeric-sample", "#1A1B26", true},
		{"Catppuccin-Mocha-numeric-sample", "#1E1E2E", true},
		{"Gruvbox-Dark-numeric-sample", "#282828", true},
		{"Nord-numeric-sample", "#2E3440", true},
		{"One-Dark-numeric-sample", "#282C34", true},
		{"macOS-Basic-numeric-sample", "#FFFFFF", false},
		{"Solarized-Light-numeric-sample", "#FDF6E3", false},
		{"Catppuccin-Latte-numeric-sample", "#EFF1F5", false},
		{"Gruvbox-Light-numeric-sample", "#FBF1C7", false},
		{"One-Light-numeric-sample", "#FAFAFA", false},
		{"Tokyo-Night-Day-numeric-sample", "#E1E2E7", false},
		{"Light-gray-numeric-sample", "#EEEEEE", false},
		{"GitHub-Light-numeric-sample", "#FFFFFF", false},
	}
	for _, sample := range samples {
		t.Run(sample.name, func(t *testing.T) {
			styles := knownStyleSheet(sample.dark, true, false)
			for role, style := range informationStyles(styles) {
				foreground := style.GetForeground()
				if _, terminalText := foreground.(lipgloss.NoColor); terminalText {
					continue // No ratio is assigned to terminal-owned text.
				}
				background := lipgloss.Color(sample.background)
				ratio := contrastRatio(foreground, background)
				t.Logf("sample=%s role=%s foreground=%v background=%s ratio=%.6f provenance=numeric-sentinel", sample.name, role, foreground, sample.background, ratio)
				if ratio < 4.5 {
					t.Errorf("%s contrast=%.6f, want >=4.5", role, ratio)
				}
				if style.GetFaint() {
					t.Errorf("%s dims information text", role)
				}
			}
			ratio := contrastRatio(styles.toastPill.GetForeground(), styles.toastPill.GetBackground())
			t.Logf("sample=%s role=toastPill foreground=%v background=%v ratio=%.6f provenance=private-pill", sample.name, styles.toastPill.GetForeground(), styles.toastPill.GetBackground(), ratio)
			if ratio < 4.5 {
				t.Errorf("toast contrast=%.6f", ratio)
			}
		})
	}
}

func TestPaletteGatePreservesAttributesAndTerminalText(t *testing.T) {
	for _, profile := range []colorprofile.Profile{colorprofile.Unknown, colorprofile.NoTTY, colorprofile.Ascii, colorprofile.ANSI, colorprofile.ANSI256, colorprofile.TrueColor} {
		for _, known := range []bool{false, true} {
			for _, dark := range []bool{false, true} {
				enabled := profile >= colorprofile.ANSI || profile == colorprofile.Unknown
				plain := profile == colorprofile.NoTTY
				styles := newStyleSheet(dark, enabled, plain, profile, known)
				paletteEnabled := enabled && profile == colorprofile.TrueColor && known
				all := informationStyles(styles)
				all["toastPill"] = styles.toastPill
				all["separator"] = styles.separator
				all["quotaGaugeTrack"] = styles.quotaGaugeTrack
				for name, style := range all {
					if style.GetFaint() {
						t.Fatalf("%s uses Faint", name)
					}
					if !paletteEnabled {
						if _, ok := style.GetForeground().(lipgloss.NoColor); !ok {
							t.Fatalf("%s profile=%s known=%t writes foreground", name, profile, known)
						}
						if _, ok := style.GetBackground().(lipgloss.NoColor); !ok {
							t.Fatalf("%s profile=%s known=%t writes fill", name, profile, known)
						}
					}
				}
				for _, style := range []lipgloss.Style{styles.page, styles.contextText, styles.menuItem, styles.menuInactive} {
					if _, ok := style.GetForeground().(lipgloss.NoColor); !ok {
						t.Fatal("main/menu text overrides terminal foreground")
					}
				}
				if !styles.menuSelected.GetBold() || styles.contextFocus.GetBold() != !plain ||
					styles.contextFocus.GetUnderline() || !styles.menuInactive.GetUnderline() {
					t.Fatal("title/selection focus hierarchy changed")
				}
				for _, style := range []lipgloss.Style{styles.headerProduct, styles.headerVersion, styles.contextTitle} {
					if style.GetUnderline() {
						t.Fatal("header retains underline")
					}
				}
			}
		}
	}
	// NO_COLOR and plain remain authoritative even if given TrueColor + known.
	for _, styles := range []styleSheet{knownStyleSheet(true, false, false), knownStyleSheet(true, true, true)} {
		for name, style := range informationStyles(styles) {
			if _, ok := style.GetForeground().(lipgloss.NoColor); !ok {
				t.Fatalf("%s bypasses disabled styling", name)
			}
		}
		if _, ok := styles.toastPill.GetBackground().(lipgloss.NoColor); !ok {
			t.Fatal("disabled styling has pill fill")
		}
	}
}

func TestCentralSpacingOwnsExactPaddedWidth(t *testing.T) {
	styles := knownStyleSheet(true, true, false)
	spacing := shellSpacing()
	rendered := styles.paddedLine(
		styles.menuItem,
		"界界",
		12,
		spacing.paneLeftPadding,
		spacing.paneRightPadding,
	)
	if lipgloss.Width(rendered) != 12 ||
		!strings.HasPrefix(rendered, " ") ||
		!strings.HasSuffix(rendered, " ") {
		t.Fatalf("padded line does not own exact geometry: %q", rendered)
	}
}

func contrastRatio(first, second color.Color) float64 {
	firstLuminance := relativeLuminance(first)
	secondLuminance := relativeLuminance(second)
	lighter := math.Max(firstLuminance, secondLuminance)
	darker := math.Min(firstLuminance, secondLuminance)
	return (lighter + 0.05) / (darker + 0.05)
}

func relativeLuminance(value color.Color) float64 {
	red, green, blue, _ := value.RGBA()
	return 0.2126*linearSRGB(red) +
		0.7152*linearSRGB(green) +
		0.0722*linearSRGB(blue)
}

func linearSRGB(value uint32) float64 {
	channel := float64(value) / 65535
	if channel <= 0.04045 {
		return channel / 12.92
	}
	return math.Pow((channel+0.055)/1.055, 2.4)
}

func testSGRAttribute(value, wanted string) bool {
	for index := 0; index+2 < len(value); index++ {
		if value[index] != 0x1b || value[index+1] != '[' {
			continue
		}
		cursor := index + 2
		for ; cursor < len(value); cursor++ {
			final := value[cursor]
			if final >= 0x40 && final <= 0x7e {
				if final != 'm' {
					break
				}
				for _, parameter := range strings.Split(
					value[index+2:cursor],
					";",
				) {
					if parameter == wanted {
						return true
					}
				}
				break
			}
		}
		index = cursor
	}
	return false
}

func TestContextSuccessStyleInDarkLightAndNoColor(t *testing.T) {
	const text = "url copied"
	darkPalette := newPalette(true, true)
	lightPalette := newPalette(false, true)

	dark := knownStyleSheet(true, true, false)
	light := knownStyleSheet(false, true, false)
	noColor := knownStyleSheet(true, false, true)

	if !dark.contextSuccess.GetBold() {
		t.Fatal("dark contextSuccess must be bold")
	}
	if dark.contextSuccess.GetForeground() != darkPalette.success {
		t.Fatalf("dark contextSuccess foreground = %v, want %v", dark.contextSuccess.GetForeground(), darkPalette.success)
	}

	if !light.contextSuccess.GetBold() {
		t.Fatal("light contextSuccess must be bold")
	}
	if light.contextSuccess.GetForeground() != lightPalette.success {
		t.Fatalf("light contextSuccess foreground = %v, want %v", light.contextSuccess.GetForeground(), lightPalette.success)
	}

	if noColor.contextSuccess.GetBold() {
		t.Fatal("no-color contextSuccess must not be bold")
	}

	darkRendered := dark.line(dark.contextSuccess, text, 40)
	lightRendered := light.line(light.contextSuccess, text, 40)
	noColorRendered := noColor.line(noColor.contextSuccess, text, 40)

	if !strings.Contains(darkRendered, text) || !strings.Contains(darkRendered, "\x1b[") {
		t.Fatalf("dark contextSuccess must contain text and ANSI styling: %q", darkRendered)
	}
	if !strings.Contains(lightRendered, text) || !strings.Contains(lightRendered, "\x1b[") {
		t.Fatalf("light contextSuccess must contain text and ANSI styling: %q", lightRendered)
	}
	if darkRendered == lightRendered {
		t.Fatal("dark and light contextSuccess styles must use different palette colors")
	}
	if !strings.Contains(noColorRendered, text) {
		t.Fatalf("no-color contextSuccess must contain text: %q", noColorRendered)
	}
	if strings.Contains(noColorRendered, "\x1b") {
		t.Fatalf("no-color contextSuccess must not contain ANSI escape codes: %q", noColorRendered)
	}
}

func TestToastPillStyleInDarkLightAndNoColor(t *testing.T) {
	const text = " url copied "
	darkPalette := newPalette(true, true)
	lightPalette := newPalette(false, true)

	dark := knownStyleSheet(true, true, false)
	light := knownStyleSheet(false, true, false)
	noColor := knownStyleSheet(true, false, true)
	colorDisabled := knownStyleSheet(false, false, false)

	if !dark.colorEnabled {
		t.Fatal("dark styleSheet must have colorEnabled == true")
	}
	if !dark.toastPill.GetBold() {
		t.Fatal("dark toastPill must be bold")
	}
	if dark.toastPill.GetForeground() != lipgloss.Color(darkToastInk) {
		t.Fatalf("dark toastPill foreground = %v, want %v", dark.toastPill.GetForeground(), lipgloss.Color(darkToastInk))
	}
	if dark.toastPill.GetBackground() != darkPalette.success {
		t.Fatalf("dark toastPill background = %v, want %v", dark.toastPill.GetBackground(), darkPalette.success)
	}

	if !light.colorEnabled {
		t.Fatal("light styleSheet must have colorEnabled == true")
	}
	if !light.toastPill.GetBold() {
		t.Fatal("light toastPill must be bold")
	}
	if light.toastPill.GetForeground() != lipgloss.Color(lightToastInk) {
		t.Fatalf("light toastPill foreground = %v, want %v", light.toastPill.GetForeground(), lipgloss.Color(lightToastInk))
	}
	if light.toastPill.GetBackground() != lightPalette.success {
		t.Fatalf("light toastPill background = %v, want %v", light.toastPill.GetBackground(), lightPalette.success)
	}

	if noColor.colorEnabled {
		t.Fatal("noColor styleSheet must have colorEnabled == false")
	}
	if noColor.toastPill.GetBold() {
		t.Fatal("no-color toastPill must not be bold")
	}
	if colorDisabled.colorEnabled {
		t.Fatal("colorDisabled styleSheet must have colorEnabled == false")
	}
	if colorDisabled.toastPill.GetBold() {
		t.Fatal("colorDisabled toastPill must not be bold")
	}

	darkSegment := dark.segment(dark.toastPill, text)
	lightSegment := light.segment(light.toastPill, text)
	noColorSegment := noColor.segment(noColor.toastPill, text)

	if !strings.Contains(darkSegment, text) || !strings.Contains(darkSegment, "\x1b[") {
		t.Fatalf("dark toastPill must contain text and ANSI styling: %q", darkSegment)
	}
	if !strings.Contains(lightSegment, text) || !strings.Contains(lightSegment, "\x1b[") {
		t.Fatalf("light toastPill must contain text and ANSI styling: %q", lightSegment)
	}
	if darkSegment == lightSegment {
		t.Fatal("dark and light toastPill styles must use different palette colors")
	}
	if strings.Contains(noColorSegment, "\x1b") {
		t.Fatalf("no-color toastPill segment must not contain ANSI escape codes: %q", noColorSegment)
	}
}

func TestLowProfileLightInformationUsesTerminalForeground(t *testing.T) {
	for _, test := range []struct {
		name    string
		profile colorprofile.Profile
		kind    semanticStatus
		want    string
	}{
		{"ANSI light muted (old low contrast)", colorprofile.ANSI, statusIdle, "[IDLE] Idle"},
		{"ANSI256 light success (old low contrast)", colorprofile.ANSI256, statusSuccess, "[OK] Ready"},
		{"ANSI256 light failure (old low contrast)", colorprofile.ANSI256, statusError, "[ERROR] Failed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			styles := newStyleSheet(false, true, false, test.profile, true)
			_, text, _ := strings.Cut(test.want, "] ")
			rendered := styles.status(test.kind, text)
			if rendered != test.want {
				t.Fatalf("fallback writes colour/changes status: %q", rendered)
			}
			if version := styles.headerVersion.Render("v1.0.0"); version != "v1.0.0" {
				t.Fatalf("muted version overrides terminal text: %q", version)
			}
			title := styles.contextFocus.Render("Context")
			if !testSGRAttribute(title, "1") || testSGRAttribute(title, "4") {
				t.Fatalf("title focus hierarchy: %q", title)
			}
		})
	}
}

func (styles styleSheet) status(kind semanticStatus, text string) string {
	switch kind {
	case statusIdle:
		return styles.statusIdle.Render("[IDLE] " + text)
	case statusSuccess:
		return styles.statusOK.Render("[OK] " + text)
	case statusWarning:
		return styles.statusWarn.Render("[WARN] " + text)
	case statusError:
		return styles.statusError.Render("[ERROR] " + text)
	default:
		return styles.statusLoading.Render("[LOADING] " + text)
	}
}
