package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/localfs"
	"github.com/abenzerps/w8ro/internal/providers/googlegemini"
	"github.com/abenzerps/w8ro/internal/state"
)

// Only the admission result is injected: all snapshots, CAS checks, encoding,
// locking and persistence use the production repository and local filesystem.
// No HTTP client or installed runtime is composed by these tests.
type apiKeyDeadlineRepository struct {
	app.StateRepository
	attempts int
	check    func(context.Context)
	lastErr  error
}

func (r *apiKeyDeadlineRepository) Commit(ctx context.Context, req app.CommitRequest) (app.CommitResult, error) {
	r.attempts++
	if r.check != nil {
		r.check(ctx)
	}
	result, err := r.StateRepository.Commit(ctx, req)
	r.lastErr = err
	return result, err
}

type apiKeyDeadlineFilesystem struct {
	*localfs.ScopedEntry
	fault string
}

type apiKeyDeadlineFilesystemError struct {
	code  localfs.Code
	cause error
}

func (e apiKeyDeadlineFilesystemError) Error() string      { return string(e.code) }
func (e apiKeyDeadlineFilesystemError) Code() localfs.Code { return e.code }
func (e apiKeyDeadlineFilesystemError) Unwrap() error      { return e.cause }

func (fs *apiKeyDeadlineFilesystem) WithExclusive(ctx context.Context, limit int64, callback func([]byte, bool, func([]byte) error) error) error {
	if fs.fault == "before-write" {
		return apiKeyDeadlineFilesystemError{code: localfs.CodeIOUnavailable}
	}
	if fs.fault == "timeout" {
		return apiKeyDeadlineFilesystemError{code: localfs.CodeCanceled, cause: context.DeadlineExceeded}
	}
	if err := fs.ScopedEntry.WithExclusive(ctx, limit, callback); err != nil {
		return err
	}
	if fs.fault == "after-write" {
		return apiKeyDeadlineFilesystemError{code: localfs.CodeDurability}
	}
	return nil
}

