package platforms

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/platforms/openclaw"
)

func TestOpenClawConformanceUsesDisposableRuntimeHome(t *testing.T) {
	priorHome, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	fixture := newOpenClawConformanceFixture(t)
	home, err := os.UserHomeDir()
	if err != nil || home == priorHome || filepath.Dir(fixture.Root()) != home {
		t.Fatal("conformance HOME is not isolated")
	}
	registration := openclawConformanceRegistration(home)
	port, err := registration.Factory()
	if err != nil {
		t.Fatal(err)
	}
	coordinator := newConformanceCoordinator(t, "openclaw")
	applyDesired(t, port, coordinator, app.PlatformDesiredConnected)
	path := filepath.Join(home, ".w8ro", openclaw.RuntimeFileName)
	if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		t.Fatal("disposable runtime registration missing")
	}
	applyDesired(t, port, coordinator, app.PlatformDesiredDisconnected)
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("disposable runtime registration retained")
	}
}

type openClawConformanceFixture struct {
	root       string
	configPath string
}

type openclawConformanceResolver struct{}

func (openclawConformanceResolver) ResolveModelSnapshot(_ context.Context) (ModelSnapshot, error) {
	return ModelSnapshot{
		Available: true,
		Models: []ModelDescriptor{
			{ID: "w8ro.com", Name: "w8ro.com"},
		},
	}, nil
}

func openClawConformanceFixtureRegistration() conformanceFixtureRegistration {
	registration := openclawConformanceRegistration("")
	return conformanceFixtureRegistration{
		descriptor: registration.Descriptor,
		newFixture: newOpenClawConformanceFixture,
	}
}

func newOpenClawConformanceFixture(t *testing.T) conformanceFixture {
	t.Helper()
	// Runtime registration belongs to the disposable w8ro HOME, separate from
	// the platform config tree whose byte/metadata preservation is asserted.
	// A system temporary directory has a world-writable ancestor on Linux.
	parent, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	home, err := os.MkdirTemp(parent, ".w8ro-openclaw-conformance-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(home); err != nil {
			t.Error(err)
		}
	})
	t.Setenv("HOME", home)
	root := filepath.Join(home, "fixture")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	stateDir := filepath.Join(root, "state")
	if err := os.Mkdir(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	binDir := filepath.Join(root, "bin")
	if err := os.Mkdir(binDir, 0o700); err != nil {
		t.Fatal(err)
	}
	validator := filepath.Join(binDir, "openclaw")
	if err := os.WriteFile(
		validator,
		[]byte("#!/bin/sh\nprintf '{\"valid\":true,\"path\":\"sentinel\",\"warnings\":[]}\\n'\n"),
		0o700,
	); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(stateDir, "openclaw.json")
	t.Setenv("OPENCLAW_CONFIG_PATH", configPath)
	t.Setenv("OPENCLAW_STATE_DIR", stateDir)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return &openClawConformanceFixture{root: root, configPath: configPath}
}

func (fixture *openClawConformanceFixture) Root() string { return fixture.root }

func (fixture *openClawConformanceFixture) SeedPlanSource(t *testing.T) {
	t.Helper()
	fixture.writeConfig(t, `{
  // SENTINEL_PLATFORM_CONFORMANCE_SOURCE
  futureRoot: {enabled: true,},
  models: {
    mode: 'merge',
    providers: {
      sibling: {
        baseUrl: 'https://sentinel.invalid/v1',
        apiKey: 'SENTINEL_PLATFORM_CONFORMANCE_UNRELATED_KEY',
        future: {nested: [1, 2,],},
      },
      'w8ro.com': {
        baseUrl: 'http://127.0.0.1:8765/v1',
        apiKey: 'SENTINEL_PLATFORM_CONFORMANCE_GATEWAY_KEY',
        api: 'openai-completions',
        models: [{id: 'w8ro.com', name: 'w8ro.com',},],
      },
    },
  },
}
`)
}

func (fixture *openClawConformanceFixture) SeedUnrelatedConfig(t *testing.T) {
	t.Helper()
	fixture.writeConfig(t, `{
  // SENTINEL_PLATFORM_CONFORMANCE_SOURCE
  futureRoot: {enabled: true,},
  models: {
    mode: 'merge',
    providers: {
      sibling: {
        baseUrl: 'https://sentinel.invalid/v1',
        apiKey: 'SENTINEL_PLATFORM_CONFORMANCE_UNRELATED_KEY',
        future: {nested: [1, 2,],},
      },
    },
    futureModels: {/* keep */ enabled: true},
  },
}
`)
}

func (fixture *openClawConformanceFixture) DriftSource(t *testing.T) {
	t.Helper()
	fixture.SeedUnrelatedConfig(t)
}

func (fixture *openClawConformanceFixture) DriftModelList(raw []byte) []byte {
	return bytes.Replace(raw, []byte(`"name":"w8ro.com"`), []byte(`"name":"Old model name"`), 1)
}

func (fixture *openClawConformanceFixture) UnrelatedConfigState(t *testing.T) []byte {
	t.Helper()
	raw := fixture.readConfig(t)
	lines := bytes.SplitAfter(raw, []byte("\n"))
	state := make([]byte, 0, len(raw))
	ownedLines := 0
	for _, line := range lines {
		if bytes.Contains(line, []byte(`"w8ro.com":`)) {
			ownedLines++
			continue
		}
		state = append(state, line...)
	}
	if ownedLines > 1 {
		t.Fatalf("OpenClaw config has %d owned member lines", ownedLines)
	}
	return state
}

func (fixture *openClawConformanceFixture) FullConfigState(t *testing.T) []byte {
	t.Helper()
	return bytes.Clone(fixture.readConfig(t))
}

func (fixture *openClawConformanceFixture) OwnedEndpointPresent(t *testing.T) bool {
	t.Helper()
	raw := fixture.readConfig(t)
	return bytes.Count(raw, []byte("\n      \"w8ro.com\":"))+bytes.Count(raw, []byte("\n      'w8ro.com':")) == 1
}

func (fixture *openClawConformanceFixture) OwnedConfigRelativePath() string {
	return "state/openclaw.json"
}

func (fixture *openClawConformanceFixture) SensitivePlanValues() []string {
	return []string{
		conformanceGatewayKey,
		conformanceSourceValue,
		conformanceUnrelatedCredential,
		fixture.root,
		fixture.configPath,
	}
}

func (fixture *openClawConformanceFixture) writeConfig(t *testing.T, content string) {
	t.Helper()
	if err := os.WriteFile(fixture.configPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (fixture *openClawConformanceFixture) readConfig(t *testing.T) []byte {
	t.Helper()
	raw, err := os.ReadFile(fixture.configPath)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func openclawConformanceRegistration(home string) app.PlatformRegistration {
	return openclaw.PlatformRegistrationWithResolver(home, openclawResolverAdapter{resolver: openclawConformanceResolver{}})
}
