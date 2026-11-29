package tui

import (
	"context"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/abenzerps/w8ro/internal/app"
)

const platformReadTimeout = 2 * time.Second

type PlatformsReader interface {
	ReadPlatforms(context.Context) ([]PlatformRow, error)
}

type PlatformInspection uint8

const (
	PlatformInspectionReady PlatformInspection = iota + 1
	PlatformInspectionUnavailable
)

type PlatformPresence uint8

const (
	PlatformPresenceAbsent PlatformPresence = iota + 1
	PlatformPresencePresent
)

type PlatformEndpointStatus uint8

const (
	PlatformEndpointAbsent PlatformEndpointStatus = iota + 1
	PlatformEndpointVisible
	PlatformEndpointMisconfigured
)

type PlatformRow struct {
	ConnectedActionReason    string
	DisconnectedActionReason string
	ConnectionIssue          string
	ModelList                string
	ModelListReason          string
	PlatformID               string
	DisplayName              string
	Inspection               PlatformInspection
	Presence                 PlatformPresence
	Endpoint                 PlatformEndpointStatus
}

func (row PlatformRow) valid() bool {
	if row.ConnectedActionReason != "" && platformActionBlockReasonText(row.ConnectedActionReason) == "" ||
		row.DisconnectedActionReason != "" && (platformActionBlockReasonText(row.DisconnectedActionReason) == "" || row.DisconnectedActionReason == "models_unavailable") {
		return false
	}
	if !validSystemText(row.PlatformID) ||
		!validSystemText(row.DisplayName) {
		return false
	}
	if row.ConnectionIssue != "" {
		if row.Inspection != PlatformInspectionReady || row.Endpoint != PlatformEndpointMisconfigured || platformConnectionIssueText(row.ConnectionIssue) == "" {
			return false
		}
	}
	if row.Inspection == PlatformInspectionUnavailable {
		return row.Presence == 0 && row.Endpoint == 0 &&
			row.ModelList == "" && row.ModelListReason == "" && row.ConnectedActionReason == "" && row.DisconnectedActionReason == ""
	}
	if row.Inspection != PlatformInspectionReady {
		return false
	}
	switch row.Presence {
	case PlatformPresenceAbsent, PlatformPresencePresent:
	default:
		return false
	}
	switch row.Endpoint {
	case PlatformEndpointAbsent,
		PlatformEndpointVisible,
		PlatformEndpointMisconfigured:
	default:
		return false
	}
	switch row.ModelList {
	case "", "current", "pending", "blocked", "unavailable", "not_connected", "action_required":
	default:
		return false
	}
	if row.ModelList == "action_required" {
		if app.PlatformErrorCode(row.ModelListReason).Validate() != nil {
			return false
		}
	} else if row.ModelListReason != "" {
		return false
	}
	return true
}

func (row PlatformRow) identifier() string {
	return row.PlatformID
}

func (row PlatformRow) hasSameIdentity(other PlatformRow) bool {
	return row.PlatformID != "" &&
		strings.Compare(row.PlatformID, other.PlatformID) == 0
}

func (row PlatformRow) unavailableInspection() PlatformRow {
	return PlatformRow{
		PlatformID:  row.PlatformID,
		DisplayName: row.DisplayName,
		Inspection:  PlatformInspectionUnavailable,
	}
}

type platformsState uint8

const (
	platformsNotLoaded platformsState = iota
	platformsLoading
	platformsReady
	platformsEmpty
	platformsUnavailable
)

type platformsFact struct {
	state platformsState
	rows  []PlatformRow
}

type platformsMessage struct {
	requestID uint64
	rows      []PlatformRow
	ok        bool
}

func loadPlatforms(reader PlatformsReader, timeout time.Duration) tea.Cmd {
	return loadPlatformsWithRequest(reader, timeout, 0)
}

func loadPlatformsWithRequest(
	reader PlatformsReader,
	timeout time.Duration,
	requestID uint64,
) tea.Cmd {
	return func() tea.Msg {
		rows, ok := loadValidatedRows(
			reader,
			timeout,
			func(ctx context.Context) ([]PlatformRow, error) {
				return reader.ReadPlatforms(ctx)
			},
		)
		return platformsMessage{requestID: requestID, rows: rows, ok: ok}
	}
}

func platformsPresentation(
	fact platformsFact,
	selection int,
	width int,
) contextPresentation {
	switch fact.state {
	case platformsLoading:
		return contextPresentation{
			title: "Platforms",
			lines: []string{"Loading platform status…"},
		}
	case platformsEmpty:
		return contextPresentation{
			title: "Platforms",
			lines: []string{"No implemented platforms are available."},
		}
	case platformsUnavailable:
		return contextPresentation{
			title: "Platforms",
			lines: []string{"Platforms could not be read."},
		}
	case platformsReady:
		if len(fact.rows) == 0 {
			return contextPresentation{
				title: "Platforms",
				lines: []string{"No implemented platforms are available."},
			}
		}
		selected := clamp(selection, 0, len(fact.rows)-1)
		columns := make([][]string, len(fact.rows))
		statuses := make(map[int]semanticStatus, len(fact.rows))
		for index, row := range fact.rows {
			columns[index] = []string{row.DisplayName, platformListSummary(row)}
			statuses[index] = platformSemanticStatus(row)
		}
		return contextPresentation{
			title:        "Platforms",
			lines:        alignedTextRows(columns, width, []int{1, 1}, nil),
			selectedLine: &selected,
			lineStatuses: statuses,
		}
	default:
		return contextPresentation{title: "Platforms"}
	}
}

