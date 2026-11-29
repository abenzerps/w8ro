//go:build linux

package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	w8runtime "github.com/abenzerps/w8ro/internal/runtime"
)

const (
	linuxServiceHarnessStateSentinel  = "SENTINEL_LINUX_SERVICE_STATE_BYTES"
	linuxServiceHarnessConfigSentinel = "SENTINEL_LINUX_SERVICE_CONFIG_BYTES"
)

func TestServiceCompositionHarnessEndToEndLinux(t *testing.T) {
	home := linuxServiceHarnessHome(t)
	t.Setenv("HOME", home)
	binaryPath := filepath.Join(home, ".local", "bin", "w8ro")
	if err := os.MkdirAll(filepath.Dir(binaryPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binaryPath, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	protected := map[string][]byte{
		filepath.Join(home, ".w8ro", "state.json"):    []byte(linuxServiceHarnessStateSentinel),
		filepath.Join(home, ".hermes", "config.yaml"): []byte(linuxServiceHarnessConfigSentinel),
	}
	before := make(map[string][]byte, len(protected))
	for path, value := range protected {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, value, 0o600); err != nil {
			t.Fatal(err)
		}
		before[path] = append([]byte(nil), value...)
	}

	command := &linuxServiceHarnessCommand{
		unitPath:  filepath.Join(home, ".config", "systemd", "user", w8runtime.UnitName),
		wantsPath: filepath.Join(home, ".config", "systemd", "user", "default.target.wants", w8runtime.UnitName),
	}
	composer := productionServiceComposer{command: command}
	expectations := []struct {
		action string
		stdout string
	}{
		{"install", "service install installed\n"},
		{"start", "service start already_running\n"},
		{"restart", "service restart restarted\n"},
		{"stop", "service stop stopped\n"},
		{"start", "service start started\n"},
		{"status", "service status installed_loaded_running enablement=enabled\n"},
		{"uninstall", "service uninstall uninstalled\n"},
	}
	var evidence bytes.Buffer
	for _, expectation := range expectations {
		var stdout, stderr bytes.Buffer
		code := runServiceCommand(
			[]string{expectation.action},
			&stdout,
			&stderr,
			composer,
		)
		evidence.Write(stdout.Bytes())
		evidence.Write(stderr.Bytes())
		if code != 0 || stderr.Len() != 0 || stdout.String() != expectation.stdout {
			t.Fatalf(
				"%s = %d/%q/%q; want %q",
				expectation.action,
				code,
				stdout.String(),
				stderr.String(),
				expectation.stdout,
			)
		}
	}
	if _, err := os.Lstat(command.unitPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unit remains after uninstall: %v", err)
	}
	if _, err := os.Lstat(command.wantsPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("wants link remains after uninstall: %v", err)
	}
	for path, value := range before {
		after, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(after, value) {
			t.Fatalf("protected fixture mutated: %q", filepath.Base(path))
		}
	}
	for _, forbidden := range []string{
		linuxServiceHarnessStateSentinel,
		linuxServiceHarnessConfigSentinel,
		".w8ro",
		"api_key",
		"credential",
	} {
		if bytes.Contains(evidence.Bytes(), []byte(forbidden)) {
			t.Fatalf("service harness output leaked forbidden class %q", forbidden)
		}
	}
}

type linuxServiceHarnessCommand struct {
	mu sync.Mutex

	loaded    bool
	enabled   bool
	active    string
	sub       string
	unitPath  string
	wantsPath string
	calls     [][]string
}

func (command *linuxServiceHarnessCommand) Run(
	ctx context.Context,
	arguments []string,
) (w8runtime.CommandResult, error) {
	command.mu.Lock()
	defer command.mu.Unlock()
	if ctx == nil || ctx.Err() != nil || len(arguments) < 2 ||
		arguments[0] != "--user" {
		return w8runtime.CommandResult{}, errors.New("invalid arguments")
	}
	command.calls = append(command.calls, append([]string(nil), arguments...))
	switch arguments[1] {
	case "show":
		var properties []string
		for _, argument := range arguments {
			if strings.HasPrefix(argument, "--property=") {
				properties = strings.Split(
					strings.TrimPrefix(argument, "--property="),
					",",
				)
			}
		}
		var buffer bytes.Buffer
		for _, property := range properties {
			var value string
			switch property {
			case "LoadState":
				if command.loaded {
					value = "loaded"
				} else {
					value = "not-found"
				}
			case "ActiveState":
				if command.loaded {
					value = command.active
				} else {
					value = "inactive"
				}
			case "SubState":
				if command.loaded {
					value = command.sub
				} else {
					value = "dead"
				}
			case "UnitFileState":
				if command.loaded && command.enabled {
					value = "enabled"
				} else if command.loaded {
					value = "disabled"
				}
			case "NeedDaemonReload":
				value = "no"
			case "FragmentPath":
				if command.loaded {
					value = command.unitPath
				}
			case "DropInPaths":
			case "Result":
				if command.loaded && command.active == "active" {
					value = "success"
				}
			case "ExecMainCode", "ExecMainStatus", "NRestarts":
				value = "0"
			case "MainPID":
				if command.loaded && command.active == "active" {
					value = "4242"
				} else {
					value = "0"
				}
			}
			buffer.WriteString(property)
			buffer.WriteString("=")
			buffer.WriteString(value)
			buffer.WriteString("\n")
		}
		return w8runtime.CommandResult{Output: buffer.Bytes()}, nil
	case "daemon-reload":
		command.loaded = command.filePresent(command.unitPath)
		command.enabled = command.filePresent(command.wantsPath)
		if !command.loaded {
			command.active = ""
			command.sub = ""
		} else if command.active == "" {
			command.active = "inactive"
			command.sub = "dead"
		}
		return w8runtime.CommandResult{}, nil
	case "enable":
		if err := os.MkdirAll(filepath.Dir(command.wantsPath), 0o700); err != nil {
			return w8runtime.CommandResult{ExitCode: 1}, nil
		}
		if _, err := os.Lstat(command.wantsPath); errors.Is(err, os.ErrNotExist) {
			if err := os.Symlink("../"+w8runtime.UnitName, command.wantsPath); err != nil {
				return w8runtime.CommandResult{ExitCode: 1}, nil
			}
		}
		command.loaded = command.filePresent(command.unitPath)
		command.enabled = true
		return w8runtime.CommandResult{}, nil
	case "disable":
		if err := os.Remove(command.wantsPath); err != nil &&
			!errors.Is(err, os.ErrNotExist) {
			return w8runtime.CommandResult{ExitCode: 1}, nil
		}
		command.loaded = command.filePresent(command.unitPath)
		command.enabled = false
		return w8runtime.CommandResult{}, nil
	case "start", "restart":
		command.active = "active"
		command.sub = "running"
		return w8runtime.CommandResult{}, nil
	case "stop":
		command.active = "inactive"
		command.sub = "dead"
		return w8runtime.CommandResult{}, nil
	case "reset-failed":
		return w8runtime.CommandResult{}, nil
	default:
		return w8runtime.CommandResult{ExitCode: 64}, nil
	}
}

func (command *linuxServiceHarnessCommand) filePresent(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func linuxServiceHarnessHome(t *testing.T) string {
	t.Helper()
	parent, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	home, err := os.MkdirTemp(parent, ".linux-service-harness-")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(home, 0o700); err != nil {
		_ = os.RemoveAll(home)
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(home); err != nil {
			t.Error(err)
		}
	})
	return home
}
