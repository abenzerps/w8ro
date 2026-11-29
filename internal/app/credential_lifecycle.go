package app

import (
	"bytes"
	"context"
	"errors"
	"math"
	"sync"
	"time"

	"github.com/abenzerps/w8ro/internal/core/accounts"
)

type credentialCacheKey struct {
	accountID  string
	generation uint64
}

type cachedAccessToken struct {
	lease     *credentialRefreshFlight
	token     []byte
	expiresAt time.Time
}

type credentialRefreshFlight struct {
	done         chan struct{}
	token        []byte
	err          error
	participants int
	completed    bool
	closeOnce    sync.Once
	account      accounts.Account
	activeGen    accounts.Generation
	pendingGen   accounts.Generation
}

// CredentialLifecycle owns account-scoped, generation-bound access tokens.
// It creates no goroutines; the first caller performs refresh synchronously.
type CredentialLifecycle struct {
	mu         sync.Mutex
	repository StateRepository
	registry   *ProviderRegistry
	clock      func() time.Time
	cache      map[credentialCacheKey]*cachedAccessToken
	flights    map[credentialCacheKey]*credentialRefreshFlight
	disposed   bool
}

func NewCredentialLifecycle(
	repository StateRepository,
	registry *ProviderRegistry,
	clock func() time.Time,
) (*CredentialLifecycle, error) {
	if nilStateRepository(repository) || registry == nil || clock == nil {
		return nil, credentialLifecycleError()
	}
	return &CredentialLifecycle{
		repository: repository,
		registry:   registry,
		clock:      clock,
		cache:      make(map[credentialCacheKey]*cachedAccessToken),
		flights:    make(map[credentialCacheKey]*credentialRefreshFlight),
	}, nil
}

// UseAccessToken is a compatibility adapter; all borrowing uses UseCredential.
func (lifecycle *CredentialLifecycle) UseAccessToken(ctx context.Context, accountID accounts.AccountID, consumer AccessTokenConsumer) error {
	if consumer == nil {
		return credentialLifecycleError()
	}
	return lifecycle.UseCredential(ctx, accountID, func(_ context.Context, _ accounts.Account, _ accounts.Generation, token []byte) error {
		return consumeAccessToken(consumer, token)
	})
}

func (lifecycle *CredentialLifecycle) purgeAccountCache(accountID string) {
	lifecycle.mu.Lock()
	defer lifecycle.mu.Unlock()
	for key, cached := range lifecycle.cache {
		if key.accountID != accountID {
			continue
		}
		if cached != nil {
			clear(cached.token)
		}
		delete(lifecycle.cache, key)
	}
}

func (lifecycle *CredentialLifecycle) Dispose() {
	if lifecycle == nil {
		return
	}
	lifecycle.mu.Lock()
	if lifecycle.disposed {
		lifecycle.mu.Unlock()
		return
	}
	lifecycle.disposed = true
	for key, cached := range lifecycle.cache {
		clear(cached.token)
		delete(lifecycle.cache, key)
	}
	for _, flight := range lifecycle.flights {
		clear(flight.token)
		flight.token = nil
		flight.err = credentialLifecycleError()
		flight.completed = true
		flight.closeOnce.Do(func() { close(flight.done) })
	}
	lifecycle.mu.Unlock()
}

