package state

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/localfs"
	"github.com/abenzerps/w8ro/internal/testhome"
)

const repositoryHelperEnvironment = "W8RO_STATE_REPOSITORY_HELPER"

type memoryFilesystem struct {
	mu               sync.Mutex
	content          []byte
	exists           bool
	readErr          error
	exclusiveErr     error
	replaceErr       error
	afterCallbackErr error
	onReplace        func() error
	readCalls        int
	exclusiveCalls   int
	replaceCalls     int
	lastReadBuffer   []byte
	lastCurrent      []byte
	lastReplacement  []byte
}

func (fs *memoryFilesystem) Read(context.Context, int64) ([]byte, bool, error) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	fs.readCalls++
	if fs.readErr != nil {
		return nil, false, fs.readErr
	}
	fs.lastReadBuffer = bytes.Clone(fs.content)
	return fs.lastReadBuffer, fs.exists, nil
}

func (fs *memoryFilesystem) WithExclusive(
	ctx context.Context,
	_ int64,
	callback func([]byte, bool, func([]byte) error) error,
) error {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	fs.exclusiveCalls++
	if fs.exclusiveErr != nil {
		return fs.exclusiveErr
	}
	fs.lastCurrent = bytes.Clone(fs.content)
	replace := func(value []byte) error {
		fs.replaceCalls++
		fs.lastReplacement = value
		if fs.onReplace != nil {
			if err := fs.onReplace(); err != nil {
				return err
			}
		}
		if fs.replaceErr != nil {
			return fs.replaceErr
		}
		fs.content = bytes.Clone(value)
		fs.exists = true
		return nil
	}
	err := callback(fs.lastCurrent, fs.exists, replace)
	if fs.afterCallbackErr != nil {
		return fs.afterCallbackErr
	}
	return err
}

type codedFilesystemError struct {
	code  localfs.Code
	cause error
}

func (err codedFilesystemError) Error() string      { return "SENTINEL_RAW_FILESYSTEM_CAUSE" }
func (err codedFilesystemError) Code() localfs.Code { return err.code }
func (err codedFilesystemError) Unwrap() error      { return err.cause }

func TestRepositoryLoadMissingValidAndCleanup(t *testing.T) {
	t.Parallel()
	repository, fs := newMemoryRepository(t)
	snapshot, err := repository.Load(context.Background())
	if err != nil || snapshot.Revision != 0 || snapshot.Accounts == nil ||
		snapshot.PlatformCredentials == nil || fs.exclusiveCalls != 0 {
		t.Fatalf("missing Load = %#v, %v", snapshot, err)
	}

	encoded := encodeSnapshot(t, repository.codec, validSnapshot(t))
	fs.content, fs.exists = bytes.Clone(encoded), true
	snapshot, err = repository.Load(context.Background())
	if err != nil || snapshot.Revision != 7 || len(snapshot.Accounts) != 1 {
		t.Fatalf("valid Load = %#v, %v", snapshot, err)
	}
	if !allZero(fs.lastReadBuffer) {
		t.Fatal("Load retained raw state bytes")
	}
	if !bytes.Equal(fs.content, encoded) {
		t.Fatal("Load mutated stored state")
	}

	fs.content = []byte(`{"schema_version":2}`)
	_, err = repository.Load(context.Background())
	if err == nil || !allZero(fs.lastReadBuffer) {
		t.Fatal("invalid Load did not fail closed and clean up")
	}
}

func TestRepositoryCommitFirstNoOpAndCanonicalOrder(t *testing.T) {
	t.Parallel()
	repository, fs := newMemoryRepository(t)
	snapshot := validSnapshot(t)
	request := requestForSnapshot(snapshot, 0)
	request.AccountGenerationPreconditions = []app.AccountGenerationPrecondition{accountAbsent(snapshot.Accounts[0].Account.ID)}
	request.PlatformGenerationPreconditions = []app.PlatformGenerationPrecondition{platformAbsent(snapshot.PlatformCredentials[0].PlatformID)}
	result, err := repository.Commit(deadlineContext(t), request)
	if err != nil || !result.Changed || result.Snapshot.Revision != 1 || fs.replaceCalls != 1 {
		t.Fatalf("first Commit = %#v, %v", result, err)
	}
	returnedCredential, ok := result.Snapshot.Accounts[0].Credential.(*testCredential)
	requestCredential, requestOK := request.Accounts[0].Credential.(*testCredential)
	if !ok || !requestOK || returnedCredential == requestCredential ||
		result.Snapshot.PlatformCredentials[0].GatewayKey == request.PlatformCredentials[0].GatewayKey {
		t.Fatal("successful result retained request credential/key identity")
	}
	if !allZero(fs.lastCurrent) || !allZero(fs.lastReplacement) {
		t.Fatal("Commit did not clean current/candidate buffers")
	}
	stored := bytes.Clone(fs.content)

	noOp := requestForSnapshot(result.Snapshot, 1)
	noOp.Accounts[0].Credential = &testCredential{token: testCredentialSentinel}
	key, _ := app.NewPlatformGatewayKey([]byte("0123456789abcdef"))
	noOp.PlatformCredentials[0].GatewayKey = key
	noOp.Accounts = append([]app.StateAccount(nil), noOp.Accounts...)
	result, err = repository.Commit(deadlineContext(t), noOp)
	if err != nil || result.Changed || result.Snapshot.Revision != 1 || fs.replaceCalls != 1 || !bytes.Equal(fs.content, stored) {
		t.Fatalf("no-op Commit = %#v, %v", result, err)
	}
}

func TestRepositoryLifecycleContract(t *testing.T) {
	t.Parallel()

	t.Run("isolated account add", func(t *testing.T) {
		repository, fs := newMemoryRepository(t)
		snapshot := validSnapshot(t)
		request := app.CommitRequest{
			Accounts: []app.StateAccount{snapshot.Accounts[0]},
			AccountGenerationPreconditions: []app.AccountGenerationPrecondition{
				accountAbsent(snapshot.Accounts[0].Account.ID),
			},
		}
		result, err := repository.Commit(deadlineContext(t), request)
		if err != nil || !result.Changed || result.Snapshot.Revision != 1 || len(result.Snapshot.Accounts) != 1 ||
			fs.replaceCalls != 1 {
			t.Fatalf("isolated add = %#v, %v", result, err)
		}
	})

	t.Run("account metadata and credential update", func(t *testing.T) {
		t.Run("metadata keeps generation", func(t *testing.T) {
			repository, _ := repositoryWithSnapshot(t, validSnapshot(t))
			current := loadMemorySnapshot(t, repository)
			request := requestForSnapshot(current, current.Revision)
			request.Accounts[0].Account.DisplayLabel, _ = accounts.ParseDisplayLabel("Updated metadata")
			request.Accounts[0].Account.UpdatedAt, _ = accounts.ParseTimestamp("2026-07-13T12:00:01Z")
			request.AccountGenerationPreconditions = []app.AccountGenerationPrecondition{
				accountPresent(request.Accounts[0].Account.ID, 1),
			}
			result, err := repository.Commit(deadlineContext(t), request)
			if err != nil || !result.Changed || result.Snapshot.Accounts[0].Account.CredentialGeneration.Uint64() != 1 {
				t.Fatalf("metadata update = %#v, %v", result, err)
			}
		})
		t.Run("credential increments exactly once", func(t *testing.T) {
			repository, _ := repositoryWithSnapshot(t, validSnapshot(t))
			current := loadMemorySnapshot(t, repository)
			request := requestForSnapshot(current, current.Revision)
			request.Accounts[0].Credential = &testCredential{token: testCredentialSentinel + "-next"}
			request.Accounts[0].Account.CredentialGeneration, _ = accounts.NewGeneration(2)
			request.Accounts[0].Account.UpdatedAt, _ = accounts.ParseTimestamp("2026-07-13T12:00:01Z")
			request.AccountGenerationPreconditions = []app.AccountGenerationPrecondition{
				accountPresent(request.Accounts[0].Account.ID, 1),
			}
			result, err := repository.Commit(deadlineContext(t), request)
			if err != nil || !result.Changed || result.Snapshot.Accounts[0].Account.CredentialGeneration.Uint64() != 2 {
				t.Fatalf("credential update = %#v, %v", result, err)
			}
		})
	})

	t.Run("account delete lifecycle", func(t *testing.T) {
		t.Run("delete", func(t *testing.T) {
			repository, fs := repositoryWithSnapshot(t, validSnapshot(t))
			current := loadMemorySnapshot(t, repository)
			request := requestForSnapshot(current, current.Revision)
			request.Accounts = nil
			request.AccountGenerationPreconditions = []app.AccountGenerationPrecondition{
				accountPresent(current.Accounts[0].Account.ID, 1),
			}
			result, err := repository.Commit(deadlineContext(t), request)
			if err != nil || !result.Changed || len(result.Snapshot.Accounts) != 0 || fs.replaceCalls != 1 {
				t.Fatalf("account delete = %#v, %v", result, err)
			}
		})
		t.Run("presence mismatch rejected", func(t *testing.T) {
			repository, fs := repositoryWithSnapshot(t, validSnapshot(t))
			current := loadMemorySnapshot(t, repository)
			request := requestForSnapshot(current, current.Revision)
			request.Accounts = nil
			request.AccountGenerationPreconditions = []app.AccountGenerationPrecondition{
				accountAbsent(current.Accounts[0].Account.ID),
			}
			assertCommitErrorNoWrite(t, repository, fs, request, CodeStateStaleGeneration)
		})
	})

	t.Run("maximum account generation metadata update", func(t *testing.T) {
		snapshot := validSnapshot(t)
		snapshot.Accounts[0].Account.CredentialGeneration, _ = accounts.NewGeneration(math.MaxUint64)
		repository, fs := repositoryWithSnapshot(t, snapshot)
		request := requestForSnapshot(snapshot, snapshot.Revision)
		request.Accounts[0].Account.DisplayLabel, _ = accounts.ParseDisplayLabel("Metadata at max generation")
		request.Accounts[0].Account.UpdatedAt, _ = accounts.ParseTimestamp("2026-07-13T12:00:01Z")
		request.AccountGenerationPreconditions = []app.AccountGenerationPrecondition{
			accountPresent(request.Accounts[0].Account.ID, math.MaxUint64),
		}
		result, err := repository.Commit(deadlineContext(t), request)
		if err != nil || !result.Changed ||
			result.Snapshot.Accounts[0].Account.CredentialGeneration.Uint64() != math.MaxUint64 || fs.replaceCalls != 1 {
			t.Fatalf("max-generation metadata update = %#v, %v", result, err)
		}
	})

	t.Run("provider change is credential incarnation change", func(t *testing.T) {
		repository, fs := repositoryWithSnapshot(t, validSnapshot(t))
		current := loadMemorySnapshot(t, repository)
		request := requestForSnapshot(current, current.Revision)
		provider, _ := accounts.ParseProviderID("provider-b")
		request.Accounts[0].Account.ProviderID = provider
		request.Accounts[0].Account.CredentialGeneration, _ = accounts.NewGeneration(2)
		request.Accounts[0].Account.UpdatedAt, _ = accounts.ParseTimestamp("2026-07-13T12:00:01Z")
		request.AccountGenerationPreconditions = []app.AccountGenerationPrecondition{
			accountPresent(request.Accounts[0].Account.ID, 1),
		}
		result, err := repository.Commit(deadlineContext(t), request)
		if err != nil || !result.Changed || result.Snapshot.Accounts[0].Account.ProviderID != provider ||
			result.Snapshot.Accounts[0].Account.CredentialGeneration.Uint64() != 2 || fs.replaceCalls != 1 {
			t.Fatalf("provider change = %#v, %v", result, err)
		}
	})

	t.Run("manual inactive and readiness", func(t *testing.T) {
		t.Run("disable", func(t *testing.T) {
			repository, _ := repositoryWithSnapshot(t, validSnapshot(t))
			current := loadMemorySnapshot(t, repository)
			request := requestForSnapshot(current, current.Revision)
			request.Accounts[0].Account.ManualInactive = true
			request.Accounts[0].Account.UpdatedAt, _ = accounts.ParseTimestamp("2026-07-13T12:00:01Z")
			request.AccountGenerationPreconditions = []app.AccountGenerationPrecondition{
				accountPresent(request.Accounts[0].Account.ID, 1),
			}
			result, err := repository.Commit(deadlineContext(t), request)
			if err != nil || !result.Changed || !result.Snapshot.Accounts[0].Account.ManualInactive {
				t.Fatalf("manual disable = %#v, %v", result, err)
			}
		})
		t.Run("reenable", func(t *testing.T) {
			snapshot := validSnapshot(t)
			snapshot.Accounts[0].Account.ManualInactive = true
			repository, _ := repositoryWithSnapshot(t, snapshot)
			request := requestForSnapshot(snapshot, snapshot.Revision)
			request.Accounts[0].Account.ManualInactive = false
			request.Accounts[0].Account.UpdatedAt, _ = accounts.ParseTimestamp("2026-07-13T12:00:01Z")
			request.AccountGenerationPreconditions = []app.AccountGenerationPrecondition{
				accountPresent(request.Accounts[0].Account.ID, 1),
			}
			result, err := repository.Commit(deadlineContext(t), request)
			if err != nil || !result.Changed || result.Snapshot.Accounts[0].Account.ManualInactive {
				t.Fatalf("manual reenable = %#v, %v", result, err)
			}
		})
		for _, readiness := range []string{"reauth", "setup"} {
			t.Run(readiness+" transition", func(t *testing.T) {
				repository, _ := repositoryWithSnapshot(t, validSnapshot(t))
				current := loadMemorySnapshot(t, repository)
				request := requestForSnapshot(current, current.Revision)
				if readiness == "reauth" {
					request.Accounts[0].Account.AuthenticationState = accounts.AuthenticationReauthRequired
				} else {
					request.Accounts[0].Account.SetupState = accounts.SetupIncomplete
					request.Accounts[0].Account.SetupReason = accounts.SetupReasonScopeUnavailable
				}
				request.Accounts[0].Account.UpdatedAt, _ = accounts.ParseTimestamp("2026-07-13T12:00:01Z")
				request.AccountGenerationPreconditions = []app.AccountGenerationPrecondition{
					accountPresent(request.Accounts[0].Account.ID, 1),
				}
				result, err := repository.Commit(deadlineContext(t), request)
				if err != nil || !result.Changed {
					t.Fatalf("readiness change = %#v, %v", result, err)
				}
			})
		}
	})

	t.Run("platform delete and re-add lifecycle", func(t *testing.T) {
		repository, fs := repositoryWithSnapshot(t, validSnapshot(t))
		current := loadMemorySnapshot(t, repository)
		deleted := requestForSnapshot(current, current.Revision)
		deleted.PlatformCredentials = nil
		deleted.PlatformGenerationPreconditions = []app.PlatformGenerationPrecondition{
			platformPresent(current.PlatformCredentials[0].PlatformID, 1),
		}
		deleteResult, err := repository.Commit(deadlineContext(t), deleted)
		if err != nil || !deleteResult.Changed || len(deleteResult.Snapshot.PlatformCredentials) != 0 {
			t.Fatalf("platform delete = %#v, %v", deleteResult, err)
		}

		readded := requestForSnapshot(deleteResult.Snapshot, deleteResult.Snapshot.Revision)
		readded.PlatformCredentials = []app.PlatformCredential{current.PlatformCredentials[0]}
		readded.PlatformGenerationPreconditions = []app.PlatformGenerationPrecondition{
			platformAbsent(current.PlatformCredentials[0].PlatformID),
		}
		readdResult, err := repository.Commit(deadlineContext(t), readded)
		if err != nil || !readdResult.Changed || readdResult.Snapshot.PlatformCredentials[0].Generation.Uint64() != 1 ||
			fs.replaceCalls != 2 {
			t.Fatalf("platform re-add = %#v, %v", readdResult, err)
		}
	})

	t.Run("isolated platform add and key update", func(t *testing.T) {
		repository, _ := newMemoryRepository(t)
		addResult, err := repository.Commit(deadlineContext(t), platformAddRequest(t))
		if err != nil || !addResult.Changed || addResult.Snapshot.PlatformCredentials[0].Generation.Uint64() != 1 {
			t.Fatalf("platform add = %#v, %v", addResult, err)
		}
		request := requestForSnapshot(addResult.Snapshot, addResult.Snapshot.Revision)
		request.PlatformCredentials[0].GatewayKey, _ = app.NewPlatformGatewayKey([]byte("fedcba9876543210"))
		request.PlatformCredentials[0].Generation, _ = accounts.NewGeneration(2)
		request.PlatformGenerationPreconditions = []app.PlatformGenerationPrecondition{
			platformPresent(request.PlatformCredentials[0].PlatformID, 1),
		}
		updateResult, err := repository.Commit(deadlineContext(t), request)
		if err != nil || !updateResult.Changed || updateResult.Snapshot.PlatformCredentials[0].Generation.Uint64() != 2 {
			t.Fatalf("platform key update = %#v, %v", updateResult, err)
		}
	})

	t.Run("platform mismatch and skipped generation", func(t *testing.T) {
		t.Run("presence mismatch", func(t *testing.T) {
			repository, fs := repositoryWithSnapshot(t, validSnapshot(t))
			current := loadMemorySnapshot(t, repository)
			request := requestForSnapshot(current, current.Revision)
			request.PlatformCredentials = nil
			request.PlatformGenerationPreconditions = []app.PlatformGenerationPrecondition{
				platformAbsent(current.PlatformCredentials[0].PlatformID),
			}
			assertCommitErrorNoWrite(t, repository, fs, request, CodeStateStaleGeneration)
		})
		t.Run("generation mismatch", func(t *testing.T) {
			repository, fs := repositoryWithSnapshot(t, validSnapshot(t))
			current := loadMemorySnapshot(t, repository)
			request := requestForSnapshot(current, current.Revision)
			request.PlatformCredentials[0].GatewayKey, _ = app.NewPlatformGatewayKey([]byte("fedcba9876543210"))
			request.PlatformCredentials[0].Generation, _ = accounts.NewGeneration(2)
			request.PlatformGenerationPreconditions = []app.PlatformGenerationPrecondition{
				platformPresent(request.PlatformCredentials[0].PlatformID, 2),
			}
			assertCommitErrorNoWrite(t, repository, fs, request, CodeStateStaleGeneration)
		})
	})
}

