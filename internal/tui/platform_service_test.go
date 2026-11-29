package tui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

type headerPlatformsStub struct {
	rows          []PlatformRow
	err           error
	calls         int
	mutationCalls int
}

func (reader *headerPlatformsStub) ReadPlatforms(
	context.Context,
) ([]PlatformRow, error) {
	reader.calls++
	return append([]PlatformRow(nil), reader.rows...), reader.err
}

type blockingPlatformsReader struct {
	calls int
}

func (reader *blockingPlatformsReader) ReadPlatforms(
	ctx context.Context,
) ([]PlatformRow, error) {
	reader.calls++
	<-ctx.Done()
	return nil, ctx.Err()
}

func testPlatformRow(
	inspection PlatformInspection,
	presence PlatformPresence,
	endpoint PlatformEndpointStatus,
) PlatformRow {
	return PlatformRow{
		PlatformID:  "test-platform",
		DisplayName: "Test Platform",
		Inspection:  inspection,
		Presence:    presence,
		Endpoint:    endpoint,
	}
}

func TestPlatformsNavigationLoadsImplementedRowsReadOnly(t *testing.T) {
	row := PlatformRow{
		PlatformID:  "hermes",
		DisplayName: "Hermes Agent",
		Inspection:  PlatformInspectionReady,
		Presence:    PlatformPresencePresent,
		Endpoint:    PlatformEndpointVisible,
	}
	reader := &headerPlatformsStub{rows: []PlatformRow{row}}
	current := modelAtSize(96, 28)
	current.header.Platforms = reader
	current.selection = 4

	updated, command := current.Update(keyCode(tea.KeyEnter))
	current = updated.(model)
	if command == nil || current.screen != screenPlatforms ||
		current.platforms.state != platformsLoading {
		t.Fatalf("Platforms did not open loading state: %#v", current)
	}
	current = updateModel(t, current, command().(platformsMessage))
	if current.platforms.state != platformsReady ||
		!reflect.DeepEqual(current.platforms.rows, []PlatformRow{row}) ||
		reader.calls != 1 || reader.mutationCalls != 0 {
		t.Fatalf(
			"platform load=%#v calls=%d mutations=%d",
			current.platforms,
			reader.calls,
			reader.mutationCalls,
		)
	}
	list := strings.Join(current.contextPresentation().lines, "\n")
	if !strings.Contains(list, "Hermes Agent · Connected") ||
		strings.Contains(list, "Platform ID:") ||
		strings.Contains(list, "Requests:") ||
		strings.Contains(list, "Actions") {
		t.Fatalf("platform list did not keep detail facts separate: %q", list)
	}
	if !strings.Contains(platformServiceFooter(current), "Enter") {
		t.Fatal("platform list footer did not advertise details")
	}
	updated, command = current.Update(keyCode(tea.KeyEnter))
	current = updated.(model)
	if command != nil || current.screen != screenPlatformDetail ||
		current.platformFlow != platformFlowDetail ||
		reader.mutationCalls != 0 {
		t.Fatal("platform list did not open detail")
	}
	detail := strings.Join(current.contextPresentation().lines, "\n")
	for _, text := range []string{
		"Platform ID: hermes",
		"Configuration: Present",
		"Endpoint: Visible",
		"Actions",
		"Remove",
	} {
		if !strings.Contains(detail, text) {
			t.Fatalf("platform detail missing %q: %q", text, detail)
		}
	}
	updated, command = current.Update(keyCode(tea.KeyEnter))
	current = updated.(model)
	if command == nil || current.platformFlow != platformFlowInspecting ||
		reader.mutationCalls != 0 {
		t.Fatal("working platform action did not begin with inspect")
	}
	footer := platformServiceFooter(current)
	if !strings.Contains(footer, "ctrl+c") {
		t.Fatalf("platform footer did not advertise interrupt: %q", footer)
	}
	current = modelAtSize(96, 28)
	current.selection = 4
	current.screen = screenPlatformDetail
	current.platforms = platformsFact{state: platformsReady, rows: []PlatformRow{row}}
	current = updateModel(t, current, keyCode(tea.KeyEscape))
	if current.screen != screenPlatforms || current.selection != 4 {
		t.Fatalf(
			"platform detail Esc = screen:%d selection:%d",
			current.screen,
			current.selection,
		)
	}
	current = updateModel(t, current, keyCode(tea.KeyEscape))
	if current.screen != screenRoot || current.selection != 4 {
		t.Fatalf(
			"platform list Esc = screen:%d selection:%d",
			current.screen,
			current.selection,
		)
	}
}

func TestPlatformLoadingAcceptsMissingOptionalIdentityCapability(t *testing.T) {
	row := PlatformRow{
		PlatformID:  "capability-optional-platform",
		DisplayName: "Capability Optional Platform",
		Inspection:  PlatformInspectionReady,
		Presence:    PlatformPresenceAbsent,
		Endpoint:    PlatformEndpointAbsent,
	}
	reader := &headerPlatformsStub{rows: []PlatformRow{row}}
	message, ok := loadPlatforms(reader, time.Second)().(platformsMessage)
	if !ok || !message.ok || !reflect.DeepEqual(message.rows, []PlatformRow{row}) ||
		reader.calls != 1 {
		t.Fatalf("capability-optional platform load = %#v ok=%v calls=%d", message, ok, reader.calls)
	}
}

