package tui

import (
	"context"
	"errors"
	"fmt"
	"image/color"
	"reflect"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/colorprofile"
)

type headerRootOverviewStub struct {
	overview RootOverview
	err      error
	calls    int
	onRead   func(context.Context)
}

func (reader *headerRootOverviewStub) ReadRootOverview(ctx context.Context) (RootOverview, error) {
	reader.calls++
	if reader.onRead != nil {
		reader.onRead(ctx)
	}
	return reader.overview, reader.err
}

func rootOverviewFixture(account, service bool, ready ...bool) RootOverview {
	names := []string{"Hermes Agent", "OpenClaw", "OpenCode"}
	result := RootOverview{PlatformsKnown: true, Readiness: SetupReadiness{AccountReady: account, ServiceReady: service}}
	for index, value := range ready {
		result.Platforms = append(result.Platforms, RootPlatform{DisplayName: names[index], Ready: value})
		result.AnyPlatformReady = result.AnyPlatformReady || value
	}
	result.Readiness.PlatformReady = result.AnyPlatformReady
	return result
}

func rootOverviewAPIKeyFixture(account, service bool) RootOverview {
	result := rootOverviewFixture(account, service, false, false, false)
	result.HasGenericAPIKey = true
	result.Readiness.PlatformReady = true
	return result
}

func TestRootOverviewLoadValidatesIndependentNamesAndDiscardsPartialReadiness(t *testing.T) {
	ready := rootOverviewFixture(true, true, true, true, true)
	for _, test := range []struct {
		name     string
		overview RootOverview
		err      error
		state    factState
		names    bool
	}{
		{"ready", ready, nil, factReady, true},
		{"ready via generic api key", rootOverviewAPIKeyFixture(true, true), nil, factReady, true},
		{"partial error", ready, errors.New("SENTINEL_PRIVATE_ROOT_DETAIL"), factUnknown, true},
		{"unverified names", func() RootOverview { value := ready; value.PlatformsKnown = false; return value }(), errors.New("unavailable"), factUnknown, false},
		{"invalid name on error", RootOverview{PlatformsKnown: true, Platforms: []RootPlatform{{DisplayName: "unsafe\nname"}}}, errors.New("unavailable"), factUnknown, false},
		{"missing descriptors", RootOverview{}, nil, factUnknown, false},
		{"empty verified registry", RootOverview{PlatformsKnown: true, Readiness: SetupReadiness{AccountReady: true, ServiceReady: true, PlatformReady: true}}, nil, factUnknown, false},
		{"inconsistent any-ready", func() RootOverview { value := ready; value.AnyPlatformReady = false; return value }(), nil, factUnknown, true},
		{"inconsistent platform-ready", func() RootOverview { value := ready; value.Readiness.PlatformReady = false; return value }(), nil, factUnknown, true},
		{"inconsistent generic api key", func() RootOverview {
			value := rootOverviewAPIKeyFixture(true, true)
			value.Readiness.PlatformReady = false
			return value
		}(), nil, factUnknown, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			reader := &headerRootOverviewStub{overview: test.overview, err: test.err}
			message := loadRootOverview(reader, 17, rootOverviewReadTimeout)().(rootOverviewMessage)
			if reader.calls != 1 || message.request != 17 || message.fact.state != test.state || message.fact.overview.PlatformsKnown != test.names {
				t.Fatalf("read = %#v calls=%d", message, reader.calls)
			}
			if test.state == factUnknown {
				if message.fact.overview.Readiness != (SetupReadiness{}) || message.fact.overview.AnyPlatformReady {
					t.Fatalf("partial readiness escaped: %#v", message)
				}
				for _, platform := range message.fact.overview.Platforms {
					if platform.Ready {
						t.Fatal("partial ready marker escaped")
					}
				}
			}
			current := modelAtSize(80, 24)
			current.rootOverviewRequest = message.request
			current = updateModel(t, current, message)
			content := stripRenderStyles(current.View().Content)
			if strings.Contains(content, "Get started") || strings.Contains(content, "SENTINEL_PRIVATE_ROOT_DETAIL") || strings.Contains(content, "Not installed") {
				t.Fatalf("invalid error presentation: %q", content)
			}
			if strings.Contains(content, "Set up in Platforms.") != test.names || !strings.Contains(content, "Other tools") {
				t.Fatalf("guide did not distinguish known names: %q", content)
			}
		})
	}
}

func TestRootOverviewLoadBoundsDeadlineAndCancelsContext(t *testing.T) {
	var readContext context.Context
	reader := &headerRootOverviewStub{overview: rootOverviewFixture(false, false, false), onRead: func(ctx context.Context) {
		readContext = ctx
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > 5*time.Second {
			t.Fatal("root read did not receive a total five-second bound")
		}
	}}
	message := loadRootOverview(reader, 1, rootOverviewReadTimeout)().(rootOverviewMessage)
	if message.fact.state != factReady || readContext.Err() != context.Canceled {
		t.Fatalf("read context was not released: %#v / %v", message, readContext.Err())
	}
	reader.onRead = func(ctx context.Context) { <-ctx.Done() }
	message = loadRootOverview(reader, 2, time.Nanosecond)().(rootOverviewMessage)
	if message.fact.state != factUnknown || !message.fact.overview.PlatformsKnown {
		t.Fatalf("success after deadline was accepted: %#v", message)
	}
	var typedNil *headerRootOverviewStub
	for _, source := range []RootOverviewReader{nil, typedNil} {
		if got := loadRootOverview(source, 3, rootOverviewReadTimeout)().(rootOverviewMessage); got.fact.state != factUnknown {
			t.Fatalf("nil reader = %#v", got)
		}
	}
	before := reader.calls
	loadRootOverview(reader, 4, 0)()
	if reader.calls != before {
		t.Fatal("zero timeout performed I/O")
	}
}

