package tui

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

type APIKeyCreationResult interface {
	KeyID() string
	Name() string
	CreatedAt() string
	UseRawKey(func([]byte) error) error
	Dispose()
}

type APIKeysActions interface {
	ValidateKeyName(name string) error
	CreateAPIKey(ctx context.Context, name string) (APIKeyCreationResult, error)
	DeleteAPIKey(ctx context.Context, keyID string) error
}

type APIKeysReader interface {
	ReadAPIKeys(context.Context) ([]APIKeyRow, error)
}

type APIKeyRow struct {
	KeyID     string
	Name      string
	CreatedAt string
}

func (row APIKeyRow) valid() bool {
	return validSystemText(row.KeyID) &&
		validSystemText(row.Name) &&
		validSystemText(row.CreatedAt)
}

func cloneAPIKeyRows(rows []APIKeyRow) []APIKeyRow {
	if rows == nil {
		return nil
	}
	cloned := make([]APIKeyRow, len(rows))
	copy(cloned, rows)
	return cloned
}

func parseCreatedAtTime(s string) (time.Time, bool) {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, true
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, true
	}
	return time.Time{}, false
}

func sortAPIKeyRows(rows []APIKeyRow) {
	sort.SliceStable(rows, func(i, j int) bool {
		ti, oki := parseCreatedAtTime(rows[i].CreatedAt)
		tj, okj := parseCreatedAtTime(rows[j].CreatedAt)
		if oki && okj {
			if !ti.Equal(tj) {
				return ti.After(tj)
			}
		} else if rows[i].CreatedAt != rows[j].CreatedAt {
			return rows[i].CreatedAt > rows[j].CreatedAt
		}
		return rows[i].KeyID < rows[j].KeyID
	})
}

type apiKeysState uint8

const (
	apiKeysLoading apiKeysState = iota + 1
	apiKeysReady
	apiKeysEmpty
	apiKeysUnavailable
)

type apiKeysFact struct {
	state apiKeysState
	rows  []APIKeyRow
}

type apiKeysMessage struct {
	requestID uint64
	rows      []APIKeyRow
	ok        bool
}

