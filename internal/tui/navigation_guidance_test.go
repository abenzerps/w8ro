package tui

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"
)

func TestRootRailKeepsEverySelectionVisibleThroughHelpResizeAndBack(t *testing.T) {
	for _, width := range []int{48, 54} {
		for _, notice := range []string{"", "v1.0.1"} {
			t.Run(fmt.Sprintf("%d/notice=%s", width, notice), func(t *testing.T) {
				current := headerNoticeModel(width, 14, notice)
				current = updateModel(t, current, tea.ColorProfileMsg{Profile: colorprofile.NoTTY})
				if notice != "" && current.layout.BodyHeight != 8 {
					t.Fatalf("notice body height=%d, want 8", current.layout.BodyHeight)
				}
				assertSelected := func() {
					t.Helper()
					view := current.View().Content
					assertShellFrame(t, view, current.layout.Width, current.layout.Height)
					lines := strings.Split(stripRenderStyles(view), "\n")
					body := strings.Join(lines[current.layout.HeaderHeight:current.layout.HeaderHeight+current.layout.BodyHeight], "\n")
					if strings.Count(body, "[selected]") != 1 || !strings.Contains(body, current.selectedItem()+" [selected]") {
						t.Fatalf("selection %d is not visible exactly once: %q", current.selection, body)
					}
					if strings.Contains(body, "Other tools") || strings.Contains(body, rootDescription(current.selectedItem())) || current.focus != focusRail || current.contextOffset != 0 {
						t.Fatal("narrow root changed panel/focus/scroll behavior")
					}
				}
				for selection := range 9 {
					if current.selection != selection {
						t.Fatalf("down selection=%d want %d", current.selection, selection)
					}
					assertSelected()
					key := keyCode(tea.KeyDown)
					if selection%2 == 0 {
						key = keyText("s")
					}
					current = updateModel(t, current, key)
				}
				current = updateModel(t, current, keyText("?"))
				current = updateModel(t, current, keyText("q"))
				assertSelected()
				current = updateModel(t, current, tea.WindowSizeMsg{Width: 120, Height: 36})
				if !strings.Contains(stripRenderStyles(current.View().Content), "Exit [selected]") {
					t.Fatal("wide resize lost Exit selection")
				}
				current = updateModel(t, current, tea.WindowSizeMsg{Width: width, Height: 14})
				assertSelected()
				for selection := 8; selection >= 0; selection-- {
					if current.selection != selection {
						t.Fatalf("up selection=%d want %d", current.selection, selection)
					}
					assertSelected()
					key := keyCode(tea.KeyUp)
					if selection%2 == 0 {
						key = keyText("w")
					}
					current = updateModel(t, current, key)
				}
				for range 5 {
					current = updateModel(t, current, keyText("s"))
				}
				current = updateModel(t, current, keyCode(tea.KeyEnter))
				current = updateModel(t, current, keyCode(tea.KeyEscape))
				assertSelected()
				current = updateModel(t, current, tea.WindowSizeMsg{Width: 40, Height: 12})
				assertRenderBounds(t, current.View().Content, 40, 12)
				if !strings.Contains(current.View().Content, tooSmallText) {
					t.Fatal("minimum terminal fallback changed")
				}
				current = updateModel(t, current, tea.WindowSizeMsg{Width: width, Height: 14})
				assertSelected()
			})
		}
	}
}

