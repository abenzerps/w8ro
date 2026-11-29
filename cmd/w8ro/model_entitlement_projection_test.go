package main

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/config"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/platforms"
)

func TestDisabledDiscoveryFlowsThroughSharedViewsAndEntitledOwners(t *testing.T) {
	home, _, _, state := olderProfileFixture(t)
	raw := bytes.ReplaceAll(readProfileFixtureState(t, home), []byte(oldProfileLabel), []byte(gatewayHarnessProfile))
	if err := os.WriteFile(filepath.Join(home, config.StateDirName, config.StateFileName), raw, 0600); err != nil {
		t.Fatal(err)
	}
	profiles := accountCLITestProfiles(t)
	defer profiles.Dispose()
	scenarioT := t
	var staticFiles *entitlementStaticLists
	for _, mode := range []string{"one-entitled", "none-entitled", "all-empty", "reopened"} {
		t.Run(mode, func(t *testing.T) {
			fetches := 0
			transport := benchmarkRewriteFunc(func(request *http.Request) (*http.Response, error) {
				switch {
				case strings.Contains(request.URL.Path, "token"):
					return gatewayHarnessResponse(200, `{"access_token":"SENTINEL_ENTITLEMENT_ACCESS","token_type":"Bearer","expires_in":3600}`, "application/json"), nil
				case strings.Contains(request.URL.Path, "loadCodeAssist"):
					return gatewayHarnessResponse(200, `{"cloudaicompanionProject":"sentinel-project"}`, "application/json"), nil
				case strings.Contains(request.URL.Path, "fetchAvailableModels"):
					fetches++
					disabled := mode != "reopened" && (mode != "one-entitled" || fetches == 1)
					body := fmt.Sprintf(`{"models":{"gemini-4-carbon-disabled":{"displayName":"Gemini 4 Carbon","apiProvider":"API_PROVIDER_GOOGLE_GEMINI","disabled":%v},"gemini-4-hydrogen-low":{"disabled":%v}},"agentModelSorts":[{"groups":[{"modelIds":["gemini-4-carbon-disabled","gemini-4-hydrogen-low"]}]}]}`, disabled, mode == "all-empty")
					return gatewayHarnessResponse(200, body, "application/json"), nil
				default:
					t.Fatal("short runtime attempted an unrelated endpoint")
					return nil, nil
				}
			})
			runtime, err := composeModelsRefresh(modelsRefreshCompositionInput{ctx: t.Context(), home: home, profiles: profiles, roundTripper: transport, entropy: strings.NewReader(strings.Repeat("S", 4096)), clock: func() time.Time { return gateTestClock()().Add(time.Minute) }, jobTimeout: 30 * time.Second})
			if err != nil {
				t.Fatal(err)
			}
			result := runtime.RefreshOutcome(t.Context(), nil)
			if err := runtime.Shutdown(t.Context()); err != nil {
				t.Fatal(err)
			}
			if result.Outcome() != app.ModelRefreshOutcomeRefreshed || fetches != 2 {
				t.Fatalf("refresh=%v fetches=%d", result, fetches)
			}
			catalog, _, err := composeGatewayRepositories(home, state)
			if err != nil {
				t.Fatal(err)
			}
			registry := composeProviderRegistry()
			projection, err := app.NewModelServingProjectionUseCase(catalog, state, registry)
			if err != nil {
				t.Fatal(err)
			}
			serving, err := projection.Execute(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			wantCount := 2
			if mode == "none-entitled" {
				wantCount = 1
			}
			if mode == "all-empty" {
				wantCount = 0
			}
			if len(serving.Variants()) != wantCount {
				t.Fatalf("serving count=%d", len(serving.Variants()))
			}
			for _, variant := range serving.Variants() {
				if variant.Variant().HostModelID().String() == "gemini-4-carbon" {
					wantOwners := 2
					if mode == "one-entitled" {
						wantOwners = 1
					}
					if len(variant.Executions()) != wantOwners {
						t.Fatal("disabled owner survived merge")
					}
				}
			}
			read, err := app.NewModelReadUseCase(catalog, state, registry)
			if err != nil {
				t.Fatal(err)
			}
			readResult, err := read.Execute(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			adapter := &gatewayStateCatalogAdapter{state: state, models: projection}
			gatewayResult, err := adapter.ListHostModels(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			tuiResult, err := (tuiModelsAdapter{source: read}).ReadModels(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			platformResult, err := (&productionPlatformModelResolver{models: projection, catalog: catalog, now: func() time.Time { return gateTestClock()().Add(2 * time.Minute) }}).ResolveModelSnapshot(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if len(readResult.Rows) != wantCount || len(gatewayResult.Listings) != wantCount || len(tuiResult.Rows) != wantCount || len(platformResult.Models) != wantCount || mode != "all-empty" && (platformResult.ModelSyncUnavailable || !platformResult.Available) {
				t.Fatalf("view disagreement: CLI=%d gateway/Hermes=%d TUI=%d platforms=%d unavailable=%v", len(readResult.Rows), len(gatewayResult.Listings), len(tuiResult.Rows), len(platformResult.Models), platformResult.ModelSyncUnavailable)
			}

			if staticFiles == nil {
				staticFiles = newEntitlementStaticLists(scenarioT, home, &productionPlatformModelResolver{models: projection, catalog: catalog, now: func() time.Time { return gateTestClock()().Add(2 * time.Minute) }})
			}
			staticFiles.synchronize(t, mode)
			if mode == "all-empty" {
				if platformResult.Available {
					t.Fatal("empty catalog unexpectedly admitted static writes")
				}
				client, address := startAccountErrorGateway(t, adapter, &hermeticServingChatExecution{})
				request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, address+"/v1/models", nil)
				if err != nil {
					t.Fatal(err)
				}
				request.Header.Set("Authorization", "Bearer "+gatewayHarnessKey)
				response, err := client.Do(request)
				if err != nil {
					t.Fatal(err)
				}
				body, err := io.ReadAll(response.Body)
				_ = response.Body.Close()
				if err != nil || response.StatusCode != 200 || string(body) != "{\"object\":\"list\",\"data\":[]}\n" {
					t.Fatalf("empty gateway models=%d %q %v", response.StatusCode, body, err)
				}
			}
			var stdout, stderr bytes.Buffer
			if exit := runModelsCommand([]string{"list", "--json"}, &stdout, &stderr, &modelsCLIFakeComposer{service: read}); exit != 0 {
				t.Fatalf("models list=%d %s", exit, stderr.String())
			}
			if (mode == "none-entitled" || mode == "all-empty") && bytes.Contains(stdout.Bytes(), []byte("gemini-4-carbon")) {
				t.Fatal("unentitled model remained in CLI output")
			}
			if mode == "all-empty" {
				stdout.Reset()
				stderr.Reset()
				if exit := runModelsCommand([]string{"list"}, &stdout, &stderr, &modelsCLIFakeComposer{service: read}); exit != 0 || stdout.String() != "models_empty\n" {
					t.Fatalf("empty CLI models=%d %q", exit, stdout.String())
				}
			}
			if !bytes.Equal(raw, readProfileFixtureState(t, home)) {
				t.Fatal("discovery entitlement mutated canonical state")
			}
		})
	}
}

type entitlementStaticLists struct {
	service *app.PlatformService
	paths   map[string]string
}

func newEntitlementStaticLists(t *testing.T, home string, resolver platforms.ModelResolver) *entitlementStaticLists {
	t.Helper()
	platformHome := filepath.Join(home, "sentinel-platforms")
	if err := os.Mkdir(platformHome, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", platformHome)
	t.Setenv("OPENCLAW_CONFIG_PATH", filepath.Join(platformHome, ".openclaw", "openclaw.json"))
	t.Setenv("OPENCLAW_STATE_DIR", filepath.Join(platformHome, ".openclaw"))
	t.Setenv("OPENCODE_CONFIG_DIR", filepath.Join(platformHome, ".config", "opencode"))
	bin := filepath.Join(platformHome, "bin")
	if err := os.Mkdir(bin, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/bin/sh", filepath.Join(bin, "w8ro-runtime-node")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "openclaw"), []byte("#!/usr/bin/env w8ro-runtime-node\nprintf '{\"valid\":true}\\n'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":/usr/bin:/bin:/usr/sbin:/sbin")
	events := []string{}
	credentials := []app.PlatformCredential{}
	for _, id := range []string{"openclaw", "opencode"} {
		platformID, _ := app.ParsePlatformID(id)
		generation, _ := accounts.NewGeneration(1)
		key, err := app.NewPlatformGatewayKey([]byte("SENTINEL_ENTITLEMENT_KEY_" + id))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(key.Dispose)
		credentials = append(credentials, app.PlatformCredential{PlatformID: platformID, Generation: generation, GatewayKey: key})
	}
	repository := &modelListCredentialRepository{platformCoordinatorRepository: platformCoordinatorRepository{events: &events, snapshot: app.StateSnapshot{Revision: 1, SchemaVersion: 1, PlatformCredentials: credentials}}}
	registry, err := platforms.NewRegistryWithModelResolver(platformHome, resolver)
	if err != nil {
		t.Fatal(err)
	}
	service, err := app.NewPlatformService(registry, &statePlatformKeyCoordinator{repository: repository})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"openclaw", "opencode"} {
		if _, err := service.Reconcile(t.Context(), id, app.PlatformDesiredConnected); err != nil {
			t.Fatalf("seed %s: %v", id, err)
		}
	}
	return &entitlementStaticLists{service: service, paths: map[string]string{"openclaw": filepath.Join(platformHome, ".openclaw", "openclaw.json"), "opencode": filepath.Join(platformHome, ".config", "opencode", "opencode.jsonc")}}
}

func (lists *entitlementStaticLists) synchronize(t *testing.T, mode string) {
	t.Helper()
	for _, id := range []string{"openclaw", "opencode"} {
		before, err := os.ReadFile(lists.paths[id])
		if err != nil {
			t.Fatal(err)
		}
		status, err := lists.service.SynchronizeModelList(t.Context(), id)
		if err != nil {
			t.Fatalf("sync %s: %v", id, err)
		}
		after, err := os.ReadFile(lists.paths[id])
		if err != nil {
			t.Fatal(err)
		}
		if mode == "all-empty" {
			if status != app.PlatformModelListUnavailable || !bytes.Equal(before, after) {
				t.Fatalf("%s empty catalog changed previous bytes/status=%s", id, status)
			}
		} else {
			if status != app.PlatformModelListCurrent {
				t.Fatalf("%s nonempty status=%s", id, status)
			}
			hasCarbon := bytes.Contains(after, []byte("gemini-4-carbon"))
			if hasCarbon != (mode != "none-entitled") {
				t.Fatalf("%s retained wrong entitlement model", id)
			}
		}
	}
}
