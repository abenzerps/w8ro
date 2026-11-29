//go:build opencode_e2e

package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/gateway"
	"github.com/abenzerps/w8ro/internal/providers"
)

const (
	openCodeE2EVersion            = "opencode v2.1.4"
	openCodeE2ETimeout            = 120 * time.Second
	openCodeE2EServeReadyTimeout  = 20 * time.Second
	openCodeE2EServeStopTimeout   = 5 * time.Second
	openCodeE2EServeRetryInterval = 50 * time.Millisecond
)

var (
	openCodeHeaderTimeoutPattern = regexp.MustCompile(`("headerTimeout"\s*:\s*)[0-9]+`)
	openCodeBaseURLKeyPattern    = regexp.MustCompile(`("baseURL"\s*:\s*")[^"]*(")`)
)

type openCodeE2EFixture struct {
	binary       string
	realHome     string
	home         string
	projectDir   string
	configPath   string
	production   []byte
	productionID [32]byte
	gatewayAddr  string
	gatewayPort  int
	upstream     *openCodeE2EUpstream
}

func TestOpenCodeV214HermeticE2E(t *testing.T) {
	fixture := newOpenCodeE2EFixture(t)

	t.Run("models and tool continuation", func(t *testing.T) {
		defer fixture.assertProduction(t)
		runConfigDir, derived := deriveOpenCodeConfig(t, fixture.production, filepath.Join(fixture.home, "run-config"), fixture.gatewayAddr, "")
		assertDerivedOpenCodeConfig(t, fixture.production, derived, fixture.gatewayAddr, "")
		env := openCodeE2EEnv(fixture.home, runConfigDir)
		serverPort := openCodeE2EFreePort(t)
		profile := openCodeE2ESandboxProfile(fixture.realHome, fixture.home, fixture.binary, fixture.gatewayPort, serverPort)
		_ = startOpenCodeE2EServer(t, profile, fixture.binary, env, fixture.projectDir, serverPort)
		openCodeE2ESandboxSelfTest(t, profile, fixture.realHome, fixture.gatewayPort, serverPort)
		serverURL := "http://127.0.0.1:" + strconv.Itoa(serverPort)

		ctx, cancel := context.WithTimeout(context.Background(), openCodeE2ETimeout)
		defer cancel()
		stdout, stderr, _, err := runOpenCodeE2E(ctx, profile, fixture.binary, env, fixture.projectDir, "models", "--server", serverURL)
		if err != nil {
			t.Fatalf("opencode models failed: %v (stdout=%q stderr=%q)", err, stdout, stderr)
		}
		if got, want := strings.TrimSpace(stdout), "w8ro.com/"+gatewayHarnessHostModel; got != want {
			t.Fatalf("opencode models = %q, want %q", got, want)
		}

		ctx, cancel = context.WithTimeout(context.Background(), openCodeE2ETimeout)
		defer cancel()
		stdout, stderr, _, err = runOpenCodeE2E(
			ctx,
			profile,
			fixture.binary,
			env,
			fixture.projectDir,
			"run",
			"--server",
			serverURL,
			"--auto",
			"--model",
			"w8ro.com/"+gatewayHarnessHostModel,
			"List the txt files in this directory using the glob tool.",
		)
		if err != nil {
			t.Fatalf("opencode run failed: %v (stdout=%q stderr=%q)", err, stdout, stderr)
		}
		if !strings.Contains(stdout, "Done.") {
			t.Fatalf("opencode run did not complete the continuation: %q", stdout)
		}
		bodies := fixture.upstream.snapshot()
		if !openCodeBodiesContain(bodies, `"functionDeclarations"`) {
			t.Fatal("gateway did not forward tool declarations")
		}
		if !openCodeBodiesContain(bodies, `"functionResponse"`) {
			t.Fatal("gateway did not forward the tool result continuation")
		}
	})

	t.Run("owned header timeout is read", func(t *testing.T) {
		defer fixture.assertProduction(t)
		fixture.upstream.setDelay(5 * time.Second)
		timeoutConfigDir, derived := deriveOpenCodeConfig(t, fixture.production, filepath.Join(fixture.home, "timeout-config"), fixture.gatewayAddr, "1500")
		assertDerivedOpenCodeConfig(t, fixture.production, derived, fixture.gatewayAddr, "1500")
		env := openCodeE2EEnv(fixture.home, timeoutConfigDir)
		serverPort := openCodeE2EFreePort(t)
		profile := openCodeE2ESandboxProfile(fixture.realHome, fixture.home, fixture.binary, fixture.gatewayPort, serverPort)
		_ = startOpenCodeE2EServer(t, profile, fixture.binary, env, fixture.projectDir, serverPort)
		openCodeE2ESandboxSelfTest(t, profile, fixture.realHome, fixture.gatewayPort, serverPort)
		serverURL := "http://127.0.0.1:" + strconv.Itoa(serverPort)

		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		stdout, stderr, elapsed, err := runOpenCodeE2E(
			ctx,
			profile,
			fixture.binary,
			env,
			fixture.projectDir,
			"run",
			"--server",
			serverURL,
			"--auto",
			"--model",
			"w8ro.com/"+gatewayHarnessHostModel,
			"Say hi.",
		)
		if err == nil {
			t.Fatalf("opencode run unexpectedly succeeded with a shortened header timeout: stdout=%q", stdout)
		}
		if elapsed >= 30*time.Second {
			t.Fatalf("shortened header timeout did not fail fast: %s", elapsed)
		}
		if !strings.Contains(stderr, "Timed out waiting for response headers") {
			t.Fatalf("opencode did not report the header timeout: %q", stderr)
		}
		bodies := fixture.upstream.snapshot()
		if len(bodies) < 2 {
			t.Fatalf("upstream attempts = %d, want at least 2", len(bodies))
		}
	})

	fixture.assertProduction(t)
}

