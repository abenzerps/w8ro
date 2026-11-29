package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/core/accounts"
)

type credentialLifecycleTestCredential struct {
	mu       sync.Mutex
	value    []byte
	disposed int
}

func (*credentialLifecycleTestCredential) String() string         { return "[REDACTED]" }
func (*credentialLifecycleTestCredential) GoString() string       { return "[REDACTED]" }
func (*credentialLifecycleTestCredential) Format(fmt.State, rune) {}
func (*credentialLifecycleTestCredential) MarshalJSON() ([]byte, error) {
	return nil, errors.New("not_serializable")
}
func (credential *credentialLifecycleTestCredential) Dispose() {
	if credential == nil {
		return
	}
	credential.mu.Lock()
	clear(credential.value)
	credential.value = nil
	credential.disposed++
	credential.mu.Unlock()
}
func (credential *credentialLifecycleTestCredential) snapshot() ([]byte, int) {
	credential.mu.Lock()
	defer credential.mu.Unlock()
	return bytes.Clone(credential.value), credential.disposed
}

type credentialLifecycleTestCodec struct{}

func (*credentialLifecycleTestCodec) Encode(accounts.Account, ProviderCredential) (*EncodedCredential, error) {
	return nil, errors.New("not used")
}
func (*credentialLifecycleTestCodec) Decode(accounts.Account, *EncodedCredential) (ProviderCredential, error) {
	return nil, errors.New("not used")
}
func (*credentialLifecycleTestCodec) Validate(account accounts.Account, value ProviderCredential) error {
	credential, ok := value.(*credentialLifecycleTestCredential)
	if !ok || credential == nil || account.Validate() != nil {
		return errors.New("invalid")
	}
	content, disposed := credential.snapshot()
	defer clear(content)
	if disposed != 0 || len(content) == 0 {
		return errors.New("invalid")
	}
	return nil
}

type credentialLifecycleStoredAccount struct {
	account    accounts.Account
	credential []byte
}

type credentialLifecycleRepository struct {
	mu          sync.Mutex
	revision    uint64
	accounts    map[string]credentialLifecycleStoredAccount
	loadCalls   int
	commitCalls int
	lastCommit  CommitRequest
	commitErr   error
	noChange    bool
}

func (repository *credentialLifecycleRepository) Load(context.Context) (StateSnapshot, error) {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	repository.loadCalls++
	return repository.snapshotLocked(), nil
}

func (repository *credentialLifecycleRepository) Commit(
	_ context.Context,
	request CommitRequest,
) (CommitResult, error) {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	repository.commitCalls++
	repository.lastCommit = request
	if repository.commitErr != nil {
		return CommitResult{}, repository.commitErr
	}
	if repository.noChange {
		return CommitResult{Snapshot: repository.snapshotLocked(), Changed: false}, nil
	}
	if request.ExpectedRevision != repository.revision || len(request.AccountGenerationPreconditions) != 1 {
		return CommitResult{}, errors.New("cas_conflict")
	}
	precondition := request.AccountGenerationPreconditions[0]
	stored, present := repository.accounts[precondition.AccountID.String()]
	if !present || !precondition.ExpectedPresence || precondition.ExpectedGeneration == nil ||
		stored.account.CredentialGeneration != *precondition.ExpectedGeneration {
		return CommitResult{}, errors.New("cas_conflict")
	}
	next := make(map[string]credentialLifecycleStoredAccount, len(request.Accounts))
	for _, stateAccount := range request.Accounts {
		credential, ok := stateAccount.Credential.(*credentialLifecycleTestCredential)
		if !ok {
			return CommitResult{}, errors.New("credential_invalid")
		}
		value, disposed := credential.snapshot()
		if disposed != 0 || len(value) == 0 {
			clear(value)
			return CommitResult{}, errors.New("credential_invalid")
		}
		next[stateAccount.Account.ID.String()] = credentialLifecycleStoredAccount{
			account: stateAccount.Account, credential: value,
		}
	}
	for _, old := range repository.accounts {
		clear(old.credential)
	}
	repository.accounts = next
	repository.revision++
	return CommitResult{Snapshot: repository.snapshotLocked(), Changed: true}, nil
}

func (repository *credentialLifecycleRepository) snapshotLocked() StateSnapshot {
	keys := make([]string, 0, len(repository.accounts))
	for key := range repository.accounts {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	version := uint64(0)
	if repository.revision > 0 {
		version = 1
	}
	snapshot := StateSnapshot{SchemaVersion: version, Revision: repository.revision}
	for _, key := range keys {
		stored := repository.accounts[key]
		snapshot.Accounts = append(snapshot.Accounts, StateAccount{
			Account: stored.account,
			Credential: &credentialLifecycleTestCredential{
				value: bytes.Clone(stored.credential),
			},
		})
	}
	return snapshot
}

func (repository *credentialLifecycleRepository) account(id accounts.AccountID) credentialLifecycleStoredAccount {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	stored := repository.accounts[id.String()]
	return credentialLifecycleStoredAccount{account: stored.account, credential: bytes.Clone(stored.credential)}
}

type credentialLifecycleRefresher struct {
	mu               sync.Mutex
	calls            int
	active           int
	maxActive        int
	token            []byte
	replacement      []byte
	lifetime         time.Duration
	err              error
	panicOnRefresh   bool
	started          chan struct{}
	startedOnce      sync.Once
	release          chan struct{}
	consumerCalls    int
	retainedBorrowed [][]byte
}

func (refresher *credentialLifecycleRefresher) Refresh(
	ctx context.Context,
	_ accounts.Account,
	_ ProviderCredential,
	consumer AccessTokenConsumer,
) (*CredentialRefreshResult, error) {
	refresher.mu.Lock()
	refresher.calls++
	refresher.active++
	if refresher.active > refresher.maxActive {
		refresher.maxActive = refresher.active
	}
	refresher.mu.Unlock()
	defer func() {
		refresher.mu.Lock()
		refresher.active--
		refresher.mu.Unlock()
	}()
	refresher.startedOnce.Do(func() {
		if refresher.started != nil {
			close(refresher.started)
		}
	})
	if refresher.release != nil {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-refresher.release:
		}
	}
	refresher.mu.Lock()
	shouldPanic := refresher.panicOnRefresh
	refresher.mu.Unlock()
	if shouldPanic {
		panic("SENTINEL_REFRESH_PANIC")
	}
	if refresher.err != nil {
		return nil, refresher.err
	}
	token := bytes.Clone(refresher.token)
	defer clear(token)
	if err := consumer(token); err != nil {
		return nil, err
	}
	refresher.mu.Lock()
	refresher.consumerCalls++
	refresher.retainedBorrowed = append(refresher.retainedBorrowed, token)
	refresher.mu.Unlock()
	if refresher.replacement != nil {
		credential := &credentialLifecycleTestCredential{value: bytes.Clone(refresher.replacement)}
		if refresher.lifetime > 0 {
			return NewReplacementCredentialRefreshWithLifetime(credential, refresher.lifetime)
		}
		return NewReplacementCredentialRefresh(credential)
	}
	if refresher.lifetime > 0 {
		return NewUnchangedCredentialRefreshWithLifetime(refresher.lifetime)
	}
	return NewUnchangedCredentialRefresh(), nil
}

