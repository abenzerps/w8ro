//go:build darwin

package main

import (
	"context"
	"io"
	"os/exec"
	"strings"
)

const defaultTUIClipboardNoFallbackNotice = ""

func defaultTUIClipboardWriter(ctx context.Context, text string) error {
	cmd := exec.CommandContext(ctx, "/usr/bin/pbcopy")
	cmd.Stdin = strings.NewReader(text)
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	return cmd.Run()
}
