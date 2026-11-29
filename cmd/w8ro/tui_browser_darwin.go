//go:build darwin

package main

import (
	"context"
	"errors"
	"os/exec"
	"syscall"
	"time"
)

const (
	darwinBrowserCommandPath  = "/usr/bin/open"
	darwinBrowserPollInterval = 10 * time.Millisecond
)

func defaultTUIBrowserOpener(ctx context.Context, rawURL string) error {
	wait, err := startDefaultTUIBrowser(ctx, rawURL)
	if err != nil {
		return err
	}
	if wait == nil {
		return nil
	}
	return wait(ctx)
}

func startDefaultTUIBrowser(ctx context.Context, rawURL string) (tuiBrowserLaunch, error) {
	if ctx == nil || ctx.Err() != nil || !isHTTPSURL(rawURL) {
		return nil, errTUIBrowserFailed
	}
	return startDarwinBrowserCommand(darwinBrowserCommandPath, rawURL)
}

func startDarwinBrowserCommand(path string, rawURL string) (tuiBrowserLaunch, error) {
	cmd := exec.Command(path, rawURL)
	// Isolate the launched process group and bind standard streams to /dev/null
	// so browser output cannot corrupt the TUI and timeout detaches cleanly.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	if err := cmd.Start(); err != nil {
		return nil, errTUIBrowserFailed
	}
	return func(ctx context.Context) error {
		return waitDarwinBrowserProcess(ctx, cmd)
	}, nil
}

func waitDarwinBrowserProcess(ctx context.Context, cmd *exec.Cmd) error {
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
	ticker := time.NewTicker(darwinBrowserPollInterval)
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
