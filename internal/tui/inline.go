package tui

import (
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
	"unicode"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/colorprofile"
)

const (
	inlinePulseInterval = 400 * time.Millisecond
	inlineBarWidth      = 16
	inlineIndent        = 2
	inlineDetailIndent  = 6
	inlineMinDuration   = time.Second

	inlineHideCursor = "\x1b[?25l"
	inlineShowCursor = "\x1b[?25h"
	inlineEraseLine  = "\r\x1b[2K"
)

// InlineHeader is the title of an inline lifecycle run.
type InlineHeader struct {
	// Action names the running command, for example "install".
	Action string
	// From is the installed version, or the version being installed.
	From string
	// To is the target version of an update or a rollback.
	To string
}

// StepStatus is the terminal status of an inline step.
type StepStatus uint8

const (
	stepActive StepStatus = iota

	// StepDone marks a completed step.
	StepDone
	// StepWarning marks a step that completed with a warning.
	StepWarning
	// StepFailed marks a step that failed.
	StepFailed
)

// Progress is a transfer progress report. A non-positive Total means the size
// is unknown.
type Progress struct {
	Done  int64
	Total int64
}

// InlineOptions carries the injected dependencies of an [InlineView].
type InlineOptions struct {
	// Now returns the current time. A nil Now uses time.Now.
	Now func() time.Time
	// Ticks drives the pulse animation. A nil Ticks makes the view own a
	// 400 ms ticker that Close stops.
	Ticks <-chan time.Time
	// NoHeader suppresses the title for callers that already wrote it.
	NoHeader bool
}

// InlineView renders a short-lived lifecycle run in place. It never queries the
// terminal and it draws with cursor movement and line erasure only. In animated
// modes a single goroutine owned by the view performs every write; Close joins
// it and restores the cursor.
type InlineView struct {
	mu     sync.Mutex
	sink   io.Writer
	mode   OutputMode
	styles styleSheet
	header InlineHeader
	opts   InlineOptions

	steps   []inlineStep
	next    string
	hasNext bool

	frameLines int
	lastFrame  string
	begun      bool
	started    bool
	closed     bool
	pulse      bool
	err        error

	wake  chan struct{}
	quit  chan struct{}
	done  chan struct{}
	drawn chan struct{}
}

type inlineStep struct {
	status      StepStatus
	text        string
	started     time.Time
	elapsed     time.Duration
	progress    Progress
	hasProgress bool
	details     []string
}

type inlineSegment struct {
	style lipgloss.Style
	text  string
}

type inlineSymbols struct {
	pulseOn   string
	pulseOff  string
	done      string
	warning   string
	failed    string
	separator string
	arrow     string
	ellipsis  string
	barFull   string
	barHead   string
	barTrack  string
}

// NewInlineView builds an inline lifecycle view writing to w.
func NewInlineView(
	w io.Writer,
	mode OutputMode,
	header InlineHeader,
	options InlineOptions,
) *InlineView {
	if options.Now == nil {
		options.Now = time.Now
	}
	view := &InlineView{
		mode:   mode,
		styles: newStyleSheet(mode.Dark, mode.Color && !mode.Plain, mode.Plain, mode.Profile, mode.BackgroundKnown),
		header: InlineHeader{
			Action: inlineSafeText(header.Action, mode.ASCII),
			From:   inlineSafeText(header.From, mode.ASCII),
			To:     inlineSafeText(header.To, mode.ASCII),
		},
		opts:  options,
		wake:  make(chan struct{}, 1),
		quit:  make(chan struct{}),
		done:  make(chan struct{}),
		drawn: make(chan struct{}, 1),
	}
	view.sink = w
	if mode.Color && mode.Profile >= colorprofile.ANSI && mode.Profile < colorprofile.TrueColor {
		view.sink = &colorprofile.Writer{Forward: w, Profile: mode.Profile}
	}
	return view
}

// SetVersions updates a discovered update target without losing rendered steps.
func (view *InlineView) SetVersions(from, to string) {
	view.mu.Lock()
	defer view.mu.Unlock()
	if view.closed {
		return
	}
	view.header.From = inlineSafeText(from, view.mode.ASCII)
	view.header.To = inlineSafeText(to, view.mode.ASCII)
	view.markDirtyLocked()
}