func (fixture *openCodeE2EFixture) assertProduction(t *testing.T) {
	t.Helper()
	unchanged, err := os.ReadFile(fixture.configPath)
	if err != nil {
		t.Fatal(err)
	}
	if sha256.Sum256(unchanged) != fixture.productionID {
		t.Fatal("production OpenCode config changed during the e2e run")
	}
	info, err := os.Stat(fixture.configPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("production OpenCode config mode = %o, want 600", info.Mode().Perm())
	}
}

func newOpenCodeE2EFixture(t *testing.T) *openCodeE2EFixture {
	t.Helper()
	if runtime.GOOS != "darwin" {
		t.Fatal("opencode_e2e requires darwin")
	}
	binary := openCodeE2EBinaryPath(t)
	realHome := openCodeE2ERealHome(t)
	home := taskOwnedGatewayHarnessHome(t)
	projectDir := filepath.Join(home, "project")
	for _, dir := range []string{
		home,
		projectDir,
		filepath.Join(home, ".config"),
		filepath.Join(home, ".local", "share"),
		filepath.Join(home, ".local", "state"),
		filepath.Join(home, ".cache"),
		filepath.Join(home, "runtime"),
		filepath.Join(home, "tmp"),
	} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(projectDir, "hello.txt"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, ".local", "state"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, ".cache"))
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(home, "runtime"))
	t.Setenv("TMPDIR", filepath.Join(home, "tmp"))
	t.Setenv("OPENCODE_CONFIG_DIR", "")
	t.Setenv("OPENCODE_CONFIG_CONTENT", "")

	verifyOpenCodeE2EVersion(t, binary, home, realHome)
	writeOpenCodeE2EFixtureConfig(t, home)
	seedGatewayHarnessStateAndCatalog(t, home, false)
	var stdout, stderr bytes.Buffer
	if code := runPlatformCommand(
		[]string{"setup", "opencode"},
		&stdout,
		&stderr,
		productionPlatformComposer{},
	); code != 0 {
		t.Fatalf("platform setup opencode exit = %d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}

	configPath := filepath.Join(home, ".config", "opencode", "opencode.jsonc")
	production, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("production OpenCode config mode = %o, want 600", info.Mode().Perm())
	}
	for _, want := range []string{
		"foreign comment",
		`"autoupdate": false`,
		`"w8ro.com"`,
		`"gemini-harness"`,
	} {
		if !bytes.Contains(production, []byte(want)) {
			t.Fatalf("production OpenCode config lacks %q", want)
		}
	}
	if len(openCodeHeaderTimeoutPattern.FindAll(production, -1)) != 1 {
		t.Fatal("production OpenCode config does not contain exactly one headerTimeout")
	}
	if !bytes.Contains(production, []byte(`"chunkTimeout":3900000`)) {
		t.Fatal("production OpenCode config lacks the owned chunk timeout")
	}

	upstream := &openCodeE2EUpstream{}
	gatewayAddr := startOpenCodeE2EGateway(t, home, upstream)

	return &openCodeE2EFixture{
		binary:       binary,
		realHome:     realHome,
		home:         home,
		projectDir:   projectDir,
		configPath:   configPath,
		production:   production,
		productionID: sha256.Sum256(production),
		gatewayAddr:  gatewayAddr,
		gatewayPort:  openCodeE2EPort(t, gatewayAddr),
		upstream:     upstream,
	}
}

