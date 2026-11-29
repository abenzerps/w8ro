package state

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/localfs"
)

type nthEncodeFailureCodec struct {
	delegate app.CredentialCodec
	calls    int
	failAt   int
}

func (codec *nthEncodeFailureCodec) Encode(
	account accounts.Account,
	credential app.ProviderCredential,
) (*app.EncodedCredential, error) {
	codec.calls++
	if codec.failAt != 0 && codec.calls == codec.failAt {
		return nil, errors.New("credential_encode_failed")
	}
	return codec.delegate.Encode(account, credential)
}

func (codec *nthEncodeFailureCodec) Decode(
	account accounts.Account,
	credential *app.EncodedCredential,
) (app.ProviderCredential, error) {
	return codec.delegate.Decode(account, credential)
}

func (codec *nthEncodeFailureCodec) Validate(account accounts.Account, credential app.ProviderCredential) error {
	return codec.delegate.Validate(account, credential)
}

type panicDisposeCredential struct{ disposeCalls int }

func (*panicDisposeCredential) String() string         { return "[REDACTED]" }
func (*panicDisposeCredential) GoString() string       { return "[REDACTED]" }
func (*panicDisposeCredential) Format(fmt.State, rune) {}
func (*panicDisposeCredential) MarshalJSON() ([]byte, error) {
	return nil, errors.New("not_serializable")
}
func (credential *panicDisposeCredential) Dispose() {
	credential.disposeCalls++
	panic("dispose panic")
}

type panicDisposeCodec struct {
	delegate app.CredentialCodec
	decoded  []*panicDisposeCredential
}

func (codec *panicDisposeCodec) Encode(
	account accounts.Account,
	credential app.ProviderCredential,
) (*app.EncodedCredential, error) {
	return codec.delegate.Encode(account, credential)
}

func (codec *panicDisposeCodec) Decode(
	accounts.Account,
	*app.EncodedCredential,
) (app.ProviderCredential, error) {
	credential := &panicDisposeCredential{}
	codec.decoded = append(codec.decoded, credential)
	return credential, nil
}

func (codec *panicDisposeCodec) Validate(_ accounts.Account, credential app.ProviderCredential) error {
	if _, ok := credential.(*panicDisposeCredential); !ok {
		return codec.delegate.Validate(accounts.Account{}, credential)
	}
	return nil
}

func TestRepositoryContractAndConstructor(t *testing.T) {
	t.Parallel()
	var nilScoped *localfs.ScopedEntry
	if _, err := NewRepository(nil, &testResolver{}); stateCode(err) != CodeStateInvalidValue {
		t.Fatal("nil filesystem accepted")
	}
	if _, err := NewRepository(nilScoped, &testResolver{}); stateCode(err) != CodeStateInvalidValue {
		t.Fatal("typed-nil scoped filesystem accepted")
	}
	if _, err := NewRepository(&memoryFilesystem{}, nil); stateCode(err) != CodeStateCodecUnavailable ||
		err.Error() != string(CodeStateCodecUnavailable) {
		t.Fatal("nil resolver did not preserve codec classification")
	}
	fs := &memoryFilesystem{}
	repository, err := NewRepository(fs, &testResolver{codec: &testCredentialCodec{behavior: &testCodecBehavior{}}})
	if err != nil || repository == nil || fs.readCalls != 0 || fs.exclusiveCalls != 0 {
		t.Fatalf("constructor result = %v, %v", repository, err)
	}
	if repository, err := NewRepository(&memoryFilesystem{}, &testResolver{panic: true}); err != nil || repository == nil {
		t.Fatal("constructor eagerly resolved the provider codec")
	}

	var nilRepository *Repository
	if _, err := nilRepository.Load(context.Background()); stateCode(err) != CodeStateInvalidValue {
		t.Fatal("nil repository Load did not fail closed")
	}
	if _, err := repository.Load(nil); stateCode(err) != CodeStateInvalidValue {
		t.Fatal("nil context Load did not fail closed")
	}
	if _, err := nilRepository.Commit(deadlineContext(t), app.CommitRequest{}); stateCode(err) != CodeStateInvalidValue {
		t.Fatal("nil repository Commit did not fail closed")
	}
	if _, err := repository.Commit(nil, app.CommitRequest{}); stateCode(err) != CodeStateInvalidValue {
		t.Fatal("nil context Commit did not fail closed")
	}
}