func TestAPIKeysRootEntryIsolatesReadsAndReturnsOnce(t *testing.T) {
	for _, back := range []tea.KeyPressMsg{keyCode(tea.KeyEscape), keyText("q")} {
		current := headerNoticeModel(96, 28, "")
		current.selection = 5
		keys := current.header.APIKeys.(*headerAPIKeysStub)
		keys.rows = []APIKeyRow{{KeyID: "sentinel-key", Name: "Sentinel", CreatedAt: "2026-01-01T00:00:00Z"}}
		roots := current.header.RootOverview.(*headerRootOverviewStub)
		checkCalls := func(keyReads, rootReads int) {
			t.Helper()
			if keys.calls != keyReads || roots.calls != rootReads || current.header.SetupReadiness.(*headerSetupReadinessStub).calls != 0 ||
				current.header.Accounts.(*headerAccountsStub).calls != 0 || current.header.Platforms.(*headerPlatformsStub).calls != 0 ||
				current.header.Service.(*headerServiceStub).calls != 0 {
				t.Fatal("API entry/help/inner flow/retry/back scheduled unrelated reads")
			}
		}
		next, command := current.Update(keyCode(tea.KeyEnter))
		current = next.(model)
		checkCalls(0, 0)
		if current.screen != screenAPIKeys || current.apiKeys.state != apiKeysLoading || command == nil {
			t.Fatal("root API entry did not start the existing key read")
		}
		message, ok := command().(apiKeysMessage)
		if !ok {
			t.Fatal("entry scheduled work besides the metadata read")
		}
		current = updateModel(t, current, message)
		for step, key := range []tea.KeyPressMsg{keyCode(tea.KeyEnter), keyText("?"), keyCode(tea.KeyEnter), keyText("?"), keyText("?"), keyText("q"), keyText("c"), keyText("q"), keyText("?")} {
			var cmd tea.Cmd
			next, cmd = current.Update(key)
			current = next.(model)
			if cmd != nil || current.screen != screenAPIKeys {
				t.Fatal("list/help/input dispatched unexpected work or navigation")
			}
			if step == 2 && !current.helpVisible {
				t.Fatal("Enter closed modal help")
			}
		}
		if current.apiKeyInputName != "q?" || current.helpVisible || current.apiKeyFlow != apiKeyFlowCreateInput {
			t.Fatal("input lost q/? text precedence")
		}
		current = updateModel(t, current, keyCode(tea.KeyEscape))
		checkCalls(1, 0)
		keys.err = errors.New("sentinel read failure")
		next, command = current.Update(keyText("r"))
		current = updateModel(t, next.(model), command())
		if current.apiKeys.state != apiKeysUnavailable {
			t.Fatal("retry did not retain the unavailable outcome")
		}
		checkCalls(2, 0)
		next, command = current.Update(back)
		current = next.(model)
		if current.screen != screenRoot || current.selection != 5 || current.focus != focusRail || current.apiKeyTargetID != "" || len(current.apiKeys.rows) != 0 {
			t.Fatal("list back lost root selection or retained key state")
		}
		current = updateModel(t, current, rootReturnCommand(t, command))
		checkCalls(2, 1)
	}
}

func TestAPIKeysGuidanceAndCreateInputFitShortNoticeViewport(t *testing.T) {
	for _, width := range []int{48, 54} {
		for _, state := range []apiKeysState{apiKeysLoading, apiKeysEmpty, apiKeysUnavailable, apiKeysReady} {
			current := headerNoticeModel(width, 14, "v1.0.1")
			current.header.APIBaseURL = "http://127.0.0.1:4567/v1"
			current.screen = screenAPIKeys
			current.apiKeys = apiKeysFact{state: state}
			if state == apiKeysReady {
				current.apiKeys.rows = []APIKeyRow{{KeyID: "sentinel-key", Name: "Sentinel", CreatedAt: "2026-01-01T00:00:00Z"}}
			}
			current = current.normalized()
			view := stripRenderStyles(current.View().Content)
			assertShellFrame(t, view, width, 14)
			body := strings.Join(strings.Split(view, "\n")[current.layout.HeaderHeight:current.layout.HeaderHeight+current.layout.BodyHeight], "\n")
			for _, text := range []string{"Try other OpenAI-compatible tools with a key.", "Supported tools are in Platforms.", "Base URL: http://127.0.0.1:4567/v1"} {
				if !strings.Contains(body, text) {
					t.Fatalf("width=%d state=%d guidance missing %q: %q", width, state, text, body)
				}
			}
			for _, notice := range []string{"", "Name is invalid.", "API key creation is unavailable."} {
				current.apiKeyFlow = apiKeyFlowCreateInput
				current.apiKeyInputName, current.apiKeyInputNotice = "sentinel", notice
				current = current.normalized()
				if current.contextHeight() != 7 {
					t.Fatalf("short form content height=%d want 7", current.contextHeight())
				}
				view = stripRenderStyles(current.View().Content)
				assertRenderBounds(t, view, width, 14)
				for _, text := range []string{"Try other OpenAI-compatible tools with a key.", "Supported tools are in Platforms.", "Enter a name for the new API key:", "> sentinel", notice} {
					if !strings.Contains(view, text) {
						t.Fatalf("short form lost %q: %q", text, view)
					}
				}
				if strings.Contains(view, "Press Enter to create, Esc to cancel.") {
					t.Fatal("create form repeats the footer instructions")
				}
				if current.contextViewport().Scrollable || strings.Contains(view, "Base URL:") {
					t.Fatal("short create form requires scrolling or gained a URL row")
				}
			}
		}
	}
}