func TestRepositoryOrderOnlyNoOpDoesNotMutateRequest(t *testing.T) {
	t.Parallel()
	snapshot := twoAccountSnapshot(t)
	repository, fs := repositoryWithSnapshot(t, snapshot)
	current := loadMemorySnapshot(t, repository)
	request := requestForSnapshot(current, current.Revision)
	reverseStateAccounts(request.Accounts)
	reversePlatformCredentials(request.PlatformCredentials)
	accountOrderBefore := []string{request.Accounts[0].Account.ID.String(), request.Accounts[1].Account.ID.String()}
	platformOrderBefore := []string{request.PlatformCredentials[0].PlatformID.String(), request.PlatformCredentials[1].PlatformID.String()}
	stored := bytes.Clone(fs.content)

	result, err := repository.Commit(deadlineContext(t), request)
	if err != nil || result.Changed || fs.replaceCalls != 0 || !bytes.Equal(stored, fs.content) {
		t.Fatalf("order-only Commit = %#v, %v", result, err)
	}
	if request.Accounts[0].Account.ID.String() != accountOrderBefore[0] ||
		request.Accounts[1].Account.ID.String() != accountOrderBefore[1] ||
		request.PlatformCredentials[0].PlatformID.String() != platformOrderBefore[0] ||
		request.PlatformCredentials[1].PlatformID.String() != platformOrderBefore[1] {
		t.Fatal("Commit reordered caller-owned request slices")
	}
}

func TestRepositoryCASPreconditionsAndOrdering(t *testing.T) {
	t.Parallel()
	repository, fs := repositoryWithSnapshot(t, validSnapshot(t))
	current := loadMemorySnapshot(t, repository)
	changed := requestForSnapshot(current, current.Revision)
	changed.Accounts[0].Account.DisplayLabel, _ = accounts.ParseDisplayLabel("Changed")
	changed.Accounts[0].Account.UpdatedAt, _ = accounts.ParseTimestamp("2026-07-13T12:00:01Z")
	changed.AccountGenerationPreconditions = []app.AccountGenerationPrecondition{accountPresent(changed.Accounts[0].Account.ID, 1)}

	staleRevision := changed
	staleRevision.ExpectedRevision--
	staleRevision.AccountGenerationPreconditions = []app.AccountGenerationPrecondition{
		accountPresent(changed.Accounts[0].Account.ID, 2),
	}
	_, err := repository.Commit(deadlineContext(t), staleRevision)
	assertStateCode(t, err, CodeStateStaleRevision)
	if fs.replaceCalls != 0 {
		t.Fatal("stale revision wrote state")
	}

	staleGeneration := changed
	staleGeneration.AccountGenerationPreconditions = []app.AccountGenerationPrecondition{accountPresent(changed.Accounts[0].Account.ID, 2)}
	_, err = repository.Commit(deadlineContext(t), staleGeneration)
	assertStateCode(t, err, CodeStateStaleGeneration)

	missing := changed
	missing.AccountGenerationPreconditions = nil
	_, err = repository.Commit(deadlineContext(t), missing)
	assertStateCode(t, err, CodeStateInvalidValue)

	extra := requestForSnapshot(current, current.Revision)
	extra.AccountGenerationPreconditions = []app.AccountGenerationPrecondition{accountPresent(current.Accounts[0].Account.ID, 1)}
	_, err = repository.Commit(deadlineContext(t), extra)
	assertStateCode(t, err, CodeStateInvalidValue)

	duplicate := changed
	duplicate.AccountGenerationPreconditions = append(duplicate.AccountGenerationPreconditions, duplicate.AccountGenerationPreconditions[0])
	before := fs.exclusiveCalls
	_, err = repository.Commit(deadlineContext(t), duplicate)
	assertStateCode(t, err, CodeStateInvalidValue)
	if fs.exclusiveCalls != before {
		t.Fatal("duplicate precondition reached lock")
	}

	result, err := repository.Commit(deadlineContext(t), changed)
	if err != nil || !result.Changed || result.Snapshot.Revision != current.Revision+1 {
		t.Fatalf("metadata Commit = %#v, %v", result, err)
	}
}

func TestRepositoryAccountAndPlatformTransitions(t *testing.T) {
	t.Parallel()
	t.Run("credential and key increments", func(t *testing.T) {
		repository, _ := repositoryWithSnapshot(t, validSnapshot(t))
		current := loadMemorySnapshot(t, repository)
		request := requestForSnapshot(current, current.Revision)
		request.Accounts[0].Credential = &testCredential{token: testCredentialSentinel + "-next"}
		request.Accounts[0].Account.CredentialGeneration, _ = accounts.NewGeneration(2)
		request.Accounts[0].Account.UpdatedAt, _ = accounts.ParseTimestamp("2026-07-13T12:00:01Z")
		request.AccountGenerationPreconditions = []app.AccountGenerationPrecondition{accountPresent(request.Accounts[0].Account.ID, 1)}
		request.PlatformCredentials[0].GatewayKey, _ = app.NewPlatformGatewayKey([]byte("fedcba9876543210"))
		request.PlatformCredentials[0].Generation, _ = accounts.NewGeneration(2)
		request.PlatformGenerationPreconditions = []app.PlatformGenerationPrecondition{platformPresent(request.PlatformCredentials[0].PlatformID, 1)}
		result, err := repository.Commit(deadlineContext(t), request)
		if err != nil || !result.Changed || result.Snapshot.Revision != current.Revision+1 {
			t.Fatalf("Commit = %#v, %v", result, err)
		}
	})

	tests := []struct {
		name                 string
		mutate               func(*app.CommitRequest)
		accountPrecondition  bool
		platformPrecondition bool
		code                 Code
	}{
		{name: "created changes", accountPrecondition: true, mutate: func(r *app.CommitRequest) {
			r.Accounts[0].Account.CreatedAt, _ = accounts.ParseTimestamp("2026-07-13T11:59:59Z")
		}, code: CodeStateInvalidValue},
		{name: "metadata timestamp not later", accountPrecondition: true, mutate: func(r *app.CommitRequest) {
			r.Accounts[0].Account.DisplayLabel, _ = accounts.ParseDisplayLabel("Changed")
		}, code: CodeStateInvalidValue},
		{name: "same credential generation increments", accountPrecondition: true, mutate: func(r *app.CommitRequest) { r.Accounts[0].Account.CredentialGeneration, _ = accounts.NewGeneration(2) }, code: CodeStateInvalidValue},
		{name: "changed credential generation preserved", accountPrecondition: true, mutate: func(r *app.CommitRequest) {
			r.Accounts[0].Credential = &testCredential{token: "changed"}
			r.Accounts[0].Account.UpdatedAt, _ = accounts.ParseTimestamp("2026-07-13T12:00:01Z")
		}, code: CodeStateInvalidValue},
		{name: "changed credential generation skipped", accountPrecondition: true, mutate: func(r *app.CommitRequest) {
			r.Accounts[0].Credential = &testCredential{token: "changed"}
			r.Accounts[0].Account.CredentialGeneration, _ = accounts.NewGeneration(3)
			r.Accounts[0].Account.UpdatedAt, _ = accounts.ParseTimestamp("2026-07-13T12:00:01Z")
		}, code: CodeStateInvalidValue},
		{name: "equal key increments", platformPrecondition: true, mutate: func(r *app.CommitRequest) { r.PlatformCredentials[0].Generation, _ = accounts.NewGeneration(2) }, code: CodeStateInvalidValue},
		{name: "changed key skips generation", platformPrecondition: true, mutate: func(r *app.CommitRequest) {
			r.PlatformCredentials[0].GatewayKey, _ = app.NewPlatformGatewayKey([]byte("fedcba9876543210"))
			r.PlatformCredentials[0].Generation, _ = accounts.NewGeneration(3)
		}, code: CodeStateInvalidValue},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			repository, fs := repositoryWithSnapshot(t, validSnapshot(t))
			current := loadMemorySnapshot(t, repository)
			request := requestForSnapshot(current, current.Revision)
			test.mutate(&request)
			if test.accountPrecondition {
				request.AccountGenerationPreconditions = []app.AccountGenerationPrecondition{accountPresent(request.Accounts[0].Account.ID, 1)}
			}
			if test.platformPrecondition {
				request.PlatformGenerationPreconditions = []app.PlatformGenerationPrecondition{platformPresent(request.PlatformCredentials[0].PlatformID, 1)}
			}
			assertCommitErrorNoWrite(t, repository, fs, request, test.code)
		})
	}
}

func TestRepositoryRevisionOverflow(t *testing.T) {
	t.Parallel()
	maximum := validSnapshot(t)
	maximum.Revision = math.MaxUint64
	repository, fs := repositoryWithSnapshot(t, maximum)
	fs.content = encodeSnapshot(t, repository.codec, maximum)
	noOp := requestForSnapshot(maximum, math.MaxUint64)
	result, err := repository.Commit(deadlineContext(t), noOp)
	if err != nil || result.Changed || result.Snapshot.Revision != math.MaxUint64 {
		t.Fatalf("max no-op = %#v, %v", result, err)
	}
	change := noOp
	change.Accounts[0].Account.DisplayLabel, _ = accounts.ParseDisplayLabel("Changed at max revision")
	change.Accounts[0].Account.UpdatedAt, _ = accounts.ParseTimestamp("2026-07-13T12:00:01Z")
	change.AccountGenerationPreconditions = []app.AccountGenerationPrecondition{
		accountPresent(change.Accounts[0].Account.ID, 1),
	}
	_, err = repository.Commit(deadlineContext(t), change)
	assertStateCode(t, err, CodeStateRevisionOverflow)
}

func TestRepositoryGenerationOverflow(t *testing.T) {
	t.Parallel()
	t.Run("account", func(t *testing.T) {
		snapshot := validSnapshot(t)
		snapshot.Accounts[0].Account.CredentialGeneration, _ = accounts.NewGeneration(math.MaxUint64)
		repository, fs := repositoryWithSnapshot(t, snapshot)
		request := requestForSnapshot(snapshot, snapshot.Revision)
		request.Accounts[0].Credential = &testCredential{token: "changed"}
		request.Accounts[0].Account.UpdatedAt, _ = accounts.ParseTimestamp("2026-07-13T12:00:01Z")
		request.AccountGenerationPreconditions = []app.AccountGenerationPrecondition{
			accountPresent(request.Accounts[0].Account.ID, math.MaxUint64),
		}
		assertCommitErrorNoWrite(t, repository, fs, request, CodeStateGenerationOverflow)
	})
	t.Run("platform", func(t *testing.T) {
		snapshot := validSnapshot(t)
		snapshot.PlatformCredentials[0].Generation, _ = accounts.NewGeneration(math.MaxUint64)
		repository, fs := repositoryWithSnapshot(t, snapshot)
		request := requestForSnapshot(snapshot, snapshot.Revision)
		request.PlatformCredentials[0].GatewayKey, _ = app.NewPlatformGatewayKey([]byte("fedcba9876543210"))
		request.PlatformGenerationPreconditions = []app.PlatformGenerationPrecondition{
			platformPresent(request.PlatformCredentials[0].PlatformID, math.MaxUint64),
		}
		assertCommitErrorNoWrite(t, repository, fs, request, CodeStateGenerationOverflow)
	})
}

func TestRepositoryContextAndFilesystemErrors(t *testing.T) {
	t.Parallel()
	repository, fs := newMemoryRepository(t)
	_, err := repository.Commit(context.Background(), app.CommitRequest{})
	assertStateCode(t, err, CodeStateLockDeadlineRequired)

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = repository.Commit(withDeadline(t, canceled), app.CommitRequest{})
	assertStateCode(t, err, CodeStateLockCanceled)
	if !errors.Is(err, context.Canceled) {
		t.Fatal("cancellation cause lost")
	}

	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	_, err = repository.Commit(expired, app.CommitRequest{})
	assertStateCode(t, err, CodeStateLockTimeout)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("deadline cause lost")
	}

	fs.exclusiveErr = codedFilesystemError{
		code:  localfs.CodeDurability,
		cause: stateError(CodeStateInvalidValue, errors.New("secret raw cause")),
	}
	_, err = repository.Commit(deadlineContext(t), app.CommitRequest{})
	assertStateCode(t, err, CodeStateCommitUncertain)
	if err.Error() != string(CodeStateCommitUncertain) {
		t.Fatal("durability error leaked cause")
	}

	fs.exclusiveErr = codedFilesystemError{code: localfs.CodeTooLarge}
	_, err = repository.Commit(deadlineContext(t), app.CommitRequest{})
	assertStateCode(t, err, CodeStateTooLarge)
}

