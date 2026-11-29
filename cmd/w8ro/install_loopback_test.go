package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"syscall"
	"testing"

	"github.com/abenzerps/w8ro/internal/config"
	"github.com/abenzerps/w8ro/internal/lifecycle"
	w8runtime "github.com/abenzerps/w8ro/internal/runtime"
)

const readyLoopbackHealth = `{"status":"ready","serving":true,"version":"v1.4.2","revision":"SENTINEL_CURRENT"}`

type loopbackProbeReply struct {
	body   string
	err    error
	status int
}

func loopbackProbeClient(t *testing.T, reply func(bool) loopbackProbeReply) *http.Client {
	t.Helper()
	return &http.Client{Transport: activationRoundTripperFunc(func(request *http.Request) (*http.Response, error) {
		var ipv6 bool
		switch request.URL.Host {
		case config.GatewayAddress():
		case config.GatewayIPv6Address():
			ipv6 = true
		default:
			t.Errorf("unexpected health target %q", request.URL.Host)
			return nil, errors.New("SENTINEL_UNEXPECTED_TARGET")
		}
		if request.Method != http.MethodGet || request.URL.Path != "/healthz" || request.Host != request.URL.Host || request.Header.Get("Authorization") != "" {
			t.Error("health probe changed its canonical request contract")
		}
		result := reply(ipv6)
		if result.err != nil {
			return nil, result.err
		}
		status := result.status
		if status == 0 {
			status = http.StatusOK
		}
		return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(result.body))}, nil
	})}
}

func ipv6ProbeError(cause error) error {
	return fmt.Errorf("probe: %w", &net.OpError{Op: "dial", Net: "tcp", Addr: &net.TCPAddr{IP: net.IPv6loopback, Port: config.GatewayPort}, Err: cause})
}

