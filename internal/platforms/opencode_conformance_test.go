package platforms

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/abenzerps/w8ro/internal/platforms/opencode"
)

type opencodeConformanceFixture struct{ root, configPath string }

func opencodeConformanceFixtureRegistration() conformanceFixtureRegistration {
	return conformanceFixtureRegistration{descriptor: opencode.PlatformRegistrationWithResolver("", nil).Descriptor, newFixture: newOpenCodeConformanceFixture}
}
func newOpenCodeConformanceFixture(t *testing.T) conformanceFixture {
	t.Helper()
	root := t.TempDir()
	t.Setenv("HOME", root)
	dir := filepath.Join(root, "config")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPENCODE_CONFIG_DIR", dir)
	return &opencodeConformanceFixture{root: root, configPath: filepath.Join(dir, "opencode.jsonc")}
}
func (f *opencodeConformanceFixture) Root() string { return f.root }
func (f *opencodeConformanceFixture) write(t *testing.T, raw string) {
	t.Helper()
	if err := os.WriteFile(f.configPath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
}
func (f *opencodeConformanceFixture) SeedUnrelatedConfig(t *testing.T) {
	f.write(t, "{\n  // SENTINEL_PLATFORM_CONFORMANCE_SOURCE\n  \"provider\": {\"legacy\": {\"options\": {\"apiKey\": \"SENTINEL_PLATFORM_CONFORMANCE_UNRELATED_KEY\"}}},\n  \"mcp\": {\"sentinel\": {\"enabled\":true}},\n  \"providers\": {\n    \"sibling\": {\"name\":\"sentinel\"},\n  },\n}\n")
}
func (f *opencodeConformanceFixture) SeedPlanSource(t *testing.T) {
	f.SeedUnrelatedConfig(t)
	raw := f.FullConfigState(t)
	raw = bytes.Replace(raw, []byte("  },\n}"), []byte("    \"w8ro.com\": {\"settings\":{\"apiKey\":\"SENTINEL_PLATFORM_CONFORMANCE_GATEWAY_KEY\"}},\n  },\n}"), 1)
	f.write(t, string(raw))
}
func (f *opencodeConformanceFixture) DriftSource(t *testing.T) { f.SeedUnrelatedConfig(t) }
func (f *opencodeConformanceFixture) DriftModelList(raw []byte) []byte {
	return bytes.Replace(raw, []byte(`"models":{"w8ro.com"`), []byte(`"models":{"sentinel-old"`), 1)
}
func (f *opencodeConformanceFixture) FullConfigState(t *testing.T) []byte {
	t.Helper()
	raw, err := os.ReadFile(f.configPath)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
func (f *opencodeConformanceFixture) UnrelatedConfigState(t *testing.T) []byte {
	raw := f.FullConfigState(t)
	result := []byte{}
	for _, line := range bytes.SplitAfter(raw, []byte("\n")) {
		if bytes.Contains(line, []byte(`"w8ro.com":`)) {
			continue
		}
		result = append(result, line...)
	}
	return result
}
func (f *opencodeConformanceFixture) OwnedEndpointPresent(t *testing.T) bool {
	return bytes.Contains(f.FullConfigState(t), []byte(`"w8ro.com":`))
}
func (f *opencodeConformanceFixture) OwnedConfigRelativePath() string { return "config/opencode.jsonc" }
func (f *opencodeConformanceFixture) SensitivePlanValues() []string {
	return []string{conformanceGatewayKey, conformanceSourceValue, conformanceUnrelatedCredential, f.root, f.configPath}
}