// Begin starts rendering. It is a no-op after the first call and after Close.
func (view *InlineView) Begin() {
	view.mu.Lock()
	if view.closed || view.begun {
		view.mu.Unlock()
		return
	}
	view.begun = true
	if view.mode.Plain {
		view.mu.Unlock()
		return
	}
	view.writeLocked(inlineHideCursor)
	if view.err != nil {
		view.mu.Unlock()
		return
	}
	var ticker *time.Ticker
	tick := view.opts.Ticks
	if tick == nil {
		ticker = time.NewTicker(inlinePulseInterval)
		tick = ticker.C
	}
	view.started = true
	view.markDirtyLocked()
	view.mu.Unlock()
	go view.run(tick, ticker)
}

// BeginStep appends the running step.
func (view *InlineView) BeginStep(text string) {
	view.mu.Lock()
	defer view.mu.Unlock()
	if view.closed {
		return
	}
	view.steps = append(view.steps, inlineStep{
		status:  stepActive,
		text:    inlineSafeText(text, view.mode.ASCII),
		started: view.opts.Now(),
	})
	view.markDirtyLocked()
}

// Progress updates the running step.
func (view *InlineView) Progress(progress Progress) {
	view.mu.Lock()
	defer view.mu.Unlock()
	if view.closed || view.activeStepLocked() < 0 {
		return
	}
	step := &view.steps[len(view.steps)-1]
	step.progress = progress
	step.hasProgress = true
	view.markDirtyLocked()
}

// EndStep finishes the running step with a terminal status.
func (view *InlineView) EndStep(status StepStatus, text string) {
	view.mu.Lock()
	defer view.mu.Unlock()
	if view.closed {
		return
	}
	if view.activeStepLocked() < 0 {
		view.noteLocked(status, text)
		return
	}
	step := &view.steps[len(view.steps)-1]
	step.status = status
	step.text = inlineSafeText(text, view.mode.ASCII)
	step.hasProgress = false
	step.progress = Progress{}
	if !step.started.IsZero() {
		step.elapsed = view.opts.Now().Sub(step.started)
	}
	if view.mode.Plain {
		view.writePlainLocked(status, step.text, step.elapsed)
		return
	}
	view.markDirtyLocked()
}

// Note appends a completed line without touching the running step.
func (view *InlineView) Note(status StepStatus, text string) {
	view.mu.Lock()
	defer view.mu.Unlock()
	if view.closed {
		return
	}
	view.noteLocked(status, text)
}

// Detail appends an indented continuation line to the last step.
func (view *InlineView) Detail(text string) {
	view.mu.Lock()
	defer view.mu.Unlock()
	if view.closed || len(view.steps) == 0 {
		return
	}
	text = inlineSafeText(text, view.mode.ASCII)
	view.steps[len(view.steps)-1].details = append(view.steps[len(view.steps)-1].details, text)
	if view.mode.Plain {
		view.writeLocked(view.plainPrefix(stepActive) + inlineFoldASCII(text, true) + "\n")
		return
	}
	view.markDirtyLocked()
}

// Next sets the next-step line shown below the body.
func (view *InlineView) Next(text string) {
	view.mu.Lock()
	defer view.mu.Unlock()
	if view.closed {
		return
	}
	view.next = inlineSafeText(text, view.mode.ASCII)
	view.hasNext = true
	if view.mode.Plain {
		return
	}
	view.markDirtyLocked()
}

// Prompt suspends renderer writes while the caller owns a single terminal line.
// It flushes the plan and leaves it in scrollback before rendering later steps.
func (view *InlineView) Prompt(read func() error) error {
	view.mu.Lock()
	defer view.mu.Unlock()
	if view.closed || read == nil {
		return io.ErrClosedPipe
	}
	if !view.mode.Plain {
		view.drawLocked()
		view.writeLocked(inlineShowCursor)
	}
	if view.err != nil {
		return view.err
	}
	err := read()
	if !view.mode.Plain {
		view.frameLines, view.lastFrame = 0, ""
		view.writeLocked(inlineHideCursor)
	}
	return err
}

// Close stops rendering, restores the cursor, and returns the first write
// error. It is idempotent and every later call is a no-op.
func (view *InlineView) Close() error {
	view.mu.Lock()
	if view.closed {
		err := view.err
		view.mu.Unlock()
		return err
	}
	view.closed = true
	started := view.started
	view.mu.Unlock()

	if started {
		close(view.quit)
		<-view.done
		view.mu.Lock()
		defer view.mu.Unlock()
		view.drawLocked()
		view.writeLocked(inlineShowCursor)
		return view.err
	}

	view.mu.Lock()
	defer view.mu.Unlock()
	if view.mode.Plain && view.hasNext {
		view.writeLocked(view.plainPrefix(stepActive) + "next: " + inlineFoldASCII(view.next, true) + "\n")
	}
	return view.err
}

