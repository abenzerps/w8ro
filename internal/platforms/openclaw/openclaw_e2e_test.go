//go:build openclaw_e2e

package openclaw

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
)

const (
	expectedOpenClawVersion = "OpenClaw 2026.7.1-2"
	correctGatewayKey       = "SENTINEL_CORRECT_OPENCLAW_KEY"
	wrongGatewayKey         = "SENTINEL_WRONG_OPENCLAW_KEY"
	sanitizedPATH           = "/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin"
)

type testBoundedBuffer struct {
	buf      bytes.Buffer
	limit    int
	overflow bool
}

func newTestBoundedBuffer(limit int) *testBoundedBuffer {
	return &testBoundedBuffer{limit: limit}
}

func (b *testBoundedBuffer) Write(p []byte) (int, error) {
	remaining := b.limit - b.buf.Len()
	if remaining <= 0 {
		b.overflow = true
		return len(p), nil
	}
	if len(p) > remaining {
		b.overflow = true
		b.buf.Write(p[:remaining])
		return len(p), nil
	}
	return b.buf.Write(p)
}

func (b *testBoundedBuffer) Bytes() []byte {
	return b.buf.Bytes()
}

func (b *testBoundedBuffer) Len() int {
	return b.buf.Len()
}

func (b *testBoundedBuffer) String() string {
	return b.buf.String()
}

func (b *testBoundedBuffer) Dispose() {
	if b == nil {
		return
	}
	clear(b.buf.Bytes())
	b.buf.Reset()
}

type e2eGatewayFact struct {
	Method               string
	Path                 string
	AuthPresent          bool
	AuthMatched          bool
	StatusCode           int
	Model                string
	Stream               bool
	ToolsPresent         bool
	HasTools             bool
	MessageRoles         []string
	ToolNames            []string
	ToolCallIDs          []string
	StorePresent         bool
	DeveloperRolePresent bool
	StrictModePresent    bool
}

type e2eFakeGateway struct {
	mu          sync.Mutex
	server      *http.Server
	listener    net.Listener
	serveErrCh  chan error
	facts       []e2eGatewayFact
	expectedKey string
}

func newE2EFakeGateway(t *testing.T, expectedKey string) (*e2eFakeGateway, string, int) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen on loopback: %v", err)
	}
	port := listener.Addr().(*net.TCPAddr).Port

	gw := &e2eFakeGateway{
		listener:    listener,
		serveErrCh:  make(chan error, 1),
		expectedKey: expectedKey,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/", gw.handleCatchAll)
	gw.server = &http.Server{Handler: mux}

	go func() {
		err := gw.server.Serve(listener)
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			gw.serveErrCh <- err
			return
		}
		gw.serveErrCh <- nil
	}()

	url := fmt.Sprintf("http://127.0.0.1:%d/v1", port)
	return gw, url, port
}

