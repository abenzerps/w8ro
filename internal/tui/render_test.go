package tui

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"charm.land/lipgloss/v2"
)

func TestRenderResponsiveSizeMatrix(t *testing.T) {
	sizes := []struct {
		width  int
		height int
		mode   layoutMode
	}{
		{width: 120, height: 36, mode: layoutWide},
		{width: 96, height: 28, mode: layoutWide},
		{width: 72, height: 20, mode: layoutNarrow},
		{width: 54, height: 14, mode: layoutNarrow},
		{width: 40, height: 12, mode: layoutTooSmall},
	}

	for _, size := range sizes {
		t.Run(renderSizeName(size.width, size.height), func(t *testing.T) {
			current := modelAtSize(size.width, size.height)
			if current.layout.Mode != size.mode {
				t.Fatalf("mode = %v, want %v", current.layout.Mode, size.mode)
			}
			rendered := renderShell(current)
			assertShellFrame(t, rendered, size.width, size.height)
			if size.mode == layoutTooSmall {
				if !strings.Contains(rendered, tooSmallText) {
					t.Fatalf("too-small message missing: %q", rendered)
				}
			} else if strings.Contains(rendered, tooSmallText) {
				t.Fatalf("supported size rendered too-small message: %q", rendered)
			}
			if size.mode != layoutTooSmall {
				help := updateModel(t, current, keyText("?"))
				assertShellFrame(t, renderShell(help), size.width, size.height)
			}
		})
	}
}

func TestRenderInteractionStatesRemainBoundedAcrossSupportedSizes(t *testing.T) {
	sizes := [][2]int{
		{120, 36},
		{96, 28},
		{72, 20},
		{54, 14},
	}

	for _, size := range sizes {
		t.Run(renderSizeName(size[0], size[1]), func(t *testing.T) {
			for selection := range len(mainMenuItems()) { //nolint:staticcheck // Only the fixed array length is used; evaluating the pure menu constructor is unnecessary.
				selected := modelAtSize(size[0], size[1])
				selected.selection = selection
				assertShellFrame(t, renderShell(selected), size[0], size[1])
			}

			selected := modelAtSize(size[0], size[1])
			selected.selection = 3
			contextFocused := selected
			contextFocused.focus = focusContext
			contextFocused.helpVisible = true
			contextFocused.contextOffset = 5
			longContext := contextPresentation{
				title: helpTitle,
				lines: numberedContextLines(contextFocused.contextHeight() + 12),
			}
			rendered := renderShellWithContext(contextFocused, longContext)
			assertShellFrame(t, rendered, size[0], size[1])
			if !strings.Contains(stripRenderStyles(rendered), "[↑↓ ") {
				t.Fatalf("scrolled continuation indicators missing: %q", rendered)
			}
		})
	}
}

func TestRenderLoadedAndLongHeaderFactsRemainBoundedAcrossSizeMatrix(t *testing.T) {
	sizes := [][2]int{
		{120, 36},
		{96, 28},
		{72, 20},
		{54, 14},
		{40, 12},
	}
	for _, size := range sizes {
		t.Run(renderSizeName(size[0], size[1]), func(t *testing.T) {
			current := modelAtSize(size[0], size[1])
			current.header.Version = "v-" + strings.Repeat("long-version-", 20)
			current.service = serviceFact{
				state:  factReady,
				status: ServiceStatusInstalledNotRunning,
			}
			current.availability = availabilityFact{
				state: factReady,
				count: int(^uint(0) >> 1),
			}
			current.recalculateLayout(size[0], size[1])
			rendered := renderShell(current)
			assertShellFrame(t, rendered, size[0], size[1])
			lines := strings.Split(rendered, "\n")
			if len(lines) > 3 {
				if lipgloss.Width(lines[2]) != size[0] ||
					lipgloss.Width(lines[3]) != size[0] {
					t.Fatalf("header facts do not own exact width: %q", rendered)
				}
				serviceValue := strings.Index(lines[2], "●")
				routingValue := strings.Index(lines[3], "Automatic")
				if serviceValue < 0 || routingValue < 0 ||
					serviceValue != routingValue {
					t.Fatalf("header facts are not aligned: %q / %q", lines[2], lines[3])
				}
			}
		})
	}
}