func (view *InlineView) run(tick <-chan time.Time, ticker *time.Ticker) {
	if ticker != nil {
		defer ticker.Stop()
	}
	defer close(view.done)
	for {
		select {
		case <-view.quit:
			return
		case <-view.wake:
			view.render(false)
		case <-tick:
			view.render(true)
		}
	}
}

func (view *InlineView) render(advancePulse bool) {
	view.mu.Lock()
	if view.closed {
		view.mu.Unlock()
		return
	}
	if advancePulse && view.activeStepLocked() >= 0 {
		view.pulse = !view.pulse
	}
	view.drawLocked()
	view.mu.Unlock()
	select {
	case view.drawn <- struct{}{}:
	default:
	}
}

func (view *InlineView) markDirtyLocked() {
	if !view.started {
		return
	}
	select {
	case view.wake <- struct{}{}:
	default:
	}
}

func (view *InlineView) drawLocked() {
	if view.err != nil {
		return
	}
	frame := view.renderFrameLocked()
	content := strings.Join(frame, "\n")
	if content == view.lastFrame {
		return
	}
	var builder strings.Builder
	if view.frameLines > 0 {
		builder.WriteString(inlineCursorUp(view.frameLines))
	}
	for _, line := range frame {
		builder.WriteString(inlineEraseLine)
		builder.WriteString(line)
		builder.WriteByte('\n')
	}
	view.frameLines = len(frame)
	view.lastFrame = content
	view.writeLocked(builder.String())
}

func (view *InlineView) writeLocked(text string) {
	if text == "" || view.err != nil {
		return
	}
	if _, err := io.WriteString(view.sink, text); err != nil {
		view.err = err
	}
}

func (view *InlineView) noteLocked(status StepStatus, text string) {
	if status == stepActive {
		status = StepDone
	}
	text = inlineSafeText(text, view.mode.ASCII)
	view.steps = append(view.steps, inlineStep{status: status, text: text})
	if view.mode.Plain {
		view.writePlainLocked(status, text, 0)
		return
	}
	view.markDirtyLocked()
}

func (view *InlineView) activeStepLocked() int {
	if len(view.steps) == 0 {
		return -1
	}
	if view.steps[len(view.steps)-1].status != stepActive {
		return -1
	}
	return len(view.steps) - 1
}

func (view *InlineView) plainPrefix(status StepStatus) string {
	prefix := "w8ro"
	if view.header.Action != "" {
		prefix += " " + view.header.Action
	}
	prefix += ": "
	switch status {
	case StepWarning:
		prefix += "warning: "
	case StepFailed:
		prefix += "error: "
	}
	return prefix
}

func (view *InlineView) writePlainLocked(status StepStatus, text string, elapsed time.Duration) {
	if elapsed > inlineMinDuration {
		text += " (" + inlineFormatDuration(elapsed) + ")"
	}
	view.writeLocked(view.plainPrefix(status) + inlineFoldASCII(text, true) + "\n")
}

func (view *InlineView) renderFrameLocked() []string {
	symbols := inlineSymbolsFor(view.mode)
	limit := view.mode.ClipWidth()
	lines := make([]string, 0, len(view.steps)+3)
	if !view.opts.NoHeader {
		lines = append(lines, view.renderLine(0, view.titleSegments(symbols), limit))
	}
	for index := range view.steps {
		step := &view.steps[index]
		segments := view.stepSegments(step, symbols)
		continuation := inlineIndent + lipgloss.Width(segments[0].text) + 1
		lines = append(lines, view.renderBodyLines(inlineIndent, continuation, segments, limit)...)
		for _, detail := range step.details {
			lines = append(lines, view.renderBodyLines(
				inlineDetailIndent,
				inlineDetailIndent,
				[]inlineSegment{{
					style: view.styles.headerVersion,
					text:  inlineFoldASCII(detail, view.mode.ASCII),
				}},
				limit,
			)...)
		}
	}
	if view.hasNext {
		if len(lines) > 0 {
			lines = append(lines, "")
		}
		lines = append(lines, view.renderBodyLines(inlineIndent, inlineIndent+len("Next: "), view.nextSegments(), limit)...)
	}
	return lines
}

