//go:build hermes_e2e && linux

package hermes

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
const bubblewrapInnerMarker = "W8RO_HERMES_BUBBLEWRAP_INNER"

const bubblewrapGatewayAddress = "127.0.0.1:8765"

func TestHermesBubblewrapConnectedLifecycle(t *testing.T) {
	if os.Getenv(bubblewrapInnerMarker) != "1" {
		hermesBubblewrapOuter(t)
		return
	}
	runHermesConnectedLifecycle(t)
}

// hermesBubblewrapOuter re-executes this test binary inside bubblewrap.
func hermesBubblewrapOuter(t *testing.T) {
	t.Helper()
	bwrap, err := exec.LookPath("bwrap")
	if err != nil {
		t.Fatalf(
			"bubblewrap is required for the Linux pinned client leg: %v",
			err,
		)
	}
	client := os.Getenv("W8RO_HERMES_BINARY")
	if client == "" {
		client, err = exec.LookPath("hermes")
		if err != nil {
			t.Fatalf("pinned hermes client is required: %v", err)
		}
	}
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}
	bwrapFixture := filepath.Join(root, ".testhome-bwrap")
	for _, directory := range []string{
		bwrapFixture,
		filepath.Join(bwrapFixture, "home"),
		filepath.Join(bwrapFixture, "tmp"),
	} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	const innerRoot = "/hermes-bwrap"
	arguments := []string{
		"--unshare-all",
		"--die-with-parent",
		"--ro-bind", "/usr", "/usr",
		"--ro-bind", "/bin", "/bin",
		"--ro-bind", "/etc", "/etc",
		"--dev", "/dev",
		"--proc", "/proc",
		"--tmpfs", "/tmp",
		"--bind", root, innerRoot,
		"--ro-bind", binary, binary,
	}
	for _, bindRoot := range bubblewrapBindRoots(t, client) {
		arguments = append(arguments, "--ro-bind", bindRoot, bindRoot)
	}
	arguments = append(arguments,
		"--chdir", innerRoot,
		"--setenv", "HOME", innerRoot+"/.testhome-bwrap/home",
		"--setenv", "TMPDIR", innerRoot+"/.testhome-bwrap/tmp",
		"--unsetenv", "W8RO_TEST_REAL_HOME",
		"--unsetenv", "W8RO_TEST_HOME_GUARDED",
		"--unsetenv", "W8RO_TEST_HOME_KERNEL",
		"--setenv", "PATH", bubblewrapSandboxPath(client),
		"--setenv", "PYTHONDONTWRITEBYTECODE", "1",
		"--setenv", bubblewrapInnerMarker, "1",
		"--setenv", "W8RO_HERMES_BINARY", client,
		binary,
		"-test.run", "^TestHermesBubblewrapConnectedLifecycle$",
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

// startSentinelGateway serves the loopback-only fake gateway the sandboxed
// client can reach.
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

// bubblewrapKeyCoordinator supplies a process-local gateway key to the
// production port so the connected lifecycle can run without durable state.
type bubblewrapKeyCoordinator struct {
	key *app.PlatformGatewayKey
}

func (coordinator *bubblewrapKeyCoordinator) WithGatewayKey(
	_ context.Context,
	_ string,
	validate func(*app.PlatformGatewayKey) error,
	generate func() (*app.PlatformGatewayKey, error),
	apply func(*app.PlatformGatewayKey, app.PlatformCredentialAction) error,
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
	if err := apply(coordinator.key, action); err != nil {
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

func runHermesConnectedLifecycle(t *testing.T) {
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
		external, err := client.Get("https://github.com")
		if err == nil {
			_ = external.Body.Close()
			t.Fatal("external egress is reachable inside the isolated netns")
		}
	})

	t.Run("pinned client version", func(t *testing.T) {
		output, err := exec.Command("hermes", "--version").Output()
		if err != nil {
			t.Fatalf("pinned client version: %v", err)
		}
		version := string(output)
		if !strings.Contains(version, "Hermes Agent v0.21.0 (2026.8.31)") {
			t.Fatalf("pinned client version = %q", version)
		}
		t.Logf("pinned_client_version=%q", strings.TrimSpace(version))
	})

	home := os.Getenv("HOME")
	original := []byte(`model:
  default: "SENTINEL_BUBBLEWRAP_SOURCE"
providers:
  sibling:
    api: "https://sentinel.invalid/v1"
    api_key: "SENTINEL_BUBBLEWRAP_UNRELATED_KEY"
    transport: "chat_completions"
`)
	configPath := writeHermesConfig(t, home, "config.yaml", string(original))
	if _, err := os.Stat(configPath); err != nil {
		t.Fatal(err)
	}
	soulPath := filepath.Join(home, ".hermes", "SOUL.md")
	originalSoul := []byte("SENTINEL_BUBBLEWRAP_SOUL\n")
	if err := os.WriteFile(soulPath, originalSoul, 0o600); err != nil {
		t.Fatal(err)
	}

	port, err := newPlatformPort(mustAdapter(t, home))
	if err != nil {
		t.Fatal(err)
	}
	coordinator := &bubblewrapKeyCoordinator{
		key: mustGatewayKey(t, "SENTINEL_BUBBLEWRAP_GATEWAY_KEY"),
	}

	t.Run("connected lifecycle with pinned client", func(t *testing.T) {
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
		soul, err := os.ReadFile(soulPath)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(soul, originalSoul) {
			t.Fatalf(
				"connected apply mutated SOUL (bytes=%d, want %d)",
				len(soul),
				len(originalSoul),
			)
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

}