func rootReturnCommand(t *testing.T, command tea.Cmd) rootOverviewMessage {
	t.Helper()
	messages := commandMessages[tea.Msg](command)
	var overview rootOverviewMessage
	var availability availabilityFactMessage
	for _, message := range messages {
		switch message := message.(type) {
		case rootOverviewMessage:
			overview = message
		case availabilityFactMessage:
			availability = message
		default:
			t.Fatalf("root return scheduled unrelated command: %T", message)
		}
	}
	if len(messages) != 2 || overview.request == 0 || availability.request == 0 {
		t.Fatalf("root return did not issue one overview and one availability read: %v", messages)
	}
	return overview
}

func TestRootOverviewReadsAtInitAndNotDuringMenuHelpResizeOrNotice(t *testing.T) {
	reader := &headerRootOverviewStub{overview: rootOverviewFixture(false, false, false, false, false)}
	header := testHeaderDependencies()
	header.RootOverview = reader
	current := newModel(header)
	current.service.state = factReady // No animation timer participates in this synchronous command runner.
	before := stripRenderStyles(current.View().Content)
	if strings.Contains(before, "Get started") || strings.Contains(before, "Other tools") {
		t.Fatalf("loading root rendered facts: %q", before)
	}
	messages := commandMessages[rootOverviewMessage](current.Init())
	if len(messages) != 1 || reader.calls != 1 {
		t.Fatalf("Init root reads: messages=%d calls=%d", len(messages), reader.calls)
	}
	current = updateModel(t, current, messages[0])
	generation := current.rootOverviewRequest
	for _, event := range []tea.Msg{
		tea.WindowSizeMsg{Width: 80, Height: 14}, keyText("s"), keyText("w"), keyCode(tea.KeyTab),
		keyText("?"), keyCode(tea.KeyTab), keyText("?"),
		tea.WindowSizeMsg{Width: 40, Height: 12}, tea.WindowSizeMsg{Width: 96, Height: 28},
		updateNoticeFactMessage{version: "v1.0.1"}, serviceFactMessage{}, availabilityFactMessage{request: current.availabilityRequest},
		tea.BackgroundColorMsg{Color: color.White}, tea.ColorProfileMsg{Profile: colorprofile.ANSI256},
	} {
		next, command := current.Update(event)
		current = next.(model)
		if command != nil || current.rootOverviewRequest != generation || reader.calls != 1 {
			t.Fatalf("%T triggered a read: command=%v generation=%d calls=%d", event, command, current.rootOverviewRequest, reader.calls)
		}
	}
	if current.contextOffset != 0 || current.focus != focusRail || current.canToggleFocus(true) || current.contextViewport().Scrollable {
		t.Fatalf("normal root retained a scroll/focus target: %#v", current)
	}
	for _, hint := range current.keyHints(true) {
		if hint.key == "Tab" || hint.key == "PgUp" || hint.key == "PgDn" {
			t.Fatalf("inert root key advertised: %#v", hint)
		}
	}
}

func TestRootOverviewRejectsStaleSuccessAndErrorAcrossPlatformsAndSystem(t *testing.T) {
	for _, selection := range []int{4, 5, 7} {
		t.Run(fmt.Sprint(selection), func(t *testing.T) {
			current := modelAtSize(80, 24)
			reader := &headerRootOverviewStub{overview: rootOverviewFixture(true, true, true, false, false)}
			current.header.RootOverview = reader
			first := loadRootOverview(reader, current.rootOverviewRequest, rootOverviewReadTimeout)().(rootOverviewMessage)
			current.selection = selection
			current = updateModel(t, current, keyCode(tea.KeyEnter))
			if current.rootMenuVisible() || current.rootOverviewRequest == first.request {
				t.Fatal("root exit did not invalidate its request")
			}
			outside := current
			for _, fact := range []rootOverviewFact{first.fact, {state: factUnknown}} {
				current = updateModel(t, current, rootOverviewMessage{request: first.request, fact: fact})
				if current.View().Content != outside.View().Content || !reflect.DeepEqual(current.platforms, outside.platforms) || current.setupReadiness != outside.setupReadiness || current.rootOverviewRequest != outside.rootOverviewRequest || !reflect.DeepEqual(current.rootOverview, outside.rootOverview) {
					t.Fatal("stale root result changed a destination screen")
				}
			}
			next, command := current.Update(keyCode(tea.KeyEsc))
			current = next.(model)
			if !current.rootMenuVisible() || current.rootOverview.state != factLoading || current.rootOverviewRequest <= first.request {
				t.Fatal("root return did not create a fresh loading generation")
			}
			messages := commandMessages[rootOverviewMessage](command)
			if len(messages) != 1 || reader.calls != 2 {
				t.Fatalf("return root reads = %d / %d", len(messages), reader.calls)
			}
			current = updateModel(t, current, messages[0]) // The newer read completes first.
			accepted := current
			for _, fact := range []rootOverviewFact{first.fact, {state: factUnknown}} {
				current = updateModel(t, current, rootOverviewMessage{request: first.request, fact: fact})
				if current.View().Content != accepted.View().Content || !reflect.DeepEqual(current.rootOverview, accepted.rootOverview) || current.rootOverviewRequest != accepted.rootOverviewRequest {
					t.Fatal("old success/error replaced the newer root result")
				}
			}
		})
	}
}

