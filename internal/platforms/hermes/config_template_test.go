package hermes

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
)

func hermes0222Template(t testing.TB) []byte {
	t.Helper()
	file, err := os.Open("testdata/hermes-0.22.2/cli-config.yaml.example.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	compressed, err := gzip.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	defer compressed.Close()
	raw, err := io.ReadAll(io.LimitReader(compressed, maxConfigBytes+1))
	if err != nil || len(raw) > maxConfigBytes {
		t.Fatal("invalid Hermes template fixture")
	}

	return raw
}

func TestHermes0222TemplateInspect(t *testing.T) {
	home := t.TempDir()
	path := writeHermesConfig(t, home, "config.yaml", string(hermes0222Template(t)))
	original := mustReadFile(t, path)
	result, err := mustAdapter(t, home).Inspect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if result.Presence() != PresencePresent {
		t.Fatal("template is not present")
	}
	if !bytes.Equal(original, mustReadFile(t, path)) {
		t.Fatal("inspect mutated template")
	}
}

func TestYAMLCommentOnlyNormalContext(t *testing.T) {
	for _, comments := range []string{
		"#     api_key: \"sentinel\"\n#     api_key: \"sentinel\"\n",
		"#   w8ro.com:\n#     api_key: unquoted\n#     api_key: \"sentinel\"\n",
		"  #     api_key: 'sentinel'\n  #     api_key: \"sentinel\"\n",
		"# incomplete: \"\n# incomplete: '\n# unused: |\n",
		"# final: \"sentinel\"",
	} {
		for _, nl := range []string{"\n", "\r\n"} {
			raw := []byte(strings.ReplaceAll("model: \"sentinel # literal\" # inline comment\n"+comments, "\n", nl))
			lines, err := lexYAMLLines(raw)
			if err != nil {
				t.Fatal(err)
			}
			if len(lines) != 1 || string(lines[0].content) != "model: \"sentinel # literal\"" {
				t.Fatal("comment dispatch changed semantic lines")
			}
			root, err := parseYAML(raw)
			if err != nil {
				t.Fatal(err)
			}
			assertFuzzSpansSane(t, raw, root)
			disposeNode(root)
		}
	}
	for _, raw := range []string{"providers: {}\n # quoted: \"sentinel\"\n", "providers: {}\n\t# quoted: \"sentinel\"\n", "providers: {}\n# quoted: \"sentinel\tvalue\"\n"} {
		_, err := parseYAML([]byte(raw))
		assertCode(t, err, CodeInvalid)
	}
}

func TestYAMLCommentMarkersInsideLiterals(t *testing.T) {
	for _, raw := range []string{
		"prompt: \"first\n  # keep: quoted payload\n  last\"\nproviders: {}\n",
		"prompt: 'first\n  # keep: quoted payload\n  last'\nproviders: {}\n",
		"prompt: |\n  # keep: block payload\n  last\nproviders: {}\n",
		"prompt: >-\n  # keep: block payload\n  last\nproviders: {}\n",
	} {
		lines, err := lexYAMLLines([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		if len(lines) != 4 || !bytes.HasPrefix(lines[1].content, []byte("# keep:")) {
			t.Fatal("literal payload was treated as a comment")
		}
		root, err := parseYAML([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		disposeNode(root)
	}
}

type templateCredentialCoordinator struct{ key *app.PlatformGatewayKey }

func (c templateCredentialCoordinator) WithGatewayKey(ctx context.Context, id string, validate func(*app.PlatformGatewayKey) error, _ func() (*app.PlatformGatewayKey, error), apply func(*app.PlatformGatewayKey, app.PlatformCredentialAction) error) (app.PlatformCredentialAction, error) {
	if ctx.Err() != nil || id != PlatformID {
		return "", errors.New("template_coordinator_invalid")
	}
	if err := validate(c.key); err != nil {
		return "", err
	}
	return app.PlatformCredentialReused, apply(c.key, app.PlatformCredentialReused)
}
func (templateCredentialCoordinator) RemoveGatewayKeyAfter(context.Context, string, func() error) (app.PlatformCredentialAction, error) {
	return "", errors.New("template_unexpected_remove")
}

func templatePlatformService(t *testing.T, home string) *app.PlatformService {
	t.Helper()
	port, err := newPlatformPort(mustAdapter(t, home))
	if err != nil {
		t.Fatal(err)
	}
	registry, err := app.NewPlatformRegistry([]app.PlatformRegistration{{Descriptor: port.Descriptor(), Factory: func() (app.PlatformPort, error) { return port, nil }}})
	if err != nil {
		t.Fatal(err)
	}
	key := mustGatewayKey(t, applyKeySentinel)
	t.Cleanup(key.Dispose)
	service, err := app.NewPlatformService(registry, templateCredentialCoordinator{key})
	if err != nil {
		t.Fatal(err)
	}
	return service
}

// exerciseTemplateReconcile calls the shared production setup/repair service,
// using only a disposable platform home and a sentinel coordinator.
func exerciseTemplateReconcile(t *testing.T, home, nl string, repair bool) string {
	t.Helper()
	raw := bytes.ReplaceAll(hermes0222Template(t), []byte("\n"), []byte(nl))
	prefix := string(raw) + "#   w8ro.com:" + nl + "#     api_key: \"sentinel-before\"" + nl + "providers:" + nl + "  other:" + nl + "    api: \"https://sentinel.invalid/v1\"" + nl + "  #     api_key: \"sentinel-adjacent-before\"" + nl
	inside := "    #     api_key: \"sentinel-inside\"" + nl
	suffix := "  #     api_key: \"sentinel-adjacent-after\"" + nl + "#   w8ro.com:" + nl + "trailing: \"sentinel # literal\" # inline comment" + nl
	endpoint := canonicalBaseURL()
	if repair {
		endpoint = "http://127.0.0.1:9999/v1"
	}
	source := prefix + "  w8ro.com:" + nl + "    api: \"" + endpoint + "\"" + nl + inside + "    api_key: \"SENTINEL_OLD_KEY\"" + nl + "    transport: \"chat_completions\"" + nl
	source += suffix
	path := writeHermesConfig(t, home, "config.yaml", source)
	service := templatePlatformService(t, home)
	result, err := service.Reconcile(context.Background(), PlatformID, app.PlatformDesiredConnected)
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != app.PlatformApplyChanged {
		t.Fatal("expected changed setup/repair")
	}
	after := mustReadFile(t, path)
	want := strings.ReplaceAll(source, endpoint, canonicalBaseURL())
	want = strings.ReplaceAll(want, "SENTINEL_OLD_KEY", applyKeySentinel)
	if !bytes.Equal(after, []byte(want)) {
		t.Fatal("canonical fields or original comment placement differ")
	}
	if !bytes.HasPrefix(after, []byte(prefix)) || !bytes.HasSuffix(after, []byte(suffix)) {
		t.Fatal("outside owned insertion/replacement bytes changed")
	}
	if bytes.Count(after, []byte(inside)) != 1 {
		t.Fatal("owned comment lost or duplicated")
	}
	inspection, err := service.Inspect(context.Background(), PlatformID)
	if err != nil {
		t.Fatal(err)
	}
	view := inspection.View()
	if view.Presence != app.PlatformPresencePresent || view.EndpointVisibility != app.PlatformEndpointVisible {
		t.Fatal("platform is not present visible")
	}
	inspected, err := mustAdapter(t, home).Inspect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	snapshot, ok := inspected.Snapshot()
	if !ok || len(snapshot.Providers) != 1 || snapshot.Providers[0].BaseURL != canonicalBaseURL() || snapshot.Providers[0].Type != "chat_completions" || snapshot.Providers[0].DefaultModel != "" {
		t.Fatal("owned provider fields differ")
	}
	key := mustGatewayKey(t, applyKeySentinel)
	defer key.Dispose()
	assertCanonicalProviderUsesKey(t, after, configYAML, key)
	beforeInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	second, err := service.Reconcile(context.Background(), PlatformID, app.PlatformDesiredConnected)
	if err != nil {
		t.Fatal(err)
	}
	final := mustReadFile(t, path)
	afterInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if second.Status != app.PlatformApplyNoOp || !bytes.Equal(after, final) || !beforeInfo.ModTime().Equal(afterInfo.ModTime()) {
		t.Fatal("idempotent reconcile mutated config")
	}
	return path
}

func TestHermes0222TemplateSetupRepair(t *testing.T) {
	for _, repair := range []bool{false, true} {
		for _, nl := range []string{"\n", "\r\n"} {
			name := "setup"
			if repair {
				name = "repair"
			}
			if nl == "\r\n" {
				name += "_CRLF"
			}
			t.Run(name, func(t *testing.T) { exerciseTemplateReconcile(t, t.TempDir(), nl, repair) })
		}
	}
}

func exerciseFreshTemplateSetup(t *testing.T, home, nl string) string {
	t.Helper()
	raw := bytes.ReplaceAll(hermes0222Template(t), []byte("\n"), []byte(nl))
	path := writeHermesConfig(t, home, "config.yaml", string(raw))
	service := templatePlatformService(t, home)
	result, err := service.Reconcile(context.Background(), PlatformID, app.PlatformDesiredConnected)
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != app.PlatformApplyChanged {
		t.Fatal("fresh setup did not change config")
	}
	after := mustReadFile(t, path)
	if !bytes.HasPrefix(after, raw) {
		t.Fatal("fresh setup changed original template bytes")
	}
	inspection, err := service.Inspect(context.Background(), PlatformID)
	if err != nil {
		t.Fatal(err)
	}
	if inspection.View().Presence != app.PlatformPresencePresent || inspection.View().EndpointVisibility != app.PlatformEndpointVisible {
		t.Fatal("fresh setup not present visible")
	}
	second, err := service.Reconcile(context.Background(), PlatformID, app.PlatformDesiredConnected)
	if err != nil {
		t.Fatal(err)
	}
	if second.Status != app.PlatformApplyNoOp || !bytes.Equal(after, mustReadFile(t, path)) {
		t.Fatal("fresh setup not idempotent")
	}
	return path
}

func TestHermes0222TemplateFreshSetup(t *testing.T) {
	for _, tc := range []struct{ name, nl string }{{"LF", "\n"}, {"CRLF", "\r\n"}} {
		t.Run(tc.name, func(t *testing.T) { exerciseFreshTemplateSetup(t, t.TempDir(), tc.nl) })
	}
}