func TestRepositoryLoadTransfersDecodedCredentialOwnership(t *testing.T) {
	repository, _, behavior, _ := newOwnershipRepository(t)
	snapshot, err := repository.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	decoded := behavior.recordedDecoded()
	if len(decoded) != 1 || snapshot.Accounts[0].Credential != decoded[0] {
		t.Fatal("Load did not return the decoded credential")
	}
	assertTestCredentialOwnership(t, decoded[0], false)
	encoded, err := repository.codec.Encode(snapshot)
	if err != nil {
		t.Fatal("returned Load credential was not usable")
	}
	clear(encoded)
	disposeSnapshotCredentials(&snapshot)
	assertTestCredentialOwnership(t, decoded[0], true)
}

func TestRepositoryCommitFailureDisposesCurrentAndRetainsRequest(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*testing.T, *app.CommitRequest, *testCodecBehavior)
	}{
		{name: "stale revision", mutate: func(_ *testing.T, request *app.CommitRequest, _ *testCodecBehavior) {
			request.ExpectedRevision--
		}},
		{name: "precondition", mutate: func(_ *testing.T, request *app.CommitRequest, _ *testCodecBehavior) {
			request.AccountGenerationPreconditions = []app.AccountGenerationPrecondition{
				accountAbsent(request.Accounts[0].Account.ID),
			}
		}},
		{name: "comparison", mutate: func(_ *testing.T, _ *app.CommitRequest, behavior *testCodecBehavior) {
			behavior.encodeError = errors.New("comparison failed")
		}},
		{name: "transition", mutate: func(t *testing.T, request *app.CommitRequest, _ *testCodecBehavior) {
			request.Accounts[0].Account.DisplayLabel, _ = accounts.ParseDisplayLabel("Changed without timestamp")
			request.AccountGenerationPreconditions = []app.AccountGenerationPrecondition{
				accountPresent(request.Accounts[0].Account.ID, 1),
			}
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			repository, _, behavior, snapshot := newOwnershipRepository(t)
			request := requestForSnapshot(snapshot, snapshot.Revision)
			requestCredential := request.Accounts[0].Credential.(*testCredential)
			test.mutate(t, &request, behavior)
			if _, err := repository.Commit(deadlineContext(t), request); err == nil {
				t.Fatal("failing commit succeeded")
			}
			decoded := behavior.recordedDecoded()
			if len(decoded) != 1 {
				t.Fatalf("decoded credentials = %d, want 1", len(decoded))
			}
			assertTestCredentialOwnership(t, decoded[0], true)
			assertTestCredentialOwnership(t, requestCredential, false)
		})
	}
}

func TestRepositoryCommitEncodeVerificationAndReplaceFailureOwnership(t *testing.T) {
	t.Run("encode", func(t *testing.T) {
		behavior := &testCodecBehavior{}
		baseCodec := &testCredentialCodec{behavior: behavior}
		failingCodec := &nthEncodeFailureCodec{delegate: baseCodec}
		repository, fs, snapshot := newOwnershipRepositoryWithCodec(t, failingCodec, behavior)
		failingCodec.calls = 0
		failingCodec.failAt = 3
		request := changedCredentialRequest(t, snapshot)
		requestCredential := request.Accounts[0].Credential.(*testCredential)
		if _, err := repository.Commit(deadlineContext(t), request); err == nil || fs.replaceCalls != 0 {
			t.Fatal("candidate encode failure did not stop before replace")
		}
		assertSingleDisposedDecoded(t, behavior)
		assertTestCredentialOwnership(t, requestCredential, false)
	})

	t.Run("verification", func(t *testing.T) {
		repository, fs, behavior, snapshot := newOwnershipRepository(t)
		behavior.decodeFailureAt = 2
		request := changedCredentialRequest(t, snapshot)
		requestCredential := request.Accounts[0].Credential.(*testCredential)
		if _, err := repository.Commit(deadlineContext(t), request); err == nil || fs.replaceCalls != 0 {
			t.Fatal("verification failure did not stop before replace")
		}
		assertSingleDisposedDecoded(t, behavior)
		assertTestCredentialOwnership(t, requestCredential, false)
	})

	t.Run("replace", func(t *testing.T) {
		repository, fs, behavior, snapshot := newOwnershipRepository(t)
		fs.replaceErr = errors.New("replace failed")
		request := changedCredentialRequest(t, snapshot)
		requestCredential := request.Accounts[0].Credential.(*testCredential)
		if _, err := repository.Commit(deadlineContext(t), request); err == nil {
			t.Fatal("replace failure succeeded")
		}
		decoded := behavior.recordedDecoded()
		if len(decoded) != 2 {
			t.Fatalf("decoded credentials = %d, want 2", len(decoded))
		}
		assertTestCredentialOwnership(t, decoded[0], true)
		assertTestCredentialOwnership(t, decoded[1], true)
		assertTestCredentialOwnership(t, requestCredential, false)
	})
}