func TestRootOverviewReloadsOnEveryActualReturnIncludingSetupAndTooSmall(t *testing.T) {
	for _, test := range []struct {
		name   string
		screen screenID
		flow   setupFlowState
		small  bool
		event  tea.Msg
	}{
		{"accounts q", screenAccountsList, setupFlowNone, false, keyText("q")},
		{"system escape", screenSystemDetail, setupFlowNone, false, keyCode(tea.KeyEsc)},
		{"too small q", screenService, setupFlowNone, true, keyText("q")},
		{"too small escape", screenQuota, setupFlowNone, true, keyCode(tea.KeyEsc)},
		{"setup cancel", screenRoot, setupFlowProvider, false, keyCode(tea.KeyEsc)},
		{"setup result", screenRoot, setupFlowResult, false, keyCode(tea.KeyEnter)},
		{"setup joined exit", screenRoot, setupFlowJoining, false, setupJoinedMessage{completed: true, outcome: AccountSetupCancelled}},
	} {
		t.Run(test.name, func(t *testing.T) {
			current := modelAtSize(80, 24)
			current.screen, current.setupFlow = test.screen, test.flow
			current.setupExitAfterJoin = test.flow == setupFlowJoining
			if test.small {
				current.recalculateLayout(40, 12)
			}
			reader := &headerRootOverviewStub{overview: rootOverviewFixture(false, false, false)}
			current.header.RootOverview = reader
			before := current.rootOverviewRequest
			next, command := current.Update(test.event)
			current = next.(model)
			if !current.rootMenuVisible() || current.rootOverviewRequest != before+1 || len(commandMessages[rootOverviewMessage](command)) != 1 || reader.calls != 1 {
				t.Fatalf("return did not issue exactly one read: generation=%d calls=%d", current.rootOverviewRequest, reader.calls)
			}
		})
	}
}

func TestRootOverviewDescriptionsAndReadinessMarkers(t *testing.T) {
	descriptions := []string{"Connect an account.", "View and manage your connected accounts.", "Browse the models your accounts can use.", "See remaining quota and reset times.", "Connect supported AI tools to w8ro.", "Create keys for OpenAI-compatible tools.", "Install, start or stop the background service.", "Check health, gateway status and version.", "Close this screen. The service is not affected."}
	for selection, description := range descriptions {
		for _, fact := range []rootOverviewFact{
			{state: factLoading}, {state: factUnknown},
			{state: factReady, overview: rootOverviewFixture(true, true, true, false, false)},
			{state: factReady, overview: rootOverviewFixture(false, false, false, false, false)},
		} {
			current := modelAtSize(80, 24)
			current.selection, current.rootOverview = selection, fact
			presentation := current.contextPresentation()
			if presentation.title != "" || presentation.lines[0] != description || rootPaneRows(t, current)[0] != description {
				t.Fatalf("selection %d fact=%v = %#v", selection, fact.state, presentation)
			}
			if fact.state == factLoading && !reflect.DeepEqual(presentation.lines, []string{description}) {
				t.Fatal("loading leaked guide")
			}
		}
	}
	for _, test := range []struct {
		name     string
		overview RootOverview
		started  bool
		account  bool
		platform bool
	}{
		{"first setup", rootOverviewFixture(false, false, false, false, false), true, false, false},
		{"account present", rootOverviewFixture(true, false, false, false, false), true, true, false},
		{"one platform", rootOverviewFixture(false, true, false, true, false), true, false, true},
		{"one sufficient", rootOverviewFixture(true, true, false, true, false), false, true, true},
		{"generic api key without platforms sufficient", rootOverviewAPIKeyFixture(true, true), false, true, true},
		{"generic api key with missing account shows platform done", rootOverviewAPIKeyFixture(false, true), true, false, true},
		{"generic api key with stopped service shows platform done", rootOverviewAPIKeyFixture(true, false), true, true, true},
		{"all ready", rootOverviewFixture(true, true, true, true, true), false, true, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			current := modelAtSize(80, 24)
			current.rootOverview = rootOverviewFact{state: factReady, overview: test.overview}
			content := stripRenderStyles(current.View().Content)
			if strings.Contains(content, "Get started") != test.started {
				t.Fatalf("wrong readiness branch: %q", content)
			}
			if test.started {
				for _, line := range []string{rootStep(test.account, "Add an account"), rootStep(test.platform, "Connect a platform")} {
					if !strings.Contains(content, line) {
						t.Fatalf("missing readiness marker %q: %q", line, content)
					}
				}
				for _, platform := range test.overview.Platforms {
					if !strings.Contains(content, rootStep(platform.Ready, platform.DisplayName)) {
						t.Fatalf("missing platform readiness: %q", content)
					}
				}
				if !strings.Contains(content, rootStep(test.overview.Readiness.ServiceReady, "Set up the service")) {
					t.Fatal("service step did not follow same-read service readiness")
				}
			}
		})
	}
}

func TestRootOverviewCanonicalShellFitsNoticeHeaderProfileAndViewportMatrix(t *testing.T) {
	for _, size := range [][2]int{{120, 36}, {96, 28}, {80, 24}, {80, 20}, {80, 18}, {80, 16}, {80, 14}, {72, 20}, {54, 14}, {40, 12}} {
		for _, notice := range []string{"", "v1.0.1"} {
			for _, version := range []string{"v1.0.0", "v1.0.0-alpha.14"} {
				for _, service := range []serviceFact{{state: factLoading}, {state: factUnknown}, {state: factReady, status: ServiceStatusRunning}, {state: factReady, status: ServiceStatusInstalledNotRunning}, {state: factReady, status: ServiceStatusInstalledNotLoaded}, {state: factReady, status: ServiceStatusNotInstalled}} {
					for _, availability := range []availabilityFact{{state: factLoading}, {state: factUnknown}, {state: factReady}, {state: factReady, count: 1}, {state: factReady, count: 2}, {state: factReady, count: 42}} {
						for _, overview := range []rootOverviewFact{{state: factReady, overview: rootOverviewFixture(false, false, false, false, false)}, {state: factReady, overview: rootOverviewFixture(true, true, true, false, false)}, {state: factUnknown, overview: rootOverviewFixture(false, false, false, false, false)}} {
							current := headerNoticeModel(size[0], size[1], notice)
							current.header.Version, current.service, current.availability, current.rootOverview = version, service, availability, overview
							current.recalculateLayout(size[0], size[1])
							current = updateModel(t, current, tea.ColorProfileMsg{Profile: colorprofile.Ascii})
							assertRootShellBlocks(t, current)
						}
					}
				}
			}
		}
	}
}

