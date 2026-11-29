package tui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/colorprofile"
)

func TestDetectOutputModeDecisionTable(t *testing.T) {
	terminal := []string{"TERM=xterm-256color", "COLORTERM=truecolor", "LANG=en_US.UTF-8"}
	withEnv := func(extra ...string) []string {
		pairs := make([]string, 0, len(terminal)+len(extra))
		pairs = append(pairs, terminal...)
		return append(pairs, extra...)
	}
	tests := []struct {
		name     string
		snapshot OutputSnapshot
		plain    bool
		color    bool
		ascii    bool
		bar      bool
		dark     bool
		width    int
		profile  colorprofile.Profile
	}{
		{
			name:     "color terminal",
			snapshot: OutputSnapshot{StdoutTTY: true, Width: 100, Environ: withEnv()},
			bar:      true,
			dark:     true,
			width:    100,
			profile:  colorprofile.TrueColor,
			color:    true,
		},
		{
			name:     "light background 0;15",
			snapshot: OutputSnapshot{StdoutTTY: true, Width: 100, Environ: withEnv("COLORFGBG=0;15")},
			bar:      true,
			width:    100,
			profile:  colorprofile.TrueColor,
			color:    true,
		},
		{
			name:     "light background 0;7",
			snapshot: OutputSnapshot{StdoutTTY: true, Width: 100, Environ: withEnv("COLORFGBG=0;7")},
			bar:      true,
			width:    100,
			profile:  colorprofile.TrueColor,
			color:    true,
		},
		{
			name:     "dark background 15;0",
			snapshot: OutputSnapshot{StdoutTTY: true, Width: 100, Environ: withEnv("COLORFGBG=15;0")},
			bar:      true,
			dark:     true,
			width:    100,
			profile:  colorprofile.TrueColor,
			color:    true,
		},
		{
			name:     "bright black background is dark",
			snapshot: OutputSnapshot{StdoutTTY: true, Width: 100, Environ: withEnv("COLORFGBG=7;8")},
			bar:      true,
			dark:     true,
			width:    100,
			profile:  colorprofile.TrueColor,
			color:    true,
		},
		{
			name:     "default background fields are dark",
			snapshot: OutputSnapshot{StdoutTTY: true, Width: 100, Environ: withEnv("COLORFGBG=default;default")},
			bar:      true,
			dark:     true,
			width:    100,
			profile:  colorprofile.TrueColor,
			color:    true,
		},
		{
			name:     "empty background is dark",
			snapshot: OutputSnapshot{StdoutTTY: true, Width: 100, Environ: withEnv("COLORFGBG=")},
			bar:      true,
			dark:     true,
			width:    100,
			profile:  colorprofile.TrueColor,
			color:    true,
		},
		{
			name:     "malformed background is dark",
			snapshot: OutputSnapshot{StdoutTTY: true, Width: 100, Environ: withEnv("COLORFGBG=banana")},
			bar:      true,
			dark:     true,
			width:    100,
			profile:  colorprofile.TrueColor,
			color:    true,
		},
		{
			name:     "stdout is not a terminal",
			snapshot: OutputSnapshot{Width: 100, Environ: withEnv()},
			plain:    true,
			ascii:    true,
			dark:     true,
			profile:  colorprofile.Ascii,
		},
		{
			name:     "dumb terminal",
			snapshot: OutputSnapshot{StdoutTTY: true, Width: 100, Environ: []string{"TERM=dumb"}},
			plain:    true,
			ascii:    true,
			dark:     true,
			width:    100,
			profile:  colorprofile.Ascii,
		},
		{
			name:     "ci variable",
			snapshot: OutputSnapshot{StdoutTTY: true, Width: 100, Environ: withEnv("CI=1")},
			plain:    true,
			ascii:    true,
			dark:     true,
			width:    100,
			profile:  colorprofile.Ascii,
		},
		{
			name:     "empty ci variable keeps the terminal",
			snapshot: OutputSnapshot{StdoutTTY: true, Width: 100, Environ: withEnv("CI=")},
			bar:      true,
			dark:     true,
			width:    100,
			profile:  colorprofile.TrueColor,
			color:    true,
		},
		{
			name:     "no color keeps symbols and animation",
			snapshot: OutputSnapshot{StdoutTTY: true, Width: 100, Environ: withEnv("NO_COLOR=1")},
			bar:      true,
			dark:     true,
			width:    100,
			profile:  colorprofile.Ascii,
		},
		{
			name:     "empty no color keeps color",
			snapshot: OutputSnapshot{StdoutTTY: true, Width: 100, Environ: withEnv("NO_COLOR=")},
			bar:      true,
			dark:     true,
			width:    100,
			profile:  colorprofile.TrueColor,
			color:    true,
		},
		{
			name:     "non utf8 lang",
			snapshot: OutputSnapshot{StdoutTTY: true, Width: 100, Environ: withEnv("LANG=C")},
			ascii:    true,
			bar:      true,
			dark:     true,
			width:    100,
			profile:  colorprofile.TrueColor,
			color:    true,
		},
		{
			name:     "posix lc_ctype wins over utf8 lang",
			snapshot: OutputSnapshot{StdoutTTY: true, Width: 100, Environ: withEnv("LC_CTYPE=POSIX")},
			ascii:    true,
			bar:      true,
			dark:     true,
			width:    100,
			profile:  colorprofile.TrueColor,
			color:    true,
		},
		{
			name:     "utf8 lc_all wins",
			snapshot: OutputSnapshot{StdoutTTY: true, Width: 100, Environ: withEnv("LC_ALL=en_US.UTF-8", "LANG=C")},
			bar:      true,
			dark:     true,
			width:    100,
			profile:  colorprofile.TrueColor,
			color:    true,
		},
		{
			name:     "utf8 without dash",
			snapshot: OutputSnapshot{StdoutTTY: true, Width: 100, Environ: withEnv("LANG=tr_TR.UTF8")},
			bar:      true,
			dark:     true,
			width:    100,
			profile:  colorprofile.TrueColor,
			color:    true,
		},
		{
			name:     "narrow terminal hides the bar",
			snapshot: OutputSnapshot{StdoutTTY: true, Width: 59, Environ: withEnv()},
			dark:     true,
			width:    59,
			profile:  colorprofile.TrueColor,
			color:    true,
		},
		{
			name:     "sixty columns keeps the bar",
			snapshot: OutputSnapshot{StdoutTTY: true, Width: 60, Environ: withEnv()},
			bar:      true,
			dark:     true,
			width:    60,
			profile:  colorprofile.TrueColor,
			color:    true,
		},
		{
			name:     "unknown width falls back to plain",
			snapshot: OutputSnapshot{StdoutTTY: true, Environ: withEnv()},
			plain:    true,
			ascii:    true,
			dark:     true,
			profile:  colorprofile.Ascii,
		},
		{
			name:     "ansi256 terminal",
			snapshot: OutputSnapshot{StdoutTTY: true, Width: 100, Environ: []string{"TERM=xterm-256color", "LANG=en_US.UTF-8"}},
			bar:      true,
			dark:     true,
			width:    100,
			profile:  colorprofile.ANSI256,
			color:    true,
		},
		{
			name:     "ansi terminal",
			snapshot: OutputSnapshot{StdoutTTY: true, Width: 100, Environ: []string{"TERM=xterm", "LANG=en_US.UTF-8"}},
			bar:      true,
			dark:     true,
			width:    100,
			profile:  colorprofile.ANSI,
			color:    true,
		},
		{
			name:     "unset term disables color",
			snapshot: OutputSnapshot{StdoutTTY: true, Width: 100, Environ: []string{"LANG=en_US.UTF-8"}},
			bar:      true,
			dark:     true,
			width:    100,
			profile:  colorprofile.Ascii,
		},
		{
			name:     "no color value is not parsed as a boolean",
			snapshot: OutputSnapshot{StdoutTTY: true, Width: 100, Environ: withEnv("NO_COLOR=yes")},
			bar:      true,
			dark:     true,
			width:    100,
			profile:  colorprofile.Ascii,
		},
		{
			name:     "no color zero still disables color",
			snapshot: OutputSnapshot{StdoutTTY: true, Width: 100, Environ: withEnv("NO_COLOR=0")},
			bar:      true,
			dark:     true,
			width:    100,
			profile:  colorprofile.Ascii,
		},
		{
			name:     "clicolor zero is ignored",
			snapshot: OutputSnapshot{StdoutTTY: true, Width: 100, Environ: withEnv("CLICOLOR=0")},
			bar:      true,
			dark:     true,
			width:    100,
			profile:  colorprofile.TrueColor,
			color:    true,
		},
		{
			name:     "clicolor force is ignored",
			snapshot: OutputSnapshot{StdoutTTY: true, Width: 100, Environ: withEnv("CLICOLOR_FORCE=1")},
			bar:      true,
			dark:     true,
			width:    100,
			profile:  colorprofile.TrueColor,
			color:    true,
		},
		{
			name: "clicolor force cannot enable color without term",
			snapshot: OutputSnapshot{
				StdoutTTY: true,
				Width:     100,
				Environ:   []string{"CLICOLOR_FORCE=1", "LANG=en_US.UTF-8"},
			},
			bar:     true,
			dark:    true,
			width:   100,
			profile: colorprofile.Ascii,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mode := DetectOutputMode(test.snapshot)
			if mode.Plain != test.plain ||
				mode.Color != test.color ||
				mode.ASCII != test.ascii ||
				mode.Bar != test.bar ||
				mode.Dark != test.dark ||
				mode.Width != test.width ||
				mode.Profile != test.profile {
				t.Fatalf("DetectOutputMode() = %+v, want plain=%t color=%t ascii=%t bar=%t dark=%t width=%d profile=%s",
					mode, test.plain, test.color, test.ascii, test.bar, test.dark, test.width, test.profile)
			}
		})
	}
}

