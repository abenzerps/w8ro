//go:build heavy

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/lifecycle"
	w8runtime "github.com/abenzerps/w8ro/internal/runtime"
)

type delayedStopProbeService struct {
	*installCommandFakeService
	pending int
}

func (s *delayedStopProbeService) Stop(context.Context) (w8runtime.Result, error) {
	s.pending = 1
	return w8runtime.Result{}, nil
}

func (s *delayedStopProbeService) Status(ctx context.Context) (w8runtime.StatusReport, error) {
	switch s.pending {
	case 1:
		s.pending = 2
	case 2:
		s.pending = 0
		s.report.Lifecycle = w8runtime.StatusInstalledNotLoaded
	}
	return s.installCommandFakeService.Status(ctx)
}

func binaryLoopbackReply(t *testing.T, home string, service *installCommandFakeService, ipv6 bool) loopbackProbeReply {
	t.Helper()
	if service.report.Lifecycle != w8runtime.StatusInstalledLoadedRunning {
		return loopbackProbeReply{err: syscall.ECONNREFUSED}
	}
	raw, err := os.ReadFile(filepath.Join(home, ".local/bin/w8ro"))
	if err != nil {
		t.Fatal(err)
	}
	version, revision := "v1.4.2", "C"
	if bytes.Equal(raw, rollbackCLIBytes('B')) {
		if ipv6 {
			return loopbackProbeReply{err: ipv6ProbeError(syscall.ECONNREFUSED)}
		}
		version, revision = "v1.4.0", "B"
	}
	return loopbackProbeReply{body: fmt.Sprintf(`{"status":"ready","serving":true,"version":%q,"revision":%q}`, version, revision)}
}

func TestUpdateIPv4OnlyPreflightAndReplacement(t *testing.T) {
	c := rollbackCLI(t, "success")
	home := c.updater.Home
	old := rollbackCLIBytes('B')
	target := filepath.Join(home, ".local/bin/w8ro")
	if err := os.WriteFile(target, old, 0700); err != nil {
		t.Fatal(err)
	}
	service := &delayedStopProbeService{installCommandFakeService: c.updater.Engine.Service.(*installCommandFakeService)}
	stoppingIPv4, stoppedIPv6, currentIPv6 := 0, 0, 0
	client := loopbackProbeClient(t, func(ipv6 bool) loopbackProbeReply {
		if !ipv6 && service.pending == 2 {
			stoppingIPv4++
		}
		reply := binaryLoopbackReply(t, home, service.installCommandFakeService, ipv6)
		if ipv6 && service.report.Lifecycle != w8runtime.StatusInstalledLoadedRunning {
			stoppedIPv6++
		}
		if ipv6 && reply.err == nil {
			currentIPv6++
		}
		return reply
	})
	engine := &c.updater.Engine
	engine.Home, engine.Platform = home, c.updater.Platform
	engine.Service, engine.Probe = service, loopbackInstallHealthProbe(client)
	engine.Now = func() time.Time { return time.Date(2026, 11, 13, 0, 0, 0, 0, time.UTC) }
	from, err := engine.Preflight(t.Context())
	if err != nil {
		t.Fatalf("IPv4-only update preflight: %v", err)
	}
	lease, err := lifecycle.Acquire(t.Context(), home)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	installed, valid, err := lease.OpenInstalled(t.Context())
	if err != nil || !valid || installed == nil {
		t.Fatalf("installed fixture = %v / %v", valid, err)
	}
	defer installed.Close()
	from.File, from.SHA256, from.Identity = installed, sha256.Sum256(old), lifecycle.Identity{Version: "v1.4.0", Revision: "B"}
	sourcePath := filepath.Join(home, "SENTINEL_CANDIDATE")
	if err := os.WriteFile(sourcePath, rollbackCLIBytes('C'), 0700); err != nil {
		t.Fatal(err)
	}
	source, err := os.Open(sourcePath)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	stage, err := lease.CreateStage(t.Context(), source)
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Replace(t.Context(), lease, stage, from, lifecycle.Identity{Version: "v1.4.2", Revision: "C"}); err != nil {
		t.Fatalf("IPv4-only update stop/convergence: %v", err)
	}
	if stoppingIPv4 == 0 || stoppedIPv6 == 0 || currentIPv6 < 2 {
		t.Fatalf("missing update transition samples: stopping IPv4 %d, stopped IPv6 %d, current IPv6 %d", stoppingIPv4, stoppedIPv6, currentIPv6)
	}
	raw, err := os.ReadFile(target)
	if err != nil || !bytes.Equal(raw, rollbackCLIBytes('C')) {
		t.Fatalf("update did not publish candidate: %v", err)
	}
}

