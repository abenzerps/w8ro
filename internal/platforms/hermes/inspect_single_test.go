package hermes

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
)

func TestInspectSingleConfigPreservesProjectionAndDefectivePolicy(t *testing.T) {
	for _, source := range []ProviderSource{ProviderSourceYAML, ProviderSourceJSON} {
		for _, defective := range []bool{false, true} {
			for _, allow := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/defective_%t/allow_%t", source, defective, allow), func(t *testing.T) {
					home := t.TempDir()
					raw := "providers:\n  w8ro.com:\n    api_key: " + applyKeySentinel + "\n"
					if !defective {
						raw += "    api: http://127.0.0.1:8765/v1\n    transport: chat_completions\n    default_model: SENTINEL_MODEL\n"
					}
					if source == ProviderSourceJSON {
						raw = `{"providers":{"w8ro.com":{"api_key":"` + applyKeySentinel + `"}}}`
						if !defective {
							raw = strings.TrimSuffix(jsonCredentialShapes(`"` + applyKeySentinel + `"`)[0], "}}}") + `,"default_model":"SENTINEL_MODEL"}}}`
						}
					}
					path := writeHermesConfig(t, home, string(source), raw)
					result, err := mustAdapter(t, home).inspectConfig(context.Background(), allow)
					if defective && !allow {
						assertCode(t, err, CodeInvalid)
						if result.Presence() != "" {
							t.Fatal("failed projection returned a partial result")
						}
						return
					}
					if err != nil {
						t.Fatal(err)
					}
					snapshot, ok := result.Snapshot()
					visibility := EndpointVisible
					if defective {
						visibility = EndpointMisconfigured
					}
					if !ok || result.Presence() != PresencePresent || snapshot.Dual || snapshot.ConfigPath != path || snapshot.RawSHA256 != sha256.Sum256([]byte(raw)) || snapshot.EndpointVisibility != visibility || snapshot.HostFallback != HostFallbackNoBypass {
						t.Fatalf("single config result: %+v", snapshot)
					}
					if !defective && (len(snapshot.Providers) != 1 || snapshot.Providers[0] != (ProviderSnapshot{ID: CustomEndpointName, Type: "chat_completions", BaseURL: canonicalBaseURL(), DefaultModel: "SENTINEL_MODEL", Source: source})) {
						t.Fatalf("single provider snapshot: %+v", snapshot.Providers)
					}
					if strings.Contains(fmt.Sprintf("%+v %+v", result, snapshot), applyKeySentinel) || !bytes.Equal(mustReadFile(t, path), []byte(raw)) {
						t.Fatal("inspection leaked a credential or changed the config")
					}
				})
			}
		}
	}
}

func TestInspectSingleConfigReadFailuresReturnNoPartialResult(t *testing.T) {
	for _, name := range []string{"config.yaml", "config.json"} {
		for _, failure := range []string{"oversize", "corrupt", "disappeared_after_discovery"} {
			t.Run(name+"/"+failure, func(t *testing.T) {
				home := t.TempDir()
				path := writeHermesConfig(t, home, name, "\xffSENTINEL_INVALID_UTF8")
				adapter := mustAdapter(t, home)
				code := CodeInvalid
				if failure == "oversize" {
					if err := os.Truncate(path, maxConfigBytes+1); err != nil {
						t.Fatal(err)
					}
					code = CodeTooLarge
				}
				if failure == "disappeared_after_discovery" {
					adapter.lstatFn = func(target string) (os.FileInfo, error) {
						info, err := os.Lstat(target)
						if target == path {
							if err := os.Remove(path); err != nil {
								t.Fatal(err)
							}
						}
						return info, err
					}
					code = CodeUnavailable
				}
				result, err := adapter.inspectConfig(context.Background(), false)
				assertCode(t, err, code)
				if result.Presence() != "" || strings.Contains(err.Error(), "SENTINEL") || strings.Contains(err.Error(), home) {
					t.Fatal("read failure retained a partial result or private source")
				}
			})
		}
	}
}

type capturedConfigRead struct {
	buffer []byte
	err    error
	cancel context.CancelFunc
}

func (r *capturedConfigRead) Read(buffer []byte) (int, error) {
	n := copy(buffer, "SENTINEL_MUTABLE_CONFIG_BYTES")
	r.buffer = buffer[:n]
	if r.cancel != nil {
		r.cancel()
	}
	return n, r.err
}

func TestBoundedConfigReadClearsBufferOnReadFailureAndCancellation(t *testing.T) {
	for _, failure := range []string{"read_error", "canceled"} {
		t.Run(failure, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			reader := &capturedConfigRead{err: io.EOF}
			if failure == "read_error" {
				reader.err = errors.New("SENTINEL_READ_ERROR")
			} else {
				reader.cancel = cancel
			}
			raw, err := readBoundedContent(ctx, reader, 32)
			if failure == "read_error" {
				assertCode(t, err, CodeUnavailable)
			} else if !errors.Is(err, context.Canceled) {
				t.Fatalf("cancellation error: %v", err)
			}
			if raw != nil || len(reader.buffer) == 0 || !bytes.Equal(reader.buffer, make([]byte, len(reader.buffer))) {
				t.Fatal("rejected config bytes were not cleared")
			}
		})
	}
}

