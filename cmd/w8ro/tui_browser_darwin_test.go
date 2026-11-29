//go:build darwin

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestDarwinDefaultTUIBrowserOpenerCancelledContextFailsClosed(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if err := defaultTUIBrowserOpener(ctx, "https://example.invalid/oauth"); err == nil {
		t.Fatal("defaultTUIBrowserOpener succeeded with cancelled context")
	}
}

func TestDarwinStartDefaultTUIBrowserRejectsInvalidURLAndCancelledContext(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	for _, tc := range []struct {
		name   string
		ctx    context.Context
		rawURL string
	}{
		{"cancelled", cancelled, "https://example.invalid/oauth"},
		{"non_https", context.Background(), "http://example.invalid/oauth"},
		{"flag_like", context.Background(), "--help"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wait, err := startDefaultTUIBrowser(tc.ctx, tc.rawURL)
			if !errors.Is(err, errTUIBrowserFailed) || wait != nil {
				t.Fatalf("startDefaultTUIBrowser(%s) = (%v, %v), want (nil, %v)", tc.name, wait != nil, err, errTUIBrowserFailed)
			}
		})
	}
}

func TestDarwinBrowserCommandTimeoutDetachesWithoutKillingProcessGroup(t *testing.T) {
	const fullURL = "https://example.invalid/oauth?state=SENTINEL_DARWIN_DETACH"

	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")
	readyTmp := filepath.Join(dir, "ready.tmp")
	readyFile := filepath.Join(dir, "ready")
	stopFIFO := filepath.Join(dir, "stop.fifo")
	if err := syscall.Mkfifo(stopFIFO, 0o600); err != nil {
		t.Fatal(err)
	}

	scriptPath := filepath.Join(dir, "fake-open")
	script := fmt.Sprintf(`#!/bin/sh
printf '%%s' "$$" > '%s'
: > '%s'
mv '%s' '%s'
read _ < '%s'
`, pidFile, readyTmp, readyTmp, readyFile, stopFIFO)
	if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	stopHandle, err := os.OpenFile(stopFIFO, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = stopHandle.Write([]byte("stop\n"))
		_ = stopHandle.Close()
		rawPID, readErr := os.ReadFile(pidFile)
		if readErr != nil {
			return
		}
		pid, parseErr := strconv.Atoi(strings.TrimSpace(string(rawPID)))
		if parseErr != nil || pid <= 0 {
			return
		}
		deadline := time.Now().Add(500 * time.Millisecond)
		signaled := false
		for time.Now().Before(deadline) {
			var ws syscall.WaitStatus
			wpid, waitErr := syscall.Wait4(pid, &ws, syscall.WNOHANG, nil)
			if errors.Is(waitErr, syscall.EINTR) {
				continue
			}
			if wpid == pid || waitErr != nil {
				return
			}
			if !signaled && time.Until(deadline) < 250*time.Millisecond {
				_ = syscall.Kill(pid, syscall.SIGTERM)
				signaled = true
			}
			time.Sleep(10 * time.Millisecond)
		}
	})

	wait, err := startDarwinBrowserCommand(scriptPath, fullURL)
	if err != nil || wait == nil {
		t.Fatalf("startDarwinBrowserCommand failed: wait=%v err=%v", wait != nil, err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- wait(ctx)
	}()

	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, statErr := os.Stat(readyFile); statErr == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for fake-open marker")
		}
		time.Sleep(10 * time.Millisecond)
	}

	cancelStart := time.Now()
	cancel()
	select {
	case waitErr := <-done:
		if !errors.Is(waitErr, errTUIBrowserFailed) {
			t.Fatalf("wait err = %v, want %v", waitErr, errTUIBrowserFailed)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("darwin browser wait did not detach promptly")
	}
	if elapsed := time.Since(cancelStart); elapsed >= 1500*time.Millisecond {
		t.Fatalf("darwin browser detach took too long: %v", elapsed)
	}

	pidBytes, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
	if err != nil || pid <= 0 {
		t.Fatalf("invalid child pid %q: %v", string(pidBytes), err)
	}
	for {
		var ws syscall.WaitStatus
		wpid, waitErr := syscall.Wait4(pid, &ws, syscall.WNOHANG, nil)
		if errors.Is(waitErr, syscall.EINTR) {
			continue
		}
		if waitErr != nil || wpid != 0 {
			t.Fatalf("detached child process %d did not stay running: wpid=%d err=%v", pid, wpid, waitErr)
		}
		break
	}

	pgid, err := syscall.Getpgid(pid)
	if err != nil || pgid != pid {
		t.Fatalf("Getpgid(%d) = (%d, %v), want (%d, nil) for isolated process group", pid, pgid, err, pid)
	}
	testPGID, err := syscall.Getpgid(0)
	if err != nil {
		t.Fatalf("Getpgid(0): %v", err)
	}
	if testPID := os.Getpid(); pgid == testPID || pgid == testPGID {
		t.Fatalf("child pgid=%d must differ from test pid=%d and pgid=%d", pgid, testPID, testPGID)
	}
}