func TestDetectOutputModeIgnoresProcessEnvironment(t *testing.T) {
	t.Setenv("TERM", "dumb")
	t.Setenv("CI", "1")
	t.Setenv("NO_COLOR", "1")
	t.Setenv("LANG", "C")
	t.Setenv("COLORFGBG", "0;15")

	mode := DetectOutputMode(OutputSnapshot{
		StdoutTTY: true,
		Width:     100,
		Environ:   []string{"TERM=xterm-256color", "COLORTERM=truecolor", "LANG=en_US.UTF-8"},
	})
	if mode.Plain || !mode.Color || mode.ASCII || !mode.Bar || !mode.Dark {
		t.Fatalf("mode = %+v, want color terminal from the injected snapshot only", mode)
	}
}

func TestOutputModeClipWidth(t *testing.T) {
	tests := []struct {
		width int
		want  int
	}{
		{width: -1, want: 0},
		{width: 0, want: 0},
		{width: 1, want: 1},
		{width: 2, want: 1},
		{width: 60, want: 59},
		{width: 72, want: 71},
		{width: 73, want: 72},
		{width: 100, want: 72},
		{width: 400, want: 72},
	}
	for _, test := range tests {
		mode := OutputMode{Width: test.width}
		if got := mode.ClipWidth(); got != test.want {
			t.Fatalf("ClipWidth() for width %d = %d, want %d", test.width, got, test.want)
		}
	}
}

