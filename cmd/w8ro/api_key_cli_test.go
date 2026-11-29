package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/testhome"
)

type fakeAPIKeyComposer struct {
	management *app.APIKeyManagement
	err        error
	called     bool
}

func (f *fakeAPIKeyComposer) Compose(_ context.Context) (*app.APIKeyManagement, func(), error) {
	f.called = true
	if f.err != nil {
		return nil, nil, f.err
	}
	return f.management, nil, nil
}

type testAccountCredential struct{ disposed bool }

func (*testAccountCredential) String() string   { return "[REDACTED]" }
func (*testAccountCredential) GoString() string { return "[REDACTED]" }
func (*testAccountCredential) Format(state fmt.State, _ rune) {
	_, _ = io.WriteString(state, "[REDACTED]")
}
func (*testAccountCredential) MarshalJSON() ([]byte, error) {
	return nil, fmt.Errorf("not_serializable")
}
func (c *testAccountCredential) Dispose() { c.disposed = true }

type memoryTestRepo struct {
	mu       sync.Mutex
	snapshot app.StateSnapshot
	commits  []app.CommitRequest
}

func cloneTestSnapshot(snapshot app.StateSnapshot) app.StateSnapshot {
	snapshot.Accounts = append([]app.StateAccount(nil), snapshot.Accounts...)
	clonedPlatforms := make([]app.PlatformCredential, len(snapshot.PlatformCredentials))
	for i, p := range snapshot.PlatformCredentials {
		clonedPlatforms[i] = p
		if p.GatewayKey != nil {
			_ = p.GatewayKey.UseBytes(func(b []byte) error {
				k, _ := app.NewPlatformGatewayKey(b)
				clonedPlatforms[i].GatewayKey = k
				return nil
			})
		}
	}
	snapshot.PlatformCredentials = clonedPlatforms
	snapshot.GenericAPIKeys = append([]app.GenericAPIKey(nil), snapshot.GenericAPIKeys...)
	if snapshot.ManagementCredential != nil {
		clone, _ := snapshot.ManagementCredential.Clone()
		snapshot.ManagementCredential = clone
	}
	return snapshot
}

func (m *memoryTestRepo) Load(_ context.Context) (app.StateSnapshot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return cloneTestSnapshot(m.snapshot), nil
}

func (m *memoryTestRepo) Dispose() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.snapshot.Dispose()
}

func (m *memoryTestRepo) Commit(_ context.Context, req app.CommitRequest) (app.CommitResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.commits = append(m.commits, req)

	if req.KeyMutation != nil {
		switch req.KeyMutation.Type {
		case app.KeyMutationCreate:
			snap := cloneTestSnapshot(m.snapshot)
			snap.Revision++
			snap.SchemaVersion = 2
			if snap.ManagementCredential == nil {
				mgmt, err := app.NewManagementCredential(bytes.Repeat([]byte{0x55}, 32))
				if err != nil {
					return app.CommitResult{}, err
				}
				snap.ManagementCredential = mgmt
			}
			snap.GenericAPIKeys = append(snap.GenericAPIKeys, *req.KeyMutation.CreatedKey)
			oldSnap := m.snapshot
			m.snapshot = snap
			oldSnap.Dispose()
			return app.CommitResult{Changed: true, Snapshot: cloneTestSnapshot(snap)}, nil
		case app.KeyMutationDelete:
			found := false
			for _, k := range m.snapshot.GenericAPIKeys {
				if req.KeyMutation.DeleteID != nil && k.ID == *req.KeyMutation.DeleteID {
					found = true
					break
				}
			}
			if !found {
				return app.CommitResult{Changed: false, Snapshot: cloneTestSnapshot(m.snapshot)}, nil
			}
			snap := cloneTestSnapshot(m.snapshot)
			snap.Revision++
			newKeys := make([]app.GenericAPIKey, 0, len(snap.GenericAPIKeys)-1)
			for _, k := range snap.GenericAPIKeys {
				if req.KeyMutation.DeleteID != nil && k.ID == *req.KeyMutation.DeleteID {
					continue
				}
				newKeys = append(newKeys, k)
			}
			snap.GenericAPIKeys = newKeys
			oldSnap := m.snapshot
			m.snapshot = snap
			oldSnap.Dispose()
			return app.CommitResult{Changed: true, Snapshot: cloneTestSnapshot(snap)}, nil
		}
	}
	snap := cloneTestSnapshot(m.snapshot)
	snap.Revision++
	oldSnap := m.snapshot
	m.snapshot = snap
	oldSnap.Dispose()
	return app.CommitResult{Changed: true, Snapshot: cloneTestSnapshot(snap)}, nil
}

func testFixedTime() time.Time {
	return time.Date(2026, 10, 11, 12, 0, 0, 0, time.UTC)
}

func makeTestMgmt(t *testing.T) *app.ManagementCredential {
	t.Helper()
	mgmt, err := app.NewManagementCredential(bytes.Repeat([]byte{0x55}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return mgmt
}

func TestProductionAPIKeyComposerUsesValidHome(t *testing.T) {
	home := testhome.PrivateDir(t, ".api-key-compose-")
	for _, test := range []struct {
		name      string
		home      string
		available bool
	}{
		{"missing home", "", false},
		{"relative home", "relative", false},
		{"private home", home, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("HOME", test.home)
			management, cleanup, err := (productionAPIKeyComposer{}).Compose(t.Context())
			if cleanup != nil {
				t.Cleanup(cleanup)
				t.Fatal("API key composition returned an unexpected cleanup")
			}
			if !test.available {
				if management != nil || !errors.Is(err, commandError(codeAPIKeyUnavailable)) {
					t.Fatalf("invalid home: service present = %t, error = %v", management != nil, err)
				}
				return
			}
			if err != nil || management == nil {
				t.Fatalf("valid home: service present = %t, error = %v", management != nil, err)
			}
			keys, err := management.List(t.Context())
			if err != nil || len(keys) != 0 {
				t.Fatalf("empty home listed %d keys: %v", len(keys), err)
			}
			if entries, err := os.ReadDir(home); err != nil || len(entries) != 0 {
				t.Fatalf("compose and list changed the fixture home: entries = %d, error = %v", len(entries), err)
			}
		})
	}
}

func TestOutputIsTerminalRejectsNonTerminalWriters(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = reader.Close()
		_ = writer.Close()
	})
	for _, test := range []struct {
		name   string
		output io.Writer
	}{
		{"nil", nil},
		{"buffer", &bytes.Buffer{}},
		{"nil file", (*os.File)(nil)},
		{"pipe", writer},
	} {
		t.Run(test.name, func(t *testing.T) {
			if outputIsTerminal(test.output) {
				t.Fatal("non-terminal output reported as a terminal")
			}
		})
	}
}

