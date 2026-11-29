package tui

import (
	"fmt"
	"strings"
	"testing"

	"charm.land/lipgloss/v2"
)

func inlineFinalWrapScene(width int) inlineScene {
	return inlineScene{
		name: "final_error_wrap_" + fmt.Sprint(width), width: width, modes: inlineCoreModes,
		header: InlineHeader{Action: "update", From: "v1.0.0-alpha.2"},
		actions: []inlineAction{
			{kind: actionNote, status: StepDone, text: "Recovered the interrupted update; v1.0.0-alpha.2 is installed and running"},
			{kind: actionNote, status: StepWarning, text: "The previous update was interrupted; run 'w8ro update' to finish the pending update."},
			{kind: actionNote, status: StepFailed, text: "Your computer's date and time may be wrong. Check them, then retry. (clock_skew)"},
			{kind: actionNote, status: StepFailed, text: "Replacement failed; v1.0.0-alpha.2 restored. Retry later. (rolled_back)"},
			{kind: actionNote, status: StepFailed, text: "Interrupted update needs a reinstall. (recovery_required)"},
			{kind: actionDetail, text: "Run: rm ~/.local/bin/.w8ro.txn ~/.local/bin/w8ro"},
			{kind: actionDetail, text: "Then: curl -fsSL https://w8ro.com/install.sh | sh"},
			{kind: actionDetail, text: "https://example.invalid/" + strings.Repeat("sentinel", 12)},
			{kind: actionNext, text: "run 'w8ro update' again to finish the interrupted update and check the installed version."},
		},
	}
}

func TestInlineViewFinalWrap(t *testing.T) {
	for _, width := range []int{60, 72, 100} {
		for _, name := range inlineCoreModes {
			t.Run(fmt.Sprintf("%d/%s", width, name), func(t *testing.T) {
				scene := inlineFinalWrapScene(width)
				mode := inlineGoldenMode(t, name, scene)
				frames := runInlineScene(t, scene, mode)
				final := frames[len(frames)-1]
				var wanted strings.Builder
				for _, action := range scene.actions {
					wanted.WriteString(inlineFoldASCII(action.text, mode.ASCII))
				}
				// Ignore layout spaces and the known labels, but retain every byte
				// of commands, URLs, words, and error codes in their original order.
				var actual strings.Builder
				for _, line := range final {
					line = inlineStripSGR(line)
					if mode.Plain {
						_, line, _ = strings.Cut(line, ": ")
						line = strings.TrimPrefix(strings.TrimPrefix(strings.TrimPrefix(line, "error: "), "warning: "), "next: ")
					} else {
						if strings.HasPrefix(line, "w8ro") {
							continue
						}
						if lipgloss.Width(line) > mode.ClipWidth() {
							t.Fatalf("final line exceeds cell limit: %q", line)
						}
						line = strings.TrimLeft(line, " ")
						for _, prefix := range []string{"✓ ", "! ", "✗ ", "[ok] ", "[!] ", "[x] ", "Next: "} {
							line = strings.TrimPrefix(line, prefix)
						}
					}
					actual.WriteString(strings.Join(strings.Fields(line), ""))
				}
				if actual.String() != strings.Join(strings.Fields(wanted.String()), "") {
					t.Fatalf("final output lost content: %q", actual.String())
				}
				for _, code := range []string{"clock_skew", "rolled_back", "recovery_required"} {
					if !strings.Contains(strings.Join(final, "\n"), "("+code+")") {
						t.Fatalf("final output split code %s", code)
					}
				}
				if mode.Plain {
					if len(frames) != 1 || len(final) != len(scene.actions) {
						t.Fatal("plain output was wrapped")
					}
				} else if len(frames) < 2 || strings.Join(final, "\n") == strings.Join(frames[len(frames)-2], "\n") {
					t.Fatal("Close did not replace clipped live frame")
				}
			})
		}
	}
}

