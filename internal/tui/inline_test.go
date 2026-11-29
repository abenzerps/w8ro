package tui

import (
	"bytes"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/colorprofile"
)

var errInlineWriteFailed = errors.New("inline write failed")

func TestInlineViewBarMatchesQuotaGaugeGeometry(t *testing.T) {
	styles := knownStyleSheet(true, true, false)
	symbols := inlineSymbolsFor(OutputMode{})
	for _, percent := range []int64{0, 1, 25, 50, 68, 99, 100} {
		segments := inlineBarSegments(Progress{Done: percent, Total: 100}, styles, symbols)
		var text strings.Builder
		for _, segment := range segments {
			text.WriteString(segment.text)
		}
		got := text.String()
		if width := lipgloss.Width(got); width != inlineBarWidth {
			t.Fatalf("bar for %d%% is %d cells wide, want %d", percent, width, inlineBarWidth)
		}
		remaining := percent * 10_000
		want := inlineStripSGR(quotaGauge(&remaining, inlineBarWidth, styles))
		if got != want {
			t.Fatalf("bar for %d%% = %q, want the quota gauge geometry %q", percent, got, want)
		}
	}
}

func TestInlineViewDurationThreshold(t *testing.T) {
	tests := []struct {
		elapsed time.Duration
		want    string
	}{
		{elapsed: 900 * time.Millisecond, want: ""},
		{elapsed: time.Second, want: ""},
		{elapsed: 1400 * time.Millisecond, want: " (1.4s)"},
		{elapsed: 61_200 * time.Millisecond, want: " (1m01s)"},
	}
	for _, test := range tests {
		duration := test.elapsed
		scene := inlineScene{
			header: InlineHeader{Action: "update", From: "v1.4.2", To: "v1.5.0"},
			actions: []inlineAction{
				{kind: actionBegin, text: "Downloading v1.5.0"},
				{kind: actionWait, delta: duration},
				{kind: actionEnd, status: StepDone, text: "Downloaded v1.5.0"},
			},
		}
		frames := runInlineScene(t, scene, inlineGoldenMode(t, "dark", scene))
		last := frames[len(frames)-1][1]
		if !strings.Contains(last, "Downloaded v1.5.0") {
			t.Fatalf("last frame line = %q, want the download summary", last)
		}
		got := strings.Contains(last, "(")
		if test.want == "" {
			if got {
				t.Fatalf("elapsed %s rendered a duration in %q", duration, last)
			}
			continue
		}
		if !strings.Contains(last, test.want) {
			t.Fatalf("elapsed %s rendered %q, want suffix %q", duration, last, test.want)
		}
	}
}

func TestInlineViewPlainOutputFormat(t *testing.T) {
	scene := inlineScene{
		header: InlineHeader{Action: "install"},
		actions: []inlineAction{
			{kind: actionNext, text: "run 'w8ro'."},
			{kind: actionNote, status: StepDone, text: "PATH already configured in ~/.zshrc"},
			{kind: actionNote, status: StepWarning, text: "Could not update ~/.zshrc; add this line to it:"},
			{kind: actionDetail, text: `export PATH="$HOME/.local/bin:$PATH"`},
			{
				kind:   actionNote,
				status: StepFailed,
				text:   "Service did not start. Run 'w8ro service status'. (service_failed)",
			},
		},
	}
	frames := runInlineScene(t, scene, inlineGoldenMode(t, "plain", scene))
	want := []string{
		"w8ro install: PATH already configured in ~/.zshrc",
		"w8ro install: warning: Could not update ~/.zshrc; add this line to it:",
		`w8ro install: export PATH="$HOME/.local/bin:$PATH"`,
		"w8ro install: error: Service did not start. Run 'w8ro service status'. (service_failed)",
		"w8ro install: next: run 'w8ro'.",
	}
	if len(frames) != 1 || !inlineStringSlicesEqual(frames[0], want) {
		t.Fatalf("plain output = %q, want %q", frames, want)
	}
}