func (view *InlineView) titleSegments(symbols inlineSymbols) []inlineSegment {
	version := inlineFoldASCII(view.header.From, view.mode.ASCII)
	if view.header.To != "" {
		version += symbols.arrow + inlineFoldASCII(view.header.To, view.mode.ASCII)
	}
	rest := version
	if action := inlineFoldASCII(view.header.Action, view.mode.ASCII); action != "" {
		if rest != "" {
			rest += symbols.separator
		}
		rest += action
	}
	segments := []inlineSegment{{style: view.styles.headerProduct, text: "w8ro"}}
	if rest != "" {
		segments = append(segments, inlineSegment{style: view.styles.headerVersion, text: " " + rest})
	}
	return segments
}

func (view *InlineView) nextSegments() []inlineSegment {
	return []inlineSegment{
		{style: view.styles.headerVersion, text: "Next:"},
		{style: view.styles.page, text: " " + inlineFoldASCII(view.next, view.mode.ASCII)},
	}
}

func (view *InlineView) stepSegments(step *inlineStep, symbols inlineSymbols) []inlineSegment {
	segments := make([]inlineSegment, 0, 4)
	switch step.status {
	case StepDone:
		segments = append(segments, inlineSegment{style: view.styles.statusOK, text: symbols.done})
	case StepWarning:
		segments = append(segments, inlineSegment{style: view.styles.statusWarn, text: symbols.warning})
	case StepFailed:
		segments = append(segments, inlineSegment{style: view.styles.statusError, text: symbols.failed})
	default:
		glyph := symbols.pulseOn
		if view.pulse {
			glyph = symbols.pulseOff
		}
		segments = append(segments, inlineSegment{style: view.styles.statusLoading, text: glyph})
	}
	segments = append(segments, inlineSegment{
		style: view.styles.page,
		text:  " " + inlineFoldASCII(step.text, view.mode.ASCII),
	})
	if step.status != stepActive && step.elapsed > inlineMinDuration {
		segments = append(segments, inlineSegment{
			style: view.styles.headerVersion,
			text:  " (" + inlineFormatDuration(step.elapsed) + ")",
		})
	}
	if step.status == stepActive && step.hasProgress {
		segments = append(segments, view.progressSegments(step.progress, symbols)...)
	}
	return segments
}

func (view *InlineView) progressSegments(progress Progress, symbols inlineSymbols) []inlineSegment {
	segments := []inlineSegment{{style: view.styles.page, text: "  "}}
	if view.mode.Bar && progress.Total > 0 {
		segments = append(segments, inlineBarSegments(progress, view.styles, symbols)...)
		segments = append(segments, inlineSegment{style: view.styles.page, text: "  "})
	}
	segments = append(segments, inlineSegment{
		style: view.styles.headerVersion,
		text:  inlineProgressMetrics(progress, symbols),
	})
	return segments
}

func (view *InlineView) renderLine(indent int, segments []inlineSegment, limit int) string {
	if limit > 0 && indent >= limit {
		return ""
	}
	budget := 0
	if limit > 0 {
		budget = limit - indent
	}
	return strings.Repeat(" ", indent) +
		view.renderSegments(segments, budget, limit > 0, inlineSymbolsFor(view.mode).ellipsis)
}

func (view *InlineView) renderSegments(
	segments []inlineSegment,
	budget int,
	limited bool,
	ellipsis string,
) string {
	var builder strings.Builder
	if !limited {
		for _, segment := range segments {
			builder.WriteString(view.styles.segment(segment.style, segment.text))
		}
		return builder.String()
	}
	total := 0
	for _, segment := range segments {
		total += lipgloss.Width(segment.text)
	}
	if total <= budget {
		for _, segment := range segments {
			builder.WriteString(view.styles.segment(segment.style, segment.text))
		}
		return builder.String()
	}
	marker := ellipsis
	available := budget - lipgloss.Width(marker)
	if available < 0 {
		marker = ""
		available = budget
	}
	used := 0
	markerStyle := view.styles.page
	for _, segment := range segments {
		if used >= available {
			break
		}
		text, width := inlineClipCells(segment.text, available-used)
		markerStyle = segment.style
		if text != "" {
			builder.WriteString(view.styles.segment(segment.style, text))
			used += width
		}
		if text != segment.text {
			// A clipped segment ends the line so no later segment can follow
			// the ellipsis out of order.
			break
		}
	}
	if marker != "" {
		builder.WriteString(view.styles.segment(markerStyle, marker))
	}
	return builder.String()
}

func inlineCursorUp(lines int) string {
	return fmt.Sprintf("\x1b[%dA", lines)
}

