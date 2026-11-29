package tui

import (
	"image/color"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"
)

func TestModelInitAndDeterministicView(t *testing.T) {
	service := &headerServiceStub{status: ServiceStatusRunning}
	availability := &headerAvailabilityStub{count: 2}
	deps := testHeaderDependencies()
	deps.Service = service
	deps.Availability = availability
	initial := newModel(deps)
	command := initial.Init()
	if command == nil || command() == nil {
		t.Fatal("Init did not return the background-color request command")
	}

	updatedModel, resizeCommand := initial.Update(tea.WindowSizeMsg{Width: 96, Height: 28})
	if resizeCommand != nil {
		t.Fatal("resize returned a command")
	}
	updated := updatedModel.(model)
	first := updated.View()
	second := updated.View()
	if first.Content != second.Content || first.AltScreen != second.AltScreen {
		t.Fatal("View is not deterministic")
	}
	if !first.AltScreen ||
		!strings.Contains(stripRenderStyles(first.Content), productName) ||
		!strings.Contains(stripRenderStyles(first.Content), "API http://127.0.0.1:8765/v1") ||
		!strings.Contains(stripRenderStyles(first.Content), quitFooterText) {
		t.Fatalf("View does not contain the shell surface: %#v", first)
	}
	if service.calls != 0 || availability.calls != 0 {
		t.Fatalf("View performed I/O: service=%d availability=%d", service.calls, availability.calls)
	}
}

func TestServiceAnimationTicksOnlyWhileLoadingAndStopsAfterFact(t *testing.T) {
	current := modelAtSize(96, 28)
	if current.serviceLoadingTick() == nil {
		t.Fatal("loading service did not schedule an animation tick")
	}
	before := current.View().Content
	updated, command := current.Update(serviceLoadingTickMessage{})
	animated := updated.(model)
	if command == nil || animated.serviceFrame != 1 {
		t.Fatalf(
			"loading tick result = frame %d, command nil=%t",
			animated.serviceFrame,
			command == nil,
		)
	}
	if after := animated.View().Content; after == before {
		t.Fatal("loading tick did not advance the visible animation frame")
	}

	updated, command = animated.Update(serviceFactMessage{
		status: ServiceStatusRunning,
		ok:     true,
	})
	stable := updated.(model)
	if command != nil || stable.serviceFrame != 0 ||
		stable.serviceLoadingTick() != nil {
		t.Fatalf(
			"stable fact retained animation: frame=%d command=%v next=%v",
			stable.serviceFrame,
			command,
			stable.serviceLoadingTick(),
		)
	}
	stableView := stable.View().Content
	updated, command = stable.Update(serviceLoadingTickMessage{})
	afterStale := updated.(model)
	if command != nil || afterStale.serviceFrame != 0 ||
		afterStale.View().Content != stableView {
		t.Fatalf("stale loading tick changed stable state: %#v", afterStale)
	}

	for _, service := range []serviceFact{
		{state: factReady, status: ServiceStatusRunning},
		{state: factReady, status: ServiceStatusInstalledNotRunning},
		{state: factReady, status: ServiceStatusInstalledNotLoaded},
		{state: factReady, status: ServiceStatusNotInstalled},
		{state: factUnknown},
	} {
		candidate := current
		candidate.service = service
		if candidate.serviceLoadingTick() != nil {
			t.Fatalf("stable service %#v scheduled an animation tick", service)
		}
	}
}

func TestModelRecalculatesLayoutAfterEveryResize(t *testing.T) {
	current := newModel(testHeaderDependencies())
	sizes := []struct {
		width  int
		height int
		mode   layoutMode
	}{
		{width: 120, height: 36, mode: layoutWide},
		{width: 54, height: 14, mode: layoutNarrow},
		{width: 40, height: 12, mode: layoutTooSmall},
	}

	for _, size := range sizes {
		updated, command := current.Update(tea.WindowSizeMsg{Width: size.width, Height: size.height})
		if command != nil {
			t.Fatal("resize returned a command")
		}
		current = updated.(model)
		want := calculateLayout(
			size.width,
			size.height,
			presentHeader(
				current.header,
				current.service,
				current.availability,
				current.notice,
			).layoutInput(),
		)
		if current.layout != want || current.layout.Mode != size.mode {
			t.Fatalf("layout after %dx%d = %#v, want %#v", size.width, size.height, current.layout, want)
		}
		assertRenderBounds(t, current.View().Content, size.width, size.height)
	}
	if current.layout.RailWidth != 0 ||
		current.layout.SeparatorWidth != 0 ||
		current.layout.ContextWidth != 0 {
		t.Fatalf("too-small layout retained prior pane geometry: %#v", current.layout)
	}
}