func TestInspectSingleFileUsesCanonicalVisibilityAndMatchesConnectionHealth(t *testing.T) {
	t.Parallel()

	key := mustGatewayKey(t, applyKeySentinel)
	t.Cleanup(key.Dispose)
	coord := templateCredentialCoordinator{key: key}

	for _, name := range []string{"config.yaml", "config.json"} {
		for _, tc := range []struct {
			caseName string
			api      string
			kind     string
			omitType bool
			wantVis  EndpointVisibility
		}{
			{caseName: "canonical", api: canonicalBaseURL(), kind: DesiredProviderType, wantVis: EndpointVisible},
			{caseName: "type_openai", api: canonicalBaseURL(), kind: "openai", wantVis: EndpointMisconfigured},
			{caseName: "type_openai_compatible", api: canonicalBaseURL(), kind: "openai-compatible", wantVis: EndpointMisconfigured},
			{caseName: "empty_type", api: canonicalBaseURL(), omitType: true, wantVis: EndpointMisconfigured},
			{caseName: "trailing_slash", api: canonicalBaseURL() + "/", kind: DesiredProviderType, wantVis: EndpointMisconfigured},
		} {
			t.Run(name+"/"+tc.caseName, func(t *testing.T) {
				home := t.TempDir()
				var raw string
				if name == "config.yaml" {
					raw = "providers:\n  w8ro.com:\n    api: \"" + tc.api + "\"\n    api_key: \"" + applyKeySentinel + "\"\n"
					if !tc.omitType {
						raw += "    transport: \"" + tc.kind + "\"\n"
					}
				} else {
					raw = `{"providers":{"w8ro.com":{"api":"` + tc.api + `","api_key":"` + applyKeySentinel + `"`
					if !tc.omitType {
						raw += `,"transport":"` + tc.kind + `"`
					}
					raw += "}}}\n"
				}
				writeHermesConfig(t, home, name, raw)

				adapter := mustAdapter(t, home)
				inspected, err := adapter.Inspect(context.Background())
				if err != nil {
					t.Fatalf("Inspect() error = %v", err)
				}
				snapshot, ok := inspected.Snapshot()
				if !ok || snapshot.Dual || snapshot.EndpointVisibility != tc.wantVis {
					t.Fatalf("raw Inspect visibility = %q (dual=%t), want %q", snapshot.EndpointVisibility, snapshot.Dual, tc.wantVis)
				}

				port := &platformPort{adapter: adapter}
				conn, err := port.InspectConnection(context.Background(), coord)
				if err != nil {
					t.Fatalf("InspectConnection() error = %v", err)
				}
				view := conn.View()
				if view.EndpointVisibility != app.PlatformEndpointVisibility(tc.wantVis) {
					t.Fatalf("InspectConnection visibility = %q, want %q", view.EndpointVisibility, tc.wantVis)
				}
				if tc.wantVis == EndpointVisible {
					if view.ConnectionIssue != "" || view.ModelList != app.PlatformModelListUnavailable {
						t.Fatalf("canonical single config health = %+v", view)
					}
				} else if view.ConnectionIssue != app.PlatformIssueConfigInvalid || view.ModelList != app.PlatformModelListBlocked {
					t.Fatalf("non-canonical single config health = %+v", view)
				}
			})
		}
	}
}

func TestHermesCanonicalApplyRemainsVisibleWithAndWithoutCatalog(t *testing.T) {
	t.Parallel()

	key := mustGatewayKey(t, applyKeySentinel)
	t.Cleanup(key.Dispose)
	coord := templateCredentialCoordinator{key: key}
	catalogModels := []ModelDescriptor{{ID: "google-gemini/gemini-2.5-flash", ImageInput: true}}

	for _, layout := range []string{"single_yaml", "single_json", "dual"} {
		t.Run(layout, func(t *testing.T) {
			home := t.TempDir()
			if layout == "single_yaml" || layout == "dual" {
				writeHermesConfig(t, home, "config.yaml", "providers: {}\n")
			}
			if layout == "single_json" || layout == "dual" {
				writeHermesConfig(t, home, "config.json", `{"providers":{}}`+"\n")
			}
			adapter := mustAdapter(t, home)
			port := &platformPort{adapter: adapter}
			inspected, err := port.Inspect(context.Background())
			if err != nil {
				t.Fatalf("initial Inspect() error = %v", err)
			}
			planned, err := port.Plan(inspected, app.PlatformDesiredConnected)
			if err != nil {
				t.Fatalf("Plan() error = %v", err)
			}
			applied, err := port.Apply(context.Background(), planned, coord)
			if err != nil || applied.EndpointVisibility != app.PlatformEndpointVisible {
				t.Fatalf("Apply() = %+v, err = %v", applied, err)
			}

			rawInspected, err := adapter.Inspect(context.Background())
			if err != nil {
				t.Fatalf("post-apply raw Inspect() error = %v", err)
			}
			snapshot, ok := rawInspected.Snapshot()
			if !ok || snapshot.EndpointVisibility != EndpointVisible || snapshot.Dual != (layout == "dual") {
				t.Fatalf("post-apply raw snapshot = %+v", snapshot)
			}

			for _, withCatalog := range []bool{false, true} {
				var resolve func(context.Context) (ModelSnapshot, error)
				wantModels := app.PlatformModelListUnavailable
				if withCatalog {
					resolve = func(context.Context) (ModelSnapshot, error) {
						return ModelSnapshot{Available: true, Models: catalogModels}, nil
					}
					wantModels = app.PlatformModelListPending
				}
				connPort := &platformPort{adapter: adapter, resolveModels: resolve}
				conn, err := connPort.InspectConnection(context.Background(), coord)
				if err != nil {
					t.Fatalf("InspectConnection(catalog=%t) error = %v", withCatalog, err)
				}
				view := conn.View()
				if view.EndpointVisibility != app.PlatformEndpointVisible || view.ConnectionIssue != "" || view.ModelList != wantModels {
					t.Fatalf("InspectConnection(catalog=%t) = %+v, want visible/models=%s", withCatalog, view, wantModels)
				}
			}
		})
	}
}
