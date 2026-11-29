//go:build openclaw_e2e && linux

package openclaw

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
)

// bubblewrapInnerMarker distinguishes the outer launcher from the sandboxed
// run. The whole harness body executes inside one isolated netns so the pinned
// real client only sees the task root and the sentinel loopback gateway.
const bubblewrapInnerMarker = "W8RO_OPENCLAW_BUBBLEWRAP_INNER"

const bubblewrapGatewayAddress = "127.0.0.1:8765"

func TestOpenClawBubblewrapConnectedLifecycle(t *testing.T) {
	if os.Getenv(bubblewrapInnerMarker) != "1" {
		openClawBubblewrapOuter(t)
		return
	}
	runOpenClawConnectedLifecycle(t)
}

// openClawBubblewrapOuter re-executes this test binary inside bubblewrap.
func openClawBubblewrapOuter(t *testing.T) {
	t.Helper()
	bwrap, err := exec.LookPath("bwrap")
	if err != nil {
		t.Fatalf(
			"bubblewrap is required for the Linux pinned client leg: %v",
			err,
		)
	}
	client := os.Getenv("W8RO_OPENCLAW_BINARY")
	if client == "" {
		client, err = exec.LookPath("openclaw")
		if err != nil {
			t.Fatalf("pinned openclaw client is required: %v", err)
		}
	}
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	for _, directory := range []string{
		filepath.Join(root, "home"),
		filepath.Join(root, "tmp"),
	} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	arguments := []string{
		"--unshare-all",
		"--die-with-parent",
		"--ro-bind", "/usr", "/usr",
		"--ro-bind", "/bin", "/bin",
		"--ro-bind", "/etc", "/etc",
		"--dev", "/dev",
		"--proc", "/proc",
		"--tmpfs", "/tmp",
		"--bind", root, root,
		"--ro-bind", binary, binary,
	}
	for _, bindRoot := range bubblewrapBindRoots(t, client) {
		arguments = append(arguments, "--ro-bind", bindRoot, bindRoot)
	}
	arguments = append(arguments,
		"--chdir", root,
		"--setenv", "HOME", filepath.Join(root, "home"),
		"--setenv", "TMPDIR", filepath.Join(root, "tmp"),
		"--setenv", "PATH", bubblewrapSandboxPath(client),
		"--setenv", bubblewrapInnerMarker, "1",
		"--setenv", "W8RO_OPENCLAW_BINARY", client,
		binary,
		"-test.run", "^TestOpenClawBubblewrapConnectedLifecycle$",
		"-test.v",
	)
	if _, statErr := os.Stat("/lib"); statErr == nil {
		arguments = append(
			[]string{"--ro-bind", "/lib", "/lib"},
			arguments...,
		)
	}
	if _, statErr := os.Stat("/lib64"); statErr == nil {
		arguments = append(
			[]string{"--ro-bind", "/lib64", "/lib64"},
			arguments...,
		)
	}
	command := exec.Command(bwrap, arguments...)
	var output bytes.Buffer
	command.Stdout = &output
	command.Stderr = &output
	if err := command.Run(); err != nil {
		t.Fatalf("sandboxed pinned client leg failed: %v\n%s", err, output.String())
	}
}

// bubblewrapSandboxPath builds the in-sandbox PATH: the pinned client plus
// the extra entries the operator names through W8RO_BUBBLEWRAP_PATH (for
// example the pinned Node runtime the npm shim needs).
func bubblewrapSandboxPath(client string) string {
	entries := []string{filepath.Dir(client)}
	if extra := os.Getenv("W8RO_BUBBLEWRAP_PATH"); extra != "" {
		for _, entry := range filepath.SplitList(extra) {
			if entry != "" {
				entries = append(entries, entry)
			}
		}
	}
	entries = append(entries, "/usr/bin", "/bin")
	return strings.Join(entries, ":")
}