func TestPlatformActionMatrixIsStateAwareAndWorking(t *testing.T) {
	tests := []struct {
		name    string
		row     PlatformRow
		actions []string
		status  string
	}{
		{
			name: "endpoint absent",
			row: testPlatformRow(
				PlatformInspectionReady,
				PlatformPresenceAbsent,
				PlatformEndpointAbsent,
			),
			actions: []string{"Setup"},
			status:  "Endpoint: Absent",
		},
		{
			name: "visible",
			row: testPlatformRow(
				PlatformInspectionReady,
				PlatformPresencePresent,
				PlatformEndpointVisible,
			),
			actions: []string{"Remove"},
			status:  "Endpoint: Visible",
		},
		{
			name: "visible pending models",
			row: PlatformRow{
				PlatformID:  "test-platform",
				DisplayName: "Test Platform",
				Inspection:  PlatformInspectionReady,
				Presence:    PlatformPresencePresent,
				Endpoint:    PlatformEndpointVisible,
				ModelList:   "pending",
			},
			actions: []string{"Repair", "Remove"},
			status:  "Endpoint: Visible",
		},
		{
			name: "visible action_required models",
			row: PlatformRow{
				PlatformID:      "openclaw",
				DisplayName:     "OpenClaw",
				Inspection:      PlatformInspectionReady,
				Presence:        PlatformPresencePresent,
				Endpoint:        PlatformEndpointVisible,
				ModelList:       "action_required",
				ModelListReason: "openclaw_cli_unavailable",
			},
			actions: []string{"Repair", "Remove"},
			status:  "Endpoint: Visible",
		},
		{
			name: "visible current models",
			row: PlatformRow{
				PlatformID:  "test-platform",
				DisplayName: "Test Platform",
				Inspection:  PlatformInspectionReady,
				Presence:    PlatformPresencePresent,
				Endpoint:    PlatformEndpointVisible,
				ModelList:   "current",
			},
			actions: []string{"Remove"},
			status:  "Endpoint: Visible",
		},
		{
			name: "visible unavailable models",
			row: PlatformRow{
				PlatformID:  "test-platform",
				DisplayName: "Test Platform",
				Inspection:  PlatformInspectionReady,
				Presence:    PlatformPresencePresent,
				Endpoint:    PlatformEndpointVisible,
				ModelList:   "unavailable",
			},
			actions: []string{"Remove"},
			status:  "Endpoint: Visible",
		},
		{
			name: "visible blocked models",
			row: PlatformRow{
				PlatformID:  "test-platform",
				DisplayName: "Test Platform",
				Inspection:  PlatformInspectionReady,
				Presence:    PlatformPresencePresent,
				Endpoint:    PlatformEndpointVisible,
				ModelList:   "blocked",
			},
			actions: []string{"Remove"},
			status:  "Endpoint: Visible",
		},
		{
			name: "visible not_connected models",
			row: PlatformRow{
				PlatformID:  "test-platform",
				DisplayName: "Test Platform",
				Inspection:  PlatformInspectionReady,
				Presence:    PlatformPresencePresent,
				Endpoint:    PlatformEndpointVisible,
				ModelList:   "not_connected",
			},
			actions: []string{"Remove"},
			status:  "Endpoint: Visible",
		},
		{
			name: "misconfigured",
			row: testPlatformRow(
				PlatformInspectionReady,
				PlatformPresencePresent,
				PlatformEndpointMisconfigured,
			),
			actions: []string{"Repair", "Remove"},
			status:  "Endpoint: Misconfigured",
		},
		{
			name: "inspect failure",
			row: PlatformRow{
				PlatformID:  "test-platform",
				DisplayName: "Test Platform",
				Inspection:  PlatformInspectionUnavailable,
			},
			actions: []string{"Retry", "Diagnostics"},
			status:  "Inspect status: Could not be read.",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			items := platformActions(test.row)
			got := make([]string, len(items))
			for index := range items {
				got[index] = items[index].label
			}
			if !reflect.DeepEqual(got, test.actions) {
				t.Fatalf("actions = %v, want %v", got, test.actions)
			}
			presentation := platformDetailPresentation(
				platformsFact{state: platformsReady, rows: []PlatformRow{test.row}},
				0,
				0,
			)
			rendered := strings.Join(presentation.lines, "\n")
			if !strings.Contains(rendered, test.status) ||
				presentation.selectedLine == nil ||
				*presentation.selectedLine < 1 {
				t.Fatalf("platform presentation = %#v", presentation)
			}
			for _, action := range test.actions {
				if !strings.Contains(rendered, action) ||
					strings.Contains(rendered, action+" — Disabled:") {
					t.Fatalf("action %q was not working: %q", action, rendered)
				}
			}
		})
	}
}

func TestPlatformPresentationsOmitHostFallback(t *testing.T) {
	row := testPlatformRow(PlatformInspectionReady, PlatformPresencePresent, PlatformEndpointVisible)
	for _, presentation := range []contextPresentation{
		platformDetailPresentation(platformsFact{state: platformsReady, rows: []PlatformRow{row}}, 0, 0),
		platformResultPresentation(PlatformActionChanged, row),
	} {
		text := strings.Join(presentation.lines, "\n")
		for _, forbidden := range []string{"Requests:", "host fallback", "No bypass detected", "May bypass w8ro"} {
			if strings.Contains(text, forbidden) {
				t.Fatalf("presentation leaked %q: %q", forbidden, text)
			}
		}
	}
}