func TestInlineViewClipsStyledAndWideLines(t *testing.T) {
	tests := []struct {
		name  string
		mode  string
		text  string
		width int
		want  string
	}{
		{
			name:  "styled ascii line",
			mode:  "dark",
			text:  "Installed binary to ~/.local/bin/w8ro and updated the PATH block",
			width: 40,
			want:  "…",
		},
		{
			name:  "wide characters",
			mode:  "dark",
			text:  "日本語のダウンロードが完了しました。セットアップを続けます",
			width: 40,
			want:  "…",
		},
		{
			name:  "ascii marker",
			mode:  "ascii",
			text:  "Installed binary to ~/.local/bin/w8ro and updated the PATH block",
			width: 40,
			want:  "...",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			scene := inlineScene{
				width:  test.width,
				header: InlineHeader{Action: "install", From: "v1.4.2"},
				actions: []inlineAction{
					{kind: actionNote, status: StepDone, text: test.text},
				},
			}
			mode := inlineGoldenMode(t, test.mode, scene)
			limit := mode.ClipWidth()
			frames := runInlineScene(t, scene, mode)
			for _, frame := range frames {
				for _, line := range frame {
					if width := lipgloss.Width(line); width > limit {
						t.Fatalf("line %q is %d cells wide, want at most %d", line, width, limit)
					}
				}
			}
			last := frames[len(frames)-2][1]
			if !strings.HasSuffix(inlineStripSGR(last), test.want) {
				t.Fatalf("clipped line %q does not end with %q", last, test.want)
			}
		})
	}
}

func TestInlineViewNarrowTerminalHidesBar(t *testing.T) {
	scene := inlineScene{
		width:  59,
		header: InlineHeader{Action: "update", From: "v1.4.2", To: "v1.5.0"},
		actions: []inlineAction{
			{kind: actionBegin, text: "Downloading v1.5.0"},
			{kind: actionProgress, progress: Progress{Done: 9_126_806, Total: 13_421_773}},
		},
	}
	raw := string(runInlineSceneBuffer(t, scene, inlineGoldenMode(t, "dark", scene)))
	if strings.ContainsAny(raw, "━╸─") {
		t.Fatalf("narrow terminal rendered a progress bar: %q", raw)
	}
	if !strings.Contains(raw, "68%") {
		t.Fatalf("narrow terminal dropped the percentage: %q", raw)
	}
}

func TestInlineViewUnknownSizeShowsOnlyMegabytes(t *testing.T) {
	scene := inlineScene{
		header: InlineHeader{Action: "update", From: "v1.4.2", To: "v1.5.0"},
		actions: []inlineAction{
			{kind: actionBegin, text: "Downloading v1.5.0"},
			{kind: actionProgress, progress: Progress{Done: 3_565_056}},
		},
	}
	frames := runInlineScene(t, scene, inlineGoldenMode(t, "dark", scene))
	last := inlineStripSGR(frames[len(frames)-1][1])
	if !strings.Contains(last, "3.4 MB") {
		t.Fatalf("unknown size line %q has no megabyte count", last)
	}
	if strings.ContainsAny(last, "━╸─") || strings.Contains(last, "%") {
		t.Fatalf("unknown size line %q rendered a bar or a percentage", last)
	}
}

