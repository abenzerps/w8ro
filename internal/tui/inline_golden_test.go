package tui

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	actionBegin    = "begin"
	actionProgress = "progress"
	actionEnd      = "end"
	actionNote     = "note"
	actionDetail   = "detail"
	actionNext     = "next"
	actionTick     = "tick"
	actionWait     = "wait"
	actionPrompt   = "prompt"
)

var (
	inlineCoreModes    = []string{"dark", "light", "nocolor", "ascii", "plain"}
	inlineColorModes   = []string{"dark", "light", "nocolor", "ascii", "ansi256", "plain"}
	inlineVariantModes = []string{"dark", "plain"}
)

type inlineAction struct {
	kind     string
	status   StepStatus
	text     string
	progress Progress
	delta    time.Duration
}

type inlineScene struct {
	name            string
	modes           []string
	header          InlineHeader
	noHeader        bool
	width           int
	terminalPrelude []string
	plainPrelude    []string
	actions         []inlineAction
}

type inlineFakeClock struct {
	now time.Time
}

func (clock *inlineFakeClock) Now() time.Time {
	return clock.now
}

func (clock *inlineFakeClock) Advance(delta time.Duration) {
	clock.now = clock.now.Add(delta)
}

func TestInlineViewGoldens(t *testing.T) {
	update := os.Getenv("W8RO_UPDATE_GOLDEN") == "1"
	for _, scene := range inlineScenes() {
		t.Run(scene.name, func(t *testing.T) {
			path := filepath.Join("testdata", "lifecycle", scene.name+".golden")
			sections := readInlineGolden(t, path)
			for _, name := range scene.modes {
				mode := inlineGoldenMode(t, name, scene)
				frames := runInlineScene(t, scene, mode)
				if update {
					sections[name] = frames
					continue
				}
				want, found := sections[name]
				if !found {
					t.Fatalf(
						"%s has no %q section; run W8RO_UPDATE_GOLDEN=1 go test -run TestInlineViewGoldens ./internal/tui/",
						path,
						name,
					)
				}
				if !inlineFramesEqual(want, frames) {
					t.Fatalf("%s mode %s mismatch\n--- want\n%s\n--- got\n%s",
						path, name, inlineFormatFrames(want), inlineFormatFrames(frames))
				}
			}
			if update {
				writeInlineGolden(t, path, scene.modes, sections)
			}
		})
	}
}

func inlineGoldenMode(t *testing.T, name string, scene inlineScene) OutputMode {
	t.Helper()
	width := scene.width
	if width == 0 {
		width = 100
	}
	terminal := []string{"TERM=xterm-256color", "COLORTERM=truecolor", "LANG=en_US.UTF-8"}
	withEnv := func(extra ...string) []string {
		pairs := make([]string, 0, len(terminal)+len(extra))
		pairs = append(pairs, terminal...)
		return append(pairs, extra...)
	}
	var snapshot OutputSnapshot
	switch name {
	case "dark":
		snapshot = OutputSnapshot{StdoutTTY: true, Width: width, Environ: withEnv()}
	case "light":
		snapshot = OutputSnapshot{StdoutTTY: true, Width: width, Environ: withEnv("COLORFGBG=0;15")}
	case "nocolor":
		snapshot = OutputSnapshot{StdoutTTY: true, Width: width, Environ: withEnv("NO_COLOR=1")}
	case "ascii":
		snapshot = OutputSnapshot{
			StdoutTTY: true,
			Width:     width,
			Environ:   []string{"TERM=xterm-256color", "COLORTERM=truecolor", "LANG=C"},
		}
	case "ansi256":
		snapshot = OutputSnapshot{
			StdoutTTY: true,
			Width:     width,
			Environ:   []string{"TERM=xterm-256color", "LANG=en_US.UTF-8"},
		}
	case "plain":
		snapshot = OutputSnapshot{
			Environ: []string{"TERM=xterm-256color", "LANG=en_US.UTF-8"},
		}
	default:
		t.Fatalf("unknown golden mode %q", name)
	}
	mode := DetectOutputMode(snapshot)
	if mode.Plain != (name == "plain") || mode.ASCII != (name == "plain" || name == "ascii") {
		t.Fatalf("golden mode %q resolved unexpectedly: %+v", name, mode)
	}
	return mode
}

func runInlineScene(t *testing.T, scene inlineScene, mode OutputMode) [][]string {
	t.Helper()
	return parseInlineStream(t, runInlineSceneBuffer(t, scene, mode), mode.Plain)
}

