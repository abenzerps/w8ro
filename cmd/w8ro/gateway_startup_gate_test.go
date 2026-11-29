package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/config"
	"github.com/abenzerps/w8ro/internal/gateway"
	"github.com/abenzerps/w8ro/internal/providers"
)

// refusingRoundTripper fails the test if startup validation reaches the network.
type refusingRoundTripper struct {
	t *testing.T
}

func (transport *refusingRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	transport.t.Fatal("startup validation allowed an upstream call")
	return nil, errors.New("unreachable")
}

// refusingServerFactory fails the test if startup validation reaches the serving chain.
func refusingServerFactory(t *testing.T) gatewayServerFactory {
	return func(
		gateway.GatewayCredentialProvider,
		gateway.ActiveAccountAccessor,
		gateway.AccountActivator,
		gateway.HostModelResolver,
		gateway.ModelListResolver,
		gateway.ChatExecution,
	) (*gateway.Server, error) {
		t.Fatal("startup validation allowed the serving chain to be built")
		return nil, errors.New("unreachable")
	}
}

// stubStartupClassification binds a closure to the composition seam and counts the
// calls the composition made.
func stubStartupClassification(err error, calls *int) startupClassification {
	return func(ctx context.Context) error {
		*calls++
		if ctx == nil {
			return errors.New("missing context")
		}
		return err
	}
}

func gateTestClock() func() time.Time {
	return func() time.Time { return time.Date(2026, 7, 27, 10, 0, 0, 0, time.UTC) }
}

func gateCompositionInput(
	t *testing.T,
	home string,
	validation startupClassification,
) gatewayCompositionInput {
	t.Helper()
	profiles := gatewayHarnessProfiles(t)
	t.Cleanup(profiles.Dispose)
	return gatewayCompositionInput{
		ctx:                  context.Background(),
		home:                 home,
		profiles:             profiles,
		roundTripper:         &refusingRoundTripper{t: t},
		manifestRoundTripper: &refusingRoundTripper{t: t},
		entropy:              strings.NewReader(strings.Repeat("E", 4096)),
		clock:                gateTestClock(),
		serverFactory:        refusingServerFactory(t),
		startupGate:          validation,
		// Client presentation may write under the state root later in composition,
		// so an unchanged directory proves validation refused before that stage.
		clientPresentation:        true,
		clientPresentationWaitFn:  waitGatewayClientPresentationInterval,
		clientPresentationFactory: providers.Assemble,
	}
}

func TestGatewayCompositionStopsAtUnsupportedState(t *testing.T) {
	home := gatewayHarnessHome(t)
	seedGatewayHarnessStateAndCatalog(t, home, true)
	before := gateDirectorySnapshot(t, filepath.Join(home, config.StateDirName))
	calls := 0

	runtime, err := composeGatewayServe(gateCompositionInput(
		t,
		home,
		stubStartupClassification(errUnsupportedState, &calls),
	))
	if runtime != nil {
		runtime.dispose()
		t.Fatal("a refused composition returned a serving runtime")
	}
	if !errors.Is(err, errUnsupportedState) {
		t.Fatalf("error = %v, want unsupported state", err)
	}
	if errors.Is(err, errGatewayComposition) {
		t.Fatal("unsupported state collapsed into a generic composition error")
	}
	if calls != 1 {
		t.Fatalf("validation calls = %d", calls)
	}
	if after := gateDirectorySnapshot(t, filepath.Join(home, config.StateDirName)); after != before {
		t.Fatal("a refused composition mutated the durable documents")
	}
}

func TestGatewayCompositionContinuesWithValidPersonalStateAndCatalog(t *testing.T) {
	home := gatewayHarnessHome(t)
	seedGatewayHarnessStateAndCatalog(t, home, true)
	input := gateCompositionInput(t, home, nil)
	input.serverFactory = newGatewayHarnessListener().newServer

	runtime, err := composeGatewayServe(input)
	if err != nil {
		t.Fatalf("valid Personal composition failed: %v", err)
	}
	if runtime == nil {
		t.Fatal("valid Personal composition returned no runtime")
	}
	runtime.dispose()
}

func TestPersonalOnlyStartupValidationTreatsMissingStateAndCatalogAsClean(t *testing.T) {
	home := gatewayHarnessHome(t)
	root := filepath.Join(home, config.StateDirName)
	validation, err := productionStartupValidation(home)
	if err != nil {
		t.Fatal(err)
	}
	if err := validation(context.Background()); err != nil {
		t.Fatalf("fresh install validation failed: %v", err)
	}
	if _, err := os.Lstat(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("fresh install validation created or changed the state root: %v", err)
	}
}