func TestInlineViewCloseIsIdempotentAndFinal(t *testing.T) {
	var buffer bytes.Buffer
	ticks := make(chan time.Time)
	view := NewInlineView(&buffer, inlineGoldenMode(t, "dark", inlineScene{}), InlineHeader{
		Action: "install",
		From:   "v1.4.2",
	}, InlineOptions{Now: time.Now, Ticks: ticks})
	view.Begin()
	awaitInlineFrame(t, view)
	view.Note(StepDone, "Installed binary to ~/.local/bin/w8ro")
	awaitInlineFrame(t, view)

	if err := view.Close(); err != nil {
		t.Fatalf("Close() = %v", err)
	}
	closed := buffer.Len()
	if err := view.Close(); err != nil {
		t.Fatalf("second Close() = %v", err)
	}
	if buffer.Len() != closed {
		t.Fatalf("second Close() wrote %d bytes", buffer.Len()-closed)
	}
	view.Note(StepDone, "late")
	view.BeginStep("late")
	view.Progress(Progress{Done: 1, Total: 2})
	view.Next("late")
	view.Detail("late")
	if buffer.Len() != closed {
		t.Fatalf("calls after Close() wrote %d bytes", buffer.Len()-closed)
	}
	if !strings.HasSuffix(buffer.String(), inlineShowCursor) {
		t.Fatalf("stream does not end with the cursor show sequence")
	}
	frames := parseInlineStream(t, buffer.Bytes(), false)
	last := frames[len(frames)-1]
	if !strings.Contains(last[1], "Installed binary to ~/.local/bin/w8ro") {
		t.Fatalf("last frame %q lost the final step", last)
	}
	if strings.Contains(inlineFormatFrames(frames), "late") {
		t.Fatalf("calls after Close() reached the output")
	}
}

func TestInlineViewCloseBeforeBegin(t *testing.T) {
	var buffer bytes.Buffer
	view := NewInlineView(&buffer, inlineGoldenMode(t, "dark", inlineScene{}), InlineHeader{
		Action: "install",
	}, InlineOptions{Now: time.Now})
	if err := view.Close(); err != nil {
		t.Fatalf("Close() = %v", err)
	}
	if buffer.Len() != 0 {
		t.Fatalf("Close() before Begin() wrote %q", buffer.String())
	}
	view.Begin()
	if buffer.Len() != 0 {
		t.Fatalf("Begin() after Close() wrote %q", buffer.String())
	}
}

type inlineFailingWriter struct {
	writes int
	failAt int
}

func (writer *inlineFailingWriter) Write(data []byte) (int, error) {
	writer.writes++
	if writer.writes >= writer.failAt {
		return 0, errInlineWriteFailed
	}
	return len(data), nil
}

func TestInlineViewWriteErrorStopsRendering(t *testing.T) {
	writer := &inlineFailingWriter{failAt: 2}
	ticks := make(chan time.Time)
	view := NewInlineView(writer, inlineGoldenMode(t, "dark", inlineScene{}), InlineHeader{
		Action: "install",
	}, InlineOptions{Now: time.Now, Ticks: ticks})
	view.Begin()
	view.Note(StepDone, "first")
	view.Note(StepDone, "second")
	view.Next("done")
	err := view.Close()
	if !errors.Is(err, errInlineWriteFailed) {
		t.Fatalf("Close() = %v, want the write error", err)
	}
	if writer.writes != 2 {
		t.Fatalf("writer saw %d writes after the failure, want 2", writer.writes)
	}
}

func TestInlineViewConcurrentUpdates(t *testing.T) {
	var buffer bytes.Buffer
	ticks := make(chan time.Time)
	view := NewInlineView(&buffer, inlineGoldenMode(t, "dark", inlineScene{}), InlineHeader{
		Action: "update",
		From:   "v1.4.2",
		To:     "v1.5.0",
	}, InlineOptions{Now: time.Now, Ticks: ticks})
	view.Begin()
	awaitInlineFrame(t, view)

	var writers sync.WaitGroup
	writers.Add(3)
	go func() {
		defer writers.Done()
		for index := 0; index < 40; index++ {
			view.BeginStep("Downloading v1.5.0")
			view.Progress(Progress{Done: int64(index), Total: 40})
			view.EndStep(StepDone, "Downloaded v1.5.0")
		}
	}()
	go func() {
		defer writers.Done()
		for index := 0; index < 40; index++ {
			view.Note(StepWarning, "warning")
			view.Detail("detail")
		}
	}()
	go func() {
		defer writers.Done()
		for index := 0; index < 40; index++ {
			view.Next("verify the checksum")
		}
	}()

	stop := make(chan struct{})
	tickerDone := make(chan struct{})
	go func() {
		defer close(tickerDone)
		for {
			select {
			case ticks <- time.Now():
			case <-stop:
				return
			}
		}
	}()
	writers.Wait()
	close(stop)
	<-tickerDone
	if err := view.Close(); err != nil {
		t.Fatalf("Close() = %v", err)
	}
}