func runInlineSceneBuffer(t *testing.T, scene inlineScene, mode OutputMode) []byte {
	t.Helper()
	var buffer bytes.Buffer
	prelude := scene.terminalPrelude
	if mode.Plain {
		prelude = scene.plainPrelude
	}
	for _, line := range prelude {
		buffer.WriteString(line)
		buffer.WriteString("\n")
	}

	clock := &inlineFakeClock{now: time.Date(2026, time.November, 2, 9, 0, 0, 0, time.UTC)}
	var ticks chan time.Time
	if !mode.Plain {
		ticks = make(chan time.Time)
	}
	view := NewInlineView(&buffer, mode, scene.header, InlineOptions{
		Now:      clock.Now,
		Ticks:    ticks,
		NoHeader: scene.noHeader,
	})
	view.Begin()
	if ticks != nil {
		awaitInlineFrame(t, view)
	}
	for _, action := range scene.actions {
		frames := false
		switch action.kind {
		case actionNext:
			view.Next(action.text)
			frames = true
		case actionBegin:
			view.BeginStep(action.text)
			frames = true
		case actionProgress:
			view.Progress(action.progress)
			frames = true
		case actionEnd:
			view.EndStep(action.status, action.text)
			frames = true
		case actionNote:
			view.Note(action.status, action.text)
			frames = true
		case actionDetail:
			view.Detail(action.text)
			frames = true
		case actionPrompt:
			if err := view.Prompt(func() error { _, err := buffer.WriteString(action.text + "n\n"); return err }); err != nil {
				t.Fatal(err)
			}
		case actionWait:
			clock.Advance(action.delta)
		case actionTick:
			if ticks != nil {
				drainInlineFrames(view)
				ticks <- clock.Now()
				frames = true
			}
		default:
			t.Fatalf("unknown scene action %q", action.kind)
		}
		if frames && ticks != nil {
			awaitInlineFrame(t, view)
		}
	}
	if err := view.Close(); err != nil {
		t.Fatalf("Close() = %v", err)
	}
	return buffer.Bytes()
}

func awaitInlineFrame(t *testing.T, view *InlineView) {
	t.Helper()
	if !view.awaitDraw(10 * time.Second) {
		t.Fatal("renderer did not draw a frame")
	}
}

func drainInlineFrames(view *InlineView) {
	for {
		select {
		case <-view.drawn:
		default:
			return
		}
	}
}

func parseInlineStream(t *testing.T, stream []byte, plain bool) [][]string {
	t.Helper()
	if plain {
		text := string(stream)
		if strings.ContainsRune(text, '\x1b') {
			t.Fatalf("plain output contains an escape sequence: %q", text)
		}
		for _, character := range text {
			if character > 0x7f {
				t.Fatalf("plain output contains a non-ASCII rune %q", character)
			}
		}
		if text == "" {
			return nil
		}
		return [][]string{strings.Split(strings.TrimSuffix(text, "\n"), "\n")}
	}
	return parseInlineAnimatedStream(t, string(stream))
}

func parseInlineAnimatedStream(t *testing.T, stream string) [][]string {
	t.Helper()
	if !strings.HasPrefix(stream, inlineHideCursor) {
		hide := strings.Index(stream, inlineHideCursor)
		if hide < 0 {
			t.Fatalf("animated stream has no cursor hide sequence: %q", stream)
		}
		stream = stream[hide:]
	}
	if !strings.HasPrefix(stream, inlineHideCursor) {
		t.Fatalf("animated stream does not start with the cursor hide sequence: %q", stream)
	}
	remaining := stream[len(inlineHideCursor):]
	frames := make([][]string, 0, 8)
	previousLines := 0
	for {
		if strings.HasPrefix(remaining, inlineShowCursor) {
			remaining = remaining[len(inlineShowCursor):]
			if remaining == "" {
				return frames
			}
			prompt, rest, found := strings.Cut(remaining, inlineHideCursor)
			if !found || !strings.HasSuffix(prompt, "\n") {
				t.Fatal("invalid prompt/resume boundary")
			}
			lines := strings.Split(strings.TrimSuffix(prompt, "\n"), "\n")
			for _, line := range lines {
				if err := validateInlineLine(line); err != nil {
					t.Fatal(err)
				}
			}
			frames = append(frames, lines)
			remaining, previousLines = rest, 0
			continue
		}
		if previousLines > 0 {
			prefix := inlineCursorUp(previousLines)
			if !strings.HasPrefix(remaining, prefix) {
				t.Fatalf("frame %d does not move the cursor up %d lines", len(frames), previousLines)
			}
			remaining = remaining[len(prefix):]
		}
		var frame []string
		for strings.HasPrefix(remaining, inlineEraseLine) {
			remaining = remaining[len(inlineEraseLine):]
			end := strings.IndexByte(remaining, '\n')
			if end < 0 {
				t.Fatalf("frame line is not newline terminated")
			}
			line := remaining[:end]
			if err := validateInlineLine(line); err != nil {
				t.Fatalf("invalid frame line %q: %v", line, err)
			}
			frame = append(frame, line)
			remaining = remaining[end+1:]
		}
		if len(frame) == 0 {
			t.Fatalf("animated stream contains an empty frame")
		}
		frames = append(frames, frame)
		previousLines = len(frame)
	}
}

