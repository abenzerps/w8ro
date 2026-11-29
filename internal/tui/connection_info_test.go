package tui

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/abenzerps/w8ro/internal/app"
)

func connectionInfoFixture(t *testing.T) app.ConnectionInfo {
	t.Helper()
	info, err := app.NewConnectionInfo("About this connection", []string{
		"Sign in to Antigravity with your Google account.",
		"Enter the authorization code or link here.",
		"Credentials are stored on this computer and sent only to Google.",
	}, []string{
		"Using w8ro may violate your provider's terms and put your account at risk of suspension.",
	})
	if err != nil {
		t.Fatal(err)
	}
	return info
}

func connectionInfoModel(t *testing.T, width, height int) model {
	t.Helper()
	current := screenGoldenModel(t, "add_account", width, height)
	providers := setupProviders()
	providers[0].Kinds[0].ConnectionInfo = connectionInfoFixture(t)
	current.header.AccountSetup = &setupCoordinatorStub{providers: providers, available: true}
	return updateModel(t, current, keyCode(tea.KeyEnter))
}

func TestConnectionInfoScreenGoldens(t *testing.T) {
	for _, size := range []struct {
		width, height int
		colored       bool
	}{
		{54, 14, false}, {80, 24, false}, {120, 36, false}, {80, 24, true},
	} {
		mode := "plain"
		if size.colored {
			mode = "truecolor"
		}
		name := fmt.Sprintf("add_account_info_%dx%d_%s", size.width, size.height, mode)
		t.Run(name, func(t *testing.T) {
			current := connectionInfoModel(t, size.width, size.height)
			content := current.View().Content
			assertRenderBounds(t, content, size.width, size.height)
			plain := stripRenderStyles(content)
			if !strings.Contains(plain, "About this connection") || !strings.Contains(plain, "Continue") || !strings.Contains(plain, "Back") {
				t.Fatal("initial screen lost the beginning or its fixed actions")
			}
			if size.width == 54 && size.height == 14 &&
				(!strings.Contains(plain, "Using w8ro may violate your provider's terms and put") ||
					!strings.Contains(plain, "your account at risk of suspension.")) {
				t.Fatalf("narrow initial screen lost the complete risk notice:\n%s", plain)
			}
			rendered := trimGoldenLines(plain) + "\n"
			if size.colored {
				if !strings.Contains(content, "38;2;") {
					t.Fatal("missing TrueColor styles")
				}
				var escaped strings.Builder
				for _, line := range strings.Split(content, "\n") {
					escaped.WriteString(strconv.Quote(line))
					escaped.WriteByte('\n')
				}
				rendered = escaped.String()
			}
			path := filepath.Join("testdata", "screens", name+".golden")
			if os.Getenv("W8RO_UPDATE_GOLDEN") == "1" {
				if err := os.WriteFile(path, []byte(rendered), 0o644); err != nil {
					t.Fatal(err)
				}
				return
			}
			want, err := os.ReadFile(path)
			if err != nil || string(want) != rendered {
				t.Fatalf("golden %s: %v\n got: %q\nwant: %q", path, err, rendered, want)
			}
		})
	}
}

type connectionInfoEffects struct {
	setupCoordinatorStub
	statePath string
	network   int
}

func (effects *connectionInfoEffects) RoundTrip(*http.Request) (*http.Response, error) {
	effects.network++
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("sentinel"))}, nil
}

func (effects *connectionInfoEffects) StartAccountSetup(request AccountSetupRequest) AccountSetupSession {
	effects.setupCoordinatorStub.StartAccountSetup(request)
	response, _ := effects.RoundTrip(nil)
	_ = response.Body.Close()
	_ = os.WriteFile(effects.statePath, []byte("sentinel changed"), 0o600)
	return nil
}