func TestInlineViewANSI256UsesTerminalText(t *testing.T) {
	scene := inlineScene{
		header: InlineHeader{Action: "install", From: "v1.4.2"},
		actions: []inlineAction{
			{kind: actionNote, status: StepDone, text: "Installed binary to ~/.local/bin/w8ro"},
		},
	}
	raw := string(runInlineSceneBuffer(t, scene, inlineGoldenMode(t, "ansi256", scene)))
	if strings.Contains(raw, "38;5;") {
		t.Fatalf("ansi256 fallback writes fixed indexed colour: %q", raw)
	}
	if !testSGRAttribute(raw, "1") {
		t.Fatal("ansi256 lost header bold")
	}
	if strings.Contains(raw, "38;2") || strings.Contains(raw, "48;2") {
		t.Fatalf("ansi256 output has a truecolor sequence: %q", raw)
	}
}

func TestInlineViewPulseAlternates(t *testing.T) {
	scene := inlineScene{
		header: InlineHeader{Action: "install", From: "v1.4.2"},
		actions: []inlineAction{
			{kind: actionBegin, text: "Downloading v1.4.2"},
			{kind: actionTick},
			{kind: actionTick},
		},
	}
	frames := runInlineScene(t, scene, inlineGoldenMode(t, "dark", scene))
	if len(frames) != 4 {
		t.Fatalf("scene rendered %d frames, want 4", len(frames))
	}
	if !strings.Contains(frames[1][1], "●") {
		t.Fatalf("first active frame %q has no filled pulse", frames[1][1])
	}
	if !strings.Contains(frames[2][1], "○") {
		t.Fatalf("second active frame %q has no open pulse", frames[2][1])
	}
	if !strings.Contains(frames[3][1], "●") {
		t.Fatalf("third active frame %q has no filled pulse", frames[3][1])
	}
}

func TestInlineFormattingHelpers(t *testing.T) {
	if got := inlineFormatDuration(1400 * time.Millisecond); got != "1.4s" {
		t.Fatalf("inlineFormatDuration(1.4s) = %q", got)
	}
	if got := inlineFormatDuration(61_200 * time.Millisecond); got != "1m01s" {
		t.Fatalf("inlineFormatDuration(61.2s) = %q", got)
	}
	if text, width := inlineClipCells("日本語", 3); text != "日" || width != 2 {
		t.Fatalf("inlineClipCells(3) = %q/%d, want 日/2", text, width)
	}
	if text, width := inlineClipCells("日本語", 4); text != "日本" || width != 4 {
		t.Fatalf("inlineClipCells(4) = %q/%d, want 日本/4", text, width)
	}
	if text, width := inlineClipCells("abc", 3); text != "abc" || width != 3 {
		t.Fatalf("inlineClipCells(3) = %q/%d, want abc/3", text, width)
	}
	if text, width := inlineClipCells("⚠️abc", 2); text != "⚠️" || width != 2 {
		t.Fatalf("inlineClipCells grapheme = %q/%d, want ⚠️/2", text, width)
	}
	if got := inlineFoldASCII("a · b → c …", true); got != "a - b -> c ..." {
		t.Fatalf("inlineFoldASCII() = %q", got)
	}
	if got := inlineFoldASCII("a · b", false); got != "a · b" {
		t.Fatalf("inlineFoldASCII(false) = %q", got)
	}
	separator := inlineSymbolsFor(OutputMode{})
	if got := inlineProgressMetrics(Progress{Done: 7_250_000, Total: 13_421_773}, separator); got != "54% · 6.9 / 12.8 MB" {
		t.Fatalf("inlineProgressMetrics() = %q", got)
	}
	if got := inlineProgressMetrics(Progress{Done: 3_565_056}, separator); got != "3.4 MB" {
		t.Fatalf("inlineProgressMetrics(unknown size) = %q", got)
	}
}