func TestRollbackIPv4OnlyPreviousVersionConverges(t *testing.T) {
	c := rollbackCLI(t, "success")
	service := c.updater.Engine.Service.(*installCommandFakeService)
	oldIPv4, oldIPv6 := 0, 0
	client := loopbackProbeClient(t, func(ipv6 bool) loopbackProbeReply {
		reply := binaryLoopbackReply(t, c.updater.Home, service, ipv6)
		if ipv6 && reply.err != nil && service.report.Lifecycle == w8runtime.StatusInstalledLoadedRunning {
			oldIPv6++
		}
		if !ipv6 && strings.Contains(reply.body, `"revision":"B"`) {
			oldIPv4++
		}
		return reply
	})
	c.updater.Engine.Probe = loopbackInstallHealthProbe(client)
	var out, stderr bytes.Buffer
	if code := runUpdateCommand([]string{"--rollback"}, &out, &stderr, c); code != 0 {
		t.Fatalf("IPv4-only rollback code = %d, output = %q / %q", code, out.String(), stderr.String())
	}
	if oldIPv4 < 2 || oldIPv6 < 2 || !strings.Contains(out.String(), "Restored v1.4.0") {
		t.Fatalf("rollback did not converge on old IPv4-only service: %d / %d / %q", oldIPv4, oldIPv6, out.String())
	}
	raw, err := os.ReadFile(filepath.Join(c.updater.Home, ".local/bin/w8ro"))
	if err != nil || !bytes.Equal(raw, rollbackCLIBytes('B')) {
		t.Fatalf("rollback did not restore previous binary: %v", err)
	}
}

func TestInstallDualProbeForeignListenerAndUnavailableIPv6(t *testing.T) {
	for _, foreign := range []bool{true, false} {
		t.Run(fmt.Sprintf("foreign=%v", foreign), func(t *testing.T) {
			c := installCommandFixture(t)
			service := c.installer.Service.(*installCommandFakeService)
			client := loopbackProbeClient(t, func(ipv6 bool) loopbackProbeReply {
				if ipv6 {
					if foreign {
						return loopbackProbeReply{body: readyLoopbackHealth}
					}
					return loopbackProbeReply{err: ipv6ProbeError(syscall.EADDRNOTAVAIL)}
				}
				if service.report.Lifecycle != w8runtime.StatusInstalledLoadedRunning {
					return loopbackProbeReply{err: syscall.ECONNREFUSED}
				}
				id := c.installer.Candidate
				return loopbackProbeReply{body: fmt.Sprintf(`{"status":"ready","serving":true,"version":%q,"revision":%q}`, id.Version, id.Revision)}
			})
			c.installer.Probe = loopbackInstallHealthProbe(client)
			var out, stderr bytes.Buffer
			code := runInstallCommand([]string{"--no-launch"}, strings.NewReader(""), &out, &stderr, c)
			if foreign {
				if code != 1 || !strings.Contains(out.String(), "(foreign_gateway)") {
					t.Fatalf("IPv6-only foreign install = %d %q", code, out.String())
				}
				if _, err := os.Lstat(filepath.Join(c.installer.Home, ".local/bin/w8ro")); !os.IsNotExist(err) {
					t.Fatal("foreign listener allowed binary publication", err)
				}
			} else if code != 0 {
				t.Fatalf("IPv6 unavailable install = %d %q / %q", code, out.String(), stderr.String())
			}
		})
	}
}

func TestUninstallDualProbeRequiresBothAddressesStopped(t *testing.T) {
	for _, foreign := range []bool{true, false} {
		t.Run(fmt.Sprintf("foreign=%v", foreign), func(t *testing.T) {
			c := uninstallCommandFixture(t)
			writeStateFixture(t, c.remover.Home, []byte("SENTINEL_STATE"), 0600)
			client := loopbackProbeClient(t, func(ipv6 bool) loopbackProbeReply {
				if ipv6 && foreign {
					return loopbackProbeReply{body: readyLoopbackHealth}
				}
				if ipv6 {
					return loopbackProbeReply{err: ipv6ProbeError(syscall.EAFNOSUPPORT)}
				}
				return loopbackProbeReply{err: syscall.ECONNREFUSED}
			})
			c.remover.Engine.Probe = loopbackInstallHealthProbe(client)
			var out, stderr bytes.Buffer
			code := runUninstallCommand([]string{"--yes", "--purge", "--keep-connections"}, strings.NewReader(""), &out, &stderr, c)
			state := filepath.Join(c.remover.Home, ".w8ro/state.json")
			if foreign {
				body, err := os.ReadFile(state)
				if code != 1 || !strings.Contains(out.String(), "(uninstall_blocked)") || err != nil || string(body) != "SENTINEL_STATE" {
					t.Fatalf("IPv6-only foreign purge = %d %q / %v", code, out.String(), err)
				}
			} else if _, err := os.Lstat(state); code != 0 || !os.IsNotExist(err) {
				t.Fatalf("IPv6 unavailable purge = %d %q / %v", code, out.String(), err)
			}
		})
	}
}