func TestServiceScreenUsesStateAwareWorkingActionMatrix(t *testing.T) {
	for _, test := range []struct {
		status  ServiceStatus
		actions []ServiceAction
		text    string
	}{
		{
			ServiceStatusNotInstalled,
			[]ServiceAction{ServiceActionInstall},
			"Status: Not installed",
		},
		{
			ServiceStatusInstalledNotRunning,
			[]ServiceAction{ServiceActionStart, ServiceActionUninstall},
			"Status: Installed · Not running",
		},
		{
			ServiceStatusInstalledNotLoaded,
			[]ServiceAction{ServiceActionStart, ServiceActionUninstall},
			"Status: Installed · Not loaded",
		},
		{
			ServiceStatusRunning,
			[]ServiceAction{
				ServiceActionStop,
				ServiceActionRestart,
				ServiceActionUninstall,
			},
			"Status: Running",
		},
	} {
		t.Run(test.text, func(t *testing.T) {
			service := &headerServiceStub{status: test.status}
			current := modelAtSize(96, 28)
			current.header.Service = service
			current.service = serviceFact{
				state:  factReady,
				status: ServiceStatusNotInstalled,
			}
			current.selection = 6
			updated, command := current.Update(keyCode(tea.KeyEnter))
			current = updated.(model)
			if command == nil || current.screen != screenService ||
				current.service.state != factLoading || service.calls != 0 {
				t.Fatalf("Service loading state = %#v calls=%d", current.service, service.calls)
			}
			current = updateModel(t, current, command().(serviceFactMessage))
			if current.service.state != factReady ||
				current.service.status != test.status ||
				service.calls != 1 || service.mutationCalls != 0 {
				t.Fatalf(
					"Service fact = %#v calls=%d mutations=%d",
					current.service,
					service.calls,
					service.mutationCalls,
				)
			}
			presentation := servicePresentation(current.service, 0)
			rendered := strings.Join(presentation.lines, "\n")
			actions := serviceActions(current.service)
			got := make([]ServiceAction, len(actions))
			for index := range actions {
				got[index] = actions[index].action
			}
			if !strings.Contains(rendered, test.text) ||
				!reflect.DeepEqual(got, test.actions) ||
				presentation.selectedLine == nil {
				t.Fatalf("service presentation = %#v", presentation)
			}
			for _, action := range actions {
				if !strings.Contains(rendered, action.label) ||
					strings.Contains(rendered, action.label+" — Disabled:") {
					t.Fatalf("service action %q was not working: %q", action.label, rendered)
				}
			}
			if !strings.Contains(platformServiceFooter(current), "Enter") {
				t.Fatal("service footer did not advertise the working action")
			}
			updated, command = current.Update(keyCode(tea.KeyEnter))
			current = updated.(model)
			if command != nil || current.serviceFlow != serviceFlowPlan ||
				service.mutationCalls != 0 {
				t.Fatal("working service action did not open its plan")
			}
		})
	}
}

func TestPlatformAndServiceLoadingUnavailableAndActualStatesAreDistinct(t *testing.T) {
	platformReady := testPlatformRow(
		PlatformInspectionReady,
		PlatformPresencePresent,
		PlatformEndpointVisible,
	)
	platformStates := []struct {
		fact platformsFact
		text string
	}{
		{platformsFact{state: platformsLoading}, "Loading platform status…"},
		{platformsFact{state: platformsUnavailable}, "Platforms could not be read."},
		{
			platformsFact{state: platformsReady, rows: []PlatformRow{platformReady}},
			"Test Platform · Connected",
		},
	}
	for _, state := range platformStates {
		rendered := strings.Join(
			platformsPresentation(state.fact, 0, 80).lines,
			"\n",
		)
		if !strings.Contains(rendered, state.text) {
			t.Fatalf("platform state %d = %q", state.fact.state, rendered)
		}
	}

	serviceStates := []struct {
		fact serviceFact
		text string
	}{
		{serviceFact{state: factLoading}, "Loading service status…"},
		{serviceFact{state: factUnknown}, "Service status could not be read."},
		{
			serviceFact{state: factReady, status: ServiceStatusRunning},
			"Status: Running",
		},
	}
	for _, state := range serviceStates {
		rendered := strings.Join(servicePresentation(state.fact, 0).lines, "\n")
		if !strings.Contains(rendered, state.text) {
			t.Fatalf("service state %d = %q", state.fact.state, rendered)
		}
	}
	actions := serviceActions(serviceFact{state: factUnknown})
	if len(actions) != 2 ||
		actions[0].action != ServiceActionRetry ||
		actions[1].action != ServiceActionDiagnostics {
		t.Fatalf("unknown service actions = %v", actions)
	}
	unknown := strings.Join(
		servicePresentation(serviceFact{state: factUnknown}, 0).lines,
		"\n",
	)
	for _, action := range []string{"Retry", "Diagnostics"} {
		if !strings.Contains(unknown, action) ||
			strings.Contains(unknown, action+" — Disabled:") {
			t.Fatalf("unknown service action %q was not working: %q", action, unknown)
		}
	}
}

func TestPlatformsListMeasuresColumnsAcrossTheVisibleScreen(t *testing.T) {
	short := testPlatformRow(
		PlatformInspectionReady,
		PlatformPresencePresent,
		PlatformEndpointVisible,
	)
	short.DisplayName = "P"
	long := testPlatformRow(
		PlatformInspectionUnavailable,
		0,
		0,
	)
	long.PlatformID = "another-platform"
	long.DisplayName = "A much longer platform name"
	rows := []PlatformRow{short, long}
	wide := platformsPresentation(
		platformsFact{state: platformsReady, rows: rows},
		0,
		100,
	).lines
	assertAlignedColumnStarts(t, wide)

	for _, width := range []int{52, 24} {
		lines := platformsPresentation(
			platformsFact{state: platformsReady, rows: rows},
			0,
			width,
		).lines
		for _, line := range lines {
			if got := lipgloss.Width(line); got > width {
				t.Fatalf("platform line width = %d, want <= %d: %q", got, width, line)
			}
		}
	}
}

