package main

import (
	"io"
	"slices"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/lifecycle"
	"github.com/abenzerps/w8ro/internal/tui"
	"github.com/abenzerps/w8ro/internal/version"
)

// runEntry admits help and version before dispatch, without composing any service.
func runEntry(args []string, euid int, stdout, stderr io.Writer, terminalPair func() bool, snapshot func(io.Writer) tui.OutputSnapshot, dispatch func() int) int {
	if euid != 0 || rootReadOnlyInvocation(args, terminalPair) {
		return dispatch()
	}
	if len(args) != 0 {
		switch args[0] {
		case "install", "update", "uninstall":
			return renderRootLifecycle(args, stdout, snapshot(stdout))
		}
	}
	_, _ = io.WriteString(stderr, "w8ro: Cannot run as root. Run as your own user. (root_refused)\n")
	return 1
}

func rootReadOnlyInvocation(args []string, terminalPair func() bool) bool {
	if len(args) == 0 {
		return !terminalPair()
	}
	if code, handled := app.HandleHelp(args, io.Discard, io.Discard); handled {
		return code == 0
	}
	return len(args) == 1 && (args[0] == "version" || args[0] == "--version") ||
		len(args) == 2 && args[0] == "version" && args[1] == "--json"
}

func renderRootLifecycle(args []string, stdout io.Writer, snapshot tui.OutputSnapshot) int {
	action := args[0]
	text := installErrorText("root_refused")
	options := tui.InlineOptions{}
	switch action {
	case "install":
		options.NoHeader = slices.Contains(args[1:], "--from-bootstrap")
	case "update":
		text = updateErrorText("root_refused")
		if len(args) == 2 && args[1] == "--check" {
			action = "update check"
		} else if len(args) == 2 && args[1] == "--rollback" {
			action = "rollback"
		}
	case "uninstall":
		text = uninstallErrorText("root_refused", &lifecycle.Uninstaller{})
	}
	view := tui.NewInlineView(stdout, tui.DetectOutputMode(snapshot), tui.InlineHeader{Action: action, From: version.Product()}, options)
	view.Begin()
	view.Note(tui.StepFailed, text)
	_ = view.Close()
	return 1
}