func startAPIKeysLoad(
	reader APIKeysReader,
	requestID uint64,
	timeout time.Duration,
) (tea.Cmd, context.CancelFunc, <-chan struct{}) {
	done := make(chan struct{})
	if nilInterface(reader) || requestID == 0 || timeout <= 0 {
		return func() tea.Msg {
			close(done)
			return apiKeysMessage{requestID: requestID, ok: false}
		}, func() {}, done
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	return func() tea.Msg {
		defer close(done)
		defer cancel()
		rows, err := reader.ReadAPIKeys(ctx)
		if err != nil {
			return apiKeysMessage{requestID: requestID, ok: false}
		}
		copied := cloneAPIKeyRows(rows)
		for _, row := range copied {
			if !row.valid() {
				return apiKeysMessage{requestID: requestID, ok: false}
			}
		}
		sortAPIKeyRows(copied)
		return apiKeysMessage{
			requestID: requestID,
			rows:      copied,
			ok:        true,
		}
	}, cancel, done
}

const apiKeyDisplayTimeLayout = "02 Jan 2006 15:04" //nolint:gosec // This constant is a date display layout, not a key.

func formatCreatedAt(raw string, loc *time.Location) string {
	t, ok := parseCreatedAtTime(raw)
	if !ok {
		return safeAPIKeyText(raw)
	}
	if loc == nil {
		loc = time.Local
	}
	return t.In(loc).Format(apiKeyDisplayTimeLayout)
}

func apiKeyCandidateDisplayID(id string) string {
	if utf8.RuneCountInString(id) <= 11 {
		return safeAPIKeyText(id)
	}
	runes := []rune(id)
	prefix := string(runes[:6])
	suffix := string(runes[len(runes)-4:])
	return safeAPIKeyText(prefix) + "…" + safeAPIKeyText(suffix)
}

func resolveDisplayIDs(rows []APIKeyRow) []string {
	if len(rows) == 0 {
		return nil
	}
	candidates := make([]string, len(rows))
	counts := make(map[string]int, len(rows))
	for i, row := range rows {
		candidates[i] = apiKeyCandidateDisplayID(row.KeyID)
		counts[candidates[i]]++
	}
	displayIDs := make([]string, len(rows))
	for i, row := range rows {
		if counts[candidates[i]] > 1 {
			displayIDs[i] = safeAPIKeyText(row.KeyID)
		} else {
			displayIDs[i] = candidates[i]
		}
	}
	return displayIDs
}

type apiKeyRecordRange struct {
	startLine int
	endLine   int
}

func apiKeyLayout(rows []APIKeyRow, width int, loc *time.Location) ([]string, []apiKeyRecordRange, bool) {
	if len(rows) == 0 {
		return nil, nil, false
	}
	displayIDs := resolveDisplayIDs(rows)
	maxDisplayIDWidth := 0
	for _, d := range displayIDs {
		maxDisplayIDWidth = max(maxDisplayIDWidth, lipgloss.Width(d))
	}
	minIDWidth := max(11, maxDisplayIDWidth)
	// Table minimum width: Name(min 4) + separator(3) + minIDWidth + separator(3) + CreatedAt(17) = minIDWidth + 27
	minTableWidth := 4 + 3 + minIDWidth + 3 + 17

	if width >= minTableWidth {
		columns := make([][]string, len(rows)+1)
		columns[0] = []string{"Name", "ID", "Created at"}
		for i, row := range rows {
			columns[i+1] = []string{
				safeAPIKeyText(row.Name),
				displayIDs[i],
				formatCreatedAt(row.CreatedAt, loc),
			}
		}
		lines := alignedTextRows(
			columns,
			width,
			[]int{4, minIDWidth, 17},
			[]int{0, 1, 2},
		)
		ranges := make([]apiKeyRecordRange, len(rows))
		for i := range rows {
			ranges[i] = apiKeyRecordRange{
				startLine: i + 1,
				endLine:   i + 1,
			}
		}
		return lines, ranges, true
	}

	// Wrapped (Multi-Line) Mode
	var lines []string
	ranges := make([]apiKeyRecordRange, len(rows))
	for i, row := range rows {
		startLine := len(lines)
		dateStr := formatCreatedAt(row.CreatedAt, loc)
		safeName := safeAPIKeyText(row.Name)
		var summaryLine string
		if width >= 20 {
			nameWidth := width - 20
			summaryLine = truncateModelText(safeName, nameWidth) + " · " + dateStr
		} else {
			summaryLine = truncateModelText(dateStr, width)
		}
		lines = append(lines, summaryLine)

		fullID := safeAPIKeyText(row.KeyID)
		if width <= 6 {
			for len(fullID) > 0 {
				take := min(len(fullID), max(width, 1))
				lines = append(lines, fullID[:take])
				fullID = fullID[take:]
			}
		} else {
			chunkSize := width - 6
			first := true
			for len(fullID) > 0 {
				take := min(len(fullID), chunkSize)
				chunk := fullID[:take]
				fullID = fullID[take:]
				if first {
					lines = append(lines, "  ID: "+chunk)
					first = false
				} else {
					lines = append(lines, "      "+chunk)
				}
			}
			if first {
				lines = append(lines, "  ID: ")
			}
		}
		endLine := len(lines) - 1
		ranges[i] = apiKeyRecordRange{
			startLine: startLine,
			endLine:   endLine,
		}
	}
	return lines, ranges, false
}

func apiKeyListPrefix(apiURL string) []string {
	return []string{
		"Try other OpenAI-compatible tools with a key.",
		"Supported tools are in Platforms.",
		"Base URL: " + layoutSafeText(apiURL),
		"",
	}
}

func apiKeyListLayout(rows []APIKeyRow, width int, loc *time.Location, apiURL string) ([]string, []apiKeyRecordRange, bool) {
	prefix := apiKeyListPrefix(apiURL)
	lines, ranges, isTable := apiKeyLayout(rows, width, loc)
	for index := range ranges {
		ranges[index].startLine += len(prefix)
		ranges[index].endLine += len(prefix)
	}
	return append(prefix, lines...), ranges, isTable
}

func apiKeyRecordBounds(rows []APIKeyRow, selection int, width int, apiURL string) (int, int, bool) {
	if len(rows) == 0 {
		return 0, 0, false
	}
	_, ranges, isTable := apiKeyListLayout(rows, width, time.Local, apiURL)
	sel := clamp(selection, 0, len(rows)-1)
	return ranges[sel].startLine, ranges[sel].endLine, isTable
}

func apiKeysPresentationWithNotice(
	fact apiKeysFact,
	selection int,
	width int,
	apiURL string,
	notice string,
) contextPresentation {
	return apiKeysPresentationWithLocation(fact, selection, width, time.Local, apiURL, notice)
}

func apiKeysPresentationWithLocation(
	fact apiKeysFact,
	selection int,
	width int,
	loc *time.Location,
	apiURL string,
	notice ...string,
) contextPresentation {
	title := "API Keys"
	if len(notice) > 0 && notice[0] != "" {
		title = "API Keys · " + notice[0]
	}
	switch fact.state {
	case apiKeysLoading:
		return contextPresentation{
			title: title,
			lines: append(apiKeyListPrefix(apiURL), "Loading API keys…"),
		}
	case apiKeysEmpty:
		return contextPresentation{
			title: title,
			lines: append(apiKeyListPrefix(apiURL), "No API keys have been created."),
		}
	case apiKeysUnavailable:
		return contextPresentation{
			title: title,
			lines: append(apiKeyListPrefix(apiURL), "API keys could not be read. Press r to retry."),
		}
	case apiKeysReady:
		if len(fact.rows) == 0 {
			return contextPresentation{
				title: title,
				lines: append(apiKeyListPrefix(apiURL), "No API keys have been created."),
			}
		}
		lines, ranges, _ := apiKeyListLayout(fact.rows, width, loc, apiURL)
		sel := clamp(selection, 0, len(fact.rows)-1)
		selectedLine := ranges[sel].startLine
		return contextPresentation{
			title:        title,
			lines:        lines,
			selectedLine: &selectedLine,
		}
	default:
		return contextPresentation{title: title, lines: apiKeyListPrefix(apiURL)}
	}
}

func safeAPIKeyText(value string) string {
	var builder strings.Builder
	for _, character := range value {
		if unicode.IsControl(character) || unicode.Is(unicode.Cf, character) {
			builder.WriteRune('\ufffd')
		} else {
			builder.WriteRune(character)
		}
	}
	return builder.String()
}

func apiKeyRowIndex(rows []APIKeyRow, keyID string) int {
	for index, row := range rows {
		if row.KeyID == keyID {
			return index
		}
	}
	return -1
}

const (
	apiKeyMutationTimeout = 5 * time.Second
	mutationJoinTimeout   = 2 * time.Second
)

type apiKeyFlowState uint8

const (
	apiKeyFlowList apiKeyFlowState = iota
	apiKeyFlowCreateInput
	apiKeyFlowCreating
	apiKeyFlowCreated
	apiKeyFlowCreateError
	apiKeyFlowDeleteConfirm
	apiKeyFlowDeleting
	apiKeyFlowDeleteError
)

type apiKeyDeleteTarget struct {
	keyID string
	name  string
}

type apiKeyMutationRuntime struct {
	mu                 sync.Mutex
	requestID          uint64
	activeCancel       context.CancelFunc
	activeDone         <-chan struct{}
	liveResults        map[uint64]APIKeyCreationResult
	lastCommittedKeyID string
	busy               bool
	closed             bool
	cancelled          bool
	joinUnverified     bool
}

func newAPIKeyMutationRuntime() *apiKeyMutationRuntime {
	return &apiKeyMutationRuntime{
		liveResults: make(map[uint64]APIKeyCreationResult),
	}
}

func (r *apiKeyMutationRuntime) isBusy() bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.isBusyLocked()
}