// validateInlineLine accepts only plain text and SGR sequences. Any other
// escape sequence, a stray carriage return, or a half-written sequence is a
// protocol violation.
func validateInlineLine(line string) error {
	for index := 0; index < len(line); index++ {
		switch line[index] {
		case '\r', '\n':
			return errors.New("raw control character in line")
		case '\x1b':
			if index+1 >= len(line) || line[index+1] != '[' {
				return errors.New("unsupported escape sequence")
			}
			end := index + 2
			for end < len(line) && (line[end] == ';' || (line[end] >= '0' && line[end] <= '9')) {
				end++
			}
			if end >= len(line) || line[end] != 'm' {
				return errors.New("unsupported escape sequence")
			}
			index = end
		}
	}
	return nil
}

func inlineFramesEqual(want, got [][]string) bool {
	if len(want) != len(got) {
		return false
	}
	for index := range want {
		if len(want[index]) != len(got[index]) {
			return false
		}
		for line := range want[index] {
			if want[index][line] != got[index][line] {
				return false
			}
		}
	}
	return true
}

func inlineFormatFrames(frames [][]string) string {
	var builder strings.Builder
	for index, frame := range frames {
		if index > 0 {
			builder.WriteString("---\n")
		}
		for _, line := range frame {
			builder.WriteString(line)
			builder.WriteString("\n")
		}
	}
	return builder.String()
}

func readInlineGolden(t *testing.T, path string) map[string][][]string {
	t.Helper()
	sections := make(map[string][][]string)
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return sections
	}
	if err != nil {
		t.Fatalf("read golden %s: %v", path, err)
	}
	content := strings.TrimSuffix(string(data), "\n")
	if content == "" {
		return sections
	}
	current := ""
	var frame []string
	flush := func() {
		if current != "" && frame != nil {
			sections[current] = append(sections[current], frame)
		}
		frame = nil
	}
	for _, line := range strings.Split(content, "\n") {
		switch {
		case strings.HasPrefix(line, "mode: "):
			flush()
			current = strings.TrimPrefix(line, "mode: ")
		case line == "---":
			flush()
		default:
			if current == "" {
				t.Fatalf("golden %s has content before a mode header: %q", path, line)
			}
			if frame == nil {
				frame = []string{}
			}
			frame = append(frame, line)
		}
	}
	flush()
	return sections
}