func assertRootShellBlocks(t *testing.T, current model) {
	t.Helper()
	content := current.View().Content
	assertShellFrame(t, content, current.layout.Width, current.layout.Height)
	if !strings.Contains(stripRenderStyles(content), current.header.APIBaseURL) {
		t.Fatal("root header lost dynamic API address")
	}
	if current.layout.Mode != layoutWide {
		if strings.Contains(content, "Other tools") || strings.Contains(content, "Get started") || strings.Contains(content, "Connect an account.") {
			t.Fatalf("narrow root exposed the right pane: %q", content)
		}
		return
	}
	body := strings.Split(stripRenderStyles(content), "\n")[current.layout.HeaderHeight : current.layout.HeaderHeight+current.layout.BodyHeight]
	var right []string
	for _, line := range body {
		_, contextLine, ok := strings.Cut(line, wideSeparatorText)
		if !ok {
			t.Fatalf("missing rail separator: %q", line)
		}
		right = append(right, strings.TrimSpace(contextLine))
	}
	pane := strings.Join(right, "\n")
	if right[0] != "Connect an account." || strings.Contains(pane, "[↑") || current.contextViewport().Scrollable {
		t.Fatalf("root did not remain titleless/unscrolled: %q", pane)
	}
	if current.rootOverview.state == factReady && !current.rootOverview.overview.Readiness.AccountReady {
		for _, line := range current.contextPresentation().lines {
			if !strings.Contains(pane, strings.TrimSpace(line)) {
				t.Fatalf("Get started was cut at body=%d: missing %q: %q", current.layout.BodyHeight, line, pane)
			}
		}
		return
	}
	for _, line := range []string{"Other tools", "Connect OpenAI-compatible tools.", "Create a key in API Keys."} {
		if !strings.Contains(pane, line) {
			t.Fatalf("minimal guide lost %q body=%d: %q", line, current.layout.BodyHeight, pane)
		}
	}
	fullHeight, feedbackHeight, platformHeight := 10, 8, 6
	if current.layout.ContextContentWidth >= 70 {
		feedbackHeight, platformHeight = 9, 5
	}
	if current.layout.ContextContentWidth >= 72 {
		fullHeight = 9
	}
	for _, block := range []struct {
		height int
		lines  []string
	}{
		{fullHeight, []string{"Updates", "Get new features and improvements.", "w8ro update"}},
		{feedbackHeight, []string{"Feedback", "Questions, bugs, and requests.", "w8ro.com/contact"}},
		{platformHeight, []string{"Platforms", "Hermes Agent · OpenClaw · OpenCode", "Set up in Platforms."}},
	} {
		for _, line := range block.lines {
			if strings.Contains(pane, line) != (current.layout.BodyHeight >= block.height) {
				t.Fatalf("whole-block order mismatch width=%d body=%d line=%q: %q", current.layout.ContextContentWidth, current.layout.BodyHeight, line, pane)
			}
		}
	}

}

func TestRootOverviewLongAndFormatTextRemainLayoutSafe(t *testing.T) {
	current := modelAtSize(80, 24)
	overview := rootOverviewFixture(false, false, false)
	overview.Platforms[0].DisplayName = strings.Repeat("界", 100) + "\u200ehidden"
	current.rootOverview = rootOverviewFact{state: factReady, overview: overview}
	content := current.View().Content
	assertShellFrame(t, content, 80, 24)
	if strings.Contains(content, "\u200e") {
		t.Fatal("format character escaped layout-safe conversion")
	}
	for _, line := range current.contextPresentation().lines {
		if strings.Contains(line, "\u200e") {
			t.Fatal("unsafe text reached measured presentation")
		}
	}
	if lipgloss.Width(layoutSafeText("name\u200ename")) != 9 {
		t.Fatal("format character was not replaced before rendering")
	}
}

func TestRootOverviewWholeBlockDropOrderUsesActualPaneBudget(t *testing.T) {
	for _, width := range []int{80, 120} {
		for height := 5; height <= 12; height++ {
			current := headerNoticeModel(width, 24, "v1.0.1")
			current.rootOverview = rootOverviewFact{state: factReady, overview: rootOverviewFixture(true, true, true, false, false)}
			// The shell receives the actual candidate budget, including boundaries
			// below those reached by the current registry and canonical header.
			current.layout.BodyHeight = height
			current.layout.HeaderHeight = current.layout.Height - current.layout.FooterHeight - height
			assertRootShellBlocks(t, current)
		}
	}
}

func TestRootOverviewProfilesKeepTextAndColorGateAcrossSelections(t *testing.T) {
	for _, profile := range []colorprofile.Profile{colorprofile.TrueColor, colorprofile.ANSI256, colorprofile.ANSI, colorprofile.NoTTY, colorprofile.Ascii} {
		for _, background := range []struct{ known, dark bool }{{false, true}, {true, true}, {true, false}} {
			for selection := range 9 {
				current := headerNoticeModel(80, 24, "v1.0.1")
				current.rootOverview = rootOverviewFact{state: factReady, overview: rootOverviewFixture(true, true, false, true, false)}
				current = updateModel(t, current, tea.ColorProfileMsg{Profile: profile})
				current.backgroundKnown, current.isDark, current.selection = background.known, background.dark, selection
				current.refreshStyles()
				content := current.View().Content
				assertShellFrame(t, content, 80, 24)
				if !strings.Contains(stripRenderStyles(content), rootDescription(current.selectedItem())) || !strings.Contains(content, current.header.APIBaseURL) {
					t.Fatalf("profile lost root text: %q", content)
				}
				if (!background.known || profile != colorprofile.TrueColor) && strings.Contains(content, "38;2;") {
					t.Fatalf("root bypassed the palette gate: %q", content)
				}
			}
		}
	}
}