func TestModelRecalculatesHeaderLayoutAfterFactMessages(t *testing.T) {
	current := modelAtSize(72, 20)
	if current.layout.HeaderMode != headerGrid {
		t.Fatalf("loading header mode = %v, want grid", current.layout.HeaderMode)
	}
	gridBodyHeight := current.layout.BodyHeight

	current = updateModel(t, current, availabilityFactMessage{
		request: current.availabilityRequest,
		count:   int(^uint(0) >> 1),
		ok:      true,
	})
	if current.layout.HeaderMode != headerStacked ||
		current.layout.BodyHeight != gridBodyHeight-2 {
		t.Fatalf("loaded long fact did not reflow header: %#v", current.layout)
	}

	current = updateModel(t, current, availabilityFactMessage{request: current.availabilityRequest})
	if current.layout.HeaderMode != headerGrid ||
		current.layout.BodyHeight != gridBodyHeight {
		t.Fatalf("short unknown fact did not restore grid: %#v", current.layout)
	}
}

func TestModelRecomputesStylesForBackgroundColor(t *testing.T) {
	current := updateModel(t, modelAtSize(96, 28), colorProfileMessage(t, 5))
	dark := updateModel(t, current, tea.BackgroundColorMsg{Color: color.Black})
	light := updateModel(t, current, tea.BackgroundColorMsg{Color: color.White})
	if dark.View().Content == light.View().Content {
		t.Fatal("known light/dark rendered identical palette")
	}
}

func TestModelBackgroundRequiresKnownColorAndSupportedProfile(t *testing.T) {
	initial := newModel(testHeaderDependencies())
	initial.recalculateLayout(96, 28)
	check := func(current model, palette bool) {
		t.Helper()
		if current.View().BackgroundColor != nil {
			t.Fatal("TUI sets terminal background")
		}
		hasColor := strings.Contains(current.View().Content, "38;2;")
		if hasColor != palette {
			t.Fatalf("profile=%s known=%t color=%t want=%t", current.colorProfile, current.backgroundKnown, hasColor, palette)
		}
		if !current.styles.menuSelected.GetBold() || current.styles.contextFocus.GetBold() != !current.plainTextFallback || current.styles.contextFocus.GetUnderline() {
			t.Fatal("non-color focus hierarchy lost")
		}
		toast := renderAuthorizationFeedback("url copied", 80, current.styles)
		if strings.Contains(toast, "48;2;") != palette {
			t.Fatalf("stale/missing pill fill: %q", toast)
		}
	}
	check(initial, false)
	for _, bg := range []color.Color{color.Black, color.White} {
		for _, profile := range []colorprofile.Profile{colorprofile.NoTTY, colorprofile.Ascii, colorprofile.ANSI, colorprofile.ANSI256, colorprofile.TrueColor} {
			for _, backgroundFirst := range []bool{false, true} {
				current := initial
				if backgroundFirst {
					current = updateModel(t, current, tea.BackgroundColorMsg{Color: bg})
					check(current, false)
					current = updateModel(t, current, tea.ColorProfileMsg{Profile: profile})
				} else {
					current = updateModel(t, current, tea.ColorProfileMsg{Profile: profile})
					check(current, false)
					current = updateModel(t, current, tea.BackgroundColorMsg{Color: bg})
				}
				check(current, profile == colorprofile.TrueColor)
				// Down/up transitions must remove all stale colours and restore only the
				// palette matching the last known background, independently of event order.
				for _, next := range []colorprofile.Profile{colorprofile.ANSI256, colorprofile.TrueColor, colorprofile.NoTTY, colorprofile.Ascii, colorprofile.ANSI, colorprofile.TrueColor} {
					current = updateModel(t, current, tea.ColorProfileMsg{Profile: next})
					check(current, next == colorprofile.TrueColor)
				}
			}
		}
	}
}