func platformDetailPresentation(
	fact platformsFact,
	selection int,
	actionSelection int,
) contextPresentation {
	if fact.state != platformsReady || len(fact.rows) == 0 {
		return platformsPresentation(fact, selection, 0)
	}
	row := fact.rows[clamp(selection, 0, len(fact.rows)-1)]
	lines := []string{}
	statuses := make(map[int]semanticStatus)
	if row.Inspection == PlatformInspectionUnavailable {
		lines = append(lines, "Inspect status: Could not be read.")
		statuses[0] = statusError
	} else {
		lines = append(lines, "Status: "+platformListSummary(row))
		statuses[0] = platformSemanticStatus(row)
		if row.ModelList != "" {
			statuses[len(lines)] = statusWarning
			if row.ModelList == "current" {
				statuses[len(lines)] = statusSuccess
			}
			lines = append(lines, "Model list: "+platformModelListText(row.ModelList))
			if row.ModelListReason != "" {
				statuses[len(lines)] = statusWarning
				lines = append(lines, "Reason: "+platformModelListReasonText(row.ModelListReason))
			}
		}
		if message := platformConnectionIssueText(row.ConnectionIssue); message != "" {
			if row.connectedActionBlocked() {
				first, _, _ := strings.Cut(message, ". Repair ")
				if first != message {
					message = first + "."
				}
			}
			statuses[len(lines)] = statusWarning
			lines = append(lines, message)
		}
		for i, reason := range []string{row.ConnectedActionReason, row.DisconnectedActionReason} {
			if reason == "" || i == 1 && reason == row.ConnectedActionReason {
				continue
			}
			if text := platformActionBlockReasonText(reason); text != "" {
				statuses[len(lines)] = statusWarning
				lines = append(lines, text)
			}
		}
		if row.ModelList == "action_required" && !row.connectedActionBlocked() {
			statuses[len(lines)] = statusWarning
			lines = append(lines, "Run: w8ro platform repair "+row.PlatformID)
		}
	}
	lines = append(lines, "Actions")
	actions := platformActions(row)
	selectedLine := len(lines) + clamp(actionSelection, 0, len(actions)-1)
	for _, action := range actions {
		lines = append(lines, action.label)
	}
	headingLine := len(lines)
	lines = append(lines, "Technical details", "Platform ID: "+row.PlatformID)
	if row.Inspection != PlatformInspectionUnavailable {
		statuses[len(lines)] = platformSemanticStatus(row)
		lines = append(lines, "Configuration: "+platformPresenceText(row.Presence))
		statuses[len(lines)] = platformSemanticStatus(row)
		lines = append(lines, "Endpoint: "+platformEndpointText(row.Endpoint))
	}
	return contextPresentation{
		title:        row.DisplayName,
		lines:        lines,
		selectedLine: &selectedLine,
		lineStatuses: statuses,
		lineHeadings: map[int]bool{headingLine: true},
	}
}

func platformListSummary(row PlatformRow) string {
	if row.Inspection == PlatformInspectionUnavailable {
		return "Status could not be read"
	}
	switch platformSemanticStatus(row) {
	case statusSuccess:
		return "Connected"
	case statusWarning:
		return "Needs repair"
	default:
		return "Not connected"
	}
}

func platformModelListText(value string) string {
	switch value {
	case "current":
		return "Up to date"
	case "action_required":
		return "Needs repair"
	case "pending":
		return "Pending"
	case "blocked":
		return "Blocked"
	case "unavailable":
		return "Unavailable"
	case "not_connected":
		return "Not connected"
	default:
		return value
	}
}

func platformModelListReasonText(code string) string {
	if code == "openclaw_cli_unavailable" {
		return "The platform command is unavailable. (" + code + ")"
	}
	return code
}