func (lifecycle *CredentialLifecycle) loadReadyAccount(
	ctx context.Context,
	accountID accounts.AccountID,
) (StateSnapshot, StateAccount, int, error) {
	snapshot, err := lifecycle.repository.Load(ctx)
	transferred := false
	defer func() {
		if !transferred {
			disposeStateCredentials(&snapshot)
		}
	}()
	if err != nil || snapshot.Validate() != nil {
		return StateSnapshot{}, StateAccount{}, -1, normalizeCredentialLifecycleError(err)
	}
	index := -1
	for candidate := range snapshot.Accounts {
		if snapshot.Accounts[candidate].Account.ID == accountID {
			index = candidate
			break
		}
	}
	if index < 0 {
		return StateSnapshot{}, StateAccount{}, -1, credentialLifecycleError()
	}
	current := snapshot.Accounts[index]
	account := current.Account
	if account.ManualInactive || account.AuthenticationState != accounts.AuthenticationReady ||
		account.SetupState != accounts.SetupReady || account.SetupReason != "" {
		return StateSnapshot{}, StateAccount{}, -1, credentialLifecycleError()
	}
	codec, err := lifecycle.registry.ResolveCredentialCodec(account.ProviderID)
	if err != nil || codec.Validate(account, current.Credential) != nil {
		return StateSnapshot{}, StateAccount{}, -1, credentialLifecycleError()
	}
	if !ProviderCredentialUsable(current.Credential) {
		err := lifecycle.commitReauthRequired(ctx, snapshot, current, index)
		return StateSnapshot{}, StateAccount{}, -1, err
	}
	transferred = true
	return snapshot, current, index, nil
}

func (lifecycle *CredentialLifecycle) refresh(
	ctx context.Context,
	snapshot StateSnapshot,
	current StateAccount,
	index int,
	flight *credentialRefreshFlight,
) ([]byte, credentialCacheKey, time.Time, error) {
	account := current.Account
	key := credentialCacheKey{accountID: account.ID.String(), generation: account.CredentialGeneration.Uint64()}
	refresher, err := lifecycle.registry.ResolveCredentialRefresher(account.ProviderID, account.Kind)
	if err != nil {
		return nil, key, time.Time{}, credentialLifecycleError()
	}
	var token []byte
	transferred := false
	defer func() {
		if !transferred {
			clear(token)
		}
	}()
	result, err := refresher.Refresh(ctx, account, current.Credential, func(value []byte) error {
		if token != nil || len(value) == 0 || len(value) > maxBorrowedAccessTokenBytes {
			return credentialLifecycleError()
		}
		token = bytes.Clone(value)
		return nil
	})
	defer func() {
		if result != nil {
			result.Dispose()
		}
	}()
	if err != nil {
		if isLifecycleClassification(err, ProviderLifecycleReauthRequired) {
			return nil, key, time.Time{}, lifecycle.commitReauthRequired(ctx, snapshot, current, index)
		}
		return nil, key, time.Time{}, normalizeCredentialLifecycleError(err)
	}
	if result == nil || len(token) == 0 {
		return nil, key, time.Time{}, credentialLifecycleError()
	}

	refreshedAt := lifecycle.clock().UTC()
	timestamp, timestampErr := accounts.ParseTimestamp(refreshedAt.Format(time.RFC3339Nano))
	if timestampErr != nil || refreshedAt.Before(account.CreatedAt.Time()) {
		return nil, key, time.Time{}, credentialLifecycleError()
	}
	lifetime, hasLifetime := result.TokenLifetime()
	var expiresAt time.Time
	if hasLifetime {
		expiresAt = refreshedAt.Add(lifetime)
		if lifetime <= 0 || !expiresAt.After(refreshedAt) {
			return nil, key, time.Time{}, credentialLifecycleError()
		}
	}

	switch result.Outcome() {
	case CredentialRefreshUnchanged:
		verification, verified, _, verifyErr := lifecycle.loadReadyAccount(ctx, account.ID)
		defer disposeStateCredentials(&verification)
		if verifyErr != nil {
			return nil, key, time.Time{}, verifyErr
		}
		if verified.Account.CredentialGeneration != account.CredentialGeneration {
			return nil, key, time.Time{}, credentialLifecycleError()
		}
		disposeStateCredentials(&verification)
		res := result
		result = nil
		res.Dispose()
		transferred = true
		return token, key, expiresAt, nil
	case CredentialRefreshReplacement:
		if account.CredentialGeneration.Uint64() == math.MaxUint64 {
			return nil, key, time.Time{}, credentialLifecycleError()
		}
		replacement, takeErr := result.TakeReplacement()
		if takeErr != nil {
			return nil, key, time.Time{}, credentialLifecycleError()
		}
		defer func() {
			if replacement != nil {
				safeDisposeProviderCredential(replacement)
			}
		}()
		generation, _ := accounts.NewGeneration(account.CredentialGeneration.Uint64() + 1)
		nextAccount := account
		nextAccount.CredentialGeneration = generation
		nextAccount.UpdatedAt = timestamp
		codec, codecErr := lifecycle.registry.ResolveCredentialCodec(account.ProviderID)
		if nextAccount.Validate() != nil || codecErr != nil || codec.Validate(nextAccount, replacement) != nil {
			return nil, key, time.Time{}, credentialLifecycleError()
		}
		next := append([]StateAccount(nil), snapshot.Accounts...)
		next[index] = StateAccount{Account: nextAccount, Credential: replacement}
		lifecycle.mu.Lock()
		flight.pendingGen = generation
		lifecycle.mu.Unlock()
		expectedGeneration := account.CredentialGeneration
		commitResult, commitErr := lifecycle.commit(ctx, CommitRequest{
			ExpectedRevision:    snapshot.Revision,
			Accounts:            next,
			PlatformCredentials: append([]PlatformCredential(nil), snapshot.PlatformCredentials...),
			AccountGenerationPreconditions: []AccountGenerationPrecondition{{
				AccountID: account.ID, ExpectedPresence: true, ExpectedGeneration: &expectedGeneration,
			}},
		})
		defer disposeStateCredentials(&commitResult.Snapshot)
		if commitErr != nil || !commitResult.Changed {
			return nil, key, time.Time{}, normalizeCredentialLifecycleError(commitErr)
		}
		disposeStateCredentials(&commitResult.Snapshot)
		rep := replacement
		replacement = nil
		safeDisposeProviderCredential(rep)
		res := result
		result = nil
		res.Dispose()
		key.generation = generation.Uint64()
		transferred = true
		return token, key, expiresAt, nil
	default:
		return nil, key, time.Time{}, credentialLifecycleError()
	}
}