func TestModelTracksASCIIAndNoTTYPresentationFallbacks(t *testing.T) {
	current := modelAtSize(96, 28)

	asciiMessage := tea.ColorProfileMsg{}
	asciiMessage.Profile = 2
	ascii := updateModel(t, current, asciiMessage)
	if ascii.colorEnabled || ascii.plainTextFallback ||
		ascii.styles.plainTextFallback {
		t.Fatalf("ASCII profile state = %#v", ascii)
	}
	asciiView := ascii.View().Content
	if strings.Contains(asciiView, plainSelectedSuffix) ||
		!strings.Contains(asciiView, "\x1b[") {
		t.Fatalf("ASCII selection lost non-color style or added text fallback: %q", asciiView)
	}

	noTTYMessage := tea.ColorProfileMsg{}
	noTTYMessage.Profile = 1
	noTTY := updateModel(t, current, noTTYMessage)
	if noTTY.colorEnabled || !noTTY.plainTextFallback ||
		!noTTY.styles.plainTextFallback {
		t.Fatalf("NoTTY profile state = %#v", noTTY)
	}
	if view := noTTY.View().Content; !strings.Contains(
		view,
		"Add Account"+plainSelectedSuffix,
	) {
		t.Fatalf("NoTTY selection fallback missing: %q", view)
	}
}

func colorProfileMessage(t *testing.T, profile byte) tea.ColorProfileMsg {
	t.Helper()
	message := tea.ColorProfileMsg{}
	switch profile {
	case 0:
	case 1:
		message.Profile = 1
	case 2:
		message.Profile = 2
	case 5:
		message.Profile = 5
	default:
		t.Fatalf("unsupported test color profile: %d", profile)
	}
	return message
}

func TestModelKeyboardQuitPaths(t *testing.T) {
	tests := []struct {
		name string
		key  tea.KeyPressMsg
	}{
		{name: "q", key: tea.KeyPressMsg(tea.Key{Text: "q", Code: 'q'})},
		{name: "ctrl-c", key: tea.KeyPressMsg(tea.Key{Code: 'c', Mod: tea.ModCtrl})},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			updated, command := newModel(testHeaderDependencies()).Update(test.key)
			if _, ok := updated.(model); !ok {
				t.Fatalf("quit model type = %T", updated)
			}
			if command == nil {
				t.Fatal("quit key returned no command")
			}
			if _, ok := command().(tea.QuitMsg); !ok {
				t.Fatalf("quit command message type = %T", command())
			}
		})
	}
}

func TestModelIgnoresUnownedMessagesAndKeys(t *testing.T) {
	initial := newModel(testHeaderDependencies())
	resized, _ := initial.Update(tea.WindowSizeMsg{Width: 72, Height: 20})
	current := resized.(model)
	before := current.View().Content

	updated, command := current.Update(tea.KeyPressMsg(tea.Key{Text: "x", Code: 'x'}))
	if command != nil {
		t.Fatal("unowned key returned a command")
	}
	if got := updated.(model).View().Content; got != before {
		t.Fatal("unowned key changed the view")
	}

	updated, command = current.Update(struct{ value string }{value: "ignored"})
	if command != nil {
		t.Fatal("unowned typed message returned a command")
	}
	if got := updated.(model).View().Content; got != before {
		t.Fatal("unowned typed message changed the view")
	}
}