func TestPersonalOnlyStartupValidationRejectsUnsupportedDurableState(t *testing.T) {
	for _, test := range []struct {
		name    string
		prepare func(t *testing.T, home string)
	}{
		{
			name: "unsupported state account",
			prepare: func(t *testing.T, home string) {
				seedGatewayHarnessStateAndCatalog(t, home, true)
				replaceGatePersonalKind(t, filepath.Join(
					home,
					config.StateDirName,
					config.StateFileName,
				))
			},
		},
		{
			name: "orphan unsupported catalog owner",
			prepare: func(t *testing.T, home string) {
				seedGatewayHarnessStateAndCatalog(t, home, true)
				replaceGatePersonalKind(t, filepath.Join(
					home,
					config.StateDirName,
					config.CatalogFileName,
				))
			},
		},
		{
			name: "corrupt state document",
			prepare: func(t *testing.T, home string) {
				root := filepath.Join(home, config.StateDirName)
				if err := os.Mkdir(root, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(
					filepath.Join(root, config.StateFileName),
					[]byte(`{"schema_version": 1,`),
					0o600,
				); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "unsafe state target",
			prepare: func(t *testing.T, home string) {
				seedGatewayHarnessStateAndCatalog(t, home, true)
				if err := os.Chmod(
					filepath.Join(home, config.StateDirName, config.StateFileName),
					0o640,
				); err != nil {
					t.Fatal(err)
				}
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			home := gatewayHarnessHome(t)
			test.prepare(t, home)
			root := filepath.Join(home, config.StateDirName)
			before := gateDirectorySnapshot(t, root)

			runtime, err := composeGatewayServe(gateCompositionInput(t, home, nil))
			if runtime != nil {
				runtime.dispose()
				t.Fatal("a refused composition returned a serving runtime")
			}
			if !errors.Is(err, errUnsupportedState) {
				t.Fatalf("error = %v, want unsupported state", err)
			}
			if after := gateDirectorySnapshot(t, root); after != before {
				t.Fatal("a refused composition mutated the state directory")
			}
		})
	}
}

func replaceGatePersonalKind(t *testing.T, path string) {
	t.Helper()
	document, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	personal := []byte(`"account_kind": "personal"`)
	unsupported := []byte(`"account_kind": "business"`)
	if bytes.Count(document, personal) != 1 {
		t.Fatalf("fixture at %s has unexpected Personal kind count", filepath.Base(path))
	}
	document = bytes.Replace(document, personal, unsupported, 1)
	if err := os.WriteFile(path, document, 0o600); err != nil {
		t.Fatal(err)
	}
}

func gateDirectorySnapshot(t *testing.T, root string) string {
	t.Helper()
	rootInfo, err := os.Lstat(root)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	var builder strings.Builder
	builder.WriteString("root|")
	appendGateFileMetadata(&builder, rootInfo)
	builder.WriteString("\n")
	for _, entry := range entries {
		path := filepath.Join(root, entry.Name())
		info, statErr := os.Lstat(path)
		if statErr != nil {
			t.Fatal(statErr)
		}
		builder.WriteString(entry.Name())
		builder.WriteString("|")
		appendGateFileMetadata(&builder, info)
		builder.WriteString("|")
		if info.Mode().IsRegular() {
			data, readErr := os.ReadFile(path)
			if readErr != nil {
				t.Fatal(readErr)
			}
			builder.Write(data)
		}
		builder.WriteString("\n")
	}
	return builder.String()
}

func appendGateFileMetadata(builder *strings.Builder, info os.FileInfo) {
	builder.WriteString(info.Mode().String())
	builder.WriteString("|")
	builder.WriteString(strconv.FormatInt(info.Size(), 10))
	builder.WriteString("|")
	builder.WriteString(strconv.FormatInt(info.ModTime().UnixNano(), 10))
}

func TestGatewayCommandSurfacesUnsupportedState(t *testing.T) {
	const privateSentinel = "SENTINEL_PRIVATE_UNSUPPORTED_DETAIL"
	for _, test := range []struct {
		name       string
		err        error
		wantStderr string
	}{
		{
			name:       "unsupported durable state",
			err:        errUnsupportedState,
			wantStderr: unsupportedStateText,
		},
		{
			name:       "wrapped unsupported durable state",
			err:        errors.Join(errUnsupportedState, errors.New(privateSentinel)),
			wantStderr: unsupportedStateText,
		},
		{
			name:       "generic composition failure",
			err:        errGatewayComposition,
			wantStderr: "w8ro: runtime_unavailable\n",
		},
		{
			name:       "unclassified failure",
			err:        errors.New("sentinel_composition_failure"),
			wantStderr: "w8ro: runtime_unavailable\n",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			service := &gatewayCLIFakeService{}
			composer := &gatewayCLIFakeComposer{service: service, err: test.err}
			var stdout, stderr bytes.Buffer

			exitCode := runGatewayCLICommand(
				[]string{"serve"},
				&stdout,
				&stderr,
				composer,
			)
			if exitCode != 1 || stdout.Len() != 0 {
				t.Fatalf("result = %d/%q/%q", exitCode, stdout.String(), stderr.String())
			}
			if stderr.String() != test.wantStderr {
				t.Fatalf("stderr = %q, want %q", stderr.String(), test.wantStderr)
			}
			if strings.Contains(stderr.String(), privateSentinel) {
				t.Fatal("private startup detail leaked")
			}
			if composer.calls != 1 || service.calls != 0 {
				t.Fatalf("compose calls = %d serve calls = %d", composer.calls, service.calls)
			}
		})
	}
}