func TestRenderMinimumSupportedSizeContainsCompleteMenu(t *testing.T) {
	const width, height = 54, 14
	current := modelAtSize(width, height)
	rendered := renderShell(current)
	assertRenderBounds(t, rendered, width, height)
	lines := strings.Split(rendered, "\n")
	body := strings.Join(
		lines[current.layout.HeaderHeight:current.layout.HeaderHeight+current.layout.BodyHeight],
		"\n",
	)
	for _, item := range mainMenuItems() {
		if strings.Count(body, item) != 1 {
			t.Fatalf("54x14 menu item %q is missing or duplicated: %q", item, rendered)
		}
	}
	if strings.Contains(body, "> Add Account") ||
		strings.Contains(body, "• Add Account") {
		t.Fatalf("menu retained a leading selection marker: %q", rendered)
	}
	if len(lines) != height {
		t.Fatalf("54x14 line count = %d, want %d", len(lines), height)
	}
}

func TestRenderWideRootOwnsDescriptionWithoutDuplicateTitleAndExactGeometry(t *testing.T) {
	const width, height = 96, 28
	current := modelAtSize(width, height)
	geometry := current.layout
	rendered := renderShell(current)
	assertRenderBounds(t, rendered, width, height)
	body := strings.Join(
		strings.Split(rendered, "\n")[geometry.HeaderHeight:geometry.HeaderHeight+geometry.BodyHeight],
		"\n",
	)
	if geometry.RailWidth+geometry.SeparatorWidth+geometry.ContextWidth != width {
		t.Fatalf("pane width sum does not equal terminal width: %#v", geometry)
	}
	if strings.Count(body, "Add Account") != 1 || strings.Count(body, "Connect an account.") != 1 {
		t.Fatalf("root description or title count is incorrect: %q", rendered)
	}
	items := mainMenuItems()
	for _, item := range items[1:] {
		if strings.Count(body, item) != 1 {
			t.Fatalf("unselected item %q leaked outside rail: %q", item, rendered)
		}
	}
}

func TestRenderContinuationIndicatorsUseReservedContextSpace(t *testing.T) {
	current := modelAtSize(54, 14)
	current.helpVisible = true
	current.focus = focusContext
	presentation := contextPresentation{
		title: helpTitle,
		lines: numberedContextLines(20),
	}
	tests := []struct {
		name       string
		offset     int
		want       string
		notWanted  string
		secondMiss string
	}{
		{name: "top", offset: 0, want: "[↓ 1/20]", notWanted: "[↑", secondMiss: "[↑↓"},
		{name: "middle", offset: 3, want: "[↑↓ 4/20]"},
		{name: "bottom", offset: 100, want: "[↑ 13/20]", notWanted: "[↓", secondMiss: "[↑↓"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			current.contextOffset = test.offset
			rendered := strings.Join(
				renderContextPane(
					current,
					presentation,
					current.layout.Width,
					current.layout.BodyHeight,
				),
				"\n",
			)
			assertRenderBounds(
				t,
				rendered,
				current.layout.Width,
				current.layout.BodyHeight,
			)
			visible := stripRenderStyles(rendered)
			if !strings.Contains(visible, test.want) {
				t.Fatalf("indicator %q missing: %q", test.want, rendered)
			}
			if test.notWanted != "" && strings.Contains(visible, test.notWanted) {
				t.Fatalf("unexpected indicator %q: %q", test.notWanted, rendered)
			}
			if test.secondMiss != "" && strings.Contains(visible, test.secondMiss) {
				t.Fatalf("unexpected indicator %q: %q", test.secondMiss, rendered)
			}
		})
	}
}