func TestModelSelectionClampsWithoutWrapAndResetsContextOffset(t *testing.T) {
	current := modelAtSize(54, 14)
	current = updateModel(t, current, keyCode(tea.KeyUp))
	current = updateModel(t, current, keyText("w"))
	if current.selection != 0 {
		t.Fatalf("selection wrapped above first item: %d", current.selection)
	}

	for range len(mainMenuItems()) + 3 { //nolint:staticcheck // Only the fixed array length is used; evaluating the pure menu constructor is unnecessary.
		current = updateModel(t, current, keyText("s"))
	}
	if current.selection != len(mainMenuItems())-1 || //nolint:staticcheck // Only the fixed array length is used; evaluating the pure menu constructor is unnecessary.
		current.contextPresentation().title != "" {
		t.Fatalf("selection did not clamp at Exit: %#v", current)
	}
	if !strings.Contains(current.View().Content, "API http://127.0.0.1:8765/v1") {
		t.Fatal("selection changed the stable root page header")
	}

	current.helpVisible = true
	current.focus = focusContext
	current = current.normalized()
	current = updateModel(t, current, keyText("s"))
	if current.contextOffset == 0 {
		t.Fatal("scroll setup did not move the context offset")
	}
	current = updateModel(t, current, keyCode(tea.KeyTab))
	if !current.helpVisible || current.focus != focusContext || current.selection != len(mainMenuItems())-1 { //nolint:staticcheck // Only the fixed array length is used; evaluating the pure menu constructor is unnecessary.
		t.Fatalf("Tab leaked out of modal help: %#v", current)
	}
	current = updateModel(t, current, keyText("w"))
	if !current.helpVisible || current.selection != len(mainMenuItems())-1 || current.contextOffset != 0 { //nolint:staticcheck // Only the fixed array length is used; evaluating the pure menu constructor is unnecessary.
		t.Fatalf("w in modal help did not scroll help without moving menu selection: %#v", current)
	}
	current = updateModel(t, current, keyText("?"))
	current = updateModel(t, current, keyText("w"))
	if current.helpVisible || current.selection != len(mainMenuItems())-2 || current.contextOffset != 0 { //nolint:staticcheck // Only the fixed array length is used; evaluating the pure menu constructor is unnecessary.
		t.Fatalf("selection change after closing help did not move selection cleanly: %#v", current)
	}
}

func TestModelLegacyJKBindingsAreInertInRailAndContext(t *testing.T) {
	rail := modelAtSize(54, 14)
	rail = updateModel(t, rail, keyText("s"))
	if rail.selection != 1 {
		t.Fatalf("rail setup selection = %d, want 1", rail.selection)
	}
	for _, key := range []string{"j", "k"} {
		before := rail
		rail = updateModel(t, rail, keyText(key))
		if rail.selection != before.selection ||
			rail.focus != before.focus ||
			rail.contextOffset != before.contextOffset {
			t.Fatalf("legacy key %q changed rail state: before=%#v after=%#v", key, before, rail)
		}
	}

	context := modelAtSize(54, 14)
	context = updateModel(t, context, keyText("?"))
	context = updateModel(t, context, keyText("s"))
	if context.contextOffset != 1 {
		t.Fatalf("context setup offset = %d, want 1", context.contextOffset)
	}
	for _, key := range []string{"j", "k"} {
		before := context
		context = updateModel(t, context, keyText(key))
		if context.selection != before.selection ||
			context.focus != before.focus ||
			context.contextOffset != before.contextOffset {
			t.Fatalf(
				"legacy key %q changed context state: before=%#v after=%#v",
				key,
				before,
				context,
			)
		}
	}
}

func TestModelNormalRootDoesNotOfferTabInNarrowOrWideLayout(t *testing.T) {
	narrow := modelAtSize(72, 20)
	if narrow.contextViewport().Scrollable {
		t.Fatal("narrow selected context unexpectedly scrolls")
	}
	narrow = updateModel(t, narrow, keyCode(tea.KeyTab))
	if narrow.focus != focusRail {
		t.Fatalf("normal narrow root exposed context: %#v", narrow)
	}
	if footer := stripRenderStyles(renderFooter(
		narrow.keyHints(false),
		narrow.layout.Width,
		narrow.styles,
	)); strings.Contains(footer, "Tab") {
		t.Fatalf("normal narrow root advertised inert Tab: %q", footer)
	}

	wide := modelAtSize(96, 28)
	before := wide.View().Content
	wide = updateModel(t, wide, keyCode(tea.KeyTab))
	if wide.focus != focusRail || wide.View().Content != before {
		t.Fatalf("wide non-scrollable Tab changed state: %#v", wide)
	}
	if footer := stripRenderStyles(renderFooter(
		wide.keyHints(false),
		wide.layout.Width,
		wide.styles,
	)); strings.Contains(footer, "Tab") {
		t.Fatalf("wide inert Tab was advertised: %q", footer)
	}
}