func TestRootOverviewLoadCopiesVerifiedPlatformFacts(t *testing.T) {
	for _, err := range []error{nil, errors.New("unavailable")} {
		reader := &headerRootOverviewStub{overview: rootOverviewFixture(true, true, true), err: err}
		message := loadRootOverview(reader, 1, rootOverviewReadTimeout)().(rootOverviewMessage)
		reader.overview.Platforms[0].DisplayName = "changed"
		if message.fact.overview.Platforms[0].DisplayName != "Hermes Agent" {
			t.Fatal("root message retained mutable source storage")
		}
	}
}

func rootPaneRows(t *testing.T, current model) []string {
	t.Helper()
	content := current.View().Content
	assertShellFrame(t, content, current.layout.Width, current.layout.Height)
	if !strings.Contains(stripRenderStyles(content), current.header.APIBaseURL) {
		t.Fatal("root header lost dynamic API address")
	}
	if current.layout.Mode != layoutWide {
		t.Fatal("root pane requires a wide shell")
	}
	body := strings.Split(stripRenderStyles(content), "\n")[current.layout.HeaderHeight : current.layout.HeaderHeight+current.layout.BodyHeight]
	rows := make([]string, 0, len(body))
	for _, line := range body {
		_, pane, found := strings.Cut(line, wideSeparatorText)
		if !found {
			t.Fatalf("missing separator in %q", line)
		}
		pane = strings.TrimPrefix(pane, " ")
		pane = strings.TrimRight(pane, " ")
		if lipgloss.Width(pane) > current.layout.ContextContentWidth {
			t.Fatalf("pane overflow: %q", pane)
		}
		rows = append(rows, pane)
	}
	for len(rows) > 0 && rows[len(rows)-1] == "" {
		rows = rows[:len(rows)-1]
	}
	return rows
}

func TestRootOverviewMeasuredGuideAndSetupInsideShell(t *testing.T) {
	compact := []string{
		"Connect an account.", "",
		"Platforms   Hermes Agent · OpenClaw · OpenCode",
		"            Set up in Platforms.",
		"Other tools Connect OpenAI-compatible tools.",
		"            Create a key in API Keys.",
		"Feedback    Questions, bugs, and requests.",
		"            w8ro.com/contact",
		"Updates     Get new features and improvements.",
		"            w8ro update",
	}
	wide := []string{
		"Connect an account.", "",
		"Platforms                             Other tools",
		"Hermes Agent · OpenClaw · OpenCode    Connect OpenAI-compatible tools.",
		"Set up in Platforms.                  Create a key in API Keys.", "",
		"Feedback                              Updates",
		"Questions, bugs, and requests.        Get new features and improvements.",
		"w8ro.com/contact                      w8ro update",
	}
	for _, size := range [][2]int{{80, 24}, {96, 28}, {120, 36}, {80, 14}, {100, 24}, {101, 24}, {102, 24}, {103, 24}} {
		for _, notice := range []string{"", "v1.0.1"} {
			current := headerNoticeModel(size[0], size[1], notice)
			current.rootOverview = rootOverviewFact{state: factReady, overview: rootOverviewFixture(true, true, true, false, false)}
			got := rootPaneRows(t, current)
			want, maxWidth := compact, 46
			if size[0] >= 103 {
				want, maxWidth = wide, 72
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("guide %v notice=%q: got %q want %q", size, notice, got, want)
			}
			measured := 0
			for _, row := range got {
				measured = max(measured, lipgloss.Width(row))
			}
			if measured != maxWidth || len(got) != len(want) || current.layout.ContextContentWidth != size[0]-31 {
				t.Fatalf("guide geometry %v: width=%d rows=%d layout=%#v", size, measured, len(got), current.layout)
			}
			if size == [2]int{80, 14} && notice != "" && current.layout.BodyHeight != 10 {
				t.Fatalf("short notice budget=%d", current.layout.BodyHeight)
			}
			for _, service := range []bool{false, true} {
				current.rootOverview.overview = rootOverviewFixture(false, service, false, true, false)
				wantSetup := []string{"Connect an account.", "", "Get started", "○ Add an account", "● Connect a platform", "    ○ Hermes Agent", "    ● OpenClaw", "    ○ OpenCode", rootStep(service, "Set up the service")}
				got = rootPaneRows(t, current)
				if lipgloss.Width(got[4]) != 20 || lipgloss.Width(got[5]) != 18 {
					t.Fatalf("setup cell budgets changed: %q", got)
				}
				if !reflect.DeepEqual(got, wantSetup) {
					t.Fatalf("setup %v service=%v: %q", size, service, got)
				}
			}
		}
	}
}

