package main

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestGatewayCredentialRecoveryAndRotationKeepProjectLoadsBounded(t *testing.T) {
	for _, test := range []struct {
		name                                                                      string
		first401, second401, rotateInitial, rotateRefresh, invalidGrant, capacity bool
		wantStatus, wantTokens, wantLoads, wantExecutions                         int
	}{
		{name: "capacity recovers without header", capacity: true, wantStatus: 200, wantTokens: 1, wantLoads: 1, wantExecutions: 2},
		{name: "401 recovers", first401: true, wantStatus: 200, wantTokens: 2, wantLoads: 1, wantExecutions: 2},
		{name: "second 401 is terminal", first401: true, second401: true, wantStatus: 502, wantTokens: 2, wantLoads: 1, wantExecutions: 2},
		{name: "initial rotation continues", rotateInitial: true, wantStatus: 200, wantTokens: 1, wantLoads: 1, wantExecutions: 1},
		{name: "401 rotation reloads only new generation", first401: true, rotateRefresh: true, wantStatus: 200, wantTokens: 2, wantLoads: 2, wantExecutions: 2},
		{name: "invalid grant allows auth failure", invalidGrant: true, wantStatus: 502, wantTokens: 1},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%v", test.name, stream), func(t *testing.T) {
				home := gatewayHarnessHome(t)
				seedGatewayHarnessStateAndCatalog(t, home, true)
				var tokens, loads, executions atomic.Int64
				input := gateCompositionInput(t, home, nil)
				input.clock = func() time.Time { return gateTestClock()().Add(time.Second) }
				listener := newGatewayHarnessListener()
				input.serverFactory = listener.newServer
				input.roundTripper = benchmarkRewriteFunc(func(request *http.Request) (*http.Response, error) {
					switch {
					case strings.Contains(request.URL.Path, "token"):
						call := tokens.Add(1)
						if test.invalidGrant {
							return gatewayHarnessResponse(400, `{"error":"invalid_grant"}`, "application/json"), nil
						}
						rotation := ""
						if test.rotateInitial && call == 1 || test.rotateRefresh && call == 2 {
							rotation = `,"refresh_token":"SENTINEL_REPLACEMENT_REFRESH"`
						}
						return gatewayHarnessResponse(200, fmt.Sprintf(`{"access_token":"SENTINEL_ACCESS_TOKEN_%d","expires_in":3600,"token_type":"Bearer"%s}`, call, rotation), "application/json"), nil
					case strings.Contains(request.URL.Path, "loadCodeAssist"):
						loads.Add(1)
						return gatewayHarnessResponse(200, `{"cloudaicompanionProject":"sentinel-project"}`, "application/json"), nil
					case strings.Contains(request.URL.Path, "fetchAvailableModels"):
						return gatewayHarnessResponse(200, `{"models":{},"agentModelSorts":[]}`, "application/json"), nil
					case strings.Contains(request.URL.Path, "streamGenerateContent"):
						call := executions.Add(1)
						if test.capacity && call == 1 {
							return gatewayHarnessResponse(429, `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"MODEL_OVERLOADED"},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"0s"}]}}`, "application/json"), nil
						}
						if test.first401 && (call == 1 || test.second401) {
							return gatewayHarnessResponse(401, `{"error":{"code":401,"status":"UNAUTHENTICATED"}}`, "application/json"), nil
						}
						return gatewayHarnessResponse(200, "data: "+`{"response":{"candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}]}}`+"\n\n", "text/event-stream"), nil
					default:
						t.Error("unexpected hermetic upstream route")
						return gatewayHarnessResponse(500, `{}`, "application/json"), nil
					}
				})
				runtime, err := composeGatewayServe(input)
				if err != nil {
					t.Fatal(err)
				}
				defer runtime.dispose()
				if err := runtime.server.Start(); err != nil {
					t.Fatal(err)
				}
				if err := runtime.server.MarkReady(); err != nil {
					t.Fatal(err)
				}
				address := listener.waitAddress(t)
				body := fmt.Sprintf(`{"model":"gemini-harness","messages":[{"role":"user","content":"sentinel"}],"stream":%v}`, stream)
				request, _ := http.NewRequestWithContext(t.Context(), "POST", "http://"+address+"/v1/chat/completions", strings.NewReader(body))
				request.Header.Set("Authorization", "Bearer "+gatewayHarnessKey)
				request.Header.Set("Content-Type", "application/json")
				client := &http.Client{Timeout: 3 * time.Second}
				response, err := client.Do(request)
				if err != nil {
					t.Fatal(err)
				}
				data, err := io.ReadAll(response.Body)
				response.Body.Close()
				if err != nil {
					t.Fatal(err)
				}
				if response.StatusCode != test.wantStatus || int(tokens.Load()) != test.wantTokens || int(loads.Load()) != test.wantLoads || int(executions.Load()) != test.wantExecutions {
					t.Fatalf("status=%d tokens=%d loads=%d executions=%d", response.StatusCode, tokens.Load(), loads.Load(), executions.Load())
				}
				if response.Header.Get("Retry-After") != "" || bytes.Contains(data, []byte("SENTINEL")) {
					t.Fatal("credential recovery leaked metadata")
				}
				if test.wantStatus == 502 && !bytes.Contains(data, []byte("definitive_auth_rejection")) {
					t.Fatal("auth rejection mapping lost")
				}
			})
		}
	}
}