func (refresher *credentialLifecycleRefresher) counts() (int, int, int) {
	refresher.mu.Lock()
	defer refresher.mu.Unlock()
	return refresher.calls, refresher.maxActive, refresher.consumerCalls
}

type lockedClock struct {
	mu  sync.Mutex
	now time.Time
}

func (clock *lockedClock) Now() time.Time {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	return clock.now
}
func (clock *lockedClock) Set(value time.Time) {
	clock.mu.Lock()
	clock.now = value
	clock.mu.Unlock()
}

func TestCredentialLifecycleCacheExactExpiryAndInvalidation(t *testing.T) {
	account := credentialLifecycleAccount(t, "account-cache")
	repository := credentialLifecycleRepositoryFixture(account)
	refresher := &credentialLifecycleRefresher{
		token: []byte("SENTINEL_ACCESS_TOKEN"), lifetime: 2 * time.Minute,
	}
	clock := &lockedClock{now: time.Date(2026, 7, 16, 12, 0, 0, 0, time.UTC)}
	lifecycle := credentialLifecycleFixture(t, repository, refresher, clock.Now)
	defer lifecycle.Dispose()
	var retained []byte
	consume := func(token []byte) error {
		retained = token
		if string(token) != "SENTINEL_ACCESS_TOKEN" {
			t.Fatal("access token mismatch")
		}
		return nil
	}
	if err := lifecycle.UseAccessToken(context.Background(), account.ID, consume); err != nil {
		t.Fatal(err)
	}
	if !allZeroBytes(retained) {
		t.Fatal("first borrowed token retained")
	}
	if err := lifecycle.UseAccessToken(context.Background(), account.ID, consume); err != nil {
		t.Fatal(err)
	}
	if calls, _, _ := refresher.counts(); calls != 1 || repository.commitCalls != 0 {
		t.Fatal("cache hit refreshed or committed")
	}
	clock.Set(time.Date(2026, 7, 16, 12, 1, 0, 0, time.UTC))
	if err := lifecycle.UseAccessToken(context.Background(), account.ID, consume); err != nil {
		t.Fatal(err)
	}
	if calls, _, _ := refresher.counts(); calls != 2 {
		t.Fatal("exact expiry did not refresh")
	}

	repository.mu.Lock()
	stored := repository.accounts[account.ID.String()]
	stored.account.AuthenticationState = accounts.AuthenticationReauthRequired
	repository.accounts[account.ID.String()] = stored
	repository.mu.Unlock()
	consumerCalls := 0
	if err := lifecycle.UseAccessToken(context.Background(), account.ID, func([]byte) error {
		consumerCalls++
		return nil
	}); err == nil || consumerCalls != 0 {
		t.Fatal("non-ready account used cached token")
	}
	if cacheCount := credentialLifecycleCacheCount(lifecycle); cacheCount != 0 {
		t.Fatalf("non-ready account retained %d cache entries", cacheCount)
	}

	repository.mu.Lock()
	stored = repository.accounts[account.ID.String()]
	stored.account.AuthenticationState = accounts.AuthenticationReady
	stored.account.CredentialGeneration, _ = accounts.NewGeneration(
		stored.account.CredentialGeneration.Uint64() + 1,
	)
	repository.accounts[account.ID.String()] = stored
	repository.mu.Unlock()
	if err := lifecycle.UseAccessToken(context.Background(), account.ID, consume); err != nil {
		t.Fatal(err)
	}
	lifecycle.mu.Lock()
	for key := range lifecycle.cache {
		if key.accountID == account.ID.String() && key.generation != stored.account.CredentialGeneration.Uint64() {
			lifecycle.mu.Unlock()
			t.Fatal("generation drift retained stale cache entry")
		}
	}
	lifecycle.mu.Unlock()

	repository.mu.Lock()
	delete(repository.accounts, account.ID.String())
	repository.mu.Unlock()
	if err := lifecycle.UseAccessToken(context.Background(), account.ID, consume); err == nil {
		t.Fatal("deleted account used cached token")
	}
	if cacheCount := credentialLifecycleCacheCount(lifecycle); cacheCount != 0 {
		t.Fatalf("deleted account retained %d cache entries", cacheCount)
	}
}

