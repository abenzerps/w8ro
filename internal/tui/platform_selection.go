package tui

import (
	"errors"
	"io"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

const (
	setupPlatformSelectionTitle = "Select platforms to configure"
	setupPlatformSelectionHelp  = "Up/Down move; Space toggle; Enter confirm."
)

type SetupPlatformOption struct {
	ID          string
	DisplayName string
	Blocked     bool
}

type SetupPlatformSelection struct {
	SelectedIDs []string
	Cancelled   bool
}

type setupPlatformSelectionModel struct {
	options   []SetupPlatformOption
	selected  []bool
	focus     int
	confirmed bool
	cancelled bool
}

func newSetupPlatformSelectionModel(
	options []SetupPlatformOption,
) (setupPlatformSelectionModel, error) {
	if !validSetupPlatformOptions(options) {
		return setupPlatformSelectionModel{}, programUnavailableError{}
	}
	cloned := append([]SetupPlatformOption(nil), options...)
	return setupPlatformSelectionModel{
		options:  cloned,
		selected: make([]bool, len(cloned)),
	}, nil
}

func validSetupPlatformOptions(options []SetupPlatformOption) bool {
	if len(options) == 0 {
		return false
	}
	seen := make(map[string]struct{}, len(options))
	for _, option := range options {
		if !validSystemText(option.ID) || !validSystemText(option.DisplayName) {
			return false
		}
		if _, duplicate := seen[option.ID]; duplicate {
			return false
		}
		seen[option.ID] = struct{}{}
	}
	return true
}

func (setupPlatformSelectionModel) Init() tea.Cmd { return nil }

func (current setupPlatformSelectionModel) Update(message tea.Msg) (tea.Model, tea.Cmd) {
	keyMessage, ok := message.(tea.KeyPressMsg)
	if !ok {
		return current, nil
	}
	key := keyMessage.Key()
	switch {
	case keyMessage.String() == "ctrl+c" || isEscapeKey(key):
		current.cancelled = true
		return current, tea.Quit
	case key.Code == tea.KeyUp:
		current.focus = clamp(current.focus-1, 0, len(current.options)-1)
	case key.Code == tea.KeyDown:
		current.focus = clamp(current.focus+1, 0, len(current.options)-1)
	case key.Code == ' ' || key.Text == " ":
		if !current.options[current.focus].Blocked {
			current.selected[current.focus] = !current.selected[current.focus]
		}
	case key.Code == tea.KeyEnter:
		current.confirmed = true
		return current, tea.Quit
	}
	return current, nil
}

func (current setupPlatformSelectionModel) View() tea.View {
	lines := make([]string, 0, len(current.options)+2)
	lines = append(lines, setupPlatformSelectionTitle)
	focusStyle := lipgloss.NewStyle().Bold(true)
	for index, option := range current.options {
		marker := "[ ]"
		if current.selected[index] {
			marker = "[x]"
		}
		line := marker + " " + option.DisplayName + " (" + option.ID + ")"
		if option.Blocked {
			line += " [blocked]"
		}
		if index == current.focus {
			line = focusStyle.Render(line)
		}
		lines = append(lines, line)
	}
	lines = append(lines, setupPlatformSelectionHelp)
	view := tea.NewView(strings.Join(lines, "\n"))
	view.AltScreen = true
	return view
}

func (current setupPlatformSelectionModel) result() SetupPlatformSelection {
	result := SetupPlatformSelection{Cancelled: current.cancelled || !current.confirmed}
	if result.Cancelled {
		return result
	}
	for index, selected := range current.selected {
		if selected && !current.options[index].Blocked {
			result.SelectedIDs = append(result.SelectedIDs, current.options[index].ID)
		}
	}
	return result
}

func RunSetupPlatformSelection(
	input io.Reader,
	output io.Writer,
	options []SetupPlatformOption,
) (SetupPlatformSelection, error) {
	if input == nil || output == nil {
		return SetupPlatformSelection{}, programUnavailableError{}
	}
	initial, err := newSetupPlatformSelectionModel(options)
	if err != nil {
		return SetupPlatformSelection{}, err
	}
	program := tea.NewProgram(
		initial,
		tea.WithInput(input),
		tea.WithOutput(output),
		tea.WithoutSignalHandler(),
	)
	final, runErr := runProgramWithSignals(program)
	if errors.Is(runErr, tea.ErrInterrupted) {
		return SetupPlatformSelection{Cancelled: true}, nil
	}
	if runErr != nil {
		return SetupPlatformSelection{}, runErr
	}
	completed, ok := final.(setupPlatformSelectionModel)
	if !ok {
		return SetupPlatformSelection{}, programUnavailableError{}
	}
	return completed.result(), nil
}