func TestInlineViewClipsAcrossSegments(t *testing.T) {
	wide := "日本語のダウンロードが完了しました。セットアップを続けます"
	scene := inlineScene{
		width:  30,
		header: InlineHeader{Action: "install", From: "v1.4.2"},
		actions: []inlineAction{
			{kind: actionBegin, text: wide},
			{kind: actionWait, delta: 1400 * time.Millisecond},
			{kind: actionEnd, status: StepDone, text: wide},
		},
	}
	mode := inlineGoldenMode(t, "dark", scene)
	frames := runInlineScene(t, scene, mode)
	last := frames[len(frames)-2][1]
	if width := lipgloss.Width(last); width > mode.ClipWidth() {
		t.Fatalf("clipped line is %d cells wide, want at most %d", width, mode.ClipWidth())
	}
	styles := knownStyleSheet(mode.Dark, mode.Color, false)
	if want := styles.segment(styles.page, "…"); !strings.HasSuffix(last, want) {
		t.Fatalf("clipped line %q does not end with the body-style ellipsis %q", last, want)
	}
	visible := inlineStripSGR(last)
	if strings.Contains(visible, "1.4") || strings.Contains(visible, "(") {
		t.Fatalf("clipped line %q contains characters from the duration segment", visible)
	}
}

func TestInlineViewGraphemeClipWidth(t *testing.T) {
	scene := inlineScene{
		width:  24,
		header: InlineHeader{Action: "install", From: "v1.4.2"},
		actions: []inlineAction{
			{kind: actionNote, status: StepWarning, text: "⚠️ Café résumé: this line is long enough to clip"},
		},
	}
	mode := inlineGoldenMode(t, "dark", scene)
	frames := runInlineScene(t, scene, mode)
	last := frames[len(frames)-2][1]
	if width := lipgloss.Width(last); width > mode.ClipWidth() {
		t.Fatalf("grapheme line is %d cells wide, want at most %d", width, mode.ClipWidth())
	}
	if !strings.HasSuffix(inlineStripSGR(last), "…") {
		t.Fatalf("grapheme line %q is not marked as clipped", inlineStripSGR(last))
	}
}

func TestInlineViewANSIUsesTerminalText(t *testing.T) {
	scene := inlineScene{
		header: InlineHeader{Action: "install", From: "v1.4.2"},
		actions: []inlineAction{
			{kind: actionNote, status: StepDone, text: "Installed binary to ~/.local/bin/w8ro"},
		},
	}
	mode := DetectOutputMode(OutputSnapshot{
		StdoutTTY: true,
		Width:     100,
		Environ:   []string{"TERM=xterm", "LANG=en_US.UTF-8"},
	})
	if mode.Profile != colorprofile.ANSI {
		t.Fatalf("profile = %s, want ANSI", mode.Profile)
	}
	raw := string(runInlineSceneBuffer(t, scene, mode))
	if strings.Contains(raw, "38;") || strings.Contains(raw, "48;") {
		t.Fatalf("ANSI output carries an indexed or truecolor sequence: %q", raw)
	}
	params := inlineSGRParams(raw)
	found := false
	for _, param := range params {
		for _, field := range strings.Split(param, ";") {
			value, err := strconv.Atoi(field)
			if err != nil {
				continue
			}
			if (value >= 30 && value <= 37) || (value >= 90 && value <= 97) {
				found = true
			}
		}
	}
	if found {
		t.Fatalf("ANSI fallback writes fixed 16-colour SGR: %q", raw)
	}
	if !testSGRAttribute(raw, "1") {
		t.Fatal("ANSI lost header bold")
	}
}