func TestContextTitleDropsPositionAndDirectionsWithoutPartialIndicators(t *testing.T) {
	viewport := calculateViewport(numberedContextLines(20), 8, 3)
	tests := []struct {
		name  string
		width int
		want  string
	}{
		{name: "position fits", width: 10, want: "[↑↓ 4/20] " + helpTitle},
		{name: "directions only fit", width: 9, want: "[↑↓] " + helpTitle},
		{name: "no indicator fits", width: 4, want: helpTitle},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := contextTitle(helpTitle, viewport, test.width)
			if got != test.want {
				t.Fatalf("context title = %q, want %q", got, test.want)
			}
			if strings.Contains(got, "[↑↓ 4/2") &&
				!strings.Contains(got, "[↑↓ 4/20]") {
				t.Fatalf("context title contains a partial position: %q", got)
			}
		})
	}

	fitting := calculateViewport(numberedContextLines(2), 8, 3)
	if got := contextTitle(helpTitle, fitting, 54); got != helpTitle {
		t.Fatalf("non-scrollable title retained an indicator: %q", got)
	}
}

func TestRenderFocusUsesMarkerlessColorIndependentStyles(t *testing.T) {
	current := modelAtSize(96, 28)
	current.styles = knownStyleSheet(true, false, false)
	railFocused := renderRail(
		current,
		current.layout.RailWidth,
		current.layout.BodyHeight,
	)
	if !strings.Contains(railFocused[0], "\x1b[") {
		t.Fatalf("focused selection has no non-color styling: %q", railFocused[0])
	}

	current.focus = focusContext
	current.helpVisible = true
	inactiveRail := renderRail(
		current,
		current.layout.RailWidth,
		current.layout.BodyHeight,
	)
	contextFocused := renderContextPane(
		current,
		contextPresentation{title: "Add Account", lines: []string{"detail"}},
		current.layout.ContextWidth,
		current.layout.BodyHeight,
	)
	if !strings.Contains(inactiveRail[0], "\x1b[") ||
		!strings.Contains(contextFocused[0], "\x1b[") ||
		current.styles.contextFocus.GetUnderline() {
		t.Fatalf(
			"focus styles are not distinct without color: rail=%q inactive=%q context=%q",
			railFocused[0],
			inactiveRail[0],
			contextFocused[0],
		)
	}
	for _, line := range append(railFocused, contextFocused...) {
		line = stripRenderStyles(line)
		if strings.Contains(line, "> ") || strings.Contains(line, "• ") {
			t.Fatalf("focus rendering retained marker characters: %q", line)
		}
	}
}

func TestRenderUsesBoldOnlyForCurrentFocusOwner(t *testing.T) {
	current := modelAtSize(96, 28)
	current.helpVisible = true
	current.styles = knownStyleSheet(true, false, false)
	for _, focus := range []paneFocus{focusRail, focusContext} {
		current.focus = focus
		lines := strings.Split(renderShell(current), "\n")
		boldLines := 0
		for _, line := range lines {
			if testSGRAttribute(line, "1") {
				boldLines++
			}
		}
		if boldLines != 1 {
			t.Fatalf("focus %d rendered %d bold lines, want 1: %q", focus, boldLines, lines)
		}
	}

	tooSmall := modelAtSize(40, 12)
	tooSmall.styles = knownStyleSheet(true, false, false)
	for _, line := range strings.Split(renderShell(tooSmall), "\n") {
		if testSGRAttribute(line, "1") {
			t.Fatalf("too-small view retained bold styling: %q", line)
		}
	}
}

func TestRenderNoTTYFallbackNamesSelectionAndFocusedPane(t *testing.T) {
	current := modelAtSize(96, 28)
	current.styles = knownStyleSheet(true, false, true)
	current.selection = 1
	rail := renderRail(
		current,
		current.layout.RailWidth,
		current.layout.BodyHeight,
	)
	if !strings.Contains(
		stripRenderStyles(rail[1]),
		"Manage Accounts"+plainSelectedSuffix,
	) {
		t.Fatalf("NoTTY selected item fallback is missing or clipped: %q", rail[1])
	}

	current.focus = focusContext
	current.helpVisible = true
	context := renderContextPane(
		current,
		contextPresentation{title: "Manage Accounts"},
		current.layout.ContextWidth,
		current.layout.BodyHeight,
	)
	if !strings.Contains(
		stripRenderStyles(context[0]),
		"Manage Accounts"+plainFocusedSuffix,
	) {
		t.Fatalf("NoTTY focused pane fallback is missing: %q", context[0])
	}
}

