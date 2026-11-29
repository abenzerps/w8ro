package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/abenzerps/w8ro/internal/config"
	"github.com/abenzerps/w8ro/internal/core/accounts"
)

const (
	activationPath             = "/internal/v1/active-account"
	maxActivationResponseBytes = 4_096
	activationRequestTimeout   = 5 * time.Second
)

type activationHTTPClient struct {
	client  *http.Client
	address string
}

func newActivationHTTPClientWithAddress(roundTripper http.RoundTripper, address string) (*activationHTTPClient, error) {
	if roundTripper == nil {
		transport, ok := http.DefaultTransport.(*http.Transport)
		if !ok || transport == nil {
			return nil, commandError(codeRuntimeUnavailable)
		}
		loopbackTransport := transport.Clone()
		loopbackTransport.Proxy = nil
		roundTripper = loopbackTransport
	}
	if address == "" {
		address = config.GatewayAddress()
	}
	return &activationHTTPClient{
		client: &http.Client{
			Transport: roundTripper,
			Timeout:   activationRequestTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		address: address,
	}, nil
}

func newProductionActivationHTTPClient() (*activationHTTPClient, error) {
	return newActivationHTTPClientWithAddress(nil, config.GatewayAddress())
}

func (client *activationHTTPClient) Activate(
	ctx context.Context,
	accountID accounts.AccountID,
	managementKey []byte,
) error {
	if client == nil || client.client == nil || ctx == nil || accountID.Validate() != nil ||
		len(managementKey) < 43 || len(managementKey) > 86 {
		return commandError(codeRuntimeUnavailable)
	}
	body, err := json.Marshal(struct {
		AccountID string `json:"account_id"`
	}{AccountID: accountID.String()})
	if err != nil || len(body) == 0 || len(body) > 4_096 {
		clear(body)
		return commandError(codeRuntimeUnavailable)
	}
	defer clear(body)
	address := client.address
	if address == "" {
		address = config.GatewayAddress()
	}
	request, err := newOwnedBodyRequest(
		ctx,
		http.MethodPut,
		"http://"+address+activationPath,
		body,
	)
	if err != nil {
		return commandError(codeRuntimeUnavailable)
	}
	authorization := make([]byte, 0, len(managementKey)+len("Bearer "))
	authorization = append(authorization, "Bearer "...)
	authorization = append(authorization, managementKey...)
	defer clear(authorization)
	request.Header.Set("Authorization", string(authorization))
	request.Header.Set("Content-Type", "application/json")
	response, err := client.client.Do(request)
	if err != nil || response == nil || response.Body == nil {
		if response != nil && response.Body != nil {
			_ = response.Body.Close()
		}
		return commandError(codeRuntimeUnavailable)
	}
	defer func() { _ = response.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(response.Body, maxActivationResponseBytes+1))
	defer clear(raw)
	if err != nil || len(raw) > maxActivationResponseBytes ||
		response.StatusCode != http.StatusOK ||
		!bytes.Equal(bytes.TrimSpace(raw), []byte(`{"status":"ok"}`)) {
		return commandError(codeRuntimeUnavailable)
	}
	return nil
}

type requestOwnedBody struct {
	mu     sync.Mutex
	value  []byte
	offset int
	closed bool
}

func newOwnedBodyRequest(
	ctx context.Context,
	method string,
	endpoint string,
	source []byte,
) (*http.Request, error) {
	body := &requestOwnedBody{value: append([]byte(nil), source...)}
	request, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		_ = body.Close()
		return nil, err
	}
	request.ContentLength = int64(len(source))
	return request, nil
}

func (body *requestOwnedBody) Read(target []byte) (int, error) {
	if body == nil {
		return 0, io.ErrClosedPipe
	}
	body.mu.Lock()
	defer body.mu.Unlock()
	if body.closed {
		return 0, io.ErrClosedPipe
	}
	if body.offset >= len(body.value) {
		return 0, io.EOF
	}
	read := copy(target, body.value[body.offset:])
	body.offset += read
	return read, nil
}

func (body *requestOwnedBody) Close() error {
	if body == nil {
		return nil
	}
	body.mu.Lock()
	defer body.mu.Unlock()
	if body.closed {
		return nil
	}
	clear(body.value)
	body.value = nil
	body.offset = 0
	body.closed = true
	return nil
}