func TestRepositoryCommitSuccessAndOuterFailureOwnership(t *testing.T) {
	t.Run("no-op transfers current", func(t *testing.T) {
		repository, _, behavior, snapshot := newOwnershipRepository(t)
		request := requestForSnapshot(snapshot, snapshot.Revision)
		requestCredential := request.Accounts[0].Credential.(*testCredential)
		result, err := repository.Commit(deadlineContext(t), request)
		if err != nil || result.Changed {
			t.Fatalf("no-op Commit = %#v, %v", result, err)
		}
		decoded := behavior.recordedDecoded()
		if len(decoded) != 1 || result.Snapshot.Accounts[0].Credential != decoded[0] {
			t.Fatal("no-op result did not retain current credential")
		}
		assertTestCredentialOwnership(t, decoded[0], false)
		assertTestCredentialOwnership(t, requestCredential, false)
		disposeSnapshotCredentials(&result.Snapshot)
	})

	t.Run("changed disposes current and transfers verified", func(t *testing.T) {
		repository, _, behavior, snapshot := newOwnershipRepository(t)
		request := changedCredentialRequest(t, snapshot)
		requestCredential := request.Accounts[0].Credential.(*testCredential)
		result, err := repository.Commit(deadlineContext(t), request)
		if err != nil || !result.Changed {
			t.Fatalf("changed Commit = %#v, %v", result, err)
		}
		decoded := behavior.recordedDecoded()
		if len(decoded) != 2 || result.Snapshot.Accounts[0].Credential != decoded[1] {
			t.Fatal("changed result did not retain verified credential")
		}
		assertTestCredentialOwnership(t, decoded[0], true)
		assertTestCredentialOwnership(t, decoded[1], false)
		assertTestCredentialOwnership(t, requestCredential, false)
		disposeSnapshotCredentials(&result.Snapshot)
	})

	t.Run("outer failure disposes unreturned result", func(t *testing.T) {
		repository, fs, behavior, snapshot := newOwnershipRepository(t)
		fs.afterCallbackErr = errors.New("release failed")
		request := changedCredentialRequest(t, snapshot)
		requestCredential := request.Accounts[0].Credential.(*testCredential)
		result, err := repository.Commit(deadlineContext(t), request)
		if err == nil || result.Changed || len(result.Snapshot.Accounts) != 0 {
			t.Fatal("outer failure returned a successful result")
		}
		decoded := behavior.recordedDecoded()
		if len(decoded) != 2 {
			t.Fatalf("decoded credentials = %d, want 2", len(decoded))
		}
		assertTestCredentialOwnership(t, decoded[0], true)
		assertTestCredentialOwnership(t, decoded[1], true)
		assertTestCredentialOwnership(t, requestCredential, false)
	})
}