func TestRenderFooterContainsOnlyCurrentKeyHints(t *testing.T) {
	for _, width := range []int{96, 54} {
		current := modelAtSize(width, 28)
		footer := stripRenderStyles(renderFooter(current.keyHints(false), width, current.styles))
		want := "Enter Open" + strings.Repeat(" ", width-len("Enter Open")-len("? Help  q Quit")) + "? Help  q Quit"
		if footer != want {
			t.Fatalf("root footer at %d = %q, want %q", width, footer, want)
		}
		current = updateModel(t, current, keyText("?"))
		footer = stripRenderStyles(renderFooter(current.keyHints(true), width, current.styles))
		if footer != strings.Repeat(" ", width-len("Esc Close"))+"Esc Close" {
			t.Fatalf("help footer = %q", footer)
		}
	}
}

func TestRenderFooterSeparatesKeyAndActionTonesWithinVisibleWidth(t *testing.T) {
	current := modelAtSize(54, 14)
	styles := knownStyleSheet(true, true, false)
	if !styles.footerKey.GetBold() || styles.footerAction.GetBold() ||
		styles.footerKey.GetForeground() == styles.footerAction.GetForeground() {
		t.Fatal("footer lost bold keys or distinct label tone")
	}
	hints := current.keyHints(false)
	rendered := renderFooter(hints, 30, styles)
	if lipgloss.Width(rendered) != 30 ||
		!strings.Contains(rendered, styles.segment(styles.footerKey, "Enter")) ||
		!strings.Contains(rendered, styles.segment(styles.footerAction, "Open")) {
		t.Fatalf("styled footer lost width or independent spans: %q", rendered)
	}
	for _, profile := range []styleSheet{knownStyleSheet(true, false, false), knownStyleSheet(true, false, true)} {
		plain := renderFooter(hints, 30, profile)
		if strings.Contains(plain, "\x1b") || plain != stripRenderStyles(rendered) {
			t.Fatalf("plain footer changed visible text: %q", plain)
		}
	}
}

func TestRenderFooterDropsSecondaryActionsBeforeHelpAndPrimary(t *testing.T) {
	current := modelAtSize(96, 28)
	current.screen = screenAPIKeys
	current.apiKeys = apiKeysFact{state: apiKeysReady, rows: []APIKeyRow{{KeyID: "sentinel"}}}
	hints := current.keyHints(false)
	for _, test := range []struct {
		width int
		want  string
	}{
		{53, "c Create  d Delete  r Reload         ? Help  Esc Back"},
		{43, "c Create  d Delete  r Reload         ? Help"},
		{28, "c Create  d Delete    ? Help"},
		{16, "c Create  ? Help"},
		{15, "         ? Help"},
		{6, "? Help"},
		{5, ""},
	} {
		footer := stripRenderStyles(renderFooter(hints, test.width, current.styles))
		if footer != test.want {
			t.Fatalf("width %d footer=%q, want %q", test.width, footer, test.want)
		}
	}
}

func TestContextualHelpMatchesCurrentKeyHints(t *testing.T) {
	current := modelAtSize(54, 14)
	current.helpVisible = true
	current.focus = focusContext
	current = current.normalized()
	viewport := current.contextViewport()
	if !viewport.Scrollable {
		t.Fatal("minimum-width contextual help is not scrollable")
	}
	hints := current.keyHints(viewport.Scrollable)
	content := strings.Join(current.contextPresentation().lines, "\n")
	for _, line := range renderHelpLines(current.focus, hints)[2:] {
		if !strings.Contains(content, line) {
			t.Fatalf("help omitted current key description %q: %q", line, content)
		}
	}
	if !strings.Contains(content, "Enter  Open Add Account") ||
		strings.Contains(content, "j  ") ||
		strings.Contains(content, "k  ") {
		t.Fatalf("help promised unimplemented keys: %q", content)
	}
}

func modelAtSize(width, height int) model {
	current := newModel(testHeaderDependencies())
	current.recalculateLayout(width, height)
	current.styles = knownStyleSheet(true, false, false)
	return current.normalized()
}

func numberedContextLines(count int) []string {
	lines := make([]string, count)
	for index := range lines {
		lines[index] = fmt.Sprintf("Context line %02d", index)
	}
	return lines
}

