package tui

import (
	"image/color"
	"reflect"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"
	uv "github.com/charmbracelet/ultraviolet"
)

func TestThemeTriggersOnlyRequestBackgroundColor(t *testing.T) {
	for _, profile := range []colorprofile.Profile{colorprofile.TrueColor, colorprofile.ANSI, colorprofile.ANSI256, colorprofile.Ascii, colorprofile.NoTTY} {
		t.Run(profile.String(), func(t *testing.T) {
			current := updateModel(t, modelAtSize(96, 28), tea.ColorProfileMsg{Profile: profile})
			for _, known := range []bool{false, true} {
				current.backgroundKnown = known
				current.refreshStyles()
				before := current.View().Content
				for _, event := range []tea.Msg{tea.FocusMsg{}, tea.FocusMsg{}, uv.LightColorSchemeEvent{}, uv.DarkColorSchemeEvent{}, tea.FocusMsg{}} {
					next, command := current.Update(event)
					current = next.(model)
					if command == nil || !reflect.DeepEqual(command(), tea.RequestBackgroundColor()) {
						t.Fatalf("%T did not request exactly the background color", event)
					}
					if current.backgroundKnown != known || !current.isDark || current.View().Content != before {
						t.Fatalf("%T changed palette before a background response", event)
					}
				}
				next, command := current.Update(tea.BlurMsg{})
				current = next.(model)
				if command != nil || current.View().Content != before {
					t.Fatal("focus loss changed the view or requested a query")
				}
				current = updateModel(t, current, tea.BackgroundColorMsg{Color: color.White})
				if current.isDark || !current.backgroundKnown {
					t.Fatal("background response did not select the light palette")
				}
				if strings.Contains(current.View().Content, "38;2;") != (profile == colorprofile.TrueColor) {
					t.Fatal("background response bypassed the color capacity gate")
				}
				current = updateModel(t, current, tea.BackgroundColorMsg{Color: color.Black})
			}
		})
	}
}

func TestThemeTriggersPreserveDisabledColorGate(t *testing.T) {
	current := updateModel(t, modelAtSize(96, 28), tea.ColorProfileMsg{Profile: colorprofile.TrueColor})
	current.colorEnabled = false
	current.refreshStyles()
	for _, event := range []tea.Msg{tea.FocusMsg{}, uv.LightColorSchemeEvent{}, uv.DarkColorSchemeEvent{}, tea.BackgroundColorMsg{Color: color.White}} {
		next, _ := current.Update(event)
		current = next.(model)
		if strings.Contains(current.View().Content, "38;2;") {
			t.Fatalf("%T bypassed disabled color", event)
		}
	}
}

func TestMainViewsReportFocusIncludingHelpModalAndTooSmall(t *testing.T) {
	current := modelAtSize(96, 28)
	for _, variant := range []string{"root", "help", "modal", "too small"} {
		switch variant {
		case "help":
			current.helpVisible = true
		case "modal":
			current.helpVisible = false
			current.screen = screenAPIKeys
			current.apiKeyFlow = apiKeyFlowCreateInput
		case "too small":
			current.recalculateLayout(20, 6)
		}
		if !current.View().ReportFocus {
			t.Fatalf("%s view does not report focus", variant)
		}
	}
	if (setupPlatformSelectionModel{}).View().ReportFocus {
		t.Fatal("platform selection unexpectedly reports focus")
	}
}