func TestLoopbackHealthProbeCombinesBothAddresses(t *testing.T) {
	ready := lifecycle.Health{Valid: true, Ready: true, Serving: true, Identity: lifecycle.Identity{Version: "v1.4.2", Revision: "SENTINEL_CURRENT"}}
	type probeCase struct {
		name   string
		first  loopbackProbeReply
		second loopbackProbeReply
		want   lifecycle.Health
	}
	tests := []probeCase{
		{"both ready", loopbackProbeReply{body: readyLoopbackHealth}, loopbackProbeReply{body: readyLoopbackHealth}, ready},
		{"IPv4 previous version", loopbackProbeReply{body: readyLoopbackHealth}, loopbackProbeReply{err: ipv6ProbeError(syscall.ECONNREFUSED)}, ready},
		{"both refused", loopbackProbeReply{err: syscall.ECONNREFUSED}, loopbackProbeReply{err: ipv6ProbeError(syscall.ECONNREFUSED)}, lifecycle.Health{Refused: true}},
		{"IPv6 only foreign", loopbackProbeReply{err: syscall.ECONNREFUSED}, loopbackProbeReply{body: readyLoopbackHealth}, lifecycle.Health{}},
		{"IPv6 only malformed", loopbackProbeReply{err: syscall.ECONNREFUSED}, loopbackProbeReply{body: "{}"}, lifecycle.Health{}},
		{"mismatched identity", loopbackProbeReply{body: readyLoopbackHealth}, loopbackProbeReply{body: strings.ReplaceAll(readyLoopbackHealth, "SENTINEL_CURRENT", "SENTINEL_FOREIGN")}, lifecycle.Health{}},
		{"mismatched version", loopbackProbeReply{body: readyLoopbackHealth}, loopbackProbeReply{body: strings.ReplaceAll(readyLoopbackHealth, "v1.4.2", "v1.4.1")}, lifecycle.Health{}},
		{"malformed secondary", loopbackProbeReply{body: readyLoopbackHealth}, loopbackProbeReply{body: "{}"}, lifecycle.Health{}},
		{"invalid secondary status", loopbackProbeReply{body: readyLoopbackHealth}, loopbackProbeReply{body: readyLoopbackHealth, status: http.StatusServiceUnavailable}, lifecycle.Health{}},
		{"invalid primary", loopbackProbeReply{body: "{}"}, loopbackProbeReply{body: readyLoopbackHealth}, lifecycle.Health{}},
		{"secondary starting", loopbackProbeReply{body: readyLoopbackHealth}, loopbackProbeReply{body: strings.ReplaceAll(strings.ReplaceAll(readyLoopbackHealth, "ready", "starting"), "true", "false")}, lifecycle.Health{Valid: true, Starting: true, Identity: ready.Identity}},
		{"primary starting", loopbackProbeReply{body: strings.ReplaceAll(strings.ReplaceAll(readyLoopbackHealth, "ready", "starting"), "true", "false")}, loopbackProbeReply{body: readyLoopbackHealth}, lifecycle.Health{Valid: true, Starting: true, Identity: ready.Identity}},
		{"secondary degraded", loopbackProbeReply{body: readyLoopbackHealth}, loopbackProbeReply{body: strings.ReplaceAll(readyLoopbackHealth, "ready", "degraded")}, lifecycle.Health{Valid: true, Serving: true, Identity: ready.Identity}},
		{"both 503 stopping", loopbackProbeReply{body: `{"status":"stopping","serving":false,"version":"v1.4.2","revision":"SENTINEL_CURRENT"}`, status: http.StatusServiceUnavailable}, loopbackProbeReply{body: `{"status":"stopping","serving":false,"version":"v1.4.2","revision":"SENTINEL_CURRENT"}`, status: http.StatusServiceUnavailable}, lifecycle.Health{Valid: true, Stopping: true, Identity: ready.Identity}},
		{"503 stopping serving true rejected", loopbackProbeReply{body: `{"status":"stopping","serving":true,"version":"v1.4.2","revision":"SENTINEL_CURRENT"}`, status: http.StatusServiceUnavailable}, loopbackProbeReply{err: ipv6ProbeError(syscall.ECONNREFUSED)}, lifecycle.Health{}},
		{"503 stopping empty version rejected", loopbackProbeReply{body: `{"status":"stopping","serving":false,"version":"","revision":"SENTINEL_CURRENT"}`, status: http.StatusServiceUnavailable}, loopbackProbeReply{err: ipv6ProbeError(syscall.ECONNREFUSED)}, lifecycle.Health{}},
		{"503 stopping empty revision rejected", loopbackProbeReply{body: `{"status":"stopping","serving":false,"version":"v1.4.2","revision":""}`, status: http.StatusServiceUnavailable}, loopbackProbeReply{err: ipv6ProbeError(syscall.ECONNREFUSED)}, lifecycle.Health{}},
		{"IPv4 refused IPv6 503 stopping", loopbackProbeReply{err: syscall.ECONNREFUSED}, loopbackProbeReply{body: `{"status":"stopping","serving":false,"version":"v1.4.2","revision":"SENTINEL_CURRENT"}`, status: http.StatusServiceUnavailable}, lifecycle.Health{Valid: true, Stopping: true, Identity: ready.Identity}},
		{"IPv4 ready IPv6 503 stopping", loopbackProbeReply{body: readyLoopbackHealth}, loopbackProbeReply{body: `{"status":"stopping","serving":false,"version":"v1.4.2","revision":"SENTINEL_CURRENT"}`, status: http.StatusServiceUnavailable}, lifecycle.Health{Valid: true, Stopping: true, Identity: ready.Identity}},
	}
	for _, cause := range []error{syscall.EAFNOSUPPORT, syscall.EPROTONOSUPPORT, syscall.EADDRNOTAVAIL, syscall.ENETUNREACH} {
		tests = append(tests,
			probeCase{"IPv6 unavailable " + cause.Error(), loopbackProbeReply{body: readyLoopbackHealth}, loopbackProbeReply{err: ipv6ProbeError(cause)}, ready},
			probeCase{"stopped without IPv6 " + cause.Error(), loopbackProbeReply{err: syscall.ECONNREFUSED}, loopbackProbeReply{err: ipv6ProbeError(cause)}, lifecycle.Health{Refused: true}},
		)
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var firstCalls, secondCalls int
			client := loopbackProbeClient(t, func(ipv6 bool) loopbackProbeReply {
				if ipv6 {
					secondCalls++
					return test.second
				}
				firstCalls++
				return test.first
			})
			if got := loopbackInstallHealthProbe(client)(t.Context()); got != test.want {
				t.Fatalf("combined health = %+v, want %+v", got, test.want)
			}
			if firstCalls != 1 || secondCalls != 1 {
				t.Fatalf("probe did not visit both targets: %d / %d", firstCalls, secondCalls)
			}
		})
	}
}