func TestPlatformLoadIsBoundedAndRedactsGatewayKeyAndInternalDetails(t *testing.T) {
	blocked := &blockingPlatformsReader{}
	if message := loadPlatforms(
		blocked,
		time.Millisecond,
	)().(platformsMessage); message.ok {
		t.Fatal("timed-out platform read reported success")
	}
	if blocked.calls != 1 {
		t.Fatalf("bounded platform reads = %d", blocked.calls)
	}

	reader := &headerPlatformsStub{err: errors.New(
		"SENTINEL_PLATFORM_GATEWAY_KEY /private/.hermes/config.yaml " +
			"provider-body system-command-output",
	)}
	message := loadPlatforms(reader, time.Second)().(platformsMessage)
	current := modelAtSize(96, 28)
	current.screen = screenPlatforms
	current.platforms = platformsFact{state: platformsLoading}
	current = updateModel(t, current, message)
	rendered := current.View().Content
	for _, forbidden := range []string{
		"SENTINEL_PLATFORM_GATEWAY_KEY",
		"/private/",
		"provider-body",
		"system-command-output",
	} {
		if strings.Contains(rendered, forbidden) {
			t.Fatalf("platform read leaked %q: %q", forbidden, rendered)
		}
	}
	if reader.calls != 1 || reader.mutationCalls != 0 {
		t.Fatalf("platform reads=%d mutations=%d", reader.calls, reader.mutationCalls)
	}
}

func TestPlatformsPresentationOwnsNoPlatformIDRule(t *testing.T) {
	for _, name := range []string{
		"platform_service.go", "platform_actions.go", "model.go", "interaction.go",
	} {
		content, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		for _, forbidden := range []string{
			"\"hermes\"",
			"PlatformID ==",
			"switch row.PlatformID",
			"case \"hermes\"",
		} {
			if strings.Contains(string(content), forbidden) {
				t.Fatalf("%s contains platform policy token %q", name, forbidden)
			}
		}
	}
}

func TestPlatformsAndServiceSizeMatrixScrollAndHelpRemainBounded(t *testing.T) {
	row := testPlatformRow(
		PlatformInspectionReady,
		PlatformPresencePresent,
		PlatformEndpointMisconfigured,
	)
	for _, size := range [][2]int{
		{120, 36}, {96, 28}, {72, 20}, {54, 14}, {40, 12},
	} {
		for _, profile := range []byte{0, 2, 1} {
			for _, configure := range []func(*model){
				func(current *model) {
					current.screen = screenPlatforms
					current.platforms = platformsFact{
						state: platformsReady,
						rows:  []PlatformRow{row},
					}
				},
				func(current *model) {
					current.screen = screenPlatformDetail
					current.platforms = platformsFact{
						state: platformsReady,
						rows:  []PlatformRow{row},
					}
				},
				func(current *model) {
					current.screen = screenService
					current.service = serviceFact{
						state:  factReady,
						status: ServiceStatusRunning,
					}
				},
			} {
				current := modelAtSize(size[0], size[1])
				current = updateModel(t, current, colorProfileMessage(t, profile))
				configure(&current)
				current.contextOffset = 8
				current = current.normalized()
				assertShellFrame(t, current.View().Content, size[0], size[1])
				if current.layout.Mode != layoutTooSmall {
					help := updateModel(t, current, keyText("?"))
					help.contextOffset = 3
					help = help.normalized()
					assertShellFrame(t, help.View().Content, size[0], size[1])
				}
			}
		}
	}
}

func platformServiceFooter(current model) string {
	return stripRenderStyles(renderFooter(
		current.keyHints(current.contextViewport().Scrollable),
		current.layout.Width,
		current.styles,
	))
}

func TestPlatformDetailPresentationGating(t *testing.T) {
	for _, row := range []PlatformRow{
		{
			PlatformID:  "openclaw",
			DisplayName: "OpenClaw",
			Inspection:  PlatformInspectionReady,
			Presence:    PlatformPresenceAbsent,
			Endpoint:    PlatformEndpointAbsent,
		},
		{
			PlatformID:  "hermes",
			DisplayName: "Hermes Agent",
			Inspection:  PlatformInspectionReady,
			Presence:    PlatformPresencePresent,
			Endpoint:    PlatformEndpointVisible,
		},
	} {
		pres := platformDetailPresentation(platformsFact{
			state: platformsReady,
			rows:  []PlatformRow{row},
		}, 0, 0)
		text := strings.Join(pres.lines, "\n")
		if strings.Contains(text, "Requests:") || strings.Contains(text, "Identity:") {
			t.Fatalf("%s leaked removed detail line: %q", row.PlatformID, text)
		}
		if !strings.Contains(text, "Configuration: "+platformPresenceText(row.Presence)) ||
			!strings.Contains(text, "Endpoint: "+platformEndpointText(row.Endpoint)) {
			t.Fatalf("%s missing presence/endpoint lines: %q", row.PlatformID, text)
		}
	}
}