func TestInlineViewSanitizesCallerText(t *testing.T) {
	const hostile = "bad \x1b[2J text\nline\r\ttab\u0085nel\u202eend"
	cases := []struct {
		name          string
		header        InlineHeader
		actions       []inlineAction
		plainText     bool
		animatedTitle bool
	}{
		{
			name:          "action",
			header:        InlineHeader{Action: hostile},
			actions:       []inlineAction{{kind: actionNote, status: StepDone, text: "ok"}},
			plainText:     true,
			animatedTitle: true,
		},
		{
			name:          "from",
			header:        InlineHeader{Action: "install", From: hostile},
			actions:       []inlineAction{{kind: actionNote, status: StepDone, text: "ok"}},
			animatedTitle: true,
		},
		{
			name:          "to",
			header:        InlineHeader{Action: "update", From: "v1.4.2", To: hostile},
			actions:       []inlineAction{{kind: actionNote, status: StepDone, text: "ok"}},
			animatedTitle: true,
		},
		{
			name:   "begin step",
			header: InlineHeader{Action: "install"},
			actions: []inlineAction{
				{kind: actionBegin, text: hostile},
				{kind: actionEnd, status: StepDone, text: "ok"},
			},
			animatedTitle: true,
		},
		{
			name:   "end step",
			header: InlineHeader{Action: "install"},
			actions: []inlineAction{
				{kind: actionBegin, text: "ok"},
				{kind: actionEnd, status: StepDone, text: hostile},
			},
			plainText: true,
		},
		{
			name:      "note",
			header:    InlineHeader{Action: "install"},
			actions:   []inlineAction{{kind: actionNote, status: StepWarning, text: hostile}},
			plainText: true,
		},
		{
			name:   "detail",
			header: InlineHeader{Action: "install"},
			actions: []inlineAction{
				{kind: actionNote, status: StepDone, text: "ok"},
				{kind: actionDetail, text: hostile},
			},
			plainText: true,
		},
		{
			name:   "next",
			header: InlineHeader{Action: "install"},
			actions: []inlineAction{
				{kind: actionNext, text: hostile},
				{kind: actionNote, status: StepDone, text: "ok"},
			},
			plainText: true,
		},
	}
	for _, modeName := range []string{"dark", "plain"} {
		for _, testCase := range cases {
			t.Run(modeName+"/"+testCase.name, func(t *testing.T) {
				scene := inlineScene{header: testCase.header, actions: testCase.actions, width: 100}
				mode := inlineGoldenMode(t, modeName, scene)
				stream := string(runInlineSceneBuffer(t, scene, mode))
				if strings.Contains(stream, "\x1b[2J") || strings.ContainsRune(stream, '\u202e') {
					t.Fatalf("stream leaked an unsafe sequence: %q", stream)
				}
				placeholder := '\ufffd'
				expectPlaceholder := testCase.animatedTitle
				if mode.Plain {
					placeholder = '?'
					expectPlaceholder = testCase.plainText
				}
				if expectPlaceholder && !strings.ContainsRune(stream, placeholder) {
					t.Fatalf("stream has no %q placeholder: %q", placeholder, stream)
				}
				for _, line := range inlineStreamLines(t, stream, mode.Plain) {
					for _, character := range inlineStripSGR(line) {
						if unicode.IsControl(character) || unicode.Is(unicode.Cf, character) {
							t.Fatalf("line %q carries unsafe character %U", line, character)
						}
					}
					if mode.Plain && (!strings.HasPrefix(line, "w8ro ") || !strings.Contains(line, ": ")) {
						t.Fatalf("plain line %q has no w8ro action prefix", line)
					}
				}
			})
		}
	}
}

// inlineStreamLines returns the content lines of a rendered stream.
func inlineStreamLines(t *testing.T, stream string, plain bool) []string {
	t.Helper()
	if !plain {
		frames := parseInlineStream(t, []byte(stream), false)
		lines := make([]string, 0, len(frames))
		for _, frame := range frames {
			lines = append(lines, frame...)
		}
		return lines
	}
	return strings.Split(strings.TrimSuffix(stream, "\n"), "\n")
}

