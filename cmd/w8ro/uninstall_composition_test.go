package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/lifecycle"
	"github.com/abenzerps/w8ro/internal/platforms"
)

func TestUninstallCompositionRemovesOnlySelectedPlatformKey(t *testing.T) {
	for _, kind := range []string{"disconnect", "keep", "no"} {
		t.Run(kind, func(t *testing.T) {
			c := uninstallCommandFixture(t)
			home := c.remover.Home
			t.Setenv("HOME", home)
			t.Setenv("XDG_CONFIG_HOME", "")
			t.Setenv("OPENCODE_CONFIG_DIR", "")
			accountID := processGoogleAccountID(t)
			raw := []byte(fmt.Sprintf(`{"schema_version":2,"revision":1,"accounts":[{"account_id":%q,"provider_id":"google-gemini","account_kind":"personal","scope_key":"personal","display_label":"SENTINEL_ACCOUNT","manual_inactive":false,"authentication_state":"ready","setup_state":"ready","setup_reason":null,"created_at":"2026-07-13T12:00:00Z","updated_at":"2026-07-13T12:00:00Z","credential_generation":1,"credential":{"version":1,"payload":{"subject":"subject-process-test","profile_id":"antigravity-personal","profile_version":"53c9069f175f373fcaa32b2814508c0e569252b2:7f039227486c7294c3da93377c33030cef716dea","refresh_token":"SENTINEL_UNINSTALL_PROVIDER_TOKEN"}}}],"platform_credentials":[{"platform_id":"opencode","generation":1,"gateway_key":%q},{"platform_id":"hermes","generation":1,"gateway_key":%q}],"generic_api_keys":[{"key_id":"sentinel-key","name":"SENTINEL_API_KEY","created_at":"2026-07-13T12:00:00Z","verifier":"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}],"management_credential":{"gateway_key":%q}}`, accountID, base64.RawStdEncoding.EncodeToString([]byte("SENTINEL_OPENCODE_KEY")), base64.RawStdEncoding.EncodeToString([]byte("SENTINEL_OTHER_PLATFORM_KEY")), base64.RawStdEncoding.EncodeToString([]byte(strings.Repeat("SENTINEL", 4)))))
			writeStateFixture(t, home, raw, 0600)
			configPath := filepath.Join(home, ".config/opencode/opencode.jsonc")
			if err := os.MkdirAll(filepath.Dir(configPath), 0700); err != nil {
				t.Fatal(err)
			}
			config := []byte(`{"providers":{"w8ro.com":{},"other":{"key":"SENTINEL_FOREIGN"}}}`)
			if err := os.WriteFile(configPath, config, 0600); err != nil {
				t.Fatal(err)
			}
			repository, err := composeStateRepository(home, composeProviderRegistry())
			if err != nil {
				t.Fatal(err)
			}
			snapshot, loadErr := repository.Load(context.Background())
			if loadErr != nil {
				t.Fatalf("fixture load: %v", loadErr)
			}
			if err := snapshot.Validate(); err != nil {
				t.Fatalf("fixture validation: %v", err)
			}
			disposeGatewayStateSnapshot(&snapshot)
			registry, err := platforms.NewRegistry(home)
			if err != nil {
				t.Fatal(err)
			}
			service, err := app.NewPlatformService(registry, &statePlatformKeyCoordinator{repository: repository})
			if err != nil {
				t.Fatal(err)
			}
			composition := &uninstallPlatformComposition{home: home, service: service, repository: repository}
			c.remover.Platforms = composition.inspect
			c.remover.Disconnect = func(ctx context.Context, id string) error {
				err := composition.disconnect(ctx, id)
				if err != nil {
					t.Logf("disconnect %s: %v", id, err)
				}
				return err
			}
			c.remover.Yes = kind == "disconnect"
			c.remover.KeepConnections = kind == "keep"
			c.remover.Interactive = true
			c.remover.Confirm = func(context.Context, string) (bool, error) { return false, nil }
			if err := c.remover.Uninstall(context.Background()); err != nil {
				t.Fatal(err)
			}
			after, err := os.ReadFile(filepath.Join(home, ".w8ro/state.json"))
			if err != nil {
				t.Fatal(err)
			}
			configAfter, err := os.ReadFile(configPath)
			if err != nil {
				t.Fatal(err)
			}
			if kind != "disconnect" {
				if !bytes.Equal(raw, after) || !bytes.Equal(config, configAfter) {
					t.Fatal("keep/no changed state or config")
				}
				return
			}
			var beforeDoc, afterDoc map[string]any
			if err := json.Unmarshal(raw, &beforeDoc); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(after, &afterDoc); err != nil {
				t.Fatal(err)
			}
			credentials, ok := afterDoc["platform_credentials"].([]any)
			if !ok || len(credentials) != 0 {
				t.Fatal("connected and orphan platform keys were not both removed")
			}
			for _, field := range []string{"accounts", "generic_api_keys", "management_credential"} {
				if !reflect.DeepEqual(beforeDoc[field], afterDoc[field]) {
					t.Fatalf("unrelated field changed: %s", field)
				}
			}
			var configDoc map[string]any
			if err := json.Unmarshal(configAfter, &configDoc); err != nil {
				t.Fatal(err)
			}
			providers := configDoc["providers"].(map[string]any)
			if _, exists := providers["w8ro.com"]; exists || providers["other"].(map[string]any)["key"] != "SENTINEL_FOREIGN" {
				t.Fatal("config removal boundary")
			}

		})
	}
}