func (r *apiKeyMutationRuntime) isBusyLocked() bool {
	if r.closed {
		return true
	}
	if r.activeDone != nil {
		select {
		case <-r.activeDone:
			r.busy = false
			r.activeDone = nil
			r.activeCancel = nil
		default:
			return true
		}
	}
	return r.busy
}

func (r *apiKeyMutationRuntime) startMutation(cancel context.CancelFunc, done <-chan struct{}) (uint64, bool) {
	if r == nil {
		return 0, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || r.isBusyLocked() {
		return 0, false
	}
	r.busy = true
	r.cancelled = false
	r.requestID++
	r.activeCancel = cancel
	r.activeDone = done
	return r.requestID, true
}

func (r *apiKeyMutationRuntime) publishResult(reqID uint64, result APIKeyCreationResult) bool {
	if r == nil {
		if result != nil {
			result.Dispose()
		}
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || r.cancelled || reqID != r.requestID {
		if result != nil {
			result.Dispose()
		}
		return false
	}
	r.liveResults[reqID] = result
	if result != nil {
		r.lastCommittedKeyID = result.KeyID()
	}
	return true
}

func (r *apiKeyMutationRuntime) claimResult(reqID uint64) APIKeyCreationResult {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || (r.cancelled && reqID == r.requestID) {
		return nil
	}
	return r.liveResults[reqID]
}

func (r *apiKeyMutationRuntime) committedKeyID() string {
	if r == nil {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.lastCommittedKeyID != "" {
		return r.lastCommittedKeyID
	}
	for _, res := range r.liveResults {
		if res != nil && res.KeyID() != "" {
			return res.KeyID()
		}
	}
	return ""
}

func (r *apiKeyMutationRuntime) disposeResult(result APIKeyCreationResult) {
	if r == nil || result == nil {
		if result != nil {
			result.Dispose()
		}
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for id, res := range r.liveResults {
		if res == result {
			delete(r.liveResults, id)
			break
		}
	}
	result.Dispose()
}

func (r *apiKeyMutationRuntime) finishMutation(reqID uint64) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if reqID == r.requestID && r.activeDone != nil {
		select {
		case <-r.activeDone:
			r.busy = false
			r.activeDone = nil
			r.activeCancel = nil
		default:
		}
	}
}

func (r *apiKeyMutationRuntime) cancelActive() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cancelled = true
	if r.activeCancel != nil {
		r.activeCancel()
	}
	if res, ok := r.liveResults[r.requestID]; ok {
		if res != nil {
			res.Dispose()
		}
		delete(r.liveResults, r.requestID)
	}
}

func (r *apiKeyMutationRuntime) cancelAndJoin(timeout time.Duration) bool {
	if r == nil {
		return true
	}
	r.mu.Lock()
	r.closed = true
	r.cancelled = true
	if r.activeCancel != nil {
		r.activeCancel()
		r.activeCancel = nil
	}
	done := r.activeDone
	prior := r.joinUnverified

	for id, res := range r.liveResults {
		if res != nil {
			res.Dispose()
		}
		delete(r.liveResults, id)
	}
	if done == nil {
		r.mu.Unlock()
		return !prior
	}
	r.mu.Unlock()

	select {
	case <-done:
		r.mu.Lock()
		if r.activeDone == done {
			r.activeDone = nil
			r.busy = false
		}
		verified := !r.joinUnverified
		r.mu.Unlock()
		return verified
	default:
	}
	if prior || timeout <= 0 {
		r.mu.Lock()
		r.joinUnverified = true
		r.mu.Unlock()
		return false
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		r.mu.Lock()
		if r.activeDone == done {
			r.activeDone = nil
			r.busy = false
		}
		verified := !r.joinUnverified
		r.mu.Unlock()
		return verified
	case <-timer.C:
		select {
		case <-done:
			r.mu.Lock()
			if r.activeDone == done {
				r.activeDone = nil
				r.busy = false
			}
			verified := !r.joinUnverified
			r.mu.Unlock()
			return verified
		default:
		}
		r.mu.Lock()
		r.joinUnverified = true
		r.mu.Unlock()
		return false
	}
}

func (r *apiKeyMutationRuntime) isJoinUnverified() bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.joinUnverified
}

func (r *apiKeyMutationRuntime) activeRequestID() uint64 {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.requestID
}

type apiKeyCreateFinishedMessage struct {
	requestID uint64
	success   bool
	attemptID string
	errText   string
}

type apiKeyDeleteFinishedMessage struct {
	requestID uint64
	success   bool
	errText   string
}

func startAPIKeyCreate(
	actions APIKeysActions,
	runtime *apiKeyMutationRuntime,
	name string,
	timeout time.Duration,
) (tea.Cmd, bool) {
	if nilInterface(actions) || runtime == nil || timeout <= 0 {
		return nil, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	done := make(chan struct{})
	reqID, ok := runtime.startMutation(cancel, done)
	if !ok {
		cancel()
		close(done)
		return nil, false
	}

	cmd := func() (msg tea.Msg) {
		defer func() {
			close(done)
			runtime.finishMutation(reqID)
		}()
		defer cancel()
		defer func() {
			if r := recover(); r != nil {
				msg = apiKeyCreateFinishedMessage{
					requestID: reqID,
					success:   false,
					errText:   "panic recovered during key creation",
				}
			}
		}()

		result, err := actions.CreateAPIKey(ctx, name)
		if err != nil {
			attemptID := ""
			if att, ok := err.(interface{ AttemptKeyID() string }); ok {
				attemptID = att.AttemptKeyID()
			}
			return apiKeyCreateFinishedMessage{
				requestID: reqID,
				success:   false,
				attemptID: attemptID,
				errText:   "API key creation failed.",
			}
		}

		if !runtime.publishResult(reqID, result) {
			if result != nil {
				result.Dispose()
			}
			return apiKeyCreateFinishedMessage{
				requestID: reqID,
				success:   false,
				errText:   "mutation result rejected or runtime closed",
			}
		}

		return apiKeyCreateFinishedMessage{
			requestID: reqID,
			success:   true,
		}
	}

	return cmd, true
}

func startAPIKeyDelete(
	actions APIKeysActions,
	runtime *apiKeyMutationRuntime,
	keyID string,
	timeout time.Duration,
) (tea.Cmd, bool) {
	if nilInterface(actions) || runtime == nil || timeout <= 0 || keyID == "" {
		return nil, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	done := make(chan struct{})
	reqID, ok := runtime.startMutation(cancel, done)
	if !ok {
		cancel()
		close(done)
		return nil, false
	}

	cmd := func() (msg tea.Msg) {
		defer func() {
			close(done)
			runtime.finishMutation(reqID)
		}()
		defer cancel()
		defer func() {
			if r := recover(); r != nil {
				msg = apiKeyDeleteFinishedMessage{
					requestID: reqID,
					success:   false,
					errText:   "panic recovered during key deletion",
				}
			}
		}()

		err := actions.DeleteAPIKey(ctx, keyID)
		if err != nil {
			return apiKeyDeleteFinishedMessage{
				requestID: reqID,
				success:   false,
				errText:   "API key deletion failed.",
			}
		}

		return apiKeyDeleteFinishedMessage{
			requestID: reqID,
			success:   true,
		}
	}

	return cmd, true
}

func apiKeyCreateInputPresentation(name string, notice string) contextPresentation {
	lines := []string{
		"Try other OpenAI-compatible tools with a key.",
		"Supported tools are in Platforms.",
		"Enter a name for the new API key:",
	}
	if name == "" {
		lines = append(lines, "> (enter name)")
	} else {
		lines = append(lines, "> "+safeAPIKeyText(name))
	}
	if notice != "" {
		lines = append(lines, notice)
	}
	return contextPresentation{
		title: "Create API Key",
		lines: lines,
	}
}

func apiKeyCreatingPresentation(name string) contextPresentation {
	return contextPresentation{
		title: "Create API Key",
		lines: []string{
			"Creating API key…",
			"",
			"Name: " + safeAPIKeyText(name),
		},
	}
}

func apiKeyCreatedPresentation(result APIKeyCreationResult, width int) (p contextPresentation) {
	if result == nil {
		return contextPresentation{
			title: "API Key Created",
			lines: []string{"No API key to display."},
		}
	}

	var keyID, name string
	defer func() {
		if r := recover(); r != nil {
			result.Dispose()
			lines := []string{
				"API key display error.",
				"",
			}
			if name != "" {
				lines = append(lines, "Name: "+name)
			}
			if keyID != "" {
				lines = append(lines, "Key ID: "+keyID)
			}
			lines = append(lines, "", "Press Enter or Esc to return to the key list.")
			p = contextPresentation{
				title: "API Key Error",
				lines: lines,
			}
		}
	}()

	keyID = safeAPIKeyText(result.KeyID())
	name = safeAPIKeyText(result.Name())

	var rawKeyStr string
	err := result.UseRawKey(func(raw []byte) error {
		rawKeyStr = string(raw)
		return nil
	})
	if err != nil {
		result.Dispose()
		lines := []string{
			"API key could not be accessed.",
			"",
		}
		if name != "" {
			lines = append(lines, "Name: "+name)
		}
		if keyID != "" {
			lines = append(lines, "Key ID: "+keyID)
		}
		lines = append(lines, "", "Press Enter or Esc to return to the key list.")
		return contextPresentation{
			title: "API Key Error",
			lines: lines,
		}
	}

	exactWarning := "Save this key now. It will not be shown again."
	title := "API Key Created"

	nameLine := "Name: " + name
	keyIDLine := "Key ID: " + keyID

	minRequiredWidth := len(rawKeyStr)
	if width < minRequiredWidth {
		return contextPresentation{
			title: title,
			lines: []string{
				exactWarning,
				"",
				nameLine,
				keyIDLine,
				"",
				"Terminal too narrow to display full key without truncation.",
				"Please widen your terminal window to view the full key.",
				"",
				"Press Enter or Esc to return to the key list.",
			},
		}
	}

	return contextPresentation{
		title: title,
		lines: []string{
			exactWarning,
			"",
			nameLine,
			keyIDLine,
			"",
			"API Key:",
			rawKeyStr,
			"",
			"Press Enter or Esc to return to the key list.",
		},
	}
}

func apiKeyCreateErrorPresentation(attemptID string) contextPresentation {
	lines := []string{"API key could not be created."}
	if attemptID != "" {
		lines = append(lines, "", "Reference ID:", safeAPIKeyText(attemptID))
	}
	lines = append(lines, "", "Press Enter or Esc to return to the key list.")
	return contextPresentation{
		title: "API Key Creation Failed",
		lines: lines,
	}
}

func apiKeyDeleteConfirmPresentation(target apiKeyDeleteTarget, selection int, width int) contextPresentation {
	contextLines := []string{
		"Delete API key?",
		"",
		"This action cannot be undone.",
		"",
		"Name: " + safeAPIKeyText(target.name),
	}

	keyIDPrefix := "Key ID: "
	fullID := safeAPIKeyText(target.keyID)
	if lipgloss.Width(keyIDPrefix+fullID) <= width {
		contextLines = append(contextLines, keyIDPrefix+fullID)
	} else {
		contextLines = append(contextLines, keyIDPrefix)
		chunkWidth := max(width-2, 1)
		for _, chunk := range wrapRunesByWidth(fullID, chunkWidth) {
			contextLines = append(contextLines, "  "+chunk)
		}
	}
	contextLines = append(contextLines, "")

	return confirmationPresentation("Delete API Key", contextLines, selection)
}

// wrapRunesByWidth splits text on rune boundaries without exceeding maxWidth display cells.
func wrapRunesByWidth(value string, maxWidth int) []string {
	limit := max(maxWidth, 1)
	var (
		chunks []string
		buf    strings.Builder
		width  int
	)
	for _, r := range value {
		rw := lipgloss.Width(string(r))
		if buf.Len() > 0 && width+rw > limit {
			chunks = append(chunks, buf.String())
			buf.Reset()
			width = 0
		}
		buf.WriteRune(r)
		width += rw
	}
	if buf.Len() > 0 {
		chunks = append(chunks, buf.String())
	}
	return chunks
}

func apiKeyDeletingPresentation(target apiKeyDeleteTarget) contextPresentation {
	return contextPresentation{
		title: "Delete API Key",
		lines: []string{
			"Deleting API key…",
			"",
			"Key ID: " + safeAPIKeyText(target.keyID),
		},
	}
}

func apiKeyDeleteErrorPresentation() contextPresentation {
	return contextPresentation{
		title: "Delete API Key",
		lines: []string{
			"API key could not be deleted. Press r to reload and verify status.",
			"",
			"Press Enter or Esc to return to the key list.",
		},
	}
}

func (current model) updateAPIKeys(message apiKeysMessage) (tea.Model, tea.Cmd) {
	if current.apiKeysRuntime != nil {
		current.apiKeysRuntime.release(message.requestID)
	}
	if current.screen != screenAPIKeys ||
		message.requestID != current.apiKeysRequest {
		if current.screen == screenAPIKeys && current.apiKeysPending &&
			(current.apiKeysRuntime == nil || !current.apiKeysRuntime.isBusy()) {
			var cmd tea.Cmd
			current, cmd = current.triggerAPIKeysLoad()
			return current.normalized(), cmd
		}
		return current, nil
	}
	current.apiKeys = apiKeysFact{state: apiKeysUnavailable}
	if message.ok {
		if len(message.rows) == 0 {
			current.apiKeys = apiKeysFact{state: apiKeysEmpty}
			current.apiKeySelection = 0
			current.apiKeyTargetID = ""
		} else {
			current.apiKeys = apiKeysFact{
				state: apiKeysReady,
				rows:  cloneAPIKeyRows(message.rows),
			}
			if current.apiKeyTargetID != "" {
				idx := apiKeyRowIndex(current.apiKeys.rows, current.apiKeyTargetID)
				if idx >= 0 {
					current.apiKeySelection = idx
				} else {
					current.apiKeySelection = clamp(current.apiKeySelection, 0, len(current.apiKeys.rows)-1)
				}
			} else {
				current.apiKeySelection = clamp(current.apiKeySelection, 0, len(current.apiKeys.rows)-1)
			}
			current.apiKeyTargetID = current.apiKeys.rows[current.apiKeySelection].KeyID
		}
	} else {
		current.apiKeySelection = 0
		current.apiKeyTargetID = ""
	}
	if current.apiKeysPending &&
		(current.apiKeysRuntime == nil || !current.apiKeysRuntime.isBusy()) {
		var cmd tea.Cmd
		current, cmd = current.triggerAPIKeysLoad()
		return current.normalized(), cmd
	}
	return current.normalized(), nil
}

func (current model) updateAPIKeyCreateFinished(message apiKeyCreateFinishedMessage) (tea.Model, tea.Cmd) {
	if current.screen != screenAPIKeys || current.apiKeyFlow != apiKeyFlowCreating {
		return current, nil
	}
	if current.apiKeysMutationRuntime != nil && message.requestID != current.apiKeysMutationRuntime.activeRequestID() {
		return current, nil
	}
	if message.success {
		result := current.apiKeysMutationRuntime.claimResult(message.requestID)
		current.apiKeyFlow = apiKeyFlowCreated
		current.apiKeyCreatedResult = result
		current.apiKeyInputName = ""
		current.apiKeyInputNotice = ""
		current.apiKeyNotice = ""
		current.contextOffset = 0
		var reloadCmd tea.Cmd
		current, reloadCmd = current.triggerAPIKeysLoad()
		if reloadCmd != nil {
			return current.normalized(), reloadCmd
		}
		return current.normalized(), nil
	}
	current.apiKeyFlow = apiKeyFlowCreateError
	current.apiKeyCreateError = message.errText
	current.apiKeyCreateAttemptID = message.attemptID
	current.contextOffset = 0
	return current.normalized(), nil
}

func (current model) updateAPIKeyDeleteFinished(message apiKeyDeleteFinishedMessage) (tea.Model, tea.Cmd) {
	if current.screen != screenAPIKeys || current.apiKeyFlow != apiKeyFlowDeleting {
		return current, nil
	}
	if current.apiKeysMutationRuntime != nil && message.requestID != current.apiKeysMutationRuntime.activeRequestID() {
		return current, nil
	}
	if message.success {
		current.apiKeyFlow = apiKeyFlowList
		current.apiKeyDeleteTarget = apiKeyDeleteTarget{}
		current.apiKeyNotice = "API key deleted."
		current.contextOffset = 0
		var reloadCmd tea.Cmd
		current, reloadCmd = current.triggerAPIKeysLoad()
		if reloadCmd != nil {
			return current.normalized(), reloadCmd
		}
		return current.normalized(), nil
	}
	current.apiKeyFlow = apiKeyFlowDeleteError
	current.contextOffset = 0
	return current.normalized(), nil
}

func (current model) updateAPIKeysRefreshKey(message tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	current.contextOffset = 0
	var cmd tea.Cmd
	current, cmd = current.triggerAPIKeysLoad()
	return current.normalized(), cmd
}

func (current model) updateAPIKeysListKey(message tea.KeyPressMsg) (tea.Model, tea.Cmd, bool) {
	key := message.Key()
	if key.Text == "c" {
		current.apiKeyFlow = apiKeyFlowCreateInput
		current.apiKeyInputName = ""
		current.apiKeyInputNotice = ""
		current.contextOffset = 0
		return current.normalized(), nil, true
	}
	if (key.Text == "d" || key.Code == tea.KeyEnter) && current.apiKeys.state == apiKeysReady && len(current.apiKeys.rows) > 0 {
		sel := clamp(current.apiKeySelection, 0, len(current.apiKeys.rows)-1)
		row := current.apiKeys.rows[sel]
		current.apiKeyDeleteTarget = apiKeyDeleteTarget{keyID: row.KeyID, name: row.Name}
		current.apiKeyDeleteConfirmationSelection = 0
		current.apiKeyFlow = apiKeyFlowDeleteConfirm
		current.contextOffset = 0
		return current.normalized(), nil, true
	}
	return current, nil, false
}

func (current model) updateAPIKeysSelectionKey(message tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	next, changed, handled := current.moveListSelection(
		message,
		current.apiKeySelection,
		len(current.apiKeys.rows),
	)
	if !handled {
		return current, nil
	}
	current.apiKeySelection = next
	if len(current.apiKeys.rows) > 0 {
		current.apiKeyTargetID = current.apiKeys.rows[current.apiKeySelection].KeyID
	}
	if changed {
		current.ensureAPIKeySelectionVisible()
	}
	return current.normalized(), nil
}

func isAPIKeyDismissKey(key tea.Key) bool {
	return isEscapeKey(key) || key.Code == tea.KeyEnter || key.Text == "q"
}

func (current model) cancelActiveAPIKeyMutation() model {
	if current.apiKeysMutationRuntime != nil {
		current.apiKeysMutationRuntime.cancelActive()
	}
	current.apiKeyFlow = apiKeyFlowList
	current.apiKeyNotice = "Cancellation requested. Check key list to verify status."
	current.contextOffset = 0
	return current
}

func (current model) submitAPIKeyCreate() (tea.Model, tea.Cmd) {
	name := current.apiKeyInputName
	if current.header.APIKeyActions == nil {
		current.apiKeyInputNotice = "API key creation is unavailable."
		return current.normalized(), nil
	}
	if err := current.header.APIKeyActions.ValidateKeyName(name); err != nil {
		current.apiKeyInputNotice = "Name is invalid."
		return current.normalized(), nil
	}
	if current.apiKeysMutationRuntime != nil && current.apiKeysMutationRuntime.isBusy() {
		return current, nil
	}
	current.apiKeyFlow = apiKeyFlowCreating
	current.apiKeyInputNotice = ""
	current.contextOffset = 0
	cmd, ok := startAPIKeyCreate(
		current.header.APIKeyActions,
		current.apiKeysMutationRuntime,
		name,
		apiKeyMutationTimeout,
	)
	if !ok {
		current.apiKeyFlow = apiKeyFlowCreateError
		current.apiKeyCreateError = "API key mutation is busy."
		return current.normalized(), nil
	}
	return current.normalized(), cmd
}

func (current model) updateAPIKeyCreateInputKey(key tea.Key) (tea.Model, tea.Cmd) {
	if isEscapeKey(key) {
		current.apiKeyFlow = apiKeyFlowList
		current.apiKeyNotice = "API key creation cancelled."
		current.apiKeyInputName = ""
		current.apiKeyInputNotice = ""
		current.contextOffset = 0
		return current.normalized(), nil
	}
	if key.Code == tea.KeyEnter {
		return current.submitAPIKeyCreate()
	}
	if key.Code == tea.KeyBackspace {
		if len(current.apiKeyInputName) > 0 {
			_, size := utf8.DecodeLastRuneInString(current.apiKeyInputName)
			current.apiKeyInputName = current.apiKeyInputName[:len(current.apiKeyInputName)-size]
			current.apiKeyInputNotice = ""
		}
		return current.normalized(), nil
	}
	if printableSearchText(key.Text) {
		current.apiKeyInputName += key.Text
		current.apiKeyInputNotice = ""
		return current.normalized(), nil
	}
	return current, nil
}

func (current model) updateAPIKeyCreatedKey(key tea.Key) (tea.Model, tea.Cmd) {
	if key.Code == 'c' && key.Text == "c" && key.Mod == 0 {
		return current.copyCreatedKey()
	}
	if isAPIKeyDismissKey(key) {
		current.cancelKeyClipboard()
		if current.apiKeyCreatedResult != nil {
			if current.apiKeysMutationRuntime != nil {
				current.apiKeysMutationRuntime.disposeResult(current.apiKeyCreatedResult)
			} else {
				current.apiKeyCreatedResult.Dispose()
			}
			current.apiKeyCreatedResult = nil
		}
		current.apiKeyFlow = apiKeyFlowList
		current.apiKeyNotice = ""
		current.contextOffset = 0
		return current.normalized(), nil
	}
	return current, nil
}

func (current model) updateAPIKeyDeleteConfirmKey(key tea.Key) (tea.Model, tea.Cmd) {
	if isEscapeKey(key) || key.Text == "q" {
		current.apiKeyFlow = apiKeyFlowList
		current.apiKeyDeleteTarget = apiKeyDeleteTarget{}
		current.contextOffset = 0
		return current.normalized(), nil
	}
	if (&current).updateBinaryChoiceKey(key, &current.apiKeyDeleteConfirmationSelection) {
		return current.normalized(), nil
	}
	if key.Code == tea.KeyEnter {
		if current.apiKeyDeleteConfirmationSelection == 0 {
			current.apiKeyFlow = apiKeyFlowList
			current.apiKeyDeleteTarget = apiKeyDeleteTarget{}
			current.contextOffset = 0
			return current.normalized(), nil
		}
		if current.apiKeysMutationRuntime != nil && current.apiKeysMutationRuntime.isBusy() {
			return current, nil
		}
		current.apiKeyFlow = apiKeyFlowDeleting
		current.contextOffset = 0
		cmd, ok := startAPIKeyDelete(
			current.header.APIKeyActions,
			current.apiKeysMutationRuntime,
			current.apiKeyDeleteTarget.keyID,
			apiKeyMutationTimeout,
		)
		if !ok {
			current.apiKeyFlow = apiKeyFlowDeleteError
			return current.normalized(), nil
		}
		return current.normalized(), cmd
	}
	return current, nil
}

func (current model) updateAPIKeyDeleteErrorKey(key tea.Key) (tea.Model, tea.Cmd) {
	if key.Text == "r" {
		current.apiKeyFlow = apiKeyFlowList
		current.apiKeyDeleteTarget = apiKeyDeleteTarget{}
		current.contextOffset = 0
		var reloadCmd tea.Cmd
		current, reloadCmd = current.triggerAPIKeysLoad()
		return current.normalized(), reloadCmd
	}
	if isAPIKeyDismissKey(key) {
		current.apiKeyFlow = apiKeyFlowList
		current.apiKeyDeleteTarget = apiKeyDeleteTarget{}
		current.contextOffset = 0
		return current.normalized(), nil
	}
	return current, nil
}

func (current model) updateAPIKeyFlowKey(message tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	key := message.Key()
	switch current.apiKeyFlow {
	case apiKeyFlowCreateInput:
		return current.updateAPIKeyCreateInputKey(key)
	case apiKeyFlowCreating:
		if isEscapeKey(key) {
			current = current.cancelActiveAPIKeyMutation()
			current.apiKeyInputName = ""
			return current.normalized(), nil
		}
	case apiKeyFlowCreated:
		return current.updateAPIKeyCreatedKey(key)
	case apiKeyFlowCreateError:
		if isAPIKeyDismissKey(key) {
			current.apiKeyFlow = apiKeyFlowList
			current.apiKeyCreateError = ""
			current.apiKeyCreateAttemptID = ""
			current.contextOffset = 0
			return current.normalized(), nil
		}
	case apiKeyFlowDeleteConfirm:
		return current.updateAPIKeyDeleteConfirmKey(key)
	case apiKeyFlowDeleting:
		if isEscapeKey(key) {
			current = current.cancelActiveAPIKeyMutation()
			current.apiKeyDeleteTarget = apiKeyDeleteTarget{}
			return current.normalized(), nil
		}
	case apiKeyFlowDeleteError:
		return current.updateAPIKeyDeleteErrorKey(key)
	}
	return current, nil
}

// apiKeyCopyFailureLines fits only safe feedback; raw-key lines stay byte-exact.
func apiKeyCopyFailureLines(lines []string, notice string, width, height int) []string {
	lines = append(lines, wrapClipboardNotice(notice, width)...)
	// Blank spacing and the in-content return hint are optional: the footer
	// already provides Enter/Esc Done, and feedback must not need scrolling.
	for index := len(lines) - 1; index >= 0 && len(lines) > height; index-- {
		if lines[index] == "" || lines[index] == "Press Enter or Esc to return to the key list." {
			lines = append(lines[:index], lines[index+1:]...)
		}
	}
	// The page title already identifies the key, and the narrow warning already
	// explains why it cannot be displayed. Keep that warning and every raw byte.
	for index := len(lines) - 1; index >= 0 && len(lines) > height; index-- {
		if lines[index] == "API Key:" || lines[index] == "Please widen your terminal window to view the full key." {
			lines = append(lines[:index], lines[index+1:]...)
		}
	}
	return lines
}

func (current model) apiKeysContextPresentation() contextPresentation {
	switch current.apiKeyFlow {
	case apiKeyFlowCreateInput:
		return apiKeyCreateInputPresentation(
			current.apiKeyInputName,
			current.apiKeyInputNotice,
		)
	case apiKeyFlowCreating:
		return apiKeyCreatingPresentation(
			current.apiKeyInputName,
		)
	case apiKeyFlowCreated:
		p := apiKeyCreatedPresentation(
			current.apiKeyCreatedResult,
			current.contextContentWidth(),
		)
		if current.keyClipboardNotice != "" && current.keyClipboardNotice != "key copied" {
			p.lines = apiKeyCopyFailureLines(p.lines, current.keyClipboardNotice, current.contextContentWidth(), current.contextHeight())
		}
		return p
	case apiKeyFlowCreateError:
		return apiKeyCreateErrorPresentation(current.apiKeyCreateAttemptID)
	case apiKeyFlowDeleteConfirm:
		return apiKeyDeleteConfirmPresentation(
			current.apiKeyDeleteTarget,
			current.apiKeyDeleteConfirmationSelection,
			current.contextContentWidth(),
		)
	case apiKeyFlowDeleting:
		return apiKeyDeletingPresentation(
			current.apiKeyDeleteTarget,
		)
	case apiKeyFlowDeleteError:
		return apiKeyDeleteErrorPresentation()
	default:
		return apiKeysPresentationWithNotice(
			current.apiKeys,
			current.apiKeySelection,
			current.contextContentWidth(),
			current.header.APIBaseURL,
			current.apiKeyNotice,
		)
	}
}

func (current model) apiKeyFlowKeyHints() ([]keyHint, bool) {
	switch current.apiKeyFlow {
	case apiKeyFlowCreateInput:
		return []keyHint{
			{key: "Type", action: "Name"},
			{key: "Backspace", action: "Delete"},
			{key: "Enter", action: "Create"},
			{key: "Esc", action: "Cancel", footerMustShow: true},
		}, true
	case apiKeyFlowCreating:
		return []keyHint{
			{key: "Esc", action: "Cancel"},
			{key: "ctrl+c", action: "Interrupt", footerMustShow: true},
		}, true
	case apiKeyFlowCreated:
		return []keyHint{
			{key: "c", action: "Copy key"},
			{key: "Enter", action: "Done"},
			{key: "Esc", action: "Done", footerMustShow: true},
		}, true
	case apiKeyFlowCreateError:
		return []keyHint{
			{key: "Enter", action: "Back"},
			{key: "Esc", action: "Back", footerMustShow: true},
		}, true
	case apiKeyFlowDeleteConfirm:
		return []keyHint{
			{
				key:        "↑/↓",
				action:     "Choose",
				helpKeys:   []string{"↑", "↓"},
				helpAction: "Choose cancel or confirm",
			},
			{
				key:        "Enter",
				action:     "Select",
				helpAction: "Select the highlighted choice",
			},
			{
				key:            "Esc",
				action:         "Cancel",
				helpAction:     "Cancel deletion",
				footerMustShow: true,
			},
		}, true
	case apiKeyFlowDeleting:
		return []keyHint{
			{key: "Esc", action: "Cancel"},
			{key: "ctrl+c", action: "Interrupt", footerMustShow: true},
		}, true
	case apiKeyFlowDeleteError:
		return []keyHint{
			{key: "r", action: "Reload"},
			{key: "Enter", action: "Back"},
			{key: "Esc", action: "Back", footerMustShow: true},
		}, true
	}
	return nil, false
}

func (current model) apiKeysListKeyHints(hints []keyHint) []keyHint {
	hints = append(hints, keyHint{
		key:        "c",
		action:     "Create",
		helpAction: "Create a new API key",
	})
	if current.apiKeys.state == apiKeysReady && len(current.apiKeys.rows) > 0 {
		hints = append(hints, keyHint{
			key:        "d",
			action:     "Delete",
			helpAction: "Delete the selected API key",
		})
	}
	hints = append(hints, keyHint{
		key:        "r",
		action:     "Reload",
		helpAction: "Reload API keys",
	})
	return hints
}

func (current model) apiKeysNavigationKeyHints(hints []keyHint) []keyHint {
	if len(current.apiKeys.rows) > 1 {
		hints = append(hints,
			keyHint{
				key:        "↑/w",
				action:     "Up",
				helpKeys:   []string{"↑", "w"},
				helpAction: "Select the previous API key",
			},
			keyHint{
				key:        "↓/s",
				action:     "Down",
				helpKeys:   []string{"↓", "s"},
				helpAction: "Select the next API key",
			},
		)
	}
	return hints
}
