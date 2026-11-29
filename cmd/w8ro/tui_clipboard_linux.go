//go:build linux

package main

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/abenzerps/w8ro/internal/tui"
)

const (
	linuxClipboardCommandPath           = "/usr/bin/wl-copy"
	defaultTUIClipboardNoFallbackNotice = "Could not copy. Install wl-clipboard to copy: sudo apt install wl-clipboard"
	linuxClipboardWaitDelay             = 200 * time.Millisecond
)

var (
	errTUIClipboardUnsupported = errors.New("tui_clipboard_unsupported")
	errTUIClipboardFailed      = errors.New("tui_clipboard_failed")
)

type linuxClipboardConfig struct {
	getenv func(string) string
	stat   func(string) (fs.FileInfo, error)
	run    func(ctx context.Context, path string, text string) error
}

func defaultTUIClipboardWriter(ctx context.Context, text string) error {
	return linuxClipboardConfig{
		getenv: os.Getenv,
		stat:   os.Stat,
		run:    runLinuxClipboardCommand,
	}.write(ctx, text)
}

func (cfg linuxClipboardConfig) write(ctx context.Context, text string) error {
	if ctx == nil || ctx.Err() != nil {
		return errTUIClipboardFailed
	}
	if cfg.getenv == nil || strings.TrimSpace(cfg.getenv("WAYLAND_DISPLAY")) == "" {
		return errTUIClipboardUnsupported
	}
	if cfg.stat == nil || cfg.run == nil {
		return errTUIClipboardFailed
	}
	info, err := cfg.stat(linuxClipboardCommandPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return tui.ErrClipboardNoFallback
		}
		return errTUIClipboardFailed
	}
	if info == nil || info.IsDir() {
		return errTUIClipboardFailed
	}
	if err := cfg.run(ctx, linuxClipboardCommandPath, text); err != nil {
		return errTUIClipboardFailed
	}
	return nil
}

func runLinuxClipboardCommand(ctx context.Context, path string, text string) error {
	cmd := exec.CommandContext(ctx, path)
	cmd.Stdin = strings.NewReader(text)
	// Leave Stdout and Stderr nil so os/exec binds /dev/null directly without
	// pipes that wl-copy's forked Wayland server would keep open during Wait.
	cmd.Stdout = nil
	cmd.Stderr = nil
	cmd.WaitDelay = linuxClipboardWaitDelay
	return cmd.Run()
}
