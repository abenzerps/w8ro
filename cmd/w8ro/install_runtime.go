package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"syscall"
	"time"

	"github.com/abenzerps/w8ro/internal/config"
	"github.com/abenzerps/w8ro/internal/lifecycle"
)

func newInstallHealthProbe() func(context.Context) lifecycle.Health {
	transport := &http.Transport{Proxy: nil, DisableKeepAlives: true}
	client := &http.Client{Timeout: 2 * time.Second, Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return loopbackInstallHealthProbe(client)
}

func loopbackInstallHealthProbe(client *http.Client) func(context.Context) lifecycle.Health {
	ipv4 := installHealthProbe(client, "http://"+config.GatewayAddress()+"/healthz")
	return func(ctx context.Context) lifecycle.Health {
		primary := ipv4(ctx)
		secondary, err := readInstallHealth(ctx, client, "http://"+config.GatewayIPv6Address()+"/healthz")
		if ipv6ProbeUnavailable(err) {
			secondary = lifecycle.Health{Refused: true}
		}
		if primary.Refused && secondary.Refused {
			return lifecycle.Health{Refused: true}
		}
		if primary.Refused && secondary.Valid && secondary.Stopping {
			return secondary
		}
		if !primary.Valid || (!secondary.Refused && !secondary.Valid) {
			return lifecycle.Health{}
		}
		if secondary.Valid {
			if primary.Identity != secondary.Identity {
				return lifecycle.Health{}
			}
			primary.Stopping = primary.Stopping || secondary.Stopping
			if primary.Stopping {
				primary.Ready = false
				primary.Serving = false
				primary.Starting = false
			} else {
				primary.Ready = primary.Ready && secondary.Ready
				primary.Serving = primary.Serving && secondary.Serving
				primary.Starting = primary.Starting || secondary.Starting
			}
		}
		return primary
	}
}

func ipv6ProbeUnavailable(err error) bool {
	var operation *net.OpError
	if !errors.As(err, &operation) || operation.Op != "dial" ||
		(operation.Net != "tcp" && operation.Net != "tcp6") {
		return false
	}
	address, ok := operation.Addr.(*net.TCPAddr)
	if !ok || !address.IP.Equal(net.IPv6loopback) {
		return false
	}
	return errors.Is(err, syscall.EAFNOSUPPORT) ||
		errors.Is(err, syscall.EPROTONOSUPPORT) ||
		errors.Is(err, syscall.EADDRNOTAVAIL) ||
		errors.Is(err, syscall.ENETUNREACH)
}

func installHealthProbe(client *http.Client, address string) func(context.Context) lifecycle.Health {
	return func(ctx context.Context) lifecycle.Health {
		health, _ := readInstallHealth(ctx, client, address)
		return health
	}
}

func readInstallHealth(ctx context.Context, client *http.Client, address string) (lifecycle.Health, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return lifecycle.Health{}, err
	}
	response, err := client.Do(request)
	if err != nil {
		return lifecycle.Health{Refused: errors.Is(err, syscall.ECONNREFUSED)}, err
	}
	defer func() { _ = response.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(response.Body, 8193))
	if err != nil || len(raw) > 8192 {
		return lifecycle.Health{}, err
	}
	var wire struct {
		Status   string `json:"status"`
		Serving  *bool  `json:"serving"`
		Version  string `json:"version"`
		Revision string `json:"revision"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if decoder.Decode(&wire) != nil || wire.Serving == nil {
		return lifecycle.Health{}, nil
	}
	var extra any
	if decoder.Decode(&extra) != io.EOF {
		return lifecycle.Health{}, nil
	}
	switch response.StatusCode {
	case http.StatusOK:
		if wire.Status != "ready" && wire.Status != "starting" && wire.Status != "degraded" {
			return lifecycle.Health{}, nil
		}
		return lifecycle.Health{Valid: true, Ready: wire.Status == "ready", Starting: wire.Status == "starting", Serving: *wire.Serving, Identity: lifecycle.Identity{Version: wire.Version, Revision: wire.Revision}}, nil
	case http.StatusServiceUnavailable:
		if wire.Status != "stopping" || *wire.Serving || wire.Version == "" || wire.Revision == "" {
			return lifecycle.Health{}, nil
		}
		return lifecycle.Health{Valid: true, Stopping: true, Identity: lifecycle.Identity{Version: wire.Version, Revision: wire.Revision}}, nil
	default:
		return lifecycle.Health{}, nil
	}
}