func TestModelWideHelpIgnoresTabUntilClosed(t *testing.T) {
	current := modelAtSize(80, 14)
	current.header.Version = strings.Repeat("wide-header-", 8)
	current.recalculateLayout(80, 14)
	current = updateModel(t, current, keyText("?"))
	if current.focus != focusContext || !current.contextViewport().Scrollable {
		t.Fatal("compact wide help did not own scroll focus")
	}
	current = updateModel(t, current, keyCode(tea.KeyTab))
	if !current.helpVisible || current.focus != focusContext || !current.contextViewport().Scrollable {
		t.Fatal("Tab changed focus or closed wide help")
	}
	current = updateModel(t, current, keyCode(tea.KeyEscape))
	if current.helpVisible || current.focus != focusRail || current.contextOffset != 0 {
		t.Fatal("closing wide help did not restore rail focus")
	}
}

func TestModelContextScrollControlsClampAtBoundaries(t *testing.T) {
	current := modelAtSize(54, 14)
	current = updateModel(t, current, keyText("?"))
	if !current.helpVisible || current.focus != focusContext ||
		!current.contextViewport().Scrollable {
		t.Fatalf("help did not open as scrollable context: %#v", current)
	}

	current = updateModel(t, current, keyCode(tea.KeyHome))
	current = updateModel(t, current, keyCode(tea.KeyUp))
	if current.contextOffset != 0 {
		t.Fatalf("Home/Up crossed start: %d", current.contextOffset)
	}
	current = updateModel(t, current, keyCode(tea.KeyDown))
	if current.contextOffset != 1 {
		t.Fatalf("Down offset = %d, want 1", current.contextOffset)
	}
	current = updateModel(t, current, keyText("w"))
	if current.contextOffset != 0 {
		t.Fatalf("w offset = %d, want 0", current.contextOffset)
	}
	current = updateModel(t, current, keyText("s"))
	current = updateModel(t, current, keyCode(tea.KeyEnd))
	maxOffset := current.contextViewport().MaxOffset
	if current.contextOffset != maxOffset || maxOffset == 0 {
		t.Fatalf("End offset = %d/%d", current.contextOffset, maxOffset)
	}
	current = updateModel(t, current, keyText("s"))
	if current.contextOffset != maxOffset {
		t.Fatalf("Down crossed end: %d/%d", current.contextOffset, maxOffset)
	}
	current = updateModel(t, current, keyCode(tea.KeyPgUp))
	if current.contextOffset != 0 {
		t.Fatalf("PgUp did not clamp to start: %d", current.contextOffset)
	}
	current = updateModel(t, current, keyCode(tea.KeyPgDown))
	if current.contextOffset != maxOffset {
		t.Fatalf("PgDn did not clamp to end: %d/%d", current.contextOffset, maxOffset)
	}
}

func TestModelHelpToggleAndContentOrResizeClamp(t *testing.T) {
	current := modelAtSize(54, 14)
	current = updateModel(t, current, keyText("?"))
	current = updateModel(t, current, keyCode(tea.KeyEnd))
	if current.contextOffset == 0 {
		t.Fatal("End did not establish a scrolled help view")
	}

	current = updateModel(t, current, tea.WindowSizeMsg{Width: 72, Height: 28})
	if current.contextOffset != 0 || current.contextViewport().Scrollable {
		t.Fatalf("larger viewport retained invalid offset: %#v", current)
	}
	current.contextOffset = 99
	current = updateModel(t, current, tea.WindowSizeMsg{Width: 54, Height: 14})
	if current.contextOffset != current.contextViewport().MaxOffset {
		t.Fatalf("smaller viewport did not clamp stale offset: %#v", current)
	}
	current = updateModel(t, current, keyText("?"))
	if current.helpVisible || current.focus != focusRail || current.contextOffset != 0 {
		t.Fatalf("closing help did not reset screen state: %#v", current)
	}
	if strings.Contains(current.View().Content, helpTitle) {
		t.Fatal("closed help remained visible")
	}
}