func apiKeyDeadlineFixture(t *testing.T) (*state.Repository, *apiKeyDeadlineFilesystem) {
	t.Helper()
	home := accountCLITestHome(t)
	info, err := os.Stat(home)
	if err != nil || info.Mode().Perm() != 0o700 {
		t.Fatal("disposable HOME must be private")
	}
	root := filepath.Join(home, ".w8ro")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	target, _ := localfs.NewEntryName("state.json")
	lock, _ := localfs.NewEntryName("mutation.lock")
	entry, err := localfs.NewScopedEntry(root, target, lock)
	if err != nil {
		t.Fatal(err)
	}
	fs := &apiKeyDeadlineFilesystem{ScopedEntry: entry}
	repository, err := state.NewRepository(fs, composeProviderRegistry())
	if err != nil {
		t.Fatal(err)
	}

	provider, _ := accounts.ParseProviderID("google-gemini")
	kind, _ := accounts.ParseAccountKind("personal")
	subject, _ := accounts.ParseProviderIdentityKey("SENTINEL_DEADLINE_PERSONAL")
	scope, _ := accounts.ParseScopeKey("personal")
	id, _ := accounts.DeriveAccountID(provider, kind, subject, scope)
	account := accountCLIAccount(t, id.String())
	credential, err := googlegemini.NewCredential(kind, subject, []byte("SENTINEL_REFRESH_TOKEN_NEVER_LIVE"))
	if err != nil {
		t.Fatal(err)
	}
	defer credential.Dispose()
	req := app.CommitRequest{
		Accounts:                       []app.StateAccount{{Account: account, Credential: credential}},
		AccountGenerationPreconditions: []app.AccountGenerationPrecondition{{AccountID: id}},
	}
	for _, name := range []string{"hermes", "openclaw"} {
		platform, _ := app.ParsePlatformID(name)
		key, err := app.NewPlatformGatewayKey([]byte("SENTINEL_PLATFORM_GATEWAY_KEY_" + name))
		if err != nil {
			t.Fatal(err)
		}
		defer key.Dispose()
		req.PlatformCredentials = append(req.PlatformCredentials, app.PlatformCredential{
			PlatformID: platform, GatewayKey: key, Generation: account.CredentialGeneration,
		})
		req.PlatformGenerationPreconditions = append(req.PlatformGenerationPreconditions,
			app.PlatformGenerationPrecondition{PlatformID: platform})
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result, err := repository.Commit(ctx, req)
	defer result.Snapshot.Dispose()
	if err != nil || !result.Changed || result.Snapshot.SchemaVersion != 2 {
		t.Fatal("could not seed schema-2 Personal/platform fixture")
	}
	return repository, fs
}

func apiKeyDeadlineManagement(t *testing.T, repository app.StateRepository) *app.APIKeyManagement {
	t.Helper()
	m, err := app.NewAPIKeyManagement(repository, func() time.Time { return time.Date(2026, 10, 19, 0, 0, 0, 0, time.UTC) }, newTestSentinelEntropy(0x10))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func apiKeyDeadlineCLI(t *testing.T, m *app.APIKeyManagement, args ...string) (int, []byte) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := runAPIKeyCommandWithTerminal(args, strings.NewReader(""), &stdout, &stderr,
		&fakeAPIKeyComposer{management: m}, func(io.Writer) bool { return true })
	// Raw output is inspected only in memory and never included in failures.
	if code == 0 && stderr.Len() != 0 {
		t.Fatal("successful command emitted an error")
	}
	return code, stdout.Bytes()
}

func apiKeyDeadlineSnapshot(t *testing.T, repository app.StateRepository) app.StateSnapshot {
	t.Helper()
	snapshot, err := repository.Load(context.Background())
	if err != nil || snapshot.Validate() != nil {
		t.Fatal("invalid real repository snapshot")
	}
	t.Cleanup(snapshot.Dispose)
	return snapshot
}

func TestAPIKeyCLIRealRepositoryCommitDeadline(t *testing.T) {
	real, _ := apiKeyDeadlineFixture(t)
	repository := &apiKeyDeadlineRepository{StateRepository: real}
	repository.check = func(ctx context.Context) {
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) <= 0 || time.Until(deadline) > 5*time.Second {
			t.Fatal("CLI background context reached commit without its bounded budget")
		}
	}
	m := apiKeyDeadlineManagement(t, repository)
	var ids []string
	for _, name := range []string{"schema-one", "schema-two"} {
		before := apiKeyDeadlineSnapshot(t, real)
		code, output := apiKeyDeadlineCLI(t, m, "create", "--name", name)
		fields := strings.Fields(string(output))
		if code != 0 || len(fields) != 4 || fields[0] != "key_id" || fields[2] != "api_key" || len(fields[3]) != 43 {
			t.Fatal("CLI did not deliver exactly one complete key")
		}
		ids = append(ids, fields[1])
		after := apiKeyDeadlineSnapshot(t, real)
		if after.SchemaVersion != 2 || after.Revision != before.Revision+1 ||
			len(after.GenericAPIKeys) != len(ids) || repository.attempts != len(ids) ||
			len(after.Accounts) != 1 || len(after.PlatformCredentials) != 2 {
			t.Fatal("create must commit once and retain Personal/platform state")
		}
		verifier, err := app.NewGenericAPIKeyVerifierFromRaw([]byte(fields[3]))
		if err != nil {
			t.Fatal("invalid delivered key")
		}
		matched := false
		for _, key := range after.GenericAPIKeys {
			if key.ID.String() == fields[1] && key.Verifier == verifier {
				matched = true
			}
		}
		if !matched || bytes.Count(output, []byte(fields[3])) != 1 {
			t.Fatal("delivered key does not match exactly one persisted verifier")
		}
		clear(output)
	}
	code, output := apiKeyDeadlineCLI(t, m, "list", "--json")
	var list apiKeyListJSON
	if code != 0 || json.Unmarshal(output, &list) != nil || len(list.Keys) != 2 || repository.attempts != 2 {
		t.Fatal("list must return both metadata rows without committing")
	}
	for _, key := range list.Keys {
		if key.KeyID != ids[0] && key.KeyID != ids[1] || key.Name != "schema-one" && key.Name != "schema-two" {
			t.Fatal("list metadata does not match persisted keys")
		}
	}
	before := apiKeyDeadlineSnapshot(t, real)
	code, _ = apiKeyDeadlineCLI(t, m, "delete", ids[0])
	after := apiKeyDeadlineSnapshot(t, real)
	if code != 0 || repository.attempts != 3 || after.Revision != before.Revision+1 ||
		len(after.GenericAPIKeys) != 1 || after.GenericAPIKeys[0].ID.String() != ids[1] {
		t.Fatal("CLI delete did not durably remove exactly the selected key")
	}
	code, output = apiKeyDeadlineCLI(t, m, "list", "--json")
	if code != 0 || json.Unmarshal(output, &list) != nil || len(list.Keys) != 1 || list.Keys[0].KeyID != ids[1] || repository.attempts != 3 {
		t.Fatal("CLI list after delete is incorrect or performed a commit")
	}
}