func TestConnectionInfoBackAndEscapeHaveNoSessionNetworkOrStateChange(t *testing.T) {
	for _, multiple := range []bool{false, true} {
		for _, back := range []bool{false, true} {
			t.Run(fmt.Sprintf("multiple=%t/back=%t", multiple, back), func(t *testing.T) {
				providers := setupProviders()
				providers[0].Kinds[0].ConnectionInfo = connectionInfoFixture(t)
				if multiple {
					providers[0].Kinds = append(providers[0].Kinds, AccountSetupKind{Kind: "sentinel", DisplayName: "Other"})
				}
				path := filepath.Join(t.TempDir(), "state.json")
				before := []byte("sentinel state bytes\n")
				if err := os.WriteFile(path, before, 0o600); err != nil {
					t.Fatal(err)
				}
				effects := &connectionInfoEffects{setupCoordinatorStub: setupCoordinatorStub{providers: providers, available: true}, statePath: path}
				current := setupModel(&effects.setupCoordinatorStub)
				current.header.AccountSetup = effects
				current = updateModel(t, current, keyCode(tea.KeyEnter))
				current = updateModel(t, current, keyCode(tea.KeyEnter))
				if multiple {
					current = updateModel(t, current, keyCode(tea.KeyEnter))
				}
				if current.setupFlow != setupFlowInfo || current.setupSession != nil || effects.starts != 0 {
					t.Fatal("info opened a session")
				}
				key := keyCode(tea.KeyEscape)
				if back {
					current = updateModel(t, current, keyCode(tea.KeyDown))
					key = keyCode(tea.KeyEnter)
				}
				updated, command := current.Update(key)
				current = updated.(model)
				want := setupFlowProvider
				if multiple {
					want = setupFlowKind
				}
				after, err := os.ReadFile(path)
				if current.setupFlow != want || command != nil || current.setupSession != nil || effects.starts != 0 || effects.network != 0 || err != nil || !bytes.Equal(before, after) {
					t.Fatalf("return effects: flow=%v starts=%d network=%d state=%q err=%v", current.setupFlow, effects.starts, effects.network, after, err)
				}
			})
		}
	}
}

func TestConnectionInfoContinueAndUnboundBuild(t *testing.T) {
	for _, available := range []bool{false, true} {
		current := connectionInfoModel(t, 80, 24)
		coordinator := current.header.AccountSetup.(*setupCoordinatorStub)
		coordinator.available = available
		updated, command := current.Update(keyCode(tea.KeyEnter))
		current = updated.(model)
		if available {
			if command == nil || current.setupFlow != setupFlowStarting || coordinator.starts != 0 {
				t.Fatal("Continue did not schedule authorization")
			}
			command()
			if coordinator.starts != 1 {
				t.Fatal("Continue did not start exactly one session")
			}
		} else if command != nil || coordinator.starts != 0 || current.setupFlow != setupFlowResult || strings.Join(current.contextPresentation().lines, "\n") != "This build cannot authorize accounts." {
			t.Fatal("unbound build did not show the existing result after Continue")
		}
	}
}

func TestConnectionInfoWAndSSelectWithoutStartingSession(t *testing.T) {
	current := connectionInfoModel(t, 80, 24)
	coordinator := current.header.AccountSetup.(*setupCoordinatorStub)
	for _, selection := range []struct {
		key  string
		want int
	}{{"s", 1}, {"w", 0}} {
		updated, command := current.Update(keyText(selection.key))
		current = updated.(model)
		if command != nil || current.setupInfoSelection != selection.want || current.setupFlow != setupFlowInfo || current.setupSession != nil || coordinator.starts != 0 {
			t.Fatalf("%s selection=%d starts=%d", selection.key, current.setupInfoSelection, coordinator.starts)
		}
	}
	help := strings.Join(renderHelpLines(current.focus, connectionInfoKeyHints()), "\n")
	if !strings.Contains(help, "↑/w/↓/s") {
		t.Fatal("help omitted selection aliases")
	}
	updated, command := current.Update(keyCode(tea.KeyEnter))
	current = updated.(model)
	if command == nil || current.setupFlow != setupFlowStarting || coordinator.starts != 0 {
		t.Fatal("Enter did not schedule authorization")
	}
	command()
	if coordinator.starts != 1 {
		t.Fatal("Enter did not start exactly one session")
	}
}