func TestInlineViewManualRecoveryCommands(t *testing.T) {
	for _, name := range inlineCoreModes {
		t.Run(name, func(t *testing.T) {
			scene := inlineFinalWrapScene(60)
			mode := inlineGoldenMode(t, name, scene)
			frames := runInlineScene(t, scene, mode)
			final := frames[len(frames)-1]
			prefix := strings.Repeat(" ", inlineDetailIndent)
			if mode.Plain {
				prefix = "w8ro update: "
			}
			wanted := []string{
				prefix + "Run: rm ~/.local/bin/.w8ro.txn ~/.local/bin/w8ro",
				prefix + "Then: curl -fsSL https://w8ro.com/install.sh | sh",
			}
			for index, line := range final {
				if inlineStripSGR(line) != wanted[0] {
					continue
				}
				if index+1 >= len(final) || inlineStripSGR(final[index+1]) != wanted[1] {
					t.Fatal("recovery commands are not two consecutive complete lines")
				}
				for _, command := range wanted {
					if !mode.Plain && lipgloss.Width(command) > mode.ClipWidth() {
						t.Fatalf("recovery command exceeds 59 cells: %q", command)
					}
				}
				return
			}
			t.Fatal("complete recovery commands are missing or wrapped")
		})
	}
}

func TestInlineViewFinalWrapIndent(t *testing.T) {
	for _, name := range []string{"nocolor", "ascii"} {
		for _, kind := range []string{"step", "detail", "next"} {
			t.Run(name+"/"+kind, func(t *testing.T) {
				scene := inlineScene{width: 30, header: InlineHeader{Action: "update"}}
				text := strings.Repeat("word ", 20) + "end"
				indent := 4
				scene.actions = []inlineAction{{kind: actionNote, status: StepDone, text: text}}
				if name == "ascii" {
					indent = 7
				}
				if kind == "detail" {
					scene.actions[0].text = "ok"
					scene.actions = append(scene.actions, inlineAction{kind: actionDetail, text: text})
					indent = 6
				}
				if kind == "next" {
					scene.actions = []inlineAction{{kind: actionNext, text: text}}
					indent = 8
				}
				frames := runInlineScene(t, scene, inlineGoldenMode(t, name, scene))
				final := frames[len(frames)-1]
				for _, line := range final[3:] {
					line = inlineStripSGR(line)
					if got := len(line) - len(strings.TrimLeft(line, " ")); got != indent {
						t.Fatalf("continuation indent=%d, want %d: %q", got, indent, line)
					}
				}
			})
		}
	}
}

func TestInlineViewFinalWrapAtomicUnits(t *testing.T) {
	for _, text := range []string{"⚠️⚠️⚠️", "e\u0301e\u0301e\u0301", "🇹🇷🇹🇷🇹🇷", "(recovery_required)"} {
		scene := inlineScene{width: 2, header: InlineHeader{Action: "update"}, actions: []inlineAction{{kind: actionNote, status: StepFailed, text: "SENTINEL " + text}}}
		mode := inlineGoldenMode(t, "nocolor", scene)
		frames := runInlineScene(t, scene, mode)
		final := frames[len(frames)-1]
		var content strings.Builder
		for _, line := range final[1:] {
			line = strings.TrimLeft(line, " ")
			if strings.HasPrefix(line, "\u0301") || strings.HasPrefix(line, "\ufe0f") || line == "🇹" || line == "🇷" {
				t.Fatalf("grapheme split: %q", line)
			}
			content.WriteString(line)
		}
		if !strings.Contains(content.String(), text) {
			t.Fatalf("atomic content lost: %q", content.String())
		}
		if strings.HasPrefix(text, "(") && !strings.Contains(strings.Join(final, "\n"), text) {
			t.Fatal("narrow terminal split error code")
		}
	}
}

func TestInlineViewFinalWrapKnownPlainWidth(t *testing.T) {
	scene := inlineFinalWrapScene(60)
	mode := DetectOutputMode(OutputSnapshot{StdoutTTY: true, Width: 60, Environ: []string{"TERM=dumb"}})
	frames := runInlineScene(t, scene, mode)
	if !mode.Plain || mode.Width != 60 || len(frames) != 1 || len(frames[0]) != len(scene.actions) {
		t.Fatal("known-width plain output changed line structure")
	}
	if frames[0][5] != "w8ro update: Run: rm ~/.local/bin/.w8ro.txn ~/.local/bin/w8ro" || frames[0][6] != "w8ro update: Then: curl -fsSL https://w8ro.com/install.sh | sh" {
		t.Fatal("plain detail was clipped")
	}
}