func TestAPIKeysGuidanceOffsetsKeepTableAndWrappedRecordsVisible(t *testing.T) {
	for _, width := range []int{54, 130} {
		current := headerNoticeModel(width, 14, "v1.0.1")
		current.screen = screenAPIKeys
		current = updateModel(t, current, tea.ColorProfileMsg{Profile: colorprofile.NoTTY})
		for index := range 12 {
			current.apiKeys.rows = append(current.apiKeys.rows, APIKeyRow{
				KeyID: strings.Repeat("a", 58) + fmt.Sprintf("%02d", index) + "abcd", Name: fmt.Sprintf("Sentinel %02d", index), CreatedAt: "2026-01-01T00:00:00Z",
			})
		}
		current.apiKeys.state = apiKeysReady
		current = current.normalized()
		for selection := range 12 {
			presentation := current.contextPresentation()
			wantLine := 5 + selection
			if width == 54 {
				wantLine = 4 + 3*selection
			}
			if presentation.selectedLine == nil || *presentation.selectedLine != wantLine {
				t.Fatalf("width=%d selection=%d selected line=%v want %d", width, selection, presentation.selectedLine, wantLine)
			}
			view := stripRenderStyles(current.View().Content)
			assertRenderBounds(t, view, width, 14)
			row := current.apiKeys.rows[selection]
			if !strings.Contains(view, row.Name) || current.apiKeySelection != selection {
				t.Fatalf("selected metadata record was hidden: width=%d selection=%d: %q", width, selection, view)
			}
			if width == 54 {
				body := strings.Split(view, "\n")[current.layout.HeaderHeight+1 : current.layout.HeaderHeight+current.layout.BodyHeight]
				var id string
				for index, line := range body {
					if strings.Contains(line, row.Name) {
						if index+2 >= len(body) {
							t.Fatal("selected wrapped record was cut")
						}
						id = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(body[index+1]), "ID: ")) + strings.TrimSpace(body[index+2])
						break
					}
				}
				if id != row.KeyID {
					t.Fatalf("selected wrapped ID=%q want exact %q", id, row.KeyID)
				}
			}
			current = updateModel(t, current, keyText("s"))
		}
		current = updateModel(t, current, keyCode(tea.KeyHome))
		if current.apiKeySelection != 0 || (width == 130 && current.contextOffset != 0) {
			t.Fatal("Home lost the first record or the table header when it fits")
		}
		current.layout.BodyHeight = 2 // One physical content row: selection outranks the prefix and header.
		current.contextOffset = 0
		current.ensureAPIKeySelectionVisible()
		if current.contextOffset != *current.contextPresentation().selectedLine {
			t.Fatal("one-row viewport hid the first selected record behind the prefix")
		}
	}
}