func (lifecycle *CredentialLifecycle) commitReauthRequired(
	ctx context.Context,
	snapshot StateSnapshot,
	current StateAccount,
	index int,
) error {
	timestampValue := lifecycle.clock().UTC()
	timestamp, err := accounts.ParseTimestamp(timestampValue.Format(time.RFC3339Nano))
	if err != nil || timestampValue.Before(current.Account.CreatedAt.Time()) {
		return credentialLifecycleError()
	}
	nextAccount := current.Account
	nextAccount.AuthenticationState = accounts.AuthenticationReauthRequired
	nextAccount.UpdatedAt = timestamp
	if nextAccount.Validate() != nil {
		return credentialLifecycleError()
	}
	next := append([]StateAccount(nil), snapshot.Accounts...)
	next[index] = StateAccount{Account: nextAccount, Credential: current.Credential}
	expectedGeneration := current.Account.CredentialGeneration
	result, err := lifecycle.commit(ctx, CommitRequest{
		ExpectedRevision:    snapshot.Revision,
		Accounts:            next,
		PlatformCredentials: append([]PlatformCredential(nil), snapshot.PlatformCredentials...),
		AccountGenerationPreconditions: []AccountGenerationPrecondition{{
			AccountID: current.Account.ID, ExpectedPresence: true, ExpectedGeneration: &expectedGeneration,
		}},
	})
	disposeStateCredentials(&result.Snapshot)
	if err != nil || !result.Changed {
		return normalizeCredentialLifecycleError(err)
	}
	failure, _ := NewProviderLifecycleError(ProviderLifecycleReauthRequired)
	return failure
}

func (lifecycle *CredentialLifecycle) commit(ctx context.Context, request CommitRequest) (CommitResult, error) {
	commitContext, cancel := context.WithTimeout(ctx, accountCommitTimeout)
	defer cancel()
	return lifecycle.repository.Commit(commitContext, request)
}

func (lifecycle *CredentialLifecycle) purgeAccountCacheLocked(key credentialCacheKey, now time.Time) {
	for candidate, cached := range lifecycle.cache {
		if candidate.accountID != key.accountID {
			continue
		}
		if candidate.generation < key.generation || cached == nil || len(cached.token) == 0 ||
			!now.Add(60*time.Second).Before(cached.expiresAt) {
			if cached != nil {
				clear(cached.token)
			}
			delete(lifecycle.cache, candidate)
		}
	}
}