func TestOutputModeColorFgBgClosedGrammar(t *testing.T) {
	for _, value := range []string{"0;7", "0;15", "15;0", "7;8", "0;default;15", "15;8;0"} {
		for _, depth := range []struct {
			term, colorterm string
			profile         colorprofile.Profile
		}{
			{"xterm", "", colorprofile.ANSI}, {"xterm-256color", "", colorprofile.ANSI256},
			{"xterm-256color", "truecolor", colorprofile.TrueColor},
		} {
			mode := DetectOutputMode(OutputSnapshot{StdoutTTY: true, Width: 80, Environ: []string{
				"TERM=" + depth.term, "COLORTERM=" + depth.colorterm, "COLORFGBG=" + value,
			}})
			last := value[strings.LastIndex(value, ";")+1:]
			if !mode.BackgroundKnown || mode.Dark != (last != "7" && last != "15") || mode.Profile != depth.profile {
				t.Fatalf("value=%q depth=%s mode=%+v", value, depth.profile, mode)
			}
		}
	}
	for _, value := range []string{"", "7", "default;15", "default;default", "0;16", "-1;15", "+0;15", "00;15", "0;07", "0;15 ", " 0;15", "0;\t15", "0;;15", "0;default;default", "0;DEFAULT;15", "0;16;15", "0;0;0;15", ";15", "0;", "garbage;15", "0;15;"} {
		mode := DetectOutputMode(OutputSnapshot{StdoutTTY: true, Width: 80, Environ: []string{"TERM=xterm-256color", "COLORTERM=truecolor", "COLORFGBG=" + value}})
		if mode.BackgroundKnown || !mode.Dark || mode.Profile != colorprofile.TrueColor {
			t.Fatalf("invalid COLORFGBG=%q mode=%+v", value, mode)
		}
	}
}