func (gw *e2eFakeGateway) handleCatchAll(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)

	auth := r.Header.Get("Authorization")
	authPresent := auth != ""
	authMatched := auth == "Bearer "+gw.expectedKey

	// Catch-all route check: only /v1/chat/completions is supported
	if r.URL.Path != "/v1/chat/completions" {
		gw.mu.Lock()
		gw.facts = append(gw.facts, e2eGatewayFact{
			Method:      r.Method,
			Path:        r.URL.Path,
			AuthPresent: authPresent,
			AuthMatched: authMatched,
			StatusCode:  http.StatusNotFound,
		})
		gw.mu.Unlock()
		http.Error(w, `{"error":"not_found"}`, http.StatusNotFound)
		return
	}

	// Catch-all method check: only POST is supported
	if r.Method != http.MethodPost {
		gw.mu.Lock()
		gw.facts = append(gw.facts, e2eGatewayFact{
			Method:      r.Method,
			Path:        r.URL.Path,
			AuthPresent: authPresent,
			AuthMatched: authMatched,
			StatusCode:  http.StatusMethodNotAllowed,
		})
		gw.mu.Unlock()
		http.Error(w, `{"error":"method_not_allowed"}`, http.StatusMethodNotAllowed)
		return
	}

	// Single common bounded decoder executed BEFORE auth decision
	var reqBody struct {
		Model    string          `json:"model"`
		Stream   bool            `json:"stream"`
		Store    json.RawMessage `json:"store"`
		Tools    json.RawMessage `json:"tools"`
		Messages []struct {
			Role       string `json:"role"`
			Content    any    `json:"content"`
			ToolCallID string `json:"tool_call_id"`
		} `json:"messages"`
	}

	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(&reqBody); err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			gw.mu.Lock()
			gw.facts = append(gw.facts, e2eGatewayFact{
				Method:      r.Method,
				Path:        r.URL.Path,
				AuthPresent: authPresent,
				AuthMatched: authMatched,
				StatusCode:  http.StatusRequestEntityTooLarge,
			})
			gw.mu.Unlock()
			http.Error(w, `{"error":"payload_too_large"}`, http.StatusRequestEntityTooLarge)
			return
		}
		gw.mu.Lock()
		gw.facts = append(gw.facts, e2eGatewayFact{
			Method:      r.Method,
			Path:        r.URL.Path,
			AuthPresent: authPresent,
			AuthMatched: authMatched,
			StatusCode:  http.StatusBadRequest,
		})
		gw.mu.Unlock()
		http.Error(w, `{"error":"invalid_json"}`, http.StatusBadRequest)
		return
	}

	var trailing json.RawMessage
	if err := dec.Decode(&trailing); err != io.EOF {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			gw.mu.Lock()
			gw.facts = append(gw.facts, e2eGatewayFact{
				Method:      r.Method,
				Path:        r.URL.Path,
				AuthPresent: authPresent,
				AuthMatched: authMatched,
				Model:       reqBody.Model,
				StatusCode:  http.StatusRequestEntityTooLarge,
			})
			gw.mu.Unlock()
			http.Error(w, `{"error":"payload_too_large"}`, http.StatusRequestEntityTooLarge)
			return
		}
		gw.mu.Lock()
		gw.facts = append(gw.facts, e2eGatewayFact{
			Method:      r.Method,
			Path:        r.URL.Path,
			AuthPresent: authPresent,
			AuthMatched: authMatched,
			Model:       reqBody.Model,
			StatusCode:  http.StatusBadRequest,
		})
		gw.mu.Unlock()
		http.Error(w, `{"error":"trailing_data"}`, http.StatusBadRequest)
		return
	}

	storePresent := len(reqBody.Store) > 0
	toolsPresent := len(reqBody.Tools) > 0
	devRolePresent := false
	for _, m := range reqBody.Messages {
		if m.Role == "developer" {
			devRolePresent = true
			break
		}
	}
	strictPresent := false
	toolsInvalid := false
	if toolsPresent {
		var rawTools any
		if err := json.Unmarshal(reqBody.Tools, &rawTools); err != nil {
			toolsInvalid = true
		} else {
			switch tv := rawTools.(type) {
			case []any:
				if len(tv) == 0 {
					toolsInvalid = true
				}
				var toolsList []struct {
					Function struct {
						Strict json.RawMessage `json:"strict"`
					} `json:"function"`
				}
				if err := json.Unmarshal(reqBody.Tools, &toolsList); err == nil {
					for _, t := range toolsList {
						if len(t.Function.Strict) > 0 {
							strictPresent = true
							break
						}
					}
				}
			default:
				toolsInvalid = true
			}
		}
	}

	if storePresent || devRolePresent || strictPresent || toolsInvalid {
		gw.mu.Lock()
		gw.facts = append(gw.facts, e2eGatewayFact{
			Method:               r.Method,
			Path:                 r.URL.Path,
			AuthPresent:          authPresent,
			AuthMatched:          authMatched,
			Model:                reqBody.Model,
			StatusCode:           http.StatusBadRequest,
			StorePresent:         storePresent,
			ToolsPresent:         toolsPresent,
			DeveloperRolePresent: devRolePresent,
			StrictModePresent:    strictPresent,
		})
		gw.mu.Unlock()
		http.Error(w, `{"error":"invalid_request"}`, http.StatusBadRequest)
		return
	}

	// Body parsed cleanly. Now evaluate auth decision
	if !authMatched {
		gw.mu.Lock()
		gw.facts = append(gw.facts, e2eGatewayFact{
			Method:               r.Method,
			Path:                 r.URL.Path,
			AuthPresent:          authPresent,
			AuthMatched:          false,
			Model:                reqBody.Model,
			StatusCode:           http.StatusUnauthorized,
			StorePresent:         false,
			ToolsPresent:         toolsPresent,
			DeveloperRolePresent: false,
			StrictModePresent:    false,
		})
		gw.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"Incorrect API key","code":"invalid_api_key"}}`))
		return
	}

	// Request is valid and authenticated
	fact := e2eGatewayFact{
		Method:               r.Method,
		Path:                 r.URL.Path,
		AuthPresent:          authPresent,
		AuthMatched:          true,
		StatusCode:           http.StatusOK,
		Model:                reqBody.Model,
		Stream:               reqBody.Stream,
		ToolsPresent:         toolsPresent,
		HasTools:             toolsPresent,
		StorePresent:         false,
		DeveloperRolePresent: false,
		StrictModePresent:    false,
	}
	for _, m := range reqBody.Messages {
		fact.MessageRoles = append(fact.MessageRoles, m.Role)
		if m.ToolCallID != "" {
			fact.ToolCallIDs = append(fact.ToolCallIDs, m.ToolCallID)
		}
	}

	gw.mu.Lock()
	gw.facts = append(gw.facts, fact)
	gw.mu.Unlock()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)

	flusher, _ := w.(http.Flusher)

	chunk := `{"id":"c2","choices":[{"delta":{"content":"Response from w8ro fake gateway"},"finish_reason":"stop"}]}`
	_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", chunk)
	if flusher != nil {
		flusher.Flush()
	}
}

func (gw *e2eFakeGateway) close(t *testing.T) {
	t.Helper()
	ctxShutdown, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := gw.server.Shutdown(ctxShutdown); err != nil {
		t.Errorf("gateway server shutdown error: %v", err)
	}
	_ = gw.listener.Close()
	select {
	case err := <-gw.serveErrCh:
		if err != nil {
			t.Errorf("gateway serve returned unexpected error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Errorf("gateway serve goroutine join timed out")
	}
}

func (gw *e2eFakeGateway) getFacts() []e2eGatewayFact {
	gw.mu.Lock()
	defer gw.mu.Unlock()
	copied := make([]e2eGatewayFact, len(gw.facts))
	copy(copied, gw.facts)
	return copied
}

func buildDarwinSandboxProfile(allowedPort int) string {
	if allowedPort <= 0 {
		return `(version 1)
(allow default)
(deny network-outbound)
`
	}
	return fmt.Sprintf(`(version 1)