func servicePresentation(
	fact serviceFact,
	selection int,
) contextPresentation {
	kind, text := serviceFactPresentation(fact)
	switch fact.state {
	case factLoading:
		return contextPresentation{
			title: "Service",
			lines: []string{"Loading service status…"},
		}
	case factUnknown:
		lines := []string{
			"Service status could not be read.",
			"Actions",
		}
		actions := serviceActions(fact)
		for _, action := range actions {
			lines = append(lines, action.label)
		}
		selectedLine := 2 + clamp(selection, 0, len(actions)-1)
		return contextPresentation{
			title:        "Service",
			lines:        lines,
			selectedLine: &selectedLine,
			lineStatuses: map[int]semanticStatus{0: kind},
		}
	case factReady:
		lines := []string{
			"Status: " + text,
			"Actions",
		}
		actions := serviceActions(fact)
		for _, action := range actions {
			lines = append(lines, action.label)
		}
		selectedLine := 2 + clamp(selection, 0, len(actions)-1)
		return contextPresentation{
			title:        "Service",
			lines:        lines,
			selectedLine: &selectedLine,
			lineStatuses: map[int]semanticStatus{0: kind},
		}
	default:
		return contextPresentation{title: "Service"}
	}
}

func platformSemanticStatus(row PlatformRow) semanticStatus {
	if row.Inspection == PlatformInspectionUnavailable {
		return statusError
	}
	switch row.Endpoint {
	case PlatformEndpointVisible:
		return statusSuccess
	case PlatformEndpointMisconfigured:
		return statusWarning
	default:
		return statusIdle
	}
}

func platformPresenceText(value PlatformPresence) string {
	if value == PlatformPresencePresent {
		return "Present"
	}
	return "Absent"
}

func platformEndpointText(value PlatformEndpointStatus) string {
	switch value {
	case PlatformEndpointVisible:
		return "Visible"
	case PlatformEndpointMisconfigured:
		return "Misconfigured"
	default:
		return "Absent"
	}
}

func (row PlatformRow) connectedActionBlocked() bool {
	return row.ConnectedActionReason != "" || row.ConnectionIssue == "config_unsafe"
}

func platformActionBlockReasonText(reason string) string {
	switch reason {
	case "unsupported_config_format":
		return "w8ro cannot change this configuration format. Update the platform configuration to a supported format, then check status."
	case "config_conflict":
		return "Conflicting w8ro entries prevent changes. Resolve the conflicting entries, then check status."
	case "models_unavailable":
		return "No usable model list is available. Check your accounts and refresh models, then check status."
	default:
		return ""
	}
}

func platformConnectionIssueText(issue string) string {
	switch issue {
	case "config_invalid":
		return "The w8ro entry in this config is not valid. Repair rewrites it."
	case "key_missing":
		return "The w8ro key is missing from this config. Repair adds it."
	case "key_mismatch":
		return "The key in this config does not match w8ro. Repair replaces it."
	case "config_permissions":
		return "Other users can read this config file. Repair makes it private to you."
	case "config_unsafe":
		return "w8ro cannot safely change this config file. Check the file's owner and location, then try again."
	default:
		return ""
	}
}

func (current model) updatePlatforms(message platformsMessage) (tea.Model, tea.Cmd) {
	if (current.screen != screenPlatforms &&
		current.screen != screenPlatformDetail) ||
		current.platforms.state != platformsLoading ||
		message.requestID != current.platformsRequest {
		return current, nil
	}
	current.platforms = platformsFact{state: platformsUnavailable}
	if message.ok {
		current.platforms = platformsFact{
			state: platformsReady,
			rows:  append([]PlatformRow(nil), message.rows...),
		}
		if len(message.rows) == 0 {
			current.platforms.state = platformsEmpty
		}
	}
	current.platformSelection = 0
	current.platformActionSelection = 0
	current.platformFlow = platformFlowDetail
	current.clearPlatformActionValues()
	current.contextOffset = 0
	current = current.normalized()
	return current, nil
}

func (current model) updatePlatformsEnterKey(message tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	current.screen = screenPlatformDetail
	current.platformActionSelection = 0
	current.platformFlow = platformFlowDetail
	current.platformConfirmationSelection = 0
	current.clearPlatformActionValues()
	current.contextOffset = 0
	return current.normalized(), nil
}

func (current model) updatePlatformsKey(message tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	next, changed, handled := current.moveListSelection(
		message,
		current.platformSelection,
		len(current.platforms.rows),
	)
	if !handled {
		return current, nil
	}
	current.platformSelection = next
	if changed {
		current.ensurePlatformSelectionVisible()
	}
	return current.normalized(), nil
}

func (current model) platformsContextPresentation() contextPresentation {
	return platformsPresentation(
		current.platforms,
		current.platformSelection,
		current.selectableListContentWidth(true),
	)
}

func (current model) platformsListKeyHints(hints []keyHint) []keyHint {
	hints = append(hints, keyHint{
		key:        "Enter",
		action:     "Details",
		helpAction: "Open platform details",
	})
	return hints
}

func (current model) platformsNavigationKeyHints(hints []keyHint) []keyHint {
	if len(current.platforms.rows) > 1 {
		hints = append(hints,
			keyHint{
				key:        "↑/w",
				action:     "Up",
				helpKeys:   []string{"↑", "w"},
				helpAction: "Select the previous platform",
			},
			keyHint{
				key:        "↓/s",
				action:     "Down",
				helpKeys:   []string{"↓", "s"},
				helpAction: "Select the next platform",
			},
		)
	}
	return hints
}