func (lifecycle *CredentialLifecycle) completeFlight(
	key credentialCacheKey,
	flight *credentialRefreshFlight,
	token []byte,
	err error,
) {
	lifecycle.mu.Lock()
	if flight.completed || lifecycle.disposed {
		clear(token)
		if !flight.completed {
			flight.err = credentialLifecycleError()
			flight.completed = true
			flight.closeOnce.Do(func() { close(flight.done) })
		}
		lifecycle.mu.Unlock()
		return
	}
	flight.token = bytes.Clone(token)
	flight.err = err
	flight.completed = true
	if errors.Is(err, errCredentialFlightCanceled) {
		if lifecycle.flights[key] == flight {
			delete(lifecycle.flights, key)
		}
	}
	flight.closeOnce.Do(func() { close(flight.done) })
	lifecycle.mu.Unlock()
}

func (lifecycle *CredentialLifecycle) releaseFlightParticipant(
	key credentialCacheKey,
	flight *credentialRefreshFlight,
) {
	lifecycle.mu.Lock()
	lifecycle.releaseFlightParticipantLocked(key, flight)
	lifecycle.mu.Unlock()
}

func (lifecycle *CredentialLifecycle) releaseFlightParticipantLocked(
	key credentialCacheKey,
	flight *credentialRefreshFlight,
) {
	if flight.participants > 0 {
		flight.participants--
	}
	if flight.participants == 0 && flight.completed {
		if lifecycle.flights[key] == flight {
			delete(lifecycle.flights, key)
		}
		clear(flight.token)
		flight.token = nil
	}
}

func consumeAccessToken(consumer AccessTokenConsumer, token []byte) error {
	if consumer == nil || len(token) == 0 || len(token) > maxBorrowedAccessTokenBytes {
		return credentialLifecycleError()
	}
	borrowed := bytes.Clone(token)
	defer clear(borrowed)
	if consumerErr := consumer(borrowed); consumerErr != nil {
		return credentialLifecycleError()
	}
	return nil
}

func isLifecycleClassification(err error, expected ProviderLifecycleClassification) bool {
	var classified ProviderLifecycleError
	return errors.As(err, &classified) && classified.Classification() == expected
}

func normalizeCredentialLifecycleError(err error) error {
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	var classified ProviderLifecycleError
	if errors.As(err, &classified) && classified.Classification().Validate() == nil {
		return classified
	}
	return credentialLifecycleError()
}

type safeCredentialLifecycleError struct{}

func (safeCredentialLifecycleError) Error() string { return "credential_lifecycle_failed" }

func credentialLifecycleError() error { return safeCredentialLifecycleError{} }

type CredentialUseConsumer func(
	ctx context.Context,
	account accounts.Account,
	credGen accounts.Generation,
	accessToken []byte,
) error

type CredentialUsePort interface {
	UseCredential(
		ctx context.Context,
		accountID accounts.AccountID,
		consumer CredentialUseConsumer,
	) error
}

func (lifecycle *CredentialLifecycle) UseCredential(
	ctx context.Context,
	accountID accounts.AccountID,
	consumer CredentialUseConsumer,
) error {
	if lifecycle == nil || ctx == nil || accountID.Validate() != nil || consumer == nil {
		return credentialLifecycleError()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		retry, err := lifecycle.useCredentialStep(ctx, accountID, consumer)
		if retry {
			continue
		}
		return err
	}
}