func TestIPv6ProbeUnavailableClassificationIsNarrow(t *testing.T) {
	for _, cause := range []error{syscall.EACCES, syscall.EPERM, syscall.EMFILE, syscall.EADDRINUSE, syscall.ETIMEDOUT, syscall.EHOSTUNREACH, context.Canceled, context.DeadlineExceeded} {
		if ipv6ProbeUnavailable(ipv6ProbeError(cause)) {
			t.Fatalf("unexpected IPv6 absence class: %v", cause)
		}
	}
	for _, operation := range []*net.OpError{
		{Op: "read", Net: "tcp", Addr: &net.TCPAddr{IP: net.IPv6loopback}, Err: syscall.ENETUNREACH},
		{Op: "dial", Net: "tcp", Addr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)}, Err: syscall.ENETUNREACH},
		{Op: "dial", Net: "tcp", Addr: &net.TCPAddr{IP: net.ParseIP("2001:db8::1")}, Err: syscall.ENETUNREACH},
		{Op: "dial", Net: "udp", Addr: &net.TCPAddr{IP: net.IPv6loopback}, Err: syscall.ENETUNREACH},
	} {
		if ipv6ProbeUnavailable(operation) {
			t.Fatalf("unrelated operation accepted as IPv6 absence: %v", operation)
		}
	}
	if ipv6ProbeUnavailable(syscall.ENETUNREACH) {
		t.Fatal("unscoped errno accepted as loopback dial absence")
	}
}

func TestLoopbackProbePreflightRejectsForeignOrMismatchedListeners(t *testing.T) {
	for _, running := range []bool{false, true} {
		for _, kind := range []string{"IPv6-only", "mismatch", "IPv6-unavailable"} {
			t.Run(fmt.Sprintf("running=%v/%s", running, kind), func(t *testing.T) {
				service := &installCommandFakeService{report: w8runtime.StatusReport{Lifecycle: w8runtime.StatusNotInstalled}}
				if running {
					service.report.Lifecycle = w8runtime.StatusInstalledLoadedRunning
				}
				client := loopbackProbeClient(t, func(ipv6 bool) loopbackProbeReply {
					if kind == "IPv6-unavailable" {
						if ipv6 {
							return loopbackProbeReply{err: ipv6ProbeError(syscall.EAFNOSUPPORT)}
						}
						if !running {
							return loopbackProbeReply{err: syscall.ECONNREFUSED}
						}
					} else if kind == "IPv6-only" && !ipv6 {
						return loopbackProbeReply{err: syscall.ECONNREFUSED}
					} else if kind == "mismatch" && ipv6 {
						return loopbackProbeReply{body: strings.ReplaceAll(readyLoopbackHealth, "SENTINEL_CURRENT", "SENTINEL_FOREIGN")}
					}
					return loopbackProbeReply{body: readyLoopbackHealth}
				})
				engine := lifecycle.Replacement{Service: service, Probe: loopbackInstallHealthProbe(client)}
				_, err := engine.Preflight(t.Context())
				want := "foreign_gateway"
				if running {
					want = "service_failed"
				}
				if kind == "IPv6-unavailable" {
					want = ""
				}
				if code := lifecycle.ErrorCode(err); code != want {
					t.Fatalf("install/update preflight code = %q, want %q", code, want)
				}
			})
		}
	}
}
