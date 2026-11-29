package tui

import (
	"strings"

	"github.com/charmbracelet/colorprofile"
)

// OutputSnapshot is the injected external state that determines how lifecycle
// output is presented. Detection never reads the process environment.
type OutputSnapshot struct {
	// StdoutTTY reports whether standard output is a terminal.
	StdoutTTY bool
	// Width is the terminal width in cells; zero means unknown.
	Width int
	// Environ holds KEY=VALUE pairs such as os.Environ().
	Environ []string
}

// OutputMode is the resolved presentation of an inline lifecycle run.
type OutputMode struct {
	// Plain disables animation, the progress bar, and styling; every step is
	// written as its own line.
	Plain bool
	// Color enables styling; fixed palette colours additionally require a known
	// background and the TrueColor profile.
	Color bool
	// ASCII replaces Unicode symbols with ASCII fallbacks.
	ASCII bool
	// Bar allows the sixteen-cell download bar.
	Bar bool
	// Dark selects the dark palette variant.
	Dark bool
	// BackgroundKnown reports a valid COLORFGBG background.
	BackgroundKnown bool
	// Width is the terminal width in cells; zero means unknown.
	Width int
	// Profile is the colour depth the renderer emits.
	Profile colorprofile.Profile
}

const (
	inlineBarMinWidth  = 60
	inlineLineMaxWidth = 72
)

// DetectOutputMode resolves the output mode from an injected snapshot. An
// unreadable terminal width falls back to plain output: without geometry the
// renderer must not move the cursor.
func DetectOutputMode(snapshot OutputSnapshot) OutputMode {
	environment := newInlineEnviron(snapshot.Environ)
	term := environment.get("TERM")
	width := 0
	if snapshot.StdoutTTY {
		width = max(snapshot.Width, 0)
	}
	plain := !snapshot.StdoutTTY ||
		term == "dumb" ||
		environment.get("CI") != "" ||
		width <= 0

	dark, backgroundKnown := colorFgBg(environment.get("COLORFGBG"))
	mode := OutputMode{
		Plain:           plain,
		ASCII:           plain || !utf8Locale(environment),
		Bar:             !plain && width >= inlineBarMinWidth,
		Dark:            dark,
		BackgroundKnown: backgroundKnown,
		Width:           width,
		Profile:         colorprofile.Ascii,
	}
	if plain || environment.get("NO_COLOR") != "" {
		return mode
	}
	profile := colorprofile.Env(inlineColorDepthEnviron(snapshot.Environ))
	if profile < colorprofile.ANSI {
		return mode
	}
	mode.Color = true
	mode.Profile = profile
	return mode
}

// ClipWidth is the cell budget for live clipping and final body wrapping. Zero
// means the width is unknown and lines are neither clipped nor wrapped.
func (mode OutputMode) ClipWidth() int {
	if mode.Width <= 0 {
		return 0
	}
	return max(1, min(mode.Width-1, inlineLineMaxWidth))
}

type inlineEnviron map[string]string

func newInlineEnviron(pairs []string) inlineEnviron {
	environment := make(inlineEnviron, len(pairs))
	for _, pair := range pairs {
		key, value, found := strings.Cut(pair, "=")
		if !found || key == "" {
			continue
		}
		environment[key] = value
	}
	return environment
}

func (environment inlineEnviron) get(key string) string {
	return environment[key]
}

// inlineColorDecisionKeys are resolved by DetectOutputMode itself. They are
// removed before the colour depth is derived from TERM and COLORTERM only.
var inlineColorDecisionKeys = map[string]struct{}{
	"NO_COLOR":       {},
	"CLICOLOR":       {},
	"CLICOLOR_FORCE": {},
}

func inlineColorDepthEnviron(pairs []string) []string {
	filtered := make([]string, 0, len(pairs))
	for _, pair := range pairs {
		key, _, _ := strings.Cut(pair, "=")
		if _, drop := inlineColorDecisionKeys[key]; drop {
			continue
		}
		filtered = append(filtered, pair)
	}
	return filtered
}

// utf8Locale reports whether the message locale uses UTF-8. An unset locale is
// treated as UTF-8; only an explicit non-UTF-8 locale selects ASCII symbols.
func utf8Locale(environment inlineEnviron) bool {
	locale := environment.get("LC_ALL")
	if locale == "" {
		locale = environment.get("LC_CTYPE")
	}
	if locale == "" {
		locale = environment.get("LANG")
	}
	if locale == "" {
		return true
	}
	normalized := strings.ToLower(locale)
	return strings.Contains(normalized, "utf-8") || strings.Contains(normalized, "utf8")
}

// colorFgBg accepts canonical ANSI indexes in fg;bg or fg;extra;bg form.
// Only the optional extra field may be the literal "default". Unknown input
// never permits a fixed palette, even though Dark retains its default value.
func colorFgBg(value string) (dark, known bool) {
	fields := strings.Split(value, ";")
	if len(fields) != 2 && len(fields) != 3 {
		return true, false
	}
	for index, field := range fields {
		if len(fields) == 3 && index == 1 && field == "default" {
			continue
		}
		if !canonicalANSIIndex(field) {
			return true, false
		}
	}
	background := fields[len(fields)-1]
	return background != "7" && background != "15", true
}

func canonicalANSIIndex(value string) bool {
	return len(value) == 1 && value[0] >= '0' && value[0] <= '9' ||
		len(value) == 2 && value[0] == '1' && value[1] >= '0' && value[1] <= '5'
}