func writeInlineGolden(t *testing.T, path string, modes []string, sections map[string][][]string) {
	t.Helper()
	var builder strings.Builder
	for _, name := range modes {
		frames, found := sections[name]
		if !found {
			t.Fatalf("golden %s is missing mode %q", path, name)
		}
		builder.WriteString("mode: " + name + "\n")
		for index, frame := range frames {
			if index > 0 {
				builder.WriteString("---\n")
			}
			for _, line := range frame {
				builder.WriteString(line)
				builder.WriteString("\n")
			}
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("create golden directory: %v", err)
	}
	if err := os.WriteFile(path, []byte(builder.String()), 0o644); err != nil {
		t.Fatalf("write golden %s: %v", path, err)
	}
}

func inlineScenes() []inlineScene { return append(inlineExistingScenes(), uninstallScenes()...) }

func inlineExistingScenes() []inlineScene {
	return []inlineScene{
		inlineFinalWrapScene(60),
		inlineFinalWrapScene(72),
		{name: "state07_check_update_pending", modes: inlineCoreModes, header: InlineHeader{Action: "update check", From: "v1.4.2"}, actions: []inlineAction{{kind: actionNote, status: StepFailed, text: "An interrupted update is pending; run 'w8ro update' to finish it. (update_pending)"}}},
		{name: "rollback_nothing", modes: inlineCoreModes, header: InlineHeader{Action: "rollback", From: "v1.4.2"}, actions: []inlineAction{{kind: actionNote, status: StepFailed, text: "Nothing to roll back. Run 'w8ro update' to get a newer version. (nothing_to_rollback)"}}},
		{name: "rollback_legacy", modes: inlineCoreModes, header: InlineHeader{Action: "rollback", From: "v1.4.2"}, actions: []inlineAction{{kind: actionNote, status: StepFailed, text: "The previous version predates self-update; reinstall it to go back. (rollback_legacy)"}}},
		{name: "state09_channel_unavailable", modes: inlineCoreModes, header: InlineHeader{Action: "update", From: "v1.4.2"}, actions: []inlineAction{{kind: actionNote, status: StepFailed, text: "Could not check for updates. Check your connection and retry. (channel_unavailable)"}}},
		{name: "state09_channel_invalid", modes: inlineCoreModes, header: InlineHeader{Action: "update", From: "v1.4.2"}, actions: []inlineAction{{kind: actionNote, status: StepFailed, text: "Could not verify the update information. Retry later. (channel_invalid)"}}},
		{name: "state09_channel_expired", modes: inlineCoreModes, header: InlineHeader{Action: "update", From: "v1.4.2"}, actions: []inlineAction{{kind: actionNote, status: StepFailed, text: "The update information is out of date. Retry later. (channel_expired)"}}},
		{name: "state09_clock_skew", modes: inlineCoreModes, header: InlineHeader{Action: "update", From: "v1.4.2"}, actions: []inlineAction{{kind: actionNote, status: StepFailed, text: "Your computer's date and time may be wrong. Check them, then retry. (clock_skew)"}}},
		{name: "state07_development_build", modes: inlineCoreModes, header: InlineHeader{Action: "update", From: "v0.0.0-dev"}, actions: []inlineAction{{kind: actionNote, status: StepDone, text: "This is a development build; updates are disabled."}}},
		{name: "state05_not_installed", modes: inlineCoreModes, header: InlineHeader{Action: "update", From: "v1.4.2"}, actions: []inlineAction{{kind: actionNote, status: StepFailed, text: "w8ro is not installed in ~/.local/bin. Run 'w8ro install'. (not_installed)"}, {kind: actionNext, text: "run 'w8ro install' to install this binary."}}},
		{
			name:   "state01_download",
			modes:  inlineColorModes,
			header: InlineHeader{Action: "install", From: "v1.4.2"},
			actions: []inlineAction{
				{kind: actionNext, text: "install the binary, update PATH, then start the service."},
				{kind: actionBegin, text: "Downloading v1.4.2"},
				{kind: actionProgress, progress: Progress{Done: 7_250_000, Total: 13_421_773}},
				{kind: actionTick},
				{kind: actionTick},
				{kind: actionWait, delta: 800 * time.Millisecond},
				{
					kind:   actionEnd,
					status: StepDone,
					text:   "Downloaded v1.4.2 (darwin/arm64) · SHA-256 verified",
				},
			},
		},
		{
			name:     "state01_bootstrap_final",
			modes:    inlineColorModes,
			header:   InlineHeader{Action: "install", From: "v1.4.2"},
			noHeader: true,
			terminalPrelude: []string{
				"w8ro v1.4.2 · install",
				"  ✓ Downloaded v1.4.2 (darwin/arm64) · SHA-256 verified",
			},
			plainPrelude: []string{
				"w8ro install: downloaded v1.4.2 (darwin/arm64) - SHA-256 verified",
			},
			actions: []inlineAction{
				{kind: actionNext, text: "run 'source ~/.zshrc' then 'w8ro'."},
				{kind: actionNote, status: StepDone, text: "Installed binary to ~/.local/bin/w8ro"},
				{kind: actionNote, status: StepDone, text: "Updated PATH in ~/.zshrc"},
				{
					kind:   actionNote,
					status: StepDone,
					text:   "Started background service (http://127.0.0.1:8765)",
				},
			},
		},
		{
			name:   "state02_reinstall",
			modes:  inlineCoreModes,
			header: InlineHeader{Action: "install", From: "v1.4.2"},
			actions: []inlineAction{
				{kind: actionNext, text: "run 'w8ro'."},
				{
					kind:   actionNote,
					status: StepDone,
					text:   "Binary already up to date at ~/.local/bin/w8ro",
				},
				{kind: actionNote, status: StepDone, text: "PATH already configured in ~/.zshrc"},
				{
					kind:   actionNote,
					status: StepDone,
					text:   "Background service running (http://127.0.0.1:8765)",
				},
			},
		},
		{
			name:   "state03_path_warnings",
			modes:  inlineCoreModes,
			header: InlineHeader{Action: "install", From: "v1.4.2"},
			actions: []inlineAction{
				{kind: actionNext, text: "add the line above, then run 'w8ro'."},
				{kind: actionNote, status: StepDone, text: "Installed binary to ~/.local/bin/w8ro"},
				{
					kind:   actionNote,
					status: StepWarning,
					text:   "Could not update ~/.zshrc; add this line to it:",
				},
				{kind: actionDetail, text: `export PATH="$HOME/.local/bin:$PATH"`},
				{
					kind:   actionNote,
					status: StepWarning,
					text:   "Another w8ro appears earlier in PATH; the shell may run it instead.",
				},
				{
					kind:   actionNote,
					status: StepDone,
					text:   "Started background service (http://127.0.0.1:8765)",
				},
			},
		},
		{
			name:   "state04_service_failed",
			modes:  inlineCoreModes,
			header: InlineHeader{Action: "install", From: "v1.4.2"},
			actions: []inlineAction{
				{kind: actionNote, status: StepDone, text: "Installed binary to ~/.local/bin/w8ro"},
				{kind: actionNote, status: StepDone, text: "Updated PATH in ~/.zshrc"},
				{
					kind:   actionNote,
					status: StepFailed,
					text:   "Service did not start. Run 'w8ro service status'. (service_failed)",
				},
			},
		},
		{
			name:   "state05_refused_root",
			modes:  inlineCoreModes,
			header: InlineHeader{Action: "install", From: "v1.4.2"},
			actions: []inlineAction{
				{
					kind:   actionNote,
					status: StepFailed,
					text:   "Cannot install as root. Run as your own user. (root_refused)",
				},
			},
		},
		{
			name:   "state05_refused_platform",
			modes:  inlineVariantModes,
			header: InlineHeader{Action: "install", From: "v1.4.2"},
			actions: []inlineAction{
				{
					kind:   actionNote,
					status: StepFailed,
					text:   "Needs macOS 13+ on arm64 or Linux x86_64. (unsupported_platform)",
				},
			},
		},
		{
			name:   "state05_refused_newer",
			modes:  inlineVariantModes,
			header: InlineHeader{Action: "install", From: "v1.4.2"},
			actions: []inlineAction{
				{
					kind:   actionNote,
					status: StepWarning,
					text:   "v1.5.0 is already installed; nothing changed.",
				},
			},
		},
		{
			name:   "state06_check_up_to_date",
			modes:  inlineCoreModes,
			header: InlineHeader{Action: "update check", From: "v1.4.2"},
			actions: []inlineAction{
				{kind: actionNext, text: "nothing to do."},
				{kind: actionNote, status: StepDone, text: "Up to date (latest: v1.4.2)"},
			},
		},
		{
			name:   "state07_check_available",
			modes:  inlineCoreModes,
			header: InlineHeader{Action: "update check", From: "v1.4.2"},
			actions: []inlineAction{
				{kind: actionNext, text: "run 'w8ro update' to upgrade."},
				{
					kind:   actionNote,
					status: StepWarning,
					text:   "Update available: v1.4.2 → v1.5.0",
				},
			},
		},
		{
			name:   "state07_check_minimum_version",
			modes:  inlineVariantModes,
			header: InlineHeader{Action: "update check", From: "v1.0.3"},
			actions: []inlineAction{
				{kind: actionNext, text: "run 'w8ro update' to upgrade."},
				{
					kind:   actionNote,
					status: StepWarning,
					text:   "Update available: v1.0.3 → v1.5.0",
				},
				{
					kind:   actionNote,
					status: StepWarning,
					text:   "v1.0.3 is below the minimum supported version v1.4.0",
				},
			},
		},
		{
			name:   "state08_update_download",
			modes:  inlineColorModes,
			header: InlineHeader{Action: "update", From: "v1.4.2", To: "v1.5.0"},
			actions: []inlineAction{
				{kind: actionNext, text: "verify the checksum, install it, and restart the service."},
				{kind: actionBegin, text: "Downloading v1.5.0"},
				{kind: actionProgress, progress: Progress{Done: 9_126_806, Total: 13_421_773}},
				{kind: actionTick},
				{kind: actionTick},
				{kind: actionWait, delta: 1400 * time.Millisecond},
				{
					kind:   actionEnd,
					status: StepDone,
					text:   "Downloaded v1.5.0 (darwin/arm64) · SHA-256 verified",
				},
			},
		},
		{
			name:   "state08_update_final",
			modes:  inlineColorModes,
			header: InlineHeader{Action: "update", From: "v1.4.2", To: "v1.5.0"},
			actions: []inlineAction{
				{kind: actionNext, text: "nothing to do."},
				{kind: actionBegin, text: "Downloading v1.5.0"},
				{kind: actionWait, delta: 1400 * time.Millisecond},
				{
					kind:   actionEnd,
					status: StepDone,
					text:   "Downloaded v1.5.0 (darwin/arm64) · SHA-256 verified",
				},
				{kind: actionNote, status: StepDone, text: "Replaced binary at ~/.local/bin/w8ro"},
				{
					kind:   actionNote,
					status: StepDone,
					text:   "Restarted background service (com.w8ro.gateway)",
				},
				{
					kind:   actionNote,
					status: StepDone,
					text:   "Health check passed (version v1.5.0, serving)",
				},
			},
		},
		{
			name:   "state08_download_unknown_size",
			modes:  inlineVariantModes,
			header: InlineHeader{Action: "update", From: "v1.4.2", To: "v1.5.0"},
			actions: []inlineAction{
				{kind: actionNext, text: "verify the checksum, install it, and restart the service."},
				{kind: actionBegin, text: "Downloading v1.5.0"},
				{kind: actionProgress, progress: Progress{Done: 3_565_056}},
				{kind: actionTick},
				{
					kind:   actionEnd,
					status: StepDone,
					text:   "Downloaded v1.5.0 (darwin/arm64) · SHA-256 verified",
				},
			},
		},
		{
			name:   "state09_update_checksum",
			modes:  inlineCoreModes,
			header: InlineHeader{Action: "update", From: "v1.4.2", To: "v1.5.0"},
			actions: []inlineAction{
				{
					kind:   actionNote,
					status: StepDone,
					text:   "Kept v1.4.2 and left the background service running",
				},
				{
					kind:   actionNote,
					status: StepFailed,
					text:   "The download is damaged. Retry 'w8ro update'. (checksum_mismatch)",
				},
			},
		},
		{
			name:   "state09_update_download_failed",
			modes:  inlineVariantModes,
			header: InlineHeader{Action: "update", From: "v1.4.2", To: "v1.5.0"},
			actions: []inlineAction{
				{
					kind:   actionNote,
					status: StepDone,
					text:   "Kept v1.4.2 and left the background service running",
				},
				{
					kind:   actionNote,
					status: StepFailed,
					text:   "Download failed. Retry 'w8ro update'. (download_failed)",
				},
			},
		},
		{
			name:   "state10_rolled_back",
			modes:  inlineCoreModes,
			header: InlineHeader{Action: "update", From: "v1.4.2", To: "v1.5.0"},
			actions: []inlineAction{
				{
					kind:   actionNote,
					status: StepDone,
					text:   "Downloaded v1.5.0 (darwin/arm64) · SHA-256 verified",
				},
				{
					kind:   actionNote,
					status: StepFailed,
					text:   "Health check failed; v1.4.2 restored. Retry later. (rolled_back)",
				},
			},
		},
		{
			name:   "state11_rollback_final",
			modes:  inlineCoreModes,
			header: InlineHeader{Action: "rollback", From: "v1.4.2", To: "v1.4.0"},
			actions: []inlineAction{
				{kind: actionNext, text: "nothing to do."},
				{kind: actionNote, status: StepDone, text: "Restored v1.4.0 from the previous copy"},
				{kind: actionNote, status: StepDone, text: "Replaced binary at ~/.local/bin/w8ro"},
				{
					kind:   actionNote,
					status: StepDone,
					text:   "Restarted background service (com.w8ro.gateway)",
				},
				{
					kind:   actionNote,
					status: StepDone,
					text:   "Health check passed (version v1.4.0, serving)",
				},
			},
		},
		{
			name:   "state12_recovered",
			modes:  inlineCoreModes,
			header: InlineHeader{Action: "update", From: "v1.4.2"},
			actions: []inlineAction{
				{kind: actionNext, text: "nothing to do."},
				{
					kind:   actionNote,
					status: StepDone,
					text:   "Recovered the interrupted update; v1.4.2 is installed and running",
				},
				{kind: actionNote, status: StepDone, text: "Up to date (latest: v1.4.2)"},
			},
		},
		{
			name:   "state12_recovery_required",
			modes:  inlineVariantModes,
			header: InlineHeader{Action: "update", From: "v1.4.2"},
			actions: []inlineAction{
				{
					kind:   actionNote,
					status: StepFailed,
					text:   "Interrupted update needs a reinstall. (recovery_required)",
				},
				{kind: actionDetail, text: "Run: rm ~/.local/bin/.w8ro.txn ~/.local/bin/w8ro"},
				{kind: actionDetail, text: "Then: curl -fsSL https://w8ro.com/install.sh | sh"},
			},
		},
		{
			name:   "state13_uninstall_keep",
			modes:  inlineCoreModes,
			header: InlineHeader{Action: "uninstall", From: "v1.4.2"},
			actions: []inlineAction{
				{kind: actionNote, status: StepDone, text: "Will disconnect: Hermes and OpenCode"},
				{kind: actionNote, status: StepDone, text: "Will remove the background service, PATH entries, and ~/.local/bin/w8ro."},
				{kind: actionNote, status: StepDone, text: "Accounts and settings in ~/.w8ro will be kept."},
				{kind: actionNote, status: StepDone, text: "Disconnected Hermes"},
				{kind: actionNote, status: StepDone, text: "Disconnected OpenCode"},
				{
					kind:   actionNote,
					status: StepDone,
					text:   "Removed the background service",
				},
				{kind: actionNote, status: StepDone, text: "Removed PATH from ~/.zshrc"},
				{kind: actionNote, status: StepDone, text: "Removed ~/.local/bin/w8ro"},
				{
					kind:   actionNote,
					status: StepDone,
					text:   "Kept accounts and settings in ~/.w8ro",
				},
				{kind: actionNext, text: "to delete them, run: rm -rf ~/.w8ro"},
			},
		},
		{
			name:   "state13_uninstall_keep_linux_service",
			modes:  inlineVariantModes,
			header: InlineHeader{Action: "uninstall", From: "v1.4.2"},
			actions: []inlineAction{
				{kind: actionNote, status: StepDone, text: "Will disconnect: Hermes and OpenCode"},
				{kind: actionNote, status: StepDone, text: "Will remove the background service, PATH entries, and ~/.local/bin/w8ro."},
				{kind: actionNote, status: StepDone, text: "Accounts and settings in ~/.w8ro will be kept."},
				{kind: actionNote, status: StepDone, text: "Disconnected Hermes"},
				{kind: actionNote, status: StepDone, text: "Disconnected OpenCode"},
				{
					kind:   actionNote,
					status: StepDone,
					text:   "Removed the background service",
				},
				{kind: actionNote, status: StepDone, text: "Removed PATH from ~/.zshrc"},
				{kind: actionNote, status: StepDone, text: "Removed ~/.local/bin/w8ro"},
				{
					kind:   actionNote,
					status: StepDone,
					text:   "Kept accounts and settings in ~/.w8ro",
				},
				{kind: actionNext, text: "to delete them, run: rm -rf ~/.w8ro"},
			},
		},
		{
			name:   "state13_uninstall_purge",
			modes:  inlineVariantModes,
			header: InlineHeader{Action: "uninstall --purge", From: "v1.4.2"},
			actions: []inlineAction{

				{kind: actionNote, status: StepDone, text: "Disconnected Hermes and OpenCode"},
				{
					kind:   actionNote,
					status: StepDone,
					text:   "Removed the background service",
				},
				{
					kind:   actionNote,
					status: StepDone,
					text:   "Removed accounts and settings in ~/.w8ro",
				},
				{kind: actionNote, status: StepWarning, text: "Deleting local data does not revoke Google's authorization."},
				{kind: actionNote, status: StepDone, text: "Removed the PATH block from ~/.zshrc"},
				{kind: actionNote, status: StepDone, text: "Removed the binary at ~/.local/bin/w8ro"},
			},
		},
		{
			name:   "state14_cancel",
			modes:  inlineCoreModes,
			header: InlineHeader{Action: "uninstall", From: "v1.4.2"},
			actions: []inlineAction{
				{kind: actionNote, status: StepWarning, text: "Cancelled; nothing was changed."},
			},
		},
		{
			name:   "state14_interrupt",
			modes:  inlineVariantModes,
			header: InlineHeader{Action: "uninstall", From: "v1.4.2"},
			actions: []inlineAction{
				{kind: actionNote, status: StepDone, text: "Disconnected Hermes and OpenCode"},
				{
					kind:   actionNote,
					status: StepWarning,
					text:   "Interrupted; run 'w8ro uninstall' again to finish.",
				},
			},
		},
	}
}

func uninstallScenes() []inlineScene {
	var scenes []inlineScene
	states := []struct {
		name    string
		actions []inlineAction
	}{
		{"plan_prompt", []inlineAction{{kind: actionNote, status: StepDone, text: "Will disconnect: Hermes and OpenCode"}, {kind: actionNote, status: StepDone, text: "Will remove the background service, PATH entries, and ~/.local/bin/w8ro."}, {kind: actionNote, status: StepDone, text: "You will be asked whether to delete accounts and settings in ~/.w8ro."}, {kind: actionPrompt, text: "Disconnect Hermes and OpenCode from w8ro? [Y/n] "}}},
		{"keep_connections", []inlineAction{{kind: actionNote, status: StepDone, text: "Platform connections will be kept."}, {kind: actionNote, status: StepDone, text: "Kept platform connections"}}},
		{"misconfigured", []inlineAction{{kind: actionNote, status: StepWarning, text: "OpenCode has a misconfigured w8ro connection."}, {kind: actionNote, status: StepDone, text: "Disconnected OpenCode"}}},
		{"platform_failed", []inlineAction{{kind: actionNote, status: StepDone, text: "Disconnected Hermes"}, {kind: actionNote, status: StepFailed, text: "Could not disconnect OpenCode. Fix its configuration, then retry. (uninstall_blocked)"}, {kind: actionDetail, text: "Stopped at OpenCode; the service, PATH entries, installation files, and data were kept."}}},
		{"unsafe", []inlineAction{{kind: actionNote, status: StepFailed, text: "Uninstall found unsafe installation files. Check permissions, then retry. (uninstall_blocked)"}}},
		{"interrupted", []inlineAction{{kind: actionNote, status: StepDone, text: "Removed the background service"}, {kind: actionNote, status: StepWarning, text: "Interrupted; run 'w8ro uninstall' again to finish."}}},

		{"purge_prompt", []inlineAction{{kind: actionNote, status: StepDone, text: "Will disconnect: Hermes and OpenCode"}, {kind: actionPrompt, text: "Disconnect Hermes and OpenCode from w8ro? [Y/n] "}, {kind: actionPrompt, text: "Also delete your accounts and settings in ~/.w8ro? This cannot be undone. [y/N] "}}},
		{"purge_final", []inlineAction{{kind: actionNote, status: StepDone, text: "Removed the background service"}, {kind: actionNote, status: StepDone, text: "Removed accounts and settings in ~/.w8ro"}, {kind: actionNote, status: StepWarning, text: "Deleting local data does not revoke Google's authorization."}, {kind: actionNote, status: StepDone, text: "Removed ~/.local/bin/w8ro"}}},
		{"purge_foreign", []inlineAction{{kind: actionNote, status: StepFailed, text: "Some files in ~/.w8ro have unsafe ownership or permissions. Run 'w8ro doctor' for details, or keep your data. (uninstall_blocked)"}}},
		{"purge_runtime_blocked", []inlineAction{{kind: actionNote, status: StepDone, text: "Removed the background service"}, {kind: actionNote, status: StepFailed, text: "Could not prove the gateway has stopped. Stop it, then retry. (uninstall_blocked)"}}},
		{"purge_interrupted", []inlineAction{{kind: actionNote, status: StepDone, text: "Removed accounts and settings in ~/.w8ro"}, {kind: actionNote, status: StepWarning, text: "Deleting local data does not revoke Google's authorization."}, {kind: actionNote, status: StepWarning, text: "Interrupted; local data was deleted. Run 'w8ro uninstall' again to finish."}}},
		{"final_keep", []inlineAction{{kind: actionNote, status: StepDone, text: "Removed local installation files"}, {kind: actionNote, status: StepDone, text: "Removed ~/.local/bin/w8ro"}, {kind: actionNote, status: StepDone, text: "Kept accounts and settings in ~/.w8ro"}, {kind: actionNext, text: "to delete them, run: rm -rf ~/.w8ro"}}},
	}
	for _, width := range []int{60, 72} {
		for _, state := range states {
			suffix := "60"
			if width == 72 {
				suffix = "72"
			}
			scenes = append(scenes, inlineScene{name: "uninstall_" + state.name + "_" + suffix, modes: inlineCoreModes, header: InlineHeader{Action: "uninstall", From: "v1.4.2"}, width: width, actions: state.actions})
		}
	}
	return scenes
}