func TestRootOverviewUnknownNamesAndLoadingUseOnlyVerifiedContent(t *testing.T) {
	for _, width := range []int{80, 96, 120} {
		for _, test := range []struct {
			name      string
			fact      rootOverviewFact
			rows      int
			platforms bool
		}{
			{"ready", rootOverviewFact{state: factReady, overview: rootOverviewFixture(true, true, true, false, false)}, 10, true},
			{"partial error", rootOverviewFact{state: factUnknown, overview: rootOverviewFixture(false, false, false, false, false)}, 10, true},
			{"unknown names", rootOverviewFact{state: factUnknown}, 8, false},
			{"loading", rootOverviewFact{state: factLoading}, 1, false},
		} {
			current := headerNoticeModel(width, 24, "v1.0.1")
			current.rootOverview = test.fact
			rows := rootPaneRows(t, current)
			// Unknown names leave a single top member and the lower pair. Its natural
			// columns fit the wide pane, preserving the pair's full three-row height.
			wantRows := test.rows
			if width == 120 && test.name != "loading" {
				wantRows = 9
			}
			if len(rows) != wantRows {
				t.Fatalf("%s width=%d rows=%q", test.name, width, rows)
			}
			text := strings.Join(rows, "\n")
			if strings.Contains(text, "Hermes Agent") != test.platforms || strings.Contains(text, "Set up in Platforms.") != test.platforms || strings.Contains(text, "Get started") {
				t.Fatalf("%s synthesized readiness or names: %q", test.name, text)
			}
			if test.name != "loading" && (!strings.Contains(text, "Connect OpenAI-compatible tools.") || !strings.Contains(text, "Create a key in API Keys.")) {
				t.Fatalf("%s lost guidance", test.name)
			}
			if test.name == "loading" && !reflect.DeepEqual(rows, []string{"Connect an account."}) {
				t.Fatalf("loading=%q", rows)
			}
		}
	}
}

func TestRootOverviewVerticalPlatformsPreserveCellsMarkersOrderAndDynamicBudget(t *testing.T) {
	for _, width := range []int{80, 96, 120} {
		for count := 1; count <= 5; count++ {
			for _, service := range []bool{false, true} {
				overview := RootOverview{PlatformsKnown: true, AnyPlatformReady: true, Readiness: SetupReadiness{ServiceReady: service, PlatformReady: true}}
				want := []string{"Connect an account.", "", "Get started", "○ Add an account", "● Connect a platform"}
				for index := range count {
					name := fmt.Sprintf("Platform %d界\u200e", count-index)
					overview.Platforms = append(overview.Platforms, RootPlatform{DisplayName: name, Ready: index == 0})
					marker := "○"
					if index == 0 {
						marker = "●"
					}
					want = append(want, fmt.Sprintf("    %s Platform %d界�", marker, count-index))
				}
				want = append(want, rootStep(service, "Set up the service"))
				current := headerNoticeModel(width, 24, "v1.0.1")
				current.rootOverview = rootOverviewFact{state: factReady, overview: overview}
				got := rootPaneRows(t, current)
				if len(got) != 6+count || !reflect.DeepEqual(got, want) {
					t.Fatalf("width=%d count=%d service=%t: got %q want %q", width, count, service, got, want)
				}
			}
		}
		// The complete name reaches the exact pane boundary after sanitizing Cf.
		name := strings.Repeat("a", width-31-6-4) + "界\u200eZ"
		current := headerNoticeModel(width, 24, "")
		current.rootOverview = rootOverviewFact{state: factReady, overview: RootOverview{PlatformsKnown: true, AnyPlatformReady: true, Readiness: SetupReadiness{PlatformReady: true}, Platforms: []RootPlatform{{DisplayName: name, Ready: true}}}}
		rows := rootPaneRows(t, current)
		if rows[5] != "    ● "+layoutSafeText(name) || lipgloss.Width(rows[5]) != width-31 {
			t.Fatalf("exact-width vertical name changed: %q", rows)
		}
	}
}

func TestRootOverviewHeadingsAndCompletionStayWithinSemanticSpans(t *testing.T) {
	profiles := []struct {
		name     string
		profile  colorprofile.Profile
		disabled bool
		plain    bool
	}{
		{name: "truecolor", profile: colorprofile.TrueColor},
		{name: "ansi256", profile: colorprofile.ANSI256},
		{name: "ansi", profile: colorprofile.ANSI},
		{name: "ascii", profile: colorprofile.Ascii},
		{name: "notty", profile: colorprofile.NoTTY},
		{name: "color_disabled", profile: colorprofile.TrueColor, disabled: true},
		{name: "plain", profile: colorprofile.TrueColor, plain: true},
		{name: "no_color", profile: colorprofile.Env([]string{"TERM=xterm-256color", "COLORTERM=truecolor", "NO_COLOR=1"})},
	}
	for _, size := range [][2]int{{80, 24}, {96, 28}, {120, 36}, {80, 14}, {96, 14}, {120, 14}} {
		for _, profile := range profiles {
			for _, background := range []struct{ known, dark bool }{{false, true}, {true, true}, {true, false}} {
				for _, scene := range []string{"guide", "service_ready", "service_needed", "account_ready", "both_tasks_ready", "loading", "unavailable"} {
					name := fmt.Sprintf("%dx%d/%s/known=%t/dark=%t/%s", size[0], size[1], profile.name, background.known, background.dark, scene)
					t.Run(name, func(t *testing.T) {
						current := headerNoticeModel(size[0], size[1], "v1.0.1")
						current.rootOverview = rootOverviewFact{state: factReady, overview: rootOverviewFixture(scene == "guide" || scene == "account_ready" || scene == "both_tasks_ready", scene != "service_needed" && scene != "account_ready", scene != "both_tasks_ready", false, false)}
						if scene == "loading" {
							current.rootOverview.state = factLoading
						} else if scene == "unavailable" {
							current.rootOverview.state = factUnknown
						}
						current = updateModel(t, current, tea.ColorProfileMsg{Profile: profile.profile})
						current.backgroundKnown, current.isDark = background.known, background.dark
						if profile.disabled {
							current.colorEnabled = false
						}
						if profile.plain {
							current.plainTextFallback = true
						}
						current.refreshStyles()
						if profile.name == "no_color" && current.styles.colorEnabled {
							t.Fatal("NO_COLOR enabled styling")
						}
						headings := []string{"Platforms", "Other tools", "Feedback", "Updates"}
						if rootHasSetup(current) {
							headings = []string{"Get started"}
						} else if scene == "loading" {
							headings = nil
						}
						assertRootSemanticSpans(t, current, headings)
						// Matching descriptor names remain body values in both branches.
						current.rootOverview.overview.Platforms[0].DisplayName = "Updates"
						current.rootOverview.overview.Platforms[1].DisplayName = "Get started"
						if rootHasSetup(current) {
							current.rootOverview.overview.Platforms[2].DisplayName = "Add an account"
						}
						assertRootSemanticSpans(t, current, headings)
						pane := strings.Join(rootPaneRows(t, current), "\n")
						if scene != "loading" {
							values := []string{"Updates · Get started · OpenCode"}
							if rootHasSetup(current) {
								values = []string{rootStep(current.rootOverview.overview.Platforms[0].Ready, "Updates"), "    ○ Get started", "    ○ Add an account"}
							}
							for _, value := range values {
								if !strings.Contains(pane, value) {
									t.Fatalf("descriptor values or markers changed: %q", pane)
								}
							}
						}
					})
				}
			}
		}
	}
}