func TestPlatformModelListStatusVisibleAndClosed(t *testing.T) {
	labels := map[string]string{
		"current": "Up to date", "pending": "Pending", "blocked": "Blocked",
		"unavailable": "Unavailable", "not_connected": "Not connected",
	}
	for _, status := range []string{"current", "pending", "blocked", "unavailable", "not_connected"} {
		row := testPlatformRow(PlatformInspectionReady, PlatformPresencePresent, PlatformEndpointVisible)
		row.ModelList = status
		if !row.valid() {
			t.Fatalf("invalid %s", status)
		}
		presentation := platformDetailPresentation(platformsFact{state: platformsReady, rows: []PlatformRow{row}}, 0, 0)
		found := false
		for _, line := range presentation.lines {
			if strings.Contains(line, "Model list: "+labels[status]) {
				found = true
			}
		}
		if !found {
			t.Fatalf("status %s absent", status)
		}
		row.ModelList = "SENTINEL_PRIVATE"
		if row.valid() {
			t.Fatal("arbitrary status accepted")
		}
	}
}

func TestPlatformModelListActionRequiredShowsRepair(t *testing.T) {
	row := testPlatformRow(PlatformInspectionReady, PlatformPresencePresent, PlatformEndpointVisible)
	row.PlatformID = "openclaw"
	row.ModelList = "action_required"
	row.ModelListReason = "openclaw_cli_unavailable"
	if !row.valid() {
		t.Fatal("action-required row rejected")
	}
	presentation := platformDetailPresentation(platformsFact{state: platformsReady, rows: []PlatformRow{row}}, 0, 0)
	text := strings.Join(presentation.lines, "\n")
	for _, want := range []string{"Model list: Needs repair", "Reason: The platform command is unavailable. (openclaw_cli_unavailable)", "Run: w8ro platform repair openclaw"} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q in %q", want, text)
		}
	}
	actions := platformActions(row)
	if len(actions) != 2 || actions[0].action != PlatformActionRepair || actions[1].action != PlatformActionRemove {
		t.Fatalf("visible action_required actions = %v, want [Repair Remove]", actions)
	}
	if presentation.selectedLine == nil || presentation.lines[*presentation.selectedLine] != "Repair" {
		t.Fatalf("selected action = %#v, want Repair", presentation)
	}
	row.ModelListReason = ""
	if row.valid() {
		t.Fatal("missing reason accepted")
	}
	row.ModelList = "current"
	row.ModelListReason = "openclaw_cli_unavailable"
	if row.valid() {
		t.Fatal("reason without action-required accepted")
	}
}

func TestPlatformActionReasonsRejectUnknownAndInvalidRemovalReason(t *testing.T) {
	for _, field := range []string{"connected", "disconnected", "model"} {
		row := testPlatformRow(PlatformInspectionReady, PlatformPresencePresent, PlatformEndpointVisible)
		switch field {
		case "connected":
			row.ConnectedActionReason = "SENTINEL_PRIVATE_KEY /private/config"
		case "disconnected":
			row.DisconnectedActionReason = "SENTINEL_PRIVATE_KEY /private/config"
		case "model":
			row.ModelList = "action_required"
			row.ModelListReason = "SENTINEL_PRIVATE_KEY /private/config"
		}
		if row.valid() {
			t.Fatal("unbounded reason accepted")
		}
	}
	row := testPlatformRow(PlatformInspectionReady, PlatformPresencePresent, PlatformEndpointVisible)
	row.DisconnectedActionReason = "models_unavailable"
	if row.valid() {
		t.Fatal("model availability blocked removal")
	}
	row.DisconnectedActionReason = ""
	row.Inspection = PlatformInspectionUnavailable
	row.Presence = 0
	row.Endpoint = 0

	row.ConnectedActionReason = "models_unavailable"
	if row.valid() {
		t.Fatal("unavailable inspection carried action facts")
	}
}

type capturingPlatformsReader struct {
	rows       []PlatformRow
	err        error
	calls      int
	ctx        context.Context
	deadline   time.Time
	hasDead    bool
	errInRead  error
	returnRows bool
}

func (reader *capturingPlatformsReader) ReadPlatforms(ctx context.Context) ([]PlatformRow, error) {
	reader.calls++
	reader.ctx = ctx
	reader.deadline, reader.hasDead = ctx.Deadline()
	reader.errInRead = ctx.Err()
	if reader.returnRows {
		return reader.rows, reader.err
	}
	return nil, reader.err
}