func TestConnectionInfoViewportFitBoundary(t *testing.T) {
	for _, tc := range []struct {
		height     int
		scrollable bool
	}{
		{height: 15, scrollable: false},
		{height: 14, scrollable: true},
	} {
		t.Run(renderSizeName(80, tc.height), func(t *testing.T) {
			current := connectionInfoModel(t, 80, tc.height)
			if got := current.contextViewport().Scrollable; got != tc.scrollable {
				t.Fatalf("scrollable = %t, want %t", got, tc.scrollable)
			}
			view := stripRenderStyles(current.View().Content)
			rows := strings.Split(trimGoldenLines(view), "\n")
			if len(rows) != tc.height {
				t.Fatalf("rendered %d rows, want %d", len(rows), tc.height)
			}
			if got := strings.Join(rows[tc.height-4:tc.height-1], "\n"); got != "\n Continue\n Back" {
				t.Fatalf("rows above footer = %q", got)
			}
			if got := strings.Contains(view, "only to Google."); got == tc.scrollable {
				t.Fatalf("last step visible = %t with scrollable = %t", got, tc.scrollable)
			}
			if footer := rows[tc.height-1]; !strings.HasPrefix(footer, "Enter Select") || !strings.HasSuffix(footer, "? Help  Esc Back") {
				t.Fatalf("footer = %q", footer)
			}
		})
	}
}

func TestConnectionInfoScrollResizeAndHelp(t *testing.T) {
	current := connectionInfoModel(t, 54, 14)
	assertActions := func(continueRow int) {
		t.Helper()
		rows := strings.Split(trimGoldenLines(stripRenderStyles(current.View().Content)), "\n")
		if len(rows) <= continueRow || rows[continueRow-1] != " Continue" || rows[continueRow] != " Back" {
			t.Fatalf("expected Continue and Back at rows %d and %d, got %q", continueRow, continueRow+1, rows)
		}
	}
	if current.contextOffset != 0 || !current.contextViewport().Scrollable {
		t.Fatal("initial viewport is not the beginning")
	}
	if view := stripRenderStyles(current.View().Content); !strings.Contains(view, "Using w8ro may violate your provider's terms and put") || !strings.Contains(view, "your account at risk of suspension.") {
		t.Fatalf("initial narrow view did not show the full risk notice: %q", view)
	}
	assertActions(12)
	if !strings.Contains(strings.Join(current.contextPresentation().lines, "\n"), "only to Google.") {
		t.Fatal("wrapping lost words")
	}
	current = updateModel(t, current, keyCode(tea.KeyEnd))
	if view := stripRenderStyles(current.View().Content); !strings.Contains(view, "3. Credentials are stored on this computer and sent") || !strings.Contains(view, "only to Google.") {
		t.Fatal("last step cannot be reached")
	}
	assertActions(12)
	for _, size := range []struct {
		width, height int
		continueRow   int
		scrollable    bool
	}{{80, 24, 14, false}, {120, 36, 13, false}, {54, 14, 12, true}} {
		current = updateModel(t, current, tea.WindowSizeMsg{Width: size.width, Height: size.height})
		viewport := current.contextViewport()
		if current.contextOffset != 0 || viewport.Scrollable != size.scrollable {
			t.Fatalf("resize to %dx%d: offset=%d scrollable=%t", size.width, size.height, current.contextOffset, viewport.Scrollable)
		}
		assertActions(size.continueRow)
	}
	current = updateModel(t, current, keyCode(tea.KeyEnd))
	current = updateModel(t, current, keyCode(tea.KeyHome))
	if current.contextOffset != 0 {
		t.Fatal("Home did not reach beginning")
	}
	assertActions(12)
	current = updateModel(t, current, keyCode(tea.KeyPgDown))
	if current.contextOffset == 0 {
		t.Fatal("Page Down did not scroll")
	}
	assertActions(12)
	current = updateModel(t, current, keyCode(tea.KeyPgUp))
	if current.contextOffset != 0 {
		t.Fatal("Page Up did not return")
	}
	assertActions(12)
	current = updateModel(t, current, keyText("?"))
	if !current.helpVisible {
		t.Fatal("help did not open")
	}
	help := strings.Join(current.contextPresentation().lines, "\n")
	for _, text := range []string{"Continue starts sign-in", "without starting sign-in", "PgUp/PgDn", "Home/End"} {
		if !strings.Contains(help, text) {
			t.Fatalf("help missing %q", text)
		}
	}
	current = updateModel(t, current, keyCode(tea.KeyEscape))
	if current.helpVisible || current.setupFlow != setupFlowInfo {
		t.Fatal("closing help left information step")
	}
	footer := stripRenderStyles(renderFooter(current.keyHints(true), 54, current.styles))
	if !strings.HasPrefix(footer, "Enter Select") || !strings.HasSuffix(footer, "? Help  Esc Back") {
		t.Fatalf("footer = %q", footer)
	}
}
