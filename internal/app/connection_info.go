package app

import (
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const maxConnectionInfoLineBytes = 256

// ConnectionInfo is immutable, non-secret guidance shown before account add.
// Its zero value means that the account kind needs no information step.
type ConnectionInfo struct {
	title     string
	steps     [5]string
	notes     [3]string
	stepCount int
	noteCount int
}

func NewConnectionInfo(title string, steps, notes []string) (ConnectionInfo, error) {
	if len(steps) > 5 || len(notes) > 3 {
		return ConnectionInfo{}, providerRegistryError("connection_info_invalid")
	}
	info := ConnectionInfo{title: title, stepCount: len(steps), noteCount: len(notes)}
	copy(info.steps[:], steps)
	copy(info.notes[:], notes)
	if err := info.Validate(); err != nil {
		return ConnectionInfo{}, err
	}
	return info, nil
}

func (info ConnectionInfo) IsZero() bool  { return info == (ConnectionInfo{}) }
func (info ConnectionInfo) Title() string { return info.title }
func (info ConnectionInfo) Steps() []string {
	return append([]string(nil), info.steps[:info.stepCount]...)
}
func (info ConnectionInfo) Notes() []string {
	return append([]string(nil), info.notes[:info.noteCount]...)
}

func (info ConnectionInfo) Text() string {
	if info.IsZero() {
		return ""
	}
	var text strings.Builder
	text.WriteString(info.title)
	text.WriteByte('\n')
	if info.noteCount > 0 {
		for _, note := range info.Notes() {
			text.WriteByte('\n')
			text.WriteString(note)
		}
		text.WriteByte('\n')
	}
	for index, step := range info.Steps() {
		text.WriteByte('\n')
		text.WriteString(strconv.Itoa(index + 1))
		text.WriteString(". ")
		text.WriteString(step)
	}
	return text.String()
}

func (info ConnectionInfo) Validate() error {
	if info.IsZero() {
		return nil
	}
	if info.stepCount < 1 || info.stepCount > len(info.steps) ||
		info.noteCount < 0 || info.noteCount > len(info.notes) ||
		!validConnectionInfoLine(info.title, 0) {
		return providerRegistryError("connection_info_invalid")
	}
	for index, step := range info.steps {
		if index < info.stepCount && !validConnectionInfoLine(step, 3) ||
			index >= info.stepCount && step != "" {
			return providerRegistryError("connection_info_invalid")
		}
	}
	for index, note := range info.notes {
		if index < info.noteCount && !validConnectionInfoLine(note, 0) ||
			index >= info.noteCount && note != "" {
			return providerRegistryError("connection_info_invalid")
		}
	}
	if len(info.Text()) > maxSetupPresentationBytes {
		return providerRegistryError("connection_info_invalid")
	}
	return nil
}

func validConnectionInfoLine(value string, prefixBytes int) bool {
	if value == "" || len(value)+prefixBytes > maxConnectionInfoLineBytes ||
		!utf8.ValidString(value) || strings.TrimSpace(value) != value {
		return false
	}
	for _, character := range value {
		if !unicode.IsPrint(character) {
			return false
		}
	}
	return true
}