func assertShellFrame(t *testing.T, rendered string, width, height int) {
	t.Helper()
	assertRenderBounds(t, rendered, width, height)
	lines := strings.Split(rendered, "\n")
	footer := stripRenderStyles(lines[len(lines)-1])
	if !strings.Contains(lines[0], productName) ||
		!strings.Contains(lines[1], "API") ||
		(!strings.Contains(footer, quitFooterText) &&
			!strings.Contains(footer, "Esc Back") &&
			!strings.Contains(footer, "Esc Close") &&
			!strings.Contains(footer, "Esc Cancel")) {
		t.Fatalf("header or footer is missing at %dx%d: %q", width, height, rendered)
	}
}

func assertRenderBounds(t *testing.T, rendered string, width, height int) {
	t.Helper()
	if height == 0 {
		if rendered != "" {
			t.Fatalf("zero-height render = %q", rendered)
		}
		return
	}
	lines := strings.Split(rendered, "\n")
	if len(lines) > height {
		t.Fatalf("render height = %d, terminal height = %d", len(lines), height)
	}
	for index, line := range lines {
		if lineWidth := lipgloss.Width(line); lineWidth > width {
			t.Fatalf("line %d width = %d, terminal width = %d: %q", index, lineWidth, width, line)
		}
	}
}

func renderSizeName(width, height int) string {
	return fmt.Sprintf("%dx%d", width, height)
}

func stripRenderStyles(value string) string {
	var visible strings.Builder
	for index := 0; index < len(value); {
		if value[index] != 0x1b ||
			index+1 >= len(value) ||
			value[index+1] != '[' {
			visible.WriteByte(value[index])
			index++
			continue
		}
		index += 2
		for index < len(value) {
			final := value[index]
			index++
			if final >= 0x40 && final <= 0x7e {
				break
			}
		}
	}
	return visible.String()
}

func TestRenderHeaderIdentityWidthsAndTruncation(t *testing.T) {
	const (
		product = "w8ro.com"
		version = "v1.0.0"
	)
	widths := []int{0, 1, 4, 8, 9, 10, 12, 16, 20, 40}

	for _, mode := range []struct {
		name              string
		isDark            bool
		colorEnabled      bool
		plainTextFallback bool
	}{
		{name: "dark", isDark: true, colorEnabled: true, plainTextFallback: false},
		{name: "light", isDark: false, colorEnabled: true, plainTextFallback: false},
		{name: "no_color", isDark: true, colorEnabled: false, plainTextFallback: false},
		{name: "plain_text", isDark: true, colorEnabled: true, plainTextFallback: true},
	} {
		t.Run(mode.name, func(t *testing.T) {
			styles := knownStyleSheet(mode.isDark, mode.colorEnabled, mode.plainTextFallback)
			for _, width := range widths {
				got := renderHeaderIdentity(styles, product, version, width)
				if width == 0 {
					if got != "" {
						t.Fatalf("width 0 produced non-empty output: %q", got)
					}
					continue
				}
				plain := product + " " + version
				wantPreview := truncateModelText(plain, width)
				wantPlain := wantPreview + strings.Repeat(" ", max(width-lipgloss.Width(wantPreview), 0))
				stripped := stripRenderStyles(got)
				if stripped != wantPlain {
					t.Fatalf("at width %d (%s), stripped = %q, want %q", width, mode.name, stripped, wantPlain)
				}
				if visualWidth := lipgloss.Width(stripped); visualWidth != width {
					t.Fatalf("at width %d (%s), visual width = %d, want %d", width, mode.name, visualWidth, width)
				}
				if mode.plainTextFallback || !mode.colorEnabled {
					if strings.Contains(got, "\x1b") {
						t.Fatalf("uncolored mode produced ANSI: %q", got)
					}
				} else if width >= 16 {
					if !strings.Contains(got, "\x1b") {
						t.Fatalf("colored mode missing ANSI: %q", got)
					}
				}
			}
		})
	}
}