// A failed state commit follows a completed config removal in the existing
// coordinator. Re-running uninstall must still finish removal of that key.
func TestUninstallResumesPlatformKeyAfterCommitFailure(t *testing.T) {
	c := uninstallCommandFixture(t)
	home := c.remover.Home
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("OPENCODE_CONFIG_DIR", "")
	key := base64.RawStdEncoding.EncodeToString([]byte("SENTINEL_OPENCODE_KEY"))
	raw := []byte(fmt.Sprintf(`{"schema_version":1,"revision":1,"accounts":[],"platform_credentials":[{"platform_id":"opencode","generation":1,"gateway_key":%q}]}`, key))
	writeStateFixture(t, home, raw, 0600)
	path := filepath.Join(home, ".config/opencode/opencode.jsonc")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"providers":{"w8ro.com":{}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	repository, err := composeStateRepository(home, composeProviderRegistry())
	if err != nil {
		t.Fatal(err)
	}
	failing := &uninstallCommitFailureRepository{StateRepository: repository, fail: true}
	registry, err := platforms.NewRegistry(home)
	if err != nil {
		t.Fatal(err)
	}
	service, err := app.NewPlatformService(registry, &statePlatformKeyCoordinator{repository: failing})
	if err != nil {
		t.Fatal(err)
	}
	connections := &uninstallPlatformComposition{home: home, service: service, repository: failing}
	c.remover.Platforms, c.remover.Disconnect = connections.inspect, connections.disconnect
	c.remover.Yes = true
	if err := c.remover.Uninstall(context.Background()); err == nil || c.remover.StoppedPlatform != "OpenCode" {
		t.Fatalf("expected platform commit failure, got %v", err)
	}
	inspection, err := service.InspectConfiguration(context.Background(), "opencode")
	if err != nil || inspection.View().EndpointVisibility != app.PlatformEndpointAbsent {
		t.Fatal("config was not removed before failed commit")
	}
	failing.fail = false
	if err := c.remover.Uninstall(context.Background()); err != nil {
		t.Fatal("retry failed", err)
	}
	snapshot, err := repository.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer disposeGatewayStateSnapshot(&snapshot)
	if len(snapshot.PlatformCredentials) != 0 {
		t.Fatal("retry skipped the removed config and left its gateway key in state")
	}
}

type uninstallCommitFailureRepository struct {
	app.StateRepository
	fail bool
}

func (repository *uninstallCommitFailureRepository) Commit(ctx context.Context, request app.CommitRequest) (app.CommitResult, error) {
	if repository.fail {
		return app.CommitResult{}, fmt.Errorf("SENTINEL_STATE_COMMIT_FAILURE")
	}
	return repository.StateRepository.Commit(ctx, request)
}

func TestUninstallOrphanKeysRespectRegistryAndReinspection(t *testing.T) {
	for _, kind := range []string{"disconnect", "keep", "no", "config-added-before-confirmation"} {
		t.Run(kind, func(t *testing.T) {
			c := uninstallCommandFixture(t)
			home := c.remover.Home
			t.Setenv("HOME", home)
			t.Setenv("XDG_CONFIG_HOME", "")
			t.Setenv("OPENCODE_CONFIG_DIR", "")
			registered := base64.RawStdEncoding.EncodeToString([]byte("SENTINEL_ORPHAN_KEY"))
			foreign := base64.RawStdEncoding.EncodeToString([]byte("SENTINEL_UNREGISTERED_KEY"))
			raw := []byte(fmt.Sprintf(`{"schema_version":1,"revision":1,"accounts":[],"platform_credentials":[{"platform_id":"opencode","generation":7,"gateway_key":%q},{"platform_id":"unregistered-platform","generation":3,"gateway_key":%q}]}`, registered, foreign))
			writeStateFixture(t, home, raw, 0600)
			repository, err := composeStateRepository(home, composeProviderRegistry())
			if err != nil {
				t.Fatal(err)
			}
			connections := &uninstallPlatformComposition{home: home, repository: repository}
			c.remover.Platforms, c.remover.Disconnect = connections.inspect, connections.disconnect
			c.remover.Yes = kind == "disconnect"
			c.remover.KeepConnections = kind == "keep"
			c.remover.Interactive = true
			path := filepath.Join(home, ".config/opencode/opencode.jsonc")
			calls := 0
			c.remover.Confirm = func(_ context.Context, prompt string) (bool, error) {
				calls++
				if prompt != "Disconnect OpenCode from w8ro? [Y/n] " {
					t.Fatalf("orphan plan or foreign registry entry: %q", prompt)
				}
				if kind == "config-added-before-confirmation" {
					if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(path, []byte(`{"providers":{"w8ro.com":{},"other":{}}}`), 0600); err != nil {
						t.Fatal(err)
					}
					return true, nil
				}
				return false, nil
			}
			if err := c.remover.Uninstall(context.Background()); err != nil {
				t.Fatal(err)
			}
			after, err := os.ReadFile(filepath.Join(home, ".w8ro/state.json"))
			if err != nil {
				t.Fatal(err)
			}
			if kind == "keep" || kind == "no" {
				if !bytes.Equal(raw, after) {
					t.Fatal("unapproved orphan key changed")
				}
				if (kind == "keep" && calls != 0) || (kind == "no" && calls != 1) {
					t.Fatal("question count", calls)
				}
				return
			}
			var doc map[string]any
			if err := json.Unmarshal(after, &doc); err != nil {
				t.Fatal(err)
			}
			credentials := doc["platform_credentials"].([]any)
			if len(credentials) != 1 {
				t.Fatal("registered orphan key remained")
			}
			preserved := credentials[0].(map[string]any)
			if preserved["platform_id"] != "unregistered-platform" || preserved["gateway_key"] != foreign || preserved["generation"] != float64(3) {
				t.Fatal("unregistered key changed")
			}
			if kind == "config-added-before-confirmation" {
				config, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if bytes.Contains(config, []byte("w8ro.com")) {
					t.Fatal("did not re-inspect new config before key removal")
				}
			} else if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatal("orphan removal created config")
			}
		})
	}
}