func TestRepositoryDisposePanicPropagates(t *testing.T) {
	behavior := &testCodecBehavior{}
	baseCodec := &testCredentialCodec{behavior: behavior}
	panicCodec := &panicDisposeCodec{delegate: baseCodec}
	repository, _, snapshot := newOwnershipRepositoryWithCodec(t, panicCodec, behavior)
	request := requestForSnapshot(snapshot, snapshot.Revision-1)
	panicked := false
	func() {
		defer func() {
			if recover() != nil {
				panicked = true
			}
		}()
		_, _ = repository.Commit(deadlineContext(t), request)
	}()
	if !panicked {
		t.Fatal("dispose panic did not propagate")
	}
	if len(panicCodec.decoded) != 1 || panicCodec.decoded[0].disposeCalls != 1 {
		t.Fatal("panic disposal was not attempted exactly once")
	}
}

func newOwnershipRepository(t *testing.T) (*Repository, *memoryFilesystem, *testCodecBehavior, app.StateSnapshot) {
	t.Helper()
	behavior := &testCodecBehavior{}
	codec := &testCredentialCodec{behavior: behavior}
	repository, fs, snapshot := newOwnershipRepositoryWithCodec(t, codec, behavior)
	return repository, fs, behavior, snapshot
}

func newOwnershipRepositoryWithCodec(
	t *testing.T,
	credentialCodec app.CredentialCodec,
	_ *testCodecBehavior,
) (*Repository, *memoryFilesystem, app.StateSnapshot) {
	t.Helper()
	fs := &memoryFilesystem{}
	repository, err := NewRepository(fs, &testResolver{codec: credentialCodec})
	if err != nil {
		t.Fatal(err)
	}
	snapshot := validSnapshot(t)
	fs.content = encodeSnapshot(t, repository.codec, snapshot)
	fs.exists = true
	t.Cleanup(func() { disposeSnapshotCredentials(&snapshot) })
	return repository, fs, snapshot
}

func changedCredentialRequest(t *testing.T, snapshot app.StateSnapshot) app.CommitRequest {
	t.Helper()
	request := requestForSnapshot(snapshot, snapshot.Revision)
	generation, _ := accounts.NewGeneration(2)
	updatedAt, _ := accounts.ParseTimestamp("2026-07-13T12:01:00Z")
	request.Accounts[0].Account.CredentialGeneration = generation
	request.Accounts[0].Account.UpdatedAt = updatedAt
	request.Accounts[0].Credential = &testCredential{token: "replacement-fixture"}
	request.AccountGenerationPreconditions = []app.AccountGenerationPrecondition{
		accountPresent(request.Accounts[0].Account.ID, 1),
	}
	return request
}

func assertSingleDisposedDecoded(t *testing.T, behavior *testCodecBehavior) {
	t.Helper()
	decoded := behavior.recordedDecoded()
	if len(decoded) != 1 {
		t.Fatalf("decoded credentials = %d, want 1", len(decoded))
	}
	assertTestCredentialOwnership(t, decoded[0], true)
}

func assertTestCredentialOwnership(t *testing.T, credential *testCredential, disposed bool) {
	t.Helper()
	if credential == nil || credential.disposed.Load() != disposed {
		t.Fatalf("credential disposed = %v, want %v", credential != nil && credential.disposed.Load(), disposed)
	}
	if disposed && credential.token != "" {
		t.Fatal("disposed credential retained its token")
	}
	if !disposed && credential.token == "" {
		t.Fatal("retained credential was not usable")
	}
}