func TestRenderHeaderAPIEndpointWidthsAndTruncation(t *testing.T) {
	widths := []int{0, 1, 3, 4, 5, 27, 28, 29, 50}
	const apiLabel = "API"
	const apiURL = "http://127.0.0.1:8765/v1"

	for _, mode := range []struct {
		name              string
		isDark            bool
		colorEnabled      bool
		plainTextFallback bool
	}{
		{name: "dark", isDark: true, colorEnabled: true, plainTextFallback: false},
		{name: "light", isDark: false, colorEnabled: true, plainTextFallback: false},
		{name: "no_color", isDark: true, colorEnabled: false, plainTextFallback: false},
		{name: "plain_text", isDark: true, colorEnabled: true, plainTextFallback: true},
	} {
		t.Run(mode.name, func(t *testing.T) {
			styles := knownStyleSheet(mode.isDark, mode.colorEnabled, mode.plainTextFallback)
			for _, width := range widths {
				got := renderHeaderAPIEndpoint(styles, apiLabel, apiURL, width)
				if width == 0 {
					if got != "" {
						t.Fatalf("width 0 produced non-empty output: %q", got)
					}
					continue
				}
				if !utf8.ValidString(got) {
					t.Fatalf("at width %d (%s), render output is not valid UTF-8: %q", width, mode.name, got)
				}
				wantPreview := truncateModelText(apiLabel+" "+apiURL, width)
				wantPlain := wantPreview + strings.Repeat(" ", max(width-lipgloss.Width(wantPreview), 0))
				stripped := stripRenderStyles(got)
				if !utf8.ValidString(stripped) {
					t.Fatalf("at width %d (%s), stripped output is not valid UTF-8: %q", width, mode.name, stripped)
				}
				if stripped != wantPlain {
					t.Fatalf("at width %d (%s), stripped = %q, want %q", width, mode.name, stripped, wantPlain)
				}
				if visualWidth := lipgloss.Width(stripped); visualWidth != width {
					t.Fatalf("at width %d (%s), visual width = %d, want %d", width, mode.name, visualWidth, width)
				}
				if mode.plainTextFallback || !mode.colorEnabled {
					if strings.Contains(got, "\x1b") {
						t.Fatalf("uncolored mode produced ANSI: %q", got)
					}
					if got != wantPlain {
						t.Fatalf("at width %d (%s), uncolored got = %q, want %q", width, mode.name, got, wantPlain)
					}
				} else {
					var wantStyled string
					labelWidth := lipgloss.Width(apiLabel)
					labelBytes := len(apiLabel)
					padding := strings.Repeat(" ", max(width-lipgloss.Width(wantPreview), 0))
					if lipgloss.Width(wantPreview) <= labelWidth {
						wantStyled = styles.segment(styles.headerLabel, wantPreview) + padding
					} else {
						labelSegment := styles.segment(styles.headerLabel, apiLabel)
						rest := wantPreview[labelBytes:]
						if strings.HasPrefix(rest, " ") {
							wantStyled = labelSegment + " " + styles.segment(styles.page, rest[1:]) + padding
						} else {
							wantStyled = labelSegment + styles.segment(styles.page, rest) + padding
						}
					}
					if got != wantStyled {
						t.Fatalf("at width %d (%s), colored got = %q, want exact %q", width, mode.name, got, wantStyled)
					}
					if width >= 1 && !strings.Contains(got, "\x1b") {
						t.Fatalf("colored mode missing ANSI at width %d: %q", width, got)
					}
				}
			}
		})
	}
}