func assertRootSemanticSpans(t *testing.T, current model, headings []string) {
	t.Helper()
	var labels []string
	for _, row := range current.rootOverviewRows(current.contextContentWidth(), current.layout.BodyHeight) {
		for _, segment := range row {
			if segment.role == rootHeading {
				labels = append(labels, segment.text)
			}
		}
	}
	if !reflect.DeepEqual(labels, headings) {
		t.Fatalf("semantic headings=%q want=%q", labels, headings)
	}
	active := current.colorEnabled && !current.plainTextFallback
	wantStyle := lipgloss.NewStyle().Bold(active)
	content := current.View().Content
	assertShellFrame(t, content, current.layout.Width, current.layout.Height)
	var pane strings.Builder
	for _, row := range strings.Split(content, "\n")[current.layout.HeaderHeight : current.layout.HeaderHeight+current.layout.BodyHeight] {
		_, right, found := strings.Cut(row, wideSeparatorText)
		if !found {
			t.Fatalf("missing pane separator: %q", row)
		}
		if active && current.colorProfile == colorprofile.TrueColor && current.backgroundKnown {
			// The colored shell separator closes with this existing reset.
			if !strings.HasPrefix(right, "\x1b[m") {
				t.Fatalf("missing shell separator reset: %q", right)
			}
			right = strings.TrimPrefix(right, "\x1b[m")
		}
		pane.WriteString(right)
		pane.WriteByte('\n')
	}
	rendered := pane.String()
	expected := make(map[string]int)
	for _, heading := range headings {
		expected[current.styles.segment(wantStyle, heading)]++
	}
	descriptionStyle := lipgloss.NewStyle()
	completionStyle := lipgloss.NewStyle()
	if active && current.colorProfile == colorprofile.TrueColor && current.backgroundKnown {
		description, completed := "#A8B9D1", "#77D4A8"
		if !current.isDark {
			description, completed = "#4A596F", "#1B714C"
		}
		descriptionStyle = descriptionStyle.Foreground(lipgloss.Color(description))
		completionStyle = completionStyle.Foreground(lipgloss.Color(completed))
	}
	expected[current.styles.segment(descriptionStyle, rootDescription(current.selectedItem()))]++
	if rootHasSetup(current) {
		overview := current.rootOverview.overview
		for _, task := range []struct {
			ready, strike bool
			text          string
		}{
			{overview.Readiness.AccountReady, true, "Add an account"},
			{overview.AnyPlatformReady, false, "Connect a platform"},
			{overview.Readiness.ServiceReady, true, "Set up the service"},
		} {
			if task.ready {
				expected[current.styles.segment(completionStyle.Strikethrough(active && task.strike), "● "+task.text)]++
			}
		}
		for _, platform := range overview.Platforms {
			if platform.Ready {
				expected[current.styles.segment(completionStyle, "● "+layoutSafeText(platform.DisplayName))]++
			}
		}
	}
	for envelope, count := range expected {
		if strings.Count(rendered, envelope) < count || (strings.Contains(envelope, "\x1b") && strings.Count(rendered, envelope) != count) {
			t.Fatalf("missing/extra semantic envelope %q count=%d: %q", envelope, count, rendered)
		}
		// Remove only the expected exact span and reset. RGB components, including
		// 2 and 9, cannot be mistaken for Faint or Strikethrough attributes.
		rendered = strings.Replace(rendered, envelope, stripRenderStyles(envelope), count)
	}
	if strings.Contains(rendered, "\x1b") {
		t.Fatalf("unexpected body/indent/padding style or semantic bleed: %q", rendered)
	}
}

func rootHasSetup(current model) bool {
	overview := current.rootOverview.overview
	return current.rootOverview.state == factReady && !(overview.Readiness.AccountReady && overview.AnyPlatformReady && overview.Readiness.ServiceReady)
}