func inlineSGRParams(stream string) []string {
	sequences := regexp.MustCompile(`\x1b\[[0-9;:]*m`).FindAllString(stream, -1)
	params := make([]string, 0, len(sequences))
	for _, sequence := range sequences {
		params = append(params, sequence[2:len(sequence)-1])
	}
	return params
}

func inlineStripSGR(text string) string {
	return regexp.MustCompile(`\x1b\[[0-9;:]*m`).ReplaceAllString(text, "")
}

func inlineStringSlicesEqual(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

func TestInlineViewSetVersions(t *testing.T) {
	var output bytes.Buffer
	view := NewInlineView(&output, OutputMode{Width: 80}, InlineHeader{Action: "update", From: "v1.0.0"}, InlineOptions{})
	view.Begin()
	view.Note(StepDone, "Recovered interrupted operation")
	var wg sync.WaitGroup
	wg.Go(func() {
		for range 20 {
			view.SetVersions("v1.0.0", "v1.1.0\x1b[31m")
		}
	})
	wg.Go(func() {
		for range 20 {
			view.Progress(Progress{Done: 1, Total: 2})
		}
	})
	wg.Wait()
	view.SetVersions("v1.0.0", "v1.1.0")
	view.Close()
	if !strings.Contains(output.String(), "v1.0.0 → v1.1.0") || !strings.Contains(output.String(), "Recovered interrupted operation") || strings.Contains(output.String(), "\x1b[31m") {
		t.Fatal(output.String())
	}
	before := output.String()
	view.SetVersions("late", "late")
	if output.String() != before {
		t.Fatal("closed view changed")
	}
}

func TestInlinePaletteFallbackRendersWithoutFixedColors(t *testing.T) {
	scene := inlineScene{header: InlineHeader{Action: "update", From: "v1.4.2"}, actions: []inlineAction{
		{kind: actionBegin, text: "Checking version"},
		{kind: actionEnd, status: StepDone, text: "Version checked"},
		{kind: actionNote, status: StepWarning, text: "Check clock"},
		{kind: actionNote, status: StepFailed, text: "Update failed"},
	}}
	var reference string
	for _, depth := range []string{"ansi", "ansi256", "truecolor"} {
		for _, fgBg := range []string{"0;15", "15;0", "", "0;banana", "bad;15"} {
			t.Run(depth+"/"+fgBg, func(t *testing.T) {
				env := []string{"TERM=xterm", "LANG=en_US.UTF-8", "COLORFGBG=" + fgBg}
				if depth != "ansi" {
					env = append(env, "TERM=xterm-256color")
				}
				if depth == "truecolor" {
					env = append(env, "COLORTERM=truecolor")
				}
				mode := DetectOutputMode(OutputSnapshot{StdoutTTY: true, Width: 80, Environ: env})
				raw := string(runInlineSceneBuffer(t, scene, mode))
				plain := inlineStripSGR(raw)
				if reference == "" {
					reference = plain
				}
				if plain != reference {
					t.Fatal("fallback changed text or non-SGR control bytes")
				}
				palette := depth == "truecolor" && (fgBg == "0;15" || fgBg == "15;0")
				if strings.Contains(raw, "38;2;") != palette {
					t.Fatalf("palette=%t output=%q", palette, raw)
				}
				if !palette && (strings.Contains(raw, "38;") || strings.Contains(raw, "48;") || strings.Contains(raw, "58;")) {
					t.Fatalf("fallback writes fixed colour: %q", raw)
				}
				if !strings.Contains(raw, "\x1b[1m") && !strings.Contains(raw, "\x1b[1;") {
					t.Fatal("fallback lost existing header bold")
				}
				if strings.Contains(raw, "\x1b]11;") {
					t.Fatal("CLI queries/sets terminal background")
				}
			})
		}
	}
}

// awaitDraw waits for one rendered frame. It exists so tests can observe frames
// without timing assumptions.
func (view *InlineView) awaitDraw(timeout time.Duration) bool {
	select {
	case <-view.drawn:
		return true
	case <-time.After(timeout):
		return false
	}
}