func TestModelHelpBackKeysRestorePriorFocusWithoutQuitting(t *testing.T) {
	tests := []struct {
		name string
		key  tea.KeyPressMsg
	}{
		{name: "escape", key: keyCode(tea.KeyEscape)},
		{name: "q", key: keyText("q")},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			current := headerNoticeModel(54, 14, "v1.0.1-"+strings.Repeat("a", 20))
			current = updateModel(t, current, keyText("?"))
			current = updateModel(t, current, keyCode(tea.KeyEnd))
			current = updateModel(t, current, keyCode(tea.KeyTab))
			if !current.helpVisible || current.focus != focusContext || current.contextOffset == 0 {
				t.Fatalf("help setup = %#v", current)
			}
			helpFooter := renderFooter(
				current.keyHints(current.contextViewport().Scrollable),
				current.layout.Width,
				current.styles,
			)
			helpFooter = stripRenderStyles(helpFooter)
			if !strings.HasSuffix(helpFooter, "Esc Close") ||
				strings.Contains(helpFooter, "q Back") ||
				strings.Contains(helpFooter, quitFooterText) {
				t.Fatalf("help footer = %q", helpFooter)
			}

			updated, command := current.Update(test.key)
			if command != nil {
				t.Fatalf("%s back returned a quit command", test.name)
			}
			closed := updated.(model)
			if closed.helpVisible ||
				closed.focus != focusRail ||
				closed.contextOffset != 0 {
				t.Fatalf("%s back result = %#v", test.name, closed)
			}
			rootFooter := renderFooter(
				closed.keyHints(closed.contextViewport().Scrollable),
				closed.layout.Width,
				closed.styles,
			)
			rootFooter = stripRenderStyles(rootFooter)
			if strings.Contains(rootFooter, "Esc") ||
				!strings.Contains(rootFooter, quitFooterText) ||
				strings.Contains(rootFooter, "q Back") {
				t.Fatalf("%s closed footer = %q", test.name, rootFooter)
			}
		})
	}
}

func TestModelRootEscapeIsInertAndRootQQuits(t *testing.T) {
	current := modelAtSize(54, 14)
	beforeSelection := current.selection
	beforeFocus := current.focus
	beforeHelp := current.helpVisible
	beforeReturn := current.helpReturnFocus
	beforeOffset := current.contextOffset
	before := current.View().Content
	current = updateModel(t, current, keyCode(tea.KeyEscape))
	if current.View().Content != before ||
		current.selection != beforeSelection ||
		current.focus != beforeFocus ||
		current.helpVisible != beforeHelp ||
		current.helpReturnFocus != beforeReturn ||
		current.contextOffset != beforeOffset {
		t.Fatalf("root Escape changed the model: %#v", current)
	}
	rootFooter := renderFooter(
		current.keyHints(current.contextViewport().Scrollable),
		current.layout.Width,
		current.styles,
	)
	rootFooter = stripRenderStyles(rootFooter)
	if strings.Contains(rootFooter, "Esc") ||
		!strings.Contains(rootFooter, quitFooterText) {
		t.Fatalf("root footer = %q", rootFooter)
	}

	updated, command := current.Update(keyText("q"))
	if _, ok := updated.(model); !ok || command == nil {
		t.Fatalf("root q result = %T/%v", updated, command)
	}
	if _, ok := command().(tea.QuitMsg); !ok {
		t.Fatalf("root q command = %T", command())
	}
}

func TestModelTooSmallViewIgnoresHelpAndNavigation(t *testing.T) {
	current := modelAtSize(40, 12)
	before := current.View().Content
	for _, message := range []tea.Msg{
		keyText("?"),
		keyCode(tea.KeyTab),
		keyCode(tea.KeyDown),
		keyText("j"),
		keyText("k"),
	} {
		current = updateModel(t, current, message)
	}
	if current.View().Content != before || current.helpVisible ||
		current.selection != 0 || current.focus != focusRail {
		t.Fatalf("too-small interaction changed state: %#v", current)
	}
	footer := stripRenderStyles(renderFooter(
		current.keyHints(false),
		current.layout.Width,
		current.styles,
	))
	if footer != strings.Repeat(" ", current.layout.Width-len(quitFooterText))+quitFooterText {
		t.Fatalf("too-small footer = %q, want %q", footer, quitFooterText)
	}
}

