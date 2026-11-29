//go:build !darwin && !linux

package main

import (
	"context"
	"errors"
)

const defaultTUIClipboardNoFallbackNotice = ""

var errTUIClipboardUnsupported = errors.New("tui_clipboard_unsupported")

func defaultTUIClipboardWriter(ctx context.Context, text string) error {
	return errTUIClipboardUnsupported
}