// newSentinelGatewayKey builds an explicit sentinel gateway key so no
// production-generated credential ever reaches a sandboxed run.
func newSentinelGatewayKey(t *testing.T, value string) *app.PlatformGatewayKey {
	t.Helper()
	key, err := app.NewPlatformGatewayKey([]byte(value))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(key.Dispose)
	return key
}

// bubblewrapKeyCoordinator keeps one process-local gateway key and reuses it
// whenever the port validates it, which is the durable-coordinator reuse
// semantics the idempotency check needs.
type bubblewrapKeyCoordinator struct {
	key *app.PlatformGatewayKey
}

func (coordinator *bubblewrapKeyCoordinator) WithGatewayKey(
	_ context.Context,
	_ string,
	validate func(*app.PlatformGatewayKey) error,
	generate func() (*app.PlatformGatewayKey, error),
	use func(*app.PlatformGatewayKey, app.PlatformCredentialAction) error,
) (app.PlatformCredentialAction, error) {
	action := app.PlatformCredentialReused
	if coordinator.key == nil || validate(coordinator.key) != nil {
		key, err := generate()
		if err != nil {
			return "", err
		}
		coordinator.key = key
		action = app.PlatformCredentialGenerated
	}
	if err := use(coordinator.key, action); err != nil {
		return "", err
	}
	return action, nil
}

func (coordinator *bubblewrapKeyCoordinator) RemoveGatewayKeyAfter(
	_ context.Context,
	_ string,
	remove func() error,
) (app.PlatformCredentialAction, error) {
	if err := remove(); err != nil {
		return "", err
	}
	if coordinator.key != nil {
		coordinator.key.Dispose()
		coordinator.key = nil
	}
	return app.PlatformCredentialRemoved, nil
}

// bubblewrapBindRoots returns the read-only bind roots the sandbox exposes:
// the pinned client inventory named through W8RO_BUBBLEWRAP_BIND. Everything
// else outside the task root and the system runtime stays invisible.
func bubblewrapBindRoots(t *testing.T, client string) []string {
	t.Helper()
	value := os.Getenv("W8RO_BUBBLEWRAP_BIND")
	if value == "" {
		t.Fatal("W8RO_BUBBLEWRAP_BIND must name the pinned client inventory")
	}
	var roots []string
	for _, path := range filepath.SplitList(value) {
		if path == "" {
			continue
		}
		info, err := os.Stat(path)
		if err != nil || !info.IsDir() {
			t.Fatalf("bind root %q is not a directory: %v", path, err)
		}
		roots = append(roots, path)
	}
	covered := false
	for _, bindRoot := range roots {
		relative, err := filepath.Rel(bindRoot, client)
		if err == nil && relative != ".." &&
			!strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			covered = true
			break
		}
	}
	if !covered {
		t.Fatalf("pinned client %q is not inside a bind root", client)
	}
	return roots
}

