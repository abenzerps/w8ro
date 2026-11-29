package platforms

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/platforms/hermes"
)

type hermesConformanceFixture struct {
	root       string
	configPath string
}

func hermesConformanceFixtureRegistration() conformanceFixtureRegistration {
	registration := hermes.PlatformRegistration()
	writeHermesJSON := func(t *testing.T, f conformanceFixture) string {
		t.Helper()
		jsonPath := filepath.Join(f.Root(), ".hermes", "config.json")
		raw := []byte(`{"providers":{"w8ro.com":{"api":"http://127.0.0.1:8765/v1","api_key":"` + conformanceGatewayKey + `","transport":"chat_completions"}},"foreign":{"keep":true}}` + "\n")
		if err := os.WriteFile(jsonPath, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		return jsonPath
	}
	return conformanceFixtureRegistration{
		descriptor: registration.Descriptor,
		newFixture: newHermesConformanceFixture,
		healthVariants: []healthVariant{
			{
				name:   "hermes_json",
				target: 0,
				setup: func(t *testing.T, f conformanceFixture, defaultPath string) []string {
					jsonPath := writeHermesJSON(t, f)
					if err := os.Remove(defaultPath); err != nil {
						t.Fatal(err)
					}
					return []string{jsonPath}
				},
			},
			{
				name:   "hermes_dual_yaml",
				target: 0,
				setup: func(t *testing.T, f conformanceFixture, defaultPath string) []string {
					jsonPath := writeHermesJSON(t, f)
					return []string{defaultPath, jsonPath}
				},
			},
			{
				name:   "hermes_dual_json",
				target: 1,
				setup: func(t *testing.T, f conformanceFixture, defaultPath string) []string {
					jsonPath := writeHermesJSON(t, f)
					return []string{defaultPath, jsonPath}
				},
			},
		},
	}
}

func newHermesConformanceFixture(t *testing.T) conformanceFixture {
	t.Helper()
	root := t.TempDir()
	t.Setenv("HOME", root)
	configDirectory := filepath.Join(root, ".hermes")
	if err := os.Mkdir(configDirectory, 0o700); err != nil {
		t.Fatal(err)
	}
	return &hermesConformanceFixture{
		root:       root,
		configPath: filepath.Join(configDirectory, "config.yaml"),
	}
}

func (fixture *hermesConformanceFixture) Root() string { return fixture.root }

func (fixture *hermesConformanceFixture) SeedPlanSource(t *testing.T) {
	t.Helper()
	fixture.writeConfig(t, `model:
  default: "SENTINEL_PLATFORM_CONFORMANCE_SOURCE"
providers:
  sibling:
    api: "https://sentinel.invalid/v1"
    api_key: "SENTINEL_PLATFORM_CONFORMANCE_UNRELATED_KEY"
    transport: "chat_completions"
  w8ro.com:
    api: "http://127.0.0.1:8765/v1"
    api_key: "SENTINEL_PLATFORM_CONFORMANCE_GATEWAY_KEY"
    transport: "chat_completions"
`)
}

func (fixture *hermesConformanceFixture) SeedUnrelatedConfig(t *testing.T) {
	t.Helper()
	fixture.writeConfig(t, `model:
  default: "SENTINEL_PLATFORM_CONFORMANCE_SOURCE"
providers:
  sibling:
    api: "https://sentinel.invalid/v1"
    api_key: "SENTINEL_PLATFORM_CONFORMANCE_UNRELATED_KEY"
    transport: "chat_completions"
`)
}

func (fixture *hermesConformanceFixture) DriftSource(t *testing.T) {
	t.Helper()
	fixture.SeedUnrelatedConfig(t)
}

func (fixture *hermesConformanceFixture) DriftModelList(raw []byte) []byte {
	if bytes.Contains(raw, []byte(`"supports_vision": false`)) {
		return bytes.Replace(raw, []byte(`"supports_vision": false`), []byte(`"supports_vision": true`), 1)
	}
	return bytes.Replace(raw, []byte(`supports_vision: false`), []byte(`supports_vision: true`), 1)
}

func (fixture *hermesConformanceFixture) UnrelatedConfigState(t *testing.T) []byte {
	t.Helper()
	raw := fixture.readConfig(t)
	ownedStart := bytes.Index(raw, []byte("  w8ro.com:\n"))
	if ownedStart < 0 {
		return raw
	}
	ownedEnd := len(raw)
	for offset := ownedStart + len("  w8ro.com:\n"); offset < len(raw); {
		next := bytes.IndexByte(raw[offset:], '\n')
		lineEnd := len(raw)
		if next >= 0 {
			lineEnd = offset + next + 1
		}
		if raw[offset] != ' ' || offset+1 >= len(raw) || raw[offset+1] != ' ' ||
			offset+2 >= len(raw) || raw[offset+2] != ' ' {
			ownedEnd = offset
			break
		}
		offset = lineEnd
	}
	state := make([]byte, 0, len(raw)-(ownedEnd-ownedStart))
	state = append(state, raw[:ownedStart]...)
	state = append(state, raw[ownedEnd:]...)
	return state
}

func (fixture *hermesConformanceFixture) FullConfigState(t *testing.T) []byte {
	t.Helper()
	return bytes.Clone(fixture.readConfig(t))
}

func (fixture *hermesConformanceFixture) OwnedEndpointPresent(t *testing.T) bool {
	t.Helper()
	raw := fixture.readConfig(t)
	return bytes.Count(raw, []byte("\n  w8ro.com:\n")) == 1
}

func (fixture *hermesConformanceFixture) OwnedConfigRelativePath() string {
	return ".hermes/config.yaml"
}

func (fixture *hermesConformanceFixture) SensitivePlanValues() []string {
	return []string{
		conformanceGatewayKey,
		conformanceSourceValue,
		conformanceUnrelatedCredential,
		fixture.root,
		fixture.configPath,
	}
}

func (fixture *hermesConformanceFixture) writeConfig(t *testing.T, content string) {
	t.Helper()
	if err := os.WriteFile(fixture.configPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (fixture *hermesConformanceFixture) readConfig(t *testing.T) []byte {
	t.Helper()
	raw, err := os.ReadFile(fixture.configPath)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestHermesActionReasonsKeepLegacyAndAliasHealth(t *testing.T) {
	for _, tc := range connectionHealthCases(t) {
		if tc.subject.descriptor.ID != hermes.PlatformID {
			continue
		}
		for _, shape := range []string{"sequence", "custom_providers", "alias_extra", "legacy_wrong_key", "legacy_wide_permissions"} {
			t.Run(tc.name+"/"+shape, func(t *testing.T) {
				port, f, c, paths := healthSubject(t, tc)
				key := conformanceGatewayKey
				issue := app.PlatformConnectionIssue("")
				if shape == "legacy_wrong_key" {
					key = "SENTINEL_WRONG_PLATFORM_KEY"
					issue = app.PlatformIssueKeyMismatch
				}
				if shape == "legacy_wide_permissions" {
					issue = app.PlatformIssueConfigPermissions
				}
				// One legacy file in a dual snapshot must block both actions.
				path := paths[tc.target]
				var raw string
				if filepath.Ext(path) == ".json" {
					raw = `{"providers":[{"id":"w8ro.com","api":"http://127.0.0.1:8765/v1","api_key":"` + key + `","transport":"chat_completions"}]}`
					if shape == "custom_providers" {
						raw = strings.Replace(raw, `"providers":`, `"custom_providers":`, 1)
					}
					if shape == "alias_extra" {
						raw = `{"providers":{"w8ro.com":{"base_url":"http://127.0.0.1:8765/v1","api_key":"` + key + `","transport":"chat_completions","extra":true}}}`
					}
				} else {
					raw = "providers:\n  - id: w8ro.com\n    api: http://127.0.0.1:8765/v1\n    api_key: " + key + "\n    transport: chat_completions\n"
					if shape == "custom_providers" {
						raw = strings.Replace(raw, "providers:", "custom_providers:", 1)
					}
					if shape == "alias_extra" {
						raw = "providers:\n  w8ro.com:\n    base_url: http://127.0.0.1:8765/v1\n    api_key: " + key + "\n    transport: chat_completions\n    extra: true\n"
					}
				}
				if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
					t.Fatal(err)
				}
				if shape == "legacy_wide_permissions" {
					if err := os.Chmod(path, 0o644); err != nil {
						t.Fatal(err)
					}
				}
				before := snapshotTree(t, f.Root())
				inspected, err := port.(app.PlatformConnectionInspector).InspectConnection(context.Background(), &healthCoordinator{key: c.key})
				if err != nil {
					t.Fatal(err)
				}
				view := inspected.View()
				want := app.PlatformActionUnsupportedConfigFormat
				if shape == "alias_extra" {
					want = ""
				}
				visibility := app.PlatformEndpointVisible
				if issue != "" {
					visibility = app.PlatformEndpointMisconfigured
				}
				if view.Validate() != nil || view.EndpointVisibility != visibility || view.ConnectionIssue != issue || view.ConnectedActionReason != want || view.DisconnectedActionReason != want {
					t.Fatalf("projection=%+v", view)
				}
				for _, desired := range []app.PlatformDesiredState{app.PlatformDesiredConnected, app.PlatformDesiredDisconnected} {
					_, err := port.Plan(inspected, desired)
					if (err != nil) != (want != "") {
						t.Fatalf("reason/Plan disagreement: %s %v", desired, err)
					}
				}
				if !reflect.DeepEqual(before, snapshotTree(t, f.Root())) {
					t.Fatal("inspection/Plan mutated source")
				}
			})
		}
	}
}