func (lifecycle *CredentialLifecycle) useCredentialStep(
	ctx context.Context,
	accountID accounts.AccountID,
	consumer CredentialUseConsumer,
) (bool, error) {
	snapshot, current, index, err := lifecycle.loadReadyAccount(ctx, accountID)
	if err != nil {
		if ctx.Err() == nil {
			lifecycle.purgeAccountCache(accountID.String())
		}
		return false, err
	}
	defer disposeStateCredentials(&snapshot)
	account := current.Account
	key := credentialCacheKey{
		accountID:  account.ID.String(),
		generation: account.CredentialGeneration.Uint64(),
	}

	cachedToken, cachedLease, flightKey, flight, leader, disposed := lifecycle.acquireCredentialFlight(account, key)
	if disposed {
		return false, credentialLifecycleError()
	}
	if cachedToken != nil {
		defer clear(cachedToken)
		disposeStateCredentials(&snapshot)
		return false, lifecycle.consumeCachedLease(consumer, ctx, account, cachedToken, cachedLease)
	}
	if !leader {
		waiterConsumed := false
		defer func() {
			if !waiterConsumed {
				lifecycle.releaseFlightParticipant(flightKey, flight)
			}
		}()
		disposeStateCredentials(&snapshot)
		waiterConsumed = true
		err := lifecycle.awaitFlightUse(ctx, flightKey, flight, consumer)
		if ctx.Err() == nil && errors.Is(err, errCredentialFlightCanceled) {
			return true, nil
		}
		return false, err
	}

	flightCompleted := false
	defer func() {
		if !flightCompleted {
			lifecycle.completeFlight(key, flight, nil, credentialLifecycleError())
			lifecycle.releaseFlightParticipant(key, flight)
		}
	}()

	token, cacheKey, expiresAt, refreshErr := lifecycle.refresh(
		ctx, snapshot, current, index, flight,
	)
	defer clear(token)
	disposeStateCredentials(&snapshot)

	var activeGen accounts.Generation
	if cacheKey.generation > 0 {
		activeGen, _ = accounts.NewGeneration(cacheKey.generation)
	} else {
		activeGen = account.CredentialGeneration
	}
	account.CredentialGeneration = activeGen

	lifecycle.storeCachedToken(flight, account, activeGen, cacheKey, token, expiresAt, refreshErr)
	flightErr := refreshErr
	if ctx.Err() != nil && (errors.Is(refreshErr, context.Canceled) || errors.Is(refreshErr, context.DeadlineExceeded)) {
		flightErr = errCredentialFlightCanceled
	}
	lifecycle.completeFlight(key, flight, token, flightErr)
	flightCompleted = true
	clear(token)
	return false, lifecycle.consumeCompletedFlightUse(key, flight, consumer, ctx)
}

func (lifecycle *CredentialLifecycle) acquireCredentialFlight(
	account accounts.Account,
	key credentialCacheKey,
) ([]byte, *credentialRefreshFlight, credentialCacheKey, *credentialRefreshFlight, bool, bool) {
	lifecycle.mu.Lock()
	defer lifecycle.mu.Unlock()
	if lifecycle.disposed {
		return nil, nil, credentialCacheKey{}, nil, false, true
	}
	lifecycle.purgeAccountCacheLocked(key, lifecycle.clock().UTC())
	if cached := lifecycle.cache[key]; cached != nil {
		return bytes.Clone(cached.token), cached.lease, credentialCacheKey{}, nil, false, false
	}
	flightKey, flight := key, lifecycle.flights[key]
	// Completed flights belong only to their existing participants. New callers
	// must use a still-valid cache entry or perform a new refresh.
	if flight != nil && flight.completed {
		flight = nil
	}
	if flight == nil {
		for candidate, pending := range lifecycle.flights {
			if candidate.accountID == key.accountID && !pending.completed && pending.pendingGen == account.CredentialGeneration {
				flightKey, flight = candidate, pending
				break
			}
		}
	}
	if flight != nil {
		flight.participants++
		return nil, nil, flightKey, flight, false, false
	}
	flight = &credentialRefreshFlight{done: make(chan struct{}), participants: 1}
	lifecycle.flights[key] = flight
	return nil, nil, key, flight, true, false
}

func (lifecycle *CredentialLifecycle) storeCachedToken(
	flight *credentialRefreshFlight,
	account accounts.Account,
	activeGen accounts.Generation,
	cacheKey credentialCacheKey,
	token []byte,
	expiresAt time.Time,
	refreshErr error,
) {
	lifecycle.mu.Lock()
	defer lifecycle.mu.Unlock()
	flight.account = account
	flight.activeGen = activeGen
	if refreshErr == nil && len(token) > 0 && lifecycle.clock().UTC().Add(60*time.Second).Before(expiresAt) {
		if !lifecycle.disposed {
			lifecycle.purgeAccountCacheLocked(cacheKey, lifecycle.clock().UTC())
			lifecycle.cache[cacheKey] = &cachedAccessToken{
				token: bytes.Clone(token), expiresAt: expiresAt, lease: flight,
			}
		}
	}
}