func TestRootOverviewMissingGroupsRefitWidthAndHeightWithoutEmptySlots(t *testing.T) {
	for _, test := range []struct {
		width, height, rows int
		updates, feedback   bool
	}{
		{80, 8, 8, true, true}, {80, 7, 6, false, true}, {80, 5, 4, false, false},
		{100, 9, 8, true, true}, {101, 9, 9, true, true}, {102, 9, 9, true, true}, {103, 9, 9, true, true}, {101, 8, 6, false, true}, {101, 6, 6, false, true}, {101, 5, 4, false, false},
	} {
		current := headerNoticeModel(test.width, 24, "v1.0.1")
		current.rootOverview = rootOverviewFact{state: factUnknown}
		current.layout.BodyHeight = test.height
		current.layout.HeaderHeight = current.layout.Height - current.layout.FooterHeight - test.height
		rows := rootPaneRows(t, current)
		pane := strings.Join(rows, "\n")
		if len(rows) != test.rows || strings.Contains(pane, "Updates") != test.updates || strings.Contains(pane, "Feedback") != test.feedback || strings.Contains(pane, "Set up in Platforms.") || (!strings.Contains(pane, "Connect OpenAI-compatible tools.") || !strings.Contains(pane, "Create a key in API Keys.")) {
			t.Fatalf("unknown names %+v: %q", test, rows)
		}
		if !strings.HasPrefix(rows[2], "Other tools") {
			t.Fatalf("lone top member left an empty slot: %q", rows)
		}
	}
}

func TestRootOverviewRefitsAtMeasuredColumnBoundariesAfterEachDrop(t *testing.T) {
	for _, test := range []struct {
		pane int
		rows []int
	}{
		{49, []int{10, 8, 6, 4}},
		{62, []int{10, 8, 6, 4}},
		{63, []int{10, 8, 6, 4}},
		{64, []int{10, 8, 6, 4}},
		{65, []int{10, 8, 6, 4}},
		{68, []int{10, 8, 6, 4}},
		{69, []int{10, 8, 6, 4}},
		{70, []int{10, 9, 5, 4}},
		{71, []int{10, 9, 5, 4}},
		{72, []int{9, 9, 5, 4}},
		{73, []int{9, 9, 5, 4}},
		{89, []int{9, 9, 5, 4}},
	} {
		for _, notice := range []string{"", "v1.0.1"} {
			for stage, height := range []int{10, 9, 7, 4} {
				if test.pane < 70 && stage == 1 {
					height = 8
				}
				if test.pane >= 72 && stage == 0 {
					height = 9
				}
				current := headerNoticeModel(test.pane+31, 24, notice)
				current.rootOverview = rootOverviewFact{state: factReady, overview: rootOverviewFixture(true, true, true, false, false)}
				// Exercise the actual shell with an explicit body budget, as in the existing whole-block test.
				current.layout.BodyHeight = height
				current.layout.HeaderHeight = current.layout.Height - current.layout.FooterHeight - height
				rows := rootPaneRows(t, current)
				pane := strings.Join(rows, "\n")
				wantRows := test.rows[stage]
				if stage == 3 {
					measured := 0
					for _, row := range rows {
						measured = max(measured, lipgloss.Width(row))
					}
					if measured != 44 {
						t.Fatalf("only Other tools width=%d want=44", measured)
					}
				}
				wantUpdates := stage == 0 || (test.pane >= 72 && stage == 1)
				wantFeedback := stage < 2
				// Below 70 cells, a seven-row budget retains Platforms in compact six rows.
				if test.pane < 70 && stage == 2 {
					wantRows = 6
				}
				if len(rows) != wantRows || strings.Contains(pane, "Updates") != wantUpdates || strings.Contains(pane, "Feedback") != wantFeedback || strings.Contains(pane, "Set up in Platforms.") != (stage < 3) || !strings.Contains(pane, "Connect OpenAI-compatible tools.") || !strings.Contains(pane, "Create a key in API Keys.") {
					t.Fatalf("pane=%d body=%d stage=%d notice=%q: %q", test.pane, height, stage, notice, rows)
				}
			}
		}
	}
}

func TestRootOverviewMixedCompletionUsesSameReadFactsAndKeepsTaskNamedPlatformsUnstruck(t *testing.T) {
	for _, size := range [][2]int{{80, 14}, {96, 28}, {120, 36}} {
		for _, account := range []bool{false, true} {
			for _, service := range []bool{false, true} {
				for mask := range 8 {
					current := headerNoticeModel(size[0], size[1], "v1.0.1")
					current = updateModel(t, current, tea.ColorProfileMsg{Profile: colorprofile.TrueColor})
					current.backgroundKnown = true
					current.refreshStyles()
					// Header facts deliberately disagree; only this root read owns tasks.
					current.service = serviceFact{state: factReady, status: ServiceStatusRunning}
					if service {
						current.service.status = ServiceStatusNotInstalled
					}
					overview := rootOverviewFixture(account, service, mask&1 != 0, mask&2 != 0, mask&4 != 0)
					if !(account && service && mask != 0) {
						for index, name := range []string{"Add an account", "Set up the service", "Connect a platform"} {
							overview.Platforms[index].DisplayName = name
						}
					}
					message := loadRootOverview(&headerRootOverviewStub{overview: overview}, current.rootOverviewRequest, rootOverviewReadTimeout)().(rootOverviewMessage)
					current = updateModel(t, current, message)
					rows := rootPaneRows(t, current)
					if account && service && mask != 0 {
						if strings.Contains(strings.Join(rows, "\n"), "Get started") || !strings.Contains(strings.Join(rows, "\n"), "Connect OpenAI-compatible tools.") {
							t.Fatalf("any-platform transition failed mask=%d: %q", mask, rows)
						}
						continue
					}
					want := []string{"Connect an account.", "", "Get started", rootStep(account, "Add an account"), rootStep(mask != 0, "Connect a platform")}
					for index, platform := range overview.Platforms {
						want = append(want, "    "+rootStep(mask&(1<<index) != 0, platform.DisplayName))
					}
					want = append(want, rootStep(service, "Set up the service"))
					if !reflect.DeepEqual(rows, want) {
						t.Fatalf("size=%v account=%t service=%t mask=%d: got %q want %q", size, account, service, mask, rows, want)
					}
					assertRootSemanticSpans(t, current, []string{"Get started"})
				}
			}
		}
	}
}