func openCodeE2EBinaryPath(t *testing.T) string {
	t.Helper()
	raw := os.Getenv("W8RO_OPENCODE_BINARY")
	if raw == "" {
		t.Fatal("W8RO_OPENCODE_BINARY is required")
	}
	absolute, err := filepath.Abs(raw)
	if err != nil {
		t.Fatal(err)
	}
	absolute = filepath.Clean(absolute)
	info, err := os.Stat(absolute)
	if err != nil {
		t.Fatalf("W8RO_OPENCODE_BINARY stat: %v", err)
	}
	if info.IsDir() || info.Mode()&0o111 == 0 {
		t.Fatalf("W8RO_OPENCODE_BINARY is not an executable file: %s", absolute)
	}
	return absolute
}

func openCodeE2ERealHome(t *testing.T) string {
	t.Helper()
	raw := os.Getenv("W8RO_TEST_REAL_HOME")
	if raw == "" {
		t.Fatal("W8RO_TEST_REAL_HOME is required")
	}
	resolved, err := filepath.EvalSymlinks(raw)
	if err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(resolved) {
		t.Fatalf("W8RO_TEST_REAL_HOME is not absolute: %q", resolved)
	}
	return filepath.Clean(resolved)
}

func verifyOpenCodeE2EVersion(t *testing.T, binary string, home string, realHome string) {
	t.Helper()
	profile := openCodeE2ESandboxProfile(realHome, home, binary)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, "/usr/bin/sandbox-exec", "-p", profile, binary, "--version")
	command.Env = openCodeE2EEnv(home, filepath.Join(home, ".config"))
	command.Dir = home
	stdout := newOpenCodeE2EBuffer(4096)
	stderr := newOpenCodeE2EBuffer(4096)
	command.Stdout = stdout
	command.Stderr = stderr
	if err := command.Run(); err != nil {
		t.Fatalf("opencode --version failed: %v (stderr=%q)", err, strings.TrimSpace(stderr.String()))
	}
	if got := strings.TrimSpace(stdout.String()); got != openCodeE2EVersion {
		t.Fatalf("opencode --version = %q, want %q", got, openCodeE2EVersion)
	}
}