func TestRepositoryErrorOwnership(t *testing.T) {
	t.Parallel()

	t.Run("state callback error unchanged", func(t *testing.T) {
		repository, fs := newMemoryRepository(t)
		cause := errors.New("SENTINEL_STATE_CALLBACK_CAUSE")
		callbackErr := stateError(CodeStateStaleRevision, cause)
		fs.exclusiveErr = callbackErr
		_, err := repository.Commit(deadlineContext(t), app.CommitRequest{})
		if err != callbackErr || stateCode(err) != CodeStateStaleRevision ||
			err.Error() != string(CodeStateStaleRevision) || !errors.Is(err, cause) {
			t.Fatal("state callback error ownership changed")
		}
	})

	t.Run("validation and CAS errors are not fallback IO", func(t *testing.T) {
		repository, fs := repositoryWithSnapshot(t, validSnapshot(t))
		invalid := app.CommitRequest{Accounts: []app.StateAccount{{}}}
		assertCommitErrorNoWrite(t, repository, fs, invalid, CodeStateInvalidValue)
		current := loadMemorySnapshot(t, repository)
		stale := requestForSnapshot(current, current.Revision-1)
		assertCommitErrorNoWrite(t, repository, fs, stale, CodeStateStaleRevision)
	})

	t.Run("credential error is not fallback IO", func(t *testing.T) {
		good, fs := repositoryWithSnapshot(t, validSnapshot(t))
		current := loadMemorySnapshot(t, good)
		cause := errors.New("SENTINEL_CREDENTIAL_CAUSE")
		bad, err := NewRepository(fs, &testResolver{codec: &testCredentialCodec{
			behavior: &testCodecBehavior{validateError: cause},
		}})
		if err != nil {
			t.Fatal(err)
		}
		assertCommitErrorNoWrite(t, bad, fs, requestForSnapshot(current, current.Revision), CodeStateCredentialInvalid)
	})

	t.Run("codec resolution errors are not fallback IO", func(t *testing.T) {
		good, fs := repositoryWithSnapshot(t, validSnapshot(t))
		current := loadMemorySnapshot(t, good)
		cause := errors.New("SENTINEL_CODEC_RESOLUTION_CAUSE")
		resolvers := []app.CredentialResolver{
			&testResolver{},
			&testResolver{err: cause},
		}
		for _, resolver := range resolvers {
			repository, err := NewRepository(fs, resolver)
			if err != nil {
				t.Fatal(err)
			}
			assertCommitErrorNoWrite(
				t,
				repository,
				fs,
				requestForSnapshot(current, current.Revision),
				CodeStateCodecUnavailable,
			)
		}
		panickingRepository, err := NewRepository(fs, &testResolver{panic: true})
		if err != nil {
			t.Fatal(err)
		}
		before := bytes.Clone(fs.content)
		replaceCalls := fs.replaceCalls
		panicked := false
		func() {
			defer func() {
				if recover() != nil {
					panicked = true
				}
			}()
			_, _ = panickingRepository.Commit(deadlineContext(t), requestForSnapshot(current, current.Revision))
		}()
		if !panicked {
			t.Fatal("expected panicking resolver commit to panic")
		}
		if fs.replaceCalls != replaceCalls || !bytes.Equal(fs.content, before) {
			t.Fatal("panicking commit changed durable bytes")
		}
	})

	t.Run("typed localfs fallback is safe", func(t *testing.T) {
		repository, fs := newMemoryRepository(t)
		cause := errors.New("SENTINEL_TYPED_LOCALFS_CAUSE")
		fs.exclusiveErr = codedFilesystemError{code: localfs.CodeParentUnsafe, cause: cause}
		_, err := repository.Commit(deadlineContext(t), app.CommitRequest{})
		if stateCode(err) != CodeStateIOUnavailable || err.Error() != string(CodeStateIOUnavailable) ||
			!errors.Is(err, cause) {
			t.Fatal("typed localfs fallback classification changed")
		}
	})

	t.Run("untyped IO fallback is safe", func(t *testing.T) {
		repository, fs := newMemoryRepository(t)
		cause := errors.New("SENTINEL_UNTYPED_IO_CAUSE")
		fs.exclusiveErr = cause
		_, err := repository.Commit(deadlineContext(t), app.CommitRequest{})
		if stateCode(err) != CodeStateIOUnavailable || err.Error() != string(CodeStateIOUnavailable) ||
			!errors.Is(err, cause) {
			t.Fatal("untyped IO fallback classification changed")
		}
	})
}

func TestRepositoryFailedMutationPreservesSensitiveObjects(t *testing.T) {
	t.Parallel()
	repository, fs := repositoryWithSnapshot(t, validSnapshot(t))
	current := loadMemorySnapshot(t, repository)
	request := requestForSnapshot(current, current.Revision)
	credential := request.Accounts[0].Credential.(*testCredential)
	credentialValue := credential.token
	key := request.PlatformCredentials[0].GatewayKey
	request.Accounts[0].Account.DisplayLabel, _ = accounts.ParseDisplayLabel("Missing timestamp advance")
	request.AccountGenerationPreconditions = []app.AccountGenerationPrecondition{
		accountPresent(request.Accounts[0].Account.ID, 1),
	}

	assertCommitErrorNoWrite(t, repository, fs, request, CodeStateInvalidValue)
	if request.Accounts[0].Credential.(*testCredential) != credential || credential.token != credentialValue ||
		request.PlatformCredentials[0].GatewayKey != key || !request.PlatformCredentials[0].GatewayKey.Equal(key) {
		t.Fatal("failed transition mutated caller credential or key")
	}
}

func TestRepositoryReplaceFailureAndDurabilityUncertainty(t *testing.T) {
	t.Parallel()
	repository, fs := newMemoryRepository(t)
	request := platformAddRequest(t)
	fs.replaceErr = errors.New("SENTINEL_PRECOMMIT_FAILURE")
	result, err := repository.Commit(deadlineContext(t), request)
	assertStateCode(t, err, CodeStateIOUnavailable)
	if result.Changed || fs.exists || fs.replaceCalls != 1 {
		t.Fatal("precommit failure reported success or changed old state")
	}
	if err.Error() != string(CodeStateIOUnavailable) {
		t.Fatal("precommit error leaked raw cause")
	}

	repository, fs = newMemoryRepository(t)
	fs.afterCallbackErr = codedFilesystemError{
		code:  localfs.CodeDurability,
		cause: errors.New("SENTINEL_POSTCOMMIT_FAILURE"),
	}
	result, err = repository.Commit(deadlineContext(t), request)
	assertStateCode(t, err, CodeStateCommitUncertain)
	if result.Changed || result.Snapshot.Revision != 0 || !fs.exists || fs.replaceCalls != 1 {
		t.Fatal("durability uncertainty produced success or hid a possible commit")
	}
	if err.Error() != string(CodeStateCommitUncertain) {
		t.Fatal("durability error leaked raw cause")
	}
}

func TestRepositoryRealFilesystemNoOpAndConcurrentCAS(t *testing.T) {
	root := repositoryTestRoot(t)
	first := newScopedRepository(t, root)
	second := newScopedRepository(t, root)
	request := platformAddRequest(t)

	start := make(chan struct{})
	type outcome struct {
		result app.CommitResult
		err    error
	}
	outcomes := make(chan outcome, 2)
	for _, repository := range []*Repository{first, second} {
		go func(repository *Repository) {
			<-start
			result, err := repository.Commit(deadlineContext(t), request)
			outcomes <- outcome{result: result, err: err}
		}(repository)
	}
	close(start)
	left, right := <-outcomes, <-outcomes
	successes, stale := 0, 0
	for _, value := range []outcome{left, right} {
		if value.err == nil && value.result.Changed && value.result.Snapshot.Revision == 1 {
			successes++
		}
		if stateCode(value.err) == CodeStateStaleRevision {
			stale++
		}
	}
	if successes != 1 || stale != 1 {
		t.Fatalf("concurrent outcomes = %#v, %#v", left, right)
	}

	scoped := first.fs.(*localfs.ScopedEntry)
	before, err := scoped.Inspect(context.Background(), maxStateBytes)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(before.TargetContent)
	current, err := first.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	result, err := second.Commit(deadlineContext(t), requestForSnapshot(current, current.Revision))
	if err != nil || result.Changed {
		t.Fatalf("real no-op = %#v, %v", result, err)
	}
	after, err := scoped.Inspect(context.Background(), maxStateBytes)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(after.TargetContent)
	if before.Target.Device != after.Target.Device || before.Target.Inode != after.Target.Inode || before.Target.Size != after.Target.Size {
		t.Fatal("no-op changed canonical target identity")
	}
}

func TestRepositoryProcessCASAndContention(t *testing.T) {
	if mode := os.Getenv(repositoryHelperEnvironment); mode != "" {
		runRepositoryHelper(t, mode)
		return
	}

	t.Run("two processes exact one commit", func(t *testing.T) {
		root := repositoryTestRoot(t)
		commands := []*exec.Cmd{repositoryHelperCommand(t, "commit", root), repositoryHelperCommand(t, "commit", root)}
		start := make(chan struct{})
		outputs := make(chan string, 2)
		for _, command := range commands {
			go func(command *exec.Cmd) {
				<-start
				output, err := command.CombinedOutput()
				if err != nil {
					outputs <- "process_error:" + err.Error()
					return
				}
				outputs <- strings.TrimSpace(string(output))
			}(command)
		}
		close(start)
		left, right := <-outputs, <-outputs
		leftChanged := strings.HasPrefix(left, "changed")
		rightChanged := strings.HasPrefix(right, "changed")
		leftStale := strings.HasPrefix(left, string(CodeStateStaleRevision))
		rightStale := strings.HasPrefix(right, string(CodeStateStaleRevision))
		if !((leftChanged && rightStale) || (leftStale && rightChanged)) {
			t.Fatalf("process outcomes = %q, %q", left, right)
		}
	})

	t.Run("deadline while other process holds lock", func(t *testing.T) {
		root := repositoryTestRoot(t)
		command := repositoryHelperCommand(t, "hold", root)
		stdin, err := command.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		stdout, err := command.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := command.Start(); err != nil {
			t.Fatal(err)
		}
		line, err := bufio.NewReader(stdout).ReadString('\n')
		if err != nil || strings.TrimSpace(line) != "locked" {
			t.Fatalf("helper readiness = %q, %v", line, err)
		}
		repository := newScopedRepository(t, root)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		_, commitErr := repository.Commit(ctx, platformAddRequest(t))
		cancel()
		_ = stdin.Close()
		if waitErr := command.Wait(); waitErr != nil {
			t.Fatal(waitErr)
		}
		assertStateCode(t, commitErr, CodeStateLockTimeout)
		if !errors.Is(commitErr, context.DeadlineExceeded) {
			t.Fatal("contention timeout cause lost")
		}
	})
}

func runRepositoryHelper(t *testing.T, mode string) {
	t.Helper()
	root := os.Getenv(repositoryHelperEnvironment + "_ROOT")
	scoped := newScopedEntry(t, root)
	switch mode {
	case "commit":
		repository, err := NewRepository(scoped, &testResolver{})
		if err != nil {
			t.Fatal(err)
		}
		result, err := repository.Commit(deadlineContext(t), platformAddRequest(t))
		if err != nil {
			_, _ = os.Stdout.WriteString(err.Error())
			return
		}
		if result.Changed {
			_, _ = os.Stdout.WriteString("changed")
		}
	case "hold":
		ctx := deadlineContext(t)
		err := scoped.WithExclusive(ctx, maxStateBytes, func([]byte, bool, func([]byte) error) error {
			_, _ = os.Stdout.WriteString("locked\n")
			var one [1]byte
			_, readErr := os.Stdin.Read(one[:])
			if errors.Is(readErr, os.ErrClosed) || errors.Is(readErr, io.EOF) {
				return nil
			}
			return readErr
		})
		if err != nil {
			t.Fatal(err)
		}
	default:
		t.Fatal("unknown helper mode")
	}
}

func repositoryHelperCommand(t *testing.T, mode, root string) *exec.Cmd {
	t.Helper()
	command := exec.Command(os.Args[0], "-test.run=^TestRepositoryProcessCASAndContention$")
	command.Env = append(os.Environ(), repositoryHelperEnvironment+"="+mode, repositoryHelperEnvironment+"_ROOT="+root)
	return command
}

func repositoryTestRoot(t *testing.T) string {
	t.Helper()
	return filepath.Join(testhome.PrivateDir(t, ".w8ro-state-repository-test-"), "state-root")
}

func newScopedEntry(t *testing.T, root string) *localfs.ScopedEntry {
	t.Helper()
	target, err := localfs.NewEntryName("state.json")
	if err != nil {
		t.Fatal(err)
	}
	lock, err := localfs.NewEntryName("state.lock")
	if err != nil {
		t.Fatal(err)
	}
	scoped, err := localfs.NewScopedEntry(root, target, lock)
	if err != nil {
		t.Fatal(err)
	}
	return scoped
}

func newScopedRepository(t *testing.T, root string) *Repository {
	t.Helper()
	repository, err := NewRepository(newScopedEntry(t, root), &testResolver{})
	if err != nil {
		t.Fatal(err)
	}
	return repository
}