func TestUninstallInvalidStateConnectionAdmission(t *testing.T) {
	const detectionError = "w8ro uninstall: error: Could not read w8ro settings to find platform connections. Retry, or run 'w8ro uninstall --keep-connections'. (uninstall_blocked)\n"
	for _, mode := range []string{"interactive", "yes", "keep-yes"} {
		t.Run(mode, func(t *testing.T) {
			c := uninstallCommandFixture(t)
			home := c.remover.Home
			t.Setenv("HOME", home)
			t.Setenv("XDG_CONFIG_HOME", "")
			t.Setenv("OPENCODE_CONFIG_DIR", "")
			state := []byte(`{"SENTINEL_BROKEN_STATE":`)
			writeStateFixture(t, home, state, 0600)
			executable, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			binary, err := os.ReadFile(executable)
			if err != nil {
				t.Fatal(err)
			}
			protected := map[string][]byte{
				".w8ro/state.json":          state,
				".local/bin/w8ro":           binary,
				".local/bin/.w8ro.previous": []byte("SENTINEL_PREVIOUS_BINARY"),
				".zshrc":                    []byte("# SENTINEL_SHELL\n" + lifecycle.ShellPathBlock),
			}
			before := make(map[string]os.FileInfo, len(protected))
			for name, raw := range protected {
				path := filepath.Join(home, name)
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				if name != ".w8ro/state.json" {
					mode := os.FileMode(0600)
					if name == ".local/bin/w8ro" {
						mode = 0700
					}
					if err := os.WriteFile(path, raw, mode); err != nil {
						t.Fatal(err)
					}
				}
				info, err := os.Stat(path)
				if err != nil {
					t.Fatal(err)
				}
				before[name] = info
			}
			repository, err := composeStateRepository(home, composeProviderRegistry())
			if err != nil {
				t.Fatal(err)
			}
			counted := &uninstallLoadCountingRepository{StateRepository: repository}
			connections := &uninstallPlatformComposition{home: home, repository: counted}
			platformCalls, serviceCalls, questions := 0, 0, 0
			c.remover.Platforms = func(ctx context.Context) ([]lifecycle.UninstallPlatform, error) {
				platformCalls++
				return connections.inspect(ctx)
			}
			c.remover.Disconnect = func(context.Context, string) error { t.Fatal("disconnect after failed admission"); return nil }
			c.remover.RemoveService = func(context.Context) (bool, error) { serviceCalls++; return true, nil }
			c.remover.Confirm = func(context.Context, string) (bool, error) { questions++; return false, nil }
			args := []string{"--yes"}
			if mode == "interactive" {
				args = nil
				c.remover.Interactive = true
			}
			if mode == "keep-yes" {
				args = append(args, "--keep-connections")
			}
			var output, stderr bytes.Buffer
			exit := runUninstallCommand(args, strings.NewReader(""), &output, &stderr, c)
			if mode == "keep-yes" {
				if exit != 0 || counted.loads != 0 || platformCalls != 0 || serviceCalls != 1 || questions != 0 {
					t.Fatalf("keep: exit=%d loads=%d platforms=%d services=%d questions=%d output=%q", exit, counted.loads, platformCalls, serviceCalls, questions, output.String())
				}
				after, err := os.ReadFile(filepath.Join(home, ".w8ro/state.json"))
				if err != nil || !bytes.Equal(after, state) {
					t.Fatal("keep changed broken state")
				}
				if _, err := os.Stat(filepath.Join(home, ".local/bin/w8ro")); !os.IsNotExist(err) {
					t.Fatal("keep did not remove binary")
				}
				return
			}
			if exit != 1 || output.String() != detectionError || stderr.Len() != 0 || counted.loads != 1 || platformCalls != 1 || serviceCalls != 0 || questions != 0 {
				t.Fatalf("detection: exit=%d loads=%d platforms=%d services=%d questions=%d output=%q stderr=%q", exit, counted.loads, platformCalls, serviceCalls, questions, output.String(), stderr.String())
			}
			for name, raw := range protected {
				path := filepath.Join(home, name)
				after, err := os.ReadFile(path)
				info, statErr := os.Stat(path)
				if err != nil || statErr != nil || !bytes.Equal(raw, after) || !os.SameFile(before[name], info) || before[name].Mode() != info.Mode() || !before[name].ModTime().Equal(info.ModTime()) {
					t.Fatalf("detection failure changed %s", name)
				}
			}
		})
	}
}

type uninstallLoadCountingRepository struct {
	app.StateRepository
	loads int
}

func (repository *uninstallLoadCountingRepository) Load(ctx context.Context) (app.StateSnapshot, error) {
	repository.loads++
	return repository.StateRepository.Load(ctx)
}