// sentinelGateway serves the loopback-only fake gateway the sandboxed client
// can reach.
func startSentinelGateway(t *testing.T) {
	t.Helper()
	listener, err := net.Listen("tcp4", bubblewrapGatewayAddress)
	if err != nil {
		t.Fatalf("sentinel gateway listen: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", func(
		writer http.ResponseWriter,
		_ *http.Request,
	) {
		writer.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(
			writer,
			`{"object":"list","data":[{"id":"google-gemini/gemini-2.5-flash","object":"model"}]}`,
		)
	})
	server := &http.Server{Handler: mux}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
}

func runOpenClawConnectedLifecycle(t *testing.T) {
	startSentinelGateway(t)

	t.Run("sandbox isolation", func(t *testing.T) {
		client := &http.Client{Timeout: 5 * time.Second}
		response, err := client.Get("http://" + bubblewrapGatewayAddress + "/v1/models")
		if err != nil {
			t.Fatalf("sentinel loopback gateway is unreachable: %v", err)
		}
		_ = response.Body.Close()
		if response.StatusCode != http.StatusOK {
			t.Fatalf("sentinel loopback gateway status = %d", response.StatusCode)
		}
		egress := &http.Client{Timeout: 5 * time.Second}
		external, err := egress.Get("https://nodejs.org/dist/")
		if err == nil {
			_ = external.Body.Close()
			t.Fatal("external egress is reachable inside the isolated netns")
		}
	})

	t.Run("pinned client version", func(t *testing.T) {
		client := os.Getenv("W8RO_OPENCLAW_BINARY")
		resolved, err := exec.LookPath("openclaw")
		if err != nil {
			t.Fatalf("pinned client lookup: %v", err)
		}
		if client != "" {
			pinnedInfo, statErr := os.Stat(client)
			resolvedInfo, resolveErr := os.Stat(resolved)
			if statErr != nil || resolveErr != nil ||
				!os.SameFile(pinnedInfo, resolvedInfo) {
				t.Fatalf("validator resolves %q, want pinned %q", resolved, client)
			}
		}
		output, err := exec.Command("openclaw", "--version").Output()
		if err != nil {
			t.Fatalf("pinned client version: %v", err)
		}
		version := strings.TrimSpace(string(output))
		if !strings.HasPrefix(version, "OpenClaw 2026.7.1-2 (0790d9f") {
			t.Fatalf("pinned client version = %q", version)
		}
		t.Logf("pinned_client=%s version=%s resolved=%s", client, version, resolved)
	})

	home := os.Getenv("HOME")
	configDirectory := filepath.Join(home, ".openclaw")
	if err := os.MkdirAll(configDirectory, 0o700); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(configDirectory, configFileName)
	original := []byte(`{
  "models": {
    "mode": "merge",
    "providers": {
      "sibling": {
        "baseUrl": "https://sentinel.invalid/v1",
        "apiKey": "SENTINEL_BUBBLEWRAP_UNRELATED_KEY",
        "api": "openai-completions",
        "models": [
          {
            "id": "sentinel/sibling-model",
            "name": "Sentinel Sibling Model",
            "contextWindow": 8192
          }
        ]
      }
    }
  }
}
`)
	if err := os.WriteFile(configPath, original, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPENCLAW_CONFIG_PATH", configPath)
	t.Setenv("OPENCLAW_STATE_DIR", filepath.Join(home, ".openclaw", "state"))
	if err := os.MkdirAll(
		filepath.Join(home, ".openclaw", "state"),
		0o700,
	); err != nil {
		t.Fatal(err)
	}

	resolver := staticResolver{descriptors: []ModelDescriptor{
		{ID: "google-gemini/gemini-2.5-flash", Name: "Gemini 2.5 Flash"},
	}}
	port, err := newPlatformPort(
		configPath,
		newCLIValidator("openclaw", nil, "", nil),
		resolver,
		"http://"+bubblewrapGatewayAddress+"/v1",
	)
	if err != nil {
		t.Fatal(err)
	}
	coordinator := &bubblewrapKeyCoordinator{
		key: newSentinelGatewayKey(t, "SENTINEL_BUBBLEWRAP_GATEWAY_KEY"),
	}

	t.Run("connected lifecycle with real validator", func(t *testing.T) {
		inspection, err := port.Inspect(context.Background())
		if err != nil {
			t.Fatalf("Inspect() error = %v", err)
		}
		plan, err := port.Plan(inspection, app.PlatformDesiredConnected)
		if err != nil {
			t.Fatalf("Plan(connected) error = %v", err)
		}
		applied, err := port.Apply(context.Background(), plan, coordinator)
		if err != nil {
			t.Fatalf("Apply(connected) error = %v", err)
		}
		if applied.Status != app.PlatformApplyChanged ||
			applied.EndpointVisibility != app.PlatformEndpointVisible {
			t.Fatalf("connected apply result = %+v", applied)
		}
		connected, err := os.ReadFile(configPath)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(connected, []byte("w8ro.com")) ||
			!bytes.Contains(connected, []byte("SENTINEL_BUBBLEWRAP_UNRELATED_KEY")) {
			t.Fatalf(
				"connected config missing expected markers (bytes=%d, owned=%v, unrelated=%v)",
				len(connected),
				bytes.Contains(connected, []byte("w8ro.com")),
				bytes.Contains(connected, []byte("SENTINEL_BUBBLEWRAP_UNRELATED_KEY")),
			)
		}
		validated, err := exec.Command(
			"openclaw",
			"config",
			"validate",
			"--json",
		).Output()
		if err != nil {
			t.Fatalf("pinned validator rejected the produced config: %v", err)
		}
		if !bytes.Contains(validated, []byte(`"valid":true`)) {
			t.Fatalf("pinned validator output = %s", validated)
		}

		secondInspection, err := port.Inspect(context.Background())
		if err != nil {
			t.Fatalf("Inspect() after apply error = %v", err)
		}
		secondPlan, err := port.Plan(secondInspection, app.PlatformDesiredConnected)
		if err != nil {
			t.Fatalf("Plan(connected) after apply error = %v", err)
		}
		noOp, err := port.Apply(context.Background(), secondPlan, coordinator)
		if err != nil {
			t.Fatalf("Apply(connected) no-op error = %v", err)
		}
		if noOp.Status != app.PlatformApplyNoOp {
			t.Fatalf("idempotent apply result = %+v", noOp)
		}
		afterNoOp, err := os.ReadFile(configPath)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(connected, afterNoOp) {
			t.Fatalf(
				"idempotent apply changed bytes (before=%d, after=%d)",
				len(connected),
				len(afterNoOp),
			)
		}

		removalInspection, err := port.Inspect(context.Background())
		if err != nil {
			t.Fatalf("Inspect() before removal error = %v", err)
		}
		removalPlan, err := port.Plan(
			removalInspection,
			app.PlatformDesiredDisconnected,
		)
		if err != nil {
			t.Fatalf("Plan(disconnected) error = %v", err)
		}
		removed, err := port.Apply(context.Background(), removalPlan, coordinator)
		if err != nil {
			t.Fatalf("Apply(disconnected) error = %v", err)
		}
		if removed.Status != app.PlatformApplyChanged ||
			removed.EndpointVisibility != app.PlatformEndpointAbsent {
			t.Fatalf("disconnected apply result = %+v", removed)
		}
		final, err := os.ReadFile(configPath)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(original, final) {
			t.Fatalf(
				"scoped removal did not restore the original bytes (original=%d, final=%d)",
				len(original),
				len(final),
			)
		}
	})

	t.Run("validator dependency fails closed", func(t *testing.T) {
		if err := os.WriteFile(configPath, original, 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", "/usr/bin:/bin")
		portWithoutValidator, err := newPlatformPort(
			configPath,
			newCLIValidator("openclaw", nil, "", nil),
			resolver,
			"http://"+bubblewrapGatewayAddress+"/v1",
		)
		if err != nil {
			t.Fatal(err)
		}
		inspection, err := portWithoutValidator.Inspect(context.Background())
		if err != nil {
			t.Fatalf("Inspect() error = %v", err)
		}
		plan, err := portWithoutValidator.Plan(
			inspection,
			app.PlatformDesiredConnected,
		)
		if err != nil {
			t.Fatalf("Plan(connected) error = %v", err)
		}
		result, applyErr := portWithoutValidator.Apply(
			context.Background(),
			plan,
			coordinator,
		)
		if applyErr == nil {
			t.Fatalf("connected apply without the pinned validator unexpectedly succeeded: %+v", result)
		}
		if !strings.Contains(applyErr.Error(), "openclaw_apply_unavailable") &&
			!strings.Contains(applyErr.Error(), "openclaw_validation_unavailable") {
			t.Fatalf("validator-missing error = %v", applyErr)
		}
		untouched, err := os.ReadFile(configPath)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(original, untouched) {
			t.Fatalf(
				"validator-missing apply mutated the config (bytes=%d, want %d)",
				len(untouched),
				len(original),
			)
		}
	})

}