func TestRenderHeaderIdentityHierarchicalStylesAndContracts(t *testing.T) {
	const (
		product = "w8ro.com"
		version = "v1.2.3"
	)

	t.Run("colored mode applies distinct product and version styles", func(t *testing.T) {
		styles := knownStyleSheet(true, true, false)
		rendered := renderHeaderIdentity(styles, product, version, 40)

		wantProductSegment := styles.segment(styles.headerProduct, product)
		if !strings.Contains(rendered, wantProductSegment) {
			t.Fatalf("rendered identity missing styled product segment: got %q, want containing %q", rendered, wantProductSegment)
		}

		wantVersionSegment := styles.segment(styles.headerVersion, version)
		if !strings.Contains(rendered, wantVersionSegment) {
			t.Fatalf("rendered identity missing styled version segment: got %q, want containing %q", rendered, wantVersionSegment)
		}

		if !styles.headerProduct.GetBold() {
			t.Fatal("headerProduct style must be bold in colored mode")
		}
		if styles.headerVersion.GetBold() {
			t.Fatal("headerVersion style must not be bold")
		}
		if styles.headerProduct.GetForeground() == styles.headerVersion.GetForeground() {
			t.Fatal("headerProduct and headerVersion must have distinct foreground colors")
		}
	})

	t.Run("uncolored and plain text modes produce no ANSI or bold", func(t *testing.T) {
		for _, mode := range []struct {
			name              string
			colorEnabled      bool
			plainTextFallback bool
		}{
			{name: "no_color", colorEnabled: false, plainTextFallback: false},
			{name: "plain_text", colorEnabled: true, plainTextFallback: true},
		} {
			styles := knownStyleSheet(true, mode.colorEnabled, mode.plainTextFallback)
			if styles.headerProduct.GetBold() {
				t.Fatalf("%s headerProduct retained bold", mode.name)
			}
			if styles.headerVersion.GetBold() {
				t.Fatalf("%s headerVersion retained bold", mode.name)
			}
			rendered := renderHeaderIdentity(styles, product, version, 40)
			if strings.Contains(rendered, "\x1b") {
				t.Fatalf("%s rendered identity contains ANSI escape sequence: %q", mode.name, rendered)
			}
			wantPlain := product + " " + version + strings.Repeat(" ", 40-len(product)-1-len(version))
			if rendered != wantPlain {
				t.Fatalf("%s rendered identity = %q, want %q", mode.name, rendered, wantPlain)
			}
		}
	})
}

func TestRenderContextPaneSelectionStyleWithStatusIndicator(t *testing.T) {
	const (
		line0Text = "First account · google-gemini · personal · Enabled"
		line1Text = "Second account · google-gemini · personal · Disabled"
	)

	modes := []struct {
		name              string
		isDark            bool
		colorEnabled      bool
		plainTextFallback bool
	}{
		{name: "dark_color", isDark: true, colorEnabled: true, plainTextFallback: false},
		{name: "light_color", isDark: false, colorEnabled: true, plainTextFallback: false},
		{name: "no_color", isDark: true, colorEnabled: false, plainTextFallback: false},
		{name: "plain_text", isDark: true, colorEnabled: true, plainTextFallback: true},
	}

	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			current := modelAtSize(96, 28)
			current.styles = knownStyleSheet(mode.isDark, mode.colorEnabled, mode.plainTextFallback)

			selected := 0
			presentation := contextPresentation{
				title:        "Manage Accounts",
				lines:        []string{line0Text, line1Text},
				selectedLine: &selected,
				lineStatuses: map[int]semanticStatus{
					0: statusSuccess,
					1: statusWarning,
				},
			}

			lines := renderContextPane(
				current,
				presentation,
				current.layout.ContextWidth,
				current.layout.BodyHeight,
			)

			if len(lines) < contextTitleHeight+2 {
				t.Fatalf("renderContextPane returned %d lines, want at least %d", len(lines), contextTitleHeight+2)
			}

			selectedRendered := lines[contextTitleHeight]
			unselectedRendered := lines[contextTitleHeight+1]

			for i, line := range []string{selectedRendered, unselectedRendered} {
				if w := lipgloss.Width(line); w != current.layout.ContextWidth {
					t.Fatalf("line %d width = %d, want %d: %q", i, w, current.layout.ContextWidth, line)
				}
			}

			if mode.plainTextFallback {
				if !strings.Contains(selectedRendered, line0Text+plainSelectedSuffix) {
					t.Fatalf("plain_text mode selected line missing suffix: %q", selectedRendered)
				}
				if strings.Contains(unselectedRendered, plainSelectedSuffix) {
					t.Fatalf("plain_text mode unselected line has selected suffix: %q", unselectedRendered)
				}
				return
			}

			if mode.colorEnabled {
				wantSelectedSegment := current.styles.segment(current.styles.menuSelected, line0Text)
				if !strings.Contains(selectedRendered, wantSelectedSegment) {
					t.Fatalf("colored mode selected line missing menuSelected segment: got %q, want containing %q", selectedRendered, wantSelectedSegment)
				}

				wantUnselectedSegment := current.styles.segment(current.styles.contextText, line1Text)
				if !strings.Contains(unselectedRendered, wantUnselectedSegment) {
					t.Fatalf("colored mode unselected line missing contextText segment: got %q, want containing %q", unselectedRendered, wantUnselectedSegment)
				}

				unexpectedSelectedSegment := current.styles.segment(current.styles.menuSelected, line1Text)
				if strings.Contains(unselectedRendered, unexpectedSelectedSegment) {
					t.Fatalf("colored mode unselected line carried menuSelected segment: %q", unselectedRendered)
				}
			}

			// In both color and no_color modes (terminal formatting enabled), bold attribute must be present on selected and absent on unselected
			selectedAfterIndicator := selectedRendered
			if ind := current.styles.statusIndicator(statusSuccess, 0); strings.Contains(selectedRendered, ind) {
				idx := strings.Index(selectedRendered, ind) + len(ind)
				selectedAfterIndicator = selectedRendered[idx:]
			}
			if !testSGRAttribute(selectedAfterIndicator, "1") {
				t.Fatalf("%s selected text segment missing bold formatting: %q", mode.name, selectedRendered)
			}

			unselectedAfterIndicator := unselectedRendered
			if ind := current.styles.statusIndicator(statusWarning, 0); strings.Contains(unselectedRendered, ind) {
				idx := strings.Index(unselectedRendered, ind) + len(ind)
				unselectedAfterIndicator = unselectedRendered[idx:]
			}
			if testSGRAttribute(unselectedAfterIndicator, "1") {
				t.Fatalf("%s unselected text segment unexpectedly has bold formatting: %q", mode.name, unselectedRendered)
			}
		})
	}
}