func TestCredentialLifecycleRotationCASAndNoPublicationOnConflict(t *testing.T) {
	account := credentialLifecycleAccount(t, "account-rotation")
	repository := credentialLifecycleRepositoryFixture(account)
	refresher := &credentialLifecycleRefresher{
		token: []byte("SENTINEL_ACCESS_TOKEN"), replacement: []byte("SENTINEL_ROTATED_REFRESH"),
		lifetime: time.Minute,
	}
	clock := &lockedClock{now: time.Date(2026, 7, 16, 13, 0, 0, 0, time.UTC)}
	lifecycle := credentialLifecycleFixture(t, repository, refresher, clock.Now)
	consumerCalls := 0
	if err := lifecycle.UseAccessToken(context.Background(), account.ID, func([]byte) error {
		consumerCalls++
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	stored := repository.account(account.ID)
	defer clear(stored.credential)
	expectedAccount := account
	expectedAccount.CredentialGeneration, _ = accounts.NewGeneration(
		account.CredentialGeneration.Uint64() + 1,
	)
	expectedAccount.UpdatedAt, _ = accounts.ParseTimestamp("2026-07-16T13:00:00Z")
	if repository.commitCalls != 1 || consumerCalls != 1 ||
		stored.account != expectedAccount ||
		string(stored.credential) != "SENTINEL_ROTATED_REFRESH" {
		t.Fatal("rotation durable transition mismatch")
	}
	precondition := repository.lastCommit.AccountGenerationPreconditions
	if len(precondition) != 1 || precondition[0].ExpectedGeneration == nil ||
		precondition[0].ExpectedGeneration.Uint64() != account.CredentialGeneration.Uint64() {
		t.Fatal("rotation CAS precondition mismatch")
	}
	lifecycle.Dispose()

	conflictRepository := credentialLifecycleRepositoryFixture(account)
	conflictRepository.noChange = true
	conflictRefresher := &credentialLifecycleRefresher{
		token: []byte("SENTINEL_ACCESS_TOKEN"), replacement: []byte("SENTINEL_ROTATED_REFRESH"),
	}
	conflictLifecycle := credentialLifecycleFixture(t, conflictRepository, conflictRefresher, clock.Now)
	defer conflictLifecycle.Dispose()
	consumerCalls = 0
	if err := conflictLifecycle.UseAccessToken(context.Background(), account.ID, func([]byte) error {
		consumerCalls++
		return nil
	}); err == nil || consumerCalls != 0 || conflictRepository.commitCalls != 1 {
		t.Fatal("CAS no-change published token or retried")
	}
	if calls, _, _ := conflictRefresher.counts(); calls != 1 {
		t.Fatal("CAS conflict retried provider refresh")
	}
}

func TestCredentialLifecycleInvalidGrantAndTransientMutationMatrix(t *testing.T) {
	account := credentialLifecycleAccount(t, "account-failure")
	clock := &lockedClock{now: time.Date(2026, 7, 16, 14, 0, 0, 0, time.UTC)}
	for _, test := range []struct {
		name        string
		err         error
		expected    string
		commitCalls int
	}{
		{name: "invalid grant", err: mustLifecycleFailure(t, ProviderLifecycleReauthRequired), expected: "reauth_required", commitCalls: 1},
		{name: "client update", err: mustLifecycleFailure(t, ProviderLifecycleClientUpdateRequired), expected: "client_update_required"},
		{name: "transient", err: mustLifecycleFailure(t, ProviderLifecycleTransient), expected: "transient"},
		{name: "unknown", err: errors.New("SENTINEL_PRIVATE_CAUSE"), expected: "credential_lifecycle_failed"},
		{name: "canceled", err: context.Canceled, expected: context.Canceled.Error()},
		{name: "deadline", err: context.DeadlineExceeded, expected: context.DeadlineExceeded.Error()},
	} {
		t.Run(test.name, func(t *testing.T) {
			repository := credentialLifecycleRepositoryFixture(account)
			refresher := &credentialLifecycleRefresher{err: test.err}
			lifecycle := credentialLifecycleFixture(t, repository, refresher, clock.Now)
			defer lifecycle.Dispose()
			consumerCalls := 0
			err := lifecycle.UseAccessToken(context.Background(), account.ID, func([]byte) error {
				consumerCalls++
				return nil
			})
			if err == nil || err.Error() != test.expected || stringsContains(err.Error(), "SENTINEL") ||
				consumerCalls != 0 || repository.commitCalls != test.commitCalls {
				t.Fatalf("failure transition mismatch: err=%v commits=%d", err, repository.commitCalls)
			}
			stored := repository.account(account.ID)
			defer clear(stored.credential)
			if string(stored.credential) != "SENTINEL_CURRENT_REFRESH" ||
				stored.account.CredentialGeneration != account.CredentialGeneration {
				t.Fatal("failure mutated credential or generation")
			}
			if test.commitCalls == 1 && stored.account.AuthenticationState != accounts.AuthenticationReauthRequired {
				t.Fatal("invalid grant did not set reauth_required")
			}
			if test.commitCalls == 0 && stored.account != account {
				t.Fatal("non-definitive failure mutated account")
			}
		})
	}
}

func TestCredentialLifecycleCoalescingAccountIndependenceAndWaiterCancellation(t *testing.T) {
	account := credentialLifecycleAccount(t, "account-coalesce")
	repository := credentialLifecycleRepositoryFixture(account)
	refresher := &credentialLifecycleRefresher{
		token: []byte("SENTINEL_ACCESS_TOKEN"), started: make(chan struct{}), release: make(chan struct{}),
	}
	clock := &lockedClock{now: time.Date(2026, 7, 16, 15, 0, 0, 0, time.UTC)}
	lifecycle := credentialLifecycleFixture(t, repository, refresher, clock.Now)
	defer lifecycle.Dispose()
	const callers = 24
	errorsByCaller := make(chan error, callers)
	for index := 0; index < callers; index++ {
		go func() {
			errorsByCaller <- lifecycle.UseAccessToken(context.Background(), account.ID, func([]byte) error { return nil })
		}()
	}
	<-refresher.started
	waitForParticipants(t, lifecycle, callers)
	close(refresher.release)
	for index := 0; index < callers; index++ {
		if err := <-errorsByCaller; err != nil {
			t.Fatal(err)
		}
	}
	if calls, _, consumers := refresher.counts(); calls != 1 || consumers != 1 || repository.commitCalls != 0 {
		t.Fatalf("same-account coalescing mismatch: calls=%d consumers=%d", calls, consumers)
	}

	rotationRepository := credentialLifecycleRepositoryFixture(account)
	rotationRefresher := &credentialLifecycleRefresher{
		token: []byte("SENTINEL_ACCESS_TOKEN"), replacement: []byte("SENTINEL_ROTATED_REFRESH"),
		started: make(chan struct{}), release: make(chan struct{}),
	}
	rotationLifecycle := credentialLifecycleFixture(t, rotationRepository, rotationRefresher, clock.Now)
	defer rotationLifecycle.Dispose()
	rotationErrors := make(chan error, callers)
	for index := 0; index < callers; index++ {
		go func() {
			rotationErrors <- rotationLifecycle.UseAccessToken(context.Background(), account.ID, func([]byte) error { return nil })
		}()
	}
	<-rotationRefresher.started
	waitForParticipants(t, rotationLifecycle, callers)
	close(rotationRefresher.release)
	for index := 0; index < callers; index++ {
		if err := <-rotationErrors; err != nil {
			t.Fatal(err)
		}
	}
	if calls, _, consumers := rotationRefresher.counts(); calls != 1 || consumers != 1 || rotationRepository.commitCalls != 1 {
		t.Fatalf("rotated coalescing mismatch: calls=%d consumers=%d commits=%d", calls, consumers, rotationRepository.commitCalls)
	}

	failureRepository := credentialLifecycleRepositoryFixture(account)
	failureRefresher := &credentialLifecycleRefresher{
		err:     mustLifecycleFailure(t, ProviderLifecycleTransient),
		started: make(chan struct{}), release: make(chan struct{}),
	}
	failureLifecycle := credentialLifecycleFixture(t, failureRepository, failureRefresher, clock.Now)
	defer failureLifecycle.Dispose()
	failureErrors := make(chan error, callers)
	for index := 0; index < callers; index++ {
		go func() {
			failureErrors <- failureLifecycle.UseAccessToken(context.Background(), account.ID, func([]byte) error { return nil })
		}()
	}
	<-failureRefresher.started
	waitForParticipants(t, failureLifecycle, callers)
	close(failureRefresher.release)
	for index := 0; index < callers; index++ {
		if err := <-failureErrors; err == nil || err.Error() != "transient" {
			t.Fatalf("coalesced leader failure mismatch: %v", err)
		}
	}
	if calls, _, _ := failureRefresher.counts(); calls != 1 || failureRepository.commitCalls != 0 {
		t.Fatalf("leader failure retried or committed: calls=%d commits=%d", calls, failureRepository.commitCalls)
	}

	accountA := credentialLifecycleAccount(t, "account-independent-a")
	accountB := credentialLifecycleAccount(t, "account-independent-b")
	independentRepository := credentialLifecycleRepositoryFixture(accountA, accountB)
	independentRefresher := &credentialLifecycleRefresher{
		token: []byte("SENTINEL_ACCESS_TOKEN"), release: make(chan struct{}),
	}
	independent := credentialLifecycleFixture(t, independentRepository, independentRefresher, clock.Now)
	defer independent.Dispose()
	done := make(chan error, 2)
	go func() {
		done <- independent.UseAccessToken(context.Background(), accountA.ID, func([]byte) error { return nil })
	}()
	go func() {
		done <- independent.UseAccessToken(context.Background(), accountB.ID, func([]byte) error { return nil })
	}()
	waitForRefreshCalls(t, independentRefresher, 2)
	close(independentRefresher.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if calls, maxActive, _ := independentRefresher.counts(); calls != 2 || maxActive != 2 {
		t.Fatalf("different accounts globally serialized: calls=%d maxActive=%d", calls, maxActive)
	}

	cancelRepository := credentialLifecycleRepositoryFixture(account)
	cancelRefresher := &credentialLifecycleRefresher{
		token: []byte("SENTINEL_ACCESS_TOKEN"), started: make(chan struct{}), release: make(chan struct{}),
	}
	cancelLifecycle := credentialLifecycleFixture(t, cancelRepository, cancelRefresher, clock.Now)
	defer cancelLifecycle.Dispose()
	leaderDone := make(chan error, 1)
	go func() {
		leaderDone <- cancelLifecycle.UseAccessToken(context.Background(), account.ID, func([]byte) error { return nil })
	}()
	<-cancelRefresher.started
	waiterContext, cancel := context.WithCancel(context.Background())
	waiterDone := make(chan error, 1)
	go func() {
		waiterDone <- cancelLifecycle.UseAccessToken(waiterContext, account.ID, func([]byte) error { return nil })
	}()
	waitForParticipants(t, cancelLifecycle, 2)
	cancel()
	if err := <-waiterDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("waiter cancellation mismatch: %v", err)
	}
	close(cancelRefresher.release)
	if err := <-leaderDone; err != nil {
		t.Fatal(err)
	}
}

func TestCredentialLifecycleDisposeAndConsumerCleanup(t *testing.T) {
	account := credentialLifecycleAccount(t, "account-dispose")
	repository := credentialLifecycleRepositoryFixture(account)
	refresher := &credentialLifecycleRefresher{
		token: []byte("SENTINEL_ACCESS_TOKEN"), started: make(chan struct{}), release: make(chan struct{}),
	}
	clock := &lockedClock{now: time.Date(2026, 7, 16, 16, 0, 0, 0, time.UTC)}
	lifecycle := credentialLifecycleFixture(t, repository, refresher, clock.Now)
	leaderDone := make(chan error, 1)
	waiterDone := make(chan error, 1)
	go func() {
		leaderDone <- lifecycle.UseAccessToken(context.Background(), account.ID, func([]byte) error { return nil })
	}()
	<-refresher.started
	go func() {
		waiterDone <- lifecycle.UseAccessToken(context.Background(), account.ID, func([]byte) error { return nil })
	}()
	waitForParticipants(t, lifecycle, 2)
	lifecycle.Dispose()
	if err := <-waiterDone; err == nil {
		t.Fatal("Dispose did not wake waiter")
	}
	close(refresher.release)
	if err := <-leaderDone; err == nil {
		t.Fatal("Dispose allowed leader token publication")
	}
	if err := lifecycle.UseAccessToken(context.Background(), account.ID, func([]byte) error { return nil }); err == nil {
		t.Fatal("disposed lifecycle accepted new use")
	}
	lifecycle.Dispose()

	consumerRepository := credentialLifecycleRepositoryFixture(account)
	consumerRefresher := &credentialLifecycleRefresher{token: []byte("SENTINEL_ACCESS_TOKEN")}
	consumerLifecycle := credentialLifecycleFixture(t, consumerRepository, consumerRefresher, clock.Now)
	defer consumerLifecycle.Dispose()
	var retained []byte
	if err := consumerLifecycle.UseAccessToken(context.Background(), account.ID, func(token []byte) error {
		retained = token
		return errors.New("SENTINEL_CONSUMER_ERROR")
	}); err == nil || stringsContains(err.Error(), "SENTINEL") || !allZeroBytes(retained) {
		t.Fatal("consumer error leaked or retained token")
	}
	panicked := false
	func() {
		defer func() {
			if recover() != nil {
				panicked = true
			}
		}()
		_ = consumerLifecycle.UseAccessToken(context.Background(), account.ID, func(token []byte) error {
			retained = token
			panic("SENTINEL_CONSUMER_PANIC")
		})
	}()
	if !panicked || !allZeroBytes(retained) {
		t.Fatalf("consumer panic did not propagate cleanly: panicked=%v zeroed=%v", panicked, allZeroBytes(retained))
	}
}

func credentialLifecycleFixture(
	t *testing.T,
	repository *credentialLifecycleRepository,
	refresher CredentialRefresher,
	clock func() time.Time,
) *CredentialLifecycle {
	t.Helper()
	registration := providerRegistrationFixture(t, "provider-a")
	registration.Descriptor.AccountKinds[0].Capabilities = []ProviderCapability{ProviderCapabilityRefresh}
	registration.CredentialCodec = &credentialLifecycleTestCodec{}
	registration.CredentialRefresher = refresher
	registry, err := NewProviderRegistry([]ProviderRegistration{registration})
	if err != nil {
		t.Fatal(err)
	}
	lifecycle, err := NewCredentialLifecycle(repository, registry, clock)
	if err != nil {
		t.Fatal(err)
	}
	return lifecycle
}

func credentialLifecycleRepositoryFixture(
	stateAccounts ...accounts.Account,
) *credentialLifecycleRepository {
	repository := &credentialLifecycleRepository{
		revision: 7,
		accounts: make(map[string]credentialLifecycleStoredAccount, len(stateAccounts)),
	}
	for _, account := range stateAccounts {
		repository.accounts[account.ID.String()] = credentialLifecycleStoredAccount{
			account: account, credential: []byte("SENTINEL_CURRENT_REFRESH"),
		}
	}
	return repository
}

func credentialLifecycleAccount(t *testing.T, idValue string) accounts.Account {
	t.Helper()
	account := providerLifecycleAccount(t, "personal", "personal")
	id, err := accounts.ParseAccountID(idValue)
	if err != nil {
		t.Fatal(err)
	}
	account.ID = id
	return account
}

func waitForParticipants(t *testing.T, lifecycle *CredentialLifecycle, expected int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		lifecycle.mu.Lock()
		participants := 0
		for _, flight := range lifecycle.flights {
			participants += flight.participants
		}
		lifecycle.mu.Unlock()
		if participants == expected {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("flight participants did not reach %d", expected)
}

func waitForRefreshCalls(t *testing.T, refresher *credentialLifecycleRefresher, expected int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		calls, _, _ := refresher.counts()
		if calls == expected {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("refresh calls did not reach %d", expected)
}

func credentialLifecycleCacheCount(lifecycle *CredentialLifecycle) int {
	lifecycle.mu.Lock()
	defer lifecycle.mu.Unlock()
	return len(lifecycle.cache)
}

func allZeroBytes(value []byte) bool {
	for _, item := range value {
		if item != 0 {
			return false
		}
	}
	return true
}

func stringsContains(value, fragment string) bool {
	return bytes.Contains([]byte(value), []byte(fragment))
}

func TestCredentialLifecycleUseCredentialAtomicTokenAndGeneration(t *testing.T) {
	clock := &lockedClock{now: time.Date(2026, 7, 16, 12, 0, 0, 0, time.UTC)}
	account := credentialLifecycleAccount(t, "acc-123456789012")
	repository := credentialLifecycleRepositoryFixture(account)
	refresher := &credentialLifecycleRefresher{
		replacement: []byte("SENTINEL_REPLACEMENT_CREDENTIAL"),
		token:       []byte("SENTINEL_REPLACED_ACCESS_TOKEN"),
		lifetime:    time.Hour,
	}
	lifecycle := credentialLifecycleFixture(t, repository, refresher, clock.Now)
	defer lifecycle.Dispose()

	var observedAccount accounts.Account
	var observedGen accounts.Generation
	var observedToken []byte

	err := lifecycle.UseCredential(context.Background(), account.ID, func(ctx context.Context, acc accounts.Account, gen accounts.Generation, token []byte) error {
		observedAccount = acc
		observedGen = gen
		observedToken = bytes.Clone(token)
		return nil
	})

	if err != nil {
		t.Fatalf("UseCredential failed: %v", err)
	}

	if observedGen.Uint64() != 2 {
		t.Errorf("expected generation 2 post-replacement, got %d", observedGen.Uint64())
	}
	if observedAccount.CredentialGeneration.Uint64() != 2 {
		t.Errorf("expected account snapshot generation 2 post-replacement, got %d", observedAccount.CredentialGeneration.Uint64())
	}
	if string(observedToken) != "SENTINEL_REPLACED_ACCESS_TOKEN" {
		t.Errorf("expected replaced access token, got %s", string(observedToken))
	}
}

func TestCredentialLifecycleUseCredentialReplacementWaiterCoalescingRace(t *testing.T) {
	clock := &lockedClock{now: time.Date(2026, 7, 16, 12, 0, 0, 0, time.UTC)}
	account := credentialLifecycleAccount(t, "acc-replacement-race")
	repository := credentialLifecycleRepositoryFixture(account)
	refresher := &credentialLifecycleRefresher{
		replacement: []byte("SENTINEL_REPLACEMENT_CREDENTIAL"),
		token:       []byte("SENTINEL_REPLACED_ACCESS_TOKEN"),
		lifetime:    time.Hour,
		started:     make(chan struct{}),
		release:     make(chan struct{}),
	}
	lifecycle := credentialLifecycleFixture(t, repository, refresher, clock.Now)
	defer lifecycle.Dispose()

	leaderDone := make(chan struct{})
	waiterDone := make(chan struct{})

	var leaderGen, waiterGen accounts.Generation

	go func() {
		defer close(leaderDone)
		_ = lifecycle.UseCredential(context.Background(), account.ID, func(ctx context.Context, acc accounts.Account, gen accounts.Generation, token []byte) error {
			leaderGen = gen
			return nil
		})
	}()

	<-refresher.started

	go func() {
		defer close(waiterDone)
		_ = lifecycle.UseCredential(context.Background(), account.ID, func(ctx context.Context, acc accounts.Account, gen accounts.Generation, token []byte) error {
			waiterGen = gen
			return nil
		})
	}()

	waitForParticipants(t, lifecycle, 2)
	close(refresher.release)

	<-leaderDone
	<-waiterDone

	if leaderGen.Uint64() != 2 {
		t.Errorf("expected leader generation 2, got %d", leaderGen.Uint64())
	}
	if waiterGen.Uint64() != 2 {
		t.Errorf("expected waiter generation 2 post-replacement, got %d", waiterGen.Uint64())
	}
}

func TestCredentialLifecyclePanicUnlocksMutexAndUnblocksWaiters(t *testing.T) {
	t.Run("clock panic releases mutex", func(t *testing.T) {
		account := credentialLifecycleAccount(t, "acc-clock-panic")
		repository := credentialLifecycleRepositoryFixture(account)
		refresher := &credentialLifecycleRefresher{
			token:    []byte("SENTINEL_ACCESS_TOKEN"),
			lifetime: time.Hour,
		}
		var panicOnce sync.Mutex
		shouldPanic := true
		clock := func() time.Time {
			panicOnce.Lock()
			doPanic := shouldPanic
			shouldPanic = false
			panicOnce.Unlock()
			if doPanic {
				panic("SENTINEL_CLOCK_PANIC")
			}
			return time.Date(2026, 7, 16, 12, 0, 0, 0, time.UTC)
		}
		lifecycle := credentialLifecycleFixture(t, repository, refresher, clock)
		defer lifecycle.Dispose()

		panicked := false
		func() {
			defer func() {
				if recover() != nil {
					panicked = true
				}
			}()
			_ = lifecycle.UseCredential(context.Background(), account.ID, func(context.Context, accounts.Account, accounts.Generation, []byte) error {
				return nil
			})
		}()
		if !panicked {
			t.Fatal("expected clock panic to propagate")
		}
		var gotToken string
		if err := lifecycle.UseCredential(context.Background(), account.ID, func(_ context.Context, _ accounts.Account, _ accounts.Generation, token []byte) error {
			gotToken = string(token)
			return nil
		}); err != nil {
			t.Fatalf("subsequent UseCredential after clock panic failed: %v", err)
		}
		if gotToken != "SENTINEL_ACCESS_TOKEN" {
			t.Fatalf("unexpected token after recovery: %q", gotToken)
		}
	})

	t.Run("refresher panic releases mutex and unblocks concurrent waiter", func(t *testing.T) {
		clock := &lockedClock{now: time.Date(2026, 7, 16, 12, 0, 0, 0, time.UTC)}
		account := credentialLifecycleAccount(t, "acc-refresh-panic")
		repository := credentialLifecycleRepositoryFixture(account)
		refresher := &credentialLifecycleRefresher{
			token:          []byte("SENTINEL_ACCESS_TOKEN"),
			lifetime:       time.Hour,
			panicOnRefresh: true,
			started:        make(chan struct{}),
			release:        make(chan struct{}),
		}
		lifecycle := credentialLifecycleFixture(t, repository, refresher, clock.Now)
		defer lifecycle.Dispose()

		leaderPanicked := make(chan bool, 1)
		waiterErr := make(chan error, 1)

		go func() {
			panicked := false
			defer func() {
				if recover() != nil {
					panicked = true
				}
				leaderPanicked <- panicked
			}()
			_ = lifecycle.UseCredential(context.Background(), account.ID, func(context.Context, accounts.Account, accounts.Generation, []byte) error {
				return nil
			})
		}()

		<-refresher.started

		go func() {
			waiterErr <- lifecycle.UseCredential(context.Background(), account.ID, func(context.Context, accounts.Account, accounts.Generation, []byte) error {
				return nil
			})
		}()

		waitForParticipants(t, lifecycle, 2)
		close(refresher.release)

		select {
		case panicked := <-leaderPanicked:
			if !panicked {
				t.Fatal("expected leader refresher panic to propagate")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("leader did not finish after refresher panic")
		}

		select {
		case err := <-waiterErr:
			if err == nil || err.Error() != "credential_lifecycle_failed" {
				t.Fatalf("waiter error = %v, want credential_lifecycle_failed", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("waiter deadlocked after leader refresher panic")
		}

		refresher.mu.Lock()
		refresher.panicOnRefresh = false
		refresher.mu.Unlock()
		if err := lifecycle.UseCredential(context.Background(), account.ID, func(context.Context, accounts.Account, accounts.Generation, []byte) error {
			return nil
		}); err != nil {
			t.Fatalf("subsequent UseCredential after refresher panic failed: %v", err)
		}
	})
}

func (*credentialLifecycleTestCredential) Usable() bool { return true }

type ownershipOrderCredential struct {
	mu             sync.Mutex
	value          []byte
	disposed       int
	panicOnDispose bool
}

func (*ownershipOrderCredential) String() string         { return "[REDACTED]" }
func (*ownershipOrderCredential) GoString() string       { return "[REDACTED]" }
func (*ownershipOrderCredential) Format(fmt.State, rune) {}
func (*ownershipOrderCredential) MarshalJSON() ([]byte, error) {
	return nil, errors.New("not_serializable")
}
func (*ownershipOrderCredential) Usable() bool { return true }
func (c *ownershipOrderCredential) Dispose() {
	c.mu.Lock()
	clear(c.value)
	c.value = nil
	c.disposed++
	shouldPanic := c.panicOnDispose
	c.mu.Unlock()
	if shouldPanic {
		panic("SENTINEL_CREDENTIAL_DISPOSE_PANIC")
	}
}
func (c *ownershipOrderCredential) disposedCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.disposed
}

type ownershipOrderCodec struct {
	panicOnValidate bool
}

func (*ownershipOrderCodec) Encode(accounts.Account, ProviderCredential) (*EncodedCredential, error) {
	return nil, errors.New("not used")
}
func (*ownershipOrderCodec) Decode(accounts.Account, *EncodedCredential) (ProviderCredential, error) {
	return nil, errors.New("not used")
}
func (codec *ownershipOrderCodec) Validate(account accounts.Account, value ProviderCredential) error {
	if codec.panicOnValidate {
		panic("SENTINEL_CODEC_VALIDATE_PANIC")
	}
	if account.Validate() != nil || value == nil {
		return errors.New("invalid")
	}
	return nil
}

type ownershipOrderRepository struct {
	mu        sync.Mutex
	onLoad    func(call int) (StateSnapshot, error)
	onCommit  func(req CommitRequest) (CommitResult, error)
	loadCalls int
}

func (repo *ownershipOrderRepository) Load(context.Context) (StateSnapshot, error) {
	repo.mu.Lock()
	repo.loadCalls++
	call := repo.loadCalls
	fn := repo.onLoad
	repo.mu.Unlock()
	return fn(call)
}

func (repo *ownershipOrderRepository) Commit(_ context.Context, req CommitRequest) (CommitResult, error) {
	return repo.onCommit(req)
}

type ownershipOrderRefresher struct {
	token       []byte
	replacement ProviderCredential
	lifetime    time.Duration
	started     chan struct{}
	release     chan struct{}
}

func (refresher *ownershipOrderRefresher) Refresh(
	ctx context.Context,
	_ accounts.Account,
	_ ProviderCredential,
	consumer AccessTokenConsumer,
) (*CredentialRefreshResult, error) {
	if refresher.started != nil {
		close(refresher.started)
	}
	if refresher.release != nil {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-refresher.release:
		}
	}
	borrowed := bytes.Clone(refresher.token)
	defer clear(borrowed)
	if err := consumer(borrowed); err != nil {
		return nil, err
	}
	if refresher.replacement != nil {
		return NewReplacementCredentialRefreshWithLifetime(refresher.replacement, refresher.lifetime)
	}
	return NewUnchangedCredentialRefreshWithLifetime(refresher.lifetime)
}

func TestCredentialLifecycleOwnershipOrderOnPanic(t *testing.T) {
	now := time.Date(2026, 7, 16, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	newLifecycle := func(t *testing.T, repo StateRepository, codec CredentialCodec, refresher CredentialRefresher) *CredentialLifecycle {
		t.Helper()
		registration := providerRegistrationFixture(t, "provider-a")
		registration.Descriptor.AccountKinds[0].Capabilities = []ProviderCapability{ProviderCapabilityRefresh}
		registration.CredentialCodec = codec
		registration.CredentialRefresher = refresher
		registry, err := NewProviderRegistry([]ProviderRegistration{registration})
		if err != nil {
			t.Fatal(err)
		}
		lifecycle, err := NewCredentialLifecycle(repo, registry, clock)
		if err != nil {
			t.Fatal(err)
		}
		return lifecycle
	}

	t.Run("loadReadyAccount codec validate panic disposes loaded snapshot", func(t *testing.T) {
		account := credentialLifecycleAccount(t, "acc-codec-panic")
		loadedCred := &ownershipOrderCredential{value: []byte("SENTINEL_LOADED")}
		repo := &ownershipOrderRepository{
			onLoad: func(int) (StateSnapshot, error) {
				return StateSnapshot{
					SchemaVersion: 1,
					Revision:      1,
					Accounts:      []StateAccount{{Account: account, Credential: loadedCred}},
				}, nil
			},
		}
		lifecycle := newLifecycle(t, repo, &ownershipOrderCodec{panicOnValidate: true}, &ownershipOrderRefresher{})
		defer lifecycle.Dispose()

		panicked := false
		func() {
			defer func() {
				if recover() != nil {
					panicked = true
				}
			}()
			_ = lifecycle.UseCredential(context.Background(), account.ID, func(context.Context, accounts.Account, accounts.Generation, []byte) error {
				return nil
			})
		}()
		if !panicked {
			t.Fatal("expected codec.Validate panic to propagate")
		}
		if loadedCred.disposedCount() != 1 {
			t.Fatalf("loaded snapshot credential not disposed on codec panic: count=%d", loadedCred.disposedCount())
		}
	})

	t.Run("refresh unchanged verification dispose panic does not cache token and cleans flight", func(t *testing.T) {
		account := credentialLifecycleAccount(t, "acc-verify-dispose-panic")
		verifyCred := &ownershipOrderCredential{value: []byte("SENTINEL_VERIFY"), panicOnDispose: true}
		repo := &ownershipOrderRepository{
			onLoad: func(call int) (StateSnapshot, error) {
				cred := &ownershipOrderCredential{value: []byte("SENTINEL_INITIAL")}
				if call == 2 {
					cred = verifyCred
				}
				return StateSnapshot{
					SchemaVersion: 1,
					Revision:      1,
					Accounts:      []StateAccount{{Account: account, Credential: cred}},
				}, nil
			},
		}
		refresher := &ownershipOrderRefresher{
			token:    []byte("SENTINEL_TOKEN"),
			lifetime: time.Hour,
		}
		lifecycle := newLifecycle(t, repo, &ownershipOrderCodec{}, refresher)
		defer lifecycle.Dispose()

		panicked := false
		func() {
			defer func() {
				if recover() != nil {
					panicked = true
				}
			}()
			_ = lifecycle.UseCredential(context.Background(), account.ID, func(context.Context, accounts.Account, accounts.Generation, []byte) error {
				return nil
			})
		}()
		if !panicked {
			t.Fatal("expected verification Dispose panic to propagate")
		}
		if verifyCred.disposedCount() != 1 {
			t.Fatalf("verification credential dispose count = %d, want 1", verifyCred.disposedCount())
		}
		lifecycle.mu.Lock()
		cached := len(lifecycle.cache)
		flights := len(lifecycle.flights)
		lifecycle.mu.Unlock()
		if cached != 0 || flights != 0 {
			t.Fatalf("verification dispose panic leaked cache/flights: cache=%d flights=%d", cached, flights)
		}
	})

	t.Run("refresh replacement commit snapshot dispose panic disposes replacement and clears flight", func(t *testing.T) {
		account := credentialLifecycleAccount(t, "acc-replace-dispose-panic")
		replacementCred := &ownershipOrderCredential{value: []byte("SENTINEL_REPLACEMENT")}
		commitCred := &ownershipOrderCredential{value: []byte("SENTINEL_COMMIT_SNAP"), panicOnDispose: true}
		repo := &ownershipOrderRepository{
			onLoad: func(int) (StateSnapshot, error) {
				return StateSnapshot{
					SchemaVersion: 1,
					Revision:      1,
					Accounts: []StateAccount{{
						Account:    account,
						Credential: &ownershipOrderCredential{value: []byte("SENTINEL_INITIAL")},
					}},
				}, nil
			},
			onCommit: func(CommitRequest) (CommitResult, error) {
				return CommitResult{
					Changed: true,
					Snapshot: StateSnapshot{
						SchemaVersion: 1,
						Revision:      2,
						Accounts:      []StateAccount{{Account: account, Credential: commitCred}},
					},
				}, nil
			},
		}
		refresher := &ownershipOrderRefresher{
			token:       []byte("SENTINEL_TOKEN"),
			replacement: replacementCred,
			lifetime:    time.Hour,
		}
		lifecycle := newLifecycle(t, repo, &ownershipOrderCodec{}, refresher)
		defer lifecycle.Dispose()

		panicked := false
		func() {
			defer func() {
				if recover() != nil {
					panicked = true
				}
			}()
			_ = lifecycle.UseCredential(context.Background(), account.ID, func(context.Context, accounts.Account, accounts.Generation, []byte) error {
				return nil
			})
		}()
		if !panicked {
			t.Fatal("expected commit snapshot Dispose panic to propagate")
		}
		if replacementCred.disposedCount() != 1 {
			t.Fatalf("replacement credential dispose count = %d, want 1", replacementCred.disposedCount())
		}
		lifecycle.mu.Lock()
		cached := len(lifecycle.cache)
		flights := len(lifecycle.flights)
		lifecycle.mu.Unlock()
		if cached != 0 || flights != 0 {
			t.Fatalf("replacement dispose panic leaked cache/flights: cache=%d flights=%d", cached, flights)
		}
	})

	t.Run("cache hit and waiter snapshot dispose panics zero copy and release participant", func(t *testing.T) {
		buildDynamicToken := func(seed byte) []byte {
			out := make([]byte, 64)
			for i := range out {
				out[i] = byte('A' + (int(seed)+i*13)%26)
			}
			return out
		}

		// Subcase A: cache hit snapshot dispose panic zeros cloned cached token
		const tokenSeed byte = 19
		account := credentialLifecycleAccount(t, "acc-cache-hit-dispose-panic")
		repo := &ownershipOrderRepository{
			onLoad: func(call int) (StateSnapshot, error) {
				cred := &ownershipOrderCredential{
					value:          []byte("SENTINEL_STATE"),
					panicOnDispose: call == 3,
				}
				return StateSnapshot{
					SchemaVersion: 1,
					Revision:      1,
					Accounts:      []StateAccount{{Account: account, Credential: cred}},
				}, nil
			},
		}
		refresher := &ownershipOrderRefresher{
			token:    buildDynamicToken(tokenSeed),
			lifetime: time.Hour,
		}
		lifecycle := newLifecycle(t, repo, &ownershipOrderCodec{}, refresher)
		defer lifecycle.Dispose()

		// Calls 1 & 2 (initial load + unchanged verification) warm cache.
		if err := lifecycle.UseCredential(context.Background(), account.ID, func(context.Context, accounts.Account, accounts.Generation, []byte) error {
			return nil
		}); err != nil {
			t.Fatalf("cache warm failed: %v", err)
		}
		clear(refresher.token)
		refresher.token = nil

		// Call 3 hits cache (cloning cached token), then panics on snapshot.Dispose().
		runtime.GC()
		prevGC := debug.SetGCPercent(-1)
		consumerCalled := false
		panicked := false
		func() {
			defer func() {
				if recover() != nil {
					panicked = true
				}
			}()
			_ = lifecycle.UseCredential(context.Background(), account.ID, func(context.Context, accounts.Account, accounts.Generation, []byte) error {
				consumerCalled = true
				return nil
			})
		}()
		lifecycle.Dispose()

		dumpPath := filepath.Join(t.TempDir(), "credential-lifecycle-heap.dump")
		dumpFile, createErr := os.Create(dumpPath)
		if createErr != nil {
			debug.SetGCPercent(prevGC)
			t.Fatal(createErr)
		}
		debug.WriteHeapDump(dumpFile.Fd())
		debug.SetGCPercent(prevGC)
		if closeErr := dumpFile.Close(); closeErr != nil {
			t.Fatal(closeErr)
		}

		if !panicked || consumerCalled {
			t.Fatalf("cache hit dispose panic: panicked=%v consumerCalled=%v", panicked, consumerCalled)
		}
		dumpBytes, readErr := os.ReadFile(dumpPath)
		if readErr != nil {
			t.Fatal(readErr)
		}
		needle := buildDynamicToken(tokenSeed)
		defer clear(needle)
		if count := bytes.Count(dumpBytes, needle); count != 0 {
			t.Fatalf("cache-hit dispose panic left %d unzeroed cloned token copy(s) on heap", count)
		}

		// Subcase B: waiter snapshot dispose panic releases flight participant
		waiterAccount := credentialLifecycleAccount(t, "acc-waiter-dispose-panic")
		waiterRepo := &ownershipOrderRepository{
			onLoad: func(call int) (StateSnapshot, error) {
				cred := &ownershipOrderCredential{
					value:          []byte("SENTINEL_STATE"),
					panicOnDispose: call == 2, // 2nd Load is the waiter
				}
				return StateSnapshot{
					SchemaVersion: 1,
					Revision:      1,
					Accounts:      []StateAccount{{Account: waiterAccount, Credential: cred}},
				}, nil
			},
		}
		waiterRefresher := &ownershipOrderRefresher{
			token:    []byte("SENTINEL_WAITER_TOKEN"),
			lifetime: time.Hour,
			started:  make(chan struct{}),
			release:  make(chan struct{}),
		}
		waiterLifecycle := newLifecycle(t, waiterRepo, &ownershipOrderCodec{}, waiterRefresher)
		defer waiterLifecycle.Dispose()

		leaderErr := make(chan error, 1)
		go func() {
			leaderErr <- waiterLifecycle.UseCredential(context.Background(), waiterAccount.ID, func(context.Context, accounts.Account, accounts.Generation, []byte) error {
				return nil
			})
		}()
		<-waiterRefresher.started

		waiterPanicked := false
		func() {
			defer func() {
				if recover() != nil {
					waiterPanicked = true
				}
			}()
			_ = waiterLifecycle.UseCredential(context.Background(), waiterAccount.ID, func(context.Context, accounts.Account, accounts.Generation, []byte) error {
				return nil
			})
		}()
		if !waiterPanicked {
			t.Fatal("expected waiter snapshot Dispose panic to propagate")
		}
		waiterLifecycle.mu.Lock()
		participants := 0
		for _, flight := range waiterLifecycle.flights {
			participants += flight.participants
		}
		waiterLifecycle.mu.Unlock()
		if participants != 1 {
			t.Fatalf("waiter participant leaked after snapshot panic: got %d, want 1", participants)
		}

		close(waiterRefresher.release)
		if err := <-leaderErr; err != nil {
			t.Fatalf("leader failed: %v", err)
		}
		waiterLifecycle.mu.Lock()
		remainingFlights := len(waiterLifecycle.flights)
		waiterLifecycle.mu.Unlock()
		if remainingFlights != 0 {
			t.Fatalf("completed flight leaked after waiter panic: flights=%d", remainingFlights)
		}
	})
}