func TestAPIKeyCLIRealRepositoryCommitFailure(t *testing.T) {
	for _, fault := range []string{"before-write", "after-write", "canceled", "timeout"} {
		t.Run(fault, func(t *testing.T) {
			real, fs := apiKeyDeadlineFixture(t)
			before := apiKeyDeadlineSnapshot(t, real)
			repository := &apiKeyDeadlineRepository{StateRepository: real}
			m := apiKeyDeadlineManagement(t, repository)
			var stdout, stderr bytes.Buffer
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			expectedCode := state.CodeStateIOUnavailable
			switch fault {
			case "before-write", "after-write", "timeout":
				fs.fault = fault
				if fault == "after-write" {
					expectedCode = state.CodeStateCommitUncertain
				} else if fault == "timeout" {
					expectedCode = state.CodeStateLockTimeout
				}
			case "canceled":
				repository.check = func(context.Context) { cancel() }
				expectedCode = state.CodeStateLockCanceled
			}
			name, _ := accounts.ParseDisplayLabel("failure-key")
			code := executeCreate(ctx, m, apiKeyInvocation{name: name}, &stdout, &stderr)
			var typed *state.Error
			if code != 1 || stdout.Len() != 0 || repository.attempts != 1 ||
				!errors.As(repository.lastErr, &typed) || typed.Code() != expectedCode {
				t.Fatal("commit failure must preserve its typed cause, with no key delivery or retry")
			}
			if fault == "canceled" && !errors.Is(repository.lastErr, context.Canceled) {
				t.Fatal("cancellation cause lost")
			}
			if fault == "timeout" && !errors.Is(repository.lastErr, context.DeadlineExceeded) {
				t.Fatal("deadline cause lost")
			}
			after := apiKeyDeadlineSnapshot(t, real)
			wanted := 0
			if fault == "after-write" {
				wanted = 1
			}
			if len(after.GenericAPIKeys) != wanted || after.Revision != before.Revision+uint64(wanted) {
				t.Fatal("unexpected durable outcome or retry after commit failure")
			}
		})
	}
}

func TestAPIKeyCLIRealRepositoryParentContext(t *testing.T) {
	for _, operation := range []string{"create", "delete"} {
		for _, canceled := range []bool{false, true} {
			name := operation + "/earlier-deadline"
			if canceled {
				name = operation + "/cancel-at-commit"
			}
			t.Run(name, func(t *testing.T) {
				real, _ := apiKeyDeadlineFixture(t)
				repository := &apiKeyDeadlineRepository{StateRepository: real}
				m := apiKeyDeadlineManagement(t, repository)
				invocation := apiKeyInvocation{}
				invocation.name, _ = accounts.ParseDisplayLabel("parent-context")
				if operation == "delete" {
					code, output := apiKeyDeadlineCLI(t, m, "create", "--name", "seed")
					clear(output)
					if code != 0 {
						t.Fatal("could not seed key for delete")
					}
					snapshot := apiKeyDeadlineSnapshot(t, real)
					invocation.keyID = snapshot.GenericAPIKeys[0].ID
					repository.attempts = 0
				}
				before := apiKeyDeadlineSnapshot(t, real)
				deadline := time.Now().Add(time.Second)
				ctx, cancel := context.WithDeadline(context.Background(), deadline)
				defer cancel()
				var commitContext context.Context
				repository.check = func(ctx context.Context) {
					commitContext = ctx
					actual, ok := ctx.Deadline()
					if !ok || !actual.Equal(deadline) {
						t.Fatal("application extended the parent's earlier deadline")
					}
					if canceled {
						cancel()
					}
				}
				var stdout, stderr bytes.Buffer
				var code int
				if operation == "create" {
					code = executeCreate(ctx, m, invocation, &stdout, &stderr)
				} else {
					code = executeDelete(ctx, m, invocation, &stdout, &stderr)
				}
				defer clear(stdout.Bytes())
				if repository.attempts != 1 || commitContext == nil || !errors.Is(commitContext.Err(), context.Canceled) {
					t.Fatal("commit must run once and release its context")
				}
				after := apiKeyDeadlineSnapshot(t, real)
				if canceled {
					var typed *state.Error
					if code != 1 || stdout.Len() != 0 || after.Revision != before.Revision ||
						!errors.As(repository.lastErr, &typed) || typed.Code() != state.CodeStateLockCanceled ||
						!errors.Is(repository.lastErr, context.Canceled) {
						t.Fatal("parent cancellation must preserve the typed cause without writing or delivering a key")
					}
				} else if code != 0 || after.Revision != before.Revision+1 || repository.lastErr != nil {
					t.Fatal("valid earlier parent deadline must allow exactly one commit")
				}
			})
		}
	}
}