func TestAPIKeyCLI_ArgumentParsing(t *testing.T) {
	nonTerminal := func(io.Writer) bool { return false }
	terminal := func(io.Writer) bool { return true }

	tests := []struct {
		name        string
		args        []string
		isTerminal  func(io.Writer) bool
		wantExit    int
		wantStderr  string
		wantStdout  string
		wantCompose bool
	}{
		{
			name:        "no arguments",
			args:        []string{},
			isTerminal:  terminal,
			wantExit:    0,
			wantStdout:  app.CommandHelp("api-key"),
			wantCompose: false,
		},
		{
			name:        "help subcommand",
			args:        []string{"help"},
			isTerminal:  terminal,
			wantExit:    0,
			wantStdout:  app.CommandHelp("api-key"),
			wantCompose: false,
		},
		{
			name:        "short help flag",
			args:        []string{"-h"},
			isTerminal:  terminal,
			wantExit:    0,
			wantStdout:  app.CommandHelp("api-key"),
			wantCompose: false,
		},
		{
			name:        "long help flag",
			args:        []string{"--help"},
			isTerminal:  terminal,
			wantExit:    0,
			wantStdout:  app.CommandHelp("api-key"),
			wantCompose: false,
		},
		{
			name:        "help with extra argument",
			args:        []string{"help", "extra"},
			isTerminal:  terminal,
			wantExit:    2,
			wantStderr:  "w8ro: invalid_arguments\nRun 'w8ro api-key --help' for usage.\n",
			wantCompose: false,
		},
		{
			name:        "short help with extra argument",
			args:        []string{"-h", "extra"},
			isTerminal:  terminal,
			wantExit:    2,
			wantStderr:  "w8ro: invalid_arguments\nRun 'w8ro api-key --help' for usage.\n",
			wantCompose: false,
		},
		{
			name:        "long help with extra argument",
			args:        []string{"--help", "extra"},
			isTerminal:  terminal,
			wantExit:    2,
			wantStderr:  "w8ro: invalid_arguments\nRun 'w8ro api-key --help' for usage.\n",
			wantCompose: false,
		},
		{
			name:        "unknown subcommand",
			args:        []string{"revoke"},
			isTerminal:  terminal,
			wantExit:    2,
			wantStderr:  "w8ro: invalid_arguments\nRun 'w8ro api-key --help' for usage.\n",
			wantCompose: false,
		},
		{
			name:        "create missing name flag",
			args:        []string{"create"},
			isTerminal:  terminal,
			wantExit:    2,
			wantStderr:  "w8ro: invalid_arguments\nRun 'w8ro api-key create --help' for usage.\n",
			wantCompose: false,
		},
		{
			name:        "create missing name value",
			args:        []string{"create", "--name"},
			isTerminal:  terminal,
			wantExit:    2,
			wantStderr:  "w8ro: invalid_arguments\nRun 'w8ro api-key create --help' for usage.\n",
			wantCompose: false,
		},
		{
			name:        "create duplicate name flag",
			args:        []string{"create", "--name", "first", "--name", "second"},
			isTerminal:  terminal,
			wantExit:    2,
			wantStderr:  "w8ro: invalid_arguments\nRun 'w8ro api-key create --help' for usage.\n",
			wantCompose: false,
		},
		{
			name:        "create duplicate show-key flag",
			args:        []string{"create", "--name", "valid", "--show-key", "--show-key"},
			isTerminal:  terminal,
			wantExit:    2,
			wantStderr:  "w8ro: invalid_arguments\nRun 'w8ro api-key create --help' for usage.\n",
			wantCompose: false,
		},
		{
			name:        "create unknown flag",
			args:        []string{"create", "--name", "valid", "--unknown"},
			isTerminal:  terminal,
			wantExit:    2,
			wantStderr:  "w8ro: invalid_arguments\nRun 'w8ro api-key create --help' for usage.\n",
			wantCompose: false,
		},
		{
			name:        "create empty name",
			args:        []string{"create", "--name", ""},
			isTerminal:  terminal,
			wantExit:    2,
			wantStderr:  "w8ro: invalid_arguments\nRun 'w8ro api-key create --help' for usage.\n",
			wantCompose: false,
		},
		{
			name:        "create leading space name",
			args:        []string{"create", "--name", " leading"},
			isTerminal:  terminal,
			wantExit:    2,
			wantStderr:  "w8ro: invalid_arguments\nRun 'w8ro api-key create --help' for usage.\n",
			wantCompose: false,
		},
		{
			name:        "create trailing space name",
			args:        []string{"create", "--name", "trailing "},
			isTerminal:  terminal,
			wantExit:    2,
			wantStderr:  "w8ro: invalid_arguments\nRun 'w8ro api-key create --help' for usage.\n",
			wantCompose: false,
		},
		{
			name:        "create newline in name",
			args:        []string{"create", "--name", "foo\nbar"},
			isTerminal:  terminal,
			wantExit:    2,
			wantStderr:  "w8ro: invalid_arguments\nRun 'w8ro api-key create --help' for usage.\n",
			wantCompose: false,
		},
		{
			name:        "create CR in name",
			args:        []string{"create", "--name", "foo\rbar"},
			isTerminal:  terminal,
			wantExit:    2,
			wantStderr:  "w8ro: invalid_arguments\nRun 'w8ro api-key create --help' for usage.\n",
			wantCompose: false,
		},
		{
			name:        "create tab in name",
			args:        []string{"create", "--name", "foo\tbar"},
			isTerminal:  terminal,
			wantExit:    2,
			wantStderr:  "w8ro: invalid_arguments\nRun 'w8ro api-key create --help' for usage.\n",
			wantCompose: false,
		},
		{
			name:        "create ANSI escape in name",
			args:        []string{"create", "--name", "foo\x1b[31mbar"},
			isTerminal:  terminal,
			wantExit:    2,
			wantStderr:  "w8ro: invalid_arguments\nRun 'w8ro api-key create --help' for usage.\n",
			wantCompose: false,
		},
		{
			name:        "create name exceeds 256 bytes",
			args:        []string{"create", "--name", strings.Repeat("a", 257)},
			isTerminal:  terminal,
			wantExit:    2,
			wantStderr:  "w8ro: invalid_arguments\nRun 'w8ro api-key create --help' for usage.\n",
			wantCompose: false,
		},
		{
			name:        "create non-TTY missing show-key",
			args:        []string{"create", "--name", "my-key"},
			isTerminal:  nonTerminal,
			wantExit:    2,
			wantStderr:  "w8ro: invalid_arguments\nRun 'w8ro api-key create --help' for usage.\n",
			wantCompose: false,
		},
		{
			name:        "list duplicate json flag",
			args:        []string{"list", "--json", "--json"},
			isTerminal:  terminal,
			wantExit:    2,
			wantStderr:  "w8ro: invalid_arguments\nRun 'w8ro api-key list --help' for usage.\n",
			wantCompose: false,
		},
		{
			name:        "list unknown argument",
			args:        []string{"list", "extra"},
			isTerminal:  terminal,
			wantExit:    2,
			wantStderr:  "w8ro: invalid_arguments\nRun 'w8ro api-key list --help' for usage.\n",
			wantCompose: false,
		},
		{
			name:        "delete missing key id",
			args:        []string{"delete"},
			isTerminal:  terminal,
			wantExit:    2,
			wantStderr:  "w8ro: invalid_arguments\nRun 'w8ro api-key delete --help' for usage.\n",
			wantCompose: false,
		},
		{
			name:        "delete extra argument",
			args:        []string{"delete", "key1", "key2"},
			isTerminal:  terminal,
			wantExit:    2,
			wantStderr:  "w8ro: invalid_arguments\nRun 'w8ro api-key delete --help' for usage.\n",
			wantCompose: false,
		},
		{
			name:        "delete invalid key id with symbols",
			args:        []string{"delete", "-key-starts-with-hyphen"},
			isTerminal:  terminal,
			wantExit:    2,
			wantStderr:  "w8ro: invalid_arguments\nRun 'w8ro api-key delete --help' for usage.\n",
			wantCompose: false,
		},
		{
			name:        "delete key id exceeds 64 bytes (65 bytes)",
			args:        []string{"delete", strings.Repeat("a", 65)},
			isTerminal:  terminal,
			wantExit:    2,
			wantStderr:  "w8ro: invalid_arguments\nRun 'w8ro api-key delete --help' for usage.\n",
			wantCompose: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			composer := &fakeAPIKeyComposer{}
			var stdout, stderr bytes.Buffer
			code := runAPIKeyCommandWithTerminal(
				tt.args,
				&bytes.Buffer{},
				&stdout,
				&stderr,
				composer,
				tt.isTerminal,
			)
			if code != tt.wantExit {
				t.Errorf("exit code = %d, want %d", code, tt.wantExit)
			}
			if stderr.String() != tt.wantStderr {
				t.Errorf("stderr = %q, want %q", stderr.String(), tt.wantStderr)
			}
			if stdout.String() != tt.wantStdout {
				t.Errorf("stdout = %q, want %q", stdout.String(), tt.wantStdout)
			}
			if composer.called != tt.wantCompose {
				t.Errorf("composer called = %v, want %v", composer.called, tt.wantCompose)
			}
		})
	}
}