func (lifecycle *CredentialLifecycle) awaitFlightUse(
	ctx context.Context,
	key credentialCacheKey,
	flight *credentialRefreshFlight,
	consumer CredentialUseConsumer,
) error {
	select {
	case <-flight.done:
		if err := ctx.Err(); err != nil {
			lifecycle.releaseFlightParticipant(key, flight)
			return err
		}
		return lifecycle.consumeCompletedFlightUse(key, flight, consumer, ctx)
	case <-ctx.Done():
		lifecycle.releaseFlightParticipant(key, flight)
		return ctx.Err()
	}
}

func (lifecycle *CredentialLifecycle) consumeCompletedFlightUse(
	key credentialCacheKey,
	flight *credentialRefreshFlight,
	consumer CredentialUseConsumer,
	ctx context.Context,
) (err error) {
	lifecycle.mu.Lock()
	if flight.err != nil {
		flightErr := flight.err
		lifecycle.releaseFlightParticipantLocked(key, flight)
		lifecycle.mu.Unlock()
		if errors.Is(flightErr, errCredentialFlightCanceled) && ctx.Err() != nil {
			return ctx.Err()
		}
		return flightErr
	}
	if len(flight.token) == 0 {
		lifecycle.releaseFlightParticipantLocked(key, flight)
		lifecycle.mu.Unlock()
		return credentialLifecycleError()
	}
	token := bytes.Clone(flight.token)
	acc := flight.account
	gen := flight.activeGen
	lifecycle.releaseFlightParticipantLocked(key, flight)
	lifecycle.mu.Unlock()

	defer clear(token)
	return lifecycle.consumeLease(consumer, ctx, acc, gen, token, flight)
}

func consumeCredentialUse(
	consumer CredentialUseConsumer,
	ctx context.Context,
	account accounts.Account,
	gen accounts.Generation,
	token []byte,
) error {
	if consumer == nil || len(token) == 0 || len(token) > maxBorrowedAccessTokenBytes {
		return credentialLifecycleError()
	}
	borrowed := bytes.Clone(token)
	defer clear(borrowed)
	if consumerErr := consumer(ctx, account, gen, borrowed); consumerErr != nil {
		return consumerErr
	}
	return nil
}

// ErrCredentialRejected is a closed callback signal for a confirmed pre-event
// upstream 401. It carries no credential or provider data.
var ErrCredentialRejected = errors.New("credential_rejected")

func (lifecycle *CredentialLifecycle) consumeLease(consumer CredentialUseConsumer, ctx context.Context, account accounts.Account, gen accounts.Generation, token []byte, lease *credentialRefreshFlight) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	err := consumeCredentialUse(consumer, ctx, account, gen, token)
	if errors.Is(err, ErrCredentialRejected) {
		lifecycle.mu.Lock()
		for key, cached := range lifecycle.cache {
			if key.accountID == account.ID.String() && cached.lease == lease {
				clear(cached.token)
				delete(lifecycle.cache, key)
			}
		}
		for key, flight := range lifecycle.flights {
			if key.accountID == account.ID.String() && flight == lease {
				delete(lifecycle.flights, key)
			}
		}
		lifecycle.mu.Unlock()
	}
	return err
}

// Only a canceled leader's refresh result carries this marker. Consumer errors
// never authorize another invocation of that consumer.
var errCredentialFlightCanceled = errors.New("credential_flight_canceled")

func (lifecycle *CredentialLifecycle) consumeCachedLease(consumer CredentialUseConsumer, ctx context.Context, account accounts.Account, token []byte, lease *credentialRefreshFlight) error {
	defer clear(token)
	return lifecycle.consumeLease(consumer, ctx, account, account.CredentialGeneration, token, lease)
}
