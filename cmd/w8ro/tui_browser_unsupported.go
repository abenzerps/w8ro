//go:build !darwin && !linux

package main

import (
	"context"
	"errors"
)

var errTUIBrowserUnsupported = errors.New("tui_browser_unsupported")

func defaultTUIBrowserOpener(ctx context.Context, rawURL string) error {
	return errTUIBrowserUnsupported
}

func startDefaultTUIBrowser(context.Context, string) (tuiBrowserLaunch, error) {
	return nil, errTUIBrowserUnsupported
}