type testFailingWriter struct {
	maxBytes int
	err      error
}

func (w *testFailingWriter) Write(p []byte) (int, error) {
	if w.maxBytes > 0 && len(p) > w.maxBytes {
		return w.maxBytes, w.err
	}
	return 0, w.err
}

func TestAPIKeyCLI_HelpWriteFailure(t *testing.T) {
	composer := &fakeAPIKeyComposer{}
	var stderr bytes.Buffer
	fw := &testFailingWriter{err: errors.New("write_failure")}
	code := runAPIKeyCommandWithTerminal(
		[]string{"--help"},
		&bytes.Buffer{},
		fw,
		&stderr,
		composer,
		func(io.Writer) bool { return true },
	)
	if code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	if stderr.String() != "" {
		t.Fatalf("stderr = %q, want %q", stderr.String(), "w8ro: api_key_unavailable\n")
	}
	if composer.called {
		t.Fatal("composer must not be called on help write failure")
	}
}

func TestAPIKeyCLI_CreateSuccessAndOwnership(t *testing.T) {
	repo := &memoryTestRepo{snapshot: app.StateSnapshot{SchemaVersion: 1, Revision: 1}}
	defer repo.Dispose()
	mgmt, err := app.NewAPIKeyManagement(repo, testFixedTime, nil)
	if err != nil {
		t.Fatal(err)
	}

	composer := &fakeAPIKeyComposer{management: mgmt}

	// 1. Non-TTY with --show-key succeeds
	var stdout, stderr bytes.Buffer
	code := runAPIKeyCommandWithTerminal(
		[]string{"create", "--name", "test-key-1", "--show-key"},
		&bytes.Buffer{},
		&stdout,
		&stderr,
		composer,
		func(io.Writer) bool { return false },
	)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr = %q", code, stderr.String())
	}
	if stderr.Len() != 0 {
		t.Fatalf("stderr should be empty, got: %q", stderr.String())
	}
	outputLines := strings.Split(stdout.String(), "\n")
	if len(outputLines) != 3 || outputLines[2] != "" {
		t.Fatalf("expected exact 2 LF-terminated lines, got line_count=%d trailing_len=%d", len(outputLines), len(outputLines[len(outputLines)-1]))
	}
	if !strings.HasPrefix(outputLines[0], "key_id ") {
		t.Fatalf("line 1 must start with 'key_id ', got len=%d", len(outputLines[0]))
	}
	if !strings.HasPrefix(outputLines[1], "api_key ") {
		t.Fatalf("line 2 must start with 'api_key ', got len=%d", len(outputLines[1]))
	}
	keyID := strings.TrimPrefix(outputLines[0], "key_id ")
	rawKey := strings.TrimPrefix(outputLines[1], "api_key ")
	if len(keyID) != 32 {
		t.Fatalf("key_id length = %d, want 32", len(keyID))
	}
	if len(rawKey) != 43 {
		t.Fatalf("api_key length = %d, want 43", len(rawKey))
	}

	// 2. Simulated TTY without --show-key succeeds
	stdout.Reset()
	stderr.Reset()
	code = runAPIKeyCommandWithTerminal(
		[]string{"create", "--name", "test-key-2"},
		&bytes.Buffer{},
		&stdout,
		&stderr,
		composer,
		func(io.Writer) bool { return true },
	)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr = %q", code, stderr.String())
	}
	if stderr.Len() != 0 {
		t.Fatalf("stderr should be empty, got: %q", stderr.String())
	}
}