func TestLoadPlatformsContract(t *testing.T) {
	validA := testPlatformRow(PlatformInspectionReady, PlatformPresenceAbsent, PlatformEndpointAbsent)
	validA.PlatformID = "plat-a"
	validB := testPlatformRow(PlatformInspectionReady, PlatformPresencePresent, PlatformEndpointVisible)
	validB.PlatformID = "plat-b"
	validC := testPlatformRow(PlatformInspectionUnavailable, 0, 0)
	validC.PlatformID = "plat-c"
	invalid := PlatformRow{PlatformID: "", DisplayName: "Broken"}

	t.Run("nil_reader_and_non_positive_timeout", func(t *testing.T) {
		var typedNil *capturingPlatformsReader
		for _, tc := range []struct {
			name    string
			reader  PlatformsReader
			timeout time.Duration
		}{
			{"untyped_nil", nil, time.Second},
			{"typed_nil", typedNil, time.Second},
			{"zero_timeout", &capturingPlatformsReader{rows: []PlatformRow{validA}, returnRows: true}, 0},
			{"negative_timeout", &capturingPlatformsReader{rows: []PlatformRow{validA}, returnRows: true}, -time.Second},
		} {
			t.Run(tc.name, func(t *testing.T) {
				msg := loadPlatforms(tc.reader, tc.timeout)()
				got, ok := msg.(platformsMessage)
				if !ok || got.ok || got.rows != nil {
					t.Fatalf("got %#v (type %T), want zero platformsMessage", msg, msg)
				}
				if r, isStub := tc.reader.(*capturingPlatformsReader); isStub && r != nil && r.calls != 0 {
					t.Fatalf("reader was called %d times, want 0", r.calls)
				}
			})
		}
	})

	t.Run("read_error_even_with_rows", func(t *testing.T) {
		reader := &capturingPlatformsReader{
			rows:       []PlatformRow{validA},
			err:        errors.New("boom"),
			returnRows: true,
		}
		got := loadPlatforms(reader, time.Second)().(platformsMessage)
		if got.ok || got.rows != nil || reader.calls != 1 {
			t.Fatalf("got %#v calls=%d, want zero platformsMessage", got, reader.calls)
		}
		if !errors.Is(reader.ctx.Err(), context.Canceled) {
			t.Fatalf("context not canceled on error return: %v", reader.ctx.Err())
		}
	})

	t.Run("invalid_rows_rejected_at_any_index", func(t *testing.T) {
		for _, badIdx := range []int{0, 1, 2} {
			rows := []PlatformRow{validA, validB, validC}
			rows[badIdx] = invalid
			reader := &capturingPlatformsReader{rows: rows, returnRows: true}
			got := loadPlatforms(reader, time.Second)().(platformsMessage)
			if got.ok || got.rows != nil {
				t.Fatalf("badIdx=%d: got %#v, want zero platformsMessage", badIdx, got)
			}
			if !errors.Is(reader.ctx.Err(), context.Canceled) {
				t.Fatalf("badIdx=%d: context not canceled on return: %v", badIdx, reader.ctx.Err())
			}
		}
	})

	t.Run("empty_nil_and_empty_slice", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			rows []PlatformRow
		}{
			{"nil_slice", nil},
			{"empty_slice", []PlatformRow{}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				reader := &capturingPlatformsReader{rows: tc.rows, returnRows: true}
				got := loadPlatforms(reader, time.Second)().(platformsMessage)
				if !got.ok || len(got.rows) != 0 {
					t.Fatalf("got %#v, want ok=true with 0 rows", got)
				}
			})
		}
	})

	t.Run("valid_rows_copy_isolation_and_context_lifecycle", func(t *testing.T) {
		reader := &capturingPlatformsReader{
			rows:       []PlatformRow{validA, validB},
			returnRows: true,
		}
		timeout := 2 * time.Second
		before := time.Now()
		raw := loadPlatforms(reader, timeout)()
		after := time.Now()

		got, ok := raw.(platformsMessage)
		if !ok || !got.ok || !reflect.DeepEqual(got.rows, []PlatformRow{validA, validB}) {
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

		reader.rows[0].PlatformID = "mutated-source"
		if got.rows[0].PlatformID != "plat-a" {
			t.Fatalf("mutating source slice affected message rows: %q", got.rows[0].PlatformID)
		}
		got.rows[1].PlatformID = "mutated-msg"
		if reader.rows[1].PlatformID != "plat-b" {
			t.Fatalf("mutating message rows affected source slice: %q", reader.rows[1].PlatformID)
		}
	})
}