func writeOpenCodeE2EFixtureConfig(t *testing.T, home string) {
	t.Helper()
	directory := filepath.Join(home, ".config", "opencode")
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	content := "{\n  // foreign comment\n  \"$schema\": \"https://opencode.ai/config.json\",\n  \"autoupdate\": false\n}\n"
	if err := os.WriteFile(filepath.Join(directory, "opencode.jsonc"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func startOpenCodeE2EGateway(t *testing.T, home string, upstream http.RoundTripper) string {
	t.Helper()
	profiles := gatewayHarnessProfiles(t)
	t.Cleanup(profiles.Dispose)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	serverFactory := func(
		credentials gateway.GatewayCredentialProvider,
		accountAccessor gateway.ActiveAccountAccessor,
		accountActivator gateway.AccountActivator,
		hostModelResolver gateway.HostModelResolver,
		modelListResolver gateway.ModelListResolver,
		chatExecution gateway.ChatExecution,
	) (*gateway.Server, error) {
		return gateway.NewServer(
			credentials,
			accountAccessor,
			accountActivator,
			hostModelResolver,
			modelListResolver,
			chatExecution,
			singleIPv4Listener(listener),
		)
	}
	runtimeValue, err := composeGatewayServe(gatewayCompositionInput{
		ctx:                       context.Background(),
		home:                      home,
		profiles:                  profiles,
		roundTripper:              upstream,
		entropy:                   rand.Reader,
		clock:                     time.Now,
		serverFactory:             serverFactory,
		clientPresentationFactory: providers.Assemble,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(runtimeValue.dispose)
	t.Cleanup(runtimeValue.shutdownServer)
	if err := runtimeValue.start(); err != nil {
		t.Fatal(err)
	}
	if err := runtimeValue.markReady(); err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	waitForGatewayReady(t, &http.Client{Timeout: 3 * time.Second}, address)
	return address
}

type openCodeE2EUpstream struct {
	mu     sync.Mutex
	bodies [][]byte
	delay  time.Duration
}

func (upstream *openCodeE2EUpstream) setDelay(delay time.Duration) {
	upstream.mu.Lock()
	defer upstream.mu.Unlock()
	upstream.delay = delay
}

func (upstream *openCodeE2EUpstream) snapshot() [][]byte {
	upstream.mu.Lock()
	defer upstream.mu.Unlock()
	copied := make([][]byte, len(upstream.bodies))
	for index, body := range upstream.bodies {
		copied[index] = append([]byte(nil), body...)
	}
	return copied
}

func (upstream *openCodeE2EUpstream) RoundTrip(request *http.Request) (*http.Response, error) {
	switch {
	case strings.Contains(request.URL.Host, "oauth2.googleapis.com"):
		openCodeDrain(request)
		return openCodeE2EResponse(http.StatusOK, `{"access_token":"SENTINEL_OPENCODE_E2E_ACCESS_TOKEN","token_type":"Bearer","expires_in":3600}`, "application/json"), nil
	case strings.Contains(request.URL.Path, "loadCodeAssist"):
		openCodeDrain(request)
		return openCodeE2EResponse(http.StatusOK, `{"cloudaicompanionProject":"sentinel-opencode-e2e-project"}`, "application/json"), nil
	case strings.Contains(request.URL.Path, "fetchAvailableModels"):
		openCodeDrain(request)
		return openCodeE2EResponse(http.StatusOK, `{"models":{},"agentModelSorts":[]}`, "application/json"), nil
	case strings.Contains(request.URL.Path, "streamGenerateContent"):
		var body []byte
		var err error
		if request.Body != nil {
			body, err = io.ReadAll(io.LimitReader(request.Body, 16<<20))
		}
		if err != nil {
			return openCodeE2EResponse(http.StatusBadRequest, `{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"sentinel"}}`, "application/json"), nil
		}
		upstream.mu.Lock()
		upstream.bodies = append(upstream.bodies, append([]byte(nil), body...))
		delay := upstream.delay
		upstream.mu.Unlock()
		if delay > 0 {
			time.Sleep(delay)
		}
		var payload string
		switch {
		case bytes.Contains(body, []byte(`"functionResponse"`)):
			payload = `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"Done."}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":1,"totalTokenCount":4}}` + "\n\n"
		case bytes.Contains(body, []byte(`"functionDeclarations"`)):
			payload = `data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"glob","args":{"pattern":"*.txt"}},"thoughtSignature":"SENTINEL_OPENCODE_E2E_SIGNATURE"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":1,"totalTokenCount":4}}` + "\n\n"
		default:
			payload = `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"Test title"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":1,"totalTokenCount":4}}` + "\n\n"
		}
		return openCodeE2EResponse(http.StatusOK, payload, "text/event-stream"), nil
	default:
		return openCodeE2EResponse(http.StatusNotFound, `{"error":{"code":404,"status":"NOT_FOUND","message":"sentinel"}}`, "application/json"), nil
	}
}

func openCodeDrain(request *http.Request) {
	if request != nil && request.Body != nil {
		_, _ = io.Copy(io.Discard, request.Body)
	}
}

func openCodeE2EResponse(status int, body string, contentType string) *http.Response {
	header := make(http.Header)
	header.Set("Content-Type", contentType)
	return &http.Response{
		StatusCode: status,
		Header:     header,
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func openCodeBodiesContain(bodies [][]byte, value string) bool {
	for _, body := range bodies {
		if bytes.Contains(body, []byte(value)) {
			return true
		}
	}
	return false
}

func openCodeE2EEnv(home string, configHome string) []string {
	return []string{
		"HOME=" + home,
		"PATH=/usr/bin:/bin:/usr/sbin:/sbin",
		"TMPDIR=" + filepath.Join(home, "tmp"),
		"XDG_CONFIG_HOME=" + configHome,
		"XDG_DATA_HOME=" + filepath.Join(home, ".local", "share"),
		"XDG_STATE_HOME=" + filepath.Join(home, ".local", "state"),
		"XDG_CACHE_HOME=" + filepath.Join(home, ".cache"),
		"XDG_RUNTIME_DIR=" + filepath.Join(home, "runtime"),
		"OPENCODE_DISABLE_AUTOUPDATE=1",
		"OPENCODE_DISABLE_MODELS_FETCH=1",
		"OPENCODE_DISABLE_FREE_MODELS=1",
		"OPENCODE_DISABLE_PROJECT_CONFIG=1",
		"OPENCODE_SERVER_PASSWORD=SENTINEL_OPENCODE_E2E_SERVER_PASSWORD",
		"NO_COLOR=1",
		"TERM=dumb",
	}
}

type openCodeE2EBuffer struct {
	bytes.Buffer
	limit    int
	overflow bool
}

func newOpenCodeE2EBuffer(limit int) *openCodeE2EBuffer {
	return &openCodeE2EBuffer{limit: limit}
}

func (buffer *openCodeE2EBuffer) Write(value []byte) (int, error) {
	remaining := buffer.limit - buffer.Len()
	if remaining <= 0 {
		buffer.overflow = true
		return len(value), nil
	}
	if len(value) > remaining {
		buffer.overflow = true
		_, _ = buffer.Buffer.Write(value[:remaining])
		return len(value), nil
	}
	return buffer.Buffer.Write(value)
}

func runOpenCodeE2E(
	ctx context.Context,
	profile string,
	binary string,
	env []string,
	directory string,
	args ...string,
) (string, string, time.Duration, error) {
	command := exec.CommandContext(ctx, "/usr/bin/sandbox-exec", append([]string{"-p", profile, binary}, args...)...)
	command.Env = env
	command.Dir = directory
	stdout := newOpenCodeE2EBuffer(1 << 20)
	stderr := newOpenCodeE2EBuffer(1 << 20)
	command.Stdout = stdout
	command.Stderr = stderr
	started := time.Now()
	err := command.Run()
	elapsed := time.Since(started)
	if stdout.overflow {
		err = fmt.Errorf("opencode stdout exceeded the bounded capture")
	}
	if stderr.overflow {
		err = fmt.Errorf("opencode stderr exceeded the bounded capture")
	}
	return stdout.String(), stderr.String(), elapsed, err
}

func openCodeE2ESandboxProfile(realHome string, fixtureRoot string, binary string, ports ...int) string {
	var profile strings.Builder
	profile.WriteString("(version 1)\n(allow default)\n(deny network-outbound)\n")
	seen := make(map[int]struct{}, len(ports))
	for _, port := range ports {
		if port <= 0 {
			continue
		}
		if _, present := seen[port]; present {
			continue
		}
		seen[port] = struct{}{}
		fmt.Fprintf(&profile, "(allow network-outbound (remote ip \"localhost:%d\"))\n", port)
	}
	readException := "(require-all (subpath " + strconv.Quote(realHome) + ")"
	for _, path := range openCodeE2EBinaryPaths(binary) {
		readException += " (require-not (literal " + strconv.Quote(path) + "))"
	}
	readException += " (require-not (subpath " + strconv.Quote(fixtureRoot) + ")))"
	fmt.Fprintf(&profile, "(deny file-read-data %s)\n", readException)
	fmt.Fprintf(
		&profile,
		"(deny file-write* (require-all (subpath %s) (require-not (subpath %s))))\n",
		strconv.Quote(realHome),
		strconv.Quote(fixtureRoot),
	)
	for _, path := range openCodeE2EBinaryPaths(binary) {
		fmt.Fprintf(&profile, "(allow file-read* (literal %s))\n", strconv.Quote(path))
		fmt.Fprintf(&profile, "(allow process-exec (literal %s))\n", strconv.Quote(path))
	}
	profile.WriteString("(allow file-write* (literal \"/dev/null\"))\n")
	return profile.String()
}

func openCodeE2EPort(t *testing.T, address string) int {
	t.Helper()
	_, portText, err := net.SplitHostPort(address)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatal(err)
	}
	return port
}

func openCodeE2EFreePort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	return port
}

func openCodeE2EBinaryPaths(binary string) []string {
	paths := []string{binary}
	if resolved, err := filepath.EvalSymlinks(binary); err == nil && resolved != binary {
		paths = append(paths, resolved)
	}
	return paths
}

func openCodeE2ESandboxSelfTest(t *testing.T, profile string, realHome string, allowedPorts ...int) {
	t.Helper()
	for _, port := range allowedPorts {
		if port <= 0 {
			continue
		}
		if err := openCodeE2EProbe(profile, "/usr/bin/nc", "-z", "-G", "1", "127.0.0.1", strconv.Itoa(port)); err != nil {
			t.Fatalf("sandbox denied allowed port %d: %v", port, err)
		}
	}
	deniedListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer deniedListener.Close()
	_, deniedPort, err := net.SplitHostPort(deniedListener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	if err := openCodeE2EProbe(profile, "/usr/bin/nc", "-z", "-G", "1", "127.0.0.1", deniedPort); err == nil {
		t.Fatal("sandbox allowed a non-allowed loopback port")
	}
	if err := openCodeE2EProbe(profile, "/bin/ls", realHome); err == nil {
		t.Fatal("sandbox allowed listing the real HOME")
	}
	probe := os.Getenv("W8RO_TEST_HOME_DENIED_PROBE")
	if probe == "" {
		file, err := os.CreateTemp(realHome, ".w8ro-opencode-e2e-denied-")
		if err != nil {
			t.Fatal(err)
		}
		probe = file.Name()
		if _, err := file.WriteString("SENTINEL_OPENCODE_E2E_DENIED"); err != nil {
			_ = file.Close()
			_ = os.Remove(probe)
			t.Fatal(err)
		}
		if err := file.Chmod(0o600); err != nil {
			_ = file.Close()
			_ = os.Remove(probe)
			t.Fatal(err)
		}
		if err := file.Close(); err != nil {
			_ = os.Remove(probe)
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Remove(probe) })
	}
	if err := openCodeE2EProbe(profile, "/bin/cat", probe); err == nil {
		t.Fatalf("sandbox allowed reading a real HOME file: %s", probe)
	}
}

type openCodeE2EServer struct {
	cmd      *exec.Cmd
	cancel   context.CancelFunc
	stopOnce sync.Once
	done     chan struct{}
	waitErr  error
	stderr   *openCodeE2EBuffer
}

func startOpenCodeE2EServer(t *testing.T, profile string, binary string, env []string, directory string, port int) *openCodeE2EServer {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	command := exec.CommandContext(ctx, "/usr/bin/sandbox-exec", "-p", profile, binary, "serve", "--hostname", "127.0.0.1", "--port", strconv.Itoa(port))
	command.Env = env
	command.Dir = directory
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdout := newOpenCodeE2EBuffer(1 << 20)
	stderr := newOpenCodeE2EBuffer(1 << 20)
	command.Stdout = stdout
	command.Stderr = stderr
	server := &openCodeE2EServer{cmd: command, cancel: cancel, done: make(chan struct{}), stderr: stderr}
	if err := command.Start(); err != nil {
		cancel()
		t.Fatalf("opencode serve start failed: %v", err)
	}
	go func() {
		server.waitErr = command.Wait()
		close(server.done)
	}()
	t.Cleanup(server.stop)
	address := "127.0.0.1:" + strconv.Itoa(port)
	deadline := time.Now().Add(openCodeE2EServeReadyTimeout)
	for {
		select {
		case <-server.done:
			t.Fatalf("opencode serve exited before readiness: %v (stderr=%q)", server.waitErr, strings.TrimSpace(server.stderr.String()))
		default:
		}
		connection, err := net.DialTimeout("tcp", address, 200*time.Millisecond)
		if err == nil {
			_ = connection.Close()
			return server
		}
		if time.Now().After(deadline) {
			server.stop()
			t.Fatalf("opencode serve did not become ready on %s: stderr=%q", address, strings.TrimSpace(server.stderr.String()))
		}
		time.Sleep(openCodeE2EServeRetryInterval)
	}
}

func (server *openCodeE2EServer) stop() {
	server.stopOnce.Do(func() {
		server.cancel()
		if server.cmd.Process != nil {
			_ = syscall.Kill(-server.cmd.Process.Pid, syscall.SIGKILL)
		}
		select {
		case <-server.done:
		case <-time.After(openCodeE2EServeStopTimeout):
		}
	})
}

func openCodeE2EProbe(profile string, args ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, "/usr/bin/sandbox-exec", append([]string{"-p", profile}, args...)...)
	command.Env = []string{"PATH=/usr/bin:/bin"}
	command.Stdout = io.Discard
	stderr := newOpenCodeE2EBuffer(4096)
	command.Stderr = stderr
	if err := command.Run(); err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

func deriveOpenCodeConfig(t *testing.T, production []byte, base string, gatewayAddress string, headerTimeout string) (string, []byte) {
	t.Helper()
	if len(openCodeBaseURLKeyPattern.FindAll(production, -1)) != 1 {
		t.Fatal("production OpenCode config does not contain exactly one baseURL")
	}
	data := replaceOpenCodeBaseURL(production, "http://"+gatewayAddress+"/v1")
	if !bytes.Contains(data, []byte("http://"+gatewayAddress+"/v1")) {
		t.Fatal("derived OpenCode config does not contain the gateway endpoint")
	}
	if headerTimeout != "" {
		if len(openCodeHeaderTimeoutPattern.FindAll(data, -1)) != 1 {
			t.Fatal("production OpenCode config does not contain exactly one headerTimeout")
		}
		data = openCodeHeaderTimeoutPattern.ReplaceAll(data, []byte("${1}"+headerTimeout))
	}
	listenerDir := filepath.Join(base, "opencode")
	if err := os.MkdirAll(listenerDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(listenerDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(listenerDir, "opencode.jsonc"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	return base, data
}

func replaceOpenCodeBaseURL(data []byte, url string) []byte {
	return openCodeBaseURLKeyPattern.ReplaceAll(data, []byte("${1}"+url+"${2}"))
}

func assertDerivedOpenCodeConfig(t *testing.T, production []byte, derived []byte, gatewayAddress string, headerTimeout string) {
	t.Helper()
	restored := replaceOpenCodeBaseURL(derived, "http://127.0.0.1:8765/v1")
	if headerTimeout != "" {
		restored = openCodeHeaderTimeoutPattern.ReplaceAll(restored, []byte("${1}3900000"))
	}
	if !bytes.Equal(restored, production) {
		t.Fatal("derived OpenCode config differs from production beyond the owned endpoint and header timeout")
	}
}