type failingWriter struct {
	shortAt int
	written int
	err     error
}

func (w *failingWriter) Write(p []byte) (n int, err error) {
	if w.shortAt > 0 && len(p) > w.shortAt {
		w.written += w.shortAt
		return w.shortAt, w.err
	}
	if w.err != nil {
		return 0, w.err
	}
	return len(p), nil
}

func TestAPIKeyCLI_CreateOutputFailure(t *testing.T) {
	mgmtCred := makeTestMgmt(t)
	repo := &memoryTestRepo{snapshot: app.StateSnapshot{SchemaVersion: 2, Revision: 2, ManagementCredential: mgmtCred}}
	defer repo.Dispose()
	mgmt, err := app.NewAPIKeyManagement(repo, testFixedTime, nil)
	if err != nil {
		t.Fatal(err)
	}
	composer := &fakeAPIKeyComposer{management: mgmt}

	// Short write with nil error
	shortWriter := &failingWriter{shortAt: 10, err: nil}
	var stderr bytes.Buffer
	code := runAPIKeyCommandWithTerminal(
		[]string{"create", "--name", "fail-key", "--show-key"},
		&bytes.Buffer{},
		shortWriter,
		&stderr,
		composer,
		func(io.Writer) bool { return false },
	)
	if code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	if !strings.HasPrefix(stderr.String(), "w8ro: api_key_output_failed: attempt_key_id=") {
		t.Fatalf("stderr should start with 'w8ro: api_key_output_failed: attempt_key_id=', got: %q", stderr.String())
	}

	// Short write with I/O error
	shortWriterErr := &failingWriter{shortAt: 5, err: io.ErrShortWrite}
	stderr.Reset()
	code = runAPIKeyCommandWithTerminal(
		[]string{"create", "--name", "fail-key-2", "--show-key"},
		&bytes.Buffer{},
		shortWriterErr,
		&stderr,
		composer,
		func(io.Writer) bool { return false },
	)
	if code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	if !strings.HasPrefix(stderr.String(), "w8ro: api_key_output_failed: attempt_key_id=") {
		t.Fatalf("stderr should start with 'w8ro: api_key_output_failed: attempt_key_id=', got: %q", stderr.String())
	}
}

func TestAPIKeyCLI_ListTextAndJSON(t *testing.T) {
	label1, _ := accounts.ParseDisplayLabel("Key Alpha")
	label2, _ := accounts.ParseDisplayLabel("Key \"Beta\" with quotes")
	id1, _ := app.ParseGenericAPIKeyID("00000000000000000000000000000001")
	id2, _ := app.ParseGenericAPIKeyID("00000000000000000000000000000002")
	time1, _ := accounts.ParseTimestamp("2026-10-10T10:00:00Z")
	time2, _ := accounts.ParseTimestamp("2026-10-10T12:00:00Z")

	v1Verifier, _ := app.NewGenericAPIKeyVerifierFromRaw([]byte("0123456789012345678901234567890123456789012"))
	mgmtCred := makeTestMgmt(t)

	repo := &memoryTestRepo{
		snapshot: app.StateSnapshot{
			SchemaVersion:        2,
			Revision:             2,
			ManagementCredential: mgmtCred,
			GenericAPIKeys: []app.GenericAPIKey{
				{ID: id2, Name: label2, CreatedAt: time2, Verifier: v1Verifier},
				{ID: id1, Name: label1, CreatedAt: time1, Verifier: v1Verifier},
			},
		},
	}
	defer repo.Dispose()
	mgmt, _ := app.NewAPIKeyManagement(repo, testFixedTime, nil)
	composer := &fakeAPIKeyComposer{management: mgmt}

	// 1. List text: deterministic order (created_at asc) with safely quoted names
	var stdout, stderr bytes.Buffer
	code := runAPIKeyCommandWithTerminal(
		[]string{"list"},
		&bytes.Buffer{},
		&stdout,
		&stderr,
		composer,
		func(io.Writer) bool { return false },
	)
	if code != 0 {
		t.Fatalf("list text exit = %d, want 0; stderr = %q", code, stderr.String())
	}
	expectedText := "api_key 00000000000000000000000000000001 name=\"Key Alpha\" created_at=2026-10-10T10:00:00Z\n" +
		"api_key 00000000000000000000000000000002 name=\"Key \\\"Beta\\\" with quotes\" created_at=2026-10-10T12:00:00Z\n"
	if stdout.String() != expectedText {
		t.Fatalf("list text = %q, want %q", stdout.String(), expectedText)
	}

	// 2. List JSON: exact schema_version=1 and keys array
	stdout.Reset()
	stderr.Reset()
	code = runAPIKeyCommandWithTerminal(
		[]string{"list", "--json"},
		&bytes.Buffer{},
		&stdout,
		&stderr,
		composer,
		func(io.Writer) bool { return false },
	)
	if code != 0 {
		t.Fatalf("list json exit = %d, want 0; stderr = %q", code, stderr.String())
	}
	const expectedPopulatedJSON = `{
  "schema_version": 1,
  "keys": [
    {
      "key_id": "00000000000000000000000000000001",
      "name": "Key Alpha",
      "created_at": "2026-10-10T10:00:00Z"
    },
    {
      "key_id": "00000000000000000000000000000002",
      "name": "Key \"Beta\" with quotes",
      "created_at": "2026-10-10T12:00:00Z"
    }
  ]
}
`
	if stdout.String() != expectedPopulatedJSON || stderr.Len() != 0 {
		t.Fatalf("populated JSON formatting = %q/%q", stdout.String(), stderr.String())
	}
	var doc apiKeyListJSON
	if err := json.Unmarshal(stdout.Bytes(), &doc); err != nil {
		t.Fatalf("unmarshal list json: %v", err)
	}
	if doc.SchemaVersion != 1 {
		t.Fatalf("schema_version = %d, want 1", doc.SchemaVersion)
	}
	if len(doc.Keys) != 2 {
		t.Fatalf("len(keys) = %d, want 2", len(doc.Keys))
	}
	if doc.Keys[0].KeyID != "00000000000000000000000000000001" || doc.Keys[0].Name != "Key Alpha" {
		t.Fatalf("doc.Keys[0] mismatch: %+v", doc.Keys[0])
	}

	// 3. Empty list text
	repoEmpty := &memoryTestRepo{snapshot: app.StateSnapshot{SchemaVersion: 2, Revision: 1, ManagementCredential: makeTestMgmt(t)}}
	defer repoEmpty.Dispose()
	mgmtEmpty, _ := app.NewAPIKeyManagement(repoEmpty, testFixedTime, nil)
	composerEmpty := &fakeAPIKeyComposer{management: mgmtEmpty}

	stdout.Reset()
	stderr.Reset()
	code = runAPIKeyCommandWithTerminal(
		[]string{"list"},
		&bytes.Buffer{},
		&stdout,
		&stderr,
		composerEmpty,
		func(io.Writer) bool { return false },
	)
	if code != 0 || stdout.String() != "api_keys_empty\n" {
		t.Fatalf("empty list text = (%d, %q), want (0, %q)", code, stdout.String(), "api_keys_empty\n")
	}

	// 4. Empty list JSON: schema_version=1, keys: []
	stdout.Reset()
	stderr.Reset()
	code = runAPIKeyCommandWithTerminal(
		[]string{"list", "--json"},
		&bytes.Buffer{},
		&stdout,
		&stderr,
		composerEmpty,
		func(io.Writer) bool { return false },
	)
	if code != 0 {
		t.Fatalf("empty list json exit = %d, want 0", code)
	}
	expectedEmptyJSON := "{\n  \"schema_version\": 1,\n  \"keys\": []\n}\n"
	if stdout.String() != expectedEmptyJSON {
		t.Fatalf("empty list json = %q, want %q", stdout.String(), expectedEmptyJSON)
	}
}