func TestUpdatePlatformsKeySelectionContract(t *testing.T) {
	makeRows := func(n int) []PlatformRow {
		rows := make([]PlatformRow, n)
		for i := range rows {
			row := testPlatformRow(PlatformInspectionReady, PlatformPresencePresent, PlatformEndpointVisible)
			row.PlatformID = fmt.Sprintf("plat-%02d", i)
			row.DisplayName = fmt.Sprintf("Platform %02d", i)
			rows[i] = row
		}
		return rows
	}

	t.Run("all_keys_across_start_middle_end", func(t *testing.T) {
		rows := makeRows(30)
		base := modelAtSize(54, 14)
		base.screen = screenPlatforms
		base.platforms = platformsFact{state: platformsReady, rows: rows}
		if got := base.contextHeight(); got != 8 {
			t.Fatalf("assumed contextHeight = %d, want 8", got)
		}

		for _, tc := range []struct {
			name    string
			start   int
			msg     tea.KeyPressMsg
			wantSel int
		}{
			{"start_up", 0, keyCode(tea.KeyUp), 0},
			{"start_w", 0, keyText("w"), 0},
			{"start_down", 0, keyCode(tea.KeyDown), 1},
			{"start_s", 0, keyText("s"), 1},
			{"start_pgup", 0, keyCode(tea.KeyPgUp), 0},
			{"start_pgdown", 0, keyCode(tea.KeyPgDown), 8},
			{"start_home", 0, keyCode(tea.KeyHome), 0},
			{"start_end", 0, keyCode(tea.KeyEnd), 29},
			{"mid_up", 12, keyCode(tea.KeyUp), 11},
			{"mid_w", 12, keyText("w"), 11},
			{"mid_down", 12, keyCode(tea.KeyDown), 13},
			{"mid_s", 12, keyText("s"), 13},
			{"mid_pgup", 12, keyCode(tea.KeyPgUp), 4},
			{"mid_pgdown", 12, keyCode(tea.KeyPgDown), 20},
			{"mid_home", 12, keyCode(tea.KeyHome), 0},
			{"mid_end", 12, keyCode(tea.KeyEnd), 29},
			{"end_up", 29, keyCode(tea.KeyUp), 28},
			{"end_w", 29, keyText("w"), 28},
			{"end_down", 29, keyCode(tea.KeyDown), 29},
			{"end_s", 29, keyText("s"), 29},
			{"end_pgup", 29, keyCode(tea.KeyPgUp), 21},
			{"end_pgdown", 29, keyCode(tea.KeyPgDown), 29},
			{"end_home", 29, keyCode(tea.KeyHome), 0},
			{"end_end", 29, keyCode(tea.KeyEnd), 29},
		} {
			t.Run(tc.name, func(t *testing.T) {
				m := base
				m.platformSelection = tc.start
				next, cmd := m.updatePlatformsKey(tc.msg)
				got := next.(model)
				if cmd != nil || got.platformSelection != tc.wantSel {
					t.Fatalf("sel=%d cmd=%v, want sel=%d cmd=nil", got.platformSelection, cmd, tc.wantSel)
				}
			})
		}
	})

	t.Run("single_row_and_empty_clamp", func(t *testing.T) {
		m := modelAtSize(54, 14)
		m.screen = screenPlatforms
		m.platforms = platformsFact{state: platformsReady, rows: makeRows(1)}
		for _, msg := range []tea.KeyPressMsg{
			keyCode(tea.KeyUp), keyText("w"), keyCode(tea.KeyDown), keyText("s"),
			keyCode(tea.KeyPgUp), keyCode(tea.KeyPgDown), keyCode(tea.KeyHome), keyCode(tea.KeyEnd),
		} {
			next, cmd := m.updatePlatformsKey(msg)
			if cmd != nil || next.(model).platformSelection != 0 {
				t.Fatalf("single row %v -> sel=%d cmd=%v", msg, next.(model).platformSelection, cmd)
			}
		}

		mEmpty := modelAtSize(54, 14)
		mEmpty.screen = screenPlatforms
		mEmpty.platforms = platformsFact{state: platformsReady}
		next, cmd := mEmpty.updatePlatformsKey(keyCode(tea.KeyDown))
		if cmd != nil || next.(model).platformSelection != 0 || next.(model).contextOffset != 0 {
			t.Fatalf("empty list sel=%d offset=%d", next.(model).platformSelection, next.(model).contextOffset)
		}

		mClamp := modelAtSize(54, 14)
		mClamp.screen = screenPlatforms
		mClamp.platforms = platformsFact{state: platformsReady, rows: makeRows(5)}
		mClamp.platformSelection = -4
		nextLow, _ := mClamp.updatePlatformsKey(keyCode(tea.KeyUp))
		if nextLow.(model).platformSelection != 0 {
			t.Fatalf("low clamp = %d, want 0", nextLow.(model).platformSelection)
		}
		mClamp.platformSelection = 99
		nextHigh, _ := mClamp.updatePlatformsKey(keyCode(tea.KeyDown))
		if nextHigh.(model).platformSelection != 4 {
			t.Fatalf("high clamp = %d, want 4", nextHigh.(model).platformSelection)
		}
	})

	t.Run("page_height_zero_one_and_large", func(t *testing.T) {
		rows := makeRows(10)
		mZero := modelAtSize(96, 28)
		mZero.screen = screenPlatforms
		mZero.platforms = platformsFact{state: platformsReady, rows: rows}
		mZero.layout.BodyHeight = 1 // contextHeight() == 0
		mZero.platformSelection = 2
		if got := mZero.contextHeight(); got != 0 {
			t.Fatalf("got height %d, want 0", got)
		}
		nextDown, _ := mZero.updatePlatformsKey(keyCode(tea.KeyPgDown))
		if nextDown.(model).platformSelection != 3 {
			t.Fatalf("height=0 PgDown = %d, want 3", nextDown.(model).platformSelection)
		}
		nextUp, _ := mZero.updatePlatformsKey(keyCode(tea.KeyPgUp))
		if nextUp.(model).platformSelection != 1 {
			t.Fatalf("height=0 PgUp = %d, want 1", nextUp.(model).platformSelection)
		}

		mOne := mZero
		mOne.layout.BodyHeight = 2 // contextHeight() == 1
		if got := mOne.contextHeight(); got != 1 {
			t.Fatalf("got height %d, want 1", got)
		}
		nextDown, _ = mOne.updatePlatformsKey(keyCode(tea.KeyPgDown))
		if nextDown.(model).platformSelection != 3 {
			t.Fatalf("height=1 PgDown = %d, want 3", nextDown.(model).platformSelection)
		}
		nextUp, _ = mOne.updatePlatformsKey(keyCode(tea.KeyPgUp))
		if nextUp.(model).platformSelection != 1 {
			t.Fatalf("height=1 PgUp = %d, want 1", nextUp.(model).platformSelection)
		}

		mLarge := modelAtSize(96, 28)
		mLarge.screen = screenPlatforms
		mLarge.platforms = platformsFact{state: platformsReady, rows: rows}
		mLarge.platformSelection = 4
		nextDown, _ = mLarge.updatePlatformsKey(keyCode(tea.KeyPgDown))
		if nextDown.(model).platformSelection != 9 {
			t.Fatalf("large PgDown = %d, want 9", nextDown.(model).platformSelection)
		}
		nextUp, _ = mLarge.updatePlatformsKey(keyCode(tea.KeyPgUp))
		if nextUp.(model).platformSelection != 0 {
			t.Fatalf("large PgUp = %d, want 0", nextUp.(model).platformSelection)
		}
	})

	t.Run("unchanged_selection_skips_ensure_visible_and_unknown_key_skips_normalize", func(t *testing.T) {
		rows := makeRows(30)
		m := modelAtSize(54, 14)
		m.screen = screenPlatforms
		m.platforms = platformsFact{state: platformsReady, rows: rows}
		m.platformSelection = 0
		m.contextOffset = 5
		stillTop, cmd := m.updatePlatformsKey(keyCode(tea.KeyUp))
		if cmd != nil || stillTop.(model).platformSelection != 0 || stillTop.(model).contextOffset != 5 {
			t.Fatalf("unchanged top called ensureVisible: sel=%d offset=%d", stillTop.(model).platformSelection, stillTop.(model).contextOffset)
		}

		mMoved := m
		mMoved.platformSelection = 1
		mMoved.contextOffset = 5
		movedTop, _ := mMoved.updatePlatformsKey(keyCode(tea.KeyUp))
		if movedTop.(model).platformSelection != 0 || movedTop.(model).contextOffset != 0 {
			t.Fatalf("changed top did not call ensureVisible: sel=%d offset=%d", movedTop.(model).platformSelection, movedTop.(model).contextOffset)
		}

		mEnd := m
		mEnd.platformSelection = 29
		mEnd.contextOffset = 5
		stillEnd, _ := mEnd.updatePlatformsKey(keyCode(tea.KeyDown))
		if stillEnd.(model).platformSelection != 29 || stillEnd.(model).contextOffset != 5 {
			t.Fatalf("unchanged end called ensureVisible: sel=%d offset=%d", stillEnd.(model).platformSelection, stillEnd.(model).contextOffset)
		}

		mUnrec := modelAtSize(96, 28)
		mUnrec.screen = screenPlatforms
		mUnrec.platforms = platformsFact{state: platformsReady, rows: makeRows(2)}
		mUnrec.selection = 99
		mUnrec.focus = focusRail
		mUnrec.contextOffset = 7
		unrec, cmd := mUnrec.updatePlatformsKey(keyText("x"))
		gotUnrec := unrec.(model)
		if cmd != nil || gotUnrec.selection != 99 || gotUnrec.focus != focusRail || gotUnrec.contextOffset != 7 {
			t.Fatalf("unrecognized key normalized model: sel=%d focus=%d offset=%d", gotUnrec.selection, gotUnrec.focus, gotUnrec.contextOffset)
		}
		normed, _ := mUnrec.updatePlatformsKey(keyCode(tea.KeyUp))
		gotNorm := normed.(model)
		if gotNorm.selection == 99 || gotNorm.focus != focusContext || gotNorm.contextOffset != 0 {
			t.Fatalf("recognized key did not normalize model: sel=%d focus=%d offset=%d", gotNorm.selection, gotNorm.focus, gotNorm.contextOffset)
		}
	})
}