func platformAddRequest(t *testing.T) app.CommitRequest {
	t.Helper()
	platformID, _ := app.ParsePlatformID("platform-a")
	generation, _ := accounts.NewGeneration(1)
	key, err := app.NewPlatformGatewayKey([]byte("0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	return app.CommitRequest{
		PlatformCredentials:             []app.PlatformCredential{{PlatformID: platformID, Generation: generation, GatewayKey: key}},
		PlatformGenerationPreconditions: []app.PlatformGenerationPrecondition{platformAbsent(platformID)},
	}
}

func newMemoryRepository(t *testing.T, opts ...codecOption) (*Repository, *memoryFilesystem) {
	t.Helper()
	fs := &memoryFilesystem{}
	repository, err := NewRepository(fs, &testResolver{codec: &testCredentialCodec{behavior: &testCodecBehavior{}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, opt := range opts {
		if opt != nil {
			opt(repository.codec)
		}
	}
	return repository, fs
}

func repositoryWithSnapshot(t *testing.T, snapshot app.StateSnapshot, opts ...codecOption) (*Repository, *memoryFilesystem) {
	t.Helper()
	repository, fs := newMemoryRepository(t, opts...)
	fs.content = encodeSnapshot(t, repository.codec, snapshot)
	fs.exists = true
	return repository, fs
}

func repositoryWithRaw(t *testing.T, raw []byte, opts ...codecOption) (*Repository, *memoryFilesystem) {
	t.Helper()
	repository, fs := newMemoryRepository(t, opts...)
	fs.content = bytes.Clone(raw)
	fs.exists = true
	return repository, fs
}

func repositoryWithLegacyV1(t *testing.T, opts ...codecOption) (*Repository, *memoryFilesystem, app.StateSnapshot) {
	t.Helper()
	repository, fs := repositoryWithRaw(t, []byte(legacyV1FullGolden), opts...)
	snapshot := loadMemorySnapshot(t, repository)
	return repository, fs, snapshot
}

func legacyV1WithRevision(revision uint64) []byte {
	return []byte(strings.Replace(legacyV1FullGolden, `"revision": 7`, fmt.Sprintf(`"revision": %d`, revision), 1))
}

func encodeSnapshot(t *testing.T, codec *Codec, snapshot app.StateSnapshot) []byte {
	t.Helper()
	value, err := codec.Encode(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	return value
}

func loadMemorySnapshot(t *testing.T, repository *Repository) app.StateSnapshot {
	t.Helper()
	value, err := repository.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return value
}

func assertCommitErrorNoWrite(
	t *testing.T,
	repository *Repository,
	fs *memoryFilesystem,
	request app.CommitRequest,
	code Code,
) {
	t.Helper()
	before := bytes.Clone(fs.content)
	replaceCalls := fs.replaceCalls
	result, err := repository.Commit(deadlineContext(t), request)
	if stateCode(err) != code || err.Error() != string(code) {
		t.Fatalf("Commit error = %v, want %s", err, code)
	}
	if result.Changed || result.Snapshot.Revision != 0 || fs.replaceCalls != replaceCalls ||
		!bytes.Equal(fs.content, before) {
		t.Fatal("failed commit changed durable bytes or returned success state")
	}
}

func requestForSnapshot(snapshot app.StateSnapshot, expected uint64) app.CommitRequest {
	return app.CommitRequest{
		ExpectedRevision:    expected,
		Accounts:            append([]app.StateAccount(nil), snapshot.Accounts...),
		PlatformCredentials: append([]app.PlatformCredential(nil), snapshot.PlatformCredentials...),
	}
}

func accountAbsent(id accounts.AccountID) app.AccountGenerationPrecondition {
	return app.AccountGenerationPrecondition{AccountID: id}
}

func accountPresent(id accounts.AccountID, value uint64) app.AccountGenerationPrecondition {
	generation, _ := accounts.NewGeneration(value)
	return app.AccountGenerationPrecondition{AccountID: id, ExpectedPresence: true, ExpectedGeneration: &generation}
}

func platformAbsent(id app.PlatformID) app.PlatformGenerationPrecondition {
	return app.PlatformGenerationPrecondition{PlatformID: id}
}

func platformPresent(id app.PlatformID, value uint64) app.PlatformGenerationPrecondition {
	generation, _ := accounts.NewGeneration(value)
	return app.PlatformGenerationPrecondition{PlatformID: id, ExpectedPresence: true, ExpectedGeneration: &generation}
}

func deadlineContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func withDeadline(t *testing.T, parent context.Context) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func allZero(value []byte) bool {
	for _, item := range value {
		if item != 0 {
			return false
		}
	}
	return true
}

func reverseStateAccounts(values []app.StateAccount) {
	for left, right := 0, len(values)-1; left < right; left, right = left+1, right-1 {
		values[left], values[right] = values[right], values[left]
	}
}

func reversePlatformCredentials(values []app.PlatformCredential) {
	for left, right := 0, len(values)-1; left < right; left, right = left+1, right-1 {
		values[left], values[right] = values[right], values[left]
	}
}

func TestRepositoryKeyMutationAbsentAndV1MissingTargetDelete(t *testing.T) {
	t.Parallel()

	deleteID, _ := app.ParseGenericAPIKeyID("missing-key-id")

	// 1. Delete on absent state (Revision 0)
	repository, fs := newMemoryRepository(t)
	request := app.CommitRequest{
		ExpectedRevision: 0,
		KeyMutation: &app.KeyMutation{
			Type:     app.KeyMutationDelete,
			DeleteID: &deleteID,
		},
	}
	result, err := repository.Commit(deadlineContext(t), request)
	if err != nil {
		t.Fatalf("commit delete on absent state failed: %v", err)
	}
	if result.Changed {
		t.Fatal("expected Changed: false on absent state delete")
	}
	if result.Snapshot.Revision != 0 || result.Snapshot.SchemaVersion != 0 {
		t.Fatalf("expected revision 0, schema 0, got rev=%d, schema=%d", result.Snapshot.Revision, result.Snapshot.SchemaVersion)
	}
	if len(fs.content) != 0 || fs.replaceCalls != 0 {
		t.Fatal("absent delete must not write to filesystem")
	}

	// 2. Delete on v1 state
	repositoryV1, fsV1, v1Snap := repositoryWithLegacyV1(t)
	requestV1 := app.CommitRequest{
		ExpectedRevision:    v1Snap.Revision,
		Accounts:            v1Snap.Accounts,
		PlatformCredentials: v1Snap.PlatformCredentials,
		KeyMutation: &app.KeyMutation{
			Type:     app.KeyMutationDelete,
			DeleteID: &deleteID,
		},
	}
	resultV1, err := repositoryV1.Commit(deadlineContext(t), requestV1)
	if err != nil {
		t.Fatalf("commit delete on v1 state failed: %v", err)
	}
	if resultV1.Changed {
		t.Fatal("expected Changed: false on v1 missing target delete")
	}
	if resultV1.Snapshot.SchemaVersion != 1 || resultV1.Snapshot.Revision != v1Snap.Revision {
		t.Fatalf("expected v1 preserved without upgrade, got schema=%d, rev=%d", resultV1.Snapshot.SchemaVersion, resultV1.Snapshot.Revision)
	}
	if fsV1.replaceCalls != 0 {
		t.Fatal("v1 missing delete must not write to filesystem")
	}

	// 3. MaxUint64 no-op exit before overflow check
	repositoryMax, _ := repositoryWithRaw(t, legacyV1WithRevision(math.MaxUint64))
	v1Max := loadMemorySnapshot(t, repositoryMax)
	requestMax := app.CommitRequest{
		ExpectedRevision:    math.MaxUint64,
		Accounts:            v1Max.Accounts,
		PlatformCredentials: v1Max.PlatformCredentials,
		KeyMutation: &app.KeyMutation{
			Type:     app.KeyMutationDelete,
			DeleteID: &deleteID,
		},
	}
	resultMax, err := repositoryMax.Commit(deadlineContext(t), requestMax)
	if err != nil {
		t.Fatalf("commit delete at MaxUint64 should succeed as no-op before overflow: %v", err)
	}
	if resultMax.Changed || resultMax.Snapshot.Revision != math.MaxUint64 {
		t.Fatalf("expected Changed: false at MaxUint64, got changed=%v, rev=%d", resultMax.Changed, resultMax.Snapshot.Revision)
	}
}

func TestRepositoryKeyMutationCreatePreservationAndLifecycle(t *testing.T) {
	t.Parallel()

	// 1. Initial state: valid v1 snapshot
	repository, fs, v1Snap := repositoryWithLegacyV1(t)

	keyID, _ := app.ParseGenericAPIKeyID("key-alpha")
	keyName, _ := accounts.ParseDisplayLabel("Alpha Key")
	keyNow, _ := accounts.ParseTimestamp("2026-10-10T00:00:00Z")
	verifier, _ := app.NewGenericAPIKeyVerifierFromRaw(bytes.Repeat([]byte("1"), 32))

	newKey := app.GenericAPIKey{
		ID:        keyID,
		Name:      keyName,
		CreatedAt: keyNow,
		Verifier:  verifier,
	}

	// Create mutation transitioning v1 -> v2 (repository generates ManagementCredential)
	createReq := app.CommitRequest{
		ExpectedRevision:    v1Snap.Revision,
		Accounts:            v1Snap.Accounts,
		PlatformCredentials: v1Snap.PlatformCredentials,
		KeyMutation: &app.KeyMutation{
			Type:       app.KeyMutationCreate,
			CreatedKey: &newKey,
		},
	}

	result, err := repository.Commit(deadlineContext(t), createReq)
	if err != nil {
		t.Fatalf("create generic key on v1 failed: %v", err)
	}
	if !result.Changed {
		t.Fatal("expected Changed: true on create key")
	}
	if result.Snapshot.SchemaVersion != 2 {
		t.Fatalf("expected SchemaVersion: 2, got %d", result.Snapshot.SchemaVersion)
	}
	if result.Snapshot.Revision != v1Snap.Revision+1 {
		t.Fatalf("expected Revision: %d, got %d", v1Snap.Revision+1, result.Snapshot.Revision)
	}
	if len(result.Snapshot.GenericAPIKeys) != 1 || result.Snapshot.GenericAPIKeys[0].ID != keyID {
		t.Fatalf("expected 1 key with id %s, got %v", keyID, result.Snapshot.GenericAPIKeys)
	}
	if result.Snapshot.ManagementCredential == nil || result.Snapshot.ManagementCredential.Validate() != nil {
		t.Fatal("expected ManagementCredential to be generated and valid")
	}
	mgmt, err := result.Snapshot.ManagementCredential.Clone()
	if err != nil {
		t.Fatal(err)
	}
	defer mgmt.Dispose()
	if len(result.Snapshot.Accounts) != len(v1Snap.Accounts) || len(result.Snapshot.PlatformCredentials) != len(v1Snap.PlatformCredentials) {
		t.Fatal("accounts or platform credentials were not preserved")
	}

	// 2. Normal writer (KeyMutationNone) on v2 state preserves SchemaVersion 2, GenericAPIKeys, and ManagementCredential
	v2Snapshot := result.Snapshot
	normalReq := app.CommitRequest{
		ExpectedRevision:    v2Snapshot.Revision,
		Accounts:            v2Snapshot.Accounts,
		PlatformCredentials: v2Snapshot.PlatformCredentials,
		AccountGenerationPreconditions: []app.AccountGenerationPrecondition{
			accountPresent(v2Snapshot.Accounts[0].Account.ID, 1),
		},
	}
	// Make a semantic account update (change display label)
	normalReq.Accounts[0].Account.DisplayLabel, _ = accounts.ParseDisplayLabel("Updated Account Label")
	normalReq.Accounts[0].Account.UpdatedAt, _ = accounts.ParseTimestamp("2026-10-10T01:00:00Z")

	resultNormal, err := repository.Commit(deadlineContext(t), normalReq)
	if err != nil {
		t.Fatalf("normal writer commit on v2 failed: %v", err)
	}
	if !resultNormal.Changed {
		t.Fatal("expected Changed: true for normal account update")
	}
	if resultNormal.Snapshot.SchemaVersion != 2 {
		t.Fatalf("expected SchemaVersion: 2 preserved, got %d", resultNormal.Snapshot.SchemaVersion)
	}
	if len(resultNormal.Snapshot.GenericAPIKeys) != 1 || resultNormal.Snapshot.GenericAPIKeys[0].ID != keyID {
		t.Fatalf("expected GenericAPIKeys preserved, got %v", resultNormal.Snapshot.GenericAPIKeys)
	}
	if resultNormal.Snapshot.ManagementCredential == nil || !resultNormal.Snapshot.ManagementCredential.Equal(mgmt) {
		t.Fatal("expected ManagementCredential preserved on normal write")
	}

	// 3. Delete nonexistent key on v2 -> Changed: false, no write
	missingKeyID, _ := app.ParseGenericAPIKeyID("missing-key-id")
	v2AfterNormal := resultNormal.Snapshot
	deleteMissingReq := app.CommitRequest{
		ExpectedRevision:    v2AfterNormal.Revision,
		Accounts:            v2AfterNormal.Accounts,
		PlatformCredentials: v2AfterNormal.PlatformCredentials,
		KeyMutation: &app.KeyMutation{
			Type:     app.KeyMutationDelete,
			DeleteID: &missingKeyID,
		},
	}
	prevReplaceCalls := fs.replaceCalls
	resultMissing, err := repository.Commit(deadlineContext(t), deleteMissingReq)
	if err != nil {
		t.Fatalf("delete missing key on v2 failed: %v", err)
	}
	if resultMissing.Changed || resultMissing.Snapshot.Revision != v2AfterNormal.Revision {
		t.Fatalf("expected Changed: false, got changed=%v, rev=%d", resultMissing.Changed, resultMissing.Snapshot.Revision)
	}
	if fs.replaceCalls != prevReplaceCalls {
		t.Fatal("delete missing key on v2 must not write")
	}

	// 4. Delete the existing key (last-key delete) on v2
	deleteExistingReq := app.CommitRequest{
		ExpectedRevision:    v2AfterNormal.Revision,
		Accounts:            v2AfterNormal.Accounts,
		PlatformCredentials: v2AfterNormal.PlatformCredentials,
		KeyMutation: &app.KeyMutation{
			Type:     app.KeyMutationDelete,
			DeleteID: &keyID,
		},
	}
	resultLastDelete, err := repository.Commit(deadlineContext(t), deleteExistingReq)
	if err != nil {
		t.Fatalf("delete existing key on v2 failed: %v", err)
	}
	if !resultLastDelete.Changed {
		t.Fatal("expected Changed: true on deleting existing key")
	}
	// Last generic key deleted, but SchemaVersion 2 and ManagementCredential MUST be preserved
	if resultLastDelete.Snapshot.SchemaVersion != 2 {
		t.Fatalf("expected SchemaVersion: 2 preserved after last key deletion, got %d", resultLastDelete.Snapshot.SchemaVersion)
	}
	if len(resultLastDelete.Snapshot.GenericAPIKeys) != 0 {
		t.Fatalf("expected 0 generic keys, got %d", len(resultLastDelete.Snapshot.GenericAPIKeys))
	}
	if resultLastDelete.Snapshot.ManagementCredential == nil || !resultLastDelete.Snapshot.ManagementCredential.Equal(mgmt) {
		t.Fatal("ManagementCredential must be preserved after last key deletion")
	}
}

func TestRepositoryKeyMutationCapacityAndRejections(t *testing.T) {
	t.Parallel()

	repository, fs, v1Snap := repositoryWithLegacyV1(t)

	keyNow, _ := accounts.ParseTimestamp("2026-10-10T00:00:00Z")
	verifier, _ := app.NewGenericAPIKeyVerifierFromRaw(bytes.Repeat([]byte("1"), 32))

	// Create first key
	keyID1, _ := app.ParseGenericAPIKeyID("key-001")
	name1, _ := accounts.ParseDisplayLabel("Key 1")
	firstKey := app.GenericAPIKey{ID: keyID1, Name: name1, CreatedAt: keyNow, Verifier: verifier}
	res, err := repository.Commit(deadlineContext(t), app.CommitRequest{
		ExpectedRevision:    v1Snap.Revision,
		Accounts:            v1Snap.Accounts,
		PlatformCredentials: v1Snap.PlatformCredentials,
		KeyMutation: &app.KeyMutation{
			Type:       app.KeyMutationCreate,
			CreatedKey: &firstKey,
		},
	})
	if err != nil {
		t.Fatalf("first key create failed: %v", err)
	}

	// Duplicate key ID rejection
	dupReq := app.CommitRequest{
		ExpectedRevision:    res.Snapshot.Revision,
		Accounts:            res.Snapshot.Accounts,
		PlatformCredentials: res.Snapshot.PlatformCredentials,
		KeyMutation: &app.KeyMutation{
			Type:       app.KeyMutationCreate,
			CreatedKey: &firstKey,
		},
	}
	assertCommitErrorNoWrite(t, repository, fs, dupReq, CodeStateInvalidValue)

	// Fill keys up to capacity (maxGenericAPIKeys = 64)
	currentRev := res.Snapshot.Revision
	for i := 2; i <= 64; i++ {
		kID, _ := app.ParseGenericAPIKeyID(fmt.Sprintf("key-%03d", i))
		kName, _ := accounts.ParseDisplayLabel(fmt.Sprintf("Key %d", i))
		k := app.GenericAPIKey{ID: kID, Name: kName, CreatedAt: keyNow, Verifier: verifier}
		res, err = repository.Commit(deadlineContext(t), app.CommitRequest{
			ExpectedRevision:    currentRev,
			Accounts:            res.Snapshot.Accounts,
			PlatformCredentials: res.Snapshot.PlatformCredentials,
			KeyMutation: &app.KeyMutation{
				Type:       app.KeyMutationCreate,
				CreatedKey: &k,
			},
		})
		if err != nil {
			t.Fatalf("create key %d failed: %v", i, err)
		}
		currentRev = res.Snapshot.Revision
	}
	if len(res.Snapshot.GenericAPIKeys) != 64 {
		t.Fatalf("expected 64 keys, got %d", len(res.Snapshot.GenericAPIKeys))
	}

	// Full capacity (64 keys) + duplicate key ID must return CodeStateInvalidValue (duplicate), NOT CodeStateTooLarge
	kID65, _ := app.ParseGenericAPIKeyID("key-065")
	kName65, _ := accounts.ParseDisplayLabel("Key 65")
	dupKeyAtCapReq := app.CommitRequest{
		ExpectedRevision:    currentRev,
		Accounts:            res.Snapshot.Accounts,
		PlatformCredentials: res.Snapshot.PlatformCredentials,
		KeyMutation: &app.KeyMutation{
			Type: app.KeyMutationCreate,
			CreatedKey: &app.GenericAPIKey{
				ID:        res.Snapshot.GenericAPIKeys[0].ID,
				Name:      kName65,
				CreatedAt: keyNow,
				Verifier:  verifier,
			},
		},
	}
	assertCommitErrorNoWrite(t, repository, fs, dupKeyAtCapReq, CodeStateInvalidValue)

	// 65th unique key creation must be rejected with CodeStateTooLarge
	k65 := app.GenericAPIKey{ID: kID65, Name: kName65, CreatedAt: keyNow, Verifier: verifier}
	overCapReq := app.CommitRequest{
		ExpectedRevision:    currentRev,
		Accounts:            res.Snapshot.Accounts,
		PlatformCredentials: res.Snapshot.PlatformCredentials,
		KeyMutation: &app.KeyMutation{
			Type:       app.KeyMutationCreate,
			CreatedKey: &k65,
		},
	}
	assertCommitErrorNoWrite(t, repository, fs, overCapReq, CodeStateTooLarge)
}

func TestRepositoryPreconditionPrecedesMalformedMutation(t *testing.T) {
	t.Parallel()
	repository, fs := repositoryWithSnapshot(t, validSnapshot(t))
	current := loadMemorySnapshot(t, repository)

	t.Run("syntactically malformed KeyMutation fails fast before acquiring lock", func(t *testing.T) {
		malformedMutation := &app.KeyMutation{
			Type:       app.KeyMutationCreate,
			CreatedKey: nil,
		}
		staleReq := app.CommitRequest{
			ExpectedRevision:    current.Revision + 100,
			Accounts:            current.Accounts,
			PlatformCredentials: current.PlatformCredentials,
			KeyMutation:         malformedMutation,
		}
		before := fs.exclusiveCalls
		assertCommitErrorNoWrite(t, repository, fs, staleReq, CodeStateInvalidValue)
		if fs.exclusiveCalls != before {
			t.Fatalf("malformed KeyMutation acquired lock %d times, want 0", fs.exclusiveCalls-before)
		}

		genMismatchReq := app.CommitRequest{
			ExpectedRevision:    current.Revision,
			Accounts:            current.Accounts,
			PlatformCredentials: current.PlatformCredentials,
			AccountGenerationPreconditions: []app.AccountGenerationPrecondition{
				accountPresent(current.Accounts[0].Account.ID, 9999),
			},
			KeyMutation: malformedMutation,
		}
		before = fs.exclusiveCalls
		assertCommitErrorNoWrite(t, repository, fs, genMismatchReq, CodeStateInvalidValue)
		if fs.exclusiveCalls != before {
			t.Fatalf("malformed KeyMutation with generation precondition acquired lock %d times, want 0", fs.exclusiveCalls-before)
		}
	})

	t.Run("revision and generation preconditions precede semantic key mutation rule errors", func(t *testing.T) {
		keyID, _ := app.ParseGenericAPIKeyID("valid-semantic-check-key")
		keyName, _ := accounts.ParseDisplayLabel("Semantic Check Key")
		keyNow, _ := accounts.ParseTimestamp("2026-10-10T00:00:00Z")
		verifier, err := app.NewGenericAPIKeyVerifierFromRaw(bytes.Repeat([]byte("v"), 32))
		if err != nil {
			t.Fatal(err)
		}
		validMutation := &app.KeyMutation{
			Type: app.KeyMutationCreate,
			CreatedKey: &app.GenericAPIKey{
				ID:        keyID,
				Name:      keyName,
				CreatedAt: keyNow,
				Verifier:  verifier,
			},
		}

		// Valid KeyMutationCreate combined with AccountGenerationPreconditions violates
		// the in-lock semantic rule (key mutations forbid account preconditions),
		// so stale revision and stale generation must still be returned first.
		staleReq := app.CommitRequest{
			ExpectedRevision:    current.Revision + 100,
			Accounts:            current.Accounts,
			PlatformCredentials: current.PlatformCredentials,
			AccountGenerationPreconditions: []app.AccountGenerationPrecondition{
				accountPresent(current.Accounts[0].Account.ID, current.Accounts[0].Account.CredentialGeneration.Uint64()),
			},
			KeyMutation: validMutation,
		}
		assertCommitErrorNoWrite(t, repository, fs, staleReq, CodeStateStaleRevision)

		genMismatchReq := app.CommitRequest{
			ExpectedRevision:    current.Revision,
			Accounts:            current.Accounts,
			PlatformCredentials: current.PlatformCredentials,
			AccountGenerationPreconditions: []app.AccountGenerationPrecondition{
				accountPresent(current.Accounts[0].Account.ID, 9999),
			},
			KeyMutation: validMutation,
		}
		assertCommitErrorNoWrite(t, repository, fs, genMismatchReq, CodeStateStaleGeneration)
	})
}

func TestRepositoryMissingTargetDeleteNoOp(t *testing.T) {
	t.Parallel()

	// 1. Absent state + valid missing DeleteID -> Changed: false, clean no-op, no file created
	repository, fs := newMemoryRepository(t)
	delID, _ := app.ParseGenericAPIKeyID("key-missing-001")
	delMutation := &app.KeyMutation{
		Type:     app.KeyMutationDelete,
		DeleteID: &delID,
	}
	absentReq := app.CommitRequest{
		ExpectedRevision: 0,
		KeyMutation:      delMutation,
	}
	res, err := repository.Commit(deadlineContext(t), absentReq)
	if err != nil {
		t.Fatalf("absent missing delete failed: %v", err)
	}
	if res.Changed || res.Snapshot.Revision != 0 || res.Snapshot.SchemaVersion != 0 {
		t.Fatalf("unexpected absent delete result: %#v", res)
	}
	if fs.replaceCalls != 0 || fs.exists {
		t.Fatal("file was written on absent delete no-op")
	}

	// 2. V1 state + valid missing DeleteID -> Changed: false, clean no-op, schema stays v1
	v1Repo, v1FS, v1Cur := repositoryWithLegacyV1(t)
	v1Req := app.CommitRequest{
		ExpectedRevision:    v1Cur.Revision,
		Accounts:            v1Cur.Accounts,
		PlatformCredentials: v1Cur.PlatformCredentials,
		KeyMutation:         delMutation,
	}
	res1, err := v1Repo.Commit(deadlineContext(t), v1Req)
	if err != nil {
		t.Fatalf("v1 missing delete failed: %v", err)
	}
	if res1.Changed || res1.Snapshot.Revision != v1Cur.Revision || res1.Snapshot.SchemaVersion != 1 {
		t.Fatalf("unexpected v1 delete result: %#v", res1)
	}
	if v1FS.content != nil && bytes.Contains(v1FS.content, []byte(`"schema_version": 2`)) {
		t.Fatal("v1 upgraded to v2 on missing delete no-op")
	}
}

func TestRepositoryMaxRevisionNoOpSuccess(t *testing.T) {
	t.Parallel()

	// 1. MaxUint64 on v1 snapshot with no-op must succeed with Changed: false
	v1Repo, _ := repositoryWithRaw(t, legacyV1WithRevision(math.MaxUint64))
	v1Max := loadMemorySnapshot(t, v1Repo)
	noOpV1 := requestForSnapshot(v1Max, math.MaxUint64)
	resV1, err := v1Repo.Commit(deadlineContext(t), noOpV1)
	if err != nil || resV1.Changed || resV1.Snapshot.Revision != math.MaxUint64 {
		t.Fatalf("v1 max revision no-op failed: %#v, %v", resV1, err)
	}

	// 2. MaxUint64 on v2 snapshot with no-op must succeed with Changed: false
	mgmt, _ := app.NewManagementCredential(bytes.Repeat([]byte("m"), 32))
	kID, _ := app.ParseGenericAPIKeyID("key-max-001")
	kName, _ := accounts.ParseDisplayLabel("Key Max")
	kNow, _ := accounts.ParseTimestamp("2026-10-10T00:00:00Z")
	verifier, _ := app.NewGenericAPIKeyVerifierFromRaw(bytes.Repeat([]byte("k"), 32))
	v2Max := validSnapshot(t)
	v2Max.SchemaVersion = 2
	v2Max.Revision = math.MaxUint64
	v2Max.ManagementCredential = mgmt
	v2Max.GenericAPIKeys = []app.GenericAPIKey{{
		ID:        kID,
		Name:      kName,
		CreatedAt: kNow,
		Verifier:  verifier,
	}}
	v2Repo, v2FS := repositoryWithSnapshot(t, v2Max)
	v2FS.content = encodeSnapshot(t, v2Repo.codec, v2Max)
	noOpV2 := requestForSnapshot(v2Max, math.MaxUint64)
	resV2, err := v2Repo.Commit(deadlineContext(t), noOpV2)
	if err != nil || resV2.Changed || resV2.Snapshot.Revision != math.MaxUint64 {
		t.Fatalf("v2 max revision no-op failed: %#v, %v", resV2, err)
	}
}

func TestRepositoryV2PreservationOnNormalWriters(t *testing.T) {
	t.Parallel()

	mgmt, err := app.NewManagementCredential(bytes.Repeat([]byte("m"), 32))
	if err != nil {
		t.Fatal(err)
	}
	kID, _ := app.ParseGenericAPIKeyID("key-preserve-001")
	kName, _ := accounts.ParseDisplayLabel("Key Preserve")
	kNow, _ := accounts.ParseTimestamp("2026-10-10T00:00:00Z")
	verifier, _ := app.NewGenericAPIKeyVerifierFromRaw(bytes.Repeat([]byte("k"), 32))

	v2Base := validSnapshot(t)
	v2Base.SchemaVersion = 2
	v2Base.Revision = 1
	v2Base.ManagementCredential = mgmt
	v2Base.GenericAPIKeys = []app.GenericAPIKey{{
		ID:        kID,
		Name:      kName,
		CreatedAt: kNow,
		Verifier:  verifier,
	}}

	repository, fs := repositoryWithSnapshot(t, v2Base)
	fs.content = encodeSnapshot(t, repository.codec, v2Base)

	// Mutate an account without touching KeyMutation (simulating normal writer)
	current := loadMemorySnapshot(t, repository)
	req := requestForSnapshot(current, current.Revision)
	req.Accounts[0].Account.DisplayLabel, _ = accounts.ParseDisplayLabel("Updated by Account Writer")
	req.Accounts[0].Account.UpdatedAt, _ = accounts.ParseTimestamp("2026-10-10T00:00:01Z")
	req.AccountGenerationPreconditions = []app.AccountGenerationPrecondition{
		accountPresent(req.Accounts[0].Account.ID, 1),
	}

	res, err := repository.Commit(deadlineContext(t), req)
	if err != nil {
		t.Fatalf("commit failed: %v", err)
	}
	if !res.Changed {
		t.Fatal("expected changed commit")
	}
	if res.Snapshot.SchemaVersion != 2 {
		t.Fatalf("expected SchemaVersion 2, got %d", res.Snapshot.SchemaVersion)
	}
	if res.Snapshot.ManagementCredential == nil {
		t.Fatal("expected ManagementCredential preserved, got nil")
	}
	if len(res.Snapshot.GenericAPIKeys) != 1 || res.Snapshot.GenericAPIKeys[0].ID.String() != "key-preserve-001" {
		t.Fatalf("expected GenericAPIKeys preserved, got %#v", res.Snapshot.GenericAPIKeys)
	}

	// Verify persistence in filesystem preserves v2
	reloaded, err := repository.Load(deadlineContext(t))
	if err != nil {
		t.Fatalf("reload failed: %v", err)
	}
	if reloaded.SchemaVersion != 2 || len(reloaded.GenericAPIKeys) != 1 || reloaded.ManagementCredential == nil {
		t.Fatalf("reloaded v2 state altered: %#v", reloaded)
	}
}

func TestKeyMutationNegativesAndDrift(t *testing.T) {
	t.Parallel()

	v2Base := validSnapshot(t)
	v2Base.SchemaVersion = 2
	v2Base.Revision = 1
	mgmt, err := app.NewManagementCredential(bytes.Repeat([]byte("m"), 32))
	if err != nil {
		t.Fatal(err)
	}
	kID, _ := app.ParseGenericAPIKeyID("key-neg-001")
	kName, _ := accounts.ParseDisplayLabel("Key Neg")
	kNow, _ := accounts.ParseTimestamp("2026-10-10T00:00:00Z")
	verifier, _ := app.NewGenericAPIKeyVerifierFromRaw(bytes.Repeat([]byte("n"), 32))
	v2Base.ManagementCredential = mgmt
	v2Base.GenericAPIKeys = []app.GenericAPIKey{{ID: kID, Name: kName, CreatedAt: kNow, Verifier: verifier}}

	repo, fs := repositoryWithSnapshot(t, v2Base)
	fs.content = encodeSnapshot(t, repo.codec, v2Base)

	kNewID, _ := app.ParseGenericAPIKeyID("key-neg-002")
	newKey := app.GenericAPIKey{ID: kNewID, Name: kName, CreatedAt: kNow, Verifier: verifier}

	t.Run("forbidden_preconditions", func(t *testing.T) {
		// Create with AccountGenerationPreconditions
		req := app.CommitRequest{
			ExpectedRevision:    1,
			Accounts:            v2Base.Accounts,
			PlatformCredentials: v2Base.PlatformCredentials,
			KeyMutation:         &app.KeyMutation{Type: app.KeyMutationCreate, CreatedKey: &newKey},
			AccountGenerationPreconditions: []app.AccountGenerationPrecondition{
				accountPresent(v2Base.Accounts[0].Account.ID, 1),
			},
		}
		_, err := repo.Commit(deadlineContext(t), req)
		assertStateCode(t, err, CodeStateInvalidValue)

		// Create with PlatformGenerationPreconditions
		pGen, _ := accounts.NewGeneration(1)
		req = app.CommitRequest{
			ExpectedRevision:    1,
			Accounts:            v2Base.Accounts,
			PlatformCredentials: v2Base.PlatformCredentials,
			KeyMutation:         &app.KeyMutation{Type: app.KeyMutationCreate, CreatedKey: &newKey},
			PlatformGenerationPreconditions: []app.PlatformGenerationPrecondition{{
				PlatformID:         v2Base.PlatformCredentials[0].PlatformID,
				ExpectedPresence:   true,
				ExpectedGeneration: &pGen,
			}},
		}
		_, err = repo.Commit(deadlineContext(t), req)
		assertStateCode(t, err, CodeStateInvalidValue)

		// Delete with AccountGenerationPreconditions
		delID := kID
		req = app.CommitRequest{
			ExpectedRevision:    1,
			Accounts:            v2Base.Accounts,
			PlatformCredentials: v2Base.PlatformCredentials,
			KeyMutation:         &app.KeyMutation{Type: app.KeyMutationDelete, DeleteID: &delID},
			AccountGenerationPreconditions: []app.AccountGenerationPrecondition{
				accountPresent(v2Base.Accounts[0].Account.ID, 1),
			},
		}
		_, err = repo.Commit(deadlineContext(t), req)
		assertStateCode(t, err, CodeStateInvalidValue)

		// Delete with PlatformGenerationPreconditions
		req = app.CommitRequest{
			ExpectedRevision:    1,
			Accounts:            v2Base.Accounts,
			PlatformCredentials: v2Base.PlatformCredentials,
			KeyMutation:         &app.KeyMutation{Type: app.KeyMutationDelete, DeleteID: &delID},
			PlatformGenerationPreconditions: []app.PlatformGenerationPrecondition{{
				PlatformID:         v2Base.PlatformCredentials[0].PlatformID,
				ExpectedPresence:   true,
				ExpectedGeneration: &pGen,
			}},
		}
		_, err = repo.Commit(deadlineContext(t), req)
		assertStateCode(t, err, CodeStateInvalidValue)
	})

	t.Run("forbidden_drift", func(t *testing.T) {
		// Account drift during Create
		driftAccounts := append([]app.StateAccount(nil), v2Base.Accounts...)
		driftAccounts[0].Account.DisplayLabel, _ = accounts.ParseDisplayLabel("Drifted Account")
		driftAccounts[0].Account.UpdatedAt, _ = accounts.ParseTimestamp("2026-10-10T00:00:01Z")
		req := app.CommitRequest{
			ExpectedRevision:    1,
			Accounts:            driftAccounts,
			PlatformCredentials: v2Base.PlatformCredentials,
			KeyMutation:         &app.KeyMutation{Type: app.KeyMutationCreate, CreatedKey: &newKey},
		}
		_, err := repo.Commit(deadlineContext(t), req)
		assertStateCode(t, err, CodeStateInvalidValue)

		// Platform drift during Create
		pGen2, _ := accounts.NewGeneration(2)
		driftPlatforms := append([]app.PlatformCredential(nil), v2Base.PlatformCredentials...)
		driftPlatforms[0].Generation = pGen2
		req = app.CommitRequest{
			ExpectedRevision:    1,
			Accounts:            v2Base.Accounts,
			PlatformCredentials: driftPlatforms,
			KeyMutation:         &app.KeyMutation{Type: app.KeyMutationCreate, CreatedKey: &newKey},
		}
		_, err = repo.Commit(deadlineContext(t), req)
		assertStateCode(t, err, CodeStateInvalidValue)

		// Account drift during Delete
		delID := kID
		req = app.CommitRequest{
			ExpectedRevision:    1,
			Accounts:            driftAccounts,
			PlatformCredentials: v2Base.PlatformCredentials,
			KeyMutation:         &app.KeyMutation{Type: app.KeyMutationDelete, DeleteID: &delID},
		}
		_, err = repo.Commit(deadlineContext(t), req)
		assertStateCode(t, err, CodeStateInvalidValue)

		// Platform drift during Delete
		req = app.CommitRequest{
			ExpectedRevision:    1,
			Accounts:            v2Base.Accounts,
			PlatformCredentials: driftPlatforms,
			KeyMutation:         &app.KeyMutation{Type: app.KeyMutationDelete, DeleteID: &delID},
		}
		_, err = repo.Commit(deadlineContext(t), req)
		assertStateCode(t, err, CodeStateInvalidValue)
	})

	t.Run("invalid_combinations", func(t *testing.T) {
		delID := kID
		// Create with DeleteID set
		req := app.CommitRequest{
			ExpectedRevision:    1,
			Accounts:            v2Base.Accounts,
			PlatformCredentials: v2Base.PlatformCredentials,
			KeyMutation:         &app.KeyMutation{Type: app.KeyMutationCreate, CreatedKey: &newKey, DeleteID: &delID},
		}
		_, err := repo.Commit(deadlineContext(t), req)
		assertStateCode(t, err, CodeStateInvalidValue)

		// Delete with CreatedKey set
		req = app.CommitRequest{
			ExpectedRevision:    1,
			Accounts:            v2Base.Accounts,
			PlatformCredentials: v2Base.PlatformCredentials,
			KeyMutation:         &app.KeyMutation{Type: app.KeyMutationDelete, DeleteID: &delID, CreatedKey: &newKey},
		}
		_, err = repo.Commit(deadlineContext(t), req)
		assertStateCode(t, err, CodeStateInvalidValue)

		// Invalid mutation type
		req = app.CommitRequest{
			ExpectedRevision:    1,
			Accounts:            v2Base.Accounts,
			PlatformCredentials: v2Base.PlatformCredentials,
			KeyMutation:         &app.KeyMutation{Type: app.KeyMutationType(250)},
		}
		_, err = repo.Commit(deadlineContext(t), req)
		assertStateCode(t, err, CodeStateInvalidValue)
	})
}

func TestKeyMutationDisposalIsolation(t *testing.T) {
	t.Parallel()

	repo, _, v1Snap := repositoryWithLegacyV1(t)

	kID1, _ := app.ParseGenericAPIKeyID("key-iso-001")
	kName, _ := accounts.ParseDisplayLabel("Key Iso")
	kNow, _ := accounts.ParseTimestamp("2026-10-10T00:00:00Z")
	verifier, _ := app.NewGenericAPIKeyVerifierFromRaw(bytes.Repeat([]byte("1"), 32))
	newKey1 := app.GenericAPIKey{ID: kID1, Name: kName, CreatedAt: kNow, Verifier: verifier}

	req1 := app.CommitRequest{
		ExpectedRevision:    v1Snap.Revision,
		Accounts:            v1Snap.Accounts,
		PlatformCredentials: v1Snap.PlatformCredentials,
		KeyMutation: &app.KeyMutation{
			Type:       app.KeyMutationCreate,
			CreatedKey: &newKey1,
		},
	}
	res1, err := repo.Commit(deadlineContext(t), req1)
	if err != nil {
		t.Fatalf("commit 1 failed: %v", err)
	}
	var mgmt1Bytes []byte
	if err := res1.Snapshot.ManagementCredential.UseBytes(func(b []byte) error {
		mgmt1Bytes = bytes.Clone(b)
		return nil
	}); err != nil || len(mgmt1Bytes) != 32 {
		t.Fatalf("expected 32-byte generated management credential, err=%v len=%d", err, len(mgmt1Bytes))
	}

	// Disposing result snapshot must not affect stored state or subsequent commits
	res1.Snapshot.Dispose()

	kID2, _ := app.ParseGenericAPIKeyID("key-iso-002")
	newKey2 := app.GenericAPIKey{ID: kID2, Name: kName, CreatedAt: kNow, Verifier: verifier}
	req2 := app.CommitRequest{
		ExpectedRevision:    res1.Snapshot.Revision,
		Accounts:            v1Snap.Accounts,
		PlatformCredentials: v1Snap.PlatformCredentials,
		KeyMutation: &app.KeyMutation{
			Type:       app.KeyMutationCreate,
			CreatedKey: &newKey2,
		},
	}
	res2, err := repo.Commit(deadlineContext(t), req2)
	if err != nil {
		t.Fatalf("commit 2 failed: %v", err)
	}

	var repoMgmtValid bool
	_ = res2.Snapshot.ManagementCredential.UseBytes(func(b []byte) error {
		repoMgmtValid = bytes.Equal(b, mgmt1Bytes)
		return nil
	})
	if !repoMgmtValid {
		t.Fatal("repository snapshot management credential changed or corrupted after prior snapshot disposal")
	}

	res2.Snapshot.Dispose()
}

func TestKeyMutationCrossCASRace(t *testing.T) {
	t.Parallel()

	v2Base := validSnapshot(t)
	defer v2Base.Dispose()
	v2Base.SchemaVersion = 2
	v2Base.Revision = 1
	mgmt, _ := app.NewManagementCredential(bytes.Repeat([]byte("m"), 32))
	kID, _ := app.ParseGenericAPIKeyID("key-cas-001")
	kName, _ := accounts.ParseDisplayLabel("Key CAS")
	kNow, _ := accounts.ParseTimestamp("2026-10-10T00:00:00Z")
	verifier, _ := app.NewGenericAPIKeyVerifierFromRaw(bytes.Repeat([]byte("c"), 32))
	v2Base.ManagementCredential = mgmt
	v2Base.GenericAPIKeys = []app.GenericAPIKey{{ID: kID, Name: kName, CreatedAt: kNow, Verifier: verifier}}

	origAcc := v2Base.Accounts[0].Account
	origPlatID := v2Base.PlatformCredentials[0].PlatformID
	var origPlatKeyBytes []byte
	_ = v2Base.PlatformCredentials[0].GatewayKey.UseBytes(func(b []byte) error {
		origPlatKeyBytes = bytes.Clone(b)
		return nil
	})
	expectedMgmtBytes := bytes.Repeat([]byte("m"), 32)
	origKeyID := kID
	origKeyName := kName
	origKeyNow := kNow
	origKeyVerifier := verifier

	repo, fs := repositoryWithSnapshot(t, v2Base)
	fs.content = encodeSnapshot(t, repo.codec, v2Base)

	// Writer A: normal account mutation at revision 1
	accReq := requestForSnapshot(v2Base, 1)
	accReq.Accounts[0].Account.DisplayLabel, _ = accounts.ParseDisplayLabel("CAS Winner")
	accReq.Accounts[0].Account.UpdatedAt, _ = accounts.ParseTimestamp("2026-10-10T00:00:01Z")
	accReq.AccountGenerationPreconditions = []app.AccountGenerationPrecondition{
		accountPresent(accReq.Accounts[0].Account.ID, 1),
	}

	// Writer B: normal platform mutation at revision 1
	pGen2, _ := accounts.NewGeneration(2)
	platKey2, _ := app.NewPlatformGatewayKey(bytes.Repeat([]byte("p"), 16))
	defer platKey2.Dispose()
	platReq := requestForSnapshot(v2Base, 1)
	platReq.PlatformCredentials = []app.PlatformCredential{
		{
			PlatformID: v2Base.PlatformCredentials[0].PlatformID,
			Generation: pGen2,
			GatewayKey: platKey2,
		},
	}
	platReq.PlatformGenerationPreconditions = []app.PlatformGenerationPrecondition{
		platformPresent(v2Base.PlatformCredentials[0].PlatformID, 1),
	}

	// Writer C: KeyMutationCreate at revision 1
	kID2, _ := app.ParseGenericAPIKeyID("key-cas-002")
	newKey2 := app.GenericAPIKey{ID: kID2, Name: kName, CreatedAt: kNow, Verifier: verifier}
	keyReq := app.CommitRequest{
		ExpectedRevision:    1,
		Accounts:            v2Base.Accounts,
		PlatformCredentials: v2Base.PlatformCredentials,
		KeyMutation: &app.KeyMutation{
			Type:       app.KeyMutationCreate,
			CreatedKey: &newKey2,
		},
	}

	// Genuinely concurrent race with start barrier across account, platform, and key mutators
	start := make(chan struct{})
	type outcome struct {
		name   string
		result app.CommitResult
		err    error
	}
	results := make(chan outcome, 3)

	go func() {
		<-start
		res, err := repo.Commit(deadlineContext(t), accReq)
		results <- outcome{name: "account", result: res, err: err}
	}()

	go func() {
		<-start
		res, err := repo.Commit(deadlineContext(t), platReq)
		results <- outcome{name: "platform", result: res, err: err}
	}()

	go func() {
		<-start
		res, err := repo.Commit(deadlineContext(t), keyReq)
		results <- outcome{name: "key", result: res, err: err}
	}()

	close(start)

	var winner string
	var winnerResult app.CommitResult
	staleCount := 0

	for i := 0; i < 3; i++ {
		out := <-results
		if out.err == nil {
			if !out.result.Changed || out.result.Snapshot.Revision != 2 {
				t.Fatalf("winner %s produced invalid result: %#v", out.name, out.result)
			}
			winner = out.name
			winnerResult = out.result
		} else {
			assertStateCode(t, out.err, CodeStateStaleRevision)
			staleCount++
		}
	}

	if winner == "" || staleCount != 2 {
		t.Fatalf("expected exactly 1 winner and 2 stale revisions; got winner=%s staleCount=%d", winner, staleCount)
	}
	defer winnerResult.Snapshot.Dispose()

	// Reloaded state retains Winner's changes and preserves all other state without corruption
	reloaded, err := repo.Load(deadlineContext(t))
	if err != nil {
		t.Fatalf("reload failed: %v", err)
	}
	defer reloaded.Dispose()

	assertDeepEqualState := func(t *testing.T, snap app.StateSnapshot, label string) {
		t.Helper()
		if snap.Revision != 2 {
			t.Fatalf("%s revision = %d, want 2", label, snap.Revision)
		}
		if snap.SchemaVersion != 2 {
			t.Fatalf("%s schema version = %d, want 2", label, snap.SchemaVersion)
		}
		// 1. ManagementCredential deep byte equality
		if snap.ManagementCredential == nil {
			t.Fatalf("%s management credential is nil", label)
		}
		if err := snap.ManagementCredential.Validate(); err != nil {
			t.Fatalf("%s management credential invalid: %v", label, err)
		}
		var mgmtBytes []byte
		err := snap.ManagementCredential.UseBytes(func(b []byte) error {
			mgmtBytes = bytes.Clone(b)
			return nil
		})
		if err != nil || !bytes.Equal(mgmtBytes, expectedMgmtBytes) {
			t.Fatalf("%s management credential bytes mismatch", label)
		}

		// 2. Platform deep byte and generation equality
		if len(snap.PlatformCredentials) != 1 {
			t.Fatalf("%s platform credentials count = %d, want 1", label, len(snap.PlatformCredentials))
		}
		plat := snap.PlatformCredentials[0]
		if plat.PlatformID != origPlatID {
			t.Fatalf("%s platform ID = %v, want %v", label, plat.PlatformID, origPlatID)
		}
		var platKeyBytes []byte
		err = plat.GatewayKey.UseBytes(func(b []byte) error {
			platKeyBytes = bytes.Clone(b)
			return nil
		})
		if err != nil {
			t.Fatalf("%s failed to read platform gateway key bytes: %v", label, err)
		}

		// 3. Account deep metadata equality
		if len(snap.Accounts) != 1 {
			t.Fatalf("%s accounts count = %d, want 1", label, len(snap.Accounts))
		}
		acc := snap.Accounts[0].Account
		if acc.ID != origAcc.ID || acc.ProviderID != origAcc.ProviderID || acc.Kind != origAcc.Kind || acc.ScopeKey != origAcc.ScopeKey {
			t.Fatalf("%s account immutable fields mutated: %#v", label, acc)
		}

		// 4. Winner specific assertions
		switch winner {
		case "account":
			if acc.DisplayLabel.String() != "CAS Winner" {
				t.Fatalf("%s account display label mismatch: got %s, want CAS Winner", label, acc.DisplayLabel)
			}
			if acc.UpdatedAt.String() != "2026-10-10T00:00:01Z" {
				t.Fatalf("%s account updated at mismatch: got %s", label, acc.UpdatedAt)
			}
			if plat.Generation.Uint64() != 1 {
				t.Fatalf("%s platform generation mutated by account winner: %d", label, plat.Generation.Uint64())
			}
			if !bytes.Equal(platKeyBytes, origPlatKeyBytes) {
				t.Fatalf("%s platform gateway key mutated by account winner", label)
			}
			if len(snap.GenericAPIKeys) != 1 {
				t.Fatalf("%s generic keys count = %d, want 1", label, len(snap.GenericAPIKeys))
			}
			k := snap.GenericAPIKeys[0]
			if k.ID != origKeyID || k.Name != origKeyName || k.CreatedAt != origKeyNow || !k.Verifier.Equal(origKeyVerifier) {
				t.Fatalf("%s generic key mutated by account winner: %#v", label, k)
			}

		case "platform":
			if plat.Generation.Uint64() != 2 {
				t.Fatalf("%s platform generation = %d, want 2", label, plat.Generation.Uint64())
			}
			if !bytes.Equal(platKeyBytes, bytes.Repeat([]byte("p"), 16)) {
				t.Fatalf("%s platform gateway key mismatch for platform winner", label)
			}
			if acc.DisplayLabel != origAcc.DisplayLabel || acc.UpdatedAt != origAcc.UpdatedAt {
				t.Fatalf("%s account mutated by platform winner: %#v", label, acc)
			}
			if len(snap.GenericAPIKeys) != 1 {
				t.Fatalf("%s generic keys count = %d, want 1", label, len(snap.GenericAPIKeys))
			}
			k := snap.GenericAPIKeys[0]
			if k.ID != origKeyID || k.Name != origKeyName || k.CreatedAt != origKeyNow || !k.Verifier.Equal(origKeyVerifier) {
				t.Fatalf("%s generic key mutated by platform winner: %#v", label, k)
			}

		case "key":
			if len(snap.GenericAPIKeys) != 2 {
				t.Fatalf("%s generic keys count = %d, want 2", label, len(snap.GenericAPIKeys))
			}
			keyMap := make(map[string]app.GenericAPIKey)
			for _, k := range snap.GenericAPIKeys {
				keyMap[k.ID.String()] = k
			}
			k1, ok1 := keyMap[origKeyID.String()]
			k2, ok2 := keyMap[kID2.String()]
			if !ok1 || !ok2 {
				t.Fatalf("%s generic key IDs mismatch: got keys %#v", label, snap.GenericAPIKeys)
			}
			if k1.Name != origKeyName || k1.CreatedAt != origKeyNow || !k1.Verifier.Equal(origKeyVerifier) {
				t.Fatalf("%s key 1 metadata mutated: %#v", label, k1)
			}
			if k2.Name != kName || k2.CreatedAt != kNow || !k2.Verifier.Equal(verifier) {
				t.Fatalf("%s key 2 metadata mismatch: %#v", label, k2)
			}
			if acc.DisplayLabel != origAcc.DisplayLabel || acc.UpdatedAt != origAcc.UpdatedAt {
				t.Fatalf("%s account mutated by key winner: %#v", label, acc)
			}
			if plat.Generation.Uint64() != 1 {
				t.Fatalf("%s platform generation mutated by key winner: %d", label, plat.Generation.Uint64())
			}
			if !bytes.Equal(platKeyBytes, origPlatKeyBytes) {
				t.Fatalf("%s platform gateway key mutated by key winner", label)
			}
		}
	}

	assertDeepEqualState(t, winnerResult.Snapshot, "winnerResult")
	assertDeepEqualState(t, reloaded, "reloaded")
}

func TestKeyMutationDurabilityFaultReplacement(t *testing.T) {
	t.Parallel()

	kID, _ := app.ParseGenericAPIKeyID("key-fault-001")
	kName, _ := accounts.ParseDisplayLabel("Key Fault")
	kNow, _ := accounts.ParseTimestamp("2026-10-10T00:00:00Z")
	verifier, _ := app.NewGenericAPIKeyVerifierFromRaw(bytes.Repeat([]byte("f"), 32))
	newKey := app.GenericAPIKey{ID: kID, Name: kName, CreatedAt: kNow, Verifier: verifier}

	makeReq := func(v1Snap app.StateSnapshot) app.CommitRequest {
		return app.CommitRequest{
			ExpectedRevision:    v1Snap.Revision,
			Accounts:            v1Snap.Accounts,
			PlatformCredentials: v1Snap.PlatformCredentials,
			KeyMutation: &app.KeyMutation{
				Type:       app.KeyMutationCreate,
				CreatedKey: &newKey,
			},
		}
	}

	t.Run("pre_replace_failure", func(t *testing.T) {
		repo, fs, v1Snap := repositoryWithLegacyV1(t)
		req := makeReq(v1Snap)
		initialBytes := bytes.Clone(fs.content)
		fs.replaceErr = errors.New("simulated disk full")

		result, err := repo.Commit(deadlineContext(t), req)
		assertStateCode(t, err, CodeStateIOUnavailable)
		if result.Changed {
			t.Fatal("expected result.Changed == false on pre-replace failure")
		}
		if err.Error() != string(CodeStateIOUnavailable) {
			t.Fatal("precommit error leaked raw cause")
		}
		if !bytes.Equal(fs.content, initialBytes) {
			t.Fatal("durable content on disk was mutated during failed replacement")
		}
		// Reload returns untouched initial snapshot
		reloaded, err := repo.Load(deadlineContext(t))
		if err != nil {
			t.Fatalf("reload failed: %v", err)
		}
		defer reloaded.Dispose()
		if reloaded.SchemaVersion != 1 || reloaded.Revision != v1Snap.Revision {
			t.Fatalf("reloaded state altered after failed commit: %#v", reloaded)
		}
	})

	t.Run("post_commit_durability_uncertainty", func(t *testing.T) {
		var capturedMgmt []*app.ManagementCredential
		obs := withManagementCredentialObserver(func(m *app.ManagementCredential) {
			capturedMgmt = append(capturedMgmt, m)
		})
		repo, fs, v1Snap := repositoryWithLegacyV1(t, obs)
		req := makeReq(v1Snap)
		fs.afterCallbackErr = codedFilesystemError{
			code:  localfs.CodeDurability,
			cause: errors.New("SENTINEL_DURABILITY_UNCERTAIN"),
		}

		result, err := repo.Commit(deadlineContext(t), req)
		assertStateCode(t, err, CodeStateCommitUncertain)
		if result.Changed {
			t.Fatal("expected result.Changed == false on durability uncertainty")
		}
		if err.Error() != string(CodeStateCommitUncertain) {
			t.Fatal("durability uncertainty leaked raw cause")
		}

		// Verify unreturned result snapshot credentials were disposed
		if len(capturedMgmt) == 0 {
			t.Fatal("expected management credential to have been decoded during verified snapshot creation")
		}
		lastCapturedMgmt := capturedMgmt[len(capturedMgmt)-1]
		if err := lastCapturedMgmt.Validate(); err == nil {
			t.Fatal("unreturned result snapshot management credential was not disposed on commit error")
		}
	})

	t.Run("application Create wired to real repository durability uncertainty fails closed", func(t *testing.T) {
		repo, fs, _ := repositoryWithLegacyV1(t)
		fs.afterCallbackErr = codedFilesystemError{
			code:  localfs.CodeDurability,
			cause: errors.New("SENTINEL_DURABILITY_UNCERTAIN"),
		}

		entropy := strings.NewReader(strings.Repeat("S", 1024))
		clock := func() time.Time { return time.Date(2026, 10, 10, 12, 0, 0, 0, time.UTC) }
		mgmtUseCase, err := app.NewAPIKeyManagement(repo, clock, entropy)
		if err != nil {
			t.Fatal(err)
		}

		keyName, _ := accounts.ParseDisplayLabel("uncertainty-key")
		createRes, createErr := mgmtUseCase.Create(deadlineContext(t), keyName)
		if createErr == nil {
			createRes.Dispose()
			t.Fatal("expected Create to fail on durability uncertainty")
		}
		if err := createRes.UseRawKey(func([]byte) error { return nil }); !errors.Is(err, app.ErrResultDisposed) {
			t.Fatalf("raw key must not be delivered on commit uncertainty: err=%v", err)
		}
		if createRes.KeyID().String() != "" {
			t.Fatal("key ID must not be delivered on commit uncertainty")
		}
		var att *app.CreateAttemptError
		if !errors.As(createErr, &att) || att.AttemptKeyID().String() == "" {
			t.Fatalf("expected CreateAttemptError carrying AttemptKeyID on commit uncertainty: %v", createErr)
		}
		if stateCode(createErr) != CodeStateCommitUncertain {
			t.Fatalf("expected state code CodeStateCommitUncertain, got %s", stateCode(createErr))
		}
		if strings.Contains(createErr.Error(), "SENTINEL_DURABILITY_UNCERTAIN") {
			t.Fatalf("createErr leaked durability cause: %v", createErr)
		}
	})

	t.Run("mid_flight_cancellation_disposal", func(t *testing.T) {
		var capturedMgmt []*app.ManagementCredential
		obs := withManagementCredentialObserver(func(m *app.ManagementCredential) {
			capturedMgmt = append(capturedMgmt, m)
		})
		repo, fs, v1Snap := repositoryWithLegacyV1(t, obs)
		req := makeReq(v1Snap)

		ctx, cancel := context.WithCancel(context.Background())
		ctxWithDeadline := withDeadline(t, ctx)

		// Cause cancellation inside replace, AFTER candidate has been encoded and decoded
		fs.onReplace = func() error {
			cancel()
			return codedFilesystemError{code: localfs.CodeCanceled, cause: context.Canceled}
		}

		result, err := repo.Commit(ctxWithDeadline, req)
		assertStateCode(t, err, CodeStateLockCanceled)
		if !errors.Is(err, context.Canceled) {
			t.Fatal("cancellation cause lost")
		}
		if result.Changed {
			t.Fatal("expected result.Changed == false on cancellation")
		}

		// The intermediate verified snapshot decoded prior to replace must be disposed
		if len(capturedMgmt) == 0 {
			t.Fatal("expected management credential to have been decoded before replace")
		}
		lastCapturedMgmt := capturedMgmt[len(capturedMgmt)-1]
		if err := lastCapturedMgmt.Validate(); err == nil {
			t.Fatal("intermediate decoded management credential was not disposed on mid-flight cancellation")
		}
	})

	t.Run("context_cancellation_and_deadline", func(t *testing.T) {
		repo, _, v1Snap := repositoryWithLegacyV1(t)
		req := makeReq(v1Snap)

		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		result, err := repo.Commit(withDeadline(t, canceledCtx), req)
		assertStateCode(t, err, CodeStateLockCanceled)
		if !errors.Is(err, context.Canceled) {
			t.Fatal("cancellation cause lost")
		}
		if result.Changed {
			t.Fatal("expected result.Changed == false on cancellation")
		}

		expiredCtx, cancelExpired := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancelExpired()
		result, err = repo.Commit(expiredCtx, req)
		assertStateCode(t, err, CodeStateLockTimeout)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal("deadline timeout cause lost")
		}
		if result.Changed {
			t.Fatal("expected result.Changed == false on deadline timeout")
		}
	})

	t.Run("delete_fault_and_uncertainty", func(t *testing.T) {
		repo, fs, v1Snap := repositoryWithLegacyV1(t)
		req := makeReq(v1Snap)
		// Cleanly commit create to bring repo to v2 with 1 key
		createRes, err := repo.Commit(deadlineContext(t), req)
		if err != nil {
			t.Fatalf("clean create failed: %v", err)
		}
		delRev := createRes.Snapshot.Revision
		createRes.Snapshot.Dispose()

		delID := kID
		delReq := app.CommitRequest{
			ExpectedRevision:    delRev,
			Accounts:            v1Snap.Accounts,
			PlatformCredentials: v1Snap.PlatformCredentials,
			KeyMutation: &app.KeyMutation{
				Type:     app.KeyMutationDelete,
				DeleteID: &delID,
			},
		}

		// 1. Delete pre-replace failure
		beforeDeleteBytes := bytes.Clone(fs.content)
		fs.replaceErr = errors.New("simulated disk full on delete")
		delResult, err := repo.Commit(deadlineContext(t), delReq)
		assertStateCode(t, err, CodeStateIOUnavailable)
		if delResult.Changed {
			t.Fatal("expected Changed == false on delete pre-replace failure")
		}
		if !bytes.Equal(fs.content, beforeDeleteBytes) {
			t.Fatal("durable content mutated on failed delete replace")
		}
		fs.replaceErr = nil

		// 2. Delete post-commit durability uncertainty
		var capturedDelMgmt []*app.ManagementCredential
		obsDel := withManagementCredentialObserver(func(m *app.ManagementCredential) {
			capturedDelMgmt = append(capturedDelMgmt, m)
		})
		repo2, fs2, v1Snap2 := repositoryWithLegacyV1(t, obsDel)
		createRes2, err := repo2.Commit(deadlineContext(t), makeReq(v1Snap2))
		if err != nil {
			t.Fatalf("clean create failed: %v", err)
		}
		delRev2 := createRes2.Snapshot.Revision
		createRes2.Snapshot.Dispose()

		delReq2 := app.CommitRequest{
			ExpectedRevision:    delRev2,
			Accounts:            v1Snap2.Accounts,
			PlatformCredentials: v1Snap2.PlatformCredentials,
			KeyMutation: &app.KeyMutation{
				Type:     app.KeyMutationDelete,
				DeleteID: &delID,
			},
		}

		fs2.afterCallbackErr = codedFilesystemError{
			code:  localfs.CodeDurability,
			cause: errors.New("SENTINEL_DELETE_DURABILITY_UNCERTAIN"),
		}
		delResult, err = repo2.Commit(deadlineContext(t), delReq2)
		assertStateCode(t, err, CodeStateCommitUncertain)
		if delResult.Changed {
			t.Fatal("expected Changed == false on delete durability uncertainty")
		}
		if err.Error() != string(CodeStateCommitUncertain) {
			t.Fatal("delete durability uncertainty leaked raw cause")
		}

		// Verify unreturned result snapshot credentials from delete were disposed
		if len(capturedDelMgmt) < 2 {
			t.Fatalf("expected at least 2 management credentials captured (create+delete), got %d", len(capturedDelMgmt))
		}
		lastDelMgmt := capturedDelMgmt[len(capturedDelMgmt)-1]
		if err := lastDelMgmt.Validate(); err == nil {
			t.Fatal("unreturned delete snapshot management credential was not disposed on commit error")
		}
	})
}

func TestKeyMutationMaxRevisionNoOpVsOverflow(t *testing.T) {
	t.Parallel()

	mgmt, _ := app.NewManagementCredential(bytes.Repeat([]byte("m"), 32))
	kID, _ := app.ParseGenericAPIKeyID("key-max-001")
	kName, _ := accounts.ParseDisplayLabel("Key Max")
	kNow, _ := accounts.ParseTimestamp("2026-10-10T00:00:00Z")
	verifier, _ := app.NewGenericAPIKeyVerifierFromRaw(bytes.Repeat([]byte("k"), 32))
	existingKey := app.GenericAPIKey{
		ID:        kID,
		Name:      kName,
		CreatedAt: kNow,
		Verifier:  verifier,
	}

	v2Max := validSnapshot(t)
	v2Max.SchemaVersion = 2
	v2Max.Revision = math.MaxUint64
	v2Max.ManagementCredential = mgmt
	v2Max.GenericAPIKeys = []app.GenericAPIKey{existingKey}

	repo, fs := repositoryWithSnapshot(t, v2Max)
	fs.content = encodeSnapshot(t, repo.codec, v2Max)

	// 1. Missing delete at MaxUint64 is a semantic no-op and must succeed with Changed: false
	missingID, _ := app.ParseGenericAPIKeyID("missing-key-999")
	reqMissing := app.CommitRequest{
		ExpectedRevision:    math.MaxUint64,
		Accounts:            v2Max.Accounts,
		PlatformCredentials: v2Max.PlatformCredentials,
		KeyMutation: &app.KeyMutation{
			Type:     app.KeyMutationDelete,
			DeleteID: &missingID,
		},
	}
	resMissing, err := repo.Commit(deadlineContext(t), reqMissing)
	if err != nil {
		t.Fatalf("missing delete at MaxUint64 must succeed as no-op: %v", err)
	}
	if resMissing.Changed {
		t.Fatal("expected Changed: false on missing delete")
	}
	if resMissing.Snapshot.Revision != math.MaxUint64 {
		t.Fatalf("expected Revision %d, got %d", uint64(math.MaxUint64), resMissing.Snapshot.Revision)
	}
	resMissing.Snapshot.Dispose()

	// 2. Real create at MaxUint64 must fail with CodeStateRevisionOverflow
	kNewID, _ := app.ParseGenericAPIKeyID("key-new-002")
	newKey := app.GenericAPIKey{
		ID:        kNewID,
		Name:      kName,
		CreatedAt: kNow,
		Verifier:  verifier,
	}
	reqCreate := app.CommitRequest{
		ExpectedRevision:    math.MaxUint64,
		Accounts:            v2Max.Accounts,
		PlatformCredentials: v2Max.PlatformCredentials,
		KeyMutation: &app.KeyMutation{
			Type:       app.KeyMutationCreate,
			CreatedKey: &newKey,
		},
	}
	_, err = repo.Commit(deadlineContext(t), reqCreate)
	assertStateCode(t, err, CodeStateRevisionOverflow)

	// 3. Real delete of existing key at MaxUint64 must fail with CodeStateRevisionOverflow
	reqDelete := app.CommitRequest{
		ExpectedRevision:    math.MaxUint64,
		Accounts:            v2Max.Accounts,
		PlatformCredentials: v2Max.PlatformCredentials,
		KeyMutation: &app.KeyMutation{
			Type:     app.KeyMutationDelete,
			DeleteID: &kID,
		},
	}
	_, err = repo.Commit(deadlineContext(t), reqDelete)
	assertStateCode(t, err, CodeStateRevisionOverflow)
}

func TestRepositoryFirstWriteFromAbsentIsV2WithManagementCredential(t *testing.T) {
	t.Parallel()

	t.Run("normal account and platform write from absent creates v2", func(t *testing.T) {
		repository, fs := newMemoryRepository(t)
		snapshot := validSnapshot(t)
		defer snapshot.Dispose()
		req := requestForSnapshot(snapshot, 0)
		req.AccountGenerationPreconditions = []app.AccountGenerationPrecondition{
			accountAbsent(snapshot.Accounts[0].Account.ID),
		}
		req.PlatformGenerationPreconditions = []app.PlatformGenerationPrecondition{
			platformAbsent(snapshot.PlatformCredentials[0].PlatformID),
		}
		res, err := repository.Commit(deadlineContext(t), req)
		if err != nil {
			t.Fatalf("first Commit() error = %v", err)
		}
		defer res.Snapshot.Dispose()
		if !res.Changed || res.Snapshot.SchemaVersion != 2 || res.Snapshot.Revision != 1 {
			t.Fatalf("first Commit result = schema %d rev %d changed %v", res.Snapshot.SchemaVersion, res.Snapshot.Revision, res.Changed)
		}
		if res.Snapshot.ManagementCredential == nil || res.Snapshot.ManagementCredential.Validate() != nil {
			t.Fatal("first write from absent did not generate valid ManagementCredential")
		}
		if !bytes.Contains(fs.content, []byte(`"schema_version": 2`)) ||
			!bytes.Contains(fs.content, []byte(`"management_credential"`)) {
			t.Fatal("persisted first write is not v2 with management_credential")
		}
	})

	t.Run("api key create from absent creates v2", func(t *testing.T) {
		repository, fs := newMemoryRepository(t)
		kID, _ := app.ParseGenericAPIKeyID("key-first-absent")
		kName, _ := accounts.ParseDisplayLabel("First Absent")
		kNow, _ := accounts.ParseTimestamp("2026-10-10T00:00:00Z")
		verifier, _ := app.NewGenericAPIKeyVerifierFromRaw(bytes.Repeat([]byte("a"), 32))
		key := app.GenericAPIKey{ID: kID, Name: kName, CreatedAt: kNow, Verifier: verifier}
		res, err := repository.Commit(deadlineContext(t), app.CommitRequest{
			ExpectedRevision: 0,
			KeyMutation: &app.KeyMutation{
				Type:       app.KeyMutationCreate,
				CreatedKey: &key,
			},
		})
		if err != nil {
			t.Fatalf("key create from absent error = %v", err)
		}
		defer res.Snapshot.Dispose()
		if !res.Changed || res.Snapshot.SchemaVersion != 2 || res.Snapshot.Revision != 1 ||
			res.Snapshot.ManagementCredential == nil || len(res.Snapshot.GenericAPIKeys) != 1 {
			t.Fatalf("unexpected absent key create result: schema=%d rev=%d keys=%d", res.Snapshot.SchemaVersion, res.Snapshot.Revision, len(res.Snapshot.GenericAPIKeys))
		}
		if !bytes.Contains(fs.content, []byte(`"schema_version": 2`)) {
			t.Fatal("persisted key create is not v2")
		}
	})
}

func TestRepositoryNormalCommitMigratesLegacyV1ToV2(t *testing.T) {
	t.Parallel()
	repository, fs, v1Snap := repositoryWithLegacyV1(t)
	defer v1Snap.Dispose()

	req := requestForSnapshot(v1Snap, v1Snap.Revision)
	req.Accounts[0].Account.DisplayLabel, _ = accounts.ParseDisplayLabel("Migrated Label")
	req.Accounts[0].Account.UpdatedAt, _ = accounts.ParseTimestamp("2026-07-13T12:00:01Z")
	req.AccountGenerationPreconditions = []app.AccountGenerationPrecondition{
		accountPresent(req.Accounts[0].Account.ID, 1),
	}

	res, err := repository.Commit(deadlineContext(t), req)
	if err != nil {
		t.Fatalf("Commit on v1 failed: %v", err)
	}
	defer res.Snapshot.Dispose()
	if !res.Changed || res.Snapshot.SchemaVersion != 2 || res.Snapshot.Revision != v1Snap.Revision+1 {
		t.Fatalf("unexpected migrated result: schema=%d rev=%d changed=%v", res.Snapshot.SchemaVersion, res.Snapshot.Revision, res.Changed)
	}
	if res.Snapshot.ManagementCredential == nil || res.Snapshot.ManagementCredential.Validate() != nil {
		t.Fatal("v1 -> v2 Commit did not generate valid ManagementCredential")
	}
	if len(res.Snapshot.Accounts) != 1 || res.Snapshot.Accounts[0].Account.DisplayLabel.String() != "Migrated Label" ||
		len(res.Snapshot.PlatformCredentials) != 1 || res.Snapshot.PlatformCredentials[0].PlatformID.String() != "platform-a" {
		t.Fatal("v1 -> v2 Commit did not preserve accounts and platforms")
	}
	if !bytes.Contains(fs.content, []byte(`"schema_version": 2`)) {
		t.Fatal("persisted migrated document is not v2")
	}
}

func TestRepositoryMigrateToV2(t *testing.T) {
	t.Parallel()

	t.Run("absent state is read-only no-op without lock", func(t *testing.T) {
		repository, fs := newMemoryRepository(t)
		res, err := repository.MigrateToV2(deadlineContext(t))
		if err != nil {
			t.Fatalf("MigrateToV2(absent) error = %v", err)
		}
		if res.Changed || res.Snapshot.Revision != 0 || res.Snapshot.SchemaVersion != 0 {
			t.Fatalf("unexpected absent migration result: %#v", res)
		}
		if fs.exclusiveCalls != 0 || fs.replaceCalls != 0 || fs.exists {
			t.Fatalf("absent MigrateToV2 acquired lock or wrote file: exclusive=%d replace=%d exists=%v", fs.exclusiveCalls, fs.replaceCalls, fs.exists)
		}
	})

	t.Run("already v2 state is read-only no-op without lock", func(t *testing.T) {
		v2Snap := validSnapshot(t)
		defer v2Snap.Dispose()
		repository, fs := repositoryWithSnapshot(t, v2Snap)
		before := bytes.Clone(fs.content)

		res, err := repository.MigrateToV2(deadlineContext(t))
		if err != nil {
			t.Fatalf("MigrateToV2(v2) error = %v", err)
		}
		defer res.Snapshot.Dispose()
		if res.Changed || res.Snapshot.SchemaVersion != 2 || res.Snapshot.Revision != v2Snap.Revision {
			t.Fatalf("unexpected v2 migration result: changed=%v schema=%d rev=%d", res.Changed, res.Snapshot.SchemaVersion, res.Snapshot.Revision)
		}
		if fs.exclusiveCalls != 0 || fs.replaceCalls != 0 || !bytes.Equal(fs.content, before) {
			t.Fatal("v2 MigrateToV2 acquired lock or mutated file")
		}
	})

	t.Run("valid v1 migrates atomically preserving data and is idempotent", func(t *testing.T) {
		repository, fs, v1Snap := repositoryWithLegacyV1(t)
		defer v1Snap.Dispose()

		res, err := repository.MigrateToV2(deadlineContext(t))
		if err != nil {
			t.Fatalf("MigrateToV2(v1) error = %v", err)
		}
		defer res.Snapshot.Dispose()
		if !res.Changed || res.Snapshot.SchemaVersion != 2 || res.Snapshot.Revision != v1Snap.Revision+1 {
			t.Fatalf("unexpected v1 migration result: changed=%v schema=%d rev=%d", res.Changed, res.Snapshot.SchemaVersion, res.Snapshot.Revision)
		}
		if res.Snapshot.ManagementCredential == nil || res.Snapshot.ManagementCredential.Validate() != nil {
			t.Fatal("MigrateToV2 did not generate valid ManagementCredential")
		}
		if len(res.Snapshot.Accounts) != 1 || res.Snapshot.Accounts[0].Account != v1Snap.Accounts[0].Account ||
			len(res.Snapshot.PlatformCredentials) != 1 ||
			res.Snapshot.PlatformCredentials[0].PlatformID != v1Snap.PlatformCredentials[0].PlatformID ||
			res.Snapshot.PlatformCredentials[0].Generation != v1Snap.PlatformCredentials[0].Generation {
			t.Fatal("MigrateToV2 did not preserve accounts, platforms, or generations")
		}
		var mgmtBytes []byte
		if err := res.Snapshot.ManagementCredential.UseBytes(func(b []byte) error {
			mgmtBytes = bytes.Clone(b)
			return nil
		}); err != nil || len(mgmtBytes) != 32 {
			t.Fatalf("unexpected management credential length=%d err=%v", len(mgmtBytes), err)
		}

		// Second call must be a read-only no-op preserving the exact management key.
		prevExclusive := fs.exclusiveCalls
		prevReplace := fs.replaceCalls
		res2, err := repository.MigrateToV2(deadlineContext(t))
		if err != nil {
			t.Fatalf("second MigrateToV2 error = %v", err)
		}
		defer res2.Snapshot.Dispose()
		if res2.Changed || res2.Snapshot.Revision != res.Snapshot.Revision ||
			fs.exclusiveCalls != prevExclusive || fs.replaceCalls != prevReplace {
			t.Fatal("second MigrateToV2 was not an idempotent read-only no-op")
		}
		if err := res2.Snapshot.ManagementCredential.UseBytes(func(b []byte) error {
			if !bytes.Equal(b, mgmtBytes) {
				t.Fatal("second MigrateToV2 observed different management credential")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("deadline, cancellation, and revision overflow guards", func(t *testing.T) {
		repository, _, v1Snap := repositoryWithLegacyV1(t)
		defer v1Snap.Dispose()

		_, err := repository.MigrateToV2(context.Background())
		assertStateCode(t, err, CodeStateLockDeadlineRequired)

		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = repository.MigrateToV2(withDeadline(t, canceledCtx))
		assertStateCode(t, err, CodeStateLockCanceled)

		maxRepo, _ := repositoryWithRaw(t, legacyV1WithRevision(math.MaxUint64))
		_, err = maxRepo.MigrateToV2(deadlineContext(t))
		assertStateCode(t, err, CodeStateRevisionOverflow)
	})

	t.Run("concurrent MigrateToV2 and Commit on real filesystem serialize cleanly", func(t *testing.T) {
		rootDir := repositoryTestRoot(t)
		if err := os.MkdirAll(rootDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(rootDir, "state.json"), []byte(legacyV1FullGolden), 0o600); err != nil {
			t.Fatal(err)
		}
		entry := newScopedEntry(t, rootDir)
		resolver := &testResolver{codec: &testCredentialCodec{behavior: &testCodecBehavior{}}}
		repoA, err := NewRepository(entry, resolver)
		if err != nil {
			t.Fatal(err)
		}
		repoB, err := NewRepository(entry, resolver)
		if err != nil {
			t.Fatal(err)
		}

		v1Snap, err := repoB.Load(deadlineContext(t))
		if err != nil {
			t.Fatal(err)
		}
		defer v1Snap.Dispose()
		cliReq := requestForSnapshot(v1Snap, v1Snap.Revision)
		cliReq.Accounts[0].Account.DisplayLabel, _ = accounts.ParseDisplayLabel("CLI Concurrent Winner")
		cliReq.Accounts[0].Account.UpdatedAt, _ = accounts.ParseTimestamp("2026-07-13T12:00:05Z")
		cliReq.AccountGenerationPreconditions = []app.AccountGenerationPrecondition{
			accountPresent(cliReq.Accounts[0].Account.ID, 1),
		}

		start := make(chan struct{})
		var migRes app.CommitResult
		var migErr error
		var cliRes app.CommitResult
		var cliErr error
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			migRes, migErr = repoA.MigrateToV2(deadlineContext(t))
		}()
		go func() {
			defer wg.Done()
			<-start
			cliRes, cliErr = repoB.Commit(deadlineContext(t), cliReq)
		}()
		close(start)
		wg.Wait()
		defer migRes.Snapshot.Dispose()
		defer cliRes.Snapshot.Dispose()

		if migErr != nil {
			t.Fatalf("MigrateToV2 error = %v", migErr)
		}
		if migRes.Changed {
			// MigrateToV2 won the race; CLI commit must fail cleanly with stale revision.
			assertStateCode(t, cliErr, CodeStateStaleRevision)
		} else {
			// CLI commit won the race and already wrote v2; MigrateToV2 saw v2 and was a no-op.
			if cliErr != nil || !cliRes.Changed || cliRes.Snapshot.SchemaVersion != 2 {
				t.Fatalf("expected CLI commit to win with v2, got res=%#v err=%v", cliRes, cliErr)
			}
		}

		finalSnap, err := repoA.Load(deadlineContext(t))
		if err != nil {
			t.Fatalf("final Load error = %v", err)
		}
		defer finalSnap.Dispose()
		if finalSnap.SchemaVersion != 2 || finalSnap.Revision != v1Snap.Revision+1 ||
			finalSnap.ManagementCredential == nil || finalSnap.ManagementCredential.Validate() != nil {
			t.Fatalf("final state invalid after race: schema=%d rev=%d", finalSnap.SchemaVersion, finalSnap.Revision)
		}
	})
}