(allow default)
(deny network-outbound)
(allow network-outbound (remote ip "localhost:%d"))
`, allowedPort)
}

func resolveOpenClawBinary() (string, error) {
	raw := os.Getenv("W8RO_OPENCLAW_BINARY")
	if raw == "" {
		raw = "openclaw"
	}
	resolved, err := exec.LookPath(raw)
	if err != nil {
		return "", fmt.Errorf("lookpath failed for %q: %w", raw, err)
	}
	clean := filepath.Clean(resolved)
	if !filepath.IsAbs(clean) {
		abs, err := filepath.Abs(clean)
		if err != nil {
			return "", fmt.Errorf("abs path failed for %q: %w", clean, err)
		}
		clean = filepath.Clean(abs)
	}
	info, err := os.Stat(clean)
	if err != nil {
		return "", fmt.Errorf("stat failed for %q: %w", clean, err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("%q is a directory, not a regular file", clean)
	}
	if info.Mode()&0o111 == 0 {
		return "", fmt.Errorf("%q is not executable", clean)
	}
	return clean, nil
}

func detectOpenClawVersion(ctx context.Context, sandboxProfile, binPath string, childEnv []string) (string, error) {
	cmd := exec.CommandContext(ctx, "/usr/bin/sandbox-exec", "-p", sandboxProfile, binPath, "--version")
	cmd.Env = childEnv
	stdout := newTestBoundedBuffer(4096)
	defer func() { stdout.Dispose() }()
	stderr := newTestBoundedBuffer(4096)
	defer func() { stderr.Dispose() }()
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("openclaw --version failed (stdout_bytes=%d, stderr_bytes=%d): %w", stdout.Len(), stderr.Len(), err)
	}
	if stdout.overflow || stderr.overflow {
		return "", fmt.Errorf("openclaw --version output exceeded 4096 bytes buffer limit")
	}
	raw := strings.TrimSpace(stdout.String())
	if idx := strings.Index(raw, " ("); idx != -1 && strings.HasSuffix(raw, ")") {
		raw = raw[:idx]
	}
	return raw, nil
}

func runKernelSandboxSelfTest(t *testing.T) {
	t.Helper()
	lAllowed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("self-test listen allowed failed: %v", err)
	}
	defer func() { _ = lAllowed.Close() }()
	allowedPort := lAllowed.Addr().(*net.TCPAddr).Port

	lDenied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("self-test listen denied failed: %v", err)
	}
	defer func() { _ = lDenied.Close() }()
	deniedPort := lDenied.Addr().(*net.TCPAddr).Port

	prof := buildDarwinSandboxProfile(allowedPort)

	// Probe allowed port: nc -z -G 1 127.0.0.1 <allowedPort> must succeed (exit 0)
	ctxAllowed, cancelAllowed := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelAllowed()
	cmdAllowed := exec.CommandContext(ctxAllowed, "/usr/bin/sandbox-exec", "-p", prof, "/usr/bin/nc", "-z", "-G", "1", "127.0.0.1", fmt.Sprintf("%d", allowedPort))
	cmdAllowed.Env = []string{"PATH=/usr/bin:/bin"}
	stdoutAllowed := newTestBoundedBuffer(4096)
	defer func() { stdoutAllowed.Dispose() }()
	stderrAllowed := newTestBoundedBuffer(4096)
	defer func() { stderrAllowed.Dispose() }()
	cmdAllowed.Stdout = stdoutAllowed
	cmdAllowed.Stderr = stderrAllowed
	errAllowed := cmdAllowed.Run()
	if ctxAllowed.Err() != nil {
		t.Fatalf("sandbox self-test allowed probe timed out: %v", ctxAllowed.Err())
	}
	if stdoutAllowed.overflow || stderrAllowed.overflow {
		t.Fatalf("sandbox self-test allowed probe output overflowed")
	}
	if errAllowed != nil {
		t.Fatalf("sandbox self-test allowed probe failed to connect: %v", errAllowed)
	}

	// Probe denied port: nc -z -G 1 127.0.0.1 <deniedPort> must fail (nonzero exit code)
	ctxDenied, cancelDenied := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelDenied()
	cmdDenied := exec.CommandContext(ctxDenied, "/usr/bin/sandbox-exec", "-p", prof, "/usr/bin/nc", "-z", "-G", "1", "127.0.0.1", fmt.Sprintf("%d", deniedPort))
	cmdDenied.Env = []string{"PATH=/usr/bin:/bin"}
	stdoutDenied := newTestBoundedBuffer(4096)
	defer func() { stdoutDenied.Dispose() }()
	stderrDenied := newTestBoundedBuffer(4096)
	defer func() { stderrDenied.Dispose() }()
	cmdDenied.Stdout = stdoutDenied
	cmdDenied.Stderr = stderrDenied
	errDenied := cmdDenied.Run()
	if ctxDenied.Err() != nil {
		t.Fatalf("sandbox self-test denied probe timed out: %v", ctxDenied.Err())
	}
	if stdoutDenied.overflow || stderrDenied.overflow {
		t.Fatalf("sandbox self-test denied probe output overflowed")
	}
	if errDenied == nil {
		t.Fatalf("sandbox self-test denied probe unexpectedly succeeded connecting to port %d", deniedPort)
	}
	var exitErr *exec.ExitError
	if !errors.As(errDenied, &exitErr) || exitErr.ExitCode() == 0 {
		t.Fatalf("sandbox self-test denied probe did not fail with concrete non-zero ExitError: %v", errDenied)
	}
}

type staticResolver struct {
	descriptors []ModelDescriptor
}

func (r staticResolver) ResolveOpenClawSnapshot(context.Context) (ModelSnapshot, error) {
	return ModelSnapshot{
		Available: true,
		Models:    append([]ModelDescriptor(nil), r.descriptors...),
	}, nil
}

type e2eCoordinator struct {
	key *app.PlatformGatewayKey
}

func newE2ECoordinator(t *testing.T, keyStr string) *e2eCoordinator {
	t.Helper()
	key, err := app.NewPlatformGatewayKey([]byte(keyStr))
	if err != nil {
		t.Fatal(err)
	}
	c := &e2eCoordinator{key: key}
	t.Cleanup(func() {
		if c.key != nil {
			c.key.Dispose()
		}
	})
	return c
}

func (c *e2eCoordinator) WithGatewayKey(
	_ context.Context,
	_ string,
	validate func(*app.PlatformGatewayKey) error,
	_ func() (*app.PlatformGatewayKey, error),
	use func(*app.PlatformGatewayKey, app.PlatformCredentialAction) error,
) (app.PlatformCredentialAction, error) {
	if err := validate(c.key); err != nil {
		return "", err
	}
	action := app.PlatformCredentialGenerated
	if err := use(c.key, action); err != nil {
		return "", err
	}
	return action, nil
}

func (c *e2eCoordinator) RemoveGatewayKeyAfter(context.Context, string, func() error) (app.PlatformCredentialAction, error) {
	return app.PlatformCredentialUnchanged, nil
}

func setupIsolatedE2EProfile(t *testing.T) (string, []string) {
	t.Helper()
	taskBase := filepath.Clean(os.TempDir())
	info, err := os.Stat(taskBase)
	if err != nil || !info.IsDir() {
		t.Fatalf("invalid taskBase %s: %v", taskBase, err)
	}

	taskRoot, err := os.MkdirTemp(taskBase, "w8ro-openclaw-e2e-*")
	if err != nil {
		t.Fatalf("failed to create taskRoot: %v", err)
	}

	// Register cleanup immediately following MkdirTemp
	t.Cleanup(func() {
		// 5-step safety check before RemoveAll
		if filepath.Dir(taskRoot) != taskBase || !strings.HasPrefix(filepath.Base(taskRoot), "w8ro-openclaw-e2e-") {
			t.Fatalf("cleanup aborted: path %s outside expected prefix", taskRoot)
		}
		lstat, err := os.Lstat(taskRoot)
		if err != nil {
			t.Fatalf("cleanup lstat failed: %v", err)
		}
		if lstat.Mode()&os.ModeSymlink != 0 {
			t.Fatalf("cleanup aborted: taskRoot %s is a symlink", taskRoot)
		}
		if !lstat.IsDir() {
			t.Fatalf("cleanup aborted: taskRoot %s is not a directory", taskRoot)
		}
		if lstat.Sys().(*syscall.Stat_t).Uid != uint32(os.Getuid()) {
			t.Fatalf("cleanup aborted: taskRoot %s not owned by current user", taskRoot)
		}

		if err := os.RemoveAll(taskRoot); err != nil {
			t.Fatalf("cleanup RemoveAll failed for %s: %v", taskRoot, err)
		}
		if _, err := os.Stat(taskRoot); !os.IsNotExist(err) {
			t.Fatalf("cleanup failure: taskRoot %s still exists", taskRoot)
		}
	})

	if err := os.Chmod(taskRoot, 0o700); err != nil {
		t.Fatalf("failed to chmod taskRoot: %v", err)
	}

	childEnv := []string{
		"PATH=" + sanitizedPATH,
		"TMPDIR=" + taskRoot,
		"HOME=" + taskRoot,
		"OPENCLAW_CONFIG_PATH=" + filepath.Join(taskRoot, "openclaw.json"),
		"OPENCLAW_STATE_DIR=" + filepath.Join(taskRoot, "state"),
		"OPENCLAW_NO_COLOR=1",
		"CI=1",
	}

	return taskRoot, childEnv
}

func TestOpenClawHermeticE2E(t *testing.T) {
	binPath, err := resolveOpenClawBinary()
	if err != nil {
		t.Fatalf("acceptance invocation requires openclaw binary: %v", err)
	}

	// Top-level version verification under sandbox with its own task-owned isolated profile/config/state
	verProf := buildDarwinSandboxProfile(0)
	_, verChildEnv := setupIsolatedE2EProfile(t)
	ctxVer, cancelVer := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelVer()
	ver, err := detectOpenClawVersion(ctxVer, verProf, binPath, verChildEnv)
	if err != nil {
		t.Fatalf("version detection failed: %v", err)
	}
	if ver != expectedOpenClawVersion {
		t.Fatalf("acceptance invocation requires exact %q, got: %q", expectedOpenClawVersion, ver)
	}

	// Kernel sandbox self-test on task-owned listeners
	runKernelSandboxSelfTest(t)

	sentinelModels := []ModelDescriptor{
		{ID: "google-gemini/gemini-2.5-flash", Name: "Gemini 2.5 Flash"},
		{ID: "google-gemini/gemini-2.5-pro", Name: "Gemini 2.5 Pro"},
	}

	// -------------------------------------------------------------
	// Precedence and Negative-Control Verification: Oversize, Malformed, Trailing, and Auth
	// -------------------------------------------------------------
	t.Run("gateway_precedence_negative_controls", func(t *testing.T) {
		gw, fakeGatewayURL, _ := newE2EFakeGateway(t, correctGatewayKey)
		defer gw.close(t)

		client := &http.Client{Timeout: 5 * time.Second}

		testCases := []struct {
			name           string
			method         string
			path           string
			authHeader     string
			body           []byte
			wantStatusCode int
		}{
			// Oversize body (> 1 MiB): must yield 413 regardless of whether auth is correct, wrong, or missing
			{
				name:           "oversize_with_correct_auth",
				method:         http.MethodPost,
				path:           "/v1/chat/completions",
				authHeader:     "Bearer " + correctGatewayKey,
				body:           append(append([]byte(`{"model":"`), bytes.Repeat([]byte("a"), (1<<20)+1024)...), []byte(`"}`)...),
				wantStatusCode: http.StatusRequestEntityTooLarge,
			},
			{
				name:           "oversize_with_wrong_auth",
				method:         http.MethodPost,
				path:           "/v1/chat/completions",
				authHeader:     "Bearer " + wrongGatewayKey,
				body:           append(append([]byte(`{"model":"`), bytes.Repeat([]byte("a"), (1<<20)+1024)...), []byte(`"}`)...),
				wantStatusCode: http.StatusRequestEntityTooLarge,
			},
			{
				name:           "oversize_with_missing_auth",
				method:         http.MethodPost,
				path:           "/v1/chat/completions",
				authHeader:     "",
				body:           append(append([]byte(`{"model":"`), bytes.Repeat([]byte("a"), (1<<20)+1024)...), []byte(`"}`)...),
				wantStatusCode: http.StatusRequestEntityTooLarge,
			},
			// Malformed body: must yield 400 regardless of auth
			{
				name:           "malformed_json_with_correct_auth",
				method:         http.MethodPost,
				path:           "/v1/chat/completions",
				authHeader:     "Bearer " + correctGatewayKey,
				body:           []byte(`{"model":`),
				wantStatusCode: http.StatusBadRequest,
			},
			{
				name:           "malformed_json_with_wrong_auth",
				method:         http.MethodPost,
				path:           "/v1/chat/completions",
				authHeader:     "Bearer " + wrongGatewayKey,
				body:           []byte(`{"model":`),
				wantStatusCode: http.StatusBadRequest,
			},
			// Trailing data: must yield 400 regardless of auth
			{
				name:           "trailing_data_with_correct_auth",
				method:         http.MethodPost,
				path:           "/v1/chat/completions",
				authHeader:     "Bearer " + correctGatewayKey,
				body:           []byte(`{"model":"google-gemini/gemini-2.5-flash"} trailing`),
				wantStatusCode: http.StatusBadRequest,
			},
			{
				name:           "trailing_data_with_wrong_auth",
				method:         http.MethodPost,
				path:           "/v1/chat/completions",
				authHeader:     "Bearer " + wrongGatewayKey,
				body:           []byte(`{"model":"google-gemini/gemini-2.5-flash"} trailing`),
				wantStatusCode: http.StatusBadRequest,
			},
			// Forbidden compatibility fields: store, developer role, strict mode must fail-closed with 400
			{
				name:           "forbidden_store_field_with_correct_auth",
				method:         http.MethodPost,
				path:           "/v1/chat/completions",
				authHeader:     "Bearer " + correctGatewayKey,
				body:           []byte(`{"model":"google-gemini/gemini-2.5-flash","store":false,"messages":[{"role":"user","content":"hi"}]}`),
				wantStatusCode: http.StatusBadRequest,
			},
			{
				name:           "forbidden_store_field_with_wrong_auth",
				method:         http.MethodPost,
				path:           "/v1/chat/completions",
				authHeader:     "Bearer " + wrongGatewayKey,
				body:           []byte(`{"model":"google-gemini/gemini-2.5-flash","store":false,"messages":[{"role":"user","content":"hi"}]}`),
				wantStatusCode: http.StatusBadRequest,
			},
			{
				name:           "forbidden_developer_role_with_correct_auth",
				method:         http.MethodPost,
				path:           "/v1/chat/completions",
				authHeader:     "Bearer " + correctGatewayKey,
				body:           []byte(`{"model":"google-gemini/gemini-2.5-flash","messages":[{"role":"developer","content":"sys"}]}`),
				wantStatusCode: http.StatusBadRequest,
			},
			{
				name:           "forbidden_developer_role_with_wrong_auth",
				method:         http.MethodPost,
				path:           "/v1/chat/completions",
				authHeader:     "Bearer " + wrongGatewayKey,
				body:           []byte(`{"model":"google-gemini/gemini-2.5-flash","messages":[{"role":"developer","content":"sys"}]}`),
				wantStatusCode: http.StatusBadRequest,
			},
			{
				name:           "forbidden_strict_mode_with_correct_auth",
				method:         http.MethodPost,
				path:           "/v1/chat/completions",
				authHeader:     "Bearer " + correctGatewayKey,
				body:           []byte(`{"model":"google-gemini/gemini-2.5-flash","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"foo","strict":false}}]}`),
				wantStatusCode: http.StatusBadRequest,
			},
			{
				name:           "forbidden_strict_mode_with_wrong_auth",
				method:         http.MethodPost,
				path:           "/v1/chat/completions",
				authHeader:     "Bearer " + wrongGatewayKey,
				body:           []byte(`{"model":"google-gemini/gemini-2.5-flash","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"foo","strict":false}}]}`),
				wantStatusCode: http.StatusBadRequest,
			},
			// Invalid tools fields: empty array or null must fail-closed with 400
			{
				name:           "invalid_empty_tools_with_correct_auth",
				method:         http.MethodPost,
				path:           "/v1/chat/completions",
				authHeader:     "Bearer " + correctGatewayKey,
				body:           []byte(`{"model":"google-gemini/gemini-2.5-flash","tools":[],"messages":[{"role":"user","content":"hi"}]}`),
				wantStatusCode: http.StatusBadRequest,
			},
			{
				name:           "invalid_empty_tools_with_wrong_auth",
				method:         http.MethodPost,
				path:           "/v1/chat/completions",
				authHeader:     "Bearer " + wrongGatewayKey,
				body:           []byte(`{"model":"google-gemini/gemini-2.5-flash","tools":[],"messages":[{"role":"user","content":"hi"}]}`),
				wantStatusCode: http.StatusBadRequest,
			},
			{
				name:           "invalid_null_tools_with_correct_auth",
				method:         http.MethodPost,
				path:           "/v1/chat/completions",
				authHeader:     "Bearer " + correctGatewayKey,
				body:           []byte(`{"model":"google-gemini/gemini-2.5-flash","tools":null,"messages":[{"role":"user","content":"hi"}]}`),
				wantStatusCode: http.StatusBadRequest,
			},
			// Valid tools field: positive control with correct auth yields 200, wrong auth yields 401
			{
				name:           "valid_tools_with_correct_auth",
				method:         http.MethodPost,
				path:           "/v1/chat/completions",
				authHeader:     "Bearer " + correctGatewayKey,
				body:           []byte(`{"model":"google-gemini/gemini-2.5-flash","tools":[{"type":"function","function":{"name":"test_fn","description":"test","parameters":{"type":"object"}}}],"messages":[{"role":"user","content":"hi"}]}`),
				wantStatusCode: http.StatusOK,
			},
			{
				name:           "valid_tools_with_wrong_auth",
				method:         http.MethodPost,
				path:           "/v1/chat/completions",
				authHeader:     "Bearer " + wrongGatewayKey,
				body:           []byte(`{"model":"google-gemini/gemini-2.5-flash","tools":[{"type":"function","function":{"name":"test_fn","description":"test","parameters":{"type":"object"}}}],"messages":[{"role":"user","content":"hi"}]}`),
				wantStatusCode: http.StatusUnauthorized,
			},
			// Trailing data that exceeds limit: must yield 413 regardless of auth
			{
				name:           "trailing_oversize_with_correct_auth",
				method:         http.MethodPost,
				path:           "/v1/chat/completions",
				authHeader:     "Bearer " + correctGatewayKey,
				body:           append([]byte(`{"model":"google-gemini/gemini-2.5-flash"}`), bytes.Repeat([]byte(" "), (1<<20)+1024)...),
				wantStatusCode: http.StatusRequestEntityTooLarge,
			},
			{
				name:           "trailing_oversize_with_wrong_auth",
				method:         http.MethodPost,
				path:           "/v1/chat/completions",
				authHeader:     "Bearer " + wrongGatewayKey,
				body:           append([]byte(`{"model":"google-gemini/gemini-2.5-flash"}`), bytes.Repeat([]byte(" "), (1<<20)+1024)...),
				wantStatusCode: http.StatusRequestEntityTooLarge,
			},
			// Valid body with wrong or missing auth: yields 401
			{
				name:           "valid_body_with_wrong_auth",
				method:         http.MethodPost,
				path:           "/v1/chat/completions",
				authHeader:     "Bearer " + wrongGatewayKey,
				body:           []byte(`{"model":"google-gemini/gemini-2.5-flash"}`),
				wantStatusCode: http.StatusUnauthorized,
			},
			{
				name:           "valid_body_with_missing_auth",
				method:         http.MethodPost,
				path:           "/v1/chat/completions",
				authHeader:     "",
				body:           []byte(`{"model":"google-gemini/gemini-2.5-flash"}`),
				wantStatusCode: http.StatusUnauthorized,
			},
			// Catch-all route and method
			{
				name:           "unknown_path",
				method:         http.MethodPost,
				path:           "/v1/unknown",
				authHeader:     "Bearer " + correctGatewayKey,
				body:           []byte(`{}`),
				wantStatusCode: http.StatusNotFound,
			},
			{
				name:           "wrong_method",
				method:         http.MethodGet,
				path:           "/v1/chat/completions",
				authHeader:     "Bearer " + correctGatewayKey,
				body:           nil,
				wantStatusCode: http.StatusMethodNotAllowed,
			},
		}

		for idx, tc := range testCases {
			reqURL := fakeGatewayURL + strings.TrimPrefix(tc.path, "/v1")
			req, err := http.NewRequest(tc.method, reqURL, bytes.NewReader(tc.body))
			if err != nil {
				t.Fatalf("[%s] NewRequest failed: %v", tc.name, err)
			}
			if tc.authHeader != "" {
				req.Header.Set("Authorization", tc.authHeader)
			}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatalf("[%s] client.Do failed: %v", tc.name, err)
			}
			_ = resp.Body.Close()

			if resp.StatusCode != tc.wantStatusCode {
				t.Errorf("[%s] got status %d want %d", tc.name, resp.StatusCode, tc.wantStatusCode)
			}

			facts := gw.getFacts()
			if len(facts) != idx+1 {
				t.Fatalf("[%s] expected %d facts recorded, got %d", tc.name, idx+1, len(facts))
			}
			lastFact := facts[idx]
			if lastFact.StatusCode != tc.wantStatusCode {
				t.Errorf("[%s] recorded fact StatusCode %d want %d", tc.name, lastFact.StatusCode, tc.wantStatusCode)
			}
			if lastFact.Method != tc.method || lastFact.Path != tc.path {
				t.Errorf("[%s] recorded fact method/path mismatch: got %s %s, want %s %s",
					tc.name, lastFact.Method, lastFact.Path, tc.method, tc.path)
			}
		}
	})

	// -------------------------------------------------------------
	// Scenario 1 & 2 & 3: Valid Credentials, Config Gen, Model List, Routing, Tool Continuation
	// -------------------------------------------------------------
	t.Run("valid_credential_and_routing_lifecycle", func(t *testing.T) {
		gw, fakeGatewayURL, port := newE2EFakeGateway(t, correctGatewayKey)
		defer gw.close(t)

		sandboxProf := buildDarwinSandboxProfile(port)
		taskRoot, childEnv := setupIsolatedE2EProfile(t)

		// Generate config using production Inspect -> Plan -> Apply pipeline
		configPath := filepath.Join(taskRoot, "openclaw.json")
		validator := newCLIValidator(
			"/usr/bin/sandbox-exec",
			[]string{"-p", sandboxProf, binPath},
			taskRoot,
			childEnv,
		)
		resolver := staticResolver{descriptors: sentinelModels}

		portInst, err := newPlatformPort(configPath, validator, resolver, fakeGatewayURL)
		if err != nil {
			t.Fatalf("newPlatformPort failed: %v", err)
		}

		ctxApp, cancelApp := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancelApp()

		insp, err := portInst.Inspect(ctxApp)
		if err != nil {
			t.Fatalf("Inspect failed: %v", err)
		}
		planned, err := portInst.Plan(insp, app.PlatformDesiredConnected)
		if err != nil {
			t.Fatalf("Plan failed: %v", err)
		}
		coord := newE2ECoordinator(t, correctGatewayKey)
		applyResult, err := portInst.Apply(ctxApp, planned, coord)
		if err != nil {
			t.Fatalf("Apply failed: %v", err)
		}
		if applyResult.Status != app.PlatformApplyChanged || applyResult.EndpointVisibility != app.PlatformEndpointVisible {
			t.Fatalf("Apply result unexpected: %+v", applyResult)
		}

		// Ensure config file exists and contains expected models
		cfgData, err := os.ReadFile(configPath)
		if err != nil {
			t.Fatalf("failed to read generated config: %v", err)
		}
		defer func() { clear(cfgData) }()
		if !bytes.Contains(cfgData, []byte("google-gemini/gemini-2.5-flash")) ||
			!bytes.Contains(cfgData, []byte("google-gemini/gemini-2.5-pro")) {
			t.Fatalf("generated config missing sentinel models")
		}

		// Sub-scenario 1a: openclaw config validate --json
		ctxVal, cancelVal := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancelVal()
		cmdVal := exec.CommandContext(ctxVal, "/usr/bin/sandbox-exec", "-p", sandboxProf, binPath, "config", "validate", "--json")
		cmdVal.Env = childEnv
		stdoutVal := newTestBoundedBuffer(64 << 10)
		defer func() { stdoutVal.Dispose() }()
		stderrVal := newTestBoundedBuffer(64 << 10)
		defer func() { stderrVal.Dispose() }()
		cmdVal.Stdout = stdoutVal
		cmdVal.Stderr = stderrVal
		if err := cmdVal.Run(); err != nil {
			t.Fatalf("config validate failed (exit_code=%d, stdout_bytes=%d, stderr_bytes=%d)",
				cmdVal.ProcessState.ExitCode(), stdoutVal.Len(), stderrVal.Len())
		}
		if stdoutVal.overflow || stderrVal.overflow {
			t.Fatalf("config validate output exceeded buffer limit")
		}
		var valRes struct {
			Valid bool `json:"valid"`
		}
		decVal := json.NewDecoder(bytes.NewReader(stdoutVal.Bytes()))
		if err := decVal.Decode(&valRes); err != nil || !valRes.Valid {
			t.Fatalf("config validate unexpected output: valid=%v, err=%v", valRes.Valid, err)
		}
		var trailingVal json.RawMessage
		if err := decVal.Decode(&trailingVal); err != io.EOF {
			t.Fatalf("config validate returned trailing JSON data")
		}
		if len(gw.getFacts()) != 0 {
			t.Fatalf("config validate unexpectedly contacted fake gateway (facts=%d)", len(gw.getFacts()))
		}

		// Sub-scenario 1b: openclaw models list --json
		ctxModels, cancelModels := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancelModels()
		cmdModels := exec.CommandContext(ctxModels, "/usr/bin/sandbox-exec", "-p", sandboxProf, binPath, "models", "list", "--json")
		cmdModels.Env = childEnv
		stdoutModels := newTestBoundedBuffer(256 << 10)
		defer func() { stdoutModels.Dispose() }()
		stderrModels := newTestBoundedBuffer(64 << 10)
		defer func() { stderrModels.Dispose() }()
		cmdModels.Stdout = stdoutModels
		cmdModels.Stderr = stderrModels
		if err := cmdModels.Run(); err != nil {
			t.Fatalf("models list failed (exit_code=%d, stdout_bytes=%d, stderr_bytes=%d)",
				cmdModels.ProcessState.ExitCode(), stdoutModels.Len(), stderrModels.Len())
		}
		if stdoutModels.overflow || stderrModels.overflow {
			t.Fatalf("models list output exceeded buffer limit")
		}
		var modelsRes struct {
			Count  int `json:"count"`
			Models []struct {
				Key       string `json:"key"`
				Available bool   `json:"available"`
			} `json:"models"`
		}
		decModels := json.NewDecoder(bytes.NewReader(stdoutModels.Bytes()))
		if err := decModels.Decode(&modelsRes); err != nil {
			t.Fatalf("models list decode failed: %v", err)
		}
		var trailingModels json.RawMessage
		if err := decModels.Decode(&trailingModels); err != io.EOF {
			t.Fatalf("models list returned trailing JSON data")
		}
		if modelsRes.Count != 2 {
			t.Fatalf("models list count = %d want 2", modelsRes.Count)
		}
		foundFlash := false
		foundPro := false
		for _, m := range modelsRes.Models {
			if m.Key == "w8ro.com/google-gemini/gemini-2.5-flash" && m.Available {
				foundFlash = true
			}
			if m.Key == "w8ro.com/google-gemini/gemini-2.5-pro" && m.Available {
				foundPro = true
			}
		}
		if !foundFlash || !foundPro {
			t.Fatalf("models list missing sentinel keys (flash=%v, pro=%v)", foundFlash, foundPro)
		}
		if len(gw.getFacts()) != 0 {
			t.Fatalf("models list unexpectedly contacted fake gateway (facts=%d)", len(gw.getFacts()))
		}

		// Scenario 2: Streaming chat request with exact HostModelID routing
		ctxChat, cancelChat := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancelChat()
		cmdChat := exec.CommandContext(ctxChat, "/usr/bin/sandbox-exec", "-p", sandboxProf, binPath,
			"infer", "model", "run", "--local",
			"--model", "w8ro.com/google-gemini/gemini-2.5-flash",
			"--prompt", "Hello w8ro", "--json")
		cmdChat.Env = childEnv
		stdoutChat := newTestBoundedBuffer(64 << 10)
		defer func() { stdoutChat.Dispose() }()
		stderrChat := newTestBoundedBuffer(64 << 10)
		defer func() { stderrChat.Dispose() }()
		cmdChat.Stdout = stdoutChat
		cmdChat.Stderr = stderrChat
		if err := cmdChat.Run(); err != nil {
			t.Fatalf("infer model run failed (exit_code=%d, stdout_bytes=%d, stderr_bytes=%d)",
				cmdChat.ProcessState.ExitCode(), stdoutChat.Len(), stderrChat.Len())
		}
		if stdoutChat.overflow || stderrChat.overflow {
			t.Fatalf("infer model run output exceeded buffer limit")
		}

		factsChat := gw.getFacts()
		if len(factsChat) != 1 {
			t.Fatalf("expected exact 1 gateway request after infer run, got %d", len(factsChat))
		}
		fact1 := factsChat[0]
		if fact1.Method != http.MethodPost || fact1.Path != "/v1/chat/completions" {
			t.Fatalf("unexpected route: %s %s", fact1.Method, fact1.Path)
		}
		if !fact1.AuthPresent || !fact1.AuthMatched {
			t.Fatalf("auth mismatch: present=%v, matched=%v", fact1.AuthPresent, fact1.AuthMatched)
		}
		if fact1.Model != "google-gemini/gemini-2.5-flash" {
			t.Fatalf("routed model corrupted: got %q want %q", fact1.Model, "google-gemini/gemini-2.5-flash")
		}
		if !fact1.Stream {
			t.Fatalf("expected stream=true in chat completions request")
		}
		if fact1.StorePresent || fact1.DeveloperRolePresent || fact1.StrictModePresent || fact1.ToolsPresent {
			t.Fatalf("infer model run produced forbidden fields: store=%v, dev=%v, strict=%v, tools=%v",
				fact1.StorePresent, fact1.DeveloperRolePresent, fact1.StrictModePresent, fact1.ToolsPresent)
		}
		if len(fact1.MessageRoles) != 1 || fact1.MessageRoles[0] != "user" {
			t.Fatalf("infer model run expected exact [user] role, got: %v", fact1.MessageRoles)
		}

		// Scenario 3: Normal agent turn with tools enabled under canonical profile
		ctxAgent, cancelAgent := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancelAgent()
		cmdAgent := exec.CommandContext(ctxAgent, "/usr/bin/sandbox-exec", "-p", sandboxProf, binPath,
			"agent", "--local", "--session-id", "e2e-agent-sess",
			"--model", "w8ro.com/google-gemini/gemini-2.5-flash",
			"--message", "hello agent", "--json")
		cmdAgent.Env = childEnv
		stdoutAgent := newTestBoundedBuffer(256 << 10)
		defer func() { stdoutAgent.Dispose() }()
		stderrAgent := newTestBoundedBuffer(64 << 10)
		defer func() { stderrAgent.Dispose() }()
		cmdAgent.Stdout = stdoutAgent
		cmdAgent.Stderr = stderrAgent
		if err := cmdAgent.Run(); err != nil {
			t.Fatalf("agent run failed (exit_code=%d, stdout_bytes=%d, stderr_bytes=%d)",
				cmdAgent.ProcessState.ExitCode(), stdoutAgent.Len(), stderrAgent.Len())
		}
		if stdoutAgent.overflow || stderrAgent.overflow {
			t.Fatalf("agent run output exceeded buffer limit")
		}

		// Exact agent process stdout JSON assertions
		var agentRes struct {
			Payloads []struct {
				Text string `json:"text"`
			} `json:"payloads"`
		}
		decAgent := json.NewDecoder(bytes.NewReader(stdoutAgent.Bytes()))
		if err := decAgent.Decode(&agentRes); err != nil {
			t.Fatalf("agent run JSON decode failed: %v (raw stdout: %s)", err, stdoutAgent.Bytes())
		}
		var trailingAgent json.RawMessage
		if err := decAgent.Decode(&trailingAgent); err != io.EOF {
			t.Fatalf("agent run returned trailing JSON data")
		}
		if len(agentRes.Payloads) == 0 {
			t.Fatalf("agent run returned empty payloads")
		}
		foundResponseText := false
		for _, p := range agentRes.Payloads {
			trimmed := strings.TrimSpace(p.Text)
			if trimmed == "" {
				t.Fatalf("agent run payload contains empty text")
			}
			if strings.Contains(p.Text, "Response from w8ro fake gateway") {
				foundResponseText = true
			}
		}
		if !foundResponseText {
			t.Fatalf("agent run missing expected response text in payloads: %+v", agentRes.Payloads)
		}

		factsAgent := gw.getFacts()
		// Total facts: 1 from infer + 1 from agent = exact 2
		if len(factsAgent) != 2 {
			t.Fatalf("expected exact 2 total gateway requests after agent run, got %d", len(factsAgent))
		}
		agentFact := factsAgent[1]

		// Exact agent turn assertions
		if agentFact.Method != http.MethodPost || agentFact.Path != "/v1/chat/completions" {
			t.Fatalf("Agent turn unexpected route: %s %s", agentFact.Method, agentFact.Path)
		}
		if !agentFact.AuthPresent || !agentFact.AuthMatched {
			t.Fatalf("Agent turn auth failed: present=%v, matched=%v", agentFact.AuthPresent, agentFact.AuthMatched)
		}
		if agentFact.Model != "google-gemini/gemini-2.5-flash" {
			t.Fatalf("Agent turn model corrupted: %q", agentFact.Model)
		}
		if !agentFact.Stream {
			t.Fatalf("Agent turn expected stream=true")
		}
		if !agentFact.ToolsPresent {
			t.Fatalf("Agent turn expected ToolsPresent=true on wire under canonical supportsTools:true profile")
		}
		if agentFact.StorePresent || agentFact.DeveloperRolePresent || agentFact.StrictModePresent {
			t.Fatalf("Agent turn produced forbidden fields: store=%v, dev=%v, strict=%v",
				agentFact.StorePresent, agentFact.DeveloperRolePresent, agentFact.StrictModePresent)
		}
		if len(agentFact.MessageRoles) == 0 || agentFact.MessageRoles[len(agentFact.MessageRoles)-1] != "user" {
			t.Fatalf("Agent turn expected user role, got: %v", agentFact.MessageRoles)
		}
	})

	// -------------------------------------------------------------
	// Scenario 4: Authentication Failure & Dual Sentinel Redaction
	// -------------------------------------------------------------
	t.Run("auth_failure_and_dual_sentinel_redaction", func(t *testing.T) {
		gw, fakeGatewayURL, port := newE2EFakeGateway(t, correctGatewayKey)
		defer gw.close(t)

		sandboxProf := buildDarwinSandboxProfile(port)
		taskRoot, childEnv := setupIsolatedE2EProfile(t)

		configPath := filepath.Join(taskRoot, "openclaw.json")
		validator := newCLIValidator(
			"/usr/bin/sandbox-exec",
			[]string{"-p", sandboxProf, binPath},
			taskRoot,
			childEnv,
		)
		resolver := staticResolver{descriptors: sentinelModels}

		portInst, err := newPlatformPort(configPath, validator, resolver, fakeGatewayURL)
		if err != nil {
			t.Fatalf("newPlatformPort failed: %v", err)
		}

		ctxApp, cancelApp := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancelApp()

		insp, err := portInst.Inspect(ctxApp)
		if err != nil {
			t.Fatalf("Inspect failed: %v", err)
		}
		planned, err := portInst.Plan(insp, app.PlatformDesiredConnected)
		if err != nil {
			t.Fatalf("Plan failed: %v", err)
		}
		// Coordinate with WRONG gateway key
		coord := newE2ECoordinator(t, wrongGatewayKey)
		_, err = portInst.Apply(ctxApp, planned, coord)
		if err != nil {
			t.Fatalf("Apply with wrong key failed: %v", err)
		}

		// Execute infer request with wrong key -> must fail with HTTP 401
		ctxInfer, cancelInfer := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancelInfer()
		cmdInfer := exec.CommandContext(ctxInfer, "/usr/bin/sandbox-exec", "-p", sandboxProf, binPath,
			"infer", "model", "run", "--local",
			"--model", "w8ro.com/google-gemini/gemini-2.5-flash",
			"--prompt", "Ping", "--json")
		cmdInfer.Env = childEnv
		stdoutInfer := newTestBoundedBuffer(64 << 10)
		defer func() { stdoutInfer.Dispose() }()
		stderrInfer := newTestBoundedBuffer(64 << 10)
		defer func() { stderrInfer.Dispose() }()
		cmdInfer.Stdout = stdoutInfer
		cmdInfer.Stderr = stderrInfer
		runErr := cmdInfer.Run()

		if ctxInfer.Err() != nil {
			t.Fatalf("infer run timed out: %v", ctxInfer.Err())
		}
		if stdoutInfer.overflow || stderrInfer.overflow {
			t.Fatalf("infer run output exceeded buffer limit")
		}
		if runErr == nil {
			t.Fatalf("infer run with wrong key unexpectedly succeeded with exit code 0")
		}
		var exitErr *exec.ExitError
		if !errors.As(runErr, &exitErr) || exitErr.ExitCode() == 0 {
			t.Fatalf("infer run did not fail with concrete non-zero ExitError: %v", runErr)
		}

		// Verify fake gateway received exact 1 unauthorized request with exact route and model
		facts := gw.getFacts()
		if len(facts) != 1 {
			t.Fatalf("expected exact 1 request to fake gateway, got %d", len(facts))
		}
		if facts[0].Method != http.MethodPost || facts[0].Path != "/v1/chat/completions" {
			t.Fatalf("unexpected route for auth failure: %s %s", facts[0].Method, facts[0].Path)
		}
		if !facts[0].AuthPresent {
			t.Fatalf("expected AuthPresent=true on auth failure request")
		}
		if facts[0].AuthMatched {
			t.Fatalf("auth fact matched unexpectedly with wrong key")
		}
		if facts[0].Model != "google-gemini/gemini-2.5-flash" {
			t.Fatalf("auth failure request model corrupted: got %q want %q", facts[0].Model, "google-gemini/gemini-2.5-flash")
		}

		// Dual sentinel redaction: neither correctGatewayKey nor wrongGatewayKey may appear in stdout or stderr
		outBytes := stdoutInfer.Bytes()
		errBytes := stderrInfer.Bytes()

		if bytes.Contains(outBytes, []byte(wrongGatewayKey)) || bytes.Contains(errBytes, []byte(wrongGatewayKey)) {
			t.Fatalf("wrongGatewayKey sentinel leaked in command output")
		}
		if bytes.Contains(outBytes, []byte(correctGatewayKey)) || bytes.Contains(errBytes, []byte(correctGatewayKey)) {
			t.Fatalf("correctGatewayKey sentinel leaked in command output")
		}
	})
}