func TestPlatformsLoadRequestIDRejectsStaleAndPreservesErrors(t *testing.T) {
	row1 := testPlatformRow(PlatformInspectionReady, PlatformPresencePresent, PlatformEndpointVisible)
	row1.PlatformID = "plat-first"
	row1.DisplayName = "First Platform"
	row2 := testPlatformRow(PlatformInspectionReady, PlatformPresencePresent, PlatformEndpointVisible)
	row2.PlatformID = "plat-second"
	row2.DisplayName = "Second Platform"

	current := modelAtSize(96, 28)
	current.header.Platforms = &headerPlatformsStub{rows: []PlatformRow{row1}}
	current.selection = 4
	updated, cmd1 := current.Update(keyCode(tea.KeyEnter))
	current = updated.(model)
	req1 := current.platformsRequest
	if req1 == 0 || cmd1 == nil {
		t.Fatalf("open platforms did not allocate requestID: req=%d cmdNil=%t", req1, cmd1 == nil)
	}
	staleMsg := cmd1().(platformsMessage)
	if staleMsg.requestID != req1 {
		t.Fatalf("first platforms message requestID = %d, want %d", staleMsg.requestID, req1)
	}

	current = updateModel(t, current, keyCode(tea.KeyEscape))
	current.header.Platforms = &headerPlatformsStub{rows: []PlatformRow{row2}}
	updated, cmd2 := current.Update(keyCode(tea.KeyEnter))
	current = updated.(model)
	req2 := current.platformsRequest
	if req2 <= req1 || cmd2 == nil {
		t.Fatalf("re-open platforms did not advance requestID: req1=%d req2=%d", req1, req2)
	}

	current = updateModel(t, current, staleMsg)
	if current.platforms.state != platformsLoading {
		t.Fatalf("stale platforms message altered loading state: %d", current.platforms.state)
	}

	freshMsg := cmd2().(platformsMessage)
	current = updateModel(t, current, freshMsg)
	if current.platforms.state != platformsReady || len(current.platforms.rows) != 1 || current.platforms.rows[0].PlatformID != "plat-second" {
		t.Fatalf("matching platforms message did not apply: %#v", current.platforms)
	}

	const errReq uint64 = 101
	for _, tc := range []struct {
		name    string
		reader  PlatformsReader
		timeout time.Duration
	}{
		{name: "nil_reader", reader: nil, timeout: time.Second},
		{name: "zero_timeout", reader: &headerPlatformsStub{rows: []PlatformRow{row1}}, timeout: 0},
		{name: "reader_error", reader: &headerPlatformsStub{err: errors.New("boom")}, timeout: time.Second},
		{name: "timeout", reader: &blockingPlatformsReader{}, timeout: time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg := loadPlatformsWithRequest(tc.reader, tc.timeout, errReq)().(platformsMessage)
			if msg.ok || msg.requestID != errReq {
				t.Fatalf("got %#v, want ok=false requestID=%d", msg, errReq)
			}
			m := modelAtSize(96, 28)
			m.screen = screenPlatforms
			m.platforms = platformsFact{state: platformsLoading}
			m.platformsRequest = errReq
			m = updateModel(t, m, msg)
			if m.platforms.state != platformsUnavailable {
				t.Fatalf("error reply with matching requestID did not transition to unavailable: %d", m.platforms.state)
			}
		})
	}
}