func TestModelHelpListsOnlyCurrentBindingsAndToggles(t *testing.T) {
	current := modelAtSize(54, 14)
	current = updateModel(t, current, keyText("?"))
	help := strings.Join(current.contextPresentation().lines, "\n")
	for _, text := range []string{
		"Current focus: Context",
		"Enter  Open Add Account",
		"PgUp  Scroll one page up",
		"End  Scroll to the last line",
		"↑/w  Scroll one line up",
		"↓/s  Scroll one line down",
		"?/Esc/q  Close help",
	} {
		if !strings.Contains(help, text) {
			t.Fatalf("help omitted %q: %q", text, help)
		}
	}
	for _, invalid := range []string{"j  ", "k  "} {
		if strings.Contains(help, invalid) {
			t.Fatalf("help advertised %s: %q", invalid, help)
		}
	}
	for _, mode := range []string{"root", "list", "detail", "confirmation", "text input", "service confirmation", "platform confirmation", "models confirmation", "quota confirmation", "models result", "quota result", "setup input"} {
		helpModel := modelAtSize(120, 36)
		switch mode {
		case "list":
			helpModel.screen = screenAccountsList
		case "detail":
			helpModel.screen = screenAccountDetail
		case "confirmation":
			helpModel.screen, helpModel.accountFlow = screenAccountDetail, accountFlowConfirmation
		case "text input":
			helpModel.screen, helpModel.apiKeyFlow = screenAPIKeys, apiKeyFlowCreateInput
		case "service confirmation":
			helpModel.screen, helpModel.serviceFlow = screenService, serviceFlowConfirmation
		case "platform confirmation":
			helpModel.screen, helpModel.platformFlow = screenPlatformDetail, platformFlowConfirmation
		case "models confirmation":
			helpModel.screen, helpModel.modelsFlow = screenModelsList, modelsFlowConfirmation
		case "quota confirmation":
			helpModel.screen, helpModel.quotaFlow = screenQuota, quotaFlowConfirmation
		case "models result":
			helpModel.screen, helpModel.modelsFlow = screenModelsList, modelsFlowResult
		case "quota result":
			helpModel.screen, helpModel.quotaFlow = screenQuota, quotaFlowResult
		case "setup input":
			helpModel.setupFlow = setupFlowInput
		}
		helpModel.helpVisible = true
		help := strings.Join(helpModel.contextPresentation().lines, "\n")
		if strings.Count(help, "?/Esc/q  Close help") != 1 || strings.Count(help, "Esc") != 1 || strings.Contains(help, "Close contextual help") || strings.Contains(help, "q  Back") {
			t.Fatalf("%s closing help bindings: %q", mode, help)
		}
		footer := stripRenderStyles(renderFooter(helpModel.keyHints(false), 120, helpModel.styles))
		if strings.TrimSpace(footer) != "Esc Close" || !strings.HasSuffix(footer, "Esc Close") {
			t.Fatalf("%s help footer = %q", mode, footer)
		}
	}
	for _, key := range []tea.KeyPressMsg{keyText("?"), keyText("q"), keyCode(tea.KeyEscape)} {
		opened := current
		closed := updateModel(t, opened, key)
		if closed.helpVisible || closed.screen != opened.screen || closed.selection != opened.selection {
			t.Fatalf("help close changed underlying screen: %#v", closed)
		}
	}
}

