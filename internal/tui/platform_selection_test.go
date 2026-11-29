package tui

import (
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
)

func TestSetupPlatformSelectionIsLinearSafeDefaultAndBlockedRowsCannotToggle(t *testing.T) {
	current, err := newSetupPlatformSelectionModel([]SetupPlatformOption{
		{ID: "hermes", DisplayName: "Hermes Agent"},
		{ID: "openclaw", DisplayName: "OpenClaw", Blocked: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	view := current.View().Content
	for _, line := range []string{
		setupPlatformSelectionTitle,
		"[ ] Hermes Agent (hermes)",
		"[ ] OpenClaw (openclaw) [blocked]",
		setupPlatformSelectionHelp,
	} {
		if !strings.Contains(view, line) {
			t.Fatalf("selection view missing %q: %q", line, view)
		}
	}
	if result := current.result(); !result.Cancelled || len(result.SelectedIDs) != 0 {
		t.Fatalf("unconfirmed safe default = %+v", result)
	}

	updated, _ := current.Update(tea.KeyPressMsg(tea.Key{Code: ' '}))
	current = updated.(setupPlatformSelectionModel)
	updated, _ = current.Update(tea.KeyPressMsg(tea.Key{Code: tea.KeyDown}))
	current = updated.(setupPlatformSelectionModel)
	updated, _ = current.Update(tea.KeyPressMsg(tea.Key{Code: ' '}))
	current = updated.(setupPlatformSelectionModel)
	updated, command := current.Update(tea.KeyPressMsg(tea.Key{Code: tea.KeyEnter}))
	current = updated.(setupPlatformSelectionModel)
	if command == nil {
		t.Fatal("Enter did not confirm selection")
	}
	result := current.result()
	if result.Cancelled || len(result.SelectedIDs) != 1 || result.SelectedIDs[0] != "hermes" {
		t.Fatalf("confirmed selection = %+v", result)
	}
}

func TestSetupPlatformSelectionEscapeCancelsAndValidationRejectsDuplicates(t *testing.T) {
	if _, err := newSetupPlatformSelectionModel([]SetupPlatformOption{
		{ID: "hermes", DisplayName: "Hermes Agent"},
		{ID: "hermes", DisplayName: "Duplicate"},
	}); err == nil {
		t.Fatal("duplicate platform option accepted")
	}
	current, err := newSetupPlatformSelectionModel([]SetupPlatformOption{{
		ID: "hermes", DisplayName: "Hermes Agent",
	}})
	if err != nil {
		t.Fatal(err)
	}
	updated, command := current.Update(tea.KeyPressMsg(tea.Key{Code: tea.KeyEscape}))
	current = updated.(setupPlatformSelectionModel)
	if command == nil || !current.result().Cancelled {
		t.Fatalf("escape result = %+v command=%v", current.result(), command)
	}
}

func TestRunSetupPlatformSelectionRejectsNilIOAndInvalidOptions(t *testing.T) {
	validOptions := []SetupPlatformOption{
		{ID: "hermes", DisplayName: "Hermes Agent"},
	}
	var unavailable programUnavailableError
	var output synchronizedBuffer

	if _, err := RunSetupPlatformSelection(nil, &output, validOptions); !errors.As(err, &unavailable) {
		t.Fatalf("nil input error = %v, want programUnavailableError", err)
	}
	if _, err := RunSetupPlatformSelection(strings.NewReader(""), nil, validOptions); !errors.As(err, &unavailable) {
		t.Fatalf("nil output error = %v, want programUnavailableError", err)
	}
	for _, invalid := range [][]SetupPlatformOption{
		nil,
		{},
		{{ID: "", DisplayName: "Hermes"}},
		{{ID: "hermes", DisplayName: ""}},
		{{ID: "hermes\n", DisplayName: "Hermes"}},
		{
			{ID: "hermes", DisplayName: "Hermes"},
			{ID: "hermes", DisplayName: "Duplicate"},
		},
	} {
		if _, err := RunSetupPlatformSelection(strings.NewReader(""), &output, invalid); !errors.As(err, &unavailable) {
			t.Fatalf("invalid options %+v error = %v, want programUnavailableError", invalid, err)
		}
	}
}

func TestRunSetupPlatformSelectionSelectsAndConfirms(t *testing.T) {
	input, writer := io.Pipe()
	defer input.Close()
	defer writer.Close()
	var output synchronizedBuffer

	options := []SetupPlatformOption{
		{ID: "hermes", DisplayName: "Hermes Agent"},
		{ID: "openclaw", DisplayName: "OpenClaw", Blocked: true},
		{ID: "opencode", DisplayName: "OpenCode"},
	}

	type selectionResult struct {
		selection SetupPlatformSelection
		err       error
	}
	done := make(chan selectionResult, 1)
	go func() {
		selection, err := RunSetupPlatformSelection(input, &output, options)
		done <- selectionResult{selection: selection, err: err}
	}()

	waitForProgramOutput(t, &output, enterAltScreen)
	// Toggle first item, move down to blocked item and attempt toggle, move down
	// to third item, toggle it, then confirm with Enter.
	if _, err := writer.Write([]byte(" \x1b[B \x1b[B \r")); err != nil {
		t.Fatal(err)
	}

	select {
	case got := <-done:
		if got.err != nil {
			t.Fatalf("RunSetupPlatformSelection error = %v", got.err)
		}
		want := SetupPlatformSelection{
			SelectedIDs: []string{"hermes", "opencode"},
			Cancelled:   false,
		}
		if !reflect.DeepEqual(got.selection, want) {
			t.Fatalf("selection = %+v, want %+v", got.selection, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("RunSetupPlatformSelection did not finish after confirm")
	}
}

func TestRunSetupPlatformSelectionEscapeAndInterruptCancel(t *testing.T) {
	for _, tc := range []struct {
		name  string
		bytes []byte
	}{
		{name: "escape", bytes: []byte{0x1b}},
		{name: "ctrl_c", bytes: []byte{0x03}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input, writer := io.Pipe()
			defer input.Close()
			defer writer.Close()
			var output synchronizedBuffer

			options := []SetupPlatformOption{
				{ID: "hermes", DisplayName: "Hermes Agent"},
			}

			type selectionResult struct {
				selection SetupPlatformSelection
				err       error
			}
			done := make(chan selectionResult, 1)
			go func() {
				selection, err := RunSetupPlatformSelection(input, &output, options)
				done <- selectionResult{selection: selection, err: err}
			}()

			waitForProgramOutput(t, &output, enterAltScreen)
			if _, err := writer.Write(tc.bytes); err != nil {
				t.Fatal(err)
			}

			select {
			case got := <-done:
				if got.err != nil {
					t.Fatalf("RunSetupPlatformSelection error = %v", got.err)
				}
				if !got.selection.Cancelled || len(got.selection.SelectedIDs) != 0 {
					t.Fatalf("cancelled selection = %+v, want Cancelled=true and empty SelectedIDs", got.selection)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("RunSetupPlatformSelection did not finish after %s", tc.name)
			}
		})
	}
}
