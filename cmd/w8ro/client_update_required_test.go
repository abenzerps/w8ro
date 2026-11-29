package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/config"
	"github.com/abenzerps/w8ro/internal/tui"
)

func TestOAuthAccountServicePreservesClientUpdateErrorAndState(t *testing.T) {
	t.Parallel()
	home := gatewayHarnessHome(t)
	account := seedGatewayHarnessStateAndCatalog(t, home, true)
	before := readProfileFixtureState(t, home)
	profiles := accountCLITestProfiles(t)
	defer profiles.Dispose()
	calls := 0
	transport := benchmarkRewriteFunc(func(request *http.Request) (*http.Response, error) {
		calls++
		if !strings.Contains(request.URL.Path, "token") {
			t.Fatal("failed authorization reached another endpoint")
		}
		return gatewayHarnessResponse(401, `{"error":"disabled_client","error_description":"SENTINEL_PRIVATE_DESCRIPTION"}`, "application/json"), nil
	})
	service, cleanup, err := composeOAuthAccountService(t.Context(), home, profiles, transport,
		bytes.NewReader(bytes.Repeat([]byte{7}, 192)), &compositionInteraction{input: []byte("SENTINEL_CODE")})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	request, _ := app.NewAddAccountRequest(account.Kind)
	for _, reauth := range []bool{false, true} {
		var result app.AccountLifecycleOutcome
		if reauth {
			result, err = service.Reauthenticate(t.Context(), account.ID)
		} else {
			result, err = service.Add(t.Context(), account.ProviderID, request)
		}
		if err == nil || normalizeAccountCommandError(err) != codeClientUpdateRequired || len(result.Outcomes()) != 0 {
			t.Fatal("OAuth flow lost safe client-update classification", err)
		}
		if !bytes.Equal(before, readProfileFixtureState(t, home)) {
			t.Fatal("failed authorization mutated state")
		}
	}
	if calls != 2 {
		t.Fatalf("unexpected authorization retries: %d", calls)
	}
}

func TestAccountCommandClientUpdateRequired(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{
		{"add", "google-gemini", "--kind", "personal"}, {"reauth", "account-123"},
	} {
		service := &accountCLIFakeService{err: fmt.Errorf("SENTINEL_PRIVATE_DETAIL: %w", mustLifecycleError(t, app.ProviderLifecycleClientUpdateRequired))}
		composer := &accountCLIFakeComposer{service: service}
		var stdout, stderr bytes.Buffer
		exit := runAccountCommand(args, strings.NewReader(""), &stdout, &stderr, composer)
		if exit != 1 || stdout.Len() != 0 || stderr.String() != "w8ro: client_update_required: This build can no longer authorize accounts. Update w8ro.\n" || composer.cleanups != 1 {
			t.Fatalf("update guidance/cleanup mismatch: exit=%d stdout=%q stderr=%q", exit, stdout.String(), stderr.String())
		}
	}
}

func TestTUIAccountSetupClientUpdateRequired(t *testing.T) {
	t.Parallel()
	for _, reauth := range []bool{false, true} {
		cleanups := 0
		adapter := tuiAccountSetupAdapter{
			available: true,
			compose: func(context.Context, app.SetupInteraction) (accountCommandService, accountServiceCleanup, error) {
				return &accountCLIFakeService{err: mustLifecycleError(t, app.ProviderLifecycleClientUpdateRequired)}, func() { cleanups++ }, nil
			},
		}
		request := tui.AccountSetupRequest{ProviderID: "google-gemini", Kind: "personal"}
		if reauth {
			request.AccountID = "account-123"
		}
		session := adapter.StartAccountSetup(request)
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		event := session.NextAccountSetupEvent(ctx)
		outcome := session.JoinAccountSetup(ctx)
		cancel()
		if event.Kind != tui.AccountSetupFinished || event.Outcome != tui.AccountSetupClientUpdateRequired || len(event.Facts) != 0 || outcome != event.Outcome || cleanups != 1 {
			t.Fatalf("TUI update classification/cleanup mismatch: %v/%v/%d", event, outcome, cleanups)
		}
	}
}

func TestGatewayClientUpdateRequiredPreservesStateAndDoesNotRetry(t *testing.T) {
	t.Parallel()
	const want = "{\"error\":{\"message\":\"This build can no longer authorize accounts. Update w8ro.\",\"type\":\"invalid_request_error\",\"code\":\"client_update_required\"}}\n"
	for _, code := range []string{"invalid_client", "unauthorized_client", "deleted_client", "disabled_client"} {
		for _, status := range []int{400, 401} {
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%d/stream=%v", code, status, stream), func(t *testing.T) {
					// Restore the old-label fixture to make both catalog owners ready candidates.
					home, _, _, repository := olderProfileFixture(t)
					raw := readProfileFixtureState(t, home)
					raw = bytes.ReplaceAll(raw, []byte(oldProfileLabel), []byte(gatewayHarnessProfile))
					if err := os.WriteFile(filepath.Join(home, config.StateDirName, config.StateFileName), raw, 0600); err != nil {
						t.Fatal(err)
					}
					loaded, err := repository.Load(t.Context())
					if err != nil || len(loaded.Accounts) != 2 {
						t.Fatal("two-account fixture unavailable", err)
					}
					loaded.Dispose()
					before := readProfileFixtureState(t, home)
					var tokens, otherNetwork atomic.Int64
					input := gateCompositionInput(t, home, nil)
					input.clock = func() time.Time { return gateTestClock()().Add(time.Second) }
					listener := newGatewayHarnessListener()
					input.serverFactory = listener.newServer
					input.roundTripper = benchmarkRewriteFunc(func(request *http.Request) (*http.Response, error) {
						if strings.Contains(request.URL.Path, "token") {
							tokens.Add(1)
							return gatewayHarnessResponse(status, `{"error":"`+code+`","error_description":"SENTINEL_PRIVATE_DESCRIPTION"}`, "application/json"), nil
						}
						otherNetwork.Add(1)
						return gatewayHarnessResponse(500, `{}`, "application/json"), nil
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
					address := "http://" + listener.waitAddress(t)
					client := &http.Client{Timeout: 3 * time.Second}
					for attempt := int64(1); attempt <= 2; attempt++ {
						response := accountErrorRequest(t, client, address, fmt.Sprintf(`{"model":"gemini-harness","messages":[{"role":"user","content":"sentinel"}],"stream":%v}`, stream))
						data, err := io.ReadAll(response.Body)
						_ = response.Body.Close()
						if err != nil {
							t.Fatal(err)
						}
						if response.StatusCode != 400 || string(data) != want || response.Header.Get("Retry-After") != "" || response.Header.Get("Content-Type") != "application/json" {
							t.Fatalf("gateway mapping mismatch: status=%d body=%q", response.StatusCode, data)
						}
						if tokens.Load() != attempt || otherNetwork.Load() != 0 {
							t.Fatalf("unexpected retry/failover or error memory: tokens=%d other=%d attempt=%d", tokens.Load(), otherNetwork.Load(), attempt)
						}
						if !bytes.Equal(before, readProfileFixtureState(t, home)) {
							t.Fatal("client rejection mutated state bytes")
						}
					}
				})
			}
		}
	}
}
