package tui

import (
	"reflect"
	"testing"
)

func TestConfirmationPresentationsMatchExecutedChoiceAndLiteralRows(t *testing.T) {
	tests := []struct {
		name         string
		presentation func(int) contextPresentation
		wantTitle    string
		wantLines    []string
	}{
		{
			name: "account action",
			presentation: func(selection int) contextPresentation {
				return accountConfirmationPresentation(
					AccountRow{AccountID: "account-1"},
					accountActionItem{action: AccountActionDisable},
					selection,
				)
			},
			wantTitle: "Confirm Change",
			wantLines: []string{
				"Account: account-1",
				"Confirm: Disable this account.",
				"Cancel",
				"Confirm",
			},
		},
		{
			name: "service action",
			presentation: func(selection int) contextPresentation {
				return serviceConfirmationPresentation(
					serviceActionItem{action: ServiceActionInstall},
					selection,
				)
			},
			wantTitle: "Confirm Service Change",
			wantLines: []string{
				"Confirm: Install the background service.",
				"Cancel",
				"Confirm",
			},
		},
		{
			name: "platform action",
			presentation: func(selection int) contextPresentation {
				return platformConfirmationPresentation(
					PlatformRow{DisplayName: "Hermes Agent"},
					platformActionItem{action: PlatformActionSetup},
					selection,
				)
			},
			wantTitle: "Confirm Platform Change",
			wantLines: []string{
				"Platform: Hermes Agent",
				"Confirm: Set up the w8ro.com endpoint.",
				"Cancel",
				"Confirm",
			},
		},
	}
	choices := []string{"Cancel", "Confirm"}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			for selection, wantChoice := range choices {
				presentation := test.presentation(selection)
				if presentation.title != test.wantTitle ||
					!reflect.DeepEqual(presentation.lines, test.wantLines) {
					t.Fatalf(
						"selection %d presentation = %q %#v, want %q %#v",
						selection,
						presentation.title,
						presentation.lines,
						test.wantTitle,
						test.wantLines,
					)
				}
				if presentation.selectedLine == nil {
					t.Fatalf("selection %d has no highlighted line", selection)
				}
				selectedLine := *presentation.selectedLine
				if selectedLine < 0 || selectedLine >= len(presentation.lines) {
					t.Fatalf(
						"selection %d highlighted line %d outside %d rows",
						selection,
						selectedLine,
						len(presentation.lines),
					)
				}
				if got := presentation.lines[selectedLine]; got != wantChoice {
					t.Fatalf(
						"selection %d highlights %q, Enter executes %q",
						selection,
						got,
						wantChoice,
					)
				}
			}
		})
	}
}