func TestAPIKeyCLI_Delete(t *testing.T) {
	label, _ := accounts.ParseDisplayLabel("Delete Target")
	id1, _ := app.ParseGenericAPIKeyID("00000000000000000000000000000001")
	now, _ := accounts.ParseTimestamp("2026-10-10T10:00:00Z")
	verifier, _ := app.NewGenericAPIKeyVerifierFromRaw([]byte("0123456789012345678901234567890123456789012"))
	mgmtCred := makeTestMgmt(t)

	repo := &memoryTestRepo{
		snapshot: app.StateSnapshot{
			SchemaVersion:        2,
			Revision:             2,
			ManagementCredential: mgmtCred,
			GenericAPIKeys: []app.GenericAPIKey{
				{ID: id1, Name: label, CreatedAt: now, Verifier: verifier},
			},
		},
	}
	defer repo.Dispose()
	mgmt, _ := app.NewAPIKeyManagement(repo, testFixedTime, nil)
	composer := &fakeAPIKeyComposer{management: mgmt}

	// Delete existing key
	var stdout, stderr bytes.Buffer
	code := runAPIKeyCommandWithTerminal(
		[]string{"delete", "00000000000000000000000000000001"},
		&bytes.Buffer{},
		&stdout,
		&stderr,
		composer,
		func(io.Writer) bool { return false },
	)
	if code != 0 || stdout.String() != "api_key_deleted 00000000000000000000000000000001\n" {
		t.Fatalf("delete existing = (%d, %q), want (0, api_key_deleted ...)", code, stdout.String())
	}

	// Idempotent delete for missing key with valid 1-byte ID
	stdout.Reset()
	stderr.Reset()
	code = runAPIKeyCommandWithTerminal(
		[]string{"delete", "a"},
		&bytes.Buffer{},
		&stdout,
		&stderr,
		composer,
		func(io.Writer) bool { return false },
	)
	if code != 0 || stdout.String() != "api_key_deleted a\n" {
		t.Fatalf("delete 1-byte missing = (%d, %q), want (0, api_key_deleted a\n)", code, stdout.String())
	}

	// Idempotent delete for missing key with valid 64-byte ID
	id64 := strings.Repeat("b", 64)
	stdout.Reset()
	stderr.Reset()
	code = runAPIKeyCommandWithTerminal(
		[]string{"delete", id64},
		&bytes.Buffer{},
		&stdout,
		&stderr,
		composer,
		func(io.Writer) bool { return false },
	)
	if code != 0 || stdout.String() != "api_key_deleted "+id64+"\n" {
		t.Fatalf("delete 64-byte missing = (%d, %q), want (0, api_key_deleted %s\n)", code, stdout.String(), id64)
	}
}

func TestAPIKeyCLI_Delete_MissingTargetNoOpAndRevisionUnchanged(t *testing.T) {
	label, _ := accounts.ParseDisplayLabel("Retained Key")
	id1, _ := app.ParseGenericAPIKeyID("00000000000000000000000000000001")
	now, _ := accounts.ParseTimestamp("2026-10-10T10:00:00Z")
	verifier, _ := app.NewGenericAPIKeyVerifierFromRaw([]byte("0123456789012345678901234567890123456789012"))
	mgmtCred := makeTestMgmt(t)

	repo := &memoryTestRepo{
		snapshot: app.StateSnapshot{
			SchemaVersion:        2,
			Revision:             42,
			ManagementCredential: mgmtCred,
			GenericAPIKeys: []app.GenericAPIKey{
				{ID: id1, Name: label, CreatedAt: now, Verifier: verifier},
			},
		},
	}
	defer repo.Dispose()
	mgmt, _ := app.NewAPIKeyManagement(repo, testFixedTime, nil)
	composer := &fakeAPIKeyComposer{management: mgmt}

	var stdout, stderr bytes.Buffer
	code := runAPIKeyCommandWithTerminal(
		[]string{"delete", "nonexistent-key-target"},
		&bytes.Buffer{},
		&stdout,
		&stderr,
		composer,
		func(io.Writer) bool { return false },
	)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	if stdout.String() != "api_key_deleted nonexistent-key-target\n" {
		t.Fatalf("stdout = %q, want api_key_deleted nonexistent-key-target\n", stdout.String())
	}
	if stderr.Len() != 0 {
		t.Fatalf("stderr = %q, want empty", stderr.String())
	}

	snap, err := repo.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Dispose()
	if snap.Revision != 42 {
		t.Fatalf("revision changed = %d, want 42", snap.Revision)
	}
	if len(snap.GenericAPIKeys) != 1 || snap.GenericAPIKeys[0].ID != id1 {
		t.Fatalf("generic api keys mutated: %v", snap.GenericAPIKeys)
	}
}

