//go:build linux

package main

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

const (
	linuxBrowserCommandPath  = "/usr/bin/xdg-open"
	linuxBrowserPollInterval = 10 * time.Millisecond
)

var errTUIBrowserUnsupported = errors.New("tui_browser_unsupported")

type linuxBrowserConfig struct {
	getenv func(string) string
	stat   func(string) (fs.FileInfo, error)
	run    func(ctx context.Context, path string, rawURL string) error
	start  func(path string, rawURL string) (tuiBrowserLaunch, error)
}

func defaultTUIBrowserOpener(ctx context.Context, rawURL string) error {
	return linuxBrowserConfig{
		getenv: os.Getenv,
		stat:   os.Stat,
		run:    runLinuxBrowserCommand,
	}.open(ctx, rawURL)
}

func startDefaultTUIBrowser(ctx context.Context, rawURL string) (tuiBrowserLaunch, error) {
	return linuxBrowserConfig{
		getenv: os.Getenv,
		stat:   os.Stat,
		start:  startLinuxBrowserCommand,
	}.startBrowser(ctx, rawURL)
}

func (cfg linuxBrowserConfig) checkPreconditions(ctx context.Context, rawURL string) error {
	if ctx == nil || ctx.Err() != nil {
		return errTUIBrowserFailed
	}
	if !isHTTPSURL(rawURL) || cfg.getenv == nil {
		return errTUIBrowserUnsupported
	}
	hasDisplay := strings.TrimSpace(cfg.getenv("WAYLAND_DISPLAY")) != "" ||
		strings.TrimSpace(cfg.getenv("DISPLAY")) != ""
	if !hasDisplay {
		return errTUIBrowserUnsupported
	}
	if cfg.stat == nil {
		return errTUIBrowserFailed
	}
	info, err := cfg.stat(linuxBrowserCommandPath)
	if err != nil || info == nil || info.IsDir() {
		return errTUIBrowserFailed
	}
	return nil
}

func (cfg linuxBrowserConfig) open(ctx context.Context, rawURL string) error {
	if err := cfg.checkPreconditions(ctx, rawURL); err != nil {
		return err
	}
	if cfg.run == nil {
		return errTUIBrowserFailed
	}
	if err := cfg.run(ctx, linuxBrowserCommandPath, rawURL); err != nil {
		return errTUIBrowserFailed
	}
	return nil
}

func (cfg linuxBrowserConfig) startBrowser(
	ctx context.Context,
	rawURL string,
) (tuiBrowserLaunch, error) {
	if err := cfg.checkPreconditions(ctx, rawURL); err != nil {
		return nil, err
	}
	if cfg.start == nil {
		return nil, errTUIBrowserFailed
	}
	wait, err := cfg.start(linuxBrowserCommandPath, rawURL)
	if err != nil {
		return nil, errTUIBrowserFailed
	}
	return wait, nil
}

func startLinuxBrowserCommand(path string, rawURL string) (tuiBrowserLaunch, error) {
	cmd := exec.Command(path, rawURL)
	// Detach into its own process group and bind standard streams to /dev/null
	// without pipes so the browser cannot corrupt the TUI or die on timeout/SIGINT.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	if err := cmd.Start(); err != nil {
		return nil, errTUIBrowserFailed
	}
	return func(ctx context.Context) error {
		return waitLinuxBrowserProcess(ctx, cmd)
	}, nil
}

func runLinuxBrowserCommand(ctx context.Context, path string, rawURL string) error {
	if ctx == nil || ctx.Err() != nil {
		return errTUIBrowserFailed
	}
	wait, err := startLinuxBrowserCommand(path, rawURL)
	if err != nil {
		return err
	}
	return wait(ctx)
}

func waitLinuxBrowserProcess(ctx context.Context, cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return errTUIBrowserFailed
	}
	defer func() {
		_ = cmd.Process.Release()
	}()
	pid := cmd.Process.Pid
	if pid <= 0 || ctx == nil || ctx.Err() != nil {
		return errTUIBrowserFailed
	}
	ticker := time.NewTicker(linuxBrowserPollInterval)
	defer ticker.Stop()
	for {
		for {
			var ws syscall.WaitStatus
			wpid, err := syscall.Wait4(pid, &ws, syscall.WNOHANG, nil)
			if errors.Is(err, syscall.EINTR) {
				continue
			}
			if err != nil {
				return errTUIBrowserFailed
			}
			if wpid == pid {
				if ws.Exited() && ws.ExitStatus() == 0 {
					return nil
				}
				return errTUIBrowserFailed
			}
			break
		}
		select {
		case <-ctx.Done():
			return errTUIBrowserFailed
		case <-ticker.C:
		}
	}
}