func inlineSymbolsFor(mode OutputMode) inlineSymbols {
	if mode.ASCII {
		return inlineSymbols{
			pulseOn:   "*",
			pulseOff:  "o",
			done:      "[ok]",
			warning:   "[!]",
			failed:    "[x]",
			separator: " - ",
			arrow:     " -> ",
			ellipsis:  "...",
			barFull:   "=",
			barHead:   ">",
			barTrack:  "-",
		}
	}
	return inlineSymbols{
		pulseOn:   "●",
		pulseOff:  "○",
		done:      "✓",
		warning:   "!",
		failed:    "✗",
		separator: " · ",
		arrow:     " → ",
		ellipsis:  "…",
		barFull:   "━",
		barHead:   "╸",
		barTrack:  "─",
	}
}

var inlineASCIIFolding = map[rune]string{
	'·': "-",
	'→': "->",
	'…': "...",
	'✓': "[ok]",
	'✗': "[x]",
	'●': "*",
	'○': "o",
}

func inlineFoldASCII(text string, ascii bool) string {
	if !ascii {
		return text
	}
	var builder strings.Builder
	for _, character := range text {
		if replacement, found := inlineASCIIFolding[character]; found {
			builder.WriteString(replacement)
			continue
		}
		builder.WriteRune(character)
	}
	return builder.String()
}

// inlineClipCells returns the longest prefix of text that fits in limit cells
// together with the width it occupies. Widths are measured on the accumulated
// prefix so grapheme clusters such as a symbol plus a variation selector keep
// their real cell count. It never splits an escape sequence because it runs on
// plain text before styling.
func inlineClipCells(text string, limit int) (string, int) {
	if limit <= 0 || text == "" {
		return "", 0
	}
	clipped := ""
	used := 0
	for _, character := range text {
		candidate := clipped + string(character)
		width := lipgloss.Width(candidate)
		if width > limit {
			break
		}
		clipped, used = candidate, width
	}
	return clipped, used
}

// inlineSafeText replaces control and invisible formatting characters with a
// visible placeholder. Caller text is measured and styled after this pass, so
// it can never move the cursor, split a line, or reach the terminal raw.
func inlineSafeText(value string, ascii bool) string {
	placeholder := '\ufffd'
	if ascii {
		placeholder = '?'
	}
	return strings.Map(func(character rune) rune {
		if unicode.IsControl(character) || unicode.Is(unicode.Cf, character) {
			return placeholder
		}
		return character
	}, value)
}

func inlineBarSegments(
	progress Progress,
	styles styleSheet,
	symbols inlineSymbols,
) []inlineSegment {
	percent := int64(0)
	if progress.Total > 0 {
		percent = min(max(progress.Done*100/progress.Total, 0), 100)
	}
	full := int(percent * inlineBarWidth / 100)
	head := full < inlineBarWidth
	track := inlineBarWidth - full
	if head {
		track--
	}
	segments := make([]inlineSegment, 0, 3)
	if full > 0 {
		segments = append(segments, inlineSegment{
			style: styles.quotaGaugeAccent,
			text:  strings.Repeat(symbols.barFull, full),
		})
	}
	if head {
		segments = append(segments, inlineSegment{style: styles.quotaGaugeAccent, text: symbols.barHead})
	}
	if track > 0 {
		segments = append(segments, inlineSegment{
			style: styles.quotaGaugeTrack,
			text:  strings.Repeat(symbols.barTrack, track),
		})
	}
	return segments
}

func inlineProgressMetrics(progress Progress, symbols inlineSymbols) string {
	if progress.Total <= 0 {
		return inlineMegabytes(progress.Done) + " MB"
	}
	percent := min(max(progress.Done*100/progress.Total, 0), 100)
	return fmt.Sprintf(
		"%d%%%s%.1f / %s MB",
		percent,
		symbols.separator,
		inlineMegabyteCount(progress.Done),
		inlineMegabytes(progress.Total),
	)
}

func inlineMegabyteCount(size int64) float64 {
	return float64(size) / (1 << 20)
}

func inlineMegabytes(size int64) string {
	return fmt.Sprintf("%.1f", inlineMegabyteCount(size))
}

func inlineFormatDuration(duration time.Duration) string {
	duration = duration.Truncate(100 * time.Millisecond)
	if duration < time.Minute {
		return fmt.Sprintf("%.1fs", duration.Seconds())
	}
	return fmt.Sprintf("%dm%02ds", duration/time.Minute, (duration%time.Minute)/time.Second)
}
