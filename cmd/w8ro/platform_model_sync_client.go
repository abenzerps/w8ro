package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/config"
)

const platformModelSyncPath = "/internal/v1/platform-model-sync/"

type platformModelSyncHTTPClient struct {
	client  *http.Client
	address string
}

func newPlatformModelSyncHTTPClient(transport http.RoundTripper, address string) *platformModelSyncHTTPClient {
	if transport == nil {
		transport = &http.Transport{Proxy: nil, DisableKeepAlives: true}
	}
	if address == "" {
		address = config.GatewayAddress()
	}
	return &platformModelSyncHTTPClient{
		address: address,
		client: &http.Client{Transport: transport, Timeout: 2 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}
}

func unavailablePlatformModelSyncStatus() app.PlatformModelSyncStatus {
	return app.PlatformModelSyncStatus{Result: "unavailable", Code: app.PlatformModelSyncStatusUnavailable}
}

func readPlatformModelSyncStatus(ctx context.Context, repository app.StateRepository, client *platformModelSyncHTTPClient, id string, allowlist app.PlatformSyncCodeAllowlist) app.PlatformModelSyncStatus {
	status := unavailablePlatformModelSyncStatus()
	if ctx == nil || repository == nil || client == nil {
		return status
	}
	bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	snapshot, err := repository.Load(bounded)
	defer snapshot.Dispose()
	if err != nil || snapshot.Validate() != nil || snapshot.SchemaVersion != 2 || snapshot.ManagementCredential == nil {
		return status
	}
	err = snapshot.ManagementCredential.UseBytes(func(raw []byte) error {
		key := make([]byte, base64.RawURLEncoding.EncodedLen(len(raw)))
		base64.RawURLEncoding.Encode(key, raw)
		defer clear(key)
		status = client.read(bounded, id, allowlist, key)
		return nil
	})
	if err != nil {
		return unavailablePlatformModelSyncStatus()
	}
	return status
}

func (client *platformModelSyncHTTPClient) read(ctx context.Context, id string, allowlist app.PlatformSyncCodeAllowlist, key []byte) app.PlatformModelSyncStatus {
	unavailable := unavailablePlatformModelSyncStatus()
	if client == nil || client.client == nil || ctx == nil || ctx.Err() != nil || len(key) < 43 || len(key) > 86 {
		return unavailable
	}
	if _, err := app.ParsePlatformID(id); err != nil {
		return unavailable
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+client.address+platformModelSyncPath+id, nil)
	if err != nil {
		return unavailable
	}
	authorization := append([]byte("Bearer "), key...)
	defer clear(authorization)
	request.Header.Set("Authorization", string(authorization))
	defer request.Header.Del("Authorization")
	response, err := client.client.Do(request)
	if err != nil || response == nil || response.Body == nil {
		if response != nil && response.Body != nil {
			_ = response.Body.Close()
		}
		return unavailable
	}
	defer func() { _ = response.Body.Close() }()
	mediaType, _, typeErr := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if response.StatusCode != http.StatusOK || typeErr != nil || mediaType != "application/json" {
		return unavailable
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, 4097))
	defer clear(raw)
	if err != nil || len(raw) > 4096 {
		return unavailable
	}
	return decodePlatformModelSyncStatus(id, allowlist, raw)
}

func decodePlatformModelSyncStatus(platformID string, allowlist app.PlatformSyncCodeAllowlist, raw []byte) app.PlatformModelSyncStatus {
	unavailable := unavailablePlatformModelSyncStatus()
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return unavailable
	}
	status := app.PlatformModelSyncStatus{}
	seen := make(map[string]bool)
	for decoder.More() {
		token, err := decoder.Token()
		name, ok := token.(string)
		if err != nil || !ok || seen[name] {
			return unavailable
		}
		seen[name] = true
		var value *string
		if err := decoder.Decode(&value); err != nil || value == nil || *value == "" {
			return unavailable
		}
		switch name {
		case "result":
			status.Result = *value
		case "models":
			status.Models = app.PlatformModelListStatus(*value)
		case "code":
			status.Code = app.PlatformErrorCode(*value)
		case "completed_at":
			status.CompletedAt = *value
		default:
			return unavailable
		}
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim('}') {
		return unavailable
	}
	if _, err := decoder.Token(); err != io.EOF {
		return unavailable
	}
	if status.ValidateForPlatform(platformID, allowlist) != nil || status.Result == "unavailable" {
		return unavailable
	}
	return status
}