func TestModelMainMenuExitEnterQuitsAndPreservesMenuContracts(t *testing.T) {
	items := mainMenuItems()
	exitIndex := len(items) - 1
	if items[exitIndex] != "Exit" {
		t.Fatalf("last menu item = %q, want Exit", items[exitIndex])
	}

	current := modelAtSize(96, 28)
	current.selection = exitIndex
	current = current.normalized()

	if current.selectedItem() != "Exit" {
		t.Fatalf("selectedItem = %q, want Exit", current.selectedItem())
	}
	presentation := current.contextPresentation()
	if presentation.title != "" {
		t.Fatalf("root retained a context title: %q", presentation.title)
	}
	if len(presentation.lines) != 1 || presentation.lines[0] != "Close this screen. The service is not affected." {
		t.Fatalf("presentation.lines = %#v, want [\"Close this screen. The service is not affected.\"]", presentation.lines)
	}
	if !strings.Contains(current.View().Content, "Close this screen. The service is not affected.") {
		t.Fatalf("rendered view does not contain context text: %q", current.View().Content)
	}

	hints := current.keyHints(false)
	var foundEnterHint bool
	for _, hint := range hints {
		if hint.key == "Enter" {
			foundEnterHint = true
			if hint.action != "Quit" {
				t.Fatalf("Enter hint action = %q, want Quit", hint.action)
			}
		}
	}
	if !foundEnterHint {
		t.Fatal("keyHints omitted Enter hint for Exit")
	}

	updated, command := current.Update(keyCode(tea.KeyEnter))
	if _, ok := updated.(model); !ok {
		t.Fatalf("updated model type = %T", updated)
	}
	if command == nil {
		t.Fatal("Enter on Exit returned no command")
	}
	if _, ok := command().(tea.QuitMsg); !ok {
		t.Fatalf("command message type = %T, want tea.QuitMsg", command())
	}

	updated, command = current.Update(keyText("q"))
	if _, ok := updated.(model); !ok {
		t.Fatalf("updated model type = %T", updated)
	}
	if command == nil {
		t.Fatal("q on Exit returned no command")
	}
	if _, ok := command().(tea.QuitMsg); !ok {
		t.Fatalf("command message type = %T, want tea.QuitMsg", command())
	}

	for index, name := range items {
		if name == "Exit" {
			continue
		}
		m := modelAtSize(72, 20)
		m.selection = index
		m = m.normalized()
		if m.selectedItem() != name {
			t.Fatalf("selection %d item = %q, want %q", index, m.selectedItem(), name)
		}

		res, cmd := m.Update(keyCode(tea.KeyEnter))
		resModel, ok := res.(model)
		if !ok {
			t.Fatalf("item %q Enter updated model type = %T", name, res)
		}
		if cmd != nil {
			if _, isQuit := cmd().(tea.QuitMsg); isQuit {
				t.Fatalf("item %q Enter unexpectedly returned tea.QuitMsg", name)
			}
		}

		switch name {
		case "Add Account":
			if resModel.setupFlow != setupFlowProvider {
				t.Fatalf("Add Account Enter setupFlow = %d, want %d", resModel.setupFlow, setupFlowProvider)
			}
		case "Manage Accounts":
			if resModel.screen != screenAccountsList {
				t.Fatalf("Manage Accounts Enter screen = %d, want screenAccountsList", resModel.screen)
			}
		case "Models":
			if resModel.screen != screenModelsList {
				t.Fatalf("Models Enter screen = %d, want screenModelsList", resModel.screen)
			}
		case "Quota Status":
			if resModel.screen != screenQuota {
				t.Fatalf("Quota Status Enter screen = %d, want screenQuota", resModel.screen)
			}
		case "Platforms":
			if resModel.screen != screenPlatforms {
				t.Fatalf("Platforms Enter screen = %d, want screenPlatforms", resModel.screen)
			}
		case "API Keys":
			if resModel.screen != screenAPIKeys {
				t.Fatalf("API Keys Enter screen = %d, want screenAPIKeys", resModel.screen)
			}
		case "Service":
			if resModel.screen != screenService {
				t.Fatalf("Service Enter screen = %d, want screenService", resModel.screen)
			}
		case "System":
			if resModel.screen != screenSystemList {
				t.Fatalf("System Enter screen = %d, want screenSystemList", resModel.screen)
			}
		}
	}
}

func updateModel(t *testing.T, current model, message tea.Msg) model {
	t.Helper()
	updated, _ := current.Update(message)
	result, ok := updated.(model)
	if !ok {
		t.Fatalf("updated model type = %T", updated)
	}
	return result
}

func commandMessages[T any](command tea.Cmd) []T {
	if command == nil {
		return nil
	}
	switch message := command().(type) {
	case tea.BatchMsg:
		var messages []T
		for _, child := range message {
			messages = append(messages, commandMessages[T](child)...)
		}
		return messages
	case T:
		return []T{message}
	default:
		return nil
	}
}

func singleCommandMessage[T any](t *testing.T, command tea.Cmd) T {
	t.Helper()
	messages := commandMessages[T](command)
	if len(messages) != 1 {
		t.Fatalf("command returned %d messages of type %T, want one", len(messages), *new(T))
	}
	return messages[0]
}

func keyText(text string) tea.KeyPressMsg {
	return tea.KeyPressMsg(tea.Key{Text: text, Code: []rune(text)[0]})
}

func keyCode(code rune) tea.KeyPressMsg {
	return tea.KeyPressMsg(tea.Key{Code: code})
}