func TestCommitRequestCollectionBoundsBeforeTraversal(t *testing.T) {
	t.Parallel()
	for _, request := range boundaryCommitRequests(t) {
		if err := validateCommitRequest(request); err != nil {
			t.Fatalf("boundary request rejected: %v", err)
		}
	}

	tests := []struct {
		name   string
		mutate func(*app.CommitRequest)
	}{
		{name: "accounts", mutate: func(request *app.CommitRequest) {
			request.Accounts = make([]app.StateAccount, maxAccounts+1)
		}},
		{name: "platform credentials", mutate: func(request *app.CommitRequest) {
			request.PlatformCredentials = make([]app.PlatformCredential, maxPlatformCredentials+1)
		}},
		{name: "account preconditions", mutate: func(request *app.CommitRequest) {
			request.AccountGenerationPreconditions = make([]app.AccountGenerationPrecondition, maxAccounts+1)
		}},
		{name: "platform preconditions", mutate: func(request *app.CommitRequest) {
			request.PlatformGenerationPreconditions = make([]app.PlatformGenerationPrecondition, maxPlatformCredentials+1)
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fs := &memoryFilesystem{}
			repository, err := NewRepository(fs, &testResolver{
				codec: &testCredentialCodec{behavior: &testCodecBehavior{validatePanic: true}},
			})
			if err != nil {
				t.Fatal(err)
			}
			request := app.CommitRequest{}
			test.mutate(&request)
			_, err = repository.Commit(deadlineContext(t), request)
			if stateCode(err) != CodeStateTooLarge || err.Error() != string(CodeStateTooLarge) {
				t.Fatalf("oversize request code = %v", err)
			}
			if fs.exclusiveCalls != 0 || fs.readCalls != 0 || fs.replaceCalls != 0 {
				t.Fatal("oversize request reached filesystem")
			}
		})
	}
}

func boundaryCommitRequests(t *testing.T) []app.CommitRequest {
	t.Helper()
	credential := &testCredential{token: "bounded-fixture"}
	timestamp, _ := accounts.ParseTimestamp("2026-07-13T12:00:00Z")
	generation, _ := accounts.NewGeneration(1)
	kind, _ := accounts.ParseAccountKind("kind-a")
	scope, _ := accounts.ParseScopeKey("scope:a")
	label, _ := accounts.ParseDisplayLabel("Bounded Account")

	accountRequest := app.CommitRequest{Accounts: make([]app.StateAccount, 0, maxAccounts)}
	for index := 0; index < maxAccounts; index++ {
		accountID, _ := accounts.ParseAccountID(fmt.Sprintf("account-%03d", index))
		providerID, _ := accounts.ParseProviderID("provider-a")
		accountRequest.Accounts = append(accountRequest.Accounts, app.StateAccount{
			Account: accounts.Account{
				ID: accountID, ProviderID: providerID, Kind: kind, ScopeKey: scope, DisplayLabel: label,
				AuthenticationState: accounts.AuthenticationReady, SetupState: accounts.SetupReady,
				CredentialGeneration: generation, CreatedAt: timestamp, UpdatedAt: timestamp,
			},
			Credential: credential,
		})
	}

	key, err := app.NewPlatformGatewayKey([]byte("0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	platformRequest := app.CommitRequest{PlatformCredentials: make([]app.PlatformCredential, 0, maxPlatformCredentials)}
	for index := 0; index < maxPlatformCredentials; index++ {
		platformID, _ := app.ParsePlatformID(fmt.Sprintf("platform-%03d", index))
		platformRequest.PlatformCredentials = append(platformRequest.PlatformCredentials, app.PlatformCredential{
			PlatformID: platformID,
			Generation: generation,
			GatewayKey: key,
		})
	}

	accountPreconditions := app.CommitRequest{
		AccountGenerationPreconditions: make([]app.AccountGenerationPrecondition, 0, maxAccounts),
	}
	for index := 0; index < maxAccounts; index++ {
		accountID, _ := accounts.ParseAccountID(fmt.Sprintf("precondition-account-%03d", index))
		accountPreconditions.AccountGenerationPreconditions = append(
			accountPreconditions.AccountGenerationPreconditions,
			accountAbsent(accountID),
		)
	}

	platformPreconditions := app.CommitRequest{
		PlatformGenerationPreconditions: make([]app.PlatformGenerationPrecondition, 0, maxPlatformCredentials),
	}
	for index := 0; index < maxPlatformCredentials; index++ {
		platformID, _ := app.ParsePlatformID(fmt.Sprintf("precondition-platform-%03d", index))
		platformPreconditions.PlatformGenerationPreconditions = append(
			platformPreconditions.PlatformGenerationPreconditions,
			platformAbsent(platformID),
		)
	}

	return []app.CommitRequest{
		accountRequest,
		platformRequest,
		accountPreconditions,
		platformPreconditions,
	}
}

func (*panicDisposeCredential) Usable() bool { return true }