func TestRenderContextPaneAccountsAndPlatformsSelectionStyleIntegration(t *testing.T) {
	current := modelAtSize(96, 28)
	current.styles = knownStyleSheet(true, true, false)

	t.Run("manage accounts selection retains menuSelected style with status indicator", func(t *testing.T) {
		accounts := accountsFact{
			state: accountsReady,
			rows: []AccountRow{
				testAccountRow("account-1", "google-gemini", "personal", true),
				testAccountRow("account-2", "google-gemini", "personal", false),
			},
		}
		presentation := accountsListPresentation(accounts, 0, current.layout.ContextWidth)
		lines := renderContextPane(current, presentation, current.layout.ContextWidth, current.layout.BodyHeight)

		row0 := lines[contextTitleHeight]
		row1 := lines[contextTitleHeight+1]

		wantRow0Segment := current.styles.segment(current.styles.menuSelected, presentation.lines[0])
		if !strings.Contains(row0, wantRow0Segment) {
			t.Fatalf("Accounts row 0 missing menuSelected segment: got %q, want containing %q", row0, wantRow0Segment)
		}

		wantRow1Segment := current.styles.segment(current.styles.contextText, presentation.lines[1])
		if !strings.Contains(row1, wantRow1Segment) {
			t.Fatalf("Accounts row 1 missing contextText segment: got %q, want containing %q", row1, wantRow1Segment)
		}
	})

	t.Run("platforms selection retains menuSelected style with status indicator", func(t *testing.T) {
		platforms := platformsFact{
			state: platformsReady,
			rows: []PlatformRow{
				testPlatformRow(
					PlatformInspectionReady,
					PlatformPresencePresent,
					PlatformEndpointVisible,
				),
			},
		}
		presentation := platformsPresentation(platforms, 0, 80)
		lines := renderContextPane(current, presentation, current.layout.ContextWidth, current.layout.BodyHeight)

		row0 := lines[contextTitleHeight]
		wantRow0Segment := current.styles.segment(current.styles.menuSelected, presentation.lines[0])
		if !strings.Contains(row0, wantRow0Segment) {
			t.Fatalf("Platforms row 0 missing menuSelected segment: got %q, want containing %q", row0, wantRow0Segment)
		}
	})
}