func TestAPIKeyCLI_FixtureReplacementOwnership(t *testing.T) {
	oldManagement := makeTestMgmt(t)
	defer oldManagement.Dispose()
	id, _ := app.ParseGenericAPIKeyID("sentinel-existing")
	name, _ := accounts.ParseDisplayLabel("Sentinel")
	created, _ := accounts.ParseTimestamp("2026-10-10T10:00:00Z")
	verifier, _ := app.NewGenericAPIKeyVerifierFromRaw(bytes.Repeat([]byte{'S'}, 43))
	repo := &memoryTestRepo{
		snapshot: app.StateSnapshot{
			SchemaVersion:        2,
			Revision:             1,
			ManagementCredential: oldManagement,
			GenericAPIKeys: []app.GenericAPIKey{
				{ID: id, Name: name, CreatedAt: created, Verifier: verifier},
			},
		},
	}
	defer repo.Dispose()

	result, err := repo.Commit(context.Background(), app.CommitRequest{
		ExpectedRevision: 1,
		KeyMutation: &app.KeyMutation{
			Type:     app.KeyMutationDelete,
			DeleteID: &id,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	result.Snapshot.Dispose()
	repo.Dispose()
	if oldManagement.Validate() == nil {
		t.Error("fixture overwrote an owned management credential without disposing it; repo.Dispose() cannot reach it")
	}
}

func TestAPIKeyCLI_Delete_MissingTargetNoOpCleanup(t *testing.T) {
	mgmt := makeTestMgmt(t)
	defer mgmt.Dispose()
	repo := &memoryTestRepo{
		snapshot: app.StateSnapshot{
			SchemaVersion:        2,
			Revision:             10,
			ManagementCredential: mgmt,
		},
	}
	defer repo.Dispose()
	missingID, _ := app.ParseGenericAPIKeyID("missing-target-id")
	result, err := repo.Commit(context.Background(), app.CommitRequest{
		ExpectedRevision: 10,
		KeyMutation: &app.KeyMutation{
			Type:     app.KeyMutationDelete,
			DeleteID: &missingID,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Changed {
		t.Fatal("missing target delete must return Changed: false")
	}
	result.Snapshot.Dispose()
	// Before repo.Dispose(), mgmt in snapshot must remain valid
	if mgmt.Validate() != nil {
		t.Fatal("management credential must remain valid after no-op delete")
	}
	repo.Dispose()
	// After repo.Dispose(), mgmt must be disposed
	if mgmt.Validate() == nil {
		t.Fatal("management credential must be disposed by repo.Dispose()")
	}
}

type panickingWriter struct {
	panicValue any
	retained   []byte
}

func (w *panickingWriter) Write(p []byte) (int, error) {
	w.retained = p
	panic(w.panicValue)
}

type panickingComposer struct {
	panicValue any
}

func (p *panickingComposer) Compose(_ context.Context) (*app.APIKeyManagement, func(), error) {
	panic(p.panicValue)
}

func TestAPIKeyCLI_PanicPropagationAndZeroization(t *testing.T) {
	t.Run("composer panic propagates", func(t *testing.T) {
		panickingComp := &panickingComposer{
			panicValue: "COMPOSER_PANIC_SECRET_SENTINEL",
		}
		var stdout, stderr bytes.Buffer
		panicked := false
		func() {
			defer func() {
				if recover() != nil {
					panicked = true
				}
			}()
			_ = runAPIKeyCommandWithTerminal(
				[]string{"list"},
				&bytes.Buffer{},
				&stdout,
				&stderr,
				panickingComp,
				func(io.Writer) bool { return false },
			)
		}()
		if !panicked {
			t.Fatal("expected composer panic to propagate")
		}
	})

	t.Run("post-commit writer panic propagates and zeros buffer", func(t *testing.T) {
		repo := &memoryTestRepo{snapshot: app.StateSnapshot{SchemaVersion: 1, Revision: 1}}
		defer repo.Dispose()
		mgmt, err := app.NewAPIKeyManagement(repo, testFixedTime, nil)
		if err != nil {
			t.Fatal(err)
		}
		composer := &fakeAPIKeyComposer{management: mgmt}

		pw := &panickingWriter{panicValue: "WRITER_PANIC_RAW_SENTINEL"}
		var stderr bytes.Buffer
		panicked := false
		func() {
			defer func() {
				if recover() != nil {
					panicked = true
				}
			}()
			_ = runAPIKeyCommandWithTerminal(
				[]string{"create", "--name", "panicking-writer-key", "--show-key"},
				&bytes.Buffer{},
				pw,
				&stderr,
				composer,
				func(io.Writer) bool { return false },
			)
		}()
		if !panicked {
			t.Fatal("expected writer panic to propagate")
		}

		snap, err := repo.Load(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer snap.Dispose()
		if len(snap.GenericAPIKeys) != 1 {
			t.Fatalf("key was not committed: %d keys", len(snap.GenericAPIKeys))
		}

		// Retained buffer must have been zeroed by defer clear(outBuf).
		if len(pw.retained) == 0 {
			t.Fatal("panicking writer did not receive output buffer")
		}
		for i, b := range pw.retained {
			if b != 0 {
				t.Fatalf("byte at index %d was not cleared: %d", i, b)
			}
		}
	})
}

type failingRepo struct {
	err error
}

func (f *failingRepo) Load(context.Context) (app.StateSnapshot, error) {
	return app.StateSnapshot{}, f.err
}

func (f *failingRepo) Commit(context.Context, app.CommitRequest) (app.CommitResult, error) {
	return app.CommitResult{}, f.err
}

type commitFailingRepo struct {
	snapshot  app.StateSnapshot
	commitErr error
}

func (r *commitFailingRepo) Load(context.Context) (app.StateSnapshot, error) {
	return cloneTestSnapshot(r.snapshot), nil
}

func (r *commitFailingRepo) Commit(context.Context, app.CommitRequest) (app.CommitResult, error) {
	return app.CommitResult{}, r.commitErr
}

func TestAPIKeyCLI_ErrorSanitizationAndControlledCancellation(t *testing.T) {
	t.Run("commit uncertain create attempt error sanitization", func(t *testing.T) {
		repo := &commitFailingRepo{
			snapshot:  app.StateSnapshot{SchemaVersion: 1, Revision: 1},
			commitErr: errors.New("raw db write timeout with secret_token_xyz"),
		}
		mgmt, err := app.NewAPIKeyManagement(repo, testFixedTime, nil)
		if err != nil {
			t.Fatal(err)
		}
		composer := &fakeAPIKeyComposer{management: mgmt}

		var stdout, stderr bytes.Buffer
		code := runAPIKeyCommandWithTerminal(
			[]string{"create", "--name", "valid-label", "--show-key"},
			&bytes.Buffer{},
			&stdout,
			&stderr,
			composer,
			func(io.Writer) bool { return false },
		)
		if code != 1 {
			t.Fatalf("exit code = %d, want 1", code)
		}
		if !strings.HasPrefix(stderr.String(), "w8ro: api_key_create_failed: attempt_key_id=") {
			t.Fatalf("stderr = %q, want w8ro: api_key_create_failed: attempt_key_id=<id> prefix", stderr.String())
		}
		rawID := strings.TrimSuffix(strings.TrimPrefix(stderr.String(), "w8ro: api_key_create_failed: attempt_key_id="), "\n")
		parsedID, idErr := app.ParseGenericAPIKeyID(rawID)
		if idErr != nil || parsedID.String() == "" {
			t.Fatalf("invalid attempt key id formatted in stderr: %q, err: %v", rawID, idErr)
		}
		if strings.Contains(stderr.String(), "secret_token_xyz") {
			t.Fatal("commit uncertain error leaked raw cause text")
		}
	})

	t.Run("capacity exceeded error sanitization", func(t *testing.T) {
		repo := &failingRepo{err: app.ErrKeyCapacityExceeded}
		mgmt, err := app.NewAPIKeyManagement(repo, testFixedTime, nil)
		if err != nil {
			t.Fatal(err)
		}
		composer := &fakeAPIKeyComposer{management: mgmt}

		var stdout, stderr bytes.Buffer
		code := runAPIKeyCommandWithTerminal(
			[]string{"create", "--name", "valid-label", "--show-key"},
			&bytes.Buffer{},
			&stdout,
			&stderr,
			composer,
			func(io.Writer) bool { return false },
		)
		if code != 1 {
			t.Fatalf("exit code = %d, want 1", code)
		}
		if stderr.String() != "w8ro: generic_api_keys_capacity_exceeded\n" {
			t.Fatalf("stderr = %q, want generic_api_keys_capacity_exceeded", stderr.String())
		}
	})

	t.Run("secret bearing composer error sanitization", func(t *testing.T) {
		secretErr := errors.New("underlying transport leaked Bearer SECRET_TOKEN_DO_NOT_REVEAL")
		composer := &fakeAPIKeyComposer{err: secretErr}

		var stdout, stderr bytes.Buffer
		code := runAPIKeyCommandWithTerminal(
			[]string{"list"},
			&bytes.Buffer{},
			&stdout,
			&stderr,
			composer,
			func(io.Writer) bool { return false },
		)
		if code != 1 {
			t.Fatalf("exit code = %d, want 1", code)
		}
		if stderr.String() != "w8ro: api_key_unavailable\n" {
			t.Fatalf("stderr = %q, want api_key_unavailable", stderr.String())
		}
		if strings.Contains(stderr.String(), "SECRET_TOKEN_DO_NOT_REVEAL") {
			t.Fatal("raw composer error leaked secret")
		}
	})

	t.Run("controlled context cancellation during commit after entropy allocation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		repo := &cancelingCommitRepo{cancel: cancel}
		entropy := &retainingEntropyReader{}
		mgmt, err := app.NewAPIKeyManagement(repo, testFixedTime, entropy)
		if err != nil {
			t.Fatal(err)
		}
		name, _ := accounts.ParseDisplayLabel("Sentinel-Canceled")
		var stdout, stderr bytes.Buffer
		code := executeCreate(ctx, mgmt, apiKeyInvocation{name: name}, &stdout, &stderr)
		if code != 1 || stdout.Len() != 0 || repo.commits != 1 {
			t.Fatalf("expected canceled commit to fail with exit 1 without key delivery or retry: code=%d, stdout=%q, commits=%d", code, stdout.String(), repo.commits)
		}
		if !strings.HasPrefix(stderr.String(), "w8ro: api_key_create_failed: attempt_key_id=") {
			t.Fatalf("missing safe attempt identity after cancellation: stderr=%q", stderr.String())
		}
		if len(entropy.buffers) != 2 {
			t.Fatalf("entropy reads = %d, want 2 (key ID + raw key)", len(entropy.buffers))
		}
		for _, b := range entropy.buffers[1] {
			if b != 0 {
				t.Fatal("retained raw entropy buffer was not zeroed")
			}
		}
	})
}

type retainingEntropyReader struct {
	buffers [][]byte
}

func (r *retainingEntropyReader) Read(p []byte) (int, error) {
	r.buffers = append(r.buffers, p)
	for i := range p {
		p[i] = 'S'
	}
	return len(p), nil
}

type cancelingCommitRepo struct {
	cancel  context.CancelFunc
	commits int
}

func (*cancelingCommitRepo) Load(context.Context) (app.StateSnapshot, error) {
	return app.StateSnapshot{SchemaVersion: 1, Revision: 1}, nil
}

func (r *cancelingCommitRepo) Commit(ctx context.Context, _ app.CommitRequest) (app.CommitResult, error) {
	r.commits++
	r.cancel()
	return app.CommitResult{}, ctx.Err()
}

func TestAccountActivation_Schema2_ManagementCredentialLengths(t *testing.T) {
	// 1. Verify 32-byte management credential encodes to 43-character base64url
	raw32 := bytes.Repeat([]byte{0x42}, 32)
	mgmt32, err := app.NewManagementCredential(raw32)
	if err != nil {
		t.Fatal(err)
	}
	accountID, _ := accounts.ParseAccountID("acc-001")
	providerID, _ := accounts.ParseProviderID("google-gemini")
	accountLabel, _ := accounts.ParseDisplayLabel("Test Account")
	updatedAt, _ := accounts.ParseTimestamp("2026-10-10T10:00:00Z")
	kind, _ := accounts.ParseAccountKind("personal")
	scope, _ := accounts.ParseScopeKey("personal")

	readyAccount := accounts.Account{
		ID:                   accountID,
		ProviderID:           providerID,
		Kind:                 kind,
		ScopeKey:             scope,
		DisplayLabel:         accountLabel,
		AuthenticationState:  accounts.AuthenticationReady,
		SetupState:           accounts.SetupReady,
		ManualInactive:       false,
		CredentialGeneration: 1,
		CreatedAt:            updatedAt,
		UpdatedAt:            updatedAt,
	}

	repo32 := &memoryTestRepo{
		snapshot: app.StateSnapshot{
			SchemaVersion:        2,
			Revision:             2,
			ManagementCredential: mgmt32,
			Accounts: []app.StateAccount{
				{Account: readyAccount, Credential: &testAccountCredential{}},
			},
		},
	}
	platformID, _ := app.ParsePlatformID("hermes")
	mgmtApp32, err := app.NewAccountManagement(repo32, testFixedTime)
	if err != nil {
		t.Fatal(err)
	}

	var borrowedKeyLen int
	var borrowedKey string
	err = mgmtApp32.Activate(context.Background(), accountID, func(_ context.Context, _ accounts.AccountID, key []byte) error {
		borrowedKeyLen = len(key)
		borrowedKey = string(key)
		return nil
	})
	if err != nil {
		t.Fatalf("Activate() error = %v", err)
	}
	if borrowedKeyLen != 43 {
		t.Fatalf("32-byte management credential borrowed length = %d, want 43", borrowedKeyLen)
	}
	expected32 := base64.RawURLEncoding.EncodeToString(raw32)
	if borrowedKey != expected32 {
		t.Fatalf("borrowedKey match=false (len=%d, want_len=%d)", len(borrowedKey), len(expected32))
	}

	// 2. Verify 64-byte management credential encodes to 86-character base64url
	raw64 := bytes.Repeat([]byte{0x77}, 64)
	mgmt64, err := app.NewManagementCredential(raw64)
	if err != nil {
		t.Fatal(err)
	}
	repo64 := &memoryTestRepo{
		snapshot: app.StateSnapshot{
			SchemaVersion:        2,
			Revision:             2,
			ManagementCredential: mgmt64,
			Accounts: []app.StateAccount{
				{Account: readyAccount, Credential: &testAccountCredential{}},
			},
		},
	}
	mgmtApp64, err := app.NewAccountManagement(repo64, testFixedTime)
	if err != nil {
		t.Fatal(err)
	}

	err = mgmtApp64.Activate(context.Background(), accountID, func(_ context.Context, _ accounts.AccountID, key []byte) error {
		borrowedKeyLen = len(key)
		borrowedKey = string(key)
		return nil
	})
	if err != nil {
		t.Fatalf("Activate() 64-byte error = %v", err)
	}
	if borrowedKeyLen != 86 {
		t.Fatalf("64-byte management credential borrowed length = %d, want 86", borrowedKeyLen)
	}
	expected64 := base64.RawURLEncoding.EncodeToString(raw64)
	if borrowedKey != expected64 {
		t.Fatalf("borrowedKey match=false (len=%d, want_len=%d)", len(borrowedKey), len(expected64))
	}

	// 3. Schema 2 with missing ManagementCredential fails closed with runtime_unavailable
	repoNoMgmt := &memoryTestRepo{
		snapshot: app.StateSnapshot{
			SchemaVersion: 2,
			Revision:      2,
			Accounts: []app.StateAccount{
				{Account: readyAccount, Credential: &testAccountCredential{}},
			},
		},
	}
	mgmtAppNoMgmt, _ := app.NewAccountManagement(repoNoMgmt, testFixedTime)
	err = mgmtAppNoMgmt.Activate(context.Background(), accountID, func(_ context.Context, _ accounts.AccountID, _ []byte) error {
		return nil
	})
	if err == nil || err.Error() != "runtime_unavailable" {
		t.Fatalf("Activate without ManagementCredential should fail with runtime_unavailable, got %v", err)
	}

	// 4. Unmigrated Schema 1 fails closed even when a platform key is present
	keyBytes := bytes.Repeat([]byte("p"), 32)
	platformKey, err := app.NewPlatformGatewayKey(keyBytes)
	if err != nil {
		t.Fatal(err)
	}
	gen, _ := accounts.NewGeneration(1)
	repoV1 := &memoryTestRepo{
		snapshot: app.StateSnapshot{
			SchemaVersion: 1,
			Revision:      1,
			Accounts: []app.StateAccount{
				{Account: readyAccount, Credential: &testAccountCredential{}},
			},
			PlatformCredentials: []app.PlatformCredential{
				{PlatformID: platformID, GatewayKey: platformKey, Generation: gen},
			},
		},
	}
	mgmtAppV1, _ := app.NewAccountManagement(repoV1, testFixedTime)
	v1Called := false
	err = mgmtAppV1.Activate(context.Background(), accountID, func(_ context.Context, _ accounts.AccountID, _ []byte) error {
		v1Called = true
		return nil
	})
	if err == nil || err.Error() != "runtime_unavailable" || v1Called {
		t.Fatalf("Activate on Schema 1 = (%v, called=%v), want (runtime_unavailable, false)", err, v1Called)
	}
}

func TestActivationClient_ManagementKeyLengthBounds(t *testing.T) {
	client, err := newActivationHTTPClient(activationRoundTripperFunc(func(_ *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(`{"status":"ok"}`)),
			Header:     make(http.Header),
		}, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	accountID, _ := accounts.ParseAccountID("acc-001")

	// 16 bytes and 42 bytes (under 43-byte management key minimum) rejected
	for _, n := range []int{15, 16, 42} {
		if err := client.Activate(context.Background(), accountID, bytes.Repeat([]byte("a"), n)); err == nil {
			t.Errorf("%d-byte key accepted, want rejection", n)
		}
	}

	// 43..86 bytes (32..64-byte management base64url) accepted
	for _, n := range []int{43, 64, 86} {
		if err := client.Activate(context.Background(), accountID, bytes.Repeat([]byte("b"), n)); err != nil {
			t.Errorf("%d-byte key rejected: %v", n, err)
		}
	}

	// 87 bytes (over max) rejected
	if err := client.Activate(context.Background(), accountID, bytes.Repeat([]byte("e"), 87)); err == nil {
		t.Error("87-byte key accepted, want rejection")
	}
}

func (*testAccountCredential) Usable() bool { return true }
